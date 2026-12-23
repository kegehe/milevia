package app

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"time"

	"github.com/go-chi/chi/v5"
)

const checkpointRewindReceiptRetention = 24 * time.Hour

var checkpointRewindRequestID = regexp.MustCompile(`^[A-Za-z0-9-]{1,80}$`)
var errCheckpointRewindRunning = errors.New("这条会话已有回退在进行，请等待原操作完成。")

const checkpointRewindInterruptedCode = "checkpoint_rewind_interrupted"
const checkpointRewindInterruptedMessage = "电脑端回退中断，文件或对话可能已改动。请刷新会话并检查工作区。"

type checkpointRewindReceipt struct {
	RequestID string `json:"requestId"`
	// 零表示仍在执行。终态保存原回退接口的状态码及面向用户的错误信息。
	Status int    `json:"status"`
	Code   string `json:"code,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (s *Server) migrateCheckpointRewindRequests(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `create table if not exists checkpoint_rewind_requests (
		conversation_id text not null references conversations(id) on delete cascade,
		request_id text not null,
		checkpoint_id text not null,
		mode text not null,
		status integer not null default 0,
		code text not null default '',
		error text not null default '',
		finished_at datetime,
		primary key (conversation_id,request_id)
	);
	create unique index if not exists checkpoint_rewind_active on checkpoint_rewind_requests(conversation_id) where status=0;`); err != nil {
		return err
	}
	// 如果上次在写盘中退出，无法断定已经完成了哪些步骤。保留结果供查询，避免重放写操作。
	_, err := s.db.ExecContext(ctx, `update checkpoint_rewind_requests set status=?,code=?,error=?,finished_at=? where status=0`,
		http.StatusConflict, checkpointRewindInterruptedCode, checkpointRewindInterruptedMessage, time.Now().UTC())
	return err
}

func (s *Server) startCheckpointRewind(w http.ResponseWriter, r *http.Request) {
	var input struct {
		rewindRequest
		RequestID string `json:"requestId"`
	}
	if !decodeLimited(w, r, &input, "invalid rewind request") {
		return
	}
	if !checkpointRewindRequestID.MatchString(input.RequestID) || input.Fork {
		writeError(w, http.StatusBadRequest, errors.New("回退请求参数无效"))
		return
	}
	if err := normalizeRewindRequest(&input.rewindRequest); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	conversationID := chi.URLParam(r, "conversationID")
	// 与上下文交接共用关闭约定：在触碰数据库前登记 worker 生命周期。
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		writeError(w, http.StatusServiceUnavailable, errors.New("control service is shutting down"))
		return
	}
	s.runWG.Add(1)
	s.mu.Unlock()
	workerStarted := false
	defer func() {
		if !workerStarted {
			s.runWG.Done()
		}
	}()
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `delete from checkpoint_rewind_requests where status<>0 and finished_at<?`, time.Now().UTC().Add(-checkpointRewindReceiptRetention)); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 如果上一次任务退出时没能保存终态，另一个客户端也能继续使用这条会话。
	owner, _ := s.checkpointRewinds.Load(conversationID)
	runningID, _ := owner.(string)
	if _, err := tx.ExecContext(ctx, `update checkpoint_rewind_requests set status=?,code=?,error=?,finished_at=?
		where conversation_id=? and status=0 and request_id<>?`, http.StatusConflict, checkpointRewindInterruptedCode,
		checkpointRewindInterruptedMessage, time.Now().UTC(), conversationID, runningID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	result, err := tx.ExecContext(ctx, `insert or ignore into checkpoint_rewind_requests(conversation_id,request_id,checkpoint_id,mode)
		select id,?,?,? from conversations where id=?`, input.RequestID, input.CheckpointID, input.Mode, conversationID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	receipt := checkpointRewindReceipt{RequestID: input.RequestID}
	if inserted == 0 {
		var checkpointID, mode string
		err := tx.QueryRowContext(ctx, `select checkpoint_id,mode,status,code,error from checkpoint_rewind_requests
			where conversation_id=? and request_id=?`, conversationID, input.RequestID).
			Scan(&checkpointID, &mode, &receipt.Status, &receipt.Code, &receipt.Error)
		if errors.Is(err, sql.ErrNoRows) {
			var exists bool
			if err := tx.QueryRowContext(ctx, `select exists(select 1 from conversations where id=?)`, conversationID).Scan(&exists); err != nil {
				writeError(w, http.StatusInternalServerError, err)
			} else if !exists {
				writeError(w, http.StatusNotFound, errors.New("conversation not found"))
			} else {
				writeError(w, http.StatusConflict, errCheckpointRewindRunning)
			}
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if checkpointID != input.CheckpointID || mode != input.Mode {
			writeError(w, http.StatusConflict, errors.New("此回退请求编号已用于其他回退"))
			return
		}
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	if _, running := s.checkpointRewinds.LoadOrStore(conversationID, input.RequestID); running {
		writeError(w, http.StatusConflict, errCheckpointRewindRunning)
		return
	}
	if err := tx.Commit(); err != nil {
		s.checkpointRewinds.Delete(conversationID)
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	workerStarted = true
	go s.runCheckpointRewindRequest(conversationID, input.RequestID, input.rewindRequest)
	writeJSON(w, http.StatusAccepted, receipt)
}

func (s *Server) runCheckpointRewindRequest(conversationID, requestID string, request rewindRequest) {
	defer s.runWG.Done()
	defer s.checkpointRewinds.Delete(conversationID)
	var receipt rpcResponse
	defer func() {
		if cause := recover(); cause != nil {
			log.Printf("[checkpoint] rewind request %s interrupted: %v", requestID, cause)
			receipt = rpcResponse{Status: http.StatusInternalServerError, Code: checkpointRewindInterruptedCode, Error: checkpointRewindInterruptedMessage}
		}
		// 服务关闭会取消运行上下文，仍在关闭数据库前记录准确的回执。
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := s.db.ExecContext(ctx, `update checkpoint_rewind_requests set status=?,code=?,error=?,finished_at=?
			where conversation_id=? and request_id=?`, receipt.Status, receipt.Code, receipt.Error, time.Now().UTC(), conversationID, requestID); err != nil {
			log.Printf("[checkpoint] save rewind request %s result: %v", requestID, err)
		}
	}()
	response := httptest.NewRecorder()
	s.applyCheckpointRewind(response, s.runtimeCtx, conversationID, request)
	receipt.Status = response.Code
	if response.Code >= http.StatusBadRequest {
		receipt = relayErrorResponse(response.Code, response.Body.Bytes())
	}
}

func (s *Server) getCheckpointRewind(w http.ResponseWriter, r *http.Request) {
	requestID := r.URL.Query().Get("requestId")
	if !checkpointRewindRequestID.MatchString(requestID) {
		writeError(w, http.StatusBadRequest, errors.New("回退请求编号无效"))
		return
	}
	ctx := r.Context()
	conversationID := chi.URLParam(r, "conversationID")
	receipt, err := s.checkpointRewindReceipt(ctx, conversationID, requestID)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "checkpoint_rewind_not_found", "error": "电脑端未找到这次回退的回执。"})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if owner, _ := s.checkpointRewinds.Load(conversationID); receipt.Status == 0 && owner != requestID {
		// 任务已经退出但终态未能落库。只补回执，不重跑工作区操作。
		if _, err := s.db.ExecContext(ctx, `update checkpoint_rewind_requests set status=?,code=?,error=?,finished_at=?
			where conversation_id=? and request_id=? and status=0`, http.StatusConflict, checkpointRewindInterruptedCode,
			checkpointRewindInterruptedMessage, time.Now().UTC(), conversationID, requestID); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		receipt, err = s.checkpointRewindReceipt(ctx, conversationID, requestID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, receipt)
}

func (s *Server) checkpointRewindReceipt(ctx context.Context, conversationID, requestID string) (checkpointRewindReceipt, error) {
	receipt := checkpointRewindReceipt{RequestID: requestID}
	err := s.db.QueryRowContext(ctx, `select status,code,error from checkpoint_rewind_requests
		where conversation_id=? and request_id=?`, conversationID, requestID).Scan(&receipt.Status, &receipt.Code, &receipt.Error)
	return receipt, err
}
