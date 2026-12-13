package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

// 进度快照是界面判断“到底有没有在执行”的唯一权威来源，几条判据都不能靠猜：
// 草稿没有开始时间；开始后有开始时间；心跳不算进展；决策/作业决定当前阶段。
func TestSupervisionProgressReportsCurrentStepAndRealProgress(t *testing.T) {
	s, _, taskID, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	load := func(wait *supervisionWait) supervisionProgress {
		t.Helper()
		progress, err := supervisionProgressTx(ctx, s.db, ss, wait)
		if err != nil {
			t.Fatal(err)
		}
		return progress
	}

	// 草稿：还没有开始执行，只有创建事件算一次“进展”。
	progress := load(nil)
	if progress.Phase != supervisionPhaseIdle || progress.StartedAt != nil || progress.LastProgressAt == nil {
		t.Fatalf("draft progress: %+v", progress)
	}

	ss = startSupervisionForTest(t, s, ss.ID, now.Add(time.Minute))
	progress = load(nil)
	if progress.StartedAt == nil || !progress.StartedAt.Equal(now.Add(time.Minute)) || progress.Phase != supervisionPhaseIdle {
		t.Fatalf("started progress: %+v", progress)
	}
	// 快照必须真的出现在详情接口的 JSON 里：界面拿不到就等于没有。
	var detail struct {
		Progress supervisionProgress `json:"progress"`
	}
	response := supervisionRequestForTest(s, "GET", "/api/supervision/"+ss.ID, "", "")
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &detail) != nil || detail.Progress.StartedAt == nil || detail.Progress.Phase != supervisionPhaseIdle {
		t.Fatalf("detail did not carry progress: %d %s", response.Code, response.Body.String())
	}

	// 心跳不是进展：等待复查每 60 秒写一条、租约续期随 30 秒巡检写一条，
	// 算进去会让“上次进展”永远停在几十秒前。
	first := now.Add(2 * time.Minute)
	if _, err := s.db.Exec(`insert into supervision_events(session_id,seq,type,payload,created_at) values (?,?,'work_item.dispatched','{}',?)`, ss.ID, ss.EventSeq+1, first); err != nil {
		t.Fatal(err)
	}
	for offset, kind := range []string{"scheduler.waiting", "scheduler.lease"} {
		if _, err := s.db.Exec(`insert into supervision_events(session_id,seq,type,payload,created_at) values (?,?,?,'{}',?)`, ss.ID, ss.EventSeq+int64(offset)+2, kind, first.Add(time.Duration(offset+1)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	progress = load(nil)
	if progress.LastProgressAt == nil || !progress.LastProgressAt.Equal(first) {
		t.Fatalf("lease/wait heartbeat treated as progress: %+v", progress)
	}

	// 调度决策在跑 → 调度阶段，起点是决策创建时间。
	decisionID := uuid.NewString()
	decisionAt := first.Add(2 * time.Minute)
	if _, err := s.db.Exec(`insert into supervision_decisions(id,session_id,expected_state_version,basis_seq,lease_epoch,state,output,validation_error,created_at) values (?,?,?,?,?,'pending','','',?)`, decisionID, ss.ID, ss.StateVersion, ss.EventSeq+2, ss.LeaseEpoch, decisionAt); err != nil {
		t.Fatal(err)
	}
	progress = load(nil)
	if progress.Phase != supervisionPhaseScheduler || progress.PhaseStartedAt == nil || !progress.PhaseStartedAt.Equal(decisionAt) {
		t.Fatalf("scheduler progress: %+v", progress)
	}

	// 角色作业在跑 → 用作业种类当阶段并带出任务；它比决策优先，因为它是真正占用墙钟的回合。
	executionID := uuid.NewString()
	jobAt := decisionAt.Add(3 * time.Minute)
	if _, err := s.db.Exec(`update supervision_decisions set state='applied',completed_at=? where id=?`, jobAt, decisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into supervision_work_items(id,session_id,decision_id,task_id,role,attempt,execution_id,state,lease_epoch,admission_epoch,budget_class,turn_state,created_at) values (?,?,?,?,'implementation',1,?,'running',?,?,'work','consumed',?)`, executionID, ss.ID, decisionID, taskID, executionID, ss.LeaseEpoch, ss.AdmissionEpoch, jobAt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into supervision_role_jobs(execution_id,session_id,task_id,kind,requirements_revision,plan_revision,input_revision,spec,state,created_at) values (?,?,?,'implementation',1,1,'','{}','running',?)`, executionID, ss.ID, taskID, jobAt); err != nil {
		t.Fatal(err)
	}
	progress = load(nil)
	if progress.Phase != "implementation" || progress.TaskID != taskID || progress.PhaseStartedAt == nil || !progress.PhaseStartedAt.Equal(jobAt) {
		t.Fatalf("implementation progress: %+v", progress)
	}

	// 证据落库也算新事实：有些执行收尾没有对应的领域事件。
	evidenceAt := jobAt.Add(4 * time.Minute)
	if _, err := s.db.Exec(`insert into supervision_evidence(id,session_id,task_id,execution_id,kind,revision_id,requirements_revision,plan_revision,passed,details,created_at) values (?,?,?,?,'command','rev',1,1,1,'{}',?)`, uuid.NewString(), ss.ID, taskID, executionID, evidenceAt); err != nil {
		t.Fatal(err)
	}
	progress = load(nil)
	if progress.LastProgressAt == nil || !progress.LastProgressAt.Equal(evidenceAt) {
		t.Fatalf("evidence did not count as progress: %+v", progress)
	}

	// 没有活跃步骤但有等待状态 → 等待复查；起点留给界面用 wait.nextCheckAt。
	if _, err := s.db.Exec(`update supervision_role_jobs set state='completed' where execution_id=?`, executionID); err != nil {
		t.Fatal(err)
	}
	wait := &supervisionWait{Condition: "dependency", NextCheckAt: jobAt.Add(time.Minute), Rounds: 1}
	progress = load(wait)
	if progress.Phase != supervisionPhaseWaiting {
		t.Fatalf("waiting progress: %+v", progress)
	}

	// 开始时间来自最早一条 session.started，不受最近 150 条事件窗口影响。
	for i := int64(4); i < 200; i++ {
		if _, err := s.db.Exec(`insert into supervision_events(session_id,seq,type,payload,created_at) values (?,?,'decision.result','{}',?)`, ss.ID, ss.EventSeq+i, first.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	progress = load(nil)
	if progress.StartedAt == nil || !progress.StartedAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("startedAt lost after event window rollover: %+v", progress)
	}
}
