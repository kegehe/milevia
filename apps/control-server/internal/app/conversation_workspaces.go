package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type workspaceGitRunner interface {
	runGit(context.Context, string, ...string) ([]byte, error)
}

// resolvedConversationWorkspace is the server-authoritative root selected for
// a project tool request. Clients may select a conversation, but never supply
// an arbitrary filesystem path.
type resolvedConversationWorkspace struct {
	Project        Project
	Workspace      ConversationWorkspace
	ConversationID string
}

// resolveRequestWorkspace keeps existing project-scoped URLs compatible: no
// conversationId means the project's shared root. When supplied, it resolves
// the conversation's active, ready workspace and proves it belongs to the URL
// project before any filesystem, Git, terminal, or run operation uses it.
func (s *Server) resolveRequestWorkspace(ctx context.Context, projectID, conversationID string) (resolvedConversationWorkspace, error) {
	project, err := s.getProjectByID(ctx, projectID)
	if err != nil {
		return resolvedConversationWorkspace{}, err
	}
	if strings.TrimSpace(conversationID) == "" {
		return resolvedConversationWorkspace{Project: project, Workspace: ConversationWorkspace{ID: "project-shared:" + projectID, Mode: "project_shared", Path: project.Path, State: "ready"}}, nil
	}
	var workspace ConversationWorkspace
	err = s.db.QueryRowContext(ctx, `select w.id,w.conversation_id,w.generation,w.mode,w.path,w.branch,w.base_revision,w.state,w.created_at,w.archived_at
		from conversations c join conversation_workspaces w on w.id=c.active_workspace_id
		where c.id=? and c.project_id=?`, conversationID, projectID).Scan(
		&workspace.ID, &workspace.ConversationID, &workspace.Generation, &workspace.Mode, &workspace.Path, &workspace.Branch, &workspace.BaseRevision, &workspace.State, &workspace.CreatedAt, &workspace.ArchivedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return resolvedConversationWorkspace{}, errors.New("conversation workspace was not found for this project")
	}
	if err != nil {
		return resolvedConversationWorkspace{}, err
	}
	if workspace.State != "ready" || strings.TrimSpace(workspace.Path) == "" {
		return resolvedConversationWorkspace{}, errors.New("conversation workspace is not ready")
	}
	s.rememberWorkspaceScope(workspaceLeaseKey(project, workspace), workspace.Path, project.Runner)
	return resolvedConversationWorkspace{Project: project, Workspace: workspace, ConversationID: conversationID}, nil
}

func (s *Server) resolveRequestWorkspaceFromRequest(r *http.Request) (resolvedConversationWorkspace, error) {
	return s.resolveRequestWorkspace(r.Context(), chi.URLParam(r, "projectID"), r.URL.Query().Get("conversationId"))
}

// writeMissingProject 是"项目不存在"的**唯一**回应点。
//
// 分开写是因为需要它的地方不止一处：解析请求上下文的失败（git / terminal / app.go），
// 以及 fs 那一族自己的错误映射（`writeFSError` / `writeSQLitePreviewError` —— 它们此前
// 把同一件事报成"请求参数无效"，等于指责用户输错了参数）。一个结论一个出口，
// 免得下一处新写的错误映射又给出第三种说法。
func writeMissingProject(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, errors.New("project not found"))
}

// writeProjectResolveError 按**真实原因**回应"解析请求里的项目/工作区"这一步的失败。
//
// `sql.ErrNoRows` 在这一步只可能来自 `getProjectByID` —— 也就是**项目不存在**。而它此前
// 被一律写成 409「当前操作与进行中的操作冲突，请稍后重试」：那句话是在**让用户去重试一件
// 永远不会成功的事**（项目已经没了，重试多少次都一样）。同一个仓库里 `getGitRunner`
// 早就在这个位置分开了（git_operations.go 的那个 404 分支），其余十几处是漏网的。
//
// 除 `ErrNoRows` 之外的失败保持 409：它们是"工作区没准备好 / 不属于这个项目"这类**真的**
// 与当前状态冲突的情况（见 resolveRequestWorkspace 的另外两个返回点）。
//
// 文案用 `getGitRunner` 已经在用的那个英文哨兵（localizedErrorText 的翻译表里是
// "项目不存在或已被删除。"）：中文串是新造的，会绕过那张表 —— 同一个意思在仓库里
// 只该有一个来源。
func writeProjectResolveError(w http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		writeMissingProject(w)
		return
	}
	writeError(w, http.StatusConflict, err)
}

func workspaceLeaseKey(project Project, workspace ConversationWorkspace) string {
	if workspace.Mode == "project_shared" || sameCleanPath(workspace.Path, project.Path) {
		return project.ID
	}
	return "path:" + filepath.Clean(workspace.Path)
}

func runManagerKeyForWorkspace(projectID string, workspace ConversationWorkspace) string {
	if workspace.Mode == "project_shared" {
		return projectID
	}
	return runManagerKey(projectID, workspace.Path)
}

type ConversationWorkspaceCapabilities struct {
	CanCreateIsolated bool   `json:"canCreateIsolated"`
	CreateReason      string `json:"createReason,omitempty"`
}

type ConversationWorkspaceList struct {
	Items        []ConversationWorkspace           `json:"items"`
	Capabilities ConversationWorkspaceCapabilities `json:"capabilities"`
}

// conversationWorkspaceCapabilities 是「新建隔离 Worktree」按钮的前置能力判断。
// 规则与 createConversationWorktree 的拒绝条件保持一致，前端只读取这里的结果，
// 不自行拼接 runner / 导入会话 / Git 仓库判断。
func (s *Server) conversationWorkspaceCapabilities(ctx context.Context, conversationID string, project Project, importSource string) ConversationWorkspaceCapabilities {
	fail := func(reason string) ConversationWorkspaceCapabilities {
		return ConversationWorkspaceCapabilities{CanCreateIsolated: false, CreateReason: reason}
	}
	// 这里只判断结构性能力（导入、runner、Git 仓库）。运行中 / 交接中 / 附件上传中等
	// 临时状态由前端禁用态和创建接口本身按当下状态拒绝，避免缓存的能力值在运行结束后
	// 仍把按钮留在禁用态。
	if strings.TrimSpace(importSource) != "" {
		return fail("终端导入会话不支持创建隔离 Worktree")
	}
	if err := rejectActiveSupervisionConversation(ctx, s.db, conversationID); err != nil {
		return fail(err.Error())
	}
	if !isLocalRunnerID(project.Runner) && project.Runner != "wsl-local" {
		return fail("仅本机或 WSL 本机项目支持创建隔离 Worktree")
	}
	runner, repo, err := s.gitRunnerForProject(ctx, project.ID)
	if err != nil {
		return fail("当前项目不是可读取的 Git 仓库，或仓库还没有提交")
	}
	git, ok := runner.(workspaceGitRunner)
	if !ok {
		return fail("当前运行环境不支持创建隔离 Worktree")
	}
	base, err := git.runGit(ctx, repo, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(string(base)) == "" {
		return fail("当前项目不是可读取的 Git 仓库，或仓库还没有提交")
	}
	return ConversationWorkspaceCapabilities{CanCreateIsolated: true}
}

// inspectConversationWorkspaceRemoval 是归档接口的只读预检：提前告诉管理面板
// 「为什么暂时不能移除」，避免用户点下去才收到 409。真正删除仍由
// archiveConversationWorkspace 在项目锁内重新校验，这里不执行任何写入。
func (s *Server) inspectConversationWorkspaceRemoval(ctx context.Context, project Project, conversationID, conversationStatus, activeID string, workspace ConversationWorkspace) (bool, string) {
	if workspace.Mode != "isolated_worktree" || workspace.State != "ready" {
		return false, "仅就绪的隔离 Worktree 可以移除"
	}
	if workspace.ID == activeID || workspace.Active {
		return false, "当前正在使用的工作区不能移除"
	}
	if conversationStatus != "idle" {
		return false, "请先停止当前运行，再移除闲置 Worktree"
	}
	if err := rejectActiveSupervisionConversation(ctx, s.db, conversationID); err != nil {
		return false, err.Error()
	}
	expected, err := s.workspacePathIsExpectedForProject(ctx, project, workspace)
	if err != nil {
		return false, "暂时无法确认工作区归属，请稍后重试"
	}
	if !expected {
		return false, "工作区路径不是本会话创建的受控 Worktree"
	}
	handingOff, err := s.conversationHandoffInProgress(ctx, conversationID)
	if err != nil {
		return false, "暂时无法确认会话状态，请稍后重试"
	}
	if handingOff {
		return false, "上下文交接进行中，完成后再移除"
	}
	var activeRuns int
	if err := s.db.QueryRowContext(ctx, `select count(*) from runs r join conversation_workspaces w on w.id=r.workspace_id join conversations c on c.id=w.conversation_id where c.project_id=? and w.path=? and r.status in ('queued','running')`, project.ID, workspace.Path).Scan(&activeRuns); err != nil || activeRuns != 0 {
		return false, "还有运行中的任务正在使用这个 Worktree"
	}
	var otherReferences int
	if err := s.db.QueryRowContext(ctx, `select count(*) from conversation_workspaces w join conversations c on c.id=w.conversation_id where w.id<>? and c.project_id=? and w.path=? and w.state in ('ready','provisioning')`, workspace.ID, project.ID, workspace.Path).Scan(&otherReferences); err != nil {
		return false, "暂时无法确认工作区引用，请稍后重试"
	}
	if otherReferences > 0 {
		return true, ""
	}
	if s.workspaceHasTerminalForPath(ctx, project.ID, workspace.Path) || s.workspaceProjectRunActive(project.ID, workspace.Path) {
		return false, "请先关闭使用这个 Worktree 的终端或停止项目运行"
	}
	runner, repo, err := s.gitRunnerForProject(ctx, project.ID)
	if err != nil {
		return false, "当前项目 Git 状态不可读取，暂时无法移除"
	}
	git, ok := runner.(workspaceGitRunner)
	if !ok {
		return false, "当前运行环境不支持清理隔离 Worktree"
	}
	if _, err := planWorktreeRemoval(ctx, git, repo, workspace.Path, workspace.Branch); err != nil {
		return false, err.Error()
	}
	return true, ""
}

func (s *Server) listConversationWorkspaces(w http.ResponseWriter, r *http.Request) {
	conversationID := chi.URLParam(r, "conversationID")
	var projectID, status, importSource, activeID string
	err := s.db.QueryRowContext(r.Context(), `select c.project_id,coalesce(c.status,''),coalesce(c.import_source_path,''),coalesce(c.active_workspace_id,'') from conversations c where c.id=?`, conversationID).Scan(&projectID, &status, &importSource, &activeID)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusOK, ConversationWorkspaceList{Items: []ConversationWorkspace{}, Capabilities: ConversationWorkspaceCapabilities{CanCreateIsolated: false, CreateReason: "会话不存在或已被删除"}})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	project, err := s.getProjectByID(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusOK, ConversationWorkspaceList{Items: []ConversationWorkspace{}, Capabilities: ConversationWorkspaceCapabilities{CanCreateIsolated: false, CreateReason: "项目不存在或已被删除"}})
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `select w.id,w.conversation_id,w.generation,w.mode,w.path,w.branch,w.base_revision,w.state,w.created_at,w.archived_at,w.id=c.active_workspace_id
		from conversation_workspaces w join conversations c on c.id=w.conversation_id where w.conversation_id=? order by w.generation desc`, conversationID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer rows.Close()
	items := []ConversationWorkspace{}
	for rows.Next() {
		var item ConversationWorkspace
		if err := rows.Scan(&item.ID, &item.ConversationID, &item.Generation, &item.Mode, &item.Path, &item.Branch, &item.BaseRevision, &item.State, &item.CreatedAt, &item.ArchivedAt, &item.Active); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// SQLite 单连接：后续预检会查库，必须先释放列表结果集，不能靠 defer 拖到函数返回。
	if err := rows.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	for index := range items {
		item := &items[index]
		if item.Mode == "isolated_worktree" && item.State == "ready" && !item.Active {
			item.CanRemove, item.RemoveReason = s.inspectConversationWorkspaceRemoval(r.Context(), project, conversationID, status, activeID, *item)
		}
	}
	writeJSON(w, http.StatusOK, ConversationWorkspaceList{
		Items:        items,
		Capabilities: s.conversationWorkspaceCapabilities(r.Context(), conversationID, project, importSource),
	})
}

func conversationWorktreePath(projectPath, projectID, conversationID string, generation int) string {
	return filepath.Join(filepath.Dir(filepath.Clean(projectPath)), ".milevia-workspaces", projectID, conversationID, strconv.Itoa(generation))
}

func conversationWorktreeBranch(conversationID string, generation int) string {
	shortID := conversationID
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	return fmt.Sprintf("milevia/conversation-%s-%d", shortID, generation)
}

func isExpectedConversationWorktree(projectPath, projectID, conversationID string, generation int, path string) bool {
	return sameCleanPath(path, conversationWorktreePath(projectPath, projectID, conversationID, generation))
}

func registeredConversationWorktreePath(ctx context.Context, git workspaceGitRunner, repo, path string) (string, error) {
	output, err := git.runGit(ctx, repo, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", err
	}
	// 工作区可能已不存在，只能通过最近仍存在的父目录消解 Windows 短路径等别名。
	resolved, resolveErr := resolvedWorkspacePath(path)
	for _, field := range strings.Split(string(output), "\x00") {
		rawPath, ok := strings.CutPrefix(field, "worktree ")
		if !ok {
			continue
		}
		registered := filepath.FromSlash(rawPath)
		if sameCleanPath(registered, path) {
			return registered, nil
		}
		if resolveErr == nil {
			if sameCleanPath(registered, resolved) {
				return registered, nil
			}
			actual, err := resolvedWorkspacePath(registered)
			if err == nil && sameCleanPath(actual, resolved) {
				return registered, nil
			}
		}
	}
	return "", resolveErr
}

func conversationBranchExists(ctx context.Context, git workspaceGitRunner, repo, branch string) (bool, error) {
	if err := validateGitRef(branch); err != nil {
		return false, err
	}
	output, err := git.runGit(ctx, repo, "for-each-ref", "--format=%(refname)", "refs/heads/"+branch)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(output)) != "", nil
}

func removeEmptyConversationWorktreeParents(projectPath, projectID, conversationID string) {
	root := filepath.Join(filepath.Dir(filepath.Clean(projectPath)), ".milevia-workspaces")
	current := filepath.Join(root, projectID, conversationID)
	for {
		if err := os.Remove(current); err != nil {
			return
		}
		if sameCleanPath(current, root) {
			return
		}
		current = filepath.Dir(current)
	}
}

type worktreeRemoval struct {
	path, branch string
}

func planWorktreeRemoval(ctx context.Context, git workspaceGitRunner, repo, path, branch string) (worktreeRemoval, error) {
	var plan worktreeRemoval
	if err := guardWSLUncHostAccess(path); err != nil {
		return plan, err
	}
	if _, err := os.Stat(path); err == nil {
		current, err := git.runGit(ctx, path, "symbolic-ref", "--quiet", "HEAD")
		if err != nil || branch == "" || strings.TrimSpace(string(current)) != "refs/heads/"+branch {
			return plan, errors.New("工作区当前分支与创建时不一致，请先切回专用分支")
		}
		dirty, err := git.runGit(ctx, path, "status", "--porcelain")
		if err != nil {
			return plan, fmt.Errorf("无法检查 Worktree 改动: %w", err)
		}
		if len(dirty) != 0 {
			return plan, errors.New("工作区有未提交改动，请先提交或暂存到 stash")
		}
		plan.path = path
	} else if !errors.Is(err, os.ErrNotExist) {
		return plan, fmt.Errorf("无法检查 Worktree 目录: %w", err)
	} else {
		registered, err := registeredConversationWorktreePath(ctx, git, repo, path)
		if err != nil {
			return plan, err
		}
		plan.path = registered
	}
	if branch != "" {
		exists, err := conversationBranchExists(ctx, git, repo, branch)
		if err != nil {
			return plan, err
		}
		if exists {
			if _, err := git.runGit(ctx, repo, "merge-base", "--is-ancestor", "refs/heads/"+branch, "HEAD"); err != nil {
				return plan, errors.New("专用分支尚未合并到当前分支，请先合并或保留改动")
			}
			plan.branch = branch
		}
	}
	return plan, nil
}

func (plan worktreeRemoval) remove(ctx context.Context, git workspaceGitRunner, repo string) error {
	if plan.path != "" {
		if _, err := git.runGit(ctx, repo, "worktree", "remove", plan.path); err != nil {
			return fmt.Errorf("remove isolated workspace: %w", err)
		}
	}
	if plan.branch != "" {
		if _, err := git.runGit(ctx, repo, "branch", "-d", plan.branch); err != nil {
			return fmt.Errorf("remove isolated workspace branch: %w", err)
		}
	}
	return nil
}

// Keep the canonical workspace record while another conversation references its path.
func (s *Server) checkHistoryWorkspace(ctx context.Context, conversationID string) error {
	rows, err := s.db.QueryContext(ctx, `select c.project_id,p.path,w.path,w.generation,w.state from conversation_workspaces w
		join conversations c on c.id=w.conversation_id join projects p on p.id=c.project_id
		where w.conversation_id=? and w.mode='isolated_worktree' and
		(w.state in ('ready','provisioning') or exists (
			select 1 from conversation_workspaces other join conversations oc on oc.id=other.conversation_id
			where oc.project_id=c.project_id and other.path=w.path and other.mode='isolated_worktree' and other.state in ('ready','provisioning')
		))`, conversationID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var projectID, projectPath, path, state string
		var generation int
		if err := rows.Scan(&projectID, &projectPath, &path, &generation, &state); err != nil {
			return err
		}
		if state == "ready" || state == "provisioning" {
			return fmt.Errorf("请先在工作区管理中保存改动、切回项目目录并移除隔离工作区，再删除历史：%s", path)
		}
		// 归档的引用可随会话删除。原始工作区记录仍需保留，供其他会话校验目录归属。
		if isExpectedConversationWorktree(projectPath, projectID, conversationID, generation, path) {
			return fmt.Errorf("其他会话仍引用此隔离工作区，请先在这些会话中移除工作区，再删除原会话历史：%s", path)
		}
	}
	return rows.Err()
}

func (s *Server) removeProjectConversationWorktrees(ctx context.Context, projectID string) error {
	// 分支会话可以共用目录。同一个 Worktree 只申请一次占用、清理一次。
	rows, err := s.db.QueryContext(ctx, `select distinct w.path,w.branch
		from conversation_workspaces w join conversations c on c.id=w.conversation_id
		where c.project_id=? and w.mode='isolated_worktree' and w.state in ('ready','provisioning')`, projectID)
	if err != nil {
		return err
	}
	defer rows.Close()
	type item struct {
		path, branch string
		plan         worktreeRemoval
	}
	items := []item{}
	for rows.Next() {
		var value item
		if err := rows.Scan(&value.path, &value.branch); err != nil {
			return err
		}
		items = append(items, value)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	project, err := s.getProjectByID(ctx, projectID)
	if err != nil {
		return err
	}
	paths := []string{project.Path}
	for _, value := range items {
		paths = append(paths, value.path)
	}
	release, err := s.beginWorkspaceOperationsAtPaths(project, paths, "workspace-cleanup")
	if err != nil {
		return err
	}
	defer release()
	runner, repo, err := s.gitRunnerForProject(ctx, projectID)
	if err != nil {
		return err
	}
	git, ok := runner.(workspaceGitRunner)
	if !ok {
		return errors.New("runner does not support isolated Git worktree cleanup")
	}
	// 在移除第一个目录前检查所有目标。
	for i := range items {
		value := &items[i]
		expected, err := s.workspacePathIsExpectedForProject(ctx, project, ConversationWorkspace{Path: value.path})
		if err != nil || !expected {
			return fmt.Errorf("无法确认隔离工作区归属：%s", value.path)
		}
		value.plan, err = planWorktreeRemoval(ctx, git, repo, value.path, value.branch)
		if err != nil {
			return fmt.Errorf("%s: %w", value.path, err)
		}
	}
	for _, value := range items {
		if err := value.plan.remove(ctx, git, repo); err != nil {
			return err
		}
		removeEmptyConversationWorktreeParents(project.Path, projectID, filepath.Base(filepath.Dir(value.path)))
	}
	return nil
}

func (s *Server) createConversationWorktree(w http.ResponseWriter, r *http.Request) {
	conversationID := chi.URLParam(r, "conversationID")
	if s.rejectCheckpointRewind(w, conversationID) {
		return
	}
	if err := s.rejectImportedConversationCapability(r.Context(), conversationID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	if err := rejectActiveSupervisionConversation(r.Context(), s.db, conversationID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	var project Project
	var conversationProjectID, status string
	err := s.db.QueryRowContext(r.Context(), `select p.id,p.name,p.path,coalesce(nullif(p.runner_id,''),p.runner),p.git_branch,p.claude_ready,p.created_at,coalesce(p.default_profile_id,''),c.project_id,c.status
		from conversations c join projects p on p.id=c.project_id where c.id=?`, conversationID).Scan(&project.ID, &project.Name, &project.Path, &project.Runner, &project.GitBranch, &project.ClaudeReady, &project.CreatedAt, &project.DefaultProfileID, &conversationProjectID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("conversation not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if status != "idle" {
		writeError(w, http.StatusConflict, errors.New("stop the active agent run before creating an isolated workspace"))
		return
	}
	if handingOff, err := s.conversationHandoffInProgress(r.Context(), conversationID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	} else if handingOff {
		writeError(w, http.StatusConflict, errors.New("context handoff is in progress"))
		return
	}
	if !isLocalRunnerID(project.Runner) && project.Runner != "wsl-local" {
		writeError(w, http.StatusConflict, errors.New("isolated conversation workspaces currently require a local runner"))
		return
	}

	s.rememberWorkspaceScope(project.ID, project.Path, project.Runner)
	release, acquired := s.acquireProjectWorkspace(project.ID, "workspace-create:"+conversationID)
	if !acquired {
		writeError(w, http.StatusConflict, s.projectWorkspaceOccupiedError(project.ID))
		return
	}
	defer release()

	gitRunner, repo, err := s.gitRunnerForProject(r.Context(), project.ID)
	if err != nil {
		writeProjectResolveError(w, err)
		return
	}
	runner, ok := gitRunner.(workspaceGitRunner)
	if !ok {
		writeError(w, http.StatusConflict, errors.New("runner does not support isolated Git worktrees"))
		return
	}
	baseBytes, err := runner.runGit(r.Context(), repo, "rev-parse", "HEAD")
	if err != nil {
		writeError(w, http.StatusConflict, errors.New("project is not currently a readable Git repository"))
		return
	}
	baseRevision := strings.TrimSpace(string(baseBytes))
	if baseRevision == "" {
		writeError(w, http.StatusConflict, errors.New("project Git repository has no HEAD commit"))
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	var generation int
	if err := tx.QueryRowContext(r.Context(), `select coalesce(max(generation),0)+1 from conversation_workspaces where conversation_id=?`, conversationID).Scan(&generation); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	path := conversationWorktreePath(project.Path, project.ID, conversationID, generation)
	branch := conversationWorktreeBranch(conversationID, generation)
	if err := validateGitRef(branch); err != nil || !isExpectedConversationWorktree(project.Path, project.ID, conversationID, generation, path) {
		writeError(w, http.StatusInternalServerError, errors.New("could not derive an isolated workspace path"))
		return
	}
	workspace := ConversationWorkspace{ID: uuid.NewString(), ConversationID: conversationID, Generation: generation, Mode: "isolated_worktree", Path: path, Branch: branch, BaseRevision: baseRevision, State: "provisioning", CreatedAt: time.Now().UTC()}
	if _, err := tx.ExecContext(r.Context(), `insert into conversation_workspaces (id,conversation_id,generation,mode,path,branch,base_revision,state,created_at) values (?,?,?,?,?,?,?,?,?)`, workspace.ID, workspace.ConversationID, workspace.Generation, workspace.Mode, workspace.Path, workspace.Branch, workspace.BaseRevision, workspace.State, workspace.CreatedAt); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	releaseTarget, err := s.beginWorkspaceOperationAtPath(project, path, "workspace-create")
	if err != nil {
		_, _ = s.db.ExecContext(r.Context(), `update conversation_workspaces set state='failed' where id=? and state='provisioning'`, workspace.ID)
		writeError(w, http.StatusConflict, err)
		return
	}
	defer releaseTarget()

	gitPath := path
	if project.Runner == "wsl-local" && isWSLUncPath(project.Path) {
		gitPath, _ = uncToWslPath(path, "")
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err == nil {
		_, err = runner.runGit(r.Context(), repo, "worktree", "add", "-b", branch, gitPath, baseRevision)
	}
	if err != nil {
		_, _ = s.db.ExecContext(r.Context(), `update conversation_workspaces set state='failed' where id=? and state='provisioning'`, workspace.ID)
		writeError(w, http.StatusConflict, fmt.Errorf("create isolated conversation workspace: %w", err))
		return
	}
	workspace.State = "ready"
	// The project lease prevents project deletion and another worktree mutation
	// from racing this external Git operation. Recheck ownership before making
	// the provisioning row visible as ready.
	var exists bool
	if err := s.db.QueryRowContext(r.Context(), `select exists(select 1 from conversations c join projects p on p.id=c.project_id where c.id=? and p.id=?)`, conversationID, project.ID).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !exists {
		_, _ = runner.runGit(r.Context(), repo, "worktree", "remove", "--force", gitPath)
		_, _ = runner.runGit(r.Context(), repo, "branch", "-D", branch)
		_, _ = s.db.ExecContext(r.Context(), `delete from conversation_workspaces where id=? and state='provisioning'`, workspace.ID)
		writeError(w, http.StatusConflict, errors.New("conversation was deleted while creating its workspace"))
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `update conversation_workspaces set state='ready' where id=? and state='provisioning'`, workspace.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, workspace)
}

func (s *Server) workspacePathIsExpectedForProject(ctx context.Context, project Project, workspace ConversationWorkspace) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `select w.conversation_id,w.generation from conversation_workspaces w join conversations c on c.id=w.conversation_id where c.project_id=? and w.mode='isolated_worktree' and w.path=?`, project.ID, workspace.Path)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var conversationID string
		var generation int
		if err := rows.Scan(&conversationID, &generation); err != nil {
			return false, err
		}
		if isExpectedConversationWorktree(project.Path, project.ID, conversationID, generation, workspace.Path) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Server) activateConversationWorkspace(w http.ResponseWriter, r *http.Request) {
	conversationID := chi.URLParam(r, "conversationID")
	workspaceID := chi.URLParam(r, "workspaceID")
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	if s.rejectCheckpointRewind(w, conversationID) {
		return
	}
	if err := rejectActiveSupervisionConversation(r.Context(), s.db, conversationID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}

	var status string
	err := s.db.QueryRowContext(r.Context(), `select c.status from conversations c join conversation_workspaces w on w.conversation_id=c.id where c.id=? and w.id=? and w.state='ready'`, conversationID, workspaceID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("conversation workspace not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if status != "idle" {
		writeError(w, http.StatusConflict, errors.New("stop the active agent run before changing the workspace"))
		return
	}
	if handingOff, err := s.conversationHandoffInProgress(r.Context(), conversationID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	} else if handingOff {
		writeError(w, http.StatusConflict, errors.New("context handoff is in progress"))
		return
	}
	if !s.sessionManager.retireForConfiguration(conversationID) {
		writeError(w, http.StatusConflict, errors.New("native agent session is stopping for a workspace change; retry shortly"))
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `update conversations set active_workspace_id=? where id=?`, workspaceID, conversationID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"activeWorkspaceId": workspaceID})
}

// archiveConversationWorkspace removes only a server-derived isolated
// worktree. Run records keep their immutable path snapshot; the directory is
// removed only after every live owner has released it.
func (s *Server) archiveConversationWorkspace(w http.ResponseWriter, r *http.Request) {
	conversationID := chi.URLParam(r, "conversationID")
	workspaceID := chi.URLParam(r, "workspaceID")
	s.projectLifecycleMu.Lock()
	locked := true
	defer func() {
		if locked {
			s.projectLifecycleMu.Unlock()
		}
	}()
	if s.rejectCheckpointRewind(w, conversationID) {
		return
	}
	if err := rejectActiveSupervisionConversation(r.Context(), s.db, conversationID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}

	var project Project
	var workspace ConversationWorkspace
	var activeID, conversationStatus string
	err := s.db.QueryRowContext(r.Context(), `select p.id,p.name,p.path,coalesce(nullif(p.runner_id,''),p.runner),p.git_branch,p.claude_ready,p.created_at,coalesce(p.default_profile_id,''),
		w.id,w.conversation_id,w.generation,w.mode,w.path,w.branch,w.base_revision,w.state,w.created_at,w.archived_at,c.active_workspace_id,c.status
		from conversation_workspaces w join conversations c on c.id=w.conversation_id join projects p on p.id=c.project_id
		where w.id=? and c.id=?`, workspaceID, conversationID).Scan(
		&project.ID, &project.Name, &project.Path, &project.Runner, &project.GitBranch, &project.ClaudeReady, &project.CreatedAt, &project.DefaultProfileID,
		&workspace.ID, &workspace.ConversationID, &workspace.Generation, &workspace.Mode, &workspace.Path, &workspace.Branch, &workspace.BaseRevision, &workspace.State, &workspace.CreatedAt, &workspace.ArchivedAt, &activeID, &conversationStatus,
	)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("conversation workspace not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if workspace.Mode != "isolated_worktree" || workspace.State != "ready" || workspace.ID == activeID {
		writeError(w, http.StatusConflict, errors.New("only a non-active ready isolated workspace can be archived"))
		return
	}
	expectedPath, err := s.workspacePathIsExpectedForProject(r.Context(), project, workspace)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if conversationStatus != "idle" || !expectedPath {
		writeError(w, http.StatusConflict, errors.New("conversation workspace is not safe to archive"))
		return
	}
	if handingOff, err := s.conversationHandoffInProgress(r.Context(), conversationID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	} else if handingOff {
		writeError(w, http.StatusConflict, errors.New("context handoff is in progress"))
		return
	}
	var activeRuns int
	if err := s.db.QueryRowContext(r.Context(), `select count(*) from runs r join conversation_workspaces w on w.id=r.workspace_id join conversations c on c.id=w.conversation_id where c.project_id=? and w.path=? and r.status in ('queued','running')`, project.ID, workspace.Path).Scan(&activeRuns); err != nil || activeRuns != 0 {
		writeError(w, http.StatusConflict, errors.New("stop active runs before archiving this workspace"))
		return
	}
	var otherReferences int
	if err := s.db.QueryRowContext(r.Context(), `select count(*) from conversation_workspaces w join conversations c on c.id=w.conversation_id where w.id<>? and c.project_id=? and w.path=? and w.state in ('ready','provisioning')`, workspace.ID, project.ID, workspace.Path).Scan(&otherReferences); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if otherReferences > 0 {
		// This row is only an alias for another conversation's live directory.
		// Detach it without removing the shared worktree or branch.
		now := time.Now().UTC()
		if _, err := s.db.ExecContext(r.Context(), `update conversation_workspaces set state='archived',archived_at=? where id=? and state='ready'`, now, workspace.ID); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"workspaceId": workspace.ID, "state": "archived"})
		return
	}
	if s.workspaceHasTerminalForPath(r.Context(), project.ID, workspace.Path) || s.workspaceProjectRunActive(project.ID, workspace.Path) {
		writeError(w, http.StatusConflict, errors.New("close terminal and project run before archiving this workspace"))
		return
	}
	// Hold the project lease across the external Git cleanup. Conversation and
	// project deletion use the same lease, so releasing projectLifecycleMu below
	// cannot leave a deleted row or project behind an in-flight worktree removal.
	releaseTarget, err := s.beginWorkspaceOperationAtPath(project, workspace.Path, "workspace-archive")
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	defer releaseTarget()
	s.rememberWorkspaceScope(project.ID, project.Path, project.Runner)
	release, acquired := s.acquireProjectWorkspace(project.ID, "workspace-archive:"+workspace.ID)
	if !acquired {
		writeError(w, http.StatusConflict, s.projectWorkspaceOccupiedError(project.ID))
		return
	}
	defer release()
	s.projectLifecycleMu.Unlock()
	locked = false
	runner, repo, err := s.gitRunnerForProject(r.Context(), project.ID)
	if err != nil {
		writeProjectResolveError(w, err)
		return
	}
	git, ok := runner.(workspaceGitRunner)
	if !ok {
		writeError(w, http.StatusConflict, errors.New("runner does not support isolated Git worktree cleanup"))
		return
	}
	plan, err := planWorktreeRemoval(r.Context(), git, repo, workspace.Path, workspace.Branch)
	if err == nil {
		err = plan.remove(r.Context(), git, repo)
	}
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	s.projectLifecycleMu.Lock()
	locked = true
	removeEmptyConversationWorktreeParents(project.Path, project.ID, conversationID)
	now := time.Now().UTC()
	if _, err := s.db.ExecContext(r.Context(), `update conversation_workspaces set state='archived',archived_at=? where id=? and state='ready'`, now, workspace.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"workspaceId": workspace.ID, "state": "archived"})
}

func (s *Server) workspaceHasTerminal(workspaceID string) bool {
	if s.terminals == nil {
		return false
	}
	s.terminals.mu.Lock()
	defer s.terminals.mu.Unlock()
	for _, terminal := range s.terminals.sessions {
		if terminal.workspaceID == workspaceID {
			return true
		}
	}
	return false
}

func (s *Server) workspaceHasTerminalForPath(ctx context.Context, projectID, workspacePath string) bool {
	rows, err := s.db.QueryContext(ctx, `select w.id from conversation_workspaces w join conversations c on c.id=w.conversation_id where c.project_id=? and w.path=? and w.state in ('ready','provisioning')`, projectID, workspacePath)
	if err != nil {
		return true
	}
	defer rows.Close()
	for rows.Next() {
		var workspaceID string
		if err := rows.Scan(&workspaceID); err != nil {
			return true
		}
		if s.workspaceHasTerminal(workspaceID) {
			return true
		}
	}
	return rows.Err() != nil
}

func (s *Server) workspaceProjectRunActive(projectID, workspacePath string) bool {
	s.runManagersMu.RLock()
	runner := s.runManagers[runManagerKey(projectID, workspacePath)]
	s.runManagersMu.RUnlock()
	if runner == nil {
		return false
	}
	status := runner.LightStatusSnapshot().Status
	return status == RunStatusStarting || status == RunStatusRunning || status == RunStatusStopping
}
