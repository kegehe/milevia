package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestConversationActivityTabSummary(t *testing.T) {
	s := newTestServer(t)
	now := time.Now().UTC().Add(-time.Minute)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('p','project',?,'wsl-local','main',1,?)`, t.TempDir(), now)
	for _, id := range []string{"a", "b"} {
		exec(`insert into conversations (id,project_id,claude_session_id,status,created_at,title,is_current) values (?,'p',?,'idle',?,?,0)`, id, "session-"+id, now, "title-"+id)
	}
	read := func(after *conversationPagePosition) *conversationTabSummary {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/projects/p/conversations/activity", jsonBody(t, conversationActivityRequest{
			SummaryOnly: true, Cursors: []conversationActivityCursor{{ConversationID: "a", After: after}, {ConversationID: "b"}, {ConversationID: "deleted"}},
		}))
		response := httptest.NewRecorder()
		s.routes().ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("summary: %d %s", response.Code, response.Body.String())
		}
		var result conversationActivityResponse
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Conversations) != 2 || len(result.MissingConversationIDs) != 1 || result.MissingConversationIDs[0] != "deleted" {
			t.Fatalf("tabs: %+v", result)
		}
		item := result.Conversations[0]
		if item.Summary == nil || item.Summary.Title != "title-a" || len(item.Events) != 0 || item.LatestPosition != nil || item.Truncated {
			t.Fatalf("unexpected summary response: %+v", item)
		}
		if other := result.Conversations[1].Summary; other == nil || other.Phase != "idle" || other.LatestReply != nil {
			t.Fatalf("unrelated tab changed: %+v", other)
		}
		return item.Summary
	}
	check := func(want string) {
		t.Helper()
		if got := read(nil).Phase; got != want {
			t.Fatalf("phase=%s, want %s", got, want)
		}
	}
	check("idle")
	exec(`insert into runs(id,conversation_id,status,created_at) values ('r','a','running',?)`, now)
	for i := 0; i < conversationActivityEventLimit+2; i++ {
		exec(`insert into events(id,conversation_id,run_id,type,payload,created_at) values (?,'a','r','item.completed','{"item":{"type":"command_execution","exit_code":1}}',?)`, i, now)
	}
	if tab := read(nil); tab.Phase != "running" || tab.HasUnreadReply || tab.LatestReply != nil {
		t.Fatalf("command failures affected tab: %+v", tab)
	}
	exec(`insert into runs(id,conversation_id,status,created_at) values ('q','a','queued',?)`, now.Add(time.Second))
	s.mu.Lock()
	s.approvals["old"] = &approvalWaiter{conversationID: "a", runID: "old-run"}
	s.mu.Unlock()
	check("running")
	s.mu.Lock()
	delete(s.approvals, "old")
	s.approvals["permission"] = &approvalWaiter{conversationID: "a", runID: "r"}
	s.mu.Unlock()
	if tab := read(nil); tab.Phase != "waiting_approval" || tab.QueuedCount != 1 {
		t.Fatalf("lost approval behind queue: %+v", tab)
	}
	s.mu.Lock()
	delete(s.approvals, "permission")
	s.asks["question"] = &askWaiter{conversationID: "a", runID: "r"}
	s.mu.Unlock()
	check("waiting_answer")
	s.mu.Lock()
	delete(s.asks, "question")
	s.mu.Unlock()
	check("running")
	finish := s.beginRunFinalization("r", "a")
	exec(`update runs set status='completed' where id='r'`)
	check("finalizing")
	finish()
	check("queued")
	for _, status := range []string{"failed", "stopped", "interrupted", "cancelled", "completed"} {
		exec(`update runs set status=? where id='q'`, status)
		check(status)
	}

	insertReply := func(id, parent string, at time.Time) {
		exec(`insert into messages(id,conversation_id,run_id,role,content,parent_tool_use_id,created_at) values (?,'a','q','assistant','reply',?,?)`, id, parent, at)
	}
	insertReply("reply", "", now.Add(2*time.Second))
	insertReply("nested", "child", now.Add(3*time.Second))
	first := read(nil)
	if first.LatestReply == nil || first.LatestReply.ID != "reply" || read(first.LatestReply).HasUnreadReply {
		t.Fatalf("unexpected reply cursor: %+v", first)
	}
	insertReply("second", "", now.Add(4*time.Second))
	if next := read(first.LatestReply); !next.HasUnreadReply || next.LatestReply.ID != "second" {
		t.Fatalf("missed new reply: %+v", next)
	}
	exec(`update conversations set checkpoint_hidden_after=?,checkpoint_rewound_at=? where id='a'`, now.Add(3*time.Second), now.Add(5*time.Second))
	if tab := read(&conversationPagePosition{ID: "second", CreatedAt: now.Add(4 * time.Second)}); tab.HasUnreadReply || tab.LatestReply.ID != "reply" {
		t.Fatalf("rewind counted as unread: %+v", tab)
	}
	exec(`update conversations set status='archived' where id='a'`)
	check("archived")
	exec(`update conversations set status='idle',checkpoint_hidden_after=null,checkpoint_rewound_at=null where id='a'`)
	// 后来的排队轮若先被取消，前一轮随后才完成，应显示最后结束的回合。
	exec(`update runs set status='stopped',completed_at=? where id='q'`, now.Add(6*time.Second))
	exec(`update runs set status='completed',completed_at=? where id='r'`, now.Add(7*time.Second))
	check("completed")

	// q 入队早于节点，但它是 r 之后的回合，回退后不能继续显示 q 的失败。
	nodeAt := now.Add(8 * time.Second)
	exec(`insert into messages(id,conversation_id,run_id,role,content,created_at) values ('q-user','a','q','user','queued',?)`, now.Add(time.Second))
	exec(`insert into conversation_checkpoints(id,conversation_id,agent_id,run_id,created_at) values ('node','a','claude-code','r',?)`, nodeAt)
	exec(`update runs set status='failed',completed_at=? where id='q'`, nodeAt.Add(time.Second))
	check("failed")
	req := httptest.NewRequest(http.MethodPost, "/api/conversations/a/rewind", jsonBody(t, map[string]any{"checkpointId": "node", "mode": "conversation"}))
	response := httptest.NewRecorder()
	s.routes().ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("rewind: %d %s", response.Code, response.Body.String())
	}
	check("completed")

	// 再回退到一个新保存的手动节点，旧分支的失败和回复也不能重新出现。
	exec(`insert into conversation_checkpoints(id,conversation_id,agent_id,created_at) values ('manual','a','claude-code',?)`, now.Add(10*time.Second))
	req = httptest.NewRequest(http.MethodPost, "/api/conversations/a/rewind", jsonBody(t, map[string]any{"checkpointId": "manual", "mode": "conversation"}))
	response = httptest.NewRecorder()
	s.routes().ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("second rewind: %d %s", response.Code, response.Body.String())
	}
	check("completed")
}
