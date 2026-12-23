package app

import (
	"context"
	"testing"
	"time"
)

func TestTaskFlowBotRechecksBoardDependenciesAndRetainsOwnership(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	const project = "bot-project"
	insertTransferTask(t, s, project, "parent", "前置", "前置", taskDone, 1)
	insertTransferTask(t, s, project, "managed", "接管", "接管", taskTodo, 2)
	insertTransferDependency(t, s, "managed", "parent")
	_, err := s.acceptProjectBotMessage(ctx, project, "", "", projectBotInput{Mode: "chat", Text: "交办任务", TaskIDs: []string{"managed"}, RequestID: "review"})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := s.claimProjectBotTurn(ctx)
	if err != nil || !chat.chat() {
		t.Fatal("claim chat", err)
	}
	_, err = (&projectBotBridge{server: s, turn: chat}).applyChatTool(ctx, "create_task", projectBotChatAction{MessageID: chat.ChatThrough, Title: "接管", Text: "检查实现", Kind: "research", BoardTaskID: "managed"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.finishProjectBotTurn(ctx, chat, "", true, nil); err != nil {
		t.Fatal(err)
	}
	taskFlowRequest(t, s, "POST", "/api/tasks/parent/reopen", "", 200)
	turn, err := s.claimProjectBotTurn(ctx)
	if err != nil || turn.TaskID != "" {
		t.Fatalf("blocked task claimed: %+v, %v", turn, err)
	}
	assertTaskStatus(t, s, "managed", taskTodo)
	if _, err := s.db.Exec(`update tasks set status='done',updated_at=? where id='parent'`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into task_orchestration_jobs(id,project_id,task_id,queue_position,status,created_at,updated_at)
 values('old-job',?,'managed',1,'applied_to_branch',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, project); err != nil {
		t.Fatal(err)
	}
	turn, err = s.claimProjectBotTurn(ctx)
	if err != nil || turn.TaskID == "" {
		t.Fatalf("unblocked task was not claimed: %+v, %v", turn, err)
	}
	assertTaskStatus(t, s, "managed", taskRunning)
	if err := s.retireLegacyOrchestrationClaims(ctx); err != nil {
		t.Fatal(err)
	}
	task, err := s.taskByID(ctx, "managed")
	if err != nil || task.Status != taskRunning || task.Bot == nil {
		t.Fatalf("legacy cleanup lost Bot ownership: %+v, %v", task, err)
	}
	if allowed, _, err := s.taskDispatchEligibility(ctx, task); err != nil || allowed {
		t.Fatalf("manual dispatch allowed: %v, %v", allowed, err)
	}
}
