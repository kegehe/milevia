package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGitStashManagement(t *testing.T) {
	for _, action := range []string{"pop", "drop", "clear", "branch"} {
		t.Run(action, func(t *testing.T) {
			server := newTestServer(t)
			repo := newTempGitRepository(t)
			writeGitTestFile(t, repo, "readme.txt", "initial\n")
			runGitForTest(t, repo, "add", ".")
			runGitForTest(t, repo, "commit", "-m", "initial")
			seedGitProjectForTest(t, server, "git-project", repo)
			base := strings.TrimSpace(gitOutputForTest(t, repo, "rev-parse", "HEAD"))
			writeGitTestFile(t, repo, "readme.txt", "stashed\n")
			runGitForTest(t, repo, "add", ".")
			writeGitTestFile(t, repo, "new.txt", "untracked stash\n")
			postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusAccepted)
			selected := getGitStashesForTest(t, server, "git-project")[0]
			writeGitTestFile(t, repo, "second.txt", "second\n")
			postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusAccepted)
			payload := map[string]any{"oid": selected.OID, "ref": selected.Ref, "branch": "restored/work"}
			if action == "clear" {
				payload["expectedStashes"] = []string{selected.Ref + ":" + selected.OID}
				postGitStashForTest(t, server, "git-project", "stashes/clear", payload, http.StatusConflict)
				var expected []string
				for _, stash := range getGitStashesForTest(t, server, "git-project") {
					expected = append(expected, stash.Ref+":"+stash.OID)
				}
				payload["expectedStashes"] = expected
			}
			if action == "drop" || action == "clear" {
				writeGitTestFile(t, repo, "dirty.txt", "must stay\n")
			}
			if action == "branch" {
				writeGitTestFile(t, repo, "readme.txt", "diverged\n")
				runGitForTest(t, repo, "add", ".")
				runGitForTest(t, repo, "commit", "-m", "diverged")
				postGitStashForTest(t, server, "git-project", "stashes/branch", map[string]any{"oid": selected.OID, "branch": "--bad"}, http.StatusBadRequest)
			}
			delete(payload, "stateToken")
			result := postGitStashForTest(t, server, "git-project", "stashes/"+action, payload, http.StatusAccepted)
			if result.Status != gitOperationSucceeded {
				t.Fatalf("%s: %#v", action, result)
			}
			remaining := getGitStashesForTest(t, server, "git-project")
			want := 1
			if action == "clear" {
				want = 0
			}
			if len(remaining) != want || (want == 1 && remaining[0].OID == selected.OID) {
				t.Fatalf("wrong Stash removed: %#v", remaining)
			}
			if action == "pop" || action == "branch" {
				if got := gitOutputForTest(t, repo, "show", ":readme.txt"); got != "stashed\n" {
					t.Fatalf("index not restored: %q", got)
				}
				if data, err := os.ReadFile(filepath.Join(repo, "new.txt")); err != nil || string(data) != "untracked stash\n" {
					t.Fatalf("untracked: %q %v", data, err)
				}
			} else if data, err := os.ReadFile(filepath.Join(repo, "dirty.txt")); err != nil || string(data) != "must stay\n" {
				t.Fatalf("dirty content changed: %q %v", data, err)
			}
			if action == "branch" {
				if head := strings.TrimSpace(gitOutputForTest(t, repo, "rev-parse", "HEAD")); head != base {
					t.Fatalf("wrong branch base: %s", head)
				}
				if branch := strings.TrimSpace(gitOutputForTest(t, repo, "branch", "--show-current")); branch != "restored/work" {
					t.Fatalf("wrong branch: %s", branch)
				}
			}
			var count int
			if err := server.db.QueryRow(`select count(*) from git_operations where type=? and status='succeeded'`, "stash_"+action).Scan(&count); err != nil || count != 1 {
				t.Fatalf("missing audit: %d %v", count, err)
			}
		})
	}
}

func TestGitStashCreateScopes(t *testing.T) {
	for _, mode := range []string{"tracked", "all", "staged", "keep-index", "paths"} {
		t.Run(mode, func(t *testing.T) {
			server := newTestServer(t)
			repo := newTempGitRepository(t)
			for path, content := range map[string]string{"staged.txt": "initial\n", "unstaged.txt": "initial\n", ".gitignore": "ignored.txt\n"} {
				writeGitTestFile(t, repo, path, content)
			}
			runGitForTest(t, repo, "add", ".")
			runGitForTest(t, repo, "commit", "-m", "initial")
			seedGitProjectForTest(t, server, "git-project", repo)
			writeGitTestFile(t, repo, "staged.txt", "staged\n")
			runGitForTest(t, repo, "add", "staged.txt")
			writeGitTestFile(t, repo, "unstaged.txt", "unstaged\n")
			writeGitTestFile(t, repo, "new.txt", "new\n")
			writeGitTestFile(t, repo, "ignored.txt", "ignored\n")
			payload := map[string]any{"scope": mode}
			if mode == "keep-index" {
				payload = map[string]any{"keepIndex": true}
			}
			if mode == "paths" {
				payload = map[string]any{"paths": []string{"unstaged.txt"}}
			}
			if mode == "paths" {
				postGitStashForTest(t, server, "git-project", "stashes", payload, http.StatusConflict)
				return
			}
			result := postGitStashForTest(t, server, "git-project", "stashes", payload, http.StatusAccepted)
			if result.Status != gitOperationSucceeded {
				t.Fatalf("%s: %#v", mode, result)
			}
			want := map[string]string{"staged.txt": "initial\n", "unstaged.txt": "initial\n", "new.txt": "new\n", "ignored.txt": "ignored\n"}
			if mode == "all" {
				want["new.txt"] = ""
				want["ignored.txt"] = ""
			}
			if mode == "staged" {
				want["unstaged.txt"] = "unstaged\n"
			}
			if mode == "keep-index" {
				want["staged.txt"] = "staged\n"
				want["new.txt"] = ""
			}
			if mode == "paths" {
				want["staged.txt"] = "staged\n"
			}
			for path, content := range want {
				got, err := os.ReadFile(filepath.Join(repo, path))
				if content == "" {
					if !os.IsNotExist(err) {
						t.Fatalf("%s was not stashed: %v", path, err)
					}
					continue
				}
				if err != nil || string(got) != content {
					t.Fatalf("%s: %q, %v; want %q", path, got, err, content)
				}
			}
		})
	}
}

func TestStashHasUnexpectedRemainingChanges(t *testing.T) {
	before := []GitChange{
		{Path: "staged.txt", Staged: true},
		{Path: "tracked.txt", Modified: true},
		{Path: "new.txt", Untracked: true},
	}
	tests := []struct {
		name      string
		remaining []GitChange
		scope     string
		keepIndex bool
		paths     []string
		want      bool
	}{
		{name: "tracked leaves untracked", remaining: []GitChange{{Path: "new.txt", Untracked: true}}, scope: "tracked", want: false},
		{name: "tracked detects unstashed tracked", remaining: []GitChange{{Path: "tracked.txt", Modified: true}}, scope: "tracked", want: true},
		{name: "keep index preserves staged", remaining: []GitChange{{Path: "staged.txt", Staged: true}}, scope: "tracked", keepIndex: true, want: false},
		{name: "keep index detects worktree residue", remaining: []GitChange{{Path: "staged.txt", Staged: true, Modified: true}}, scope: "tracked", keepIndex: true, want: true},
		{name: "staged leaves unstaged", remaining: []GitChange{{Path: "tracked.txt", Modified: true}}, scope: "staged", want: false},
		{name: "staged detects staged residue", remaining: []GitChange{{Path: "staged.txt", Staged: true}}, scope: "staged", want: true},
		{name: "paths ignore unselected", remaining: []GitChange{{Path: "other.txt", Modified: true}}, scope: "tracked", paths: []string{"tracked.txt"}, want: false},
		{name: "paths detect selected residue", remaining: []GitChange{{Path: "tracked.txt", Modified: true}}, scope: "tracked", paths: []string{"tracked.txt"}, want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := stashHasUnexpectedRemainingChanges(before, test.remaining, test.scope, test.keepIndex, test.paths); got != test.want {
				t.Fatalf("unexpected remaining=%v, want %v", got, test.want)
			}
		})
	}
}

func TestGitStashShowIncludesUntracked(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "initial\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	seedGitProjectForTest(t, server, "git-project", repo)
	writeGitTestFile(t, repo, "readme.txt", "staged\n")
	runGitForTest(t, repo, "add", "readme.txt")
	writeGitTestFile(t, repo, "readme.txt", "changed\n")
	writeGitTestFile(t, repo, "new.txt", "untracked content\n")
	postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusAccepted)
	stash := getGitStashesForTest(t, server, "git-project")[0]
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/stashes/show?oid="+url.QueryEscape(stash.OID), nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "+changed") || !strings.Contains(response.Body.String(), "+staged") || !strings.Contains(response.Body.String(), "+untracked content") {
		t.Fatalf("show: %d %s", response.Code, response.Body.String())
	}
}

func TestGitStashAllWithOnlyIgnoredFiles(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, ".gitignore", "ignored.txt\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	seedGitProjectForTest(t, server, "git-project", repo)
	postGitStashForTest(t, server, "git-project", "stashes", map[string]any{"scope": "all"}, http.StatusConflict)
	writeGitTestFile(t, repo, "ignored.txt", "local config\n")
	result := postGitStashForTest(t, server, "git-project", "stashes", map[string]any{"scope": "all"}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("ignored-only stash: %#v", result)
	}
	if _, err := os.Stat(filepath.Join(repo, "ignored.txt")); !os.IsNotExist(err) {
		t.Fatalf("ignored file was not stashed: %v", err)
	}
	stash := getGitStashesForTest(t, server, "git-project")[0]
	result = postGitStashForTest(t, server, "git-project", "stashes/apply", map[string]any{"oid": stash.OID}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("restore ignored-only stash: %#v", result)
	}
	if content, err := os.ReadFile(filepath.Join(repo, "ignored.txt")); err != nil || string(content) != "local config\n" {
		t.Fatalf("restore ignored content: %q %v", content, err)
	}
}

func postGitStashForTest(t *testing.T, server *Server, projectID, action string, payload map[string]any, want int) gitOperationResult {
	t.Helper()
	if _, supplied := payload["stateToken"]; !supplied {
		payload["stateToken"] = gitSummaryForTest(t, server, projectID).StateToken
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/git/"+action, bytes.NewReader(body)))
	if response.Code != want {
		t.Fatalf("%s: status=%d body=%s", action, response.Code, response.Body.String())
	}
	var result gitOperationResult
	if want == http.StatusAccepted {
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func getGitStashesForTest(t *testing.T, server *Server, projectID string) []GitStash {
	t.Helper()
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/git/stashes", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list stashes: %d %s", response.Code, response.Body.String())
	}
	var stashes []GitStash
	if err := json.Unmarshal(response.Body.Bytes(), &stashes); err != nil {
		t.Fatal(err)
	}
	return stashes
}

func TestGitStashRoundTrip(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "initial\n")
	writeGitTestFile(t, repo, ".gitignore", "ignored.txt\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	runGitForTest(t, repo, "branch", "other")
	seedGitProjectForTest(t, server, "git-project", repo)
	if stashes := getGitStashesForTest(t, server, "git-project"); len(stashes) != 0 {
		t.Fatalf("unexpected initial stashes: %#v", stashes)
	}
	writeGitTestFile(t, repo, "readme.txt", "staged\n")
	runGitForTest(t, repo, "add", "readme.txt")
	writeGitTestFile(t, repo, "readme.txt", "unstaged\n")
	writeGitTestFile(t, repo, "new file.txt", "untracked\n")
	writeGitTestFile(t, repo, "ignored.txt", "ignored\n")
	result := postGitStashForTest(t, server, "git-project", "stashes", map[string]any{"message": "切换前的改动"}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("create: %#v", result)
	}
	if status := gitOutputForTest(t, repo, "status", "--porcelain"); status != "" {
		t.Fatalf("stash did not clean workspace: %q", status)
	}
	if _, err := os.Stat(filepath.Join(repo, "ignored.txt")); err != nil {
		t.Fatalf("ignored file was removed: %v", err)
	}
	stashes := getGitStashesForTest(t, server, "git-project")
	if len(stashes) != 1 || !strings.Contains(stashes[0].Subject, "切换前的改动") || stashes[0].CreatedAt.IsZero() {
		t.Fatalf("stash metadata: %#v", stashes)
	}
	// 收起后能通过原有切分支接口，再创建一条记录使原来的 stash@{0} 移位。
	result = postGitStashForTest(t, server, "git-project", "switch", map[string]any{"branch": "other"}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("switch: %#v", result)
	}
	writeGitTestFile(t, repo, "second.txt", "second stash\n")
	result = postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("second stash: %#v", result)
	}
	result = postGitStashForTest(t, server, "git-project", "stashes/apply", map[string]any{"oid": stashes[0].OID}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("restore: %#v", result)
	}
	if index := gitOutputForTest(t, repo, "show", ":readme.txt"); index != "staged\n" {
		t.Fatalf("index not restored: %q", index)
	}
	for name, want := range map[string]string{"readme.txt": "unstaged\n", "new file.txt": "untracked\n"} {
		got, err := os.ReadFile(filepath.Join(repo, name))
		if err != nil || string(got) != want {
			t.Fatalf("restored %s = %q, %v", name, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "second.txt")); !os.IsNotExist(err) {
		t.Fatalf("restored the wrong stash: %v", err)
	}
	if retained := getGitStashesForTest(t, server, "git-project"); len(retained) != 2 {
		t.Fatalf("restore deleted backups: %#v", retained)
	}
	var creates, applies int
	if err := server.db.QueryRow(`select count(*) from git_operations where type='stash_create' and status='succeeded'`).Scan(&creates); err != nil {
		t.Fatal(err)
	}
	if err := server.db.QueryRow(`select count(*) from git_operations where type='stash_apply' and status='succeeded'`).Scan(&applies); err != nil || creates != 2 || applies != 1 {
		t.Fatalf("audit: creates=%d applies=%d err=%v", creates, applies, err)
	}
	for typ, count := range map[string]int{"stash_create": 2, "stash_apply": 1} {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/git-project/git/operations?type="+typ, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("filter %s: %d %s", typ, response.Code, response.Body.String())
		}
		var operations []GitOperation
		if err := json.Unmarshal(response.Body.Bytes(), &operations); err != nil || len(operations) != count {
			t.Fatalf("filter %s returned %d operations, want %d: %v", typ, len(operations), count, err)
		}
		for _, operation := range operations {
			if operation.Type != typ {
				t.Fatalf("filter %s included %s", typ, operation.Type)
			}
		}
	}
}

func TestGitStashRejectsUnsafeRequests(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	seedGitProjectForTest(t, server, "git-project", repo)
	writeGitTestFile(t, repo, "readme.txt", "initial\n")
	postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusConflict) // unborn HEAD
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusConflict) // clean
	writeGitTestFile(t, repo, "readme.txt", "first\n")
	stale := gitSummaryForTest(t, server, "git-project").StateToken
	writeGitTestFile(t, repo, "readme.txt", "second version\n")
	postGitStashForTest(t, server, "git-project", "stashes", map[string]any{"stateToken": stale}, http.StatusConflict)
	release, ok := server.acquireProjectWorkspace("git-project", "conversation:active")
	if !ok {
		t.Fatal("acquire AI lease")
	}
	postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusConflict)
	release()
	result := postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("create: %#v", result)
	}
	stash := getGitStashesForTest(t, server, "git-project")[0]
	postGitStashForTest(t, server, "git-project", "stashes/apply", map[string]any{"oid": "--all"}, http.StatusBadRequest)
	postGitStashForTest(t, server, "git-project", "stashes/apply", map[string]any{"oid": strings.TrimSpace(gitOutputForTest(t, repo, "rev-parse", "HEAD"))}, http.StatusConflict)
	writeGitTestFile(t, repo, "new.txt", "must survive\n")
	postGitStashForTest(t, server, "git-project", "stashes/apply", map[string]any{"oid": stash.OID}, http.StatusConflict)
	if data, err := os.ReadFile(filepath.Join(repo, "new.txt")); err != nil || string(data) != "must survive\n" {
		t.Fatalf("dirty restore changed files: %q %v", data, err)
	}
}

func TestGitStashConflictRetainsBackup(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "initial\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	seedGitProjectForTest(t, server, "git-project", repo)
	writeGitTestFile(t, repo, "readme.txt", "stashed\n")
	result := postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("create: %#v", result)
	}
	stash := getGitStashesForTest(t, server, "git-project")[0]
	writeGitTestFile(t, repo, "readme.txt", "diverged\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "diverged")
	result = postGitStashForTest(t, server, "git-project", "stashes/apply", map[string]any{"oid": stash.OID}, http.StatusAccepted)
	if result.Status != gitOperationNeedsAttention || !strings.Contains(result.ErrorMessage, "备份仍然保留") {
		t.Fatalf("restore conflict: %#v", result)
	}
	if stashes := getGitStashesForTest(t, server, "git-project"); len(stashes) != 1 || stashes[0].OID != stash.OID {
		t.Fatalf("lost stash after conflict: %#v", stashes)
	}
	postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusConflict)
}

func TestGitStashPopConflictRetainsBackup(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "initial\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	seedGitProjectForTest(t, server, "git-project", repo)
	writeGitTestFile(t, repo, "readme.txt", "stashed\n")
	result := postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("create: %#v", result)
	}
	stash := getGitStashesForTest(t, server, "git-project")[0]
	writeGitTestFile(t, repo, "readme.txt", "diverged\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "diverged")
	result = postGitStashForTest(t, server, "git-project", "stashes/pop", map[string]any{"oid": stash.OID}, http.StatusAccepted)
	if result.Status != gitOperationNeedsAttention || !strings.Contains(result.ErrorMessage, "备份仍然保留") {
		t.Fatalf("restore conflict: %#v", result)
	}
	if stashes := getGitStashesForTest(t, server, "git-project"); len(stashes) != 1 || stashes[0].OID != stash.OID {
		t.Fatalf("lost stash after conflict: %#v", stashes)
	}
	postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusConflict)
}

func TestGitStashSurvivesWorktreeRemoval(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "initial\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	worktree := filepath.Join(t.TempDir(), "worktree")
	runGitForTest(t, repo, "worktree", "add", "-b", "feature", worktree)
	seedGitProjectForTest(t, server, "source", worktree)
	seedGitProjectForTest(t, server, "target", repo)
	writeGitTestFile(t, worktree, "new.txt", "saved from removed worktree\n")
	result := postGitStashForTest(t, server, "source", "stashes", map[string]any{}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("stash linked worktree: %#v", result)
	}
	runGitForTest(t, repo, "worktree", "remove", worktree)
	stashes := getGitStashesForTest(t, server, "target")
	if len(stashes) != 1 {
		t.Fatalf("shared stash missing: %#v", stashes)
	}
	result = postGitStashForTest(t, server, "target", "stashes/apply", map[string]any{"oid": stashes[0].OID}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("restore from removed worktree: %#v", result)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "new.txt")); err != nil || string(data) != "saved from removed worktree\n" {
		t.Fatalf("restore from removed worktree: %q %v", data, err)
	}
}

func TestGitStashDoesNotReportUnstashedSubmoduleChangesAsSuccess(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	submodule := newTempGitRepository(t)
	writeGitTestFile(t, submodule, "readme.txt", "initial\n")
	runGitForTest(t, submodule, "add", ".")
	runGitForTest(t, submodule, "commit", "-m", "initial")
	runGitForTest(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", submodule, "nested")
	runGitForTest(t, repo, "commit", "-m", "add submodule")
	seedGitProjectForTest(t, server, "git-project", repo)
	writeGitTestFile(t, repo, "nested/readme.txt", "must remain visible\n")
	result := postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusAccepted)
	if result.Status != gitOperationNeedsAttention || !strings.Contains(result.ErrorMessage, "收起未完成") {
		t.Fatalf("unstashed submodule reported as success: %#v", result)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "nested", "readme.txt")); err != nil || string(data) != "must remain visible\n" {
		t.Fatalf("submodule content changed: %q %v", data, err)
	}
	// 隐藏子模块改动的配置也不能让“收起后已干净”的检查误报成功。
	runGitForTest(t, repo, "config", "submodule.nested.ignore", "all")
	writeGitTestFile(t, repo, "outside.txt", "can be stashed\n")
	result = postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusAccepted)
	if result.Status != gitOperationNeedsAttention {
		t.Fatalf("hidden submodule changes reported as success: %#v", result)
	}
}

func TestGitStashRejectsResolvedButUnfinishedMerge(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "initial\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	runGitForTest(t, repo, "checkout", "-b", "feature")
	writeGitTestFile(t, repo, "feature.txt", "feature\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "feature")
	runGitForTest(t, repo, "checkout", "main")
	runGitForTest(t, repo, "merge", "--no-commit", "--no-ff", "feature")
	seedGitProjectForTest(t, server, "git-project", repo)
	postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusConflict)
	if stashes := getGitStashesForTest(t, server, "git-project"); len(stashes) != 0 {
		t.Fatalf("created stash during merge: %#v", stashes)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "MERGE_HEAD")); err != nil {
		t.Fatalf("merge state was lost: %v", err)
	}
}

func TestGitStashCommandFailurePreservesFilesAndExistingLock(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "initial\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	seedGitProjectForTest(t, server, "git-project", repo)
	writeGitTestFile(t, repo, "readme.txt", "must survive\n")
	token := gitSummaryForTest(t, server, "git-project").StateToken
	writeGitTestFile(t, repo, ".git/index.lock", "external lock\n")
	result := postGitStashForTest(t, server, "git-project", "stashes", map[string]any{"stateToken": token}, http.StatusAccepted)
	if result.Status != gitOperationNeedsAttention || !strings.Contains(result.ErrorMessage, "收起未完成") {
		t.Fatalf("command failure: %#v", result)
	}
	for path, want := range map[string]string{"readme.txt": "must survive\n", ".git/index.lock": "external lock\n"} {
		if data, err := os.ReadFile(filepath.Join(repo, path)); err != nil || string(data) != want {
			t.Fatalf("command failure changed %s: %q %v", path, data, err)
		}
	}
}

func TestGitStashRejectsPausedRebaseWithoutRebaseHead(t *testing.T) {
	for _, linked := range []bool{false, true} {
		name := "main worktree"
		if linked {
			name = "linked worktree"
		}
		t.Run(name, func(t *testing.T) {
			server := newTestServer(t)
			repo := newTempGitRepository(t)
			writeGitTestFile(t, repo, "readme.txt", "initial\n")
			runGitForTest(t, repo, "add", ".")
			runGitForTest(t, repo, "commit", "-m", "initial")
			writeGitTestFile(t, repo, "second.txt", "second\n")
			runGitForTest(t, repo, "add", ".")
			runGitForTest(t, repo, "commit", "-m", "second")
			if linked {
				worktree := filepath.Join(t.TempDir(), "linked worktree")
				runGitForTest(t, repo, "worktree", "add", "-b", "paused-rebase", worktree)
				repo = worktree
			}
			runGitForTest(t, repo, "-c", "sequence.editor=sed -i '1i break'", "rebase", "-i", "HEAD~1")
			gitDir := strings.TrimSpace(gitOutputForTest(t, repo, "rev-parse", "--absolute-git-dir"))
			if _, err := os.Stat(filepath.Join(gitDir, "rebase-merge")); err != nil {
				t.Fatalf("rebase was not paused: %v", err)
			}
			if _, err := os.Stat(filepath.Join(gitDir, "REBASE_HEAD")); !os.IsNotExist(err) {
				t.Fatalf("fixture unexpectedly has REBASE_HEAD: %v", err)
			}
			overview, err := newGitRunner().ConflictOverview(context.Background(), repo)
			if err != nil || overview.Context.OperationType != GitConflictOperationRebase {
				t.Fatalf("paused rebase overview: %#v, %v", overview, err)
			}
			seedGitProjectForTest(t, server, "git-project", repo)
			writeGitTestFile(t, repo, "readme.txt", "rebase work in progress\n")
			postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusConflict)
			if data, err := os.ReadFile(filepath.Join(repo, "readme.txt")); err != nil || string(data) != "rebase work in progress\n" {
				t.Fatalf("stash changed the paused rebase: %q %v", data, err)
			}
		})
	}
}

func TestGitStashRestoreWithoutIndexExposesResolvableConflicts(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "initial\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	seedGitProjectForTest(t, server, "git-project", repo)
	writeGitTestFile(t, repo, "readme.txt", "staged stash\n")
	runGitForTest(t, repo, "add", ".")
	result := postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("create: %#v", result)
	}
	stash := getGitStashesForTest(t, server, "git-project")[0]
	writeGitTestFile(t, repo, "readme.txt", "new branch content\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "diverged")
	result = postGitStashForTest(t, server, "git-project", "stashes/apply", map[string]any{"oid": stash.OID}, http.StatusAccepted)
	if result.Status != gitOperationNeedsAttention {
		t.Fatalf("expected index restore failure: %#v", result)
	}
	if changes := gitOutputForTest(t, repo, "status", "--porcelain"); changes != "" {
		t.Fatalf("index restore unexpectedly left changes: %q", changes)
	}
	// 不恢复 index 时，Git 才能执行三方合并，产生可在页面解决的冲突。
	result = postGitStashForTest(t, server, "git-project", "stashes/apply", map[string]any{"oid": stash.OID, "restoreIndex": false}, http.StatusAccepted)
	if result.Status != gitOperationNeedsAttention {
		t.Fatalf("expected working tree conflict: %#v", result)
	}
	if summary := gitSummaryForTest(t, server, "git-project"); summary.Worktree.Conflicted != 1 {
		t.Fatalf("restore did not expose the conflict: %#v", summary.Worktree)
	}
	if stashes := getGitStashesForTest(t, server, "git-project"); len(stashes) != 1 || stashes[0].OID != stash.OID {
		t.Fatalf("restore lost backup: %#v", stashes)
	}
}

func TestGitStashChecksUntrackedFilesInsideDirectories(t *testing.T) {
	for _, statusSetting := range []string{"normal", "no"} {
		t.Run(statusSetting, func(t *testing.T) {
			server := newTestServer(t)
			repo := newTempGitRepository(t)
			writeGitTestFile(t, repo, "readme.txt", "initial\n")
			runGitForTest(t, repo, "add", ".")
			runGitForTest(t, repo, "commit", "-m", "initial")
			runGitForTest(t, repo, "config", "status.showUntrackedFiles", statusSetting)
			seedGitProjectForTest(t, server, "git-project", repo)
			if err := os.Mkdir(filepath.Join(repo, "nested"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeGitTestFile(t, repo, "nested/new.txt", "confirmed\n")
			writeGitTestFile(t, repo, "readme.txt", "tracked change\n")
			summary := gitSummaryForTest(t, server, "git-project")
			if summary.Worktree.Untracked != 1 {
				t.Fatalf("untracked file is hidden from confirmation: %#v", summary.Worktree)
			}
			// 改文件内容不改变父目录时间；目录级指纹无法发现这种变化。
			writeGitTestFile(t, repo, "nested/new.txt", "changed later\n")
			later := time.Now().Add(time.Minute)
			if err := os.Chtimes(filepath.Join(repo, "nested/new.txt"), later, later); err != nil {
				t.Fatal(err)
			}
			postGitStashForTest(t, server, "git-project", "stashes", map[string]any{"stateToken": summary.StateToken}, http.StatusConflict)
			if stashes := getGitStashesForTest(t, server, "git-project"); len(stashes) != 0 {
				t.Fatalf("created stash after an unconfirmed nested file change: %#v", stashes)
			}
			if data, err := os.ReadFile(filepath.Join(repo, "nested/new.txt")); err != nil || string(data) != "changed later\n" {
				t.Fatalf("changed unconfirmed file: %q %v", data, err)
			}
			result := postGitStashForTest(t, server, "git-project", "stashes", map[string]any{}, http.StatusAccepted)
			if result.Status != gitOperationSucceeded {
				t.Fatalf("create with refreshed confirmation: %#v", result)
			}
			stash := getGitStashesForTest(t, server, "git-project")[0]
			writeGitTestFile(t, repo, "nested/new.txt", "must not be overwritten\n")
			postGitStashForTest(t, server, "git-project", "stashes/apply", map[string]any{"oid": stash.OID}, http.StatusConflict)
		})
	}
}

func TestGitStashRejectsIndexContentChangedWithoutWorktreeChange(t *testing.T) {
	server := newTestServer(t)
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "readme.txt", "initial\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	seedGitProjectForTest(t, server, "git-project", repo)
	writeGitTestFile(t, repo, "readme.txt", "first staged version\n")
	runGitForTest(t, repo, "add", ".")
	firstOID := strings.TrimSpace(gitOutputForTest(t, repo, "rev-parse", ":readme.txt"))
	writeGitTestFile(t, repo, "readme.txt", "second staged version\n")
	runGitForTest(t, repo, "add", ".")
	secondOID := strings.TrimSpace(gitOutputForTest(t, repo, "rev-parse", ":readme.txt"))
	writeGitTestFile(t, repo, "readme.txt", "unchanged working content\n")
	runGitForTest(t, repo, "update-index", "--cacheinfo", "100644,"+firstOID+",readme.txt")
	confirmed := gitSummaryForTest(t, server, "git-project")
	// 只替换暂存区内容，文件路径、MM 标记、计数与工作区文件指纹都不变。
	runGitForTest(t, repo, "update-index", "--cacheinfo", "100644,"+secondOID+",readme.txt")
	postGitStashForTest(t, server, "git-project", "stashes", map[string]any{"stateToken": confirmed.StateToken}, http.StatusConflict)
	if stashes := getGitStashesForTest(t, server, "git-project"); len(stashes) != 0 {
		t.Fatalf("stashed an unconfirmed index version: %#v", stashes)
	}
	if content := gitOutputForTest(t, repo, "show", ":readme.txt"); content != "second staged version\n" {
		t.Fatalf("changed index content: %q", content)
	}
	if content, err := os.ReadFile(filepath.Join(repo, "readme.txt")); err != nil || string(content) != "unchanged working content\n" {
		t.Fatalf("changed worktree content: %q %v", content, err)
	}
	refreshed := gitSummaryForTest(t, server, "git-project")
	if confirmed.ChangesRevision == refreshed.ChangesRevision {
		t.Fatal("the background probe cannot detect the changed index content")
	}
	result := postGitStashForTest(t, server, "git-project", "stashes", map[string]any{"stateToken": refreshed.StateToken}, http.StatusAccepted)
	if result.Status != gitOperationSucceeded {
		t.Fatalf("create after confirming the new index: %#v", result)
	}
	stash := getGitStashesForTest(t, server, "git-project")[0]
	if content := gitOutputForTest(t, repo, "show", stash.OID+"^2:readme.txt"); content != "second staged version\n" {
		t.Fatalf("saved the wrong index version: %q", content)
	}
}
