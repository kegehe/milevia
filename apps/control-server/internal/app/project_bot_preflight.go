package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

var errProjectBotPreflight = errors.New("验证环境未就绪")

func projectBotPreflight(ctx context.Context, program string) error {
	if !validProjectBotCheckProgram(program) {
		return errors.New("请选择支持的验证工具")
	}
	if !projectBotCodeAvailable() {
		return errors.Join(errProjectBotPreflight, errors.New("Windows 代码验证隔离检查未通过"))
	}
	executable := program
	switch program {
	case "cargo":
		return projectBotCargoPreflight(ctx)
	case "cmd":
		return nil
	case "npm":
		executable = "node"
	}
	path, err := exec.LookPath(executable + ".exe")
	if err != nil {
		return fmt.Errorf("%w：找不到 %s", errProjectBotPreflight, executable)
	}
	if program == "npm" && !fileExists(filepath.Join(filepath.Dir(path), "node_modules", "npm", "bin", "npm-cli.js")) {
		return errors.Join(errProjectBotPreflight, errors.New("Node 安装目录没有可复制的 npm"))
	}
	if program == "python" && !fileExists(filepath.Join(filepath.Dir(path), "Lib", "os.py")) {
		return errors.Join(errProjectBotPreflight, errors.New("Python 安装目录缺少标准库"))
	}
	return nil
}

func (b *projectBotBridge) checkProjectBotEnvironment(ctx context.Context, program string) (string, error) {
	program = strings.TrimSpace(program)
	if err := projectBotPreflight(ctx, program); err != nil {
		return "", err
	}
	if program == "cargo" {
		if err := b.checkProjectBotCargoSource(ctx); err != nil {
			return "", err
		}
	}
	return "本机验证环境基础检查通过。验收仍需在候选副本上运行实际命令。", nil
}

func (b *projectBotBridge) checkProjectBotCargoSource(ctx context.Context) error {
	read := b.baseline().file
	if b.turn.Assignment.Code {
		candidate, err := b.readCandidate(ctx, "")
		if err != nil {
			return err
		}
		read = func(ctx context.Context, name string) (projectBotFile, error) {
			return b.codeFile(ctx, candidate, name, false)
		}
	}
	return projectBotCargoOfflineSource(ctx, read)
}

func projectBotCargoOfflineSource(ctx context.Context, read func(context.Context, string) (projectBotFile, error)) error {
	vendor, err := projectBotCargoVendor()
	if err != nil {
		return errors.Join(errProjectBotPreflight, err)
	}
	lock, err := read(ctx, "Cargo.lock")
	if err != nil {
		return errors.Join(errProjectBotPreflight, err)
	}
	if lock.Deleted {
		return nil
	} // The task may be creating the workspace or its lock file.
	if !strings.Contains(string(lock.Data), `source = "registry+`) && !strings.Contains(string(lock.Data), `source = "git+`) {
		return nil
	}
	if vendor != "" {
		return nil
	}
	for _, path := range []string{".cargo/config.toml", ".cargo/config"} {
		file, err := read(ctx, path)
		if err != nil {
			return errors.Join(errProjectBotPreflight, err)
		}
		if !file.Deleted && strings.Contains(string(file.Data), "replace-with") {
			return nil
		}
	}
	return errors.Join(errProjectBotPreflight, errors.New("Cargo.lock 包含外部依赖，未找到项目离线源或 MILEVIA_BOT_CARGO_VENDOR"))
}

func projectBotCargoVendor() (string, error) {
	vendor := strings.TrimSpace(os.Getenv("MILEVIA_BOT_CARGO_VENDOR"))
	if vendor == "" {
		return "", nil
	}
	if info, err := os.Stat(vendor); filepath.IsAbs(vendor) && err == nil && info.IsDir() {
		return vendor, nil
	}
	return "", errors.New("配置的 Cargo 离线依赖目录不可读，请检查 MILEVIA_BOT_CARGO_VENDOR 指向的本机绝对路径")
}
