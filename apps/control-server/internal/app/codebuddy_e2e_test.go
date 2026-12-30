package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// requireCodebuddyTestBinary enables live tests only for an explicitly selected CLI.
func requireCodebuddyTestBinary(t *testing.T) string {
	t.Helper()
	p := strings.TrimSpace(os.Getenv("CODEBUDDY_TEST_BIN"))
	if p == "" {
		t.Skip("设置 CODEBUDDY_TEST_BIN 后运行真实 CodeBuddy 测试")
	}
	resolved, err := exec.LookPath(p)
	if err != nil {
		t.Fatalf("CODEBUDDY_TEST_BIN 无法执行: %v", err)
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		t.Fatalf("无法解析 CODEBUDDY_TEST_BIN 的绝对路径: %v", err)
	}
	return resolved
}

// runCodebuddyStreamJSON spawns codebuddy in -p stream-json mode with the given
// stdin frames and returns the parsed NDJSON events it emits.
func runCodebuddyStreamJSON(t *testing.T, bin, dir string, frames []string) []map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	cmd := codebuddyCommand(ctx, bin, "-p", "--input-format", "stream-json", "--output-format", "stream-json")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(strings.Join(frames, "\n") + "\n")
	// 子进程可能继承 shim 的管道；限制进程退出或取消后的 I/O 等待。
	cmd.WaitDelay = 10 * time.Second
	configureProcessGroup(cmd)
	cmd.Cancel = func() error {
		forceTerminateProcessGroup(cmd)
		return nil
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			t.Fatalf("codebuddy stream-json interrupted: %v (process: %v)", ctx.Err(), err)
		}
		t.Fatalf("codebuddy stream-json failed: %v", err)
	}

	var events []map[string]any
	sc := bufio.NewScanner(&out)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue // 忽略非 JSON 行
		}
		events = append(events, ev)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read codebuddy stream-json events: %v", err)
	}
	return events
}

func TestCodebuddyStreamJSONHarnessReadsResultAfterStdinCloses(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "codebuddy-fixture")
	script := "#!/bin/sh\ncat >/dev/null\nprintf '%s' '{\"type\":\"result\",'\nprintf '%s\\n' 'diagnostic' >&2\nprintf '%s\\n' '\"result\":\"fixture\"}'\n"
	if runtime.GOOS == "windows" {
		bin += ".cmd"
		script = "@echo off\r\nmore >nul\r\necho {\"type\":\"result\",\"result\":\"diagnostic\"} 1>&2\r\necho {\"type\":\"result\",\"result\":\"fixture\"}\r\n"
	}
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	events := runCodebuddyStreamJSON(t, bin, dir, []string{`{"type":"user"}`})
	if len(events) != 1 || events[0]["type"] != "result" || events[0]["result"] != "fixture" {
		t.Fatalf("unexpected stream-json events: %v", events)
	}
}

// 活得跑一次已安装的 codebuddy，断言 stream-json 会话契约：
//
//	输入 frame 同 Claude（type=user.message.content），输出依次有 system/init →
//	assistant(text) → result(success)。
func TestCodebuddyLiveStreamJSONContract(t *testing.T) {
	bin := requireCodebuddyTestBinary(t)
	frames := []string{`{"type":"user","message":{"role":"user","content":"say hi in one short sentence"}}`}
	events := runCodebuddyStreamJSON(t, bin, t.TempDir(), frames)

	var sawInit, sawAssistant, sawResult bool
	var assistantTexts []string
	for _, ev := range events {
		typ, _ := ev["type"].(string)
		switch typ {
		case "system":
			if sub, _ := ev["subtype"].(string); sub == "init" {
				sawInit = true
				if _, ok := ev["session_id"].(string); !ok {
					t.Fatalf("init 事件缺 session_id: %v", ev)
				}
			}
		case "assistant":
			sawAssistant = true
			if msg, ok := ev["message"].(map[string]any); ok {
				if content, ok := msg["content"].([]any); ok {
					for _, part := range content {
						if p, ok := part.(map[string]any); ok && p["type"] == "text" {
							if s, _ := p["text"].(string); s != "" {
								assistantTexts = append(assistantTexts, s)
							}
						}
					}
				}
			}
		case "result":
			if sub, _ := ev["subtype"].(string); sub == "success" {
				sawResult = true
			}
		}
	}
	if !sawInit {
		t.Fatalf("未收到 system/init 事件，共 %d 条: %v", len(events), events)
	}
	if !sawAssistant || len(assistantTexts) == 0 {
		t.Fatalf("未收到 assistant(text) 事件，texts=%v", assistantTexts)
	}
	if !sawResult {
		t.Fatalf("未收到 result(success) 事件")
	}
}
