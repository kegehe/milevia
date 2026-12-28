package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestDisableWSLProbeDisablesKeepAlive(t *testing.T) {
	t.Setenv("AUTO_DISABLE_WSL_PROBE", "1")
	t.Setenv(wslKeepAliveEnvVar, "1")
	config := ConfigFromEnv()
	if !config.DisableWSLProbe {
		t.Fatal("AUTO_DISABLE_WSL_PROBE=1 was not applied")
	}
	ctx, cancel := context.WithCancel(context.Background())
	server := &Server{config: config, runtimeCtx: ctx}
	defer func() {
		cancel()
		server.runWG.Wait()
	}()
	server.startWSLKeepAlive()
	done := make(chan struct{})
	go func() {
		server.runWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("starting keep-alive launched a worker with probing disabled")
	}
	if server.wakeWSL(ctx) {
		t.Fatal("wakeWSL succeeded with probing disabled")
	}
}

func TestWSLCommandDoesNotStartSystemStubWhenUninstalled(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows wsl.exe stub only exists on Windows")
	}
	if wslInstalled() {
		t.Skip("WSL is installed on this machine")
	}

	fakeInstall := t.TempDir()
	if err := os.Mkdir(filepath.Join(fakeInstall, "WSL"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 孤立的启动器文件可能是卸载残留，也可能只是在 PATH 上的存根。
	stub := filepath.Join(fakeInstall, "WSL", "wsl.exe")
	if err := os.WriteFile(stub, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ProgramFiles", fakeInstall)
	t.Setenv("ProgramW6432", fakeInstall)
	t.Setenv("PATH", filepath.Dir(stub))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	cmd := wslCommand(ctx, "--list", "--quiet")
	if cmd.Path != "" || !errors.Is(cmd.Err, errWSLNotInstalled) {
		t.Fatalf("wslCommand prepared an executable without an installed runtime: path=%q err=%v", cmd.Path, cmd.Err)
	}
	if err := cmd.Start(); !errors.Is(err, errWSLNotInstalled) || cmd.Process != nil {
		t.Fatalf("wslCommand start: process=%v err=%v", cmd.Process, err)
	}
}
