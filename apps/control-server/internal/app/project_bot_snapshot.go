package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	projectBotSnapshotFileLimit  = 64 << 20
	projectBotSnapshotEntryLimit = 24000
)

const projectBotSnapshotSchema = `
create table if not exists project_bot_snapshots (
 id text primary key, assignment_id text not null unique references project_bot_assignments(id) on delete cascade,
 excluded integer not null, created_at datetime not null
);
create table if not exists project_bot_snapshot_files (
 snapshot_id text not null references project_bot_snapshots(id) on delete cascade,
 path text not null, path_key text not null, contents blob not null, hash text not null, size integer not null, executable integer not null,
 directory integer not null default 0,
 primary key(snapshot_id,path_key)
);`

type projectBotSnapshotEntry struct {
	name, hash string
	size       int64
	executable bool
	directory  bool
}

func projectBotFolderAllowed(name string) bool {
	if !botReadablePath(name) {
		return false
	}
	for part := range strings.SplitSeq(strings.ToLower(name), "/") {
		switch part {
		case "node_modules", ".venv", "__pycache__", ".cache", ".pytest_cache", ".mypy_cache", ".svn", ".hg",
			".npmrc", ".pypirc", ".netrc", ".git-credentials", "credentials.json":
			return false
		}
	}
	return true
}

func projectBotSnapshotContains(root, name string) bool {
	relative, err := filepath.Rel(root, name)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func projectBotScanFolder(ctx context.Context, dir string, stage *os.Root) ([]projectBotSnapshotEntry, int, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, 0, err
	}
	defer root.Close()
	identity, err := root.Stat(".")
	if err != nil {
		return nil, 0, err
	}
	var entries []projectBotSnapshotEntry
	var total int64
	visited, excluded := 0, 0
	seen := map[string]string{}
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		visited++
		if visited > projectBotSnapshotEntryLimit {
			return errors.New("项目目录中的文件和子目录数量超出 Bot 快照上限")
		}
		if !projectBotFolderAllowed(name) || entry.Type()&fs.ModeSymlink != 0 {
			excluded++
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if projectBotSnapshotReparsePoint(info) {
			excluded++
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !projectBotMaterialPath(name) {
			return fmt.Errorf("目录快照包含无法安全复制的路径：%s", name)
		}
		key := strings.ToLower(name)
		if original, exists := seen[key]; exists && original != name {
			return fmt.Errorf("目录快照路径大小写冲突：%s 与 %s", original, name)
		}
		seen[key] = name
		if entry.IsDir() {
			entries = append(entries, projectBotSnapshotEntry{name: name, directory: true})
			return nil
		}
		if !entry.Type().IsRegular() {
			excluded++
			return nil
		}
		if info.Size() > projectBotSnapshotFileLimit || total+info.Size() > projectBotTreeLimit {
			return fmt.Errorf("目录快照达到容量上限：%s", name)
		}
		item, err := projectBotCaptureSnapshotFile(root, stage, name, info)
		if err != nil {
			return err
		}
		entries = append(entries, item)
		total += item.size
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if current, err := os.Stat(dir); err != nil || !os.SameFile(identity, current) {
		return nil, 0, errors.New("创建快照时项目目录发生变化，请重试")
	}
	return entries, excluded, nil
}

func projectBotCaptureSnapshotFile(root, stage *os.Root, name string, info fs.FileInfo) (projectBotSnapshotEntry, error) {
	changed := fmt.Errorf("创建快照时文件发生变化，请重试：%s", name)
	local, err := filepath.Localize(name)
	if err != nil {
		return projectBotSnapshotEntry{}, err
	}
	file, err := root.Open(local)
	if err != nil {
		return projectBotSnapshotEntry{}, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) || info.Size() != opened.Size() {
		return projectBotSnapshotEntry{}, changed
	}
	if err := projectBotSnapshotCheckHandle(file); err != nil {
		return projectBotSnapshotEntry{}, fmt.Errorf("无法复制 %s：%w", name, err)
	}
	hash := sha256.New()
	item := projectBotSnapshotEntry{name: name, size: opened.Size(), executable: opened.Mode()&0111 != 0}
	if stage != nil {
		err = writeBotSnapshotFile(stage, name, io.TeeReader(file, hash), item.size, item.executable)
	} else {
		_, err = io.CopyN(hash, file, item.size)
	}
	if err != nil {
		return projectBotSnapshotEntry{}, err
	}
	if current, err := root.Lstat(local); err != nil || !os.SameFile(opened, current) || opened.Size() != current.Size() || !opened.ModTime().Equal(current.ModTime()) {
		return projectBotSnapshotEntry{}, changed
	}
	item.hash = hex.EncodeToString(hash.Sum(nil))
	return item, nil
}

func (s *Server) captureProjectBotFolder(ctx context.Context, dir string, a projectBotAssignment, turn projectBotTurn) (string, error) {
	databaseDir, err := filepath.EvalSymlinks(filepath.Dir(s.config.DatabasePath))
	if err != nil {
		return "", err
	}
	databaseDir, err = filepath.Abs(databaseDir)
	if err != nil {
		return "", err
	}
	if projectBotSnapshotContains(dir, databaseDir) || s.config.DataDir != "" && projectBotSnapshotContains(dir, s.config.DataDir) {
		return "", errors.New("项目目录包含 Milevia 数据目录，请选择具体项目子目录")
	}
	temp, err := os.MkdirTemp("", "milevia-bot-snapshot-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	if projectBotSnapshotContains(dir, temp) {
		return "", errors.New("项目目录包含系统临时目录，请选择具体项目子目录")
	}
	stage, err := os.OpenRoot(temp)
	if err != nil {
		return "", err
	}
	defer stage.Close()
	entries, excluded, err := projectBotScanFolder(ctx, dir, stage)
	if err != nil {
		return "", err
	}
	current, currentExcluded, err := projectBotScanFolder(ctx, dir, nil)
	if err != nil {
		return "", err
	}
	if excluded != currentExcluded || !slices.Equal(entries, current) {
		return "", errors.New("创建快照时项目文件发生变化，请重试")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	saved, err := loadProjectBotAssignment(ctx, tx, a.ProjectID, a.ID)
	if err != nil || turn.activeID(saved) != turn.ID || saved.State == "stopping" || saved.State == "stop_uncertain" {
		return "", errors.Join(err, errBotConflict)
	}
	if saved.Revision != "" {
		return saved.Revision, nil
	}
	id := uuid.NewString()
	if _, err := tx.ExecContext(ctx, `insert into project_bot_snapshots(id,assignment_id,excluded,created_at) values(?,?,?,?)`, id, a.ID, excluded, time.Now().UTC()); err != nil {
		return "", err
	}
	fileCount := 0
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		data := []byte{}
		if !entry.directory {
			name, err := filepath.Localize(entry.name)
			if err != nil {
				return "", err
			}
			data, err = stage.ReadFile(name)
			if err != nil {
				return "", err
			}
			fileCount++
		}
		if _, err := tx.ExecContext(ctx, `insert into project_bot_snapshot_files(snapshot_id,path,path_key,contents,hash,size,executable,directory) values(?,?,?,?,?,?,?,?)`,
			id, entry.name, strings.ToLower(entry.name), data, entry.hash, entry.size, entry.executable, entry.directory); err != nil {
			return "", err
		}
	}
	revision := projectBotFolderPrefix + id
	if _, err := tx.ExecContext(ctx, `update project_bot_assignments set revision=? where id=?`, revision, a.ID); err != nil {
		return "", err
	}
	message := fmt.Sprintf("已固定目录快照，包含 %d 个文件。后续执行和验证都使用这份快照。", fileCount)
	if excluded > 0 {
		message += fmt.Sprintf("按安全规则跳过 %d 个文件或目录。", excluded)
	}
	if err := appendProjectBotEvent(ctx, tx, a.ID, "status", message, ""); err != nil {
		return "", err
	}
	if err := touchProjectBot(ctx, tx, a.ID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	s.broadcastStateEvent(stEvProjectBot, a.ProjectID)
	return revision, nil
}

func (b projectBotBaseline) folderFile(ctx context.Context, id, name string, limit int) (projectBotFile, error) {
	file := projectBotFile{Path: name}
	var size int64
	var directory bool
	var hash string
	err := b.db.QueryRowContext(ctx, `select path,executable,size,directory,hash,case when size<=? then contents end from project_bot_snapshot_files where snapshot_id=? and path_key=?`,
		limit, id, strings.ToLower(name)).Scan(&file.Path, &file.Executable, &size, &directory, &hash, &file.Data)
	if errors.Is(err, sql.ErrNoRows) {
		file.Deleted = true
		return file, nil
	}
	if err != nil {
		return file, err
	}
	if directory {
		return file, errors.New("目录快照中的该路径是目录")
	}
	if file.Path != name || size > int64(limit) {
		return file, errors.New("文件大小超出读取上限或路径大小写不匹配")
	}
	if int64(len(file.Data)) != size || file.hash() != hash {
		return file, fmt.Errorf("目录快照文件无法通过完整性检查：%s", name)
	}
	return file, nil
}

func (b projectBotBaseline) folderEntries(ctx context.Context, id string) ([]projectBotSnapshotEntry, error) {
	rows, err := b.db.QueryContext(ctx, `select path,hash,size,executable,directory from project_bot_snapshot_files where snapshot_id=? order by path`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []projectBotSnapshotEntry
	for rows.Next() {
		var entry projectBotSnapshotEntry
		if err := rows.Scan(&entry.name, &entry.hash, &entry.size, &entry.executable, &entry.directory); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func (b projectBotBaseline) checkFolderParents(ctx context.Context, id, name string, overlay map[string]projectBotFile) error {
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		key := strings.ToLower(parent)
		var actual string
		var directory bool
		err := b.db.QueryRowContext(ctx, `select path,directory from project_bot_snapshot_files where snapshot_id=? and path_key=?`, id, key).Scan(&actual, &directory)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if actual != parent {
			return fmt.Errorf("上级路径大小写与目录快照不符：%s", actual)
		}
		if !directory && !overlay[key].Deleted {
			return fmt.Errorf("上级路径已是文件：%s", actual)
		}
	}
	return nil
}

func (b projectBotBaseline) materializeFolder(ctx context.Context, id string, overlay map[string]projectBotFile, destination string, executables map[string]bool) error {
	entries, err := b.folderEntries(ctx, id)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()
	var total int64
	directories := map[string]string{}
	write := func(file projectBotFile) error {
		size := int64(len(file.Data))
		if total+size > projectBotTreeLimit || !projectBotMaterialPath(file.Path) {
			return errors.New("验证副本的大小或文件路径超出支持范围")
		}
		if err := recordProjectBotDirectory(directories, path.Dir(file.Path)); err != nil {
			return err
		}
		if err := writeBotSnapshotFile(root, file.Path, bytes.NewReader(file.Data), size, file.Executable); err != nil {
			return err
		}
		total += size
		if executables != nil && file.Executable {
			executables[file.Path] = true
		}
		return nil
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.directory {
			if err := recordProjectBotDirectory(directories, entry.name); err != nil {
				return err
			}
			name, err := filepath.Localize(entry.name)
			if err != nil {
				return err
			}
			if err := root.MkdirAll(name, 0700); err != nil {
				return err
			}
			continue
		}
		if file, ok := overlay[strings.ToLower(entry.name)]; ok {
			if file.Path != entry.name {
				return fmt.Errorf("候选文件与基线大小写冲突：%s", file.Path)
			}
			continue
		}
		file, err := b.folderFile(ctx, id, entry.name, projectBotSnapshotFileLimit)
		if err != nil || file.Deleted {
			return errors.Join(err, fmt.Errorf("目录快照文件缺失或已变化：%s", entry.name))
		}
		if err := write(file); err != nil {
			return err
		}
	}
	for _, file := range overlay {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !file.Deleted {
			if !projectBotFolderAllowed(file.Path) || !projectBotEditablePath(file.Path) {
				return errors.New("候选文件路径超出目录快照允许范围")
			}
			if err := write(file); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b projectBotBaseline) folderDrift(ctx context.Context) (string, error) {
	root, err := filepath.EvalSymlinks(b.path)
	if err != nil {
		return "无法读取原项目目录，已保留固定快照。", ctx.Err()
	}
	baseline, err := b.folderEntries(ctx, b.folderID())
	if err != nil {
		return "", err
	}
	scanCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	current, _, err := projectBotScanFolder(scanCtx, root, nil)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "核对原目录超时，已保留固定快照。", nil
		}
		return "无法核对原目录，已保留固定快照。" + redactAgentText(err.Error()), nil
	}
	byPath := make(map[string]projectBotSnapshotEntry, len(baseline))
	directories := make(map[string]bool)
	for _, entry := range baseline {
		if entry.directory {
			directories[entry.name] = true
		} else {
			byPath[entry.name] = entry
		}
	}
	var added, changed int
	directoryChanged := false
	for _, entry := range current {
		if entry.directory {
			directoryChanged = directoryChanged || !directories[entry.name]
			delete(directories, entry.name)
			continue
		}
		if old, ok := byPath[entry.name]; !ok {
			added++
		} else if old != entry {
			changed++
		}
		delete(byPath, entry.name)
	}
	if added+changed+len(byPath) == 0 && !directoryChanged && len(directories) == 0 {
		return projectBotFolderUnchanged, nil
	}
	message := fmt.Sprintf("原目录相较固定快照新增 %d 个文件、修改 %d 个文件、删除 %d 个文件。", added, changed, len(byPath))
	if directoryChanged || len(directories) > 0 {
		message += "目录结构也有变化。"
	}
	return message + "当前对话仍使用原快照。发送「从当前目录开启新对话」可使用最新目录。", nil
}
