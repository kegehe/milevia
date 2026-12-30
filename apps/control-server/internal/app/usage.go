package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sort"
	"time"

	"github.com/go-chi/chi/v5"
)

type claudeResultTokenUsage struct {
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	CacheReadTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
}

type ModelUsage struct {
	Model               string  `json:"model"`
	InputTokens         int64   `json:"inputTokens"`
	OutputTokens        int64   `json:"outputTokens"`
	CacheReadTokens     int64   `json:"cacheReadTokens"`
	CacheCreationTokens int64   `json:"cacheCreationTokens"`
	EstimatedCostUSD    float64 `json:"estimatedCostUsd"`
	ContextWindow       int64   `json:"contextWindow"`
}

type RunUsage struct {
	RunID               string       `json:"runId"`
	ConversationID      string       `json:"conversationId"`
	Available           bool         `json:"available"`
	Reason              string       `json:"reason,omitempty"`
	Status              string       `json:"status"`
	Model               string       `json:"model"`
	ContextWindow       int64        `json:"contextWindow"`
	ContextInputTokens  int64        `json:"contextInputTokens"`
	ContextUsedTokens   int64        `json:"contextUsedTokens,omitempty"`
	ContextRecordedAt   *time.Time   `json:"contextRecordedAt,omitempty"`
	ContextSource       string       `json:"contextSource,omitempty"`
	InputTokens         int64        `json:"inputTokens"`
	OutputTokens        int64        `json:"outputTokens"`
	CacheReadTokens     int64        `json:"cacheReadTokens"`
	CacheCreationTokens int64        `json:"cacheCreationTokens"`
	EstimatedCostUSD    float64      `json:"estimatedCostUsd"`
	AgentTurns          int64        `json:"agentTurns"`
	ModelSteps          int64        `json:"modelSteps"`
	ToolCalls           int64        `json:"toolCalls"`
	SubagentCount       int64        `json:"subagentCount"`
	DurationMS          int64        `json:"durationMs"`
	TTFTMS              int64        `json:"ttftMs"`
	TerminalReason      string       `json:"terminalReason"`
	HasResult           bool         `json:"hasResult"`
	StartedAt           *time.Time   `json:"startedAt,omitempty"`
	CompletedAt         *time.Time   `json:"completedAt,omitempty"`
	Models              []ModelUsage `json:"models"`
	contextModel        string
}

type ConversationUsage struct {
	TaskCount           int64   `json:"taskCount"`
	AgentTurns          int64   `json:"agentTurns"`
	ModelSteps          int64   `json:"modelSteps"`
	ToolCalls           int64   `json:"toolCalls"`
	SubagentCount       int64   `json:"subagentCount"`
	InputTokens         int64   `json:"inputTokens"`
	OutputTokens        int64   `json:"outputTokens"`
	CacheReadTokens     int64   `json:"cacheReadTokens"`
	CacheCreationTokens int64   `json:"cacheCreationTokens"`
	EstimatedCostUSD    float64 `json:"estimatedCostUsd"`
}

type ContextReading struct {
	ContextInputTokens int64     `json:"contextInputTokens"`
	ContextUsedTokens  int64     `json:"contextUsedTokens,omitempty"`
	ContextWindow      int64     `json:"contextWindow"`
	ContextSource      string    `json:"contextSource,omitempty"`
	RecordedAt         time.Time `json:"recordedAt"`
}

type ConversationUsageResponse struct {
	ConversationID  string            `json:"conversationId"`
	Available       bool              `json:"available"`
	Reason          string            `json:"reason,omitempty"`
	Context         RunUsage          `json:"context"`
	ContextReason   string            `json:"contextReason,omitempty"`
	PreviousContext *ContextReading   `json:"previousContext,omitempty"`
	CurrentRun      *RunUsage         `json:"currentRun,omitempty"`
	LatestRun       *RunUsage         `json:"latestRun,omitempty"`
	Session         ConversationUsage `json:"session"`
	Models          []ModelUsage      `json:"models"`
}

type runUsageAccumulator struct {
	runID          string
	conversationID string
	model          string
	contextModel   string
	contextWindow  int64
	contextInput   int64
	codexContext   codexContextSample
	inputTokens    int64
	outputTokens   int64
	cacheRead      int64
	cacheCreation  int64
	cost           float64
	agentTurns     int64
	modelSteps     int64
	openCodeSteps  map[string]struct{}
	toolCalls      int64
	durationMS     int64
	ttftMS         int64
	terminalReason string
	hasResult      bool
	messageIDs     map[string]struct{}
	toolIDs        map[string]struct{}
	parentIDs      map[string]struct{}
	models         map[string]ModelUsage
	startedAt      time.Time
}

func newRunUsageAccumulator(runID, conversationID string) *runUsageAccumulator {
	return &runUsageAccumulator{runID: runID, conversationID: conversationID, startedAt: time.Now().UTC(), messageIDs: map[string]struct{}{}, toolIDs: map[string]struct{}{}, parentIDs: map[string]struct{}{}, models: map[string]ModelUsage{}}
}

func (s *Server) beginRunUsage(runID, conversationID string) {
	s.usageMu.Lock()
	if s.runUsage[runID] == nil {
		s.runUsage[runID] = newRunUsageAccumulator(runID, conversationID)
	}
	s.usageMu.Unlock()
}

// seedRunUsageModel 在 run 开始前把 Codex 本次将使用的模型写入 usage accumulator。
// Codex 的 exec --json 事件流只有 token 用量、不含模型名（见 runUsageAccumulator.collect
// 中 turn.completed 分支），与 Claude Code 不同——后者能直接从 assistant/system 事件里拿到
// model。因此 Codex 的模型必须在启动时从两个来源补齐：
//   - runModel 已经解析出非空模型时用它（run 会以 -c model= 传给 CLI，可能来自会话覆盖）；
//   - 否则（cli_managed 默认配置）向 runner 询问 config.toml 里的默认模型。
//
// 只设置一次且不覆盖已有值：Codex 事件流不会填 model，但保留给未来可能在事件里出现模型的
// 情况。Claude Code 不需要此预置，其模型由事件驱动。
//
// model 由调用方传入而不是在这里从 profile 取：会话级覆盖已经在 runModel 里折叠进
// request.Model，这里再读 profile 会让"喂给 CLI 的模型"与"显示用的模型"分叉。
func (s *Server) seedRunUsageModel(runID, agentID, model string, runner AgentRunner) {
	if agentID != "codex" {
		return
	}
	if model == "" {
		if resolver, ok := runner.(codexDefaultModelRunner); ok {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			model = resolver.codexDefaultModel(ctx)
		}
	}
	if model == "" {
		return
	}
	s.usageMu.Lock()
	if accumulator := s.runUsage[runID]; accumulator != nil && accumulator.model == "" {
		accumulator.model = model
	}
	s.usageMu.Unlock()
}

// contextSnapshotTokens is the complete prompt size for one model call.
// Cached input still occupies the model context and must be included when
// measuring context-window utilisation.
func contextSnapshotTokens(inputTokens, cacheReadTokens, cacheCreationTokens int64) int64 {
	return inputTokens + cacheReadTokens + cacheCreationTokens
}

func (s *Server) discardRunUsage(runID string) {
	s.usageMu.Lock()
	delete(s.runUsage, runID)
	s.usageMu.Unlock()
}

func (s *Server) collectUsageEvent(runID, conversationID, eventType string, payload json.RawMessage) {
	s.usageMu.Lock()
	accumulator := s.runUsage[runID]
	if accumulator == nil {
		accumulator = newRunUsageAccumulator(runID, conversationID)
		s.runUsage[runID] = accumulator
	}
	changed := accumulator.collect(eventType, payload)
	var snapshot RunUsage
	if changed {
		snapshot = accumulator.snapshot("running", nil)
	}
	s.usageMu.Unlock()
	if changed {
		s.appendEvent(runID, conversationID, "usage.updated", mustJSON(snapshot))
	}
}

// A Claude message_start carries the prompt size before the first output
// arrives. Relay the updated reading without storing the raw stream frame.
func (sink *agentRunSink) recordAssistantContext(model string, usage claudeResultTokenUsage) {
	s := sink.server
	s.usageMu.Lock()
	accumulator := s.runUsage[sink.runID]
	if accumulator == nil || !accumulator.updateAssistantContext(model, usage) {
		s.usageMu.Unlock()
		return
	}
	snapshot := accumulator.snapshot("running", nil)
	s.usageMu.Unlock()
	s.appendEvent(sink.runID, sink.conversationID, "usage.updated", mustJSON(snapshot))
}

func (sink *agentRunSink) recordCodexContext(sample codexContextSample) {
	s := sink.server
	s.usageMu.Lock()
	accumulator := s.runUsage[sink.runID]
	if accumulator == nil || sink.agentID != "codex" || sample.UsedTokens <= 0 ||
		sample.RecordedAt.Before(accumulator.codexContext.RecordedAt) || sample == accumulator.codexContext {
		s.usageMu.Unlock()
		return
	}
	old := accumulator.codexContext
	accumulator.codexContext = sample
	if old.InputTokens == sample.InputTokens && old.UsedTokens == sample.UsedTokens && old.Window == sample.Window {
		s.usageMu.Unlock()
		return
	}
	snapshot := accumulator.snapshot("running", nil)
	s.usageMu.Unlock()
	s.appendEvent(sink.runID, sink.conversationID, "usage.updated", mustJSON(snapshot))
}

func applyCodexContext(usage *RunUsage, sample codexContextSample) {
	if sample.UsedTokens <= 0 {
		return
	}
	usage.ContextInputTokens = sample.InputTokens
	usage.ContextUsedTokens = sample.UsedTokens
	usage.ContextWindow = sample.Window
	usage.ContextRecordedAt = &sample.RecordedAt
	usage.ContextSource = codexContextSource
}

func (accumulator *runUsageAccumulator) updateAssistantContext(model string, usage claudeResultTokenUsage) bool {
	tokens := contextSnapshotTokens(usage.InputTokens, usage.CacheReadTokens, usage.CacheCreationTokens)
	if tokens <= 0 || usage.InputTokens < 0 || usage.CacheReadTokens < 0 || usage.CacheCreationTokens < 0 {
		return false
	}
	changed := accumulator.contextInput != tokens
	accumulator.contextInput = tokens
	if model == "" || model != accumulator.contextModel {
		changed = changed || model != accumulator.contextModel || accumulator.contextWindow != 0
		accumulator.contextModel = model
		accumulator.contextWindow = accumulator.models[model].ContextWindow
	}
	if model != "" {
		accumulator.model = model
	}
	return changed
}

func (accumulator *runUsageAccumulator) collect(eventType string, payload json.RawMessage) bool {
	switch eventType {
	case "opencode.step_finish":
		var event struct {
			Reason string `json:"reason"`
			Part   struct {
				ID     string   `json:"id"`
				Reason string   `json:"reason"`
				Cost   *float64 `json:"cost"`
				Tokens *struct {
					Input  int64 `json:"input"`
					Output int64 `json:"output"`
					Cache  struct {
						Read  int64 `json:"read"`
						Write int64 `json:"write"`
					} `json:"cache"`
				} `json:"tokens"`
			} `json:"part"`
		}
		if json.Unmarshal(payload, &event) != nil {
			return false
		}
		if event.Part.Reason == "" {
			event.Part.Reason = event.Reason
		}
		if event.Part.Tokens == nil || (event.Part.Reason != "stop" && event.Part.Reason != "tool-calls" && event.Part.Reason != "tool_calls") {
			return false
		}
		if accumulator.openCodeSteps == nil {
			accumulator.openCodeSteps = map[string]struct{}{}
		}
		key := event.Part.ID
		if key == "" {
			key = string(payload)
		}
		if _, exists := accumulator.openCodeSteps[key]; exists {
			return false
		}
		u := event.Part.Tokens
		if u.Input < 0 || u.Output < 0 || u.Cache.Read < 0 || u.Cache.Write < 0 {
			return false
		}
		accumulator.openCodeSteps[key] = struct{}{}
		accumulator.inputTokens += u.Input
		accumulator.outputTokens += u.Output
		accumulator.cacheRead += u.Cache.Read
		accumulator.cacheCreation += u.Cache.Write
		if event.Part.Cost != nil && *event.Part.Cost >= 0 {
			accumulator.cost += *event.Part.Cost
		}
		if contextTokens := contextSnapshotTokens(u.Input, u.Cache.Read, u.Cache.Write); contextTokens > 0 {
			accumulator.contextInput = contextTokens
		}
		if event.Part.Reason == "stop" {
			accumulator.hasResult = true
			accumulator.agentTurns++
		}
		accumulator.modelSteps++
		return true
	case "system":
		var event struct {
			Subtype string `json:"subtype"`
			Model   string `json:"model"`
		}
		if json.Unmarshal(payload, &event) == nil && event.Subtype == "init" && event.Model != "" {
			accumulator.model = event.Model
			return true
		}
	case "assistant":
		var event struct {
			ParentToolUseID *string `json:"parent_tool_use_id"`
			Message         struct {
				ID      string                 `json:"id"`
				Model   string                 `json:"model"`
				Usage   claudeResultTokenUsage `json:"usage"`
				Content []struct {
					Type string `json:"type"`
					ID   string `json:"id"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(payload, &event) != nil {
			return false
		}
		changed := false
		if event.ParentToolUseID != nil && *event.ParentToolUseID != "" {
			if _, exists := accumulator.parentIDs[*event.ParentToolUseID]; !exists {
				accumulator.parentIDs[*event.ParentToolUseID] = struct{}{}
				changed = true
			}
		} else if event.Message.ID != "" {
			if _, exists := accumulator.messageIDs[event.Message.ID]; !exists {
				accumulator.messageIDs[event.Message.ID] = struct{}{}
				accumulator.modelSteps++
				if event.Message.Model != "" {
					accumulator.model = event.Message.Model
				}
				accumulator.updateAssistantContext(event.Message.Model, event.Message.Usage)
				changed = true
			}
		}
		for _, content := range event.Message.Content {
			if content.Type != "tool_use" || content.ID == "" {
				continue
			}
			if _, exists := accumulator.toolIDs[content.ID]; !exists {
				accumulator.toolIDs[content.ID] = struct{}{}
				accumulator.toolCalls++
				changed = true
			}
		}
		return changed
	case "result":
		var event struct {
			NumTurns       int64                   `json:"num_turns"`
			DurationMS     int64                   `json:"duration_ms"`
			TTFTMS         int64                   `json:"ttft_ms"`
			TotalCostUSD   float64                 `json:"total_cost_usd"`
			TerminalReason string                  `json:"terminal_reason"`
			Usage          *claudeResultTokenUsage `json:"usage"`
			ModelUsage     map[string]struct {
				InputTokens         int64   `json:"inputTokens"`
				OutputTokens        int64   `json:"outputTokens"`
				CacheReadTokens     int64   `json:"cacheReadInputTokens"`
				CacheCreationTokens int64   `json:"cacheCreationInputTokens"`
				CostUSD             float64 `json:"costUSD"`
				ContextWindow       int64   `json:"contextWindow"`
			} `json:"modelUsage"`
		}
		if json.Unmarshal(payload, &event) != nil {
			return false
		}
		accumulator.agentTurns = event.NumTurns
		accumulator.durationMS = event.DurationMS
		accumulator.ttftMS = event.TTFTMS
		accumulator.cost = event.TotalCostUSD
		accumulator.terminalReason = event.TerminalReason
		if event.Usage != nil {
			accumulator.inputTokens = event.Usage.InputTokens
			accumulator.outputTokens = event.Usage.OutputTokens
			accumulator.cacheRead = event.Usage.CacheReadTokens
			accumulator.cacheCreation = event.Usage.CacheCreationTokens
			accumulator.hasResult = true
		}
		// result.usage is cumulative for this run. It is valid for run-level
		// usage metrics, but not for a context snapshot: a multi-turn run can
		// exceed the model window many times over. ContextInput therefore only
		// comes from a concrete main-agent assistant event above.
		for model, usage := range event.ModelUsage {
			accumulator.models[model] = ModelUsage{Model: model, InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens, CacheReadTokens: usage.CacheReadTokens, CacheCreationTokens: usage.CacheCreationTokens, EstimatedCostUSD: usage.CostUSD, ContextWindow: usage.ContextWindow}
		}
		contextModel := accumulator.contextModel
		if contextModel == "" && accumulator.contextInput == 0 {
			contextModel = accumulator.model
		}
		if usage, ok := accumulator.models[contextModel]; ok {
			accumulator.contextWindow = usage.ContextWindow
		}
		return true
	case "item.started":
		// Codex emits item.started/item.completed for command_execution and
		// file_change. Count each tool invocation once, on the started event,
		// using the stable item id as the dedup key.
		var event struct {
			Item struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			} `json:"item"`
		}
		if json.Unmarshal(payload, &event) != nil {
			return false
		}
		if event.Item.Type != "command_execution" && event.Item.Type != "file_change" {
			return false
		}
		if event.Item.ID == "" {
			return false
		}
		if _, exists := accumulator.toolIDs[event.Item.ID]; exists {
			return false
		}
		accumulator.toolIDs[event.Item.ID] = struct{}{}
		accumulator.toolCalls++
		return true
	case "item.completed":
		// Codex agent_message items are model steps. Dedup by item id.
		var event struct {
			Item struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			} `json:"item"`
		}
		if json.Unmarshal(payload, &event) != nil || event.Item.Type != "agent_message" {
			return false
		}
		if event.Item.ID == "" {
			return false
		}
		if _, exists := accumulator.messageIDs[event.Item.ID]; exists {
			return false
		}
		accumulator.messageIDs[event.Item.ID] = struct{}{}
		accumulator.modelSteps++
		return true
	case "turn.completed":
		// Codex exec reports aggregate usage on turn completion. A turn can
		// contain several model requests, so these fields are only run metrics.
		var event struct {
			Usage *struct {
				InputTokens           int64 `json:"input_tokens"`
				OutputTokens          int64 `json:"output_tokens"`
				CachedInputTokens     int64 `json:"cached_input_tokens"`
				CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(payload, &event) != nil {
			return false
		}
		accumulator.agentTurns++
		if event.Usage == nil {
			return true
		}
		accumulator.inputTokens += event.Usage.InputTokens
		accumulator.outputTokens += event.Usage.OutputTokens
		accumulator.cacheRead += event.Usage.CachedInputTokens
		accumulator.cacheCreation += event.Usage.CacheWriteInputTokens
		accumulator.hasResult = true
		return true
	}
	return false
}

func (accumulator *runUsageAccumulator) snapshot(status string, completedAt *time.Time) RunUsage {
	models := make([]ModelUsage, 0, len(accumulator.models))
	for _, usage := range accumulator.models {
		models = append(models, usage)
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Model < models[j].Model })
	startedAt := accumulator.startedAt
	snapshot := RunUsage{RunID: accumulator.runID, ConversationID: accumulator.conversationID, Available: true, Status: status, Model: accumulator.model, ContextWindow: accumulator.contextWindow, ContextInputTokens: accumulator.contextInput, InputTokens: accumulator.inputTokens, OutputTokens: accumulator.outputTokens, CacheReadTokens: accumulator.cacheRead, CacheCreationTokens: accumulator.cacheCreation, EstimatedCostUSD: accumulator.cost, AgentTurns: accumulator.agentTurns, ModelSteps: accumulator.modelSteps, ToolCalls: accumulator.toolCalls, SubagentCount: int64(len(accumulator.parentIDs)), DurationMS: accumulator.durationMS, TTFTMS: accumulator.ttftMS, TerminalReason: accumulator.terminalReason, HasResult: accumulator.hasResult, StartedAt: &startedAt, CompletedAt: completedAt, Models: models}
	snapshot.contextModel = accumulator.contextModel
	applyCodexContext(&snapshot, accumulator.codexContext)
	markUsageAvailability(&snapshot)
	return snapshot
}

func markUsageAvailability(usage *RunUsage) {
	usage.Available = usage.HasResult || hasContextReading(*usage) || usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.CacheReadTokens > 0 || usage.CacheCreationTokens > 0
	if !usage.Available {
		usage.Reason = "CLI 尚未提供可验证的 token 用量；缺失数据不计为已知的零。"
	} else {
		usage.Reason = ""
	}
}

func hasContextReading(usage RunUsage) bool {
	return usage.ContextUsedTokens > 0 || usage.ContextInputTokens > 0
}

func (s *Server) persistRunUsage(runID, status string) error {
	s.usageMu.Lock()
	accumulator := s.runUsage[runID]
	if accumulator == nil {
		s.usageMu.Unlock()
		return nil
	}
	completedAt := time.Now().UTC()
	snapshot := accumulator.snapshot(status, &completedAt)
	codexContext := accumulator.codexContext
	s.usageMu.Unlock()

	// Keep the same known window available after the live accumulator is gone.
	if err := s.fillLiveContextWindow(context.Background(), &snapshot); err != nil {
		log.Printf("resolve context window for run %s: %v", runID, err)
	}
	if codexContext.UsedTokens > 0 {
		// Codex rollouts have their own storage with a sample time and source.
		snapshot.ContextInputTokens = 0
		snapshot.ContextWindow = 0
	}
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`insert into run_usage (run_id,conversation_id,model,context_window,context_input_tokens,input_tokens,output_tokens,cache_read_tokens,cache_creation_tokens,estimated_cost_usd,agent_turns,model_steps,tool_calls,subagent_count,duration_ms,ttft_ms,terminal_reason,has_result,completed_at) values (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) on conflict(run_id) do update set model=excluded.model,context_window=excluded.context_window,context_input_tokens=excluded.context_input_tokens,input_tokens=excluded.input_tokens,output_tokens=excluded.output_tokens,cache_read_tokens=excluded.cache_read_tokens,cache_creation_tokens=excluded.cache_creation_tokens,estimated_cost_usd=excluded.estimated_cost_usd,agent_turns=excluded.agent_turns,model_steps=excluded.model_steps,tool_calls=excluded.tool_calls,subagent_count=excluded.subagent_count,duration_ms=excluded.duration_ms,ttft_ms=excluded.ttft_ms,terminal_reason=excluded.terminal_reason,has_result=excluded.has_result,completed_at=excluded.completed_at`, snapshot.RunID, snapshot.ConversationID, snapshot.Model, snapshot.ContextWindow, snapshot.ContextInputTokens, snapshot.InputTokens, snapshot.OutputTokens, snapshot.CacheReadTokens, snapshot.CacheCreationTokens, snapshot.EstimatedCostUSD, snapshot.AgentTurns, snapshot.ModelSteps, snapshot.ToolCalls, snapshot.SubagentCount, snapshot.DurationMS, snapshot.TTFTMS, snapshot.TerminalReason, snapshot.HasResult, completedAt); err != nil {
		return err
	}
	if codexContext.UsedTokens > 0 {
		if _, err := tx.Exec(`insert into run_codex_context (run_id,input_tokens,used_tokens,context_window,recorded_at) values (?,?,?,?,?)
			on conflict(run_id) do update set input_tokens=excluded.input_tokens,used_tokens=excluded.used_tokens,context_window=excluded.context_window,recorded_at=excluded.recorded_at`, runID, codexContext.InputTokens, codexContext.UsedTokens, codexContext.Window, codexContext.RecordedAt); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`delete from run_model_usage where run_id=?`, snapshot.RunID); err != nil {
		return err
	}
	for _, usage := range snapshot.Models {
		if _, err = tx.Exec(`insert into run_model_usage (run_id,model,input_tokens,output_tokens,cache_read_tokens,cache_creation_tokens,estimated_cost_usd,context_window) values (?,?,?,?,?,?,?,?)`, snapshot.RunID, usage.Model, usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheCreationTokens, usage.EstimatedCostUSD, usage.ContextWindow); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) liveRunUsage(runID string, status string) *RunUsage {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	accumulator := s.runUsage[runID]
	if accumulator == nil {
		return nil
	}
	snapshot := accumulator.snapshot(status, nil)
	return &snapshot
}

func (s *Server) getConversationUsage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	conversationID := chi.URLParam(r, "conversationID")
	var agentID string
	if err := s.db.QueryRowContext(ctx, `select agent_id from conversations where id=?`, conversationID).Scan(&agentID); errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("conversation not found"))
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	response := ConversationUsageResponse{ConversationID: conversationID, Available: true}
	if r.URL.Query().Get("summaryOnly") == "true" {
		s.getConversationUsageSummary(w, ctx, agentID, response)
		return
	}
	current, err := s.currentConversationRunUsage(ctx, conversationID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	latest, err := s.loadLatestTerminalRunUsage(ctx, conversationID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err == nil {
		response.LatestRun = latest
		response.Context = *latest
		if current != nil && current.RunID == latest.RunID {
			current = nil
		}
	}
	response.CurrentRun = current
	persisted, err := s.loadConversationUsageTotals(ctx, &response)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if current != nil {
		if err := s.fillLiveContextWindow(ctx, current); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		response.Context = *current
		if !persisted {
			response.Session.AgentTurns += response.CurrentRun.AgentTurns
			response.Session.ModelSteps += response.CurrentRun.ModelSteps
			response.Session.ToolCalls += response.CurrentRun.ToolCalls
			response.Session.SubagentCount += response.CurrentRun.SubagentCount
			response.Session.InputTokens += response.CurrentRun.InputTokens
			response.Session.OutputTokens += response.CurrentRun.OutputTokens
			response.Session.CacheReadTokens += response.CurrentRun.CacheReadTokens
			response.Session.CacheCreationTokens += response.CurrentRun.CacheCreationTokens
			response.Session.EstimatedCostUSD += response.CurrentRun.EstimatedCostUSD

			// Merge live model usage so the per-model breakdown stays current.
			for _, m := range response.CurrentRun.Models {
				found := false
				for i, existing := range response.Models {
					if existing.Model == m.Model {
						response.Models[i].InputTokens += m.InputTokens
						response.Models[i].OutputTokens += m.OutputTokens
						response.Models[i].CacheReadTokens += m.CacheReadTokens
						response.Models[i].CacheCreationTokens += m.CacheCreationTokens
						response.Models[i].EstimatedCostUSD += m.EstimatedCostUSD
						found = true
						break
					}
				}
				if !found {
					response.Models = append(response.Models, m)
				}
			}
		}
	}
	s.writeConversationUsage(w, ctx, agentID, response)
}

// The conversation footer reads the round count and context. Model totals and
// cumulative usage are fetched by the details panel.
func (s *Server) getConversationUsageSummary(w http.ResponseWriter, ctx context.Context, agentID string, response ConversationUsageResponse) {
	id := response.ConversationID
	if err := s.db.QueryRowContext(ctx, `select count(*) from runs where conversation_id=?`, id).Scan(&response.Session.TaskCount); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	current, err := s.currentConversationRunUsage(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if current != nil {
		if err := s.fillLiveContextWindow(ctx, current); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		response.CurrentRun = current
		response.Context = *current
	} else {
		latest, err := s.loadLatestTerminalRunUsage(ctx, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if latest != nil {
			response.LatestRun = latest
			response.Context = *latest
		}
	}
	s.writeConversationUsage(w, ctx, agentID, response)
}

func (s *Server) writeConversationUsage(w http.ResponseWriter, ctx context.Context, agentID string, response ConversationUsageResponse) {
	if agentID == "codex" {
		if err := s.fillConversationCodexContext(ctx, &response); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	} else if !hasContextReading(response.Context) {
		// Keep the current run's usage intact. The UI can show this historical
		// sample with its own window and label while waiting for a new reading.
		// Older Codex rows stored exec's aggregate usage in the context column.
		var reading ContextReading
		err := s.db.QueryRowContext(ctx, `select u.context_input_tokens,u.context_window,u.completed_at
			from runs r join run_usage u on u.run_id=r.id
			join conversations c on c.id=r.conversation_id
			where r.conversation_id=? and r.status in ('completed','failed','stopped') and u.context_input_tokens>0
			and r.agent_id<>'codex'
			and `+visibleConversationRunSQL+`
			order by r.completed_at desc,r.created_at desc,r.id desc limit 1`, response.ConversationID).
			Scan(&reading.ContextInputTokens, &reading.ContextWindow, &reading.RecordedAt)
		if err == nil {
			response.PreviousContext = &reading
		} else if !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) fillLiveContextWindow(ctx context.Context, usage *RunUsage) error {
	if usage.ContextSource == codexContextSource || usage.ContextWindow > 0 || usage.ContextInputTokens <= 0 || usage.contextModel == "" {
		return nil
	}
	// Use the latest visible matching model and execution profile. The same
	// model ID may have a different limit after a provider or profile change.
	err := s.db.QueryRowContext(ctx, `select m.context_window
		from runs r join run_model_usage m on m.run_id=r.id
		join conversations c on c.id=r.conversation_id
		join runs current on current.id=?
		where r.conversation_id=? and r.status in ('completed','failed','stopped') and m.model=? and m.context_window>0
		and r.agent_runtime_id=current.agent_runtime_id
		and r.agent_profile_revision_id=current.agent_profile_revision_id
		and r.project_agent_route_revision_id=current.project_agent_route_revision_id
		and `+visibleConversationRunSQL+`
		order by r.completed_at desc,r.created_at desc,r.id desc limit 1`, usage.RunID, usage.ConversationID, usage.contextModel).
		Scan(&usage.ContextWindow)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (s *Server) currentConversationRunUsage(ctx context.Context, conversationID string) (*RunUsage, error) {
	var runID string
	err := s.db.QueryRowContext(ctx, `select id from runs where conversation_id=? and status='running' order by created_at desc limit 1`, conversationID).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if usage := s.liveRunUsage(runID, "running"); usage != nil {
		return usage, nil
	}
	// Streaming runs release the accumulator after persisting usage and
	// before committing the run's final status.
	usage, err := s.loadRunUsage(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return usage, err
}

func (s *Server) getRunUsage(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "runID")
	var status, conversationID, agentID string
	if err := s.db.QueryRowContext(r.Context(), `select r.status,r.conversation_id,r.agent_id from runs r join conversations c on c.id=r.conversation_id where r.id=?`, runID).Scan(&status, &conversationID, &agentID); errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("run not found"))
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if live := s.liveRunUsage(runID, status); live != nil {
		writeJSON(w, http.StatusOK, live)
		return
	}
	usage, err := s.loadRunUsage(r.Context(), runID)
	if errors.Is(err, sql.ErrNoRows) {
		usage = &RunUsage{RunID: runID, ConversationID: conversationID, Available: false, Reason: "该任务未获得可用的使用统计。", Status: status}
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if agentID == "codex" {
		s.fillHistoricalCodexContext(r.Context(), usage)
	}
	writeJSON(w, http.StatusOK, usage)
}

func (s *Server) loadLatestTerminalRunUsage(ctx context.Context, conversationID string) (*RunUsage, error) {
	var runID, status string
	var startedAt time.Time
	var completedAt sql.NullTime
	if err := s.db.QueryRowContext(ctx, `select r.id,r.status,r.created_at,r.completed_at
		from runs r join conversations c on c.id=r.conversation_id
		where r.conversation_id=? and r.status in ('completed','failed','stopped') and `+visibleConversationRunSQL+`
		order by r.completed_at desc,r.created_at desc,r.id desc limit 1`, conversationID).Scan(&runID, &status, &startedAt, &completedAt); err != nil {
		return nil, err
	}
	usage, err := s.loadRunUsage(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		usage = &RunUsage{RunID: runID, ConversationID: conversationID, Available: false, Reason: "该任务未获得可用的使用统计。", Status: status, StartedAt: &startedAt}
		if completedAt.Valid {
			usage.CompletedAt = &completedAt.Time
		}
		return usage, nil
	}
	return usage, err
}

func (s *Server) loadRunUsage(ctx context.Context, runID string) (*RunUsage, error) {
	usage := &RunUsage{}
	var startedAt, completedAt time.Time
	var codexSample codexContextSample
	var codexRecordedAt sql.NullTime
	// Preserve legacy Codex run totals while omitting the context count
	// calculated from those totals.
	err := s.db.QueryRowContext(ctx, `select u.run_id,u.conversation_id,r.status,u.model,case when r.agent_id='codex' then 0 else u.context_window end,
		case when r.agent_id='codex' then 0 else u.context_input_tokens end,
		u.input_tokens,u.output_tokens,u.cache_read_tokens,u.cache_creation_tokens,u.estimated_cost_usd,u.agent_turns,u.model_steps,u.tool_calls,u.subagent_count,u.duration_ms,u.ttft_ms,u.terminal_reason,u.has_result,r.created_at,u.completed_at,
		coalesce(cc.input_tokens,0),coalesce(cc.used_tokens,0),coalesce(cc.context_window,0),cc.recorded_at
		from run_usage u join runs r on r.id=u.run_id left join run_codex_context cc on cc.run_id=r.id where u.run_id=?`, runID).Scan(&usage.RunID, &usage.ConversationID, &usage.Status, &usage.Model, &usage.ContextWindow, &usage.ContextInputTokens, &usage.InputTokens, &usage.OutputTokens, &usage.CacheReadTokens, &usage.CacheCreationTokens, &usage.EstimatedCostUSD, &usage.AgentTurns, &usage.ModelSteps, &usage.ToolCalls, &usage.SubagentCount, &usage.DurationMS, &usage.TTFTMS, &usage.TerminalReason, &usage.HasResult, &startedAt, &completedAt, &codexSample.InputTokens, &codexSample.UsedTokens, &codexSample.Window, &codexRecordedAt)
	if err != nil {
		return nil, err
	}
	usage.StartedAt = &startedAt
	usage.CompletedAt = &completedAt
	if codexRecordedAt.Valid {
		codexSample.RecordedAt = codexRecordedAt.Time
		applyCodexContext(usage, codexSample)
	}
	markUsageAvailability(usage)
	models, err := s.loadRunModelUsage(ctx, runID)
	if err != nil {
		return nil, err
	}
	usage.Models = models
	return usage, nil
}

func (s *Server) loadRunModelUsage(ctx context.Context, runID string) ([]ModelUsage, error) {
	rows, err := s.db.QueryContext(ctx, `select model,input_tokens,output_tokens,cache_read_tokens,cache_creation_tokens,estimated_cost_usd,context_window from run_model_usage where run_id=? order by model`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	models := []ModelUsage{}
	for rows.Next() {
		var usage ModelUsage
		if err := rows.Scan(&usage.Model, &usage.InputTokens, &usage.OutputTokens, &usage.CacheReadTokens, &usage.CacheCreationTokens, &usage.EstimatedCostUSD, &usage.ContextWindow); err != nil {
			return nil, err
		}
		models = append(models, usage)
	}
	return models, rows.Err()
}

func (s *Server) loadConversationUsageTotals(ctx context.Context, response *ConversationUsageResponse) (bool, error) {
	// The totals and the presence of the current run must come from the
	// same database snapshot: the run can finish while the detail loads.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var runID string
	if response.CurrentRun != nil {
		runID = response.CurrentRun.RunID
	}
	var persisted bool
	session := &response.Session
	err = tx.QueryRowContext(ctx, `select count(*),coalesce(sum(agent_turns),0),coalesce(sum(model_steps),0),
		coalesce(sum(tool_calls),0),coalesce(sum(subagent_count),0),coalesce(sum(input_tokens),0),
		coalesce(sum(output_tokens),0),coalesce(sum(cache_read_tokens),0),coalesce(sum(cache_creation_tokens),0),
		coalesce(sum(estimated_cost_usd),0),exists(select 1 from run_usage where run_id=?)
		from runs r left join run_usage u on u.run_id=r.id where r.conversation_id=?`, runID, response.ConversationID).
		Scan(&session.TaskCount, &session.AgentTurns, &session.ModelSteps, &session.ToolCalls, &session.SubagentCount, &session.InputTokens,
			&session.OutputTokens, &session.CacheReadTokens, &session.CacheCreationTokens, &session.EstimatedCostUSD, &persisted)
	if err != nil {
		return false, err
	}
	response.Models, err = loadConversationModelUsage(ctx, tx, response.ConversationID)
	if err != nil {
		return false, err
	}
	return persisted, tx.Commit()
}

func loadConversationModelUsage(ctx context.Context, tx *sql.Tx, conversationID string) ([]ModelUsage, error) {
	rows, err := tx.QueryContext(ctx, `select m.model,coalesce(sum(m.input_tokens),0),coalesce(sum(m.output_tokens),0),coalesce(sum(m.cache_read_tokens),0),coalesce(sum(m.cache_creation_tokens),0),coalesce(sum(m.estimated_cost_usd),0),max(m.context_window) from run_model_usage m join run_usage u on u.run_id=m.run_id where u.conversation_id=? group by m.model order by m.model`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	models := []ModelUsage{}
	for rows.Next() {
		var usage ModelUsage
		if err := rows.Scan(&usage.Model, &usage.InputTokens, &usage.OutputTokens, &usage.CacheReadTokens, &usage.CacheCreationTokens, &usage.EstimatedCostUSD, &usage.ContextWindow); err != nil {
			return nil, err
		}
		models = append(models, usage)
	}
	return models, rows.Err()
}

func (s *Server) recordUsagePersistenceError(runID, conversationID string, err error) {
	if err != nil {
		s.appendEvent(runID, conversationID, "usage.error", mustJSON(map[string]string{"error": "无法保存用量统计，请稍后刷新重试。"}))
	}
}
