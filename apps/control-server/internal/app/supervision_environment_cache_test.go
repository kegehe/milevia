package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// 工具链在 node_modules 下自动写入的缓存与运行结果（如 Vitest 的 results.json 含每次
// 运行耗时）会随每次测试变化，但不代表依赖或工具版本变化；不能据此把刚跑出的验证证据
// 立刻判成环境变化。真实依赖文件改动仍必须让指纹变化。
func TestSupervisionEnvironmentFingerprintIgnoresToolCaches(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(t.TempDir(), "tool.exe")
	if err := os.WriteFile(binary, []byte("binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSupervisionSourceForTest(t, root, "src/main.ts", "export const value = 1\n")
	writeSupervisionSourceForTest(t, root, "node_modules/pkg/index.js", "module.exports=1\n")
	fingerprint := func() string {
		t.Helper()
		value, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := fingerprint()
	for _, cache := range []string{
		"node_modules/.vite/vitest/hash/results.json",
		"node_modules/.vite-temp/config.timestamp",
		"node_modules/.vitest/results.json",
	} {
		writeSupervisionSourceForTest(t, root, cache, `{"duration":1}`)
		if fingerprint() != before {
			t.Fatalf("tool cache %s incorrectly invalidated environment evidence", cache)
		}
		writeSupervisionSourceForTest(t, root, cache, `{"duration":2}`)
		if fingerprint() != before {
			t.Fatalf("changed tool cache %s incorrectly invalidated environment evidence", cache)
		}
	}
	writeSupervisionSourceForTest(t, root, "node_modules/pkg/index.js", "module.exports=2\n")
	if fingerprint() == before {
		t.Fatal("real dependency change did not affect environment fingerprint")
	}
}
