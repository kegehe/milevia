//go:build windows

package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 启动验证子进程需要保留磁盘上的真实大小写：小写路径会让按原始大小写解析符号链接的
// 工具链（包管理器、构建/测试工具等）把两种写法当成两个根目录，加载两份同名依赖。
// 用于比较/包含性判断的 canonicalWorkspacePath 仍保持小写口径。
func TestResolvedWorkspacePathPreservesWindowsCase(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Projects", "MixedCase")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lowerInput := filepath.Join(strings.ToLower(root), "projects", "mixedcase")
	resolved, err := resolvedWorkspacePath(lowerInput)
	if err != nil {
		t.Fatal(err)
	}
	wantSuffix := filepath.Join("Projects", "MixedCase")
	if !strings.HasSuffix(resolved, wantSuffix) {
		t.Fatalf("resolvedWorkspacePath(%q)=%q want suffix %q", lowerInput, resolved, wantSuffix)
	}
	canonical, err := canonicalWorkspacePath(lowerInput)
	if err != nil {
		t.Fatal(err)
	}
	if canonical != strings.ToLower(resolved) {
		t.Fatalf("canonicalWorkspacePath=%q want lowercase of %q", canonical, resolved)
	}
}
