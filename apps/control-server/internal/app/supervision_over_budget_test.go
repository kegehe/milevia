package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 单个目录自身就超出基线预算时它本来就不可能被覆盖：记成缺口并继续，而不是让
// 整次采集失败。用户不需要为此声明任何东西。
func TestSupervisionSnapshotAutoExcludesOverBudgetDirectory(t *testing.T) {
	// 关掉预判，走“遍历读名字、超出即回滚”的路径：下面的规则文件才会真的落在
	// 被截断的名字列表之外，只能靠固定文件名探测找到。
	previous := supervisionMeasureProbeLimit
	supervisionMeasureProbeLimit = -1
	defer func() { supervisionMeasureProbeLimit = previous }()
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	// 名字列表在判定超预算时被截断，排在数字文件名之后的规则文件只能靠固定文件名
	// 探测找到（大小写不敏感的文件系统上探测用的名字可能与磁盘大小写不同）。
	writeSupervisionSourceForTest(t, root, "storage/items/agents.md", "storage rules\n")
	for index := 0; index <= supervisionSnapshotEntryLimit+300; index++ {
		writeSupervisionSourceForTest(t, root, fmt.Sprintf("storage/items/%05d.bin", index), "x")
	}
	a := snapshotAdmissionForTest(t, root)
	collected, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil {
		t.Fatal(err)
	}
	gap, descended, main := false, false, false
	for _, entry := range collected.Manifest.Entries {
		switch {
		case entry.Path == "storage/items":
			gap = entry.Kind == "excluded" && entry.Gap == "over_budget_directory"
		case strings.HasPrefix(entry.Path, "storage/items/"):
			descended = true
		case entry.Path == "main.go":
			main = entry.Kind == "file" && entry.Gap == ""
		}
	}
	if !gap || descended || !main {
		t.Fatalf("over-budget directory gap=%v descended=%v main=%v", gap, descended, main)
	}
	if len(collected.Blobs) != 1 {
		t.Fatalf("rolled back content stayed in the content table: %d blobs", len(collected.Blobs))
	}
	rules := false
	for _, rule := range collected.Rules {
		if strings.EqualFold(rule.Source, "storage/items/agents.md") && rule.Content == "storage rules\n" {
			rules = true
		}
	}
	if !rules {
		t.Fatal("direct child rule beyond the truncated name list was dropped silently")
	}
	writeSupervisionSourceForTest(t, root, "storage/items/00000.bin", "changed")
	same, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil || same.RevisionID != collected.RevisionID {
		t.Fatalf("content of an over-budget directory changed the baseline: %v", err)
	}

	makePlan := func(scope string) supervisionTaskPlan {
		return supervisionTaskPlan{Goal: "over budget", Scope: []string{scope}, Acceptance: []supervisionAcceptancePoint{{ID: "check", Requirement: "expected", Kind: "command", Verification: "run", Critical: true}}, Environment: []string{"runtime"}, Review: []string{"inspect"}}
	}
	inside := makePlan("storage/items/new.bin")
	if err := validateSupervisionPlan(&inside, collected.Manifest); err == nil {
		t.Fatal("scope inside an over-budget directory was accepted")
	}
	ancestor := makePlan("storage")
	if err := validateSupervisionPlan(&ancestor, collected.Manifest); err != nil {
		t.Fatalf("ancestor of an over-budget directory is not a valid scope: %v", err)
	}
	pc := supervisionProjectContext{Manifest: collected.Manifest}
	if err := validateSupervisionEdits([]supervisionEdit{{Path: "storage/items/new.bin", Content: "x"}}, ancestor, pc); err == nil {
		t.Fatal("edit into an over-budget directory was accepted")
	}
	if got := supervisionOverBudgetPaths(collected.Manifest); len(got) != 1 || got[0] != "storage/items" {
		t.Fatalf("over-budget paths = %v", got)
	}
}

// 项目本身超出预算时不能把整个项目记成缺口，必须如实失败。
func TestSupervisionSnapshotStillFailsWhenProjectItselfExceedsBudget(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	for index := 0; index <= supervisionSnapshotEntryLimit; index++ {
		writeSupervisionSourceForTest(t, root, fmt.Sprintf("%05d.bin", index), "x")
	}
	if _, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage); err == nil || !strings.Contains(err.Error(), supervisionSnapshotLimitPrefix) {
		t.Fatalf("project over budget was accepted: %v", err)
	}
}

func TestSupervisionSnapshotHandles128MiBBoundary(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	admission := snapshotAdmissionForTest(t, root)
	dir := "assets"
	for index := 0; index < 32; index++ {
		name := fmt.Sprintf("%s/%02d.bin", dir, index)
		writeSupervisionSourceForTest(t, root, name, "")
		if err := os.Truncate(filepath.Join(root, filepath.FromSlash(name)), 4<<20); err != nil {
			t.Fatal(err)
		}
	}
	collected, err := collectSupervisionWorkspace(context.Background(), admission, storage)
	if err != nil || len(supervisionOverBudgetPaths(collected.Manifest)) != 0 || len(collected.Manifest.Entries) != 34 {
		t.Fatalf("exactly 128 MiB should fit: entries=%d, gaps=%v, err=%v", len(collected.Manifest.Entries), supervisionOverBudgetPaths(collected.Manifest), err)
	}
	// An upgrade keeps exclusions already recorded by old sessions.
	old, err := collectSupervisionWorkspaceSticky(context.Background(), admission, storage, nil, []string{dir})
	if gaps := supervisionOverBudgetPaths(old.Manifest); err != nil || len(gaps) != 1 || gaps[0] != dir {
		t.Fatalf("lost the existing exclusion: gaps=%v, err=%v", gaps, err)
	}
	writeSupervisionSourceForTest(t, root, "main.txt", "x")
	if _, err := collectSupervisionWorkspace(context.Background(), admission, storage); err != nil {
		t.Fatalf("binary fingerprints consumed the retained-text budget: %v", err)
	}
	text := strings.Repeat("x", supervisionSnapshotFileLimit)
	for index := 0; index < 32; index++ {
		writeSupervisionSourceForTest(t, root, fmt.Sprintf("%s/%02d.bin", dir, index), text)
	}
	_, err = collectSupervisionWorkspace(context.Background(), admission, storage)
	if err == nil || !strings.Contains(err.Error(), "正文累计超过 128 MiB") {
		t.Fatalf("expected a root limit error one byte above 128 MiB, got %v", err)
	}
}

func TestSupervisionEnvironmentFingerprintSkipsOverBudgetDirectories(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Skipf("test binary unavailable: %v", err)
	}
	root := t.TempDir()
	writeSupervisionSourceForTest(t, root, "storage/blob.bin", "first")
	writeSupervisionSourceForTest(t, root, "storage/package-lock.json", "first")
	writeSupervisionSourceForTest(t, root, "src/app.js", "module.exports=1;\n")
	before, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, nil, []string{"storage"})
	if err != nil {
		t.Fatal(err)
	}
	writeSupervisionSourceForTest(t, root, "storage/blob.bin", "second")
	after, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, nil, []string{"storage"})
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("over-budget directory changed the environment fingerprint")
	}
	// 直接子级的依赖锁文件仍必须纳入，否则依赖被替换后旧证据仍然有效。
	writeSupervisionSourceForTest(t, root, "storage/package-lock.json", "second")
	lock, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, nil, []string{"storage"})
	if err != nil {
		t.Fatal(err)
	}
	if lock == after {
		t.Fatal("lock file under an over-budget directory was not fingerprinted")
	}
}

// 含多个超预算子目录的父目录不能被连带排除：子目录的探测成本不参与父目录的判定，
// 否则父目录里的真实源码会被静默丢出基线。
func TestSupervisionSnapshotKeepsParentWithMultipleOverBudgetChildren(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "data/src/main.go", "package main\n")
	chunk := strings.Repeat("x", supervisionSnapshotFileLimit)
	for _, name := range []string{"data/a", "data/b"} {
		for index := 0; index <= supervisionSnapshotTotalLimit/supervisionSnapshotFileLimit; index++ {
			writeSupervisionSourceForTest(t, root, fmt.Sprintf("%s/%02d.bin", name, index), chunk)
		}
	}
	collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage)
	if err != nil {
		t.Fatal(err)
	}
	gaps := supervisionOverBudgetPaths(collected.Manifest)
	if len(gaps) != 2 || gaps[0] != "data/a" || gaps[1] != "data/b" {
		t.Fatalf("over-budget paths = %v", gaps)
	}
	source, parent := false, false
	for _, entry := range collected.Manifest.Entries {
		if entry.Path == "data/src/main.go" && entry.Kind == "file" && entry.Gap == "" {
			source = true
		}
		if entry.Path == "data" && entry.Kind == "directory" && entry.Gap == "" {
			parent = true
		}
	}
	if !source || !parent {
		t.Fatalf("parent of over-budget children was excluded: source=%v parent=%v", source, parent)
	}
	if len(collected.Blobs) != 1 {
		t.Fatalf("rolled back content stayed in the content table: %d blobs", len(collected.Blobs))
	}
}

// 运行中的数据库会持续改写 -wal/-shm/-journal 旁路文件；它们不是稳定输入，
// 留着会让双次采集必然不一致。
func TestSupervisionSnapshotIgnoresSQLiteSidecarFiles(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	writeSupervisionSourceForTest(t, root, "prisma/dev.db", "database")
	writeSupervisionSourceForTest(t, root, "prisma/dev.db-shm", "first")
	writeSupervisionSourceForTest(t, root, "prisma/dev.db-wal", "first")
	writeSupervisionSourceForTest(t, root, "prisma/dev.db-journal", "first")
	a := snapshotAdmissionForTest(t, root)
	before, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range before.Manifest.Entries {
		if strings.HasSuffix(entry.Path, "-shm") || strings.HasSuffix(entry.Path, "-wal") || strings.HasSuffix(entry.Path, "-journal") {
			t.Fatalf("sidecar file captured: %s", entry.Path)
		}
	}
	writeSupervisionSourceForTest(t, root, "prisma/dev.db-shm", "second")
	writeSupervisionSourceForTest(t, root, "prisma/dev.db-wal", "second")
	after, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil || after.RevisionID != before.RevisionID {
		t.Fatalf("sidecar change drifted the baseline: %v", err)
	}
	writeSupervisionSourceForTest(t, root, "prisma/dev.db", "changed database")
	changed, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil || changed.RevisionID == before.RevisionID {
		t.Fatalf("database change was not detected: %v", err)
	}
}

// 忽略目录下名字像锁文件/敏感配置的“目录”不是锁文件：不能带着 force 走进去，
// 把一整棵运行时数据子树算进环境指纹。
func TestSupervisionEnvironmentFingerprintSkipsDirectoriesNamedLikeLockFiles(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Skipf("test binary unavailable: %v", err)
	}
	root := t.TempDir()
	writeSupervisionSourceForTest(t, root, "storage/blob.bin", "first")
	writeSupervisionSourceForTest(t, root, "storage/credentials/data.bin", "first")
	writeSupervisionSourceForTest(t, root, "storage/package-lock.json", "first")
	writeSupervisionSourceForTest(t, root, "src/app.js", "module.exports=1;\n")
	before, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, []string{"storage"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeSupervisionSourceForTest(t, root, "storage/credentials/data.bin", "second")
	after, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, []string{"storage"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("runtime data under a directory named like a lock file changed the environment fingerprint")
	}
	writeSupervisionSourceForTest(t, root, "storage/package-lock.json", "second")
	lock, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, []string{"storage"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if lock == after {
		t.Fatal("direct child lock file under an ignored directory was not fingerprinted")
	}
}

// 忽略目录的直接子级超过即时处理上限后，排在后面的敏感配置仍必须进入环境指纹，
// 否则它被替换后旧证据仍然有效。
func TestSupervisionEnvironmentFingerprintIncludesLateSensitiveFilesInHugeIgnoredDirectory(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Skipf("test binary unavailable: %v", err)
	}
	root := t.TempDir()
	for index := 0; index <= supervisionIgnoredDirectoryProbeLimit+500; index++ {
		writeSupervisionSourceForTest(t, root, fmt.Sprintf("storage/%05d.bin", index), "x")
	}
	writeSupervisionSourceForTest(t, root, "storage/credentials.json", "first")
	before, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, []string{"storage"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeSupervisionSourceForTest(t, root, "storage/credentials.json", "second")
	after, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, []string{"storage"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatal("sensitive file beyond the immediate probe limit was not fingerprinted")
	}
}
