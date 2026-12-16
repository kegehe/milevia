package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSupervisionSchedulerInputKeepsModerateSingleTaskDescription(t *testing.T) {
	s, _, taskID, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	startSupervisionForTest(t, s, ss.ID, now)
	description := strings.Repeat("核对切库问答与引用。", 55)
	snapshot := mustJSON(map[string]string{"description": description})
	if _, err := s.db.Exec("update supervision_tasks set task_snapshot=? where session_id=? and task_id=?", string(snapshot), ss.ID, taskID); err != nil {
		t.Fatal(err)
	}
	_, decision := decisionForTest(t, s, ss.ID, time.Now().UTC())
	raw, _, err := s.supervisionSchedulerInput(context.Background(), decision.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	var input supervisionSchedulerInput
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	if len(input.Tasks) != 1 || string(input.Tasks[0].TaskSnapshot) != string(snapshot) {
		t.Fatal("moderate single-task description requires an avoidable read_context turn")
	}
}

func TestSupervisionSchedulerInputRequestsSourcesOnDemand(t *testing.T) {
	s, _, taskID, ss, pc := supervisionPlanFixture(t)
	lease, d := decisionForTest(t, s, ss.ID, time.Now().UTC())
	load := func(executionID string) supervisionSchedulerInput {
		t.Helper()
		raw, _, err := s.supervisionSchedulerInput(context.Background(), executionID)
		if err != nil {
			t.Fatal(err)
		}
		var input supervisionSchedulerInput
		if err := json.Unmarshal(raw, &input); err != nil {
			t.Fatal(err)
		}
		return input
	}
	initial := load(d.ExecutionID)
	if len(initial.Sources) != 0 {
		t.Fatalf("initial observation should not include all project sources: %d files", len(initial.Sources))
	}
	if initial.ProjectContext == nil || len(initial.ProjectContext.Manifest.Entries) == 0 {
		t.Fatal("initial observation lost project manifest")
	}
	for _, entry := range initial.ProjectContext.Manifest.Entries {
		if entry.Path == "" || entry.SHA256 != "" || entry.Mode != 0 {
			t.Fatalf("manifest entry kept redundant fields: %+v", entry)
		}
	}
	proposal := fmt.Sprintf(`{"schemaVersion":1,"decisionId":%q,"expectedStateVersion":%d,"basisSeq":%d,"reason":"读取主源码","action":{"type":"read_context","sessionId":%q,"paths":["src/main.go"]}}`, d.ID, d.ExpectedStateVersion, d.BasisSeq, ss.ID)
	if err := finishWorkerDecisionForTest(s, d, lease, proposal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.applySupervisionAction(context.Background(), d.ID, lease); err != nil {
		t.Fatal(err)
	}
	nextLease, next := decisionForTest(t, s, ss.ID, time.Now().UTC())
	after := load(next.ExecutionID)
	if len(after.Sources) != 1 || after.Sources[0].Path != "src/main.go" || after.Sources[0].Content == "" {
		t.Fatalf("requested source was not delivered: %+v", after.Sources)
	}
	// 后续决策只保留按需读取的缺口：上游 read_context 的源码不再每轮重复打包。
	planAction := validSupervisionPlanActionForTest(ss, taskID, pc)
	if err := finishWorkerDecisionForTest(s, next, nextLease, supervisionPlanProposalForTest(next, planAction)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.applySupervisionPlanDecision(context.Background(), next.ID, nextLease); err != nil {
		t.Fatal(err)
	}
	thirdLease, third := decisionForTest(t, s, ss.ID, time.Now().UTC())
	if omitted := load(third.ExecutionID); len(omitted.Sources) != 0 {
		t.Fatalf("source repeated in later observation: %+v", omitted.Sources)
	}
	// 源码在后续观察中省略后，调度可以再次显式读取同一文件。
	reread := fmt.Sprintf(`{"schemaVersion":1,"decisionId":%q,"expectedStateVersion":%d,"basisSeq":%d,"reason":"再次读取主源码","action":{"type":"read_context","sessionId":%q,"paths":["src/main.go"]}}`, third.ID, third.ExpectedStateVersion, third.BasisSeq, ss.ID)
	if err := finishWorkerDecisionForTest(s, third, thirdLease, reread); err != nil {
		t.Fatal(err)
	}
	if _, err := s.applySupervisionAction(context.Background(), third.ID, thirdLease); err != nil {
		t.Fatal(err)
	}
	_, fourth := decisionForTest(t, s, ss.ID, time.Now().UTC())
	if again := load(fourth.ExecutionID); len(again.Sources) != 1 || again.Sources[0].Path != "src/main.go" {
		t.Fatalf("explicit re-read was not delivered: %+v", again.Sources)
	}
}

func TestSupervisionModelObservationOmitsAppliedEditContent(t *testing.T) {
	raw := json.RawMessage(`{"summary":"已实施","edits":[{"path":"src/main.go","baseSha256":"abc","content":"package main","delete":false}]}`)
	result := supervisionModelRoleResult("implementation", raw)
	var parsed supervisionImplementationResult
	if err := json.Unmarshal(result, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Summary != "已实施" || len(parsed.Edits) != 1 || parsed.Edits[0].Path != "src/main.go" || parsed.Edits[0].Content != "" {
		t.Fatalf("implementation observation kept applied content: %s", result)
	}
	payload, err := json.Marshal(map[string]any{"role": "implementation", "result": parsed})
	if err != nil {
		t.Fatal(err)
	}
	compacted := supervisionModelEventPayload("work_item.completed", payload, nil)
	if strings.Contains(string(compacted), "package main") || !strings.Contains(string(compacted), "src/main.go") {
		t.Fatalf("event observation kept applied content: %s", compacted)
	}
	review := supervisionModelRoleResult("review", json.RawMessage(`{"verdict":"pass","summary":"ok","points":[{"id":"a","passed":true,"reason":"r"}]}`))
	if !strings.Contains(string(review), `"verdict":"pass"`) {
		t.Fatalf("review result changed: %s", review)
	}
}

func TestSupervisionModelObservationKeepsVerificationOutputOnce(t *testing.T) {
	payload := json.RawMessage(`{"executionId":"check","taskId":"task","passed":false,"result":{"exitCode":1,"stderr":"assertion failed"}}`)
	details := json.RawMessage(`{"exitCode":1,"stderr":"assertion failed"}`)
	compacted := supervisionModelEventPayload("verification.completed", payload, map[string]json.RawMessage{"check": details})
	if string(compacted) != `{"executionId":"check","passed":false,"taskId":"task"}` {
		t.Fatalf("duplicate output or missing event status: %s", compacted)
	}
	for _, evidence := range []map[string]json.RawMessage{nil, {"check": json.RawMessage(`{"exitCode":0}`)}} {
		retained := supervisionModelEventPayload("verification.completed", payload, evidence)
		if !strings.Contains(string(retained), "assertion failed") {
			t.Fatalf("lost verification output with no matching evidence: %s", retained)
		}
	}
}
