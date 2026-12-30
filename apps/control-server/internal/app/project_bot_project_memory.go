package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

var errProjectMemoryInput = errors.New("项目记忆请求无效")

const projectMemorySchema = `
create table if not exists project_bot_memory_state (
 project_id text primary key references projects(id) on delete cascade,
 enabled integer not null, epoch integer not null, since datetime not null, workspace text not null
);
create table if not exists project_bot_memory_notes (
 project_id text not null references projects(id) on delete cascade, id text not null,
 version integer not null default 1, state text not null, kind text not null, last_action text not null default '',
 body text not null, topic text not null, scope text not null, workspace text not null,
 source text not null, assignment_id text not null, source_event integer not null default 0,
 check_id text not null default '', source_version integer not null default 0,
 created_at datetime not null, updated_at datetime not null,
 primary key(project_id,id), unique(project_id,kind,source)
);
create index if not exists project_bot_memory_lookup on project_bot_memory_notes(project_id,state,workspace,updated_at desc);
create index if not exists project_bot_memory_topic on project_bot_memory_notes(project_id,topic,state);
create table if not exists project_bot_memory_proofs (
 check_id text primary key references project_bot_checks(id) on delete cascade,
 project_id text not null references projects(id) on delete cascade, epoch integer not null,
 workspace text not null, snapshot text not null, scope text not null, topic text not null,
 verdict text not null default '', created_at datetime not null
);
create index if not exists project_bot_memory_proof_project on project_bot_memory_proofs(project_id,epoch,verdict,created_at);
create table if not exists project_bot_memory_jobs (
 project_id text not null references projects(id) on delete cascade,
 source text not null, epoch integer not null, kind text not null, assignment_id text not null,
 source_event integer not null default 0, check_id text not null default '',
 prior_check text not null default '', prior_event integer not null default 0,
 status text not null default 'queued', attempts integer not null default 0,
 available datetime not null, lease_until datetime, primary key(project_id,source)
);
create index if not exists project_bot_memory_due on project_bot_memory_jobs(status,available);
create table if not exists project_bot_memory_usage (
 project_id text not null references projects(id) on delete cascade, started datetime not null
);
create index if not exists project_bot_memory_rate on project_bot_memory_usage(project_id,started);
create table if not exists project_bot_memory_dependencies (
 memory_id integer not null references project_bot_memories(id) on delete cascade,
 note_id text not null, version integer not null, epoch integer not null, primary key(memory_id,note_id)
);
create table if not exists project_bot_rule_proposals (
 project_id text primary key references projects(id) on delete cascade,
 id text not null, version integer not null, old_rules text not null, new_rules text not null,
 assignment_id text not null, message_id integer not null
);
create table if not exists project_bot_rule_proposal_receipts (
 project_id text not null references projects(id) on delete cascade,
 proposal_id text not null, version integer not null, action text not null,
 primary key(project_id,proposal_id)
);
create trigger if not exists project_bot_increment_rule_version after update of rules on project_bot_settings
when old.rules<>new.rules begin
 update project_bot_settings set rules_version=old.rules_version+1 where project_id=new.project_id;
 delete from project_bot_rule_proposals where project_id=new.project_id;
end;
`

type projectMemoryState struct {
	Enabled   bool      `json:"enabled"`
	Epoch     int64     `json:"version"`
	Since     time.Time `json:"-"`
	Workspace string    `json:"-"`
}

type projectMemoryNote struct {
	ID            string    `json:"id"`
	Version       int64     `json:"version"`
	State         string    `json:"state"`
	Kind          string    `json:"kind"`
	Body          string    `json:"text"`
	Scope         string    `json:"-"`
	Workspace     string    `json:"-"`
	LastAction    string    `json:"-"`
	Path          string    `json:"path,omitempty"`
	Source        string    `json:"source"`
	Assignment    string    `json:"assignmentId"`
	Event         int64     `json:"sourceEvent,omitempty"`
	Check         string    `json:"checkId,omitempty"`
	SourceVersion int64     `json:"sourceVersion,omitempty"`
	Updated       time.Time `json:"updatedAt"`
	Reason        string    `json:"reason,omitempty"`
}

type projectRuleProposal struct {
	ID         string `json:"id"`
	Version    int64  `json:"version"`
	Old        string `json:"oldRules"`
	New        string `json:"newRules"`
	Assignment string `json:"assignmentId"`
	Event      int64  `json:"sourceEvent"`
}

type projectMemoryManager struct {
	handoff           sync.Mutex
	wake              chan struct{}
	done              chan struct{}
	mu                sync.Mutex
	runningProject    string
	runningSource     string
	runningAssignment string
	cancel            context.CancelFunc
}

func (s *Server) migrateProjectMemory(ctx context.Context) error {
	if err := ensureColumn(ctx, s.db, "project_bot_settings", "rules_version", "integer not null default 0"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_events", "memory_dependencies", "text not null default '[]'"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_turns", "worker_progress_dependencies", "text not null default '[]'"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_tasks", "report_dependencies", "text not null default '[]'"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_worker_notes", "memory_dependencies", "text not null default '[]'"); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, projectMemorySchema); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `insert into project_bot_memory_state(project_id,enabled,epoch,since,workspace)
select id,1,1,?,'' from projects where coalesce(nullif(runner_id,''),runner) in ('','windows-local') on conflict(project_id) do nothing`, time.Now().UTC()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `create trigger if not exists project_bot_memory_new_project after insert on projects
when coalesce(nullif(new.runner_id,''),new.runner) in ('','windows-local') begin
 insert into project_bot_memory_state(project_id,enabled,epoch,since,workspace)
 values(new.id,1,1,new.created_at,'') on conflict(project_id) do nothing;
end`); err != nil {
		return err
	}
	return tx.Commit()
}

func readProjectMemoryState(ctx context.Context, q sqlQueryer, project string) (state projectMemoryState, err error) {
	err = q.QueryRowContext(ctx, `select enabled,epoch,since,workspace from project_bot_memory_state where project_id=?`, project).Scan(&state.Enabled, &state.Epoch, &state.Since, &state.Workspace)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

// Bind a never-used default to the current workspace. An existing binding
// changes only through the explicit rebind action.
func (s *Server) bindProjectMemoryWorkspace(ctx context.Context, project Project) (projectMemoryState, error) {
	state, err := readProjectMemoryState(ctx, s.db, project.ID)
	if err != nil || !state.Enabled || state.Workspace != "" {
		return state, err
	}
	workspace := projectMemoryWorkspace(project)
	if workspace == "" {
		return state, nil
	}
	_, err = s.db.ExecContext(ctx, `update project_bot_memory_state set workspace=? where project_id=? and enabled=1 and epoch=? and workspace=''`, workspace, project.ID, state.Epoch)
	if err != nil {
		return state, err
	}
	return readProjectMemoryState(ctx, s.db, project.ID)
}

func (s *Server) setProjectMemory(ctx context.Context, project Project, enabled bool, version int64) (projectMemoryState, error) {
	workspace := projectMemoryWorkspace(project)
	if enabled && workspace == "" {
		return projectMemoryState{}, fmt.Errorf("%w：无法确认当前工作区", errProjectMemoryInput)
	}
	s.projectMemory.handoff.Lock()
	defer s.projectMemory.handoff.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return projectMemoryState{}, err
	}
	defer tx.Rollback()
	state, err := readProjectMemoryState(ctx, tx, project.ID)
	if err != nil {
		return state, err
	}
	if state.Epoch != version {
		return state, errBotConflict
	}
	if state.Enabled == enabled && (!enabled || state.Workspace == workspace) {
		return state, nil
	}
	state = projectMemoryState{enabled, version + 1, time.Now().UTC(), workspace}
	_, err = tx.ExecContext(ctx, `insert into project_bot_memory_state(project_id,enabled,epoch,since,workspace) values(?,?,?,?,?)
on conflict(project_id) do update set enabled=excluded.enabled,epoch=excluded.epoch,since=excluded.since,workspace=excluded.workspace`, project.ID, state.Enabled, state.Epoch, state.Since, state.Workspace)
	if err == nil {
		_, err = tx.ExecContext(ctx, `update project_bot_memory_jobs set status='discarded' where project_id=? and status in ('queued','running')`, project.ID)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err == nil {
		s.cancelProjectMemory(project.ID)
		s.wakeProjectMemory()
	}
	return state, err
}

const projectMemoryNoteColumns = "id,version,state,kind,body,scope,source,assignment_id,source_event,check_id,source_version,updated_at,workspace,last_action"

func scanProjectMemoryNote(row interface{ Scan(...any) error }, extra ...any) (n projectMemoryNote, err error) {
	fields := []any{&n.ID, &n.Version, &n.State, &n.Kind, &n.Body, &n.Scope, &n.Source, &n.Assignment, &n.Event, &n.Check, &n.SourceVersion, &n.Updated, &n.Workspace, &n.LastAction}
	err = row.Scan(append(fields, extra...)...)
	n.Path = parseProjectMemoryScope(n.Scope).Path
	return
}

func (s *Server) changeProjectMemoryNote(ctx context.Context, project Project, id, action, body string, version int64) (projectMemoryNote, error) {
	s.projectMemory.handoff.Lock()
	defer s.projectMemory.handoff.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return projectMemoryNote{}, err
	}
	defer tx.Rollback()
	n, err := scanProjectMemoryNote(tx.QueryRowContext(ctx, "select "+projectMemoryNoteColumns+" from project_bot_memory_notes where project_id=? and id=?", project.ID, id))
	if err != nil {
		return n, err
	}
	if n.Version == version+1 && n.LastAction == action && (action == "forget" && n.State == "forgotten" || action == "approve" && n.State == "confirmed") {
		return n, nil
	}
	if n.Version != version {
		return n, errBotConflict
	}
	switch n.State {
	case "active", "confirmed", "pending", "historical":
	default:
		return n, errBotConflict
	}
	switch action {
	case "forget":
		n.State, n.Body, n.Scope = "forgotten", "", ""
	case "approve", "edit":
		if n.State == "historical" {
			return n, errBotConflict
		}
		if n.State == "pending" && time.Since(n.Updated) >= 30*24*time.Hour {
			return n, errBotConflict
		}
		if action == "approve" && n.State != "pending" {
			return n, errBotConflict
		}
		if action == "edit" {
			if !botTextOK(body, 220) {
				return n, fmt.Errorf("%w：记忆正文须为 1 至 220 个字符", errProjectMemoryInput)
			}
			n.Body = projectMemoryNoteBody(body)
		}
		n.State = "confirmed"
	default:
		return n, fmt.Errorf("%w：未知的记忆操作", errProjectMemoryInput)
	}
	n.Version++
	n.Updated = time.Now().UTC()
	_, err = tx.ExecContext(ctx, `update project_bot_memory_notes set state=?,body=?,scope=?,version=?,updated_at=?,last_action=? where project_id=? and id=?`, n.State, n.Body, n.Scope, n.Version, n.Updated, action, project.ID, id)
	if err == nil && action == "forget" {
		_, err = tx.ExecContext(ctx, `update project_bot_memory_jobs set status='discarded',prior_event=0,prior_check='' where project_id=? and (source=? or source=?||':lesson') and status in ('queued','running')`, project.ID, n.Source, n.Check)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err == nil && action == "forget" {
		s.cancelProjectMemoryNote(project.ID, n.Source, n.Check)
	}
	return n, err
}

func (s *Server) projectMemoryHTTP(w http.ResponseWriter, r *http.Request) {
	project, ok := s.projectBotProject(w, r)
	if !ok {
		return
	}
	if !projectBotSupported(project) {
		writeError(w, http.StatusBadRequest, errors.New("项目记忆需要 Windows 本机项目"))
		return
	}
	ctx := r.Context()
	id := chi.URLParam(r, "memoryID")
	if r.Method == http.MethodGet {
		if id != "" {
			s.projectMemorySourceHTTP(w, r, project, id)
			return
		}
		s.projectMemoryListHTTP(w, r, project)
		return
	}
	var input struct {
		Enabled *bool  `json:"enabled"`
		Version int64  `json:"version"`
		Action  string `json:"action"`
		Text    string `json:"text"`
		Event   int64  `json:"eventId"`
		Prior   int64  `json:"priorEventId"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if !decodeLimited(w, r, &input, "项目记忆请求无效") {
		return
	}
	var data any
	var err error
	if id == "rules" {
		data, err = s.confirmProjectRuleProposal(ctx, project.ID, input.Text, input.Version, input.Action)
	} else if id != "" {
		data, err = s.changeProjectMemoryNote(ctx, project, id, input.Action, input.Text, input.Version)
	} else if input.Enabled != nil {
		data, err = s.setProjectMemory(ctx, project, *input.Enabled, input.Version)
	} else if input.Action == "correction" {
		err = s.enqueueProjectMemoryCorrection(ctx, project, input.Event, input.Prior)
		data = map[string]bool{"queued": err == nil}
	} else {
		err = fmt.Errorf("%w：请提供记忆操作", errProjectMemoryInput)
	}
	if err != nil {
		if errors.Is(err, errBotConflict) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "状态已更新，请重新确认", "current": data})
			return
		}
		if errors.Is(err, errProjectMemoryInput) {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		writeProjectBotError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, data)
}

func (s *Server) projectMemoryListHTTP(w http.ResponseWriter, r *http.Request, project Project) {
	ctx := r.Context()
	state, err := s.bindProjectMemoryWorkspace(ctx, project)
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	filter := r.URL.Query().Get("state")
	if filter != "pending" {
		filter = "active"
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	offset = max(0, min(offset, 100000))
	rows, err := s.db.QueryContext(ctx, "select "+projectMemoryNoteColumns+` from project_bot_memory_notes where project_id=?
 and ((?='active' and state in ('active','confirmed','historical')) or (?='pending' and state='pending' and updated_at>?))
 order by updated_at desc,id limit 21 offset ?`, project.ID, filter, filter, time.Now().UTC().Add(-30*24*time.Hour), offset)
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	notes := []projectMemoryNote{}
	for rows.Next() {
		n, err := scanProjectMemoryNote(rows)
		if err != nil {
			rows.Close()
			writeProjectBotError(w, err)
			return
		}
		notes = append(notes, n)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	workspace := projectMemoryWorkspace(project)
	for i := range notes {
		notes[i].Reason = projectMemoryReason(state, workspace, notes[i])
	}
	var proposal projectRuleProposal
	err = s.db.QueryRowContext(ctx, `select id,version,old_rules,new_rules,assignment_id,message_id from project_bot_rule_proposals where project_id=?`, project.ID).Scan(&proposal.ID, &proposal.Version, &proposal.Old, &proposal.New, &proposal.Assignment, &proposal.Event)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeProjectBotError(w, err)
		return
	}
	var waiting, failed int
	_ = s.db.QueryRowContext(ctx, `select count(*) filter(where status in ('queued','running')),count(*) filter(where status='failed') from project_bot_memory_jobs where project_id=? and epoch=?`, project.ID, state.Epoch).Scan(&waiting, &failed)
	writeJSON(w, http.StatusOK, map[string]any{"state": state, "notes": notes[:min(20, len(notes))], "hasMore": len(notes) > 20, "ruleProposal": proposal, "waiting": waiting, "failed": failed, "workspaceChanged": state.Enabled && workspace != state.Workspace})
}

func (s *Server) projectMemorySourceHTTP(w http.ResponseWriter, r *http.Request, project Project, id string) {
	ctx := r.Context()
	n, err := scanProjectMemoryNote(s.db.QueryRowContext(ctx, "select "+projectMemoryNoteColumns+" from project_bot_memory_notes where project_id=? and id=? and state in ('active','confirmed','pending','historical')", project.ID, id))
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	data := map[string]any{"note": n}
	var sourceText, revision, outcome, runtimeID string
	var generation, requirements int64
	if n.Check != "" {
		err = s.db.QueryRowContext(ctx, `select k.state,p.snapshot,coalesce(json_extract(p.scope,'$.runtime'),''),k.generation,c.requirements from project_bot_memory_proofs p
join project_bot_checks k on k.id=p.check_id join project_bot_candidates c on c.id=k.candidate_id
join project_bot_assignments a on a.id=c.assignment_id where a.project_id=? and a.id=? and p.project_id=a.project_id and k.id=?`, project.ID, n.Assignment, n.Check).Scan(&outcome, &revision, &runtimeID, &generation, &requirements)
	} else {
		err = s.db.QueryRowContext(ctx, `select e.text from project_bot_events e join project_bot_assignments a on a.id=e.assignment_id
where a.project_id=? and a.id=? and e.id=?`, project.ID, n.Assignment, n.Event).Scan(&sourceText)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeProjectBotError(w, err)
		return
	}
	data["available"] = err == nil
	data["excerpt"] = truncateBotRunes(projectMemoryText(sourceText), 400)
	data["outcome"], data["snapshot"] = outcome, revision
	data["runtime"], data["generation"], data["requirements"] = runtimeID, generation, requirements
	writeJSON(w, http.StatusOK, data)
}

func proposeProjectBotPreferences(ctx context.Context, tx *sql.Tx, a projectBotAssignment, message int64, body string) (string, error) {
	if body != "" && !botTextOK(body, projectBotRulesLimit) {
		return "", errors.New("项目规则过长或包含无效字符")
	}
	_, err := tx.ExecContext(ctx, `insert into project_bot_rule_proposals(project_id,id,version,old_rules,new_rules,assignment_id,message_id)
select project_id,?,rules_version,rules,?,?,? from project_bot_settings where project_id=?
on conflict(project_id) do update set id=excluded.id,version=excluded.version,old_rules=excluded.old_rules,new_rules=excluded.new_rules,
assignment_id=excluded.assignment_id,message_id=excluded.message_id`, uuid.NewString(), body, a.ID, message, a.ProjectID)
	return "已提出项目规则变更，请到 Bot 设置的「项目记忆」核对并确认。", err
}

func (s *Server) confirmProjectRuleProposal(ctx context.Context, project, id string, version int64, action string) (any, error) {
	if action != "approve" && action != "forget" {
		return nil, fmt.Errorf("%w：未知的规则操作", errProjectMemoryInput)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var storedVersion int64
	var storedAction string
	err = tx.QueryRowContext(ctx, `select version,action from project_bot_rule_proposal_receipts where project_id=? and proposal_id=?`, project, id).Scan(&storedVersion, &storedAction)
	if err == nil {
		if storedVersion != version || storedAction != action {
			return nil, errBotConflict
		}
		return map[string]string{"status": storedAction}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var p projectRuleProposal
	err = tx.QueryRowContext(ctx, `select id,version,old_rules,new_rules,assignment_id,message_id from project_bot_rule_proposals where project_id=?`, project).Scan(&p.ID, &p.Version, &p.Old, &p.New, &p.Assignment, &p.Event)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errBotConflict
	}
	if err != nil {
		return nil, err
	}
	if p.Version != version || p.ID != id {
		return p, errBotConflict
	}
	if action == "approve" {
		result, err := tx.ExecContext(ctx, `update project_bot_settings set rules=? where project_id=? and rules_version=? and rules=?`, p.New, project, p.Version, p.Old)
		if err != nil {
			return nil, err
		}
		if count, _ := result.RowsAffected(); count != 1 {
			return p, errBotConflict
		}
	}
	if _, err = tx.ExecContext(ctx, `insert into project_bot_rule_proposal_receipts(project_id,proposal_id,version,action) values(?,?,?,?)`, project, id, version, action); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `delete from project_bot_rule_proposals where project_id=? and id=?`, project, id); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	s.broadcastStateEvent(stEvProjectBot, project)
	return map[string]string{"status": action}, nil
}

var projectMemorySensitivePattern = regexp.MustCompile(`(?i)https?://[^\s<>"']+|[0-9a-f]{24,}|(?:ghp_|github_pat_|xox[baprs]-)[a-z0-9_-]+|eyJ[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+|[a-z]:\\[^ \t]+`)

func projectMemoryText(body string) string {
	body = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, redactAgentText(body))
	body = projectMemorySensitivePattern.ReplaceAllString(body, "[已脱敏]")
	return strings.Join(strings.Fields(body), " ")
}

func projectMemoryReason(state projectMemoryState, workspace string, n projectMemoryNote) string {
	if !state.Enabled {
		return "项目记忆已关闭"
	}
	if state.Workspace != workspace || n.Workspace != workspace {
		return "工作区标识已变化"
	}
	if n.State == "pending" {
		return "需要用户确认"
	}
	if n.State == "historical" {
		return "历史应用回执"
	}
	if n.Check != "" {
		return "仅在运行时、测试入口和配置匹配时取用"
	}
	return ""
}

func projectMemoryNoteBody(body string) string {
	body = projectMemoryText(body)
	if !botTextOK(body, 220) {
		return truncateBotRunes(body, 219)
	}
	return body
}

func projectMemoryKey(parts ...string) string {
	return projectMemoryDigest([]byte(strings.Join(parts, "\x00")))
}

func makeProjectMemoryNote(kind, source, assignment string, event int64, check, body, scope string, version int64) projectMemoryNote {
	return projectMemoryNote{ID: uuid.NewString(), Kind: kind, Source: source, Assignment: assignment, Event: event, Check: check,
		Body: projectMemoryNoteBody(body), Scope: scope, SourceVersion: version, Updated: time.Now().UTC()}
}

func insertProjectMemoryNote(ctx context.Context, tx *sql.Tx, project string, state projectMemoryState, n projectMemoryNote, topic string) error {
	if n.Body == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `insert into project_bot_memory_notes(project_id,id,state,kind,body,topic,scope,workspace,source,assignment_id,source_event,check_id,source_version,created_at,updated_at)
select ?,?,?,?,?,?,?,?,?,?,?,?,?,?,? where ?='check' or not exists(select 1 from project_bot_memory_notes where project_id=? and topic=? and state='forgotten')
on conflict(project_id,kind,source) do nothing`, project, n.ID, n.State, n.Kind, n.Body, topic, n.Scope, state.Workspace, n.Source, n.Assignment, n.Event, n.Check, n.SourceVersion, n.Updated, n.Updated, n.Kind, project, topic)
	if err != nil {
		return err
	}
	limit := 500
	if n.State == "pending" {
		limit = 100
	}
	_, err = tx.ExecContext(ctx, `update project_bot_memory_notes set state='expired',version=version+1,body='',scope=''
where project_id=? and id in (select id from project_bot_memory_notes where project_id=? and state=? order by updated_at desc,id limit -1 offset ?)`, project, project, n.State, limit)
	return err
}

func projectMemoryEventKey(id int64) string { return fmt.Sprintf("event:%d", id) }
func projectMemoryJSON(value any) string    { raw, _ := json.Marshal(value); return string(raw) }
