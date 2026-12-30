package app

import (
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

// A reviewer owns the only integration lane. The assignment's result cannot
// advance while a writer is running. Drafts are overlays against immutable
// versions, so a disjoint draft can use a new parent without copying files.
func integrateProjectBotReviews(ctx context.Context, tx *sql.Tx, a projectBotAssignment) error {
	rows, err := tx.QueryContext(ctx, `select t.id,c.id,c.parent,c.requirements from project_bot_tasks t
 join project_bot_candidates c on c.task_id=t.id and c.assignment_id=t.assignment_id
 where t.assignment_id=? and t.kind='code' and t.state='review'
 and c.rowid=(select max(rowid) from project_bot_candidates where task_id=t.id)
 and (c.parent<>? or c.requirements<>?) and `+projectBotDependenciesReady, a.ID, a.Result, a.requirements)
	if err != nil {
		return err
	}
	var drafts []projectBotCandidate
	for rows.Next() {
		var c projectBotCandidate
		if err := rows.Scan(&c.TaskID, &c.ID, &c.Parent, &c.Requirements); err != nil {
			rows.Close()
			return err
		}
		drafts = append(drafts, c)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, c := range drafts {
		var overlap bool
		if err = tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_candidate_files f
    join project_bot_result_files r on r.assignment_id=? and r.version>? and r.version<=?
    where f.candidate_id=? and (r.path_key=f.path_key or instr(r.path_key,f.path_key||'/')=1 or instr(f.path_key,r.path_key||'/')=1))`, a.ID, c.Parent, a.Result, c.ID).Scan(&overlap); err != nil {
			return err
		}
		var message string
		if overlap || c.Requirements != a.requirements || c.Parent > a.Result {
			// prepareProjectBotCandidate retains this draft via previous_id.
			if _, err = tx.ExecContext(ctx, "update project_bot_tasks set state='queued' where id=? and assignment_id=? and state='review'", c.TaskID, a.ID); err != nil {
				return err
			}
			message = "成果路径冲突或要求已变更，已保留原草稿，任务将从最新成果重新整合。"
		} else {
			if _, err = tx.ExecContext(ctx, `update project_bot_candidates set parent=?,generation=generation+1 where id=? and parent=?`, a.Result, c.ID, c.Parent); err != nil {
				return err
			}
			message = fmt.Sprintf("草稿已叠加到第 %d 版成果，原复核记录仅供参考，需要在组合版本重新验证。", a.Result)
		}
		if err = appendProjectBotEvent(ctx, tx, a.ID, "status", message, c.TaskID); err != nil {
			return err
		}
	}
	if len(drafts) != 0 {
		return syncProjectBotBoardTasks(ctx, tx, a.ID)
	}
	return nil
}

const projectBotGoalReviewNotice = "第 %d 版候选已汇总，正在核对原始要求和组合回归。"

func (s *Server) migrateProjectBotGoalReviews(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Older schedulers could lose the pending marker on claim. A stored review
	// or the original scheduler notice distinguishes those results from legacy deliveries.
	if _, err := tx.ExecContext(ctx, `update project_bot_assignments as a set goal_review_version=result_version
where goal_review_version=0 and result_version>0 and (pending_goal_version=result_version
or exists(select 1 from project_bot_goal_reviews r where r.assignment_id=a.id and r.result_version=a.result_version)
or exists(select 1 from project_bot_events e where e.assignment_id=a.id and e.kind='bot' and e.text=printf(?,a.result_version)))`, projectBotGoalReviewNotice); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `select `+projectBotAssignmentFields+` from project_bot_assignments a
where result_version>0 and goal_review_version=result_version and pending_goal_version<>result_version
and state in ('open','paused','uncertain')
and exists(select 1 from project_bot_tasks t where t.assignment_id=a.id and t.kind='code' and t.state='done')`)
	if err != nil {
		return err
	}
	var assignments []projectBotAssignment
	for rows.Next() {
		a, err := scanProjectBotAssignment(rows)
		if err != nil {
			rows.Close()
			return err
		}
		assignments = append(assignments, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range assignments {
		missing, err := pendingProjectBotGoal(ctx, tx, a)
		if err != nil {
			return err
		}
		if missing != "" {
			if _, err := tx.ExecContext(ctx, `update project_bot_assignments set pending_goal_version=result_version where id=?`, a.ID); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Evidence must come from the current combined tree and completed reviewer batches.
type projectBotGoalItem struct {
	TaskID      string   `json:"taskId"`
	Instruction string   `json:"instruction"`
	Proofs      []string `json:"checkIds"`
	Finding     string   `json:"finding,omitempty"`
	version     int64
}

func (a projectBotAssignment) requiresGoalReview() bool {
	return a.Code && a.Result > 0 && a.goalReviewVersion == a.Result
}

func loadProjectBotGoals(ctx context.Context, q projectBotQueryer, a projectBotAssignment) ([]projectBotGoalItem, error) {
	if !a.requiresGoalReview() {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `with current as (
        select c.id,c.generation,k.batch_id,k.steps,c.task_id
        from project_bot_adoptions p join project_bot_candidates c on c.id=p.candidate_id
        join project_bot_checks k on k.id=p.check_id and k.candidate_id=c.id and k.generation=c.generation
        where p.assignment_id=? and p.version=? and c.parent=?-1 and c.requirements=?
        and k.reviewer=1 and k.state='passed' and k.step=0 and k.steps>0
        and k.steps=(select count(distinct x.step) from project_bot_checks x where x.candidate_id=c.id and x.generation=c.generation
            and x.batch_id=k.batch_id and x.reviewer=1 and x.state='passed' and x.steps=k.steps and x.step>=0 and x.step<k.steps)
    ), proofs as (
        select k.id,k.command,k.output,k.node_stdout_checked,coalesce(k.inherited,k.step<>0 and exists (
          select 1 from project_bot_adoptions old join project_bot_checks first on first.id=old.check_id
          join project_bot_checks d on d.candidate_id=old.candidate_id and d.generation=first.generation and d.batch_id=first.batch_id
          where old.assignment_id=? and old.version<? and d.reviewer=1 and d.state='passed' and `+projectBotSameCheckCommand("d.command", "k.command")+`
        )) as inherited
        from current v join project_bot_checks k on k.candidate_id=v.id and k.batch_id=v.batch_id
        and k.reviewer=1 and k.generation=v.generation and k.state='passed'
    )
    select t.id,t.instruction,t.task_revision,coalesce(r.explanation,''),coalesce(r.check_id,''),coalesce((
        select json_group_array(distinct json_object('id',p.id,'command',p.command,'output',p.output,'stdoutChecked',p.node_stdout_checked))
        from (
        select id,command,output,node_stdout_checked from proofs p
        where (t.id=(select task_id from current) and p.inherited=0
           and (select id from current)=(select latest.id from project_bot_candidates latest where latest.task_id=t.id order by latest.rowid desc limit 1)) or exists (
           select 1 from project_bot_adoptions old join project_bot_candidates c on c.id=old.candidate_id
           join project_bot_checks k on k.id=old.check_id
           join project_bot_checks d on d.candidate_id=c.id and d.generation=k.generation and d.reviewer=1 and d.state='passed'
           and coalesce(d.inherited,0)=0
           where t.id<>(select task_id from current) and old.assignment_id=t.assignment_id and c.task_id=t.id
           and c.id=(select latest.id from project_bot_candidates latest where latest.task_id=t.id order by latest.rowid desc limit 1)
           and old.version=(select max(past.version) from project_bot_adoptions past
             join project_bot_candidates draft on draft.id=past.candidate_id where past.assignment_id=t.assignment_id and draft.task_id=t.id)
           and `+projectBotSameCheckCommand("d.command", "p.command")+`
           and d.rowid<=(select max(last.rowid) from project_bot_checks last where last.candidate_id=c.id and last.batch_id=k.batch_id)
        ) or exists (
           select 1 from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id
           where c.task_id=t.id and k.result_version<? and k.result_task_revision=t.task_revision
           and `+projectBotSameCheckCommand("k.command", "p.command")+` and k.reviewer=1 and k.state='passed' and `+projectBotResultCheckComplete+`
        )
        union all
        select k.id,k.command,k.output,k.node_stdout_checked
        from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id
        where c.task_id=t.id and k.result_version=? and k.result_requirements=? and k.result_task_revision=t.task_revision
        and k.reviewer=1 and k.state='passed' and `+projectBotResultCheckComplete+`
        ) p), '[]'), exists(
        select 1 from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id
        where c.task_id=t.id and k.result_version=? and k.result_requirements=? and k.result_task_revision=t.task_revision
        and `+projectBotOpenResultFailure+`)
    from project_bot_tasks t left join project_bot_goal_reviews r on r.assignment_id=t.assignment_id and r.task_id=t.id
    and r.result_version=? and r.requirements=? and r.task_revision=t.task_revision and r.instruction=t.instruction
    where t.assignment_id=? and t.kind='code' and t.state='done' order by t.rowid`, a.ID, a.Result, a.Result, a.requirements, a.ID, a.Result,
		a.Result, a.Result, a.requirements, a.Result, a.requirements, a.Result, a.requirements, a.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []projectBotGoalItem
	for rows.Next() {
		var item projectBotGoalItem
		var signedCheck, checks string
		var failed bool
		if err := rows.Scan(&item.TaskID, &item.Instruction, &item.version, &item.Finding, &signedCheck, &checks, &failed); err != nil {
			return nil, err
		}
		var evidence []struct {
			ID            string `json:"id"`
			Command       string `json:"command"`
			Output        string `json:"output"`
			StdoutChecked int    `json:"stdoutChecked"`
		}
		if err := json.Unmarshal([]byte(checks), &evidence); err != nil {
			return nil, err
		}
		item.Proofs = []string{}
		for _, proof := range evidence {
			var command projectBotCheckCommand
			if json.Unmarshal([]byte(proof.Command), &command) == nil && projectBotCheckEvidence(command, proof.Output, proof.StdoutChecked != 0) {
				item.Proofs = append(item.Proofs, proof.ID)
			}
		}
		if failed || !slices.Contains(item.Proofs, signedCheck) {
			item.Finding = ""
		}
		if failed {
			item.Proofs = []string{}
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

const projectBotResultCheckComplete = `k.steps=(select count(distinct s.step) from project_bot_checks s
where s.candidate_id=k.candidate_id and s.generation=k.generation and s.batch_id=k.batch_id
and s.reviewer=1 and s.state='passed' and s.steps=k.steps and s.step>=0 and s.step<k.steps)`

func (b *projectBotBridge) loadProjectBotResultCheck(ctx context.Context, candidate projectBotCandidate, revision int64, command string) (id, state, output string, stdoutChecked bool, err error) {
	a := b.turn.Assignment
	err = b.server.db.QueryRowContext(ctx, `with requested(command) as (values (?))
select k.id,k.state,k.output,k.node_stdout_checked from project_bot_checks k cross join requested
where k.candidate_id=? and k.generation=? and k.reviewer=1 and k.result_version=? and k.result_requirements=? and k.result_task_revision=?
and `+projectBotSameCheckCommand("k.command", "requested.command")+`
and (case when k.state='passed' then `+projectBotResultCheckComplete+` else k.rowid>? end)
and not exists(select 1 from project_bot_checks later where later.candidate_id=k.candidate_id and later.generation=k.generation and later.reviewer=1
and later.result_version=k.result_version and later.result_requirements=k.result_requirements and later.result_task_revision=k.result_task_revision
and `+projectBotSameCheckCommand("later.command", "k.command")+` and later.rowid>k.rowid) order by k.rowid desc limit 1`,
		command, candidate.ID, candidate.Generation, a.Result, a.requirements, revision, b.turn.GoalCheckAfter).Scan(&id, &state, &output, &stdoutChecked)
	return id, state, output, stdoutChecked, err
}

// Verification runs against the pinned combined version. The candidate is
// only a reference to the task for check history and process recovery.
func (b *projectBotBridge) verifyProjectBotResult(ctx context.Context, task string, command projectBotCheckCommand) (string, error) {
	b.codeMu.Lock()
	defer b.codeMu.Unlock()
	if !b.turn.GoalReview {
		return "", errBotConflict
	}
	if err := validateProjectBotCheck(command); err != nil {
		return "", err
	}
	command = command.normalized()
	a := b.turn.Assignment
	candidate, err := loadProjectBotCandidate(ctx, b.server.db, a.ID, task)
	if err != nil {
		return "", errBotConflict
	}
	var revision int64
	var stored, instruction string
	if err := b.server.db.QueryRowContext(ctx, `select task_revision,cargo_test,instruction from project_bot_tasks
where id=? and assignment_id=? and kind='code' and state='done'`, task, a.ID).Scan(&revision, &stored, &instruction); err != nil {
		return "", errBotConflict
	}
	required, err := projectBotCargoRequirement(stored, instruction)
	if err != nil {
		return "", err
	}
	if required != "" {
		var args []string
		if err := json.Unmarshal([]byte(required), &args); err != nil {
			return "", err
		}
		if command.Program != "cargo" || command.Directory != "" || !slices.Equal(args, command.Args) {
			raw, _ := json.Marshal(projectBotCheckCommand{Program: "cargo", Args: args})
			_, state, _, _, err := b.loadProjectBotResultCheck(ctx, candidate, revision, string(raw))
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			if state != "passed" {
				return "", fmt.Errorf("请先在组合成果通过任务要求的 cargo %s", strings.Join(args, " "))
			}
		}
	}
	raw, _ := json.Marshal(command)
	existing, state, output, stdoutChecked, err := b.loadProjectBotResultCheck(ctx, candidate, revision, string(raw))
	if err == nil && (state != "passed" || projectBotCheckEvidence(command, output, stdoutChecked)) {
		var captured bool
		if command.MediaPath != "" {
			if err := b.server.db.QueryRowContext(ctx, `select exists(select 1 from project_bot_check_media where check_id=? and path=?)`, existing, command.MediaPath).Scan(&captured); err != nil {
				return "", err
			}
		}
		if command.MediaPath == "" || captured {
			return fmt.Sprintf("第 %d 版已有检查回执 %s · %s\n%s", a.Result, existing, state, output), nil
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	files, err := projectBotOverlay(ctx, b.server.db, a.ID, a.Result, "")
	if err != nil {
		return "", err
	}
	original, err := b.protectedProjectBotResultChecks(ctx, a)
	if err != nil {
		return "", err
	}
	batch := uuid.NewString()
	steps := 1
	if len(original) != 0 {
		steps++
	}
	var outputs []string
	for step := range steps {
		if step == 1 {
			for key, file := range original {
				files[key] = file
			}
		}
		id := uuid.NewString()
		if err := b.recordProjectBotResultCheck(ctx, candidate, command, string(raw), revision, batch, id, step, steps); err != nil {
			return "", err
		}
		state, output, err := b.runRecordedProjectBotCheck(ctx, task, task, id, files, command, step, steps, step == 1)
		if err != nil {
			return "", err
		}
		outputs = append(outputs, fmt.Sprintf("第 %d 版 · %s · %s\n%s", a.Result, id, state, output))
		if state != "passed" {
			break
		}
	}
	return truncateBotRunes(strings.Join(outputs, "\n\n"), 11000), nil
}

func (b *projectBotBridge) recordProjectBotResultCheck(ctx context.Context, c projectBotCandidate, command projectBotCheckCommand, raw string, revision int64, batch, id string, step, steps int) error {
	tx, err := b.server.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	a, err := loadProjectBotAssignment(ctx, tx, b.turn.Assignment.ProjectID, b.turn.Assignment.ID)
	if err != nil || a.active != b.turn.ID || a.State != "open" || !a.requiresGoalReview() || a.Result != b.turn.Assignment.Result ||
		a.requirements != b.turn.Requirements || a.work || a.coord || a.peer != "" {
		return errors.Join(err, errBotConflict)
	}
	if pending, err := projectBotHasPendingInstructions(ctx, tx, a); err != nil || pending {
		return errors.Join(err, errProjectBotPendingChat)
	}
	result, err := tx.ExecContext(ctx, `insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,
durable,cleanup_pending,inherited,node_stdout_checked,result_version,result_requirements,result_task_revision)
select ?,?,?,?,1,'running',?,?,?,?,?,?,1,0,1,?,?,? where exists (
select 1 from project_bot_tasks t where t.id=? and t.assignment_id=? and t.state='done' and t.kind='code' and t.task_revision=? and `+projectBotDependenciesReady+`
) and not exists(select 1 from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id
where c.assignment_id=? and k.state in ('running','unknown'))`,
		id, c.ID, c.Generation, raw, batch, step, steps, supervisionJobPrefix+id, time.Now().UTC(), command.repeatAsRegression(),
		a.Result, a.requirements, revision, c.TaskID, a.ID, revision, a.ID)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.Join(err, errBotConflict)
	}
	return tx.Commit()
}

// A failed test run or an empty suite needs resolution. A command that was
// rejected before running a check must not prevent using a valid alternative.
const projectBotResultDiagnostic = `(case when instr(k.output,'` + projectBotPreservedCheckNote + `')=1
then substr(k.output,length('` + projectBotPreservedCheckNote + `')+1) else k.output end)`

var projectBotOpenResultFailure = `k.reviewer=1 and k.state='failed' and (
 ` + projectBotResultDiagnostic + ` like '` + projectBotCheckExitPrefix + `%' or
 ` + projectBotResultDiagnostic + ` like '` + projectBotNodeNoTests + `%' or
 ` + projectBotResultDiagnostic + ` like '` + projectBotNodeAllSkipped + `%' or
 ` + projectBotResultDiagnostic + ` like '` + projectBotCargoNoTestPassed + `%')
and not exists(select 1 from project_bot_checks later where later.candidate_id=k.candidate_id and later.result_version=k.result_version
and later.result_requirements=k.result_requirements and later.result_task_revision=k.result_task_revision
and ` + projectBotSameCheckCommand("later.command", "k.command") + `
and later.rowid>k.rowid and later.batch_id<>k.batch_id and later.reviewer=1 and later.state='passed'
and later.steps=(select count(distinct s.step) from project_bot_checks s where s.candidate_id=later.candidate_id
and s.generation=later.generation and s.batch_id=later.batch_id and s.reviewer=1 and s.state='passed' and s.steps=later.steps and s.step>=0 and s.step<later.steps))`

func projectBotHasNewResultFailure(ctx context.Context, tx *sql.Tx, a projectBotAssignment, checkAfter int64) (bool, error) {
	// Give the coordinator a follow-up for a new failing check that actually
	// ran. Retrying the same command on the unchanged result adds no evidence.
	var found bool
	err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_checks k
 join project_bot_candidates c on c.id=k.candidate_id join project_bot_tasks t on t.id=c.task_id
 where c.assignment_id=? and t.state='done' and k.result_version=? and k.result_requirements=?
 and k.result_task_revision=t.task_revision and k.rowid>?
 and `+projectBotResultDiagnostic+` like '`+projectBotCheckExitPrefix+`%' and `+projectBotOpenResultFailure+`
 and not exists(select 1 from project_bot_checks prior join project_bot_candidates old on old.id=prior.candidate_id
   where old.task_id=c.task_id and prior.result_version=k.result_version and prior.result_requirements=k.result_requirements
   and prior.reviewer=1 and prior.state='failed' and prior.rowid<=?
   and `+projectBotSameCheckCommand("prior.command", "k.command")+`))`,
		a.ID, a.Result, a.requirements, checkAfter, checkAfter).Scan(&found)
	return found, err
}

func projectBotResultFailure(ctx context.Context, q sqlQueryer, a projectBotAssignment, task string) (string, bool, error) {
	var command string
	var retried bool
	err := q.QueryRowContext(ctx, `select k.command,exists(select 1 from project_bot_checks prior
join project_bot_candidates old on old.id=prior.candidate_id
where old.task_id=t.id and prior.result_version=k.result_version and prior.result_requirements=k.result_requirements
and prior.result_task_revision<k.result_task_revision and `+projectBotSameCheckCommand("prior.command", "k.command")+` and prior.state='failed')
from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id join project_bot_tasks t on t.id=c.task_id
where t.id=? and t.assignment_id=? and k.result_version=? and k.result_requirements=? and k.result_task_revision=t.task_revision
and `+projectBotOpenResultFailure+` order by k.rowid desc limit 1`, task, a.ID, a.Result, a.requirements).Scan(&command, &retried)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return command, retried, err
}

func requireProjectBotResultFailure(ctx context.Context, tx *sql.Tx, a projectBotAssignment, task string) error {
	command, retried, err := projectBotResultFailure(ctx, tx, a, task)
	if err != nil {
		return err
	}
	if command == "" {
		return errors.New("请先用 verify_result 确认组合成果存在缺陷")
	}
	if retried {
		return errors.New("成果没有变化，同一检查已在返工前后失败。请验证不同的原因，或说明需要用户补充什么")
	}
	return nil
}

func projectBotGoalReady(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var ready bool
	err := tx.QueryRowContext(ctx, `select not exists(select 1 from project_bot_tasks where assignment_id=? and state not in ('done','cancelled'))
    and not exists(select 1 from project_bot_questions where assignment_id=? and closed=0)
    and exists(select 1 from project_bot_tasks where assignment_id=? and kind='code' and state='done')
    and not exists(select 1 from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id
        where c.assignment_id=? and k.result_version is not null and k.state in ('running','unknown'))`, id, id, id, id).Scan(&ready)
	return ready, err
}

func confirmProjectBotGoal(ctx context.Context, tx *sql.Tx, a projectBotAssignment, task, turn, description string) (string, error) {
	ready, err := projectBotGoalReady(ctx, tx, a.ID)
	if err != nil {
		return "", err
	}
	if !ready {
		return "", errors.New("仍有任务或用户问题未解决，当前不能交付")
	}
	acceptance, err := loadProjectBotAcceptance(ctx, tx, a)
	if err != nil {
		return "", err
	}
	if _, missing := acceptance.progress(); missing != "" {
		return "", fmt.Errorf("验收清单仍有未通过的检查：%s。请在组合成果运行该项约定的命令", missing)
	}
	goals, err := loadProjectBotGoals(ctx, tx, a)
	if err != nil {
		return "", err
	}
	for _, item := range goals {
		if item.TaskID != task {
			continue
		}
		if command, _, err := projectBotResultFailure(ctx, tx, a, task); err != nil || command != "" {
			return "", errors.Join(err, errors.New("该项仍有失败的组合检查，请先处理失败"))
		}
		if len(item.Proofs) == 0 {
			return "", errors.New("组合版本没有该项的独立证据。请用 verify_result 在当前成果直接执行检查")
		}
		if item.Finding != "" {
			return "本项已有验收记录", nil
		}
		_, err = tx.ExecContext(ctx, `insert into project_bot_goal_reviews(assignment_id,result_version,requirements,task_id,task_revision,instruction,check_id,explanation,turn_id,created_at)
        values(?,?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP)
        on conflict(assignment_id,result_version,requirements,task_id,task_revision) do update
        set instruction=excluded.instruction,check_id=excluded.check_id,explanation=excluded.explanation,
        turn_id=excluded.turn_id,created_at=excluded.created_at`, a.ID, a.Result, a.requirements, item.TaskID, item.version, item.Instruction, item.Proofs[0], description, turn)
		if err != nil {
			return "", err
		}
		message := fmt.Sprintf("第 %d 版验收：%s", a.Result, description)
		return message, appendProjectBotEvent(ctx, tx, a.ID, "status", message, task)
	}
	return "", errBotConflict
}

func projectBotDeliveryReady(ctx context.Context, tx *sql.Tx, a projectBotAssignment) (bool, error) {
	goals, err := loadProjectBotGoals(ctx, tx, a)
	if err != nil {
		return false, err
	}
	return projectBotDeliveryReadyForGoals(ctx, tx, a, goals, nil)
}

func projectBotDeliveryReadyForGoals(ctx context.Context, tx *sql.Tx, a projectBotAssignment, goals []projectBotGoalItem, acceptance *projectBotAcceptance) (bool, error) {
	if !a.requiresGoalReview() {
		return true, nil
	}
	ready, err := projectBotGoalReady(ctx, tx, a.ID)
	if err != nil || !ready {
		return false, err
	}
	if len(goals) == 0 || slices.ContainsFunc(goals, func(item projectBotGoalItem) bool { return item.Finding == "" }) {
		return false, nil
	}
	if acceptance == nil {
		acceptance, err = loadProjectBotAcceptance(ctx, tx, a)
		if err != nil {
			return false, err
		}
	}
	_, missing := acceptance.progress()
	return missing == "", nil
}

func pendingProjectBotGoal(ctx context.Context, tx *sql.Tx, a projectBotAssignment) (string, error) {
	items, err := loadProjectBotGoals(ctx, tx, a)
	if err != nil {
		return "", err
	}
	for _, item := range items {
		if item.Finding == "" {
			var title string
			if err := tx.QueryRowContext(ctx, "select title from project_bot_tasks where id=? and assignment_id=?", item.TaskID, a.ID).Scan(&title); err != nil {
				return "", err
			}
			return truncateBotRunes(title, 120), nil
		}
	}
	acceptance, err := loadProjectBotAcceptance(ctx, tx, a)
	_, missing := acceptance.progress()
	return missing, err
}

func projectBotGoalProgress(goals []projectBotGoalItem) (proofs, confirmed int) {
	for _, goal := range goals {
		if len(goal.Proofs) > 0 {
			proofs++
		}
		if goal.Finding != "" {
			confirmed++
		}
	}
	return proofs, confirmed
}

func askProjectBotFinalQuestion(ctx context.Context, tx *sql.Tx, a projectBotAssignment, goals []projectBotGoalItem, missingAcceptance string) error {
	if missingAcceptance != "" {
		question := fmt.Sprintf("第 %d 版已保留。验收项「%s」尚未通过。请补充预期结果、验收步骤或可用的验证环境。", a.Result, truncateBotRunes(missingAcceptance, 120))
		if _, err := tx.ExecContext(ctx, "insert into project_bot_questions(id,assignment_id,task_id,text) values(?,?,'',?)", uuid.NewString(), a.ID, question); err != nil {
			return err
		}
		return appendProjectBotEvent(ctx, tx, a.ID, "question", question, "")
	}
	for _, goal := range goals {
		if goal.Finding != "" {
			continue
		}
		var title, receipt string
		if err := tx.QueryRowContext(ctx, `select t.title,coalesce((
select k.output from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id
where c.task_id=t.id and k.result_version=? and k.result_requirements=? and k.result_task_revision=t.task_revision
and k.state in ('blocked','failed') order by k.rowid desc limit 1),'')
from project_bot_tasks t where t.id=? and t.assignment_id=?`, a.Result, a.requirements, goal.TaskID, a.ID).Scan(&title, &receipt); err != nil {
			return err
		}
		question := fmt.Sprintf("第 %d 版已保留。「%s」仍缺少可签收的验收结论。", a.Result, truncateBotRunes(title, 120))
		if receipt != "" {
			question += "\n最近一次检查：" + truncateBotRunes(receipt, 500)
		}
		question += "\n请补充预期结果、复现步骤或可用的验证环境，我会接着核对。"
		if _, err := tx.ExecContext(ctx, "insert into project_bot_questions(id,assignment_id,task_id,text) values(?,?,'',?)", uuid.NewString(), a.ID, question); err != nil {
			return err
		}
		return appendProjectBotEvent(ctx, tx, a.ID, "question", question, "")
	}
	return nil
}

// Recompute the inherited obligations inside the adoption transaction. A
// bridge crash or stale tool response cannot replace the last combined run.
func verifyProjectBotCombinedBatch(ctx context.Context, tx *sql.Tx, a projectBotAssignment, taskID, checkID string) error {
	prior, err := projectBotPriorChecks(ctx, tx, a.ID, taskID, nil)
	if err != nil {
		return err
	}
	if len(prior) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `select k.command from project_bot_checks k join project_bot_checks chosen
     on k.candidate_id=chosen.candidate_id and k.generation=chosen.generation and k.batch_id=chosen.batch_id
     where chosen.id=? and k.reviewer=1 and k.state='passed' and k.steps=chosen.steps and k.step>=0 and k.step<chosen.steps`, checkID)
	if err != nil {
		return err
	}
	defer rows.Close()
	present := make(map[string]bool)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		var command projectBotCheckCommand
		if err := json.Unmarshal([]byte(raw), &command); err != nil {
			return err
		}
		present[command.key()] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range prior {
		if !present[item.key()] {
			return errors.New("当前批次缺少已采纳任务的组合回归，请在最新草稿重新执行独立验证")
		}
	}
	return nil
}
