package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

func TestDesktopDownloadRejectsEditBeforeFinalBytes(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(filename, []byte("abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(filename)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	download := io.NewSectionReader(checkedDownloadReader{
		ctx: context.Background(), file: file, size: info.Size(), version: downloadVersion(info),
	}, 0, info.Size())
	part := make([]byte, 3)
	if _, err := io.ReadFull(download, part); err != nil || string(part) != "abc" {
		t.Fatalf("initial bytes = %q, %v", part, err)
	}
	if err := os.WriteFile(filename, []byte("xyz123"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed := info.ModTime().Add(-time.Hour)
	if err := os.Chtimes(filename, changed, changed); err != nil {
		t.Fatal(err)
	}
	if n, err := download.Read(part); n != 0 || !errors.Is(err, errDownloadSourceChanged) {
		t.Fatalf("changed file sent final bytes: n=%d, err=%v", n, err)
	}
}

func TestDesktopDownloadCancelledReadSkipsFileAndFinalCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	file := downloadCancelFixture{onRead: func() {
		calls++
		cancel()
	}}
	reader := checkedDownloadReader{ctx: ctx, file: file, size: 1}
	buffer := make([]byte, 1)
	// The read itself is already in flight when the connection closes. The
	// final metadata check must not follow it.
	if n, err := reader.ReadAt(buffer, 0); n != 0 || !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("read cancelled in flight: n=%d, err=%v, calls=%d", n, err, calls)
	}
	if n, err := reader.ReadAt(buffer, 0); n != 0 || !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("read started after cancellation: n=%d, err=%v, calls=%d", n, err, calls)
	}
}

type downloadCancelFixture struct {
	downloadFile
	onRead func()
}

func (f downloadCancelFixture) ReadAt(p []byte, _ int64) (int, error) {
	f.onRead()
	return len(p), nil
}

func TestDesktopDownloadPlanBudgetCountsEscapedJSON(t *testing.T) {
	entry := downloadPlanEntry{Path: "dir/<>&\n\"\\file.bin", Size: 42, Version: "fixture-version"}
	value := downloadPlanResponse{Name: "资料<&", Entries: []downloadPlanEntry{}, Skipped: downloadPlanLimit}
	envelope, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	value.Entries = append(value.Entries, entry)
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(value); err != nil {
		t.Fatal(err)
	}
	budget := downloadPlanBudget(body.Len() - len(envelope) - 1)
	if err := budget.add(entry); !errors.Is(err, errDownloadPlanTooLarge) {
		t.Fatalf("escaped JSON exceeded its byte budget: %v", err)
	}
	budget++
	if err := budget.add(entry); err != nil || budget != 0 {
		t.Fatalf("exact byte budget rejected: remaining=%d, err=%v", budget, err)
	}
}

func TestDesktopDownloadPlanDeepTreeListsParentsBeforeChildren(t *testing.T) {
	const depth = 64
	root := t.TempDir()
	leaf := strings.Repeat("d/", depth) + "empty.txt"
	filename := filepath.Join(root, "folder", filepath.FromSlash(leaf))
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "folder", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	handle, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	source := downloadSource{root: handle}
	info, err := source.checkedInfo(context.Background(), "folder")
	if err != nil {
		t.Fatal(err)
	}
	entries, skipped, err := buildDownloadPlan(context.Background(), source, "folder", info)
	if err != nil || skipped != 0 || len(entries) != depth+3 {
		t.Fatalf("deep tree plan: entries=%d, skipped=%d, err=%v", len(entries), skipped, err)
	}
	seen := make(map[string]downloadPlanEntry)
	for _, entry := range entries {
		if entry.Path != "" {
			parent := path.Dir(entry.Path)
			if parent == "." {
				parent = ""
			}
			if !seen[parent].IsDir {
				t.Fatalf("parent of %q was not listed first", entry.Path)
			}
		}
		seen[entry.Path] = entry
	}
	if !seen["empty"].IsDir || seen[leaf].Version == "" || seen[leaf].Size != 0 {
		t.Fatalf("plan lost the empty directory or zero-byte file: %+v, %+v", seen["empty"], seen[leaf])
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if entries, _, err := buildDownloadPlan(ctx, source, "folder", info); !errors.Is(err, context.Canceled) || len(entries) != 0 {
		t.Fatalf("cancelled tree scan: entries=%d, err=%v", len(entries), err)
	}
}

func TestDesktopDownloadPlanAndRange(t *testing.T) {
	const token = "native-download-test"
	root := t.TempDir()
	folder := filepath.Join(root, "资料")
	if err := os.MkdirAll(filepath.Join(folder, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte{0, 1, 2, 0xff}
	if err := os.WriteFile(filepath.Join(folder, "payload.bin"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	link := os.Symlink(t.TempDir(), filepath.Join(folder, "link")) == nil
	server := newDesktopTestServer(t, Config{
		DatabasePath: filepath.Join(t.TempDir(), "milevia.db"),
		AllowedRoot:  root,
		Mode:         "desktop-api",
		SessionToken: token,
	})
	addFilesystemTestProject(t, server, root)
	router := server.routes()
	get := func(endpoint string, query url.Values, key, byteRange string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/projects/files/fs/"+endpoint+"?"+query.Encode(), nil)
		r.Header.Set("X-Milevia-Session", key)
		if byteRange != "" {
			r.Header.Set("Range", byteRange)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	tree := get("tree", url.Values{"includeWorkspaceId": {"true"}}, token, "")
	var listing struct{ WorkspaceID string }
	if tree.Code != http.StatusOK || json.Unmarshal(tree.Body.Bytes(), &listing) != nil || listing.WorkspaceID == "" {
		t.Fatalf("workspace listing: %d %s", tree.Code, tree.Body)
	}
	query := url.Values{"path": {"资料"}, "workspaceId": {listing.WorkspaceID}}
	response := get("download-plan", query, token, "")
	var plan struct {
		Name    string
		Entries []downloadPlanEntry
		Skipped int
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &plan) != nil {
		t.Fatalf("download plan: %d %s", response.Code, response.Body)
	}
	got := make(map[string]downloadPlanEntry)
	for _, entry := range plan.Entries {
		got[entry.Path] = entry
	}
	if plan.Name != "资料" || len(got) != 3 || !got[""].IsDir || !got["empty"].IsDir || got["payload.bin"].Size != int64(len(content)) {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if link && plan.Skipped != 1 {
		t.Fatalf("link was not skipped: %+v", plan)
	}
	query.Set("path", "资料/payload.bin")
	query.Set("version", got["payload.bin"].Version)
	response = get("download-item", query, token, "")
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), content) {
		t.Fatalf("downloaded bytes: %d %x", response.Code, response.Body.Bytes())
	}
	response = get("download-item", query, token, "bytes=2-")
	if response.Code != http.StatusPartialContent || response.Header().Get("Content-Range") != "bytes 2-3/4" || !bytes.Equal(response.Body.Bytes(), content[2:]) {
		t.Fatalf("download range: %d %v %x", response.Code, response.Header(), response.Body.Bytes())
	}
	if response = get("download-item", query, "", ""); response.Code != http.StatusUnauthorized {
		t.Fatalf("download permitted without authentication: %d", response.Code)
	}
	updated := []byte{7, 8, 9, 10}
	filename := filepath.Join(folder, "payload.bin")
	originalFile, err := os.Open(filename)
	if err != nil {
		t.Fatal(err)
	}
	original, err := originalFile.Stat()
	originalFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Keep the original inode/file ID alive so a new file can't reuse it.
	retained := filepath.Join(folder, "retained.bin")
	if err := os.Rename(filename, retained); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, updated, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filename, original.ModTime(), original.ModTime()); err != nil {
		t.Fatal(err)
	}
	replacement, err := os.Stat(filename)
	if err != nil {
		t.Fatal(err)
	}
	if downloadVersion(original) != downloadVersion(replacement) || os.SameFile(original, replacement) {
		t.Fatal("fixture must replace the file identity without changing size or modification time")
	}
	if response = get("download-item", query, token, "bytes=2-"); response.Code != http.StatusConflict {
		t.Fatalf("range read accepted replacement with matching size and timestamp: %d %x", response.Code, response.Body.Bytes())
	}
	if err := os.Remove(filename); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(retained, filename); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, updated, 0o644); err != nil {
		t.Fatal(err)
	}
	changed := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filename, changed, changed); err != nil {
		t.Fatal(err)
	}
	if response = get("download-item", query, token, "bytes=2-"); response.Code != http.StatusConflict {
		t.Fatalf("range mixed with a same-size edit: %d %s", response.Code, response.Body)
	}
	query.Set("workspaceId", "other")
	if response = get("download-item", query, token, ""); response.Code != http.StatusConflict {
		t.Fatalf("download permitted from another workspace: %d %s", response.Code, response.Body)
	}
	query.Set("workspaceId", listing.WorkspaceID)
	for _, invalid := range []string{"../资料/payload.bin", "资料/./payload.bin", "资料\\payload.bin", "资料/payload.bin:stream"} {
		query.Set("path", invalid)
		if response = get("download-item", query, token, ""); response.Code != http.StatusBadRequest {
			t.Fatalf("download permitted for invalid path %q: %d", invalid, response.Code)
		}
	}
	if link {
		query.Set("path", "资料/link")
		if response = get("download-plan", query, token, ""); response.Code != http.StatusBadRequest {
			t.Fatalf("download plan followed a link: %d", response.Code)
		}
	}
}

func TestDesktopDownloadPlanSFTP(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	cancelledCtx, cancelLstat := context.WithCancel(context.Background())
	defer cancelLstat()
	handlers := sftp.InMemHandler()
	lister := &downloadFixtureLister{FileLister: handlers.FileList, cancelLstat: cancelLstat}
	handlers.FileList = lister
	requestServer := sftp.NewRequestServer(serverConn, handlers)
	go func() { _ = requestServer.Serve() }()
	t.Cleanup(func() { _ = requestServer.Close() })
	client, err := sftp.NewClientPipe(clientConn, clientConn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	for _, dir := range []string{"/project/资料/empty", "/outside"} {
		if err := client.MkdirAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	file, err := client.Create("/project/资料/binary")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte{0, 1, 2, 255}); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Symlink("/outside", "/project/资料/link:invalid"); err != nil {
		t.Fatal(err)
	}
	file, err = client.Create("/outside/other.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Symlink("/outside", "/project/资料/alias"); err != nil {
		t.Fatal(err)
	}
	source := downloadSource{remote: client, base: "/project"}
	// The in-memory server cleans paths using the host OS, so on Windows it
	// cannot model a backslash embedded in a Linux name.
	const alternateName = "report:2026?.txt"
	if !source.validPath("report:2026\\draft?.txt") {
		t.Fatal("SFTP path validation rejected a literal backslash")
	}
	alternate, err := client.Create("/project/" + alternateName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alternate.Write([]byte("draft")); err != nil {
		t.Fatal(err)
	}
	if err := alternate.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	alternateInfo, err := source.checkedInfo(ctx, alternateName)
	if err != nil || alternateInfo.Size() != 5 {
		t.Fatalf("valid SFTP filename with Windows-invalid characters: %v, %v", alternateInfo, err)
	}
	alternateEntries, _, err := buildDownloadPlan(context.Background(), source, alternateName, alternateInfo)
	if err != nil || len(alternateEntries) != 1 || alternateEntries[0].Version != source.version(alternateName, alternateInfo) {
		t.Fatalf("SFTP plan for original name: %+v, %v", alternateEntries, err)
	}
	info, err := source.checkedInfo(ctx, "资料")
	if err != nil {
		t.Fatal(err)
	}
	entries, skipped, err := buildDownloadPlan(context.Background(), source, "资料", info)
	if err != nil || len(entries) != 3 || skipped != 2 {
		t.Fatalf("SFTP plan: %+v, skipped=%d, err=%v", entries, skipped, err)
	}
	info, err = source.checkedInfo(ctx, "资料/binary")
	if err != nil || !info.Mode().IsRegular() || info.Size() != 4 {
		t.Fatalf("SFTP file metadata: %v, err=%v", info, err)
	}
	var plannedVersion string
	for _, entry := range entries {
		if entry.Path == "binary" {
			plannedVersion = entry.Version
			break
		}
	}
	otherRoot := downloadSource{remote: client, base: "/another-worktree"}
	if plannedVersion != source.version("资料/binary", info) || plannedVersion == otherRoot.version("资料/binary", info) {
		t.Fatal("download revision does not bind to the selected SFTP root")
	}
	stream, err := client.Open("/project/资料/binary")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	opened, err := stream.Stat()
	if err != nil || downloadVersion(opened) != downloadVersion(info) {
		t.Fatalf("SFTP opened file metadata: %v, err=%v", opened, err)
	}
	reader := checkedDownloadReader{ctx: context.Background(), file: stream, size: opened.Size(), version: downloadVersion(info)}
	data, err := io.ReadAll(io.NewSectionReader(reader, 2, opened.Size()-2))
	if err != nil || !bytes.Equal(data, []byte{2, 255}) {
		t.Fatalf("SFTP range = %x, err=%v", data, err)
	}
	if _, err := source.checkedInfo(ctx, "资料/alias/other.bin"); err == nil {
		t.Fatal("SFTP download followed a linked ancestor")
	}
	lister.redirected.Store(true)
	if err := source.checkRemotePath(ctx, "/project/资料/binary"); !errors.Is(err, errDownloadSourceChanged) {
		t.Fatalf("SFTP accepted a redirected path after opening the file: %v", err)
	}
	cancelledFile, err := client.Create("/project/cancel.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := cancelledFile.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := source.checkedInfo(cancelledCtx, "cancel.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("SFTP did not stop after cancellation during Lstat: %v", err)
	}
	if lister.resolvedCancelledPath.Load() {
		t.Fatal("SFTP sent RealPath after Lstat cancelled the download")
	}
}

type downloadFixtureLister struct {
	sftp.FileLister
	redirected            atomic.Bool
	cancelLstat           context.CancelFunc
	resolvedCancelledPath atomic.Bool
}

func (l *downloadFixtureLister) Lstat(request *sftp.Request) (sftp.ListerAt, error) {
	entries, err := l.FileLister.(sftp.LstatFileLister).Lstat(request)
	if err == nil && request.Filepath == "/project/cancel.bin" {
		l.cancelLstat()
	}
	return entries, err
}

func (l *downloadFixtureLister) RealPath(name string) (string, error) {
	if name == "/project/cancel.bin" {
		l.resolvedCancelledPath.Store(true)
	}
	if l.redirected.Load() && name == "/project/资料/binary" {
		return "/outside/other.bin", nil
	}
	return name, nil
}
