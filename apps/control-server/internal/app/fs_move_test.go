package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

func TestFSMoveBatchAndUndo(t *testing.T) {
	s := newTestServer(t)
	root := t.TempDir()
	for _, dir := range []string{"src/nested", "dest"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name, value string) {
		t.Helper()
		content, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(content) != value {
			t.Fatalf("%s = %q, %v; want %q", name, content, err, value)
		}
	}
	write("src/nested/draft.txt", "draft")
	write("src/collision.txt", "source")
	write("dest/collision.txt", "existing")
	if _, err := s.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'wsl-local','main',1,?)`, root, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	router := s.routes()
	tree := httptest.NewRecorder()
	router.ServeHTTP(tree, httptest.NewRequest(http.MethodGet, "/api/projects/project/fs/tree?path=src&includeWorkspaceId=true&pathSeparator=slash", nil))
	var listing struct {
		WorkspaceID string      `json:"workspaceId"`
		Entries     []FileEntry `json:"entries"`
	}
	if err := json.Unmarshal(tree.Body.Bytes(), &listing); tree.Code != http.StatusOK || err != nil || listing.WorkspaceID == "" || len(listing.Entries) == 0 || listing.Entries[0].Path != "src/nested" {
		t.Fatalf("bad tree response: %d %s", tree.Code, tree.Body.String())
	}
	previewPath := filepath.Join("src", "nested", "draft.txt")
	if filepath.Separator == '\\' && directoryIgnoresPathCase(filepath.Join(root, "src", "nested")) {
		previewPath = filepath.Join("src", "nested", "DRAFT.TXT")
	}
	previewQuery := "?path=" + url.QueryEscape(previewPath) + "&pathSeparator=slash"
	previewStat := httptest.NewRecorder()
	router.ServeHTTP(previewStat, httptest.NewRequest(http.MethodGet, "/api/projects/project/fs/stat"+previewQuery, nil))
	var stat FileInfo
	if err := json.Unmarshal(previewStat.Body.Bytes(), &stat); err != nil || previewStat.Code != http.StatusOK || stat.Path != "src/nested/draft.txt" {
		t.Fatalf("desktop stat returned an inconsistent path: %d %s", previewStat.Code, previewStat.Body.String())
	}
	previewRead := httptest.NewRecorder()
	router.ServeHTTP(previewRead, httptest.NewRequest(http.MethodGet, "/api/projects/project/fs/read"+previewQuery, nil))
	var file FileContent
	if err := json.Unmarshal(previewRead.Body.Bytes(), &file); err != nil || previewRead.Code != http.StatusOK || file.Stat.Path != stat.Path {
		t.Fatalf("desktop read returned a path different from stat: %d %s", previewRead.Code, previewRead.Body.String())
	}
	postRequest := func(workspaceID, requestID string, moves []fileMove, openPaths ...string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(map[string]any{"requestId": requestID, "moves": moves, "openPaths": openPaths})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/project/fs/move?workspaceId="+url.QueryEscape(workspaceID), bytes.NewReader(body)))
		return response
	}
	post := func(workspaceID string, moves []fileMove, openPaths ...string) *httptest.ResponseRecorder {
		return postRequest(workspaceID, "", moves, openPaths...)
	}
	readResults := func(response *httptest.ResponseRecorder, count int) []fileMoveResult {
		t.Helper()
		var payload struct{ Results []fileMoveResult }
		if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil || response.Code != http.StatusOK || len(payload.Results) != count {
			t.Fatalf("bad move response: %d %s", response.Code, response.Body.String())
		}
		return payload.Results
	}
	move := func(moves []fileMove, openPaths ...string) []fileMoveResult {
		t.Helper()
		return readResults(post(listing.WorkspaceID, moves, openPaths...), len(moves))
	}
	sources := []fileMove{{OldPath: "src/nested", TargetDir: "dest"}, {OldPath: "src/collision.txt", TargetDir: "dest"}}
	if got := post("stale", sources); got.Code != http.StatusConflict {
		t.Fatalf("accepted stale workspace: %d %s", got.Code, got.Body.String())
	}
	if got := move(sources[:1], "dest/nested/expired.txt")[0]; got.Code != "file_tab_conflict" {
		t.Fatalf("accepted existing target tab: %+v", got)
	}
	if got := move([]fileMove{{OldPath: "src/nested", TargetDir: "src"}})[0]; got.Code != "already_in_target" {
		t.Fatalf("same-directory move was not skipped: %+v", got)
	}
	requestID := "63fb1237-3d2d-400f-8a22-b45bfe6fe186"
	resultURL := "/api/projects/project/fs/move-result?requestId=" + requestID + "&workspaceId="
	resultRequest := func(workspaceID string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, resultURL+url.QueryEscape(workspaceID), nil))
		return response
	}
	if got := resultRequest(listing.WorkspaceID); got.Code != http.StatusOK || got.Body.String() != "{\"status\":\"missing\"}\n" {
		t.Fatalf("unknown receipt: %d %s", got.Code, got.Body.String())
	}
	results := readResults(postRequest(listing.WorkspaceID, requestID, sources), len(sources))
	confirmed := readResults(resultRequest(listing.WorkspaceID), len(sources))
	if confirmed[0] != results[0] || confirmed[1] != results[1] {
		t.Fatalf("receipt differs from POST results: %+v, %+v", confirmed, results)
	}
	if got := resultRequest("stale"); got.Code != http.StatusConflict {
		t.Fatalf("stale workspace read a receipt: %d %s", got.Code, got.Body.String())
	}
	if got := postRequest(listing.WorkspaceID, requestID, sources); got.Code != http.StatusConflict {
		t.Fatalf("repeated request was executed: %d %s", got.Code, got.Body.String())
	}
	if results[0].NewPath != "dest/nested" || results[0].Version == "" || results[1].Code != "destination_exists" || results[1].Version == "" {
		t.Fatalf("unexpected move results: %+v", results)
	}
	check("dest/nested/draft.txt", "draft")
	check("src/collision.txt", "source")
	check("dest/collision.txt", "existing")
	if got := move([]fileMove{{OldPath: "src/collision.txt", TargetDir: "missing-dir", Expected: results[1].Version}})[0]; got.Error == "" || got.Code == "source_changed" {
		t.Fatalf("a missing destination was reported as a changed source: %+v", got)
	}
	undo := []fileMove{{OldPath: "dest/nested", TargetDir: "src", Expected: results[0].Version}}
	if err := os.Mkdir(filepath.Join(root, "src", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := move(undo)[0]; got.Code != "destination_exists" {
		t.Fatalf("undo overwrote original path: %+v", got)
	}
	if err := os.Remove(filepath.Join(root, "src", "nested")); err != nil {
		t.Fatal(err)
	}
	if got := move(undo)[0]; got.NewPath != "src/nested" {
		t.Fatalf("undo failed: %+v", got)
	}
	check("src/nested/draft.txt", "draft")
	for _, item := range []fileMove{{OldPath: "src", TargetDir: "src/nested"}, {OldPath: "src", TargetDir: "../other"}, {OldPath: ".", TargetDir: "dest"}} {
		if got := move([]fileMove{item})[0]; got.Error == "" {
			t.Fatalf("accepted invalid move: %+v", item)
		}
	}
	if err := os.Rename(filepath.Join(root, "src", "collision.txt"), filepath.Join(root, "retained-original.txt")); err != nil {
		t.Fatal(err)
	}
	write("src/collision.txt", "replacement")
	if err := os.Remove(filepath.Join(root, "dest", "collision.txt")); err != nil {
		t.Fatal(err)
	}
	retry := fileMove{OldPath: "src/collision.txt", TargetDir: "dest", Expected: results[1].Version}
	if got := move([]fileMove{retry})[0]; got.Code != "source_changed" {
		t.Fatalf("retry moved the replacement: %+v", got)
	}
	check("src/collision.txt", "replacement")
}

func TestFSMoveUndoRejectsReplacedLocalFileWithMatchingMetadata(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "target"), 0o755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "file.txt")
	if err := os.WriteFile(source, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	filesystem := &LocalFilesystem{projectPath: root}
	result := moveFileEntry(context.Background(), filesystem, fileMove{OldPath: "file.txt", TargetDir: "target"}, nil)
	if result.NewPath == "" {
		t.Fatalf("move failed: %+v", result)
	}
	newPath := filepath.Join(root, filepath.FromSlash(result.NewPath))
	info, err := os.Stat(newPath)
	if err != nil {
		t.Fatal(err)
	}
	if localFileMoveVersion(newPath, info) == fileMoveVersion(info) {
		t.Skip("local filesystem exposes no file identity")
	}
	if err := os.Rename(newPath, filepath.Join(root, "retained-original.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newPath, []byte("new"), info.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newPath, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	newInfo, err := os.Stat(newPath)
	if err != nil || fileMoveVersion(newInfo) != fileMoveVersion(info) {
		t.Fatalf("test fixture metadata differs: %v, %v", newInfo, err)
	}
	undo := moveFileEntry(context.Background(), filesystem, fileMove{OldPath: result.NewPath, Expected: result.Version}, nil)
	if undo.Code != "source_changed" {
		t.Fatalf("undo moved the replacement: %+v", undo)
	}
}

func TestFSMoveSFTP(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	handlers := sftp.InMemHandler()
	handlers.FileCmd = dropSFTPMoveReply{FileCmder: handlers.FileCmd, conn: serverConn}
	requestServer := sftp.NewRequestServer(serverConn, handlers)
	go func() { _ = requestServer.Serve() }()
	t.Cleanup(func() { _ = requestServer.Close() })
	client, err := sftp.NewClientPipe(clientConn, clientConn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	for _, dir := range []string{"/project/src/nested", "/project/dest", "/project/dest/existing", "/project/src/existing", "/project/src/unconfirmed", "/outside"} {
		if err := client.MkdirAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Symlink("/outside", "/project/link"); err != nil {
		t.Fatal(err)
	}
	filesystem := &SFTPFilesystem{client: &sshClient{sftpClient: client}, rootPath: "/project"}
	move := func(from, to, expected string) fileMoveResult {
		return moveFileEntry(context.Background(), filesystem, fileMove{OldPath: from, TargetDir: to, Expected: expected}, nil)
	}
	if got := move("src/existing", "dest", ""); got.Code != "destination_exists" {
		t.Fatalf("SFTP conflict: %+v", got)
	}
	if got := move("src/nested", "link", ""); got.Error == "" {
		t.Fatal("SFTP followed a link outside the workspace")
	}
	result := move("src/nested", "dest", "")
	if result.NewPath != "dest/nested" || result.Version == "" {
		t.Fatalf("SFTP move failed: %+v", result)
	}
	if got := move("dest/nested", "", result.Version); got.NewPath != "nested" {
		t.Fatalf("SFTP move back to root failed: %+v", got)
	}
	if got := move("src/unconfirmed", "dest", ""); got.Code != "move_unconfirmed" || got.NewPath != "" {
		t.Fatalf("lost SFTP reply was treated as a settled result: %+v", got)
	}
}

type dropSFTPMoveReply struct {
	sftp.FileCmder
	conn net.Conn
}

func (s dropSFTPMoveReply) Filecmd(request *sftp.Request) error {
	err := s.FileCmder.Filecmd(request)
	if err == nil && request.Method == "Rename" && request.Filepath == "/project/src/unconfirmed" {
		_ = s.conn.Close()
	}
	return err
}

func TestFSMoveWSLUNC(t *testing.T) {
	base := os.Getenv("MILEVIA_TEST_WSL_MOVE_DIR")
	if base == "" {
		t.Skip("set MILEVIA_TEST_WSL_MOVE_DIR to a writable WSL UNC directory")
	}
	root, err := os.MkdirTemp(base, "milevia-file-move-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if !isWSLUncPath(root) {
		t.Fatal("test root is not a WSL UNC directory")
	}
	if err := os.MkdirAll(filepath.Join(root, "src", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	filesystem := &LocalFilesystem{projectPath: root}
	result := moveFileEntry(context.Background(), filesystem, fileMove{OldPath: "src/nested"}, nil)
	if result.NewPath != "nested" {
		t.Fatalf("WSL UNC directory move: %+v", result)
	}
	if got := moveFileEntry(context.Background(), filesystem, fileMove{OldPath: "nested", TargetDir: "src", Expected: result.Version}, nil); got.NewPath != "src/nested" {
		t.Fatalf("WSL UNC undo: %+v", got)
	}
	t.Run("mixed-case directories", func(t *testing.T) {
		if err := os.Mkdir(filepath.Join(root, "src", "Nested"), 0o755); os.IsExist(err) {
			t.Skip("WSL directory is case-insensitive")
		} else if err != nil {
			t.Fatal(err)
		}
		got := moveFileEntry(context.Background(), filesystem, fileMove{OldPath: "src/nested", TargetDir: "src/Nested"}, nil)
		if got.NewPath != "src/Nested/nested" {
			t.Fatalf("case-distinct WSL directory was rejected: %+v", got)
		}
	})
}
