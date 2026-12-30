package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGitHubCIRemotesAndActionsIdentity(t *testing.T) {
	remotes := parseGitHubRemotes(`origin git@github.com:Acme/widget.git (fetch)
origin https://github.com/acme/other.git (push)
upstream ssh://git@github.com/main/widget.git (fetch)
firewall ssh://git@ssh.github.com:443/acme/widget.git (fetch)
wrongPort ssh://git@ssh.github.com:22/acme/widget.git (fetch)
spoof https://github.com@github.com.example/acme/widget.git (fetch)
local file:///acme/widget (fetch)
bad https://github.com/acme/../widget (fetch)`)
	if len(remotes) != 3 || remotes[0] != (githubRemote{Name: "origin", Repo: "acme/widget"}) || remotes[1].Repo != "main/widget" || remotes[2] != (githubRemote{Name: "firewall", Repo: "acme/widget"}) {
		t.Fatalf("unexpected remotes: %#v", remotes)
	}
	run, job := githubActionsURL("acme/widget", "https://github.com/Acme/widget/actions/runs/50241399094/job/154954721580")
	if run != 50241399094 || job != 154954721580 {
		t.Fatalf("unexpected Actions ids: %d/%d", run, job)
	}
	for _, link := range []string{
		"https://github.com/acme/other/actions/runs/123/job/456",
		"https://github.com.example/acme/widget/actions/runs/123/job/456",
		"https://github.com/acme/widget/actions/runs/123",
	} {
		if run, job := githubActionsURL("acme/widget", link); run != 0 || job != 0 {
			t.Fatalf("accepted unrelated job URL %q", link)
		}
	}
}

func TestGitHubCIOnlyOffersCurrentFailure(t *testing.T) {
	checks := []githubCheck{
		{ID: "new", Name: "matrix test", Status: "completed", Conclusion: "success"},
		{ID: "other", Name: "matrix test", Status: "completed", Conclusion: "failure"},
		{ID: "replaced", Name: "build", Status: "in_progress"},
	}
	for _, id := range []string{"old", "new", "replaced"} {
		if _, ok := currentGitHubCheck(checks, id); ok {
			t.Fatalf("accepted missing, superseded or non-failing check %q", id)
		}
	}
	if check, ok := currentGitHubCheck(checks, "other"); !ok || check.ID != "other" {
		t.Fatalf("missed failing matrix job: %#v", check)
	}
}

func TestGitHubCIDisallowsHistoricalJobAfterWorkflowRerun(t *testing.T) {
	for _, attempt := range []githubWorkflowAttempt{
		{Number: 0}, {Number: 2, Status: "in_progress"}, {Number: 2, Status: "completed"},
	} {
		if err := attempt.check(1); err == nil {
			t.Fatalf("allowed an old job against workflow attempt %+v", attempt)
		}
	}
	if err := (githubWorkflowAttempt{Number: 2, Status: "in_progress"}).check(2); err != nil {
		t.Fatalf("a job can fail while its current workflow is still running: %v", err)
	}
}

func TestGitHubCILogExcerptUsesFailedStep(t *testing.T) {
	var job githubJob
	err := json.Unmarshal([]byte(`{"steps":[
		{"name":"test","conclusion":"failure","started_at":"2026-01-01T07:00:20Z","completed_at":"2026-01-01T07:00:22Z"},
		{"name":"cleanup test","conclusion":"failure","started_at":"2026-01-01T07:00:27Z","completed_at":"2026-01-01T07:00:29Z"}
	]}`), &job)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Join([]string{
		"2026-01-01T07:00:00Z package install",
		"2026-01-01T07:00:20.900Z \x1b[31mtest failed\x1b[0m",
		"2026-01-01T07:00:21Z GH_TOKEN=ghp_abcdefghijklmnopqrs",
		"build\ttest\t2026-01-01T07:00:22.900Z last assertion API_KEY=fixture-secret-value",
		"2026-01-01T07:00:25Z post job cleanup",
		"2026-01-01T07:00:28Z another failed step from https://user:fixture-password@example.test/build",
	}, "\n")
	got, clipped := githubLogExcerpt([]byte(lines), job, false)
	if !clipped || !strings.Contains(got, "test failed") || !strings.Contains(got, "last assertion") || !strings.Contains(got, "another failed step") {
		t.Fatalf("missing failed step output (clipped=%t): %q", clipped, got)
	}
	if strings.ContainsAny(got, "\x1b\r") || strings.Contains(got, "package install") || strings.Contains(got, "post job cleanup") || strings.Contains(got, "build\ttest") || strings.Contains(got, "abcdefghijklmnopqrs") || strings.Contains(got, "fixture-secret-value") || strings.Contains(got, "fixture-password") {
		t.Fatalf("unexpected excerpt (clipped=%t): %q", clipped, got)
	}
}

func TestGitHubCIPreviewKeepsCancellation(t *testing.T) {
	runtimeCtx, stop := context.WithCancel(context.Background())
	defer stop()
	s := &Server{runtimeCtx: runtimeCtx}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var observed error
	handler := s.detachWriteContext(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		observed = r.Context().Err()
	}))
	preview := httptest.NewRequest(http.MethodPost, "/api/projects/project/github/pulls/42/preview", nil).WithContext(ctx)
	handler.ServeHTTP(httptest.NewRecorder(), preview)
	if observed != context.Canceled {
		t.Fatalf("a superseded preview kept running: %v", observed)
	}
	send := httptest.NewRequest(http.MethodPost, "/api/projects/project/github/send", nil).WithContext(ctx)
	handler.ServeHTTP(httptest.NewRecorder(), send)
	if observed != nil {
		t.Fatalf("an accepted send lost its write context: %v", observed)
	}
}

func TestGitHubCIUnavailableTargetStillAllowsLogPreview(t *testing.T) {
	s := newTestServer(t)
	seedHandoffProject(t, s, "project")
	seedHandoffConversation(t, s, "conversation", "project", "idle", true)
	target, _, _, repo := s.githubFeedbackTarget(context.Background(), "project", "conversation")
	if target.Blocked == "" || repo != "" {
		t.Fatalf("unavailable workspace was accepted as a send target: %#v, %q", target, repo)
	}
}

func TestGitHubCIWorktreeAdmissionExcludesOrdinaryTurns(t *testing.T) {
	s := &Server{}
	release, ok := s.acquireWorkspace("workspace", "conversation:ordinary")
	if !ok {
		t.Fatal("ordinary run could not acquire workspace")
	}
	if _, err := s.admitWorkspace("workspace", "conversation:ci", false, true); err == nil {
		t.Fatal("CI admitted over another turn in the same worktree")
	}
	release()
	releaseCI, err := s.admitWorkspace("workspace", "conversation:ci", false, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.acquireWorkspace("workspace", "conversation:ordinary"); ok {
		t.Fatal("ordinary run joined the worktree while CI was running")
	}
	releaseCI()
	release, ok = s.acquireWorkspace("workspace", "conversation:ordinary")
	if !ok {
		t.Fatal("CI never released the workspace")
	}
	release()
}

func TestGitHubCIRejectsChangedWorkspaceBeforeRun(t *testing.T) {
	s := newTestServer(t)
	seedHandoffProject(t, s, "project")
	seedHandoffConversation(t, s, "conversation", "project", "idle", true)
	_, _, _, status, err := s.startMessage(context.Background(), "conversation", "CI failed", "github-ci:test", &runStartRecord{
		GitHub: &githubRunAdmission{ProjectID: "project", WorkspaceID: "old-workspace"},
	})
	if status != 409 || err == nil || !strings.Contains(err.Error(), "会话工作区已变化") {
		t.Fatalf("changed workspace: status=%d err=%v", status, err)
	}
}

type githubCISnapshotRunner struct {
	GitRunner
	head      GitHead
	operation GitConflictOperationType
}

func (git githubCISnapshotRunner) ConflictOverview(context.Context, string) (GitConflictOverview, error) {
	operation := git.operation
	if operation == "" {
		operation = GitConflictOperationNone
	}
	return GitConflictOverview{Context: GitConflictContext{OperationType: operation}}, nil
}

func TestGitHubCIRejectsUnfinishedMergeEvenWithoutConflicts(t *testing.T) {
	head := GitHead{OID: strings.Repeat("a", 40), Branch: "fix"}
	admission := githubRunAdmission{Head: head, Git: githubCISnapshotRunner{head: head, operation: GitConflictOperationMerge}}
	if err := admission.verifyBeforeStart(context.Background(), &Server{}); err == nil || !strings.Contains(err.Error(), "未结束的 Git 操作") {
		t.Fatalf("pending merge allowed a CI turn: %v", err)
	}
}

func TestGitHubCIRejectsCheckoutDuringRunnerReadiness(t *testing.T) {
	s := newTestServer(t)
	seedHandoffProject(t, s, "project")
	seedHandoffConversation(t, s, "conversation", "project", "idle", true)
	if _, err := s.db.Exec(`update projects set runner='wsl-local' where id='project'; update conversations set agent_runtime_id='wsl-local' where id='conversation'`); err != nil {
		t.Fatal(err)
	}
	var path string
	if err := s.db.QueryRow(`select path from projects where id='project'`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	ready := &admissionBlockingRunner{readyStarted: make(chan struct{}), releaseReady: make(chan struct{})}
	s.codexRunner, s.wslRunner = ready, ready
	head := GitHead{OID: strings.Repeat("a", 40), Branch: "fix"}
	git := &githubCISnapshotRunner{head: head}
	record := &runStartRecord{GitHub: &githubRunAdmission{ProjectID: "project", RunnerID: "wsl-local", Path: path, RepoPath: path, Head: head, Git: git}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, _, _, err := s.startMessage(ctx, "conversation", "CI failed", "github-ci:checkout", record)
		result <- err
	}()
	select {
	case <-ready.readyStarted:
		git.head.Branch = "other-branch"
		close(ready.releaseReady)
	case <-ctx.Done():
		close(ready.releaseReady)
		t.Fatal("agent readiness check did not start")
	}
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "提交、分支或冲突状态已变化") {
			t.Fatalf("send accepted a changed checkout: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("send did not resolve after readiness check")
	}
	var count int
	if err := s.db.QueryRow(`select count(*) from runs where conversation_id='conversation'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("changed checkout created a run: count=%d err=%v", count, err)
	}
}

func (git githubCISnapshotRunner) Snapshot(context.Context, string) (GitSnapshot, error) {
	return GitSnapshot{Head: git.head}, nil
}

func TestGitHubCIStartsOneRunAndReplaysReceipt(t *testing.T) {
	s := newTestServer(t)
	seedHandoffProject(t, s, "project")
	seedHandoffConversation(t, s, "conversation", "project", "idle", true)
	var path string
	if _, err := s.db.Exec(`update projects set runner='wsl-local' where id='project'; update conversations set agent_runtime_id='wsl-local' where id='conversation'`); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`select path from projects where id='project'`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	const prompt = "GitHub CI failed: tests did not pass"
	promptSeen := make(chan string, 1)
	s.codexRunner = runnerFunc(func(_ context.Context, request AgentRunRequest, _ AgentRunSink) error {
		promptSeen <- request.Prompt
		return nil
	})
	s.wslRunner = s.codexRunner
	head := GitHead{OID: strings.Repeat("a", 40), Branch: "fix"}
	evidence := githubCIEvidence{ProjectID: "project", ConversationID: "conversation", Head: head, Prompt: prompt, JobAttempt: 1}
	evidenceID := s.storeGitHubEvidence(evidence)
	record := &runStartRecord{GitHub: &githubRunAdmission{
		ProjectID: "project", RunnerID: "wsl-local", Path: path, RepoPath: path, Head: head, Git: githubCISnapshotRunner{head: head},
	}}
	message, runID, _, status, err := s.startMessage(context.Background(), "conversation", prompt, "github-ci:"+evidenceID, record)
	if status != http.StatusAccepted || err != nil || runID == "" {
		t.Fatalf("CI run was not accepted: status=%d run=%q err=%v", status, runID, err)
	}
	select {
	case got := <-promptSeen:
		if got != prompt {
			t.Fatalf("runner received unexpected prompt: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not receive the CI prompt")
	}
	// A fetch can change upstream counters without changing which failure was sent.
	evidence.Head.Ahead = 1
	if reopenedID := s.storeGitHubEvidence(evidence); reopenedID != evidenceID {
		t.Fatalf("reopening the same preview lost its send receipt: %q != %q", reopenedID, evidenceID)
	}
	replay := httptest.NewRecorder()
	s.routes().ServeHTTP(replay, httptest.NewRequest(http.MethodPost, "/api/projects/project/github/send", jsonBody(t, map[string]string{
		"evidenceId": evidenceID, "conversationId": "conversation",
	})))
	var receipt map[string]string
	if err := json.NewDecoder(replay.Body).Decode(&receipt); replay.Code != http.StatusAccepted || err != nil || receipt["runId"] != runID || receipt["messageId"] != message.ID {
		t.Fatalf("retry did not return original receipt: status=%d receipt=%v err=%v", replay.Code, receipt, err)
	}
	var count int
	if err := s.db.QueryRow(`select count(*) from runs where conversation_id='conversation'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("retry created another run: count=%d err=%v", count, err)
	}
	waitForConversationIdle(t, s, "conversation")
}

func TestGitHubCIPreviewExpiryAndScope(t *testing.T) {
	s := newTestServer(t)
	seedHandoffProject(t, s, "project")
	seedHandoffConversation(t, s, "conversation", "project", "idle", true)
	evidence := githubCIEvidence{ProjectID: "project", ConversationID: "conversation", WorkspaceID: "workspace", JobAttempt: 1}
	id := s.storeGitHubEvidence(evidence)
	for _, different := range []githubCIEvidence{
		{ProjectID: "project", ConversationID: "another", WorkspaceID: "workspace", JobAttempt: 1},
		{ProjectID: "project", ConversationID: "conversation", WorkspaceID: "another", JobAttempt: 1},
		{ProjectID: "project", ConversationID: "conversation", WorkspaceID: "workspace", JobAttempt: 2},
	} {
		if other := s.storeGitHubEvidence(different); other == id {
			t.Fatalf("different target or run attempt reused evidence: %+v", different)
		}
	}
	s.mu.Lock()
	expired := s.githubEvidence[id]
	expired.ExpiresAt = time.Now().Add(-time.Minute)
	s.githubEvidence[id] = expired
	s.mu.Unlock()
	response := httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/project/github/send", jsonBody(t, map[string]string{
		"evidenceId": id, "conversationId": "conversation",
	})))
	var failure map[string]string
	if err := json.NewDecoder(response.Body).Decode(&failure); response.Code != http.StatusConflict || err != nil || failure["code"] != "github_preview_expired" {
		t.Fatalf("expired evidence must offer re-preview: status=%d failure=%v err=%v", response.Code, failure, err)
	}
	if renewed := s.storeGitHubEvidence(evidence); renewed == id {
		t.Fatal("reopening an expired preview must issue new evidence")
	}
}

func TestGitHubCICapturesOnlyDeviceCodeFromLogin(t *testing.T) {
	s := &Server{}
	attempt := &githubLoginAttempt{state: githubLoginState{Status: "waiting"}}
	out := &githubLoginOutput{server: s, attempt: attempt}
	_, _ = out.Write([]byte("Unexpected error id: TEST-1234\n"))
	if attempt.state.Code != "" {
		t.Fatalf("treated an unrelated code as the device code: %q", attempt.state.Code)
	}
	_, _ = out.Write([]byte("First copy your one-time code: \x1b[1mXY12-"))
	_, _ = out.Write([]byte("345A\x1b[0m\nOpen this URL: https://unexpected.example/device"))
	if attempt.state.Code != "XY12-345A" || attempt.state.URL != githubDeviceURL {
		t.Fatalf("unexpected login state: %#v", attempt.state)
	}
}

func TestGitHubCILoginRetryIsLimitedToTransientFailures(t *testing.T) {
	for _, output := range []string{"net/http: TLS handshake timeout", "failed with HTTP 503", "read: connection reset by peer"} {
		if !githubLoginRetryable(output) {
			t.Errorf("should retry %q", output)
		}
	}
	for _, output := range []string{"access_denied", "the GH_TOKEN environment variable is being used for authentication", "HTTP 429"} {
		if githubLoginRetryable(output) {
			t.Errorf("should report %q without retrying", output)
		}
	}
}

func TestGitHubCICancellationIsScopedToLoginAttempt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Server{githubLogin: &githubLoginAttempt{
		state: githubLoginState{Status: "waiting", AttemptID: "new", Code: "CODE-1234"}, cancel: cancel,
	}}
	request := func(method, id string) githubLoginState {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/api/github/login?attemptId="+id, nil)
		s.routes().ServeHTTP(w, r)
		var response githubLoginState
		if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	if got := request(http.MethodDelete, "old"); got.Status != "idle" || ctx.Err() != nil {
		t.Fatalf("stale tab affected the current login: %+v, %v", got, ctx.Err())
	}
	if got := request(http.MethodGet, "old"); got.Code != "" || got.AttemptID != "" {
		t.Fatalf("stale tab received the current login: %+v", got)
	}
	if got := request(http.MethodDelete, "new"); got.Status != "cancelling" || got.Code != "" || ctx.Err() != context.Canceled {
		t.Fatalf("cancel did not enter the stopping state: %+v, %v", got, ctx.Err())
	}
	if got := request(http.MethodPost, ""); got.Status != "cancelling" || got.AttemptID != "new" {
		t.Fatalf("allowed a new login before the old command stopped: %+v", got)
	}
}
