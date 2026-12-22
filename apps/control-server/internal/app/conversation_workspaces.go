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

const conversationWorktreeCleanupTimeout = 5 * time.Second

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
	if err := guardWSLUncHostAccess(workspace.Path); err != nil {
		return false, err.Error()
	}
	pathExists := false
	if _, statErr := os.Stat(workspace.Path); statErr == nil {
		pathExists = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return false, "无法检查 Worktree 目录"
	}
	if pathExists {
		dirty, err := git.runGit(ctx, workspace.Path, "status", "--porcelain")
		if err != nil {
			return false, "无法检查 Worktree 改动"
		}
		if strings.TrimSpace(string(dirty)) != "" {
			return false, "工作区有未提交改动，请先提交或放弃改动"
		}
	}
	// 目录仍存在时按实际目录清理（与归档接口一致）；只有目录已缺失才需要查 Git worktree
	// 注册记录，避免 Windows 8.3 短路径与 git 输出的长路径在比较时误判为未注册。
	registered := pathExists
	if !pathExists {
		registered, err = conversationWorktreeRegistered(ctx, git, repo, workspace.Path)
		if err != nil {
			return false, "无法检查 Worktree 注册信息"
		}
	}
	if workspace.Branch != "" {
		branchExists, err := conversationBranchExists(ctx, git, repo, workspace.Branch)
		if err != nil {
			return false, "无法检查专用分支"
		}
		if branchExists && (pathExists || registered) {
			if _, err := git.runGit(ctx, repo, "merge-base", "--is-ancestor", workspace.Branch, "HEAD"); err != nil {
				return false, "专用分支尚未合并到当前分支，请先合并或保留改动"
			}
		}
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

func conversationWorktreeRegistered(ctx context.Context, git workspaceGitRunner, repo, path string) (bool, error) {
	output, err := git.runGit(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(output), "\n") {
		if strings.HasPrefix(line, "worktree ") && sameCleanPath(filepath.FromSlash(strings.TrimPrefix(line, "worktree ")), path) {
			return true, nil
		}
	}
	return false, nil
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

// removeProjectConversationWorktrees force-removes conversation worktrees as
// part of destructive project deletion. The project itself is being deleted,
// so preserving unmerged conversation branches would only leave unreachable
// Git resources behind.
func (s *Server) removeProjectConversationWorktrees(ctx context.Context, projectID string) error {
	return s.removeConversationWorktrees(ctx, projectID, "")
}

// removeConversationWorktrees force-removes the isolated Git worktrees owned by
// one conversation (or every project conversation when conversationID is empty).
func (s *Server) removeConversationWorktrees(ctx context.Context, projectID, conversationID string) error {
	filter := `where p.id=?`
	args := []any{projectID}
	if conversationID != "" {
		filter += ` and c.id=?`
		args = append(args, conversationID)
	}
	rows, err := s.db.QueryContext(ctx, `select p.path,w.conversation_id,w.generation,w.mode,w.path,w.branch,w.state
		from conversation_workspaces w join conversations c on c.id=w.conversation_id join projects p on p.id=c.project_id
		`+filter+` and w.mode='isolated_worktree'`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type item struct {
		projectPath, conversationID, path, branch, state string
		generation                                       int
	}
	items := []item{}
	for rows.Next() {
		var value item
		var mode string
		if err := rows.Scan(&value.projectPath, &value.conversationID, &value.generation, &mode, &value.path, &value.branch, &value.state); err != nil {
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
	for _, value := range items {
		if !isExpectedConversationWorktree(value.projectPath, projectID, value.conversationID, value.generation, value.path) {
			continue
		}
		// 本机未安装 WSL 时，WSL UNC 工作区不能 stat，也不能交给本机 git
		// （两者都会触发 Windows 拉起 wsl.exe 安装提示）。按"目录已不存在"处理，
		// 只清理台账与分支，不碰路径。
		if err := guardWSLUncHostAccess(value.path); err != nil {
			if value.branch != "" {
				if _, err := git.runGit(ctx, repo, "branch", "-D", value.branch); err != nil {
					if exists, checkErr := conversationBranchExists(ctx, git, repo, value.branch); checkErr != nil || exists {
						return fmt.Errorf("remove project worktree branch: %w", err)
					}
				}
			}
			continue
		}
		if _, statErr := os.Stat(value.path); statErr == nil {
			if _, err := git.runGit(ctx, repo, "worktree", "remove", "--force", value.path); err != nil {
				return fmt.Errorf("remove project worktree: %w", err)
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("inspect project worktree: %w", statErr)
		}
		if value.branch != "" {
			if _, err := git.runGit(ctx, repo, "branch", "-D", value.branch); err != nil {
				// A missing branch is already clean; other failures must be visible.
				if exists, checkErr := conversationBranchExists(ctx, git, repo, value.branch); checkErr != nil || exists {
					return fmt.Errorf("remove project worktree branch: %w", err)
				}
			}
		}
		removeEmptyConversationWorktreeParents(value.projectPath, projectID, value.conversationID)
	}
	_, _ = git.runGit(ctx, repo, "worktree", "prune")
	return nil
}

func (s *Server) createConversationWorktree(w http.ResponseWriter, r *http.Request) {
	conversationID := chi.URLParam(r, "conversationID")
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

	if err := os.MkdirAll(filepath.Dir(path), 0700); err == nil {
		_, err = runner.runGit(r.Context(), repo, "worktree", "add", "-b", branch, path, baseRevision)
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
		_, _ = runner.runGit(r.Context(), repo, "worktree", "remove", "--force", path)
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
	// WSL UNC 工作区在本机未安装 WSL 时，后面的 os.Stat、git worktree/status 都会 stat
	// 该路径，触发 Windows 的 P9Rdr 服务拉起 wsl.exe 安装提示（见 errWSLUncHostAccess）。
	// 明确拒绝并说明原因，而不是把历史数据伪装成"目录不存在"继续走 git 清理。
	if err := guardWSLUncHostAccess(workspace.Path); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	pathExists := false
	if _, statErr := os.Stat(workspace.Path); statErr == nil {
		pathExists = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		writeError(w, http.StatusConflict, fmt.Errorf("inspect isolated workspace: %w", statErr))
		return
	}
	if pathExists {
		if dirty, err := git.runGit(r.Context(), workspace.Path, "status", "--porcelain"); err != nil {
			writeError(w, http.StatusConflict, fmt.Errorf("inspect isolated workspace: %w", err))
			return
		} else if strings.TrimSpace(string(dirty)) != "" {
			writeError(w, http.StatusConflict, errors.New("commit, stash, or discard all workspace changes before archiving"))
			return
		}
	}
	registered := pathExists
	if !pathExists {
		registered, err = conversationWorktreeRegistered(r.Context(), git, repo, workspace.Path)
		if err != nil {
			writeError(w, http.StatusConflict, fmt.Errorf("inspect isolated workspace metadata: %w", err))
			return
		}
	}
	branchExists := false
	if workspace.Branch != "" {
		branchExists, err = conversationBranchExists(r.Context(), git, repo, workspace.Branch)
		if err != nil {
			writeError(w, http.StatusConflict, fmt.Errorf("inspect isolated workspace branch: %w", err))
			return
		}
		if branchExists && (pathExists || registered) {
			if _, err := git.runGit(r.Context(), repo, "merge-base", "--is-ancestor", workspace.Branch, "HEAD"); err != nil {
				writeError(w, http.StatusConflict, errors.New("merge or preserve the isolated workspace branch before archiving"))
				return
			}
		}
	}
	if registered {
		args := []string{"worktree", "remove"}
		if !pathExists {
			// The directory may have been removed by a previous attempt. The
			// expected path is empty, so force only clears stale Git metadata.
			args = append(args, "--force")
		}
		args = append(args, workspace.Path)
		if _, err := git.runGit(r.Context(), repo, args...); err != nil {
			writeError(w, http.StatusConflict, fmt.Errorf("remove isolated workspace: %w", err))
			return
		}
	} else if pathExists {
		writeError(w, http.StatusConflict, errors.New("isolated workspace Git metadata is missing"))
		return
	}
	if !pathExists {
		// A prior interrupted cleanup may have removed the directory but left
		// the linked-worktree record. Prune only missing worktrees before branch
		// deletion so the retry is idempotent.
		if _, err := git.runGit(r.Context(), repo, "worktree", "prune"); err != nil {
			writeError(w, http.StatusConflict, fmt.Errorf("prune removed workspace metadata: %w", err))
			return
		}
	}
	if workspace.Branch != "" && branchExists {
		deleteMode := "-d"
		if !pathExists && !registered {
			// Recovery for a prior partial cleanup: the worktree is already gone,
			// so its branch can no longer be used to recover files.
			deleteMode = "-D"
		}
		if _, err := git.runGit(r.Context(), repo, "branch", deleteMode, workspace.Branch); err != nil {
			writeError(w, http.StatusConflict, fmt.Errorf("remove isolated workspace branch: %w", err))
			return
		}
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
