package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSupervisionLargeSourcePagesPreserveHashAndBytes(t *testing.T) {
	ctx := context.Background()
	s, project, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	name := "Large.go"
	content := strings.Repeat("甲<&乙\r\n", supervisionSourceBudget/4)
	writeSupervisionSourceForTest(t, project.Path, name, content)
	ss = startSupervisionForTest(t, s, ss.ID, now)
	pc, err := s.captureSupervisionProjectContext(ctx, ss.ID, ss.StateVersion)
	if err != nil {
		t.Fatal(err)
	}
	requestPath := name
	if supervisionManifestWindows(pc.Manifest) {
		requestPath = strings.ToLower(name)
	}
	lease, decision := decisionForTest(t, s, ss.ID, time.Now().UTC())
	var received strings.Builder
	for offset := 0; ; {
		proposal := fmt.Sprintf(`{"schemaVersion":1,"decisionId":%q,"expectedStateVersion":%d,"basisSeq":%d,"reason":"read source page","action":{"type":"read_context","sessionId":%q,"paths":[%q],"sourceOffset":%d}}`, decision.ID, decision.ExpectedStateVersion, decision.BasisSeq, ss.ID, requestPath, offset)
		if err := finishWorkerDecisionForTest(s, decision, lease, proposal); err != nil {
			t.Fatal(err)
		}
		if handled, err := s.applySupervisionAction(ctx, decision.ID, lease); err != nil || !handled {
			t.Fatal("source request failed", err)
		}
		lease, decision = decisionForTest(t, s, ss.ID, time.Now().UTC())
		raw, _, err := s.supervisionSchedulerInput(ctx, decision.ExecutionID)
		if err != nil {
			t.Fatal(err)
		}
		var input supervisionSchedulerInput
		if err := json.Unmarshal(raw, &input); err != nil || len(input.Sources) != 1 {
			t.Fatal("missing source page", err)
		}
		source := input.Sources[0]
		encoded, err := json.Marshal(source.Content)
		if err != nil || source.Path != name || source.Offset != offset || source.SHA256 != supervisionSHA256([]byte(content)) || !utf8.ValidString(source.Content) || len(encoded)-2 > supervisionSourceBudget {
			t.Fatal("invalid source page", source.Offset, source.NextOffset)
		}
		received.WriteString(source.Content)
		if source.NextOffset == 0 {
			break
		}
		if source.NextOffset != offset+len(source.Content) {
			t.Fatal("skipped from source offset", offset, source.NextOffset)
		}
		if source.NextOffset <= offset {
			t.Fatal("source pagination stalled at", offset)
		}
		offset = source.NextOffset
	}
	if received.String() != content {
		t.Fatal("source pages lost original bytes")
	}
}

func TestSupervisionHistoryKeepsOlderActiveSessionVisible(t *testing.T) {
	ctx := context.Background()
	s, project, task, active, now := supervisionFixture(t, defaultSupervisionBudget())
	active = startSupervisionForTest(t, s, active.ID, now)
	var oldest supervisionSession
	for i := 1; i <= 101; i++ {
		item, err := s.createSupervisionDraft(ctx, project.ID, []string{task}, active.SchedulerAgentID, active.Budget)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `update supervision_sessions set created_at=? where id=?`, now.Add(time.Duration(i)*time.Minute), item.ID); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			oldest = item
		}
	}
	load := func(query string) []supervisionSession {
		t.Helper()
		rr := supervisionRequestForTest(s, "GET", "/api/projects/"+project.ID+"/supervision"+query, "", "")
		var sessions []supervisionSession
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &sessions) != nil {
			t.Fatal(rr.Code, rr.Body.String())
		}
		return sessions
	}
	first := load("")
	if len(first) != 101 || first[0].ID != active.ID {
		t.Fatal("active session absent from the first page", len(first))
	}
	if history := load("?before=" + first[100].ID); len(history) != 1 || history[0].ID != oldest.ID {
		t.Fatal("history skipped the oldest draft", history)
	}
	if _, err := s.db.ExecContext(ctx, `update supervision_sessions set state='stopped' where id=?; update workspace_admissions set state='releasing' where id=?`, active.ID, active.AdmissionID); err != nil {
		t.Fatal(err)
	}
	if releasing := load(""); len(releasing) != 101 || releasing[0].ID != active.ID || !releasing[0].WorkspaceHeld || releasing[0].State != "stopped" {
		t.Fatal("session still handing back the workspace vanished from the first page")
	}
	if _, err := s.db.ExecContext(ctx, `delete from supervision_sessions where id=?`, first[100].ID); err != nil {
		t.Fatal(err)
	}
	cursor := url.Values{"before": {first[100].ID}, "beforeAt": {first[100].CreatedAt.Format(time.RFC3339Nano)}}
	if history := load("?" + cursor.Encode()); len(history) != 1 || history[0].ID != oldest.ID {
		t.Fatal("deleting the page boundary hid remaining history", history)
	}
}

func TestSupervisionMobileRelayScopesSessionAndReplaysWrites(t *testing.T) {
	s, project, task, _, now := supervisionFixture(t, defaultSupervisionBudget())
	op := s.remoteSupervisionOperations()["supervision.create"]
	input := fmt.Sprintf(`{"requestKey":"mobile-create","input":{"taskIds":[%q],"schedulerAgentId":"codex"}}`, task)
	create := func() supervisionSession {
		t.Helper()
		status, raw := invokeLocalHandler(context.Background(), op.Method, "/api/projects/"+project.ID+"/supervision", project.ID, "", "", op.Handle, json.RawMessage(input))
		var ss supervisionSession
		if status != 201 || json.Unmarshal(raw, &ss) != nil {
			t.Fatal(status, string(raw))
		}
		return ss
	}
	first := create()
	if second := create(); first.ID == "" || first.ID != second.ID {
		t.Fatal("mobile write replay created another session")
	}
	op = s.remoteSupervisionOperations()["supervision.status"]
	for _, check := range []struct {
		project string
		status  int
	}{{project.ID, 200}, {"another-project", 404}} {
		status, raw := invokeLocalHandler(context.Background(), op.Method, "/api/supervision/"+first.ID, check.project, "", "", op.Handle, nil, "supervisionID", first.ID)
		if status != check.status {
			t.Fatal(status, string(raw))
		}
	}
	if _, err := s.db.Exec(`insert into supervision_questions(id,session_id,task_id,question,expired,created_at) values ('expired-question',?,?,?,1,?)`, first.ID, task, "旧问题", now); err != nil {
		t.Fatal(err)
	}
	op = s.remoteSupervisionOperations()["supervision.answer"]
	path := "/api/supervision/" + first.ID + "/questions/expired-question/answer"
	for attempt := range 2 {
		status, raw := invokeLocalHandler(context.Background(), op.Method, path, project.ID, "", "", op.Handle,
			json.RawMessage(`{"requestKey":"mobile-answer","input":{"answer":"确认"}}`), "supervisionID", first.ID, "questionID", "expired-question")
		if status != 202 || !strings.Contains(string(raw), `"late":true`) {
			t.Fatalf("attempt %d: %d %s", attempt, status, raw)
		}
	}
}

func TestSupervisionMobileStatusFitsRelayWithLongQuestions(t *testing.T) {
	s, project, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	question := strings.Repeat("<", 8000)
	for i := range 20 {
		if _, err := s.db.Exec(`insert into supervision_questions(id,session_id,task_id,question,created_at,requirements_snapshot) values (?,?, '',?,?,'{}')`, fmt.Sprint(i), ss.ID, question, now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	op := s.remoteSupervisionOperations()["supervision.status"]
	status, raw := invokeLocalHandler(context.Background(), op.Method, "/api/supervision/"+ss.ID, project.ID, "", "", op.Handle, nil, "supervisionID", ss.ID)
	var payload struct{ Questions []map[string]string }
	if status != 200 || json.Unmarshal(raw, &payload) != nil || len(raw) >= op.MaxBytes || len(payload.Questions) == 0 || len(payload.Questions) == 20 {
		t.Fatalf("unexpected question response: status %d, %d bytes, %d questions", status, len(raw), len(payload.Questions))
	}
	if first := payload.Questions[0]; first["id"] != "0" || first["question"] != question {
		t.Fatal("the oldest question is no longer available in full")
	}
}

func TestSupervisionMobileRelayDeletesSessionWithoutDeletingTask(t *testing.T) {
	ctx := context.Background()
	s, project, taskID, draft, now := supervisionFixture(t, defaultSupervisionBudget())
	send := func(projectID, op, params string, want int) json.RawMessage {
		t.Helper()
		body := fmt.Sprintf(`{"projectId":%q,"op":%q,"params":%s}`, projectID, op, params)
		status, raw := invokeLocalHandler(ctx, http.MethodPost, "/api/relay/rpc", "", "", "", s.relayRPCRequest, json.RawMessage(body))
		var reply rpcResponse
		if status != http.StatusOK || json.Unmarshal(raw, &reply) != nil || reply.Status != want || reply.OK != (want < 400) {
			t.Fatalf("%s: got HTTP %d %s, want RPC %d", op, status, raw, want)
		}
		return reply.Data
	}
	deleteParams := func(version int64) string {
		return fmt.Sprintf(`{"supervisionID":%q,"stateVersion":%q}`, draft.ID, fmt.Sprint(version))
	}
	send("another-project", "supervision.delete", deleteParams(draft.StateVersion), http.StatusNotFound)
	running := startSupervisionForTest(t, s, draft.ID, now)
	send(project.ID, "supervision.delete", deleteParams(running.StateVersion), http.StatusConflict)
	if err := s.requestSupervisionControl(ctx, draft.ID, running.StateVersion, "stop", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.settleSupervisionControl(ctx, draft.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	stopped := supervisionSessionForTest(t, s, draft.ID)
	send(project.ID, "supervision.delete", deleteParams(running.StateVersion), http.StatusConflict)
	send(project.ID, "supervision.delete", deleteParams(stopped.StateVersion), http.StatusNoContent)
	send(project.ID, "supervision.status", fmt.Sprintf(`{"supervisionID":%q}`, draft.ID), http.StatusNotFound)
	var sessions []supervisionSession
	raw := send(project.ID, "supervision.list", `{}`, http.StatusOK)
	if err := json.Unmarshal(raw, &sessions); err != nil || len(sessions) != 0 {
		t.Fatalf("deleted session remained in list: %s (%v)", raw, err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `select count(*) from tasks where id=?`, taskID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("task was removed: %d (%v)", count, err)
	}
}

func TestSupervisionMobilePreviewKeepsStructuredSummary(t *testing.T) {
	payload := string(mustJSON(map[string]string{"summary": "正文已核对", "details": strings.Repeat("x", 10000)}))
	if got := compactSupervisionProcessMessage("```json\n"+payload+"\n```", "assistant"); got != "正文已核对" {
		t.Fatal(got)
	}
	if got := supervisionProcessPreview(strings.Repeat("汉", 300)); len(got) > 768 || !utf8.ValidString(got) {
		t.Fatal("preview exceeded its byte budget or split UTF-8")
	}
	if got := compactSupervisionProcessMessage(`{"verdict":"pass","summary":"正文已核对"}`, "assistant"); got != "Agent 审查结论 · 通过\n正文已核对" {
		t.Fatal(got)
	}
}

func TestSupervisionResultKeepsOlderTaskDisposition(t *testing.T) {
	ctx := context.Background()
	s, project, taskID, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ss.State = "failed"
	if _, err := tx.ExecContext(ctx, `update supervision_sessions set state=? where id=?; update supervision_tasks set phase='unresolved' where session_id=? and task_id=?`, ss.State, ss.ID, ss.ID, taskID); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"旧原因", "外部签名数据未交付"} {
		if err := appendSupervisionEventTx(ctx, tx, &ss, "task.disposition", map[string]string{"taskId": taskID, "disposition": "unresolved", "reason": reason}, now); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 151; i++ {
		if err := appendSupervisionEventTx(ctx, tx, &ss, "test", nil, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, handler := range []struct {
		name   string
		handle func(http.ResponseWriter, *http.Request)
	}{{"desktop", s.supervisionDetailHTTP}, {"mobile", s.remoteSupervisionOperations()["supervision.status"].Handle}} {
		t.Run(handler.name, func(t *testing.T) {
			status, raw := invokeLocalHandler(ctx, "GET", "/api/supervision/"+ss.ID, project.ID, "", "", handler.handle, nil, "supervisionID", ss.ID)
			var payload struct{ Result supervisionResult }
			if status != 200 || json.Unmarshal(raw, &payload) != nil {
				t.Fatal(status, string(raw))
			}
			result := payload.Result
			if result.Total != 1 || result.Completed != 0 || len(result.Issues) != 1 || result.Issues[0].Reason != "外部签名数据未交付" {
				t.Fatalf("unexpected result: %+v", result)
			}
		})
	}
}

func TestSupervisionPageDetailKeepsDiagnosticsWithoutRepeatedEditBodies(t *testing.T) {
	ctx := context.Background()
	s, _, taskID, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	body := strings.Repeat("source line\n", 100000)
	result := map[string]string{"content": body}
	if _, err := s.db.Exec(`insert into supervision_decisions(id,session_id,expected_state_version,basis_seq,lease_epoch,state,created_at) values ('edit-decision',?,1,0,0,'applied',?);
		insert into supervision_work_items(id,session_id,decision_id,task_id,role,execution_id,state,lease_epoch,admission_epoch,budget_class,turn_state,created_at)
			values ('edit-work',?,'edit-decision',?,'implementation','edit-execution','quiescent',0,0,'work','consumed',?);
		insert into supervision_role_jobs(execution_id,session_id,task_id,kind,requirements_revision,plan_revision,input_revision,spec,state,result,error,created_at)
			values ('edit-execution',?,?,'implementation',1,1,'before','{}','failed',?,'写入前校验失败',?)`,
		ss.ID, now, ss.ID, taskID, now, ss.ID, taskID, string(mustJSON(result)), now); err != nil {
		t.Fatal(err)
	}
	if err := s.withSupervisionRuntimeTx(ctx, ss.ID, now, func(tx *sql.Tx, _ map[string]WorkspaceAdmission, session *supervisionSession) error {
		return appendSupervisionEventTx(ctx, tx, session, "work_item.completed", result, now)
	}); err != nil {
		t.Fatal(err)
	}
	read := func(query string) []byte {
		t.Helper()
		response := supervisionRequestForTest(s, http.MethodGet, "/api/supervision/"+ss.ID+query, "", "")
		if response.Code != http.StatusOK {
			t.Fatalf("detail %s: %d %s", query, response.Code, response.Body.String())
		}
		return response.Body.Bytes()
	}
	full := read("")
	if len(full) < 2*len(body) {
		t.Fatal("full detail stopped returning original job and event")
	}
	page := read("?view=page")
	var detail struct{ Jobs []supervisionRoleJob }
	if err := json.Unmarshal(page, &detail); err != nil || len(page) > 16<<10 || len(detail.Jobs) != 1 || detail.Jobs[0].Error != "写入前校验失败" {
		t.Fatalf("page detail lost the diagnostic or repeated the edit body: %d bytes, %v", len(page), err)
	}
}

func TestSupervisionStorageRevisionIndexBackfillsExistingSnapshots(t *testing.T) {
	ctx := context.Background()
	s, project, _, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	writeSupervisionSourceForTest(t, project.Path, "source.go", strings.Repeat("// source\n", 1024))
	ss = startSupervisionForTest(t, s, ss.ID, now)
	if _, err := s.captureSupervisionProjectContext(ctx, ss.ID, ss.StateVersion); err != nil {
		t.Fatal(err)
	}
	before, err := supervisionStoredBytes(ctx, s.db, ss.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `delete from supervision_revision_members`); err != nil {
		t.Fatal(err)
	}
	withoutBlobs, err := supervisionStoredBytes(ctx, s.db, ss.ID)
	if err != nil || withoutBlobs >= before {
		t.Fatalf("fixture has no indexed blobs: %d/%d, %v", withoutBlobs, before, err)
	}
	if err := s.migrateSupervisionContext(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := supervisionStoredBytes(ctx, s.db, ss.ID)
	if err != nil || after != before {
		t.Fatalf("migration changed accounted storage: %d/%d, %v", after, before, err)
	}
}
