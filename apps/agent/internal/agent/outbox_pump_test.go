package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// newOutboxPumpAgent wires an Agent to a fake local control server that always
// answers /api/remote/outbox with the same batch.
//
// That is what the real server does between forwarding an event and the cloud
// acknowledging it: rows are only deleted by /api/remote/outbox/ack, so while
// the acknowledgement is in flight the outbox keeps handing back the same rows,
// and the long poll returns them at once instead of holding the request.
func newOutboxPumpAgent(t *testing.T, batch []outboxItem, requests *int32) *Agent {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(requests, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(batch)
	}))
	t.Cleanup(server.Close)
	return &Agent{config: Config{LocalURL: server.URL}, client: &http.Client{Timeout: 5 * time.Second}}
}

// A batch that is still awaiting the cloud's acknowledgement must not be
// re-read and re-sent in a tight loop. Before the long poll, a fixed 200ms
// ticker bounded this; with the request held open, the only thing standing
// between an unacknowledged row and a hot loop is the pacing in syncOutbox.
func TestOutboxPumpPacesWhileBatchAwaitsAck(t *testing.T) {
	var requests int32
	batch := []outboxItem{{
		EventID:       "event-1",
		AgentSequence: 1,
		Type:          "assistant.message",
		Payload:       json.RawMessage(`{"content":"hi"}`),
		CreatedAt:     time.Now().UTC(),
	}}
	agent := newOutboxPumpAgent(t, batch, &requests)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writeCh := make(chan any, 64)
	// Drain like the connection writer does; otherwise a full channel would
	// throttle the loop and hide the problem.
	go func() {
		for range writeCh {
		}
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.runOutboxPump(ctx, writeCh)
	}()

	const window = 400 * time.Millisecond
	time.Sleep(window)
	cancel()
	<-done

	// One read per ack grace period is the intent; a tight loop would issue
	// thousands of reads in this window.
	if got := atomic.LoadInt32(&requests); got > 12 {
		t.Fatalf("the pump issued %d local reads in %s while a batch awaited its ack; it is spinning", got, window)
	}
	if atomic.LoadInt32(&requests) == 0 {
		t.Fatal("the pump never read the outbox")
	}
}

// An idle long poll must not spin either: a server that answers empty instantly
// (one too old to know the wait parameter) has to be paced.
func TestOutboxPumpPacesOnInstantEmptyReads(t *testing.T) {
	var requests int32
	agent := newOutboxPumpAgent(t, []outboxItem{}, &requests)

	ctx, cancel := context.WithCancel(context.Background())
	writeCh := make(chan any, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.runOutboxPump(ctx, writeCh)
	}()

	const window = 400 * time.Millisecond
	time.Sleep(window)
	cancel()
	<-done

	if got := atomic.LoadInt32(&requests); got > 12 {
		t.Fatalf("the pump issued %d local reads in %s against an instantly-responding server; it is spinning", got, window)
	}
	if atomic.LoadInt32(&requests) == 0 {
		t.Fatal("the pump never read the outbox")
	}
}

// Forwarding must still happen, and stop promptly when the connection goes
// away.
func TestOutboxPumpForwardsAndStopsOnCancel(t *testing.T) {
	var requests int32
	batch := []outboxItem{{
		EventID:       "event-1",
		AgentSequence: 1,
		Type:          "assistant.message",
		Payload:       json.RawMessage(`{"content":"hi"}`),
		CreatedAt:     time.Now().UTC(),
	}}
	agent := newOutboxPumpAgent(t, batch, &requests)

	ctx, cancel := context.WithCancel(context.Background())
	writeCh := make(chan any, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.runOutboxPump(ctx, writeCh)
	}()

	select {
	case message := <-writeCh:
		envelope, ok := message.(map[string]any)
		if !ok {
			t.Fatalf("forwarded %T, want the relay envelope", message)
		}
		if envelope["eventId"] != "event-1" {
			t.Fatalf("forwarded %v, want event-1", envelope["eventId"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the pump never forwarded the queued event")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the pump did not stop after the connection was cancelled")
	}
}

// 正常回执在 outboxAckHold 窗口内落地时，同一批事件只应上传一次。老实现读回同一批
// 就立刻重发，一次普通收发也会把每条事件传两遍（云端还得再做一次冲突检查）。
func TestOutboxPumpDoesNotResendWhileTheAckIsInFlight(t *testing.T) {
	batch := []outboxItem{{
		EventID:       "event-1",
		AgentSequence: 1,
		Type:          "assistant.message",
		Payload:       json.RawMessage(`{"content":"hi"}`),
		CreatedAt:     time.Now().UTC(),
	}}
	// 模拟本地服务：回执落地（行被删除）之前，同一批行会原样返回。
	var acked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if acked.Load() {
			_ = json.NewEncoder(w).Encode([]outboxItem{})
			return
		}
		_ = json.NewEncoder(w).Encode(batch)
	}))
	t.Cleanup(server.Close)
	agent := &Agent{config: Config{LocalURL: server.URL}, client: &http.Client{Timeout: 5 * time.Second}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writeCh := make(chan any, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.runOutboxPump(ctx, writeCh)
	}()

	// 先等到第一次上传，再把回执标成已落地：这样即使 CI 很慢，也不会在首读之前
	// 就把行删掉，导致"根本没上传过"的假失败。
	sends := 0
	select {
	case <-writeCh:
		sends++
	case <-time.After(3 * time.Second):
		cancel()
		<-done
		t.Fatal("the pump never forwarded the queued event")
	}
	acked.Store(true)

	// 窗口过后泵会再读一次；行已被确认，不应再上传。
	select {
	case <-writeCh:
		sends++
	case <-time.After(800 * time.Millisecond):
	}
	cancel()
	<-done

	if sends != 1 {
		t.Fatalf("the pump uploaded the same queued event %d times while its ack was in flight, want 1", sends)
	}
}

// 回执真的丢了（云端一直不确认）时，等待窗口结束后必须补发：减少重复不能以牺牲
// 可靠性为代价。
func TestOutboxPumpResendsWhenTheAckIsLost(t *testing.T) {
	var requests int32
	batch := []outboxItem{{
		EventID:       "event-1",
		AgentSequence: 1,
		Type:          "assistant.message",
		Payload:       json.RawMessage(`{"content":"hi"}`),
		CreatedAt:     time.Now().UTC(),
	}}
	agent := newOutboxPumpAgent(t, batch, &requests)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writeCh := make(chan any, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.runOutboxPump(ctx, writeCh)
	}()

	var sentAt []time.Time
	timeout := time.After(3 * time.Second)
	for len(sentAt) < 2 {
		select {
		case <-writeCh:
			sentAt = append(sentAt, time.Now())
		case <-timeout:
			cancel()
			<-done
			t.Fatalf("the pump uploaded the unacknowledged event only %d times in 3s, want a retry", len(sentAt))
		}
	}
	cancel()
	<-done

	// 第一次重发必须等过回执窗口，不能像老实现那样读回来就立刻再发一遍。
	if gap := sentAt[1].Sub(sentAt[0]); gap < outboxAckHold-100*time.Millisecond {
		t.Fatalf("the pump resent the unacknowledged event after %s, want at least %s", gap, outboxAckHold)
	}
}

// collectSentEventIDs 收集一段时间内泵转发出去的事件 id，按 id 计数。
func collectSentEventIDs(t *testing.T, writeCh <-chan any, window time.Duration) map[string]int {
	t.Helper()
	counts := make(map[string]int)
	deadline := time.After(window)
	for {
		select {
		case message := <-writeCh:
			envelope, ok := message.(map[string]any)
			if !ok {
				t.Fatalf("forwarded %T, want the relay envelope", message)
			}
			eventID, _ := envelope["eventId"].(string)
			counts[eventID]++
		case <-deadline:
			return counts
		}
	}
}

// 批次里加入新事件时，只发送新事件；刚发过、仍在等回执的旧事件不能因为整批签名
// 变了就跟着重传。
func TestOutboxPumpOnlySendsNewEventsWhenTheBatchGrows(t *testing.T) {
	eventA := outboxItem{EventID: "event-a", AgentSequence: 1, Type: "assistant.message", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
	eventB := outboxItem{EventID: "event-b", AgentSequence: 2, Type: "assistant.message", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case n == 1:
			_ = json.NewEncoder(w).Encode([]outboxItem{eventA})
		case n == 2:
			// ack 还没到，但期间又来了一条新事件。
			_ = json.NewEncoder(w).Encode([]outboxItem{eventA, eventB})
		default:
			_ = json.NewEncoder(w).Encode([]outboxItem{})
		}
	}))
	t.Cleanup(server.Close)
	agent := &Agent{config: Config{LocalURL: server.URL}, client: &http.Client{Timeout: 5 * time.Second}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writeCh := make(chan any, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.runOutboxPump(ctx, writeCh)
	}()

	counts := collectSentEventIDs(t, writeCh, 1000*time.Millisecond)
	cancel()
	<-done

	if counts["event-a"] != 1 {
		t.Fatalf("event-a was uploaded %d times after a new event joined the batch, want 1", counts["event-a"])
	}
	if counts["event-b"] != 1 {
		t.Fatalf("event-b was uploaded %d times, want 1", counts["event-b"])
	}
}

// 部分确认后只补发仍未确认的行；刚发过、还在等待窗口内的行不能重传。
func TestOutboxPumpDoesNotResendTheUnackedRemainderOnPartialAck(t *testing.T) {
	eventA := outboxItem{EventID: "event-a", AgentSequence: 1, Type: "assistant.message", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
	eventB := outboxItem{EventID: "event-b", AgentSequence: 2, Type: "assistant.message", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
	eventC := outboxItem{EventID: "event-c", AgentSequence: 3, Type: "assistant.message", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case n == 1:
			_ = json.NewEncoder(w).Encode([]outboxItem{eventA, eventB})
		case n == 2:
			// event-a 已确认，event-b 的回执还没到，同时又来了 event-c。
			_ = json.NewEncoder(w).Encode([]outboxItem{eventB, eventC})
		default:
			_ = json.NewEncoder(w).Encode([]outboxItem{})
		}
	}))
	t.Cleanup(server.Close)
	agent := &Agent{config: Config{LocalURL: server.URL}, client: &http.Client{Timeout: 5 * time.Second}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writeCh := make(chan any, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.runOutboxPump(ctx, writeCh)
	}()

	counts := collectSentEventIDs(t, writeCh, 1000*time.Millisecond)
	cancel()
	<-done

	for _, eventID := range []string{"event-a", "event-b", "event-c"} {
		if counts[eventID] != 1 {
			t.Fatalf("%s was uploaded %d times on a partial ack, want 1", eventID, counts[eventID])
		}
	}
}
