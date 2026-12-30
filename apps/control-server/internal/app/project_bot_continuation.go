package app

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Persist the question, task transition and conversation entry in the same
// transaction. Ordinary answers then use the existing answer_question path.
func requestProjectBotDecision(ctx context.Context, tx *sql.Tx, assignment, taskID, reason string) error {
	var title string
	var review bool
	if err := tx.QueryRowContext(ctx, "select state='review' from project_bot_tasks where id=? and assignment_id=?", taskID, assignment).Scan(&review); err != nil {
		return err
	}
	err := tx.QueryRowContext(ctx, `update project_bot_tasks set state='waiting'
 where assignment_id=? and id=? and state in ('review','blocked','queued')
 and not exists(select 1 from project_bot_questions where assignment_id=? and task_id=? and closed=0)
 returning title`, assignment, taskID, assignment, taskID).Scan(&title)
	if errors.Is(err, sql.ErrNoRows) {
		return errBotConflict
	}
	if err != nil {
		return err
	}
	question := truncateBotRunes(title, 120) + "：" + truncateBotRunes(strings.TrimSpace(reason), 1200)
	qid := uuid.NewString()
	if _, err = tx.ExecContext(ctx, `insert into project_bot_questions(id,assignment_id,task_id,text) values(?,?,?,?)`, qid, assignment, taskID, question); err != nil {
		return err
	}
	if review {
		if _, err = tx.ExecContext(ctx, `insert into project_bot_review_answers(question_id,candidate_id,generation)
        select ?,id,generation from project_bot_candidates where assignment_id=? and task_id=? order by rowid desc limit 1`, qid, assignment, taskID); err != nil {
			return err
		}
	}
	return appendProjectBotEvent(ctx, tx, assignment, "question", question, taskID)
}

// Hold only the affected lane. The scheduler's existing periodic scan also
// picks these records up after a restart. Backoff saturates, retries do not.
func projectBotServiceWait(ctx context.Context, tx *sql.Tx, a projectBotAssignment, turn projectBotTurn, runErr error) (bool, error) {
	lane := "work"
	if turn.chat() {
		lane = "chat"
	}
	if turn.chat() && errors.Is(runErr, errProjectBotServiceBusy) {
		newer, err := projectBotHasChatAfter(ctx, tx, a.ID, turn.ChatIngress)
		if err != nil || newer {
			return false, err
		}
	}
	if !errors.Is(runErr, errProjectBotServiceBusy) {
		// A peer can report a busy service after this turn has started.
		_, err := tx.ExecContext(ctx, `delete from project_bot_wakeups where assignment_id=? and lane=? and failures=?`, a.ID, lane, turn.WakeupFailures)
		return false, err
	}
	var failures int
	err := tx.QueryRowContext(ctx, `insert into project_bot_wakeups(assignment_id,lane,failures,ready_at) values(?,?,1,0)
 on conflict(assignment_id,lane) do update set failures=failures+1 returning failures`, a.ID, lane).Scan(&failures)
	if err != nil {
		return false, err
	}
	wait := 30 * time.Second << min(failures-1, 5)
	_, err = tx.ExecContext(ctx, `update project_bot_wakeups set ready_at=? where assignment_id=? and lane=?`, time.Now().Add(wait).Unix(), a.ID, lane)
	if err == nil && failures == 1 {
		err = appendProjectBotEvent(ctx, tx, a.ID, "status", "模型服务暂时繁忙，已保存进度，将自动重试。", turn.TaskID)
	}
	return true, err
}

func finishProjectBotBlockers(ctx context.Context, tx *sql.Tx, a projectBotAssignment) error {
	pending, err := projectBotHasPendingInstructions(ctx, tx, a)
	if err != nil || pending {
		return err
	}
	if err := askAboutProjectBotBlockers(ctx, tx, a.ID); err != nil {
		return err
	}
	return syncProjectBotBoardTasks(ctx, tx, a.ID)
}

// The planner gets the first opportunity to diagnose a blocked worker. If
// it leaves the task without an action, surface the evidence in the inbox.
func askAboutProjectBotBlockers(ctx context.Context, tx *sql.Tx, id string) error {
	rows, err := tx.QueryContext(ctx, `select id,report from project_bot_tasks
 where assignment_id=? and state='blocked' and not exists
 (select 1 from project_bot_planner_faults f where f.assignment_id=project_bot_tasks.assignment_id and f.question_id<>'') and not exists
 (select 1 from project_bot_questions q where q.assignment_id=? and q.task_id=project_bot_tasks.id and q.closed=0)`, id, id)
	if err != nil {
		return err
	}
	type blocker struct{ task, reason string }
	var pending []blocker
	for rows.Next() {
		var item blocker
		if err := rows.Scan(&item.task, &item.reason); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, item := range pending {
		if item.reason == "" {
			item.reason = "执行结束后没有取得可验收结果，复查也没有找到下一步。"
		}
		if err := requestProjectBotDecision(ctx, tx, id, item.task, item.reason+"\n有没有可用的复现步骤、环境信息或其他线索？直接回复即可接着处理。"); err != nil {
			return err
		}
	}
	return nil
}

func askAboutProjectBotCancelledDependencies(ctx context.Context, tx *sql.Tx, id string) error {
	rows, err := tx.QueryContext(ctx, `select t.id,(
 select p.title from project_bot_dependencies d join project_bot_tasks p on p.id=d.precedent_id
 where d.task_id=t.id and p.state='cancelled' order by p.rowid limit 1)
 from project_bot_tasks t where t.assignment_id=? and t.state in ('queued','review') and `+projectBotCancelledDependency, id)
	if err != nil {
		return err
	}
	type blockedTask struct{ id, predecessor string }
	var tasks []blockedTask
	for rows.Next() {
		var task blockedTask
		if err := rows.Scan(&task.id, &task.predecessor); err != nil {
			rows.Close()
			return err
		}
		tasks = append(tasks, task)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, task := range tasks {
		reason := fmt.Sprintf("前置任务「%s」已停止。请指定替代前置，或告诉我是否调整这项任务的范围。", truncateBotRunes(task.predecessor, 120))
		if err := requestProjectBotDecision(ctx, tx, id, task.id, reason); err != nil {
			return err
		}
	}
	return nil
}

func rememberProjectBotRework(ctx context.Context, tx *sql.Tx, assignment, taskID string) error {
	c, err := loadProjectBotCandidate(ctx, tx, assignment, taskID)
	if err != nil {
		return err
	}
	var observation, previous string
	err = tx.QueryRowContext(ctx, `select json_array(
      (select json_group_array(json_array(command,state,diagnostic)) from (
        select command,state,case when state='passed' then '' else `+projectBotReviewOutputSQL("k")+` end diagnostic from project_bot_checks k
        where candidate_id=? and generation=? and reviewer=1 group by command,state,diagnostic)),
      (select coalesce(max(rowid),0) from project_bot_questions where assignment_id=? and task_id=? and closed=1 and answer<>'')
    ), coalesce((select observation from project_bot_rework where task_id=? and candidate_id=? and generation=?),'')`,
		c.ID, c.Generation, assignment, taskID, taskID, c.ID, c.Generation).Scan(&observation, &previous)
	if err != nil {
		return err
	}
	observation, err = projectBotStableReworkObservation(observation)
	if err != nil {
		return err
	}
	if previous != "" {
		previous, err = projectBotStableReworkObservation(previous)
		if err != nil {
			return err
		}
		if observation == previous {
			return errors.New("同一草稿已按相同要求返工，复核没有新增证据。请用不同的验证或修复方案，确实需要用户时用 ask 提出具体问题")
		}
	}
	_, err = tx.ExecContext(ctx, `insert into project_bot_rework(task_id,candidate_id,generation,observation) values(?,?,?,?)
        on conflict(task_id) do update set candidate_id=excluded.candidate_id,generation=excluded.generation,observation=excluded.observation`, taskID, c.ID, c.Generation, observation)
	return err
}

func projectBotStableReworkObservation(raw string) (string, error) {
	// Normalize both saved and current observations so a restart or upgrade
	// cannot make the same diagnostics count as another reason to rework.
	var observation [2]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &observation); err != nil {
		return "", err
	}
	var checks [][3]string
	if err := json.Unmarshal(observation[0], &checks); err != nil {
		return "", err
	}
	for i, check := range checks {
		checks[i][2] = projectBotReviewDiagnostic(check[0], check[2])
	}
	slices.SortFunc(checks, func(a, b [3]string) int {
		return cmp.Or(strings.Compare(a[0], b[0]), strings.Compare(a[1], b[1]), strings.Compare(a[2], b[2]))
	})
	result, err := json.Marshal([]any{slices.Compact(checks), observation[1]})
	return string(result), err
}

// A turn deadline ends one process. Continue from a saved draft while new
// independent observations are possible. Without a new passing command, a
// repeated interruption is handed back to the planner for a different action.
func projectBotResumeCheckpoint(ctx context.Context, tx *sql.Tx, turn projectBotTurn) (bool, error) {
	var advanced bool
	if turn.CodeTask {
		result, err := tx.ExecContext(ctx, `insert into project_bot_verified_progress(task_id,task_revision,candidate_id,command)
        select t.id,t.task_revision,c.id,k.command from project_bot_tasks t
        join project_bot_candidates c on c.task_id=t.id and c.assignment_id=t.assignment_id
        join project_bot_checks k on k.candidate_id=c.id and k.generation=c.generation
        where t.id=? and t.assignment_id=? and t.state='running' and t.task_revision=?
        and c.id=(select id from project_bot_candidates where task_id=t.id order by rowid desc limit 1)
        and k.state='passed' and k.reviewer=0
        on conflict do nothing`, turn.TaskID, turn.Assignment.ID, turn.TaskRevision)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		advanced = count > 0
	}
	result, err := tx.ExecContext(ctx, `update project_bot_tasks set auto_retry_revision=task_revision
        where id=? and assignment_id=? and state='running' and task_revision=? and (auto_retry_revision<>task_revision or ?)`,
		turn.TaskID, turn.Assignment.ID, turn.TaskRevision, advanced)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// Rebuild the planner from durable state on interruption. Repeated failures
// without a new observation require a decision, not an unattended busy loop.
func diagnoseProjectBotPlanner(ctx context.Context, tx *sql.Tx, a projectBotAssignment, cause error) (bool, error) {
	state, err := loadProjectBotReviewState(ctx, tx, a.ID)
	if err != nil {
		return false, err
	}
	signature := fmt.Sprintf("%d:%d:%d:%s:%s", a.requirements, a.Result, a.chatCursor, a.Revision, state)
	result, err := tx.ExecContext(ctx, `insert into project_bot_planner_faults(assignment_id,fingerprint) values(?,?)
    on conflict(assignment_id) do update set fingerprint=excluded.fingerprint
    where fingerprint<>excluded.fingerprint and question_id=''`, a.ID, signature)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed > 0 {
		return true, appendProjectBotEvent(ctx, tx, a.ID, "status", "协调执行中断，已保留任务和验证记录，正在用新会话核查未完成部分。", "")
	}
	id := uuid.NewString()
	question := "协调者重新检查后仍未恢复，已保留进度。" + truncateBotRunes(redactAgentText(cause.Error()), 320) + "。请确认本机 CLI 登录和运行环境是否可用，或补充可用的替代检查方式。"
	result, err = tx.ExecContext(ctx, `update project_bot_planner_faults set question_id=? where assignment_id=? and question_id=''`, id, a.ID)
	if err != nil {
		return false, err
	}
	changed, err = result.RowsAffected()
	if err != nil || changed == 0 {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `insert into project_bot_questions(id,assignment_id,task_id,text) values(?,?,'',?)`, id, a.ID, question); err != nil {
		return false, err
	}
	return false, appendProjectBotEvent(ctx, tx, a.ID, "question", question, "")
}

// Titles are display text. Do not evade rework tracking by creating the
// same assignment again under another title.
func findEquivalentProjectBotTask(ctx context.Context, q projectBotQueryer, assignment, kind, body string) (string, error) {
	rows, err := q.QueryContext(ctx, `select t.id,t.instruction from project_bot_tasks t
 where assignment_id=? and kind=? and state<>'cancelled' and `+projectBotBoardBindingCurrent+" order by t.rowid", assignment, kind)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	instruction := strings.Join(strings.Fields(body), " ")
	for rows.Next() {
		var id, previous string
		if err := rows.Scan(&id, &previous); err != nil {
			return "", err
		}
		if instruction == strings.Join(strings.Fields(previous), " ") {
			return id, nil
		}
	}
	return "", rows.Err()
}

type projectBotWorkerNote struct {
	Sender       string             `json:"sender"`
	Text         string             `json:"text"`
	Dependencies []projectMemoryRef `json:"-"`
}

func sendProjectBotWorkerNote(ctx context.Context, tx *sql.Tx, a projectBotAssignment, turn projectBotTurn, target, body string, refs []projectMemoryRef) (string, error) {
	if turn.TaskID == target || target == "" {
		return "", errBotConflict
	}
	result, err := tx.ExecContext(ctx, `insert into project_bot_worker_notes(assignment_id,sender_id,target_id,target_revision,requirements,text,created_at,memory_dependencies)
    select t.assignment_id,?,t.id,t.task_revision,?,?,CURRENT_TIMESTAMP,?
    from project_bot_tasks t where t.id=? and t.assignment_id=? and t.state not in ('done','cancelled','cancelling')
    and exists(select 1 from project_bot_tasks s where s.id=? and s.assignment_id=t.assignment_id and s.state='running')
    on conflict(assignment_id,sender_id,target_id,target_revision,requirements,text)
    do update set memory_dependencies=excluded.memory_dependencies
    where project_bot_worker_notes.memory_dependencies<>'[]'
      and project_bot_worker_notes.memory_dependencies<>excluded.memory_dependencies`, turn.TaskID, a.requirements, body, projectMemoryJSON(refs), target, a.ID, turn.TaskID)
	if err != nil {
		return "", err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if count == 0 {
		return "消息已存在，或接收任务已经结束", nil
	}
	return "已将消息持久化到对应任务，运行中可读取，重开时会自动带上。", nil
}
func loadProjectBotWorkerNotes(ctx context.Context, q projectBotQueryer, assignment, task string, requirements, revision int64) ([]projectBotWorkerNote, error) {
	rows, err := q.QueryContext(ctx, `select sender_id,text,memory_dependencies from project_bot_worker_notes
    where assignment_id=? and target_id=? and requirements=? and target_revision=? order by id desc limit 20`, assignment, task, requirements, revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	notes := []projectBotWorkerNote{}
	for rows.Next() {
		var note projectBotWorkerNote
		var refs string
		if err := rows.Scan(&note.Sender, &note.Text, &refs); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(refs), &note.Dependencies) == nil {
			notes = append(notes, note)
		}
	}
	return notes, rows.Err()
}
