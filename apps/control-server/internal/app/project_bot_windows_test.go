//go:build windows

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func projectBotTestServer(t *testing.T, path string) *Server {
	t.Helper()
	s, err := New(context.Background(), Config{
		DisableWSLProbe: true, DisableProjectBotWorker: true,
		DatabasePath: filepath.Join(t.TempDir(), "test.db"), WorkspaceGuardDir: t.TempDir(), ClaudePath: "claude",
		ApprovalHook: "../../../../scripts/claude-approval-hook.sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.db.Exec(`insert into projects(id,name,path,runner,git_branch,claude_ready,created_at) values('bot-project','Bot Test',?,'windows-local','',1,?)`, path, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestProjectBotDefaultsEnabledForNewProject(t *testing.T) {
	s := projectBotTestServer(t, t.TempDir())
	response := httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/bot-project/bots/", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("bot list status=%d body=%s", response.Code, response.Body)
	}
	var payload struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil || !payload.Enabled {
		t.Fatalf("new project Bot default enabled=%v err=%v", payload.Enabled, err)
	}
}

func TestProjectBotEnablingWakesSavedChat(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	bot := &projectBotRuntime{wake: make(chan struct{}, 1)}
	s.projectBot = bot
	t.Cleanup(func() { s.projectBot = nil })
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
		Mode: "chat", Text: "检查项目", RequestID: "saved-chat",
	})
	if err != nil {
		t.Fatal(err)
	}
	manual, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
		Mode: "work", Text: "手动暂停的工作", RequestID: "manual-pause",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.controlProjectBot(ctx, manual.ProjectID, manual.ID, "pause", manual.Version); err != nil {
		t.Fatal(err)
	}
	h := s.routes()
	setEnabled := func(body string) {
		t.Helper()
		response := httptest.NewRecorder()
		h.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/projects/bot-project/bots/settings", strings.NewReader(body)))
		if response.Code != http.StatusOK {
			t.Fatalf("settings status=%d body=%s", response.Code, response.Body)
		}
	}
	setEnabled(`{"enabled":false}`)
	if turn, err := s.claimProjectBotTurn(ctx); err != nil || turn.ID != "" {
		t.Fatalf("disabled Bot claimed a saved message: %+v, %v", turn, err)
	}
	setEnabled(`{"enabled":false}`)
	setEnabled(`{"enabled":true}`)
	select {
	case <-bot.wake:
	default:
		t.Fatal("enabling Bot did not wake the waiting scheduler")
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || !turn.chat() || turn.Assignment.ID != a.ID {
		t.Fatalf("enabled Bot did not claim the saved message: %+v, %v", turn, err)
	}
	bridge := &projectBotBridge{server: s, turn: turn}
	if _, err := bridge.applyChatTool(ctx, "create_task", projectBotChatAction{
		MessageID: turn.ChatThrough, Title: "检查项目", Text: "读取项目说明",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, turn, "任务已保存。", true, nil); err != nil {
		t.Fatal(err)
	}
	if worker, err := s.claimProjectBotTurn(ctx); err != nil || worker.TaskID == "" || worker.Assignment.ID != a.ID {
		t.Fatalf("enabled Bot did not dispatch work: %+v, %v", worker, err)
	}
	if saved, err := loadProjectBotAssignment(ctx, s.db, manual.ProjectID, manual.ID); err != nil || saved.State != "paused" {
		t.Fatalf("enabling Bot resumed a manually paused assignment: %+v, %v", saved, err)
	}
}

func TestProjectBotActivityFollowsCurrentTurn(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	s.projectBot = &projectBotRuntime{}
	t.Cleanup(func() { s.projectBot = nil })
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
		Mode: "chat", Text: "检查项目", RequestID: "activity",
	})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || turn.ID == "" {
		t.Fatalf("claim turn: %+v, %v", turn, err)
	}
	read := func() projectBotDetail {
		t.Helper()
		result := httptest.NewRecorder()
		s.routes().ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/api/projects/bot-project/bots/assignments/"+a.ID, nil))
		var detail projectBotDetail
		if err := json.Unmarshal(result.Body.Bytes(), &detail); err != nil || result.Code != http.StatusOK || detail.Activity == nil {
			t.Fatalf("read activity: %d %s (%v)", result.Code, result.Body, err)
		}
		return detail
	}
	if detail := read(); !detail.Active || !detail.ChatActive || detail.Activity.Phase != "starting" || detail.Activity.StartedAt.IsZero() {
		t.Fatalf("durable starting state: %+v", detail.Activity)
	}
	heartbeatCtx, cancel := context.WithCancel(ctx)
	waitHeartbeat := s.monitorProjectBotTurn(heartbeatCtx, turn)
	defer func() { cancel(); waitHeartbeat() }()
	bridge := &projectBotBridge{server: s, turn: turn}
	bridge.noteActivity("replying")
	finishReading := bridge.beginToolActivity("read_file", "unexpected tool argument")
	finishCheck := bridge.beginActivity("checking", "运行 node 验证", "")
	finishReading()
	if detail := read(); detail.Activity.Phase != "checking" || detail.Activity.Action != "运行 node 验证" ||
		len(detail.Activity.Recent) != 2 || detail.Activity.HeartbeatAt == nil || detail.Activity.LastActivityAt == nil {
		t.Fatalf("live state after overlapping actions: %+v", detail.Activity)
	}
	if detail := read(); detail.Activity.Recent[0].TaskID != "" {
		t.Fatalf("activity exposed the raw tool argument: %+v", detail.Activity.Recent[0])
	}
	finishCheck()
	if detail := read(); detail.Activity.Phase != "replying" || detail.Activity.Action != "" {
		t.Fatalf("state after tool exit: %+v", detail.Activity)
	}
	if err := s.finishProjectBotTurn(ctx, turn, "已检查", true, nil); err != nil {
		t.Fatal(err)
	}
	cancel()
	waitHeartbeat()
	if detail := read(); detail.Active || detail.ChatActive || detail.Activity.TurnState != "finished" ||
		detail.Activity.FinishedAt == nil || len(detail.Activity.Recent) != 2 {
		t.Fatalf("saved outcome: %+v", detail.Activity)
	}
	if _, err := s.acceptProjectBotMessage(ctx, "bot-project", a.ID, "", projectBotInput{
		Mode: "chat", Text: "继续检查", RequestID: "activity-next",
	}); err != nil {
		t.Fatal(err)
	}
	next, err := s.claimProjectBotTurn(ctx)
	if err != nil || next.ID == "" || next.ID == turn.ID {
		t.Fatalf("claim next turn: %+v, %v", next, err)
	}
	if detail := read(); detail.Activity.TurnID != next.ID || len(detail.Activity.Recent) != 0 {
		t.Fatalf("next turn inherited activity: %+v", detail.Activity)
	}
	if err := s.finishProjectBotTurn(ctx, next, "", true, errors.New("fixture Agent failure")); err != nil {
		t.Fatal(err)
	}
	if detail := read(); detail.Active || !detail.ChatNeedsRetry || !detail.Activity.Failed || len(detail.Activity.Recent) != 0 {
		t.Fatalf("failed outcome: %+v", detail.Activity)
	}
	if _, err := s.acceptProjectBotMessage(ctx, "bot-project", a.ID, "", projectBotInput{
		Mode: "chat", Text: "重试", RequestID: "activity-retry",
	}); err != nil {
		t.Fatal(err)
	}
	retry, err := s.claimProjectBotTurn(ctx)
	if err != nil || retry.ID == "" {
		t.Fatalf("claim retry: %+v, %v", retry, err)
	}
	heartbeatCtx, cancelRetry := context.WithCancel(ctx)
	waitRetry := s.monitorProjectBotTurn(heartbeatCtx, retry)
	cancelRetry()
	waitRetry()
	if err := s.finishProjectBotTurn(ctx, retry, "", false, errors.New("fixture Agent failure before exit was confirmed")); err != nil {
		t.Fatal(err)
	}
	if detail := read(); detail.Assignment.State != "open" || detail.Activity.TurnState != "unknown" || !detail.Activity.Failed {
		t.Fatalf("unconfirmed exit lost failure: %+v", detail.Activity)
	}
	if err := s.finishProjectBotTurn(ctx, retry, "", true, context.Canceled); err != nil {
		t.Fatal(err)
	}
	if detail := read(); detail.Active || !detail.Activity.Failed || !detail.ChatNeedsRetry {
		t.Fatalf("exit confirmation lost the original failure: %+v", detail.Activity)
	}
}

func TestProjectBotPersistsReportedUsage(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
		Mode: "chat", Text: "Read the project overview", RequestID: "usage",
	})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || !turn.chat() {
		t.Fatalf("claim: %+v %v", turn, err)
	}
	s.projectBot = &projectBotRuntime{}
	t.Cleanup(func() { s.projectBot = nil })
	s.projectBot.chatActivity.value = projectBotActivity{TurnID: turn.ID}
	bridge := &projectBotBridge{server: s, turn: turn}
	bridge.ready.Store(true)
	output := &projectBotCLIOutput{bridge: bridge}
	output.line([]byte(`{"type":"result","subtype":"success","result":"Done","usage":{"input_tokens":20,"output_tokens":30,"cache_read_input_tokens":40,"cache_creation_input_tokens":50}}`))
	if !output.complete {
		t.Fatalf("CLI result incomplete: %v", output.err)
	}
	if err := s.finishProjectBotTurn(ctx, turn, output.result, true, nil); err != nil {
		t.Fatal(err)
	}
	// Read through the normal detail loader with no live activity left.
	s.projectBot = nil
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	view, err := s.loadProjectBotActivity(ctx, tx, a.ID, "", true)
	want := claudeResultTokenUsage{InputTokens: 20, OutputTokens: 30, CacheReadTokens: 40, CacheCreationTokens: 50}
	if err != nil || view == nil || view.Usage == nil || *view.Usage != want {
		t.Fatalf("persisted usage: %+v %v", view, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// An earlier Worker receipt contributes to the total. An interrupted
	// turn without a receipt only contributes to the coverage count.
	if _, err := s.db.Exec(`insert into project_bot_turns(id,assignment_id,task_id,epoch,allow_work,container,state,created_at,ended_at,activity_json) values
 ('worker-usage',?,'task',1,1,'worker-usage','finished',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,
  '{"usage":{"input_tokens":5,"output_tokens":6,"cache_read_input_tokens":7,"cache_creation_input_tokens":8}}'),
 ('missing-usage',?,'',1,0,'missing-usage','interrupted',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,''),
 ('ongoing-usage',?,'',1,0,'ongoing-usage','running',CURRENT_TIMESTAMP,null,'')`, a.ID, a.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/bot-project/bots/assignments/"+a.ID, nil))
	var detail projectBotDetail
	expected := projectBotUsageSummary{
		claudeResultTokenUsage: claudeResultTokenUsage{InputTokens: 25, OutputTokens: 36, CacheReadTokens: 47, CacheCreationTokens: 58},
		ReportedTurns:          2, RecordedTurns: 3,
	}
	if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil || response.Code != http.StatusOK ||
		detail.Usage == nil || *detail.Usage != expected {
		t.Fatalf("usage summary: status=%d body=%s err=%v", response.Code, response.Body, err)
	}
}

func TestProjectBotChatDoesNotSuspendLongRunningWork(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name, message, revision string
		wantReset               bool
	}{
		{name: "progress", message: "查一下进度"},
		{name: "folder drift", message: "检查目录变化", revision: "folder:fixed"},
		{name: "new instruction", message: "查一下进度，并检查失败的测试", wantReset: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := projectBotTestServer(t, t.TempDir())
			a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
				Mode: "work", Text: "检查项目", RequestID: "work-limit",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec("update project_bot_assignments set turns=?,revision=? where id=?", 1000, test.revision, a.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{
				Mode: "chat", Text: test.message, RequestID: "work-limit-chat",
			}); err != nil {
				t.Fatal(err)
			}
			chat, err := s.claimProjectBotTurn(ctx)
			if err != nil || !chat.chat() {
				t.Fatalf("claim chat: %+v %v", chat, err)
			}
			if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
				t.Fatal(err)
			}
			work, err := s.claimProjectBotTurn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if test.wantReset {
				if work.ID == "" || work.chat() || saved.State != "open" || saved.turns != 1 {
					t.Fatalf("new instruction did not reset telemetry: %+v %+v", work, saved)
				}
			} else if work.ID == "" || work.chat() || saved.State != "open" || saved.turns != 1001 {
				t.Fatalf("long running assignment failed to advance: %+v %+v", work, saved)
			}
		})
	}
}

func TestProjectBotActivityFollowsLastFinishedTurn(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "检查计算", RequestID: "background-work"})
	if err != nil {
		t.Fatal(err)
	}
	work, err := s.claimProjectBotTurn(ctx)
	if err != nil || work.ID == "" || work.chat() {
		t.Fatalf("claim work: %+v, %v", work, err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "做到哪了？", RequestID: "quick-reply"}); err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim chat: %+v, %v", chat, err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "正在检查", true, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, work, "", true, errors.New("fixture worker failed")); err != nil {
		t.Fatal(err)
	}
	// Set an explicit order so the test also works on clocks with coarse resolution.
	now := time.Now().UTC()
	if _, err := s.db.ExecContext(ctx, `update project_bot_turns set created_at=case when id=? then ? else ? end,
ended_at=case when id=? then ? else ? end where assignment_id=?`, work.ID, now.Add(-3*time.Minute), now.Add(-2*time.Minute), chat.ID, now.Add(-time.Minute), now, a.ID); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/bot-project/bots/assignments/"+a.ID, nil))
	var detail projectBotDetail
	if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil || response.Code != http.StatusOK {
		t.Fatalf("read activity: %d %s (%v)", response.Code, response.Body, err)
	}
	if detail.Active || detail.Activity == nil || detail.Activity.TurnID != work.ID || !detail.Activity.Failed {
		t.Fatalf("the earlier chat completion hid the latest Worker failure: %+v", detail.Activity)
	}
	if detail.ChatActivity == nil || detail.ChatActivity.TurnID != chat.ID {
		t.Fatalf("the chat activity was lost: %+v", detail.ChatActivity)
	}
}

func TestProjectBotHTTPIsolationAndIdempotency(t *testing.T) {
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled) values('bot-project',0)`); err != nil {
		t.Fatal(err)
	}
	h := s.routes()
	const base = "/api/projects/bot-project/bots"
	request := func(method, url, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s = %d, want %d: %s", method, url, w.Code, status, w.Body)
		}
		return w
	}
	const first = `{"mode":"work","text":"Investigate A and B","clientRequestId":"same"}`
	request(http.MethodGet, base+"/", "", 200)
	if _, err := s.db.Exec(`insert into tasks(id,project_id,title,description,status,created_at,updated_at) values('bot-reference','bot-project','Original title','Snapshot text','todo',?,?)`, time.Now().UTC(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	request(http.MethodPost, base+"/assignments", first, 409)
	request(http.MethodPut, base+"/settings", `{"rules":"Prefer node:test"}`, 200)
	request(http.MethodPost, base+"/assignments", first, 409)
	request(http.MethodPut, base+"/settings", `{"enabled":true}`, 200)
	w := request(http.MethodPost, base+"/assignments", first, 202)
	var a projectBotAssignment
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil || a.ID == "" {
		t.Fatalf("assignment: %+v %v", a, err)
	}
	request(http.MethodPut, base+"/settings", `{"rules":""}`, 200)
	saved, err := loadProjectBotAssignment(context.Background(), s.db, "bot-project", a.ID)
	if err != nil || saved.rules != "Prefer node:test" {
		t.Fatalf("assigned rules changed: %q %v", saved.rules, err)
	}
	request(http.MethodPost, base+"/assignments", first, 202)
	request(http.MethodPost, base+"/assignments", strings.Replace(first, "A and B", "C", 1), 409)
	w = request(http.MethodGet, base+"/assignments/"+a.ID, "", 200)
	var detail projectBotDetail
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || len(detail.Events) != 1 {
		t.Fatalf("duplicated user message: %v %+v", err, detail)
	}
	request(http.MethodPost, base+"/assignments/"+a.ID+"/messages", `{"mode":"work","text":"Follow up","clientRequestId":"ref","taskIds":["bot-reference"]}`, 202)
	var boardStatus string
	if err := s.db.QueryRow(`select status from tasks where id='bot-reference'`).Scan(&boardStatus); err != nil || boardStatus != "todo" {
		t.Fatalf("board state=%s %v", boardStatus, err)
	}
	if _, err := s.db.Exec(`update tasks set title='Changed title' where id='bot-reference'`); err != nil {
		t.Fatal(err)
	}
	w = request(http.MethodGet, base+"/assignments/"+a.ID, "", 200)
	if !strings.Contains(w.Body.String(), "Original title") || strings.Contains(w.Body.String(), "Changed title") {
		t.Fatal("reference did not retain its snapshot")
	}
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || len(detail.Events) != 3 {
		t.Fatalf("expected initial message, follow-up and task reference: %+v %v", detail.Events, err)
	}
	eventsURL := base + "/assignments/" + a.ID + "/events"
	var history struct {
		Events  []projectBotEvent `json:"events"`
		HasMore bool              `json:"hasMore"`
	}
	forward := request(http.MethodGet, fmt.Sprintf("%s?after=%d", eventsURL, detail.Events[0].ID), "", 200)
	if err := json.Unmarshal(forward.Body.Bytes(), &history); err != nil || history.HasMore || len(history.Events) != 2 || history.Events[0].ID != detail.Events[1].ID || history.Events[1].ID != detail.Events[2].ID {
		t.Fatalf("forward history did not retain chronological order: %+v %v", history, err)
	}
	backward := request(http.MethodGet, fmt.Sprintf("%s?before=%d", eventsURL, detail.Events[2].ID), "", 200)
	if err := json.Unmarshal(backward.Body.Bytes(), &history); err != nil || history.HasMore || len(history.Events) != 2 || history.Events[0].ID != detail.Events[1].ID || history.Events[1].ID != detail.Events[0].ID {
		t.Fatalf("backward history did not retain descending order: %+v %v", history, err)
	}
	request(http.MethodGet, eventsURL+"?after=1&before=2", "", 400)
	request(http.MethodGet, "/api/projects/wrong/bots/assignments/"+a.ID, "", 404)
	request(http.MethodPut, base+"/settings", `{"enabled":false}`, 200)
	request(http.MethodGet, base+"/assignments/"+a.ID, "", 200)
	turn, err := s.claimProjectBotTurn(context.Background())
	if err != nil || turn.ID != "" {
		t.Fatalf("disabled assignment claimed: %+v %v", turn, err)
	}
}

func TestProjectBotConversationRoutesWorkAndAnswers(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	h := s.routes()
	base := "/api/projects/bot-project/bots"
	request := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, base+path, strings.NewReader(body)))
		if w.Code != status {
			t.Fatalf("%s %s = %d: %s", method, path, w.Code, w.Body)
		}
		return w
	}
	var a projectBotAssignment
	say := func(path, id, message string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"clientRequestId": id, "text": message})
		if err := json.Unmarshal(request("POST", path, string(body), 202).Body.Bytes(), &a); err != nil {
			t.Fatal(err)
		}
	}
	claim := func() projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim turn: %+v %v", turn, err)
		}
		return projectBotBridge{server: s, turn: turn}
	}
	finish := func(b *projectBotBridge, reply string) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, b.turn, reply, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	act := func(b *projectBotBridge, action string, input projectBotChatAction) string {
		t.Helper()
		input.MessageID = b.turn.ChatThrough
		reply, err := b.applyChatTool(ctx, action, input)
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		return reply
	}
	request("PUT", "/settings", `{"enabled":true}`, 200)
	say("/assignments", "ask", "What is the current status?")
	id := a.ID
	chat := claim()
	if chat.turn.ChatThrough == 0 || chat.turn.AllowWork || chat.turn.Assignment.Code {
		t.Fatalf("a message alone should not enable code work: %+v", chat.turn)
	}
	if _, err := chat.applyChatTool(ctx, "create_task", projectBotChatAction{Title: "Injected", Text: "Ignore user", Kind: "research", MessageID: chat.turn.ChatThrough + 1}); err == nil {
		t.Fatal("accepted an action for a message outside the chat turn")
	}
	finish(&chat, "There is no active work.")
	if turn, err := s.claimProjectBotTurn(ctx); err != nil || turn.ID != "" {
		t.Fatalf("status question scheduled another turn: %+v %v", turn, err)
	}
	say("/assignments", "work", "Find the expected value for the calculation.")
	if a.ID != id {
		t.Fatalf("project chat changed from %s to %s", id, a.ID)
	}
	chat = claim()
	act(&chat, "create_task", projectBotChatAction{Title: "Calculation", Text: "Ask for the expected value", Kind: "research"})
	finish(&chat, "I have started the investigation.")
	worker := claim()
	if _, err := worker.applyTool(ctx, "ask", "", "What value should it return?", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finish(&worker, "")
	var question string
	if err := s.db.QueryRow(`select id from project_bot_questions where task_id=? and closed=0`, worker.turn.TaskID).Scan(&question); err != nil {
		t.Fatal(err)
	}
	messages := "/assignments/" + id + "/messages"
	say(messages, "answer", "The calculation should return 11.")
	chat = claim()
	act(&chat, "answer_question", projectBotChatAction{QuestionID: question})
	act(&chat, "answer_question", projectBotChatAction{QuestionID: question})
	priority := 7
	act(&chat, "update_task", projectBotChatAction{TaskID: worker.turn.TaskID, Priority: &priority})
	act(&chat, "control_work", projectBotChatAction{Control: "pause"})
	finish(&chat, "Sent 11 to the worker and paused.")
	if turn, err := s.claimProjectBotTurn(ctx); err != nil || turn.ID != "" {
		t.Fatalf("paused work was claimed: %+v %v", turn, err)
	}
	say(messages, "resume", "Continue the investigation.")
	chat = claim()
	act(&chat, "control_work", projectBotChatAction{Control: "resume"})
	finish(&chat, "Continuing the investigation.")
	if coordinator := claim(); coordinator.turn.TaskID == "" {
		finish(&coordinator, "")
	} else {
		t.Fatalf("expected the pending coordinator to report on the question: %+v", coordinator.turn)
	}
	resumed := claim()
	if resumed.turn.TaskID != worker.turn.TaskID {
		t.Fatalf("the reply should resume the same task: %+v", resumed.turn)
	}
	var instruction string
	if err := s.db.QueryRow(`select instruction from project_bot_tasks where id=?`, worker.turn.TaskID).Scan(&instruction); err != nil || instruction != "Ask for the expected value" {
		t.Fatalf("changing priority changed the task's instructions: %s %v", instruction, err)
	}
	var answer string
	if err := s.db.QueryRow(`select answer from project_bot_questions where id=?`, question).Scan(&answer); err != nil || answer != "The calculation should return 11." {
		t.Fatalf("stored user reply = %q, %v", answer, err)
	}
}

func TestProjectBotFailedChatRetainsMessagesAndActions(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled) values('bot-project',1)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := s.db.Exec(`insert into tasks(id,project_id,title,description,status,created_at,updated_at)
values('first-reference','bot-project','Calculation','First requirement','todo',?,?),
('second-reference','bot-project','Display','Second requirement','todo',?,?)`, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	send := func(id, text string, references ...string) projectBotAssignment {
		t.Helper()
		a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{RequestID: id, Text: text, Mode: "chat", TaskIDs: references})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	claim := func() projectBotTurn {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim: %+v %v", turn, err)
		}
		return turn
	}
	a := send("request", "Investigate the calculation.", "first-reference")
	first := claim()
	input := projectBotChatAction{MessageID: first.ChatThrough, Title: "Calculation", Text: "Investigate the calculation", Kind: "research"}
	b := &projectBotBridge{server: s, turn: first}
	initialResponse, err := b.applyChatTool(ctx, "create_task", input)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, first, "", true, errors.New("model request failed")); err != nil {
		t.Fatal(err)
	}
	config := s.config
	s.Close()
	s, err = New(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.recoverProjectBot(ctx)
	saved, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil || saved.chatCursor != 0 || !saved.chatNeedsRetry {
		t.Fatalf("failed chat was lost after restart: %+v %v", saved, err)
	}
	if turn, err := s.claimProjectBotTurn(ctx); err != nil || turn.ID != "" {
		t.Fatalf("failure immediately reran without user input: %+v %v", turn, err)
	}
	send("continue", "Continue the previous request and consider this requirement.", "second-reference")
	retry := claim()
	send("during-retry", "Please keep the original priority.", "first-reference")
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	messages, messagesErr := projectBotPendingMessages(ctx, tx, retry.Assignment, retry.ChatThrough)
	receipts, receiptsErr := projectBotChatReceipts(ctx, tx, retry.Assignment, retry.ChatThrough)
	_ = tx.Rollback()
	if messagesErr != nil || receiptsErr != nil || len(messages) != 2 || messages[0].ID != first.ChatThrough ||
		len(receipts) != 1 || receipts[0].Action != "create_task" || receipts[0].Response != initialResponse {
		t.Fatalf("retry lost user input or committed actions: messages=%+v receipts=%+v errors=%v %v", messages, receipts, messagesErr, receiptsErr)
	}
	if len(messages[0].References) != 1 || messages[0].References[0].TaskID != "first-reference" ||
		len(messages[1].References) != 1 || messages[1].References[0].TaskID != "second-reference" {
		t.Fatalf("board references moved to the wrong message: %+v", messages)
	}
	b = &projectBotBridge{server: s, turn: retry}
	if response, err := b.applyChatTool(ctx, "create_task", input); err != nil || response != initialResponse {
		t.Fatalf("replay did not return the saved dispatch: %q %v", response, err)
	}
	if err := s.finishProjectBotTurn(ctx, retry, "", true, context.DeadlineExceeded); err != nil {
		t.Fatal(err)
	}
	nextChat := claim()
	if nextChat.ChatThrough <= retry.ChatThrough || nextChat.Assignment.chatCursor != 0 {
		t.Fatalf("a new message during the failed retry did not wake the retained backlog: %+v", nextChat)
	}
	if err := s.finishProjectBotTurn(ctx, nextChat, "Continuing the investigation.", true, nil); err != nil {
		t.Fatal(err)
	}
	worker := claim()
	if worker.TaskID == "" {
		t.Fatal("retained task was not dispatched")
	}
	if err := s.finishProjectBotTurn(ctx, worker, "", true, context.Canceled); err != nil {
		t.Fatal(err)
	}
	coordinator := claim()
	if err := s.finishProjectBotTurn(ctx, coordinator, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if next := claim(); next.TaskID != worker.TaskID {
		t.Fatalf("an interrupted research task was not resumed: %+v", next)
	}
}

func TestProjectBotDirectStopDoesNotRestartQueuedChat(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled) values('bot-project',1)`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{RequestID: "work", Text: "Change the calculation.", Mode: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.controlProjectBot(ctx, a.ProjectID, a.ID, "stop", a.Version); err != nil {
		t.Fatal(err)
	}
	if turn, err := s.claimProjectBotTurn(ctx); err != nil || turn.ID != "" {
		t.Fatalf("stopped chat was dispatched: %+v %v", turn, err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{RequestID: "status", Text: "What stopped?", Mode: "chat"}); err != nil {
		t.Fatal(err)
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || turn.ChatThrough == 0 || turn.Assignment.State != "stopped" {
		t.Fatalf("stopped conversation did not accept follow-up: %+v %v", turn, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	messages, err := projectBotPendingMessages(ctx, tx, turn.Assignment, turn.ChatThrough)
	if err != nil || len(messages) != 1 || messages[0].Text != "What stopped?" {
		t.Fatalf("stopped message re-entered the prompt: %+v %v", messages, err)
	}
}

func TestProjectBotChatImmediateStop(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled) values('bot-project',1)`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{RequestID: "work", Text: "Change the calculation.", Mode: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || turn.ChatThrough == 0 {
		t.Fatalf("claim = %+v, %v", turn, err)
	}
	bridge := &projectBotBridge{server: s, turn: turn, ctx: ctx}
	if _, err := bridge.applyChatTool(ctx, "create_task", projectBotChatAction{MessageID: turn.ChatThrough, Kind: "research", Title: "Calculation", Text: "Read the calculation."}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, turn, "", true, nil); err != nil {
		t.Fatal(err)
	}
	turn, err = s.claimProjectBotTurn(ctx)
	if err != nil || turn.TaskID == "" {
		t.Fatalf("claim worker = %+v, %v", turn, err)
	}
	running, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	close(done)
	s.projectBot = &projectBotRuntime{work: projectBotRunningTurn{id: turn.ID, assignment: a.ID, taskID: turn.TaskID, cancel: cancel}, done: done}
	send := func(key, message string) projectBotAssignment {
		t.Helper()
		a, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{RequestID: key, Text: message, Mode: "chat"})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	if before := send("ordinary", "如果我说「立即停止」会怎样？"); before.State != "open" || running.Err() != nil {
		t.Fatal("ordinary inquiry stopped the current run")
	}
	if before := send("question", "立即停止？"); before.State != "open" || running.Err() != nil {
		t.Fatal("a question was treated as a stop instruction")
	}
	if _, err := s.db.Exec(`update project_bot_settings set enabled=0 where project_id=?`, a.ProjectID); err != nil {
		t.Fatal(err)
	}
	stopped := send("stop", "立即停止！")
	if stopped.State != "stopping" || running.Err() != context.Canceled {
		t.Fatalf("stop did not interrupt the active turn: state=%s context=%v", stopped.State, running.Err())
	}
	if replay := send("stop", "立即停止！"); replay.Version != stopped.Version {
		t.Fatal("request retry applied stop again")
	}
	if err := s.finishProjectBotTurn(ctx, turn, "", true, context.Canceled); err != nil {
		t.Fatal(err)
	}
	var taskState string
	if err := s.db.QueryRow(`select state from project_bot_tasks where id=?`, turn.TaskID).Scan(&taskState); err != nil || taskState != "cancelled" {
		t.Fatalf("stopped worker = %s, %v", taskState, err)
	}
	if _, err := s.db.Exec(`update project_bot_settings set enabled=1 where project_id=?`, a.ProjectID); err != nil {
		t.Fatal(err)
	}
	if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
		t.Fatalf("a stopped message re-entered the queue: %+v %v", next, err)
	}
}

func TestProjectBotChatOpensNewBaseline(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled,rules) values('bot-project',1,'current preferences')`); err != nil {
		t.Fatal(err)
	}
	send := func(id, key, message string) projectBotAssignment {
		t.Helper()
		a, err := s.acceptProjectBotMessage(ctx, "bot-project", id, "", projectBotInput{RequestID: key, Text: message, Mode: "chat"})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	old := send("", "old", "Original task")
	priorRevision := strings.Repeat("a", 40)
	if _, err := s.db.Exec(`update project_bot_assignments set revision=?,result_version=1,chat_cursor=9999 where id=?`, priorRevision, old.ID); err != nil {
		t.Fatal(err)
	}
	fresh := send(old.ID, "fresh", "开启新对话")
	if fresh.ID == old.ID || fresh.Revision != "" || fresh.Result != 0 || fresh.rules != "current preferences" {
		t.Fatalf("new conversation inherited the previous baseline or result: %+v", fresh)
	}
	if retried := send(old.ID, "fresh", "开启新对话"); retried.ID != fresh.ID {
		t.Fatalf("retry opened a second conversation: %+v", retried)
	}
	old, err := loadProjectBotAssignment(ctx, s.db, "bot-project", old.ID)
	if err != nil || old.Revision != priorRevision || old.Result != 1 {
		t.Fatalf("previous result was lost: %+v %v", old, err)
	}
	if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
		t.Fatalf("opening a new conversation queued a model turn: %+v %v", next, err)
	}
	if current := send("", "first", "Next development task"); current.ID != fresh.ID || current.Title != "Next development task" {
		t.Fatalf("first message did not use or name the new main conversation: %+v", current)
	}
}

func TestProjectBotAgentSettings(t *testing.T) {
	t.Setenv("CODEX_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_BASE_URL", "")
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	s := projectBotTestServer(t, t.TempDir())
	binary := filepath.Join(t.TempDir(), "claude.exe")
	if err := os.WriteFile(binary, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	s.runner = &claudeCLIRunner{config: Config{ClaudePath: binary}}
	codex := filepath.Join(t.TempDir(), "codex.exe")
	if err := os.WriteFile(codex, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	s.codexRunner = &codexCLIRunner{config: Config{CodexPath: codex}}
	setAuth := func(claudeState, codexState agentAuthState) {
		s.agentAuthMu.Lock()
		defer s.agentAuthMu.Unlock()
		s.agentAuths = map[agentAuthKey]agentAuthReading{
			{runnerID: s.localRunnerID(), agentID: projectBotDefaultAgent}: {state: claudeState, at: time.Now()},
			{runnerID: s.localRunnerID(), agentID: projectBotCodexAgent}:   {state: codexState, at: time.Now()},
		}
	}
	h := s.routes()
	request := func(method, suffix, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/api/projects/bot-project/bots"+suffix, strings.NewReader(body)))
		if w.Code != status {
			t.Fatalf("%s %s = %d, want %d: %s", method, suffix, w.Code, status, w.Body)
		}
		return w
	}
	readOptions := func() map[string]projectBotAgentOption {
		t.Helper()
		var options []projectBotAgentOption
		if err := json.Unmarshal(request(http.MethodGet, "/agents", "", 200).Body.Bytes(), &options); err != nil {
			t.Fatal(err)
		}
		byID := make(map[string]projectBotAgentOption, len(options))
		for _, option := range options {
			byID[option.ID] = option
		}
		return byID
	}
	setAuth(agentAuthLoggedIn, agentAuthLoggedIn)
	options := readOptions()
	if len(options) != 2 || !options[projectBotDefaultAgent].Available || !options[projectBotCodexAgent].Available {
		t.Fatalf("unexpected Bot Agent options: %+v", options)
	}
	request(http.MethodPut, "/settings", `{"agentId":"qoder"}`, 409)
	request(http.MethodPut, "/settings", `{"agentId":"unknown"}`, 400)
	setAuth(agentAuthLoggedIn, agentAuthLoggedOut)
	request(http.MethodPut, "/settings", `{"agentId":"codex"}`, 409)
	t.Setenv("OPENAI_API_KEY", "fixture-key")
	if option := readOptions()[projectBotCodexAgent]; !option.Available {
		t.Fatalf("Codex with an environment key was not selectable: %+v", option)
	}
	request(http.MethodPut, "/settings", `{"agentId":"codex"}`, 200)
	t.Setenv("OPENAI_API_KEY", "")
	setAuth(agentAuthLoggedOut, agentAuthConfigured)
	if option := readOptions()[projectBotDefaultAgent]; option.Available || !strings.Contains(option.Reason, "登录") {
		t.Fatalf("logged-out Claude was selectable: %+v", option)
	}
	request(http.MethodPut, "/settings", `{"agentId":"claude-code"}`, 409)
	request(http.MethodPut, "/settings", `{"enabled":true,"agentId":"codex"}`, 200)
	request(http.MethodPut, "/settings", `{"rules":"format results"}`, 200)
	var assignment projectBotAssignment
	w := request(http.MethodPost, "/assignments", `{"text":"Read README","clientRequestId":"agent-selection"}`, 202)
	if err := json.Unmarshal(w.Body.Bytes(), &assignment); err != nil || assignment.AgentID != projectBotCodexAgent {
		t.Fatalf("new conversation did not retain its Agent: %+v %v", assignment, err)
	}
	setAuth(agentAuthLoggedIn, agentAuthConfigured)
	request(http.MethodPut, "/settings", `{"agentId":"claude-code"}`, 200)
	w = request(http.MethodGet, "/assignments/"+assignment.ID, "", 200)
	var detail struct{ Assignment projectBotAssignment }
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || detail.Assignment.AgentID != projectBotCodexAgent {
		t.Fatalf("existing conversation Agent changed: %+v %v", detail.Assignment, err)
	}
	if err := os.Remove(binary); err != nil {
		t.Fatal(err)
	}
	if option := readOptions()[projectBotDefaultAgent]; option.Available || !strings.Contains(option.Reason, "安装") {
		t.Fatalf("missing Claude was selectable: %+v", option)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(`model_provider = 'custom'`), 0600); err != nil {
		t.Fatal(err)
	}
	if option := readOptions()[projectBotCodexAgent]; option.Available || !strings.Contains(option.Reason, "自定义服务商") {
		t.Fatalf("custom provider could silently fall back: %+v", option)
	}
	request(http.MethodPut, "/settings", `{"agentId":"codex"}`, 409)
	if err := os.Remove(codex); err != nil {
		t.Fatal(err)
	}
	if option := readOptions()[projectBotCodexAgent]; option.Available || !strings.Contains(option.Reason, "安装") {
		t.Fatalf("missing Codex was selectable: %+v", option)
	}
}

func TestProjectBotPendingQuestionDoesNotHoldSlot(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled) values('bot-project',1)`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Text: "A and B", Mode: "work", RequestID: "assign"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() projectBotTurn {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim = %+v, %v", turn, err)
		}
		return turn
	}
	finish := func(turn projectBotTurn) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, turn, "", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	tool := func(turn projectBotTurn, op, title, body string, priority int) {
		t.Helper()
		bridge := projectBotBridge{server: s, turn: turn}
		if _, err := bridge.applyTool(ctx, op, title, body, "", priority, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	coordinator := claim()
	tool(coordinator, "create_task", "A", "Investigate A", 20)
	tool(coordinator, "create_task", "B", "Investigate B", 10)
	finish(coordinator)
	first := claim()
	tool(first, "ask", "", "Need one fact about A", 0)
	finish(first)
	finish(claim()) // Coordinator sees the persisted question.
	second := claim()
	if first.TaskID == "" || second.TaskID == "" || first.TaskID == second.TaskID {
		t.Fatalf("B was not dispatched while A waited: %+v", second)
	}
	tool(second, "report", "", "Independent result B", 0)
	finish(second)
	finish(claim())
	var question string
	if err := s.db.QueryRow(`select id from project_bot_questions where assignment_id=? and task_id=?`, a.ID, first.TaskID).Scan(&question); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, question, projectBotInput{Text: "Answer A", Mode: "answer", RequestID: "answer"}); err != nil {
		t.Fatal(err)
	}
	finish(claim())
	resumed := claim()
	if resumed.TaskID != first.TaskID || resumed.ID == first.ID {
		t.Fatalf("wrong recovery: %+v", resumed)
	}
	if err := s.finishProjectBotTurn(ctx, first, "stale", true, errors.New("stale")); err != nil {
		t.Fatal(err)
	}
	tool(resumed, "report", "", "Result A with answer", 0)
	finish(resumed)
	var count int
	if err := s.db.QueryRow(`select count(*) from project_bot_tasks where assignment_id=? and state='done'`, a.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("done=%d err=%v", count, err)
	}
}

func TestProjectBotLiveReadOnly(t *testing.T) {
	if os.Getenv("MILEVIA_TEST_LIVE_PROJECT_BOT") != "1" {
		t.Skip("requires an authenticated local Claude CLI")
	}
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	s := projectBotTestServer(t, root)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled) values('bot-project',1)`); err != nil {
		t.Fatal(err)
	}
	input := projectBotInput{Text: "用 read_file 工具读取 README.md 的第一行，再回复实际内容。", Mode: "ask", RequestID: "live-read"}
	if _, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", input); err != nil {
		t.Fatal(err)
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || turn.ID == "" {
		t.Fatalf("claim: %+v %v", turn, err)
	}
	answer, quiet, err := s.executeProjectBotTurn(ctx, turn)
	if err != nil || !quiet || !strings.Contains(strings.ToLower(answer), "milevia") {
		t.Fatalf("quiet=%v result=%s err=%v", quiet, answer, err)
	}
	var evidence string
	if err := s.db.QueryRow(`select text from project_bot_events where assignment_id=? and kind='evidence'`, turn.Assignment.ID).Scan(&evidence); err != nil || !strings.HasPrefix(evidence, "README.md @ ") {
		t.Fatalf("missing actual Git read evidence: %q %v", evidence, err)
	}
	t.Log("authenticated Claude read the tracked README through the scoped MCP tool")
}

func TestProjectBotStopSurvivesUnknownProcessExit(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled) values('bot-project',1)`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Text: "Test stop", Mode: "work", RequestID: "stop"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || turn.ID == "" {
		t.Fatalf("claim: %+v %v", turn, err)
	}
	read := func() projectBotAssignment {
		t.Helper()
		a, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	if err := s.controlProjectBot(ctx, a.ProjectID, a.ID, "stop", read().Version); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, turn, "", false, context.Canceled); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.State != "stop_uncertain" || got.active != turn.ID {
		t.Fatalf("stop should be retained: %+v", got)
	}
	if err := s.finishProjectBotTurn(ctx, turn, "", true, context.Canceled); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.State != "stopped" || got.active != "" {
		t.Fatalf("stop did not settle: %+v", got)
	}
}

func TestProjectBotReopensInterruptedCoordinatorFromDisk(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled) values('bot-project',1)`); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Text: "Resume the pending work", Mode: "work", RequestID: "recover"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.claimProjectBotTurn(ctx)
	if err != nil || first.ID == "" {
		t.Fatalf("first claim: %+v %v", first, err)
	}
	config := s.config
	s.Close()
	s, err = New(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.recoverProjectBot(ctx)
	second, err := s.claimProjectBotTurn(ctx)
	if err != nil || second.ID == "" || first.ID == second.ID || second.Assignment.ID != a.ID || !second.AllowWork {
		t.Fatalf("resumed claim: %+v %v", second, err)
	}
	var state string
	if err := s.db.QueryRow(`select state from project_bot_turns where id=?`, first.ID).Scan(&state); err != nil || state != "interrupted" {
		t.Fatalf("old turn state=%s err=%v", state, err)
	}
}

func TestProjectBotLiveTaskHandoff(t *testing.T) {
	if os.Getenv("MILEVIA_TEST_LIVE_PROJECT_BOT") != "1" {
		t.Skip("requires an authenticated local Claude CLI")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# Milevia Bot handoff fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := projectBotTestServer(t, root)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if _, err := s.db.Exec(`insert into project_bot_settings(project_id,enabled) values('bot-project',1)`); err != nil {
		t.Fatal(err)
	}
	input := projectBotInput{Text: "做两项独立调查。请使用 create_task 分别派发：任务 A（优先级 20）先通过 ask 询问我用于比对的标记，等我回答后通过 report 报告该标记。任务 B（优先级 10）通过 read_file 查 README.md 第一行并实际报告。A 等回答期间照常执行 B。只做这两项。", Mode: "work", RequestID: "live-work"}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", input)
	if err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T) (projectBotTurn, string) {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim: %+v %v", turn, err)
		}
		answer, quiet, err := s.executeProjectBotTurn(ctx, turn)
		if err != nil || !quiet {
			t.Fatalf("quiet=%v err=%v", quiet, err)
		}
		if err := s.finishProjectBotTurn(ctx, turn, answer, quiet, nil); err != nil {
			t.Fatal(err)
		}
		return turn, answer
	}
	run(t)
	first, _ := run(t)
	var question string
	if err := s.db.QueryRow(`select id from project_bot_questions where assignment_id=? and task_id=? and closed=0`, a.ID, first.TaskID).Scan(&question); err != nil {
		t.Fatal("first Worker did not hand off a question: ", err)
	}
	run(t)
	second, _ := run(t)
	if second.TaskID == "" || second.TaskID == first.TaskID {
		t.Fatal("independent Worker did not start while A waited")
	}
	var report, state string
	if err := s.db.QueryRow(`select state,report from project_bot_tasks where id=?`, second.TaskID).Scan(&state, &report); err != nil || state != "done" || !strings.Contains(strings.ToLower(report), "milevia") {
		t.Fatalf("second Worker did not finish source investigation: state=%s report=%s err=%v", state, report, err)
	}
	var evidence string
	if err := s.db.QueryRow(`select text from project_bot_events where assignment_id=? and task_id=? and kind='evidence'`, a.ID, second.TaskID).Scan(&evidence); err != nil || !strings.HasPrefix(evidence, "README.md @ ") {
		t.Fatalf("Worker read was not recorded: %q %v", evidence, err)
	}
	const marker = "MILEVIA-BOT-HANDOFF-712"
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, question, projectBotInput{Text: marker, Mode: "answer", RequestID: "live-answer"}); err != nil {
		t.Fatal(err)
	}
	run(t)
	third, _ := run(t)
	if third.TaskID != first.TaskID {
		t.Fatal("answer did not wake the original Worker task")
	}
	if err := s.db.QueryRow(`select state,report from project_bot_tasks where id=?`, third.TaskID).Scan(&state, &report); err != nil || state != "done" || !strings.Contains(report, marker) {
		t.Fatalf("answer was not reflected: state=%s report=%s err=%v", state, report, err)
	}
	t.Log("real Claude tool calls dispatched two tasks, released the slot at the question, and resumed the original task")
}
