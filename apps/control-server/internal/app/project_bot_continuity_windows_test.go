//go:build windows

package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestProjectBotProjectStatuses(t *testing.T) {
	t.Run("stop", func(t *testing.T) { testProjectBotProjectStatuses(t, false) })
	t.Run("worker exit during chat", func(t *testing.T) { testProjectBotProjectStatuses(t, true) })
}

func testProjectBotProjectStatuses(t *testing.T, uncertainWorker bool) {
	t.Helper()
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into projects(id,name,path,runner,git_branch,claude_ready,created_at) values('other-project','Other',?,'windows-local','',1,?)`, t.TempDir(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into conversations(id,project_id,claude_session_id,status,title,is_current,last_activity_at,created_at) values
('running-conversation','other-project','running-session','running','正在执行的会话',0,'2026-12-17 12:00:00',CURRENT_TIMESTAMP),
('idle-conversation','other-project','idle-session','idle','较新的空闲会话',1,'2026-12-17 12:01:00',CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		response := httptest.NewRecorder()
		s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/statuses", nil))
		var statuses []projectStatusItem
		if err := json.Unmarshal(response.Body.Bytes(), &statuses); err != nil || response.Code != http.StatusOK || len(statuses) != 2 {
			t.Fatalf("statuses=%s err=%v", response.Body, err)
		}
		for _, status := range statuses {
			if status.ID == "other-project" {
				if status.BotActivity != "" || status.Running != 1 || status.ConversationCount != 2 || status.ActiveTitle != "正在执行的会话" {
					t.Fatalf("other project's status=%+v", status)
				}
				continue
			}
			if status.BotActivity != want || status.Running != 0 || status.ConversationCount != 0 {
				t.Fatalf("status=%+v want activity=%q", status, want)
			}
		}
	}
	claim := func() projectBotTurn {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim: %+v %v", turn, err)
		}
		return turn
	}
	check("")
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "核对清单", RequestID: "survey"})
	if err != nil {
		t.Fatal(err)
	}
	check("") // A message waiting for a slot does not occupy it.
	chat := claim()
	check("replying")
	if _, err := (&projectBotBridge{server: s, turn: chat}).applyChatTool(ctx, "create_task", projectBotChatAction{
		MessageID: chat.ChatThrough, Title: "核对清单", Text: "读取并核对清单", Kind: "research",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	check("")
	worker := claim()
	if worker.TaskID == "" {
		t.Fatal("expected a Worker turn")
	}
	check("working")
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "进度如何？", RequestID: "progress"}); err != nil {
		t.Fatal(err)
	}
	chat = claim()
	check("working")
	if uncertainWorker {
		if err := s.finishProjectBotTurn(ctx, worker, "", false, context.DeadlineExceeded); err != nil {
			t.Fatal(err)
		}
		check("replying")
		if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
			t.Fatal(err)
		}
		check("checking_exit")
		if err := s.finishProjectBotTurn(ctx, worker, "", true, context.Canceled); err != nil {
			t.Fatal(err)
		}
		check("")
		return
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "立即停止", RequestID: "stop"}); err != nil {
		t.Fatal(err)
	}
	check("stopping")
	if err := s.finishProjectBotTurn(ctx, worker, "", false, context.Canceled); err != nil {
		t.Fatal(err)
	}
	check("checking_exit")
	if err := s.finishProjectBotTurn(ctx, worker, "", true, context.Canceled); err != nil {
		t.Fatal(err)
	}
	check("")
}

func TestProjectBotBoardReviewUsesBotOwnership(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into tasks(id,project_id,title,description,status,created_at,updated_at) values
('managed','bot-project','由 Bot 复核','由 Bot 复核','todo',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
('manual','bot-project','人工验收','人工验收','awaiting_review',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
		Mode: "chat", Text: "交办这张卡片", TaskIDs: []string{"managed"}, RequestID: "board-review",
	})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim: %+v %v", chat, err)
	}
	bridge := &projectBotBridge{server: s, turn: chat}
	if _, err := bridge.applyChatTool(ctx, "create_task", projectBotChatAction{MessageID: chat.ChatThrough, Title: "由 Bot 复核", Text: "核对代码", BoardTaskID: "managed"}); err != nil {
		t.Fatal(err)
	}
	for _, request := range []struct{ method, path, body string }{
		{http.MethodPatch, "/api/tasks/managed", `{"description":"更换要求"}`},
		{http.MethodPatch, "/api/tasks/managed", `{"description":"由 Bot 复核","status":"action_required"}`},
		{http.MethodPatch, "/api/tasks/managed", `{"description":"由 Bot 复核","predecessorTaskIds":["manual"]}`},
		{http.MethodPost, "/api/tasks/managed/dependencies", `{"predecessorTaskId":"manual"}`},
		{http.MethodPut, "/api/tasks/managed/dependencies", `{"predecessorTaskIds":["manual"]}`},
	} {
		response := httptest.NewRecorder()
		s.routes().ServeHTTP(response, httptest.NewRequest(request.method, request.path, strings.NewReader(request.body)))
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "任务由 Bot 接管") {
			t.Fatalf("managed board task edit: %s %s, status=%d body=%s", request.method, request.path, response.Code, response.Body)
		}
	}
	response := httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/tasks/managed", nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("Bot-owned task deletion status=%d body=%s", response.Code, response.Body)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "update project_bot_tasks set state='review' where assignment_id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	if err := touchProjectBot(ctx, tx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertTaskStatus(t, s, "managed", taskAwaitingReview)
	response = httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/tasks/managed", strings.NewReader(`{"description":"由 Bot 复核","pinned":true}`)))
	task, err := s.taskByID(ctx, "managed")
	if response.Code != http.StatusOK || err != nil || !task.Pinned || task.Status != taskAwaitingReview {
		t.Fatalf("pin changed Bot review task unexpectedly: status=%d task=%+v err=%v", response.Code, task, err)
	}
	response = httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/managed/review", strings.NewReader(`{"action":"accept"}`)))
	if response.Code != http.StatusConflict {
		t.Errorf("single review status=%d body=%s", response.Code, response.Body)
		// Keep the original binding to check the bulk route independently.
		if _, err := s.db.Exec(`update tasks set status='awaiting_review',completed_at=null,
updated_at=(select board_task_stamp from project_bot_tasks where board_task_id='managed') where id='managed'`); err != nil {
			t.Fatal(err)
		}
	}
	response = httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/bot-project/tasks/review-all", strings.NewReader("{}")))
	var result struct{ Accepted, Skipped, Total int }
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK || result.Accepted != 1 || result.Skipped != 1 || result.Total != 2 {
		t.Fatalf("bulk review status=%d body=%s error=%v", response.Code, response.Body, err)
	}
	assertTaskStatus(t, s, "managed", taskAwaitingReview)
	assertTaskStatus(t, s, "manual", taskDone)
}

func TestProjectBotSkipsOutdatedBoardBinding(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into tasks(id,project_id,title,description,status,created_at,updated_at)
 values('edited','bot-project','已编辑卡片','新要求','todo',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
		Mode: "chat", Text: "处理卡片", RequestID: "board-old",
	})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim chat: %+v %v", chat, err)
	}
	if _, err := s.db.Exec(`insert into project_bot_tasks(id,assignment_id,title,instruction,board_task_id,board_task_stamp)
 values('old-task',?,'已编辑卡片','核对说明','edited','2020-01-01 00:00:00')`, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if turn, err := s.claimProjectBotTurn(ctx); err != nil || turn.ID != "" {
		t.Fatalf("claimed old work: %+v %v", turn, err)
	}
	response := httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/bot-project/bots/assignments/"+a.ID, nil))
	var detail projectBotDetail
	if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil || response.Code != http.StatusOK ||
		len(detail.Tasks) != 1 || detail.Tasks[0].State != "board_changed" || detail.Queued {
		t.Fatalf("outdated board task: status=%d body=%s error=%v", response.Code, response.Body, err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{
		Mode: "chat", Text: "交办更新后的卡片", TaskIDs: []string{"edited"}, RequestID: "board-new",
	}); err != nil {
		t.Fatal(err)
	}
	chat, err = s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim new chat: %+v %v", chat, err)
	}
	bridge := &projectBotBridge{server: s, turn: chat}
	if _, err := bridge.applyChatTool(ctx, "create_task", projectBotChatAction{
		MessageID: chat.ChatThrough, Title: "已编辑卡片", Text: "核对说明", BoardTaskID: "edited",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if turn, err := s.claimProjectBotTurn(ctx); err != nil || turn.TaskID == "" || turn.TaskID == "old-task" {
		t.Fatalf("did not claim the new task: %+v %v", turn, err)
	}
}

func TestProjectBotBoardMemoryAndAutomaticRecovery(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into tasks(id,project_id,title,created_at,updated_at) values('board','bot-project','核对清单',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "托管看板上的核对清单", TaskIDs: []string{"board"}, RequestID: "board"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() projectBotTurn {
		t.Helper()
		v, err := s.claimProjectBotTurn(ctx)
		if err != nil || v.ID == "" {
			t.Fatalf("claim: %+v %v", v, err)
		}
		return v
	}
	finish := func(v projectBotTurn, runErr error) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, v, "", true, runErr); err != nil {
			t.Fatal(err)
		}
	}
	status := func(want string) {
		t.Helper()
		v, err := s.taskByID(ctx, "board")
		if err != nil || v.Status != want {
			t.Fatalf("board status=%q want=%q error=%v", v.Status, want, err)
		}
	}
	chat := claim()
	bridge := &projectBotBridge{server: s, turn: chat}
	if _, err := bridge.applyChatTool(ctx, "create_task", projectBotChatAction{MessageID: chat.ChatThrough, Title: "核对清单", Text: "读取并核对清单", Kind: "research", BoardTaskID: "board"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bridge.applyChatTool(ctx, "save_summary", projectBotChatAction{MessageID: chat.ChatThrough, Text: "已委托核对清单"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bridge.applyChatTool(ctx, "remember_decision", projectBotChatAction{MessageID: chat.ChatThrough, Text: "只读核对"}); err != nil {
		t.Fatal(err)
	}
	finish(chat, nil)
	memory, err := projectBotMemories(ctx, s.db, a.ID, chat.ChatThrough)
	if err != nil || len(memory) != 2 || memory[0].Kind != "summary" || memory[0].SourceEvent != chat.ChatThrough {
		t.Fatalf("memory: %+v %v", memory, err)
	}
	if older, err := projectBotMemories(ctx, s.db, a.ID, chat.ChatThrough-1); err != nil || len(older) != 0 {
		t.Fatalf("unprocessed decisions were exposed: %+v %v", older, err)
	}
	worker := claim()
	status(taskRunning)
	finish(worker, context.DeadlineExceeded)
	retry := claim()
	if retry.TaskID == "" || retry.TaskID != worker.TaskID {
		t.Fatalf("wrong retry: %+v", retry)
	}
	for i := 0; i < 3; i++ {
		finish(retry, errProjectBotServiceBusy)
		status(taskTodo)
		if early, err := s.claimProjectBotTurn(ctx); err != nil || early.ID != "" {
			t.Fatalf("hot retry: %+v %v", early, err)
		}
		if _, err := s.db.Exec("update project_bot_wakeups set ready_at=0 where assignment_id=?", a.ID); err != nil {
			t.Fatal(err)
		}
		retry = claim()
		if retry.TaskID != worker.TaskID {
			t.Fatal("lost worker")
		}
	}
	finish(retry, context.DeadlineExceeded)
	status(taskActionRequired)
	if _, err := s.db.Exec(`update tasks set status='done',updated_at='2099-01-01 00:00:00' where id='board'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "继续原任务", RequestID: "retry"}); err != nil {
		t.Fatal(err)
	}
	chat = claim()
	if _, err := (&projectBotBridge{server: s, turn: chat}).applyChatTool(ctx, "control_work", projectBotChatAction{MessageID: chat.ChatThrough, TaskID: worker.TaskID, Control: "resume"}); err != nil {
		t.Fatal(err)
	}
	finish(chat, nil)
	status(taskDone)
}

func TestProjectBotRemembersDecisionsFromSameBatchOutOfOrder(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "只读核对", RequestID: "first"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "使用中文", RequestID: "second"})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim: %+v %v", chat, err)
	}
	var first int64
	if err := s.db.QueryRow("select min(id) from project_bot_events where assignment_id=? and kind='chat'", a.ID).Scan(&first); err != nil {
		t.Fatal(err)
	}
	bridge := &projectBotBridge{server: s, turn: chat}
	for _, action := range []struct {
		tool string
		id   int64
		text string
	}{
		{"remember_decision", chat.ChatThrough, "使用中文"},
		{"remember_decision", first, "只读核对"},
		{"save_summary", chat.ChatThrough, "使用中文，只读核对"},
		{"save_summary", first, "只读核对"},
	} {
		if _, err := bridge.applyChatTool(ctx, action.tool, projectBotChatAction{MessageID: action.id, Text: action.text}); err != nil {
			t.Fatal(err)
		}
	}
	memory, err := projectBotMemories(ctx, s.db, a.ID, chat.ChatThrough)
	if err != nil || len(memory) != 3 || memory[0].Kind != "summary" || memory[0].SourceEvent != chat.ChatThrough ||
		memory[1].Text != "使用中文" || memory[2].Text != "只读核对" {
		t.Fatalf("memory: %+v %v", memory, err)
	}
}

func TestProjectBotOlderMessagesExcludeSavedSummary(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "早期原话", RequestID: "summary-window"})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for range 24 {
		if err := appendProjectBotEvent(ctx, tx, a.ID, "chat", "已经整理的消息", ""); err != nil {
			t.Fatal(err)
		}
	}
	var covered int64
	if err := tx.QueryRowContext(ctx, "select max(id) from project_bot_events where assignment_id=?", a.ID).Scan(&covered); err != nil {
		t.Fatal(err)
	}
	if _, err := saveProjectBotMemory(ctx, tx, a.ID, "save_summary", covered, "已整理最近的要求。"); err != nil {
		t.Fatal(err)
	}
	if excerpts, err := projectBotOlderMessages(ctx, tx, a.ID, covered, covered); err != nil || len(excerpts) != 0 {
		t.Fatalf("summary-covered messages were selected again: %+v %v", excerpts, err)
	}
	for range 9 {
		if err := appendProjectBotEvent(ctx, tx, a.ID, "chat", "摘要之后的新消息", ""); err != nil {
			t.Fatal(err)
		}
	}
	var latest int64
	if err := tx.QueryRowContext(ctx, "select max(id) from project_bot_events where assignment_id=?", a.ID).Scan(&latest); err != nil {
		t.Fatal(err)
	}
	excerpts, err := projectBotOlderMessages(ctx, tx, a.ID, covered, latest)
	if err != nil || len(excerpts) != 1 || excerpts[0].SourceEvent <= covered || excerpts[0].Text != "摘要之后的新消息" {
		t.Fatalf("uncovered messages leaving the recent window: %+v %v", excerpts, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	bridge := &projectBotBridge{server: s, turn: projectBotTurn{Assignment: a, ChatThrough: latest}}
	if history, err := bridge.findProjectBotHistory(ctx, "早期原话"); err != nil || !strings.Contains(history, "早期原话") {
		t.Fatalf("older source was no longer searchable: %q %v", history, err)
	}
}

func TestProjectBotBoardRequiresReferenceForDuplicateTitles(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into tasks(id,project_id,title,created_at,updated_at)
values('first','bot-project','核对清单',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
('second','bot-project','核对清单',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "托管核对清单", RequestID: "ambiguous"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() projectBotTurn {
		t.Helper()
		chat, err := s.claimProjectBotTurn(ctx)
		if err != nil || !chat.chat() {
			t.Fatalf("claim: %+v %v", chat, err)
		}
		return chat
	}
	create := func(chat projectBotTurn, id string) error {
		_, err := (&projectBotBridge{server: s, turn: chat}).applyChatTool(ctx, "create_task",
			projectBotChatAction{MessageID: chat.ChatThrough, Title: "核对清单", Text: "读取并核对清单", Kind: "research", BoardTaskID: id})
		return err
	}
	chat := claim()
	if err := create(chat, "first"); err == nil {
		t.Fatal("bound a task using an ambiguous title")
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "托管核对清单", TaskIDs: []string{"second"}, RequestID: "selected"}); err != nil {
		t.Fatal(err)
	}
	chat = claim()
	if err := create(chat, "first"); err == nil {
		t.Fatal("bound the wrong task when the other task was selected")
	}
	if err := create(chat, "second"); err != nil {
		t.Fatal(err)
	}
}

func TestProjectBotCargoPreflightDetectsMissingOfflineSource(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "Cargo.lock"), []byte("version = 4\n\n[[package]]\nname = \"tempfile\"\nversion = \"3.27.0\"\nsource = \"registry+https://github.com/rust-lang/crates.io-index\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := projectBotTestServer(t, root)
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "预检 Rust 环境", RequestID: "cargo"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || !turn.chat() {
		t.Fatalf("claim: %+v %v", turn, err)
	}
	project, err := s.getProjectByID(ctx, a.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := s.prepareProjectBotBaseline(ctx, project, a, turn)
	if err != nil {
		t.Fatal(err)
	}
	b := projectBotBaseline{db: s.db, path: root, revision: revision}
	t.Setenv("MILEVIA_BOT_CARGO_VENDOR", "")
	if err := projectBotCargoOfflineSource(ctx, b.file); err == nil || !strings.Contains(err.Error(), "外部依赖") {
		t.Fatalf("missing source: %v", err)
	}
	t.Setenv("MILEVIA_BOT_CARGO_VENDOR", filepath.Join(root, "missing"))
	if err := projectBotCargoOfflineSource(ctx, b.file); err == nil || !strings.Contains(err.Error(), "不可读") {
		t.Fatalf("bad vendor path: %v", err)
	}
	if err := projectBotCargoOfflineSource(ctx, func(context.Context, string) (projectBotFile, error) {
		return projectBotFile{Deleted: true}, nil
	}); err == nil || !strings.Contains(err.Error(), "不可读") {
		t.Errorf("missing lock file hid an invalid vendor setting: %v", err)
	}
	if !projectBotCodeAvailable() {
		t.Skip("Windows code sandbox unavailable")
	}
	if _, err := projectBotRustToolchain(ctx, t.TempDir()); err != nil {
		t.Skip(err)
	}
	t.Setenv("MILEVIA_BOT_CARGO_VENDOR", "")
	if _, err := s.db.Exec(`update project_bot_assignments set code_enabled=1,result_version=1 where id=?;
insert into project_bot_result_files(assignment_id,version,path_key,path,contents,deleted,executable) values(?,1,'cargo.lock','Cargo.lock',?,0,0)`,
		a.ID, a.ID, []byte("version = 4\n")); err != nil {
		t.Fatal(err)
	}
	turn.Assignment.Code = true
	bridge := &projectBotBridge{server: s, turn: turn, project: project, revision: revision}
	if _, err := bridge.checkProjectBotEnvironment(ctx, "cargo"); err != nil {
		t.Fatalf("preflight rejected the adopted lock file: %v", err)
	}
}

func TestProjectBotApplyRequiresMatchingConfirmationAndCleanWorkspace(t *testing.T) {
	for _, source := range []string{"git", "git-crlf", "folder"} {
		t.Run(source, func(t *testing.T) { testProjectBotApplyConfirmation(t, source) })
	}
}

func TestProjectBotApplyRecovery(t *testing.T) {
	for _, source := range []string{"git", "folder"} {
		for _, scenario := range []string{"applied", "interrupted", "conflict", "partial", "retargeted"} {
			t.Run(source+"/"+scenario, func(t *testing.T) { testProjectBotApplyRecovery(t, source, scenario) })
		}
	}
}

func testProjectBotApplyRecovery(t *testing.T, source, scenario string) {
	ctx := context.Background()
	original := projectBotFixtureCode + strings.Repeat("// unchanged\n", 10) + "const last = 0;\n"
	var root string
	if source == "git" {
		root, _ = projectBotGitFixtureWithMath(t, original, "false")
	} else {
		root = t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "math.cjs"), []byte(original), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s := projectBotTestServer(t, root)
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "恢复应用成果", RequestID: "recovery"})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim: %+v %v", chat, err)
	}
	project, err := s.getProjectByID(ctx, a.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := s.prepareProjectBotBaseline(ctx, project, a, chat)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(original, "alpha = () => 0", "alpha = () => 42", 1)
	if _, err := s.db.Exec(`update project_bot_assignments set code_enabled=1,result_version=1,revision=? where id=?;
insert into project_bot_result_files(assignment_id,version,path_key,path,contents,deleted,executable) values(?,1,'math.cjs','math.cjs',?,0,0)`, revision, a.ID, a.ID, []byte(changed)); err != nil {
		t.Fatal(err)
	}
	if scenario == "partial" {
		if _, err := s.db.Exec(`insert into project_bot_result_files(assignment_id,version,path_key,path,contents,deleted,executable)
values(?,1,'new.txt','new.txt',?,0,0)`, a.ID, []byte("new file\n")); err != nil {
			t.Fatal(err)
		}
	}
	baseline := projectBotBaseline{db: s.db, path: root, revision: revision}
	files, err := projectBotOverlay(ctx, s.db, a.ID, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	patch, err := baseline.diff(ctx, nil, files)
	if err != nil {
		t.Fatal(err)
	}
	fingerprints, err := baseline.captureProjectBotApplyFiles(ctx, root, files, source == "git")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(fingerprints)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := workspaceDirectoryIdentity(root)
	if err != nil {
		t.Fatal(err)
	}
	var messageID int64
	if err := s.db.QueryRow(`select id from project_bot_events where assignment_id=? and kind='chat' order by id desc limit 1`, a.ID).Scan(&messageID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into project_bot_apply_operations(assignment_id,message_id,result_version,revision,source,directory_identity,container,files,response,created_at,updated_at)
values(?, ?, 1, ?, ?, ?, ?, ?, '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, a.ID, messageID, revision, source, identity, supervisionJobPrefix+uuid.NewString(), raw); err != nil {
		t.Fatal(err)
	}
	want := original
	if scenario != "interrupted" {
		var args []string
		if scenario == "partial" {
			args = []string{"--include=math.cjs"}
		}
		if err := projectBotRunGitApply(ctx, root, source, patch, args...); err != nil {
			t.Fatal(err)
		}
		want = changed
	}
	if scenario == "conflict" {
		want = strings.Replace(changed, "const last = 0;", "const last = 3;", 1)
		if err := os.WriteFile(filepath.Join(root, "math.cjs"), []byte(want), 0600); err != nil {
			t.Fatal(err)
		}
		if source == "git" {
			if err := projectBotRunGitApply(ctx, root, source, patch, "--reverse", "--check"); err != nil {
				t.Fatalf("reverse check did not reproduce false positive: %v", err)
			}
		}
	}
	if scenario == "retargeted" {
		// Even an exact copy of the result in another directory cannot settle this journal.
		if source == "git" {
			root, _ = projectBotGitFixtureWithMath(t, original, "false")
		} else {
			root = t.TempDir()
		}
		if err := os.WriteFile(filepath.Join(root, "math.cjs"), []byte(want), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`update projects set path=? where id=?`, root, a.ProjectID); err != nil {
			t.Fatal(err)
		}
	}
	config := s.config
	s.Close()
	s, err = New(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.recoverProjectBotApplyOperations(ctx); err != nil {
		t.Fatal(err)
	}
	var state, response string
	wantState := scenario
	if scenario == "retargeted" {
		wantState = "conflict"
	}
	if scenario == "partial" {
		wantState = "conflict"
		if _, err := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(err) {
			t.Fatalf("recovery wrote a missing file: %v", err)
		}
	}
	if err := s.db.QueryRow(`select state,response from project_bot_apply_operations where assignment_id=?`, a.ID).Scan(&state, &response); err != nil || state != wantState || response == "" {
		t.Fatalf("recovered operation state=%q err=%v", state, err)
	}
	var action string
	if err := s.db.QueryRow(`select response from project_bot_chat_actions where message_id=? and action_key='apply_results:workspace'`, messageID).Scan(&action); err != nil || action != response {
		t.Fatalf("recovered receipt=%q err=%v", action, err)
	}
	var notes int
	if err := s.db.QueryRow(`select count(*) from project_bot_events where assignment_id=? and kind='status' and text=?`, a.ID, response).Scan(&notes); err != nil || notes != 1 {
		t.Fatalf("recovery recorded %d status events: %v", notes, err)
	}
	data, err := os.ReadFile(filepath.Join(root, "math.cjs"))
	if err != nil || string(data) != want {
		t.Fatalf("recovered file=%q err=%v", data, err)
	}
}

func testProjectBotApplyConfirmation(t *testing.T, source string) {
	ctx := context.Background()
	var root, revision string
	original := projectBotFixtureCode
	workingText := func(text string) string { return text }
	if source == "folder" {
		root = t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "math.cjs"), []byte(original), 0600); err != nil {
			t.Fatal(err)
		}
	} else {
		original += strings.Repeat("// unrelated code\n", 10) + "const last = 0;\n"
		autocrlf := "false"
		if source == "git-crlf" {
			autocrlf = "true"
			workingText = func(text string) string { return strings.ReplaceAll(text, "\n", "\r\n") }
		}
		root, revision = projectBotGitFixtureWithMath(t, original, autocrlf)
	}
	s := projectBotTestServer(t, root)
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "预检应用成果", RequestID: "preview"})
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(original, "alpha = () => 0", "alpha = () => 42", 1)
	apply := func(turn projectBotTurn) (string, error) {
		return (&projectBotBridge{server: s, turn: turn}).applyProjectBotResult(ctx, turn.ChatThrough)
	}
	claim := func() projectBotTurn {
		t.Helper()
		v, err := s.claimProjectBotTurn(ctx)
		if err != nil || !v.chat() {
			t.Fatalf("claim: %+v %v", v, err)
		}
		return v
	}
	finish := func(v projectBotTurn) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, v, "", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	send := func(text, key string) projectBotTurn {
		t.Helper()
		if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: text, RequestID: key}); err != nil {
			t.Fatal(err)
		}
		return claim()
	}
	file := filepath.Join(root, "math.cjs")
	read := func(want string) {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil || string(data) != want {
			t.Fatalf("file=%q want=%q err=%v", data, want, err)
		}
	}
	preview := claim()
	if source == "folder" {
		project, err := s.getProjectByID(ctx, a.ProjectID)
		if err != nil {
			t.Fatal(err)
		}
		revision, err = s.prepareProjectBotBaseline(ctx, project, a, preview)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`update project_bot_assignments set code_enabled=1,result_version=1,revision=? where id=?;
insert into project_bot_result_files(assignment_id,version,path_key,path,contents,deleted,executable) values(?,1,'math.cjs','math.cjs',?,0,0)`, revision, a.ID, a.ID, []byte(changed)); err != nil {
		t.Fatal(err)
	}
	if reply, err := apply(preview); err != nil || !strings.Contains(reply, "确认应用第 1 版成果") {
		t.Fatalf("preview: %q %v", reply, err)
	}
	read(workingText(original))
	finish(preview)
	wrong := send("确认应用第 2 版成果", "wrong")
	if _, err := apply(wrong); err == nil {
		t.Fatal("wrong version was allowed")
	}
	finish(wrong)
	confirm := send("确认应用第 1 版成果", "confirm")
	if err := os.WriteFile(file, []byte("my change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := apply(confirm); err == nil {
		t.Fatal("local edits were overwritten")
	}
	read("my change\n")
	if err := os.WriteFile(file, []byte(workingText(original)), 0600); err != nil {
		t.Fatal(err)
	}
	if source == "git" {
		runGitForTest(t, root, "update-index", "--assume-unchanged", "math.cjs")
		hiddenChange := strings.Replace(original, "const last = 0;", "const last = 3;", 1)
		if err := os.WriteFile(file, []byte(hiddenChange), 0600); err != nil {
			t.Fatal(err)
		}
		if status, err := projectBotGit(ctx, root, 1024, "status", "--porcelain"); err != nil || len(status) != 0 {
			t.Fatalf("the local change is visible in status: %q %v", status, err)
		}
		if _, err := apply(confirm); err == nil {
			t.Fatal("accepted a local change Git status did not report")
		}
		read(hiddenChange)
		runGitForTest(t, root, "update-index", "--no-assume-unchanged", "math.cjs")
		runGitForTest(t, root, "update-index", "--skip-worktree", "math.cjs")
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if _, err := apply(confirm); err == nil {
			t.Fatal("accepted a missing skip-worktree file")
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatalf("preflight wrote a missing skip-worktree file: %v", err)
		}
		runGitForTest(t, root, "update-index", "--no-skip-worktree", "math.cjs")
		if err := os.WriteFile(file, []byte(original), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`create trigger reject_apply_receipt before insert on project_bot_chat_actions
when new.action_key='apply_results:workspace' begin select raise(abort,'test receipt write failed'); end`); err != nil {
		t.Fatal(err)
	}
	if _, err := apply(confirm); err == nil {
		t.Fatal("expected receipt failure")
	}
	read(workingText(original))
	if _, err := s.db.Exec("drop trigger reject_apply_receipt"); err != nil {
		t.Fatal(err)
	}
	if source == "git" {
		if _, err := s.db.Exec(`create table apply_test_parent(id integer primary key);
create table apply_test_child(id integer references apply_test_parent(id) deferrable initially deferred);
create trigger reject_apply_commit after insert on project_bot_chat_actions
when new.action_key='apply_results:workspace' begin insert into apply_test_child(id) values(1); end`); err != nil {
			t.Fatal(err)
		}
		if _, err := apply(confirm); err == nil {
			t.Fatal("expected commit failure after patch write")
		}
		read(changed)
		var state string
		if err := s.db.QueryRow(`select state from project_bot_apply_operations where message_id=?`, confirm.ChatThrough).Scan(&state); err != nil || state != "pending" {
			t.Fatalf("missing pending journal after commit failure: %s %v", state, err)
		}
		if _, err := s.db.Exec("drop trigger reject_apply_commit"); err != nil {
			t.Fatal(err)
		}
	}
	if reply, err := apply(confirm); err != nil || !strings.Contains(reply, "已应用") {
		t.Fatalf("apply: %q %v", reply, err)
	}
	if reply, err := apply(confirm); err != nil || !strings.Contains(reply, "已应用") {
		t.Fatalf("replay: %q %v", reply, err)
	}
	read(workingText(changed))
	if source == "git" {
		if staged, err := projectBotGit(ctx, root, 1024, "diff", "--cached", "--name-only"); err != nil || len(staged) != 0 {
			t.Fatalf("apply staged files: %q %v", staged, err)
		}
	}
}

func TestProjectBotBusyChatRecoversWithoutAnotherMessage(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "核对项目入口", RequestID: "wait"})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim: %+v %v", chat, err)
	}
	if err = s.finishProjectBotTurn(ctx, chat, "", true, errProjectBotServiceBusy); err != nil {
		t.Fatal(err)
	}
	saved, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil || saved.chatNeedsRetry || saved.chatCursor != 0 || saved.chatActive != "" {
		t.Fatalf("retained cursor: %+v %v", saved, err)
	}
	if early, err := s.claimProjectBotTurn(ctx); err != nil || early.ID != "" {
		t.Fatalf("early retry: %+v %v", early, err)
	}
	if _, err = s.db.Exec("update project_bot_wakeups set ready_at=0 where assignment_id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	retry, err := s.claimProjectBotTurn(ctx)
	if err != nil || !retry.chat() || retry.ChatThrough != chat.ChatThrough || retry.ID == chat.ID {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	if err = s.finishProjectBotTurn(ctx, retry, "入口已核对", true, nil); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.db.QueryRow("select count(*) from project_bot_wakeups where assignment_id=?", a.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("stale timer: %d %v", count, err)
	}
}

func TestProjectBotUnresolvedBlockerAsksAndResumes(t *testing.T) {
	t.Run("alone", func(t *testing.T) { testProjectBotUnresolvedBlocker(t, "", false) })
	t.Run("during local progress query", func(t *testing.T) { testProjectBotUnresolvedBlocker(t, "目前进度如何？", true) })
	t.Run("after chat reply", func(t *testing.T) { testProjectBotUnresolvedBlocker(t, "进度如何？", false) })
}

func testProjectBotUnresolvedBlocker(t *testing.T, query string, localReply bool) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "核对数据来源", RequestID: "decision"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("insert into project_bot_tasks(id,assignment_id,title,instruction,state,report) values('investigate',?,'调查来源','读取样例','blocked','缺少可复现的样例')", a.ID); err != nil {
		t.Fatal(err)
	}
	coordinator, err := s.claimProjectBotTurn(ctx)
	if err != nil || coordinator.ID == "" || !coordinator.AllowWork {
		t.Fatalf("coordinator: %+v %v", coordinator, err)
	}
	var chat projectBotTurn
	if query != "" {
		if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: query, RequestID: "progress"}); err != nil {
			t.Fatal(err)
		}
		chat = claimProjectBotRegressionTurn(t, s)
		if !chat.chat() {
			t.Fatal("expected concurrent progress query")
		}
	}
	if err = s.finishProjectBotTurn(ctx, coordinator, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if localReply {
		reply, quiet, err := s.executeProjectBotTurn(ctx, chat)
		if err != nil || !quiet || !strings.Contains(reply, "有 1 个问题等你回答") {
			t.Fatalf("progress query missed the question: %q, quiet=%t, err=%v", reply, quiet, err)
		}
		if err := s.finishProjectBotTurn(ctx, chat, reply, quiet, nil); err != nil {
			t.Fatal(err)
		}
	} else if query != "" {
		// Model-backed status replies may finish without a planning action.
		if err := s.finishProjectBotTurn(ctx, chat, "正在核对数据来源。", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	var question string
	if err = s.db.QueryRow(`select q.id from project_bot_questions q join project_bot_events e on e.assignment_id=q.assignment_id and e.task_id=q.task_id
 where q.assignment_id=? and q.closed=0 and e.kind='question' and e.text=q.text and q.text like '%样例%'`, a.ID).Scan(&question); err != nil {
		t.Fatal(err)
	}
	if idle, err := s.claimProjectBotTurn(ctx); err != nil || idle.ID != "" {
		t.Fatalf("loop while waiting: %+v %v", idle, err)
	}
	if _, err = s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, question, projectBotInput{Mode: "answer", Text: "用 fixtures/example.json", RequestID: "answer"}); err != nil {
		t.Fatal(err)
	}
	answer, err := s.claimProjectBotTurn(ctx)
	if err != nil || answer.ID == "" {
		t.Fatalf("claim answer: %+v %v", answer, err)
	}
	if err = s.finishProjectBotTurn(ctx, answer, "", true, nil); err != nil {
		t.Fatal(err)
	}
	worker, err := s.claimProjectBotTurn(ctx)
	if err != nil || worker.TaskID != "investigate" {
		t.Fatalf("lost work: %+v %v", worker, err)
	}
}

func TestProjectBotPlannerInterruptionDiagnosesAndAsks(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "核对数据来源", RequestID: "coordinator-problem"})
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"original", "diagnostic"} {
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" || turn.TaskID != "" || turn.chat() {
			t.Fatalf("%s: %+v %v", phase, turn, err)
		}
		if err = s.finishProjectBotTurn(ctx, turn, "", true, context.DeadlineExceeded); err != nil {
			t.Fatal(err)
		}
	}
	var question string
	if err = s.db.QueryRow("select id from project_bot_questions where assignment_id=? and closed=0", a.ID).Scan(&question); err != nil {
		t.Fatal(err)
	}
	if idle, err := s.claimProjectBotTurn(ctx); err != nil || idle.ID != "" {
		t.Fatalf("unexpected retry: %+v %v", idle, err)
	}
	if _, err = s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, question, projectBotInput{Mode: "answer", Text: "本机已经恢复，检查本地测试", RequestID: "recovered"}); err != nil {
		t.Fatal(err)
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || turn.ID == "" || !turn.AllowWork || turn.Assignment.State != "open" {
		t.Fatalf("answer did not resume planner: %+v %v", turn, err)
	}
}

func TestProjectBotWatchdogTracksEvidenceInsteadOfElapsedTime(t *testing.T) {
	s := projectBotTestServer(t, t.TempDir())
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	s.projectBot = &projectBotRuntime{}
	t.Cleanup(func() { s.projectBot = nil })
	turn := projectBotTurn{ID: "watchdog", Assignment: projectBotAssignment{ProjectID: "bot-project"}}
	bridge := &projectBotBridge{server: s, turn: turn}
	done := s.monitorProjectBotTurn(ctx, turn)
	defer func() { cancel(context.Canceled); done() }()
	live := s.projectBot.activityFor(turn)
	past := time.Now().Add(-projectBotTurnTimeout - time.Second)
	bridge.verifiedProgress("changed")
	live.mu.Lock()
	live.progressSince = past
	live.mu.Unlock()
	for i := 0; i < 3; i++ {
		bridge.noteActivity("")
		bridge.verifiedProgress("changed")
	}
	live.mu.Lock()
	unchanged := live.progressSince.Equal(past)
	live.mu.Unlock()
	if !unchanged {
		t.Fatal("repeated evidence counted as progress")
	}
	bridge.verifiedProgress("new independent evidence")
	live.mu.Lock()
	renewed := live.progressSince.After(past)
	live.progressSince = past
	live.mu.Unlock()
	if !renewed {
		t.Fatal("healthy work did not renew its activity window")
	}
	s.watchProjectBotProgress(ctx, turn, cancel)
	if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		t.Fatalf("watchdog did not recover inactive CLI: %v", context.Cause(ctx))
	}
}

func TestProjectBotSetupFailurePreservesRequestAndExplainsRecovery(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "检查计算", RequestID: "setup"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.claimProjectBotTurn(ctx)
	if err != nil || !c.chat() {
		t.Fatalf("claim: %+v %v", c, err)
	}
	if err = s.finishProjectBotTurn(ctx, c, "", true, errProjectBotClaudeSetup); err != nil {
		t.Fatal(err)
	}
	var shown int
	if err = s.db.QueryRow(`select count(*) from project_bot_events where assignment_id=? and kind='status' and text like '%请确认本机 Claude Code%'`, a.ID).Scan(&shown); err != nil || shown != 1 {
		t.Fatalf("missing recovery question %d %v", shown, err)
	}
	if again, err := s.claimProjectBotTurn(ctx); err != nil || again.ID != "" {
		t.Fatalf("setup loops: %+v %v", again, err)
	}
	if _, err = s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "本机已经能正常打开", RequestID: "setup-recovered"}); err != nil {
		t.Fatal(err)
	}
	retry, err := s.claimProjectBotTurn(ctx)
	if err != nil || retry.ChatThrough <= c.ChatThrough || retry.Assignment.chatCursor != 0 {
		t.Fatalf("lost original instruction: %+v %v", retry, err)
	}
}
