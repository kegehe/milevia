package app

import (
	"context"
	"encoding/json"
	"sort"
)

// 读取服务端仍可作答的请求，用同一份快照生成历史版本和补页。空列表表示已全部处理。
func (s *Server) pendingInteractionIDs(conversationID string) []string {
	s.mu.Lock()
	ids := make([]string, 0)
	if waiter := s.askForConversationLocked(conversationID); waiter != nil && waiter.pendingEventID != "" {
		ids = append(ids, waiter.pendingEventID)
	}
	for _, waiter := range s.approvals {
		if waiter.conversationID == conversationID && waiter.pendingEventID != "" {
			ids = append(ids, waiter.pendingEventID)
		}
	}
	s.mu.Unlock()
	sort.Strings(ids)
	return ids
}

// 补回历史首页之外仍可处理的交互。分页继续使用普通事件的最早位置。
func (s *Server) pendingInteractionsBefore(ctx context.Context, conversationID string, before conversationPagePosition, ids []string) ([]Event, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	rows, err := s.db.QueryContext(ctx, `
		select e.id,e.run_id,e.type,e.payload,e.created_at
		from events e join runs r on r.id=e.run_id
		where e.conversation_id=? and r.status='running' and e.checkpoint_hidden=0
			and e.id in (select value from json_each(?))
			and (e.created_at<? or (e.created_at=? and e.id<?))
		order by e.created_at,e.id`, conversationID, string(mustJSON(ids)), before.CreatedAt, before.CreatedAt, before.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []Event
	for rows.Next() {
		event := Event{ConversationID: conversationID}
		var payload string
		if err := rows.Scan(&event.ID, &event.RunID, &event.Type, &payload, &event.CreatedAt); err != nil {
			return nil, err
		}
		event.Payload = json.RawMessage(payload)
		events = append(events, event)
	}
	return events, rows.Err()
}
