package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

func projectBotPromptTasks(tasks []projectBotTask) []projectBotTask {
	slices.SortStableFunc(tasks, func(left, right projectBotTask) int { return cmp.Compare(right.sequence, left.sequence) })
	needed := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		if task.State != "done" && task.State != "cancelled" {
			for _, id := range task.DependsOn {
				needed[id] = true
			}
		}
	}
	older := 0
	return slices.DeleteFunc(tasks, func(task projectBotTask) bool {
		if needed[task.ID] || (task.State != "done" && task.State != "cancelled") {
			return false
		}
		older++
		return older > 16
	})
}

type projectBotChatAction struct {
	MessageID         int64
	TaskID            string
	QuestionID        string
	Control           string
	Title             string
	Text              string
	Kind              string
	Priority          *int
	Dependencies      []string
	CargoTest         []string                    `json:",omitempty"`
	BoardTaskID       string                      `json:",omitempty"`
	Acceptance        []projectBotAcceptanceCheck `json:",omitempty"`
	requireAcceptance bool
}

type projectBotChatReceipt struct {
	MessageID int64  `json:"messageId"`
	Action    string `json:"action"`
	Response  string `json:"response"`
}

func projectBotChatReceipts(ctx context.Context, tx *sql.Tx, a projectBotAssignment, through int64) ([]projectBotChatReceipt, error) {
	rows, err := tx.QueryContext(ctx, `select e.id,substr(r.action_key,1,instr(r.action_key,':')-1),r.response from project_bot_events e
join project_bot_chat_actions r on r.message_id=e.id where e.assignment_id=? and e.id>? and e.id<=? and e.kind='chat'
group by e.id,substr(r.action_key,1,instr(r.action_key,':')-1),r.response order by e.id,min(r.rowid)`, a.ID, a.chatCursor, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var receipts []projectBotChatReceipt
	for rows.Next() {
		var item projectBotChatReceipt
		if err := rows.Scan(&item.MessageID, &item.Action, &item.Response); err != nil {
			return nil, err
		}
		receipts = append(receipts, item)
	}
	return receipts, rows.Err()
}

const (
	projectBotTaskCreated         = "已安排任务 "
	projectBotChatOrderKey        = "update_task:order:"
	projectBotChatRequirementsKey = "update_task:requirements:"
	projectBotChatPriorityKey     = "update_task:priority:"
	projectBotChatDependenciesKey = "update_task:dependencies:"
)

func projectBotChatActionKey(action string, input projectBotChatAction) string {
	switch action {
	case "answer_question":
		return action + ":" + input.QuestionID
	case "ask":
		return action + ":" + input.TaskID
	case "control_work":
		return action + ":" + input.TaskID + ":" + input.Control
	default:
		return projectBotLegacyChatActionKey(action, input)
	}
}

// A model can issue a combined update or separate calls for each field. Track
// each field once per user message and task so either form can be retried.
func projectBotRemainingChatUpdate(ctx context.Context, tx *sql.Tx, input *projectBotChatAction) ([]string, string, error) {
	taskID := input.TaskID
	requirements, priority, dependencies := projectBotChatRequirementsKey+taskID, projectBotChatPriorityKey+taskID, projectBotChatDependenciesKey+taskID
	legacyOrder := projectBotChatOrderKey + taskID
	legacyPayload := projectBotLegacyChatActionKey("update_task", *input)
	rows, err := tx.QueryContext(ctx, `select action_key,response from project_bot_chat_actions
where message_id=? and action_key in (?,?,?,?,?) order by rowid`, input.MessageID, requirements, priority, dependencies, legacyOrder, legacyPayload)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var previous string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key, &previous); err != nil {
			return nil, "", err
		}
		switch key {
		case legacyPayload:
			return nil, previous, nil
		case requirements:
			input.Text = ""
		case priority:
			input.Priority = nil
		case dependencies:
			input.Dependencies = nil
		case legacyOrder:
			input.Priority, input.Dependencies = nil, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var keys []string
	if strings.TrimSpace(input.Text) != "" {
		keys = append(keys, requirements)
	}
	if input.Priority != nil {
		keys = append(keys, priority)
	}
	if input.Dependencies != nil {
		keys = append(keys, dependencies)
	}
	return keys, previous, nil
}

func projectBotTaskChangedByChat(ctx context.Context, tx *sql.Tx, a projectBotAssignment, taskID, title, kind string, after int64) (bool, error) {
	// Creation receipts identify the new task in the response because the task
	// ID does not exist when the action key is computed.
	var changed bool
	err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_tasks t
join project_bot_events e on e.assignment_id=t.assignment_id join project_bot_chat_actions r on r.message_id=e.id
where t.assignment_id=? and e.kind='chat' and e.id>?
and (t.id=? or (?='' and t.title=? collate nocase and t.kind=?))
and (r.action_key in (?||t.id,?||t.id,?||t.id,?||t.id,
'control_work:'||t.id||':pause','control_work:'||t.id||':resume','control_work:'||t.id||':stop')
or (r.action_key glob 'create_task:*' and r.response=?||t.id)
or exists(select 1 from project_bot_questions q where q.assignment_id=t.assignment_id and q.task_id=t.id and r.action_key='answer_question:'||q.id)))`,
		a.ID, after, taskID, taskID, title, kind, projectBotChatOrderKey, projectBotChatRequirementsKey,
		projectBotChatPriorityKey, projectBotChatDependenciesKey, projectBotTaskCreated).Scan(&changed)
	return changed, err
}

func projectBotLegacyChatActionKey(action string, input projectBotChatAction) string {
	raw, _ := json.Marshal(input)
	sum := sha256.Sum256(raw)
	return action + ":" + hex.EncodeToString(sum[:])
}

func projectBotPendingMessages(ctx context.Context, tx *sql.Tx, a projectBotAssignment, through int64) ([]projectBotEvent, error) {
	rows, err := tx.QueryContext(ctx, `select id,kind,text,task_id,at from project_bot_events
where assignment_id=? and kind='chat' and id>? and id<=? order by id`, a.ID, a.chatCursor, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var messages []projectBotEvent
	messageIndex := map[int64]int{}
	for rows.Next() {
		var message projectBotEvent
		if err := rows.Scan(&message.ID, &message.Kind, &message.Text, &message.TaskID, &message.At); err != nil {
			return nil, err
		}
		messageIndex[message.ID] = len(messages)
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil || len(messages) == 0 {
		return messages, err
	}
	rows.Close()
	// References are appended in the same transaction, immediately after the
	// originating message. Use that ordering for both new and existing history.
	const userKinds = `kind in ('chat','ask','work','code','answer')`
	refs, err := tx.QueryContext(ctx, `select ref.task_id,ref.text,(
select m.id from project_bot_events m where m.assignment_id=ref.assignment_id and m.id<ref.id and `+userKinds+` order by m.id desc limit 1)
from project_bot_events ref where ref.assignment_id=? and ref.kind='task_reference' and ref.id>?
and ref.id<coalesce((select min(id) from project_bot_events where assignment_id=ref.assignment_id and id>? and `+userKinds+`),9223372036854775807)
order by ref.id`, a.ID, a.chatCursor, through)
	if err != nil {
		return nil, err
	}
	defer refs.Close()
	for refs.Next() {
		var ref projectBotTaskReference
		var source sql.NullInt64
		if err := refs.Scan(&ref.TaskID, &ref.Text, &source); err != nil {
			return nil, err
		}
		if index, ok := messageIndex[source.Int64]; source.Valid && ok {
			messages[index].References = append(messages[index].References, ref)
		}
	}
	if err := refs.Err(); err != nil {
		return nil, err
	}
	refs.Close()
	return messages, attachProjectBotMedia(ctx, tx, a.ID, messages)
}

func projectBotHasPendingChat(ctx context.Context, q sqlQueryer, a projectBotAssignment) (bool, error) {
	return projectBotHasChatAfter(ctx, q, a.ID, a.chatCursor)
}

func projectBotHasChatAfter(ctx context.Context, q sqlQueryer, assignment string, cursor int64) (bool, error) {
	var pending bool
	err := q.QueryRowContext(ctx, `select exists(select 1 from project_bot_events where assignment_id=? and kind='chat' and id>?)`,
		assignment, cursor).Scan(&pending)
	return pending, err
}

func projectBotHasPendingInstructions(ctx context.Context, q projectBotQueryer, a projectBotAssignment) (bool, error) {
	// Task references are stored immediately after their source message in the
	// same transaction. A status-like message with a reference still needs chat.
	rows, err := q.QueryContext(ctx, `select e.text,coalesce((select n.kind='task_reference' from project_bot_events n
where n.assignment_id=e.assignment_id and n.id>e.id order by n.id limit 1),0)
from project_bot_events e where e.assignment_id=? and e.kind='chat' and e.id>? order by e.id`, a.ID, a.chatCursor)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var message string
		var hasReference bool
		if err := rows.Scan(&message, &hasReference); err != nil {
			return false, err
		}
		if !projectBotReadOnlyQuery(a.Revision, message, hasReference) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func projectBotReadOnlyQuery(revision, message string, hasReference bool) bool {
	return !hasReference && (projectBotProgressQuestion(message) ||
		strings.HasPrefix(revision, projectBotFolderPrefix) && projectBotFolderDriftQuestion(message))
}

func projectBotFolderDriftQuestion(message string) bool {
	message = strings.TrimRight(strings.TrimSpace(message), "？?。")
	return message == "检查目录变化" || message == "原目录有变化吗"
}

func projectBotProgressQuestion(message string) bool {
	switch strings.TrimSpace(strings.TrimRight(strings.TrimSpace(message), "？?。")) {
	case "进度", "查进度", "查一下进度", "进度怎么样了", "现在进度怎么样了", "现在什么进度", "目前进度如何",
		"做到哪了", "做到哪一步了", "现在做到哪了", "现在做到哪一步了":
		return true
	default:
		return false
	}
}

// Use stored facts only when every message is a standalone progress question.
func projectBotSimpleProgress(detail projectBotDetail, messages []projectBotEvent) (string, bool) {
	if len(messages) == 0 {
		return "", false
	}
	for _, message := range messages {
		if len(message.References) != 0 || len(message.Media) != 0 || !projectBotProgressQuestion(message.Text) {
			return "", false
		}
	}
	done, total := 0, 0
	var title string
	for _, task := range detail.Tasks {
		if task.State != "cancelled" {
			total++
		}
		if task.State == "done" {
			done++
		}
		if detail.Activity != nil && detail.Activity.TaskID == task.ID {
			title = redactAgentText(task.Title)
		}
	}
	var summary string
	switch detail.Assignment.State {
	case "stopping", "stop_uncertain":
		summary = "已请求停止，正在等待 Agent 退出。"
	case "uncertain":
		summary = "尚未确认 Agent 进程退出。"
	case "stopped":
		summary = "当前工作已停止。"
	case "paused":
		summary = "当前工作已暂停。"
		if detail.CheckExitPending {
			summary += "正在确认验证进程是否退出。"
		} else if detail.WorkActive {
			summary = "已暂停派发，当前 Agent 正在收口。"
		}
	}
	if summary == "" && detail.CheckExitPending {
		summary = "正在确认验证进程是否退出。"
	}
	if summary == "" && detail.WorkActive {
		activity := detail.Activity
		switch {
		case activity == nil || activity.TurnState == "unknown" || activity.HeartbeatAt == nil && time.Since(activity.StartedAt) > 18*time.Second || activity.HeartbeatAt != nil && time.Since(*activity.HeartbeatAt) > 18*time.Second:
			summary = "运行状态暂待确认。"
		case activity.Action != "":
			summary = "当前动作：「" + activity.Action + "」。"
		case activity.TurnState == "starting":
			summary = "Agent 正在启动。"
		default:
			summary = "Agent 正在执行。"
		}
		if title != "" {
			summary = "任务「" + title + "」。" + summary
		}
	}
	if summary == "" {
		if detail.Queued {
			summary = "工作正在等待执行。"
		} else {
			summary = "当前没有正在执行的工作。"
		}
	}
	if total > 0 {
		summary += fmt.Sprintf("已完成 %d/%d 项任务。", done, total)
	}
	if len(detail.Questions) > 0 {
		summary += fmt.Sprintf("有 %d 个问题等你回答。", len(detail.Questions))
	}
	return summary, true
}

var errProjectBotPendingChat = errors.New("用户有新消息。请结束本轮，保留现有草稿和检查，由 Bot 先处理消息")

func (b *projectBotBridge) applyChatTool(ctx context.Context, action string, input projectBotChatAction) (string, error) {
	return b.applyProjectBotTool(ctx, action, input, true)
}

func projectBotChatControl(ctx context.Context, tx *sql.Tx, a projectBotAssignment, taskID, action string, messageID int64) (string, error) {
	if taskID != "" {
		var state string
		var active, checking bool
		if err := tx.QueryRowContext(ctx, `select t.state,exists(select 1 from project_bot_turns where id in (?,?) and task_id=t.id),
exists(select 1 from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id where c.task_id=t.id and k.state in ('running','unknown'))
from project_bot_tasks t where t.assignment_id=? and t.id=?`, a.active, a.peer, a.ID, taskID).Scan(&state, &active, &checking); err != nil {
			return "", err
		}
		var next, reply string
		switch {
		case action == "pause" && (state == "running" || state == "reported"):
			next, reply = "pausing", "已请求暂停该任务，正在等待 Agent 退出"
		case action == "stop" && active && state != "done" && state != "cancelled" && state != "cancelling":
			next, reply = "cancelling", "已请求停止该任务，正在等待 Agent 退出"
		case action == "stop" && checking && state != "done" && state != "cancelled" && state != "cancelling":
			next, reply = "cancelling", "已请求停止该任务，正在等待当前检查退出"
		case action == "pause" && (state == "queued" || state == "review" || state == "waiting"):
			next, reply = "paused_"+state, "已暂停该任务"
			if checking {
				reply = "已暂停后续工作，当前检查正在收口"
			}
		case action == "resume" && state == "paused_queued":
			next, reply = "queued", "该任务已恢复排队"
		case action == "resume" && state == "blocked" && !active && !checking:
			next, reply = "queued", "原任务已重新排队，将沿用已保存的进度和草稿"
		case action == "resume" && state == "paused_review":
			next, reply = "review", "该任务已恢复复核"
		case action == "resume" && state == "paused_waiting":
			next, reply = "waiting", "该任务已恢复等待答复"
		case action == "stop" && state != "done" && state != "cancelling":
			next, reply = "cancelled", "该任务已停止，草稿已保留"
		default:
			return "", errors.New("该任务的当前状态无法执行此操作")
		}
		if action == "stop" {
			if _, err := tx.ExecContext(ctx, `update project_bot_questions set closed=1 where assignment_id=? and task_id=? and closed=0`, a.ID, taskID); err != nil {
				return "", err
			}
		}
		if _, err := tx.ExecContext(ctx, `update project_bot_tasks set state=? where assignment_id=? and id=?`, next, a.ID, taskID); err != nil {
			return "", err
		}
		return reply, appendProjectBotEvent(ctx, tx, a.ID, "status", reply, taskID)
	}
	var next, reply string
	switch action {
	case "pause":
		if a.State == "stopped" {
			return "", errors.New("当前工作已经停止")
		}
		next, reply = "paused", "已暂停当前对话里的工作"
		if a.active != "" {
			reply = "已暂停派发，当前 Agent 会先结束本轮"
		}
	case "resume":
		if a.State == "stopped" {
			return "", errors.New("此前的任务已停止。请说明要重新安排哪项工作")
		}
		next, reply = "open", "已恢复当前对话里的工作"
	case "stop":
		return "已请求停止当前工作，正在等待 Agent 退出", stopProjectBotTx(ctx, tx, a, messageID)
	default:
		return "", errors.New("未知操作")
	}
	if _, err := tx.ExecContext(ctx, `update project_bot_assignments set state=?,turns=0,coord=case when ? then 0 else coord end,work=case when ? then 0 else work end where id=?`,
		next, next == "stopped", next == "stopped", a.ID); err != nil {
		return "", err
	}
	return reply, appendProjectBotEvent(ctx, tx, a.ID, "status", reply, "")
}

func cancelProjectBotPendingTasks(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `update project_bot_tasks set state='cancelled' where assignment_id=? and state in ('queued','waiting','review','blocked','paused_queued','paused_review','paused_waiting','pausing','cancelling')`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `update project_bot_questions set closed=1 where assignment_id=? and closed=0`, id)
	return err
}

func shareProjectBotResults(ctx context.Context, tx *sql.Tx, a projectBotAssignment) (string, error) {
	if a.Result == 0 {
		return "", errors.New("当前还没有通过复核并采纳的代码成果")
	}
	ready, err := projectBotDeliveryReady(ctx, tx, a)
	if err != nil {
		return "", err
	}
	reply := fmt.Sprintf("当前可交付第 %d 版成果。", a.Result)
	if !ready {
		reply = fmt.Sprintf("第 %d 版候选可下载，组合验收尚未完成。", a.Result)
	}
	_, err = tx.ExecContext(ctx, `insert into project_bot_events(assignment_id,kind,text,at,result_version) values(?,'artifact',?,?,?)`, a.ID, reply, time.Now().UTC(), a.Result)
	return reply, err
}

func (b *projectBotBridge) findBoardTasks(ctx context.Context, search string) (string, error) {
	search = strings.TrimSpace(search)
	if search != "" && !botTextOK(search, 160) {
		return "", errors.New("任务搜索文字无效")
	}
	rows, err := b.server.db.QueryContext(ctx, `select id,title,description,status from tasks
where project_id=? and (?='' or instr(lower(title),lower(?))>0 or instr(lower(description),lower(?))>0)
order by updated_at desc,id limit 12`, b.turn.Assignment.ProjectID, search, search, search)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type boardTask struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Status      string `json:"status"`
	}
	tasks := []boardTask{}
	for rows.Next() {
		var task boardTask
		if err := rows.Scan(&task.ID, &task.Title, &task.Description, &task.Status); err != nil {
			return "", err
		}
		task.Title = truncateBotRunes(redactAgentText(task.Title), 150)
		task.Description = truncateBotRunes(redactAgentText(task.Description), 1600)
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(tasks)
	return string(raw), err
}

func (b *projectBotBridge) findPreviousWork(ctx context.Context, search string) (string, error) {
	search = strings.TrimSpace(search)
	if !botTextOK(search, 160) {
		return "", errors.New("请填写要查找的任务标题")
	}
	rows, err := b.server.db.QueryContext(ctx, `select id,title,instruction,state,report,report_dependencies from project_bot_tasks
where assignment_id=? and instr(lower(title),lower(?))>0 order by rowid desc limit 12`, b.turn.Assignment.ID, search)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	tasks := []projectBotTask{}
	for rows.Next() {
		var task projectBotTask
		if err := rows.Scan(&task.ID, &task.Title, &task.Instruction, &task.State, &task.Report, &task.reportDependencies); err != nil {
			return "", err
		}
		task.Report = truncateBotRunes(task.Report, 2000)
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	// Release the single SQLite connection before validating report sources.
	if err := rows.Close(); err != nil {
		return "", err
	}
	lookup, cancel := context.WithTimeout(ctx, projectMemorySnapshotTimeout)
	defer cancel()
	filterProjectBotReports(tasks, b.projectMemoryReplayFilter(lookup))
	raw, err := json.Marshal(tasks)
	return string(raw), err
}
