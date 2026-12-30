package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPromptOptimizationCodexFailureDoesNotExposeDiagnostics(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	if _, err := server.db.Exec("update projects set runner=? where id=?", server.localRunnerID(), projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec("update conversations set agent_id='codex' where id=?", conversationID); err != nil {
		t.Fatal(err)
	}
	const exit = codexExitPrefix + "托管进程退出码 1"
	for _, tc := range []struct{ name, kind, detail, want string }{
		{"provider JSON", "turn.failed", `{"error":{"message":"{\"error\":{\"code\":\"model_not_supported\",\"message\":\"private-probe\"}}"}}`, "模型不可用"},
		{"credentials", "turn.failed", `{"error":{"code":"invalid_api_key","message":"private-probe"}}`, "身份验证失败"},
		{"certificate", "stderr", `{"message":"Failed to read CA certificate file private-probe"}`, "CA 证书"},
		{"startup", "stderr", `{"message":"error: unexpected argument 'private-probe' found"}`, "启动参数"},
		{"unrecognized", "turn.failed", `{"error":{"message":"private-probe"}}`, exit},
		{"temporary retry", "error", `{"message":"Reconnecting... unexpected status 401 private-probe"}`, exit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server.codexRunner = runnerFunc(func(_ context.Context, _ AgentRunRequest, sink AgentRunSink) error {
				sink.Event(tc.kind, json.RawMessage(tc.detail))
				sink.Event("stderr", json.RawMessage(`{"message":"Warning: private-probe"}`))
				return errors.New(exit)
			})
			res := httptest.NewRecorder()
			path := "/api/conversations/" + conversationID + "/prompt-optimization"
			server.routes().ServeHTTP(res, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"text":"private-probe"}`)))
			body := res.Body.String()
			if res.Code != http.StatusBadGateway || !strings.Contains(body, tc.want) || !strings.Contains(body, exit) || strings.Contains(body, "private-probe") {
				t.Fatalf("unexpected error response: %d %s", res.Code, body)
			}
		})
	}
}

func TestPromptOptimizationRewritesOnlyTheDraft(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	if _, err := server.db.Exec(`update projects set runner=? where id=?`, server.localRunnerID(), projectID); err != nil {
		t.Fatal(err)
	}
	profile := createCLIManagedProfile(t, server, "codex", "profile-model")
	workspacePath := t.TempDir()
	if _, err := server.db.Exec(`insert into conversation_workspaces (id,conversation_id,generation,mode,path,created_at) values ('active-workspace',?,1,'isolated',?,?)`, conversationID, workspacePath, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`update conversations set agent_id='codex',model_override='draft-model',permission_mode='full_control',agent_profile_revision_id=?,active_workspace_id='active-workspace' where id=?`, profile.CurrentRevisionID, conversationID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into conversation_model_settings (conversation_id,reasoning_effort) values (?,'low')`, conversationID); err != nil {
		t.Fatal(err)
	}
	const draft = "把 @src/login.ts 登录报错说清楚"
	const rewritten = "修复 @src/login.ts 的登录报错，并说明原因。"
	server.codexRunner = runnerFunc(func(_ context.Context, request AgentRunRequest, sink AgentRunSink) error {
		if request.Model != "draft-model" || request.PermissionMode != "read_only" || !request.PromptOptimization || !request.SkipSessionID || request.Resume {
			t.Fatalf("unexpected rewrite request: %+v", request)
		}
		if request.Profile == nil || request.Profile.RevisionID != profile.CurrentRevisionID || request.ReasoningEffort != "low" || request.ProjectPath != workspacePath {
			t.Fatal("rewrite did not use the conversation workspace, effort and credential profile")
		}
		if !strings.Contains(request.Prompt, `{"text":"`+draft+`"}`) || len(request.Attachments) != 0 || request.SessionID != "" {
			t.Fatalf("rewrite got unexpected input: %+v", request)
		}
		history := httptest.NewRecorder()
		server.routes().ServeHTTP(history, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/conversations", nil))
		var directory struct{ Items []Conversation }
		if history.Code != http.StatusOK || json.Unmarshal(history.Body.Bytes(), &directory) != nil || len(directory.Items) != 1 || directory.Items[0].ID != conversationID {
			t.Fatalf("the quota reservation appeared in chat history: %s", history.Body.String())
		}
		sink.AssistantText(`{"text":"`+rewritten+`"}`, "")
		return nil
	})
	response := httptest.NewRecorder()
	path := "/api/conversations/" + conversationID + "/prompt-optimization"
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"text":"`+draft+`"}`)))
	var result promptOptimizationText
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Text != rewritten {
		t.Fatalf("desktop response: %d %s", response.Code, response.Body.String())
	}
	status, reply := relayConversation(t, server, map[string]any{
		"op": "conversation.optimizePrompt", "projectId": projectID, "conversationId": conversationID,
		"params": map[string]string{"text": draft},
	})
	data, _ := reply["data"].(map[string]any)
	if status != http.StatusOK || reply["ok"] != true || data["text"] != rewritten {
		t.Fatalf("mobile relay response: %d %#v", status, reply)
	}
	var count int
	if err := server.db.QueryRow(`select (select count(*) from messages) + (select count(*) from runs) + (select count(*) from conversations)`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("rewrite created chat history: count=%d err=%v", count, err)
	}
	for _, invalid := range []string{"   ", "/review test", strings.Repeat("字", promptOptimizationLimit+1)} {
		body, _ := json.Marshal(promptOptimizationText{Text: invalid})
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body))))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("invalid draft returned status %d", response.Code)
		}
	}
}

func TestPromptOptimizationUsesTheConversationPoolRoute(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	if _, err := server.db.Exec(`update projects set runner=? where id=?`, server.localRunnerID(), projectID); err != nil {
		t.Fatal(err)
	}
	profile := createCLIManagedProfile(t, server, "claude-code", "pool-model")
	mux := server.routes()
	post := func(path, body string, wantStatus int) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(t.Context()))
		if response.Code != wantStatus {
			t.Errorf("POST %s returned %d, want %d: %s", path, response.Code, wantStatus, response.Body.String())
		}
		return response
	}
	pool := post("/api/runners/"+server.localRunnerID()+"/credential-pools", `{"name":"rewrite pool","profileIds":["`+profile.ID+`"]}`, http.StatusCreated)
	var created struct {
		PoolRevisionID string `json:"poolRevisionId"`
	}
	if err := json.NewDecoder(pool.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	setPool := func() string {
		t.Helper()
		post("/api/projects/"+projectID+"/agent-pool", `{"agentId":"claude-code","poolRevisionId":"`+created.PoolRevisionID+`"}`, http.StatusOK)
		var routeID string
		if err := server.db.QueryRow(`select current_revision_id from project_agent_routes where project_id=? and agent_id='claude-code'`, projectID).Scan(&routeID); err != nil {
			t.Fatal(err)
		}
		return routeID
	}
	originalRouteID := setPool()
	if _, err := server.db.Exec(`update conversations set agent_profile_revision_id=?,project_agent_route_revision_id=? where id=?`, profile.CurrentRevisionID, originalRouteID, conversationID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`update quota_groups set max_concurrency=2`); err != nil {
		t.Fatal(err)
	}
	if setPool() == originalRouteID {
		t.Fatal("changing the project configuration did not create a new route revision")
	}

	path := "/api/conversations/" + conversationID + "/prompt-optimization"
	body := `{"text":"改写这段话"}`
	calls := 0
	server.runner = runnerFunc(func(_ context.Context, request AgentRunRequest, sink AgentRunSink) error {
		calls++
		var routeID, profileID string
		err := server.db.QueryRow(`select project_agent_route_revision_id,agent_profile_revision_id from runs where id=?`, request.RunID).Scan(&routeID, &profileID)
		if err != nil || routeID != originalRouteID || profileID != profile.CurrentRevisionID {
			t.Errorf("rewrite used quota route %q, profile %q, err %v; want route %q, profile %q", routeID, profileID, err, originalRouteID, profile.CurrentRevisionID)
		}
		if calls == 1 {
			post(path, body, http.StatusConflict)
		}
		sink.AssistantText(`{"text":"请改写以下内容。"}`, "")
		return nil
	})
	post(path, body, http.StatusOK)
	if calls != 1 {
		t.Errorf("started %d runners with one slot in the conversation pool route", calls)
	}
}

func TestPromptOptimizationKeepsLongDraftOutOfCrossEnvironmentArguments(t *testing.T) {
	request := AgentRunRequest{Prompt: strings.Repeat("长", promptOptimizationLimit), ProjectPath: "/workspace", PromptViaStdin: true, PromptOptimization: true}
	input, args := codexExecShellPrompt(request)
	if input != "" || args != " -" {
		t.Fatal("WSL Codex did not select stdin for the draft")
	}
	claude := buildSSHClaudeRunCommand(request, "", "", "", "--no-session-persistence", "")
	codex := buildSSHCodexExecCommand(request, "", `sandbox_mode="read-only"`, "", "read-only")
	if strings.Contains(claude, "长") || strings.Contains(codex, "长") || !strings.HasSuffix(codex, " -") {
		t.Fatal("SSH command included draft content or failed to select stdin")
	}
}

func TestPromptOptimizationDisablesEachCodexMCPServer(t *testing.T) {
	args, err := codexPromptOptimizationMCPArgs([]byte(`[{"name":"user-setup"},{"name":"project_setup"}]`), nil)
	if err != nil || strings.Join(args, " ") != "-c mcp_servers.user-setup.enabled=false -c mcp_servers.project_setup.enabled=false" {
		t.Fatalf("MCP overrides = %q, err = %v", args, err)
	}
	if _, err := codexPromptOptimizationMCPArgs([]byte(`[{"name":"invalid.name"}]`), nil); err == nil {
		t.Fatal("accepted an MCP name that cannot be safely disabled")
	}
}

func TestPromptOptimizationCancelsTheAgentWhenTheRequestEnds(t *testing.T) {
	for _, client := range []string{"desktop", "mobile relay"} {
		t.Run(client, func(t *testing.T) {
			server, projectID, conversationID := seedTaskConversation(t)
			started := make(chan struct{})
			server.runner = runnerFunc(func(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			path := "/api/conversations/" + conversationID + "/prompt-optimization"
			body := `{"text":"改写这段话"}`
			if client == "mobile relay" {
				path = "/api/remote/rpc"
				body = `{"op":"conversation.optimizePrompt","projectId":"` + projectID + `","conversationId":"` + conversationID + `","params":` + body + `}`
			}
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
			request.RemoteAddr = "127.0.0.1:12345"
			response := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.routes().ServeHTTP(response, request)
			}()
			select {
			case <-started:
			case <-done:
				t.Fatalf("request returned before starting the runner: %d %s", response.Code, response.Body.String())
			case <-time.After(5 * time.Second):
				t.Fatal("request did not reach the runner")
			}
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("runner kept running after cancellation")
			}
		})
	}
}

func TestPromptOptimizationStopsWhenItsCredentialIsRevoked(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	profile := createCLIManagedProfile(t, server, "claude-code", "profile-model")
	if _, err := server.db.Exec(`update projects set runner=? where id=?`, server.localRunnerID(), projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`update conversations set agent_profile_revision_id=? where id=?`, profile.CurrentRevisionID, conversationID); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	server.runner = runnerFunc(func(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/conversations/"+conversationID+"/prompt-optimization", strings.NewReader(`{"text":"改写这段话"}`)).WithContext(t.Context())
	done := make(chan struct{})
	go func() {
		server.routes().ServeHTTP(response, request)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("rewrite did not reach the runner")
	}
	revoked := httptest.NewRecorder()
	server.routes().ServeHTTP(revoked, httptest.NewRequest(http.MethodPost, "/api/agent-profile-revisions/"+profile.CurrentRevisionID+"/revoke", nil))
	if revoked.Code != http.StatusAccepted {
		t.Fatalf("revoke returned %d: %s", revoked.Code, revoked.Body.String())
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("rewrite kept using the revoked credential")
	}
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "会话凭据已撤销") {
		t.Fatalf("rewrite returned %d: %s", response.Code, response.Body.String())
	}
	var state string
	if err := server.db.QueryRow(`select state from revocation_jobs where profile_revision_id=?`, profile.CurrentRevisionID).Scan(&state); err != nil || state != "completed" {
		t.Fatalf("revocation state=%q, error=%v", state, err)
	}
}
