package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
