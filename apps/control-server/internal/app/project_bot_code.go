package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	projectBotFileLimit     = 384 << 10
	projectBotChangeLimit   = 8 << 20
	projectBotFileCount     = 500
	projectBotReadLineLimit = 1800
)

type projectBotCandidate struct {
	ID           string `json:"id"`
	TaskID       string `json:"taskId"`
	Parent       int64  `json:"parentVersion"`
	Requirements int64  `json:"requirements"`
	Generation   int64  `json:"generation"`
	PreviousID   string `json:"previousId,omitempty"`
}

type projectBotFile struct {
	Path       string
	Data       []byte
	Deleted    bool
	Executable bool
}

func (f projectBotFile) hash() string {
	if f.Deleted {
		return "missing"
	}
	sum := sha256.Sum256(f.Data)
	return hex.EncodeToString(sum[:])
}

type projectBotChangedPath struct {
	Path    string `json:"path"`
	Deleted bool   `json:"deleted"`
}

type projectBotCheckSummary struct {
	ID         string `json:"id"`
	TaskID     string `json:"taskId"`
	Command    string `json:"command"`
	State      string `json:"state"`
	Output     string `json:"output"`
	Reviewer   bool   `json:"reviewer"`
	Generation int64  `json:"generation"`
	Current    bool   `json:"current"`
}

type projectBotQueryer interface {
	sqlQueryer
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (s *Server) migrateProjectBotCode(ctx context.Context) error {
	for _, column := range []struct{ table, name, definition string }{
		{"project_bot_assignments", "code_enabled", "integer not null default 0"},
		{"project_bot_assignments", "result_version", "integer not null default 0"},
		{"project_bot_assignments", "requirements", "integer not null default 0"},
		{"project_bot_tasks", "kind", "text not null default 'research'"},
		{"project_bot_turns", "requirements", "integer not null default 0"},
		{"project_bot_turns", "chat_through", "integer not null default 0"},
	} {
		if err := ensureColumn(ctx, s.db, column.table, column.name, column.definition); err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `
create table if not exists project_bot_candidates (
 id text primary key, assignment_id text not null references project_bot_assignments(id) on delete cascade,
 task_id text not null references project_bot_tasks(id) on delete cascade, parent integer not null,
 requirements integer not null, generation integer not null default 0, previous_id text not null default '', created_at datetime not null
);
create index if not exists project_bot_candidates_task on project_bot_candidates(task_id,created_at);
create table if not exists project_bot_dependencies (
 task_id text not null references project_bot_tasks(id) on delete cascade,
 precedent_id text not null references project_bot_tasks(id) on delete cascade,
 primary key(task_id,precedent_id)
);
create table if not exists project_bot_candidate_files (
 candidate_id text not null references project_bot_candidates(id) on delete cascade,
 path_key text not null, path text not null, contents blob, deleted integer not null, executable integer not null,
 primary key(candidate_id,path_key)
);
create table if not exists project_bot_result_files (
 assignment_id text not null references project_bot_assignments(id) on delete cascade,
 version integer not null, path_key text not null, path text not null, contents blob, deleted integer not null, executable integer not null,
 primary key(assignment_id,path_key,version)
);
create table if not exists project_bot_checks (
 id text primary key, candidate_id text not null references project_bot_candidates(id) on delete cascade,
 generation integer not null, command text not null, reviewer integer not null, state text not null,
 batch_id text not null, step integer not null, steps integer not null, durable integer,
 output text not null default '', container text not null, created_at datetime not null
);
create index if not exists project_bot_checks_candidate on project_bot_checks(candidate_id,generation,created_at);
create index if not exists project_bot_checks_unsettled on project_bot_checks(state,candidate_id) where state in ('running','unknown');
create table if not exists project_bot_adoptions (
 assignment_id text not null references project_bot_assignments(id) on delete cascade, version integer not null,
 candidate_id text not null references project_bot_candidates(id) on delete cascade, check_id text not null references project_bot_checks(id) on delete cascade,
 primary key(assignment_id,version)
);`)
	if err != nil {
		return err
	}
	for _, column := range []struct{ name, definition string }{
		{"durable", "integer"},
		{"cleanup_pending", "integer not null default 0"},
		{"inherited", "integer"},
		{"node_stdout_checked", "integer not null default 0"},
		{"result_version", "integer"},
		{"result_requirements", "integer"},
		{"result_task_revision", "integer"},
	} {
		if err := ensureColumn(ctx, s.db, "project_bot_checks", column.name, column.definition); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx, `create index if not exists project_bot_checks_cleanup on project_bot_checks(cleanup_pending) where cleanup_pending=1`)
	return err
}

func replaceProjectBotDependencies(ctx context.Context, tx *sql.Tx, assignment, task string, dependencies []string) error {
	if dependencies == nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `delete from project_bot_dependencies where task_id=?`, task); err != nil {
		return err
	}
	for _, dependency := range dependencies {
		var valid bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_tasks where id=? and assignment_id=? and id<>?)`, dependency, assignment, task).Scan(&valid); err != nil || !valid {
			return errors.New("依赖需引用本委托中另一个任务的 ID")
		}
		var cycle bool
		if err := tx.QueryRowContext(ctx, `with recursive ancestors(id) as (select ? union select d.precedent_id from project_bot_dependencies d join ancestors a on a.id=d.task_id)
select exists(select 1 from ancestors where id=?)`, dependency, task).Scan(&cycle); err != nil || cycle {
			return errors.New("任务依赖形成循环")
		}
		if _, err := tx.ExecContext(ctx, `insert or ignore into project_bot_dependencies(task_id,precedent_id) values(?,?)`, task, dependency); err != nil {
			return err
		}
	}
	return nil
}

func projectBotDependenciesUnchanged(ctx context.Context, tx *sql.Tx, task string, dependencies []string) (bool, error) {
	if dependencies == nil {
		return true, nil
	}
	requested, _ := json.Marshal(dependencies)
	var same bool
	err := tx.QueryRowContext(ctx, `with existing as (select precedent_id from project_bot_dependencies where task_id=?),
requested as (select value from json_each(?))
select not exists(select * from existing except select * from requested)
and not exists(select * from requested except select * from existing)`, task, string(requested)).Scan(&same)
	return same, err
}

const projectBotCancelledDependency = `exists(select 1 from project_bot_dependencies d
join project_bot_tasks p on p.id=d.precedent_id where d.task_id=t.id and p.state='cancelled')`

// Used with t as the task alias so admission, review and adoption share a gate.
const projectBotDependenciesReady = `(` + projectBotBoardBindingCurrent + `
 and not exists(select 1 from task_dependencies d join tasks p on p.id=d.predecessor_task_id
 where d.task_id=t.board_task_id and p.status<>'done')
 and not exists(select 1 from project_bot_dependencies d
 join project_bot_tasks pre on pre.id=d.precedent_id where d.task_id=t.id and pre.state<>'done'))`

var errProjectBotDependenciesPending = errors.New("前置任务尚未完成，请保留草稿并结束当前回合")

func loadProjectBotCandidate(ctx context.Context, q sqlQueryer, assignment, task string) (projectBotCandidate, error) {
	var c projectBotCandidate
	err := q.QueryRowContext(ctx, `select id,task_id,parent,requirements,generation,previous_id from project_bot_candidates
where assignment_id=? and task_id=? order by rowid desc limit 1`, assignment, task).Scan(&c.ID, &c.TaskID, &c.Parent, &c.Requirements, &c.Generation, &c.PreviousID)
	return c, err
}

func prepareProjectBotCandidate(ctx context.Context, tx *sql.Tx, a projectBotAssignment, task string) (projectBotCandidate, error) {
	c, err := loadProjectBotCandidate(ctx, tx, a.ID, task)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return c, err
	}
	if err == nil && c.Parent == a.Result && c.Requirements == a.requirements {
		return c, nil
	}
	c = projectBotCandidate{ID: uuid.NewString(), TaskID: task, Parent: a.Result, Requirements: a.requirements, PreviousID: c.ID}
	_, err = tx.ExecContext(ctx, `insert into project_bot_candidates(id,assignment_id,task_id,parent,requirements,previous_id,created_at)
values(?,?,?,?,?,?,?)`, c.ID, a.ID, task, c.Parent, c.Requirements, c.PreviousID, time.Now().UTC())
	return c, err
}

func projectBotOverlay(ctx context.Context, q projectBotQueryer, assignment string, version int64, candidate string) (map[string]projectBotFile, error) {
	rows, err := q.QueryContext(ctx, `select f.path_key,f.path,f.contents,f.deleted,f.executable from project_bot_result_files f
where f.assignment_id=? and f.version<=? and f.version=(select max(other.version) from project_bot_result_files other
where other.assignment_id=f.assignment_id and other.path_key=f.path_key and other.version<=?)`, assignment, version, version)
	if err != nil {
		return nil, err
	}
	files := map[string]projectBotFile{}
	if err := scanProjectBotFiles(rows, files); err != nil || candidate == "" {
		return files, err
	}
	rows, err = q.QueryContext(ctx, `select path_key,path,contents,deleted,executable from project_bot_candidate_files where candidate_id=?`, candidate)
	if err != nil {
		return nil, err
	}
	return files, scanProjectBotFiles(rows, files)
}

func scanProjectBotFiles(rows *sql.Rows, files map[string]projectBotFile) error {
	defer rows.Close()
	for rows.Next() {
		var key string
		var file projectBotFile
		if err := rows.Scan(&key, &file.Path, &file.Data, &file.Deleted, &file.Executable); err != nil {
			return err
		}
		files[key] = file
	}
	return rows.Err()
}

func projectBotResultSummary(ctx context.Context, tx *sql.Tx, a projectBotAssignment) ([]projectBotChangedPath, []projectBotCheckSummary, error) {
	changes := []projectBotChangedPath{}
	checks := []projectBotCheckSummary{}
	rows, err := tx.QueryContext(ctx, `select f.path,f.deleted from project_bot_result_files f where f.assignment_id=? and
f.version=(select max(other.version) from project_bot_result_files other where other.assignment_id=f.assignment_id and other.path_key=f.path_key) order by f.path`, a.ID)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var file projectBotChangedPath
		if err := rows.Scan(&file.Path, &file.Deleted); err != nil {
			rows.Close()
			return nil, nil, err
		}
		changes = append(changes, file)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx, `select k.id,c.task_id,k.command,k.state,k.output,k.reviewer,k.generation,
k.state='passed' and (coalesce(k.result_version=? and k.result_requirements=? and k.result_task_revision=t.task_revision and `+projectBotResultCheckComplete+`,0)
or exists(select 1 from project_bot_adoptions a join project_bot_checks adopted on adopted.id=a.check_id
where a.assignment_id=c.assignment_id and a.version=? and adopted.batch_id=k.batch_id))
from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id join project_bot_tasks t on t.id=c.task_id
where c.assignment_id=? order by k.rowid desc limit 24`, a.Result, a.requirements, a.Result, a.ID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var check projectBotCheckSummary
		if err := rows.Scan(&check.ID, &check.TaskID, &check.Command, &check.State, &check.Output, &check.Reviewer, &check.Generation, &check.Current); err != nil {
			return nil, nil, err
		}
		checks = append(checks, check)
	}
	return changes, checks, rows.Err()
}

func projectBotEditablePath(name string) bool {
	if !botReadablePath(name) || len(name) > 220 || strings.ContainsAny(name, "<>\"|?*\t") {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(name), "/") {
		stem, _, _ := strings.Cut(part, ".")
		suffix := strings.TrimPrefix(strings.TrimPrefix(stem, "com"), "lpt")
		device := (strings.HasPrefix(stem, "com") || strings.HasPrefix(stem, "lpt")) && utf8.RuneCountInString(suffix) == 1 && strings.Contains("123456789¹²³", suffix)
		if part != strings.TrimRight(part, " .") || stem == "con" || stem == "aux" || stem == "nul" || stem == "prn" ||
			stem == "conin$" || stem == "conout$" || part == ".gitmodules" || part == ".gitattributes" || device {
			return false
		}
	}
	return true
}

func projectBotGitFile(ctx context.Context, project, revision, name string) (projectBotFile, error) {
	file := projectBotFile{Path: name, Deleted: true}
	meta, err := projectBotGit(ctx, project, 8192, "ls-tree", "-z", "--full-tree", revision, "--", name)
	if err != nil || len(meta) == 0 {
		return file, err
	}
	fields, actual, ok := strings.Cut(strings.TrimSuffix(string(meta), "\x00"), "\t")
	parts := strings.Fields(fields)
	if !ok || actual != name || len(parts) != 3 || !strings.HasPrefix(parts[0], "100") || parts[1] != "blob" || !projectBotGitID.MatchString(parts[2]) {
		return file, errors.New("固定提交中的路径不是普通文件")
	}
	file.Data, err = projectBotGit(ctx, project, projectBotFileLimit, "cat-file", "blob", parts[2])
	file.Deleted, file.Executable = false, parts[0] == "100755"
	return file, err
}

func (b *projectBotBridge) codeFile(ctx context.Context, candidate projectBotCandidate, name string, checkDestination bool) (projectBotFile, error) {
	if !projectBotMaterialPath(name) {
		return projectBotFile{}, errors.New("路径不可用于 Bot 代码工作区")
	}
	files, err := projectBotOverlay(ctx, b.server.db, b.turn.Assignment.ID, candidate.Parent, candidate.ID)
	if err != nil {
		return projectBotFile{}, err
	}
	baseline := b.baseline()
	file, ok := files[strings.ToLower(name)]
	if !ok {
		file, err = baseline.file(ctx, name)
		if err != nil {
			return projectBotFile{}, err
		}
	} else if name != file.Path {
		return projectBotFile{}, errors.New("路径大小写与候选副本中的路径不符")
	}
	if checkDestination && file.Deleted {
		if err := baseline.checkDestination(ctx, name, files); err != nil {
			return projectBotFile{}, err
		}
	}
	return file, nil
}

func (b *projectBotBridge) saveCodeFile(ctx context.Context, name, expected, body string, deleted bool) (string, error) {
	return b.updateCodeFile(ctx, name, expected, body, deleted, nil)
}

func (b *projectBotBridge) updateCodeFile(ctx context.Context, name, expected, body string, deleted bool, oldText *string) (string, error) {
	b.codeMu.Lock()
	defer b.codeMu.Unlock()
	if !projectBotEditablePath(name) || b.baseline().folderID() != "" && !projectBotFolderAllowed(name) {
		return "", errors.New("路径不允许修改")
	}
	c, err := loadProjectBotCandidate(ctx, b.server.db, b.turn.Assignment.ID, b.turn.TaskID)
	if err != nil || !b.turn.CodeTask {
		return "", errBotConflict
	}
	file, err := b.codeFile(ctx, c, name, !deleted && oldText == nil)
	if err != nil {
		return "", err
	}
	if file.hash() != expected {
		return "", errors.New("文件版本已变化，请重新读取文件及 SHA256")
	}
	if len(body) > projectBotFileLimit || !utf8.ValidString(body) || strings.ContainsRune(body, 0) {
		return "", errors.New("修改只接受大小在限制内的 UTF-8 文件")
	}
	if (!deleted || b.baseline().folderID() != "") && (!utf8.Valid(file.Data) || bytes.IndexByte(file.Data, 0) >= 0) {
		return "", errors.New("现有文件不是 UTF-8 文本")
	}
	usesCRLF := !deleted && !file.Deleted && bytes.Contains(file.Data, []byte("\r\n")) && !bytes.Contains(bytes.ReplaceAll(file.Data, []byte("\r\n"), nil), []byte("\n"))
	if usesCRLF {
		body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")
	}
	if !deleted && !file.Deleted {
		original := string(file.Data)
		if oldText != nil {
			from := *oldText
			if usesCRLF {
				from = strings.ReplaceAll(strings.ReplaceAll(from, "\r\n", "\n"), "\n", "\r\n")
			}
			start := strings.Index(original, from)
			if from == "" || redactAgentText(from) != from || start < 0 || strings.Contains(original[start+1:], from) {
				return "", errors.New("需要提供可见且只在文件中出现一次的原文")
			}
			body = original[:start] + body + original[start+len(from):]
		} else if projectBotPartialFileView(original) {
			return "", errors.New("文件包含截断或脱敏内容，请用 replace_file_text 修改可见片段")
		}
	} else if oldText != nil {
		return "", errors.New("替换原文需要一个现有文件")
	}
	if len(body) > projectBotFileLimit {
		return "", errors.New("修改后的文件超出大小上限")
	}
	if deleted && file.Deleted || !deleted && !file.Deleted && string(file.Data) == body {
		return "文件已经符合要求", nil
	}
	if deleted {
		body = ""
	}
	parent, err := b.codeFile(ctx, projectBotCandidate{Parent: c.Parent}, name, false)
	if err != nil {
		return "", err
	}
	reverted := deleted == parent.Deleted && (deleted || parent.Executable == file.Executable && string(parent.Data) == body)
	tx, err := b.server.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	a, err := loadProjectBotAssignment(ctx, tx, b.turn.Assignment.ProjectID, b.turn.Assignment.ID)
	if err != nil || b.turn.activeID(a) != b.turn.ID || a.State != "open" || a.Result != c.Parent || a.requirements != c.Requirements {
		return "", errBotConflict
	}
	pending, err := projectBotHasPendingInstructions(ctx, tx, a)
	if err != nil {
		return "", err
	}
	if pending {
		return "", errProjectBotPendingChat
	}
	var dependenciesReady bool
	if err := tx.QueryRowContext(ctx, `select `+projectBotDependenciesReady+` from project_bot_tasks t
where t.id=? and t.assignment_id=? and t.state='running' and t.task_revision=?`, b.turn.TaskID, a.ID, b.turn.TaskRevision).Scan(&dependenciesReady); err != nil {
		return "", errBotConflict
	}
	if !dependenciesReady {
		return "", errProjectBotDependenciesPending
	}
	var count, used int
	key := strings.ToLower(name)
	if err := tx.QueryRowContext(ctx, `select count(*),coalesce(sum(length(contents)),0) from project_bot_candidate_files where candidate_id=? and path_key<>?`, c.ID, key).Scan(&count, &used); err != nil {
		return "", err
	}
	if !reverted && (count >= projectBotFileCount || used+len(body) > projectBotChangeLimit) {
		return "", errors.New("候选副本的变更量已达上限")
	}
	if reverted {
		_, err = tx.ExecContext(ctx, `delete from project_bot_candidate_files where candidate_id=? and path_key=?`, c.ID, key)
	} else {
		_, err = tx.ExecContext(ctx, `insert into project_bot_candidate_files(candidate_id,path_key,path,contents,deleted,executable) values(?,?,?,?,?,?)
on conflict(candidate_id,path_key) do update set contents=excluded.contents,deleted=excluded.deleted,executable=excluded.executable`, c.ID, key, name, []byte(body), deleted, file.Executable)
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `update project_bot_candidates set generation=generation+1 where id=?`, c.ID); err != nil {
		return "", err
	}
	if err := touchProjectBot(ctx, tx, a.ID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	file.Data, file.Deleted = []byte(body), deleted
	b.verifiedProgress("file:" + key + ":" + file.hash())
	return fmt.Sprintf("候选副本已更新 %s，SHA256=%s", path.Clean(name), file.hash()), nil
}

func projectBotPartialFileView(text string) bool {
	if redactAgentText(text) != text {
		return true
	}
	for line := range strings.SplitSeq(text, "\n") {
		if utf8.RuneCountInString(line) > projectBotReadLineLimit {
			return true
		}
	}
	return false
}
