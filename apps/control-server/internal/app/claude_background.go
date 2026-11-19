package app

import (
	"encoding/json"
	"strings"
)

type claudeBackgroundTask struct {
	runID   string
	active  bool
	settled bool
	// 常驻/隐藏属性属于这次任务执行，后续 patch 通常不会重复携带。
	excluded bool
}

type claudeBackgroundTaskMap map[string]claudeBackgroundTask

func (tasks claudeBackgroundTaskMap) hasActive() bool {
	for _, task := range tasks {
		if task.active {
			return true
		}
	}
	return false
}

// 官方协议按 task_id + run_id 标识任务的一次执行；恢复后的旧通知不得结束新执行。
// 一旦读过 run_id，无版本事件也不能覆盖它。终态记录保留到回合收尾，拦住迟到更新。
func olderClaudeTaskRun(previous claudeBackgroundTask, incoming string) bool {
	return previous.runID != "" && (incoming == "" || incoming < previous.runID)
}

func backgroundTaskSettled(status string) bool {
	switch status {
	case "completed", "failed", "stopped", "cancelled", "killed":
		return true
	}
	return false
}

// changed=false 表示没有可采纳的任务信息，不能把缺字段或格式不符的快照解释成空列表。
func updateClaudeBackgroundTasks(tasks claudeBackgroundTaskMap, subtype string, payload json.RawMessage) (claudeBackgroundTaskMap, bool) {
	switch subtype {
	case "task_started", "task_updated", "task_notification", "task_progress", "background_tasks_changed":
	default:
		return tasks, false
	}
	var event struct {
		TaskID         string `json:"task_id"`
		RunID          string `json:"run_id"`
		IsBackgrounded *bool  `json:"is_backgrounded"`
		Ambient        bool   `json:"ambient"`
		SkipTranscript bool   `json:"skip_transcript"`
		Patch          struct {
			Status         string `json:"status"`
			IsBackgrounded *bool  `json:"is_backgrounded"`
		} `json:"patch"`
		Tasks *[]struct {
			TaskID         string `json:"task_id"`
			ID             string `json:"id"`
			RunID          string `json:"run_id"`
			Status         string `json:"status"`
			IsBackgrounded *bool  `json:"is_backgrounded"`
			Ambient        bool   `json:"ambient"`
			SkipTranscript bool   `json:"skip_transcript"`
		} `json:"tasks"`
	}
	if json.Unmarshal(payload, &event) != nil {
		return tasks, false
	}
	if subtype == "background_tasks_changed" {
		if event.Tasks == nil {
			return tasks, false
		}
		// 先构造副本，解析失败时原跟踪保持不变。快照缺席项结束，但保留执行版本。
		next := make(claudeBackgroundTaskMap, len(tasks))
		for id, task := range tasks {
			task.active = false
			next[id] = task
		}
		for _, task := range *event.Tasks {
			id := strings.TrimSpace(task.TaskID)
			if id == "" {
				id = strings.TrimSpace(task.ID)
			}
			if id == "" {
				return tasks, false
			}
			if previous, ok := tasks[id]; ok && (olderClaudeTaskRun(previous, task.RunID) || (previous.settled && previous.runID == task.RunID)) {
				next[id] = previous
				continue
			}
			excluded := task.Ambient || task.SkipTranscript
			if previous, ok := tasks[id]; ok && previous.runID == task.RunID {
				excluded = excluded || previous.excluded
			}
			next[id] = claudeBackgroundTask{
				runID:    task.RunID,
				active:   !excluded && !backgroundTaskSettled(task.Status) && (task.IsBackgrounded == nil || *task.IsBackgrounded),
				settled:  backgroundTaskSettled(task.Status),
				excluded: excluded,
			}
		}
		return next, true
	}
	id := strings.TrimSpace(event.TaskID)
	if id == "" {
		return tasks, false
	}
	previous, known := tasks[id]
	if olderClaudeTaskRun(previous, event.RunID) {
		return tasks, false
	}
	if subtype == "task_progress" {
		return tasks, known && previous.active && event.RunID == previous.runID
	}
	backgrounded := event.IsBackgrounded
	if subtype == "task_updated" {
		backgrounded = event.Patch.IsBackgrounded
	}
	terminal := subtype == "task_notification" || backgroundTaskSettled(event.Patch.Status)
	if known && previous.settled && event.RunID == previous.runID && !terminal && !(subtype == "task_started" && event.RunID == "") {
		return tasks, false
	}
	sameExecution := known && event.RunID == previous.runID && !(subtype == "task_started" && event.RunID == "" && previous.settled)
	if !terminal && backgrounded == nil && subtype != "task_started" && !sameExecution {
		// 普通状态/说明更新不能凭空创建后台任务。
		return tasks, false
	}
	active := false
	excluded := event.Ambient || event.SkipTranscript
	if sameExecution {
		active = previous.active
		excluded = excluded || previous.excluded
	}
	if backgrounded != nil {
		active = *backgrounded
	}
	if terminal || excluded {
		active = false
	}
	if tasks == nil {
		tasks = make(claudeBackgroundTaskMap)
	}
	tasks[id] = claudeBackgroundTask{runID: event.RunID, active: active, settled: terminal, excluded: excluded}
	return tasks, true
}
