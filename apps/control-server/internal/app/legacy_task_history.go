package app

import (
	"context"
	"time"
)

// Keep the schema needed to read historical task runs, Git worktrees and
// verification records. Existing legacy tables and worktrees are left in place.
func (s *Server) migrateLegacyTaskHistory(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `create table if not exists task_orchestration_jobs (
	id text primary key,
	project_id text not null references projects(id) on delete cascade,
	task_id text not null unique references tasks(id) on delete cascade,
	queue_position integer not null,
	status text not null,
	attempt integer not null default 0,
	lease_token integer not null default 0,
	base_dev_sha text not null default '',
	last_error text not null default '',
	policy_snapshot text not null default '{}',
	created_at datetime not null,
	updated_at datetime not null
);
create table if not exists git_task_records (
	job_id text primary key references task_orchestration_jobs(id) on delete cascade,
	base_dev_sha text not null,
	task_branch text not null,
	worktree_path text not null,
	task_commit_sha text not null default '',
	integration_sha text not null default '',
	release_branch text not null default '',
	created_at datetime not null,
	updated_at datetime not null
);
create table if not exists verification_runs (
	id text primary key,
	job_id text not null references task_orchestration_jobs(id) on delete cascade,
	phase text not null,
	command text not null,
	reviewed_sha text not null default '',
	status text not null,
	exit_code integer not null default 0,
	output text not null default '',
	created_at datetime not null,
	completed_at datetime
);`); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "git_task_records", "conversation_id", "text not null default ''"); err != nil {
		return err
	}
	return ensureColumn(ctx, s.db, "git_task_records", "resources_cleaned_at", "datetime")
}

// Release retired orchestration claims after interrupted runs are reconciled.
// The audit records and worktrees remain available.
func (s *Server) retireLegacyOrchestrationClaims(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `drop trigger if exists orchestration_task_claim_insert;
 drop trigger if exists orchestration_task_claim_update;
 drop trigger if exists orchestration_task_claim_delete;`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `update tasks set status='action_required',updated_at=?
 where status='running'
 and not (`+projectBotBoardOwned+`)
 and (exists(select 1 from task_execution_claims c where c.task_id=tasks.id and c.owner_kind='orchestration')
  or exists(select 1 from task_orchestration_jobs j where j.task_id=tasks.id))
 and not exists(select 1 from task_runs r where r.task_id=tasks.id and r.status in ('queued','running'))`, time.Now().UTC()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "delete from task_execution_claims where owner_kind='orchestration'"); err != nil {
		return err
	}
	return tx.Commit()
}

// Some older databases predate the optional supervision evidence tables.
func legacyTableHasRows(ctx context.Context, queryer sqlQueryer, table, query string, args ...any) (bool, error) {
	var exists bool
	err := queryer.QueryRowContext(ctx, "select exists(select 1 from sqlite_master where type='table' and name=?)", table).Scan(&exists)
	if err != nil || !exists {
		return false, err
	}
	err = queryer.QueryRowContext(ctx, query, args...).Scan(&exists)
	return exists, err
}
