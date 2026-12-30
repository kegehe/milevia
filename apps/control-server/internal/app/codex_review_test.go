package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type codexReviewRecordingRunner struct {
	requests chan AgentRunRequest
}

func (r *codexReviewRecordingRunner) Ready(context.Context) bool { return true }

func (r *codexReviewRecordingRunner) Run(_ context.Context, request AgentRunRequest, sink AgentRunSink) error {
	r.requests <- request
	sink.AssistantText("review completed", "")
	return nil
}

func (*codexReviewRecordingRunner) Version(context.Context) string { return "0.180.0" }

func (*codexReviewRecordingRunner) CheckUpdate(context.Context) (bool, string, error) {
	return false, "", nil
}

func (*codexReviewRecordingRunner) Update(context.Context) (string, string, error) {
	return "0.180.0", "0.180.0", nil
}

func (*codexReviewRecordingRunner) CodexReady(context.Context) bool { return true }

func (*codexReviewRecordingRunner) CodexVersion(context.Context) string { return "0.180.0" }

func (*codexReviewRecordingRunner) CodexCheckUpdate(context.Context) (bool, string, error) {
	return false, "", nil
}

func (*codexReviewRecordingRunner) CodexUpdate(context.Context) (string, string, error) {
	return "0.180.0", "0.180.0", nil
}

func TestCodexReviewInstructions(t *testing.T) {
	cases := []struct {
		name         string
		agentID      string
		content      string
		wantPrompt   string
		wantAccepted bool
	}{
		{name: "review shortcut", agentID: "codex", content: "/review", wantAccepted: true},
		{name: "code review shortcut", agentID: "codex", content: "/code-review", wantAccepted: true},
		{name: "custom instructions", agentID: "codex", content: "/review inspect the staged changes", wantPrompt: "inspect the staged changes", wantAccepted: true},
		{name: "other slash command", agentID: "codex", content: "/compact", wantAccepted: false},
		{name: "not a slash command", agentID: "codex", content: "review this diff", wantAccepted: false},
		{name: "other agent", agentID: "claude-code", content: "/review", wantAccepted: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPrompt, gotAccepted := codexReviewInstructions(tc.agentID, tc.content)
			if gotAccepted != tc.wantAccepted || gotPrompt != tc.wantPrompt {
				t.Fatalf("codexReviewInstructions(%q, %q)=(%q, %v), want (%q, %v)", tc.agentID, tc.content, gotPrompt, gotAccepted, tc.wantPrompt, tc.wantAccepted)
			}
		})
	}
}

func TestCodexReviewUsesNativeSubcommandAndReturnsReport(t *testing.T) {
	path, capturePath := writeCodexReviewFixture(t)
	runner := newCodexCLIRunner(Config{CodexPath: path, DataDir: t.TempDir()}, nil)
	sink := &recordingSink{}
	request := AgentRunRequest{
		AgentID:         "codex",
		ProjectPath:     t.TempDir(),
		PermissionMode:  "full_control",
		Model:           "gpt-review",
		ReasoningEffort: "high",
		Prompt:          "/code-review inspect the current diff",
	}
	if err := runner.Run(context.Background(), request, sink); err != nil {
		t.Fatalf("run native review: %v", err)
	}
	if len(sink.texts) != 1 || sink.texts[0] != "Codex review fixture" {
		t.Fatalf("review report = %#v", sink.texts)
	}
	captured, err := os.ReadFile(capturePath)
	if err != nil {
		t.Fatalf("read captured invocation: %v", err)
	}
	var invocation struct {
		Args   []string `json:"args"`
		Prompt string   `json:"prompt"`
	}
	if err := json.Unmarshal(captured, &invocation); err != nil {
		t.Fatalf("decode captured invocation: %v", err)
	}
	if invocation.Prompt != "inspect the current diff" {
		t.Fatalf("review instructions = %q", invocation.Prompt)
	}
	if strings.Contains(strings.Join(invocation.Args, " "), "exec") {
		t.Fatalf("review used codex exec: %q", invocation.Args)
	}
	if !containsArgument(invocation.Args, "review") || invocation.Args[len(invocation.Args)-1] != "-" ||
		containsArgument(invocation.Args, "--uncommitted") {
		t.Fatalf("review invocation is missing native flags: %q", invocation.Args)
	}
	if !containsArgument(invocation.Args, `sandbox_mode="read-only"`) || !containsArgument(invocation.Args, codexExecApprovalOverride) {
		t.Fatalf("review did not retain a read-only policy: %q", invocation.Args)
	}
	if !containsArgument(invocation.Args, `model="gpt-review"`) || !containsArgument(invocation.Args, `model_reasoning_effort="high"`) {
		t.Fatalf("review did not retain the selected model settings: %q", invocation.Args)
	}
}

func TestCodexReviewCancelsAndReapsProcess(t *testing.T) {
	path, _ := writeCodexReviewFixture(t)
	readyFile := filepath.Join(t.TempDir(), "review-ready")
	t.Setenv("MILEVIA_CODEX_STDIN_BLOCK", readyFile)
	runner := newCodexCLIRunner(Config{CodexPath: path, DataDir: t.TempDir()}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runner.Run(ctx, AgentRunRequest{
			AgentID:     "codex",
			ProjectPath: t.TempDir(),
			Prompt:      "/review inspect the diff",
		}, &recordingSink{})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("Codex review fixture did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("cancelled review error = %v", err)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("cancelled Codex review process was not reaped")
	}
}

func TestBuildSSHCodexReviewCommandQuotesInstructions(t *testing.T) {
	request := AgentRunRequest{
		Model:           "gpt-review",
		ReasoningEffort: "high",
		Prompt:          "--commit untrusted $HOME and 'quoted' content",
	}
	command := buildSSHCodexReviewCommand(request, "-c model_provider=milevia")
	if !strings.Contains(command, "codex -c model_provider=milevia ") || !strings.Contains(command, `'review' "$@"`) {
		t.Fatalf("missing review command or provider config: %q", command)
	}
	if !strings.HasSuffix(command, shellQuote("--")+" "+shellQuote(request.Prompt)) {
		t.Fatalf("custom review instructions were not safely quoted: %q", command)
	}
	if !strings.Contains(command, shellQuote(`sandbox_mode="read-only"`)) {
		t.Fatalf("review command did not force read-only mode: %q", command)
	}
	if strings.Contains(command, "--uncommitted") {
		t.Fatalf("custom review must use only the positional target: %q", command)
	}
}

func TestRunShortcutDispatchesCodexReviewThroughConversationRun(t *testing.T) {
	server := newTestServer(t)
	server.checkpointSweepDelay = 0
	runner := &codexReviewRecordingRunner{requests: make(chan AgentRunRequest, 1)}
	server.codexRunner = runner
	server.wslRunner = runner
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('review-project','demo',?,?, 'main',1,?)`, projectPath, server.localRunnerID(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,status,claude_initialized,is_current,created_at) values ('review-conversation','review-project','00000000-0000-4000-8000-000000000001','codex','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	handler := server.routes()
	create := httptest.NewRecorder()
	handler.ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/shortcuts", bytes.NewBufferString(`{"name":"代码审查","description":"","kind":"command_request","template":"/code-review","scope":"local","defaultAction":"confirm","groupName":"常用命令","enabled":true}`)))
	if create.Code != http.StatusCreated {
		t.Fatalf("create shortcut status: %d body=%s", create.Code, create.Body.String())
	}
	var shortcut Shortcut
	if err := json.NewDecoder(create.Body).Decode(&shortcut); err != nil {
		t.Fatalf("decode shortcut: %v", err)
	}
	run := httptest.NewRecorder()
	handler.ServeHTTP(run, httptest.NewRequest(http.MethodPost, "/api/conversations/review-conversation/shortcuts/"+shortcut.ID+"/run", bytes.NewBufferString(`{"variables":{},"action":"confirm"}`)))
	if run.Code != http.StatusAccepted {
		t.Fatalf("run Codex review shortcut status: %d body=%s", run.Code, run.Body.String())
	}
	select {
	case request := <-runner.requests:
		if _, supported := codexReviewInstructions(request.AgentID, request.Prompt); !supported {
			t.Fatalf("shortcut did not reach the Codex review route: agent=%q prompt=%q", request.AgentID, request.Prompt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Codex review runner was not called")
	}
	waitForConversationIdle(t, server, "review-conversation")
}

func TestDirectCodexMessageRejectsUnmappedSlashCommand(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('slash-project','demo',?,?, 'main',1,?)`, projectPath, server.localRunnerID(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,status,claude_initialized,is_current,created_at) values ('slash-conversation','slash-project','00000000-0000-4000-8000-000000000001','codex','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/slash-conversation/messages", bytes.NewBufferString(`{"content":"/compact"}`)))
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "codex exec") {
		t.Fatalf("unmapped slash command response: status=%d body=%s", response.Code, response.Body.String())
	}
	var messages, runs int
	if err := server.db.QueryRow(`select count(*) from messages where conversation_id='slash-conversation'`).Scan(&messages); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if err := server.db.QueryRow(`select count(*) from runs where conversation_id='slash-conversation'`).Scan(&runs); err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if messages != 0 || runs != 0 {
		t.Fatalf("unmapped slash command created state: messages=%d runs=%d", messages, runs)
	}
}

func TestCodexClearShortcutUsesApplicationClear(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('clear-project','demo',?,?, 'main',1,?)`, t.TempDir(), server.localRunnerID(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,status,claude_initialized,is_current,created_at) values ('clear-conversation','clear-project','00000000-0000-4000-8000-000000000001','codex','idle',0,1,?)`, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	handler := server.routes()
	create := httptest.NewRecorder()
	handler.ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/api/shortcuts", bytes.NewBufferString(`{"name":"清空会话","description":"","kind":"command_request","template":"/clear","scope":"local","defaultAction":"confirm","groupName":"常用命令","enabled":true}`)))
	if create.Code != http.StatusCreated {
		t.Fatalf("create shortcut status: %d body=%s", create.Code, create.Body.String())
	}
	var shortcut Shortcut
	if err := json.NewDecoder(create.Body).Decode(&shortcut); err != nil {
		t.Fatalf("decode shortcut: %v", err)
	}
	run := httptest.NewRecorder()
	handler.ServeHTTP(run, httptest.NewRequest(http.MethodPost, "/api/conversations/clear-conversation/shortcuts/"+shortcut.ID+"/run", bytes.NewBufferString(`{"variables":{},"action":"confirm"}`)))
	if run.Code != http.StatusCreated {
		t.Fatalf("run clear shortcut status: %d body=%s", run.Code, run.Body.String())
	}
	var fresh Conversation
	if err := json.NewDecoder(run.Body).Decode(&fresh); err != nil {
		t.Fatalf("decode fresh conversation: %v", err)
	}
	if fresh.ID == "clear-conversation" || fresh.AgentID != "codex" {
		t.Fatalf("clear shortcut returned unexpected conversation: %+v", fresh)
	}
	var oldStatus string
	if err := server.db.QueryRow(`select status from conversations where id='clear-conversation'`).Scan(&oldStatus); err != nil {
		t.Fatalf("read old conversation: %v", err)
	}
	if oldStatus != "archived" {
		t.Fatalf("old conversation status = %q, want archived", oldStatus)
	}
}
