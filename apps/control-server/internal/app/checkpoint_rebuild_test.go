package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 上下文重建：回退到某个节点之后，模型也真的只从那一刻继续。
//
// 截断消息只是把界面上的内容藏起来：长驻 CLI 的原生会话里那些回合还在，下一轮照样
// `--resume`。于是用户看到的是"回到了第 N 轮"，模型却仍然记得并引用被丢掉的第 N+1 轮
// 做过的事 —— 而工作区已经按那一刻恢复了，两边对不上（模型会说"那个文件我已经创建了"，
// 而它并不存在）。所以真的丢了回合时：换一个新的原生会话，并在下一轮把保留的历史喂回去。

func seedRebuildableConversation(t *testing.T, server *Server) (string, time.Time) {
	t.Helper()
	root := t.TempDir()
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('rebuild-project','rebuild',?,?,'main',1,?)`, root, server.localRunnerID(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_initialized,claude_initialized,status,is_current,created_at,last_activity_at) values ('rebuild-conversation','rebuild-project','session-before','claude-code','session-before',1,1,'idle',1,?,?)`, now, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	return root, now
}

func TestRewindKeepsPriorBranchesHiddenAndForkUsesNodeWorkspace(t *testing.T) {
	server := newTestServer(t)
	root, _ := seedRebuildableConversation(t, server)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := server.db.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	requestConversation := func(id, method, path, body string, status int) string {
		t.Helper()
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(method, "/api/conversations/"+id+path, strings.NewReader(body)))
		if response.Code != status {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		return response.Body.String()
	}
	request := func(method, path, body string, status int) string {
		t.Helper()
		return requestConversation("rebuild-conversation", method, path, body, status)
	}
	newRun := func(id string, at time.Time, status string) {
		t.Helper()
		exec(`insert into runs(id,conversation_id,status,created_at) values (?,'rebuild-conversation',?,?)`, id, status, at)
		exec(`insert into messages(id,conversation_id,run_id,role,content,created_at) values (?,'rebuild-conversation',?,'user',?,?)`, id, id, "prompt-"+id, at)
	}
	node := func(id string, at time.Time) {
		t.Helper()
		exec(`insert into conversation_checkpoints(id,conversation_id,agent_id,run_id,created_at) values (?,'rebuild-conversation','claude-code',?,?)`, id, id, at)
	}
	checkHistory := func(id string, want ...string) {
		t.Helper()
		tx, err := server.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		prompt, err := server.contextRebuildPreamble(t.Context(), tx, id)
		if err != nil || strings.Contains(prompt, "代码已恢复") || strings.Contains(prompt, "prompt-B") || strings.Contains(prompt, "prompt-D") || strings.Contains(prompt, "prompt-stopped") {
			t.Fatalf("unexpected prompt %q err=%v", prompt, err)
		}
		for _, content := range want {
			if !strings.Contains(prompt, content) {
				t.Fatalf("missing %q in prompt %q", content, prompt)
			}
		}
	}
	base := time.Now().UTC().Add(-time.Hour)
	newRun("A", base, "completed")
	newRun("B", base.Add(time.Second), "completed")
	newRun("stopped", base.Add(2*time.Second), "stopped")
	exec(`insert into events(id,conversation_id,run_id,type,payload,created_at) values ('queued-event','rebuild-conversation','B','compact.completed','{}',?)`, base.Add(time.Second))
	exec(`insert into messages(id,conversation_id,run_id,role,content,created_at) values ('steer','rebuild-conversation','A','user','steer-A',?),('reply-a','rebuild-conversation','A','assistant','reply-A',?)`, base.Add(3*time.Second), base.Add(4*time.Second))
	node("A", base.Add(5*time.Second))
	node("B", base.Add(6*time.Second))
	request("POST", "/rewind", `{"checkpointId":"A","mode":"conversation"}`, 200)
	var pending bool
	if err := server.db.QueryRow(`select pending_context_rebuild from conversations where id='rebuild-conversation'`).Scan(&pending); err != nil || !pending {
		t.Fatalf("queued run did not trigger a rebuild: %v", err)
	}
	checkHistory("rebuild-conversation", "prompt-A", "steer-A", "reply-A")
	// 确定性地把第一次回退置于 C 之前，避免依赖系统时钟精度。
	exec(`update conversations set checkpoint_rewound_at=? where id='rebuild-conversation'`, base.Add(7*time.Second))
	newRun("C", base.Add(8*time.Second), "completed")
	node("C", base.Add(9*time.Second))
	newRun("D", base.Add(10*time.Second), "completed")
	request("POST", "/rewind", `{"checkpointId":"C","mode":"conversation"}`, 200)
	detail := request("GET", "?limit=50", "", 200)
	if !strings.Contains(detail, "prompt-C") || strings.Contains(detail, "prompt-B") || strings.Contains(detail, "queued-event") || strings.Contains(detail, "prompt-D") {
		t.Fatalf("incorrect branch after second rewind: %s", detail)
	}
	checkHistory("rebuild-conversation", "prompt-A", "prompt-C")
	dir := t.TempDir()
	exec(`insert into conversation_workspaces(id,conversation_id,generation,mode,path,state,created_at) values ('isolated','rebuild-conversation',1,'isolated_worktree',?,'ready',?)`, dir, base)
	exec(`update runs set workspace_id='isolated',workspace_path=? where id='C'`, dir)
	exec(`update conversation_checkpoints set workspace_path=? where id='C'`, dir)
	var fork struct{ Conversation Conversation }
	if err := json.Unmarshal([]byte(request("POST", "/rewind", `{"checkpointId":"C","mode":"conversation","fork":true}`, 201)), &fork); err != nil {
		t.Fatal(err)
	}
	var workspace string
	if err := server.db.QueryRow(`select c.pending_context_rebuild,w.path from conversations c join conversation_workspaces w on w.id=c.active_workspace_id and w.conversation_id=c.id where c.id=?`, fork.Conversation.ID).Scan(&pending, &workspace); err != nil || !pending || workspace != dir {
		t.Fatalf("fork pending=%v path=%q err=%v", pending, workspace, err)
	}
	checkHistory(fork.Conversation.ID, "prompt-A", "prompt-C")
	// 原会话移除了引用，分支仍然持有同一个物理目录。
	exec(`update conversation_workspaces set state='archived' where id='isolated'`)
	if err := json.Unmarshal([]byte(request("POST", "/rewind", `{"checkpointId":"C","mode":"conversation","fork":true}`, 201)), &fork); err != nil {
		t.Fatal(err)
	}
	if err := server.db.QueryRow(`select w.path from conversations c join conversation_workspaces w on w.id=c.active_workspace_id where c.id=?`, fork.Conversation.ID).Scan(&workspace); err != nil || workspace != dir {
		t.Fatalf("fork did not keep live workspace: path=%q err=%v", workspace, err)
	}
	// 分支切回项目目录后，从继承的节点再次创建分支，仍要使用原节点的隔离目录。
	firstForkID := fork.Conversation.ID
	var inheritedNode string
	if err := server.db.QueryRow(`select id from conversation_checkpoints where conversation_id=?`, firstForkID).Scan(&inheritedNode); err != nil {
		t.Fatal(err)
	}
	exec(`insert into conversation_workspaces(id,conversation_id,generation,mode,path,state,created_at) values ('fork-shared',?,2,'project_shared',?,'ready',?)`, firstForkID, root, base)
	exec(`update conversations set active_workspace_id='fork-shared' where id=?`, firstForkID)
	body := string(mustJSON(map[string]any{"checkpointId": inheritedNode, "mode": "conversation", "fork": true}))
	for _, runID := range []string{"C", "missing-run"} {
		exec(`update conversation_checkpoints set run_id=? where id=?`, runID, inheritedNode)
		if err := json.Unmarshal([]byte(requestConversation(firstForkID, "POST", "/rewind", body, 201)), &fork); err != nil {
			t.Fatal(err)
		}
		if err := server.db.QueryRow(`select w.path from conversations c join conversation_workspaces w on w.id=c.active_workspace_id where c.id=?`, fork.Conversation.ID).Scan(&workspace); err != nil || workspace != dir {
			t.Fatalf("nested fork for run %s used another workspace: path=%q err=%v", runID, workspace, err)
		}
	}
	exec(`update conversation_workspaces set state='archived' where path=?`, dir)
	requestConversation(firstForkID, "POST", "/rewind", body, 409)
	request("POST", "/rewind", `{"checkpointId":"C","mode":"conversation","fork":true}`, 409)
}

func TestNextCodexTurnUsesCurrentThread(t *testing.T) {
	s := newTestServer(t)
	_, at := seedRebuildableConversation(t, s)
	const id = "rebuild-conversation"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`update conversations set agent_id='codex',agent_session_id='new-thread' where id=?`, id)
	for i, thread := range []string{"old-thread", "new-thread"} {
		when := at.Add(time.Duration(i+1) * time.Second)
		exec(`insert into runs (id,conversation_id,agent_run_id,status,created_at) values (?,?,?,'completed',?)`, thread, id, thread, when)
		exec(`insert into events (id,conversation_id,run_id,type,payload,created_at) values (?,?,?,'turn.started',?,?)`,
			thread, id, thread, string(mustJSON(map[string]string{"turn_id": thread + "-turn"})), when)
	}
	got, err := s.nextCodexTurnID(t.Context(), id, "old-thread", at)
	if err != nil || got != "" {
		t.Fatalf("discarded thread was selected: %q err=%v", got, err)
	}
	got, err = s.nextCodexTurnID(t.Context(), id, "new-thread", at)
	if err != nil || got != "new-thread-turn" {
		t.Fatalf("current thread was not selected: %q err=%v", got, err)
	}
}

func TestCheckpointActionsWaitForRunFinalization(t *testing.T) {
	s := newTestServer(t)
	_, at := seedRebuildableConversation(t, s)
	const id = "rebuild-conversation"
	if _, err := s.db.Exec(`insert into conversation_checkpoints (id,conversation_id,agent_id,status,created_at)
		values ('saved-node',?,'claude-code','active',?)`, id, at); err != nil {
		t.Fatal(err)
	}
	finish := s.beginRunFinalization("saving-node", id)
	defer finish()
	request := func(body string, want int) {
		t.Helper()
		response := httptest.NewRecorder()
		s.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/"+id+"/rewind", strings.NewReader(body)))
		if response.Code != want || (want == http.StatusConflict && !strings.Contains(response.Body.String(), "正在保存回退快照")) {
			t.Fatalf("status=%d want=%d body=%s", response.Code, want, response.Body.String())
		}
	}
	request(`{"checkpointId":"saved-node","mode":"conversation"}`, http.StatusConflict)
	request(`{"checkpointId":"saved-node","mode":"conversation","fork":true}`, http.StatusConflict)
	finish()
	request(`{"checkpointId":"saved-node","mode":"conversation"}`, http.StatusOK)
	request(`{"checkpointId":"saved-node","mode":"conversation","fork":true}`, http.StatusCreated)
}

func TestRebuildImportedConversationRetiresIdleSession(t *testing.T) {
	server := newTestServer(t)
	seedRebuildableConversation(t, server)
	const id = "rebuild-conversation"
	if _, err := server.db.Exec(`update conversations set import_source_path='test.jsonl' where id=?`, id); err != nil {
		t.Fatal(err)
	}
	session := &activeAgentSession{agent: newIdleAgentSession()}
	server.sessions[id] = session
	go server.watchStreamingSession(id, session)
	rebuild := func(want int) {
		t.Helper()
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/"+id+"/rebuild-imported", strings.NewReader("{}")))
		if response.Code != want {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
	}
	finish := server.beginRunFinalization("run", id)
	rebuild(http.StatusConflict)
	finish()
	rebuild(http.StatusOK)
	server.mu.Lock()
	old := server.sessions[id]
	server.mu.Unlock()
	if old != nil || server.refreshConversationForRun(t.Context(), Conversation{ID: id}).sessionID() == "session-before" {
		t.Fatal("old session survived history rebuild")
	}
}

// 回退到某个节点时，只要真的丢了回合，原生会话就必须换一个新的身份：不换的话下一轮
// `--resume` 会把被丢掉的回合原样带回来。
func TestRewindResetsTheNativeSessionWhenTurnsAreDiscarded(t *testing.T) {
	server := newTestServer(t)
	_, now := seedRebuildableConversation(t, server)
	checkpointAt := now.Add(time.Minute)
	if _, err := server.db.Exec(`insert into conversation_checkpoints (id,conversation_id,agent_id,prompt,status,metadata,created_at) values ('rebuild-node','rebuild-conversation','claude-code','first','active','{}',?)`, checkpointAt); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('rebuild-run','rebuild-conversation','completed',?)`, checkpointAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into messages (id,conversation_id,run_id,role,content,parent_tool_use_id,created_at) values ('dropped-turn','rebuild-conversation','rebuild-run','user','这之后的一轮','',?)`, checkpointAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/rebuild-conversation/rewind", strings.NewReader(`{"checkpointId":"rebuild-node","mode":"conversation"}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("rewind status=%d body=%s", response.Code, response.Body.String())
	}
	var sessionID string
	var agentInitialized, claudeInitialized, pending int
	if err := server.db.QueryRow(`select agent_session_id,agent_initialized,claude_initialized,pending_context_rebuild from conversations where id='rebuild-conversation'`).Scan(&sessionID, &agentInitialized, &claudeInitialized, &pending); err != nil {
		t.Fatal(err)
	}
	if sessionID == "session-before" || sessionID == "" {
		t.Fatalf("agent_session_id = %q, want a fresh session id", sessionID)
	}
	if agentInitialized != 0 || claudeInitialized != 0 {
		t.Fatal("原生会话仍然被当成已初始化：下一轮会 --resume 旧会话，被回退掉的回合会回来")
	}
	if pending != 1 {
		t.Fatal("没有置位重建标记：下一轮不会拿到保留的历史")
	}
}

// 回退到**最新**节点是个空操作（后面没有回合可丢）：那时不许动会话身份，否则一次白点的
// 回退会把模型的记忆整段抹掉。
func TestRewindToTheLatestNodeLeavesTheSessionAlone(t *testing.T) {
	server := newTestServer(t)
	_, now := seedRebuildableConversation(t, server)
	checkpointAt := now.Add(time.Minute)
	if _, err := server.db.Exec(`insert into conversation_checkpoints (id,conversation_id,agent_id,prompt,status,metadata,created_at) values ('latest-node','rebuild-conversation','claude-code','first','active','{}',?)`, checkpointAt); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/conversations/rebuild-conversation/rewind", strings.NewReader(`{"checkpointId":"latest-node","mode":"conversation"}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("rewind status=%d body=%s", response.Code, response.Body.String())
	}
	var sessionID string
	var pending int
	if err := server.db.QueryRow(`select agent_session_id,pending_context_rebuild from conversations where id='rebuild-conversation'`).Scan(&sessionID, &pending); err != nil {
		t.Fatal(err)
	}
	if sessionID != "session-before" || pending != 0 {
		t.Fatalf("session=%q pending=%d，空操作的回退不该重置会话", sessionID, pending)
	}
}

// 置位之后的第一轮：把保留的历史拼进**发出去的提示词**（用户那条消息本身保持原样），
// 用完清位；否则第二轮会再塞一遍同样的历史。
func TestNextTurnAfterRewindSeedsTheKeptHistory(t *testing.T) {
	server := newTestServer(t)
	_, now := seedRebuildableConversation(t, server)
	checkpointAt := now.Add(time.Minute)
	if _, err := server.db.Exec(`insert into conversation_checkpoints (id,conversation_id,agent_id,prompt,status,metadata,created_at) values ('seed-node','rebuild-conversation','claude-code','first','active','{}',?)`, checkpointAt); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('seed-run','rebuild-conversation','completed',?)`, now.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into messages (id,conversation_id,run_id,role,content,parent_tool_use_id,created_at) values ('kept-user','rebuild-conversation','seed-run','user','把登录页改成深色','',?),('kept-assistant','rebuild-conversation','seed-run','assistant','已经改完 LoginPage.tsx','',?)`, now, now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	// 被回退掉的那一轮（在节点之后）：它绝不能出现在喂回去的历史里。
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,status,created_at) values ('dropped-run','rebuild-conversation','completed',?)`, checkpointAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into messages (id,conversation_id,run_id,role,content,parent_tool_use_id,created_at) values ('dropped-user','rebuild-conversation','dropped-run','user','再把配色换成紫色','',?),('dropped-assistant','rebuild-conversation','dropped-run','assistant','已改成紫色主题','',?)`, checkpointAt.Add(time.Second), checkpointAt.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`update conversations set pending_context_rebuild=1, checkpoint_hidden_after=?, checkpoint_rewound_at=?, agent_session_id='fresh-session', claude_session_id='fresh-session', agent_initialized=0, claude_initialized=0 where id='rebuild-conversation'`, checkpointAt, checkpointAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	prompts := make(chan string, 1)
	server.runner = runnerFunc(func(_ context.Context, request AgentRunRequest, _ AgentRunSink) error {
		prompts <- request.Prompt
		return nil
	})
	stored, runID, _, status, err := server.startMessage(context.Background(), "rebuild-conversation", "继续，把标题也改一下", "", nil)
	if err != nil || status >= 300 {
		t.Fatalf("startMessage status=%d err=%v", status, err)
	}
	var seeded string
	select {
	case seeded = <-prompts:
	case <-time.After(5 * time.Second):
		t.Fatal("这一轮没有跑到 runner")
	}
	if !strings.Contains(seeded, "【会话回退】") || !strings.Contains(seeded, "把登录页改成深色") || !strings.Contains(seeded, "已经改完 LoginPage.tsx") {
		t.Fatalf("提示词里没有保留的历史：%q", seeded)
	}
	if strings.Contains(seeded, "再把配色换成紫色") || strings.Contains(seeded, "已改成紫色主题") {
		t.Fatalf("被回退掉的回合混进了喂回去的历史：%q", seeded)
	}
	if !strings.HasSuffix(seeded, "继续，把标题也改一下") {
		t.Fatalf("用户这一轮的消息必须原样留在最后：%q", seeded)
	}
	// 用户那条消息本身保持原样：界面里只该看到用户打的那句话，不该出现那整段历史。
	if stored.Content != "继续，把标题也改一下" {
		t.Fatalf("存下来的用户消息被污染了：%q", stored.Content)
	}
	var polluted int
	if err := server.db.QueryRow(`select count(*) from messages where conversation_id='rebuild-conversation' and content like ?`, "%会话回退%").Scan(&polluted); err != nil {
		t.Fatal(err)
	}
	if polluted != 0 {
		t.Fatal("前置提示被写进了消息表：界面里会多出一整段历史")
	}
	_ = runID
	// 用完清位：第二轮不该再塞一遍。清位发生在**这一轮跑完**（finishRun completed）之后，
	// 不是"消息一受理"就清 —— 受理后 CLI 仍可能拉不起来，那时历史没喂进去，下一轮必须重喂。
	deadline := time.Now().Add(5 * time.Second)
	for {
		var pending int
		if err := server.db.QueryRow(`select pending_context_rebuild from conversations where id='rebuild-conversation'`).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("重建标记没有清掉：每一轮都会把历史再塞一遍")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// 这一轮没跑起来（失败/被停止）时**不清**重建标记：原生会话已经是全新的，历史还没喂进去，
// 下一轮重试必须重新喂一遍。
func TestFailedTurnKeepsTheContextRebuildFlag(t *testing.T) {
	server := newTestServer(t)
	_, now := seedRebuildableConversation(t, server)
	checkpointAt := now.Add(time.Minute)
	if _, err := server.db.Exec(`insert into conversation_checkpoints (id,conversation_id,agent_id,prompt,status,metadata,created_at) values ('failed-node','rebuild-conversation','claude-code','first','active','{}',?)`, checkpointAt); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`update conversations set pending_context_rebuild=1, agent_session_id='fresh-session', claude_session_id='fresh-session', agent_initialized=0, claude_initialized=0 where id='rebuild-conversation'`); err != nil {
		t.Fatal(err)
	}
	failed := make(chan struct{}, 1)
	server.runner = runnerFunc(func(_ context.Context, _ AgentRunRequest, _ AgentRunSink) error {
		failed <- struct{}{}
		return errors.New("CLI 起不来")
	})
	_, runID, _, status, err := server.startMessage(context.Background(), "rebuild-conversation", "再来一次", "", nil)
	if err != nil || status >= 300 {
		t.Fatalf("startMessage status=%d err=%v", status, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var runStatus string
		var pending int
		if err := server.db.QueryRow(`select r.status,c.pending_context_rebuild from runs r join conversations c on c.id=r.conversation_id where r.id=?`, runID).Scan(&runStatus, &pending); err != nil {
			t.Fatal(err)
		}
		if runStatus == "failed" {
			select {
			case <-failed:
			default:
				t.Fatal("这一轮没有跑到 runner")
			}
			if pending != 1 {
				t.Fatal("失败的一轮把重建标记清掉了：重试时模型会在空会话里继续")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("运行未进入失败状态，当前状态为 %q", runStatus)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
