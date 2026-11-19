package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestFSListingAbsolutePathsFollowActiveWorkspace(t *testing.T) {
	const sharedWorkspace = "project-shared:file-project"
	const isolatedWorkspace = "file-worktree"
	workspaceIDFor := func(conversationID string) string {
		if conversationID == "" {
			return sharedWorkspace
		}
		return isolatedWorkspace
	}
	server, sharedRoot := newFSRelayTestServer(t)
	worktreeRoot := t.TempDir()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,is_current,created_at) values ('file-conversation','file-project','file-session','idle','approval_required',1,?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into conversation_workspaces (id,conversation_id,generation,mode,path,branch,state,created_at) values ('file-worktree','file-conversation',2,'isolated_worktree',?,'main','ready',?)`, worktreeRoot, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`update conversations set active_workspace_id='file-worktree' where id='file-conversation'`); err != nil {
		t.Fatal(err)
	}

	const dir = "源 码"
	const file = "示 例.ts"
	for _, root := range []string{sharedRoot, worktreeRoot} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}

	handler := server.routes()
	for _, tc := range []struct {
		name, endpoint, conversationID, root, relativePath string
		query                                              url.Values
	}{
		{"shared folder", "tree", "", sharedRoot, dir, nil},
		{"worktree folder", "tree", "file-conversation", worktreeRoot, dir, nil},
		{"shared file", "tree", "", sharedRoot, filepath.Join(dir, file), url.Values{"path": {dir}}},
		{"worktree file", "tree", "file-conversation", worktreeRoot, filepath.Join(dir, file), url.Values{"path": {dir}}},
		{"shared search", "search", "", sharedRoot, filepath.Join(dir, file), url.Values{"query": {file}}},
		{"worktree search", "search", "file-conversation", worktreeRoot, filepath.Join(dir, file), url.Values{"query": {file}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := tc.query
			if query == nil {
				query = make(url.Values)
			}
			if tc.conversationID != "" {
				query.Set("conversationId", tc.conversationID)
			}
			for _, include := range []bool{false, true} {
				if include {
					query.Set("includeAbsolutePath", "true")
				}
				req := httptest.NewRequest(http.MethodGet, "/api/projects/file-project/fs/"+tc.endpoint+"?"+query.Encode(), nil)
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, req)
				var result struct {
					WorkspaceID *string `json:"workspaceId"`
					Entries     []struct {
						Path         string  `json:"path"`
						AbsolutePath *string `json:"absolutePath"`
					} `json:"entries"`
				}
				if response.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
				}
				if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if len(result.Entries) != 1 || result.Entries[0].Path != tc.relativePath {
					t.Fatalf("entries=%+v, want relative path %q", result.Entries, tc.relativePath)
				}
				got := result.Entries[0].AbsolutePath
				if !include && got != nil {
					t.Fatalf("absolutePath should be omitted, got %q", *got)
				}
				if !include && result.WorkspaceID != nil {
					t.Fatalf("workspaceId should be omitted, got %q", *result.WorkspaceID)
				}
				if include {
					if result.WorkspaceID == nil || *result.WorkspaceID != workspaceIDFor(tc.conversationID) {
						t.Fatalf("want workspace ID %q, body=%s", workspaceIDFor(tc.conversationID), response.Body.String())
					}
					if got == nil || !filepath.IsAbs(*got) {
						t.Fatalf("want an absolute path, body=%s", response.Body.String())
					}
					want, err := filepath.EvalSymlinks(filepath.Join(tc.root, tc.relativePath))
					if err != nil {
						t.Fatal(err)
					}
					resolved, err := filepath.EvalSymlinks(*got)
					if err != nil || resolved != want {
						t.Fatalf("absolutePath %q resolved to %q (%v), want %q", *got, resolved, err, want)
					}
				}
			}
		})
	}

	t.Run("explorer path requires desktop session and follows the active workspace", func(t *testing.T) {
		server.config.Mode = "desktop-api"
		server.config.SessionToken = "test-desktop-session"
		handler := server.routes()
		requestEntry := func(path, conversationID, sessionToken string) *httptest.ResponseRecorder {
			query := url.Values{"path": {path}, "conversationId": {conversationID}, "workspaceId": {workspaceIDFor(conversationID)}}
			req := httptest.NewRequest(http.MethodGet, "/api/projects/file-project/fs/explorer-path?"+query.Encode(), nil)
			req.Header.Set("X-Milevia-Session", sessionToken)
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			return res
		}
		for _, tc := range []struct {
			path, conversationID, root string
			isDir                      bool
		}{
			{filepath.Join(dir, file), "file-conversation", worktreeRoot, false},
			{dir, "file-conversation", worktreeRoot, true},
			{dir, "", sharedRoot, true},
		} {
			res := requestEntry(tc.path, tc.conversationID, server.config.SessionToken)
			var entry struct {
				AbsolutePath string `json:"absolutePath"`
				IsDir        bool   `json:"isDir"`
			}
			want, err := filepath.EvalSymlinks(filepath.Join(tc.root, tc.path))
			if err != nil {
				t.Fatal(err)
			}
			if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &entry) != nil || entry.AbsolutePath != want || entry.IsDir != tc.isDir {
				t.Fatalf("path %q: status=%d body=%s, want %q isDir=%v", tc.path, res.Code, res.Body, want, tc.isDir)
			}
		}
		for _, tc := range []struct {
			path  string
			token string
			code  int
		}{
			{dir, "", http.StatusUnauthorized},
			{filepath.Join("..", dir), server.config.SessionToken, http.StatusBadRequest},
			{filepath.Join(sharedRoot, dir), server.config.SessionToken, http.StatusBadRequest},
			{filepath.Join(dir, "已删除.ts"), server.config.SessionToken, http.StatusNotFound},
		} {
			if res := requestEntry(tc.path, "file-conversation", tc.token); res.Code != tc.code {
				t.Fatalf("path %q: status=%d body=%s, want %d", tc.path, res.Code, res.Body, tc.code)
			}
		}
		t.Run("selects the link itself and keeps its parent within the worktree", func(t *testing.T) {
			const link = "目录链接"
			if err := os.Symlink(filepath.Join(sharedRoot, dir), filepath.Join(worktreeRoot, link)); err != nil {
				if runtime.GOOS == "windows" {
					t.Skipf("creating a symlink is not permitted for this Windows test user: %v", err)
				}
				t.Fatal(err)
			}
			res := requestEntry(link, "file-conversation", server.config.SessionToken)
			var entry struct {
				AbsolutePath string `json:"absolutePath"`
				IsDir        bool   `json:"isDir"`
			}
			wantParent, err := filepath.EvalSymlinks(worktreeRoot)
			if err != nil {
				t.Fatal(err)
			}
			if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &entry) != nil || entry.AbsolutePath != filepath.Join(wantParent, link) || entry.IsDir {
				t.Fatalf("expected to select the link itself: status=%d body=%s", res.Code, res.Body)
			}
			if res := requestEntry(filepath.Join(link, file), "file-conversation", server.config.SessionToken); res.Code != http.StatusBadRequest {
				t.Fatalf("path traversing an out-of-worktree parent: status=%d body=%s", res.Code, res.Body)
			}
		})
		t.Run("rejects a stale file listing after the same conversation switches worktrees", func(t *testing.T) {
			if _, err := server.db.Exec(`insert into conversation_workspaces (id,conversation_id,generation,mode,path,branch,state,created_at) values ('file-worktree-2','file-conversation',3,'project_shared',?,'main','ready',?)`, sharedRoot, now); err != nil {
				t.Fatal(err)
			}
			if _, err := server.db.Exec(`update conversations set active_workspace_id='file-worktree-2' where id='file-conversation'`); err != nil {
				t.Fatal(err)
			}
			if res := requestEntry(filepath.Join(dir, file), "file-conversation", server.config.SessionToken); res.Code != http.StatusConflict {
				t.Fatalf("stale worktree: status=%d body=%s", res.Code, res.Body)
			}
		})
		if _, err := server.db.Exec(`update projects set runner_id='ssh-test' where id='file-project'`); err != nil {
			t.Fatal(err)
		}
		if res := requestEntry(dir, "file-conversation", server.config.SessionToken); res.Code != http.StatusBadRequest {
			t.Fatalf("remote project: status=%d body=%s", res.Code, res.Body)
		}
	})
}

func TestLocalFilesystemSearchTraversesHiddenRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".project")
	for _, dir := range []string{root, filepath.Join(root, ".hidden"), filepath.Join(root, "vendor")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "match.txt"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}

	fs := &LocalFilesystem{projectPath: root}
	ctx := context.WithValue(context.Background(), fsAbsolutePathContextKey{}, true)
	entries, err := fs.Search(ctx, "", "match")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Path != "match.txt" || entries[0].AbsolutePath != filepath.Join(root, "match.txt") {
		t.Fatalf("expected only the file in the search root, got %+v", entries)
	}
}

func TestLocalFilesystemSearchReturnsMissingRootError(t *testing.T) {
	fs := &LocalFilesystem{projectPath: filepath.Join(t.TempDir(), "missing")}
	entries, err := fs.Search(context.Background(), "", "match")
	if !errors.Is(err, os.ErrNotExist) || len(entries) != 0 {
		t.Fatalf("expected a missing root error and no entries, got %+v (%v)", entries, err)
	}
}

func TestSFTPSearchEntriesPreserveFileNames(t *testing.T) {
	fs := &SFTPFilesystem{rootPath: "/workspace"}
	const name = "notes\npart 2\r.txt "
	const relativePath = "project docs/" + name
	const absolutePath = "/workspace/" + relativePath
	output := []byte(absolutePath + "\x00/outside/file.txt\x00/workspace/plain.txt\x00/workspace/partial")

	for _, include := range []bool{false, true} {
		ctx := context.WithValue(context.Background(), fsAbsolutePathContextKey{}, include)
		entries := fs.searchEntries(ctx, output)
		if len(entries) != 2 || entries[0].Name != name || entries[0].Path != relativePath || entries[1].Path != "plain.txt" {
			t.Fatalf("unexpected search entries: %+v", entries)
		}
		want := ""
		if include {
			want = absolutePath
		}
		if entries[0].AbsolutePath != want {
			t.Fatalf("absolutePath=%q, want %q", entries[0].AbsolutePath, want)
		}
	}
}

func TestSFTPSearchDistinguishesCompletionFromFailure(t *testing.T) {
	fs := &SFTPFilesystem{rootPath: "/workspace"}
	const record = "/workspace/file\x00"
	full := strings.Repeat(record, remoteFileSearchLimit)
	for _, tc := range []struct {
		name, output, stderr string
		want                 int
	}{
		{"no matches", remoteFileSearchDone, "", 0},
		{"matched filename ending like marker", "/workspace/" + remoteFileSearchDone + remoteFileSearchDone, "", 1},
		{"exactly at limit", full + remoteFileSearchDone, "", remoteFileSearchLimit},
		{"truncated", full + record, "", remoteFileSearchLimit},
		{"truncated with shell warning", full + record, "shell startup warning", remoteFileSearchLimit},
		{"missing directory", "", "find: missing directory", -1},
		{"silent failure", record, "", -1},
		{"failure at exactly the limit", full, "find: permission denied", -1},
		{"failure after the limit", full + record, "find: permission denied" + remoteFileSearchFailed, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries, err := fs.remoteFileSearchResults(context.Background(), []byte(tc.output), []byte(tc.stderr))
			if tc.want < 0 {
				detail, _, _ := strings.Cut(tc.stderr, remoteFileSearchFailed)
				if err == nil || (detail != "" && !strings.Contains(err.Error(), detail)) || strings.Contains(err.Error(), strings.TrimSpace(remoteFileSearchFailed)) {
					t.Fatalf("expected search error with diagnostic %q, got %v", tc.stderr, err)
				}
				return
			}
			if err != nil || len(entries) != tc.want {
				t.Fatalf("expected %d entries, got %d (%v)", tc.want, len(entries), err)
			}
		})
	}
}

func TestLocalFilesystemWriteFilePreservesExistingMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not preserve POSIX file modes")
	}
	root := t.TempDir()
	path := filepath.Join(root, "script.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatalf("create script: %v", err)
	}
	fs := &LocalFilesystem{projectPath: root}
	if err := fs.WriteFile(context.Background(), "script.sh", []byte("#!/bin/sh\necho new\n"), "", false); err != nil {
		t.Fatalf("write script: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat script: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("script mode = %04o, want 0755", got)
	}
}

func TestLocalFilesystemReadFileReturnsContentVersion(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(path, []byte("first"), 0o644); err != nil {
		t.Fatalf("create file: %v", err)
	}
	fs := &LocalFilesystem{projectPath: root}
	first, err := fs.ReadFile(context.Background(), "notes.txt")
	if err != nil {
		t.Fatalf("read first version: %v", err)
	}
	if first.Version == "" {
		t.Fatal("first version is empty")
	}
	if err := fs.WriteFile(context.Background(), "notes.txt", []byte("second"), "", false); err != nil {
		t.Fatalf("write second version: %v", err)
	}
	second, err := fs.ReadFile(context.Background(), "notes.txt")
	if err != nil {
		t.Fatalf("read second version: %v", err)
	}
	if first.Version == second.Version {
		t.Fatalf("version did not change: %q", first.Version)
	}
}

func TestLocalFilesystemWriteFileRejectsChangedExpectedVersion(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(path, []byte("first"), 0o644); err != nil {
		t.Fatalf("create file: %v", err)
	}
	fs := &LocalFilesystem{projectPath: root}
	initial, err := fs.ReadFile(context.Background(), "notes.txt")
	if err != nil {
		t.Fatalf("read initial version: %v", err)
	}
	if err := os.WriteFile(path, []byte("external update"), 0o644); err != nil {
		t.Fatalf("modify file externally: %v", err)
	}
	if err := fs.WriteFile(context.Background(), "notes.txt", []byte("stale replacement"), initial.Version, false); !errors.Is(err, errFileVersionConflict) {
		t.Fatalf("write error = %v, want version conflict", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(got) != "external update" {
		t.Fatalf("file content = %q, want external update", got)
	}
}

func TestLocalFilesystemCreateOnlyDoesNotOverwriteExistingFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(path, []byte("existing content"), 0o644); err != nil {
		t.Fatalf("create file: %v", err)
	}
	fs := &LocalFilesystem{projectPath: root}
	if err := fs.WriteFile(context.Background(), "notes.txt", []byte(""), "", true); !errors.Is(err, errFileAlreadyExists) {
		t.Fatalf("write error = %v, want file already exists", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(got) != "existing content" {
		t.Fatalf("file content = %q, want existing content", got)
	}
}

func TestLocalFilesystemRenameRejectsExistingDestination(t *testing.T) {
	root := t.TempDir()
	oldPath := filepath.Join(root, "old.txt")
	newPath := filepath.Join(root, "new.txt")
	if err := os.WriteFile(oldPath, []byte("old"), 0o644); err != nil {
		t.Fatalf("create source: %v", err)
	}
	if err := os.WriteFile(newPath, []byte("new"), 0o644); err != nil {
		t.Fatalf("create destination: %v", err)
	}

	fs := &LocalFilesystem{projectPath: root}
	if err := fs.Rename(context.Background(), "old.txt", "new.txt"); !errors.Is(err, errFileAlreadyExists) {
		t.Fatalf("rename error = %v, want destination-exists conflict", err)
	}
	for path, want := range map[string]string{oldPath: "old", newPath: "new"} {
		content, err := os.ReadFile(path)
		if err != nil || string(content) != want {
			t.Fatalf("%s content = %q, err=%v; want %q", path, content, err, want)
		}
	}
}

func TestLocalFilesystemRemoveRemovesSymlinkNotTarget(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatalf("create target: %v", err)
	}
	if err := os.WriteFile(filepath.Join(target, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("create target file: %v", err)
	}
	if err := os.Symlink("target", filepath.Join(root, "link")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("creating a symlink is not permitted for this Windows test user: %v", err)
		}
		t.Fatalf("create symlink: %v", err)
	}

	fs := &LocalFilesystem{projectPath: root}
	if err := fs.Remove(context.Background(), "link"); err != nil {
		t.Fatalf("remove symlink: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "link")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink still exists or could not be inspected: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(target, "keep.txt"))
	if err != nil || string(content) != "keep" {
		t.Fatalf("target was modified: content=%q err=%v", content, err)
	}
}

func TestLocalFilesystemRenameMovesSymlinkNotTarget(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target.txt")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatalf("create target: %v", err)
	}
	if err := os.Symlink("target.txt", filepath.Join(root, "link")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("creating a symlink is not permitted for this Windows test user: %v", err)
		}
		t.Fatalf("create symlink: %v", err)
	}

	fs := &LocalFilesystem{projectPath: root}
	if err := fs.Rename(context.Background(), "link", "renamed-link"); err != nil {
		t.Fatalf("rename symlink: %v", err)
	}
	info, err := os.Lstat(filepath.Join(root, "renamed-link"))
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("renamed path is not the original symlink: info=%v err=%v", info, err)
	}
	content, err := os.ReadFile(target)
	if err != nil || string(content) != "keep" {
		t.Fatalf("target was modified: content=%q err=%v", content, err)
	}
}

func TestLocalFilesystemWriteFileRejectsFinalSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target.txt")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatalf("create target: %v", err)
	}
	if err := os.Symlink("target.txt", filepath.Join(root, "link.txt")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("creating a symlink is not permitted for this Windows test user: %v", err)
		}
		t.Fatalf("create symlink: %v", err)
	}

	fs := &LocalFilesystem{projectPath: root}
	if err := fs.WriteFile(context.Background(), "link.txt", []byte("replacement"), "", false); err == nil {
		t.Fatal("write through symlink succeeded")
	}
	content, err := os.ReadFile(target)
	if err != nil || string(content) != "keep" {
		t.Fatalf("target was modified: content=%q err=%v", content, err)
	}
}

func TestFSRenameReturnsConflictForExistingDestination(t *testing.T) {
	server := newTestServer(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatalf("create source: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "new.txt"), []byte("new"), 0o644); err != nil {
		t.Fatalf("create destination: %v", err)
	}
	if _, err := server.db.Exec(
		`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`,
		root,
		time.Now().UTC(),
	); err != nil {
		t.Fatalf("create project: %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/api/projects/project/fs/rename", bytes.NewBufferString(`{"oldPath":"old.txt","newPath":"new.txt"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d; response = %s", response.Code, http.StatusConflict, response.Body.String())
	}
	for path, want := range map[string]string{"old.txt": "old", "new.txt": "new"} {
		content, err := os.ReadFile(filepath.Join(root, path))
		if err != nil || string(content) != want {
			t.Fatalf("%s content = %q, err=%v; want %q", path, content, err, want)
		}
	}
}

func TestFSRenameChecksCaseAliasesOfOpenTabs(t *testing.T) {
	server := newTestServer(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "source.txt"), []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, aliasErr := os.Stat(filepath.Join(root, "SOURCE.txt"))
	if aliasErr != nil && !errors.Is(aliasErr, os.ErrNotExist) {
		t.Fatal(aliasErr)
	}
	if _, err := server.db.Exec(
		`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`,
		root, time.Now().UTC(),
	); err != nil {
		t.Fatal(err)
	}
	router := server.routes()
	rename := func(body string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/project/fs/rename", strings.NewReader(body)))
		return response
	}
	response := rename(`{"oldPath":"source.txt","newPath":"target.txt","openPaths":["TARGET.txt"]}`)
	if aliasErr == nil {
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"file_tab_conflict"`) {
			t.Fatalf("case alias did not block rename: %d %s", response.Code, response.Body.String())
		}
		if got, err := os.ReadFile(filepath.Join(root, "source.txt")); err != nil || string(got) != "source" {
			t.Fatalf("conflict changed original file: %q %v", got, err)
		}
		response = rename(`{"oldPath":"source.txt","newPath":"target.txt","openPaths":["TARGET.txt.bak"]}`)
	}
	if response.Code != http.StatusOK {
		t.Fatalf("valid rename failed: %d %s", response.Code, response.Body.String())
	}
	if got, err := os.ReadFile(filepath.Join(root, "target.txt")); err != nil || string(got) != "source" {
		t.Fatalf("wrong destination content: %q %v", got, err)
	}
}

func TestFSWriteFileRejectsStaleContentVersion(t *testing.T) {
	server := newTestServer(t)
	root := t.TempDir()
	path := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(path, []byte("current content"), 0o644); err != nil {
		t.Fatalf("create file: %v", err)
	}
	if _, err := server.db.Exec(
		`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`,
		root,
		time.Now().UTC(),
	); err != nil {
		t.Fatalf("create project: %v", err)
	}

	body, err := json.Marshal(map[string]string{
		"path":            "notes.txt",
		"content":         "stale replacement",
		"expectedVersion": contentVersion([]byte("older content")),
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPut, "/api/projects/project/fs/write", bytes.NewReader(body))
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d; response = %s", response.Code, http.StatusConflict, response.Body.String())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(got) != "current content" {
		t.Fatalf("file content = %q, want current content", got)
	}
}
