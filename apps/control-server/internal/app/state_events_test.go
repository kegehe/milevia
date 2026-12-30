package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestStateEventsWebSocketContract 用真实 gorilla/websocket 客户端连接 /ws/events，
// 触发一次 broadcastStateEvent，读取一帧并校验线上 JSON 字段名（type/projectId 及
// omitempty）与语义 —— 这是前端 /ws/events 解析依赖的契约，防止 json tag 改名而测试假绿。
func TestStateEventsWebSocketContract(t *testing.T) {
	server := newTestServer(t)
	httpServer := httptest.NewServer(server.routes())
	t.Cleanup(httpServer.Close)

	wsURL := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/ws/events"
	connection, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{httpServer.URL}})
	if err != nil {
		t.Fatalf("dial /ws/events: %v", err)
	}
	defer connection.Close()

	connection.SetReadDeadline(time.Now().Add(2 * time.Second))
	var initial StateEvent
	if err := connection.ReadJSON(&initial); err != nil || initial.Type != stEvAll || initial.ID == "" {
		t.Fatalf("read initial all frame: event=%+v err=%v", initial, err)
	}

	second, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{httpServer.URL}})
	if err != nil {
		t.Fatalf("dial second /ws/events: %v", err)
	}
	defer second.Close()
	second.SetReadDeadline(time.Now().Add(2 * time.Second))
	var secondInitial StateEvent
	if err := second.ReadJSON(&secondInitial); err != nil || secondInitial.Type != stEvAll || secondInitial.ID == "" || secondInitial.ID == initial.ID {
		t.Fatalf("read second connection's initial frame: event=%+v err=%v", secondInitial, err)
	}

	server.broadcastStateEvent(stEvScheduledTasks, "proj-1")

	if err := connection.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	_, data, err := connection.ReadMessage()
	if err != nil {
		t.Fatalf("read state event frame: %v", err)
	}
	// 用原始 map 断言线上字段名，而非复用 Go struct（避免 struct→json tag 隐式推断掩盖改名）。
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode frame %s: %v", data, err)
	}
	if raw["type"] != "scheduled-tasks" {
		t.Fatalf("frame type = %v, want scheduled-tasks (线上字段名必须是 type)", raw["type"])
	}
	if raw["projectId"] != "proj-1" {
		t.Fatalf("frame projectId = %v, want proj-1 (线上字段名必须是 projectId)", raw["projectId"])
	}
	if id, ok := raw["id"].(string); !ok || id == "" {
		t.Fatalf("frame must carry a deduplication id: %v", raw)
	}
	var secondChange StateEvent
	if err := second.ReadJSON(&secondChange); err != nil || secondChange.ID != raw["id"] || secondChange.Type != stEvScheduledTasks {
		t.Fatalf("second connection did not receive the same live change: event=%+v err=%v", secondChange, err)
	}
}

func TestConversationActivitySignalsAndReplaysPendingInteractions(t *testing.T) {
	s := newTestServer(t)
	runID := seedConversation(t, s, "project", "conversation")
	if _, err := s.db.Exec("update runs set status='running' where id=?", runID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("update conversations set status='running' where id='conversation'"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.runContexts[runID] = "conversation"
	s.runTokens[runID] = "test-approval-token"
	s.mu.Unlock()
	httpServer := httptest.NewServer(s.routes())
	defer httpServer.Close()
	wsURL := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/ws/events"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{httpServer.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	expect := func(phase string) {
		t.Helper()
		if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		for {
			var event StateEvent
			if err := conn.ReadJSON(&event); err != nil {
				t.Fatalf("waiting for %s: %v", phase, err)
			}
			if event.Type != stEvConversationActivity {
				continue
			}
			if event.ConversationID != "conversation" || event.ID == "" {
				t.Fatalf("wrong activity event: %+v", event)
			}
			tab, err := s.conversationTabSummary(context.Background(), conversationActivityCursor{ConversationID: event.ConversationID})
			if err != nil || tab.Phase != phase {
				t.Fatalf("expected %s, got %+v, err=%v", phase, tab, err)
			}
			return
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	approvalRequest := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/internal/approvals/wait", strings.NewReader(`{"hook_event_name":"PreToolUse","tool_name":"mcp__example__status","tool_use_id":"tool-1","tool_input":null}`))
	approvalRequest.Header.Set("X-Auto-Run-ID", runID)
	approvalRequest.Header.Set("X-Auto-Approval-Token", "test-approval-token")
	approvalResponse := httptest.NewRecorder()
	approvalDone := make(chan struct{})
	go func() {
		defer close(approvalDone)
		s.routes().ServeHTTP(approvalResponse, approvalRequest)
	}()
	defer func() {
		cancel()
		<-approvalDone
	}()
	expect("waiting_approval")
	if _, err := s.db.Exec("insert into runs(id,conversation_id,status,created_at) values ('queued','conversation','queued',?)", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := s.beginAsk(ctx, "conversation", runID, askFixtureQuestions())
		done <- err
	}()
	expect("waiting_answer")
	seedEvents(t, s, "conversation", runID, "assistant", "newer-", 6, time.Now().UTC().Add(time.Minute))
	assertPendingIDs := func(want ...string) {
		t.Helper()
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation?limit=4&historyVersion=", nil))
		var page struct {
			PendingInteractionIDs []string
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || page.PendingInteractionIDs == nil || len(page.PendingInteractionIDs) != len(want) {
			t.Fatalf("pending IDs = %#v, want %v (%v)", page.PendingInteractionIDs, want, err)
		}
		for _, id := range want {
			if !slices.Contains(page.PendingInteractionIDs, id) {
				t.Fatalf("missing live event %s in %v", id, page.PendingInteractionIDs)
			}
		}
	}
	readPage := func(cursor string) ([]Event, []Event, string) {
		t.Helper()
		response := httptest.NewRecorder()
		s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/conversation?limit=4&cursor="+cursor, nil))
		var page struct {
			Events              []Event
			PendingInteractions []Event
			NextCursor          string
		}
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || response.Code != http.StatusOK {
			t.Fatalf("read conversation: %d %s (%v)", response.Code, response.Body.String(), err)
		}
		return page.Events, page.PendingInteractions, page.NextCursor
	}
	first, pending, next := readPage("")
	var approvalID string
	foundAsk := false
	for _, event := range pending {
		switch event.Type {
		case "ask.pending":
			foundAsk = true
		case "approval.pending":
			var payload struct{ ApprovalID string }
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			approvalID = payload.ApprovalID
		}
	}
	if !foundAsk || approvalID == "" || len(first) != 4 || len(pending) != 2 {
		t.Fatalf("pending interactions: %+v (history length %d)", pending, len(first))
	}
	assertPendingIDs(pending[0].ID, pending[1].ID)
	cursor, err := decodeConversationPageCursor(next)
	if err != nil || cursor.Event == nil || cursor.Event.ID != "newer-"+padIndex(2) {
		t.Fatalf("pending events changed the page cursor: %+v (%v)", cursor, err)
	}
	second, supplemental, _ := readPage(next)
	if len(supplemental) != 0 || len(second) != 4 || second[2].ID != "newer-"+padIndex(0) || second[3].ID != "newer-"+padIndex(1) {
		t.Fatalf("older page skipped by supplemental events: %+v", second)
	}
	askID := waitForAskID(t, s, "conversation")
	if response := answer(t, s, askID, `{"answers":{"q1":"SQLite"}}`); response.Code != http.StatusAccepted {
		t.Fatalf("answer: %s", response.Body.String())
	}
	expect("waiting_approval")
	resolved := httptest.NewRecorder()
	s.routes().ServeHTTP(resolved, httptest.NewRequest(http.MethodPost, "/api/approvals/"+approvalID, strings.NewReader(`{"decision":"allow"}`)))
	if resolved.Code != http.StatusAccepted {
		t.Fatalf("approval: %d %s", resolved.Code, resolved.Body.String())
	}
	expect("running")
	<-approvalDone
	if approvalResponse.Code != http.StatusOK || !strings.Contains(approvalResponse.Body.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("hook result: %d %s", approvalResponse.Code, approvalResponse.Body.String())
	}
	_, after, _ := readPage("")
	if len(after) != 0 {
		t.Fatalf("resolved interactions still supplemented: %+v", after)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	seedEvents(t, s, "conversation", runID, "assistant", "latest-", 8, time.Now().UTC().Add(2*time.Minute))
	assertPendingIDs()
}

func TestStateEventBroadcastIDsAreSharedAndUnique(t *testing.T) {
	first := &stateEventSubscriber{send: make(chan StateEvent, 2)}
	second := &stateEventSubscriber{send: make(chan StateEvent, 2)}
	s := &Server{stateEventSubs: map[*websocket.Conn]*stateEventSubscriber{
		new(websocket.Conn): first,
		new(websocket.Conn): second,
	}}
	s.broadcastStateEvent(stEvProjects, "project")
	a, b := <-first.send, <-second.send
	if a.ID == "" || a.ID != b.ID {
		t.Fatalf("one broadcast must share an id across subscribers: %q %q", a.ID, b.ID)
	}
	s.broadcastStateEvent(stEvProjects, "project")
	c, d := <-first.send, <-second.send
	if c.ID == a.ID || c.ID == "" || c.ID != d.ID {
		t.Fatalf("successive changes must receive distinct shared ids: %q %q %q", a.ID, c.ID, d.ID)
	}
}

// 删项目会连带删掉该项目的通知：必须通过 /ws/events 发 notifications 失效信号，
// 否则前端的未读角标会一直停在旧数字（通知列表本身要等重开才刷新）。
func TestProjectDeletionBroadcastsNotificationInvalidation(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('notif-project','Notifications',?,'wsl-local','main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	httpServer := httptest.NewServer(server.routes())
	t.Cleanup(httpServer.Close)

	wsURL := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/ws/events"
	connection, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{httpServer.URL}})
	if err != nil {
		t.Fatalf("dial /ws/events: %v", err)
	}
	defer connection.Close()
	connection.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := connection.ReadMessage(); err != nil {
		t.Fatalf("read initial all frame: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		server.stateEventSubMu.Lock()
		registered := len(server.stateEventSubs) == 1
		server.stateEventSubMu.Unlock()
		if registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("state event WebSocket was not registered")
		}
		time.Sleep(10 * time.Millisecond)
	}

	deleted := httptest.NewRecorder()
	server.routes().ServeHTTP(deleted, httptest.NewRequest(http.MethodDelete, "/api/projects/notif-project", nil))
	if deleted.Code != http.StatusNoContent {
		t.Fatalf("delete project: status=%d body=%s", deleted.Code, deleted.Body.String())
	}

	if err := connection.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	_, data, err := connection.ReadMessage()
	if err != nil {
		t.Fatalf("read invalidation frame: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode frame %s: %v", data, err)
	}
	if raw["type"] != "notifications" || raw["projectId"] != "notif-project" {
		t.Fatalf("invalidation frame = %v, want type=notifications projectId=notif-project", raw)
	}
}
