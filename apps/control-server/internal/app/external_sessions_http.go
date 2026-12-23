package app

// 终端原生会话的 HTTP 入口（docs/59 §7）。

import (
	"database/sql"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	externalPreviewDefaultLimit = 200
	externalPreviewMaxLimit     = 500
)

func (s *Server) listExternalSessions(w http.ResponseWriter, r *http.Request) {
	project, err := s.getProjectByID(r.Context(), chi.URLParam(r, "projectID"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("项目不存在"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	refresh := r.URL.Query().Get("refresh") == "1"
	items, reason, err := s.externalSessionsForProject(r.Context(), project, refresh)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":     items,
		"supported": reason == "",
		"reason":    reason,
	})
}

func (s *Server) previewExternalSession(w http.ResponseWriter, r *http.Request) {
	project, err := s.getProjectByID(r.Context(), chi.URLParam(r, "projectID"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("项目不存在"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	session, err := s.loadExternalSession(r.Context(), chi.URLParam(r, "externalID"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("终端会话不存在"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	runnerID := project.RunnerID
	if runnerID == "" {
		runnerID = project.Runner
	}
	if session.RunnerID != runnerID {
		writeError(w, http.StatusConflict, errors.New("该终端会话不属于当前项目的运行环境"))
		return
	}
	// 同一 runner 上可能有多个项目：预览也只允许 cwd 落在当前项目内的会话，
	// 避免拿着别的项目的 externalID 读到它的内容。
	if same, inside := externalCwdRelation(session.Cwd, project.Path); !same && !inside {
		writeError(w, http.StatusNotFound, errors.New("终端会话不存在"))
		return
	}
	if supported, reason := externalScanSupport(project); !supported {
		writeJSON(w, http.StatusOK, map[string]any{"messages": []Message{}, "events": []Event{}, "nextCursor": "", "supported": false, "reason": reason})
		return
	}
	turns, truncated, err := parseExternalClaudeTranscript(r.Context(), session.sourcePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, errors.New("该终端会话的记录已不存在。"))
			return
		}
		if errors.Is(err, errExternalTranscriptTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, errors.New("该终端会话过大，暂不支持预览。"))
			return
		}
		writeError(w, http.StatusInternalServerError, errors.New("读取终端会话失败，请稍后重试。"))
		return
	}
	items := buildExternalPreviewItems(session, turns)
	// cursor 是「上一页最旧一条的稳定 ID」，不是偏移量：transcript 可能在两次翻页之间
	// 继续增长，按条数偏移切窗口会重叠或跳项。ID 由 session + 行序构成，文件追加不影响旧项。
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = externalPreviewDefaultLimit
	}
	if limit > externalPreviewMaxLimit {
		limit = externalPreviewMaxLimit
	}
	end := len(items)
	if cursor := strings.TrimSpace(r.URL.Query().Get("cursor")); cursor != "" {
		found := -1
		for index := len(items) - 1; index >= 0; index-- {
			if externalPreviewID(items[index]) == cursor {
				found = index
				break
			}
		}
		if found < 0 {
			// 文件被整体改写（不是追加）时旧 ID 找不到：让前端丢弃 cursor 重新从最新一页开始。
			writeJSON(w, http.StatusOK, map[string]any{
				"messages":   []Message{},
				"events":     []Event{},
				"nextCursor": "",
				"total":      len(items),
				"stale":      true,
				"supported":  true,
			})
			return
		}
		end = found
	}
	start := end - limit
	if start < 0 {
		start = 0
	}
	messages := make([]Message, 0, end-start)
	events := make([]Event, 0, end-start)
	for _, item := range items[start:end] {
		if item.message != nil {
			messages = append(messages, *item.message)
		}
		if item.event != nil {
			events = append(events, *item.event)
		}
	}
	nextCursor := ""
	if start > 0 {
		nextCursor = externalPreviewID(items[start])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"messages":   messages,
		"events":     events,
		"nextCursor": nextCursor,
		"total":      len(items),
		"truncated":  truncated,
		"supported":  true,
	})
}

func (s *Server) adoptExternalSessionHandler(w http.ResponseWriter, r *http.Request) {
	project, err := s.getProjectByID(r.Context(), chi.URLParam(r, "projectID"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("项目不存在"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 物化可能插入几千条事件，且会占住唯一那条 SQLite 连接。绑定 service runtime
	// context，客户端 15s 超时断开也不回滚（docs/59 §6.2）。
	ctx := s.runtimeCtx
	if ctx == nil {
		ctx = r.Context()
	}
	conversationID, created, err := s.adoptExternalSession(ctx, project, chi.URLParam(r, "externalID"))
	if err != nil {
		var adoptErr *externalAdoptError
		if errors.As(err, &adoptErr) {
			writeError(w, http.StatusConflict, errors.New(adoptErr.message))
			return
		}
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("终端会话不存在"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.invalidateExternalSessionsCache(project.ID)
	if created {
		s.broadcastConversationEvent(Event{
			ID:             uuid.NewString(),
			ConversationID: conversationID,
			Type:           "conversation.created",
			Payload:        mustJSON(map[string]string{"conversationId": conversationID, "projectId": project.ID}),
			CreatedAt:      time.Now().UTC(),
		})
		s.broadcastStateEvent(stEvProjects, project.ID)
		writeJSON(w, http.StatusCreated, map[string]string{"conversationId": conversationID})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"conversationId": conversationID})
}

// rebuildImportedConversation 处理「原生会话不可用，改用历史重建」。
// 它只重置原生会话身份并置位 pending_context_rebuild；下一轮把已物化的历史拼进 prompt。
func (s *Server) rebuildImportedConversation(w http.ResponseWriter, r *http.Request) {
	conversationID := chi.URLParam(r, "conversationID")
	// 与发送路径保持同一加锁顺序，覆盖发送暂时释放生命周期锁做就绪检查的窗口。
	release, err := s.lockConversationMessageAdmission(r.Context(), conversationID)
	if err != nil {
		writeError(w, http.StatusRequestTimeout, err)
		return
	}
	defer release()
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	if s.rejectCheckpointRewind(w, conversationID) {
		return
	}
	var importSource, status string
	err = s.db.QueryRowContext(r.Context(), `select import_source_path,status from conversations where id=?`, conversationID).Scan(&importSource, &status)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("会话不存在"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if strings.TrimSpace(importSource) == "" {
		writeError(w, http.StatusConflict, errors.New("只有从终端导入的会话可以使用历史重建。"))
		return
	}
	if _, active, err := s.activeRunIDForConversation(r.Context(), conversationID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	} else if (status != "idle" && status != "archived") || active || s.finalizingRunIDForConversation(conversationID) != "" {
		writeError(w, http.StatusConflict, errors.New("请先停止当前运行，再重建会话。"))
		return
	}
	if !s.sessionManager.retireForConfiguration(conversationID) && !s.awaitSessionRetired(conversationID, modelSwitchRetireTimeout) {
		writeError(w, http.StatusConflict, errors.New("原生会话尚未退出，请稍后重试。"))
		return
	}
	if _, err := rebuildConversationSession(r.Context(), s.db, conversationID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.broadcastStateEvent(stEvProjects, "")
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) invalidateExternalSessionsCache(projectID string) {
	s.externalSessionsMu.Lock()
	delete(s.externalSessionsCache, projectID)
	s.externalSessionsMu.Unlock()
}
