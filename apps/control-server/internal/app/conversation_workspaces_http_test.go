package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupWorkspaceTestProject(t *testing.T, gitRepo bool) (*Server, string, string, string) {
	t.Helper()
	server := newTestServer(t)
	now := time.Now().UTC()
	repo := t.TempDir()
	if gitRepo {
		for _, args := range [][]string{
			{"init", "-b", "main", repo},
			{"-C", repo, "config", "user.email", "test@example.com"},
			{"-C", repo, "config", "user.name", "Milevia Test"},
		} {
			if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v (%s)", args, err, output)
			}
		}
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("workspace list test\n"), 0600); err != nil {
			t.Fatalf("write repository file: %v", err)
		}
		for _, args := range [][]string{
			{"-C", repo, "add", "README.md"},
			{"-C", repo, "commit", "-m", "initial"},
		} {
			if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v (%s)", args, err, output)
			}
		}
	}
	const projectID = "workspace-list-project"
	const conversationID = "workspace-list-conversation"
	branch := "非 Git 目录"
	if gitRepo {
		branch = "main"
	}
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,?,?,1,?)`, projectID, projectID, repo, server.localRunnerID(), branch, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,is_current,created_at) values (?,?,?,'idle','approval_required',1,?)`, conversationID, projectID, "workspace-list-session", now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	sharedID := "project-shared:" + conversationID
	if _, err := server.db.Exec(`insert into conversation_workspaces (id,conversation_id,generation,mode,path,branch,state,created_at) values (?,?,1,'project_shared',?,?,'ready',?)`, sharedID, conversationID, repo, branch, now); err != nil {
		t.Fatalf("insert shared workspace: %v", err)
	}
	if _, err := server.db.Exec(`update conversations set active_workspace_id=? where id=?`, sharedID, conversationID); err != nil {
		t.Fatalf("bind shared workspace: %v", err)
	}
	if gitRepo {
		t.Cleanup(func() { _ = server.removeProjectConversationWorktrees(context.Background(), projectID) })
	}
	return server, projectID, conversationID, repo
}

func requestWorkspaceJSON(t *testing.T, server *Server, method, path string, target any) int {
	t.Helper()
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(method, path, nil))
	if target != nil {
		if err := json.NewDecoder(response.Body).Decode(target); err != nil {
			t.Fatalf("decode %s %s: %v (body=%s)", method, path, err, response.Body.String())
		}
	}
	return response.Code
}

func TestListConversationWorkspacesCapabilitiesAndRemoval(t *testing.T) {
	// 非 Git 项目：列表返回权威创建能力，而不是让前端点按钮后才 409。
	server, _, conversationID, _ := setupWorkspaceTestProject(t, false)
	var blocked ConversationWorkspaceList
	if status := requestWorkspaceJSON(t, server, http.MethodGet, "/api/conversations/"+conversationID+"/workspaces", &blocked); status != http.StatusOK {
		t.Fatalf("list non-git workspaces status=%d", status)
	}
	if blocked.Capabilities.CanCreateIsolated {
		t.Fatal("non-git project must not advertise isolated worktree creation")
	}
	if !strings.Contains(blocked.Capabilities.CreateReason, "Git 仓库") {
		t.Fatalf("non-git create reason=%q", blocked.Capabilities.CreateReason)
	}

	// Git 项目：能创建；切走的旧工作区在干净且分支已合并时标记可移除，弄脏后给出原因。
	server, _, conversationID, _ = setupWorkspaceTestProject(t, true)
	var initial ConversationWorkspaceList
	if status := requestWorkspaceJSON(t, server, http.MethodGet, "/api/conversations/"+conversationID+"/workspaces", &initial); status != http.StatusOK {
		t.Fatalf("list git workspaces status=%d", status)
	}
	if !initial.Capabilities.CanCreateIsolated {
		t.Fatalf("git project should be create-capable: %+v", initial.Capabilities)
	}
	var first ConversationWorkspace
	if status := requestWorkspaceJSON(t, server, http.MethodPost, "/api/conversations/"+conversationID+"/workspaces", &first); status != http.StatusCreated {
		t.Fatalf("create first workspace status=%d", status)
	}
	if status := requestWorkspaceJSON(t, server, http.MethodPost, "/api/conversations/"+conversationID+"/workspaces/"+first.ID+"/activate", nil); status != http.StatusOK {
		t.Fatalf("activate first workspace status=%d", status)
	}
	var afterFirst ConversationWorkspaceList
	requestWorkspaceJSON(t, server, http.MethodGet, "/api/conversations/"+conversationID+"/workspaces", &afterFirst)
	for _, item := range afterFirst.Items {
		if item.ID == first.ID && item.CanRemove {
			t.Fatal("active workspace must not be marked removable")
		}
	}

	var second ConversationWorkspace
	if status := requestWorkspaceJSON(t, server, http.MethodPost, "/api/conversations/"+conversationID+"/workspaces", &second); status != http.StatusCreated {
		t.Fatalf("create second workspace status=%d", status)
	}
	if status := requestWorkspaceJSON(t, server, http.MethodPost, "/api/conversations/"+conversationID+"/workspaces/"+second.ID+"/activate", nil); status != http.StatusOK {
		t.Fatalf("activate second workspace status=%d", status)
	}
	var afterSecond ConversationWorkspaceList
	requestWorkspaceJSON(t, server, http.MethodGet, "/api/conversations/"+conversationID+"/workspaces", &afterSecond)
	var firstStatus ConversationWorkspace
	for _, item := range afterSecond.Items {
		if item.ID == first.ID {
			firstStatus = item
		}
	}
	if !firstStatus.CanRemove || firstStatus.RemoveReason != "" {
		t.Fatalf("clean idle merged worktree should be removable: %+v", firstStatus)
	}
	if firstStatus.Branch != conversationWorktreeBranch(conversationID, first.Generation) {
		t.Fatalf("workspace branch=%q", firstStatus.Branch)
	}

	if err := os.WriteFile(filepath.Join(first.Path, "README.md"), []byte("dirty\n"), 0644); err != nil {
		t.Fatalf("dirty first workspace: %v", err)
	}
	var dirtyList ConversationWorkspaceList
	requestWorkspaceJSON(t, server, http.MethodGet, "/api/conversations/"+conversationID+"/workspaces", &dirtyList)
	for _, item := range dirtyList.Items {
		if item.ID != first.ID {
			continue
		}
		if item.CanRemove || !strings.Contains(item.RemoveReason, "未提交改动") {
			t.Fatalf("dirty worktree should explain blocked removal: %+v", item)
		}
	}

	if _, err := server.db.Exec(`update conversations set import_source_path='/tmp/native.jsonl' where id=?`, conversationID); err != nil {
		t.Fatalf("mark imported conversation: %v", err)
	}
	var importedList ConversationWorkspaceList
	requestWorkspaceJSON(t, server, http.MethodGet, "/api/conversations/"+conversationID+"/workspaces", &importedList)
	if importedList.Capabilities.CanCreateIsolated || !strings.Contains(importedList.Capabilities.CreateReason, "导入") {
		t.Fatalf("imported conversation capability=%+v", importedList.Capabilities)
	}
}
