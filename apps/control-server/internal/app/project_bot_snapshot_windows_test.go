package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectBotDirectorySnapshotDelivery(t *testing.T) {
	if _, err := exec.LookPath("node.exe"); err != nil {
		t.Skip("requires local Node")
	}
	ctx := context.Background()
	root := t.TempDir()
	const original = "exports.value = 0;\r\n"
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("计算 source.cjs", original)
	write("value-check.cjs", "const assert = require('node:assert/strict');\nassert.ok(require('node:fs').statSync('empty-dir').isDirectory());\nassert.equal(require('./计算 source.cjs').value, 7);\n")
	write("AGENTS.md", "保留原目录。\n")
	write("empty.txt", "")
	write("convert", "as a file\n")
	write(".env", "PRIVATE_TOKEN=never-copy\n")
	if err := os.Mkdir(filepath.Join(root, "empty-dir"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "Fixtures"), 0700); err != nil {
		t.Fatal(err)
	}
	s := projectBotTestServer(t, root)
	send := func(assignment, id, text string) projectBotAssignment {
		t.Helper()
		a, err := s.acceptProjectBotMessage(ctx, "bot-project", assignment, "", projectBotInput{Mode: "chat", Text: text, RequestID: id})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := send("", "first", "修改计算值并运行测试")
	claim := func() *projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim: %+v %v", turn, err)
		}
		project, err := s.getProjectByID(ctx, turn.Assignment.ProjectID)
		if err != nil {
			t.Fatal(err)
		}
		revision, err := s.prepareProjectBotBaseline(ctx, project, turn.Assignment, turn)
		if err != nil || !strings.HasPrefix(revision, projectBotFolderPrefix) {
			t.Fatalf("folder baseline: %s %v", revision, err)
		}
		turn.Assignment.Revision = revision
		return &projectBotBridge{server: s, turn: turn, project: project, revision: revision}
	}
	finish := func(b *projectBotBridge, output string) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, b.turn, output, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	chat := claim()
	paths, err := chat.listFiles(ctx, "")
	if err != nil || !strings.Contains(paths, "计算 source.cjs") || !strings.Contains(paths, "empty.txt") || strings.Contains(paths, ".env") {
		t.Fatalf("snapshot list: %s %v", paths, err)
	}
	if reply, err := chat.readFile(ctx, "计算 source.cjs", 0, ""); err != nil || !strings.Contains(reply, "exports.value = 0") {
		t.Fatalf("snapshot read: %s %v", reply, err)
	}
	if _, err := chat.applyChatTool(ctx, "create_task", projectBotChatAction{
		MessageID: chat.turn.ChatThrough, Title: "计算", Text: "把值设为 7 并运行检查", Kind: "code",
	}); err != nil {
		t.Fatal(err)
	}
	finish(chat, "已安排")
	worker := claim()
	if !worker.turn.CodeTask {
		t.Fatal("code task was not scheduled")
	}
	if _, err := worker.saveCodeFile(ctx, "notes/summary.txt", "missing", "draft\n", false); err != nil {
		t.Fatal(err)
	}
	before, err := loadProjectBotCandidate(ctx, s.db, a.ID, worker.turn.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"计算 source.cjs/child.txt", "fixtures/child.txt", "notes", "Notes/deep/another.txt", "notes/summary.txt/child.txt"} {
		t.Run(name, func(t *testing.T) {
			if _, err := worker.saveCodeFile(ctx, name, "missing", "should not be saved\n", false); err == nil {
				t.Fatalf("accepted incompatible destination %q", name)
			}
		})
	}
	if t.Failed() {
		return
	}
	after, err := loadProjectBotCandidate(ctx, s.db, a.ID, worker.turn.TaskID)
	if err != nil || before != after {
		t.Fatalf("rejected paths changed the candidate: before=%+v after=%+v err=%v", before, after, err)
	}
	if _, err := worker.saveCodeFile(ctx, "notes/deep/another.txt", "missing", "details\n", false); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.saveCodeFile(ctx, "Fixtures/child.txt", "missing", "fixture\n", false); err != nil {
		t.Fatal(err)
	}
	legacy := map[string]projectBotFile{"fixtures/legacy.txt": {Path: "fixtures/legacy.txt", Data: []byte("legacy\n")}}
	if err := worker.baseline().materialize(ctx, legacy, t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "工作副本目录大小写冲突") {
		t.Fatalf("legacy candidate: want directory casing conflict, got %v", err)
	}
	if _, err := worker.saveCodeFile(ctx, "convert", (projectBotFile{Data: []byte("as a file\n")}).hash(), "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.saveCodeFile(ctx, "convert/child.txt", "missing", "as a directory\n", false); err != nil {
		t.Fatal(err)
	}
	// A local edit after capture must not leak into the Worker or its checks.
	write("计算 source.cjs", "exports.value = 99;\r\n")
	send(a.ID, "drift", "检查目录变化")
	progress := claim()
	if !progress.turn.chat() || progress.revision != worker.revision {
		t.Fatalf("chat lost the fixed baseline: %+v", progress.turn)
	}
	answer, quiet, err := s.executeProjectBotTurn(ctx, progress.turn)
	if err != nil || !quiet || !strings.Contains(answer, "修改 1 个文件") {
		t.Fatalf("directory status while Worker is active: %q quiet=%v err=%v", answer, quiet, err)
	}
	finish(progress, answer)
	check := func(b *projectBotBridge, task, expected string) {
		t.Helper()
		result, err := b.verifyCandidate(ctx, task, projectBotCheckCommand{Program: "node", Args: []string{"value-check.cjs"}})
		if err != nil || !strings.Contains(result, " · "+expected) {
			t.Fatalf("verification %s: %q %v", expected, result, err)
		}
	}
	check(worker, "", "failed")
	if _, err := worker.saveCodeFile(ctx, "计算 source.cjs", (projectBotFile{Data: []byte(original)}).hash(), "exports.value = 7;\n", false); err != nil {
		t.Fatal(err)
	}
	check(worker, "", "passed")
	if _, err := worker.applyTool(ctx, "report", "", "计算值已修复，检查通过", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finish(worker, "")
	reviewer := claim()
	if _, err := reviewer.applyTool(ctx, "accept_task", "", "", worker.turn.TaskID, 0, "", nil); err == nil {
		t.Fatal("Worker receipt alone permitted delivery")
	}
	check(reviewer, worker.turn.TaskID, "passed")
	if _, err := reviewer.applyTool(ctx, "accept_task", "", "", worker.turn.TaskID, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finish(reviewer, "已复核")
	config := s.config
	s.Close()
	s, err = New(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		out := httptest.NewRecorder()
		s.routes().ServeHTTP(out, httptest.NewRequest(http.MethodGet, "/api/projects/bot-project/bots"+path, nil))
		if out.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, out.Code, out.Body)
		}
		return out
	}
	var list struct{ Source string }
	if err := json.Unmarshal(get("/").Body.Bytes(), &list); err != nil || list.Source != "folder" {
		t.Fatalf("project type after restart: %+v %v", list, err)
	}
	endpoint := "/assignments/" + a.ID
	var patch struct{ Patch string }
	if err := json.Unmarshal(get(endpoint+"/changes?version=1").Body.Bytes(), &patch); err != nil ||
		!strings.Contains(patch.Patch, "-exports.value = 0;\r\n+exports.value = 7;\r\n") {
		t.Fatalf("patch: %+v %v", patch, err)
	}
	if bin, err := exec.LookPath("git.exe"); err == nil {
		checkRoot := t.TempDir()
		if err := os.WriteFile(filepath.Join(checkRoot, "计算 source.cjs"), []byte(original), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(checkRoot, "convert"), []byte("as a file\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, bin, "apply", "--check", "-")
		cmd.Dir, cmd.Stdin = checkRoot, strings.NewReader(patch.Patch)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("plain-folder patch could not be applied: %v %s", err, output)
		}
	}
	archive := get(endpoint + "/workspace?version=1").Body.Bytes()
	zipFiles, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	contents := map[string]string{}
	for _, item := range zipFiles.File {
		input, err := item.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(input)
		input.Close()
		if err != nil {
			t.Fatal(err)
		}
		contents[item.Name] = string(data)
	}
	if _, leaked := contents[".env"]; leaked || contents["计算 source.cjs"] != "exports.value = 7;\r\n" {
		t.Fatalf("export did not retain the verified version: %+v", contents)
	}
	if _, ok := contents["empty-dir/"]; !ok {
		t.Fatal("the ZIP lost an empty directory from the snapshot")
	}
	for name, want := range map[string]string{"notes/summary.txt": "draft\n", "notes/deep/another.txt": "details\n", "Fixtures/child.txt": "fixture\n", "convert/child.txt": "as a directory\n"} {
		if contents[name] != want {
			t.Fatalf("ZIP entry %s: got %q, want %q", name, contents[name], want)
		}
	}
	if source, err := os.ReadFile(filepath.Join(root, "计算 source.cjs")); err != nil || string(source) != "exports.value = 99;\r\n" {
		t.Fatalf("source was changed by Bot: %q %v", source, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); !os.IsNotExist(err) {
		t.Fatalf("ordinary directory acquired Git metadata: %v", err)
	}
	fresh := send(a.ID, "fresh", "从当前目录开启新对话")
	send(fresh.ID, "use-fresh", "检查新目录内容")
	newChat := claim()
	if newChat.turn.Assignment.ID != fresh.ID || newChat.revision == chat.revision {
		t.Fatal("new conversation reused the old snapshot")
	}
	if result, err := newChat.readFile(ctx, "计算 source.cjs", 0, ""); err != nil || !strings.Contains(result, "exports.value = 99") {
		t.Fatalf("new snapshot did not use the current directory: %q %v", result, err)
	}
	if stopping := send(fresh.ID, "stop-fresh", "立即停止"); stopping.State != "stopping" {
		t.Fatalf("active snapshot conversation did not stop: %+v", stopping)
	}
	finish(newChat, "此回复应随停止取消")
	if stopped, err := loadProjectBotAssignment(ctx, s.db, fresh.ProjectID, fresh.ID); err != nil || stopped.State != "stopped" {
		t.Fatalf("snapshot conversation did not settle after stop: %+v %v", stopped, err)
	}
	send(a.ID, "followup-on-snapshot", "核对已经交付的计算结果")
	followup := claim()
	if _, err := followup.applyChatTool(ctx, "create_task", projectBotChatAction{
		MessageID: followup.turn.ChatThrough, Title: "复查计算", Text: "读取并核对已交付的计算结果", Kind: "research",
	}); err != nil {
		t.Fatal(err)
	}
	finish(followup, "已安排复查")
	if err := os.Rename(root, filepath.Join(t.TempDir(), "moved-source")); err != nil {
		t.Fatal(err)
	}
	get(endpoint + "/changes?version=1")
	get(endpoint + "/workspace?version=1")
	send(a.ID, "check-moved-source", "检查目录变化")
	drift := claim()
	answer, quiet, runErr := s.executeProjectBotTurn(ctx, drift.turn)
	if err := s.finishProjectBotTurn(ctx, drift.turn, answer, quiet, runErr); err != nil {
		t.Fatal(err)
	}
	current, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil || current.chatNeedsRetry || current.chatCursor != drift.turn.ChatThrough || !strings.Contains(answer, "已保留固定快照") {
		t.Fatalf("an unavailable live folder blocked the chat queue: %+v reply=%q runErr=%v err=%v", current, answer, runErr, err)
	}
	research := claim()
	if research.turn.TaskID == "" || research.turn.chat() {
		t.Fatalf("waiting work did not resume on the fixed snapshot: %+v", research.turn)
	}
	if file, err := research.readFile(ctx, "计算 source.cjs", 0, ""); err != nil || !strings.Contains(file, "exports.value = 7") {
		t.Fatalf("waiting work lost the verified file: %q %v", file, err)
	}
	finish(research, "")
}

func TestProjectBotOrdinaryFolderWithRepositoryLikeNames(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "HEAD"), []byte("project heading\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "objects"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, kind, err := projectBotSource(root); err != nil || kind != "folder" {
		t.Fatalf("ordinary project with HEAD and objects was misclassified: %q %v", kind, err)
	}
	git, err := exec.LookPath("git.exe")
	if err != nil {
		t.Skip("requires Git for the bare-repository comparison")
	}
	bare := t.TempDir()
	cmd := exec.Command(git, "init", "--bare", "-q")
	cmd.Dir = bare
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create bare fixture: %v %s", err, output)
	}
	if _, kind, err := projectBotSource(bare); err == nil || kind != "" || !strings.Contains(err.Error(), "裸仓库") {
		t.Fatalf("bare repository was accepted: %q %v", kind, err)
	}
}

func TestProjectBotFolderPatchRoundTrip(t *testing.T) {
	git, err := exec.LookPath("git.exe")
	if err != nil {
		t.Skip("requires Git to validate exported patch compatibility")
	}
	dir := t.TempDir()
	var patch strings.Builder
	for _, change := range []struct {
		name, before, after string
		added, deleted      bool
	}{
		{"加入空文件.txt", "", "", true, false},
		{"delete empty.txt", "", "", false, true},
		{"remove.txt", "old", "", false, true},
		{"insert.txt", "a\nb\nc\nd\ne\nf\ng\nh", "a\nb\nc\nd\nextra\ne\nf\ng\nh", false, false},
		{"new.txt", "", "new\r\n", true, false},
	} {
		if !change.added {
			if err := os.WriteFile(filepath.Join(dir, change.name), []byte(change.before), 0600); err != nil {
				t.Fatal(err)
			}
		}
		writeProjectBotFolderDiff(&patch, projectBotFile{Path: change.name, Data: []byte(change.before), Deleted: change.added},
			projectBotFile{Path: change.name, Data: []byte(change.after), Deleted: change.deleted})
	}
	cmd := exec.Command(git, "apply", "--check", "-")
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(patch.String())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply --check: %v %s\n%s", err, output, patch.String())
	}
}
