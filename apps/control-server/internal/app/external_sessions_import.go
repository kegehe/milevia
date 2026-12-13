package app

// 终端原生会话的认领层（docs/59 §6）：
// 校验 cwd / config dir → 建立 Milevia 会话 → 把 transcript 物化成 messages/events。
// transcript 本身始终是续接的真相，这里只做一次性复制。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

const externalMaxMaterializedEvents = 100_000

type externalAdoptError struct {
	reason  string
	message string
}

func (e *externalAdoptError) Error() string { return e.message }

func externalAdoptFailure(reason, message string) error {
	return &externalAdoptError{reason: reason, message: message}
}

// adoptExternalSession 把一条外部会话变成当前项目的 Milevia 会话，并返回会话 id 与
// 「是否新建」（幂等命中时 false）。事务绑定调用方传入的 ctx（handler 用 service runtime
// context，避免前端断开导致回滚）。
func (s *Server) adoptExternalSession(ctx context.Context, project Project, externalID string) (string, bool, error) {
	session, err := s.loadExternalSession(ctx, externalID)
	if err != nil {
		return "", false, err
	}
	runnerID := project.RunnerID
	if runnerID == "" {
		runnerID = project.Runner
	}
	if session.RunnerID != runnerID {
		return "", false, externalAdoptFailure("runner_mismatch", "该会话不属于当前项目的运行环境，无法继续。")
	}
	if supported, reason := externalScanSupport(project); !supported {
		return "", false, externalAdoptFailure(reason, "当前环境暂不支持导入终端会话。")
	}
	configDirs := s.claudeConfigDirs(ctx, project)
	if len(configDirs) == 0 {
		return "", false, externalAdoptFailure("config_dir_unknown", "无法确定该项目使用的 Claude 配置目录，暂时不能继续该会话。")
	}
	if session.sourceConfigDir != "" {
		matched := false
		for _, dir := range configDirs {
			if sameCleanPath(dir, session.sourceConfigDir) {
				matched = true
				break
			}
		}
		if !matched {
			return "", false, externalAdoptFailure("config_dir_mismatch", "该会话使用的 Claude 配置目录与当前项目不一致，无法继续。")
		}
	}
	same, _ := externalCwdRelation(session.Cwd, project.Path)
	if !same {
		return "", false, externalAdoptFailure("cwd_mismatch", "该会话的工作目录不是项目根目录，无法在 Milevia 中继续；可以先只读预览。")
	}
	info, statErr := os.Stat(session.sourcePath)
	if statErr != nil {
		return "", false, externalAdoptFailure("file_missing", "该会话的终端记录已不存在，无法继续。")
	}
	// 扫描之后文件可能被替换/移动：认领前复核普通文件、身份与 bucket，避免把别的会话
	// 物化到旧 session id 名下。
	if !info.Mode().IsRegular() {
		return "", false, externalAdoptFailure("file_changed", "该会话的终端记录已被替换，请重新扫描后再试。")
	}
	meta, metaErr := readExternalTranscriptMeta(session.sourcePath, info.Size())
	if metaErr != nil || meta.SessionID != session.AgentSessionID {
		return "", false, externalAdoptFailure("file_changed", "该会话的终端记录已变化，请重新扫描后再试。")
	}
	if sameCwd, _ := externalCwdRelation(meta.Cwd, project.Path); !sameCwd {
		return "", false, externalAdoptFailure("cwd_mismatch", "该会话的工作目录不是项目根目录，无法在 Milevia 中继续。")
	}
	if !strings.EqualFold(filepath.Base(filepath.Dir(session.sourcePath)), claudeProjectBucket(project.Path)) {
		return "", false, externalAdoptFailure("cwd_mismatch", "该会话不在当前项目的终端记录目录里，无法继续。")
	}
	if info.Size() < session.fileSize {
		return "", false, externalAdoptFailure("file_changed", "该会话的终端记录已被改写，请重新扫描后再试。")
	}
	if time.Since(info.ModTime()) < externalBusyWindow {
		return "", false, externalAdoptFailure("busy", "该会话可能仍在终端里运行，请先关闭终端中的这个会话。")
	}

	turns, truncated, err := parseExternalClaudeTranscript(ctx, session.sourcePath)
	if err != nil {
		if errors.Is(err, errExternalTranscriptTooLarge) {
			return "", false, externalAdoptFailure("too_large", "该会话过大，暂不支持导入。")
		}
		return "", false, fmt.Errorf("读取终端会话失败: %w", err)
	}
	if truncated {
		return "", false, externalAdoptFailure("too_large", "该会话记录过长，暂不支持导入。")
	}
	if len(turns) == 0 {
		return "", false, externalAdoptFailure("empty", "该会话没有可导入的对话内容。")
	}

	preferences, err := s.readAppPreferences(ctx, s.db.QueryRowContext)
	if err != nil {
		return "", false, err
	}
	permissionMode := preferences.ClaudePermissionMode
	if permissionMode == "" {
		permissionMode = "approval_required"
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback() //nolint:errcheck // harmless after commit

	// 已认领优先：历史重建会换掉 agent_session_id，按 claude_session_id 的兜底查询
	// 找不到它，但 adopted_conversation_id 仍然指向那条仍存在的会话。
	if session.AdoptedConversationID != "" {
		var adoptedProject string
		lookupErr := tx.QueryRowContext(ctx, `select project_id from conversations where id=?`, session.AdoptedConversationID).Scan(&adoptedProject)
		if lookupErr == nil {
			if adoptedProject != project.ID {
				return "", false, externalAdoptFailure("other_project", "该终端会话已属于另一个项目，无法在当前项目中继续。")
			}
			if _, err := tx.ExecContext(ctx, `update external_sessions set parse_state='adopted',seen_at=? where id=?`, time.Now().UTC(), session.ID); err != nil {
				return "", false, err
			}
			if err := tx.Commit(); err != nil {
				return "", false, err
			}
			return session.AdoptedConversationID, false, nil
		}
		if !errors.Is(lookupErr, sql.ErrNoRows) {
			return "", false, lookupErr
		}
	}

	// 幂等：同一个原生会话只允许一条导入会话；属于别的项目则明确拒绝。
	var existingID, existingProject string
	lookupErr := tx.QueryRowContext(ctx, `select id,project_id from conversations where claude_session_id=? and import_source_path<>''`, session.AgentSessionID).Scan(&existingID, &existingProject)
	if lookupErr == nil {
		if existingProject != project.ID {
			return "", false, externalAdoptFailure("other_project", "该终端会话已属于另一个项目，无法在当前项目中继续。")
		}
		if _, err := tx.ExecContext(ctx, `update external_sessions set adopted_conversation_id=?,parse_state='adopted',seen_at=? where id=?`, existingID, time.Now().UTC(), session.ID); err != nil {
			return "", false, err
		}
		if err := tx.Commit(); err != nil {
			return "", false, err
		}
		return existingID, false, nil
	}
	if !errors.Is(lookupErr, sql.ErrNoRows) {
		return "", false, lookupErr
	}

	var imported int
	if err := tx.QueryRowContext(ctx, `select count(*) from conversations where project_id=? and import_source_path<>''`, project.ID).Scan(&imported); err != nil {
		return "", false, err
	}
	if imported >= maxImportedConversationsPerProject {
		return "", false, externalAdoptFailure("limit_reached", fmt.Sprintf("每个项目最多导入 %d 条终端会话，请先删除不再需要的导入会话。", maxImportedConversationsPerProject))
	}

	selection, err := s.profileRouteForNewConversationTx(ctx, tx, nil, runnerID, externalAgentClaude, project.ID)
	if err != nil {
		return "", false, externalAdoptFailure("route_unavailable", "项目当前的 AI 配置不可用，请先在 AI 配置中修复后再试。")
	}
	now := time.Now().UTC()
	conversationID := uuid.NewString()
	lastActivity := now
	if session.EndedAt != nil {
		lastActivity = *session.EndedAt
	}
	createdAt := now
	if session.StartedAt != nil {
		createdAt = *session.StartedAt
	}
	_, err = tx.ExecContext(ctx, `insert into conversations
		(id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,agent_profile_revision_id,project_agent_route_revision_id,execution_policy,status,permission_mode,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at,import_source_path)
		values (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		conversationID, project.ID, session.AgentSessionID, externalAgentClaude, session.AgentSessionID,
		runnerID, selection.ProfileRevisionID, selection.RouteRevisionID, permissionMode, "idle",
		permissionMode, session.Title, lastActivity, 1, 1, 0, createdAt, session.sourcePath)
	if err != nil {
		return "", false, err
	}
	if err := ensureSharedConversationWorkspaceTx(ctx, tx, conversationID, project.ID, createdAt); err != nil {
		return "", false, err
	}
	workspace, err := workspaceSnapshotForConversationTx(ctx, tx, conversationID, project.Path)
	if err != nil {
		return "", false, err
	}
	if err := materializeExternalTurns(ctx, tx, conversationID, workspace, session, turns, permissionMode); err != nil {
		return "", false, err
	}
	userTurns := 0
	for _, turn := range turns {
		for _, message := range turn.Messages {
			if message.Role == "user" {
				userTurns++
				break
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `update external_sessions set adopted_conversation_id=?,parse_state='adopted',user_turns=?,seen_at=? where id=?`, conversationID, userTurns, now, session.ID); err != nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	return conversationID, true, nil
}

// rejectImportedConversationCapability 阻止对导入会话执行会改写原生 transcript 的操作
// （回退、上下文交接、切换隔离工作区）。transcript 是续接的唯一真相，Milevia 不改写它。
func (s *Server) rejectImportedConversationCapability(ctx context.Context, conversationID string) error {
	var source string
	err := s.db.QueryRowContext(ctx, `select import_source_path from conversations where id=?`, conversationID).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(source) != "" {
		return errors.New("该会话从终端导入，不支持回退、上下文交接或隔离工作区。")
	}
	return nil
}

func materializeExternalTurns(ctx context.Context, tx *sql.Tx, conversationID string, workspace runWorkspaceSnapshot, session ExternalSession, turns []externalTranscriptTurn, executionPolicy string) error {
	eventCount := 0
	insertEvent := func(runID, eventType string, payload []byte, at time.Time) error {
		if eventCount >= externalMaxMaterializedEvents {
			return externalAdoptFailure("too_large", "该会话的事件过多，暂不支持导入。")
		}
		if _, err := tx.ExecContext(ctx, `insert into events (id,conversation_id,run_id,type,payload,created_at) values (?,?,?,?,?,?)`,
			uuid.NewString(), conversationID, runID, eventType, string(payload), at); err != nil {
			return err
		}
		eventCount++
		return nil
	}
	for _, turn := range turns {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if turn.empty() {
			continue
		}
		started := turn.StartedAt
		if started.IsZero() {
			started = time.Now().UTC()
		}
		ended := turn.EndedAt
		if ended.IsZero() {
			ended = started
		}
		runID := uuid.NewString()
		if _, err := tx.ExecContext(ctx, `insert into runs
			(id,conversation_id,agent_id,agent_runtime_id,execution_policy,workspace_id,workspace_path,workspace_branch,workspace_base_revision,agent_run_id,status,created_at,completed_at)
			values (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			runID, conversationID, externalAgentClaude, session.RunnerID, executionPolicy,
			workspace.ID, workspace.Path, workspace.Branch, workspace.BaseRevision,
			session.AgentSessionID, "completed", started, ended); err != nil {
			return err
		}
		for _, message := range turn.Messages {
			messageAt := message.CreatedAt
			if messageAt.IsZero() {
				messageAt = started
			}
			if _, err := tx.ExecContext(ctx, `insert into messages
				(id,conversation_id,run_id,role,content,client_request_id,parent_tool_use_id,created_at)
				values (?,?,?,?,?,'','',?)`,
				uuid.NewString(), conversationID, runID, message.Role, message.Content, messageAt); err != nil {
				return err
			}
		}
		for _, event := range turn.Events {
			eventAt := event.CreatedAt
			if eventAt.IsZero() {
				eventAt = started
			}
			if err := insertEvent(runID, event.Type, event.Payload, eventAt); err != nil {
				return err
			}
		}
		if err := insertEvent(runID, "run.completed", []byte(`{"status":"completed"}`), ended); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) loadExternalSession(ctx context.Context, externalID string) (ExternalSession, error) {
	var session ExternalSession
	var startedAt, endedAt sql.NullTime
	var adopted sql.NullString
	err := s.db.QueryRowContext(ctx, `select id,runner_id,agent_id,agent_session_id,source_path,source_config_dir,cwd,title,git_branch,model,cli_version,user_turns,started_at,ended_at,file_mtime_ms,file_size,parse_state,adopted_conversation_id
		from external_sessions where id=?`, externalID).Scan(
		&session.ID, &session.RunnerID, &session.AgentID, &session.AgentSessionID, &session.sourcePath,
		&session.sourceConfigDir, &session.Cwd, &session.Title, &session.GitBranch, &session.Model,
		&session.CLIVersion, &session.UserTurns, &startedAt, &endedAt, &session.fileMTimeUnix,
		&session.fileSize, &session.parseState, &adopted)
	if err != nil {
		return ExternalSession{}, err
	}
	if startedAt.Valid {
		value := startedAt.Time
		session.StartedAt = &value
	}
	if endedAt.Valid {
		value := endedAt.Time
		session.EndedAt = &value
	}
	if adopted.Valid {
		session.AdoptedConversationID = adopted.String
	}
	session.fileMTime = time.UnixMilli(session.fileMTimeUnix)
	return session, nil
}
