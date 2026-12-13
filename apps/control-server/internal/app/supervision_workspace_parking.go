package app

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"sync"
	"time"
)

// 一个停在“需要处理 / workspace_capture_failed”的会话没有任何需要保护的工作区
// 事实：没有基线、没有执行、没有目标控制。继续持有目录独占准入只会挡住优化建议、
// Git 等所有工作区操作，而界面上又看不出有任何任务在跑。这里在确认无事实后释放
// 准入，恢复时再重新申请；已建立基线的会话不受影响。

const supervisionGuardReleaseTimeout = 5 * time.Second

// lockSupervisionWorkspaceGuard 在本进程内串行化同一会话的目录保护记录变更。
// 释放（park）、重新申请（rebind）和准入（reserve/own）都改同一条以会话 ID 为键
// 的记录；不串行就会出现“释放动作删掉刚重建的活记录”。锁在事务之外获取，事务内
// 不再调用目录保护。
//
// 局限：这只覆盖一个进程。共用同一数据目录与同一保护日志的另一个实例（例如安装
// 版与开发版同时在跑）不在这把锁的范围里——跨进程只有日志文件锁保证每一次单独
// 变更的原子性，“读会话状态再改记录”的整段仍然可能交错。交错的后果是 reserve
// 冲突（错误里会指明占用方），而不是静默丢保护。
func (s *Server) lockSupervisionWorkspaceGuard(id string) func() {
	s.supervisionGuardMu.Lock()
	if s.supervisionGuardLocks == nil {
		s.supervisionGuardLocks = map[string]*supervisionGuardLock{}
	}
	lock := s.supervisionGuardLocks[id]
	if lock == nil {
		lock = &supervisionGuardLock{}
		s.supervisionGuardLocks[id] = lock
	}
	lock.refs++
	s.supervisionGuardMu.Unlock()
	lock.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			lock.mu.Unlock()
			// 最后一个持有者释放时删掉条目：会话删除、终态释放之后不再需要它，
			// 留着会让 map 随历史会话数无限增长。
			s.supervisionGuardMu.Lock()
			lock.refs--
			if lock.refs == 0 {
				delete(s.supervisionGuardLocks, id)
			}
			s.supervisionGuardMu.Unlock()
		})
	}
}

// supervisionGuardLock 带引用计数：等待者也算持有者，计数归零才从 map 里移除。
type supervisionGuardLock struct {
	mu   sync.Mutex
	refs int
}

// supervisionSessionUnboundTx 判断会话是否没有任何需要保护的工作区事实。
// 未知的 outbox/角色作业不单独检查：它们的执行若未静默，supervision_executions
// 一定非 quiescent，已被 supervisionHasExecutionTx 拦住；文件写入由 mutations 覆盖。
func supervisionSessionUnboundTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var bound, target, collecting bool
	if err := tx.QueryRowContext(ctx, `select exists(select 1 from supervision_project_contexts where session_id=?),
		exists(select 1 from supervision_target_controls where session_id=?),
		exists(select 1 from supervision_context_captures where session_id=? and state='collecting')`, id, id, id).Scan(&bound, &target, &collecting); err != nil {
		return false, err
	}
	if bound || target || collecting {
		return false, nil
	}
	active, err := supervisionHasExecutionTx(ctx, tx, id)
	if err != nil {
		return false, err
	}
	if active {
		return false, nil
	}
	if err := supervisionRunsQuiescentTx(ctx, tx, id); err != nil {
		if errors.Is(err, errWorkspaceNotQuiescent) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// discardSupervisionGuardRecord 删除会话的目录保护记录（不留墓碑，否则同一会话
// 无法再次 reserve）。调用在事务之外并带独立超时：不继承调用方的 ctx，关停或
// 取消不会让它半途而废；也不在持有唯一 SQLite 连接时等待目录保护的文件锁。
func (s *Server) discardSupervisionGuardRecord(id string) error {
	guardCtx, cancel := context.WithTimeout(context.Background(), supervisionGuardReleaseTimeout)
	defer cancel()
	_, err := changeWorkspaceGuard(guardCtx, s.config, "release", workspaceGuardRecord{ID: id, Kind: "supervision", Discard: true})
	return err
}

// discardSupervisionGuardRecordIfPresent 幂等地删除会话的目录保护记录：记录不存在时
// release 分支本身就是空操作。不先 query——query 把“日志不可用”和“没有记录”都报成
// 冲突，先问一次会把真实的日志故障误当成“没有记录”，让调用方撤掉本该保留的墓碑。
func (s *Server) discardSupervisionGuardRecordIfPresent(id string) error {
	return s.discardSupervisionGuardRecord(id)
}

// parkUnboundSupervisionAdmission 释放本机域的准入。只处理“采集失败且尚未建立
// 基线”的会话；远端域、已建立基线、仍有执行的会话一律不动，交给既有恢复路径。
func (s *Server) parkUnboundSupervisionAdmission(ctx context.Context, observed supervisionSession) (bool, error) {
	// 廉价预检：绝大多数会话每轮维护都不需要为此开事务。
	if observed.State != "needs_input" || observed.Reason != "workspace_capture_failed" || observed.Control != "" || observed.AdmissionID == "" {
		return false, nil
	}
	unlock := s.lockSupervisionWorkspaceGuard(observed.ID)
	defer unlock()
	// 锁内重新读取会话：预检之后可能已被并发恢复或停止，按旧状态删除保护记录会
	// 误删刚重建的活记录。
	latest, err := loadSupervisionSession(ctx, s.db, observed.ID)
	if err != nil {
		return false, err
	}
	if latest.State != "needs_input" || latest.Reason != "workspace_capture_failed" || latest.Control != "" || latest.AdmissionID != observed.AdmissionID {
		return false, nil
	}
	s.workspaceAdmissionMu.Lock()
	known, exists := s.workspaceAdmissions[latest.AdmissionID]
	owned := false
	for _, admission := range s.workspaceAdmissions {
		if admission.OwnerID == latest.ID {
			owned = true
			break
		}
	}
	s.workspaceAdmissionMu.Unlock()
	if !exists || known.OwnerID != latest.ID || (known.Domain != "" && known.Domain != "local") {
		// 准入已释放：若上次删除保护记录失败留下了残留，这里幂等重试。会话仍持有
		// 其它准入时不动保护记录。
		if owned {
			return false, nil
		}
		if err := s.discardSupervisionGuardRecordIfPresent(latest.ID); err != nil {
			log.Printf("[supervision] leftover guard record for %s remains: %s", latest.ID, redactAgentText(err.Error()))
		}
		return false, nil
	}
	parked := false
	err = s.withSupervisionTx(ctx, latest.ID, time.Now().UTC(), func(tx *sql.Tx, next map[string]WorkspaceAdmission, ss *supervisionSession) error {
		if ss.State != "needs_input" || ss.Reason != "workspace_capture_failed" || ss.Control != "" || ss.AdmissionID != latest.AdmissionID {
			return nil
		}
		current, exists := next[ss.AdmissionID]
		if !exists {
			return nil
		}
		if current.OwnerID != ss.ID || (current.Domain != "" && current.Domain != "local") {
			return nil
		}
		unbound, err := supervisionSessionUnboundTx(ctx, tx, ss.ID)
		if err != nil || !unbound {
			return err
		}
		deleted, err := tx.ExecContext(ctx, `delete from workspace_admissions where id=? and owner_id=? and epoch=?`, current.ID, ss.ID, current.Epoch)
		if err != nil {
			return err
		}
		if affected, err := deleted.RowsAffected(); err != nil {
			return err
		} else if affected != 1 {
			// 库里的准入已变化（例如共用同一数据目录的另一个控制进程重启提升了
			// epoch）：本进程不能宣称已释放，更不能随后删除保护记录。
			return nil
		}
		delete(next, current.ID)
		// 没有事实可核对：重启留下的恢复保护标记没有东西需要核对。
		ss.RecoveryState = "ready"
		ss.StateVersion++
		parked = true
		return appendSupervisionEventTx(ctx, tx, ss, "session.workspace_released", map[string]string{"admissionId": current.ID, "reason": "采集失败且尚未建立基线，释放工作区；恢复时重新申请"}, time.Now().UTC())
	})
	if err != nil || !parked {
		return false, err
	}
	// 目录保护记录在事务提交之后释放：先落库再删记录。失败只记日志——残留记录
	// 只会继续挡住普通写者（安全方向）；下一轮维护、恢复后的准入或停止都会清理它。
	if guardErr := s.discardSupervisionGuardRecord(latest.ID); guardErr != nil {
		log.Printf("[supervision] workspace released but guard record remains: %s", redactAgentText(guardErr.Error()))
	}
	return true, nil
}

// rebindParkedSupervisionAdmission 为已释放工作区的会话重新申请本机准入，并交给
// worker 走正常的 pending → owned 流程（登记目录保护、核对路径）。返回 handled
// 表示本次恢复请求已由本函数处理，调用方不应继续走“已有准入”的恢复路径。
// 这里不碰目录保护记录：新旧准入共用同一条记录，删除可能误删并发请求刚重建的
// 活记录；失效的旧记录由准入时按结果清理。
func (s *Server) rebindParkedSupervisionAdmission(ctx context.Context, previous supervisionSession, automatic bool) (bool, error) {
	if previous.AdmissionID == "" {
		return false, nil
	}
	unlock := s.lockSupervisionWorkspaceGuard(previous.ID)
	defer unlock()
	var exists bool
	if err := s.db.QueryRowContext(ctx, `select exists(select 1 from workspace_admissions where id=? and owner_id=?)`, previous.AdmissionID, previous.ID).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	// 有需要保护的事实却缺准入：不是“已释放”，交给既有恢复路径。
	var bound bool
	if err := s.db.QueryRowContext(ctx, `select exists(select 1 from supervision_project_contexts where session_id=?) or exists(select 1 from supervision_target_controls where session_id=?)`, previous.ID, previous.ID).Scan(&bound); err != nil {
		return true, err
	}
	if bound {
		return true, errWorkspaceAdmissionStale
	}
	now := time.Now().UTC()
	err := s.withSupervisionRequestTx(ctx, previous.ID, now, func(tx *sql.Tx, next map[string]WorkspaceAdmission, ss *supervisionSession) error {
		if ss.StateVersion != previous.StateVersion {
			// 并发请求已重新绑定：同一恢复意图按成功处理。
			if ss.State == "running" && ss.Reason == "waiting_workspace" && ss.AdmissionID != "" && ss.AdmissionID != previous.AdmissionID {
				return nil
			}
			return errSupervisionState
		}
		if supervisionTerminal(ss.State) || ss.State == "draft" || ss.Control == "stop" {
			return errSupervisionState
		}
		if _, ok := next[ss.AdmissionID]; ok {
			return nil
		}
		unbound, err := supervisionSessionUnboundTx(ctx, tx, ss.ID)
		if err != nil {
			return err
		}
		if !unbound {
			return errWorkspaceAdmissionStale
		}
		project, err := supervisionProjectTx(ctx, tx, ss.ProjectID)
		if err != nil {
			return err
		}
		if !s.supervisionProjectRoute(project).local() {
			return errWorkspaceAdmissionStale
		}
		admission, err := s.reserveWorkspaceAdmissionTx(ctx, tx, next, project, ss.ID)
		if err != nil {
			return err
		}
		ss.AdmissionID, ss.AdmissionEpoch = admission.ID, admission.Epoch
		// 与远端重新绑定路径保持一致：等待准入期间同样计时。
		ss.State, ss.Control, ss.Reason, ss.RecoveryState = "running", "", "waiting_workspace", "ready"
		ss.ClockAt = &now
		ss.LeaseOwner, ss.LeaseExpiresAt = "", nil
		ss.LeaseEpoch++
		ss.StateVersion++
		return appendSupervisionEventTx(ctx, tx, ss, "session.resumed", map[string]any{"automatic": automatic, "waitingForAdmission": true}, now)
	})
	return true, err
}

// releaseSupervisionTaskClaimsTx 归还会话认领的任务；用于没有准入可交还的终态会话。
func releaseSupervisionTaskClaimsTx(ctx context.Context, tx *sql.Tx, id string) error {
	rows, err := tx.QueryContext(ctx, `select task_id from task_execution_claims where owner_kind='supervision' and owner_id=?`, id)
	if err != nil {
		return err
	}
	var taskIDs []string
	for rows.Next() {
		var taskID string
		if err := rows.Scan(&taskID); err != nil {
			rows.Close()
			return err
		}
		taskIDs = append(taskIDs, taskID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, taskID := range taskIDs {
		if err := releaseTaskExecutionTx(ctx, tx, taskID, "supervision", id); err != nil {
			return err
		}
	}
	return nil
}
