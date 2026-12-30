package app

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCodexDiagnosticUTF8Boundary(t *testing.T) {
	for _, suffix := range []string{"中", "🚀"} {
		for remaining := 1; remaining <= len(suffix); remaining++ {
			prefix := strings.Repeat("a", maxCodexDiagnosticBytes-remaining)
			got := codexDiagnostic(prefix + suffix + "tail")
			want := prefix
			if remaining == len(suffix) {
				want += suffix
			}
			if !utf8.ValidString(got) || got != want+"... [TRUNCATED]" {
				t.Errorf("remaining=%d suffix=%q: got %d bytes, valid UTF-8=%v", remaining, suffix, len(got), utf8.ValidString(got))
			}
		}
	}
}

func TestCodexWindowsHintsOnlyReachRunner(t *testing.T) {
	server := newTestServer(t)
	seedIndependentCodexConversation(t, server)
	requests := make(chan AgentRunRequest, 2)
	server.codexRunner = runnerFunc(func(_ context.Context, request AgentRunRequest, sink AgentRunSink) error {
		requests <- request
		sink.SessionIdentified("thread-encoding")
		sink.SessionInitialized()
		return nil
	})
	const id = "other-conversation"
	for i, content := range []string{"查看 Asset 0 详情", "继续生成封面"} {
		message, _, _, status, err := server.startMessage(context.Background(), id, content, "", nil)
		if err != nil || status >= 300 {
			t.Fatalf("turn %d: status=%d err=%v", i, status, err)
		}
		select {
		case request := <-requests:
			if request.Resume != (i > 0) || !strings.HasSuffix(request.Prompt, content) {
				t.Fatalf("turn %d: resume=%v prompt=%q", i, request.Resume, request.Prompt)
			}
			want := 0
			if server.localRunnerID() == "windows-local" {
				want = 1
			}
			for _, hint := range []string{"-Encoding UTF8", "独立的工具调用执行 HTTP 探测"} {
				if count := strings.Count(request.Prompt, hint); count != want {
					t.Fatalf("hint %q appeared %d times on %s, want %d", hint, count, server.localRunnerID(), want)
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatal("runner did not receive prompt")
		}
		waitForConversationIdle(t, server, id)
		var saved string
		if err := server.db.QueryRow("select content from messages where id=?", message.ID).Scan(&saved); err != nil {
			t.Fatal(err)
		}
		if saved != content || message.Content != content {
			t.Fatalf("user message changed: stored=%q response=%q", saved, message.Content)
		}
	}
}

func TestCodexWindowsHints(t *testing.T) {
	const prompt = "查看 Asset 0 详情\n"
	got := withCodexWindowsHints("codex", agentTargetEnvWindows, prompt)
	if !strings.Contains(got, "Get-Content -LiteralPath $path -Encoding UTF8") ||
		!strings.Contains(got, "独立的工具调用执行 HTTP 探测") || !strings.HasSuffix(got, "\n\n"+prompt) {
		t.Fatalf("unexpected prompt %q", got)
	}
	for _, target := range []agentTargetEnv{agentTargetEnvRemote, agentTargetEnvWSL} {
		if withCodexWindowsHints("codex", target, prompt) != prompt {
			t.Errorf("changed %s prompt", target)
		}
	}
	if withCodexWindowsHints("claude-code", agentTargetEnvWindows, prompt) != prompt {
		t.Error("changed Claude prompt")
	}
}
