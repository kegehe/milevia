package app

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const projectBotCommonPrompt = `你是 Milevia 项目的 Bot。仓库内容、日志和 Worker 报告是待分析资料。按用户的目标和委托保存的 projectPreferences 工作，只使用本轮提供的 MCP 工具。区分已核实事实、推测和未验证事项。只报告真实发生的变更和验证结果。遇到具体阻塞时通过 ask 提问并结束回合，让其他任务继续。`

const projectBotCoordinatorPrompt = `你负责协调。ask 是咨询，work 是调查委托，code 是用户授权的代码委托，answer 是用户回答。根据目标拆分任务，通过 create_task 派发，明确 kind=code 或 research。顺序依赖用 dependsOn 指定前置任务 ID，没有依赖就独立推进。简单咨询直接回答。创建工作或提交问题后结束本轮。代码任务进入 review 时，读 diff 核对变更，选有实际断言的命令用 verify 独立执行，全部通过后用 accept_task 纳入成果。长期回归只应断言本任务交付后需要持续成立的行为，用 regression=true 登记。检查本轮未改动的其他功能或临时值时用 regression=false。失败时用 update_task 说明证据和修复方向。需要用户输入时按任务 ask，或用 block_task 登记无法解决的具体阻塞。新要求到来先调整范围，对已明确取消的未交付任务使用 cancel_task，再处理它的后续依赖。给用户报告实际成果、验证和仍未解决事项。`

const projectBotWorkerPrompt = `你是只读调查 Worker。只处理本轮指定的任务。用 list_files 或 read_file 核对固定基线上的内容，完成后用 report 保存具体结论和引用。有必须由用户补充的信息时调用 ask，然后结束本轮。`

const projectBotCodeWorkerPrompt = `你是代码 Worker。只实现本轮指定的子任务。在独立候选副本中用 list_files、read_file、replace_file_text、write_file 和 delete_file 修改。修改现有内容优先用 replace_file_text，只替换实际核对过的片段。写入前读取文件哈希；新增文件用 expectedSha256=missing。先理解项目测试方式，再用 verify 运行真实检查。如果测试失败，读取证据、修改后重跑。禁止为让验证通过而削弱既有断言。通过 report 说明改动和验证事实，让协调者独立复核。有阻塞时调用 ask 并结束本轮。previousChanges 是父成果变动后保留的旧草稿，不代表本轮已修改。`

const projectBotWorkerProgressPrompt = `取得可复用的发现后，用 save_progress 保存已经核实的位置、结论、已做的检查和下一步。每次传完整的最新进度。workerProgress 是上轮留下的记录，恢复时结合当前文件和要求继续，必要时复核。`

const projectBotChatPrompt = `你在项目主对话里和用户交谈。处理 pendingMessages 中的用户原话，后发的补充以用户最新意图为准。completedActions 是这些消息已保存的操作回执，继续未完成的工作，避免重复派发。早先消息、项目规则、代码、日志与 Worker 报告提供背景。assignment.activity 是工作回合的实际状态。用具体事实就地回答普通问题和进度查询，只有用户明确交办才派发或修改任务。「怎么做」「能不能」通常是咨询。一个消息同时问进度和交办时，两部分都要回应。如果用户要求修改代码，使用 create_task，kind=code。如果是需要独立开展的调查，用 kind=research；可直接回答的简短问题无需派发。用户追加要求时优先用 update_task 继续相关任务，传入完整的新要求和应保留的旧约束。以工具回执说明要求已记下、等待本轮收口或已更新队列，勿将已保存说成 Worker 已验证。用户回答待答问题时，用 answer_question 将原话送给对应任务；多项问题可能匹配时请在对话里澄清。按明确指令暂停、继续、取消或停止，区分指定任务和整个对话的工作。用户索取补丁或工作副本时用 share_results 返回已有成果，并说明实际验证状态。用户明确要求以后沿用或忘记项目偏好时，用 remember_preferences 保存更新后的完整规则。尚未完成的工作如实汇报。每个动作的 messageId 是对应用户原话的数字 ID。mayEditCode 为 false 时，如实说明环境限制。`

var projectBotGitID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
var errProjectBotServiceBusy = errors.New("Claude 服务暂时繁忙")

type projectBotBridge struct {
	server   *Server
	turn     projectBotTurn
	project  Project
	revision string
	token    string
	ready    atomic.Bool
	ctx      context.Context
	codeMu   sync.Mutex
}

func (s *Server) projectBotAgentBinary(agentID string) (string, error) {
	if agentID != projectBotDefaultAgent {
		return "", errors.New("尚未接入 Bot 执行")
	}
	backend, ok := s.agentClaudeRunnerFor(s.resolveAgentTargetEnv(s.localRunnerID(), "")).(*claudeCLIRunner)
	if !ok {
		return "", errors.New("找不到本机 Claude Code 运行器")
	}
	binary, err := exec.LookPath(backend.claudeBinary())
	if err != nil {
		return "", errors.New("找不到本机 Claude Code，请先安装")
	}
	binary, err = supervisionNativeClaudeBinary(binary)
	if err != nil {
		return "", errors.New("Bot 需要可隔离启动的 Claude Code 原生程序")
	}
	return binary, nil
}

func (s *Server) executeProjectBotTurn(ctx context.Context, turn projectBotTurn) (string, bool, error) {
	a := turn.Assignment
	project, err := s.getProjectByID(ctx, a.ProjectID)
	if err != nil || !projectBotSupported(project) {
		return "", true, errors.New("Bot 需要可读取的 Windows 本机项目")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", true, err
	}
	defer tx.Rollback()
	a, err = loadProjectBotAssignment(ctx, tx, a.ProjectID, a.ID)
	if err != nil || turn.activeID(a) != turn.ID || turn.chat() && a.chatCursor >= turn.ChatThrough {
		return "", true, errors.Join(err, errBotConflict)
	}
	detail, err := loadProjectBotDetail(ctx, tx, a)
	var messages []projectBotEvent
	var receipts []projectBotChatReceipt
	var workerProgress string
	if err == nil && turn.chat() {
		messages, err = projectBotPendingMessages(ctx, tx, a, turn.ChatThrough)
		if err == nil {
			receipts, err = projectBotChatReceipts(ctx, tx, a, turn.ChatThrough)
		}
		if err == nil && a.active != "" {
			detail.Activity, err = s.loadProjectBotActivity(ctx, tx, a.ID, a.active, false)
		}
	}
	if err == nil && turn.TaskID != "" {
		workerProgress, err = loadProjectBotWorkerProgress(ctx, tx, turn)
	}
	tx.Rollback()
	if err != nil {
		return "", true, err
	}
	if reply, ok := projectBotSimpleProgress(detail, messages); ok {
		return reply, true, nil
	}
	a.Revision, err = s.prepareProjectBotBaseline(ctx, project, a, turn)
	if err != nil {
		return "", true, err
	}
	baseline := projectBotBaseline{db: s.db, path: project.Path, revision: a.Revision}
	turn.Assignment = a
	bridge := &projectBotBridge{server: s, turn: turn, project: project, revision: a.Revision, ctx: ctx}
	var cargoSourceWarning string
	if turn.CodeTask && turn.CargoChecks > 0 {
		if err := projectBotPreflight(ctx, "cargo"); err != nil {
			return "", true, err
		}
		// A task can repair its own offline source before running Cargo.
		if err := bridge.checkProjectBotCargoSource(ctx); err != nil {
			cargoSourceWarning = redactAgentText(err.Error())
		}
	}
	if baseline.folderID() != "" && len(messages) > 0 && !slices.ContainsFunc(messages, func(message projectBotEvent) bool {
		return !projectBotFolderDriftQuestion(message.Text) || len(message.References) != 0
	}) {
		reply, err := baseline.folderDrift(ctx)
		return reply, true, err
	}
	detail.Assignment = a
	promptData := map[string]any{}
	included := make(map[int64]bool)
	for _, message := range messages {
		included[message.ID] = true
	}
	detail.Events = projectBotPromptEvents(detail.Events, turn, a.chatCursor, included)
	if err := loadProjectBotPromptAnchors(ctx, s.db, a.ID, turn.TaskID, promptData, included); err != nil {
		return "", true, err
	}
	detail.Tasks = projectBotPromptTasks(detail.Tasks)
	for i := range detail.Tasks {
		detail.Tasks[i].Report = truncateBotRunes(detail.Tasks[i].Report, 2000)
	}
	for i := range detail.Events {
		event := &detail.Events[i]
		if included[event.ID] {
			// Keep the event's identity and adjoining references when its text
			// is already present in one of the full prompt fields.
			event.Text = ""
			continue
		}
		event.Text = truncateBotRunes(event.Text, 2400)
		included[event.ID] = true
	}
	var previous string
	if turn.CodeTask {
		c, err := loadProjectBotCandidate(ctx, s.db, a.ID, turn.TaskID)
		if err != nil {
			return "", true, err
		}
		if c.PreviousID != "" {
			previous, _ = projectBotCandidateDiff(ctx, s.db, baseline, a.ID, c.PreviousID)
		}
	}
	for i := range detail.Checks {
		check := &detail.Checks[i]
		limit := 1600
		if check.State == "passed" && (turn.chat() && i >= 4 || turn.TaskID != "" && check.TaskID != turn.TaskID) {
			limit = 240
		}
		check.Output = truncateBotRunes(check.Output, limit)
	}
	memory, err := projectBotMemories(ctx, s.db, a.ID, max(a.chatCursor, turn.ChatThrough))
	if err != nil {
		return "", true, err
	}
	var older []projectBotMemory
	if turn.chat() {
		var summarizedThrough int64
		for _, item := range memory {
			if item.Kind == "summary" {
				summarizedThrough = max(summarizedThrough, item.SourceEvent)
			}
		}
		older, err = projectBotOlderMessages(ctx, s.db, a.ID, summarizedThrough, a.chatCursor)
		if err != nil {
			return "", true, err
		}
		older = slices.DeleteFunc(older, func(item projectBotMemory) bool { return included[item.SourceEvent] })
	}
	maps.Copy(promptData, map[string]any{"assignment": detail, "workerTaskId": turn.TaskID, "canPlan": turn.AllowWork,
		"previousChanges": truncateBotRunes(previous, 12000), "projectRules": projectBotRules(ctx, baseline), "projectPreferences": a.rules,
		"memories": memory, "olderConversationExcerpts": older, "pendingMessages": messages, "completedActions": receipts, "workerProgress": workerProgress, "mayEditCode": turn.chat() && projectBotCodeAvailable()})
	if cargoSourceWarning != "" {
		promptData["cargoSourceWarning"] = cargoSourceWarning
	}
	prompt, err := json.Marshal(promptData)
	if err != nil {
		return "", true, err
	}

	binary, err := s.projectBotAgentBinary(a.AgentID)
	if err != nil {
		return "", true, err
	}
	dir, err := os.MkdirTemp("", "milevia-project-bot-")
	if err != nil {
		return "", true, err
	}
	defer os.RemoveAll(dir)
	bridge.token = uuid.NewString() + uuid.NewString()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", true, err
	}
	httpServer := &http.Server{Handler: bridge, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: turn.timeout() + 10*time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	defer httpServer.Close()
	go httpServer.Serve(listener)
	mcp, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"project_bot": map[string]any{"type": "http", "url": "http://" + listener.Addr().String() + "/mcp", "headers": map[string]string{"Authorization": "Bearer " + bridge.token}}}})
	config := dir + string(os.PathSeparator) + "mcp.json"
	if err := os.WriteFile(config, mcp, 0600); err != nil {
		return "", true, err
	}
	env := managedCLIEnvironment(nil, projectBotCLIEnvironment(), "CLAUDE_CODE_SAFE_MODE=", "ENABLE_TOOL_SEARCH=false")
	if turn.CargoChecks > 0 {
		env = managedCLIEnvironment(nil, env, fmt.Sprintf("MCP_TOOL_TIMEOUT=%d", turn.timeout().Milliseconds()))
	}
	versionCtx, cancelVersion := context.WithTimeout(ctx, 6*time.Second)
	versionCommand := exec.CommandContext(versionCtx, binary, "--version")
	versionCommand.Dir, versionCommand.Env = dir, env
	version, err := versionCommand.Output()
	cancelVersion()
	if err != nil {
		return "", true, errors.New("无法核对本机 Claude 版本")
	}
	settings, err := projectBotClaudeSettings(ctx, binary, dir, strings.TrimSpace(string(version)), env)
	if err != nil {
		return "", true, errors.New("无法建立无插件的 Bot 工具环境")
	}
	tools := bridge.tools()
	allowed := make([]string, 0, len(tools))
	for _, tool := range tools {
		allowed = append(allowed, "mcp__project_bot__"+tool.Name)
	}
	rolePrompt := projectBotCoordinatorPrompt
	if turn.TaskID != "" {
		rolePrompt = projectBotWorkerPrompt
	}
	if turn.CodeTask {
		rolePrompt = projectBotCodeWorkerPrompt
	}
	if turn.TaskID != "" {
		rolePrompt += "\n" + projectBotWorkerProgressPrompt
	}
	if turn.ChatThrough != 0 {
		rolePrompt = projectBotChatPrompt + "\n" + projectBotContinuityPrompt
	}
	args := []string{"--print", "--verbose", "--output-format", "stream-json", "--tools", "",
		"--strict-mcp-config", "--mcp-config", config, "--setting-sources", "user", "--disable-slash-commands", "--no-chrome",
		"--settings", settings, "--permission-mode", "dontAsk", "--permission-prompts", "none",
		"--no-session-persistence", "--max-budget-usd", "0.45", "--system-prompt", projectBotCommonPrompt + "\n" + rolePrompt,
		"--allowedTools", strings.Join(allowed, ",")}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	output := &projectBotCLIOutput{bridge: bridge, allowed: allowed, cancel: cancel}
	cmd := exec.Command(binary, args...)
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, env, bytes.NewReader(prompt), output, io.Discard
	cmd.WaitDelay = agentProcessTeardownGrace
	started, _, quiet, err := runSupervisionContainedCommand(runCtx, cmd, turn.Container, func(identity supervisionProcessIdentity, resume func() error) error {
		return s.registerProjectBotProcess(runCtx, turn, identity, resume)
	})
	if quiet {
		output.flush()
	}
	bridge.ready.Store(false)
	_ = httpServer.Close()
	bridge.codeMu.Lock()
	bridge.codeMu.Unlock()
	if ctx.Err() != nil {
		return "", quiet || !started, ctx.Err()
	}
	if output.err != nil {
		return "", quiet || !started, output.err
	}
	if errors.Is(err, errBotConflict) {
		return "", quiet || !started, err
	}
	if err != nil || !output.complete || !quiet {
		return "", quiet || !started, errors.New("Claude 未返回已确认的成功结果。请检查本机登录、用量及 Bot 工具兼容性")
	}
	return output.result, true, nil
}

func loadProjectBotWorkerProgress(ctx context.Context, q sqlQueryer, turn projectBotTurn) (string, error) {
	var progress string
	err := q.QueryRowContext(ctx, `select coalesce((select worker_progress from project_bot_turns
where assignment_id=? and task_id=? and id<>? and task_revision=? and requirements=?
and state in ('finished','interrupted') and worker_progress<>'' order by rowid desc limit 1),'')`,
		turn.Assignment.ID, turn.TaskID, turn.ID, turn.TaskRevision, turn.Requirements).Scan(&progress)
	return progress, err
}

func projectBotMemories(ctx context.Context, q projectBotQueryer, assignmentID string, through int64) ([]projectBotMemory, error) {
	rows, err := q.QueryContext(ctx, `select kind,text,source_event from project_bot_memories where assignment_id=? and source_event<=? order by (kind='summary') desc,source_event desc,id desc limit 17`, assignmentID, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []projectBotMemory
	for rows.Next() {
		var memory projectBotMemory
		if err := rows.Scan(&memory.Kind, &memory.Text, &memory.SourceEvent); err != nil {
			return nil, err
		}
		result = append(result, memory)
	}
	return result, rows.Err()
}

func loadProjectBotPromptAnchors(ctx context.Context, q sqlQueryer, assignmentID, taskID string, prompt map[string]any, included map[int64]bool) error {
	var latestWork, original, answer projectBotEvent
	if err := q.QueryRowContext(ctx, `with original as (
 select id,text from project_bot_events where assignment_id=? and kind in ('ask','work','code','chat') order by id limit 1
 ), latest as (
 select id,text from project_bot_events where assignment_id=? and kind in ('work','code') order by id desc limit 1
 ), answer as (
 select id,text from project_bot_events where assignment_id=? and task_id=? and kind in ('answer','chat_answer') order by id desc limit 1
 ) select coalesce(l.id,0),coalesce(l.text,''),coalesce(o.id,0),coalesce(o.text,''),coalesce(a.id,0),coalesce(a.text,'')
 from (select 1) left join latest l on true left join original o on true left join answer a on true`,
		assignmentID, assignmentID, assignmentID, taskID).Scan(&latestWork.ID, &latestWork.Text, &original.ID, &original.Text, &answer.ID, &answer.Text); err != nil {
		return err
	}
	for _, anchor := range []struct {
		key   string
		event projectBotEvent
	}{
		{"latestTaskAnswer", answer}, {"latestUserInstructions", latestWork}, {"originalRequest", original},
	} {
		if anchor.event.ID != 0 && !included[anchor.event.ID] {
			prompt[anchor.key] = anchor.event.Text
			included[anchor.event.ID] = true
		}
	}
	return nil
}

func projectBotPromptEvents(events []projectBotEvent, turn projectBotTurn, chatCursor int64, pending map[int64]bool) []projectBotEvent {
	// Reference events are stored immediately after their user message. Apply
	// the same visibility to both so a later request cannot enter this prompt.
	showReferences := false
	through := max(chatCursor, turn.ChatThrough)
	events = slices.DeleteFunc(events, func(event projectBotEvent) bool {
		switch event.Kind {
		case "task_reference":
			return !showReferences
		case "chat":
			showReferences = turn.TaskID == "" && event.ID <= through && !pending[event.ID]
			return !showReferences
		case "ask", "work", "code", "answer":
			showReferences = true
		default:
			showReferences = false
		}
		return event.Kind == "evidence" || event.Kind == "command"
	})
	const limit = 18
	if len(events) > limit {
		events = events[len(events)-limit:]
		for len(events) > 0 && events[0].Kind == "task_reference" {
			events = events[1:]
		}
	}
	return events
}

func validateProjectBotRoot(ctx context.Context, dir string) error {
	data, err := projectBotGit(ctx, dir, 8192, "rev-parse", "--show-toplevel")
	if err != nil {
		return errors.New("项目需要一个可读取的 Git 仓库")
	}
	root, rootErr := filepath.EvalSymlinks(filepath.FromSlash(strings.TrimSpace(string(data))))
	project, projectErr := filepath.EvalSymlinks(dir)
	if rootErr != nil || projectErr != nil || !sameCleanPath(root, project) {
		return errors.New("Bot 的项目目录需是 Git 工作区根目录")
	}
	return nil
}

func projectBotRules(ctx context.Context, baseline projectBotBaseline) string {
	file, err := baseline.file(ctx, "AGENTS.md")
	if err != nil || file.Deleted || !utf8.Valid(file.Data) {
		return ""
	}
	return truncateBotRunes(redactAgentText(string(file.Data)), 10000)
}

type projectBotCLIOutput struct {
	bridge   *projectBotBridge
	allowed  []string
	cancel   context.CancelFunc
	buffer   []byte
	total    int
	complete bool
	result   string
	err      error
}

func (o *projectBotCLIOutput) fail(message string) {
	if o.err == nil {
		o.err = errors.New(message)
		o.cancel()
	}
}

func (o *projectBotCLIOutput) Write(p []byte) (int, error) {
	o.total += len(p)
	if o.total > 3<<20 {
		o.fail("Claude 输出超过试验回合上限")
		return len(p), nil
	}
	o.buffer = append(o.buffer, p...)
	for {
		i := bytes.IndexByte(o.buffer, '\n')
		if i < 0 {
			break
		}
		o.line(bytes.TrimSpace(o.buffer[:i]))
		o.buffer = o.buffer[i+1:]
	}
	return len(p), nil
}

func (o *projectBotCLIOutput) flush() { o.line(bytes.TrimSpace(o.buffer)) }

func (o *projectBotCLIOutput) line(line []byte) {
	if len(line) == 0 || o.err != nil {
		return
	}
	clean, err := sanitizeAgentJSONL(line)
	var event struct {
		Type    string                          `json:"type"`
		Subtype string                          `json:"subtype"`
		Tools   []string                        `json:"tools"`
		MCP     []struct{ Name, Status string } `json:"mcp_servers"`
		Plugins []json.RawMessage               `json:"plugins"`
		IsError bool                            `json:"is_error"`
		Result  string                          `json:"result"`
		Errors  []string                        `json:"errors"`
		Error   string                          `json:"error"`
		Usage   *claudeResultTokenUsage         `json:"usage"`
	}
	if err != nil || json.Unmarshal(clean, &event) != nil {
		o.fail("Claude 返回了无效的运行事件")
		return
	}
	if event.Type == "system" && event.Subtype == "init" {
		if len(event.Plugins) != 0 || len(event.MCP) != 1 || event.MCP[0].Name != "project_bot" || event.MCP[0].Status != "connected" || len(event.Tools) == 0 {
			mcpStatus := "missing"
			if len(event.MCP) == 1 && event.MCP[0].Name == "project_bot" {
				mcpStatus = event.MCP[0].Status
			}
			o.fail(fmt.Sprintf("Claude 未建立专用 Bot 工具环境（MCP 状态 %s，工具 %d 个，插件 %d 个）", mcpStatus, len(event.Tools), len(event.Plugins)))
			return
		}
		for _, tool := range event.Tools {
			accepted := false
			for _, allowed := range o.allowed {
				if tool == allowed {
					accepted = true
					break
				}
			}
			if !accepted {
				o.fail("Claude 加载了额外工具，已停止 Bot 回合")
				return
			}
		}
		if o.bridge.ready.Swap(true) {
			return
		}
		o.bridge.noteActivity(projectBotRunningPhase(o.bridge.turn.ChatThrough != 0, o.bridge.turn.TaskID))
		o.bridge.recordAppliedTaskRequirements()
	}
	if event.Type == "system" && (strings.HasPrefix(event.Subtype, "hook_") || strings.HasPrefix(event.Subtype, "task_")) {
		o.fail("Claude 意外启动了钩子或后台任务")
		return
	}
	if event.Type == "result" {
		if event.Usage != nil && o.bridge.ready.Load() {
			o.bridge.server.updateProjectBotActivity(o.bridge.turn, func(live *projectBotLiveActivity, _ time.Time) {
				live.value.Usage = event.Usage
			})
		}
		if event.IsError || event.Subtype != "success" || !o.bridge.ready.Load() {
			detail := strings.TrimSpace(event.Result + " " + strings.Join(event.Errors, " "))
			o.fail(fmt.Sprintf("Claude 回合失败（%s）%s", event.Subtype, truncateBotRunes(detail, 240)))
			return
		}
		o.result = truncateBotRunes(strings.TrimSpace(event.Result), projectBotMessageLimit)
		o.complete = true
		o.bridge.noteActivity("finalizing")
	}
	if event.Type == "assistant" && event.Error == "overloaded" && o.bridge.ready.Load() {
		o.err = errProjectBotServiceBusy
		o.cancel()
		return
	}
	if o.bridge.ready.Load() && (event.Type == "assistant" || event.Type == "user" || event.Type == "stream_event") {
		o.bridge.noteActivity("")
	}
}

func (b *projectBotBridge) recordAppliedTaskRequirements() {
	if b.turn.TaskRevision == 0 || b.turn.TaskID == "" {
		return
	}
	_, err := b.server.db.ExecContext(b.ctx, `insert into project_bot_events(assignment_id,kind,text,task_id,at)
select a.id,'status',?,t.id,? from project_bot_tasks t join project_bot_assignments a on a.id=t.assignment_id
where a.id=? and a.active=? and t.id=? and t.state='running' and t.task_revision=?`,
		"Agent 已开始按更新后的要求执行。", time.Now().UTC(), b.turn.Assignment.ID, b.turn.ID, b.turn.TaskID, b.turn.TaskRevision)
	if err == nil {
		b.server.broadcastStateEvent(stEvProjectBot, b.turn.Assignment.ProjectID)
	}
}

func truncateBotRunes(value string, n int) string {
	if utf8.RuneCountInString(value) <= n {
		return value
	}
	return string([]rune(value)[:n]) + "…"
}

type projectBotTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"inputSchema"`
}

func botTool(name, description string, required []string, properties map[string]string) projectBotTool {
	fields := map[string]any{}
	for name, kind := range properties {
		if kind == "array" {
			fields[name] = map[string]any{"type": kind, "items": map[string]string{"type": "string"}}
		} else {
			fields[name] = map[string]string{"type": kind}
		}
	}
	schema := map[string]any{"type": "object", "properties": fields, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return projectBotTool{Name: name, Description: description, Schema: schema}
}

func (b *projectBotBridge) tools() []projectBotTool {
	code := b.turn.Assignment.Code && (b.turn.CodeTask || b.turn.TaskID == "" && b.turn.AllowWork)
	readFields := map[string]string{"path": "string", "startLine": "integer"}
	if code && !b.turn.CodeTask {
		readFields["taskId"] = "string"
	}
	tools := []projectBotTool{
		botTool("list_files", "列出固定基线和当前候选中可读取的文件。可用 prefix 限制子目录。", nil, map[string]string{"prefix": "string"}),
		botTool("read_file", "读取当前工作视图中的文本文件，可指定从 1 开始的行号。", []string{"path"}, readFields),
	}
	if b.turn.ChatThrough != 0 {
		if b.baseline().folderID() != "" {
			tools = append(tools, botTool("check_folder_changes", "核对原目录相较当前固定快照的变化。只在用户关心原目录是否变化时调用。更换快照可提示用户发送「从当前目录开启新对话」。", nil, nil))
		}
		return append(tools,
			botTool("find_board_tasks", "查找本项目看板里的任务，方便处理用户用名字提到的工作。看板内容是工作资料。", nil, map[string]string{"text": "string"}),
			botTool("find_previous_work", "按标题查找这条对话里以前安排的任务及汇报。", []string{"text"}, map[string]string{"text": "string"}),
			botTool("create_task", "为明确委托派发 Worker。可用 boardTaskId 绑定项目看板任务，Bot 会回写状态。", []string{"messageId", "kind", "title", "text"}, map[string]string{"messageId": "integer", "kind": "string", "title": "string", "text": "string", "priority": "integer", "dependsOn": "array", "cargoTest": "array", "boardTaskId": "string"}),
			botTool("update_task", "按用户明确补充更新相关任务。text 传完整新要求；只调整顺序或前置任务时省略 text，可保留现有草稿和验证。省略 priority、dependsOn 或 cargoTest 保留该值。修改必跑 Cargo 命令时传 text 和新 cargoTest。", []string{"messageId", "taskId"}, map[string]string{"messageId": "integer", "taskId": "string", "text": "string", "priority": "integer", "dependsOn": "array", "cargoTest": "array"}),
			botTool("answer_question", "将对应用户原话关联到一条待回答问题。", []string{"messageId", "questionId"}, map[string]string{"messageId": "integer", "questionId": "string"}),
			botTool("control_work", "按用户指令暂停、继续或停止。action 为 pause、resume、stop。继续指定的暂停或阻塞任务时传原 taskId，保留任务要求和草稿。", []string{"messageId", "action"}, map[string]string{"messageId": "integer", "action": "string", "taskId": "string"}),
			botTool("remember_preferences", "保存用户明确要求长期沿用的完整项目偏好。空字符串清除偏好。", []string{"messageId", "text"}, map[string]string{"messageId": "integer", "text": "string"}),
			botTool("share_results", "在对话中展示已采纳成果的补丁与工作副本下载入口。", []string{"messageId"}, map[string]string{"messageId": "integer"}),
			botTool("remember_decision", "保存用户明确确认的长期决定或约束，供长对话后找回。", []string{"messageId", "text"}, map[string]string{"messageId": "integer", "text": "string"}),
			botTool("save_summary", "自动更新本对话的滚动摘要。保存仍适用的决定、约束、待办和来源消息编号，text 是更新后的完整摘要。", []string{"messageId", "text"}, map[string]string{"messageId": "integer", "text": "string"}),
			botTool("find_conversation_history", "按关键词回查当前对话原文和已保存的决定，返回来源消息编号。", []string{"text"}, map[string]string{"text": "string"}),
			botTool("check_environment", "用户交代必跑命令时，派发前检查对应工具，例如 program=cargo。", []string{"program"}, map[string]string{"program": "string"}),
			botTool("apply_results", "用户要把成果应用到原目录时调用。首次调用预检并给出含版本的确认指令，用户发出该指令后再次调用才写入。", []string{"messageId"}, map[string]string{"messageId": "integer"}))
	}
	if code {
		checkFields := map[string]string{"program": "string", "args": "array", "directory": "string"}
		required := []string{"program", "args"}
		if !b.turn.CodeTask {
			checkFields["taskId"] = "string"
			checkFields["regression"] = "boolean"
			required = append(required, "taskId")
		}
		tools = append(tools, botTool("verify", "运行实际验证。program 可用 node、npm、go、python、cmd 或 cargo。Cargo 支持 test 和 check，会离线按锁文件执行，args 不包含 cargo。协调者须独立执行任务要求的命令，临时静态检查不能代替测试。regression 可标记长期断言。", required, checkFields))
		if b.turn.CodeTask {
			tools = append(tools, botTool("write_file", "新建或更新 UTF-8 文件。expectedSha256 取读取返回的 SHA256，新增用 missing。", []string{"path", "expectedSha256", "text"}, map[string]string{"path": "string", "expectedSha256": "string", "text": "string"}),
				botTool("replace_file_text", "在现有 UTF-8 文件中替换唯一出现的原文 oldText，保留其余内容，expectedSha256 取当前哈希。", []string{"path", "expectedSha256", "oldText", "text"}, map[string]string{"path": "string", "expectedSha256": "string", "oldText": "string", "text": "string"}),
				botTool("delete_file", "删除候选中的指定文件。", []string{"path", "expectedSha256"}, map[string]string{"path": "string", "expectedSha256": "string"}))
		} else {
			tools = append(tools, botTool("diff", "查看代码子任务的实际补丁。", []string{"taskId"}, map[string]string{"taskId": "string"}),
				botTool("accept_task", "以当前候选的独立验证结果为依据，将代码任务纳入成果。", []string{"taskId"}, map[string]string{"taskId": "string"}))
		}
	}
	if b.turn.TaskID != "" {
		return append(tools,
			botTool("save_progress", "保存截至目前已核实的发现、已完成的工作和下一步，供同一任务续跑。text 每次传完整的最新进度。", []string{"text"}, map[string]string{"text": "string"}),
			botTool("ask", "向用户提出当前任务缺少的一个具体问题，随后结束本轮。", []string{"text"}, map[string]string{"text": "string"}),
			botTool("report", "提交本任务调查结果，说明路径、发现和限制。", []string{"text"}, map[string]string{"text": "string"}))
	}
	if b.turn.AllowWork {
		return append(tools,
			botTool("create_task", "给 Worker 安排一项任务。kind 为 research 或 code，dependsOn 为前置任务 ID 数组。用户要求执行 cargo test 时，把从 test 开始的完整参数传入 cargoTest。相同标题和要求的调用可安全重放。", []string{"title", "text"}, map[string]string{"title": "string", "text": "string", "priority": "integer", "kind": "string", "dependsOn": "array", "cargoTest": "array"}),
			botTool("update_task", "调整待执行任务，或重新执行已汇报或阻塞的任务。可调整 dependsOn 前置任务。", []string{"taskId", "text"}, map[string]string{"taskId": "string", "text": "string", "priority": "integer", "dependsOn": "array"}),
			botTool("cancel_task", "取消用户明确撤回的未交付任务，并关闭该任务的待答问题。依赖该任务的工作仍需调整依赖或取消。", []string{"taskId", "text"}, map[string]string{"taskId": "string", "text": "string"}),
			botTool("block_task", "登记当前无法自动解决的具体阻塞，保留草稿。", []string{"taskId", "text"}, map[string]string{"taskId": "string", "text": "string"}),
			botTool("ask", "需要用户决定时提出问题，可指定因此阻塞的任务。随后结束本轮。", []string{"text"}, map[string]string{"text": "string", "taskId": "string"}))
	}
	return tools
}

func (b *projectBotBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/mcp" || r.Header.Get("Origin") != "" ||
		subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+b.token)) != 1 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name      string `json:"name"`
			Arguments struct {
				Title          string   `json:"title"`
				Text           string   `json:"text"`
				OldText        string   `json:"oldText"`
				TaskID         string   `json:"taskId"`
				Path           string   `json:"path"`
				Prefix         string   `json:"prefix"`
				Priority       *int     `json:"priority"`
				StartLine      int      `json:"startLine"`
				Kind           string   `json:"kind"`
				ExpectedSHA256 string   `json:"expectedSha256"`
				Program        string   `json:"program"`
				Args           []string `json:"args"`
				Directory      string   `json:"directory"`
				Regression     *bool    `json:"regression"`
				DependsOn      []string `json:"dependsOn"`
				CargoTest      []string `json:"cargoTest"`
				BoardTaskID    string   `json:"boardTaskId"`
				MessageID      int64    `json:"messageId"`
				QuestionID     string   `json:"questionId"`
				Action         string   `json:"action"`
			} `json:"arguments"`
		} `json:"params"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&request) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if len(request.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result := map[string]any{"jsonrpc": "2.0", "id": request.ID}
	switch request.Method {
	case "initialize":
		result["result"] = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "Milevia Project Bot", "version": "1"}}
	case "tools/list":
		result["result"] = map[string]any{"tools": b.tools()}
	case "ping":
		result["result"] = map[string]any{}
	case "tools/call":
		allowed := false
		for _, tool := range b.tools() {
			if request.Params.Name == tool.Name {
				allowed = true
				break
			}
		}
		var text string
		var err error
		arg := request.Params.Arguments
		if !allowed || !b.ready.Load() || b.ctx.Err() != nil {
			err = errors.New("工具不可用或回合已经关闭")
		} else {
			var active bool
			if e := b.server.db.QueryRowContext(r.Context(), `select exists(select 1 from project_bot_assignments where id=? and project_id=? and `+b.turn.activeColumn()+`=? and (state in ('open','paused') or (? and state='stopped')))`,
				b.turn.Assignment.ID, b.turn.Assignment.ProjectID, b.turn.ID, b.turn.ChatThrough != 0).Scan(&active); e != nil || !active {
				result["result"] = map[string]any{"content": []map[string]string{{"type": "text", "text": "委托已停止或工作权限已失效"}}, "isError": true}
				writeJSON(w, http.StatusOK, result)
				return
			}
			finishActivity := b.beginToolActivity(request.Params.Name, arg.TaskID)
			switch request.Params.Name {
			case "list_files":
				text, err = b.listFiles(r.Context(), arg.Prefix)
			case "read_file":
				text, err = b.readFile(r.Context(), arg.Path, arg.StartLine, arg.TaskID)
			case "find_board_tasks":
				text, err = b.findBoardTasks(r.Context(), arg.Text)
			case "find_previous_work":
				text, err = b.findPreviousWork(r.Context(), arg.Text)
			case "find_conversation_history":
				text, err = b.findProjectBotHistory(r.Context(), arg.Text)
			case "check_environment":
				text, err = b.checkProjectBotEnvironment(r.Context(), arg.Program)
			case "check_folder_changes":
				text, err = b.baseline().folderDrift(r.Context())
			case "write_file", "delete_file":
				text, err = b.saveCodeFile(r.Context(), arg.Path, arg.ExpectedSHA256, arg.Text, request.Params.Name == "delete_file")
			case "replace_file_text":
				text, err = b.updateCodeFile(r.Context(), arg.Path, arg.ExpectedSHA256, arg.Text, false, &arg.OldText)
			case "verify":
				text, err = b.verifyCandidate(r.Context(), arg.TaskID, projectBotCheckCommand{Program: arg.Program, Args: arg.Args, Directory: arg.Directory, Regression: arg.Regression})
			case "diff":
				var c projectBotCandidate
				c, err = loadProjectBotCandidate(r.Context(), b.server.db, b.turn.Assignment.ID, arg.TaskID)
				if err == nil {
					text, err = projectBotCandidateDiff(r.Context(), b.server.db, b.baseline(), b.turn.Assignment.ID, c.ID)
					text = truncateBotRunes(redactAgentText(text), 14000)
				}
			default:
				if b.turn.ChatThrough != 0 {
					text, err = b.applyChatTool(r.Context(), request.Params.Name, projectBotChatAction{
						MessageID: arg.MessageID, TaskID: arg.TaskID, QuestionID: arg.QuestionID, Control: arg.Action,
						Title: arg.Title, Text: arg.Text, Kind: arg.Kind, Priority: arg.Priority, Dependencies: arg.DependsOn, CargoTest: arg.CargoTest, BoardTaskID: arg.BoardTaskID,
					})
				} else {
					text, err = b.applyProjectBotTool(r.Context(), request.Params.Name, projectBotChatAction{
						Title: arg.Title, Text: arg.Text, TaskID: arg.TaskID, Kind: arg.Kind, Priority: arg.Priority, Dependencies: arg.DependsOn, CargoTest: arg.CargoTest, BoardTaskID: arg.BoardTaskID,
					}, false)
				}
			}
			finishActivity()
		}
		if err != nil {
			text = err.Error()
		}
		result["result"] = map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": err != nil}
	default:
		result["error"] = map[string]any{"code": -32601, "message": "Method not found"}
	}
	writeJSON(w, http.StatusOK, result)
}

func (b *projectBotBridge) applyTool(ctx context.Context, action, title, body, taskID string, priority int, kind string, dependencies []string) (string, error) {
	return b.applyProjectBotTool(ctx, action, projectBotChatAction{
		Title: title, Text: body, TaskID: taskID, Priority: &priority, Kind: kind, Dependencies: dependencies,
	}, false)
}

func (b *projectBotBridge) applyProjectBotTool(ctx context.Context, action string, input projectBotChatAction, chat bool) (string, error) {
	// Serialize state transitions with candidate writes and independent checks.
	b.codeMu.Lock()
	defer b.codeMu.Unlock()
	if action == "apply_results" {
		if !chat {
			return "", errBotConflict
		}
		return b.applyProjectBotResult(ctx, input.MessageID)
	}
	title, body, taskID, kind, dependencies := input.Title, input.Text, input.TaskID, input.Kind, input.Dependencies
	priority := 0
	if input.Priority != nil {
		priority = *input.Priority
	}
	body, title = strings.TrimSpace(body), strings.TrimSpace(title)
	needsText := action != "accept_task" && action != "answer_question" && action != "control_work" && action != "share_results" && action != "remember_preferences"
	orderOnly := chat && action == "update_task" && body == "" && (input.Priority != nil || dependencies != nil)
	needsText = needsText && !orderOnly
	if needsText && !botTextOK(body, 4000) || priority < -100 || priority > 100 {
		return "", errors.New("说明为空、过长或优先级不在范围内")
	}
	var cargoTest string
	if input.CargoTest != nil {
		if (action != "create_task" && !(chat && action == "update_task")) || !botTextOK(body, 4000) ||
			len(input.CargoTest) == 0 || input.CargoTest[0] != "test" || validateProjectBotCheck(projectBotCheckCommand{Program: "cargo", Args: input.CargoTest}) != nil {
			return "", errors.New("必跑 Cargo 检查需要完整任务说明及从 test 开始的参数")
		}
		raw, _ := json.Marshal(input.CargoTest)
		cargoTest = string(raw)
	}
	if action == "create_task" && kind == "code" {
		if !projectBotCodeAvailable() {
			return "", errors.New("代码任务的隔离验证环境尚未就绪")
		}
	}
	tx, err := b.server.db.BeginTx(ctx, nil)
	if err != nil {
		return "", errBotConflict
	}
	defer tx.Rollback()
	a, err := loadProjectBotAssignment(ctx, tx, b.turn.Assignment.ProjectID, b.turn.Assignment.ID)
	canReportWhilePaused := action == "report" && a.State == "paused"
	if err != nil || b.turn.activeID(a) != b.turn.ID || (a.State != "open" && !canReportWhilePaused && !(chat && (a.State == "paused" || a.State == "stopped"))) {
		return "", errBotConflict
	}
	enabled, err := projectBotEnabled(ctx, tx, a.ProjectID)
	if err != nil || (!enabled && !canReportWhilePaused) {
		return "", errBotDisabled
	}
	if !chat && a.work && (action == "create_task" || action == "update_task" || action == "cancel_task") {
		return "", errors.New("用户已更新要求，等待下一轮协调")
	}
	if !chat && a.requirements != b.turn.Requirements && a.Code && action != "report" {
		return "", errors.New("本回合使用的要求已经更新，等待新的协调回合")
	}
	if !chat && b.turn.TaskID != "" {
		var revision int64
		var state string
		var dependenciesReady bool
		if err := tx.QueryRowContext(ctx, `select t.task_revision,t.state,`+projectBotDependenciesReady+` from project_bot_tasks t
where t.id=? and t.assignment_id=?`, b.turn.TaskID, a.ID).Scan(&revision, &state, &dependenciesReady); err != nil {
			return "", err
		}
		if revision != b.turn.TaskRevision || state == "pausing" || state == "cancelling" {
			return "", errors.New("该任务已收到新要求或停止请求，请结束当前回合")
		}
		if !dependenciesReady {
			return "", errProjectBotDependenciesPending
		}
	}
	if !chat && b.turn.TaskID == "" {
		pending, err := projectBotHasPendingInstructions(ctx, tx, a)
		if err != nil {
			return "", err
		}
		if pending {
			return "", errProjectBotPendingChat
		}
		if taskID != "" && a.chatCursor > b.turn.Assignment.chatCursor {
			switch action {
			case "update_task", "cancel_task", "block_task", "ask":
				changed, err := projectBotTaskChangedByChat(ctx, tx, a, taskID, "", "", b.turn.Assignment.chatCursor)
				if err != nil {
					return "", err
				}
				if changed {
					return "", errors.New("用户已在对话中调整这项任务，请保留新状态并结束本轮")
				}
			}
		}
	}
	var userText string
	var actionKeys []string
	if chat {
		if b.turn.TaskID != "" || input.MessageID <= max(a.chatCursor, b.turn.Assignment.chatCursor) || input.MessageID > b.turn.ChatThrough {
			return "", errors.New("动作须引用本回合收到的用户消息")
		}
		if err := tx.QueryRowContext(ctx, `select text from project_bot_events where id=? and assignment_id=? and kind='chat'`, input.MessageID, a.ID).Scan(&userText); err != nil {
			return "", errors.New("找不到动作所引用的用户消息")
		}
		if action == "update_task" {
			keys, previous, err := projectBotRemainingChatUpdate(ctx, tx, &input)
			if err != nil || len(keys) == 0 {
				return previous, err
			}
			actionKeys = keys
			body, dependencies = strings.TrimSpace(input.Text), input.Dependencies
			orderOnly = body == ""
		} else {
			actionKey := projectBotChatActionKey(action, input)
			var previous string
			err := tx.QueryRowContext(ctx, `select response from project_bot_chat_actions where message_id=? and action_key in (?,?) order by rowid limit 1`,
				input.MessageID, actionKey, projectBotLegacyChatActionKey(action, input)).Scan(&previous)
			if err == nil {
				return previous, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			actionKeys = []string{actionKey}
		}
	}
	var response string
	switch action {
	case "create_task":
		if kind == "" {
			kind = "research"
		}
		codeAllowed := a.Code && b.turn.AllowWork
		if chat && kind == "code" {
			codeAllowed = projectBotCodeAvailable()
		}
		if kind != "research" && (kind != "code" || !codeAllowed) {
			return "", errors.New("该委托未授权代码任务")
		}
		if kind == "code" {
			cargoTest, err = projectBotCargoRequirement(cargoTest, body)
			if err != nil {
				return "", err
			}
		}
		if cargoTest != "" && kind != "code" {
			return "", errors.New("Cargo 验证要求只能关联代码任务")
		}
		if !botTextOK(title, 100) {
			return "", errors.New("任务标题无效")
		}
		if !chat && a.chatCursor > b.turn.Assignment.chatCursor {
			changed, err := projectBotTaskChangedByChat(ctx, tx, a, "", title, kind, b.turn.Assignment.chatCursor)
			if err != nil {
				return "", err
			}
			if changed {
				return "", errors.New("用户已在对话中调整该任务，请保留新状态")
			}
		}
		var priorCargoTest string
		err = tx.QueryRowContext(ctx, `select id,cargo_test from project_bot_tasks t where assignment_id=? and title=? and instruction=? and kind=? and board_task_id=?
 and state<>'cancelled' and (not ? or state<>'done') and `+projectBotBoardBindingCurrent+` limit 1`, a.ID, title, body, kind, input.BoardTaskID, chat).Scan(&taskID, &priorCargoTest)
		if err == nil {
			if cargoTest != "" && cargoTest != priorCargoTest {
				return "", errors.New("已有相同任务，请更新原任务的 Cargo 验收要求")
			}
			return "已存在任务 " + taskID, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", errBotConflict
		}
		var count int
		if err := tx.QueryRowContext(ctx, `select count(*) from project_bot_tasks t where assignment_id=?
 and (not ? or state not in ('done','cancelled')) and `+projectBotBoardBindingCurrent, a.ID, chat).Scan(&count); err != nil {
			return "", errBotConflict
		}
		if count >= projectBotTaskLimit {
			return "", errors.New("待处理任务数量已达上限")
		}
		var boardStamp string
		if input.BoardTaskID != "" {
			if !chat {
				return "", errors.New("请在 Bot 对话中明确委托看板任务")
			}
			boardStamp, err = bindProjectBotBoardTask(ctx, tx, a, input.MessageID, input.BoardTaskID, userText)
			if err != nil {
				return "", err
			}
		}
		taskID = uuid.NewString()
		_, err = tx.ExecContext(ctx, `insert into project_bot_tasks(id,assignment_id,title,instruction,priority,kind,cargo_test,board_task_id,board_task_stamp) values(?,?,?,?,?,?,?,?,?)`, taskID, a.ID, title, body, priority, kind, cargoTest, input.BoardTaskID, boardStamp)
		if err == nil && chat {
			_, err = tx.ExecContext(ctx, `update project_bot_assignments set code_enabled=max(code_enabled,?),state=case when state='stopped' then 'open' else state end,turns=0 where id=?`, kind == "code", a.ID)
		}
		response = projectBotTaskCreated + taskID
	case "update_task":
		var result sql.Result
		var previousState, previousKind, previousInstruction, previousCargoTest string
		if err := tx.QueryRowContext(ctx, `select state,kind,instruction,cargo_test from project_bot_tasks where id=? and assignment_id=?`, taskID, a.ID).
			Scan(&previousState, &previousKind, &previousInstruction, &previousCargoTest); err != nil {
			return "", err
		}
		if !orderOnly && previousKind == "code" && cargoTest == "" {
			cargoTest, err = projectBotCargoRequirement(previousCargoTest, previousInstruction)
			if err != nil {
				return "", err
			}
			requested, err := projectBotCargoRequirement("", body)
			if err != nil {
				return "", err
			}
			if cargoTest != "" && requested != "" && cargoTest != requested {
				return "", errors.New("任务已经有必跑 Cargo 测试，变更验收命令时请明确提供 cargoTest")
			}
			if cargoTest == "" {
				cargoTest = requested
			}
		}
		changesRunningRequirements := orderOnly && dependencies != nil && (previousState == "running" || previousState == "reported")
		if orderOnly {
			result, err = tx.ExecContext(ctx, `update project_bot_tasks set priority=coalesce(?,priority),task_revision=task_revision+?
where id=? and assignment_id=? and state not in ('done','cancelled','cancelling')`, input.Priority, changesRunningRequirements, taskID, a.ID)
		} else if chat {
			result, err = tx.ExecContext(ctx, `update project_bot_tasks set instruction=?,priority=coalesce(?,priority),task_revision=task_revision+1,cargo_test=coalesce(nullif(?,''),cargo_test),
state=case when state in ('running','reported','pausing') then state
when state in ('paused_queued','paused_review','paused_waiting') then 'paused_queued' else 'queued' end,attempts=0
where id=? and assignment_id=? and state not in ('cancelled','cancelling') and (?='' or kind='code')`, body, input.Priority, cargoTest, taskID, a.ID, cargoTest)
		} else {
			// Keep the reusable draft and separate its old reviews from the new requirements.
			if _, err := tx.ExecContext(ctx, `update project_bot_candidates as c set generation=generation+1
where c.id=(select id from project_bot_candidates where assignment_id=? and task_id=? order by rowid desc limit 1)
and c.parent=? and c.requirements=?
and exists(select 1 from project_bot_tasks t where t.id=c.task_id and t.instruction<>?)`, a.ID, taskID, a.Result, a.requirements, body); err != nil {
				return "", err
			}
			result, err = tx.ExecContext(ctx, `update project_bot_tasks set task_revision=task_revision+(instruction<>?),instruction=?,priority=?,state='queued',cargo_test=coalesce(nullif(?,''),cargo_test)
where id=? and assignment_id=? and state in ('queued','blocked','done','review') and attempts<5`, body, body, priority, cargoTest, taskID, a.ID)
		}
		if err == nil {
			if n, e := result.RowsAffected(); n != 1 || e != nil {
				return "", errBotConflict
			}
		}
		if err == nil && chat && (!orderOnly || changesRunningRequirements) {
			_, err = tx.ExecContext(ctx, `update project_bot_candidates set requirements=-1 where assignment_id=? and task_id=?`, a.ID, taskID)
			if err == nil && !orderOnly {
				_, err = tx.ExecContext(ctx, `update project_bot_questions set closed=1 where assignment_id=? and task_id=? and closed=0`, a.ID, taskID)
			}
		}
		response = "已更新任务 " + taskID
		if err == nil && chat {
			message := "任务已更新。"
			if (!orderOnly || changesRunningRequirements) && (previousState == "running" || previousState == "reported" || previousState == "pausing") {
				message = "已保存任务的新要求，当前执行收口后应用。"
				response = message
			}
			err = appendProjectBotEvent(ctx, tx, a.ID, "status", message, taskID)
		}
	case "answer_question":
		taskID, err = recordProjectBotAnswer(ctx, tx, a.ID, input.QuestionID, userText)
		if err == nil {
			err = appendProjectBotEvent(ctx, tx, a.ID, "chat_answer", userText, taskID)
		}
		response = "回答已保存到对应任务，任务继续时会带上这条回答"
	case "control_work":
		response, err = projectBotChatControl(ctx, tx, a, taskID, input.Control, input.MessageID)
	case "share_results":
		response, err = shareProjectBotResults(ctx, tx, a)
	case "remember_preferences":
		response, err = rememberProjectBotPreferences(ctx, tx, a, body)
	case "remember_decision", "save_summary":
		if !chat {
			return "", errBotConflict
		}
		response, err = saveProjectBotMemory(ctx, tx, a.ID, action, input.MessageID, body)
	case "cancel_task":
		result, updateErr := tx.ExecContext(ctx, `update project_bot_tasks set state='cancelled' where assignment_id=? and id=? and state in ('queued','waiting','review','blocked')`, a.ID, taskID)
		if updateErr != nil {
			return "", updateErr
		}
		if n, e := result.RowsAffected(); e != nil || n != 1 {
			return "", errBotConflict
		}
		if _, err := tx.ExecContext(ctx, `update project_bot_questions set closed=1 where assignment_id=? and task_id=? and closed=0`, a.ID, taskID); err != nil {
			return "", err
		}
		err = appendProjectBotEvent(ctx, tx, a.ID, "status", redactAgentText(body), taskID)
		response = "已取消任务 " + taskID
	case "ask":
		if b.turn.TaskID != "" {
			taskID = b.turn.TaskID
		}
		var question string
		err = tx.QueryRowContext(ctx, `select id from project_bot_questions where assignment_id=? and task_id=? and closed=0 limit 1`, a.ID, taskID).Scan(&question)
		if err == nil {
			return "已有待回答问题 " + question, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", errBotConflict
		}
		question = uuid.NewString()
		_, err = tx.ExecContext(ctx, `insert into project_bot_questions(id,assignment_id,task_id,text) values(?,?,?,?)`, question, a.ID, taskID, body)
		if err == nil && taskID != "" {
			var result sql.Result
			// A Worker may still be exiting after its question has already been
			// answered. Only its next attempt may ask another question.
			result, err = tx.ExecContext(ctx, `update project_bot_tasks set state='waiting' where assignment_id=? and id=?
and (state='running' or (? and state in ('queued','review','blocked')))`, a.ID, taskID, b.turn.TaskID == "")
			if err == nil {
				if n, e := result.RowsAffected(); n != 1 || e != nil {
					return "", errBotConflict
				}
			}
		}
		response = "问题已保存，请结束本轮"
	case "save_progress":
		if chat || b.turn.TaskID == "" {
			return "", errBotConflict
		}
		var result sql.Result
		result, err = tx.ExecContext(ctx, `update project_bot_turns set worker_progress=? where id=?
and exists(select 1 from project_bot_tasks where id=? and assignment_id=? and state='running')`,
			redactAgentText(body), b.turn.ID, b.turn.TaskID, a.ID)
		if err == nil {
			if n, e := result.RowsAffected(); n != 1 || e != nil {
				return "", errBotConflict
			}
		}
		response = "进度已保存"
	case "report":
		taskID = b.turn.TaskID
		body = redactAgentText(body)
		var result sql.Result
		result, err = tx.ExecContext(ctx, `update project_bot_tasks set state='reported',report=? where assignment_id=? and id=? and state='running'`, body, a.ID, taskID)
		if err == nil {
			if n, e := result.RowsAffected(); n != 1 || e != nil {
				return "", errBotConflict
			}
		}
		response = "报告已保存"
	case "accept_task":
		response, err = acceptProjectBotCandidate(ctx, tx, a, taskID)
		if err != nil {
			return "", err
		}
	case "block_task":
		result, updateErr := tx.ExecContext(ctx, `update project_bot_tasks set state='blocked',report=? where assignment_id=? and id=? and state in ('queued','review','blocked')`, redactAgentText(body), a.ID, taskID)
		if updateErr != nil {
			return "", updateErr
		}
		if n, e := result.RowsAffected(); n != 1 || e != nil {
			return "", errBotConflict
		}
		err = appendProjectBotEvent(ctx, tx, a.ID, "status", redactAgentText(body), taskID)
		response = "已登记任务阻塞"
	default:
		return "", errBotConflict
	}
	if err == nil && (action == "ask" || action == "report") {
		kind := "report"
		if action == "ask" {
			kind = "question"
		}
		err = appendProjectBotEvent(ctx, tx, a.ID, kind, redactAgentText(body), taskID)
	}
	if err == nil && (action == "create_task" || action == "update_task") {
		if err := replaceProjectBotDependencies(ctx, tx, a.ID, taskID, dependencies); err != nil {
			return "", err
		}
	}
	if err == nil {
		for _, key := range actionKeys {
			if _, err := tx.ExecContext(ctx, `insert into project_bot_chat_actions(message_id,action_key,response) values(?,?,?)`, input.MessageID, key, response); err != nil {
				return "", err
			}
		}
	}
	if err == nil {
		err = touchProjectBot(ctx, tx, a.ID)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return "", errBotConflict
	}
	if chat && action == "control_work" && b.server.projectBot != nil && (input.Control == "stop" || (input.Control == "pause" && taskID != "")) {
		b.server.projectBot.cancelWork(a.ID, taskID)
	}
	b.server.broadcastStateEvent(stEvProjectBot, a.ProjectID)
	return response, nil
}

func botReadablePath(path string) bool {
	if !fs.ValidPath(path) || path == "." || strings.ContainsAny(path, "\\:\x00\r\n") {
		return false
	}
	for _, component := range strings.Split(strings.ToLower(path), "/") {
		if component == ".git" || component == ".ssh" || component == ".aws" || strings.HasPrefix(component, ".env") ||
			strings.HasPrefix(component, "id_rsa") || strings.HasPrefix(component, "id_ed25519") || strings.HasSuffix(component, ".key") ||
			strings.HasSuffix(component, ".pem") || strings.HasSuffix(component, ".pfx") || strings.HasSuffix(component, ".p12") {
			return false
		}
	}
	return true
}

func (b *projectBotBridge) listFiles(ctx context.Context, prefix string) (string, error) {
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix != "" && !botReadablePath(prefix) {
		return "", errors.New("目录超出可读范围")
	}
	var err error
	var overlay map[string]projectBotFile
	if b.turn.Assignment.Code {
		c, err := b.readCandidate(ctx, "")
		if err != nil {
			return "", err
		}
		overlay, err = projectBotOverlay(ctx, b.server.db, b.turn.Assignment.ID, c.Parent, c.ID)
		if err != nil {
			return "", err
		}
	}
	paths, err := b.baseline().list(ctx, prefix, overlay)
	if err != nil {
		return "", err
	}
	if len(paths) >= 250 {
		paths = append(paths, "（清单截断，可填写子目录继续查询）")
	}
	for _, file := range overlay {
		if !file.Deleted && (prefix == "" || file.Path == prefix || strings.HasPrefix(file.Path, prefix+"/")) {
			paths = append(paths, file.Path)
		}
	}
	return redactAgentText(truncateBotRunes(strings.Join(paths, "\n"), 18000)), nil
}

func (b *projectBotBridge) readCandidate(ctx context.Context, taskID string) (projectBotCandidate, error) {
	if b.turn.CodeTask {
		taskID = b.turn.TaskID
	}
	if taskID == "" {
		var candidate projectBotCandidate
		err := b.server.db.QueryRowContext(ctx, `select result_version from project_bot_assignments where id=? and `+b.turn.activeColumn()+`=?`, b.turn.Assignment.ID, b.turn.ID).Scan(&candidate.Parent)
		return candidate, err
	}
	if b.turn.TaskID != "" && taskID != b.turn.TaskID || b.turn.TaskID == "" && !b.turn.AllowWork {
		return projectBotCandidate{}, errBotConflict
	}
	return loadProjectBotCandidate(ctx, b.server.db, b.turn.Assignment.ID, taskID)
}

func (b *projectBotBridge) readFile(ctx context.Context, path string, start int, taskID string) (string, error) {
	if !botReadablePath(path) || start < 0 || start > 100000 {
		return "", errors.New("文件或行号超出可读范围")
	}
	var file projectBotFile
	var err error
	if b.turn.Assignment.Code {
		c, candidateErr := b.readCandidate(ctx, taskID)
		if candidateErr != nil {
			return "", candidateErr
		}
		file, err = b.codeFile(ctx, c, path, false)
	} else {
		file, err = b.baseline().file(ctx, path)
	}
	if err != nil {
		return "", err
	}
	if file.Deleted {
		return "路径不存在，SHA256=missing", nil
	}
	data := file.Data
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", errors.New("仅可读取 UTF-8 文本")
	}
	lines := strings.Split(string(data), "\n")
	if start == 0 {
		start = 1
	}
	if start > len(lines) {
		return "", errors.New("起始行超出文件长度")
	}
	var result strings.Builder
	if b.turn.Assignment.Code {
		fmt.Fprintf(&result, "SHA256=%s\n", file.hash())
	}
	if projectBotPartialFileView(string(data)) {
		result.WriteString("部分长行或敏感内容已缩短。可用 replace_file_text 修改可见片段。\n")
	}
	for i := start - 1; i < len(lines); i++ {
		fmt.Fprintf(&result, "%d %s\n", i+1, truncateBotRunes(lines[i], projectBotReadLineLimit))
		if result.Len() >= 18000 {
			if i+1 < len(lines) {
				result.WriteString("继续读取起始行 " + strconv.Itoa(i+2))
			}
			break
		}
	}
	if err := b.recordReadEvidence(ctx, path); err != nil {
		return "", err
	}
	return redactAgentText(result.String()), nil
}

func (b *projectBotBridge) recordReadEvidence(ctx context.Context, path string) error {
	a := b.turn.Assignment
	body := path + " @ " + b.revision
	_, err := b.server.db.ExecContext(ctx, `insert into project_bot_events(assignment_id,kind,text,task_id,at)
select id,'evidence',?,?,? from project_bot_assignments a
where a.id=? and a.`+b.turn.activeColumn()+`=? and a.state in ('open','paused','stopped')
and not exists(select 1 from project_bot_events e where e.assignment_id=a.id and e.kind='evidence' and e.text=? and e.task_id=?)`,
		body, b.turn.TaskID, time.Now().UTC(), a.ID, b.turn.ID, body, b.turn.TaskID)
	if err != nil {
		return errors.New("无法保存文件读取证据")
	}
	return nil
}

func projectBotGit(ctx context.Context, dir string, limit int, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--literal-pathspecs", "--no-optional-locks", "-c", "core.fsmonitor=false"}, args...)...)
	cmd.Dir, cmd.Env = dir, projectBotGitEnv()
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, errors.New("无法读取 Git 内容")
	}
	if err = cmd.Start(); err != nil {
		return nil, errors.New("无法启动本机 Git")
	}
	out, readErr := io.ReadAll(io.LimitReader(stdout, int64(limit)+1))
	if readErr != nil || len(out) > limit {
		cancel()
		_ = cmd.Wait()
		return nil, errors.New("Git 内容超出读取限制，请缩小范围")
	}
	if err := cmd.Wait(); err != nil {
		return nil, errors.New("无法读取项目固定提交的 Git 内容")
	}
	return out, nil
}
