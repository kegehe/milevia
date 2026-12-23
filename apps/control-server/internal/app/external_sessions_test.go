package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeExternalFixture(t *testing.T, dir, name string, lines ...string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir fixture dir: %v", err)
	}
	path := filepath.Join(dir, name)
	body := strings.Join(lines, "\n")
	if body != "" {
		body += "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

func backdateExternalFixture(t *testing.T, path string) {
	t.Helper()
	stamp := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatalf("backdate fixture: %v", err)
	}
}

func externalTestLine(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal fixture line: %v", err)
	}
	return string(encoded)
}

func externalTestTranscriptLines(t *testing.T, sessionID, cwd string) []string {
	t.Helper()
	assistant := func(id string, parts ...any) string {
		return externalTestLine(t, map[string]any{
			"type": "assistant", "sessionId": sessionID, "cwd": cwd,
			"timestamp": "2026-12-10T00:00:01.000Z",
			"message":   map[string]any{"id": id, "role": "assistant", "model": "claude-test", "content": parts},
		})
	}
	user := func(extra map[string]any, content any) string {
		value := map[string]any{
			"type": "user", "sessionId": sessionID, "cwd": cwd,
			"timestamp": "2026-12-10T00:00:00.000Z",
			"message":   map[string]any{"role": "user", "content": content},
		}
		for key, item := range extra {
			value[key] = item
		}
		return externalTestLine(t, value)
	}
	return []string{
		externalTestLine(t, map[string]any{"type": "queue-operation", "sessionId": sessionID, "operation": "enqueue"}),
		user(nil, "第一问"),
		assistant("m1", map[string]any{"type": "thinking", "thinking": "想一想"}),
		assistant("m1", map[string]any{"type": "text", "text": "回答一"}),
		assistant("m2", map[string]any{"type": "tool_use", "id": "tool-1", "name": "Bash", "input": map[string]any{"command": "ls"}}),
		assistant("m3", map[string]any{"type": "tool_use", "id": "tool-agent", "name": "Agent", "input": map[string]any{}}),
		user(nil, []any{map[string]any{"type": "tool_result", "tool_use_id": "tool-1", "content": "out"}}),
		user(map[string]any{"isSidechain": true}, "子代理里的提示"),
		user(map[string]any{"isCompactSummary": true}, "压缩摘要"),
		user(map[string]any{"isMeta": true}, "注入文本"),
		user(nil, []any{map[string]any{"type": "text", "text": "第二问"}}),
		externalTestLine(t, map[string]any{
			"type": "assistant", "sessionId": sessionID, "cwd": cwd,
			"timestamp": "2026-12-10T00:00:02.000Z",
			"message":   map[string]any{"id": "m4", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "回答二"}}},
		}),
		externalTestLine(t, map[string]any{"type": "ai-title", "sessionId": sessionID, "aiTitle": "终端里的标题"}),
	}
}

func TestParseExternalClaudeTranscript(t *testing.T) {
	dir := t.TempDir()
	sessionID := "11111111-2222-3333-4444-555555555555"
	path := writeExternalFixture(t, dir, sessionID+".jsonl", externalTestTranscriptLines(t, sessionID, dir)...)
	turns, truncated, err := parseExternalClaudeTranscript(context.Background(), path)
	if err != nil {
		t.Fatalf("parse transcript: %v", err)
	}
	if truncated {
		t.Fatalf("fixture should not be truncated")
	}
	if len(turns) != 2 {
		t.Fatalf("turns=%d want 2", len(turns))
	}
	if got := len(turns[0].Messages); got != 2 {
		t.Fatalf("turn0 messages=%d want 2", got)
	}
	if turns[0].Messages[0].Role != "user" || turns[0].Messages[0].Content != "第一问" {
		t.Fatalf("turn0 first message=%+v", turns[0].Messages[0])
	}
	if turns[0].Messages[1].Role != "assistant" || turns[0].Messages[1].Content != "回答一" {
		t.Fatalf("assistant merge failed: %+v", turns[0].Messages[1])
	}
	if got := len(turns[1].Messages); got != 2 {
		t.Fatalf("turn1 messages=%d want 2", got)
	}
	if turns[1].Messages[0].Content != "第二问" {
		t.Fatalf("array-form user prompt lost: %+v", turns[1].Messages[0])
	}
	for _, turn := range turns {
		for _, event := range turn.Events {
			if strings.Contains(string(event.Payload), `"name":"Agent"`) {
				t.Fatalf("Agent tool_use should be stripped: %s", string(event.Payload))
			}
			if strings.Contains(string(event.Payload), "子代理里的提示") || strings.Contains(string(event.Payload), "压缩摘要") {
				t.Fatalf("sidechain/compact line leaked into events: %s", string(event.Payload))
			}
		}
	}
	eventTotal := 0
	bashToolSeen := false
	for _, turn := range turns {
		eventTotal += len(turn.Events)
		for _, event := range turn.Events {
			if strings.Contains(string(event.Payload), `"name":"Bash"`) && strings.Contains(string(event.Payload), `"tool-1"`) {
				bashToolSeen = true
			}
		}
	}
	if eventTotal != 6 {
		t.Fatalf("events=%d want 6", eventTotal)
	}
	if !bashToolSeen {
		t.Fatalf("normal tool_use (Bash) must be preserved")
	}
}

func TestReadExternalTranscriptMetaUsesTailTitle(t *testing.T) {
	dir := t.TempDir()
	sessionID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	lines := externalTestTranscriptLines(t, sessionID, filepath.ToSlash(dir))
	// 头部放一个旧标题，尾部用最终标题：列表必须采用尾部。
	lines = append([]string{externalTestLine(t, map[string]any{"type": "ai-title", "sessionId": sessionID, "aiTitle": "早期标题"})}, lines...)
	path := writeExternalFixture(t, dir, sessionID+".jsonl", lines...)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	meta, err := readExternalTranscriptMeta(path, info.Size())
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}
	if meta.SessionID != sessionID {
		t.Fatalf("session id=%q", meta.SessionID)
	}
	if !sameCleanPath(meta.Cwd, dir) {
		t.Fatalf("cwd=%q want %q", meta.Cwd, dir)
	}
	if meta.Title != "终端里的标题" {
		t.Fatalf("title=%q want tail title", meta.Title)
	}
	if meta.FirstUser != "第一问" {
		t.Fatalf("first user=%q", meta.FirstUser)
	}
	if meta.Model != "claude-test" {
		t.Fatalf("model=%q", meta.Model)
	}
	if meta.EndedAt.IsZero() {
		t.Fatalf("ended at is zero")
	}
}

func TestCollectExternalTranscriptsSkipsSubagentDirectories(t *testing.T) {
	home := t.TempDir()
	bucket := filepath.Join(home, ".claude", "projects", "D--repo")
	writeExternalFixture(t, bucket, "session.jsonl", `{"type":"user","sessionId":"s","cwd":"D:\\repo"}`)
	writeExternalFixture(t, filepath.Join(bucket, "session", "subagents"), "agent-1.jsonl", `{"type":"user","sessionId":"s","cwd":"D:\\repo","isSidechain":true}`)
	candidates, err := collectExternalTranscripts([]string{filepath.Join(home, ".claude")}, "D:\\repo")
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("candidates=%d want 1 (subagents must be skipped)", len(candidates))
	}
	if !candidates[0].preferred {
		t.Fatalf("candidate in the project bucket should be preferred")
	}
	if !strings.HasSuffix(candidates[0].path, "session.jsonl") {
		t.Fatalf("unexpected candidate %q", candidates[0].path)
	}
}

func TestExternalCwdRelation(t *testing.T) {
	cases := []struct {
		cwd, project string
		same, inside bool
	}{
		{`D:\repo`, `d:\repo`, true, true},
		{`D:\repo\sub`, `D:\repo`, false, true},
		{`D:\other`, `D:\repo`, false, false},
		{`\\wsl$\Ubuntu\home\me\repo`, `\\wsl$\Ubuntu\home\me\repo`, true, true},
		{`\\wsl$\Ubuntu\home\me\repo\sub`, `\\wsl$\Ubuntu\home\me\repo`, false, true},
	}
	for _, tc := range cases {
		same, inside := externalCwdRelation(tc.cwd, tc.project)
		if same != tc.same || inside != tc.inside {
			t.Fatalf("relation(%q,%q)=(%v,%v) want (%v,%v)", tc.cwd, tc.project, same, inside, tc.same, tc.inside)
		}
	}
}

func insertExternalTestConversation(t *testing.T, server *Server, id, projectID string, lastActivity time.Time, importSource string) {
	t.Helper()
	now := time.Now().UTC()
	execArgs := []any{id, projectID, "session-" + id, "claude-code", "session-" + id, id, "", "", "approval_required", "idle", "approval_required", "会话 " + id, lastActivity, 0, 0, 0, now, importSource}
	_, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,agent_profile_revision_id,project_agent_route_revision_id,execution_policy,status,permission_mode,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at,import_source_path) values (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, execArgs...)
	if err != nil {
		t.Fatalf("insert conversation %s: %v", id, err)
	}
}

func TestPruneConversationHistoryKeepsImportedSessions(t *testing.T) {
	server := newTestServer(t)
	projectPath := t.TempDir()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('p','p',?,'windows-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	for index := 0; index < 100; index++ {
		insertExternalTestConversation(t, server, fmt.Sprintf("normal-%03d", index), "p", now.Add(time.Duration(index)*time.Second), "")
	}
	for index := 0; index < 5; index++ {
		insertExternalTestConversation(t, server, fmt.Sprintf("imported-%d", index), "p", now.Add(-time.Duration(index+1)*time.Hour), "C:/tmp/session.jsonl")
	}
	tx, err := server.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	pruned, err := pruneConversationHistoryTx(context.Background(), tx, "p")
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	// 唯一连接：必须先结束事务（并保留裁剪结果），后面的 server.db 查询才有连接可用。
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if pruned {
		t.Fatalf("100 normal + 5 imported must not prune: imported sessions do not count")
	}
	insertExternalTestConversation(t, server, "normal-extra", "p", now.Add(time.Hour), "")
	tx, err = server.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if _, err := pruneConversationHistoryTx(context.Background(), tx, "p"); err != nil {
		t.Fatalf("prune with excess: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	var imported, normal int
	if err := server.db.QueryRow(`select count(*) from conversations where project_id='p' and import_source_path<>''`).Scan(&imported); err != nil {
		t.Fatalf("count imported: %v", err)
	}
	if err := server.db.QueryRow(`select count(*) from conversations where project_id='p' and import_source_path=''`).Scan(&normal); err != nil {
		t.Fatalf("count normal: %v", err)
	}
	if imported != 5 {
		t.Fatalf("imported=%d want 5 (pruning must not delete them)", imported)
	}
	if normal != 100 {
		t.Fatalf("normal=%d want 100 after pruning one excess", normal)
	}
}

func TestAdoptExternalSessionMaterializesAndIsIdempotent(t *testing.T) {
	server := newTestServer(t)
	projectPath := t.TempDir()
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	runnerID := server.localRunnerID()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,runner_id,git_branch,claude_ready,created_at) values ('p','p',?,?,?,'main',1,?)`, projectPath, runnerID, runnerID, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	sessionID := "99999999-8888-7777-6666-555555555555"
	bucket := filepath.Join(home, ".claude", "projects", claudeProjectBucket(projectPath))
	lines := externalTestTranscriptLines(t, sessionID, projectPath)
	path := writeExternalFixture(t, bucket, sessionID+".jsonl", lines...)
	backdateExternalFixture(t, path)

	project, err := server.getProjectByID(context.Background(), "p")
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	items, reason, err := server.externalSessionsForProject(context.Background(), project, true)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if reason != "" {
		t.Fatalf("scan unsupported: %s", reason)
	}
	if len(items) != 1 {
		t.Fatalf("items=%d want 1", len(items))
	}
	if !items[0].Adoptable {
		t.Fatalf("session should be adoptable, reason=%q", items[0].Reason)
	}

	conversationID, created, err := server.adoptExternalSession(context.Background(), project, items[0].ID)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if !created {
		t.Fatalf("first adopt should create a conversation")
	}
	var importSource, agentSession string
	var initialized, current int
	if err := server.db.QueryRow(`select import_source_path,agent_session_id,agent_initialized,is_current from conversations where id=?`, conversationID).Scan(&importSource, &agentSession, &initialized, &current); err != nil {
		t.Fatalf("load conversation: %v", err)
	}
	if importSource == "" || agentSession != sessionID || initialized != 1 || current != 0 {
		t.Fatalf("conversation fields import=%q session=%q init=%d current=%d", importSource, agentSession, initialized, current)
	}
	var messages, events, runs int
	server.db.QueryRow(`select count(*) from messages where conversation_id=?`, conversationID).Scan(&messages)
	server.db.QueryRow(`select count(*) from events where conversation_id=?`, conversationID).Scan(&events)
	server.db.QueryRow(`select count(*) from runs where conversation_id=?`, conversationID).Scan(&runs)
	if messages != 4 {
		t.Fatalf("messages=%d want 4", messages)
	}
	// 每轮 5 + 1 条事件与 1 + 1 条事件，另各加一条 run.completed。
	if events != 8 {
		t.Fatalf("events=%d want 8", events)
	}
	if runs != 2 {
		t.Fatalf("runs=%d want 2 (one per turn)", runs)
	}
	var completed int
	server.db.QueryRow(`select count(*) from events where conversation_id=? and type='run.completed'`, conversationID).Scan(&completed)
	if completed != 2 {
		t.Fatalf("run.completed=%d want 2", completed)
	}

	again, createdAgain, err := server.adoptExternalSession(context.Background(), project, items[0].ID)
	if err != nil {
		t.Fatalf("adopt again: %v", err)
	}
	if again != conversationID || createdAgain {
		t.Fatalf("idempotent adopt returned %q created=%v want %q false", again, createdAgain, conversationID)
	}

	items, _, err = server.externalSessionsForProject(context.Background(), project, true)
	if err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if len(items) != 1 || items[0].AdoptedConversationID != conversationID || items[0].Adoptable {
		t.Fatalf("adopted session should stay listed as adopted: %+v", items)
	}
}

func TestAdoptRejectsSubdirectoryCwd(t *testing.T) {
	server := newTestServer(t)
	projectPath := t.TempDir()
	subPath := filepath.Join(projectPath, "nested")
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	runnerID := server.localRunnerID()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,runner_id,git_branch,claude_ready,created_at) values ('p','p',?,?,?,'main',1,?)`, projectPath, runnerID, runnerID, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	sessionID := "12121212-3434-5656-7878-909090909090"
	bucket := filepath.Join(home, ".claude", "projects", claudeProjectBucket(subPath))
	writeExternalFixture(t, bucket, sessionID+".jsonl", externalTestTranscriptLines(t, sessionID, subPath)...)

	project, _ := server.getProjectByID(context.Background(), "p")
	items, _, err := server.externalSessionsForProject(context.Background(), project, true)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items=%d want 1", len(items))
	}
	if items[0].Adoptable || items[0].Reason != "cwd_mismatch" {
		t.Fatalf("subdirectory session adoptable=%v reason=%q", items[0].Adoptable, items[0].Reason)
	}
	if _, _, err := server.adoptExternalSession(context.Background(), project, items[0].ID); err == nil {
		t.Fatalf("adopt of subdirectory session must fail")
	}
}

func TestScanExcludesConversationsOwnedByMilevia(t *testing.T) {
	server := newTestServer(t)
	projectPath := t.TempDir()
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	runnerID := server.localRunnerID()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,runner_id,git_branch,claude_ready,created_at) values ('p','p',?,?,?,'main',1,?)`, projectPath, runnerID, runnerID, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	sessionID := "abababab-cdcd-efef-0101-232323232323"
	bucket := filepath.Join(home, ".claude", "projects", claudeProjectBucket(projectPath))
	writeExternalFixture(t, bucket, sessionID+".jsonl", externalTestTranscriptLines(t, sessionID, projectPath)...)
	insertExternalTestConversation(t, server, "owned", "p", now, "")

	// insertExternalTestConversation 的 agent_session_id 是 "session-owned"，这里改成 fixture 的 id，
	// 模拟 Milevia 自己创建的会话同样留下了 transcript。
	if _, err := server.db.Exec(`update conversations set agent_session_id=?,claude_session_id=?,agent_runtime_id=? where id='owned'`, sessionID, sessionID, runnerID); err != nil {
		t.Fatalf("update owned conversation: %v", err)
	}
	project, _ := server.getProjectByID(context.Background(), "p")
	items, _, err := server.externalSessionsForProject(context.Background(), project, true)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("Milevia-owned session listed as external: %d", len(items))
	}
}

func TestExternalSessionsHTTPFlow(t *testing.T) {
	server := newTestServer(t)
	projectPath := t.TempDir()
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	runnerID := server.localRunnerID()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,runner_id,git_branch,claude_ready,created_at) values ('p','p',?,?,?,'main',1,?)`, projectPath, runnerID, runnerID, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	sessionID := "deadbeef-dead-beef-dead-beefdeadbeef"
	bucket := filepath.Join(home, ".claude", "projects", claudeProjectBucket(projectPath))
	path := writeExternalFixture(t, bucket, sessionID+".jsonl", externalTestTranscriptLines(t, sessionID, projectPath)...)
	backdateExternalFixture(t, path)

	router := server.routes()
	listRecorder := httptest.NewRecorder()
	router.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/projects/p/external-sessions?refresh=1", nil))
	if listRecorder.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", listRecorder.Code, listRecorder.Body.String())
	}
	var list struct {
		Items     []ExternalSession `json:"items"`
		Supported bool              `json:"supported"`
	}
	if err := json.Unmarshal(listRecorder.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if !list.Supported || len(list.Items) != 1 || !list.Items[0].Adoptable {
		t.Fatalf("unexpected list: %+v", list)
	}
	externalID := list.Items[0].ID

	previewRecorder := httptest.NewRecorder()
	router.ServeHTTP(previewRecorder, httptest.NewRequest(http.MethodGet, "/api/projects/p/external-sessions/"+externalID+"/transcript?limit=200", nil))
	if previewRecorder.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", previewRecorder.Code, previewRecorder.Body.String())
	}
	var preview struct {
		Messages   []Message `json:"messages"`
		Events     []Event   `json:"events"`
		NextCursor string    `json:"nextCursor"`
		Stale      bool      `json:"stale"`
	}
	if err := json.Unmarshal(previewRecorder.Body.Bytes(), &preview); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if len(preview.Messages) != 4 {
		t.Fatalf("preview messages=%d want 4", len(preview.Messages))
	}
	if len(preview.Events) != 6 {
		t.Fatalf("preview events=%d want 6", len(preview.Events))
	}

	// 分页：cursor 是上一页最旧一条的 ID；两页不重叠，伪造 cursor 返回 stale。
	pageRecorder := httptest.NewRecorder()
	router.ServeHTTP(pageRecorder, httptest.NewRequest(http.MethodGet, "/api/projects/p/external-sessions/"+externalID+"/transcript?limit=2", nil))
	var firstPage struct {
		Messages   []Message `json:"messages"`
		Events     []Event   `json:"events"`
		NextCursor string    `json:"nextCursor"`
	}
	if err := json.Unmarshal(pageRecorder.Body.Bytes(), &firstPage); err != nil {
		t.Fatalf("decode first page: %v", err)
	}
	if firstPage.NextCursor == "" || len(firstPage.Messages)+len(firstPage.Events) != 2 {
		t.Fatalf("first page cursor=%q items=%d", firstPage.NextCursor, len(firstPage.Messages)+len(firstPage.Events))
	}
	secondRecorder := httptest.NewRecorder()
	router.ServeHTTP(secondRecorder, httptest.NewRequest(http.MethodGet, "/api/projects/p/external-sessions/"+externalID+"/transcript?limit=2&cursor="+firstPage.NextCursor, nil))
	var secondPage struct {
		Messages []Message `json:"messages"`
		Events   []Event   `json:"events"`
	}
	if err := json.Unmarshal(secondRecorder.Body.Bytes(), &secondPage); err != nil {
		t.Fatalf("decode second page: %v", err)
	}
	firstIDs := map[string]struct{}{}
	for _, message := range firstPage.Messages {
		firstIDs[message.ID] = struct{}{}
	}
	for _, event := range firstPage.Events {
		firstIDs[event.ID] = struct{}{}
	}
	for _, message := range secondPage.Messages {
		if _, dup := firstIDs[message.ID]; dup {
			t.Fatalf("pagination overlap: %s", message.ID)
		}
	}
	for _, event := range secondPage.Events {
		if _, dup := firstIDs[event.ID]; dup {
			t.Fatalf("pagination overlap: %s", event.ID)
		}
	}

	staleRecorder := httptest.NewRecorder()
	router.ServeHTTP(staleRecorder, httptest.NewRequest(http.MethodGet, "/api/projects/p/external-sessions/"+externalID+"/transcript?limit=2&cursor=does-not-exist", nil))
	var stalePage struct {
		Stale bool `json:"stale"`
	}
	if err := json.Unmarshal(staleRecorder.Body.Bytes(), &stalePage); err != nil || !stalePage.Stale {
		t.Fatalf("unknown cursor should return stale: %v %+v", err, stalePage)
	}

	missingRecorder := httptest.NewRecorder()
	router.ServeHTTP(missingRecorder, httptest.NewRequest(http.MethodPost, "/api/projects/p/external-sessions/nope/adopt", nil))
	if missingRecorder.Code != http.StatusNotFound {
		t.Fatalf("unknown external id adopt status=%d want 404", missingRecorder.Code)
	}

	adoptRecorder := httptest.NewRecorder()
	router.ServeHTTP(adoptRecorder, httptest.NewRequest(http.MethodPost, "/api/projects/p/external-sessions/"+externalID+"/adopt", nil))
	if adoptRecorder.Code != http.StatusCreated {
		t.Fatalf("adopt status=%d body=%s", adoptRecorder.Code, adoptRecorder.Body.String())
	}
	var adopted struct {
		ConversationID string `json:"conversationId"`
	}
	if err := json.Unmarshal(adoptRecorder.Body.Bytes(), &adopted); err != nil || adopted.ConversationID == "" {
		t.Fatalf("decode adopt: %v %+v", err, adopted)
	}
	rebuildRecorder := httptest.NewRecorder()
	router.ServeHTTP(rebuildRecorder, httptest.NewRequest(http.MethodPost, "/api/conversations/"+adopted.ConversationID+"/rebuild-imported", nil))
	if rebuildRecorder.Code != http.StatusOK {
		t.Fatalf("rebuild status=%d body=%s", rebuildRecorder.Code, rebuildRecorder.Body.String())
	}
}

// TestExternalSessionsRealHome 用真实 ~/.claude 验证扫描与解析性能。默认跳过，
// 手动跑：MILEVIA_EXTERNAL_SCAN_REAL=1 MILEVIA_EXTERNAL_SCAN_PROJECT=D:\path go test -run ...
func TestExternalSessionsRealHome(t *testing.T) {
	if os.Getenv("MILEVIA_EXTERNAL_SCAN_REAL") != "1" {
		t.Skip("set MILEVIA_EXTERNAL_SCAN_REAL=1 to scan the real ~/.claude")
	}
	projectPath := os.Getenv("MILEVIA_EXTERNAL_SCAN_PROJECT")
	if projectPath == "" {
		t.Skip("set MILEVIA_EXTERNAL_SCAN_PROJECT to a real project path")
	}
	server := newTestServer(t)
	runnerID := server.localRunnerID()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,runner_id,git_branch,claude_ready,created_at) values ('p','p',?,?,?,'main',1,?)`, projectPath, runnerID, runnerID, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	started := time.Now()
	items, reason, err := server.externalSessionsForProject(context.Background(), Project{ID: "p", Path: projectPath, Runner: runnerID, RunnerID: runnerID}, true)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if reason != "" {
		t.Fatalf("scan unsupported: %s", reason)
	}
	t.Logf("scanned %d sessions in %s", len(items), time.Since(started))
	if len(items) == 0 {
		t.Fatalf("expected at least one real session; is the project path correct?")
	}
	for index, item := range items {
		if index >= 3 {
			break
		}
		short := item.AgentSessionID
		if len(short) > 8 {
			short = short[:8]
		}
		t.Logf("  %s  %q  %s  adoptable=%v reason=%s", short, item.Title, item.Cwd, item.Adoptable, item.Reason)
	}
	if os.Getenv("MILEVIA_EXTERNAL_SCAN_ADOPT") == "1" {
		for _, item := range items {
			if !item.Adoptable {
				continue
			}
			conversationID, _, adoptErr := server.adoptExternalSession(context.Background(), Project{ID: "p", Path: projectPath, Runner: runnerID, RunnerID: runnerID}, item.ID)
			if adoptErr != nil {
				t.Fatalf("adopt real session: %v", adoptErr)
			}
			var messages, events, runs int
			server.db.QueryRow(`select count(*) from messages where conversation_id=?`, conversationID).Scan(&messages)
			server.db.QueryRow(`select count(*) from events where conversation_id=?`, conversationID).Scan(&events)
			server.db.QueryRow(`select count(*) from runs where conversation_id=?`, conversationID).Scan(&runs)
			t.Logf("adopted %s: %d messages, %d events, %d runs", conversationID, messages, events, runs)
			break
		}
	}

	// 解析最大的一个，验证 20MB 量级不会超时/丢轮次。
	largest := items[0]
	for _, item := range items {
		if item.fileSize > largest.fileSize {
			largest = item
		}
	}
	parseStarted := time.Now()
	turns, truncated, err := parseExternalClaudeTranscript(context.Background(), largest.sourcePath)
	if err != nil {
		t.Fatalf("parse largest: %v", err)
	}
	if truncated {
		t.Fatalf("real transcript unexpectedly truncated")
	}
	messages, events := 0, 0
	for _, turn := range turns {
		messages += len(turn.Messages)
		events += len(turn.Events)
	}
	t.Logf("parsed %.1fMB in %s: %d turns, %d messages, %d events", float64(largest.fileSize)/(1<<20), time.Since(parseStarted), len(turns), messages, events)
}

func TestRebuildImportedConversationPreambleIncludesHistory(t *testing.T) {
	server := newTestServer(t)
	projectPath := t.TempDir()
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('p','p',?,'windows-local','main',1,?)`, projectPath, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	insertExternalTestConversation(t, server, "imported", "p", now, "C:/tmp/session.jsonl")
	if _, err := server.db.Exec(`insert into messages (id,conversation_id,run_id,role,content,created_at) values ('m1','imported','r1','user','导入前的用户问题',?),('m2','imported','r1','assistant','导入前的助手回答',?)`, now, now); err != nil {
		t.Fatalf("insert messages: %v", err)
	}
	tx, err := server.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	preamble, err := server.contextRebuildPreamble(context.Background(), tx, "imported")
	if err != nil {
		t.Fatalf("preamble: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if !strings.Contains(preamble, "导入前的用户问题") || !strings.Contains(preamble, "导入前的助手回答") {
		t.Fatalf("preamble missing imported history: %q", preamble)
	}
	if strings.Contains(preamble, "代码已恢复") || strings.Contains(preamble, "会话回退") {
		t.Fatalf("imported history implies a rollback: %q", preamble)
	}
}

func TestSkipSessionIDDisablesPersistence(t *testing.T) {
	runner := &claudeCLIRunner{config: Config{}}
	args, err := runner.args(AgentRunRequest{SkipSessionID: true, Prompt: "x"})
	if err != nil {
		t.Fatalf("args: %v", err)
	}
	if !containsString(args, "--no-session-persistence") {
		t.Fatalf("skip-session run must not persist a resumable transcript: %v", args)
	}
	if containsString(args, "--session-id") || containsString(args, "--resume") {
		t.Fatalf("skip-session run must not carry session flags: %v", args)
	}
	normal, err := runner.args(AgentRunRequest{SessionID: "s", Prompt: "x"})
	if err != nil {
		t.Fatalf("args: %v", err)
	}
	if containsString(normal, "--no-session-persistence") {
		t.Fatalf("normal run keeps session persistence: %v", normal)
	}
}
