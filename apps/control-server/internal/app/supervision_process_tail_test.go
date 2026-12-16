package app

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// 页面首屏用 tail=1 从最新一条往回取：正序游标只能拿到最早的消息，
// 长会话会变成“从历史开头回放”，要等好几轮轮询才看到正在发生的事。
func TestSupervisionProcessTailReturnsLatestPageInOrder(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	conversationID, runID := uuid.NewString(), uuid.NewString()
	if _, err := s.db.Exec(`insert into conversations(id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values (?,?,?,'idle',0,0,?)`, conversationID, p.ID, uuid.NewString(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into runs(id,conversation_id,status,created_at) values (?,?,'completed',?)`, runID, conversationID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into supervision_run_links(run_id,conversation_id,session_id,work_item_id,task_id,role,attempt,admission_id,epoch,process_state,outcome_state,created_at) values (?,?,?,'','','implementation',1,?,?,'quiescent','known',?)`, runID, conversationID, ss.ID, ss.AdmissionID, int64(1), now); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 120; i++ {
		if _, err := s.db.Exec(`insert into messages(id,conversation_id,run_id,role,content,created_at) values (?,?,?,'assistant',?,?)`, uuid.NewString(), conversationID, runID, fmt.Sprintf("m%d", i), now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	type processPage struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
		AfterMessage int64 `json:"afterMessage"`
		HasMore      bool  `json:"hasMore"`
	}
	load := func(query string) processPage {
		t.Helper()
		response := supervisionRequestForTest(s, "GET", "/api/supervision/"+ss.ID+"/process"+query, "", "")
		var page processPage
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &page) != nil {
			t.Fatalf("process %s: %d %s", query, response.Code, response.Body.String())
		}
		return page
	}

	tail := load("?tail=1")
	if len(tail.Messages) != 100 || tail.Messages[0].Content != "m21" || tail.Messages[99].Content != "m120" {
		t.Fatalf("tail page is not the newest 100 in ascending order: %d %v…%v", len(tail.Messages), tail.Messages[0], tail.Messages[len(tail.Messages)-1])
	}
	if tail.HasMore {
		t.Fatal("tail page asked for more: the newest page is already the end")
	}
	// 游标指向页内最大 rowid：下一轮接着追新消息，而不是重放历史。
	followUp := load(fmt.Sprintf("?afterMessage=%d&afterEvent=%d", tail.AfterMessage, 0))
	if len(followUp.Messages) != 0 {
		t.Fatalf("follow-up poll repeated entries: %d", len(followUp.Messages))
	}
	// 普通模式仍然从头分页（历史回读依赖它），并明确还有更多。
	head := load("?afterMessage=0&afterEvent=0")
	if len(head.Messages) != 100 || head.Messages[0].Content != "m1" || !head.HasMore {
		t.Fatalf("forward paging changed: %d %v hasMore=%v", len(head.Messages), head.Messages[0], head.HasMore)
	}
	for _, cursor := range []string{"not-a-number", "9223372036854775808", "-1"} {
		response := supervisionRequestForTest(s, "GET", "/api/supervision/"+ss.ID+"/process?afterMessage="+cursor, "", "")
		if response.Code != 400 {
			t.Fatalf("malformed cursor %q returned %d", cursor, response.Code)
		}
	}
}

func TestSupervisionFilteredProcessAdvancesAcrossHiddenEvents(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	conversationID, runID := uuid.NewString(), uuid.NewString()
	if _, err := s.db.Exec(`insert into conversations(id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values (?,?,?,'idle',0,0,?)`, conversationID, p.ID, uuid.NewString(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into runs(id,conversation_id,status,created_at) values (?,?,'completed',?)`, runID, conversationID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into supervision_run_links(run_id,conversation_id,session_id,work_item_id,task_id,role,attempt,admission_id,epoch,process_state,outcome_state,created_at) values (?,?,?,'','','implementation',1,?,?,'quiescent','known',?)`, runID, conversationID, ss.ID, ss.AdmissionID, int64(1), now); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 205; i++ {
		if _, err := s.db.Exec(`insert into events(id,conversation_id,run_id,type,payload,created_at) values (?,?,?,'supervision.runtime','{}',?)`, uuid.NewString(), conversationID, runID, now.Add(time.Duration(i)*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	type processPage struct {
		Events     []json.RawMessage `json:"events"`
		AfterEvent int64             `json:"afterEvent"`
		HasMore    bool              `json:"hasMore"`
	}
	load := func(after int64) processPage {
		t.Helper()
		response := supervisionRequestForTest(s, "GET", fmt.Sprintf("/api/supervision/%s/process?outputOnly=1&afterEvent=%d", ss.ID, after), "", "")
		var page processPage
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &page) != nil {
			t.Fatalf("filtered process cursor %d: %d %s", after, response.Code, response.Body.String())
		}
		return page
	}
	first := load(0)
	if len(first.Events) != 0 || first.AfterEvent == 0 || !first.HasMore {
		t.Fatalf("filtered scan did not advance its cursor: %+v", first)
	}
	second := load(first.AfterEvent)
	if len(second.Events) != 0 || second.AfterEvent <= first.AfterEvent || second.HasMore {
		t.Fatalf("filtered follow-up rescanned or failed to finish: first=%+v second=%+v", first, second)
	}
}

// 对话页不需要调度/测试观察包，只需要其他角色任务里的 instruction；
// outputOnly=1 应在服务端裁掉这些大字段，避免首屏响应膨胀到近 10MB。
func TestSupervisionProcessOutputOnlyCompactsRoleMessages(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	insert := func(role, runID, messageID, messageRole, content string) {
		t.Helper()
		conversationID := uuid.NewString()
		actualRunID := runID + "-" + messageID
		if _, err := s.db.Exec(`insert into conversations(id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values (?,?,?,'idle',0,0,?)`, conversationID, p.ID, uuid.NewString(), now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`insert into runs(id,conversation_id,status,created_at) values (?,?,'completed',?)`, actualRunID, conversationID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`insert into supervision_run_links(run_id,conversation_id,session_id,work_item_id,task_id,role,attempt,admission_id,epoch,process_state,outcome_state,created_at) values (?,?,?,?,'',?,1,?,?,'quiescent','known',?)`, actualRunID, conversationID, ss.ID, messageID, role, ss.AdmissionID, int64(1), now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`insert into messages(id,conversation_id,run_id,role,content,created_at) values (?,?,?,?,?,?)`, messageID, conversationID, actualRunID, messageRole, content, now); err != nil {
			t.Fatal(err)
		}
	}
	schedulerObservation := `{"decision":{"id":"d1"},"sources":[{"path":"src/App.tsx","content":"` + strings.Repeat("x", 50000) + `"}]}`
	testObservation := `{"job":{"spec":{"checks":[{"id":"npm-test"}]}},"sources":[{"path":"src/App.tsx","content":"` + strings.Repeat("y", 50000) + `"}]}`
	implementationObservation := `{"job":{"spec":{"instruction":"完成这项修改"}},"sources":[{"path":"src/App.tsx","content":"` + strings.Repeat("z", 50000) + `"}]}`
	implementationOutput := "```json\n" + `{"summary":"已完成修改","edits":[{"path":"src/App.tsx","content":"` + strings.Repeat("body-marker", 5000) + `"},{"path":"src/helper.ts","replacements":[{"find":"old","replace":"new-body-marker"}]}]}` + "\n```"
	invalidOutput := "```json\n{invalid output}\n```"
	insert("scheduler", "run-scheduler", "user-scheduler", "user", schedulerObservation)
	insert("scheduler", "run-scheduler", "assistant-scheduler", "assistant", `{"reason":"决定派发实施","action":{"type":"dispatch_implementation","instruction":"完成这项修改"}}`)
	insert("test", "run-test", "user-test", "user", testObservation)
	insert("implementation", "run-implementation", "user-implementation", "user", implementationObservation)
	insert("implementation", "run-implementation", "assistant-implementation", "assistant", implementationOutput)
	insert("implementation", "run-implementation", "assistant-invalid", "assistant", invalidOutput)
	type processPage struct {
		Messages []struct {
			ID        string `json:"id"`
			Content   string `json:"content"`
			AgentRole string `json:"agentRole"`
		} `json:"messages"`
	}
	load := func(query string) processPage {
		t.Helper()
		response := supervisionRequestForTest(s, "GET", "/api/supervision/"+ss.ID+"/process"+query, "", "")
		var page processPage
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &page) != nil {
			t.Fatalf("process %s: %d %s", query, response.Code, response.Body.String())
		}
		return page
	}
	compact := load("?outputOnly=1&tail=1")
	if len(compact.Messages) != 4 {
		t.Fatalf("outputOnly should keep only assistant messages and implementation instruction, got %d messages", len(compact.Messages))
	}
	if compact.Messages[0].ID != "assistant-scheduler" || compact.Messages[1].ID != "user-implementation" {
		t.Fatalf("unexpected outputOnly messages: %+v", compact.Messages)
	}
	if len(compact.Messages[1].Content) > 200 || !strings.Contains(compact.Messages[1].Content, "完成这项修改") {
		t.Fatalf("implementation instruction was not compacted: %d %q", len(compact.Messages[1].Content), compact.Messages[1].Content)
	}
	const wantOutput = `{"edits":[{"path":"src/App.tsx"},{"path":"src/helper.ts"}],"summary":"已完成修改"}`
	if got := compact.Messages[2].Content; got != wantOutput {
		t.Fatalf("implementation output was not projected to summary and paths: length %d", len(got))
	}
	if compact.Messages[3].Content != invalidOutput {
		t.Fatal("outputOnly process feed lost unparseable implementation output")
	}
	full := load("?tail=1")
	if len(full.Messages) != 6 {
		t.Fatalf("full process feed changed: %d", len(full.Messages))
	}
	for _, message := range full.Messages {
		if message.ID == "user-scheduler" && message.Content != schedulerObservation {
			t.Fatal("full process feed no longer returns original observation")
		}
	}
	if full.Messages[4].Content != implementationOutput {
		t.Fatal("full process feed no longer returns original implementation output")
	}
}

// 首屏按 outputOnly 取事件时必须先过滤再截断：否则最新一页会被无关事件占满，
// 较早的验收输出（verification.output）被静默丢掉；同时提供 before 游标回读更早记录。
func TestSupervisionProcessTailKeepsOlderVerificationOutputAndPagesOlder(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	conversationID, runID := uuid.NewString(), uuid.NewString()
	if _, err := s.db.Exec(`insert into conversations(id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values (?,?,?,'idle',0,0,?)`, conversationID, p.ID, uuid.NewString(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into runs(id,conversation_id,status,created_at) values (?,?,'completed',?)`, runID, conversationID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into supervision_run_links(run_id,conversation_id,session_id,work_item_id,task_id,role,attempt,admission_id,epoch,process_state,outcome_state,created_at) values (?,?,?,'','','test',1,?,?,'quiescent','known',?)`, runID, conversationID, ss.ID, ss.AdmissionID, int64(1), now); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 120; i++ {
		if _, err := s.db.Exec(`insert into messages(id,conversation_id,run_id,role,content,created_at) values (?,?,?,'assistant',?,?)`, uuid.NewString(), conversationID, runID, fmt.Sprintf("m%d", i), now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`insert into events(id,conversation_id,run_id,type,payload,created_at) values (?,?,?,'verification.output',?,?)`, uuid.NewString(), conversationID, runID, `{"stream":"stdout","text":"older test output"}`, now); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 250; i++ {
		if _, err := s.db.Exec(`insert into events(id,conversation_id,run_id,type,payload,created_at) values (?,?,?,'supervision.runtime','{}',?)`, uuid.NewString(), conversationID, runID, now.Add(time.Duration(i+1)*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	type processPage struct {
		Messages []struct {
			Cursor  int64  `json:"cursor"`
			Content string `json:"content"`
		} `json:"messages"`
		Events []struct {
			Cursor    int64  `json:"cursor"`
			Type      string `json:"type"`
			AgentRole string `json:"agentRole"`
		} `json:"events"`
		AfterMessage  int64 `json:"afterMessage"`
		AfterEvent    int64 `json:"afterEvent"`
		BeforeMessage int64 `json:"beforeMessage"`
		BeforeEvent   int64 `json:"beforeEvent"`
		HasMore       bool  `json:"hasMore"`
		HasOlder      bool  `json:"hasOlder"`
	}
	load := func(query string) processPage {
		t.Helper()
		response := supervisionRequestForTest(s, "GET", "/api/supervision/"+ss.ID+"/process"+query, "", "")
		var page processPage
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &page) != nil {
			t.Fatalf("process %s: %d %s", query, response.Code, response.Body.String())
		}
		return page
	}

	tail := load("?outputOnly=1&tail=1")
	if len(tail.Messages) != 100 || tail.Messages[0].Content != "m21" || tail.Messages[99].Content != "m120" {
		t.Fatalf("tail messages changed: %d %v…%v", len(tail.Messages), tail.Messages[0], tail.Messages[len(tail.Messages)-1])
	}
	if len(tail.Events) != 1 || tail.Events[0].Type != "verification.output" || tail.Events[0].AgentRole != "test" {
		t.Fatalf("older verification output was dropped from tail page: %+v", tail.Events)
	}
	if !tail.HasOlder || tail.BeforeMessage == 0 || tail.BeforeEvent == 0 {
		t.Fatalf("tail page did not expose older cursors: %+v", tail)
	}
	if tail.HasMore {
		t.Fatal("tail page asked for forward more")
	}
	// 后续轮询从页内最大值往后追，不重放历史。
	follow := load(fmt.Sprintf("?outputOnly=1&afterMessage=%d&afterEvent=%d", tail.AfterMessage, tail.AfterEvent))
	if len(follow.Messages) != 0 || len(follow.Events) != 0 {
		t.Fatalf("follow-up poll replayed entries: messages=%d events=%d", len(follow.Messages), len(follow.Events))
	}
	// 往前翻页取回更早的 20 条消息，且没有更早记录后 hasOlder 归零。
	older := load(fmt.Sprintf("?outputOnly=1&beforeMessage=%d&beforeEvent=%d", tail.BeforeMessage, tail.BeforeEvent))
	if len(older.Messages) != 20 || older.Messages[0].Content != "m1" || older.Messages[19].Content != "m20" {
		t.Fatalf("older page did not return the earlier messages in order: %d %+v", len(older.Messages), older.Messages[:min(2, len(older.Messages))])
	}
	if len(older.Events) != 0 || older.HasOlder || older.BeforeMessage == 0 || older.BeforeMessage >= tail.BeforeMessage {
		t.Fatalf("older page cursors wrong: %+v", older)
	}
}

// 匹配 outputOnly 的事件超过一页时，首屏取最新一页，beforeEvent 可以逐页回读更早输出且不重复。
func TestSupervisionProcessOutputOnlyPagesOlderEvents(t *testing.T) {
	s, p, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	conversationID, runID := uuid.NewString(), uuid.NewString()
	if _, err := s.db.Exec(`insert into conversations(id,project_id,claude_session_id,status,claude_initialized,is_current,created_at) values (?,?,?,'idle',0,0,?)`, conversationID, p.ID, uuid.NewString(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into runs(id,conversation_id,status,created_at) values (?,?,'completed',?)`, runID, conversationID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into supervision_run_links(run_id,conversation_id,session_id,work_item_id,task_id,role,attempt,admission_id,epoch,process_state,outcome_state,created_at) values (?,?,?,'','','test',1,?,?,'quiescent','known',?)`, runID, conversationID, ss.ID, ss.AdmissionID, int64(1), now); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 450; i++ {
		if _, err := s.db.Exec(`insert into events(id,conversation_id,run_id,type,payload,created_at) values (?,?,?,'verification.output',?,?)`, uuid.NewString(), conversationID, runID, fmt.Sprintf(`{"text":"out%d"}`, i), now.Add(time.Duration(i)*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	type processPage struct {
		Events []struct {
			Cursor int64  `json:"cursor"`
			Type   string `json:"type"`
		} `json:"events"`
		AfterEvent  int64 `json:"afterEvent"`
		BeforeEvent int64 `json:"beforeEvent"`
		HasOlder    bool  `json:"hasOlder"`
	}
	load := func(query string) processPage {
		t.Helper()
		response := supervisionRequestForTest(s, "GET", "/api/supervision/"+ss.ID+"/process"+query, "", "")
		var page processPage
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &page) != nil {
			t.Fatalf("process %s: %d %s", query, response.Code, response.Body.String())
		}
		return page
	}
	tail := load("?outputOnly=1&tail=1")
	if len(tail.Events) != 200 || !tail.HasOlder || tail.BeforeEvent == 0 {
		t.Fatalf("tail page wrong: events=%d hasOlder=%v before=%d", len(tail.Events), tail.HasOlder, tail.BeforeEvent)
	}
	for i := 1; i < len(tail.Events); i++ {
		if tail.Events[i].Cursor <= tail.Events[i-1].Cursor {
			t.Fatalf("tail events not ascending at %d", i)
		}
	}
	older1 := load(fmt.Sprintf("?outputOnly=1&beforeEvent=%d", tail.BeforeEvent))
	if len(older1.Events) != 200 || !older1.HasOlder || older1.BeforeEvent <= 0 || older1.BeforeEvent >= tail.BeforeEvent {
		t.Fatalf("first older page wrong: events=%d hasOlder=%v before=%d", len(older1.Events), older1.HasOlder, older1.BeforeEvent)
	}
	if older1.Events[len(older1.Events)-1].Cursor >= tail.Events[0].Cursor {
		t.Fatalf("older page overlapped tail: %d >= %d", older1.Events[len(older1.Events)-1].Cursor, tail.Events[0].Cursor)
	}
	older2 := load(fmt.Sprintf("?outputOnly=1&beforeEvent=%d", older1.BeforeEvent))
	if len(older2.Events) != 50 || older2.HasOlder {
		t.Fatalf("last older page wrong: events=%d hasOlder=%v", len(older2.Events), older2.HasOlder)
	}
}
