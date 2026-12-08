package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestConversationHistoryVersionReconcilesPersistedChanges(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	handler := server.routes()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := server.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	type page struct {
		Version     string `json:"historyVersion"`
		Unchanged   bool   `json:"unchanged"`
		ActiveRunID string `json:"activeRunId"`
		Cutoff      string `json:"messagesCutoff"`
		NextCursor  string `json:"nextCursor"`
		Messages    []Message
		Events      []Event
	}
	get := func(query string) page {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/checkpoint-conversation?"+query, nil))
		var result page
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s err=%v", response.Code, response.Body.String(), err)
		}
		if result.Version != "" && response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("versioned history can be cached: %v", response.Header())
		}
		return result
	}
	exec(`insert into runs(id,conversation_id,status,created_at) values('history-run','checkpoint-conversation','completed',?)`, base)
	exec(`insert into messages(id,conversation_id,run_id,role,content,parent_tool_use_id,created_at) values
		('kept','checkpoint-conversation','history-run','user','kept','',?),
		('discarded','checkpoint-conversation','history-run','assistant','discarded','',?)`, base, base.Add(time.Minute))
	exec(`insert into events(id,conversation_id,run_id,type,payload,created_at) values
		('later','checkpoint-conversation','history-run','assistant','{}',?)`, base.Add(time.Minute))
	first := get("historyVersion=")
	if first.Version == "" || first.Unchanged || len(first.Messages) != 2 || len(first.Events) != 1 {
		t.Fatalf("unexpected initial history: %+v", first)
	}
	if same := get("historyVersion=" + first.Version); !same.Unchanged || same.Version != first.Version || same.Messages != nil || same.Events != nil {
		t.Fatalf("unexpected unchanged response: %+v", same)
	}
	exec(`insert into events(id,conversation_id,run_id,type,payload,created_at) values
		('inserted-late','checkpoint-conversation','history-run','assistant','{}',?)`, base)
	changed := get("historyVersion=" + first.Version)
	if changed.Unchanged || changed.Version == first.Version || len(changed.Events) != 2 || changed.Events[0].ID != "inserted-late" {
		t.Fatalf("out-of-order event missed: %+v", changed)
	}
	small := get("limit=1&historyVersion=" + changed.Version)
	if small.Unchanged || small.NextCursor == "" || len(small.Messages) != 1 {
		t.Fatalf("version reused across history window sizes: %+v", small)
	}
	older := get("limit=1&historyVersion=" + small.Version + "&cursor=" + small.NextCursor)
	if older.Unchanged || older.Version != "" || len(older.Messages) != 1 || older.Messages[0].ID != "kept" {
		t.Fatalf("unexpected cursor response: %+v", older)
	}
	if messagesOnly := get("messagesOnly=true&historyVersion=" + changed.Version); messagesOnly.Unchanged || messagesOnly.Version != "" || len(messagesOnly.Messages) != 2 || len(messagesOnly.Events) != 0 {
		t.Fatalf("unexpected messages-only response: %+v", messagesOnly)
	}
	exec(`update conversations set checkpoint_hidden_after=?,checkpoint_rewound_at=? where id='checkpoint-conversation'`, base, base.Add(2*time.Minute))
	rewound := get("historyVersion=" + changed.Version)
	if rewound.Unchanged || rewound.Cutoff == "" || len(rewound.Messages) != 1 || rewound.Messages[0].ID != "kept" || len(rewound.Events) != 1 {
		t.Fatalf("rewind was not reflected: %+v", rewound)
	}
	done := server.beginRunFinalization("history-run", "checkpoint-conversation")
	defer done()
	finalizing := get("historyVersion=" + rewound.Version)
	if finalizing.Unchanged || finalizing.ActiveRunID != "history-run" {
		t.Fatalf("finalization was not reflected: %+v", finalizing)
	}
	done()
	idle := get("historyVersion=" + finalizing.Version)
	if idle.Unchanged || idle.ActiveRunID != "" {
		t.Fatalf("finalization completion was not reflected: %+v", idle)
	}
	exec(`insert into events(id,conversation_id,run_id,type,payload,created_at) values
		('newest','checkpoint-conversation','history-run','assistant','{}',?)`, base.Add(3*time.Minute))
	beforePrune := get("historyVersion=" + idle.Version)
	if len(beforePrune.Events) != 2 {
		t.Fatalf("unexpected history before pruning: %+v", beforePrune)
	}
	removed, err := server.pruneConversationEventUsage(context.Background(), conversationEventUsage{
		conversationID: "checkpoint-conversation", total: 3,
	}, 10, 1)
	if err != nil || removed != 2 {
		t.Fatalf("pruned %d events: %v", removed, err)
	}
	afterPrune := get("historyVersion=" + beforePrune.Version)
	if afterPrune.Unchanged || len(afterPrune.Events) != 1 || afterPrune.Events[0].ID != "newest" {
		t.Fatalf("pruning changed the page without changing its latest event: %+v", afterPrune)
	}
	exec(`insert into events(id,conversation_id,run_id,type,payload,created_at) values
		('tool-heartbeat','checkpoint-conversation','history-run','tool_progress','{}',?),
		('model-heartbeat','checkpoint-conversation','history-run','system','{"subtype":"status","status":"requesting"}',?),
		('usage-refresh','checkpoint-conversation','history-run','usage.updated','{}',?)`,
		base.Add(4*time.Minute), base.Add(4*time.Minute), base.Add(4*time.Minute))
	if same := get("historyVersion=" + afterPrune.Version); !same.Unchanged || same.Version != afterPrune.Version {
		t.Fatalf("events omitted from replay invalidated the history: %+v", same)
	}
}

func TestConversationHistoryExpandsWhenRunStarts(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	handler := server.routes()
	now := time.Now().UTC()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := server.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into runs(id,conversation_id,status,created_at) values('active-replay','checkpoint-conversation','completed',?)`, now)
	exec(`insert into events(id,conversation_id,run_id,type,payload,created_at) values
		('event-a','checkpoint-conversation','active-replay','assistant','{}',?),
		('event-b','checkpoint-conversation','active-replay','assistant','{}',?)`, now, now.Add(time.Second))
	type replay struct {
		Events    []Event `json:"events"`
		Version   string  `json:"historyVersion"`
		Unchanged bool    `json:"unchanged"`
	}
	get := func(version string) replay {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
			"/api/conversations/checkpoint-conversation?limit=1&activeLimit=2&historyVersion="+version, nil))
		var result replay
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s err=%v", response.Code, response.Body.String(), err)
		}
		return result
	}
	idle := get("")
	if len(idle.Events) != 1 || idle.Version == "" {
		t.Fatalf("unexpected idle history: %+v", idle)
	}
	exec(`update conversations set status='running' where id='checkpoint-conversation'`)
	exec(`update runs set status='running' where id='active-replay'`)
	running := get(idle.Version)
	if running.Unchanged || running.Version == idle.Version || len(running.Events) != 2 {
		t.Fatalf("active run did not expand history: %+v", running)
	}
	if again := get(running.Version); !again.Unchanged {
		t.Fatalf("active history version was not reused: %+v", again)
	}
}

func TestConversationHistoryVersionLooksUpLatestInsertsByIndex(t *testing.T) {
	server := newTestServer(t)
	for _, item := range []struct{ table, predicate, index string }{
		{"messages", "", "messages_conversation_insert_order"},
		{"events", " and " + replayableEventsPredicate("events"), "events_conversation_replay_insert_order"},
	} {
		query := "explain query plan select id from " + item.table + " where conversation_id=?" + item.predicate + " order by rowid desc limit 1"
		rows, err := server.db.Query(query, "conversation")
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		if len(plan) != 1 || !strings.Contains(plan[0], item.index) {
			t.Fatalf("unexpected %s query plan: %v", item.table, plan)
		}
	}
}

func TestConversationUsageSummaryMatchesFullContextAndRoundCount(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	now := time.Now().UTC()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := server.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into runs(id,conversation_id,status,created_at,completed_at) values
		('previous','checkpoint-conversation','completed',?,?),
		('current','checkpoint-conversation','running',?,null)`, now.Add(-time.Minute), now.Add(-time.Second), now)
	exec(`insert into run_usage(run_id,conversation_id,model,context_window,context_input_tokens,input_tokens,completed_at)
		values('previous','checkpoint-conversation','test-model',200000,100,50,?)`, now.Add(-time.Second))
	exec(`insert into run_model_usage(run_id,model,context_window) values('previous','test-model',200000)`)
	server.beginRunUsage("current", "checkpoint-conversation")
	server.collectUsageEvent("current", "checkpoint-conversation", "assistant", json.RawMessage(
		`{"type":"assistant","message":{"id":"first","model":"test-model","usage":{"input_tokens":300,"cache_read_input_tokens":200}}}`))
	handler := server.routes()
	get := func(suffix string) ConversationUsageResponse {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/checkpoint-conversation/usage"+suffix, nil))
		var result ConversationUsageResponse
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s err=%v", response.Code, response.Body.String(), err)
		}
		return result
	}
	check := func(runID string, tokens, window int64) {
		t.Helper()
		full := get("")
		summary := get("?summaryOnly=true")
		if full.Session.TaskCount != 2 || summary.Session.TaskCount != full.Session.TaskCount || !reflect.DeepEqual(summary.Context, full.Context) {
			t.Fatalf("summary=%+v full=%+v", summary, full)
		}
		if summary.Context.RunID != runID || summary.Context.ContextInputTokens != tokens || summary.Context.ContextWindow != window {
			t.Fatalf("unexpected context: %+v", summary.Context)
		}
		if full.Session.InputTokens != 50 || len(full.Models) != 1 || summary.Session.InputTokens != 0 || len(summary.Models) != 0 {
			t.Fatalf("unexpected summary or full aggregates: summary=%+v full=%+v", summary, full)
		}
	}
	check("current", 500, 200000)
	exec(`update runs set status='failed',completed_at=? where id='current'`, now)
	check("current", 0, 0)
}
