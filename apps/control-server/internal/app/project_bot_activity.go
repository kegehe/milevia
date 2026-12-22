package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	TurnID         string                  `json:"turnId"`
	TurnState      string                  `json:"turnState"`
	Failed         bool                    `json:"failed,omitempty"`
	Phase          string                  `json:"phase"`
	Action         string                  `json:"action,omitempty"`
	TaskID         string                  `json:"taskId,omitempty"`
	StartedAt      time.Time               `json:"startedAt"`
	LastActivityAt *time.Time              `json:"lastActivityAt,omitempty"`
	HeartbeatAt    *time.Time              `json:"heartbeatAt,omitempty"`
	FinishedAt     *time.Time              `json:"finishedAt,omitempty"`
	Recent         []projectBotAction      `json:"recent,omitempty"`
	Usage          *claudeResultTokenUsage `json:"usage,omitempty"`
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
	mu       sync.Mutex
	value    projectBotActivity
	base     projectBotAction
	actions  map[uint64]projectBotAction
	sequence uint64
	dirty    bool
}

func (b *projectBotRuntime) activityFor(chat bool) *projectBotLiveActivity {
	if chat {
		return &b.chatActivity
	}
	return &b.activity
}

func (s *Server) monitorProjectBotTurn(ctx context.Context, turn projectBotTurn) func() {
	live := s.projectBot.activityFor(turn.chat())
	now := time.Now().UTC()
	live.mu.Lock()
	live.value = projectBotActivity{TurnID: turn.ID, Phase: "starting", TaskID: turn.TaskID, HeartbeatAt: &now, LastActivityAt: &now}
	live.base = projectBotAction{Phase: "starting", TaskID: turn.TaskID}
	live.actions = make(map[uint64]projectBotAction)
	live.dirty = false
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
	live := s.projectBot.activityFor(chat)
	live.mu.Lock()
	defer live.mu.Unlock()
	if turnID == "" || live.value.TurnID != turnID {
		return projectBotActivity{}, false
	}
	value := live.value
	value.Recent = append([]projectBotAction(nil), value.Recent...)
	return value, true
}

// updateProjectBotActivity tracks overlapping tool calls by token. When one
// exits, the most recent remaining action still describes work in progress.
func (s *Server) updateProjectBotActivity(turn projectBotTurn, update func(*projectBotLiveActivity, time.Time)) {
	if s.projectBot == nil {
		return
	}
	live := s.projectBot.activityFor(turn.chat())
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
	case "report", "accept_task", "share_results":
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
