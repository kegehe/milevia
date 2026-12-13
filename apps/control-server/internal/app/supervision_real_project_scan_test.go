package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 真实项目只读探测（不写入、不提交）：确认最终扫描器在用户项目上的行为与耗时。
// 用 MILEVIA_SCAN_REAL_PROJECT=<项目目录> 启用。
func TestSupervisionRealProjectScanProbe(t *testing.T) {
	root := os.Getenv("MILEVIA_SCAN_REAL_PROJECT")
	if root == "" {
		t.Skip("set MILEVIA_SCAN_REAL_PROJECT")
	}
	if _, err := os.Stat(root); err != nil {
		t.Skipf("project unavailable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	a := snapshotAdmissionForTest(t, root)
	storage := t.TempDir()
	started := time.Now()
	first, err := collectSupervisionWorkspace(ctx, a, storage)
	if err != nil {
		t.Fatalf("collect failed after %s: %v", time.Since(started), err)
	}
	elapsed := time.Since(started)
	second, err := collectSupervisionWorkspaceSticky(ctx, a, storage, nil, supervisionOverBudgetPaths(first.Manifest))
	if err != nil {
		t.Fatalf("sticky collect failed: %v", err)
	}
	files, gaps := 0, []string{}
	var bytes int64
	for _, entry := range first.Manifest.Entries {
		switch {
		case entry.Kind == "file" && entry.Gap == "":
			files++
			bytes += entry.Size
		case entry.Gap == "over_budget_directory":
			gaps = append(gaps, entry.Path)
		}
	}
	t.Logf("root=%s elapsed=%s entries=%d files=%d bytes=%d blobs=%d rules=%d overBudget=%v stable=%v",
		filepath.Base(root), elapsed.Round(time.Millisecond), len(first.Manifest.Entries), files, bytes, len(first.Blobs), len(first.Rules), gaps,
		first.RevisionID == second.RevisionID && first.RulesHash == second.RulesHash)
}
