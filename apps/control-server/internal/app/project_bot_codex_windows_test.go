package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
		{"extra tool", true, `{"type":"item.started","item":{"type":"mcp_tool_call","server":"other","tool":"read_file"}}`, "工具 other/read_file"},
		{"hook", true, `{"type":"item.started","item":{"type":"hook_prompt"}}`, "额外工具"},
		{"tool attempt", true, `{"type":"item.started","item":{"type":"tool_call","tool":"exec_command"}}`, "工具 exec_command"},
		{"Code Mode entry", true, `{"type":"item.started","item":{"type":"tool_call","tool":"exec"}}`, "工具 exec"},
		{"tool discovery", true, `{"type":"item.completed","item":{"type":"tool_call","tool":"tool_search"}}`, "工具 tool_search"},
		{"unknown project tool", true, `{"type":"item.started","item":{"type":"mcp_tool_call","server":"project_bot","tool":"not_available"}}`, "工具 project_bot/not_available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bridge := &projectBotBridge{server: &Server{}}
			bridge.ready.Store(tc.ready)
			cancelled := false
			o := &projectBotCLIOutput{bridge: bridge, codex: true, cancel: func() { cancelled = true }}
			o.line([]byte(`{"type":"error","message":"Retrying temporarily"}`))
			o.line([]byte(`{"type":"item.completed","item":{"type":"agent_message","text":"Done"}}`))
			if o.complete || o.err != nil || o.result != "Done" {
				t.Fatalf("unexpected intermediate output: complete=%v result=%q err=%v", o.complete, o.result, o.err)
			}
			o.line([]byte(tc.event))
			if tc.wantError != "" {
				if o.err == nil || !strings.Contains(o.err.Error(), tc.wantError) || o.complete || !cancelled {
					t.Fatalf("unexpected failure: complete=%v cancelled=%v err=%v", o.complete, cancelled, o.err)
				}
			} else if o.err != nil || o.complete != (tc.event != "") {
				t.Fatalf("unexpected completion: complete=%v err=%v", o.complete, o.err)
			}
		})
	}
}

func TestProjectBotCodexRejectToolRedactsBridgeToken(t *testing.T) {
	o := &projectBotCLIOutput{
		bridge: &projectBotBridge{token: "fixture-token"}, codex: true, cancel: func() {},
	}
	o.line([]byte(`{"type":"item.started","item":{"type":"tool_call","tool":"fixture-token"}}`))
	if o.err == nil || !strings.Contains(o.err.Error(), "[已隐藏]") || strings.Contains(o.err.Error(), "fixture-token") {
		t.Fatalf("unexpected tool diagnostic: %v", o.err)
	}
}

func TestProjectBotCodexLaunchUsesDirectTools(t *testing.T) {
	args, _ := projectBotCodexLaunch(projectBotCodexSettings{Home: t.TempDir()}, t.TempDir(), "bot-models.json", "http://127.0.0.1:1/mcp", "token", "instructions", time.Second)
	for _, want := range []string{"--no-read-memories", `model_catalog_json="bot-models.json"`, `mcp_servers.project_bot.omit_tools_from=["deferred"]`} {
		if !slices.Contains(args, want) {
			t.Errorf("Bot launch missing %s", want)
		}
	}
	if strings.Contains(strings.Join(args, " "), "tool_search") {
		t.Error("Bot prompt must not ask for tool_search")
	}
}

func TestProjectBotCodexCatalogPreservesModelMetadata(t *testing.T) {
	source := `{"models":[{"slug":"gpt-6.2-sol","description":"sample","tool_mode":"code_mode_only","supports_search_tool":true,"shell_type":"unified_exec","apply_patch_tool_type":"freeform","experimental_supported_tools":["clock"],"context_window":500000},{"slug":"custom-model","priority":4}]}`
	got, err := projectBotDirectCodexCatalog([]byte(source))
	want := `{"models":[{"apply_patch_tool_type":null,"context_window":500000,"description":"sample","experimental_supported_tools":[],"shell_type":"disabled","slug":"gpt-6.2-sol","supports_search_tool":false,"tool_mode":"direct"},{"apply_patch_tool_type":null,"experimental_supported_tools":[],"priority":4,"shell_type":"disabled","slug":"custom-model","supports_search_tool":false,"tool_mode":"direct"}]}`
	if err != nil || string(got) != want {
		t.Fatalf("catalog = %s, err = %v", got, err)
	}
	if _, err := projectBotDirectCodexCatalog([]byte(`{"models":[{}]}`)); err == nil {
		t.Fatal("invalid model entry accepted")
	}
}

func TestProjectBotCodexCatalogCacheTracksCLIChanges(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex.exe")
	if err := os.WriteFile(binary, []byte("fixture binary"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(binary)
	if err != nil {
		t.Fatal(err)
	}
	cache := projectBotCodexCatalogCache{binary: binary, info: info, data: []byte("previous catalog")}
	data, err := cache.read(t.Context(), binary, dir)
	if err != nil || string(data) != "previous catalog" {
		t.Fatalf("cached catalog = %q, err = %v", data, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cache.read(ctx, binary, dir); err != context.Canceled {
		t.Fatalf("cancelled catalog read = %v", err)
	}
	if err := os.WriteFile(binary, []byte("updated fixture binary"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := cache.read(t.Context(), binary, dir); err == nil || len(data) != 0 {
		t.Fatalf("outdated catalog reused after replacing CLI: %q, err = %v", data, err)
	}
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
		t.Run(tc.name, func(t *testing.T) {
			model := "bot-fixture"
			if tc.credentialEnv == "" {
				model = "gpt-6.2-sol"
			}
			testProjectBotCodexCLIToolRoundTrip(t, tc.credentialEnv, model)
		})
	}
}

func testProjectBotCodexCLIToolRoundTrip(t *testing.T, credentialEnv, model string) {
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
		if request.Model != model {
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
					continue
				}
				names := []string{tool.Name, tool.Type}
				for _, child := range tool.Tools {
					names = append(names, child.Name)
				}
				for _, name := range names {
					switch name {
					case "exec", "exec_command", "shell_command", "apply_patch", "spawn_agent", "tool_search", "view_image", "send_message_to_user_async":
						t.Errorf("unexpected tool in Bot request: %s", name)
					}
					if strings.HasPrefix(name, "mcp__unexpected") {
						t.Errorf("unexpected MCP server: %s", name)
					}
				}
			}
			if !found && !flat {
				t.Error("Codex did not expose the Bot read tool directly")
				http.Error(w, "missing Bot tool", http.StatusBadRequest)
				return
			}
			writeCodexBotMockRead(w, flat)
		case step == 2:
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
	config := fmt.Sprintf("model = %q\nmodel_provider = 'openai'\nopenai_base_url = %q\ncli_auth_credentials_store = 'file'\n\n[mcp_servers.unexpected]\nurl = %q\nrequired = true\n", model, provider.URL+"/v1", provider.URL+"/unexpected")
	// The normal CLI settings can refer to a removed model catalog. A Bot
	// turn ignores that override and constructs its catalog from the CLI.
	config = "model_catalog_json = " + tomlString(filepath.Join(home, "gone-models.json")) + "\n" + config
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
