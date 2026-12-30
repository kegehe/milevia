package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	projectBotMessageLimit = 8000
	projectBotRulesLimit   = 4000
	projectBotNewTitle     = "新对话"
	projectBotDefaultAgent = "claude-code"
	projectBotCodexAgent   = "codex"
)

var (
	errBotDisabled = errors.New("请先开启项目 Bot 试验")
	errBotConflict = errors.New("委托状态已变化，请刷新后重试")
)

type projectBotTask struct {
	ID                 string   `json:"id"`
	Title              string   `json:"title"`
	Instruction        string   `json:"instruction"`
	State              string   `json:"state"`
	Priority           int      `json:"priority"`
	Attempts           int      `json:"attempts"`
	Report             string   `json:"report,omitempty"`
	Kind               string   `json:"kind"`
	DependsOn          []string `json:"dependsOn,omitempty"`
	HasDraft           bool     `json:"hasDraft,omitempty"`
	CargoTest          []string `json:"cargoTest,omitempty"`
	BoardTaskID        string   `json:"boardTaskId,omitempty"`
	sequence           int64
	reportDependencies string
}

type projectBotQuestion struct {
	ID     string `json:"id"`
	TaskID string `json:"taskId,omitempty"`
	Text   string `json:"text"`
	Answer string `json:"answer,omitempty"`
}

type projectBotAssignment struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"projectId"`
	Title     string    `json:"title"`
	State     string    `json:"state"`
	Revision  string    `json:"revision,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
	Version   int64     `json:"version"`
	Code      bool      `json:"code"`
	Result    int64     `json:"resultVersion"`
	AgentID   string    `json:"agentId"`

	coord             bool
	work              bool
	active            string
	peer              string
	chatActive        string
	turns             int
	requirements      int64
	rules             string
	chatCursor        int64
	chatNeedsRetry    bool
	goalReviewVersion int64
}

type projectBotSettings struct {
	Enabled bool   `json:"enabled"`
	Rules   string `json:"rules"`
	AgentID string `json:"agentId"`
}

type projectBotAgentOption struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

type projectBotEvent struct {
	ID                 int64                     `json:"id"`
	Kind               string                    `json:"kind"`
	Text               string                    `json:"text"`
	TaskID             string                    `json:"taskId,omitempty"`
	At                 time.Time                 `json:"at"`
	ResultVersion      int64                     `json:"resultVersion,omitempty"`
	References         []projectBotTaskReference `json:"taskReferences,omitempty"`
	Media              []projectBotMediaPart     `json:"media,omitempty"`
	memoryDependencies string
}

type projectBotTaskReference struct {
	TaskID string `json:"taskId"`
	Text   string `json:"text"`
}

func (s *Server) migrateProjectBot(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
create table if not exists project_bot_settings (
 project_id text primary key references projects(id) on delete cascade,
 enabled integer not null check(enabled in (0,1))
);
create table if not exists project_bot_assignments (
 id text primary key, project_id text not null references projects(id) on delete cascade,
 title text not null, state text not null default 'open', revision text not null default '',
 coord integer not null default 1, work integer not null default 0, active text not null default '',
 turns integer not null default 0, version integer not null default 1, updated_at datetime not null
);
create index if not exists project_bot_assignment_project on project_bot_assignments(project_id, updated_at, id);
create table if not exists project_bot_tasks (
 id text primary key, assignment_id text not null references project_bot_assignments(id) on delete cascade,
 title text not null, instruction text not null, state text not null default 'queued',
 priority integer not null default 0, attempts integer not null default 0, report text not null default ''
);
create index if not exists project_bot_task_queue on project_bot_tasks(assignment_id, state, priority);
create table if not exists project_bot_goal_reviews (
 assignment_id text not null references project_bot_assignments(id) on delete cascade,
 result_version integer not null, requirements integer not null,
 task_id text not null references project_bot_tasks(id) on delete cascade,
 task_revision integer not null, instruction text not null,
 check_id text not null, explanation text not null, turn_id text not null, created_at datetime not null,
 primary key(assignment_id,result_version,requirements,task_id,task_revision)
);
create table if not exists project_bot_planner_faults (
 assignment_id text primary key references project_bot_assignments(id) on delete cascade,
 fingerprint text not null, question_id text not null default ''
);
create table if not exists project_bot_worker_notes (
 id integer primary key autoincrement,
 assignment_id text not null references project_bot_assignments(id) on delete cascade,
 sender_id text not null references project_bot_tasks(id) on delete cascade,
 target_id text not null references project_bot_tasks(id) on delete cascade,
 target_revision integer not null, requirements integer not null,
 text text not null, created_at datetime not null,
 unique(assignment_id,sender_id,target_id,target_revision,requirements,text)
);
create table if not exists project_bot_wakeups (
 assignment_id text not null references project_bot_assignments(id) on delete cascade,
 lane text not null, failures integer not null, ready_at integer not null,
 primary key(assignment_id,lane)
);
create table if not exists project_bot_verified_progress (
 task_id text not null references project_bot_tasks(id) on delete cascade,
 task_revision integer not null, candidate_id text not null,
 command text not null,
 primary key(task_id,task_revision,candidate_id,command)
);
create table if not exists project_bot_rework (
 task_id text primary key references project_bot_tasks(id) on delete cascade,
 candidate_id text not null, generation integer not null, observation text not null
);
create table if not exists project_bot_diagnostics (
 task_id text primary key references project_bot_tasks(id) on delete cascade,
 candidate_id text not null, generation integer not null, evidence integer not null
);
create table if not exists project_bot_review_answers (
 question_id text primary key references project_bot_questions(id) on delete cascade,
 candidate_id text not null references project_bot_candidates(id) on delete cascade,
 generation integer not null
);
create table if not exists project_bot_questions (
 id text primary key, assignment_id text not null references project_bot_assignments(id) on delete cascade,
 task_id text not null default '', text text not null, answer text not null default '', closed integer not null default 0
);
create index if not exists project_bot_question_assignment on project_bot_questions(assignment_id, closed);
create table if not exists project_bot_events (
 id integer primary key autoincrement, assignment_id text not null references project_bot_assignments(id) on delete cascade,
 kind text not null, text text not null, task_id text not null default '', at datetime not null
);
create index if not exists project_bot_event_assignment on project_bot_events(assignment_id, id);
create index if not exists project_bot_chat_events on project_bot_events(assignment_id, id) where kind='chat';
create table if not exists project_bot_chat_actions (
 message_id integer not null references project_bot_events(id) on delete cascade,
 action_key text not null, response text not null,
 primary key(message_id,action_key)
);
create table if not exists project_bot_acceptance (
 assignment_id text primary key references project_bot_assignments(id) on delete cascade,
 source_event integer not null references project_bot_events(id) on delete cascade,
 checks text not null
);
create table if not exists project_bot_apply_operations (
 assignment_id text not null references project_bot_assignments(id) on delete cascade,
 message_id integer primary key references project_bot_events(id) on delete cascade,
 result_version integer not null,
 revision text not null,
 source text not null,
 directory_identity text not null,
 container text not null,
 files blob not null,
 response text not null,
 state text not null default 'pending' check(state in ('pending','applied','interrupted','conflict')),
 created_at datetime not null,
 updated_at datetime not null
);
create index if not exists project_bot_apply_pending on project_bot_apply_operations(message_id) where state='pending';
create table if not exists project_bot_receipts (
 project_id text not null references projects(id) on delete cascade, request_id text not null,
 payload text not null, assignment_id text not null references project_bot_assignments(id) on delete cascade,
 primary key(project_id, request_id)
);
create table if not exists project_bot_turns (
 id text primary key, assignment_id text not null references project_bot_assignments(id) on delete cascade,
 task_id text not null default '', epoch integer not null, allow_work integer not null,
 container text not null, pid integer not null default 0, birth text not null default '',
 state text not null, created_at datetime not null, ended_at datetime
);
create index if not exists project_bot_turn_assignment on project_bot_turns(assignment_id,created_at,id);`)
	if err != nil {
		return err
	}
	for _, table := range []string{"project_bot_settings", "project_bot_assignments"} {
		if err := ensureColumn(ctx, s.db, table, "rules", "text not null default ''"); err != nil {
			return err
		}
		if err := ensureColumn(ctx, s.db, table, "agent_id", "text not null default '"+projectBotDefaultAgent+"'"); err != nil {
			return err
		}
	}
	if err := ensureColumn(ctx, s.db, "project_bot_assignments", "chat_cursor", "integer not null default 0"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_assignments", "pending_goal_version", "integer not null default 0"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_assignments", "goal_review_version", "integer not null default 0"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_assignments", "worker_followup", "integer not null default 0"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_assignments", "peer_active", "text not null default ''"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_assignments", "chat_active", "text not null default ''"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_assignments", "chat_needs_retry", "integer not null default 0"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_assignments", "paused_by_settings", "integer not null default 0"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_settings", "home_id", "text not null default ''"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_events", "result_version", "integer not null default 0"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_turns", "activity_json", "text not null default ''"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_turns", "worker_progress", "text not null default ''"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_tasks", "cargo_test", "text not null default ''"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_tasks", "board_task_id", "text not null default ''"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_tasks", "board_task_stamp", "text not null default ''"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_tasks", "auto_retry_revision", "integer not null default -1"); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `create index if not exists project_bot_task_board on project_bot_tasks(board_task_id) where board_task_id<>''`); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `create table if not exists project_bot_memories (
 id integer primary key autoincrement, assignment_id text not null references project_bot_assignments(id) on delete cascade,
 kind text not null, text text not null, source_event integer not null default 0, created_at datetime not null, updated_at datetime not null
); create index if not exists project_bot_memory_assignment on project_bot_memories(assignment_id,updated_at,id);`); err != nil {
		return err
	}
	for _, table := range []string{"project_bot_tasks", "project_bot_turns"} {
		if err := ensureColumn(ctx, s.db, table, "task_revision", "integer not null default 0"); err != nil {
			return err
		}
	}
	if err := s.migrateProjectBotCode(ctx); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, projectBotSnapshotSchema); err != nil {
		return err
	}
	if err := s.migrateProjectBotGoalReviews(ctx); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "project_bot_snapshot_files", "directory", "integer not null default 0"); err != nil {
		return err
	}
	if err := s.migrateProjectMemory(ctx); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, projectBotMediaSchema); err != nil {
		return err
	}
	// Keep an unfinished conversation turn recoverable when upgrading the database.
	_, err = s.db.ExecContext(ctx, `update project_bot_assignments as a set chat_active=active,active=''
where a.active<>'' and a.chat_active='' and exists(select 1 from project_bot_turns t where t.id=a.active and t.assignment_id=a.id and t.chat_through>0)`)
	return err
}

const projectBotAssignmentFields = `id,project_id,title,state,revision,updated_at,version,coord,work,active,peer_active,chat_active,turns,code_enabled,result_version,requirements,rules,chat_cursor,chat_needs_retry,agent_id,goal_review_version`

func scanProjectBotAssignment(row interface{ Scan(...any) error }) (a projectBotAssignment, err error) {
	err = row.Scan(&a.ID, &a.ProjectID, &a.Title, &a.State, &a.Revision, &a.UpdatedAt, &a.Version,
		&a.coord, &a.work, &a.active, &a.peer, &a.chatActive, &a.turns, &a.Code, &a.Result, &a.requirements, &a.rules, &a.chatCursor, &a.chatNeedsRetry, &a.AgentID, &a.goalReviewVersion)
	return a, err
}

func loadProjectBotAssignment(ctx context.Context, q sqlQueryer, projectID, id string) (projectBotAssignment, error) {
	return scanProjectBotAssignment(q.QueryRowContext(ctx, `select `+projectBotAssignmentFields+` from project_bot_assignments where project_id=? and id=?`, projectID, id))
}

func projectBotEnabled(ctx context.Context, q sqlQueryer, projectID string) (bool, error) {
	var enabled bool
	err := q.QueryRowContext(ctx, `select enabled from project_bot_settings where project_id=?`, projectID).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return enabled, err
}

const projectBotAssignmentActive = `(a.active<>'' or a.chat_active<>'' or exists(
select 1 from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id
where c.assignment_id=a.id and k.state in ('running','unknown')))`

func (s *Server) projectBotHasActiveTurns(ctx context.Context, projectID string) (bool, error) {
	var active bool
	err := s.db.QueryRowContext(ctx, `select exists(select 1 from project_bot_assignments a where a.project_id=? and `+projectBotAssignmentActive+`)`, projectID).Scan(&active)
	return active, err
}

func touchProjectBot(ctx context.Context, tx *sql.Tx, id string) error {
	if err := syncProjectBotBoardTasks(ctx, tx, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `update project_bot_assignments set version=version+1,updated_at=? where id=?`, time.Now().UTC(), id)
	return err
}

func appendProjectBotEvent(ctx context.Context, tx *sql.Tx, id, kind, body, task string, refs ...projectMemoryRef) error {
	dependencies := "[]"
	if len(refs) > 0 {
		dependencies = projectMemoryJSON(refs)
	}
	_, err := tx.ExecContext(ctx, `insert into project_bot_events(assignment_id,kind,text,task_id,at,memory_dependencies) values(?,?,?,?,?,?)`,
		id, kind, body, task, time.Now().UTC(), dependencies)
	return err
}

type projectBotDetail struct {
	GoalReview        []projectBotGoalItem         `json:"goalReview,omitempty"`
	AcceptanceChecks  []projectBotAcceptanceStatus `json:"acceptanceChecks,omitempty"`
	ResultDeliverable bool                         `json:"resultDeliverable"`
	ParallelTasks     int                          `json:"parallelTasks,omitempty"`
	Assignment        projectBotAssignment         `json:"assignment"`
	Activity          *projectBotActivity          `json:"activity,omitempty"`
	ChatActivity      *projectBotActivity          `json:"chatActivity,omitempty"`
	Usage             *projectBotUsageSummary      `json:"usage,omitempty"`
	Active            bool                         `json:"active"`
	WorkActive        bool                         `json:"workActive"`
	CheckExitPending  bool                         `json:"checkExitPending,omitempty"`
	Queued            bool                         `json:"queued"`
	ChatPending       bool                         `json:"chatPending"`
	ChatActive        bool                         `json:"chatActive"`
	ServiceWaiting    bool                         `json:"serviceWaiting,omitempty"`
	ChatNeedsRetry    bool                         `json:"chatNeedsRetry"`
	Tasks             []projectBotTask             `json:"tasks"`
	Questions         []projectBotQuestion         `json:"questions"`
	Events            []projectBotEvent            `json:"events"`
	Changes           []projectBotChangedPath      `json:"changes"`
	Checks            []projectBotCheckSummary     `json:"checks"`
}

func loadProjectBotDetail(ctx context.Context, tx *sql.Tx, a projectBotAssignment) (projectBotDetail, error) {
	detail := projectBotDetail{Assignment: a, Active: a.active != "" || a.chatActive != "", WorkActive: a.active != "", ChatActive: a.chatActive != "", Queued: a.coord, ChatNeedsRetry: a.chatNeedsRetry, Tasks: []projectBotTask{}, Questions: []projectBotQuestion{}, Events: []projectBotEvent{}}
	if a.peer != "" {
		detail.ParallelTasks = 2
	}
	if a.Result > 0 {
		items, err := loadProjectBotGoals(ctx, tx, a)
		if err != nil {
			return detail, err
		}
		acceptance, err := loadProjectBotAcceptance(ctx, tx, a)
		if err != nil {
			return detail, err
		}
		detail.GoalReview = items
		detail.AcceptanceChecks = acceptance.statuses()
		detail.ResultDeliverable, err = projectBotDeliveryReadyForGoals(ctx, tx, a, items, acceptance)
		if err != nil {
			return detail, err
		}
	}
	if a.active == "" && a.Code {
		checking, err := projectBotHasUnconfirmedChecks(ctx, tx, a.ID)
		if err != nil {
			return detail, err
		}
		if checking {
			detail.Active, detail.WorkActive, detail.CheckExitPending = true, true, true
		}
	}
	pending, err := projectBotHasPendingChat(ctx, tx, a)
	if err != nil {
		return detail, err
	}
	detail.ChatPending = pending
	if a.State == "open" && !detail.Active {
		lane := "work"
		if pending {
			lane = "chat"
		}
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_wakeups where assignment_id=? and lane=? and ready_at>?)`, a.ID, lane, time.Now().Unix()).Scan(&detail.ServiceWaiting); err != nil {
			return detail, err
		}
	}
	rows, err := tx.QueryContext(ctx, `select t.id,t.title,t.instruction,t.state,t.priority,t.attempts,t.report,t.report_dependencies,t.kind,t.rowid,
coalesce((select group_concat(d.precedent_id) from project_bot_dependencies d where d.task_id=t.id),''),
 exists(select 1 from project_bot_candidates c where c.task_id=t.id and c.assignment_id=t.assignment_id),t.cargo_test,t.board_task_id,`+projectBotBoardBindingCurrent+`
from project_bot_tasks t where assignment_id=? order by priority desc,rowid`, a.ID)
	if err != nil {
		return detail, err
	}
	for rows.Next() {
		var item projectBotTask
		var dependencies, cargoTest, boardTaskID string
		var boardCurrent bool
		if err := rows.Scan(&item.ID, &item.Title, &item.Instruction, &item.State, &item.Priority, &item.Attempts, &item.Report, &item.reportDependencies, &item.Kind, &item.sequence, &dependencies, &item.HasDraft, &cargoTest, &boardTaskID, &boardCurrent); err != nil {
			rows.Close()
			return detail, err
		}
		if dependencies != "" {
			item.DependsOn = strings.Split(dependencies, ",")
		}
		if cargoTest != "" {
			if err := json.Unmarshal([]byte(cargoTest), &item.CargoTest); err != nil {
				rows.Close()
				return detail, err
			}
		}
		item.BoardTaskID = boardTaskID
		if !boardCurrent && (item.State == "queued" || item.State == "review") {
			item.State = "board_changed"
		}
		detail.Tasks = append(detail.Tasks, item)
	}
	if err := rows.Err(); err != nil {
		return detail, err
	}
	rows.Close()
	states := make(map[string]string, len(detail.Tasks))
	for _, task := range detail.Tasks {
		states[task.ID] = task.State
	}
	for i := range detail.Tasks {
		task := &detail.Tasks[i]
		if task.State != "queued" && task.State != "review" {
			continue
		}
		for _, dependency := range task.DependsOn {
			if states[dependency] != "done" {
				task.State = "waiting_dependency"
				break
			}
		}
		detail.Queued = detail.Queued || task.State != "waiting_dependency"
	}
	rows, err = tx.QueryContext(ctx, `select id,task_id,text,answer from project_bot_questions where assignment_id=? and closed=0 order by rowid`, a.ID)
	if err != nil {
		return detail, err
	}
	for rows.Next() {
		var item projectBotQuestion
		if err := rows.Scan(&item.ID, &item.TaskID, &item.Text, &item.Answer); err != nil {
			rows.Close()
			return detail, err
		}
		item.Text = redactAgentText(item.Text)
		detail.Questions = append(detail.Questions, item)
	}
	if err := rows.Err(); err != nil {
		return detail, err
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx, `select id,kind,text,task_id,at,result_version,memory_dependencies from (
 select id,kind,text,task_id,at,result_version,memory_dependencies from (select id,kind,text,task_id,at,result_version,memory_dependencies from project_bot_events where assignment_id=? and kind not in ('evidence','apply_preview') order by id desc limit 100)
 union all
 select id,kind,text,task_id,at,result_version,memory_dependencies from (select id,kind,text,task_id,at,result_version,memory_dependencies from project_bot_events where assignment_id=? and kind='evidence' order by id desc limit 40)
) order by id`, a.ID, a.ID)
	if err != nil {
		return detail, err
	}
	defer rows.Close()
	for rows.Next() {
		var item projectBotEvent
		if err := rows.Scan(&item.ID, &item.Kind, &item.Text, &item.TaskID, &item.At, &item.ResultVersion, &item.memoryDependencies); err != nil {
			return detail, err
		}
		detail.Events = append(detail.Events, item)
	}
	if err := rows.Err(); err != nil {
		return detail, err
	}
	rows.Close()
	if err := attachProjectBotMedia(ctx, tx, a.ID, detail.Events); err != nil {
		return detail, err
	}
	if a.Code {
		detail.Changes, detail.Checks, err = projectBotResultSummary(ctx, tx, a)
	}
	return detail, err
}

func (s *Server) registerProjectBotRoutes(r chi.Router) {
	r.Route("/api/projects/{projectID}/bots", func(r chi.Router) {
		r.Get("/", s.projectBotListHTTP)
		r.Get("/agents", s.projectBotAgentsHTTP)
		r.Put("/settings", s.projectBotSettingsHTTP)
		r.Get("/media-settings", s.projectBotMediaSettingsHTTP)
		r.Put("/media-settings", s.projectBotMediaSettingsHTTP)
		r.Post("/media", s.stageProjectBotMediaHTTP)
		r.Delete("/media/{mediaID}", s.discardProjectBotMediaHTTP)
		r.Get("/memory", s.projectMemoryHTTP)
		r.Put("/memory", s.projectMemoryHTTP)
		r.Get("/memory/{memoryID}", s.projectMemoryHTTP)
		r.Put("/memory/{memoryID}", s.projectMemoryHTTP)
		r.Post("/assignments", s.projectBotMessageHTTP)
		r.Get("/assignments/{assignmentID}", s.projectBotDetailHTTP)
		r.Post("/assignments/{assignmentID}/messages", s.projectBotMessageHTTP)
		r.Post("/assignments/{assignmentID}/control", s.projectBotControlHTTP)
		r.Post("/assignments/{assignmentID}/questions/{questionID}/answer", s.projectBotMessageHTTP)
		r.Get("/assignments/{assignmentID}/changes", s.projectBotChangesHTTP)
		r.Get("/assignments/{assignmentID}/patch", s.projectBotPatchHTTP)
		r.Get("/assignments/{assignmentID}/workspace", s.projectBotWorkspaceHTTP)
		r.Get("/assignments/{assignmentID}/events", s.projectBotHistoryHTTP)
		r.Get("/assignments/{assignmentID}/media/{mediaID}", s.readProjectBotMediaHTTP)
		r.Head("/assignments/{assignmentID}/media/{mediaID}", s.readProjectBotMediaHTTP)
		r.Post("/assignments/{assignmentID}/media/{mediaID}/ticket", s.readProjectBotMediaHTTP)
		r.Get("/assignments/{assignmentID}/media/{mediaID}/analysis", s.readProjectBotMediaAnalysisHTTP)
		r.Post("/assignments/{assignmentID}/media/{mediaID}/analysis", s.controlProjectBotMediaHTTP)
	})
}

func (s *Server) projectBotProject(w http.ResponseWriter, r *http.Request) (Project, bool) {
	project, err := s.getProjectByID(r.Context(), chi.URLParam(r, "projectID"))
	if err != nil {
		writeProjectResolveError(w, err)
		return Project{}, false
	}
	return project, true
}

func projectBotSupported(project Project) bool {
	return runtime.GOOS == "windows" && (project.Runner == "" || project.Runner == "windows-local")
}

func (s *Server) projectBotAgentsHTTP(w http.ResponseWriter, r *http.Request) {
	project, ok := s.projectBotProject(w, r)
	if !ok {
		return
	}
	var entries []AgentCatalogEntry
	for _, entry := range agentCatalog() {
		if projectBotAgentIntegrated(entry.ID) {
			entries = append(entries, entry)
		}
	}
	options := make([]projectBotAgentOption, len(entries))
	var probes sync.WaitGroup
	for i, entry := range entries {
		probes.Go(func() { options[i] = s.projectBotAgentAvailability(r.Context(), project, entry) })
	}
	probes.Wait()
	writeJSON(w, http.StatusOK, options)
}

func projectBotAgentIntegrated(agentID string) bool {
	return agentID == projectBotDefaultAgent || agentID == projectBotCodexAgent
}

func (s *Server) projectBotAgentAvailability(ctx context.Context, project Project, entry AgentCatalogEntry) projectBotAgentOption {
	option := projectBotAgentOption{ID: entry.ID, Name: entry.Name}
	if !projectBotSupported(project) {
		option.Reason = "Bot 试验需要 Windows 本机项目"
		return option
	}
	if _, err := s.projectBotAgentBinary(entry.ID); err != nil {
		option.Reason = err.Error()
		return option
	}
	if entry.ID == projectBotCodexAgent {
		if _, err := readProjectBotCodexSettings(); err != nil {
			option.Reason = err.Error()
			return option
		}
		if projectBotCodexAPIKey() != "" {
			option.Available = true
			option.Reason = "已配置 API 凭据，有效性以执行结果为准"
			return option
		}
	}
	runnerID := s.localRunnerID()
	target := s.resolveAgentTargetEnv(runnerID, "")
	runner := s.agentClaudeRunnerFor(target)
	if entry.ID == projectBotCodexAgent {
		runner = s.codexRunnerFor(target)
	}
	auth := s.agentAuthFor(ctx, runnerID, entry, runner, false)
	option.Available = true
	switch auth.state {
	case agentAuthLoggedOut:
		option.Available = false
		option.Reason = "请先登录 " + entry.Name + " 或配置 API 凭据"
	case agentAuthConfigured:
		option.Reason = "已配置 API 凭据，有效性以执行结果为准"
	case agentAuthLoggedIn:
	default:
		option.Reason = "未能确认登录状态，以实际执行结果为准"
	}
	return option
}

func (s *Server) projectBotListHTTP(w http.ResponseWriter, r *http.Request) {
	project, ok := s.projectBotProject(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	settings := projectBotSettings{Enabled: true, AgentID: projectBotDefaultAgent}
	var homeID string
	err := s.db.QueryRowContext(ctx, `select enabled,rules,home_id,agent_id from project_bot_settings where project_id=?`, project.ID).Scan(&settings.Enabled, &settings.Rules, &homeID, &settings.AgentID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeProjectBotError(w, err)
		return
	}
	rows, err := s.db.QueryContext(ctx, `select `+projectBotAssignmentFields+` from project_bot_assignments where project_id=? order by updated_at desc,id limit 100`, project.ID)
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	defer rows.Close()
	items := []projectBotAssignment{}
	for rows.Next() {
		a, err := scanProjectBotAssignment(rows)
		if err != nil {
			writeProjectBotError(w, err)
			return
		}
		items = append(items, a)
	}
	if err := rows.Err(); err != nil {
		writeProjectBotError(w, err)
		return
	}
	supported := projectBotSupported(project)
	var source, sourceError string
	if supported {
		_, kind, err := projectBotSource(project.Path)
		source = kind
		if err != nil {
			sourceError = err.Error()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"supported": supported, "enabled": settings.Enabled, "rules": settings.Rules, "assignments": items, "homeId": homeID,
		"agentId": settings.AgentID,
		"code":    supported && projectBotCodeAvailable(), "source": source, "sourceError": sourceError})
}

func (s *Server) projectBotSettingsHTTP(w http.ResponseWriter, r *http.Request) {
	project, ok := s.projectBotProject(w, r)
	if !ok {
		return
	}
	var input struct {
		Enabled *bool   `json:"enabled"`
		Rules   *string `json:"rules"`
		AgentID *string `json:"agentId"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if !decodeLimited(w, r, &input, "试验设置无效") {
		return
	}
	if input.Enabled == nil && input.Rules == nil && input.AgentID == nil {
		writeError(w, http.StatusBadRequest, errors.New("请提供要保存的 Bot 设置"))
		return
	}
	if !projectBotSupported(project) && (input.Rules != nil || input.AgentID != nil || input.Enabled != nil && *input.Enabled) {
		writeError(w, http.StatusBadRequest, errors.New("Bot 试验目前需要 Windows 本机项目"))
		return
	}
	if input.AgentID != nil {
		entry, ok := agentByID(*input.AgentID)
		if !ok {
			writeError(w, http.StatusBadRequest, errors.New("未知 Agent"))
			return
		}
		if option := s.projectBotAgentAvailability(r.Context(), project, entry); !option.Available {
			writeError(w, http.StatusConflict, errors.New(option.Reason))
			return
		}
	}
	if input.Rules != nil {
		*input.Rules = strings.TrimSpace(*input.Rules)
		if *input.Rules != "" && !botTextOK(*input.Rules, projectBotRulesLimit) {
			writeError(w, http.StatusBadRequest, errors.New("项目规则过长或包含无效字符"))
			return
		}
	}
	ctx := r.Context()
	if input.Enabled != nil {
		s.projectMemory.handoff.Lock()
		defer s.projectMemory.handoff.Unlock()
	}
	if s.projectBot != nil {
		s.projectBot.mu.Lock()
		defer s.projectBot.mu.Unlock()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	defer tx.Rollback()
	var settings projectBotSettings
	err = tx.QueryRowContext(ctx, `insert into project_bot_settings(project_id,enabled,rules,agent_id) values(?,coalesce(?,1),coalesce(?,''),coalesce(?,?))
on conflict(project_id) do update set enabled=coalesce(?,enabled),rules=coalesce(?,rules),agent_id=coalesce(?,agent_id) returning enabled,rules,agent_id`,
		project.ID, input.Enabled, input.Rules, input.AgentID, projectBotDefaultAgent, input.Enabled, input.Rules, input.AgentID).Scan(&settings.Enabled, &settings.Rules, &settings.AgentID)
	if err == nil && input.Enabled != nil {
		now := time.Now().UTC()
		if settings.Enabled {
			_, err = tx.ExecContext(ctx, `update project_bot_assignments set state='open',paused_by_settings=0,version=version+1,updated_at=?
 where project_id=? and state='paused' and paused_by_settings=1`, now, project.ID)
		} else {
			_, err = tx.ExecContext(ctx, `update project_bot_assignments set state='paused',paused_by_settings=1,version=version+1,updated_at=?
 where project_id=? and state='open'`, now, project.ID)
		}
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	if input.Enabled != nil {
		if settings.Enabled {
			s.wakeProjectBot()
			s.wakeProjectMemory()
		} else {
			s.cancelProjectMemory(project.ID)
		}
	}
	writeJSON(w, http.StatusOK, settings)
	s.broadcastStateEvent(stEvProjectBot, project.ID)
}

func (s *Server) projectBotDetailHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	defer tx.Rollback()
	a, err := loadProjectBotAssignment(ctx, tx, chi.URLParam(r, "projectID"), chi.URLParam(r, "assignmentID"))
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	detail, err := loadProjectBotDetail(ctx, tx, a)
	if err == nil {
		detail.Activity, detail.ChatActivity, err = s.loadProjectBotActivities(ctx, tx, a)
	}
	if err == nil {
		detail.Usage, err = loadProjectBotUsageSummary(ctx, tx, a.ID)
	}
	if err == nil && a.State == "open" && !detail.Queued {
		err = tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_tasks t
where t.assignment_id=? and t.state in ('queued','review') and `+projectBotDependenciesReady+`)`, a.ID).Scan(&detail.Queued)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) projectBotHistoryHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := loadProjectBotAssignment(ctx, s.db, chi.URLParam(r, "projectID"), chi.URLParam(r, "assignmentID"))
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	query := r.URL.Query()
	cursor, direction := query.Get("before"), "id<? order by id desc"
	if query.Has("after") && !query.Has("before") {
		cursor, direction = query.Get("after"), "id>? order by id asc"
	}
	position, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil || position < 1 || (query.Has("before") && query.Has("after")) {
		writeError(w, http.StatusBadRequest, errors.New("消息分页位置无效"))
		return
	}
	rows, err := s.db.QueryContext(ctx, `select id,kind,text,task_id,at,result_version from project_bot_events where assignment_id=? and kind not in ('evidence','apply_preview') and `+direction+` limit 51`, a.ID, position)
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	defer rows.Close()
	events := []projectBotEvent{}
	for rows.Next() {
		var e projectBotEvent
		if err := rows.Scan(&e.ID, &e.Kind, &e.Text, &e.TaskID, &e.At, &e.ResultVersion); err != nil {
			writeProjectBotError(w, err)
			return
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		writeProjectBotError(w, err)
		return
	}
	more := len(events) > 50
	if more {
		events = events[:50]
	}
	rows.Close()
	if err := attachProjectBotMedia(ctx, s.db, a.ID, events); err != nil {
		writeProjectBotError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "hasMore": more})
}

type projectBotInput struct {
	Text      string   `json:"text"`
	Mode      string   `json:"mode"`
	RequestID string   `json:"clientRequestId"`
	TaskIDs   []string `json:"taskIds"`
	MediaIDs  []string `json:"mediaIds,omitempty"`
}

func (s *Server) projectBotMessageHTTP(w http.ResponseWriter, r *http.Request) {
	project, ok := s.projectBotProject(w, r)
	if !ok {
		return
	}
	var input projectBotInput
	r.Body = http.MaxBytesReader(w, r.Body, 48<<10)
	if !decodeLimited(w, r, &input, "Bot 消息无效") {
		return
	}
	input.Text = strings.TrimSpace(input.Text)
	questionID := chi.URLParam(r, "questionID")
	if questionID != "" {
		input.Mode = "answer"
	} else if input.Mode == "" {
		input.Mode = "chat"
	}
	if !projectBotSupported(project) || (!botTextOK(input.Text, projectBotMessageLimit) && !(input.Text == "" && len(input.MediaIDs) > 0)) || !botTextOK(input.RequestID, 100) ||
		!validProjectBotMediaIDs(input.MediaIDs) ||
		(input.Mode != "chat" && input.Mode != "ask" && input.Mode != "work" && input.Mode != "code" && (input.Mode != "answer" || questionID == "")) ||
		len(input.TaskIDs) > 12 || (questionID != "" && len(input.TaskIDs) > 0) {
		writeError(w, http.StatusBadRequest, errors.New("请提供有效的项目、消息和请求编号"))
		return
	}
	if input.Mode == "code" && !projectBotCodeAvailable() {
		writeError(w, http.StatusConflict, errors.New("当前机器没有通过代码执行隔离检查"))
		return
	}
	a, err := s.acceptProjectBotMessage(r.Context(), project.ID, chi.URLParam(r, "assignmentID"), questionID, input)
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	if input.immediateCommand() == "stop" {
		s.cancelProjectMemoryAssignment(a.ID)
	}
	_, _ = s.bindProjectMemoryWorkspace(r.Context(), project)
	s.wakeProjectBot()
	s.broadcastStateEvent(stEvProjectBot, project.ID)
	writeJSON(w, http.StatusAccepted, a)
}

func botTextOK(value string, maxRunes int) bool {
	return value != "" && utf8.ValidString(value) && utf8.RuneCountInString(value) <= maxRunes && !strings.ContainsRune(value, 0)
}

func (input projectBotInput) immediateCommand() string {
	if input.Mode != "chat" || len(input.TaskIDs) != 0 || len(input.MediaIDs) != 0 {
		return ""
	}
	// Require a complete, explicit command. Questions and quoted instructions
	// continue through the ordinary conversation.
	switch strings.TrimSpace(strings.TrimRight(strings.TrimSpace(input.Text), "。！!.")) {
	case "立即停止", "立刻停止", "立刻停", "立即停止当前工作", "立刻停止当前工作":
		return "stop"
	case "开启新对话", "新开对话", "开始新对话", "从当前 HEAD 开启新对话", "从当前目录开启新对话":
		return "new"
	default:
		return ""
	}
}

func projectBotMessageTitle(text string) string {
	if text == "" {
		return "附件消息"
	}
	title := []rune(strings.SplitN(text, "\n", 2)[0])
	return string(title[:min(len(title), 54)])
}

func (s *Server) acceptProjectBotMessage(ctx context.Context, projectID, id, questionID string, input projectBotInput) (projectBotAssignment, error) {
	command := input.immediateCommand()
	draftAssignment := id
	bot := s.projectBot
	if command == "stop" && bot != nil {
		// Serialize stop with the process registration and resume handshake.
		bot.mu.Lock()
		defer bot.mu.Unlock()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return projectBotAssignment{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `insert into project_bot_settings(project_id,enabled,rules,agent_id) values(?,1,'',?) on conflict(project_id) do nothing`, projectID, projectBotDefaultAgent); err != nil {
		return projectBotAssignment{}, err
	}
	body, _ := json.Marshal(append([]string{id, questionID, input.Mode, input.Text}, input.TaskIDs...))
	if len(input.MediaIDs) != 0 {
		body, _ = json.Marshal([]any{id, questionID, input.Mode, input.Text, input.TaskIDs, input.MediaIDs})
	}
	fingerprint := sha256.Sum256(body)
	payloadKey := hex.EncodeToString(fingerprint[:])
	var previousID, previousBody string
	err = tx.QueryRowContext(ctx, `select assignment_id,payload from project_bot_receipts where project_id=? and request_id=?`, projectID, input.RequestID).Scan(&previousID, &previousBody)
	if err == nil {
		if previousBody != payloadKey {
			return projectBotAssignment{}, errBotConflict
		}
		return loadProjectBotAssignment(ctx, tx, projectID, previousID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return projectBotAssignment{}, err
	}
	enabled, err := projectBotEnabled(ctx, tx, projectID)
	if err != nil || (!enabled && command != "stop") {
		return projectBotAssignment{}, errors.Join(err, errBotDisabled)
	}
	now := time.Now().UTC()
	useHome := id == "" && input.Mode == "chat"
	var homeID string
	if useHome || command == "new" {
		if err := tx.QueryRowContext(ctx, `select home_id from project_bot_settings where project_id=?`, projectID).Scan(&homeID); err != nil {
			return projectBotAssignment{}, err
		}
	}
	if useHome {
		id = homeID
	}
	if command == "new" {
		if id != homeID {
			return projectBotAssignment{}, errors.Join(errBotConflict, errors.New("请回到主对话后再开启新对话"))
		}
		if id != "" {
			if err := appendProjectBotEvent(ctx, tx, id, "command", input.Text, ""); err != nil {
				return projectBotAssignment{}, err
			}
		}
		id = ""
	}
	if id == "" {
		if command == "stop" {
			return projectBotAssignment{}, errors.Join(errBotConflict, errors.New("当前没有 Bot 对话可停止"))
		}
		id = uuid.NewString()
		title := projectBotMessageTitle(input.Text)
		if command == "new" {
			title = projectBotNewTitle
		}
		if _, err := tx.ExecContext(ctx, `insert into project_bot_assignments(id,project_id,title,updated_at,rules,coord,agent_id)
select ?,project_id,?,?,rules,?,agent_id from project_bot_settings where project_id=?`, id, title, now, input.Mode != "chat", projectID); err != nil {
			return projectBotAssignment{}, err
		}
	}
	if useHome || command == "new" {
		if _, err := tx.ExecContext(ctx, `update project_bot_settings set home_id=? where project_id=?`, id, projectID); err != nil {
			return projectBotAssignment{}, err
		}
	}
	a, err := loadProjectBotAssignment(ctx, tx, projectID, id)
	if err != nil {
		return a, err
	}
	if input.Mode != "chat" && (a.State == "stopped" || a.State == "stopping" || a.State == "uncertain" || a.State == "stop_uncertain") {
		return a, errBotConflict
	}
	switch command {
	case "stop":
		err = appendProjectBotEvent(ctx, tx, id, "command", input.Text, "")
		if err == nil {
			err = stopProjectBotTx(ctx, tx, a, 0)
		}
	case "new":
		message := "已开启新对话。发来下一项任务时，Bot 会使用当前的 Git 提交或目录快照。"
		if strings.HasPrefix(input.Text, "从当前目录开启新对话") {
			message = "已开启新对话。发来下一项任务时，Bot 会读取当前项目目录。上一段对话的任务、草稿和成果可从历史对话查看。"
		}
		err = appendProjectBotEvent(ctx, tx, id, "status", message, "")
	default:
		err = recordProjectBotMessage(ctx, tx, a, draftAssignment, questionID, input, now)
	}
	if err != nil {
		return a, err
	}
	if _, err := tx.ExecContext(ctx, `insert into project_bot_receipts(project_id,request_id,payload,assignment_id) values(?,?,?,?)`, projectID, input.RequestID, payloadKey, id); err != nil {
		return a, err
	}
	a, err = loadProjectBotAssignment(ctx, tx, projectID, id)
	if err == nil {
		err = tx.Commit()
	}
	if err == nil && command == "stop" && bot != nil {
		bot.cancelAssignment(id)
	}
	return a, err
}

func recordProjectBotMessage(ctx context.Context, tx *sql.Tx, a projectBotAssignment, draftAssignment, questionID string, input projectBotInput, now time.Time) error {
	taskID := ""
	if questionID != "" {
		var err error
		taskID, err = recordProjectBotAnswer(ctx, tx, a.ID, questionID, input.Text)
		if err != nil {
			return err
		}
	}
	if input.Mode == "chat" && a.Title == projectBotNewTitle {
		if _, err := tx.ExecContext(ctx, `update project_bot_assignments set title=? where id=? and
not exists(select 1 from project_bot_events where assignment_id=? and kind='chat')`, projectBotMessageTitle(input.Text), a.ID, a.ID); err != nil {
			return err
		}
	}
	event, err := projectBotMediaEvent(ctx, tx, a.ID, input.Mode, input.Text, taskID, 0)
	if err != nil {
		return err
	}
	if err := bindProjectBotMedia(ctx, tx, a.ProjectID, draftAssignment, event, input.MediaIDs); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, reference := range input.TaskIDs {
		if seen[reference] {
			continue
		}
		seen[reference] = true
		var title, description, status string
		if err := tx.QueryRowContext(ctx, `select title,description,status from tasks where project_id=? and id=?`, a.ProjectID, reference).Scan(&title, &description, &status); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errors.Join(errBotConflict, errors.New("引用的看板任务已移除或不属于此项目"))
			}
			return err
		}
		body := fmt.Sprintf("%s [%s]\n%s", truncateBotRunes(title, 150), status, truncateBotRunes(description, 1600))
		if err := appendProjectBotEvent(ctx, tx, a.ID, "task_reference", body, reference); err != nil {
			return err
		}
	}
	if input.Mode == "chat" {
		// Fresh user input (including pause and corrections) takes priority over a delayed chat retry.
		if _, err := tx.ExecContext(ctx, "delete from project_bot_wakeups where assignment_id=? and lane='chat'", a.ID); err != nil {
			return err
		}
		resetTurns := !projectBotReadOnlyQuery(a.Revision, input.Text, len(input.TaskIDs) > 0 || len(input.MediaIDs) > 0)
		_, err := tx.ExecContext(ctx, `update project_bot_assignments set version=version+1,updated_at=?,chat_needs_retry=0,
 turns=case when ? and active='' then 0 else turns end,
 rules=coalesce((select rules from project_bot_settings where project_id=? and home_id=?),rules) where id=?`, now, resetTurns, a.ProjectID, a.ID, a.ID)
		return err
	}
	// A targeted answer resumes its own task without invalidating another
	// Worker's in-flight report. Coordination can run when that round ends.
	_, err = tx.ExecContext(ctx, `update project_bot_assignments set coord=1,work=max(work,? and not (? and exists(
select 1 from project_bot_turns where id=project_bot_assignments.active and task_id<>''))),
code_enabled=max(code_enabled,?),requirements=requirements+?,version=version+1,updated_at=? where id=?`,
		input.Mode != "ask", questionID != "" && taskID != "", input.Mode == "code", input.Mode == "code" || (input.Mode == "work" && a.Code), now, a.ID)
	return err
}

func recordProjectBotAnswer(ctx context.Context, tx *sql.Tx, assignmentID, questionID, answer string) (string, error) {
	var taskID string
	err := tx.QueryRowContext(ctx, `update project_bot_questions set closed=1,answer=? where id=? and assignment_id=? and closed=0 returning task_id`,
		answer, questionID, assignmentID).Scan(&taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errBotConflict
	}
	if err != nil {
		return "", err
	}
	if taskID == "" {
		// A project-level question has no worker row to requeue.
		if _, err = tx.ExecContext(ctx, "delete from project_bot_planner_faults where assignment_id=? and question_id=?", assignmentID, questionID); err != nil {
			return "", err
		}
		_, err = tx.ExecContext(ctx, `update project_bot_assignments set coord=1,work=1 where id=? and state='open'`, assignmentID)
		return taskID, err
	}
	_, err = tx.ExecContext(ctx, `update project_bot_tasks set state=case when state='paused_waiting' then 'paused_queued'
 when exists(select 1 from project_bot_review_answers r join project_bot_candidates c on c.id=r.candidate_id
 join project_bot_assignments a on a.id=c.assignment_id
 where r.question_id=? and c.task_id=project_bot_tasks.id and c.generation=r.generation and c.parent=a.result_version and c.requirements=a.requirements
 and c.rowid=(select max(rowid) from project_bot_candidates where task_id=c.task_id)) then 'review' else 'queued' end
where id=? and assignment_id=? and state in ('waiting','paused_waiting')`, questionID, taskID, assignmentID)
	return taskID, err
}

func writeProjectBotError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, http.StatusNotFound, errors.New("Bot 委托或项目不存在"))
	case errors.Is(err, errBotDisabled), errors.Is(err, errBotConflict):
		writeError(w, http.StatusConflict, err)
	default:
		writeError(w, http.StatusInternalServerError, errors.New("无法保存或读取 Bot 状态"))
	}
}
