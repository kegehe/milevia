package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const projectBotTurnTimeout = 4 * time.Minute

type projectBotRuntime struct {
	wake             chan struct{}
	mediaWake        chan struct{}
	mediaMu          sync.Mutex
	mediaID          string
	mediaAssignment  string
	mediaEvent       int64
	mediaCancel      context.CancelFunc
	done             chan struct{}
	mu               sync.Mutex
	work, peer, chat projectBotRunningTurn
	activity         projectBotLiveActivity
	peerActivity     projectBotLiveActivity
	chatActivity     projectBotLiveActivity
}

type projectBotRunningTurn struct {
	id, assignment, taskID string
	cancel                 context.CancelFunc
}

// The caller holds mu so a stop cannot race the process resume handshake.
func (b *projectBotRuntime) cancelAssignment(id string) {
	b.cancelMediaAssignment(id, 0)
	for _, running := range [...]projectBotRunningTurn{b.work, b.peer, b.chat} {
		if running.assignment == id && running.cancel != nil {
			running.cancel()
		}
	}
}

func (b *projectBotRuntime) cancelMediaAssignment(id string, through int64) {
	b.mediaMu.Lock()
	defer b.mediaMu.Unlock()
	if b.mediaAssignment == id && b.mediaCancel != nil && (through == 0 || b.mediaEvent <= through) {
		b.mediaCancel()
	}
}

func (b *projectBotRuntime) cancelWork(id, taskID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, w := range [...]projectBotRunningTurn{b.work, b.peer} {
		if w.assignment == id && (taskID == "" || w.taskID == taskID) && w.cancel != nil {
			w.cancel()
		}
	}
}

type projectBotTurn struct {
	ExtraSlot                 bool
	ID                        string
	TaskID                    string
	Container                 string
	AllowWork                 bool
	GoalReview                bool
	GoalCheckAfter            int64
	GoalProofCount            int
	GoalConfirmedCount        int
	CodeTask                  bool
	CargoChecks               int
	ReviewCheckTime           time.Duration
	Epoch                     int64
	Requirements              int64
	TaskRevision              int64
	ChatThrough               int64
	ChatIngress               int64
	ReviewCheckAfter          *int64
	ReviewState               string
	WakeupFailures            int
	CancelledDependencyReview bool
	Assignment                projectBotAssignment
}

func (t projectBotTurn) chat() bool { return t.ChatThrough != 0 }

func (t projectBotTurn) toolTimeout() time.Duration {
	// An agent can choose Cargo even if the task did not require it. Reviewers
	// can repeat the entire batch with the original tests restored.
	chosenCheck := projectBotCargoCheckTimeout + projectBotCheckSettlementTimeout
	switch {
	case t.GoalReview:
		return 2*chosenCheck + time.Minute
	case t.ReviewCheckAfter != nil:
		return 2*(chosenCheck+t.ReviewCheckTime) + time.Minute
	case t.CodeTask:
		return chosenCheck + time.Minute
	default:
		return projectBotTurnTimeout
	}
}

func (t projectBotTurn) activeID(a projectBotAssignment) string {
	if t.chat() {
		return a.chatActive
	}
	if t.ID != "" && t.ID == a.peer {
		return a.peer
	}
	return a.active
}

// Work leases can move from peer_active to active while a worker is still
// running. Always authorize by ID, never by the original slot.
func (t projectBotTurn) leaseSQL(alias string) string {
	if t.chat() {
		return "?=" + alias + "chat_active"
	}
	return "? in (" + alias + "active," + alias + "peer_active)"
}

func (s *Server) startProjectBot() {
	if s.config.DisableProjectBotWorker || runtime.GOOS != "windows" {
		return
	}
	b := &projectBotRuntime{wake: make(chan struct{}, 1), mediaWake: make(chan struct{}, 1), done: make(chan struct{})}
	s.projectBot = b
	s.startProjectMemory()
	go s.runProjectBot(b, s.executeProjectBotTurn)
}

func (s *Server) runProjectBot(b *projectBotRuntime, execute func(context.Context, projectBotTurn) (string, bool, error)) {
	defer close(b.done)
	var running sync.WaitGroup
	defer running.Wait()
	if b.mediaWake != nil {
		running.Go(func() { s.runProjectBotMedia(b) })
	}
	s.recoverProjectBot(s.runtimeCtx)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for s.runtimeCtx.Err() == nil {
		turn, err := s.claimProjectBotTurn(s.runtimeCtx)
		if err == nil && turn.ID != "" {
			ctx, endTurn := context.WithCancelCause(s.runtimeCtx)
			cancel := func() { endTurn(context.Canceled) }
			slot := &b.work
			if turn.ExtraSlot {
				slot = &b.peer
			} else if turn.chat() {
				slot = &b.chat
			}
			b.mu.Lock()
			*slot = projectBotRunningTurn{id: turn.ID, assignment: turn.Assignment.ID, taskID: turn.TaskID, cancel: cancel}
			b.mu.Unlock()
			if turn.TaskID != "" {
				s.wakeProjectBot()
			}
			running.Go(func() {
				waitHeartbeat := s.monitorProjectBotTurn(ctx, turn)
				watchDone := make(chan struct{})
				go func() {
					defer close(watchDone)
					s.watchProjectBotProgress(ctx, turn, endTurn)
				}()
				result, quiet, err := execute(ctx, turn)
				if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
					err = context.DeadlineExceeded
				}
				cancel()
				<-watchDone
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
	s.wakeProjectMemory()
	if b := s.projectBot; b != nil {
		select {
		case b.mediaWake <- struct{}{}:
		default:
		}
		select {
		case b.wake <- struct{}{}:
		default:
		}
	}
}

func (s *Server) claimProjectBotTurn(ctx context.Context) (projectBotTurn, error) {
	var turn projectBotTurn
	var peerFor string
	chatAvailable, workAvailable := true, true
	if b := s.projectBot; b != nil {
		b.mu.Lock()
		chatAvailable, workAvailable = b.chat.id == "", b.work.id == "" && b.peer.id == ""
		if !workAvailable && (b.work.id == "" || b.peer.id == "") {
			other := b.work
			if other.id == "" {
				other = b.peer
			}
			if other.taskID != "" {
				peerFor = other.id
			}
			turn.ExtraSlot = b.work.id != ""
		}
		b.mu.Unlock()
	}
	if !chatAvailable && !workAvailable && peerFor == "" {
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
where not exists(select 1 from project_bot_wakeups w where w.assignment_id=a.id
 and w.lane=case when has_chat then 'chat' else 'work' end and w.ready_at>?)
and ((? and has_chat and a.state in ('open','paused','stopped') and not exists(
 select 1 from project_bot_media m join project_bot_events e on e.id=m.event_id
 where e.assignment_id=a.id and e.kind='chat' and e.id>a.chat_cursor and m.state in ('queued','processing')))
or (? and not has_chat and a.active='' and a.state='open'
and not exists(select 1 from project_bot_media m join project_bot_events e on e.id=m.event_id
 where e.assignment_id=a.id and e.kind in ('answer','work','code') and m.state in ('queued','processing'))
and not exists(select 1 from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id where c.assignment_id=a.id and k.state in ('running','unknown'))
and (a.coord=1 or (a.pending_goal_version=a.result_version and a.result_version>0
 and exists(select 1 from project_bot_tasks where assignment_id=a.id and kind='code' and state='done')
 and not exists(select 1 from project_bot_tasks where assignment_id=a.id and state not in ('done','cancelled'))
 and not exists(select 1 from project_bot_questions where assignment_id=a.id and closed=0))
 or exists(select 1 from project_bot_tasks t where t.assignment_id=a.id and
        (t.state<>'review' or not exists(select 1 from project_bot_planner_faults f where f.assignment_id=a.id and f.question_id<>''))
        and t.state in ('review','queued') and `+projectBotDependenciesReady+`)
 or (not exists(select 1 from project_bot_planner_faults f where f.assignment_id=a.id and f.question_id<>'') and
     exists(select 1 from project_bot_tasks t where t.assignment_id=a.id and t.state in ('queued','review') and `+projectBotCancelledDependency+`))))
or (?<>'' and not has_chat and a.state='open' and a.active=? and a.peer_active='' and a.worker_followup=0 and a.coord=0 and a.work=0
 and a.revision<>'' and exists(select 1 from project_bot_turns r join project_bot_tasks x on r.task_id=x.id
 where r.id=a.active and x.assignment_id=a.id and x.state='running' and x.task_revision=r.task_revision and r.requirements=a.requirements and r.state in ('starting','running'))
 and exists(select 1 from project_bot_tasks t where t.assignment_id=a.id and t.state='queued' and `+projectBotDependenciesReady+`)
 and not exists(select 1 from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id where c.assignment_id=a.id and k.state='unknown'))
) order by has_chat desc,a.updated_at,a.id limit 1`, time.Now().Unix(), chatAvailable, workAvailable, peerFor, peerFor))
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
	turn = projectBotTurn{ExtraSlot: turn.ExtraSlot && chatThrough == 0, ID: uuid.NewString(), Assignment: a, Epoch: a.Version, AllowWork: a.work, Requirements: a.requirements}
	turn.Container = supervisionJobPrefix + turn.ID
	turn.ChatThrough = chatThrough
	if chatThrough != 0 {
		turn.AllowWork = false
		if err := tx.QueryRowContext(ctx, `select coalesce(max(id),0) from project_bot_events where assignment_id=? and kind='chat'`, a.ID).Scan(&turn.ChatIngress); err != nil {
			return projectBotTurn{}, err
		}
	}
	if err := tx.QueryRowContext(ctx, `select coalesce((select failures from project_bot_wakeups
where assignment_id=? and lane=case when ? then 'chat' else 'work' end),0)`, a.ID, turn.chat()).Scan(&turn.WakeupFailures); err != nil {
		return projectBotTurn{}, err
	}
	if chatThrough == 0 && a.active == "" && a.Code {
		if err := integrateProjectBotReviews(ctx, tx, a); err != nil {
			return projectBotTurn{}, err
		}
	}
	// A user can queue a follow-up between the last adoption and the goal
	// review. Let the queued worker run before validating the whole delivery.
	var goalReview bool
	if chatThrough == 0 && !a.coord && a.active == "" && a.requiresGoalReview() {
		if err := tx.QueryRowContext(ctx, `select pending_goal_version=result_version from project_bot_assignments where id=?`, a.ID).Scan(&goalReview); err != nil {
			return projectBotTurn{}, err
		}
		if goalReview {
			goalReview, err = projectBotGoalReady(ctx, tx, a.ID)
			if err != nil {
				return projectBotTurn{}, err
			}
		}
		if goalReview {
			turn.AllowWork = true
			turn.GoalReview = true
			if err := tx.QueryRowContext(ctx, `select coalesce(max(rowid),0) from project_bot_checks`).Scan(&turn.GoalCheckAfter); err != nil {
				return projectBotTurn{}, err
			}
			goals, err := loadProjectBotGoals(ctx, tx, a)
			if err != nil {
				return projectBotTurn{}, err
			}
			turn.GoalProofCount, turn.GoalConfirmedCount = projectBotGoalProgress(goals)
			acceptance, err := loadProjectBotAcceptance(ctx, tx, a)
			if err != nil {
				return projectBotTurn{}, err
			}
			passed, _ := acceptance.progress()
			turn.GoalProofCount += passed
		}
	}
	var review bool
	if chatThrough == 0 && !goalReview && a.active == "" && (!a.coord || a.work) {
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_tasks t where t.assignment_id=? and t.state='review' and not exists(select 1 from project_bot_planner_faults f where f.assignment_id=t.assignment_id and f.question_id<>'') and `+projectBotDependenciesReady+`)`, a.ID).Scan(&review); err != nil {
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
	if chatThrough == 0 && !a.coord && !review && !goalReview {
		var kind string
		err = tx.QueryRowContext(ctx, `select t.id,t.kind,t.task_revision from project_bot_tasks t where t.assignment_id=? and t.state='queued' and `+projectBotDependenciesReady+` order by priority desc,t.rowid limit 1`, a.ID).Scan(&turn.TaskID, &kind, &turn.TaskRevision)
		if errors.Is(err, sql.ErrNoRows) && a.active == "" {
			turn.AllowWork = true
			turn.CancelledDependencyReview = true
		} else if err != nil {
			return projectBotTurn{}, err
		}
		turn.CodeTask = kind == "code"
	}
	if turn.TaskID != "" {
		if _, err := tx.ExecContext(ctx, `update project_bot_tasks set state='running',attempts=attempts+1,report='',report_dependencies='[]' where id=?`, turn.TaskID); err != nil {
			return projectBotTurn{}, err
		}
		if err := syncProjectBotBoardTasks(ctx, tx, a.ID); err != nil {
			return projectBotTurn{}, err
		}
		if turn.CodeTask {
			if _, err := prepareProjectBotCandidate(ctx, tx, a, turn.TaskID); err != nil {
				return projectBotTurn{}, err
			}
		}
	}
	if turn.GoalReview {
		// One result tool call can run Cargo on both the combined tree and the
		// tree with original tests restored. The activity watchdog still tracks stalls.
		turn.CargoChecks = 2
	} else if chatThrough == 0 && a.Code {
		turn.CargoChecks, turn.ReviewCheckTime, err = projectBotWorkChecks(ctx, tx, a.ID, turn.TaskID)
		if err != nil {
			return projectBotTurn{}, err
		}
	}
	claim := `update project_bot_assignments set coord=0,work=0,active=?,turns=turns+1,version=version+1,updated_at=? where id=?`
	if !turn.chat() && a.active != "" {
		claim = `update project_bot_assignments set peer_active=?,turns=turns+1,version=version+1,updated_at=? where id=?`
	} else if turn.chat() {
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

func projectBotWorkChecks(ctx context.Context, tx *sql.Tx, assignmentID, taskID string) (int, time.Duration, error) {
	rows, err := tx.QueryContext(ctx, `select t.id,t.cargo_test,t.instruction from project_bot_tasks t
where t.assignment_id=? and t.kind='code' and (t.id=? or (?='' and t.state='review' and `+projectBotDependenciesReady+`))`, assignmentID, taskID, taskID)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	var reviews []string
	var required []string
	for rows.Next() {
		var id, stored, instruction string
		if err := rows.Scan(&id, &stored, &instruction); err != nil {
			return 0, 0, err
		}
		if requirement, _ := projectBotCargoRequirement(stored, instruction); requirement != "" {
			required = append(required, requirement)
		}
		reviews = append(reviews, id)
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if taskID != "" || len(reviews) == 0 {
		return len(required), 0, nil
	}
	rows.Close()
	var excludedTask string
	if len(reviews) == 1 {
		excludedTask = reviews[0]
	}
	checks, err := projectBotPriorChecks(ctx, tx, assignmentID, excludedTask, nil)
	if err != nil {
		return 0, 0, err
	}
	count := 0
	var duration time.Duration
	inherited := make(map[string]bool)
	for _, check := range checks {
		duration += projectBotCheckTimeout(check.Program) + projectBotCheckSettlementTimeout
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
			return count + 1, duration + projectBotCargoCheckTimeout + projectBotCheckSettlementTimeout, nil
		}
	}
	return count, duration, nil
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
where a.id=? and ((? and a.chat_active=? and a.state in ('open','paused','stopped')) or (not ? and ? in (a.active,a.peer_active) and a.state='open')) and p.enabled=1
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
		var checkInProgress bool
		err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id where c.assignment_id=? and (?='' or c.task_id=?) and k.state in ('running','unknown'))`, a.ID, turn.TaskID, turn.TaskID).Scan(&checkInProgress)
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
		if quiet && a.State == "open" && turn.ChatThrough > a.chatCursor && turn.ChatIngress >= a.chatCursor {
			waiting, err := projectBotServiceWait(ctx, tx, a, turn, runErr)
			if err != nil {
				return err
			}
			if waiting {
				output = ""
				failed = false
			}
		}
		return finishProjectBotChat(ctx, tx, a, turn, output, quiet, failed, runErr, activity.memoryDependencies)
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
	remaining := a.active
	if turn.ID == a.active {
		remaining = a.peer
	}
	if state == "uncertain" && remaining == "" {
		state, coord, work = "paused", true, work || turn.AllowWork
		if err := appendProjectBotEvent(ctx, tx, a.ID, "status", "已确认 Agent 退出，可以继续委托。", turn.TaskID); err != nil {
			return err
		}
	}
	if stopRequested && a.chatActive == "" && remaining == "" {
		state = "stopped"
	}
	waiting := false
	if a.State == "open" && a.requirements == turn.Requirements && !a.work && (remaining == "" || errors.Is(runErr, errProjectBotServiceBusy)) {
		waiting, err = projectBotServiceWait(ctx, tx, a, turn, runErr)
		if err != nil {
			return err
		}
	}
	autoContinue := waiting && turn.TaskID != ""
	if turn.TaskID != "" && !stopRequested && a.State == "open" && a.requirements == turn.Requirements &&
		errors.Is(runErr, context.DeadlineExceeded) {
		autoContinue, err = projectBotResumeCheckpoint(ctx, tx, turn)
		if err != nil {
			return err
		}
	}
	if runErr != nil && (a.State == "open" || a.State == "paused") && turn.TaskID == "" && turn.ChatThrough == 0 {
		coord, work = true, work || turn.AllowWork
		if !waiting && a.State == "open" && !errors.Is(runErr, errBotConflict) && !errors.Is(runErr, context.Canceled) && a.requirements == turn.Requirements && !a.work {
			resume, err := diagnoseProjectBotPlanner(ctx, tx, a, runErr)
			if err != nil {
				return err
			}
			if !resume {
				coord, work = false, false
			}
		}
	}
	if runErr == nil && turn.TaskID == "" && a.State == "open" && !turn.chat() {
		if _, err := tx.ExecContext(ctx, "delete from project_bot_planner_faults where assignment_id=? and question_id=''", a.ID); err != nil {
			return err
		}
	}
	var pendingWorker bool
	if turn.TaskID != "" {
		// A sibling finishing first must not set work: that flag invalidates
		// in-flight reports when the user has changed instructions.
		if err := tx.QueryRowContext(ctx, "select worker_followup from project_bot_assignments where id=?", a.ID).Scan(&pendingWorker); err != nil {
			return err
		}
		pendingWorker = pendingWorker || !autoContinue
		if remaining == "" && pendingWorker && (a.State == "open" || a.State == "paused") {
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
	if state == "stopped" && remaining == "" {
		if err := recordProjectBotStopConfirmed(ctx, tx, a.ID, turn.TaskID); err != nil {
			return err
		}
	}
	if autoContinue && !waiting {
		if err := appendProjectBotEvent(ctx, tx, a.ID, "status", "Worker 执行中断，已确认旧进程退出，将沿用现有进度和草稿自动接续，若没有新的通过证据，将交由协调者诊断。", turn.TaskID); err != nil {
			return err
		}
	} else if failed && !waiting && !stopRequested && state != "stopped" {
		if err := appendProjectBotEvent(ctx, tx, a.ID, "status", runErr.Error(), turn.TaskID); err != nil {
			return err
		}
	}
	// A fresh planning turn sees only the adopted combined version. A worker
	// report or the adoption itself is not a goal-level decision.
	if state == "open" && !stopRequested && turn.TaskID == "" && a.requiresGoalReview() && a.requirements == turn.Requirements && !a.work {
		ready, err := projectBotGoalReady(ctx, tx, a.ID)
		if err != nil {
			return err
		}
		if ready && a.Result != turn.Assignment.Result {
			output = fmt.Sprintf(projectBotGoalReviewNotice, a.Result)
		} else if ready && turn.GoalReview && runErr == nil && !coord && !work {
			original := a
			original.chatCursor = turn.Assignment.chatCursor
			newInstructions, err := projectBotHasPendingInstructions(ctx, tx, original)
			if err != nil {
				return err
			}
			if !newInstructions {
				goals, err := loadProjectBotGoals(ctx, tx, a)
				if err != nil {
					return err
				}
				proofs, confirmed := projectBotGoalProgress(goals)
				acceptance, err := loadProjectBotAcceptance(ctx, tx, a)
				if err != nil {
					return err
				}
				passed, missing := acceptance.progress()
				proofs += passed
				if len(goals) > 0 && confirmed == len(goals) && missing == "" {
					// A check later in this same turn can invalidate an earlier signoff.
					if _, err := tx.ExecContext(ctx, "update project_bot_assignments set pending_goal_version=0 where id=?", a.ID); err != nil {
						return err
					}
				} else if confirmed < len(goals) || missing != "" {
					output = ""
					if proofs <= turn.GoalProofCount && confirmed <= turn.GoalConfirmedCount {
						newFailure, err := projectBotHasNewResultFailure(ctx, tx, a, turn.GoalCheckAfter)
						if err != nil {
							return err
						}
						if !newFailure {
							if err := askProjectBotFinalQuestion(ctx, tx, a, goals, missing); err != nil {
								return err
							}
						}
					}
				}
			}
		}
	}
	if output != "" && runErr == nil && turn.TaskID == "" && !stopRequested && state != "stopped" {
		if err := appendProjectBotEvent(ctx, tx, a.ID, "bot", output, "", activity.memoryDependencies...); err != nil {
			return err
		}
	}
	if runErr == nil && state == "open" && turn.ReviewCheckAfter != nil {
		unchanged, err := projectBotReviewUnchanged(ctx, tx, a, turn)
		if err != nil {
			return err
		}
		if unchanged {
			if err := questionProjectBotUnchangedReviews(ctx, tx, a.ID, *turn.ReviewCheckAfter); err != nil {
				return err
			}
		}
	}
	if state == "open" && runErr == nil && turn.CancelledDependencyReview {
		original := a
		original.chatCursor = turn.Assignment.chatCursor
		if newer, err := projectBotHasPendingInstructions(ctx, tx, original); err != nil {
			return err
		} else if !newer {
			if err := askAboutProjectBotCancelledDependencies(ctx, tx, a.ID); err != nil {
				return err
			}
		}
	}
	if state == "open" && runErr == nil && turn.TaskID == "" && turn.AllowWork && a.requirements == turn.Requirements && !a.work && !a.coord {
		if err := finishProjectBotBlockers(ctx, tx, a); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `update project_bot_assignments set state=?,active=?,peer_active='',worker_followup=?,coord=?,work=? where id=?`, state, remaining, remaining != "" && pendingWorker && !stopRequested, coord, work, a.ID); err != nil {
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

func projectBotHasNewReviewEvidence(ctx context.Context, tx *sql.Tx, assignmentID string, checkAfter int64) (bool, error) {
	// Compare the normal and restored-test runs independently.
	rows, err := tx.QueryContext(ctx, `select k.command,k.state,`+projectBotReviewOutputSQL("k")+`,coalesce(prior.state,''),coalesce(`+projectBotReviewOutputSQL("prior")+`,'')
 from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id
 join project_bot_tasks t on t.id=c.task_id
 left join project_bot_checks prior on prior.rowid=(
   select p.rowid from project_bot_checks p
   where p.candidate_id=k.candidate_id and p.generation=k.generation and p.reviewer=1
   and `+projectBotSameCheckCommand("p.command", "k.command")+`
   and (instr(p.output,?)=1)=(instr(k.output,?)=1)
   and p.rowid<=? order by p.rowid desc limit 1)
 where c.assignment_id=? and t.state='review' and `+projectBotDependenciesReady+`
 and k.reviewer=1 and k.rowid>? and k.generation=c.generation and k.state in ('passed','failed','blocked')`,
		projectBotPreservedCheckNote, projectBotPreservedCheckNote, checkAfter, assignmentID, checkAfter)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var command, state, output, priorState, priorOutput string
		if err := rows.Scan(&command, &state, &output, &priorState, &priorOutput); err != nil {
			return false, err
		}
		if state != priorState || (state != "passed" && output != priorOutput &&
			projectBotReviewDiagnostic(command, output) != projectBotReviewDiagnostic(command, priorOutput)) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func questionProjectBotUnchangedReviews(ctx context.Context, tx *sql.Tx, assignmentID string, checkAfter int64) error {
	if newEvidence, err := projectBotHasNewReviewEvidence(ctx, tx, assignmentID, checkAfter); err != nil || newEvidence {
		return err
	}
	rows, err := tx.QueryContext(ctx, `select t.id from project_bot_tasks t where assignment_id=? and state='review' and `+projectBotDependenciesReady, assignmentID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		// Do not confuse an unproductive review with a missing user decision.
		// Re-open with a fresh context and a specific diagnosis request first.
		result, err := tx.ExecContext(ctx, `insert into project_bot_diagnostics(task_id,candidate_id,generation,evidence)
        select task_id,id,generation,? from project_bot_candidates where assignment_id=? and task_id=? order by rowid desc limit 1
        on conflict(task_id) do update set candidate_id=excluded.candidate_id,generation=excluded.generation,evidence=excluded.evidence
        where candidate_id<>excluded.candidate_id or generation<>excluded.generation`, checkAfter, assignmentID, id)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed > 0 {
			if err = appendProjectBotEvent(ctx, tx, assignmentID, "status", "复核没有产生新结论，已保留草稿，将独立检查失败原因和遗漏的验收场景。", id); err != nil {
				return err
			}
			continue
		}
		if err = requestProjectBotDecision(ctx, tx, assignmentID, id, "复核未得到新的验证结论，已保留草稿和检查记录。请补充可复现的验收步骤或预期行为，我会据此继续核对。"); err != nil {
			return err
		}
	}
	return nil
}

func finishProjectBotChat(ctx context.Context, tx *sql.Tx, a projectBotAssignment, turn projectBotTurn, output string, quiet, failed bool, runErr error, refs []projectMemoryRef) error {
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
			if errors.Is(runErr, errProjectBotClaudeSetup) {
				retryMessage = "原任务仍保留。请确认本机 Claude Code 能正常打开并完成初始化，恢复后直接回复，Bot 会接着处理原消息。"
			}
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
		if err := appendProjectBotEvent(ctx, tx, a.ID, "bot", output, "", refs...); err != nil {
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
	if state == "open" && chatCursor > a.chatCursor && a.active == "" && !a.coord && !a.work {
		// Finish work that the coordinator deferred while chat handled new input.
		a.chatCursor = chatCursor
		if err := finishProjectBotBlockers(ctx, tx, a); err != nil {
			return err
		}
	}
	if err := touchProjectBot(ctx, tx, a.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) recoverProjectBot(ctx context.Context) {
	var work, peer, chat projectBotRunningTurn
	if b := s.projectBot; b != nil {
		b.mu.Lock()
		work, peer, chat = b.work, b.peer, b.chat
		b.mu.Unlock()
	}
	s.recoverProjectBotChecks(ctx, work.assignment, peer.assignment)
	rows, err := s.db.QueryContext(ctx, `select t.id,t.task_id,t.container,a.id,a.project_id,t.allow_work,t.epoch,t.requirements,t.chat_through,t.task_revision,coalesce((select kind='code' from project_bot_tasks where id=t.task_id),0)
from project_bot_turns t join project_bot_assignments a on t.id in (a.active,a.peer_active,a.chat_active) where t.id not in (?,?,?)`, work.id, peer.id, chat.id)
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
	if input.Action == "stop" || input.Action == "pause" {
		s.cancelProjectMemoryAssignment(id)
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
	if _, err := tx.ExecContext(ctx, `update project_bot_media set state='cancelled',attempt='',error='' where state in ('queued','processing')
and event_id in (select id from project_bot_events where assignment_id=? and (?=0 or id<=?))`, a.ID, messageID, messageID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "delete from project_bot_planner_faults where assignment_id=?", a.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "delete from project_bot_wakeups where assignment_id=?", a.ID); err != nil {
		return err
	}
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
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_turns where id in (?,?,?) and state='unknown')`, a.active, a.peer, a.chatActive).Scan(&exitUnknown); err != nil {
			return err
		}
		if exitUnknown || unconfirmedChecks || a.State == "uncertain" || a.State == "stop_uncertain" {
			state, message = "stop_uncertain", "已请求停止，尚未确认 Agent 退出。"
		}
	}
	// Direct stops clear messages already received. A stop interpreted from chat
	// must preserve any messages after the one that authorized it.
	if _, err := tx.ExecContext(ctx, `update project_bot_assignments set state=?,paused_by_settings=0,worker_followup=0,pending_goal_version=0,coord=0,work=0,chat_needs_retry=0,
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
