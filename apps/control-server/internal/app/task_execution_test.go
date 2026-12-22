package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func insertOwnershipJobForTest(t *testing.T, s *Server, projectID, taskID, jobID, status string) error {
	t.Helper()
	now := time.Now().UTC()
	_, err := s.db.Exec(`insert into task_orchestration_jobs(id,project_id,task_id,queue_position,status,created_at,updated_at) values (?,?,?,1,?,?,?)`, jobID, projectID, taskID, status, now, now)
	return err
}

func assertExecutionClaimForTest(t *testing.T, s *Server, taskID, kind, ownerID string) {
	t.Helper()
	claim, exists, err := taskExecutionClaim(context.Background(), s.db, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if kind == "" {
		if exists {
			t.Fatalf("unexpected claim: %+v", claim)
		}
		return
	}
	if !exists || claim.OwnerKind != kind || claim.OwnerID != ownerID {
		t.Fatalf("claim=%+v exists=%v want=%s/%s", claim, exists, kind, ownerID)
	}
}

func TestTaskExecutionConcurrentClaimsHaveOneOwner(t *testing.T) {
	s, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, s.routes(), projectID, "concurrent ownership")
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, owner := range []string{"session-a", "session-b"} {
		wg.Add(1)
		go func(owner string) {
			defer wg.Done()
			<-start
			tx, err := s.db.BeginTx(context.Background(), nil)
			if err != nil {
				errs <- err
				return
			}
			defer tx.Rollback()
			err = claimTaskExecutionTx(context.Background(), tx, taskID, "manual", owner, time.Now().UTC())
			if err == nil {
				err = tx.Commit()
			}
			errs <- err
		}(owner)
	}
	close(start)
	wg.Wait()
	close(errs)
	succeeded, conflicted := 0, 0
	for err := range errs {
		if err == nil {
			succeeded++
		} else if errors.Is(err, errTaskExecutionClaimed) {
			conflicted++
		} else {
			t.Fatal(err)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("success=%d conflict=%d", succeeded, conflicted)
	}
}

func TestTaskExecutionClaimAuditRollsBackWithFailedAdmission(t *testing.T) {
	s, projectID, _ := seedTaskConversation(t)
	taskID := createTaskForTest(t, s.routes(), projectID, "rollback admission")
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := claimTaskExecutionTx(context.Background(), tx, taskID, "manual", "attempt", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	assertExecutionClaimForTest(t, s, taskID, "", "")
	var count int
	if err := s.db.QueryRow(`select count(*) from task_execution_claim_events where task_id=?`, taskID).Scan(&count); err != nil || count != 0 {
		t.Fatal(fmt.Errorf("rolled-back audit count=%d: %w", count, err))
	}
}

func TestTaskExecutionRecoveryRetiresOrchestrationClaims(t *testing.T) {
	s, projectID, conversationID := seedTaskConversation(t)
	manual := createTaskForTest(t, s.routes(), projectID, "interrupted manual")
	stopped := createTaskForTest(t, s.routes(), projectID, "legacy task becomes actionable")
	if err := insertOwnershipJobForTest(t, s, projectID, stopped, "stopped-owner", "stopped"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into task_execution_claims(task_id,owner_kind,owner_id,created_at) values (?,'orchestration','stopped-owner',?);
 update tasks set status='running' where id=?`, stopped, time.Now().UTC(), stopped); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := claimTaskExecutionTx(context.Background(), tx, manual, "manual", "interrupted-task-run", now); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`insert into runs(id,conversation_id,status,created_at) values ('interrupted-run',?,'running',?);
		insert into task_runs(id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,created_at,execution_source,execution_owner_id)
		values ('interrupted-task-run',?,?,'interrupted-run',1,'running','','',?,'manual','interrupted-task-run');
		update tasks set status='running' where id=?`, conversationID, now, manual, conversationID, now, manual); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverInterruptedRuns(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := s.retireLegacyOrchestrationClaims(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	assertTaskStatus(t, s, stopped, taskActionRequired)
	var retained string
	if err := s.db.QueryRow("select status from task_orchestration_jobs where id='stopped-owner'").Scan(&retained); err != nil || retained != "stopped" {
		t.Fatalf("legacy record=%q err=%v", retained, err)
	}
	assertExecutionClaimForTest(t, s, manual, "", "")
	assertExecutionClaimForTest(t, s, stopped, "", "")
	assertTaskStatus(t, s, manual, taskActionRequired)
	run, err := s.latestTaskRun(context.Background(), manual)
	if err != nil || run.Status != "interrupted" || run.ExecutionSource != taskSourceManual {
		t.Fatalf("recovered run=%+v err=%v", run, err)
	}
}

func TestTaskExecutionManualAdmissionAndFinishReleaseOnlyItsOwnClaim(t *testing.T) {
	s, projectID, conversationID := seedTaskConversation(t)
	taskID := createTaskForTest(t, s.routes(), projectID, "manual lifecycle")
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run := TaskRun{ID: "manual-task-run", TaskID: taskID, ConversationID: conversationID}
	if err := admitTaskExecutionTx(context.Background(), tx, &run, now); err != nil {
		t.Fatal(err)
	}
	if run.ExecutionSource != taskSourceManual || run.ExecutionOwnerID != run.ID {
		t.Fatalf("source=%s owner=%s", run.ExecutionSource, run.ExecutionOwnerID)
	}
	if _, err := tx.Exec(`insert into runs(id,conversation_id,status,created_at) values ('manual-run',?,'running',?);
		insert into task_runs(id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,created_at,execution_source,execution_owner_id)
		values (?,?,?,'manual-run',1,'running','','',?,'manual',?);
		update tasks set status='running' where id=?`, conversationID, now, run.ID, taskID, conversationID, now, run.ID, taskID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertExecutionClaimForTest(t, s, taskID, "manual", run.ID)
	tx, err = s.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for range 2 {
		if err := s.finishTaskRunTx(context.Background(), tx, "manual-run", "completed", "", now); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertExecutionClaimForTest(t, s, taskID, "", "")
	assertTaskStatus(t, s, taskID, taskAwaitingReview)
	storedRun, err := s.latestTaskRun(context.Background(), taskID)
	if err != nil || storedRun.ExecutionSource != taskSourceManual || storedRun.ExecutionOwnerID != run.ID {
		t.Fatalf("stored run source=%s owner=%s err=%v", storedRun.ExecutionSource, storedRun.ExecutionOwnerID, err)
	}
	var releases int
	if err := s.db.QueryRow(`select count(*) from task_execution_claim_events where task_id=? and type='released'`, taskID).Scan(&releases); err != nil || releases != 1 {
		t.Fatalf("release events=%d err=%v", releases, err)
	}
}
