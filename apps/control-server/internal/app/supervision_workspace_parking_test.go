package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kegehe/milevia/apps/control-server/internal/targetexec"
)

func parkSupervisionForTest(t *testing.T, s *Server, id string) supervisionSession {
	t.Helper()
	if _, err := s.db.Exec(`update supervision_sessions set state='needs_input',reason='workspace_capture_failed' where id=?`, id); err != nil {
		t.Fatal(err)
	}
	parked, err := s.parkUnboundSupervisionAdmission(context.Background(), supervisionSessionForTest(t, s, id))
	if err != nil {
		t.Fatal(err)
	}
	if !parked {
		t.Fatal("unbound session was not parked")
	}
	return supervisionSessionForTest(t, s, id)
}

func TestSupervisionParkedSessionReleasesWorkspaceAndRebindsOnResume(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	started := startSupervisionForTest(t, s, ss.ID, now)
	if _, err := s.beginWorkspaceOperation(p.ID, "insight-verify:blocked"); !errors.Is(err, errWorkspaceSupervised) {
		t.Fatalf("running session did not supervise the workspace: %v", err)
	}
	// 采集失败：没有基线，停在需要处理。
	parked := parkSupervisionForTest(t, s, ss.ID)
	release, err := s.beginWorkspaceOperation(p.ID, "insight-verify:free")
	if err != nil {
		t.Fatalf("workspace still supervised after park: %v", err)
	}
	release()
	// 目录保护记录必须被删除而不是留墓碑，否则同一会话无法再次 reserve。
	if _, err := changeWorkspaceGuard(ctx, s.config, "query", workspaceGuardRecord{ID: ss.ID, Kind: "supervision"}); !errors.Is(err, targetexec.ErrConflict) {
		t.Fatalf("guard record survived the release: %v", err)
	}
	if again, err := s.parkUnboundSupervisionAdmission(ctx, parked); err != nil || again {
		t.Fatalf("park is not idempotent: %v, %v", again, err)
	}
	// 重启恢复不应因缺少准入而失败，也不应凭空恢复派发。
	if err := s.recoverSupervisionSessions(ctx, time.Now().UTC()); err != nil {
		t.Fatalf("recovery rejected a parked session: %v", err)
	}
	if after := supervisionSessionForTest(t, s, ss.ID); after.State != "needs_input" || after.StateVersion != parked.StateVersion {
		t.Fatalf("recovery changed a parked session: %+v", after)
	}
	// 恢复：重新申请准入并交给 worker 走正常准入流程。
	if err := s.resumeSupervisionSession(ctx, ss.ID, parked.StateVersion, false, false); err != nil {
		t.Fatalf("resume after park: %v", err)
	}
	resumed := supervisionSessionForTest(t, s, ss.ID)
	if resumed.State != "running" || resumed.Reason != "waiting_workspace" || resumed.AdmissionID == started.AdmissionID || resumed.AdmissionID == "" {
		t.Fatalf("resume did not rebind a fresh admission: %+v", resumed)
	}
	if _, err := s.beginWorkspaceOperation(p.ID, "insight-verify:rebound"); !errors.Is(err, errWorkspaceSupervised) {
		t.Fatalf("rebound admission did not supervise the workspace: %v", err)
	}
	if err := s.admitSupervisionWorkspace(ctx, ss.ID, resumed.StateVersion, time.Now().UTC()); err != nil {
		t.Fatalf("admit after rebind: %v", err)
	}
	admitted := supervisionSessionForTest(t, s, ss.ID)
	if _, err := s.captureSupervisionProjectContext(ctx, ss.ID, admitted.StateVersion); err != nil {
		t.Fatalf("baseline capture after rebind: %v", err)
	}
}

func TestSupervisionParkKeepsWorkspaceWhenBaselineExists(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	started := startSupervisionForTest(t, s, ss.ID, now)
	if _, err := s.captureSupervisionProjectContext(ctx, ss.ID, started.StateVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`update supervision_sessions set state='needs_input',reason='workspace_capture_failed' where id=?`, ss.ID); err != nil {
		t.Fatal(err)
	}
	parked, err := s.parkUnboundSupervisionAdmission(ctx, supervisionSessionForTest(t, s, ss.ID))
	if err != nil || parked {
		t.Fatalf("session with a baseline was parked: %v, %v", parked, err)
	}
	if _, err := s.beginWorkspaceOperation(p.ID, "insight-verify:blocked"); !errors.Is(err, errWorkspaceSupervised) {
		t.Fatalf("baseline session lost its workspace protection: %v", err)
	}
}

func TestSupervisionParkedSessionStopsAndReleasesTaskClaims(t *testing.T) {
	s, _, taskID, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	startSupervisionForTest(t, s, ss.ID, now)
	parked := parkSupervisionForTest(t, s, ss.ID)
	var claimed int
	if err := s.db.QueryRowContext(ctx, `select count(*) from task_execution_claims where owner_kind='supervision' and owner_id=?`, ss.ID).Scan(&claimed); err != nil || claimed != 1 {
		t.Fatalf("task claim before stop = %d, %v", claimed, err)
	}
	if err := s.requestSupervisionControl(ctx, ss.ID, parked.StateVersion, "stop", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.settleSupervisionControl(ctx, ss.ID, time.Now().UTC()); err != nil {
		t.Fatalf("stop of a parked session: %v", err)
	}
	if stopped := supervisionSessionForTest(t, s, ss.ID); stopped.State != "stopped" {
		t.Fatalf("parked session did not stop: %+v", stopped)
	}
	if err := s.db.QueryRowContext(ctx, `select count(*) from task_execution_claims where owner_kind='supervision' and owner_id=?`, ss.ID).Scan(&claimed); err != nil || claimed != 0 {
		t.Fatalf("task claim after stop = %d, %v", claimed, err)
	}
	_ = taskID
}

func TestInsightSupervisedWorkspaceErrorNamesTheSessionState(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	startSupervisionForTest(t, s, ss.ID, now)
	if _, err := s.acquireProjectWorkspaceReason(p.ID, "insight-verify:test"); !errors.Is(err, errWorkspaceSupervised) {
		t.Fatalf("supervised workspace was not reported as such: %v", err)
	}
	if message, ok := s.insightSupervisedWorkspaceMessage(ctx, p.ID); !ok || !strings.Contains(message, "托管中") {
		t.Fatalf("running session message = %q, %v", message, ok)
	}
	if _, err := s.db.Exec(`update supervision_sessions set state='needs_input',reason='workspace_capture_failed' where id=?`, ss.ID); err != nil {
		t.Fatal(err)
	}
	message, _ := s.insightSupervisedWorkspaceMessage(ctx, p.ID)
	if !strings.Contains(message, "需要处理") || !strings.Contains(message, "任务托管页") || strings.Contains(message, "其他任务") {
		t.Fatalf("parked session message = %s", message)
	}
}

func TestSupervisionParkedSessionPausesAndResumes(t *testing.T) {
	s, _, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	startSupervisionForTest(t, s, ss.ID, now)
	parked := parkSupervisionForTest(t, s, ss.ID)
	if err := s.requestSupervisionControl(ctx, ss.ID, parked.StateVersion, "pause", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.settleSupervisionControl(ctx, ss.ID, time.Now().UTC()); err != nil {
		t.Fatalf("pause of a parked session: %v", err)
	}
	paused := supervisionSessionForTest(t, s, ss.ID)
	if paused.State != "paused" {
		t.Fatalf("parked session did not pause: %+v", paused)
	}
	if err := s.resumeSupervisionSession(ctx, ss.ID, paused.StateVersion, false, false); err != nil {
		t.Fatalf("resume after pausing a parked session: %v", err)
	}
	resumed := supervisionSessionForTest(t, s, ss.ID)
	if resumed.State != "running" || resumed.Control != "" || resumed.AdmissionID == parked.AdmissionID {
		t.Fatalf("paused parked session did not rebind: %+v", resumed)
	}
}

func TestSupervisionRecoveryToleratesParkedSessionInStoppingOrPausing(t *testing.T) {
	for _, item := range []struct{ state, control string }{{"stopping", "stop"}, {"pausing", "pause"}} {
		t.Run(item.state, func(t *testing.T) {
			s, _, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
			startSupervisionForTest(t, s, ss.ID, now)
			parkSupervisionForTest(t, s, ss.ID)
			if _, err := s.db.Exec(`update supervision_sessions set state=?,control=? where id=?`, item.state, item.control, ss.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.recoverSupervisionSessions(context.Background(), time.Now().UTC()); err != nil {
				t.Fatalf("startup recovery failed for a parked session in %s: %v", item.state, err)
			}
			if err := s.settleSupervisionControl(context.Background(), ss.ID, time.Now().UTC()); err != nil {
				t.Fatalf("parked session in %s did not converge: %v", item.state, err)
			}
			want := "stopped"
			if item.state == "pausing" {
				want = "paused"
			}
			if settled := supervisionSessionForTest(t, s, ss.ID); settled.State != want {
				t.Fatalf("parked session in %s settled to %s", item.state, settled.State)
			}
		})
	}
}

func TestInsightWorkspaceAdmissionErrorDistinguishesCauses(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	startSupervisionForTest(t, s, ss.ID, now)
	if err := s.insightWorkspaceAdmissionError(ctx, p.ID, errWorkspaceSupervised); !strings.Contains(err.Error(), "托管中") {
		t.Fatalf("supervised error = %v", err)
	}
	// 目标链路会把托管哨兵塌缩成 not_quiet，仍然要能指认会话。
	if err := s.insightWorkspaceAdmissionError(ctx, p.ID, targetexec.ErrNotQuiet); !strings.Contains(err.Error(), "托管中") {
		t.Fatalf("not_quiet error = %v", err)
	}
	if err := s.insightWorkspaceAdmissionError(ctx, p.ID, errProjectWorkspaceBusy); !errors.Is(err, errProjectWorkspaceBusy) {
		t.Fatalf("busy error = %v", err)
	}
	if err := s.insightWorkspaceAdmissionError(ctx, p.ID, errors.New("helper unavailable")); !strings.Contains(err.Error(), "保护暂时不可用") || strings.Contains(err.Error(), "其他任务") {
		t.Fatalf("infrastructure error = %v", err)
	}
	// 已释放工作区的会话什么都不占，不能被指认为占用方。
	parkSupervisionForTest(t, s, ss.ID)
	if err := s.insightWorkspaceAdmissionError(ctx, p.ID, targetexec.ErrNotQuiet); !errors.Is(err, errProjectWorkspaceBusy) {
		t.Fatalf("parked session was named as occupant: %v", err)
	}
	if message, ok := s.insightSupervisedWorkspaceMessage(ctx, p.ID); ok {
		t.Fatalf("parked session was named as occupant: %s", message)
	}
}

func guardRecordForTest(t *testing.T, s *Server, id string) workspaceGuardRecord {
	t.Helper()
	record, err := changeWorkspaceGuard(context.Background(), s.config, "query", workspaceGuardRecord{ID: id, Kind: "supervision"})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func restoreGuardRecordForTest(t *testing.T, s *Server, record workspaceGuardRecord) {
	t.Helper()
	ctx := context.Background()
	if _, err := changeWorkspaceGuard(ctx, s.config, "reserve", record); err != nil {
		t.Fatal(err)
	}
	if _, err := changeWorkspaceGuard(ctx, s.config, "own", workspaceGuardRecord{ID: record.ID, Kind: "supervision"}); err != nil {
		t.Fatal(err)
	}
}

func guardRecordExistsForTest(t *testing.T, s *Server, id string) bool {
	t.Helper()
	_, err := changeWorkspaceGuard(context.Background(), s.config, "query", workspaceGuardRecord{ID: id, Kind: "supervision"})
	return !errors.Is(err, targetexec.ErrConflict)
}

func TestSupervisionParkedSessionHealsLeftoverGuardRecord(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	startSupervisionForTest(t, s, ss.ID, now)
	record := guardRecordForTest(t, s, ss.ID)
	parked := parkSupervisionForTest(t, s, ss.ID)
	// 模拟“提交后删除保护记录失败”：记录仍在，目录被挡住。
	restoreGuardRecordForTest(t, s, record)
	if _, err := s.beginWorkspaceOperation(p.ID, "insight-verify:blocked"); !errors.Is(err, errWorkspaceSupervised) {
		t.Fatalf("leftover guard record did not block the directory: %v", err)
	}
	// 下一轮维护重试清理。
	if again, err := s.parkUnboundSupervisionAdmission(ctx, parked); err != nil || again {
		t.Fatalf("park retry = %v, %v", again, err)
	}
	if guardRecordExistsForTest(t, s, ss.ID) {
		t.Fatal("park retry did not remove the leftover guard record")
	}
	release, err := s.beginWorkspaceOperation(p.ID, "insight-verify:free")
	if err != nil {
		t.Fatalf("directory still blocked after park retry: %v", err)
	}
	release()
	// 停止路径同样兜底：再次留下残留后停止会话，记录必须被清掉。
	restoreGuardRecordForTest(t, s, record)
	if err := s.requestSupervisionControl(ctx, ss.ID, parked.StateVersion, "stop", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.settleSupervisionControl(ctx, ss.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if guardRecordExistsForTest(t, s, ss.ID) {
		t.Fatal("stopping a parked session left a guard record behind")
	}
}

func TestSupervisionRepeatedResumeKeepsLiveGuardRecord(t *testing.T) {
	s, _, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	startSupervisionForTest(t, s, ss.ID, now)
	parked := parkSupervisionForTest(t, s, ss.ID)
	if err := s.resumeSupervisionSession(ctx, ss.ID, parked.StateVersion, false, false); err != nil {
		t.Fatal(err)
	}
	resumed := supervisionSessionForTest(t, s, ss.ID)
	// 准入之前的重复恢复请求按幂等成功处理。
	if handled, err := s.rebindParkedSupervisionAdmission(ctx, parked, false); err != nil || !handled {
		t.Fatalf("repeated resume before admission = %v, %v", handled, err)
	}
	if err := s.admitSupervisionWorkspace(ctx, ss.ID, resumed.StateVersion, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if !guardRecordExistsForTest(t, s, ss.ID) {
		t.Fatal("admitted session has no guard record")
	}
	// 准入之后才到的重复恢复请求只会得到状态冲突，不能删掉刚重建的活记录。
	handled, err := s.rebindParkedSupervisionAdmission(ctx, parked, false)
	if !handled || !errors.Is(err, errSupervisionState) {
		t.Fatalf("late repeated resume = %v, %v", handled, err)
	}
	if !guardRecordExistsForTest(t, s, ss.ID) {
		t.Fatal("late repeated resume deleted a live guard record")
	}
}

// 恢复路径不能把 pending 准入直接改成 owned：那会绕过目录保护记录的登记。
func TestSupervisionRecoveredControlKeepsPendingAdmissionPending(t *testing.T) {
	s, _, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	ss = startSupervisionForTest(t, s, ss.ID, now)
	if _, err := s.db.Exec(`update workspace_admissions set state='pending' where owner_id=?`, ss.ID); err != nil {
		t.Fatal(err)
	}
	ss = supervisionSessionForTest(t, s, ss.ID)
	if err := s.requestSupervisionControl(ctx, ss.ID, ss.StateVersion, "pause", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverWorkspaceAdmissions(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverSupervisionSessions(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareRecoveredSupervisionControl(ctx, ss.ID); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := s.db.QueryRow(`select state from workspace_admissions where owner_id=?`, ss.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "pending" {
		t.Fatalf("pending admission became %q without registering workspace protection", state)
	}
}

// 运行中的会话不会停在“基线采集失败”：占用提示不能把它说成“尚未开始执行”。
func TestInsightSupervisedWorkspaceMessageDoesNotClaimCaptureFailureForRunningSession(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	startSupervisionForTest(t, s, ss.ID, now)
	if _, err := s.db.Exec(`update supervision_sessions set recovery_state='reconciling',reason='target_observation_recovery' where id=?`, ss.ID); err != nil {
		t.Fatal(err)
	}
	message, ok := s.insightSupervisedWorkspaceMessage(ctx, p.ID)
	if !ok || !strings.Contains(message, "托管中") || strings.Contains(message, "尚未开始执行") {
		t.Fatalf("running session in observation recovery = %q, %v", message, ok)
	}
}

// 按会话的目录保护锁用完即从 map 里移除；等待者还在时不能移除。
func TestSupervisionGuardLocksAreReleasedWhenUnused(t *testing.T) {
	s := &Server{}
	first := s.lockSupervisionWorkspaceGuard("session")
	acquired := make(chan struct{})
	released := make(chan struct{})
	go func() {
		second := s.lockSupervisionWorkspaceGuard("session")
		close(acquired)
		second()
		close(released)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.supervisionGuardMu.Lock()
		lock := s.supervisionGuardLocks["session"]
		refs := 0
		if lock != nil {
			refs = lock.refs
		}
		s.supervisionGuardMu.Unlock()
		if refs == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiting holder never registered")
		}
		time.Sleep(time.Millisecond)
	}
	first()
	<-acquired
	<-released
	s.supervisionGuardMu.Lock()
	remaining := len(s.supervisionGuardLocks)
	s.supervisionGuardMu.Unlock()
	if remaining != 0 {
		t.Fatalf("guard lock map kept %d entries", remaining)
	}
}
