package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type claudeFinalizingSink struct {
	claudeEventLogSink
	entered chan struct{}
	release chan struct{}
}

func (sink *claudeFinalizingSink) TurnFinished(err error) {
	close(sink.entered)
	<-sink.release
	sink.claudeEventLogSink.TurnFinished(err)
}

type claudeStartSignalSink struct {
	claudeEventLogSink
	started chan struct{}
}

func (sink *claudeStartSignalSink) TurnStarted() { sink.started <- struct{}{} }

func TestClaudeFinalizationQueuesConcurrentSend(t *testing.T) {
	for _, transport := range []string{"local", "ssh"} {
		for _, stop := range []bool{false, true} {
			t.Run(transport+map[bool]string{false: "/resume", true: "/stop"}[stop], func(t *testing.T) {
				first := &claudeFinalizingSink{entered: make(chan struct{}), release: make(chan struct{})}
				second := &claudeStartSignalSink{started: make(chan struct{}, 2)}
				var send func(AgentRunRequest, AgentRunSink) error
				var finishCurrent func(error)
				var finish func(error)
				if transport == "local" {
					session := newClaudeSessionForBackgroundTest(time.Hour)
					// Send only checks for a process handle; this fixture writes to a
					// discard pipe and never starts or signals an actual CLI.
					session.cmd.Process = &os.Process{Pid: -1}
					send, finishCurrent, finish = session.Send, session.finishCurrent, session.finish
				} else {
					session := &sshAgentSession{stdin: discardWriteCloser{io.Discard}, turnIdleTimeout: time.Hour}
					send, finishCurrent, finish = session.Send, session.finishCurrent, session.finish
				}
				if err := send(AgentRunRequest{Prompt: "first"}, first); err != nil {
					t.Fatal(err)
				}
				done := make(chan struct{})
				var once sync.Once
				unblock := func() { once.Do(func() { close(first.release) }) }
				defer func() { unblock(); <-done; finish(nil) }()
				go func() { defer close(done); finishCurrent(nil) }()
				<-first.entered
				if err := send(AgentRunRequest{Prompt: "second"}, second); err != nil {
					t.Fatal(err)
				}
				select {
				case <-second.started:
					t.Fatal("next turn started before the previous sink finished saving its checkpoint")
				default:
				}
				if stop {
					finish(nil)
				}
				unblock()
				<-done
				select {
				case <-second.started:
					if stop {
						t.Fatal("stopped queued turn was started")
					}
				default:
					if !stop {
						t.Fatal("queue did not resume after finalization")
					}
				}
				if stop && second.finishCount() != 1 {
					t.Fatal("queued turn was not finished exactly once during stop")
				}
			})
		}
	}
}

func TestClaudeBackgroundKeepsConversationAndProjectRunning(t *testing.T) {
	for _, transport := range []string{"local", "ssh"} {
		t.Run(transport, func(t *testing.T) {
			server := newTestServer(t)
			now := time.Now().UTC()
			for _, query := range []string{
				`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('bg-project','bg-project','/tmp/bg-project','wsl-local','main',1,?)`,
				`insert into conversations (id,project_id,claude_session_id,agent_id,status,claude_initialized,agent_initialized,is_current,created_at) values ('bg-conversation','bg-project','session','claude-code','running',1,1,1,?)`,
				`insert into runs (id,conversation_id,agent_id,agent_runtime_id,execution_policy,status,created_at) values ('bg-run','bg-conversation','claude-code','wsl-local','full_control','running',?)`,
			} {
				if _, err := server.db.Exec(query, now); err != nil {
					t.Fatal(err)
				}
			}
			sink := &agentRunSink{server: server, projectID: "bg-project", runID: "bg-run", conversationID: "bg-conversation", agentID: "claude-code", streaming: true}
			var feed func(string)
			if transport == "local" {
				session := newClaudeSessionForBackgroundTest(time.Hour)
				session.mu.Lock()
				turn := &claudeSessionTurn{sink: sink}
				session.current = turn
				err := session.startCurrentLocked(turn)
				session.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { session.finish(nil) })
				feed = func(input string) { session.readOutput(strings.NewReader(input)) }
			} else {
				session := &sshAgentSession{stdin: discardWriteCloser{io.Discard}, turnIdleTimeout: time.Hour}
				if err := session.Send(AgentRunRequest{Prompt: "test"}, sink); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { session.finish(nil) })
				feed = func(input string) {
					session.stdout = strings.NewReader(input)
					if err := session.readOutputLoop(); err != nil {
						t.Fatal(err)
					}
				}
			}
			assertState := func(wantRunning bool) {
				t.Helper()
				_, active, err := server.activeRunIDForConversation(context.Background(), "bg-conversation")
				if err != nil || active != wantRunning {
					t.Fatalf("会话活跃状态=%t，预期=%t，错误=%v", active, wantRunning, err)
				}
				recorder := httptest.NewRecorder()
				server.listProjectStatuses(recorder, httptest.NewRequest("GET", "/api/projects/statuses", nil))
				var items []projectStatusItem
				if err := json.Unmarshal(recorder.Body.Bytes(), &items); err != nil || len(items) != 1 {
					t.Fatalf("项目状态回包：%s，错误=%v", recorder.Body.String(), err)
				}
				if (items[0].Running == 1) != wantRunning {
					t.Fatalf("项目运行状态=%d，预期运行=%t", items[0].Running, wantRunning)
				}
			}
			feed(claudeBackgroundMainTurn)
			assertState(true)
			feed(claudeBackgroundReport)
			assertState(false)
		})
	}
}

// 同一份协议序列必须在本地/WSL 与 SSH 持久会话上产生相同的回合边界。
func TestClaudeBackgroundLifecycleAcrossTransports(t *testing.T) {
	for _, transport := range []string{"local", "ssh"} {
		t.Run(transport, func(t *testing.T) {
			for _, scenario := range []string{"started", "backgrounded_later", "missing_snapshot", "terminal_patch", "ambient_snapshot", "stale_notification", "hidden_start_then_patch", "ambient_snapshot_then_patch"} {
				t.Run(scenario, func(t *testing.T) {
					sink := &claudeEventLogSink{}
					var feed func(string)
					if transport == "local" {
						session := newClaudeSessionForBackgroundTest(time.Hour)
						startClaudeBackgroundTestTurn(t, session, sink)
						t.Cleanup(func() { session.finish(nil) })
						feed = func(input string) { session.readOutput(strings.NewReader(input)) }
					} else {
						session := &sshAgentSession{stdin: discardWriteCloser{io.Discard}, turnIdleTimeout: time.Hour}
						if err := session.Send(AgentRunRequest{Prompt: "test"}, sink); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { session.finish(nil) })
						feed = func(input string) {
							session.stdout = strings.NewReader(input)
							if err := session.readOutputLoop(); err != nil {
								t.Fatal(err)
							}
						}
					}
					main := claudeBackgroundMainTurn
					if scenario == "hidden_start_then_patch" || scenario == "ambient_snapshot_then_patch" {
						if scenario == "hidden_start_then_patch" {
							main = `{"type":"system","subtype":"task_started","task_id":"bg01","skip_transcript":true,"is_backgrounded":true}` + "\n"
						} else {
							main = `{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"bg01","ambient":true}]}` + "\n"
						}
						main += `{"type":"system","subtype":"task_updated","task_id":"bg01","patch":{"is_backgrounded":true}}` + "\n" + `{"type":"result","subtype":"success","is_error":false}` + "\n"
						feed(main)
						if sink.finishCount() != 1 {
							t.Fatal("后续 patch 丢失常驻/隐藏标记，错误挂住了回合")
						}
						return
					}
					if scenario == "stale_notification" {
						main = strings.ReplaceAll(main, `"task_id":"bg01"`, `"task_id":"bg01","run_id":"002"`)
					}
					if scenario == "backgrounded_later" {
						main = strings.Replace(main, `"is_backgrounded":true`, `"is_backgrounded":false`, 1)
						main = strings.Replace(main, `{"type":"result"`, "{\"type\":\"system\",\"subtype\":\"task_updated\",\"task_id\":\"bg01\",\"patch\":{\"is_backgrounded\":true}}\n{\"type\":\"result\"", 1)
					}
					feed(main)
					if sink.finishCount() != 0 {
						t.Fatal("后台任务仍在运行，回合却已结束")
					}
					if scenario == "missing_snapshot" {
						feed(`{"type":"system","subtype":"background_tasks_changed"}`)
						if sink.finishCount() != 0 {
							t.Fatal("缺少 tasks 的事件被当成空快照")
						}
					}
					if scenario == "terminal_patch" || scenario == "ambient_snapshot" {
						if scenario == "terminal_patch" {
							feed(`{"type":"system","subtype":"task_updated","task_id":"bg01","patch":{"status":"killed"}}`)
						} else {
							feed(`{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"watcher","ambient":true}]}`)
						}
						if sink.finishCount() != 1 {
							t.Fatal("终态更新或常驻监听快照未释放后台等待")
						}
						return
					}
					report := claudeBackgroundReport
					if scenario == "stale_notification" {
						feed(`{"type":"system","subtype":"task_notification","task_id":"bg01","run_id":"001","status":"completed"}`)
						if sink.finishCount() != 0 {
							t.Fatal("旧任务执行的通知结束了恢复后的任务")
						}
						report = strings.ReplaceAll(report, `"task_id":"bg01"`, `"task_id":"bg01","run_id":"002"`)
					}
					feed(report)
					if sink.finishCount() != 1 {
						t.Fatalf("完成通知后应收尾一次，实际 %d", sink.finishCount())
					}
					if !sink.has("system/task_notification") || !sink.gotText("后台回归已经跑完，全绿。") {
						t.Fatal("完成通知或最终汇报未沿原回合下发")
					}
					feed("{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"late report\"}]}}\n")
					if !sink.gotText("late report") {
						t.Fatal("无下一轮时，迟到文本未沿最近回合下发")
					}
				})
			}
		})
	}
}

func TestClaudeStaleTurnFinishCannotCompleteNextTurn(t *testing.T) {
	for _, transport := range []string{"local", "ssh"} {
		t.Run(transport, func(t *testing.T) {
			first, second := &claudeEventLogSink{}, &claudeEventLogSink{}
			var finishFirst, finishStale func()
			if transport == "local" {
				session := newClaudeSessionForBackgroundTest(time.Hour)
				startClaudeBackgroundTestTurn(t, session, first)
				previous := session.current
				session.queued = append(session.queued, &claudeSessionTurn{sink: second})
				t.Cleanup(func() { session.finish(nil) })
				finishFirst = func() { session.finishCurrent(nil) }
				finishStale = func() { session.finishTurnIfCurrent(previous, nil) }
			} else {
				session := &sshAgentSession{stdin: discardWriteCloser{io.Discard}, turnIdleTimeout: time.Hour}
				if err := session.Send(AgentRunRequest{Prompt: "first"}, first); err != nil {
					t.Fatal(err)
				}
				previous := session.current
				if err := session.Send(AgentRunRequest{Prompt: "second"}, second); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { session.finish(nil) })
				finishFirst = func() { session.finishCurrent(nil) }
				finishStale = func() { session.finishTurnIfCurrent(previous, nil) }
			}
			// 模拟旧定时器读到第一轮后让出执行，stdout 先结束第一轮、启动第二轮。
			finishFirst()
			finishStale()
			if first.finishCount() != 1 || second.finishCount() != 0 {
				t.Fatalf("迟到收尾影响了下一轮：first=%d second=%d", first.finishCount(), second.finishCount())
			}
		})
	}
}

func TestClaudeBackgroundActivityRenewsWait(t *testing.T) {
	for _, transport := range []string{"local", "ssh"} {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sink := &claudeEventLogSink{}
				var feed func(string)
				if transport == "local" {
					session := newClaudeSessionForBackgroundTest(time.Minute)
					startClaudeBackgroundTestTurn(t, session, sink)
					defer session.finish(nil)
					feed = func(input string) { session.readOutput(strings.NewReader(input)) }
				} else {
					session := &sshAgentSession{stdin: discardWriteCloser{io.Discard}, turnIdleTimeout: time.Minute}
					if err := session.Send(AgentRunRequest{Prompt: "test"}, sink); err != nil {
						t.Fatal(err)
					}
					defer session.finish(nil)
					feed = func(input string) {
						session.stdout = strings.NewReader(input)
						if err := session.readOutputLoop(); err != nil {
							t.Fatal(err)
						}
					}
				}
				feed(claudeBackgroundMainTurn)
				for _, input := range []string{
					`{"type":"system","subtype":"task_progress","task_id":"bg01"}`,
					`{"type":"assistant","message":{"content":[{"type":"text","text":"still working"}]}}`,
				} {
					time.Sleep(40 * time.Second)
					feed(input)
				}
				time.Sleep(40 * time.Second)
				synctest.Wait()
				if sink.finishCount() != 0 {
					t.Fatal("持续活动期间越过原始时限，回合被提前结束")
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				if sink.finishCount() != 1 {
					t.Fatal("停止活动后空闲超时未能收尾")
				}
			})
		})
	}
}

type claudeBlockingBackgroundSink struct {
	claudeEventLogSink
	subtype string
	entered chan struct{}
	release chan struct{}
}

func (sink *claudeBlockingBackgroundSink) Event(eventType string, payload json.RawMessage) {
	var event struct {
		Subtype string `json:"subtype"`
	}
	if eventType == "system" && json.Unmarshal(payload, &event) == nil && event.Subtype == sink.subtype {
		close(sink.entered)
		<-sink.release
	}
	sink.claudeEventLogSink.Event(eventType, payload)
}

func TestClaudeBackgroundProgressRenewsBeforeSlowDelivery(t *testing.T) {
	testClaudeBackgroundSlowDelivery(t, "task_progress")
}

func TestClaudeBackgroundNotificationWaitsForSlowDelivery(t *testing.T) {
	testClaudeBackgroundSlowDelivery(t, "task_notification")
}

func testClaudeBackgroundSlowDelivery(t *testing.T, subtype string) {
	t.Helper()
	for _, transport := range []string{"local", "ssh"} {
		t.Run(transport, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sink := &claudeBlockingBackgroundSink{subtype: subtype, entered: make(chan struct{}), release: make(chan struct{})}
				var feed func(string)
				if transport == "local" {
					session := newClaudeSessionForBackgroundTest(time.Minute)
					session.mu.Lock()
					turn := &claudeSessionTurn{sink: sink}
					session.current = turn
					err := session.startCurrentLocked(turn)
					session.mu.Unlock()
					if err != nil {
						t.Fatal(err)
					}
					defer session.finish(nil)
					feed = func(input string) { session.readOutput(strings.NewReader(input)) }
				} else {
					session := &sshAgentSession{stdin: discardWriteCloser{io.Discard}, turnIdleTimeout: time.Minute}
					if err := session.Send(AgentRunRequest{Prompt: "test"}, sink); err != nil {
						t.Fatal(err)
					}
					defer session.finish(nil)
					feed = func(input string) {
						session.stdout = strings.NewReader(input)
						if err := session.readOutputLoop(); err != nil {
							t.Error(err)
						}
					}
				}
				feed(claudeBackgroundMainTurn)
				time.Sleep(40 * time.Second)
				done := make(chan struct{})
				go func() {
					payload := map[string]string{"type": "system", "subtype": subtype, "task_id": "bg01"}
					if subtype == "task_notification" {
						payload["status"] = "completed"
					}
					feed(string(mustJSON(payload)))
					close(done)
				}()
				<-sink.entered
				time.Sleep(30 * time.Second)
				synctest.Wait()
				finished := sink.finishCount()
				close(sink.release)
				<-done
				if finished != 0 {
					t.Fatal("事件已经到达，但落库/广播较慢时仍被旧空闲定时器收尾")
				}
				if subtype != "task_notification" {
					feed(claudeBackgroundReport)
				}
				if sink.finishCount() != 1 {
					t.Fatal("完成通知后未收尾")
				}
			})
		})
	}
}
