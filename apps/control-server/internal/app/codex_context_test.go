package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

func TestCodexRolloutSkipsRepeatedUsageAtStartOfResumedTurn(t *testing.T) {
	home, file, thread := newCodexRolloutFixture(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	appendCodexRollout(t, file, codexRolloutFixtureSample(start.Add(-time.Second), 145_180, 146_404, 475_000))
	appendCodexRollout(t, file, codexRolloutFixtureSample(start.Add(time.Second), 145_180, 146_404, 475_000))
	reader := codexRolloutReader{locate: localCodexRollouts(home), patterns: codexRolloutPatterns(thread)}
	if sample := reader.sample(t.Context(), start, time.Time{}); sample.UsedTokens != 0 {
		t.Fatalf("a repeated rate-limit snapshot was reported as new usage: %+v", sample)
	}
	fresh := codexRolloutFixtureSample(start.Add(2*time.Second), 145_180, 146_404, 475_000)
	appendCodexRollout(t, file, strings.Replace(fresh, "10000000", "10145180", 1))
	if sample := reader.sample(t.Context(), start, time.Time{}); !sample.RecordedAt.Equal(start.Add(2 * time.Second)) {
		t.Fatalf("a new request with the same size should still be recorded: %+v", sample)
	}
}

func TestCodexRolloutReaderKeepsLatestCompleteSampleInRun(t *testing.T) {
	home, file, thread := newCodexRolloutFixture(t)
	start := time.Now().UTC().Truncate(time.Millisecond)
	appendCodexRollout(t, file, codexRolloutFixtureSample(start.Add(-time.Second), 290_000, 300_000, 475_000))
	reader := codexRolloutReader{locate: localCodexRollouts(home), patterns: codexRolloutPatterns(thread)}
	if sample := reader.sample(t.Context(), start, time.Time{}); sample.UsedTokens != 0 {
		t.Fatalf("a resumed run inherited another run's sample: %+v", sample)
	}
	appendCodexRollout(t, file, strings.Repeat("x", codexRolloutTail+20)+"\n")
	appendCodexRollout(t, file, codexRolloutFixtureSample(start.Add(time.Second), 130_000, 132_000, 475_000))
	partial := codexRolloutFixtureSample(start.Add(2*time.Second), 0, 17_000, 258_400)
	appendCodexRollout(t, file, partial[:len(partial)-1])
	if sample := reader.sample(t.Context(), start, time.Time{}); sample.UsedTokens != 132_000 || sample.Window != 475_000 {
		t.Fatalf("expected the last complete sample, got %+v", sample)
	}
	appendCodexRollout(t, file, "\n")
	if sample := reader.sample(t.Context(), start, time.Time{}); sample.UsedTokens != 17_000 || sample.Window != 258_400 {
		t.Fatalf("expected a smaller reading after compaction and a new window, got %+v", sample)
	}
}

func TestCodexRolloutShellReadsTheSameSampleShape(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("POSIX shell unavailable")
	}
	home, file, thread := newCodexRolloutFixture(t)
	t.Setenv("CODEX_HOME", filepath.ToSlash(home))
	start := time.Now().UTC().Truncate(time.Millisecond)
	const privateOutput = "工具输出不会离开执行环境"
	toolOutput := fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call_output","output":%q}}`+"\n", start.Format(time.RFC3339Nano), privateOutput)
	appendCodexRollout(t, file, toolOutput)
	appendCodexRollout(t, file, codexRolloutFixtureSample(start, 145_180, 146_404, 475_000))
	locate := shellCodexRollouts(func(ctx context.Context, script string, limit int) ([]byte, error) {
		out, _, err := runProbeCommandStreamsLimit(ctx, exec.CommandContext(ctx, sh, "-c", script), limit)
		if strings.Contains(string(out), privateOutput) {
			t.Fatal("the probe transferred raw tool output")
		}
		return out, err
	})
	reader := codexRolloutReader{locate: locate, patterns: codexRolloutPatterns(thread)}
	if sample := reader.sample(t.Context(), start, time.Time{}); sample.UsedTokens != 146_404 || sample.Window != 475_000 {
		t.Fatalf("unexpected shell reading: %+v", sample)
	}
	appendCodexRollout(t, file, toolOutput)
	partial := strings.Replace(codexRolloutFixtureSample(start.Add(time.Second), 80_000, 82_000, 475_000), `,"type":"event_msg"`, `,"ordinal":321,"type":"event_msg"`, 1)
	appendCodexRollout(t, file, strings.TrimSuffix(partial, "\n"))
	if sample := reader.sample(t.Context(), start, time.Time{}); sample.UsedTokens != 146_404 {
		t.Fatalf("partial remote line changed the reading: %+v", sample)
	}
	appendCodexRollout(t, file, "\n")
	if sample := reader.sample(t.Context(), start, time.Time{}); sample.UsedTokens != 82_000 {
		t.Fatalf("shell reader did not follow the appended data: %+v", sample)
	}
}

func TestCodexContextRecoversFinalReadingBehindLargeToolOutput(t *testing.T) {
	home, file, thread := newCodexRolloutFixture(t)
	base := &codexUsageTestSink{}
	sink, finish := observeCodexContext(t.Context(), base, localCodexRollouts(home), nil, false)
	appendCodexRollout(t, file, codexRolloutFixtureSample(time.Now().UTC(), 145_180, 146_404, 475_000))
	appendCodexRollout(t, file, strings.Repeat("x", codexRolloutTail+64)+"\n")
	sink.SessionIdentified(thread.String())
	finish()
	if base.sample.UsedTokens != 146_404 {
		t.Fatalf("missing final sample behind tool output: %+v", base.sample)
	}
}

type codexUsageTestSink struct {
	recordingSink
	sample codexContextSample
}

func (s *codexUsageTestSink) recordCodexContext(sample codexContextSample) { s.sample = sample }

func TestCodexContextUsesRunnerHomeAndCapturesLastSample(t *testing.T) {
	home, file, thread := newCodexRolloutFixture(t)
	t.Setenv("CODEX_HOME", home)
	t.Setenv("MILEVIA_CODEX_CONTEXT_FIXTURE_THREAD", thread.String())
	t.Setenv("MILEVIA_CODEX_CONTEXT_FIXTURE_FILE", file)
	runner := newCodexCLIRunner(Config{CodexPath: writeCodexStdinFixture(t)}, nil)
	sink := &codexUsageTestSink{}
	err := runner.Run(t.Context(), AgentRunRequest{AgentID: "codex", ProjectPath: t.TempDir(), PermissionMode: "read_only", Prompt: "fixture"}, sink)
	if err != nil {
		t.Fatal(err)
	}
	if sink.sample.UsedTokens != 146_404 || sink.sample.Window != 475_000 {
		t.Fatalf("Codex runner missed the rollout sample before exit: %+v", sink.sample)
	}
}

func TestCodexContextUsesRemoteLaunchTimeForSkewedHost(t *testing.T) {
	home, file, thread := newCodexRolloutFixture(t)
	remoteStart := time.Now().UTC().Truncate(time.Millisecond).Add(-10 * time.Minute)
	appendCodexRollout(t, file, codexRolloutFixtureSample(remoteStart.Add(-time.Second), 90_000, 91_000, 475_000))
	appendCodexRollout(t, file, codexRolloutFixtureSample(remoteStart.Add(time.Second), 145_180, 146_404, 475_000))
	base := &codexUsageTestSink{}
	sink, finish := observeCodexContext(t.Context(), base, localCodexRollouts(home), nil, true)
	stream := fmt.Sprintf("{\"type\":%q,\"unix_ms\":%d}\n{\"type\":\"thread.started\",\"thread_id\":%q}\n",
		codexContextClockEvent, remoteStart.UnixMilli(), thread.String())
	readCodexJSONL(t.Context(), strings.NewReader(stream), sink, "")
	finish()
	if base.sample.UsedTokens != 146_404 || time.Since(base.sample.RecordedAt) > 10*time.Second {
		t.Fatalf("remote sample must use the launch clock and normalize its timestamp: %+v", base.sample)
	}
}

func TestCodexSSHProbeCancellationLeavesSharedStateUntouched(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	client := workspaceSSHClientForTest(t, func(channel ssh.Channel, req *ssh.Request) {
		_ = req.Reply(true, nil)
		close(started)
		<-release
	})
	probe, cleanup := client.isolatedProbeCommand()
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	go func() {
		select {
		case <-started:
			cancel()
		case <-ctx.Done():
		}
	}()
	if _, err := probe(ctx, "fixture", 1024); err == nil || ctx.Err() == nil {
		t.Fatalf("expected an interrupted probe, got %v", err)
	}
	if client.client != nil || client.workspaceUncertainty.Load() != 0 {
		t.Fatal("the optional probe touched the shared turn connection or workspace receipt")
	}
}

func TestCodexContextDoesNotHoldRunForAStalledRolloutRead(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	cleaned := make(chan struct{})
	sink, finish := observeCodexContext(t.Context(), &codexUsageTestSink{}, func(context.Context, []string) (codexRolloutRead, error) {
		close(started)
		<-release
		return nil, os.ErrNotExist
	}, func() { close(cleaned) }, false)
	sink.SessionIdentified(uuid.NewString())
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("rollout read did not start")
	}
	finished := make(chan struct{})
	go func() {
		finish()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(2*codexContextBudget + time.Second):
		t.Fatal("a stalled rollout read held the turn open")
	}
	select {
	case <-cleaned:
		t.Fatal("source closed before the outstanding read was released")
	default:
	}
	unblock()
	select {
	case <-cleaned:
	case <-time.After(time.Second):
		t.Fatal("source was not cleaned up after the reader returned")
	}
}

func TestCodexContextSurvivesRunFinalizationAndResume(t *testing.T) {
	s := newTestServer(t)
	home, file, thread := newCodexRolloutFixture(t)
	runner := s.localRunnerID()
	now := time.Now().UTC()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into projects (id,name,path,runner,runner_id,git_branch,claude_ready,created_at) values ('p','project',?,?,?,'main',1,?)`, s.config.AllowedRoot, runner, runner, now)
	exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,status,created_at) values ('c','p','legacy','codex','',?,'active',?)`, runner, now)
	exec(`insert into runs (id,conversation_id,agent_id,agent_runtime_id,status,created_at) values ('run','c','codex',?,'running',?)`, runner, now)
	s.beginRunUsage("run", "c")
	base := &agentRunSink{server: s, runID: "run", conversationID: "c", agentID: "codex"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sink, finish := observeCodexContext(ctx, base, localCodexRollouts(home), nil, false)
	t.Cleanup(finish)
	appendCodexRollout(t, file, codexRolloutFixtureSample(time.Now().UTC(), 180_000, 181_000, 475_000))
	sink.SessionIdentified(thread.String())
	sink.SessionInitialized()
	deadline := time.Now().Add(3 * time.Second)
	for s.liveRunUsage("run", "running").ContextUsedTokens == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if live := readCodexContextResponse(t, s, "?summaryOnly=true"); live.Context.ContextUsedTokens != 181_000 || live.Context.ContextSource != codexContextSource || live.ContextReason != "" {
		t.Fatalf("wrong live reading: %+v", live)
	}
	sink.Event("turn.completed", json.RawMessage(`{"usage":{"input_tokens":88126332}}`))
	cancel()
	recordedAt := time.Now().UTC()
	appendCodexRollout(t, file, codexRolloutFixtureSample(recordedAt, 145_180, 146_404, 475_000))
	finish()
	if err := s.persistRunUsage("run", "completed"); err != nil {
		t.Fatal(err)
	}
	exec(`update runs set status='completed',completed_at=? where id='run'`, time.Now().UTC())
	s.discardRunUsage("run")
	for _, query := range []string{"", "?summaryOnly=true"} {
		completed := readCodexContextResponse(t, s, query)
		if completed.Context.ContextUsedTokens != 146_404 || completed.Context.ContextInputTokens != 145_180 || completed.Context.ContextWindow != 475_000 || completed.Context.InputTokens != 88_126_332 || completed.Context.ContextRecordedAt == nil || !completed.Context.ContextRecordedAt.Equal(recordedAt) {
			t.Fatalf("wrong persisted context or task totals: %+v", completed.Context)
		}
	}
	exec(`insert into runs (id,conversation_id,agent_id,agent_runtime_id,status,created_at) values ('next','c','codex',?,'running',?)`, runner, time.Now().UTC())
	s.beginRunUsage("next", "c")
	waiting := readCodexContextResponse(t, s, "?summaryOnly=true")
	if waiting.Context.ContextUsedTokens != 0 || waiting.PreviousContext == nil || waiting.PreviousContext.ContextUsedTokens != 146_404 || waiting.ContextReason != "" {
		t.Fatalf("wrong reading at the start of a resumed run: %+v", waiting)
	}
	exec(`update runs set agent_run_id=? where id='next'`, uuid.NewString())
	if fresh := readCodexContextResponse(t, s, "?summaryOnly=true"); fresh.PreviousContext != nil {
		t.Fatalf("a different thread inherited stale context: %+v", fresh)
	}
}

func TestCodexContextBackfillsOnlySamplesWithinHistoricalRun(t *testing.T) {
	s := newTestServer(t)
	home, file, thread := newCodexRolloutFixture(t)
	t.Setenv("CODEX_HOME", home)
	start := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Second)
	end := start.Add(4 * time.Second)
	appendCodexRollout(t, file, codexRolloutFixtureSample(start.Add(-time.Second), 30_000, 31_000, 475_000))
	appendCodexRollout(t, file, codexRolloutFixtureSample(start.Add(time.Second), 40_000, 41_000, 475_000))
	appendCodexRollout(t, file, codexRolloutFixtureSample(end.Add(time.Second), 60_000, 61_000, 475_000))
	appendCodexRollout(t, file, strings.Repeat("x", codexRolloutTail+32)+"\n")
	runner := s.localRunnerID()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into projects (id,name,path,runner,runner_id,git_branch,claude_ready,created_at) values ('p','project',?,?,?,'main',1,?)`, s.config.AllowedRoot, runner, runner, start)
	exec(`insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,status,created_at) values ('c','p','legacy','codex',?,?,'idle',?)`, thread.String(), runner, start)
	exec(`insert into runs (id,conversation_id,agent_id,agent_runtime_id,agent_run_id,status,created_at,completed_at) values ('old','c','codex',?,?,'completed',?,?)`, runner, thread.String(), start, end)
	exec(`insert into events (id,conversation_id,run_id,type,payload,created_at) values ('thread','c','old','thread.started',?,?)`, `{"thread_id":"`+thread.String()+`"}`, start)
	exec(`insert into run_usage (run_id,conversation_id,context_input_tokens,input_tokens,has_result,completed_at) values ('old','c',880000,880000,1,?)`, end)
	usage := readCodexContextResponse(t, s, "?summaryOnly=true")
	if usage.Context.ContextUsedTokens != 41_000 || usage.Context.ContextSource != codexContextSource || usage.Context.InputTokens != 880_000 || usage.ContextReason != "" {
		t.Fatalf("wrong historical reading: %+v", usage)
	}
	// After backfill a refresh uses the stored sample, even when Codex has
	// archived or removed the rollout since the first read.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if usage := readCodexContextResponse(t, s, ""); usage.Context.ContextUsedTokens != 41_000 {
		t.Fatalf("backfill did not persist: %+v", usage)
	}

	// A summary request and a detail request can arrive together while the
	// first one is still reading the rollout.
	exec(`insert into runs (id,conversation_id,agent_id,agent_runtime_id,status,created_at,completed_at) values ('parallel','c','codex',?,'completed',?,?)`, runner, start, end)
	done, leader := s.beginCodexContextBackfill("parallel")
	if !leader {
		t.Fatal("expected the first request to own the backfill")
	}
	result := make(chan RunUsage, 1)
	go func() {
		usage := RunUsage{RunID: "parallel", Status: "completed"}
		s.fillHistoricalCodexContext(t.Context(), &usage)
		result <- usage
	}()
	select {
	case <-result:
		t.Fatal("concurrent request returned before the pending reading was saved")
	case <-time.After(25 * time.Millisecond):
	}
	exec(`insert into run_codex_context (run_id,input_tokens,used_tokens,context_window,recorded_at) values ('parallel',40000,41000,475000,?)`, end)
	s.finishCodexContextBackfill("parallel", done, 0)
	select {
	case usage := <-result:
		if usage.ContextUsedTokens != 41_000 {
			t.Fatalf("concurrent request missed the stored reading: %+v", usage)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent request did not finish")
	}
}

func newCodexRolloutFixture(t *testing.T) (string, string, uuid.UUID) {
	t.Helper()
	home := t.TempDir()
	thread, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	name := strings.Replace(codexRolloutPatterns(thread)[0], "*", "fixture", 1)
	file := filepath.Join(home, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	return home, file, thread
}

func codexRolloutFixtureSample(at time.Time, input, used, window int) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":10000000},"last_token_usage":{"input_tokens":%d,"total_tokens":%d},"model_context_window":%d}}}`+"\n", at.Format(time.RFC3339Nano), input, used, window)
}

func appendCodexRollout(t *testing.T, file, data string) {
	t.Helper()
	w, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.WriteString(data); err != nil {
		t.Fatal(err)
	}
}

func readCodexContextResponse(t *testing.T, s *Server, query string) ConversationUsageResponse {
	t.Helper()
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/conversations/c/usage"+query, nil).WithContext(t.Context()))
	var response ConversationUsageResponse
	if w.Code != http.StatusOK {
		t.Fatalf("usage%s: status %d: %s", query, w.Code, w.Body.String())
	}
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	return response
}
