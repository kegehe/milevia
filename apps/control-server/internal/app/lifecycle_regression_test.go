package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type removalProbe struct {
	dirty, unmerged, detached bool
	commands                  []string
}

func (p *removalProbe) runGit(_ context.Context, _ string, args ...string) ([]byte, error) {
	p.commands = append(p.commands, strings.Join(args, " "))
	switch args[0] {
	case "symbolic-ref":
		if p.detached {
			return nil, errors.New("detached")
		}
		return []byte("refs/heads/side"), nil
	case "for-each-ref":
		return []byte("refs/heads/side"), nil
	case "status":
		if p.dirty {
			return []byte("?? draft.txt"), nil
		}
	case "merge-base":
		if p.unmerged {
			return nil, errors.New("unmerged")
		}
	}
	return nil, nil
}

func TestWorktreeRemovalRequiresCleanMergedBranch(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir()
	for _, probe := range []*removalProbe{{dirty: true}, {unmerged: true}, {detached: true}} {
		if _, err := planWorktreeRemoval(ctx, probe, "main", path, "side"); err == nil {
			t.Fatalf("unsafe removal allowed: %v", probe)
		}
	}
	probe := &removalProbe{}
	plan, err := planWorktreeRemoval(ctx, probe, "main", path, "side")
	if err != nil {
		t.Fatal(err)
	}
	probe.commands = nil
	if err := plan.remove(ctx, probe, "main"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(probe.commands, "\n") != "worktree remove "+path+"\nbranch -d side" {
		t.Fatal(probe.commands)
	}
	if _, err := planWorktreeRemoval(ctx, &removalProbe{unmerged: true}, "main", filepath.Join(path, "gone"), "side"); err == nil {
		t.Fatal("missing worktree must not allow deleting an unmerged branch")
	}
}

func TestProjectDeleteRollbackRecreatesRunner(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	id := "review-local"
	root := t.TempDir()
	_, err := s.db.Exec("insert into projects(id,name,path,runner,git_branch,claude_ready,created_at)values(?,?,?,?,?,?,?)", id, "review", root, s.localRunnerID(), "main", false, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.projectRunManagerForExistingProject(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec("CREATE TRIGGER review_fail BEFORE DELETE ON projects BEGIN SELECT RAISE(ABORT,'test rollback'); END;")
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, httptest.NewRequest("DELETE", "/api/projects/"+id, nil))
	current, err := s.projectRunManagerForExistingProject(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != 500 || old == current || current.(*projectRunner).retired {
		t.Errorf("rollback left the existing project's runner unusable")
	}
}

func TestMCPCombinedPatchRollsBackBindings(t *testing.T) {
	s := newTestServer(t)
	id := "review-mcp"
	_, err := s.db.Exec("insert into projects(id,name,path,runner,git_branch,claude_ready,created_at)values(?,?,?,?,?,?,?)", id, "review", t.TempDir(), s.localRunnerID(), "main", false, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	serverID := insertTestMCPServer(t, s, "service", mcpScopeGlobal, "", mcpTransportStdio, "echo", nil, []string{"windows"}, []string{"claude-code"})
	_, err = s.db.Exec("CREATE TRIGGER review_fail BEFORE INSERT ON mcp_project_settings BEGIN SELECT RAISE(ABORT,'test rollback'); END;")
	if err != nil {
		t.Fatal(err)
	}
	req := map[string]any{"bindings": []any{map[string]any{"serverId": serverID, "enabled": false}}, "allowMcpJson": true}
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, httptest.NewRequest("PATCH", "/api/projects/"+id+"/mcp", jsonBody(t, req)))
	disabled, err := s.disabledMCPServerIDs(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != 500 || disabled[serverID] {
		t.Errorf("partial commit despite failed PATCH")
	}
}

func TestQuotaReservationUsesRefilledBalance(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	now := time.Now().UTC()
	profile := createCLIManagedProfile(t, s, "claude-code", "demo")
	var group string
	if err := s.db.QueryRow("select quota_group_id from credential_quota_groups where profile_id=?", profile.ID).Scan(&group); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		if _, err := s.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("insert into projects(id,name,path,runner,git_branch,claude_ready,created_at)values('p','review',?,?,'main',1,?)", t.TempDir(), s.localRunnerID(), now)
	exec("insert into conversations(id,project_id,claude_session_id,status,is_current,created_at)values('c','p','s','idle',1,?)", now)
	exec("insert into runs(id,conversation_id,status,created_at)values('r','c','running',?)", now)
	exec("update quota_groups set rpm_limit=2,tpm_limit=60 where id=?", group)
	exec("update quota_group_state set rpm_tokens=0,tpm_tokens=0,last_refilled_at=? where quota_group_id=?", now.Add(-2*time.Minute), group)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = s.reserveProfileQuotaTx(ctx, tx, "r", profile.CurrentRevisionID); err != nil {
		t.Fatal(err)
	}
	var rpm, tpm float64
	if err = tx.QueryRow("select rpm_tokens,tpm_tokens from quota_group_state where quota_group_id=?", group).Scan(&rpm, &tpm); err != nil {
		t.Fatal(err)
	}
	if rpm != 1 || tpm != 59 {
		t.Errorf("got rpm=%v and tpm=%v, want 1 and 59", rpm, tpm)
	}
}

func TestSSHReconnectDropsOldRunManagers(t *testing.T) {
	s := newTestServer(t)
	c := seedSSHConnectionForTest(t, s, "connected")
	id := "ssh-" + c.ID
	ctx := context.Background()
	original := &sshClient{}
	s.runnerRegistry.register(id, &sshRunner{client: original, rootPath: c.RootPath}, RunnerMeta{ID: id})
	manager := newSSHProjectRunner("remote", original, c.RootPath, nil)
	manager.status = RunStatusRunning
	idle := newSSHProjectRunner("other", original, c.RootPath, nil)
	s.runManagersMu.Lock()
	s.runManagers["remote"] = manager
	s.runManagers["other"] = idle
	s.runManagersMu.Unlock()
	s.sshPrepare = func(context.Context, SSHConnection) (*sshRunner, RunnerMeta, error) {
		return &sshRunner{client: &sshClient{}, rootPath: c.RootPath}, RunnerMeta{ID: id}, nil
	}
	if err := s.tryConnectAndRegister(ctx, c); !errors.Is(err, errSSHProjectProcessActive) || original.closed || manager.retired || idle.retired {
		t.Fatal("reconnect must preserve the running project")
	}
	manager.mu.Lock()
	manager.status = RunStatusStopped
	manager.mu.Unlock()
	if _, err := s.db.Exec(`create trigger reject_ssh_replace before update on ssh_connections begin select raise(abort, 'test rollback'); end`); err != nil {
		t.Fatal(err)
	}
	if err := s.tryConnectAndRegister(ctx, c); err == nil || original.closed || manager.retired || idle.retired {
		t.Fatal("failed connection write must preserve old client and run managers")
	}
	if _, err := s.db.Exec(`drop trigger reject_ssh_replace`); err != nil {
		t.Fatal(err)
	}
	if err := s.tryConnectAndRegister(ctx, c); err != nil {
		t.Fatal(err)
	}
	s.runManagersMu.Lock()
	cached := s.runManagers["remote"]
	s.runManagersMu.Unlock()
	if cached != nil || !original.closed || !manager.retired || !idle.retired {
		t.Error("cached manager retains closed client after reconnect")
	}
}

func TestWorkspaceSwitchRejectsStaleRelayMutationsAndHistoryDeletion(t *testing.T) {
	s := newTestServer(t)
	id := "review-fs"
	a, b := t.TempDir(), t.TempDir()
	for _, p := range []string{a, b} {
		if err := os.WriteFile(filepath.Join(p, "draft.txt"), []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	_, err := s.db.Exec("insert into projects(id,name,path,runner,git_branch,claude_ready,created_at)values(?,?,?,?,?,?,?)", id, "review", a, s.localRunnerID(), "main", false, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec("insert into conversations (id,project_id,claude_session_id,status,permission_mode,is_current,created_at,active_workspace_id) values ('c',?,'s','idle','approval_required',1,?,'w1')", id, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec("insert into conversation_workspaces (id,conversation_id,generation,mode,path,branch,state,created_at) values ('w1','c',1,'project_shared',?,'main','ready',?),('w2','c',2,'isolated_worktree',?,'feature','ready',?)", a, now, b, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec("update conversations set active_workspace_id='w2' where id='c'")
	if err != nil {
		t.Fatal(err)
	}
	tree := s.remoteOperations()["fs.tree"]
	target, _, _, err := relayTarget(tree, id, "c", json.RawMessage(`{"workspaceOnly":"true"}`))
	if err != nil {
		t.Fatal(err)
	}
	lookup := httptest.NewRecorder()
	s.routes().ServeHTTP(lookup, httptest.NewRequest(tree.Method, target, nil))
	var workspace struct {
		ID      string      `json:"workspaceId"`
		Entries []FileEntry `json:"entries"`
	}
	if lookup.Code != 200 || json.Unmarshal(lookup.Body.Bytes(), &workspace) != nil || workspace.ID != "w2" || len(workspace.Entries) != 0 {
		t.Fatalf("workspace lookup returned the wrong scope: %d %s", lookup.Code, lookup.Body.String())
	}

	for _, op := range []string{"fs.remove", "fs.mkdir", "fs.rename", "fs.write"} {
		operation := s.remoteOperations()[op]
		if _, _, _, err := relayTarget(operation, id, "c", json.RawMessage(`{"path":"draft.txt"}`)); err == nil {
			t.Fatalf("%s accepted a conversation mutation without a workspace", op)
		}
		target, body, _, err := relayTarget(operation, id, "c", json.RawMessage(`{"workspaceId":"w1","path":"draft.txt"}`))
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest(operation.Method, target, strings.NewReader(string(body))))
		if w.Code != 409 {
			t.Fatalf("%s status %d, %s", target, w.Code, w.Body.String())
		}
	}
	for _, target := range []string{"/api/conversations/c", "/api/projects/" + id + "/conversations"} {
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest("DELETE", target, nil))
		if w.Code != 409 || !strings.Contains(w.Body.String(), "隔离工作区") {
			t.Fatalf("history delete %s status %d, %s", target, w.Code, w.Body.String())
		}
	}
	for _, dir := range []string{a, b} {
		if data, err := os.ReadFile(filepath.Join(dir, "draft.txt")); err != nil || string(data) != "original" {
			t.Fatal("file changed", dir, err)
		}
	}
}

func TestDeleteHistoryAllowsArchivedAliasButKeepsWorkspaceOwner(t *testing.T) {
	s := newTestServer(t)
	const projectID = "p"
	projectPath := t.TempDir()
	path := conversationWorktreePath(projectPath, projectID, "owner", 2)
	now := time.Now().UTC()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into projects(id,name,path,runner,git_branch,claude_ready,created_at) values ('p','project',?,?,'main',1,?)`, projectPath, s.localRunnerID(), now)
	for _, id := range []string{"owner", "linked", "archived-alias"} {
		exec(`insert into conversations(id,project_id,claude_session_id,status,is_current,created_at) values (?,'p',?,'idle',0,?)`, id, id, now)
		state := "archived"
		if id == "linked" {
			state = "ready"
		}
		exec(`insert into conversation_workspaces(id,conversation_id,generation,mode,path,state,created_at) values (?,?,2,'isolated_worktree',?,?,?)`, id+"-workspace", id, path, state, now)
	}
	for id, expected := range map[string]int{"owner": 409, "archived-alias": 204} {
		response := httptest.NewRecorder()
		s.routes().ServeHTTP(response, httptest.NewRequest("DELETE", "/api/conversations/"+id, nil))
		if response.Code != expected {
			t.Fatalf("delete %s: got %d want %d (%s)", id, response.Code, expected, response.Body.String())
		}
	}
	ok, err := s.workspacePathIsExpectedForProject(t.Context(), Project{ID: projectID, Path: projectPath}, ConversationWorkspace{Path: path})
	if err != nil || !ok {
		t.Fatalf("live directory lost its owner after deleting an alias: %v", err)
	}
}
