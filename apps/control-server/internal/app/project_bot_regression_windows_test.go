//go:build windows

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func projectBotPendingResult(t *testing.T, command string) (*Server, projectBotAssignment) {
	t.Helper()
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "修正组件行为", RequestID: "goal"})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`insert into project_bot_tasks(id,assignment_id,title,instruction,kind,state)
values('goal-task',?,'组件','检查组件行为','code','review')`, a.ID); err != nil {
		t.Fatal(err)
	}
	c, err := prepareProjectBotCandidate(ctx, tx, a, "goal-task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`insert into project_bot_candidate_files(candidate_id,path_key,path,contents,deleted,executable)
values(?,'component.txt','component.txt',?,0,0)`, c.ID, []byte("updated component\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at)
values('goal-check',?,0,?,1,'passed','goal-batch',0,1,'goal-container',CURRENT_TIMESTAMP)`, c.ID, command); err != nil {
		t.Fatal(err)
	}
	a.work = false
	if _, err := acceptProjectBotCandidate(ctx, tx, a, "goal-task"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("update project_bot_assignments set coord=0,work=0 where id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return s, a
}

func TestProjectBotFinalReviewSurvivesConcurrentChat(t *testing.T) {
	for _, scenario := range []struct {
		name, message string
		progressOnly  bool
	}{
		{"progress", "做到哪了", true},
		{"new instruction", "先核对断网恢复", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			s, a := projectBotPendingResult(t, `{"program":"node","args":["component-check.cjs"]}`)
			final := claimProjectBotRegressionTurn(t, s)
			if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: scenario.message, RequestID: "concurrent-chat"}); err != nil {
				t.Fatal(err)
			}
			chat := claimProjectBotRegressionTurn(t, s)
			if !chat.chat() {
				t.Fatal("expected chat turn")
			}
			confirm := func(turn projectBotTurn) error {
				b := projectBotBridge{server: s, turn: turn}
				_, err := b.applyTool(ctx, "confirm_goal", "", "当前版本的组件断言通过", "goal-task", 0, "", nil)
				return err
			}
			err := confirm(final)
			if (err == nil) != scenario.progressOnly {
				t.Fatalf("confirm with concurrent %s: %v", scenario.name, err)
			}
			finishProjectBotRegressionTurn(t, s, final, nil)
			finishProjectBotRegressionTurn(t, s, chat, nil)
			if !scenario.progressOnly {
				fresh := claimProjectBotRegressionTurn(t, s)
				if fresh.chat() || !fresh.AllowWork || fresh.TaskID != "" {
					t.Fatalf("latest message did not preserve the final review: %+v", fresh)
				}
				if err := confirm(fresh); err != nil {
					t.Fatal(err)
				}
				finishProjectBotRegressionTurn(t, s, fresh, nil)
			}
			if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
				t.Fatalf("confirmed review scheduled again: %+v %v", next, err)
			}
		})
	}
}

func TestProjectBotApplyRequiresFinalReview(t *testing.T) {
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"node","args":["component-check.cjs"]}`)
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "应用成果", RequestID: "apply"}); err != nil {
		t.Fatal(err)
	}
	chat := claimProjectBotRegressionTurn(t, s)
	if !chat.chat() {
		t.Fatal("expected chat turn")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	b := projectBotBridge{server: s, turn: chat}
	if err := b.validateProjectBotApplication(ctx, tx, chat.Assignment, chat.ChatThrough, false); err != nil {
		t.Fatalf("unconfirmed candidate could not be previewed: %v", err)
	}
	if err := b.validateProjectBotApplication(ctx, tx, chat.Assignment, chat.ChatThrough, true); err == nil || !strings.Contains(err.Error(), "尚未完成验收") {
		t.Fatalf("accepted application before final review: %v", err)
	}
	if reply, err := shareProjectBotResults(ctx, tx, chat.Assignment); err != nil || !strings.Contains(reply, "候选可下载") {
		t.Fatalf("candidate download unavailable or mislabeled: %q %v", reply, err)
	}
	if _, err := confirmProjectBotGoal(ctx, tx, chat.Assignment, "goal-task", "review", "组件断言通过"); err != nil {
		t.Fatal(err)
	}
	if err := b.validateProjectBotApplication(ctx, tx, chat.Assignment, chat.ChatThrough, true); err != nil {
		t.Fatalf("accepted result could not be applied: %v", err)
	}
}

func TestProjectBotReopenedTaskKeepsResultPending(t *testing.T) {
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"node","args":["component-check.cjs"]}`)
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "重新核对组件验收", RequestID: "reopen"}); err != nil {
		t.Fatal(err)
	}
	chat := claimProjectBotRegressionTurn(t, s)
	b := projectBotBridge{server: s, turn: chat}
	if _, err := b.applyChatTool(ctx, "update_task", projectBotChatAction{TaskID: "goal-task", MessageID: chat.ChatThrough, Text: "核对新的组件行为"}); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	a, err = loadProjectBotAssignment(ctx, tx, a.ProjectID, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := loadProjectBotDetail(ctx, tx, a)
	if err != nil || detail.ResultDeliverable || len(detail.GoalReview) != 0 {
		t.Fatalf("reopened task was not reported as a candidate: %+v %v", detail, err)
	}
}

func TestProjectBotExitOnlyCommandCannotProveGoal(t *testing.T) {
	ctx := context.Background()
	s, _ := projectBotPendingResult(t, `{"program":"cmd","args":["/c","exit 0"]}`)
	final := claimProjectBotRegressionTurn(t, s)
	b := projectBotBridge{server: s, turn: final}
	command := projectBotCheckCommand{Program: "cmd", Args: []string{"/c", "exit /b 0"}}
	if state, output := b.runCandidateCommand(ctx, nil, command, ""); state != "failed" || !strings.Contains(output, "未执行检查") {
		t.Fatalf("exit-only command: %q %q", state, output)
	}
	if _, err := b.applyTool(ctx, "confirm_goal", "", "组件通过", "goal-task", 0, "", nil); err == nil || !strings.Contains(err.Error(), "独立证据") {
		t.Fatalf("legacy exit-only receipt served as proof: %v", err)
	}
}

func TestProjectBotCargoLaunchFailureIsAnEnvironmentBlocker(t *testing.T) {
	launch := "error: could not execute process `C:\\temp\\runtime\\bin\\rustc.exe -vV` (never executed)\r\n\r\nCaused by:\r\n  拒绝访问。 (os error 5)"
	if reason := projectBotCargoEnvironmentFailure(launch); !strings.Contains(reason, "测试尚未执行") {
		t.Fatalf("expected Rust toolchain blocker, got %q", reason)
	}
	if reason := projectBotCargoEnvironmentFailure("test failed: accessing a fixture returned (os error 5)"); reason != "" {
		t.Fatalf("project test failure was misclassified: %s", reason)
	}
}

func TestProjectBotGoNullDeviceBlocker(t *testing.T) {
	if !projectBotGoNullDeviceBlocked("go: error obtaining buildID for go tool compile: open NUL: Access is denied.\r\n") {
		t.Fatal("Go bootstrap NUL failure should block on the environment")
	}
	if projectBotGoNullDeviceBlocked("a project test failed while opening NUL: Access is denied.") {
		t.Fatal("a project test failure should retain its own diagnosis")
	}
}

func TestProjectBotClaudePluginInventoryTracksExecutable(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "claude.exe")
	if err := os.WriteFile(binary, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(binary)
	if err != nil {
		t.Fatal(err)
	}
	projectBotClaudePluginCache.Lock()
	projectBotClaudePluginCache.entries[binary] = projectBotClaudeInstallation{
		file: info, plugins: []string{"fixture@local"},
	}
	projectBotClaudePluginCache.Unlock()
	t.Cleanup(func() { forgetProjectBotClaudePlugins(binary) })
	settings, err := projectBotClaudeSettings(context.Background(), binary, root, nil)
	if err != nil || !strings.Contains(settings, `"fixture@local":false`) {
		t.Fatalf("expected the cached inventory without a version process: %q, %v", settings, err)
	}
	if err := os.WriteFile(binary, []byte("different installed bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := projectBotClaudeSettings(context.Background(), binary, root, nil); err == nil {
		t.Fatal("a replaced program reused the old inventory")
	}
}

func TestProjectBotEmptyReviewKeepsVersionAndEvidence(t *testing.T) {
	for _, mode := range []string{"baseline", "empty overlay", "unchanged overlay"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			var s *Server
			var a projectBotAssignment
			var err error
			if mode == "baseline" {
				s = projectBotTestServer(t, t.TempDir())
				a, err = s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "核对现有组件", RequestID: "baseline"})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				s, a = projectBotPendingResult(t, `{"program":"cmd","args":["/c","exit 0"]}`)
			}
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			a, err = loadProjectBotAssignment(ctx, tx, a.ProjectID, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			a.work = false
			if _, err := tx.Exec(`insert into project_bot_tasks(id,assignment_id,title,instruction,kind,state)
values('same-result',?,'核对现有行为','检查现有行为','code','review')`, a.ID); err != nil {
				t.Fatal(err)
			}
			c, err := prepareProjectBotCandidate(ctx, tx, a, "same-result")
			if err != nil {
				t.Fatal(err)
			}
			if mode == "unchanged overlay" {
				if _, err := tx.Exec(`insert into project_bot_candidate_files(candidate_id,path_key,path,contents,deleted,executable)
select ?,path_key,path,contents,deleted,executable from project_bot_result_files where assignment_id=? and version=?`, c.ID, a.ID, a.Result); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := tx.Exec(`insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at)
values('same-check',?,0,'{"program":"node","args":["behavior.cjs"]}',1,'passed','same-batch',0,1,'same-container',CURRENT_TIMESTAMP),
('unreviewed-check',?,0,'{"program":"node","args":["worker.cjs"]}',0,'passed','worker-batch',0,1,'worker-container',CURRENT_TIMESTAMP),
('incomplete-check',?,0,'{"program":"node","args":["incomplete.cjs"]}',1,'passed','incomplete-batch',0,2,'incomplete-container',CURRENT_TIMESTAMP),
('superseded-check',?,0,'{"program":"node","args":["stale.cjs"]}',1,'passed','stale-batch',0,1,'stale-container',CURRENT_TIMESTAMP),
('latest-failure',?,0,'{"program":"node","args":["stale.cjs"]}',1,'failed','failed-batch',0,1,'failed-container',CURRENT_TIMESTAMP),
('supplemental-check',?,0,'{"program":"node","args":["supplemental.cjs"]}',1,'passed','supplemental-batch',0,1,'supplemental-container',CURRENT_TIMESTAMP)`,
				c.ID, c.ID, c.ID, c.ID, c.ID, c.ID); err != nil {
				t.Fatal(err)
			}
			if reply, err := acceptProjectBotCandidate(ctx, tx, a, "same-result"); err != nil || !strings.Contains(reply, "没有新增补丁") {
				t.Fatalf("adopt no-op: %q %v", reply, err)
			}
			var version, adoptions, checkedVersion int
			if err := tx.QueryRow(`select a.result_version,(select count(*) from project_bot_adoptions where assignment_id=a.id),
(select result_version from project_bot_checks where id='same-check') from project_bot_assignments a where a.id=?`, a.ID).Scan(&version, &adoptions, &checkedVersion); err != nil {
				t.Fatal(err)
			}
			if int64(version) != a.Result || adoptions != version || checkedVersion != version {
				t.Fatalf("version=%d adoptions=%d evidence version=%d want %d", version, adoptions, checkedVersion, a.Result)
			}
			var retained string
			if err := tx.QueryRow(`select group_concat(id) from (
select id from project_bot_checks where candidate_id=? and result_version is not null order by rowid
)`, c.ID).Scan(&retained); err != nil || retained != "same-check,supplemental-check" {
				t.Fatalf("expected both complete reviewer passes only, got %q %v", retained, err)
			}
			if version > 0 {
				goals, err := loadProjectBotGoals(ctx, tx, a)
				if err != nil || !slices.ContainsFunc(goals, func(goal projectBotGoalItem) bool {
					return goal.TaskID == "same-result" && slices.Contains(goal.Proofs, "same-check")
				}) {
					t.Fatalf("no-op review evidence missing: %+v %v", goals, err)
				}
			}
		})
	}
}

func TestProjectBotNewRequestTakesPrecedenceOverResultReview(t *testing.T) {
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"node","args":["component-check.cjs"]}`)
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "code", Text: "新增第二项组件功能", RequestID: "next-code"}); err != nil {
		t.Fatal(err)
	}
	turn := claimProjectBotRegressionTurn(t, s)
	if turn.GoalReview || !turn.AllowWork || turn.TaskID != "" {
		t.Fatalf("new request did not reach the planner: %+v", turn)
	}
	bridge := projectBotBridge{server: s, turn: turn}
	if _, err := bridge.applyTool(ctx, "create_task", "第二项功能", "实现第二项组件功能", "", 0, "code", nil); err != nil {
		t.Fatal(err)
	}
}

func TestProjectBotChatPersistsQuestionBeforeDispatch(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
		Mode: "chat", Text: "A 要先问我一个数字，等我答复时做独立任务 B", RequestID: "plan",
	})
	if err != nil {
		t.Fatal(err)
	}
	turn := claimProjectBotRegressionTurn(t, s)
	bridge := projectBotBridge{server: s, turn: turn}
	create := func(title string) string {
		t.Helper()
		reply, err := bridge.applyChatTool(ctx, "create_task", projectBotChatAction{
			MessageID: turn.ChatThrough, Kind: "code", Title: title, Text: "实现任务 " + title,
		})
		if err != nil || !strings.HasPrefix(reply, projectBotTaskCreated) {
			t.Fatalf("create %s: %s %v", title, reply, err)
		}
		return strings.TrimPrefix(reply, projectBotTaskCreated)
	}
	waiting := create("A")
	question := projectBotChatAction{MessageID: turn.ChatThrough, TaskID: waiting, Text: "A 应该返回几？"}
	for range 2 {
		if _, err := bridge.applyChatTool(ctx, "ask", question); err != nil {
			t.Fatal(err)
		}
	}
	independent := create("B")
	finishProjectBotRegressionTurn(t, s, turn, nil)
	next := claimProjectBotRegressionTurn(t, s)
	if next.TaskID != independent {
		t.Fatalf("waiting A blocked B: %+v", next)
	}
	var questionID string
	var open int
	if err := s.db.QueryRow(`select min(id),count(*) from project_bot_questions where assignment_id=? and task_id=? and closed=0`,
		a.ID, waiting).Scan(&questionID, &open); err != nil || open != 1 {
		t.Fatalf("expected one durable question, got %d %v", open, err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, questionID, projectBotInput{
		Mode: "answer", Text: "11", RequestID: "answer",
	}); err != nil {
		t.Fatal(err)
	}
	var state, answer string
	if err := s.db.QueryRow(`select t.state,q.answer from project_bot_tasks t join project_bot_questions q on q.task_id=t.id
where t.id=? and q.id=? and q.closed=1`, waiting, questionID).Scan(&state, &answer); err != nil || state != "queued" || answer != "11" {
		t.Fatalf("answer did not wake the original task: %s %s %v", state, answer, err)
	}
}

func TestProjectBotFinalReviewProgressContinuesThenAsks(t *testing.T) {
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"node","args":["component-check.cjs"]}`)
	if _, err := s.db.Exec(`insert into project_bot_tasks(id,assignment_id,title,instruction,kind,state)
values('missing-goal',?,'需要独立证据','验证第二项行为','code','done')`, a.ID); err != nil {
		t.Fatal(err)
	}
	first := claimProjectBotRegressionTurn(t, s)
	bridge := projectBotBridge{server: s, turn: first}
	if _, err := bridge.applyTool(ctx, "confirm_goal", "", "第一项的断言通过", "goal-task", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finishProjectBotRegressionTurn(t, s, first, nil)
	second := claimProjectBotRegressionTurn(t, s)
	if !second.GoalReview {
		t.Fatal("partial signoff did not continue acceptance")
	}
	finishProjectBotRegressionTurn(t, s, second, nil)
	var questions int
	if err := s.db.QueryRow(`select count(*) from project_bot_questions where assignment_id=? and closed=0`, a.ID).Scan(&questions); err != nil || questions != 1 {
		t.Fatalf("stalled review should ask once: %d %v", questions, err)
	}
	if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
		t.Fatalf("stalled review restarted before the answer: %+v %v", next, err)
	}
}

func TestProjectBotFinalReviewContinuesAfterFirstFailedAssertion(t *testing.T) {
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"node","args":["component-check.cjs"]}`)
	c, err := loadProjectBotCandidate(ctx, s.db, a.ID, "goal-task")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first-failure", "repeated-failure"} {
		turn := claimProjectBotRegressionTurn(t, s)
		if !turn.GoalReview {
			t.Fatalf("expected final review, got %+v", turn)
		}
		b := projectBotBridge{server: s, turn: turn}
		command := projectBotCheckCommand{Program: "node", Args: []string{"check.cjs"}}
		if err := b.recordProjectBotResultCheck(ctx, c, command, `{"program":"node","args":["check.cjs"]}`, 0, id, id, 0, 1); err != nil {
			t.Fatal(err)
		}
		output := "退出码 1\nAssertion failed"
		if err := s.finishProjectBotCheck(ctx, id, "failed", &output); err != nil {
			t.Fatal(err)
		}
		finishProjectBotRegressionTurn(t, s, turn, nil)
		var questions int
		if err := s.db.QueryRow("select count(*) from project_bot_questions where assignment_id=? and closed=0", a.ID).Scan(&questions); err != nil ||
			(questions == 1) != (id == "repeated-failure") {
			t.Fatalf("%s: questions=%d err=%v", id, questions, err)
		}
	}
	if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
		t.Fatalf("a repeated failure continued without the user's answer: %+v %v", next, err)
	}
}

func TestProjectBotPriorChecksDedupRootDirectory(t *testing.T) {
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"node","args":["check.cjs"],"directory":"."}`)
	current := projectBotCheckCommand{Program: "node", Args: []string{"check.cjs"}}
	checks, err := projectBotPriorChecks(ctx, s.db, a.ID, "next-task", []projectBotCheckCommand{current})
	if err != nil || len(checks) != 1 || checks[0].inherited {
		t.Fatalf("equivalent legacy check duplicated or replaced the current check: %+v %v", checks, err)
	}
	current.Directory = "nested"
	checks, err = projectBotPriorChecks(ctx, s.db, a.ID, "next-task", []projectBotCheckCommand{current})
	if err != nil || len(checks) != 2 || !checks[1].inherited || checks[1].Directory != "" {
		t.Fatalf("root and subdirectory checks must both run: %+v %v", checks, err)
	}
}

func TestProjectBotVerifiesPinnedResultWithoutNewCandidate(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires Node.js")
	}
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"cmd","args":["/c","exit 0"]}`)
	command := projectBotCheckCommand{Program: "node", Args: []string{"-e", `require('node:assert/strict').equal(require('node:fs').readFileSync('component.txt','utf8').trim(),'updated component')`}, Directory: "."}
	legacy, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,
result_version,result_requirements,result_task_revision,output)
select 'prior-fail',c.id,c.generation,?,1,'failed','prior-fail',0,1,'prior-fail',CURRENT_TIMESTAMP,a.result_version,a.requirements,t.task_revision,?
from project_bot_candidates c join project_bot_tasks t on t.id=c.task_id join project_bot_assignments a on a.id=c.assignment_id
where a.id=? and t.id='goal-task'`, string(legacy), "退出码 1\nAssertion failed", a.ID); err != nil {
		t.Fatal(err)
	}
	final := claimProjectBotRegressionTurn(t, s)
	if !final.GoalReview {
		t.Fatalf("expected final review, got %+v", final)
	}
	project, err := s.getProjectByID(ctx, final.Assignment.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project.Path, "README.md"), []byte("Test baseline\n"), 0600); err != nil {
		t.Fatal(err)
	}
	revision, err := s.prepareProjectBotBaseline(ctx, project, final.Assignment, final)
	if err != nil {
		t.Fatal(err)
	}
	bridge := projectBotBridge{server: s, turn: final, project: project, revision: revision}
	if _, err := bridge.applyTool(ctx, "create_task", "重复核对", "再跑一次检查", "", 0, "code", nil); err == nil {
		t.Fatal("final review silently dispatched a code task")
	}
	if _, err := bridge.applyTool(ctx, "confirm_goal", "", "验收通过", "goal-task", 0, "", nil); err == nil {
		t.Fatal("unresolved root check failure allowed confirmation")
	}
	command.Directory = ""
	for range 2 {
		if result, err := bridge.verifyProjectBotResult(ctx, "goal-task", command); err != nil || !strings.Contains(result, "passed") {
			t.Fatalf("verify current version: %q %v", result, err)
		}
		command.Directory = "."
	}
	var checks int
	if err := s.db.QueryRow(`select count(*) from project_bot_checks where result_version=?`, final.Assignment.Result).Scan(&checks); err != nil || checks != 2 {
		t.Fatalf("same check ran multiple times: %d %v", checks, err)
	}
	if _, err := bridge.applyTool(ctx, "update_task", "", "无失败证据", "goal-task", 0, "", nil); err == nil {
		t.Fatal("final review reopened a task without an unresolved failed result check")
	}
	if _, err := bridge.applyTool(ctx, "confirm_goal", "", "已在第 1 版读取并断言该组件内容", "goal-task", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finishProjectBotRegressionTurn(t, s, final, nil)
	if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
		t.Fatalf("confirmed result resumed unexpectedly: %+v %v", next, err)
	}
}

func TestProjectBotEmptyResultSuiteBlocksSignoff(t *testing.T) {
	t.Run("default", func(t *testing.T) { testProjectBotEmptyResultSuite(t, false) })
	t.Run("junit", func(t *testing.T) { testProjectBotEmptyResultSuite(t, true) })
}

func testProjectBotEmptyResultSuite(t *testing.T, junit bool) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires Node.js")
	}
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"node","args":["component-check.cjs"]}`)
	final := claimProjectBotRegressionTurn(t, s)
	project, err := s.getProjectByID(ctx, a.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project.Path, "README.md"), []byte("baseline\n"), 0600); err != nil {
		t.Fatal(err)
	}
	revision, err := s.prepareProjectBotBaseline(ctx, project, final.Assignment, final)
	if err != nil {
		t.Fatal(err)
	}
	bridge := projectBotBridge{server: s, turn: final, project: project, revision: revision}
	confirm := func() error {
		_, err := bridge.applyTool(ctx, "confirm_goal", "", "检查组件行为", "goal-task", 0, "", nil)
		return err
	}
	if err := confirm(); err != nil {
		t.Fatalf("initial independent receipt did not allow signoff: %v", err)
	}
	if reply, err := bridge.verifyProjectBotResult(ctx, "goal-task", projectBotCheckCommand{Program: "node", Args: []string{"--version"}}); err != nil || !strings.Contains(reply, "未执行检查") {
		t.Fatalf("expected a rejected non-check, got %q %v", reply, err)
	}
	if err := confirm(); err != nil {
		t.Fatalf("a command rejected before verification invalidated signoff: %v", err)
	}
	command := projectBotCheckCommand{Program: "node", Args: []string{"--test"}}
	if junit {
		command.Args = append(command.Args, "--test-reporter=junit")
		candidate, err := loadProjectBotCandidate(ctx, s.db, a.ID, "goal-task")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(command)
		if err != nil {
			t.Fatal(err)
		}
		const oldCheck = "legacy-junit"
		if err := bridge.recordProjectBotResultCheck(ctx, candidate, command, string(raw), 0, oldCheck, oldCheck, 0, 1); err != nil {
			t.Fatal(err)
		}
		oldOutput := "<testsuites>\n\t<!-- tests 0 -->\n\t<!-- pass 0 -->\n</testsuites>"
		if err := s.finishProjectBotCheck(ctx, oldCheck, "passed", &oldOutput); err != nil {
			t.Fatal(err)
		}
	}
	if reply, err := bridge.verifyProjectBotResult(ctx, "goal-task", command); err != nil || !strings.Contains(reply, "未发现任何测试用例") {
		t.Fatalf("expected empty suite, got %q %v", reply, err)
	}
	if err := confirm(); err == nil || !strings.Contains(err.Error(), "失败的组合检查") {
		t.Fatalf("empty suite failed to invalidate signoff: %v", err)
	}
	finishProjectBotRegressionTurn(t, s, final, nil)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	current, err := loadProjectBotAssignment(ctx, tx, a.ProjectID, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ready, err := projectBotDeliveryReady(ctx, tx, current); err != nil || ready {
		t.Fatalf("zero tests left the result deliverable: %t %v", ready, err)
	}
	var pendingVersion int64
	var questions int
	if err := tx.QueryRowContext(ctx, `select pending_goal_version,
		(select count(*) from project_bot_questions q where q.assignment_id=a.id and q.closed=0)
		from project_bot_assignments a where a.id=?`, a.ID).Scan(&pendingVersion, &questions); err != nil ||
		pendingVersion != current.Result || questions != 1 {
		t.Fatalf("blocked result cannot resume after a reply: pending version=%d, questions=%d, err=%v", pendingVersion, questions, err)
	}
}

func TestProjectBotSupplementalResultCheckRequiresCompleteCargoReceipt(t *testing.T) {
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"cmd","args":["/c","exit 0"]}`)
	if _, err := s.db.Exec(`update project_bot_tasks set cargo_test='["test"]' where assignment_id=?`, a.ID); err != nil {
		t.Fatal(err)
	}
	final := claimProjectBotRegressionTurn(t, s)
	bridge := projectBotBridge{server: s, turn: final}
	candidate, err := loadProjectBotCandidate(ctx, s.db, a.ID, "goal-task")
	if err != nil {
		t.Fatal(err)
	}
	recordPass := func(id, batch, raw string, step, steps int) {
		t.Helper()
		var command projectBotCheckCommand
		if err := json.Unmarshal([]byte(raw), &command); err != nil {
			t.Fatal(err)
		}
		if err := bridge.recordProjectBotResultCheck(ctx, candidate, command, raw, 0, batch, id, step, steps); err != nil {
			t.Fatal(err)
		}
		output := "test result: ok. 1 passed; 0 failed"
		if err := s.finishProjectBotCheck(ctx, id, "passed", &output); err != nil {
			t.Fatal(err)
		}
	}
	node := projectBotCheckCommand{Program: "node", Args: []string{"check.cjs"}}
	requiresCargo := func() {
		t.Helper()
		if reply, err := bridge.verifyProjectBotResult(ctx, "goal-task", node); err == nil || !strings.Contains(err.Error(), "cargo test") {
			t.Fatalf("supplemental check did not require Cargo: %q %v", reply, err)
		}
	}
	recordPass("supplemental", "node-batch", `{"program":"node","args":["check.cjs"]}`, 0, 1)
	requiresCargo()
	const cargo = `{"program":"cargo","args":["test"],"directory":"."}`
	recordPass("cargo-first", "cargo-batch", cargo, 0, 2)
	requiresCargo()
	recordPass("cargo-final", "cargo-batch", cargo, 1, 2)
	if reply, err := bridge.verifyProjectBotResult(ctx, "goal-task", node); err != nil || !strings.Contains(reply, "已有检查回执 supplemental") {
		t.Fatalf("complete Cargo batch still blocked the supplemental result: %q %v", reply, err)
	}
	if _, err := s.db.Exec(`update project_bot_checks set result_requirements=result_requirements-1 where batch_id='cargo-batch'`); err != nil {
		t.Fatal(err)
	}
	requiresCargo()
}

func TestProjectBotVerificationToolTimeoutIncludesUnplannedCargo(t *testing.T) {
	check := projectBotCheckTimeout("cargo") + projectBotCheckSettlementTimeout
	worker := projectBotTurn{CodeTask: true}
	if worker.toolTimeout() <= check {
		t.Fatal("the worker's tool deadline can expire ahead of a Cargo command")
	}
	var after int64
	for _, turn := range []projectBotTurn{{ReviewCheckAfter: &after}, {GoalReview: true}} {
		if turn.toolTimeout() <= 2*check {
			t.Fatal("the review tool deadline can expire ahead of restored-test verification")
		}
	}
}

func TestProjectBotNpmZeroSuiteIsNotEvidence(t *testing.T) {
	cmd := projectBotCheckCommand{Program: "npm", Args: []string{"test"}}
	const zero = "TAP version 13\n1..0\n# tests 0\n# pass 0"
	if projectBotNodeTestFailure(cmd, zero) != projectBotNodeNoTests || projectBotCheckEvidence(cmd, zero, false) {
		t.Fatal("zero npm tests were treated as evidence")
	}
	if projectBotNodeTestFailure(cmd, "# tests 2\n# tests 0") != "" || projectBotNodeTestFailure(cmd, "checks passed") != "" {
		t.Fatal("a non-empty test run or custom reporter was rejected")
	}
}

func TestProjectBotAllSkippedSuiteIsNotEvidence(t *testing.T) {
	npm := projectBotCheckCommand{Program: "npm", Args: []string{"test"}}
	const skipped = "# tests 1\n# suites 0\n# pass 0\n# fail 0\n# cancelled 0\n# skipped 1\n# todo 0"
	const mixed = "ℹ tests 2\nℹ suites 0\nℹ pass 1\nℹ fail 0\nℹ cancelled 0\nℹ skipped 1\nℹ todo 0"
	if projectBotCheckEvidence(npm, skipped, false) || projectBotCheckEvidence(npm, skipped, true) {
		t.Fatal("an older all-skipped receipt was allowed as evidence")
	}
	if !projectBotCheckEvidence(npm, mixed, true) || !projectBotCheckEvidence(npm, skipped+"\n"+mixed, false) {
		t.Fatal("a passed suite must still count when other tests or suites are skipped")
	}
}

func TestProjectBotNodeJUnitSummary(t *testing.T) {
	cmd := projectBotCheckCommand{Program: "node", Args: []string{"--test", "--test-reporter=junit"}}
	const skipped = "\t<!-- tests 2 -->\r\n\t<!-- suites 0 -->\r\n\t<!-- pass 0 -->\r\n\t<!-- fail 0 -->\r\n\t<!-- cancelled 0 -->\r\n\t<!-- skipped 1 -->\r\n\t<!-- todo 1 -->"
	if projectBotNodeTestFailure(cmd, skipped) != projectBotNodeAllSkipped {
		t.Fatal("JUnit suite without a single executed test counted as evidence")
	}
	if projectBotNodeTestFailure(cmd, skipped+"\n\t<!-- tests 1 -->\n\t<!-- suites 0 -->\n\t<!-- pass 1 -->") != "" {
		t.Fatal("a passing suite alongside a skipped suite was rejected")
	}
}

func TestProjectBotUpgradePreservesLegacyDelivery(t *testing.T) {
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"node","args":["component-check.cjs"]}`)
	if _, err := s.db.Exec("update project_bot_assignments set goal_review_version=0,pending_goal_version=0 where id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.migrateProjectBot(ctx); err != nil {
		t.Fatal(err)
	}
	a, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if goals, err := loadProjectBotGoals(ctx, s.db, a); err != nil || len(goals) != 0 {
		t.Fatalf("legacy delivery entered goal review: %+v %v", goals, err)
	}
	if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
		t.Fatalf("legacy delivery was restarted: %+v %v", next, err)
	}
	if _, err := s.db.Exec(`insert into project_bot_goal_reviews(assignment_id,result_version,requirements,task_id,task_revision,instruction,check_id,explanation,turn_id,created_at)
values(?,1,?,'goal-task',0,'旧场景','goal-check','旧回执','old-review',CURRENT_TIMESTAMP)`, a.ID, a.requirements); err != nil {
		t.Fatal(err)
	}
	if err := s.migrateProjectBot(ctx); err != nil {
		t.Fatal(err)
	}
	next := claimProjectBotRegressionTurn(t, s)
	if !next.AllowWork || next.TaskID != "" {
		t.Fatalf("an incomplete tracked review was not recovered: %+v", next)
	}
}

func TestProjectBotUpgradeRecoversLostGoalReview(t *testing.T) {
	ctx := context.Background()
	for _, state := range []string{"open", "paused"} {
		t.Run(state, func(t *testing.T) {
			s, a := projectBotPendingResult(t, `{"program":"node","args":["component-check.cjs"]}`)
			if _, err := s.db.Exec("update project_bot_assignments set state=?,goal_review_version=0,pending_goal_version=0 where id=?", state, a.ID); err != nil {
				t.Fatal(err)
			}
			if state == "open" {
				if _, err := s.db.Exec(`insert into project_bot_events(assignment_id,kind,text,at) values(?,'bot',?,CURRENT_TIMESTAMP)`, a.ID, fmt.Sprintf(projectBotGoalReviewNotice, 1)); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := s.db.Exec(`insert into project_bot_goal_reviews(assignment_id,result_version,requirements,task_id,task_revision,instruction,check_id,explanation,turn_id,created_at)
values(?,1,?,'goal-task',0,'旧场景','goal-check','旧回执','old-review',CURRENT_TIMESTAMP)`, a.ID, a.requirements); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.migrateProjectBot(ctx); err != nil {
				t.Fatal(err)
			}
			saved, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
			if err != nil || !saved.requiresGoalReview() {
				t.Fatalf("unfinished result was treated as historic: %+v %v", saved, err)
			}
			if state == "paused" {
				if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
					t.Fatalf("upgrade restarted a paused review: %+v %v", next, err)
				}
				if err := s.controlProjectBot(ctx, a.ProjectID, a.ID, "resume", saved.Version); err != nil {
					t.Fatal(err)
				}
			}
			if next := claimProjectBotRegressionTurn(t, s); !next.AllowWork || next.TaskID != "" {
				t.Fatalf("expected an unfinished goal review: %+v", next)
			}
		})
	}
}

func TestProjectBotInvalidLegacyProofRequiresNewSignoff(t *testing.T) {
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"node","args":["--version"]}`)
	if _, err := s.db.Exec("update project_bot_checks set steps=4,durable=1 where id='goal-check'"); err != nil {
		t.Fatal(err)
	}
	for i, check := range []struct {
		id, command, output string
		stdoutChecked       bool
	}{
		{"zero", `{"program":"node","args":["--test"]}`, "ℹ tests 0\nℹ pass 0", false},
		{"junit-zero", `{"program":"node","args":["--test","--test-reporter=junit"]}`, "<testsuites>\n\t<!-- tests 0 -->\n\t<!-- pass 0 -->\n</testsuites>", true},
		{"behavior", `{"program":"node","args":["component-check.cjs"]}`, "assertions passed", true},
	} {
		if _, err := s.db.Exec(`insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,durable,output,node_stdout_checked)
select ?,candidate_id,generation,?,1,'passed',batch_id,?,steps,?,CURRENT_TIMESTAMP,1,?,? from project_bot_checks where id='goal-check'`,
			check.id, check.command, i+1, check.id, check.output, check.stdoutChecked); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`insert into project_bot_goal_reviews(assignment_id,result_version,requirements,task_id,task_revision,instruction,check_id,explanation,turn_id,created_at)
values(?,1,?,'goal-task',0,'检查组件行为','junit-zero','旧回执','old-review',CURRENT_TIMESTAMP)`, a.ID, a.requirements); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("update project_bot_assignments set pending_goal_version=0 where id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	prior, err := projectBotPriorChecks(ctx, s.db, a.ID, "next-task", nil)
	if err != nil || len(prior) != 1 || prior[0].Args[0] != "component-check.cjs" {
		t.Fatalf("legacy regressions: %+v %v", prior, err)
	}
	if err := s.migrateProjectBot(ctx); err != nil {
		t.Fatal(err)
	}
	final := claimProjectBotRegressionTurn(t, s)
	goals, err := loadProjectBotGoals(ctx, s.db, final.Assignment)
	if err != nil || len(goals) != 1 || goals[0].Finding != "" || len(goals[0].Proofs) != 1 || goals[0].Proofs[0] != "behavior" {
		t.Fatalf("old signoff was not invalidated: %+v %v", goals, err)
	}
	b := projectBotBridge{server: s, turn: final}
	if _, err := b.applyTool(ctx, "confirm_goal", "", "已重新核对组件断言", "goal-task", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	var proof string
	if err := s.db.QueryRow("select check_id from project_bot_goal_reviews where assignment_id=?", a.ID).Scan(&proof); err != nil || proof != "behavior" {
		t.Fatalf("new signoff did not replace the invalid reference: %q %v", proof, err)
	}
}

func TestProjectBotCancelledPredecessorGetsFollowUp(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "调查接口，再核对应用", RequestID: "dependencies"})
	if err != nil {
		t.Fatal(err)
	}
	plan := claimProjectBotRegressionTurn(t, s)
	b := projectBotBridge{server: s, turn: plan}
	first, err := b.applyTool(ctx, "create_task", "接口", "调查接口", "", 0, "research", nil)
	if err != nil {
		t.Fatal(err)
	}
	predecessor := strings.TrimPrefix(first, projectBotTaskCreated)
	if _, err := b.applyTool(ctx, "create_task", "应用", "根据接口核对应用", "", 0, "research", []string{predecessor}); err != nil {
		t.Fatal(err)
	}
	finishProjectBotRegressionTurn(t, s, plan, nil)
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "只停止接口任务", RequestID: "stop-prerequisite"}); err != nil {
		t.Fatal(err)
	}
	chat := claimProjectBotRegressionTurn(t, s)
	c := projectBotBridge{server: s, turn: chat}
	if _, err := c.applyChatTool(ctx, "control_work", projectBotChatAction{MessageID: chat.ChatThrough, TaskID: predecessor, Control: "stop"}); err != nil {
		t.Fatal(err)
	}
	finishProjectBotRegressionTurn(t, s, chat, nil)
	followup := claimProjectBotRegressionTurn(t, s)
	if !followup.CancelledDependencyReview || !followup.AllowWork || followup.TaskID != "" {
		t.Fatalf("dependent task started without its predecessor: %+v", followup)
	}
	finishProjectBotRegressionTurn(t, s, followup, nil)
	var question string
	if err := s.db.QueryRow("select text from project_bot_questions where assignment_id=? and closed=0", a.ID).Scan(&question); err != nil || !strings.Contains(question, "前置任务「接口」已停止") {
		t.Fatalf("missing question about the cancelled predecessor: %q %v", question, err)
	}
	if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
		t.Fatalf("repeated follow-up while waiting for user: %+v %v", next, err)
	}
}

func TestProjectBotParallelSuccessPreservesBusyRetry(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "分别核对两个组件", RequestID: "parallel-busy"})
	if err != nil {
		t.Fatal(err)
	}
	plan := claimProjectBotRegressionTurn(t, s)
	b := projectBotBridge{server: s, turn: plan}
	for _, title := range []string{"组件甲", "组件乙"} {
		if _, err := b.applyTool(ctx, "create_task", title, "核对"+title, "", 0, "research", nil); err != nil {
			t.Fatal(err)
		}
	}
	finishProjectBotRegressionTurn(t, s, plan, nil)
	if _, err := s.db.Exec("update project_bot_assignments set revision='fixed' where id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	runtime := &projectBotRuntime{wake: make(chan struct{}, 1)}
	s.projectBot = runtime
	t.Cleanup(func() { s.projectBot = nil })
	first := claimProjectBotRegressionTurn(t, s)
	runtime.work = projectBotRunningTurn{id: first.ID, assignment: a.ID, taskID: first.TaskID}
	second := claimProjectBotRegressionTurn(t, s)
	runtime.peer = projectBotRunningTurn{id: second.ID, assignment: a.ID, taskID: second.TaskID}
	if !second.ExtraSlot {
		t.Fatal("second worker did not run in parallel")
	}
	finishProjectBotRegressionTurn(t, s, first, errProjectBotServiceBusy)
	runtime.work = projectBotRunningTurn{}
	peer := projectBotBridge{server: s, turn: second}
	if _, err := peer.applyTool(ctx, "report", "", "已核对", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finishProjectBotRegressionTurn(t, s, second, nil)
	runtime.peer = projectBotRunningTurn{}
	if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
		t.Fatalf("unrelated success cleared the queued backoff: %+v %v", next, err)
	}
	if _, err := s.db.Exec("update project_bot_wakeups set ready_at=0 where assignment_id=? and lane='work'", a.ID); err != nil {
		t.Fatal(err)
	}
	retry := claimProjectBotRegressionTurn(t, s)
	finishProjectBotRegressionTurn(t, s, retry, nil)
	var count int
	if err := s.db.QueryRow("select count(*) from project_bot_wakeups where assignment_id=? and lane='work'", a.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("settled retry did not clear its own backoff: %d %v", count, err)
	}
}

func claimProjectBotRegressionTurn(t *testing.T, s *Server) projectBotTurn {
	t.Helper()
	turn, err := s.claimProjectBotTurn(context.Background())
	if err != nil || turn.ID == "" {
		t.Fatalf("claim: %+v %v", turn, err)
	}
	return turn
}

func finishProjectBotRegressionTurn(t *testing.T, s *Server, turn projectBotTurn, cause error) {
	t.Helper()
	if err := s.finishProjectBotTurn(context.Background(), turn, "", true, cause); err != nil {
		t.Fatal(err)
	}
}
