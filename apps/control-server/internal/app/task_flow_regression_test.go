package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func taskFlowRequest(t *testing.T, s *Server, method, path, body string, status int) string {
	t.Helper()
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	if w.Code != status {
		t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	return w.Body.String()
}

func TestTaskFlowPartialUpdateAndStaleDispatch(t *testing.T) {
	s, p, c := seedTaskConversation(t)
	ctx := context.Background()
	insertTransferTask(t, s, p, "pin", "精炼标题", "旧说明", taskTodo, 1)
	taskFlowRequest(t, s, "PATCH", "/api/tasks/pin", `{"position":2}`, 200)
	before, err := s.taskByID(ctx, "pin")
	if err != nil || before.Title != "精炼标题" || before.Position != 2 {
		t.Fatalf("reorder overwrote title: %+v, %v", before, err)
	}
	taskFlowRequest(t, s, "PATCH", "/api/tasks/pin", `{"description":"新说明","priority":"urgent","expected":{"description":"旧说明","priority":"normal"}}`, 200)
	taskFlowRequest(t, s, "PATCH", "/api/tasks/pin", `{"pinned":true}`, 200)
	taskFlowRequest(t, s, "PATCH", "/api/tasks/pin", `{"description":"过期编辑","expected":{"description":"旧说明","priority":"normal"}}`, 409)
	current, err := s.taskByID(ctx, "pin")
	if err != nil || !current.Pinned || current.Priority != "urgent" || current.Description != "新说明" || current.Position != 2 {
		t.Fatalf("pin overwrote newer edit: %+v, %v", current, err)
	}
	taskFlowRequest(t, s, "POST", "/api/tasks/pin/dispatch", `{"expectedDescription":"旧说明"}`, 409)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run := TaskRun{TaskID: "pin", ConversationID: c, PromptSnapshot: before.Description}
	conversation := Conversation{ID: c, ProjectID: p}
	if err := s.validateTaskDispatchTx(ctx, tx, run, conversation); err == nil || !strings.Contains(err.Error(), "任务说明") {
		t.Fatalf("stale prompt accepted: %v", err)
	}
	run.PromptSnapshot = current.Description
	if err := s.validateTaskDispatchTx(ctx, tx, run, conversation); err != nil {
		t.Fatal(err)
	}
}

func TestTaskFlowDispatchTargetExcludesScheduledHistory(t *testing.T) {
	s, p, c := seedTaskConversation(t)
	insertTransferTask(t, s, p, "dispatch", "检查", "检查", taskTodo, 1)
	now := time.Now().UTC()
	if _, err := s.db.Exec(`insert into conversations (id,project_id,claude_session_id,status,is_current,created_at,last_activity_at,origin)
 values('readonly',?,'schedule-session','idle',0,?,?,'scheduled')`, p, now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// 没有 agent_session_id 的旧会话以 permission_mode 为准。
	if _, err := s.db.Exec(`update conversations set permission_mode='full_control',execution_policy='approval_required',agent_session_id='' where id=?`, c); err != nil {
		t.Fatal(err)
	}
	body := taskFlowRequest(t, s, "GET", "/api/tasks/dispatch?dispatchTarget=true", "", 200)
	var detail TaskDetail
	if err := json.Unmarshal([]byte(body), &detail); err != nil {
		t.Fatal(err)
	}
	target := detail.DispatchTarget
	if target == nil || target.ConversationID != c || target.Path == "" || target.Policy != "full_control" {
		t.Fatalf("wrong target: %+v", target)
	}
	target.Path += "-changed"
	response := taskFlowRequest(t, s, "POST", "/api/tasks/dispatch/dispatch", string(mustJSON(taskDispatchInput{ConversationID: c, ConfirmedTarget: target})), 409)
	if !strings.Contains(response, "目标会话") {
		t.Fatalf("unexpected dispatch failure: %s", response)
	}
	assertTaskStatus(t, s, "dispatch", taskTodo)
}

func TestTaskFlowReviewNoteAppliesOnlyToCurrentRound(t *testing.T) {
	s, p, c := seedTaskConversation(t)
	ctx := context.Background()
	insertTransferTask(t, s, p, "review", "测试", "检查页面", taskAwaitingReview, 1)
	taskFlowRequest(t, s, "POST", "/api/tasks/review/review", `{"action":"request_changes","note":"补充断线测试"}`, 200)
	taskFlowRequest(t, s, "PATCH", "/api/tasks/review", `{"pinned":true}`, 200)
	var detail TaskDetail
	if err := json.Unmarshal([]byte(taskFlowRequest(t, s, "GET", "/api/tasks/review", "", 200)), &detail); err != nil || detail.ReviewNote != "补充断线测试" {
		t.Fatalf("missing change request: %q %v", detail.ReviewNote, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run := TaskRun{TaskID: detail.ID, ConversationID: c, PromptSnapshot: taskPrompt(detail.Task, detail.ReviewNote), reviewNote: detail.ReviewNote}
	conversation := Conversation{ID: c, ProjectID: p}
	if !strings.Contains(run.PromptSnapshot, detail.ReviewNote) || taskPrompt(detail.Task, "") != detail.Description {
		t.Fatal("review note must be opt-in")
	}
	if err := s.validateTaskDispatchTx(ctx, tx, run, conversation); err != nil {
		t.Fatal(err)
	}
	if err := s.recordTaskEventTx(ctx, tx, detail.ID, "", "task.dispatched", map[string]string{}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.validateTaskDispatchTx(ctx, tx, run, conversation); err == nil {
		t.Fatal("previous change request reused")
	}
}

func TestTaskFlowScheduledRetriesDoNotStarveOtherProjects(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(t)
	s.runner = runnerFunc(func(_ context.Context, _ AgentRunRequest, sink AgentRunSink) error {
		sink.AssistantText("scheduled output", "")
		return nil
	})
	s.runnerRegistry.register(s.localRunnerID(), s.runner, s.localRunnerMeta())
	first := seedScheduledTaskProject(t, s)
	second := newTaskTransferProject(t, s, "project-two")
	release, ok := s.acquireProjectWorkspace(first, "holder")
	if !ok {
		t.Fatal("workspace hold failed")
	}
	defer release()
	now := time.Now().UTC()
	var lastID string
	for i := 0; i <= 32; i++ {
		project := first
		if i == 32 {
			project = second
		}
		task := scheduledTestTask(project, fmt.Sprintf("task-%02d", i), "check", now)
		if err := s.insertScheduledTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		run, err := s.enqueueScheduledTaskRun(ctx, task, now.Add(time.Duration(i)*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		lastID = run.ID
	}
	s.runDueScheduledTasks(ctx, now.Add(time.Second))
	s.runDueScheduledTasks(ctx, now.Add(30*time.Second))
	last, err := s.scheduledTaskRunByID(ctx, lastID)
	if err != nil || last.RunID == "" || last.ConversationID == "" {
		t.Fatalf("free project did not start: %+v, %v", last, err)
	}
}

func TestTaskFlowOfflineSkillScanPreservesSelection(t *testing.T) {
	s, p, _ := seedTaskConversation(t)
	if _, err := s.db.Exec("update projects set runner='ssh-test-offline',runner_id='ssh-test-offline' where id=?", p); err != nil {
		t.Fatal(err)
	}
	task := scheduledTestTask(p, "offline", "title", time.Now().UTC())
	task.Skills = []string{"code-check"}
	if err := s.insertScheduledTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	url := "/api/projects/" + p + "/skills?agentId=claude-code"
	result := taskFlowRequest(t, s, "GET", url+"&includeStatus=true", "", 200)
	if !strings.Contains(result, `"status":"failed"`) {
		t.Fatalf("scan failure not visible: %s", result)
	}
	body := `{"title":"rename","prompt":"Check","skills":["code-check"],"agentId":"claude-code","permissionMode":"approval_required","scheduleType":"daily","timezone":"UTC","timeOfDay":"09:00","enabled":true}`
	taskFlowRequest(t, s, "PATCH", "/api/scheduled-tasks/offline", body, 503)
	next, err := s.scheduledTaskByID(context.Background(), task.ID)
	if err != nil || len(next.Skills) != 1 || next.Skills[0] != "code-check" {
		t.Fatalf("saved skills lost: %+v, %v", next, err)
	}
	taskFlowRequest(t, s, "PATCH", "/api/scheduled-tasks/offline", strings.Replace(body, `["code-check"]`, "[]", 1), 200)
}

func TestTaskFlowSchedulePayloads(t *testing.T) {
	s, p, _ := seedTaskConversation(t)
	for _, fields := range []string{
		`"scheduleType":"daily","timeOfDay":"09:00"`,
		`"scheduleType":"weekly","timeOfDay":"09:00","weekdays":[1,2,3,4,5]`,
		fmt.Sprintf(`"scheduleType":"once","runAt":"%s"`, time.Now().UTC().Add(24*time.Hour).Format("2006-01-02T15:04")),
	} {
		body := `{"title":"检查","prompt":"检查","skills":[],"agentId":"claude-code","permissionMode":"approval_required","timezone":"UTC","enabled":true,` + fields + "}"
		response := taskFlowRequest(t, s, "POST", "/api/projects/"+p+"/scheduled-tasks", body, 201)
		var saved ScheduledTask
		if err := json.Unmarshal([]byte(response), &saved); err != nil || saved.ID == "" {
			t.Fatalf("invalid schedule response: %s, %v", response, err)
		}
		taskFlowRequest(t, s, "PATCH", "/api/scheduled-tasks/"+saved.ID, body, 200)
	}
}

func TestTaskFlowMixedShortcutReorder(t *testing.T) {
	s, p, _ := seedTaskConversation(t)
	now := time.Now().UTC()
	for i, kind := range []string{"prompt", "snippet"} {
		action := "run"
		if kind == "snippet" {
			action = "fill"
		}
		if _, err := s.db.Exec(`insert into shortcuts (id,name,description,kind,template,scope,default_action,group_name,pinned,enabled,sort_order,created_at,updated_at)
 values (?,?,?,?,?,'local',?,'',1,?,?,?,?)`, kind, kind, "", kind, kind, action, i, i, now, now); err != nil {
			t.Fatal(err)
		}
	}
	base := "/api/projects/" + p + "/shortcuts"
	taskFlowRequest(t, s, "PUT", base+"/reorder", `{"kind":"prompt","orderedIds":["snippet","prompt"]}`, 200)
	var list []Shortcut
	if err := json.Unmarshal([]byte(taskFlowRequest(t, s, "GET", base+"?includeDisabled=true", "", 200)), &list); err != nil || len(list) != 2 || list[0].ID != "snippet" || list[0].DefaultAction != "fill" || list[1].Enabled {
		t.Fatalf("reorder did not persist: %+v, %v", list, err)
	}
}

func TestTaskFlowInsightConversionBindsToConfirmedRevision(t *testing.T) {
	s, p, _ := seedTaskConversation(t)
	now := time.Now().UTC()
	if _, err := s.db.Exec("insert into project_insight_scans(id,project_id,status,created_at) values ('s',?,'completed',?)", p, now); err != nil {
		t.Fatal(err)
	}
	add := func(id string) {
		if _, err := s.db.Exec(`insert into project_insights(id,project_id,scan_id,type,severity,title,summary,fingerprint,created_at,updated_at)
 values (?,?,'s','bug','high',?,'详情',?,?,?)`, id, p, id, insightFingerprint(id, "详情"), now, now); err != nil {
			t.Fatal(err)
		}
	}
	confirm := func() string {
		_, revision, err := insightOpenRevision(context.Background(), s.db, p)
		if err != nil {
			t.Fatal(err)
		}
		return string(mustJSON(map[string]string{"expectedOpenRevision": revision}))
	}
	add("确认的任务")
	before := confirm()
	add("后增加的任务")
	path := "/api/projects/" + p + "/insights/to-task"
	taskFlowRequest(t, s, "POST", path, before, 409)
	var count, remaining int
	if err := s.db.QueryRow("select count(*),(select count(*) from project_insights) from tasks").Scan(&count, &remaining); err != nil || count != 0 || remaining != 2 {
		t.Fatalf("stale selection touched rows: %d tasks, %d remaining, %v", count, remaining, err)
	}
	result := taskFlowRequest(t, s, "POST", path, confirm(), 201)
	if !strings.Contains(result, `"created":2`) {
		t.Fatalf("reconfirmed selection not converted: %s", result)
	}
}

func TestTaskFlowImportDoesNotReuseCancelledPrerequisite(t *testing.T) {
	for _, test := range []struct{ name, source, available string }{
		{"only cancelled", taskTodo, ""}, {"also active", taskTodo, "active"}, {"already satisfied", taskDone, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, p, _ := seedTaskConversation(t)
			insertTransferTask(t, s, p, "cancelled", "前置", "前置", taskCancelled, 1)
			if test.available != "" {
				insertTransferTask(t, s, p, test.available, "前置", "前置", taskTodo, 2)
			}
			body := fmt.Sprintf(`{"format":"milevia.tasks","version":1,"tasks":[{"key":"a","description":"前置","status":"%s"},{"key":"b","description":"后继","dependsOn":["a"]}]}`, test.source)
			taskFlowRequest(t, s, "POST", "/api/projects/"+p+"/tasks/import", body, 200)
			var id string
			if err := s.db.QueryRow("select id from tasks where description='后继'").Scan(&id); err != nil {
				t.Fatal(err)
			}
			task, err := s.taskByID(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if test.source == taskDone {
				if len(task.BlockedBy) != 0 {
					t.Fatalf("unexpected blocker: %+v", task.BlockedBy)
				}
			} else if len(task.BlockedBy) != 1 || task.BlockedBy[0].Status != taskTodo || (test.available != "" && task.BlockedBy[0].TaskID != test.available) {
				t.Fatalf("wrong blocker: %+v", task.BlockedBy)
			}
		})
	}
}
