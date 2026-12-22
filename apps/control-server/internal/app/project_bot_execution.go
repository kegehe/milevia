package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"runtime"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	projectBotTurnLimit        = 32
	projectBotTurnTimeout      = 4 * time.Minute
	projectBotCargoTurnTimeout = 12 * time.Minute
)

type projectBotRuntime struct {
	wake         chan struct{}
	done         chan struct{}
	mu           sync.Mutex
	work, chat   projectBotRunningTurn
	activity     projectBotLiveActivity
	chatActivity projectBotLiveActivity
}

type projectBotRunningTurn struct {
	id, assignment, taskID string
	cancel                 context.CancelFunc
}

// The caller holds mu so a stop cannot race the process resume handshake.
func (b *projectBotRuntime) cancelAssignment(id string) {
	for _, running := range [...]projectBotRunningTurn{b.work, b.chat} {
		if running.assignment == id && running.cancel != nil {
			running.cancel()
		}
	}
}

func (b *projectBotRuntime) cancelWork(id, taskID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.work.assignment == id && (taskID == "" || b.work.taskID == taskID) && b.work.cancel != nil {
		b.work.cancel()
	}
}

type projectBotTurn struct {
	ID               string
	TaskID           string
	Container        string
	AllowWork        bool
	CodeTask         bool
	CargoChecks      int
	Epoch            int64
	Requirements     int64
	TaskRevision     int64
	ChatThrough      int64
	ChatIngress      int64
	ReviewCheckAfter *int64
	ReviewState      string
	Assignment       projectBotAssignment
}

func (t projectBotTurn) chat() bool { return t.ChatThrough != 0 }

func (t projectBotTurn) timeout() time.Duration {
	if t.CargoChecks > 0 {
		return projectBotCargoTurnTimeout + time.Duration(t.CargoChecks-1)*projectBotCargoCheckTimeout
	}
	return projectBotTurnTimeout
}

func (t projectBotTurn) activeColumn() string {
	if t.chat() {
		return "chat_active"
	}
	return "active"
}

func (t projectBotTurn) activeID(a projectBotAssignment) string {
	if t.chat() {
		return a.chatActive
	}
	return a.active
}

func (s *Server) startProjectBot() {
	if s.config.DisableProjectBotWorker || runtime.GOOS != "windows" {
		return
	}
	b := &projectBotRuntime{wake: make(chan struct{}, 1), done: make(chan struct{})}
	s.projectBot = b
	go s.runProjectBot(b, s.executeProjectBotTurn)
}

func (s *Server) runProjectBot(b *projectBotRuntime, execute func(context.Context, projectBotTurn) (string, bool, error)) {
	defer close(b.done)
	var running sync.WaitGroup
	defer running.Wait()
	s.recoverProjectBot(s.runtimeCtx)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for s.runtimeCtx.Err() == nil {
		turn, err := s.claimProjectBotTurn(s.runtimeCtx)
		if err == nil && turn.ID != "" {
			ctx, cancel := context.WithTimeout(s.runtimeCtx, turn.timeout())
			slot := &b.work
			if turn.chat() {
				slot = &b.chat
			}
			b.mu.Lock()
			*slot = projectBotRunningTurn{id: turn.ID, assignment: turn.Assignment.ID, taskID: turn.TaskID, cancel: cancel}
			b.mu.Unlock()
			running.Go(func() {
				waitHeartbeat := s.monitorProjectBotTurn(ctx, turn)
				result, quiet, err := execute(ctx, turn)
				cancel()
				waitHeartbeat()
				finishCtx, finishCancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer finishCancel()
				if finishErr := s.finishProjectBotTurn(finishCtx, turn, result, quiet, err); finishErr != nil {
					log.Printf("[project bot] persist turn outcome: %v", finishErr)
				}
				b.mu.Lock()
				*slot = projectBotRunningTurn{}
				b.mu.Unlock()
				s.wakeProjectBot()
				s.broadcastStateEvent(stEvProjectBot, turn.Assignment.ProjectID)
			})
			continue
		}
		if err != nil && s.runtimeCtx.Err() == nil {
			log.Printf("[project bot] claim turn: %v", err)
		}
		select {
		case <-s.runtimeCtx.Done():
		case <-b.wake:
		case <-ticker.C:
			s.recoverProjectBot(s.runtimeCtx)
		}
	}
}

func (s *Server) wakeProjectBot() {
	if b := s.projectBot; b != nil {
		select {
		case b.wake <- struct{}{}:
		default:
		}
	}
}

func (s *Server) claimProjectBotTurn(ctx context.Context) (projectBotTurn, error) {
	var turn projectBotTurn
	chatAvailable, workAvailable := true, true
	if b := s.projectBot; b != nil {
		b.mu.Lock()
		chatAvailable, workAvailable = b.chat.id == "", b.work.id == ""
		b.mu.Unlock()
	}
	if !chatAvailable && !workAvailable {
		return turn, nil
	}
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return turn, err
	}
	defer tx.Rollback()
	a, err := scanProjectBotAssignment(tx.QueryRowContext(ctx, `with candidates as (
 select a.*,exists(select 1 from project_bot_events e where e.assignment_id=a.id and e.kind='chat' and e.id>a.chat_cursor) as has_chat
 from project_bot_assignments a where chat_active='' and chat_needs_retry=0
 and exists(select 1 from project_bot_settings p where p.project_id=a.project_id and p.enabled=1)
)
select `+projectBotAssignmentFields+` from candidates a
where (? and has_chat and a.state in ('open','paused','stopped'))
or (? and not has_chat and a.active='' and a.state='open'
and not exists(select 1 from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id where c.assignment_id=a.id and k.state in ('running','unknown'))
and (a.coord=1 or exists(select 1 from project_bot_tasks t where t.assignment_id=a.id and t.state in ('review','queued') and `+projectBotDependenciesReady+`)))
order by has_chat desc,a.updated_at,a.id limit 1`, chatAvailable, workAvailable))
	if errors.Is(err, sql.ErrNoRows) {
		return turn, nil
	}
	if err != nil {
		return turn, err
	}
	var chatThrough int64
	if err := tx.QueryRowContext(ctx, `select coalesce(max(id),0) from (select id from project_bot_events where assignment_id=? and kind='chat' and id>? order by id limit 8)`, a.ID, a.chatCursor).Scan(&chatThrough); err != nil {
		return turn, err
	}
	if chatThrough == 0 && a.turns >= projectBotTurnLimit {
		if _, err := tx.ExecContext(ctx, `update project_bot_assignments set state='paused' where id=?`, a.ID); err != nil {
			return turn, err
		}
		if err := appendProjectBotEvent(ctx, tx, a.ID, "status", "已达到本次运行的回合上限。你可以在这里告诉我继续。", ""); err != nil {
			return turn, err
		}
		if err := touchProjectBot(ctx, tx, a.ID); err != nil {
			return turn, err
		}
		if err := tx.Commit(); err != nil {
			return turn, err
		}
		s.broadcastStateEvent(stEvProjectBot, a.ProjectID)
		s.wakeProjectBot()
		return turn, nil
	}
	turn = projectBotTurn{ID: uuid.NewString(), Assignment: a, Epoch: a.Version, AllowWork: a.work, Requirements: a.requirements}
	turn.Container = supervisionJobPrefix + turn.ID
	turn.ChatThrough = chatThrough
	if chatThrough != 0 {
		turn.AllowWork = false
		if err := tx.QueryRowContext(ctx, `select coalesce(max(id),0) from project_bot_events where assignment_id=? and kind='chat'`, a.ID).Scan(&turn.ChatIngress); err != nil {
			return projectBotTurn{}, err
		}
	}
	var review bool
	if chatThrough == 0 && !a.coord {
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_tasks t where t.assignment_id=? and t.state='review' and `+projectBotDependenciesReady+`)`, a.ID).Scan(&review); err != nil {
			return projectBotTurn{}, err
		}
		turn.AllowWork = turn.AllowWork || review
		if review {
			var latestCheck int64
			if err := tx.QueryRowContext(ctx, `select coalesce(max(rowid),0) from project_bot_checks`).Scan(&latestCheck); err != nil {
				return projectBotTurn{}, err
			}
			turn.ReviewCheckAfter = &latestCheck
			turn.ReviewState, err = loadProjectBotReviewState(ctx, tx, a.ID)
			if err != nil {
				return projectBotTurn{}, err
			}
		}
	}
	if chatThrough == 0 && !a.coord && !review {
		var kind string
		err = tx.QueryRowContext(ctx, `select t.id,t.kind,t.task_revision from project_bot_tasks t where t.assignment_id=? and t.state='queued' and `+projectBotDependenciesReady+` order by priority desc,t.rowid limit 1`, a.ID).Scan(&turn.TaskID, &kind, &turn.TaskRevision)
		if err != nil {
			return projectBotTurn{}, err
		}
		if _, err := tx.ExecContext(ctx, `update project_bot_tasks set state='running',attempts=attempts+1,report='' where id=?`, turn.TaskID); err != nil {
			return projectBotTurn{}, err
		}
		if err := syncProjectBotBoardTasks(ctx, tx, a.ID); err != nil {
			return projectBotTurn{}, err
		}
		if kind == "code" {
			turn.CodeTask = true
			if _, err := prepareProjectBotCandidate(ctx, tx, a, turn.TaskID); err != nil {
				return projectBotTurn{}, err
			}
		}
	}
	if chatThrough == 0 && a.Code {
		turn.CargoChecks, err = projectBotWorkCargoChecks(ctx, tx, a.ID, turn.TaskID)
		if err != nil {
			return projectBotTurn{}, err
		}
	}
	claim := `update project_bot_assignments set coord=0,work=0,active=?,turns=turns+1,version=version+1,updated_at=? where id=?`
	if turn.chat() {
		claim = `update project_bot_assignments set chat_active=?,version=version+1,updated_at=? where id=?`
	}
	if _, err := tx.ExecContext(ctx, claim, turn.ID, time.Now().UTC(), a.ID); err != nil {
		return projectBotTurn{}, err
	}
	if _, err := tx.ExecContext(ctx, `insert into project_bot_turns(id,assignment_id,task_id,epoch,allow_work,container,state,created_at,requirements,chat_through,task_revision) values(?,?,?,?,?,?,'starting',?,?,?,?)`,
		turn.ID, a.ID, turn.TaskID, turn.Epoch, turn.AllowWork, turn.Container, time.Now().UTC(), turn.Requirements, turn.ChatThrough, turn.TaskRevision); err != nil {
		return projectBotTurn{}, err
	}
	return turn, tx.Commit()
}

func projectBotWorkCargoChecks(ctx context.Context, tx *sql.Tx, assignmentID, taskID string) (int, error) {
	rows, err := tx.QueryContext(ctx, `select t.id,t.cargo_test,t.instruction from project_bot_tasks t
where t.assignment_id=? and t.kind='code' and (t.id=? or (?='' and t.state='review' and `+projectBotDependenciesReady+`))`, assignmentID, taskID, taskID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var reviews []string
	var required []string
	for rows.Next() {
		var id, stored, instruction string
		if err := rows.Scan(&id, &stored, &instruction); err != nil {
			return 0, err
		}
		if requirement, _ := projectBotCargoRequirement(stored, instruction); requirement != "" {
			required = append(required, requirement)
		}
		reviews = append(reviews, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if taskID != "" || len(reviews) == 0 {
		return len(required), nil
	}
	rows.Close()
	var excludedTask string
	if len(reviews) == 1 {
		excludedTask = reviews[0]
	}
	checks, err := projectBotPriorChecks(ctx, tx, assignmentID, excludedTask, nil)
	if err != nil {
		return 0, err
	}
	count := 0
	inherited := make(map[string]bool)
	for _, check := range checks {
		if check.Program == "cargo" {
			count++
			if check.Directory == "" || check.Directory == "." {
				raw, _ := json.Marshal(check.Args)
				inherited[string(raw)] = true
			}
		}
	}
	// Each review batch adds at most one required Cargo command to the
	// inherited checks. The same requirement can also satisfy both roles.
	for _, requirement := range required {
		if !inherited[requirement] {
			return count + 1, nil
		}
	}
	return count, nil
}

func (s *Server) registerProjectBotProcess(ctx context.Context, turn projectBotTurn, identity supervisionProcessIdentity, resume func() error) error {
	if identity.Container != turn.Container || identity.PID == 0 || identity.Birth == "" {
		return errBotConflict
	}
	// First persist the identity even when a racing pause will deny launch.
	result, err := s.db.ExecContext(ctx, `update project_bot_turns set pid=?,birth=? where id=? and epoch=? and state='starting'`, identity.PID, identity.Birth, turn.ID, turn.Epoch)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.Join(err, errBotConflict)
	}
	guard, ok := s.projectBot, s.projectBot != nil
	if ok {
		guard.mu.Lock()
		defer guard.mu.Unlock()
	}
	result, err = s.db.ExecContext(ctx, `update project_bot_turns set state='running' where id=? and state='starting'
and exists(select 1 from project_bot_assignments a join project_bot_settings p on p.project_id=a.project_id
where a.id=? and ((? and a.chat_active=? and a.state in ('open','paused','stopped')) or (not ? and a.active=? and a.state='open')) and p.enabled=1
and (?='' or exists(select 1 from project_bot_tasks t where t.id=? and t.assignment_id=a.id and t.state='running' and t.task_revision=? and `+projectBotDependenciesReady+`)))`,
		turn.ID, turn.Assignment.ID, turn.chat(), turn.ID, turn.chat(), turn.ID, turn.TaskID, turn.TaskID, turn.TaskRevision)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.Join(err, errBotConflict)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return resume()
}

func (s *Server) finishProjectBotTurn(ctx context.Context, turn projectBotTurn, output string, quiet bool, runErr error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	a, err := loadProjectBotAssignment(ctx, tx, turn.Assignment.ProjectID, turn.Assignment.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || turn.activeID(a) != turn.ID {
		return err
	}
	if quiet && !turn.chat() {
		checkInProgress, err := projectBotHasUnconfirmedChecks(ctx, tx, a.ID)
		if err != nil {
			return err
		}
		quiet = !checkInProgress
	}
	status := "finished"
	if !quiet {
		var previous string
		if err := tx.QueryRowContext(ctx, `select state from project_bot_turns where id=?`, turn.ID).Scan(&previous); err != nil {
			return err
		}
		if previous == "unknown" {
			return tx.Commit()
		}
		status = "unknown"
	} else if runErr != nil {
		status = "interrupted"
	}
	activityJSON := ""
	activity, hasActivity := s.projectBotActivitySnapshot(turn.ID, turn.chat())
	failed := runErr != nil && !errors.Is(runErr, errBotConflict) && !errors.Is(runErr, context.Canceled)
	if hasActivity || failed {
		activity.TurnID = turn.ID
		activity.Failed = failed
		raw, _ := json.Marshal(activity)
		activityJSON = string(raw)
	}
	// A later exit confirmation can complete the same turn. Keep the activity
	// and failure captured when the worker first recorded its outcome.
	result, err := tx.ExecContext(ctx, `update project_bot_turns set state=?,ended_at=?,activity_json=case when activity_json='' then ? else activity_json end where id=? and epoch=?`,
		status, time.Now().UTC(), activityJSON, turn.ID, turn.Epoch)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.Join(err, errBotConflict)
	}
	if turn.chat() {
		return finishProjectBotChat(ctx, tx, a, turn, output, quiet, failed, runErr)
	}
	stopRequested := a.State == "stopping" || a.State == "stop_uncertain"
	if !quiet {
		state := "uncertain"
		if stopRequested {
			state = "stop_uncertain"
		}
		if _, err := tx.ExecContext(ctx, `update project_bot_assignments set state=?,paused_by_settings=0 where id=?`, state, a.ID); err != nil {
			return err
		}
		if err := appendProjectBotEvent(ctx, tx, a.ID, "status", "尚未确认 Agent 进程退出，已保留运行记录。", turn.TaskID); err != nil {
			return err
		}
		if err := touchProjectBot(ctx, tx, a.ID); err != nil {
			return err
		}
		return tx.Commit()
	}
	state := a.State
	coord, work := a.coord, a.work
	if state == "uncertain" {
		state, coord, work = "paused", true, work || turn.AllowWork
		if err := appendProjectBotEvent(ctx, tx, a.ID, "status", "已确认 Agent 退出，可以继续委托。", turn.TaskID); err != nil {
			return err
		}
	}
	if stopRequested && a.chatActive == "" {
		state = "stopped"
	}
	autoContinue := false
	if turn.TaskID != "" && !stopRequested && a.State == "open" && a.requirements == turn.Requirements &&
		(errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, errProjectBotServiceBusy)) {
		result, err := tx.ExecContext(ctx, `update project_bot_tasks set auto_retry_revision=task_revision where id=? and assignment_id=? and state='running' and task_revision=? and auto_retry_revision<>task_revision`, turn.TaskID, a.ID, turn.TaskRevision)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		autoContinue = count == 1
	}
	if runErr != nil && (a.State == "open" || a.State == "paused") && turn.TaskID == "" && turn.ChatThrough == 0 {
		if a.State == "open" && !errors.Is(runErr, errBotConflict) && !errors.Is(runErr, context.Canceled) {
			state = "paused"
		}
		coord, work = true, work || turn.AllowWork
	}
	if turn.TaskID != "" {
		if !autoContinue && (a.State == "open" || a.State == "paused") {
			coord, work = true, true
		}
		next := "blocked"
		if autoContinue {
			next = "queued"
		}
		if stopRequested || state == "stopped" {
			next = "cancelled"
		}
		if state == "paused" {
			next = "queued"
		}
		if (errors.Is(runErr, context.Canceled) || turn.CodeTask && a.requirements != turn.Requirements) && a.State == "open" {
			next = "queued"
		}
		settled := "done"
		if turn.CodeTask {
			settled = "review"
		}
		if _, err := tx.ExecContext(ctx, `update project_bot_tasks as t set state=case
when state='cancelling' or ? then 'cancelled'
when state='pausing' then 'paused_queued'
when task_revision<>? or not (`+projectBotDependenciesReady+`) then 'queued'
when state='reported' and ? then ? else ? end
where id=? and state in ('running','reported','pausing','cancelling')`, stopRequested || state == "stopped", turn.TaskRevision,
			runErr == nil && !a.work && (!turn.CodeTask || a.requirements == turn.Requirements), settled, next, turn.TaskID); err != nil {
			return err
		}
		if !stopRequested {
			var taskState string
			if err := tx.QueryRowContext(ctx, `select state from project_bot_tasks where id=?`, turn.TaskID).Scan(&taskState); err != nil {
				return err
			}
			message := ""
			switch taskState {
			case "paused_queued":
				message = "已确认 Agent 退出，任务已暂停，草稿已保留。"
			case "cancelled":
				message = "已确认 Agent 退出，任务已停止，草稿已保留。"
			}
			if message != "" {
				if err := appendProjectBotEvent(ctx, tx, a.ID, "status", message, turn.TaskID); err != nil {
					return err
				}
			}
		}
	}
	if state == "stopped" {
		if err := recordProjectBotStopConfirmed(ctx, tx, a.ID, turn.TaskID); err != nil {
			return err
		}
	}
	if autoContinue {
		if err := appendProjectBotEvent(ctx, tx, a.ID, "status", "Worker 执行中断，已确认旧进程退出，将沿用现有进度和草稿自动继续一次。", turn.TaskID); err != nil {
			return err
		}
	} else if failed && !stopRequested && state != "stopped" {
		if err := appendProjectBotEvent(ctx, tx, a.ID, "status", runErr.Error(), turn.TaskID); err != nil {
			return err
		}
	}
	if output != "" && runErr == nil && turn.TaskID == "" && !stopRequested && state != "stopped" {
		if err := appendProjectBotEvent(ctx, tx, a.ID, "bot", output, ""); err != nil {
			return err
		}
	}
	if runErr == nil && state == "open" && turn.ReviewCheckAfter != nil {
		unchanged, err := projectBotReviewUnchanged(ctx, tx, a, turn)
		if err != nil {
			return err
		}
		if unchanged {
			if err := pauseProjectBotUnchangedReviews(ctx, tx, a.ID, *turn.ReviewCheckAfter); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `update project_bot_assignments set state=?,active='',coord=?,work=? where id=?`, state, coord, work, a.ID); err != nil {
		return err
	}
	if err := touchProjectBot(ctx, tx, a.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func loadProjectBotReviewState(ctx context.Context, tx *sql.Tx, assignmentID string) (string, error) {
	var state string
	err := tx.QueryRowContext(ctx, `select json_array(
 (select json_group_array(json_array(id,state,task_revision,priority)) from
  (select id,state,task_revision,priority from project_bot_tasks where assignment_id=? and state not in ('done','cancelled') order by id)),
 (select json_group_array(id) from
  (select id from project_bot_questions where assignment_id=? and closed=0 order by id)))`,
		assignmentID, assignmentID).Scan(&state)
	return state, err
}

func projectBotReviewUnchanged(ctx context.Context, tx *sql.Tx, a projectBotAssignment, turn projectBotTurn) (bool, error) {
	if a.coord || a.work || a.requirements != turn.Requirements || a.rules != turn.Assignment.rules ||
		a.Result != turn.Assignment.Result || a.Revision != turn.Assignment.Revision {
		return false, nil
	}
	// Check from claim time so instructions which chat already handled still
	// give the next review a chance to respond. Local progress replies do not.
	a.chatCursor = turn.Assignment.chatCursor
	if pending, err := projectBotHasPendingInstructions(ctx, tx, a); err != nil || pending {
		return false, err
	}
	state, err := loadProjectBotReviewState(ctx, tx, a.ID)
	return err == nil && state == turn.ReviewState, err
}

func pauseProjectBotUnchangedReviews(ctx context.Context, tx *sql.Tx, assignmentID string, checkAfter int64) error {
	var newEvidence bool
	if err := tx.QueryRowContext(ctx, `select exists(
 select 1 from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id
 join project_bot_tasks t on t.id=c.task_id
 where c.assignment_id=? and t.state='review' and `+projectBotDependenciesReady+`
 and k.reviewer=1 and k.rowid>? and k.generation=c.generation and k.state in ('passed','failed','blocked')
 and coalesce((select prior.state<>k.state or (k.state<>'passed' and prior.output<>k.output) from project_bot_checks prior
 where prior.candidate_id=k.candidate_id and prior.generation=k.generation and prior.reviewer=1
 and prior.command=k.command and prior.rowid<=? order by prior.rowid desc limit 1),1)
 )`, assignmentID, checkAfter, checkAfter).Scan(&newEvidence); err != nil || newEvidence {
		return err
	}
	rows, err := tx.QueryContext(ctx, `update project_bot_tasks as t set state='paused_review'
 where assignment_id=? and state='review' and `+projectBotDependenciesReady+` returning id`, assignmentID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var paused []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		paused = append(paused, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range paused {
		if err := appendProjectBotEvent(ctx, tx, assignmentID, "status", "本轮没有推进复核，已暂停该任务的自动复核。草稿和检查已保留，可在对话中指定继续复核此任务。", id); err != nil {
			return err
		}
	}
	return nil
}

func finishProjectBotChat(ctx context.Context, tx *sql.Tx, a projectBotAssignment, turn projectBotTurn, output string, quiet, failed bool, runErr error) error {
	stopping := a.State == "stopping" || a.State == "stop_uncertain"
	state := a.State
	chatCursor, chatNeedsRetry := a.chatCursor, a.chatNeedsRetry
	var retryMessage string
	if !stopping && turn.ChatThrough > chatCursor {
		if runErr == nil && quiet {
			chatCursor, chatNeedsRetry = turn.ChatThrough, false
		} else if failed {
			newer, err := projectBotHasChatAfter(ctx, tx, a.ID, max(turn.ChatThrough, turn.ChatIngress))
			if err != nil {
				return err
			}
			chatNeedsRetry = !newer
			retryMessage = "上一轮消息已保留。发一条新消息可继续处理。"
			if newer {
				retryMessage = "已收到新消息，将继续处理保留的消息。"
			}
		}
	}
	if !quiet {
		if stopping {
			state = "stop_uncertain"
		}
		if _, err := tx.ExecContext(ctx, `update project_bot_assignments set state=?,chat_needs_retry=? where id=?`, state, chatNeedsRetry, a.ID); err != nil {
			return err
		}
		if err := appendProjectBotEvent(ctx, tx, a.ID, "status", "尚未确认 Bot 对话进程退出，消息和操作回执已保留。", ""); err != nil {
			return err
		}
		if err := touchProjectBot(ctx, tx, a.ID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if stopping && a.active == "" {
		checking, err := projectBotHasUnconfirmedChecks(ctx, tx, a.ID)
		if err != nil {
			return err
		}
		if checking {
			state = "stop_uncertain"
		} else {
			state = "stopped"
			if err := recordProjectBotStopConfirmed(ctx, tx, a.ID, ""); err != nil {
				return err
			}
		}
	}
	if a.State == "uncertain" && a.active == "" {
		state = "paused"
	}
	if failed && !stopping {
		if err := appendProjectBotEvent(ctx, tx, a.ID, "status", runErr.Error(), ""); err != nil {
			return err
		}
	}
	if output != "" && runErr == nil && !stopping && turn.ChatThrough > a.chatCursor {
		if err := appendProjectBotEvent(ctx, tx, a.ID, "bot", output, ""); err != nil {
			return err
		}
	}
	if retryMessage != "" {
		if err := appendProjectBotEvent(ctx, tx, a.ID, "status", retryMessage, ""); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `update project_bot_assignments set state=?,chat_active='',chat_cursor=?,chat_needs_retry=? where id=?`, state, chatCursor, chatNeedsRetry, a.ID); err != nil {
		return err
	}
	if err := touchProjectBot(ctx, tx, a.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) recoverProjectBot(ctx context.Context) {
	var work, chat projectBotRunningTurn
	if b := s.projectBot; b != nil {
		b.mu.Lock()
		work, chat = b.work, b.chat
		b.mu.Unlock()
	}
	s.recoverProjectBotChecks(ctx, work.assignment)
	rows, err := s.db.QueryContext(ctx, `select t.id,t.task_id,t.container,a.id,a.project_id,t.allow_work,t.epoch,t.requirements,t.chat_through,t.task_revision,coalesce((select kind='code' from project_bot_tasks where id=t.task_id),0)
from project_bot_turns t join project_bot_assignments a on a.active=t.id or a.chat_active=t.id where t.id not in (?,?)`, work.id, chat.id)
	if err != nil {
		log.Printf("[project bot] recover turns: %v", err)
		return
	}
	var turns []projectBotTurn
	for rows.Next() {
		var turn projectBotTurn
		if err := rows.Scan(&turn.ID, &turn.TaskID, &turn.Container, &turn.Assignment.ID, &turn.Assignment.ProjectID, &turn.AllowWork, &turn.Epoch, &turn.Requirements, &turn.ChatThrough, &turn.TaskRevision, &turn.CodeTask); err != nil {
			rows.Close()
			log.Printf("[project bot] recover turn: %v", err)
			return
		}
		turns = append(turns, turn)
	}
	rows.Close()
	for _, turn := range turns {
		quiet, err := supervisionContainerQuiescent(turn.Container)
		if finishErr := s.finishProjectBotTurn(ctx, turn, "", quiet && err == nil, context.Canceled); finishErr != nil {
			log.Printf("[project bot] recover turn outcome: %v", finishErr)
		}
		s.broadcastStateEvent(stEvProjectBot, turn.Assignment.ProjectID)
	}
}

func (s *Server) projectBotControlHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Action  string `json:"action"`
		Version int64  `json:"version"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if !decodeLimited(w, r, &input, "Bot 控制请求无效") {
		return
	}
	if input.Action != "pause" && input.Action != "resume" && input.Action != "stop" {
		writeError(w, http.StatusBadRequest, errors.New("未知操作"))
		return
	}
	id := chi.URLParam(r, "assignmentID")
	b := s.projectBot
	if b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
	}
	if err := s.controlProjectBot(r.Context(), chi.URLParam(r, "projectID"), id, input.Action, input.Version); err != nil {
		writeProjectBotError(w, err)
		return
	}
	if b != nil && input.Action == "stop" {
		b.cancelAssignment(id)
	}
	s.wakeProjectBot()
	s.broadcastStateEvent(stEvProjectBot, chi.URLParam(r, "projectID"))
	writeJSON(w, http.StatusAccepted, map[string]bool{"accepted": true})
}

func (s *Server) controlProjectBot(ctx context.Context, projectID, id, action string, version int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	a, err := loadProjectBotAssignment(ctx, tx, projectID, id)
	if err != nil {
		return err
	}
	if a.Version != version {
		return errBotConflict
	}
	state, turns := a.State, a.turns
	switch action {
	case "pause":
		if state != "open" {
			return errBotConflict
		}
		state = "paused"
	case "resume":
		if state != "paused" || a.active != "" {
			return errBotConflict
		}
		enabled, err := projectBotEnabled(ctx, tx, projectID)
		if err != nil || !enabled {
			return errors.Join(err, errBotDisabled)
		}
		state, turns = "open", 0
	case "stop":
		if state != "open" && state != "paused" {
			return errBotConflict
		}
		if err := stopProjectBotTx(ctx, tx, a, 0); err != nil {
			return err
		}
		return tx.Commit()
	default:
		return errBotConflict
	}
	if _, err := tx.ExecContext(ctx, `update project_bot_assignments set state=?,turns=? where id=?`, state, turns, id); err != nil {
		return err
	}
	if err := touchProjectBot(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

func stopProjectBotTx(ctx context.Context, tx *sql.Tx, a projectBotAssignment, messageID int64) error {
	state, message := "stopped", "已停止当前工作，保留已交付成果和草稿。"
	var unconfirmedChecks bool
	if a.active == "" {
		var err error
		unconfirmedChecks, err = projectBotHasUnconfirmedChecks(ctx, tx, a.ID)
		if err != nil {
			return err
		}
	}
	if a.active != "" || a.chatActive != "" || unconfirmedChecks {
		state, message = "stopping", "已请求停止，正在等待 Agent 退出。"
		var exitUnknown bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_turns where id in (?,?) and state='unknown')`, a.active, a.chatActive).Scan(&exitUnknown); err != nil {
			return err
		}
		if exitUnknown || unconfirmedChecks || a.State == "uncertain" || a.State == "stop_uncertain" {
			state, message = "stop_uncertain", "已请求停止，尚未确认 Agent 退出。"
		}
	}
	// Direct stops clear messages already received. A stop interpreted from chat
	// must preserve any messages after the one that authorized it.
	if _, err := tx.ExecContext(ctx, `update project_bot_assignments set state=?,paused_by_settings=0,coord=0,work=0,chat_needs_retry=0,
chat_cursor=max(chat_cursor,coalesce(nullif(?,0),(select max(id) from project_bot_events where assignment_id=? and kind='chat'),0)) where id=?`, state, messageID, a.ID, a.ID); err != nil {
		return err
	}
	if state == "stopped" {
		if err := cancelProjectBotPendingTasks(ctx, tx, a.ID); err != nil {
			return err
		}
	}
	if err := appendProjectBotEvent(ctx, tx, a.ID, "status", message, ""); err != nil {
		return err
	}
	return touchProjectBot(ctx, tx, a.ID)
}

func recordProjectBotStopConfirmed(ctx context.Context, tx *sql.Tx, assignmentID, taskID string) error {
	if err := cancelProjectBotPendingTasks(ctx, tx, assignmentID); err != nil {
		return err
	}
	return appendProjectBotEvent(ctx, tx, assignmentID, "status", "已确认退出，当前工作已停止。", taskID)
}
