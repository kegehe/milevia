package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProjectBotCodexCompletionRequiresToolBridge(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ready     bool
		event     string
		wantError string
	}{
		{"valid", true, `{"type":"turn.completed"}`, ""},
		{"no terminal event", true, "", ""},
		{"no tool bridge", false, `{"type":"turn.completed"}`, "未连接"},
		{"failed", true, `{"type":"turn.failed","error":{"message":"mock failure"}}`, "mock failure"},
		{"extra tool", true, `{"type":"item.started","item":{"type":"mcp_tool_call","server":"other","tool":"read_file"}}`, "额外工具"},
		{"hook", true, `{"type":"item.started","item":{"type":"hook_prompt"}}`, "额外工具"},
		{"tool attempt", true, `{"type":"item.started","item":{"type":"tool_call","tool":"exec_command"}}`, "额外工具"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bridge := &projectBotBridge{server: &Server{}}
			bridge.ready.Store(tc.ready)
			o := &projectBotCLIOutput{bridge: bridge, codex: true, cancel: func() {}}
			o.line([]byte(`{"type":"error","message":"Retrying temporarily"}`))
			o.line([]byte(`{"type":"item.completed","item":{"type":"agent_message","text":"Done"}}`))
			if o.complete || o.err != nil || o.result != "Done" {
				t.Fatalf("unexpected intermediate output: complete=%v result=%q err=%v", o.complete, o.result, o.err)
			}
			o.line([]byte(tc.event))
			if tc.wantError != "" {
				if o.err == nil || !strings.Contains(o.err.Error(), tc.wantError) || o.complete {
					t.Fatalf("unexpected failure: complete=%v err=%v", o.complete, o.err)
				}
			} else if o.err != nil || o.complete != (tc.event != "") {
				t.Fatalf("unexpected completion: complete=%v err=%v", o.complete, o.err)
			}
		})
	}
}

func TestProjectBotCodexLaunchDoesNotReadMemories(t *testing.T) {
	args, _ := projectBotCodexLaunch(projectBotCodexSettings{Home: t.TempDir()}, t.TempDir(), "http://127.0.0.1:1/mcp", "token", "instructions", time.Second)
	for _, arg := range args {
		if arg == "--no-read-memories" {
			return
		}
	}
	t.Fatal("Codex Bot launch must disable saved memories")
}

// Uses the installed CLI, with all model requests served over loopback. It
// exercises the same binary lookup, Job Object and HTTP MCP as a Bot turn.
func TestProjectBotCodexCLIToolRoundTrip(t *testing.T) {
	if os.Getenv("MILEVIA_TEST_PROJECT_BOT_CODEX_CLI") != "1" {
		t.Skip("requires an installed Codex CLI")
	}
	for _, tc := range []struct{ name, credentialEnv string }{
		{"saved login", ""},
		{"Codex API key", "CODEX_API_KEY"},
		{"OpenAI API key", "OPENAI_API_KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) { testProjectBotCodexCLIToolRoundTrip(t, tc.credentialEnv) })
	}
}

func testProjectBotCodexCLIToolRoundTrip(t *testing.T, credentialEnv string) {
	t.Helper()
	const marker = "milevia-codex-file-marker"
	const apiKey = "milevia-local-fixture"
	const toolNamespace = "mcp__project_bot"
	const toolName = "read_file"
	const flatName = toolNamespace + "__" + toolName
	type toolSpec struct {
		Name, Type string
		Tools      []toolSpec `json:"tools"`
	}
	var requests atomic.Int32
	var usedSearch atomic.Bool
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[]}`))
			return
		}
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected request path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		var request struct {
			Model string          `json:"model"`
			Input json.RawMessage `json:"input"`
			Tools []toolSpec      `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("read Responses request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if request.Model != "bot-fixture" {
			t.Error("Bot did not use the model from local Codex settings")
		}
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			t.Error("Bot did not use the configured credential")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		step := requests.Add(1)
		switch {
		case step == 1:
			// Codex may send incremental tool declarations as part of input.
			var input []struct {
				Type  string     `json:"type"`
				Tools []toolSpec `json:"tools"`
			}
			if err := json.Unmarshal(request.Input, &input); err != nil {
				t.Errorf("read Responses input: %v", err)
			}
			for _, part := range input {
				if part.Type == "additional_tools" {
					request.Tools = append(request.Tools, part.Tools...)
				}
			}
			found, flat := false, false
			for _, tool := range request.Tools {
				flat = flat || tool.Name == flatName
				if tool.Name == toolNamespace {
					for _, child := range tool.Tools {
						found = found || child.Name == toolName
					}
				}
				if strings.HasPrefix(tool.Name, "mcp__unexpected") || tool.Name == "exec_command" || tool.Name == "shell_command" || tool.Name == "apply_patch" {
					t.Errorf("unexpected tool in Bot request: %s", tool.Name)
				}
			}
			if !found && !flat {
				usedSearch.Store(true)
				item := map[string]any{"id": "ts_read", "type": "tool_search_call", "status": "completed", "call_id": "search_read", "execution": "client", "arguments": map[string]any{"query": "project_bot read_file", "limit": 1}}
				writeCodexBotMockResponse(w, "resp_search", item)
				return
			}
			writeCodexBotMockRead(w, flat)
		case step == 2 && usedSearch.Load():
			if !strings.Contains(string(request.Input), `"type":"tool_search_output"`) || !strings.Contains(string(request.Input), toolName) {
				t.Error("Codex did not discover the deferred Bot read tool")
			}
			writeCodexBotMockRead(w, false)
		case step == 2 || step == 3 && usedSearch.Load():
			if !strings.Contains(string(request.Input), marker) {
				var items []struct {
					Type   string          `json:"type"`
					CallID string          `json:"call_id"`
					Output json.RawMessage `json:"output"`
				}
				_ = json.Unmarshal(request.Input, &items)
				for _, input := range items {
					if input.Type == "function_call_output" && input.CallID == "call_read" {
						t.Logf("read tool output: %s", truncateBotRunes(string(input.Output), 300))
					}
				}
				t.Error("Codex did not receive the result of the MCP read")
			}
			item := map[string]any{"id": "msg_read", "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": marker, "annotations": []any{}}}}
			writeCodexBotMockResponse(w, "resp_final", item)
		default:
			t.Error("Codex issued an unexpected model request")
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	t.Cleanup(provider.Close)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("CODEX_API_KEY", "")
	// A configured endpoint takes precedence over the environment fallback.
	t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1/v1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "127.0.0.1")
	if credentialEnv == "" {
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(fmt.Sprintf(`{"auth_mode":"apikey","OPENAI_API_KEY":%q}`, apiKey)), 0600); err != nil {
			t.Fatal(err)
		}
	} else {
		if credentialEnv == "CODEX_API_KEY" {
			t.Setenv("OPENAI_API_KEY", "ignored-fallback-key")
		}
		t.Setenv(credentialEnv, apiKey)
	}
	config := fmt.Sprintf("model = 'bot-fixture'\nmodel_provider = 'openai'\nopenai_base_url = %q\ncli_auth_credentials_store = 'file'\n\n[mcp_servers.unexpected]\nurl = %q\nrequired = true\n", provider.URL+"/v1", provider.URL+"/unexpected")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte(marker+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := projectBotTestServer(t, root)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled,agent_id) values('bot-project',1,?)`, projectBotCodexAgent); err != nil {
		t.Fatal(err)
	}
	assignment, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
		Mode: "chat", Text: "Read the first line of README.md", RequestID: "codex-read",
	})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || turn.ID == "" || turn.Assignment.AgentID != projectBotCodexAgent {
		t.Fatalf("claim Codex turn: %+v %v", turn, err)
	}
	answer, quiet, err := s.executeProjectBotTurn(ctx, turn)
	if err != nil || !quiet || answer != marker || requests.Load() < 2 {
		t.Fatalf("Codex turn: quiet=%v result=%q requests=%d err=%v", quiet, answer, requests.Load(), err)
	}
	if err := s.finishProjectBotTurn(ctx, turn, answer, quiet, nil); err != nil {
		t.Fatal(err)
	}
	var saved string
	if err := s.db.QueryRow(`select text from project_bot_events where assignment_id=? and kind='bot'`, assignment.ID).Scan(&saved); err != nil || saved != marker {
		t.Fatalf("Bot reply was not saved: %q %v", saved, err)
	}
}

func writeCodexBotMockRead(w http.ResponseWriter, flat bool) {
	item := map[string]any{"id": "fc_read", "type": "function_call", "status": "completed", "call_id": "call_read", "name": "read_file", "namespace": "mcp__project_bot", "arguments": `{"path":"README.md","startLine":1}`}
	if flat {
		item["name"] = "mcp__project_bot__read_file"
		delete(item, "namespace")
	}
	writeCodexBotMockResponse(w, "resp_read", item)
}

func writeCodexBotMockResponse(w http.ResponseWriter, id string, item map[string]any) {
	response := map[string]any{"id": id, "object": "response", "created_at": 0, "status": "in_progress", "model": "bot-fixture", "output": []any{}}
	writeCodexPOCEvent(w, "response.created", map[string]any{"type": "response.created", "response": response})
	writeCodexPOCEvent(w, "response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": 0, "item": item})
	writeCodexPOCEvent(w, "response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item})
	response["status"] = "completed"
	response["output"] = []any{item}
	writeCodexPOCEvent(w, "response.completed", map[string]any{"type": "response.completed", "response": response})
}
