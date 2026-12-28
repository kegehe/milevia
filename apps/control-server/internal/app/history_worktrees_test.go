package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func createHistoryWorkspace(t *testing.T, s *Server, id string) ConversationWorkspace {
	t.Helper()
	var w ConversationWorkspace
	path := "/api/conversations/" + id + "/workspaces"
	if code := requestWorkspaceJSON(t, s, http.MethodPost, path, &w); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	if code := requestWorkspaceJSON(t, s, http.MethodPost, path+"/"+w.ID+"/activate", nil); code != http.StatusOK {
		t.Fatalf("activate: %d", code)
	}
	return w
}

func deleteHistoryRequest(t *testing.T, s *Server, path string, code int, reason string) {
	t.Helper()
	response := httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, path, nil))
	body := response.Body.String()
	if response.Code != code || !strings.Contains(body, reason) || strings.Contains(body, "当前操作与进行中的操作冲突") {
		t.Fatalf("delete %s: %d %s", path, response.Code, body)
	}
}

func TestHistoryWorktreesPreflightAndRetry(t *testing.T) {
	s, p, id, repo := setupWorkspaceTestProject(t, true)
	first := createHistoryWorkspace(t, s, id)
	second := createHistoryWorkspace(t, s, id)
	file := filepath.Join(second.Path, "unsaved.txt")
	if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	path := "/api/projects/" + p + "/conversations"
	deleteHistoryRequest(t, s, path, 409, "未提交改动")
	if _, err := os.Stat(first.Path); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "keep" {
		t.Fatalf("lost file: %v", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	deleteHistoryRequest(t, s, path, 200, `"deleted":1`)
	for _, w := range []ConversationWorkspace{first, second} {
		if _, err := os.Stat(w.Path); !os.IsNotExist(err) {
			t.Fatalf("workspace remains: %v", err)
		}
		if err := exec.Command("git", "-C", repo, "show-ref", "--verify", "refs/heads/"+w.Branch).Run(); err == nil {
			t.Fatal("branch remains")
		}
	}
}

func TestHistoryWorktreesProtectLocalData(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{{"hidden", "跳过改动检查"}, {"locked", "已锁定"}, {"unmerged", "尚未合并"}, {"ignored", "忽略"}, {"queued", "pending-run"}, {"detached", "切换分支"}, {"running", "正在测试"}} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, id, repo := setupWorkspaceTestProject(t, true)
			w := createHistoryWorkspace(t, s, id)
			switch tc.name {
			case "hidden":
				runGitForTest(t, w.Path, "update-index", "--assume-unchanged", "README.md")
				if err := os.WriteFile(filepath.Join(w.Path, "README.md"), []byte("local edits"), 0600); err != nil {
					t.Fatal(err)
				}
			case "locked":
				runGitForTest(t, repo, "worktree", "lock", w.Path)
				t.Cleanup(func() { runGitForTest(t, repo, "worktree", "unlock", w.Path) })
			case "unmerged":
				// Create a child with the same tree so status stays clean.
				oid, err := exec.Command("git", "-C", repo, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "fixture").Output()
				if err != nil {
					t.Fatal(err)
				}
				runGitForTest(t, w.Path, "update-ref", "HEAD", strings.TrimSpace(string(oid)))
			case "ignored":
				if err := os.WriteFile(filepath.Join(repo, ".git", "info", "exclude"), []byte(".env\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(w.Path, ".env"), []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			case "queued":
				if _, err := s.db.Exec(`insert into runs(id,conversation_id,workspace_id,status,created_at) values('pending-run',?,?,'queued',?)`, id, w.ID, time.Now()); err != nil {
					t.Fatal(err)
				}
			case "detached":
				runGitForTest(t, w.Path, "switch", "--detach")
			case "running":
				if _, err := s.db.Exec(`update conversations set status='running',title='正在测试' where id=?`, id); err != nil {
					t.Fatal(err)
				}
			}
			deleteHistoryRequest(t, s, "/api/conversations/"+id, 409, tc.reason)
			if _, err := os.Stat(w.Path); err != nil {
				t.Fatal(err)
			}
			var active string
			if err := s.db.QueryRow(`select active_workspace_id from conversations where id=?`, id).Scan(&active); err != nil || active != w.ID {
				t.Fatalf("lost binding: %s %v", active, err)
			}
		})
	}
}

func TestHistoryWorktreesSharedReference(t *testing.T) {
	s, p, id, repo := setupWorkspaceTestProject(t, true)
	w := createHistoryWorkspace(t, s, id)
	if _, err := s.db.Exec(`insert into conversations(id,project_id,claude_session_id,status,active_workspace_id,is_current,created_at) values ('alias',?,'alias-session','idle','alias-w',0,?)`, p, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into conversation_workspaces(id,conversation_id,generation,mode,path,branch,created_at) values ('alias-w','alias',1,'isolated_worktree',?,?,?)`, w.Path, w.Branch, time.Now()); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/conversations/"+id, nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("shared workspace delete: %d %s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(w.Path); err != nil {
		t.Fatalf("shared workspace was removed: %v", err)
	}
	if _, err := s.db.Exec(`update conversation_workspaces set state='archived' where id='alias-w'`); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(repo, ".git", "refs", "heads", filepath.FromSlash(w.Branch)+".lock")
	if err := os.WriteFile(lock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(lock) })
	deleteHistoryRequest(t, s, "/api/conversations/"+id, 409, "")
	resolved, err := s.resolveRequestWorkspace(t.Context(), p, id)
	if err != nil || resolved.Workspace.Mode != "project_shared" || resolved.Workspace.Path != repo {
		t.Fatalf("no usable fallback: %+v %v", resolved, err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	deleteHistoryRequest(t, s, "/api/conversations/"+id, 204, "")
	if err := exec.Command("git", "-C", repo, "show-ref", "--verify", "refs/heads/"+w.Branch).Run(); err == nil {
		t.Fatal("retry left an orphan branch")
	}
	if _, err := os.Stat(w.Path); !os.IsNotExist(err) {
		t.Fatalf("workspace remains: %v", err)
	}
	deleteHistoryRequest(t, s, "/api/conversations/alias", 204, "")
}
func TestHistoryWorktreesCascadeFailureKeepsConversationUsable(t *testing.T) {
	s, _, id, _ := setupWorkspaceTestProject(t, true)
	w := createHistoryWorkspace(t, s, id)
	if _, err := s.db.Exec(`create trigger fail_history before delete on conversations begin select raise(abort,'test failure'); end`); err != nil {
		t.Fatal(err)
	}
	path := "/api/conversations/" + id
	deleteHistoryRequest(t, s, path, 500, "")
	var active, state string
	if err := s.db.QueryRow(`select c.active_workspace_id,w.state from conversations c join conversation_workspaces w on w.conversation_id=c.id where w.id=?`, w.ID).Scan(&active, &state); err != nil || active != "project-shared:"+id || state != "archived" {
		t.Fatalf("invalid recovery: %q %q %v", active, state, err)
	}
	if _, err := s.db.Exec(`drop trigger fail_history`); err != nil {
		t.Fatal(err)
	}
	deleteHistoryRequest(t, s, path, 204, "")
}

func TestHistoryWorktreesFailedCreation(t *testing.T) {
	s, p, id, repo := setupWorkspaceTestProject(t, true)
	// A file where the worktree parent should be makes MkdirAll fail.
	parent := filepath.Dir(conversationWorktreePath(repo, p, id, 2))
	if err := os.MkdirAll(filepath.Dir(parent), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parent, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if code := requestWorkspaceJSON(t, s, http.MethodPost, "/api/conversations/"+id+"/workspaces", nil); code != 409 {
		t.Fatalf("creation reported %d", code)
	}
	var state string
	if err := s.db.QueryRow(`select state from conversation_workspaces where conversation_id=? and generation=2`, id).Scan(&state); err != nil || state != "failed" {
		t.Fatalf("creation state %q: %v", state, err)
	}
	if data, err := os.ReadFile(parent); err != nil || string(data) != "preserve" {
		t.Fatal("unexpected change to parent file")
	}
	if err := os.Remove(parent); err != nil {
		t.Fatal(err)
	}
	deleteHistoryRequest(t, s, "/api/conversations/"+id, 204, "")
}

func TestHistoryWorktreesRejectsBusyAndDatabaseFailure(t *testing.T) {
	s, p, id, _ := setupWorkspaceTestProject(t, true)
	w := createHistoryWorkspace(t, s, id)
	release, ok := s.acquireWorkspace("path:"+filepath.Clean(w.Path), "test-busy")
	if !ok {
		t.Fatal("failed to acquire test lease")
	}
	path := "/api/projects/" + p + "/conversations"
	deleteHistoryRequest(t, s, path, 409, "正被占用")
	release()
	if _, err := s.db.Exec(`create trigger block_change before update on conversation_workspaces when new.state='removing' begin select raise(abort,'test failure'); end`); err != nil {
		t.Fatal(err)
	}
	deleteHistoryRequest(t, s, path, 500, "保存工作区状态失败")
	if _, err := os.Stat(w.Path); err != nil {
		t.Fatalf("removed before durable fallback: %v", err)
	}
	resolved, err := s.resolveRequestWorkspace(t.Context(), p, id)
	if err != nil || resolved.Workspace.ID != w.ID {
		t.Fatalf("lost original workspace: %v", err)
	}
	if _, err := s.db.Exec(`drop trigger block_change`); err != nil {
		t.Fatal(err)
	}
	deleteHistoryRequest(t, s, path, 200, `"deleted":1`)
}
