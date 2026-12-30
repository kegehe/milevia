//go:build windows

package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

func projectBotRecordingDecoder(binary, root, work string) (func(context.Context, ...string) ([]byte, error), func(), error) {
	id := uuid.NewString()
	sandbox, err := newProjectBotSandbox(id)
	if err != nil {
		return nil, nil, err
	}
	closeSandbox := func() { _ = sandbox.close() }
	runtimeDir := filepath.Join(root, "runtime")
	if err := os.Mkdir(runtimeDir, 0700); err != nil {
		closeSandbox()
		return nil, nil, err
	}
	staged := filepath.Join(runtimeDir, "ffmpeg.exe")
	if err := copyProjectBotToolFileWithin(binary, staged, 220<<20); err != nil {
		closeSandbox()
		return nil, nil, err
	}
	if err := sandbox.grant(work, true); err != nil {
		closeSandbox()
		return nil, nil, err
	}
	if err := sandbox.grant(runtimeDir, false); err != nil {
		closeSandbox()
		return nil, nil, err
	}
	appTemp := filepath.Join(work, "Packages", windows.UTF16PtrToString(sandbox.id), "AC", "Temp")
	if err := os.MkdirAll(appTemp, 0700); err != nil {
		closeSandbox()
		return nil, nil, err
	}
	return func(ctx context.Context, args ...string) ([]byte, error) {
		var log bytes.Buffer
		cmd := exec.Command(staged, args...)
		cmd.Dir, cmd.Env = work, botWindowsCheckEnvironment(work, runtimeDir)
		cmd.Stderr = &cappedWriter{buf: &log, limit: 128 << 10}
		_, _, quiet, err := runContainedCommand(ctx, cmd, supervisionJobPrefix+uuid.NewString(), sandbox.start, func(_ supervisionProcessIdentity, resume func() error) error { return resume() })
		if !quiet {
			return nil, errors.New("无法确认媒体解码进程已退出")
		}
		return log.Bytes(), err
	}, closeSandbox, nil
}
