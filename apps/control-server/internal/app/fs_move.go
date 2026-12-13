package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

type fileMove struct {
	OldPath   string `json:"oldPath"`
	TargetDir string `json:"targetDir"`
	Expected  string `json:"expected,omitempty"`
}

type fileMoveResult struct {
	OldPath string `json:"oldPath"`
	NewPath string `json:"newPath,omitempty"`
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
	Code    string `json:"code,omitempty"`
}

var (
	errMoveUnchanged   = errors.New("文件已在目标目录中")
	errMoveIntoSelf    = errors.New("不能将目录移动到自身或子目录")
	errMoveTabOpen     = errors.New("目标路径下有已打开的文件，请先关闭对应标签")
	errMoveChanged     = errors.New("来源文件或文件夹已变化，请刷新后重新选择")
	errMoveUnconfirmed = errors.New("SFTP 连接中断，远端移动结果待确认，请刷新目录核对")
)

func (s *Server) fsMove(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("workspaceId") == "" {
		writeError(w, http.StatusBadRequest, errors.New("移动文件必须指定 workspaceId"))
		return
	}
	workspace, err := s.resolveFSWorkspace(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	var req struct {
		RequestID string     `json:"requestId"`
		Moves     []fileMove `json:"moves"`
		OpenPaths []string   `json:"openPaths"`
	}
	if !decode(w, r, &req) {
		return
	}
	if len(req.Moves) == 0 || len(req.Moves) > 100 {
		writeError(w, http.StatusBadRequest, errors.New("每次可移动 1 到 100 项"))
		return
	}
	var receiptKey fileMoveReceiptKey
	if req.RequestID != "" {
		receiptKey, err = newFileMoveReceiptKey(workspace, req.RequestID)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	key := workspaceLeaseKey(workspace.Project, workspace.Workspace)
	release, ok := s.acquireWorkspace(key, "fs:"+uuid.NewString())
	if !ok {
		writeError(w, http.StatusConflict, s.workspaceOccupiedError(key))
		return
	}
	defer release()
	confirmed, err := s.resolveFSWorkspace(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	if confirmed.Workspace.Path != workspace.Workspace.Path || confirmed.Project.Runner != workspace.Project.Runner ||
		workspaceLeaseKey(confirmed.Project, confirmed.Workspace) != key {
		s.writeFSError(w, errFSWorkspaceChanged)
		return
	}
	filesystem, fsErr := s.workspaceFilesystemSource(confirmed)
	if req.RequestID != "" {
		if remote, ok := filesystem.(*SFTPFilesystem); ok {
			receiptKey.ssh = remote.client.fileMoveLocation()
		} else if fsErr != nil {
			receiptKey.ssh, err = s.savedFileMoveSSHLocation(r.Context(), receiptKey.runner)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
		}
		if err := s.fileMoveReceipts.begin(receiptKey); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		defer s.fileMoveReceipts.clearPending(receiptKey)
	}
	results := make([]fileMoveResult, 0, len(req.Moves))
	if fsErr == nil {
		fsErr = resolveFilesystemRoot(r.Context(), filesystem)
	}
	if fsErr != nil {
		if req.RequestID != "" {
			for _, move := range req.Moves {
				results = append(results, fileMoveResult{OldPath: move.OldPath, Error: fsErr.Error()})
			}
			s.fileMoveReceipts.complete(receiptKey, results)
		}
		s.writeFSError(w, fsErr)
		return
	}
	for _, move := range req.Moves {
		results = append(results, moveFileEntry(r.Context(), filesystem, move, req.OpenPaths))
	}
	if req.RequestID != "" {
		s.fileMoveReceipts.complete(receiptKey, results)
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

func validMovePath(name string, allowRoot bool) bool {
	return (allowRoot && name == "") || (fs.ValidPath(name) && name != "." && !strings.ContainsRune(name, 0))
}

func moveFileEntry(ctx context.Context, filesystem Filesystem, move fileMove, openPaths []string) (result fileMoveResult) {
	result.OldPath = move.OldPath
	err := ctx.Err()
	var version string
	if err == nil {
		version, err = performFileMove(ctx, filesystem, move, openPaths)
	}
	result.Version = version
	if err == nil {
		result.NewPath = path.Join(move.TargetDir, path.Base(move.OldPath))
		return result
	}
	result.Error = err.Error()
	switch {
	case errors.Is(err, errFileAlreadyExists):
		result.Code = "destination_exists"
	case errors.Is(err, errMoveUnchanged):
		result.Code = "already_in_target"
	case errors.Is(err, errMoveUnconfirmed):
		result.Code = "move_unconfirmed"
	case errors.Is(err, errMoveChanged):
		result.Code = "source_changed"
		result.Error = errMoveChanged.Error()
	case errors.Is(err, errMoveTabOpen):
		result.Code = "file_tab_conflict"
	}
	return result
}

func moveSourceError(move fileMove, err error) error {
	if move.Expected != "" && errors.Is(err, fs.ErrNotExist) {
		return errMoveChanged
	}
	return err
}

func performFileMove(ctx context.Context, filesystem Filesystem, move fileMove, openPaths []string) (string, error) {
	if !validMovePath(move.OldPath, false) || !validMovePath(move.TargetDir, true) {
		return "", errors.New("移动路径必须是工作区内的相对路径")
	}
	newPath := path.Join(move.TargetDir, path.Base(move.OldPath))
	if move.OldPath == newPath {
		return "", errMoveUnchanged
	}
	switch f := filesystem.(type) {
	case *LocalFilesystem:
		return f.moveEntry(move, newPath, openPaths)
	case *SFTPFilesystem:
		return f.moveEntry(ctx, move, newPath, openPaths)
	default:
		return "", errors.New("当前工作区不支持移动文件")
	}
}

func moveHasOpenTarget(newPath string, openPaths []string) bool {
	for _, openPath := range openPaths {
		if openPath == newPath || strings.HasPrefix(openPath, newPath+"/") {
			return true
		}
	}
	return false
}

func fileMoveVersion(info fs.FileInfo) string {
	return fmt.Sprintf("%d:%d:%d", info.Mode(), info.Size(), info.ModTime().UnixNano())
}

func moveParentPaths(name string) []string {
	var parents []string
	for index := range len(name) {
		if name[index] == '/' {
			parents = append(parents, name[:index])
		}
	}
	return parents
}

func (f *LocalFilesystem) moveEntry(move fileMove, newPath string, openPaths []string) (string, error) {
	if err := f.ensureHostAccessible(); err != nil {
		return "", err
	}
	if filepath.Separator == '\\' {
		if _, err := filepath.Localize(newPath); err != nil {
			return "", errors.New("移动目标包含无效的 Windows 路径")
		}
		if _, err := filepath.Localize(move.OldPath); err != nil {
			return "", errors.New("移动来源包含无效的 Windows 路径")
		}
		for _, part := range strings.Split(move.OldPath+"/"+move.TargetDir, "/") {
			// Win32 can otherwise reinterpret these components on UNC paths.
			if strings.TrimRight(part, " .") != part {
				return "", errors.New("移动路径包含以空格或点结尾的名称")
			}
		}
	}
	oldPath, err := f.resolveMutationPath(move.OldPath)
	if err != nil {
		return "", moveSourceError(move, err)
	}
	target, err := f.resolveMutationPath(newPath)
	if err != nil {
		return "", err
	}
	if isWSLUncPath(f.projectPath) {
		// UNC resolution is lexical. Check each parent before using it for a move.
		for _, name := range []string{move.OldPath, newPath} {
			for _, parent := range moveParentPaths(name) {
				absolute, err := f.resolvePathUNC(parent)
				if err != nil {
					return "", err
				}
				info, err := os.Lstat(absolute)
				if err != nil {
					if name == move.OldPath {
						err = moveSourceError(move, err)
					}
					return "", err
				}
				if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
					return "", errors.New("WSL 移动路径的父级必须是实际目录")
				}
			}
		}
	}
	if f.isProjectRoot(oldPath) || f.isProjectRoot(target) {
		return "", errors.New("不能移动或替换工作区根目录")
	}
	info, err := os.Lstat(oldPath)
	if err != nil {
		return "", moveSourceError(move, err)
	}
	if oldPath == target {
		return "", errMoveUnchanged
	}
	if info.IsDir() && pathWithin(oldPath, target) {
		// filepath.Rel compares Windows paths case-insensitively. Compare the
		// actual directory when source and destination differ only by case.
		for parent := filepath.Dir(target); pathWithin(oldPath, parent); parent = filepath.Dir(parent) {
			if parent == oldPath {
				return "", errMoveIntoSelf
			}
			parentInfo, err := os.Stat(parent)
			if err != nil {
				return "", err
			}
			if os.SameFile(info, parentInfo) {
				return "", errMoveIntoSelf
			}
		}
	}
	version := localFileMoveVersion(oldPath, info)
	if move.Expected != "" && move.Expected != version {
		return "", errMoveChanged
	}
	if moveHasOpenTarget(newPath, openPaths) {
		return version, errMoveTabOpen
	}
	parent := filepath.Dir(target)
	if directoryIgnoresPathCase(parent) {
		depth := strings.Count(newPath, "/") + 1
		for _, openPath := range openPaths {
			parts := strings.SplitN(openPath, "/", depth+1)
			if len(parts) < depth || !strings.EqualFold(parts[depth-1], path.Base(newPath)) {
				continue
			}
			resolved, err := f.resolvePath(path.Dir(strings.Join(parts[:depth], "/")))
			if err == nil && resolved == parent {
				return version, errMoveTabOpen
			}
		}
	}
	if err := moveLocalNoReplace(oldPath, target); err != nil {
		if _, statErr := os.Lstat(target); statErr == nil {
			return version, errFileAlreadyExists
		}
		return version, err
	}
	return version, nil
}

func (f *SFTPFilesystem) moveEntry(ctx context.Context, move fileMove, newPath string, openPaths []string) (string, error) {
	oldPath := path.Join(f.rootPath, move.OldPath)
	target := path.Join(f.rootPath, newPath)
	if remotePathWithinRoot(oldPath, target) {
		return "", errMoveIntoSelf
	}
	client, err := f.client.getSFTPClient(ctx)
	if err != nil {
		return "", err
	}
	// The workspace root is canonical. Check each component before descending.
	for _, name := range []string{move.OldPath, newPath} {
		for _, parent := range moveParentPaths(name) {
			info, err := client.Lstat(path.Join(f.rootPath, parent))
			if err != nil {
				err = f.client.workspaceSFTPError(err, f.rootPath)
				if name == move.OldPath {
					err = moveSourceError(move, err)
				}
				return "", err
			}
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return "", errors.New("SFTP 移动路径的父级必须是实际目录")
			}
		}
	}
	info, err := client.Lstat(oldPath)
	if err != nil {
		return "", moveSourceError(move, f.client.workspaceSFTPError(err, f.rootPath))
	}
	version := fileMoveVersion(info)
	if move.Expected != "" && move.Expected != version {
		return "", errMoveChanged
	}
	if moveHasOpenTarget(newPath, openPaths) {
		return version, errMoveTabOpen
	}
	// SFTP Rename fails on an existing target. PosixRename would overwrite it.
	if _, err := client.Lstat(target); err == nil {
		return version, errFileAlreadyExists
	} else if !errors.Is(err, fs.ErrNotExist) {
		return version, f.client.workspaceSFTPError(err, f.rootPath)
	}
	if err := client.Rename(oldPath, target); err != nil {
		if sftpReplyUncertain(err) {
			f.client.workspaceSFTPError(err, f.rootPath)
			return "", errMoveUnconfirmed
		}
		if _, statErr := client.Lstat(target); statErr == nil {
			return version, errFileAlreadyExists
		}
		return version, f.client.workspaceSFTPError(err, f.rootPath)
	}
	return version, nil
}
