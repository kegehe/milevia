package app

import (
	"context"
	"database/sql"
	"errors"
)

func (s *Server) migrateSupervisionRuns(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `create table if not exists supervision_run_links (
		run_id text primary key references runs(id) on delete cascade,
		conversation_id text not null references conversations(id) on delete cascade,
		session_id text not null,
		work_item_id text not null,
		task_id text not null default '',
		role text not null check(role in ('scheduler','implementation','test','review')),
		attempt integer not null check(attempt>0),
		admission_id text not null,
		epoch integer not null check(epoch>0),
		process_state text not null check(process_state in ('launching','running','quiescent','unknown')),
		outcome_state text not null check(outcome_state in ('pending','known','unknown')),
		created_at datetime not null,
		unique(session_id,work_item_id,attempt)
	);
	create index if not exists supervision_run_links_conversation on supervision_run_links(conversation_id);
	create index if not exists supervision_run_links_session on supervision_run_links(session_id,process_state);
	create table if not exists supervision_conversation_links (
		conversation_id text primary key references conversations(id) on delete cascade,
		session_id text not null,
		role text not null check(role in ('scheduler','implementation','test','review')),
		created_at datetime not null
	);
	create index if not exists supervision_conversation_links_session on supervision_conversation_links(session_id);
	insert or ignore into supervision_conversation_links(conversation_id,session_id,role,created_at)
		select conversation_id,session_id,role,min(created_at) from supervision_run_links group by conversation_id;`)
	return err
}

func supervisionRunsQuiescentTx(ctx context.Context, tx *sql.Tx, ownerID string) error {
	var active bool
	err := tx.QueryRowContext(ctx, `select exists(select 1 from supervision_run_links l join runs r on r.id=l.run_id where l.session_id=? and (l.process_state<>'quiescent' or r.status in ('queued','running'))) or exists(select 1 from task_runs where execution_source='supervision' and execution_owner_id=? and status in ('queued','running'))`, ownerID, ownerID).Scan(&active)
	if err != nil {
		return err
	}
	if active {
		return errWorkspaceNotQuiescent
	}
	for _, check := range []struct{ table, query string }{
		{"supervision_work_items", `select exists(select 1 from supervision_work_items where session_id=? and state in ('launching','running','unknown'))`},
		{"supervision_executions", `select exists(select 1 from supervision_executions where session_id=? and state<>'quiescent')`},
		{"supervision_context_captures", `select exists(select 1 from supervision_context_captures where session_id=? and state='collecting')`},
		{"supervision_mutations", `select exists(select 1 from supervision_mutations where session_id=? and state in ('applying','unknown'))`},
	} {
		active, err := legacyTableHasRows(ctx, tx, check.table, check.query, ownerID)
		if err != nil {
			return err
		}
		if active {
			return errWorkspaceNotQuiescent
		}
	}
	return nil
}

func rejectSupervisionConversationMessage(ctx context.Context, q sqlQueryer, conversationID string) error {
	var exists bool
	if err := q.QueryRowContext(ctx, `select exists(select 1 from supervision_conversation_links where conversation_id=?)`, conversationID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return errors.New("旧托管记录为只读，无法发送消息")
	}
	return nil
}

func rejectActiveSupervisionConversation(ctx context.Context, q sqlQueryer, conversationID string) error {
	var active bool
	err := q.QueryRowContext(ctx, `select exists(select 1 from supervision_conversation_links l join workspace_admissions a on a.owner_id=l.session_id where l.conversation_id=?)`, conversationID).Scan(&active)
	if err != nil {
		return err
	}
	if active {
		return errors.New("旧托管会话仍占用工作区，执行退出状态待确认")
	}
	return nil
}
