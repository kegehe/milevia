package app

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"

	"github.com/google/uuid"
)

func (s *Server) fillConversationCodexContext(ctx context.Context, response *ConversationUsageResponse) error {
	usage := &response.Context
	if usage.RunID == "" || hasContextReading(*usage) {
		return nil
	}
	if usage.Status != "running" {
		s.fillHistoricalCodexContext(ctx, usage)
		if response.LatestRun != nil && response.LatestRun.RunID == usage.RunID {
			*response.LatestRun = *usage
		}
		if hasContextReading(*usage) {
			return nil
		}
		response.ContextReason = "本轮没有可核对的 Codex 上下文读数"
	}

	// A checkpoint rewind, new thread, project route or provider change
	// can leave visible runs whose old readings no longer describe this run.
	var previousID, storedID sql.NullString
	err := s.db.QueryRowContext(ctx, `with candidates as (
		select r.id,r.completed_at,r.created_at,cc.run_id is not null as stored from runs r
		join conversations c on c.id=r.conversation_id
		join runs anchor on anchor.id=? and anchor.conversation_id=c.id
		left join run_usage u on u.run_id=r.id
		left join run_codex_context cc on cc.run_id=r.id
		where r.id<>anchor.id and r.created_at<=anchor.created_at and r.status in ('completed','failed','stopped')
		and r.agent_id='codex' and r.agent_run_id<>''
		and r.agent_run_id=coalesce(nullif(anchor.agent_run_id,''),case when c.agent_initialized then c.agent_session_id end)
		and r.agent_runtime_id=anchor.agent_runtime_id
		and r.agent_profile_revision_id=anchor.agent_profile_revision_id
		and r.project_agent_route_revision_id=anchor.project_agent_route_revision_id
		and (?='' or u.model=?)
		and `+visibleConversationRunSQL+`
	) select
		(select id from candidates order by completed_at desc,created_at desc,id desc limit 1),
		(select id from candidates where stored order by completed_at desc,created_at desc,id desc limit 1)`,
		usage.RunID, usage.Model, usage.Model).Scan(&previousID, &storedID)
	if err != nil {
		return err
	}
	for _, id := range []string{previousID.String, storedID.String} {
		if id == "" {
			continue
		}
		previous, err := s.loadRunUsage(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			previous = &RunUsage{RunID: id}
		} else if err != nil {
			return err
		}
		s.fillHistoricalCodexContext(ctx, previous)
		if previous.ContextRecordedAt == nil {
			continue
		}
		response.PreviousContext = &ContextReading{
			ContextInputTokens: previous.ContextInputTokens,
			ContextUsedTokens:  previous.ContextUsedTokens,
			ContextWindow:      previous.ContextWindow,
			ContextSource:      previous.ContextSource,
			RecordedAt:         *previous.ContextRecordedAt,
		}
		break
	}
	return nil
}

// Backfill only the requested terminal run. The thread ID is captured by
// thread.started and its timestamp bounds the sample to this execution, even
// when several Milevia runs share the same Codex rollout.
func (s *Server) fillHistoricalCodexContext(ctx context.Context, usage *RunUsage) {
	if usage.RunID == "" || usage.Status == "running" || hasContextReading(*usage) {
		return
	}
	if err := s.loadStoredCodexContext(ctx, usage); !errors.Is(err, sql.ErrNoRows) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, codexContextBudget)
	defer cancel()
	done, leader := s.beginCodexContextBackfill(usage.RunID)
	if !leader {
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return
			}
		}
		_ = s.loadStoredCodexContext(ctx, usage)
		return
	}
	defer func() {
		var retry time.Duration
		if !hasContextReading(*usage) {
			retry = time.Minute
			if ctx.Err() != nil {
				retry = 5 * time.Second
			}
		}
		s.finishCodexContextBackfill(usage.RunID, done, retry)
	}()
	if err := s.loadStoredCodexContext(ctx, usage); !errors.Is(err, sql.ErrNoRows) {
		return
	}
	var thread, runnerID, workDir, revision, authMode string
	var ended time.Time
	if err := s.db.QueryRowContext(ctx, `select r.agent_run_id,r.agent_runtime_id,coalesce(nullif(r.workspace_path,''),p.path),r.agent_profile_revision_id,coalesce(ap.auth_mode,''),r.completed_at
		from runs r join conversations c on c.id=r.conversation_id join projects p on p.id=c.project_id
		left join agent_profile_revisions ap on ap.id=r.agent_profile_revision_id
		where r.id=? and r.agent_id='codex' and r.status in ('completed','failed','stopped') and r.completed_at is not null`, usage.RunID).
		Scan(&thread, &runnerID, &workDir, &revision, &authMode, &ended); err != nil {
		return
	}
	threadID, err := uuid.Parse(thread)
	if err != nil || runnerID == "" || (revision != "" && authMode == "") {
		return
	}
	var started time.Time
	if err := s.db.QueryRowContext(ctx, `select created_at from events where run_id=? and type='thread.started'
		and (case when json_valid(payload) then json_extract(payload,'$.thread_id') end)=?
		order by created_at limit 1`, usage.RunID, thread).Scan(&started); err != nil || started.After(ended) {
		return
	}
	source := s.historicalCodexRollouts(runnerID, workDir, revision, authMode)
	if source == nil {
		return
	}
	if source.close != nil {
		defer source.close()
	}
	patterns := codexRolloutPatterns(threadID)
	var sample codexContextSample
	var clockOffset time.Duration
	if source.localHome != "" {
		sample = readHistoricalLocalCodexContext(ctx, source.localHome, patterns, started, ended)
	} else {
		var remoteMillis int64
		var receivedAt time.Time
		// A historical remote run needs its own clock anchor. The current
		// remote clock may have been corrected since the run finished.
		if err := s.db.QueryRowContext(ctx, `select json_extract(payload,'$.unix_ms'),created_at from events
			where run_id=? and type=? and created_at<=? and json_valid(payload) order by created_at limit 1`,
			usage.RunID, codexContextClockEvent, started).Scan(&remoteMillis, &receivedAt); err != nil || remoteMillis <= 0 {
			return
		}
		remoteStart := time.UnixMilli(remoteMillis).UTC()
		clockOffset = remoteStart.Sub(receivedAt)
		started = remoteStart
		ended = ended.Add(clockOffset)
		reader := codexRolloutReader{locate: source.locate, patterns: patterns}
		sample = reader.sampleWithLimit(ctx, started, ended, codexHistoryTail)
	}
	if sample.UsedTokens <= 0 {
		return
	}
	sample.RecordedAt = sample.RecordedAt.Add(-clockOffset)
	// A concurrent live completion is authoritative if it has already
	// persisted a sample. It also has precedence over this insert on retry.
	if _, err := s.db.ExecContext(ctx, `insert into run_codex_context (run_id,input_tokens,used_tokens,context_window,recorded_at) values (?,?,?,?,?) on conflict(run_id) do nothing`,
		usage.RunID, sample.InputTokens, sample.UsedTokens, sample.Window, sample.RecordedAt); err != nil {
		return
	}
	_ = s.loadStoredCodexContext(ctx, usage)
}

func (s *Server) loadStoredCodexContext(ctx context.Context, usage *RunUsage) error {
	var sample codexContextSample
	if err := s.db.QueryRowContext(ctx, `select input_tokens,used_tokens,context_window,recorded_at from run_codex_context where run_id=?`, usage.RunID).
		Scan(&sample.InputTokens, &sample.UsedTokens, &sample.Window, &sample.RecordedAt); err != nil {
		return err
	}
	applyCodexContext(usage, sample)
	markUsageAvailability(usage)
	return nil
}

type codexContextBackfill struct {
	done    chan struct{}
	retryAt time.Time
}

func (s *Server) beginCodexContextBackfill(runID string) (chan struct{}, bool) {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	now := time.Now()
	if backfill := s.codexContextBackfills[runID]; backfill.done != nil || now.Before(backfill.retryAt) {
		return backfill.done, false
	}
	for id, backfill := range s.codexContextBackfills {
		if backfill.done == nil && !now.Before(backfill.retryAt) {
			delete(s.codexContextBackfills, id)
		}
	}
	if len(s.codexContextBackfills) >= 128 {
		return nil, false
	}
	if s.codexContextBackfills == nil {
		s.codexContextBackfills = make(map[string]codexContextBackfill)
	}
	done := make(chan struct{})
	s.codexContextBackfills[runID] = codexContextBackfill{done: done}
	return done, true
}

func (s *Server) finishCodexContextBackfill(runID string, done chan struct{}, retry time.Duration) {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	if retry > 0 {
		s.codexContextBackfills[runID] = codexContextBackfill{retryAt: time.Now().Add(retry)}
	} else {
		delete(s.codexContextBackfills, runID)
	}
	close(done)
}

type historicalCodexSource struct {
	localHome string
	locate    codexRolloutLocate
	close     func()
}

func (s *Server) historicalCodexRollouts(runnerID, workDir, revision, authMode string) *historicalCodexSource {
	target := s.resolveAgentTargetEnv(runnerID, workDir)
	if target == agentTargetEnvRemote {
		backend, _ := s.runnerRegistry.get(runnerID)
		if runner, ok := backend.(*sshRunner); ok {
			locate, closeRollouts := runner.codexRollouts(workDir)
			return &historicalCodexSource{locate: locate, close: closeRollouts}
		}
		return nil
	}
	home := codexHomeEnv(os.Environ())
	backend := s.codexRunnerFor(target)
	switch runner := backend.(type) {
	case *codexCLIRunner:
		if authMode == "api_key" {
			var err error
			home, err = runner.codexProfileHome(&AgentRuntimeProfile{RevisionID: revision})
			if err != nil {
				return nil
			}
		}
		if home = localCodexHome(home, workDir); home != "" {
			return &historicalCodexSource{localHome: home}
		}
	case *wslAgentRunner:
		if authMode == "api_key" {
			var err error
			home, err = runner.codex.codexProfileHome(&AgentRuntimeProfile{RevisionID: revision})
			if err != nil {
				return nil
			}
		}
		linuxDir, ok := uncToWslPath(workDir, runner.distro)
		if ok {
			return &historicalCodexSource{locate: runner.codexRollouts(linuxDir, windowsToWSLMntPath(home))}
		}
	}
	return nil
}
