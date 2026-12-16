package app

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
)

func (s *Server) remoteSupervisionOperations() map[string]remoteOperation {
	const sessionPath = "/api/supervision/{supervisionID}"
	paths := []string{"supervisionID"}
	return map[string]remoteOperation{
		"supervision.list":         {Method: http.MethodGet, Path: "/supervision", Query: true, MaxBytes: 320 << 10, Label: "托管会话列表", Handle: s.listSupervisionHTTP},
		"supervision.capabilities": {Method: http.MethodGet, Path: "/supervision/capabilities", Handle: s.supervisionCapabilitiesHTTP},
		"supervision.create":       {Method: http.MethodPost, Path: "/supervision", Handle: s.remoteSupervisionWrite(s.createSupervisionHTTP)},
		"supervision.status":       {Method: http.MethodGet, Scope: relayScopeAPI, Path: sessionPath, PathParams: paths, MaxBytes: 320 << 10, Label: "托管状态", Handle: s.remoteSupervisionSession(s.remoteSupervisionStatusHTTP)},
		"supervision.process":      {Method: http.MethodGet, Scope: relayScopeAPI, Path: sessionPath + "/process", PathParams: paths, Query: true, MaxBytes: 320 << 10, Label: "托管过程", Handle: s.remoteSupervisionSession(s.remoteSupervisionProcessHTTP)},
		"supervision.start":        {Method: http.MethodPost, Scope: relayScopeAPI, Path: sessionPath + "/start", PathParams: paths, Handle: s.remoteSupervisionSession(s.remoteSupervisionWrite(s.startSupervisionHTTP))},
		"supervision.control":      {Method: http.MethodPost, Scope: relayScopeAPI, Path: sessionPath + "/control", PathParams: paths, Handle: s.remoteSupervisionSession(s.remoteSupervisionWrite(s.supervisionControlHTTP))},
		"supervision.delete":       {Method: http.MethodDelete, Scope: relayScopeAPI, Path: sessionPath, PathParams: paths, Query: true, Handle: s.remoteSupervisionSession(s.deleteSupervisionHTTP)},
		"supervision.answer":       {Method: http.MethodPost, Scope: relayScopeAPI, Path: sessionPath + "/questions/{questionID}/answer", PathParams: []string{"supervisionID", "questionID"}, Handle: s.remoteSupervisionSession(s.remoteSupervisionWrite(s.supervisionAnswerHTTP))},
		"supervision.instructions": {Method: http.MethodPost, Scope: relayScopeAPI, Path: sessionPath + "/instructions", PathParams: paths, Handle: s.remoteSupervisionSession(s.remoteSupervisionWrite(s.supervisionInstructionHTTP))},
	}
}

func (s *Server) remoteSupervisionSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var exists bool
		err := s.db.QueryRowContext(r.Context(), `select exists(select 1 from supervision_sessions where id=? and project_id=?)`, chi.URLParam(r, "supervisionID"), chi.URLParam(r, "projectID")).Scan(&exists)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if !exists {
			writeSupervisionHTTPError(w, sql.ErrNoRows)
			return
		}
		next(w, r)
	}
}

func (s *Server) remoteSupervisionWrite(next http.HandlerFunc) http.HandlerFunc {
	handler := s.supervisionRequestMiddleware(next)
	return func(w http.ResponseWriter, r *http.Request) {
		var envelope struct {
			RequestKey string          `json:"requestKey"`
			Input      json.RawMessage `json:"input"`
		}
		if !decode(w, r, &envelope) {
			return
		}
		if envelope.RequestKey == "" || len(envelope.Input) == 0 || envelope.Input[0] != '{' {
			writeError(w, http.StatusBadRequest, errors.New("托管操作需要请求标识和操作内容"))
			return
		}
		r.Header.Set(supervisionIdempotencyHeader, envelope.RequestKey)
		r.Body = io.NopCloser(bytes.NewReader(envelope.Input))
		handler.ServeHTTP(w, r)
	}
}

func (s *Server) remoteSupervisionStatusHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "supervisionID")
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	ss, err := loadSupervisionSession(ctx, tx, id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	wait, err := loadSupervisionWait(ctx, tx, ss)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	progress, err := supervisionProgressTx(ctx, tx, ss, wait)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	protection, err := supervisionProtectionViewTx(ctx, tx, ss)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	rows, err := tx.QueryContext(ctx, `select id,task_id,question from supervision_questions where session_id=? and answered_at is null and expired=0 order by created_at,id limit 20`, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer rows.Close()
	questions := []map[string]string{}
	// Keep the oldest unanswered questions actionable even when many long
	// questions would otherwise push the entire reply past the relay limit.
	remaining := 224 << 10
	for rows.Next() {
		var questionID, taskID, question string
		if err := rows.Scan(&questionID, &taskID, &question); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		entry := map[string]string{"id": questionID, "taskId": taskID, "question": question}
		remaining -= len(mustJSON(entry)) + 1
		if remaining < 0 {
			break
		}
		questions = append(questions, entry)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := rows.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	response := map[string]any{"session": ss, "progress": progress, "protection": protection, "questions": questions, "serverTime": time.Now().UTC()}
	if result, err := supervisionResultTx(ctx, tx, ss, true); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	} else if result != nil {
		response["result"] = result
	}
	if captureError, err := supervisionCaptureError(ctx, tx, ss); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	} else if captureError != "" {
		response["captureError"] = captureError
	}
	if message, err := supervisionSchedulerDiagnostic(ctx, tx, ss); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	} else if message != "" {
		response["schedulerError"] = supervisionProcessPreview(message)
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) remoteSupervisionProcessHTTP(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	query.Set("outputOnly", "1")
	query.Set("compact", "1")
	r.URL.RawQuery = query.Encode()
	s.supervisionProcessHTTP(w, r)
}
