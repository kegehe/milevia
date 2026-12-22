package app

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const projectBotFolderPrefix = "folder:"

type projectBotBaseline struct {
	db       *sql.DB
	path     string
	revision string
}

func (b projectBotBaseline) folderID() string {
	id, ok := strings.CutPrefix(b.revision, projectBotFolderPrefix)
	if !ok {
		return ""
	}
	return id
}

func (b *projectBotBridge) baseline() projectBotBaseline {
	return projectBotBaseline{db: b.server.db, path: b.project.Path, revision: b.revision}
}

func (b projectBotBaseline) file(ctx context.Context, name string) (projectBotFile, error) {
	if id := b.folderID(); id != "" {
		return b.folderFile(ctx, id, name, projectBotFileLimit)
	}
	return projectBotGitFile(ctx, b.path, b.revision, name)
}

func (b projectBotBaseline) checkDestination(ctx context.Context, name string, overlay map[string]projectBotFile) error {
	for _, file := range overlay {
		if !file.Deleted {
			if err := checkProjectBotDestinationFile(name, file.Path); err != nil {
				return err
			}
		}
	}
	if id := b.folderID(); id != "" {
		return b.checkFolderParents(ctx, id, name, overlay)
	}
	entries, err := projectBotTree(ctx, b.path, b.revision)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !overlay[strings.ToLower(entry.name)].Deleted {
			if err := checkProjectBotDestinationFile(name, entry.name); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkProjectBotDestinationFile(name, existing string) error {
	requested, recorded := name, existing
	for {
		part, rest, hasChild := strings.Cut(requested, "/")
		actual, suffix, hasDescendant := strings.Cut(recorded, "/")
		if strings.ToLower(part) != strings.ToLower(actual) {
			return nil
		}
		switch {
		case hasChild && !hasDescendant:
			return errors.New("上级路径已是文件：" + existing)
		case !hasChild && hasDescendant:
			return errors.New("目标路径已是目录：" + name)
		case part != actual:
			return errors.New("路径大小写与工作副本中的文件不符：" + existing)
		case !hasChild:
			return nil
		}
		requested, recorded = rest, suffix
	}
}

func (b projectBotBaseline) list(ctx context.Context, prefix string, overlay map[string]projectBotFile) ([]string, error) {
	if id := b.folderID(); id != "" {
		rows, err := b.db.QueryContext(ctx, `select path from project_bot_snapshot_files where snapshot_id=? and directory=0 and
(?='' or path=? or substr(path,1,length(?)+1)=?||'/') order by path`, id, prefix, prefix, prefix, prefix)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var paths []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			if _, edited := overlay[strings.ToLower(name)]; !edited {
				paths = append(paths, name)
				if len(paths) == 250 {
					break
				}
			}
		}
		return paths, rows.Err()
	}
	args := []string{"ls-tree", "-rz", "--full-tree", b.revision}
	if prefix != "" {
		args = append(args, "--", prefix)
	}
	output, err := projectBotGit(ctx, b.path, 2<<20, args...)
	if err != nil {
		return nil, err
	}
	var paths []string
	for record := range strings.SplitSeq(string(output), "\x00") {
		meta, name, ok := strings.Cut(record, "\t")
		if ok && botReadablePath(name) && strings.HasPrefix(meta, "100") {
			if _, edited := overlay[strings.ToLower(name)]; !edited {
				paths = append(paths, name)
				if len(paths) == 250 {
					break
				}
			}
		}
	}
	return paths, nil
}

func (b projectBotBaseline) materialize(ctx context.Context, overlay map[string]projectBotFile, destination string, executables map[string]bool) error {
	if id := b.folderID(); id != "" {
		return b.materializeFolder(ctx, id, overlay, destination, executables)
	}
	return materializeProjectBot(ctx, b.path, b.revision, overlay, destination, executables)
}

func (b projectBotBaseline) diff(ctx context.Context, base, changed map[string]projectBotFile) (string, error) {
	if b.folderID() != "" {
		return b.folderDiff(ctx, base, changed)
	}
	return projectBotDiff(ctx, b.path, b.revision, base, changed)
}

func (b projectBotBaseline) validateExportSource(ctx context.Context) error {
	if b.folderID() != "" {
		return nil
	}
	return validateProjectBotRoot(ctx, b.path)
}

// Detect a repository marker without relying on Git being installed for an ordinary folder.
func projectBotSource(dir string) (root, kind string, err error) {
	root, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", errors.New("无法读取项目目录")
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", "", err
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return "", "", errors.New("项目路径不是可读取的目录")
	}
	for parent := root; ; parent = filepath.Dir(parent) {
		_, err := os.Lstat(filepath.Join(parent, ".git"))
		if err == nil {
			if parent != root {
				return "", "", errors.New("Bot 的项目目录需是 Git 工作区根目录")
			}
			return root, "git", nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", "", errors.New("无法确认项目的 Git 工作区边界")
		}
		if filepath.Dir(parent) == parent {
			break
		}
	}
	if projectBotHasBareGitLayout(root) {
		return "", "", errors.New("Bot 需要 Git 工作区目录，当前目录是裸仓库")
	}
	return root, "folder", nil
}

func projectBotHasBareGitLayout(root string) bool {
	// Loose names alone are common in ordinary folders. A bare repository also
	// has reference storage and a HEAD containing a commit or symbolic ref.
	for _, name := range []string{"objects", "refs"} {
		if info, err := os.Stat(filepath.Join(root, name)); err != nil || !info.IsDir() {
			return false
		}
	}
	name := filepath.Join(root, "HEAD")
	if info, err := os.Lstat(name); err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := os.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(data) > 4096 {
		return false
	}
	head := strings.TrimSpace(string(data))
	if projectBotGitID.MatchString(head) {
		return true
	}
	ref, ok := strings.CutPrefix(head, "ref: refs/")
	return ok && fs.ValidPath(ref) && ref != "." && !strings.ContainsAny(ref, " \t\r\n\x00\\")
}

func (s *Server) prepareProjectBotBaseline(ctx context.Context, project Project, a projectBotAssignment, turn projectBotTurn) (string, error) {
	if (projectBotBaseline{revision: a.Revision}).folderID() != "" {
		var exists bool
		err := s.db.QueryRowContext(ctx, `select exists(select 1 from project_bot_snapshots where id=? and assignment_id=?)`,
			strings.TrimPrefix(a.Revision, projectBotFolderPrefix), a.ID).Scan(&exists)
		if err != nil || !exists {
			return "", errors.Join(err, errors.New("找不到本对话的目录快照"))
		}
		return a.Revision, nil
	}
	root, kind, err := projectBotSource(project.Path)
	if err != nil {
		return "", err
	}
	if kind == "folder" && a.Revision == "" {
		return s.captureProjectBotFolder(ctx, root, a, turn)
	}
	if err := validateProjectBotRoot(ctx, project.Path); err != nil {
		return "", err
	}
	refresh := !projectBotGitID.MatchString(a.Revision)
	if !refresh && turn.chat() && a.active == "" && a.Result == 0 {
		if err := s.db.QueryRowContext(ctx, `select not exists(select 1 from project_bot_tasks where assignment_id=? and kind='code')`, a.ID).Scan(&refresh); err != nil {
			return "", err
		}
	}
	if !refresh {
		return a.Revision, nil
	}
	output, err := projectBotGit(ctx, project.Path, 1024, "rev-parse", "--verify", "HEAD^{commit}")
	revision := strings.TrimSpace(string(output))
	if err != nil || !projectBotGitID.MatchString(revision) {
		return "", errors.New("项目需要一个可读取的 Git 提交作为调查基线")
	}
	result, err := s.db.ExecContext(ctx, `update project_bot_assignments set revision=? where id=? and `+turn.activeColumn()+`=? and revision=?`, revision, a.ID, turn.ID, a.Revision)
	if err != nil {
		return "", err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return "", errors.Join(err, errBotConflict)
	}
	return revision, nil
}
