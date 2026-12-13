package app

import (
	"context"
	"errors"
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

// TestWSLExePathRefusesStubWithoutWSL 钉住 wslExePath 的门禁：本机未安装 WSL 时必须直接返回
// errWSLNotInstalled，而不是退回到“wsl.exe 存在就执行”——后者会触发 System32 存根的交互式
// 安装提示（“按任意键安装…60s 超时”）。用例与环境无关：无论本机装没装 WSL，只校验两者的
// 一致性，避免将来有人把门禁删掉而无测试可挡。
func TestWSLExePathRefusesStubWithoutWSL(t *testing.T) {
	installed := wslInstalled()
	_, err := wslExePath()
	gated := errors.Is(err, errWSLNotInstalled)
	if installed {
		if gated {
			t.Fatalf("wslExePath 在 wslInstalled()=true 时仍返回 errWSLNotInstalled")
		}
		return
	}
	if !gated {
		t.Fatalf("wslInstalled()=false 时 wslExePath 未拦截执行，err=%v", err)
	}
}
