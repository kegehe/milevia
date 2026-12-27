package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

var (
	errDesktopHandoffTargetChanged = errors.New("项目会话或工作区已经变化，请重新确认")
	errDesktopHandoffBusy          = errors.New("目标会话正在运行或收尾，请稍后重试")
)

type desktopHandoffTarget struct {
	ProjectID   string `json:"projectId"`
	WorkspaceID string `json:"workspaceId"`
	Path        string `json:"path"`
	Runner      string `json:"runner"`
	Agent       string `json:"agent"`
	Policy      string `json:"policy"`
}

func desktopHandoffTargetFor(conversation Conversation, workspace runWorkspaceSnapshot, runner string) desktopHandoffTarget {
	return desktopHandoffTarget{
		ProjectID: conversation.ProjectID, WorkspaceID: workspace.ID, Path: workspace.Path,
		Runner: runner, Agent: conversation.AgentID, Policy: conversation.executionPolicy(),
	}
}

func readDesktopHandoffTarget(ctx context.Context, tx *sql.Tx, id string) (desktopHandoffTarget, error) {
	var c Conversation
	var root, runner string
	err := tx.QueryRowContext(ctx, `select c.project_id,c.agent_id,c.agent_session_id,c.execution_policy,c.permission_mode,
 p.path,coalesce(nullif(p.runner_id,''),p.runner)
 from conversations c join projects p on p.id=c.project_id where c.id=?`, id).
		Scan(&c.ProjectID, &c.AgentID, &c.AgentSessionID, &c.ExecutionPolicy, &c.PermissionMode, &root, &runner)
	if err != nil {
		return desktopHandoffTarget{}, err
	}
	workspace, err := workspaceSnapshotForConversationTx(ctx, tx, id, root)
	return desktopHandoffTargetFor(c, workspace, runner), err
}

func (s *Server) getDesktopHandoffTarget(w http.ResponseWriter, r *http.Request) {
	if s.config.SessionToken == "" {
		writeError(w, http.StatusForbidden, errors.New("桌面转交需要本机桌面会话"))
		return
	}
	conversationID := chi.URLParam(r, "conversationID")
	if requestID := r.URL.Query().Get("clientRequestId"); requestID != "" {
		w.Header().Set("Cache-Control", "no-store")
		if _, err := uuid.Parse(requestID); err != nil {
			writeError(w, http.StatusBadRequest, errors.New("转交请求 ID 无效"))
			return
		}
		message, found, err := messageForClientRequest(r.Context(), s.db, conversationID, requestID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if !found || message.RunID == "" {
			writeError(w, http.StatusNotFound, errors.New("未找到转交回执"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"runId": message.RunID})
		return
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	target, err := readDesktopHandoffTarget(r.Context(), tx, conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, err)
		return
	}
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, target)
}

func (s *Server) sendDesktopHandoff(w http.ResponseWriter, r *http.Request) {
	if s.config.SessionToken == "" {
		writeError(w, http.StatusForbidden, errors.New("桌面转交需要本机桌面会话"))
		return
	}
	var input struct {
		ClientRequestID string               `json:"clientRequestId"`
		Content         string               `json:"content"`
		Target          desktopHandoffTarget `json:"target"`
		Attachments     []MessageAttachment  `json:"attachments"`
	}
	if !decode(w, r, &input) {
		return
	}
	if _, err := uuid.Parse(input.ClientRequestID); err != nil || input.Target.ProjectID == "" {
		writeError(w, http.StatusBadRequest, errors.New("需要已确认的会话目标与请求 ID"))
		return
	}
	record := &runStartRecord{Desktop: &input.Target}
	msg, runID, _, status, err := s.startMessage(r.Context(), chi.URLParam(r, "conversationID"),
		input.Content, input.ClientRequestID, record, input.Attachments)
	if err != nil {
		writeError(w, status, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"message": msg, "runId": runID})
}
