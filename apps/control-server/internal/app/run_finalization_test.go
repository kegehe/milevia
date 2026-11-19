package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

func seedFinalizingRun(t *testing.T, server *Server) string {
	t.Helper()
	root := seedCheckpointConversation(t, server)
	server.config.DataDir = t.TempDir()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,agent_id,status,created_at) values ('finalizing-run','checkpoint-conversation','codex','running',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into messages (id,conversation_id,run_id,role,content,created_at) values ('finalizing-message','checkpoint-conversation','finalizing-run','user','diagnostic',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`update conversations set status='running',agent_id='codex' where id='checkpoint-conversation'`); err != nil {
		t.Fatal(err)
	}
	return root
}

func readFinalizationDetail(t *testing.T, server *Server, query string) (string, []Event) {
	t.Helper()
	r := httptest.NewRecorder()
	server.routes().ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/api/conversations/checkpoint-conversation"+query, nil))
	if r.Code != http.StatusOK {
		t.Fatalf("detail: status=%d body=%s", r.Code, r.Body.String())
	}
	var body struct {
		ActiveRunID string  `json:"activeRunId"`
		Events      []Event `json:"events"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.ActiveRunID, body.Events
}

func TestRunFinalizationReportsCheckpointWaitAndKeepsWorkspaceLease(t *testing.T) {
	server := newTestServer(t)
	root := seedFinalizingRun(t, server)
	writeCheckpointFile(t, filepath.Join(root, "sample.txt"), "snapshot contents\n")
	release, acquired := server.acquireWorkspaceMode("checkpoint-project", "finalizing-run", false)
	if !acquired {
		t.Fatal("acquire run workspace")
	}
	server.mu.Lock()
	server.runWorkspaceReleases["finalizing-run"] = release
	server.mu.Unlock()

	// Hold the existing checkpoint mutex to deterministically reproduce a slow
	// snapshot. The finalizer must publish its phase before waiting on it.
	unlock := server.checkpointLocks.lock("checkpoint-conversation")
	var once sync.Once
	unblock := func() { once.Do(unlock) }
	defer unblock()
	done := make(chan struct{})
	server.runWG.Add(1)
	go func() {
		defer server.runWG.Done()
		defer close(done)
		server.finishRun("finalizing-run", "checkpoint-conversation", "completed", nil)
	}()
	deadline := time.After(10 * time.Second)
	for {
		var count int
		if err := server.db.QueryRow(`select count(*) from events where run_id='finalizing-run' and type='run.finalizing'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("checkpoint wait was not published")
		case <-time.After(10 * time.Millisecond):
		}
	}
	var status string
	if err := server.db.QueryRow(`select status from runs where id='finalizing-run'`).Scan(&status); err != nil || status != "completed" {
		t.Fatalf("execution should be finished: status=%q error=%v", status, err)
	}
	for _, query := range []string{"", "?messagesOnly=true", "?limit=1"} {
		active, replay := readFinalizationDetail(t, server, query)
		if active != "finalizing-run" {
			t.Fatalf("%s lost the finalizing workspace owner: %q", query, active)
		}
		if query != "?messagesOnly=true" {
			found := false
			for _, event := range replay {
				found = found || event.Type == "run.finalizing"
			}
			if !found {
				t.Fatalf("%s omitted the finalizing phase from history replay", query)
			}
		}
	}
	_, events := readFinalizationDetail(t, server, "")
	for _, e := range events {
		if e.Type == "run.completed" {
			t.Fatal("terminal event arrived before checkpoint was ready")
		}
	}
	if unexpectedRelease, ok := server.acquireProjectWorkspace("checkpoint-project", "next-turn"); ok {
		unexpectedRelease()
		t.Fatal("snapshot wait released the workspace too early")
	}
	// Stop may have been clicked just before the finalizing event reached the
	// client. Execution completion must not cancel checkpoint work.
	cancelled := false
	server.mu.Lock()
	server.cancels["finalizing-run"] = func() { cancelled = true }
	server.mu.Unlock()
	for _, force := range []bool{false, true} {
		status, code, err := server.stopRunByID(context.Background(), "finalizing-run", force)
		if err != nil || status != "completed" || code != http.StatusOK || cancelled {
			t.Fatalf("late stop affected checkpoint: status=%s code=%d err=%v cancelled=%t", status, code, err, cancelled)
		}
	}
	unblock()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("finalization did not finish")
	}
	active, events := readFinalizationDetail(t, server, "")
	if active != "" || server.finalizingRunIDForConversation("checkpoint-conversation") != "" {
		t.Fatal("finalization remained active after completion")
	}
	if len(events) < 2 || events[len(events)-1].Type != "run.completed" {
		t.Fatalf("missing terminal event after checkpoint: %#v", events)
	}
	var checkpoints int
	if err := server.db.QueryRow(`select count(*) from conversation_checkpoints where run_id='finalizing-run'`).Scan(&checkpoints); err != nil || checkpoints != 1 {
		t.Fatalf("checkpoint count=%d error=%v", checkpoints, err)
	}
	if nextRelease, ok := server.acquireProjectWorkspace("checkpoint-project", "next-turn"); !ok {
		t.Fatal("workspace was not released after completion")
	} else {
		nextRelease()
	}
	server.finishRun("finalizing-run", "checkpoint-conversation", "completed", nil)
	var finalizations int
	if err := server.db.QueryRow(`select count(*) from events where run_id='finalizing-run' and type='run.finalizing'`).Scan(&finalizations); err != nil || finalizations != 1 {
		t.Fatalf("duplicate finalization: count=%d error=%v", finalizations, err)
	}
}

func TestRunFinalizationBlocksQueueLaunchAfterExecutionCommit(t *testing.T) {
	server := newTestServer(t)
	seedFinalizingRun(t, server)
	if _, err := server.db.Exec(`update runs set status='completed' where id='finalizing-run'`); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,agent_id,status,created_at) values ('queued-after-snapshot','checkpoint-conversation','codex','queued',?)`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	finish := server.beginRunFinalization("finalizing-run", "checkpoint-conversation")
	defer finish()
	server.mu.Lock()
	server.nonStreamingLaunches["queued-after-snapshot"] = &nonStreamingRunLaunch{
		runner: runnerFunc(func(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
			<-ctx.Done()
			return ctx.Err()
		}),
		conversation: Conversation{ID: "checkpoint-conversation", ProjectID: "checkpoint-project", AgentID: "codex"},
	}
	server.mu.Unlock()
	server.startNextNonStreamingRun("checkpoint-conversation")
	var status string
	if err := server.db.QueryRow(`select status from runs where id='queued-after-snapshot'`).Scan(&status); err != nil || status != "queued" {
		t.Fatalf("queue launched during checkpoint: status=%s err=%v", status, err)
	}
	finish()
	server.startNextNonStreamingRun("checkpoint-conversation")
	if err := server.db.QueryRow(`select status from runs where id='queued-after-snapshot'`).Scan(&status); err != nil || status != "running" {
		t.Fatalf("queue did not resume after checkpoint: status=%s err=%v", status, err)
	}
}

func TestRunFinalizationTransactionFailureClearsBusyOwner(t *testing.T) {
	server := newTestServer(t)
	seedFinalizingRun(t, server)
	if _, err := server.db.Exec(`create trigger reject_finish before update of status on conversations begin select raise(abort,'test finalization rollback'); end`); err != nil {
		t.Fatal(err)
	}
	server.finishRun("finalizing-run", "checkpoint-conversation", "completed", nil)
	server.clearFinishRetry("finalizing-run")
	if active := server.finalizingRunIDForConversation("checkpoint-conversation"); active != "" {
		t.Fatalf("rolled back finalization retained busy owner: %s", active)
	}
	var status string
	if err := server.db.QueryRow(`select status from runs where id='finalizing-run'`).Scan(&status); err != nil || status != "running" {
		t.Fatalf("finalization transaction was not rolled back: status=%s err=%v", status, err)
	}
}

func TestRunFinalizationStaysBusyUntilTerminalPublication(t *testing.T) {
	server := newTestServer(t)
	seedFinalizingRun(t, server)
	finish := server.beginRunFinalization("finalizing-run", "checkpoint-conversation")
	defer finish()
	if _, err := server.db.Exec(`update runs set status='completed' where id='finalizing-run'`); err != nil {
		t.Fatal(err)
	}
	server.finalizeRunCheckpoint("finalizing-run", "checkpoint-conversation", "diagnostic")
	// Snapshot creation has returned, but the terminal event may still be
	// waiting for its payload query or SQLite. HTTP must continue reporting busy.
	active, events := readFinalizationDetail(t, server, "")
	if active != "finalizing-run" {
		t.Fatal("checkpoint return exposed idle before terminal publication")
	}
	for _, event := range events {
		if event.Type == "run.completed" {
			t.Fatal("test unexpectedly published terminal event")
		}
	}
	server.appendEvent("finalizing-run", "checkpoint-conversation", "run.completed", mustJSON(map[string]string{"status": "completed"}))
	finish()
	if active, _ = readFinalizationDetail(t, server, ""); active != "" {
		t.Fatal("terminal publication retained busy owner")
	}
}

func TestRunFinalizationSnapshotFailureStillCompletes(t *testing.T) {
	server := newTestServer(t)
	seedFinalizingRun(t, server)
	// A regular file cannot be used as the snapshot storage directory.
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	server.config.DataDir = blocked
	server.finishRun("finalizing-run", "checkpoint-conversation", "completed", nil)
	active, events := readFinalizationDetail(t, server, "")
	if active != "" || server.finalizingRunIDForConversation("checkpoint-conversation") != "" {
		t.Fatal("failed snapshot left finalization stuck")
	}
	if len(events) < 2 || events[len(events)-1].Type != "run.completed" {
		t.Fatalf("snapshot failure hid successful execution: %#v", events)
	}
	var metadata string
	if err := server.db.QueryRow(`select metadata from conversation_checkpoints where run_id='finalizing-run'`).Scan(&metadata); err != nil {
		t.Fatal(err)
	}
	var details map[string]any
	if err := json.Unmarshal([]byte(metadata), &details); err != nil || details["snapshotUnavailable"] != true {
		t.Fatalf("snapshot failure was not recorded: %s error=%v", metadata, err)
	}
}

func waitForFinalizationDBWaiter(t *testing.T, server *Server, previous int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for server.db.Stats().WaitCount <= previous {
		if time.Now().After(deadline) {
			t.Fatal("admission did not wait for the held database connection")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRepeatedRunFinalizationDoesNotDeadlockQueueAdmission(t *testing.T) {
	server := newTestServer(t)
	seedFinalizingRun(t, server)
	if _, err := server.db.Exec(`update runs set status='completed' where id='finalizing-run'`); err != nil {
		t.Fatal(err)
	}
	conn, err := server.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	// Pause statement preparation while finishRun owns the DB connection,
	// before it learns that the run has already reached its terminal status.
	err = conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, table, column, database string) int {
			if op == sqlite3.SQLITE_UPDATE && table == "runs" {
				select {
				case <-entered:
				default:
					close(entered)
					<-release
				}
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	})
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		server.finishRun("finalizing-run", "checkpoint-conversation", "completed", nil)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("finalizer did not reach its update")
	}
	// Queue admission now owns s.mu while waiting for the finalizer's DB.
	waits := server.db.Stats().WaitCount
	admitted := make(chan struct{})
	go func() {
		defer close(admitted)
		server.startNextNonStreamingRun("checkpoint-conversation")
	}()
	waitForFinalizationDBWaiter(t, server, waits)
	unblock()
	// Cancellation also breaks the old implementation's lock inversion, so
	// a regression fails cleanly rather than leaking a blocked test goroutine.
	defer func() {
		server.runtimeStop()
		for _, done := range []chan struct{}{finished, admitted} {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("finalization/admission did not exit during cleanup")
			}
		}
	}()
	for _, done := range []chan struct{}{finished, admitted} {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("repeated finalization held the DB connection while waiting for queue admission's mutex")
		}
	}
}

func TestRunFinalizationQueueAdmissionRechecksAfterDatabaseWait(t *testing.T) {
	server := newTestServer(t)
	seedFinalizingRun(t, server)
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,agent_id,status,created_at) values ('waiting-run','checkpoint-conversation','codex','queued',?)`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	server.nonStreamingLaunches["waiting-run"] = &nonStreamingRunLaunch{
		runner: runnerFunc(func(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
			<-ctx.Done()
			return ctx.Err()
		}),
		conversation: Conversation{ID: "checkpoint-conversation", ProjectID: "checkpoint-project", AgentID: "codex"},
	}
	// The queue checks its in-memory guard before waiting for finishRun's DB
	// transaction. That transaction publishes the finalizing owner before commit.
	tx, err := server.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	waits := server.db.Stats().WaitCount
	done := make(chan struct{})
	go func() { defer close(done); server.startNextNonStreamingRun("checkpoint-conversation") }()
	waitForFinalizationDBWaiter(t, server, waits)
	finish := server.beginRunFinalization("finalizing-run", "checkpoint-conversation")
	defer finish()
	if _, err := tx.Exec(`update runs set status='completed' where id='finalizing-run'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("queue admission did not return")
	}
	var status string
	if err := server.db.QueryRow(`select status from runs where id='waiting-run'`).Scan(&status); err != nil || status != "queued" {
		t.Fatalf("queue bypassed checkpoint after DB wait: status=%s err=%v", status, err)
	}
}

func TestRunFinalizationMessageAdmissionRechecksAfterReadiness(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	runner := &admissionBlockingRunner{readyStarted: make(chan struct{}), releaseReady: make(chan struct{})}
	server.runner = runner
	var releaseOnce sync.Once
	releaseReady := func() { releaseOnce.Do(func() { close(runner.releaseReady) }) }
	defer releaseReady()
	type result struct {
		runID string
		code  int
		err   error
	}
	done := make(chan result, 1)
	go func() {
		_, id, _, code, err := server.startMessage(context.Background(), "checkpoint-conversation", "next turn", "", nil)
		done <- result{id, code, err}
	}()
	select {
	case <-runner.readyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("message did not reach readiness probe")
	}
	// Another turn can execute while this sender is doing readiness checks.
	// Hold its finishing transaction until the sender reaches durable admission.
	tx, err := server.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`insert into runs (id,conversation_id,agent_id,status,created_at) values ('other-turn','checkpoint-conversation','claude-code','completed',?)`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	waits := server.db.Stats().WaitCount
	releaseReady()
	waitForFinalizationDBWaiter(t, server, waits)
	finish := server.beginRunFinalization("other-turn", "checkpoint-conversation")
	defer finish()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var sent result
	select {
	case sent = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("message admission did not return")
	}
	if sent.err != nil || sent.code != http.StatusAccepted {
		t.Fatalf("message admission: code=%d err=%v", sent.code, sent.err)
	}
	var status string
	if err := server.db.QueryRow(`select status from runs where id=?`, sent.runID).Scan(&status); err != nil || status != "queued" {
		t.Fatalf("message bypassed checkpoint after readiness: status=%s err=%v", status, err)
	}
	finish()
	server.startNextNonStreamingRun("checkpoint-conversation")
	if err := server.db.QueryRow(`select status from runs where id=?`, sent.runID).Scan(&status); err != nil || status != "running" {
		t.Fatalf("message did not resume after checkpoint: status=%s err=%v", status, err)
	}
}
