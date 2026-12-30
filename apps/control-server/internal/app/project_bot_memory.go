package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const projectBotContinuityPrompt = `memories 是当前对话保存的摘要和决定，最新用户原话优先。olderConversationExcerpts 是移出近期窗口且尚未纳入摘要范围的消息。它非空或确认了重要约束和决定时，回答前调用 save_summary 保存更新后的简明摘要，注明关键来源消息编号。特别重要的用户确认项也可调用 remember_decision。引用早期讨论且摘要不够时，先使用 find_conversation_history 核对原话。明确交办看板任务时，用消息引用的 taskId 或 find_board_tasks 的 ID 作为 boardTaskId。明确指定验证命令时，用 check_environment 检查对应工具，并报告发现的缺项。用户要求应用成果时用 apply_results，按回执说明预检或确认结果。`

type projectBotMemory struct {
	Kind         string             `json:"kind"`
	Text         string             `json:"text"`
	SourceEvent  int64              `json:"sourceEvent"`
	Dependencies []projectMemoryRef `json:"-"`
}

func saveProjectBotMemory(ctx context.Context, tx *sql.Tx, assignmentID, action string, messageID int64, body string, refs ...[]projectMemoryRef) (string, error) {
	kind, response := "decision", "已保存这条决定"
	if action == "save_summary" {
		kind, response = "summary", "已更新对话摘要"
		if _, err := tx.ExecContext(ctx, `delete from project_bot_memories where assignment_id=? and kind='summary' and source_event<=?`, assignmentID, messageID); err != nil {
			return "", err
		}
	}
	now := time.Now().UTC()
	body = redactAgentText(body)
	result, err := tx.ExecContext(ctx, `insert into project_bot_memories(assignment_id,kind,text,source_event,created_at,updated_at)
select ?,?,?,?,?,? where not exists(select 1 from project_bot_memories where assignment_id=? and kind=?
and ((kind='summary' and source_event>?) or (kind='decision' and text=?)))`,
		assignmentID, kind, body, messageID, now, now, assignmentID, kind, messageID, body)
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if n > 0 && len(refs) > 0 && len(refs[0]) > 0 {
		id, err := result.LastInsertId()
		if err != nil {
			return "", err
		}
		for _, ref := range refs[0] {
			if _, err := tx.ExecContext(ctx, `insert into project_bot_memory_dependencies(memory_id,note_id,version,epoch) values(?,?,?,?)`, id, ref.ID, ref.Version, ref.Epoch); err != nil {
				return "", err
			}
		}
	}
	if kind == "summary" {
		n, err := result.RowsAffected()
		if err != nil {
			return "", err
		}
		if n == 0 {
			return "已保留覆盖更新消息的对话摘要", nil
		}
	}
	return response, nil
}

func (b *projectBotBridge) findProjectBotHistory(ctx context.Context, query string) (string, error) {
	query = strings.TrimSpace(query)
	if !botTextOK(query, 160) {
		return "", errors.New("请提供历史关键词")
	}
	rows, err := b.server.db.QueryContext(ctx, `select kind,text,source,refs from (
select kind,text,id as source,memory_dependencies as refs from project_bot_events where assignment_id=? and id<=? and kind in ('chat','bot','ask','work','code','answer','chat_answer')
union all select kind,text,source_event as source,`+projectMemoryDependenciesJSON+` as refs from project_bot_memories m where assignment_id=? and source_event<=? and `+projectMemoryDependenciesValid+`)
where instr(lower(text),lower(?))>0 order by source desc limit 12`, b.turn.Assignment.ID, b.turn.ChatThrough, b.turn.Assignment.ID, b.turn.ChatThrough, query)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	items := []projectBotMemory{}
	for rows.Next() {
		var item projectBotMemory
		var refs string
		if err := rows.Scan(&item.Kind, &item.Text, &item.SourceEvent, &refs); err != nil {
			return "", err
		}
		if err := json.Unmarshal([]byte(refs), &item.Dependencies); err != nil {
			continue
		}
		item.Text = truncateBotRunes(redactAgentText(item.Text), 1200)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	rows.Close()
	raw, err := json.Marshal(b.useProjectMemoryHistory(ctx, items))
	return string(raw), err
}

func projectBotOlderMessages(ctx context.Context, q projectBotQueryer, assignmentID string, summarizedThrough, through int64) ([]projectBotMemory, error) {
	rows, err := q.QueryContext(ctx, `select kind,text,id,memory_dependencies from project_bot_events
 where assignment_id=? and id>? and id<=? and kind in ('chat','bot','ask','work','code','answer','chat_answer')
 order by id desc limit 12 offset 8`, assignmentID, summarizedThrough, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var messages []projectBotMemory
	for rows.Next() {
		var item projectBotMemory
		var refs string
		if err := rows.Scan(&item.Kind, &item.Text, &item.SourceEvent, &refs); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(refs), &item.Dependencies); err != nil {
			continue
		}
		item.Text = truncateBotRunes(redactAgentText(item.Text), 460)
		messages = append(messages, item)
	}
	return messages, rows.Err()
}
