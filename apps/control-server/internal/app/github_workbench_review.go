package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func (s *Server) githubPullOperation(w http.ResponseWriter, r *http.Request) {
	remote, ok := s.githubRemoteForRequest(w, r)
	if !ok {
		return
	}
	number, ok := githubPositiveParam(w, chi.URLParam(r, "number"))
	if !ok {
		return
	}
	var input struct {
		Action   string `json:"action"`
		Head     string `json:"head"`
		Title    string `json:"title"`
		Body     string `json:"body"`
		Original *struct {
			Title string `json:"title"`
			Body  string `json:"body"`
		} `json:"original"`
		RequestID string `json:"requestId"`
		Base      string `json:"base"`
		BaseSHA   string `json:"baseSha"`
		Viewer    string `json:"viewer"`
		Path      string `json:"path"`
		Side      string `json:"side"`
		Line      int    `json:"line"`
	}
	if !decode(w, r, &input) {
		return
	}
	if !isFullGitObjectID(input.Head) || len(input.Body) > 65536 || len(input.Title) > 1024 {
		githubInvalid(w, "提交或表单内容无效。")
		return
	}
	path := githubPullPath(remote.Repo, number)
	release, ok := s.githubWriteLock(w, path)
	if !ok {
		return
	}
	defer release()
	ctx := r.Context()
	pull, err := s.readGitHubPullDetail(ctx, remote.Repo, number)
	if err != nil {
		writeGitHubError(w, err)
		return
	}
	if pull.HeadRefOID != input.Head || pull.State == "MERGED" || (input.Viewer != "" && !strings.EqualFold(input.Viewer, pull.Viewer)) {
		writeGitHubError(w, githubStale("PR 已变化，请刷新后重新操作。"))
		return
	}
	switch input.Action {
	case "enqueue":
		if input.Base == "" || pull.BaseRefName != input.Base || input.Viewer == "" ||
			(!pull.IsInMergeQueue && (!pull.CanEnqueue || !isFullGitObjectID(input.BaseSHA) || pull.BaseRefOID != input.BaseSHA)) {
			writeGitHubError(w, githubStale("目标分支已变化或此 PR 无法入队，请刷新。"))
			return
		}
		if pull.IsInMergeQueue {
			writeJSON(w, http.StatusOK, pull)
			return
		}
		var result struct{ Errors []json.RawMessage }
		query := "mutation($id:ID!, $head:GitObjectID!) { enqueuePullRequest(input:{pullRequestId:$id,expectedHeadOid:$head}) { mergeQueueEntry { id } } }"
		err = s.githubRequest(ctx, http.MethodPost, "graphql", map[string]any{"query": query, "variables": map[string]string{"id": pull.ID, "head": input.Head}}, &result)
		if err == nil && len(result.Errors) > 0 {
			err = githubStale("GitHub 拒绝加入合并队列。请核对必需检查、审查和仓库规则。")
		}
	case "line_comment":
		if !isFullGitObjectID(input.BaseSHA) || pull.BaseRefOID != input.BaseSHA {
			writeGitHubError(w, githubStale("目标提交已变化，请刷新 PR 后重新选择评论行。"))
			return
		}
		if pull.State != "OPEN" || input.Path == "" || len(input.Path) > 4096 || input.Line < 1 ||
			(input.Side != "LEFT" && input.Side != "RIGHT") || strings.TrimSpace(input.Body) == "" {
			githubInvalid(w, "请选择当前差异中的有效行，并填写评论。")
			return
		}
		id, err := uuid.Parse(input.RequestID)
		if err != nil || id == uuid.Nil {
			githubInvalid(w, "评论请求无效，请重新打开文件差异。")
			return
		}
		payload := map[string]any{"path": input.Path, "side": input.Side, "line": input.Line, "commit_id": input.Head, "body": input.Body}
		s.githubSubmitAction(w, r, fmt.Sprintf("line-review:%s:%s:%s", path, strings.ToLower(pull.Viewer), id), path+"/comments", payload)
		return
	case "approve", "request_changes", "comment":
		if pull.State != "OPEN" || (pull.ViewerDidAuthor && input.Action != "comment") {
			writeGitHubError(w, githubStale("当前状态或账号不能提交该审查。"))
			return
		}
		id, err := uuid.Parse(input.RequestID)
		if err != nil || id == uuid.Nil || (input.Action != "approve" && strings.TrimSpace(input.Body) == "") {
			githubInvalid(w, "请填写审查意见后提交。")
			return
		}
		payload := map[string]string{"event": strings.ToUpper(input.Action), "commit_id": input.Head}
		if input.Body != "" {
			payload["body"] = input.Body
		}
		s.githubSubmitAction(w, r, fmt.Sprintf("review:%s:%s:%s", path, strings.ToLower(pull.Viewer), id), path+"/reviews", payload)
		return
	case "ready":
		if !pull.ViewerCanUpdate || !pull.IsDraft || pull.State != "OPEN" || pull.ID == "" {
			writeGitHubError(w, githubStale("当前状态或账号不能将此 PR 标记为可审查。"))
			return
		}
		var result struct{ Errors []json.RawMessage }
		query := "mutation($id:ID!) { markPullRequestReadyForReview(input:{pullRequestId:$id}) { pullRequest { isDraft } } }"
		err = s.githubRequest(ctx, http.MethodPost, "graphql", map[string]any{"query": query, "variables": map[string]string{"id": pull.ID}}, &result)
		if err == nil && len(result.Errors) > 0 {
			err = githubStale("GitHub 拒绝将此 PR 标记为可审查。")
		}
	case "edit", "close", "reopen":
		if !pull.ViewerCanUpdate {
			writeGitHubError(w, githubError(http.StatusForbidden, "github_permission", "当前 GitHub 账号无权编辑这个 PR。"))
			return
		}
		payload := map[string]string{}
		switch input.Action {
		case "edit":
			input.Title = strings.TrimSpace(input.Title)
			if input.Title == "" || input.Original == nil {
				githubInvalid(w, "请填写 PR 标题并重新打开编辑表单。")
				return
			}
			if githubPullUpdateObserved(*pull, input.Action, input.Title, input.Body) {
				writeJSON(w, http.StatusOK, pull)
				return
			}
			if pull.Title != input.Original.Title || pull.Body != input.Original.Body {
				writeGitHubError(w, githubStale("PR 标题或说明已被修改。请核对 GitHub 最新内容再保存。"))
				return
			}
			payload["title"], payload["body"] = input.Title, input.Body
		case "close":
			payload["state"] = "closed"
		case "reopen":
			payload["state"] = "open"
		}
		var result githubPull
		err = s.githubRequest(ctx, http.MethodPatch, path, payload, &result, "--jq", githubPullFields)
	default:
		githubInvalid(w, "不支持的 PR 操作。")
		return
	}
	fresh, readErr := s.readGitHubPullDetail(ctx, remote.Repo, number)
	if readErr == nil && githubPullUpdateObserved(*fresh, input.Action, input.Title, input.Body) {
		writeJSON(w, http.StatusOK, fresh)
		return
	}
	if err != nil && !githubMutationUncertain(err) {
		writeGitHubError(w, err)
		return
	}
	writeGitHubError(w, githubWriteUnknown())
}

func githubPullUpdateObserved(pull githubPullDetail, action, title, body string) bool {
	switch action {
	case "enqueue":
		return pull.IsInMergeQueue || pull.State == "MERGED"
	case "ready":
		return pull.State == "OPEN" && !pull.IsDraft
	case "edit":
		return pull.Title == title && pull.Body == body
	case "close":
		return pull.State == "CLOSED"
	case "reopen":
		return pull.State == "OPEN"
	default:
		return false
	}
}
