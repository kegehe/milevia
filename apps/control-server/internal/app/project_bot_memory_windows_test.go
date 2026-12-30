//go:build windows

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestProjectBotMemoryVerifiedNodeJourney(t *testing.T) {
	if _, err := exec.LookPath("node.exe"); err != nil {
		t.Skip("node.exe is required for the actual sandbox verification")
	}
	root, revision := projectBotGitFixture(t)
	s := projectBotTestServer(t, root)
	ctx := context.Background()
	project, err := s.getProjectByID(ctx, "bot-project")
	if err != nil {
		t.Fatal(err)
	}
	state, err := readProjectMemoryState(ctx, s.db, project.ID)
	if err != nil || !state.Enabled || state.Epoch != 1 || state.Since.IsZero() {
		t.Fatalf("default state: %+v %v", state, err)
	}
	state, err = s.bindProjectMemoryWorkspace(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, project.ID, "", "", projectBotInput{Mode: "code", Text: "修复 beta-check.cjs", RequestID: "verified"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`update project_bot_assignments set revision=? where id=?`, revision, a.ID); err != nil {
		t.Fatal(err)
	}
	claim := func() *projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim: %+v %v", turn, err)
		}
		return &projectBotBridge{server: s, turn: turn, project: project, revision: revision, ctx: ctx}
	}
	finish := func(b *projectBotBridge) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, b.turn, "", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	planner := claim()
	if _, err = planner.applyTool(ctx, "create_task", "beta-check.cjs", "Make beta return 7", "", 1, "code", nil); err != nil {
		t.Fatal(err)
	}
	finish(planner)
	worker := claim()
	const mathSource = "exports.alpha = () => 0;\nexports.beta = () => 7;\n"
	if _, err = worker.saveCodeFile(ctx, "math.cjs", projectBotFile{Data: []byte(projectBotFixtureCode)}.hash(), mathSource, false); err != nil {
		t.Fatal(err)
	}
	testFile := "project-memory.test.cjs"
	testSource := `const test = require('node:test');
const assert = require('node:assert/strict');
test('beta returns 7', () => assert.equal(require('./math.cjs').beta(), 7));
`
	if _, err := worker.saveCodeFile(ctx, testFile, "missing", testSource, false); err != nil {
		t.Fatal(err)
	}
	c := projectBotCheckCommand{Program: "node", Args: []string{"--test", "--test-isolation=none", "--test-reporter=tap", testFile}}
	if out, err := worker.verifyCandidate(ctx, worker.turn.TaskID, c); err != nil || !strings.Contains(out, "passed") {
		t.Fatalf("worker: %s: %v", out, err)
	}
	if _, err = worker.applyTool(ctx, "report", "", "Changed beta", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finish(worker)
	reviewer := claim()
	if out, err := reviewer.verifyCandidate(ctx, worker.turn.TaskID, c); err != nil || !strings.Contains(out, "passed") {
		t.Fatalf("reviewer: %s: %v", out, err)
	}
	if err := s.reconcileProjectMemory(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.db.QueryRow("select count(*) from project_bot_memory_notes").Scan(&count); err != nil || count != 0 {
		t.Fatalf("premature creation: %d %v", count, err)
	}
	if _, err = reviewer.applyTool(ctx, "accept_task", "", "", worker.turn.TaskID, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.reconcileProjectMemory(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, testFile), []byte(testSource), 0600); err != nil {
		t.Fatal(err)
	}
	notes, _, err := s.selectProjectMemory(ctx, project.ID, "核对 "+testFile)
	if err != nil || len(notes) != 1 || notes[0].Check == "" {
		var proofs, receipts string
		_ = s.db.QueryRow("select coalesce(json_group_array(json_object('scope',p.scope,'verdict',p.verdict,'state',k.state,'output',k.output)),'[]') from project_bot_memory_proofs p join project_bot_checks k on k.id=p.check_id").Scan(&proofs)
		_ = s.db.QueryRow("select coalesce(json_group_array(output),'[]') from project_bot_checks").Scan(&receipts)
		t.Fatalf("notes after verified adoption: %+v %v proofs=%s receipts=%s", notes, err, proofs, receipts)
	}
	// The reviewer reads the newly adopted result. Its overlay contains
	// the test even though the original commit does not.
	if got := reviewer.projectMemoryHints(ctx, testFile, false); len(got) != 1 || got[0].ID != notes[0].ID {
		t.Fatalf("verified entry missing from combined result: %+v", got)
	}
	finish(reviewer)
	scope := parseProjectMemoryScope(notes[0].Scope)
	if scope.Runtime != readProjectMemoryHostNode() || scope.Files == "" {
		t.Fatalf("actual captured proof: %+v", scope)
	}
	next, err := s.acceptProjectBotMessage(ctx, project.ID, "", "", projectBotInput{Mode: "chat", Text: "新对话", RequestID: "new"})
	if err != nil || next.ID == a.ID {
		t.Fatalf("new conversation: %+v %v", next, err)
	}
	if _, err = s.acceptProjectBotMessage(ctx, project.ID, next.ID, "", projectBotInput{Mode: "chat", Text: "复查 " + testFile, RequestID: "first-new"}); err != nil {
		t.Fatal(err)
	}
	worktreeOnly := &projectBotBridge{server: s, project: project, turn: projectBotTurn{Assignment: next}, ctx: ctx, revision: revision}
	if got := worktreeOnly.projectMemoryHints(ctx, testFile, false); len(got) != 0 {
		t.Fatalf("worktree-only test was recommended in an older Git snapshot: %+v", got)
	}
	testedRevision := projectMemoryFixtureRevision(t, root, revision, "memory-tested",
		projectBotFile{Path: testFile, Data: []byte(testSource)}, projectBotFile{Path: "math.cjs", Data: []byte(mathSource)})
	changedRevision := projectMemoryFixtureRevision(t, root, testedRevision, "memory-changed",
		projectBotFile{Path: "package.json", Data: []byte(`{"name":"changed-config"}`)})
	caseRevision := projectMemoryFixtureRevision(t, root, testedRevision, "memory-config-case",
		projectBotFile{Path: "PACKAGE.JSON", Data: []byte(`{"name":"changed-config"}`)})
	config := filepath.Join(project.Path, "package.json")
	if err = os.WriteFile(config, []byte(`{"name":"uncommitted-config"}`), 0600); err != nil {
		t.Fatal(err)
	}
	b := &projectBotBridge{server: s, project: project, turn: projectBotTurn{Assignment: next}, ctx: ctx, revision: testedRevision}
	prompt := &projectMemoryPromptReader{bridge: b, payload: map[string]any{"memories": []projectBotMemory{}}, query: "复查 " + testFile}
	buf := make([]byte, 4096)
	size, err := prompt.Read(buf)
	if err != nil || !strings.Contains(string(buf[:size]), notes[0].ID) {
		t.Fatalf("prompt: %s %v", buf[:size], err)
	}
	var source int64
	if err := s.db.QueryRow("select max(id) from project_bot_events where assignment_id=?", next.ID).Scan(&source); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = saveProjectBotMemory(ctx, tx, next.ID, "save_summary", source, testFile+" 已通过", b.projectMemoryDependencies()); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	replay, err := projectBotMemories(ctx, s.db, next.ID, source)
	if err != nil || len(replay) != 1 || len(replay[0].Dependencies) != 1 {
		t.Fatalf("missing server-side dependency: %+v %v", replay, err)
	}
	// A prompt prepared before closing the Bot must not replay the loaded
	// summary once the master switch is off.
	setBotEnabled := func(value bool) {
		t.Helper()
		res := httptest.NewRecorder()
		request := httptest.NewRequest("PUT", "/api/projects/bot-project/bots/settings", strings.NewReader(fmt.Sprintf(`{"enabled":%t}`, value)))
		s.routes().ServeHTTP(res, request)
		if res.Code != 200 {
			t.Fatalf("Bot switch: %d %s", res.Code, res.Body.String())
		}
	}
	setBotEnabled(false)
	paused, err := projectBotMemories(ctx, s.db, next.ID, source)
	if err != nil || len(paused) != 0 {
		t.Fatalf("disabled Bot returned summaries: %+v %v", paused, err)
	}
	queuedPrompt := &projectMemoryPromptReader{bridge: b, payload: map[string]any{
		"memories": replay, "olderConversationExcerpts": []projectBotMemory{{Kind: "chat", Text: "older original message", SourceEvent: source - 1}},
	}, query: testFile}
	raw, err := io.ReadAll(queuedPrompt)
	if err != nil || strings.Contains(string(raw), "已通过") || !strings.Contains(string(raw), "older original message") {
		t.Fatalf("disabled Bot's pending prompt should retain original excerpts: %s %v", raw, err)
	}
	setBotEnabled(true)
	for _, revision := range []string{changedRevision, caseRevision} {
		changed := &projectBotBridge{server: s, project: project, ctx: ctx, revision: revision}
		if got := changed.projectMemoryHints(ctx, testFile, true); len(got) != 0 {
			t.Fatalf("changed pinned configuration supplied stale memory (%s): %+v", revision, got)
		}
	}
	b2 := &projectBotBridge{server: s, project: project, ctx: ctx, revision: testedRevision}
	other := Project{ID: "other-project", Path: root, Runner: project.Runner}
	if got := (&projectBotBridge{server: s, project: other, ctx: ctx}).projectMemoryHints(ctx, testFile, true); len(got) != 0 {
		t.Fatalf("cross-project memory: %+v", got)
	}
	if _, err = s.changeProjectMemoryNote(ctx, project, notes[0].ID, "forget", "", notes[0].Version); err != nil {
		t.Fatal(err)
	}
	if got := b2.projectMemoryHints(ctx, testFile, true); len(got) != 0 {
		t.Fatalf("forgotten memory served: %+v", got)
	}
	if err = s.reconcileProjectMemory(ctx); err != nil {
		t.Fatal(err)
	}
	replay, err = projectBotMemories(ctx, s.db, next.ID, source)
	if err != nil || len(replay) != 0 {
		t.Fatalf("revoked replay: %+v %v", replay, err)
	}
	if err = s.db.QueryRow("select count(*) from project_bot_events where assignment_id=?", next.ID).Scan(&count); err != nil || count == 0 {
		t.Fatalf("original chat should remain: %d %v", count, err)
	}
	// Simulate the durable receipt of a later independent run. The old scope
	// was forgotten, so even accepted evidence requires fresh confirmation.
	newCheck := "post-forget-check"
	afterForget := time.Now().UTC().Add(time.Second)
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,output)
select ?,candidate_id,generation,command,reviewer,state,batch_id,step,steps,'',?,output from project_bot_checks where id=?`, newCheck, afterForget, notes[0].Check); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err = tx.Exec(`insert into project_bot_memory_proofs(check_id,project_id,epoch,workspace,snapshot,scope,topic,verdict,created_at)
select ?,project_id,epoch,workspace,snapshot,scope,topic,verdict,? from project_bot_memory_proofs where check_id=?`, newCheck, afterForget, notes[0].Check); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = s.reconcileProjectMemory(ctx); err != nil {
		t.Fatal(err)
	}
	var freshID, freshState string
	if err = s.db.QueryRow("select id,state from project_bot_memory_notes where source=?", newCheck).Scan(&freshID, &freshState); err != nil || freshState != "pending" {
		t.Fatalf("new evidence must require consent: state=%s err=%v", freshState, err)
	}
	newBridge := &projectBotBridge{server: s, project: project, ctx: ctx, revision: testedRevision}
	if got := newBridge.projectMemoryHints(ctx, testFile, true); len(got) != 0 {
		t.Fatalf("new evidence bypassed consent: %+v", got)
	}
	if _, err = s.changeProjectMemoryNote(ctx, project, freshID, "approve", "", 1); err != nil {
		t.Fatal(err)
	}
	if got := newBridge.projectMemoryHints(ctx, testFile, true); len(got) != 1 || got[0].ID != freshID {
		t.Fatalf("confirmed new evidence: %+v", got)
	}
}

func projectMemoryFixtureRevision(t *testing.T, root, parent, branch string, files ...projectBotFile) string {
	t.Helper()
	ref := "refs/heads/" + branch
	var stream strings.Builder
	fmt.Fprintf(&stream, "commit %s\ncommitter Bot Fixture <fixture@example.invalid> 2 +0000\ndata 8\nfixture\nfrom %s\n", ref, parent)
	for _, file := range files {
		fmt.Fprintf(&stream, "M 100644 inline %q\ndata %d\n%s\n", file.Path, len(file.Data), file.Data)
	}
	stream.WriteString("\ndone\n")
	cmd := exec.Command("git", "fast-import", "--quiet")
	cmd.Dir, cmd.Stdin = root, strings.NewReader(stream.String())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create test-only Git revision: %s %v", output, err)
	}
	raw, err := projectBotGit(t.Context(), root, 1024, "rev-parse", ref)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func TestProjectBotMemoryFolderSnapshotFingerprint(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	const entry = "test cases/smoke.test.cjs"
	if err := os.MkdirAll(filepath.Join(root, "test cases"), 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, entry)
	if err := os.WriteFile(file, []byte("require('node:test');\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, "package.json")
	if err := os.WriteFile(config, []byte(`{"name":"captured"}`), 0600); err != nil {
		t.Fatal(err)
	}
	want := projectMemoryFiles(root, entry)
	if want == "" {
		t.Fatal("invalid fixture fingerprint")
	}
	s := projectBotTestServer(t, root)
	project, err := s.getProjectByID(ctx, "bot-project")
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, project.ID, "", "", projectBotInput{Mode: "chat", Text: "检查目录快照", RequestID: "folder-proof"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || turn.ID == "" {
		t.Fatalf("claim: %+v %v", turn, err)
	}
	revision, err := s.prepareProjectBotBaseline(ctx, project, a, turn)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(`{"name":"live-edit"}`), 0600); err != nil {
		t.Fatal(err)
	}
	b := &projectBotBridge{server: s, project: project, turn: turn, revision: revision, ctx: ctx}
	if got := b.projectMemorySnapshot(ctx)(entry); got != want {
		t.Fatalf("saved folder snapshot changed: got %q, want %q", got, want)
	}
	deleted := map[string]projectBotFile{entry: {Path: entry, Deleted: true}}
	if got := projectMemorySnapshotFingerprint(ctx, b.baseline(), deleted, entry); got != "" {
		t.Fatalf("deleted candidate entry retained proof: %s", got)
	}
	changed := map[string]projectBotFile{"package.json": {Path: "package.json", Data: []byte(`{"name":"candidate-edit"}`)}}
	if got := projectMemorySnapshotFingerprint(ctx, b.baseline(), changed, entry); got == "" || got == want {
		t.Fatalf("candidate config was not included: got %q, original %q", got, want)
	}
}

func TestProjectBotMemoryCorrectionAndRules(t *testing.T) {
	s := projectBotTestServer(t, t.TempDir())
	ctx := context.Background()
	p, err := s.getProjectByID(ctx, "bot-project")
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.bindProjectMemoryWorkspace(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, p.ID, "", "", projectBotInput{Mode: "chat", Text: "如何检查登录表单", RequestID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	tx, _ := s.db.BeginTx(ctx, nil)
	if err := appendProjectBotEvent(ctx, tx, a.ID, "bot", "按旧入口检查", ""); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := appendProjectBotEvent(ctx, tx, a.ID, "chat", "纠正：登录表单先检查 browser/session.spec.ts。API_KEY=demo-private-key", ""); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	var source int64
	if err := tx.QueryRow("select max(id) from project_bot_events where assignment_id=?", a.ID).Scan(&source); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err = proposeProjectBotPreferences(ctx, tx, a, source, "登录检查先运行浏览器测试"); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = s.reconcileProjectMemory(ctx); err != nil {
		t.Fatal(err)
	}
	var extractCalls int
	extract := func(_ context.Context, agent, raw string) (string, error) {
		extractCalls++
		var e projectMemoryEvidence
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(raw, "demo-private-key") || strings.Contains(raw, "按旧入口检查") {
			t.Fatalf("unsafe evidence: %s", raw)
		}
		return projectMemoryJSON(projectMemoryCandidate{Text: "登录表单先检查 browser/session.spec.ts。", Sources: []string{e.Source, e.Prior}}), nil
	}
	if err = s.processProjectMemoryJob(ctx, extract); err != nil || extractCalls != 1 {
		t.Fatalf("extract: %d %v", extractCalls, err)
	}
	var id, rules, rulesID string
	if err = s.db.QueryRow("select id from project_bot_memory_notes where state='pending'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRow("select rules from project_bot_settings where project_id=?", p.ID).Scan(&rules); err != nil || rules != "" {
		t.Fatalf("model changed rules: %s %v", rules, err)
	}
	if err = s.db.QueryRow("select id from project_bot_rule_proposals where project_id=?", p.ID).Scan(&rulesID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.confirmProjectRuleProposal(ctx, p.ID, "wrong-id", 0, "approve"); !errors.Is(err, errBotConflict) {
		t.Fatalf("stale rule proposal: %v", err)
	}
	approve := func() *httptest.ResponseRecorder {
		t.Helper()
		res := httptest.NewRecorder()
		body := projectMemoryJSON(map[string]any{"action": "approve", "version": 0, "text": rulesID})
		s.routes().ServeHTTP(res, httptest.NewRequest(http.MethodPut, "/api/projects/bot-project/bots/memory/rules", strings.NewReader(body)))
		return res
	}
	first := approve()
	if first.Code != http.StatusOK {
		t.Fatalf("first approval: %d %s", first.Code, first.Body.String())
	}
	if err = s.db.QueryRow("select rules from project_bot_settings where project_id=?", p.ID).Scan(&rules); err != nil || rules != "登录检查先运行浏览器测试" {
		t.Fatalf("confirmed rule missing: %s %v", rules, err)
	}
	const newerRules = "用户后来保存的规则"
	if _, err = s.db.Exec("update project_bot_settings set rules=? where project_id=?", newerRules, p.ID); err != nil {
		t.Fatal(err)
	}
	retry := approve()
	if retry.Code != http.StatusOK || retry.Body.String() != first.Body.String() {
		t.Fatalf("retried approval: %d %s", retry.Code, retry.Body.String())
	}
	if err = s.db.QueryRow("select rules from project_bot_settings where project_id=?", p.ID).Scan(&rules); err != nil || rules != newerRules {
		t.Fatalf("retry overwrote latest rules: %s %v", rules, err)
	}
	if _, err = s.confirmProjectRuleProposal(ctx, p.ID, rulesID, 1, "approve"); !errors.Is(err, errBotConflict) {
		t.Fatalf("mismatched receipt version: %v", err)
	}
	if _, err = s.confirmProjectRuleProposal(ctx, p.ID, rulesID, 0, "forget"); !errors.Is(err, errBotConflict) {
		t.Fatalf("mismatched receipt action: %v", err)
	}
	if _, err = s.confirmProjectRuleProposal(ctx, "other-project", rulesID, 0, "approve"); !errors.Is(err, errBotConflict) {
		t.Fatalf("mismatched receipt project: %v", err)
	}
	if _, err = s.changeProjectMemoryNote(ctx, p, id, "approve", "", 1); err != nil {
		t.Fatal(err)
	}
	b := &projectBotBridge{server: s, project: p, ctx: ctx}
	if got := b.projectMemoryHints(ctx, "browser/session.spec.ts 登陆", false); len(got) != 1 {
		t.Fatalf("confirmed correction unavailable: %+v", got)
	}
	if _, err = s.changeProjectMemoryNote(ctx, p, id, "edit", "browser/session.spec.ts 覆盖登录表单", 1); !errors.Is(err, errBotConflict) {
		t.Fatalf("stale edit: %v", err)
	}
	if _, err = s.setProjectMemory(ctx, p, false, state.Epoch); err != nil {
		t.Fatal(err)
	}
	if got := (&projectBotBridge{server: s, project: p}).projectMemoryHints(ctx, "browser/session.spec.ts", true); len(got) != 0 {
		t.Fatalf("disabled memory: %+v", got)
	}
	for _, route := range []string{"/memory", "/memory/" + id} {
		res := httptest.NewRecorder()
		s.routes().ServeHTTP(res, httptest.NewRequest("GET", "/api/projects/bot-project/bots"+route, nil))
		if res.Code != 200 {
			t.Fatalf("GET %s: %d %s", route, res.Code, res.Body.String())
		}
	}
}

func TestProjectBotMemoryLookupAcceptance(t *testing.T) {
	ctx := context.Background()
	p := Project{ID: "bot-project", Path: t.TempDir(), Runner: "windows-local"}
	s := projectBotTestServer(t, p.Path)
	state, err := s.bindProjectMemoryWorkspace(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("insert into projects(id,name,path,runner,git_branch,claude_ready,created_at) values('other','同名项目',?,'windows-local','',1,?)", t.TempDir(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare("insert into project_bot_memory_notes(project_id,id,state,kind,body,topic,scope,workspace,source,assignment_id,created_at,updated_at) values(?,?,'confirmed','correction',?,?,?,?,?,'fixture',?,?)")
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for i := range 5500 {
		project := p.ID
		if i >= 500 {
			project = "other"
		}
		id := fmt.Sprintf("memory-%04d", i)
		body := fmt.Sprintf("校验目录 components/flow-%04d.spec.ts 处理分支标记 错误样例%04d", i, i)
		if _, err := stmt.Exec(project, id, body, id, "", state.Workspace, id, now, now); err != nil {
			stmt.Close()
			tx.Rollback()
			t.Fatal(err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	hits, lateHits, nulls, updates := 0, 0, 0, 0
	for i := range 120 {
		b := &projectBotBridge{server: s, project: p}
		query := fmt.Sprintf("请复查 components/flow-%04d.spec.ts", i)
		late := i >= 80
		if late && len(b.projectMemoryHints(ctx, "无关请求", false)) != 0 {
			t.Fatal("unexpected preload")
		}
		hints := b.projectMemoryHints(ctx, query, late)
		target := fmt.Sprintf("memory-%04d", i)
		if len(hints) == 1 && hints[0].ID == target {
			hits++
			if late {
				lateHits++
			}
		}
	}
	for i := range 60 {
		b := &projectBotBridge{server: s, project: p}
		if len(b.projectMemoryHints(ctx, fmt.Sprintf("components/flow-%04d.spec.ts", 500+i), false)) == 0 {
			nulls++
		}
		id := fmt.Sprintf("memory-%04d", i)
		action := "edit"
		value := fmt.Sprintf("校验路径 new/flow-%04d.spec.ts", i)
		if i%2 == 0 {
			action = "forget"
		}
		if _, err = s.changeProjectMemoryNote(ctx, p, id, action, value, 1); err != nil {
			t.Fatal(err)
		}
		old := b.projectMemoryHints(ctx, fmt.Sprintf("components/flow-%04d.spec.ts", i), false)
		new := b.projectMemoryHints(ctx, fmt.Sprintf("new/flow-%04d.spec.ts", i), true)
		if len(old) == 0 && (i%2 == 0 && len(new) == 0 || i%2 == 1 && len(new) == 1 && new[0].Version == 2) {
			updates++
		}
	}
	var wg sync.WaitGroup
	var warmHits atomic.Int32
	timings := make([][]time.Duration, 4)
	for worker := range timings {
		wg.Go(func() {
			for i := range 250 {
				b := &projectBotBridge{server: s, project: p}
				started := time.Now()
				hints := b.projectMemoryHints(ctx, fmt.Sprintf("components/flow-%04d.spec.ts", 120+(worker*250+i)%380), false)
				if len(hints) == 1 {
					warmHits.Add(1)
				}
				timings[worker] = append(timings[worker], time.Since(started))
			}
		})
	}
	wg.Wait()
	var samples []time.Duration
	for _, worker := range timings {
		samples = append(samples, worker...)
	}
	slices.Sort(samples)
	p95 := samples[949]
	t.Logf("240 labeled cases: hits %d/120, late %d/40, absent %d/60, update/revoke %d/60; four concurrent workers, 1000 warm lookups with %d hits p95=%s", hits, lateHits, nulls, updates, warmHits.Load(), p95)
	if hits < 108 || lateHits < 34 || nulls < 57 || updates < 54 || warmHits.Load() < 950 || p95 > 50*time.Millisecond {
		t.Fatal("retrieval acceptance threshold was not met")
	}
}

func TestProjectBotMemoryCandidateValidation(t *testing.T) {
	e := projectMemoryEvidence{Source: "current", Prior: "prior"}
	for _, raw := range []string{`{"text":"test","sources":["current","prior"]}`, `{"text":"","sources":[]}`} {
		if _, err := parseProjectMemoryCandidate(raw, e); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []string{`{"text":"test","sources":["current","other"]}`, `{"text":"test","sources":["current","prior"],"action":"approve"}`, `{"text":"","sources":[]}{"text":"","sources":[]}`, strings.Repeat("x", 2049)} {
		if _, err := parseProjectMemoryCandidate(raw, e); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	if verdict := projectMemoryNodeVerdict("passed", "# tests 1\n# pass 1"); verdict != "" {
		t.Fatalf("accepted unverifiable evidence: %s", verdict)
	}
	if _, err := projectMemoryClaudeResult([]byte(`{"type":"system","subtype":"init","tools":["Bash"],"mcp_servers":[],"plugins":[]}`)); err == nil {
		t.Fatal("accepted background model with tooling")
	}
}

func TestProjectBotMemoryCancelExtractionAndBudget(t *testing.T) {
	s := projectBotTestServer(t, t.TempDir())
	ctx := t.Context()
	p, err := s.getProjectByID(ctx, "bot-project")
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.bindProjectMemoryWorkspace(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, p.ID, "", "", projectBotInput{Mode: "chat", Text: "检查会话", RequestID: "cancel"})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = appendProjectBotEvent(ctx, tx, a.ID, "bot", "请说明检查范围", ""); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = appendProjectBotEvent(ctx, tx, a.ID, "chat", "项目纠正：会话恢复由 session-recovery.spec.ts 验证", ""); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = s.reconcileProjectMemory(ctx); err != nil {
		t.Fatal(err)
	}
	entered, canceled := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.processProjectMemoryJob(ctx, func(jobCtx context.Context, _, raw string) (string, error) {
			close(entered)
			<-jobCtx.Done()
			close(canceled)
			var e projectMemoryEvidence
			_ = json.Unmarshal([]byte(raw), &e)
			return projectMemoryJSON(projectMemoryCandidate{Text: "迟到结果", Sources: []string{e.Source, e.Prior}}), nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not start")
	}
	state, err = s.setProjectMemory(ctx, p, false, state.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("worker was not canceled")
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.db.QueryRow("select count(*) from project_bot_memory_notes").Scan(&count); err != nil || count != 0 {
		t.Fatalf("late write: %d %v", count, err)
	}
	state, err = s.setProjectMemory(ctx, p, true, state.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into project_bot_events(assignment_id,kind,text,at) values(?,'chat','纠正：检查停止后的回执',?)`, a.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err = s.reconcileProjectMemory(ctx); err != nil {
		t.Fatal(err)
	}
	// A cancel can arrive without a memory generation change when the
	// source assignment is paused and then resumed.
	restarted := make(chan struct{})
	go func() {
		done <- s.processProjectMemoryJob(ctx, func(jobCtx context.Context, _ string, raw string) (string, error) {
			close(restarted)
			<-jobCtx.Done()
			var e projectMemoryEvidence
			_ = json.Unmarshal([]byte(raw), &e)
			return projectMemoryJSON(projectMemoryCandidate{Text: "同代次迟到结果", Sources: []string{e.Source, e.Prior}}), nil
		})
	}()
	select {
	case <-restarted:
	case <-time.After(3 * time.Second):
		t.Fatal("second worker did not start")
	}
	s.cancelProjectMemoryAssignment(a.ID)
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second worker did not settle")
	}
	if err = s.db.QueryRow("select count(*) from project_bot_memory_notes").Scan(&count); err != nil || count != 0 {
		t.Fatalf("late write with unchanged generation: %d %v", count, err)
	}
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		n := makeProjectMemoryNote("correction", fmt.Sprintf("budget-%d", i), a.ID, 0, "", fmt.Sprintf("memory-budget-%d ", i)+strings.Repeat("字", 198), "", 0)
		n.State = "confirmed"
		if err := insertProjectMemoryNote(ctx, tx, p.ID, state, n, n.Source); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	bridge := &projectBotBridge{server: s, project: p, ctx: ctx}
	first := bridge.projectMemoryHints(ctx, "memory-budget-0 memory-budget-1 memory-budget-2", false)
	_ = bridge.projectMemoryHints(ctx, "没有相关线索", true)
	next := bridge.projectMemoryHints(ctx, "memory-budget-3 memory-budget-4 memory-budget-5", true)
	if len(first) != 2 || len(next) != 2 || len(bridge.projectMemory.delivered) != 4 || bridge.projectMemory.bytes > 4096 {
		t.Fatalf("turn budget: first=%d late=%d bytes=%d", len(first), len(next), bridge.projectMemory.bytes)
	}
	if got := bridge.projectMemoryHints(ctx, "memory-budget-2", true); len(got) != 0 {
		t.Fatalf("third lookup: %+v", got)
	}
}

func TestProjectBotMemoryCodexNoTools(t *testing.T) {
	if os.Getenv("MILEVIA_TEST_PROJECT_BOT_CODEX_CLI") != "1" {
		t.Skip("requires an installed Codex CLI")
	}
	const fakeKey = "milevia-local-memory-fixture"
	expected := `{"text":"Use session-recovery.spec.ts.","sources":["event:2","event:1"]}`
	var requested atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"models":[]}`))
			return
		}
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected endpoint: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		var request struct {
			Input json.RawMessage
			Tools []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("invalid provider request: %v", err)
			w.WriteHeader(400)
			return
		}
		if len(request.Tools) != 0 || strings.Contains(string(request.Input), "additional_tools") {
			t.Errorf("background model got tools: %s", projectMemoryJSON(request.Tools))
		}
		if !strings.Contains(string(request.Input), "event:2") || r.Header.Get("Authorization") != "Bearer "+fakeKey {
			t.Error("missing bounded evidence or test credential")
		}
		requested.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		writeCodexBotMockResponse(w, "resp_memory", map[string]any{"id": "msg_memory", "type": "message", "role": "assistant", "status": "completed",
			"content": []any{map[string]any{"type": "output_text", "text": expected, "annotations": []any{}}}})
	}))
	t.Cleanup(provider.Close)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("CODEX_API_KEY", fakeKey)
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "127.0.0.1")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(`model = "bot-fixture"
model_provider = "openai"
[mcp_servers.unexpected]
url = "http://127.0.0.1:1/unexpected"
required = true
`), 0600); err != nil {
		t.Fatal(err)
	}
	s := projectBotTestServer(t, t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	evidence := projectMemoryEvidence{Kind: "correction", Source: "event:2", Prior: "event:1", Correction: "Use session-recovery.spec.ts."}
	raw, err := s.extractProjectMemory(ctx, projectBotCodexAgent, projectMemoryJSON(evidence))
	if err != nil || raw != expected || requested.Load() != 1 {
		t.Fatalf("Codex no-tool extraction: raw=%q requests=%d err=%v", raw, requested.Load(), err)
	}
}

func TestProjectBotMemoryClaudeNoTools(t *testing.T) {
	if os.Getenv("MILEVIA_TEST_PROJECT_BOT_MEMORY_CLAUDE") != "1" {
		t.Skip("requires a native Claude Code CLI")
	}
	const expected = `{"text":"Check session-recovery.spec.ts.","sources":["event:2","event:1"]}`
	var requested atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		var request struct {
			Model    string
			Messages json.RawMessage
			Tools    []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("invalid Anthropic fixture request: %v", err)
			w.WriteHeader(400)
			return
		}
		if len(request.Tools) > 0 || !strings.Contains(string(request.Messages), "event:2") {
			t.Error("Claude requests must contain the scoped evidence and no tools")
		}
		requested.Add(1)
		output := map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "model": request.Model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]int{"input_tokens": 20, "output_tokens": 1}}
		w.Header().Set("Content-Type", "text/event-stream")
		events := []map[string]any{
			{"type": "message_start", "message": output},
			{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": ""}},
			{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": expected}},
			{"type": "content_block_stop", "index": 0},
			{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 10}},
			{"type": "message_stop"},
		}
		for _, e := range events {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], projectMemoryJSON(e))
		}
	}))
	t.Cleanup(provider.Close)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_BASE_URL", provider.URL)
	t.Setenv("ANTHROPIC_API_KEY", "milevia-memory-fixture")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("CLAUDE_CODE_USE_BEDROCK", "0")
	t.Setenv("CLAUDE_CODE_USE_VERTEX", "0")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "127.0.0.1")
	s := projectBotTestServer(t, t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()
	evidence := projectMemoryEvidence{Kind: "correction", Source: "event:2", Prior: "event:1", Correction: "Check session-recovery.spec.ts."}
	raw, err := s.extractProjectMemory(ctx, projectBotDefaultAgent, projectMemoryJSON(evidence))
	if err != nil || raw != expected || requested.Load() == 0 {
		t.Fatalf("Claude extraction: raw=%q requests=%d err=%v", raw, requested.Load(), err)
	}
}

func TestProjectBotMemoryDefaultUpgradePreservesOptOutAndExcludesHistory(t *testing.T) {
	s := projectBotTestServer(t, t.TempDir())
	ctx := t.Context()
	project, err := s.getProjectByID(ctx, "bot-project")
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.bindProjectMemoryWorkspace(ctx, project)
	if err != nil || !state.Enabled || state.Workspace == "" {
		t.Fatalf("initial state: %+v %v", state, err)
	}
	disabled, err := s.setProjectMemory(ctx, project, false, state.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`insert into projects(id,name,path,runner,runner_id,git_branch,claude_ready,created_at) values('legacy','Existing project',?,'wsl-local','windows-local','',1,?)`, t.TempDir(), time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Represent a project whose old database had no stored memory preference.
	if _, err = s.db.Exec(`delete from project_bot_memory_state where project_id='legacy'`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "legacy", "", "", projectBotInput{Mode: "chat", Text: "Existing history", RequestID: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	insertEvent := func(kind, body string, when time.Time) {
		t.Helper()
		if _, err := s.db.Exec(`insert into project_bot_events(assignment_id,kind,text,at) values(?,?,?,?)`, a.ID, kind, body, when); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().UTC().Add(-time.Minute)
	insertEvent("bot", "Existing answer", past)
	insertEvent("chat", "纠正：legacy-test", past)
	if err := s.migrateProjectMemory(ctx); err != nil {
		t.Fatal(err)
	}
	legacy, err := s.getProjectByID(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	bound, err := s.bindProjectMemoryWorkspace(ctx, legacy)
	if err != nil || !bound.Enabled || bound.Epoch != 1 || !bound.Since.After(past) || bound.Workspace == "" {
		t.Fatalf("upgraded state: %+v %v", bound, err)
	}
	kept, err := s.bindProjectMemoryWorkspace(ctx, project)
	if err != nil || kept.Enabled || kept.Epoch != disabled.Epoch {
		t.Fatalf("explicit opt-out was changed: %+v %v", kept, err)
	}
	insertEvent("chat", "项目纠正：current-test", time.Now().UTC())
	if err = s.reconcileProjectMemory(ctx); err != nil {
		t.Fatal(err)
	}
	var total int
	var source string
	err = s.db.QueryRow(`select count(*),coalesce(max(e.text),'') from project_bot_memory_jobs j join project_bot_events e on e.id=j.source_event where j.project_id='legacy'`).Scan(&total, &source)
	if err != nil || total != 1 || source != "项目纠正：current-test" {
		t.Fatalf("unexpected collected history count=%d source=%q err=%v", total, source, err)
	}
}

func projectBotWorkerMemoryFixture(t *testing.T, s *Server, a projectBotAssignment, entry string) (Project, projectMemoryNote) {
	t.Helper()
	ctx := t.Context()
	project, err := s.getProjectByID(ctx, a.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.bindProjectMemoryWorkspace(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	note := makeProjectMemoryNote("correction", "fixture", a.ID, 0, "", entry, "", 0)
	note.State = "confirmed"
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := insertProjectMemoryNote(ctx, tx, project.ID, state, note, entry); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return project, note
}

func TestProjectBotMemoryReplyReplayRevocation(t *testing.T) {
	s := projectBotTestServer(t, t.TempDir())
	ctx := t.Context()
	project, err := s.getProjectByID(ctx, "bot-project")
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.bindProjectMemoryWorkspace(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, project.ID, "", "", projectBotInput{Mode: "chat", Text: "查找回归入口", RequestID: "memory-reply"})
	if err != nil {
		t.Fatal(err)
	}

	const marker = "remembered-regression-entry.cjs"
	note := makeProjectMemoryNote("correction", "test-reply-source", a.ID, 0, "", marker, "", 0)
	note.State = "confirmed"
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = insertProjectMemoryNote(ctx, tx, project.ID, state, note, "test-reply-topic"); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Use a real claimed chat turn and its activity receipt so the normal
	// finish path, rather than a test insert, persists the reply.
	s.projectBot = &projectBotRuntime{}
	t.Cleanup(func() { s.projectBot = nil })
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || turn.ID == "" || !turn.chat() {
		t.Fatalf("claim: %+v %v", turn, err)
	}
	s.projectBot.chatActivity.value.TurnID = turn.ID
	first := &projectBotBridge{server: s, project: project, turn: turn, ctx: ctx}
	if hints := first.projectMemoryHints(ctx, marker, false); len(hints) != 1 {
		t.Fatalf("memory lookup: %+v", hints)
	}
	if err = s.finishProjectBotTurn(ctx, turn, "以前记录的入口是 "+marker, true, nil); err != nil {
		t.Fatal(err)
	}

	var replyID int64
	if err = s.db.QueryRow(`select id from project_bot_events where assignment_id=? and kind='bot' order by id desc limit 1`, a.ID).Scan(&replyID); err != nil {
		t.Fatal(err)
	}
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := loadProjectBotDetail(ctx, tx, a)
	tx.Rollback()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 9 {
		if _, err := s.db.Exec(`insert into project_bot_events(assignment_id,kind,text,at) values(?,'chat',?,?)`, a.ID, fmt.Sprintf("原始要求 %d", i), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	var through int64
	if err = s.db.QueryRow(`select max(id) from project_bot_events where assignment_id=?`, a.ID).Scan(&through); err != nil {
		t.Fatal(err)
	}
	older, err := projectBotOlderMessages(ctx, s.db, a.ID, 0, through)
	if err != nil || !slices.ContainsFunc(older, func(event projectBotMemory) bool { return event.SourceEvent == replyID }) {
		t.Fatalf("older replay fixture: %+v %v", older, err)
	}
	current := func() *projectBotBridge {
		return &projectBotBridge{server: s, project: project, turn: projectBotTurn{Assignment: a, ChatThrough: replyID}, ctx: ctx}
	}
	continuation := current()
	before, err := continuation.findProjectBotHistory(ctx, marker)
	if err != nil || !strings.Contains(before, marker) {
		t.Fatalf("valid history: %q %v", before, err)
	}
	if refs := continuation.projectMemoryDependencies(); len(refs) != 1 || refs[0].ID != note.ID {
		t.Errorf("next summary lost reply provenance: %+v", refs)
	}
	if _, err = s.changeProjectMemoryNote(ctx, project, note.ID, "forget", "", 1); err != nil {
		t.Fatal(err)
	}
	after, err := current().findProjectBotHistory(ctx, marker)
	if err != nil || strings.Contains(after, marker) {
		t.Errorf("history tool replayed revoked reply: %q %v", after, err)
	}
	reader := &projectMemoryPromptReader{bridge: current(), payload: map[string]any{"assignment": detail, "memories": []projectBotMemory{}, "olderConversationExcerpts": older}}
	raw, err := io.ReadAll(reader)
	if err != nil || strings.Contains(string(raw), marker) || !strings.Contains(string(raw), "查找回归入口") {
		t.Errorf("prompt must drop the revoked reply and retain the user message: %s %v", raw, err)
	}

	res := httptest.NewRecorder()
	s.routes().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/projects/bot-project/bots/assignments/"+a.ID, nil))
	if res.Code != 200 || !strings.Contains(res.Body.String(), marker) {
		t.Fatalf("the browser must retain the original reply: %d %s", res.Code, res.Body.String())
	}
}

func TestProjectBotMemoryRanksExplicitPathBeforeSameBasename(t *testing.T) {
	s := projectBotTestServer(t, t.TempDir())
	ctx := t.Context()
	project, err := s.getProjectByID(ctx, "bot-project")
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.bindProjectMemoryWorkspace(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	target := "packages/current feature/login.test.cjs"
	for i := range 20 {
		entry := fmt.Sprintf("packages/other-%02d/login.test.cjs", i)
		if i == 0 {
			entry = target
		}
		n := makeProjectMemoryNote("check", entry, "assignment", 0, "check", "Node 验证入口 "+entry, projectMemoryJSON(projectMemoryScope{Path: entry}), 0)
		n.State = "active"
		n.Updated = time.Now().UTC().Add(time.Duration(i) * time.Second)
		if err = insertProjectMemoryNote(ctx, tx, project.ID, state, n, entry); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// All entries are eligible for lexical selection. The test isolates
	// ranking from proof validation and uses more than the candidate limit.
	notes, _, err := s.selectProjectMemory(ctx, project.ID, `node --test "`+target+`"`)
	if err != nil || len(notes) != 1 || notes[0].Path != target {
		var paths []string
		for _, note := range notes {
			paths = append(paths, note.Path)
		}
		t.Fatalf("explicit test path %q returned %v: %v", target, paths, err)
	}
	bare, _, err := s.selectProjectMemory(ctx, project.ID, "login.test.cjs")
	if err != nil || len(bare) < 2 {
		t.Fatalf("bare filenames should still match: %d %v", len(bare), err)
	}
}
