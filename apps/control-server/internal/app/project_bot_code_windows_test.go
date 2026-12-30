//go:build windows

package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const projectBotFixtureCode = "exports.alpha = () => 0;\nexports.beta = () => 0;\n"
const projectBotLongLineLength = projectBotReadLineLimit + 200

func projectBotGitFixture(t *testing.T) (string, string) {
	t.Helper()
	return projectBotGitFixtureWithMath(t, projectBotFixtureCode, "false")
}

func projectBotGitFixtureWithMath(t *testing.T, math, autocrlf string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	git := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(input)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("", "init", "-q", "-b", "main")
	git("", "config", "core.autocrlf", autocrlf)
	var stream strings.Builder
	stream.WriteString("commit refs/heads/main\ncommitter Bot Fixture <fixture@example.invalid> 1 +0000\ndata 8\nfixture\n")
	for _, file := range []struct{ name, body string }{
		{"math.cjs", math},
		{"alpha-check.cjs", "const assert = require('node:assert/strict');\nassert.equal(require('./math.cjs').alpha(), Number(process.argv[2]));\nconsole.log('alpha passed');\n"},
		{"beta-check.cjs", "const assert = require('node:assert/strict');\nassert.equal(require('./math.cjs').beta(), 7);\nconsole.log('beta passed');\n"},
		{"long-line.txt", "old prefix " + strings.Repeat("x", projectBotLongLineLength) + "\n"},
		{"Fixtures/input.txt", "fixture\n"},
	} {
		fmt.Fprintf(&stream, "M 100644 inline %s\ndata %d\n%s\n", file.name, len(file.body), file.body)
	}
	stream.WriteString("M 100755 inline verify.sh\ndata 10\n#!/bin/sh\n\n")
	stream.WriteString("\ndone\n")
	git(stream.String(), "fast-import", "--quiet")
	git("", "reset", "--hard", "-q", "HEAD") // This test-only repository starts with a clean checkout.
	return dir, git("", "rev-parse", "HEAD")
}

func TestProjectBotGitRejectsConflictingDestinations(t *testing.T) {
	root, revision := projectBotGitFixture(t)
	s := projectBotTestServer(t, root)
	ctx := context.Background()
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "Add notes", RequestID: "code"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`update project_bot_assignments set revision=? where id=?`, revision, a.ID); err != nil {
		t.Fatal(err)
	}
	project, err := s.getProjectByID(ctx, a.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim %+v %v", turn, err)
		}
		return &projectBotBridge{server: s, turn: turn, project: project, revision: revision}
	}
	planner := claim()
	if _, err := planner.applyTool(ctx, "create_task", "Add notes", "Document the fixture", "", 0, "code", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, planner.turn, "", true, nil); err != nil {
		t.Fatal(err)
	}
	worker := claim()
	if _, err := worker.saveCodeFile(ctx, "notes/summary.txt", "missing", "summary\n", false); err != nil {
		t.Fatal(err)
	}
	before, err := loadProjectBotCandidate(ctx, s.db, a.ID, worker.turn.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"math.cjs/child.txt", "MATH.CJS", "fixtures/sibling.txt", "notes", "Notes/deep/another.txt"} {
		t.Run(name, func(t *testing.T) {
			if _, err := worker.saveCodeFile(ctx, name, "missing", "invalid\n", false); err == nil {
				t.Fatalf("accepted incompatible destination %q", name)
			}
		})
	}
	if t.Failed() {
		return
	}
	after, err := loadProjectBotCandidate(ctx, s.db, a.ID, worker.turn.TaskID)
	if err != nil || before != after {
		t.Fatalf("rejected destinations changed candidate: before=%+v after=%+v err=%v", before, after, err)
	}
	for _, name := range []string{"notes/deep/another.txt", "Fixtures/sibling.txt"} {
		if _, err := worker.saveCodeFile(ctx, name, "missing", "details\n", false); err != nil {
			t.Fatal(err)
		}
	}
	files, err := projectBotOverlay(ctx, s.db, a.ID, after.Parent, after.ID)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := worker.baseline().materialize(ctx, files, dir, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"notes/deep/another.txt", "Fixtures/sibling.txt"} {
		if contents, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(contents) != "details\n" {
			t.Fatalf("materialized %s: %q %v", name, contents, err)
		}
	}
	// Data written before destination checks may still reach verification or export.
	files["fixtures/legacy.txt"] = projectBotFile{Path: "fixtures/legacy.txt", Data: []byte("legacy\n")}
	if err := worker.baseline().materialize(ctx, files, t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "工作副本目录大小写冲突") {
		t.Fatalf("legacy candidate: want directory casing conflict, got %v", err)
	}
}

func TestProjectBotPatchWithUserGitPrefixes(t *testing.T) {
	root, revision := projectBotGitFixture(t)
	configRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(configRoot, "git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configRoot, "git", "config"), []byte("[diff]\n\tmnemonicPrefix = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	ctx := context.Background()
	probe := exec.CommandContext(ctx, "git", "config", "--bool", "--get", "diff.mnemonicPrefix")
	probe.Dir, probe.Env = configRoot, projectBotGitEnv()
	if output, err := probe.Output(); err != nil || strings.TrimSpace(string(output)) != "true" {
		t.Skipf("Git did not load the fixture's user config: %q %v", output, err)
	}
	files := map[string]projectBotFile{
		"math.cjs": {Path: "math.cjs", Data: []byte("exports.alpha = () => 7;\nexports.beta = () => 0;\n")},
	}
	patch, err := projectBotDiff(ctx, root, revision, nil, files)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "git", "apply", "--check", "-")
	cmd.Dir, cmd.Stdin = root, strings.NewReader(patch)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply --check: %v %s\n%s", err, output, patch)
	}
	if !strings.Contains(patch, "diff --git a/math.cjs b/math.cjs") {
		t.Fatalf("unexpected patch paths:\n%s", patch)
	}
}

func TestProjectBotCodeHandoffVerificationAndExport(t *testing.T) {
	if _, err := exec.LookPath("node.exe"); err != nil {
		t.Skip("requires local Node")
	}
	root, revision := projectBotGitFixture(t)
	child := filepath.Join(root, "nested-project")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := validateProjectBotRoot(context.Background(), child); err == nil {
		t.Fatal("nested project could read its enclosing repository")
	}
	s := projectBotTestServer(t, root)
	// This scenario repeatedly creates Windows sandboxes and runs Node while
	// verifying an intentional failure and the final regression batch.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled) values('bot-project',1)`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "Change alpha and beta separately", RequestID: "code"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`update project_bot_assignments set revision=? where id=?`, revision, a.ID); err != nil {
		t.Fatal(err)
	}
	project, err := s.getProjectByID(ctx, a.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim %+v %v", turn, err)
		}
		return &projectBotBridge{server: s, turn: turn, project: project, revision: revision}
	}
	finish := func(b *projectBotBridge) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, b.turn, "", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	tool := func(b *projectBotBridge, action, title, text, task, kind string, priority int) {
		t.Helper()
		if _, err := b.applyTool(ctx, action, title, text, task, priority, kind, nil); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
	}
	write := func(b *projectBotBridge, before, after string) {
		t.Helper()
		file := projectBotFile{Data: []byte(before)}
		if _, err := b.saveCodeFile(ctx, "math.cjs", file.hash(), after, false); err != nil {
			t.Fatal(err)
		}
	}
	check := func(b *projectBotBridge, task, file, expected string, args ...string) {
		t.Helper()
		output, err := b.verifyCandidate(ctx, task, projectBotCheckCommand{Program: "node", Args: append([]string{file}, args...)})
		if err != nil || !strings.Contains(output, " · "+expected) {
			t.Fatalf("verify %s: %s %v", file, output, err)
		}
	}
	planner := claim()
	tool(planner, "create_task", "A", "Change alpha after a clarification", "", "code", 20)
	tool(planner, "create_task", "B", "Change beta to 7", "", "code", 10)
	finish(planner)
	workerA := claim()
	write(workerA, projectBotFixtureCode, "exports.alpha = () => -1;\nexports.beta = () => 0;\n")
	tool(workerA, "ask", "", "What alpha value?", "", "", 0)
	finish(workerA)
	finish(claim())
	workerB := claim()
	if workerA.turn.TaskID == workerB.turn.TaskID || !workerB.turn.CodeTask {
		t.Fatal("B must progress while A is waiting")
	}
	longLine := "old prefix " + strings.Repeat("x", projectBotLongLineLength) + "\n"
	longHash := (projectBotFile{Data: []byte(longLine)}).hash()
	if _, err := workerB.saveCodeFile(ctx, "long-line.txt", longHash, "new prefix\n", false); err == nil {
		t.Fatal("whole-file write discarded the unseen portion of a long line")
	}
	oldPrefix := "old prefix"
	if _, err := workerB.updateCodeFile(ctx, "long-line.txt", longHash, "new prefix", false, &oldPrefix); err != nil {
		t.Fatalf("replace visible text in a partial view: %v", err)
	}
	bWrong := "exports.alpha = () => 0;\nexports.beta = () => 6;\n"
	bPassed := "exports.alpha = () => 0;\nexports.beta = () => 7;\n"
	betaTest, err := os.ReadFile(filepath.Join(root, "beta-check.cjs"))
	if err != nil {
		t.Fatal(err)
	}
	writeBetaTest := func(b *projectBotBridge, before, after string) error {
		t.Helper()
		_, err := b.saveCodeFile(ctx, "beta-check.cjs", (projectBotFile{Data: []byte(before)}).hash(), after, false)
		return err
	}
	write(workerB, projectBotFixtureCode, bWrong)
	check(workerB, "", "beta-check.cjs", "failed")
	shortcut := "console.log('candidate check passes');\n"
	if err := writeBetaTest(workerB, string(betaTest), shortcut); err != nil {
		t.Fatal(err)
	}
	tool(workerB, "report", "", "Candidate B requires review", "", "", 0)
	if err := writeBetaTest(workerB, shortcut, string(betaTest)); err == nil {
		t.Fatal("worker could still mutate the candidate after submitting the report")
	}
	finish(workerB)
	reviewer := claim()
	check(reviewer, workerB.turn.TaskID, "beta-check.cjs", "failed")
	if _, err := reviewer.applyTool(ctx, "accept_task", "", "", workerB.turn.TaskID, 0, "", nil); err == nil {
		t.Fatal("failed verification allowed adoption")
	}
	tool(reviewer, "update_task", "", "Test requires beta 7", workerB.turn.TaskID, "", 10)
	finish(reviewer)
	workerB = claim()
	write(workerB, bWrong, bPassed)
	brokenTest := "throw new Error('candidate check fails');\n"
	if err := writeBetaTest(workerB, shortcut, brokenTest); err != nil {
		t.Fatal(err)
	}
	tool(workerB, "report", "", "Corrected beta", "", "", 0)
	finish(workerB)
	reviewer = claim()
	check(reviewer, workerB.turn.TaskID, "beta-check.cjs", "failed")
	if _, err := reviewer.applyTool(ctx, "accept_task", "", "", workerB.turn.TaskID, 0, "", nil); err == nil {
		t.Fatal("the original check passed but the delivered snapshot was broken")
	}
	tool(reviewer, "update_task", "", "Fix the broken test", workerB.turn.TaskID, "", 10)
	finish(reviewer)
	workerB = claim()
	if err := writeBetaTest(workerB, brokenTest, string(betaTest)); err != nil {
		t.Fatal(err)
	}
	tool(workerB, "report", "", "Restored the beta test", "", "", 0)
	finish(workerB)
	reviewer = claim()
	check(reviewer, workerB.turn.TaskID, "beta-check.cjs", "passed")
	check(reviewer, workerB.turn.TaskID, "-e", "passed", "require('node:assert/strict').equal(require('./math.cjs').alpha(), 0)")
	tool(reviewer, "accept_task", "", "", workerB.turn.TaskID, "", 0)
	finish(reviewer)
	// Simulate checks saved before reviewers could flag them as long-term.
	if _, err := s.db.Exec(`update project_bot_checks set durable=null`); err != nil {
		t.Fatal(err)
	}
	config := s.config
	s.Close()
	s, err = New(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.recoverProjectBot(ctx)
	var afterRestart int64
	if err := s.db.QueryRow(`select result_version from project_bot_assignments where id=?`, a.ID).Scan(&afterRestart); err != nil || afterRestart != 1 {
		t.Fatalf("accepted result after restart = %d %v", afterRestart, err)
	}
	var question string
	if err := s.db.QueryRow(`select id from project_bot_questions where task_id=? and closed=0`, workerA.turn.TaskID).Scan(&question); err != nil {
		t.Fatal(err)
	}
	if _, err = s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, question, projectBotInput{Mode: "answer", Text: "11", RequestID: "answer"}); err != nil {
		t.Fatal(err)
	}
	finish(claim())
	resumed := claim()
	if resumed.turn.TaskID != workerA.turn.TaskID {
		t.Fatal("resume lost original task")
	}
	final := "exports.alpha = () => 11;\nexports.beta = () => 7;\n"
	write(resumed, bPassed, final)
	tool(resumed, "report", "", "Changed alpha to 11", "", "", 0)
	finish(resumed)
	reviewer = claim()
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "How far along is A?", RequestID: "status"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reviewer.applyTool(ctx, "update_task", "", "Retry A", resumed.turn.TaskID, 0, "", nil); !errors.Is(err, errProjectBotPendingChat) {
		t.Fatalf("an earlier reviewer can request rework before new messages are read: %v", err)
	}
	finish(reviewer)
	chat := claim()
	if chat.turn.ChatThrough == 0 {
		t.Fatal("pending question did not take precedence over code review")
	}
	finish(chat)
	reviewer = claim()
	output, err := reviewer.verifyCandidate(ctx, resumed.turn.TaskID, projectBotCheckCommand{Program: "node", Args: []string{"alpha-check.cjs", "11"}})
	if err != nil || !strings.Contains(output, "alpha passed") || !strings.Contains(output, "beta passed") || strings.Contains(output, " · failed") {
		t.Fatalf("A should repeat B's lasting check and skip its temporary assertion: %s %v", output, err)
	}
	tool(reviewer, "accept_task", "", "", resumed.turn.TaskID, "", 0)
	for _, action := range []string{"create_task", "update_task"} {
		if _, err := reviewer.applyTool(ctx, action, "重复验收", "再验证已经采纳的成果", resumed.turn.TaskID, 0, "code", nil); err == nil {
			t.Fatalf("candidate reviewer could %s after advancing the result", action)
		}
	}
	finish(reviewer)
	a, err = loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil || a.Result != 2 {
		t.Fatalf("result %+v %v", a, err)
	}
	// A fresh coordinator must see evidence on the final version for both
	// tasks. The regression inherited from the earlier task was run again.
	finalReview := claim()
	if finalReview.turn.TaskID != "" || !finalReview.turn.AllowWork || finalReview.turn.Assignment.Result != 2 {
		t.Fatalf("missing goal review: %+v", finalReview.turn)
	}
	for _, id := range []string{workerB.turn.TaskID, resumed.turn.TaskID} {
		if _, err := finalReview.applyTool(ctx, "confirm_goal", "", "核对组合版本的 11 和 7，两项均已运行独立断言", id, 0, "", nil); err != nil {
			t.Fatalf("goal %s: %v", id, err)
		}
	}
	finish(finalReview)
	if extra, err := s.claimProjectBotTurn(ctx); err != nil || extra.ID != "" {
		t.Fatalf("verified work still scheduled: %+v %v", extra, err)
	}
	files, err := projectBotOverlay(ctx, s.db, a.ID, a.Result, "")
	if err != nil || string(files["math.cjs"].Data) != final {
		t.Fatalf("final files=%+v %v", files, err)
	}
	if contents := string(files["long-line.txt"].Data); contents != "new prefix "+strings.Repeat("x", projectBotLongLineLength)+"\n" {
		t.Fatalf("partial edit discarded the long line: %d bytes", len(contents))
	}
	patch, err := projectBotDiff(ctx, root, revision, nil, files)
	if err != nil || !strings.Contains(patch, "diff --git a/math.cjs b/math.cjs") {
		t.Fatalf("patch %s %v", patch, err)
	}
	cmd := exec.CommandContext(ctx, "git", "apply", "--check", "-")
	cmd.Dir, cmd.Stdin = root, strings.NewReader(patch)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply --check: %s %v", output, err)
	}
	if contents, err := os.ReadFile(filepath.Join(root, "math.cjs")); err != nil || string(contents) != projectBotFixtureCode {
		t.Fatalf("original repository changed: %s %v", contents, err)
	}
	sourceURL := "/api/projects/" + a.ProjectID + "/bots/assignments/" + a.ID + "/workspace"
	response := httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, sourceURL, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("archive response %d: %s", response.Code, response.Body.String())
	}
	reader, err := zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var executable bool
	for _, entry := range reader.File {
		if entry.Name == "verify.sh" {
			executable = entry.Mode().Perm() == 0755
		}
	}
	if !executable {
		t.Fatal("workspace ZIP lost the mode of a Git executable")
	}
	shipped, err := reader.Open("math.cjs")
	if err != nil {
		t.Fatal(err)
	}
	defer shipped.Close()
	content, err := io.ReadAll(shipped)
	if err != nil || string(content) != final {
		t.Fatalf("workspace contents=%q %v", content, err)
	}
	response = httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, sourceURL+"?version=1", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Header().Get("Content-Disposition"), "result-1.zip") {
		t.Fatalf("old workspace response %d: %s", response.Code, response.Header())
	}
	reader, err = zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	previous, err := reader.Open("math.cjs")
	if err != nil {
		t.Fatal(err)
	}
	defer previous.Close()
	content, err = io.ReadAll(previous)
	if err != nil || string(content) != bPassed {
		t.Fatalf("pinned archive used the wrong result: %q %v", content, err)
	}
	response = httptest.NewRecorder()
	changesURL := strings.TrimSuffix(sourceURL, "/workspace") + "/changes?version=1"
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, changesURL, nil))
	var preview struct {
		ResultVersion int64  `json:"resultVersion"`
		Patch         string `json:"patch"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &preview); err != nil || response.Code != http.StatusOK ||
		preview.ResultVersion != 1 || !strings.Contains(preview.Patch, "+exports.beta = () => 7;") || strings.Contains(preview.Patch, "+exports.alpha = () => 11;") {
		t.Fatalf("pinned patch used the wrong result: %d %+v %v", response.Code, preview, err)
	}
	draft, err := loadProjectBotCandidate(ctx, s.db, a.ID, resumed.turn.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	query := url.Values{"taskId": {draft.TaskID}, "candidateId": {draft.ID}, "generation": {"0"}}
	response = httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, sourceURL+"?"+query.Encode(), nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("download silently replaced a stale draft: %d", response.Code)
	}
}

func TestProjectBotLiveCodeDelivery(t *testing.T) {
	if os.Getenv("MILEVIA_TEST_LIVE_PROJECT_BOT") != "1" {
		t.Skip("requires authenticated local Claude CLI")
	}
	if !projectBotCodeAvailable() {
		t.Fatal("the production Windows isolation probe did not pass")
	}
	root, _ := projectBotGitFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()
	s, err := New(ctx, Config{DisableWSLProbe: true, DatabasePath: filepath.Join(t.TempDir(), "bot-live.db"), WorkspaceGuardDir: t.TempDir(), ClaudePath: "claude", ApprovalHook: "../../../../scripts/claude-approval-hook.sh"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.db.Exec(`insert into projects(id,name,path,runner,git_branch,claude_ready,created_at) values('bot-project','Bot live',?,'windows-local','main',1,?)`, root, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: s.routes()}
	defer server.Close()
	go server.Serve(listener)
	base := "http://" + listener.Addr().String() + "/api/projects/bot-project/bots"
	request := func(method, path string, input any, result any) {
		t.Helper()
		var body io.Reader
		if input != nil {
			data, _ := json.Marshal(input)
			body = bytes.NewReader(data)
		}
		req, err := http.NewRequestWithContext(ctx, method, base+path, body)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			payload, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s %s = %d %s", method, path, resp.StatusCode, payload)
		}
		if result != nil {
			if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
				t.Fatal(err)
			}
		}
	}
	request(http.MethodPut, "/settings", map[string]any{"enabled": true, "rules": "仓库的 result-note.txt 交付标记应为 beta verified。"}, nil)
	input := projectBotInput{RequestID: "live-code", Text: "请完成我引用的看板任务，独立验证后把成果交给我。"}
	multiple := os.Getenv("MILEVIA_TEST_LIVE_PROJECT_BOT_MULTITASK") == "1"
	if multiple {
		input.Text = "请帮我做两件独立的代码改动，分别交给 Agent，都在 math.cjs。先做 A，alpha 要返回几请先问我，收到答案再改，用 node alpha-check.cjs 加我的数字检查。等我回答时继续做 B，beta 返回 7，按项目规则新建 result-note.txt，用 node beta-check.cjs 检查。B 好了就先交给我。现有检查脚本保留。"
	} else {
		now := time.Now().UTC()
		if _, err := s.db.Exec(`insert into tasks(id,project_id,title,description,status,created_at,updated_at) values('live-reference','bot-project','修正 beta 返回值',?,'todo',?,?)`,
			"让 math.cjs 的 beta() 返回 7，并按项目规则新建 result-note.txt。保留 alpha 和现有检查脚本。运行 node beta-check.cjs。", now, now); err != nil {
			t.Fatal(err)
		}
		input.TaskIDs = []string{"live-reference"}
	}
	var a projectBotAssignment
	request(http.MethodPost, "/assignments", input, &a)
	var detail projectBotDetail
	answered := false
	expectedVersion := int64(1)
	if multiple {
		expectedVersion = 2
	}
	for {
		request(http.MethodGet, "/assignments/"+a.ID, nil, &detail)
		a = detail.Assignment
		if multiple && !answered && a.Result > 0 && len(detail.Questions) > 0 {
			files, err := projectBotOverlay(ctx, s.db, a.ID, a.Result, "")
			if err != nil || a.Result != 1 || strings.TrimSpace(string(files["result-note.txt"].Data)) != "beta verified" {
				t.Fatalf("task B did not deliver its draft while task A waited: version=%d files=%+v err=%v", a.Result, files, err)
			}
			request(http.MethodPost, "/assignments/"+a.ID+"/messages", map[string]string{"clientRequestId": "live-answer", "text": "alpha 返回 11。beta 按原计划。"}, nil)
			answered = true
			continue
		}
		if detail.ResultDeliverable && !detail.Active && !detail.Queued ||
			a.State == "paused" || detail.ChatNeedsRetry ||
			(!multiple || answered) && !detail.Active && !detail.ChatPending && !detail.Queued && len(detail.Questions) > 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Logf("timed out while testing delivery: state=%s, result=%d, tasks=%+v, questions=%+v", a.State, a.Result, detail.Tasks, detail.Questions)
		case <-time.After(2 * time.Second):
			continue
		}
		break
	}
	if !detail.ResultDeliverable || a.Result != expectedVersion || multiple && !answered {
		rows, _ := s.db.Query(`select kind,text from project_bot_events where assignment_id=? and kind in ('bot','status','report')`, a.ID)
		if rows != nil {
			defer rows.Close()
			for rows.Next() {
				var kind, text string
				_ = rows.Scan(&kind, &text)
				t.Logf("%s: %s", kind, truncateBotRunes(text, 1200))
			}
		}
		t.Fatalf("expected signed result version %d, got version %d, signed=%t, answered=%t", expectedVersion, a.Result, detail.ResultDeliverable, answered)
	}
	files, err := projectBotOverlay(ctx, s.db, a.ID, a.Result, "")
	if err != nil || !strings.Contains(string(files["math.cjs"].Data), "7") || strings.TrimSpace(string(files["result-note.txt"].Data)) != "beta verified" {
		t.Fatalf("deliverable=%+v %v", files, err)
	}
	if multiple && !strings.Contains(string(files["math.cjs"].Data), "11") {
		t.Fatal("original Worker did not incorporate the answer")
	}
	patch, err := projectBotDiff(ctx, root, a.Revision, nil, files)
	if err != nil || !strings.Contains(patch, "result-note.txt") {
		t.Fatalf("patch=%s %v", patch, err)
	}
	cmd := exec.CommandContext(ctx, "git", "apply", "--check", "-")
	cmd.Dir, cmd.Stdin = root, strings.NewReader(patch)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply --check: %s %v", output, err)
	}
	var passed int
	if err := s.db.QueryRow(`select count(*) from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id where c.assignment_id=? and k.reviewer=1 and k.state='passed'`, a.ID).Scan(&passed); err != nil || passed == 0 {
		t.Fatalf("real independent checks=%d %v", passed, err)
	}
	if !multiple {
		request(http.MethodPost, "/assignments/"+a.ID+"/messages", map[string]string{"clientRequestId": "live-patch", "text": "把当前通过检查的补丁发到这条对话里。"}, nil)
		for {
			var artifacts int
			if err := s.db.QueryRowContext(ctx, `select count(*) from project_bot_events where assignment_id=? and kind='artifact'`, a.ID).Scan(&artifacts); err != nil {
				t.Fatal(err)
			}
			if artifacts != 0 {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("Claude did not attach the existing deliverable in chat")
			case <-time.After(2 * time.Second):
			}
		}
	}
	status := exec.CommandContext(ctx, "git", "--no-optional-locks", "status", "--porcelain=v1")
	status.Dir = root
	if output, err := status.CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("original Git working tree changed: %s %v", output, err)
	}
	t.Logf("live Claude signed version %d with %d reviewer checks and %d signed goals; patch applies cleanly", a.Result, passed, len(detail.GoalReview))
}

func TestProjectBotContinuesPlanningAfterTwentyFourTasks(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "核对多个组件再进行总核对", RequestID: "many-tasks"})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.claimProjectBotTurn(ctx)
	if err != nil || plan.ID == "" {
		t.Fatalf("claim planner: %+v %v", plan, err)
	}
	bridge := projectBotBridge{server: s, turn: plan}
	var predecessors []string
	for i := 1; i <= 25; i++ {
		response, err := bridge.applyTool(ctx, "create_task", fmt.Sprintf("组件 %d", i), fmt.Sprintf("检查组件 %d 的行为", i), "", 0, "research", nil)
		if err != nil || !strings.HasPrefix(response, projectBotTaskCreated) {
			t.Fatalf("task %d: %q %v", i, response, err)
		}
		predecessors = append(predecessors, strings.TrimPrefix(response, projectBotTaskCreated))
	}
	if response, err := bridge.applyTool(ctx, "create_task", "换个名字", "  检查组件 1 的行为  ", "", 0, "research", nil); err != nil || !strings.Contains(response, "已有相同要求") {
		t.Fatalf("renaming a task bypassed action deduplication: %q %v", response, err)
	}
	if _, err := s.db.ExecContext(ctx, "update project_bot_tasks set state='done' where assignment_id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	response, err := bridge.applyTool(ctx, "create_task", "总核对", "检查组件组合后的行为", "", 0, "research", predecessors)
	if err != nil || !strings.HasPrefix(response, projectBotTaskCreated) {
		t.Fatalf("combined task: %q %v", response, err)
	}
	if err := s.finishProjectBotTurn(ctx, plan, "已拆分任务", true, nil); err != nil {
		t.Fatal(err)
	}
	next, err := s.claimProjectBotTurn(ctx)
	if err != nil || next.TaskID != strings.TrimPrefix(response, projectBotTaskCreated) {
		t.Fatalf("claim follow-up after first 25 tasks: %+v %v", next, err)
	}
}

func TestProjectBotDependenciesAndNewRequirements(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled) values('bot-project',1)`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "A before B", RequestID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	planner, err := s.claimProjectBotTurn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b := projectBotBridge{server: s, turn: planner}
	if _, err := b.applyTool(ctx, "create_task", "A", "Predecessor", "", 1, "code", nil); err != nil {
		t.Fatal(err)
	}
	var first, second string
	if err := s.db.QueryRow(`select id from project_bot_tasks where assignment_id=? and title='A'`, a.ID).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if _, err := b.applyTool(ctx, "create_task", "B", "Dependent", "", 100, "code", []string{first}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`select id from project_bot_tasks where assignment_id=? and title='B'`, a.ID).Scan(&second); err != nil {
		t.Fatal(err)
	}
	if _, err := b.applyTool(ctx, "update_task", "", "Cycle", first, 9, "", []string{second}); err == nil {
		t.Fatal("cycle was accepted")
	}
	if err := s.finishProjectBotTurn(ctx, planner, "", true, nil); err != nil {
		t.Fatal(err)
	}
	worker, err := s.claimProjectBotTurn(ctx)
	if err != nil || worker.TaskID != first {
		t.Fatalf("dependency was not enforced: %+v %v", worker, err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "code", Text: "Change the requirement", RequestID: "refresh"}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, worker, "", true, nil); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := s.db.QueryRow(`select state from project_bot_tasks where id=?`, first).Scan(&state); err != nil || state != "queued" {
		t.Fatalf("stale result should be queued: %s %v", state, err)
	}
	planner, err = s.claimProjectBotTurn(ctx)
	if err != nil || planner.TaskID != "" || planner.Requirements == worker.Requirements {
		t.Fatalf("expected current coordinator: %+v %v", planner, err)
	}
	b.turn = planner
	if _, err := b.applyTool(ctx, "ask", "", "Can A continue?", first, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := b.applyTool(ctx, "cancel_task", "", "A was withdrawn", first, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`select state from project_bot_tasks where id=?`, first).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("withdrawn task should be cancelled: %s %v", state, err)
	}
	var openQuestions int
	if err := s.db.QueryRow(`select count(*) from project_bot_questions where task_id=? and closed=0`, first).Scan(&openQuestions); err != nil || openQuestions != 0 {
		t.Fatalf("cancelled task has open questions: %d %v", openQuestions, err)
	}
	if _, err := b.applyTool(ctx, "update_task", "", "Proceed independently", second, 100, "", []string{}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, planner, "", true, nil); err != nil {
		t.Fatal(err)
	}
	next, err := s.claimProjectBotTurn(ctx)
	if err != nil || next.TaskID != second {
		t.Fatalf("updated dependency should let B continue: %+v %v", next, err)
	}
	b.turn = next
	if _, err := b.applyTool(ctx, "report", "", "B is ready for review", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, next, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "B should wait for A after all", RequestID: "review-dependency"}); err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || chat.ChatThrough == 0 {
		t.Fatalf("expected chat before review: %+v %v", chat, err)
	}
	b.turn = chat
	if _, err := b.applyChatTool(ctx, "update_task", projectBotChatAction{MessageID: chat.ChatThrough, TaskID: second, Dependencies: []string{first}}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	planner, err = s.claimProjectBotTurn(ctx)
	if err != nil || planner.TaskID != "" || !planner.AllowWork {
		t.Fatalf("expected the outstanding worker report: %+v %v", planner, err)
	}
	b.turn = planner
	if _, err := b.verifyCandidate(ctx, second, projectBotCheckCommand{Program: "node", Args: []string{"verify.cjs"}}); !errors.Is(err, errBotConflict) {
		t.Fatalf("review could bypass the newly added dependency: %v", err)
	}
	if err := s.finishProjectBotTurn(ctx, planner, "", true, nil); err != nil {
		t.Fatal(err)
	}
	followup, err := s.claimProjectBotTurn(ctx)
	if err != nil || followup.ID == "" || followup.TaskID != "" || !followup.CancelledDependencyReview {
		t.Fatalf("expected coordination before any blocked review could run: %+v %v", followup, err)
	}
	b.turn = followup
	if _, err := b.verifyCandidate(ctx, second, projectBotCheckCommand{Program: "node", Args: []string{"verify.cjs"}}); !errors.Is(err, errBotConflict) {
		t.Fatalf("follow-up review could bypass the cancelled prerequisite: %v", err)
	}
	if err := s.finishProjectBotTurn(ctx, followup, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if turn, err := s.claimProjectBotTurn(ctx); err != nil || turn.ID != "" {
		t.Fatalf("scheduler did not wait for a decision: %+v %v", turn, err)
	}
}

func TestProjectBotParallelStopWaitsForBothLeases(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "核对接口兼容性", RequestID: "code"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim turn: %+v, %v", turn, err)
		}
		return &projectBotBridge{server: s, turn: turn}
	}
	finish := func(b *projectBotBridge) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, b.turn, "", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	planner := claim()
	for _, title := range []string{"接口", "页面", "独立调查"} {
		if _, err := planner.applyTool(ctx, "create_task", title, "独立实现"+title, "", 0, "code", nil); err != nil {
			t.Fatal(err)
		}
	}
	finish(planner)
	if _, err := s.db.Exec("update project_bot_assignments set revision='fixed-base' where id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	runtime := &projectBotRuntime{wake: make(chan struct{}, 1)}
	s.projectBot = runtime
	t.Cleanup(func() { s.projectBot = nil })
	first := claim()
	runtime.work = projectBotRunningTurn{id: first.turn.ID, assignment: a.ID, taskID: first.turn.TaskID}
	second := claim()
	if first.turn.TaskID == "" || second.turn.TaskID == "" || first.turn.TaskID == second.turn.TaskID || !second.turn.ExtraSlot {
		t.Fatalf("independent leases: %+v %+v", first.turn, second.turn)
	}
	runtime.peer = projectBotRunningTurn{id: second.turn.ID, assignment: a.ID, taskID: second.turn.TaskID}
	if extra, err := s.claimProjectBotTurn(ctx); err != nil || extra.ID != "" {
		t.Fatalf("over-claimed: %+v %v", extra, err)
	}

	saved, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.controlProjectBot(ctx, a.ProjectID, a.ID, "stop", saved.Version); err != nil {
		t.Fatal(err)
	}
	finish(second)
	runtime.peer = projectBotRunningTurn{}
	saved, err = loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil || saved.State != "stopping" || saved.active != first.turn.ID {
		t.Fatalf("early stop %+v %v", saved, err)
	}
	if _, err := second.applyTool(ctx, "report", "", "过期结果", "", 0, "", nil); err == nil {
		t.Fatal("late worker was allowed to report")
	}
	finish(first)
	runtime.work = projectBotRunningTurn{}
	saved, err = loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil || saved.State != "stopped" || saved.active != "" || saved.peer != "" {
		t.Fatalf("stop leaked lease %+v %v", saved, err)
	}
	if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
		t.Fatalf("stopped job came back: %+v %v", next, err)
	}
}

func TestProjectBotParallelCandidateLeaseAndSerialIntegration(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "分别实现接口和页面，然后核对两者的兼容性", RequestID: "code"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim turn: %+v, %v", turn, err)
		}
		return &projectBotBridge{server: s, turn: turn}
	}
	finish := func(b *projectBotBridge) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, b.turn, "", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	chat := claim()
	if !chat.turn.chat() {
		t.Fatalf("single request did not enter chat: %+v", chat.turn)
	}
	create := func(title, instruction string, deps []string) string {
		t.Helper()
		response, err := chat.applyChatTool(ctx, "create_task", projectBotChatAction{
			MessageID: chat.turn.ChatThrough, Title: title, Text: instruction, Kind: "code", Dependencies: deps,
		})
		if err != nil || !strings.HasPrefix(response, projectBotTaskCreated) {
			t.Fatalf("create %s from chat: %q %v", title, response, err)
		}
		return strings.TrimPrefix(response, projectBotTaskCreated)
	}
	api := create("接口", "独立实现接口", nil)
	page := create("页面", "独立实现页面", nil)
	create("兼容性", "核对组合行为", []string{api, page})
	finish(chat)
	if _, err := s.db.Exec("update project_bot_assignments set revision='fixed-base' where id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	runtime := &projectBotRuntime{wake: make(chan struct{}, 1)}
	s.projectBot = runtime
	t.Cleanup(func() { s.projectBot = nil })
	first := claim()
	runtime.work = projectBotRunningTurn{id: first.turn.ID, assignment: a.ID, taskID: first.turn.TaskID}
	second := claim()
	if first.turn.TaskID == "" || second.turn.TaskID == "" || first.turn.TaskID == second.turn.TaskID || !second.turn.ExtraSlot {
		t.Fatalf("independent leases: %+v %+v", first.turn, second.turn)
	}
	runtime.peer = projectBotRunningTurn{id: second.turn.ID, assignment: a.ID, taskID: second.turn.TaskID}
	if extra, err := s.claimProjectBotTurn(ctx); err != nil || extra.ID != "" {
		t.Fatalf("over-claimed: %+v %v", extra, err)
	}
	for range 2 {
		if _, err := first.applyTool(ctx, "send_task_note", "", "接口约定为 value", second.turn.TaskID, 0, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	notes, err := second.applyTool(ctx, "read_task_notes", "", "", "", 0, "", nil)
	if err != nil || strings.Count(notes, "接口约定为 value") != 1 || !strings.Contains(notes, first.turn.TaskID) {
		t.Fatalf("bad note receipt: %s %v", notes, err)
	}
	stale, err := loadProjectBotWorkerNotes(ctx, s.db, a.ID, second.turn.TaskID, second.turn.Requirements, second.turn.TaskRevision+1)
	if err != nil || len(stale) != 0 {
		t.Fatalf("old notes entered new revision: %+v %v", stale, err)
	}
	const peerEntry = "peer-worker-memory.test.cjs"
	project, dependency := projectBotWorkerMemoryFixture(t, s, a, peerEntry)
	first.project, first.ctx = project, ctx
	second.project, second.ctx = project, ctx
	if got := first.projectMemoryHints(ctx, peerEntry, false); len(got) != 1 || got[0].ID != dependency.ID {
		t.Fatalf("sender did not receive source memory: %+v", got)
	}
	if _, err := first.applyTool(ctx, "send_task_note", "", peerEntry, second.turn.TaskID, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	peerNotes, err := loadProjectBotWorkerNotes(ctx, s.db, a.ID, second.turn.TaskID, second.turn.Requirements, second.turn.TaskRevision)
	if err != nil {
		t.Fatal(err)
	}
	readNotes := func(b *projectBotBridge) string {
		t.Helper()
		b.token = "fixture"
		b.ready.Store(true)
		request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_task_notes"}}`))
		request.Header.Set("Authorization", "Bearer "+b.token)
		res := httptest.NewRecorder()
		b.ServeHTTP(res, request)
		if res.Code != http.StatusOK || strings.Contains(res.Body.String(), `"isError":true`) {
			t.Fatalf("read_task_notes failed: %d %s", res.Code, res.Body.String())
		}
		return res.Body.String()
	}
	receiver := &projectBotBridge{server: s, project: project, turn: second.turn, ctx: ctx}
	if got := readNotes(receiver); !strings.Contains(got, peerEntry) || len(receiver.projectMemoryDependencies()) != 1 {
		t.Fatalf("valid peer note or its provenance did not reach the receiver: %s", got)
	}
	queued := &projectMemoryPromptReader{
		bridge: second, payload: map[string]any{"workerNotes": peerNotes}, query: "核对接口",
	}
	if _, err := s.changeProjectMemoryNote(ctx, project, dependency.ID, "forget", "", 1); err != nil {
		t.Fatal(err)
	}
	toolOutput := readNotes(second)
	raw, err := io.ReadAll(queued)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(toolOutput, peerEntry) || strings.Contains(string(raw), peerEntry) {
		t.Fatalf("revoked source returned through peer notes: tool=%s, prompt=%s", toolOutput, raw)
	}
	if !strings.Contains(toolOutput, "接口约定为 value") || !strings.Contains(string(raw), "接口约定为 value") {
		t.Fatalf("unrelated note was lost: tool=%s, prompt=%s", toolOutput, raw)
	}
	if _, err := second.applyTool(ctx, "report", "", "页面已实现", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := first.applyTool(ctx, "report", "", "接口已实现", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finish(first)
	runtime.work = projectBotRunningTurn{}
	if coordinator, err := s.claimProjectBotTurn(ctx); err != nil || coordinator.ID != "" {
		t.Fatalf("premature adoption: %+v %v", coordinator, err)
	}
	saved, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil || saved.active != second.turn.ID || saved.peer != "" {
		t.Fatalf("lost sibling lease: %+v %v", saved, err)
	}
	finish(second)
	runtime.peer = projectBotRunningTurn{}
	var ready int
	if err := s.db.QueryRow("select count(*) from project_bot_tasks where assignment_id=? and state='review'", a.ID).Scan(&ready); err != nil || ready != 2 {
		t.Fatalf("sibling report invalidated: %d %v", ready, err)
	}
	if err := s.finishProjectBotTurn(ctx, first.turn, "late", true, nil); err != nil {
		t.Fatal(err)
	}
	reviewer := claim()
	if reviewer.turn.TaskID != "" || !reviewer.turn.AllowWork || reviewer.turn.ReviewCheckAfter == nil {
		t.Fatalf("expected sole coordinator %+v", reviewer.turn)
	}
	for _, available := range reviewer.tools() {
		if available.Name == "create_task" {
			t.Fatal("candidate review exposed the planning tool")
		}
	}
}

func TestProjectBotFinalGoalEvidenceOnCombinedVersion(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "同步编辑", RequestID: "integration"})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, id := range []string{"left", "right"} {
		if _, err = tx.Exec(`insert into project_bot_tasks(id,assignment_id,title,instruction,kind,state) values(?,?,?,?,'code','done')`, id, a.ID, id, "检查"+id); err != nil {
			t.Fatal(err)
		}
		c, err := prepareProjectBotCandidate(ctx, tx, a, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,durable)
            values(?,?,?, ?,1,'passed',?,0,1,?,CURRENT_TIMESTAMP,1)`, id, c.ID, c.Generation, `{"program":"node","args":["`+id+`.js"],"directory":"."}`, id, id); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec("insert into project_bot_adoptions(assignment_id,version,candidate_id,check_id) values(?,?,?,?)", a.ID, a.Result+1, c.ID, id); err != nil {
			t.Fatal(err)
		}
		a.Result++
	}
	a.goalReviewVersion = a.Result
	if _, err := confirmProjectBotGoal(ctx, tx, a, "left", "review", "旧版只测过左侧"); err == nil {
		t.Fatal("old result used for final acceptance")
	}
	if err := verifyProjectBotCombinedBatch(ctx, tx, a, "right", "right"); err == nil {
		t.Fatal("missing inherited check")
	}
	if _, err = tx.Exec(`update project_bot_checks set steps=2 where id='right'`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,durable)
    select 'regression',r.candidate_id,r.generation,json_remove(l.command,'$.directory'),1,'passed',r.batch_id,1,2,'regression',CURRENT_TIMESTAMP,1
    from project_bot_checks r,project_bot_checks l where r.id='right' and l.id='left'`); err != nil {
		t.Fatal(err)
	}
	if err := verifyProjectBotCombinedBatch(ctx, tx, a, "right", "right"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("update project_bot_checks set inherited=1 where id='right'"); err != nil {
		t.Fatal(err)
	}
	if _, err := confirmProjectBotGoal(ctx, tx, a, "right", "review", "用继承检查签收右侧"); err == nil {
		t.Fatal("an inherited-only batch supported the current task's goal")
	}
	if _, err := tx.Exec("update project_bot_checks set inherited=0 where id='right'"); err != nil {
		t.Fatal(err)
	}
	for _, task := range []string{"left", "right"} {
		if _, err := confirmProjectBotGoal(ctx, tx, a, task, "review", "独立核对组合版本的断言和运行结果"); err != nil {
			t.Fatal(err)
		}
	}
	if missing, err := pendingProjectBotGoal(ctx, tx, a); err != nil || missing != "" {
		t.Fatalf("missing=%q err=%v", missing, err)
	}
	if _, err = tx.Exec("update project_bot_checks set state='failed' where id='regression'"); err != nil {
		t.Fatal(err)
	}
	if missing, err := pendingProjectBotGoal(ctx, tx, a); err != nil || missing == "" {
		t.Fatalf("invalid proof accepted %q %v", missing, err)
	}
	a.Result++
	if _, err := confirmProjectBotGoal(ctx, tx, a, "right", "review", "旧版回执"); err == nil {
		t.Fatal("reused old receipt")
	}
}

func TestProjectBotCombinationInvalidatesChecksAndRequeuesConflictingDraft(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "同步编辑", RequestID: "integration"})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, item := range []struct{ id, path string }{{"same", "A.go"}, {"different", "b.go"}, {"child", "a.go/child"}} {
		if _, err = tx.Exec(`insert into project_bot_tasks(id,assignment_id,title,instruction,kind,state) values(?,?,?,'需求','code','review')`, item.id, a.ID, item.id); err != nil {
			t.Fatal(err)
		}
		c, err := prepareProjectBotCandidate(ctx, tx, a, item.id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`insert into project_bot_candidate_files(candidate_id,path_key,path,contents,deleted,executable) values(?,?,?,?,0,0)`, c.ID, strings.ToLower(item.path), item.path, []byte("worker")); err != nil {
			t.Fatal(err)
		}
	}
	a.Result = 1
	if _, err = tx.Exec(`insert into project_bot_result_files(assignment_id,version,path_key,path,contents,deleted,executable)
 values(?,1,'a.go','a.go',?,0,0)`, a.ID, []byte("integrated")); err != nil {
		t.Fatal(err)
	}
	if err = integrateProjectBotReviews(ctx, tx, a); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ id, state string }{{"same", "queued"}, {"different", "review"}, {"child", "queued"}} {
		var status string
		if err = tx.QueryRow("select state from project_bot_tasks where id=?", item.id).Scan(&status); err != nil || status != item.state {
			t.Fatalf("task %s: %q, %v", item.id, status, err)
		}
		c, err := loadProjectBotCandidate(ctx, tx, a.ID, item.id)
		if err != nil {
			t.Fatal(err)
		}
		if item.state == "review" && (c.Parent != 1 || c.Generation != 1) {
			t.Fatalf("invalid rebase: %+v", c)
		}
		if status == "queued" {
			next, err := prepareProjectBotCandidate(ctx, tx, a, item.id)
			if err != nil || next.PreviousID != c.ID || next.Parent != 1 {
				t.Fatalf("lost conflict: %+v %v", next, err)
			}
		}
	}
}

func TestProjectBotDeadlineUsesNewChecksInsteadOfAttemptLimit(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "核对接口兼容性", RequestID: "code"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim turn: %+v, %v", turn, err)
		}
		return &projectBotBridge{server: s, turn: turn}
	}
	finish := func(b *projectBotBridge) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, b.turn, "", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	planner := claim()
	if _, err := planner.applyTool(ctx, "create_task", "核实草稿", "检查边界条件", "", 0, "code", nil); err != nil {
		t.Fatal(err)
	}
	finish(planner)
	var id string
	for _, item := range []struct{ name, command string }{{"first", "a"}, {"second", "b"}, {"duplicate", "b"}} {
		worker := claim()
		if worker.turn.TaskID == "" || (id != "" && worker.turn.TaskID != id) {
			t.Fatalf("missing worker %s", item.name)
		}
		id = worker.turn.TaskID
		c, err := loadProjectBotCandidate(ctx, s.db, a.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.db.Exec(`insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at)
    values(?,?,?,?,0,'passed',?,0,1,?,CURRENT_TIMESTAMP)`, item.name, c.ID, c.Generation, item.command, item.name, item.name); err != nil {
			t.Fatal(err)
		}
		if err = s.finishProjectBotTurn(ctx, worker.turn, "", true, context.DeadlineExceeded); err != nil {
			t.Fatal(err)
		}
	}
	coordinator := claim()
	if coordinator.turn.TaskID != "" || !coordinator.turn.AllowWork {
		t.Fatalf("unchanged check should trigger diagnosis: %+v", coordinator.turn)
	}
}

func TestProjectBotReworkRequiresFreshIndependentReview(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "核对接口兼容性", RequestID: "code"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim turn: %+v, %v", turn, err)
		}
		return &projectBotBridge{server: s, turn: turn}
	}
	finish := func(b *projectBotBridge) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, b.turn, "", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	planner := claim()
	if _, err := planner.applyTool(ctx, "create_task", "调用方", "修改调用方并检查标准输入", "", 0, "code", nil); err != nil {
		t.Fatal(err)
	}
	finish(planner)
	worker := claim()
	taskID := worker.turn.TaskID
	currentCandidate := func() projectBotCandidate {
		t.Helper()
		c, err := loadProjectBotCandidate(ctx, s.db, a.ID, taskID)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	first := currentCandidate()
	if _, err := s.db.ExecContext(ctx, `insert into project_bot_candidate_files(candidate_id,path_key,path,contents,deleted,executable)
values(?,'math.cjs','math.cjs',?,0,0)`, first.ID, []byte(projectBotFixtureCode)); err != nil {
		t.Fatal(err)
	}
	report := func(b *projectBotBridge, text string) {
		t.Helper()
		if _, err := b.applyTool(ctx, "report", "", text, "", 0, "", nil); err != nil {
			t.Fatal(err)
		}
		finish(b)
	}
	recordReview := func(c projectBotCandidate, id string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at)
values(?,?,?,'{}',1,'passed',?,0,1,?,?)`, id, c.ID, c.Generation, id, id, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	report(worker, "标准输入已检查")
	reviewer := claim()
	recordReview(first, "original-review")
	if _, err := reviewer.applyTool(ctx, "update_task", "", "修改调用方并检查标准输入", taskID, 10, "", nil); err != nil {
		t.Fatal(err)
	}
	if unchanged := currentCandidate(); unchanged.Generation != first.Generation {
		t.Fatal("changing only the priority invalidated the existing review")
	}
	if _, err := reviewer.applyTool(ctx, "update_task", "", "同时核对空输入，保留已正确的代码", taskID, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finish(reviewer)
	worker = claim()
	if worker.turn.TaskID != taskID {
		t.Fatalf("wrong task after rework: %+v", worker.turn)
	}
	report(worker, "已核对空输入，现有代码无需再改")
	reviewer = claim()
	if _, err := reviewer.applyTool(ctx, "accept_task", "", "", taskID, 0, "", nil); err == nil {
		t.Fatal("accepted a result using an independent review from before the requirements changed")
	}
	current := currentCandidate()
	var contents string
	if err := s.db.QueryRowContext(ctx, `select contents from project_bot_candidate_files where candidate_id=? and path='math.cjs'`, current.ID).Scan(&contents); err != nil ||
		current.ID != first.ID || contents != projectBotFixtureCode {
		t.Fatalf("the new review lost the existing draft: candidate=%+v contents=%q err=%v", current, contents, err)
	}
	repeatFailure := func(id, duration string) {
		t.Helper()
		output := "退出码 1\nnot ok 1 - fixture\n  ---\n  duration_ms: " + duration +
			"\n  error: 'Assertion failed at " + filepath.Join(projectBotVerificationDirectory(id), "candidate", "check.js") +
			"'\n  ...\n# duration_ms " + duration
		if _, err := s.db.ExecContext(ctx, `insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,output)
values(?,?,?,'{"program":"node","args":["--test","--test-reporter=tap","check.js"]}',1,'failed',?,0,1,?,CURRENT_TIMESTAMP,?)`, id, current.ID, current.Generation, id, id, output); err != nil {
			t.Fatal(err)
		}
	}
	repeatFailure("first-rework", "12.1")
	if _, err := reviewer.applyTool(ctx, "update_task", "", "同时核对空输入，保留已正确的代码", taskID, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finish(reviewer)
	worker = claim()
	report(worker, "同一任务仍无变化")
	reviewer = claim()
	repeatFailure("second-rework", "29.3")
	if _, err := reviewer.applyTool(ctx, "update_task", "", "同时核对空输入，保留已正确的代码", taskID, 0, "", []string{}); err == nil {
		t.Fatal("an explicit empty dependency list bypassed identical rework deduplication")
	}
	recordReview(current, "fresh-review")
	if _, err := reviewer.applyTool(ctx, "accept_task", "", "", taskID, 0, "", nil); err != nil {
		t.Fatalf("fresh independent review did not allow adoption: %v", err)
	}
	var checkID string
	var previousReviews int
	if err := s.db.QueryRowContext(ctx, `select check_id,(select count(*) from project_bot_checks where id='original-review')
from project_bot_adoptions where assignment_id=? and version=1`, a.ID).Scan(&checkID, &previousReviews); err != nil || checkID != "fresh-review" || previousReviews != 1 {
		t.Fatalf("unexpected review history after adoption: accepted=%q old=%d err=%v", checkID, previousReviews, err)
	}
}

func TestProjectBotRequiresRequestedCargoTestForAdoption(t *testing.T) {
	ctx := context.Background()
	root, _ := projectBotGitFixture(t)
	s := projectBotTestServer(t, root)
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "验证快照", RequestID: "cargo-review"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim: %+v, %v", turn, err)
		}
		return &projectBotBridge{server: s, turn: turn}
	}
	finish := func(b *projectBotBridge) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, b.turn, "", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	plan := claim()
	args := []string{"test", "-p", "note-core", "--lib", "snapshot::"}
	if _, err := plan.applyProjectBotTool(ctx, "create_task", projectBotChatAction{Title: "备份", Text: "运行快照专项", Kind: "code", CargoTest: args}, false); err != nil {
		t.Fatal(err)
	}
	finish(plan)
	worker := claim()
	task := worker.turn.TaskID
	if worker.turn.CargoChecks != 1 {
		t.Fatal("the Cargo Worker did not receive the validation deadline")
	}
	if _, err := worker.applyTool(ctx, "report", "", "已保存草稿", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finish(worker)
	reviewer := claim()
	if reviewer.turn.CargoChecks != 1 {
		t.Fatal("the Cargo reviewer did not receive the validation deadline")
	}
	c, err := loadProjectBotCandidate(ctx, s.db, a.ID, task)
	if err != nil {
		t.Fatal(err)
	}
	check := func(id string, generation int64, code, output string, reviewer bool) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,output)
values(?,?,?,?,?,'passed',?,0,1,?,?,?)`, id, c.ID, generation, code, reviewer, id, id, time.Now().UTC(), output); err != nil {
			t.Fatal(err)
		}
	}
	accept := func() error {
		_, err := reviewer.applyTool(ctx, "accept_task", "", "", task, 0, "", nil)
		return err
	}
	const required = `{"program":"cargo","args":["test","-p","note-core","--lib","snapshot::"]}`
	const ran = "test result: ok. 1 passed; 0 failed; 0 ignored"
	check("worker-cargo", c.Generation, required, ran, false)
	check("static-review", c.Generation, `{"program":"python","args":["-c","assert True"]}`, "", true)
	if err := accept(); err == nil || !strings.Contains(err.Error(), "Cargo") {
		t.Fatalf("Worker and static checks should not allow adoption: %v", err)
	}
	check("old-cargo", c.Generation+1, required, ran, true)
	check("wrong-cargo", c.Generation, `{"program":"cargo","args":["test","--lib","other::"]}`, ran, true)
	if err := accept(); err == nil || !strings.Contains(err.Error(), "Cargo") {
		t.Fatalf("different test or generation should not allow adoption: %v", err)
	}
	check("required-cargo", c.Generation, required, ran, true)
	if err := accept(); err != nil {
		t.Fatal(err)
	}
}

func TestProjectBotCarriesCargoAndOtherDurableChecksAcrossTasks(t *testing.T) {
	ctx := context.Background()
	root, _ := projectBotGitFixture(t)
	s := projectBotTestServer(t, root)
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "修好快照再检查导出", RequestID: "cargo-regressions"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim: %+v, %v", turn, err)
		}
		return &projectBotBridge{server: s, turn: turn}
	}
	finish := func(b *projectBotBridge) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, b.turn, "", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	report := func(b *projectBotBridge) {
		t.Helper()
		if _, err := b.applyTool(ctx, "report", "", "草稿已保存", "", 0, "", nil); err != nil {
			t.Fatal(err)
		}
		finish(b)
	}
	plan := claim()
	if _, err := plan.applyTool(ctx, "create_task", "备份", "修复备份并执行 cargo test -p note-core --lib snapshot::", "", 10, "code", nil); err != nil {
		t.Fatal(err)
	}
	var requirement string
	if err := s.db.QueryRowContext(ctx, `select cargo_test from project_bot_tasks where assignment_id=? and title='备份'`, a.ID).Scan(&requirement); err != nil || requirement != `["test","-p","note-core","--lib","snapshot::"]` {
		t.Fatalf("Cargo requirement was not registered from the instruction: %q, %v", requirement, err)
	}
	// A task persisted before the fix has the same obligation even if its
	// structured field was never populated.
	if _, err := s.db.ExecContext(ctx, `update project_bot_tasks set cargo_test='' where assignment_id=? and title='备份'`, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := plan.applyTool(ctx, "create_task", "导出", "核对导出", "", 0, "code", nil); err != nil {
		t.Fatal(err)
	}
	finish(plan)
	worker := claim()
	task := worker.turn.TaskID
	if worker.turn.CargoChecks != 1 {
		t.Error("explicit Cargo command in the instructions did not receive the validation deadline")
	}
	report(worker)
	reviewer := claim()
	c, err := loadProjectBotCandidate(ctx, s.db, a.ID, task)
	if err != nil {
		t.Fatal(err)
	}
	const required = `{"program":"cargo","args":["test","-p","note-core","--lib","snapshot::"]}`
	const additionalCargo = `{"program":"cargo","args":["test","--lib","integration::"]}`
	const durableNode = `{"program":"node","args":["long-term.cjs"]}`
	const temporaryNode = `{"program":"node","args":["temporary.cjs"]}`
	check := func(id, batch, command, state string, step, steps int, durable bool) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,durable)
values(?,?,?,?,1,?,?,?,?,?,?,?)`, id, c.ID, c.Generation, command, state, batch, step, steps, id, time.Now().UTC(), durable); err != nil {
			t.Fatal(err)
		}
	}
	check("static", "static", temporaryNode, "passed", 0, 1, false)
	if _, err := reviewer.applyTool(ctx, "accept_task", "", "", task, 0, "", nil); err == nil || !strings.Contains(err.Error(), "Cargo") {
		t.Fatalf("static check substituted for the Cargo test requested in the task text: %v", err)
	}
	check("cargo", "combined", required, "passed", 0, 4, true)
	check("node", "combined", durableNode, "passed", 1, 4, true)
	check("temporary", "combined", temporaryNode, "passed", 2, 4, false)
	check("cargo-extra", "combined", additionalCargo, "passed", 3, 4, true)
	if _, err := reviewer.applyTool(ctx, "accept_task", "", "", task, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	// A later row saved against this candidate must never affect the accepted batch.
	check("after-adoption", "other", durableNode, "failed", 0, 1, true)
	finish(reviewer)
	second := claim()
	if second.turn.CargoChecks != 0 {
		t.Error("a Worker does not run inherited coordinator checks")
	}
	report(second)
	reviewer = claim()
	if reviewer.turn.CargoChecks != 2 || reviewer.turn.toolTimeout() <= 2*(3*projectBotCargoCheckTimeout+projectBotCheckTimeout("node")) {
		t.Error("reviewer must have time for a new check and inherited checks in both review passes")
	}
	commands, err := projectBotPriorChecks(ctx, s.db, reviewer.turn.Assignment.ID, second.turn.TaskID, []projectBotCheckCommand{{Program: "node", Args: []string{"new.cjs"}}})
	if err != nil || len(commands) != 4 || commands[1].Program != "cargo" || commands[2].Program != "cargo" || commands[3].Program != "node" || commands[3].Args[0] != "long-term.cjs" {
		t.Fatalf("the new review must inherit both durable checks only: %+v, %v", commands, err)
	}
}

func TestProjectBotWorkerRejectsMutationsAfterPredecessorReopened(t *testing.T) {
	root, revision := projectBotGitFixture(t)
	for _, action := range []string{"write", "report", "ask"} {
		t.Run(action, func(t *testing.T) {
			ctx := context.Background()
			s := projectBotTestServer(t, root)
			a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "先核对接口，再修改调用方", RequestID: "dependency"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.ExecContext(ctx, `update project_bot_assignments set revision=? where id=?`, revision, a.ID); err != nil {
				t.Fatal(err)
			}
			claim := func() projectBotTurn {
				t.Helper()
				turn, err := s.claimProjectBotTurn(ctx)
				if err != nil || turn.ID == "" {
					t.Fatalf("claim turn: %+v, %v", turn, err)
				}
				return turn
			}
			finish := func(turn projectBotTurn) {
				t.Helper()
				if err := s.finishProjectBotTurn(ctx, turn, "", true, nil); err != nil {
					t.Fatal(err)
				}
			}
			finish(claim())
			if _, err := s.db.ExecContext(ctx, `insert into project_bot_tasks(id,assignment_id,title,instruction,state,kind) values
('interface',?,'接口','核对接口','done','research'),('caller',?,'调用方','修改调用方','queued','code');
insert into project_bot_dependencies(task_id,precedent_id) values('caller','interface')`, a.ID, a.ID); err != nil {
				t.Fatal(err)
			}
			turn := claim()
			if turn.TaskID != "caller" || !turn.CodeTask {
				t.Fatalf("claim code worker: %+v", turn)
			}
			identity := supervisionProcessIdentity{PID: 101, Birth: "fixture-process", Container: turn.Container}
			if err := s.registerProjectBotProcess(ctx, turn, identity, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			worker := &projectBotBridge{server: s, turn: turn, project: Project{Path: root}, revision: revision}
			original := projectBotFile{Data: []byte(projectBotFixtureCode)}
			draft := projectBotFile{Data: []byte("exports.beta = () => 1;\n")}
			if _, err := worker.saveCodeFile(ctx, "math.cjs", original.hash(), string(draft.Data), false); err != nil {
				t.Fatal(err)
			}
			if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "重新核对接口", RequestID: "redo-interface"}); err != nil {
				t.Fatal(err)
			}
			chat := &projectBotBridge{server: s, turn: claim()}
			if _, err := chat.applyChatTool(ctx, "update_task", projectBotChatAction{MessageID: chat.turn.ChatThrough, TaskID: "interface", Text: "重新核对接口"}); err != nil {
				t.Fatal(err)
			}
			finish(chat.turn)
			if action == "write" {
				_, err = worker.saveCodeFile(ctx, "math.cjs", draft.hash(), "exports.beta = () => 2;\n", false)
			} else {
				_, err = worker.applyTool(ctx, action, "", "基于旧接口的输出", "", 0, "", nil)
			}
			if !errors.Is(err, errProjectBotDependenciesPending) {
				t.Fatalf("%s did not reject the reopened prerequisite: %v", action, err)
			}
			finish(turn)
			var state, report, contents string
			var questions int
			if err := s.db.QueryRowContext(ctx, `select t.state,t.report,f.contents,
(select count(*) from project_bot_questions q where q.task_id=t.id)
from project_bot_tasks t join project_bot_candidates c on c.task_id=t.id join project_bot_candidate_files f on f.candidate_id=c.id
where t.id='caller' and f.path='math.cjs'`).Scan(&state, &report, &contents, &questions); err != nil ||
				state != "queued" || report != "" || contents != string(draft.Data) || questions != 0 {
				t.Fatalf("state=%q report=%q draft=%q questions=%d err=%v", state, report, contents, questions, err)
			}
		})
	}
}

func TestProjectBotStopsReviewTaskAfterItsCheckExits(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "检查计算", RequestID: "review-stop"})
	if err != nil {
		t.Fatal(err)
	}
	planner, err := s.claimProjectBotTurn(ctx)
	if err != nil || planner.ID == "" {
		t.Fatalf("planner: %+v, %v", planner, err)
	}
	bridge := &projectBotBridge{server: s, turn: planner}
	if _, err := bridge.applyTool(ctx, "create_task", "计算", "检查结果", "", 0, "code", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, planner, "", true, nil); err != nil {
		t.Fatal(err)
	}
	worker, err := s.claimProjectBotTurn(ctx)
	if err != nil || worker.TaskID == "" {
		t.Fatalf("worker: %+v, %v", worker, err)
	}
	bridge.turn = worker
	if _, err := bridge.applyTool(ctx, "report", "", "候选已准备", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, worker, "", true, nil); err != nil {
		t.Fatal(err)
	}
	reviewer, err := s.claimProjectBotTurn(ctx)
	if err != nil || reviewer.ID == "" || reviewer.TaskID != "" || !reviewer.AllowWork {
		t.Fatalf("reviewer: %+v, %v", reviewer, err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at)
select 'active-check',id,generation,'{}',1,'running','batch',0,1,'fixture-container',? from project_bot_candidates where task_id=?`, time.Now().UTC(), worker.TaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "只停止计算任务", RequestID: "stop-review"}); err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("chat: %+v, %v", chat, err)
	}
	bridge.turn = chat
	if _, err := bridge.applyChatTool(ctx, "control_work", projectBotChatAction{MessageID: chat.ChatThrough, TaskID: worker.TaskID, Control: "stop"}); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := s.db.QueryRowContext(ctx, `select state from project_bot_tasks where id=?`, worker.TaskID).Scan(&state); err != nil || state != "cancelling" {
		t.Fatalf("task was marked stopped before its review check exited: state=%q err=%v", state, err)
	}
	if err := s.finishProjectBotCheck(ctx, "active-check", "unknown", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `select state from project_bot_tasks where id=?`, worker.TaskID).Scan(&state); err != nil || state != "cancelling" {
		t.Fatalf("unconfirmed exit changed task state: state=%q err=%v", state, err)
	}
	if err := s.finishProjectBotCheck(ctx, "active-check", "interrupted", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `select state from project_bot_tasks where id=?`, worker.TaskID).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("confirmed check exit did not finish the scoped stop: state=%q err=%v", state, err)
	}
	current, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil || current.State != "open" || current.active != reviewer.ID || current.chatActive != chat.ID {
		t.Fatalf("scoped stop changed unrelated work or the open conversation: %+v, %v", current, err)
	}
}

func TestProjectBotReviewDiagnosisAndAnswerKeepCandidate(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
		Mode: "chat", Text: "Review the change", RequestID: "review-progress",
	})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim chat: %+v %v", chat, err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into project_bot_tasks(id,assignment_id,title,instruction,kind,state) values
 ('review-task',?,'Change','Review the change','code','review'),
 ('research-task',?,'Research','Read the docs','research','queued')`, a.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into project_bot_candidates(id,assignment_id,task_id,parent,requirements,created_at)
 values('review-candidate',?,'review-task',0,0,CURRENT_TIMESTAMP)`, a.ID); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		id, outcome, output, restoredDiagnostic, duration, want string
	}{
		{"first-failure", "failed", "Assertion failed", "", "", "review"},
		{"new-diagnostic", "failed", "Test fixture missing", "", "", "review"},
		{"new-outcome", "passed", "Tests passed", "", "", "review"},
		{"first-restored-failure", "passed", "Tests passed in 2ms", "expected 10ms, got 20ms", "11.25", "review"},
		{"new-restored-failure", "passed", "Tests passed in 3ms", "expected 10ms, got 30ms", "12.5", "review"},
		{"same-restored-failure", "passed", "Tests passed in 4ms", "expected 10ms, got 30ms", "13.75", "review"},
		{"independent-check", "passed", "Tests passed in 5ms", "expected 10ms, got 30ms", "15.25", "waiting"},
	} {
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ReviewCheckAfter == nil {
			t.Fatalf("claim review: %+v %v", turn, err)
		}
		steps := 1
		if check.restoredDiagnostic != "" {
			steps = 2
		}
		if _, err := s.db.Exec(`insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,output)
 values(?,'review-candidate',0,'{"program":"node","args":["--test","check.js"]}',1,?,?,0,?,?,CURRENT_TIMESTAMP,?)`,
			check.id, check.outcome, check.id, steps, check.id, check.output); err != nil {
			t.Fatal(err)
		}
		if steps == 2 {
			id := check.id + "-restored"
			output := projectBotPreservedCheckNote + "✖ fixture (" + check.duration + "ms)\nℹ duration_ms " + check.duration +
				"\n" + check.restoredDiagnostic + "\n" + filepath.Join(projectBotVerificationDirectory(id), "candidate", "check.js")
			if _, err := s.db.Exec(`insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,output)
 values(?,'review-candidate',0,'{"program":"node","args":["--test","check.js"],"directory":"."}',1,'failed',?,1,2,?,CURRENT_TIMESTAMP,?)`, id, check.id, id, output); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.finishProjectBotTurn(ctx, turn, "Review report.", true, nil); err != nil {
			t.Fatal(err)
		}
		var state string
		if err := s.db.QueryRow("select state from project_bot_tasks where id='review-task'").Scan(&state); err != nil || state != check.want {
			t.Fatalf("%s: state=%q want %q err=%v", check.id, state, check.want, err)
		}
		var diagnoses int
		if err := s.db.QueryRow("select count(*) from project_bot_diagnostics where task_id='review-task'").Scan(&diagnoses); err != nil || (diagnoses > 0) != (check.id == "same-restored-failure" || check.id == "independent-check") {
			t.Fatalf("%s: diagnoses=%d err=%v", check.id, diagnoses, err)
		}
	}
	var question string
	if err := s.db.QueryRow("select id from project_bot_questions where assignment_id=? and task_id='review-task' and closed=0", a.ID).Scan(&question); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{
		Mode: "chat", Text: "请用草稿中的示例验证边界条件", RequestID: "answer-review",
	}); err != nil {
		t.Fatal(err)
	}
	chat, err = s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim reply: %+v %v", chat, err)
	}
	bridge := &projectBotBridge{server: s, turn: chat}
	if _, err := bridge.applyChatTool(ctx, "answer_question", projectBotChatAction{MessageID: chat.ChatThrough, QuestionID: question}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	review, err := s.claimProjectBotTurn(ctx)
	if err != nil || review.ReviewCheckAfter == nil {
		t.Fatalf("claim resumed review: %+v %v", review, err)
	}
	for _, message := range []struct{ id, text string }{
		{"new-instruction", "查一下进度，复核时请核对边界条件"},
		{"progress-only", "查一下进度"},
	} {
		if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{
			Mode: "chat", Text: message.text, RequestID: message.id,
		}); err != nil {
			t.Fatal(err)
		}
		chat, err = s.claimProjectBotTurn(ctx)
		if err != nil || !chat.chat() {
			t.Fatalf("claim %s: %+v %v", message.id, chat, err)
		}
		reply := "已收到要求。"
		if message.id == "progress-only" {
			var quiet bool
			reply, quiet, err = s.executeProjectBotTurn(ctx, chat)
			if err != nil || !quiet || reply == "" {
				t.Fatalf("local progress reply: %q %v %v", reply, quiet, err)
			}
		}
		if err := s.finishProjectBotTurn(ctx, chat, reply, true, nil); err != nil {
			t.Fatal(err)
		}
		if err := s.finishProjectBotTurn(ctx, review, "I will review the change.", true, nil); err != nil {
			t.Fatal(err)
		}
		if message.id == "new-instruction" {
			review, err = s.claimProjectBotTurn(ctx)
			if err != nil || review.ReviewCheckAfter == nil {
				t.Fatalf("a new instruction should allow another review: %+v %v", review, err)
			}
		}
	}
	if turn, err := s.claimProjectBotTurn(ctx); err != nil || turn.TaskID != "research-task" {
		t.Fatalf("paused review blocked independent work: %+v %v", turn, err)
	}
}

func TestProjectBotStopWaitsForRecoveredChecksWithoutTurn(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "检查计算", RequestID: "legacy-checks"})
	if err != nil {
		t.Fatal(err)
	}
	// Older versions could clear the Agent turn while an isolated check was
	// still being recovered. The check record is the remaining exit evidence.
	if _, err := s.db.ExecContext(ctx, `insert into project_bot_tasks(id,assignment_id,title,instruction,state,kind) values('old-task',?,'计算','检查结果','review','code')`, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into project_bot_candidates(id,assignment_id,task_id,parent,requirements,created_at) values('old-candidate',?,'old-task',0,0,?)`, a.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at) values
('old-check-1','old-candidate',0,'{}',1,'unknown','old-batch',0,2,'old-container-1',?),
('old-check-2','old-candidate',0,'{}',1,'running','old-batch',1,2,'old-container-2',?)`, time.Now().UTC(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "做到哪了？", RequestID: "progress-before-stop"}); err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim chat: %+v, %v", chat, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := loadProjectBotDetail(ctx, tx, a)
	tx.Rollback()
	if err != nil || !detail.Active || !detail.WorkActive || !detail.CheckExitPending {
		t.Fatalf("detail hid unconfirmed check exits: %+v, %v", detail, err)
	}
	if reply, quiet, err := s.executeProjectBotTurn(ctx, chat); err != nil || !quiet || !strings.Contains(reply, "正在确认验证进程是否退出") {
		t.Fatalf("progress did not explain the remaining checks: reply=%q, quiet=%v, err=%v", reply, quiet, err)
	}
	stopping, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "立即停止", RequestID: "stop-legacy-checks"})
	if err != nil || stopping.State != "stop_uncertain" {
		t.Fatalf("stop incorrectly ignored remaining check processes: %q, %v", stopping.State, err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, context.Canceled); err != nil {
		t.Fatal(err)
	}
	current, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil || current.State != "stop_uncertain" || current.chatActive != "" {
		t.Fatalf("chat exit incorrectly completed the stop: %+v, %v", current, err)
	}
	for _, id := range []string{"old-check-1", "old-check-2"} {
		if err := s.finishProjectBotCheck(ctx, id, "interrupted", nil); err != nil {
			t.Fatal(err)
		}
		current, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
		want := "stop_uncertain"
		if id == "old-check-2" {
			want = "stopped"
		}
		if err != nil || current.State != want {
			t.Fatalf("after %s exited: state=%q, want %q, err=%v", id, current.State, want, err)
		}
	}
	var taskState string
	if err := s.db.QueryRowContext(ctx, `select state from project_bot_tasks where id='old-task'`).Scan(&taskState); err != nil || taskState != "cancelled" {
		t.Fatalf("task not cancelled after confirmed exits: state=%q, err=%v", taskState, err)
	}
}
