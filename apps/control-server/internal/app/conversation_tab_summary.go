package app

import (
	"context"
	"database/sql"
)

// 标签按整轮执行判断状态，未读位置只跟踪已持久化的主会话助手回复。
type conversationTabSummary struct {
	Title          string                    `json:"title"`
	AgentID        string                    `json:"agentId"`
	Phase          string                    `json:"phase"`
	QueuedCount    int                       `json:"queuedCount"`
	LatestReply    *conversationPagePosition `json:"latestReply,omitempty"`
	HasUnreadReply bool                      `json:"hasUnreadReply"`
}

func (s *Server) conversationTabSummary(ctx context.Context, cursor conversationActivityCursor) (*conversationTabSummary, error) {
	var tab conversationTabSummary
	var lifecycle, lastStatus, runningID string
	var replyID sql.NullString
	var replyAt sql.NullTime
	// 同一份快照中读取回合与回复。回退时也需隐藏没有生成检查点的后续回合。
	err := s.db.QueryRowContext(ctx, `
		select c.title,c.agent_id,c.status,
			coalesce((select id from runs where conversation_id=c.id and status='running' order by created_at desc limit 1),''),
			(select count(*) from runs where conversation_id=c.id and status='queued'),
			coalesce((select r.status from runs r where r.conversation_id=c.id
				and `+visibleConversationRunSQL+`
				order by r.completed_at desc,r.created_at desc,r.rowid desc limit 1),'idle'),
			m.id,m.created_at
		from conversations c
		left join messages m on m.rowid=(
			select reply.rowid from messages reply where reply.conversation_id=c.id
				and reply.role='assistant' and reply.parent_tool_use_id='' and reply.checkpoint_hidden=0
				and (c.checkpoint_hidden_after is null or reply.created_at<=c.checkpoint_hidden_after or reply.created_at>c.checkpoint_rewound_at)
				and (reply.content<>'' or (reply.parts<>'[]' and json_extract(reply.parts,'$[0].artifact.id') is not null
					and json_extract(reply.parts,'$[0].toolUseId') is null))
			order by reply.created_at desc,reply.id desc limit 1)
		where c.id=?`, cursor.ConversationID).Scan(&tab.Title, &tab.AgentID, &lifecycle, &runningID, &tab.QueuedCount, &lastStatus, &replyID, &replyAt)
	if err != nil {
		return nil, err
	}
	if replyID.Valid && replyAt.Valid {
		tab.LatestReply = &conversationPagePosition{ID: replyID.String, CreatedAt: replyAt.Time}
		// 以已读位置计算蓝点。回退后只保留仍可见的未读回复。
		tab.HasUnreadReply = cursor.After == nil || replyAt.Time.After(cursor.After.CreatedAt) ||
			(replyAt.Time.Equal(cursor.After.CreatedAt) && replyID.String > cursor.After.ID)
	}

	switch {
	case lifecycle == "archived":
		tab.Phase = "archived"
	case runningID != "":
		tab.Phase = s.runningTabPhase(cursor.ConversationID, runningID)
	case s.finalizingRunIDForConversation(cursor.ConversationID) != "":
		tab.Phase = "finalizing"
	case tab.QueuedCount > 0:
		tab.Phase = "queued"
	default:
		tab.Phase = lastStatus
	}
	return &tab, nil
}

// 只认仍能作答的等待项。旧 pending 事件可能跨进程残留，或已在历史分页之外解决。
func (s *Server) runningTabPhase(conversationID, runID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if waiter := s.askForConversationLocked(conversationID); waiter != nil && waiter.runID == runID {
		return "waiting_answer"
	}
	for _, waiter := range s.approvals {
		if waiter.conversationID == conversationID && waiter.runID == runID {
			return "waiting_approval"
		}
	}
	return "running"
}
