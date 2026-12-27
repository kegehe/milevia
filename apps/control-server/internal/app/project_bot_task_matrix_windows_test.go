//go:build windows

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProjectBotLiveTaskMatrix(t *testing.T) {
	if os.Getenv("MILEVIA_TEST_LIVE_PROJECT_BOT") != "1" {
		t.Skip("requires an authenticated local Claude CLI")
	}
	for _, scenario := range []struct {
		name, request string
		files         []string
		versions      int64
	}{
		{"read-only consultation", "请读取 README.md 的第一行并原样回复。我只想核对现状，不要派子任务，也不要改任何文件。", nil, 0},
		{"document-only delivery", "只在 plan.md 写一份登录失败处理方案，明确失败提示、重试和回归测试。保留所有现有文件，执行 node check-plan.cjs 验证内容，通过组合验收再交付。", []string{"plan.md"}, 1},
		{"serial implementation", "请拆成两个有依赖的代码任务。先新增 config.cjs，导出 {limit: 7}，用 node check-config.cjs 验证。第二项必须在第一项通过后开始，让 app.cjs 的 limit 函数从 config.cjs 读取值并返回，用 node check-app.cjs 验证。保留所有检查脚本，组合验收后交付。", []string{"config.cjs", "app.cjs"}, 2},
		{"parallel implementation", "把两个独立代码任务同时派给两个 Agent，不设依赖。第一项只新增 first.cjs，导出 {value: 11}，并执行 node check-first.cjs。第二项只新增 second.cjs，导出 {value: 22}，并执行 node check-second.cjs。两项都要独立检查并在组合版本验收后交付，原文件保留。", []string{"first.cjs", "second.cjs"}, 2},
		{"check existing behavior", "请委托一个代码 Agent 执行 node check-baseline.cjs，验证 app.cjs 默认值为 0，并由协调者独立复跑。通过就保留现有文件和检查回执；失败时才修复并复验。", nil, 0},
		{"reproduce and repair", "app.cjs 的 limit 默认应该返回 5。请先让执行者在改动前跑 node check-limit.cjs 并保留失败回执，再只修 app.cjs。用同一条命令复验，由协调者独立检查并完成组合验收。请保留检查脚本及其余文件。", []string{"app.cjs"}, 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			fixture := map[string]string{
				"README.md":        "# MILEVIA-TASK-MATRIX-FIXTURE\n这是测试用的小项目。\n",
				"app.cjs":          "exports.limit = () => 0;\n",
				"check-plan.cjs":   "const assert=require('node:assert/strict');const text=require('node:fs').readFileSync('plan.md','utf8');for(const word of ['失败','重试','回归']) assert.ok(text.includes(word),word);\n",
				"check-config.cjs": "require('node:assert/strict').equal(require('./config.cjs').limit,7);\n",
				"check-app.cjs":    "const assert=require('node:assert/strict');const config=require('./config.cjs');const app=require('./app.cjs');assert.equal(app.limit(),7);config.limit=9;assert.equal(app.limit(),9);\n",
			}
			switch scenario.name {
			case "parallel implementation":
				fixture["check-first.cjs"] = "require('node:assert/strict').equal(require('./first.cjs').value,11);\n"
				fixture["check-second.cjs"] = "require('node:assert/strict').equal(require('./second.cjs').value,22);\n"
			case "check existing behavior":
				fixture["check-baseline.cjs"] = "require('node:assert/strict').equal(require('./app.cjs').limit(),0);\n"
			case "reproduce and repair":
				fixture["check-limit.cjs"] = "require('node:assert/strict').equal(require('./app.cjs').limit(),5);\n"
			}
			for name, contents := range fixture {
				if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
			defer cancel()
			s := projectBotTestServer(t, root)
			bot := &projectBotRuntime{wake: make(chan struct{}, 1), done: make(chan struct{})}
			s.projectBot = bot
			go s.runProjectBot(bot, s.executeProjectBotTurn)
			web := httptest.NewServer(s.routes())
			defer web.Close()
			const path = "/api/projects/bot-project/bots"
			matrixBotRequest(t, ctx, web, http.MethodPut, path+"/settings", map[string]bool{"enabled": true}, nil)
			var a projectBotAssignment
			matrixBotRequest(t, ctx, web, http.MethodPost, path+"/assignments", projectBotInput{RequestID: "matrix", Text: scenario.request}, &a)
			detail := waitForMatrixBot(t, ctx, web, path+"/assignments/"+a.ID, scenario.versions)
			switch scenario.name {
			case "read-only consultation":
				var reply, evidence bool
				for _, event := range detail.Events {
					reply = reply || event.Kind == "bot" && strings.Contains(event.Text, "MILEVIA-TASK-MATRIX-FIXTURE")
					evidence = evidence || event.Kind == "evidence" && strings.HasPrefix(event.Text, "README.md @ ")
				}
				if detail.Assignment.Result != 0 || len(detail.Tasks) != 0 || !reply || !evidence {
					t.Errorf("read-only request: tasks=%d version=%d reply=%t source-read=%t", len(detail.Tasks), detail.Assignment.Result, reply, evidence)
				}
			case "check existing behavior":
				var reviewed bool
				for _, check := range detail.Checks {
					reviewed = reviewed || (check.Reviewer && check.Current && check.State == "passed" && strings.Contains(check.Command, "check-baseline.cjs"))
				}
				if detail.Assignment.Result != 0 || len(detail.Changes) != 0 || len(detail.Tasks) != 1 ||
					detail.Tasks[0].Kind != "code" || detail.Tasks[0].State != "done" || !reviewed {
					for _, check := range detail.Checks {
						t.Logf("check reviewer=%t current=%t state=%s command=%s", check.Reviewer, check.Current, check.State, check.Command)
					}
					t.Errorf("expected independent verification without a new result: version=%d changes=%d tasks=%+v reviewed=%t", detail.Assignment.Result, len(detail.Changes), detail.Tasks, reviewed)
				}
			default:
				files, err := projectBotOverlay(ctx, s.db, a.ID, detail.Assignment.Result, "")
				if err != nil || len(files) != len(scenario.files) {
					t.Fatalf("unexpected candidate file count: %d, want %d: %v", len(files), len(scenario.files), err)
				}
				for _, name := range scenario.files {
					if f, ok := files[name]; !ok || f.Deleted || len(f.Data) == 0 {
						t.Errorf("candidate is missing %s", name)
					}
				}
				if detail.Assignment.Result != scenario.versions {
					t.Errorf("expected exactly %d adopted versions for actual changes, got %d", scenario.versions, detail.Assignment.Result)
				}
				if len(detail.GoalReview) != len(scenario.files) {
					t.Errorf("expected %d signed goals, got %+v", len(scenario.files), detail.GoalReview)
				}
				for _, goal := range detail.GoalReview {
					if goal.Finding == "" || len(goal.Proofs) == 0 {
						t.Errorf("goal %s has no signed result or proof", goal.TaskID)
					}
				}
				if scenario.name == "serial implementation" {
					var ordered bool
					err := s.db.QueryRowContext(ctx, `select exists(
select 1 from project_bot_dependencies d
join project_bot_candidates before_c on before_c.task_id=d.precedent_id
join project_bot_candidates after_c on after_c.task_id=d.task_id
join project_bot_adoptions before_a on before_a.candidate_id=before_c.id
join project_bot_adoptions after_a on after_a.candidate_id=after_c.id
join project_bot_candidate_files before_f on before_f.candidate_id=before_c.id and before_f.path_key='config.cjs'
join project_bot_candidate_files after_f on after_f.candidate_id=after_c.id and after_f.path_key='app.cjs'
where before_a.assignment_id=? and after_a.assignment_id=? and before_a.version<after_a.version)`, a.ID, a.ID).Scan(&ordered)
					if err != nil || !ordered {
						t.Errorf("config task was not adopted as an explicit predecessor: %t, %v", ordered, err)
					}
				}
				if scenario.name == "parallel implementation" {
					matrixBotAssertParallel(t, s, a.ID, detail.Tasks)
				}
				if scenario.name == "reproduce and repair" {
					matrixBotAssertRepair(t, s, a.ID)
				}
			}
			for name, expected := range fixture {
				content, err := os.ReadFile(filepath.Join(root, name))
				if err != nil || string(content) != expected {
					t.Errorf("original %s changed: %v", name, err)
				}
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != len(fixture) {
				t.Errorf("unexpected files in original: got %d, want %d: %v", len(entries), len(fixture), err)
			}
			t.Logf("result=%d tasks=%d checks=%d signed goals=%d", detail.Assignment.Result, len(detail.Tasks), len(detail.Checks), len(detail.GoalReview))
		})
	}
}

func matrixBotAssertRepair(t *testing.T, s *Server, assignment string) {
	t.Helper()
	var repaired bool
	err := s.db.QueryRow(`with checks as (
	select k.rowid,k.candidate_id,k.generation,k.reviewer,k.state from project_bot_checks k
	join project_bot_candidates c on c.id=k.candidate_id where c.assignment_id=?
	and json_extract(k.command,'$.program')='node' and json_extract(k.command,'$.args[0]')='check-limit.cjs'
)
select exists(select 1 from checks initial join checks fixed on fixed.candidate_id=initial.candidate_id
join checks review on review.candidate_id=fixed.candidate_id and review.generation=fixed.generation
where initial.generation<fixed.generation and initial.rowid<fixed.rowid and fixed.rowid<review.rowid
and initial.reviewer=0 and initial.state='failed' and fixed.reviewer=0 and fixed.state='passed'
and review.reviewer=1 and review.state='passed')`, assignment).Scan(&repaired)
	if err != nil || !repaired {
		t.Errorf("expected recorded failure before edit, Worker pass after edit, and later independent pass: %t %v", repaired, err)
	}
}

func matrixBotAssertParallel(t *testing.T, s *Server, assignment string, tasks []projectBotTask) {
	t.Helper()
	if len(tasks) != 2 || len(tasks[0].DependsOn) != 0 || len(tasks[1].DependsOn) != 0 {
		t.Fatalf("expected two tasks without dependencies: %+v", tasks)
	}
	var overlap bool
	err := s.db.QueryRow(`select exists(
select 1 from project_bot_turns first join project_bot_turns second on second.assignment_id=first.assignment_id
where first.assignment_id=? and first.task_id=? and second.task_id=?
and first.state='finished' and second.state='finished'
and julianday(first.created_at)<julianday(second.ended_at)
and julianday(second.created_at)<julianday(first.ended_at))`, assignment, tasks[0].ID, tasks[1].ID).Scan(&overlap)
	if err != nil || !overlap {
		t.Errorf("independent Worker turns did not overlap: %t %v", overlap, err)
	}
}

func matrixBotRequest(t *testing.T, ctx context.Context, web *httptest.Server, method, path string, input, result any) {
	t.Helper()
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	r, err := http.NewRequestWithContext(ctx, method, web.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	reply, err := web.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer reply.Body.Close()
	if reply.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(reply.Body, 2000))
		t.Fatalf("%s %s returned %d: %s", method, path, reply.StatusCode, detail)
	}
	if result != nil {
		if err := json.NewDecoder(reply.Body).Decode(result); err != nil {
			t.Fatal(err)
		}
	}
}

func waitForMatrixBot(t *testing.T, ctx context.Context, web *httptest.Server, path string, versions int64) projectBotDetail {
	t.Helper()
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	for {
		var detail projectBotDetail
		matrixBotRequest(t, ctx, web, http.MethodGet, path, nil, &detail)
		if !detail.Active && (detail.ChatNeedsRetry || len(detail.Questions) > 0) {
			for _, event := range detail.Events {
				if event.Kind == "status" || event.Kind == "question" {
					t.Logf("%s: %s", event.Kind, truncateBotRunes(event.Text, 400))
				}
			}
			t.Fatalf("Bot blocked: retry=%t, questions=%d, result=%d", detail.ChatNeedsRetry, len(detail.Questions), detail.Assignment.Result)
		}
		if !detail.Active && (versions == 0 && !detail.ChatPending && !detail.Queued && len(detail.Events) > 1 ||
			versions > 0 && detail.ResultDeliverable && detail.Assignment.Result >= versions) {
			return detail
		}
		select {
		case <-ctx.Done():
			t.Fatalf("Bot state=%s result=%d tasks=%d: %v", detail.Assignment.State, detail.Assignment.Result, len(detail.Tasks), ctx.Err())
		case <-poll.C:
		}
	}
}
