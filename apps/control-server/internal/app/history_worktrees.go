package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var errHistoryWorkspaceUpdate = errors.New("保存工作区状态失败，历史已保留，请重试。")

func writeHistoryCleanupError(w http.ResponseWriter, err error) {
	if errors.Is(err, errHistoryWorkspaceUpdate) {
		log.Printf("history workspace update: %v", err)
		writeError(w, http.StatusInternalServerError, errHistoryWorkspaceUpdate)
		return
	}
	writeError(w, http.StatusConflict, err)
}

func historyRunConflict(title, id string) error {
	return fmt.Errorf("删除历史失败，会话「%s」仍有任务运行或排队，请先停止任务或等待完成（%s）。", title, id)
}

type historyWorktree struct {
	ConversationWorkspace
	title        string
	gitPath      string
	missing      bool
	branchExists bool
}

func historyPathKey(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" && !isWSLUncPath(path) {
		return strings.ToLower(path)
	}
	return path
}

// The caller holds the lifecycle lock and project lease. Collect all references
// before touching Git: handoffs can leave several conversations on one path.
func (s *Server) cleanHistoryWorktrees(projectID string, ids []string) error {
	ctx, cancel := context.WithTimeout(s.runtimeCtx, 90*time.Second)
	defer cancel()
	deleting := make(map[string]bool, len(ids))
	for _, id := range ids {
		deleting[id] = true
	}
	rows, err := s.db.QueryContext(ctx, `select w.conversation_id,w.path,w.branch,w.state,c.title
 from conversation_workspaces w join conversations c on c.id=w.conversation_id
 where c.project_id=? and w.mode='isolated_worktree' and w.state<>'archived' order by w.path`, projectID)
	if err != nil {
		return err
	}
	defer rows.Close()
	keep := map[string]bool{}
	byPath := map[string]*historyWorktree{}
	var paths []string
	for rows.Next() {
		w := &historyWorktree{}
		if err := rows.Scan(&w.ConversationID, &w.Path, &w.Branch, &w.State, &w.title); err != nil {
			return err
		}
		key := historyPathKey(w.Path)
		if !deleting[w.ConversationID] {
			keep[key] = true
			continue
		}
		if w.State != "ready" && w.State != "removing" && w.State != "failed" {
			return fmt.Errorf("删除历史失败，会话「%s」的隔离工作区尚未就绪，请先检查工作区状态。", w.title)
		}
		if prev := byPath[key]; prev != nil {
			if prev.Branch != w.Branch || prev.Path != w.Path || prev.State != w.State {
				return fmt.Errorf("删除历史失败，工作区的路径、分支或状态记录不一致（%s）。", w.Path)
			}
			continue
		}
		paths = append(paths, key)
		byPath[key] = w
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var targets []*historyWorktree
	for _, p := range paths {
		if !keep[p] {
			targets = append(targets, byPath[p])
		}
	}
	if len(targets) == 0 {
		return nil
	}
	project, err := s.getProjectByID(ctx, projectID)
	if err != nil {
		return err
	}
	if !isLocalRunnerID(project.Runner) && project.Runner != "wsl-local" {
		return errors.New("远程项目不支持自动清理隔离工作区。")
	}
	runner, repo, err := s.gitRunnerForWorkspacePath(ctx, project.Runner, project.Path)
	if err != nil {
		return err
	}
	git, ok := runner.(workspaceGitRunner)
	if !ok {
		return errors.New("当前运行环境不支持清理隔离工作区。")
	}
	for _, w := range targets {
		if err := guardWSLUncHostAccess(w.Path); err != nil {
			return err
		}
		w.gitPath = w.Path
		if project.Runner == "wsl-local" && isWSLUncPath(project.Path) {
			var valid bool
			w.gitPath, valid = uncToWslPath(w.Path, "")
			if !valid {
				return errors.New("无法确认隔离工作区的 Linux 路径。")
			}
		}
		key := workspaceLeaseKey(project, w.ConversationWorkspace)
		s.rememberWorkspaceScope(key, w.Path, project.Runner)
		release, err := s.admitWorkspace(key, "history-cleanup", true, true)
		if err != nil {
			return fmt.Errorf("删除历史失败，会话「%s」的隔离工作区正被占用，请先结束相关操作（%s）。", w.title, w.Path)
		}
		defer release()
	}
	listing, err := git.runGit(ctx, repo, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return errors.New("无法读取项目的隔离工作区列表。")
	}
	records := strings.Split(string(listing), "\x00\x00")
	// Finish the whole batch's safety checks before removing even the first tree.
	for _, w := range targets {
		if err := s.checkHistoryWorktree(ctx, project, git, repo, w, records); err != nil {
			return fmt.Errorf("删除历史失败，会话「%s」无法清理。%w（%s）。", w.title, err, w.Path)
		}
	}
	for _, w := range targets {
		if w.State == "failed" {
			continue
		}
		if !w.missing {
			// Recheck right before removal. External editors do not hold Milevia leases.
			if len(targets) > 1 {
				if err := checkHistoryFiles(ctx, git, repo, w); err != nil {
					return fmt.Errorf("删除历史失败，%w（%s）。", err, w.Path)
				}
			}
			if err := s.prepareHistoryRemoval(projectID, w.Path); err != nil {
				return fmt.Errorf("%w: %w", errHistoryWorkspaceUpdate, err)
			}
			if _, err := git.runGit(ctx, repo, "worktree", "remove", w.gitPath); err != nil {
				if _, statErr := os.Lstat(w.Path); statErr == nil {
					if restoreErr := s.finishHistoryRemoval(projectID, w.Path, "ready"); restoreErr != nil {
						return restoreErr
					}
				}
				return fmt.Errorf("移除隔离工作区失败，历史已保留，请检查工作区是否被占用（%s）：%w", w.Path, err)
			}
		}
		if w.branchExists {
			if _, err := git.runGit(ctx, repo, "branch", "-d", w.Branch); err != nil {
				return fmt.Errorf("清理专用分支失败，历史已保留，请检查分支 %s 后重试：%w", w.Branch, err)
			}
		}
		if err := s.finishHistoryRemoval(projectID, w.Path, "archived"); err != nil {
			return err
		}
		removeEmptyConversationWorktreeParents(project.Path, projectID, filepath.Base(filepath.Dir(w.Path)))
	}
	return nil
}

func (s *Server) checkHistoryWorktree(ctx context.Context, project Project, git workspaceGitRunner, repo string, w *historyWorktree, records []string) error {
	// An alias can outlive the original conversation. Verify both generated names.
	owner := filepath.Base(filepath.Dir(w.Path))
	generation, err := strconv.Atoi(filepath.Base(w.Path))
	if err != nil || generation < 1 || !isExpectedConversationWorktree(project.Path, project.ID, owner, generation, w.Path) || w.Branch != conversationWorktreeBranch(owner, generation) || validateGitRef(w.Branch) != nil {
		return errors.New("无法确认隔离工作区或专用分支的归属，请在工作区管理中检查")
	}
	if s.workspaceHasTerminalForPath(ctx, project.ID, w.Path) || s.workspaceProjectRunActive(project.ID, w.Path) {
		return errors.New("请先关闭隔离工作区的终端或停止项目运行")
	}
	var active string
	if err := s.db.QueryRowContext(ctx, `select coalesce((select r.id from runs r join conversations c on c.id=r.conversation_id left join conversation_workspaces w on w.id=r.workspace_id where c.project_id=? and r.status in ('queued','running') and (w.path=? or r.workspace_path=?) limit 1),'')`, project.ID, w.Path, w.Path).Scan(&active); err != nil {
		return err
	}
	if active != "" {
		return fmt.Errorf("请先停止任务 %s 或等待完成", active)
	}
	info, err := os.Lstat(w.Path)
	w.missing = errors.Is(err, os.ErrNotExist)
	if w.missing && (w.State == "removing" || w.State == "failed") {
		for _, record := range records {
			if strings.HasPrefix(record, "worktree "+filepath.ToSlash(w.gitPath)+"\x00") || strings.Contains(record+"\x00", "\x00branch refs/heads/"+w.Branch+"\x00") {
				return errors.New("隔离工作区目录缺失，但仍有注册记录，请先在工作区管理中检查")
			}
		}
		w.branchExists, err = conversationBranchExists(ctx, git, repo, w.Branch)
		if err != nil {
			return err
		}
		if !w.branchExists {
			return nil
		}
		if w.State == "failed" {
			return errors.New("创建失败的隔离工作区仍有专用分支，请先检查并保留改动")
		}
		return checkHistoryMerge(ctx, git, repo, w.Branch)
	}
	if err != nil || !info.IsDir() || w.State == "failed" {
		return errors.New("无法确认隔离工作区目录，请在工作区管理中检查")
	}
	// Git for Windows can expand an 8.3 path stored in the database.
	found := false
	for _, record := range records {
		fields := strings.Split(record, "\x00")
		path, ok := strings.CutPrefix(fields[0], "worktree ")
		if !ok {
			continue
		}
		if w.gitPath != w.Path && path != w.gitPath {
			continue
		}
		if w.gitPath == w.Path && !sameCleanPath(filepath.FromSlash(path), w.Path) {
			if guardWSLUncHostAccess(path) != nil {
				continue
			}
			other, err := os.Stat(path)
			if err != nil || !os.SameFile(info, other) {
				continue
			}
		}
		for _, field := range fields[1:] {
			if field == "locked" || strings.HasPrefix(field, "locked ") {
				return errors.New("隔离工作区已锁定，请先确认用途并解除锁定")
			}
			if field == "branch refs/heads/"+w.Branch {
				found = true
			}
		}
		break
	}
	if !found {
		return errors.New("隔离工作区未注册或已切换分支，请先检查并切回专用分支")
	}
	w.branchExists = true
	// Git status and worktree remove both trust these index flags, even for a locally edited file.
	files, err := git.runGit(ctx, w.Path, "ls-files", "-v", "-z")
	if err != nil {
		return errors.New("无法核对 Git 索引，请在工作区管理中手动检查")
	}
	for len(files) > 0 {
		flag := files[0]
		if flag == 'S' || (flag >= 'a' && flag <= 'z') {
			return errors.New("隔离工作区有跳过改动检查的文件，请先检查稀疏检出或索引标记")
		}
		end := bytes.IndexByte(files, 0)
		if end < 0 {
			return errors.New("隔离工作区的索引信息不完整")
		}
		files = files[end+1:]
	}
	return checkHistoryFiles(ctx, git, repo, w)
}

func checkHistoryFiles(ctx context.Context, git workspaceGitRunner, repo string, w *historyWorktree) error {
	status, err := git.runGit(ctx, w.Path, "status", "--porcelain=v2", "--branch", "--no-ahead-behind", "--untracked-files=normal", "--ignore-submodules=none", "--ignored")
	if err != nil {
		return errors.New("无法检查隔离工作区改动")
	}
	branch := ""
	for _, line := range strings.Split(string(status), "\n") {
		if name, ok := strings.CutPrefix(line, "# branch.head "); ok {
			branch = name
		}
		if line == "" || strings.HasPrefix(line, "# ") {
			continue
		}
		if strings.HasPrefix(line, "! ") {
			return errors.New("隔离工作区包含被 Git 忽略的文件，请先备份并移走这些文件")
		}
		return errors.New("隔离工作区有未提交改动，请先提交或储藏改动")
	}
	if branch != w.Branch {
		return errors.New("隔离工作区已切换分支，请先检查并切回专用分支")
	}
	return checkHistoryMerge(ctx, git, repo, w.Branch)
}

func checkHistoryMerge(ctx context.Context, git workspaceGitRunner, repo, branch string) error {
	if _, err := git.runGit(ctx, repo, "merge-base", "--is-ancestor", "refs/heads/"+branch, "HEAD"); err != nil {
		return fmt.Errorf("专用分支 %s 尚未合并或无法验证，请先检查并合并到项目当前分支", branch)
	}
	return nil
}

// Persist a usable fallback before touching Git. A handoff may have inherited
// only the isolated tree at generation 1, without a project_shared row.
func (s *Server) prepareHistoryRemoval(projectID, path string) error {
	ctx := s.runtimeCtx
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `select c.id from conversations c join conversation_workspaces w on w.id=c.active_workspace_id
  where c.project_id=? and w.path=? and w.mode='isolated_worktree'`, projectID, path)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `insert into conversation_workspaces(id,conversation_id,generation,mode,path,branch,state,created_at)
   select ?,?,(select coalesce(max(generation),0)+1 from conversation_workspaces where conversation_id=?),'project_shared',p.path,p.git_branch,'ready',?
   from projects p where p.id=? and not exists(select 1 from conversation_workspaces where conversation_id=? and mode='project_shared' and state='ready')`, "project-shared:"+id, id, id, time.Now().UTC(), projectID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `update conversations set active_workspace_id=(select id from conversation_workspaces
   where conversation_id=? and mode='project_shared' and state='ready' order by generation limit 1) where id=?`, id, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `update conversation_workspaces set state='removing' where path=? and mode='isolated_worktree' and state='ready'
  and conversation_id in (select id from conversations where project_id=?)`, path, projectID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, session := range s.stopConversationSessions(ids) {
		go session.Stop()
	}
	return nil
}

func (s *Server) finishHistoryRemoval(projectID, path, state string) error {
	_, err := s.db.ExecContext(s.runtimeCtx, `update conversation_workspaces set state=?,archived_at=case when ?='archived' then ? end
  where path=? and mode='isolated_worktree' and state='removing' and conversation_id in (select id from conversations where project_id=?)`, state, state, time.Now().UTC(), path, projectID)
	if err != nil {
		return fmt.Errorf("%w: %w", errHistoryWorkspaceUpdate, err)
	}
	return nil
}
