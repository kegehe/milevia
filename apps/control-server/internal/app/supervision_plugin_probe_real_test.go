package app

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

// 插件探测只在真实 CLI 上才能验证：init 事件是否带 plugins、探测用的 env 覆盖是否
// 生效、进程是否在读到 init 后被结束。默认跳过；需要时用 MILEVIA_PROBE_REAL_CLI=1 运行。
func TestSupervisionPluginProbeAgainstRealCLI(t *testing.T) {
	if os.Getenv("MILEVIA_PROBE_REAL_CLI") != "1" {
		t.Skip("set MILEVIA_PROBE_REAL_CLI=1 to probe the installed Claude CLI")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	binary, err := exec.LookPath("claude")
	if err != nil {
		t.Skipf("claude CLI not installed: %v", err)
	}
	binary, err = supervisionNativeClaudeBinary(binary)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	env := supervisionSchedulerEnvironment(nil)
	info, err := supervisionProbeClaude(ctx, binary, dir, env)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	plugins, err := discoverSupervisionClaudePlugins(ctx, binary, dir, env)
	t.Logf("version=%s path=%s plugins=%d err=%v elapsed=%s", info.Version, info.Path, len(plugins), err, time.Since(started).Round(time.Millisecond))
	if err != nil {
		t.Fatalf("probe failed on the installed CLI: %v", err)
	}
	settings, err := supervisionSchedulerClaudeSettingsWithPlugins(ctx, binary, dir, info.Version, env)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("settings bytes=%d", len(settings))
}
