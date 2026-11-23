package cloud

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// 一台电脑的 WS 断了、但 cloud_instances.status 还停在 online 的时候，命令必须在
// 宽限期过后**落成终态**，而不是留在 queued 让手机端干等。
//
// 真实事故（2026-09-17）：桌面端 agent 在 07:35 与云端断开，而 07:35:03 那次快照
// 上传把 status 重新写成了 online（agentSnapshot 一定带 status='online'）。于是
// createCommand 的前置检查放行、pushCommand 找不到连接直接 return，命令躺在
// queued 里，手机端一路轮询到 30 秒上限才报"仍在处理中"，五分钟后才过期 ——
// 而它永远不会被投递。
//
// 宽限期本身是必要的：Agent 断线后会自动重连，重连时 sendPendingCommands 会把
// queued 的命令补投出去，一次几秒的抖动不该被当成故障。
func TestCommandFailsAfterGraceWhenNoRelayConnectionEndToEnd(t *testing.T) {
	server, handler := openTestServer(t)

	previousGrace := commandDeliveryGrace
	commandDeliveryGrace = 300 * time.Millisecond
	defer func() { commandDeliveryGrace = previousGrace }()

	instanceID, _ := registerTestInstance(t, handler)
	defer func() {
		_, _ = server.db.Exec(context.Background(), `delete from cloud_instances where instance_id=$1`, instanceID)
	}()

	// 制造"状态是 online、但没有任何 Agent 连接"这一状态：快照上传就是这么一个
	// 会把 status 写回 online 的路径。
	if _, err := server.db.Exec(context.Background(),
		`update cloud_instances set status='online', last_seen_at=now(), updated_at=now() where instance_id=$1`,
		instanceID); err != nil {
		t.Fatalf("force stale online status: %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/v1/instances/"+instanceID+"/commands",
		strings.NewReader(`{"type":"task.create","projectId":"project-1","payload":{"title":"t","description":"d","priority":"normal"}}`))
	request.Header.Set("Authorization", "Bearer user-token")
	request.Header.Set("Idempotency-Key", "no-relay-connection")
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	// 前置检查仍然放行（它只看状态字段），所以这里拿到的还是 202。
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("command status = %d, want %d: %s", recorder.Code, http.StatusAccepted, recorder.Body.String())
	}
	var accepted struct {
		CommandID string `json:"commandId"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &accepted); err != nil || accepted.CommandID == "" {
		t.Fatalf("command response has no commandId: %s", recorder.Body.String())
	}

	// 宽限期之内它必须还在 queued：那是 Agent 重连补投的窗口。
	var status string
	if err := server.db.QueryRow(context.Background(),
		`select status from cloud_commands where command_id=$1`, accepted.CommandID).Scan(&status); err != nil {
		t.Fatalf("read command: %v", err)
	}
	if status != "queued" {
		t.Fatalf("command status = %q during the grace period, want \"queued\" (an Agent reconnect must still be able to pick it up)", status)
	}

	// 宽限期过后，靠手机端的轮询把它推入终态。
	time.Sleep(commandDeliveryGrace + 100*time.Millisecond)
	poll := httptest.NewRequest(http.MethodGet, "/v1/commands/"+accepted.CommandID, nil)
	poll.Header.Set("Authorization", "Bearer user-token")
	pollRecorder := httptest.NewRecorder()
	handler.ServeHTTP(pollRecorder, poll)
	if pollRecorder.Code != http.StatusOK {
		t.Fatalf("poll status = %d: %s", pollRecorder.Code, pollRecorder.Body.String())
	}

	var result string
	if err := server.db.QueryRow(context.Background(),
		`select status, coalesce(result::text,'') from cloud_commands where command_id=$1`,
		accepted.CommandID).Scan(&status, &result); err != nil {
		t.Fatalf("read command: %v", err)
	}
	if status != "failed" {
		t.Fatalf("command status = %q after the grace period, want \"failed\": a command that can never be delivered must not sit in queued", status)
	}
	if !strings.Contains(result, "不在线") {
		t.Fatalf("failure result should tell the user the computer is offline, got %s", result)
	}
	// 落成 failed 之后，重连补投必须够不着它 —— 否则会出现"手机说失败了、
	// 电脑端过一会儿又执行了"。
	if !strings.Contains(pollRecorder.Body.String(), `"failed"`) {
		t.Fatalf("poll response should carry the terminal status, got %s", pollRecorder.Body.String())
	}
}

// 反面对照：命令一旦被 Agent 接单（received/executing），后续的"投不出去"判定
// 就不能再覆盖它的状态 —— 那会把一条正在执行的命令说成失败。
func TestFailUndeliverableCommandLeavesDeliveredCommandsAlone(t *testing.T) {
	server, handler := openTestServer(t)

	instanceID, _ := registerTestInstance(t, handler)
	defer func() {
		_, _ = server.db.Exec(context.Background(), `delete from cloud_instances where instance_id=$1`, instanceID)
	}()

	commandID := "cmd-" + strings.Repeat("a", 32)
	if _, err := server.db.Exec(context.Background(),
		`insert into cloud_commands(command_id,instance_id,idempotency_key,type,payload,status,expires_at) values($1,$2,$3,$4,'{}'::jsonb,'executing',now()+interval '5 minutes')`,
		commandID, instanceID, "in-flight", "task.dispatch"); err != nil {
		t.Fatalf("seed in-flight command: %v", err)
	}

	server.failUndeliverableCommand(commandID, "电脑端当前不在线，请确认电脑上的 Milevia 正在运行并已连接")

	var status string
	if err := server.db.QueryRow(context.Background(), `select status from cloud_commands where command_id=$1`, commandID).Scan(&status); err != nil {
		t.Fatalf("read command: %v", err)
	}
	if status != "executing" {
		t.Fatalf("in-flight command status = %q, want \"executing\" (it must not be overwritten)", status)
	}
}

func TestAgentReconnectReplaysMultipleBatchesWhileReadingResults(t *testing.T) {
	server, handler := openTestServer(t)
	instanceID, agentToken := registerTestInstance(t, handler)
	defer func() {
		_, _ = server.db.Exec(context.Background(), `delete from cloud_instances where instance_id=$1`, instanceID)
	}()

	const total = 105
	var createdAt time.Time
	if err := server.db.QueryRow(t.Context(), `select now()`).Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	expired := createdAt.Add(-time.Minute)
	valid := createdAt.Add(5 * time.Minute)
	prefix := instanceID + "-pending-"
	if _, err := server.db.Exec(t.Context(), `insert into cloud_commands(command_id,instance_id,idempotency_key,type,payload,status,expires_at,created_at)
		select $1 || lpad(i::text,3,'0'), $2, i::text, 'task.create',
			case when i=1 then '{}'::jsonb else jsonb_build_object('description', repeat('x', 240*1024)) end,
			case i%3 when 0 then 'queued' when 1 then 'received' else 'executing' end,
			case i%3 when 0 then $3::timestamptz else $4::timestamptz end, $5
		from generate_series(1,$6::int) as i`, prefix, instanceID, valid, expired, createdAt, total); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(t.Context(), `insert into cloud_commands(command_id,instance_id,idempotency_key,type,status,expires_at,created_at) values
		($1,$3,'expired-queued','task.create','queued',$4,$5), ($2,$3,'completed','task.create','completed',$6,$5)`,
		instanceID+"-a-expired", instanceID+"-b-completed", instanceID, expired, createdAt, valid); err != nil {
		t.Fatal(err)
	}

	relay := httptest.NewServer(handler)
	defer relay.Close()
	conn, response, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(relay.URL, "http")+"/v1/agent/connect?instanceId="+instanceID,
		http.Header{"X-Milevia-Agent-Token": []string{agentToken}})
	if err != nil {
		if response != nil {
			response.Body.Close()
		}
		t.Fatalf("connect agent: %v", err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	expected := make(map[string]time.Time, total)
	for index := 1; index <= total; index++ {
		expiresAt := expired
		if index%3 == 0 {
			expiresAt = valid
		}
		expected[fmt.Sprintf("%s%03d", prefix, index)] = expiresAt
	}
	readCommand := func(index int) string {
		t.Helper()
		var command commandDelivery
		if err := conn.ReadJSON(&command); err != nil {
			t.Fatalf("read pending command %d: %v", index, err)
		}
		expectedExpiry, ok := expected[command.CommandID]
		if !ok {
			t.Fatalf("unexpected or repeated pending command %d: %s", index, command.CommandID)
		}
		if !command.ExpiresAt.Equal(expectedExpiry) {
			t.Fatalf("pending command %s: expiresAt=%s, want %s", command.CommandID, command.ExpiresAt, expectedExpiry)
		}
		if command.Type != "task.create" || command.IdempotencyKey == "" || len(command.Payload) == 0 {
			t.Fatalf("pending command %s is missing its original type, idempotency key or payload", command.CommandID)
		}
		delete(expected, command.CommandID)
		return command.CommandID
	}
	firstID := readCommand(1)
	if err := conn.WriteJSON(map[string]any{"kind": "command.status", "commandId": firstID, "status": "completed", "result": map[string]string{"id": "original-task"}}); err != nil {
		t.Fatal(err)
	}
	// Pause reads to keep the backlog on the socket while the cloud handles the result.
	deadline := time.Now().Add(4 * time.Second)
	for {
		poll := httptest.NewRequest(http.MethodGet, "/v1/commands/"+firstID, nil)
		poll.Header.Set("Authorization", "Bearer user-token")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, poll)
		var value struct {
			Status string            `json:"status"`
			Result map[string]string `json:"result"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &value); err != nil || recorder.Code != http.StatusOK {
			t.Fatalf("poll result: status=%d body=%.512s err=%v", recorder.Code, recorder.Body.Bytes(), err)
		}
		if value.Status == "completed" && value.Result["id"] == "original-task" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("receipt still pending with command backlog on socket: status=%s result=%v", value.Status, value.Result)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for index := 2; index <= total; index++ {
		readCommand(index)
	}

	create := httptest.NewRequest(http.MethodPost, "/v1/instances/"+instanceID+"/commands", strings.NewReader(`{"type":"task.create","projectId":"project-1","payload":{"description":"New command"}}`))
	create.Header.Set("Authorization", "Bearer user-token")
	create.Header.Set("Idempotency-Key", "new-command")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, create)
	var accepted struct {
		CommandID string `json:"commandId"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &accepted); err != nil || recorder.Code != http.StatusAccepted || accepted.CommandID == "" {
		t.Fatalf("create command: status=%d body=%s err=%v", recorder.Code, recorder.Body.String(), err)
	}
	var direct commandDelivery
	if err := conn.ReadJSON(&direct); err != nil {
		t.Fatalf("read new command: %v", err)
	}
	if direct.CommandID != accepted.CommandID || direct.IdempotencyKey != "new-command" || direct.Type != "task.create" || direct.ProjectID != "project-1" || string(direct.Payload) != `{"description":"New command"}` {
		t.Fatalf("new command envelope: %+v payload=%.256s", direct, direct.Payload)
	}
}
