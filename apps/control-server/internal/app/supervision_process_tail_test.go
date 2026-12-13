package app

import (
	"encoding/json"
	"fmt"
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
}
