package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
)

func insertRetentionCommand(t *testing.T, db *sql.DB, commandID, idempotencyKey, status, payload string, updatedAt, expiresAt time.Time) {
	t.Helper()
	// updated_at 始终是服务端自己写的 UTC；expires_at 故意不强制 UTC —— 旧版本按云端
	// 传来的时区原样入库，用例要能复现那种行。
	if _, err := db.Exec(`insert into processed_remote_commands(command_id,idempotency_key,type,status,result,received_at,updated_at,expires_at,request_payload,request_hash) values(?,?,?,?,?,?,?,?,?,?)`,
		commandID, idempotencyKey, "task.dispatch", status, "{}", updatedAt.UTC(), updatedAt.UTC(), expiresAt, payload, "hash-"+commandID); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteCommandRetentionScrubsTerminalPayloadsOnly(t *testing.T) {
	db := newRemoteTestDB(t)
	defer db.Close()
	s := &Server{db: db}
	if err := s.migrateRemoteControl(context.Background()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	expired := now.Add(-time.Minute)
	terminal := []string{"completed", "failed", "expired", "cancelled", "indeterminate"}
	for _, status := range terminal {
		insertRetentionCommand(t, db, "old-"+status, "idem-old-"+status, status, `{"text":"`+strings.Repeat("x", 4096)+`"}`, now.Add(-2*time.Hour), expired)
	}
	insertRetentionCommand(t, db, "recent-completed", "idem-recent-completed", "completed", `{"text":"recent"}`, now.Add(-10*time.Minute), expired)
	// 非终态行是执行队列与幂等窗口本身，正文必须原样保留。
	insertRetentionCommand(t, db, "old-queued", "idem-old-queued", "queued", `{"text":"still waiting"}`, now.Add(-10*24*time.Hour), expired)
	insertRetentionCommand(t, db, "old-received", "idem-old-received", "received", `{"text":"in flight"}`, now.Add(-10*24*time.Hour), now.Add(time.Minute))
	insertRetentionCommand(t, db, "old-executing", "idem-old-executing", "executing", `{"text":"in flight"}`, now.Add(-10*24*time.Hour), now.Add(time.Minute))

	scrubbed, removed, err := s.pruneRemoteCommandsWithLimits(context.Background(), now, time.Hour, 7*24*time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	if scrubbed != int64(len(terminal)) || removed != 0 {
		t.Fatalf("scrubbed=%d removed=%d", scrubbed, removed)
	}
	for _, status := range terminal {
		var payload string
		if err := db.QueryRow(`select request_payload from processed_remote_commands where command_id=?`, "old-"+status).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		if payload != "{}" {
			t.Fatalf("terminal %s payload=%q", status, payload)
		}
	}
	for commandID, want := range map[string]string{
		"recent-completed": `{"text":"recent"}`,
		"old-queued":       `{"text":"still waiting"}`,
		"old-received":     `{"text":"in flight"}`,
		"old-executing":    `{"text":"in flight"}`,
	} {
		var payload string
		if err := db.QueryRow(`select request_payload from processed_remote_commands where command_id=?`, commandID).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		if payload != want {
			t.Fatalf("%s payload=%q want %q", commandID, payload, want)
		}
	}
}

func TestRemoteCommandRetentionDeletesOnlyPastWindowTerminalRows(t *testing.T) {
	db := newRemoteTestDB(t)
	defer db.Close()
	s := &Server{db: db}
	if err := s.migrateRemoteControl(context.Background()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	expired := now.Add(-time.Minute)
	insertRetentionCommand(t, db, "old-completed", "idem-old-completed", "completed", `{"text":"gone"}`, now.Add(-8*24*time.Hour), expired)
	insertRetentionCommand(t, db, "recent-completed", "idem-recent-completed", "completed", `{"text":"kept"}`, now.Add(-2*time.Hour), expired)
	// 非终态行不受保留期影响：它是执行队列与幂等窗口本身。
	insertRetentionCommand(t, db, "old-queued", "idem-old-queued", "queued", `{"text":"still waiting"}`, now.Add(-30*24*time.Hour), now.Add(time.Minute))

	_, removed, err := s.pruneRemoteCommandsWithLimits(context.Background(), now, time.Hour, 7*24*time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed=%d", removed)
	}
	for commandID, want := range map[string]bool{"old-completed": false, "recent-completed": true, "old-queued": true} {
		var count int
		if err := db.QueryRow(`select count(*) from processed_remote_commands where command_id=?`, commandID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if (count == 1) != want {
			t.Fatalf("%s exists=%v want %v", commandID, count == 1, want)
		}
	}
}

func TestRemoteCommandRetentionCapsTerminalRows(t *testing.T) {
	db := newRemoteTestDB(t)
	defer db.Close()
	s := &Server{db: db}
	if err := s.migrateRemoteControl(context.Background()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	replayCutoff := now.Add(-remoteCommandReplayGrace)
	expired := replayCutoff.Add(-time.Minute)
	for index := 0; index < 5; index++ {
		insertRetentionCommand(t, db, "cmd-"+string(rune('a'+index)), "idem-"+string(rune('a'+index)), "completed", `{"text":"cap"}`, replayCutoff.Add(-time.Duration(index+1)*time.Minute), expired)
	}

	_, removed, err := s.pruneRemoteCommandsWithLimits(context.Background(), now, time.Hour, 7*24*time.Hour, 2)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 3 {
		t.Fatalf("removed=%d", removed)
	}
	rows, err := db.Query(`select command_id from processed_remote_commands order by updated_at desc`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var kept []string
	for rows.Next() {
		var commandID string
		if err := rows.Scan(&commandID); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, commandID)
	}
	if strings.Join(kept, ",") != "cmd-a,cmd-b" {
		t.Fatalf("kept=%v", kept)
	}
}

// 旧版 expires_at 会保留云端给的时区偏移。负偏移转成文本会排到更早，可能让恢复窗口提前结束。
func TestRemoteCommandRetentionComparesExpiresAtByInstant(t *testing.T) {
	db := newRemoteTestDB(t)
	defer db.Close()
	s := &Server{db: db}
	if err := s.migrateRemoteControl(context.Background()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	replayCutoff := now.Add(-remoteCommandReplayGrace)
	zone := time.FixedZone("cloud", -5*60*60)
	// 超出上限的三条回执，其投递截止时间离恢复窗口的边界还差 5 分钟。
	for index := 0; index < 5; index++ {
		expires := replayCutoff.Add(-time.Minute)
		if index >= 2 {
			expires = replayCutoff.Add(5 * time.Minute).In(zone)
		}
		insertRetentionCommand(t, db, fmt.Sprintf("cmd-%d", index), fmt.Sprintf("idem-%d", index), "completed", `{}`, replayCutoff.Add(-time.Duration(index+1)*time.Minute), expires)
	}
	// 钉住夹具：入库文本必须真的带负偏移，否则这条用例就只是重复了 UTC 的正常路径。
	var stored string
	if err := db.QueryRow(`select cast(expires_at as text) from processed_remote_commands where command_id='cmd-4'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(stored, "-05:00") {
		t.Fatalf("夹具没有复现非 UTC 偏移：expires_at=%q", stored)
	}
	_, removed, err := s.pruneRemoteCommandsWithLimits(context.Background(), now, time.Hour, 7*24*time.Hour, 2)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("removed=%d，负时区偏移导致可补传回执被提前清理", removed)
	}
}

// 分块路径：超过一块的行必须多轮处理，循环要能正常收敛（终止条件写反就是死循环）。
func TestRemoteCommandRetentionProcessesMultipleChunks(t *testing.T) {
	db := newRemoteTestDB(t)
	defer db.Close()
	s := &Server{db: db}
	if err := s.migrateRemoteControl(context.Background()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	expired := now.Add(-time.Minute)
	total := remoteCommandPruneChunk + 1
	// 第一轮：全部超过保留期，验证删除分块。
	for index := 0; index < total; index++ {
		insertRetentionCommand(t, db, fmt.Sprintf("old-%04d", index), fmt.Sprintf("idem-old-%04d", index), "completed", `{}`, now.Add(-8*24*time.Hour), expired)
	}
	scrubbed, removed, err := s.pruneRemoteCommandsWithLimits(context.Background(), now, time.Hour, 7*24*time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	if removed != int64(total) || scrubbed != 0 {
		t.Fatalf("removed=%d scrubbed=%d want removed=%d", removed, scrubbed, total)
	}
	// 第二轮：全部在保留期内但过了宽限期，验证清正文分块。
	for index := 0; index < total; index++ {
		insertRetentionCommand(t, db, fmt.Sprintf("keep-%04d", index), fmt.Sprintf("idem-keep-%04d", index), "completed", `{"text":"payload"}`, now.Add(-2*time.Hour), expired)
	}
	scrubbed, removed, err = s.pruneRemoteCommandsWithLimits(context.Background(), now, time.Hour, 7*24*time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	if scrubbed != int64(total) || removed != 0 {
		t.Fatalf("scrubbed=%d removed=%d want scrubbed=%d", scrubbed, removed, total)
	}
}

// 条数上限应保留可补传的回执，同时清理排在它们后面的旧回执。
func TestRemoteCommandRetentionKeepsRowsCloudCanStillRedeliver(t *testing.T) {
	db := newRemoteTestDB(t)
	defer db.Close()
	s := &Server{db: db}
	if err := s.migrateRemoteControl(context.Background()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	replayCutoff := now.Add(-remoteCommandReplayGrace)
	// 最前面超过一批的回执刚过投递期限。即使超出条数上限，仍须保留。
	const maxRows = 2
	recentCount := remoteCommandPruneChunk + maxRows
	for index := 0; index < recentCount; index++ {
		commandID := fmt.Sprintf("recent-%04d", index)
		insertRetentionCommand(t, db, commandID, commandID, "completed", `{}`, now.Add(-2*time.Minute), now.Add(-time.Minute))
	}
	insertRetentionCommand(t, db, "recent-completion", "recent-completion", "completed", `{}`, replayCutoff.Add(20*time.Second), replayCutoff.Add(-20*time.Second))
	insertRetentionCommand(t, db, "old-completion", "old-completion", "completed", `{}`, replayCutoff.Add(-time.Hour), replayCutoff.Add(-time.Minute))
	protected := recentCount + 1
	_, removed, err := s.pruneRemoteCommandsWithLimits(context.Background(), now, time.Hour, remoteCommandRetention, maxRows)
	if err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := db.QueryRow(`select count(*) from processed_remote_commands where command_id <> 'old-completion'`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if removed != 1 || kept != protected {
		t.Fatalf("removed=%d kept=%d, want 1 old row removed and %d recoverable rows kept", removed, kept, protected)
	}
	_, removed, err = s.pruneRemoteCommandsWithLimits(context.Background(), now.Add(remoteCommandReplayGrace), time.Hour, remoteCommandRetention, maxRows)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(protected - maxRows); removed != want {
		t.Fatalf("after replay window: removed=%d want %d", removed, want)
	}
}

func TestRemoteCommandRetentionKeepsResultAfterAnotherLostReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := newRemoteTestDB(t)
		defer db.Close()
		s := &Server{db: db}
		ctx := t.Context()
		if err := s.migrateRemoteControl(ctx); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		command := remoteCommand{
			CommandID: "replayed", IdempotencyKey: "replayed", Type: "task.create", ProjectID: "project",
			Payload: json.RawMessage(`{"description":"Create one task"}`), ExpiresAt: now.Add(-remoteCommandReplayGrace + time.Minute),
		}
		const result = `{"id":"original-task"}`
		completedAt := command.ExpiresAt.Add(-time.Minute)
		if _, err := db.Exec(`insert into processed_remote_commands(command_id,idempotency_key,type,status,result,received_at,updated_at,expires_at,request_payload,request_hash) values(?,?,?,'completed',?,?,?,?,?,?)`,
			command.CommandID, command.IdempotencyKey, command.Type, result, completedAt, completedAt, command.ExpiresAt, string(mustJSON(command)), remoteCommandHash(command)); err != nil {
			t.Fatal(err)
		}
		// 模拟装在用户机器上的旧台账，迁移后仍能补传已经保存的结果。
		if _, err := db.Exec(`alter table processed_remote_commands drop column last_replayed_at`); err != nil {
			t.Fatal(err)
		}
		if err := s.migrateRemoteControl(ctx); err != nil {
			t.Fatal(err)
		}
		insertRetentionCommand(t, db, "newer", "newer", "completed", `{}`, now, now.Add(time.Minute))
		if scrubbed, removed, err := s.pruneRemoteCommandsWithLimits(ctx, now, time.Hour, remoteCommandRetention, 1); err != nil || scrubbed != 1 || removed != 0 {
			t.Fatalf("before replay: scrubbed=%d removed=%d err=%v", scrubbed, removed, err)
		}
		response := httptest.NewRecorder()
		s.enqueueRemoteCommand(response, httptest.NewRequest(http.MethodPost, "/api/remote/commands", strings.NewReader(string(mustJSON(command)))))
		if response.Code != http.StatusAccepted {
			t.Fatalf("replay after deadline: status=%d body=%s", response.Code, response.Body.String())
		}

		// 丢弃这次终态回执。原恢复窗口已经结束，但云端刚收到过一次 received。
		time.Sleep(2 * time.Minute)
		if _, removed, err := s.pruneRemoteCommandsWithLimits(ctx, time.Now(), time.Hour, remoteCommandRetention, 1); err != nil || removed != 0 {
			t.Fatalf("after lost replay: removed=%d err=%v", removed, err)
		}
		if _, removed, err := s.pruneRemoteCommandsWithLimits(ctx, time.Now(), time.Hour, time.Hour, 0); err != nil || removed != 0 {
			t.Fatalf("age-based retention during replay window: removed=%d err=%v", removed, err)
		}
		response = httptest.NewRecorder()
		s.enqueueRemoteCommand(response, httptest.NewRequest(http.MethodPost, "/api/remote/commands", strings.NewReader(string(mustJSON(command)))))
		if response.Code != http.StatusAccepted {
			t.Fatalf("second replay: status=%d body=%s", response.Code, response.Body.String())
		}
		var status, savedResult string
		if err := db.QueryRow(`select status,result from processed_remote_commands where command_id=?`, command.CommandID).Scan(&status, &savedResult); err != nil || status != "completed" || savedResult != result {
			t.Fatalf("second replay: status=%q result=%s err=%v", status, savedResult, err)
		}
		time.Sleep(remoteCommandReplayGrace + time.Second)
		if _, removed, err := s.pruneRemoteCommandsWithLimits(ctx, time.Now(), time.Hour, remoteCommandRetention, 1); err != nil || removed != 1 {
			t.Fatalf("after replay window: removed=%d err=%v", removed, err)
		}
	})
}

// 新入库的 expires_at 必须统一成 UTC，避免再产生依赖时区偏移的文本。
func TestRemoteCommandEnqueueStoresExpiresAtUTC(t *testing.T) {
	db := newRemoteTestDB(t)
	defer db.Close()
	s := &Server{db: db}
	if err := s.migrateRemoteControl(context.Background()); err != nil {
		t.Fatal(err)
	}
	expiresAt := time.Now().UTC().Add(5 * time.Minute).In(time.FixedZone("cloud", -5*60*60)).Format(time.RFC3339)
	body := `{"type":"task.dispatch","taskId":"t1","idempotencyKey":"utc-expiry","payload":{},"expiresAt":"` + expiresAt + `"}`
	response := httptest.NewRecorder()
	s.enqueueRemoteCommand(response, httptest.NewRequest(http.MethodPost, "/api/remote/commands", strings.NewReader(body)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var accepted struct {
		CommandID string `json:"commandId"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &accepted); err != nil || accepted.CommandID == "" {
		t.Fatalf("decode response: %v %s", err, response.Body.String())
	}
	var stored string
	if err := db.QueryRow(`select cast(expires_at as text) from processed_remote_commands where command_id=?`, accepted.CommandID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(stored, "+00:00") {
		t.Fatalf("expires_at 没有归一为 UTC：%q", stored)
	}
}

// 清正文之后，保留期内的重复请求仍必须命中幂等，且状态查询照常可用。
func TestRemoteCommandRetentionKeepsIdempotencyAndStatusQuery(t *testing.T) {
	db := newRemoteTestDB(t)
	defer db.Close()
	s := &Server{db: db}
	if err := s.migrateRemoteControl(context.Background()); err != nil {
		t.Fatal(err)
	}
	body := `{"type":"task.dispatch","taskId":"t1","idempotencyKey":"retry-window","payload":{"text":"` + strings.Repeat("y", 2048) + `"}}`
	first := httptest.NewRecorder()
	s.enqueueRemoteCommand(first, httptest.NewRequest(http.MethodPost, "/api/remote/commands", strings.NewReader(body)))
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
	}
	var accepted struct {
		CommandID string `json:"commandId"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &accepted); err != nil || accepted.CommandID == "" {
		t.Fatalf("decode first response: %v %s", err, first.Body.String())
	}
	now := time.Now().UTC()
	if _, err := db.Exec(`update processed_remote_commands set status='completed',result='{"ok":true}',updated_at=? where command_id=?`, now.Add(-2*time.Hour), accepted.CommandID); err != nil {
		t.Fatal(err)
	}
	if scrubbed, _, err := s.pruneRemoteCommandsWithLimits(context.Background(), now, time.Hour, 7*24*time.Hour, 0); err != nil || scrubbed != 1 {
		t.Fatalf("scrubbed=%d err=%v", scrubbed, err)
	}
	// 只清正文：终态回执 result 必须还在，Agent 重启后云端重投时要靠它回传终态。
	var result string
	if err := db.QueryRow(`select result from processed_remote_commands where command_id=?`, accepted.CommandID).Scan(&result); err != nil {
		t.Fatal(err)
	}
	if result != `{"ok":true}` {
		t.Fatalf("result=%q，清正文不应动终态回执", result)
	}

	second := httptest.NewRecorder()
	s.enqueueRemoteCommand(second, httptest.NewRequest(http.MethodPost, "/api/remote/commands", strings.NewReader(body)))
	if second.Code != http.StatusAccepted {
		t.Fatalf("second status=%d body=%s", second.Code, second.Body.String())
	}
	var repeated struct {
		CommandID  string `json:"commandId"`
		Status     string `json:"status"`
		Idempotent bool   `json:"idempotent"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &repeated); err != nil {
		t.Fatal(err)
	}
	if !repeated.Idempotent || repeated.CommandID != accepted.CommandID || repeated.Status != "completed" {
		t.Fatalf("repeated=%+v accepted=%s", repeated, accepted.CommandID)
	}

	router := chi.NewRouter()
	router.Get("/api/remote/commands/{commandID}", s.getRemoteCommand)
	statusResponse := httptest.NewRecorder()
	router.ServeHTTP(statusResponse, httptest.NewRequest(http.MethodGet, "/api/remote/commands/"+accepted.CommandID, nil))
	if statusResponse.Code != http.StatusOK {
		t.Fatalf("status query=%d body=%s", statusResponse.Code, statusResponse.Body.String())
	}
	var queried struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(statusResponse.Body.Bytes(), &queried); err != nil || queried.Status != "completed" {
		t.Fatalf("status query decode: %v %s", err, statusResponse.Body.String())
	}
}
