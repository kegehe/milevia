package app

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/kegehe/milevia/apps/control-server/internal/targetexec"
)

// 目标不再承认授权或保留着另一份封存记录时，待封存的交接既不能完成也不能在目标侧
// 作废。必须转成用户可见的“需要处理”，不能每轮重复同一次失败。
func TestSupervisionTargetHandoffBlockSurfacesInsteadOfLooping(t *testing.T) {
	s, _, taskID, ss, _ := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `update supervision_sessions set state='finalizing',reason='target_finalization' where id=?`, ss.ID); err != nil {
		t.Fatal(err)
	}
	spec := targetexec.FinalizationSpec{ID: "blocked-handoff", SessionID: ss.ID, WorkspaceID: "workspace", OwnerEpoch: 1, AuthorizationVersion: 1}
	if _, err := s.db.ExecContext(ctx, `insert into supervision_target_finalizations(id,session_id,state,state_version,admission_epoch,spec,checks,ignores) values (?,?,'pending',1,1,?,'[]','[]')`, spec.ID, ss.ID, string(mustJSON(spec))); err != nil {
		t.Fatal(err)
	}
	h, err := loadSupervisionTargetHandoff(ctx, s.db, ss.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.blockSupervisionTargetHandoff(ctx, ss.ID, h, "目标不再承认本次交接授权"); err != nil {
		t.Fatal(err)
	}
	current := supervisionSessionForTest(t, s, ss.ID)
	if current.State != "needs_input" || current.Reason != "target_finalization_blocked" {
		t.Fatalf("blocked handoff state = %s/%s", current.State, current.Reason)
	}
	if _, err := loadSupervisionTargetHandoff(ctx, s.db, ss.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("pending handoff remained: %v", err)
	}
	var status string
	if err := s.db.QueryRowContext(ctx, `select status from tasks where id=?`, taskID).Scan(&status); err != nil || status == taskDone {
		t.Fatalf("blocked handoff published task completion: %s, %v", status, err)
	}
	// 再次调用保持幂等：会话已在“需要处理”，不产生新的版本。
	version := current.StateVersion
	if err := s.blockSupervisionTargetHandoff(ctx, ss.ID, h, "重复"); err != nil {
		t.Fatal(err)
	}
	if again := supervisionSessionForTest(t, s, ss.ID); again.StateVersion != version || again.State != "needs_input" {
		t.Fatalf("repeated block changed the session: %+v", again)
	}
}
