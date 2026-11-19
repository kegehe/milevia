package app

import (
	"encoding/json"
	"testing"
)

func TestClaudeBackgroundTaskProtocolBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []string
		active bool
	}{
		{"terminal_patch", []string{`{"subtype":"task_started","task_id":"t","is_backgrounded":true}`, `{"subtype":"task_updated","task_id":"t","patch":{"status":"completed"}}`}, false},
		{"killed_patch", []string{`{"subtype":"task_started","task_id":"t","is_backgrounded":true}`, `{"subtype":"task_updated","task_id":"t","patch":{"status":"killed","is_backgrounded":true}}`}, false},
		{"ambient_start", []string{`{"subtype":"task_started","task_id":"t","is_backgrounded":true,"skip_transcript":true}`}, false},
		{"ambient_snapshot", []string{`{"subtype":"background_tasks_changed","tasks":[{"task_id":"watcher","ambient":true}]}`}, false},
		{"hidden_start_stays_hidden_after_patch", []string{`{"subtype":"task_started","task_id":"t","run_id":"001","is_backgrounded":true,"skip_transcript":true}`, `{"subtype":"task_updated","task_id":"t","run_id":"001","patch":{"is_backgrounded":true}}`}, false},
		{"hidden_foreground_start_stays_hidden", []string{`{"subtype":"task_started","task_id":"t","skip_transcript":true}`, `{"subtype":"task_updated","task_id":"t","patch":{"is_backgrounded":true}}`}, false},
		{"ambient_snapshot_stays_hidden_after_patch", []string{`{"subtype":"background_tasks_changed","tasks":[{"task_id":"t","ambient":true}]}`, `{"subtype":"task_updated","task_id":"t","patch":{"is_backgrounded":true}}`}, false},
		{"hidden_start_stays_hidden_after_snapshot", []string{`{"subtype":"task_started","task_id":"t","skip_transcript":true,"is_backgrounded":true}`, `{"subtype":"background_tasks_changed","tasks":[{"task_id":"t"}]}`}, false},
		{"new_execution_resets_hidden_flag", []string{`{"subtype":"task_started","task_id":"t","run_id":"001","skip_transcript":true,"is_backgrounded":true}`, `{"subtype":"task_started","task_id":"t","run_id":"002","is_backgrounded":true}`}, true},
		{"restored_task_ignores_old_notification", []string{`{"subtype":"task_started","task_id":"t","run_id":"002","is_backgrounded":true}`, `{"subtype":"task_notification","task_id":"t","run_id":"001","status":"completed"}`}, true},
		{"restored_task_ignores_unversioned_notification", []string{`{"subtype":"task_started","task_id":"t","run_id":"002","is_backgrounded":true}`, `{"subtype":"task_notification","task_id":"t","status":"completed"}`}, true},
		{"restored_task_finishes", []string{`{"subtype":"task_started","task_id":"t","run_id":"002","is_backgrounded":true}`, `{"subtype":"task_notification","task_id":"t","run_id":"002","status":"completed"}`}, false},
		{"late_patch_does_not_revive_task", []string{`{"subtype":"task_started","task_id":"t","run_id":"002","is_backgrounded":true}`, `{"subtype":"task_notification","task_id":"t","run_id":"002","status":"completed"}`, `{"subtype":"task_updated","task_id":"t","run_id":"001","patch":{"is_backgrounded":true}}`}, false},
		{"same_run_patch_does_not_revive_task", []string{`{"subtype":"task_started","task_id":"t","run_id":"002","is_backgrounded":true}`, `{"subtype":"task_notification","task_id":"t","run_id":"002","status":"completed"}`, `{"subtype":"task_updated","task_id":"t","run_id":"002","patch":{"is_backgrounded":true}}`}, false},
		{"new_run_can_resume_completed_task", []string{`{"subtype":"task_started","task_id":"t","run_id":"001","is_backgrounded":true}`, `{"subtype":"task_notification","task_id":"t","run_id":"001","status":"completed"}`, `{"subtype":"task_started","task_id":"t","run_id":"002","is_backgrounded":true}`}, true},
		{"legacy_start_can_resume_completed_task", []string{`{"subtype":"task_started","task_id":"t","is_backgrounded":true}`, `{"subtype":"task_notification","task_id":"t","status":"completed"}`, `{"subtype":"task_started","task_id":"t","is_backgrounded":true}`}, true},
		{"snapshot_does_not_revive_completed_run", []string{`{"subtype":"task_started","task_id":"t","run_id":"002","is_backgrounded":true}`, `{"subtype":"task_notification","task_id":"t","run_id":"002","status":"completed"}`, `{"subtype":"background_tasks_changed","tasks":[{"task_id":"t","run_id":"002"}]}`}, false},
		{"stale_snapshot_keeps_new_run", []string{`{"subtype":"task_started","task_id":"t","run_id":"002","is_backgrounded":true}`, `{"subtype":"background_tasks_changed","tasks":[{"task_id":"t","run_id":"001","status":"completed"}]}`}, true},
		{"null_snapshot_is_not_empty", []string{`{"subtype":"task_started","task_id":"t","is_backgrounded":true}`, `{"subtype":"background_tasks_changed","tasks":null}`}, true},
		{"partial_invalid_snapshot_keeps_tracking", []string{`{"subtype":"task_started","task_id":"t","is_backgrounded":true}`, `{"subtype":"background_tasks_changed","tasks":[{"task_id":"other","status":"completed"},{"description":"unknown"}]}`}, true},
		{"empty_snapshot_finishes", []string{`{"subtype":"task_started","task_id":"t","is_backgrounded":true}`, `{"subtype":"background_tasks_changed","tasks":[]}`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tasks claudeBackgroundTaskMap
			for _, raw := range tc.events {
				var event struct {
					Subtype string `json:"subtype"`
				}
				if err := json.Unmarshal([]byte(raw), &event); err != nil {
					t.Fatal(err)
				}
				tasks, _ = updateClaudeBackgroundTasks(tasks, event.Subtype, json.RawMessage(raw))
			}
			if tasks.hasActive() != tc.active {
				t.Fatalf("活动任务=%t，预期=%t", tasks.hasActive(), tc.active)
			}
		})
	}
}
