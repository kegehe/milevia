package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/kegehe/milevia/apps/control-server/internal/targetexec"
)

func TestSupervisionIgnoreConfigValidatesAndNormalizes(t *testing.T) {
	valid := [][]string{
		{"storage"},
		{"storage/", "./uploads", `ui\thumbnails`, " storage "},
		{"a/b", "a/c"},
	}
	for _, input := range valid {
		got, err := normalizeSupervisionIgnores(input)
		if err != nil {
			t.Fatalf("%v rejected: %v", input, err)
		}
		for _, value := range got {
			if !validSupervisionIgnorePath(value) {
				t.Fatalf("normalized invalid path %q from %v", value, input)
			}
		}
	}
	if got, err := normalizeSupervisionIgnores([]string{"storage", "storage/"}); err != nil || len(got) != 1 || got[0] != "storage" {
		t.Fatalf("duplicate normalization = %v, %v", got, err)
	}
	// 大小写是目标文件系统的语义：Windows 控制器不能替 Linux 目标合并目录。
	if got, err := normalizeSupervisionIgnores([]string{"Storage", "storage"}); err != nil || len(got) != 2 {
		t.Fatalf("case variants merged = %v, %v", got, err)
	}
	// 收紧校验前的旧非法项在保存时静默清理，其余仍拒绝。
	legacy := map[string]bool{"../legacy": true}
	if got, err := normalizeSupervisionIgnoreValues([]string{"../legacy", "storage"}, legacy); err != nil || len(got) != 1 || got[0] != "storage" {
		t.Fatalf("legacy cleanup = %v, %v", got, err)
	}
	if _, err := normalizeSupervisionIgnoreValues([]string{"../new"}, legacy); err == nil {
		t.Fatal("new unsafe path accepted through legacy cleanup")
	}
	for _, input := range []string{".", "..", "../outside", "/abs", `C:\data`, "a//b", "a/./b", "a\x00b", "AGENTS.md", "docs/CLAUDE.md", "vendor", "apps/web/node_modules", "VENV", "go.sum", "storage/package-lock.json", ".env", "config/.npmrc", strings.Repeat("x", supervisionIgnorePathLimit+1)} {
		if _, err := normalizeSupervisionIgnores([]string{input}); err == nil {
			t.Fatalf("accepted unsafe ignore path %q", input)
		}
	}
	// 超长要有专门的原因，前端按字符计数、服务端按字节计数。
	if _, err := normalizeSupervisionIgnores([]string{strings.Repeat("中", supervisionIgnorePathLimit)}); err == nil || !strings.Contains(err.Error(), "字节") {
		t.Fatalf("overlong path error = %v", err)
	}
	many := make([]string, supervisionIgnoreLimit+1)
	for index := range many {
		many[index] = fmt.Sprintf("dir%d", index)
	}
	if _, err := normalizeSupervisionIgnores(many); err == nil {
		t.Fatal("accepted more ignore entries than the limit")
	}
	// 上限按清理后的有效项计数：旧非法项不占名额。
	legacyMany := make([]string, 0, supervisionIgnoreLimit+3)
	legacyWide := map[string]bool{}
	for index := 0; index < supervisionIgnoreLimit; index++ {
		legacyMany = append(legacyMany, fmt.Sprintf("dir%d", index))
	}
	for index := 0; index < 3; index++ {
		item := fmt.Sprintf("../legacy%d", index)
		legacyMany = append(legacyMany, item)
		legacyWide[item] = true
	}
	if got, err := normalizeSupervisionIgnoreValues(legacyMany, legacyWide); err != nil || len(got) != supervisionIgnoreLimit {
		t.Fatalf("legacy entries consumed the limit = %d, %v", len(got), err)
	}
}

func TestSupervisionSnapshotRecordsProjectIgnoredDirectory(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	writeSupervisionSourceForTest(t, root, "storage/originals/00/aa.bin", strings.Repeat("image", 1<<10))
	a := snapshotAdmissionForTest(t, root)
	collected, err := collectSupervisionWorkspace(context.Background(), a, storage, "storage")
	if err != nil {
		t.Fatal(err)
	}
	if len(collected.Manifest.Ignored) != 1 || collected.Manifest.Ignored[0] != "storage" {
		t.Fatalf("manifest ignored = %v", collected.Manifest.Ignored)
	}
	found, descended := false, false
	for _, entry := range collected.Manifest.Entries {
		switch entry.Path {
		case "storage":
			found = entry.Kind == "excluded" && entry.Gap == "project_ignored"
		case "storage/originals/00/aa.bin":
			descended = true
		case "main.go":
			if entry.Kind != "file" || entry.Gap != "" {
				t.Fatalf("source file excluded: %#v", entry)
			}
		}
	}
	if !found || descended {
		t.Fatalf("ignored directory missing=%v descended=%v", !found, descended)
	}
	// 忽略范围内的内容变化不改变基线版本，这正是“运行时数据”该有的行为。
	writeSupervisionSourceForTest(t, root, "storage/originals/00/aa.bin", "changed runtime data")
	same, err := collectSupervisionWorkspace(context.Background(), a, storage, "storage")
	if err != nil || same.RevisionID != collected.RevisionID {
		t.Fatalf("ignored content changed the baseline: %v", err)
	}
	// 忽略配置本身进入清单，取消忽略会产生新版本（需要显式接受漂移）。
	without, err := collectSupervisionWorkspace(context.Background(), a, storage)
	if err != nil {
		t.Fatal(err)
	}
	if without.RevisionID == collected.RevisionID {
		t.Fatal("removing an ignore did not change the baseline revision")
	}
	if _, err := collectSupervisionWorkspace(context.Background(), a, storage, "AGENTS.md"); err == nil {
		t.Fatal("rule file accepted as an ignore path")
	}
	// 忽略目录不进入基线，但直接子级的项目规则是授权输入：必须吸收进规则集，
	// 既不静默丢弃，也不让“忽略了一个含规则的目录”把采集变成硬失败。
	t.Run("rule_directly_under_ignored_directory", func(t *testing.T) {
		root, storage := t.TempDir(), t.TempDir()
		writeSupervisionSourceForTest(t, root, "docs/AGENTS.md", "scope rules\n")
		writeSupervisionSourceForTest(t, root, "docs/guide.md", "guide\n")
		collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage, "docs")
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, rule := range collected.Rules {
			// 大小写不敏感的文件系统上，探测用的名字可能与磁盘大小写不同。
			if strings.EqualFold(rule.Source, "docs/AGENTS.md") && rule.Scope == "docs" && rule.Content == "scope rules\n" {
				found = true
			}
		}
		if !found {
			t.Fatalf("project rule under an ignored directory was dropped silently: %#v", collected.Rules)
		}
		for _, entry := range collected.Manifest.Entries {
			if strings.HasPrefix(entry.Path, "docs/") {
				t.Fatalf("ignored content entered the baseline: %s", entry.Path)
			}
		}
	})
	t.Run("lowercase_rule_variant_under_ignored_directory", func(t *testing.T) {
		root, storage := t.TempDir(), t.TempDir()
		writeSupervisionSourceForTest(t, root, "uploads/agents.md", "scope rules\n")
		collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage, "uploads")
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, rule := range collected.Rules {
			if strings.EqualFold(rule.Source, "uploads/agents.md") && rule.Scope == "uploads" && rule.Content == "scope rules\n" {
				found = true
			}
		}
		if !found {
			t.Fatalf("case-variant project rule under an ignored directory was dropped silently: %#v", collected.Rules)
		}
	})
	t.Run("ignored_generated_directory_keeps_gap", func(t *testing.T) {
		root, storage := t.TempDir(), t.TempDir()
		writeSupervisionSourceForTest(t, root, "dist/app.js", "bundle\n")
		collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage, "dist")
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, entry := range collected.Manifest.Entries {
			if entry.Path == "dist" && entry.Kind == "excluded" && entry.Gap == "project_ignored" {
				found = true
			}
		}
		if !found {
			t.Fatal("ignored generated directory left no project_ignored gap")
		}
	})
}

func TestSupervisionPlanRejectsIgnoredScope(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "src/main.go", "package main\n")
	writeSupervisionSourceForTest(t, root, "storage/item.bin", "data")
	collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage, "storage")
	if err != nil {
		t.Fatal(err)
	}
	makePlan := func(scope string) supervisionTaskPlan {
		return supervisionTaskPlan{Goal: "ignored scope", Scope: []string{scope}, Acceptance: []supervisionAcceptancePoint{{ID: "check", Requirement: "expected", Kind: "command", Verification: "run", Critical: true}}, Environment: []string{"runtime"}, Review: []string{"inspect"}}
	}
	for _, scope := range []string{"storage", "storage/item.bin", "storage/new/deep.bin", "src/main.go"} {
		plan := makePlan(scope)
		err := validateSupervisionPlan(&plan, collected.Manifest)
		if ignored := scope != "src/main.go"; (err != nil) != ignored {
			t.Fatalf("scope %q rejected=%v, err=%v", scope, err != nil, err)
		}
	}
}

func TestSupervisionPlanAllowsAncestorOfIgnoredPathButNotItsContent(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "data/readme.md", "data\n")
	collected, err := collectSupervisionWorkspace(context.Background(), snapshotAdmissionForTest(t, root), storage, "data/uploads")
	if err != nil {
		t.Fatal(err)
	}
	makePlan := func(scope string) supervisionTaskPlan {
		return supervisionTaskPlan{Goal: "ancestor scope", Scope: []string{scope}, Acceptance: []supervisionAcceptancePoint{{ID: "check", Requirement: "expected", Kind: "command", Verification: "run", Critical: true}}, Environment: []string{"runtime"}, Review: []string{"inspect"}}
	}
	plan := makePlan("data")
	if err := validateSupervisionPlan(&plan, collected.Manifest); err != nil {
		t.Fatalf("ancestor of a not-yet-created ignored directory is not a valid scope: %v", err)
	}
	inside := makePlan("data/uploads/new.bin")
	if err := validateSupervisionPlan(&inside, collected.Manifest); err == nil {
		t.Fatal("scope inside an ignored directory was accepted")
	}
	pc := supervisionProjectContext{Manifest: collected.Manifest}
	if err := validateSupervisionEdits([]supervisionEdit{{Path: "data/uploads/new.bin", Content: "x"}}, plan, pc); err == nil {
		t.Fatal("edit into an ignored directory was accepted")
	}
	if err := validateSupervisionEdits([]supervisionEdit{{Path: "data/other.md", Content: "x"}}, plan, pc); err != nil {
		t.Fatalf("sibling edit rejected: %v", err)
	}
}

func TestSupervisionEnvironmentFingerprintKeepsLockFilesUnderIgnoredDirectory(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Skipf("test binary unavailable: %v", err)
	}
	root := t.TempDir()
	writeSupervisionSourceForTest(t, root, "storage/go.sum", "first\n")
	writeSupervisionSourceForTest(t, root, "storage/blob.bin", "data\n")
	writeSupervisionSourceForTest(t, root, "src/app.js", "module.exports=1;\n")
	before, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, []string{"storage"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeSupervisionSourceForTest(t, root, "storage/go.sum", "second\n")
	after, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, []string{"storage"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatal("lock file under an ignored directory was not fingerprinted")
	}
	// 普通运行时数据仍然不参与环境指纹。
	writeSupervisionSourceForTest(t, root, "storage/blob.bin", "changed data\n")
	same, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, []string{"storage"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if same != after {
		t.Fatal("ignored runtime data changed the environment fingerprint")
	}
}

func TestSupervisionProjectIgnoresDropLegacyInvalidEntries(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `insert into supervision_project_ignores(project_id,paths,updated_at) values (?,?,?)`, p.ID, `["storage","vendor","../legacy","storage/"]`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	valid, dropped, err := readSupervisionProjectIgnores(ctx, s.db, p.ID)
	if err != nil || len(valid) != 1 || valid[0] != "storage" {
		t.Fatalf("valid ignores = %v, %v", valid, err)
	}
	if len(dropped) != 3 {
		t.Fatalf("dropped ignores = %v", dropped)
	}
	// 读取已过滤，采集不再因遗留非法项整体失败。
	if _, err := normalizeSupervisionIgnores(valid); err != nil {
		t.Fatalf("filtered ignores still rejected: %v", err)
	}
}

func TestSupervisionEnvironmentFingerprintSkipsIgnoredDirectory(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Skipf("test binary unavailable: %v", err)
	}
	root := t.TempDir()
	// 环境指纹只深入依赖目录、敏感配置与锁文件；把运行时目录里的依赖也放在
	// 忽略范围，才能证明忽略同样作用于环境核对（否则几万个条目会撞上扫描上限）。
	writeSupervisionSourceForTest(t, root, "storage/node_modules/pkg/index.js", "module.exports=1;\n")
	writeSupervisionSourceForTest(t, root, "src/app.js", "module.exports=1;\n")
	ignored := []string{"storage"}
	ignoredBefore, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, ignored, nil)
	if err != nil {
		t.Fatal(err)
	}
	plainBefore, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeSupervisionSourceForTest(t, root, "storage/node_modules/pkg/index.js", "module.exports=2;\n")
	ignoredAfter, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, ignored, nil)
	if err != nil {
		t.Fatal(err)
	}
	plainAfter, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ignoredBefore != ignoredAfter {
		t.Fatal("ignored runtime data changed the environment fingerprint")
	}
	if plainBefore == plainAfter {
		t.Fatal("dependency under runtime data was not fingerprinted without ignores")
	}
}

func TestSupervisionProjectIgnoresHTTPRoundTrip(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	call := func(method, body string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		s.routes().ServeHTTP(response, httptest.NewRequest(method, "/api/projects/"+p.ID+"/supervision/ignores", strings.NewReader(body)))
		return response
	}
	response := call(http.MethodGet, "")
	var empty struct {
		Paths []string `json:"paths"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &empty) != nil || len(empty.Paths) != 0 {
		t.Fatalf("initial ignores: %d %s", response.Code, response.Body.String())
	}
	if response := call(http.MethodPut, `{"paths":["storage/","ui\\cache"]}`); response.Code != http.StatusOK {
		t.Fatalf("save ignores: %d %s", response.Code, response.Body.String())
	}
	response = call(http.MethodGet, "")
	var saved struct {
		Paths []string `json:"paths"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &saved) != nil || len(saved.Paths) != 2 || saved.Paths[0] != "storage" || saved.Paths[1] != "ui/cache" {
		t.Fatalf("saved ignores: %d %s", response.Code, response.Body.String())
	}
	// 项目规则与越界路径必须被拒绝，且不能再套“操作冲突”的 409。
	for _, body := range []string{`{"paths":["../outside"]}`, `{"paths":["AGENTS.md"]}`, `{"paths":["/abs"]}`} {
		if response := call(http.MethodPut, body); response.Code != http.StatusBadRequest {
			t.Fatalf("unsafe ignores %s: %d %s", body, response.Code, response.Body.String())
		}
	}
	// 整表替换必须基于客户端读到的同一份列表。
	if response := call(http.MethodPut, `{"paths":["storage"],"expectedPaths":["other"]}`); response.Code != http.StatusConflict {
		t.Fatalf("stale list overwrite: %d %s", response.Code, response.Body.String())
	}
	if response := call(http.MethodPut, `{"paths":["storage","ui/cache"],"expectedPaths":["storage","ui/cache"]}`); response.Code != http.StatusOK {
		t.Fatalf("save with matching expected list: %d %s", response.Code, response.Body.String())
	}
	// 页面提供“清空全部”，用于旧配置只剩非法项时的兜底。
	if response := call(http.MethodPut, `{"paths":[]}`); response.Code != http.StatusOK {
		t.Fatalf("clear ignores: %d %s", response.Code, response.Body.String())
	}
	if response := call(http.MethodGet, ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"paths":[]`) {
		t.Fatalf("cleared ignores: %d %s", response.Code, response.Body.String())
	}
}

func TestSupervisionRevisionIgnoresUseAcceptedBaselineScope(t *testing.T) {
	s, _, _, ss, _ := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	now := time.Now().UTC()
	manifest := mustJSON(supervisionWorkspaceManifest{Policy: supervisionSnapshotPolicy, Directory: "project", DirectoryIdentity: "identity", Ignored: []string{"storage"}, Entries: []supervisionSnapshotEntry{}})
	revision := supervisionSHA256(manifest)
	if _, err := s.db.ExecContext(ctx, `insert into supervision_revisions(id,manifest,created_at) values (?,?,?)`, revision, string(manifest), now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into supervision_project_contexts(id,session_id,revision_id,rules_hash,rules_json,admission_epoch,created_at) values (?,?,?,?,?,?,?)`, "context-scope-test", ss.ID, revision, supervisionSHA256([]byte("[]")), "[]", 0, now); err != nil {
		t.Fatal(err)
	}
	ignores, err := loadSupervisionRevisionIgnores(ctx, s.db, ss.ID, revision)
	if err != nil || len(ignores) != 1 || ignores[0] != "storage" {
		t.Fatalf("revision ignores = %v, %v", ignores, err)
	}
	// 其它会话与未知版本都不能借这条清单的忽略范围，也不能悄悄降级成全量扫描。
	if _, err := loadSupervisionRevisionIgnores(ctx, s.db, "other-session", revision); err == nil {
		t.Fatal("cross-session baseline scope was accepted")
	}
	if _, err := loadSupervisionRevisionIgnores(ctx, s.db, ss.ID, "unknown-revision"); err == nil {
		t.Fatal("unknown baseline silently degraded to an empty scope")
	}
}

func TestSupervisionTargetRequestIgnoresAreValidatedPerCall(t *testing.T) {
	cases := []struct {
		parameters string
		want       []string
		conflict   bool
	}{
		{"", []string{}, false},
		{"null", []string{}, false},
		{`{"ignores":null}`, []string{}, false},
		{`{"ignores":["storage/","ui\\cache"],"plan":{"goal":"x"}}`, []string{"storage", "ui/cache"}, false},
		{`{"ignores":["../outside"]}`, nil, true},
		{`{"ignores":["node_modules"]}`, nil, true},
		{`["not","an","object"]`, nil, true},
	}
	for _, item := range cases {
		request := targetexec.Request{Method: "snapshot"}
		if item.parameters != "" {
			request.Parameters = json.RawMessage(item.parameters)
		}
		got, overBudget, err := supervisionTargetRequestIgnores(request)
		if item.conflict {
			if err == nil {
				t.Fatalf("parameters %s accepted as %v", item.parameters, got)
			}
			continue
		}
		if err != nil || len(got) != len(item.want) || len(overBudget) != 0 {
			t.Fatalf("parameters %s = %v, %v", item.parameters, got, err)
		}
		for index := range item.want {
			if got[index] != item.want[index] {
				t.Fatalf("parameters %s = %v, want %v", item.parameters, got, item.want)
			}
		}
	}
}

func TestSupervisionTargetHandoffBindingExcludesMutableIgnoreSettings(t *testing.T) {
	s, _, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	var first, second, other, otherRevision string
	err := s.withSupervisionTx(context.Background(), ss.ID, now, func(tx *sql.Tx, _ map[string]WorkspaceAdmission, current *supervisionSession) error {
		pc := supervisionProjectContext{RevisionID: "revision", RulesHash: "rules"}
		base := supervisionWorkspaceSource{RunnerID: "runner"}
		withStorage := base
		withStorage.Ignores = []string{"storage"}
		withUploads := base
		withUploads.Ignores = []string{"uploads"}
		otherRunner := base
		otherRunner.RunnerID = "other-runner"
		var err error
		if first, err = supervisionTargetHandoffBinding(context.Background(), tx, current, withStorage, pc); err != nil {
			return err
		}
		if second, err = supervisionTargetHandoffBinding(context.Background(), tx, current, withUploads, pc); err != nil {
			return err
		}
		if other, err = supervisionTargetHandoffBinding(context.Background(), tx, current, otherRunner, pc); err != nil {
			return err
		}
		// 排除可变设置后，基线范围的变化（清单含 ignored → 新 revision）仍必须作废交接。
		otherRevision, err = supervisionTargetHandoffBinding(context.Background(), tx, current, withStorage, supervisionProjectContext{RevisionID: "other-revision", RulesHash: "rules"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("changing project ignore settings changed the handoff binding")
	}
	if first == other {
		t.Fatal("binding ignored the frozen source facts")
	}
	if first == otherRevision {
		t.Fatal("binding ignored the accepted baseline revision")
	}
}

func TestSupervisionIgnoredDirectoryLifecycleDoesNotDrift(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	writeSupervisionSourceForTest(t, root, "main.go", "package main\n")
	a := snapshotAdmissionForTest(t, root)
	before, err := collectSupervisionWorkspace(context.Background(), a, storage, "storage")
	if err != nil {
		t.Fatal(err)
	}
	entry := supervisionSnapshotEntry{}
	for _, item := range before.Manifest.Entries {
		if item.Path == "storage" {
			entry = item
		}
	}
	if entry.Kind != "excluded" || entry.Gap != "project_ignored" || entry.Mode != 0 {
		t.Fatalf("ignored gap entry = %#v", entry)
	}
	// 运行时数据目录被应用懒创建、写入内容或改权限，都不算目录漂移。
	writeSupervisionSourceForTest(t, root, "storage/originals/00/aa.bin", "runtime data")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Join(root, "storage"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	after, err := collectSupervisionWorkspace(context.Background(), a, storage, "storage")
	if err != nil || after.RevisionID != before.RevisionID || after.RulesHash != before.RulesHash {
		t.Fatalf("ignored directory lifecycle drifted the baseline: %v", err)
	}
}

func TestSupervisionBaselineErrorsAreNotWrappedInConflictFallback(t *testing.T) {
	const fallback = "当前操作与进行中的操作冲突，请稍后重试。"
	limit := fmt.Errorf("target execution operation failed: %s正文累计超过 64 MiB（已读取 3 个文件）；%s", supervisionSnapshotLimitPrefix, supervisionSnapshotLimitHint)
	if got := localizedErrorText(limit, fallback); !strings.HasPrefix(got, supervisionSnapshotLimitPrefix) || strings.Contains(got, fallback) {
		t.Fatalf("limit error localized as %q", got)
	}
	probe := errors.New("target execution operation failed: " + supervisionIgnoredProbePrefix + "storage 下的项目规则文件无法读取（目录权限不足或不可访问）")
	if got := localizedErrorText(probe, fallback); !strings.HasPrefix(got, supervisionIgnoredProbePrefix) {
		t.Fatalf("probe failure localized as %q", got)
	}
	reject := errors.New("请求参数无效：" + supervisionIgnoreRejectPrefix + "依赖目录（node_modules、.venv、venv、vendor）不能忽略")
	if got := localizedErrorText(reject, fallback); !strings.HasPrefix(got, supervisionIgnoreRejectPrefix) {
		t.Fatalf("save rejection localized as %q", got)
	}
	// 目标侧的其它原因不属于稳定哨兵，必须保留兜底句与内部错误过滤。
	internal := errors.New("target execution operation failed: 目标内部错误 at supervisor.go:42")
	if got := localizedErrorText(internal, fallback); got != fallback {
		t.Fatalf("internal target reason leaked as %q", got)
	}
}

func TestSupervisionTargetCaptureRejectsHelperWithoutIgnoreSupport(t *testing.T) {
	for _, strip := range []bool{false, true} {
		name := "current-helper"
		if strip {
			name = "old-helper"
		}
		t.Run(name, func(t *testing.T) {
			r, control, root := targetRuntimeFixture(t)
			if err := os.MkdirAll(filepath.Join(root, "storage"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "storage", "item.bin"), []byte("runtime data"), 0600); err != nil {
				t.Fatal(err)
			}
			supervisor, err := targetexec.NewSupervisor(context.Background(), r.store, r)
			if err != nil {
				t.Fatal(err)
			}
			serverPipe, clientPipe := net.Pipe()
			done := make(chan error, 1)
			transport := &targetexec.Transport{Store: r.store, Supervisor: supervisor, Extension: func(ctx context.Context, request targetexec.Request) (json.RawMessage, error) {
				// 旧 helper 的结构体没有 ignores 字段，等价于把该键丢掉。
				if strip && len(request.Parameters) > 0 {
					var scope map[string]json.RawMessage
					if json.Unmarshal(request.Parameters, &scope) == nil {
						delete(scope, "ignores")
						request.Parameters = mustJSON(scope)
					}
				}
				return r.handle(ctx, request)
			}}
			go func() { done <- transport.Serve(context.Background(), serverPipe) }()
			client := targetexec.NewClient(clientPipe)
			defer func() {
				client.Close()
				select {
				case err := <-done:
					if err != nil {
						t.Error(err)
					}
				case <-time.After(3 * time.Second):
					t.Error("snapshot transport did not settle")
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if _, err := client.Call(ctx, targetexec.Request{ID: "hello", Method: "hello"}); err != nil {
				t.Fatal(err)
			}
			link := &supervisionTargetLink{Client: client, TargetID: control.TargetID, Artifact: targetexec.HelperArtifact{OS: runtime.GOOS}}
			collected, err := collectSupervisionTargetWorkspace(ctx, link, control, []string{"storage"}, nil)
			if strip {
				if err == nil || !strings.Contains(err.Error(), "版本过旧") || len(collected.Blobs) != 0 {
					t.Fatalf("old helper accepted as ignore-capable: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(collected.Manifest.Ignored) != 1 || collected.Manifest.Ignored[0] != "storage" {
				t.Fatalf("target manifest ignored = %v", collected.Manifest.Ignored)
			}
			for _, entry := range collected.Manifest.Entries {
				if strings.HasPrefix(entry.Path, "storage/") {
					t.Fatalf("ignored content captured on target: %s", entry.Path)
				}
			}
		})
	}
}

func TestSupervisionTargetHandoffRestoresFrozenIgnoreScope(t *testing.T) {
	s, _, _, ss, _ := supervisionFixture(t, defaultSupervisionBudget())
	const id = "finalization-scope-test"
	spec := targetexec.FinalizationSpec{ID: id, SessionID: ss.ID, WorkspaceID: "workspace", OwnerEpoch: 1, AuthorizationVersion: 1}
	if _, err := s.db.Exec(`insert into supervision_target_finalizations(id,session_id,state,state_version,admission_epoch,spec,checks,ignores) values (?,?,'pending',1,1,?,'[]',?)`, id, ss.ID, string(mustJSON(spec)), string(mustJSON([]string{"storage"}))); err != nil {
		t.Fatal(err)
	}
	handoff, err := loadSupervisionTargetHandoff(context.Background(), s.db, ss.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(handoff.Payload.Ignores) != 1 || handoff.Payload.Ignores[0] != "storage" {
		t.Fatalf("restored ignores = %v", handoff.Payload.Ignores)
	}
}

func TestSupervisionProjectIgnoresPersistAndCascade(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	ctx := context.Background()
	if paths, err := loadSupervisionProjectIgnores(ctx, s.db, p.ID); err != nil || len(paths) != 0 {
		t.Fatalf("initial ignores = %v, %v", paths, err)
	}
	if err := saveSupervisionProjectIgnores(ctx, s.db, p.ID, []string{"storage", "ui/cache"}); err != nil {
		t.Fatal(err)
	}
	if paths, err := loadSupervisionProjectIgnores(ctx, s.db, p.ID); err != nil || len(paths) != 2 || paths[0] != "storage" || paths[1] != "ui/cache" {
		t.Fatalf("stored ignores = %v, %v", paths, err)
	}
	if err := saveSupervisionProjectIgnores(ctx, s.db, p.ID, []string{}); err != nil {
		t.Fatal(err)
	}
	if paths, err := loadSupervisionProjectIgnores(ctx, s.db, p.ID); err != nil || len(paths) != 0 {
		t.Fatalf("cleared ignores = %v, %v", paths, err)
	}
	// 损坏的记录按空处理：能力接口与页面仍可打开，保存一次即可覆盖。
	if _, err := s.db.ExecContext(ctx, `insert into supervision_project_ignores(project_id,paths,updated_at) values (?,?,?)`, p.ID, "{broken", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if paths, err := loadSupervisionProjectIgnores(ctx, s.db, p.ID); err != nil || len(paths) != 0 {
		t.Fatalf("corrupt ignores = %v, %v", paths, err)
	}
	// 项目删除依赖外键级联，不能留下孤儿配置。
	if _, err := s.db.ExecContext(ctx, `delete from projects where id=?`, p.ID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `select count(*) from supervision_project_ignores where project_id=?`, p.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("orphan ignore rows = %d, %v", count, err)
	}
}

func TestSupervisionRuleNameVariantsCoverEqualFold(t *testing.T) {
	// 变体必须覆盖 supervisionIsRule 的 EqualFold 语义：每个字母位的全部折叠等价
	// 字符（含与 ASCII 字母互相折叠的非 ASCII 字符）乘以后缀的四种大小写。
	expected := 0
	for _, base := range []string{"agents", "claude"} {
		count := 4
		for _, letter := range base {
			size := 1
			for next := unicode.SimpleFold(letter); next != letter; next = unicode.SimpleFold(next) {
				size++
			}
			count *= size
		}
		expected += count
	}
	if len(supervisionRuleNameVariants) != expected {
		t.Fatalf("variant count = %d, want %d", len(supervisionRuleNameVariants), expected)
	}
	seen := map[string]bool{}
	for _, name := range supervisionRuleNameVariants {
		if !strings.EqualFold(name, "agents.md") && !strings.EqualFold(name, "claude.md") {
			t.Fatalf("unexpected variant %q", name)
		}
		for _, r := range name {
			if r < 0x20 || r == '/' || r == '\\' || r == ':' {
				t.Fatalf("variant %q contains an invalid character", name)
			}
		}
		if seen[name] {
			t.Fatalf("duplicate variant %q", name)
		}
		seen[name] = true
	}
	for _, canonical := range supervisionRuleCanonicalNames {
		if !seen[canonical] {
			t.Fatalf("canonical name %q missing from variants", canonical)
		}
	}
	// EqualFold 认定为规则的名字必须在变体里，否则它会被静默漏掉。
	for _, name := range []string{"agents.md", "AGENTS.MD", "Agents.Md", "AGENT\u017f.md", "claude.md", "CLAUDE.mD"} {
		if !supervisionIsRule(name) || !seen[name] {
			t.Fatalf("rule name %q is not covered by the probe variants", name)
		}
	}
}

func TestSupervisionBaselineIgnoresDeactivateLegacyItems(t *testing.T) {
	if got := supervisionBaselineIgnores([]string{"storage", "go.sum", "vendor"}); len(got) != 1 || got[0] != "storage" {
		t.Fatalf("baseline ignores = %v", got)
	}
	if got := supervisionBaselineIgnores(nil); len(got) != 0 {
		t.Fatalf("empty baseline ignores = %v", got)
	}
}

func TestSupervisionManifestUsesRecordedCaseSemantics(t *testing.T) {
	insensitive, sensitive := true, false
	if !supervisionManifestWindows(supervisionWorkspaceManifest{TargetOS: "darwin", CaseInsensitive: &insensitive}) {
		t.Fatal("case-insensitive volume was treated as case-sensitive")
	}
	if supervisionManifestWindows(supervisionWorkspaceManifest{TargetOS: "windows", CaseInsensitive: &sensitive}) {
		t.Fatal("case-sensitive directory was treated as case-insensitive")
	}
	if !supervisionManifestWindows(supervisionWorkspaceManifest{TargetOS: "windows"}) {
		t.Fatal("legacy manifest semantics changed")
	}
	manifest := supervisionWorkspaceManifest{TargetOS: "darwin", CaseInsensitive: &insensitive, Ignored: []string{"storage"}}
	if !supervisionManifestIgnored("Storage/cache", manifest) {
		t.Fatal("ignored path on a case-insensitive volume was not matched")
	}
}

func TestSupervisionEnvironmentFingerprintKeepsSensitiveConfigUnderIgnoredDirectory(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Skipf("test binary unavailable: %v", err)
	}
	root := t.TempDir()
	writeSupervisionSourceForTest(t, root, "config/.env", "TOKEN=first")
	writeSupervisionSourceForTest(t, root, "config/GO.SUM", "first")
	writeSupervisionSourceForTest(t, root, "src/app.js", "module.exports=1;\n")
	before, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, []string{"config"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeSupervisionSourceForTest(t, root, "config/.env", "TOKEN=second")
	afterEnv, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, []string{"config"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if before == afterEnv {
		t.Fatal("sensitive config under an ignored directory was not fingerprinted")
	}
	writeSupervisionSourceForTest(t, root, "config/GO.SUM", "second")
	afterLock, err := supervisionEnvironmentFingerprintIgnores(context.Background(), root, binary, []string{"config"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if afterEnv == afterLock {
		t.Fatal("case-variant lock file under an ignored directory was not fingerprinted")
	}
}

func TestSupervisionIgnoresExpectedListMatchesDeactivatedItems(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `insert into supervision_project_ignores(project_id,paths,updated_at) values (?,?,?)`, p.ID, `["storage","vendor"]`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	call := func(method, body string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		s.routes().ServeHTTP(response, httptest.NewRequest(method, "/api/projects/"+p.ID+"/supervision/ignores", strings.NewReader(body)))
		return response
	}
	// 客户端读到的是停用后的有效列表；按它提交应被接受，按原始列表提交应被拒。
	if response := call(http.MethodPut, `{"paths":["storage","uploads"],"expectedPaths":["storage","vendor"]}`); response.Code != http.StatusConflict {
		t.Fatalf("stale expected list: %d %s", response.Code, response.Body.String())
	}
	if response := call(http.MethodPut, `{"paths":["storage","uploads"],"expectedPaths":["storage"]}`); response.Code != http.StatusOK {
		t.Fatalf("expected list after deactivation: %d %s", response.Code, response.Body.String())
	}
	valid, dropped, err := readSupervisionProjectIgnores(ctx, s.db, p.ID)
	if err != nil || len(valid) != 2 || len(dropped) != 0 {
		t.Fatalf("saved ignores = %v, dropped = %v, %v", valid, dropped, err)
	}
}
