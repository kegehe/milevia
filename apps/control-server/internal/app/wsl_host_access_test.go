package app

import (
	"context"
	"errors"
	"runtime"
	"testing"
)

// 背景：Windows 的 9P 重定向服务会在任何进程 stat \\wsl$ 时拉起
// `wsl.exe --update --confirm --prompt-before-exit`（交互式安装提示）。
// 本机未安装 WSL 时，所有会下发文件系统调用的 WSL UNC 入口都必须直接失败，
// 而纯字符串的路径解析（工作区保护等）必须继续可用。
func TestWSLUncHostAccessBlockedWithoutWSL(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("WSL UNC host access only applies to Windows")
	}
	if wslInstalled() {
		t.Skip("WSL is installed on this machine")
	}

	const root = `\\wsl$\Ubuntu\home\user\project`
	if !isWSLUncPath(root) {
		t.Fatalf("fixture is not a WSL UNC path: %q", root)
	}
	if err := guardWSLUncHostAccess(root); !errors.Is(err, errWSLUncHostAccess) {
		t.Fatalf("guardWSLUncHostAccess = %v; want %v", err, errWSLUncHostAccess)
	}
	// allowedPathForRunner 是多个目录选择与项目校验接口的公共入口。它必须在
	// 字符串范围校验后、调用方下发 os.Stat/os.ReadDir 之前继续保留同一门禁。
	server := &Server{runnerRegistry: newRunnerRegistry()}
	server.runnerRegistry.register("wsl-local", nil, RunnerMeta{
		ID: "wsl-local", Environment: "wsl", Roots: []RootEntry{{Path: `\\wsl$\Ubuntu\home\user`}},
	})
	if _, err := server.allowedPathForRunner(root, "wsl-local"); !errors.Is(err, errWSLUncHostAccess) {
		t.Fatalf("allowedPathForRunner = %v; want %v", err, errWSLUncHostAccess)
	}
	local := t.TempDir()
	roots := filterHostAccessibleSkillRoots([]skillScanRoot{{absPath: root}, {absPath: local}})
	if len(roots) != 1 || roots[0].absPath != local {
		t.Fatalf("filterHostAccessibleSkillRoots = %+v; want only %q", roots, local)
	}
	for _, extended := range []string{
		`\\wsl$`,
		`//WSL.LOCALHOST`,
		`\\?\UNC\wsl$\Ubuntu\home\user\project`,
		`\\?\UNC\wsl.localhost\Ubuntu\home\user\project`,
		`\\?\UNC\wsl$`,
		`\\?\UNC\WSL.LOCALHOST`,
		`\\.\UNC\wsl$\Ubuntu\home\user\project`,
	} {
		if err := guardWSLUncHostAccess(extended); !errors.Is(err, errWSLUncHostAccess) {
			t.Errorf("guardWSLUncHostAccess(%q) = %v; want %v", extended, err, errWSLUncHostAccess)
		}
		if _, err := server.allowedPathForRunner(extended, "wsl-local"); !errors.Is(err, errWSLUncHostAccess) {
			t.Errorf("allowedPathForRunner(%q) = %v; want %v", extended, err, errWSLUncHostAccess)
		}
	}
	// 普通扩展 UNC 不是 WSL，不能被误拦。
	if err := guardWSLUncHostAccess(`\\?\UNC\server\share\file.txt`); err != nil {
		t.Errorf("guardWSLUncHostAccess on SMB UNC = %v; want nil", err)
	}
	if _, err := canonicalWorkspacePath(root + `\sub`); !errors.Is(err, errWSLUncHostAccess) {
		t.Fatalf("canonicalWorkspacePath = %v; want %v", err, errWSLUncHostAccess)
	}
	for _, source := range []string{"mcp-json", "codex-project"} {
		candidate := mcpImportCandidate{Source: source, SourcePath: root + `\.mcp.json`}
		if _, _, err := server.lookupImportValues(context.Background(), candidate); !errors.Is(err, errWSLUncHostAccess) {
			t.Errorf("lookupImportValues(%q) = %v; want %v", source, err, errWSLUncHostAccess)
		}
	}

	fs := &LocalFilesystem{projectPath: root}
	for name, call := range map[string]func() error{
		"ReadDir":  func() error { _, err := fs.ReadDir(context.Background(), ""); return err },
		"ReadFile": func() error { _, err := fs.ReadFile(context.Background(), "a.txt"); return err },
		"Stat":     func() error { _, err := fs.Stat(context.Background(), "a.txt"); return err },
		"Search":   func() error { _, err := fs.Search(context.Background(), "", "a"); return err },
		"WriteFile": func() error {
			return fs.WriteFile(context.Background(), "a.txt", []byte("x"), fileWriteOptions{})
		},
		"Mkdir":  func() error { return fs.Mkdir(context.Background(), "dir") },
		"Remove": func() error { return fs.Remove(context.Background(), "a.txt") },
		"Rename": func() error { return fs.Rename(context.Background(), "a.txt", "b.txt") },
		"Move": func() error {
			_, err := fs.moveEntry(fileMove{OldPath: "a.txt", TargetDir: ""}, "b.txt", nil)
			return err
		},
	} {
		if err := call(); !errors.Is(err, errWSLUncHostAccess) {
			t.Errorf("%s on WSL UNC without WSL = %v; want %v", name, err, errWSLUncHostAccess)
		}
	}

	// 纯字符串解析不访问磁盘，必须继续可用：工作区保护依赖它归一化历史 WSL 路径。
	if got, err := fs.resolvePath(`sub\..\a.txt`); err != nil || got != root+`\a.txt` {
		t.Fatalf("string-only resolvePath = %q, %v; want %q", got, err, root+`\a.txt`)
	}
	if got, err := fs.resolveMutationPath("dir/new.txt"); err != nil || got != root+`\dir\new.txt` {
		t.Fatalf("string-only resolveMutationPath = %q, %v", got, err)
	}
}
