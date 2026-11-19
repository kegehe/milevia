package app

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestStopCompletedRunRechecksAfterStreamingLockWait(t *testing.T) {
	for _, mode := range []struct {
		name       string
		force      bool
		runContext bool
	}{{"normal", false, true}, {"normal/fallback", false, false}, {"force", true, true}} {
		for _, nextRun := range []bool{false, true} {
			name := mode.name + map[bool]string{false: "/idle-session", true: "/next-run"}[nextRun]
			t.Run(name, func(t *testing.T) {
				server, _, conversationID := seedTaskConversation(t)
				seedConversationRuns(t, server, conversationID, []seededRun{{id: "previous-run", status: "running", at: time.Now().UTC()}})
				session := newQueuedAgentSession()
				server.mu.Lock()
				server.sessions[conversationID] = &activeAgentSession{agent: session, activeRunID: "previous-run"}
				if mode.runContext {
					server.runContexts["previous-run"] = conversationID
				}
				server.mu.Unlock()
				defer server.disarmStopDeadline("previous-run")
				defer server.disarmStopDeadline("next-run")
				server.streamMu.Lock()
				var once sync.Once
				unlock := func() { once.Do(server.streamMu.Unlock) }
				defer unlock()
				tx, err := server.db.BeginTx(context.Background(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				waits := server.db.Stats().WaitCount
				type result struct {
					status string
					code   int
					err    error
				}
				done := make(chan result, 1)
				go func() {
					var status string
					var code int
					var err error
					if mode.force {
						status, code, err = server.forceStopConversationRuns(context.Background(), "previous-run")
					} else {
						status, code, err = server.stopRunByID(context.Background(), "previous-run", false)
					}
					done <- result{status, code, err}
				}()
				waitForFinalizationDBWaiter(t, server, waits)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				// The only DB connection is handed to the waiting stop query first.
				// Acquiring it again ensures that query read the old running status.
				finishTx, err := server.db.BeginTx(context.Background(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer finishTx.Rollback()
				if _, err := finishTx.Exec(`update runs set status='completed' where id='previous-run'`); err != nil {
					t.Fatal(err)
				}
				if nextRun {
					if _, err := finishTx.Exec(`insert into runs (id,conversation_id,status,created_at) values ('next-run',?,'running',?)`, conversationID, time.Now().UTC()); err != nil {
						t.Fatal(err)
					}
				}
				if err := finishTx.Commit(); err != nil {
					t.Fatal(err)
				}
				cancelled := make(chan struct{}, 1)
				if nextRun {
					server.mu.Lock()
					server.sessions[conversationID].activeRunID = "next-run"
					server.cancels["next-run"] = func() {
						select {
						case cancelled <- struct{}{}:
						default:
						}
					}
					server.mu.Unlock()
				}
				unlock()
				select {
				case got := <-done:
					if got.err != nil || got.code != http.StatusOK || got.status != "completed" {
						t.Errorf("late stop: status=%s code=%d err=%v, want completed/200", got.status, got.code, got.err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("stop did not return after lock release")
				}
				select {
				case <-session.done:
					t.Error("late stop killed the reusable session")
				default:
				}
				select {
				case <-cancelled:
					t.Error("late stop cancelled the next run")
				default:
				}
				server.mu.Lock()
				stopping := server.sessions[conversationID].stopping
				deadlines := len(server.stopDeadlines)
				server.mu.Unlock()
				if stopping || deadlines != 0 {
					t.Errorf("late stop changed session state: stopping=%t deadlines=%d", stopping, deadlines)
				}
			})
		}
	}
}

func TestStopRunStatusReadFailureDoesNotStopSession(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "force"}[force], func(t *testing.T) {
			server, _, conversationID := seedTaskConversation(t)
			seedConversationRuns(t, server, conversationID, []seededRun{{id: "active-run", status: "running", at: time.Now().UTC()}})
			session := newQueuedAgentSession()
			server.mu.Lock()
			server.sessions[conversationID] = &activeAgentSession{agent: session, activeRunID: "active-run"}
			server.runContexts["active-run"] = conversationID
			server.mu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_, code, err := server.stopRunByID(ctx, "active-run", force)
			if err == nil || code != http.StatusInternalServerError {
				t.Fatalf("cancelled status query: code=%d err=%v", code, err)
			}
			select {
			case <-session.done:
				t.Fatal("failed status query stopped the session")
			default:
			}
			_, code, err = server.stopRunByID(context.Background(), "missing-run", force)
			if err == nil || code != http.StatusNotFound {
				t.Fatalf("missing run: code=%d err=%v", code, err)
			}
		})
	}
}

func TestStopDeadlineRechecksSessionOwnershipAfterCancellation(t *testing.T) {
	for _, nextRun := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "next-turn"}[nextRun], func(t *testing.T) {
			server, _, conversationID := seedTaskConversation(t)
			seedConversationRuns(t, server, conversationID, []seededRun{{id: "old-run", status: "running", at: time.Now().UTC()}})
			agent := newQueuedAgentSession()
			managed := &activeAgentSession{agent: agent, activeRunID: "old-run", runIDs: map[string]struct{}{"old-run": {}}}
			entered, release := make(chan struct{}), make(chan struct{})
			var enteredOnce, releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			server.mu.Lock()
			server.sessions[conversationID] = managed
			server.runContexts["old-run"] = conversationID
			server.cancels["old-run"] = func() {
				enteredOnce.Do(func() { close(entered) })
				<-release
			}
			server.mu.Unlock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.forceStopDeadline("old-run", conversationID, time.Second)
			}()
			defer func() {
				unblock()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("deadline did not return during cleanup")
				}
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("deadline did not reach cancellation")
			}
			// The old turn can finish while the deadline is between capturing
			// its owner and issuing Stop to the shared persistent session.
			server.finishStreamingRun("old-run", conversationID, nil)
			if nextRun {
				seedConversationRuns(t, server, conversationID, []seededRun{{id: "new-run", status: "running", at: time.Now().UTC()}})
				server.mu.Lock()
				managed.activeRunID = "new-run"
				managed.runIDs["new-run"] = struct{}{}
				server.runContexts["new-run"] = conversationID
				server.mu.Unlock()
			}
			unblock()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("deadline did not return")
			}
			server.mu.Lock()
			stopping := managed.stopping
			server.mu.Unlock()
			if stopping {
				t.Error("late deadline marked the reused session as stopping")
				// Stop runs asynchronously; wait for the observed erroneous mark
				// to finish its side effect before cleaning up the test server.
				select {
				case <-agent.done:
				case <-time.After(5 * time.Second):
					t.Error("marked session did not finish its async Stop")
				}
			}
			select {
			case <-agent.done:
				t.Error("late deadline stopped a session that no longer owns the old turn")
			default:
			}
		})
	}
}

func TestForceStopRemovesQueuedLaunchesBeforeCancellingActiveRun(t *testing.T) {
	server := newTestServer(t)
	root := seedFinalizingRun(t, server)
	seedConversationRuns(t, server, "checkpoint-conversation", []seededRun{{id: "waiting-run", status: "queued", at: time.Now().UTC()}})
	var cancelOnce sync.Once
	var statusDuringCancel string
	var cancelQueryErr error
	server.mu.Lock()
	server.nonStreamingLaunches["waiting-run"] = &nonStreamingRunLaunch{
		conversation: Conversation{ID: "checkpoint-conversation", ProjectID: "checkpoint-project", AgentID: "codex"},
		projectPath:  root,
		runnerID:     "local",
		runner: runnerFunc(func(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
			<-ctx.Done()
			return ctx.Err()
		}),
	}
	server.cancels["finalizing-run"] = func() {
		cancelOnce.Do(func() {
			// Model the active process returning immediately upon cancellation.
			// finishRun normally advances the non-streaming FIFO queue.
			server.finishRun("finalizing-run", "checkpoint-conversation", "stopped", context.Canceled)
			cancelQueryErr = server.db.QueryRow(`select status from runs where id='waiting-run'`).Scan(&statusDuringCancel)
		})
	}
	server.mu.Unlock()
	defer func() {
		server.mu.Lock()
		cancel := server.cancels["waiting-run"]
		server.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}()
	status, code, err := server.forceStopConversationRuns(context.Background(), "finalizing-run")
	if err != nil || code != http.StatusAccepted || status != "stopping" {
		t.Fatalf("force stop: status=%s code=%d err=%v", status, code, err)
	}
	if cancelQueryErr != nil {
		t.Fatal(cancelQueryErr)
	}
	if statusDuringCancel != "queued" {
		t.Errorf("force-stop cancellation started the waiting run: status=%s, want queued until stopped", statusDuringCancel)
	}
	var storedStatus string
	if err := server.db.QueryRow(`select status from runs where id='waiting-run'`).Scan(&storedStatus); err != nil || storedStatus != "stopped" {
		t.Fatalf("waiting run after force stop: status=%s err=%v", storedStatus, err)
	}
}

func TestForceStopBlocksLateQueuedLaunchRegistration(t *testing.T) {
	server := newTestServer(t)
	root := seedFinalizingRun(t, server)
	seedConversationRuns(t, server, "checkpoint-conversation", []seededRun{{id: "waiting-run", status: "queued", at: time.Now().UTC()}})
	var during string
	var queryErr error
	server.mu.Lock()
	server.cancels["finalizing-run"] = func() {
		// Simulate startMessage registering its launch after the force-stop
		// snapshot but before the queued run is finalized.
		server.mu.Lock()
		server.nonStreamingLaunches["waiting-run"] = &nonStreamingRunLaunch{
			conversation: Conversation{ID: "checkpoint-conversation", ProjectID: "checkpoint-project", AgentID: "codex"},
			projectPath:  root, runnerID: "local",
			runner: runnerFunc(func(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
				<-ctx.Done()
				return ctx.Err()
			}),
		}
		server.mu.Unlock()
		server.finishRun("finalizing-run", "checkpoint-conversation", "stopped", context.Canceled)
		queryErr = server.db.QueryRow(`select status from runs where id='waiting-run'`).Scan(&during)
	}
	server.mu.Unlock()
	defer func() {
		server.mu.Lock()
		cancel := server.cancels["waiting-run"]
		server.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}()
	_, code, err := server.forceStopConversationRuns(context.Background(), "finalizing-run")
	if err != nil || code != http.StatusAccepted || queryErr != nil || during != "queued" {
		t.Fatalf("force stop: code=%d err=%v queued status during cancel=%q queryErr=%v", code, err, during, queryErr)
	}
	var status string
	if err := server.db.QueryRow(`select status from runs where id='waiting-run'`).Scan(&status); err != nil || status != "stopped" {
		t.Fatalf("queued run: status=%s err=%v", status, err)
	}
	server.mu.Lock()
	_, marked := server.stoppingQueuedRuns["waiting-run"]
	_, launched := server.nonStreamingLaunches["waiting-run"]
	server.mu.Unlock()
	if marked || launched {
		t.Fatalf("terminal run retained temporary queue state: marked=%t launch=%t", marked, launched)
	}
}
