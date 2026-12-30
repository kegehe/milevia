package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
)

type githubAPI func(context.Context, string, string, any, any, ...string) error

func (s *Server) githubRequest(ctx context.Context, method, path string, body, dest any, options ...string) error {
	if s.githubAPI != nil {
		return s.githubAPI(ctx, method, path, body, dest, options...)
	}
	return requestGitHub(ctx, method, path, body, dest, options...)
}

func requestGitHub(ctx context.Context, method, path string, body, dest any, options ...string) error {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	options = append([]string{"--method", method}, options...)
	if dest != nil {
		return githubJSON(ctx, path, payload, dest, options...)
	}
	args := append([]string{"api", "--hostname", "github.com", path}, options...)
	if payload != nil {
		args = append(args, "--input", "-")
	}
	_, oversized, err := githubCLI(ctx, payload, 4<<20, args...)
	if oversized {
		return githubWriteUnknown()
	}
	return err
}

func githubMutationUncertain(err error) bool {
	var problem *githubCIError
	return errors.As(err, &problem) && (problem.code == "github_outcome_unknown" ||
		(problem.status >= 500 && problem.code != "github_cli_missing"))
}

func githubWriteUnknown() error {
	return githubError(http.StatusConflict, "github_outcome_unknown", "GitHub 尚未确认操作结果。请刷新并核对 GitHub 上的状态。")
}

func (s *Server) githubWriteLock(w http.ResponseWriter, key string) (func(), bool) {
	if _, loaded := s.githubWrites.LoadOrStore(key, struct{}{}); loaded {
		writeGitHubError(w, githubError(http.StatusConflict, "github_write_in_progress", "同一目标已有 GitHub 操作正在执行，请稍后刷新。"))
		return nil, false
	}
	return func() { s.githubWrites.Delete(key) }, true
}

func githubPositiveParam(w http.ResponseWriter, raw string) (int64, bool) {
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 1 {
		writeGitHubError(w, githubError(http.StatusBadRequest, "github_invalid_input", "GitHub 编号无效。"))
		return 0, false
	}
	return value, true
}

func githubPage(w http.ResponseWriter, r *http.Request) (int, bool) {
	raw := r.URL.Query().Get("page")
	if raw == "" {
		return 1, true
	}
	page, err := strconv.Atoi(raw)
	if err != nil || page < 1 || page > 1000 {
		writeGitHubError(w, githubError(http.StatusBadRequest, "github_invalid_input", "分页编号无效。"))
		return 0, false
	}
	return page, true
}

func githubInvalid(w http.ResponseWriter, message string) {
	writeGitHubError(w, githubError(http.StatusBadRequest, "github_invalid_input", message))
}

func githubStale(message string) error {
	return githubError(http.StatusConflict, "github_stale", message)
}

func githubPullPath(repo string, number int64) string {
	return fmt.Sprintf("repos/%s/pulls/%d", repo, number)
}

// A fetch remote identifies the target repository. A push URL identifies where
// the current workspace publishes its branch. These can belong to different owners.
func githubPushRemotes(output string) []githubRemote {
	results := make([]githubRemote, 0)
	byName := make(map[string]string)
	var names []string
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[2] != "(push)" {
			continue
		}
		name, repo := fields[0], githubRepository(fields[1])
		if previous, found := byName[name]; !found {
			names = append(names, name)
			byName[name] = repo
		} else if previous != repo {
			byName[name] = ""
		}
	}
	for _, name := range names {
		if repo := byName[name]; repo != "" {
			results = append(results, githubRemote{Name: name, Repo: repo})
		}
	}
	return results
}

type githubCreateContext struct {
	Branch        string         `json:"branch"`
	Head          string         `json:"head"`
	WorkspaceID   string         `json:"workspaceId"`
	Upstream      string         `json:"upstream"`
	Dirty         bool           `json:"dirty"`
	PushRemotes   []githubRemote `json:"pushRemotes"`
	DefaultBranch string         `json:"defaultBranch"`
}

func (s *Server) githubWorkspaceBranch(ctx context.Context, projectID, conversationID string, target githubRemote) (githubCreateContext, error) {
	workspace, err := s.resolveRequestWorkspace(ctx, projectID, conversationID)
	if err != nil {
		return githubCreateContext{}, err
	}
	runner, repo, err := s.gitRunnerForWorkspacePath(ctx, workspace.Project.Runner, workspace.Workspace.Path)
	if err != nil {
		return githubCreateContext{}, err
	}
	git, ok := runner.(workspaceGitRunner)
	if !ok {
		return githubCreateContext{}, errors.New("workspace git unavailable")
	}
	remotes, err := git.runGit(ctx, repo, "remote", "-v")
	if err != nil {
		return githubCreateContext{}, err
	}
	found := false
	for _, remote := range parseGitHubRemotes(string(remotes)) {
		if remote == target {
			found = true
			break
		}
	}
	if !found {
		return githubCreateContext{}, githubStale("当前工作区的目标仓库已变化，请刷新仓库列表。")
	}
	snapshot, err := runner.Snapshot(ctx, repo)
	if err != nil {
		return githubCreateContext{}, err
	}
	if snapshot.Head.Detached || !isFullGitObjectID(snapshot.Head.OID) || snapshot.Head.Branch == "" {
		return githubCreateContext{}, githubStale("请切换到有提交的本地分支。")
	}
	return githubCreateContext{
		Branch: snapshot.Head.Branch, Head: snapshot.Head.OID, WorkspaceID: workspace.Workspace.ID, Upstream: snapshot.Head.Upstream,
		Dirty: snapshot.Worktree != (GitWorktreeSummary{}), PushRemotes: githubPushRemotes(string(remotes)),
	}, nil
}

func writeGitHubWorkspaceError(w http.ResponseWriter, err error) {
	var problem *githubCIError
	if errors.As(err, &problem) {
		writeGitHubError(w, err)
		return
	}
	writeGitHubProjectError(w, err)
}

func (s *Server) githubPullCreateContext(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	remote, ok := s.githubRemoteForRequest(w, r)
	if !ok {
		return
	}
	data, err := s.githubWorkspaceBranch(r.Context(), chi.URLParam(r, "projectID"), r.URL.Query().Get("conversationId"), remote)
	if err != nil {
		writeGitHubWorkspaceError(w, err)
		return
	}
	var repository struct {
		DefaultBranch string `json:"default_branch"`
	}
	err = s.githubRequest(r.Context(), http.MethodGet, "repos/"+remote.Repo, nil, &repository, "--jq", "{default_branch}")
	data.DefaultBranch = repository.DefaultBranch
	if err != nil {
		writeGitHubError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, data)
}

type githubCreatePullInput struct {
	WorkspaceID string       `json:"workspaceId"`
	Source      githubRemote `json:"source"`
	HeadSHA     string       `json:"headSha"`
	Branch      string       `json:"branch"`
	Base        string       `json:"base"`
	Title       string       `json:"title"`
	Body        string       `json:"body"`
	Draft       bool         `json:"draft"`
}

func (s *Server) findOpenGitHubPull(ctx context.Context, repo string, input githubCreatePullInput) (*githubPull, error) {
	owner, _, _ := strings.Cut(input.Source.Repo, "/")
	query := url.Values{"state": {"open"}, "head": {owner + ":" + input.Branch}, "base": {input.Base}, "per_page": {"100"}}
	var pulls []githubPull
	if err := s.githubRequest(ctx, http.MethodGet, "repos/"+repo+"/pulls?"+query.Encode(), nil, &pulls, "--jq", githubPullListFields); err != nil {
		return nil, err
	}
	for _, pull := range pulls {
		if pull.Head.Repo != nil && strings.EqualFold(pull.Head.Repo.Name, input.Source.Repo) &&
			pull.Head.Ref == input.Branch && pull.Base.Ref == input.Base {
			return &pull, nil
		}
	}
	return nil, nil
}

func (s *Server) githubCreatePull(w http.ResponseWriter, r *http.Request) {
	remote, ok := s.githubRemoteForRequest(w, r)
	if !ok {
		return
	}
	var input githubCreatePullInput
	if !decode(w, r, &input) {
		return
	}
	input.Title = strings.TrimSpace(input.Title)
	if input.Title == "" || len(input.Title) > 1024 || len(input.Body) > 65536 || input.Base == "" ||
		input.Branch == "" || validateGitRef(input.Base) != nil || validateGitRef(input.Branch) != nil ||
		!isFullGitObjectID(input.HeadSHA) || (input.Source.Repo == remote.Repo && input.Base == input.Branch) {
		githubInvalid(w, "请填写有效的 PR 标题，并选择不同的源分支和目标分支。")
		return
	}
	ctx := r.Context()
	local, err := s.githubWorkspaceBranch(ctx, chi.URLParam(r, "projectID"), r.URL.Query().Get("conversationId"), remote)
	if err != nil {
		writeGitHubWorkspaceError(w, err)
		return
	}
	if local.WorkspaceID != input.WorkspaceID || local.Branch != input.Branch || local.Head != input.HeadSHA {
		writeGitHubError(w, githubStale("当前工作区的分支或提交已变化，请更新创建表单。"))
		return
	}
	sourceFound := false
	for _, source := range local.PushRemotes {
		if source == input.Source {
			sourceFound = true
			break
		}
	}
	if !sourceFound {
		writeGitHubError(w, githubStale("源分支的推送仓库已变化，请更新创建表单。"))
		return
	}
	release, ok := s.githubWriteLock(w, "create:"+remote.Repo+":"+input.Source.Repo+":"+input.Branch+":"+input.Base)
	if !ok {
		return
	}
	defer release()
	existing, err := s.findOpenGitHubPull(ctx, remote.Repo, input)
	if err != nil {
		writeGitHubError(w, err)
		return
	}
	if existing != nil {
		writeJSON(w, http.StatusOK, map[string]any{"pull": existing, "existing": true})
		return
	}
	var ref struct{ Object struct{ SHA string } }
	path := fmt.Sprintf("repos/%s/git/ref/heads/%s", input.Source.Repo, url.PathEscape(input.Branch))
	err = s.githubRequest(ctx, http.MethodGet, path, nil, &ref)
	var problem *githubCIError
	if err != nil && (!errors.As(err, &problem) || problem.code != "github_not_found") {
		writeGitHubError(w, err)
		return
	}
	if ref.Object.SHA != input.HeadSHA {
		writeGitHubError(w, githubError(http.StatusConflict, "github_push_needed", "源分支在 GitHub 上的提交与当前工作区不同。请先核对并推送当前分支。"))
		return
	}
	owner, repoName, _ := strings.Cut(input.Source.Repo, "/")
	payload := map[string]any{"head": input.Branch, "base": input.Base, "title": input.Title, "body": input.Body, "draft": input.Draft}
	if input.Source.Repo != remote.Repo {
		payload["head"] = owner + ":" + input.Branch
		targetOwner, _, _ := strings.Cut(remote.Repo, "/")
		if owner == targetOwner {
			payload["head_repo"] = repoName
		}
	}
	var pull githubPull
	err = s.githubRequest(ctx, http.MethodPost, "repos/"+remote.Repo+"/pulls", payload, &pull, "--jq", githubPullFields)
	if err != nil {
		if existing, _ = s.findOpenGitHubPull(ctx, remote.Repo, input); existing != nil {
			writeJSON(w, http.StatusOK, map[string]any{"pull": existing, "existing": true})
			return
		}
		if githubMutationUncertain(err) {
			err = githubWriteUnknown()
		}
		writeGitHubError(w, err)
		return
	}
	if pull.Number < 1 {
		writeGitHubError(w, githubWriteUnknown())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"pull": pull, "headChanged": pull.Head.SHA != input.HeadSHA})
}

const githubPullDetailQuery = `query($owner:String!, $name:String!, $number:Int!) {
  viewer { login }
  repository(owner:$owner, name:$name) {
    viewerPermission mergeCommitAllowed squashMergeAllowed rebaseMergeAllowed
    pullRequest(number:$number) {
      id title body state isDraft mergedAt viewerDidAuthor viewerCanUpdate
      headRefOid baseRefOid headRefName baseRefName mergeable mergeStateStatus reviewDecision
      headRepository { nameWithOwner }
      isInMergeQueue isMergeQueueEnabled mergeQueueEntry { position state }
      author { login } mergeCommit { oid }
      reviews(last:20) { nodes { id author { login } state submittedAt bodyText url } }
    }
  }
}`

type githubPullDetail struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	Body            string `json:"body"`
	State           string `json:"state"`
	IsDraft         bool   `json:"isDraft"`
	MergedAt        string `json:"mergedAt"`
	ViewerDidAuthor bool   `json:"viewerDidAuthor"`
	ViewerCanUpdate bool   `json:"viewerCanUpdate"`
	HeadRefOID      string `json:"headRefOid"`
	BaseRefOID      string `json:"baseRefOid"`
	HeadRefName     string `json:"headRefName"`
	BaseRefName     string `json:"baseRefName"`
	Mergeable       string `json:"mergeable"`
	MergeState      string `json:"mergeStateStatus"`
	ReviewDecision  string `json:"reviewDecision"`
	Author          *struct {
		Login string `json:"login"`
	} `json:"author"`
	HeadRepository *struct {
		Name string `json:"nameWithOwner"`
	} `json:"headRepository"`
	IsInMergeQueue      bool `json:"isInMergeQueue"`
	IsMergeQueueEnabled bool `json:"isMergeQueueEnabled"`
	MergeQueueEntry     *struct {
		State    string `json:"state"`
		Position int    `json:"position"`
	} `json:"mergeQueueEntry"`
	CanEnqueue  bool `json:"canEnqueue"`
	MergeCommit *struct {
		OID string `json:"oid"`
	} `json:"mergeCommit"`
	Reviews      json.RawMessage `json:"reviews"`
	Viewer       string          `json:"viewer"`
	MergeMethods []string        `json:"mergeMethods"`
	MergeBlocked string          `json:"mergeBlocked"`
}

func githubMergeReason(pull githubPullDetail, permission string) string {
	switch {
	case pull.State != "OPEN":
		return "此 PR 已结束。"
	case pull.IsDraft:
		return "草稿 PR 需要先标记为可审查。"
	case permission != "ADMIN" && permission != "MAINTAIN" && permission != "WRITE":
		return "当前 GitHub 账号没有仓库合并权限。"
	case pull.Mergeable == "CONFLICTING" || pull.MergeState == "DIRTY":
		return "源分支与目标分支存在合并冲突。"
	case pull.Mergeable != "MERGEABLE":
		return "GitHub 正在计算可合并性，请稍后刷新。"
	case pull.ReviewDecision == "CHANGES_REQUESTED":
		return "审查要求修改，请处理后重新请求审查。"
	case pull.ReviewDecision == "REVIEW_REQUIRED":
		return "目标分支仍需要审查批准。"
	case pull.IsMergeQueueEnabled:
		return "目标分支使用合并队列。由 GitHub 检查入队条件并完成合并。"
	case pull.MergeState == "BEHIND":
		return "目标分支要求先同步最新提交。"
	case pull.MergeState == "BLOCKED":
		return "GitHub 分支规则阻止合并。请检查必需的检查项、审查或合并队列。"
	case len(pull.MergeMethods) == 0:
		return "当前仓库未启用直接合并方式。"
	case pull.MergeState != "CLEAN" && pull.MergeState != "HAS_HOOKS" && pull.MergeState != "UNSTABLE":
		return "GitHub 尚未确认可以直接合并，请刷新或查看 GitHub。"
	default:
		return ""
	}
}

func (s *Server) readGitHubPullDetail(ctx context.Context, repo string, number int64) (*githubPullDetail, error) {
	owner, name, _ := strings.Cut(repo, "/")
	var response struct {
		Data struct {
			Viewer     struct{ Login string }
			Repository *struct {
				ViewerPermission                                           string
				MergeCommitAllowed, SquashMergeAllowed, RebaseMergeAllowed bool
				PullRequest                                                *githubPullDetail
			}
		}
		Errors []json.RawMessage
	}
	payload := map[string]any{"query": githubPullDetailQuery, "variables": map[string]any{"owner": owner, "name": name, "number": number}}
	if err := s.githubRequest(ctx, http.MethodPost, "graphql", payload, &response); err != nil {
		return nil, err
	}
	repository := response.Data.Repository
	if len(response.Errors) > 0 || repository == nil || repository.PullRequest == nil {
		return nil, githubError(http.StatusBadGateway, "github_bad_response", "GitHub 未返回完整的 PR 详情。请检查访问权限或在 GitHub 查看。")
	}
	pull := repository.PullRequest
	pull.Viewer = response.Data.Viewer.Login
	if repository.MergeCommitAllowed {
		pull.MergeMethods = append(pull.MergeMethods, "merge")
	}
	if repository.SquashMergeAllowed {
		pull.MergeMethods = append(pull.MergeMethods, "squash")
	}
	if repository.RebaseMergeAllowed {
		pull.MergeMethods = append(pull.MergeMethods, "rebase")
	}
	pull.MergeBlocked = githubMergeReason(*pull, repository.ViewerPermission)
	pull.CanEnqueue = pull.IsMergeQueueEnabled && !pull.IsInMergeQueue && pull.State == "OPEN" && !pull.IsDraft &&
		pull.Mergeable == "MERGEABLE" && pull.ID != "" &&
		(repository.ViewerPermission == "ADMIN" || repository.ViewerPermission == "MAINTAIN" || repository.ViewerPermission == "WRITE")
	return pull, nil
}

func (s *Server) githubPullDetail(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	remote, ok := s.githubRemoteForRequest(w, r)
	if !ok {
		return
	}
	number, ok := githubPositiveParam(w, chi.URLParam(r, "number"))
	if !ok {
		return
	}
	pull, err := s.readGitHubPullDetail(r.Context(), remote.Repo, number)
	if err != nil {
		writeGitHubError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pull)
}

func (s *Server) githubPullChanges(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	remote, ok := s.githubRemoteForRequest(w, r)
	if !ok {
		return
	}
	number, ok := githubPositiveParam(w, chi.URLParam(r, "number"))
	if !ok {
		return
	}
	page, ok := githubPage(w, r)
	if !ok {
		return
	}
	kind, fields := "files", "map({filename,status,additions,deletions,patch:(.patch // \"\" | .[:12000]),patchTruncated:((.patch // \"\") | length > 12000)})"
	if strings.HasSuffix(r.URL.Path, "/comments") {
		kind, fields = "comments", "map({id,path,line,side,original_line,commit_id,body,user:.user.login})"
	}
	if strings.HasSuffix(r.URL.Path, "/commits") {
		kind, fields = "commits", "map({sha,message:(.commit.message | .[:1000]),author:.commit.author.name})"
	}
	rows := []json.RawMessage{}
	pullPath := githubPullPath(remote.Repo, number)
	head, base := r.URL.Query().Get("head"), r.URL.Query().Get("baseSha")
	if kind != "comments" {
		if !isFullGitObjectID(head) || !isFullGitObjectID(base) {
			githubInvalid(w, "缺少待查看的 PR 提交，请刷新详情。")
			return
		}
		if err := s.verifyGitHubDiffRefs(r.Context(), pullPath, head, base); err != nil {
			writeGitHubError(w, err)
			return
		}
	}
	path := fmt.Sprintf("%s/%s?per_page=20&page=%d", pullPath, kind, page)
	if err := s.githubRequest(r.Context(), http.MethodGet, path, nil, &rows, "--jq", fields); err != nil {
		writeGitHubError(w, err)
		return
	}
	if kind != "comments" {
		if err := s.verifyGitHubDiffRefs(r.Context(), pullPath, head, base); err != nil {
			writeGitHubError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows, "hasMore": len(rows) == 20})
}

func (s *Server) verifyGitHubDiffRefs(ctx context.Context, path, head, base string) error {
	var refs struct{ Head, Base string }
	if err := s.githubRequest(ctx, http.MethodGet, path, nil, &refs, "--jq", "{head:.head.sha,base:.base.sha}"); err != nil {
		return err
	}
	if refs.Head != head || refs.Base != base {
		return githubStale("PR 的源提交或目标提交已变化。请刷新 PR 详情。")
	}
	return nil
}

func (s *Server) githubMergePull(w http.ResponseWriter, r *http.Request) {
	remote, ok := s.githubRemoteForRequest(w, r)
	if !ok {
		return
	}
	number, ok := githubPositiveParam(w, chi.URLParam(r, "number"))
	if !ok {
		return
	}
	var input struct {
		Method  string `json:"method"`
		Head    string `json:"head"`
		Base    string `json:"base"`
		BaseSHA string `json:"baseSha"`
		Viewer  string `json:"viewer"`
	}
	if !decode(w, r, &input) {
		return
	}
	if !isFullGitObjectID(input.Head) || !isFullGitObjectID(input.BaseSHA) || input.Base == "" || input.Viewer == "" ||
		(input.Method != "merge" && input.Method != "squash" && input.Method != "rebase") {
		githubInvalid(w, "合并信息不完整，请刷新 PR。")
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
	if !strings.EqualFold(input.Viewer, pull.Viewer) {
		writeGitHubError(w, githubStale("GitHub 登录账号已变化，请刷新后重新确认。"))
		return
	}
	if pull.HeadRefOID != input.Head || pull.BaseRefName != input.Base || (pull.State != "MERGED" && pull.BaseRefOID != input.BaseSHA) {
		writeGitHubError(w, githubStale("PR 的源提交或目标分支已变化，请刷新后重新确认。"))
		return
	}
	if pull.State == "MERGED" {
		writeJSON(w, http.StatusOK, pull)
		return
	}
	if pull.MergeBlocked != "" {
		writeGitHubError(w, githubStale(pull.MergeBlocked))
		return
	}
	allowed := false
	for _, method := range pull.MergeMethods {
		if method == input.Method {
			allowed = true
			break
		}
	}
	if !allowed {
		writeGitHubError(w, githubStale("仓库已停用所选的合并方式，请刷新。"))
		return
	}
	var result struct{ Merged bool }
	err = s.githubRequest(ctx, http.MethodPut, path+"/merge", map[string]string{"sha": input.Head, "merge_method": input.Method}, &result)
	verified, readErr := s.readGitHubPullDetail(ctx, remote.Repo, number)
	if readErr == nil && verified.State == "MERGED" && verified.HeadRefOID == input.Head && verified.BaseRefName == input.Base {
		writeJSON(w, http.StatusOK, verified)
		return
	}
	if err != nil && !githubMutationUncertain(err) {
		writeGitHubError(w, err)
		return
	}
	if err == nil && !result.Merged {
		writeGitHubError(w, githubStale("GitHub 未合并此 PR，请刷新查看最新阻塞原因。"))
		return
	}
	writeGitHubError(w, githubWriteUnknown())
}
