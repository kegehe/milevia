package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pkg/sftp"
)

const (
	downloadPlanLimit    = 50_000
	downloadPlanMaxBytes = 32 << 20 // Keep in sync with the desktop download-plan response limit.
)

var (
	errDownloadSourceChanged = errors.New("源文件已发生变化，请重新下载")
	errDownloadPlanTooLarge  = errors.New("文件夹清单过大，请分批下载")
)

type downloadPlanEntry struct {
	Path    string `json:"path"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	Version string `json:"version,omitempty"`
}

type downloadPlanResponse struct {
	Name    string              `json:"name"`
	Entries []downloadPlanEntry `json:"entries"`
	Skipped int                 `json:"skipped"`
}

type downloadPlanBudget int

func (b *downloadPlanBudget) add(entry downloadPlanEntry) error {
	encoded, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	// Reserve one byte per entry for the commas and the encoder's final newline.
	cost := downloadPlanBudget(len(encoded) + 1)
	if cost > *b {
		return errDownloadPlanTooLarge
	}
	*b -= cost
	return nil
}

type downloadSource struct {
	root   *os.Root
	remote *sftp.Client
	base   string
}

func (s *Server) openDownloadSource(r *http.Request) (downloadSource, error) {
	ctx := r.Context()
	if err := ctx.Err(); err != nil {
		return downloadSource{}, err
	}
	if r.URL.Query().Get("workspaceId") == "" {
		return downloadSource{}, errFSWorkspaceChanged
	}
	workspace, err := s.resolveFSWorkspace(r)
	if err != nil {
		return downloadSource{}, err
	}
	source, err := s.workspaceFilesystemSource(workspace)
	if err != nil {
		return downloadSource{}, err
	}
	if err := ctx.Err(); err != nil {
		return downloadSource{}, err
	}
	switch source := source.(type) {
	case *LocalFilesystem:
		// os.OpenRoot 会直接向 Windows 文件系统下发 UNC 访问。WSL 未安装时，
		// 这会绕过 LocalFilesystem 各方法的 ensureHostAccessible，触发 9P
		// 重定向器拉起 wsl.exe 安装存根并弹出交互式安装提示。
		if err := source.ensureHostAccessible(); err != nil {
			return downloadSource{}, err
		}
		root, err := os.OpenRoot(source.projectPath)
		return downloadSource{root: root}, err
	case *SFTPFilesystem:
		client, err := source.client.getSFTPClient(ctx)
		if err != nil {
			return downloadSource{}, err
		}
		if err := ctx.Err(); err != nil {
			return downloadSource{}, err
		}
		root, err := client.RealPath(source.rootPath)
		if err != nil {
			return downloadSource{}, fmt.Errorf("解析远程根路径失败：%w", err)
		}
		if err := ctx.Err(); err != nil {
			return downloadSource{}, err
		}
		return downloadSource{remote: client, base: root}, nil
	default:
		return downloadSource{}, errors.New("工作区不支持下载")
	}
}

func (s downloadSource) close() {
	if s.root != nil {
		_ = s.root.Close()
	}
}

func (s downloadSource) validPath(name string) bool {
	if name == "." || !fs.ValidPath(name) || strings.ContainsRune(name, 0) {
		return false
	}
	// SFTP paths use '/' even when a literal '\' or ':' occurs in a name.
	// Keep both characters out of local Windows path handling.
	return s.remote != nil || !strings.ContainsAny(name, "\\:")
}

func downloadable(info fs.FileInfo) bool {
	return info.Mode()&os.ModeSymlink == 0 && (info.IsDir() || info.Mode().IsRegular())
}

func downloadVersion(info fs.FileInfo) string {
	return fmt.Sprintf("%x-%x", info.Size(), info.ModTime().UnixNano())
}

func (s downloadSource) version(name string, info fs.FileInfo) string {
	if s.root != nil {
		// Use the platform's file identity as well as its metadata to detect
		// same-size replacements that preserve the modification time.
		return localFileMoveVersion(filepath.Join(s.root.Name(), filepath.FromSlash(name)), info)
	}
	if s.remote != nil {
		// A workspace's registered path can resolve to a different directory
		// between choosing a destination and opening the first file.
		return contentVersion([]byte(s.base)) + "-" + downloadVersion(info)
	}
	return downloadVersion(info)
}

type downloadFile interface {
	io.ReaderAt
	io.Closer
	Stat() (fs.FileInfo, error)
}

type checkedDownloadReader struct {
	ctx     context.Context
	file    downloadFile
	size    int64
	version string
}

func (r checkedDownloadReader) ReadAt(p []byte, offset int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.file.ReadAt(p, offset)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	if n > 0 && offset+int64(n) == r.size {
		// Withhold the final bytes if an in-place edit was observed. The short
		// HTTP body then prevents the desktop client from committing the download.
		info, statErr := r.file.Stat()
		if statErr != nil {
			return 0, statErr
		}
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		if downloadVersion(info) != r.version {
			return 0, errDownloadSourceChanged
		}
	}
	return n, err
}

func (s downloadSource) checkRemotePath(ctx context.Context, expected string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	actual, err := s.remote.RealPath(expected)
	if err != nil {
		return err
	}
	if actual != expected {
		return errDownloadSourceChanged
	}
	return ctx.Err()
}

func (s downloadSource) checkedInfo(ctx context.Context, name string) (fs.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !s.validPath(name) {
		return nil, errors.New("下载路径无效")
	}
	if s.remote != nil {
		expected := path.Join(s.base, name)
		info, err := s.remote.Lstat(expected)
		if err != nil {
			return nil, err
		}
		if !downloadable(info) {
			return nil, errors.New("仅支持下载普通文件和文件夹")
		}
		// RealPath also checks each ancestor; an alias must never resolve to another path.
		if err := s.checkRemotePath(ctx, expected); err != nil {
			return nil, err
		}
		return info, nil
	}
	var prefix string
	var info fs.FileInfo
	for _, part := range strings.Split(name, "/") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		prefix = path.Join(prefix, part)
		var err error
		info, err = s.root.Lstat(filepath.FromSlash(prefix))
		if err != nil {
			return nil, err
		}
		if !downloadable(info) {
			return nil, errors.New("仅支持下载普通文件和文件夹")
		}
	}
	return info, ctx.Err()
}

func (s downloadSource) readDir(ctx context.Context, name string, visit func(fs.FileInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.remote != nil {
		remotePath := path.Join(s.base, name)
		entries, err := s.remote.ReadDirContext(ctx, remotePath)
		if err != nil {
			return err
		}
		if err := s.checkRemotePath(ctx, remotePath); err != nil {
			return err
		}
		for _, entry := range entries {
			if err := visit(entry); err != nil {
				return err
			}
		}
		return nil
	}
	dir, err := s.root.Open(filepath.FromSlash(name))
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := dir.Readdir(128)
		for _, entry := range entries {
			if err := visit(entry); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func buildDownloadPlan(ctx context.Context, source downloadSource, name string, info fs.FileInfo) ([]downloadPlanEntry, int, error) {
	envelope, err := json.Marshal(downloadPlanResponse{
		Name: path.Base(name), Entries: []downloadPlanEntry{}, Skipped: downloadPlanLimit,
	})
	if err != nil {
		return nil, 0, err
	}
	budget := downloadPlanBudget(downloadPlanMaxBytes - len(envelope))
	var pending, entries []downloadPlanEntry
	var discovered, skipped int
	queue := func(relative string, info fs.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if discovered >= downloadPlanLimit {
			return errors.New("文件夹条目过多，请分批下载")
		}
		discovered++
		if !downloadable(info) {
			skipped++
			return nil
		}
		entry := downloadPlanEntry{Path: relative, IsDir: info.IsDir()}
		if !info.IsDir() {
			entry.Size = info.Size()
			entry.Version = source.version(path.Join(name, relative), info)
		}
		if err := budget.add(entry); err != nil {
			return err
		}
		pending = append(pending, entry)
		return nil
	}
	if err := queue("", info); err != nil {
		return nil, skipped, err
	}
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, skipped, err
		}
		last := len(pending) - 1
		entry := pending[last]
		pending[last] = downloadPlanEntry{}
		pending = pending[:last]
		entries = append(entries, entry)
		if !entry.IsDir {
			continue
		}
		dir := path.Join(name, entry.Path)
		if entry.Path != "" {
			if info, err := source.checkedInfo(ctx, dir); err != nil {
				return nil, skipped, err
			} else if !info.IsDir() {
				return nil, skipped, errors.New("目录已发生变化，请刷新后重试")
			}
		}
		// Queue children while reading this directory so no ancestor handle
		// remains open during the next step of the walk.
		firstChild := len(pending)
		err := source.readDir(ctx, dir, func(child fs.FileInfo) error {
			if !downloadable(child) {
				return queue("", child)
			}
			if strings.Contains(child.Name(), "/") || !source.validPath(child.Name()) {
				return errors.New("文件夹包含无法下载的文件名")
			}
			return queue(path.Join(entry.Path, child.Name()), child)
		})
		if err != nil {
			return nil, skipped, err
		}
		slices.Reverse(pending[firstChild:])
	}
	return entries, skipped, nil
}

func (s *Server) fsDownloadPlan(w http.ResponseWriter, r *http.Request) {
	source, err := s.openDownloadSource(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	defer source.close()
	name := r.URL.Query().Get("path")
	info, err := source.checkedInfo(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	entries, skipped, err := buildDownloadPlan(r.Context(), source, name, info)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, downloadPlanResponse{Name: path.Base(name), Entries: entries, Skipped: skipped})
}

func (s *Server) fsDownloadItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	source, err := s.openDownloadSource(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	defer source.close()
	name := r.URL.Query().Get("path")
	info, err := source.checkedInfo(ctx, name)
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("下载路径不是普通文件")
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	expected := r.URL.Query().Get("version")
	if expected == "" || expected != source.version(name, info) {
		writeError(w, http.StatusConflict, errDownloadSourceChanged)
		return
	}
	if ctx.Err() != nil {
		return
	}
	var stream downloadFile
	if source.root != nil {
		stream, err = source.root.Open(filepath.FromSlash(name))
	} else {
		stream, err = source.remote.Open(path.Join(source.base, name))
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	defer stream.Close()
	if source.remote != nil {
		if err := source.checkRemotePath(ctx, path.Join(source.base, name)); err != nil {
			if ctx.Err() != nil {
				return
			}
			writeError(w, http.StatusConflict, errDownloadSourceChanged)
			return
		}
	}
	if ctx.Err() != nil {
		return
	}
	opened, err := stream.Stat()
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if !opened.Mode().IsRegular() || expected != source.version(name, opened) ||
		(source.root != nil && !os.SameFile(info, opened)) {
		writeError(w, http.StatusConflict, errDownloadSourceChanged)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	reader := checkedDownloadReader{ctx: ctx, file: stream, size: opened.Size(), version: downloadVersion(opened)}
	http.ServeContent(w, r, path.Base(name), opened.ModTime(), io.NewSectionReader(reader, 0, opened.Size()))
}
