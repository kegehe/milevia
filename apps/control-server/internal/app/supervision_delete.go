package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// 删除只允许草稿或已结束的会话。活动会话必须先停止并完成资源收敛；删除会连同
// 该会话的角色会话、过程、证据、产物与基线引用一起清除，不可恢复。
func (s *Server) deleteSupervisionSession(ctx context.Context, id string, version int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ss, err := loadSupervisionSession(ctx, tx, id)
	if err != nil {
		return err
	}
	if err := requireSupervisionVersion(&ss, version); err != nil {
		return err
	}
	if ss.State != "draft" {
		if !supervisionTerminal(ss.State) {
			return errors.New("请先停止托管并等待资源收敛，再删除会话")
		}
		if err := requireSupervisionReleasedTx(ctx, tx, ss); err != nil {
			return err
		}
	}
	var admitted bool
	if err := tx.QueryRowContext(ctx, `select exists(select 1 from workspace_admissions where owner_id=?)`, id).Scan(&admitted); err != nil {
		return err
	}
	if admitted {
		return errWorkspaceNotQuiescent
	}
	executions, err := supervisionSessionExecutionsTx(ctx, tx, id)
	if err != nil {
		return err
	}
	conversations, err := supervisionRoleConversationsTx(ctx, tx, id)
	if err != nil {
		return err
	}
	// 墓碑让“删库”与“删文件”之间崩溃可恢复：事务里记下待清理的产物目录，提交后
	// 删文件并撤墓碑；进程在中间退出时，下次启动补做清理。
	tombstone, _ := json.Marshal(executions)
	if _, err := tx.ExecContext(ctx, `insert into supervision_deleted_sessions(id,executions,deleted_at) values (?,?,?)
		on conflict(id) do update set executions=excluded.executions,deleted_at=excluded.deleted_at`, id, string(tombstone), time.Now().UTC()); err != nil {
		return err
	}
	// task_runs 保留完整的托管输入快照，删除角色对话只会清空它的外键。
	// 同时清除这次托管写入任务看板的执行历史，并接回更早的执行记录。
	if _, err := tx.ExecContext(ctx, `delete from task_events
		where task_run_id in (select id from task_runs where execution_source='supervision' and execution_owner_id=?)
			or (type in ('supervision.finalized','supervision.stopped') and json_extract(payload,'$.sessionId')=?);
		update tasks set last_task_run_id=(
			select id from task_runs where task_id=tasks.id
				and not (execution_source='supervision' and execution_owner_id=?)
			order by sequence desc,id desc limit 1
		) where last_task_run_id in (select id from task_runs where execution_source='supervision' and execution_owner_id=?);
		delete from task_runs where execution_source='supervision' and execution_owner_id=?`, id, id, id, id, id); err != nil {
		return err
	}
	// 角色会话是托管为本次会话创建的专属会话；删除会话后不应留下指向它的死链。
	for _, conversationID := range conversations {
		if _, err := tx.ExecContext(ctx, `update git_task_records set conversation_id='' where conversation_id=?`, conversationID); err != nil {
			return err
		}
		if err := deleteConversationNotificationsTx(ctx, tx, conversationID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `delete from conversations where id=?`, conversationID); err != nil {
			return err
		}
	}
	// 引用上下文的子表没有级联，先显式删除，避免外键顺序问题。运行归属表按会话
	// 兜底清理：角色会话删除会级联掉绝大多数行，但归属表没有会话外键，残留行会
	// 指向一个已不存在的会话。
	for _, statement := range []string{
		`delete from supervision_context_state where session_id=?`,
		`delete from supervision_plan_versions where session_id=?`,
		`delete from supervision_conversation_links where session_id=?`,
		`delete from supervision_run_links where session_id=?`,
		`delete from supervision_sessions where id=?`,
	} {
		if _, err := tx.ExecContext(ctx, statement, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// 提交之后的清理不继承请求上下文：客户端超时或断开不能让已经生效的删除半途
	// 而废。提交之后也不再返回错误：会话已经删除，清理失败只能如实记日志并留下
	// 墓碑让下次启动补做——让一次成功的删除看起来像失败更糟。
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	artifactsErr := s.removeSupervisionArtifactDirectories(executions)
	if artifactsErr != nil {
		log.Printf("[supervision] session %s deleted but artifacts remain: %s", id, redactAgentText(artifactsErr.Error()))
	}
	// 目录保护记录：会话行已不存在，没有别的路径会再清理它；残留记录会一直挡住
	// 这个目录，并指认一个已经删掉的会话。
	unlock := s.lockSupervisionWorkspaceGuard(id)
	guardErr := s.discardSupervisionGuardRecordIfPresent(id)
	unlock()
	if guardErr != nil {
		log.Printf("[supervision] deleted session %s still has a guard record: %s", id, redactAgentText(guardErr.Error()))
	}
	// 墓碑只在两件事都完成之后撤掉；否则它就是后续补做清理的依据。留着墓碑就置位，
	// 让 worker 在本进程内重试，而不是等到下次启动。
	if artifactsErr == nil && guardErr == nil {
		if _, err := s.db.ExecContext(cleanupCtx, `delete from supervision_deleted_sessions where id=?`, id); err != nil {
			log.Printf("[supervision] session %s deleted but its tombstone remains: %s", id, redactAgentText(err.Error()))
			s.supervisionCleanupPending.Store(true)
		}
	} else {
		s.supervisionCleanupPending.Store(true)
	}
	// 指向角色会话的通知已一并删除：让客户端重拉未读列表；内存里残留的角色会话
	// 对象也要标记停止。
	s.broadcastStateEvent(stEvNotifications, ss.ProjectID)
	if len(conversations) > 0 {
		s.projectLifecycleMu.Lock()
		previous := s.stopConversationSessions(conversations)
		s.projectLifecycleMu.Unlock()
		for _, session := range previous {
			go session.Stop()
		}
	}
	// 不再被任何会话引用的基线版本与正文立即回收。回收失败不影响已经完成的删除：
	// 记日志，后续删除或重启后的维护还会再回收一次。
	if err := s.pruneSupervisionCAS(cleanupCtx); err != nil {
		log.Printf("[supervision] session %s deleted but baseline reclamation failed: %s", id, redactAgentText(err.Error()))
	}
	return nil
}

func migrateSupervisionDeletedSessions(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `create table if not exists supervision_deleted_sessions (
		id text primary key,
		executions text not null default '[]',
		deleted_at datetime not null
	)`)
	return err
}

// supervisionArtifactExecutionDirectory 只接受单个安全目录名：产物目录按执行 ID
// 分目录，整目录删除不能被数据库里的异常值带出存储根。
func supervisionArtifactExecutionDirectory(root, execution string) (string, bool) {
	if execution == "" || execution == "." || execution == ".." || len(execution) > 128 || strings.ContainsAny(execution, `/\:`) || strings.ContainsRune(execution, 0) {
		return "", false
	}
	return filepath.Join(root, "supervision", "artifacts", execution), true
}

// removeSupervisionArtifactDirectories 删除这些执行的产物目录，返回没能删掉的部分。
// 调用方据此决定是否保留墓碑：删不掉就留着，下次启动再试。
func (s *Server) removeSupervisionArtifactDirectories(executions []string) error {
	root := s.checkpointStorageRoot()
	var failed []error
	for _, execution := range executions {
		if directory, ok := supervisionArtifactExecutionDirectory(root, execution); ok {
			if err := os.RemoveAll(directory); err != nil {
				failed = append(failed, fmt.Errorf("%s: %w", execution, err))
			}
		}
	}
	return errors.Join(failed...)
}

// sweepSupervisionDeletedSessions 补做上次删除没来得及完成的产物与目录保护记录
// 清理。删除已经提交，这里只做清理并撤墓碑；删不掉、墓碑内容损坏都原样留着并
// 如实报告。
func (s *Server) sweepSupervisionDeletedSessions(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `select id,executions from supervision_deleted_sessions order by deleted_at limit 100`)
	if err != nil {
		return err
	}
	type tombstone struct{ id, executions string }
	var pending []tombstone
	for rows.Next() {
		var item tombstone
		if err := rows.Scan(&item.id, &item.executions); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close() // 单连接：先读完再写，不能在迭代中嵌套查询。
	var failed []error
	for _, item := range pending {
		var executions []string
		if json.Unmarshal([]byte(item.executions), &executions) != nil {
			// 不知道该删什么：不能假装清理完成，保留原样并报告。
			failed = append(failed, fmt.Errorf("已删除会话 %s 的产物清单损坏", item.id))
			continue
		}
		if err := s.removeSupervisionArtifactDirectories(executions); err != nil {
			failed = append(failed, err)
			continue // 墓碑留着，下次启动再试。
		}
		// 目录保护记录同样只在这里补做：会话行已不存在，别处不会再清理它。
		unlock := s.lockSupervisionWorkspaceGuard(item.id)
		guardErr := s.discardSupervisionGuardRecordIfPresent(item.id)
		unlock()
		if guardErr != nil {
			failed = append(failed, guardErr)
			continue // 墓碑留着，下次启动再试。
		}
		if _, err := s.db.ExecContext(ctx, `delete from supervision_deleted_sessions where id=?`, item.id); err != nil {
			return err
		}
	}
	return errors.Join(failed...)
}

// supervisionSessionExecutionsTx 返回会话的全部执行 ID。产物目录按执行分目录，
// 目录在产物登记之前就已创建（浏览器检查先写驱动与截图再登记），只按已登记的
// 产物行清理会漏掉登记失败或中断的执行。
func supervisionSessionExecutionsTx(ctx context.Context, tx *sql.Tx, id string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `select execution_id from supervision_work_items where session_id=? order by execution_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		items = append(items, value)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Strings(items)
	return items, nil
}

func supervisionRoleConversationsTx(ctx context.Context, tx *sql.Tx, id string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `select conversation_id from supervision_conversation_links where session_id=?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		items = append(items, value)
	}
	return items, rows.Err()
}

func (s *Server) deleteSupervisionHTTP(w http.ResponseWriter, r *http.Request) {
	version, err := strconv.ParseInt(r.URL.Query().Get("stateVersion"), 10, 64)
	if err != nil || version <= 0 {
		writeError(w, http.StatusBadRequest, errors.New("缺少有效的状态版本"))
		return
	}
	if err := s.deleteSupervisionSession(r.Context(), chi.URLParam(r, "supervisionID"), version); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
