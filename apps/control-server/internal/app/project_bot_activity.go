package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type projectBotAction struct {
	Phase  string    `json:"phase"`
	Label  string    `json:"label"`
	TaskID string    `json:"taskId,omitempty"`
	At     time.Time `json:"at"`
}

type projectBotActivity struct {
	TurnID             string                  `json:"turnId"`
	TurnState          string                  `json:"turnState"`
	Failed             bool                    `json:"failed,omitempty"`
	Phase              string                  `json:"phase"`
	Action             string                  `json:"action,omitempty"`
	TaskID             string                  `json:"taskId,omitempty"`
	StartedAt          time.Time               `json:"startedAt"`
	LastActivityAt     *time.Time              `json:"lastActivityAt,omitempty"`
	HeartbeatAt        *time.Time              `json:"heartbeatAt,omitempty"`
	FinishedAt         *time.Time              `json:"finishedAt,omitempty"`
	Recent             []projectBotAction      `json:"recent,omitempty"`
	Usage              *claudeResultTokenUsage `json:"usage,omitempty"`
	MemoryReads        []projectMemoryRef      `json:"memoryReads,omitempty"`
	MemoryBytes        int                     `json:"memoryBytes,omitempty"`
	memoryDependencies []projectMemoryRef
}

type projectBotUsageSummary struct {
	claudeResultTokenUsage
	ReportedTurns int64 `json:"reportedTurns"`
	RecordedTurns int64 `json:"recordedTurns"`
}

func loadProjectBotUsageSummary(ctx context.Context, tx *sql.Tx, assignmentID string) (*projectBotUsageSummary, error) {
	var summary projectBotUsageSummary
	err := tx.QueryRowContext(ctx, `with receipts as (
 select case when json_valid(activity_json) then
  case when json_type(activity_json,'$.usage')='object' then json_extract(activity_json,'$.usage') end
 end as usage
 from project_bot_turns where assignment_id=? and ended_at is not null
 ) select count(*),count(usage),
 coalesce(sum(json_extract(usage,'$.input_tokens')),0),
 coalesce(sum(json_extract(usage,'$.output_tokens')),0),
 coalesce(sum(json_extract(usage,'$.cache_read_input_tokens')),0),
 coalesce(sum(json_extract(usage,'$.cache_creation_input_tokens')),0) from receipts`, assignmentID).Scan(
		&summary.RecordedTurns, &summary.ReportedTurns, &summary.InputTokens, &summary.OutputTokens,
		&summary.CacheReadTokens, &summary.CacheCreationTokens)
	if err != nil || summary.ReportedTurns == 0 {
		return nil, err
	}
	return &summary, nil
}

// Each execution slot keeps live signals in memory and saves only the bounded
// summary with the durable outcome.
type projectBotLiveActivity struct {
	mu            sync.Mutex
	value         projectBotActivity
	base          projectBotAction
	actions       map[uint64]projectBotAction
	sequence      uint64
	dirty         bool
	progressSince time.Time
	progressSeen  map[string]struct{}
}

func (b *projectBotRuntime) activityFor(turn projectBotTurn) *projectBotLiveActivity {
	if turn.chat() {
		return &b.chatActivity
	}
	if turn.ExtraSlot {
		return &b.peerActivity
	}
	return &b.activity
}

func (s *Server) monitorProjectBotTurn(ctx context.Context, turn projectBotTurn) func() {
	live := s.projectBot.activityFor(turn)
	now := time.Now().UTC()
	live.mu.Lock()
	live.value = projectBotActivity{TurnID: turn.ID, Phase: "starting", TaskID: turn.TaskID, HeartbeatAt: &now, LastActivityAt: &now}
	live.base = projectBotAction{Phase: "starting", TaskID: turn.TaskID}
	live.actions = make(map[uint64]projectBotAction)
	live.dirty = false
	live.progressSince = now
	live.progressSeen = make(map[string]struct{})
	live.mu.Unlock()
	s.broadcastStateEvent(stEvProjectBot, turn.Assignment.ProjectID)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(750 * time.Millisecond)
		defer ticker.Stop()
		lastHeartbeat := now
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				now := time.Now().UTC()
				live.mu.Lock()
				if now.Sub(lastHeartbeat) >= 5*time.Second {
					lastHeartbeat = now
					live.value.HeartbeatAt = &now
					live.dirty = true
				}
				changed := live.dirty
				live.dirty = false
				live.mu.Unlock()
				if changed {
					s.broadcastStateEvent(stEvProjectBot, turn.Assignment.ProjectID)
				}
			}
		}
	}()
	return func() { <-done }
}

func (s *Server) projectBotActivitySnapshot(turnID string, chat bool) (projectBotActivity, bool) {
	if s.projectBot == nil {
		return projectBotActivity{}, false
	}
	if turnID == "" {
		return projectBotActivity{}, false
	}
	// Avoid acquiring runtime.mu while the caller owns a database transaction.
	slots := []*projectBotLiveActivity{&s.projectBot.activity, &s.projectBot.peerActivity}
	if chat {
		slots = []*projectBotLiveActivity{&s.projectBot.chatActivity}
	}
	for _, live := range slots {
		live.mu.Lock()
		if live.value.TurnID == turnID {
			value := live.value
			value.Recent = append([]projectBotAction(nil), value.Recent...)
			live.mu.Unlock()
			return value, true
		}
		live.mu.Unlock()
	}
	return projectBotActivity{}, false
}

// updateProjectBotActivity tracks overlapping tool calls by token. When one
// exits, the most recent remaining action still describes work in progress.
func (s *Server) updateProjectBotActivity(turn projectBotTurn, update func(*projectBotLiveActivity, time.Time)) {
	if s.projectBot == nil {
		return
	}
	live := s.projectBot.activityFor(turn)
	live.mu.Lock()
	if live.value.TurnID != turn.ID {
		live.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	update(live, now)
	current := live.base
	var latest uint64
	for token, action := range live.actions {
		if token > latest {
			latest, current = token, action
		}
	}
	live.value.Phase, live.value.Action, live.value.TaskID = current.Phase, current.Label, current.TaskID
	live.value.LastActivityAt = &now
	live.dirty = true
	live.mu.Unlock()
}

// UI heartbeats and streamed text are not proof of progress. Renew only
// after the host has committed a new observation or artifact.
func (b *projectBotBridge) verifiedProgress(key string) {
	b.server.updateProjectBotActivity(b.turn, func(live *projectBotLiveActivity, now time.Time) {
		if _, seen := live.progressSeen[key]; seen {
			return
		}
		if live.progressSeen == nil {
			live.progressSeen = make(map[string]struct{})
		}
		live.progressSeen[key] = struct{}{}
		live.progressSince = now
	})
}

func (s *Server) watchProjectBotProgress(ctx context.Context, turn projectBotTurn, stop context.CancelCauseFunc) {
	live := s.projectBot.activityFor(turn)
	clock := time.NewTicker(time.Second)
	defer clock.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-clock.C:
			live.mu.Lock()
			expires := live.progressSince.Add(projectBotTurnTimeout)
			for _, action := range live.actions {
				if action.Phase == "checking" && strings.HasPrefix(action.Label, "运行 ") {
					// The verification runner has its own process timeout.
					// Give a currently running check time to return its receipt.
					program, _, _ := strings.Cut(strings.TrimPrefix(action.Label, "运行 "), " ")
					deadline := action.At.Add(projectBotCheckTimeout(program) + 10*time.Second)
					if program == "cargo" {
						deadline = action.At.Add(projectBotCargoCheckTimeout + time.Minute)
					}
					if deadline.After(expires) {
						expires = deadline
					}
				}
			}
			live.mu.Unlock()
			if !now.Before(expires) {
				stop(context.DeadlineExceeded)
				return
			}
		}
	}
}

func (b *projectBotBridge) noteActivity(phase string) {
	b.server.updateProjectBotActivity(b.turn, func(live *projectBotLiveActivity, _ time.Time) {
		if phase != "" {
			live.base = projectBotAction{Phase: phase, TaskID: b.turn.TaskID}
		}
	})
}

func (b *projectBotBridge) beginActivity(phase, label, taskID string) func() {
	// Tool arguments originate with the model. Only canonical task IDs belong
	// in the bounded activity summary.
	if id, err := uuid.Parse(taskID); err != nil || id.String() != taskID {
		taskID = b.turn.TaskID
	}
	var token uint64
	b.server.updateProjectBotActivity(b.turn, func(live *projectBotLiveActivity, now time.Time) {
		live.sequence++
		token = live.sequence
		action := projectBotAction{Phase: phase, Label: label, TaskID: taskID, At: now}
		live.actions[token] = action
		if n := len(live.value.Recent); n == 0 || live.value.Recent[n-1].Label != label || live.value.Recent[n-1].TaskID != taskID {
			live.value.Recent = append(live.value.Recent, action)
			if len(live.value.Recent) > 5 {
				live.value.Recent = live.value.Recent[1:]
			}
		}
	})
	return func() {
		if token != 0 {
			b.server.updateProjectBotActivity(b.turn, func(live *projectBotLiveActivity, _ time.Time) { delete(live.actions, token) })
		}
	}
}

func (b *projectBotBridge) beginToolActivity(tool, taskID string) func() {
	switch tool {
	case "list_files", "read_file":
		return b.beginActivity("analyzing", "读取项目文件", taskID)
	case "find_board_tasks", "find_previous_work":
		return b.beginActivity("analyzing", "查找任务与历史记录", taskID)
	case "create_task", "update_task":
		return b.beginActivity("planning", "安排任务", taskID)
	case "write_file", "replace_file_text", "delete_file":
		return b.beginActivity("working", "修改候选副本", taskID)
	case "diff":
		return b.beginActivity("checking", "检查代码差异", taskID)
	case "generate_image":
		return b.beginActivity("working", "生成图片", taskID)
	case "report", "accept_task", "share_results", "share_media":
		return b.beginActivity("finalizing", "整理任务成果", taskID)
	default:
		return func() {}
	}
}

func (s *Server) loadProjectBotActivities(ctx context.Context, tx *sql.Tx, a projectBotAssignment) (*projectBotActivity, *projectBotActivity, error) {
	work, err := s.loadProjectBotActivity(ctx, tx, a.ID, a.active, false)
	if err != nil {
		return nil, nil, err
	}
	chat, err := s.loadProjectBotActivity(ctx, tx, a.ID, a.chatActive, true)
	if err != nil {
		return nil, nil, err
	}
	if a.active == "" && chat != nil && (a.chatActive != "" || work == nil || chat.lastTurnTime().After(work.lastTurnTime())) {
		return chat, chat, nil
	}
	return work, chat, nil
}

func (a projectBotActivity) lastTurnTime() time.Time {
	if a.FinishedAt != nil {
		return *a.FinishedAt
	}
	return a.StartedAt
}

func (s *Server) loadProjectBotActivity(ctx context.Context, tx *sql.Tx, assignmentID, active string, chat bool) (*projectBotActivity, error) {
	var view projectBotActivity
	var ended sql.NullTime
	var saved string
	err := tx.QueryRowContext(ctx, `select id,task_id,state,created_at,ended_at,activity_json
from project_bot_turns where assignment_id=? and (chat_through>0)=? and (?='' or id=?) order by created_at desc,id desc limit 1`,
		assignmentID, chat, active, active).Scan(&view.TurnID, &view.TaskID, &view.TurnState, &view.StartedAt, &ended, &saved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	view.Phase = "starting"
	if view.TurnState != "starting" {
		view.Phase = projectBotRunningPhase(chat, view.TaskID)
	}
	if ended.Valid {
		view.FinishedAt = &ended.Time
	}
	var activity projectBotActivity
	if active == view.TurnID && !ended.Valid {
		activity, _ = s.projectBotActivitySnapshot(view.TurnID, chat)
	} else if saved != "" {
		_ = json.Unmarshal([]byte(saved), &activity)
	}
	if activity.TurnID == view.TurnID {
		if activity.Phase != "" {
			view.Phase, view.Action, view.TaskID = activity.Phase, activity.Action, activity.TaskID
		}
		view.Failed = activity.Failed
		view.Usage = activity.Usage
		view.LastActivityAt, view.HeartbeatAt, view.Recent = activity.LastActivityAt, activity.HeartbeatAt, activity.Recent
	}
	return &view, nil
}

func projectBotRunningPhase(chat bool, taskID string) string {
	if chat {
		return "replying"
	}
	if taskID != "" {
		return "working"
	}
	return "analyzing"
}
