package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	taskTodo           = "todo"
	taskRunning        = "running"
	taskAwaitingReview = "awaiting_review"
	taskActionRequired = "action_required"
	taskDone           = "done"
	taskCancelled      = "cancelled"
)

type Task struct {
	ID             string                 `json:"id"`
	ProjectID      string                 `json:"projectId"`
	Title          string                 `json:"title"`
	Description    string                 `json:"description"`
	Priority       string                 `json:"priority"`
	Pinned         bool                   `json:"pinned"`
	Position       float64                `json:"position"`
	Status         string                 `json:"status"`
	DependsOn      []TaskDependency       `json:"dependsOn"`
	BlockedBy      []TaskBlocker          `json:"blockedBy"`
	Blocks         []TaskDependency       `json:"blocks"`
	LastRun        *TaskRun               `json:"lastRun,omitempty"`
	Bot            *projectBotBoardStatus `json:"bot,omitempty"`
	ExecutionClaim *TaskExecutionClaim    `json:"executionClaim,omitempty"`
	CreatedAt      time.Time              `json:"createdAt"`
	UpdatedAt      time.Time              `json:"updatedAt"`
	CompletedAt    *time.Time             `json:"completedAt,omitempty"`
	CancelledAt    *time.Time             `json:"cancelledAt,omitempty"`
}

type TaskDependency struct {
	TaskID string `json:"taskId"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

type TaskBlocker struct {
	TaskID string `json:"taskId"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

type TaskRun struct {
	ID                 string              `json:"id"`
	TaskID             string              `json:"taskId"`
	ConversationID     string              `json:"conversationId"`
	RunID              string              `json:"runId"`
	Sequence           int                 `json:"sequence"`
	Status             string              `json:"status"`
	PromptSnapshot     string              `json:"promptSnapshot"`
	AcceptanceSnapshot string              `json:"acceptanceSnapshot"`
	FailureReason      string              `json:"failureReason"`
	CreatedAt          time.Time           `json:"createdAt"`
	StartedAt          *time.Time          `json:"startedAt,omitempty"`
	FinishedAt         *time.Time          `json:"finishedAt,omitempty"`
	ExecutionSource    taskExecutionSource `json:"executionSource"`
	ExecutionOwnerID   string              `json:"executionOwnerId,omitempty"`
	confirmedTarget    *taskDispatchTarget
	reviewNote         string
}

type TaskEvent struct {
	ID        string          `json:"id"`
	TaskID    string          `json:"taskId"`
	TaskRunID string          `json:"taskRunId,omitempty"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"createdAt"`
}

type VerificationRun struct {
	ID          string     `json:"id"`
	Phase       string     `json:"phase"`
	Command     string     `json:"command"`
	ReviewedSHA string     `json:"reviewedSha,omitempty"`
	Status      string     `json:"status"`
	ExitCode    int        `json:"exitCode"`
	Output      string     `json:"output,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
}

type TaskDetail struct {
	Task
	DispatchTarget   *taskDispatchTarget `json:"dispatchTarget,omitempty"`
	ReviewNote       string              `json:"reviewNote,omitempty"`
	CanDispatch      bool                `json:"canDispatch"`
	BlockReason      string              `json:"blockReason,omitempty"`
	Runs             []TaskRun           `json:"runs"`
	Events           []TaskEvent         `json:"events"`
	VerificationRuns []VerificationRun   `json:"verificationRuns"`
}

type taskInput struct {
	Title              string    `json:"title"`
	Description        string    `json:"description"`
	Priority           string    `json:"priority"`
	Pinned             *bool     `json:"pinned"`
	Position           *float64  `json:"position"`
	Status             string    `json:"status"`
	PredecessorTaskIDs *[]string `json:"predecessorTaskIds"`
}

func (s *Server) migrateTasks(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `create table if not exists tasks (
	id text primary key,
	project_id text not null references projects(id) on delete cascade,
	title text not null,
	description text not null default '',
	priority text not null default 'normal',
	pinned integer not null default 0,
	position real not null default 0,
	status text not null default 'todo',
	last_task_run_id text,
	created_at datetime not null,
	updated_at datetime not null,
	completed_at datetime,
	cancelled_at datetime
);
create table if not exists task_dependencies (
	task_id text not null references tasks(id) on delete cascade,
	predecessor_task_id text not null references tasks(id) on delete restrict,
	created_at datetime not null,
	primary key (task_id, predecessor_task_id)
);
create table if not exists task_runs (
	id text primary key,
	task_id text not null references tasks(id) on delete cascade,
	conversation_id text references conversations(id) on delete set null,
	run_id text unique references runs(id) on delete set null,
	sequence integer not null,
	status text not null,
	prompt_snapshot text not null,
	acceptance_snapshot text not null,
	failure_reason text not null default '',
	created_at datetime not null,
	started_at datetime,
	finished_at datetime
);
create table if not exists task_events (
	id text primary key,
	task_id text not null references tasks(id) on delete cascade,
	task_run_id text references task_runs(id) on delete set null,
	type text not null,
	payload text not null default '{}',
	created_at datetime not null
);
create index if not exists tasks_project_status_priority on tasks(project_id,status,priority,position);
create index if not exists task_dependencies_predecessor on task_dependencies(predecessor_task_id);
create index if not exists task_runs_task_created on task_runs(task_id,created_at desc);
create index if not exists task_runs_task_sequence on task_runs(task_id,sequence desc);
create index if not exists task_runs_run on task_runs(run_id);
create index if not exists task_events_task_created on task_events(task_id,created_at);`)
	if err != nil {
		return fmt.Errorf("migrate tasks: %w", err)
	}
	if err := dropColumnIfPresent(ctx, s.db, "tasks", "execution_mode"); err != nil {
		return fmt.Errorf("remove legacy task execution mode: %w", err)
	}
	// 验收条件已从产品移除（前端不再创建/编辑）：删掉旧列，避免 PATCH 全量替换
	// 把旧任务的验收条件静默写空（历史快照保留在 task_runs.acceptance_snapshot）。
	if err := dropColumnIfPresent(ctx, s.db, "tasks", "acceptance_criteria"); err != nil {
		return fmt.Errorf("remove legacy task acceptance criteria: %w", err)
	}
	if err := ensureColumn(ctx, s.db, "tasks", "pinned", "integer not null default 0"); err != nil {
		return fmt.Errorf("add tasks.pinned: %w", err)
	}
	// 优化建议转任务时记下来源建议指纹（建议本身随即被硬删，只剩这个指纹）：
	// 供建议卡片标注"已转为任务 · 进行中"，并阻止为同一问题重复建任务。
	// 必须在这里补列——上面的 create table 对已存在的表不会补列。
	if err := ensureColumn(ctx, s.db, "tasks", "source_insight_fingerprint", "text not null default ''"); err != nil {
		return fmt.Errorf("add tasks.source_insight_fingerprint: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `create index if not exists tasks_source_insight_fingerprint on tasks(project_id,source_insight_fingerprint);`); err != nil {
		return fmt.Errorf("index tasks.source_insight_fingerprint: %w", err)
	}
	if err := s.migrateTaskRunConversationReference(ctx); err != nil {
		return fmt.Errorf("migrate task run conversation reference: %w", err)
	}
	return nil
}

// migrateTaskRunConversationReference makes conversation deletion non-blocking
// while retaining task-run audit history. Older databases used a restrictive,
// non-null foreign key and therefore require a SQLite table rebuild.
func (s *Server) migrateTaskRunConversationReference(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `pragma table_info(task_runs)`)
	if err != nil {
		return err
	}
	conversationNotNull := false
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		if name == "conversation_id" {
			conversationNotNull = notNull != 0
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	rows, err = s.db.QueryContext(ctx, `pragma foreign_key_list(task_runs)`)
	if err != nil {
		return err
	}
	conversationDeleteAction := ""
	for rows.Next() {
		var id, seq int
		var table, from, to, onUpdate, onDelete, match string
		if err := rows.Scan(&id, &seq, &table, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			rows.Close()
			return err
		}
		if from == "conversation_id" {
			conversationDeleteAction = strings.ToLower(onDelete)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !conversationNotNull && conversationDeleteAction == "set null" {
		return nil
	}

	if _, err := s.db.ExecContext(ctx, `pragma foreign_keys=off`); err != nil {
		return fmt.Errorf("disable foreign keys: %w", err)
	}
	restoreForeignKeys := func() error {
		_, err := s.db.ExecContext(ctx, `pragma foreign_keys=on`)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		_ = restoreForeignKeys()
		return fmt.Errorf("begin task_runs rebuild: %w", err)
	}
	for _, statement := range []string{
		`create table task_runs_rebuilt (
			id text primary key,
			task_id text not null references tasks(id) on delete cascade,
			conversation_id text references conversations(id) on delete set null,
			run_id text unique references runs(id) on delete set null,
			sequence integer not null,
			status text not null,
			prompt_snapshot text not null,
			acceptance_snapshot text not null,
			failure_reason text not null default '',
			created_at datetime not null,
			started_at datetime,
			finished_at datetime
		)`,
		`insert into task_runs_rebuilt (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at,started_at,finished_at)
			select id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at,started_at,finished_at from task_runs`,
		`drop table task_runs`,
		`alter table task_runs_rebuilt rename to task_runs`,
		`create index if not exists task_runs_task_created on task_runs(task_id,created_at desc)`,
		`create index if not exists task_runs_task_sequence on task_runs(task_id,sequence desc)`,
		`create index if not exists task_runs_run on task_runs(run_id)`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			_ = tx.Rollback()
			_ = restoreForeignKeys()
			return fmt.Errorf("rebuild task_runs: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		_ = restoreForeignKeys()
		return fmt.Errorf("commit task_runs rebuild: %w", err)
	}
	if err := restoreForeignKeys(); err != nil {
		return fmt.Errorf("restore foreign keys after task_runs rebuild: %w", err)
	}
	return nil
}

func dropColumnIfPresent(ctx context.Context, db *sql.DB, table, column string) error {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("pragma table_info(%s)", table))
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			return err
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !found {
		return nil
	}
	_, err = db.ExecContext(ctx, fmt.Sprintf("alter table %s drop column %s", table, column))
	return err
}

func validTaskPriority(value string) bool {
	return value == "urgent" || value == "high" || value == "normal" || value == "low"
}

func validTaskStatus(value string) bool {
	return value == taskTodo || value == taskRunning || value == taskAwaitingReview || value == taskActionRequired || value == taskDone || value == taskCancelled
}

func rejectCancelledTaskMutation(w http.ResponseWriter, task Task) bool {
	if task.Status != taskCancelled {
		return false
	}
	writeError(w, http.StatusConflict, errors.New("cancelled tasks can only be deleted"))
	return true
}

func canUpdateTaskStatus(from, to string) bool {
	if from == to {
		return true
	}
	return (from == taskTodo && to == taskActionRequired) || (from == taskActionRequired && to == taskTodo)
}

func validateTaskInput(input *taskInput) error {
	input.Description = strings.TrimSpace(input.Description)
	if input.Description == "" {
		return errors.New("task description is required")
	}
	if len([]rune(input.Description)) > 12000 {
		return errors.New("task content exceeds the allowed length")
	}
	if input.Priority == "" {
		input.Priority = "normal"
	}
	if !validTaskPriority(input.Priority) {
		return errors.New("unsupported task priority")
	}
	// The client title is intentionally ignored. Descriptions are the single
	// source of truth for task content and the displayed title is derived from it.
	input.Title = generatedTaskTitle(input.Description)
	return nil
}

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	if !s.projectExists(r.Context(), projectID) {
		writeError(w, http.StatusNotFound, errors.New("project not found"))
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `select id,project_id,title,description,priority,pinned,position,status,created_at,updated_at,completed_at,cancelled_at from tasks where project_id=? order by pinned desc,position,created_at`, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	items := []Task{}
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		items = append(items, task)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := rows.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	hydrated := make([]*Task, 0, len(items))
	for index := range items {
		hydrated = append(hydrated, &items[index])
	}
	if err := s.hydrateTasks(r.Context(), hydrated); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	if !s.projectExists(r.Context(), projectID) {
		writeError(w, http.StatusNotFound, errors.New("project not found"))
		return
	}
	var input taskInput
	if !decode(w, r, &input) {
		return
	}
	if err := validateTaskInput(&input); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// position 的写入契约（前端任务队列的排序依赖它，改之前先读 docs/07 与本注释）：
	//   · 请求没带 position 或带 0 —— 视为「追加到队列末尾」，写成 max(position)+1。
	//     前端的「新建任务」「快速创建」都走这条路，因此新任务恒在队列最后；
	//     0 是哨兵值而不是合法位置（要排到最前请走 PATCH，见 updateTask：那里 0 完全合法，
	//     也是 TestTaskUpdatePositionAllowsZero 覆盖的行为，别把这个哨兵挪到 PATCH 上）。
	//   · 显式带非 0 position —— 按给定值写入（留给"插入到指定位置"这类调用方）。
	// 队列按 position 升序展示（不按状态或优先级分组），所以任何"新任务要排在最后"的
	// 写入路径都必须给出比现有全部 position 更大的值。
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	task, err := s.insertTodoTaskTx(r.Context(), tx, projectID, input, now)
	if err != nil {
		writeTaskInsertError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, task)
	s.refineTaskTitleAsync(task.ProjectID, task.ID, task.Description)
}

// taskWriteError 是插入待办时可以映射成 HTTP 状态的校验失败。
// 数据库错误和托管冲突不走这个类型，调用方按原错误处理。
type taskWriteError struct {
	status int
	err    error
}

func (e *taskWriteError) Error() string { return e.err.Error() }
func (e *taskWriteError) Unwrap() error { return e.err }

func writeTaskInsertError(w http.ResponseWriter, err error) {
	if isTaskExecutionConflict(err) {
		writeTaskExecutionError(w, err)
		return
	}
	var write *taskWriteError
	if errors.As(err, &write) {
		writeError(w, write.status, write.err)
		return
	}
	writeError(w, http.StatusInternalServerError, err)
}

// insertTodoTaskTx 在调用方的事务里追加一条待办。position 为 0 时改写成当前队尾，
// 与 createTask 的哨兵约定相同。失败时不提交；调用方决定回滚。
func (s *Server) insertTodoTaskTx(ctx context.Context, tx *sql.Tx, projectID string, input taskInput, now time.Time) (Task, error) {
	if err := validateTaskInput(&input); err != nil {
		return Task{}, &taskWriteError{status: http.StatusBadRequest, err: err}
	}
	position := 0.0
	if input.Position != nil {
		position = *input.Position
	}
	task := Task{ID: uuid.NewString(), ProjectID: projectID, Title: input.Title, Description: input.Description, Priority: input.Priority, Position: position, Status: taskTodo, CreatedAt: now, UpdatedAt: now, DependsOn: []TaskDependency{}, BlockedBy: []TaskBlocker{}, Blocks: []TaskDependency{}}
	if input.PredecessorTaskIDs != nil {
		if err := rejectSupervisedDependencyMutation(ctx, tx, task.ID, (*input.PredecessorTaskIDs)...); err != nil {
			return Task{}, err
		}
	}
	if task.Position == 0 {
		if err := tx.QueryRowContext(ctx, `select coalesce(max(position),0)+1 from tasks where project_id=?`, projectID).Scan(&task.Position); err != nil {
			return Task{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `insert into tasks (id,project_id,title,description,priority,pinned,position,status,created_at,updated_at) values (?,?,?,?,?,?,?,?,?,?)`, task.ID, task.ProjectID, task.Title, task.Description, task.Priority, task.Pinned, task.Position, task.Status, task.CreatedAt, task.UpdatedAt); err != nil {
		return Task{}, err
	}
	if input.PredecessorTaskIDs != nil {
		seen := map[string]struct{}{}
		// 按请求里给的顺序插入：依赖列表的展示顺序就是 created_at + rowid（见 hydrateTaskDependencies），
		// 而同一批依赖共用同一个 created_at，所以插入顺序必须等于用户给的顺序。
		ordered := make([]string, 0, len(*input.PredecessorTaskIDs))
		for _, predecessorID := range *input.PredecessorTaskIDs {
			predecessorID = strings.TrimSpace(predecessorID)
			if predecessorID == "" || predecessorID == task.ID {
				return Task{}, &taskWriteError{status: http.StatusBadRequest, err: errors.New("a task cannot depend on itself")}
			}
			if _, exists := seen[predecessorID]; exists {
				return Task{}, &taskWriteError{status: http.StatusBadRequest, err: errors.New("duplicate predecessor task")}
			}
			seen[predecessorID] = struct{}{}
			ordered = append(ordered, predecessorID)
			var predecessorProjectID string
			if err := tx.QueryRowContext(ctx, `select project_id from tasks where id=?`, predecessorID).Scan(&predecessorProjectID); errors.Is(err, sql.ErrNoRows) || predecessorProjectID != projectID {
				return Task{}, &taskWriteError{status: http.StatusBadRequest, err: errors.New("predecessor task must belong to the same project")}
			} else if err != nil {
				return Task{}, err
			}
		}
		for _, predecessorID := range ordered {
			if _, err := tx.ExecContext(ctx, `insert into task_dependencies (task_id,predecessor_task_id,created_at) values (?,?,?)`, task.ID, predecessorID, now); err != nil {
				return Task{}, err
			}
		}
	}
	if err := s.recordTaskEventTx(ctx, tx, task.ID, "", "task.created", map[string]string{"status": task.Status}, now); err != nil {
		return Task{}, err
	}
	return task, nil
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request) {
	task, err := s.taskByID(r.Context(), chi.URLParam(r, "taskID"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("task not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	detail := TaskDetail{Task: task, Runs: []TaskRun{}, Events: []TaskEvent{}, VerificationRuns: []VerificationRun{}}
	detail.CanDispatch, detail.BlockReason, err = s.taskDispatchEligibility(r.Context(), task)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	detail.Runs, err = s.taskRuns(r.Context(), task.ID)
	if err == nil && detail.CanDispatch && r.URL.Query().Get("dispatchTarget") == "true" {
		detail.DispatchTarget, err = s.defaultTaskDispatchTarget(r.Context(), task.ProjectID)
		if errors.Is(err, sql.ErrNoRows) {
			detail.DispatchTarget, err = nil, nil
		}
	}
	if err == nil && task.Status == taskActionRequired {
		detail.ReviewNote, err = taskReviewNote(r.Context(), s.db, task.ID)
	}
	if err == nil {
		detail.Events, err = s.taskEvents(r.Context(), task.ID)
	}
	if err == nil {
		detail.VerificationRuns, err = s.verificationRunsForTask(r.Context(), task.ID)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) updateTask(w http.ResponseWriter, r *http.Request) {
	task, err := s.taskByID(r.Context(), chi.URLParam(r, "taskID"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("task not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if rejectCancelledTaskMutation(w, task) {
		return
	}
	var input struct {
		taskInput
		Expected *struct {
			Description string `json:"description"`
			Priority    string `json:"priority"`
		} `json:"expected"`
	}
	input.Description, input.Priority = task.Description, task.Priority
	if !decode(w, r, &input) {
		return
	}
	// 编辑只核对原说明和优先级，期间置顶、排序或后台精炼标题不影响保存。
	if e := input.Expected; e != nil && (e.Description != task.Description || e.Priority != task.Priority) {
		writeError(w, http.StatusConflict, errors.New("任务已被修改，请重新打开后再编辑"))
		return
	}
	if err := validateTaskInput(&input.taskInput); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	original := task
	originalDescription := task.Description
	descriptionChanged := originalDescription != input.Description
	originalStatus := task.Status
	if input.Status != "" {
		if !validTaskStatus(input.Status) {
			writeError(w, http.StatusBadRequest, errors.New("unsupported task status"))
			return
		}
		if !canUpdateTaskStatus(task.Status, input.Status) {
			writeError(w, http.StatusConflict, errors.New("task cannot transition from its current status"))
			return
		}
		task.Status = input.Status
	}
	if (task.Status == taskRunning || task.Status == taskAwaitingReview) && task.Description != input.Description {
		writeError(w, http.StatusConflict, errors.New("cannot change execution content while a task is running or awaiting review"))
		return
	}
	if descriptionChanged {
		task.Title, task.Description = input.Title, input.Description
	}
	task.Priority = input.Priority
	if input.Pinned != nil {
		task.Pinned = *input.Pinned
	}
	if input.Position != nil {
		task.Position = *input.Position
	}
	task.UpdatedAt = time.Now().UTC()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	if err := rejectSupervisedTaskMutation(r.Context(), tx, task.ID); err != nil {
		writeTaskExecutionError(w, err)
		return
	}
	if descriptionChanged || originalStatus != task.Status || input.PredecessorTaskIDs != nil {
		if err := rejectProjectBotBoardMutation(r.Context(), tx, task.ID); err != nil {
			writeTaskExecutionError(w, err)
			return
		}
	}
	if input.PredecessorTaskIDs != nil {
		if err := rejectSupervisedDependencyMutation(r.Context(), tx, task.ID, (*input.PredecessorTaskIDs)...); err != nil {
			writeTaskExecutionError(w, err)
			return
		}
	}
	if !descriptionChanged && originalStatus == task.Status && input.PredecessorTaskIDs == nil {
		if err := carryProjectBotBoardTaskStamp(r.Context(), tx, task); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	result, err := tx.ExecContext(r.Context(), `update tasks set title=?,description=?,priority=?,pinned=?,position=?,status=?,updated_at=?
 where id=? and status=? and description=? and priority=? and title=? and pinned=? and position=?`,
		task.Title, task.Description, task.Priority, task.Pinned, task.Position, task.Status, task.UpdatedAt,
		task.ID, originalStatus, originalDescription, original.Priority, original.Title, original.Pinned, original.Position)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	changed, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if changed != 1 {
		writeError(w, http.StatusConflict, errors.New("task changed before the update was saved"))
		return
	}
	if input.PredecessorTaskIDs != nil {
		var currentStatus string
		if err := tx.QueryRowContext(r.Context(), `select status from tasks where id=?`, task.ID).Scan(&currentStatus); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if currentStatus == taskRunning || currentStatus == taskAwaitingReview {
			writeError(w, http.StatusConflict, errors.New("cannot change dependencies while a task is running or awaiting review"))
			return
		}
		seen := map[string]struct{}{}
		// 同 createTask：插入顺序决定了依赖列表顺序（created_at 相同，靠 rowid 兜底），
		// 所以这里按请求顺序收集，不能遍历 seen 这个 map。
		ordered := make([]string, 0, len(*input.PredecessorTaskIDs))
		for _, predecessorID := range *input.PredecessorTaskIDs {
			predecessorID = strings.TrimSpace(predecessorID)
			if predecessorID == "" || predecessorID == task.ID {
				writeError(w, http.StatusBadRequest, errors.New("a task cannot depend on itself"))
				return
			}
			if _, exists := seen[predecessorID]; exists {
				writeError(w, http.StatusBadRequest, errors.New("duplicate predecessor task"))
				return
			}
			seen[predecessorID] = struct{}{}
			ordered = append(ordered, predecessorID)
			var projectID string
			if err := tx.QueryRowContext(r.Context(), `select project_id from tasks where id=?`, predecessorID).Scan(&projectID); errors.Is(err, sql.ErrNoRows) || projectID != task.ProjectID {
				writeError(w, http.StatusBadRequest, errors.New("predecessor task must belong to the same project"))
				return
			} else if err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			cycle, err := s.wouldCreateTaskCycleTx(r.Context(), tx, task.ID, predecessorID)
			if err != nil || cycle {
				if err != nil {
					writeError(w, http.StatusInternalServerError, err)
				} else {
					writeError(w, http.StatusBadRequest, errors.New("dependency would create a cycle"))
				}
				return
			}
		}
		if _, err := tx.ExecContext(r.Context(), `delete from task_dependencies where task_id=?`, task.ID); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		for _, predecessorID := range ordered {
			if _, err := tx.ExecContext(r.Context(), `insert into task_dependencies (task_id,predecessor_task_id,created_at) values (?,?,?)`, task.ID, predecessorID, task.UpdatedAt); err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
		}
		if err := s.recordTaskEventTx(r.Context(), tx, task.ID, "", "task.dependencies_replaced", map[string]any{"predecessorTaskIds": *input.PredecessorTaskIDs}, task.UpdatedAt); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	if err := s.recordTaskEventTx(r.Context(), tx, task.ID, "", "task.updated", map[string]string{"title": task.Title, "priority": task.Priority}, task.UpdatedAt); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 通知：任务状态变更（仅对需要关注的状态发通知）
	if originalStatus != task.Status {
		s.notifyTaskStatusChange(r.Context(), task.ID, task.Status)
	}
	writeJSON(w, http.StatusOK, task)
	if descriptionChanged {
		s.refineTaskTitleAsync(task.ProjectID, task.ID, task.Description)
	}
}

func (s *Server) deleteTask(w http.ResponseWriter, r *http.Request) {
	// Keep deletion ordered with task dispatch. Otherwise a task can start after
	// the initial status read and be deleted with its task run by cascading FKs.
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()

	task, err := s.taskByID(r.Context(), chi.URLParam(r, "taskID"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("task not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if task.Status == taskRunning {
		writeError(w, http.StatusConflict, errors.New("stop the active task before deleting it"))
		return
	}
	var hasOrchestrationHistory bool
	if err := s.db.QueryRowContext(r.Context(), `select exists(select 1 from task_orchestration_jobs where task_id=?)`, task.ID).Scan(&hasOrchestrationHistory); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if hasOrchestrationHistory {
		writeError(w, http.StatusConflict, errors.New("orchestrated tasks are retained for audit and cannot be deleted"))
		return
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	if err := rejectSupervisedTaskDeletionTx(r.Context(), tx, task.ID); err != nil {
		writeTaskExecutionError(w, err)
		return
	}
	owned, err := projectBotOwnsBoardTask(r.Context(), tx, task.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if owned {
		writeError(w, http.StatusConflict, errors.New("该任务由 Bot 托管，请前往 Bot 对话停止或完成后再删除"))
		return
	}
	if _, err := tx.ExecContext(r.Context(), `delete from task_dependencies where task_id=? or predecessor_task_id=?`, task.ID, task.ID); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("delete task dependencies: %w", err))
		return
	}
	result, err := tx.ExecContext(r.Context(), `delete from tasks where id=? and status<>?`, task.ID, taskRunning)
	if err != nil {
		writeError(w, http.StatusConflict, fmt.Errorf("delete task: %w", err))
		return
	}
	changed, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if changed != 1 {
		writeError(w, http.StatusConflict, errors.New("task started before it could be deleted"))
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) addTaskDependency(w http.ResponseWriter, r *http.Request) {
	task, err := s.taskByID(r.Context(), chi.URLParam(r, "taskID"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("task not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if rejectCancelledTaskMutation(w, task) {
		return
	}
	if task.Status == taskRunning || task.Status == taskAwaitingReview {
		writeError(w, http.StatusConflict, errors.New("cannot change dependencies while a task is running or awaiting review"))
		return
	}
	var input struct {
		PredecessorTaskID string `json:"predecessorTaskId"`
	}
	if !decode(w, r, &input) {
		return
	}
	predecessor, err := s.taskByID(r.Context(), strings.TrimSpace(input.PredecessorTaskID))
	if errors.Is(err, sql.ErrNoRows) || predecessor.ProjectID != task.ProjectID {
		writeError(w, http.StatusBadRequest, errors.New("predecessor task must belong to the same project"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if predecessor.ID == task.ID {
		writeError(w, http.StatusBadRequest, errors.New("a task cannot depend on itself"))
		return
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	if err := rejectSupervisedDependencyMutation(r.Context(), tx, task.ID, predecessor.ID); err != nil {
		writeTaskExecutionError(w, err)
		return
	}
	if err := rejectProjectBotBoardMutation(r.Context(), tx, task.ID); err != nil {
		writeTaskExecutionError(w, err)
		return
	}
	var taskProjectID, taskStatus, predecessorProjectID string
	if err := tx.QueryRowContext(r.Context(), `select project_id,status from tasks where id=?`, task.ID).Scan(&taskProjectID, &taskStatus); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.QueryRowContext(r.Context(), `select project_id from tasks where id=?`, predecessor.ID).Scan(&predecessorProjectID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if taskStatus == taskRunning || taskStatus == taskAwaitingReview {
		writeError(w, http.StatusConflict, errors.New("cannot change dependencies while a task is running or awaiting review"))
		return
	}
	if taskProjectID != predecessorProjectID {
		writeError(w, http.StatusBadRequest, errors.New("predecessor task must belong to the same project"))
		return
	}
	cycle, err := s.wouldCreateTaskCycleTx(r.Context(), tx, task.ID, predecessor.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if cycle {
		writeError(w, http.StatusBadRequest, errors.New("dependency would create a cycle"))
		return
	}
	result, err := tx.ExecContext(r.Context(), `insert or ignore into task_dependencies (task_id,predecessor_task_id,created_at) values (?,?,?)`, task.ID, predecessor.ID, now)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	changed, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if changed == 0 {
		writeError(w, http.StatusConflict, errors.New("dependency already exists"))
		return
	}
	if err := s.recordTaskEventTx(r.Context(), tx, task.ID, "", "task.dependency_added", map[string]string{"predecessorTaskId": predecessor.ID}, now); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, TaskDependency{TaskID: predecessor.ID, Title: predecessor.Title, Status: predecessor.Status})
}

func (s *Server) deleteTaskDependency(w http.ResponseWriter, r *http.Request) {
	task, err := s.taskByID(r.Context(), chi.URLParam(r, "taskID"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("task not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if rejectCancelledTaskMutation(w, task) {
		return
	}
	if task.Status == taskRunning || task.Status == taskAwaitingReview {
		writeError(w, http.StatusConflict, errors.New("cannot change dependencies while a task is running or awaiting review"))
		return
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	if err := rejectSupervisedDependencyMutation(r.Context(), tx, task.ID, chi.URLParam(r, "predecessorTaskID")); err != nil {
		writeTaskExecutionError(w, err)
		return
	}
	if err := rejectProjectBotBoardMutation(r.Context(), tx, task.ID); err != nil {
		writeTaskExecutionError(w, err)
		return
	}
	var status string
	if err := tx.QueryRowContext(r.Context(), `select status from tasks where id=?`, task.ID).Scan(&status); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if status == taskRunning || status == taskAwaitingReview {
		writeError(w, http.StatusConflict, errors.New("cannot change dependencies while a task is running or awaiting review"))
		return
	}
	result, err := tx.ExecContext(r.Context(), `delete from task_dependencies where task_id=? and predecessor_task_id=?`, task.ID, chi.URLParam(r, "predecessorTaskID"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	changed, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if changed == 0 {
		writeError(w, http.StatusNotFound, errors.New("dependency not found"))
		return
	}
	if err := s.recordTaskEventTx(r.Context(), tx, task.ID, "", "task.dependency_removed", map[string]string{"predecessorTaskId": chi.URLParam(r, "predecessorTaskID")}, time.Now().UTC()); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *Server) replaceTaskDependencies(w http.ResponseWriter, r *http.Request) {
	task, err := s.taskByID(r.Context(), chi.URLParam(r, "taskID"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("task not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if rejectCancelledTaskMutation(w, task) {
		return
	}
	var input struct {
		PredecessorTaskIDs []string `json:"predecessorTaskIds"`
	}
	if !decode(w, r, &input) {
		return
	}
	unique := make(map[string]struct{}, len(input.PredecessorTaskIDs))
	ids := make([]string, 0, len(input.PredecessorTaskIDs))
	for _, id := range input.PredecessorTaskIDs {
		id = strings.TrimSpace(id)
		if id == "" || id == task.ID {
			writeError(w, http.StatusBadRequest, errors.New("a task cannot depend on itself"))
			return
		}
		if _, exists := unique[id]; exists {
			writeError(w, http.StatusBadRequest, errors.New("duplicate predecessor task"))
			return
		}
		unique[id] = struct{}{}
		ids = append(ids, id)
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	if err := rejectSupervisedDependencyMutation(r.Context(), tx, task.ID, ids...); err != nil {
		writeTaskExecutionError(w, err)
		return
	}
	if err := rejectProjectBotBoardMutation(r.Context(), tx, task.ID); err != nil {
		writeTaskExecutionError(w, err)
		return
	}
	var status string
	if err := tx.QueryRowContext(r.Context(), `select status from tasks where id=?`, task.ID).Scan(&status); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if status == taskRunning || status == taskAwaitingReview {
		writeError(w, http.StatusConflict, errors.New("cannot change dependencies while a task is running or awaiting review"))
		return
	}
	for _, predecessorID := range ids {
		var projectID string
		if err := tx.QueryRowContext(r.Context(), `select project_id from tasks where id=?`, predecessorID).Scan(&projectID); errors.Is(err, sql.ErrNoRows) || projectID != task.ProjectID {
			writeError(w, http.StatusBadRequest, errors.New("predecessor task must belong to the same project"))
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		cycle, err := s.wouldCreateTaskCycleTx(r.Context(), tx, task.ID, predecessorID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if cycle {
			writeError(w, http.StatusBadRequest, errors.New("dependency would create a cycle"))
			return
		}
	}
	if _, err := tx.ExecContext(r.Context(), `delete from task_dependencies where task_id=?`, task.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	now := time.Now().UTC()
	for _, predecessorID := range ids {
		if _, err := tx.ExecContext(r.Context(), `insert into task_dependencies (task_id,predecessor_task_id,created_at) values (?,?,?)`, task.ID, predecessorID, now); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	if err := s.recordTaskEventTx(r.Context(), tx, task.ID, "", "task.dependencies_replaced", map[string]any{"predecessorTaskIds": ids}, now); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"predecessorTaskIds": ids})
}

func (s *Server) listTaskRuns(w http.ResponseWriter, r *http.Request) {
	if _, err := s.taskByID(r.Context(), chi.URLParam(r, "taskID")); errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("task not found"))
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	items, err := s.taskRuns(r.Context(), chi.URLParam(r, "taskID"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) listTaskEvents(w http.ResponseWriter, r *http.Request) {
	if _, err := s.taskByID(r.Context(), chi.URLParam(r, "taskID")); errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("task not found"))
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	items, err := s.taskEvents(r.Context(), chi.URLParam(r, "taskID"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) projectExists(ctx context.Context, projectID string) bool {
	var exists bool
	return s.db.QueryRowContext(ctx, `select exists(select 1 from projects where id=?)`, projectID).Scan(&exists) == nil && exists
}

func (s *Server) taskByID(ctx context.Context, taskID string) (Task, error) {
	task, err := scanTask(s.db.QueryRowContext(ctx, `select id,project_id,title,description,priority,pinned,position,status,created_at,updated_at,completed_at,cancelled_at from tasks where id=?`, taskID))
	if err != nil {
		return Task{}, err
	}
	if err := s.hydrateTask(ctx, &task); err != nil {
		return Task{}, err
	}
	return task, nil
}

func scanTask(row interface{ Scan(...any) error }) (Task, error) {
	var task Task
	var completedAt, cancelledAt sql.NullTime
	if err := row.Scan(&task.ID, &task.ProjectID, &task.Title, &task.Description, &task.Priority, &task.Pinned, &task.Position, &task.Status, &task.CreatedAt, &task.UpdatedAt, &completedAt, &cancelledAt); err != nil {
		return Task{}, err
	}
	if completedAt.Valid {
		task.CompletedAt = &completedAt.Time
	}
	if cancelledAt.Valid {
		task.CancelledAt = &cancelledAt.Time
	}
	return task, nil
}

func (s *Server) hydrateTask(ctx context.Context, task *Task) error {
	return s.hydrateTasks(ctx, []*Task{task})
}

// hydrateTasks 一次性补齐一批任务的派生字段（依赖、最近一次执行、编排状态）。
// 任务看板与会话侧栏的任务队列都是整表读、每 10 秒一轮，而控制服务只有一条 SQLite 连接，
// 早先"每条任务再查 4 次"的写法会让刷新耗时随任务数线性增长、并长时间占住连接。
// 这里改成每批固定 4 条查询（predecessors、dependents、latest run、execution claim）。
func (s *Server) hydrateTasks(ctx context.Context, tasks []*Task) error {
	if len(tasks) == 0 {
		return nil
	}
	byID := make(map[string]*Task, len(tasks))
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		task.DependsOn, task.BlockedBy, task.Blocks = []TaskDependency{}, []TaskBlocker{}, []TaskDependency{}
		task.LastRun = nil
		task.Bot = nil
		task.ExecutionClaim = nil
		byID[task.ID] = task
		ids = append(ids, task.ID)
	}
	return forEachIDBatch(ids, func(placeholders string, args []any) error {
		if err := s.hydrateTaskDependencies(ctx, byID, placeholders, args); err != nil {
			return err
		}
		if err := s.hydrateTaskLastRuns(ctx, byID, placeholders, args); err != nil {
			return err
		}
		if err := s.hydrateTaskExecutionClaims(ctx, byID, placeholders, args); err != nil {
			return err
		}
		return s.hydrateProjectBotBoardStatus(ctx, byID, placeholders, args)
	})
}

// hydrateTaskDependencies 填 DependsOn / BlockedBy / Blocks。两条查询共用同一批任务 id：
// 前一条的 task_id 是依赖的消费方，后一条的 predecessor_task_id 是依赖的提供方。
// 排序键必须带上 rowid：同一任务的依赖是共用同一个 created_at 插入的，只按 created_at 排
// 会让列表顺序在 SQL 层变成"任选一种"，表现为每次刷新依赖徽章的顺序可能不同。
// rowid 是插入顺序，写入方（createTask / updateTask / replaceTaskDependencies）都按请求顺序插入。
func (s *Server) hydrateTaskDependencies(ctx context.Context, byID map[string]*Task, ids string, args []any) error {
	predecessors, err := s.db.QueryContext(ctx, `select dependency.task_id,predecessor.id,predecessor.title,predecessor.status from task_dependencies dependency join tasks predecessor on predecessor.id=dependency.predecessor_task_id where dependency.task_id in (`+ids+`) order by dependency.created_at,dependency.rowid`, args...)
	if err != nil {
		return err
	}
	for predecessors.Next() {
		var taskID string
		var item TaskDependency
		if err := predecessors.Scan(&taskID, &item.TaskID, &item.Title, &item.Status); err != nil {
			predecessors.Close()
			return err
		}
		task, ok := byID[taskID]
		if !ok {
			continue
		}
		task.DependsOn = append(task.DependsOn, item)
		if item.Status != taskDone {
			task.BlockedBy = append(task.BlockedBy, TaskBlocker(item))
		}
	}
	if err := predecessors.Err(); err != nil {
		predecessors.Close()
		return err
	}
	if err := predecessors.Close(); err != nil {
		return err
	}
	dependents, err := s.db.QueryContext(ctx, `select dependency.predecessor_task_id,dependent.id,dependent.title,dependent.status from task_dependencies dependency join tasks dependent on dependent.id=dependency.task_id where dependency.predecessor_task_id in (`+ids+`) order by dependency.created_at,dependency.rowid`, args...)
	if err != nil {
		return err
	}
	defer dependents.Close()
	for dependents.Next() {
		var taskID string
		var item TaskDependency
		if err := dependents.Scan(&taskID, &item.TaskID, &item.Title, &item.Status); err != nil {
			return err
		}
		if task, ok := byID[taskID]; ok {
			task.Blocks = append(task.Blocks, item)
		}
	}
	return dependents.Err()
}

// hydrateTaskLastRuns 填 LastRun：取每条任务 sequence 最大的那次执行
// （sequence 由 max+1 在同一事务里分配，因此任务内唯一）。
func (s *Server) hydrateTaskLastRuns(ctx context.Context, byID map[string]*Task, ids string, args []any) error {
	rows, err := s.db.QueryContext(ctx, `select run.id,run.task_id,coalesce(run.conversation_id,''),coalesce(run.run_id,''),run.sequence,run.status,run.prompt_snapshot,run.acceptance_snapshot,run.failure_reason,run.created_at,run.started_at,run.finished_at,run.execution_source,run.execution_owner_id
		from task_runs run join (select task_id,max(sequence) as sequence from task_runs where task_id in (`+ids+`) group by task_id) latest
			on latest.task_id=run.task_id and latest.sequence=run.sequence`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		item, err := scanTaskRun(rows)
		if err != nil {
			return err
		}
		if task, ok := byID[item.TaskID]; ok {
			lastRun := item
			task.LastRun = &lastRun
		}
	}
	return rows.Err()
}

func (s *Server) verificationRunsForTask(ctx context.Context, taskID string) ([]VerificationRun, error) {
	rows, err := s.db.QueryContext(ctx, `select verification.id,verification.phase,verification.command,verification.reviewed_sha,verification.status,verification.exit_code,verification.output,verification.created_at,verification.completed_at
		from verification_runs verification join task_orchestration_jobs job on job.id=verification.job_id
		where job.task_id=? and verification.phase<>'baseline' order by verification.created_at desc`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []VerificationRun{}
	for rows.Next() {
		var item VerificationRun
		var completedAt sql.NullTime
		if err := rows.Scan(&item.ID, &item.Phase, &item.Command, &item.ReviewedSHA, &item.Status, &item.ExitCode, &item.Output, &item.CreatedAt, &completedAt); err != nil {
			return nil, err
		}
		if completedAt.Valid {
			item.CompletedAt = &completedAt.Time
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Server) latestTaskRun(ctx context.Context, taskID string) (TaskRun, error) {
	return scanTaskRun(s.db.QueryRowContext(ctx, `select id,task_id,coalesce(conversation_id,''),coalesce(run_id,''),sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at,started_at,finished_at,execution_source,execution_owner_id from task_runs where task_id=? order by sequence desc limit 1`, taskID))
}

func (s *Server) wouldCreateTaskCycle(ctx context.Context, taskID, predecessorTaskID string) (bool, error) {
	var cycle bool
	err := s.db.QueryRowContext(ctx, `with recursive ancestors(id) as (
		select predecessor_task_id from task_dependencies where task_id=?
		union
		select dependency.predecessor_task_id from task_dependencies dependency join ancestors on dependency.task_id=ancestors.id
	) select exists(select 1 from ancestors where id=?)`, predecessorTaskID, taskID).Scan(&cycle)
	return cycle, err
}

func (s *Server) wouldCreateTaskCycleTx(ctx context.Context, tx *sql.Tx, taskID, predecessorTaskID string) (bool, error) {
	var cycle bool
	err := tx.QueryRowContext(ctx, `with recursive ancestors(id) as (
		select predecessor_task_id from task_dependencies where task_id=?
		union
		select dependency.predecessor_task_id from task_dependencies dependency join ancestors on dependency.task_id=ancestors.id
	) select exists(select 1 from ancestors where id=?)`, predecessorTaskID, taskID).Scan(&cycle)
	return cycle, err
}

func (s *Server) taskRuns(ctx context.Context, taskID string) ([]TaskRun, error) {
	rows, err := s.db.QueryContext(ctx, `select id,task_id,coalesce(conversation_id,''),coalesce(run_id,''),sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at,started_at,finished_at,execution_source,execution_owner_id from task_runs where task_id=? order by sequence desc`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []TaskRun{}
	for rows.Next() {
		item, err := scanTaskRun(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func scanTaskRun(row interface{ Scan(...any) error }) (TaskRun, error) {
	var item TaskRun
	var startedAt, finishedAt sql.NullTime
	if err := row.Scan(&item.ID, &item.TaskID, &item.ConversationID, &item.RunID, &item.Sequence, &item.Status, &item.PromptSnapshot, &item.AcceptanceSnapshot, &item.FailureReason, &item.CreatedAt, &startedAt, &finishedAt, &item.ExecutionSource, &item.ExecutionOwnerID); err != nil {
		return TaskRun{}, err
	}
	if startedAt.Valid {
		item.StartedAt = &startedAt.Time
	}
	if finishedAt.Valid {
		item.FinishedAt = &finishedAt.Time
	}
	return item, nil
}

func (s *Server) taskEvents(ctx context.Context, taskID string) ([]TaskEvent, error) {
	rows, err := s.db.QueryContext(ctx, `select id,task_id,coalesce(task_run_id,''),type,payload,created_at from task_events where task_id=? order by created_at desc`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []TaskEvent{}
	for rows.Next() {
		var item TaskEvent
		if err := rows.Scan(&item.ID, &item.TaskID, &item.TaskRunID, &item.Type, &item.Payload, &item.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Server) recordTaskEventTx(ctx context.Context, tx *sql.Tx, taskID, taskRunID, typ string, payload any, now time.Time) error {
	eventID := uuid.NewString()
	payloadJSON := mustJSON(payload)
	if _, err := tx.ExecContext(ctx, `insert into task_events (id,task_id,task_run_id,type,payload,created_at) values (?,?,?,?,?,?)`, eventID, taskID, nullTaskRunID(taskRunID), typ, payloadJSON, now); err != nil {
		return err
	}
	if !s.remoteRelayConfigured() {
		return nil
	}
	// The task event and its remote delivery record share the same SQLite
	// transaction. A crash cannot leave the cloud unaware of a committed state
	// change, and a failed outbox write rolls back the business change as well.
	return s.enqueueRemoteEventTx(ctx, tx, eventID, taskID, taskRunID, typ, payloadJSON, now)
}

func nullTaskRunID(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// 只使用本轮退回意见。重新下发、验收、重开后，旧意见留在历史中。
func taskReviewNote(ctx context.Context, q sqlQueryer, id string) (string, error) {
	var kind, payload string
	err := q.QueryRowContext(ctx, `select type,payload from task_events where task_id=?
 and type in ('task.changes_requested','task.dispatched','task.accepted','task.reopened')
 order by created_at desc,rowid desc limit 1`, id).Scan(&kind, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil || kind != "task.changes_requested" {
		return "", err
	}
	var review struct{ Note string }
	if err := json.Unmarshal([]byte(payload), &review); err != nil {
		return "", err
	}
	return strings.TrimSpace(review.Note), nil
}

func taskPrompt(task Task, reviewNote string) string {
	if reviewNote == "" || strings.Contains(task.Description, reviewNote) {
		return task.Description
	}
	return task.Description + "\n\n修改意见：" + reviewNote
}

func (s *Server) taskDispatchEligibility(ctx context.Context, task Task) (bool, string, error) {
	if owned, err := projectBotOwnsBoardTask(ctx, s.db, task.ID); err != nil || owned {
		return false, "任务由 Bot 托管，请在 Bot 对话中继续", err
	}
	claim, claimed, err := taskExecutionClaim(ctx, s.db, task.ID)
	if err != nil {
		return false, "", err
	}
	if claimed {
		if claim.OwnerKind == string(taskSourceSupervision) {
			return false, errTaskSupervised.Error(), nil
		}
		return false, "任务已有执行归属，请先结束原执行", nil
	}
	if task.Status != taskTodo && task.Status != taskActionRequired && task.Status != taskAwaitingReview {
		return false, "任务当前状态不可下发", nil
	}
	if len(task.BlockedBy) > 0 {
		titles := make([]string, 0, len(task.BlockedBy))
		for _, blocker := range task.BlockedBy {
			titles = append(titles, blocker.Title)
		}
		return false, "等待前置任务完成：" + strings.Join(titles, "、"), nil
	}
	var active bool
	if err := s.db.QueryRowContext(ctx, `select exists(select 1 from task_runs where task_id=? and status in ('queued','running'))`, task.ID).Scan(&active); err != nil {
		return false, "", err
	}
	if active {
		return false, "任务已有活动执行", nil
	}
	return true, "", nil
}

type taskDispatchTarget struct {
	ConversationID string `json:"conversationId"`
	Title          string `json:"title"`
	AgentID        string `json:"agentId"`
	Policy         string `json:"policy"`
	WorkspaceID    string `json:"workspaceId"`
	Path           string `json:"path"`
}

func (s *Server) defaultTaskDispatchTarget(ctx context.Context, projectID string) (*taskDispatchTarget, error) {
	var target taskDispatchTarget
	var conversation Conversation
	err := s.db.QueryRowContext(ctx, `select c.id,c.title,c.agent_id,c.execution_policy,c.permission_mode,c.agent_session_id,coalesce(w.id,''),coalesce(w.path,p.path)
 from conversations c join projects p on p.id=c.project_id left join conversation_workspaces w on w.id=c.active_workspace_id
 where c.project_id=? and c.status in ('idle','running') and c.origin<>'scheduled'
 and not exists(select 1 from git_task_records r where r.conversation_id=c.id)
 and not exists(select 1 from supervision_conversation_links l where l.conversation_id=c.id)
 order by case when c.status='idle' then 0 else 1 end,c.last_activity_at desc,c.id desc limit 1`, projectID).
		Scan(&target.ConversationID, &target.Title, &target.AgentID, &conversation.ExecutionPolicy, &conversation.PermissionMode, &conversation.AgentSessionID, &target.WorkspaceID, &target.Path)
	target.Policy = conversation.executionPolicy()
	return &target, err
}

type taskDispatchInput struct {
	ConversationID      string              `json:"conversationId"`
	ConfirmedTarget     *taskDispatchTarget `json:"confirmedTarget"`
	ExpectedDescription *string             `json:"expectedDescription"`
	ReviewNote          string              `json:"reviewNote"`
}

func (s *Server) dispatchTask(w http.ResponseWriter, r *http.Request) {
	var input taskDispatchInput
	if r.Body != http.NoBody && r.ContentLength != 0 && !decode(w, r, &input) {
		return
	}
	result, status, err := s.dispatchTaskWithInput(r.Context(), chi.URLParam(r, "taskID"), input)
	if err != nil {
		writeError(w, status, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

type taskDispatchResult struct {
	Message Message `json:"message"`
	RunID   string  `json:"runId"`
	TaskRun TaskRun `json:"taskRun"`
}

func (s *Server) dispatchTaskWithInput(ctx context.Context, taskID string, input taskDispatchInput) (taskDispatchResult, int, error) {
	task, err := s.taskByID(ctx, taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return taskDispatchResult{}, http.StatusNotFound, errors.New("task not found")
	}
	if err != nil {
		return taskDispatchResult{}, http.StatusInternalServerError, err
	}

	allowed, reason, err := s.taskDispatchEligibility(ctx, task)
	if err != nil {
		return taskDispatchResult{}, http.StatusInternalServerError, err
	}
	if !allowed {
		return taskDispatchResult{}, http.StatusConflict, errors.New(reason)
	}
	if input.ExpectedDescription != nil && *input.ExpectedDescription != task.Description {
		return taskDispatchResult{}, http.StatusConflict, errors.New("任务说明已变化，请重新确认下发")
	}
	conversationID := input.ConversationID
	if conversationID == "" {
		var target *taskDispatchTarget
		target, err = s.defaultTaskDispatchTarget(ctx, task.ProjectID)
		if err == nil {
			conversationID = target.ConversationID
		}
	} else {
		err = s.db.QueryRowContext(ctx, `select id from conversations where id=? and project_id=? and status in ('idle','running')`, conversationID, task.ProjectID).Scan(&conversationID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return taskDispatchResult{}, http.StatusConflict, errors.New("conversation is unavailable for task dispatch")
	}
	if err != nil {
		return taskDispatchResult{}, http.StatusInternalServerError, err
	}
	now := time.Now().UTC()
	prompt := taskPrompt(task, input.ReviewNote)
	// 验收条件已从产品移除，task_runs.acceptance_snapshot 仅保留旧 run 的历史快照；
	// 新 run 一律快照空值（prompt 也不再包含验收条件段）。
	taskRun := &TaskRun{ID: uuid.NewString(), TaskID: task.ID, ConversationID: conversationID, PromptSnapshot: prompt, AcceptanceSnapshot: "", CreatedAt: now}
	taskRun.confirmedTarget, taskRun.reviewNote = input.ConfirmedTarget, input.ReviewNote
	message, runID, record, status, err := s.startMessage(ctx, conversationID, taskRun.PromptSnapshot, "", &runStartRecord{Task: taskRun})
	if err != nil {
		return taskDispatchResult{}, status, err
	}
	if record == nil || record.Task == nil {
		return taskDispatchResult{}, http.StatusInternalServerError, errors.New("task dispatch did not create a task run")
	}
	return taskDispatchResult{Message: message, RunID: runID, TaskRun: *record.Task}, http.StatusAccepted, nil
}

func (s *Server) reviewTask(w http.ResponseWriter, r *http.Request) {
	task, err := s.taskByID(r.Context(), chi.URLParam(r, "taskID"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("task not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var input struct {
		Action string `json:"action"`
		Note   string `json:"note"`
	}
	if !decode(w, r, &input) {
		return
	}
	if task.Status != taskAwaitingReview {
		writeError(w, http.StatusConflict, errors.New("task is not awaiting review"))
		return
	}
	if input.Action != "accept" && input.Action != "request_changes" {
		writeError(w, http.StatusBadRequest, errors.New("review action must accept or request_changes"))
		return
	}
	input.Note = strings.TrimSpace(input.Note)
	if input.Action == "request_changes" && input.Note == "" {
		writeError(w, http.StatusBadRequest, errors.New("a change request needs a reason"))
		return
	}
	now := time.Now().UTC()
	nextStatus, eventType := taskDone, "task.accepted"
	if input.Action == "request_changes" {
		nextStatus, eventType = taskActionRequired, "task.changes_requested"
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	if err := rejectSupervisedTaskMutation(r.Context(), tx, task.ID); err != nil {
		writeTaskExecutionError(w, err)
		return
	}
	owned, err := projectBotOwnsBoardTask(r.Context(), tx, task.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if owned {
		writeError(w, http.StatusConflict, errors.New("该任务由 Bot 复核，请前往 Bot 对话查看进度"))
		return
	}
	result, err := tx.ExecContext(r.Context(), `update tasks set status=?,updated_at=?,completed_at=case when ?='done' then ? else null end where id=? and status=?`, nextStatus, now, nextStatus, now, task.ID, taskAwaitingReview)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	changed, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if changed != 1 {
		writeError(w, http.StatusConflict, errors.New("task status changed before review was recorded"))
		return
	}
	if err := s.recordTaskEventTx(r.Context(), tx, task.ID, "", eventType, map[string]string{"note": input.Note}, now); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 人工确认验收后无需再次通知；要求修改仍需提醒后续处理。
	if nextStatus == taskActionRequired {
		s.notifyTaskStatusChange(r.Context(), task.ID, nextStatus)
	}
	task.Status, task.UpdatedAt = nextStatus, now
	if nextStatus == taskDone {
		task.CompletedAt = &now
	} else {
		task.CompletedAt = nil
	}
	writeJSON(w, http.StatusOK, task)
}

// reviewAllTasks accepts every task in a project that is currently awaiting
// review and available for manual acceptance. The response includes skipped tasks.
func (s *Server) reviewAllTasks(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	if !s.projectExists(r.Context(), projectID) {
		writeError(w, http.StatusNotFound, errors.New("project not found"))
		return
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	// 统计项目当前待验收任务总数。
	var total int
	if err := tx.QueryRowContext(r.Context(), `select count(*) from tasks where project_id=? and status=?`, projectID, taskAwaitingReview).Scan(&total); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if total == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"accepted": 0, "skipped": 0, "total": 0})
		return
	}
	const reviewable = `status=? and not ` + projectBotBoardOwned + `
and not exists(select 1 from task_execution_claims c where c.task_id=tasks.id and c.owner_kind='supervision')`
	rows, err := tx.QueryContext(r.Context(), `select id from tasks where project_id=? and `+reviewable, projectID, taskAwaitingReview)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var accepted []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		accepted = append(accepted, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := rows.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	skipped := total - len(accepted)
	if len(accepted) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"accepted": 0, "skipped": skipped, "total": total})
		return
	}
	placeholders := strings.Repeat("?,", len(accepted))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, len(accepted)+3)
	args = append(args, taskDone, now, now)
	for _, id := range accepted {
		args = append(args, id)
	}
	query := `update tasks set status=?,updated_at=?,completed_at=? where id in (` + placeholders + `) and ` + reviewable
	args = append(args, taskAwaitingReview)
	result, err := tx.ExecContext(r.Context(), query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 事务内同一锁窗口下仍可能让状态被并发改动漏过 where status=?；
	// 一旦实际修改行数与预期不符，整批中止（下面的 defer rollback），避免写入落空事件。
	changed, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if int(changed) != len(accepted) {
		writeError(w, http.StatusConflict, errors.New("task status changed before review was recorded"))
		return
	}
	for _, id := range accepted {
		if err := s.recordTaskEventTx(r.Context(), tx, id, "", "task.accepted", map[string]string{"note": ""}, now); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 人工确认验收后无需再次通知，与单任务验收行为一致。
	writeJSON(w, http.StatusOK, map[string]any{"accepted": len(accepted), "skipped": skipped, "total": total})
}

func (s *Server) reopenTask(w http.ResponseWriter, r *http.Request) {
	s.transitionTaskState(w, r, "task.reopened", taskDone, taskTodo)
}

func (s *Server) transitionTaskState(w http.ResponseWriter, r *http.Request, eventType, allowedStatus, nextStatus string) {
	task, err := s.taskByID(r.Context(), chi.URLParam(r, "taskID"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("task not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if task.Status != allowedStatus {
		writeError(w, http.StatusConflict, errors.New("task cannot transition from its current status"))
		return
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	if err := rejectSupervisedTaskMutation(r.Context(), tx, task.ID); err != nil {
		writeTaskExecutionError(w, err)
		return
	}
	result, err := tx.ExecContext(r.Context(), `update tasks set status=?,updated_at=?,completed_at=null,cancelled_at=null where id=? and status=?`, nextStatus, now, task.ID, allowedStatus)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	changed, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if changed != 1 {
		writeError(w, http.StatusConflict, errors.New("task status changed before transition was recorded"))
		return
	}
	if err := s.recordTaskEventTx(r.Context(), tx, task.ID, "", eventType, map[string]string{"status": nextStatus}, now); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	task.Status, task.UpdatedAt, task.CompletedAt, task.CancelledAt = nextStatus, now, nil, nil
	writeJSON(w, http.StatusOK, task)
}

func (s *Server) stopTask(w http.ResponseWriter, r *http.Request) {
	if err := rejectSupervisedTaskMutation(r.Context(), s.db, chi.URLParam(r, "taskID")); err != nil {
		writeTaskExecutionError(w, err)
		return
	}
	task, err := s.taskByID(r.Context(), chi.URLParam(r, "taskID"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("task not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var runID, taskRunStatus, conversationID string
	err = s.db.QueryRowContext(r.Context(), `select run_id,status,coalesce(conversation_id,'') from task_runs where task_id=? and status in ('queued','running') order by created_at desc limit 1`, task.ID).Scan(&runID, &taskRunStatus, &conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusConflict, errors.New("task has no active execution"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if taskRunStatus == "queued" {
		writeError(w, http.StatusConflict, errors.New("queued task cannot be stopped independently"))
		return
	}
	var otherActive bool
	if err := s.db.QueryRowContext(r.Context(), `select exists(select 1 from task_runs where conversation_id=? and run_id<>? and status in ('queued','running'))`, conversationID, runID).Scan(&otherActive); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if otherActive {
		writeError(w, http.StatusConflict, errors.New("cannot stop a task while this conversation has other queued task runs"))
		return
	}
	status, code, err := s.stopRunByID(r.Context(), runID, false)
	if err != nil {
		writeError(w, code, err)
		return
	}
	writeJSON(w, code, map[string]string{"status": status})
}

func (s *Server) validateTaskDispatchTx(ctx context.Context, tx *sql.Tx, taskRun TaskRun, conversation Conversation) error {
	if owned, err := projectBotOwnsBoardTask(ctx, tx, taskRun.TaskID); err != nil || owned {
		return errors.Join(err, errTaskExecutionClaimed)
	}
	claim, claimed, err := taskExecutionClaim(ctx, tx, taskRun.TaskID)
	if err != nil {
		return err
	}
	if claimed {
		if claim.OwnerKind == string(taskSourceSupervision) {
			return errTaskSupervised
		}
		return errTaskExecutionClaimed
	}
	var projectID, status, description string
	if err := tx.QueryRowContext(ctx, `select project_id,status,description from tasks where id=?`, taskRun.TaskID).Scan(&projectID, &status, &description); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("task not found")
		}
		return err
	}
	if projectID != conversation.ProjectID || taskRun.ConversationID != conversation.ID {
		return errors.New("task and conversation must belong to the same project")
	}
	if status != taskTodo && status != taskActionRequired && status != taskAwaitingReview {
		return errors.New("task current status cannot be dispatched")
	}
	if taskRun.reviewNote != "" {
		note, err := taskReviewNote(ctx, tx, taskRun.TaskID)
		if err != nil {
			return err
		}
		if status != taskActionRequired || taskRun.reviewNote != note {
			return errors.New("修改意见已变化，请重新确认下发")
		}
	}
	if taskRun.PromptSnapshot != taskPrompt(Task{Description: description}, taskRun.reviewNote) {
		return errors.New("任务说明已变化，请重新确认下发")
	}
	var blockers int
	dependencyQuery := `select count(*) from task_dependencies dependency join tasks predecessor on predecessor.id=dependency.predecessor_task_id where dependency.task_id=? and predecessor.status<>?`
	dependencyArgs := []any{taskRun.TaskID, taskDone}
	if err := tx.QueryRowContext(ctx, dependencyQuery, dependencyArgs...).Scan(&blockers); err != nil {
		return err
	}
	if blockers > 0 {
		return errors.New("task has unfinished predecessor tasks")
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `select exists(select 1 from task_runs where task_id=? and status in ('queued','running'))`, taskRun.TaskID).Scan(&active); err != nil {
		return err
	}
	if active {
		return errors.New("task already has an active execution")
	}
	return nil
}

// readAutoReviewEnabledTx reports whether automatic task acceptance is switched
// on. It is read from the given connection (typically a transaction) so the
// check can be part of the same atomic write window as the status transition.
func (s *Server) readAutoReviewEnabledTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var enabled bool
	err := tx.QueryRowContext(ctx, `select auto_review from app_preferences where id=1`).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return enabled, err
}

func (s *Server) finishTaskRunTx(ctx context.Context, tx *sql.Tx, runID, runStatus, failureReason string, now time.Time) error {
	var taskRunID, taskID, taskRunStatus string
	var source taskExecutionSource
	err := tx.QueryRowContext(ctx, `select id,task_id,status,execution_source from task_runs where run_id=?`, runID).Scan(&taskRunID, &taskID, &taskRunStatus, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if taskRunStatus != "queued" && taskRunStatus != "running" {
		return nil
	}
	claim, claimed, err := taskExecutionClaim(ctx, tx, taskID)
	if err != nil {
		return err
	}
	supervised := source == taskSourceSupervision || (claimed && claim.OwnerKind == string(taskSourceSupervision))
	taskRunTerminalStatus, taskStatus := "", ""
	switch runStatus {
	case "completed":
		taskRunTerminalStatus, taskStatus = "succeeded", taskAwaitingReview
		// 自动验收开启时，任务成功完成即直接验收为 done，无需用户点击。
		autoReview, err := s.readAutoReviewEnabledTx(ctx, tx)
		if err != nil {
			return err
		}
		if autoReview && !supervised {
			taskStatus = taskDone
		}
	case "failed", "stopped", "interrupted":
		taskRunTerminalStatus, taskStatus = runStatus, taskActionRequired
	default:
		return fmt.Errorf("unsupported task run terminal status: %s", runStatus)
	}
	if failureReason == "" && runStatus != "completed" {
		failureReason = runStatus
	}
	result, err := tx.ExecContext(ctx, `update task_runs set status=?,finished_at=?,failure_reason=? where id=? and status in ('queued','running')`, taskRunTerminalStatus, now, failureReason, taskRunID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return fmt.Errorf("task run %s: expected queued/running but status was already terminal", taskRunID)
	}
	if supervised {
		// Run 终态不等于业务完成，也不能释放会话的长期认领。
		// 托管结果消费服务将另行判断交回问题、实施事实和后续验收。
		return s.recordTaskEventTx(ctx, tx, taskID, taskRunID, "task.run_"+taskRunTerminalStatus, map[string]string{"runId": runID, "status": taskRunTerminalStatus}, now)
	}
	var taskCompletedAt any
	if taskStatus == taskDone {
		taskCompletedAt = now
	}
	taskResult, err := tx.ExecContext(ctx, `update tasks set status=?,updated_at=?,completed_at=? where id=? and status=?`, taskStatus, now, taskCompletedAt, taskID, taskRunning)
	if err != nil {
		return err
	}
	taskChanged, err := taskResult.RowsAffected()
	if err != nil {
		return err
	}
	if taskChanged == 0 {
		return fmt.Errorf("task %s: expected running but status had already changed", taskID)
	}
	if err := releaseTaskExecutionTx(ctx, tx, taskID, string(taskSourceManual), taskRunID); err != nil {
		return err
	}
	// 自动验收视为任务被自动接受，补记一条 task.accepted 事件便于审计追踪。
	if taskStatus == taskDone {
		if err := s.recordTaskEventTx(ctx, tx, taskID, taskRunID, "task.accepted", map[string]string{"runId": runID, "auto": "true"}, now); err != nil {
			return err
		}
	}
	return s.recordTaskEventTx(ctx, tx, taskID, taskRunID, "task.run_"+taskRunTerminalStatus, map[string]string{"runId": runID, "status": taskRunTerminalStatus}, now)
}
