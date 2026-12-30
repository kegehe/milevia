package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func seedGitHubWorkbench(t *testing.T) (*Server, string) {
	t.Helper()
	s := newTestServer(t)
	repo := newTempGitRepository(t)
	runGitForTest(t, repo, "commit", "--allow-empty", "-m", "fixture")
	runGitForTest(t, repo, "branch", "-m", "feature/one")
	runGitForTest(t, repo, "remote", "add", "upstream", "https://github.com/team/project")
	runGitForTest(t, repo, "remote", "add", "origin", "https://github.com/team/project")
	runGitForTest(t, repo, "remote", "set-url", "--push", "origin", "https://github.com/contributor/project")
	seedGitProjectForTest(t, s, "github-project", repo)
	return s, strings.TrimSpace(gitOutputForTest(t, repo, "rev-parse", "HEAD"))
}

func gitHubResponse(t *testing.T, dest, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, dest); err != nil {
		t.Fatal(err)
	}
}

func TestGitHubWorkbenchCreatesForkPullAndReconcilesTimeout(t *testing.T) {
	s, head := seedGitHubWorkbench(t)
	const prefix = "/api/projects/github-project/github/"
	const query = "?remote=upstream&repo=team%2Fproject"
	currentRemoteSHA := strings.Repeat("b", 40)
	created := false
	postCount := 0
	pull := map[string]any{
		"number": 17, "title": "Feature", "state": "open",
		"head": map[string]any{"ref": "feature/one", "sha": head, "repo": map[string]string{"full_name": "contributor/project"}},
		"base": map[string]string{"ref": "main"},
	}
	s.githubAPI = func(_ context.Context, method, path string, body, out any, _ ...string) error {
		switch {
		case path == "repos/team/project":
			gitHubResponse(t, out, map[string]string{"default_branch": "main"})
		case strings.HasPrefix(path, "repos/team/project/pulls?"):
			u, _ := url.Parse(path)
			if u.Query().Get("head") != "contributor:feature/one" || u.Query().Get("base") != "main" {
				t.Fatalf("wrong fork lookup: %s", path)
			}
			if created {
				gitHubResponse(t, out, []any{pull})
			} else {
				gitHubResponse(t, out, []any{})
			}
		case path == "repos/contributor/project/git/ref/heads/feature%2Fone":
			gitHubResponse(t, out, map[string]any{"object": map[string]string{"sha": currentRemoteSHA}})
		case path == "repos/team/project/pulls" && method == http.MethodPost:
			postCount++
			fields := body.(map[string]any)
			if fields["head"] != "contributor:feature/one" || fields["base"] != "main" || fields["draft"] != true {
				t.Fatalf("wrong pull payload: %v", fields)
			}
			created = true
			return githubError(http.StatusGatewayTimeout, "github_timeout", "fixture timeout")
		default:
			t.Fatalf("unexpected GitHub read: %s %s", method, path)
		}
		return nil
	}
	handler := s.routes()
	contextResponse := httptest.NewRecorder()
	handler.ServeHTTP(contextResponse, httptest.NewRequest(http.MethodGet, prefix+"pull-creation"+query, nil))
	var values githubCreateContext
	if err := json.Unmarshal(contextResponse.Body.Bytes(), &values); err != nil || contextResponse.Code != 200 ||
		len(values.PushRemotes) != 2 || values.PushRemotes[1].Name != "upstream" || values.PushRemotes[0].Repo != "contributor/project" {
		t.Fatalf("invalid push remotes: status=%d response=%s", contextResponse.Code, contextResponse.Body.String())
	}
	input := githubCreatePullInput{
		WorkspaceID: values.WorkspaceID, Source: githubRemote{Name: "origin", Repo: "contributor/project"},
		HeadSHA: head, Branch: "feature/one", Base: "main", Title: "Feature", Draft: true,
	}
	create := func(expectedStatus int, expected string) {
		t.Helper()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, prefix+"pulls"+query, jsonBody(t, input)))
		if recorder.Code != expectedStatus || !strings.Contains(recorder.Body.String(), expected) {
			t.Fatalf("create response %d: %s", recorder.Code, recorder.Body.String())
		}
	}
	input.Source.Repo = "team/project"
	create(http.StatusConflict, "github_stale")
	input.Source.Repo = "contributor/project"
	create(http.StatusConflict, "github_push_needed")
	currentRemoteSHA = head
	create(http.StatusOK, `"existing":true`)
	create(http.StatusOK, `"number":17`)
	if postCount != 1 {
		t.Fatalf("repeated pull creation: %d", postCount)
	}
}

func TestGitHubWorkbenchPushRejectsChangedCommitAndRemote(t *testing.T) {
	s, head := seedGitHubWorkbench(t)
	handler := s.routes()
	summary := httptest.NewRecorder()
	handler.ServeHTTP(summary, httptest.NewRequest(http.MethodGet, "/api/projects/github-project/git/summary", nil))
	var state struct{ StateToken string }
	if err := json.Unmarshal(summary.Body.Bytes(), &state); err != nil || summary.Code != http.StatusOK || state.StateToken == "" {
		t.Fatalf("cannot obtain git state token: %s", summary.Body.String())
	}
	for _, test := range []struct{ head, repo string }{
		{strings.Repeat("a", 40), "contributor/project"},
		{head, "team/project"},
	} {
		result := httptest.NewRecorder()
		request := map[string]any{
			"remote": "origin", "branch": "feature/one", "stateToken": state.StateToken,
			"expectedHead": test.head, "expectedRepo": test.repo,
		}
		handler.ServeHTTP(result, httptest.NewRequest(http.MethodPost, "/api/projects/github-project/git/push", jsonBody(t, request)))
		if result.Code != http.StatusConflict || !strings.Contains(result.Body.String(), "github_stale") {
			t.Fatalf("unexpected push response %d: %s", result.Code, result.Body.String())
		}
	}
}

func TestGitHubWorkbenchMergeChecksFreshnessAndRules(t *testing.T) {
	s, _ := seedGitHubWorkbench(t)
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	next := strings.Repeat("c", 40)
	state, mergeState, writes := "OPEN", "BLOCKED", 0
	s.githubAPI = func(_ context.Context, method, path string, body, out any, _ ...string) error {
		switch {
		case path == "graphql":
			pull := map[string]any{"headRefOid": head, "baseRefName": "main", "baseRefOid": base, "state": state,
				"mergeable": "MERGEABLE", "mergeStateStatus": mergeState}
			repository := map[string]any{"viewerPermission": "WRITE", "squashMergeAllowed": true, "pullRequest": pull}
			gitHubResponse(t, out, map[string]any{"data": map[string]any{"repository": repository, "viewer": map[string]string{"login": "fixture"}}})
		case method == http.MethodPut && path == "repos/team/project/pulls/42/merge":
			writes++
			payload := body.(map[string]string)
			if payload["sha"] != head || payload["merge_method"] != "squash" {
				t.Fatalf("merge did not bind reviewed commit: %v", payload)
			}
			state = "MERGED"
			return githubError(http.StatusGatewayTimeout, "github_timeout", "fixture timeout")
		default:
			t.Fatalf("unexpected GitHub request %s %s", method, path)
		}
		return nil
	}
	handler := s.routes()
	submit := func(headInput, baseInput, method string, expectedStatus int) {
		t.Helper()
		recorder := httptest.NewRecorder()
		input := map[string]string{"head": headInput, "base": "main", "baseSha": baseInput, "method": method, "viewer": "fixture"}
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/projects/github-project/github/pulls/42/merge?remote=upstream&repo=team%2Fproject", jsonBody(t, input)))
		if recorder.Code != expectedStatus {
			t.Fatalf("merge response %d: %s", recorder.Code, recorder.Body.String())
		}
	}
	submit(head, base, "squash", http.StatusConflict)
	mergeState = "CLEAN"
	submit(next, base, "squash", http.StatusConflict)
	submit(head, next, "squash", http.StatusConflict)
	submit(head, base, "rebase", http.StatusConflict)
	submit(head, base, "squash", http.StatusOK)
	submit(head, base, "squash", http.StatusOK)
	if writes != 1 {
		t.Fatalf("expected one GitHub merge: %d", writes)
	}
}

func TestGitHubWorkbenchQueueAndLineComment(t *testing.T) {
	s, _ := seedGitHubWorkbench(t)
	head := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	inQueue := false
	mutations := 0
	commentWrites := 0
	s.githubAPI = func(_ context.Context, method, path string, body, out any, _ ...string) error {
		switch {
		case path == "graphql":
			data := body.(map[string]any)
			if strings.Contains(data["query"].(string), "enqueuePullRequest") {
				mutations++
				if data["variables"].(map[string]string)["head"] != head {
					t.Fatalf("wrong expected merge-queue head: %v", data)
				}
				inQueue = true
				gitHubResponse(t, out, map[string]any{})
				return nil
			}
			pull := map[string]any{"id": "test-pull", "headRefOid": head, "baseRefName": "main", "baseRefOid": base, "state": "OPEN",
				"mergeable": "MERGEABLE", "mergeStateStatus": "BLOCKED", "isMergeQueueEnabled": true, "isInMergeQueue": inQueue}
			repository := map[string]any{"viewerPermission": "WRITE", "squashMergeAllowed": true, "pullRequest": pull}
			gitHubResponse(t, out, map[string]any{"data": map[string]any{"repository": repository, "viewer": map[string]string{"login": "fixture"}}})
		case method == http.MethodPost && path == "repos/team/project/pulls/17/comments":
			commentWrites++
			fields := body.(map[string]any)
			if fields["commit_id"] != head || fields["path"] != "README.md" || fields["line"] != 4 || fields["side"] != "RIGHT" {
				t.Fatalf("wrong line comment target: %v", fields)
			}
		default:
			t.Fatalf("unexpected GitHub request: %s %s", method, path)
		}
		return nil
	}
	handler := s.routes()
	submit := func(input map[string]any, status int) {
		t.Helper()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/projects/github-project/github/pulls/17/operation?remote=upstream&repo=team%2Fproject", jsonBody(t, input)))
		if recorder.Code != status {
			t.Fatalf("operation response %d: %s", recorder.Code, recorder.Body.String())
		}
	}
	submit(map[string]any{"action": "enqueue", "head": base, "base": "main", "baseSha": base, "viewer": "fixture"}, http.StatusConflict)
	submit(map[string]any{"action": "enqueue", "head": head, "base": "main", "baseSha": head, "viewer": "fixture"}, http.StatusConflict)
	submit(map[string]any{"action": "enqueue", "head": head, "base": "main", "baseSha": base, "viewer": "fixture"}, http.StatusOK)
	submit(map[string]any{"action": "enqueue", "head": head, "base": "main", "baseSha": base, "viewer": "fixture"}, http.StatusOK)
	comment := map[string]any{"action": "line_comment", "head": head, "baseSha": head, "path": "README.md", "line": 4, "side": "RIGHT",
		"body": "fixture", "requestId": "72386751-e676-48e7-af77-47bcd33921d4"}
	submit(comment, http.StatusConflict)
	comment["baseSha"] = base
	submit(comment, http.StatusAccepted)
	submit(comment, http.StatusAccepted)
	if mutations != 1 || commentWrites != 1 {
		t.Fatalf("duplicate GitHub operations: mergeQueue=%d lineComment=%d", mutations, commentWrites)
	}
}

func TestGitHubWorkbenchEditPreservesConcurrentTitleAndBody(t *testing.T) {
	s, _ := seedGitHubWorkbench(t)
	head := strings.Repeat("a", 40)
	title, body := "Original title", "Updated separately on GitHub"
	writes := 0
	s.githubAPI = func(_ context.Context, method, path string, input, out any, _ ...string) error {
		if path == "graphql" {
			pull := map[string]any{"state": "OPEN", "title": title, "body": body, "headRefOid": head, "viewerCanUpdate": true}
			repository := map[string]any{"pullRequest": pull}
			gitHubResponse(t, out, map[string]any{"data": map[string]any{"repository": repository}})
			return nil
		}
		if method != http.MethodPatch || path != "repos/team/project/pulls/17" {
			t.Fatalf("unexpected GitHub request: %s %s", method, path)
		}
		writes++
		fields := input.(map[string]string)
		title, body = fields["title"], fields["body"]
		gitHubResponse(t, out, map[string]any{"title": title, "body": body})
		return nil
	}
	handler := s.routes()
	submit := func(originalBody string, status int) {
		t.Helper()
		input := map[string]any{"action": "edit", "head": head, "title": "My title", "body": "My draft",
			"original": map[string]string{"title": "Original title", "body": originalBody}}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/projects/github-project/github/pulls/17/operation?remote=upstream&repo=team%2Fproject", jsonBody(t, input)))
		if recorder.Code != status {
			t.Fatalf("unexpected edit response: %d %s", recorder.Code, recorder.Body.String())
		}
	}
	submit("Original body", http.StatusConflict)
	submit(body, http.StatusOK)
	submit("Updated separately on GitHub", http.StatusOK)
	if writes != 1 || body != "My draft" {
		t.Fatalf("expected a single confirmed write, got writes=%d body=%s", writes, body)
	}
}

func TestGitHubWorkbenchHistoricalAttemptUsesItsOwnStatus(t *testing.T) {
	s, _ := seedGitHubWorkbench(t)
	s.githubAPI = func(_ context.Context, method, path string, _, out any, _ ...string) error {
		if method != http.MethodGet {
			t.Fatalf("unexpected GitHub request: %s %s", method, path)
		}
		switch path {
		case "repos/team/project/actions/runs/71":
			gitHubResponse(t, out, githubWorkflowRun{ID: 71, RunAttempt: 2, Status: "completed", Conclusion: "success"})
		case "repos/team/project/actions/jobs/91":
			gitHubResponse(t, out, githubJob{ID: 91, RunID: 71, RunAttempt: 1, Status: "completed"})
		case "repos/team/project/actions/runs/71/attempts/1":
			gitHubResponse(t, out, githubWorkflowRun{ID: 71, RunAttempt: 1, Status: "completed", Conclusion: "failure"})
		case "repos/team/project/actions/runs/71/attempts/1/jobs?per_page=30&page=1":
			gitHubResponse(t, out, []githubJob{{ID: 92, RunID: 71, RunAttempt: 1}})
		default:
			t.Fatalf("unexpected GitHub request: %s", path)
		}
		return nil
	}
	handler := s.routes()
	for _, selector := range []string{"attempt=1", "job=91"} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/projects/github-project/github/actions/runs/71?remote=upstream&repo=team%2Fproject&"+selector, nil))
		var detail struct {
			Run                              githubWorkflowRun
			Attempt                          int
			AttemptStatus, AttemptConclusion string
			Jobs                             []githubJob
			SelectedJob                      *githubJob
		}
		err := json.Unmarshal(recorder.Body.Bytes(), &detail)
		if err != nil || recorder.Code != http.StatusOK || detail.Run.RunAttempt != 2 || detail.Attempt != 1 ||
			detail.Run.Conclusion != "success" || detail.AttemptStatus != "completed" || detail.AttemptConclusion != "failure" ||
			len(detail.Jobs) != 1 || detail.Jobs[0].ID != 92 {
			t.Fatalf("wrong attempt detail: %d %s", recorder.Code, recorder.Body.String())
		}
		if selector == "job=91" && (detail.SelectedJob == nil || detail.SelectedJob.ID != 91 || detail.SelectedJob.Status != "completed") {
			t.Fatalf("target job lost outside the first page: %s", recorder.Body.String())
		}
	}
}

func TestGitHubWorkbenchRerunClaimsAttemptOnce(t *testing.T) {
	s, _ := seedGitHubWorkbench(t)
	runAttempt, posts := 1, 0
	timesOut := true
	s.githubAPI = func(_ context.Context, method, path string, _, out any, _ ...string) error {
		if method == http.MethodGet && path == "repos/team/project/actions/runs/71" {
			gitHubResponse(t, out, githubWorkflowRun{ID: 71, RunAttempt: runAttempt, Status: "completed", Conclusion: "failure"})
			return nil
		}
		if method != http.MethodPost || path != "repos/team/project/actions/runs/71/rerun-failed-jobs" {
			t.Fatalf("unexpected GitHub request: %s %s", method, path)
		}
		posts++
		if timesOut {
			return githubError(http.StatusGatewayTimeout, "github_timeout", "fixture timeout")
		}
		return nil
	}
	handler := s.routes()
	submit := func(attempt int, expectedStatus int) {
		t.Helper()
		recorder := httptest.NewRecorder()
		payload := map[string]any{"action": "rerun-failed-jobs", "attempt": attempt}
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/projects/github-project/github/actions/runs/71/operation?remote=upstream&repo=team%2Fproject", jsonBody(t, payload)))
		if recorder.Code != expectedStatus {
			t.Fatalf("rerun response %d: %s", recorder.Code, recorder.Body.String())
		}
	}
	submit(1, http.StatusConflict)
	submit(1, http.StatusConflict)
	if posts != 1 {
		t.Fatalf("unknown result was resubmitted: %d", posts)
	}
	runAttempt, timesOut = 2, false
	submit(1, http.StatusConflict)
	submit(2, http.StatusAccepted)
	submit(2, http.StatusAccepted)
	if posts != 2 {
		t.Fatalf("accepted result was resubmitted: %d", posts)
	}
}

func TestGitHubWorkbenchDispatchRejectsInvalidAndReplaysReceipt(t *testing.T) {
	s, _ := seedGitHubWorkbench(t)
	calls := 0
	s.githubAPI = func(_ context.Context, method, path string, body, _ any, _ ...string) error {
		if method != http.MethodPost || path != "repos/team/project/actions/workflows/42/dispatches" {
			t.Errorf("unexpected remote request: %s %s", method, path)
			return githubWriteUnknown()
		}
		payload := body.(map[string]any)
		if payload["ref"] != "feature/one" || payload["inputs"].(map[string]string)["suite"] != "web" {
			t.Errorf("wrong workflow payload: %#v", payload)
			return githubWriteUnknown()
		}
		calls++
		if calls == 1 {
			return githubError(http.StatusForbidden, "github_permission", "denied")
		}
		return nil
	}
	handler := s.routes()
	submit := func(remote, ref, id string, status int, code string) {
		t.Helper()
		target := "/api/projects/github-project/github/actions/workflows/42/dispatch?remote=" + remote + "&repo=team%2Fproject"
		input := map[string]any{"ref": ref, "requestId": id, "inputs": map[string]string{"suite": "web"}}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, target, jsonBody(t, input)))
		if response.Code != status || !strings.Contains(response.Body.String(), code) {
			t.Fatalf("expected %d/%s, got %d %s", status, code, response.Code, response.Body.String())
		}
	}
	const id = "9d893532-493a-47a8-ac4a-71c03ff2812b"
	submit("unknown", "feature/one", id, http.StatusConflict, "github_remote_changed")
	submit("origin", "bad ref", id, http.StatusBadRequest, "github_invalid_input")
	submit("origin", "feature/one", "invalid", http.StatusBadRequest, "github_invalid_input")
	submit("origin", "feature/one", id, http.StatusForbidden, "github_permission")
	submit("origin", "feature/one", id, http.StatusAccepted, "accepted")
	submit("upstream", "feature/one", id, http.StatusAccepted, "accepted")
	submit("origin", "other-branch", id, http.StatusConflict, "github_stale")
	if calls != 2 {
		t.Fatalf("expected a denied write and one accepted dispatch, got %d calls", calls)
	}
}

func TestGitHubWorkbenchCancelUsesCurrentAttemptAndRetainsReceipt(t *testing.T) {
	s, _ := seedGitHubWorkbench(t)
	run := githubWorkflowRun{ID: 71, RunAttempt: 2, Status: "in_progress"}
	calls := 0
	s.githubAPI = func(_ context.Context, method, path string, body, out any, _ ...string) error {
		switch {
		case method == http.MethodGet && path == "repos/team/project/actions/runs/71":
			gitHubResponse(t, out, run)
		case method == http.MethodPost && path == "repos/team/project/actions/runs/71/cancel":
			if body != nil {
				t.Errorf("unexpected cancel payload: %#v", body)
			}
			calls++
		default:
			t.Errorf("unexpected remote request: %s %s", method, path)
			return githubWriteUnknown()
		}
		return nil
	}
	handler := s.routes()
	submit := func(attempt, status int, code string) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/github-project/github/actions/runs/71/operation?remote=upstream&repo=team%2Fproject", jsonBody(t, map[string]any{"action": "cancel", "attempt": attempt})))
		if response.Code != status || !strings.Contains(response.Body.String(), code) {
			t.Fatalf("expected %d/%s, got %d %s", status, code, response.Code, response.Body.String())
		}
	}
	submit(1, http.StatusConflict, "github_stale")
	submit(2, http.StatusAccepted, "accepted")
	submit(2, http.StatusAccepted, "accepted")
	run.Status = "completed"
	submit(2, http.StatusConflict, "github_stale")
	if calls != 1 {
		t.Fatalf("expected one cancellation, got %d", calls)
	}
}
