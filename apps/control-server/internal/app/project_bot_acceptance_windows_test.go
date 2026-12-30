//go:build windows

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

func TestProjectBotAcceptanceDeduplicatesCodeDispatch(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if _, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{
		Mode: "code", Text: "让 alpha 返回 11", RequestID: "duplicate",
	}); err != nil {
		t.Fatal(err)
	}
	bridge := projectBotBridge{server: s, turn: claimProjectBotRegressionTurn(t, s)}
	draft := projectBotChatAction{Title: "调整 alpha", Text: "让 alpha 返回 11", Kind: "code", requireAcceptance: true,
		Acceptance: []projectBotAcceptanceCheck{{Behavior: "alpha 返回 11", Command: projectBotCheckCommand{Program: "node", Args: []string{"alpha-check.cjs", "11"}}}}}
	created, err := bridge.applyProjectBotTool(ctx, "create_task", draft, false)
	if err != nil || !strings.HasPrefix(created, projectBotTaskCreated) {
		t.Fatalf("create task: %s %v", created, err)
	}
	draft.Title = "同一项修改"
	draft.Acceptance = nil
	if reused, err := bridge.applyProjectBotTool(ctx, "create_task", draft, false); err != nil || !strings.Contains(reused, strings.TrimPrefix(created, projectBotTaskCreated)) {
		t.Fatalf("expected to reuse task: %s %v", reused, err)
	}
}

func TestProjectBotAcceptanceFollowsUserScope(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	alpha := projectBotAcceptanceCheck{Behavior: "alpha 返回 11", Command: projectBotCheckCommand{Program: "node", Args: []string{"alpha-check.cjs", "11"}}}
	beta := projectBotAcceptanceCheck{Behavior: "beta 返回 7", Command: projectBotCheckCommand{Program: "node", Args: []string{"beta-check.cjs"}}}
	var assignment string
	receive := func(text, key string) *projectBotBridge {
		t.Helper()
		a, err := s.acceptProjectBotMessage(ctx, "bot-project", assignment, "", projectBotInput{Mode: "chat", Text: text, RequestID: key})
		if err != nil {
			t.Fatal(err)
		}
		assignment = a.ID
		turn := claimProjectBotRegressionTurn(t, s)
		if !turn.chat() {
			t.Fatal("expected a chat turn")
		}
		return &projectBotBridge{server: s, turn: turn}
	}
	create := func(b *projectBotBridge, check projectBotAcceptanceCheck) string {
		t.Helper()
		out, err := b.applyChatTool(ctx, "create_task", projectBotChatAction{
			MessageID: b.turn.ChatThrough, Kind: "code", Title: check.Behavior, Text: check.Behavior,
			Acceptance: []projectBotAcceptanceCheck{check}, requireAcceptance: true,
		})
		if err != nil || !strings.HasPrefix(out, projectBotTaskCreated) {
			t.Fatalf("create task: %s %v", out, err)
		}
		return strings.TrimPrefix(out, projectBotTaskCreated)
	}
	first := receive(alpha.Behavior, "alpha")
	alphaTask := create(first, alpha)
	finishProjectBotRegressionTurn(t, s, first.turn, nil)
	second := receive(beta.Behavior, "beta")
	create(second, beta)
	plan, err := loadProjectBotAcceptance(ctx, s.db, second.turn.Assignment)
	if err != nil || plan == nil || len(plan.Checks) != 2 || plan.Checks[0].Behavior != alpha.Behavior || plan.Checks[1].Behavior != beta.Behavior {
		t.Fatalf("adding work dropped existing acceptance: %+v %v", plan, err)
	}
	finishProjectBotRegressionTurn(t, s, second.turn, nil)
	third := receive("撤回 alpha，只保留 beta 的要求", "withdraw")
	if _, err := third.applyChatTool(ctx, "control_work", projectBotChatAction{
		MessageID: third.turn.ChatThrough, TaskID: alphaTask, Control: "stop",
		Acceptance: []projectBotAcceptanceCheck{beta}, requireAcceptance: true,
	}); err != nil {
		t.Fatal(err)
	}
	plan, err = loadProjectBotAcceptance(ctx, s.db, third.turn.Assignment)
	if err != nil || plan == nil || len(plan.Checks) != 1 || plan.Checks[0].Behavior != beta.Behavior {
		t.Fatalf("user withdrawal did not adjust acceptance: %+v %v", plan, err)
	}
}

func TestProjectBotAcceptanceChecksCombinedResult(t *testing.T) {
	if _, err := exec.LookPath("node.exe"); err != nil {
		t.Skip("requires local Node")
	}
	for _, scenario := range []struct {
		name, beta string
		pass       bool
	}{
		{"omitted from task", "0", false},
		{"both requirements met", "7", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			root, revision := projectBotGitFixture(t)
			s := projectBotTestServer(t, root)
			const request = "让 alpha 返回 11，beta 返回 7。两项都要通过。"
			a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: request, RequestID: "requirements"})
			if err != nil {
				t.Fatal(err)
			}
			project, err := s.getProjectByID(ctx, a.ProjectID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec("update project_bot_assignments set revision=? where id=?", revision, a.ID); err != nil {
				t.Fatal(err)
			}
			claim := func() *projectBotBridge {
				t.Helper()
				return &projectBotBridge{server: s, turn: claimProjectBotRegressionTurn(t, s), project: project, revision: revision, ctx: ctx, token: "fixture"}
			}
			chat := claim()
			chat.ready.Store(true)
			args := map[string]any{"messageId": chat.turn.ChatThrough, "kind": "code", "title": "调整函数", "text": "将 alpha 改为 11"}
			makeTask := func() string {
				t.Helper()
				call, err := json.Marshal(map[string]any{"id": 1, "method": "tools/call", "params": map[string]any{"name": "create_task", "arguments": args}})
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(call))
				req.Header.Set("Authorization", "Bearer fixture")
				rec := httptest.NewRecorder()
				chat.ServeHTTP(rec, req)
				var reply struct {
					Result struct{ Content []struct{ Text string } }
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || len(reply.Result.Content) != 1 {
					t.Fatalf("tool response %s: %v", rec.Body.String(), err)
				}
				return reply.Result.Content[0].Text
			}
			if reply := makeTask(); !strings.Contains(reply, "完整验收清单") {
				t.Fatalf("dispatch without original acceptance checks: %s", reply)
			}
			alpha := projectBotCheckCommand{Program: "node", Args: []string{"alpha-check.cjs", "11"}}
			beta := projectBotCheckCommand{Program: "node", Args: []string{"beta-check.cjs"}}
			args["acceptance"] = []projectBotAcceptanceCheck{{Behavior: "alpha 返回 11", Command: alpha}, {Behavior: "beta 返回 7", Command: beta}}
			if reply := makeTask(); !strings.HasPrefix(reply, projectBotTaskCreated) {
				t.Fatalf("dispatch with acceptance checklist: %s", reply)
			}
			finishProjectBotRegressionTurn(t, s, chat.turn, nil)
			worker := claim()
			task := worker.turn.TaskID
			before := projectBotFile{Data: []byte(projectBotFixtureCode)}
			if _, err := worker.saveCodeFile(ctx, "math.cjs", before.hash(), "exports.alpha = () => 11;\nexports.beta = () => "+scenario.beta+";\n", false); err != nil {
				t.Fatal(err)
			}
			if _, err := worker.applyTool(ctx, "report", "", "完成修改", "", 0, "", nil); err != nil {
				t.Fatal(err)
			}
			finishProjectBotRegressionTurn(t, s, worker.turn, nil)
			reviewer := claim()
			if reply, err := reviewer.verifyCandidate(ctx, task, alpha); err != nil || !strings.Contains(reply, "alpha passed") {
				t.Fatalf("candidate alpha check: %s %v", reply, err)
			}
			if _, err := reviewer.applyTool(ctx, "accept_task", "", "", task, 0, "", nil); err != nil {
				t.Fatal(err)
			}
			finishProjectBotRegressionTurn(t, s, reviewer.turn, nil)
			final := claim()
			plan, err := loadProjectBotAcceptance(ctx, s.db, final.turn.Assignment)
			if err != nil || plan == nil || plan.Source != request || len(plan.Checks) != 2 {
				t.Fatalf("acceptance checklist did not retain the original request: %+v %v", plan, err)
			}
			sign := func() error {
				_, err := final.applyTool(ctx, "confirm_goal", "", "核对组合成果", task, 0, "", nil)
				return err
			}
			if plan.Checks[0].CheckID == "" || plan.Checks[1].CheckID != "" {
				t.Fatalf("expected only alpha to have evidence on the adopted version: %+v", plan.Checks)
			}
			if err := sign(); err == nil || !strings.Contains(err.Error(), "beta 返回 7") {
				t.Fatalf("alpha check counted as beta evidence: %v", err)
			}
			if reply, err := final.verifyProjectBotResult(ctx, task, beta); err != nil || strings.Contains(reply, "beta passed") != scenario.pass {
				t.Fatalf("combined beta check: %s %v", reply, err)
			}
			if err := sign(); (err == nil) != scenario.pass {
				t.Fatalf("confirm after beta check: %v", err)
			}
			finishProjectBotRegressionTurn(t, s, final.turn, nil)
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			current, err := loadProjectBotAssignment(ctx, tx, a.ProjectID, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if ready, err := projectBotDeliveryReady(ctx, tx, current); err != nil || ready != scenario.pass {
				t.Fatalf("delivery ready = %t: %v", ready, err)
			}
			detail, err := loadProjectBotDetail(ctx, tx, current)
			wantBetaState := "failed"
			if scenario.pass {
				wantBetaState = "passed"
			}
			if err != nil || len(detail.AcceptanceChecks) != 2 || detail.AcceptanceChecks[0].State != "passed" ||
				detail.AcceptanceChecks[1] != (projectBotAcceptanceStatus{Behavior: "beta 返回 7", State: wantBetaState}) {
				t.Fatalf("public acceptance checks: %+v %v", detail.AcceptanceChecks, err)
			}
		})
	}
}
