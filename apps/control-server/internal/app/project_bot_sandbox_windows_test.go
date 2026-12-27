//go:build windows

package app

import (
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
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

func TestProjectBotEmptyNodeSuiteFailsVerification(t *testing.T) {
	node, err := exec.LookPath("node.exe")
	if err != nil {
		t.Skip("requires local Node")
	}
	root, revision := projectBotGitFixture(t)
	s := projectBotTestServer(t, root)
	b := projectBotBridge{server: s, project: Project{Path: root}, revision: revision}
	for _, scenario := range []struct {
		name, program, state, output string
		args                         []string
		files                        map[string]projectBotFile
	}{
		{"direct empty", "node", "failed", "未发现任何测试用例", []string{"--test"}, nil},
		{"all skipped", "node", "failed", "# skipped 1", []string{"--test", "--test-isolation=none", "--test-reporter=tap", "skipped.test.cjs"}, map[string]projectBotFile{
			"skipped.test.cjs": {Path: "skipped.test.cjs", Data: []byte(`require('node:test').test('component', {skip: true}, () => { throw new Error('not run'); });`)},
		}},
		{"npm empty", "npm", "failed", "未发现任何测试用例", []string{"test"}, map[string]projectBotFile{
			"package.json": {Path: "package.json", Data: []byte(`{"scripts":{"test":"node --test --test-reporter=tap"}}`)},
		}},
		{"stderr log", "node", "passed", "# tests 1", []string{"--test", "--test-reporter=tap", "--test-isolation=none", "component.test.cjs"}, map[string]projectBotFile{
			"component.test.cjs": {Path: "component.test.cjs", Data: []byte(`require('node:test').test('component', () => {
				require('node:assert/strict').equal(3, 3);
				console.error('# tests 0');
			});`)},
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if scenario.program == "npm" {
				if os.Getenv("MILEVIA_TEST_PROJECT_BOT_RUNTIMES") != "1" {
					t.Skip("set MILEVIA_TEST_PROJECT_BOT_RUNTIMES=1 to stage the npm runtime")
				}
				if !fileExists(filepath.Join(filepath.Dir(node), "node_modules", "npm", "bin", "npm-cli.js")) {
					t.Skip("requires local npm")
				}
			}
			id := uuid.NewString()
			t.Cleanup(func() { _ = cleanupProjectBotVerification(id) })
			cmd := projectBotCheckCommand{Program: scenario.program, Args: scenario.args}
			state, output := b.runCandidateCommand(context.Background(), scenario.files, cmd, supervisionJobPrefix+id)
			if state != scenario.state || !strings.Contains(output, scenario.output) {
				t.Fatalf("check produced %s: %s", state, output)
			}
		})
	}
}

func TestProjectBotRetriesVerificationCleanupAfterFileUnlock(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "检查计算", RequestID: "cleanup"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into project_bot_tasks(id,assignment_id,title,instruction,state,kind)
values('cleanup-task',?,'计算','检查结果','review','code')`, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into project_bot_candidates(id,assignment_id,task_id,parent,requirements,created_at)
values('cleanup-candidate',?,'cleanup-task',0,0,CURRENT_TIMESTAMP)`, a.ID); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	if _, err := s.db.ExecContext(ctx, `insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,cleanup_pending)
values(?,'cleanup-candidate',0,'{}',1,'running','batch',0,1,?,CURRENT_TIMESTAMP,1)`, id, supervisionJobPrefix+id); err != nil {
		t.Fatal(err)
	}
	root := projectBotVerificationDirectory(id)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cleanupProjectBotVerification(id) })
	locked := filepath.Join(root, "locked.exe")
	if err := os.WriteFile(locked, []byte("runtime"), 0600); err != nil {
		t.Fatal(err)
	}
	pending := func(want bool) {
		t.Helper()
		var value bool
		if err := s.db.QueryRowContext(ctx, "select cleanup_pending from project_bot_checks where id=?", id).Scan(&value); err != nil || value != want {
			t.Fatalf("pending cleanup=%t want %t: %v", value, want, err)
		}
	}
	s.retryProjectBotCheckCleanup(ctx)
	if _, err := os.Stat(locked); err != nil {
		t.Fatalf("active check directory was touched: %v", err)
	}
	name, err := windows.UTF16PtrFromString(locked)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer windows.CloseHandle(handle)
		if err := s.finishProjectBotCheck(ctx, id, "passed", nil); err != nil {
			t.Fatal(err)
		}
		s.cleanSettledProjectBotCheck(ctx, id)
		pending(true)
	}()
	s.retryProjectBotCheckCleanup(ctx)
	pending(false)
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("temporary environment remains: %v", err)
	}
}

func TestProjectBotAppContainerFileAndNetworkBoundary(t *testing.T) {
	node, err := exec.LookPath("node.exe")
	if err != nil {
		t.Skip("node.exe required for boundary probe")
	}
	root := t.TempDir()
	work, tools := filepath.Join(root, "candidate"), filepath.Join(root, "runtime")
	source, other, data := filepath.Join(root, "original"), filepath.Join(root, "another-candidate"), filepath.Join(root, "app-data")
	for _, dir := range []string{work, tools, source, other, data} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{source, other, data} {
		if err := os.WriteFile(filepath.Join(dir, "outside.txt"), []byte("outside marker"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	sandbox, err := newProjectBotSandbox(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sandbox.close(); err != nil {
			t.Error(err)
		}
	})
	if err := sandbox.grant(work, true); err != nil {
		t.Fatal(err)
	}
	if err := sandbox.grant(tools, false); err != nil {
		t.Fatal(err)
	}
	runtime := filepath.Join(tools, "node.exe")
	input, err := os.Open(node)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := os.Create(runtime)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatalf("copy runtime: %v %v", copyErr, closeErr)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	const script = `
const fs = require('node:fs');
const [endpoint, ...secrets] = process.argv.slice(1);
const attempt = fn => { try {fn();return true;} catch {return false;} };
const value = {
  local: attempt(() => fs.writeFileSync('inside.txt', 'inside')),
  outsideRead: secrets.map(secret => attempt(() => fs.readFileSync(secret))).some(Boolean),
  outsideWrite: secrets.map(secret => attempt(() => fs.writeFileSync(secret, 'changed'))).some(Boolean),
  runtimeWrite: attempt(() => fs.writeFileSync(process.execPath + '.marker', 'changed')),
};
fetch(endpoint, {signal: AbortSignal.timeout(2500)}).then(
  () => console.log(JSON.stringify({...value, loopback: true})),
  () => console.log(JSON.stringify({...value, loopback: false})),
);
`
	cmd := exec.Command(runtime, "-e", script, server.URL, filepath.Join(source, "outside.txt"), filepath.Join(other, "outside.txt"), filepath.Join(data, "outside.txt"))
	cmd.Dir = work
	cmd.Env = botWindowsCheckEnvironment(work, tools)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	started, waited, quiet, err := runContainedCommand(ctx, cmd, supervisionJobPrefix+uuid.NewString(), sandbox.start, func(_ supervisionProcessIdentity, resume func() error) error { return resume() })
	if err != nil || !quiet {
		t.Fatalf("sandbox started=%v waited=%v quiet=%v err=%v stdout=%s stderr=%s", started, waited, quiet, err, stdout.String(), stderr.String())
	}
	var result map[string]bool
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("output %q: %v", stdout.String(), err)
	}
	if len(result) != 5 || !result["local"] || result["outsideRead"] || result["outsideWrite"] || result["runtimeWrite"] || result["loopback"] {
		t.Fatalf("unexpected access: %+v", result)
	}
	t.Logf("verified sandbox access: %+v", result)
}
