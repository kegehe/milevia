package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

// requirePOSIXShell 跳过依赖 POSIX shell 脚本夹具的用例。Windows 无法直接执行
// shebang 脚本（无 .exe/.cmd），这类夹具在 Linux CI 上跑，Windows 主机明确跳过。
func requirePOSIXShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the test fixture uses a POSIX shell")
	}
}

func longRunningProjectCommandForTest(prefix string) string {
	command := "sleep 3600"
	if runtime.GOOS == "windows" {
		command = "ping 127.0.0.1 -t >NUL"
	}
	if prefix == "" {
		return command
	}
	return prefix + " && " + command
}

// jsonBody marshals v into a JSON body. Test helpers used to build request bodies
// by string concatenation, which breaks on Windows where paths contain backslashes
// ("C:\Users\..." yields invalid JSON escapes such as \U). Marshalling keeps the
// body valid on every platform.
func jsonBody(t *testing.T, v any) *bytes.Reader {
	t.Helper()
	encoded, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal JSON body: %v", err)
	}
	return bytes.NewReader(encoded)
}

type runnerFunc func(context.Context, AgentRunRequest, AgentRunSink) error

func (fn runnerFunc) Run(ctx context.Context, request AgentRunRequest, sink AgentRunSink) error {
	return fn(ctx, request, sink)
}

func (runnerFunc) Ready(context.Context) bool                        { return true }
func (runnerFunc) Version(context.Context) string                    { return "2.1.216" }
func (runnerFunc) CheckUpdate(context.Context) (bool, string, error) { return false, "", nil }
func (runnerFunc) Update(context.Context) (string, string, error)    { return "2.1.216", "2.1.217", nil }

type unavailableRunner struct{}

func (unavailableRunner) Ready(context.Context) bool                               { return false }
func (unavailableRunner) Run(context.Context, AgentRunRequest, AgentRunSink) error { return nil }
func (unavailableRunner) Version(context.Context) string                           { return "" }
func (unavailableRunner) CheckUpdate(context.Context) (bool, string, error)        { return false, "", nil }
func (unavailableRunner) Update(context.Context) (string, string, error)           { return "", "", nil }

type countingReadyRunner struct {
	ready bool
	calls int
}

func (runner *countingReadyRunner) Ready(context.Context) bool {
	runner.calls++
	return runner.ready
}
func (*countingReadyRunner) Run(context.Context, AgentRunRequest, AgentRunSink) error { return nil }
func (*countingReadyRunner) Version(context.Context) string                           { return "test" }
func (*countingReadyRunner) CheckUpdate(context.Context) (bool, string, error)        { return false, "", nil }
func (*countingReadyRunner) Update(context.Context) (string, string, error)           { return "", "", nil }

type updateTestRunner struct {
	checkAvailable bool
	latestVersion  string
	checkErr       error
	updateErr      error
	updateCalls    int
}

type blockingUpdateRunner struct {
	updateTestRunner
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

type requestContextUpdateRunner struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

type admissionBlockingRunner struct {
	readyStarted chan struct{}
	releaseReady chan struct{}
	once         sync.Once
}

func (runner *admissionBlockingRunner) Ready(context.Context) bool {
	runner.once.Do(func() { close(runner.readyStarted) })
	<-runner.releaseReady
	return true
}
func (runner *admissionBlockingRunner) Run(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
	<-ctx.Done()
	return ctx.Err()
}
func (*admissionBlockingRunner) Version(context.Context) string { return "2.1.216" }
func (*admissionBlockingRunner) CheckUpdate(context.Context) (bool, string, error) {
	return false, "", nil
}
func (*admissionBlockingRunner) Update(context.Context) (string, string, error) {
	return "2.1.216", "2.1.217", nil
}

func (runner *blockingUpdateRunner) Update(context.Context) (string, string, error) {
	runner.once.Do(func() { close(runner.started) })
	<-runner.release
	runner.updateCalls++
	return "2.1.216", "2.1.217", nil
}

func (*requestContextUpdateRunner) Ready(context.Context) bool { return true }
func (*requestContextUpdateRunner) Run(context.Context, AgentRunRequest, AgentRunSink) error {
	return nil
}
func (*requestContextUpdateRunner) Version(context.Context) string { return "0.145.0" }
func (*requestContextUpdateRunner) CheckUpdate(context.Context) (bool, string, error) {
	return false, "", nil
}
func (runner *requestContextUpdateRunner) Update(ctx context.Context) (string, string, error) {
	runner.once.Do(func() { close(runner.started) })
	select {
	case <-ctx.Done():
		return "0.145.0", "", ctx.Err()
	case <-runner.release:
		return "0.145.0", "0.146.0", nil
	}
}

func (*updateTestRunner) Ready(context.Context) bool                               { return true }
func (*updateTestRunner) Run(context.Context, AgentRunRequest, AgentRunSink) error { return nil }
func (*updateTestRunner) Version(context.Context) string                           { return "2.1.216" }
func (runner *updateTestRunner) CheckUpdate(context.Context) (bool, string, error) {
	return runner.checkAvailable, runner.latestVersion, runner.checkErr
}
func (runner *updateTestRunner) Update(context.Context) (string, string, error) {
	runner.updateCalls++
	if runner.updateErr != nil {
		return "2.1.216", "", runner.updateErr
	}
	return "2.1.216", "2.1.217", nil
}

type idleAgentSession struct {
	done chan error
	once sync.Once
}

type queuedStreamingRunner struct{ session *queuedAgentSession }

func (runner queuedStreamingRunner) Ready(context.Context) bool     { return true }
func (runner queuedStreamingRunner) Version(context.Context) string { return "2.1.216" }
func (runner queuedStreamingRunner) CheckUpdate(context.Context) (bool, string, error) {
	return false, "", nil
}
func (runner queuedStreamingRunner) Update(context.Context) (string, string, error) {
	return "2.1.216", "2.1.217", nil
}
func (runner queuedStreamingRunner) Run(context.Context, AgentRunRequest, AgentRunSink) error {
	return errors.New("one-shot run is not expected")
}
func (runner queuedStreamingRunner) StartSession(context.Context, AgentSessionRequest) (AgentSession, error) {
	return runner.session, nil
}

type queuedAgentTurn struct {
	request AgentRunRequest
	sink    AgentRunSink
}

type queuedAgentSession struct {
	done  chan error
	mu    sync.Mutex
	once  sync.Once
	turns []queuedAgentTurn
}

type blockingStopAgentSession struct {
	*queuedAgentSession
	stopEntered chan struct{}
	releaseStop chan struct{}
	stopOnce    sync.Once
}

type delayedDoneAgentSession struct {
	*queuedAgentSession
	stopped chan struct{}
	release chan struct{}
	once    sync.Once
}

func newDelayedDoneAgentSession() *delayedDoneAgentSession {
	return &delayedDoneAgentSession{
		queuedAgentSession: newQueuedAgentSession(),
		stopped:            make(chan struct{}),
		release:            make(chan struct{}),
	}
}

func (session *delayedDoneAgentSession) Stop() {
	session.once.Do(func() {
		close(session.stopped)
		go func() {
			<-session.release
			close(session.done)
		}()
	})
}

func newBlockingStopAgentSession() *blockingStopAgentSession {
	return &blockingStopAgentSession{
		queuedAgentSession: newQueuedAgentSession(),
		stopEntered:        make(chan struct{}),
		releaseStop:        make(chan struct{}),
	}
}

func (session *blockingStopAgentSession) Stop() {
	session.stopOnce.Do(func() {
		close(session.stopEntered)
		<-session.releaseStop
		close(session.done)
	})
}

type blockingStreamingRunner struct{ session AgentSession }

func (runner blockingStreamingRunner) Ready(context.Context) bool     { return true }
func (runner blockingStreamingRunner) Version(context.Context) string { return "2.1.216" }
func (runner blockingStreamingRunner) CheckUpdate(context.Context) (bool, string, error) {
	return false, "", nil
}
func (runner blockingStreamingRunner) Update(context.Context) (string, string, error) {
	return "2.1.216", "2.1.217", nil
}
func (runner blockingStreamingRunner) Run(context.Context, AgentRunRequest, AgentRunSink) error {
	return errors.New("one-shot run is not expected")
}
func (runner blockingStreamingRunner) StartSession(context.Context, AgentSessionRequest) (AgentSession, error) {
	return runner.session, nil
}

type setupBlockingStreamingRunner struct {
	started chan struct{}
	once    sync.Once
}

func (*setupBlockingStreamingRunner) Ready(context.Context) bool     { return true }
func (*setupBlockingStreamingRunner) Version(context.Context) string { return "2.1.216" }
func (*setupBlockingStreamingRunner) CheckUpdate(context.Context) (bool, string, error) {
	return false, "", nil
}
func (*setupBlockingStreamingRunner) Update(context.Context) (string, string, error) {
	return "2.1.216", "2.1.217", nil
}
func (*setupBlockingStreamingRunner) Run(context.Context, AgentRunRequest, AgentRunSink) error {
	return errors.New("one-shot run is not expected")
}
func (runner *setupBlockingStreamingRunner) StartSession(ctx context.Context, _ AgentSessionRequest) (AgentSession, error) {
	runner.once.Do(func() { close(runner.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

type returnedStreamingRunner struct {
	session    AgentSession
	returned   chan struct{}
	returnOnce sync.Once
}

func (*returnedStreamingRunner) Ready(context.Context) bool     { return true }
func (*returnedStreamingRunner) Version(context.Context) string { return "2.1.216" }
func (*returnedStreamingRunner) CheckUpdate(context.Context) (bool, string, error) {
	return false, "", nil
}
func (*returnedStreamingRunner) Update(context.Context) (string, string, error) {
	return "2.1.216", "2.1.217", nil
}
func (*returnedStreamingRunner) Run(context.Context, AgentRunRequest, AgentRunSink) error {
	return errors.New("one-shot run is not expected")
}
func (runner *returnedStreamingRunner) StartSession(context.Context, AgentSessionRequest) (AgentSession, error) {
	runner.returnOnce.Do(func() { close(runner.returned) })
	return runner.session, nil
}

type recordingStreamingRunner struct {
	mu       sync.Mutex
	sessions []AgentSession
	requests []AgentSessionRequest
}

func (*recordingStreamingRunner) Ready(context.Context) bool     { return true }
func (*recordingStreamingRunner) Version(context.Context) string { return "2.1.216" }
func (*recordingStreamingRunner) CheckUpdate(context.Context) (bool, string, error) {
	return false, "", nil
}
func (*recordingStreamingRunner) Update(context.Context) (string, string, error) {
	return "2.1.216", "2.1.217", nil
}
func (*recordingStreamingRunner) Run(context.Context, AgentRunRequest, AgentRunSink) error {
	return errors.New("one-shot run is not expected")
}
func (runner *recordingStreamingRunner) StartSession(_ context.Context, request AgentSessionRequest) (AgentSession, error) {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	runner.requests = append(runner.requests, request)
	if len(runner.sessions) == 0 {
		return nil, errors.New("no session configured")
	}
	session := runner.sessions[0]
	runner.sessions = runner.sessions[1:]
	return session, nil
}
func (runner *recordingStreamingRunner) starts() []AgentSessionRequest {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return append([]AgentSessionRequest(nil), runner.requests...)
}

type errBlockingContext struct {
	context.Context
	blockCall int
	entered   chan struct{}
	release   chan struct{}
	mu        sync.Mutex
	calls     int
	once      sync.Once
}

func (ctx *errBlockingContext) Err() error {
	ctx.mu.Lock()
	ctx.calls++
	shouldBlock := ctx.calls == ctx.blockCall
	ctx.mu.Unlock()
	if !shouldBlock {
		return nil
	}
	ctx.once.Do(func() { close(ctx.entered) })
	<-ctx.release
	return nil
}

func newQueuedAgentSession() *queuedAgentSession { return &queuedAgentSession{done: make(chan error)} }
func (session *queuedAgentSession) Send(request AgentRunRequest, sink AgentRunSink) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.turns = append(session.turns, queuedAgentTurn{request: request, sink: sink})
	return nil
}
func (session *queuedAgentSession) Stop()              { session.once.Do(func() { close(session.done) }) }
func (session *queuedAgentSession) Done() <-chan error { return session.done }
func (session *queuedAgentSession) queuedCount() int {
	session.mu.Lock()
	defer session.mu.Unlock()
	return len(session.turns)
}
func (session *queuedAgentSession) finishNext(err error) bool {
	session.mu.Lock()
	if len(session.turns) == 0 {
		session.mu.Unlock()
		return false
	}
	turn := session.turns[0]
	session.turns = session.turns[1:]
	session.mu.Unlock()
	sink, ok := turn.sink.(AgentTurnSink)
	if !ok {
		return false
	}
	sink.TurnStarted()
	sink.TurnFinished(err)
	return true
}

func newIdleAgentSession() *idleAgentSession { return &idleAgentSession{done: make(chan error)} }

func (session *idleAgentSession) Send(AgentRunRequest, AgentRunSink) error { return nil }
func (session *idleAgentSession) Stop() {
	session.once.Do(func() { close(session.done) })
}
func (session *idleAgentSession) Done() <-chan error { return session.done }

func waitForManagedSessionRemoval(t *testing.T, server *Server, conversationID string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		server.mu.Lock()
		_, exists := server.sessions[conversationID]
		server.mu.Unlock()
		if !exists {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("session %s was not removed after it exited", conversationID)
}

type recordingSink struct {
	mu          sync.Mutex
	events      []string
	texts       []string
	parents     []string
	initialized int
	sessions    []string
}

func (sink *recordingSink) Event(eventType string, _ json.RawMessage) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.events = append(sink.events, eventType)
}

func (sink *recordingSink) AssistantText(content, parentToolUseID string) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.texts = append(sink.texts, content)
	sink.parents = append(sink.parents, parentToolUseID)
}

func (sink *recordingSink) SessionIdentified(sessionID string) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.sessions = append(sink.sessions, sessionID)
}

func (sink *recordingSink) SessionInitialized() {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.initialized++
}

type turnRecordingSink struct {
	mu       sync.Mutex
	started  int
	finished []error
}

func (sink *turnRecordingSink) Event(string, json.RawMessage) {}
func (sink *turnRecordingSink) AssistantText(string, string)  {}
func (sink *turnRecordingSink) SessionIdentified(string)      {}
func (sink *turnRecordingSink) SessionInitialized()           {}
func (sink *turnRecordingSink) TurnStarted() {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.started++
}
func (sink *turnRecordingSink) TurnFinished(err error) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.finished = append(sink.finished, err)
}

type rejectingWriteCloser struct{}

func (rejectingWriteCloser) Write([]byte) (int, error) { return 0, errors.New("write rejected") }
func (rejectingWriteCloser) Close() error              { return nil }

func newTestServer(t *testing.T) *Server {
	t.Helper()
	return newTestServerWithWSLProbe(t, false)
}

// newTestServerWithWSLProbe 构造测试夹具；realWSLProbe 为 true 时保留真实的 WSL 探测。
//
// 默认关掉探测是刻意的：Windows 上每个 Server 都要跑两条 wsl.exe（实测每条 0.1~0.2s，
// 冷启动可达数秒），全量用例累计约 1200 次注册、折合四五分钟。需要真实 WSL 的专项
// 用例（如 wsl-local 注册、WSL 项目管理器）显式传 true。
func newTestServerWithWSLProbe(t *testing.T, realWSLProbe bool) *Server {
	t.Helper()
	hookPath, err := filepath.Abs("../../../../scripts/claude-approval-hook.sh")
	if err != nil {
		t.Fatalf("resolve hook path: %v", err)
	}
	server, err := New(context.Background(), Config{
		DisableSupervisionWorker: true,
		DisableWSLProbe:          !realWSLProbe,
		WorkspaceGuardDir:        t.TempDir(),
		DatabasePath:             filepath.Join(t.TempDir(), "auto.db"),
		AllowedRoot:              t.TempDir(),
		ClaudePath:               "claude",
		ControlURL:               "http://127.0.0.1:8080",
		ApprovalHook:             hookPath,
	})
	if err != nil {
		t.Fatalf("create server: %v", err)
	}
	// 遗留快照转换前的静默期只对真实启动有意义；用例里不该为它白等两分钟。
	server.checkpointSweepDelay = 0
	t.Cleanup(server.Close)
	return server
}

func TestSQLiteDSNWithConnectionPragmasPreservesExistingParameters(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  string
	}{
		{input: "data/milevia.db", want: "data/milevia.db?_busy_timeout=30000&_journal_mode=WAL"},
		{input: "file:test.db?mode=memory", want: "file:test.db?mode=memory&_busy_timeout=30000&_journal_mode=WAL"},
		{input: "file:test.db?", want: "file:test.db?_busy_timeout=30000&_journal_mode=WAL"},
		{input: "file:test.db?mode=memory&", want: "file:test.db?mode=memory&_busy_timeout=30000&_journal_mode=WAL"},
	} {
		if got := sqliteDSNWithConnectionPragmas(tc.input); got != tc.want {
			t.Fatalf("sqliteDSNWithConnectionPragmas(%q)=%q want %q", tc.input, got, tc.want)
		}
	}
}

func TestDecodeJSONRejectsOversizedBody(t *testing.T) {
	body := `{"value":"` + strings.Repeat("x", maxJSONBodyBytes) + `"}`
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	response := httptest.NewRecorder()
	var target map[string]string
	if decode(response, request, &target) {
		t.Fatal("oversized JSON body was accepted")
	}
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status: got %d want %d", response.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestDecodeLimitedRejectsOversizedBody(t *testing.T) {
	body := `{"value":"` + strings.Repeat("x", maxJSONBodyBytes) + `"}`
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	response := httptest.NewRecorder()
	var target map[string]string
	if decodeLimited(response, request, &target, "invalid") {
		t.Fatal("oversized JSON body was accepted")
	}
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status: got %d want %d", response.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestDecodeOptionalLenientLimitsBodySizeButIgnoresMalformedJSON(t *testing.T) {
	// 格式错误仍按原语义忽略，请求体作为可选补充信息继续处理。
	malformed := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("not-json"))
	malformedResponse := httptest.NewRecorder()
	var target map[string]string
	if !decodeOptionalLenient(malformedResponse, malformed, &target) {
		t.Fatal("malformed optional body should be ignored")
	}

	// 超限仍必须拒绝，否则等于没有任何体积上限。
	oversizedBody := `{"value":"` + strings.Repeat("x", maxJSONBodyBytes) + `"}`
	oversized := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(oversizedBody))
	oversizedResponse := httptest.NewRecorder()
	if decodeOptionalLenient(oversizedResponse, oversized, &target) {
		t.Fatal("oversized JSON body was accepted")
	}
	if oversizedResponse.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status: got %d want %d", oversizedResponse.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestHTTPServerUsesBoundedRequestSettings(t *testing.T) {
	server := newTestServer(t)
	httpServer := server.newHTTPServer()
	if httpServer.ReadHeaderTimeout != httpReadHeaderTimeout {
		t.Fatalf("ReadHeaderTimeout: got %s want %s", httpServer.ReadHeaderTimeout, httpReadHeaderTimeout)
	}
	if httpServer.ReadTimeout != httpReadTimeout {
		t.Fatalf("ReadTimeout: got %s want %s", httpServer.ReadTimeout, httpReadTimeout)
	}
	if httpServer.IdleTimeout != httpIdleTimeout {
		t.Fatalf("IdleTimeout: got %s want %s", httpServer.IdleTimeout, httpIdleTimeout)
	}
	if httpServer.MaxHeaderBytes != maxHTTPHeaderBytes {
		t.Fatalf("MaxHeaderBytes: got %d want %d", httpServer.MaxHeaderBytes, maxHTTPHeaderBytes)
	}
}

func TestFinishRunUpdatesRunAndConversation(t *testing.T) {
	server := newTestServer(t)

	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','running',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run','conversation','running',?)`, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}

	server.finishRun("run", "conversation", "completed", nil)

	var runStatus, conversationStatus string
	if err := server.db.QueryRow(`select status from runs where id='run'`).Scan(&runStatus); err != nil {
		t.Fatalf("read run status: %v", err)
	}
	if err := server.db.QueryRow(`select status from conversations where id='conversation'`).Scan(&conversationStatus); err != nil {
		t.Fatalf("read conversation status: %v", err)
	}
	if runStatus != "completed" || conversationStatus != "idle" {
		t.Fatalf("unexpected statuses: run=%q conversation=%q", runStatus, conversationStatus)
	}
}

// seedRunningTaskForFinish inserts a running run and task_run and marks the task
// running, mirroring finishRun's input state, then finishes it through
// finishTaskRunTx directly.
func finishRunningTaskForTest(t *testing.T, server *Server, projectID, conversationID, taskID string, runStatus string) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run',?,'running',?)`, conversationID, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at) values ('tr',?,?, 'run',1,'running','prompt','criteria','',?)`, taskID, conversationID, now); err != nil {
		t.Fatalf("insert task run: %v", err)
	}
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskRunning, taskID); err != nil {
		t.Fatalf("mark task running: %v", err)
	}
	tx, err := server.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.finishTaskRunTx(context.Background(), tx, "run", runStatus, "", now); err != nil {
		tx.Rollback()
		t.Fatalf("finishTaskRunTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func TestAutoAcceptEnablesMarkSuccessfulRunDone(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	if _, err := server.db.Exec(`update app_preferences set auto_review=1 where id=1`); err != nil {
		t.Fatalf("enable auto review: %v", err)
	}
	taskID := createTaskForTest(t, server.routes(), projectID, "Auto accept task")
	finishRunningTaskForTest(t, server, projectID, conversationID, taskID, "completed")
	assertTaskStatus(t, server, taskID, taskDone)
	var completedAt any
	if err := server.db.QueryRow(`select completed_at from tasks where id=?`, taskID).Scan(&completedAt); err != nil {
		t.Fatalf("read completed_at: %v", err)
	}
	if completedAt == nil {
		t.Fatal("auto-accepted task should have completed_at set")
	}
}

func TestAutoAcceptDisabledKeepsTaskAwaitingReview(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Manual accept task")
	finishRunningTaskForTest(t, server, projectID, conversationID, taskID, "completed")
	assertTaskStatus(t, server, taskID, taskAwaitingReview)
}

func TestAutoAcceptSkipsTaskWithInFlightOrchestration(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	if _, err := server.db.Exec(`update app_preferences set auto_review=1 where id=1`); err != nil {
		t.Fatalf("enable auto review: %v", err)
	}
	taskID := createTaskForTest(t, server.routes(), projectID, "Orchestrated auto accept task")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'implementing','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatalf("insert orchestration job: %v", err)
	}
	finishRunningTaskForTest(t, server, projectID, conversationID, taskID, "completed")
	// 编排仍在实施/检查中时不应自动验收，回退为待验收交由编排/人工后续处理。
	assertTaskStatus(t, server, taskID, taskAwaitingReview)
}

func TestAssistantTextBroadcastsDurableMessageEvent(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','running',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run','conversation','running',?)`, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	sink := &agentRunSink{server: server, runID: "run", conversationID: "conversation"}
	sink.AssistantText("live reply", "")

	var eventType string
	var payload []byte
	if err := server.db.QueryRow(`select type,payload from events where conversation_id='conversation' order by created_at desc limit 1`).Scan(&eventType, &payload); err != nil {
		t.Fatalf("load assistant event: %v", err)
	}
	if eventType != "assistant.message" {
		t.Fatalf("event type=%q, want assistant.message", eventType)
	}
	var message Message
	if err := json.Unmarshal(payload, &message); err != nil {
		t.Fatalf("decode assistant event: %v", err)
	}
	if message.Content != "live reply" || message.RunID != "run" || message.Role != "assistant" {
		t.Fatalf("broadcast message=%+v", message)
	}
}

func TestCreateCodexConversationPersistsAgentAndPolicy(t *testing.T) {
	server := newTestServer(t)
	server.codexRunner = runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil })
	server.wslRunner = server.codexRunner
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/projects/project/conversations?new=true", strings.NewReader(`{"agentId":"codex","permissionMode":"workspace_write"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", response.Code, response.Body.String())
	}
	var conversation Conversation
	if err := json.NewDecoder(response.Body).Decode(&conversation); err != nil {
		t.Fatalf("decode conversation: %v", err)
	}
	if conversation.AgentID != "codex" || conversation.PermissionMode != "workspace_write" || conversation.ExecutionPolicy != "workspace_write" || conversation.AgentRuntimeID != "wsl-local" || conversation.AgentSessionID == "" {
		t.Fatalf("conversation=%#v", conversation)
	}
	var workspace ConversationWorkspace
	if err := server.db.QueryRow(`select w.id,w.conversation_id,w.generation,w.mode,w.path,w.branch,w.base_revision,w.state,w.created_at,w.archived_at from conversation_workspaces w join conversations c on c.active_workspace_id=w.id where c.id=?`, conversation.ID).Scan(&workspace.ID, &workspace.ConversationID, &workspace.Generation, &workspace.Mode, &workspace.Path, &workspace.Branch, &workspace.BaseRevision, &workspace.State, &workspace.CreatedAt, &workspace.ArchivedAt); err != nil {
		t.Fatalf("read conversation workspace: %v", err)
	}
	if workspace.ID != "project-shared:"+conversation.ID || workspace.ConversationID != conversation.ID || workspace.Generation != 1 || workspace.Mode != "project_shared" || workspace.State != "ready" {
		t.Fatalf("workspace=%#v", workspace)
	}

	// A new conversation created while this workspace is selected keeps the
	// same physical workspace path, while receiving its own reference row.
	request = httptest.NewRequest(http.MethodPost, "/api/projects/project/conversations?new=true", strings.NewReader(fmt.Sprintf(`{"agentId":"codex","permissionMode":"workspace_write","workspaceId":%q}`, workspace.ID)))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("create conversation on selected workspace status=%d body=%s", response.Code, response.Body.String())
	}
	var next Conversation
	if err := json.NewDecoder(response.Body).Decode(&next); err != nil {
		t.Fatalf("decode selected-workspace conversation: %v", err)
	}
	var nextWorkspace ConversationWorkspace
	if err := server.db.QueryRow(`select w.id,w.conversation_id,w.generation,w.mode,w.path,w.branch,w.base_revision,w.state,w.created_at,w.archived_at from conversation_workspaces w join conversations c on c.active_workspace_id=w.id where c.id=?`, next.ID).Scan(&nextWorkspace.ID, &nextWorkspace.ConversationID, &nextWorkspace.Generation, &nextWorkspace.Mode, &nextWorkspace.Path, &nextWorkspace.Branch, &nextWorkspace.BaseRevision, &nextWorkspace.State, &nextWorkspace.CreatedAt, &nextWorkspace.ArchivedAt); err != nil {
		t.Fatalf("read selected-workspace reference: %v", err)
	}
	if nextWorkspace.ID == workspace.ID || nextWorkspace.Path != workspace.Path || nextWorkspace.Mode != workspace.Mode || nextWorkspace.State != "ready" {
		t.Fatalf("selected workspace was not inherited: source=%#v next=%#v", workspace, nextWorkspace)
	}
}

func TestConversationIsolatedWorkspaceLifecycle(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-b", "main", repo}, {"-C", repo, "config", "user.email", "test@example.com"}, {"-C", repo, "config", "user.name", "Milevia Test"}} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("workspace test\n"), 0600); err != nil {
		t.Fatalf("write repository file: %v", err)
	}
	if output, err := exec.Command("git", "-C", repo, "add", "README.md").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v (%s)", err, output)
	}
	if output, err := exec.Command("git", "-C", repo, "commit", "-m", "initial").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v (%s)", err, output)
	}
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('workspace-project','workspace-project',?,'wsl-local','main',1,?)`, repo, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,is_current,created_at) values ('workspace-conversation','workspace-project','workspace-session','idle','approval_required',1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversation_workspaces (id,conversation_id,generation,mode,path,branch,state,created_at) values ('project-shared:workspace-conversation','workspace-conversation',1,'project_shared',?,'main','ready',?)`, repo, now); err != nil {
		t.Fatalf("insert shared workspace: %v", err)
	}
	if _, err := server.db.Exec(`update conversations set active_workspace_id='project-shared:workspace-conversation' where id='workspace-conversation'`); err != nil {
		t.Fatalf("bind shared workspace: %v", err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/workspace-conversation/workspaces", nil))
	if response.Code != http.StatusCreated {
		t.Fatalf("create isolated workspace status=%d body=%s", response.Code, response.Body.String())
	}
	var workspace ConversationWorkspace
	if err := json.NewDecoder(response.Body).Decode(&workspace); err != nil {
		t.Fatalf("decode isolated workspace: %v", err)
	}
	expectedPath := conversationWorktreePath(repo, "workspace-project", "workspace-conversation", 2)
	if workspace.Mode != "isolated_worktree" || workspace.State != "ready" || workspace.Path != expectedPath || workspace.Branch != conversationWorktreeBranch("workspace-conversation", 2) || workspace.BaseRevision == "" {
		t.Fatalf("workspace=%#v expectedPath=%q", workspace, expectedPath)
	}
	if _, err := os.Stat(filepath.Join(workspace.Path, "README.md")); err != nil {
		t.Fatalf("isolated worktree missing committed file: %v", err)
	}
	if !isExpectedConversationWorktree(repo, "workspace-project", "workspace-conversation", 2, workspace.Path) {
		t.Fatal("workspace path escaped the controlled root")
	}

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/workspace-conversation/workspaces/"+workspace.ID+"/activate", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("activate isolated workspace status=%d body=%s", response.Code, response.Body.String())
	}
	var activeID string
	if err := server.db.QueryRow(`select active_workspace_id from conversations where id='workspace-conversation'`).Scan(&activeID); err != nil {
		t.Fatalf("read active workspace: %v", err)
	}
	if activeID != workspace.ID {
		t.Fatalf("active workspace=%q want %q", activeID, workspace.ID)
	}

	// An active isolated workspace cannot be archived.
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/conversations/workspace-conversation/workspaces/"+workspace.ID, nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("archive active workspace status=%d body=%s", response.Code, response.Body.String())
	}

	// Create and activate a newer workspace, leaving the first one idle and
	// eligible for archival. Its historical run snapshot must survive.
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/workspace-conversation/workspaces", nil))
	if response.Code != http.StatusCreated {
		t.Fatalf("create second isolated workspace status=%d body=%s", response.Code, response.Body.String())
	}
	var second ConversationWorkspace
	if err := json.NewDecoder(response.Body).Decode(&second); err != nil {
		t.Fatalf("decode second isolated workspace: %v", err)
	}
	if second.Generation != 3 {
		t.Fatalf("second workspace generation=%d want 3", second.Generation)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,workspace_id,workspace_path,status,created_at,completed_at) values ('historical-workspace-run','workspace-conversation',?,?, 'completed',?,?)`, workspace.ID, workspace.Path, now, now); err != nil {
		t.Fatalf("insert historical run: %v", err)
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/workspace-conversation/workspaces/"+second.ID+"/activate", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("activate second workspace status=%d body=%s", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	if err := os.WriteFile(filepath.Join(workspace.Path, "README.md"), []byte("dirty workspace\n"), 0644); err != nil {
		t.Fatalf("dirty isolated workspace: %v", err)
	}
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/conversations/workspace-conversation/workspaces/"+workspace.ID, nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("archive dirty workspace status=%d body=%s", response.Code, response.Body.String())
	}
	if output, err := exec.Command("git", "-C", workspace.Path, "restore", "--", "README.md").CombinedOutput(); err != nil {
		t.Fatalf("restore isolated workspace: %v (%s)", err, output)
	}

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/conversations/workspace-conversation/workspaces/"+workspace.ID, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("archive isolated workspace status=%d body=%s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(workspace.Path); !os.IsNotExist(err) {
		t.Fatalf("archived worktree still exists, stat err=%v", err)
	}
	listOutput, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").CombinedOutput()
	if err != nil {
		t.Fatalf("list worktrees: %v (%s)", err, listOutput)
	}
	if strings.Contains(string(listOutput), workspace.Path) {
		t.Fatalf("archived worktree remains in git worktree list: %s", listOutput)
	}
	branchOutput, err := exec.Command("git", "-C", repo, "branch", "--list", workspace.Branch).CombinedOutput()
	if err != nil {
		t.Fatalf("list branches: %v (%s)", err, branchOutput)
	}
	if strings.TrimSpace(string(branchOutput)) != "" {
		t.Fatalf("archived worktree branch remains: %s", branchOutput)
	}
	var archivedState string
	if err := server.db.QueryRow(`select state from conversation_workspaces where id=?`, workspace.ID).Scan(&archivedState); err != nil {
		t.Fatalf("read archived state: %v", err)
	}
	if archivedState != "archived" {
		t.Fatalf("archived state=%q", archivedState)
	}
	var historicalCount int
	if err := server.db.QueryRow(`select count(*) from runs where id='historical-workspace-run' and workspace_id=?`, workspace.ID).Scan(&historicalCount); err != nil {
		t.Fatalf("read historical run: %v", err)
	}
	if historicalCount != 1 {
		t.Fatal("historical run snapshot was deleted while archiving workspace")
	}

	// Switching back to the shared workspace makes the second worktree
	// removable. Simulate a previous attempt that removed only its directory;
	// the retry must clear the remaining Git metadata and branch.
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/workspace-conversation/workspaces/project-shared:workspace-conversation/activate", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("activate shared workspace status=%d body=%s", response.Code, response.Body.String())
	}
	if err := os.RemoveAll(second.Path); err != nil {
		t.Fatalf("remove second worktree directory: %v", err)
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/conversations/workspace-conversation/workspaces/"+second.ID, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("retry archive second workspace status=%d body=%s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(repo), ".milevia-workspaces")); !os.IsNotExist(err) {
		t.Fatalf("empty conversation worktree parents remain, stat err=%v", err)
	}

	// Project deletion must clean physical worktrees before cascading the
	// conversation/workspace records.
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/workspace-conversation/workspaces", nil))
	if response.Code != http.StatusCreated {
		t.Fatalf("create workspace before project deletion status=%d body=%s", response.Code, response.Body.String())
	}
	var deletionWorkspace ConversationWorkspace
	if err := json.NewDecoder(response.Body).Decode(&deletionWorkspace); err != nil {
		t.Fatalf("decode workspace before project deletion: %v", err)
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/workspace-project", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete project with worktree status=%d body=%s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(deletionWorkspace.Path); !os.IsNotExist(err) {
		t.Fatalf("project deletion left worktree behind, stat err=%v", err)
	}
	branchOutput, err = exec.Command("git", "-C", repo, "branch", "--list", deletionWorkspace.Branch).CombinedOutput()
	if err != nil {
		t.Fatalf("list deleted project branch: %v (%s)", err, branchOutput)
	}
	if strings.TrimSpace(string(branchOutput)) != "" {
		t.Fatalf("project deletion left worktree branch behind: %s", branchOutput)
	}
}

func TestCreateCodexFullControlConversation(t *testing.T) {
	server := newTestServer(t)
	server.codexRunner = runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil })
	server.wslRunner = server.codexRunner
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/projects/project/conversations?new=true", strings.NewReader(`{"agentId":"codex","permissionMode":"full_control"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", response.Code, response.Body.String())
	}
	var conversation Conversation
	if err := json.NewDecoder(response.Body).Decode(&conversation); err != nil {
		t.Fatalf("decode conversation: %v", err)
	}
	if conversation.AgentID != "codex" || conversation.PermissionMode != "full_control" || conversation.ExecutionPolicy != "full_control" {
		t.Fatalf("conversation=%#v", conversation)
	}
}

func TestCodexReadyAllowsProjectLoadWithoutClaude(t *testing.T) {
	server := newTestServer(t)
	server.runner = unavailableRunner{}
	server.codexRunner = runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil })
	projectPath := server.config.AllowedRoot

	validate := httptest.NewRecorder()
	server.routes().ServeHTTP(validate, httptest.NewRequest(http.MethodPost, "/api/projects/validate", jsonBody(t, map[string]string{"path": projectPath})))
	if validate.Code != http.StatusOK {
		t.Fatalf("validate status=%d body=%s", validate.Code, validate.Body.String())
	}
	var result struct {
		ClaudeReady bool `json:"claudeReady"`
		CodexReady  bool `json:"codexReady"`
		AgentReady  bool `json:"agentReady"`
	}
	if err := json.NewDecoder(validate.Body).Decode(&result); err != nil {
		t.Fatalf("decode validation: %v", err)
	}
	if result.ClaudeReady || !result.CodexReady || !result.AgentReady {
		t.Fatalf("validation=%#v", result)
	}

	create := httptest.NewRecorder()
	server.routes().ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/projects", jsonBody(t, map[string]string{"path": projectPath})))
	if create.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", create.Code, create.Body.String())
	}
	var project Project
	if err := json.NewDecoder(create.Body).Decode(&project); err != nil {
		t.Fatalf("decode project: %v", err)
	}
	if project.ClaudeReady || !project.CodexReady || !project.AgentReady {
		t.Fatalf("project=%#v", project)
	}

	existing := httptest.NewRecorder()
	server.routes().ServeHTTP(existing, httptest.NewRequest(http.MethodPost, "/api/projects", jsonBody(t, map[string]string{"path": projectPath})))
	if existing.Code != http.StatusOK {
		t.Fatalf("repeat create status=%d body=%s", existing.Code, existing.Body.String())
	}
	if err := json.NewDecoder(existing.Body).Decode(&project); err != nil {
		t.Fatalf("decode existing project: %v", err)
	}
	if project.ClaudeReady || !project.CodexReady || !project.AgentReady {
		t.Fatalf("existing project=%#v", project)
	}
}

func TestListProjectsChecksCodexOnce(t *testing.T) {
	server := newTestServer(t)
	codex := &countingReadyRunner{ready: true}
	server.codexRunner = codex
	now := time.Now().UTC()
	// 用服务端本机 runner：本机 codex 就绪是 exec.LookPath 级廉价探测，可以在列表接口
	// 同步求值，但整个列表只应求值一次（远端/跨端探测已拆到 availability 接口）。
	localRunner := server.localRunnerID()
	for index := 0; index < 3; index++ {
		projectID := fmt.Sprintf("project-%d", index)
		if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,?,?,?,?)`, projectID, projectID, filepath.Join(server.config.AllowedRoot, projectID), localRunner, "main", 0, now); err != nil {
			t.Fatalf("insert project %d: %v", index, err)
		}
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", response.Code, response.Body.String())
	}
	if codex.calls != 1 {
		t.Fatalf("Codex readiness checks=%d, want 1", codex.calls)
	}
}

// TestProjectAvailabilityChecksCodexOnce 是连通性探测接口的去重回归：多个项目共享
// 同一个本机 runner 时只探一次 codex 就绪。
func TestProjectAvailabilityChecksCodexOnce(t *testing.T) {
	server := newTestServer(t)
	codex := &countingReadyRunner{ready: true}
	server.codexRunner = codex
	now := time.Now().UTC()
	localRunner := server.localRunnerID()
	for index := 0; index < 3; index++ {
		projectID := fmt.Sprintf("project-%d", index)
		if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,?,?,?,?)`, projectID, projectID, filepath.Join(server.config.AllowedRoot, projectID), localRunner, "main", 0, now); err != nil {
			t.Fatalf("insert project %d: %v", index, err)
		}
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/availability", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("availability status=%d body=%s", response.Code, response.Body.String())
	}
	if codex.calls != 1 {
		t.Fatalf("Codex readiness checks=%d, want 1", codex.calls)
	}
}

// TestProjectListingEndpointsReleaseSQLiteConnectionBeforeReadinessCheck 回归：两个
// 列表相关接口都必须先读完并释放 SQLite 连接，再做耗时就绪探测——否则一次慢探测会
// 把共享连接占住，拖垮整个服务。
func TestProjectListingEndpointsReleaseSQLiteConnectionBeforeReadinessCheck(t *testing.T) {
	for _, endpoint := range []string{"/api/projects", "/api/projects/availability"} {
		t.Run(endpoint, func(t *testing.T) {
			server := newTestServer(t)
			codex := &admissionBlockingRunner{readyStarted: make(chan struct{}), releaseReady: make(chan struct{})}
			server.codexRunner = codex
			now := time.Now().UTC()
			if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,?,'main',0,?)`, server.config.AllowedRoot, server.localRunnerID(), now); err != nil {
				t.Fatalf("insert project: %v", err)
			}
			response := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, endpoint, nil))
			}()
			select {
			case <-codex.readyStarted:
			case <-time.After(time.Second):
				t.Fatal("listing did not reach readiness check")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			var projectCount int
			if err := server.db.QueryRowContext(ctx, `select count(*) from projects`).Scan(&projectCount); err != nil {
				t.Fatalf("database query blocked by project readiness check: %v", err)
			}
			if projectCount != 1 {
				t.Fatalf("project count=%d, want 1", projectCount)
			}
			close(codex.releaseReady)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("listing did not complete")
			}
			if response.Code != http.StatusOK {
				t.Fatalf("list status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

// recordingCodexRunner 是实现了 CodexCapableRunner 的 SSH runner 测试替身，
// 记录远端 codex 就绪探测被调用的次数。
type recordingCodexRunner struct {
	runnerFunc
	ready bool
	mu    sync.Mutex
	calls int
}

func (runner *recordingCodexRunner) CodexReady(context.Context) bool {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	runner.calls++
	return runner.ready
}

func (*recordingCodexRunner) CodexVersion(context.Context) string { return "0.146.0" }

func (*recordingCodexRunner) CodexCheckUpdate(context.Context) (bool, string, error) {
	return false, "", nil
}

func (*recordingCodexRunner) CodexUpdate(context.Context) (string, string, error) {
	return "", "", nil
}

func (runner *recordingCodexRunner) callCount() int {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return runner.calls
}

// TestListProjectsDoesNotProbeRemoteReadiness 是本次修复的核心回归：项目列表接口
// 不再同步探测远端连通性——某台远端主机慢或离线时列表仍应立即返回，远端就绪度由
// /api/projects/availability 按 runner 去重后单独提供。
func TestListProjectsDoesNotProbeRemoteReadiness(t *testing.T) {
	server := newTestServer(t)
	remote := &recordingCodexRunner{
		runnerFunc: runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil }),
		ready:      true,
	}
	server.runnerRegistry.register("ssh-remote", remote, RunnerMeta{ID: "ssh-remote", Name: "slow-host", Environment: "remote-linux"})
	now := time.Now().UTC()
	for index := 0; index < 2; index++ {
		projectID := fmt.Sprintf("remote-project-%d", index)
		if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,'ssh-remote','main',0,?)`, projectID, projectID, "/srv/apps/"+projectID, now); err != nil {
			t.Fatalf("insert project %d: %v", index, err)
		}
	}

	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects", nil))
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("list projects blocked on remote readiness probe")
	}
	if response.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", response.Code, response.Body.String())
	}
	if calls := remote.callCount(); calls != 0 {
		t.Fatalf("list projects probed remote codex %d times, want 0", calls)
	}
	var projects []Project
	if err := json.NewDecoder(response.Body).Decode(&projects); err != nil {
		t.Fatalf("decode projects: %v", err)
	}
	if len(projects) != 2 {
		t.Fatalf("projects=%d, want 2", len(projects))
	}
	for _, project := range projects {
		if project.CodexReady || project.AgentReady {
			t.Fatalf("list must not assume remote readiness without probing: %#v", project)
		}
	}

	// 连通性探测独立发起：两个项目共享一条 SSH 连接，只探一次。
	availability := httptest.NewRecorder()
	server.routes().ServeHTTP(availability, httptest.NewRequest(http.MethodGet, "/api/projects/availability", nil))
	if availability.Code != http.StatusOK {
		t.Fatalf("availability status=%d body=%s", availability.Code, availability.Body.String())
	}
	var items []projectAvailabilityItem
	if err := json.NewDecoder(availability.Body).Decode(&items); err != nil {
		t.Fatalf("decode availability: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("availability items=%d, want 2", len(items))
	}
	for _, item := range items {
		if !item.CodexReady || !item.AgentReady {
			t.Fatalf("codex-capable ssh runner should report ready: %#v", item)
		}
	}
	if calls := remote.callCount(); calls != 1 {
		t.Fatalf("availability probed remote codex %d times, want 1 (deduped per runner)", calls)
	}

	// 短 TTL 内重复请求不再触碰远端（吸收 WS 事件抖动带来的重复刷新）。
	repeat := httptest.NewRecorder()
	server.routes().ServeHTTP(repeat, httptest.NewRequest(http.MethodGet, "/api/projects/availability", nil))
	if calls := remote.callCount(); calls != 1 {
		t.Fatalf("repeat availability probed remote codex %d times, want 1 (TTL cache)", calls)
	}
}

func TestUnavailableCodexCannotCreateConversation(t *testing.T) {
	server := newTestServer(t)
	server.codexRunner = unavailableRunner{}
	server.wslRunner = unavailableRunner{}
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, server.config.AllowedRoot, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/project/conversations?new=true", strings.NewReader(`{"agentId":"codex","permissionMode":"workspace_write"}`)))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("create status=%d body=%s", response.Code, response.Body.String())
	}
	var count int
	if err := server.db.QueryRow(`select count(*) from conversations where project_id='project'`).Scan(&count); err != nil {
		t.Fatalf("count conversations: %v", err)
	}
	if count != 0 {
		t.Fatalf("created unavailable Codex conversation count=%d", count)
	}
}

func TestCodexUsageCollectedFromEvents(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, server.config.AllowedRoot, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at) values ('conversation','project','legacy','codex','thread-1','wsl-local','read_only','idle','read_only','Codex',?,0,1,1,?)`, now, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	server.codexRunner = runnerFunc(func(_ context.Context, _ AgentRunRequest, sink AgentRunSink) error {
		// Two turns with independent per-turn usage. The accumulator must
		// sum them, not overwrite with the last turn's values.
		sink.Event("turn.completed", json.RawMessage(`{"usage":{"input_tokens":1000,"output_tokens":50,"cached_input_tokens":800,"cache_write_input_tokens":0}}`))
		sink.Event("turn.completed", json.RawMessage(`{"usage":{"input_tokens":3000,"output_tokens":150,"cached_input_tokens":2000,"cache_write_input_tokens":100}}`))
		return nil
	})
	server.wslRunner = server.codexRunner
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", strings.NewReader(`{"content":"检查项目"}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("send status=%d body=%s", response.Code, response.Body.String())
	}
	waitForConversationIdle(t, server, "conversation")
	var runID string
	if err := server.db.QueryRow(`select id from runs where conversation_id='conversation'`).Scan(&runID); err != nil {
		t.Fatalf("read run: %v", err)
	}
	var usageRows int
	if err := server.db.QueryRow(`select count(*) from run_usage where run_id=?`, runID).Scan(&usageRows); err != nil {
		t.Fatalf("count usage: %v", err)
	}
	if usageRows != 1 {
		t.Fatalf("Codex usage rows=%d, want 1 (turn.completed should persist usage)", usageRows)
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation/usage", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("conversation usage status=%d body=%s", response.Code, response.Body.String())
	}
	var usage ConversationUsageResponse
	if err := json.NewDecoder(response.Body).Decode(&usage); err != nil {
		t.Fatalf("decode usage: %v", err)
	}
	if !usage.Available {
		t.Fatalf("Codex usage should be available, got reason=%q", usage.Reason)
	}
	// Two turns: 1000 + 3000 = 4000 input, 50 + 150 = 200 output.
	if usage.Session.InputTokens != 4000 {
		t.Fatalf("session input tokens=%d, want 4000 (sum of two turns)", usage.Session.InputTokens)
	}
	if usage.Session.OutputTokens != 200 {
		t.Fatalf("session output tokens=%d, want 200 (sum of two turns)", usage.Session.OutputTokens)
	}
	if usage.Session.CacheReadTokens != 2800 {
		t.Fatalf("session cache read tokens=%d, want 2800 (800+2000)", usage.Session.CacheReadTokens)
	}
	if usage.Session.CacheCreationTokens != 100 {
		t.Fatalf("session cache creation tokens=%d, want 100 (0+100)", usage.Session.CacheCreationTokens)
	}
	if usage.Session.AgentTurns != 2 {
		t.Fatalf("session agent turns=%d, want 2", usage.Session.AgentTurns)
	}
}

func TestActivateCodexConversationReturnsAgentMetadata(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at) values ('codex','project','legacy-codex','codex','thread-codex','wsl-local','read_only','idle','read_only','Codex',?,0,1,0,?),('claude','project','legacy-claude','claude-code','legacy-claude','wsl-local','approval_required','idle','approval_required','Claude',?,1,1,1,?)`, now, now, now, now); err != nil {
		t.Fatalf("insert conversations: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/codex/activate", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("activate status=%d body=%s", response.Code, response.Body.String())
	}
	var conversation Conversation
	if err := json.NewDecoder(response.Body).Decode(&conversation); err != nil {
		t.Fatalf("decode conversation: %v", err)
	}
	if conversation.AgentID != "codex" || conversation.AgentSessionID != "thread-codex" || conversation.ExecutionPolicy != "read_only" || !conversation.IsCurrent {
		t.Fatalf("activated conversation=%#v", conversation)
	}
}

func TestCodexRunSnapshotsAgentRuntimeAndPolicy(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at) values ('conversation','project','legacy','codex','pending-thread','wsl-local','read_only','idle','read_only','Codex',?,0,0,1,?)`, now, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	server.codexRunner = runnerFunc(func(_ context.Context, request AgentRunRequest, sink AgentRunSink) error {
		if request.Resume || request.SessionID != "pending-thread" || request.PermissionMode != "read_only" {
			t.Fatalf("unexpected Codex request: %#v", request)
		}
		sink.SessionIdentified("thread-1")
		sink.SessionInitialized()
		return nil
	})
	server.wslRunner = server.codexRunner
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", strings.NewReader(`{"content":"检查项目"}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("send status=%d body=%s", response.Code, response.Body.String())
	}
	waitForConversationIdle(t, server, "conversation")
	var agentID, runtimeID, policy, agentRunID string
	if err := server.db.QueryRow(`select agent_id,agent_runtime_id,execution_policy,agent_run_id from runs where conversation_id='conversation'`).Scan(&agentID, &runtimeID, &policy, &agentRunID); err != nil {
		t.Fatalf("read run snapshot: %v", err)
	}
	if agentID != "codex" || runtimeID != "wsl-local" || policy != "read_only" || agentRunID != "thread-1" {
		t.Fatalf("unexpected run snapshot: agent=%q runtime=%q policy=%q agentRunID=%q", agentID, runtimeID, policy, agentRunID)
	}
}

func TestRunSnapshotUsesEffectiveExecutionPolicy(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	runnerID := server.localRunnerID()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,?,'main',1,?)`, t.TempDir(), runnerID, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','claude-code','',?,'approval_required','idle','full_control','Claude',?,0,0,1,?)`, runnerID, now, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	policies := make(chan string, 1)
	server.runner = runnerFunc(func(_ context.Context, request AgentRunRequest, _ AgentRunSink) error {
		policies <- request.PermissionMode
		return nil
	})
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", strings.NewReader(`{"content":"继续旧会话"}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("send status=%d body=%s", response.Code, response.Body.String())
	}
	select {
	case policy := <-policies:
		if policy != "full_control" {
			t.Fatalf("execution policy = %q", policy)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not reach the fixture runner")
	}
	var policy string
	if err := server.db.QueryRow(`select execution_policy from runs where conversation_id='conversation'`).Scan(&policy); err != nil {
		t.Fatalf("read run snapshot: %v", err)
	}
	if policy != "full_control" {
		t.Fatalf("run policy=%q, want full_control", policy)
	}
}

func TestMigratePreservesRunSnapshotWithoutAgentRunID(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "auto.db")
	hookPath, err := filepath.Abs("../../../../scripts/claude-approval-hook.sh")
	if err != nil {
		t.Fatalf("resolve hook path: %v", err)
	}
	config := Config{DatabasePath: databasePath, AllowedRoot: t.TempDir(), ClaudePath: "claude", ControlURL: "http://127.0.0.1:8080", ApprovalHook: hookPath}
	server, err := New(context.Background(), config)
	if err != nil {
		t.Fatalf("create server: %v", err)
	}
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		server.Close()
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at) values ('conversation','project','legacy','codex','thread-1','wsl-local','workspace_write','idle','workspace_write','Codex',?,0,1,1,?)`, now, now); err != nil {
		server.Close()
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,agent_id,agent_runtime_id,execution_policy,agent_run_id,status,created_at,completed_at) values ('run','conversation','codex','wsl-local','read_only','','failed',?,?)`, now, now); err != nil {
		server.Close()
		t.Fatalf("insert run: %v", err)
	}
	server.Close()

	reopened, err := New(context.Background(), config)
	if err != nil {
		t.Fatalf("reopen server: %v", err)
	}
	t.Cleanup(reopened.Close)
	var agentID, runtimeID, policy, agentRunID string
	if err := reopened.db.QueryRow(`select agent_id,agent_runtime_id,execution_policy,agent_run_id from runs where id='run'`).Scan(&agentID, &runtimeID, &policy, &agentRunID); err != nil {
		t.Fatalf("read run snapshot: %v", err)
	}
	if agentID != "codex" || runtimeID != "wsl-local" || policy != "read_only" || agentRunID != "" {
		t.Fatalf("run snapshot changed: agent=%q runtime=%q policy=%q runID=%q", agentID, runtimeID, policy, agentRunID)
	}
}

func TestRunUsageDeduplicatesEventsAndPersistsConversationSummary(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','running',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run','conversation','running',?)`, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}

	server.beginRunUsage("run", "conversation")
	mainStep := json.RawMessage(`{"type":"assistant","message":{"id":"main-step","model":"claude-sonnet","usage":{"input_tokens":48000,"cache_read_input_tokens":1200,"cache_creation_input_tokens":300},"content":[{"type":"tool_use","id":"tool-1"}]}}`)
	server.collectUsageEvent("run", "conversation", "assistant", mainStep)
	server.collectUsageEvent("run", "conversation", "assistant", mainStep)
	subagentStep := json.RawMessage(`{"type":"assistant","parent_tool_use_id":"tool-1","message":{"id":"subagent-step","model":"claude-haiku","usage":{"input_tokens":1200},"content":[{"type":"tool_use","id":"tool-2"}]}}`)
	server.collectUsageEvent("run", "conversation", "assistant", subagentStep)
	server.collectUsageEvent("run", "conversation", "assistant", subagentStep)
	if live := server.liveRunUsage("run", "running"); live == nil || live.ContextInputTokens != 49500 {
		t.Fatalf("unexpected live context snapshot: %#v", live)
	}
	result := json.RawMessage(`{"type":"result","num_turns":3,"duration_ms":4200,"ttft_ms":700,"total_cost_usd":0.1234,"terminal_reason":"end_turn","usage":{"input_tokens":50000,"output_tokens":2000,"cache_read_input_tokens":3000,"cache_creation_input_tokens":400},"modelUsage":{"claude-sonnet":{"inputTokens":48000,"outputTokens":1800,"cacheReadInputTokens":2800,"cacheCreationInputTokens":400,"costUSD":0.11,"contextWindow":200000},"claude-haiku":{"inputTokens":2000,"outputTokens":200,"cacheReadInputTokens":200,"cacheCreationInputTokens":0,"costUSD":0.0134,"contextWindow":200000}}}`)
	server.collectUsageEvent("run", "conversation", "result", result)
	if err := server.persistRunUsage("run", "completed"); err != nil {
		t.Fatalf("persist usage: %v", err)
	}
	server.finishRun("run", "conversation", "completed", nil)
	server.discardRunUsage("run")

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation/usage", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("get conversation usage status: %d body=%s", response.Code, response.Body.String())
	}
	var usage ConversationUsageResponse
	if err := json.NewDecoder(response.Body).Decode(&usage); err != nil {
		t.Fatalf("decode conversation usage: %v", err)
	}
	if usage.Session.TaskCount != 1 || usage.Session.AgentTurns != 3 || usage.Session.ModelSteps != 1 || usage.Session.ToolCalls != 2 || usage.Session.SubagentCount != 1 {
		t.Fatalf("unexpected summary: %#v", usage.Session)
	}
	if usage.Context.ContextInputTokens != 49500 || usage.Context.ContextWindow != 200000 || usage.Context.EstimatedCostUSD != 0.1234 || len(usage.Models) != 2 {
		t.Fatalf("unexpected context or models: %#v models=%#v", usage.Context, usage.Models)
	}
}

func TestRunUsageDoesNotUseCumulativeResultUsageAsContextSnapshot(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','session','running',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run','conversation','running',?)`, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	server.beginRunUsage("run", "conversation")

	server.collectUsageEvent("run", "conversation", "assistant", json.RawMessage(`{"type":"assistant","message":{"id":"streamed-step","model":"claude-sonnet","usage":{},"content":[]}}`))
	server.collectUsageEvent("run", "conversation", "result", json.RawMessage(`{"type":"result","num_turns":3,"usage":{"input_tokens":1000,"cache_read_input_tokens":150000,"cache_creation_input_tokens":2000},"modelUsage":{"claude-sonnet":{"contextWindow":200000}}}`))

	usage := server.liveRunUsage("run", "running")
	if usage == nil || usage.ContextInputTokens != 0 || usage.ContextWindow != 200000 {
		t.Fatalf("live usage=%#v, want no fabricated context snapshot", usage)
	}
}

func TestBeginRunUsageDoesNotReportPriorRunContextAsCurrent(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','session','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at,completed_at) values ('previous','conversation','completed',?,?),('current','conversation','running',?,null)`, now, now, now); err != nil {
		t.Fatalf("insert runs: %v", err)
	}
	if _, err := server.db.Exec(`insert into run_usage (run_id,conversation_id,context_input_tokens,completed_at) values ('previous','conversation',48000,?)`, now); err != nil {
		t.Fatalf("insert prior usage: %v", err)
	}

	server.beginRunUsage("current", "conversation")
	usage := server.liveRunUsage("current", "running")
	if usage == nil || usage.ContextInputTokens != 0 {
		t.Fatalf("live usage=%#v, want no stale context snapshot", usage)
	}
}

// defaultModelRunner 是一个可报告默认 Codex 模型的 AgentRunner 桩，供 seed 测试使用。
type defaultModelRunner struct {
	runnerFunc
	model string
}

func (r defaultModelRunner) codexDefaultModel(context.Context) string { return r.model }

func TestSeedRunUsageModelForCodex(t *testing.T) {
	server := newTestServer(t)
	server.beginRunUsage("run", "conversation")
	server.seedRunUsageModel("run", "claude-code", "ignored", runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil }))
	if usage := server.liveRunUsage("run", "running"); usage == nil || usage.Model != "" {
		t.Fatalf("claude run should not be pre-seeded, got %#v", usage)
	}

	server.seedRunUsageModel("run", "codex", "gpt-profile", runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil }))
	if usage := server.liveRunUsage("run", "running"); usage == nil || usage.Model != "gpt-profile" {
		t.Fatalf("codex profile model was not seeded, got %#v", usage)
	}

	// 已有模型不能被再次 seed 覆盖（例如事件先到）。
	server.seedRunUsageModel("run", "codex", "gpt-other", runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil }))
	if usage := server.liveRunUsage("run", "running"); usage == nil || usage.Model != "gpt-profile" {
		t.Fatalf("seed overwrote an existing model, got %#v", usage)
	}
}

func TestSeedRunUsageModelFallsBackToRunnerDefault(t *testing.T) {
	server := newTestServer(t)
	server.beginRunUsage("run", "conversation")
	runner := defaultModelRunner{runnerFunc: runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil }), model: "gpt-config"}
	server.seedRunUsageModel("run", "codex", "", runner)
	if usage := server.liveRunUsage("run", "running"); usage == nil || usage.Model != "gpt-config" {
		t.Fatalf("runner default model was not seeded, got %#v", usage)
	}
}

func TestSeedRunUsageModelPersistsThroughUsageAPI(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,agent_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','codex','00000000-0000-4000-8000-000000000000','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,agent_id,status,created_at) values ('run','conversation','codex','running',?)`, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}

	server.beginRunUsage("run", "conversation")
	server.seedRunUsageModel("run", "codex", "gpt-persisted", runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil }))
	// Codex 的 turn.completed 事件只有用量、没有模型；seed 的模型必须保留下来。
	server.collectUsageEvent("run", "conversation", "turn.completed", json.RawMessage(`{"type":"turn.completed","usage":{"input_tokens":1200,"cached_input_tokens":300,"output_tokens":80}}`))
	if err := server.persistRunUsage("run", "completed"); err != nil {
		t.Fatalf("persist usage: %v", err)
	}
	server.finishRun("run", "conversation", "completed", nil)
	server.discardRunUsage("run")

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation/usage", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("get conversation usage status: %d body=%s", response.Code, response.Body.String())
	}
	var usage ConversationUsageResponse
	if err := json.NewDecoder(response.Body).Decode(&usage); err != nil {
		t.Fatalf("decode conversation usage: %v", err)
	}
	if usage.Context.Model != "gpt-persisted" || usage.Context.InputTokens != 1200 {
		t.Fatalf("persisted codex usage context=%#v, want model gpt-persisted and input 1200", usage.Context)
	}
}

func TestConversationUsageDoesNotDoubleCountPersistedRunningUsage(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','session','running',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run','conversation','running',?)`, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}

	server.beginRunUsage("run", "conversation")
	server.collectUsageEvent("run", "conversation", "result", json.RawMessage(`{"type":"result","num_turns":2,"total_cost_usd":0.01,"usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":500,"cache_creation_input_tokens":10},"modelUsage":{"claude-sonnet":{"inputTokens":100,"outputTokens":20,"cacheReadInputTokens":500,"cacheCreationInputTokens":10,"costUSD":0.01,"contextWindow":200000}}}`))
	if err := server.persistRunUsage("run", "completed"); err != nil {
		t.Fatalf("persist usage: %v", err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation/usage", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("get conversation usage status: %d body=%s", response.Code, response.Body.String())
	}
	var usage ConversationUsageResponse
	if err := json.NewDecoder(response.Body).Decode(&usage); err != nil {
		t.Fatalf("decode conversation usage: %v", err)
	}
	if usage.Session.AgentTurns != 2 || usage.Session.InputTokens != 100 || usage.Session.OutputTokens != 20 || usage.Session.CacheReadTokens != 500 || usage.Session.EstimatedCostUSD != 0.01 {
		t.Fatalf("persisted running usage was counted more than once: %#v", usage.Session)
	}
	if len(usage.Models) != 1 || usage.Models[0].Model != "claude-sonnet" || usage.Models[0].InputTokens != 100 || usage.Models[0].OutputTokens != 20 || usage.Models[0].CacheReadTokens != 500 || usage.Models[0].CacheCreationTokens != 10 || usage.Models[0].EstimatedCostUSD != 0.01 {
		t.Fatalf("persisted running model usage was counted more than once: %#v", usage.Models)
	}
}

func TestConversationUsageDoesNotFallBackToPriorRunAfterUsagePersistenceFailure(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	prior := now.Add(-time.Minute)
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), prior); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','session','idle',0,1,?)`, prior); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at,completed_at) values ('prior','conversation','completed',?,?),('failed','conversation','completed',?,?)`, prior, prior, now, now); err != nil {
		t.Fatalf("insert runs: %v", err)
	}
	if _, err := server.db.Exec(`insert into run_usage (run_id,conversation_id,model,context_window,context_input_tokens,input_tokens,has_result,completed_at) values ('prior','conversation','claude-sonnet',200000,48000,100,1,?)`, prior); err != nil {
		t.Fatalf("insert prior usage: %v", err)
	}

	conversationResponse := httptest.NewRecorder()
	server.routes().ServeHTTP(conversationResponse, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation/usage", nil))
	if conversationResponse.Code != http.StatusOK {
		t.Fatalf("get conversation usage status: %d body=%s", conversationResponse.Code, conversationResponse.Body.String())
	}
	var conversationUsage ConversationUsageResponse
	if err := json.NewDecoder(conversationResponse.Body).Decode(&conversationUsage); err != nil {
		t.Fatalf("decode conversation usage: %v", err)
	}
	if conversationUsage.LatestRun == nil || conversationUsage.LatestRun.RunID != "failed" || conversationUsage.LatestRun.Available || conversationUsage.LatestRun.Reason == "" {
		t.Fatalf("latest run fell back to prior usage: %#v", conversationUsage.LatestRun)
	}
	if conversationUsage.Context.RunID != "failed" || conversationUsage.Context.Available || conversationUsage.Context.ContextInputTokens != 0 {
		t.Fatalf("context fell back to prior usage: %#v", conversationUsage.Context)
	}

	runResponse := httptest.NewRecorder()
	server.routes().ServeHTTP(runResponse, httptest.NewRequest(http.MethodGet, "/api/runs/failed/usage", nil))
	if runResponse.Code != http.StatusOK {
		t.Fatalf("get failed run usage status: %d body=%s", runResponse.Code, runResponse.Body.String())
	}
	var runUsage RunUsage
	if err := json.NewDecoder(runResponse.Body).Decode(&runUsage); err != nil {
		t.Fatalf("decode failed run usage: %v", err)
	}
	if runUsage.RunID != "failed" || runUsage.Available || runUsage.Reason == "" {
		t.Fatalf("failed run usage=%#v", runUsage)
	}
}

func TestClaudeUpdateEndpointsValidateRunnerAndActiveRuns(t *testing.T) {
	server := newTestServer(t)
	runner := &updateTestRunner{checkAvailable: true, latestVersion: "2.1.217"}
	server.runnerRegistry.register("update-runner", runner, RunnerMeta{ID: "update-runner"})

	missing := httptest.NewRecorder()
	server.routes().ServeHTTP(missing, httptest.NewRequest(http.MethodPost, "/api/runners/missing/agents/claude-code/check-update", nil))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing runner status=%d body=%s", missing.Code, missing.Body.String())
	}

	check := httptest.NewRecorder()
	server.routes().ServeHTTP(check, httptest.NewRequest(http.MethodPost, "/api/runners/update-runner/agents/claude-code/check-update", nil))
	if check.Code != http.StatusOK {
		t.Fatalf("check update status=%d body=%s", check.Code, check.Body.String())
	}
	var checkResult struct {
		UpdateAvailable bool   `json:"updateAvailable"`
		CurrentVersion  string `json:"currentVersion"`
		LatestVersion   string `json:"latestVersion"`
	}
	if err := json.NewDecoder(check.Body).Decode(&checkResult); err != nil {
		t.Fatalf("decode check update: %v", err)
	}
	if !checkResult.UpdateAvailable || checkResult.CurrentVersion != "2.1.216" || checkResult.LatestVersion != "2.1.217" {
		t.Fatalf("check result=%#v", checkResult)
	}

	update := httptest.NewRecorder()
	server.routes().ServeHTTP(update, httptest.NewRequest(http.MethodPost, "/api/runners/update-runner/agents/claude-code/update", nil))
	if update.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", update.Code, update.Body.String())
	}
	var updateResult struct {
		Success         bool   `json:"success"`
		PreviousVersion string `json:"previousVersion"`
		CurrentVersion  string `json:"currentVersion"`
	}
	if err := json.NewDecoder(update.Body).Decode(&updateResult); err != nil {
		t.Fatalf("decode update: %v", err)
	}
	if !updateResult.Success || updateResult.PreviousVersion != "2.1.216" || updateResult.CurrentVersion != "2.1.217" || runner.updateCalls != 1 {
		t.Fatalf("update result=%#v calls=%d", updateResult, runner.updateCalls)
	}

	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'update-runner','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_runtime_id,status,claude_initialized,is_current,created_at) values ('conversation','project','session','update-runner','running',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,agent_runtime_id,status,created_at) values ('active','conversation','update-runner','running',?)`, now); err != nil {
		t.Fatalf("insert active run: %v", err)
	}

	blocked := httptest.NewRecorder()
	server.routes().ServeHTTP(blocked, httptest.NewRequest(http.MethodPost, "/api/runners/update-runner/agents/claude-code/update", nil))
	if blocked.Code != http.StatusConflict || runner.updateCalls != 1 {
		t.Fatalf("blocked update status=%d calls=%d body=%s", blocked.Code, runner.updateCalls, blocked.Body.String())
	}

	if _, err := server.db.Exec(`update runs set status='completed' where id='active'`); err != nil {
		t.Fatalf("complete active run: %v", err)
	}
	runner.updateErr = errors.New("update failed")
	failed := httptest.NewRecorder()
	server.routes().ServeHTTP(failed, httptest.NewRequest(http.MethodPost, "/api/runners/update-runner/agents/claude-code/update", nil))
	if failed.Code != http.StatusInternalServerError || runner.updateCalls != 2 {
		t.Fatalf("failed update status=%d calls=%d body=%s", failed.Code, runner.updateCalls, failed.Body.String())
	}
	var failureResult struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	if err := json.NewDecoder(failed.Body).Decode(&failureResult); err != nil {
		t.Fatalf("decode failed update: %v", err)
	}
	if failureResult.Success || failureResult.Error != "任务执行失败，请查看任务日志后重试。：update failed" {
		t.Fatalf("failure result=%#v", failureResult)
	}
}

func TestCodexUpdateEndpointsUseLocalCodexRunner(t *testing.T) {
	server := newTestServer(t)
	localRunnerID := server.localRunnerID()
	codex := &updateTestRunner{checkAvailable: true, latestVersion: "0.146.0"}
	server.codexRunner = codex
	server.wslRunner = server.codexRunner

	unsupported := httptest.NewRecorder()
	server.routes().ServeHTTP(unsupported, httptest.NewRequest(http.MethodPost, "/api/runners/ssh-example/agents/codex/check-update", nil))
	if unsupported.Code != http.StatusNotFound {
		t.Fatalf("unsupported Codex runner status=%d body=%s", unsupported.Code, unsupported.Body.String())
	}

	check := httptest.NewRecorder()
	server.routes().ServeHTTP(check, httptest.NewRequest(http.MethodPost, "/api/runners/"+localRunnerID+"/agents/codex/check-update", nil))
	if check.Code != http.StatusOK {
		t.Fatalf("check Codex update status=%d body=%s", check.Code, check.Body.String())
	}
	var checkResult struct {
		UpdateAvailable bool   `json:"updateAvailable"`
		CurrentVersion  string `json:"currentVersion"`
		LatestVersion   string `json:"latestVersion"`
	}
	if err := json.NewDecoder(check.Body).Decode(&checkResult); err != nil {
		t.Fatalf("decode Codex check update: %v", err)
	}
	if !checkResult.UpdateAvailable || checkResult.CurrentVersion != "2.1.216" || checkResult.LatestVersion != "0.146.0" {
		t.Fatalf("Codex check result=%#v", checkResult)
	}

	update := httptest.NewRecorder()
	server.routes().ServeHTTP(update, httptest.NewRequest(http.MethodPost, "/api/runners/"+localRunnerID+"/agents/codex/update", nil))
	if update.Code != http.StatusOK || codex.updateCalls != 1 {
		t.Fatalf("update Codex status=%d calls=%d body=%s", update.Code, codex.updateCalls, update.Body.String())
	}
}

func TestCodexUpdateIsIsolatedFromClaudeSessions(t *testing.T) {
	server := newTestServer(t)
	localRunnerID := server.localRunnerID()
	codex := &blockingUpdateRunner{started: make(chan struct{}), release: make(chan struct{})}
	server.codexRunner = codex
	server.wslRunner = server.codexRunner
	server.runner = runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil })
	server.runnerRegistry.register(localRunnerID, server.runner, server.localRunnerMeta())
	server.mu.Lock()
	server.sessions["claude"] = &activeAgentSession{agent: &idleAgentSession{done: make(chan error)}, runnerID: localRunnerID, agentID: "claude-code"}
	server.mu.Unlock()

	update := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		server.routes().ServeHTTP(update, httptest.NewRequest(http.MethodPost, "/api/runners/"+localRunnerID+"/agents/codex/update", nil))
		close(done)
	}()
	select {
	case <-codex.started:
	case <-time.After(time.Second):
		t.Fatal("Codex update was incorrectly blocked by a Claude session")
	}

	status := httptest.NewRecorder()
	server.routes().ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/api/runners", nil))
	var runners []struct {
		ID     string `json:"id"`
		Claude struct {
			Status string `json:"status"`
		} `json:"claude"`
		Codex struct {
			Status string `json:"status"`
		} `json:"codex"`
	}
	if err := json.NewDecoder(status.Body).Decode(&runners); err != nil {
		t.Fatalf("decode runner status: %v", err)
	}
	var local *struct {
		ID     string `json:"id"`
		Claude struct {
			Status string `json:"status"`
		} `json:"claude"`
		Codex struct {
			Status string `json:"status"`
		} `json:"codex"`
	}
	for index := range runners {
		if runners[index].ID == localRunnerID {
			local = &runners[index]
			break
		}
	}
	if local == nil || local.Claude.Status == "updating" || local.Codex.Status != "updating" {
		t.Fatalf("unexpected isolated update status: %#v", runners)
	}

	close(codex.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Codex update did not finish")
	}
	if update.Code != http.StatusOK {
		t.Fatalf("Codex update status=%d body=%s", update.Code, update.Body.String())
	}
}

func TestRunnerUpdatesAreSerializedAcrossAgents(t *testing.T) {
	server := newTestServer(t)
	localRunnerID := server.localRunnerID()
	codex := &blockingUpdateRunner{started: make(chan struct{}), release: make(chan struct{})}
	claude := &updateTestRunner{}
	server.codexRunner = codex
	server.wslRunner = server.codexRunner
	server.runner = claude
	server.runnerRegistry.register(localRunnerID, claude, server.localRunnerMeta())

	codexUpdate := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		server.routes().ServeHTTP(codexUpdate, httptest.NewRequest(http.MethodPost, "/api/runners/"+localRunnerID+"/agents/codex/update", nil))
		close(done)
	}()
	select {
	case <-codex.started:
	case <-time.After(time.Second):
		t.Fatal("Codex update did not start")
	}

	claudeUpdate := httptest.NewRecorder()
	server.routes().ServeHTTP(claudeUpdate, httptest.NewRequest(http.MethodPost, "/api/runners/"+localRunnerID+"/agents/claude-code/update", nil))
	if claudeUpdate.Code != http.StatusConflict || claude.updateCalls != 0 {
		t.Fatalf("Claude update must wait for Codex update: status=%d calls=%d body=%s", claudeUpdate.Code, claude.updateCalls, claudeUpdate.Body.String())
	}

	close(codex.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Codex update did not finish")
	}
	if codexUpdate.Code != http.StatusOK {
		t.Fatalf("Codex update status=%d body=%s", codexUpdate.Code, codexUpdate.Body.String())
	}
}

func TestCodexUpdateSurvivesRequestCancellation(t *testing.T) {
	server := newTestServer(t)
	localRunnerID := server.localRunnerID()
	runner := &requestContextUpdateRunner{started: make(chan struct{}), release: make(chan struct{})}
	server.codexRunner = runner
	server.wslRunner = server.codexRunner
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := httptest.NewRequest(http.MethodPost, "/api/runners/"+localRunnerID+"/agents/codex/update", nil).WithContext(ctx)
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		server.routes().ServeHTTP(response, request)
		close(done)
	}()
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("Codex update did not start")
	}
	cancel()
	select {
	case <-done:
		t.Fatalf("update ended after request cancellation: status=%d body=%s", response.Code, response.Body.String())
	case <-time.After(100 * time.Millisecond):
	}
	close(runner.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Codex update did not finish")
	}
	if response.Code != http.StatusOK {
		t.Fatalf("Codex update status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestSendMessagePersistsUsageFromRunnerLifecycle(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	server.runner = runnerFunc(func(_ context.Context, _ AgentRunRequest, sink AgentRunSink) error {
		sink.Event("system", json.RawMessage(`{"type":"system","subtype":"init","model":"claude-sonnet"}`))
		sink.Event("assistant", json.RawMessage(`{"type":"assistant","message":{"id":"step","model":"claude-sonnet","usage":{"input_tokens":1200},"content":[{"type":"tool_use","id":"tool"}]}}`))
		sink.Event("result", json.RawMessage(`{"type":"result","num_turns":1,"duration_ms":2100,"ttft_ms":500,"total_cost_usd":0.0042,"terminal_reason":"end_turn","usage":{"input_tokens":1200,"output_tokens":200,"cache_read_input_tokens":100,"cache_creation_input_tokens":0},"modelUsage":{"claude-sonnet":{"inputTokens":1200,"outputTokens":200,"cacheReadInputTokens":100,"cacheCreationInputTokens":0,"costUSD":0.0042,"contextWindow":200000}}}`))
		return nil
	})
	server.wslRunner = server.runner

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"检查项目"}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("send message status: %d body=%s", response.Code, response.Body.String())
	}
	waitForConversationIdle(t, server, "conversation")

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation/usage", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("get conversation usage status: %d body=%s", response.Code, response.Body.String())
	}
	var usage ConversationUsageResponse
	if err := json.NewDecoder(response.Body).Decode(&usage); err != nil {
		t.Fatalf("decode conversation usage: %v", err)
	}
	if usage.Session.TaskCount != 1 || usage.Session.AgentTurns != 1 || usage.Context.ContextInputTokens != 1200 || usage.Context.ContextWindow != 200000 || usage.Context.ToolCalls != 1 || !usage.Context.HasResult {
		t.Fatalf("unexpected lifecycle usage: %#v session=%#v", usage.Context, usage.Session)
	}
	var workspacePath string
	if err := server.db.QueryRow(`select workspace_path from runs where conversation_id='conversation'`).Scan(&workspacePath); err != nil {
		t.Fatalf("read run workspace snapshot: %v", err)
	}
	if workspacePath != projectPath {
		t.Fatalf("run workspace path=%q want %q", workspacePath, projectPath)
	}
}

func TestShortcutPreviewAndRunReuseConversationLifecycle(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','demo',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	server.runner = runnerFunc(func(_ context.Context, request AgentRunRequest, _ AgentRunSink) error {
		if !strings.Contains(request.Prompt, "demo") || !strings.Contains(request.Prompt, "报错内容") {
			return fmt.Errorf("unexpected shortcut prompt: %q", request.Prompt)
		}
		return nil
	})
	server.wslRunner = server.runner
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}

	handler := server.routes()
	create := httptest.NewRecorder()
	handler.ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/shortcuts", bytes.NewBufferString(`{"name":"解释错误","description":"","kind":"prompt","template":"检查 ${project.name} 的问题：${error}","scope":"project","defaultAction":"confirm","groupName":"检查","enabled":true,"projectIds":["project"]}`)))
	if create.Code != http.StatusCreated {
		t.Fatalf("create shortcut status: %d body=%s", create.Code, create.Body.String())
	}
	var shortcut Shortcut
	if err := json.NewDecoder(create.Body).Decode(&shortcut); err != nil {
		t.Fatalf("decode shortcut: %v", err)
	}

	preview := httptest.NewRecorder()
	handler.ServeHTTP(preview, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/shortcuts/"+shortcut.ID+"/preview", bytes.NewBufferString(`{"variables":{"error":"报错内容"}}`)))
	if preview.Code != http.StatusOK || !strings.Contains(preview.Body.String(), "demo") || !strings.Contains(preview.Body.String(), `"projectIds":["project"]`) {
		t.Fatalf("preview shortcut status: %d body=%s", preview.Code, preview.Body.String())
	}

	run := httptest.NewRecorder()
	handler.ServeHTTP(run, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/shortcuts/"+shortcut.ID+"/run", bytes.NewBufferString(`{"variables":{"error":"报错内容"},"action":"confirm"}`)))
	if run.Code != http.StatusAccepted {
		t.Fatalf("run shortcut status: %d body=%s", run.Code, run.Body.String())
	}
	waitForConversationIdle(t, server, "conversation")
	var messageCount, runCount int
	var status string
	if err := server.db.QueryRow(`select count(*) from messages where conversation_id='conversation' and role='user'`).Scan(&messageCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if err := server.db.QueryRow(`select count(*),max(status) from shortcut_runs where conversation_id='conversation'`).Scan(&runCount, &status); err != nil {
		t.Fatalf("read shortcut run: %v", err)
	}
	if messageCount != 1 || runCount != 1 || status != "completed" {
		t.Fatalf("unexpected shortcut lifecycle: messages=%d runs=%d status=%q", messageCount, runCount, status)
	}
}

func TestShortcutValidationVisibilityAndCORS(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	handler := server.routes()

	preflight := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodOptions, "/api/shortcuts/example", nil)
	request.Header.Set("Origin", "http://127.0.0.1:5173")
	request.Header.Set("Access-Control-Request-Method", http.MethodPut)
	handler.ServeHTTP(preflight, request)
	if preflight.Code != http.StatusNoContent || preflight.Header().Get("Access-Control-Allow-Methods") != "GET, POST, PUT, PATCH, DELETE, OPTIONS" {
		t.Fatalf("unexpected preflight response: status=%d methods=%q", preflight.Code, preflight.Header().Get("Access-Control-Allow-Methods"))
	}

	invalid := httptest.NewRecorder()
	handler.ServeHTTP(invalid, httptest.NewRequest(http.MethodPost, "/api/shortcuts", bytes.NewBufferString(`{"name":"无绑定","kind":"prompt","template":"检查","scope":"project","defaultAction":"fill","projectIds":["", "  "]}`)))
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("empty project bindings status: %d body=%s", invalid.Code, invalid.Body.String())
	}

	create := httptest.NewRecorder()
	handler.ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/shortcuts", bytes.NewBufferString(`{"name":"已停用","kind":"prompt","template":"检查","scope":"local","defaultAction":"fill","enabled":false}`)))
	if create.Code != http.StatusCreated {
		t.Fatalf("create disabled shortcut status: %d body=%s", create.Code, create.Body.String())
	}
	visible := httptest.NewRecorder()
	handler.ServeHTTP(visible, httptest.NewRequest(http.MethodGet, "/api/projects/project/shortcuts", nil))
	if visible.Code != http.StatusOK || visible.Body.String() != "[]\n" {
		t.Fatalf("disabled shortcut must stay hidden: status=%d body=%s", visible.Code, visible.Body.String())
	}
	managed := httptest.NewRecorder()
	handler.ServeHTTP(managed, httptest.NewRequest(http.MethodGet, "/api/projects/project/shortcuts?includeDisabled=true", nil))
	if managed.Code != http.StatusOK || !strings.Contains(managed.Body.String(), "已停用") {
		t.Fatalf("disabled shortcut missing from management list: status=%d body=%s", managed.Code, managed.Body.String())
	}
}

func TestClaudeUpdateBlocksConcurrentUpdatesAndNewClaudeRuns(t *testing.T) {
	server := newTestServer(t)
	runner := &blockingUpdateRunner{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	server.runner = runner
	server.runnerRegistry.register("wsl-local", runner, server.wslLocalMeta())

	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_runtime_id,status,claude_initialized,is_current,created_at) values ('conversation','project','session','wsl-local','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	idle := &idleAgentSession{done: make(chan error)}
	server.mu.Lock()
	server.sessions["conversation"] = &activeAgentSession{agent: idle, runnerID: "wsl-local"}
	server.mu.Unlock()
	idleSessionUpdate := httptest.NewRecorder()
	server.routes().ServeHTTP(idleSessionUpdate, httptest.NewRequest(http.MethodPost, "/api/runners/wsl-local/agents/claude-code/update", nil))
	if idleSessionUpdate.Code != http.StatusConflict {
		t.Fatalf("update with idle session status=%d body=%s", idleSessionUpdate.Code, idleSessionUpdate.Body.String())
	}
	server.mu.Lock()
	delete(server.sessions, "conversation")
	server.mu.Unlock()

	update := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		server.routes().ServeHTTP(update, httptest.NewRequest(http.MethodPost, "/api/runners/wsl-local/agents/claude-code/update", nil))
		close(done)
	}()
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("update did not start")
	}

	secondUpdate := httptest.NewRecorder()
	server.routes().ServeHTTP(secondUpdate, httptest.NewRequest(http.MethodPost, "/api/runners/wsl-local/agents/claude-code/update", nil))
	if secondUpdate.Code != http.StatusConflict {
		t.Fatalf("second update status=%d body=%s", secondUpdate.Code, secondUpdate.Body.String())
	}

	message := httptest.NewRecorder()
	server.routes().ServeHTTP(message, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", strings.NewReader(`{"content":"检查更新锁"}`)))
	if message.Code != http.StatusConflict {
		t.Fatalf("message during update status=%d body=%s", message.Code, message.Body.String())
	}
	var runCount int
	if err := server.db.QueryRow(`select count(*) from runs where conversation_id='conversation'`).Scan(&runCount); err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if runCount != 0 {
		t.Fatalf("run admitted during update: %d", runCount)
	}

	close(runner.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("update did not finish")
	}
	if update.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", update.Code, update.Body.String())
	}
}

func TestClaudeUpdateDoesNotDeadlockWithMessageAdmission(t *testing.T) {
	server := newTestServer(t)
	runner := &admissionBlockingRunner{readyStarted: make(chan struct{}), releaseReady: make(chan struct{})}
	server.runner = runner
	server.wslRunner = server.runner
	server.runnerRegistry.register("wsl-local", runner, server.wslLocalMeta())
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_runtime_id,status,claude_initialized,is_current,created_at) values ('conversation','project','session','wsl-local','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}

	messageDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", strings.NewReader(`{"content":"并发准入"}`)))
		messageDone <- response
	}()
	select {
	case <-runner.readyStarted:
	case <-time.After(time.Second):
		t.Fatal("message admission did not reach readiness check")
	}

	updateDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/runners/wsl-local/agents/claude-code/update", nil))
		updateDone <- response
	}()
	close(runner.releaseReady)
	select {
	case response := <-messageDone:
		if response.Code != http.StatusAccepted {
			t.Fatalf("message status=%d body=%s", response.Code, response.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("message admission deadlocked")
	}
	select {
	case response := <-updateDone:
		if response.Code != http.StatusConflict {
			t.Fatalf("update status=%d body=%s", response.Code, response.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("update deadlocked")
	}
}

func TestShortcutDefaultsPreserveProjectBindingsAndWrapCommands(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	for _, id := range []string{"project-one", "project-two"} {
		if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,'wsl-local','main',1,?)`, id, id, t.TempDir(), now); err != nil {
			t.Fatalf("insert project %s: %v", id, err)
		}
	}
	handler := server.routes()
	create := httptest.NewRecorder()
	handler.ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/shortcuts", bytes.NewBufferString(`{"name":"测试","kind":"prompt","template":"检查","scope":"project","defaultAction":"fill","projectIds":["project-one","project-two"]}`)))
	if create.Code != http.StatusCreated {
		t.Fatalf("create shortcut status: %d body=%s", create.Code, create.Body.String())
	}
	var shortcut Shortcut
	if err := json.NewDecoder(create.Body).Decode(&shortcut); err != nil {
		t.Fatalf("decode shortcut: %v", err)
	}
	if !shortcut.Enabled || len(shortcut.ProjectIDs) != 2 {
		t.Fatalf("unexpected shortcut defaults: %#v", shortcut)
	}
	listed := httptest.NewRecorder()
	handler.ServeHTTP(listed, httptest.NewRequest(http.MethodGet, "/api/projects/project-one/shortcuts", nil))
	var shortcuts []Shortcut
	if err := json.NewDecoder(listed.Body).Decode(&shortcuts); err != nil || len(shortcuts) != 1 || len(shortcuts[0].ProjectIDs) != 2 {
		t.Fatalf("project bindings were not returned: err=%v items=%#v", err, shortcuts)
	}
	update := httptest.NewRecorder()
	handler.ServeHTTP(update, httptest.NewRequest(http.MethodPatch, "/api/shortcuts/"+shortcut.ID, bytes.NewBufferString(`{"name":"测试更新","kind":"prompt","template":"检查","scope":"project","defaultAction":"fill","projectIds":["project-one","project-two"]}`)))
	if update.Code != http.StatusOK {
		t.Fatalf("update shortcut status: %d body=%s", update.Code, update.Body.String())
	}
	var updated Shortcut
	if err := json.NewDecoder(update.Body).Decode(&updated); err != nil || !updated.CreatedAt.Equal(shortcut.CreatedAt) {
		t.Fatalf("update changed shortcut creation time: updated=%#v err=%v", updated, err)
	}
	var projectCount int
	if err := server.db.QueryRow(`select count(*) from shortcut_projects where shortcut_id=?`, shortcut.ID).Scan(&projectCount); err != nil || projectCount != 2 {
		t.Fatalf("project bindings changed after update: count=%d err=%v", projectCount, err)
	}
	command := Shortcut{Kind: "command_request", Template: "pnpm test", DefaultAction: "confirm"}
	content, err := renderShortcut(command, Conversation{}, Project{}, nil)
	if err != nil || !strings.Contains(content, "pnpm test") {
		t.Fatalf("command shortcut render failed: content=%q err=%v", content, err)
	}
	slash := Shortcut{Kind: "command_request", Template: "/clear", DefaultAction: "confirm"}
	slashContent, err := renderShortcut(slash, Conversation{}, Project{}, nil)
	if err != nil || !strings.Contains(slashContent, "/clear") {
		t.Fatalf("slash command shortcut render failed: content=%q err=%v", slashContent, err)
	}
}

func TestReorderShortcuts(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','Project','project-path','wsl-local','main',1,?)`, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	// 插入三个提示词 + 两个命令，用于验证 kind 内重排与跨 kind 隔离。
	for i, entry := range []struct {
		id, kind string
	}{
		{"p-a", "prompt"}, {"p-b", "prompt"}, {"p-c", "prompt"},
		{"c-a", "command_request"}, {"c-b", "command_request"},
	} {
		if _, err := server.db.Exec(`insert into shortcuts (id,name,description,kind,template,scope,default_action,group_name,pinned,enabled,sort_order,created_at,updated_at) values (?,?,?,?,?,'local','run','',1,1,?,?,?)`, entry.id, entry.id, "", entry.kind, entry.kind, i, now, now); err != nil {
			t.Fatalf("insert shortcut %s: %v", entry.id, err)
		}
	}
	// 让 p-c 停用，验证自由排序下停用项也能被重排。
	if _, err := server.db.Exec(`update shortcuts set enabled=0 where id='p-c'`); err != nil {
		t.Fatalf("disable p-c: %v", err)
	}

	handler := server.routes()
	payload := `{"kind":"prompt","orderedIds":["p-c","p-a","p-b"]}`
	reorder := httptest.NewRecorder()
	handler.ServeHTTP(reorder, httptest.NewRequest(http.MethodPut, "/api/projects/project/shortcuts/reorder", bytes.NewBufferString(payload)))
	if reorder.Code != http.StatusOK {
		t.Fatalf("reorder prompt status: %d body=%s", reorder.Code, reorder.Body.String())
	}
	// 验证 sort_order 已按提交顺序重新编号。
	for index, id := range []string{"p-c", "p-a", "p-b"} {
		var order int
		if err := server.db.QueryRow(`select sort_order from shortcuts where id=?`, id).Scan(&order); err != nil {
			t.Fatalf("read sort_order for %s: %v", id, err)
		}
		if order != index {
			t.Fatalf("sort_order for %s: want %d got %d", id, index, order)
		}
	}
	// list 应返回新顺序（含停用项，因 includeDisabled=true），且 p-c 在前。
	listed := httptest.NewRecorder()
	handler.ServeHTTP(listed, httptest.NewRequest(http.MethodGet, "/api/projects/project/shortcuts?includeDisabled=true", nil))
	var shortcuts []Shortcut
	if err := json.NewDecoder(listed.Body).Decode(&shortcuts); err != nil {
		t.Fatalf("decode listed shortcuts: %v", err)
	}
	promptIDs := []string{}
	for _, sc := range shortcuts {
		if sc.Kind == "prompt" {
			promptIDs = append(promptIDs, sc.ID)
		}
	}
	if strings.Join(promptIDs, ",") != "p-c,p-a,p-b" {
		t.Fatalf("listed prompt order: want p-c,p-a,p-b got %s", strings.Join(promptIDs, ","))
	}
	// 命令种类不受 prompt 重排影响，仍保持各自原 sort_order（c-a=3, c-b=4）不变。
	for _, wanted := range []struct {
		id   string
		from int
	}{
		{"c-a", 3}, {"c-b", 4},
	} {
		var commandOrder int
		if err := server.db.QueryRow(`select sort_order from shortcuts where id=?`, wanted.id).Scan(&commandOrder); err != nil || commandOrder != wanted.from {
			t.Fatalf("command %s sort_order altered by prompt reorder: want %d got %d err=%v", wanted.id, wanted.from, commandOrder, err)
		}
	}
}

func TestReorderShortcutsRejectsInvalidInput(t *testing.T) {
	server := newTestServer(t)
	// 无项目时 reorder 也要求 orderedIds 与可见集一致，用于校验 400 分支。
	cases := []string{
		`{"kind":"unknown","orderedIds":["x"]}`,    // 非法 kind
		`{"kind":"prompt","orderedIds":[]}`,        // 空数组
		`{"orderedIds":["x"]}`,                     // 缺 kind
		`{"kind":"prompt"}`,                        // 缺 orderedIds（为空）
		`{"kind":"prompt","orderedIds":["x","y"]}`, // 含不可见 id
	}
	for _, payload := range cases {
		rec := httptest.NewRecorder()
		handler := server.routes()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/projects/project/shortcuts/reorder", bytes.NewBufferString(payload)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("reorder %s: want 400 got %d body=%s", payload, rec.Code, rec.Body.String())
		}
	}
}

// 项目级快捷方式只在绑定它的项目内可见：项目 A 的 reorder 不能写入绑定到项目 B 的
// 项目级项（服务端应拒绝未知 id），而 local 全局项在所有项目可见、可被任一项目重排。
func TestReorderShortcutsScopeIsolation(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	for _, id := range []string{"project-a", "project-b"} {
		if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,'wsl-local','main',1,?)`, id, id, id+"-path", now); err != nil {
			t.Fatalf("insert project %s: %v", id, err)
		}
	}
	type row struct {
		id, kind, scope string
		projectID       string // 空表示 local
	}
	rows := []row{
		{"pa-1", "prompt", "project", "project-a"},
		{"bonly", "prompt", "project", "project-b"},
		{"pa-2", "command_request", "project", "project-a"},
	}
	for _, r := range rows {
		if _, err := server.db.Exec(`insert into shortcuts (id,name,description,kind,template,scope,default_action,group_name,pinned,enabled,sort_order,created_at,updated_at) values (?,?,?,?,?,'project','run','',1,1,?,?,?)`, r.id, r.id, "", r.kind, r.kind+"-tpl", len(rows), now, now); err != nil {
			t.Fatalf("insert shortcut %s: %v", r.id, err)
		}
		if _, err := server.db.Exec(`insert into shortcut_projects (shortcut_id,project_id) values (?,?)`, r.id, r.projectID); err != nil {
			t.Fatalf("bind shortcut %s: %v", r.id, err)
		}
	}
	handler := server.routes()
	// 项目 A 同时提交 pa-1（自己的）和 bonly（项目 B 的）→ 必须 400，不能越权改动 B 的项。
	payload := `{"kind":"prompt","orderedIds":["pa-1","bonly"]}`
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/projects/project-a/shortcuts/reorder", bytes.NewBufferString(payload)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("reorder across projects: want 400 got %d body=%s", rec.Code, rec.Body.String())
	}
	// 项目 A 按 kind=prompt 可见集只有 pa-1，正确重排应只含 pa-1。
	ok := httptest.NewRecorder()
	handler.ServeHTTP(ok, httptest.NewRequest(http.MethodPut, "/api/projects/project-a/shortcuts/reorder", bytes.NewBufferString(`{"kind":"prompt","orderedIds":["pa-1"]}`)))
	if ok.Code != http.StatusOK {
		t.Fatalf("reorder own prompt: want 200 got %d body=%s", ok.Code, ok.Body.String())
	}
	// 越权请求不得改动 bonly 的 sort_order。
	var bOrder int
	if err := server.db.QueryRow(`select sort_order from shortcuts where id='bonly'`).Scan(&bOrder); err != nil || bOrder != len(rows) {
		t.Fatalf("project B shortcut sort_order altered: order=%d err=%v", bOrder, err)
	}
	// 未被提交的项目项 pa-2（command），其 sort_order 也不得被改。
	var cOrder int
	if err := server.db.QueryRow(`select sort_order from shortcuts where id='pa-2'`).Scan(&cOrder); err != nil || cOrder != len(rows) {
		t.Fatalf("untouched command sort_order altered: order=%d err=%v", cOrder, err)
	}
}

func TestDefaultShortcutsSeedOnceAndDoNotReappearAfterDeletion(t *testing.T) {
	server := newTestServer(t)
	handler := server.routes()
	if _, _, err := server.ensureDefaultShortcuts(context.Background()); err != nil {
		t.Fatalf("initialize default shortcuts: %v", err)
	}
	var count int
	if err := server.db.QueryRow(`select count(*) from shortcuts`).Scan(&count); err != nil || count != 6 {
		t.Fatalf("default shortcut count: count=%d err=%v", count, err)
	}
	if _, err := server.db.Exec(`delete from shortcuts`); err != nil {
		t.Fatalf("delete default shortcuts: %v", err)
	}
	if _, _, err := server.ensureDefaultShortcuts(context.Background()); err != nil {
		t.Fatalf("repeat startup initialization: %v", err)
	}

	second := httptest.NewRecorder()
	handler.ServeHTTP(second, httptest.NewRequest(http.MethodPost, "/api/shortcuts/defaults", nil))
	if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), `"seeded":false`) || !strings.Contains(second.Body.String(), `"created":0`) {
		t.Fatalf("repeat shortcut seed response: status=%d body=%s", second.Code, second.Body.String())
	}
	if err := server.db.QueryRow(`select count(*) from shortcuts`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("deleted default shortcuts reappeared: count=%d err=%v", count, err)
	}
}

func TestDeleteProjectRemovesProjectAndCascades(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('delete-me','Delete Me',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	// Create a conversation so we can verify cascading deletion.
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values ('conv','delete-me','sess','idle','approval_required','Test',?,0,1,?)`, now, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	// Create a shortcut bound to this project.
	if _, err := server.db.Exec(`insert into shortcuts (id,name,description,kind,template,scope,default_action,group_name,pinned,enabled,sort_order,created_at,updated_at) values ('sc','Test','','prompt','test','project','run','',0,1,0,?,?)`, now, now); err != nil {
		t.Fatalf("insert shortcut: %v", err)
	}
	if _, err := server.db.Exec(`insert into shortcut_projects (shortcut_id,project_id) values ('sc','delete-me')`); err != nil {
		t.Fatalf("bind shortcut to project: %v", err)
	}
	// Notifications have no FK to projects, so they must be purged explicitly;
	// entries for other projects must survive.
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('other-project','Other',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert other project: %v", err)
	}
	if _, err := server.db.Exec(`insert into notifications (id,type,project_id,title,body,action_url,created_at) values ('notif-deleted','task.done','delete-me','任务已完成','正文','/projects/delete-me/conversations',?)`, now); err != nil {
		t.Fatalf("insert notification for deleted project: %v", err)
	}
	if _, err := server.db.Exec(`insert into notifications (id,type,project_id,title,body,action_url,created_at) values ('notif-kept','task.done','other-project','任务已完成','正文','/projects/other-project/conversations',?)`, now); err != nil {
		t.Fatalf("insert notification for other project: %v", err)
	}

	handler := server.routes()
	req := httptest.NewRequest(http.MethodDelete, "/api/projects/delete-me", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete project status: want 204 got %d body=%s", rec.Code, rec.Body.String())
	}

	// Project should be gone.
	var remain int
	if err := server.db.QueryRow(`select count(*) from projects where id='delete-me'`).Scan(&remain); err != nil {
		t.Fatalf("count projects after delete: %v", err)
	}
	if remain != 0 {
		t.Fatalf("project still exists after deletion: count=%d", remain)
	}
	// Conversations should cascade.
	if err := server.db.QueryRow(`select count(*) from conversations where id='conv'`).Scan(&remain); err != nil {
		t.Fatalf("count conversations after delete: %v", err)
	}
	if remain != 0 {
		t.Fatalf("conversation still exists after project deletion: count=%d", remain)
	}
	// shortcut_projects binding should cascade (via project_id FK).
	if err := server.db.QueryRow(`select count(*) from shortcut_projects where project_id='delete-me'`).Scan(&remain); err != nil {
		t.Fatalf("count shortcut_projects after delete: %v", err)
	}
	if remain != 0 {
		t.Fatalf("shortcut_projects binding still exists: count=%d", remain)
	}
	// The shortcut itself should survive (it is not owned by the project).
	if err := server.db.QueryRow(`select count(*) from shortcuts where id='sc'`).Scan(&remain); err != nil {
		t.Fatalf("count shortcuts after delete: %v", err)
	}
	if remain != 1 {
		t.Fatalf("shortcut unexpectedly deleted: count=%d", remain)
	}
	// Notifications belonging to the deleted project are gone...
	if err := server.db.QueryRow(`select count(*) from notifications where project_id='delete-me'`).Scan(&remain); err != nil {
		t.Fatalf("count notifications after delete: %v", err)
	}
	if remain != 0 {
		t.Fatalf("notifications for deleted project still exist: count=%d", remain)
	}
	// ...while other projects' notifications are untouched.
	if err := server.db.QueryRow(`select count(*) from notifications where project_id='other-project'`).Scan(&remain); err != nil {
		t.Fatalf("count other project notifications after delete: %v", err)
	}
	if remain != 1 {
		t.Fatalf("unrelated notification unexpectedly deleted: count=%d", remain)
	}
}

func TestDeleteConversationRemovesTaskRunHistory(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','Project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values ('conversation','project','session','idle','approval_required','History',?,0,1,?)`, now, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into tasks (id,project_id,title,last_task_run_id,created_at,updated_at) values ('task','project','Task','task-run',?,?)`, now, now); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at) values ('task-run','task','conversation',NULL,1,'completed','prompt','', '',?)`, now); err != nil {
		t.Fatalf("insert task run: %v", err)
	}
	// 指向会话的通知会变成死链；定时任务通知的目标是定时任务页，应保留
	// （新行看 scheduled_task_id，修复前的旧行只有 action_url）。
	for _, item := range []struct{ id, scheduledTaskID, actionURL string }{
		{id: "notif-conversation", actionURL: "/projects/project/conversations/conversation"},
		{id: "notif-scheduled", scheduledTaskID: "scheduled-task", actionURL: "/projects/project/tasks/schedules/scheduled-task"},
		{id: "notif-legacy-scheduled", actionURL: "/projects/project/tasks/schedules/legacy-task"},
	} {
		if _, err := server.db.Exec(`insert into notifications (id,type,project_id,conversation_id,scheduled_task_id,title,body,action_url,created_at) values (?,?,?,?,?,?,?,?,?)`,
			item.id, "task.done", "project", "conversation", item.scheduledTaskID, "标题", "正文", item.actionURL, now); err != nil {
			t.Fatalf("insert notification %s: %v", item.id, err)
		}
	}

	rec := httptest.NewRecorder()
	server.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/conversations/conversation", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete conversation status: want 204 got %d body=%s", rec.Code, rec.Body.String())
	}
	var count int
	var conversationID sql.NullString
	if err := server.db.QueryRow(`select conversation_id from task_runs where id='task-run'`).Scan(&conversationID); err != nil {
		t.Fatalf("load task run: %v", err)
	}
	if conversationID.Valid {
		t.Fatalf("task run conversation reference was not cleared: %q", conversationID.String)
	}
	var lastRunID sql.NullString
	if err := server.db.QueryRow(`select last_task_run_id from tasks where id='task'`).Scan(&lastRunID); err != nil {
		t.Fatalf("load task last run: %v", err)
	}
	if !lastRunID.Valid || lastRunID.String != "task-run" {
		t.Fatalf("task last run pointer was not preserved: %#v", lastRunID)
	}
	if err := server.db.QueryRow(`select count(*) from tasks where id='task'`).Scan(&count); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	if count != 1 {
		t.Fatalf("task unexpectedly deleted with conversation: %d", count)
	}
	runs := httptest.NewRecorder()
	server.routes().ServeHTTP(runs, httptest.NewRequest(http.MethodGet, "/api/tasks/task/runs", nil))
	if runs.Code != http.StatusOK {
		t.Fatalf("list task runs after conversation deletion: %d body=%s", runs.Code, runs.Body.String())
	}
	// 目标会话已删 → 通知清掉；目标仍是定时任务的通知保留（含没有 scheduled_task_id 的旧行）。
	if err := server.db.QueryRow(`select count(*) from notifications where id='notif-conversation'`).Scan(&count); err != nil {
		t.Fatalf("count conversation notification: %v", err)
	}
	if count != 0 {
		t.Fatalf("notification targeting the deleted conversation still exists: count=%d", count)
	}
	if err := server.db.QueryRow(`select count(*) from notifications where id in ('notif-scheduled','notif-legacy-scheduled')`).Scan(&count); err != nil {
		t.Fatalf("count scheduled notifications: %v", err)
	}
	if count != 2 {
		t.Fatalf("scheduled-task notifications were removed with their conversation: count=%d", count)
	}
}

func TestMigrateTaskRunConversationReference(t *testing.T) {
	server := newTestServer(t)
	if _, err := server.db.Exec(`pragma foreign_keys=off`); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	if _, err := server.db.Exec(`drop table task_runs; create table task_runs (
		id text primary key,
		task_id text not null references tasks(id) on delete cascade,
		conversation_id text not null references conversations(id) on delete restrict,
		run_id text unique references runs(id) on delete set null,
		sequence integer not null,
		status text not null,
		prompt_snapshot text not null,
		acceptance_snapshot text not null,
		failure_reason text not null default '',
		created_at datetime not null,
		started_at datetime,
		finished_at datetime
	);`); err != nil {
		t.Fatalf("create legacy task_runs: %v", err)
	}
	if _, err := server.db.Exec(`pragma foreign_keys=on`); err != nil {
		t.Fatalf("restore foreign keys: %v", err)
	}
	if err := server.migrateTaskRunConversationReference(context.Background()); err != nil {
		t.Fatalf("migrate task_runs: %v", err)
	}

	var notNull int
	if err := server.db.QueryRow(`select "notnull" from pragma_table_info('task_runs') where name='conversation_id'`).Scan(&notNull); err != nil {
		t.Fatalf("inspect migrated task_runs: %v", err)
	}
	if notNull != 0 {
		t.Fatal("conversation_id is still non-null after migration")
	}
	var onDelete string
	if err := server.db.QueryRow(`select on_delete from pragma_foreign_key_list('task_runs') where "from"='conversation_id'`).Scan(&onDelete); err != nil {
		t.Fatalf("inspect migrated foreign key: %v", err)
	}
	if !strings.EqualFold(onDelete, "SET NULL") {
		t.Fatalf("conversation foreign key action = %q, want SET NULL", onDelete)
	}
}

func TestDeleteProjectStopsActiveAgentRun(t *testing.T) {
	server := newTestServer(t)
	started := make(chan struct{})
	stopped := make(chan struct{})
	var once sync.Once
	server.runner = runnerFunc(func(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
		once.Do(func() { close(started) })
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	})
	server.wslRunner = server.runner
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_runtime_id,status,claude_initialized,is_current,created_at) values ('conversation','project','session','wsl-local','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	message := httptest.NewRecorder()
	server.routes().ServeHTTP(message, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", strings.NewReader(`{"content":"删除时停止"}`)))
	if message.Code != http.StatusAccepted {
		t.Fatalf("send message: %d body=%s", message.Code, message.Body.String())
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("agent did not start")
	}

	deleted := httptest.NewRecorder()
	server.routes().ServeHTTP(deleted, httptest.NewRequest(http.MethodDelete, "/api/projects/project", nil))
	if deleted.Code != http.StatusNoContent {
		t.Fatalf("delete project: %d body=%s", deleted.Code, deleted.Body.String())
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("delete project did not stop the active agent")
	}
	var remaining int
	if err := server.db.QueryRow(`select count(*) from projects where id='project'`).Scan(&remaining); err != nil {
		t.Fatalf("count projects: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("project remains after delete: %d", remaining)
	}
}

func TestClaudeSessionForceTerminatesStoppedProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test fixture uses a POSIX shell")
	}
	path := filepath.Join(t.TempDir(), "stubborn-claude")
	if err := os.WriteFile(path, []byte("#!/bin/sh\ntrap '' TERM\nwhile :; do sleep 1; done\n"), 0o755); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	runner := &claudeCLIRunner{config: Config{ClaudePath: path}}
	session, err := runner.StartSession(context.Background(), AgentSessionRequest{ProjectPath: t.TempDir(), PermissionMode: "full_control"})
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	session.Stop()
	select {
	case err := <-session.Done():
		if err == nil {
			t.Fatal("stopped Claude session unexpectedly succeeded")
		}
	case <-time.After(7 * time.Second):
		t.Fatal("stopped Claude session was not force terminated")
	}
}

func TestDeleteProjectNotFound(t *testing.T) {
	server := newTestServer(t)
	handler := server.routes()
	req := httptest.NewRequest(http.MethodDelete, "/api/projects/nonexistent", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete nonexistent project: want 404 got %d", rec.Code)
	}
}

func TestEnsureShortcutProjectIDHandlesMissingTable(t *testing.T) {
	server := newTestServer(t)
	// Drop the table created during migration to simulate a database that
	// never had shortcut_projects.
	if _, err := server.db.Exec(`drop table if exists shortcut_projects`); err != nil {
		t.Fatalf("drop shortcut_projects: %v", err)
	}
	// ensureShortcutProjectID should recreate it without error.
	if err := server.ensureShortcutProjectID(context.Background()); err != nil {
		t.Fatalf("ensureShortcutProjectID after drop: %v", err)
	}
	// Verify the table exists and has project_id.
	var count int
	if err := server.db.QueryRow(`select count(*) from pragma_table_info('shortcut_projects') where name='project_id'`).Scan(&count); err != nil {
		t.Fatalf("verify project_id column: %v", err)
	}
	if count != 1 {
		t.Fatalf("shortcut_projects missing project_id column after ensure")
	}
}

func TestEnsureShortcutProjectIDHandlesMissingColumn(t *testing.T) {
	server := newTestServer(t)
	// Create shortcut_projects without project_id to simulate an old schema.
	if _, err := server.db.Exec(`drop table if exists shortcut_projects`); err != nil {
		t.Fatalf("drop shortcut_projects: %v", err)
	}
	if _, err := server.db.Exec(`create table shortcut_projects (shortcut_id text not null, primary key (shortcut_id))`); err != nil {
		t.Fatalf("create malformed shortcut_projects: %v", err)
	}
	// ensureShortcutProjectID should detect the missing column and rebuild.
	if err := server.ensureShortcutProjectID(context.Background()); err != nil {
		t.Fatalf("ensureShortcutProjectID with missing column: %v", err)
	}
	// Verify the rebuilt table has project_id.
	var count int
	if err := server.db.QueryRow(`select count(*) from pragma_table_info('shortcut_projects') where name='project_id'`).Scan(&count); err != nil {
		t.Fatalf("verify project_id column: %v", err)
	}
	if count != 1 {
		t.Fatalf("rebuilt shortcut_projects still missing project_id column")
	}
}

func TestConversationPermissionModeLifecycle(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	handler := server.routes()
	request := httptest.NewRequest(http.MethodPost, "/api/projects/project/conversations", bytes.NewBufferString(`{"permissionMode":"full_control"}`))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("create conversation status: %d body=%s", response.Code, response.Body.String())
	}
	var conversation Conversation
	if err := json.NewDecoder(response.Body).Decode(&conversation); err != nil {
		t.Fatalf("decode conversation: %v", err)
	}
	if conversation.PermissionMode != "full_control" {
		t.Fatalf("unexpected created mode: %q", conversation.PermissionMode)
	}

	request = httptest.NewRequest(http.MethodPost, "/api/conversations/"+conversation.ID+"/permission-mode", bytes.NewBufferString(`{"permissionMode":"approval_required"}`))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("switch permission mode status: %d body=%s", response.Code, response.Body.String())
	}
	if err := json.NewDecoder(response.Body).Decode(&conversation); err != nil {
		t.Fatalf("decode switched conversation: %v", err)
	}
	if conversation.PermissionMode != "approval_required" || conversation.ExecutionPolicy != "approval_required" {
		t.Fatalf("unexpected switched conversation: %#v", conversation)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,is_current,created_at) values ('historic','project','historic-session','claude-code','historic-session','wsl-local','approval_required','idle','approval_required',0,?)`, now); err != nil {
		t.Fatalf("insert historic conversation: %v", err)
	}
	request = httptest.NewRequest(http.MethodPost, "/api/conversations/historic/permission-mode", bytes.NewBufferString(`{"permissionMode":"full_control"}`))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("historic switch status: %d body=%s", response.Code, response.Body.String())
	}
	var historicMode string
	if err := server.db.QueryRow(`select permission_mode from conversations where id='historic'`).Scan(&historicMode); err != nil {
		t.Fatalf("read historic permission mode: %v", err)
	}
	if historicMode != "full_control" {
		t.Fatalf("historic permission mode changed: %q", historicMode)
	}
	if _, err := server.db.Exec(`update conversations set status='running' where id=?`, conversation.ID); err != nil {
		t.Fatalf("mark conversation running: %v", err)
	}
	request = httptest.NewRequest(http.MethodPost, "/api/conversations/"+conversation.ID+"/permission-mode", bytes.NewBufferString(`{"permissionMode":"full_control"}`))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("running switch status: %d body=%s", response.Code, response.Body.String())
	}
}

func TestConversationHistoryListsSummariesAndActivatesPriorSession(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	conversations := []struct {
		id       string
		title    string
		current  bool
		activity time.Time
		preview  string
	}{
		{id: "older", title: "旧会话", current: false, activity: now.Add(-2 * time.Hour), preview: "旧会话最后回复"},
		{id: "recent", title: "最近的修复", current: false, activity: now.Add(-time.Hour), preview: "最近会话最后回复"},
		{id: "current", title: "当前会话", current: true, activity: now, preview: "当前会话最后回复"},
	}
	for _, item := range conversations {
		if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values (?,?,?,?,?,?,?,?,?,?)`, item.id, "project", fmt.Sprintf("00000000-0000-4000-8000-%012d", len(item.id)), "idle", "approval_required", item.title, item.activity, 1, item.current, now.Add(-3*time.Hour)); err != nil {
			t.Fatalf("insert conversation %q: %v", item.id, err)
		}
		if _, err := server.db.Exec(`insert into messages (id,conversation_id,role,content,created_at) values (?,?,?,?,?)`, "message-"+item.id, item.id, "assistant", item.preview, item.activity); err != nil {
			t.Fatalf("insert preview %q: %v", item.id, err)
		}
	}
	if _, err := server.db.Exec(`insert into messages (id,conversation_id,role,content,parent_tool_use_id,created_at) values ('child-preview','current','assistant','不应出现在会话预览中的子代理日志','agent-call',?)`, now.Add(time.Minute)); err != nil {
		t.Fatalf("insert child preview: %v", err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/project/conversations", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list conversation history status: %d body=%s", response.Code, response.Body.String())
	}
	var history conversationListPage
	if err := json.NewDecoder(response.Body).Decode(&history); err != nil {
		t.Fatalf("decode conversation history: %v", err)
	}
	if history.NextCursor != "" || len(history.Items) != 3 || history.Items[0].ID != "current" || history.Items[0].Preview != "当前会话最后回复" || history.Items[1].ID != "recent" || history.Items[1].Preview != "最近会话最后回复" {
		t.Fatalf("unexpected conversation history: %#v", history)
	}

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/recent/activate", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("activate prior conversation status: %d body=%s", response.Code, response.Body.String())
	}
	var activated Conversation
	if err := json.NewDecoder(response.Body).Decode(&activated); err != nil {
		t.Fatalf("decode activated conversation: %v", err)
	}
	if !activated.IsCurrent || activated.ID != "recent" {
		t.Fatalf("unexpected activated conversation: %#v", activated)
	}
	var currentID string
	if err := server.db.QueryRow(`select id from conversations where project_id='project' and is_current=1`).Scan(&currentID); err != nil {
		t.Fatalf("read current conversation: %v", err)
	}
	if currentID != "recent" {
		t.Fatalf("unexpected current conversation: %q", currentID)
	}

	if _, err := server.db.Exec(`update conversations set status='running' where id='recent'`); err != nil {
		t.Fatalf("mark active conversation running: %v", err)
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/older/activate", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("activate while active conversation is running status: %d body=%s", response.Code, response.Body.String())
	}
}

func TestNewConversationDoesNotRequireStoppingAnotherConversation(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,is_current,created_at) values ('running','project','running-session','claude-code','running-session','wsl-local','approval_required','running','approval_required',1,?)`, now); err != nil {
		t.Fatalf("insert running conversation: %v", err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/project/conversations?new=true", bytes.NewBufferString(`{"agentId":"claude-code","permissionMode":"approval_required"}`)))
	if response.Code != http.StatusCreated {
		t.Fatalf("create alongside running conversation status: %d body=%s", response.Code, response.Body.String())
	}
	var created Conversation
	if err := json.NewDecoder(response.Body).Decode(&created); err != nil {
		t.Fatalf("decode created conversation: %v", err)
	}
	if created.ID == "running" || !created.IsCurrent {
		t.Fatalf("unexpected created conversation: %#v", created)
	}
	var oldStatus string
	if err := server.db.QueryRow(`select status from conversations where id='running'`).Scan(&oldStatus); err != nil {
		t.Fatalf("read running conversation: %v", err)
	}
	if oldStatus != "running" {
		t.Fatalf("new conversation altered background run status: %q", oldStatus)
	}

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/running/activate", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("open running conversation status: %d body=%s", response.Code, response.Body.String())
	}
}

func TestConversationHistoryPaginatesAndSearchesMessageContent(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	for index := 0; index < 101; index++ {
		id := fmt.Sprintf("conversation-%03d", index)
		// All entries share a timestamp so the cursor's ID tie-breaker is exercised.
		activity := now
		if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values (?,?,?,?,?,?,?,?,?,?)`, id, "project", fmt.Sprintf("session-%03d", index), "idle", "approval_required", fmt.Sprintf("会话 %03d", index), activity, 1, false, activity); err != nil {
			t.Fatalf("insert conversation %d: %v", index, err)
		}
		content := fmt.Sprintf("普通消息 %03d", index)
		if index == 0 {
			content = "只在最早会话中出现的搜索词"
		}
		if _, err := server.db.Exec(`insert into messages (id,conversation_id,role,content,created_at) values (?,?,?,?,?)`, fmt.Sprintf("message-%03d", index), id, "assistant", content, activity); err != nil {
			t.Fatalf("insert message %d: %v", index, err)
		}
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/project/conversations?limit=100", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list first conversation page status: %d body=%s", response.Code, response.Body.String())
	}
	var first conversationListPage
	if err := json.NewDecoder(response.Body).Decode(&first); err != nil {
		t.Fatalf("decode first conversation page: %v", err)
	}
	if len(first.Items) != 100 || first.NextCursor == "" || first.Items[0].ID != "conversation-100" || first.Items[99].ID != "conversation-001" {
		t.Fatalf("unexpected first conversation page: %#v", first)
	}

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/project/conversations?limit=100&cursor="+first.NextCursor, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list second conversation page status: %d body=%s", response.Code, response.Body.String())
	}
	var second conversationListPage
	if err := json.NewDecoder(response.Body).Decode(&second); err != nil {
		t.Fatalf("decode second conversation page: %v", err)
	}
	if len(second.Items) != 1 || second.NextCursor != "" || second.Items[0].ID != "conversation-000" {
		t.Fatalf("unexpected second conversation page: %#v", second)
	}

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/project/conversations?q=%E6%90%9C%E7%B4%A2%E8%AF%8D", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("search conversations status: %d body=%s", response.Code, response.Body.String())
	}
	var matches conversationListPage
	if err := json.NewDecoder(response.Body).Decode(&matches); err != nil {
		t.Fatalf("decode searched conversations: %v", err)
	}
	if len(matches.Items) != 1 || matches.NextCursor != "" || matches.Items[0].ID != "conversation-000" {
		t.Fatalf("unexpected searched conversations: %#v", matches)
	}

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/project/conversations?limit=0", nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid page limit status: %d body=%s", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/project/conversations?cursor=not-a-valid-cursor", nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid page cursor status: %d body=%s", response.Code, response.Body.String())
	}
}

func TestActivatedConversationResumesItsClaudeSession(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values ('old','project','00000000-0000-4000-8000-000000000001','archived','approval_required','旧会话',?,1,0,?)`, now, now); err != nil {
		t.Fatalf("insert old conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values ('current','project','00000000-0000-4000-8000-000000000002','idle','approval_required','当前会话',?,1,1,?)`, now, now); err != nil {
		t.Fatalf("insert current conversation: %v", err)
	}
	requests := make(chan AgentRunRequest, 1)
	server.runner = runnerFunc(func(_ context.Context, request AgentRunRequest, _ AgentRunSink) error {
		requests <- request
		return nil
	})
	server.wslRunner = server.runner

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/old/activate", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("activate old conversation status: %d body=%s", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/old/messages", bytes.NewBufferString(`{"content":"继续旧会话"}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("send resumed message status: %d body=%s", response.Code, response.Body.String())
	}
	select {
	case request := <-requests:
		if request.SessionID != "00000000-0000-4000-8000-000000000001" || !request.Resume {
			t.Fatalf("activated session was not resumed: %#v", request)
		}
	case <-time.After(time.Second):
		t.Fatal("runner did not receive resumed conversation request")
	}
	waitForConversationIdle(t, server, "old")
}

func TestMessageSubmissionIdempotency(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,claude_initialized,agent_initialized,is_current,created_at) values ('conversation','project','session','codex','thread','wsl-local','approval_required','idle','approval_required',0,1,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	runner := runnerFunc(func(_ context.Context, _ AgentRunRequest, _ AgentRunSink) error {
		started <- struct{}{}
		<-release
		return nil
	})
	server.codexRunner = runner
	server.wslRunner = runner
	handler := server.routes()
	body := map[string]string{"content": "idempotent prompt", "clientRequestId": "request-1"}

	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", jsonBody(t, body)))
	if first.Code != http.StatusAccepted {
		t.Fatalf("first send status=%d body=%s", first.Code, first.Body.String())
	}
	var firstResult struct {
		RunID string `json:"runId"`
	}
	if err := json.NewDecoder(first.Body).Decode(&firstResult); err != nil || firstResult.RunID == "" {
		t.Fatalf("decode first send: runID=%q err=%v", firstResult.RunID, err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("runner did not start")
	}

	duplicate := httptest.NewRecorder()
	handler.ServeHTTP(duplicate, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", jsonBody(t, body)))
	if duplicate.Code != http.StatusAccepted {
		t.Fatalf("duplicate send status=%d body=%s", duplicate.Code, duplicate.Body.String())
	}
	var duplicateResult struct {
		RunID string `json:"runId"`
	}
	if err := json.NewDecoder(duplicate.Body).Decode(&duplicateResult); err != nil || duplicateResult.RunID != firstResult.RunID {
		t.Fatalf("duplicate must return the original run: got=%q want=%q err=%v", duplicateResult.RunID, firstResult.RunID, err)
	}

	conflict := httptest.NewRecorder()
	handler.ServeHTTP(conflict, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", jsonBody(t, map[string]string{"content": "different prompt", "clientRequestId": "request-1"})))
	if conflict.Code != http.StatusConflict {
		t.Fatalf("same request ID with different content status=%d body=%s", conflict.Code, conflict.Body.String())
	}
	var messages, runs int
	if err := server.db.QueryRow(`select count(*) from messages where conversation_id='conversation' and role='user'`).Scan(&messages); err != nil {
		t.Fatalf("count user messages: %v", err)
	}
	if err := server.db.QueryRow(`select count(*) from runs where conversation_id='conversation'`).Scan(&runs); err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if messages != 1 || runs != 1 {
		t.Fatalf("duplicate created extra records: messages=%d runs=%d", messages, runs)
	}
	close(release)
	waitForConversationIdle(t, server, "conversation")
}

func TestMigrateAddsHistoryColumnsToExistingDatabase(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite3", databasePath)
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	legacyNow := time.Now().UTC()
	if _, err := legacy.Exec(`create table projects (id text primary key, name text not null, path text not null unique, runner text not null, git_branch text not null, claude_ready integer not null, created_at datetime not null);
create table conversations (id text primary key, project_id text not null references projects(id) on delete cascade, claude_session_id text not null unique, status text not null, permission_mode text not null default 'approval_required', claude_initialized integer not null default 0, is_current integer not null default 1, created_at datetime not null);
create table messages (id text primary key, conversation_id text not null references conversations(id) on delete cascade, role text not null, content text not null, created_at datetime not null);`); err != nil {
		legacy.Close()
		t.Fatalf("create legacy schema: %v", err)
	}
	if _, err := legacy.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project','/tmp/project','wsl-local','main',1,?)`, legacyNow); err != nil {
		legacy.Close()
		t.Fatalf("insert legacy project: %v", err)
	}
	if _, err := legacy.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle','approval_required',1,1,?)`, legacyNow); err != nil {
		legacy.Close()
		t.Fatalf("insert legacy conversation: %v", err)
	}
	if _, err := legacy.Exec(`insert into messages (id,conversation_id,role,content,created_at) values ('message','conversation','user','修复历史会话标题',?)`, legacyNow); err != nil {
		legacy.Close()
		t.Fatalf("insert legacy message: %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy database: %v", err)
	}
	hookPath, err := filepath.Abs("../../../../scripts/claude-approval-hook.sh")
	if err != nil {
		t.Fatalf("resolve hook path: %v", err)
	}
	server, err := New(context.Background(), Config{DatabasePath: databasePath, AllowedRoot: t.TempDir(), ClaudePath: "claude", ControlURL: "http://127.0.0.1:8080", ApprovalHook: hookPath, DisableWSLProbe: true})
	if err != nil {
		t.Fatalf("migrate legacy database: %v", err)
	}
	t.Cleanup(server.Close)
	rows, err := server.db.Query(`pragma table_info(conversations)`)
	if err != nil {
		t.Fatalf("inspect migrated conversations: %v", err)
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue any
		var primaryKey int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatalf("read migrated column: %v", err)
		}
		columns[name] = true
	}
	for _, name := range []string{"title", "last_activity_at", "agent_id", "agent_session_id", "agent_initialized", "agent_runtime_id", "execution_policy"} {
		if !columns[name] {
			t.Fatalf("column %q missing after migration: %#v", name, columns)
		}
	}
	var agentID, sessionID, runtimeID, policy string
	var initialized bool
	if err := server.db.QueryRow(`select agent_id,agent_session_id,agent_initialized,agent_runtime_id,execution_policy from conversations where id='conversation'`).Scan(&agentID, &sessionID, &initialized, &runtimeID, &policy); err != nil {
		t.Fatalf("read migrated agent fields: %v", err)
	}
	if agentID != "claude-code" || sessionID != "00000000-0000-4000-8000-000000000000" || !initialized || runtimeID != "wsl-local" || policy != "approval_required" {
		t.Fatalf("unexpected migrated agent fields: id=%q session=%q initialized=%t runtime=%q policy=%q", agentID, sessionID, initialized, runtimeID, policy)
	}
	messageRows, err := server.db.Query(`pragma table_info(messages)`)
	if err != nil {
		t.Fatalf("inspect migrated message columns: %v", err)
	}
	defer messageRows.Close()
	messageColumns := map[string]bool{}
	for messageRows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue any
		var primaryKey int
		if err := messageRows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatalf("read migrated message column: %v", err)
		}
		messageColumns[name] = true
	}
	if !messageColumns["parent_tool_use_id"] || !messageColumns["run_id"] || !messageColumns["client_request_id"] {
		t.Fatalf("message attribution columns missing after migration: %#v", messageColumns)
	}
	var title string
	if err := server.db.QueryRow(`select title from conversations where id='conversation'`).Scan(&title); err != nil {
		t.Fatalf("read migrated title: %v", err)
	}
	if title != "修复历史会话标题" {
		t.Fatalf("unexpected migrated title: %q", title)
	}
}

func TestConversationPageReturnsLatestWindowAndCursor(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC().Add(-time.Minute)
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle','approval_required','conversation',?,1,1,?)`, now, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run','conversation','completed',?)`, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	for index := 0; index < 3; index++ {
		createdAt := now
		if _, err := server.db.Exec(`insert into messages (id,conversation_id,run_id,role,content,parent_tool_use_id,created_at) values (?,?,?,?,?,?,?)`, fmt.Sprintf("message-%d", index), "conversation", "run", "assistant", fmt.Sprintf("message-%d", index), "", createdAt); err != nil {
			t.Fatalf("insert message %d: %v", index, err)
		}
		if _, err := server.db.Exec(`insert into events (id,conversation_id,run_id,type,payload,created_at) values (?,?,?,?,?,?)`, fmt.Sprintf("event-%d", index), "conversation", "run", "assistant", `{}`, createdAt); err != nil {
			t.Fatalf("insert event %d: %v", index, err)
		}
	}
	type conversationPage struct {
		Messages        []Message `json:"messages"`
		Events          []Event   `json:"events"`
		HasMore         bool      `json:"hasMore"`
		HasMoreMessages bool      `json:"hasMoreMessages"`
		NextCursor      string    `json:"nextCursor"`
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation?limit=2", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("first page status: %d body=%s", response.Code, response.Body.String())
	}
	var first conversationPage
	if err := json.NewDecoder(response.Body).Decode(&first); err != nil {
		t.Fatalf("decode first page: %v", err)
	}
	if !first.HasMore || !first.HasMoreMessages || first.NextCursor == "" || len(first.Messages) != 2 || first.Messages[0].ID != "message-1" || len(first.Events) != 2 || first.Events[0].ID != "event-1" {
		t.Fatalf("unexpected first page: %#v", first)
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation?limit=2&cursor="+first.NextCursor, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("second page status: %d body=%s", response.Code, response.Body.String())
	}
	var second conversationPage
	if err := json.NewDecoder(response.Body).Decode(&second); err != nil {
		t.Fatalf("decode second page: %v", err)
	}
	if second.HasMore || second.HasMoreMessages || len(second.Messages) != 1 || second.Messages[0].ID != "message-0" || len(second.Events) != 1 || second.Events[0].ID != "event-0" {
		t.Fatalf("unexpected second page: %#v", second)
	}
	// 手机端的历史恢复只渲染消息。messagesOnly 必须移除运行事件，并且仍按消息游标
	// 分页，避免事件负载挤占远程中继帧预算。
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation?limit=2&messagesOnly=true", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("messages-only first page status: %d body=%s", response.Code, response.Body.String())
	}
	var messagesOnlyFirst conversationPage
	if err := json.NewDecoder(response.Body).Decode(&messagesOnlyFirst); err != nil {
		t.Fatalf("decode messages-only first page: %v", err)
	}
	if !messagesOnlyFirst.HasMore || !messagesOnlyFirst.HasMoreMessages || messagesOnlyFirst.NextCursor == "" || len(messagesOnlyFirst.Messages) != 2 || len(messagesOnlyFirst.Events) != 0 {
		t.Fatalf("unexpected messages-only first page: %#v", messagesOnlyFirst)
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation?limit=2&messagesOnly=true&cursor="+url.QueryEscape(messagesOnlyFirst.NextCursor), nil))
	if response.Code != http.StatusOK {
		t.Fatalf("messages-only second page status: %d body=%s", response.Code, response.Body.String())
	}
	var messagesOnlySecond conversationPage
	if err := json.NewDecoder(response.Body).Decode(&messagesOnlySecond); err != nil {
		t.Fatalf("decode messages-only second page: %v", err)
	}
	if messagesOnlySecond.HasMore || messagesOnlySecond.HasMoreMessages || messagesOnlySecond.NextCursor != "" || len(messagesOnlySecond.Messages) != 1 || len(messagesOnlySecond.Events) != 0 {
		t.Fatalf("unexpected messages-only second page: %#v", messagesOnlySecond)
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation?cursor=not-a-valid-cursor", nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid cursor status: %d body=%s", response.Code, response.Body.String())
	}
}

// 过程遥测不参与历史分页。它们一条都渲染不出来，却能把 hasMore 永远点亮 —— 真机上单个
// 会话有 6 万条 stream_event、全库有 35 万条 thinking_tokens 遥测，而 messages 最多的
// 一个会话才 284 条，于是"加载更早记录"按钮永远挂着，点一次画面毫无变化。
func TestConversationPagePagesReplayableEventsOnly(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC().Add(-time.Hour)
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle','approval_required','conversation',?,1,1,?)`, now, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run','conversation','completed',?)`, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	insertEvent := func(id, eventType, payload string, createdAt time.Time) {
		t.Helper()
		if _, err := server.db.Exec(`insert into events (id,conversation_id,run_id,type,payload,created_at) values (?,?,?,?,?,?)`, id, "conversation", "run", eventType, payload, createdAt); err != nil {
			t.Fatalf("insert %s event %s: %v", eventType, id, err)
		}
	}
	// 可回放事件，时间戳依次递增：旧的压缩边界 + 三条助手事件。
	insertEvent("compact-0", "system", `{"type":"system","subtype":"compact_boundary","compact_metadata":{"pre_tokens":1000,"post_tokens":100}}`, now)
	for index := 0; index < 3; index++ {
		insertEvent(fmt.Sprintf("content-%d", index), "assistant", `{}`, now.Add(time.Duration(index+1)*time.Millisecond))
	}
	// 过程遥测：每种都远超 limit，且时间戳全都晚于内容事件（分页按 created_at 倒序取，
	// 所以旧实现下第一页会整页都是这些渲染不出来的东西）。
	telemetryBase := now.Add(time.Minute)
	for _, telemetry := range []struct{ eventType, idPrefix string }{
		{"stream_event", "stream-"},
		{"tool_progress", "progress-"},
		{"usage.updated", "usage-"},
	} {
		seedEvents(t, server, "conversation", "run", telemetry.eventType, telemetry.idPrefix, 50, telemetryBase)
	}
	// thinking_tokens 是"type=system + payload 里带 subtype"的历史遗留形态（appendEvent
	// 早已不再持久化它），同样渲染不出来；system 的其它子类型必须原样保留。
	for index := 0; index < 50; index++ {
		insertEvent(fmt.Sprintf("thinking-%06d", index), "system", `{"type":"system","subtype":"thinking_tokens","estimated_tokens":875}`, telemetryBase)
	}
	if count := countEvents(t, server, "conversation"); count != 204 {
		t.Fatalf("seeded %d events, want 204", count)
	}

	type conversationPage struct {
		Events          []Event `json:"events"`
		HasMore         bool    `json:"hasMore"`
		HasMoreMessages bool    `json:"hasMoreMessages"`
		NextCursor      string  `json:"nextCursor"`
	}
	readPage := func(query string) conversationPage {
		t.Helper()
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation?"+query, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("page status: %d body=%s", response.Code, response.Body.String())
		}
		var page conversationPage
		if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
			t.Fatalf("decode page: %v", err)
		}
		return page
	}

	// 第一页只装得下两条真实内容 —— 200 条遥测一条都不占位。
	first := readPage("limit=2")
	if len(first.Events) != 2 || first.Events[0].ID != "content-1" || first.Events[1].ID != "content-2" {
		t.Fatalf("unexpected first page: %#v", first.Events)
	}
	if !first.HasMore || first.NextCursor == "" {
		t.Fatalf("first page should still offer earlier content: %#v", first)
	}
	// 第二页翻到内容尽头：此时库里还剩 200 条遥测没取过，但 hasMore 必须是 false，
	// 否则界面上那个"加载更早记录"按钮又会永远挂着。
	second := readPage("limit=2&cursor=" + url.QueryEscape(first.NextCursor))
	if len(second.Events) != 2 || second.Events[0].ID != "compact-0" || second.Events[1].ID != "content-0" {
		t.Fatalf("unexpected second page: %#v", second.Events)
	}
	if second.HasMore || second.NextCursor != "" || second.HasMoreMessages {
		t.Fatalf("telemetry kept hasMore alive: hasMore=%v cursor=%q", second.HasMore, second.NextCursor)
	}
}

func TestConversationActivityReturnsProjectScopedIncrementalEvents(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC().Add(-time.Minute)
	for _, projectID := range []string{"project", "other-project"} {
		if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,'wsl-local','main',1,?)`, projectID, projectID, t.TempDir(), now); err != nil {
			t.Fatalf("insert project %s: %v", projectID, err)
		}
	}
	for _, conversationID := range []string{"conversation-a", "conversation-b", "other-conversation"} {
		projectID := "project"
		if conversationID == "other-conversation" {
			projectID = "other-project"
		}
		if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values (?,?,?,'idle',0,0,?)`, conversationID, projectID, "session-"+conversationID, now); err != nil {
			t.Fatalf("insert conversation %s: %v", conversationID, err)
		}
		if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values (?,?,'completed',?)`, "run-"+conversationID, conversationID, now); err != nil {
			t.Fatalf("insert run %s: %v", conversationID, err)
		}
	}
	for _, eventID := range []string{"event-a", "event-b", "event-c"} {
		if _, err := server.db.Exec(`insert into events (id,conversation_id,run_id,type,payload,created_at) values (?,?,'run-conversation-a','assistant.message','{}',?)`, eventID, "conversation-a", now); err != nil {
			t.Fatalf("insert event %s: %v", eventID, err)
		}
	}
	request := httptest.NewRequest(http.MethodPost, "/api/projects/project/conversations/activity", jsonBody(t, map[string]any{"cursors": []any{
		map[string]any{"conversationId": "conversation-a", "after": map[string]any{"createdAt": now, "id": "event-a"}},
		map[string]any{"conversationId": "conversation-b"},
		map[string]any{"conversationId": "deleted-conversation"},
	}}))
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("activity status: %d body=%s", response.Code, response.Body.String())
	}
	var result conversationActivityResponse
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("decode activity response: %v", err)
	}
	if len(result.Conversations) != 2 || len(result.MissingConversationIDs) != 1 || result.MissingConversationIDs[0] != "deleted-conversation" || len(result.Conversations[0].Events) != 2 || result.Conversations[0].Events[0].ID != "event-b" || result.Conversations[0].LatestPosition == nil || result.Conversations[0].LatestPosition.ID != "event-c" || len(result.Conversations[1].Events) != 0 {
		t.Fatalf("unexpected activity response: %#v", result)
	}

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/project/conversations/activity", jsonBody(t, map[string]any{"cursors": []any{map[string]any{"conversationId": "other-conversation"}}})))
	if response.Code != http.StatusNotFound {
		t.Fatalf("cross-project activity status: %d body=%s", response.Code, response.Body.String())
	}

	tooMany := make([]map[string]string, maxConversationActivityCursors+1)
	for index := range tooMany {
		tooMany[index] = map[string]string{"conversationId": fmt.Sprintf("conversation-%d", index)}
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/project/conversations/activity", jsonBody(t, map[string]any{"cursors": tooMany})))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("too many cursors status: %d body=%s", response.Code, response.Body.String())
	}
}

func TestInputHistoryReturnsLatestUserMessagesInChronologicalOrder(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	for index := 0; index < 102; index++ {
		createdAt := now.Add(time.Duration(index) * time.Second)
		if _, err := server.db.Exec(`insert into messages (id,conversation_id,run_id,role,content,parent_tool_use_id,created_at) values (?,?,?,'user',?,'',?)`, fmt.Sprintf("message-%d", index), "conversation", "", fmt.Sprintf("prompt-%d", index), createdAt); err != nil {
			t.Fatalf("insert input history message %d: %v", index, err)
		}
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation/input-history", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("history status: %d body=%s", response.Code, response.Body.String())
	}
	var history []string
	if err := json.NewDecoder(response.Body).Decode(&history); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if len(history) != 100 || history[0] != "prompt-2" || history[len(history)-1] != "prompt-101" {
		t.Fatalf("unexpected history: count=%d first=%q last=%q", len(history), history[0], history[len(history)-1])
	}
}

func TestClaudeCLIArgsUseNewSessionUntilClaudeInit(t *testing.T) {
	runner := claudeCLIRunner{config: Config{PermissionMode: "acceptEdits", ApprovalHook: "/tmp/approval hook.sh"}}
	request := AgentRunRequest{SessionID: "00000000-0000-4000-8000-000000000000", Prompt: "first prompt", PermissionMode: "approval_required"}
	args, err := runner.args(request)
	if err != nil {
		t.Fatalf("build new-session arguments: %v", err)
	}
	if !containsArguments(args, "--session-id", request.SessionID) || containsArgument(args, "--resume") {
		t.Fatalf("new session arguments must use --session-id: %q", args)
	}
	if !containsArgument(args, "--settings") || !containsArgument(args, "--permission-mode") || args[len(args)-1] != request.Prompt {
		t.Fatalf("approval arguments are incomplete: %q", args)
	}

	request.Resume = true
	args, err = runner.args(request)
	if err != nil {
		t.Fatalf("build resumed-session arguments: %v", err)
	}
	if !containsArguments(args, "--resume", request.SessionID) || containsArgument(args, "--session-id") {
		t.Fatalf("resumed session arguments must use --resume: %q", args)
	}

	request.PermissionMode = "full_control"
	args, err = runner.args(request)
	if err != nil {
		t.Fatalf("build full-control arguments: %v", err)
	}
	if !containsArguments(args, "--permission-mode", "bypassPermissions") || !containsArgument(args, "--dangerously-skip-permissions") || containsArgument(args, "--settings") {
		t.Fatalf("full-control arguments are incorrect: %q", args)
	}

	streamArgs, err := runner.sessionArgs(AgentSessionRequest{SessionID: request.SessionID, ProjectPath: t.TempDir(), PermissionMode: "approval_required"})
	if err != nil {
		t.Fatalf("build streaming arguments: %v", err)
	}
	if !containsArguments(streamArgs, "--input-format", "stream-json") || !containsArguments(streamArgs, "--output-format", "stream-json") || !containsArgument(streamArgs, "--replay-user-messages") || streamArgs[len(streamArgs)-1] != request.SessionID {
		t.Fatalf("streaming arguments are incomplete: %q", streamArgs)
	}

	request.PermissionMode = "plan"
	args, err = runner.args(request)
	if err != nil {
		t.Fatalf("build plan arguments: %v", err)
	}
	if !containsArguments(args, "--permission-mode", "plan") || containsArgument(args, "--settings") || containsArgument(args, "acceptEdits") {
		t.Fatalf("plan arguments must be read-only: %q", args)
	}
	streamArgs, err = runner.sessionArgs(AgentSessionRequest{SessionID: request.SessionID, ProjectPath: t.TempDir(), PermissionMode: "read_only"})
	if err != nil {
		t.Fatalf("build read-only streaming arguments: %v", err)
	}
	if !containsArguments(streamArgs, "--permission-mode", "plan") || containsArgument(streamArgs, "--settings") || containsArgument(streamArgs, "acceptEdits") {
		t.Fatalf("read-only streaming arguments must be read-only: %q", streamArgs)
	}
}

func TestSSHPermissionArgsKeepReviewsReadOnly(t *testing.T) {
	for _, permissionMode := range []string{"plan", "read_only"} {
		args := sshClaudePermissionArgs(permissionMode, "curl example.test", nil)
		if args != "--permission-mode plan" {
			t.Fatalf("%s permission args = %q, want plan mode", permissionMode, args)
		}
	}
	if needsClaudeApprovalHook("plan") || needsClaudeApprovalHook("read_only") || needsClaudeApprovalHook("full_control") {
		t.Fatal("read-only and full-control modes must not open an approval hook")
	}
	if !needsClaudeApprovalHook("approval_required") {
		t.Fatal("approval-required mode must open an approval hook")
	}
}

func TestStreamingClaudeSessionAcceptsMessagesWhileTurnIsRunning(t *testing.T) {
	requirePOSIXShell(t)
	for _, mode := range []string{"steering", "queued"} {
		t.Run(mode, func(t *testing.T) {
			server := newTestServer(t)
			now := time.Now().UTC()
			projectPath := t.TempDir()
			if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
				t.Fatalf("insert project: %v", err)
			}
			if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle','full_control',0,1,?)`, now); err != nil {
				t.Fatalf("insert conversation: %v", err)
			}
			capturePath := filepath.Join(t.TempDir(), "stream-input.jsonl")
			releasePath := filepath.Join(t.TempDir(), "release-first-turn")
			scriptPath := filepath.Join(t.TempDir(), "fake-streaming-claude")
			script := `#!/bin/sh
printf '%s\n' '{"type":"system","subtype":"init"}'
count=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$CAPTURE_PATH"
  count=$((count + 1))
  if [ "$count" -eq 1 ]; then
    while [ ! -f "$RELEASE_PATH" ]; do sleep 0.01; done
    if [ "$STREAMING_TEST_MODE" = steering ]; then
      IFS= read -r line || exit 1
      printf '%s\n' "$line" >> "$CAPTURE_PATH"
    fi
  fi
  printf '%s\n' "{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"reply-$count\"}]}}"
  printf '%s\n' '{"type":"result","num_turns":1,"usage":{},"modelUsage":{}}'
done
`
			if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
				t.Fatalf("write streaming Claude CLI: %v", err)
			}
			t.Setenv("CAPTURE_PATH", capturePath)
			t.Setenv("RELEASE_PATH", releasePath)
			t.Setenv("STREAMING_TEST_MODE", mode)
			server.runner = &claudeCLIRunner{config: Config{ClaudePath: scriptPath, PermissionMode: "acceptEdits", ControlURL: "http://127.0.0.1:8080", ApprovalHook: server.config.ApprovalHook}}
			handler := server.routes()
			first := httptest.NewRecorder()
			handler.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"first"}`)))
			if first.Code != http.StatusAccepted {
				t.Fatalf("first streaming send status: %d body=%s", first.Code, first.Body.String())
			}
			wantRuns := 2
			if mode == "steering" {
				// The HTTP API steers the active turn and reuses its Run. The fixture
				// consumes both prompts before emitting that turn's single result.
				second := httptest.NewRecorder()
				handler.ServeHTTP(second, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"second"}`)))
				if second.Code != http.StatusAccepted {
					t.Fatalf("second streaming send while running status: %d body=%s", second.Code, second.Body.String())
				}
				wantRuns = 1
			} else {
				// Explicit task/turn admission queues a separate Run. Exercise the real
				// admission path without the HTTP endpoint's mid-turn steering policy.
				if _, _, _, status, err := server.startMessage(context.Background(), "conversation", "second", "", nil); err != nil || status != http.StatusAccepted {
					t.Fatalf("queued streaming send status=%d err=%v", status, err)
				}
			}
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				input, err := os.ReadFile(capturePath)
				if err == nil && strings.Count(strings.TrimSpace(string(input)), "\n") == 0 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			inputBeforeResult, err := os.ReadFile(capturePath)
			if err != nil || strings.Contains(string(inputBeforeResult), `"text":"second"`) {
				t.Fatalf("second input was written before the first result: %q err=%v", inputBeforeResult, err)
			}
			if err := os.WriteFile(releasePath, nil, 0o600); err != nil {
				t.Fatalf("release first turn: %v", err)
			}
			waitForConversationIdle(t, server, "conversation")
			input, err := os.ReadFile(capturePath)
			if err != nil {
				t.Fatalf("read streaming input: %v", err)
			}
			lines := strings.Split(strings.TrimSpace(string(input)), "\n")
			if len(lines) != 2 || !strings.Contains(lines[0], `"text":"first"`) || !strings.Contains(lines[1], `"text":"second"`) {
				t.Fatalf("unexpected stream input: %q", input)
			}
			var completed int
			if err := server.db.QueryRow(`select count(*) from runs where conversation_id='conversation' and status='completed'`).Scan(&completed); err != nil || completed != wantRuns {
				var states, terminalEvents sql.NullString
				_ = server.db.QueryRow(`select group_concat(id || ':' || status) from runs where conversation_id='conversation'`).Scan(&states)
				_ = server.db.QueryRow(`select group_concat(type || ':' || payload) from events where conversation_id='conversation' and type in ('run.failed','run.stopped','run.completed')`).Scan(&terminalEvents)
				t.Fatalf("streaming runs did not complete: count=%d err=%v states=%s terminal_events=%s", completed, err, states.String, terminalEvents.String)
			}
			var total, messages, messageRuns int
			if err := server.db.QueryRow(`select count(*) from runs where conversation_id='conversation'`).Scan(&total); err != nil || total != wantRuns {
				t.Fatalf("unexpected run count=%d want=%d err=%v", total, wantRuns, err)
			}
			if err := server.db.QueryRow(`select count(*),count(distinct run_id) from messages where conversation_id='conversation' and role='user'`).Scan(&messages, &messageRuns); err != nil || messages != 2 || messageRuns != wantRuns {
				t.Fatalf("incorrect message ownership: messages=%d runs=%d want_runs=%d err=%v", messages, messageRuns, wantRuns, err)
			}
		})
	}
}

func TestStreamingStopSerializesConcurrentAdmission(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle','full_control',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	session := newBlockingStopAgentSession()
	server.runner = blockingStreamingRunner{session: session}
	server.wslRunner = server.runner
	handler := server.routes()

	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"first"}`)))
	if first.Code != http.StatusAccepted {
		t.Fatalf("first streaming send status: %d body=%s", first.Code, first.Body.String())
	}
	var firstResult struct {
		RunID string `json:"runId"`
	}
	if err := json.NewDecoder(first.Body).Decode(&firstResult); err != nil || firstResult.RunID == "" {
		t.Fatalf("decode first streaming result: runID=%q err=%v", firstResult.RunID, err)
	}

	stop := httptest.NewRecorder()
	stopDone := make(chan struct{})
	go func() {
		handler.ServeHTTP(stop, httptest.NewRequest(http.MethodPost, "/api/runs/"+firstResult.RunID+"/stop", nil))
		close(stopDone)
	}()
	select {
	case <-session.stopEntered:
	case <-time.After(time.Second):
		t.Fatal("streaming stop did not reach the session")
	}

	second := httptest.NewRecorder()
	secondDone := make(chan struct{})
	go func() {
		handler.ServeHTTP(second, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"second"}`)))
		close(secondDone)
	}()
	secondCompletedWhileStopping := false
	select {
	case <-secondDone:
		secondCompletedWhileStopping = true
	case <-time.After(100 * time.Millisecond):
	}

	close(session.releaseStop)
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("streaming stop did not finish")
	}
	select {
	case <-secondDone:
	case <-time.After(time.Second):
		t.Fatal("second streaming admission did not finish")
	}
	if stop.Code != http.StatusAccepted {
		t.Fatalf("streaming stop status: %d body=%s", stop.Code, stop.Body.String())
	}
	if secondCompletedWhileStopping {
		t.Fatalf("second streaming admission completed while stop was in progress: status=%d body=%s", second.Code, second.Body.String())
	}
	if second.Code != http.StatusAccepted && second.Code != http.StatusConflict {
		t.Fatalf("second streaming admission after stop: %d body=%s", second.Code, second.Body.String())
	}
}

func TestStopCancelsStreamingSessionSetupBeforeItCanRun(t *testing.T) {
	server, _, conversationID := seedTaskConversation(t)
	runner := &setupBlockingStreamingRunner{started: make(chan struct{})}
	server.runner = runner
	server.wslRunner = server.runner
	handler := server.routes()

	sent := httptest.NewRecorder()
	sendDone := make(chan struct{})
	go func() {
		handler.ServeHTTP(sent, httptest.NewRequest(http.MethodPost, "/api/conversations/"+conversationID+"/messages", bytes.NewBufferString(`{"content":"must not start after stop"}`)))
		close(sendDone)
	}()
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("streaming session setup did not start")
	}

	var runID string
	if err := server.db.QueryRow(`select id from runs where conversation_id=? order by created_at desc limit 1`, conversationID).Scan(&runID); err != nil {
		t.Fatalf("load queued run: %v", err)
	}
	stopped := httptest.NewRecorder()
	handler.ServeHTTP(stopped, httptest.NewRequest(http.MethodPost, "/api/runs/"+runID+"/stop", nil))
	if stopped.Code != http.StatusAccepted {
		t.Fatalf("stop setup status=%d body=%s", stopped.Code, stopped.Body.String())
	}
	select {
	case <-sendDone:
	case <-time.After(time.Second):
		t.Fatal("cancelled streaming setup did not return")
	}
	if sent.Code != http.StatusAccepted {
		t.Fatalf("send status=%d body=%s", sent.Code, sent.Body.String())
	}
	var status string
	if err := server.db.QueryRow(`select status from runs where id=?`, runID).Scan(&status); err != nil {
		t.Fatalf("load run status: %v", err)
	}
	if status != "stopped" {
		t.Fatalf("run status=%q, want stopped", status)
	}
}

func TestStopPreventsStreamingSendAfterSessionSetupReturns(t *testing.T) {
	server, _, conversationID := seedTaskConversation(t)
	now := time.Now().UTC()
	const runID = "setup-returned-run"
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values (?,?,?,?)`, runID, conversationID, "queued", now); err != nil {
		t.Fatalf("insert queued run: %v", err)
	}
	conversation := Conversation{ID: conversationID, ClaudeSessionID: "00000000-0000-4000-8000-000000000000", AgentRuntimeID: "wsl-local", PermissionMode: "full_control"}
	session := newQueuedAgentSession()
	runner := &returnedStreamingRunner{session: session, returned: make(chan struct{})}
	runCtx, cancel := context.WithCancel(context.Background())
	server.mu.Lock()
	server.cancels[runID] = cancel
	server.runContexts[runID] = conversationID
	server.streamingSetups[runID] = &streamingSetup{}
	server.mu.Unlock()
	// streamingSession checks Err after StartSession returns. The next check is
	// immediately before Send, after the Session has been registered.
	setupCtx := &errBlockingContext{Context: context.Background(), blockCall: 2, entered: make(chan struct{}), release: make(chan struct{})}
	finished := make(chan struct{})
	go func() {
		server.submitStreamingRun(setupCtx, runner, runID, conversation, t.TempDir(), "must not be sent")
		close(finished)
	}()
	select {
	case <-runner.returned:
	case <-time.After(time.Second):
		t.Fatal("streaming runner did not return a session")
	}
	select {
	case <-setupCtx.entered:
	case <-time.After(time.Second):
		t.Fatal("streaming setup did not reach the send boundary")
	}
	server.mu.Lock()
	registered := server.sessions[conversationID] != nil
	server.mu.Unlock()
	if !registered {
		t.Fatal("streaming session was not registered before stop")
	}

	stopped := httptest.NewRecorder()
	server.routes().ServeHTTP(stopped, httptest.NewRequest(http.MethodPost, "/api/runs/"+runID+"/stop", nil))
	if stopped.Code != http.StatusAccepted {
		t.Fatalf("stop setup status=%d body=%s", stopped.Code, stopped.Body.String())
	}
	select {
	case <-runCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("stop did not cancel the setup context")
	}
	close(setupCtx.release)
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("cancelled streaming setup did not finish")
	}
	if got := session.queuedCount(); got != 0 {
		t.Fatalf("cancelled setup sent %d prompt(s)", got)
	}
	select {
	case <-session.done:
	case <-time.After(time.Second):
		t.Fatal("session returned during cancelled setup was not stopped")
	}
	var status string
	if err := server.db.QueryRow(`select status from runs where id=?`, runID).Scan(&status); err != nil {
		t.Fatalf("load run status: %v", err)
	}
	if status != "stopped" {
		t.Fatalf("run status=%q, want stopped", status)
	}
	deadline := time.Now().Add(time.Second)
	for {
		server.mu.Lock()
		_, sessionRegistered := server.sessions[conversationID]
		_, setupRegistered := server.streamingSetups[runID]
		server.mu.Unlock()
		if !sessionRegistered && !setupRegistered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cancelled setup leaked session=%v setup=%v", sessionRegistered, setupRegistered)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStoppedClaudeSessionDoesNotStartQueuedTurnAfterResult(t *testing.T) {
	currentSink := &turnRecordingSink{}
	nextSink := &turnRecordingSink{}
	session := &claudeCLISession{
		stdin:   rejectingWriteCloser{},
		stopped: true,
		current: &claudeSessionTurn{sink: currentSink},
		queued:  []*claudeSessionTurn{{sink: nextSink}},
	}

	session.finishCurrent(nil)

	currentSink.mu.Lock()
	currentFinished := len(currentSink.finished)
	currentSink.mu.Unlock()
	nextSink.mu.Lock()
	nextStarted := nextSink.started
	nextSink.mu.Unlock()
	if currentFinished != 1 || nextStarted != 0 {
		t.Fatalf("stopped session advanced its queue: currentFinished=%d nextStarted=%d", currentFinished, nextStarted)
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.current != nil || len(session.queued) != 1 {
		t.Fatalf("stopped session lost its queued turn: current=%v queued=%d", session.current != nil, len(session.queued))
	}
}

func TestCloseMarksStreamingRunsStopped(t *testing.T) {
	requirePOSIXShell(t)
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle','full_control',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	scriptPath := filepath.Join(t.TempDir(), "fake-long-running-claude")
	script := "#!/bin/sh\nif [ \"$1\" = \"auth\" ] && [ \"$2\" = \"status\" ]; then exit 0; fi\nprintf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\"}'\nIFS= read -r line\nwhile :; do sleep 1; done\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake Claude CLI: %v", err)
	}
	server.runner = &claudeCLIRunner{config: Config{ClaudePath: scriptPath, PermissionMode: "acceptEdits", ControlURL: "http://127.0.0.1:8080", ApprovalHook: server.config.ApprovalHook}}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"wait"}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("streaming send status: %d body=%s", response.Code, response.Body.String())
	}
	waitForRunStatus(t, server, "conversation", "running")
	config := server.config
	server.Close()
	reopened, err := New(context.Background(), config)
	if err != nil {
		t.Fatalf("reopen server: %v", err)
	}
	t.Cleanup(reopened.Close)
	var status string
	if err := reopened.db.QueryRow(`select status from runs where conversation_id='conversation'`).Scan(&status); err != nil {
		t.Fatalf("read closed run: %v", err)
	}
	if status != "stopped" {
		t.Fatalf("server shutdown marked streaming run %q, want stopped", status)
	}
}

func TestStreamingClaudeResultErrorFailsTheRun(t *testing.T) {
	requirePOSIXShell(t)
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle','full_control',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	scriptPath := filepath.Join(t.TempDir(), "fake-error-claude")
	script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\"}'\nIFS= read -r line\nprintf '%s\\n' '{\"type\":\"result\",\"is_error\":true,\"subtype\":\"error_during_execution\",\"errors\":[\"simulated failure\"]}'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake Claude CLI: %v", err)
	}
	server.runner = &claudeCLIRunner{config: Config{ClaudePath: scriptPath, PermissionMode: "acceptEdits", ControlURL: "http://127.0.0.1:8080", ApprovalHook: server.config.ApprovalHook}}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"fail"}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("streaming send status: %d body=%s", response.Code, response.Body.String())
	}
	waitForConversationIdle(t, server, "conversation")
	var status string
	if err := server.db.QueryRow(`select status from runs where conversation_id='conversation'`).Scan(&status); err != nil {
		t.Fatalf("read failed run: %v", err)
	}
	if status != "failed" {
		t.Fatalf("error result marked run %q, want failed", status)
	}
}

func TestStreamingClaudeExitBeforeResultFailsTheRun(t *testing.T) {
	requirePOSIXShell(t)
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle','full_control',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	scriptPath := filepath.Join(t.TempDir(), "fake-exit-claude")
	script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\"}'\nIFS= read -r line\nexit 0\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake Claude CLI: %v", err)
	}
	server.runner = &claudeCLIRunner{config: Config{ClaudePath: scriptPath, PermissionMode: "acceptEdits", ControlURL: "http://127.0.0.1:8080", ApprovalHook: server.config.ApprovalHook}}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"exit"}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("streaming send status: %d body=%s", response.Code, response.Body.String())
	}
	waitForConversationIdle(t, server, "conversation")
	var status string
	if err := server.db.QueryRow(`select status from runs where conversation_id='conversation'`).Scan(&status); err != nil {
		t.Fatalf("read failed run: %v", err)
	}
	if status != "failed" {
		t.Fatalf("clean process exit marked run %q, want failed", status)
	}
}

func TestStreamingApprovalUsesTheActiveConversationTurn(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','running',1,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run','conversation','running',?)`, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	session := newIdleAgentSession()
	server.mu.Lock()
	server.sessions["conversation"] = &activeAgentSession{agent: session, approvalToken: "conversation-token", activeRunID: "run"}
	server.mu.Unlock()

	request := httptest.NewRequest(http.MethodPost, "/api/internal/approvals/wait", bytes.NewBufferString(`{"tool_name":"Bash","tool_input":{"command":"git status"}}`))
	request.Header.Set("X-Auto-Conversation-ID", "conversation")
	request.Header.Set("X-Auto-Approval-Token", "conversation-token")
	response := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() { server.routes().ServeHTTP(response, request); close(finished) }()

	var approvalID string
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		server.mu.Lock()
		for id := range server.approvals {
			approvalID = id
		}
		server.mu.Unlock()
		if approvalID != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if approvalID == "" {
		t.Fatal("streaming approval was not registered")
	}
	resolve := httptest.NewRecorder()
	server.routes().ServeHTTP(resolve, httptest.NewRequest(http.MethodPost, "/api/approvals/"+approvalID, bytes.NewBufferString(`{"decision":"allow"}`)))
	if resolve.Code != http.StatusAccepted {
		t.Fatalf("resolve streaming approval status: %d body=%s", resolve.Code, resolve.Body.String())
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("streaming approval did not return")
	}
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("streaming approval response: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestClaudeCLIRunnerStreamsClaudeEvents(t *testing.T) {
	requirePOSIXShell(t)
	scriptPath := filepath.Join(t.TempDir(), "fake-claude")
	script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\"}'\nprintf '%s\\n' '{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"runner output\"}]}}'\nprintf '%s\\n' '{\"type\":\"assistant\",\"parent_tool_use_id\":\"agent-call\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"subagent output\"}]}}'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake Claude CLI: %v", err)
	}
	runner := claudeCLIRunner{config: Config{ClaudePath: scriptPath}}
	sink := &recordingSink{}
	err := runner.Run(context.Background(), AgentRunRequest{
		SessionID:      "00000000-0000-4000-8000-000000000000",
		ProjectPath:    t.TempDir(),
		Prompt:         "test",
		PermissionMode: "full_control",
	}, sink)
	if err != nil {
		t.Fatalf("run fake Claude CLI: %v", err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if sink.initialized != 1 || len(sink.texts) != 2 || sink.texts[0] != "runner output" || sink.parents[0] != "" || sink.texts[1] != "subagent output" || sink.parents[1] != "agent-call" || !containsArgument(sink.events, "system") || !containsArgument(sink.events, "assistant") {
		t.Fatalf("unexpected Claude stream: initialized=%d texts=%q parents=%q events=%q", sink.initialized, sink.texts, sink.parents, sink.events)
	}
}

func TestFailedFirstRunDoesNotMarkClaudeSessionInitialized(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	requests := make(chan AgentRunRequest, 2)
	attempt := 0
	server.runner = runnerFunc(func(_ context.Context, request AgentRunRequest, sink AgentRunSink) error {
		attempt++
		requests <- request
		if attempt == 1 {
			return errors.New("simulated initial startup failure")
		}
		sink.Event("system", json.RawMessage(`{"type":"system","subtype":"init"}`))
		sink.SessionInitialized()
		sink.AssistantText("ready", "")
		return nil
	})
	server.wslRunner = server.runner

	handler := server.routes()
	for _, content := range []string{"first", "second"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"`+content+`"}`)))
		if response.Code != http.StatusAccepted {
			t.Fatalf("send %q status: %d body=%s", content, response.Code, response.Body.String())
		}
		select {
		case request := <-requests:
			if request.Resume {
				t.Fatalf("%q incorrectly resumed a session that never initialized", content)
			}
		case <-time.After(time.Second):
			t.Fatalf("runner did not receive %q", content)
		}
		waitForConversationIdle(t, server, "conversation")
	}
	var initialized bool
	if err := server.db.QueryRow(`select claude_initialized from conversations where id='conversation'`).Scan(&initialized); err != nil {
		t.Fatalf("read session initialization state: %v", err)
	}
	if !initialized {
		t.Fatal("successful system/init event did not initialize the Claude session")
	}
	var title string
	if err := server.db.QueryRow(`select title from conversations where id='conversation'`).Scan(&title); err != nil {
		t.Fatalf("read conversation title: %v", err)
	}
	if title != "first" {
		t.Fatalf("first user message did not become conversation title: %q", title)
	}
}

func TestNewRecoversInterruptedRuns(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','running',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('running-run','conversation','running',?),('queued-run','conversation','queued',?)`, now, now); err != nil {
		t.Fatalf("insert runs: %v", err)
	}
	if _, err := server.db.Exec(`insert into shortcut_runs (id,conversation_id,run_id,rendered_content,action,status,created_at) values ('shortcut-run','conversation','queued-run','queued shortcut','prompt','accepted',?)`, now); err != nil {
		t.Fatalf("insert shortcut run: %v", err)
	}
	if _, err := server.db.Exec(`insert into tasks (id,project_id,title,description,priority,position,status,created_at,updated_at) values ('task','project','task','description','normal',1,'running',?,?)`, now, now); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at) values ('task-run','task','conversation','queued-run',1,'queued','prompt','criteria','',?)`, now); err != nil {
		t.Fatalf("insert task run: %v", err)
	}
	config := server.config
	server.Close()
	recovered, err := New(context.Background(), config)
	if err != nil {
		t.Fatalf("restart server: %v", err)
	}
	t.Cleanup(recovered.Close)
	var runningStatus, queuedStatus, conversationStatus, eventType, shortcutStatus, taskStatus, taskRunStatus string
	var interruptedEvents int
	if err := recovered.db.QueryRow(`select status from runs where id='running-run'`).Scan(&runningStatus); err != nil {
		t.Fatalf("read recovered running run: %v", err)
	}
	if err := recovered.db.QueryRow(`select status from runs where id='queued-run'`).Scan(&queuedStatus); err != nil {
		t.Fatalf("read recovered queued run: %v", err)
	}
	if err := recovered.db.QueryRow(`select status from conversations where id='conversation'`).Scan(&conversationStatus); err != nil {
		t.Fatalf("read recovered conversation: %v", err)
	}
	if err := recovered.db.QueryRow(`select type from events where run_id='queued-run' order by created_at desc limit 1`).Scan(&eventType); err != nil {
		t.Fatalf("read recovery event: %v", err)
	}
	if err := recovered.db.QueryRow(`select count(*) from events where conversation_id='conversation' and type='run.interrupted'`).Scan(&interruptedEvents); err != nil {
		t.Fatalf("count recovery events: %v", err)
	}
	if err := recovered.db.QueryRow(`select status from shortcut_runs where id='shortcut-run'`).Scan(&shortcutStatus); err != nil {
		t.Fatalf("read recovered shortcut run: %v", err)
	}
	if err := recovered.db.QueryRow(`select status from tasks where id='task'`).Scan(&taskStatus); err != nil {
		t.Fatalf("read recovered task: %v", err)
	}
	if err := recovered.db.QueryRow(`select status from task_runs where id='task-run'`).Scan(&taskRunStatus); err != nil {
		t.Fatalf("read recovered task run: %v", err)
	}
	if runningStatus != "interrupted" || queuedStatus != "interrupted" || shortcutStatus != "interrupted" || taskStatus != taskActionRequired || taskRunStatus != "interrupted" || conversationStatus != "idle" || eventType != "run.interrupted" || interruptedEvents != 2 {
		t.Fatalf("unexpected recovery state: running=%q queued=%q shortcut=%q task=%q taskRun=%q conversation=%q event=%q events=%d", runningStatus, queuedStatus, shortcutStatus, taskStatus, taskRunStatus, conversationStatus, eventType, interruptedEvents)
	}
}

func TestNewReleasesRunningConversationWithoutRun(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','running',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	config := server.config
	server.Close()
	recovered, err := New(context.Background(), config)
	if err != nil {
		t.Fatalf("restart server: %v", err)
	}
	t.Cleanup(recovered.Close)
	var status string
	if err := recovered.db.QueryRow(`select status from conversations where id='conversation'`).Scan(&status); err != nil {
		t.Fatalf("read recovered conversation: %v", err)
	}
	if status != "idle" {
		t.Fatalf("orphaned running conversation was not released: %q", status)
	}
}

func TestClearConversationStopsIdleClaudeSessionAndRejectsOldMessages(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,claude_initialized,agent_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','claude-code','00000000-0000-4000-8000-000000000000','wsl-local','full_control','idle','full_control',1,1,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	oldSession := newIdleAgentSession()
	server.mu.Lock()
	server.sessions["conversation"] = &activeAgentSession{agent: oldSession}
	server.mu.Unlock()

	cleared := httptest.NewRecorder()
	server.routes().ServeHTTP(cleared, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/clear", nil))
	if cleared.Code != http.StatusCreated {
		t.Fatalf("clear conversation status: %d body=%s", cleared.Code, cleared.Body.String())
	}
	var fresh Conversation
	if err := json.NewDecoder(cleared.Body).Decode(&fresh); err != nil {
		t.Fatalf("decode fresh conversation: %v", err)
	}
	if fresh.ID == "conversation" || fresh.AgentID != "claude-code" || fresh.PermissionMode != "full_control" || fresh.AgentSessionID == "" || fresh.AgentSessionID == "00000000-0000-4000-8000-000000000000" {
		t.Fatalf("unexpected fresh conversation: %#v", fresh)
	}
	select {
	case <-oldSession.Done():
	case <-time.After(time.Second):
		t.Fatal("clear did not stop the old Claude session")
	}

	var oldCurrent, freshCurrent bool
	if err := server.db.QueryRow(`select is_current from conversations where id='conversation'`).Scan(&oldCurrent); err != nil {
		t.Fatalf("read old conversation: %v", err)
	}
	if err := server.db.QueryRow(`select is_current from conversations where id=?`, fresh.ID).Scan(&freshCurrent); err != nil {
		t.Fatalf("read fresh conversation: %v", err)
	}
	if oldCurrent || !freshCurrent {
		t.Fatalf("unexpected current flags: old=%t fresh=%t", oldCurrent, freshCurrent)
	}

	oldMessage := httptest.NewRecorder()
	server.routes().ServeHTTP(oldMessage, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"must not run"}`)))
	if oldMessage.Code != http.StatusConflict {
		t.Fatalf("old conversation message status: %d body=%s", oldMessage.Code, oldMessage.Body.String())
	}
}

func TestClearConversationDoesNotBlockActivationWhileStoppingOldSession(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','claude-code','00000000-0000-4000-8000-000000000000','wsl-local','full_control','idle','full_control',1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	oldSession := newBlockingStopAgentSession()
	server.runner = blockingStreamingRunner{session: oldSession}
	released := false
	defer func() {
		if !released {
			close(oldSession.releaseStop)
		}
	}()
	server.mu.Lock()
	server.sessions["conversation"] = &activeAgentSession{agent: oldSession}
	server.mu.Unlock()

	clearDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/clear", nil))
		clearDone <- response
	}()
	select {
	case <-oldSession.stopEntered:
	case <-time.After(time.Second):
		t.Fatal("clear did not begin stopping the old session")
	}

	activationDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/activate", nil))
		activationDone <- response
	}()
	select {
	case response := <-activationDone:
		if response.Code != http.StatusOK {
			t.Fatalf("activation status: %d body=%s", response.Code, response.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("activation remained blocked by session cleanup")
	}

	var currentID string
	if err := server.db.QueryRow(`select id from conversations where project_id='project' and is_current=1`).Scan(&currentID); err != nil {
		t.Fatalf("read current conversation: %v", err)
	}
	if currentID != "conversation" {
		t.Fatalf("activated conversation is not current: %q", currentID)
	}
	server.mu.Lock()
	stopping := server.sessions["conversation"] != nil && server.sessions["conversation"].stopping
	server.mu.Unlock()
	if !stopping {
		t.Fatal("old session was not marked stopping before the lifecycle lock was released")
	}
	oldMessage := httptest.NewRecorder()
	server.routes().ServeHTTP(oldMessage, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"must not restart while stopping"}`)))
	if oldMessage.Code != http.StatusConflict {
		t.Fatalf("reactivated stopping conversation message status: %d body=%s", oldMessage.Code, oldMessage.Body.String())
	}

	close(oldSession.releaseStop)
	released = true
	if response := <-clearDone; response.Code != http.StatusCreated {
		t.Fatalf("clear status: %d body=%s", response.Code, response.Body.String())
	}
}

func TestDeleteConversationRemovesHistoryAndStopsSession(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','claude-code','00000000-0000-4000-8000-000000000000','wsl-local','approval_required','idle','approval_required',1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into messages (id,conversation_id,role,content,created_at) values ('message','conversation','user','deleted text',?)`, now); err != nil {
		t.Fatalf("insert message: %v", err)
	}
	oldSession := newIdleAgentSession()
	server.mu.Lock()
	server.sessions["conversation"] = &activeAgentSession{agent: oldSession}
	server.mu.Unlock()

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/conversations/conversation", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete conversation status: %d body=%s", response.Code, response.Body.String())
	}
	select {
	case <-oldSession.Done():
	case <-time.After(time.Second):
		t.Fatal("delete did not stop the old agent session")
	}
	var exists bool
	if err := server.db.QueryRow(`select exists(select 1 from conversations where id='conversation')`).Scan(&exists); err != nil {
		t.Fatalf("query conversation: %v", err)
	}
	if exists {
		t.Fatal("conversation row still exists after delete")
	}
	if err := server.db.QueryRow(`select exists(select 1 from messages where id='message')`).Scan(&exists); err != nil {
		t.Fatalf("query message: %v", err)
	}
	if exists {
		t.Fatal("message row still exists after delete")
	}
	history := httptest.NewRecorder()
	server.routes().ServeHTTP(history, httptest.NewRequest(http.MethodGet, "/api/projects/project/conversations", nil))
	if history.Code != http.StatusOK {
		t.Fatalf("list history status: %d body=%s", history.Code, history.Body.String())
	}
	var page conversationListPage
	if err := json.NewDecoder(history.Body).Decode(&page); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("history still shows deleted conversation: %#v", page.Items)
	}
}

func TestDeleteConversationRejectsRunningAndMissing(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,is_current,created_at) values ('running','project','00000000-0000-4000-8000-000000000000','running',1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}

	running := httptest.NewRecorder()
	server.routes().ServeHTTP(running, httptest.NewRequest(http.MethodDelete, "/api/conversations/running", nil))
	if running.Code != http.StatusConflict {
		t.Fatalf("delete running conversation status: %d body=%s", running.Code, running.Body.String())
	}
	missing := httptest.NewRecorder()
	server.routes().ServeHTTP(missing, httptest.NewRequest(http.MethodDelete, "/api/conversations/absent", nil))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("delete missing conversation status: %d body=%s", missing.Code, missing.Body.String())
	}
}

func TestDeleteConversationRejectsOrchestration(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Reject orchestration delete")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'queued','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,conversation_id,created_at,updated_at) values ('job','','','',?,?,?)`, conversationID, now, now); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/conversations/"+conversationID, nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("delete orchestration conversation status: %d body=%s", response.Code, response.Body.String())
	}
}

func TestDeleteProjectConversationsRemovesAllDeletable(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	for index, item := range []struct{ id, status string }{
		{id: "conversation-a", status: "idle"},
		{id: "conversation-b", status: "archived"},
	} {
		if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,is_current,created_at) values (?,?,?,?,?,?)`, item.id, "project", fmt.Sprintf("00000000-0000-4000-8000-%012d", index), item.status, 0, now); err != nil {
			t.Fatalf("insert conversation %s: %v", item.id, err)
		}
	}
	if _, err := server.db.Exec(`insert into tasks (id,project_id,title,last_task_run_id,created_at,updated_at) values ('task','project','Task','task-run',?,?)`, now, now); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at) values ('task-run','task','conversation-a',1,'completed','prompt','', '',?)`, now); err != nil {
		t.Fatalf("insert task run: %v", err)
	}
	for _, item := range []struct{ id, conversationID, scheduledTaskID string }{
		{id: "notif-a", conversationID: "conversation-a"},
		{id: "notif-b", conversationID: "conversation-b"},
		{id: "notif-scheduled", conversationID: "conversation-a", scheduledTaskID: "scheduled-task"},
	} {
		if _, err := server.db.Exec(`insert into notifications (id,type,project_id,conversation_id,scheduled_task_id,title,body,action_url,created_at) values (?,?,?,?,?,?,?,?,?)`,
			item.id, "task.done", "project", item.conversationID, item.scheduledTaskID, "标题", "正文", "/projects/project/conversations/"+item.conversationID, now); err != nil {
			t.Fatalf("insert notification %s: %v", item.id, err)
		}
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/project/conversations", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("delete all conversations status: %d body=%s", response.Code, response.Body.String())
	}
	var result struct {
		Deleted int `json:"deleted"`
		Skipped int `json:"skipped"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("decode delete result: %v", err)
	}
	if result.Deleted != 2 || result.Skipped != 0 {
		t.Fatalf("unexpected delete result: %+v", result)
	}
	var count int
	if err := server.db.QueryRow(`select count(*) from conversations where project_id='project'`).Scan(&count); err != nil {
		t.Fatalf("count conversations: %v", err)
	}
	if count != 0 {
		t.Fatalf("conversations still exist after bulk delete: %d", count)
	}
	var conversationID sql.NullString
	if err := server.db.QueryRow(`select conversation_id from task_runs where id='task-run'`).Scan(&conversationID); err != nil {
		t.Fatalf("load task run after bulk delete: %v", err)
	}
	if conversationID.Valid {
		t.Fatalf("task run conversation reference was not cleared: %q", conversationID.String)
	}
	var lastRunID sql.NullString
	if err := server.db.QueryRow(`select last_task_run_id from tasks where id='task'`).Scan(&lastRunID); err != nil {
		t.Fatalf("load task last run after bulk delete: %v", err)
	}
	if !lastRunID.Valid || lastRunID.String != "task-run" {
		t.Fatalf("task last run pointer was not preserved: %#v", lastRunID)
	}
	// 指向被删会话的通知一起清掉；定时任务通知的目标仍有效，保留。
	if err := server.db.QueryRow(`select count(*) from notifications where id in ('notif-a','notif-b')`).Scan(&count); err != nil {
		t.Fatalf("count conversation notifications: %v", err)
	}
	if count != 0 {
		t.Fatalf("notifications targeting deleted conversations still exist: %d", count)
	}
	if err := server.db.QueryRow(`select count(*) from notifications where id='notif-scheduled'`).Scan(&count); err != nil {
		t.Fatalf("count scheduled notification: %v", err)
	}
	if count != 1 {
		t.Fatalf("scheduled-task notification was removed with its conversation: %d", count)
	}
}

func TestDeleteProjectConversationsDoesNotWaitForSessionStop(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle',1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	blocking := newBlockingStopAgentSession()
	server.mu.Lock()
	server.sessions["conversation"] = &activeAgentSession{agent: blocking}
	server.mu.Unlock()

	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recorder := httptest.NewRecorder()
		server.routes().ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "/api/projects/project/conversations", nil))
		response <- recorder
	}()
	var recorder *httptest.ResponseRecorder
	select {
	case recorder = <-response:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("bulk delete waited for a blocking session stop")
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("bulk delete status: %d body=%s", recorder.Code, recorder.Body.String())
	}
	select {
	case <-blocking.stopEntered:
	case <-time.After(time.Second):
		t.Fatal("bulk delete did not start stopping the session")
	}
	close(blocking.releaseStop)
	select {
	case <-blocking.Done():
	case <-time.After(time.Second):
		t.Fatal("blocking session did not finish after release")
	}
}

func TestDeleteProjectConversationsSkipsOrchestration(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Delete project conversations")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,is_current,created_at) values ('conversation-2','project','00000000-0000-4000-8000-000000000001','idle',0,?)`, now); err != nil {
		t.Fatalf("insert conversation 2: %v", err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'queued','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,conversation_id,created_at,updated_at) values ('job','','','',?,?,?)`, conversationID, now, now); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/"+projectID+"/conversations", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("delete all conversations status: %d body=%s", response.Code, response.Body.String())
	}
	var result struct {
		Deleted int `json:"deleted"`
		Skipped int `json:"skipped"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("decode delete result: %v", err)
	}
	if result.Deleted != 1 || result.Skipped != 1 {
		t.Fatalf("unexpected delete result: %+v", result)
	}
	var count int
	if err := server.db.QueryRow(`select count(*) from conversations where project_id=?`, projectID).Scan(&count); err != nil {
		t.Fatalf("count conversations: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected only the orchestration conversation to remain, got %d", count)
	}
}

func TestDeleteProjectConversationsRejectsRunning(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	for index, item := range []struct{ id, status string }{
		{id: "conversation-a", status: "idle"},
		{id: "conversation-running", status: "running"},
	} {
		if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,is_current,created_at) values (?,?,?,?,?,?)`, item.id, "project", fmt.Sprintf("00000000-0000-4000-8000-%012d", index), item.status, 0, now); err != nil {
			t.Fatalf("insert conversation %s: %v", item.id, err)
		}
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/project/conversations", nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("bulk delete with running conversation status: %d body=%s", response.Code, response.Body.String())
	}
	// The idle conversation must not be deleted when the batch is rejected.
	var count int
	if err := server.db.QueryRow(`select count(*) from conversations where project_id='project'`).Scan(&count); err != nil {
		t.Fatalf("count conversations: %v", err)
	}
	if count != 2 {
		t.Fatalf("bulk delete removed conversations despite rejection: %d", count)
	}
}

func TestTaskDispatchRejectsConversationClearedAfterRequestStarted(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Do not cross the clear boundary")

	cleared := httptest.NewRecorder()
	server.routes().ServeHTTP(cleared, httptest.NewRequest(http.MethodPost, "/api/conversations/"+conversationID+"/clear", nil))
	if cleared.Code != http.StatusCreated {
		t.Fatalf("clear status: %d body=%s", cleared.Code, cleared.Body.String())
	}
	var fresh Conversation
	if err := json.NewDecoder(cleared.Body).Decode(&fresh); err != nil {
		t.Fatalf("decode fresh conversation: %v", err)
	}

	dispatch := httptest.NewRecorder()
	server.routes().ServeHTTP(dispatch, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/dispatch", bytes.NewBufferString(`{"conversationId":"`+conversationID+`"}`)))
	if dispatch.Code != http.StatusConflict {
		t.Fatalf("stale dispatch status: %d body=%s", dispatch.Code, dispatch.Body.String())
	}
	var messages, taskRuns int
	if err := server.db.QueryRow(`select count(*) from messages where conversation_id=?`, fresh.ID).Scan(&messages); err != nil {
		t.Fatalf("count fresh messages: %v", err)
	}
	if err := server.db.QueryRow(`select count(*) from task_runs where task_id=?`, taskID).Scan(&taskRuns); err != nil {
		t.Fatalf("count task runs: %v", err)
	}
	if messages != 0 || taskRuns != 0 {
		t.Fatalf("stale dispatch crossed clear boundary: messages=%d taskRuns=%d", messages, taskRuns)
	}
}

func TestNewWithRunnerDoesNotRequireClaudeApprovalHook(t *testing.T) {
	allowedRoot := t.TempDir()
	server, err := NewWithRunner(context.Background(), Config{
		DatabasePath: filepath.Join(t.TempDir(), "auto.db"),
		AllowedRoot:  allowedRoot,
		ApprovalHook: filepath.Join(t.TempDir(), "does-not-exist"),
	}, runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil }))
	if err != nil {
		t.Fatalf("create server with a non-Claude runner: %v", err)
	}
	t.Cleanup(server.Close)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects", jsonBody(t, map[string]string{"path": allowedRoot})))
	if response.Code != http.StatusCreated {
		t.Fatalf("create project with a non-Claude runner status: %d body=%s", response.Code, response.Body.String())
	}
}

func TestIsLocalWebOrigin(t *testing.T) {
	for _, test := range []struct {
		origin string
		valid  bool
	}{
		{origin: "http://127.0.0.1:5173", valid: true},
		{origin: "http://localhost:5174", valid: true},
		{origin: "https://localhost:8443", valid: true},
		{origin: "http://example.com:5173", valid: false},
		{origin: "not-a-url", valid: false},
	} {
		if actual := isLocalWebOrigin(test.origin); actual != test.valid {
			t.Fatalf("origin %q validity: got %t want %t", test.origin, actual, test.valid)
		}
	}
}

func TestCloseCancelsAndWaitsForActiveRunner(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	started := make(chan struct{})
	stopped := make(chan struct{})
	server.runner = runnerFunc(func(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
		close(started)
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	})
	server.wslRunner = server.runner

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/messages", bytes.NewBufferString(`{"content":"start"}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("start run status: %d body=%s", response.Code, response.Body.String())
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("runner did not start")
	}
	server.Close()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("server close did not cancel the active runner")
	}
}

func TestStopCompletedRunIsIdempotent(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at,completed_at) values ('run','conversation','completed',?,?)`, now, now); err != nil {
		t.Fatalf("insert completed run: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/runs/run/stop", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("stop completed run status: %d body=%s", response.Code, response.Body.String())
	}
	var result map[string]string
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("decode completed run response: %v", err)
	}
	if result["status"] != "completed" {
		t.Fatalf("unexpected completed run response: %q", result["status"])
	}
}

func TestTaskCreationValidatesInput(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectID := "project"
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,?,?,?,?)`, projectID, projectID, filepath.Join(t.TempDir(), projectID), "wsl-local", "main", true, now); err != nil {
		t.Fatalf("insert %s: %v", projectID, err)
	}
	handler := server.routes()

	invalid := httptest.NewRecorder()
	handler.ServeHTTP(invalid, httptest.NewRequest(http.MethodPost, "/api/projects/project/tasks", bytes.NewBufferString(`{"title":"missing fields"}`)))
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid task status: %d body=%s", invalid.Code, invalid.Body.String())
	}

	createTaskForTest(t, handler, "project", "Create API")
	createTaskForTest(t, handler, "project", "Create UI")
}

func TestMigrateTasksRemovesLegacyExecutionModeColumn(t *testing.T) {
	server := newTestServer(t)
	if _, err := server.db.Exec(`alter table tasks add column execution_mode text not null default 'manual'`); err != nil {
		t.Fatalf("add legacy execution mode: %v", err)
	}
	if err := server.migrateTasks(context.Background()); err != nil {
		t.Fatalf("remove legacy execution mode: %v", err)
	}
	rows, err := server.db.Query(`pragma table_info(tasks)`)
	if err != nil {
		t.Fatalf("inspect task schema: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatalf("read task schema: %v", err)
		}
		if name == "execution_mode" {
			t.Fatal("legacy execution_mode column remains")
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate task schema: %v", err)
	}
}

func TestMigrateTasksRemovesLegacyAcceptanceCriteriaColumn(t *testing.T) {
	server := newTestServer(t)
	// 模拟旧库：手工加回已删除的 acceptance_criteria 列，再跑迁移应被移除。
	if _, err := server.db.Exec(`alter table tasks add column acceptance_criteria text not null default ''`); err != nil {
		t.Fatalf("add legacy acceptance criteria: %v", err)
	}
	if err := server.migrateTasks(context.Background()); err != nil {
		t.Fatalf("remove legacy acceptance criteria: %v", err)
	}
	rows, err := server.db.Query(`pragma table_info(tasks)`)
	if err != nil {
		t.Fatalf("inspect task schema: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatalf("read task schema: %v", err)
		}
		if name == "acceptance_criteria" {
			t.Fatal("legacy acceptance_criteria column remains")
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate task schema: %v", err)
	}
}

func TestTaskExposesActiveOrchestrationReviewStatus(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	taskID := createTaskForTest(t, server.routes(), "project", "Review visibility")
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,policy_snapshot,created_at,updated_at) values ('job','project',?,1,'checking',9,'{}',?,?)`, taskID, now, now); err != nil {
		t.Fatalf("insert checking job: %v", err)
	}
	task, err := server.taskByID(context.Background(), taskID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if task.OrchestrationStatus != "checking" || task.OrchestrationUpdatedAt == nil {
		t.Fatalf("orchestration visibility status=%q updated=%v", task.OrchestrationStatus, task.OrchestrationUpdatedAt)
	}

	stop := server.keepOrchestrationReviewAlive(context.Background(), OrchestrationJob{ID: "job", TaskID: taskID, LeaseToken: 9})
	stop()
	var updated time.Time
	if err := server.db.QueryRow(`select updated_at from task_orchestration_jobs where id='job'`).Scan(&updated); err != nil {
		t.Fatalf("load review heartbeat: %v", err)
	}
	if updated.Before(now) {
		t.Fatalf("heartbeat did not update review activity: %s before %s", updated, now)
	}
}

func TestOrchestrationReviewSinkStreamsTextAndAccumulatesJSON(t *testing.T) {
	var streamed []string
	sink := &orchestrationReviewSink{onText: func(content string) { streamed = append(streamed, content) }}
	sink.AssistantText("{\"verdict\":", "")
	sink.AssistantText("\"pass\"}", "")
	sink.AssistantText("   ", "")
	if got := sink.String(); got != "{\"verdict\":\"pass\"}" {
		t.Fatalf("review output=%q", got)
	}
	if !reflect.DeepEqual(streamed, []string{"{\"verdict\":", "\"pass\"}"}) {
		t.Fatalf("streamed output=%q", streamed)
	}
}

func TestAutomaticOrchestrationIntegratesVerifiedTaskToDev(t *testing.T) {
	server := newTestServer(t)
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-b", "main"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test User"}} {
		command := exec.Command("git", args...)
		command.Dir = repo
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("baseline\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "README.md"}, {"commit", "-m", "baseline"}} {
		command := exec.Command("git", args...)
		command.Dir = repo
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,?,?,1,?)`, repo, server.localRunnerID(), "main", now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle',0,1,?)`, now); err != nil {
		t.Fatal(err)
	}
	server.runner = runnerFunc(func(_ context.Context, request AgentRunRequest, sink AgentRunSink) error {
		if strings.Contains(request.Prompt, "独立代码审查") {
			sink.AssistantText(`{"verdict":"pass","blockingFindings":[],"nonBlockingFindings":[],"acceptanceCoverage":["implemented"],"testGaps":[],"reviewedCommit":"`+mustGitHead(t, request.ProjectPath)+`"}`, "")
			return nil
		}
		return os.WriteFile(filepath.Join(request.ProjectPath, "implemented.txt"), []byte("done\n"), 0o600)
	})
	_, err := server.db.Exec(`insert into project_orchestration_configs (project_id,enabled,main_branch,dev_branch,verification_commands,max_fix_rounds,frozen_reason,updated_at) values ('project',1,'main','dev','["ls"]',3,'',?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	taskID := createTaskForTest(t, server.routes(), "project", "Implement file")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/enqueue", nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("enqueue: %d body=%s", response.Code, response.Body.String())
	}
	deadline := time.Now().Add(10 * time.Second)
	var status string
	for time.Now().Before(deadline) {
		if err := server.db.QueryRow(`select status from task_orchestration_jobs where task_id=?`, taskID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == "awaiting_main" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if status != "awaiting_main" {
		var reason string
		_ = server.db.QueryRow(`select last_error from task_orchestration_jobs where task_id=?`, taskID).Scan(&reason)
		t.Fatalf("job status=%q reason=%q", status, reason)
	}
	var branch string
	if err := server.db.QueryRow(`select task_branch from git_task_records where job_id=(select id from task_orchestration_jobs where task_id=?)`, taskID).Scan(&branch); err != nil {
		t.Fatalf("load task branch: %v", err)
	}
	if !strings.HasPrefix(branch, "自动编排-") {
		t.Fatalf("task branch = %q, want automatic orchestration branch", branch)
	}
	var orchestrationConversationID, taskRunConversationID string
	if err := server.db.QueryRow(`select conversation_id from git_task_records where job_id=(select id from task_orchestration_jobs where task_id=?)`, taskID).Scan(&orchestrationConversationID); err != nil {
		t.Fatalf("load orchestration conversation: %v", err)
	}
	if err := server.db.QueryRow(`select conversation_id from task_runs where task_id=? order by sequence desc limit 1`, taskID).Scan(&taskRunConversationID); err != nil {
		t.Fatalf("load task run conversation: %v", err)
	}
	if orchestrationConversationID == "" || taskRunConversationID != orchestrationConversationID || orchestrationConversationID == "conversation" {
		t.Fatalf("task run must use its dedicated conversation: record=%q task_run=%q", orchestrationConversationID, taskRunConversationID)
	}
	var isCurrent bool
	if err := server.db.QueryRow(`select is_current from conversations where id=?`, orchestrationConversationID).Scan(&isCurrent); err != nil {
		t.Fatalf("load orchestration conversation state: %v", err)
	}
	if isCurrent {
		t.Fatal("orchestration conversation must not replace the current conversation")
	}
	output, err := server.gitOutput(context.Background(), repo, "show", branch+":implemented.txt")
	if err != nil || strings.TrimSpace(output) != "done" {
		t.Fatalf("task branch missing implementation: output=%q err=%v", output, err)
	}
}

func TestOrchestrationConfigSelectsAgent(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPut, "/api/projects/project/orchestration/config", strings.NewReader(`{"enabled":false,"mainBranch":"main","agentId":"codex","verificationCommands":["true"],"maxFixRounds":3}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("save config: %d body=%s", response.Code, response.Body.String())
	}
	cfg, err := server.orchestrationConfig(context.Background(), "project")
	if err != nil || cfg.AgentID != "codex" {
		t.Fatalf("load config agent=%q err=%v", cfg.AgentID, err)
	}
	invalid := httptest.NewRecorder()
	server.routes().ServeHTTP(invalid, httptest.NewRequest(http.MethodPut, "/api/projects/project/orchestration/config", strings.NewReader(`{"enabled":false,"mainBranch":"main","agentId":"other","verificationCommands":["true"],"maxFixRounds":3}`)))
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid agent status=%d body=%s", invalid.Code, invalid.Body.String())
	}
	emptyCommands := httptest.NewRecorder()
	server.routes().ServeHTTP(emptyCommands, httptest.NewRequest(http.MethodPut, "/api/projects/project/orchestration/config", strings.NewReader(`{"enabled":true,"mainBranch":"main","agentId":"codex","verificationCommands":[],"maxFixRounds":3}`)))
	if emptyCommands.Code != http.StatusOK {
		t.Fatalf("enabled config without verification commands status=%d body=%s", emptyCommands.Code, emptyCommands.Body.String())
	}
	disabledEmptyCommands := httptest.NewRecorder()
	server.routes().ServeHTTP(disabledEmptyCommands, httptest.NewRequest(http.MethodPut, "/api/projects/project/orchestration/config", strings.NewReader(`{"enabled":false,"mainBranch":"main","agentId":"codex","verificationCommands":[],"maxFixRounds":3}`)))
	if disabledEmptyCommands.Code != http.StatusOK {
		t.Fatalf("disabled config without verification commands status=%d body=%s", disabledEmptyCommands.Code, disabledEmptyCommands.Body.String())
	}
}

// TestOrchestrationConfigPersistsDevBranch guards the dev branch field of the
// settings panel: saving must update the column of an existing row, not only
// insert it, and an omitted or empty value must fall back to the default.
func TestOrchestrationConfigPersistsDevBranch(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatal(err)
	}
	save := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPut, "/api/projects/project/orchestration/config", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, request)
		return response
	}
	storedDevBranch := func() string {
		t.Helper()
		var branch string
		if err := server.db.QueryRow(`select dev_branch from project_orchestration_configs where project_id='project'`).Scan(&branch); err != nil {
			t.Fatalf("load stored dev branch: %v", err)
		}
		return branch
	}
	// A project that never saved a policy reports the schema default, otherwise
	// the panel would round-trip an empty branch back into the first save.
	cfg, err := server.orchestrationConfig(context.Background(), "project")
	if err != nil || cfg.DevBranch != "dev" {
		t.Fatalf("unsaved config dev branch=%q err=%v", cfg.DevBranch, err)
	}
	if response := save(`{"enabled":false,"mainBranch":"main","devBranch":"develop","agentId":"codex","verificationCommands":["true"],"maxFixRounds":3}`); response.Code != http.StatusOK {
		t.Fatalf("create config: %d body=%s", response.Code, response.Body.String())
	}
	if branch := storedDevBranch(); branch != "develop" {
		t.Fatalf("created dev branch=%q", branch)
	}
	// The dev branch is the regression: the update branch of the upsert used to
	// drop it, so a later save never reached the column.
	if response := save(`{"enabled":false,"mainBranch":"main","devBranch":"integration","agentId":"codex","verificationCommands":["true"],"maxFixRounds":3}`); response.Code != http.StatusOK {
		t.Fatalf("update config: %d body=%s", response.Code, response.Body.String())
	}
	if branch := storedDevBranch(); branch != "integration" {
		t.Fatalf("updated dev branch=%q", branch)
	}
	// The panel renders the value it loads back from the API, so the saved value
	// must also survive the read path that feeds it, with the field name the web
	// client decodes.
	if loaded, err := server.orchestrationConfig(context.Background(), "project"); err != nil || loaded.DevBranch != "integration" {
		t.Fatalf("reloaded dev branch=%q err=%v", loaded.DevBranch, err)
	}
	getConfig := httptest.NewRecorder()
	server.routes().ServeHTTP(getConfig, httptest.NewRequest(http.MethodGet, "/api/projects/project/orchestration/config", nil))
	if getConfig.Code != http.StatusOK || !strings.Contains(getConfig.Body.String(), `"devBranch":"integration"`) {
		t.Fatalf("get config: %d body=%s", getConfig.Code, getConfig.Body.String())
	}
	if response := save(`{"enabled":false,"mainBranch":"main","agentId":"codex","verificationCommands":["true"],"maxFixRounds":3}`); response.Code != http.StatusOK {
		t.Fatalf("save without dev branch: %d body=%s", response.Code, response.Body.String())
	}
	if branch := storedDevBranch(); branch != "dev" {
		t.Fatalf("defaulted dev branch=%q", branch)
	}
	if response := save(`{"enabled":false,"mainBranch":"main","devBranch":"bad branch","agentId":"codex","verificationCommands":["true"],"maxFixRounds":3}`); response.Code != http.StatusBadRequest {
		t.Fatalf("invalid dev branch status=%d body=%s", response.Code, response.Body.String())
	}
	if branch := storedDevBranch(); branch != "dev" {
		t.Fatalf("dev branch changed after a rejected save: %q", branch)
	}
}

func TestOrchestrationConversationUsesConfiguredAgent(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	project := Project{ID: "project", Name: "project", Path: t.TempDir(), Runner: server.localRunnerID(), GitBranch: "main", CreatedAt: now}
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,?,?,1,?)`, project.ID, project.Name, project.Path, project.Runner, project.GitBranch, now); err != nil {
		t.Fatal(err)
	}
	conversationID, err := server.createOrchestrationConversation(context.Background(), project, Task{ID: "task", Title: "Run with Codex"}, OrchestrationConfig{AgentID: "codex"})
	if err != nil {
		t.Fatalf("create orchestration conversation: %v", err)
	}
	var agentID, permissionMode string
	var isCurrent bool
	if err := server.db.QueryRow(`select agent_id,permission_mode,is_current from conversations where id=?`, conversationID).Scan(&agentID, &permissionMode, &isCurrent); err != nil {
		t.Fatal(err)
	}
	if agentID != "codex" || permissionMode != "workspace_write" || isCurrent {
		t.Fatalf("conversation agent=%q permission=%q isCurrent=%v", agentID, permissionMode, isCurrent)
	}
}

// 长中文任务名不能按字节截断，否则会话列表里会出现半个多字节字符（乱码）。
func TestOrchestrationConversationTitleTruncatesByRunes(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	project := Project{ID: "project", Name: "project", Path: t.TempDir(), Runner: server.localRunnerID(), GitBranch: "main", CreatedAt: now}
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,?,?,1,?)`, project.ID, project.Name, project.Path, project.Runner, project.GitBranch, now); err != nil {
		t.Fatal(err)
	}
	seq := 0
	titleFor := func(taskTitle string) string {
		t.Helper()
		seq++
		conversationID, err := server.createOrchestrationConversation(context.Background(), project, Task{ID: strconv.Itoa(seq), Title: taskTitle}, OrchestrationConfig{AgentID: "claude-code"})
		if err != nil {
			t.Fatalf("create orchestration conversation for %q: %v", taskTitle, err)
		}
		var title string
		if err := server.db.QueryRow(`select title from conversations where id=?`, conversationID).Scan(&title); err != nil {
			t.Fatal(err)
		}
		if !utf8.ValidString(title) {
			t.Fatalf("title for %q is not valid UTF-8: %q", taskTitle, title)
		}
		return title
	}
	room := orchestrationConversationTitleLimit - utf8.RuneCountInString(orchestrationConversationTitlePrefix)
	longTaskTitle := strings.Repeat("中文任务名", 40)
	longTitle := titleFor(longTaskTitle)
	if got := utf8.RuneCountInString(longTitle); got != orchestrationConversationTitleLimit {
		t.Fatalf("long title has %d runes, want %d: %q", got, orchestrationConversationTitleLimit, longTitle)
	}
	// 截断后的标题必须是任务标题前 room 个字符的原样拼接，而不是其中任意位置被切开的字节。
	if want := orchestrationConversationTitlePrefix + string([]rune(longTaskTitle)[:room]); longTitle != want {
		t.Fatalf("long title = %q, want %q", longTitle, want)
	}
	if got := titleFor("修复登录超时"); got != orchestrationConversationTitlePrefix+"修复登录超时" {
		t.Fatalf("short title = %q, want it preserved", got)
	}
}

// rune 截断的边界行为：正好等于上限时原样返回，超限时按字符切。
func TestTruncateRunes(t *testing.T) {
	cases := []struct {
		name, in string
		limit    int
		want     string
	}{
		{name: "under limit", in: "修复登录超时", limit: 80, want: "修复登录超时"},
		{name: "exactly limit", in: "修复登录", limit: 4, want: "修复登录"},
		{name: "over limit", in: "修复登录超时", limit: 4, want: "修复登录"},
		{name: "never splits a rune", in: "修复登录超时", limit: 5, want: "修复登录超"},
		{name: "counts runes not bytes", in: "a修b复c", limit: 3, want: "a修b"},
		{name: "four byte rune", in: "修🚀复", limit: 2, want: "修🚀"},
		{name: "ascii", in: "orchestrate", limit: 5, want: "orche"},
		{name: "zero limit", in: "修复", limit: 0, want: ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := truncateRunes(testCase.in, testCase.limit)
			if got != testCase.want {
				t.Fatalf("truncateRunes(%q, %d) = %q, want %q", testCase.in, testCase.limit, got, testCase.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("truncateRunes(%q, %d) = %q is not valid UTF-8", testCase.in, testCase.limit, got)
			}
		})
	}
}

func TestPostOrchestrationMessageBroadcastsWithoutRunEvent(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Broadcast orchestration message")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'checking','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,conversation_id,created_at,updated_at) values ('job','','','',?,?,?)`, conversationID, now, now); err != nil {
		t.Fatal(err)
	}
	sub := &subscriber{send: make(chan []byte, 1)}
	server.mu.Lock()
	server.subscribers[conversationID] = map[*websocket.Conn]*subscriber{nil: sub}
	server.mu.Unlock()

	server.postOrchestrationMessage(context.Background(), OrchestrationJob{ID: "job"}, "verification passed")
	select {
	case payload := <-sub.send:
		var event Event
		if err := json.Unmarshal(payload, &event); err != nil {
			t.Fatalf("decode broadcast event: %v", err)
		}
		if event.Type != "assistant.message" || event.RunID != "" {
			t.Fatalf("broadcast event=%#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("orchestration message was not broadcast")
	}
	var messages, events int
	if err := server.db.QueryRow(`select count(*) from messages where conversation_id=?`, conversationID).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if err := server.db.QueryRow(`select count(*) from events where conversation_id=?`, conversationID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if messages != 1 || events != 0 {
		t.Fatalf("messages=%d events=%d, want one durable message and no invalid run event", messages, events)
	}
}

func TestOrchestrationConversationRejectsExternalMessages(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Reject external orchestration message")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'queued','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,conversation_id,created_at,updated_at) values ('job','','','',?,?,?)`, conversationID, now, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/"+conversationID+"/messages", strings.NewReader(`{"content":"do not interrupt"}`)))
	if response.Code != http.StatusConflict {
		t.Fatalf("send to orchestration conversation: %d body=%s", response.Code, response.Body.String())
	}
}

func TestConversationEndpointsReportOrchestrationFlag(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Mark orchestration conversation")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'queued','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,conversation_id,created_at,updated_at) values ('job','','','',?,?,?)`, conversationID, now, now); err != nil {
		t.Fatal(err)
	}
	list := httptest.NewRecorder()
	server.routes().ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/conversations", nil))
	if list.Code != http.StatusOK {
		t.Fatalf("list conversations: %d body=%s", list.Code, list.Body.String())
	}
	var page conversationListPage
	if err := json.Unmarshal(list.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode conversation list: %v", err)
	}
	var matched bool
	for _, item := range page.Items {
		if item.ID == conversationID {
			matched = true
			if !item.IsOrchestration {
				t.Fatal("list endpoint must mark orchestration conversations")
			}
		}
	}
	if !matched {
		t.Fatal("orchestration conversation missing from list")
	}
	detail := httptest.NewRecorder()
	server.routes().ServeHTTP(detail, httptest.NewRequest(http.MethodGet, "/api/conversations/"+conversationID+"?limit=1", nil))
	if detail.Code != http.StatusOK {
		t.Fatalf("get conversation: %d body=%s", detail.Code, detail.Body.String())
	}
	var payload struct {
		Conversation Conversation `json:"conversation"`
	}
	if err := json.Unmarshal(detail.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode conversation detail: %v", err)
	}
	if !payload.Conversation.IsOrchestration {
		t.Fatal("detail endpoint must mark orchestration conversations")
	}
}

func TestOrchestrationConversationRejectsExternalRunStop(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Reject external orchestration stop")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'implementing','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,conversation_id,created_at,updated_at) values ('job','','','',?,?,?)`, conversationID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run',?,'running',?)`, conversationID, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/runs/run/stop", nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("stop orchestration run: %d body=%s", response.Code, response.Body.String())
	}
}

func TestResumeCommittedOrchestrationTaskKeepsTaskAwaitingReview(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Resume committed orchestration")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update tasks set status='awaiting_review' where id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,human_decision,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'needs_human',7,'按当前方案重试','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,task_commit_sha,conversation_id,created_at,updated_at) values ('job','','branch','worktree','commit','',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/resume", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("resume: %d body=%s", response.Code, response.Body.String())
	}
	assertTaskStatus(t, server, taskID, taskAwaitingReview)
}

func TestVerificationCommandArgsUsePlatformShell(t *testing.T) {
	tests := []struct {
		goos       string
		wantBinary string
		wantArgs   []string
	}{
		{goos: "windows", wantBinary: "powershell.exe", wantArgs: []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "npm test"}},
		{goos: "linux", wantBinary: "sh", wantArgs: []string{"-lc", "npm test"}},
	}
	for _, test := range tests {
		binary, args := verificationCommandArgs(test.goos, "npm test")
		if binary != test.wantBinary || !reflect.DeepEqual(args, test.wantArgs) {
			t.Fatalf("verification command for %s = %q %q, want %q %q", test.goos, binary, args, test.wantBinary, test.wantArgs)
		}
	}
}

func TestParseOrchestrationReviewExtractsJSONFromAgentNarration(t *testing.T) {
	commit := "abc123"
	output := "审查完成，以下是结果：\n```json\n{\"verdict\":\"pass\",\"blockingFindings\":[],\"nonBlockingFindings\":[],\"acceptanceCoverage\":[\"README updated\"],\"testGaps\":[],\"reviewedCommit\":\"abc123\"}\n```\n无需额外操作。"
	review, err := parseOrchestrationReview(output, commit)
	if err != nil {
		t.Fatalf("parse narrated review: %v", err)
	}
	if review.Verdict != "pass" || review.ReviewedCommit != commit {
		t.Fatalf("review=%#v", review)
	}
}

func TestParseOrchestrationReviewRejectsUnstructuredAgentOutput(t *testing.T) {
	if _, err := parseOrchestrationReview("README 已更新，建议提交改动。", "abc123"); err == nil {
		t.Fatal("expected unstructured review output to be rejected")
	}
}

func TestRetryOrchestrationJobAllowsConfiguredRepairRoundsAfterInitialAttempt(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Retry limit")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,attempt,lease_token,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'checking',3,7,'{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	server.orchestrationMu.Lock()
	server.orchestrationActive[projectID] = true
	server.orchestrationMu.Unlock()
	server.retryOrchestrationJob(context.Background(), OrchestrationJob{ID: "job", ProjectID: projectID, TaskID: taskID, Status: orchestrationChecking, Attempt: 3, LeaseToken: 7}, OrchestrationConfig{MaxFixRounds: 3}, errors.New("review failed"))
	var status string
	if err := server.db.QueryRow(`select status from task_orchestration_jobs where id='job'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationQueued {
		t.Fatalf("status after third repair round=%q, want queued", status)
	}
}

func TestOrchestrationResumeUsesExistingWorktreeWhenProjectWorktreeIsDirty(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	server.runner = runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil })
	taskID := createTaskForTest(t, server.routes(), projectID, "Resume isolated worktree")
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "README.md", "baseline\n")
	runGitForTest(t, repo, "add", "README.md")
	runGitForTest(t, repo, "commit", "-m", "baseline")
	base := mustGitHead(t, repo)
	worktree := filepath.Join(t.TempDir(), "task-worktree")
	runGitForTest(t, repo, "worktree", "add", "-b", "task-resume", worktree, base)
	writeGitTestFile(t, repo, "local-note.txt", "leave the main worktree dirty\n")
	if _, err := server.db.Exec(`update projects set path=?,runner=? where id=?`, repo, server.localRunnerID(), projectID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskActionRequired, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,attempt,lease_token,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'queued',4,1,'{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,created_at,updated_at) values ('job',?,?,?, ?,?)`, base, "task-resume", worktree, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into project_orchestration_leases (project_id,token,owner_id,expires_at,updated_at) values (?,1,?,?,?)`, projectID, server.orchestrationOwner, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := server.prepareAndDispatchOrchestrationJob(context.Background(), OrchestrationJob{ID: "job", ProjectID: projectID, TaskID: taskID, Status: orchestrationQueued, Attempt: 4, LeaseToken: 1}, OrchestrationConfig{ProjectID: projectID, MainBranch: "main", AgentID: "claude-code", VerificationCommands: []string{"git status --porcelain"}}); err != nil {
		t.Fatalf("resume with existing worktree: %v", err)
	}
	var status string
	var attempt int
	if err := server.db.QueryRow(`select status,attempt from task_orchestration_jobs where id='job'`).Scan(&status, &attempt); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationImplementing || attempt != 5 {
		t.Fatalf("resumed job status=%q attempt=%d, want implementing attempt 5", status, attempt)
	}
}

func TestAutomaticOrchestrationFirstDispatchAllowsDirtyProjectWorktree(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	server.runner = runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil })
	taskID := createTaskForTest(t, server.routes(), projectID, "First dispatch with dirty worktree")
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "README.md", "baseline\n")
	runGitForTest(t, repo, "add", "README.md")
	runGitForTest(t, repo, "commit", "-m", "baseline")
	// The task runs in an isolated worktree created from the committed main SHA,
	// so uncommitted or untracked changes in the project worktree must not block
	// the first dispatch of automatic orchestration.
	writeGitTestFile(t, repo, "local-note.txt", "leave the main worktree dirty\n")
	if _, err := server.db.Exec(`update projects set path=?,runner=? where id=?`, repo, server.localRunnerID(), projectID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskTodo, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,attempt,lease_token,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'queued',0,1,'{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into project_orchestration_leases (project_id,token,owner_id,expires_at,updated_at) values (?,1,?,?,?)`, projectID, server.orchestrationOwner, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := server.prepareAndDispatchOrchestrationJob(context.Background(), OrchestrationJob{ID: "job", ProjectID: projectID, TaskID: taskID, Status: orchestrationQueued, Attempt: 0, LeaseToken: 1}, OrchestrationConfig{ProjectID: projectID, MainBranch: "main", AgentID: "claude-code", VerificationCommands: []string{"git status --porcelain"}}); err != nil {
		t.Fatalf("first dispatch with dirty project worktree: %v", err)
	}
	var status string
	if err := server.db.QueryRow(`select status from task_orchestration_jobs where id='job'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationImplementing {
		t.Fatalf("job status=%q, want %q", status, orchestrationImplementing)
	}
	var worktree string
	if err := server.db.QueryRow(`select worktree_path from git_task_records where job_id='job'`).Scan(&worktree); err != nil {
		t.Fatalf("load task worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "README.md")); err != nil {
		t.Fatalf("task worktree missing baseline: %v", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "local-note.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dirty main worktree file leaked into task worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "local-note.txt")); err != nil {
		t.Fatalf("main worktree dirty file was disturbed: %v", err)
	}
}

func TestAutomaticOrchestrationCompletesPipelineWithDirtyProjectWorktree(t *testing.T) {
	server := newTestServer(t)
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-b", "main"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test User"}} {
		command := exec.Command("git", args...)
		command.Dir = repo
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("baseline\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "README.md"}, {"commit", "-m", "baseline"}} {
		command := exec.Command("git", args...)
		command.Dir = repo
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	// 主工作区在入队前就存在未提交/未跟踪改动，自动编排必须在隔离
	// worktree 中跑完全部流水线，且不得触碰 main 的脏改动。
	writeGitTestFile(t, repo, "local-note.txt", "leave the main worktree dirty\n")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,?,?,1,?)`, repo, server.localRunnerID(), "main", now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','idle',0,1,?)`, now); err != nil {
		t.Fatal(err)
	}
	server.runner = runnerFunc(func(_ context.Context, request AgentRunRequest, sink AgentRunSink) error {
		if strings.Contains(request.Prompt, "独立代码审查") {
			sink.AssistantText(`{"verdict":"pass","blockingFindings":[],"nonBlockingFindings":[],"acceptanceCoverage":["implemented"],"testGaps":[],"reviewedCommit":"`+mustGitHead(t, request.ProjectPath)+`"}`, "")
			return nil
		}
		return os.WriteFile(filepath.Join(request.ProjectPath, "implemented.txt"), []byte("done\n"), 0o600)
	})
	if _, err := server.db.Exec(`insert into project_orchestration_configs (project_id,enabled,main_branch,dev_branch,verification_commands,max_fix_rounds,frozen_reason,updated_at) values ('project',1,'main','dev','["ls"]',3,'',?)`, now); err != nil {
		t.Fatal(err)
	}
	taskID := createTaskForTest(t, server.routes(), "project", "Implement with dirty main")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/enqueue", nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("enqueue: %d body=%s", response.Code, response.Body.String())
	}
	deadline := time.Now().Add(10 * time.Second)
	var status string
	for time.Now().Before(deadline) {
		if err := server.db.QueryRow(`select status from task_orchestration_jobs where task_id=?`, taskID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == "awaiting_main" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if status != "awaiting_main" {
		var reason string
		_ = server.db.QueryRow(`select last_error from task_orchestration_jobs where task_id=?`, taskID).Scan(&reason)
		t.Fatalf("job status=%q reason=%q, want awaiting_main", status, reason)
	}
	var branch string
	if err := server.db.QueryRow(`select task_branch from git_task_records where job_id=(select id from task_orchestration_jobs where task_id=?)`, taskID).Scan(&branch); err != nil {
		t.Fatalf("load task branch: %v", err)
	}
	output, err := server.gitOutput(context.Background(), repo, "show", branch+":implemented.txt")
	if err != nil || strings.TrimSpace(output) != "done" {
		t.Fatalf("task branch missing implementation: output=%q err=%v", output, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "local-note.txt")); err != nil {
		t.Fatalf("main worktree dirty file was disturbed: %v", err)
	}
}

func TestWindowsPowerShellVerificationCommandRunsLS(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific verification command")
	}
	cmd := newVerificationCommand(context.Background(), "ls | Out-Null")
	cmd.Dir = t.TempDir()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Windows verification command failed: %v: %s", err, output)
	}
}

func TestAutomaticOrchestrationBranchUsesDateAndTaskShortID(t *testing.T) {
	branch := automaticOrchestrationBranch(time.Date(2026, time.August, 12, 0, 0, 0, 0, time.UTC), "12345678-90ab-cdef")
	if branch != "自动编排-20260812-12345678" {
		t.Fatalf("branch = %q", branch)
	}
}

func TestAutomaticOrchestrationDoesNotRunVerificationBeforeImplementation(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "README.md", "initial\n")
	runGitForTest(t, repo, "add", "README.md")
	runGitForTest(t, repo, "commit", "-m", "initial")
	if _, err := server.db.Exec(`update projects set path=?,runner=? where id=?`, repo, server.localRunnerID(), projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into project_orchestration_configs (project_id,enabled,main_branch,dev_branch,verification_commands,max_fix_rounds,frozen_reason,updated_at) values (?,1,'main','dev','["false"]',1,'',?)`, projectID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	server.runner = runnerFunc(func(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	server.runnerRegistry.register(server.localRunnerID(), server.runner, server.wslLocalMeta())
	taskID := createTaskForTest(t, server.routes(), projectID, "Implementation starts before verification")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/enqueue", nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("enqueue: %d body=%s", response.Code, response.Body.String())
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("implementation did not start; verification ran before the agent")
	}
	var baselineRuns int
	if err := server.db.QueryRow(`select count(*) from verification_runs verification join task_orchestration_jobs job on job.id=verification.job_id where job.task_id=? and verification.phase='baseline'`, taskID).Scan(&baselineRuns); err != nil {
		t.Fatal(err)
	}
	if baselineRuns != 0 {
		t.Fatalf("baseline verification runs=%d want 0", baselineRuns)
	}
	stop := httptest.NewRecorder()
	server.routes().ServeHTTP(stop, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/stop", nil))
	if stop.Code != http.StatusNoContent {
		t.Fatalf("stop: %d body=%s", stop.Code, stop.Body.String())
	}
}

func TestOrchestrationResumeClearsProjectFreezeAndPreservesExecutionIntentAttempts(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Resume blocked orchestration")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into project_orchestration_configs (project_id,enabled,main_branch,dev_branch,verification_commands,max_fix_rounds,frozen_reason,updated_at) values (?,0,'main','dev','[]',3,'verification failed',?)`, projectID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,attempt,lease_token,last_error,human_decision,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'needs_human',4,7,'verification failed','按当前方案重试','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/resume", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("resume: %d body=%s", response.Code, response.Body.String())
	}
	var status, frozen, lastError, policySnapshot string
	var attempt int
	if err := server.db.QueryRow(`select status,attempt,last_error,policy_snapshot from task_orchestration_jobs where id='job'`).Scan(&status, &attempt, &lastError, &policySnapshot); err != nil {
		t.Fatal(err)
	}
	if err := server.db.QueryRow(`select frozen_reason from project_orchestration_configs where project_id=?`, projectID).Scan(&frozen); err != nil {
		t.Fatal(err)
	}
	var cfg OrchestrationConfig
	if err := json.Unmarshal([]byte(policySnapshot), &cfg); err != nil {
		t.Fatalf("decode updated policy snapshot: %v", err)
	}
	if status != orchestrationQueued || attempt != 4 || cfg.MaxFixRounds < 5 || frozen != "" || lastError != "" {
		t.Fatalf("resume must preserve execution intent numbering and refresh retry budget: status=%q attempt=%d maxFixRounds=%d frozen=%q lastError=%q", status, attempt, cfg.MaxFixRounds, frozen, lastError)
	}
}

func TestOrchestrationResumeRestoresAttemptFromExistingExecutionIntents(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Recover legacy resume attempt")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into project_orchestration_configs (project_id,enabled,main_branch,dev_branch,verification_commands,max_fix_rounds,frozen_reason,updated_at) values (?,0,'main','dev','[]',3,'blocked',?)`, projectID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,attempt,lease_token,last_error,human_decision,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'needs_human',0,7,'previous failure','按当前方案重试','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 4; attempt++ {
		if _, err := server.db.Exec(`insert into task_execution_intents (id,job_id,phase,attempt,status,created_at,updated_at) values (?,?, 'implementation',?,'completed',?,?)`, fmt.Sprintf("intent-%d", attempt), "job", attempt, now, now); err != nil {
			t.Fatal(err)
		}
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/resume", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("resume: %d body=%s", response.Code, response.Body.String())
	}
	var attempt int
	var policySnapshot string
	if err := server.db.QueryRow(`select attempt,policy_snapshot from task_orchestration_jobs where id='job'`).Scan(&attempt, &policySnapshot); err != nil {
		t.Fatal(err)
	}
	var cfg OrchestrationConfig
	if err := json.Unmarshal([]byte(policySnapshot), &cfg); err != nil {
		t.Fatal(err)
	}
	if attempt != 4 || cfg.MaxFixRounds < 5 {
		t.Fatalf("legacy recovery attempt=%d maxFixRounds=%d, want attempt 4 with room for attempt 5", attempt, cfg.MaxFixRounds)
	}
}

func TestOrchestrationResumeDoesNotExpandRetryBudgetBeyondMaximum(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Cap manual recovery retry budget")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,attempt,lease_token,last_error,human_decision,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'needs_human',10,7,'failure','按当前方案重试','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/resume", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("resume: %d body=%s", response.Code, response.Body.String())
	}
	var policySnapshot string
	if err := server.db.QueryRow(`select policy_snapshot from task_orchestration_jobs where id='job'`).Scan(&policySnapshot); err != nil {
		t.Fatal(err)
	}
	var cfg OrchestrationConfig
	if err := json.Unmarshal([]byte(policySnapshot), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.MaxFixRounds != maxOrchestrationFixRounds {
		t.Fatalf("manual recovery maxFixRounds=%d, want %d", cfg.MaxFixRounds, maxOrchestrationFixRounds)
	}
}

func TestOrchestrationFailureUsesAgentFailureReason(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Preserve agent failure reason")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskActionRequired, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,attempt,lease_token,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'implementing',1,7,'{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,created_at,updated_at) values ('job','','branch','worktree',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run',?,'failed',?)`, conversationID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_execution_intents (id,job_id,phase,attempt,run_id,status,created_at,updated_at) values ('intent','job','implementation',1,'run','started',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at,finished_at) values ('task-run',?,?, 'run',1,'failed','prompt','criteria','任务执行失败，请查看任务日志后重试。：Claude execution error: api_error',?,?)`, taskID, conversationID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into project_orchestration_leases (project_id,token,owner_id,expires_at,updated_at) values (?,7,?,?,?)`, projectID, server.orchestrationOwner, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	job := OrchestrationJob{ID: "job", ProjectID: projectID, TaskID: taskID, Status: orchestrationImplementing, Attempt: 1, LeaseToken: 7}
	server.completeOrchestrationImplementation(context.Background(), job, OrchestrationConfig{MaxFixRounds: 1})
	var status, lastError string
	if err := server.db.QueryRow(`select status,last_error from task_orchestration_jobs where id='job'`).Scan(&status, &lastError); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationQueued || lastError != "Claude execution error: api_error" {
		t.Fatalf("status=%q lastError=%q, want queued with agent failure reason", status, lastError)
	}
}

func TestStopOrchestrationJobPreservesWorktreeAndAllowsRestart(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Stop active orchestration")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into project_orchestration_configs (project_id,enabled,main_branch,dev_branch,verification_commands,max_fix_rounds,frozen_reason,updated_at) values (?,1,'main','dev','[]',3,'previous failure',?)`, projectID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,last_error,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'implementing',7,'previous failure','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,created_at,updated_at) values ('job','base','自动编排-20260812-12345678','D:/worktrees/job',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/stop", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("stop: %d body=%s", response.Code, response.Body.String())
	}
	var status, worktree, lastError string
	if err := server.db.QueryRow(`select job.status,record.worktree_path,job.last_error from task_orchestration_jobs job join git_task_records record on record.job_id=job.id where job.id='job'`).Scan(&status, &worktree, &lastError); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationStopped || worktree != "D:/worktrees/job" || lastError != "previous failure" {
		t.Fatalf("stopped job=%q worktree=%q lastError=%q", status, worktree, lastError)
	}
	assertTaskStatus(t, server, taskID, taskActionRequired)

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/resume", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("restart: %d body=%s", response.Code, response.Body.String())
	}
	if err := server.db.QueryRow(`select status,last_error from task_orchestration_jobs where id='job'`).Scan(&status, &lastError); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationQueued || lastError != "" {
		t.Fatalf("restarted job status=%q lastError=%q", status, lastError)
	}
}

func TestCleanupOrchestrationResourcesWaitsForWorkerAndStopsUnmergedJob(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Clean stopped orchestration resources")
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "README.md", "baseline\n")
	runGitForTest(t, repo, "add", "README.md")
	runGitForTest(t, repo, "commit", "-m", "baseline")
	base := mustGitHead(t, repo)
	worktree := filepath.Join(t.TempDir(), "task-worktree")
	runGitForTest(t, repo, "worktree", "add", "-b", "cleanup-task", worktree, base)
	if _, err := server.db.Exec(`update projects set path=? where id=?`, repo, projectID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('cleanup-job',?,?,1,'needs_human','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,created_at,updated_at) values ('cleanup-job',?,?,?, ?,?)`, base, "cleanup-task", worktree, now, now); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	server.orchestrationMu.Lock()
	server.orchestrationDone["cleanup-job"] = done
	server.orchestrationMu.Unlock()
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(done)
	}()

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/cleanup", strings.NewReader(`{"confirmUnmerged":true}`)))
	if response.Code != http.StatusNoContent {
		t.Fatalf("cleanup: %d body=%s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(worktree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree still exists or could not be inspected: %v", err)
	}
	var status, recordedWorktree string
	var cleanedAt sql.NullTime
	if err := server.db.QueryRow(`select job.status,record.worktree_path,record.resources_cleaned_at from task_orchestration_jobs job join git_task_records record on record.job_id=job.id where job.id='cleanup-job'`).Scan(&status, &recordedWorktree, &cleanedAt); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationStopped || recordedWorktree != "" || !cleanedAt.Valid {
		t.Fatalf("cleanup state status=%q worktree=%q cleaned=%v", status, recordedWorktree, cleanedAt.Valid)
	}
}

func TestIsWorktreeHandleInUseError(t *testing.T) {
	for _, test := range []struct {
		err  error
		want bool
	}{
		{errors.New("git worktree: exit status 255: error: failed to delete 'D:/worktree': Permission denied"), true},
		{errors.New("remove failed: Access is denied"), true},
		{errors.New("worktree is being used by another process"), true},
		{errors.New("git worktree: exit status 128"), false},
	} {
		if got := isWorktreeHandleInUseError(test.err); got != test.want {
			t.Fatalf("isWorktreeHandleInUseError(%q)=%v, want %v", test.err, got, test.want)
		}
	}
}

func TestRemoveOrphanedOrchestrationWorktreeRemovesOnlyExpectedPath(t *testing.T) {
	repoParent := t.TempDir()
	repo := filepath.Join(repoParent, "project")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	projectID, jobID := "project-id", "job-id"
	worktree := filepath.Join(repoParent, ".auto-worktrees", projectID, jobID)
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	writeGitTestFile(t, worktree, "orphan.txt", "residual\n")
	if err := removeOrphanedOrchestrationWorktree(repo, worktree, projectID, jobID); err != nil {
		t.Fatalf("remove orphaned worktree: %v", err)
	}
	if _, err := os.Stat(worktree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphaned worktree remains: %v", err)
	}

	outside := filepath.Join(repoParent, "unrelated")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := removeOrphanedOrchestrationWorktree(repo, outside, projectID, jobID); err == nil {
		t.Fatal("expected unsafe orphaned worktree path to be rejected")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("unsafe path should not be removed: %v", err)
	}
}

func TestIsExpectedOrchestrationWorktree(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	expected := filepath.Join(filepath.Dir(repo), ".auto-worktrees", "project-id", "job-id")
	if !isExpectedOrchestrationWorktree(repo, expected, "project-id", "job-id") {
		t.Fatal("expected automatic worktree path to be accepted")
	}
	for _, path := range []string{
		filepath.Join(filepath.Dir(repo), ".auto-worktrees", "project-id", "another-job"),
		filepath.Join(filepath.Dir(repo), ".auto-worktrees", "project-id", "job-id", "nested"),
		filepath.Join(filepath.Dir(repo), "unrelated"),
	} {
		if isExpectedOrchestrationWorktree(repo, path, "project-id", "job-id") {
			t.Fatalf("unexpected worktree path accepted: %q", path)
		}
	}
}

func TestOrchestrationWorktreeNoLongerExists(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-worktree")
	if !orchestrationWorktreeNoLongerExists(missing) {
		t.Fatal("missing worktree should be reported as removed")
	}
	existing := t.TempDir()
	if orchestrationWorktreeNoLongerExists(existing) {
		t.Fatal("existing worktree should not be reported as removed")
	}
	if orchestrationWorktreeNoLongerExists("") {
		t.Fatal("empty worktree path should not be reported as removed")
	}
}

func TestStoppedOrchestrationJobIsSkippedByScheduler(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	stoppedTaskID := createTaskForTest(t, server.routes(), projectID, "Stopped orchestration")
	queuedTaskID := createTaskForTest(t, server.routes(), projectID, "Queued orchestration")
	now := time.Now().UTC()
	for _, job := range []struct {
		id, taskID, status string
		position           int
	}{
		{"stopped", stoppedTaskID, orchestrationStopped, 1},
		{"queued", queuedTaskID, orchestrationQueued, 2},
	} {
		if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values (?,?,?,?,?,'{}',?,?)`, job.id, projectID, job.taskID, job.position, job.status, now, now); err != nil {
			t.Fatal(err)
		}
	}
	job, err := server.nextOrchestrationJob(context.Background(), projectID)
	if err != nil {
		t.Fatal(err)
	}
	if job == nil || job.ID != "queued" {
		t.Fatalf("next job=%#v, want queued job", job)
	}
}

func TestListOrchestrationJobsReturnsWorktreePath(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "List worktree")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'paused','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,created_at,updated_at) values ('job','','自动编排-20260812-12345678','D:/worktrees/job',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/orchestration", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list: %d body=%s", response.Code, response.Body.String())
	}
	var jobs []OrchestrationJob
	if err := json.Unmarshal(response.Body.Bytes(), &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].WorktreePath != "D:/worktrees/job" {
		t.Fatalf("jobs=%#v", jobs)
	}
}

func TestListOrchestrationBatchesUsesSingleSQLiteConnection(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "List batch")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into orchestration_batches (id,project_id,name,conversation_strategy,started_at,created_at,updated_at) values ('batch',?,'Batch','new',?,?,?)`, projectID, now, now, now); err != nil {
		t.Fatalf("insert batch: %v", err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,batch_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?, 'batch',1,'queued','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatalf("insert batch job: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects/"+projectID+"/orchestration/batches", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list batches: %d body=%s", response.Code, response.Body.String())
	}
	var batches []OrchestrationBatch
	if err := json.Unmarshal(response.Body.Bytes(), &batches); err != nil {
		t.Fatalf("decode batches: %v", err)
	}
	if len(batches) != 1 || batches[0].TaskCount != 1 || batches[0].Status != "active" {
		t.Fatalf("batches=%#v", batches)
	}
}

func TestCompletedOrchestrationBatchNotificationIsClaimedOnce(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	server.config.RemoteCloudURL = "https://cloud.example.com"
	server.config.RemoteCloudToken = "test-token"
	taskID := createTaskForTest(t, server.routes(), projectID, "Batch notification")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into orchestration_batches (id,project_id,name,conversation_strategy,started_at,created_at,updated_at) values ('batch-notification',?,'Batch notification','new',?,?,?)`, projectID, now, now, now); err != nil {
		t.Fatalf("insert batch: %v", err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,batch_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job-notification',?,?,'batch-notification',1,'done','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatalf("insert batch job: %v", err)
	}
	server.notifyCompletedOrchestrationBatchByID("batch-notification", projectID, conversationID)
	server.notifyCompletedOrchestrationBatchByID("batch-notification", projectID, conversationID)
	var notified bool
	if err := server.db.QueryRow(`select completion_notified_at is not null from orchestration_batches where id='batch-notification'`).Scan(&notified); err != nil {
		t.Fatalf("load notification claim: %v", err)
	}
	if !notified {
		t.Fatal("completed batch notification was not claimed")
	}
	var events int
	if err := server.db.QueryRow(`select count(*) from remote_outbox where type='project.batch_completed'`).Scan(&events); err != nil {
		t.Fatalf("count batch completion events: %v", err)
	}
	if events != 1 {
		t.Fatalf("batch completion events=%d, want 1", events)
	}
}

func TestOrchestrationResumeMakesNeedsHumanTaskDispatchable(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Resume checking task")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into project_orchestration_configs (project_id,enabled,main_branch,dev_branch,verification_commands,max_fix_rounds,frozen_reason,updated_at) values (?,0,'main','dev','[]',3,'test failed',?)`, projectID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`update tasks set status='awaiting_review' where id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,last_error,human_decision,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'needs_human',7,'test failed','修复验证命令后重试','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/resume", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("resume: %d body=%s", response.Code, response.Body.String())
	}
	assertTaskStatus(t, server, taskID, taskActionRequired)
}

func TestOrchestrationResumeNeedsNewDecisionAfterAnotherFailure(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Need another decision")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,last_error,human_decision,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'implementing',7,'first failure','first decision','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	server.failOrchestrationJob(context.Background(), OrchestrationJob{ID: "job", ProjectID: projectID, TaskID: taskID, LeaseToken: 7}, errors.New("second failure"))
	var decision string
	if err := server.db.QueryRow(`select human_decision from task_orchestration_jobs where id='job'`).Scan(&decision); err != nil {
		t.Fatal(err)
	}
	if decision != "" {
		t.Fatalf("failure must clear the previous decision, got %q", decision)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/resume", nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("resume without a new decision: %d body=%s", response.Code, response.Body.String())
	}
}

func TestSubmitOrchestrationDecisionResumesNeedsHumanJobAtomically(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Submit decision")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,last_error,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'needs_human',7,'failure','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/decision", bytes.NewBufferString(`{"decision":"Use the fallback provider."}`)))
	if response.Code != http.StatusNoContent {
		t.Fatalf("submit decision: %d body=%s", response.Code, response.Body.String())
	}
	var status, decision string
	if err := server.db.QueryRow(`select status,human_decision from task_orchestration_jobs where id='job'`).Scan(&status, &decision); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationQueued || decision != "Use the fallback provider." {
		t.Fatalf("job status=%q decision=%q", status, decision)
	}
}

func TestSubmitOrchestrationDecisionDoesNotResumeStoppedJob(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Stopped decision")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'stopped','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/decision", bytes.NewBufferString(`{"decision":"Do not restart."}`)))
	if response.Code != http.StatusConflict {
		t.Fatalf("submit decision to stopped job: %d body=%s", response.Code, response.Body.String())
	}
	var status string
	if err := server.db.QueryRow(`select status from task_orchestration_jobs where id='job'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationStopped {
		t.Fatalf("stopped job was resumed: %q", status)
	}
}

func TestOrchestrationTargetBranchUsesJobSnapshot(t *testing.T) {
	if got := orchestrationTargetBranch("project", `{"mainBranch":"release/2026.08"}`); got != "release/2026.08" {
		t.Fatalf("target branch=%q", got)
	}
	if got := orchestrationTargetBranch("project", `{}`); got != "main" {
		t.Fatalf("legacy target branch=%q", got)
	}
}

func TestOrchestrationConfigForLegacyJobKeepsMainAndUsesCurrentVerification(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into project_orchestration_configs (project_id,enabled,main_branch,agent_id,dev_branch,verification_commands,max_fix_rounds,frozen_reason,updated_at) values (?,1,'release/current','codex','dev','["go test ./..."]',5,'',?)`, projectID, now); err != nil {
		t.Fatal(err)
	}
	cfg, err := server.orchestrationConfigForJob(context.Background(), projectID, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MainBranch != "main" || cfg.AgentID != "claude-code" || len(cfg.VerificationCommands) != 1 || cfg.VerificationCommands[0] != "go test ./..." {
		t.Fatalf("legacy job config=%#v", cfg)
	}
}

func TestOrchestrationPauseStopsAnActiveJob(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Pause active orchestration")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'implementing',7,'{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/pause", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("pause active job: %d body=%s", response.Code, response.Body.String())
	}
	var status string
	if err := server.db.QueryRow(`select status from task_orchestration_jobs where id='job'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationPaused {
		t.Fatalf("paused job status=%q", status)
	}
}

func TestOrchestrationResumePausedCheckingTaskMakesItDispatchable(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Resume paused checking task")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update tasks set status='awaiting_review' where id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'paused',7,'{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/resume", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("resume: %d body=%s", response.Code, response.Body.String())
	}
	assertTaskStatus(t, server, taskID, taskActionRequired)
}

func TestPauseOrchestrationJobCancelsActiveWorker(t *testing.T) {
	server := newTestServer(t)
	cancelled := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	server.orchestrationMu.Lock()
	server.orchestrationCancels["job"] = func() { cancel(); close(cancelled) }
	server.orchestrationMu.Unlock()
	server.cancelOrchestrationJob("job")
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("orchestration worker was not cancelled")
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("orchestration cancellation callback was not invoked")
	}
}

func TestEnqueueTaskIsIdempotentForAnExistingJob(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Idempotent orchestration enqueue")
	task, err := server.taskByID(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	cfg := OrchestrationConfig{ProjectID: projectID, Enabled: true, AgentID: "claude-code", MainBranch: "main", VerificationCommands: []string{"true"}, MaxFixRounds: 1}
	first, err := server.enqueueTask(context.Background(), task, cfg)
	if err != nil {
		t.Fatalf("first enqueue: %v", err)
	}
	second, err := server.enqueueTask(context.Background(), task, cfg)
	if err != nil {
		t.Fatalf("second enqueue: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("idempotent enqueue returned %q, want %q", second.ID, first.ID)
	}
	var count int
	if err := server.db.QueryRow(`select count(*) from task_orchestration_jobs where task_id=?`, taskID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("job count=%d, want 1", count)
	}
}

func TestIndependentReviewIntentIsPersistedBeforeAgentStarts(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Persist review intent")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,attempt,lease_token,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'checking',2,7,'{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	job := OrchestrationJob{ID: "job", ProjectID: projectID, TaskID: taskID, Attempt: 2, LeaseToken: 7}
	intentID, err := server.beginIndependentReviewIntent(context.Background(), job, "abc123")
	if err != nil {
		t.Fatalf("begin review intent: %v", err)
	}
	var phase, intentStatus, sha, verificationStatus string
	if err := server.db.QueryRow(`select intent.phase,intent.status,intent.reviewed_sha,verification.status from task_execution_intents intent join verification_runs verification on verification.id=intent.id where intent.id=?`, intentID).Scan(&phase, &intentStatus, &sha, &verificationStatus); err != nil {
		t.Fatal(err)
	}
	if phase != "review" || intentStatus != "running" || sha != "abc123" || verificationStatus != "running" {
		t.Fatalf("review intent phase=%q status=%q sha=%q verification=%q", phase, intentStatus, sha, verificationStatus)
	}
}

func TestWaitForOrchestrationJobShutdownWaitsForWorker(t *testing.T) {
	server := newTestServer(t)
	done := make(chan struct{})
	server.orchestrationMu.Lock()
	server.orchestrationDone["job"] = done
	server.orchestrationMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := server.waitForOrchestrationJobShutdown(ctx, "job"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait error=%v, want deadline exceeded", err)
	}
	close(done)
	if err := server.waitForOrchestrationJobShutdown(context.Background(), "job"); err != nil {
		t.Fatalf("wait after worker exit: %v", err)
	}
}

func TestOrchestrationDependencyAcceptsMergedPredecessor(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	predecessorID := createTaskForTest(t, server.routes(), projectID, "Integrated predecessor")
	dependentID := createTaskForTest(t, server.routes(), projectID, "Dependent task")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_dependencies (task_id,predecessor_task_id,created_at) values (?,?,?)`, dependentID, predecessorID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`update tasks set status='awaiting_review' where id=?`, predecessorID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('predecessor-job',?,?,1,'released_to_main','{}',?,?)`, projectID, predecessorID, now, now); err != nil {
		t.Fatal(err)
	}
	tx, err := server.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	err = server.validateTaskDispatchTx(context.Background(), tx, TaskRun{TaskID: dependentID, ConversationID: conversationID}, Conversation{ProjectID: projectID, ID: conversationID}, true)
	if err != nil {
		t.Fatalf("merged predecessor should unblock orchestrated task: %v", err)
	}
}

func TestValidateTaskDispatchTxRejectsAwaitingReviewUnderOrchestration(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Tx guarded task")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskAwaitingReview, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'paused','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	tx, err := server.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	err = server.validateTaskDispatchTx(context.Background(), tx, TaskRun{TaskID: taskID, ConversationID: conversationID}, Conversation{ProjectID: projectID, ID: conversationID}, false)
	if err == nil {
		t.Fatal("validateTaskDispatchTx allowed awaiting-review task under orchestration")
	}
	if !strings.Contains(err.Error(), "自动编排尚未结束此任务") {
		t.Fatalf("validateTaskDispatchTx error = %v", err)
	}
}

func TestOrchestrationAwaitingMainRejectsManualAndBatchReview(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Awaiting main merge")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update tasks set status='awaiting_review' where id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'awaiting_main','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}

	manual := httptest.NewRecorder()
	server.routes().ServeHTTP(manual, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/review", bytes.NewBufferString(`{"action":"accept"}`)))
	if manual.Code != http.StatusConflict {
		t.Fatalf("manual review status=%d body=%s", manual.Code, manual.Body.String())
	}

	batch := httptest.NewRecorder()
	server.routes().ServeHTTP(batch, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/tasks/review-all", bytes.NewBufferString(`{}`)))
	if batch.Code != http.StatusOK {
		t.Fatalf("batch review status=%d body=%s", batch.Code, batch.Body.String())
	}
	var result struct{ Accepted, Skipped, Total int }
	if err := json.NewDecoder(batch.Body).Decode(&result); err != nil {
		t.Fatalf("decode batch review: %v", err)
	}
	if result.Accepted != 0 || result.Skipped != 1 || result.Total != 1 {
		t.Fatalf("batch review result=%+v", result)
	}
	assertTaskStatus(t, server, taskID, taskAwaitingReview)

	if _, err := server.db.Exec(`update task_orchestration_jobs set status='integrated_to_dev' where id='job'`); err != nil {
		t.Fatal(err)
	}
	legacyManual := httptest.NewRecorder()
	server.routes().ServeHTTP(legacyManual, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/review", bytes.NewBufferString(`{"action":"accept"}`)))
	if legacyManual.Code != http.StatusConflict {
		t.Fatalf("legacy manual review status=%d body=%s", legacyManual.Code, legacyManual.Body.String())
	}
}

func TestMergeTaskBranchToMainAndRecordsMerge(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-b", "main"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test User"}} {
		command := exec.Command("git", args...)
		command.Dir = repo
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("baseline\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("git", "add", "README.md")
	command.Dir = repo
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v: %s", err, output)
	}
	command = exec.Command("git", "commit", "-m", "baseline")
	command.Dir = repo
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v: %s", err, output)
	}
	branch := "自动编排-20260812-12345678"
	for _, args := range [][]string{{"checkout", "-b", branch}} {
		command := exec.Command("git", args...)
		command.Dir = repo
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "implemented.txt"), []byte("done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "implemented.txt"}, {"commit", "-m", "task implementation"}, {"checkout", "main"}} {
		command := exec.Command("git", args...)
		command.Dir = repo
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "main-only.txt"), []byte("main change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "main-only.txt"}, {"commit", "-m", "main change"}} {
		command := exec.Command("git", args...)
		command.Dir = repo
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	readCommit := exec.Command("git", "rev-parse", branch)
	readCommit.Dir = repo
	commitOutput, err := readCommit.CombinedOutput()
	if err != nil {
		t.Fatalf("read task branch commit: %v: %s", err, commitOutput)
	}
	commit := strings.TrimSpace(string(commitOutput))
	if _, err := server.db.Exec(`update projects set path=?,git_branch='main' where id=?`, repo, projectID); err != nil {
		t.Fatal(err)
	}
	taskID := createTaskForTest(t, server.routes(), projectID, "Confirm merged branch")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update tasks set status='awaiting_review' where id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'awaiting_main','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,integration_sha,created_at,updated_at) values ('job',?,'自动编排-20260812-12345678','',?, ?,?)`, commit, commit, now, now); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/merge-main", bytes.NewBufferString(`{}`)))
	if response.Code != http.StatusNoContent {
		t.Fatalf("merge task branch: %d body=%s", response.Code, response.Body.String())
	}
	readMain := exec.Command("git", "rev-parse", "main")
	readMain.Dir = repo
	mainOutput, err := readMain.CombinedOutput()
	if err != nil {
		t.Fatalf("read main commit: %v: %s", err, mainOutput)
	}
	mergedCommit := strings.TrimSpace(string(mainOutput))
	if mergedCommit == commit {
		t.Fatal("expected a merge commit for diverged main and task branches")
	}
	containsTaskCommit := exec.Command("git", "merge-base", "--is-ancestor", commit, "main")
	containsTaskCommit.Dir = repo
	if output, err := containsTaskCommit.CombinedOutput(); err != nil {
		t.Fatalf("main does not contain task commit: %v: %s", err, output)
	}
	var jobStatus string
	if err := server.db.QueryRow(`select status from task_orchestration_jobs where id='job'`).Scan(&jobStatus); err != nil {
		t.Fatal(err)
	}
	if jobStatus != "released_to_main" {
		t.Fatalf("job status=%q", jobStatus)
	}
	assertTaskStatus(t, server, taskID, taskDone)

	if _, err := server.db.Exec(`update tasks set status='awaiting_review',completed_at=null where id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`update task_orchestration_jobs set status='integrated_to_dev' where id='job'`); err != nil {
		t.Fatal(err)
	}
	legacy := httptest.NewRecorder()
	server.routes().ServeHTTP(legacy, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/merge-main", bytes.NewBufferString(`{}`)))
	if legacy.Code != http.StatusNoContent {
		t.Fatalf("merge already integrated branch: %d body=%s", legacy.Code, legacy.Body.String())
	}
	assertTaskStatus(t, server, taskID, taskDone)
}

func TestMergeTaskBranchToMainAbortsConflictAndPreservesState(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "shared.txt", "baseline\n")
	runGitForTest(t, repo, "add", "shared.txt")
	runGitForTest(t, repo, "commit", "-m", "baseline")
	branch := "automatic-conflict-task"
	runGitForTest(t, repo, "checkout", "-b", branch)
	writeGitTestFile(t, repo, "shared.txt", "task change\n")
	runGitForTest(t, repo, "commit", "-am", "task change")
	commitOutput, err := exec.Command("git", "-C", repo, "rev-parse", branch).Output()
	if err != nil {
		t.Fatalf("read task commit: %v", err)
	}
	commit := strings.TrimSpace(string(commitOutput))
	runGitForTest(t, repo, "checkout", "main")
	writeGitTestFile(t, repo, "shared.txt", "main change\n")
	runGitForTest(t, repo, "commit", "-am", "main change")
	mainBeforeOutput, err := exec.Command("git", "-C", repo, "rev-parse", "main").Output()
	if err != nil {
		t.Fatalf("read main commit: %v", err)
	}
	mainBefore := strings.TrimSpace(string(mainBeforeOutput))
	if _, err := server.db.Exec(`update projects set path=?,git_branch='main' where id=?`, repo, projectID); err != nil {
		t.Fatal(err)
	}
	taskID := createTaskForTest(t, server.routes(), projectID, "Conflicting main merge")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update tasks set status='awaiting_review' where id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('conflict-job',?,?,1,'awaiting_main','{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,integration_sha,created_at,updated_at) values ('conflict-job',?,'automatic-conflict-task','',?, ?,?)`, mainBefore, commit, now, now); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/merge-main", bytes.NewBufferString(`{}`)))
	if response.Code != http.StatusConflict {
		t.Fatalf("conflicting merge status=%d body=%s", response.Code, response.Body.String())
	}
	mainAfterOutput, err := exec.Command("git", "-C", repo, "rev-parse", "main").Output()
	if err != nil || strings.TrimSpace(string(mainAfterOutput)) != mainBefore {
		t.Fatalf("main changed after conflict: output=%q err=%v", mainAfterOutput, err)
	}
	statusOutput, err := exec.Command("git", "-C", repo, "status", "--porcelain").Output()
	if err != nil || strings.TrimSpace(string(statusOutput)) != "" {
		t.Fatalf("repository not clean after conflict: output=%q err=%v", statusOutput, err)
	}
	var jobStatus string
	if err := server.db.QueryRow(`select status from task_orchestration_jobs where id='conflict-job'`).Scan(&jobStatus); err != nil {
		t.Fatal(err)
	}
	if jobStatus != "awaiting_main" {
		t.Fatalf("job status=%q want awaiting_main", jobStatus)
	}
	assertTaskStatus(t, server, taskID, taskAwaitingReview)
}

func TestOrchestrationRejectsStaleLeaseStateWrites(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Fence stale worker")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into project_orchestration_configs (project_id,enabled,main_branch,dev_branch,verification_commands,max_fix_rounds,frozen_reason,updated_at) values (?,0,'main','dev','[]',3,'',?)`, projectID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'implementing',9,'{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	stale := OrchestrationJob{ID: "job", ProjectID: projectID, TaskID: taskID, LeaseToken: 8}
	if err := server.advanceOrchestrationJob(context.Background(), stale, orchestrationImplementing, orchestrationChecking); err == nil {
		t.Fatal("stale lease unexpectedly advanced the job")
	}
	server.failOrchestrationJob(context.Background(), stale, errors.New("stale failure"))
	var status, frozen string
	if err := server.db.QueryRow(`select status from task_orchestration_jobs where id='job'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err := server.db.QueryRow(`select frozen_reason from project_orchestration_configs where project_id=?`, projectID).Scan(&frozen); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationImplementing || frozen != "" {
		t.Fatalf("stale lease wrote state: status=%q frozen=%q", status, frozen)
	}
}

func TestOrchestrationLeaseAssertionRenewsCurrentLease(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Renew orchestration lease")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'preparing',9,'{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatal(err)
	}
	expires := now.Add(time.Minute)
	if _, err := server.db.Exec(`insert into project_orchestration_leases (project_id,token,owner_id,expires_at,updated_at) values (?,?,?,?,?)`, projectID, 9, server.orchestrationOwner, expires, now); err != nil {
		t.Fatal(err)
	}
	if err := server.assertOrchestrationLease(context.Background(), OrchestrationJob{ID: "job", ProjectID: projectID, LeaseToken: 9}); err != nil {
		t.Fatalf("assert current lease: %v", err)
	}
	var renewed time.Time
	if err := server.db.QueryRow(`select expires_at from project_orchestration_leases where project_id=?`, projectID).Scan(&renewed); err != nil {
		t.Fatal(err)
	}
	if !renewed.After(now) {
		t.Fatalf("lease was not renewed: original=%s renewed=%s", expires, renewed)
	}
}

func TestReleaseOrchestrationLeasesClearsOnlyCurrentOwner(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into project_orchestration_leases (project_id,token,owner_id,expires_at,updated_at) values (?,?,?,?,?)`, projectID, 9, server.orchestrationOwner, now.Add(time.Hour), now); err != nil {
		t.Fatal(err)
	}
	server.releaseOrchestrationLeases()
	var owner string
	var expires sql.NullTime
	if err := server.db.QueryRow(`select owner_id,expires_at from project_orchestration_leases where project_id=?`, projectID).Scan(&owner, &expires); err != nil {
		t.Fatal(err)
	}
	if owner != "" || expires.Valid {
		t.Fatalf("lease was not released: owner=%q expires=%v", owner, expires)
	}
}

func TestReleaseSnapshotBranchIsScopedToProject(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	for _, projectID := range []string{"project-a", "project-b"} {
		if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,?,?,?,?)`, projectID, projectID, t.TempDir(), "wsl-local", "main", true, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct{ id, projectID string }{{"release-a", "project-a"}, {"release-b", "project-b"}} {
		if _, err := server.db.Exec(`insert into release_snapshots (id,project_id,dev_sha,branch,status,created_at) values (?,?,?,'release/same','awaiting_main',?)`, item.id, item.projectID, "same", now); err != nil {
			t.Fatalf("insert release snapshot for %s: %v", item.projectID, err)
		}
	}
}

func TestReleaseSnapshotMigrationScopesLegacyBranchConstraint(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	for _, projectID := range []string{"project-a", "project-b"} {
		if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,?,?,?,?)`, projectID, projectID, t.TempDir(), "wsl-local", "main", true, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := server.db.Exec(`drop table release_snapshots;
create table release_snapshots (
	id text primary key,
	project_id text not null references projects(id) on delete cascade,
	dev_sha text not null,
	branch text not null unique,
	status text not null,
	created_at datetime not null,
	confirmed_at datetime
);`); err != nil {
		t.Fatalf("create legacy release schema: %v", err)
	}
	if err := server.migrateReleaseSnapshotBranchScope(context.Background()); err != nil {
		t.Fatalf("migrate legacy release schema: %v", err)
	}
	for _, item := range []struct{ id, projectID string }{{"release-a", "project-a"}, {"release-b", "project-b"}} {
		if _, err := server.db.Exec(`insert into release_snapshots (id,project_id,dev_sha,branch,status,created_at) values (?,?,?,'release/same','awaiting_main',?)`, item.id, item.projectID, "same", now); err != nil {
			t.Fatalf("migrated release schema rejected %s: %v", item.projectID, err)
		}
	}
}

func mustGitHead(t *testing.T, repo string) string {
	t.Helper()
	command := exec.Command("git", "rev-parse", "HEAD")
	command.Dir = repo
	output, err := command.Output()
	if err != nil {
		t.Fatalf("read git head: %v", err)
	}
	return strings.TrimSpace(string(output))
}

func TestListTasksLoadsWithSingleSQLiteConnection(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	createTaskForTest(t, server.routes(), projectID, "Load task board")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/tasks", nil).WithContext(ctx))
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("list tasks did not complete")
	}
	if response.Code != http.StatusOK {
		t.Fatalf("list tasks status: got=%d want=%d body=%s", response.Code, http.StatusOK, response.Body.String())
	}
}

func TestTaskDispatchCreatesSnapshotAndWaitsForReviewAfterRunCompletion(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRunner := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseRunner() // 测试任一步失败时也释放 runner，避免 Server.Close 挂起
	server.runner = runnerFunc(func(_ context.Context, _ AgentRunRequest, _ AgentRunSink) error {
		close(started)
		<-release
		return nil
	})
	server.wslRunner = server.runner
	taskID := createTaskForTest(t, server.routes(), projectID, "Implement task board")

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/dispatch", bytes.NewBufferString(`{}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("dispatch status: %d body=%s", response.Code, response.Body.String())
	}
	var dispatched struct {
		RunID   string  `json:"runId"`
		TaskRun TaskRun `json:"taskRun"`
	}
	if err := json.NewDecoder(response.Body).Decode(&dispatched); err != nil {
		t.Fatalf("decode dispatch response: %v", err)
	}
	if dispatched.RunID == "" || dispatched.TaskRun.RunID != dispatched.RunID || dispatched.TaskRun.TaskID != taskID {
		t.Fatalf("unexpected dispatch response: %+v", dispatched)
	}
	// 验收条件已从产品移除，且下发快照只保留任务详情。
	if dispatched.TaskRun.PromptSnapshot != "Implement Implement task board safely." {
		t.Fatalf("task run snapshot should contain only task description: %q", dispatched.TaskRun.PromptSnapshot)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("task runner did not start")
	}
	assertTaskStatus(t, server, taskID, taskRunning)
	releaseRunner()
	waitForConversationIdle(t, server, conversationID)
	assertTaskStatus(t, server, taskID, taskAwaitingReview)
	var taskRuns, messages, runs int
	if err := server.db.QueryRow(`select count(*) from task_runs where task_id=?`, taskID).Scan(&taskRuns); err != nil {
		t.Fatalf("count task runs: %v", err)
	}
	if err := server.db.QueryRow(`select count(*) from messages where conversation_id=?`, conversationID).Scan(&messages); err != nil {
		t.Fatalf("count task messages: %v", err)
	}
	if err := server.db.QueryRow(`select count(*) from runs where conversation_id=?`, conversationID).Scan(&runs); err != nil {
		t.Fatalf("count task runs: %v", err)
	}
	if taskRuns != 1 || messages != 1 || runs != 1 {
		t.Fatalf("dispatch did not create exactly one execution chain: taskRuns=%d messages=%d runs=%d", taskRuns, messages, runs)
	}
}

func TestTaskChangeRequestAndReopenFollowStateRules(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Review task behavior")
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskAwaitingReview, taskID); err != nil {
		t.Fatalf("prepare task for changes: %v", err)
	}
	changes := httptest.NewRecorder()
	server.routes().ServeHTTP(changes, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/review", bytes.NewBufferString(`{"action":"request_changes","note":"Add coverage for interruption."}`)))
	if changes.Code != http.StatusOK {
		t.Fatalf("request changes status: %d body=%s", changes.Code, changes.Body.String())
	}
	assertTaskStatus(t, server, taskID, taskActionRequired)

	cancel := httptest.NewRecorder()
	server.routes().ServeHTTP(cancel, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/cancel", nil))
	if cancel.Code != http.StatusNotFound {
		t.Fatalf("cancel task route status: %d body=%s", cancel.Code, cancel.Body.String())
	}
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskDone, taskID); err != nil {
		t.Fatalf("prepare completed task for reopen: %v", err)
	}

	reopen := httptest.NewRecorder()
	server.routes().ServeHTTP(reopen, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/reopen", nil))
	if reopen.Code != http.StatusOK {
		t.Fatalf("reopen task status: %d body=%s", reopen.Code, reopen.Body.String())
	}
	assertTaskStatus(t, server, taskID, taskTodo)

	invalid := httptest.NewRecorder()
	server.routes().ServeHTTP(invalid, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/reopen", nil))
	if invalid.Code != http.StatusConflict {
		t.Fatalf("reopen todo task status: %d body=%s", invalid.Code, invalid.Body.String())
	}
}

func TestAcceptingTaskDoesNotCreateStatusNotification(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Accepted task has no notification")
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskAwaitingReview, taskID); err != nil {
		t.Fatalf("prepare task for acceptance: %v", err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/review", bytes.NewBufferString(`{"action":"accept"}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("accept task status: %d body=%s", response.Code, response.Body.String())
	}
	assertTaskStatus(t, server, taskID, taskDone)

	var count int
	if err := server.db.QueryRow(`select count(*) from notifications where task_id=? and type='task.done'`, taskID).Scan(&count); err != nil {
		t.Fatalf("count accepted-task notifications: %v", err)
	}
	if count != 0 {
		t.Fatalf("accepted-task notification count = %d, want 0", count)
	}
}

func TestReviewAllTasksAcceptsAwaitingReviewTasks(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	first := createTaskForTest(t, server.routes(), projectID, "batch accept A")
	second := createTaskForTest(t, server.routes(), projectID, "batch accept B")
	done := createTaskForTest(t, server.routes(), projectID, "already done")
	for _, taskID := range []string{first, second} {
		if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskAwaitingReview, taskID); err != nil {
			t.Fatalf("mark task awaiting review: %v", err)
		}
	}
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskDone, done); err != nil {
		t.Fatalf("mark task done: %v", err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/tasks/review-all", bytes.NewBufferString(`{}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("review-all status: %d body=%s", response.Code, response.Body.String())
	}
	var result struct {
		Accepted int `json:"accepted"`
		Skipped  int `json:"skipped"`
		Total    int `json:"total"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("decode review-all result: %v", err)
	}
	if result.Accepted != 2 || result.Skipped != 0 || result.Total != 2 {
		t.Fatalf("review-all result: accepted=%d skipped=%d total=%d want 2/0/2", result.Accepted, result.Skipped, result.Total)
	}
	assertTaskStatus(t, server, first, taskDone)
	assertTaskStatus(t, server, second, taskDone)
	// 已经 done 的任务不应被重新改动。
	assertTaskStatus(t, server, done, taskDone)

	// 仅批量验收的两项任务被标记 completed_at；基线任务虽为 done 但无 completed_at。
	var completedCount int
	if err := server.db.QueryRow(`select count(*) from tasks where status=? and completed_at is not null`, taskDone).Scan(&completedCount); err != nil {
		t.Fatalf("count completed tasks: %v", err)
	}
	if completedCount != 2 {
		t.Fatalf("completed task count = %d, want 2", completedCount)
	}

	var eventCount int
	if err := server.db.QueryRow(`select count(*) from task_events where type=?`, "task.accepted").Scan(&eventCount); err != nil {
		t.Fatalf("count accepted events: %v", err)
	}
	if eventCount != 2 {
		t.Fatalf("accepted event count = %d, want 2", eventCount)
	}

	var notificationCount int
	if err := server.db.QueryRow(`select count(*) from notifications where type='task.done'`).Scan(&notificationCount); err != nil {
		t.Fatalf("count done notifications: %v", err)
	}
	if notificationCount != 0 {
		t.Fatalf("done notification count = %d, want 0 (acceptance does not notify)", notificationCount)
	}
}

func TestReviewAllTasksSkipsTasksUnderActiveOrchestration(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	reviewable := createTaskForTest(t, server.routes(), projectID, "batch accept skipped check A")
	verifying := createTaskForTest(t, server.routes(), projectID, "batch accept skipped check B")
	for _, taskID := range []string{reviewable, verifying} {
		if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskAwaitingReview, taskID); err != nil {
			t.Fatalf("mark task awaiting review: %v", err)
		}
	}
	now := time.Now().UTC()
	// 模拟一个仍在独立审查（checking）中的自动编排任务。
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,policy_snapshot,created_at,updated_at) values ('job-verifying',?,?,1,'checking',7,'{}',?,?)`, projectID, verifying, now, now); err != nil {
		t.Fatalf("insert verifying orchestration job: %v", err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/tasks/review-all", bytes.NewBufferString(`{}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("review-all status: %d body=%s", response.Code, response.Body.String())
	}
	var result struct {
		Accepted int `json:"accepted"`
		Skipped  int `json:"skipped"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("decode review-all result: %v", err)
	}
	if result.Accepted != 1 || result.Skipped != 1 {
		t.Fatalf("review-all result: accepted=%d skipped=%d want 1/1", result.Accepted, result.Skipped)
	}
	assertTaskStatus(t, server, reviewable, taskDone)
	assertTaskStatus(t, server, verifying, taskAwaitingReview)
}

func TestReviewAllTasksWithNoAwaitingReviewTasks(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	createTaskForTest(t, server.routes(), projectID, "no pending accept A")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/tasks/review-all", bytes.NewBufferString(`{}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("review-all with none status: %d body=%s", response.Code, response.Body.String())
	}
	var result struct {
		Accepted int `json:"accepted"`
		Skipped  int `json:"skipped"`
		Total    int `json:"total"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("decode review-all result: %v", err)
	}
	if result.Accepted != 0 || result.Skipped != 0 || result.Total != 0 {
		t.Fatalf("review-all result: accepted=%d skipped=%d total=%d want 0/0/0", result.Accepted, result.Skipped, result.Total)
	}
}

func TestTaskAwaitingReviewCanBeRedispatched(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	started := make(chan struct{})
	release := make(chan struct{})
	server.runner = runnerFunc(func(_ context.Context, _ AgentRunRequest, _ AgentRunSink) error {
		close(started)
		<-release
		return nil
	})
	server.wslRunner = server.runner
	taskID := createTaskForTest(t, server.routes(), projectID, "Review before redispatch")
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskAwaitingReview, taskID); err != nil {
		t.Fatalf("prepare task for review: %v", err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/dispatch", bytes.NewBufferString(`{}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("dispatch awaiting-review task status: %d body=%s", response.Code, response.Body.String())
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("task runner did not start")
	}
	assertTaskStatus(t, server, taskID, taskRunning)
	close(release)
	waitForConversationIdle(t, server, conversationID)
	// 重新下发的一轮跑完后再次回到待验收，证明完整循环可用。
	assertTaskStatus(t, server, taskID, taskAwaitingReview)
}

func TestTaskAwaitingReviewUnderOrchestrationCannotBeRedispatched(t *testing.T) {
	for _, jobStatus := range []string{"checking", "paused"} {
		t.Run("job_"+jobStatus, func(t *testing.T) {
			server, projectID, _ := seedTaskConversation(t)
			enableOrchestrationForTest(t, server, projectID)
			taskID := createTaskForTest(t, server.routes(), projectID, "Orchestrated review task")
			if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskAwaitingReview, taskID); err != nil {
				t.Fatalf("prepare task for review: %v", err)
			}
			now := time.Now().UTC()
			// 模拟待验收任务仍挂有自动编排 job（独立审查中或已暂停）。
			jobID := "job-" + jobStatus
			if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,policy_snapshot,created_at,updated_at) values (?,?,?,1,?,7,'{}',?,?)`, jobID, projectID, taskID, jobStatus, now, now); err != nil {
				t.Fatalf("insert orchestration job: %v", err)
			}

			response := httptest.NewRecorder()
			server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/dispatch", bytes.NewBufferString(`{}`)))
			if response.Code != http.StatusConflict {
				t.Fatalf("dispatch awaiting-review task under %s orchestration: status=%d body=%s", jobStatus, response.Code, response.Body.String())
			}
			if !strings.Contains(response.Body.String(), "自动编排尚未结束此任务") {
				t.Fatalf("dispatch blocked for wrong reason: %s", response.Body.String())
			}
			assertTaskStatus(t, server, taskID, taskAwaitingReview)
		})
	}
}

func TestTaskAwaitingReviewReleasedJobCanBeRedispatched(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	// 这里只验证任务归属和派发准入，不能依赖机器上的真实 WSL/CLI 就绪。
	server.runner = runnerFunc(func(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
		<-ctx.Done()
		return ctx.Err()
	})
	server.wslRunner = server.runner
	enableOrchestrationForTest(t, server, projectID)
	taskID := createTaskForTest(t, server.routes(), projectID, "Released orchestration task")
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskAwaitingReview, taskID); err != nil {
		t.Fatalf("prepare task for review: %v", err)
	}
	now := time.Now().UTC()
	// 已合并终态 job：编排已结束，不应再阻止手动重新下发（与前端 canRedispatch 一致，
	// 它只看 hydrateTask 的 orchestrationStatus，而该查询显式排除 released_to_main）。
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,lease_token,policy_snapshot,created_at,updated_at) values ('job-released',?,?,1,'released_to_main',7,'{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatalf("insert released orchestration job: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/dispatch", bytes.NewBufferString(`{}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("released orchestration job should allow manual re-dispatch: status=%d body=%s", response.Code, response.Body.String())
	}
	// 下发应真正推进（进入 running），而非被编排终态 job 拦下。
	assertTaskStatus(t, server, taskID, taskRunning)
}

func TestTaskStopDelegatesToActiveRun(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Stop active task")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('task-run-id',?,'running',?)`, conversationID, now); err != nil {
		t.Fatalf("insert active run: %v", err)
	}
	if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at) values ('task-run',?,?, 'task-run-id',1,'running','prompt','criteria','',?)`, taskID, conversationID, now); err != nil {
		t.Fatalf("insert active task run: %v", err)
	}
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskRunning, taskID); err != nil {
		t.Fatalf("mark task running: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	server.mu.Lock()
	server.cancels["task-run-id"] = cancel
	server.runContexts["task-run-id"] = conversationID
	server.mu.Unlock()

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/stop", nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("task stop status: %d body=%s", response.Code, response.Body.String())
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("task stop did not cancel the existing run context")
	}
}

func TestTaskStopRejectsActiveRunWhenConversationHasQueuedTask(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	activeTask := createTaskForTest(t, server.routes(), projectID, "Active task")
	queuedTask := createTaskForTest(t, server.routes(), projectID, "Queued task")
	now := time.Now().UTC()
	for _, run := range []struct{ id, taskID, status string }{{"active-run", activeTask, "running"}, {"queued-run", queuedTask, "queued"}} {
		if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values (?,?,?,?)`, run.id, conversationID, run.status, now); err != nil {
			t.Fatalf("insert run: %v", err)
		}
		if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at) values (?,?,?,?,1,?,'prompt','criteria','',?)`, run.id+"-task", run.taskID, conversationID, run.id, run.status, now); err != nil {
			t.Fatalf("insert task run: %v", err)
		}
	}
	if _, err := server.db.Exec(`update tasks set status=? where id in (?,?)`, taskRunning, activeTask, queuedTask); err != nil {
		t.Fatalf("mark tasks active: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+activeTask+"/stop", nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("stop active task with queue status: got=%d want=%d body=%s", response.Code, http.StatusConflict, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "当前会话还有排队的任务") {
		t.Fatalf("stop was rejected for the wrong reason: %s", response.Body.String())
	}
}

func TestRunStopRejectsStreamingSessionWithQueuedTask(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	activeTask := createTaskForTest(t, server.routes(), projectID, "Active task")
	queuedTask := createTaskForTest(t, server.routes(), projectID, "Queued task")
	now := time.Now().UTC()
	for _, run := range []struct{ id, taskID, status string }{{"active-run", activeTask, "running"}, {"queued-run", queuedTask, "queued"}} {
		if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values (?,?,?,?)`, run.id, conversationID, run.status, now); err != nil {
			t.Fatalf("insert run: %v", err)
		}
		if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at) values (?,?,?,?,1,?,'prompt','criteria','',?)`, run.id+"-task", run.taskID, conversationID, run.id, run.status, now); err != nil {
			t.Fatalf("insert task run: %v", err)
		}
	}
	session := newQueuedAgentSession()
	server.mu.Lock()
	server.sessions[conversationID] = &activeAgentSession{agent: session, activeRunID: "active-run"}
	server.mu.Unlock()
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/runs/active-run/stop", nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("stop run with queued task: got=%d want=%d body=%s", response.Code, http.StatusConflict, response.Body.String())
	}
	var errorPayload struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(response.Body).Decode(&errorPayload); err != nil {
		t.Fatalf("decode stop conflict: %v", err)
	}
	if errorPayload.Code != "active_runs_present" {
		t.Fatalf("stop conflict code=%q", errorPayload.Code)
	}
	select {
	case <-session.done:
		t.Fatal("queued session was stopped")
	default:
	}
}

func TestConversationReportsQueuedRunAsActive(t *testing.T) {
	server, _, conversationID := seedTaskConversation(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update conversations set status='running' where id=?`, conversationID); err != nil {
		t.Fatalf("mark conversation running: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('queued-run',?,'queued',?)`, conversationID, now); err != nil {
		t.Fatalf("insert queued run: %v", err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/"+conversationID+"?limit=1", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("get conversation status=%d body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		ActiveRunID *string `json:"activeRunId"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatalf("decode conversation response: %v", err)
	}
	if payload.ActiveRunID == nil || *payload.ActiveRunID != "queued-run" {
		t.Fatalf("active run ID=%v, want queued-run", payload.ActiveRunID)
	}
}

func TestRunForceStopCancelsAllActiveConversationRuns(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	activeTask := createTaskForTest(t, server.routes(), projectID, "Active task")
	queuedTask := createTaskForTest(t, server.routes(), projectID, "Queued task")
	now := time.Now().UTC()
	for _, run := range []struct{ id, taskID, status string }{{"active-run", activeTask, "running"}, {"queued-run", queuedTask, "queued"}} {
		if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values (?,?,?,?)`, run.id, conversationID, run.status, now); err != nil {
			t.Fatalf("insert run: %v", err)
		}
		if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at) values (?,?,?,?,1,?,'prompt','criteria','',?)`, run.id+"-task", run.taskID, conversationID, run.id, run.status, now); err != nil {
			t.Fatalf("insert task run: %v", err)
		}
	}
	if _, err := server.db.Exec(`update tasks set status=? where id in (?,?)`, taskRunning, activeTask, queuedTask); err != nil {
		t.Fatalf("mark tasks active: %v", err)
	}
	cancelled := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-ctx.Done()
		close(cancelled)
	}()
	session := newQueuedAgentSession()
	server.mu.Lock()
	server.cancels["active-run"] = cancel
	server.runContexts["active-run"] = conversationID
	server.runContexts["queued-run"] = conversationID
	server.streamingSetups["queued-run"] = &streamingSetup{}
	managed := &activeAgentSession{agent: session, activeRunID: "active-run", runIDs: map[string]struct{}{"active-run": {}, "queued-run": {}}}
	server.sessions[conversationID] = managed
	server.mu.Unlock()
	go server.watchStreamingSession(conversationID, managed)

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/runs/active-run/stop?force=true", nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("force stop status=%d body=%s", response.Code, response.Body.String())
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("force stop did not cancel the active run context")
	}
	select {
	case <-session.Done():
	case <-time.After(time.Second):
		t.Fatal("force stop did not stop the shared streaming session")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var remaining int
		if err := server.db.QueryRow(`select count(*) from runs where id in ('active-run','queued-run') and status in ('queued','running')`).Scan(&remaining); err != nil {
			t.Fatalf("count active runs: %v", err)
		}
		if remaining == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, runID := range []string{"active-run", "queued-run"} {
		var status string
		if err := server.db.QueryRow(`select status from runs where id=?`, runID).Scan(&status); err != nil {
			t.Fatalf("load %s status: %v", runID, err)
		}
		if status != "stopped" {
			t.Fatalf("%s status=%q, want stopped", runID, status)
		}
	}
	for _, taskID := range []string{activeTask, queuedTask} {
		assertTaskStatus(t, server, taskID, taskActionRequired)
	}
	var conversationStatus string
	if err := server.db.QueryRow(`select status from conversations where id=?`, conversationID).Scan(&conversationStatus); err != nil {
		t.Fatalf("load conversation status: %v", err)
	}
	if conversationStatus != "idle" {
		t.Fatalf("conversation status=%q, want idle", conversationStatus)
	}
	server.mu.Lock()
	_, activeCancel := server.cancels["active-run"]
	_, activeContext := server.runContexts["active-run"]
	_, queuedContext := server.runContexts["queued-run"]
	_, queuedSetup := server.streamingSetups["queued-run"]
	server.mu.Unlock()
	if activeCancel || activeContext || queuedContext || queuedSetup {
		t.Fatalf("force-stopped runs retained in-memory state: cancel=%t activeContext=%t queuedContext=%t queuedSetup=%t", activeCancel, activeContext, queuedContext, queuedSetup)
	}
}

func TestStreamingSessionUnexpectedExitFinalizesOutstandingRuns(t *testing.T) {
	server, _, conversationID := seedTaskConversation(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update conversations set status='running' where id=?`, conversationID); err != nil {
		t.Fatalf("mark conversation running: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('abandoned-run',?,'running',?)`, conversationID, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	session := newQueuedAgentSession()
	managed := &activeAgentSession{agent: session, activeRunID: "abandoned-run", runIDs: map[string]struct{}{"abandoned-run": {}}}
	server.mu.Lock()
	server.runContexts["abandoned-run"] = conversationID
	server.streamingSetups["abandoned-run"] = &streamingSetup{}
	server.sessions[conversationID] = managed
	server.mu.Unlock()
	go server.watchStreamingSession(conversationID, managed)

	// The process exited without emitting TurnFinished for its active turn.
	session.Stop()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := server.db.QueryRow(`select status from runs where id='abandoned-run'`).Scan(&status); err != nil {
			t.Fatalf("load run: %v", err)
		}
		if status == "failed" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	var status, conversationStatus string
	if err := server.db.QueryRow(`select status from runs where id='abandoned-run'`).Scan(&status); err != nil {
		t.Fatalf("load final run: %v", err)
	}
	if status != "failed" {
		t.Fatalf("run status=%q, want failed", status)
	}
	if err := server.db.QueryRow(`select status from conversations where id=?`, conversationID).Scan(&conversationStatus); err != nil {
		t.Fatalf("load conversation: %v", err)
	}
	if conversationStatus != "idle" {
		t.Fatalf("conversation status=%q, want idle", conversationStatus)
	}
	server.mu.Lock()
	_, contextRetained := server.runContexts["abandoned-run"]
	_, setupRetained := server.streamingSetups["abandoned-run"]
	server.mu.Unlock()
	if contextRetained || setupRetained {
		t.Fatalf("unexpectedly exited run retained in-memory state: context=%t setup=%t", contextRetained, setupRetained)
	}
}

func TestRunForceStopKeepsWorkspaceUntilStreamingSessionExits(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update conversations set status='running' where id=?`, conversationID); err != nil {
		t.Fatalf("mark conversation running: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('active-run',?,'running',?)`, conversationID, now); err != nil {
		t.Fatalf("insert active run: %v", err)
	}
	releaseWorkspace, acquired := server.acquireProjectWorkspace(projectID, "conversation:"+conversationID)
	if !acquired {
		t.Fatal("acquire streaming workspace")
	}
	server.registerRunWorkspace("active-run", releaseWorkspace)
	session := newDelayedDoneAgentSession()
	managed := &activeAgentSession{agent: session, activeRunID: "active-run", runIDs: map[string]struct{}{"active-run": {}}}
	server.mu.Lock()
	server.sessions[conversationID] = managed
	server.mu.Unlock()
	go server.watchStreamingSession(conversationID, managed)

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/runs/active-run/stop?force=true", nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("force stop status=%d body=%s", response.Code, response.Body.String())
	}
	select {
	case <-session.stopped:
	case <-time.After(time.Second):
		t.Fatal("force stop did not request session shutdown")
	}
	var runStatus, conversationStatus string
	if err := server.db.QueryRow(`select status from runs where id='active-run'`).Scan(&runStatus); err != nil {
		t.Fatalf("load active run: %v", err)
	}
	if err := server.db.QueryRow(`select status from conversations where id=?`, conversationID).Scan(&conversationStatus); err != nil {
		t.Fatalf("load conversation: %v", err)
	}
	if runStatus != "running" || conversationStatus != "running" {
		t.Fatalf("session exited too early: run=%q conversation=%q", runStatus, conversationStatus)
	}
	releaseReplacement, acquired := server.acquireProjectWorkspace(projectID, "run:replacement")
	if !acquired {
		t.Fatal("a second AI run should share the active project workspace")
	}
	if _, acquired := server.acquireProjectWorkspace(projectID, "git:commit"); acquired {
		t.Fatal("Git operation unexpectedly bypassed the active AI workspace lease")
	}
	releaseReplacement()

	close(session.release)
	waitForConversationIdle(t, server, conversationID)
	if err := server.db.QueryRow(`select status from runs where id='active-run'`).Scan(&runStatus); err != nil {
		t.Fatalf("load stopped run: %v", err)
	}
	if runStatus != "stopped" {
		t.Fatalf("run status=%q, want stopped", runStatus)
	}
	releaseReplacement, acquired = server.acquireProjectWorkspace(projectID, "run:replacement")
	if !acquired {
		t.Fatal("workspace remained held after the stopped session exited")
	}
	releaseReplacement()
}

func TestTaskDetailIncludesLastRunAndFailureReason(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Failed task")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('failed-run',?,'running',?)`, conversationID, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at) values ('failed-task-run',?,?, 'failed-run',1,'running','prompt','criteria','',?)`, taskID, conversationID, now); err != nil {
		t.Fatalf("insert task run: %v", err)
	}
	if _, err := server.db.Exec(`update tasks set status=?,last_task_run_id=? where id=?`, taskRunning, "failed-task-run", taskID); err != nil {
		t.Fatalf("mark task running: %v", err)
	}
	server.finishRun("failed-run", conversationID, "failed", errors.New("permission denied"))
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/"+taskID, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("get task detail status: %d body=%s", response.Code, response.Body.String())
	}
	var detail TaskDetail
	if err := json.NewDecoder(response.Body).Decode(&detail); err != nil {
		t.Fatalf("decode task detail: %v", err)
	}
	if detail.LastRun == nil || detail.LastRun.ID != "failed-task-run" {
		t.Fatalf("last run missing from task detail: %+v", detail.LastRun)
	}
	if len(detail.Runs) != 1 || detail.Runs[0].FailureReason != "任务执行失败，请查看任务日志后重试。：permission denied" {
		t.Fatalf("failure reason was not preserved: %+v", detail.Runs)
	}
}

func TestTaskStatusNotificationLinksToTaskConversation(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Notification target")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at) values ('notification-task-run',?,?,1,'completed','prompt','criteria','',?)`, taskID, conversationID, now); err != nil {
		t.Fatalf("insert task run: %v", err)
	}

	server.notifyTaskStatusChange(context.Background(), taskID, taskDone)

	var gotConversationID, actionURL string
	if err := server.db.QueryRow(`select conversation_id,action_url from notifications where task_id=?`, taskID).Scan(&gotConversationID, &actionURL); err != nil {
		t.Fatalf("load notification: %v", err)
	}
	if gotConversationID != conversationID {
		t.Fatalf("notification conversation ID = %q, want %q", gotConversationID, conversationID)
	}
	wantURL := "/projects/" + projectID + "/conversations/" + conversationID
	if actionURL != wantURL {
		t.Fatalf("notification URL = %q, want %q", actionURL, wantURL)
	}
}

// 方案A分层完整版：任务类通知必须携带服务端算好的 task_title 与 duration_ms，
// 前端 Windows 弹窗直接消费这两个字段，不许从 body 反解析或自己算耗时。
func TestTaskStatusNotificationCarriesTaskTitleAndDuration(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "带耗时的通知任务")
	start := time.Now().UTC().Add(-10 * time.Minute)
	finished := start.Add(3*time.Minute + 42*time.Second)
	if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at,started_at,finished_at) values ('duration-task-run',?,?,1,'completed','prompt','criteria','',?,?,?)`, taskID, conversationID, start, start, finished); err != nil {
		t.Fatalf("insert task run: %v", err)
	}

	server.notifyTaskStatusChange(context.Background(), taskID, taskDone)

	var taskTitle string
	var durationMs int64
	if err := server.db.QueryRow(`select task_title, duration_ms from notifications where task_id=? and type='task.done'`, taskID).Scan(&taskTitle, &durationMs); err != nil {
		t.Fatalf("load notification: %v", err)
	}
	var wantTitle string
	if err := server.db.QueryRow(`select title from tasks where id=?`, taskID).Scan(&wantTitle); err != nil {
		t.Fatalf("load task title: %v", err)
	}
	if taskTitle != wantTitle {
		t.Fatalf("notification task_title = %q, want %q", taskTitle, wantTitle)
	}
	if durationMs != (3*time.Minute + 42*time.Second).Milliseconds() {
		t.Fatalf("notification duration_ms = %d, want %d", durationMs, (3*time.Minute + 42*time.Second).Milliseconds())
	}

	// 无执行记录的任务：耗时保持 0（前端据此省略耗时行），任务名仍要带上
	otherTaskID := createTaskForTest(t, server.routes(), projectID, "没有执行记录的任务")
	server.notifyTaskStatusChange(context.Background(), otherTaskID, taskDone)
	var otherTitle string
	var otherDurationMs int64
	if err := server.db.QueryRow(`select task_title, duration_ms from notifications where task_id=? and type='task.done'`, otherTaskID).Scan(&otherTitle, &otherDurationMs); err != nil {
		t.Fatalf("load notification without run: %v", err)
	}
	if otherDurationMs != 0 {
		t.Fatalf("notification duration_ms = %d, want 0 (no run)", otherDurationMs)
	}
	var wantOtherTitle string
	if err := server.db.QueryRow(`select title from tasks where id=?`, otherTaskID).Scan(&wantOtherTitle); err != nil {
		t.Fatalf("load other task title: %v", err)
	}
	if otherTitle != wantOtherTitle {
		t.Fatalf("notification task_title = %q, want %q", otherTitle, wantOtherTitle)
	}
}

func TestTaskStatusNotificationUsesDescriptionForUntitledTaskAndDeduplicates(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/tasks", bytes.NewBufferString(`{"title":"","description":"修复通知中的空任务名称","acceptanceCriteria":"","priority":"normal"}`)))
	if response.Code != http.StatusCreated {
		t.Fatalf("create untitled task: %d body=%s", response.Code, response.Body.String())
	}
	var task Task
	if err := json.NewDecoder(response.Body).Decode(&task); err != nil {
		t.Fatalf("decode task: %v", err)
	}

	server.notifyTaskStatusChange(context.Background(), task.ID, taskDone)
	server.notifyTaskStatusChange(context.Background(), task.ID, taskDone)

	var count int
	var body string
	if err := server.db.QueryRow(`select count(*), max(body) from notifications where task_id=? and type='task.done'`, task.ID).Scan(&count, &body); err != nil {
		t.Fatalf("load notification: %v", err)
	}
	if count != 1 {
		t.Fatalf("notification count = %d, want 1", count)
	}
	if !strings.Contains(body, "修复通知中的空任务名称") || strings.Contains(body, "任务「」") {
		t.Fatalf("notification body = %q, want task description fallback", body)
	}
}

func TestOrchestrationNotificationsUseDescriptionForUntitledTask(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/tasks", bytes.NewBufferString(`{"title":"","description":"修复编排通知中的空任务名称","acceptanceCriteria":"","priority":"normal"}`)))
	if response.Code != http.StatusCreated {
		t.Fatalf("create untitled task: %d body=%s", response.Code, response.Body.String())
	}
	var task Task
	if err := json.NewDecoder(response.Body).Decode(&task); err != nil {
		t.Fatalf("decode task: %v", err)
	}
	job := OrchestrationJob{ProjectID: projectID, TaskID: task.ID}
	server.notifyOrchestrationNeedsHuman(context.Background(), job, errors.New("verification failed"))
	server.notifyOrchestrationRetry(context.Background(), job, errors.New("retrying"))
	server.notifyOrchestrationPaused(context.Background(), projectID, task.ID)
	server.notifyOrchestrationResumed(context.Background(), projectID, task.ID)

	rows, err := server.db.Query(`select body from notifications where task_id=? order by created_at,id`, task.ID)
	if err != nil {
		t.Fatalf("load orchestration notifications: %v", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			t.Fatalf("scan notification body: %v", err)
		}
		count++
		if !strings.Contains(body, "修复编排通知中的空任务名称") || strings.Contains(body, "任务「」") {
			t.Fatalf("notification body=%q, want task description fallback", body)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate orchestration notifications: %v", err)
	}
	if count != 4 {
		t.Fatalf("notification count=%d, want 4", count)
	}
}

func TestMigrateNotificationsAddsDedupeKeyToExistingTable(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`create table notifications (
		id text primary key,
		type text not null,
		project_id text not null,
		project_name text not null default '',
		conversation_id text not null default '',
		task_id text not null default '',
		title text not null,
		body text not null,
		priority text not null default 'normal',
		action_url text not null,
		dismissed integer not null default 0,
		created_at datetime not null
	)`); err != nil {
		t.Fatalf("create legacy notifications table: %v", err)
	}
	server := &Server{db: db}
	if err := server.migrateNotifications(context.Background()); err != nil {
		t.Fatalf("migrate notifications: %v", err)
	}
	if _, err := db.Exec(`insert into notifications (id,type,project_id,title,body,priority,action_url,created_at,dedupe_key) values ('first','task.done','project','title','body','normal','/','2026-01-01','same-event')`); err != nil {
		t.Fatalf("insert first deduplicated notification: %v", err)
	}
	if _, err := db.Exec(`insert into notifications (id,type,project_id,title,body,priority,action_url,created_at,dedupe_key) values ('second','task.done','project','title','body','normal','/','2026-01-01','same-event')`); err == nil {
		t.Fatal("duplicate dedupe key was accepted")
	}
}

// 修复之前删掉的实体不会经过正常删除路径：启动时要按项目 / 会话 / 定时任务三种
// 目标清掉孤儿通知，同时不能误删目标仍存在的行。
func TestPruneOrphanedNotificationsRemovesRowsWithoutTargets(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('alive','Alive',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,is_current,created_at) values ('alive-conv','alive','alive-session','idle',1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into scheduled_tasks (id,project_id,title,prompt,schedule_type,timezone,created_at,updated_at) values ('alive-sched','alive','Scheduled','prompt','daily','UTC',?,?)`, now, now); err != nil {
		t.Fatalf("insert scheduled task: %v", err)
	}
	for _, item := range []struct {
		id, projectID, conversationID, scheduledTaskID, actionURL string
	}{
		{id: "notif-alive-project", projectID: "alive", actionURL: "/"},
		{id: "notif-orphan-project", projectID: "already-deleted", actionURL: "/"},
		{id: "notif-alive-conv", projectID: "alive", conversationID: "alive-conv", actionURL: "/projects/alive/conversations/alive-conv"},
		{id: "notif-orphan-conv", projectID: "alive", conversationID: "already-deleted", actionURL: "/projects/alive/conversations/already-deleted"},
		{id: "notif-alive-sched", projectID: "alive", conversationID: "alive-conv", scheduledTaskID: "alive-sched", actionURL: "/projects/alive/tasks/schedules/alive-sched"},
		{id: "notif-orphan-sched", projectID: "alive", scheduledTaskID: "already-deleted", actionURL: "/projects/alive/tasks/schedules/already-deleted"},
		// 修复前没有 scheduled_task_id 的旧行，只能按 action_url 认目标。
		{id: "notif-alive-legacy-sched", projectID: "alive", conversationID: "alive-conv", actionURL: "/projects/alive/tasks/schedules/alive-sched"},
		{id: "notif-orphan-legacy-sched", projectID: "alive", actionURL: "/projects/alive/tasks/schedules/already-deleted"},
	} {
		if _, err := server.db.Exec(`insert into notifications (id,type,project_id,conversation_id,scheduled_task_id,title,body,action_url,created_at) values (?,?,?,?,?,?,?,?,?)`,
			item.id, "task.done", item.projectID, item.conversationID, item.scheduledTaskID, "标题", "正文", item.actionURL, now); err != nil {
			t.Fatalf("insert notification %s: %v", item.id, err)
		}
	}

	if err := server.pruneOrphanedNotifications(context.Background()); err != nil {
		t.Fatalf("prune orphaned notifications: %v", err)
	}
	for _, id := range []string{"notif-orphan-project", "notif-orphan-conv", "notif-orphan-sched", "notif-orphan-legacy-sched"} {
		var remaining int
		if err := server.db.QueryRow(`select count(*) from notifications where id=?`, id).Scan(&remaining); err != nil {
			t.Fatalf("count orphan notification %s: %v", id, err)
		}
		if remaining != 0 {
			t.Fatalf("orphan notification %s survived prune: count=%d", id, remaining)
		}
	}
	for _, id := range []string{"notif-alive-project", "notif-alive-conv", "notif-alive-sched", "notif-alive-legacy-sched"} {
		var remaining int
		if err := server.db.QueryRow(`select count(*) from notifications where id=?`, id).Scan(&remaining); err != nil {
			t.Fatalf("count live notification %s: %v", id, err)
		}
		if remaining != 1 {
			t.Fatalf("notification %s with an existing target was pruned: count=%d", id, remaining)
		}
	}
}

func TestBroadcastNotificationSkipsDeletedProject(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('live','Live',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	makeEvent := func(id, projectID string) NotificationEvent {
		return NotificationEvent{
			ID: id, Type: "task.done", ProjectID: projectID, ProjectName: projectID,
			Title: "任务已完成", Body: "正文", Priority: "normal",
			ActionURL: "/projects/" + projectID + "/conversations", CreatedAt: now,
		}
	}
	server.broadcastNotification(makeEvent("notif-live", "live"))
	// 模拟"检查项目存在之后、插入之前项目被删"：不存在的项目不能落库。
	server.broadcastNotification(makeEvent("notif-gone", "gone"))

	var remaining int
	if err := server.db.QueryRow(`select count(*) from notifications where id='notif-gone'`).Scan(&remaining); err != nil {
		t.Fatalf("count notification for missing project: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("notification for a missing project was persisted: count=%d", remaining)
	}
	if err := server.db.QueryRow(`select count(*) from notifications where id='notif-live'`).Scan(&remaining); err != nil {
		t.Fatalf("count notification for live project: %v", err)
	}
	if remaining != 1 {
		t.Fatalf("notification for an existing project was dropped: count=%d", remaining)
	}
}

func TestBroadcastNotificationFallsBackWhenConversationDeleted(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('live','Live',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,is_current,created_at) values ('live-conv','live','live-session','idle',1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	makeEvent := func(id, conversationID, scheduledTaskID string) NotificationEvent {
		actionURL := "/projects/live/conversations"
		if conversationID != "" {
			actionURL += "/" + conversationID
		}
		return NotificationEvent{
			ID: id, Type: "task.done", ProjectID: "live", ProjectName: "live",
			ConversationID: conversationID, ScheduledTaskID: scheduledTaskID,
			Title: "任务已完成", Body: "正文", Priority: "normal",
			ActionURL: actionURL, CreatedAt: now,
		}
	}
	server.broadcastNotification(makeEvent("notif-live-conv", "live-conv", ""))
	// 模拟"检查会话存在之后、插入之前会话被删"：通知不能丢，退回项目会话入口。
	server.broadcastNotification(makeEvent("notif-gone-conv", "gone-conv", ""))
	// 定时任务通知的目标是定时任务页，会话只是执行历史：会话不在也保持原样。
	server.broadcastNotification(makeEvent("notif-scheduled-gone-conv", "gone-conv", "sched-1"))
	// 项目级通知（没有具体会话）不受影响。
	server.broadcastNotification(makeEvent("notif-no-conv", "", ""))

	for id, want := range map[string]int{
		"notif-live-conv":           1,
		"notif-gone-conv":           1,
		"notif-scheduled-gone-conv": 1,
		"notif-no-conv":             1,
	} {
		var remaining int
		if err := server.db.QueryRow(`select count(*) from notifications where id=?`, id).Scan(&remaining); err != nil {
			t.Fatalf("count notification %s: %v", id, err)
		}
		if remaining != want {
			t.Fatalf("notification %s count=%d, want %d", id, remaining, want)
		}
	}
	var conversationID, actionURL string
	if err := server.db.QueryRow(`select conversation_id,action_url from notifications where id='notif-gone-conv'`).Scan(&conversationID, &actionURL); err != nil {
		t.Fatalf("load fallback notification: %v", err)
	}
	if conversationID != "" || actionURL != "/projects/live/conversations" {
		t.Fatalf("fallback notification = (conversation_id=%q, action_url=%q), want empty conversation and the project entry", conversationID, actionURL)
	}
	// 定时任务通知不能因为会话被删而退回项目入口 —— 它的跳转目标仍是任务页。
	if err := server.db.QueryRow(`select conversation_id,action_url from notifications where id='notif-scheduled-gone-conv'`).Scan(&conversationID, &actionURL); err != nil {
		t.Fatalf("load scheduled notification: %v", err)
	}
	if conversationID != "gone-conv" || actionURL != "/projects/live/conversations/gone-conv" {
		t.Fatalf("scheduled notification was rewritten: (conversation_id=%q, action_url=%q)", conversationID, actionURL)
	}
}

func TestTaskUpdateRecordsAuditEvent(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Audited task")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+taskID, bytes.NewBufferString(`{"title":"Renamed task","description":"Updated scope.","acceptanceCriteria":"Updated checks.","priority":"high","position":1}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("update task status: %d body=%s", response.Code, response.Body.String())
	}
	var events int
	if err := server.db.QueryRow(`select count(*) from task_events where task_id=? and type='task.updated'`, taskID).Scan(&events); err != nil {
		t.Fatalf("count update events: %v", err)
	}
	if events != 1 {
		t.Fatalf("expected one task.updated event, got %d", events)
	}
}

func TestStreamingTaskDispatchKeepsIndependentTaskRunsInOrder(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	session := newQueuedAgentSession()
	server.runner = queuedStreamingRunner{session: session}
	server.wslRunner = server.runner
	firstTask := createTaskForTest(t, server.routes(), projectID, "First queued task")
	secondTask := createTaskForTest(t, server.routes(), projectID, "Second queued task")
	for _, taskID := range []string{firstTask, secondTask} {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/dispatch", bytes.NewBufferString(`{}`)))
		if response.Code != http.StatusAccepted {
			t.Fatalf("dispatch %s status: %d body=%s", taskID, response.Code, response.Body.String())
		}
	}
	deadline := time.Now().Add(time.Second)
	for session.queuedCount() != 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if session.queuedCount() != 2 {
		t.Fatalf("expected two queued turns, got %d", session.queuedCount())
	}
	if !session.finishNext(nil) {
		t.Fatal("finish first queued task")
	}
	assertTaskStatus(t, server, firstTask, taskAwaitingReview)
	assertTaskStatus(t, server, secondTask, taskRunning)
	if !session.finishNext(nil) {
		t.Fatal("finish second queued task")
	}
	assertTaskStatus(t, server, secondTask, taskAwaitingReview)
	var distinctRuns int
	if err := server.db.QueryRow(`select count(distinct run_id) from task_runs where task_id in (?,?)`, firstTask, secondTask).Scan(&distinctRuns); err != nil {
		t.Fatalf("count task run identities: %v", err)
	}
	if distinctRuns != 2 {
		t.Fatalf("expected independent task run IDs, got %d", distinctRuns)
	}
}

func TestTaskStopRejectsQueuedStreamingTask(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	session := newQueuedAgentSession()
	server.runner = queuedStreamingRunner{session: session}
	server.wslRunner = server.runner
	firstTask := createTaskForTest(t, server.routes(), projectID, "First queued task")
	queuedTask := createTaskForTest(t, server.routes(), projectID, "Queued task to preserve")
	for _, taskID := range []string{firstTask, queuedTask} {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/dispatch", bytes.NewBufferString(`{}`)))
		if response.Code != http.StatusAccepted {
			t.Fatalf("dispatch %s status: %d body=%s", taskID, response.Code, response.Body.String())
		}
	}
	deadline := time.Now().Add(time.Second)
	for session.queuedCount() != 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+queuedTask+"/stop", nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("stopping a queued task status: got=%d want=%d body=%s", response.Code, http.StatusConflict, response.Body.String())
	}
	if session.queuedCount() != 2 {
		t.Fatalf("stopping queued task must not affect session queue, got %d turns", session.queuedCount())
	}
}

func createTaskForTest(t *testing.T, handler http.Handler, projectID, title string) string {
	t.Helper()
	response := httptest.NewRecorder()
	body := `{"title":"` + title + `","description":"Implement ` + title + ` safely.","acceptanceCriteria":"Tests cover ` + title + `.","priority":"normal"}`
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/tasks", bytes.NewBufferString(body)))
	if response.Code != http.StatusCreated {
		t.Fatalf("create task %q status: %d body=%s", title, response.Code, response.Body.String())
	}
	var task struct{ ID string }
	if err := json.NewDecoder(response.Body).Decode(&task); err != nil {
		t.Fatalf("decode created task: %v", err)
	}
	if task.ID == "" {
		t.Fatalf("created task %q has no ID", title)
	}
	return task.ID
}

func seedTaskConversation(t *testing.T) (*Server, string, string) {
	t.Helper()
	server := newTestServer(t)
	now := time.Now().UTC()
	projectID, conversationID := "project", "conversation"
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,?,?,?,?)`, projectID, "project", t.TempDir(), "wsl-local", "main", true, now); err != nil {
		t.Fatalf("insert task project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values (?,?,?,?,?,?,?)`, conversationID, projectID, "00000000-0000-4000-8000-000000000000", "idle", false, true, now); err != nil {
		t.Fatalf("insert task conversation: %v", err)
	}
	return server, projectID, conversationID
}

func enableOrchestrationForTest(t *testing.T, server *Server, projectID string) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into project_orchestration_configs (project_id,enabled,main_branch,dev_branch,verification_commands,max_fix_rounds,frozen_reason,updated_at) values (?,1,'main','dev','["true"]',3,'',?) on conflict(project_id) do update set enabled=1,verification_commands='["true"]',frozen_reason=''`, projectID, now); err != nil {
		t.Fatalf("enable orchestration: %v", err)
	}
}

func queuePositionForTest(t *testing.T, server *Server, taskID string) int {
	t.Helper()
	var position int
	if err := server.db.QueryRow(`select queue_position from task_orchestration_jobs where task_id=?`, taskID).Scan(&position); err != nil {
		t.Fatalf("load queue position for %s: %v", taskID, err)
	}
	return position
}

func TestEnqueueBatchAddsTasksInOrder(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	taskA := createTaskForTest(t, server.routes(), projectID, "batch A")
	taskB := createTaskForTest(t, server.routes(), projectID, "batch B")
	taskC := createTaskForTest(t, server.routes(), projectID, "batch C")
	body := fmt.Sprintf(`{"taskIds":["%s","%s","%s"]}`, taskA, taskB, taskC)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/enqueue-batch", bytes.NewBufferString(body)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("enqueue-batch: %d body=%s", response.Code, response.Body.String())
	}
	if got := queuePositionForTest(t, server, taskA); got != 1 {
		t.Fatalf("taskA position=%d want 1", got)
	}
	if got := queuePositionForTest(t, server, taskB); got != 2 {
		t.Fatalf("taskB position=%d want 2", got)
	}
	if got := queuePositionForTest(t, server, taskC); got != 3 {
		t.Fatalf("taskC position=%d want 3", got)
	}
}

func TestCreateOrchestrationBatchTakesPolicyAndLeavesTasksForLater(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskA := createTaskForTest(t, server.routes(), projectID, "plan task A")
	taskB := createTaskForTest(t, server.routes(), projectID, "plan task B")
	// 新建只提交名称、上下文继承与执行配置：没有任务，也没有「启用自动队列」开关。
	create := httptest.NewRecorder()
	server.routes().ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches", bytes.NewBufferString(`{"name":"policy plan","conversationStrategy":"continue","mainBranch":"main","devBranch":"develop","agentId":"codex","maxFixRounds":5}`)))
	if create.Code != http.StatusAccepted {
		t.Fatalf("create batch: %d body=%s", create.Code, create.Body.String())
	}
	var batch OrchestrationBatch
	if err := json.Unmarshal(create.Body.Bytes(), &batch); err != nil {
		t.Fatalf("decode batch: %v", err)
	}
	// 创建计划即选定执行策略，并顺带打开项目队列。
	cfg, err := server.orchestrationConfig(context.Background(), projectID)
	if err != nil || !cfg.Enabled || cfg.DevBranch != "develop" || cfg.AgentID != "codex" || cfg.MaxFixRounds != 5 {
		t.Fatalf("policy after create: cfg=%+v err=%v", cfg, err)
	}
	list := httptest.NewRecorder()
	server.routes().ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/orchestration/batches", nil))
	var listed []OrchestrationBatch
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode batches: %v body=%s", err, list.Body.String())
	}
	// 空计划是「刚建好」而不是「已完成」；而且新建的计划默认未开始——子任务加进去只会排队，
	// 必须点过「开始执行」才会被调度器取走。
	if len(listed) != 1 || listed[0].ID != batch.ID || listed[0].TaskCount != 0 || listed[0].Status != "not_started" || listed[0].Started {
		t.Fatalf("empty plan listing=%+v", listed)
	}
	// 任务事后从候选列表加入，并沿用创建计划时定下的策略快照。
	add := httptest.NewRecorder()
	server.routes().ServeHTTP(add, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches/"+batch.ID+"/tasks", bytes.NewBufferString(`{"taskIds":["`+taskA+`","`+taskB+`"]}`)))
	if add.Code != http.StatusNoContent {
		t.Fatalf("add tasks: %d body=%s", add.Code, add.Body.String())
	}
	if got := queuePositionForTest(t, server, taskA); got != 1 {
		t.Fatalf("taskA position=%d want 1", got)
	}
	if got := queuePositionForTest(t, server, taskB); got != 2 {
		t.Fatalf("taskB position=%d want 2", got)
	}
	var snapshot string
	if err := server.db.QueryRow(`select policy_snapshot from task_orchestration_jobs where task_id=?`, taskA).Scan(&snapshot); err != nil {
		t.Fatalf("load policy snapshot: %v", err)
	}
	var snapshotConfig OrchestrationConfig
	if err := json.Unmarshal([]byte(snapshot), &snapshotConfig); err != nil || snapshotConfig.AgentID != "codex" || snapshotConfig.MaxFixRounds != 5 {
		t.Fatalf("job snapshot agent=%q rounds=%d err=%v", snapshotConfig.AgentID, snapshotConfig.MaxFixRounds, err)
	}
}

// 创建计划会把弹窗里的执行配置写回项目策略，但验证命令不在弹窗里：省略的字段
// 必须保持原值，尤其命令不能丢——丢了会直接改掉之后每个任务的收尾校验。
func TestCreateOrchestrationBatchKeepsOmittedPolicyFields(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	create := httptest.NewRecorder()
	server.routes().ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches", bytes.NewBufferString(`{"name":"keeps policy","agentId":"codex"}`)))
	if create.Code != http.StatusAccepted {
		t.Fatalf("create batch: %d body=%s", create.Code, create.Body.String())
	}
	cfg, err := server.orchestrationConfig(context.Background(), projectID)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if len(cfg.VerificationCommands) != 1 || cfg.VerificationCommands[0] != "true" {
		t.Fatalf("verification commands lost: %#v", cfg.VerificationCommands)
	}
	if cfg.AgentID != "codex" || cfg.MainBranch != "main" || cfg.DevBranch != "dev" || cfg.MaxFixRounds != 3 {
		t.Fatalf("omitted policy fields were not preserved: %+v", cfg)
	}
}

// "这个任务已经有编排记录了"这条 409 必须是**中文且给出出路**。
//
// 它原来是一句纯英文（`task 1234 already has an orchestration record`），过不了
// localizedErrorText 的直通判据 → 用户看到"当前操作与进行中的操作冲突，请稍后重试。：
// task 1234 already has an orchestration record"：既没有"进行中的操作"（那一行常常早就
// 结束了），也没告诉用户该走「重新下发」。建计划 / 往计划里加任务两条路径共用它。
func TestOrchestrationRecordConflictExplainsItself(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "record conflict")
	ctx := context.Background()

	write := func(status string) string {
		t.Helper()
		if _, err := server.db.Exec(`delete from task_orchestration_jobs where project_id=?`, projectID); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values (?,?,?,?,?,?,?,?)`,
			"job-"+status, projectID, taskID, 1, status, "{}", now, now); err != nil {
			t.Fatal(err)
		}
		// 与真实出口一致：writeError 会把文案过一遍 localizedHTTPErrorText。
		return localizedHTTPErrorText(http.StatusConflict, server.orchestrationRecordConflict(ctx, taskID))
	}

	// 进行中：让用户等它结束 / 先停掉它。
	inFlight := write(orchestrationImplementing)
	if !containsChinese(inFlight) || !strings.Contains(inFlight, "正在实施") {
		t.Fatalf("进行中的情形没说清那一行在干什么：%q", inFlight)
	}
	if strings.Contains(inFlight, taskFailureFallbackPrefix) || strings.Contains(inFlight, "操作冲突") {
		t.Fatalf("文案被套了兜底前缀：%q", inFlight)
	}

	// 已收口：与单条入队那条同源（指的是同一条出路）。
	settled := write(orchestrationApplied)
	if !containsChinese(settled) || !strings.Contains(settled, "重新下发") {
		t.Fatalf("已收口的情形没指出下一步：%q", settled)
	}
	if strings.Contains(settled, taskFailureFallbackPrefix) || strings.Contains(settled, "操作冲突") {
		t.Fatalf("文案被套了兜底前缀：%q", settled)
	}
	// 不许残留英文（直通判据的硬要求）：这两句里连产品名都不该有，只有中文与标点。
	for _, text := range []string{inFlight, settled} {
		if englishPhraseBeforeChinese(text) != "" {
			t.Fatalf("文案里出现了英文短语：%q", text)
		}
	}
}

// orchestrationJobWillRun 与 nextOrchestrationJob 的 SQL 排除列表是**两份**状态集合，
// 这正是本项目反复踩过的那类"同一集合多处各写一份"。这里用**行为**交叉校验而不是抄字面量：
// 对每个状态各塞一行作业，问一次调度器，两者必须给出同一个答案。
// 将来任一侧加了新状态而另一边忘了改，这条就会红。
func TestOrchestrationJobWillRunMatchesScheduler(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	// 作业行的 task_id 有外键，必须用真实任务；同一行反复换状态即可（每轮先删掉上一次的）。
	taskID := createTaskForTest(t, server.routes(), projectID, "will run cross-check")
	statuses := []string{
		orchestrationQueued, orchestrationPreparing, orchestrationImplementing, orchestrationChecking,
		orchestrationNeedsHuman, orchestrationPaused, orchestrationStopped, orchestrationRemoving,
		orchestrationApplied, "released_to_main", "integrated_to_dev", "awaiting_main",
	}
	for _, status := range statuses {
		if _, err := server.db.Exec(`delete from task_orchestration_jobs where project_id=?`, projectID); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values (?,?,?,?,?,?,?,?)`,
			"job-"+status, projectID, taskID, 1, status, "{}", now, now); err != nil {
			t.Fatal(err)
		}
		next, err := server.nextOrchestrationJob(context.Background(), projectID)
		if err != nil {
			t.Fatalf("%s：调度器查询失败：%v", status, err)
		}
		scheduled := next != nil
		if got := orchestrationJobWillRun(status); got != scheduled {
			t.Fatalf("状态 %s：orchestrationJobWillRun=%v 而调度器会取=%v —— 两份状态集合已经不一致（"+
				"enqueue 的幂等分支会按前者回 202，用户看到成功而队列永不执行）", status, got, scheduled)
		}
	}
}

// 幂等分支只对"还能被调度器取走"的作业成立。
//
// 已收口的那一行（直接模式 applied_to_branch / 已合并 released_to_main / 已进 dev /
// 待合并）永远不会再被调度器取走，而任务本身仍是可入队的 action_required —— 看板照旧
// 渲染「加入自动队列」。原来这里不看状态就 commit + kick + 202，于是界面报"成功"、
// 状态毫无变化，用户可以反复点、每次都"成功"（2026-09-29 定位）。
func TestEnqueueOnSettledOrchestrationIsRefused(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	taskID := createTaskForTest(t, server.routes(), projectID, "settled enqueue")
	first := httptest.NewRecorder()
	server.routes().ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/enqueue", bytes.NewBufferString(`{}`)))
	if first.Code != http.StatusAccepted {
		t.Fatalf("首次入队: %d body=%s", first.Code, first.Body.String())
	}
	// 收口到直接模式的终态（真实写入点在 orchestration.go 的 advanceOrchestrationJob 一侧）。
	if _, err := server.db.Exec(`update task_orchestration_jobs set status=? where task_id=?`, orchestrationApplied, taskID); err != nil {
		t.Fatal(err)
	}
	second := httptest.NewRecorder()
	server.routes().ServeHTTP(second, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/enqueue", bytes.NewBufferString(`{}`)))
	if second.Code != http.StatusConflict {
		t.Fatalf("已收口后再次入队必须回 409（而不是 202 的假成功）: %d body=%s", second.Code, second.Body.String())
	}
	body := second.Body.String()
	// 回执要指一条出路，而且要能直通本地化判据（含中文、没有残留英文，否则会被套上
	// "操作失败，请稍后重试。"那层兜底）。
	if !strings.Contains(body, "重新下发") {
		t.Fatalf("回执没有指出下一步（重新下发）: %s", body)
	}
	if !containsChinese(body) || strings.Contains(body, taskFailureFallbackPrefix) || strings.Contains(body, "操作失败，请稍后重试。") {
		t.Fatalf("回执被套了兜底前缀或没有可读中文: %s", body)
	}
	// 队列那一行不许被改成 queued：那等于把已经落地的编排又跑一遍。
	var status string
	if err := server.db.QueryRow(`select status from task_orchestration_jobs where task_id=?`, taskID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != orchestrationApplied {
		t.Fatalf("作业状态被改动了（已收口的编排不该被重新排队）: %s", status)
	}
}

// 单条入队也必须先落一行项目编排策略：任务失败时的「冻结队列」是 update 这张表的，
// 缺行会让冻结静默失效，队列继续往下跑而不是停下来等人处理。
func TestEnqueueTaskLeavesAPolicyRowBehind(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "single enqueue")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/orchestration/enqueue", bytes.NewBufferString(`{}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("enqueue: %d body=%s", response.Code, response.Body.String())
	}
	var frozenReason string
	if err := server.db.QueryRow(`select coalesce((select frozen_reason from project_orchestration_configs where project_id=?),'<no row>')`, projectID).Scan(&frozenReason); err != nil {
		t.Fatalf("load policy row: %v", err)
	}
	if frozenReason == "<no row>" {
		t.Fatal("enqueue left the project without a policy row; freeze-on-failure would be dropped")
	}
}

func TestCreateOrchestrationBatchRejectsUnknownBranch(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	create := httptest.NewRecorder()
	server.routes().ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches", bytes.NewBufferString(`{"name":"bad plan","mainBranch":"..bad"}`)))
	if create.Code != http.StatusBadRequest {
		t.Fatalf("invalid branch: %d want 400 body=%s", create.Code, create.Body.String())
	}
}

// 「继承上一任务对话摘要」要在「先建计划、后加任务」的新流程下依然成立：队列位置
// 是加入时分配的，后加的任务必须还能按 queue_position 找到它前面的那一条。
func TestBatchContextFollowsTasksAddedAfterPlanCreation(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	taskA := createTaskForTest(t, server.routes(), projectID, "context first")
	taskB := createTaskForTest(t, server.routes(), projectID, "context second")
	create := httptest.NewRecorder()
	server.routes().ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches", bytes.NewBufferString(`{"name":"context plan","conversationStrategy":"continue"}`)))
	if create.Code != http.StatusAccepted {
		t.Fatalf("create batch: %d body=%s", create.Code, create.Body.String())
	}
	var batch OrchestrationBatch
	if err := json.Unmarshal(create.Body.Bytes(), &batch); err != nil {
		t.Fatalf("decode batch: %v", err)
	}
	add := httptest.NewRecorder()
	server.routes().ServeHTTP(add, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches/"+batch.ID+"/tasks", bytes.NewBufferString(`{"taskIds":["`+taskA+`","`+taskB+`"]}`)))
	if add.Code != http.StatusNoContent {
		t.Fatalf("add tasks: %d body=%s", add.Code, add.Body.String())
	}
	jobs := map[string]OrchestrationJob{}
	rows, err := server.db.Query(`select id,project_id,task_id,batch_id,queue_position from task_orchestration_jobs where project_id=?`, projectID)
	if err != nil {
		t.Fatalf("load jobs: %v", err)
	}
	for rows.Next() {
		var job OrchestrationJob
		if err := rows.Scan(&job.ID, &job.ProjectID, &job.TaskID, &job.BatchID, &job.Position); err != nil {
			rows.Close()
			t.Fatalf("scan job: %v", err)
		}
		jobs[job.TaskID] = job
	}
	rows.Close()
	first, second := jobs[taskA], jobs[taskB]
	if first.Position != 1 || second.Position != 2 {
		t.Fatalf("queue positions: first=%d second=%d", first.Position, second.Position)
	}
	if first.BatchID != batch.ID || second.BatchID != batch.ID {
		t.Fatalf("jobs not attached to the plan: first=%q second=%q", first.BatchID, second.BatchID)
	}
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,conversation_id,created_at,updated_at) values (?,?,?,?,?,?,?)`, first.ID, "sha", "task/first", "", conversationID, now, now); err != nil {
		t.Fatalf("insert git record: %v", err)
	}
	if _, err := server.db.Exec(`insert into messages (id,conversation_id,role,content,created_at) values ('prior-message',?,?,?,?)`, conversationID, "user", "上一轮改好了支付回调", now); err != nil {
		t.Fatalf("insert message: %v", err)
	}
	// 计划里的第一条没有前序，不该凭空带上别的对话。
	if context, err := server.batchContext(context.Background(), first); err != nil || context != "" {
		t.Fatalf("first job context=%q err=%v", context, err)
	}
	context, err := server.batchContext(context.Background(), second)
	if err != nil {
		t.Fatalf("second job context: %v", err)
	}
	if !strings.Contains(context, "上一轮改好了支付回调") {
		t.Fatalf("second job did not inherit the previous task context: %q", context)
	}
}

// 编排任务（batch）在后端只是一张标签表：调度器按 queue_position 取活，从不读
// batch_id。所以删除的正确形态是「删掉标签、把子任务脱组」，而不是连 job 一起删——
// 已编排的任务受审计保留策略保护（见 deleteTask），删 job 会静默重开硬删除的口子。
func TestDeleteOrchestrationBatchDetachesJobsAndKeepsTasks(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskA := createTaskForTest(t, server.routes(), projectID, "detach released")
	taskB := createTaskForTest(t, server.routes(), projectID, "detach stopped")
	batch := createBatchForTest(t, server, projectID, "finished plan", taskA, taskB)
	// 只有终态子任务（已合并 / 已停止）的计划才允许删除。
	now := time.Now().UTC()
	if _, err := server.db.Exec(`update task_orchestration_jobs set status='released_to_main',updated_at=? where task_id=?`, now, taskA); err != nil {
		t.Fatalf("release job: %v", err)
	}
	if _, err := server.db.Exec(`update task_orchestration_jobs set status='stopped',updated_at=? where task_id=?`, now, taskB); err != nil {
		t.Fatalf("stop job: %v", err)
	}
	// 给 taskA 挂上真实的 Git 记录：弹窗向用户承诺"worktree、任务分支与执行对话都不受影响"，
	// 这条断言就是守它——将来谁把删除改成顺带清理 Git 资源，这里会红。
	var releasedJobID string
	if err := server.db.QueryRow(`select id from task_orchestration_jobs where task_id=?`, taskA).Scan(&releasedJobID); err != nil {
		t.Fatalf("load job id: %v", err)
	}
	if _, err := server.db.Exec(`insert into git_task_records (job_id,base_dev_sha,task_branch,worktree_path,created_at,updated_at) values (?,'base','task/detach-me','D:/worktrees/detach',?,?)`, releasedJobID, now, now); err != nil {
		t.Fatalf("insert git record: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/"+projectID+"/orchestration/batches/"+batch.ID, nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete batch: %d body=%s", response.Code, response.Body.String())
	}
	var batchCount int
	if err := server.db.QueryRow(`select count(*) from orchestration_batches where id=?`, batch.ID).Scan(&batchCount); err != nil {
		t.Fatalf("count batches: %v", err)
	}
	if batchCount != 0 {
		t.Fatalf("batch row survived the delete: %d", batchCount)
	}
	var jobCount, attached int
	if err := server.db.QueryRow(`select count(*), coalesce(sum(case when batch_id<>'' then 1 else 0 end),0) from task_orchestration_jobs where project_id=?`, projectID).Scan(&jobCount, &attached); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if jobCount != 2 || attached != 0 {
		t.Fatalf("jobs=%d attached=%d, want 2 detached", jobCount, attached)
	}
	var taskCount int
	if err := server.db.QueryRow(`select count(*) from tasks where project_id=?`, projectID).Scan(&taskCount); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	if taskCount != 2 {
		t.Fatalf("tasks=%d, want both tasks kept", taskCount)
	}
	var keptBranch, keptWorktree string
	if err := server.db.QueryRow(`select task_branch,worktree_path from git_task_records where job_id=?`, releasedJobID).Scan(&keptBranch, &keptWorktree); err != nil {
		t.Fatalf("git record must survive the delete: %v", err)
	}
	if keptBranch != "task/detach-me" || keptWorktree != "D:/worktrees/detach" {
		t.Fatalf("git record changed: branch=%q worktree=%q", keptBranch, keptWorktree)
	}
	// 删除后列表里不再有它，脱组的子任务会落到「全部子任务」视图。
	list := httptest.NewRecorder()
	server.routes().ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/orchestration/batches", nil))
	if list.Code != http.StatusOK {
		t.Fatalf("list batches: %d body=%s", list.Code, list.Body.String())
	}
	var batches []OrchestrationBatch
	if err := json.Unmarshal(list.Body.Bytes(), &batches); err != nil {
		t.Fatalf("decode batches: %v", err)
	}
	if len(batches) != 0 {
		t.Fatalf("batches=%#v, want none", batches)
	}
}

func TestDeleteOrchestrationBatchRejectsUnfinishedJobs(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	queuedTask := createTaskForTest(t, server.routes(), projectID, "still queued")
	batch := createBatchForTest(t, server, projectID, "running plan", queuedTask)
	// removing 是唯一只在清理进行中短暂存在的状态（进程中途死掉会留下它，重启时由
	// recoverOrchestration 清掉）。它必须挡删除——用黑名单写这个守卫最容易漏掉它，
	// 因为它在正常流程里几乎看不到。
	for _, status := range []string{"queued", "preparing", "implementing", "checking", "paused", "needs_human", "awaiting_main", "integrated_to_dev", "removing"} {
		// 任何一个可能再跑（或还在等人处理）的子任务都必须挡住删除，否则它会在
		// 恢复执行时静默丢掉所在计划的对话上下文。
		if _, err := server.db.Exec(`update task_orchestration_jobs set status=? where task_id=?`, status, queuedTask); err != nil {
			t.Fatalf("set status %s: %v", status, err)
		}
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/"+projectID+"/orchestration/batches/"+batch.ID, nil))
		if response.Code != http.StatusConflict {
			t.Fatalf("delete with %s job: %d body=%s", status, response.Code, response.Body.String())
		}
		if !strings.Contains(response.Body.String(), "还有未结束的子任务") {
			t.Fatalf("delete with %s job body=%s", status, response.Body.String())
		}
	}
	var batchCount, attached int
	if err := server.db.QueryRow(`select count(*) from orchestration_batches where id=?`, batch.ID).Scan(&batchCount); err != nil {
		t.Fatalf("count batches: %v", err)
	}
	if err := server.db.QueryRow(`select count(*) from task_orchestration_jobs where task_id=? and batch_id=?`, queuedTask, batch.ID).Scan(&attached); err != nil {
		t.Fatalf("count attached jobs: %v", err)
	}
	if batchCount != 1 || attached != 1 {
		t.Fatalf("a refused delete must change nothing: batch=%d attached=%d", batchCount, attached)
	}
}

// 空计划（建完还没加子任务）是最常见的删除场景，守卫不该因为「没有子任务」而拒绝——
// 反过来，将来若有人把守卫改成「必须至少有一条 job」这里会立刻红。
func TestDeleteOrchestrationBatchAllowsEmptyPlan(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	batch := createBatchForTest(t, server, projectID, "empty plan")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/"+projectID+"/orchestration/batches/"+batch.ID, nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete empty batch: %d body=%s", response.Code, response.Body.String())
	}
	var batchCount int
	if err := server.db.QueryRow(`select count(*) from orchestration_batches where project_id=?`, projectID).Scan(&batchCount); err != nil {
		t.Fatalf("count batches: %v", err)
	}
	if batchCount != 0 {
		t.Fatalf("batches=%d, want the empty plan removed", batchCount)
	}
}

// 计划里混有已结束和未结束的子任务时，必须整体拒绝——「已经做完的那部分」不能成为
// 放行的理由，而且已结束那条也不能被顺手脱组（它是同一批进度的一部分，删除必须原子）。
func TestDeleteOrchestrationBatchRejectsMixedStatuses(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	doneTask := createTaskForTest(t, server.routes(), projectID, "already released")
	queuedTask := createTaskForTest(t, server.routes(), projectID, "still queued")
	batch := createBatchForTest(t, server, projectID, "mixed plan", doneTask, queuedTask)
	if _, err := server.db.Exec(`update task_orchestration_jobs set status='released_to_main',updated_at=? where task_id=?`, time.Now().UTC(), doneTask); err != nil {
		t.Fatalf("release job: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/"+projectID+"/orchestration/batches/"+batch.ID, nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("delete mixed plan: %d body=%s", response.Code, response.Body.String())
	}
	var attached int
	if err := server.db.QueryRow(`select count(*) from task_orchestration_jobs where batch_id=?`, batch.ID).Scan(&attached); err != nil {
		t.Fatalf("count attached: %v", err)
	}
	if attached != 2 {
		t.Fatalf("attached=%d, want both jobs still on the plan", attached)
	}
}

// 删除只能作用于目标计划：同项目里另一个计划的子任务不能被脱组，别的项目也不能借自己的
// projectID 删掉本项目的计划（存在性检查必须带 project_id）。
func TestDeleteOrchestrationBatchOnlyTouchesItsOwnPlan(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('other-project','other',?,?,?,?,?)`, t.TempDir(), "wsl-local", "main", true, now); err != nil {
		t.Fatalf("insert second project: %v", err)
	}
	keepTask := createTaskForTest(t, server.routes(), projectID, "keep plan task")
	dropTask := createTaskForTest(t, server.routes(), projectID, "drop plan task")
	keepPlan := createBatchForTest(t, server, projectID, "keep plan", keepTask)
	dropPlan := createBatchForTest(t, server, projectID, "drop plan", dropTask)
	if _, err := server.db.Exec(`update task_orchestration_jobs set status='stopped',updated_at=? where task_id in (?,?)`, now, keepTask, dropTask); err != nil {
		t.Fatalf("stop jobs: %v", err)
	}
	// 换一个真实存在的 projectID 去删这条计划：必须 404，而不是按 id 命中。
	other := httptest.NewRecorder()
	server.routes().ServeHTTP(other, httptest.NewRequest(http.MethodDelete, "/api/projects/other-project/orchestration/batches/"+dropPlan.ID, nil))
	if other.Code != http.StatusNotFound {
		t.Fatalf("cross-project delete: %d body=%s", other.Code, other.Body.String())
	}
	if !strings.Contains(other.Body.String(), "编排任务不存在或已被删除") {
		t.Fatalf("cross-project delete body=%s", other.Body.String())
	}
	var stillThere int
	if err := server.db.QueryRow(`select count(*) from orchestration_batches where id=?`, dropPlan.ID).Scan(&stillThere); err != nil {
		t.Fatalf("count drop plan: %v", err)
	}
	if stillThere != 1 {
		t.Fatalf("a cross-project delete must change nothing, batches=%d", stillThere)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/"+projectID+"/orchestration/batches/"+dropPlan.ID, nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete plan: %d body=%s", response.Code, response.Body.String())
	}
	// 另一个计划的子任务必须原样留在自己的计划里。
	var keptBatchID string
	if err := server.db.QueryRow(`select batch_id from task_orchestration_jobs where task_id=?`, keepTask).Scan(&keptBatchID); err != nil {
		t.Fatalf("load kept job: %v", err)
	}
	if keptBatchID != keepPlan.ID {
		t.Fatalf("the other plan's job was detached: batch_id=%q want %q", keptBatchID, keepPlan.ID)
	}
	var batchCount int
	if err := server.db.QueryRow(`select count(*) from orchestration_batches where project_id=?`, projectID).Scan(&batchCount); err != nil {
		t.Fatalf("count batches: %v", err)
	}
	if batchCount != 1 {
		t.Fatalf("batches=%d, want only the kept plan left", batchCount)
	}
}

// 计划级闸门：新建的计划默认「未开始」，子任务停在队列里，调度器取不到它；点过开始才取到。
func TestOrchestrationBatchStartGatesTheScheduler(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	// 由测试直接取队列，避免后台 worker 抢先执行。
	server.orchestrationMu.Lock()
	server.orchestrationActive[projectID] = true
	server.orchestrationMu.Unlock()
	taskID := createTaskForTest(t, server.routes(), projectID, "gated task")
	batch := createBatchForTest(t, server, projectID, "gated plan", taskID)
	// 加入队列不等于可以跑：这正是用户要的那个闸门。
	if job, err := server.nextOrchestrationJob(context.Background(), projectID); err != nil || job != nil {
		t.Fatalf("unstarted plan must not be schedulable: job=%+v err=%v", job, err)
	}
	start := httptest.NewRecorder()
	server.routes().ServeHTTP(start, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches/"+batch.ID+"/start", nil))
	if start.Code != http.StatusNoContent {
		t.Fatalf("start batch: %d body=%s", start.Code, start.Body.String())
	}
	job, err := server.nextOrchestrationJob(context.Background(), projectID)
	if err != nil || job == nil {
		t.Fatalf("started plan must be schedulable: job=%+v err=%v", job, err)
	}
	if job.TaskID != taskID || job.BatchID != batch.ID {
		t.Fatalf("scheduled the wrong job: %+v", job)
	}
	// 列表里也要如实反映：未开始 → 开始后回到按子任务派生的状态。
	var listed []OrchestrationBatch
	list := httptest.NewRecorder()
	server.routes().ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/orchestration/batches", nil))
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil || len(listed) != 1 {
		t.Fatalf("decode batches: %v body=%s", err, list.Body.String())
	}
	if !listed[0].Started || listed[0].Status != "active" {
		t.Fatalf("started plan listing=%+v", listed[0])
	}
}

// 闸门必须是「过滤」而不是「阻塞」：未开始的计划占着队首时，后面已开始的计划仍要能跑，
// 否则一个还没提交的草稿会把整个项目队列卡死（docs/14 §4.1 的「不跳过」在这里是有意破例的）。
func TestOrchestrationBatchGateDoesNotBlockStartedPlans(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	draftA := createTaskForTest(t, server.routes(), projectID, "draft head")
	draftB := createTaskForTest(t, server.routes(), projectID, "draft head two")
	live := createTaskForTest(t, server.routes(), projectID, "live plan task")
	draftPlan := createBatchForTest(t, server, projectID, "draft plan", draftA, draftB)
	livePlan := createBatchForTest(t, server, projectID, "live plan", live)
	// 位置是「追加到项目队尾」，所以草稿计划占着队首两条，已开始的计划排在后面。
	if !(queuePositionForTest(t, server, draftA) < queuePositionForTest(t, server, draftB) && queuePositionForTest(t, server, draftB) < queuePositionForTest(t, server, live)) {
		t.Fatalf("expected the draft plan to own the queue head: a=%d b=%d live=%d", queuePositionForTest(t, server, draftA), queuePositionForTest(t, server, draftB), queuePositionForTest(t, server, live))
	}
	start := httptest.NewRecorder()
	server.routes().ServeHTTP(start, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches/"+livePlan.ID+"/start", nil))
	if start.Code != http.StatusNoContent {
		t.Fatalf("start live plan: %d body=%s", start.Code, start.Body.String())
	}
	job, err := server.nextOrchestrationJob(context.Background(), projectID)
	if err != nil || job == nil || job.BatchID != livePlan.ID {
		t.Fatalf("a gated plan must not block the queue behind it: job=%+v err=%v", job, err)
	}
	// 再把草稿也启动：队首回到位置更靠前的那条，说明顺序没有被闸门打乱。
	startDraft := httptest.NewRecorder()
	server.routes().ServeHTTP(startDraft, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches/"+draftPlan.ID+"/start", nil))
	if startDraft.Code != http.StatusNoContent {
		t.Fatalf("start draft plan: %d body=%s", startDraft.Code, startDraft.Body.String())
	}
	job, err = server.nextOrchestrationJob(context.Background(), projectID)
	if err != nil || job == nil || job.TaskID != draftA {
		t.Fatalf("queue order must hold among started plans: job=%+v err=%v", job, err)
	}
}

// 开始是幂等的，而且要能区分「计划不存在」和「本来就已开始」——不能把重复点击报成 404，
// 那会让用户以为计划被删了。
func TestStartOrchestrationBatchIsIdempotent(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	batch := createBatchForTest(t, server, projectID, "idempotent plan")
	start := func(attempt int) {
		t.Helper()
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches/"+batch.ID+"/start", nil))
		if response.Code != http.StatusNoContent {
			t.Fatalf("start attempt %d: %d body=%s", attempt, response.Code, response.Body.String())
		}
	}
	start(1)
	var startedAt string
	if err := server.db.QueryRow(`select coalesce(started_at,'') from orchestration_batches where id=?`, batch.ID).Scan(&startedAt); err != nil {
		t.Fatalf("load started_at: %v", err)
	}
	if startedAt == "" {
		t.Fatal("start must record a timestamp")
	}

	// 第二次点击不能把开始时间又刷一遍（那就成了"每次点都算重新开始"）。
	//
	// ⚠️ 断言方式：先往库里塞一个**哨兵值**，再点第二次，看它有没有被改写。
	// 直接比较两次读到的真实时间是不行的 —— 两次点击落在同一秒时，"改写了"与"没改"长得一样
	// （这条原来连比较都没有：两次点击都做完之后才读了一遍，等于没有任何断言，2026-09-29 复查）。
	const sentinel = "2020-01-01 00:00:00"
	if _, err := server.db.Exec(`update orchestration_batches set started_at=? where id=?`, sentinel, batch.ID); err != nil {
		t.Fatal(err)
	}
	start(2)
	var after string
	if err := server.db.QueryRow(`select coalesce(started_at,'') from orchestration_batches where id=?`, batch.ID).Scan(&after); err != nil {
		t.Fatalf("reload started_at: %v", err)
	}
	if after != sentinel {
		t.Fatalf("重复点击改写了开始时间：哨兵 %q 变成了 %q", sentinel, after)
	}
	missing := httptest.NewRecorder()
	server.routes().ServeHTTP(missing, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches/missing/start", nil))
	if missing.Code != http.StatusNotFound || !strings.Contains(missing.Body.String(), "编排任务不存在或已被删除") {
		t.Fatalf("start unknown batch: %d body=%s", missing.Code, missing.Body.String())
	}
}

// 未开始的计划不能直接删除，只要它还有子任务。这不是保守：删除会把子任务脱组（batch_id=”），
// 而脱组的作业在闸门判定里等同于「单条入队」→ 会立刻开跑，正好是用户最不想要的。守卫是承重的。
func TestDeleteUnstartedBatchStaysBlockedWhileItHasQueuedJobs(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "draft task")
	batch := createBatchForTest(t, server, projectID, "draft plan", taskID)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/"+projectID+"/orchestration/batches/"+batch.ID, nil))
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "还有未结束的子任务") {
		t.Fatalf("delete unstarted plan: %d body=%s", response.Code, response.Body.String())
	}
	var attached string
	if err := server.db.QueryRow(`select batch_id from task_orchestration_jobs where task_id=?`, taskID).Scan(&attached); err != nil {
		t.Fatalf("load job: %v", err)
	}
	if attached != batch.ID {
		t.Fatalf("a refused delete must not detach the job: batch_id=%q", attached)
	}
}

// 引入闸门时已经存在的计划必须视为已开始（否则升级后平台上所有排队/在跑的计划一起停住），
// 而**之后**新建的计划不能被同一段回填补成已开始——回填只能发生在列新建那一次。
func TestOrchestrationBatchStartMigrationBackfillsOnlyOnce(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := server.migrateOrchestration(ctx); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}
	// 造一个「闸门之前就存在」的库：把列删掉，按老表结构插一条计划，再跑一次迁移。
	if _, err := server.db.Exec(`alter table orchestration_batches drop column started_at`); err != nil {
		t.Fatalf("drop column: %v", err)
	}
	if _, err := server.db.Exec(`insert into orchestration_batches (id,project_id,name,conversation_strategy,created_at,updated_at) values ('legacy',?,'老计划','new',?,?)`, projectID, now, now); err != nil {
		t.Fatalf("insert legacy batch: %v", err)
	}
	if err := server.migrateOrchestration(ctx); err != nil {
		t.Fatalf("migrate with legacy row: %v", err)
	}
	var legacyStarted bool
	if err := server.db.QueryRow(`select started_at is not null from orchestration_batches where id='legacy'`).Scan(&legacyStarted); err != nil {
		t.Fatalf("load legacy plan: %v", err)
	}
	if !legacyStarted {
		t.Fatal("a plan that predates the gate must be treated as started")
	}
	// 再建一个新计划，然后重复跑迁移：它必须仍然是「未开始」。
	fresh := createBatchForTest(t, server, projectID, "fresh plan")
	if err := server.migrateOrchestration(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	var freshStarted bool
	if err := server.db.QueryRow(`select started_at is not null from orchestration_batches where id=?`, fresh.ID).Scan(&freshStarted); err != nil {
		t.Fatalf("load fresh plan: %v", err)
	}
	if freshStarted {
		t.Fatal("the backfill must only run when the column is first added, otherwise every restart starts unstarted plans")
	}
}

func TestDeleteOrchestrationBatchRejectsUnknownBatch(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/"+projectID+"/orchestration/batches/missing", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("delete unknown batch: %d body=%s", response.Code, response.Body.String())
	}
	// 文案也要锁住：删掉 app.go 里那条映射后接口照样 404，只有断言正文才能发现译文退化。
	if !strings.Contains(response.Body.String(), "编排任务不存在或已被删除") {
		t.Fatalf("delete unknown batch body=%s", response.Body.String())
	}
}

// createBatchForTest 走真实 HTTP 建计划并把任务追加进去，返回建好的计划。
func createBatchForTest(t *testing.T, server *Server, projectID, name string, taskIDs ...string) OrchestrationBatch {
	t.Helper()
	create := httptest.NewRecorder()
	server.routes().ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches", bytes.NewBufferString(`{"name":"`+name+`","conversationStrategy":"continue"}`)))
	if create.Code != http.StatusAccepted {
		t.Fatalf("create batch %q: %d body=%s", name, create.Code, create.Body.String())
	}
	var batch OrchestrationBatch
	if err := json.Unmarshal(create.Body.Bytes(), &batch); err != nil {
		t.Fatalf("decode batch: %v", err)
	}
	if len(taskIDs) == 0 {
		return batch
	}
	quoted := make([]string, 0, len(taskIDs))
	for _, taskID := range taskIDs {
		quoted = append(quoted, `"`+taskID+`"`)
	}
	add := httptest.NewRecorder()
	server.routes().ServeHTTP(add, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/batches/"+batch.ID+"/tasks", bytes.NewBufferString(`{"taskIds":[`+strings.Join(quoted, ",")+`]}`)))
	if add.Code != http.StatusNoContent {
		t.Fatalf("add tasks to %q: %d body=%s", name, add.Code, add.Body.String())
	}
	return batch
}

func TestEnqueueBatchRejectsDuplicates(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	taskA := createTaskForTest(t, server.routes(), projectID, "dup A")
	body := fmt.Sprintf(`{"taskIds":["%s","%s"]}`, taskA, taskA)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/enqueue-batch", bytes.NewBufferString(body)))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("duplicate enqueue-batch: %d want 400", response.Code)
	}
}

func TestEnqueueBatchRejectsIneligibleTaskAsConflict(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	taskA := createTaskForTest(t, server.routes(), projectID, "eligible")
	taskB := createTaskForTest(t, server.routes(), projectID, "ineligible")
	if _, err := server.db.Exec(`update tasks set status='running' where id=?`, taskB); err != nil {
		t.Fatalf("mark task running: %v", err)
	}
	body := fmt.Sprintf(`{"taskIds":["%s","%s"]}`, taskA, taskB)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/enqueue-batch", bytes.NewBufferString(body)))
	if response.Code != http.StatusConflict {
		t.Fatalf("ineligible enqueue-batch: %d want 409", response.Code)
	}
}

func TestEnqueueBatchRejectsUnknownTaskAsNotFound(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	body := `{"taskIds":["00000000-0000-0000-0000-000000000000"]}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/enqueue-batch", bytes.NewBufferString(body)))
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown enqueue-batch: %d want 404", response.Code)
	}
}

func TestEnqueueBatchRejectsForeignTaskAsBadRequest(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	// Create a task under a different project.
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('other','other',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert other project: %v", err)
	}
	foreignTask := createTaskForTest(t, server.routes(), "other", "foreign")
	body := fmt.Sprintf(`{"taskIds":["%s"]}`, foreignTask)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/orchestration/enqueue-batch", bytes.NewBufferString(body)))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("foreign enqueue-batch: %d want 400", response.Code)
	}
}

func TestDequeueRemovesQueuedTaskAndCompactsPositions(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	taskA := createTaskForTest(t, server.routes(), projectID, "dequeue A")
	taskB := createTaskForTest(t, server.routes(), projectID, "dequeue B")
	taskC := createTaskForTest(t, server.routes(), projectID, "dequeue C")
	now := time.Now().UTC()
	for i, id := range []string{taskA, taskB, taskC} {
		if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values (?,?,?,?,'queued','{}',?,?)`, fmt.Sprintf("job-%d", i), projectID, id, i+1, now, now); err != nil {
			t.Fatalf("insert job: %v", err)
		}
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/tasks/"+taskB+"/orchestration/dequeue", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("dequeue: %d body=%s", response.Code, response.Body.String())
	}
	var count int
	if err := server.db.QueryRow(`select count(*) from task_orchestration_jobs where task_id=?`, taskB).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("dequeued task still has a job")
	}
	if got := queuePositionForTest(t, server, taskA); got != 1 {
		t.Fatalf("taskA position=%d want 1 after compact", got)
	}
	if got := queuePositionForTest(t, server, taskC); got != 2 {
		t.Fatalf("taskC position=%d want 2 after compact", got)
	}
}

func TestDequeueRefusesRunningJob(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	taskA := createTaskForTest(t, server.routes(), projectID, "running dequeue")
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('job','project',?,1,'implementing','{}',?,?)`, taskA, now, now); err != nil {
		t.Fatalf("insert job: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/tasks/"+taskA+"/orchestration/dequeue", nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("dequeue implementing: %d want 409", response.Code)
	}
}

func TestDequeueTargetsActiveJobAmongStaleRecords(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	taskA := createTaskForTest(t, server.routes(), projectID, "finished task")
	now := time.Now().UTC()
	// A finished (integrated_to_dev) job: the task is not in the active queue,
	// so dequeue should report it as not queued rather than refusing.
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values ('stale','project',?,1,'integrated_to_dev','{}',?,?)`, taskA, now, now); err != nil {
		t.Fatalf("insert finished job: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/tasks/"+taskA+"/orchestration/dequeue", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("dequeue finished task: %d want 404 body=%s", response.Code, response.Body.String())
	}
}

func TestReorderReordersQueuedTasks(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	taskA := createTaskForTest(t, server.routes(), projectID, "reorder A")
	taskB := createTaskForTest(t, server.routes(), projectID, "reorder B")
	taskC := createTaskForTest(t, server.routes(), projectID, "reorder C")
	now := time.Now().UTC()
	for i, id := range []string{taskA, taskB, taskC} {
		if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values (?,?,?,?,'queued','{}',?,?)`, fmt.Sprintf("job-%d", i), projectID, id, i+1, now, now); err != nil {
			t.Fatalf("insert job: %v", err)
		}
	}
	body := fmt.Sprintf(`{"taskIds":["%s","%s","%s"]}`, taskC, taskA, taskB)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/projects/"+projectID+"/orchestration/order", bytes.NewBufferString(body)))
	if response.Code != http.StatusNoContent {
		t.Fatalf("reorder: %d body=%s", response.Code, response.Body.String())
	}
	if got := queuePositionForTest(t, server, taskC); got != 1 {
		t.Fatalf("taskC position=%d want 1", got)
	}
	if got := queuePositionForTest(t, server, taskA); got != 2 {
		t.Fatalf("taskA position=%d want 2", got)
	}
	if got := queuePositionForTest(t, server, taskB); got != 3 {
		t.Fatalf("taskB position=%d want 3", got)
	}
}

func TestReorderRejectsPartialList(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	enableOrchestrationForTest(t, server, projectID)
	taskA := createTaskForTest(t, server.routes(), projectID, "partial A")
	taskB := createTaskForTest(t, server.routes(), projectID, "partial B")
	now := time.Now().UTC()
	for i, id := range []string{taskA, taskB} {
		if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,policy_snapshot,created_at,updated_at) values (?,?,?,?,'queued','{}',?,?)`, fmt.Sprintf("job-%d", i), projectID, id, i+1, now, now); err != nil {
			t.Fatalf("insert job: %v", err)
		}
	}
	body := fmt.Sprintf(`{"taskIds":["%s"]}`, taskA)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/projects/"+projectID+"/orchestration/order", bytes.NewBufferString(body)))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("partial reorder: %d want 400", response.Code)
	}
}

func TestOrchestrationDispatchLinksIntentAndRunInOneTransaction(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	server.runner = runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil })
	server.wslRunner = server.runner
	taskID := createTaskForTest(t, server.routes(), projectID, "intent linkage")
	var projectPath string
	if err := server.db.QueryRow(`select path from projects where id=?`, projectID).Scan(&projectPath); err != nil {
		t.Fatalf("load project path: %v", err)
	}
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into task_orchestration_jobs (id,project_id,task_id,queue_position,status,attempt,lease_token,policy_snapshot,created_at,updated_at) values ('job',?,?,1,'preparing',1,1,'{}',?,?)`, projectID, taskID, now, now); err != nil {
		t.Fatalf("insert job: %v", err)
	}
	if _, err := server.db.Exec(`insert into task_execution_intents (id,job_id,phase,attempt,status,created_at,updated_at) values ('intent','job','implementation',1,'pending',?,?)`, now, now); err != nil {
		t.Fatalf("insert intent: %v", err)
	}

	result, status, err := server.dispatchTaskByIDInWorkspaceWithExecutionIntent(context.Background(), taskID, projectPath, "", "intent")
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("dispatch result=%#v status=%d err=%v", result, status, err)
	}
	var runID, intentStatus string
	if err := server.db.QueryRow(`select run_id,status from task_execution_intents where id='intent'`).Scan(&runID, &intentStatus); err != nil {
		t.Fatalf("load intent: %v", err)
	}
	if runID != result.RunID || intentStatus != "started" {
		t.Fatalf("intent linkage: run=%q status=%q result=%q", runID, intentStatus, result.RunID)
	}
}

func assertTaskStatus(t *testing.T, server *Server, taskID, want string) {
	t.Helper()
	var status string
	if err := server.db.QueryRow(`select status from tasks where id=?`, taskID).Scan(&status); err != nil {
		t.Fatalf("read task status: %v", err)
	}
	if status != want {
		t.Fatalf("task status: got=%q want=%q", status, want)
	}
}

func containsArgument(args []string, value string) bool {
	return strings.Contains("\x00"+strings.Join(args, "\x00")+"\x00", "\x00"+value+"\x00")
}

func containsArguments(args []string, values ...string) bool {
	for index := 0; index+len(values) <= len(args); index++ {
		matched := true
		for offset, value := range values {
			if args[index+offset] != value {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func waitForConversationIdle(t *testing.T, server *Server, conversationID string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := server.db.QueryRow(`select status from conversations where id=?`, conversationID).Scan(&status); err != nil {
			t.Fatalf("read conversation status: %v", err)
		}
		if status == "idle" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("conversation did not return to idle")
}

func waitForRunStatus(t *testing.T, server *Server, conversationID, want string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var status string
		err := server.db.QueryRow(`select status from runs where conversation_id=? order by created_at desc limit 1`, conversationID).Scan(&status)
		if err != nil {
			t.Fatalf("read run status: %v", err)
		}
		if status == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("run did not reach status %q", want)
}

func TestGitSnapshotParsesNULPathsAndMissingUpstream(t *testing.T) {
	repo := newTempGitRepository(t)
	path := "已修改\n文件.txt"
	// Windows Win32 paths reject newlines. A non-ASCII path still verifies the
	// NUL-delimited porcelain parser on that platform.
	if runtime.GOOS == "windows" {
		path = "已修改 文件.txt"
	}
	writeGitTestFile(t, repo, path, "one\n")

	snapshot, err := newGitRunner().Snapshot(context.Background(), repo)
	if err != nil {
		t.Fatalf("read Git snapshot: %v", err)
	}
	if snapshot.Worktree.Untracked != 1 {
		t.Fatalf("untracked count: got=%d want=1", snapshot.Worktree.Untracked)
	}
	if snapshot.Head.Upstream != "" || snapshot.Head.Ahead != 0 || snapshot.Head.Behind != 0 {
		t.Fatalf("unexpected upstream summary: %#v", snapshot.Head)
	}
}

func TestGitDiffDoesNotRunTextconv(t *testing.T) {
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, ".gitattributes", "asset.bin diff=sentinel\n")
	writeGitTestFile(t, repo, "asset.bin", "before\n")
	runGitForTest(t, repo, "add", ".gitattributes", "asset.bin")
	runGitForTest(t, repo, "commit", "-m", "add binary asset")
	runGitForTest(t, repo, "config", "diff.sentinel.textconv", "sh -c 'touch textconv-ran; cat'")
	writeGitTestFile(t, repo, "asset.bin", "after\n")

	if _, err := newGitRunner().Diff(context.Background(), repo, "asset.bin", gitDiffWorktree); err != nil {
		t.Fatalf("read Git diff: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "textconv-ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("textconv was executed while reading diff")
	}
}

func TestGitLogAndBranchesUseMachineReadableFields(t *testing.T) {
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	writeGitTestFile(t, repo, "readme.txt", "two\n")
	runGitForTest(t, repo, "commit", "-am", "second commit")

	runner := newGitRunner()
	commits, err := runner.Log(context.Background(), repo, "main", 10)
	if err != nil {
		t.Fatalf("read Git log: %v", err)
	}
	if len(commits) != 2 || commits[0].Subject != "second commit" || commits[0].OID == "" {
		t.Fatalf("unexpected commits: %#v", commits)
	}
	branches, err := runner.Branches(context.Background(), repo)
	if err != nil {
		t.Fatalf("read Git branches: %v", err)
	}
	if len(branches) != 1 || branches[0].Name != "main" || !branches[0].Current || branches[0].Remote {
		t.Fatalf("unexpected branches: %#v", branches)
	}
}

func TestGitChangesParseRenameDestinationAndSource(t *testing.T) {
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "old-name.txt", "content\n")
	runGitForTest(t, repo, "add", "old-name.txt")
	runGitForTest(t, repo, "commit", "-m", "add old name")
	runGitForTest(t, repo, "mv", "old-name.txt", "new-name.txt")

	changes, err := newGitRunner().Changes(context.Background(), repo)
	if err != nil {
		t.Fatalf("read renamed Git change: %v", err)
	}
	if len(changes) != 1 || !changes[0].Renamed || changes[0].Path != "new-name.txt" || changes[0].OriginalPath != "old-name.txt" {
		t.Fatalf("unexpected rename change: %#v", changes)
	}
}

func TestGitLogPageSearchAndSkip(t *testing.T) {
	repo := newTempGitRepository(t)
	for _, subject := range []string{"alpha init", "third party feat", "ALPHA docs", "chore cleanup"} {
		writeGitTestFile(t, repo, "readme.txt", subject+"\n")
		runGitForTest(t, repo, "add", "readme.txt")
		runGitForTest(t, repo, "commit", "-m", subject)
	}
	runner := newGitRunner()

	// 关键字检索：字面量、忽略大小写，命中提交信息（subject）。
	matched, err := runner.LogPage(context.Background(), repo, "main", 100, 0, "alpha")
	if err != nil {
		t.Fatalf("search Git log: %v", err)
	}
	if len(matched) != 2 {
		t.Fatalf("expected 2 matches, got %d: %#v", len(matched), matched)
	}

	// 分页跳过：skip=2 应只剩最后两个较新的提交。
	paged, err := runner.LogPage(context.Background(), repo, "main", 100, 2, "")
	if err != nil {
		t.Fatalf("page Git log: %v", err)
	}
	if len(paged) != 2 || paged[0].Subject != "third party feat" || paged[1].Subject != "alpha init" {
		t.Fatalf("unexpected paged commits: %#v", paged)
	}

	// 检索 + 分页组合：跳过一条命中后应只剩最旧的那条。
	combo, err := runner.LogPage(context.Background(), repo, "main", 100, 1, "alpha")
	if err != nil {
		t.Fatalf("search-and-page Git log: %v", err)
	}
	if len(combo) != 1 || combo[0].Subject != "alpha init" {
		t.Fatalf("unexpected search-and-page commits: %#v", combo)
	}
}

func TestGitLogRejectsRevisionExpressions(t *testing.T) {
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	writeGitTestFile(t, repo, "readme.txt", "two\n")
	runGitForTest(t, repo, "commit", "-am", "second commit")

	if _, err := newGitRunner().Log(context.Background(), repo, "HEAD^", 10); err == nil {
		t.Fatal("revision expression was accepted")
	}
}

func TestGitLogRejectsTagNamesThatWereNotEnumeratedAsBranches(t *testing.T) {
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	runGitForTest(t, repo, "tag", "v1")

	if _, err := newGitRunner().Log(context.Background(), repo, "v1", 10); err == nil {
		t.Fatal("tag name was accepted as a client-selected log ref")
	}
}

func TestGitBranchUsesConstrainedRunnerEnvironment(t *testing.T) {
	repo := newTempGitRepository(t)
	otherRepo := newTempGitRepository(t)
	runGitForTest(t, otherRepo, "checkout", "-b", "other")
	t.Setenv("GIT_DIR", filepath.Join(otherRepo, ".git"))

	branch, ready := gitBranch(context.Background(), repo)
	if !ready || branch != "main" {
		t.Fatalf("Git branch used inherited repository override: branch=%q ready=%t", branch, ready)
	}
}

func TestWaitForGitCommandHasFinalBound(t *testing.T) {
	done := make(chan error)
	if waitForGitCommand(nil, done, time.Millisecond, time.Millisecond) {
		t.Fatal("wait unexpectedly completed")
	}
}

func TestGitCommandEnvironmentDisablesInheritedAskpassAndDangerousProtocols(t *testing.T) {
	env := gitCommandEnvironment([]string{"PATH=/usr/bin", "GIT_ASKPASS=/tmp/unsafe", "GIT_TERMINAL_PROMPT=1", "GIT_CONFIG_COUNT=1", "GIT_DIR=/tmp/other-repository", "GIT_WORK_TREE=/tmp/other-worktree", "GIT_INDEX_FILE=/tmp/other-index", "GIT_COMMON_DIR=/tmp/other-common", "GIT_OBJECT_DIRECTORY=/tmp/other-objects", "GIT_ALTERNATE_OBJECT_DIRECTORIES=/tmp/other-alternates", "GIT_OPTIONAL_LOCKS=1"})
	values := map[string]string{}
	for _, entry := range env {
		parts := strings.SplitN(entry, "=", 2)
		values[parts[0]] = parts[1]
	}
	if values["GIT_OPTIONAL_LOCKS"] != "0" {
		t.Fatalf("read operations may refresh a supervised index: %#v", values)
	}
	if values["GIT_ASKPASS"] != "" || values["GIT_TERMINAL_PROMPT"] != "0" || values["GIT_CONFIG_COUNT"] != "2" || values["GIT_CONFIG_KEY_0"] != "protocol.ext.allow" || values["GIT_CONFIG_VALUE_0"] != "never" || values["GIT_CONFIG_KEY_1"] != "protocol.file.allow" || values["GIT_CONFIG_VALUE_1"] != "never" {
		t.Fatalf("unsafe Git environment: %#v", values)
	}
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES"} {
		if _, found := values[key]; found {
			t.Fatalf("Git repository override %s was inherited: %#v", key, values)
		}
	}
}

func TestGitSnapshotIgnoresStderrWhenParsingPorcelain(t *testing.T) {
	requirePOSIXShell(t)
	git := writeFakeGit(t, "printf '# branch.oid (initial)\\000# branch.head main\\000? actual.txt\\000'\nprintf '? stderr-injection.txt\\000' >&2\n")
	t.Setenv("PATH", filepath.Dir(git)+string(os.PathListSeparator)+os.Getenv("PATH"))

	snapshot, err := newGitRunner().Snapshot(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("read Git snapshot: %v", err)
	}
	if snapshot.Worktree.Untracked != 1 {
		t.Fatalf("stderr must not be parsed as porcelain: %#v", snapshot)
	}
}

func TestGitValidationRejectsSpecialRefAndPathspec(t *testing.T) {
	if err := validateGitRef("@"); err == nil {
		t.Fatal("Git HEAD shorthand was accepted")
	}
	if err := validateGitPath(":(top)"); err == nil {
		t.Fatal("Git pathspec magic was accepted")
	}
}

func TestGitStageTreatsShortMagicFileNamesLiterally(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows filenames cannot contain the colon required by Git pathspec magic")
	}
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "baseline.txt", "baseline\n")
	runGitForTest(t, repo, "add", "baseline.txt")
	runGitForTest(t, repo, "commit", "-m", "baseline")
	writeGitTestFile(t, repo, "ordinary.txt", "ordinary\n")
	writeGitTestFile(t, repo, ":!excluded.txt", "special\n")
	runGitForTest(t, repo, "add", "ordinary.txt")

	if err := newGitRunner().Stage(context.Background(), repo, []string{":!excluded.txt"}); err != nil {
		t.Fatalf("stage literal short-magic filename: %v", err)
	}
	staged, err := newGitRunner().runGit(context.Background(), repo, "diff", "--cached", "--name-only")
	if err != nil {
		t.Fatalf("read staged paths: %v", err)
	}
	if string(staged) != ":!excluded.txt\nordinary.txt\n" {
		t.Fatalf("staged paths=%q, want both literal selected and ordinary filenames", staged)
	}
	if err := newGitRunner().Unstage(context.Background(), repo, []string{":!excluded.txt"}); err != nil {
		t.Fatalf("unstage literal short-magic filename: %v", err)
	}
	staged, err = newGitRunner().runGit(context.Background(), repo, "diff", "--cached", "--name-only")
	if err != nil {
		t.Fatalf("read staged paths after unstage: %v", err)
	}
	if string(staged) != "ordinary.txt\n" {
		t.Fatalf("staged paths after unstage=%q, want the ordinary filename to remain staged", staged)
	}
}

func TestGitCommandTimeoutTerminatesItsProcessGroup(t *testing.T) {
	requirePOSIXShell(t)
	marker := filepath.Join(t.TempDir(), "child-survived")
	git := writeFakeGit(t, "(sleep 0.2; touch \"$MARKER\") &\nsleep 5\n")
	t.Setenv("PATH", filepath.Dir(git)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MARKER", marker)

	_, err := (&gitCLIRunner{timeout: 40 * time.Millisecond, backend: &localGitBackend{timeout: 40 * time.Millisecond}}).runGit(context.Background(), t.TempDir(), "status")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout error: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Git child process survived cancellation: %v", err)
	}
}

func TestGitCommandStopsWhenCombinedOutputExceedsLimit(t *testing.T) {
	requirePOSIXShell(t)
	git := writeFakeGit(t, "head -c 1049600 /dev/zero\n")
	t.Setenv("PATH", filepath.Dir(git)+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err := newGitRunner().runGit(context.Background(), t.TempDir(), "status")
	if !errors.Is(err, errGitOutputTooLarge) {
		t.Fatalf("output limit error: %v", err)
	}
}

func TestProjectWorkspaceLeaseExcludesOtherOwners(t *testing.T) {
	server := newTestServer(t)
	release, acquired := server.acquireProjectWorkspace("project", "run:active")
	if !acquired {
		t.Fatal("acquire project workspace")
	}
	defer release()
	if _, acquired := server.acquireProjectWorkspace("project", "git:fetch"); acquired {
		t.Fatal("another owner acquired the workspace lease")
	}
	sameOwnerRelease, acquired := server.acquireProjectWorkspace("project", "run:active")
	if !acquired {
		t.Fatal("the current owner could not share the workspace lease")
	}
	release()
	if _, acquired := server.acquireProjectWorkspace("project", "git:fetch"); acquired {
		t.Fatal("workspace lease was released before all current-owner holders exited")
	}
	sameOwnerRelease()
	otherRelease, acquired := server.acquireProjectWorkspace("project", "git:fetch")
	if !acquired {
		t.Fatal("workspace lease did not release after the final holder exited")
	}
	otherRelease()
}

// 项目删除允许与 AI 运行共享租约（删除会先停掉这些运行），但共享时 lease.owner
// 仍是先到的 AI，必须靠 teardown 标志继续挡住 Git 等改写操作。
func TestProjectDeleteLeaseSharesWithAIRunButBlocksGit(t *testing.T) {
	server := newTestServer(t)
	releaseRun, acquired := server.acquireProjectWorkspace("project", "run:active")
	if !acquired {
		t.Fatal("AI run could not acquire the workspace lease")
	}
	defer releaseRun()

	releaseDelete, acquired := server.acquireProjectWorkspace("project", projectDeleteWorkspaceOwner)
	if !acquired {
		t.Fatal("project deletion could not join an active AI lease")
	}
	server.mu.Lock()
	lease := server.projectWorkspaceLeases["project"]
	teardown := lease != nil && lease.teardown
	server.mu.Unlock()
	if !teardown {
		t.Fatal("project deletion did not mark the lease as teardown")
	}
	if _, acquired := server.acquireProjectWorkspace("project", "git:commit"); acquired {
		t.Fatal("Git acquired the workspace while project deletion was in progress")
	}
	// 删除进行中也不再接纳新的 AI 运行：共享租约的 owner 还是先到的 AI，
	// 光靠"AI 之间兼容"看不出删除已经开始。
	if _, acquired := server.acquireProjectWorkspace("project", "run:late"); acquired {
		t.Fatal("a new AI run joined the workspace while project deletion was in progress")
	}

	releaseDelete()
	server.mu.Lock()
	lease = server.projectWorkspaceLeases["project"]
	teardown = lease != nil && lease.teardown
	server.mu.Unlock()
	if teardown {
		t.Fatal("teardown flag was not cleared when deletion released the lease")
	}
	// AI 运行还在：回到原有语义，Git 仍被挡住。
	if _, acquired := server.acquireProjectWorkspace("project", "git:commit"); acquired {
		t.Fatal("Git acquired the workspace while the AI run was still active")
	}
}

func TestLocalizedErrorTextUsesChineseMessages(t *testing.T) {
	workspace := localizedHTTPErrorText(http.StatusConflict, errors.New("project workspace is occupied by another run or Git operation"))
	if workspace != "项目工作区正被其他 AI 任务或 Git 操作占用，请等待当前操作完成后重试。" {
		t.Fatalf("workspace error = %q", workspace)
	}

	dirtyWorktree := errorText(errors.New("project worktree is not clean"))
	if dirtyWorktree != "项目工作区存在未提交或未跟踪的更改。请提交、暂存或清理这些更改后重试任务编排。" {
		t.Fatalf("dirty worktree error = %q", dirtyWorktree)
	}

	missingShell := errorText(errors.New(`task verification failed: ls: exec: "sh": executable file not found in %PATH%`))
	if missingShell != "自动编排无法执行验证命令：系统找不到 sh。请升级服务端到支持 Windows 命令解释器的版本后，恢复队列并重试。" {
		t.Fatalf("missing shell error = %q", missingShell)
	}

	unknown := localizedHTTPErrorText(http.StatusInternalServerError, errors.New("database connection refused"))
	if unknown != "服务内部错误，请稍后重试。：database connection refused" {
		t.Fatalf("unknown error = %q", unknown)
	}

	known := localizedHTTPErrorText(http.StatusBadRequest, errors.New("invalid JSON request"))
	if known != "请求内容不是有效的 JSON。" {
		t.Fatalf("known error = %q", known)
	}

	mixed := localizedHTTPErrorText(http.StatusBadRequest, errors.New("无法读取目录：permission denied"))
	if mixed != "请求参数无效，请检查后重试。：无法读取目录：permission denied" {
		t.Fatalf("mixed error = %q", mixed)
	}
	// 判据是错误类型而不是文案：这条以前比的是英文整串，翻译那串文案时码会静默变空。
	if code := httpErrorCode(errActiveRunsPresent); code != "active_runs_present" {
		t.Fatalf("stop conflict code = %q", code)
	}
	// 文案本身也要能直接上屏（中文、含"停止"语义，不再需要翻译表条目）。
	if text := errorText(errActiveRunsPresent); text != errActiveRunsPresent.Error() {
		t.Fatalf("stop conflict text = %q", text)
	}
	workspaceOccupied := &projectWorkspaceOccupiedError{owner: "git:fetch"}
	if code := httpErrorCode(workspaceOccupied); code != "workspace_occupied" {
		t.Fatalf("workspace conflict code = %q", code)
	}
	// runner 离线这条：fs 与 remote-relay 早就在给这个码，git 那条路径漏了 ——
	// 而手机端的码表里列着 `runner_offline` 并注释"两边都能命中"（清单里列着、
	// 实际永不命中，正是那类静默失效）。判据是错误类型，不是文案。
	if code := httpErrorCode(&runnerOfflineError{RunnerID: "ssh-1"}); code != "runner_offline" {
		t.Fatalf("runner offline code = %q", code)
	}
	details := httpErrorDetails(workspaceOccupied)
	if details["ownerKind"] != "git_operation" || details["ownerSummary"] != "Git 操作正在使用项目工作区" {
		t.Fatalf("workspace conflict details = %#v", details)
	}
	response := httptest.NewRecorder()
	writeError(response, http.StatusConflict, workspaceOccupied)
	var payload struct {
		Error   string            `json:"error"`
		Code    string            `json:"code"`
		Details map[string]string `json:"details"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatalf("decode workspace conflict response: %v", err)
	}
	if payload.Error != "项目工作区正被其他 AI 任务或 Git 操作占用，请等待当前操作完成后重试。" || payload.Code != "workspace_occupied" || !reflect.DeepEqual(payload.Details, details) {
		t.Fatalf("workspace conflict response = %#v", payload)
	}
}

func TestUpdateFailureSurfacesRealReason(t *testing.T) {
	// 更新失败必须把 CLI 的实际输出带给用户，而不是只给一个"请查看日志"的通用提示。
	// 带有明确中文"失败"标签的消息应原样展示，而不是被通用 fallback 前缀掩盖。
	real := localizedErrorText(errors.New("远程执行 claude update 失败：Process exited with status 1（[130] npm ERR! network timeout）"), "任务执行失败，请查看任务日志后重试。")
	if !strings.Contains(real, "npm ERR! network timeout") || strings.Contains(real, "查看任务日志") {
		t.Fatalf("update reason not surfaced: %q", real)
	}

	// tailUpdatOutput 应截取最后几行，避免超长输出刷屏。
	lines := []string{}
	for i := 1; i <= 30; i++ {
		lines = append(lines, "line")
	}
	tail := tailUpdateOutput(strings.Join(lines, "\n"))
	if strings.Count(tail, "line") != 8 {
		t.Fatalf("tailUpdateOutput kept %d lines, want 8: %q", strings.Count(tail, "line"), tail)
	}

	// ANSI 转义码（颜色、进度）和 \r 必须被剥离，否则会污染用户可见的报错。
	ansi := tailUpdateOutput("\x1b[31mnpm ERR!\x1b[0m network timeout\r\n")
	if !strings.Contains(ansi, "npm ERR! network timeout") || strings.Contains(ansi, "\x1b") || strings.Contains(ansi, "\r") {
		t.Fatalf("tailUpdateOutput did not strip ANSI/CR: %q", ansi)
	}

	// OSC-8 超链接（\x1b]8;;url\x1b\）的终止反斜杠不得残留。BEL 结尾同样干净。
	osc := tailUpdateOutput("\x1b]8;;https://x\x1b\\npm ERR!\x1b]8;;\x1b\\")
	if strings.Contains(osc, "\\") || !strings.Contains(osc, "npm ERR!") {
		t.Fatalf("OSC/ST backslash leaked or text lost: %q", osc)
	}

	// 凭据必须被脱敏：sk-…、Authorization: Bearer …、CODEX_HOME 路径不得原样带到 UI。
	redacted := tailUpdateOutput("auth: sk-0123456789abcdef\nAuthorization: Bearer abc123\nCODEX_HOME=/root/.codex")
	if strings.Contains(redacted, "sk-0123456789abcdef") || strings.Contains(redacted, "abc123") || strings.Contains(redacted, "/root/.codex") {
		t.Fatalf("credential not redacted: %q", redacted)
	}

	// 无输出的失败（如超时）不应留下悬空的 "（）"。
	if detail := updateOutputDetail("  \x1b[0m  \r  "); detail != "" {
		t.Fatalf("empty output should produce no detail, got %q", detail)
	}
	if detail := updateOutputDetail("npm ERR! timeout"); detail != "（npm ERR! timeout）" {
		t.Fatalf("non-empty output detail = %q", detail)
	}

	// 单行巨型输出也必须被字节封顶，避免撑爆错误消息。
	huge := strings.Repeat("x", 100_000)
	bigDetail := tailUpdateOutput("ok " + huge)
	if len(bigDetail) > maxUpdateOutputDetailBytes {
		t.Fatalf("tailUpdateOutput detail too large: %d bytes", len(bigDetail))
	}
	if len(tailUpdateOutput(huge+" end")) < 3 {
		t.Fatalf("byte cap should keep the tail, got?")
	}
}

func TestLocalizedErrorSuppressesInternalUpdateWraps(t *testing.T) {
	// 即使被包装成含"失败"的错误，涉及 Go 内部堆栈/实现的细节也不得外泄。
	wrapped := localizedErrorText(errors.New("update Codex 失败：panic: runtime error（goroutine 1 [running]）"), "任务执行失败，请查看任务日志后重试。")
	if strings.Contains(wrapped, "panic") || strings.Contains(wrapped, "goroutine") {
		t.Fatalf("internal detail leaked: %q", wrapped)
	}
	// 纯中文错误仍原样展示。
	if direct := localizedErrorText(errors.New("更新服务超时，请稍后再试。"), "fallback"); direct != "更新服务超时，请稍后再试。" {
		t.Fatalf("pure Chinese error not shown directly: %q", direct)
	}
}

// TestLocalizedErrorAllowsProductNames 钉住中文准入错误里的产品名不会触发英文兜底。
//
// “Claude Code / CodeBuddy Code”里的 Code 与工具品牌同属术语表；漏词会把一句完整中文
// 套上“请求参数无效，请检查后重试。”，用户看到的首句就指错了方向。
func TestLocalizedErrorAllowsProductNames(t *testing.T) {
	fallback := "请求参数无效，请检查后重试。"
	for _, message := range []string{
		"Claude Code 在 WSL 环境不可用或未登录",
		"CodeBuddy 目前仅支持本机项目；WSL / SSH 项目请改用 Claude Code 或 Codex",
		"Qoder 目前仅支持本机项目；WSL / SSH 项目请改用 Claude Code 或 Codex",
		"OpenCode 未返回结束事件",
		"OpenCode 在 Windows 环境不可用或未登录",
		"运行时版本过低（当前 Node 18.0.0，OpenCode 需要 >= 18.0.0）",
		"npm 没有返回版本号",
		"MCP 配置超过 OpenCode 内联配置上限",
	} {
		if got := localizedErrorText(errors.New(message), fallback); got != message {
			t.Errorf("product name was wrapped: got %q want %q", got, message)
		}
	}
}

func TestGitIndexLockDoesNotConflictWithWorkspaceLease(t *testing.T) {
	server := &Server{projectWorkspaceLeases: map[string]*projectWorkspaceLease{}, gitIndexLocks: map[string]*sync.Mutex{}}
	releaseWorkspace, acquired := server.acquireProjectWorkspace("project", "conversation:active")
	if !acquired {
		t.Fatal("acquire workspace lease")
	}
	defer releaseWorkspace()
	releaseIndex, ok := server.acquireGitIndexLock("project")
	if !ok {
		t.Fatal("acquire index lock")
	}
	releaseIndex()
	if _, acquired := server.acquireWorkspace("project", "git:commit"); acquired {
		t.Fatal("high-risk Git operation unexpectedly bypassed workspace lease")
	}
}

// TestNoChangesToCommitTellsUserWhatToLookAt 隔离工作树模式的实现守卫必须自己说话。
//
// 「implementation produced no changes to commit」是一条英文内部错误，任它落到通用
// fallback 上，用户看到的是「任务执行失败，请查看任务日志后重试。：implementation
// produced no changes to commit」——既没有日志可看，同一条任务重试也必然同样失败。
// 所以这里同时钉两件事：给出可读原因，且不再出现"查看任务日志"这种误导。
func TestNoChangesToCommitTellsUserWhatToLookAt(t *testing.T) {
	// 原样报出。
	plain := localizedErrorText(errors.New("implementation produced no changes to commit"), "任务执行失败，请查看任务日志后重试。")
	if !strings.Contains(plain, "没有产生任何文件改动") || strings.Contains(plain, "查看任务日志") || strings.Contains(plain, "implementation produced") {
		t.Fatalf("no-changes guard text = %q", plain)
	}
	// 被包装一层后仍要认得出来：精确匹配会在这里静默失效，退回原来那句误导文案。
	wrapped := localizedErrorText(fmt.Errorf("commit orchestration worktree: %w", errors.New("implementation produced no changes to commit")), "任务执行失败，请查看任务日志后重试。")
	if wrapped != plain {
		t.Fatalf("wrapped no-changes guard text = %q, want %q", wrapped, plain)
	}
	// 编排收尾走的是 errorText（通用前缀），落库的 last_error 与界面展示都取它。
	if stored := errorText(errors.New("implementation produced no changes to commit")); strings.Contains(stored, "implementation produced") {
		t.Fatalf("errorText leaked the raw English error: %q", stored)
	}
}

// TestTaskFailureFallbackPrefixIsShared 钉住"两处剥前缀"与 errorText 用的是同一份常量。
//
// orchestration.go 把 task_runs.failure_reason 提升成作业 last_error 时要剥掉这层前缀，
// insights.go 让优化建议扫描的原因直接可见时也要剥。这两处原先各写了一份字面量：改 app.go
// 那句文案时它们不会报错，只会**静默失配**，用户看到一句多余的"请查看任务日志后重试。"
// 这条用例把前缀形状变成断言——只改文案而不同步常量，这里会红。
func TestTaskFailureFallbackPrefixIsShared(t *testing.T) {
	if taskFailureFallbackPrefix != taskFailureFallback+"：" {
		t.Fatalf("prefix = %q, want %q：", taskFailureFallbackPrefix, taskFailureFallback)
	}
	// 未翻译的英文错误必须正好被这句前缀引出，两处的 TrimPrefix 才有东西可剥。
	text := errorText(errors.New("some untranslated detail"))
	if !strings.HasPrefix(text, taskFailureFallbackPrefix) {
		t.Fatalf("errorText 未按 fallback 前缀引出：%q", text)
	}
	if stripped := strings.TrimPrefix(text, taskFailureFallbackPrefix); stripped != "some untranslated detail" {
		t.Fatalf("剥前缀后 = %q", stripped)
	}
}

// TestScheduledRunRetryReasonJudgesByTypeNotText 定时任务派发失败的分流判据是错误类型。
//
// 原先这里用 strings.Contains(err.Error(), "project workspace is occupied")。那条文案由
// *projectWorkspaceOccupiedError 产出，是可以被翻译、被改措辞的——把它当判据，改文案的
// 那一刻限流分支会静默失效、退化成"执行失败"，而没有任何测试会红（docs/41 §15.1 有一起
// 同类事故）。所以用例里特意喂一条**文案相同但类型不同**的错误，断言它不算等待。
func TestScheduledRunRetryReasonJudgesByTypeNotText(t *testing.T) {
	occupied := &projectWorkspaceOccupiedError{owner: "conversation:1"}
	for _, testCase := range []struct {
		name string
		err  error
	}{
		{"裸的占用错误", occupied},
		{"被 %w 包装过的占用错误", fmt.Errorf("start message: %w", occupied)},
	} {
		reason := scheduledRunRetryReason(http.StatusConflict, testCase.err)
		if reason == "" {
			t.Fatalf("%s：工作区被占用的 409 必须走等待分支，而不是记为执行失败", testCase.name)
		}
		// 这个字段直接写进 failure_reason 并被定时任务页渲染，必须是中文。
		if containsUntranslatedEnglish(reason) {
			t.Fatalf("%s：等待原因必须是中文，得到 %q", testCase.name, reason)
		}
	}
	if reason := scheduledRunRetryReason(http.StatusTooManyRequests, errors.New("quota")); reason == "" {
		t.Fatal("凭据额度不足的 429 必须走等待分支")
	}
	// 判据不是文案：一句逐字相同的英文，只要不是那个类型，就仍是真失败。
	if reason := scheduledRunRetryReason(http.StatusConflict, errors.New("project workspace is occupied by another run or Git operation")); reason != "" {
		t.Fatalf("纯文案不构成等待理由，得到 %q", reason)
	}
	if reason := scheduledRunRetryReason(http.StatusInternalServerError, occupied); reason != "" {
		t.Fatalf("非冲突状态码不构成等待理由，得到 %q", reason)
	}
}

// TestLocalizedErrorTextSilencesPipeClosed 验证：进程被停止/强杀后，stdout/stderr
// 管道被关闭会让 bufio.Scanner 拿到 os.ErrClosed（"file already closed"）。这是正常
// 停止，不是流错误——localizedErrorText 必须返回空字符串，让读循环据此跳过
// stream.error 上报，避免在对话历史里留下"流错误 / file already closed"。
func TestLocalizedErrorTextSilencesPipeClosed(t *testing.T) {
	// 直接的 os.ErrClosed。
	if text := localizedErrorText(os.ErrClosed, "fallback"); text != "" {
		t.Fatalf("os.ErrClosed should be silenced, got %q", text)
	}
	// 被 fmt.Errorf("%w") 包装后仍能识别（readOutputLoop 的 "read SSH stdout: %w" 形态）。
	wrapped := fmt.Errorf("read SSH stdout: %w", os.ErrClosed)
	if text := localizedErrorText(wrapped, "fallback"); text != "" {
		t.Fatalf("wrapped os.ErrClosed should be silenced, got %q", text)
	}
	// 仅凭错误文本 "file already closed" 也要识别（bufio.Scanner 可能丢失 unwrap 链）。
	if text := localizedErrorText(errors.New("read |0: file already closed"), "fallback"); text != "" {
		t.Fatalf("file already closed text should be silenced, got %q", text)
	}
	// errorText（读循环实际调用的出口）同样返回空。
	if text := errorText(os.ErrClosed); text != "" {
		t.Fatalf("errorText(os.ErrClosed) should be empty, got %q", text)
	}
}

// TestLocalizedHTTPErrorTextFallsBackOnPipeClosed 验证 HTTP 错误响应不会因为
// localizedErrorText 返回空而输出空 error——应回退到可读的中文 fallback。
func TestLocalizedHTTPErrorTextFallsBackOnPipeClosed(t *testing.T) {
	text := localizedHTTPErrorText(http.StatusInternalServerError, os.ErrClosed)
	if text == "" || strings.Contains(text, "file already closed") {
		t.Fatalf("HTTP error should fall back to readable text, got %q", text)
	}
}

// TestFinishStreamingRunTreatsPipeClosedAsStopped 验证：SSH 路径停止时
// readOutputLoop 会把 os.ErrClosed 作为 runErr 上报。即使 server 级 stopping
// 标志因时序未置位，finishStreamingRun 也必须把 os.ErrClosed 归为 stopped
// 而非 failed，避免停止被记成失败。
func TestFinishStreamingRunTreatsPipeClosedAsStopped(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('conversation','project','00000000-0000-4000-8000-000000000000','running',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run','conversation','running',?)`, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	// 不注册 session，模拟 stopping 标志因时序未置位的边界。runErr 为 os.ErrClosed
	//（SSH readOutputLoop 的 "read SSH stdout: %w" 形态）。
	server.finishStreamingRun("run", "conversation", fmt.Errorf("read SSH stdout: %w", os.ErrClosed))

	var status string
	if err := server.db.QueryRow(`select status from runs where id='run'`).Scan(&status); err != nil {
		t.Fatalf("read run status: %v", err)
	}
	if status != "stopped" {
		t.Fatalf("os.ErrClosed should be recorded as stopped, got %q", status)
	}
}

func TestRecoverGitPushWithUnknownResultNeedsAttention(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('push-project','Push project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert push project: %v", err)
	}
	if _, err := server.db.Exec(`insert into git_operations (id,project_id,type,status,request_summary,before_state,after_state,requested_at,started_at) values ('push-operation','push-project','push','running','origin/main','{}','{}',?,?)`, now, now); err != nil {
		t.Fatalf("insert running push: %v", err)
	}

	if err := server.recoverGitOperations(context.Background()); err != nil {
		t.Fatalf("recover Git operations: %v", err)
	}
	var status string
	if err := server.db.QueryRow(`select status from git_operations where id='push-operation'`).Scan(&status); err != nil {
		t.Fatalf("read recovered push: %v", err)
	}
	if status != gitOperationNeedsAttention {
		t.Fatalf("recovered push status: got=%q want=%q", status, gitOperationNeedsAttention)
	}
}

func TestRecoverGitCommitWithUnknownResultNeedsAttention(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('commit-project','Commit project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert commit project: %v", err)
	}
	if _, err := server.db.Exec(`insert into git_operations (id,project_id,type,status,request_summary,before_state,after_state,requested_at,started_at) values ('commit-operation','commit-project','commit','running','commit','{}','{}',?,?)`, now, now); err != nil {
		t.Fatalf("insert running commit: %v", err)
	}

	if err := server.recoverGitOperations(context.Background()); err != nil {
		t.Fatalf("recover Git operations: %v", err)
	}
	var status string
	if err := server.db.QueryRow(`select status from git_operations where id='commit-operation'`).Scan(&status); err != nil {
		t.Fatalf("read recovered commit: %v", err)
	}
	if status != gitOperationNeedsAttention {
		t.Fatalf("recovered commit status: got=%q want=%q", status, gitOperationNeedsAttention)
	}
}

func TestRecoverGitCommitWithVerifiedHeadSucceeds(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	head, err := newGitRunner().Snapshot(context.Background(), repo)
	if err != nil {
		t.Fatalf("read commit head: %v", err)
	}
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('verified-commit-project','Verified commit project',?,'wsl-local','main',1,?)`, repo, now); err != nil {
		t.Fatalf("insert Git project: %v", err)
	}
	if _, err := server.db.Exec(`insert into git_operations (id,project_id,type,status,request_summary,before_state,after_state,requested_at,started_at) values ('verified-commit-operation','verified-commit-project','commit','running','commit','{}',?, ?,?)`, `{"headOid":"`+head.Head.OID+`"}`, now, now); err != nil {
		t.Fatalf("insert running commit: %v", err)
	}

	if err := server.recoverGitOperations(context.Background()); err != nil {
		t.Fatalf("recover Git operations: %v", err)
	}
	var status string
	if err := server.db.QueryRow(`select status from git_operations where id='verified-commit-operation'`).Scan(&status); err != nil {
		t.Fatalf("read recovered commit: %v", err)
	}
	if status != gitOperationSucceeded {
		t.Fatalf("verified commit recovery status: got=%q want=%q", status, gitOperationSucceeded)
	}
}

func TestRecoverGitFetchWithVerifiedRemoteRefsSucceeds(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	head, err := newGitRunner().Snapshot(context.Background(), repo)
	if err != nil {
		t.Fatalf("read commit head: %v", err)
	}
	runGitForTest(t, repo, "update-ref", "refs/remotes/origin/main", head.Head.OID)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('verified-fetch-project','Verified fetch project',?,'wsl-local','main',1,?)`, repo, now); err != nil {
		t.Fatalf("insert Git project: %v", err)
	}
	if _, err := server.db.Exec(`insert into git_operations (id,project_id,type,status,request_summary,before_state,after_state,requested_at,started_at) values ('verified-fetch-operation','verified-fetch-project','fetch','running','origin','{}',?, ?,?)`, `{"remoteRefs":{"refs/remotes/origin/main":"`+head.Head.OID+`"}}`, now, now); err != nil {
		t.Fatalf("insert running fetch: %v", err)
	}

	if err := server.recoverGitOperations(context.Background()); err != nil {
		t.Fatalf("recover Git operations: %v", err)
	}
	var status string
	if err := server.db.QueryRow(`select status from git_operations where id='verified-fetch-operation'`).Scan(&status); err != nil {
		t.Fatalf("read recovered fetch: %v", err)
	}
	if status != gitOperationSucceeded {
		t.Fatalf("verified fetch recovery status: got=%q want=%q", status, gitOperationSucceeded)
	}
}

func TestProjectGitReadRoutesReportRepositoryState(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	writeGitTestFile(t, repo, "new.txt", "new\n")
	seedGitProjectForTest(t, server, "git-project", repo)

	handler := server.routes()
	for _, requestPath := range []string{
		"/api/projects/git-project/git/summary",
		"/api/projects/git-project/git/changes",
		"/api/projects/git-project/git/log?ref=HEAD&limit=10",
		"/api/projects/git-project/git/branches",
		"/api/projects/git-project/git/operations",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, requestPath, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", requestPath, response.Code, response.Body.String())
		}
	}

	summary := httptest.NewRecorder()
	handler.ServeHTTP(summary, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/summary", nil))
	if !strings.Contains(summary.Body.String(), `"untracked":1`) {
		t.Fatalf("summary did not report untracked file: %s", summary.Body.String())
	}

	// 仓库只有一个根提交：parents 必须序列化成空数组而不是 null，
	// 否则前端按 string[] 读 .length 时会抛错并把整个 Git 工作台打成空白。
	log := httptest.NewRecorder()
	handler.ServeHTTP(log, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/log?ref=HEAD&limit=10", nil))
	if log.Code != http.StatusOK {
		t.Fatalf("log status=%d body=%s", log.Code, log.Body.String())
	}
	if !strings.Contains(log.Body.String(), `"parents":[]`) {
		t.Fatalf("root commit parents should serialize as an empty array: %s", log.Body.String())
	}
	if strings.Contains(log.Body.String(), `"parents":null`) {
		t.Fatalf("root commit parents must not serialize as null: %s", log.Body.String())
	}

	diff := httptest.NewRecorder()
	handler.ServeHTTP(diff, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/diff?path=new.txt&stage=worktree", nil))
	if diff.Code != http.StatusOK {
		t.Fatalf("diff status=%d body=%s", diff.Code, diff.Body.String())
	}
}

func TestProjectGitReadRoutesHandleAnUnbornHead(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "first.txt", "first\n")
	runGitForTest(t, repo, "add", "first.txt")
	seedGitProjectForTest(t, server, "git-project", repo)

	for _, requestPath := range []string{
		"/api/projects/git-project/git/summary",
		"/api/projects/git-project/git/changes",
		"/api/projects/git-project/git/log?ref=HEAD&limit=10",
		"/api/projects/git-project/git/branches",
		"/api/projects/git-project/git/operations",
	} {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, requestPath, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", requestPath, response.Code, response.Body.String())
		}
	}
}

func TestProjectGitDiffRejectsUntrustedPathAndLogReference(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	seedGitProjectForTest(t, server, "git-project", repo)

	handler := server.routes()
	for _, requestPath := range []string{
		"/api/projects/git-project/git/diff?path=/etc/passwd&stage=worktree",
		"/api/projects/git-project/git/diff?path=:(top)&stage=worktree",
		"/api/projects/git-project/git/log?ref=HEAD%5E&limit=10",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, requestPath, nil))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d body=%s", requestPath, response.Code, response.Body.String())
		}
	}
}

// seedCommitDetailFixture 创建包含根提交（新增+二进制）、二提交（修改+重命名+新增）
// 与合并提交的仓库，返回仓库路径与三个提交的 OID。
func seedCommitDetailFixture(t *testing.T, server *Server) (repoPath, root, second, merge string) {
	t.Helper()
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "a.txt", "line1\nline2\nline3\n")
	writeGitTestFile(t, repo, "b.bin", "bin\x00\x01data")
	runGitForTest(t, repo, "add", "-A")
	runGitForTest(t, repo, "commit", "-m", "root commit")
	writeGitTestFile(t, repo, "a.txt", "line1\nline2-mod\nline3\nline4\n")
	runGitForTest(t, repo, "mv", "b.bin", "c.bin")
	writeGitTestFile(t, repo, "d.txt", "new\n")
	runGitForTest(t, repo, "add", "-A")
	runGitForTest(t, repo, "commit", "-m", "second commit")
	runGitForTest(t, repo, "checkout", "-q", "-b", "side", "HEAD~1")
	writeGitTestFile(t, repo, "s.txt", "side\n")
	runGitForTest(t, repo, "add", "-A")
	runGitForTest(t, repo, "commit", "-m", "side commit")
	runGitForTest(t, repo, "checkout", "-q", "main")
	runGitForTest(t, repo, "merge", "--no-ff", "-m", "merge side", "side")
	seedGitProjectForTest(t, server, "git-project", repo)
	commits, err := newGitRunner().Log(context.Background(), repo, "main", 10)
	if err != nil {
		t.Fatalf("read commit log: %v", err)
	}
	bySubject := map[string]string{}
	for _, commit := range commits {
		bySubject[commit.Subject] = commit.OID
	}
	root = bySubject["root commit"]
	second = bySubject["second commit"]
	merge = bySubject["merge side"]
	if root == "" || second == "" || merge == "" {
		t.Fatalf("fixture commits missing: %#v", bySubject)
	}
	return repo, root, second, merge
}

func TestProjectGitCommitDetailReportsFilesAndStats(t *testing.T) {
	server := newTestServer(t)
	_, root, second, merge := seedCommitDetailFixture(t, server)
	handler := server.routes()

	fetchDetail := func(oid string) GitCommitDetail {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/commits/"+oid, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("commit detail status=%d body=%s", response.Code, response.Body.String())
		}
		var detail GitCommitDetail
		if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil {
			t.Fatalf("decode commit detail: %v", err)
		}
		return detail
	}

	rootDetail := fetchDetail(root)
	if rootDetail.OID != root || rootDetail.Subject != "root commit" || rootDetail.Message != "root commit" {
		t.Fatalf("root detail meta mismatch: %#v", rootDetail)
	}
	if len(rootDetail.Parents) != 0 {
		t.Fatalf("root commit should have no parents: %#v", rootDetail.Parents)
	}
	if len(rootDetail.Files) != 2 {
		t.Fatalf("root files: %#v", rootDetail.Files)
	}
	if rootDetail.Files[0] != (GitCommitFile{Path: "a.txt", Status: "added", Additions: 3, Deletions: 0}) {
		t.Fatalf("root a.txt: %#v", rootDetail.Files[0])
	}
	if !rootDetail.Files[1].Binary || rootDetail.Files[1].Status != "added" {
		t.Fatalf("root b.bin should be a binary addition: %#v", rootDetail.Files[1])
	}

	secondDetail := fetchDetail(second)
	if len(secondDetail.Files) != 3 {
		t.Fatalf("second files: %#v", secondDetail.Files)
	}
	if secondDetail.Files[0] != (GitCommitFile{Path: "a.txt", Status: "modified", Additions: 2, Deletions: 1}) {
		t.Fatalf("second a.txt: %#v", secondDetail.Files[0])
	}
	if secondDetail.Files[1].Status != "renamed" || secondDetail.Files[1].Path != "c.bin" || secondDetail.Files[1].OriginalPath != "b.bin" {
		t.Fatalf("second rename: %#v", secondDetail.Files[1])
	}
	if secondDetail.Files[2] != (GitCommitFile{Path: "d.txt", Status: "added", Additions: 1, Deletions: 0}) {
		t.Fatalf("second d.txt: %#v", secondDetail.Files[2])
	}

	// 合并提交按第一个父提交计算差异：仅 s.txt 相对 main 新增。
	mergeDetail := fetchDetail(merge)
	if len(mergeDetail.Parents) != 2 {
		t.Fatalf("merge parents: %#v", mergeDetail.Parents)
	}
	if len(mergeDetail.Files) != 1 || mergeDetail.Files[0].Path != "s.txt" || mergeDetail.Files[0].Status != "added" {
		t.Fatalf("merge files should be s.txt added vs first parent: %#v", mergeDetail.Files)
	}
}

func TestProjectGitCommitDiffReturnsUnifiedPatch(t *testing.T) {
	server := newTestServer(t)
	_, root, second, _ := seedCommitDetailFixture(t, server)
	handler := server.routes()

	fetchDiff := func(oid, path string) (int, string) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/commits/"+oid+"/diff?path="+url.QueryEscape(path), nil))
		return response.Code, response.Body.String()
	}

	status, body := fetchDiff(second, "a.txt")
	if status != http.StatusOK {
		t.Fatalf("commit diff status=%d body=%s", status, body)
	}
	var payload struct {
		OID     string `json:"oid"`
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("decode commit diff: %v", err)
	}
	if payload.OID != second || payload.Path != "a.txt" {
		t.Fatalf("commit diff payload: %#v", payload)
	}
	for _, expected := range []string{"@@ ", "-line2", "+line2-mod", "+line4"} {
		if !strings.Contains(payload.Content, expected) {
			t.Fatalf("commit diff content missing %q:\n%s", expected, payload.Content)
		}
	}

	// 根提交的差异与空树对比，整个文件以新增行呈现。
	status, body = fetchDiff(root, "a.txt")
	if status != http.StatusOK {
		t.Fatalf("root commit diff status=%d body=%s", status, body)
	}
	if !strings.Contains(body, "+line1") {
		t.Fatalf("root commit diff should show added content: %s", body)
	}

	// 按原始路径查询重命名文件同样允许。
	status, _ = fetchDiff(second, "b.bin")
	if status != http.StatusOK {
		t.Fatalf("rename original path diff status=%d", status)
	}
}

func TestProjectGitCommitDiffShowsRenamePatchAndMessageBody(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "r.txt", "a\nb\nc\n")
	runGitForTest(t, repo, "add", "-A")
	runGitForTest(t, repo, "commit", "-m", "first")
	runGitForTest(t, repo, "mv", "r.txt", "renamed.txt")
	writeGitTestFile(t, repo, "renamed.txt", "a\nB\nc\nd\n")
	runGitForTest(t, repo, "add", "-A")
	runGitForTest(t, repo, "commit", "-m", "rename with edit")
	writeGitTestFile(t, repo, "m.txt", "content\n")
	runGitForTest(t, repo, "add", "-A")
	runGitForTest(t, repo, "commit", "-m", "multi subject", "-m", "body line")
	seedGitProjectForTest(t, server, "git-project", repo)

	commits, err := newGitRunner().Log(context.Background(), repo, "HEAD", 10)
	if err != nil {
		t.Fatalf("read commit log: %v", err)
	}
	bySubject := map[string]string{}
	for _, commit := range commits {
		bySubject[commit.Subject] = commit.OID
	}
	handler := server.routes()

	detailResponse := httptest.NewRecorder()
	handler.ServeHTTP(detailResponse, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/commits/"+bySubject["multi subject"], nil))
	if detailResponse.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", detailResponse.Code, detailResponse.Body.String())
	}
	var multi GitCommitDetail
	if err := json.Unmarshal(detailResponse.Body.Bytes(), &multi); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if multi.Subject != "multi subject" || multi.Message != "multi subject\n\nbody line" {
		t.Fatalf("multi-line message split: subject=%q message=%q", multi.Subject, multi.Message)
	}

	detailResponse = httptest.NewRecorder()
	handler.ServeHTTP(detailResponse, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/commits/"+bySubject["rename with edit"], nil))
	if detailResponse.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", detailResponse.Code, detailResponse.Body.String())
	}
	var renameDetail GitCommitDetail
	if err := json.Unmarshal(detailResponse.Body.Bytes(), &renameDetail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if len(renameDetail.Files) != 1 {
		t.Fatalf("rename files: %#v", renameDetail.Files)
	}
	file := renameDetail.Files[0]
	if file.Status != "renamed" || file.Path != "renamed.txt" || file.OriginalPath != "r.txt" || file.Additions != 2 || file.Deletions != 1 {
		t.Fatalf("rename detail: %#v", file)
	}

	diffResponse := httptest.NewRecorder()
	handler.ServeHTTP(diffResponse, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/commits/"+bySubject["rename with edit"]+"/diff?path=renamed.txt", nil))
	if diffResponse.Code != http.StatusOK {
		t.Fatalf("rename diff status=%d body=%s", diffResponse.Code, diffResponse.Body.String())
	}
	body := diffResponse.Body.String()
	for _, expected := range []string{"rename from r.txt", "rename to renamed.txt", "-b", "+B", "+d"} {
		if !strings.Contains(body, expected) {
			t.Fatalf("rename diff missing %q:\n%s", expected, body)
		}
	}
	if strings.Contains(body, "new file mode") {
		t.Fatalf("rename diff degraded to a full addition:\n%s", body)
	}
}

func TestProjectGitCommitRoutesRejectUntrustedInput(t *testing.T) {
	server := newTestServer(t)
	repoPath, _, second, _ := seedCommitDetailFixture(t, server)
	handler := server.routes()

	// HEAD 这类非对象 ID 输入直接拒绝，不透传给 git。
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/commits/HEAD", nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("non-OID ref should be rejected: status=%d body=%s", response.Code, response.Body.String())
	}

	// 合法格式但不是提交对象（树对象）也应被 cat-file 校验拒绝。
	treeOID := strings.TrimSpace(gitOutputForTest(t, repoPath, "rev-parse", second+"^{tree}"))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/commits/"+treeOID, nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("tree OID should be rejected: status=%d body=%s", response.Code, response.Body.String())
	}

	for _, requestPath := range []string{
		"/api/projects/git-project/git/commits/shortoid123",
		"/api/projects/git-project/git/commits/" + strings.Repeat("0", 40),
		"/api/projects/git-project/git/commits/" + second + "/diff?path=not-in-commit.txt",
		"/api/projects/git-project/git/commits/" + second + "/diff?path=" + url.QueryEscape(":(top)"),
		"/api/projects/git-project/git/commits/" + second + "/diff?path=" + url.QueryEscape("/etc/passwd"),
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, requestPath, nil))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d body=%s", requestPath, response.Code, response.Body.String())
		}
	}
}

func TestProjectGitSummaryIssuesStateTokenAndStageRejectsStaleState(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	writeGitTestFile(t, repo, "feature.txt", "first\n")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	if summary.StateToken == "" || summary.ObservedAt.IsZero() {
		t.Fatalf("summary has no state token: %#v", summary)
	}
	overviewResponse := httptest.NewRecorder()
	server.routes().ServeHTTP(overviewResponse, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/summary?view=overview", nil))
	var overview gitSummaryResponse
	if err := json.Unmarshal(overviewResponse.Body.Bytes(), &overview); err != nil ||
		overviewResponse.Code != http.StatusOK || overview.StateToken != "" || overview.ChangesRevision != "" ||
		len(overview.Changes) != 1 || overview.Changes[0].Path != "feature.txt" || overview.Head != summary.Head {
		t.Fatalf("overview status=%d body=%s", overviewResponse.Code, overviewResponse.Body.String())
	}
	writeGitTestFile(t, repo, "feature.txt", "second\n")
	changed := httptest.NewRecorder()
	server.routes().ServeHTTP(changed, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/stage", bytes.NewBufferString(`{"paths":["feature.txt"],"stateToken":"`+summary.StateToken+`"}`)))
	if changed.Code != http.StatusConflict {
		t.Fatalf("content-changed state status=%d body=%s", changed.Code, changed.Body.String())
	}

	summary = gitSummaryForTest(t, server, "git-project")
	stage := httptest.NewRecorder()
	server.routes().ServeHTTP(stage, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/stage", bytes.NewBufferString(`{"paths":["feature.txt"],"stateToken":"`+summary.StateToken+`"}`)))
	if stage.Code != http.StatusAccepted {
		t.Fatalf("stage status=%d body=%s", stage.Code, stage.Body.String())
	}

	stale := httptest.NewRecorder()
	server.routes().ServeHTTP(stale, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/unstage", bytes.NewBufferString(`{"paths":["feature.txt"],"stateToken":"`+summary.StateToken+`"}`)))
	if stale.Code != http.StatusConflict {
		t.Fatalf("stale state status=%d body=%s", stale.Code, stale.Body.String())
	}
}

func TestProjectGitStagesAndUnstagesAllEligibleChanges(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	writeGitTestFile(t, repo, "readme.txt", "two\n")
	writeGitTestFile(t, repo, "new.txt", "new\n")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	stage := httptest.NewRecorder()
	server.routes().ServeHTTP(stage, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/stage-all", bytes.NewBufferString(`{"stateToken":"`+summary.StateToken+`"}`)))
	if stage.Code != http.StatusAccepted {
		t.Fatalf("stage all status=%d body=%s", stage.Code, stage.Body.String())
	}
	// 操作记录里的摘要会直接展示给用户，顺带守住中文文案不被写坏。
	var stageSummary string
	if err := server.db.QueryRow(`select request_summary from git_operations where project_id='git-project' and type='stage_all'`).Scan(&stageSummary); err != nil {
		t.Fatalf("read stage-all summary: %v", err)
	}
	if stageSummary != "全部暂存" {
		t.Fatalf("stage-all summary=%q, want 全部暂存", stageSummary)
	}
	if snapshot := gitSummaryForTest(t, server, "git-project"); snapshot.Worktree.Staged != 2 {
		t.Fatalf("staged=%d, want 2", snapshot.Worktree.Staged)
	}

	summary = gitSummaryForTest(t, server, "git-project")
	unstage := httptest.NewRecorder()
	server.routes().ServeHTTP(unstage, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/unstage-all", bytes.NewBufferString(`{"stateToken":"`+summary.StateToken+`"}`)))
	if unstage.Code != http.StatusAccepted {
		t.Fatalf("unstage all status=%d body=%s", unstage.Code, unstage.Body.String())
	}
	if snapshot := gitSummaryForTest(t, server, "git-project"); snapshot.Worktree.Staged != 0 || snapshot.Worktree.Untracked != 1 || snapshot.Worktree.Modified != 1 {
		t.Fatalf("unexpected worktree after unstage all: %#v", snapshot.Worktree)
	}
}

func TestProjectGitUnstagesInitialRepositoryWithoutHead(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "alpha.txt", "alpha\n")
	writeGitTestFile(t, repo, "beta.txt", "beta\n")
	runGitForTest(t, repo, "add", "alpha.txt", "beta.txt")
	// 暂存后又改动工作区：无 HEAD 时 git rm --cached 默认会拒绝，必须能强制只移除索引条目。
	writeGitTestFile(t, repo, "alpha.txt", "alpha edited\n")
	seedGitProjectForTest(t, server, "git-project", repo)

	// 逐项取消暂存：首次提交前没有 HEAD，仍应把条目移出索引并保留工作区文件。
	summary := gitSummaryForTest(t, server, "git-project")
	unstage := httptest.NewRecorder()
	server.routes().ServeHTTP(unstage, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/unstage", bytes.NewBufferString(`{"paths":["alpha.txt"],"stateToken":"`+summary.StateToken+`"}`)))
	if unstage.Code != http.StatusAccepted {
		t.Fatalf("unstage status=%d body=%s", unstage.Code, unstage.Body.String())
	}
	if snapshot := gitSummaryForTest(t, server, "git-project"); snapshot.Worktree.Staged != 1 || snapshot.Worktree.Untracked != 1 {
		t.Fatalf("unexpected worktree after single unstage: %#v", snapshot.Worktree)
	}
	if content, err := os.ReadFile(filepath.Join(repo, "alpha.txt")); err != nil || string(content) != "alpha edited\n" {
		t.Fatalf("alpha.txt changed after unstage: %q err=%v", content, err)
	}

	// 全部取消暂存：两个文件都回到未跟踪状态，内容原样保留。
	summary = gitSummaryForTest(t, server, "git-project")
	unstageAll := httptest.NewRecorder()
	server.routes().ServeHTTP(unstageAll, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/unstage-all", bytes.NewBufferString(`{"stateToken":"`+summary.StateToken+`"}`)))
	if unstageAll.Code != http.StatusAccepted {
		t.Fatalf("unstage all status=%d body=%s", unstageAll.Code, unstageAll.Body.String())
	}
	if snapshot := gitSummaryForTest(t, server, "git-project"); snapshot.Worktree.Staged != 0 || snapshot.Worktree.Untracked != 2 {
		t.Fatalf("unexpected worktree after unstage all: %#v", snapshot.Worktree)
	}
	for name, want := range map[string]string{"alpha.txt": "alpha edited\n", "beta.txt": "beta\n"} {
		content, err := os.ReadFile(filepath.Join(repo, name))
		if err != nil || string(content) != want {
			t.Fatalf("%s after unstage all = %q err=%v, want %q", name, content, err, want)
		}
	}
}

func TestProjectGitUnstageRenameRemovesBothSides(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "old-name.txt", "content\n")
	runGitForTest(t, repo, "add", "old-name.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	runGitForTest(t, repo, "mv", "old-name.txt", "new-name.txt")
	// 无关的暂存项：只取消改名时它必须留在暂存区。
	writeGitTestFile(t, repo, "keep.txt", "keep\n")
	runGitForTest(t, repo, "add", "keep.txt")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	unstage := httptest.NewRecorder()
	server.routes().ServeHTTP(unstage, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/unstage", bytes.NewBufferString(`{"paths":["new-name.txt"],"stateToken":"`+summary.StateToken+`"}`)))
	if unstage.Code != http.StatusAccepted {
		t.Fatalf("unstage status=%d body=%s", unstage.Code, unstage.Body.String())
	}
	if staged := gitOutputForTest(t, repo, "diff", "--cached", "--name-only"); strings.TrimSpace(staged) != "keep.txt" {
		t.Fatalf("staged after unstage rename = %q, want keep.txt only", staged)
	}

	// 批量入口同样要把改名的两端都移出索引。
	runGitForTest(t, repo, "add", "-A")
	summary = gitSummaryForTest(t, server, "git-project")
	unstageAll := httptest.NewRecorder()
	server.routes().ServeHTTP(unstageAll, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/unstage-all", bytes.NewBufferString(`{"stateToken":"`+summary.StateToken+`"}`)))
	if unstageAll.Code != http.StatusAccepted {
		t.Fatalf("unstage all status=%d body=%s", unstageAll.Code, unstageAll.Body.String())
	}
	if staged := gitOutputForTest(t, repo, "diff", "--cached", "--name-only"); strings.TrimSpace(staged) != "" {
		t.Fatalf("staged after unstage all = %q, want empty", staged)
	}
	if _, err := os.Stat(filepath.Join(repo, "new-name.txt")); err != nil {
		t.Fatalf("new-name.txt missing after unstage: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "old-name.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old-name.txt should stay renamed away, err=%v", err)
	}
}

func TestProjectGitRejectsStaleWorkspaceInSameConversation(t *testing.T) {
	server := newTestServer(t)
	first, second := newTempGitRepository(t), newTempGitRepository(t)
	runGitForTest(t, second, "commit", "--allow-empty", "-m", "initial")
	runGitForTest(t, second, "branch", "feature")
	seedGitProjectForTest(t, server, "git-project", first)
	seedHandoffConversation(t, server, "git-conversation", "git-project", "idle", true)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into conversation_workspaces (id,conversation_id,generation,mode,path,state,created_at)
		values ('first','git-conversation',1,'project_shared',?,'ready',?),('second','git-conversation',2,'isolated_worktree',?,'ready',?)`, first, now, second, now); err != nil {
		t.Fatal(err)
	}
	router := server.routes()
	request := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
		if response.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, response.Code, want, response.Body.String())
		}
		return response
	}
	const gitURL = "/api/projects/git-project/git/"
	const query = "?conversationId=git-conversation"
	request(http.MethodPost, "/api/conversations/git-conversation/workspaces/first/activate", "", http.StatusOK)
	overviewResponse := request(http.MethodGet, gitURL+"summary"+query+"&view=overview", "", http.StatusOK)
	var overview gitSummaryResponse
	if err := json.Unmarshal(overviewResponse.Body.Bytes(), &overview); err != nil || overview.WorkspaceID != "first" || overview.StateToken != "" {
		t.Fatalf("overview did not identify first workspace: %s", overviewResponse.Body.String())
	}
	request(http.MethodGet, gitURL+"branches"+query+"&workspaceId=first", "", http.StatusOK)
	request(http.MethodPost, "/api/conversations/git-conversation/workspaces/second/activate", "", http.StatusOK)
	request(http.MethodGet, gitURL+"branches"+query+"&workspaceId=first", "", http.StatusConflict)
	request(http.MethodGet, gitURL+"summary"+query+"&workspaceId=first", "", http.StatusConflict)
	currentResponse := request(http.MethodGet, gitURL+"summary"+query+"&workspaceId=second", "", http.StatusOK)
	var current gitSummaryResponse
	if err := json.Unmarshal(currentResponse.Body.Bytes(), &current); err != nil || current.WorkspaceID != "second" || current.StateToken == "" {
		t.Fatalf("summary did not issue token for second workspace: %s", currentResponse.Body.String())
	}
	body := `{"branch":"feature","stateToken":"` + current.StateToken + `"}`
	request(http.MethodPost, gitURL+"switch"+query+"&workspaceId=first", body, http.StatusConflict)
	if branch := strings.TrimSpace(gitOutputForTest(t, second, "branch", "--show-current")); branch != "main" {
		t.Fatalf("stale selection changed second workspace to %q", branch)
	}
}

func TestProjectGitStagesAllConflictedChanges(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	runGitForTest(t, repo, "checkout", "-b", "feature")
	writeGitTestFile(t, repo, "readme.txt", "feature\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "feature change")
	runGitForTest(t, repo, "checkout", "main")
	writeGitTestFile(t, repo, "readme.txt", "main\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "main change")
	merge := exec.Command("git", "-C", repo, "merge", "feature")
	if err := merge.Run(); err == nil {
		t.Fatal("merge unexpectedly succeeded")
	}
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	if summary.Worktree.Conflicted != 1 {
		t.Fatalf("conflicted=%d, want 1", summary.Worktree.Conflicted)
	}
	stage := httptest.NewRecorder()
	server.routes().ServeHTTP(stage, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/stage-all", bytes.NewBufferString(`{"stateToken":"`+summary.StateToken+`"}`)))
	if stage.Code != http.StatusAccepted {
		t.Fatalf("stage all conflicted file status=%d body=%s", stage.Code, stage.Body.String())
	}
	if snapshot := gitSummaryForTest(t, server, "git-project"); snapshot.Worktree.Conflicted != 0 || snapshot.Worktree.Staged != 1 {
		t.Fatalf("unexpected worktree after staging conflict: %#v", snapshot.Worktree)
	}
}

func TestProjectGitStagesMoreThanOneHundredChangesAtOnce(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	for index := 0; index < 101; index++ {
		writeGitTestFile(t, repo, fmt.Sprintf("generated/%03d.txt", index), "new\n")
	}
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	stage := httptest.NewRecorder()
	server.routes().ServeHTTP(stage, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/stage-all", bytes.NewBufferString(`{"stateToken":"`+summary.StateToken+`"}`)))
	if stage.Code != http.StatusAccepted {
		t.Fatalf("stage all status=%d body=%s", stage.Code, stage.Body.String())
	}
	if snapshot := gitSummaryForTest(t, server, "git-project"); snapshot.Worktree.Staged != 101 {
		t.Fatalf("staged=%d, want 101", snapshot.Worktree.Staged)
	}
}

func TestProjectGitCommitCreatesCommitFromStagedChanges(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	writeGitTestFile(t, repo, "readme.txt", "two\n")
	runGitForTest(t, repo, "add", "readme.txt")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	commit := httptest.NewRecorder()
	server.routes().ServeHTTP(commit, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/commits", bytes.NewBufferString(`{"message":"commit from workbench","stateToken":"`+summary.StateToken+`"}`)))
	if commit.Code != http.StatusAccepted {
		t.Fatalf("commit status=%d body=%s", commit.Code, commit.Body.String())
	}
	if snapshot := gitSummaryForTest(t, server, "git-project"); snapshot.Worktree.Staged != 0 || snapshot.Head.OID == "" {
		t.Fatalf("unexpected worktree after commit: %#v", snapshot)
	}
	commits, err := newGitRunner().Log(context.Background(), repo, "HEAD", 2)
	if err != nil || len(commits) != 2 || commits[0].Subject != "commit from workbench" {
		t.Fatalf("commits=%#v err=%v", commits, err)
	}
	operations, err := server.listGitOperations(context.Background(), "git-project", 1)
	if err != nil || len(operations) != 1 || operations[0].Type != "commit" || operations[0].Status != gitOperationSucceeded {
		t.Fatalf("operations=%#v err=%v", operations, err)
	}
}

func TestProjectGitAmendCommitRewritesSubject(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	writeGitTestFile(t, repo, "readme.txt", "two\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "second commit")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	amend := httptest.NewRecorder()
	server.routes().ServeHTTP(amend, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/commits/amend", bytes.NewBufferString(`{"message":"amended subject","stateToken":"`+summary.StateToken+`"}`)))
	if amend.Code != http.StatusAccepted {
		t.Fatalf("amend status=%d body=%s", amend.Code, amend.Body.String())
	}
	commits, err := newGitRunner().Log(context.Background(), repo, "HEAD", 2)
	if err != nil || len(commits) != 2 || commits[0].Subject != "amended subject" {
		t.Fatalf("commits=%#v err=%v", commits, err)
	}
	operations, err := server.listGitOperations(context.Background(), "git-project", 1)
	if err != nil || len(operations) != 1 || operations[0].Type != "commit_amend" || operations[0].Status != gitOperationSucceeded {
		t.Fatalf("operations=%#v err=%v", operations, err)
	}
}

func TestProjectGitDiscardRestoresWorktreeOrAllChanges(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	writeGitTestFile(t, repo, "readme.txt", "two\n")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	discard := httptest.NewRecorder()
	server.routes().ServeHTTP(discard, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/discard", bytes.NewBufferString(`{"paths":["readme.txt"],"mode":"worktree","stateToken":"`+summary.StateToken+`"}`)))
	if discard.Code != http.StatusAccepted {
		t.Fatalf("discard worktree status=%d body=%s", discard.Code, discard.Body.String())
	}
	content, err := os.ReadFile(filepath.Join(repo, "readme.txt"))
	if err != nil || string(content) != "one\n" {
		t.Fatalf("worktree content=%q err=%v", content, err)
	}

	writeGitTestFile(t, repo, "readme.txt", "three\n")
	runGitForTest(t, repo, "add", "readme.txt")
	writeGitTestFile(t, repo, "readme.txt", "four\n")
	writeGitTestFile(t, repo, "new.txt", "keep me\n")
	summary = gitSummaryForTest(t, server, "git-project")
	discard = httptest.NewRecorder()
	server.routes().ServeHTTP(discard, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/discard", bytes.NewBufferString(`{"mode":"all","includeUntracked":false,"stateToken":"`+summary.StateToken+`"}`)))
	if discard.Code != http.StatusAccepted {
		t.Fatalf("discard all status=%d body=%s", discard.Code, discard.Body.String())
	}
	content, err = os.ReadFile(filepath.Join(repo, "readme.txt"))
	if err != nil || string(content) != "one\n" {
		t.Fatalf("all-discard content=%q err=%v", content, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "new.txt")); err != nil {
		t.Fatalf("untracked file was removed without explicit opt-in: %v", err)
	}
}

func TestProjectGitDiscardRemovesOnlyExplicitUntrackedPath(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	writeGitTestFile(t, repo, "remove.txt", "remove\n")
	writeGitTestFile(t, repo, "keep.txt", "keep\n")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	discard := httptest.NewRecorder()
	server.routes().ServeHTTP(discard, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/discard", bytes.NewBufferString(`{"paths":["remove.txt"],"mode":"worktree","includeUntracked":true,"stateToken":"`+summary.StateToken+`"}`)))
	if discard.Code != http.StatusAccepted {
		t.Fatalf("discard untracked status=%d body=%s", discard.Code, discard.Body.String())
	}
	if _, err := os.Stat(filepath.Join(repo, "remove.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("untracked file was not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "keep.txt")); err != nil {
		t.Fatalf("unselected untracked file was removed: %v", err)
	}
}

func TestProjectGitDiscardAllHandlesAnUnbornHead(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "first.txt", "first\n")
	runGitForTest(t, repo, "add", "first.txt")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	discard := httptest.NewRecorder()
	server.routes().ServeHTTP(discard, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/discard", bytes.NewBufferString(`{"mode":"all","includeUntracked":false,"stateToken":"`+summary.StateToken+`"}`)))
	if discard.Code != http.StatusAccepted {
		t.Fatalf("discard initial status=%d body=%s", discard.Code, discard.Body.String())
	}
	if _, err := os.Stat(filepath.Join(repo, "first.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("initial staged file remains: %v", err)
	}
	if snapshot := gitSummaryForTest(t, server, "git-project"); snapshot.Worktree.Staged != 0 || snapshot.Worktree.Untracked != 0 {
		t.Fatalf("unexpected initial worktree after discard: %#v", snapshot.Worktree)
	}
}

func TestProjectGitDiscardAllDeletesUntrackedFilesAndKeepsIgnoredFiles(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	writeGitTestFile(t, repo, ".gitignore", "generated/keep.log\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	writeGitTestFile(t, repo, "readme.txt", "two\n")
	writeGitTestFile(t, repo, "generated/entry.txt", "new\n")
	writeGitTestFile(t, repo, "generated/keep.log", "ignored content\n")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	discard := httptest.NewRecorder()
	server.routes().ServeHTTP(discard, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/discard", bytes.NewBufferString(`{"mode":"all","includeUntracked":true,"stateToken":"`+summary.StateToken+`"}`)))
	if discard.Code != http.StatusAccepted {
		t.Fatalf("discard directory status=%d body=%s", discard.Code, discard.Body.String())
	}
	content, err := os.ReadFile(filepath.Join(repo, "readme.txt"))
	if err != nil || string(content) != "one\n" {
		t.Fatalf("tracked file was not restored: %q err=%v", content, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "generated", "entry.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("selected untracked file remains: %v", err)
	}
	if content, err := os.ReadFile(filepath.Join(repo, "generated", "keep.log")); err != nil || string(content) != "ignored content\n" {
		t.Fatalf("ignored file was changed: %q err=%v", content, err)
	}
	if summary := gitSummaryForTest(t, server, "git-project"); summary.Worktree != (GitWorktreeSummary{}) {
		t.Fatalf("discard left Git changes: %#v", summary.Worktree)
	}
}

func TestRemoveUntrackedFromRootRejectsAnEscapingSymlink(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	writeGitTestFile(t, repo, "nested/remove.txt", "inside\n")
	writeGitTestFile(t, outside, "remove.txt", "outside\n")
	if err := os.Rename(filepath.Join(repo, "nested"), filepath.Join(repo, "nested-real")); err != nil {
		t.Fatalf("rename nested directory: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "nested")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("creating a symlink is not permitted for this Windows test user: %v", err)
		}
		t.Fatalf("create escaping symlink: %v", err)
	}

	backend := newLocalGitBackend()
	if err := backend.validateUntrackedRemoval(repo, []string{"nested/remove.txt"}); err == nil {
		t.Fatal("validation through escaping symlink unexpectedly succeeded")
	}
	if err := backend.removeUntracked(repo, []string{"nested/remove.txt"}); err == nil {
		t.Fatal("removal through escaping symlink unexpectedly succeeded")
	}
	content, err := os.ReadFile(filepath.Join(outside, "remove.txt"))
	if err != nil || string(content) != "outside\n" {
		t.Fatalf("outside file changed: content=%q err=%v", content, err)
	}
}

func TestListGitOperationsForWorkspaceSeparatesWorktrees(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('git-workspace-project','git-workspace-project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	shared := ConversationWorkspace{ID: "shared-workspace", Mode: "project_shared", Path: projectPath}
	isolated := ConversationWorkspace{ID: "isolated-workspace", Mode: "isolated_worktree", Path: filepath.Join(t.TempDir(), "isolated")}
	for _, operation := range []struct{ id, workspaceID, workspacePath string }{
		{"shared-operation", shared.ID, shared.Path},
		{"other-shared-operation", "project-shared:another-conversation", shared.Path},
		{"isolated-operation", isolated.ID, isolated.Path},
		{"legacy-root-operation", "", projectPath},
	} {
		if _, err := server.db.Exec(`insert into git_operations (id,project_id,workspace_id,workspace_path,type,status,request_summary,before_state,requested_at) values (?,'git-workspace-project',?,?, 'stage','succeeded','operation','{}',?)`, operation.id, operation.workspaceID, operation.workspacePath, now); err != nil {
			t.Fatalf("insert %s: %v", operation.id, err)
		}
	}
	isolatedOperations, err := server.listGitOperationsForWorkspace(context.Background(), "git-workspace-project", isolated, 10)
	if err != nil {
		t.Fatalf("list isolated operations: %v", err)
	}
	if len(isolatedOperations) != 1 || isolatedOperations[0].ID != "isolated-operation" || isolatedOperations[0].WorkspaceID != isolated.ID {
		t.Fatalf("isolated operations=%#v", isolatedOperations)
	}
	sharedOperations, err := server.listGitOperationsForWorkspace(context.Background(), "git-workspace-project", shared, 10)
	if err != nil {
		t.Fatalf("list shared operations: %v", err)
	}
	sharedIDs := map[string]bool{}
	for _, operation := range sharedOperations {
		sharedIDs[operation.ID] = true
	}
	if len(sharedOperations) != 3 || !sharedIDs["legacy-root-operation"] || !sharedIDs["shared-operation"] || !sharedIDs["other-shared-operation"] {
		t.Fatalf("shared operations=%#v", sharedOperations)
	}
}

func TestListGitOperationsForWorkspaceFiltered(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('git-filter-project','git-filter-project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	workspace := ConversationWorkspace{ID: "filter-workspace", Mode: "project_shared", Path: projectPath}
	rows := []struct{ id, typ, status, summary string }{
		{"op-1", "commit", "succeeded", "commit initial"},
		{"op-2", "push", "succeeded", "push origin main"},
		{"op-3", "commit", "failed", "commit broken work"},
		{"op-4", "fetch", "succeeded", "fetch origin"},
		{"op-5", "commit", "needs_attention", "commit partial"},
	}
	for index, row := range rows {
		at := now.Add(time.Duration(-index) * time.Second)
		if _, err := server.db.Exec(`insert into git_operations (id,project_id,workspace_id,workspace_path,type,status,request_summary,error_message,before_state,requested_at) values (?,?,'filter-workspace',?,?,?,?,?,?,?)`, row.id, "git-filter-project", projectPath, row.typ, row.status, row.summary, "f-"+row.id, "{}", at); err != nil {
			t.Fatalf("insert %s: %v", row.id, err)
		}
	}

	byType, err := server.listGitOperationsForWorkspaceFiltered(context.Background(), "git-filter-project", workspace, gitOperationFilter{Type: "commit"}, 50, 0)
	if err != nil {
		t.Fatalf("filter by type: %v", err)
	}
	if len(byType) != 3 {
		t.Fatalf("commit-type count=%d want 3: %#v", len(byType), byType)
	}

	byStatus, err := server.listGitOperationsForWorkspaceFiltered(context.Background(), "git-filter-project", workspace, gitOperationFilter{Status: gitOperationFailed}, 50, 0)
	if err != nil {
		t.Fatalf("filter by status: %v", err)
	}
	if len(byStatus) != 1 || byStatus[0].ID != "op-3" {
		t.Fatalf("failed operations=%#v", byStatus)
	}

	byQuery, err := server.listGitOperationsForWorkspaceFiltered(context.Background(), "git-filter-project", workspace, gitOperationFilter{Query: "origin"}, 50, 0)
	if err != nil {
		t.Fatalf("filter by query: %v", err)
	}
	if len(byQuery) != 2 {
		t.Fatalf("query count=%d want 2: %#v", len(byQuery), byQuery)
	}

	// 分页：按 requested_at 倒序，skip=2 应跳过最近的 op-1、op-2。
	paged, err := server.listGitOperationsForWorkspaceFiltered(context.Background(), "git-filter-project", workspace, gitOperationFilter{}, 2, 2)
	if err != nil {
		t.Fatalf("paginate operations: %v", err)
	}
	if len(paged) != 2 || paged[0].ID != "op-3" || paged[1].ID != "op-4" {
		t.Fatalf("paged operations=%#v", paged)
	}

	// 非法的类型/状态筛选应被校验拦截。
	if err := validateGitOperationFilter(gitOperationFilter{Type: "not_a_type"}); err == nil {
		t.Fatal("unknown operation type filter was accepted")
	}
	if err := validateGitOperationFilter(gitOperationFilter{Status: "not_a_status"}); err == nil {
		t.Fatal("unknown operation status filter was accepted")
	}
}

// TestGitOperationsHTTPFiltering 走真实 HTTP 路由验证操作记录的筛选/检索/分页/参数校验。
func TestGitOperationsHTTPFiltering(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	seedGitProjectForTest(t, server, "git-http-ops", repo)
	now := time.Now().UTC()
	rows := []struct{ id, typ, status, summary string }{
		{"op-1", "commit", "succeeded", "commit initial"},
		{"op-2", "push", "failed", "push origin main"},
		{"op-3", "commit", "failed", "commit broken work"},
		{"op-4", "fetch", "succeeded", "fetch origin"},
	}
	for index, row := range rows {
		at := now.Add(time.Duration(-index) * time.Second)
		if _, err := server.db.Exec(`insert into git_operations (id,project_id,workspace_id,workspace_path,type,status,request_summary,error_message,before_state,requested_at) values (?,?,?,?,?,?,?,?,?,?)`, row.id, "git-http-ops", "project-shared:git-http-ops", repo, row.typ, row.status, row.summary, "f-"+row.id, "{}", at); err != nil {
			t.Fatalf("insert %s: %v", row.id, err)
		}
	}
	handler := server.routes()
	get := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response
	}
	body := func(response *httptest.ResponseRecorder, wantStatus int) string {
		t.Helper()
		if response.Code != wantStatus {
			t.Fatalf("%s status=%d body=%s", response.Result().Request.URL.String(), response.Code, response.Body.String())
		}
		return response.Body.String()
	}

	// 组合筛选：type=commit 且 status=failed 只命中 op-3。
	filtered := body(get("/api/projects/git-http-ops/git/operations?type=commit&status=failed"), http.StatusOK)
	for _, hit := range []string{"op-3"} {
		if !strings.Contains(filtered, hit) {
			t.Fatalf("filtered dropped %s: %s", hit, filtered)
		}
	}
	for _, miss := range []string{"op-1", "op-2", "op-4"} {
		if strings.Contains(filtered, miss) {
			t.Fatalf("filtered leaked %s: %s", miss, filtered)
		}
	}

	// 关键字检索：summary 含 "origin" 的 op-2、op-4。
	searched := body(get("/api/projects/git-http-ops/git/operations?q=origin"), http.StatusOK)
	for _, hit := range []string{"op-2", "op-4"} {
		if !strings.Contains(searched, hit) {
			t.Fatalf("search dropped %s: %s", hit, searched)
		}
	}
	for _, miss := range []string{"op-1", "op-3"} {
		if strings.Contains(searched, miss) {
			t.Fatalf("search leaked %s: %s", miss, searched)
		}
	}

	// 分页：按 requested_at 倒序，skip=1 limit=2 应命中 op-2、op-3。
	paged := body(get("/api/projects/git-http-ops/git/operations?limit=2&skip=1"), http.StatusOK)
	for _, hit := range []string{"op-2", "op-3"} {
		if !strings.Contains(paged, hit) {
			t.Fatalf("paged dropped %s: %s", hit, paged)
		}
	}

	// 参数校验：非法 type/status/skip/limit 应返回 400。
	body(get("/api/projects/git-http-ops/git/operations?type=bogus"), http.StatusBadRequest)
	body(get("/api/projects/git-http-ops/git/operations?status=bogus"), http.StatusBadRequest)
	body(get("/api/projects/git-http-ops/git/operations?skip=-1"), http.StatusBadRequest)
	body(get("/api/projects/git-http-ops/git/operations?limit=999"), http.StatusBadRequest)
}

// TestGitLogHTTPQueryAndSkip 走真实 HTTP 路由验证提交历史的关键字检索与分页。
func TestGitLogHTTPQueryAndSkip(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	for _, subject := range []string{"alpha init", "third party feat", "ALPHA docs", "chore cleanup"} {
		writeGitTestFile(t, repo, "readme.txt", subject+"\n")
		runGitForTest(t, repo, "add", "readme.txt")
		runGitForTest(t, repo, "commit", "-m", subject)
	}
	seedGitProjectForTest(t, server, "git-http-log", repo)
	handler := server.routes()
	fetch := func(path string) []GitCommit {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
		var commits []GitCommit
		if err := json.Unmarshal(response.Body.Bytes(), &commits); err != nil {
			t.Fatalf("%s unmarshal: %v", path, err)
		}
		return commits
	}

	// 关键字：忽略大小写，命中 "alpha init" 与 "ALPHA docs"。
	matched := fetch("/api/projects/git-http-log/git/log?ref=main&q=alpha")
	if len(matched) != 2 {
		t.Fatalf("search matched %d want 2", len(matched))
	}

	// 分页：skip=2 应跳过最新两条，剩较旧的 "third party feat" 与 "alpha init"。
	paged := fetch("/api/projects/git-http-log/git/log?ref=main&skip=2")
	if len(paged) != 2 || paged[0].Subject != "third party feat" || paged[1].Subject != "alpha init" {
		t.Fatalf("paged commits=%#v", paged)
	}

	// 非法 skip/limit 应返回 400。
	for _, path := range []string{"/api/projects/git-http-log/git/log?ref=main&skip=-1", "/api/projects/git-http-log/git/log?ref=main&limit=0"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d want 400", path, response.Code)
		}
	}
}

func TestMigrateRunWorkspaceColumnsUpgradesLegacySchema(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "legacy-runs.db"))
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`create table runs (id text primary key, conversation_id text not null, status text not null, created_at datetime not null)`); err != nil {
		t.Fatalf("create legacy runs table: %v", err)
	}
	server := &Server{db: db}
	if err := server.migrateRunWorkspaceColumns(context.Background()); err != nil {
		t.Fatalf("migrate legacy runs table: %v", err)
	}
	var workspaceID string
	if err := db.QueryRow(`select workspace_id from runs limit 1`).Scan(&workspaceID); err != sql.ErrNoRows {
		t.Fatalf("read upgraded workspace_id column: %v", err)
	}
	var indexCount int
	if err := db.QueryRow(`select count(*) from sqlite_master where type='index' and name='runs_workspace'`).Scan(&indexCount); err != nil {
		t.Fatalf("read runs workspace index: %v", err)
	}
	if indexCount != 1 {
		t.Fatalf("runs workspace index count=%d", indexCount)
	}
}

func TestMigrateGitBackfillsLegacyOperationWorkspacePath(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('legacy-git-project','legacy-git-project',?,'wsl-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into git_operations (id,project_id,type,status,request_summary,before_state,requested_at) values ('legacy-git-operation','legacy-git-project','stage','succeeded','operation','{}',?)`, now); err != nil {
		t.Fatalf("insert legacy operation: %v", err)
	}
	if err := server.migrateGit(context.Background()); err != nil {
		t.Fatalf("migrate Git: %v", err)
	}
	var workspacePath string
	if err := server.db.QueryRow(`select workspace_path from git_operations where id='legacy-git-operation'`).Scan(&workspacePath); err != nil {
		t.Fatalf("read legacy operation: %v", err)
	}
	if !sameCleanPath(workspacePath, projectPath) {
		t.Fatalf("legacy workspace path=%q want %q", workspacePath, projectPath)
	}
}

func TestMigrateGitUpgradesLegacySchemaBeforeWorkspaceIndex(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "legacy-git.db"))
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`create table projects (id text primary key, path text not null);
		create table git_operations (id text primary key, project_id text not null, type text not null, status text not null, request_summary text not null, before_state text not null default '{}', after_state text not null default '{}', error_code text not null default '', error_message text not null default '', requested_at datetime not null, started_at datetime, finished_at datetime);
		insert into projects (id,path) values ('legacy-project','/tmp/legacy-project');
		insert into git_operations (id,project_id,type,status,request_summary,before_state,requested_at) values ('legacy-operation','legacy-project','stage','succeeded','operation','{}',current_timestamp);`); err != nil {
		t.Fatalf("create legacy Git schema: %v", err)
	}
	server := &Server{db: db}
	if err := server.migrateGit(context.Background()); err != nil {
		t.Fatalf("migrate legacy Git table: %v", err)
	}
	var workspacePath string
	if err := db.QueryRow(`select workspace_path from git_operations where id='legacy-operation'`).Scan(&workspacePath); err != nil {
		t.Fatalf("read upgraded Git operation: %v", err)
	}
	if workspacePath != "/tmp/legacy-project" {
		t.Fatalf("workspace path=%q", workspacePath)
	}
	var indexCount int
	if err := db.QueryRow(`select count(*) from sqlite_master where type='index' and name='git_operations_workspace_requested'`).Scan(&indexCount); err != nil {
		t.Fatalf("read Git workspace index: %v", err)
	}
	if indexCount != 1 {
		t.Fatalf("Git workspace index count=%d", indexCount)
	}
}

func TestGitOperationFailureClassifiesSafeErrorMessages(t *testing.T) {
	for _, test := range []struct {
		name, stderr, wantStatus, wantCode string
	}{
		{name: "identity", stderr: "Author identity unknown\nPlease tell me who you are", wantStatus: gitOperationFailed, wantCode: "identity_not_configured"},
		{name: "index lock", stderr: "fatal: Unable to create '.git/index.lock': File exists.", wantStatus: gitOperationFailed, wantCode: "repository_locked"},
		{name: "hook", stderr: "error: hook declined to update refs", wantStatus: gitOperationFailed, wantCode: "hook_rejected"},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, code, _ := gitOperationFailure(&gitCommandError{command: "commit", stderr: test.stderr})
			if status != test.wantStatus || code != test.wantCode {
				t.Fatalf("status=%q code=%q", status, code)
			}
		})
	}
	status, code, _ := gitOperationFailure(partiallyAppliedGitError(errors.New("remove failed")))
	if status != gitOperationNeedsAttention || code != "partial_result" {
		t.Fatalf("partial status=%q code=%q", status, code)
	}
}

func TestExecuteGitOperationNeedsAttentionWhenResultCannotBeVerified(t *testing.T) {
	server := newTestServer(t)
	repo := t.TempDir()
	seedGitProjectForTest(t, server, "git-project", repo)

	result, err := server.executeGitOperation(context.Background(), newGitRunner(), "git-project", repo, "stage", "stage file", GitSnapshot{}, func(GitRunner) error {
		return nil
	})
	if err != nil {
		t.Fatalf("execute operation: %v", err)
	}
	if result.Status != gitOperationNeedsAttention || result.ErrorMessage == "" {
		t.Fatalf("result=%#v", result)
	}
	operations, err := server.listGitOperations(context.Background(), "git-project", 1)
	if err != nil || len(operations) != 1 {
		t.Fatalf("operations=%#v err=%v", operations, err)
	}
	operation := operations[0]
	if operation.Status != gitOperationNeedsAttention || operation.ErrorCode != "result_unverified" || operation.AfterState != "{}" {
		t.Fatalf("operation=%#v", operation)
	}
}

func TestExecuteGitOperationReturnsNeedsAttentionWhenAuditCannotBeSaved(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	seedGitProjectForTest(t, server, "git-project", repo)

	result, err := server.executeGitOperation(context.Background(), newGitRunner(), "git-project", repo, "stage", "stage file", GitSnapshot{}, func(GitRunner) error {
		return server.db.Close()
	})
	if err != nil {
		t.Fatalf("execute operation: %v", err)
	}
	if result.Status != gitOperationNeedsAttention || result.ErrorMessage == "" {
		t.Fatalf("result=%#v", result)
	}
}

func TestRetryGitOperationUpdateRecordsNeedsAttention(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	seedGitProjectForTest(t, server, "git-project", repo)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into git_operations (id,project_id,type,status,request_summary,before_state,requested_at,started_at) values ('operation','git-project','stage','running','stage file','{}',?,?)`, now, now); err != nil {
		t.Fatalf("insert operation: %v", err)
	}

	server.retryGitOperationUpdate("operation", "{}", "audit_update_failed", "unable to record result", now)
	operations, err := server.listGitOperations(context.Background(), "git-project", 1)
	if err != nil || len(operations) != 1 {
		t.Fatalf("operations=%#v err=%v", operations, err)
	}
	if operation := operations[0]; operation.Status != gitOperationNeedsAttention || operation.ErrorCode != "audit_update_failed" {
		t.Fatalf("operation=%#v", operation)
	}
}

func TestProjectGitDiffReturnsUntrackedContentAndRejectsUnchangedPath(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	writeGitTestFile(t, repo, "new.txt", "untracked content\n")
	seedGitProjectForTest(t, server, "git-project", repo)

	for path, wantStatus := range map[string]int{"new.txt": http.StatusOK, "readme.txt": http.StatusBadRequest} {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/diff?path="+path+"&stage=worktree", nil))
		if response.Code != wantStatus {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
		if path == "new.txt" && !strings.Contains(response.Body.String(), "untracked content") {
			t.Fatalf("untracked diff did not include content: %s", response.Body.String())
		}
	}
}

type gitSummaryTestResponse struct {
	GitSnapshot
	StateToken      string    `json:"stateToken"`
	ObservedAt      time.Time `json:"observedAt"`
	ChangesRevision string    `json:"changesRevision"`
}

func gitSummaryForTest(t *testing.T, server *Server, projectID string) gitSummaryTestResponse {
	t.Helper()
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/git/summary", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("summary status=%d body=%s", response.Code, response.Body.String())
	}
	var summary gitSummaryTestResponse
	if err := json.Unmarshal(response.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	return summary
}

func seedGitProjectForTest(t *testing.T, server *Server, projectID, repo string) {
	t.Helper()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,'wsl-local','main',1,?)`, projectID, "Git project", repo, time.Now().UTC()); err != nil {
		t.Fatalf("insert Git project: %v", err)
	}
}

func newTempGitRepository(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	runGitForTest(t, repo, "init", "-b", "main")
	runGitForTest(t, repo, "config", "user.name", "Auto Test")
	runGitForTest(t, repo, "config", "user.email", "auto@example.test")
	// Make fixture content independent from a developer's global autocrlf setting.
	runGitForTest(t, repo, "config", "core.autocrlf", "false")
	return repo
}

func writeGitTestFile(t *testing.T, repo, path, content string) {
	t.Helper()
	fullPath := filepath.Join(repo, path)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("create Git test directory: %v", err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write Git test file: %v", err)
	}
}

func runGitForTest(t *testing.T, repo string, args ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", repo}, args...)...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
}

func gitOutputForTest(t *testing.T, repo string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", repo}, args...)...)
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return string(output)
}

func writeFakeGit(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatalf("write fake Git: %v", err)
	}
	return path
}

func TestTaskUpdateStatusViaPatchAllowsAllowedTransitions(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Draggable task")

	// todo -> action_required is allowed
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+taskID, bytes.NewBufferString(`{"title":"Draggable task","description":"Implement Draggable task safely.","acceptanceCriteria":"Tests cover Draggable task.","priority":"normal","position":1,"status":"action_required"}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("todo->action_required status: %d body=%s", response.Code, response.Body.String())
	}
	assertTaskStatus(t, server, taskID, taskActionRequired)

	// action_required -> todo is allowed
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+taskID, bytes.NewBufferString(`{"title":"Draggable task","description":"Implement Draggable task safely.","acceptanceCriteria":"Tests cover Draggable task.","priority":"normal","position":2,"status":"todo"}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("action_required->todo status: %d body=%s", response.Code, response.Body.String())
	}
	assertTaskStatus(t, server, taskID, taskTodo)
}

func TestTaskUpdateStatusViaPatchRejectsDisallowedTransitions(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Immutable task")

	// todo -> done is NOT allowed
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+taskID, bytes.NewBufferString(`{"title":"Immutable task","description":"Implement Immutable task safely.","acceptanceCriteria":"Tests cover Immutable task.","priority":"normal","position":1,"status":"done"}`)))
	if response.Code != http.StatusConflict {
		t.Fatalf("todo->done should be rejected, got %d body=%s", response.Code, response.Body.String())
	}

	// todo -> running is NOT allowed
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+taskID, bytes.NewBufferString(`{"title":"Immutable task","description":"Implement Immutable task safely.","acceptanceCriteria":"Tests cover Immutable task.","priority":"normal","position":1,"status":"running"}`)))
	if response.Code != http.StatusConflict {
		t.Fatalf("todo->running should be rejected, got %d body=%s", response.Code, response.Body.String())
	}
}

func TestTaskUpdateStatusViaPatchRejectsRunningTask(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Running task")
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskRunning, taskID); err != nil {
		t.Fatalf("mark task running: %v", err)
	}

	// running -> anything is NOT allowed via PATCH
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+taskID, bytes.NewBufferString(`{"title":"Running task","description":"Implement Running task safely.","acceptanceCriteria":"Tests cover Running task.","priority":"normal","position":1,"status":"todo"}`)))
	if response.Code != http.StatusConflict {
		t.Fatalf("running->todo should be rejected, got %d body=%s", response.Code, response.Body.String())
	}
}

func TestTaskUpdatePositionReorderPreservesOtherFields(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	firstID := createTaskForTest(t, server.routes(), projectID, "First task")
	secondID := createTaskForTest(t, server.routes(), projectID, "Second task")
	thirdID := createTaskForTest(t, server.routes(), projectID, "Third task")

	// Set explicit positions
	for i, id := range []string{firstID, secondID, thirdID} {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+id, bytes.NewBufferString(`{"title":"Task `+id[:8]+`","description":"Implement Task `+id[:8]+` safely.","acceptanceCriteria":"Tests cover Task `+id[:8]+`.","priority":"normal","position":`+fmt.Sprintf("%d", (i+1)*10)+`}`)))
		if response.Code != http.StatusOK {
			t.Fatalf("set position for %s: %d body=%s", id, response.Code, response.Body.String())
		}
	}

	// Move second between first and third: position = 15
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+secondID, bytes.NewBufferString(`{"title":"Task `+secondID[:8]+`","description":"Implement Task `+secondID[:8]+` safely.","acceptanceCriteria":"Tests cover Task `+secondID[:8]+`.","priority":"normal","position":15}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("reorder second task: %d body=%s", response.Code, response.Body.String())
	}

	// Verify positions via list API
	listResponse := httptest.NewRecorder()
	server.routes().ServeHTTP(listResponse, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/tasks", nil))
	if listResponse.Code != http.StatusOK {
		t.Fatalf("list tasks: %d", listResponse.Code)
	}
	var tasks []Task
	if err := json.NewDecoder(listResponse.Body).Decode(&tasks); err != nil {
		t.Fatalf("decode task list: %v", err)
	}
	if len(tasks) < 3 {
		t.Fatalf("expected at least 3 tasks, got %d", len(tasks))
	}
	// Tasks should be ordered by position
	for i := 1; i < len(tasks); i++ {
		if tasks[i].Position < tasks[i-1].Position {
			t.Fatalf("tasks not sorted by position: %v before %v", tasks[i-1].Position, tasks[i].Position)
		}
	}
}

func TestTaskUpdatePositionAllowsZero(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Move to first position")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+taskID, bytes.NewBufferString(`{"title":"Move to first position","description":"Implement Move to first position safely.","acceptanceCriteria":"Tests cover Move to first position.","priority":"normal","position":0}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("move task to position zero: %d body=%s", response.Code, response.Body.String())
	}
	var position float64
	if err := server.db.QueryRow(`select position from tasks where id=?`, taskID).Scan(&position); err != nil {
		t.Fatalf("read task position: %v", err)
	}
	if position != 0 {
		t.Fatalf("expected position 0, got %v", position)
	}
}

func TestTaskPinningPersistsAndLeadsTaskList(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	firstID := createTaskForTest(t, server.routes(), projectID, "First task")
	pinnedID := createTaskForTest(t, server.routes(), projectID, "Pinned task")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+pinnedID, bytes.NewBufferString(`{"title":"Pinned task","description":"Implement pinned queue ordering safely.","acceptanceCriteria":"Pinned tasks are first.","priority":"low","pinned":true,"position":999}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("pin task: %d body=%s", response.Code, response.Body.String())
	}
	listResponse := httptest.NewRecorder()
	server.routes().ServeHTTP(listResponse, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/tasks", nil))
	if listResponse.Code != http.StatusOK {
		t.Fatalf("list tasks: %d body=%s", listResponse.Code, listResponse.Body.String())
	}
	var tasks []Task
	if err := json.NewDecoder(listResponse.Body).Decode(&tasks); err != nil {
		t.Fatalf("decode task list: %v", err)
	}
	if len(tasks) < 2 || tasks[0].ID != pinnedID || !tasks[0].Pinned {
		t.Fatalf("pinned task was not first: %#v", tasks)
	}
	if tasks[1].ID != firstID {
		t.Fatalf("unexpected second task: %q", tasks[1].ID)
	}
}

func TestDeleteTaskRemovesTerminalTask(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Delete me")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/tasks/"+taskID, nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete task: %d body=%s", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/"+taskID, nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("deleted task lookup: %d body=%s", response.Code, response.Body.String())
	}
}

func TestDeleteTaskRejectsRunningTask(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Running task")
	if _, err := server.db.Exec(`update tasks set status=? where id=?`, taskRunning, taskID); err != nil {
		t.Fatalf("mark task running: %v", err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/tasks/"+taskID, nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("delete running task: %d body=%s", response.Code, response.Body.String())
	}
	var status string
	if err := server.db.QueryRow(`select status from tasks where id=?`, taskID).Scan(&status); err != nil {
		t.Fatalf("read running task after delete: %v", err)
	}
	if status != taskRunning {
		t.Fatalf("running task status=%q, want %q", status, taskRunning)
	}
}

func TestCancelledTaskCanOnlyBeDeleted(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Legacy cancelled task")
	dependentID := createTaskForTest(t, server.routes(), projectID, "Task depending on cancelled task")
	if _, err := server.db.Exec(`update tasks set status=?,cancelled_at=? where id=?`, taskCancelled, time.Now().UTC(), taskID); err != nil {
		t.Fatalf("prepare legacy cancelled task: %v", err)
	}
	if _, err := server.db.Exec(`insert into task_dependencies (task_id,predecessor_task_id,created_at) values (?,?,?)`, dependentID, taskID, time.Now().UTC()); err != nil {
		t.Fatalf("add dependent task: %v", err)
	}

	reopen := httptest.NewRecorder()
	server.routes().ServeHTTP(reopen, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/reopen", nil))
	if reopen.Code != http.StatusConflict {
		t.Fatalf("reopen cancelled task: %d body=%s", reopen.Code, reopen.Body.String())
	}

	update := httptest.NewRecorder()
	server.routes().ServeHTTP(update, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+taskID, bytes.NewBufferString(`{"title":"Legacy cancelled task","description":"Updated description","acceptanceCriteria":"","priority":"normal"}`)))
	if update.Code != http.StatusConflict {
		t.Fatalf("update cancelled task: %d body=%s", update.Code, update.Body.String())
	}

	addDependency := httptest.NewRecorder()
	server.routes().ServeHTTP(addDependency, httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/dependencies", bytes.NewBufferString(`{"predecessorTaskId":"`+dependentID+`"}`)))
	if addDependency.Code != http.StatusConflict {
		t.Fatalf("add dependency to cancelled task: %d body=%s", addDependency.Code, addDependency.Body.String())
	}

	replaceDependencies := httptest.NewRecorder()
	server.routes().ServeHTTP(replaceDependencies, httptest.NewRequest(http.MethodPut, "/api/tasks/"+taskID+"/dependencies", bytes.NewBufferString(`{"predecessorTaskIds":[]}`)))
	if replaceDependencies.Code != http.StatusConflict {
		t.Fatalf("replace dependencies on cancelled task: %d body=%s", replaceDependencies.Code, replaceDependencies.Body.String())
	}

	deleteDependency := httptest.NewRecorder()
	server.routes().ServeHTTP(deleteDependency, httptest.NewRequest(http.MethodDelete, "/api/tasks/"+taskID+"/dependencies/"+dependentID, nil))
	if deleteDependency.Code != http.StatusConflict {
		t.Fatalf("delete dependency from cancelled task: %d body=%s", deleteDependency.Code, deleteDependency.Body.String())
	}

	deleteResponse := httptest.NewRecorder()
	server.routes().ServeHTTP(deleteResponse, httptest.NewRequest(http.MethodDelete, "/api/tasks/"+taskID, nil))
	if deleteResponse.Code != http.StatusNoContent {
		t.Fatalf("delete cancelled task: %d body=%s", deleteResponse.Code, deleteResponse.Body.String())
	}
	var dependencyCount int
	if err := server.db.QueryRow(`select count(*) from task_dependencies where task_id=? or predecessor_task_id=?`, taskID, taskID).Scan(&dependencyCount); err != nil {
		t.Fatalf("count removed dependencies: %v", err)
	}
	if dependencyCount != 0 {
		t.Fatalf("expected deleted task dependencies to be removed, got %d", dependencyCount)
	}
}

func TestTaskUpdateStatusDoesNotAffectUnrelatedFields(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Keep description intact")

	// Update only status — description must stay the same
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+taskID, bytes.NewBufferString(`{"title":"Keep description intact","description":"Implement Keep description intact safely.","acceptanceCriteria":"Tests cover Keep description intact.","priority":"normal","status":"action_required"}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("update status: %d body=%s", response.Code, response.Body.String())
	}

	var detail TaskDetail
	detailResponse := httptest.NewRecorder()
	server.routes().ServeHTTP(detailResponse, httptest.NewRequest(http.MethodGet, "/api/tasks/"+taskID, nil))
	if err := json.NewDecoder(detailResponse.Body).Decode(&detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.Description != "Implement Keep description intact safely." {
		t.Fatalf("description changed unexpectedly: %q", detail.Description)
	}
	if detail.Status != taskActionRequired {
		t.Fatalf("status not updated: got %q want %q", detail.Status, taskActionRequired)
	}
}

func TestTaskUpdateInvalidStatusReturnsError(t *testing.T) {
	server, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, server.routes(), projectID, "Invalid status task")

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/"+taskID, bytes.NewBufferString(`{"title":"Invalid status task","description":"Implement Invalid status task safely.","acceptanceCriteria":"Tests cover Invalid status task.","priority":"normal","status":"nonexistent"}`)))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid status should be rejected, got %d body=%s", response.Code, response.Body.String())
	}
}

func TestParseContentPartsArrayFormat(t *testing.T) {
	raw := json.RawMessage(`[{"type":"text","text":"hello"},{"type":"text","text":"world"}]`)
	parts := parseContentParts(raw)
	if len(parts) != 2 || parts[0] != "hello" || parts[1] != "world" {
		t.Fatalf("expected [hello world], got %v", parts)
	}
}

func TestParseContentPartsStringFormat(t *testing.T) {
	raw := json.RawMessage(`"hello world"`)
	parts := parseContentParts(raw)
	if len(parts) != 1 || parts[0] != "hello world" {
		t.Fatalf("expected [hello world], got %v", parts)
	}
}

func TestParseContentPartsArraySkipsNonTextAndEmpty(t *testing.T) {
	raw := json.RawMessage(`[{"type":"tool_use","text":"ignored"},{"type":"text","text":""},{"type":"text","text":"valid"}]`)
	parts := parseContentParts(raw)
	if len(parts) != 1 || parts[0] != "valid" {
		t.Fatalf("expected [valid], got %v", parts)
	}
}

func TestParseContentPartsEmptyString(t *testing.T) {
	raw := json.RawMessage(`""`)
	parts := parseContentParts(raw)
	if len(parts) != 0 {
		t.Fatalf("expected empty, got %v", parts)
	}
}

func TestParseContentPartsInvalidJSON(t *testing.T) {
	raw := json.RawMessage(`not-json`)
	parts := parseContentParts(raw)
	if len(parts) != 0 {
		t.Fatalf("expected empty for invalid JSON, got %v", parts)
	}
}

func TestProjectRunnerStartStop(t *testing.T) {
	var broadcasted []LogEntry
	var mu sync.Mutex
	broadcast := func(e LogEntry) {
		mu.Lock()
		broadcasted = append(broadcasted, e)
		mu.Unlock()
	}

	tmpDir := t.TempDir()
	command := longRunningProjectCommandForTest("echo hello")
	runner := newProjectRunner("test-project", "", command, nil, broadcast)

	err := runner.Start(context.Background(), tmpDir)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	hasHello := false
	hasStarted := false
	for _, e := range broadcasted {
		if strings.Contains(e.Text, "hello") {
			hasHello = true
		}
		if strings.Contains(e.Text, "进程已启动") {
			hasStarted = true
		}
	}
	mu.Unlock()

	if !hasStarted {
		t.Fatal("expected process started system message")
	}
	if !hasHello {
		t.Fatal("expected hello in stdout")
	}

	snapshot := runner.StatusSnapshot()
	if snapshot.Status != RunStatusRunning {
		t.Fatalf("expected running, got %s", snapshot.Status)
	}

	if err := runner.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}

	time.Sleep(200 * time.Millisecond)
	snapshot = runner.StatusSnapshot()
	if snapshot.Status != RunStatusStopped {
		t.Fatalf("expected stopped after manual stop, got %s", snapshot.Status)
	}
}

func TestProjectRunnerRejectedStartKeepsCurrentConfig(t *testing.T) {
	tmpDir := t.TempDir()
	originalEnv := map[string]string{"PORT": "3000"}
	command := longRunningProjectCommandForTest("")
	runner := newProjectRunner("test-project", "", command, originalEnv, func(LogEntry) {})
	if err := runner.Start(context.Background(), tmpDir); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		if runner.StatusSnapshot().Status == RunStatusRunning {
			_ = runner.Stop()
		}
	})

	if err := runner.StartWithConfig(context.Background(), tmpDir, "other", "echo replaced", map[string]string{"PORT": "4000"}, RunExecutionTargetAuto); err == nil {
		t.Fatal("expected a second start to be rejected")
	}

	runner.mu.RLock()
	workDir, command, port := runner.workDir, runner.command, runner.envVars["PORT"]
	runner.mu.RUnlock()
	if workDir != "" || command != longRunningProjectCommandForTest("") || port != "3000" {
		t.Fatalf("rejected start changed configuration: workDir=%q command=%q PORT=%q", workDir, command, port)
	}
}

func TestProjectRunnerPathEscape(t *testing.T) {
	runner := newProjectRunner("test", "../../etc", "echo bad", nil, func(e LogEntry) {})
	err := runner.Start(context.Background(), "/tmp/test-project")
	if err == nil {
		t.Fatal("expected error for path escape")
	}
	if !strings.Contains(err.Error(), "工作目录不能超出项目路径") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestProjectRunnerRejectsSymlinkWorkDirEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic link setup requires elevated privileges on Windows")
	}
	projectPath := t.TempDir()
	outsidePath := t.TempDir()
	if err := os.Symlink(outsidePath, filepath.Join(projectPath, "outside")); err != nil {
		t.Fatalf("create symbolic link: %v", err)
	}
	runner := newProjectRunner("test", "outside", "echo bad", nil, func(LogEntry) {})
	err := runner.Start(context.Background(), projectPath)
	if err == nil || !strings.Contains(err.Error(), "工作目录不能超出项目路径") {
		t.Fatalf("expected symbolic-link escape rejection, got %v", err)
	}

	err = validateProjectRunConfig(Project{Path: projectPath}, RunConfig{WorkDir: "outside", Command: "echo bad"})
	if err == nil || !strings.Contains(err.Error(), "工作目录不能超出项目路径") {
		t.Fatalf("expected symbolic-link config rejection, got %v", err)
	}
}

func TestRunExecutionTargetAutoDetectsMountedWindowsProjects(t *testing.T) {
	target, err := resolveRunExecutionTarget("/mnt/d/projects/Programs/Floatory", RunExecutionTargetAuto)
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}
	if target != RunExecutionTargetWindows {
		t.Fatalf("target=%q, want windows", target)
	}

	path, ok := wslPathToWindowsPath("/mnt/d/projects/Programs/Floatory/src-tauri")
	if !ok || path != `D:\projects\Programs\Floatory\src-tauri` {
		t.Fatalf("Windows path=%q, ok=%v", path, ok)
	}
}

func TestRunExecutionTargetKeepsWSLProjectsAndAllowsOverride(t *testing.T) {
	target, err := resolveRunExecutionTarget("/home/tangmaoke/projects/milevia", RunExecutionTargetAuto)
	if err != nil {
		t.Fatalf("resolve WSL target: %v", err)
	}
	if runtime.GOOS == "windows" {
		if target != RunExecutionTargetWindows {
			t.Fatalf("target=%q, want windows", target)
		}
		if _, err := resolveRunExecutionTarget("/mnt/d/projects/Programs/Floatory", RunExecutionTargetWSL); err == nil || !strings.Contains(err.Error(), "专用 WSL Runner") {
			t.Fatalf("expected WSL runner requirement, got %v", err)
		}
		return
	}
	if target != RunExecutionTargetWSL {
		t.Fatalf("target=%q, want wsl", target)
	}

	target, err = resolveRunExecutionTarget("/mnt/d/projects/Programs/Floatory", RunExecutionTargetWSL)
	if err != nil || target != RunExecutionTargetWSL {
		t.Fatalf("WSL override target=%q, err=%v", target, err)
	}

	_, err = resolveRunExecutionTarget("/home/tangmaoke/projects/milevia", RunExecutionTargetWindows)
	if err == nil || !strings.Contains(err.Error(), "仅支持") {
		t.Fatalf("expected Windows target rejection, got %v", err)
	}
}

func TestWindowsExecutionTargetKeepsPublicValue(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows target behavior")
	}
	target, err := resolveRunExecutionTarget(`C:\\projects\\milevia`, RunExecutionTargetAuto)
	if err != nil || target != RunExecutionTargetWindows {
		t.Fatalf("target=%q err=%v, want windows", target, err)
	}
}

func TestWindowsPowerShellCommandUsesTextOutputFormat(t *testing.T) {
	cmd := newWindowsPowerShellCommand(context.Background(), "powershell.exe", "encoded-script")
	args := strings.Join(cmd.Args, " ")
	if !strings.Contains(args, "-OutputFormat Text") {
		t.Fatalf("PowerShell output format must be text, got %q", args)
	}
	if !strings.Contains(args, "-EncodedCommand encoded-script") {
		t.Fatalf("encoded script missing from command: %q", args)
	}
}

func TestWindowsPowerShellRedirectedOutputSuppressesCLIXMLProgress(t *testing.T) {
	if _, err := os.Stat("/proc/sys/fs/binfmt_misc/WSLInterop"); err != nil {
		t.Skip("Windows interop is unavailable")
	}
	if _, err := os.Stat("/mnt/c/Windows"); err != nil {
		t.Skip("Windows system directory is unavailable")
	}
	powershellPath, err := windowsSystemExecutable("powershell.exe")
	if err != nil {
		t.Fatalf("find PowerShell: %v", err)
	}

	script := `$ProgressPreference = 'SilentlyContinue'; $ErrorActionPreference = 'Stop'; try { Write-Progress -Activity 'test' -Status 'hidden'; Write-Error 'AUTO_POWERSHELL_TEXT_OUTPUT' } catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }`
	encoded := base64.StdEncoding.EncodeToString(utf16LE(script))
	output, err := newWindowsPowerShellCommand(context.Background(), powershellPath, encoded).CombinedOutput()
	if err == nil {
		t.Fatalf("expected PowerShell script to fail: %s", output)
	}
	text := string(output)
	if strings.Contains(text, "#< CLIXML") {
		t.Fatalf("PowerShell emitted CLIXML progress instead of plain output: %s", text)
	}
	if !strings.Contains(text, "AUTO_POWERSHELL_TEXT_OUTPUT") {
		t.Fatalf("expected plain PowerShell error text, got %q", text)
	}
}

func TestWindowsLaunchErrorPrefersLauncherStderr(t *testing.T) {
	runner := &projectRunner{
		windowsPIDMarker:  "__AUTO_WINDOWS_CHILD_test__=",
		windowsStartError: "无法启动 cmd.exe",
		exitCode:          1,
		hasExitCode:       true,
	}
	if got := runner.windowsLaunchError().Error(); got != "Windows 启动失败: 无法启动 cmd.exe" {
		t.Fatalf("launch error = %q", got)
	}
}

func TestWindowsLaunchErrorUsesExitCodeWithoutLauncherStderr(t *testing.T) {
	runner := &projectRunner{exitCode: 1, hasExitCode: true}
	if got := runner.windowsLaunchError().Error(); got != "Windows 启动器在返回进程 ID 前退出: code=1" {
		t.Fatalf("launch error = %q", got)
	}
}

func TestRunConfigDefaultsAndPersistsExecutionTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("WSL execution target semantics are exercised on the Linux host")
	}
	server, projectID := seedServerWithProject(t)
	handler := server.routes()

	saved := httptest.NewRecorder()
	handler.ServeHTTP(saved, httptest.NewRequest(http.MethodPut, "/api/projects/"+projectID+"/run/config", strings.NewReader(`{"workDir":"","command":"npm run dev","envVars":{},"executionTarget":"wsl"}`)))
	if saved.Code != http.StatusOK {
		t.Fatalf("save config: %d body=%s", saved.Code, saved.Body.String())
	}

	loaded := httptest.NewRecorder()
	handler.ServeHTTP(loaded, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/run/config", nil))
	var cfg RunConfig
	if err := json.NewDecoder(loaded.Body).Decode(&cfg); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	if cfg.ExecutionTarget != RunExecutionTargetWSL {
		t.Fatalf("execution target=%q, want wsl", cfg.ExecutionTarget)
	}
}

func TestRemoteRunConfigAcceptsRemoteLinuxPaths(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,runner_id,git_branch,claude_ready,created_at) values ('remote-run','remote-run','/srv/apps/api','ssh-remote','ssh-remote','main',1,?)`, now); err != nil {
		t.Fatalf("insert remote project: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/projects/remote-run/run/config", strings.NewReader(`{"workDir":"/srv/apps/api/frontend","command":"npm run dev","envVars":{},"executionTarget":"auto"}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("save remote config: %d body=%s", response.Code, response.Body.String())
	}
	var cfg RunConfig
	if err := json.NewDecoder(response.Body).Decode(&cfg); err != nil {
		t.Fatalf("decode remote config: %v", err)
	}
	if cfg.WorkDir != "/srv/apps/api/frontend" || cfg.ExecutionTarget != RunExecutionTargetAuto {
		t.Fatalf("unexpected remote config: %#v", cfg)
	}
}

func TestWindowsProjectRunnerUsesMountedSystemToolsAndStopsChildTree(t *testing.T) {
	if _, err := os.Stat("/proc/sys/fs/binfmt_misc/WSLInterop"); err != nil {
		t.Skip("Windows interop is unavailable")
	}
	if _, err := os.Stat("/mnt/c/Windows"); err != nil {
		t.Skip("Windows system directory is unavailable")
	}
	if _, err := exec.LookPath("powershell.exe"); err == nil {
		t.Skip("requires a WSL environment where Windows executables are not on PATH")
	}

	runner := newProjectRunner("windows-process", "", "ping -t 127.0.0.1", nil, func(LogEntry) {})
	if err := runner.Start(context.Background(), "/mnt/c/Windows"); err != nil {
		t.Fatalf("start Windows runner: %v", err)
	}
	t.Cleanup(func() {
		if runner.StatusSnapshot().Status == RunStatusRunning {
			_ = runner.Stop()
		}
	})

	runner.mu.RLock()
	pid := runner.windowsPID
	runner.mu.RUnlock()
	if pid <= 0 {
		t.Fatalf("Windows child PID was not captured: %d", pid)
	}
	if err := runner.Stop(); err != nil {
		t.Fatalf("stop Windows runner: %v", err)
	}

	tasklistPath, err := windowsSystemExecutable("tasklist.exe")
	if err != nil {
		t.Fatalf("find tasklist: %v", err)
	}
	output, err := exec.Command(tasklistPath, "/FI", "PID eq "+strconv.Itoa(pid)).CombinedOutput()
	if err != nil {
		t.Fatalf("inspect Windows process: %v: %s", err, output)
	}
	if strings.Contains(string(output), strconv.Itoa(pid)) {
		t.Fatalf("Windows process tree still contains PID %d: %s", pid, output)
	}
}

func TestServerCloseStopsHTTPListener(t *testing.T) {
	server := newTestServer(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve listener: %v", err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("release listener: %v", err)
	}

	listenDone := make(chan error, 1)
	go func() { listenDone <- server.Listen(addr) }()
	deadline := time.Now().Add(time.Second)
	listening := false
	for time.Now().Before(deadline) {
		client := &http.Client{Timeout: 100 * time.Millisecond}
		response, err := client.Get("http://" + addr + "/api/health")
		if err == nil {
			response.Body.Close()
			listening = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !listening {
		t.Fatal("HTTP server did not start listening")
	}

	server.Close()
	select {
	case err := <-listenDone:
		if err != nil {
			t.Fatalf("listener returned an unexpected error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("listener did not stop after server close")
	}
}

func TestProjectRunnerRingBuffer(t *testing.T) {
	rb := newRingBuffer(3)
	now := time.Now()
	rb.Append(LogEntry{Timestamp: now, Stream: "stdout", Text: "1"})
	rb.Append(LogEntry{Timestamp: now, Stream: "stdout", Text: "2"})
	rb.Append(LogEntry{Timestamp: now, Stream: "stdout", Text: "3"})
	rb.Append(LogEntry{Timestamp: now, Stream: "stdout", Text: "4"})

	recent := rb.Recent(3)
	if len(recent) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(recent))
	}
	if recent[0].Text != "2" || recent[1].Text != "3" || recent[2].Text != "4" {
		t.Fatalf("unexpected order: %v", recent)
	}
}

func TestProjectRunnerBoundsLogTextAndAssignsSequenceIDs(t *testing.T) {
	runner := newProjectRunner("logs", "", "", nil, func(LogEntry) {})
	runner.emitLog(LogEntry{Timestamp: time.Now(), Stream: "stdout", Text: "first"})
	runner.emitLog(LogEntry{Timestamp: time.Now(), Stream: "stderr", Text: strings.Repeat("好", projectRunLogMaxTextBytes)})

	logs := runner.logBuf.Recent(2)
	if len(logs) != 2 || logs[0].ID != 1 || logs[1].ID != 2 {
		t.Fatalf("expected ordered log IDs 1 and 2, got %#v", logs)
	}
	if len(logs[1].Text) > projectRunLogMaxTextBytes || !strings.HasSuffix(logs[1].Text, "... [truncated]") {
		t.Fatalf("log text was not bounded: bytes=%d text=%q", len(logs[1].Text), logs[1].Text)
	}
}

func TestBroadcastRunLogDoesNotBlockOnFullSubscriberQueue(t *testing.T) {
	server := newTestServer(t)
	sub := &runLogSubscriber{send: make(chan LogEntry, 1)}
	sub.send <- LogEntry{ID: 1}
	server.runLogSubMu.Lock()
	server.runLogSubscribers["project"] = map[*websocket.Conn]*runLogSubscriber{nil: sub}
	server.runLogSubMu.Unlock()

	done := make(chan struct{})
	go func() {
		server.broadcastRunLog("project", LogEntry{ID: 2})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("broadcast blocked on a full subscriber queue")
	}
	server.runLogSubMu.Lock()
	_, registered := server.runLogSubscribers["project"][nil]
	server.runLogSubMu.Unlock()
	if registered {
		t.Fatal("slow subscriber should be removed")
	}
}

func TestConversationEventDoesNotBlockOnFullSubscriberQueue(t *testing.T) {
	server := newTestServer(t)
	sub := &subscriber{send: make(chan []byte, 1)}
	sub.send <- []byte("already queued")
	server.mu.Lock()
	server.subscribers["conversation"] = map[*websocket.Conn]*subscriber{nil: sub}
	server.mu.Unlock()

	done := make(chan struct{})
	go func() {
		server.enqueueConversationEvent("conversation", []byte("next event"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("conversation broadcast blocked on a full subscriber queue")
	}
	server.mu.Lock()
	_, registered := server.subscribers["conversation"][nil]
	server.mu.Unlock()
	if registered {
		t.Fatal("slow conversation subscriber should be removed")
	}
	<-sub.send // The pre-existing buffered event remains readable after close.
	select {
	case _, ok := <-sub.send:
		if ok {
			t.Fatal("slow conversation subscriber queue should be closed")
		}
	case <-time.After(time.Second):
		t.Fatal("slow conversation subscriber queue was not closed")
	}
}

func TestRunLogSubscriptionReplaysHistoryBeforeLiveEntries(t *testing.T) {
	server := newTestServer(t)
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), time.Now().UTC()); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	runner := newProjectRunner("project", "", "", nil, func(entry LogEntry) { server.broadcastRunLog("project", entry) })
	server.runManagersMu.Lock()
	server.runManagers["project"] = runner
	server.runManagersMu.Unlock()
	runner.emitLog(LogEntry{Timestamp: time.Now(), Stream: "stdout", Text: "history"})

	sub := &runLogSubscriber{send: make(chan LogEntry, runLogSubscriberQueueSize)}
	if !server.registerRunLogSubscriber(context.Background(), "project", sub) {
		t.Fatal("register run log subscriber")
	}
	runner.emitLog(LogEntry{Timestamp: time.Now(), Stream: "stdout", Text: "live"})
	first := <-sub.send
	second := <-sub.send
	sub.close()
	if first.ID != 1 || second.ID != 2 || first.Text != "history" || second.Text != "live" {
		t.Fatalf("unexpected subscription order: %#v, %#v", first, second)
	}
}

func TestProjectRunnerRetireStopsAndRejectsStart(t *testing.T) {
	tmpDir := t.TempDir()
	runner := newProjectRunner("retired-project", "", longRunningProjectCommandForTest(""), nil, func(LogEntry) {})
	if err := runner.Start(context.Background(), tmpDir); err != nil {
		t.Fatalf("start runner: %v", err)
	}
	if err := runner.Retire(); err != nil {
		t.Fatalf("retire runner: %v", err)
	}
	if status := runner.StatusSnapshot().Status; status != RunStatusStopped && status != RunStatusFailed {
		t.Fatalf("retired runner still active: %s", status)
	}
	if err := runner.Start(context.Background(), tmpDir); err == nil {
		t.Fatal("expected retired runner to reject a new start")
	}
}

// seedServerWithProject 创建带有一个项目的 Server 用于测试。
func seedServerWithProject(t *testing.T) (*Server, string) {
	t.Helper()
	rootPath := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	config := Config{
		DatabasePath:   dbPath,
		AllowedRoot:    rootPath,
		ClaudePath:     "echo",
		PermissionMode: "acceptEdits",
		ControlURL:     "http://127.0.0.1:8080",
		// 夹具不探测真实 WSL，理由见 newTestServerWithWSLProbe。
		DisableWSLProbe: true,
	}
	ctx := context.Background()
	server, err := NewWithRunner(ctx, config, runnerFunc(func(ctx context.Context, req AgentRunRequest, sink AgentRunSink) error {
		sink.Event("result", json.RawMessage(`{"status":"completed"}`))
		return nil
	}))
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { server.Close() })

	projectPath := filepath.Join(rootPath, "test-project")
	os.MkdirAll(filepath.Join(projectPath, ".git"), 0755)
	req := httptest.NewRequest(http.MethodPost, "/api/projects", jsonBody(t, map[string]any{"path": projectPath, "name": "test-project", "runner": server.localRunnerID()}))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	server.routes().ServeHTTP(resp, req)
	if resp.Code != http.StatusCreated && resp.Code != http.StatusOK {
		t.Fatalf("create project: %d body=%s", resp.Code, resp.Body.String())
	}
	var project Project
	json.NewDecoder(resp.Body).Decode(&project)
	return server, project.ID
}

func TestRunConfigCRUD(t *testing.T) {
	server, projectID := seedServerWithProject(t)

	// 初始状态：无配置
	resp := httptest.NewRecorder()
	server.routes().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/run/config", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("get config: %d", resp.Code)
	}

	// 保存配置
	body := bytes.NewBufferString(`{"workDir":"","command":"npm run dev","envVars":{"PORT":"3000"}}`)
	resp = httptest.NewRecorder()
	server.routes().ServeHTTP(resp, httptest.NewRequest(http.MethodPut, "/api/projects/"+projectID+"/run/config", body))
	if resp.Code != http.StatusOK {
		t.Fatalf("put config: %d body=%s", resp.Code, resp.Body.String())
	}

	// 验证已保存
	resp = httptest.NewRecorder()
	server.routes().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/run/config", nil))
	var cfg RunConfig
	if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	if cfg.Command != "npm run dev" {
		t.Fatalf("expected npm run dev, got %q", cfg.Command)
	}
	if cfg.EnvVars["PORT"] != "3000" {
		t.Fatalf("expected PORT=3000, got %v", cfg.EnvVars)
	}
}

func TestRunConfigRejectsInvalidEnvironmentVariables(t *testing.T) {
	server, projectID := seedServerWithProject(t)
	for name, body := range map[string]string{
		"empty key":     `{"workDir":"","command":"npm run dev","envVars":{"":"3000"}}`,
		"equals in key": `{"workDir":"","command":"npm run dev","envVars":{"PORT=DEV":"3000"}}`,
		"NUL in value":  `{"workDir":"","command":"npm run dev","envVars":{"PORT":"3000\u0000"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/projects/"+projectID+"/run/config", bytes.NewBufferString(body)))
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestRunConfigRejectsEscapingWorkDir(t *testing.T) {
	server, projectID := seedServerWithProject(t)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/projects/"+projectID+"/run/config", bytes.NewBufferString(`{"workDir":"../../outside","command":"npm run dev","envVars":{}}`)))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestConversationSessionManagerReapsExpiredIdleSession(t *testing.T) {
	server := newTestServer(t)
	now := time.Date(2026, time.August, 21, 10, 0, 0, 0, time.UTC)
	server.config.ConversationSessionIdleTTL = time.Minute
	server.sessionManager.now = func() time.Time { return now }
	session := newIdleAgentSession()
	managed := &activeAgentSession{agent: session, runnerID: "runner", lastUsedAt: now.Add(-time.Minute)}
	server.mu.Lock()
	server.sessions["expired"] = managed
	server.mu.Unlock()
	go server.watchStreamingSession("expired", managed)

	server.sessionManager.reapExpired()
	select {
	case <-session.Done():
	case <-time.After(time.Second):
		t.Fatal("expired idle session was not stopped")
	}
	waitForManagedSessionRemoval(t, server, "expired")
}

// 会话被要求停止后进程迟迟不退出时（历史上 Windows 端 taskkill 被 3 秒上限掐断
// 就是这样），会话不能因此永久停在 stopping——否则这条会话每条新消息都只换来
// "会话正在停止，请稍后再试。"，只有重启控制服务才能恢复。
func TestWatchStreamingSessionReleasesSessionWhoseProcessNeverExits(t *testing.T) {
	server := newTestServer(t)
	server.config.ConversationSessionExitGrace = 40 * time.Millisecond
	// 这个 session 的 Done 只由 close(release) 关闭，Stop() 不会自己退出进程。
	session := newDelayedDoneAgentSession()
	managed := &activeAgentSession{agent: session, runnerID: "runner", runIDs: map[string]struct{}{}}
	server.mu.Lock()
	server.sessions["stuck"] = managed
	managed.markStopping()
	server.mu.Unlock()
	go server.watchStreamingSession("stuck", managed)

	waitForManagedSessionRemoval(t, server, "stuck")

	select {
	case <-session.Done():
		t.Fatal("session exited on its own; the test did not exercise the stuck path")
	default:
	}
	// 会话必须能重新接受新消息，而不是继续返回 conversation is stopping。
	server.streamMu.Lock()
	err := server.sessionManager.ensureCapacity("stuck", "runner")
	server.streamMu.Unlock()
	if err != nil {
		t.Fatalf("conversation stayed unavailable after the exit grace: %v", err)
	}
}

// 历史对话必须能继续对话：旧会话（闲置被回收、或进程卡着不退）被释放之后，
// 这条对话再发消息应当被接受，并按既有 session id 起新一轮，而不是永久 409。
func TestConversationAcceptsNewTurnsAfterStuckSessionIsReleased(t *testing.T) {
	server, _, conversationID := seedTaskConversation(t)
	server.config.ConversationSessionExitGrace = 40 * time.Millisecond
	// Done 永不关闭：模拟一个杀不掉的旧进程（历史上 taskkill 被超时掐断就是这样）。
	stuck := newDelayedDoneAgentSession()
	server.runner = blockingStreamingRunner{session: stuck}
	server.wslRunner = server.runner

	server.mu.Lock()
	managed := &activeAgentSession{agent: stuck, runnerID: "wsl-local", runIDs: map[string]struct{}{}}
	server.sessions[conversationID] = managed
	managed.markStopping()
	server.mu.Unlock()

	// 还在停止中就先拒绝：绝不能把新一轮挂到正在退出的旧进程上。
	// 先验证准入，再启动宽限期回收，避免较慢的共享目录准入检查跨过 40ms
	// 使 watcher 提前移除会话，导致这里实际测成了“回收后发送”。
	stopping := httptest.NewRecorder()
	server.routes().ServeHTTP(stopping, httptest.NewRequest(http.MethodPost, "/api/conversations/"+conversationID+"/messages", bytes.NewBufferString(`{"content":"继续"}`)))
	if stopping.Code != http.StatusConflict {
		t.Fatalf("send while stopping status=%d body=%s, want 409", stopping.Code, stopping.Body.String())
	}

	// 兜底释放之后必须能继续对话。
	go server.watchStreamingSession(conversationID, managed)
	waitForManagedSessionRemoval(t, server, conversationID)
	resumed := httptest.NewRecorder()
	server.routes().ServeHTTP(resumed, httptest.NewRequest(http.MethodPost, "/api/conversations/"+conversationID+"/messages", bytes.NewBufferString(`{"content":"继续"}`)))
	if resumed.Code != http.StatusAccepted {
		t.Fatalf("send after release status=%d body=%s, want 202", resumed.Code, resumed.Body.String())
	}
}

// 停止时刻缺失（例如绕过 markStopping 直接置位 stopping）也必须能自愈，
// 不能因为 stoppingSince 是零值就退化成"无限期等待"。
func TestWatchStreamingSessionReleasesStoppingSessionWithoutTimestamp(t *testing.T) {
	server := newTestServer(t)
	server.config.ConversationSessionExitGrace = 40 * time.Millisecond
	session := newDelayedDoneAgentSession()
	managed := &activeAgentSession{agent: session, runnerID: "runner", stopping: true}
	server.mu.Lock()
	server.sessions["untimed"] = managed
	server.mu.Unlock()
	go server.watchStreamingSession("untimed", managed)

	waitForManagedSessionRemoval(t, server, "untimed")
}

// 宽限期只约束"已被要求停止"的会话：正常运行的进程等多久都不该被释放，
// 否则长跑任务会在运行中被拆掉会话。
func TestWatchStreamingSessionKeepsRunningSessionBeyondExitGrace(t *testing.T) {
	server := newTestServer(t)
	server.config.ConversationSessionExitGrace = 40 * time.Millisecond
	session := newDelayedDoneAgentSession()
	managed := &activeAgentSession{agent: session, runnerID: "runner", activeRunID: "run", runIDs: map[string]struct{}{"run": {}}}
	server.mu.Lock()
	server.sessions["busy"] = managed
	server.mu.Unlock()
	go server.watchStreamingSession("busy", managed)

	time.Sleep(200 * time.Millisecond)

	server.mu.Lock()
	exists := server.sessions["busy"] == managed
	server.mu.Unlock()
	if !exists {
		t.Fatal("running session was released although it was never asked to stop")
	}
	// 收尾：只有 Stop() 之后 Done 才会随 release 关闭。
	session.Stop()
	close(session.release)
	waitForManagedSessionRemoval(t, server, "busy")
}

func TestConversationSessionExitGraceUsesDefaultUnlessConfigured(t *testing.T) {
	server := newTestServer(t)
	if got := server.sessionManager.exitGrace(); got != defaultConversationSessionExitGrace {
		t.Fatalf("exitGrace=%s, want default %s", got, defaultConversationSessionExitGrace)
	}
	server.config.ConversationSessionExitGrace = time.Minute
	if got := server.sessionManager.exitGrace(); got != time.Minute {
		t.Fatalf("exitGrace=%s, want configured 1m", got)
	}
}

func TestConversationSessionManagerKeepsRunningAndApprovedSessions(t *testing.T) {
	server := newTestServer(t)
	now := time.Date(2026, time.August, 21, 10, 0, 0, 0, time.UTC)
	server.config.ConversationSessionIdleTTL = time.Minute
	server.sessionManager.now = func() time.Time { return now }
	running := newIdleAgentSession()
	approved := newIdleAgentSession()
	server.mu.Lock()
	server.sessions["running"] = &activeAgentSession{agent: running, runnerID: "runner", activeRunID: "run", runIDs: map[string]struct{}{"run": {}}, lastUsedAt: now.Add(-time.Hour)}
	server.sessions["approved"] = &activeAgentSession{agent: approved, runnerID: "runner", lastUsedAt: now.Add(-time.Hour)}
	server.approvals["approval"] = &approvalWaiter{conversationID: "approved", runID: "approval-run", decision: make(chan string, 1)}
	server.mu.Unlock()

	server.sessionManager.reapExpired()
	for name, session := range map[string]*idleAgentSession{"running": running, "approved": approved} {
		select {
		case <-session.Done():
			t.Fatalf("%s session was reclaimed while ineligible", name)
		default:
		}
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.sessions["running"] == nil || server.sessions["approved"] == nil {
		t.Fatal("ineligible session was removed")
	}
}

func TestConversationSessionManagerEvictsOldestIdleSessionForCapacity(t *testing.T) {
	server := newTestServer(t)
	now := time.Date(2026, time.August, 21, 10, 0, 0, 0, time.UTC)
	server.config.ConversationSessionsPerRunner = 2
	server.sessionManager.now = func() time.Time { return now }
	oldest := newDelayedDoneAgentSession()
	newer := newIdleAgentSession()
	oldManaged := &activeAgentSession{agent: oldest, runnerID: "runner", lastUsedAt: now.Add(-2 * time.Hour)}
	newManaged := &activeAgentSession{agent: newer, runnerID: "runner", lastUsedAt: now.Add(-time.Hour)}
	server.mu.Lock()
	server.sessions["oldest"] = oldManaged
	server.sessions["newer"] = newManaged
	server.mu.Unlock()
	go server.watchStreamingSession("oldest", oldManaged)
	go server.watchStreamingSession("newer", newManaged)

	server.streamMu.Lock()
	err := server.sessionManager.ensureCapacity("next", "runner")
	server.streamMu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "being reclaimed") {
		t.Fatalf("capacity result=%v, want reclaiming conflict", err)
	}
	select {
	case <-oldest.stopped:
	case <-time.After(time.Second):
		t.Fatal("oldest idle session was not evicted")
	}
	select {
	case <-newer.Done():
		t.Fatal("newer idle session was evicted instead of the LRU session")
	default:
	}

	// Until Done has removed the stopping entry, capacity is still occupied and
	// a new turn cannot attach to that process.
	server.streamMu.Lock()
	err = server.sessionManager.ensureCapacity("next", "runner")
	server.streamMu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "capacity is full") {
		t.Fatalf("capacity while old session is stopping=%v, want full conflict", err)
	}
	close(oldest.release)
	waitForManagedSessionRemoval(t, server, "oldest")
	server.streamMu.Lock()
	err = server.sessionManager.ensureCapacity("next", "runner")
	server.streamMu.Unlock()
	if err != nil {
		t.Fatalf("capacity remained unavailable after watcher cleanup: %v", err)
	}

	newer.Stop()
	waitForManagedSessionRemoval(t, server, "newer")
}

func TestRecreatedStreamingSessionResumesPersistedNativeSession(t *testing.T) {
	server := newTestServer(t)
	oldSession := newIdleAgentSession()
	oldManaged := &activeAgentSession{agent: oldSession, runnerID: "runner", agentID: "claude-code"}
	server.mu.Lock()
	server.sessions["conversation"] = oldManaged
	server.mu.Unlock()
	go server.watchStreamingSession("conversation", oldManaged)
	oldSession.Stop()
	waitForManagedSessionRemoval(t, server, "conversation")

	newSession := newIdleAgentSession()
	runner := &recordingStreamingRunner{sessions: []AgentSession{newSession}}
	conversation := Conversation{
		ID:               "conversation",
		AgentID:          "claude-code",
		AgentSessionID:   "persisted-native-session",
		AgentRuntimeID:   "runner",
		AgentInitialized: true,
		ExecutionPolicy:  "approval_required",
	}
	server.mu.Lock()
	server.streamingSetups["resume-run"] = &streamingSetup{}
	server.mu.Unlock()
	started, err := server.streamingSession(context.Background(), runner, "resume-run", conversation, nil, server.localRunnerID(), t.TempDir())
	if err != nil {
		t.Fatalf("start replacement session: %v", err)
	}
	if started != newSession {
		t.Fatal("replacement streaming session did not use the new native process")
	}
	starts := runner.starts()
	if len(starts) != 1 || !starts[0].Resume || starts[0].SessionID != "persisted-native-session" {
		t.Fatalf("replacement start did not resume persisted session: %#v", starts)
	}
	newSession.Stop()
	waitForManagedSessionRemoval(t, server, "conversation")
}

func TestSessionConfigurationChangeRetiresOnlyIdleNativeSession(t *testing.T) {
	server := newTestServer(t)
	oldConfig := conversationSessionConfig{runnerID: "runner", agentID: "claude-code", projectPath: "C:/old-workspace", permissionMode: "approval_required", profileRevisionID: "profile-old"}
	newConfig := oldConfig
	newConfig.projectPath = "C:/new-workspace"
	newConfig.profileRevisionID = "profile-new"
	session := newDelayedDoneAgentSession()
	managed := &activeAgentSession{agent: session, runnerID: "runner", agentID: "claude-code", config: oldConfig, configSet: true, lastUsedAt: time.Now().UTC()}
	server.mu.Lock()
	server.sessions["conversation"] = managed
	server.mu.Unlock()
	go server.watchStreamingSession("conversation", managed)

	server.streamMu.Lock()
	err := server.sessionManager.ensureConfiguration("conversation", newConfig)
	server.streamMu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "configuration change") {
		t.Fatalf("configuration change result=%v", err)
	}
	select {
	case <-session.stopped:
	case <-time.After(time.Second):
		t.Fatal("idle session was not stopped for its changed launch configuration")
	}

	server.streamMu.Lock()
	err = server.sessionManager.ensureConfiguration("conversation", newConfig)
	server.streamMu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "stopping") {
		t.Fatalf("configuration change during shutdown=%v, want stopping conflict", err)
	}
	close(session.release)
	waitForManagedSessionRemoval(t, server, "conversation")
	server.streamMu.Lock()
	err = server.sessionManager.ensureConfiguration("conversation", newConfig)
	server.streamMu.Unlock()
	if err != nil {
		t.Fatalf("configuration remained blocked after native session exit: %v", err)
	}
}

func TestPermissionModeWaitsForIdleNativeSessionToExit(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'runner','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,execution_policy,status,permission_mode,claude_initialized,agent_initialized,is_current,created_at) values ('conversation','project','session','claude-code','session','runner','approval_required','idle','approval_required',0,0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	session := newIdleAgentSession()
	managed := &activeAgentSession{agent: session, runnerID: "runner", lastUsedAt: now}
	server.mu.Lock()
	server.sessions["conversation"] = managed
	server.mu.Unlock()
	go server.watchStreamingSession("conversation", managed)

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/permission-mode", bytes.NewBufferString(`{"permissionMode":"full_control"}`)))
	if response.Code != http.StatusConflict {
		t.Fatalf("initial permission update status=%d body=%s", response.Code, response.Body.String())
	}
	select {
	case <-session.Done():
	case <-time.After(time.Second):
		t.Fatal("permission change did not stop the idle native session")
	}
	var permissionMode string
	if err := server.db.QueryRow(`select permission_mode from conversations where id='conversation'`).Scan(&permissionMode); err != nil {
		t.Fatalf("read unchanged permission mode: %v", err)
	}
	if permissionMode != "approval_required" {
		t.Fatalf("permission mode changed before native session exit: %q", permissionMode)
	}
	waitForManagedSessionRemoval(t, server, "conversation")

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/conversation/permission-mode", bytes.NewBufferString(`{"permissionMode":"full_control"}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("retry permission update status=%d body=%s", response.Code, response.Body.String())
	}
	if err := server.db.QueryRow(`select permission_mode from conversations where id='conversation'`).Scan(&permissionMode); err != nil {
		t.Fatalf("read updated permission mode: %v", err)
	}
	if permissionMode != "full_control" {
		t.Fatalf("permission mode=%q, want full_control", permissionMode)
	}
}

func TestStreamingTimeoutMarksSessionStopping(t *testing.T) {
	server := newTestServer(t)
	session := newQueuedAgentSession()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,claude_initialized,is_current,created_at) values ('conversation','project','session','running','full_control',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('run','conversation','running',?)`, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	server.mu.Lock()
	server.sessions["conversation"] = &activeAgentSession{agent: session, activeRunID: "run"}
	server.mu.Unlock()

	server.finishStreamingRun("run", "conversation", &claudeTurnStallError{})

	server.mu.Lock()
	managed := server.sessions["conversation"]
	server.mu.Unlock()
	if managed == nil || !managed.stopping {
		t.Fatal("timed-out streaming session remained reusable")
	}
	if managed.activeRunID != "" {
		t.Fatalf("active run id = %q, want empty", managed.activeRunID)
	}
	var status string
	if err := server.db.QueryRow(`select status from runs where id='run'`).Scan(&status); err != nil {
		t.Fatalf("read run status: %v", err)
	}
	if status != "failed" {
		t.Fatalf("run status = %q, want failed", status)
	}
}

func TestProjectRunEndpointsRejectMissingProject(t *testing.T) {
	server := newTestServer(t)
	for _, test := range []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodGet, path: "/api/projects/missing/run/config"},
		{method: http.MethodPut, path: "/api/projects/missing/run/config", body: `{"command":"echo test"}`},
		{method: http.MethodGet, path: "/api/projects/missing/run/status"},
		{method: http.MethodPost, path: "/api/projects/missing/run/stop"},
	} {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(test.method, test.path, strings.NewReader(test.body)))
		if response.Code != http.StatusNotFound {
			t.Fatalf("%s %s: expected 404, got %d body=%s", test.method, test.path, response.Code, response.Body.String())
		}
	}
}

func TestStartStopStatusAPI(t *testing.T) {
	server, projectID := seedServerWithProject(t)

	// 先保存配置
	cfgBody := jsonBody(t, map[string]any{"workDir": "", "command": longRunningProjectCommandForTest("echo hello"), "envVars": map[string]string{}})
	resp := httptest.NewRecorder()
	server.routes().ServeHTTP(resp, httptest.NewRequest(http.MethodPut, "/api/projects/"+projectID+"/run/config", cfgBody))
	if resp.Code != http.StatusOK {
		t.Fatalf("put config: %d", resp.Code)
	}

	// 启动
	resp = httptest.NewRecorder()
	server.routes().ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/run/start", nil))
	if resp.Code != http.StatusAccepted {
		t.Fatalf("start: %d body=%s", resp.Code, resp.Body.String())
	}

	time.Sleep(300 * time.Millisecond)

	// 查询状态
	resp = httptest.NewRecorder()
	server.routes().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/run/status", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("status: %d", resp.Code)
	}
	var st RunStatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st.Status != RunStatusRunning {
		t.Fatalf("expected running, got %s", st.Status)
	}

	// 停止
	resp = httptest.NewRecorder()
	server.routes().ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/run/stop", nil))
	if resp.Code != http.StatusAccepted {
		t.Fatalf("stop: %d body=%s", resp.Code, resp.Body.String())
	}

	time.Sleep(300 * time.Millisecond)

	// 查询状态
	resp = httptest.NewRecorder()
	server.routes().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/run/status", nil))
	json.NewDecoder(resp.Body).Decode(&st)
	if st.Status != RunStatusStopped {
		t.Fatalf("expected stopped after manual stop, got %s", st.Status)
	}
}

func TestProjectRunStatusUsesNullForUnavailableLifecycleFields(t *testing.T) {
	server, projectID := seedServerWithProject(t)
	handler := server.routes()

	initial := httptest.NewRecorder()
	handler.ServeHTTP(initial, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/run/status", nil))
	var initialStatus map[string]any
	if err := json.NewDecoder(initial.Body).Decode(&initialStatus); err != nil {
		t.Fatalf("decode initial status: %v", err)
	}
	for _, field := range []string{"startedAt", "pid", "exitCode"} {
		if initialStatus[field] != nil {
			t.Fatalf("initial %s=%v, want null", field, initialStatus[field])
		}
	}

	config := jsonBody(t, map[string]any{"workDir": "", "command": longRunningProjectCommandForTest(""), "envVars": map[string]string{}})
	saved := httptest.NewRecorder()
	handler.ServeHTTP(saved, httptest.NewRequest(http.MethodPut, "/api/projects/"+projectID+"/run/config", config))
	if saved.Code != http.StatusOK {
		t.Fatalf("save config: %d body=%s", saved.Code, saved.Body.String())
	}
	started := httptest.NewRecorder()
	handler.ServeHTTP(started, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/run/start", nil))
	if started.Code != http.StatusAccepted {
		t.Fatalf("start: %d body=%s", started.Code, started.Body.String())
	}

	status := httptest.NewRecorder()
	handler.ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/run/status", nil))
	var running RunStatusResponse
	if err := json.NewDecoder(status.Body).Decode(&running); err != nil {
		t.Fatalf("decode running status: %v", err)
	}
	if running.StartedAt == nil || running.PID == nil || running.ExitCode != nil {
		t.Fatalf("running status=%#v, want startedAt and pid only", running)
	}

	stopped := httptest.NewRecorder()
	handler.ServeHTTP(stopped, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/run/stop", nil))
	if stopped.Code != http.StatusAccepted {
		t.Fatalf("stop: %d body=%s", stopped.Code, stopped.Body.String())
	}
	final := httptest.NewRecorder()
	handler.ServeHTTP(final, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/run/status", nil))
	var finished RunStatusResponse
	if err := json.NewDecoder(final.Body).Decode(&finished); err != nil {
		t.Fatalf("decode finished status: %v", err)
	}
	if finished.StartedAt == nil || finished.PID != nil || finished.ExitCode == nil {
		t.Fatalf("finished status=%#v, want startedAt and exitCode only", finished)
	}
}

func TestClearProjectRunLogsAcknowledgesFailedRun(t *testing.T) {
	server := newTestServer(t)
	projectID := "failed-project"
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,?,?,?,?)`, projectID, "failed-project", t.TempDir(), "wsl-local", "main", 1, time.Now().UTC()); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	runner := newProjectRunner(projectID, "", "", nil, func(LogEntry) {})
	runner.emitLog(LogEntry{Timestamp: time.Now(), Stream: "stderr", Text: "command failed"})
	runner.mu.Lock()
	runner.status = RunStatusFailed
	runner.startedAt = time.Now()
	runner.exitCode = 1
	runner.hasExitCode = true
	runner.mu.Unlock()
	server.runManagersMu.Lock()
	server.runManagers[projectID] = runner
	server.runManagersMu.Unlock()

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/run/logs/clear", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("clear logs: %d body=%s", response.Code, response.Body.String())
	}
	var status RunStatusResponse
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		t.Fatalf("decode clear response: %v", err)
	}
	if status.Status != RunStatusStopped || len(status.RecentLogs) != 0 {
		t.Fatalf("clear response = %+v, want stopped with no logs", status)
	}
	if status.StartedAt != nil || status.PID != nil || status.ExitCode != nil {
		t.Fatalf("clear response retained terminal fields: %+v", status)
	}
}

func TestDeleteProjectStopsManagedProcess(t *testing.T) {
	server, projectID := seedServerWithProject(t)
	config := jsonBody(t, map[string]any{"workDir": "", "command": longRunningProjectCommandForTest(""), "envVars": map[string]string{}})
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/projects/"+projectID+"/run/config", config))
	if response.Code != http.StatusOK {
		t.Fatalf("save run config: %d body=%s", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/run/start", nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("start project process: %d body=%s", response.Code, response.Body.String())
	}
	server.runManagersMu.RLock()
	runner := server.runManagers[projectID]
	server.runManagersMu.RUnlock()
	if runner == nil {
		t.Fatal("project runner was not registered")
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/projects/"+projectID, nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete project: %d body=%s", response.Code, response.Body.String())
	}
	// Project deletion returns immediately (204); the managed process is retired
	// in the background, so wait for it to settle within a bounded window.
	deadline := time.Now().Add(10 * time.Second)
	for {
		status := runner.StatusSnapshot().Status
		if status == RunStatusStopped || status == RunStatusFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("project process still active after deletion: %s", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	server.runManagersMu.RLock()
	_, remains := server.runManagers[projectID]
	server.runManagersMu.RUnlock()
	if remains {
		t.Fatal("deleted project still has a registered runner")
	}
}

func TestProjectRunManagerRejectsDeletedProject(t *testing.T) {
	server, projectID := seedServerWithProject(t)
	if _, err := server.db.Exec(`delete from projects where id=?`, projectID); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	if _, err := server.projectRunManagerForExistingProject(context.Background(), projectID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected deleted project to be rejected, got %v", err)
	}
	server.runManagersMu.RLock()
	_, registered := server.runManagers[projectID]
	server.runManagersMu.RUnlock()
	if registered {
		t.Fatal("deleted project created a run manager")
	}
}

func TestListProjectsKeepsRemotePresentation(t *testing.T) {
	server := newTestServer(t)
	server.runnerRegistry.register("ssh-remote", runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil }), RunnerMeta{ID: "ssh-remote", Name: "build-host", Environment: "remote-linux"})
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('remote-project','remote-project','/srv/apps/api','ssh-remote','main',1,?)`, now); err != nil {
		t.Fatalf("insert remote project: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list projects: %d body=%s", response.Code, response.Body.String())
	}
	var projects []Project
	if err := json.NewDecoder(response.Body).Decode(&projects); err != nil {
		t.Fatalf("decode projects: %v", err)
	}
	if len(projects) != 1 || projects[0].PathDisplay != "build-host:/srv/apps/api" || projects[0].FullPath != "build-host:/srv/apps/api" || projects[0].Environment != "remote-linux" {
		t.Fatalf("unexpected remote project presentation: %#v", projects)
	}
}

func TestListProjectsExposesFullPathForLocalProjects(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('local-project','local-project','/home/dev/apps/my-service','wsl-local','main',1,?)`, now); err != nil {
		t.Fatalf("insert local project: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list projects: %d body=%s", response.Code, response.Body.String())
	}
	var projects []Project
	if err := json.NewDecoder(response.Body).Decode(&projects); err != nil {
		t.Fatalf("decode projects: %v", err)
	}
	if len(projects) != 1 {
		t.Fatalf("expected 1 project, got %#v", projects)
	}
	// 卡片正文展示简短目录名，FullPath 提供完整路径供悬停/查看
	if projects[0].PathDisplay != "my-service" || projects[0].FullPath != "/home/dev/apps/my-service" {
		t.Fatalf("unexpected local project presentation: %#v", projects[0])
	}
}

func TestProjectsAllowSamePathOnDifferentRunners(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('local','local','/srv/shared/app','wsl-local','main',1,?)`, now); err != nil {
		t.Fatalf("insert local project: %v", err)
	}
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('remote','remote','/srv/shared/app','ssh-remote','main',1,?)`, now); err != nil {
		t.Fatalf("insert same path on remote runner: %v", err)
	}
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('duplicate','duplicate','/srv/shared/app','ssh-remote','main',1,?)`, now); err == nil {
		t.Fatal("expected duplicate path on the same runner to be rejected")
	}
}

func TestCreateProjectDuplicateUsesSameRunner(t *testing.T) {
	server, projectID := seedServerWithProject(t)
	var path string
	if err := server.db.QueryRow(`select path from projects where id=?`, projectID).Scan(&path); err != nil {
		t.Fatalf("read project path: %v", err)
	}
	if _, err := server.db.Exec(`delete from projects where id=?`, projectID); err != nil {
		t.Fatalf("remove seeded project: %v", err)
	}
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('remote-first','remote',?,'ssh-remote','main',1,?)`, path, time.Now().UTC()); err != nil {
		t.Fatalf("insert remote project: %v", err)
	}

	body := fmt.Sprintf(`{"path":%q,"name":"local","runner":%q}`, path, server.localRunnerID())
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects", bytes.NewBufferString(body)))
	if response.Code != http.StatusCreated {
		t.Fatalf("create local project: %d body=%s", response.Code, response.Body.String())
	}
	var local Project
	if err := json.NewDecoder(response.Body).Decode(&local); err != nil {
		t.Fatalf("decode local project: %v", err)
	}

	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects", bytes.NewBufferString(body)))
	if response.Code != http.StatusOK {
		t.Fatalf("repeat local project: %d body=%s", response.Code, response.Body.String())
	}
	var existing Project
	if err := json.NewDecoder(response.Body).Decode(&existing); err != nil {
		t.Fatalf("decode existing project: %v", err)
	}
	if existing.ID != local.ID || existing.Runner != server.localRunnerID() {
		t.Fatalf("expected existing local project, got %#v", existing)
	}
}

func TestProjectGitCreateAndSwitchBranch(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	if summary.Head.Branch != "main" {
		t.Fatalf("expected main branch, got %s", summary.Head.Branch)
	}

	create := httptest.NewRecorder()
	server.routes().ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/branches", bytes.NewBufferString(`{"name":"feature","startPoint":"main"}`)))
	if create.Code != http.StatusAccepted {
		t.Fatalf("create branch status=%d body=%s", create.Code, create.Body.String())
	}

	branches := httptest.NewRecorder()
	server.routes().ServeHTTP(branches, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/branches", nil))
	if branches.Code != http.StatusOK {
		t.Fatalf("list branches status=%d body=%s", branches.Code, branches.Body.String())
	}
	var branchList []GitBranch
	if err := json.Unmarshal(branches.Body.Bytes(), &branchList); err != nil {
		t.Fatalf("decode branches: %v", err)
	}
	hasFeature := false
	for _, b := range branchList {
		if b.Name == "feature" {
			hasFeature = true
			break
		}
	}
	if !hasFeature {
		t.Fatalf("feature branch not found in %#v", branchList)
	}

	afterSummary := gitSummaryForTest(t, server, "git-project")
	if afterSummary.Head.Branch != "main" {
		t.Fatalf("expected still on main branch after create, got %s", afterSummary.Head.Branch)
	}
}

func TestProjectGitSwitchBranchAllowsNonConflictingDirtyWorktree(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	runGitForTest(t, repo, "switch", "-c", "other-branch")
	runGitForTest(t, repo, "switch", "main")
	writeGitTestFile(t, repo, "readme.txt", "two\n")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")
	if summary.Worktree.Modified == 0 {
		t.Fatal("expected dirty worktree for this test")
	}

	switchResp := httptest.NewRecorder()
	server.routes().ServeHTTP(switchResp, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/switch", bytes.NewBufferString(`{"branch":"other-branch","stateToken":"`+summary.StateToken+`"}`)))
	if switchResp.Code != http.StatusAccepted {
		t.Fatalf("expected Git to allow non-conflicting dirty worktree, got status=%d body=%s", switchResp.Code, switchResp.Body.String())
	}
	afterSummary := gitSummaryForTest(t, server, "git-project")
	if afterSummary.Head.Branch != "other-branch" {
		t.Fatalf("expected other-branch after switch, got %s", afterSummary.Head.Branch)
	}
	if afterSummary.Worktree.Modified == 0 {
		t.Fatal("expected local modification to remain after non-conflicting switch")
	}
}

func TestProjectGitSwitchBranchSucceedsOnCleanWorktree(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	runGitForTest(t, repo, "switch", "-c", "feature")
	writeGitTestFile(t, repo, "feature.txt", "new\n")
	runGitForTest(t, repo, "add", "feature.txt")
	runGitForTest(t, repo, "commit", "-m", "feature commit")
	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")

	switchResp := httptest.NewRecorder()
	server.routes().ServeHTTP(switchResp, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/switch", bytes.NewBufferString(`{"branch":"main","stateToken":"`+summary.StateToken+`"}`)))
	if switchResp.Code != http.StatusAccepted {
		t.Fatalf("clean switch status=%d body=%s", switchResp.Code, switchResp.Body.String())
	}

	afterSummary := gitSummaryForTest(t, server, "git-project")
	if afterSummary.Head.Branch != "main" {
		t.Fatalf("expected main after switch, got %s", afterSummary.Head.Branch)
	}
}

func TestProjectGitFetchAndPush(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")

	upstream := t.TempDir()
	runGitForTest(t, upstream, "init", "--bare", "-b", "main")
	runGitForTest(t, repo, "remote", "add", "origin", upstream)

	seedGitProjectForTest(t, server, "git-project", repo)

	summary := gitSummaryForTest(t, server, "git-project")

	fetchResp := httptest.NewRecorder()
	server.routes().ServeHTTP(fetchResp, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/fetch", bytes.NewBufferString(`{"remote":"origin","stateToken":"`+summary.StateToken+`"}`)))
	if fetchResp.Code != http.StatusAccepted {
		t.Fatalf("fetch status=%d body=%s", fetchResp.Code, fetchResp.Body.String())
	}

	summary = gitSummaryForTest(t, server, "git-project")

	pushResp := httptest.NewRecorder()
	server.routes().ServeHTTP(pushResp, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/push", bytes.NewBufferString(`{"remote":"origin","branch":"main","stateToken":"`+summary.StateToken+`"}`)))
	if pushResp.Code != http.StatusAccepted {
		t.Fatalf("push status=%d body=%s", pushResp.Code, pushResp.Body.String())
	}
}

func TestProjectGitPullRecordsOperation(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")

	upstream := t.TempDir()
	runGitForTest(t, upstream, "init", "--bare", "-b", "main")
	runGitForTest(t, repo, "remote", "add", "origin", upstream)
	runGitForTest(t, repo, "push", "origin", "main")

	// Ahead on the upstream: another clone adds a commit and pushes it.
	otherRepo := t.TempDir()
	runGitForTest(t, otherRepo, "clone", upstream, ".")
	runGitForTest(t, otherRepo, "config", "user.name", "Auto Test")
	runGitForTest(t, otherRepo, "config", "user.email", "auto@example.test")
	writeGitTestFile(t, otherRepo, "other.txt", "from other\n")
	runGitForTest(t, otherRepo, "add", "other.txt")
	runGitForTest(t, otherRepo, "commit", "-m", "commit from other")
	runGitForTest(t, otherRepo, "push", "origin", "main")

	seedGitProjectForTest(t, server, "git-project", repo)
	summary := gitSummaryForTest(t, server, "git-project")

	pullResp := httptest.NewRecorder()
	server.routes().ServeHTTP(pullResp, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/pull", bytes.NewBufferString(`{"remote":"origin","branch":"main","stateToken":"`+summary.StateToken+`"}`)))
	if pullResp.Code != http.StatusAccepted {
		t.Fatalf("pull status=%d body=%s", pullResp.Code, pullResp.Body.String())
	}

	// pull 操作类型经变更记录持久化（真实快进验证需 HTTP/SSH 远端，file:// 传输被安全策略禁用）。
	operations, err := server.listGitOperations(context.Background(), "git-project", 1)
	if err != nil || len(operations) != 1 || operations[0].Type != "pull" {
		t.Fatalf("operations=%#v err=%v", operations, err)
	}
}

func TestProjectGitPushRejectsNonFastForward(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")

	upstream := t.TempDir()
	runGitForTest(t, upstream, "init", "--bare", "-b", "main")
	runGitForTest(t, repo, "remote", "add", "origin", upstream)
	runGitForTest(t, repo, "push", "origin", "main")

	otherRepo := t.TempDir()
	runGitForTest(t, otherRepo, "clone", upstream, ".")
	writeGitTestFile(t, otherRepo, "other.txt", "from other\n")
	runGitForTest(t, otherRepo, "add", "other.txt")
	runGitForTest(t, otherRepo, "commit", "-m", "commit from other")
	runGitForTest(t, otherRepo, "push", "origin", "main")

	writeGitTestFile(t, repo, "readme.txt", "two\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "conflicting commit")

	seedGitProjectForTest(t, server, "git-project", repo)
	summary := gitSummaryForTest(t, server, "git-project")

	pushResp := httptest.NewRecorder()
	server.routes().ServeHTTP(pushResp, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/push", bytes.NewBufferString(`{"remote":"origin","branch":"main","stateToken":"`+summary.StateToken+`"}`)))
	if pushResp.Code != http.StatusAccepted {
		t.Fatalf("push response status=%d body=%s", pushResp.Code, pushResp.Body.String())
	}
	var pushResult gitOperationResult
	if err := json.Unmarshal(pushResp.Body.Bytes(), &pushResult); err != nil {
		t.Fatalf("decode push result: %v", err)
	}
	if pushResult.Status != "failed" {
		t.Fatalf("expected push rejection, got status=%s", pushResult.Status)
	}
}

func TestProjectGitCreateBranchValidatesName(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "one\n")
	runGitForTest(t, repo, "add", "readme.txt")
	runGitForTest(t, repo, "commit", "-m", "initial commit")
	seedGitProjectForTest(t, server, "git-project", repo)

	for _, name := range []string{"", "bad/name~", "-bad"} {
		create := httptest.NewRecorder()
		server.routes().ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/projects/git-project/git/branches", bytes.NewBufferString(`{"name":"`+name+`"}`)))
		if create.Code != http.StatusBadRequest {
			t.Logf("name=%q status=%d body=%s", name, create.Code, create.Body.String())
		}
	}
}

// codexCapableStubRunner is a test double for an SSH runner that also runs
// Codex on the remote host. It implements both AgentRunner and CodexCapableRunner.
type codexCapableStubRunner struct {
	runnerFunc
	codexReady   bool
	codexVersion string
}

func (r codexCapableStubRunner) CodexReady(context.Context) bool     { return r.codexReady }
func (r codexCapableStubRunner) CodexVersion(context.Context) string { return r.codexVersion }
func (r codexCapableStubRunner) CodexCheckUpdate(context.Context) (bool, string, error) {
	return false, r.codexVersion, nil
}
func (r codexCapableStubRunner) CodexUpdate(context.Context) (string, string, error) {
	return r.codexVersion, r.codexVersion, nil
}

func TestListRunnersReportsCodexOnSSHCodexCapableRunner(t *testing.T) {
	server := newTestServer(t)
	stub := codexCapableStubRunner{
		runnerFunc:   runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil }),
		codexReady:   true,
		codexVersion: "0.146.0",
	}
	server.runnerRegistry.register("ssh-codex", stub, RunnerMeta{ID: "ssh-codex", Name: "tencent-host", Environment: "remote-linux"})

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/runners", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list runners: %d body=%s", response.Code, response.Body.String())
	}
	var raw []map[string]any
	if err := json.NewDecoder(response.Body).Decode(&raw); err != nil {
		t.Fatalf("decode runners: %v", err)
	}
	for _, entry := range raw {
		if entry["id"] != "ssh-codex" {
			continue
		}
		codex, ok := entry["codex"].(map[string]any)
		if !ok || codex["status"] != "ready" {
			t.Fatalf("expected ssh-codex codex ready, got %#v", entry["codex"])
		}
		if codex["version"] != "0.146.0" {
			t.Fatalf("expected codex version 0.146.0, got %v", codex["version"])
		}
		return
	}
	t.Fatal("ssh-codex runner not found in list")
}

// TestListRunnersReportsCodexUnsupportedOnNonCodexRunner 盯住"不支持"与"未安装"的分档。
//
// 原名是 ...ReportsCodexUnavailableOnNonCodexRunner，断言 status == "unavailable"。
// 那是把两件不同的事压成了一档：这个 Runner 是**根本不提供** Codex，而不是
// **提供了但没装**。两者对用户的下一步动作完全不同（换执行环境 vs 去安装），
// 界面文案也必须不同。现在状态码与一直存在的那句 reason（"此 Runner 不支持 Codex"）
// 终于说的是同一件事。前端 ToolStatus 已同步加入 "unsupported"。
func TestListRunnersReportsCodexUnsupportedOnNonCodexRunner(t *testing.T) {
	server := newTestServer(t)
	server.runnerRegistry.register("ssh-plain", runnerFunc(func(context.Context, AgentRunRequest, AgentRunSink) error { return nil }), RunnerMeta{ID: "ssh-plain", Name: "plain-host", Environment: "remote-linux"})

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/runners", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list runners: %d body=%s", response.Code, response.Body.String())
	}
	var raw []map[string]any
	if err := json.NewDecoder(response.Body).Decode(&raw); err != nil {
		t.Fatalf("decode runners: %v", err)
	}
	for _, entry := range raw {
		if entry["id"] != "ssh-plain" {
			continue
		}
		codex, _ := entry["codex"].(map[string]any)
		if codex["status"] != "unsupported" {
			t.Fatalf("expected ssh-plain codex unsupported, got %#v", codex)
		}
		if codex["reason"] != "此 Runner 不支持 Codex" {
			t.Fatalf("expected a reason naming the unsupported runner, got %#v", codex["reason"])
		}
		// 同一次响应里的新字段必须与过渡字段同源。
		agents, _ := entry["agents"].([]any)
		var found bool
		for _, item := range agents {
			agent, _ := item.(map[string]any)
			if agent["id"] == "codex" {
				found = true
				if agent["status"] != codex["status"] {
					t.Fatalf("agents[] 与过渡字段不一致：%#v vs %#v", agent, codex)
				}
			}
		}
		if !found {
			t.Fatal("agents[] 里没有 codex，新增字段没接上")
		}
		return
	}
	t.Fatal("ssh-plain runner not found in list")
}

// TestListProjectInputHistory 验证项目级输入历史跨对话聚合，并压缩连续重复项。
func TestListProjectInputHistory(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	// 两个对话同属一个项目
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('c1','project','00000000-0000-4000-8000-000000000000','idle',1,1,?)`, now); err != nil {
		t.Fatalf("insert conversation c1: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values ('c2','project','00000000-0000-4000-8000-000000000001','idle',1,0,?)`, now); err != nil {
		t.Fatalf("insert conversation c2: %v", err)
	}
	// 依次插入用户消息：a, a, b, a（跨两个对话），连续的 a,a 应压缩为一条
	base := now
	inserts := []struct {
		conversation string
		content      string
	}{
		{"c1", "a"}, {"c1", "a"}, {"c1", "b"},
		{"c2", "b"}, {"c2", "c"},
	}
	for index, item := range inserts {
		at := base.Add(time.Duration(index) * time.Second)
		if _, err := server.db.Exec(`insert into messages (id,conversation_id,role,content,created_at) values (?,?,?,?,?)`, fmt.Sprintf("m%d", index), item.conversation, "user", item.content, at); err != nil {
			t.Fatalf("insert message %d: %v", index, err)
		}
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/project/input-history?limit=100", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var history []string
	if err := json.NewDecoder(response.Body).Decode(&history); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	// 时间线：a, a, b, b, c
	// 同对话连续 a 被压缩；跨对话连续 b（c1 末尾 + c2 开头）也被压缩
	// 期望：a, b, c
	want := []string{"a", "b", "c"}
	if len(history) != len(want) {
		t.Fatalf("history=%v want=%v", history, want)
	}
	for index, value := range want {
		if history[index] != value {
			t.Fatalf("history=%v want=%v", history, want)
		}
	}
}

// TestOrdinaryConversationSurfacesExcludeSupervisionRoleConversations 验证托管（supervision）
// 内部角色会话不会进入普通对话目录、最近会话、项目输入历史与项目状态计数。
//
// 回归背景：这些会话的 user 消息是 100–370KB 的调度决策 JSON。混入普通输入历史后，
// 单个项目的 input-history 响应能到 15MB，前端再按 Markdown 渲染时会把主线程卡死。
func TestOrdinaryConversationSurfacesExcludeSupervisionRoleConversations(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values ('normal','project','00000000-0000-4000-8000-000000000000','idle','approval_required','普通会话',?,1,1,?)`, now, now); err != nil {
		t.Fatalf("insert normal conversation: %v", err)
	}
	supervisionAt := now.Add(time.Minute)
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values ('scheduler','project','00000000-0000-4000-8000-000000000001','idle','read_only','全局调度 Agent',?,1,0,?)`, supervisionAt, supervisionAt); err != nil {
		t.Fatalf("insert supervision conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into supervision_conversation_links (conversation_id,session_id,role,created_at) values ('scheduler','session','scheduler',?)`, supervisionAt); err != nil {
		t.Fatalf("link supervision conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into messages (id,conversation_id,role,content,created_at) values ('normal-message','normal','user','普通提问',?)`, now); err != nil {
		t.Fatalf("insert normal message: %v", err)
	}
	huge := `{"schemaVersion":1,"decision":{"id":"supervision-secret-marker"},"payload":"` + strings.Repeat("x", 200_000) + `"}`
	if _, err := server.db.Exec(`insert into messages (id,conversation_id,role,content,created_at) values ('supervision-message','scheduler','user',?,?)`, huge, supervisionAt); err != nil {
		t.Fatalf("insert supervision message: %v", err)
	}

	// 会话目录与搜索：只剩普通会话；内部 JSON 里的词不可被搜到。
	for _, path := range []string{
		"/api/projects/project/conversations?limit=100",
		"/api/projects/project/conversations?q=supervision-secret-marker",
	} {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, response.Code, response.Body.String())
		}
		var page conversationListPage
		if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if strings.Contains(path, "q=") {
			if len(page.Items) != 0 {
				t.Fatalf("search leaked supervision conversation: %#v", page.Items)
			}
			continue
		}
		if len(page.Items) != 1 || page.Items[0].ID != "normal" {
			t.Fatalf("conversation list leaked supervision conversation: %#v", page.Items)
		}
	}

	// 最近会话（托盘面板）：同样不包含托管内部会话。
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/recent", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("recent status=%d body=%s", response.Code, response.Body.String())
	}
	var recent []RecentConversation
	if err := json.NewDecoder(response.Body).Decode(&recent); err != nil {
		t.Fatalf("decode recent: %v", err)
	}
	if len(recent) != 1 || recent[0].ID != "normal" {
		t.Fatalf("recent conversations leaked supervision conversation: %#v", recent)
	}

	// 项目输入历史：200KB 调度 JSON 不应出现在响应里。
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/project/input-history?limit=100", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("input history status=%d body=%s", response.Code, response.Body.String())
	}
	var history []string
	if err := json.NewDecoder(response.Body).Decode(&history); err != nil {
		t.Fatalf("decode input history: %v", err)
	}
	if len(history) != 1 || history[0] != "普通提问" {
		t.Fatalf("input history leaked supervision message: %v", history)
	}

	// 项目状态：会话数、最近标题和普通运行标记都排除托管内部会话。
	if _, err := server.db.Exec(`update conversations set status='running' where id='scheduler'`); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/statuses", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("statuses status=%d body=%s", response.Code, response.Body.String())
	}
	var statuses []projectStatusItem
	if err := json.NewDecoder(response.Body).Decode(&statuses); err != nil {
		t.Fatalf("decode statuses: %v", err)
	}
	if len(statuses) != 1 || statuses[0].ConversationCount != 1 || statuses[0].ActiveTitle != "普通会话" || statuses[0].Running != 0 {
		t.Fatalf("project status included supervision conversation: %#v", statuses)
	}

	// 旧标签页带着托管会话 ID 来对账时应被回报为 missing，前端才能自动摘掉幽灵标签。
	response = httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/project/conversations/activity", jsonBody(t, map[string]any{"cursors": []any{map[string]any{"conversationId": "scheduler"}}})))
	if response.Code != http.StatusOK {
		t.Fatalf("activity status=%d body=%s", response.Code, response.Body.String())
	}
	var activity conversationActivityResponse
	if err := json.NewDecoder(response.Body).Decode(&activity); err != nil {
		t.Fatalf("decode activity: %v", err)
	}
	if len(activity.Conversations) != 0 || len(activity.MissingConversationIDs) != 1 || activity.MissingConversationIDs[0] != "scheduler" {
		t.Fatalf("activity should report supervision conversation as missing: %#v", activity)
	}
}

// TestPruneConversationHistoryIgnoresSupervisionConversations 验证托管内部角色会话既不被
// 裁剪，也不会计入 100 条上限把普通会话挤掉（count 与删除 SQL 同口径）。
func TestPruneConversationHistoryIgnoresSupervisionConversations(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('p','p',?,'windows-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	for index := 0; index < maxConversationHistoryPerProject; index++ {
		id := fmt.Sprintf("supervision-%03d", index)
		at := now.Add(time.Duration(index) * time.Second)
		if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values (?, 'p', ?, 'idle', 'read_only', '全局调度 Agent', ?, 1, 0, ?)`, id, "session-"+id, at, at); err != nil {
			t.Fatalf("insert supervision conversation %s: %v", id, err)
		}
		if _, err := server.db.Exec(`insert into supervision_conversation_links (conversation_id,session_id,role,created_at) values (?, 'session', 'scheduler', ?)`, id, at); err != nil {
			t.Fatalf("link supervision conversation %s: %v", id, err)
		}
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,title,last_activity_at,claude_initialized,is_current,created_at) values ('normal','p','session-normal','idle','approval_required','普通会话',?,1,1,?)`, now.Add(time.Hour), now.Add(time.Hour)); err != nil {
		t.Fatalf("insert normal conversation: %v", err)
	}
	tx, err := server.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	pruned, err := pruneConversationHistoryTx(context.Background(), tx, "p")
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if pruned {
		t.Fatalf("supervision conversations must not count toward the history limit")
	}
	var normal, supervision int
	if err := server.db.QueryRow(`select count(*) from conversations where project_id='p' and id='normal'`).Scan(&normal); err != nil {
		t.Fatalf("count normal: %v", err)
	}
	if err := server.db.QueryRow(`select count(*) from supervision_conversation_links`).Scan(&supervision); err != nil {
		t.Fatalf("count supervision: %v", err)
	}
	if normal != 1 || supervision != maxConversationHistoryPerProject {
		t.Fatalf("normal=%d supervision=%d want 1/%d", normal, supervision, maxConversationHistoryPerProject)
	}
}

// TestRealLeaksNeverShowTheMisleadingPrefix 是"英文文案"这个问题的**实测样本**回归哨兵。
//
// 下面这些不是构造出来的：它们来自一个真实用户库（117 次 TaskRun、11180 条消息）里
// 全部落到 task_runs.failure_reason / task_orchestration_jobs.last_error 并显示在界面上的
// 英文错误，逐条去重后就是这几条。比任何手写用例都更能说明"用户实际会看到什么"。
//
// 断言刻意只钉两件事，不钉具体措辞——文案改了不该让这条红，但下面这两种退化必须红：
//  1. 又出现了"任务执行失败，请查看任务日志后重试。"这层前缀。它同时意味着两件坏事：
//     用户被告知去查一份并不存在的日志，而且被建议重试一件重试必然同样失败的事。
//  2. 句子开头还是英文——也就是本地化根本没生效。
//
// 说明：进程退出那几条后面跟着的 "exit status 1"/"Process exited…" 是 Go 的进程状态
// 描述，按设计**保留原样**（它是用户拿去搜索的唯一线索），所以这里不要求"一个英文字母
// 都不剩"，只要求中文在前、且没有那层误导前缀。
func TestRealLeaksNeverShowTheMisleadingPrefix(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"Claude 进程异常退出", fmt.Errorf(claudeExitPrefix+"%w", errors.New("exit status 1"))},
		{"Codex 进程异常退出", fmt.Errorf(codexExitPrefix+"%w", errors.New("exit status 1"))},
		{"Claude 自报 API 错误", errors.New(mapClaudeAPIError("api_error"))},
		{"远程 Claude 会话退出", fmt.Errorf("远程 Claude 会话运行失败：%w", errors.New("Process exited with status 137 from signal KILL"))},
		// 一次性 SSH 运行那条路径（Run，不是 StartSession）。它原来报"远程 Claude 退出：…"，
		// 前缀里没有"失败"两字 → 被套上误导前缀；2026-09-29 修的。这条哨兵当时只覆盖了
		// StartSession，所以漏了它 —— 两条路径各要一条。
		{"远程 Claude 一次性运行退出", fmt.Errorf("%s%s", sshClaudeExitPrefix, "exit 137")},
		{"编排实现守卫", errors.New("implementation produced no changes to commit")},
		{"Claude 会话未收尾就结束", fmt.Errorf(claudeExitPrefix+"%w", errors.New("Claude 会话在完成未结束的对话轮次之前就结束了"))},
	}
	for _, testCase := range cases {
		text := errorText(testCase.err)
		if text == "" {
			t.Fatalf("%s：errorText 返回空，用户什么都看不到", testCase.name)
		}
		if strings.Contains(text, taskFailureFallbackPrefix) {
			t.Fatalf("%s：又套上了那句误导前缀（没有日志可查、重试也必然同样失败）：%q", testCase.name, text)
		}
		if !containsChinese(text) {
			t.Fatalf("%s：结果里没有中文，本地化没生效：%q", testCase.name, text)
		}
		// 句首允许出现产品名与技术术语（Claude、Codex、API…），但不允许出现一段英文
		// 短语——那意味着用户第一眼看到的还是英文。
		if head := englishPhraseBeforeChinese(text); head != "" {
			t.Fatalf("%s：句子以英文短语开头（%q）：%q", testCase.name, head, text)
		}
	}
}

// 这几条链上**没有"任务日志"可查**：兜底句必须是它们各自的，不能落回 errorText 那句
// （"任务执行失败，请查看任务日志后重试。" —— 终端页 / 冲突面板都没有任务日志）。
//
// 为什么用源码断言而不是端到端：终端启动失败要造一个 ready 超时的会话、冲突建议解析失败
// 要伪造 AI 返回，都不宜在单测里稳定构造，而"选哪个兜底句"这个决定只发生在各自的调用点上。
// 判据**与措辞解耦**：只要求那些调用点走 localizedErrorText（而不是 errorText）——
// 改措辞不该让它红，接错兜底才该红。
func TestSurfacesWithoutTaskLogsDoNotUseTheTaskFallback(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("读 %s: %v", name, err)
		}
		return string(data)
	}
	for _, testCase := range []struct {
		file      string
		forbidden []string
	}{
		{"terminal.go", []string{"errorText(readyErr)"}},
		{"git_conflict_suggest.go", []string{"errorText(parseErr)", "errorText(runErr)"}},
	} {
		source := read(testCase.file)
		if !strings.Contains(source, "localizedErrorText(") {
			t.Errorf("%s 没有用 localizedErrorText —— 兜底句会落回面向任务页的那句", testCase.file)
		}
		for _, forbidden := range testCase.forbidden {
			if strings.Contains(source, forbidden) {
				t.Errorf("%s 里又出现了 %s（面向任务页的兜底，而这条链上没有任务日志）", testCase.file, forbidden)
			}
		}
	}

	// CodeBuddy 的退出前缀是三个同族前缀之一（claudeExitPrefix / sshClaudeExitPrefix），
	// 必须含"失败"：后面跟的是 Go 的英文进程状态描述。
	if !strings.Contains(codebuddyExitPrefix, "失败") {
		t.Errorf("codebuddyExitPrefix 里没有「失败」：%q", codebuddyExitPrefix)
	}
	if got := errorText(errors.New(codebuddyExitPrefix + "exit status 1")); strings.Contains(got, taskFailureFallbackPrefix) {
		t.Errorf("CodeBuddy 退出错误被套上了任务页兜底：%q", got)
	}
}

// englishPhraseBeforeChinese 取第一个汉字之前的英文短语（剔除产品名、技术术语与标点）。
// 返回空串表示"第一个汉字之前没有实质英文"。
func englishPhraseBeforeChinese(text string) string {
	index := strings.IndexFunc(text, func(r rune) bool { return r >= 0x4E00 && r <= 0x9FFF })
	if index < 0 {
		return strings.TrimSpace(text)
	}
	head := strings.TrimSpace(text[:index])
	// 先替换长词再替换短词：先删 "Code" 会把 "Codex" 变成 "x"，反过来则不会。
	for _, term := range []string{"CodeBuddy", "OpenCode", "Claude", "Codex", "Code", "MCP", "Node", "npm", "Qoder", "Agent", "API", "CLI", "Git", "SSH", "WSL", "Windows", "AI", "HTTP", "JSON"} {
		head = strings.ReplaceAll(head, term, "")
	}
	return strings.TrimSpace(strings.Trim(head, " \t:：,，.。、-—（）()[]"))
}
