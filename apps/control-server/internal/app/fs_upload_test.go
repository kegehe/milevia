package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFSUploadBinaryFiles(t *testing.T) {
	server := newTestServer(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(
		`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`,
		root, time.Now().UTC(),
	); err != nil {
		t.Fatal(err)
	}
	router := server.routes()
	write := func(path, content, encoding string, createOnly bool) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(map[string]any{"path": path, "content": content, "encoding": encoding, "createOnly": createOnly})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/projects/project/fs/write", bytes.NewReader(body)))
		return response
	}
	for name, content := range map[string][]byte{
		"图片.png":     {0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0xff, 0xfe},
		"report.pdf": []byte("%PDF-1.7\n\x00\xff\xfe"),
		"all-bytes.bin": func() []byte {
			data := make([]byte, 256)
			for i := range data {
				data[i] = byte(i)
			}
			return data
		}(),
		"empty.bin": {},
	} {
		t.Run(name, func(t *testing.T) {
			path := "assets/" + name
			response := write(path, base64.StdEncoding.EncodeToString(content), "base64", true)
			if response.Code != http.StatusOK {
				t.Fatalf("upload: %d %s", response.Code, response.Body.String())
			}
			var result map[string]string
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result["version"] != contentVersion(content) {
				t.Fatalf("version does not match original bytes: %s, %v", response.Body.String(), err)
			}
			if got, err := os.ReadFile(filepath.Join(root, path)); err != nil || !bytes.Equal(got, content) {
				t.Fatalf("uploaded bytes differ: %x, %v", got, err)
			}
			response = write(path, base64.StdEncoding.EncodeToString([]byte("replacement")), "base64", true)
			if response.Code != http.StatusConflict {
				t.Fatalf("duplicate upload: %d %s", response.Code, response.Body.String())
			}
			if got, err := os.ReadFile(filepath.Join(root, path)); err != nil || !bytes.Equal(got, content) {
				t.Fatalf("duplicate upload changed original: %x, %v", got, err)
			}
		})
	}
	t.Run("occupied workspace rejects upload", func(t *testing.T) {
		release, ok := server.acquireProjectWorkspace("project", "conversation:active")
		if !ok {
			t.Fatal("acquire AI lease")
		}
		defer release()
		response := write("locked.bin", "AP8=", "base64", true)
		if response.Code != http.StatusConflict {
			t.Fatalf("upload while occupied: %d %s", response.Code, response.Body.String())
		}
		if _, err := os.Stat(filepath.Join(root, "locked.bin")); !os.IsNotExist(err) {
			t.Fatalf("upload while occupied created a file: %v", err)
		}
	})

	t.Run("text calls remain compatible", func(t *testing.T) {
		response := write("notes.txt", "中文\nhello", "", true)
		if response.Code != http.StatusOK {
			t.Fatalf("text write: %d %s", response.Code, response.Body.String())
		}
		if got, err := os.ReadFile(filepath.Join(root, "notes.txt")); err != nil || string(got) != "中文\nhello" {
			t.Fatalf("text changed: %q, %v", got, err)
		}
	})
	t.Run("NUL in text payload is rejected before writing", func(t *testing.T) {
		const existing = "existing.txt"
		const original = "中文\nhello"
		if err := os.WriteFile(filepath.Join(root, existing), []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			path       string
			createOnly bool
		}{
			{existing, false},
			{"new-with-nul.txt", true},
		} {
			response := write(tc.path, "text\x00with NUL", "", tc.createOnly)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("write %s: %d %s", tc.path, response.Code, response.Body.String())
			}
		}
		if got, err := os.ReadFile(filepath.Join(root, existing)); err != nil || string(got) != original {
			t.Fatalf("text changed: %q, %v", got, err)
		}
		if _, err := os.Stat(filepath.Join(root, "new-with-nul.txt")); !os.IsNotExist(err) {
			t.Fatalf("text write created a file: %v", err)
		}
	})
	t.Run("text payload must explicitly contain valid Unicode", func(t *testing.T) {
		path := filepath.Join(root, "payload.txt")
		const original = "原始内容\n"
		if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		send := func(body []byte) *httptest.ResponseRecorder {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/projects/project/fs/write", bytes.NewReader(body)))
			return response
		}
		for _, body := range [][]byte{
			[]byte("{\"path\":\"payload.txt\",\"content\":\"\xff\"}"),
			[]byte("{\"path\":\"payload.txt\",\"content\":\"\\ud800\"}"),
			[]byte("{\"path\":\"payload.txt\",\"content\":\"\\udc00\"}"),
			[]byte("{\"path\":\"payload.txt\",\"content\":\"\\ud800\\ud800\\udc00\"}"),
			[]byte("{\"path\":\"payload.txt\",\"content\":null}"),
			[]byte("{\"path\":\"payload.txt\"}"),
		} {
			if response := send(body); response.Code != http.StatusBadRequest {
				t.Errorf("write %q: %d %s", body, response.Code, response.Body.String())
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != original {
				t.Fatalf("invalid write changed the file: %q (%v)", got, err)
			}
		}
		status, reply := relayRPC(t, server, map[string]any{
			"op": "fs.write", "projectId": "project",
			"params": json.RawMessage("{\"path\":\"payload.txt\",\"content\":\"\\ud800\"}"),
		})
		if status != http.StatusOK || reply["ok"] != false || reply["status"] != float64(http.StatusBadRequest) {
			t.Fatalf("relay accepted malformed text: %d %v", status, reply)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != original {
			t.Fatalf("invalid relay write changed the file: %q (%v)", got, err)
		}
		for _, tc := range []struct{ content, want string }{
			{"\"\\ud83d\\ude00\\ufffd\\\\ud800\"", "😀�\\ud800"},
			{"\"\"", ""},
		} {
			body := []byte("{\"path\":\"payload.txt\",\"content\":" + tc.content + "}")
			if response := send(body); response.Code != http.StatusOK {
				t.Fatalf("valid text write: %d %s", response.Code, response.Body.String())
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != tc.want {
				t.Fatalf("valid text was changed: %q (%v)", got, err)
			}
		}
	})
	t.Run("binary replacement uses raw bytes", func(t *testing.T) {
		path := "assets/replacement.bin"
		original := []byte{0xff, 0, 0xfe}
		if err := os.WriteFile(filepath.Join(root, path), original, 0o600); err != nil {
			t.Fatal(err)
		}
		if response := write(path, "text edit", "", false); response.Code != http.StatusBadRequest {
			t.Fatalf("text write to binary file: %d %s", response.Code, response.Body.String())
		}
		if got, err := os.ReadFile(filepath.Join(root, path)); err != nil || !bytes.Equal(got, original) {
			t.Fatalf("text write changed binary file: %x (%v)", got, err)
		}
		updated := []byte{0, 255, 128}
		if response := write(path, base64.StdEncoding.EncodeToString(updated), "base64", false); response.Code != http.StatusOK {
			t.Fatalf("replace binary file: %d %s", response.Code, response.Body.String())
		}
		if got, err := os.ReadFile(filepath.Join(root, path)); err != nil || !bytes.Equal(got, updated) {
			t.Fatalf("binary replacement differs: %x (%v)", got, err)
		}
	})
	for _, tc := range []struct{ name, content, encoding string }{
		{"invalid.bin", "not base64!", "base64"},
		{"unknown.bin", "hello", "hex"},
		{"large.bin", base64.StdEncoding.EncodeToString(make([]byte, maxFileSize+1)), "base64"},
		{"../escape.bin", "AA==", "base64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := write(tc.name, tc.content, tc.encoding, true)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("invalid upload: %d %s", response.Code, response.Body.String())
			}
			if _, err := os.Stat(filepath.Join(root, tc.name)); !os.IsNotExist(err) {
				t.Fatalf("invalid upload created a file: %v", err)
			}
		})
	}
	t.Run("decoded size limit includes boundary", func(t *testing.T) {
		data := bytes.Repeat([]byte{0xff}, maxFileSize)
		response := write("limit.bin", base64.StdEncoding.EncodeToString(data), "base64", true)
		if response.Code != http.StatusOK {
			t.Fatalf("10 MiB upload: %d %s", response.Code, response.Body.String())
		}
		if got, err := os.ReadFile(filepath.Join(root, "limit.bin")); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("10 MiB upload differs, size=%d err=%v", len(got), err)
		}
	})
}

func TestRelayFSBinaryUploadUsesConversationWorkspace(t *testing.T) {
	server, projectRoot := newFSRelayTestServer(t)
	workspaceRoot := t.TempDir()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,is_current,created_at) values ('upload-conversation','file-project','upload-session','idle','approval_required',1,?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into conversation_workspaces (id,conversation_id,generation,mode,path,state,created_at) values ('upload-workspace','upload-conversation',1,'isolated_worktree',?,'ready',?)`, workspaceRoot, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`update conversations set active_workspace_id='upload-workspace' where id='upload-conversation'`); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{0, 0xff, 0x80, 0xfe}, (256<<10)/4)
	body := map[string]any{
		"op": "fs.write", "projectId": "file-project", "conversationId": "upload-conversation",
		"params": map[string]any{"workspaceId": "upload-workspace", "path": "素材.bin", "content": base64.StdEncoding.EncodeToString(data), "encoding": "base64", "createOnly": true},
	}
	if encoded, err := json.Marshal(body); err != nil || len(encoded) >= relayFrameBudget {
		t.Fatalf("upload exceeds relay frame: size=%d err=%v", len(encoded), err)
	}
	result := relayRPCData(t, server, body)
	if result["version"] != contentVersion(data) {
		t.Fatalf("relay returned wrong version: %v", result)
	}
	if got, err := os.ReadFile(filepath.Join(workspaceRoot, "素材.bin")); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("relay upload differs: size=%d err=%v", len(got), err)
	}
	if _, err := os.Stat(filepath.Join(projectRoot, "素材.bin")); !os.IsNotExist(err) {
		t.Fatalf("upload wrote to shared project root: %v", err)
	}
	status, duplicate := relayRPC(t, server, body)
	if status != http.StatusOK || duplicate["ok"] != false || duplicate["status"] != float64(http.StatusConflict) {
		t.Fatalf("relay did not preserve createOnly: transport=%d result=%v", status, duplicate)
	}
}

func TestFSUploadRejectsStaleWorkspaceInSameConversation(t *testing.T) {
	server, _ := newFSRelayTestServer(t)
	first, second := t.TempDir(), t.TempDir()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,permission_mode,is_current,created_at) values ('upload-conversation','file-project','upload-session','idle','approval_required',1,?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into conversation_workspaces (id,conversation_id,generation,mode,path,state,created_at) values ('first','upload-conversation',1,'isolated_worktree',?,'ready',?),('second','upload-conversation',2,'isolated_worktree',?,'ready',?)`, first, now, second, now); err != nil {
		t.Fatal(err)
	}
	router := server.routes()
	activate := func(id string) {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/upload-conversation/workspaces/"+id+"/activate", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("activate %s: %d %s", id, response.Code, response.Body.String())
		}
	}
	const fsURL = "/api/projects/file-project/fs/"
	const conversation = "?conversationId=upload-conversation"
	activate("first")
	listing := httptest.NewRecorder()
	router.ServeHTTP(listing, httptest.NewRequest(http.MethodGet, fsURL+"tree"+conversation+"&includeWorkspaceId=true", nil))
	var tree struct {
		WorkspaceID string      `json:"workspaceId"`
		Entries     []FileEntry `json:"entries"`
	}
	if err := json.Unmarshal(listing.Body.Bytes(), &tree); listing.Code != http.StatusOK || err != nil || tree.WorkspaceID != "first" || len(tree.Entries) != 0 {
		t.Fatalf("empty tree should identify the workspace: %d %s (%v)", listing.Code, listing.Body.String(), err)
	}
	activate("second")
	write := func(workspaceID string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"path": "upload.txt", "workspaceId": workspaceID, "content": "eA==", "encoding": "base64", "createOnly": true,
		})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPut, fsURL+"write"+conversation, bytes.NewReader(body)))
		return response
	}
	response := write(tree.WorkspaceID)
	var failure struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &failure); response.Code != http.StatusConflict || err != nil || failure.Code != "workspace_changed" {
		t.Fatalf("stale upload should be rejected: %d %s (%v)", response.Code, response.Body.String(), err)
	}
	for _, root := range []string{first, second} {
		if _, err := os.Stat(filepath.Join(root, "upload.txt")); !os.IsNotExist(err) {
			t.Fatalf("stale upload wrote a file: %v", err)
		}
	}
	if response := write("second"); response.Code != http.StatusOK {
		t.Fatalf("upload to the current workspace: %d %s", response.Code, response.Body.String())
	}
	if got, err := os.ReadFile(filepath.Join(second, "upload.txt")); err != nil || string(got) != "x" {
		t.Fatalf("current workspace upload: %q (%v)", got, err)
	}

	for _, root := range []string{first, second} {
		if err := os.WriteFile(filepath.Join(root, "same.txt"), []byte("original"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ method, endpoint, body string }{
		{http.MethodDelete, "remove", ""},
		{http.MethodPost, "rename", `{"oldPath":"same.txt","newPath":"renamed.txt"}`},
		{http.MethodPost, "mkdir", `{"path":"stale-dir"}`},
		{http.MethodPut, "write", `{"path":"same.txt","content":"changed"}`},
		{http.MethodPut, "write", `{"path":"new.txt","content":"","createOnly":true}`},
		{http.MethodGet, "read", ""},
		{http.MethodGet, "stat", ""},
		{http.MethodGet, "raw", ""},
		{http.MethodPost, "download-ticket", `{"path":"same.txt"}`},
		{http.MethodGet, "sqlite/tables", ""},
		{http.MethodGet, "search", ""},
	} {
		response := httptest.NewRecorder()
		url := fsURL + tc.endpoint + conversation + "&workspaceId=first&path=same.txt&query=same"
		router.ServeHTTP(response, httptest.NewRequest(tc.method, url, bytes.NewBufferString(tc.body)))
		failure.Code = ""
		if err := json.Unmarshal(response.Body.Bytes(), &failure); response.Code != http.StatusConflict || err != nil || failure.Code != "workspace_changed" {
			t.Fatalf("stale %s %s: %d %s (%v)", tc.method, tc.endpoint, response.Code, response.Body.String(), err)
		}
	}
	for _, root := range []string{first, second} {
		if got, err := os.ReadFile(filepath.Join(root, "same.txt")); err != nil || string(got) != "original" {
			t.Fatalf("stale operation changed the file: %q (%v)", got, err)
		}
		for _, name := range []string{"renamed.txt", "new.txt", "stale-dir"} {
			if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
				t.Fatalf("stale operation created %s: %v", name, err)
			}
		}
	}
	reading := httptest.NewRecorder()
	router.ServeHTTP(reading, httptest.NewRequest(http.MethodGet, fsURL+"read"+conversation+"&workspaceId=second&path=same.txt", nil))
	if reading.Code != http.StatusOK {
		t.Fatalf("read from the current workspace: %d %s", reading.Code, reading.Body.String())
	}
}
