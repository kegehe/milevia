package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCodebuddyPluginRuntimeTimeoutResult(t *testing.T) {
	const original = "Plugin runtime refresh settled wait exceeded 5000ms"
	for _, field := range []string{"result", "error"} {
		t.Run(field, func(t *testing.T) {
			stdin := &captureWriteCloser{}
			session := newStreamJSONSession(streamJSONSessionConfig{
				agentID: "codebuddy", label: "CodeBuddy", turnError: codebuddyTurnError,
			}, nil, stdin, nil, nil)
			sink := newRecordingTurnSink()
			if err := session.Send(AgentRunRequest{AgentID: "codebuddy", Prompt: "review"}, sink); err != nil {
				t.Fatal(err)
			}
			frame, err := json.Marshal(map[string]any{
				"type": "result", "subtype": "error_during_execution", "is_error": true, field: original,
			})
			if err != nil {
				t.Fatal(err)
			}
			session.readOutput(strings.NewReader(string(frame) + "\n"))
			select {
			case err := <-sink.finished:
				if err == nil {
					t.Fatal("插件超时未报告失败")
				}
				message := localizedErrorText(err, "任务执行失败，请查看任务日志后重试。")
				for _, want := range []string{"CodeBuddy 插件运行时初始化超时", "运行该项目的电脑", original} {
					if !strings.Contains(message, want) {
						t.Fatalf("提示缺少 %q：%s", want, message)
					}
				}
				if strings.Contains(message, "请查看任务日志后重试") {
					t.Fatalf("明确诊断被通用提示覆盖：%s", message)
				}
			default:
				t.Fatal("失败结果没有结束回合")
			}
			if len(sink.text) != 0 || strings.Count(stdin.String(), "\n") != 1 {
				t.Fatal("初始化失败不应变成助手正文或自动重发任务")
			}
		})
	}
}

func TestCodebuddyTurnErrorPreservesOtherFailures(t *testing.T) {
	for _, tc := range []struct{ raw, code, want string }{
		{"model unavailable", "", "model unavailable"},
		{"", "authentication_failed", "authentication_failed"},
		{"", "", "CodeBuddy 回合失败"},
		{"MCP server connection timed out", "", "MCP server connection timed out"},
	} {
		if got := codebuddyTurnError(tc.raw, tc.code).Error(); got != tc.want {
			t.Fatalf("codebuddyTurnError(%q, %q) = %q; want %q", tc.raw, tc.code, got, tc.want)
		}
	}
}

func TestCodebuddyTurnErrorKeepsTimeoutFromErrorField(t *testing.T) {
	const original = "Plugin runtime refresh settled wait exceeded 5000ms"
	err := codebuddyTurnError("Execution failed", original)
	if !strings.Contains(err.Error(), original) {
		t.Fatalf("error 字段的原始诊断丢失：%v", err)
	}
}

func TestCodebuddyWarningAndQoderErrorStillAllowResult(t *testing.T) {
	for _, tc := range []struct{ agent, event string }{{"codebuddy", "warning"}, {"qoder", "error"}} {
		t.Run(tc.agent+"/"+tc.event, func(t *testing.T) {
			session := newStreamJSONSession(streamJSONSessionConfig{agentID: tc.agent}, nil, &captureWriteCloser{}, nil, nil)
			sink := newRecordingTurnSink()
			if err := session.Send(AgentRunRequest{Prompt: "review"}, sink); err != nil {
				t.Fatal(err)
			}
			session.readOutput(strings.NewReader(`{"type":"` + tc.event + `","error":"diagnostic"}` + "\n" + `{"type":"result","subtype":"success","result":"ok"}`))
			select {
			case err := <-sink.finished:
				if err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatal("诊断事件打断了正常结果")
			}
			if session.stopping || len(sink.text) != 1 || sink.text[0] != "ok" {
				t.Fatal("正常回合被误判为会话失败")
			}
		})
	}
}

func TestCodebuddyTopLevelErrorStopsSessionBeforeQueuedTurn(t *testing.T) {
	stdin := &captureWriteCloser{}
	session := newStreamJSONSession(streamJSONSessionConfig{
		agentID: "codebuddy", label: "CodeBuddy", turnError: codebuddyTurnError,
	}, nil, stdin, nil, nil)
	first, queued := newRecordingTurnSink(), &turnRecordingSink{}
	if err := session.Send(AgentRunRequest{AgentID: "codebuddy", Prompt: "first"}, first); err != nil {
		t.Fatal(err)
	}
	if err := session.Send(AgentRunRequest{AgentID: "codebuddy", Prompt: "queued"}, queued); err != nil {
		t.Fatal(err)
	}
	session.readOutput(strings.NewReader(strings.Join([]string{
		`{"type":"error","error":"Plugin runtime refresh settled wait exceeded 5000ms"}`,
		`{"type":"result","subtype":"success","result":"must not complete the failed turn"}`,
	}, "\n")))
	if !session.stopping || session.terminalErr == nil || !strings.Contains(session.terminalErr.Error(), "2.184.0") {
		t.Fatalf("独立 error 帧未停止会话并保留诊断：stopping=%v err=%v", session.stopping, session.terminalErr)
	}
	select {
	case err := <-first.finished:
		t.Fatalf("进程回收前提前收尾：%v", err)
	default:
	}
	if err := session.Send(AgentRunRequest{AgentID: "codebuddy", Prompt: "retry"}, newRecordingTurnSink()); err == nil {
		t.Fatal("失败会话不应再接受消息")
	}
	// watch 在真实进程退出后调用 finish。这里独立验证其收尾契约。
	session.finish(session.terminalErr)
	select {
	case err := <-first.finished:
		if err == nil || !strings.Contains(err.Error(), "5000ms") {
			t.Fatalf("当前回合未收到原始失败：%v", err)
		}
	default:
		t.Fatal("当前回合未收尾")
	}
	queued.mu.Lock()
	defer queued.mu.Unlock()
	if len(queued.finished) != 1 || queued.finished[0] == nil {
		t.Fatalf("排队回合未收尾：%v", queued.finished)
	}
	if len(first.text) != 0 || strings.Count(stdin.String(), "\n") != 1 {
		t.Fatal("错误之后仍输出成功正文或提交了排队任务")
	}
}

func TestCodebuddyTopLevelErrorBeforePromptRejectsSend(t *testing.T) {
	session := newStreamJSONSession(streamJSONSessionConfig{
		agentID: "codebuddy", label: "CodeBuddy", turnError: codebuddyTurnError,
	}, nil, &captureWriteCloser{}, nil, nil)
	session.readOutput(strings.NewReader(`{"type":"error","error":"initialization failed"}`))
	if !session.stopping || session.terminalErr == nil || session.terminalErr.Error() != "initialization failed" {
		t.Fatalf("没有当前 sink 时丢失了启动失败：%v", session.terminalErr)
	}
	if err := session.Send(AgentRunRequest{AgentID: "codebuddy", Prompt: "first"}, newRecordingTurnSink()); err == nil || err.Error() != "initialization failed" {
		t.Fatalf("启动失败后首条消息应保留原始原因：%v", err)
	}
}

func TestCodebuddyFailureBeforeSendPersistsCause(t *testing.T) {
	for _, tc := range []struct {
		name         string
		exitErr      error
		stopping     bool
		status, want string
	}{
		{"startup-failure", codebuddyTurnError("", "Plugin runtime refresh settled wait exceeded 5000ms"), false, "failed", "Plugin runtime refresh settled wait exceeded 5000ms"},
		{"clean-exit-without-result", nil, false, "failed", "ended unexpectedly"},
		{"explicit-stop", errors.New("exit status 1"), true, "stopped", "session stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _, conversationID := seedTaskConversation(t)
			const runID = "not-yet-sent"
			seedConversationRuns(t, server, conversationID, []seededRun{{id: runID, status: "queued", at: time.Now().UTC()}})
			session := newStreamJSONSession(streamJSONSessionConfig{agentID: "codebuddy"}, nil, &captureWriteCloser{}, nil, nil)
			managed := &activeAgentSession{agent: session, runIDs: map[string]struct{}{runID: {}}, stopping: tc.stopping}
			server.mu.Lock()
			server.sessions[conversationID] = managed
			server.streamingSetups[runID] = &streamingSetup{}
			server.mu.Unlock()
			// The native process fails before Send can install its turn sink.
			session.finish(tc.exitErr)
			server.watchStreamingSession(conversationID, managed)
			var status, payload string
			if err := server.db.QueryRow(`select status from runs where id=?`, runID).Scan(&status); err != nil || status != tc.status {
				t.Fatalf("终态=%s，错误=%v", status, err)
			}
			if err := server.db.QueryRow(`select payload from events where run_id=? and type=?`, runID, "run."+tc.status).Scan(&payload); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(payload, tc.want) {
				t.Fatalf("首条输入前的错误被覆盖：%s", payload)
			}
		})
	}
}

type codebuddyFinishOrderSink struct {
	cliIntegrationSink
	start  func()
	finish func(error)
}

func (s *codebuddyFinishOrderSink) TurnStarted() {
	if s.start != nil {
		s.start()
	}
}
func (s *codebuddyFinishOrderSink) TurnFinished(err error) { s.finish(err) }

type codebuddyFailingWriteCloser struct{ write func([]byte) (int, error) }

func (w codebuddyFailingWriteCloser) Write(p []byte) (int, error) { return w.write(p) }
func (codebuddyFailingWriteCloser) Close() error                  { return nil }

func TestCodebuddyStartupFailureDuringSendPreservesCause(t *testing.T) {
	const original = "Plugin runtime refresh settled wait exceeded 5000ms"
	for _, when := range []string{"before-write", "during-write"} {
		t.Run(when, func(t *testing.T) {
			session := newStreamJSONSession(streamJSONSessionConfig{agentID: "codebuddy", label: "CodeBuddy", turnError: codebuddyTurnError}, nil, nil, nil, nil)
			fail := func() { session.readOutput(strings.NewReader(`{"type":"error","error":"` + original + `"}`)) }
			writes := 0
			session.stdin = codebuddyFailingWriteCloser{write: func([]byte) (int, error) {
				writes++
				fail()
				return 0, os.ErrClosed
			}}
			sink := &codebuddyFinishOrderSink{finish: func(error) { t.Error("Send 返回失败的回合应由调用方收尾") }}
			if when == "before-write" {
				sink.start = fail
			}
			err := session.Send(AgentRunRequest{Prompt: "review"}, sink)
			if err == nil || !strings.Contains(err.Error(), original) || errors.Is(err, os.ErrClosed) {
				t.Fatalf("原始失败被管道关闭覆盖：%v", err)
			}
			if when == "before-write" && writes != 0 {
				t.Fatal("已知启动失败后仍投递了任务")
			}
			session.finish(session.terminalErr)
		})
	}
}

func TestCodebuddyProcessExitWaitsForTurnStarted(t *testing.T) {
	session := newStreamJSONSession(streamJSONSessionConfig{agentID: "codebuddy", label: "CodeBuddy"}, nil, &captureWriteCloser{}, nil, nil)
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	finished := make(chan error, 1)
	sink := &codebuddyFinishOrderSink{start: func() { close(entered); <-release }, finish: func(err error) { finished <- err }}
	sent := make(chan error, 1)
	go func() { sent <- session.Send(AgentRunRequest{Prompt: "review"}, sink) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("未进入启动回调")
	}
	original := errors.New("startup failed")
	done := make(chan struct{})
	go func() { session.finish(original); close(done) }()
	select {
	case <-session.stopped:
	case <-time.After(time.Second):
		t.Fatal("进程退出未开始收尾")
	}
	select {
	case <-finished:
		t.Fatal("启动回调尚未结束就结束了回合")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-finished:
		if !errors.Is(err, original) {
			t.Fatalf("终态错误=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("启动回调结束后未收尾")
	}
	select {
	case err := <-sent:
		if !errors.Is(err, original) {
			t.Fatalf("并发退出时 Send 丢失原始原因：%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Send 没有返回")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("finish 没有返回")
	}
}

func TestCodebuddyDoneFollowsAllTurnCallbacks(t *testing.T) {
	session := newStreamJSONSession(streamJSONSessionConfig{agentID: "codebuddy"}, nil, &captureWriteCloser{}, nil, nil)
	finished := 0
	for range 2 {
		sink := &codebuddyFinishOrderSink{finish: func(error) {
			// A Done consumer can immediately finalize runs with a generic error.
			select {
			case <-session.Done():
				t.Error("退出通知抢在回合收尾之前发布")
			default:
			}
			session.Stop() // callbacks must remain safe to reenter the session
			finished++
		}}
		if err := session.Send(AgentRunRequest{Prompt: "review"}, sink); err != nil {
			t.Fatal(err)
		}
	}
	session.finish(codebuddyTurnError("", "initialization failed"))
	if finished != 2 {
		t.Fatalf("收尾次数=%d", finished)
	}
	select {
	case <-session.Done():
	default:
		t.Fatal("收尾完成后没有退出通知")
	}
}

// This child speaks the actual pipe protocol and deliberately stays alive after
// error without a result, reproducing CodeBuddy's failed-dispatch behavior.
func TestCodebuddyProtocolProcess(t *testing.T) {
	mode := os.Getenv("MILEVIA_CODEBUDDY_PROTOCOL_FIXTURE")
	if mode == "" {
		t.Skip("subprocess fixture")
	}
	scanner := bufio.NewScanner(os.Stdin)
	for n := 0; scanner.Scan(); n++ {
		if mode == "error" {
			if n == 0 {
				_, _ = os.Stdout.WriteString(`{"type":"error","error":"Plugin runtime refresh settled wait exceeded 5000ms"}` + "\n")
			}
			continue
		}
		_, _ = os.Stdout.WriteString(`{"type":"warning","message":"plugin refresh slow"}` + "\n" + `{"type":"result","subtype":"success","result":"ok"}` + "\n")
		if n == 1 {
			os.Exit(0)
		}
	}
	os.Exit(0)
}

func TestCodebuddyProcessFailurePersistsAndConversationRecovers(t *testing.T) {
	server, projectID, conversationID := seedTaskConversation(t)
	projectPath := t.TempDir()
	if _, err := server.db.Exec(`update conversations set agent_id='codebuddy' where id=?`, conversationID); err != nil {
		t.Fatal(err)
	}
	conversation := Conversation{ID: conversationID, ProjectID: projectID, AgentID: "codebuddy", ExecutionPolicy: "workspace_write"}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"error", "recovered"} {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "-test.run=^TestCodebuddyProtocolProcess$")
		cmd.Env = append(os.Environ(), "MILEVIA_CODEBUDDY_PROTOCOL_FIXTURE="+mode)
		configureProcessGroup(cmd)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		session := newStreamJSONSession(streamJSONSessionConfig{
			agentID: "codebuddy", label: "CodeBuddy", exitPrefix: codebuddyExitPrefix, turnError: codebuddyTurnError,
		}, cmd, stdin, stdout, stderr)
		var watchOnce sync.Once
		watch := func() { watchOnce.Do(func() { session.watch(ctx) }) }
		t.Cleanup(func() {
			session.Stop()
			watch() // setup failures must also reap the child and its pipe handles
			select {
			case <-session.processDone:
			case <-time.After(5 * time.Second):
				t.Error("测试子进程未回收")
			}
		})
		runner := &recordingStreamingRunner{sessions: []AgentSession{session}}
		taskID := ""
		for _, suffix := range []string{"first", "queued"} {
			runID := mode + "-" + suffix
			seedConversationRuns(t, server, conversationID, []seededRun{{id: runID, status: "queued", at: time.Now().UTC()}})
			if suffix == "queued" {
				taskID = createTaskForTest(t, server.routes(), projectID, mode+" queued task")
				if _, err := server.db.Exec(`insert into task_runs (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at) values (?,?,?,?,1,'queued','review','criteria','',?)`, runID+"-task", taskID, conversationID, runID, time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
				if _, err := server.db.Exec(`update tasks set status=?,last_task_run_id=? where id=?`, taskRunning, runID+"-task", taskID); err != nil {
					t.Fatal(err)
				}
			}
			server.mu.Lock()
			server.streamingSetups[runID] = &streamingSetup{}
			server.mu.Unlock()
			started, err := server.streamingSession(ctx, runner, runID, conversation, nil, server.localRunnerID(), projectPath)
			if err != nil {
				t.Fatal(err)
			}
			if started != session {
				t.Fatal("错误后仍复用旧进程")
			}
			sink := &agentRunSink{server: server, conversationID: conversationID, runID: runID, streaming: true}
			if err := started.Send(AgentRunRequest{AgentID: "codebuddy", Prompt: suffix, RunID: runID}, sink); err != nil {
				t.Fatal(err)
			}
		}
		// Both turns are admitted before stdout is consumed, making queue coverage deterministic.
		watch()
		for {
			server.mu.Lock()
			removed := server.sessions[conversationID] == nil
			server.mu.Unlock()
			if removed {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("错误后会话没有回收：", ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
		if len(runner.starts()) != 1 {
			t.Fatal("同一批回合启动了多个会话")
		}
		select {
		case <-session.processDone:
		default:
			t.Fatal("原生进程退出前提前释放了会话")
		}
		for _, suffix := range []string{"first", "queued"} {
			runID := mode + "-" + suffix
			wantStatus := "completed"
			if mode == "error" {
				wantStatus = "failed"
			}
			var status string
			if err := server.db.QueryRow(`select status from runs where id=?`, runID).Scan(&status); err != nil || status != wantStatus {
				t.Fatalf("%s 状态=%s，错误=%v", runID, status, err)
			}
			var count int
			var payload string
			if err := server.db.QueryRow(`select count(*),coalesce(max(payload),'') from events where run_id=? and type in ('run.failed','run.completed','run.stopped')`, runID).Scan(&count, &payload); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("%s 终态事件次数=%d", runID, count)
			}
			if mode == "error" && (!strings.Contains(payload, "5000ms") || strings.Contains(payload, "ended unexpectedly")) {
				t.Fatalf("原始失败原因丢失：%s", payload)
			}
		}
		server.mu.Lock()
		remaining := len(server.runContexts) + len(server.streamingSetups)
		server.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("失败/完成回合仍占用运行状态：%d", remaining)
		}
		var taskRunStatus, failureReason, taskStatus string
		var taskFinished bool
		if err := server.db.QueryRow(`select tr.status,tr.failure_reason,tr.finished_at is not null,t.status from task_runs tr join tasks t on t.id=tr.task_id where tr.task_id=?`, taskID).Scan(&taskRunStatus, &failureReason, &taskFinished, &taskStatus); err != nil {
			t.Fatal(err)
		}
		if !taskFinished {
			t.Fatal("排队任务没有完成时间")
		}
		if mode == "error" {
			if taskRunStatus != "failed" || taskStatus != taskActionRequired || !strings.Contains(failureReason, "5000ms") {
				t.Fatalf("任务错误未正确落库：%s/%s/%s", taskRunStatus, taskStatus, failureReason)
			}
		} else if taskRunStatus != "succeeded" || failureReason != "" || taskStatus != taskAwaitingReview {
			t.Fatalf("恢复后的任务未成功结束：%s/%s/%s", taskRunStatus, taskStatus, failureReason)
		}
	}
}

// 仅在显式指定慢启动故障注入 CLI 时运行，不改用户安装或配置。
func TestCodebuddyLiveStartupErrorSettlesSession(t *testing.T) {
	if os.Getenv("CODEBUDDY_TEST_EXPECT_PLUGIN_TIMEOUT") != "1" {
		t.Skip("需要显式指定插件慢启动故障注入 CLI")
	}
	bin := strings.TrimSpace(os.Getenv("CODEBUDDY_TEST_BIN"))
	if bin == "" {
		t.Fatal("必须显式指定 CODEBUDDY_TEST_BIN，不能回退到用户安装的 CLI")
	}
	if info, err := os.Stat(bin); err != nil || info.IsDir() {
		t.Fatalf("故障注入 CLI 路径不可用：%s，错误=%v", bin, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	runner := &codebuddyCLIRunner{paths: &agentPathResolver{override: map[string]string{"codebuddy": bin}}}
	session, err := runner.StartSession(ctx, AgentSessionRequest{ProjectPath: t.TempDir(), PermissionMode: "workspace_write"})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Stop()
	first := &conflictSuggestionTurnSink{finished: make(chan error, 1)}
	queued := &conflictSuggestionTurnSink{finished: make(chan error, 1)}
	for _, sink := range []*conflictSuggestionTurnSink{first, queued} {
		if err := session.Send(AgentRunRequest{AgentID: "codebuddy", Prompt: "reply with the word ok"}, sink); err != nil {
			t.Fatal(err)
		}
	}
	for _, sink := range []*conflictSuggestionTurnSink{first, queued} {
		select {
		case err := <-sink.finished:
			if err == nil || !strings.Contains(err.Error(), "Plugin runtime refresh settled wait exceeded 5000ms") || strings.Contains(err.Error(), "输出流读取失败") {
				t.Fatalf("没有按原始错误收尾：%v", err)
			}
		case <-ctx.Done():
			t.Fatal("独立 error 帧未及时收尾：", ctx.Err())
		}
	}
	select {
	case <-session.Done():
	case <-ctx.Done():
		t.Fatal("失败会话进程未退出")
	}
}
