package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentMessageAdmissionsDoNotInvertLifecycleAndMaintenanceLocks(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	runner := &admissionBlockingRunner{readyStarted: make(chan struct{}), releaseReady: make(chan struct{})}
	server.runner = runner
	var once sync.Once
	release := func() { once.Do(func() { close(runner.releaseReady) }) }
	defer release()
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 2)
	send := func(content string) {
		_, _, _, code, err := server.startMessage(context.Background(), "checkpoint-conversation", content, "", nil)
		done <- result{code, err}
	}
	go send("first")
	select {
	case <-runner.readyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first sender did not reach readiness")
	}
	go send("second")
	// Give the second sender a chance to enter admission before the first
	// finishes its readiness check and reacquires the lifecycle lock.
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		if !server.projectLifecycleMu.TryLock() {
			break
		}
		server.projectLifecycleMu.Unlock()
		time.Sleep(time.Millisecond)
	}
	release()
	for range 2 {
		select {
		case got := <-done:
			if got.err != nil || got.code != http.StatusAccepted {
				t.Fatalf("message admission: code=%d err=%v", got.code, got.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent admission deadlocked between readiness and durable admission")
		}
	}
}

type orderedAdmissionRunner struct {
	runnerFunc
	readyStarted chan struct{}
	releaseFirst chan struct{}
	probes       atomic.Int32
}

func (r *orderedAdmissionRunner) Ready(ctx context.Context) bool {
	if r.probes.Add(1) != 1 {
		return true
	}
	close(r.readyStarted)
	select {
	case <-r.releaseFirst:
		return true
	case <-ctx.Done():
		return false
	}
}

func TestMessageAdmissionPreservesOrderWithinConversation(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	started := make(chan string, 2)
	runner := &orderedAdmissionRunner{
		runnerFunc: func(ctx context.Context, request AgentRunRequest, _ AgentRunSink) error {
			started <- request.Prompt
			<-ctx.Done()
			return ctx.Err()
		},
		readyStarted: make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	server.runner = runner
	var once sync.Once
	release := func() { once.Do(func() { close(runner.releaseFirst) }) }
	defer release()

	type result struct {
		status int
		err    error
	}
	send := func(ctx context.Context, prompt string) <-chan result {
		done := make(chan result, 1)
		go func() {
			_, _, _, status, err := server.startMessage(ctx, "checkpoint-conversation", prompt, "", nil)
			done <- result{status, err}
		}()
		return done
	}

	first := send(t.Context(), "first")
	select {
	case <-runner.readyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first message did not reach readiness")
	}
	abandonedCtx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	abandoned := send(abandonedCtx, "abandoned")
	select {
	case got := <-abandoned:
		if got.status != http.StatusRequestTimeout || !errors.Is(got.err, context.DeadlineExceeded) {
			t.Fatalf("second message overtook first while readiness was blocked: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled message kept waiting for admission")
	}
	second := send(t.Context(), "second")
	release()
	for _, done := range []<-chan result{first, second} {
		select {
		case got := <-done:
			if got.status != http.StatusAccepted || got.err != nil {
				t.Fatalf("message admission: %+v", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("message admission did not finish")
		}
	}
	select {
	case prompt := <-started:
		if prompt != "first" {
			t.Fatalf("first prompt to reach runner: %q", prompt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not start")
	}
}

func TestMessageAdmissionReleasesWorkspaceWhenCancelledBeforeCommit(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	runner := &admissionBlockingRunner{readyStarted: make(chan struct{}), releaseReady: make(chan struct{})}
	server.runner = runner
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var once sync.Once
	releaseReady := func() { once.Do(func() { close(runner.releaseReady) }) }
	defer releaseReady()
	done := make(chan error, 1)
	go func() {
		_, _, _, _, err := server.startMessage(ctx, "checkpoint-conversation", "cancelled", "", nil)
		done <- err
	}()
	select {
	case <-runner.readyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("message did not reach readiness")
	}
	cancel()
	releaseReady()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled admission returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled message did not release its admission")
	}
	server.mu.Lock()
	workspaceLeases := len(server.projectWorkspaceLeases)
	server.mu.Unlock()
	server.runnerMaintenanceMu.Lock()
	pendingAdmissions := len(server.runnerMessageAdmissions) + len(server.conversationMessageAdmissions)
	server.runnerMaintenanceMu.Unlock()
	if workspaceLeases != 0 || pendingAdmissions != 0 {
		t.Fatalf("cancelled admission leaked workspace leases (%d) or reservations (%d)", workspaceLeases, pendingAdmissions)
	}
}

func seedIndependentCodexConversation(t *testing.T, server *Server) {
	t.Helper()
	server.codexRunner = runnerFunc(func(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
		<-ctx.Done()
		return ctx.Err()
	})
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('other-project','other-project',?,?,'main',1,?)`,
		t.TempDir(), server.localRunnerID(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,status,is_current,created_at)
		values ('other-conversation','other-project','other-session','codex','other-session','idle',1,?)`, now); err != nil {
		t.Fatal(err)
	}
}

func sendAdmissionMessage(t *testing.T, server *Server, conversationID string) <-chan *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	request := httptest.NewRequest(http.MethodPost, "/api/conversations/"+conversationID+"/messages",
		jsonBody(t, map[string]string{"content": "hello"}))
	go func() {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, request)
		done <- response
	}()
	return done
}

func requireAdmissionStatus(t *testing.T, done <-chan *httptest.ResponseRecorder, status int) {
	t.Helper()
	select {
	case response := <-done:
		if response.Code != status {
			t.Fatalf("request status=%d want=%d body=%s", response.Code, status, response.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not complete")
	}
}

func TestSlowMessageAdmissionDoesNotBlockAnotherProject(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	seedIndependentCodexConversation(t, server)
	runner := &admissionBlockingRunner{readyStarted: make(chan struct{}), releaseReady: make(chan struct{})}
	server.runner = runner
	var once sync.Once
	release := func() { once.Do(func() { close(runner.releaseReady) }) }
	defer release()
	first := sendAdmissionMessage(t, server, "checkpoint-conversation")
	select {
	case <-runner.readyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("Claude did not enter readiness")
	}
	runnerID := server.localRunnerID()
	for _, agentID := range []string{"claude-code", runtimeAgentID} {
		response := httptest.NewRecorder()
		finish, ok := server.beginAgentMaintenance(response, httptest.NewRequest(http.MethodPost, "/", nil), runnerID, agentID, agentID)
		if ok {
			finish()
			t.Fatalf("maintenance for %s overlapped readiness", agentID)
		}
		if response.Code != http.StatusConflict {
			t.Fatalf("maintenance for %s status=%d body=%s", agentID, response.Code, response.Body.String())
		}
	}
	requireAdmissionStatus(t, sendAdmissionMessage(t, server, "other-conversation"), http.StatusAccepted)
	release()
	requireAdmissionStatus(t, first, http.StatusAccepted)
}

func TestStreamingSetupDoesNotBlockIndependentOneShotAdmission(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	seedIndependentCodexConversation(t, server)
	runner := &setupBlockingStreamingRunner{started: make(chan struct{})}
	server.runner = runner
	first := sendAdmissionMessage(t, server, "checkpoint-conversation")
	select {
	case <-runner.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first message did not reach streaming setup")
	}
	var runID string
	if err := server.db.QueryRow(`select id from runs where conversation_id='checkpoint-conversation'`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	cancelSetup := server.cancels[runID]
	server.mu.Unlock()
	if cancelSetup == nil {
		t.Fatal("streaming setup was not registered for cancellation")
	}
	defer cancelSetup()

	requireAdmissionStatus(t, sendAdmissionMessage(t, server, "other-conversation"), http.StatusAccepted)
	clear := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/checkpoint-conversation/clear", nil))
		clear <- response
	}()
	requireAdmissionStatus(t, clear, http.StatusConflict)
	cancelSetup()
	requireAdmissionStatus(t, first, http.StatusAccepted)
}

func TestMessageAdmissionRechecksConversationAfterReadiness(t *testing.T) {
	for _, mutation := range []struct {
		path string
		body string
	}{
		{path: "clear"},
		{path: "model", body: `{"model":"opus"}`},
		{path: "permission-mode", body: `{"permissionMode":"full_control"}`},
	} {
		t.Run(mutation.path, func(t *testing.T) {
			server := newTestServer(t)
			seedCheckpointConversation(t, server)
			runner := &admissionBlockingRunner{readyStarted: make(chan struct{}), releaseReady: make(chan struct{})}
			server.runner = runner
			var once sync.Once
			release := func() { once.Do(func() { close(runner.releaseReady) }) }
			defer release()
			first := sendAdmissionMessage(t, server, "checkpoint-conversation")
			select {
			case <-runner.readyStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("message did not reach readiness")
			}
			changed := httptest.NewRecorder()
			server.routes().ServeHTTP(changed, httptest.NewRequest(http.MethodPost,
				"/api/conversations/checkpoint-conversation/"+mutation.path, strings.NewReader(mutation.body)))
			if changed.Code != http.StatusOK && changed.Code != http.StatusCreated {
				t.Fatalf("mutation status=%d body=%s", changed.Code, changed.Body.String())
			}
			release()
			requireAdmissionStatus(t, first, http.StatusConflict)
			var runs int
			if err := server.db.QueryRow(`select count(*) from runs where conversation_id='checkpoint-conversation'`).Scan(&runs); err != nil || runs != 0 {
				t.Fatalf("stale admission left %d runs: %v", runs, err)
			}
		})
	}
}

type readinessBlockedStreamingRunner struct {
	blockingStreamingRunner
	readyStarted chan struct{}
	releaseReady chan struct{}
}

func (r *readinessBlockedStreamingRunner) Ready(ctx context.Context) bool {
	close(r.readyStarted)
	select {
	case <-r.releaseReady:
		return true
	case <-ctx.Done():
		return false
	}
}

func TestStreamingAdmissionDoesNotTakeStreamLockBeforeLifecycle(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	runner := &readinessBlockedStreamingRunner{
		blockingStreamingRunner: blockingStreamingRunner{session: newQueuedAgentSession()},
		readyStarted:            make(chan struct{}),
		releaseReady:            make(chan struct{}),
	}
	server.runner = runner
	var once sync.Once
	releaseReady := func() { once.Do(func() { close(runner.releaseReady) }) }
	defer releaseReady()
	sent := sendAdmissionMessage(t, server, "checkpoint-conversation")
	select {
	case <-runner.readyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("message did not enter readiness")
	}

	// Clear and model changes use lifecycle -> stream. After the probe
	// returns, a waiting sender must not grab stream and invert that order.
	func() {
		server.projectLifecycleMu.Lock()
		defer server.projectLifecycleMu.Unlock()
		releaseReady()
		deadline := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(deadline) {
			if !server.streamMu.TryLock() {
				t.Error("admission held streamMu while waiting for projectLifecycleMu")
				break
			}
			server.streamMu.Unlock()
			time.Sleep(time.Millisecond)
		}
	}()
	requireAdmissionStatus(t, sent, http.StatusAccepted)
}
