package cloud

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func postBindingChange(ctx context.Context, handler http.Handler, instanceID, agentToken, path string) *httptest.ResponseRecorder {
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, path, nil)
	request.Header.Set("X-Milevia-Agent-Token", agentToken)
	request.Header.Set("X-Milevia-Instance-ID", instanceID)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func postInstanceRevocation(ctx context.Context, handler http.Handler, instanceID, token, scope string) *httptest.ResponseRecorder {
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/instances/"+instanceID+"/revoke",
		strings.NewReader(fmt.Sprintf(`{"scope":%q}`, scope)))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func queueBindingChanges(t *testing.T, server *Server, instanceID string, changes ...func(context.Context) *httptest.ResponseRecorder) []*httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	guard, err := server.beginBindingChange(ctx, instanceID)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Rollback(ctx)
	guardPID := int32(guard.Conn().PgConn().PID())
	results := make([]chan *httptest.ResponseRecorder, len(changes))
	for index, change := range changes {
		result := make(chan *httptest.ResponseRecorder, 1)
		results[index] = result
		go func() { result <- change(ctx) }()

		// The binding handlers reach the lock only after entry authentication.
		// Observe the queue so both requests definitely passed that check.
		for {
			var waiting int
			err := server.db.QueryRow(ctx, `select count(*) from pg_locks
				where locktype='advisory' and not granted and $1=any(pg_blocking_pids(pid))`, guardPID).Scan(&waiting)
			if err != nil {
				t.Fatalf("observe the binding lock queue: %v", err)
			}
			if waiting == index+1 {
				break
			}
			select {
			case response := <-result:
				t.Fatalf("request completed before entering the lock queue: %d %s", response.Code, response.Body.String())
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(15 * time.Millisecond):
			}
		}
	}
	if err := guard.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	responses := make([]*httptest.ResponseRecorder, len(results))
	for index, result := range results {
		select {
		case responses[index] = <-result:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	return responses
}

func TestQueuedMobileRevocationRejectsReplacedTokenEndToEnd(t *testing.T) {
	for _, scope := range []string{"mobile", "agent"} {
		t.Run(scope, func(t *testing.T) {
			server, handler := openTestServer(t)
			instanceID, agentToken := registerTestInstance(t, handler)
			t.Cleanup(func() {
				_, _ = server.db.Exec(context.Background(), `delete from pairing_sessions where instance_id=$1`, instanceID)
				_, _ = server.db.Exec(context.Background(), `delete from cloud_instances where instance_id=$1`, instanceID)
			})
			oldPairing, oldCode := createTestPairing(t, handler, instanceID, agentToken)
			oldToken := claimTestPairing(t, handler, oldPairing, oldCode)
			confirmTestPairing(t, handler, instanceID, agentToken, oldPairing)
			newPairing, newCode := createTestPairing(t, handler, instanceID, agentToken)
			newToken := claimTestPairing(t, handler, newPairing, newCode)

			responses := queueBindingChanges(t, server, instanceID,
				func(ctx context.Context) *httptest.ResponseRecorder {
					return postBindingChange(ctx, handler, instanceID, agentToken, "/v1/agent/pairings/"+newPairing+"/confirm")
				},
				func(ctx context.Context) *httptest.ResponseRecorder {
					return postInstanceRevocation(ctx, handler, instanceID, oldToken, scope)
				})
			if confirm := responses[0]; confirm.Code != http.StatusOK {
				t.Fatalf("replacement confirmation = %d %s", confirm.Code, confirm.Body.String())
			}
			if revoke := responses[1]; revoke.Code != http.StatusUnauthorized {
				t.Errorf("queued old-token revocation = %d %s, want 401", revoke.Code, revoke.Body.String())
			}
			if status := getInstancesStatus(t, handler, newToken); status != http.StatusOK {
				t.Errorf("new phone status = %d, want 200", status)
			}
			if bindings := getAgentBindings(t, handler, instanceID, agentToken); len(bindings) != 1 {
				t.Errorf("desktop sees %d active bindings, want 1", len(bindings))
			}
		})
	}
}

func TestQueuedAgentBindingChangesRejectRetiredCredentialEndToEnd(t *testing.T) {
	for _, path := range []string{"confirm", "unbind"} {
		t.Run(path, func(t *testing.T) {
			server, handler := openTestServer(t)
			instanceID, agentToken := registerTestInstance(t, handler)
			t.Cleanup(func() {
				_, _ = server.db.Exec(context.Background(), `delete from pairing_sessions where instance_id=$1`, instanceID)
				_, _ = server.db.Exec(context.Background(), `delete from cloud_instances where instance_id=$1`, instanceID)
			})
			endpoint := "/v1/agent/bindings/revoke"
			if path == "confirm" {
				pairingID, code := createTestPairing(t, handler, instanceID, agentToken)
				claimTestPairing(t, handler, pairingID, code)
				endpoint = "/v1/agent/pairings/" + pairingID + "/confirm"
			}
			responses := queueBindingChanges(t, server, instanceID,
				func(ctx context.Context) *httptest.ResponseRecorder {
					return postInstanceRevocation(ctx, handler, instanceID, "user-token", "agent")
				},
				func(ctx context.Context) *httptest.ResponseRecorder {
					return postBindingChange(ctx, handler, instanceID, agentToken, endpoint)
				})
			if retired := responses[0]; retired.Code != http.StatusOK {
				t.Fatalf("agent retirement = %d %s", retired.Code, retired.Body.String())
			}
			if change := responses[1]; change.Code != http.StatusUnauthorized {
				t.Fatalf("queued agent binding change = %d %s, want 401", change.Code, change.Body.String())
			}
		})
	}
}

func TestConfirmPairingRejectsRevokedClaimEndToEnd(t *testing.T) {
	server, handler := openTestServer(t)
	instanceID, agentToken := registerTestInstance(t, handler)
	t.Cleanup(func() {
		_, _ = server.db.Exec(context.Background(), `delete from pairing_sessions where instance_id=$1`, instanceID)
		_, _ = server.db.Exec(context.Background(), `delete from cloud_instances where instance_id=$1`, instanceID)
	})

	stalePairing, code := createTestPairing(t, handler, instanceID, agentToken)
	staleToken := claimTestPairing(t, handler, stalePairing, code)
	agentPost := func(path string) int {
		return postBindingChange(t.Context(), handler, instanceID, agentToken, path).Code
	}
	if status := agentPost("/v1/agent/bindings/revoke"); status != http.StatusOK {
		t.Fatalf("desktop unbind status = %d, want 200", status)
	}

	// A delayed confirmation for the old claim must leave a fresh phone bound.
	freshPairing, code := createTestPairing(t, handler, instanceID, agentToken)
	freshToken := claimTestPairing(t, handler, freshPairing, code)
	confirmTestPairing(t, handler, instanceID, agentToken, freshPairing)
	if status := agentPost("/v1/agent/pairings/" + stalePairing + "/confirm"); status != http.StatusConflict {
		t.Errorf("stale confirmation status = %d, want 409", status)
	}
	if status := getInstancesStatus(t, handler, staleToken); status != http.StatusUnauthorized {
		t.Errorf("revoked token status = %d, want 401", status)
	}
	if status := getInstancesStatus(t, handler, freshToken); status != http.StatusOK {
		t.Errorf("current phone status = %d, want 200", status)
	}
	expectCancelled := func() {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/pairings/"+stalePairing+"/status", nil))
		var state struct{ Status string }
		if err := json.Unmarshal(response.Body.Bytes(), &state); err != nil || response.Code != http.StatusOK || state.Status != "cancelled" {
			t.Fatalf("stale pairing status endpoint = %d %s, want cancelled", response.Code, response.Body.String())
		}
	}
	expectCancelled()

	// Older servers revoked the token without updating the pairing session.
	if _, err := server.db.Exec(t.Context(), `update pairing_sessions set status='claimed' where pairing_id=$1`, stalePairing); err != nil {
		t.Fatal(err)
	}
	if status := agentPost("/v1/agent/pairings/" + stalePairing + "/confirm"); status != http.StatusConflict {
		t.Fatalf("legacy stale confirmation status = %d, want 409", status)
	}
	expectCancelled()
	if status := getInstancesStatus(t, handler, freshToken); status != http.StatusOK {
		t.Errorf("current phone status after legacy confirmation = %d, want 200", status)
	}
}

func TestConcurrentPairingConfirmationsSerializeEndToEnd(t *testing.T) {
	server, handler := openTestServer(t)
	instanceID, agentToken := registerTestInstance(t, handler)
	t.Cleanup(func() {
		_, _ = server.db.Exec(context.Background(), `delete from pairing_sessions where instance_id=$1`, instanceID)
		_, _ = server.db.Exec(context.Background(), `delete from cloud_instances where instance_id=$1`, instanceID)
	})
	var confirmations []func(context.Context) *httptest.ResponseRecorder
	for range 2 {
		pairing, code := createTestPairing(t, handler, instanceID, agentToken)
		claimTestPairing(t, handler, pairing, code)
		confirmations = append(confirmations, func(ctx context.Context) *httptest.ResponseRecorder {
			return postBindingChange(ctx, handler, instanceID, agentToken, "/v1/agent/pairings/"+pairing+"/confirm")
		})
	}
	statuses := map[int]int{}
	for _, response := range queueBindingChanges(t, server, instanceID, confirmations...) {
		statuses[response.Code]++
	}
	if statuses[http.StatusOK] != 1 || statuses[http.StatusConflict] != 1 {
		t.Fatalf("confirmation statuses = %v, want one 200 and one 409", statuses)
	}
	if bindings := getAgentBindings(t, handler, instanceID, agentToken); len(bindings) != 1 {
		t.Fatalf("bindings = %+v, want exactly one active phone", bindings)
	}
}

func TestMobileStreamStopsSendingFetchedBatchOnUnbind(t *testing.T) {
	server, handler := openTestServer(t)
	instanceID, agentToken := registerTestInstance(t, handler)
	t.Cleanup(func() {
		_, _ = server.db.Exec(context.Background(), `delete from pairing_sessions where instance_id=$1`, instanceID)
		_, _ = server.db.Exec(context.Background(), `delete from cloud_instances where instance_id=$1`, instanceID)
	})
	pairingID, code := createTestPairing(t, handler, instanceID, agentToken)
	accessToken := claimTestPairing(t, handler, pairingID, code)
	confirmTestPairing(t, handler, instanceID, agentToken, pairingID)
	insertStreamTestEvents(t, server, instanceID, 1, 4)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/stream?instanceId="+instanceID+"&after=0", nil)
	request.Header.Set("Authorization", "Bearer "+accessToken)
	response := &pausedMobileStreamResponse{
		ResponseRecorder: httptest.NewRecorder(),
		firstEvent:       make(chan struct{}),
		resume:           make(chan struct{}, 1),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(response, request)
	}()
	defer func() {
		cancel()
		close(response.resume)
		<-done
	}()
	select {
	case <-response.firstEvent:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	unbind := postBindingChange(ctx, handler, instanceID, agentToken, "/v1/agent/bindings/revoke")
	if unbind.Code != http.StatusOK {
		t.Fatalf("desktop unbind = %d %s", unbind.Code, unbind.Body.String())
	}
	insertStreamTestEvents(t, server, instanceID, 5, 5)
	response.resume <- struct{}{}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stream := bufio.NewReader(response.Body)
	if event, err := readMobileStreamEvent(stream); err != nil || event.AgentSequence != 1 {
		t.Fatalf("first event sequence = %d, err = %v", event.AgentSequence, err)
	}
	if event, err := readMobileStreamEvent(stream); err != io.EOF {
		t.Fatalf("received sequence %d after unbind, err = %v, want EOF", event.AgentSequence, err)
	}
}

type pausedMobileStreamResponse struct {
	*httptest.ResponseRecorder
	firstEvent chan struct{}
	resume     chan struct{}
	paused     bool
}

func (w *pausedMobileStreamResponse) Flush() {
	w.ResponseRecorder.Flush()
	if !w.paused && strings.Contains(w.Body.String(), "data: ") {
		w.paused = true
		close(w.firstEvent)
		<-w.resume
	}
}

func TestMobileStreamExitsOnWriteTimeout(t *testing.T) {
	server, handler := openTestServer(t)
	instanceID, _ := registerTestInstance(t, handler)
	t.Cleanup(func() {
		_, _ = server.db.Exec(context.Background(), `delete from cloud_instances where instance_id=$1`, instanceID)
	})
	insertStreamTestEvents(t, server, instanceID, 1, 1)
	writer, peer := net.Pipe()
	response := &stalledMobileStreamResponse{
		ResponseRecorder: httptest.NewRecorder(),
		conn:             writer,
	}
	ctx, cancel := context.WithCancel(t.Context())
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/stream?instanceId="+instanceID+"&after=0", nil)
	request.Header.Set("Authorization", "Bearer user-token")
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(response, request)
	}()
	defer func() {
		cancel()
		_ = peer.Close()
		_ = writer.Close()
		<-done
	}()
	select {
	case <-done:
		if err, ok := response.flushErr.(net.Error); !ok || !err.Timeout() {
			t.Fatalf("event flush error = %v, want a write timeout", response.flushErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SSE handler did not exit after its event write stalled")
	}
}

type stalledMobileStreamResponse struct {
	*httptest.ResponseRecorder
	conn     net.Conn
	flushErr error
}

func (w *stalledMobileStreamResponse) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		deadline = time.Now().Add(50 * time.Millisecond)
	}
	return w.conn.SetWriteDeadline(deadline)
}

func (w *stalledMobileStreamResponse) Flush() {
	_ = w.FlushError()
}

func (w *stalledMobileStreamResponse) FlushError() error {
	w.ResponseRecorder.Flush()
	if strings.Contains(w.Body.String(), "data: ") {
		// The peer never reads. This write can return only after a deadline or close.
		_, w.flushErr = w.conn.Write([]byte("event"))
	}
	return w.flushErr
}

func TestMobileStreamStopsAfterBindingRevocationEndToEnd(t *testing.T) {
	for _, test := range []struct {
		name     string
		replace  bool
		pollOnly bool
	}{
		{name: "desktop_unbind"},
		{name: "desktop_replace", replace: true},
		{name: "desktop_unbind_without_notifications", pollOnly: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, handler := openTestServer(t)
			instanceID, agentToken := registerTestInstance(t, handler)
			t.Cleanup(func() {
				_, _ = server.db.Exec(context.Background(), `delete from pairing_sessions where instance_id=$1`, instanceID)
				_, _ = server.db.Exec(context.Background(), `delete from cloud_instances where instance_id=$1`, instanceID)
			})
			bindPhone := func() string {
				t.Helper()
				pairingID, code := createTestPairing(t, handler, instanceID, agentToken)
				token := claimTestPairing(t, handler, pairingID, code)
				confirmTestPairing(t, handler, instanceID, agentToken, pairingID)
				return token
			}
			oldToken := bindPhone()

			relay := httptest.NewServer(handler)
			t.Cleanup(relay.Close)
			streamRelay := relay
			if test.pollOnly {
				// This server shares the database but has no PostgreSQL listener.
				pollingServer := &Server{db: server.db, config: server.config, events: newEventBroker()}
				streamRelay = httptest.NewServer(pollingServer.Handler())
				t.Cleanup(streamRelay.Close)
			}
			client := streamRelay.Client()
			client.Timeout = 8 * time.Second
			agentHeaders := http.Header{
				"X-Milevia-Agent-Token": {agentToken},
			}
			desktop, _, err := websocket.DefaultDialer.DialContext(t.Context(),
				"ws"+strings.TrimPrefix(relay.URL, "http")+"/v1/agent/connect?instanceId="+instanceID, agentHeaders)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = desktop.Close() })
			if err := desktop.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}
			sendUpdate := func(sequence int64, kind string) {
				t.Helper()
				event := eventEnvelope{
					EventID:       fmt.Sprintf("%s-%d", instanceID, sequence),
					AgentSequence: sequence,
					Type:          kind,
					Payload:       json.RawMessage(`{"projectId":"test-project","status":"updated"}`),
					CreatedAt:     time.Now(),
				}
				if err := desktop.WriteJSON(event); err != nil {
					t.Fatal(err)
				}
				var response struct {
					Kind    string `json:"kind"`
					EventID string `json:"eventId"`
				}
				if err := desktop.ReadJSON(&response); err != nil {
					t.Fatal(err)
				}
				if response.Kind != "event.ack" || response.EventID != event.EventID {
					t.Fatalf("desktop event acknowledgement = %+v", response)
				}
			}
			openStream := func(token string, after int64, wantStatus int) *bufio.Reader {
				t.Helper()
				request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
					fmt.Sprintf("%s/v1/stream?instanceId=%s&after=%d", streamRelay.URL, instanceID, after), nil)
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer "+token)
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = response.Body.Close() })
				if response.StatusCode != wantStatus {
					t.Fatalf("stream status = %d, want %d", response.StatusCode, wantStatus)
				}
				return bufio.NewReader(response.Body)
			}
			expectUpdate := func(stream *bufio.Reader, sequence int64) {
				t.Helper()
				event, err := readMobileStreamEvent(stream)
				if err != nil || event.AgentSequence != sequence {
					t.Fatalf("stream event sequence = %d, err = %v, want %d", event.AgentSequence, err, sequence)
				}
			}
			expectClosed := func(stream *bufio.Reader) {
				t.Helper()
				if event, err := readMobileStreamEvent(stream); err != io.EOF {
					t.Fatalf("revoked stream received sequence %d, err = %v, want EOF", event.AgentSequence, err)
				}
			}

			oldStream := openStream(oldToken, 0, http.StatusOK)
			operatorStream := openStream("user-token", 0, http.StatusOK)
			sendUpdate(1, "assistant.message")
			expectUpdate(oldStream, 1)
			expectUpdate(operatorStream, 1)

			var newToken string
			if test.replace {
				newToken = bindPhone()
			} else {
				request := httptest.NewRequest(http.MethodPost, "/v1/agent/bindings/revoke", nil)
				request.Header.Set("X-Milevia-Agent-Token", agentToken)
				request.Header.Set("X-Milevia-Instance-ID", instanceID)
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, request)
				if recorder.Code != http.StatusOK {
					t.Fatalf("desktop unbind status = %d: %s", recorder.Code, recorder.Body.String())
				}
				// An idle subscription must close even if no new events are stored.
				expectClosed(oldStream)
			}
			sendUpdate(2, "task.run_succeeded")
			if test.replace {
				expectClosed(oldStream)
			} else {
				newToken = bindPhone()
			}

			openStream(oldToken, 1, http.StatusUnauthorized)
			expectUpdate(operatorStream, 2)
			newStream := openStream(newToken, 0, http.StatusOK)
			expectUpdate(newStream, 1)
			expectUpdate(newStream, 2)
			sendUpdate(3, "assistant.message")
			expectUpdate(newStream, 3)
		})
	}
}

func readMobileStreamEvent(stream *bufio.Reader) (eventEnvelope, error) {
	var event eventEnvelope
	for {
		line, err := stream.ReadString('\n')
		if err != nil {
			return event, err
		}
		if payload, ok := strings.CutPrefix(line, "data: "); ok {
			err := json.Unmarshal([]byte(payload), &event)
			return event, err
		}
	}
}
