package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// registerFSRoutes 添加文件系统 API 端点到路由。
func (s *Server) registerFSRoutes(r chi.Router) {
	r.Route("/api/projects/{projectID}/fs", func(r chi.Router) {
		// 读取操作（无需 workspace lease）
		r.Get("/tree", s.fsReadDir)
		r.Get("/read", s.fsReadFile)
		r.Get("/stat", s.fsStat)
		if s.config.Mode == "desktop-api" && s.config.SessionToken != "" {
			r.Get("/explorer-path", s.fsExplorerPath)
			r.Get("/download-plan", s.fsDownloadPlan)
			r.Get("/download-item", s.fsDownloadItem)
		}
		r.Get("/raw", s.fsRawFile)
		r.Get("/download", s.fsDownloadFile)
		r.Post("/download-ticket", s.fsCreateDownloadTicket)
		r.Get("/search", s.fsSearch)
		r.Get("/move-result", s.fsMoveResult)
		r.Get("/sqlite/tables", s.fsSQLiteTables)
		r.Get("/sqlite/schema", s.fsSQLiteSchema)
		r.Get("/sqlite/rows", s.fsSQLiteRows)

		// 写入操作（需 workspace lease）
		r.Put("/write", s.fsWriteFile)
		r.Post("/mkdir", s.fsMkdir)
		r.Delete("/remove", s.fsRemove)
		r.Post("/rename", s.fsRename)
		r.Post("/move", s.fsMove)
	})
}

const downloadTicketTTL = time.Minute

type downloadTicketPayload struct {
	ProjectID      string `json:"projectId"`
	WorkspaceID    string `json:"workspaceId"`
	ConversationID string `json:"conversationId,omitempty"`
	Path           string `json:"path"`
	ExpiresAt      int64  `json:"expiresAt"`
}

// validDownloadTicket permits a short-lived, path-bound download navigation.
// It is intentionally restricted to GET downloads because browser navigations
// cannot attach the desktop session header.
func (s *Server) validDownloadTicket(r *http.Request) bool {
	payload, ok := s.downloadTicketPayload(r)
	return ok && payload.WorkspaceID != ""
}

func (s *Server) downloadTicketPayload(r *http.Request) (downloadTicketPayload, bool) {
	const prefix = "/api/projects/"
	const suffix = "/fs/download"
	if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, prefix) || !strings.HasSuffix(r.URL.Path, suffix) {
		return downloadTicketPayload{}, false
	}
	projectID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix), suffix)
	if projectID == "" || strings.Contains(projectID, "/") {
		return downloadTicketPayload{}, false
	}
	parts := strings.Split(r.URL.Query().Get("ticket"), ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return downloadTicketPayload{}, false
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return downloadTicketPayload{}, false
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return downloadTicketPayload{}, false
	}
	mac := hmac.New(sha256.New, []byte(s.config.SessionToken))
	_, _ = mac.Write(payloadBytes)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return downloadTicketPayload{}, false
	}
	var payload downloadTicketPayload
	if json.Unmarshal(payloadBytes, &payload) != nil {
		return downloadTicketPayload{}, false
	}
	valid := payload.ExpiresAt >= time.Now().UTC().Unix() && payload.ProjectID == projectID && payload.ConversationID == r.URL.Query().Get("conversationId") && payload.Path == r.URL.Query().Get("path")
	return payload, valid
}

func (s *Server) issueDownloadTicket(projectID, workspaceID, conversationID, path string) (string, error) {
	payloadBytes, err := json.Marshal(downloadTicketPayload{ProjectID: projectID, WorkspaceID: workspaceID, ConversationID: conversationID, Path: path, ExpiresAt: time.Now().UTC().Add(downloadTicketTTL).Unix()})
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, []byte(s.config.SessionToken))
	_, _ = mac.Write(payloadBytes)
	return base64.RawURLEncoding.EncodeToString(payloadBytes) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// getFilesystem 根据项目的 runner 类型返回对应的 Filesystem 实现。
func (s *Server) getFilesystem(r *http.Request) (Filesystem, error) {
	fs, _, err := s.getFilesystemWithWorkspace(r)
	return fs, err
}

var errFSWorkspaceChanged = errors.New("工作区已切换，请刷新文件树后重试。")

func (s *Server) resolveFSWorkspace(r *http.Request) (resolvedConversationWorkspace, error) {
	workspace, err := s.resolveRequestWorkspaceFromRequest(r)
	if err != nil {
		return resolvedConversationWorkspace{}, err
	}
	query := r.URL.Query()
	if expected := query.Get("workspaceId"); expected != "" && expected != workspace.Workspace.ID {
		return resolvedConversationWorkspace{}, errFSWorkspaceChanged
	}
	if expected := query.Get("expectedRunner"); expected != "" && expected != workspace.Project.Runner {
		return resolvedConversationWorkspace{}, errFSWorkspaceChanged
	}
	if expected := query.Get("expectedWorkspacePath"); expected != "" && expected != workspace.Workspace.Path {
		return resolvedConversationWorkspace{}, errFSWorkspaceChanged
	}
	return workspace, nil
}

func (s *Server) getFilesystemWithWorkspace(r *http.Request) (Filesystem, string, error) {
	workspace, err := s.resolveFSWorkspace(r)
	if err != nil {
		return nil, "", err
	}
	fs, err := s.filesystemForWorkspace(r.Context(), workspace)
	return fs, workspace.Workspace.ID, err
}

func (s *Server) filesystemForWorkspace(ctx context.Context, workspace resolvedConversationWorkspace) (Filesystem, error) {
	fs, err := s.workspaceFilesystemSource(workspace)
	if err != nil {
		return nil, err
	}
	if err := resolveFilesystemRoot(ctx, fs); err != nil {
		return nil, err
	}
	return fs, nil
}

func (s *Server) workspaceFilesystemSource(workspace resolvedConversationWorkspace) (Filesystem, error) {
	project := workspace.Project

	if isLocalRunnerID(project.Runner) || project.Runner == "wsl-local" {
		// wsl-local 项目路径为 UNC（\\wsl$\...），Go 的 os 直读，复用 LocalFilesystem。
		return &LocalFilesystem{
			allowedRoot: s.config.AllowedRoot,
			projectPath: workspace.Workspace.Path,
		}, nil
	}

	// SSH runner
	runner, ok := s.runnerRegistry.get(project.Runner)
	if !ok {
		return nil, &runnerOfflineError{RunnerID: project.Runner}
	}
	sshR, ok := runner.(*sshRunner)
	if !ok {
		return nil, errors.New("runner 不是 SSH 类型")
	}
	return &SFTPFilesystem{
		client:   sshR.client,
		rootPath: workspace.Workspace.Path,
	}, nil
}

func resolveFilesystemRoot(ctx context.Context, fs Filesystem) error {
	remote, ok := fs.(*SFTPFilesystem)
	if !ok {
		return nil
	}
	rootPath, err := remote.canonicalRoot(ctx)
	if err != nil {
		return err
	}
	remote.rootPath = rootPath
	return nil
}

// runnerOfflineError 表示 SSH runner 离线。
type runnerOfflineError struct {
	RunnerID string
}

func (e *runnerOfflineError) Error() string {
	return "runner 离线"
}

// ─── 读取操作 ───────────────────────────────────────────────────────────────

func fsListingContext(r *http.Request) context.Context {
	ctx := r.Context()
	query := r.URL.Query()
	if query.Get("includeAbsolutePath") == "true" {
		ctx = context.WithValue(ctx, fsAbsolutePathContextKey{}, true)
	}
	if query.Get("pathSeparator") == "slash" {
		ctx = context.WithValue(ctx, fsSlashPathsContextKey{}, true)
	}
	return ctx
}

func (s *Server) fsReadDir(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("workspaceOnly") == "true" {
		workspace, err := s.resolveFSWorkspace(r)
		if err != nil {
			s.writeFSError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"entries": []FileEntry{}, "workspaceId": workspace.Workspace.ID})
		return
	}
	path := r.URL.Query().Get("path")
	// depth 缺省为 1，与加入这个参数之前完全一致：桌面端不传它，拿到的仍是扁平的
	// 一层 entries。手机端显式传 depth（默认 3）拿带 children 的子树，把"每个目录
	// 一次往返"压成"每棵树一次"。
	depth, err := fsTreeDepth(r.URL.Query().Get("depth"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	fs, workspaceID, err := s.getFilesystemWithWorkspace(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	budget := &fsTreeBudget{remaining: fsTreeMaxTotalEntry}
	ctx := fsListingContext(r)
	var entries []FileEntry
	if depth <= 1 {
		// 单层：不走忽略名单。桌面端一直看得到 node_modules，静默改掉它的可见范围
		// 是越权改行为 —— 需要裁剪的是手机端那棵树，不是这一层。
		entries, err = fs.ReadDir(ctx, path)
	} else {
		entries, err = readTree(ctx, fs, path, depth, budget)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if entries == nil {
		entries = []FileEntry{}
	}
	result := map[string]any{
		"entries":     entries,
		"truncated":   budget.truncated,
		"skippedDirs": budget.skipped,
	}
	if r.URL.Query().Get("includeAbsolutePath") == "true" || r.URL.Query().Get("includeWorkspaceId") == "true" {
		result["workspaceId"] = workspaceID
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) fsReadFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path 参数必填"))
		return
	}
	fs, err := s.getFilesystem(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	content, err := fs.ReadFile(r.Context(), path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if _, local := fs.(*LocalFilesystem); local && r.URL.Query().Get("pathSeparator") == "slash" {
		content.Stat.Path = filepath.ToSlash(content.Stat.Path)
	}
	writeJSON(w, http.StatusOK, content)
}

func (s *Server) fsStat(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path 参数必填"))
		return
	}
	fs, err := s.getFilesystem(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	info, err := fs.Stat(r.Context(), path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if _, local := fs.(*LocalFilesystem); local && r.URL.Query().Get("pathSeparator") == "slash" {
		info.Path = filepath.ToSlash(info.Path)
	}
	writeJSON(w, http.StatusOK, info)
}

// fsExplorerPath resolves a right-clicked entry against the active local workspace.
func (s *Server) fsExplorerPath(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if !filepath.IsLocal(path) {
		writeError(w, http.StatusBadRequest, errors.New("资源管理器只支持工作区内的相对路径。"))
		return
	}
	workspace, err := s.resolveRequestWorkspaceFromRequest(r)
	if err != nil {
		writeProjectResolveError(w, err)
		return
	}
	if !isLocalRunnerID(workspace.Project.Runner) && workspace.Project.Runner != "wsl-local" {
		writeError(w, http.StatusBadRequest, errors.New("该项目无法在本机资源管理器中打开。"))
		return
	}
	if r.URL.Query().Get("workspaceId") != workspace.Workspace.ID {
		writeError(w, http.StatusConflict, errors.New("工作区已切换，请刷新文件树后重试。"))
		return
	}
	fs := &LocalFilesystem{projectPath: workspace.Workspace.Path}
	// 未安装 WSL 时不要碰 UNC：下面的 os.OpenRoot / os.Lstat 会触发 9P 服务拉起
	// wsl.exe 安装提示（见 errWSLUncHostAccess）。
	if err := guardWSLUncHostAccess(workspace.Workspace.Path); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// Keep the final component so Explorer can select a link itself.
	absPath, err := fs.resolveMutationPath(path)
	if err == nil && isWSLUncPath(fs.projectPath) {
		// UNC resolution is lexical. Check the parent through a scoped root.
		// WSL links can only be inspected reliably with a direct Lstat.
		var root *os.Root
		root, err = os.OpenRoot(wslUncNormalize(fs.projectPath))
		if err == nil {
			defer root.Close()
			_, err = root.Stat(filepath.Dir(filepath.Clean(path)))
		}
	}
	var info os.FileInfo
	if err == nil {
		info, err = os.Lstat(absPath)
	}
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, errors.New("文件或文件夹已不存在。"))
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// Windows junctions and WSL links can appear as irregular to Go. The
	// desktop host checks their type again before opening or selecting them.
	if !filepath.IsAbs(absPath) || (!info.IsDir() && !info.Mode().IsRegular() && info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0) {
		writeError(w, http.StatusBadRequest, errors.New("无法在资源管理器中定位此条目。"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"absolutePath": absPath, "isDir": info.IsDir()})
}

func (s *Server) fsRawFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path 参数必填"))
		return
	}
	fs, err := s.getFilesystem(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	stream, info, err := fs.OpenRead(r.Context(), path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	defer stream.Close()
	// 仅对图片类型响应原始内容
	if !strings.HasPrefix(info.MimeType, "image/") {
		writeError(w, http.StatusUnsupportedMediaType, errors.New("仅支持图片类型的原始内容访问"))
		return
	}
	w.Header().Set("Content-Type", info.MimeType)
	w.Header().Set("Cache-Control", "no-cache")
	if info.Size >= 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size))
	}
	// SVG 可包含 <script>，强制下载而非内联显示
	if info.MimeType == "image/svg+xml" {
		w.Header().Set("Content-Disposition", contentDispositionFilename(path))
	}
	if _, err := io.Copy(w, stream); err != nil {
		return
	}
}

func (s *Server) fsDownloadFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path 参数必填"))
		return
	}
	workspace, err := s.resolveFSWorkspace(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	if r.URL.Query().Get("ticket") != "" {
		payload, valid := s.downloadTicketPayload(r)
		if !valid || payload.WorkspaceID != workspace.Workspace.ID {
			writeError(w, http.StatusUnauthorized, errors.New("download ticket does not match the active workspace"))
			return
		}
	}
	fs, err := s.filesystemForWorkspace(r.Context(), workspace)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	stream, info, err := fs.OpenRead(r.Context(), path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	defer stream.Close()
	contentType := info.MimeType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", contentDispositionFilename(path))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if info.Size >= 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size))
	}
	if _, err := io.Copy(w, stream); err != nil {
		return
	}
}

func (s *Server) fsCreateDownloadTicket(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Path string `json:"path"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path parameter is required"))
		return
	}
	workspace, err := s.resolveFSWorkspace(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	fs, err := s.filesystemForWorkspace(r.Context(), workspace)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	info, err := fs.Stat(r.Context(), input.Path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if info.IsDir {
		writeError(w, http.StatusBadRequest, errors.New("path is a directory"))
		return
	}
	ticket, err := s.issueDownloadTicket(chi.URLParam(r, "projectID"), workspace.Workspace.ID, workspace.ConversationID, input.Path)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	query := "path=" + url.QueryEscape(input.Path) + "&ticket=" + url.QueryEscape(ticket)
	if workspace.ConversationID != "" {
		query += "&conversationId=" + url.QueryEscape(workspace.ConversationID)
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": "/api/projects/" + chi.URLParam(r, "projectID") + "/fs/download?" + query})
}

func contentDispositionFilename(path string) string {
	base := filepath.Base(path)
	safeName := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, base)
	if safeName == "" || safeName == "." {
		safeName = "download"
	}
	value := "attachment; filename=" + safeName
	// filename= 只保留 ASCII；合法的非 ASCII 文件名额外按 RFC 5987 给出 filename*，
	// 否则浏览器直接打开下载地址时会把中文名保存成一串下划线。非法 UTF-8 文件名
	// 无法用 UTF-8'' 正确表达，继续走 ASCII 兜底。
	if utf8.ValidString(base) && strings.IndexFunc(base, func(r rune) bool { return r > 0x7f }) >= 0 {
		value += "; filename*=UTF-8''" + encodeRFC5987Value(base)
	}
	return value
}

// encodeRFC5987Value 保留 RFC 5987 的 attr-char，其余字节（含 UTF-8 多字节）按 %XX 转义。
func encodeRFC5987Value(value string) string {
	const attrChars = "!#$&+-.^_`|~"
	var builder strings.Builder
	builder.Grow(len(value))
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(attrChars, c) >= 0 {
			builder.WriteByte(c)
			continue
		}
		builder.WriteString(fmt.Sprintf("%%%02X", c))
	}
	return builder.String()
}

func (s *Server) fsSearch(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("query")
	if query == "" {
		writeError(w, http.StatusBadRequest, errors.New("query 参数必填"))
		return
	}
	path := r.URL.Query().Get("path")
	fs, workspaceID, err := s.getFilesystemWithWorkspace(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	entries, err := fs.Search(fsListingContext(r), path, query)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if entries == nil {
		entries = []FileEntry{}
	}
	result := map[string]any{"entries": entries}
	if r.URL.Query().Get("includeAbsolutePath") == "true" || r.URL.Query().Get("includeWorkspaceId") == "true" {
		result["workspaceId"] = workspaceID
	}
	writeJSON(w, http.StatusOK, result)
}

// ─── 写入操作 ───────────────────────────────────────────────────────────────

func (s *Server) fsWriteFile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path            string          `json:"path"`
		WorkspaceID     string          `json:"workspaceId"`
		Content         json.RawMessage `json:"content"`
		Encoding        string          `json:"encoding"`
		ExpectedVersion string          `json:"expectedVersion"`
		CreateOnly      bool            `json:"createOnly"`
	}
	if !decode(w, r, &req) {
		return
	}
	workspace, err := s.resolveFSWorkspace(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	if req.WorkspaceID != "" && req.WorkspaceID != workspace.Workspace.ID {
		s.writeFSError(w, errFSWorkspaceChanged)
		return
	}
	if req.Path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path 必填"))
		return
	}
	value, err := decodeFSWriteContent(req.Content)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var content []byte
	switch req.Encoding {
	case "": // 兼容现有的文本编辑、新建调用。
		if strings.IndexByte(value, 0) >= 0 {
			writeError(w, http.StatusBadRequest, errors.New("无法保存含 NUL 字节的文本"))
			return
		}
		content = []byte(value)
	case "base64":
		if len(value) > base64.StdEncoding.EncodedLen(maxFileSize) {
			writeError(w, http.StatusBadRequest, errors.New("文件过大，最大支持 10 MiB"))
			return
		}
		content, err = base64.StdEncoding.Strict().DecodeString(value)
		if err != nil {
			writeError(w, http.StatusBadRequest, errors.New("文件内容不是有效的 base64"))
			return
		}
	default:
		writeError(w, http.StatusBadRequest, errors.New("不支持的文件内容编码"))
		return
	}
	if len(content) > maxFileSize {
		writeError(w, http.StatusBadRequest, fmt.Errorf("内容过大（%d 字节），最大支持 10 MiB", len(content)))
		return
	}
	// 使用已校验的工作区快照取得写入租约并解析文件系统。
	key := workspaceLeaseKey(workspace.Project, workspace.Workspace)
	release, ok := s.acquireWorkspace(key, "fs:"+uuid.NewString())
	if !ok {
		writeError(w, http.StatusConflict, s.workspaceOccupiedError(key))
		return
	}
	defer release()
	fs, err := s.filesystemForWorkspace(r.Context(), workspace)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	options := fileWriteOptions{
		expectedVersion: req.ExpectedVersion,
		createOnly:      req.CreateOnly,
		textEdit:        req.Encoding == "" && !req.CreateOnly,
	}
	if err := fs.WriteFile(r.Context(), req.Path, content, options); err != nil {
		if errors.Is(err, errFileVersionConflict) || errors.Is(err, errFileAlreadyExists) {
			writeError(w, http.StatusConflict, err)
			return
		}
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": contentVersion(content)})
}

func decodeFSWriteContent(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", errors.New("content 必须是字符串")
	}
	if !utf8.Valid(raw) {
		return "", errors.New("文件内容包含无效 UTF-8 字节")
	}
	var content string
	if err := json.Unmarshal(raw, &content); err != nil {
		return "", err
	}
	if strings.ContainsRune(content, utf8.RuneError) && !validFileContentSurrogates(raw) {
		return "", errors.New("文件内容包含未配对的 Unicode 代理项")
	}
	return content, nil
}

// JSON 解析器已校验转义语法。这里检查 UTF-16 转义是否成对，
// 否则 encoding/json 会静默替换成 U+FFFD。
func validFileContentSurrogates(raw []byte) bool {
	var highPending bool
	for {
		next := bytes.IndexByte(raw, '\\')
		if next < 0 {
			return !highPending
		}
		raw = raw[next+1:]
		if highPending && (next != 0 || raw[0] != 'u') {
			return false
		}
		if raw[0] != 'u' {
			raw = raw[1:]
			continue
		}
		code, _ := strconv.ParseUint(string(raw[1:5]), 16, 16)
		raw = raw[5:]
		if highPending {
			if code < 0xdc00 || code > 0xdfff {
				return false
			}
			highPending = false
		} else if utf16.IsSurrogate(rune(code)) {
			if code >= 0xdc00 {
				return false
			}
			highPending = true
		}
	}
}

func (s *Server) fsMkdir(w http.ResponseWriter, r *http.Request) {
	workspace, err := s.resolveFSWorkspace(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	release, ok := s.acquireWorkspace(workspaceLeaseKey(workspace.Project, workspace.Workspace), "fs:"+uuid.NewString())
	if !ok {
		writeError(w, http.StatusConflict, s.workspaceOccupiedError(workspaceLeaseKey(workspace.Project, workspace.Workspace)))
		return
	}
	defer release()

	fs, err := s.filesystemForWorkspace(r.Context(), workspace)
	if err != nil {
		s.writeFSError(w, err)
		return
	}

	var req struct {
		Path string `json:"path"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path 必填"))
		return
	}

	if err := fs.Mkdir(r.Context(), req.Path); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) fsRemove(w http.ResponseWriter, r *http.Request) {
	workspace, err := s.resolveFSWorkspace(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	release, ok := s.acquireWorkspace(workspaceLeaseKey(workspace.Project, workspace.Workspace), "fs:"+uuid.NewString())
	if !ok {
		writeError(w, http.StatusConflict, s.workspaceOccupiedError(workspaceLeaseKey(workspace.Project, workspace.Workspace)))
		return
	}
	defer release()

	fs, err := s.filesystemForWorkspace(r.Context(), workspace)
	if err != nil {
		s.writeFSError(w, err)
		return
	}

	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path 参数必填"))
		return
	}

	if err := fs.Remove(r.Context(), path); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) fsRename(w http.ResponseWriter, r *http.Request) {
	workspace, err := s.resolveFSWorkspace(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	release, ok := s.acquireWorkspace(workspaceLeaseKey(workspace.Project, workspace.Workspace), "fs:"+uuid.NewString())
	if !ok {
		writeError(w, http.StatusConflict, s.workspaceOccupiedError(workspaceLeaseKey(workspace.Project, workspace.Workspace)))
		return
	}
	defer release()

	fs, err := s.filesystemForWorkspace(r.Context(), workspace)
	if err != nil {
		s.writeFSError(w, err)
		return
	}

	var req struct {
		OldPath   string   `json:"oldPath"`
		NewPath   string   `json:"newPath"`
		OpenPaths []string `json:"openPaths"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.OldPath == "" || req.NewPath == "" {
		writeError(w, http.StatusBadRequest, errors.New("oldPath 和 newPath 必填"))
		return
	}

	// 安全检查：路径组件不能包含 ..
	for _, p := range []string{req.OldPath, req.NewPath} {
		for _, part := range strings.Split(p, "/") {
			if part == ".." {
				writeError(w, http.StatusBadRequest, errors.New("路径不能包含 .."))
				return
			}
		}
	}
	// 确保新路径在同一目录下（防止移动到项目外）
	oldDir := filepath.Dir(req.OldPath)
	newDir := filepath.Dir(req.NewPath)
	if oldDir != newDir {
		writeError(w, http.StatusBadRequest, errors.New("只能在同一目录下重命名"))
		return
	}

	if local, ok := fs.(*LocalFilesystem); ok && len(req.OpenPaths) > 0 && req.OldPath != req.NewPath {
		parent, err := local.resolvePath(oldDir)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if directoryIgnoresPathCase(parent) {
			depth := strings.Count(req.NewPath, "/") + 1
			newName := filepath.Base(req.NewPath)
			for _, openPath := range req.OpenPaths {
				openParts := strings.SplitN(openPath, "/", depth+1)
				if len(openParts) < depth || !strings.EqualFold(openParts[depth-1], newName) {
					continue
				}
				openParent := filepath.Dir(strings.Join(openParts[:depth], "/"))
				if openParent != oldDir {
					resolved, err := local.resolvePath(openParent)
					if err != nil || resolved != parent {
						continue
					}
				}
				writeJSON(w, http.StatusConflict, map[string]string{
					"error": "目标路径下仍有打开的文件，请先关闭对应标签再重命名。",
					"code":  "file_tab_conflict",
				})
				return
			}
		}
	}

	if err := fs.Rename(r.Context(), req.OldPath, req.NewPath); err != nil {
		if errors.Is(err, errFileAlreadyExists) {
			writeError(w, http.StatusConflict, err)
			return
		}
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ─── 辅助方法 ───────────────────────────────────────────────────────────────

// writeFSError 处理 Filesystem 相关错误，区分 runner 离线和其他错误。
func (s *Server) writeFSError(w http.ResponseWriter, err error) {
	if errors.Is(err, errFSWorkspaceChanged) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "workspace_changed"})
		return
	}
	if offline, ok := err.(*runnerOfflineError); ok {
		// code 是给客户端的稳定判据；error 那句英文留着当兼容（旧客户端按它匹配）。
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":    "runner_offline",
			"code":     "runner_offline",
			"runnerId": offline.RunnerID,
		})
		return
	}
	// "项目不存在"落到这里时曾经被报成 400「请求参数无效」—— 那是在指责用户把参数写错了，
	// 而真实情况是项目已经没了（同一个判据见 writeProjectResolveError）。
	if errors.Is(err, sql.ErrNoRows) {
		writeMissingProject(w)
		return
	}
	writeError(w, http.StatusBadRequest, err)
}
