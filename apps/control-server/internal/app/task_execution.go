package app

// 普通任务下发持有运行期归属。旧库的托管归属仍用于保护退出状态未确认的记录。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type taskExecutionSource string

const (
	taskSourceManual      taskExecutionSource = "manual"
	taskSourceSupervision taskExecutionSource = "supervision"
	// 不能根据当前任务的旧编排记录推断所有历史 Run 都来自旧编排。
	taskSourceLegacy taskExecutionSource = "legacy"
)

var errTaskExecutionClaimed = errors.New("task execution is owned by another scheduler")
var errTaskSupervised = errors.New("任务仍有旧托管记录占用，执行退出状态待确认")

type TaskExecutionClaim struct {
	TaskID    string    `json:"taskId"`
	OwnerKind string    `json:"ownerKind"`
	OwnerID   string    `json:"ownerId"`
	CreatedAt time.Time `json:"createdAt"`
}

func (s *Server) migrateTaskExecution(ctx context.Context) error {
	// task_runs 的旧表重建发生在 migrateTasks 中，补列须在其后。
	for _, column := range []string{"execution_source", "execution_owner_id"} {
		definition := "text not null default ''"
		if column == "execution_source" {
			definition = "text not null default 'legacy'"
		}
		if err := ensureColumn(ctx, s.db, "task_runs", column, definition); err != nil {
			return fmt.Errorf("add task run %s: %w", column, err)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
create table if not exists task_execution_claims (
	task_id text primary key references tasks(id) on delete cascade,
	owner_kind text not null check(owner_kind in ('manual','orchestration','supervision')),
	owner_id text not null check(length(trim(owner_id))>0),
	created_at datetime not null
);
create index if not exists task_execution_claims_owner on task_execution_claims(owner_kind,owner_id);
create table if not exists task_execution_claim_events (
	id integer primary key autoincrement,
	task_id text not null,
	owner_kind text not null,
	owner_id text not null,
	type text not null check(type in ('claimed','released')),
	created_at datetime not null
);
create index if not exists task_execution_claim_events_task on task_execution_claim_events(task_id,id);
create trigger if not exists task_claim_insert_event after insert on task_execution_claims begin
	insert into task_execution_claim_events(task_id,owner_kind,owner_id,type,created_at)
	values(new.task_id,new.owner_kind,new.owner_id,'claimed',strftime('%Y-%m-%dT%H:%M:%fZ','now'));
end;
create trigger if not exists task_claim_delete_event after delete on task_execution_claims begin
	insert into task_execution_claim_events(task_id,owner_kind,owner_id,type,created_at)
	values(old.task_id,old.owner_kind,old.owner_id,'released',strftime('%Y-%m-%dT%H:%M:%fZ','now'));
end;`)
	if err != nil {
		return fmt.Errorf("migrate task execution claims: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `insert into task_execution_claims(task_id,owner_kind,owner_id,created_at)
		select r.task_id,'manual',r.id,r.created_at from task_runs r
		where r.status in ('queued','running')
		and r.id=(select r2.id from task_runs r2 where r2.task_id=r.task_id and r2.status in ('queued','running') order by sequence desc,id desc limit 1)
		and not exists(select 1 from task_execution_claims c where c.task_id=r.task_id)`); err != nil {
		return fmt.Errorf("backfill running task claims: %w", err)
	}
	return tx.Commit()
}

func taskExecutionClaim(ctx context.Context, q sqlQueryer, taskID string) (TaskExecutionClaim, bool, error) {
	var claim TaskExecutionClaim
	err := q.QueryRowContext(ctx, `select task_id,owner_kind,owner_id,created_at from task_execution_claims where task_id=?`, taskID).
		Scan(&claim.TaskID, &claim.OwnerKind, &claim.OwnerID, &claim.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskExecutionClaim{}, false, nil
	}
	return claim, err == nil, err
}

// claimTaskExecutionTx 必须与派发/启动事务共用连接。重复认领同一 owner 幂等；
// 更换 owner 不做 upsert，防止新调用覆盖旧所有者。
func claimTaskExecutionTx(ctx context.Context, tx *sql.Tx, taskID, ownerKind, ownerID string, now time.Time) error {
	if ownerKind != string(taskSourceManual) {
		return errors.New("invalid task execution owner kind")
	}
	if strings.TrimSpace(ownerID) == "" {
		return errors.New("task execution owner ID is required")
	}
	claim, exists, err := taskExecutionClaim(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if exists {
		if claim.OwnerKind == ownerKind && claim.OwnerID == ownerID {
			return nil
		}
		return errTaskExecutionClaimed
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `select exists(select 1 from task_runs where task_id=? and status in ('queued','running'))`, taskID).Scan(&active); err != nil {
		return err
	}
	if active {
		return errTaskExecutionClaimed
	}
	_, err = tx.ExecContext(ctx, `insert into task_execution_claims(task_id,owner_kind,owner_id,created_at) values (?,?,?,?)`, taskID, ownerKind, ownerID, now)
	return err
}

func releaseTaskExecutionTx(ctx context.Context, tx *sql.Tx, taskID, ownerKind, ownerID string) error {
	_, err := tx.ExecContext(ctx, `delete from task_execution_claims where task_id=? and owner_kind=? and owner_id=?`, taskID, ownerKind, ownerID)
	return err
}

func rejectSupervisedTaskMutation(ctx context.Context, q sqlQueryer, taskID string) error {
	claim, exists, err := taskExecutionClaim(ctx, q, taskID)
	if err != nil {
		return err
	}
	if exists && claim.OwnerKind == string(taskSourceSupervision) {
		return errTaskSupervised
	}
	return nil
}

// 替换/删除依赖必须同时检查现有和新关系的两端，不能从未托管任务绕过保护。
func rejectSupervisedDependencyMutation(ctx context.Context, tx *sql.Tx, taskID string, predecessorIDs ...string) error {
	if err := rejectSupervisedTaskMutation(ctx, tx, taskID); err != nil {
		return err
	}
	var supervised bool
	if err := tx.QueryRowContext(ctx, `select exists(select 1 from task_dependencies d join task_execution_claims c on c.task_id=d.predecessor_task_id
		where d.task_id=? and c.owner_kind='supervision')`, taskID).Scan(&supervised); err != nil {
		return err
	}
	if supervised {
		return errTaskSupervised
	}
	for _, id := range predecessorIDs {
		if err := rejectSupervisedTaskMutation(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

func rejectSupervisedTaskDeletionTx(ctx context.Context, tx *sql.Tx, taskID string) error {
	if err := rejectSupervisedDependencyMutation(ctx, tx, taskID); err != nil {
		return err
	}
	var supervised bool
	err := tx.QueryRowContext(ctx, `select exists(select 1 from task_dependencies d join task_execution_claims c on c.task_id=d.task_id
		where d.predecessor_task_id=? and c.owner_kind='supervision')`, taskID).Scan(&supervised)
	if err != nil {
		return err
	}
	if supervised {
		return errTaskSupervised
	}
	return nil
}

func writeTaskExecutionError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if isTaskExecutionConflict(err) {
		status = http.StatusConflict
	}
	writeError(w, status, err)
}

func (s *Server) hydrateTaskExecutionClaims(ctx context.Context, byID map[string]*Task, ids string, args []any) error {
	rows, err := s.db.QueryContext(ctx, `select task_id,owner_kind,owner_id,created_at from task_execution_claims where task_id in (`+ids+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var claim TaskExecutionClaim
		if err := rows.Scan(&claim.TaskID, &claim.OwnerKind, &claim.OwnerID, &claim.CreatedAt); err != nil {
			return err
		}
		if task := byID[claim.TaskID]; task != nil {
			task.ExecutionClaim = &claim
		}
	}
	return rows.Err()
}

func isTaskExecutionConflict(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, errTaskExecutionClaimed) || errors.Is(err, errTaskSupervised) || errors.Is(err, errProjectBotBoardOwned) ||
		strings.Contains(err.Error(), errTaskExecutionClaimed.Error()) ||
		strings.Contains(err.Error(), "task already has an active execution")
}

func admitTaskExecutionTx(ctx context.Context, tx *sql.Tx, taskRun *TaskRun, now time.Time) error {
	if err := claimTaskExecutionTx(ctx, tx, taskRun.TaskID, string(taskSourceManual), taskRun.ID, now); err != nil {
		return err
	}
	taskRun.ExecutionSource, taskRun.ExecutionOwnerID = taskSourceManual, taskRun.ID
	return nil
}
