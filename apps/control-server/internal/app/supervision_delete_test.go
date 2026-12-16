package app

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestSupervisionSessionDeletionRequiresEndedSessionAndRemovesHistory(t *testing.T) {
	s, _, taskID, ss, _ := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	// 草稿可以直接删除，任务本身不受影响。
	if err := s.deleteSupervisionSession(ctx, ss.ID, ss.StateVersion+1); !errors.Is(err, errSupervisionState) {
		t.Fatalf("stale version accepted: %v", err)
	}
	if err := s.deleteSupervisionSession(ctx, ss.ID, ss.StateVersion); err != nil {
		t.Fatalf("draft delete: %v", err)
	}
	if _, err := loadSupervisionSession(ctx, s.db, ss.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("draft session remained: %v", err)
	}
	var remaining int
	if err := s.db.QueryRowContext(ctx, `select count(*) from supervision_tasks where session_id=?`, ss.ID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("session tasks remained: %d, %v", remaining, err)
	}
	if err := s.db.QueryRowContext(ctx, `select count(*) from tasks where id=?`, taskID).Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("task itself was removed: %d, %v", remaining, err)
	}

	// 活动会话不能删除；停止并交还后可以。
	other, _, _, active, started := supervisionFixture(t, defaultSupervisionBudget())
	running := startSupervisionForTest(t, other, active.ID, started)
	if err := other.deleteSupervisionSession(ctx, active.ID, running.StateVersion); err == nil {
		t.Fatal("running session was deleted")
	}
	if err := other.requestSupervisionControl(ctx, active.ID, running.StateVersion, "stop", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := other.settleSupervisionControl(ctx, active.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	stopped := supervisionSessionForTest(t, other, active.ID)
	if stopped.State != "stopped" {
		t.Fatalf("session did not stop: %s", stopped.State)
	}
	if err := other.deleteSupervisionSession(ctx, active.ID, stopped.StateVersion); err != nil {
		t.Fatalf("stopped session delete: %v", err)
	}
	if _, err := loadSupervisionSession(ctx, other.db, active.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stopped session remained: %v", err)
	}
	var admissions int
	if err := other.db.QueryRowContext(ctx, `select count(*) from workspace_admissions where owner_id=?`, active.ID).Scan(&admissions); err != nil || admissions != 0 {
		t.Fatalf("admission remained: %d, %v", admissions, err)
	}
}

// 归属表没有会话外键：角色会话的级联之外，必须按会话显式清理；删除完成后墓碑
// 也要撤掉。
func TestSupervisionSessionDeletionCleansRunLinksAndTombstones(t *testing.T) {
	s, p, _, ss, _ := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	now := time.Now().UTC()
	// 一个不属于角色会话的普通会话里挂着本会话的运行归属行。
	if _, err := s.db.ExecContext(ctx, `insert into conversations(id,project_id,claude_session_id,status,permission_mode,is_current,created_at) values ('plain-conv',?,'plain-cli','idle','approval_required',0,?)`, p.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into runs(id,conversation_id,status,created_at) values ('plain-run','plain-conv','completed',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into supervision_run_links(run_id,conversation_id,session_id,work_item_id,role,attempt,admission_id,epoch,process_state,outcome_state,created_at) values ('plain-run','plain-conv',?,'work','scheduler',1,'admission',1,'quiescent','known',?)`, ss.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := s.deleteSupervisionSession(ctx, ss.ID, ss.StateVersion); err != nil {
		t.Fatalf("draft delete: %v", err)
	}
	var links, tombstones, conversations int
	if err := s.db.QueryRowContext(ctx, `select count(*) from supervision_run_links where session_id=?`, ss.ID).Scan(&links); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `select count(*) from supervision_deleted_sessions where id=?`, ss.ID).Scan(&tombstones); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `select count(*) from conversations where id='plain-conv'`).Scan(&conversations); err != nil {
		t.Fatal(err)
	}
	if links != 0 || tombstones != 0 || conversations != 1 {
		t.Fatalf("after delete links=%d tombstones=%d plain conversation=%d", links, tombstones, conversations)
	}
}

func TestSupervisionSessionDeletionRemovesOnlyItsTaskExecutionHistory(t *testing.T) {
	s, _, taskID, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	if _, err := s.db.Exec(`insert into task_runs(id,task_id,sequence,status,prompt_snapshot,acceptance_snapshot,created_at,execution_source,execution_owner_id) values
		('prior',?,1,'succeeded','prior prompt','',?,'supervision','another-session'),
		('owned',?,2,'succeeded','deleted prompt','',?,'supervision',?);
		insert into task_events(id,task_id,task_run_id,type,payload,created_at) values
		('prior-event',?,'prior','task.run_succeeded','{}',?),
		('owned-event',?,'owned','task.run_succeeded','{}',?),
		('finalized',?,null,'supervision.finalized',json_object('sessionId',?),?);
		update tasks set status='done',last_task_run_id='owned' where id=?;
		update supervision_sessions set state='completed' where id=?`,
		taskID, now, taskID, now, ss.ID, taskID, now, taskID, now, taskID, ss.ID, now, taskID, ss.ID); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.deleteSupervisionSession(ctx, ss.ID, ss.StateVersion); err != nil {
		t.Fatal(err)
	}
	runs, err := s.taskRuns(ctx, taskID)
	if err != nil || len(runs) != 1 || runs[0].ID != "prior" {
		t.Fatalf("unexpected task runs after delete: %+v (%v)", runs, err)
	}
	var status, last string
	if err := s.db.QueryRow(`select status,last_task_run_id from tasks where id=?`, taskID).Scan(&status, &last); err != nil || status != taskDone || last != "prior" {
		t.Fatalf("unexpected task after delete: %s / %s (%v)", status, last, err)
	}
	var removed, kept int
	if err := s.db.QueryRow(`select count(*) filter (where id in ('owned-event','finalized')),count(*) filter (where id='prior-event') from task_events where task_id=?`, taskID).Scan(&removed, &kept); err != nil || removed != 0 || kept != 1 {
		t.Fatalf("unexpected task history after delete: removed=%d kept=%d (%v)", removed, kept, err)
	}
}

// 进程在“删库”与“删产物”之间退出时，墓碑让下次启动补做清理；越界的目录名
// 永远不会被当作产物目录删除。
func TestSupervisionDeletedSessionSweepRemovesArtifacts(t *testing.T) {
	s, _, _, _, _ := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	root := s.checkpointStorageRoot()
	directory, ok := supervisionArtifactExecutionDirectory(root, "execution-1")
	if !ok {
		t.Fatal("safe execution directory rejected")
	}
	if err := os.MkdirAll(filepath.Join(directory, "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "nested", "shot.png"), []byte("image"), 0644); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(root, "supervision", "keep.txt")
	if err := os.MkdirAll(filepath.Dir(keep), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep, []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into supervision_deleted_sessions(id,executions,deleted_at) values ('gone','["execution-1"]',?),('evil','["../../keep"]',?)`, time.Now().UTC(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.sweepSupervisionDeletedSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("artifact directory survived the sweep: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("file outside the artifact root was removed: %v", err)
	}
	var tombstones int
	if err := s.db.QueryRowContext(ctx, `select count(*) from supervision_deleted_sessions`).Scan(&tombstones); err != nil || tombstones != 0 {
		t.Fatalf("tombstones after sweep = %d, %v", tombstones, err)
	}
}

// 产物目录在登记之前就已创建（浏览器检查先写驱动与截图再登记）：没有产物行的
// 执行目录也必须随会话删除。
func TestSupervisionSessionDeletionRemovesUnregisteredArtifactDirectories(t *testing.T) {
	s, _, _, ss, _ := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := s.db.ExecContext(ctx, `insert into supervision_decisions(id,session_id,expected_state_version,basis_seq,lease_epoch,state,created_at) values ('dec-1',?,?,1,1,'cancelled',?)`, ss.ID, ss.StateVersion, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into supervision_work_items(id,session_id,decision_id,role,execution_id,state,lease_epoch,admission_epoch,budget_class,turn_state,created_at) values ('work-1',?,'dec-1','test','execution-1','quiescent',1,1,'work','released',?)`, ss.ID, now); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(s.checkpointStorageRoot(), "supervision", "artifacts", "execution-1")
	if err := os.MkdirAll(directory, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "driver.cjs"), []byte("driver"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := s.deleteSupervisionSession(ctx, ss.ID, ss.StateVersion); err != nil {
		t.Fatalf("draft delete: %v", err)
	}
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unregistered artifact directory survived: %v", err)
	}
	var tombstones int
	if err := s.db.QueryRowContext(ctx, `select count(*) from supervision_deleted_sessions where id=?`, ss.ID).Scan(&tombstones); err != nil || tombstones != 0 {
		t.Fatalf("tombstones after delete = %d, %v", tombstones, err)
	}
}

// 产物删不掉时墓碑必须留着：否则被占用的文件永远没有重试的机会。
func TestSupervisionDeletedSessionSweepKeepsTombstoneWhenArtifactsAreLocked(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("open files do not block unlink outside Windows")
	}
	s, _, _, _, _ := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	directory, ok := supervisionArtifactExecutionDirectory(s.checkpointStorageRoot(), "execution-locked")
	if !ok {
		t.Fatal("safe execution directory rejected")
	}
	if err := os.MkdirAll(directory, 0755); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(directory, "report.json")
	if err := os.WriteFile(locked, []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into supervision_deleted_sessions(id,executions,deleted_at) values ('locked','["execution-locked"]',?)`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	handle, err := os.Open(locked)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.sweepSupervisionDeletedSessions(ctx); err == nil {
		t.Fatal("sweep reported success although an artifact is locked")
	}
	var tombstones int
	if err := s.db.QueryRowContext(ctx, `select count(*) from supervision_deleted_sessions where id='locked'`).Scan(&tombstones); err != nil || tombstones != 1 {
		t.Fatalf("tombstone after a failed sweep = %d, %v", tombstones, err)
	}
	handle.Close()
	if err := s.sweepSupervisionDeletedSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("artifact directory survived the retry: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `select count(*) from supervision_deleted_sessions where id='locked'`).Scan(&tombstones); err != nil || tombstones != 0 {
		t.Fatalf("tombstone after a successful sweep = %d, %v", tombstones, err)
	}
	// 墓碑内容损坏：不知道该删什么，不能假装清理完成。
	if _, err := s.db.ExecContext(ctx, `insert into supervision_deleted_sessions(id,executions,deleted_at) values ('broken','{not json',?)`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.sweepSupervisionDeletedSessions(ctx); err == nil {
		t.Fatal("corrupt tombstone was treated as cleaned")
	}
	if err := s.db.QueryRowContext(ctx, `select count(*) from supervision_deleted_sessions where id='broken'`).Scan(&tombstones); err != nil || tombstones != 1 {
		t.Fatalf("corrupt tombstone = %d, %v", tombstones, err)
	}
}
