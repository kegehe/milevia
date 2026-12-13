package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	gitOperationQueued         = "queued"
	gitOperationRunning        = "running"
	gitOperationSucceeded      = "succeeded"
	gitOperationFailed         = "failed"
	gitOperationCancelled      = "cancelled"
	gitOperationNeedsAttention = "needs_attention"
)

// 这几个哨兵存在的唯一理由是给客户端一个**稳定错误码**（见 httpErrorCode）。
//
// 手机端的 Git 面板按失败种类分支（滚动刷新 / 提示"已为你刷新" / 清空选择 / 提示无改动），
// 而它只能从四跳之外拿到一句文案。按文案匹配是错的判据：文案会被翻译、会被改措辞，
// 改了那边不会报错，只会静默失效（docs/41 §15.1 记录过一次真实事故——"工作区被占用"
// 那一档在真实链路上永远不命中，而单测喂原文照样绿）。
//
// 文案本身保持英文不动：它同时是**历史契约**（旧客户端与旧云端仍在按它匹配），
// 换文案要连客户端一起发版；给码是加法，不会让任何已有匹配失效。
var (
	errGitStateChanged = errors.New("Git state changed; refresh the repository")
	errGitNoChanges    = errors.New("there are no eligible Git changes")
	errGitPathsGone    = errors.New("selected Git paths are no longer available")
)

type GitOperation struct {
	ID             string     `json:"id"`
	ProjectID      string     `json:"projectId"`
	WorkspaceID    string     `json:"workspaceId,omitempty"`
	WorkspacePath  string     `json:"workspacePath,omitempty"`
	Type           string     `json:"type"`
	Status         string     `json:"status"`
	RequestSummary string     `json:"requestSummary"`
	BeforeState    string     `json:"beforeState"`
	AfterState     string     `json:"afterState"`
	ErrorCode      string     `json:"errorCode,omitempty"`
	ErrorMessage   string     `json:"errorMessage,omitempty"`
	RequestedAt    time.Time  `json:"requestedAt"`
	StartedAt      *time.Time `json:"startedAt,omitempty"`
	FinishedAt     *time.Time `json:"finishedAt,omitempty"`
}

type gitStateToken struct {
	projectID     string
	workspaceID   string
	workspacePath string
	snapshot      GitSnapshot
	changes       []GitChange
	fingerprints  map[string]string
	expiresAt     time.Time
}

type gitSummaryResponse struct {
	GitSnapshot
	WorkspaceID string    `json:"workspaceId"`
	ObservedAt  time.Time `json:"observedAt"`
	StateToken  string    `json:"stateToken"`
	// Changes 与 summary 随同一个响应返回，避免前端并发请求时把两个时刻拼在一起。
	Changes []GitChange `json:"changes"`
	// ChangesRevision 是"变更清单 + 暂存区对象与模式 + 每个文件指纹"的摘要，给手机端那个**只取 summary**
	// 的后台探针当变化判据用（见 apps/web 的 sameGitSnapshot）。
	//
	// 为什么不能只比 worktree 计数：一个文件恢复干净、另一个文件同时被改，计数一模一样，
	// 清单却换了人。用户看到的是已经恢复干净的那一行（点下去必然撞 409「仓库状态已变化」），
	// 而真正改动的那个文件不在列表里 —— 且因为每次都判"没变"，它会一直错到用户手动刷新。
	// 指纹本来就在本函数里算给 stateToken 用（readGitState），所以这里几乎不额外花钱。
	ChangesRevision string `json:"changesRevision,omitempty"`
}

// gitChangesRevision 把变更清单与每个文件的指纹压成一个短摘要。
//
// 走查一遍"清单可能变了但计数没变"的几种：改名（renamed 计数变了）、
// 暂存 ↔ 未暂存之间搬动（staged/flags 变）、一个文件恢复干净而另一个被改（计数相同）。
// 后一种只有把路径与指纹一起算进来才看得见，所以这里两者都进摘要。
func gitChangesRevision(changes []GitChange, fingerprints map[string]string) string {
	hash := sha256.New()
	for _, change := range changes {
		// 每段**带长度前缀**再进摘要：路径里可能有空格、冒号、甚至分隔符本身，
		// 靠一个分隔符拼接会造出"两份不同清单算出同一个摘要"的歧义，长度前缀不会。
		fingerprint := fingerprints[change.Path]
		fmt.Fprintf(hash, "%d:%s:%t%t%t%t%t%t:%d:%s;", len(change.Path), change.Path,
			change.Staged, change.Modified, change.Untracked, change.Deleted, change.Renamed, change.Conflicted,
			len(fingerprint), fingerprint)
		fmt.Fprintf(hash, "%d:%s:%d:%s;", len(change.OriginalPath), change.OriginalPath,
			len(change.porcelainState), change.porcelainState)
	}
	return hex.EncodeToString(hash.Sum(nil))[:16]
}

func (s *Server) migrateGit(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `create table if not exists git_operations (
	id text primary key,
	project_id text not null references projects(id) on delete cascade,
	workspace_id text not null default '',
	workspace_path text not null default '',
	type text not null,
	status text not null,
	request_summary text not null,
	before_state text not null default '{}',
	after_state text not null default '{}',
	error_code text not null default '',
	error_message text not null default '',
	output_excerpt text not null default '',
	executor_id text,
	lease_until datetime,
	requested_at datetime not null,
	started_at datetime,
	finished_at datetime
);
create index if not exists git_operations_project_requested on git_operations(project_id,requested_at desc);`)
	if err != nil {
		return fmt.Errorf("migrate Git operations: %w", err)
	}
	for _, column := range []struct{ name, definition string }{
		{"workspace_id", "text not null default ''"},
		{"workspace_path", "text not null default ''"},
	} {
		if err := ensureColumn(ctx, s.db, "git_operations", column.name, column.definition); err != nil {
			return fmt.Errorf("migrate Git operations %s: %w", column.name, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `create index if not exists git_operations_workspace_requested on git_operations(project_id,workspace_id,requested_at desc)`); err != nil {
		return fmt.Errorf("index Git operations by workspace: %w", err)
	}
	// Pre-workspace audit records always targeted the project's sole root.
	// Retain that history in the shared workspace after an in-place upgrade.
	if _, err := s.db.ExecContext(ctx, `update git_operations set workspace_path=(select path from projects where projects.id=git_operations.project_id) where workspace_id='' and workspace_path=''`); err != nil {
		return fmt.Errorf("backfill legacy Git operation workspaces: %w", err)
	}
	return nil
}

func (s *Server) recoverGitOperations(ctx context.Context) error {
	now := time.Now().UTC()
	rows, err := s.db.QueryContext(ctx, `select operations.id,operations.type,operations.after_state,projects.id,projects.path from git_operations operations join projects on projects.id=operations.project_id where operations.status in ('queued','running')`)
	if err != nil {
		return fmt.Errorf("list interrupted Git operations: %w", err)
	}
	type interruptedOperation struct {
		id, typ, afterState, projectID, path string
	}
	operations := []interruptedOperation{}
	for rows.Next() {
		var operation interruptedOperation
		if err := rows.Scan(&operation.id, &operation.typ, &operation.afterState, &operation.projectID, &operation.path); err != nil {
			rows.Close()
			return fmt.Errorf("read interrupted Git operation: %w", err)
		}
		operations = append(operations, operation)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close interrupted Git operation list: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate interrupted Git operations: %w", err)
	}
	for _, operation := range operations {
		status, errorCode, errorMessage := gitOperationNeedsAttention, "result_unknown", "控制服务在确认 Git 操作结果前已重启，请刷新并检查工作区。"
		runner, repo, runnerErr := s.gitRunnerForProject(ctx, operation.projectID)
		if runnerErr == nil {
			if operation.typ == "commit" && recoveredGitCommit(ctx, runner, repo, operation.afterState) {
				status, errorCode, errorMessage = gitOperationSucceeded, "", ""
			}
			if operation.typ == "fetch" && recoveredGitFetch(ctx, runner, repo, operation.afterState) {
				status, errorCode, errorMessage = gitOperationSucceeded, "", ""
			}
		}
		if _, err := s.db.ExecContext(ctx, `update git_operations set status=?,error_code=?,error_message=?,finished_at=? where id=? and status in ('queued','running')`, status, errorCode, errorMessage, now, operation.id); err != nil {
			return fmt.Errorf("recover Git operation %s: %w", operation.id, err)
		}
	}
	return nil
}

func recoveredGitFetch(ctx context.Context, runner GitRunner, repo, afterState string) bool {
	var evidence struct {
		RemoteRefs map[string]string `json:"remoteRefs"`
	}
	if json.Unmarshal([]byte(afterState), &evidence) != nil || len(evidence.RemoteRefs) == 0 {
		return false
	}
	for ref, oid := range evidence.RemoteRefs {
		if !strings.HasPrefix(ref, "refs/remotes/") || !isFullGitObjectID(oid) {
			return false
		}
	}
	output, err := runner.runGit(ctx, repo, "for-each-ref", "--format=%(refname)%00%(objectname)%00", "refs/remotes")
	if err != nil {
		return false
	}
	refs := map[string]string{}
	fields := bytes.Split(output, []byte{0})
	for index := 0; index+1 < len(fields); index += 2 {
		ref := strings.TrimSpace(string(fields[index]))
		if ref != "" {
			refs[ref] = strings.TrimSpace(string(fields[index+1]))
		}
	}
	for ref, oid := range evidence.RemoteRefs {
		if refs[ref] != oid {
			return false
		}
	}
	return true
}

func recoveredGitCommit(ctx context.Context, runner GitRunner, repo, afterState string) bool {
	var evidence struct {
		HeadOID string `json:"headOid"`
	}
	if json.Unmarshal([]byte(afterState), &evidence) != nil || !isFullGitObjectID(evidence.HeadOID) {
		return false
	}
	snapshot, err := runner.Snapshot(ctx, repo)
	return err == nil && snapshot.Head.OID == evidence.HeadOID
}

func (s *Server) gitSummary(w http.ResponseWriter, r *http.Request) {
	workspace, err := s.resolveGitWorkspace(r)
	if err != nil {
		writeProjectResolveError(w, err)
		return
	}
	runner, repo, ok := s.gitRunnerForResolvedWorkspace(r.Context(), w, workspace)
	if !ok {
		return
	}
	if r.URL.Query().Get("view") == "overview" {
		snapshot, changes, err := readGitSnapshotAndChanges(r.Context(), runner, repo)
		if err != nil {
			s.writeGitReadError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, gitSummaryResponse{GitSnapshot: snapshot, WorkspaceID: workspace.Workspace.ID, ObservedAt: time.Now().UTC(), Changes: changes})
		return
	}
	snapshot, changes, fingerprints, err := readGitState(r.Context(), runner, repo)
	if err != nil {
		s.writeGitReadError(w, err)
		return
	}
	observedAt := time.Now().UTC()
	token := s.issueGitStateToken(chi.URLParam(r, "projectID"), workspace.Workspace.ID, workspace.Workspace.Path, snapshot, changes, fingerprints, observedAt)
	writeJSON(w, http.StatusOK, gitSummaryResponse{GitSnapshot: snapshot, WorkspaceID: workspace.Workspace.ID, ObservedAt: observedAt, StateToken: token, ChangesRevision: gitChangesRevision(changes, fingerprints), Changes: changes})
}

// gitInit 在项目目录初始化一个 Git 仓库（git init -b main）。
//
// 与其它 Git 写操作不同，init 面向**尚无仓库状态**的场景（非 git / 空目录项目），
// 没有既有的 stateToken 或工作区租约可验，故不走 executeGitOperationForWorkspace；
// 用 gitRunnerForProject（仅依赖 projectID，不依赖 workspace）解析仓库路径，
// 适合全新空项目。操作是幂等的：已是仓库时 git init 返回成功。
// 成功后把探测到的分支名写回项目行，供列表/标签页/工作台一致显示。
func (s *Server) gitInit(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	// Git 初始化可能是本地、WSL 或 SSH 操作，不能持有全局生命周期锁跨越
	// 外部命令；项目工作区租约已经足够串行同一项目的工作区写入。
	releaseWorkspace, acquired := s.acquireProjectWorkspace(projectID, "git-init")
	if !acquired {
		writeError(w, http.StatusConflict, errors.New("项目工作区正在被其他任务占用，请稍候再试"))
		return
	}
	defer releaseWorkspace()
	runner, repo, err := s.gitRunnerForProject(r.Context(), projectID)
	if err != nil {
		writeProjectResolveError(w, err)
		return
	}
	if _, err := runner.runGit(r.Context(), repo, "init", "-b", "main"); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("git init: %w", err))
		return
	}
	// unborn HEAD 时 symbolic-ref 仍返回初始分支名（main）。
	branch := ""
	if out, err := runner.runGit(r.Context(), repo, "symbolic-ref", "--short", "HEAD"); err == nil {
		branch = strings.TrimSpace(string(out))
	}
	if branch == "" {
		branch = "非 Git 目录"
	}
	if _, err := s.db.ExecContext(r.Context(), `update projects set git_branch=? where id=?`, branch, projectID); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("update project git branch: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"gitBranch": branch, "gitReady": true})
}

func (s *Server) gitChanges(w http.ResponseWriter, r *http.Request) {
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return
	}
	changes, err := runner.Changes(r.Context(), repo)
	if err != nil {
		s.writeGitReadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, changes)
}

func (s *Server) gitDiff(w http.ResponseWriter, r *http.Request) {
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return
	}
	path := r.URL.Query().Get("path")
	stage := GitDiffStage(r.URL.Query().Get("stage"))
	if stage == "" {
		stage = gitDiffWorktree
	}
	if err := validateGitPath(path); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if stage != gitDiffWorktree && stage != gitDiffIndex {
		writeError(w, http.StatusBadRequest, errors.New("unsupported Git diff stage"))
		return
	}
	changes, err := runner.Changes(r.Context(), repo)
	if err != nil {
		s.writeGitReadError(w, err)
		return
	}
	var selected *GitChange
	for index := range changes {
		if changes[index].Path == path {
			selected = &changes[index]
			break
		}
	}
	if selected == nil || (stage == gitDiffIndex && !selected.Staged) || (stage == gitDiffWorktree && !(selected.Modified || selected.Untracked || selected.Deleted || selected.Renamed || selected.Conflicted)) {
		writeError(w, http.StatusBadRequest, errors.New("Git path is not available in the selected change set"))
		return
	}
	if selected.Untracked && stage == gitDiffWorktree {
		content, err := readUntrackedGitContent(runner, repo, path)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"path": path, "stage": string(stage), "content": content})
		return
	}
	diff, err := runner.Diff(r.Context(), repo, path, stage)
	if err != nil {
		s.writeGitReadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": path, "stage": string(stage), "content": diff})
}

func (s *Server) gitStage(w http.ResponseWriter, r *http.Request) {
	s.gitPathsMutation(w, r, "stage", func(ctx context.Context, runner GitRunner, repo string, paths []string) error {
		return runner.Stage(ctx, repo, paths)
	})
}

// gitStageAllFast stages only paths observed by the validated state token.
// Files created by the AI after validation remain in the worktree.
func (s *Server) gitStageAllFast(w http.ResponseWriter, r *http.Request) {
	var input struct {
		StateToken string `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	runner, projectID, repo, state, release, ok := s.gitIndexMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	hasChanges := false
	for _, change := range state.changes {
		if change.Modified || change.Untracked || change.Deleted || change.Renamed || change.Conflicted {
			hasChanges = true
			break
		}
	}
	if !hasChanges {
		writeError(w, http.StatusConflict, errGitNoChanges)
		return
	}
	paths := make([]string, 0, len(state.changes))
	for _, change := range state.changes {
		if change.Modified || change.Untracked || change.Deleted || change.Renamed || change.Conflicted {
			paths = append(paths, change.Path)
		}
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "stage_all", "全部暂存", state.snapshot, func(runner GitRunner) error {
		return runner.Stage(r.Context(), repo, paths)
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) gitUnstage(w http.ResponseWriter, r *http.Request) {
	s.gitPathsMutation(w, r, "unstage", func(ctx context.Context, runner GitRunner, repo string, paths []string) error {
		return runner.Unstage(ctx, repo, paths)
	})
}

func (s *Server) gitStageAll(w http.ResponseWriter, r *http.Request) {
	s.gitAllPathsMutation(w, r, "stage", "全部暂存", func(change GitChange) bool {
		return change.Modified || change.Untracked || change.Deleted || change.Renamed || change.Conflicted
	}, func(ctx context.Context, runner GitRunner, repo string, paths []string) error {
		return runner.Stage(ctx, repo, paths)
	})
}

func (s *Server) gitUnstageAll(w http.ResponseWriter, r *http.Request) {
	s.gitAllPathsMutation(w, r, "unstage", "全部取消暂存", func(change GitChange) bool {
		return change.Staged
	}, func(ctx context.Context, runner GitRunner, repo string, paths []string) error {
		return runner.Unstage(ctx, repo, paths)
	})
}

// expandUnstagePaths 把"取消暂存"的路径扩展到改名的两端。
//
// 索引里的一次改名是两条记录：新路径添加 + 旧路径删除。只对新路径执行 restore --staged，
// 旧路径的删除会留在暂存区，下一次提交就可能把它意外带上。这里把同类改名的旧路径一并传入。
// 仅当索引侧状态确为 R（索引内改名）时才展开：若只是工作区改名（索引侧为 M 或 .），
// 旧路径并不在索引里，传进 restore 会因 pathspec 不匹配让整条命令失败。
func expandUnstagePaths(changes []GitChange, paths []string) []string {
	originalPaths := make(map[string]string)
	for _, change := range changes {
		if change.Staged && change.Renamed && change.OriginalPath != "" && gitIndexStatus(change) == 'R' {
			originalPaths[change.Path] = change.OriginalPath
		}
	}
	if len(originalPaths) == 0 {
		return paths
	}
	expanded := make([]string, 0, len(paths)*2)
	seen := make(map[string]bool, len(paths)*2)
	for _, path := range paths {
		if !seen[path] {
			seen[path] = true
			expanded = append(expanded, path)
		}
		if original, ok := originalPaths[path]; ok && !seen[original] {
			seen[original] = true
			expanded = append(expanded, original)
		}
	}
	return expanded
}

// gitIndexStatus 返回 porcelain v2 记录中的索引侧状态字符（XY 中的 X）。
func gitIndexStatus(change GitChange) byte {
	fields := strings.SplitN(change.porcelainState, " ", 3)
	if len(fields) < 3 || len(fields[1]) != 2 {
		return 0
	}
	return fields[1][0]
}

func (s *Server) gitAllPathsMutation(w http.ResponseWriter, r *http.Request, typ, label string, eligible func(GitChange) bool, execute func(context.Context, GitRunner, string, []string) error) {
	var input struct {
		StateToken string `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	runner, projectID, repo, state, release, ok := s.gitIndexMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	paths := make([]string, 0, len(state.changes))
	for _, change := range state.changes {
		if eligible(change) {
			paths = append(paths, change.Path)
		}
	}
	if len(paths) == 0 {
		writeError(w, http.StatusConflict, errGitNoChanges)
		return
	}
	summary := fmt.Sprintf("%s（%d 个文件）", label, len(paths))
	if typ == "unstage" {
		paths = expandUnstagePaths(state.changes, paths)
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, typ, summary, state.snapshot, func(runner GitRunner) error {
		return execute(r.Context(), runner, repo, paths)
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) gitPathsMutation(w http.ResponseWriter, r *http.Request, typ string, execute func(context.Context, GitRunner, string, []string) error) {
	var input struct {
		Paths      []string `json:"paths"`
		StateToken string   `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	if len(input.Paths) == 0 || len(input.Paths) > 100 {
		writeError(w, http.StatusBadRequest, errors.New("between 1 and 100 Git paths are required"))
		return
	}
	for _, path := range input.Paths {
		if err := validateGitPath(path); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	runner, projectID, repo, state, release, ok := s.gitIndexMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	available := map[string]GitChange{}
	for _, change := range state.changes {
		available[change.Path] = change
	}
	for _, path := range input.Paths {
		change, found := available[path]
		if !found || (typ == "stage" && !(change.Modified || change.Untracked || change.Deleted || change.Renamed || change.Conflicted)) || (typ == "unstage" && !change.Staged) {
			writeError(w, http.StatusConflict, errGitPathsGone)
			return
		}
	}
	paths := input.Paths
	if typ == "unstage" {
		paths = expandUnstagePaths(state.changes, paths)
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, typ, strings.Join(paths, ", "), state.snapshot, func(runner GitRunner) error {
		return execute(r.Context(), runner, repo, paths)
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) gitCommit(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Message    string `json:"message"`
		StateToken string `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	message := strings.TrimSpace(input.Message)
	if message == "" || utf8.RuneCountInString(message) > 4000 || strings.ContainsRune(message, 0) {
		writeError(w, http.StatusBadRequest, errors.New("Git commit message must be between 1 and 4000 characters"))
		return
	}
	if firstLine := strings.Split(message, "\n")[0]; utf8.RuneCountInString(firstLine) > 72 {
		writeError(w, http.StatusBadRequest, errors.New("Git commit subject must be at most 72 characters"))
		return
	}
	runner, projectID, repo, state, release, ok := s.gitMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	hasStaged := false
	for _, change := range state.changes {
		if change.Conflicted {
			writeError(w, http.StatusConflict, errors.New("resolve Git conflicts before committing"))
			return
		}
		hasStaged = hasStaged || change.Staged
	}
	if !hasStaged {
		writeError(w, http.StatusConflict, errors.New("there are no staged Git changes to commit"))
		return
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "commit", message, state.snapshot, func(runner GitRunner) error {
		return runner.Commit(r.Context(), repo, message)
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

// gitAmendCommit 修改最近一次提交（commit --amend）。
func (s *Server) gitAmendCommit(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Message    string `json:"message"`
		StateToken string `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	message := strings.TrimSpace(input.Message)
	if message == "" || utf8.RuneCountInString(message) > 4000 || strings.ContainsRune(message, 0) {
		writeError(w, http.StatusBadRequest, errors.New("Git commit message must be between 1 and 4000 characters"))
		return
	}
	if firstLine := strings.Split(message, "\n")[0]; utf8.RuneCountInString(firstLine) > 72 {
		writeError(w, http.StatusBadRequest, errors.New("Git commit subject must be at most 72 characters"))
		return
	}
	runner, projectID, repo, state, release, ok := s.gitMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	if !hasGitHead(state.snapshot) {
		writeError(w, http.StatusConflict, errors.New("repository has no commit to amend"))
		return
	}
	for _, change := range state.changes {
		if change.Conflicted {
			writeError(w, http.StatusConflict, errors.New("resolve Git conflicts before amending"))
			return
		}
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "commit_amend", message, state.snapshot, func(runner GitRunner) error {
		return runner.AmendCommit(r.Context(), repo, message)
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) gitDiscard(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Paths            []string `json:"paths"`
		Mode             string   `json:"mode"`
		IncludeUntracked bool     `json:"includeUntracked"`
		StateToken       string   `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Mode != "worktree" && input.Mode != "all" {
		writeError(w, http.StatusBadRequest, errors.New("unsupported Git discard mode"))
		return
	}
	if len(input.Paths) > 100 {
		writeError(w, http.StatusBadRequest, errors.New("at most 100 Git paths are allowed"))
		return
	}
	for _, path := range input.Paths {
		if err := validateGitPath(path); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	runner, projectID, repo, state, release, ok := s.gitMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	if input.Mode == "worktree" {
		if len(input.Paths) == 0 {
			writeError(w, http.StatusBadRequest, errors.New("at least one Git path is required"))
			return
		}
		available := map[string]GitChange{}
		for _, change := range state.changes {
			available[change.Path] = change
		}
		tracked, untracked := make([]string, 0, len(input.Paths)), make([]string, 0)
		for _, path := range input.Paths {
			change, found := available[path]
			if !found || change.Conflicted {
				writeError(w, http.StatusConflict, errors.New("selected Git paths cannot be restored from the index"))
				return
			}
			if change.Untracked {
				if !input.IncludeUntracked {
					writeError(w, http.StatusConflict, errors.New("explicit confirmation is required to remove untracked Git paths"))
					return
				}
				untracked = append(untracked, path)
				continue
			}
			if !(change.Modified || change.Deleted || change.Renamed) {
				writeError(w, http.StatusConflict, errors.New("selected Git paths cannot be restored from the index"))
				return
			}
			tracked = append(tracked, path)
		}
		if err := runner.ValidateUntrackedRemoval(repo, untracked); err != nil {
			writeError(w, http.StatusConflict, errors.New("untracked Git paths changed; refresh the repository"))
			return
		}
		result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "discard_worktree", strings.Join(input.Paths, ", "), state.snapshot, func(runner GitRunner) error {
			if len(tracked) > 0 {
				if err := runner.RestoreWorktree(r.Context(), repo, tracked); err != nil {
					return err
				}
			}
			if len(untracked) == 0 {
				return nil
			}
			if err := runner.RemoveUntracked(repo, untracked); err != nil {
				if len(tracked) > 0 {
					return partiallyAppliedGitError(err)
				}
				return err
			}
			return nil
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusAccepted, result)
		return
	}
	if len(input.Paths) != 0 {
		writeError(w, http.StatusBadRequest, errors.New("discard all does not accept individual Git paths"))
		return
	}
	tracked, untracked := make([]string, 0, len(state.changes)), make([]string, 0)
	for _, change := range state.changes {
		if change.Conflicted {
			writeError(w, http.StatusConflict, errors.New("resolve Git conflicts before discarding all changes"))
			return
		}
		if change.Untracked {
			untracked = append(untracked, change.Path)
		} else {
			tracked = append(tracked, change.Path)
		}
	}
	if len(tracked) == 0 && (!input.IncludeUntracked || len(untracked) == 0) {
		writeError(w, http.StatusConflict, errors.New("there are no Git changes eligible for discard"))
		return
	}
	summary := fmt.Sprintf("丢弃全部未提交改动（%d 个文件）", len(tracked))
	if input.IncludeUntracked {
		summary = fmt.Sprintf("丢弃全部未提交改动及 %d 个未跟踪文件", len(untracked))
	}
	initial := !hasGitHead(state.snapshot)
	removalPaths := append([]string{}, untracked...)
	if initial {
		removalPaths = append(removalPaths, tracked...)
	}
	if err := runner.ValidateUntrackedRemoval(repo, removalPaths); err != nil {
		writeError(w, http.StatusConflict, errors.New("untracked Git paths changed; refresh the repository"))
		return
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "discard_all", summary, state.snapshot, func(runner GitRunner) error {
		if initial {
			if err := runner.DiscardInitialChanges(r.Context(), repo, tracked); err != nil {
				return err
			}
			if input.IncludeUntracked {
				if err := runner.RemoveUntracked(repo, untracked); err != nil {
					if len(tracked) > 0 {
						return partiallyAppliedGitError(err)
					}
					return err
				}
			}
			return nil
		}
		if err := runner.RestoreAll(r.Context(), repo, tracked); err != nil {
			return err
		}
		if input.IncludeUntracked {
			if err := runner.RemoveUntracked(repo, untracked); err != nil {
				if len(tracked) > 0 {
					return partiallyAppliedGitError(err)
				}
				return err
			}
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) gitFetch(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Remote     string `json:"remote"`
		StateToken string `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Remote == "" {
		input.Remote = "origin"
	}
	if err := validateGitRef(input.Remote); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	runner, projectID, repo, state, release, ok := s.gitMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "fetch",
		fmt.Sprintf("fetch %s", input.Remote), state.snapshot, func(runner GitRunner) error {
			return runner.Fetch(r.Context(), repo, input.Remote)
		})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) gitPull(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Remote     string `json:"remote"`
		Branch     string `json:"branch"`
		StateToken string `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Remote == "" {
		input.Remote = "origin"
	}
	if input.Branch == "" {
		writeError(w, http.StatusBadRequest, errors.New("branch is required"))
		return
	}
	if err := validateGitRef(input.Remote); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := validateGitRef(input.Branch); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	runner, projectID, repo, state, release, ok := s.gitMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	if !hasGitHead(state.snapshot) {
		writeError(w, http.StatusConflict, errors.New("repository has no commit to pull against"))
		return
	}
	if state.snapshot.Head.Detached || state.snapshot.Head.Branch == "" {
		writeError(w, http.StatusConflict, errors.New("detached HEAD cannot pull"))
		return
	}
	for _, change := range state.changes {
		if change.Conflicted {
			writeError(w, http.StatusConflict, errors.New("resolve Git conflicts before pulling"))
			return
		}
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "pull",
		fmt.Sprintf("pull %s %s", input.Remote, input.Branch), state.snapshot, func(runner GitRunner) error {
			return runner.Pull(r.Context(), repo, input.Remote, input.Branch)
		})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) gitPush(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Remote      string `json:"remote"`
		Branch      string `json:"branch"`
		SetUpstream bool   `json:"setUpstream"`
		StateToken  string `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Remote == "" {
		input.Remote = "origin"
	}
	if input.Branch == "" {
		writeError(w, http.StatusBadRequest, errors.New("branch is required"))
		return
	}
	if err := validateGitRef(input.Remote); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := validateGitRef(input.Branch); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	runner, projectID, repo, state, release, ok := s.gitMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	for _, change := range state.changes {
		if change.Conflicted {
			writeError(w, http.StatusConflict, errors.New("resolve Git conflicts before pushing"))
			return
		}
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "push",
		fmt.Sprintf("push %s %s", input.Remote, input.Branch), state.snapshot, func(runner GitRunner) error {
			return runner.Push(r.Context(), repo, input.Remote, input.Branch, input.SetUpstream)
		})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) gitCreateBranch(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name       string `json:"name"`
		StartPoint string `json:"startPoint"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Name == "" || utf8.RuneCountInString(input.Name) > 200 {
		writeError(w, http.StatusBadRequest, errors.New("branch name is required and must be under 200 characters"))
		return
	}
	if err := validateGitRef(input.Name); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if input.StartPoint != "" {
		if err := validateGitRef(input.StartPoint); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	projectID := chi.URLParam(r, "projectID")
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return
	}
	workspace, err := s.resolveRequestWorkspaceFromRequest(r)
	if err != nil {
		writeProjectResolveError(w, err)
		return
	}
	workspaceKey := workspaceLeaseKey(workspace.Project, workspace.Workspace)
	release, acquired := s.acquireWorkspace(workspaceKey, "git:"+uuid.NewString())
	if !acquired {
		writeError(w, http.StatusConflict, s.workspaceOccupiedError(workspaceKey))
		return
	}
	defer release()
	snapshot, _, _, err := readGitState(r.Context(), runner, repo)
	if err != nil {
		writeError(w, http.StatusConflict, errors.New("Git repository state is unavailable"))
		return
	}
	summary := fmt.Sprintf("创建分支 %s", input.Name)
	if input.StartPoint != "" {
		summary = fmt.Sprintf("创建分支 %s（基于 %s）", input.Name, input.StartPoint)
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, workspace.Workspace.ID, workspace.Workspace.Path, repo, "create_branch",
		summary, snapshot, func(runner GitRunner) error {
			return runner.CreateBranch(r.Context(), repo, input.Name, input.StartPoint)
		})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) gitSwitchBranch(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Branch     string `json:"branch"`
		Remote     bool   `json:"remote"`
		StateToken string `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Branch == "" {
		writeError(w, http.StatusBadRequest, errors.New("branch is required"))
		return
	}
	if err := validateGitRef(input.Branch); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	runner, projectID, repo, state, release, ok := s.gitMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	if state.snapshot.Head.Branch == input.Branch && !state.snapshot.Head.Detached {
		writeError(w, http.StatusConflict, errors.New("already on the target branch"))
		return
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "switch_branch",
		fmt.Sprintf("切换到 %s", input.Branch), state.snapshot, func(runner GitRunner) error {
			if input.Remote {
				separator := strings.IndexByte(input.Branch, '/')
				if separator <= 0 || separator == len(input.Branch)-1 {
					return errors.New("remote branch must include a remote name")
				}
				local := input.Branch[separator+1:]
				branches, err := runner.Branches(r.Context(), repo)
				if err != nil {
					return err
				}
				for _, branch := range branches {
					if !branch.Remote && branch.Name == local {
						return runner.SwitchBranch(r.Context(), repo, local)
					}
				}
				return runner.CheckoutRemoteBranch(r.Context(), repo, local, input.Branch)
			}
			return runner.SwitchBranch(r.Context(), repo, input.Branch)
		})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

// gitConflicts 返回冲突操作上下文与冲突文件清单（冲突解决视图的数据源）。
func (s *Server) gitConflicts(w http.ResponseWriter, r *http.Request) {
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return
	}
	overview, err := runner.ConflictOverview(r.Context(), repo)
	if err != nil {
		s.writeGitReadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

// gitConflictContent 返回单个冲突文件的三方内容与工作区内容。
func (s *Server) gitConflictContent(w http.ResponseWriter, r *http.Request) {
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return
	}
	path := r.URL.Query().Get("path")
	if err := validateGitPath(path); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	detail, err := runner.ConflictContent(r.Context(), repo, path)
	if err != nil {
		if errors.Is(err, errGitPathNotInConflict) {
			writeError(w, http.StatusConflict, errors.New("该文件已不在冲突状态，请刷新后重试"))
			return
		}
		s.writeGitReadError(w, err)
		return
	}
	project, err := s.getProjectByID(r.Context(), chi.URLParam(r, "projectID"))
	if err != nil {
		writeError(w, http.StatusNotFound, errors.New("project not found"))
		return
	}
	project.Path = repo
	detail.SuggestionAgents = s.conflictSuggestionAgents(project)
	writeJSON(w, http.StatusOK, detail)
}

// gitConflictResolve 将一个冲突文件标记为已解决（采用一侧 / 删除 / 手工内容）。
func (s *Server) gitConflictResolve(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Path       string  `json:"path"`
		Action     string  `json:"action"`
		Content    *string `json:"content"`
		StateToken string  `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	if err := validateGitPath(input.Path); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if input.Action != "ours" && input.Action != "theirs" && input.Action != "delete" && input.Action != "working" {
		writeError(w, http.StatusBadRequest, errors.New("unsupported conflict resolve action"))
		return
	}
	if input.Action == "working" && input.Content != nil && len(*input.Content) > gitOutputLimit {
		writeError(w, http.StatusBadRequest, errors.New("resolved content exceeds the size limit"))
		return
	}
	runner, projectID, repo, state, release, ok := s.gitMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	available := false
	for _, change := range state.changes {
		if change.Path == input.Path && change.Conflicted {
			available = true
			break
		}
	}
	if !available {
		writeError(w, http.StatusConflict, errors.New("Git path is no longer in conflict"))
		return
	}
	var content []byte
	if input.Content != nil {
		content = []byte(*input.Content)
	}
	summary := "解决冲突：" + input.Path
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "resolve_conflict", summary, state.snapshot, func(runner GitRunner) error {
		return runner.ResolveConflict(r.Context(), repo, input.Path, input.Action, content)
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

// gitConflictAbort 中止当前进行中的合并/变基/cherry-pick/revert。
func (s *Server) gitConflictAbort(w http.ResponseWriter, r *http.Request) {
	var input struct {
		StateToken string `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	runner, projectID, repo, state, release, ok := s.gitMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "conflict_abort", "中止当前合并/变基操作", state.snapshot, func(runner GitRunner) error {
		return runner.AbortConflict(r.Context(), repo)
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

// gitConflictContinue 在所有冲突文件解决后完成当前操作（merge 提交 / rebase|cPick --continue）。
func (s *Server) gitConflictContinue(w http.ResponseWriter, r *http.Request) {
	var input struct {
		StateToken string `json:"stateToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	runner, projectID, repo, state, release, ok := s.gitMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	for _, change := range state.changes {
		if change.Conflicted {
			writeError(w, http.StatusConflict, errors.New("仍有未解决的冲突文件"))
			return
		}
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, "conflict_continue", "完成当前合并/变基操作", state.snapshot, func(runner GitRunner) error {
		return runner.FinishConflict(r.Context(), repo)
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) gitIndexMutationState(w http.ResponseWriter, r *http.Request, stateToken string) (GitRunner, string, string, gitStateToken, func(), bool) {
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return nil, "", "", gitStateToken{}, nil, false
	}
	projectID := chi.URLParam(r, "projectID")
	workspace, err := s.resolveRequestWorkspaceFromRequest(r)
	if err != nil {
		writeProjectResolveError(w, err)
		return nil, "", "", gitStateToken{}, nil, false
	}
	workspaceKey := workspaceLeaseKey(workspace.Project, workspace.Workspace)
	releaseIndex, indexAcquired := s.acquireGitIndexLock(workspaceKey)
	if !indexAcquired {
		writeError(w, http.StatusConflict, &projectWorkspaceOccupiedError{owner: "git:index"})
		return nil, "", "", gitStateToken{}, nil, false
	}
	s.mu.Lock()
	lease := s.projectWorkspaceLeases[workspaceKey]
	// 项目删除与 AI 运行共享租约时 owner 可能仍是 AI；teardown 必须单独挡 Git，
	// 否则删除正在清理 worktree 时还能开始 stage/commit。
	blocked := lease != nil && (lease.teardown || !isAIWorkspaceOwner(lease.owner))
	if !blocked {
		if s.gitIndexActive == nil {
			s.gitIndexActive = map[string]bool{}
		}
		s.gitIndexActive[workspaceKey] = true
	}
	s.mu.Unlock()
	if blocked {
		releaseIndex()
		writeError(w, http.StatusConflict, s.workspaceOccupiedError(workspaceKey))
		return nil, "", "", gitStateToken{}, nil, false
	}
	release := func() {
		s.mu.Lock()
		delete(s.gitIndexActive, workspaceKey)
		s.mu.Unlock()
		releaseIndex()
	}
	state, err := s.validateGitStateToken(r.Context(), runner, projectID, workspace.Workspace.ID, repo, stateToken)
	if err != nil {
		release()
		writeError(w, http.StatusConflict, err)
		return nil, "", "", gitStateToken{}, nil, false
	}
	return runner, projectID, repo, state, release, true
}

func isAIWorkspaceOwner(owner string) bool {
	return strings.HasPrefix(owner, "conversation:") || strings.HasPrefix(owner, "run:")
}

// projectDeleteWorkspaceOwner 是项目删除持有工作区租约时的 owner。
const projectDeleteWorkspaceOwner = "project-delete"

// workspaceLeaseCompatible 判断两个 owner 能否同时持有同一工作区租约。
//
// AI 运行之间共享（多个会话本来就会并发编辑同一目录）。项目删除是收尾操作：
// 它会先取消、停止该项目的运行，再在后台等进程退出，因此必须能在 AI 运行仍
// 持有租约时推进 —— 否则用户得先等任务跑完才能删项目（见
// TestDeleteProjectStopsActiveAgentRun）。Git / 文件 / 分析等改写类操作仍互斥。
func workspaceLeaseCompatible(existing, requested string) bool {
	if existing == requested {
		return true
	}
	if isAIWorkspaceOwner(existing) && isAIWorkspaceOwner(requested) {
		return true
	}
	return requested == projectDeleteWorkspaceOwner && isAIWorkspaceOwner(existing)
}

func (s *Server) gitMutationState(w http.ResponseWriter, r *http.Request, stateToken string) (GitRunner, string, string, gitStateToken, func(), bool) {
	workspace, err := s.resolveGitWorkspace(r)
	if err != nil {
		writeProjectResolveError(w, err)
		return nil, "", "", gitStateToken{}, nil, false
	}
	runner, repo, ok := s.gitRunnerForResolvedWorkspace(r.Context(), w, workspace)
	if !ok {
		return nil, "", "", gitStateToken{}, nil, false
	}
	projectID := workspace.Project.ID
	workspaceKey := workspaceLeaseKey(workspace.Project, workspace.Workspace)
	release, acquired := s.acquireWorkspace(workspaceKey, "git:"+uuid.NewString())
	if !acquired {
		writeError(w, http.StatusConflict, s.workspaceOccupiedError(workspaceKey))
		return nil, "", "", gitStateToken{}, nil, false
	}
	releaseIndex, indexAcquired := s.acquireGitIndexLock(workspaceKey)
	if !indexAcquired {
		release()
		writeError(w, http.StatusConflict, &projectWorkspaceOccupiedError{owner: "git:index"})
		return nil, "", "", gitStateToken{}, nil, false
	}
	state, err := s.validateGitStateToken(r.Context(), runner, projectID, workspace.Workspace.ID, repo, stateToken)
	if err != nil {
		releaseIndex()
		release()
		writeError(w, http.StatusConflict, err)
		return nil, "", "", gitStateToken{}, nil, false
	}
	return runner, projectID, repo, state, func() { releaseIndex(); release() }, true
}

type gitOperationResult struct {
	OperationID  string `json:"operationId"`
	Status       string `json:"status"`
	ErrorMessage string `json:"errorMessage,omitempty"`
}

func (s *Server) executeGitOperation(ctx context.Context, runner GitRunner, projectID, repo, typ, summary string, before GitSnapshot, execute func(GitRunner) error) (gitOperationResult, error) {
	return s.executeGitOperationForWorkspace(ctx, runner, projectID, "", "", repo, typ, summary, before, execute)
}

func (s *Server) executeGitOperationForWorkspace(ctx context.Context, runner GitRunner, projectID, workspaceID, workspacePath, repo, typ, summary string, before GitSnapshot, execute func(GitRunner) error) (gitOperationResult, error) {
	now := time.Now().UTC()
	beforeState, _ := json.Marshal(before)
	operation := GitOperation{ID: uuid.NewString(), ProjectID: projectID, WorkspaceID: workspaceID, WorkspacePath: workspacePath, Type: typ, Status: gitOperationQueued, RequestSummary: summary, RequestedAt: now}
	if _, err := s.db.ExecContext(ctx, `insert into git_operations (id,project_id,workspace_id,workspace_path,type,status,request_summary,before_state,requested_at) values (?,?,?,?,?,?,?,?,?)`, operation.ID, operation.ProjectID, operation.WorkspaceID, operation.WorkspacePath, operation.Type, operation.Status, operation.RequestSummary, string(beforeState), operation.RequestedAt); err != nil {
		return gitOperationResult{}, err
	}
	operation.Status, operation.StartedAt = gitOperationRunning, &now
	if _, err := s.db.ExecContext(ctx, `update git_operations set status=?,started_at=? where id=? and status=?`, operation.Status, operation.StartedAt, operation.ID, gitOperationQueued); err != nil {
		return gitOperationResult{}, err
	}
	if err := execute(runner); err != nil {
		finished := time.Now().UTC()
		status, code, message := gitOperationFailure(err)
		if err := s.updateGitOperation(ctx, operation.ID, status, "{}", code, message, finished); err != nil {
			return s.markGitOperationNeedsAttention(ctx, operation.ID, "{}", "audit_update_failed", "Git 操作返回失败，但无法记录最终状态；请刷新并检查工作区", finished), nil
		}
		return gitOperationResult{OperationID: operation.ID, Status: status, ErrorMessage: message}, nil
	}
	finished := time.Now().UTC()
	snapshot, _, _, err := readGitState(ctx, runner, repo)
	if err != nil {
		return s.markGitOperationNeedsAttention(ctx, operation.ID, "{}", "result_unverified", "Git 操作已执行，但无法读取最新仓库状态；请刷新并检查工作区", finished), nil
	}
	afterState, err := json.Marshal(snapshot)
	if err != nil {
		return s.markGitOperationNeedsAttention(ctx, operation.ID, "{}", "result_unverified", "Git 操作已执行，但无法编码最新仓库状态；请刷新并检查工作区", finished), nil
	}
	if err := s.updateGitOperation(ctx, operation.ID, gitOperationSucceeded, string(afterState), "", "", finished); err != nil {
		return s.markGitOperationNeedsAttention(ctx, operation.ID, string(afterState), "audit_update_failed", "Git 操作已执行，但无法记录最终状态；请刷新并检查工作区", finished), nil
	}
	return gitOperationResult{OperationID: operation.ID, Status: gitOperationSucceeded}, nil
}

func partiallyAppliedGitError(err error) error {
	return fmt.Errorf("%w: %v", errGitPartiallyApplied, err)
}

func (s *Server) updateGitOperation(ctx context.Context, operationID, status, afterState, code, message string, finished time.Time) error {
	_, err := s.db.ExecContext(ctx, `update git_operations set status=?,after_state=?,error_code=?,error_message=?,finished_at=? where id=?`, status, afterState, code, message, finished, operationID)
	return err
}

func (s *Server) markGitOperationNeedsAttention(ctx context.Context, operationID, afterState, code, message string, finished time.Time) gitOperationResult {
	if err := s.updateGitOperation(ctx, operationID, gitOperationNeedsAttention, afterState, code, message, finished); err != nil {
		go s.retryGitOperationUpdate(operationID, afterState, code, message, finished)
	}
	return gitOperationResult{OperationID: operationID, Status: gitOperationNeedsAttention, ErrorMessage: message}
}

func (s *Server) retryGitOperationUpdate(operationID, afterState, code, message string, finished time.Time) {
	for _, delay := range []time.Duration{250 * time.Millisecond, time.Second, 3 * time.Second} {
		select {
		case <-s.runtimeCtx.Done():
			return
		case <-time.After(delay):
		}
		result, err := s.db.ExecContext(s.runtimeCtx, `update git_operations set status=?,after_state=?,error_code=?,error_message=?,finished_at=? where id=? and status in (?,?)`, gitOperationNeedsAttention, afterState, code, message, finished, operationID, gitOperationQueued, gitOperationRunning)
		if err != nil {
			continue
		}
		changed, err := result.RowsAffected()
		if err != nil || changed > 0 {
			return
		}
	}
}

// gitOperationFailure 把一次 git 命令的失败翻译成**用户看得懂、且知道下一步做什么**的一句话。
//
// 判据与约束：
//
//	· **先按错误的种类判，再看 stderr 的措辞**。git 的文案随版本变（实测 2.52 的
//	  分叉提示是 "Diverging branches can't be fast-forwarded" + "fatal: Not possible
//	  to fast-forward, aborting."），所以关键字要挑那些跨版本稳定的。
//	· **兜底不能是「Git 操作失败」**。那句话零信息量：用户既不知道成没成，也不知道
//	  该做什么，只能去翻终端。实测七种常见失败（远端仓库不存在、远端分支不存在、
//	  历史分叉、缺上游、远端名写错、命令超时…）都会落到这句兜底上 ——
//	  这是"操作失败但界面什么都不说"的根因之一。
//	· **不把英文原文透给用户**（见 docs/45 错误文案本地化）：所有文案都是中文，
//	  stderr 只用来判类，不用来拼句子。
func gitOperationFailure(err error) (status, code, message string) {
	if errors.Is(err, errGitStashCreateIncomplete) {
		return gitOperationNeedsAttention, "stash_create_incomplete", "收起未完成，可能已有 Stash 备份或仍有未收起的文件（如子模块内部改动）；请刷新并检查工作区，确认前不要移除工作区"
	}
	if errors.Is(err, errGitStashCleanupFailed) {
		return gitOperationNeedsAttention, "stash_cleanup_incomplete", "Stash 记录清理未完成；若为 pop 或创建分支，改动可能已经恢复，请刷新检查工作区与 Stash 列表，不要直接重复恢复"
	}
	if errors.Is(err, errGitStashApplyFailed) {
		return gitOperationNeedsAttention, "stash_restore_incomplete", "Stash 恢复未完成，可能存在冲突或部分改动；请检查工作区，Stash 备份仍然保留"
	}
	if errors.Is(err, errGitPartiallyApplied) {
		return gitOperationNeedsAttention, "partial_result", "部分文件可能已被处理；请刷新仓库并检查工作区"
	}
	// 命令超时不是 gitCommandError（runGit 直接把 ctx 的错误返回上来），
	// 所以必须单独判 —— 否则它也会掉进下面那句零信息量的兜底。
	if errors.Is(err, context.DeadlineExceeded) {
		return gitOperationFailed, "git_timeout", "Git 命令超过 30 秒仍未结束。请检查网络与仓库状态后重试"
	}
	if errors.Is(err, errGitTerminationTimedOut) {
		return gitOperationFailed, "git_hung", "Git 命令卡住且无法结束，已被强制终止。请检查仓库状态后重试"
	}
	var commandErr *gitCommandError
	if !errors.As(err, &commandErr) {
		return gitOperationFailed, "git_failed", "Git 操作失败，请查看终端或操作记录了解详情"
	}
	stderr := strings.ToLower(commandErr.stderr)
	switch {
	case strings.Contains(stderr, "author identity unknown"), strings.Contains(stderr, "please tell me who you are"), strings.Contains(stderr, "unable to auto-detect email address"):
		return gitOperationFailed, "identity_not_configured", "Git 用户身份未配置，请设置 user.name 和 user.email"
	case strings.Contains(stderr, "index.lock"), strings.Contains(stderr, "another git process"):
		return gitOperationFailed, "repository_locked", "Git 暂存区正被其他操作占用"
	case strings.Contains(stderr, "hook declined"), strings.Contains(stderr, "hook failed"):
		return gitOperationFailed, "hook_rejected", "Git hook 拒绝了本次操作"
	case strings.Contains(stderr, "nothing to commit"):
		return gitOperationFailed, "nothing_to_commit", "没有可提交的已暂存改动"
	// 推送被拒：远端有本地没有的提交（non-fast-forward）。要判在"分叉"之前 ——
	// 推送被拒的提示里也可能出现 fast-forward 字样，先判分叉会把它误分类。
	case strings.Contains(stderr, "non-fast-forward"), strings.Contains(stderr, "updates were rejected"):
		return gitOperationFailed, "push_rejected", "推送被拒绝，远端有本地没有的提交。请先获取（fetch）远端更新并合入，再推送"
	// 拉取时的历史分叉：本项目对拉取一律 --ff-only，宁可失败也不静默产生合并冲突。
	// 这恰恰是最该解释清楚的一种 —— 失败是设计使然，不是出了故障。
	case strings.Contains(stderr, "not possible to fast-forward"), strings.Contains(stderr, "diverging branches"), strings.Contains(stderr, "cannot fast-forward"):
		return gitOperationFailed, "pull_diverged", "本地与远端历史已分叉，无法快进合并。请在电脑上先合并或变基，再重新拉取"
	case strings.Contains(stderr, "authentication failed"), strings.Contains(stderr, "permission denied"):
		return gitOperationFailed, "auth_failed", "Git 远端认证失败，请检查仓库地址与访问凭据"
	// 远端名写错 / URL 不对（git 报 "does not appear to be a git repository"）。
	// 它后面常跟一句 "Could not read from remote repository" —— 那句要留给下面那条判，
	// 所以这一档必须排在它前面。
	case strings.Contains(stderr, "does not appear to be a git repository"):
		return gitOperationFailed, "remote_not_configured", "远端地址不可用，请检查远端名称与 URL 是否配置正确"
	// 远端仓库不存在或无权访问（私有库没授权时 git 也报 "Repository not found"）。
	case strings.Contains(stderr, "repository not found"), strings.Contains(stderr, "repository does not exist"):
		return gitOperationFailed, "remote_not_found", "远端仓库不存在或无权访问，请检查仓库地址与访问权限"
	case strings.Contains(stderr, "could not read from remote repository"):
		return gitOperationFailed, "remote_unreadable", "无法读取远端仓库，请检查远端地址、网络与访问权限"
	case strings.Contains(stderr, "could not read username"), strings.Contains(stderr, "terminal prompts disabled"), strings.Contains(stderr, "could not read password"), strings.Contains(stderr, "askpass"):
		return gitOperationFailed, "credentials_required", "远端需要身份凭据。请先在电脑上配置好 Git 凭据（SSH 密钥或凭据管理器），再重试"
	case strings.Contains(stderr, "could not resolve host"), strings.Contains(stderr, "unable to access"), strings.Contains(stderr, "failed to connect to"):
		return gitOperationFailed, "remote_unavailable", "无法连接到 Git 远端，请检查网络或远端地址"
	case strings.Contains(stderr, "your local changes"), strings.Contains(stderr, "would be overwritten"):
		return gitOperationFailed, "dirty_worktree", "工作区有未提交改动，请先提交、收起（Stash）或丢弃"
	case strings.Contains(stderr, "couldn't find remote ref"), strings.Contains(stderr, "could not find remote ref"):
		return gitOperationFailed, "remote_ref_missing", "远端没有这个分支，请检查分支名是否正确"
	case strings.Contains(stderr, "src refspec"), strings.Contains(stderr, "does not match any"):
		return gitOperationFailed, "nothing_to_push", "没有可推送的提交，请先创建提交"
	case strings.Contains(stderr, "has no upstream branch"):
		return gitOperationFailed, "no_upstream", "当前分支还没有上游分支，请先设置跟踪分支再推送"
	case strings.Contains(stderr, "protected branch"), strings.Contains(stderr, "remote rejected"):
		return gitOperationFailed, "remote_rejected", "远端拒绝了这次推送，可能是受保护分支或权限策略限制"
	default:
		return gitOperationFailed, "git_failed", "Git 操作失败，请查看终端或操作记录了解详情"
	}
}

func readGitState(ctx context.Context, runner GitRunner, repo string) (GitSnapshot, []GitChange, map[string]string, error) {
	snapshot, changes, err := readGitSnapshotAndChanges(ctx, runner, repo)
	if err != nil {
		return GitSnapshot{}, nil, nil, err
	}
	fingerprints, err := gitChangeFingerprintsWithContext(ctx, runner, repo, changes)
	if err != nil {
		return GitSnapshot{}, nil, nil, err
	}
	return snapshot, changes, fingerprints, nil
}

func readGitSnapshotAndChanges(ctx context.Context, runner GitRunner, repo string) (GitSnapshot, []GitChange, error) {
	if combined, ok := runner.(interface {
		SnapshotAndChanges(context.Context, string) (GitSnapshot, []GitChange, error)
	}); ok {
		return combined.SnapshotAndChanges(ctx, repo)
	}
	snapshot, err := runner.Snapshot(ctx, repo)
	if err != nil {
		return GitSnapshot{}, nil, err
	}
	changes, err := runner.Changes(ctx, repo)
	if err != nil {
		return GitSnapshot{}, nil, err
	}
	return snapshot, changes, nil
}

type gitFingerprintReader interface {
	GitChangeFingerprints(context.Context, string, []GitChange) (map[string]string, error)
}

func gitChangeFingerprintsWithContext(ctx context.Context, runner GitRunner, repo string, changes []GitChange) (map[string]string, error) {
	if batch, ok := runner.(gitFingerprintReader); ok {
		return batch.GitChangeFingerprints(ctx, repo, changes)
	}
	return gitChangeFingerprints(ctx, runner, repo, changes)
}

func gitChangeFingerprints(ctx context.Context, runner GitRunner, repo string, changes []GitChange) (map[string]string, error) {
	result := make(map[string]string, len(changes))
	for _, change := range changes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mode, size, mtimeNano, mtimeUnix, err := runner.lstat(repo, change.Path)
		if err != nil {
			result[change.Path] = "missing"
			continue
		}
		result[change.Path] = fmt.Sprintf("%d:%d:%d:%d", mode, size, mtimeNano, mtimeUnix)
	}
	return result, ctx.Err()
}

func (s *Server) issueGitStateToken(projectID, workspaceID, workspacePath string, snapshot GitSnapshot, changes []GitChange, fingerprints map[string]string, now time.Time) string {
	token := uuid.NewString()
	expiresAt := now.Add(2 * time.Minute)
	s.mu.Lock()
	defer s.mu.Unlock()
	for value, record := range s.gitStateTokens {
		if !record.expiresAt.After(now) {
			delete(s.gitStateTokens, value)
		}
	}
	s.gitStateTokens[token] = gitStateToken{projectID: projectID, workspaceID: workspaceID, workspacePath: filepath.Clean(workspacePath), snapshot: snapshot, changes: changes, fingerprints: fingerprints, expiresAt: expiresAt}
	return token
}

func (s *Server) validateGitStateToken(ctx context.Context, runner GitRunner, projectID, workspaceID, repo, token string) (gitStateToken, error) {
	s.mu.Lock()
	record, found := s.gitStateTokens[token]
	s.mu.Unlock()
	if token == "" || !found || record.projectID != projectID || record.workspaceID != workspaceID || !sameCleanPath(record.workspacePath, repo) || !record.expiresAt.After(time.Now().UTC()) {
		return gitStateToken{}, errGitStateChanged
	}
	snapshot, changes, fingerprints, err := readGitState(ctx, runner, repo)
	if err != nil {
		return gitStateToken{}, errors.New("Git repository state is unavailable")
	}
	if !reflect.DeepEqual(record.snapshot, snapshot) || !reflect.DeepEqual(record.changes, changes) || !reflect.DeepEqual(record.fingerprints, fingerprints) {
		return gitStateToken{}, errGitStateChanged
	}
	return record, nil
}

func readUntrackedGitContent(runner GitRunner, repo, path string) (string, error) {
	if err := validateGitPath(path); err != nil {
		return "", err
	}
	mode, size, _, _, err := runner.lstat(repo, path)
	if err != nil {
		return "", errors.New("untracked Git path is unavailable")
	}
	if !mode.IsRegular() {
		return "(Untracked non-regular file)", nil
	}
	if size > gitOutputLimit {
		return "", errors.New("untracked file exceeds the display limit")
	}
	content, err := runner.readFile(repo, path)
	if err != nil {
		return "", errors.New("cannot read untracked Git file")
	}
	return string(content), nil
}

func (s *Server) gitLog(w http.ResponseWriter, r *http.Request) {
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return
	}
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		ref = "HEAD"
	}
	limit := 50
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > 100 {
			writeError(w, http.StatusBadRequest, errors.New("Git log limit must be between 1 and 100"))
			return
		}
		limit = parsed
	}
	skip := 0
	if rawSkip := r.URL.Query().Get("skip"); rawSkip != "" {
		parsed, err := strconv.Atoi(rawSkip)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, errors.New("Git log skip must be a non-negative integer"))
			return
		}
		skip = parsed
	}
	commits, err := runner.LogPage(r.Context(), repo, ref, limit, skip, r.URL.Query().Get("q"))
	if err != nil {
		if validateGitRef(ref) != nil || strings.Contains(err.Error(), "reference is not available") || strings.Contains(err.Error(), "object ID is not a commit") {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		s.writeGitReadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, commits)
}

// gitCommitDetail 返回单个提交的完整元数据与变更文件清单（提交详情视图的数据源）。
func (s *Server) gitCommitDetail(w http.ResponseWriter, r *http.Request) {
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return
	}
	detail, err := runner.CommitDetail(r.Context(), repo, chi.URLParam(r, "oid"))
	if err != nil {
		s.writeGitCommitRequestError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// gitCommitDiff 返回提交中单个文件的 unified diff。与 gitDiff 一致，
// 只允许查询该提交实际变更过的文件，不透传任意 pathspec。
func (s *Server) gitCommitDiff(w http.ResponseWriter, r *http.Request) {
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return
	}
	oid := chi.URLParam(r, "oid")
	path := r.URL.Query().Get("path")
	if err := validateGitPath(path); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	detail, err := runner.CommitDetail(r.Context(), repo, oid)
	if err != nil {
		s.writeGitCommitRequestError(w, err)
		return
	}
	// 命中后按文件记录的规范路径取 diff：重命名文件需要新旧两个路径才能得到 rename 补丁。
	var matched *GitCommitFile
	for index := range detail.Files {
		if detail.Files[index].Path == path || detail.Files[index].OriginalPath == path {
			matched = &detail.Files[index]
			break
		}
	}
	if matched == nil {
		writeError(w, http.StatusBadRequest, errors.New("Git path is not part of this commit"))
		return
	}
	diff, err := runner.CommitDiff(r.Context(), repo, oid, matched.Path, matched.OriginalPath)
	if err != nil {
		s.writeGitCommitRequestError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"oid": oid, "path": path, "content": diff})
}

// writeGitCommitRequestError 把提交 OID 相关的请求错误归为 400，其余交给通用读错误处理。
func (s *Server) writeGitCommitRequestError(w http.ResponseWriter, err error) {
	if errors.Is(err, errGitInvalidCommitID) || errors.Is(err, errGitCommitNotFound) {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	s.writeGitReadError(w, err)
}

func (s *Server) gitBranches(w http.ResponseWriter, r *http.Request) {
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return
	}
	branches, err := runner.Branches(r.Context(), repo)
	if err != nil {
		s.writeGitReadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, branches)
}

func (s *Server) gitOperations(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	limit := 50
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > 100 {
			writeError(w, http.StatusBadRequest, errors.New("Git operation limit must be between 1 and 100"))
			return
		}
		limit = parsed
	}
	skip := 0
	if rawSkip := r.URL.Query().Get("skip"); rawSkip != "" {
		parsed, err := strconv.Atoi(rawSkip)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, errors.New("Git operation skip must be a non-negative integer"))
			return
		}
		skip = parsed
	}
	workspace, err := s.resolveRequestWorkspaceFromRequest(r)
	if err != nil {
		writeProjectResolveError(w, err)
		return
	}
	filter := gitOperationFilter{
		Type:   r.URL.Query().Get("type"),
		Status: r.URL.Query().Get("status"),
		Query:  r.URL.Query().Get("q"),
	}
	if err := validateGitOperationFilter(filter); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	operations, err := s.listGitOperationsForWorkspaceFiltered(r.Context(), projectID, workspace.Workspace, filter, limit, skip)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, operations)
}

// gitOperationFilter 描述操作记录的条件筛选。空值表示不筛该维度。
type gitOperationFilter struct {
	Type   string
	Status string
	Query  string
}

// gitOperationTypes 记录当前业务可产生的所有操作类型，用于校验 type 筛选入参。
var gitOperationTypes = map[string]bool{
	"stage": true, "unstage": true, "stage_all": true, "unstage_all": true,
	"commit": true, "commit_amend": true, "discard_worktree": true, "discard_all": true,
	"fetch": true, "pull": true, "push": true, "create_branch": true, "switch_branch": true,
	"stash_create": true, "stash_apply": true, "stash_pop": true, "stash_drop": true, "stash_clear": true, "stash_branch": true,
	"resolve_conflict": true, "conflict_abort": true, "conflict_continue": true,
}

func validateGitOperationFilter(filter gitOperationFilter) error {
	if filter.Type != "" && !gitOperationTypes[filter.Type] {
		return fmt.Errorf("Git operation type %q is not valid", filter.Type)
	}
	if filter.Status != "" {
		switch filter.Status {
		case gitOperationQueued, gitOperationRunning, gitOperationSucceeded, gitOperationFailed, gitOperationCancelled, gitOperationNeedsAttention:
		default:
			return fmt.Errorf("Git operation status %q is not valid", filter.Status)
		}
	}
	return nil
}

var errGitWorkspaceChanged = errors.New("工作区已切换，请刷新分支状态后重试。")

func (s *Server) resolveGitWorkspace(r *http.Request) (resolvedConversationWorkspace, error) {
	workspace, err := s.resolveRequestWorkspaceFromRequest(r)
	if err != nil {
		return resolvedConversationWorkspace{}, err
	}
	if expected := r.URL.Query().Get("workspaceId"); expected != "" && expected != workspace.Workspace.ID {
		return resolvedConversationWorkspace{}, errGitWorkspaceChanged
	}
	return workspace, nil
}

// getGitRunner 根据项目的 runner 类型返回对应的 GitRunner 与仓库路径。
// 本地项目使用本地 exec.Command；SSH 项目通过 SSH 在远端执行 git。
func (s *Server) getGitRunner(w http.ResponseWriter, r *http.Request) (GitRunner, string, bool) {
	workspace, err := s.resolveGitWorkspace(r)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("project not found"))
		} else if errors.Is(err, errGitWorkspaceChanged) {
			writeError(w, http.StatusConflict, err)
		} else {
			writeError(w, http.StatusInternalServerError, err)
		}
		return nil, "", false
	}
	return s.gitRunnerForResolvedWorkspace(r.Context(), w, workspace)
}

func (s *Server) gitRunnerForResolvedWorkspace(ctx context.Context, w http.ResponseWriter, workspace resolvedConversationWorkspace) (GitRunner, string, bool) {
	project := workspace.Project
	if project.Runner == "wsl-local" && runtime.GOOS == "windows" {
		wslRunner, _ := s.wslAgentRunner().(*wslAgentRunner)
		if wslRunner == nil {
			// 只有 WSL UNC 路径真的离不开 WSL runner；本机路径（历史数据 / 测试构造的
			// 路径）在探测不到 WSL 时照旧走本机 git，与有 WSL 时的分支保持一致。
			if isWSLUncPath(workspace.Workspace.Path) {
				writeError(w, http.StatusServiceUnavailable, errors.New("WSL runner is unavailable"))
				return nil, "", false
			}
			return newGitRunner(), workspace.Workspace.Path, true
		}
		if _, ok := uncToWslPath(workspace.Workspace.Path, wslRunner.distro); !ok {
			// Keep synthetic/local paths usable for tests and legacy data. Real WSL
			// projects are always stored as matching UNC paths.
			return newGitRunner(), workspace.Workspace.Path, true
		}
		return newWSLGitRunner(wslRunner.distro), workspace.Workspace.Path, true
	}
	if isLocalRunnerID(project.Runner) || project.Runner == "wsl-local" {
		// 历史数据可能把 WSL UNC 路径挂在普通 local runner 下（项目 runner 被改过、
		// 或从旧库导入）。本机未安装 WSL 时不能把该路径交给本机 git——git 的 stat 同样
		// 会触发 Windows 拉起 wsl.exe 安装提示（见 errWSLUncHostAccess）。
		if err := guardWSLUncHostAccess(workspace.Workspace.Path); err != nil {
			writeError(w, http.StatusServiceUnavailable, err)
			return nil, "", false
		}
		return newGitRunner(), workspace.Workspace.Path, true
	}
	runner, ok := s.runnerRegistry.get(project.Runner)
	if !ok {
		writeError(w, http.StatusConflict, &runnerOfflineError{RunnerID: project.Runner})
		return nil, "", false
	}
	sshR, ok := runner.(*sshRunner)
	if !ok {
		writeError(w, http.StatusInternalServerError, errors.New("runner 不是 SSH 类型"))
		return nil, "", false
	}
	repo, err := sshR.canonicalProjectPath(ctx, workspace.Workspace.Path)
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return nil, "", false
	}
	return newSSHGitRunner(sshR.client, repo), repo, true
}

// gitRunnerForPath 根据 projectID 返回对应的 GitRunner 与仓库路径（用于非 HTTP 上下文，如恢复逻辑）。
func (s *Server) gitRunnerForProject(ctx context.Context, projectID string) (GitRunner, string, error) {
	project, err := s.getProjectByID(ctx, projectID)
	if err != nil {
		return nil, "", err
	}
	if project.Runner == "wsl-local" && runtime.GOOS == "windows" {
		wslRunner, _ := s.wslAgentRunner().(*wslAgentRunner)
		if wslRunner == nil {
			// 同 getGitRunner：非 UNC 路径不需要 WSL runner。
			if isWSLUncPath(project.Path) {
				return nil, "", errors.New("WSL runner is unavailable")
			}
			return newGitRunner(), project.Path, nil
		}
		if _, ok := uncToWslPath(project.Path, wslRunner.distro); !ok {
			return newGitRunner(), project.Path, nil
		}
		return newWSLGitRunner(wslRunner.distro), project.Path, nil
	}
	if isLocalRunnerID(project.Runner) || project.Runner == "wsl-local" {
		// 同 gitRunnerForResolvedWorkspace：历史数据里的 WSL UNC 路径不能被本机 git
		// stat（未安装 WSL 时会弹安装提示）。
		if err := guardWSLUncHostAccess(project.Path); err != nil {
			return nil, "", err
		}
		return newGitRunner(), project.Path, nil
	}
	runner, ok := s.runnerRegistry.get(project.Runner)
	if !ok {
		return nil, "", &runnerOfflineError{RunnerID: project.Runner}
	}
	sshR, ok := runner.(*sshRunner)
	if !ok {
		return nil, "", errors.New("runner 不是 SSH 类型")
	}
	repo, err := sshR.canonicalProjectPath(ctx, project.Path)
	if err != nil {
		return nil, "", err
	}
	return newSSHGitRunner(sshR.client, repo), repo, nil
}

func (s *Server) projectPath(ctx context.Context, projectID string) (string, error) {
	var path string
	err := s.db.QueryRowContext(ctx, `select path from projects where id=?`, projectID).Scan(&path)
	return path, err
}

func (s *Server) writeGitReadError(w http.ResponseWriter, err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		writeError(w, http.StatusGatewayTimeout, errors.New("Git request timed out"))
		return
	}
	writeError(w, http.StatusConflict, errors.New("project is not currently a readable Git repository"))
}

func (s *Server) listGitOperations(ctx context.Context, projectID string, limit int) ([]GitOperation, error) {
	return s.listGitOperationsWhere(ctx, `project_id=?`, []any{projectID}, limit)
}

func (s *Server) listGitOperationsForWorkspace(ctx context.Context, projectID string, workspace ConversationWorkspace, limit int) ([]GitOperation, error) {
	// Legacy records did not have a workspace ID. They belong to the shared
	// project root only, never to an isolated worktree.
	where := `project_id=? and workspace_id=?`
	args := []any{projectID, workspace.ID}
	if workspace.Mode == "project_shared" {
		// Shared workspaces have per-conversation records but one physical root.
		// Audit history must follow that root rather than a conversation-local ID.
		where = `project_id=? and workspace_path=?`
		args = []any{projectID, workspace.Path}
	}
	return s.listGitOperationsWhere(ctx, where, args, limit)
}

// listGitOperationsForWorkspaceFiltered 在按 workspace 收敛的基础上叠加 type/status/关键字
// 筛选与 skip 分页。条件全部走参数化拼装，杜绝注入。
func (s *Server) listGitOperationsForWorkspaceFiltered(ctx context.Context, projectID string, workspace ConversationWorkspace, filter gitOperationFilter, limit, skip int) ([]GitOperation, error) {
	where := `project_id=? and workspace_id=?`
	args := []any{projectID, workspace.ID}
	if workspace.Mode == "project_shared" {
		where = `project_id=? and workspace_path=?`
		args = []any{projectID, workspace.Path}
	}
	if filter.Type != "" {
		where += ` and type=?`
		args = append(args, filter.Type)
	}
	if filter.Status != "" {
		where += ` and status=?`
		args = append(args, filter.Status)
	}
	if filter.Query != "" {
		where += ` and (request_summary like ? or error_message like ?)`
		wildcard := "%" + filter.Query + "%"
		args = append(args, wildcard, wildcard)
	}
	return s.listGitOperationsWherePage(ctx, where, args, limit, skip)
}

func (s *Server) listGitOperationsWhere(ctx context.Context, where string, args []any, limit int) ([]GitOperation, error) {
	return s.listGitOperationsWherePage(ctx, where, args, limit, 0)
}

func (s *Server) listGitOperationsWherePage(ctx context.Context, where string, args []any, limit, skip int) ([]GitOperation, error) {
	args = append(args, limit, skip)
	rows, err := s.db.QueryContext(ctx, `select id,project_id,workspace_id,workspace_path,type,status,request_summary,before_state,after_state,error_code,error_message,requested_at,started_at,finished_at from git_operations where `+where+` order by requested_at desc, id desc limit ? offset ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("list Git operations: %w", err)
	}
	defer rows.Close()
	operations := []GitOperation{}
	for rows.Next() {
		var operation GitOperation
		var startedAt, finishedAt sql.NullTime
		if err := rows.Scan(&operation.ID, &operation.ProjectID, &operation.WorkspaceID, &operation.WorkspacePath, &operation.Type, &operation.Status, &operation.RequestSummary, &operation.BeforeState, &operation.AfterState, &operation.ErrorCode, &operation.ErrorMessage, &operation.RequestedAt, &startedAt, &finishedAt); err != nil {
			return nil, fmt.Errorf("read Git operation: %w", err)
		}
		if startedAt.Valid {
			operation.StartedAt = &startedAt.Time
		}
		if finishedAt.Valid {
			operation.FinishedAt = &finishedAt.Time
		}
		operations = append(operations, operation)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Git operations: %w", err)
	}
	return operations, nil
}
