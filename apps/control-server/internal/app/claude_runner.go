package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/kegehe/milevia/apps/control-server/internal/targetexec"
)

// AgentRunner is the boundary between the control service and an AI CLI.
// Other runtimes can implement the same contract without changing sessions or UI events.
type AgentRunner interface {
	Ready(context.Context) bool
	Run(context.Context, AgentRunRequest, AgentRunSink) error

	// Version returns the installed Claude Code version string (e.g. "2.1.216").
	// Returns an empty string when the CLI is not installed.
	Version(context.Context) string

	// CheckUpdate checks whether a newer version is available. It returns
	// updateAvailable, the latest version string, and any error from the check.
	CheckUpdate(context.Context) (updateAvailable bool, latestVersion string, err error)

	// Update runs the CLI update command. Returns the version before and after
	// the update. Callers must ensure no active Claude processes are running.
	Update(context.Context) (previousVersion, currentVersion string, err error)
}

// StreamingAgentRunner supports a long-lived CLI process that accepts many
// user turns through stdin. AgentRunner remains the compatibility boundary for
// alternate runners and the existing one-shot test runner.
type StreamingAgentRunner interface {
	AgentRunner
	StartSession(context.Context, AgentSessionRequest) (AgentSession, error)
}

// errNoActiveTurn 表示会话此刻没有正在执行的回合，调用方应改为开一个新回合。
// 它是"能不能插话"的唯一裁决依据：判定必须发生在 session 自己的锁内，否则
// "准入已提交、prompt 还没写进 stdin"的那段窗口会被误判成空闲。
var errNoActiveTurn = errors.New("agent session has no active turn")

// SteerableAgentSession 是"回合跑到一半还能接收用户追加消息"的可选能力。
//
// 语义（实测 Claude Code 2.1.x，--input-format stream-json）：
//   - 有活跃回合时，往 stdin 再写一帧 user，CLI 会在**下一次模型请求边界**
//     （通常是当前这批工具结果返回后）把它并入上下文，模型当回合就能看到；
//   - 它**不会**新开一个 CLI 回合，也不会产生第二个 result。
//
// 因此插话不建新 Run：Run 与 CLI 回合一一对应，多出来的只在 messages 里
// 挂一条 run_id=当前 run 的用户消息。新建 Run 会让两条 sink 抢同一个进程的
// 事件流（用量、时间线、停止语义全部失真）。
//
// 返回的 runID 是这条消息真正归属的 Run，调用方据此落库。
type SteerableAgentSession interface {
	InjectPrompt(prompt string) (runID string, err error)
}

// CodexCapableRunner is implemented by runners that can run Codex CLI in
// addition to Claude Code (notably SSH runners, where Codex runs remotely).
// The local WSL runner uses the standalone codexRunner instead.
type CodexCapableRunner interface {
	CodexReady(context.Context) bool
	CodexVersion(context.Context) string
	CodexCheckUpdate(context.Context) (updateAvailable bool, latestVersion string, err error)
	CodexUpdate(context.Context) (previousVersion, currentVersion string, err error)
}

// OpenCodeCapableRunner 由能运行 OpenCode 的跨端 runner 实现（WSL / SSH）。
// 本机 opencodeCLIRunner 直接实现 OpenCodeReady/OpenCodeVersion，因此也满足该接口。
type OpenCodeCapableRunner interface {
	OpenCodeReady(context.Context) bool
	OpenCodeVersion(context.Context) string
}

// autoUpdateSupportedRunner 是可选接口：报告该 runner 是否支持"应用内自动升级"。
// 未实现此接口的 runner 视为支持（默认 true）。跨端 runner（Windows→WSL 的
// wslAgentRunner、WSL→Windows 的 windowsAgentRunner）暂不支持应用内自动升级，
// 实现并返回 false，使 check-update 能如实区分"可自动更新"与"有新版本但需到目标
// 环境手动更新"——否则前端会把"无法自动升级"误渲染成"已是最新版本"。
type autoUpdateSupportedRunner interface {
	AutoUpdateSupported() bool
}

// codexAutoUpdateSupportedRunner 是 Codex 侧的对称可选接口（见 autoUpdateSupportedRunner）。
// CodexCapableRunner 的包装 codexRunnerAdapter 据此把内层 runner 的 Codex 自动升级能力
// 透出给 check-update 流程。
type codexAutoUpdateSupportedRunner interface {
	CodexAutoUpdateSupported() bool
}

type AgentSessionRequest struct {
	SessionID      string
	ProjectPath    string
	PermissionMode string
	Resume         bool
	ConversationID string
	ApprovalToken  string
	Profile        *AgentRuntimeProfile
	// Model 是本次会话实际要使用的模型（会话覆盖 > 档案模型 > 空串=CLI 默认），
	// 由控制服务在构造请求时解析完毕（runModel）。runner 只做"非空就拼参数"，
	// 一律不读 Profile.Model（见 AgentRunRequest.Model）。
	Model           string
	ReasoningEffort string
	// MCP 注入（本地/WSL 用 MCPConfigPath；SSH 用 MCPConfigJSON 在远端落盘）。
	MCPConfigPath string
	MCPConfigJSON string
	MCPKey        string
	StrictMCP     bool
	// MCPEnv 是配置文件里 ${MCP_SEC_*} 占位符对应的密钥环境变量（KEY=VAL），
	// 仅 Windows/WSL 使用；SSH 远端改为 JSON 内联明文，此字段为空。
	MCPEnv []string
	// MCPAutoApproveTools 是本次运行生效的自动放行模式，随 --settings 写进
	// permissions.allow 作为兜底（真正的放行判定在 hook handler 内，见 docs/34 §8.4）。
	MCPAutoApproveTools []string
	// MCPStartupTimeout 是注入的 MCP server 里最大的启动超时（0 = 没注入）。
	// runner 把它转成 CLI 的 MCP_TIMEOUT：一个连不上的远端 server 不该让整轮对话
	// 无限期等着 —— CLI 自己的默认值是 30 秒，且没有更小的兜底。
	MCPStartupTimeout time.Duration
}

type AgentSession interface {
	Send(AgentRunRequest, AgentRunSink) error
	Stop()
	// Done delivers one terminal process result. It need not close and must have
	// a single consumer; observing a turn result or calling Stop does not replace it.
	Done() <-chan error
}

// AgentTurnSink is implemented by the control server for a logical user turn
// within a persistent CLI session.
type AgentTurnSink interface {
	AgentRunSink
	TurnStarted()
	TurnFinished(error)
}

type AgentRunRequest struct {
	Attachments    []AgentAttachment
	SessionID      string
	ProjectPath    string
	Prompt         string
	PermissionMode string
	Resume         bool
	RunID          string
	RunToken       string
	// AgentID identifies which CLI this run targets. SSH/WSL runners consult it
	// to dispatch to the correct remote command; unknown IDs must not silently
	// fall back to Claude Code.
	AgentID string
	// Profile resolves baseUrl/managed-key injection for this run (and is the
	// fallback source of the model, already folded into Model below).
	Profile *AgentRuntimeProfile
	// Model 是本次运行实际要使用的模型（会话覆盖 > 档案模型 > 空串=CLI 默认），
	// 由控制服务在构造请求时解析完毕（runModel）。runner 只做"非空就拼参数"，
	// 一律不读 Profile.Model——模型只有一个来源，避免两处取值分叉。
	// 构造处必须显式传：忘了传不会报错，只会静默退化成 CLI 默认模型，
	// 所以 TestEveryRunRequestSetsModel 会扫描源码把这种遗漏变成测试失败。
	Model           string
	ReasoningEffort string
	// SkipSessionID 让一次性 Run 不带 --session-id/--resume。会话无关的只读分析
	//（投递式扫描）需要它：规划模式的 Claude 在带 --session-id 的一次性 -p 调用下
	// 会进入"待命"而非执行，导致扫描收到 "I'll wait for your request"。
	SkipSessionID bool
	// ReadOnlyExecution 让一次性 Run 走"只读执行"而非 `--permission-mode plan`：
	// 使用 --permission-mode default + --allowedTools 放行只读工具（Read/Glob/Grep）。
	// 这样 agent 能真正执行（读、搜索、结论）。同时用 --settings permissions.deny
	// 硬拒可写/可执行工具（见 insightReadOnlyDenyTools）——实测 --allowedTools 在本
	// 版本不会移除非白名单工具，模型仍能调 PowerShell 跑 git diff/写文件，deny 清单
	// 才是真正把只读落地的机制：只读工具无需审批不会挂起，可写工具不在工具集里。
	ReadOnlyTools []string
	// PromptViaStdin 让一次性 Run 把 prompt 写入 stdin（而非作为最后 argv 参数）。
	// claude 在同时使用 --allowedTools 时要求 --print 的输入必须经 stdin 提供，
	// 传 argv 会报 "Input must be provided ... as a prompt argument" 而退出码 1。
	PromptViaStdin bool
	// OutputSchema constrains one-shot machine-consumed responses when the CLI
	// supports JSON Schema output. Ordinary conversations leave it empty.
	OutputSchema json.RawMessage
	// PromptOptimization disables tool and hook access for the draft rewrite.
	PromptOptimization bool
	// MCP 注入（本地/WSL 用 MCPConfigPath；SSH 用 MCPConfigJSON 在远端落盘）。
	// StrictMCP 为真时附加 --strict-mcp-config，只加载此处显式传入的 server。
	MCPConfigPath string
	MCPConfigJSON string
	MCPKey        string
	StrictMCP     bool
	// MCPEnv 是配置文件里 ${MCP_SEC_*} 占位符对应的密钥环境变量（KEY=VAL），
	// 仅 Windows/WSL 使用；SSH 远端改为 JSON 内联明文，此字段为空。
	MCPEnv []string
	// CodexMCPArgs 是 Codex 的 MCP 注入参数（`-c mcp_servers.<name>...` 成对出现）。
	// Codex 没有 --mcp-config，只能经 -c 点号路径注入；密钥走 env_vars（只写变量名，
	// 真值由 MCPEnv 随进程环境提供），因此 argv 中不出现明文。
	CodexMCPArgs []string
	// MCPAutoApproveTools 是本次运行生效的自动放行模式，随 --settings 写进
	// permissions.allow 作为兜底（真正的放行判定在 hook handler 内，见 docs/34 §8.4）。
	MCPAutoApproveTools []string
	// OpenCodeConfig 是 OpenCode 的 {"mcp":{...}} 内联配置，由 runner 写入
	// OPENCODE_CONFIG_CONTENT。其他工具为空。
	OpenCodeConfig string
}

type AgentRunSink interface {
	Event(eventType string, payload json.RawMessage)
	AssistantText(content, parentToolUseID string)
	SessionIdentified(sessionID string)
	SessionInitialized()
}

type claudeCLIRunner struct {
	config Config
	// paths 是可注入的路径解析器；nil 时回落到 config.ClaudePath（测试里常用）。
	paths *agentPathResolver
	// approvalHookOverride 允许跨端 runner（如 wslAgentRunner）注入自定义审批 hook
	// 命令字符串。nil 时走默认（本机 NativeApprovalHook / sh 逻辑）。
	approvalHookOverride func() string
}

func (r *claudeCLIRunner) claudeCLIConfig(context.Context) CLIConfigSnapshot {
	return localClaudeCLIConfig()
}

type claudeCLISession struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	// stdinMu 只保护 stdin 的整帧写入。首轮 prompt 与插话共用同一根管道：单帧
	// 超过管道缓冲时 Write 会被拆成多次，若两条路径并发写，JSONL 会交错成坏行。
	// 它不能与 session.mu 合并（插话写入时刻意不持 session.mu，见 InjectPrompt）。
	stdinMu                sync.Mutex
	mu                     sync.Mutex
	current                *claudeSessionTurn
	finishingTurn          bool // TurnFinished may still be saving the previous workspace snapshot.
	queued                 []*claudeSessionTurn
	pending                []claudeSessionEvent
	initSeen               bool
	stopped                bool
	done                   chan error
	processDone            chan struct{}
	turnIdleTimeout        time.Duration
	initialResponseTimeout time.Duration
	toolResultTimeout      time.Duration

	// lastTurnSink 是最近一个回合的 sink。回合收尾之后 CLI 仍会继续产出——
	// 后台任务（run_in_background 的 Bash / 后台子代理）正是在主回合 result
	// 之后才回报完成通知。这些事件属于**同一个 run**，必须继续沿它的 sink
	// 落库并广播，而不是被扣进 pending 等下一次发言（那会让消息延迟到用户
	// 下次说话时才成批涌出，进程退出时更是直接丢失）。
	lastTurnSink AgentRunSink

	// backgroundTasks 按 task_id 保存活动状态与执行版本，终态记录用于拒绝迟到更新。
	// Claude Code 在 run_in_background 下会先给出主回合的 result、后台任务随后
	// 才回报，所以收到 result 时不能立刻宣告回合结束（见 finishTurnOrWaitForBackground）。
	backgroundTasks claudeBackgroundTaskMap
	// pendingResult 暂存"result 已经到了、但还在等后台任务回报"的回合结果。
	pendingResult *claudePendingResult
	// backgroundGeneration 让过期的等待定时器失效（每次重新武装都自增）。
	backgroundGeneration uint64
	// backgroundTimer 是等待后台任务的兜底定时器，见 armBackgroundWaitTimer。
	backgroundTimer *time.Timer

	// pendingSteerEcho 记录"已经写进 stdin、还等着 CLI 回显"的插话文本。
	//
	// --replay-user-messages 会把每一帧 user 原样回显到 stdout。首轮 prompt 的
	// 回显无妨（它本来就在事件流里），但插话的那条在平台侧已经作为一条用户消息
	// 落库并广播了，再存成一条 user 事件就是纯噪声 —— 两处渲染、一次排障时还得
	// 先分辨谁是本体。所以按文本 FIFO 匹配后丢弃回显。
	pendingSteerEcho []string
}

// maxPendingSteerEcho 是回显队列的上限。正常情况下每条插话都会在下一个事件边界
// 被回显、随即出队；上限只用来兜住"CLI 换了行为不再回显"时的内存增长。
const maxPendingSteerEcho = 16

// claudePendingResult 是"主回合已给出 result、但仍有后台任务在跑"时暂存的回合结果。
type claudePendingResult struct {
	err error
}

type claudeSessionTurn struct {
	request        AgentRunRequest
	sink           AgentRunSink
	idleTimer      *time.Timer
	idleGeneration uint64
	waitPhase      claudeTurnWaitPhase
	lastEvent      string
	lastToolName   string
}

type claudeSessionEvent struct {
	typ     string
	payload json.RawMessage
}

type claudeTurnWaitPhase string

const (
	claudeTurnWaitingInitialResponse claudeTurnWaitPhase = "initial_response"
	claudeTurnWaitingForToolResult   claudeTurnWaitPhase = "tool_execution"
	claudeTurnWaitingAfterToolResult claudeTurnWaitPhase = "after_tool_result"
	claudeTurnWaitingForActivity     claudeTurnWaitPhase = "stream_activity"
)

var errClaudeTurnIdleTimeout = errors.New("Claude 流式会话长时间无输出，已自动停止，请重试")

type claudeTurnStallError struct {
	phase     claudeTurnWaitPhase
	lastEvent string
	toolName  string
	timeout   time.Duration
}

type claudeQueuedTurnCancelledError struct {
	cause *claudeTurnStallError
}

func (err *claudeQueuedTurnCancelledError) Error() string {
	return "Claude 会话因前一条消息超时而停止，当前排队消息尚未执行，请重试。"
}

func (err *claudeQueuedTurnCancelledError) Unwrap() error { return err.cause }

func (err *claudeQueuedTurnCancelledError) ErrorDetails() map[string]string {
	details := map[string]string{
		"stallPhase": "queued",
		"lastEvent":  "not_started",
		"toolName":   "",
		"timeout":    "",
	}
	if err.cause != nil {
		details["previousStallPhase"] = string(err.cause.phase)
		details["previousLastEvent"] = err.cause.lastEvent
		details["previousToolName"] = err.cause.toolName
	}
	return details
}

func (err *claudeTurnStallError) Error() string {
	switch err.phase {
	case claudeTurnWaitingInitialResponse:
		return fmt.Sprintf("Claude 在 %s 内未返回模型响应，已自动停止，请重试。", err.timeout)
	case claudeTurnWaitingAfterToolResult:
		if err.toolName != "" {
			return fmt.Sprintf("Claude 在工具 %s 返回结果后 %s 未继续响应，可能是上游模型流挂起，已自动停止，请重试。", err.toolName, err.timeout)
		}
		return fmt.Sprintf("Claude 在工具结果返回后 %s 未继续响应，可能是上游模型流挂起，已自动停止，请重试。", err.timeout)
	case claudeTurnWaitingForToolResult:
		if err.toolName != "" {
			return fmt.Sprintf("Claude 工具 %s 执行超过 %s 未返回结果，已自动停止，请重试。", err.toolName, err.timeout)
		}
	}
	return fmt.Sprintf("Claude 流式会话连续 %s 无进展，已自动停止，请重试。", err.timeout)
}

func (err *claudeTurnStallError) Unwrap() error { return errClaudeTurnIdleTimeout }

func (err *claudeTurnStallError) ErrorDetails() map[string]string {
	return map[string]string{
		"stallPhase": string(err.phase),
		"lastEvent":  err.lastEvent,
		"toolName":   err.toolName,
		"timeout":    err.timeout.String(),
	}
}

func newClaudeCLIRunner(config Config, paths *agentPathResolver) AgentRunner {
	return &claudeCLIRunner{config: config, paths: paths}
}

// claudeBinary 是取 claude 可执行文件的唯一入口。
//
// 原先这里写的是 r.config.ClaudePath —— 一个启动时定死的值。平台把工具装到
// 托管目录之后，那样写就永远找不到它，于是会表现成"装好了但界面还说没装"。
func (r *claudeCLIRunner) claudeBinary() string {
	if r.paths != nil {
		if path := r.paths.Path("claude-code"); path != "" {
			return path
		}
	}
	return r.config.ClaudePath
}

func (r *claudeCLIRunner) claudeExecutionBinary() string {
	binary := r.claudeBinary()
	if runtime.GOOS == "windows" {
		// cmd.exe cannot reliably forward quoted JSON options to the npm shim.
		if resolved, err := exec.LookPath(binary); err == nil {
			if native, err := supervisionNativeClaudeBinary(resolved); err == nil {
				return native
			}
		}
	}
	return binary
}

func (r *claudeCLIRunner) Ready(parent context.Context) bool {
	if _, err := exec.LookPath(r.claudeBinary()); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.claudeBinary(), "auth", "status")
	_, err := runProbeCommand(ctx, cmd)
	return err == nil
}

func (r *claudeCLIRunner) Version(parent context.Context) string {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.claudeBinary(), "--version")
	out, err := runProbeCommand(ctx, cmd)
	if err != nil {
		return ""
	}
	// Output is "2.1.216 (Claude Code)" — extract the version number.
	return agentVersionFromOutput(string(out))
}

func (r *claudeCLIRunner) CheckUpdate(parent context.Context) (bool, string, error) {
	local := r.Version(parent)
	if local == "" {
		return false, "", errors.New("Claude Code is not installed")
	}
	latest, err := latestAgentVersion(parent, "claude-code")
	if err != nil {
		return false, "", err
	}
	// 用 semver 比较，而不是原先的 `latest != local` 字符串不等：那个写法在装了
	// 比 registry 更新的预发布版时，会把**降级**报成"有更新可用"（见 semver.go）。
	available, err := updateAvailableFrom(local, latest)
	if err != nil {
		return false, latest, err
	}
	return available, latest, nil
}

// npmVersionQueryTimeout 是一次「问 npm registry 最新版本是多少」的时间上限。
//
// ⚠️ 它曾经是 10 秒，而**同一台机器上量到过的尾巴比它长**：docs/42 §25 的本机实测里，
// `npm view` 常态 2.4~3.1s，而那一批三条里有一条花了 **14.6s 并且失败了**
// （node 冷启动本身只 0.4s，瓶颈在到 registry 的网络）。10 秒落在分布的尾巴里，
// 于是"平时都对、网络一慢就读不到"；又因为下面注释里那条"被杀与报错长得一模一样"，
// 现场只会留下一句 `exit status 1`，谁也看不出是上限的问题（2026-10-16 用户报"都读不到"）。
//
// 25 秒的来历：高过已知最慢那一条，又明显低于客户端给这个端点的预算
// （`api.ts` 的 probeTimeoutMs = 60 秒；每个工具各跑一条、并发发出去，等的是最慢那条，
// 不是它们之和）。再往上加没有意义 —— 真要 25 秒还回不来，用户在管理页该看到的是
// "读不到"，而不是一个继续转圈的页面。
const npmVersionQueryTimeout = 25 * time.Second

// latestNpmPackageVersion 查询 npm registry 上指定包的最新版本号。
// 跨端 runner（wsl/windows 对侧）的更新检查复用本查询：npm registry 的版本号跨平台
// 唯一，与"目标环境用哪一端 npm"无关，因此在本机（control-server 所在侧）执行即可，
// 无需再跨界拉起一次 npm。查询失败或返回空串时如实返回错误。
//
// ⚠️ 失败时**必须**说得出原因。这里原先用的是 `cmd.Output()` 加一句
// `query latest %s version: %w`，两件事一起把原因埋掉了：
//
//   - `Output()` 只收 stdout，**npm 的失败原因全在 stderr 上**（`npm error code
//     EAI_AGAIN`、`npm error 404 Not Found - GET https://…`）。于是不管 registry
//     不可达、包名 404 还是代理挡了，界面上都是同一句 `exit status 1`；
//   - 更要命的是**超时也长成这个样**：Windows 上被 TerminateProcess 杀掉的进程退出码
//     就是 1，Go 报的同样是 `exit status 1`（实测：ctx 到点时 Run() 返回的正是它，
//     `ctx.Err()` 才是 DeadlineExceeded）。"网络慢，一会儿再试"与"这台机器根本问不到
//     registry"的下一步完全不同，混成一句话就永远查不出所以然。
func latestNpmPackageVersion(parent context.Context, packageName string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, npmVersionQueryTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "npm", "view", packageName, "version")
	configureProcessGroup(cmd)
	// ⚠️ 上限要能真的框住这次调用，就得连**孙进程**一起杀。
	//
	// Windows 上 `npm` 是 npm.cmd：Go 手里那个进程是 cmd.exe，真正干活的 node.exe 是它
	// 的子进程。CommandContext 的默认取消只 TerminateProcess 直接子进程 —— node 照旧活着，
	// 而且**握着 stdout/stderr 管道不放**，于是 cmd.Output() 要等它自己退出才返回：
	// 上限到点了、调用却还挂着。实测过的形态正是这个：上限 10 秒，而 docs/42 §25 记录的那
	// 一次花了 **14.6s 才失败**（> 上限），退出码按 Windows 的规矩是 1，看起来与"npm 报错"
	// 一模一样。
	//
	// 这里改用项目现成的按平台终止助手（Windows：TerminateProcess + 后台回收后代；
	// Unix：给整个进程组 SIGKILL，见 configureProcessGroup 设的 Setpgid）——
	// 第一次调用就是既有的 terminateProcessGroup，不新造一套。
	cmd.Cancel = func() error {
		forceTerminateProcessGroup(cmd)
		return nil
	}
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	out, err := cmd.Output()
	if err != nil {
		return "", npmVersionQueryError(ctx.Err(), err, errOut.String())
	}
	latest := strings.TrimSpace(string(out))
	if latest == "" {
		return "", errors.New("查询最新版本失败：npm 没有返回版本号")
	}
	return latest, nil
}

// npmVersionQueryError 把「这次查询没成」归一成一句用户看得懂的原因。
//
// 单独一个纯函数是为了能被测：三种情形里最难碰到的那条（超时）要等一次真超时才复现，
// 而它恰恰是最容易被误报成"npm 报错了"的那条（见 latestNpmPackageVersion 的注释）。
//
// 措辞里带"失败"两字是**有意的**：`localizedErrorText` 会给纯英文的错误套上一层
// "任务执行失败，请查看任务日志后重试。" —— 这个动作没有任务、也没有任务日志可看，
// 那句话指不到任何东西（2026-10-16 用户报的正是它）。带上中文失败标签，它就会原样直通。
func npmVersionQueryError(ctxErr, runErr error, stderr string) error {
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return fmt.Errorf("查询最新版本失败：npm 超时未返回（超过 %s）", npmVersionQueryTimeout)
	}
	if detail := npmFailureDetail(stderr); detail != "" {
		// 有 npm 自己那句原因时**不再带退出码**：`exit status 1` 对用户没有信息量，
		// 而它正是这段文案原先唯一的内容（见 docs/42 §33）。
		return fmt.Errorf("查询最新版本失败：%s", detail)
	}
	// 认不出 npm 的格式（node 崩了、stderr 是别的东西写的）就退回通用尾部摘录：
	// 宁可给一段脱敏过的尾巴，也不要因为"看着不像 npm 写的"把原因弄丢。
	return fmt.Errorf("查询最新版本失败：%w%s", runErr, updateOutputDetail(stderr))
}

// npmFailureDetail 把 npm 的 stderr 压成**一句**原因。
//
// npm 在 stderr 上会把同一件事抄好几遍 —— 实测一次 404 有 400 多字：`code E404`、
// `404 Not Found - GET https://…`、一行裸 `404`、正文、"还能从 tarball 装"两行，
// 最后再附一段日志路径。真正有用的只有最前面两条（错误码 + 正文）。而这段文字的两个
// 去处都不适合长文：管理页详情抽屉里的一行、会话页那处 200px 就截断的 inline 提示。
//
// 只取前两条 `npm error …` / `npm ERR! …` 行；"本次运行的完整日志在…"那句也带上这个
// 前缀，但它是路径不是原因，按前缀内容滤掉。
func npmFailureDetail(stderr string) string {
	var lines []string
	for _, raw := range strings.Split(redactAgentOutputText(stripAnsi(stderr)), "\n") {
		line := strings.TrimSpace(raw)
		// 只要 npm **自己标出来**的错误行。其余一概不算"原因"：`npm notice`（"有新版本
		// 可装"那类旁白）、进度行、以及别的程序写进 stderr 的东西 —— 把它们当成原因，
		// 用户就会去查一个并不存在的问题。
		switch {
		case strings.HasPrefix(line, "npm error "):
			line = strings.TrimSpace(strings.TrimPrefix(line, "npm error "))
		case strings.HasPrefix(line, "npm ERR! "):
			line = strings.TrimSpace(strings.TrimPrefix(line, "npm ERR! "))
		default:
			continue
		}
		// "本次运行的完整日志在…"也带 `npm error` 前缀，但它是路径不是原因。
		if line == "" || strings.HasPrefix(line, "A complete log of this run") {
			continue
		}
		lines = append(lines, line)
		if len(lines) == maxNpmFailureLines {
			break
		}
	}
	joined := strings.Join(lines, "；")
	// 截断要看得出来（truncateRunes 自己不加省略号，它只负责不切坏多字节字符）。
	if capped := truncateRunes(joined, maxNpmFailureRunes); capped != joined {
		return capped + "…"
	}
	return joined
}

const (
	// 只留前两条 npm 的错误行（错误码 + 正文）。
	maxNpmFailureLines = 2
	// 再给一个字符数上限：正文里常常嵌着一整条 registry URL，不能由它决定这段文字多长。
	maxNpmFailureRunes = 160
)

func (r *claudeCLIRunner) Update(parent context.Context) (string, string, error) {
	previous := r.Version(parent)
	if previous == "" {
		return "", "", errors.New("Claude Code is not installed")
	}
	recovery, recoveryErr := prepareNpmCLIRecovery(parent, r.claudeBinary(), claudeNpmCLIInstall)
	ctx, cancel := context.WithTimeout(parent, r.config.agentUpdateTimeout())
	defer cancel()
	cmd := exec.CommandContext(ctx, r.claudeBinary(), "update")
	configureProcessGroup(cmd)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return r.finishFailedUpdate(previous, fmt.Errorf("update Claude Code 失败：%w%s", err, updateOutputDetail(out.String())), recovery, recoveryErr)
	}
	current := r.Version(context.Background())
	if current == "" {
		return r.finishFailedUpdate(previous, errors.New("update Claude Code 失败：更新后 Claude Code 未通过健康检查"), recovery, recoveryErr)
	}
	return previous, current, nil
}

// finishFailedUpdate recovers only a local npm installation verified before
// the update. npm can leave its previous package beside the incomplete
// replacement when an update is interrupted after moving the command shim.
func (r *claudeCLIRunner) finishFailedUpdate(previous string, updateErr error, recovery npmCLIRecovery, recoveryErr error) (string, string, error) {
	if r.Version(context.Background()) != "" {
		return previous, "", updateErr
	}
	if recoveryErr != nil {
		return previous, "", fmt.Errorf("%w；自动回滚不可用：%v", updateErr, recoveryErr)
	}
	recovered, err := rollbackInterruptedNpmInstall(recovery.prefix, previous, recovery.install)
	if err != nil {
		return previous, "", fmt.Errorf("%w；自动回滚失败：%v", updateErr, err)
	}
	if current := r.Version(context.Background()); current != recovered {
		return previous, "", fmt.Errorf("%w；自动回滚失败：rollback health check failed (version %q)", updateErr, current)
	}
	return previous, recovered, fmt.Errorf("%w；已自动回滚到 Claude Code %s", updateErr, recovered)
}

func claudePackageVersion(packageDir string) (string, error) {
	return npmPackageVersion(packageDir)
}

var claudeNpmCLIInstall = npmCLIInstall{
	scope: "@anthropic-ai", packageName: "claude-code", commandName: "claude", binPath: "bin/claude.exe",
}

func rollbackInterruptedNpmClaudeInstall(prefix, previous string) (string, error) {
	return rollbackInterruptedNpmInstall(prefix, previous, claudeNpmCLIInstall)
}

func ensureNpmClaudeCommand(prefix string) error {
	return ensureNpmCLICommand(prefix, claudeNpmCLIInstall)
}

// tailUpdateOutput strips control sequences from a failing CLI update and
// returns the last few lines of meaningful output, so the error shown to the
// user carries the actual reason (network error, permission problem, registry
// outage, ...) instead of a bare "exit status N" — or raw escape codes from
// the CLI's colored/progress output. The tail is bounded in both lines and
// bytes to keep the message compact and single-line-safe.
func tailUpdateOutput(out string) string {
	clean := redactAgentOutputText(stripAnsi(strings.TrimSpace(out)))
	if len(clean) > maxUpdateOutputDetailBytes {
		clean = clean[len(clean)-maxUpdateOutputDetailBytes:] // 保留末尾若干字节（含关键报错）
	}
	return strings.Join(tailUpdateLines(clean), " ")
}

// maxUpdateOutputDetailBytes bounds the update-failure detail surfaced to the
// user so a pathological single-line output (e.g. MBs on one line) cannot blow
// up the error message beyond the 8-line tail limit.
const maxUpdateOutputDetailBytes = 4 * 1024

// tailUpdateLines 返回给定文本的尾部最多 max 行（不足或为空时原样返回）。
func tailUpdateLines(clean string) []string {
	lines := strings.Split(clean, "\n")
	const max = 8
	start := 0
	if len(lines) > max {
		start = len(lines) - max
	}
	return lines[start:]
}

// updateOutputDetail wraps a failing CLI update's cleaned tail in "（…）" so the
// reason reads naturally, and returns "" when there is nothing to show (e.g. a
// context timeout produced no output) instead of a dangling "（）".
func updateOutputDetail(out string) string {
	tail := tailUpdateOutput(out)
	if tail == "" {
		return ""
	}
	return "（" + tail + "）"
}

// stripAnsi removes ANSI escape sequences and bare carriage returns so they
// never appear in user-facing error text. CSI sequences like the color codes
// of a CLI (e.g. "\x1b[32m") as well as the OSC form ("\x1b]…" terminated by
// BEL or ST "\x1b\\") are covered.
func stripAnsi(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\x1b' {
			// Skip the full escape sequence.
			i++
			switch {
			case i < len(s) && s[i] == '[': // CSI: \x1b[<params><final>
				i++
				for i < len(s) && !(s[i] >= '@' && s[i] <= '~') {
					i++
				}
			case i < len(s) && s[i] == ']': // OSC: \x1b]…term by BEL or ST
				for i < len(s) && s[i] != '\a' && s[i] != '\x1b' {
					i++
				}
				// i 停在 BEL 或 ST 的引导 \x1b 上；若为 ST（后跟反斜杠），
				// 一并跳过收尾的 "\"，避免反斜杠残留进用户可见文本。
				if i < len(s) && s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
					i++
				}
			}
			continue
		}
		if s[i] == '\r' {
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func (r *claudeCLIRunner) Run(ctx context.Context, request AgentRunRequest, sink AgentRunSink) error {
	args, err := r.args(request)
	if err != nil {
		return err
	}
	environment, profileArgs, closeProfile, err := r.profileLaunch(ctx, request.Profile, append([]string{
		"AUTO_CONTROL_URL=" + r.config.ControlURL,
		"AUTO_APPROVAL_RUN_ID=" + request.RunID,
		"AUTO_APPROVAL_TOKEN=" + request.RunToken,
	}, append([]string{r.mcpToolTimeoutEnv()}, request.MCPEnv...)...))
	if err != nil {
		return err
	}
	defer closeProfile()
	// 插入 profile 注入的 CLI 参数。prompt 作为 argv 末尾时（非 PromptViaStdin），
	// profileArgs 需插到 prompt 之前；prompt 走 stdin 时则直接追加到末尾。
	if request.PromptViaStdin {
		args = append(args, profileArgs...)
	} else {
		args = append(args[:len(args)-1], append(profileArgs, args[len(args)-1])...)
	}
	cmd := exec.Command(r.claudeExecutionBinary(), args...)
	cmd.Dir = request.ProjectPath
	cmd.Env = environment
	configureProcessGroup(cmd)
	var stdin io.WriteCloser
	if request.PromptViaStdin {
		pipe, err := cmd.StdinPipe()
		if err != nil {
			return fmt.Errorf("open Claude stdin: %w", err)
		}
		stdin = pipe
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open Claude stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("open Claude stderr: %w", err)
	}
	if err := startOrdinaryCLICommand(ctx, cmd, r.config); err != nil {
		return fmt.Errorf("start Claude: %w", err)
	}
	// 进程树放进 Job Object：CLI 留下的后裔不再变成谁都杀不到的孤儿（见 containAgentProcess）。
	releaseTree := containAgentProcess(cmd)
	defer releaseTree()

	var stderrTail = &stderrCapture{}
	// sink 先包一层：把 CLI 在 result 事件里自报的失败原因记下来，失败时用于拼错误
	// （见 claudeResultErrorDetail）。事件本身照常转发，调用方无感。
	recorded := &claudeResultErrorSink{AgentRunSink: sink}
	// 再把终结事件（result）转成收尾信号：此前这条路径只监听 ctx，CLI 退出后如果还有
	// 后裔握着输出管道，就没有任何东西能让 wg.Wait 收敛 —— 运行会一直停在 running
	// （与 Codex 那条真机故障同源）。收尾的上界见 watchAgentProcess。
	signal := newTerminalSignalSink(recorded, "result")
	done := make(chan struct{})
	defer close(done)
	go watchAgentProcess(ctx, cmd, signal.done, done, stdout, stderr)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		r.readOutput(stdout, signal)
	}()
	go func() {
		defer wg.Done()
		r.readStderrCapture(stderr, signal, stderrTail)
	}()
	// PromptViaStdin：后台 goroutine 写 prompt 再关 stdin。绝不能在此主流程同步写——
	// 大 prompt 超出 OS 管道缓冲时会阻塞，而此时 reader 才刚启动，claude 提前大量输出
	// stdout/stderr 装满其管道后也会阻塞读 stdin，形成互相等待的死锁。goroutine 化后，
	// 写 stdin 与读 stdout 并行推进，claude 边读边写不会互相卡死。
	if stdin != nil {
		go func() {
			_, _ = io.WriteString(stdin, request.Prompt)
			_ = stdin.Close()
		}()
	}
	wg.Wait()
	if err := waitOrdinaryCLICommand(cmd); err != nil {
		// 成功的终结 result 已经完整到达：用户可见的结果就在里面，进程之后再以非零码
		// 退出（收尾看护在自然退出窗口后回收进程树、CLI 自身清理失败、stderr 只剩告警）
		// 不该把这次运行判成失败——与 Codex「turn.completed 即结果」同口径（见
		// codex_runner.go）。必须放在失败详情之前：成功收尾时 stderr 仍可能有告警行，
		// 先拼 stderr 详情会把这次运行又拉回失败。被取消的运行、夹带工作区治理类失败的
		// 运行不在此列（见 claudeGovernanceFailure）。
		// 注意：CLI 自报失败时 success 已被清掉，失败分支不会走到这里。
		if claudeRunExitSucceeded(recorded, ctx, err) {
			return nil
		}
		// 失败原因的选择规则见 claudeRunFailureDetail：CLI 自报的可读原因优先，
		// 其次是 stderr，最后才是 CLI 只给出枚举时的机器可读值。
		if detail := claudeRunFailureDetail(recorded.failureResult(), stderrTail.tail()); detail != "" {
			return fmt.Errorf(claudeExitPrefix+"%w %s", err, detail)
		}
		return fmt.Errorf(claudeExitPrefix+"%w", err)
	}
	return nil
}

// mcpTimeoutEnv 把注入的 MCP 启动超时转成 CLI 认的环境变量（毫秒）。
//
// 下限 5 秒：再低会把冷启动的 stdio server（npx 首次拉包）误杀，用户静默少掉一组
// 工具，比慢更糟。上限 30 秒与 CLI 自己的默认值对齐 —— 这条只是把"无限等待"压成
// "有界等待"，不是把健康 server 的正常握手时间砍掉。
func mcpTimeoutEnv(timeout time.Duration) []string {
	if timeout <= 0 {
		return nil
	}
	ms := int(timeout / time.Millisecond)
	if ms < 5000 {
		ms = 5000
	}
	if ms > 30000 {
		ms = 30000
	}
	return []string{fmt.Sprintf("MCP_TIMEOUT=%d", ms)}
}

// mcpToolTimeoutEnv 把 CLI 的 MCP 工具调用上限抬到「提问等待预算 + 60 秒」。
//
// 为什么要显式给：CLI 的默认上限未知，而且二进制里还会做一次 min/max 夹取；提问是
// 一次会挂几分钟的工具调用，默认值一旦小于预算，模型看到的是「工具失败」而不是
// 「用户没回答」（docs/51 §4.5）。
func (r *claudeCLIRunner) mcpToolTimeoutEnv() string {
	budget := r.config.UserAskTimeout
	if budget <= 0 {
		budget = defaultUserAskTimeout
	}
	return fmt.Sprintf("MCP_TOOL_TIMEOUT=%d", int((budget+time.Minute)/time.Millisecond))
}
func (r *claudeCLIRunner) StartSession(ctx context.Context, request AgentSessionRequest) (AgentSession, error) {
	args, err := r.sessionArgs(request)
	if err != nil {
		return nil, err
	}
	launchEnv := append([]string{
		"AUTO_CONTROL_URL=" + r.config.ControlURL,
		"AUTO_APPROVAL_CONVERSATION_ID=" + request.ConversationID,
		"AUTO_APPROVAL_TOKEN=" + request.ApprovalToken,
	}, append([]string{r.mcpToolTimeoutEnv()}, request.MCPEnv...)...)
	launchEnv = append(launchEnv, mcpTimeoutEnv(request.MCPStartupTimeout)...)
	environment, profileArgs, closeProfile, err := r.profileLaunch(ctx, request.Profile, launchEnv)
	if err != nil {
		return nil, err
	}
	args = append(args, profileArgs...)
	cmd := exec.Command(r.claudeExecutionBinary(), args...)
	cmd.Dir = request.ProjectPath
	cmd.Env = environment
	// 进程退出后给 reader 最多 5 秒把管道里最后几帧（result / 最后一段 assistant）读完，
	// 再关闭父端读管道。默认行为是 Wait 一返回就关，缓冲里的收尾事件会直接丢掉，
	// 会话可能被误判成"完成未结束的对话轮次之前就结束"。
	cmd.WaitDelay = agentProcessTeardownGrace
	configureProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		closeProfile()
		return nil, fmt.Errorf("open Claude stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		closeProfile()
		return nil, fmt.Errorf("open Claude stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		closeProfile()
		return nil, fmt.Errorf("open Claude stderr: %w", err)
	}
	if err := startOrdinaryCLICommand(ctx, cmd, r.config); err != nil {
		closeProfile()
		return nil, fmt.Errorf("start Claude: %w", err)
	}
	session := &claudeCLISession{
		cmd:                    cmd,
		stdin:                  stdin,
		done:                   make(chan error, 1),
		processDone:            make(chan struct{}),
		turnIdleTimeout:        r.config.ClaudeTurnIdleTimeout,
		initialResponseTimeout: r.config.ClaudeInitialResponseTimeout,
		toolResultTimeout:      r.config.ClaudeToolResultTimeout,
	}
	// 流式会话同样放进 KILL_ON_JOB_CLOSE 的 Job Object：CLI 的 .cmd 包装器、MCP server、
	// 后台 shell 都是它的后代，句柄一关整组结束。此前只有一次性运行接了这层保护，
	// 流式会话在 Stop 之后仍可能留下握着管道/继续改文件的孤儿。
	releaseTree := containAgentProcess(cmd)
	var readers sync.WaitGroup
	readers.Add(2)
	go func() { defer readers.Done(); session.readOutput(stdout) }()
	go func() { defer readers.Done(); session.readStderr(stderr) }()
	go func() {
		select {
		case <-ctx.Done():
			session.Stop()
		case <-session.processDone:
		}
	}()
	go func() {
		defer releaseTree() // 幂等；正常路径下面会先关一次，异常路径由这里兜底
		// The contained waiter collects process exit and closes child pipe ends
		// independently. Drain the final protocol frames before Cmd closes its
		// parent read handles. Start the drain deadline only after the container
		// has finished; a live persistent session can run for hours.
		if process, ok := ordinaryCLICommandState(cmd); ok {
			<-process.done
		}
		readersDone := make(chan struct{})
		go func() { readers.Wait(); close(readersDone) }()
		select {
		case <-readersDone:
		case <-time.After(30 * time.Second):
			closeAgentOutputPipes(stdout, stderr)
		}
		err := waitOrdinaryCLICommand(cmd)
		releaseTree()
		if err == nil && session.hasTurns() {
			err = errors.New("Claude 会话在完成未结束的对话轮次之前就结束了")
		}
		if err != nil {
			err = fmt.Errorf(claudeExitPrefix+"%w", err)
		}
		session.finish(err)
		close(session.processDone)
		session.done <- err
		close(session.done)
		closeProfile()
	}()
	return session, nil
}

func (r *claudeCLIRunner) args(request AgentRunRequest) ([]string, error) {
	args := []string{"-p", "--verbose", "--output-format", "stream-json", "--include-partial-messages"}
	if request.PromptOptimization {
		args = append(args, claudePromptOptimizationArgs...)
	} else if len(request.ReadOnlyTools) > 0 {
		// 只读执行：default 模式 + 仅放行只读工具。
		// 实测 --allowedTools 在本版本并不限制非白名单工具（模型仍可调 PowerShell
		// 跑 git diff 做全量探索，甚至写文件），故额外用 --settings permissions.deny
		// 把可写/可执行工具从模型工具集里真正移除（insightReadOnlyDenyTools）。
		settings, err := insightReadOnlySettingsJSON()
		if err != nil {
			return nil, err
		}
		args = append(args, "--permission-mode", "default", "--allowedTools", strings.Join(request.ReadOnlyTools, " "), "--settings", settings)
	} else if request.PermissionMode == "full_control" {
		args = append(args, "--dangerously-skip-permissions", "--permission-mode", "bypassPermissions")
	} else if isReadOnlyClaudeRequest(request.PermissionMode) {
		args = append(args, "--permission-mode", "plan")
	} else {
		args = append(args, "--permission-mode", r.config.PermissionMode)
		args = append(args, "--settings", mcpApprovalHooksSettingsJSON(r.approvalHookCommand(), request.MCPAutoApproveTools))
	}
	args = appendMCPConfigArgs(args, request.MCPConfigPath, request.StrictMCP)
	if request.SkipSessionID {
		// 会话无关的一次性只读分析：不带 --session-id/--resume，避免 plan 模式走"待命"分支。
		// 也必须显式关闭会话持久化：否则 CLI 会在 ~/.claude/projects 下留下一份 cwd 等于
		// 项目根的 transcript，被「来自终端」当成可认领的会话（docs/59 §4.1）。
		args = append(args, "--no-session-persistence")
	} else if request.Resume {
		args = append(args, "--resume", request.SessionID)
	} else {
		args = append(args, "--session-id", request.SessionID)
	}
	if request.Model != "" {
		args = append(args, "--model", request.Model)
	}
	if request.ReasoningEffort != "" {
		args = append(args, "--effort", request.ReasoningEffort)
	}
	if len(request.OutputSchema) > 0 {
		if !json.Valid(request.OutputSchema) {
			return nil, errors.New("invalid Claude output schema")
		}
		args = append(args, "--json-schema", string(request.OutputSchema))
	}
	// PromptViaStdin 时 prompt 走 stdin（ReadOnlyTools 需如此），不追加为 argv。
	if !request.PromptViaStdin {
		args = append(args, request.Prompt)
	}
	return args, nil
}

func (r *claudeCLIRunner) sessionArgs(request AgentSessionRequest) ([]string, error) {
	args := []string{"-p", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json", "--include-partial-messages", "--replay-user-messages"}
	if request.PermissionMode == "full_control" {
		args = append(args, "--dangerously-skip-permissions", "--permission-mode", "bypassPermissions")
	} else if isReadOnlyClaudeRequest(request.PermissionMode) {
		args = append(args, "--permission-mode", "plan")
	} else {
		args = append(args, "--permission-mode", r.config.PermissionMode)
		args = append(args, "--settings", mcpApprovalHooksSettingsJSON(r.approvalHookCommand(), request.MCPAutoApproveTools))
	}
	args = appendMCPConfigArgs(args, request.MCPConfigPath, request.StrictMCP)
	if request.Resume {
		args = append(args, "--resume", request.SessionID)
	} else {
		args = append(args, "--session-id", request.SessionID)
	}
	if request.Model != "" {
		args = append(args, "--model", request.Model)
	}
	if request.ReasoningEffort != "" {
		args = append(args, "--effort", request.ReasoningEffort)
	}
	return args, nil
}

func (r *claudeCLIRunner) profileLaunch(_ context.Context, profile *AgentRuntimeProfile, additions []string) ([]string, []string, func(), error) {
	return managedCLIEnvironment(profile, os.Environ(), additions...), nil, func() {}, nil
}

// mcpToolHookMatcher 是审批 hook 匹配的工具名：Bash 命令与全部 MCP 工具。
const mcpToolHookMatcher = "Bash|mcp__.*"

// mcpAuditHookMatcher 是审计回填 hook 匹配的工具名（只覆盖 MCP 工具）。
const mcpAuditHookMatcher = "mcp__.*"

// mcpApprovalHooksSettingsJSON 生成 --settings 里的 hooks 段。本地、WSL 与 SSH 三条
// 路径共用，保证三端行为一致。
//
// 两个事件共用同一条 hook 命令：
//   - PreToolUse（Bash 与 MCP）：阻塞等用户裁决；命中自动放行白名单时由服务端直接放行。
//   - PostToolUse（仅 MCP）：回填调用审计的执行结果。服务端按 hook_event_name 分流后
//     立即返回，不进入等待。只挂 MCP 是为了不给每次 Bash 调用多付一次网络往返。
//
// allowPatterns 是自动放行白名单里的 MCP 模式，同时写进 permissions.allow 作为兜底：
// 真正的放行判定发生在 hook handler 内部（PreToolUse hook 是权限评估第 1 步且总会触发，
// allow 规则在第 5 步，永远轮不到），这里只是为将来可能出现的「无 hook 路径」留一层保险
// （docs/34 §8.4）。
//
// 用 json.Marshal 而不是手工拼串：hook 命令里可能含引号与反斜杠（尤其 SSH 的 curl 形态），
// 手工拼接会生成非法 JSON。
func mcpApprovalHooksSettingsJSON(command string, allowPatterns []string) string {
	settings := map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{map[string]any{
				"matcher": mcpToolHookMatcher,
				"hooks":   []any{map[string]any{"type": "command", "command": command, "timeout": 310}},
			}},
			"PostToolUse": []any{map[string]any{
				"matcher": mcpAuditHookMatcher,
				"hooks":   []any{map[string]any{"type": "command", "command": command, "timeout": 60}},
			}},
		},
	}
	if allow := mcpPermissionsAllow(allowPatterns); len(allow) > 0 {
		settings["permissions"] = map[string]any{"allow": allow}
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		// 参与编码的只有字符串、整型与字符串切片，实际不可能失败；真出现时退化为
		// 「不挂 hook」，让任务照常运行而不是整体失败。
		return "{}"
	}
	return string(encoded)
}

// mcpPermissionsAllow 从自动放行白名单里挑出可写进 permissions.allow 的规则。
//
// allow 语法要求 MCP 的 server 段是**字面量**：`mcp__<server>__*` 有效，`mcp__*` 这种
// 无锚点写法会被忽略并告警，因此这里显式过滤掉。`Bash(...)` 形态照原样透传（allow 支持
// `Bash(<命令>)` 前缀匹配），使兜底与白名单的语义尽量对齐。
func mcpPermissionsAllow(patterns []string) []string {
	out := []string{}
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(pattern)
		switch {
		case pattern == "":
			continue
		case strings.HasPrefix(pattern, "mcp__"):
			if !strings.Contains(strings.TrimPrefix(pattern, "mcp__"), "__") {
				continue
			}
		case pattern == "Bash" || strings.HasPrefix(pattern, "Bash("):
		default:
			continue
		}
		out = append(out, pattern)
	}
	return dedupeStrings(out)
}

func (r *claudeCLIRunner) approvalHookCommand() string {
	if r.approvalHookOverride != nil {
		return r.approvalHookOverride()
	}
	if r.config.NativeApprovalHook {
		// Claude executes hook commands through the platform shell. A quoted
		// absolute executable path keeps the Windows helper independent of sh.
		return `"` + strings.ReplaceAll(r.config.ApprovalHook, `"`, `\"`) + `"`
	}
	return "sh " + shellQuote(r.config.ApprovalHook)
}

func isReadOnlyClaudeRequest(permissionMode string) bool {
	return permissionMode == "plan" || permissionMode == "read_only"
}

func needsClaudeApprovalHook(permissionMode string) bool {
	return permissionMode != "full_control" && !isReadOnlyClaudeRequest(permissionMode)
}

// Incremental assistant output.
//
// Claude Code only emits token-level deltas when it is started with
// --include-partial-messages, and the raw stream is far too chatty to relay: one
// event per token would multiply the desktop outbox, the cloud's event table and
// every connected phone for each reply. Deltas are therefore coalesced into
// modest chunks, only visible text is forwarded, and the finished assistant
// message stays authoritative — a client that already rendered deltas simply
// replaces that placeholder when the real message lands.
const (
	assistantDeltaMinInterval = 120 * time.Millisecond
	assistantDeltaMaxBytes    = 4 << 10
)

// assistantMessageIDSetter lets a sink adopt the CLI's own assistant message id.
// The id in message_start is the same one the completed assistant envelope
// carries, so incremental and final updates can be tied together.
type assistantMessageIDSetter interface {
	SetAssistantMessageID(messageID string)
}

// assistantDeltaSink receives coalesced incremental assistant text. A sink that
// does not implement it skips the incremental path entirely and still receives
// the finished message through AssistantText.
type assistantDeltaSink interface {
	AssistantDelta(delta string)
}

type assistantContextSink interface {
	recordAssistantContext(model string, usage claudeResultTokenUsage)
}

// handleClaudePartialMessage consumes prompt usage and visible text from the
// stream. Thinking deltas and block boundaries stay out of the transcript.
func handleClaudePartialMessage(line json.RawMessage, sink AgentRunSink) {
	var envelope struct {
		ParentToolUseID string `json:"parent_tool_use_id"`
		Event           struct {
			Type    string `json:"type"`
			Message *struct {
				ID    string                  `json:"id"`
				Model string                  `json:"model"`
				Usage *claudeResultTokenUsage `json:"usage"`
			} `json:"message"`
			Delta *struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		} `json:"event"`
	}
	if err := json.Unmarshal(line, &envelope); err != nil {
		return
	}
	switch envelope.Event.Type {
	case "message_start":
		message := envelope.Event.Message
		if message == nil {
			return
		}
		if setter, ok := sink.(assistantMessageIDSetter); ok {
			setter.SetAssistantMessageID(message.ID)
		}
		if target, ok := sink.(assistantContextSink); ok && envelope.ParentToolUseID == "" && message.Usage != nil {
			target.recordAssistantContext(message.Model, *message.Usage)
		}
	case "content_block_delta":
		delta := envelope.Event.Delta
		if delta == nil || delta.Type != "text_delta" || delta.Text == "" {
			return
		}
		if target, ok := sink.(assistantDeltaSink); ok {
			target.AssistantDelta(delta.Text)
		}
	}
}

func (r *claudeCLIRunner) readOutput(reader io.Reader, sink AgentRunSink) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		line, media, err := sanitizeAgentOutput(decodeAgentOutputBytes(scanner.Bytes()))
		if err != nil {
			sink.Event("stream.error", mustJSON(map[string]string{"error": errorText(err)}))
			continue
		}
		var envelope struct {
			Type            string          `json:"type"`
			Subtype         string          `json:"subtype"`
			ParentToolUseID string          `json:"parent_tool_use_id"`
			Message         json.RawMessage `json:"message"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			sink.Event("stream.error", mustJSON(map[string]string{"error": errorText(err)}))
			continue
		}
		// Partial-message envelopes arrive once per token. They are consumed
		// into coalesced deltas here rather than persisted and relayed one by
		// one, which would flood both the local event log and the cloud.
		if envelope.Type == "stream_event" {
			handleClaudePartialMessage(line, sink)
			continue
		}
		sink.Event(envelope.Type, line)
		media.emit(sink)
		if envelope.Type == "result" {
			if text := claudeStructuredOutputText(line); text != "" {
				sink.AssistantText(text, envelope.ParentToolUseID)
			}
		}
		if envelope.Type == "system" && envelope.Subtype == "init" {
			var init struct {
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal(line, &init) == nil && init.SessionID != "" {
				sink.SessionIdentified(init.SessionID)
			}
			sink.SessionInitialized()
		}
		if envelope.Type != "assistant" {
			continue
		}
		parts, _ := parseClaudeMessage(envelope.Message)
		for _, part := range parts {
			sink.AssistantText(part, envelope.ParentToolUseID)
		}
	}
	if err := scanner.Err(); err != nil {
		// errorText 对停止时管道关闭（os.ErrClosed）返回空，据此跳过上报，
		// 避免正常停止在对话历史里留下"流错误 / file already closed"。
		if text := errorText(err); text != "" {
			sink.Event("stream.error", mustJSON(map[string]string{"error": text}))
		}
	}
}

// claudeStructuredOutputText extracts the machine-readable response emitted by
// Claude when --json-schema is enabled. It is carried on the terminal result
// event rather than assistant.message.content.
func claudeStructuredOutputText(payload json.RawMessage) string {
	var result struct {
		StructuredOutput json.RawMessage `json:"structured_output"`
	}
	if json.Unmarshal(payload, &result) != nil || len(result.StructuredOutput) == 0 || string(result.StructuredOutput) == "null" {
		return ""
	}
	return string(result.StructuredOutput)
}

// parseContentParts extracts text content from a message content field that
// may be either a JSON array of content blocks or a plain JSON string.
func parseContentParts(raw json.RawMessage) []string {
	// Some compatible CLIs send a single block instead of a block array.
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '{' {
		raw = append(append([]byte{'['}, trimmed...), ']')
	}
	// Try array format: [{"type":"text","text":"..."}, ...]
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
		return parts
	}
	// Try plain string format
	var s string
	if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
		return []string{s}
	}
	return nil
}

// parseClaudeMessage 从 claude stream-json 的 message 字段提取可展示的文本与用于
// 回合状态机的 content。claude 的 assistant 行里 message 有两种形态：
//   - 对象：{"content":[{type,text},...]} 或 {"content":"纯文本"}——取 content 按块/串解析；
//   - 纯字符串："直接文本"——某些模型/输出的 assistant 行把整段文本直接放进 message 字符串
//     （此形态下旧解码器把 message 声明成 struct{Content}，反序列化会报
//     "cannot unmarshal string into ... .message" 并整行丢弃）。
//
// 返回 (文本片段, 用于工具探测的 content)。message 为纯字符串时没有工具用 content，返回 nil。
func parseClaudeMessage(msg json.RawMessage) ([]string, json.RawMessage) {
	if len(msg) == 0 {
		return nil, nil
	}
	// 形态一：message 是对象，取其 content（可能是数组或字符串）。
	var obj struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(msg, &obj) == nil {
		return parseContentParts(obj.Content), obj.Content
	}
	// 形态二：message 是纯 JSON 字符串，整串即文本。
	var s string
	if json.Unmarshal(msg, &s) == nil {
		if strings.TrimSpace(s) != "" {
			return []string{s}, nil
		}
		return nil, nil
	}
	return nil, nil
}

func (session *claudeCLISession) Send(request AgentRunRequest, sink AgentRunSink) error {
	turn := &claudeSessionTurn{request: request, sink: sink}
	session.mu.Lock()
	if session.stopped || session.cmd.Process == nil {
		session.mu.Unlock()
		return errors.New("Claude session is not available")
	}
	startNow := session.current == nil && !session.finishingTurn
	if startNow {
		session.current = turn
	} else {
		session.queued = append(session.queued, turn)
		session.mu.Unlock()
		return nil
	}
	writeErr := session.startCurrentLocked(turn)
	session.mu.Unlock()
	if writeErr != nil {
		// The caller owns the current turn when Send returns an error. Remove it
		// before stopping the process so the process waiter cannot finish it again.
		session.abortFailedStart(turn, writeErr)
		return writeErr
	}
	return nil
}

func (session *claudeCLISession) Stop() {
	session.mu.Lock()
	if session.stopped {
		session.mu.Unlock()
		return
	}
	session.stopped = true
	session.clearBackgroundWaitLocked()
	session.stopTurnTimerLocked(session.current)
	cmd := session.cmd
	session.mu.Unlock()
	session.stopProcess(cmd)
}

func (session *claudeCLISession) Done() <-chan error { return session.done }

func (session *claudeCLISession) hasTurns() bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.current != nil || len(session.queued) > 0
}

func (session *claudeCLISession) readOutput(reader io.Reader) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		line, media, err := sanitizeAgentOutput(decodeAgentOutputBytes(scanner.Bytes()))
		if err != nil {
			session.emit("stream.error", mustJSON(map[string]string{"error": errorText(err)}), false)
			continue
		}
		var envelope struct {
			Type            string          `json:"type"`
			Subtype         string          `json:"subtype"`
			ParentToolUseID string          `json:"parent_tool_use_id"`
			Message         json.RawMessage `json:"message"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			session.emit("stream.error", mustJSON(map[string]string{"error": errorText(err)}), false)
			continue
		}
		parts, content := parseClaudeMessage(envelope.Message)
		// 插话的回显先于 noteStreamEvent 丢弃：它在平台侧已经是一条落库的用户消息了。
		if envelope.Type == "user" && session.consumeSteerEcho(parts, content) {
			continue
		}
		session.noteStreamEvent(envelope.Type, content)
		if envelope.Type == "assistant" || envelope.Type == "user" || envelope.Type == "stream_event" {
			session.renewBackgroundWait()
		}
		// 逐 token 的流式分片交给合并增量路径：**不落库、不广播**。
		//
		// 一次性路径（claudeCLIRunner.readOutput）与 SSH 的两条路径早就是这样（见各自
		// 同一条注释），交互式流式会话这条是漏网的。少了它，一次运行会往 events 表写进
		// 几万条**没有任何读取方**的分片，并逐条推给前端重算整条时间线 —— 真机库实测单次
		// 运行 49,737 条、峰值 964 条/秒，而前端每条要付约 2ms 的 buildTimeline。
		if envelope.Type == "stream_event" {
			session.emitPartial(line)
			continue
		}
		initialized := envelope.Type == "system" && envelope.Subtype == "init"
		backgroundTurn := session.prepareBackgroundTaskEvent(envelope.Type, envelope.Subtype, line)
		session.emit(envelope.Type, line, initialized, media...)
		if envelope.Type == "assistant" {
			for _, p := range parts {
				session.assistantText(p, envelope.ParentToolUseID)
			}
		}
		// 活动在下发前已续期；完成通知必须走完 sink，才可释放其所属回合。
		if backgroundTurn != nil {
			session.releaseTurnIfBackgroundTasksSettled(backgroundTurn)
		}
		if envelope.Type == "result" {
			session.finishTurnOrWaitForBackground(resultError(line))
		}
	}
	if err := scanner.Err(); err != nil {
		// errorText 对停止时管道关闭（os.ErrClosed）返回空，据此跳过上报。
		if text := errorText(err); text != "" {
			session.emit("stream.error", mustJSON(map[string]string{"error": text}), false)
		}
	}
}

func (session *claudeCLISession) readStderr(reader io.Reader) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	// 同 readStderr：解码 wsl.exe 的 UTF-16LE 主机侧警告；非 WSL 路径行为不变。
	scanner.Split(wslStderrSplit)
	for scanner.Scan() {
		session.emit("stderr", mustJSON(map[string]string{"message": redactAgentOutputText(decodeAgentOutputLine(scanner.Bytes()))}), false)
	}
	if err := scanner.Err(); err != nil {
		// errorText 对停止时管道关闭（os.ErrClosed）返回空，据此跳过上报。
		if text := errorText(err); text != "" {
			session.emit("stream.error", mustJSON(map[string]string{"error": text}), false)
		}
	}
}

// emitPartial 把一条逐 token 的流式分片交给合并增量路径（handleClaudePartialMessage）。
//
// 归属只看**当前回合**，与 sshAgentSession.turnSink 同一条规则。刻意**不**回落到
// lastTurnSink：那里存在的理由是"后台任务在主回合 result 之后仍要落库并广播"，而分片
// 不是后台任务的产物 —— 回落到它只会给一条已经收尾的消息追加增量。
//
// sink 缺席时直接丢弃，**不**攒进 pending：pending 的语义是"等下一次发言再成批补发"，
// 拿它装分片等于把几万条无内容的事件延迟到用户下次说话时才集中落库，既不是延迟也不是
// 补发，只是把洪峰挪个位置。
func (session *claudeCLISession) emitPartial(line json.RawMessage) {
	session.mu.Lock()
	var sink AgentRunSink
	if session.current != nil {
		sink = session.current.sink
	}
	session.mu.Unlock()
	if sink == nil {
		return
	}
	handleClaudePartialMessage(line, sink)
}

func (session *claudeCLISession) emit(eventType string, payload json.RawMessage, initialized bool, media ...mediaOutput) {
	session.mu.Lock()
	if initialized {
		session.initSeen = true
	}
	// 归属规则：优先当前回合；当前回合已收尾时归给最近一个回合——后台任务
	// 在 result 之后回报的事件本来就是它启动的，必须继续落库并广播，而不是
	// 攒进 pending 等下一次发言（那既是消息延迟，也是进程退出时的丢失）。
	sink := session.lastTurnSink
	if turn := session.current; turn != nil {
		sink = turn.sink
	}
	if sink == nil {
		session.pending = append(session.pending, claudeSessionEvent{typ: eventType, payload: payload})
		session.mu.Unlock()
		return
	}
	session.mu.Unlock()
	sink.Event(eventType, payload)
	mediaOutputs(media).emit(sink)
	if initialized {
		// The init event carries the CLI-assigned session_id. Persist it so a
		// later process restart resumes the exact session even if the
		// --session-id argument was not honored by the CLI.
		var init struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal(payload, &init) == nil && init.SessionID != "" {
			sink.SessionIdentified(init.SessionID)
		}
		sink.SessionInitialized()
	}
}

// prepareBackgroundTaskEvent 在可能阻塞的落库/广播之前采纳任务信息并续期，
// 但不收尾；调用方下发通知后，须按返回的回合检查是否可以释放。
func (session *claudeCLISession) prepareBackgroundTaskEvent(eventType, subtype string, payload json.RawMessage) *claudeSessionTurn {
	if eventType != "system" {
		return nil
	}
	session.mu.Lock()
	if session.current == nil || session.stopped {
		session.mu.Unlock()
		return nil
	}
	next, changed := updateClaudeBackgroundTasks(session.backgroundTasks, subtype, payload)
	if !changed {
		session.mu.Unlock()
		return nil
	}
	session.backgroundTasks = next
	current := session.current
	generation := session.renewBackgroundWaitLocked()
	session.mu.Unlock()
	if generation != 0 {
		session.armBackgroundWaitTimer(generation)
	}
	return current
}

// renewBackgroundWait 按空闲时限续期；任务持续报告进度时不能宣告完成。
func (session *claudeCLISession) renewBackgroundWait() {
	session.mu.Lock()
	generation := session.renewBackgroundWaitLocked()
	session.mu.Unlock()
	if generation != 0 {
		session.armBackgroundWaitTimer(generation)
	}
}

// 调用方须持锁；先使旧定时器失效，再解锁创建替代定时器。0 表示无需续期。
func (session *claudeCLISession) renewBackgroundWaitLocked() uint64 {
	if session.stopped || session.current == nil || session.pendingResult == nil {
		return 0
	}
	if session.backgroundTimer != nil {
		session.backgroundTimer.Stop()
	}
	session.backgroundGeneration++
	return session.backgroundGeneration
}

// finishTurnOrWaitForBackground 处理 result：还有后台任务在跑就先记下结果，
// 等它们收敛后再收尾（Claude Code 在 run_in_background 下正是这个顺序）。
func (session *claudeCLISession) finishTurnOrWaitForBackground(err error) {
	session.mu.Lock()
	if session.stopped {
		session.mu.Unlock()
		return
	}
	current := session.current
	if current == nil {
		session.mu.Unlock()
		return
	}
	if !session.backgroundTasks.hasActive() {
		session.mu.Unlock()
		session.finishTurnIfCurrent(current, err)
		return
	}
	session.pendingResult = &claudePendingResult{err: err}
	if session.backgroundTimer != nil {
		session.backgroundTimer.Stop()
	}
	session.backgroundGeneration++
	generation := session.backgroundGeneration
	session.stopTurnTimerLocked(session.current)
	session.mu.Unlock()
	session.armBackgroundWaitTimer(generation)
}

// releaseTurnIfBackgroundTasksSettled 在后台任务收敛后补上被推迟的回合终点。
func (session *claudeCLISession) releaseTurnIfBackgroundTasksSettled(expected *claudeSessionTurn) {
	session.mu.Lock()
	if session.pendingResult == nil || session.backgroundTasks.hasActive() || session.current == nil || session.current != expected {
		session.mu.Unlock()
		return
	}
	pending := session.pendingResult
	current := session.current
	session.clearBackgroundWaitLocked()
	session.mu.Unlock()
	session.finishTurnIfCurrent(current, pending.err)
}

// armBackgroundWaitTimer 给"等后台任务回报"上兜底：后台任务可能永远不回报
// （上游记录的完成记录丢失场景），到点就放弃等待、按主回合的结果正常收尾。
// 放弃之后迟到的事件仍会沿 lastTurnSink 落库，所以这里只失去"状态还亮着"，不丢内容。
//
// 空闲时限复用 AUTO_CLAUDE_TURN_IDLE_TIMEOUT，持续活动时由 renewBackgroundWait 续期。
func (session *claudeCLISession) armBackgroundWaitTimer(generation uint64) {
	timeout := session.turnIdleTimeout
	if timeout <= 0 {
		timeout = defaultClaudeTurnIdleTimeout
	}
	timer := time.AfterFunc(timeout, func() {
		session.mu.Lock()
		if session.stopped || session.backgroundGeneration != generation || session.pendingResult == nil {
			session.mu.Unlock()
			return
		}
		pending := session.pendingResult
		current := session.current
		session.clearBackgroundWaitLocked()
		session.mu.Unlock()
		session.finishTurnIfCurrent(current, pending.err)
	})
	// 挂上去必须在锁内：clearBackgroundWaitLocked 与 releaseTurnIfBackgroundTasksSettled
	// 都在锁内读写这个字段，锁外赋值构成数据竞争（`go test -race` 会当场报）。
	session.mu.Lock()
	if session.stopped || session.backgroundGeneration != generation {
		// 建计时器与挂上去之间会话已收尾或被重新武装：这一个立刻作废。
		session.mu.Unlock()
		timer.Stop()
		return
	}
	session.backgroundTimer = timer
	session.mu.Unlock()
}

// clearBackgroundWaitLocked 放弃等待后台任务，并让已挂起的等待定时器失效。
// 调用方须持有 session.mu。
func (session *claudeCLISession) clearBackgroundWaitLocked() {
	session.backgroundGeneration++
	session.pendingResult = nil
	// 跟踪表一并清掉：残留的任务会让**下一个回合**的 result 被幽灵任务再次推迟。
	session.backgroundTasks = nil
	if session.backgroundTimer != nil {
		session.backgroundTimer.Stop()
		session.backgroundTimer = nil
	}
}

func (session *claudeCLISession) assistantText(content, parentToolUseID string) {
	session.mu.Lock()
	// 同 emit：回合收尾之后到达的助手文本（后台代理的最终汇报）仍归最近一个回合。
	sink := session.lastTurnSink
	if turn := session.current; turn != nil {
		sink = turn.sink
	}
	session.mu.Unlock()
	if sink != nil {
		sink.AssistantText(content, parentToolUseID)
	}
}

func (session *claudeCLISession) finishCurrent(err error) {
	session.mu.Lock()
	current := session.current
	session.mu.Unlock()
	session.finishTurnIfCurrent(current, err)
}

func (session *claudeCLISession) finishTurnIfCurrent(expected *claudeSessionTurn, err error) {
	session.mu.Lock()
	current := session.current
	if current == nil || current != expected {
		session.mu.Unlock()
		return
	}
	session.clearBackgroundWaitLocked()
	session.stopTurnTimerLocked(current)
	session.current = nil
	session.finishingTurn = true
	session.mu.Unlock()
	finishTurn(current, err)
	// Keep concurrent Send calls queued until the previous sink has completed
	// its synchronous checkpoint work. Only then bind and write the next turn.
	session.mu.Lock()
	session.finishingTurn = false
	if session.stopped || len(session.queued) == 0 {
		session.mu.Unlock()
		return
	}
	next := session.queued[0]
	session.queued = session.queued[1:]
	session.current = next
	writeErr := session.startCurrentLocked(next)
	session.mu.Unlock()
	if writeErr != nil {
		session.finish(writeErr)
	}
}

func (session *claudeCLISession) finish(err error) {
	session.mu.Lock()
	session.stopped = true
	session.clearBackgroundWaitLocked()
	turns := make([]*claudeSessionTurn, 0, 1+len(session.queued))
	if session.current != nil {
		session.stopTurnTimerLocked(session.current)
		turns = append(turns, session.current)
	}
	turns = append(turns, session.queued...)
	session.current = nil
	session.queued = nil
	// 会话已死，没人会再来回显这些插话了：留着只会在下一次会话里误吞一条同文本
	// 的真实用户消息（虽然 session 对象不复用，这条仍是最省心的收尾方式）。
	session.pendingSteerEcho = nil
	session.mu.Unlock()
	for _, turn := range turns {
		finishTurn(turn, err)
	}
}

func (session *claudeCLISession) abortFailedStart(current *claudeSessionTurn, err error) {
	session.mu.Lock()
	if session.current == current {
		session.stopTurnTimerLocked(current)
		session.current = nil
	}
	session.stopped = true
	session.clearBackgroundWaitLocked()
	queued := session.queued
	session.queued = nil
	cmd := session.cmd
	session.mu.Unlock()
	for _, turn := range queued {
		finishTurn(turn, err)
	}
	session.stopProcess(cmd)
}

func (session *claudeCLISession) startCurrentLocked(turn *claudeSessionTurn) error {
	pending := session.pending
	session.pending = nil
	// 绑定"最近回合的 sink"：本回合收尾之后到达的后台任务事件仍要落到这个 run 上。
	session.lastTurnSink = turn.sink
	startTurn(turn, session.initSeen)
	for _, event := range pending {
		turn.sink.Event(event.typ, event.payload)
		// Replay the init handling that emit() defers when no turn is bound:
		// extract the CLI-assigned session_id so it persists even when the init
		// event arrived before Send() set the current turn.
		if event.typ == "system" {
			var env struct {
				Subtype   string `json:"subtype"`
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal(event.payload, &env) == nil && env.Subtype == "init" {
				if env.SessionID != "" {
					turn.sink.SessionIdentified(env.SessionID)
				}
				turn.sink.SessionInitialized()
			}
		}
	}
	payload, err := encodeClaudeUserFrame(turn.request.Prompt, turn.request.Attachments...)
	if err != nil {
		return err
	}
	session.stdinMu.Lock()
	_, writeErr := session.stdin.Write(append(payload, '\n'))
	session.stdinMu.Unlock()
	if writeErr != nil {
		return fmt.Errorf("write Claude input: %w", writeErr)
	}
	turn.waitPhase = claudeTurnWaitingInitialResponse
	turn.lastEvent = "user_prompt"
	turn.lastToolName = ""
	session.startTurnTimerLocked(turn)
	return nil
}

// encodeClaudeUserFrame 生成一帧 --input-format stream-json 的 user 输入。
// 首轮 prompt 与回合中的插话共用同一份编码，避免两条路径悄悄长出差异。
func encodeClaudeUserFrame(prompt string, attachments ...AgentAttachment) ([]byte, error) {
	payload, err := json.Marshal(map[string]any{
		"type":               "user",
		"session_id":         "",
		"parent_tool_use_id": nil,
		"message": map[string]any{
			"role":    "user",
			"content": agentContent(prompt, attachments),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("encode Claude input: %w", err)
	}
	return payload, nil
}

// InjectPrompt 把一条用户追加消息写进正在运行的回合（SteerableAgentSession）。
//
// 与 Send 的唯一区别：Send 在有活跃回合时把回合排队到结束，InjectPrompt 直接写
// stdin，让 CLI 在当前回合的下一个模型请求里带上它。实测注入点落在"当前这批
// 工具结果返回之后"，所以模型是当回合看到、当回合调整，而不是等整轮结束。
func (session *claudeCLISession) InjectPrompt(prompt string) (string, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "", errors.New("steer prompt is required")
	}
	payload, err := encodeClaudeUserFrame(prompt)
	if err != nil {
		return "", err
	}

	session.mu.Lock()
	if session.stopped || session.stdin == nil {
		session.mu.Unlock()
		return "", errors.New("Claude session is not available")
	}
	// current == nil 有两种情况：首轮 prompt 还没写进去，或者上一轮已经收尾。
	// 两种都不该在这里硬写 —— 前者会插到首轮 prompt 前面，后者会变成一条没有
	// 回合归属的消息。交回调用方走正常的 startMessage。
	if session.current == nil {
		session.mu.Unlock()
		return "", errNoActiveTurn
	}
	// pendingResult 非空 = 主回合的 result 已经收到、正在等后台任务回报。此时 CLI
	// 已经处在两个回合之间，再写一帧会被它当成**新的一回合**，而事件仍会落到这个
	// 还没收尾的回合的 sink 上。这段时间可达数分钟（后台任务），必须显式排除：
	// 交回调用方开新 Run，由 Send 排队到本轮真正结束之后。
	if session.pendingResult != nil {
		session.mu.Unlock()
		return "", errNoActiveTurn
	}
	runID := session.current.request.RunID
	stdin := session.stdin
	// 回显登记必须早于写入：CLI 可能在 Write 返回之前就把这一帧回显出来。
	echoTracked := false
	if len(session.pendingSteerEcho) < maxPendingSteerEcho {
		session.pendingSteerEcho = append(session.pendingSteerEcho, prompt)
		echoTracked = true
	}
	session.mu.Unlock()

	// 写 stdin 刻意不持 session.mu。CLI 在工具执行期间不读 stdin（实测：中途写入的帧
	// 要到工具结果返回后才被消费），管道写满时 Write 会一直阻塞；若此时还握着
	// session.mu，读 stdout 的 goroutine 就进不了 emit 的锁，CLI 随即卡在写 stdout
	// 上 —— 整条会话死锁。但整帧写入必须用独立的 stdinMu 与首轮 prompt 串行：
	// 一帧超过管道缓冲（Windows 4KB）时 Write 会被拆成多次，与下一轮的帧交错就是
	// 一行坏 JSONL，两轮内容都会丢。
	session.stdinMu.Lock()
	_, err = stdin.Write(append(payload, '\n'))
	session.stdinMu.Unlock()
	if err != nil {
		if echoTracked {
			session.dropSteerEcho(prompt)
		}
		return "", fmt.Errorf("write Claude steering input: %w", err)
	}
	// 回合状态机不因插话而改变：CLI 仍会先跑完手上的工具、再在下一个请求里带上
	// 这条消息，随后照常产出 assistant/result。计时器由下一条事件自然重置，这里
	// 既不动 waitPhase 也不重新 arm —— 动了会把"正在等工具结果"错标成新回合。
	//
	// 残留竞态（不可消除）：CLI 已经写出 result、我们的 read loop 还没读到的那几毫秒里，
	// current 仍非空，这一帧会被当成下一回合的开头。后果是良性的 —— 新回合的事件经
	// emit 的 lastTurnSink 兜底仍落在同一个 run 上，它的 result 遇到 current==nil 是
	// 空操作，不会二次收尾、也不会丢消息。想彻底消除只能让 CLI 在协议层告诉我们
	// "回合已结束"，目前没有这个信号。
	return runID, nil
}

// dropSteerEcho 在写入失败时撤销回显登记：这一帧根本没到 CLI，留着只会让下一个
// 回合里一条同文本的真实消息被当成回显丢掉。
func (session *claudeCLISession) dropSteerEcho(prompt string) {
	session.mu.Lock()
	defer session.mu.Unlock()
	for index, text := range session.pendingSteerEcho {
		if text == prompt {
			session.pendingSteerEcho = append(session.pendingSteerEcho[:index], session.pendingSteerEcho[index+1:]...)
			return
		}
	}
}

// consumeSteerEcho 判断这条 user 事件是不是我们插话的回显，是则出队并丢弃。
//
// 只认纯文本且文本与队首完全一致：工具结果同样是 user 事件，绝不能被吞掉。
func (session *claudeCLISession) consumeSteerEcho(parts []string, content json.RawMessage) bool {
	if len(parts) == 0 || claudeToolResult(content) {
		return false
	}
	text := strings.TrimSpace(strings.Join(parts, "\n"))
	if text == "" {
		return false
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if len(session.pendingSteerEcho) == 0 || strings.TrimSpace(session.pendingSteerEcho[0]) != text {
		return false
	}
	session.pendingSteerEcho = session.pendingSteerEcho[1:]
	return true
}

func (session *claudeCLISession) startTurnTimerLocked(turn *claudeSessionTurn) {
	session.stopTurnTimerLocked(turn)
	timeout := session.timeoutForPhase(turn.waitPhase)
	turn.idleGeneration++
	generation := turn.idleGeneration
	turn.idleTimer = time.AfterFunc(timeout, func() {
		session.failStalledTurn(turn, generation)
	})
}

func (session *claudeCLISession) stopTurnTimerLocked(turn *claudeSessionTurn) {
	if turn == nil {
		return
	}
	turn.idleGeneration++
	if turn.idleTimer != nil {
		turn.idleTimer.Stop()
	}
	turn.idleTimer = nil
}

func (session *claudeCLISession) timeoutForPhase(phase claudeTurnWaitPhase) time.Duration {
	return claudeTimeoutForPhase(phase, session.initialResponseTimeout, session.toolResultTimeout, session.turnIdleTimeout)
}

func claudeTimeoutForPhase(phase claudeTurnWaitPhase, initialResponse, afterToolResult, idle time.Duration) time.Duration {
	switch phase {
	case claudeTurnWaitingInitialResponse:
		if initialResponse > 0 {
			return initialResponse
		}
		return defaultClaudeInitialResponseTimeout
	case claudeTurnWaitingAfterToolResult:
		if afterToolResult > 0 {
			return afterToolResult
		}
		return defaultClaudeToolResultTimeout
	default:
		if idle > 0 {
			return idle
		}
		return defaultClaudeTurnIdleTimeout
	}
}

func (session *claudeCLISession) noteStreamEvent(eventType string, content json.RawMessage) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.current == nil {
		return
	}
	turn := session.current
	switch eventType {
	case "assistant":
		turn.lastEvent = "assistant"
		if toolName := claudeToolUseName(content); toolName != "" {
			turn.waitPhase = claudeTurnWaitingForToolResult
			turn.lastEvent = "assistant.tool_use"
			turn.lastToolName = toolName
		} else {
			turn.waitPhase = claudeTurnWaitingForActivity
		}
	case "user":
		if claudeToolResult(content) {
			turn.waitPhase = claudeTurnWaitingAfterToolResult
			turn.lastEvent = "user.tool_result"
		}
	case "result":
		turn.lastEvent = "result"
		session.stopTurnTimerLocked(turn)
		return
	default:
		return
	}
	// 正在等后台任务回报时，看门狗交给 backgroundTimer 统一负责，这里不再另起
	// 回合空闲计时器：否则同一次等待会有两个超时来源，报错措辞还会说成
	// "长时间无输出"，而后台任务其实一直在跑。
	if session.pendingResult != nil {
		return
	}
	session.startTurnTimerLocked(turn)
}

func (session *claudeCLISession) failStalledTurn(current *claudeSessionTurn, generation uint64) {
	session.mu.Lock()
	if session.stopped || session.current != current || current.idleGeneration != generation {
		session.mu.Unlock()
		return
	}
	session.stopped = true
	session.clearBackgroundWaitLocked()
	current.idleGeneration++
	current.idleTimer = nil
	stallErr := &claudeTurnStallError{phase: current.waitPhase, lastEvent: current.lastEvent, toolName: current.lastToolName, timeout: session.timeoutForPhase(current.waitPhase)}
	turns := make([]*claudeSessionTurn, 0, 1+len(session.queued))
	turns = append(turns, current)
	turns = append(turns, session.queued...)
	session.current = nil
	session.queued = nil
	cmd := session.cmd
	session.mu.Unlock()

	finishTurn(current, stallErr)
	for _, turn := range turns[1:] {
		finishTurn(turn, &claudeQueuedTurnCancelledError{cause: stallErr})
	}
	// A timeout has already failed the turn. Do not retain the stale process
	// for the normal stop grace period before a replacement session can start.
	forceTerminateProcessGroup(cmd)
}

func claudeToolUseName(content json.RawMessage) string {
	var blocks []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return ""
	}
	for _, block := range blocks {
		if block.Type == "tool_use" && block.Name != "" {
			return block.Name
		}
	}
	return ""
}

func claudeToolResult(content json.RawMessage) bool {
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return false
	}
	for _, block := range blocks {
		if block.Type == "tool_result" {
			return true
		}
	}
	return false
}

func (session *claudeCLISession) stopProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	terminateProcessGroup(cmd)
	// A process can ignore SIGTERM (or leave a descendant holding the pipes
	// open), so ensure a stalled session cannot retain its workspace forever.
	go func() {
		select {
		case <-session.processDone:
		case <-time.After(5 * time.Second):
			forceTerminateProcessGroup(cmd)
		}
	}()
}

func resultError(payload json.RawMessage) error {
	var result struct {
		IsError        bool     `json:"is_error"`
		Subtype        string   `json:"subtype"`
		TerminalReason string   `json:"terminal_reason"`
		Errors         []string `json:"errors"`
	}
	if err := json.Unmarshal(payload, &result); err != nil {
		return fmt.Errorf("decode Claude result: %w", err)
	}
	if !result.IsError && !strings.HasPrefix(result.Subtype, "error") {
		return nil
	}
	raw := strings.Join(result.Errors, "; ")
	if raw == "" {
		raw = result.TerminalReason
	}
	if raw == "" {
		raw = result.Subtype
	}
	message := mapClaudeAPIError(raw)
	return errors.New(message)
}

// claudeCLIErrorCodes 把 Claude CLI 在 result 事件里自报的**机器枚举**翻成可读中文。
//
// 这些值是封闭集合（CLI 的 terminal_reason / subtype），不是自由文本——这与 stderr、
// 上游 API 报文那类"要原样留给用户去搜"的外部输出完全不同，所以可以翻。
// 表里没有的一律按原样带出：宁可显示一句英文，也不猜一个可能错的中文。
var claudeCLIErrorCodes = map[string]string{
	"api_error": "API 调用失败",
	// 必须含"失败"：2026-09-29 独立复查实测，这一条原来写的是"达到单次运行的最大轮次上限"，
	// 少了那两个字就过不了直通判据（括号里的 error_max_turns 是英文），用户看到的是
	// "任务执行失败，请查看任务日志后重试。：Claude 执行出错：达到单次运行的最大轮次上限
	// （error_max_turns）"—— 既没有日志可查，重试也必然同样撞上限。
	// 这条不变量有测试守着（TestClaudeCLIErrorCodeTextsAllCarryFailureWord）。
	"error_max_turns":        "超出单次运行的轮次上限而失败",
	"error_during_execution": "执行过程中失败",
}

// claudeCLIErrorCodeText 给机器枚举配一句中文，并把原值留在括号里。
//
// 保留原值是有意的：它是用户拿去搜索、也是提 issue 时唯一能被 CLI 作者认出来的东西。
// 同时这也让结果句子里必然带"失败"二字——mapClaudeAPIError 的调用方要过
// localizedErrorText 的直通判据，否则用户看到的是"请查看任务日志后重试。：…"。
// ⚠️ 那句"必然"是**表的不变量**，不是自动成立的：新增映射时必须自己保证，
// 测试会拦（见上）。
func claudeCLIErrorCodeText(code string) string {
	code = strings.TrimSpace(code)
	if readable, ok := claudeCLIErrorCodes[code]; ok {
		return readable + "（" + code + "）"
	}
	return code
}

// mapClaudeAPIError translates known Claude CLI error messages into
// user-friendly Chinese text. Unknown messages pass through unchanged.
func mapClaudeAPIError(raw string) string {
	lower := strings.ToLower(raw)
	switch {
	case strings.Contains(lower, "connection closed mid-response"):
		return "与 API 的流式连接意外中断，当前回复可能不完整。请稍后重试。"
	case strings.Contains(lower, "read tcp") && strings.Contains(lower, "connection reset"):
		return "API 连接被重置，请检查网络后重试。"
	case strings.Contains(lower, "context deadline exceeded") || strings.Contains(lower, "deadline exceeded"):
		return "API 请求超时，模型可能处理时间过长。请简化输入或稍后重试。"
	case strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests"):
		return "API 请求频率过高，请等待片刻后再试。"
	case strings.Contains(lower, "internal server error") || strings.Contains(lower, "server error"):
		return "API 服务暂时不可用，请稍后重试。"
	case strings.Contains(lower, "authentication") || strings.Contains(lower, "unauthorized"):
		return "API 认证失败，请检查 Claude Code 登录状态（运行 claude auth status）。"
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out"):
		return "API 请求超时，网络可能不稳定。请稍后重试。"
	case strings.Contains(lower, "insufficient") && strings.Contains(lower, "quota"):
		return "API 用量配额不足，请检查账户余额。"
	case strings.Contains(lower, "overloaded"):
		return "API 服务当前负载过高，请稍后重试。"
	default:
		// raw 可能是 CLI 的机器枚举（api_error / error_max_turns），也可能是上游的一整段
		// 英文报文。前者查表翻成中文并保留原值，后者原样带出——那段英文是用户唯一的线索。
		return "Claude 执行出错：" + claudeCLIErrorCodeText(raw)
	}
}

func startTurn(turn *claudeSessionTurn, initialized bool) {
	if sink, ok := turn.sink.(AgentTurnSink); ok {
		sink.TurnStarted()
	}
	if initialized {
		turn.sink.SessionInitialized()
	}
}

func finishTurn(turn *claudeSessionTurn, err error) {
	if sink, ok := turn.sink.(AgentTurnSink); ok {
		sink.TurnFinished(err)
	}
}

func (r *claudeCLIRunner) readStderr(reader io.Reader, sink AgentRunSink) {
	r.readStderrCapture(reader, sink, nil)
}

// readStderrCapture 在 readStderr 基础上，把读到的 stderr 行追加到 capture（非 nil 时），
// 供一次性 Run 失败时把 claude 的真实原因拼进错误信息（见 claudeStderrDetail）。
func (r *claudeCLIRunner) readStderrCapture(reader io.Reader, sink AgentRunSink, capture *stderrCapture) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	// wsl.exe 的主机侧警告以 UTF-16LE 写入 stderr，需经 wslStderrSplit 解码为 UTF-8；
	// 非 WSL 路径（无 NUL 字节）退化为普通按行切分，行为不变。
	scanner.Split(wslStderrSplit)
	for scanner.Scan() {
		line := decodeAgentOutputLine(scanner.Bytes())
		if capture != nil {
			capture.append(line)
		}
		sink.Event("stderr", mustJSON(map[string]string{"message": redactAgentOutputText(line)}))
	}
	if err := scanner.Err(); err != nil {
		// errorText 对停止时管道关闭（os.ErrClosed）返回空，据此跳过上报。
		if text := errorText(err); text != "" {
			sink.Event("stream.error", mustJSON(map[string]string{"error": text}))
		}
	}
}

// stderrCapture 累积一次性 claude 运行的 stderr 尾部，失败时把真实原因拼进错误。
// 缓冲有界：只保留最近 maxStderrCaptureLines 行，总字节超限时丢弃最早的行，避免
// 病态的长输出把错误信息撑爆。
type stderrCapture struct {
	mu    sync.Mutex
	lines []string
	bytes int
}

const (
	maxStderrCaptureLines = 12
	maxStderrCaptureBytes = 4096
)

func (c *stderrCapture) append(line string) {
	if line == "" {
		return
	}
	// 跳过 wsl.exe 的已知无害主机侧警告（NAT/localhost 代理提示），它们不是 claude
	// 的输出，拼进错误 detail 只会占用有限的展示空间。过滤必须精确到该警告本身，
	// 不能把所有 "wsl: " 前缀行都滤掉——wsl.exe 启动命令失败的真实报错
	// （如 "wsl: 找不到发行版 …"）同样以 "wsl: " 开头，那些正是失败原因，必须保留。
	if isWslHostWarning(line) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// 单行超长时先截断到总字节上限再入缓冲，避免"最后一行超大导致整行被后面的
	// 有界循环丢光、tail 为空"的边界情况。
	if len(line) > maxStderrCaptureBytes {
		line = line[len(line)-maxStderrCaptureBytes:]
	}
	c.lines = append(c.lines, line)
	c.bytes += len(line)
	for len(c.lines) > maxStderrCaptureLines || c.bytes > maxStderrCaptureBytes {
		c.bytes -= len(c.lines[0])
		c.lines = c.lines[1:]
	}
}

// isWslHostWarning 判断是否为 wsl.exe 的已知无害主机侧警告。实测每次经 wsl.exe 启动
// 命令时，若本机配了 localhost 代理，wsl 都会写一条 UTF-16LE 的
// "wsl: 检测到 localhost 代理配置，但未镜像到 WSL。NAT 模式下的 WSL 不支持 localhost 代理。"
// （中文 locale；英文 locale 为 "wsl: Detected localhost proxy configuration …"）。
// 识别条件：以 "wsl:" 开头，且同时包含 proxy/代理 与 NAT（两种 locale 都满足）——
// 要求两者兼有，避免把 wsl.exe 只提 NAT 的真实网络错误（如 "wsl: NAT 连接失败"）误滤掉。
func isWslHostWarning(line string) bool {
	l := strings.ToLower(strings.TrimSpace(line))
	if !strings.HasPrefix(l, "wsl:") {
		return false
	}
	return (strings.Contains(l, "proxy") || strings.Contains(l, "代理")) && strings.Contains(l, "nat")
}

func (c *stderrCapture) tail() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.lines, " ")
}

// maxAgentDetailBytes 是附加段内容的字节上限。提到包级是因为它和错误前缀的**合计**
// 受 insightRunErrorMessage 的 240 字节截断约束（见 claudeExitPrefix），测试要能同时
// 引用这两个值来钉住这条预算，而不是各自抄一份字面量。
const maxAgentDetailBytes = 180

// insightRunMessageBytes 是 insightRunErrorMessage 对整条错误文案的截断上限
// （insights.go 里那个 240）。提成包级常量是因为"前缀 + 退出描述 + 详情段"三段的合计
// 预算要按它反推 —— 散着写三份字面量，改一处不会报错，只会静默把最有用的原因截掉。
const insightRunMessageBytes = 240

// claudeExitPrefix 是"Claude CLI 进程异常结束"这类错误的固定前缀（本地 / WSL 路径）。
//
// 长度与用词都是承重的，两个约束：
//
//  1. **必须含"失败"**。localizedErrorText 的直通判据是"含中文 且（含「失败」或没有残留
//     英文）"。进程退出的错误后面必然跟着 Go 的英文退出描述（"exit status 1"），少了
//     "失败"两字就过不了直通，用户看到的会是"任务执行失败，请查看任务日志后重试。：…"
//     ——一句既指不到原因、又建议你重试的误导文案。
//  2. **长度受 240 字节预算约束**。前缀 + 退出描述 + 详情段必须 ≤ insightRunMessageBytes，
//     否则 insightRunErrorMessage 的截断（保留开头、切掉末尾）会把最有用的原因末尾切掉。
//     本形态 22 + 16（"exit status 137 "）+ 195（详情段上限）= 233，余量 7 字节 ——
//     注意 Windows 上崩溃进程的退出码是十位（"exit status 3221225477"），那时是
//     22 + 23 + 195 = **恰好 240**，余量为 0（truncateInsightLog 用 `<=`，所以还没被切）。
//     claude_runner_test.go 的预算断言按 POSIX 的 16 字节算，是偏乐观的一侧。
const claudeExitPrefix = "Claude 运行失败："

// agentDetailTail 把附加段内容有界到 maxAgentDetailBytes，并保留**末尾**
// （最有用的报错通常在最后几行）。截断点向前推进到 UTF-8 字符起始字节，避免从
// 多字节字符（中文）中间截断产生 U+FFFD 替换符。
func agentDetailTail(clean string) string {
	return agentDetailTailWithin(clean, maxAgentDetailBytes)
}

// agentDetailTailWithin 是 agentDetailTail 的可限定长度版本：SSH 那条路径的退出描述
// 更长（见 sshClaudeExitPrefix），必须把详情段压得更短才装得进同一条预算。
func agentDetailTailWithin(clean string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(clean) <= max {
		return clean
	}
	start := len(clean) - max
	for start < len(clean) && (clean[start]&0xC0) == 0x80 {
		start++
	}
	return clean[start:]
}

// agentDetailText 把一段原始报错文本规整成可展示的附加段内容：去首尾空白、去 ANSI、
// 脱敏、有界保留末尾。空结果返回空串（调用方据此判断"没有内容可拼"）。
func agentDetailText(text string) string {
	return agentDetailTextWithin(text, maxAgentDetailBytes)
}

// agentDetailTextWithin 同上，但首尾空白/ANSI/脱敏照做，长度改用调用方给的预算。
func agentDetailTextWithin(text string, max int) string {
	return agentDetailTailWithin(redactAgentOutputText(stripAnsi(strings.TrimSpace(text))), max)
}

// claudeStderrDetail 把一次性运行捕获的 stderr 尾部转成错误信息附加段
// "（stderr：…）"。空捕获返回空串（不拼任何括号）。结果有界且保留末尾
// （最有用的报错信息通常在后几行），并做脱敏 + 去 ANSI。
// 长度上限同 claudeRunFailureDetail 的其它分支：加上 claudeExitPrefix 与退出描述
// （"exit status 1"）后仍能落入 insightRunErrorMessage 的 240 字节截断（其保留开头、
// 截断末尾）之内，避免关键的末尾原因被截掉。
func claudeStderrDetail(tail string) string {
	return claudeStderrDetailWithin(tail, maxAgentDetailBytes)
}

// claudeDetailWrapperBytes 是附加段括号的字节数，取**较大的那个**（"（stderr：" + "）" = 15；
// "（CLI：…）" 是 12）。按预算反推时可用的额度时用大的那个才对 —— 同一段内容走哪个分支
// 由运行结果决定，调用方事先并不知道。
const claudeDetailWrapperBytes = len("（stderr：）")

// claudeStderrDetailWithin 是 claudeStderrDetail 的可限定长度版本，budget 算**内容**
// （括号另计，与 maxAgentDetailBytes 同一口径）。
func claudeStderrDetailWithin(tail string, budget int) string {
	clean := agentDetailTextWithin(tail, budget)
	if clean == "" {
		return ""
	}
	return "（stderr：" + clean + "）"
}

// claudeResultErrorSink 包一层调用方的 sink，记下 CLI 在 stream-json 的 result 事件里
// 自报的失败。API 级失败（上游 4xx/5xx、限流、上下文超限、单趟上限）只走 stdout 的
// 事件流，stderr 往往一个字节都没有——失败时若不从这里取，用户最终只能看到裸的
// 退出描述（claudeExitPrefix + "exit status 1"）。事件本身照常转发，调用方无感。
type claudeResultErrorSink struct {
	AgentRunSink
	mu      sync.Mutex
	failure json.RawMessage
	// success 记录是否收到过"成功的终结 result"（is_error 显式为假）。用户可见的
	// 结果已经完整产出，进程之后再以非零码退出就不该把这次运行判成失败——收尾看护
	// 在 Windows 上终止 .cmd shim、CLI 自身清理失败都会走到这里（见 Run 的收尾判定）。
	success bool
}

func (s *claudeResultErrorSink) Event(eventType string, payload json.RawMessage) {
	if eventType == "result" {
		if _, isFailure := decodeClaudeResultError(payload); isFailure {
			s.mu.Lock()
			// 覆盖式记录：一次运行通常只有一个终结 result；真出现多个时以最后一个为准
			// （更接近终止状态）。成功收尾不会进这里，也就不会污染失败信息。
			s.failure = append(json.RawMessage(nil), payload...)
			s.success = false
			s.mu.Unlock()
		} else if claudeResultSucceeded(payload) {
			s.mu.Lock()
			// 以最后一条终结 result 为准：成功帧要清掉先前记录的失败原因，否则
			// "先失败、后成功"的运行在被取消/异常收尾时会把旧失败原因拼进错误。
			s.failure = nil
			s.success = true
			s.mu.Unlock()
		}
	}
	s.AgentRunSink.Event(eventType, payload)
}

// failureResult 返回最近一次"自报失败"的 result 事件原文，没有则为 nil。
func (s *claudeResultErrorSink) failureResult() json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failure
}

// resultSucceeded 报告是否收到过成功的终结 result（见 success 字段）。
func (s *claudeResultErrorSink) resultSucceeded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.success
}

// claudeRunExitSucceeded 是本地 / WSL / SSH 三条一次性 Claude 路径共用的收尾判定：
// 成功的终结 result 已经完整到达，且这次运行不是被取消的。满足时进程退出码与收尾
// 告警不再决定成败——与 Codex「turn.completed 即结果」同口径（见 codex_runner.go）。
// 但 waitErr 里夹带的工作区治理类失败不豁免：它们说明这次运行的前置条件已不可信，
// 结果不能直接采信（见 claudeGovernanceFailure）。
func claudeRunExitSucceeded(recorded *claudeResultErrorSink, ctx context.Context, waitErr error) bool {
	return recorded.resultSucceeded() && ctx.Err() == nil && !claudeGovernanceFailure(waitErr)
}

// claudeGovernanceFailure 报告这次运行是否夹带了工作区治理类失败。成功的终结
// result 可以豁免退出码、容器/CLI 收尾告警与 SSH 通道收尾错误，但不能豁免租约失效、
// 工作区身份冲突、目标协议错误——这三类说明运行期间的授权/身份事实已不可信，
// 把结果按成功采信会越过工作区保护。错误可能被容器收尾逻辑 join 或 fmt 包装，
// 所以统一用 errors.Is 判断。
func claudeGovernanceFailure(waitErr error) bool {
	return errors.Is(waitErr, targetexec.ErrAuthority) ||
		errors.Is(waitErr, targetexec.ErrConflict) ||
		errors.Is(waitErr, targetexec.ErrProtocol)
}

// 转发 handleClaudePartialMessage 使用的可选能力，让包装层保留流式消息和用量更新。
func (s *claudeResultErrorSink) SetAssistantMessageID(messageID string) {
	if setter, ok := s.AgentRunSink.(assistantMessageIDSetter); ok {
		setter.SetAssistantMessageID(messageID)
	}
}

func (s *claudeResultErrorSink) AssistantDelta(delta string) {
	if target, ok := s.AgentRunSink.(assistantDeltaSink); ok {
		target.AssistantDelta(delta)
	}
}

func (s *claudeResultErrorSink) recordAssistantContext(model string, usage claudeResultTokenUsage) {
	if target, ok := s.AgentRunSink.(assistantContextSink); ok {
		target.recordAssistantContext(model, usage)
	}
}

// claudeResultError 是 result 事件里与失败相关的字段。
type claudeResultError struct {
	Subtype        string
	TerminalReason string
	APIErrorStatus *int
	Result         string
}

// decodeClaudeResultError 解析 result 事件；非失败（is_error 为假或缺失、JSON 非法）
// 时第二个返回值为假。
func decodeClaudeResultError(payload json.RawMessage) (claudeResultError, bool) {
	var raw struct {
		IsError        bool   `json:"is_error"`
		Subtype        string `json:"subtype"`
		TerminalReason string `json:"terminal_reason"`
		APIErrorStatus *int   `json:"api_error_status"`
		Result         string `json:"result"`
	}
	if len(payload) == 0 || json.Unmarshal(payload, &raw) != nil || !raw.IsError {
		return claudeResultError{}, false
	}
	return claudeResultError{
		Subtype:        raw.Subtype,
		TerminalReason: raw.TerminalReason,
		APIErrorStatus: raw.APIErrorStatus,
		Result:         raw.Result,
	}, true
}

// claudeResultSucceeded 判断 result 事件是否是一次成功的终态输出。
// 只认 CLI 显式写出的 is_error:false：缺失该字段（旧版/异常帧）时宁可不当成成功，
// 避免把真正的失败当成成功收尾。失败事件的判定见 decodeClaudeResultError。
func claudeResultSucceeded(payload json.RawMessage) bool {
	var raw struct {
		IsError *bool `json:"is_error"`
	}
	if len(payload) == 0 || json.Unmarshal(payload, &raw) != nil {
		return false
	}
	return raw.IsError != nil && !*raw.IsError
}

// claudeResultMachineDetail 把机器可读的失败原因转成附加段。terminal_reason 与 subtype
// 都可能是**无害值**（实测 API 400 那次的 subtype 正是 "success"，而 "completed" 也是
// terminal_reason 的常态），这类值当失败原因展示只会误导，必须跳过；两者都取不到
// 有用值时返回空串（宁可不拼，也不给用户一句"completed"）。
func claudeResultMachineDetail(reported claudeResultError) string {
	return claudeResultMachineDetailWithin(reported, maxAgentDetailBytes)
}

// claudeResultMachineDetailWithin 是上面那条的可限定长度版本，budget 算**内容**
// （括号另计）。
func claudeResultMachineDetailWithin(reported claudeResultError, budget int) string {
	reason := ""
	for _, candidate := range []string{reported.TerminalReason, reported.Subtype} {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && candidate != "success" && candidate != "completed" {
			reason = candidate
			break
		}
	}
	if reason == "" {
		return ""
	}
	if reported.APIErrorStatus != nil {
		reason = fmt.Sprintf("HTTP %d %s", *reported.APIErrorStatus, reason)
	}
	clean := agentDetailTextWithin(reason, budget)
	if clean == "" {
		return ""
	}
	return "（CLI：" + clean + "）"
}

// claudeRunFailureDetail 选出一条用于错误信息的失败原因附加段。优先级：
//  1. CLI 在 result 里自报的**可读**原因（如 "API Error: 400 …"）——最有用；
//  2. stderr 尾部——CLI 没给可读原因时，它通常比裸枚举更有信息量
//     （真崩溃、启动失败、远端报错都只出现在这里）；
//  3. CLI 只给出枚举时的机器可读值（api_error / error_max_turns，可能带 HTTP 状态码）。
//
// 三者都取不到时返回空串，调用方保持裸错误。failure 为 nil（没收到 result 事件）或
// stderr 为空串都属正常输入。
func claudeRunFailureDetail(failure json.RawMessage, stderr string) string {
	return claudeRunFailureDetailWithin(maxAgentDetailBytes, failure, stderr)
}

// claudeRunFailureDetailWithin 同上，但把附加段的**内容**收窄到 budget 字节
// （括号另计，口径同 maxAgentDetailBytes —— 这一点很容易写错：把 budget 当成"整段"
// 会让本地路径的 CLI 分支从 192 悄悄缩到 180，而那条路径的字节预算是有测试钉着的）。
//
// 存在的理由：SSH 那条路径的前缀与退出描述都更长（见 sshClaudeExitPrefix），沿用本地
// 那 180 字节的内容上限会超出 insightRunMessageBytes 的预算 —— 外层截断保留开头、切掉末尾，
// 被切掉的恰好是这里最想保住的报错原文。
func claudeRunFailureDetailWithin(budget int, failure json.RawMessage, stderr string) string {
	reported, selfReported := decodeClaudeResultError(failure)
	if selfReported {
		if readable := agentDetailTextWithin(reported.Result, budget); readable != "" {
			return "（CLI：" + readable + "）"
		}
	}
	if detail := claudeStderrDetailWithin(stderr, budget); detail != "" {
		return detail
	}
	if !selfReported {
		return ""
	}
	return claudeResultMachineDetailWithin(reported, budget)
}
