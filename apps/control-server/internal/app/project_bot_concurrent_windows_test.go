//go:build windows

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func TestProjectBotConversationRespondsWhileWorkerVerifies(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s := projectBotTestServer(t, t.TempDir())
	const projectID = "bot-project"
	a, err := s.acceptProjectBotMessage(ctx, projectID, "", "", projectBotInput{Mode: "chat", Text: "安排 A、B 和 C", RequestID: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	initial, err := s.claimProjectBotTurn(ctx)
	if err != nil || !initial.chat() {
		t.Fatalf("claim initial chat: %+v, %v", initial, err)
	}
	planner := &projectBotBridge{server: s, turn: initial}
	for index, task := range []string{"A", "B", "C"} {
		priority := 30 - index
		_, err := planner.applyChatTool(ctx, "create_task", projectBotChatAction{
			MessageID: initial.ChatThrough, Title: task, Text: "检查 " + task, Kind: "research", Priority: &priority,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.finishProjectBotTurn(ctx, initial, "已安排三个任务。", true, nil); err != nil {
		t.Fatal(err)
	}
	taskID := func(title string) string {
		t.Helper()
		var id string
		if err := s.db.QueryRowContext(ctx, `select id from project_bot_tasks where assignment_id=? and title=?`, a.ID, title).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	firstID, secondID, thirdID := taskID("A"), taskID("B"), taskID("C")
	started := make(chan string, 1)
	revised := make(chan projectBotTurn, 1)
	finished := make(chan struct{})
	otherStarts := make(chan string, 2)
	otherStopped := make(chan string, 1)
	bot := &projectBotRuntime{wake: make(chan struct{}, 1), done: make(chan struct{})}
	s.projectBot = bot
	go s.runProjectBot(bot, func(runCtx context.Context, turn projectBotTurn) (string, bool, error) {
		bridge := &projectBotBridge{server: s, turn: turn, ctx: runCtx}
		if turn.chat() {
			var text string
			if err := s.db.QueryRowContext(runCtx, `select text from project_bot_events where id=?`, turn.ChatThrough).Scan(&text); err != nil {
				return "", true, err
			}
			if text == "做到哪了？" {
				return s.executeProjectBotTurn(runCtx, turn)
			}
			if text == "给 A 加一个回归检查" {
				reply, err := bridge.applyChatTool(runCtx, "update_task", projectBotChatAction{MessageID: turn.ChatThrough, TaskID: firstID, Text: "检查 A 并添加回归检查"})
				return reply, true, err
			}
			if text == "只停止 C" {
				reply, err := bridge.applyChatTool(runCtx, "control_work", projectBotChatAction{MessageID: turn.ChatThrough, TaskID: thirdID, Control: "stop"})
				return reply, true, err
			}
			if text != "A 继续，暂停 B，给 C 加个边界检查" {
				return "", true, fmt.Errorf("unexpected chat: %s", text)
			}
			if _, err := bridge.applyChatTool(runCtx, "control_work", projectBotChatAction{MessageID: turn.ChatThrough, TaskID: secondID, Control: "pause"}); err != nil {
				return "", true, err
			}
			if _, err := bridge.applyChatTool(runCtx, "update_task", projectBotChatAction{MessageID: turn.ChatThrough, TaskID: thirdID, Text: "检查 C 并覆盖边界输入"}); err != nil {
				return "", true, err
			}
			return "B 已暂停，C 已加入边界检查。", true, nil
		}
		if turn.TaskID == firstID {
			if turn.TaskRevision != 0 {
				revised <- turn
				_, err := bridge.applyTool(runCtx, "report", "", "已按更新后的要求复核 A", "", 0, "", nil)
				return "", true, err
			}
			endActivity := bridge.beginActivity("checking", "运行 node 验证", turn.TaskID)
			defer endActivity()
			select {
			case started <- turn.ID:
			case <-runCtx.Done():
				return "", true, runCtx.Err()
			}
			select {
			case <-finished:
				_, err := bridge.applyTool(runCtx, "report", "", "A 验证通过", "", 0, "", nil)
				return "", true, err
			case <-runCtx.Done():
				return "", true, runCtx.Err()
			}
		}
		if turn.TaskID != "" {
			otherStarts <- turn.TaskID
			<-runCtx.Done()
			otherStopped <- turn.TaskID
			return "", true, runCtx.Err()
		}
		return "", true, nil
	})
	var originalTurn string
	select {
	case originalTurn = <-started:
	case <-ctx.Done():
		t.Fatal("Worker A did not start")
	}
	send := func(key, text string) {
		t.Helper()
		if _, err := s.acceptProjectBotMessage(ctx, projectID, a.ID, "", projectBotInput{Mode: "chat", RequestID: key, Text: text}); err != nil {
			t.Fatal(err)
		}
		s.wakeProjectBot()
	}
	waitReply := func(fragment string) {
		t.Helper()
		poll := time.NewTicker(10 * time.Millisecond)
		defer poll.Stop()
		for {
			var found bool
			err := s.db.QueryRowContext(ctx, `select exists(select 1 from project_bot_events where assignment_id=? and kind='bot' and instr(text,?)>0)`, a.ID, fragment).Scan(&found)
			if found {
				return
			}
			if err != nil {
				t.Fatalf("waiting for %q: %v", fragment, err)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("did not receive %q while A was still running", fragment)
			case <-poll.C:
			}
		}
	}
	send("progress", "做到哪了？")
	waitReply("运行 node 验证")
	send("adjust", "A 继续，暂停 B，给 C 加个边界检查")
	waitReply("B 已暂停，C 已加入边界检查")
	send("adjust", "A 继续，暂停 B，给 C 加个边界检查")
	current, err := loadProjectBotAssignment(ctx, s.db, projectID, a.ID)
	if err != nil || current.active != originalTurn || current.chatActive != "" {
		t.Fatalf("chat changed the worker lease: %+v, %v", current, err)
	}
	var secondState, thirdInstruction string
	var revision, attempts int
	if err := s.db.QueryRowContext(ctx, `select state from project_bot_tasks where id=?`, secondID).Scan(&secondState); err != nil || secondState != "paused_queued" {
		t.Fatalf("B state = %q, err = %v", secondState, err)
	}
	if err := s.db.QueryRowContext(ctx, `select instruction,task_revision,attempts from project_bot_tasks where id=?`, thirdID).Scan(&thirdInstruction, &revision, &attempts); err != nil || !strings.Contains(thirdInstruction, "边界输入") || revision != 1 || attempts != 0 {
		t.Fatalf("C = %q revision %d attempts %d, err = %v", thirdInstruction, revision, attempts, err)
	}
	send("revise-current", "给 A 加一个回归检查")
	waitReply("当前执行收口后应用")
	if current, err = loadProjectBotAssignment(ctx, s.db, projectID, a.ID); err != nil || current.active != originalTurn {
		t.Fatalf("the current tool was interrupted by a revision: %+v, %v", current, err)
	}
	close(finished)
	select {
	case next := <-revised:
		if next.TaskID != firstID || next.TaskRevision != 1 || next.ID == originalTurn {
			t.Fatalf("the revised requirements landed on the wrong attempt: %+v", next)
		}
	case <-ctx.Done():
		t.Fatal("A was not resumed with its updated requirements")
	}
	select {
	case next := <-otherStarts:
		if next != thirdID {
			t.Fatalf("next task = %q, want only C", next)
		}
	case <-ctx.Done():
		t.Fatal("C did not start after A finished")
	}
	send("stop-current", "只停止 C")
	waitReply("已请求停止该任务")
	select {
	case stopped := <-otherStopped:
		if stopped != thirdID {
			t.Fatalf("stop targeted %q, expected C", stopped)
		}
	case <-ctx.Done():
		t.Fatal("C did not stop")
	}
	for {
		current, err := loadProjectBotAssignment(ctx, s.db, projectID, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.active == "" {
			if current.State != "open" {
				t.Fatalf("stopping C also stopped the conversation: %+v", current)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("C still held the work lease after exit")
		case <-time.After(10 * time.Millisecond):
		}
	}
	var thirdState string
	if err := s.db.QueryRowContext(ctx, `select state from project_bot_tasks where id=?`, thirdID).Scan(&thirdState); err != nil || thirdState != "cancelled" {
		t.Fatalf("C state = %q after exit, err = %v", thirdState, err)
	}
}

func TestProjectBotStopWaitsForBothActiveTurns(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	const projectID = "bot-project"
	a, err := s.acceptProjectBotMessage(ctx, projectID, "", "", projectBotInput{Mode: "work", Text: "检查项目", RequestID: "work"})
	if err != nil {
		t.Fatal(err)
	}
	work, err := s.claimProjectBotTurn(ctx)
	if err != nil || work.ID == "" || work.chat() {
		t.Fatalf("claim work: %+v, %v", work, err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, projectID, a.ID, "", projectBotInput{Mode: "chat", Text: "做到哪了？", RequestID: "chat"}); err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || chat.ID == "" || !chat.chat() {
		t.Fatalf("claim concurrent chat: %+v, %v", chat, err)
	}
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()
	chatCtx, cancelChat := context.WithCancel(ctx)
	defer cancelChat()
	done := make(chan struct{})
	close(done)
	s.projectBot = &projectBotRuntime{
		done: done,
		work: projectBotRunningTurn{id: work.ID, assignment: a.ID, cancel: cancelWork},
		chat: projectBotRunningTurn{id: chat.ID, assignment: a.ID, cancel: cancelChat},
	}
	read := func() projectBotAssignment {
		t.Helper()
		current, err := loadProjectBotAssignment(ctx, s.db, projectID, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		return current
	}
	s.recoverProjectBot(ctx)
	if current := read(); current.active != work.ID || current.chatActive != chat.ID {
		t.Fatalf("periodic recovery removed a live lease: %+v", current)
	}
	if _, err := s.acceptProjectBotMessage(ctx, projectID, a.ID, "", projectBotInput{Mode: "chat", Text: "立即停止", RequestID: "stop"}); err != nil {
		t.Fatal(err)
	}
	if workCtx.Err() != context.Canceled || chatCtx.Err() != context.Canceled {
		t.Fatalf("stop failed to cancel both turns: work=%v chat=%v", workCtx.Err(), chatCtx.Err())
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", false, context.Canceled); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, work, "", false, context.Canceled); err != nil {
		t.Fatal(err)
	}
	if current := read(); current.active != work.ID || current.chatActive != chat.ID || current.State != "stop_uncertain" {
		t.Fatalf("a second unconfirmed exit lost the stop request: %+v", current)
	}
	if err := s.finishProjectBotTurn(ctx, work, "过期工作回复", true, nil); err != nil {
		t.Fatal(err)
	}
	if current := read(); current.active != "" || current.chatActive != chat.ID || current.State != "stop_uncertain" {
		t.Fatalf("worker exit hid still-active chat: %+v", current)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "过期聊天回复", true, nil); err != nil {
		t.Fatal(err)
	}
	if current := read(); current.active != "" || current.chatActive != "" || current.State != "stopped" {
		t.Fatalf("confirmed exits did not finish the stop: %+v", current)
	}
	var outputs int
	if err := s.db.QueryRowContext(ctx, `select count(*) from project_bot_events where assignment_id=? and kind='bot'`, a.ID).Scan(&outputs); err != nil || outputs != 0 {
		t.Fatalf("a cancelled turn emitted a reply: outputs=%d, err=%v", outputs, err)
	}
}

func TestProjectBotRecoversLegacyActiveChat(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "查一下项目", RequestID: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.claimProjectBotTurn(ctx)
	if err != nil || !old.chat() {
		t.Fatalf("claim initial chat: %+v, %v", old, err)
	}
	if _, err := s.db.ExecContext(ctx, `update project_bot_assignments set active=chat_active,chat_active='' where id=?`, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.migrateProjectBot(ctx); err != nil {
		t.Fatal(err)
	}
	s.recoverProjectBot(ctx)
	next, err := s.claimProjectBotTurn(ctx)
	if err != nil || next.ID == "" || next.ID == old.ID || next.ChatThrough != old.ChatThrough {
		t.Fatalf("legacy chat did not resume its saved message: old=%+v next=%+v err=%v", old, next, err)
	}
}

func TestProjectBotWorkerCannotRepeatQuestionAfterConcurrentAnswer(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "检查计算", RequestID: "work"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() projectBotTurn {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim: %+v, %v", turn, err)
		}
		return turn
	}
	planner := &projectBotBridge{server: s, turn: claim()}
	if _, err := planner.applyTool(ctx, "create_task", "计算", "检查结果", "", 0, "research", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, planner.turn, "", true, nil); err != nil {
		t.Fatal(err)
	}
	worker := &projectBotBridge{server: s, turn: claim()}
	if _, err := worker.applyTool(ctx, "ask", "", "预期值是多少？", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	var questionID string
	if err := s.db.QueryRowContext(ctx, `select id from project_bot_questions where assignment_id=? and task_id=?`, a.ID, worker.turn.TaskID).Scan(&questionID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "预期是 11", RequestID: "answer"}); err != nil {
		t.Fatal(err)
	}
	chat := &projectBotBridge{server: s, turn: claim()}
	if _, err := chat.applyChatTool(ctx, "answer_question", projectBotChatAction{MessageID: chat.turn.ChatThrough, QuestionID: questionID}); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.applyTool(ctx, "ask", "", "预期值是多少？", "", 0, "", nil); err == nil {
		t.Fatal("old Worker reopened a question after the answer was saved")
	}
	if err := s.finishProjectBotTurn(ctx, worker.turn, "", true, nil); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := s.db.QueryRowContext(ctx, `select state from project_bot_tasks where id=?`, worker.turn.TaskID).Scan(&state); err != nil || state != "queued" {
		t.Fatalf("answered task state = %q, %v", state, err)
	}
}

func TestProjectBotTargetedAnswerPreservesOtherWorker(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "核对两个组件", RequestID: "work"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into project_bot_tasks(id,assignment_id,title,instruction,state) values
('waiting',?,'权限','确认预期','waiting'),('other',?,'筛选','运行检查','queued')`, a.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into project_bot_questions(id,assignment_id,task_id,text)
values('permission',?,'waiting','预期是什么？')`, a.ID); err != nil {
		t.Fatal(err)
	}
	finishProjectBotRegressionTurn(t, s, claimProjectBotRegressionTurn(t, s), nil)
	worker := &projectBotBridge{server: s, turn: claimProjectBotRegressionTurn(t, s)}
	if worker.turn.TaskID != "other" {
		t.Fatalf("expected the independent worker, got unelected task %q", worker.turn.TaskID)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "permission", projectBotInput{
		Mode: "answer", Text: "只允许管理员", RequestID: "reply",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.applyTool(ctx, "report", "", "筛选检查通过", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finishProjectBotRegressionTurn(t, s, worker.turn, nil)
	var completed, resumed string
	if err := s.db.QueryRow(`select
(select state from project_bot_tasks where id='other'),
(select state from project_bot_tasks where id='waiting')`).Scan(&completed, &resumed); err != nil || completed != "done" || resumed != "queued" {
		t.Fatalf("independent task %q, answered task %q: %v", completed, resumed, err)
	}
}

func TestProjectBotWorkerWaitsForReopenedPredecessor(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "先核对接口，再检查调用方", RequestID: "dependency"})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.claimProjectBotTurn(ctx)
	if err != nil || plan.ID == "" || plan.TaskID != "" || plan.chat() {
		t.Fatalf("claim coordination: %+v, %v", plan, err)
	}
	if err := s.finishProjectBotTurn(ctx, plan, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into project_bot_tasks(id,assignment_id,title,instruction,state) values
('interface',?,'核对接口','检查原接口','done'),('caller',?,'检查调用方','根据接口结果检查调用方','queued');
insert into project_bot_dependencies(task_id,precedent_id) values('caller','interface')`, a.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	work, err := s.claimProjectBotTurn(ctx)
	if err != nil || work.TaskID != "caller" {
		t.Fatalf("claim dependent work: %+v, %v", work, err)
	}
	worker := &projectBotBridge{server: s, turn: work}
	if _, err := worker.applyTool(ctx, "report", "", "已核对旧接口的调用方", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	reopenPredecessor := func(requestID, instructions string) {
		t.Helper()
		if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: instructions, RequestID: requestID}); err != nil {
			t.Fatal(err)
		}
		chat, err := s.claimProjectBotTurn(ctx)
		if err != nil || !chat.chat() {
			t.Fatalf("claim chat: %+v, %v", chat, err)
		}
		bridge := &projectBotBridge{server: s, turn: chat}
		if _, err := bridge.applyChatTool(ctx, "update_task", projectBotChatAction{MessageID: chat.ChatThrough, TaskID: "interface", Text: instructions}); err != nil {
			t.Fatal(err)
		}
		if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
			t.Fatal(err)
		}
	}
	reopenPredecessor("redo-interface", "接口任务重新核对新字段")
	if err := s.finishProjectBotTurn(ctx, work, "", true, nil); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := s.db.QueryRowContext(ctx, `select state from project_bot_tasks where id='caller'`).Scan(&state); err != nil || state != "queued" {
		t.Fatalf("dependent work finished against a superseded prerequisite: state=%q, err=%v", state, err)
	}
	claimNextWorker := func() projectBotTurn {
		t.Helper()
		next, err := s.claimProjectBotTurn(ctx)
		if err != nil || next.ID == "" || next.chat() {
			t.Fatalf("claim next work: %+v, %v", next, err)
		}
		if next.TaskID == "" {
			if err := s.finishProjectBotTurn(ctx, next, "", true, nil); err != nil {
				t.Fatal(err)
			}
			next, err = s.claimProjectBotTurn(ctx)
			if err != nil || next.TaskID == "" {
				t.Fatalf("claim next Worker: %+v, %v", next, err)
			}
		}
		return next
	}
	predecessor := claimNextWorker()
	if predecessor.TaskID != "interface" {
		t.Fatalf("expected the reopened prerequisite to run first, got %+v", predecessor)
	}
	worker.turn = predecessor
	if _, err := worker.applyTool(ctx, "report", "", "已核对接口的新字段", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, predecessor, "", true, nil); err != nil {
		t.Fatal(err)
	}
	retry := claimNextWorker()
	if retry.TaskID != work.TaskID || retry.ID == work.ID {
		t.Fatalf("dependent work did not resume with a fresh turn: %+v", retry)
	}
	reopenPredecessor("redo-interface-before-launch", "接口任务还需要核对兼容性")
	resumed := false
	identity := supervisionProcessIdentity{PID: 101, Birth: "fixture-process", Container: retry.Container}
	launchErr := s.registerProjectBotProcess(ctx, retry, identity, func() error {
		resumed = true
		return nil
	})
	if resumed || !errors.Is(launchErr, errBotConflict) {
		t.Fatalf("dependent Worker launched after its prerequisite was reopened: resumed=%v, err=%v", resumed, launchErr)
	}
	var pid int
	if err := s.db.QueryRowContext(ctx, `select pid,state from project_bot_turns where id=?`, retry.ID).Scan(&pid, &state); err != nil || pid != identity.PID || state != "starting" {
		t.Fatalf("denied launch did not retain the process identity: pid=%d, state=%q, err=%v", pid, state, err)
	}
	if err := s.finishProjectBotTurn(ctx, retry, "", true, launchErr); err != nil {
		t.Fatal(err)
	}
	if next := claimNextWorker(); next.TaskID != "interface" {
		t.Fatalf("denied launch did not return the dependent task to waiting: %+v", next)
	}
}

func TestProjectBotMemoryWorkerReportRevocation(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "核对快照清单", RequestID: "snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() projectBotTurn {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim: %+v, %v", turn, err)
		}
		return turn
	}
	finish := func(turn projectBotTurn, runErr error) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, turn, "", true, runErr); err != nil {
			t.Fatal(err)
		}
	}
	plan := claim()
	if _, err := (&projectBotBridge{server: s, turn: plan}).applyTool(ctx, "create_task", "核对快照清单", "检查清单写入顺序", "", 0, "research", nil); err != nil {
		t.Fatal(err)
	}
	finish(plan, nil)
	worker := claim()
	if worker.TaskID == "" {
		t.Fatalf("expected a Worker: %+v", worker)
	}
	const entry = "manifest-worker-retry.test.cjs"
	const progress = "已找到清单，下一步检查 " + entry
	project, note := projectBotWorkerMemoryFixture(t, s, a, entry)
	bridge := &projectBotBridge{server: s, project: project, turn: worker, ctx: ctx}
	if got := bridge.projectMemoryHints(ctx, entry, false); len(got) != 1 || got[0].ID != note.ID {
		t.Fatalf("Worker could not read the source memory: %+v", got)
	}
	if _, err = bridge.applyTool(ctx, "report", "", progress, "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finish(worker, nil)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := loadProjectBotDetail(ctx, tx, a)
	tx.Rollback()
	if err != nil {
		t.Fatal(err)
	}
	detail.Tasks = projectBotPromptTasks(detail.Tasks)
	detail.Events = projectBotPromptEvents(detail.Events, projectBotTurn{}, 0, nil)
	next := &projectBotBridge{server: s, project: project, ctx: ctx, turn: projectBotTurn{Assignment: a, ChatThrough: 1}}
	queued := &projectMemoryPromptReader{bridge: next, payload: map[string]any{"assignment": detail}}
	valid := &projectBotBridge{server: s, project: project, ctx: ctx, turn: next.turn}
	before, err := valid.findPreviousWork(ctx, "清单")
	if err != nil || !strings.Contains(before, entry) || len(valid.projectMemoryDependencies()) != 1 {
		t.Fatalf("valid report: %s %v", before, err)
	}
	if _, err = s.changeProjectMemoryNote(ctx, project, note.ID, "forget", "", 1); err != nil {
		t.Fatal(err)
	}
	reportRaw, err := io.ReadAll(queued)
	if err != nil {
		t.Fatal(err)
	}
	history, err := next.findPreviousWork(ctx, "清单")
	if err != nil {
		t.Fatal(err)
	}
	var input struct{ Assignment projectBotDetail }
	if err = json.Unmarshal(reportRaw, &input); err != nil {
		t.Fatal(err)
	}
	for _, task := range input.Assignment.Tasks {
		if strings.Contains(task.Report, entry) {
			t.Error("revoked marker in assignment.tasks.report")
		}
	}
	for _, event := range input.Assignment.Events {
		if strings.Contains(event.Text, entry) {
			t.Errorf("revoked marker in assignment.events kind=%s", event.Kind)
		}
	}
	if strings.Contains(history, entry) {
		t.Error("revoked marker in find_previous_work")
	}
}

func TestProjectBotResumesBlockedWorkerFromChat(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "核对快照清单", RequestID: "snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	claim := func() projectBotTurn {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim: %+v, %v", turn, err)
		}
		return turn
	}
	finish := func(turn projectBotTurn, runErr error) {
		t.Helper()
		if err := s.finishProjectBotTurn(ctx, turn, "", true, runErr); err != nil {
			t.Fatal(err)
		}
	}
	plan := claim()
	if _, err := (&projectBotBridge{server: s, turn: plan}).applyTool(ctx, "create_task", "核对快照清单", "检查清单写入顺序", "", 0, "research", nil); err != nil {
		t.Fatal(err)
	}
	finish(plan, nil)
	worker := claim()
	if worker.TaskID == "" {
		t.Fatalf("expected a Worker: %+v", worker)
	}
	const entry = "manifest-worker-retry.test.cjs"
	const progress = "已找到清单，下一步检查 " + entry
	project, note := projectBotWorkerMemoryFixture(t, s, a, entry)
	bridge := &projectBotBridge{server: s, project: project, turn: worker, ctx: ctx}
	if _, err := bridge.applyTool(ctx, "save_progress", "", "已找到清单", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := bridge.projectMemoryHints(ctx, entry, false); len(got) != 1 || got[0].ID != note.ID {
		t.Fatalf("Worker could not read the source memory: %+v", got)
	}
	if _, err := bridge.applyTool(ctx, "save_progress", "", progress, "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	finish(worker, errors.New("fixture Worker interrupted"))
	if _, err := bridge.applyTool(ctx, "save_progress", "", "过期进程尝试覆盖进度", "", 0, "", nil); !errors.Is(err, errBotConflict) {
		t.Fatalf("an exited Worker could update progress: %v", err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "继续核对快照清单", RequestID: "resume"}); err != nil {
		t.Fatal(err)
	}
	chat := claim()
	if !chat.chat() {
		t.Fatalf("expected chat: %+v", chat)
	}
	if _, err := (&projectBotBridge{server: s, turn: chat}).applyChatTool(ctx, "control_work", projectBotChatAction{MessageID: chat.ChatThrough, TaskID: worker.TaskID, Control: "resume"}); err != nil {
		t.Fatal(err)
	}
	finish(chat, nil)
	finish(claim(), nil) // The coordinator observes the interrupted turn before the Worker runs again.
	retry := claim()
	if retry.ID == worker.ID || retry.TaskID != worker.TaskID || retry.TaskRevision != worker.TaskRevision {
		t.Fatalf("resume changed the task or reused the old turn: first=%+v retry=%+v", worker, retry)
	}
	saved, err := loadProjectBotWorkerProgress(ctx, s.db, retry)
	if err != nil || saved.Text != progress || len(saved.Dependencies) != 1 || saved.Dependencies[0].ID != note.ID {
		t.Fatalf("latest progress lost text or provenance: %+v, %v", saved, err)
	}
	newPrompt := func() *projectMemoryPromptReader {
		return &projectMemoryPromptReader{
			bridge:  &projectBotBridge{server: s, project: project, turn: retry, ctx: ctx},
			payload: map[string]any{"workerProgress": saved},
			query:   "继续核对快照清单",
		}
	}
	readProgress := func(prompt *projectMemoryPromptReader) string {
		t.Helper()
		var input struct{ WorkerProgress string }
		if err := json.NewDecoder(prompt).Decode(&input); err != nil {
			t.Fatal(err)
		}
		return input.WorkerProgress
	}
	allowed := newPrompt()
	if got := readProgress(allowed); got != progress || len(allowed.bridge.projectMemoryDependencies()) != 1 {
		t.Fatalf("valid progress did not reach the retry with its source: %q", got)
	}
	queued := newPrompt()
	if _, err := s.changeProjectMemoryNote(ctx, project, note.ID, "forget", "", 1); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(queued)
	if err != nil || strings.Contains(string(raw), entry) || !strings.Contains(string(raw), `"workerProgress":""`) {
		t.Fatalf("forgotten memory returned through queued progress: %s, %v", raw, err)
	}
	if got := queued.bridge.projectMemoryDependencies(); len(got) != 0 {
		t.Fatalf("retry inherited revoked sources: %+v", got)
	}
	retry.TaskRevision++
	if got, err := loadProjectBotWorkerProgress(ctx, s.db, retry); err != nil || got.Text != "" {
		t.Fatalf("progress from old requirements leaked into a new revision: %q, %v", got.Text, err)
	}
}

func TestProjectBotConversationalStopPreservesNewerMessages(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "把这次工作先停掉", RequestID: "stop"})
	if err != nil {
		t.Fatal(err)
	}
	var stopID int64
	if err := s.db.QueryRowContext(ctx, `select id from project_bot_events where assignment_id=? and kind='chat'`, a.ID).Scan(&stopID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "停下后告诉我现在的进度", RequestID: "followup"}); err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || chat.ChatThrough <= stopID {
		t.Fatalf("chat did not claim both messages: %+v, %v", chat, err)
	}
	bridge := &projectBotBridge{server: s, turn: chat}
	if _, err := bridge.applyChatTool(ctx, "control_work", projectBotChatAction{MessageID: stopID, Control: "stop"}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	next, err := s.claimProjectBotTurn(ctx)
	if err != nil || next.ChatThrough != chat.ChatThrough || next.Assignment.chatCursor != stopID {
		t.Fatalf("stop discarded the newer message: %+v, %v", next, err)
	}
}

func TestProjectBotCoordinatorRespectsConcurrentChatChanges(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "检查计算", RequestID: "work"})
	if err != nil {
		t.Fatal(err)
	}
	planning, err := s.claimProjectBotTurn(ctx)
	if err != nil || planning.ID == "" || planning.chat() {
		t.Fatalf("claim planning: %+v, %v", planning, err)
	}
	planner := &projectBotBridge{server: s, turn: planning}
	if _, err := planner.applyTool(ctx, "create_task", "计算", "检查原有逻辑", "", 0, "research", nil); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := s.db.QueryRowContext(ctx, `select id from project_bot_tasks where assignment_id=?`, a.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "只检查空值", RequestID: "revise"}); err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim chat: %+v, %v", chat, err)
	}
	bridge := &projectBotBridge{server: s, turn: chat}
	if _, err := bridge.applyChatTool(ctx, "update_task", projectBotChatAction{MessageID: chat.ChatThrough, TaskID: taskID, Text: "只检查空值"}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := planner.applyTool(ctx, "update_task", "", "检查所有输入", taskID, 0, "", nil); err == nil {
		t.Fatal("the old coordinator replaced a newer user instruction")
	}
	var instruction string
	if err := s.db.QueryRowContext(ctx, `select instruction from project_bot_tasks where id=?`, taskID).Scan(&instruction); err != nil || instruction != "只检查空值" {
		t.Fatalf("task instruction=%q, err=%v", instruction, err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "停止计算任务", RequestID: "stop-task"}); err != nil {
		t.Fatal(err)
	}
	stop, err := s.claimProjectBotTurn(ctx)
	if err != nil || !stop.chat() {
		t.Fatalf("claim stop: %+v, %v", stop, err)
	}
	bridge.turn = stop
	if _, err := bridge.applyChatTool(ctx, "control_work", projectBotChatAction{MessageID: stop.ChatThrough, TaskID: taskID, Control: "stop"}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, stop, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := planner.applyTool(ctx, "create_task", "计算", "检查原有逻辑", "", 0, "research", nil); err == nil {
		t.Fatal("the old coordinator recreated a task the user stopped")
	}
	if _, err := planner.applyTool(ctx, "create_task", "文档", "检查文档", "", 0, "research", nil); err != nil {
		t.Fatalf("a scoped stop prevented unrelated work: %v", err)
	}
	var docsID string
	if err := s.db.QueryRowContext(ctx, `select id from project_bot_tasks where assignment_id=? and title='文档'`, a.ID).Scan(&docsID); err != nil {
		t.Fatal(err)
	}
	if _, err := planner.applyTool(ctx, "ask", "", "文档用哪种格式？", docsID, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	var questionID string
	if err := s.db.QueryRowContext(ctx, `select id from project_bot_questions where task_id=? and closed=0`, docsID).Scan(&questionID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "用 Markdown", RequestID: "answer-docs"}); err != nil {
		t.Fatal(err)
	}
	answer, err := s.claimProjectBotTurn(ctx)
	if err != nil || !answer.chat() {
		t.Fatalf("claim answer: %+v, %v", answer, err)
	}
	bridge.turn = answer
	if _, err := bridge.applyChatTool(ctx, "answer_question", projectBotChatAction{MessageID: answer.ChatThrough, QuestionID: questionID}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, answer, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := planner.applyTool(ctx, "ask", "", "文档用哪种格式？", docsID, 0, "", nil); err == nil {
		t.Fatal("old coordinator reopened a question already answered in chat")
	}
	if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: "单独检查支付日志，只排查超时", RequestID: "create-payment"}); err != nil {
		t.Fatal(err)
	}
	create, err := s.claimProjectBotTurn(ctx)
	if err != nil || !create.chat() {
		t.Fatalf("claim creation: %+v, %v", create, err)
	}
	bridge.turn = create
	if _, err := bridge.applyChatTool(ctx, "create_task", projectBotChatAction{MessageID: create.ChatThrough, Kind: "research", Title: "支付日志", Text: "只排查超时"}); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, create, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := planner.applyTool(ctx, "create_task", "支付日志", "检查所有失败", "", 0, "research", nil); err == nil {
		t.Fatal("old coordinator created a second task with conflicting instructions after chat had already arranged it")
	}
	if _, err := planner.applyTool(ctx, "create_task", "部署配置", "检查配置是否可读", "", 0, "research", nil); err != nil {
		t.Fatalf("creating a task in chat prevented unrelated work: %v", err)
	}
}

func TestProjectBotChatExitRecoveryPreservesWorkStateAndFailedMessage(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "解释上一轮的结果", RequestID: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim chat: %+v, %v", chat, err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", false, fmt.Errorf("fixture Agent failure")); err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, context.Canceled); err != nil {
		t.Fatal(err)
	}
	current, err := loadProjectBotAssignment(ctx, s.db, a.ProjectID, a.ID)
	if err != nil || current.State != "open" || !current.chatNeedsRetry || current.chatActive != "" || current.chatCursor != 0 {
		t.Fatalf("exit recovery changed work state or re-armed a known failed request: %+v, %v", current, err)
	}
	if next, err := s.claimProjectBotTurn(ctx); err != nil || next.ID != "" {
		t.Fatalf("the failed request was retried without another message: %+v, %v", next, err)
	}
}

func TestProjectBotChatOrderChangesComposeAndReplay(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "给 B 提高优先级，但先等 A", RequestID: "order"})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim chat: %+v, %v", chat, err)
	}
	bridge := &projectBotBridge{server: s, turn: chat}
	for _, title := range []string{"A", "B"} {
		if _, err := bridge.applyChatTool(ctx, "create_task", projectBotChatAction{MessageID: chat.ChatThrough, Kind: "research", Title: title, Text: title}); err != nil {
			t.Fatal(err)
		}
	}
	var first, second string
	if err := s.db.QueryRowContext(ctx, `select
(select id from project_bot_tasks where assignment_id=? and title='A'),
(select id from project_bot_tasks where assignment_id=? and title='B')`, a.ID, a.ID).Scan(&first, &second); err != nil {
		t.Fatal(err)
	}
	priority := 20
	if _, err := bridge.applyChatTool(ctx, "update_task", projectBotChatAction{MessageID: chat.ChatThrough, TaskID: second, Priority: &priority}); err != nil {
		t.Fatal(err)
	}
	if _, err := bridge.applyChatTool(ctx, "update_task", projectBotChatAction{MessageID: chat.ChatThrough, TaskID: second, Dependencies: []string{first}}); err != nil {
		t.Fatal(err)
	}
	priority = 40
	if _, err := bridge.applyChatTool(ctx, "update_task", projectBotChatAction{MessageID: chat.ChatThrough, TaskID: second, Priority: &priority, Dependencies: []string{}}); err != nil {
		t.Fatal(err)
	}
	var actual int
	var hasDependency bool
	if err := s.db.QueryRowContext(ctx, `select priority,exists(select 1 from project_bot_dependencies where task_id=? and precedent_id=?)
from project_bot_tasks where id=?`, second, first, second).Scan(&actual, &hasDependency); err != nil || actual != 20 || !hasDependency {
		t.Fatalf("priority and dependency did not compose or replay safely: priority=%d dependency=%v err=%v", actual, hasDependency, err)
	}
}

func TestProjectBotPromptRetainsReferencesOnlyWithVisibleMessages(t *testing.T) {
	events := []projectBotEvent{
		{ID: 1, Kind: "task_reference", Text: "A reference without its source in this history page"},
		{ID: 3, Kind: "work", Text: "Legacy request"},
		{ID: 4, Kind: "task_reference", Text: "Legacy reference"},
		{ID: 6, Kind: "chat", Text: "Previous message"},
		{ID: 7, Kind: "task_reference", Text: "Previous reference"},
		{ID: 9, Kind: "chat", Text: "Current message"},
		{ID: 10, Kind: "task_reference", Text: "Current reference"},
		{ID: 12, Kind: "chat", Text: "Later message"},
		{ID: 13, Kind: "task_reference", Text: "Later reference"},
	}
	for _, test := range []struct {
		name string
		turn projectBotTurn
		want string
	}{
		{"chat", projectBotTurn{ChatThrough: 9}, "3,4,6,7,9,10"},
		{"coordinator", projectBotTurn{}, "3,4,6,7"},
		{"worker", projectBotTurn{TaskID: "worker-task"}, "3,4"},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := append([]projectBotEvent(nil), events...)
			var ids []string
			for _, event := range projectBotPromptEvents(input, test.turn, 6, nil) {
				ids = append(ids, fmt.Sprint(event.ID))
			}
			if got := strings.Join(ids, ","); got != test.want {
				t.Fatalf("prompt event IDs = %s, want %s", got, test.want)
			}
		})
	}
	t.Run("pending message and references already supplied", func(t *testing.T) {
		input := append([]projectBotEvent(nil), events...)
		got := projectBotPromptEvents(input, projectBotTurn{ChatThrough: 9}, 6, map[int64]bool{9: true})
		if len(got) != 4 || got[3].ID != 7 {
			t.Fatalf("pending message or references were duplicated: %+v", got)
		}
	})
	t.Run("history limit", func(t *testing.T) {
		input := []projectBotEvent{{ID: 1, Kind: "work"}, {ID: 2, Kind: "task_reference"}}
		for id := int64(3); id <= 19; id++ {
			input = append(input, projectBotEvent{ID: id, Kind: "report"})
		}
		got := projectBotPromptEvents(input, projectBotTurn{}, 0, nil)
		if len(got) != 17 || got[0].ID != 3 || got[len(got)-1].ID != 19 {
			t.Fatalf("history trimming separated a reference from its source: %+v", got)
		}
	})
}

func TestProjectBotPromptAnchorsSendEachSourceOnce(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
		Mode: "work", Text: "Original work instruction.", RequestID: "single-source",
	})
	if err != nil {
		t.Fatal(err)
	}
	var first int64
	if err := s.db.QueryRow(`select id from project_bot_events where assignment_id=? and kind='work'`, a.ID).Scan(&first); err != nil {
		t.Fatal(err)
	}
	prompt := map[string]any{}
	included := map[int64]bool{}
	if err := loadProjectBotPromptAnchors(ctx, s.db, a.ID, "", prompt, included); err != nil {
		t.Fatal(err)
	}
	if len(prompt) != 1 || prompt["latestUserInstructions"] != "Original work instruction." || !included[first] {
		t.Fatalf("original and latest work reused the same source: %+v %v", prompt, included)
	}
	if _, err := s.db.Exec(`update project_bot_events set kind='chat' where id=?`, first); err != nil {
		t.Fatal(err)
	}
	clear(prompt)
	if err := loadProjectBotPromptAnchors(ctx, s.db, a.ID, "", prompt, included); err != nil || len(prompt) != 0 {
		t.Fatalf("original request was repeated from pending chat: %+v %v", prompt, err)
	}
}

func TestProjectBotProgressQuestionsDoNotInterruptCoordinator(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "work", Text: "检查计算", RequestID: "work"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || turn.ID == "" || turn.chat() {
		t.Fatalf("claim coordinator: %+v, %v", turn, err)
	}
	bridge := &projectBotBridge{server: s, turn: turn}
	send := func(key, text string, taskIDs ...string) {
		t.Helper()
		if _, err := s.acceptProjectBotMessage(ctx, a.ProjectID, a.ID, "", projectBotInput{Mode: "chat", Text: text, RequestID: key, TaskIDs: taskIDs}); err != nil {
			t.Fatal(err)
		}
	}
	send("status", "做到哪了？")
	send("status-again", "目前进度如何？")
	send("status-conversational", "查一下进度")
	send("status-conversational-again", "现在进度怎么样了？")
	if _, err := bridge.applyTool(ctx, "create_task", "核对计算", "检查计算规则", "", 0, "research", nil); err != nil {
		t.Fatalf("a read-only progress question stopped the coordinator: %v", err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim status questions: %+v, %v", chat, err)
	}
	reply, quiet, err := s.executeProjectBotTurn(ctx, chat)
	if err != nil || !quiet || !strings.Contains(reply, "已完成 0/1 项任务") {
		t.Fatalf("the status-only batch did not use recorded facts: %q quiet=%v err=%v", reply, quiet, err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, reply, quiet, nil); err != nil {
		t.Fatal(err)
	}
	send("status-with-instruction", "查一下进度，先暂停 B")
	if _, err := bridge.applyTool(ctx, "create_task", "检查打包", "核对打包脚本", "", 0, "research", nil); err != errProjectBotPendingChat {
		t.Fatalf("a progress question with a new instruction bypassed chat coordination: %v", err)
	}
	chat, err = s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatalf("claim the combined message: %+v, %v", chat, err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `insert into tasks(id,project_id,title,description,status,created_at,updated_at) values('board-item',?,'检查草稿','','todo',?,?)`, a.ProjectID, time.Now().UTC(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	send("status-with-reference", "做到哪了？", "board-item")
	if _, err := bridge.applyTool(ctx, "create_task", "检查打包", "核对打包脚本", "", 0, "research", nil); err != errProjectBotPendingChat {
		t.Fatalf("a message with a task reference bypassed chat coordination: %v", err)
	}
}
