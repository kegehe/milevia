package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	errGitStashApplyFailed      = errors.New("Git stash restore needs inspection")
	errGitStashCreateIncomplete = errors.New("Git stash creation needs inspection")
	errGitStashCleanupFailed    = errors.New("Git stash cleanup needs inspection")
)

type GitStash struct {
	OID       string    `json:"oid"`
	Ref       string    `json:"ref"`
	Subject   string    `json:"subject"`
	CreatedAt time.Time `json:"createdAt"`
}

func listGitStashes(ctx context.Context, runner GitRunner, repo string) ([]GitStash, error) {
	output, err := runner.runGit(ctx, repo, "stash", "list", "--format=%H%x00%gd%x00%gs%x00%cI%x00")
	if err != nil {
		return nil, err
	}
	stashes := []GitStash{}
	fields := strings.Split(string(output), "\x00")
	for i := 0; i+3 < len(fields); i += 4 {
		oid := strings.TrimSpace(fields[i])
		createdAt, err := time.Parse(time.RFC3339, fields[i+3])
		if !isFullGitObjectID(oid) || err != nil {
			return nil, errors.New("invalid Git stash list output")
		}
		stashes = append(stashes, GitStash{OID: oid, Ref: fields[i+1], Subject: fields[i+2], CreatedAt: createdAt})
	}
	return stashes, nil
}

func (s *Server) gitStashes(w http.ResponseWriter, r *http.Request) {
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return
	}
	stashes, err := listGitStashes(r.Context(), runner, repo)
	if err != nil {
		s.writeGitReadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, stashes)
}

func (s *Server) gitStashCreate(w http.ResponseWriter, r *http.Request) {
	s.gitStashMutation(w, r, "create")
}

func (s *Server) gitStashApply(w http.ResponseWriter, r *http.Request) {
	s.gitStashMutation(w, r, "apply")
}

func (s *Server) gitStashPop(w http.ResponseWriter, r *http.Request) { s.gitStashMutation(w, r, "pop") }
func (s *Server) gitStashDrop(w http.ResponseWriter, r *http.Request) {
	s.gitStashMutation(w, r, "drop")
}
func (s *Server) gitStashClear(w http.ResponseWriter, r *http.Request) {
	s.gitStashMutation(w, r, "clear")
}
func (s *Server) gitStashBranch(w http.ResponseWriter, r *http.Request) {
	s.gitStashMutation(w, r, "branch")
}

// OID 不随新建 Stash 移位；重复 OID 必须同时核对 ref，不能猜要删除哪一条。
func findGitStash(stashes []GitStash, oid, ref string) (GitStash, bool) {
	var matches []GitStash
	for _, stash := range stashes {
		if stash.OID == oid {
			matches = append(matches, stash)
		}
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	for _, stash := range matches {
		if stash.Ref == ref {
			return stash, true
		}
	}
	return GitStash{}, false
}

// stashHasUnexpectedRemainingChanges checks only the changes that the selected
// stash mode promised to remove. Unselected files and an unchanged index kept
// by --keep-index are valid leftovers.
func stashHasUnexpectedRemainingChanges(before, remaining []GitChange, scope string, keepIndex bool, paths []string) bool {
	selected := make(map[string]bool, len(paths))
	for _, path := range paths {
		selected[path] = true
	}
	stagedBefore := make(map[string]bool)
	for _, change := range before {
		if change.Staged && !change.Untracked {
			stagedBefore[change.Path] = true
		}
	}
	for _, change := range remaining {
		if len(paths) > 0 && !selected[change.Path] {
			continue
		}
		if keepIndex && stagedBefore[change.Path] && change.Staged && !change.Modified && !change.Untracked {
			continue
		}
		if scope == "staged" && !change.Staged {
			continue
		}
		if scope == "tracked" && change.Untracked {
			continue
		}
		return true
	}
	return false
}

func (s *Server) gitStashShow(w http.ResponseWriter, r *http.Request) {
	runner, repo, ok := s.getGitRunner(w, r)
	if !ok {
		return
	}
	oid := r.URL.Query().Get("oid")
	if !isFullGitObjectID(oid) {
		writeError(w, http.StatusBadRequest, errors.New("无效的 Stash 对象 ID"))
		return
	}
	stashes, err := listGitStashes(r.Context(), runner, repo)
	if err != nil {
		s.writeGitReadError(w, err)
		return
	}
	if _, found := findGitStash(stashes, oid, r.URL.Query().Get("ref")); !found {
		writeError(w, http.StatusConflict, errors.New("该 Stash 已不存在或记录不明确，请刷新列表"))
		return
	}
	output, err := runner.runGit(r.Context(), repo, "stash", "show", "--include-untracked", "--patch", "--stat", "--no-ext-diff", "--no-textconv", "--no-color", oid)
	if err != nil && !errors.Is(err, errGitOutputTooLarge) {
		s.writeGitReadError(w, err)
		return
	}
	// stash show can omit index-only changes; the second parent contains that diff.
	indexOutput, indexErr := runner.runGit(r.Context(), repo, "diff", "--patch", "--stat", "--no-ext-diff", "--no-textconv", "--no-color", oid+"^1", oid+"^2")
	if indexErr == nil && len(indexOutput) > 0 {
		if len(output) > 0 {
			output = append(output, []byte("\n\n--- 暂存区差异 ---\n")...)
		}
		output = append(output, indexOutput...)
	}
	// 为远程中继留出 JSON 转义的空间；大补丁明确显示截断状态。
	truncated := len(output) > 48<<10 || errors.Is(err, errGitOutputTooLarge) || errors.Is(indexErr, errGitOutputTooLarge)
	if len(output) > 48<<10 {
		output = output[:48<<10]
	}
	writeJSON(w, http.StatusOK, map[string]any{"content": strings.ToValidUTF8(string(output), "�"), "truncated": truncated})
}

func (s *Server) gitStashMutation(w http.ResponseWriter, r *http.Request, action string) {
	var input struct {
		StateToken      string   `json:"stateToken"`
		Message         string   `json:"message"`
		OID             string   `json:"oid"`
		RestoreIndex    *bool    `json:"restoreIndex"`
		Ref             string   `json:"ref"`
		Branch          string   `json:"branch"`
		Scope           string   `json:"scope"`
		KeepIndex       bool     `json:"keepIndex"`
		Paths           []string `json:"paths"`
		ExpectedStashes []string `json:"expectedStashes"`
	}
	if !decode(w, r, &input) {
		return
	}
	input.Message = strings.TrimSpace(input.Message)
	if utf8.RuneCountInString(input.Message) > 200 || strings.ContainsRune(input.Message, '\x00') {
		writeError(w, http.StatusBadRequest, errors.New("收起说明不能超过 200 个字符或包含空字符"))
		return
	}
	create, restore := action == "create", action == "apply" || action == "pop" || action == "branch"
	if !create && action != "clear" && !isFullGitObjectID(input.OID) {
		writeError(w, http.StatusBadRequest, errors.New("无效的 Stash 对象 ID"))
		return
	}
	if input.Scope == "" {
		input.Scope = "untracked"
	}
	if create && input.Scope != "tracked" && input.Scope != "untracked" && input.Scope != "all" && input.Scope != "staged" {
		writeError(w, http.StatusBadRequest, errors.New("无效的 Stash 保存范围"))
		return
	}
	if create && input.Scope == "staged" && input.KeepIndex {
		writeError(w, http.StatusBadRequest, errors.New("仅保存暂存区不能同时保留暂存区"))
		return
	}
	if len(input.Paths) > 100 {
		writeError(w, http.StatusBadRequest, errors.New("指定文件最多 100 个"))
		return
	}
	for _, path := range input.Paths {
		if err := validateGitPath(path); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	if action == "branch" {
		if err := validateGitRef(input.Branch); err != nil || input.Branch == "" {
			writeError(w, http.StatusBadRequest, errors.New("无效的新分支名称"))
			return
		}
	}
	runner, projectID, repo, state, release, ok := s.gitMutationState(w, r, input.StateToken)
	if !ok {
		return
	}
	defer release()
	// Stash reflog 为同一仓库所有 worktree 共享，工作区锁之外还需串行化共享列表操作。
	commonDir, err := runner.runGit(r.Context(), repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		s.writeGitReadError(w, err)
		return
	}
	releaseStash, acquired := s.acquireGitIndexLock("stash:" + strings.TrimSpace(string(commonDir)))
	if !acquired {
		writeError(w, http.StatusConflict, errors.New("同一仓库有其他 Stash 操作正在执行，请稍后重试"))
		return
	}
	defer releaseStash()
	stashes, err := listGitStashes(r.Context(), runner, repo)
	if err != nil {
		s.writeGitReadError(w, err)
		return
	}
	var selected GitStash
	if !create && action != "clear" {
		var found bool
		selected, found = findGitStash(stashes, input.OID, input.Ref)
		if !found {
			writeError(w, http.StatusConflict, errors.New("该 Stash 已不存在或记录不明确，请刷新列表"))
			return
		}
	}
	if action == "clear" {
		matches := len(stashes) > 0 && len(stashes) == len(input.ExpectedStashes)
		for i, stash := range stashes {
			if !matches || input.ExpectedStashes[i] != stash.Ref+":"+stash.OID {
				matches = false
				break
			}
		}
		if !matches {
			writeError(w, http.StatusConflict, errors.New("Stash 列表已经变化或为空，请刷新后重新确认清空范围"))
			return
		}
	}
	if (create || restore) && !hasGitHead(state.snapshot) {
		writeError(w, http.StatusConflict, errors.New("创建首次提交后才能使用 Stash"))
		return
	}
	overview, err := runner.ConflictOverview(r.Context(), repo)
	if err != nil {
		s.writeGitReadError(w, err)
		return
	}
	if (create || restore) && (state.snapshot.Worktree.Conflicted > 0 || overview.Context.OperationType != GitConflictOperationNone) {
		writeError(w, http.StatusConflict, errors.New("请先解决冲突并完成或中止当前 Git 操作，再使用 Stash"))
		return
	}
	typ, summary := "stash_"+action, ""
	args := []string{"stash", "push"}
	if restore {
		if len(state.changes) > 0 {
			writeError(w, http.StatusConflict, errors.New("恢复 Stash 前请先提交、收起或丢弃当前工作区改动"))
			return
		}
		summary = "应用 Stash " + input.OID[:8] + "（保留备份）"
		args = []string{"stash", "apply"}
		if input.RestoreIndex == nil || *input.RestoreIndex {
			args = append(args, "--index")
		} else {
			summary += "，不还原暂存状态"
		}
		args = append(args, input.OID)
		if action == "pop" {
			summary = "弹出 Stash " + input.OID[:8] + "（成功后删除）"
		}
		if action == "branch" {
			if _, err := runner.runGit(r.Context(), repo, "check-ref-format", "--branch", input.Branch); err != nil {
				writeError(w, http.StatusBadRequest, errors.New("无效的新分支名称"))
				return
			}
			summary = "从 Stash " + input.OID[:8] + " 创建分支 " + input.Branch
			// 用 OID 调用 branch，成功后的删除也由下方按当前列表重新定位，避免 ref 移位。
			args = []string{"stash", "branch", input.Branch, input.OID}
		}
	} else if create {
		eligible := map[string]bool{}
		for _, change := range state.changes {
			if (input.Scope != "tracked" || !change.Untracked) && (input.Scope != "staged" || change.Staged) {
				eligible[change.Path] = true
			}
		}
		for _, path := range input.Paths {
			if !eligible[path] {
				writeError(w, http.StatusConflict, errors.New("指定文件不在当前保存范围内，请刷新后重新选择"))
				return
			}
		}
		if len(input.Paths) > 0 {
			selectedPaths := make(map[string]bool, len(input.Paths))
			for _, path := range input.Paths {
				selectedPaths[path] = true
			}
			for _, change := range state.changes {
				if change.Staged && !selectedPaths[change.Path] {
					writeError(w, http.StatusConflict, errors.New("指定文件保存不能包含列表外的已暂存改动，请一并选择或先取消暂存"))
					return
				}
			}
		}
		if len(eligible) == 0 && input.Scope != "all" {
			writeError(w, http.StatusConflict, errGitNoChanges)
			return
		}
		if len(eligible) == 0 && input.Scope == "all" {
			ignored, err := runner.runGit(r.Context(), repo, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "--no-empty-directory", "-z")
			if err != nil {
				s.writeGitReadError(w, err)
				return
			}
			if len(ignored) == 0 {
				writeError(w, http.StatusConflict, errGitNoChanges)
				return
			}
		}
		if len(state.changes) == 0 && input.Scope != "all" {
			writeError(w, http.StatusConflict, errGitNoChanges)
			return
		}
		summary = "收起改动（" + map[string]string{"tracked": "仅受跟踪文件", "untracked": "含未跟踪文件", "all": "含未跟踪及忽略文件", "staged": "仅暂存区"}[input.Scope] + "）"
		if input.Scope == "untracked" {
			args = append(args, "--include-untracked")
		}
		if input.Scope == "all" {
			args = append(args, "--all")
		}
		if input.Scope == "staged" {
			args = append(args, "--staged")
		}
		if input.KeepIndex {
			args = append(args, "--keep-index")
			summary += "，保留暂存区"
		}
		if input.Message != "" {
			args = append(args, "--message", input.Message)
			summary += "：" + input.Message
		}
		if len(input.Paths) > 0 {
			args = append(args, "--")
			for _, path := range input.Paths {
				args = append(args, ":(literal)"+path)
			}
			summary += fmt.Sprintf("，指定 %d 个文件", len(input.Paths))
		}
	} else if action == "drop" {
		summary, args = "删除 Stash "+input.OID[:8], []string{"stash", "drop", selected.Ref}
	} else {
		summary, args = fmt.Sprintf("清空全部 %d 条 Stash", len(stashes)), []string{"stash", "clear"}
	}
	result, err := s.executeGitOperationForWorkspace(r.Context(), runner, projectID, state.workspaceID, state.workspacePath, repo, typ, summary, state.snapshot, func(runner GitRunner) error {
		_, err := runner.runGit(r.Context(), repo, args...)
		if err != nil {
			// push/apply 失败时也可能已保存备份或处理部分文件，结果必须人工核对。
			if restore {
				return fmt.Errorf("%w: %v", errGitStashApplyFailed, err)
			}
			if create {
				return fmt.Errorf("%w: %v", errGitStashCreateIncomplete, err)
			}
			return fmt.Errorf("%w: %v", errGitStashCleanupFailed, err)
		}
		if action == "pop" || action == "branch" {
			current, err := listGitStashes(r.Context(), runner, repo)
			if err != nil {
				return errGitStashCleanupFailed
			}
			stash, found := findGitStash(current, input.OID, selected.Ref)
			if !found {
				// 某些 Git 版本会由 stash branch 自动删除记录；这正是 branch 的目标状态。
				if action == "branch" {
					return nil
				}
				return errGitStashCleanupFailed
			}
			if _, err := runner.runGit(r.Context(), repo, "stash", "drop", stash.Ref); err != nil {
				return errGitStashCleanupFailed
			}
		}
		if create {
			current, err := listGitStashes(r.Context(), runner, repo)
			if err != nil || len(current) <= len(stashes) {
				return errGitStashCreateIncomplete
			}
			// Git 不会收起子模块内部的改动，甚至可能零退出却没有创建任何 Stash。
			// 只有确认没有剩余改动，才能告诉用户可以继续切分支或移除工作区。
			remaining, err := runner.Changes(r.Context(), repo)
			if err != nil {
				return errGitStashCreateIncomplete
			}
			if stashHasUnexpectedRemainingChanges(state.changes, remaining, input.Scope, input.KeepIndex, input.Paths) {
				return errGitStashCreateIncomplete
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
