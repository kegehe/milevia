package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeOverBudgetDirectoryForTest(t *testing.T, root, name string) {
	t.Helper()
	for index := 0; index <= supervisionSnapshotEntryLimit; index++ {
		writeSupervisionSourceForTest(t, root, fmt.Sprintf("%s/%05d.bin", name, index), "x")
	}
}

// 目录规模在阈值附近波动时，同一会话不应反复产生漂移：基线里被自动排除的目录
// 沿用排除状态，即使它已经缩小到预算以内。
func TestSupervisionStickyKeepsExcludedDirectoryAfterItShrinks(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	writeOverBudgetDirectoryForTest(t, root, "storage/items")
	a := snapshotAdmissionForTest(t, root)
	first, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil {
		t.Fatal(err)
	}
	if got := supervisionOverBudgetPaths(first.Manifest); len(got) != 1 || got[0] != "storage/items" {
		t.Fatalf("over-budget paths = %v", got)
	}
	if err := os.RemoveAll(filepath.Join(root, "storage", "items")); err != nil {
		t.Fatal(err)
	}
	writeSupervisionSourceForTest(t, root, "storage/items/keep.bin", "x")
	same, err := collectSupervisionWorkspaceSticky(context.Background(), a, storage, nil, supervisionOverBudgetPaths(first.Manifest))
	if err != nil || same.RevisionID != first.RevisionID || same.RulesHash != first.RulesHash {
		t.Fatalf("shrunk directory changed a sticky baseline: %v", err)
	}
	// 没有历史的新会话按当前规模重新判定：目录已被重新纳入。
	fresh, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.RevisionID == first.RevisionID {
		t.Fatal("a fresh baseline did not pick the directory back up")
	}
	covered := false
	for _, entry := range fresh.Manifest.Entries {
		if entry.Path == "storage/items/keep.bin" && entry.Kind == "file" && entry.Gap == "" {
			covered = true
		}
	}
	if !covered {
		t.Fatal("fresh baseline did not cover the shrunk directory")
	}
}

// 被自动排除的目录被删除后仍在原位置留下缺口条目：运行时数据目录的清理不是
// 源码变化，条目顺序也不能因为补记而改变。
func TestSupervisionStickyKeepsPositionOfDeletedDirectory(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	writeOverBudgetDirectoryForTest(t, root, "storage/a")
	writeSupervisionSourceForTest(t, root, "storage/z.txt", "tail\n")
	a := snapshotAdmissionForTest(t, root)
	first, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "storage", "a")); err != nil {
		t.Fatal(err)
	}
	same, err := collectSupervisionWorkspaceSticky(context.Background(), a, storage, nil, supervisionOverBudgetPaths(first.Manifest))
	if err != nil || same.RevisionID != first.RevisionID {
		t.Fatalf("deleting an excluded directory drifted the baseline: %v", err)
	}
	// 同一目录被排除后又被重新创建，仍按粘性排除，不重新纳入。
	writeSupervisionSourceForTest(t, root, "storage/a/00000.bin", "x")
	again, err := collectSupervisionWorkspaceSticky(context.Background(), a, storage, nil, supervisionOverBudgetPaths(first.Manifest))
	if err != nil || again.RevisionID != first.RevisionID {
		t.Fatalf("recreated excluded directory drifted the baseline: %v", err)
	}
	// 排除范围内的内容变化同样不影响基线。
	writeSupervisionSourceForTest(t, root, "storage/a/00000.bin", "changed")
	changed, err := collectSupervisionWorkspaceSticky(context.Background(), a, storage, nil, supervisionOverBudgetPaths(first.Manifest))
	if err != nil || changed.RevisionID != first.RevisionID {
		t.Fatalf("excluded directory content changed the baseline: %v", err)
	}
}

func TestNormalizeSupervisionSticky(t *testing.T) {
	got := normalizeSupervisionSticky([]string{"storage/items", "./storage/items/", "storage\\items", "../outside", "/abs", "a//b", "x/../y", ".", "", "storage/other", "node_modules"})
	if want := []string{"node_modules", "storage/items", "storage/other"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized sticky = %v, want %v", got, want)
	}
	many := make([]string, 0, supervisionStickyLimit+50)
	for index := 0; index < supervisionStickyLimit+50; index++ {
		many = append(many, fmt.Sprintf("dir/%04d", index))
	}
	if got := normalizeSupervisionSticky(many); len(got) != supervisionStickyLimit {
		t.Fatalf("sticky limit not enforced: %d", len(got))
	}
	if got := normalizeSupervisionSticky(nil); got == nil || len(got) != 0 {
		t.Fatalf("nil sticky = %#v", got)
	}
}

// 会话级验证：采集走的是会话当前基线的粘性范围，而不是每次重新判定。
func TestSupervisionStickyScopeSurvivesShrinkingDirectory(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	writeSupervisionSourceForTest(t, p.Path, "main.go", "package main\n")
	writeOverBudgetDirectoryForTest(t, p.Path, "storage/items")
	ss = startSupervisionForTest(t, s, ss.ID, now)
	first, err := s.captureSupervisionProjectContext(context.Background(), ss.ID, ss.StateVersion)
	if err != nil {
		t.Fatal(err)
	}
	sticky, err := loadSupervisionStickyOverBudget(context.Background(), s.db, ss.ID)
	if err != nil || len(sticky) != 1 || sticky[0] != "storage/items" {
		t.Fatalf("sticky scope = %v, %v", sticky, err)
	}
	if err := os.RemoveAll(filepath.Join(p.Path, "storage", "items")); err != nil {
		t.Fatal(err)
	}
	writeSupervisionSourceForTest(t, p.Path, "storage/items/keep.bin", "x")
	before := supervisionSessionForTest(t, s, ss.ID)
	second, err := s.captureSupervisionProjectContext(context.Background(), ss.ID, before.StateVersion)
	if err != nil || second.ID != first.ID || supervisionSessionForTest(t, s, ss.ID).StateVersion != before.StateVersion {
		t.Fatalf("shrinking an excluded directory drifted the baseline: %v", err)
	}
	// 粘性只防抖，不会掩盖真实源码变化。
	writeSupervisionSourceForTest(t, p.Path, "main.go", "package changed\n")
	if _, err := s.captureSupervisionProjectContext(context.Background(), ss.ID, before.StateVersion); !errors.Is(err, errSupervisionSnapshotChanged) {
		t.Fatalf("source change under a sticky baseline was not fenced: %v", err)
	}
}

// 预判整体关闭时必须退回“读正文、超出即回滚”的旧路径，结论不变。
func TestSupervisionSnapshotFallsBackToRunningCountsWithoutMeasurement(t *testing.T) {
	previous := supervisionMeasureProbeLimit
	supervisionMeasureProbeLimit = -1
	defer func() { supervisionMeasureProbeLimit = previous }()
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	writeOverBudgetDirectoryForTest(t, root, "storage/items")
	collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage)
	if err != nil {
		t.Fatal(err)
	}
	gap, descended, main := false, false, false
	for _, entry := range collected.Manifest.Entries {
		switch {
		case entry.Path == "storage/items":
			gap = entry.Kind == "excluded" && entry.Gap == "over_budget_directory"
		case entry.Path == "main.go":
			main = entry.Kind == "file" && entry.Gap == ""
		case len(entry.Path) > len("storage/items/") && entry.Path[:len("storage/items/")] == "storage/items/":
			descended = true
		}
	}
	if !gap || descended || !main {
		t.Fatalf("fallback over-budget gap=%v descended=%v main=%v", gap, descended, main)
	}
	if len(collected.Blobs) != 1 {
		t.Fatalf("rolled back content stayed in the content table: %d blobs", len(collected.Blobs))
	}
}

func TestSupervisionIgnoreNarrowingOnly(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	writeSupervisionSourceForTest(t, root, "storage/items/a.bin", "data")
	writeSupervisionSourceForTest(t, root, "uploads/b.bin", "data")
	a := snapshotAdmissionForTest(t, root)
	base, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil {
		t.Fatal(err)
	}
	narrow, err := collectSupervisionWorkspace(context.Background(), a, storage, "storage")
	if err != nil {
		t.Fatal(err)
	}
	if !supervisionIgnoreNarrowingOnly(base.Manifest, narrow.Manifest) {
		t.Fatal("adding an ignore was not recognized as a pure narrowing")
	}
	if supervisionIgnoreNarrowingOnly(narrow.Manifest, base.Manifest) {
		t.Fatal("removing an ignore was treated as narrowing")
	}
	if supervisionIgnoreNarrowingOnly(narrow.Manifest, narrow.Manifest) {
		t.Fatal("identical ignore lists were treated as narrowing")
	}
	if supervisionIgnoreNarrowingOnly(base.Manifest, base.Manifest) {
		t.Fatal("empty ignore list was treated as narrowing")
	}
	// 伴随源码变化、伴随忽略范围外的删除、伴随新增文件，都不是“只有忽略范围变了”。
	writeSupervisionSourceForTest(t, root, "main.go", "package changed\n")
	changed, err := collectSupervisionWorkspace(context.Background(), a, storage, "storage")
	if err != nil {
		t.Fatal(err)
	}
	if supervisionIgnoreNarrowingOnly(base.Manifest, changed.Manifest) {
		t.Fatal("source change was hidden by ignore narrowing")
	}
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	if err := os.Remove(filepath.Join(root, "uploads", "b.bin")); err != nil {
		t.Fatal(err)
	}
	deleted, err := collectSupervisionWorkspace(context.Background(), a, storage, "storage")
	if err != nil {
		t.Fatal(err)
	}
	if supervisionIgnoreNarrowingOnly(base.Manifest, deleted.Manifest) {
		t.Fatal("deletion outside the new ignore was hidden by narrowing")
	}
	writeSupervisionSourceForTest(t, root, "uploads/b.bin", "data")
	writeSupervisionSourceForTest(t, root, "uploads/new.bin", "data")
	added, err := collectSupervisionWorkspace(context.Background(), a, storage, "storage")
	if err != nil {
		t.Fatal(err)
	}
	if supervisionIgnoreNarrowingOnly(base.Manifest, added.Manifest) {
		t.Fatal("new file outside the new ignore was hidden by narrowing")
	}
}

// 会话级验证：用户新增忽略目录后，下一次采集自动接纳，不把会话挂成“需要处理”；
// 取消忽略（覆盖变多）仍然必须显式接受。
func TestSupervisionIgnoreNarrowingIsAcceptedWithoutFencing(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	writeSupervisionSourceForTest(t, p.Path, "main.go", "package main\n")
	writeSupervisionSourceForTest(t, p.Path, "storage/items/a.bin", "data")
	ss = startSupervisionForTest(t, s, ss.ID, now)
	first, err := s.captureSupervisionProjectContext(ctx, ss.ID, ss.StateVersion)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveSupervisionProjectIgnores(ctx, s.db, p.ID, []string{"storage"}); err != nil {
		t.Fatal(err)
	}
	before := supervisionSessionForTest(t, s, ss.ID)
	second, err := s.captureSupervisionProjectContext(ctx, ss.ID, before.StateVersion)
	if err != nil || second.ID == first.ID {
		t.Fatalf("ignore narrowing was not accepted: %v", err)
	}
	if after := supervisionSessionForTest(t, s, ss.ID); after.State != "running" || after.Reason != "" {
		t.Fatalf("ignore narrowing fenced the session: %+v", after)
	}
	var payload string
	if err := s.db.QueryRowContext(ctx, `select payload from supervision_events where session_id=? and type='context.captured' order by seq desc limit 1`, ss.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "ignore_narrowed") {
		t.Fatalf("auto acceptance was not recorded: %s", payload)
	}
	// 取消忽略让基线覆盖变多：必须显式接受。
	if err := saveSupervisionProjectIgnores(ctx, s.db, p.ID, nil); err != nil {
		t.Fatal(err)
	}
	current := supervisionSessionForTest(t, s, ss.ID)
	if _, err := s.captureSupervisionProjectContext(ctx, ss.ID, current.StateVersion); !errors.Is(err, errSupervisionSnapshotChanged) {
		t.Fatalf("widening the baseline was accepted automatically: %v", err)
	}
	if after := supervisionSessionForTest(t, s, ss.ID); after.State != "needs_input" || after.Reason != "workspace_or_rules_drift" {
		t.Fatalf("widening did not fence the session: %+v", after)
	}
}

func TestSupervisionExcludedPathsListIgnoredAndOverBudget(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	writeOverBudgetDirectoryForTest(t, root, "storage/items")
	collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage, "uploads")
	if err != nil {
		t.Fatal(err)
	}
	want := []supervisionExcludedPath{{Path: "storage/items", Reason: "over_budget_directory"}, {Path: "uploads", Reason: "project_ignored"}}
	if got := supervisionExcludedPaths(collected.Manifest); !reflect.DeepEqual(got, want) {
		t.Fatalf("excluded paths = %v, want %v", got, want)
	}
}

// 调度观察必须单独列出基线未覆盖的路径：清单分页时它们可能不在窗口里。
func TestSupervisionSchedulerObservationListsExcludedPaths(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	writeSupervisionSourceForTest(t, p.Path, "main.go", "package main\n")
	writeOverBudgetDirectoryForTest(t, p.Path, "storage/items")
	if err := saveSupervisionProjectIgnores(ctx, s.db, p.ID, []string{"uploads"}); err != nil {
		t.Fatal(err)
	}
	ss = startSupervisionForTest(t, s, ss.ID, now)
	if _, err := s.captureSupervisionProjectContext(ctx, ss.ID, ss.StateVersion); err != nil {
		t.Fatal(err)
	}
	_, d := decisionForTest(t, s, ss.ID, time.Now().UTC())
	raw, _, err := s.supervisionSchedulerInput(ctx, d.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	var input supervisionSchedulerInput
	if err := json.Unmarshal(raw, &input); err != nil || input.ProjectContext == nil {
		t.Fatalf("scheduler observation = %v", err)
	}
	want := []supervisionExcludedPath{{Path: "storage/items", Reason: "over_budget_directory"}, {Path: "uploads", Reason: "project_ignored"}}
	if !reflect.DeepEqual(input.ProjectContext.Excluded, want) {
		t.Fatalf("observation excluded = %v, want %v", input.ProjectContext.Excluded, want)
	}
}

// 回滚的子树里读到的规则必须一起回滚：第二趟扫描把该目录当作粘性缺口直接排除，
// 只补它直接子级的规则；留着深层规则会让两趟的规则指纹不同，稳定的工作区也会被
// 报成“采集期间发生变化”。
func TestSupervisionSnapshotRollsBackRulesOfExcludedSubtree(t *testing.T) {
	previous := supervisionMeasureProbeLimit
	supervisionMeasureProbeLimit = -1
	defer func() { supervisionMeasureProbeLimit = previous }()
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	writeSupervisionSourceForTest(t, root, "data/AGENTS.md", "data rules\n")
	writeSupervisionSourceForTest(t, root, "data/big/CLAUDE.md", "big rules\n")
	writeSupervisionSourceForTest(t, root, "data/sub/AGENTS.md", "deep rules\n")
	chunk := strings.Repeat("x", supervisionSnapshotFileLimit)
	// 名字排在 big/sub 之后：遍历先读到它们的规则，再因 data 自身超出预算而回滚。
	for index := 0; index <= supervisionSnapshotTotalLimit/supervisionSnapshotFileLimit; index++ {
		writeSupervisionSourceForTest(t, root, fmt.Sprintf("data/z%02d.bin", index), chunk)
		writeSupervisionSourceForTest(t, root, fmt.Sprintf("data/big/%02d.bin", index), chunk)
	}
	collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage)
	if err != nil {
		t.Fatalf("stable workspace reported a change: %v", err)
	}
	if len(collected.Rules) != 1 || !strings.EqualFold(collected.Rules[0].Source, "data/AGENTS.md") {
		t.Fatalf("rules of a rolled back subtree survived: %#v", collected.Rules)
	}
	gap := false
	for _, entry := range collected.Manifest.Entries {
		if entry.Path == "data" && entry.Kind == "excluded" && entry.Gap == "over_budget_directory" {
			gap = true
		}
		if strings.HasPrefix(entry.Path, "data/") {
			t.Fatalf("excluded subtree entered the manifest: %s", entry.Path)
		}
	}
	if !gap || len(collected.Blobs) != 1 {
		t.Fatalf("gap=%v blobs=%d", gap, len(collected.Blobs))
	}
}

// 预检只数真正进入清单的子项：忽略与生成产物不占条目。d 恰好 10000 个清单条目时
// 整个项目是 10001 项，必须如实失败，而不是把 d 悄悄记成缺口。
func TestSupervisionSnapshotPreCheckCountsOnlyManifestEntries(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	for index := 0; index < supervisionSnapshotEntryLimit-1; index++ {
		writeSupervisionSourceForTest(t, root, fmt.Sprintf("d/%05d.txt", index), "x")
	}
	writeSupervisionSourceForTest(t, root, "d/cache.pyc", "x")
	a := snapshotAdmissionForTest(t, root)
	if _, err := collectSupervisionWorkspace(context.Background(), a, storage); err == nil || !strings.Contains(err.Error(), supervisionSnapshotLimitPrefix) {
		t.Fatalf("project one entry over budget was accepted or failed for another reason: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "d", "00000.txt")); err != nil {
		t.Fatal(err)
	}
	collected, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil {
		t.Fatal(err)
	}
	if len(collected.Manifest.Entries) != supervisionSnapshotEntryLimit {
		t.Fatalf("manifest entries = %d", len(collected.Manifest.Entries))
	}
	for _, entry := range collected.Manifest.Entries {
		if entry.Gap == "over_budget_directory" {
			t.Fatalf("directory that fits was excluded: %s", entry.Path)
		}
	}
}

// 忽略配置的缺口条目只预留一次名额：根目录 9999 项 + 1 个忽略缺口正好 10000 项。
func TestSupervisionSnapshotRootQuotaCountsIgnoreGapsOnce(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	for index := 0; index < supervisionSnapshotEntryLimit-2; index++ {
		writeSupervisionSourceForTest(t, root, fmt.Sprintf("%05d.txt", index), "x")
	}
	collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage, "uploads")
	if err != nil {
		t.Fatalf("project exactly at the limit was rejected: %v", err)
	}
	if len(collected.Manifest.Entries) != supervisionSnapshotEntryLimit {
		t.Fatalf("manifest entries = %d", len(collected.Manifest.Entries))
	}
}

// 遍历时被排除的普通文件（敏感路径）不读正文，预判也不能把它们计入字节。
func TestSupervisionSnapshotMeasureSkipsSensitiveFileBytes(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	chunk := strings.Repeat("k", 1<<20)
	for index := 0; index < 70; index++ {
		writeSupervisionSourceForTest(t, root, fmt.Sprintf("certs/%02d.pem", index), chunk)
	}
	collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage)
	if err != nil {
		t.Fatal(err)
	}
	sensitive := 0
	for _, entry := range collected.Manifest.Entries {
		if entry.Gap == "over_budget_directory" {
			t.Fatalf("directory of excluded files was treated as over budget: %s", entry.Path)
		}
		if entry.Kind == "excluded" && entry.Gap == "sensitive_path" {
			sensitive++
		}
	}
	if sensitive != 70 || len(collected.Blobs) != 1 {
		t.Fatalf("sensitive entries=%d blobs=%d", sensitive, len(collected.Blobs))
	}
}

// 既在粘性集合里、又被忽略配置覆盖且已删除的目录：采集不能报 ENOENT。
func TestSupervisionStickyDirectoryDeletedAfterBeingIgnored(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	writeOverBudgetDirectoryForTest(t, root, "data")
	a := snapshotAdmissionForTest(t, root)
	first, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil {
		t.Fatal(err)
	}
	if got := supervisionOverBudgetPaths(first.Manifest); len(got) != 1 || got[0] != "data" {
		t.Fatalf("over-budget paths = %v", got)
	}
	if err := os.RemoveAll(filepath.Join(root, "data")); err != nil {
		t.Fatal(err)
	}
	collected, err := collectSupervisionWorkspaceSticky(context.Background(), a, storage, []string{"data"}, supervisionOverBudgetPaths(first.Manifest))
	if err != nil {
		t.Fatalf("deleted directory that is both sticky and ignored broke the capture: %v", err)
	}
	for _, entry := range collected.Manifest.Entries {
		if entry.Gap == "over_budget_directory" {
			t.Fatalf("ignored path kept an over-budget gap: %#v", entry)
		}
	}
}

// 预判关闭时，遍历在读取子项的过程中判定超预算并回滚：结论必须与预判路径一致
// （缺口、不下钻、正文表不残留）。这里不观察“读了多少名字”，只钉结果。
func TestSupervisionSnapshotRollsBackDirectoryOverEntryBudgetWithoutMeasurement(t *testing.T) {
	previous := supervisionMeasureProbeLimit
	supervisionMeasureProbeLimit = -1
	defer func() { supervisionMeasureProbeLimit = previous }()
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	writeOverBudgetDirectoryForTest(t, root, "d")
	collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage)
	if err != nil {
		t.Fatal(err)
	}
	gap, descended := false, false
	for _, entry := range collected.Manifest.Entries {
		if entry.Path == "d" && entry.Kind == "excluded" && entry.Gap == "over_budget_directory" {
			gap = true
		}
		if strings.HasPrefix(entry.Path, "d/") {
			descended = true
		}
	}
	if !gap || descended || len(collected.Blobs) != 1 {
		t.Fatalf("gap=%v descended=%v blobs=%d", gap, descended, len(collected.Blobs))
	}
}

// 补记的粘性子项与读取到的子项用同一判据计数：既在粘性集合、又被忽略覆盖且已删除
// 的路径不占任何清单名额，不能让它把刚好放得下的根目录挤成超预算。
func TestSupervisionStickyChildCoveredByIgnoreDoesNotConsumeBudget(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	for index := 0; index < supervisionSnapshotEntryLimit-2; index++ {
		writeSupervisionSourceForTest(t, root, fmt.Sprintf("%05d.txt", index), "x")
	}
	collected, err := collectSupervisionWorkspaceSticky(context.Background(), snapshotAdmissionForTest(t, root), storage, []string{"uploads"}, []string{"uploads"})
	if err != nil {
		t.Fatalf("deleted sticky path covered by an ignore consumed budget: %v", err)
	}
	if len(collected.Manifest.Entries) != supervisionSnapshotEntryLimit {
		t.Fatalf("manifest entries = %d", len(collected.Manifest.Entries))
	}
}
