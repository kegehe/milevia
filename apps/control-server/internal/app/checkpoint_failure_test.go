package app

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func seedCheckpointRewindFailureTest(t *testing.T, s *Server, snapshot string, codex bool) string {
	t.Helper()
	root := seedCheckpointConversation(t, s)
	base := time.Now().UTC().Add(-time.Minute)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into conversation_checkpoints (id,conversation_id,agent_id,native_session_id,snapshot_path,status,created_at)
		values ('failure-node','checkpoint-conversation','claude-code','checkpoint-session',?,'active',?)`, snapshot, base)
	exec(`insert into runs (id,conversation_id,agent_run_id,status,created_at)
		values ('later-run','checkpoint-conversation','checkpoint-session','completed',?)`, base.Add(time.Second))
	exec(`insert into messages (id,conversation_id,run_id,role,content,created_at)
		values ('later-message','checkpoint-conversation','later-run','user','later turn',?)`, base.Add(time.Second))
	if codex {
		s.config.CodexPath = filepath.Join(root, "missing-codex")
		exec(`update conversations set agent_id='codex',agent_initialized=1 where id='checkpoint-conversation'`)
		exec(`update conversation_checkpoints set agent_id='codex' where id='failure-node'`)
		exec(`insert into events (id,conversation_id,run_id,type,payload,created_at)
			values ('later-turn','checkpoint-conversation','later-run','turn.started','{"turn_id":"later"}',?)`, base.Add(time.Second))
	}
	return root
}

func checkpointFailureRewind(t *testing.T, s *Server, mode string, want int) string {
	t.Helper()
	reply := httptest.NewRecorder()
	s.routes().ServeHTTP(reply, httptest.NewRequest(http.MethodPost, "/api/conversations/checkpoint-conversation/rewind",
		strings.NewReader(string(mustJSON(map[string]string{"checkpointId": "failure-node", "mode": mode})))))
	if reply.Code != want {
		t.Fatalf("rewind status=%d want=%d body=%s", reply.Code, want, reply.Body.String())
	}
	return reply.Body.String()
}

func assertCheckpointFailureHistory(t *testing.T, s *Server, rewound bool) {
	t.Helper()
	var session string
	var rebuild, hidden bool
	err := s.db.QueryRow(`select c.agent_session_id,c.pending_context_rebuild,m.checkpoint_hidden from conversations c
		join messages m on m.conversation_id=c.id where m.id='later-message'`).Scan(&session, &rebuild, &hidden)
	if err != nil || rebuild != rewound || hidden != rewound || (session != "checkpoint-session") != rewound {
		t.Fatalf("rewound=%v, session=%q rebuild=%v hidden=%v err=%v", rewound, session, rebuild, hidden, err)
	}
}

func TestCheckpointRewindChecksMissingSnapshotBeforeNativeRevert(t *testing.T) {
	s := newTestServer(t)
	seedCheckpointRewindFailureTest(t, s, filepath.Join(t.TempDir(), "missing"), true)
	body := checkpointFailureRewind(t, s, "conversation_and_code", http.StatusConflict)
	if !strings.Contains(body, "代码快照已不可用") {
		t.Fatalf("the missing snapshot should be reported before calling Codex: %s", body)
	}
	assertCheckpointFailureHistory(t, s, false)
}

func TestCheckpointRewindChecksGitSnapshotBeforeConversationCommit(t *testing.T) {
	s := newTestServer(t)
	seedCheckpointRewindFailureTest(t, s, t.TempDir(), false)
	if _, err := s.db.Exec(`update conversation_checkpoints set snapshot_ref='missing-tree' where id='failure-node'`); err != nil {
		t.Fatal(err)
	}
	body := checkpointFailureRewind(t, s, "conversation_and_code", http.StatusConflict)
	if !strings.Contains(body, "代码快照已不可用") {
		t.Fatalf("invalid Git snapshot was not reported: %s", body)
	}
	assertCheckpointFailureHistory(t, s, false)
}

func TestCheckpointRewindDatabaseFailureLeavesFilesAndSessionUnchanged(t *testing.T) {
	for _, failure := range []struct{ name, schema, trigger string }{
		{name: "update", trigger: `select raise(abort,'forced write failure');`},
		{name: "commit", schema: `create table rewind_test_parent (id integer primary key);
			create table rewind_test_child (id integer references rewind_test_parent(id) deferrable initially deferred);`,
			trigger: `insert into rewind_test_child values (1);`},
	} {
		t.Run(failure.name, func(t *testing.T) {
			s := newTestServer(t)
			snapshot := t.TempDir()
			root := seedCheckpointRewindFailureTest(t, s, snapshot, false)
			file := filepath.Join(root, "tracked.txt")
			writeCheckpointFile(t, file, "current")
			writeCheckpointFile(t, filepath.Join(snapshot, "tracked.txt"), "old")
			if _, err := s.db.Exec(failure.schema + `create trigger fail_rewind before update of checkpoint_hidden_after on conversations
				begin ` + failure.trigger + ` end;`); err != nil {
				t.Fatal(err)
			}
			checkpointFailureRewind(t, s, "conversation_and_code", http.StatusInternalServerError)
			if got := readCheckpointFile(t, file); got != "current" {
				t.Fatalf("files changed despite failed database transaction: %q", got)
			}
			assertCheckpointFailureHistory(t, s, false)
		})
	}
}

func TestCheckpointRewindReportsFileFailureAfterConversationCommit(t *testing.T) {
	s := newTestServer(t)
	snapshot := t.TempDir()
	root := seedCheckpointRewindFailureTest(t, s, snapshot, false)
	writeCheckpointFile(t, filepath.Join(snapshot, "a.txt"), "old")
	writeCheckpointFile(t, filepath.Join(snapshot, "z", "inside.txt"), "old")
	writeCheckpointFile(t, filepath.Join(root, "a.txt"), "current")
	writeCheckpointFile(t, filepath.Join(root, "z"), "blocks directory creation")
	body := checkpointFailureRewind(t, s, "conversation_and_code", http.StatusConflict)
	var reply struct{ Code, Error string }
	if err := json.Unmarshal([]byte(body), &reply); err != nil || reply.Code != "checkpoint_code_restore_incomplete" || !strings.Contains(reply.Error, "对话已回退") {
		t.Fatalf("partial rewind was not reported: %s, err=%v", body, err)
	}
	if got := readCheckpointFile(t, filepath.Join(root, "a.txt")); got != "old" {
		t.Fatalf("test did not reach a partial file write: %q", got)
	}
	assertCheckpointFailureHistory(t, s, true)
	if err := os.Rename(filepath.Join(root, "z"), filepath.Join(root, "z.local")); err != nil {
		t.Fatal(err)
	}
	checkpointFailureRewind(t, s, "code", http.StatusOK)
	if got := readCheckpointFile(t, filepath.Join(root, "z", "inside.txt")); got != "old" {
		t.Fatalf("code-only retry did not complete the file restore: %q", got)
	}
	assertCheckpointFailureHistory(t, s, true)
}

func TestCheckpointRewindKeepsRebuildWhenNativeRevertFails(t *testing.T) {
	s := newTestServer(t)
	seedCheckpointRewindFailureTest(t, s, "", true)
	checkpointFailureRewind(t, s, "conversation", http.StatusOK)
	assertCheckpointFailureHistory(t, s, true)
}

func TestCheckpointRewindWithRemovedWorkspaceStillAllowsConversation(t *testing.T) {
	s := newTestServer(t)
	snapshot := t.TempDir()
	root := seedCheckpointRewindFailureTest(t, s, snapshot, false)
	workspace := filepath.Join(root, "isolated")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	writeCheckpointFile(t, filepath.Join(snapshot, "tracked.txt"), "snapshot")
	writeCheckpointFile(t, filepath.Join(root, "tracked.txt"), "project")
	if _, err := s.db.Exec(`update conversation_checkpoints set workspace_path=? where id='failure-node'`, workspace); err != nil {
		t.Fatal(err)
	}
	assertAvailability := func(want bool) {
		t.Helper()
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/conversations/checkpoint-conversation/checkpoints", nil))
		var reply struct{ Checkpoints []conversationCheckpoint }
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != http.StatusOK ||
			len(reply.Checkpoints) != 1 || reply.Checkpoints[0].HasSnapshot != want {
			t.Fatalf("list status=%d body=%s want availability=%v err=%v", w.Code, w.Body.String(), want, err)
		}
	}
	assertAvailability(true)
	if err := os.Remove(workspace); err != nil {
		t.Fatal(err)
	}
	assertAvailability(false)
	for _, mode := range []string{"conversation_and_code", "code"} {
		body := checkpointFailureRewind(t, s, mode, http.StatusConflict)
		var reply struct{ Code string }
		if err := json.Unmarshal([]byte(body), &reply); err != nil || reply.Code != "checkpoint_workspace_unavailable" {
			t.Fatalf("mode=%s body=%s err=%v", mode, body, err)
		}
	}
	assertCheckpointFailureHistory(t, s, false)
	checkpointFailureRewind(t, s, "conversation", http.StatusOK)
	assertCheckpointFailureHistory(t, s, true)
	if got := readCheckpointFile(t, filepath.Join(root, "tracked.txt")); got != "project" {
		t.Fatalf("rewind with removed workspace changed the project root: %q", got)
	}
}

func TestCheckpointRewindRejectsIgnoredDirectoryConflictBeforeChangingHistory(t *testing.T) {
	s := newTestServer(t)
	root := seedCheckpointRewindFailureTest(t, s, "", false)
	s.config.DataDir = t.TempDir()
	cache := filepath.Join(root, "cache")
	writeCheckpointFile(t, cache, "file in the snapshot")
	dir, ref, _, err := s.createWorkspaceSnapshot(t.Context(), "checkpoint-project", root, s.localRunnerID(), "checkpoint-conversation")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`update conversation_checkpoints set snapshot_path=?,snapshot_ref=? where id='failure-node'`, dir, ref); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	writeCheckpointFile(t, filepath.Join(root, ".gitignore"), "cache/\n")
	protected := filepath.Join(cache, "artifact.txt")
	writeCheckpointFile(t, protected, "ignored content")
	body := checkpointFailureRewind(t, s, "conversation_and_code", http.StatusConflict)
	if !strings.Contains(body, "与当前被忽略的文件冲突") {
		t.Fatalf("expected an ignored path conflict: %s", body)
	}
	assertCheckpointFailureHistory(t, s, false)
	if got := readCheckpointFile(t, protected); got != "ignored content" {
		t.Fatalf("ignored file changed: %q", got)
	}
}

func TestCheckpointRewindRejectsConvertedOverlayDirectoryConflict(t *testing.T) {
	s := newTestServer(t)
	s.config.DataDir = t.TempDir()
	legacy := filepath.Join(s.checkpointStorageRoot(), "checkpoints", "checkpoint-conversation", "legacy-copy")
	writeCheckpointFile(t, filepath.Join(legacy, "cache"), "original file")
	writeCheckpointFile(t, filepath.Join(legacy, "source.txt"), "old source")
	root := seedCheckpointRewindFailureTest(t, s, legacy, false)
	if err := s.convertLegacyCheckpointSnapshot(t.Context(), "checkpoint-conversation", []string{"failure-node"}, legacy); err != nil {
		t.Fatal(err)
	}
	writeCheckpointFile(t, filepath.Join(root, ".gitignore"), "cache/\n")
	writeCheckpointFile(t, filepath.Join(root, "source.txt"), "current source")
	protected := filepath.Join(root, "cache", "extra.txt")
	writeCheckpointFile(t, protected, "new ignored data")
	for _, mode := range []string{"conversation_and_code", "code"} {
		body := checkpointFailureRewind(t, s, mode, http.StatusConflict)
		var reply struct{ Error string }
		if err := json.Unmarshal([]byte(body), &reply); err != nil ||
			!strings.HasPrefix(reply.Error, "工作区路径 ") || !strings.Contains(reply.Error, "「只恢复对话」") {
			t.Fatalf("mode=%s body=%s err=%v", mode, body, err)
		}
		assertCheckpointFailureHistory(t, s, false)
	}
	checkpointFailureRewind(t, s, "conversation", http.StatusOK)
	assertCheckpointFailureHistory(t, s, true)
	if got := readCheckpointFile(t, protected); got != "new ignored data" {
		t.Fatalf("new directory data changed: %q", got)
	}
	if got := readCheckpointFile(t, filepath.Join(root, "source.txt")); got != "current source" {
		t.Fatalf("dialogue-only rewind changed code: %q", got)
	}
}

func TestCheckpointRewindReusesNativeThreadAfterConfirmation(t *testing.T) {
	s := newTestServer(t)
	seedCheckpointRewindFailureTest(t, s, "", true)
	useCheckpointRewindHelper(t, s)
	checkpointFailureRewind(t, s, "conversation", http.StatusOK)
	var session string
	var initialized, rebuild, hidden bool
	err := s.db.QueryRow(`select c.agent_session_id,c.agent_initialized,c.pending_context_rebuild,m.checkpoint_hidden from conversations c
		join messages m on m.conversation_id=c.id where m.id='later-message'`).Scan(&session, &initialized, &rebuild, &hidden)
	if err != nil || session != "checkpoint-session" || !initialized || rebuild || !hidden {
		t.Fatalf("session=%q initialized=%v rebuild=%v hidden=%v err=%v", session, initialized, rebuild, hidden, err)
	}
}

func useCheckpointRewindHelper(t *testing.T, s *Server) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MILEVIA_REWIND_TEST_HELPER", executable)
	binary := filepath.Join(t.TempDir(), "codex")
	script := "#!/bin/sh\nexec \"$MILEVIA_REWIND_TEST_HELPER\" -test.run=^TestCheckpointRewindHelperProcess$\n"
	if runtime.GOOS == "windows" {
		binary += ".cmd"
		script = "@echo off\r\n\"%MILEVIA_REWIND_TEST_HELPER%\" -test.run=TestCheckpointRewindHelperProcess -- %*\r\n"
	}
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s.config.CodexPath = binary
}

func TestCheckpointRewindDoesNotBlockMessagesInAnotherProject(t *testing.T) {
	s := newTestServer(t)
	s.runner = &stubRunner{ready: true}
	seedCheckpointRewindFailureTest(t, s, "", true)
	useCheckpointRewindHelper(t, s)
	gate := filepath.Join(t.TempDir(), "resume")
	t.Setenv("MILEVIA_REWIND_TEST_PAUSE", gate)
	now := time.Now().UTC()
	if _, err := s.db.Exec(`insert into projects(id,name,path,runner,git_branch,claude_ready,created_at)
		values ('other-project','other',?,?,'main',1,?)`, t.TempDir(), s.localRunnerID(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into conversations(id,project_id,claude_session_id,agent_id,status,is_current,created_at,last_activity_at)
		values ('other-conversation','other-project','other-session','claude-code','idle',1,?,?),
		       ('same-workspace','checkpoint-project','same-session','claude-code','idle',0,?,?)`, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	rewindDone := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/conversations/checkpoint-conversation/rewind",
			strings.NewReader(`{"checkpointId":"failure-node","mode":"conversation"}`)))
		rewindDone <- w.Code
	}()
	defer func() {
		writeCheckpointFile(t, gate, "resume")
		select {
		case status := <-rewindDone:
			if status != http.StatusOK {
				t.Errorf("rewind status=%d", status)
			}
		case <-time.After(25 * time.Second):
			t.Error("rewind did not finish")
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(gate + ".started"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("rewind did not reach the paused native operation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	send := func(id string, want int) {
		t.Helper()
		result := make(chan int, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		go func() {
			_, _, _, status, _ := s.startMessage(ctx, id, "send during rewind", "", nil)
			result <- status
		}()
		select {
		case status := <-result:
			if status != want {
				t.Fatalf("send to %s status=%d, want=%d", id, status, want)
			}
		case <-ctx.Done():
			t.Fatalf("send to %s blocked behind rewind", id)
		}
	}
	send("other-conversation", http.StatusAccepted)
	send("checkpoint-conversation", http.StatusConflict)
	send("same-workspace", http.StatusConflict)
	for _, action := range []struct{ method, path string }{
		{http.MethodPost, "/api/conversations/checkpoint-conversation/clear"},
		{http.MethodDelete, "/api/conversations/checkpoint-conversation"},
		{http.MethodDelete, "/api/projects/checkpoint-project"},
	} {
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest(action.method, action.path, nil))
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "回退在进行") {
			t.Fatalf("%s %s status=%d body=%s", action.method, action.path, w.Code, w.Body.String())
		}
	}
}

func TestCheckpointCodeRestoreReservesOnlyOverlappingWorkspace(t *testing.T) {
	s := newTestServer(t)
	snapshot := t.TempDir()
	root := seedCheckpointRewindFailureTest(t, s, snapshot, false)
	project := Project{ID: "checkpoint-project", Path: root, Runner: s.localRunnerID()}
	file := filepath.Join(root, "tracked.txt")
	writeCheckpointFile(t, file, "current")
	writeCheckpointFile(t, filepath.Join(snapshot, "tracked.txt"), "old")
	restore, err := s.prepareCheckpointCodeRestore(t.Context(), checkpointRestoreRequest{ProjectID: project.ID, ProjectPath: root, Runner: project.Runner, SnapshotDir: snapshot})
	if err != nil {
		t.Fatal(err)
	}
	defer restore.release()
	if release, ok := s.acquireWorkspace(project.ID, "fs:test"); ok {
		release()
		t.Fatal("project-scoped file write admitted during rewind")
	}
	for _, path := range []string{root, filepath.Join(root, "child")} {
		release, err := s.beginWorkspaceOperationAtPath(project, path, "terminal")
		if err == nil {
			release()
			t.Fatalf("overlapping workspace admitted during rewind: %s", path)
		}
	}
	other, err := s.beginWorkspaceOperationAtPath(project, t.TempDir(), "terminal")
	if err != nil {
		t.Fatalf("unrelated workspace was blocked: %v", err)
	}
	other()
	if err := restore.apply(); err != nil {
		t.Fatal(err)
	}
	if got := readCheckpointFile(t, file); got != "old" {
		t.Fatalf("restore did not apply the snapshot: %q", got)
	}
	restore.release()
	release, err := s.beginWorkspaceOperationAtPath(project, root, "terminal")
	if err != nil {
		t.Fatalf("workspace reservation leaked: %v", err)
	}
	release()
}

func TestCheckpointRewindHelperProcess(t *testing.T) {
	if os.Getenv("MILEVIA_REWIND_TEST_HELPER") == "" {
		return
	}
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		var call struct {
			ID     int
			Method string
			Params map[string]json.RawMessage
		}
		if err := json.Unmarshal(input.Bytes(), &call); err != nil {
			t.Fatal(err)
		}
		if call.Method != "thread/revert" {
			continue
		}
		if call.ID != 2 || string(call.Params["threadId"]) != `"checkpoint-session"` || string(call.Params["beforeTurnId"]) != `"later"` {
			t.Fatalf("unexpected native revert request: %s", input.Bytes())
		}
		if gate := os.Getenv("MILEVIA_REWIND_TEST_PAUSE"); gate != "" {
			writeCheckpointFile(t, gate+".started", "ready")
			for {
				if _, err := os.Stat(gate); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		fmt.Fprintln(os.Stdout, `{"id":2,"result":{}}`)
		return
	}
	t.Fatalf("missing native revert request: %v", input.Err())
}
