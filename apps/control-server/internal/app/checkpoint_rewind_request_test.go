package app

import (
	"net/http"
	"testing"
	"time"
)

func TestRemoteCheckpointRewindReceiptSurvivesLostResponseAndDeduplicates(t *testing.T) {
	s := newTestServer(t)
	seedCheckpointRewindFailureTest(t, s, "", false)
	if _, err := s.db.Exec(`create table test_rewind_commits (counter integer);
		insert into test_rewind_commits values (0);
		create trigger count_test_rewinds after update of checkpoint_hidden_after on conversations
		begin update test_rewind_commits set counter=counter+1; end;`); err != nil {
		t.Fatal(err)
	}
	call := func(op, conversationID string, params map[string]any, want int) map[string]any {
		t.Helper()
		status, reply := relayConversation(t, s, map[string]any{
			"op": op, "projectId": "checkpoint-project", "conversationId": conversationID, "params": params,
		})
		if status != http.StatusOK || reply["status"] != float64(want) {
			t.Fatalf("%s HTTP status=%d want relay status=%d reply=%v", op, status, want, reply)
		}
		data, _ := reply["data"].(map[string]any)
		return data
	}
	const conversationID = "checkpoint-conversation"
	const start = "conversation.rewind.start"
	const status = "conversation.rewind.status"
	request := map[string]any{"requestId": "phone-rewind", "checkpointId": "failure-node", "mode": "conversation"}
	lookup := map[string]any{"requestId": "phone-rewind"}
	func() {
		// 阻塞执行阶段，受理和查询仍应立即返回。丢弃首次受理回包，像超时的手机一样只查回执。
		s.projectLifecycleMu.Lock()
		defer s.projectLifecycleMu.Unlock()
		call(start, conversationID, request, http.StatusAccepted)
		if got := call(status, conversationID, lookup, http.StatusOK); got["requestId"] != "phone-rewind" || got["status"] != float64(0) {
			t.Fatalf("pending receipt=%v", got)
		}
		if got := call(start, conversationID, request, http.StatusOK); got["status"] != float64(0) {
			t.Fatalf("duplicate start while pending=%v", got)
		}
		call(start, conversationID, map[string]any{"requestId": "phone-rewind", "checkpointId": "another-node", "mode": "conversation"}, http.StatusConflict)
		call(start, conversationID, map[string]any{"requestId": "double-tap", "checkpointId": "failure-node", "mode": "conversation"}, http.StatusConflict)
		call(status, "another-conversation", lookup, http.StatusNotFound)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := call(status, conversationID, lookup, http.StatusOK)
		if got["status"] == float64(http.StatusOK) {
			break
		}
		if got["status"] != float64(0) || time.Now().After(deadline) {
			t.Fatalf("rewind never reported success: %v", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := call(start, conversationID, request, http.StatusOK); got["status"] != float64(http.StatusOK) {
		t.Fatalf("duplicate start after completion=%v", got)
	}
	var count int
	if err := s.db.QueryRow(`select counter from test_rewind_commits`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("rewind was applied %d times, err=%v", count, err)
	}
	assertCheckpointFailureHistory(t, s, true)
}

func TestRemoteCheckpointRewindMarksUnfinishedReceipt(t *testing.T) {
	for _, recovery := range []string{"startup", "status", "start"} {
		t.Run(recovery, func(t *testing.T) {
			s := newTestServer(t)
			seedCheckpointRewindFailureTest(t, s, "", false)
			if _, err := s.db.Exec(`insert into checkpoint_rewind_requests(conversation_id,request_id,checkpoint_id,mode)
				values ('checkpoint-conversation','interrupted-rewind','failure-node','conversation')`); err != nil {
				t.Fatal(err)
			}
			op := "conversation.rewind.status"
			params := map[string]any{"requestId": "interrupted-rewind"}
			if recovery == "startup" {
				if err := s.migrateCheckpointRewindRequests(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else if recovery == "start" {
				op = "conversation.rewind.start"
				params["mode"], params["checkpointId"] = "conversation", "failure-node"
			}
			code, reply := relayConversation(t, s, map[string]any{
				"op": op, "projectId": "checkpoint-project", "conversationId": "checkpoint-conversation", "params": params,
			})
			data, _ := reply["data"].(map[string]any)
			if code != http.StatusOK || reply["ok"] != true || data["status"] != float64(http.StatusConflict) || data["code"] != checkpointRewindInterruptedCode {
				t.Fatalf("interrupted receipt code=%d reply=%v", code, reply)
			}
			assertCheckpointFailureHistory(t, s, false)
		})
	}
}
