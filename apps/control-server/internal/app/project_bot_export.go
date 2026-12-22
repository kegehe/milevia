package app

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func (s *Server) projectBotWorkspaceHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	artifact, err := s.projectBotArtifact(r)
	if err != nil {
		writeProjectBotArtifactError(w, err)
		return
	}
	if err := artifact.baseline.validateExportSource(ctx); err != nil {
		writeProjectBotArtifactError(w, err)
		return
	}
	files := artifact.files
	if artifact.base != nil {
		files = artifact.base
		maps.Copy(files, artifact.files)
	}
	work, err := os.MkdirTemp("", "milevia-bot-workspace-")
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	defer os.RemoveAll(work)
	executables := make(map[string]bool)
	if err := artifact.baseline.materialize(ctx, files, work, executables); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	archive, err := os.CreateTemp("", "milevia-bot-workspace-*.zip")
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	writer := zip.NewWriter(archive)
	if err := addProjectBotZIP(ctx, writer, os.DirFS(work), executables, artifact.baseline.folderID() != ""); err != nil {
		_ = writer.Close()
		writeProjectBotError(w, err)
		return
	}
	if err := writer.Close(); err != nil {
		writeProjectBotError(w, err)
		return
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		writeProjectBotError(w, err)
		return
	}
	name := artifact.filename("zip")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", name))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, time.Time{}, archive)
}

func addProjectBotZIP(ctx context.Context, writer *zip.Writer, snapshot fs.FS, executables map[string]bool, includeDirectories bool) error {
	return fs.WalkDir(snapshot, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			if includeDirectories && name != "." {
				header := &zip.FileHeader{Name: name + "/"}
				header.SetMode(fs.ModeDir | 0755)
				_, err := writer.CreateHeader(header)
				return err
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("工作副本包含非普通文件")
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name, header.Method = name, zip.Deflate
		mode := fs.FileMode(0644)
		if executables[name] {
			mode = 0755
		}
		header.SetMode(mode)
		out, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		input, err := snapshot.Open(name)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, input)
		return errors.Join(copyErr, input.Close())
	})
}

func projectBotCandidateDiff(ctx context.Context, q projectBotQueryer, baseline projectBotBaseline, assignment, candidate string) (string, error) {
	var parent int64
	if err := q.QueryRowContext(ctx, `select parent from project_bot_candidates where id=? and assignment_id=?`, candidate, assignment).Scan(&parent); err != nil {
		return "", err
	}
	base, err := projectBotOverlay(ctx, q, assignment, parent, "")
	if err != nil {
		return "", err
	}
	rows, err := q.QueryContext(ctx, `select path_key,path,contents,deleted,executable from project_bot_candidate_files where candidate_id=?`, candidate)
	if err != nil {
		return "", err
	}
	draft := map[string]projectBotFile{}
	if err := scanProjectBotFiles(rows, draft); err != nil {
		return "", err
	}
	return baseline.diff(ctx, base, draft)
}

func projectBotDiff(ctx context.Context, project, revision string, base, changed map[string]projectBotFile) (string, error) {
	if len(changed) == 0 {
		return "", nil
	}
	temp, err := os.MkdirTemp("", "milevia-bot-export-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	oldName, newName := "base-"+uuid.NewString(), "result-"+uuid.NewString()
	oldPath, newPath := filepath.Join(temp, oldName), filepath.Join(temp, newName)
	if err := os.Mkdir(oldPath, 0700); err != nil {
		return "", err
	}
	if err := os.Mkdir(newPath, 0700); err != nil {
		return "", err
	}
	oldRoot, err := os.OpenRoot(oldPath)
	if err != nil {
		return "", err
	}
	defer oldRoot.Close()
	newRoot, err := os.OpenRoot(newPath)
	if err != nil {
		return "", err
	}
	defer newRoot.Close()
	var total int
	modes := map[string]bool{}
	keys := make([]string, 0, len(changed))
	for key := range changed {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		file := changed[key]
		if !projectBotEditablePath(file.Path) {
			return "", errors.New("结果包含无法导出的路径")
		}
		old, ok := base[key]
		if !ok {
			old, err = projectBotGitFile(ctx, project, revision, file.Path)
			if err != nil {
				return "", err
			}
		}
		if old.Path != file.Path {
			return "", errors.New("结果文件与基线路径冲突")
		}
		if old.hash() == file.hash() {
			continue
		}
		modes[file.Path] = file.Executable || file.Deleted && old.Executable
		total += len(old.Data) + len(file.Data)
		if total > 24<<20 {
			return "", errors.New("补丁超过导出大小上限")
		}
		if !old.Deleted {
			if err := writeBotSnapshotFile(oldRoot, old.Path, strings.NewReader(string(old.Data)), int64(len(old.Data)), old.Executable); err != nil {
				return "", err
			}
		}
		if !file.Deleted {
			if err := writeBotSnapshotFile(newRoot, file.Path, strings.NewReader(string(file.Data)), int64(len(file.Data)), file.Executable); err != nil {
				return "", err
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 14*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-c", "core.quotePath=false", "-c", "color.ui=false",
		"diff", "--no-index", "--src-prefix=a/", "--dst-prefix=b/", "--binary", "--no-renames", "--no-ext-diff", "--no-textconv", "--", oldName, newName)
	cmd.Dir, cmd.Env = temp, projectBotGitEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, (24<<20)+1))
	if readErr != nil || len(data) > 24<<20 {
		cancel()
		_ = cmd.Wait()
		return "", errors.New("补丁输出超过上限")
	}
	if err := cmd.Wait(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return "", errors.New("无法生成 Git 补丁")
		}
	}
	return normalizeProjectBotPatch(string(data), oldName, newName, modes), nil
}

func normalizeProjectBotPatch(patch, oldName, newName string, modes map[string]bool) string {
	prefixes := strings.NewReplacer("a/"+oldName+"/", "a/", "b/"+oldName+"/", "b/", "a/"+newName+"/", "a/", "b/"+newName+"/", "b/")
	var result strings.Builder
	remaining := patch
	for {
		line, rest, ok := strings.Cut(remaining, "\n")
		if strings.HasPrefix(line, "diff --git ") {
			var executable bool
			for _, prefix := range []string{"b/" + newName + "/", "b/" + oldName + "/"} {
				if index := strings.LastIndex(line, prefix); index >= 0 {
					executable = modes[strings.TrimSuffix(line[index+len(prefix):], `"`)]
					break
				}
			}
			line = prefixes.Replace(line)
			result.WriteString(line)
			result.WriteByte('\n')
			for header := rest; ; {
				next, remainder, more := strings.Cut(header, "\n")
				if executable && strings.HasSuffix(next, " 100644") && (strings.HasPrefix(next, "index ") || strings.HasPrefix(next, "new file mode ") || strings.HasPrefix(next, "deleted file mode ")) {
					next = strings.TrimSuffix(next, " 100644") + " 100755"
				}
				if strings.HasPrefix(next, "--- ") || strings.HasPrefix(next, "+++ ") {
					next = prefixes.Replace(next)
				}
				if strings.HasPrefix(next, "@@") || strings.HasPrefix(next, "GIT binary patch") || strings.HasPrefix(next, "diff --git ") {
					remaining = header
					break
				}
				result.WriteString(next)
				if !more {
					return result.String()
				}
				result.WriteByte('\n')
				header = remainder
			}
			continue
		}
		result.WriteString(line)
		if !ok {
			return result.String()
		}
		result.WriteByte('\n')
		remaining = rest
	}
}

type projectBotArtifact struct {
	Revision      string `json:"revision"`
	ResultVersion int64  `json:"resultVersion"`
	CandidateID   string `json:"candidateId,omitempty"`
	Generation    int64  `json:"generation"`
	baseline      projectBotBaseline
	base          map[string]projectBotFile
	files         map[string]projectBotFile
}

func (a projectBotArtifact) filename(extension string) string {
	if a.CandidateID != "" {
		return "milevia-bot-draft." + extension
	}
	return fmt.Sprintf("milevia-bot-result-%d.%s", a.ResultVersion, extension)
}

func (s *Server) projectBotArtifact(r *http.Request) (projectBotArtifact, error) {
	ctx := r.Context()
	projectID := chi.URLParam(r, "projectID")
	project, err := s.getProjectByID(ctx, projectID)
	if err != nil {
		return projectBotArtifact{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return projectBotArtifact{}, err
	}
	defer tx.Rollback()
	a, err := loadProjectBotAssignment(ctx, tx, projectID, chi.URLParam(r, "assignmentID"))
	if err != nil {
		return projectBotArtifact{}, err
	}
	query := r.URL.Query()
	baseline := projectBotBaseline{db: s.db, path: project.Path, revision: a.Revision}
	artifact := projectBotArtifact{Revision: a.Revision, ResultVersion: a.Result, baseline: baseline}
	if id := baseline.folderID(); id != "" {
		var exists bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_snapshots where id=? and assignment_id=?)`, id, a.ID).Scan(&exists); err != nil || !exists {
			return artifact, errors.Join(err, errors.New("找不到本对话的目录快照"))
		}
	}
	if !a.Code {
		return artifact, errors.New("当前没有可导出的代码成果")
	}
	if task := query.Get("taskId"); task != "" {
		c, err := loadProjectBotCandidate(ctx, tx, a.ID, task)
		if err != nil {
			return artifact, err
		}
		if query.Has("candidateId") || query.Has("generation") {
			candidateID, generation := query.Get("candidateId"), query.Get("generation")
			if candidateID != c.ID || generation != strconv.FormatInt(c.Generation, 10) {
				return artifact, errors.New("草稿版本已变化，请重新打开预览后下载")
			}
		}
		artifact.CandidateID, artifact.Generation, artifact.ResultVersion = c.ID, c.Generation, c.Parent
		artifact.base, err = projectBotOverlay(ctx, tx, a.ID, c.Parent, "")
		if err != nil {
			return artifact, err
		}
		rows, err := tx.QueryContext(ctx, `select path_key,path,contents,deleted,executable from project_bot_candidate_files where candidate_id=?`, c.ID)
		if err != nil {
			return artifact, err
		}
		artifact.files = map[string]projectBotFile{}
		return artifact, scanProjectBotFiles(rows, artifact.files)
	}
	if query.Has("version") {
		artifact.ResultVersion, err = strconv.ParseInt(query.Get("version"), 10, 64)
		if err != nil || artifact.ResultVersion <= 0 || artifact.ResultVersion > a.Result {
			return artifact, errors.New("指定的成果版本不存在")
		}
	} else if artifact.ResultVersion == 0 {
		return artifact, errors.New("当前没有可导出的代码成果")
	}
	artifact.files, err = projectBotOverlay(ctx, tx, a.ID, artifact.ResultVersion, "")
	return artifact, err
}

func (s *Server) getProjectBotPatch(r *http.Request) (projectBotArtifact, string, error) {
	artifact, err := s.projectBotArtifact(r)
	if err != nil {
		return artifact, "", err
	}
	if err := artifact.baseline.validateExportSource(r.Context()); err != nil {
		return artifact, "", err
	}
	patch, err := artifact.baseline.diff(r.Context(), artifact.base, artifact.files)
	return artifact, patch, err
}

func writeProjectBotArtifactError(w http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		writeProjectBotError(w, err)
	} else {
		writeError(w, http.StatusConflict, err)
	}
}

func (s *Server) projectBotChangesHTTP(w http.ResponseWriter, r *http.Request) {
	artifact, patch, err := s.getProjectBotPatch(r)
	if err != nil {
		writeProjectBotArtifactError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		projectBotArtifact
		Patch string `json:"patch"`
	}{artifact, patch})
}

func (s *Server) projectBotPatchHTTP(w http.ResponseWriter, r *http.Request) {
	artifact, patch, err := s.getProjectBotPatch(r)
	if err != nil {
		writeProjectBotArtifactError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", artifact.filename("patch")))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, patch)
}
