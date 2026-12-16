package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	_ "github.com/mattn/go-sqlite3"
)

type Config struct {
	WorkspaceGuardDir        string
	SupervisionTargetsDir    string
	DisableSupervisionWorker bool
	// DisableWSLProbe 跳过 Windows 下的 WSL 自动探测、wsl-local 注册与保活。
	// 测试用例默认置 true：单测夹具每建一个 Server 都要跑两条 wsl.exe（实测每条 0.1~0.2s，
	// 冷启动可达数秒），全量用例累计约 1200 次探测、折合四五分钟。
	// 生产可用环境变量 AUTO_DISABLE_WSL_PROBE=1 强制关闭（例如这台机器上从不使用 WSL）。
	DisableWSLProbe              bool
	DatabasePath                 string
	DataDir                      string
	Mode                         string
	WebRoot                      string
	SessionToken                 string
	AllowedOrigins               []string
	AllowedRoot                  string
	ClaudePath                   string
	CodexPath                    string
	OpenCodePath                 string
	OpenCodeGitBashPath          string
	PermissionMode               string
	ControlURL                   string
	RemoteAgentToken             string
	RemoteCloudURL               string
	RemoteCloudToken             string
	RemoteInstanceID             string
	ApprovalHook                 string
	NativeApprovalHook           bool
	AgentUpdateTimeout           time.Duration
	ClaudeTurnIdleTimeout        time.Duration
	ClaudeInitialResponseTimeout time.Duration
	ClaudeToolResultTimeout      time.Duration
	AgentRunIdleTimeout          time.Duration
	// UserAskTimeout 是一次会话内提问的等待预算（docs/51 §4.5）。默认 5 分钟：
	// 只实测过 90 秒不被 CLI 掐断，客户端 MCP 工具超时还有一次未知的上下限夹取，
	// 在没有测出上限之前，默认值必须压在已验证区间内。
	UserAskTimeout                time.Duration
	ConversationSessionIdleTTL    time.Duration
	ConversationSessionsPerRunner int
	// ConversationSessionExitGrace 是会话被要求停止之后，仍愿意等待其进程真正
	// 退出的上限；超过它就不再让这条会话占着停止位（见 waitForStreamingSessionExit）。
	ConversationSessionExitGrace time.Duration
	TerminalMaxProjects          int
	TerminalMaxPerProject        int
}

const (
	defaultClaudeTurnIdleTimeout        = 30 * time.Minute
	defaultClaudeInitialResponseTimeout = 5 * time.Minute
	defaultClaudeToolResultTimeout      = 5 * time.Minute
	defaultAgentUpdateTimeout           = 15 * time.Minute
	defaultAgentRunIdleTimeout          = 30 * time.Minute
	// 提问的等待预算：只实测过 90 秒不被 CLI 掐断，客户端 MCP 工具超时还有一次未知
	// 的上下限夹取（见 docs/51 §4.5），默认值必须压在已验证区间内。
	defaultUserAskTimeout = 5 * time.Minute
	// 原生进程一旦被回收，下一条消息就要用 `claude --resume` 重新载入整份历史：
	// 真机实测 7.6 MB / 3745 行的会话冷启动要 30~60 秒（新会话 1.4 秒）。30 分钟的
	// 旧值意味着「隔半小时再问一句」几乎必然重付这笔钱，用户看到的就是发送后长时间
	// 没有回应。常驻进程数由 conversationsPerRunner 封顶（默认 4），所以把 TTL 放到
	// 1 小时换的是可预期的内存占用，不是无界增长；空闲回收仍由 reapExpired 负责。
	defaultConversationSessionIdleTTL    = time.Hour
	defaultConversationSessionsPerRunner = 4
	// 60s 是正常退出路径的最坏耗时（读循环有 30s 兜底）的两倍余量：给足正常路径，
	// 同时保证卡住的会话在一分钟内自愈，而不是永远不可用。
	defaultConversationSessionExitGrace = 60 * time.Second
	maxJSONBodyBytes                    = 16 * 1024 * 1024
	httpReadHeaderTimeout               = 5 * time.Second
	httpReadTimeout                     = 30 * time.Second
	httpIdleTimeout                     = 60 * time.Second
	maxHTTPHeaderBytes                  = 1 << 20
	// 默认慢请求日志阈值。http.Server 没有 WriteTimeout，handler 可以无限挂起
	// 而不留任何现场；此阈值用于在请求仍卡住时把端点名打出来（可用环境变量
	// MILEVIA_SLOW_REQUEST_LOG 覆盖，值为 time.ParseDuration 格式）。
	defaultSlowRequestLogThreshold = 10 * time.Second
)

type requestLogResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *requestLogResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.status = status
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *requestLogResponseWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (w *requestLogResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func ConfigFromEnv() Config {
	home, _ := os.UserHomeDir()
	root := os.Getenv("AUTO_ALLOWED_ROOT")
	if root == "" {
		root = home
	}
	dataDir := os.Getenv("AUTO_DATA_DIR")
	db := os.Getenv("AUTO_DATABASE_PATH")
	if db == "" && dataDir != "" {
		db = filepath.Join(dataDir, "data", "milevia.db")
	}
	if db == "" {
		db = "../../data/auto.db"
	}
	mode := os.Getenv("AUTO_CLAUDE_PERMISSION_MODE")
	if mode == "" {
		mode = "acceptEdits"
	}
	if mode != "plan" && mode != "acceptEdits" {
		mode = "acceptEdits"
	}
	controlURL := os.Getenv("AUTO_CONTROL_URL")
	if controlURL == "" {
		controlURL = "http://127.0.0.1:8080"
	}
	hook := os.Getenv("AUTO_APPROVAL_HOOK")
	if hook == "" {
		hook = "../../scripts/claude-approval-hook.sh"
	}
	// 这里**只**保留"环境变量显式覆盖"这一档。平台兜底（GUI 进程继承到 npm 安装之前的
	// 陈旧 PATH 时，按 npm 全局包的实际落点再找一次）交给 agentPathResolver 统一处理，
	// 两个工具一视同仁 —— 原先只给 Codex 写了那段，而且它把"发现到的路径"直接写进 Config，
	// 从值上看起来与用户显式指定无法区分，于是会盖掉登记表里的实测路径
	// （解析顺序见 agent_paths.go，登记表那档是"平台自己装出来的"，不该被一次探测顶掉）。
	codexPath := strings.TrimSpace(os.Getenv("AUTO_CODEX_PATH"))
	if codexPath == "" {
		codexPath = "codex"
	}
	claudePath := strings.TrimSpace(os.Getenv("AUTO_CLAUDE_PATH"))
	if claudePath == "" {
		claudePath = "claude"
	}
	openCodePath := strings.TrimSpace(os.Getenv("AUTO_OPENCODE_PATH"))
	if openCodePath == "" {
		openCodePath = "opencode"
	}
	return Config{
		DatabasePath:                  db,
		DataDir:                       dataDir,
		SupervisionTargetsDir:         strings.TrimSpace(os.Getenv("AUTO_SUPERVISION_TARGETS_DIR")),
		Mode:                          "web",
		DisableWSLProbe:               os.Getenv("AUTO_DISABLE_WSL_PROBE") == "1",
		AllowedRoot:                   root,
		ClaudePath:                    claudePath,
		CodexPath:                     codexPath,
		OpenCodePath:                  openCodePath,
		OpenCodeGitBashPath:           strings.TrimSpace(os.Getenv("AUTO_OPENCODE_GIT_BASH_PATH")),
		PermissionMode:                mode,
		ControlURL:                    controlURL,
		RemoteAgentToken:              os.Getenv("AUTO_REMOTE_AGENT_TOKEN"),
		RemoteCloudURL:                strings.TrimRight(os.Getenv("AUTO_REMOTE_CLOUD_URL"), "/"),
		RemoteCloudToken:              os.Getenv("AUTO_REMOTE_CLOUD_TOKEN"),
		RemoteInstanceID:              strings.TrimSpace(os.Getenv("AUTO_REMOTE_INSTANCE_ID")),
		ApprovalHook:                  hook,
		AgentUpdateTimeout:            durationFromEnv("AUTO_AGENT_UPDATE_TIMEOUT", defaultAgentUpdateTimeout),
		ClaudeTurnIdleTimeout:         durationFromEnv("AUTO_CLAUDE_TURN_IDLE_TIMEOUT", defaultClaudeTurnIdleTimeout),
		ClaudeInitialResponseTimeout:  durationFromEnv("AUTO_CLAUDE_INITIAL_RESPONSE_TIMEOUT", defaultClaudeInitialResponseTimeout),
		ClaudeToolResultTimeout:       durationFromEnv("AUTO_CLAUDE_TOOL_RESULT_TIMEOUT", defaultClaudeToolResultTimeout),
		AgentRunIdleTimeout:           durationFromEnv("AUTO_AGENT_RUN_IDLE_TIMEOUT", defaultAgentRunIdleTimeout),
		UserAskTimeout:                durationFromEnv("AUTO_USER_ASK_TIMEOUT", defaultUserAskTimeout),
		ConversationSessionIdleTTL:    durationFromEnv("AUTO_CONVERSATION_SESSION_IDLE_TTL", defaultConversationSessionIdleTTL),
		ConversationSessionsPerRunner: positiveIntFromEnv("AUTO_CONVERSATION_SESSIONS_PER_RUNNER", defaultConversationSessionsPerRunner),
		ConversationSessionExitGrace:  durationFromEnv("AUTO_CONVERSATION_SESSION_EXIT_GRACE", defaultConversationSessionExitGrace),
		TerminalMaxProjects:           positiveIntFromEnv("AUTO_TERMINAL_MAX_PROJECTS", defaultTerminalMaxProjects),
		TerminalMaxPerProject:         positiveIntFromEnv("AUTO_TERMINAL_MAX_PER_PROJECT", defaultTerminalMaxPerProject),
	}
}

func (c Config) agentUpdateTimeout() time.Duration {
	if c.AgentUpdateTimeout <= 0 {
		return defaultAgentUpdateTimeout
	}
	return c.AgentUpdateTimeout
}

// agentRunIdleTimeout 是一次性运行（Codex / Cursor / OpenCode / WSL / SSH）的
// 「长时间无输出」上限。
//
// 流式 Claude 会话有自己的初始响应 / 回合空闲 / 工具结果三档超时，而这些一次性运行
// 此前完全没有运行级超时：CLI 卡住（既不输出、也不退出、也不报错）就会永久停在
// running，只能靠重启控制服务恢复。取值与 Claude 回合空闲超时同口径 —— 只要一直在
// 输出就会被不断续期，连续 30 分钟一句事件都没有才判定为卡死。
func (c Config) agentRunIdleTimeout() time.Duration {
	if c.AgentRunIdleTimeout <= 0 {
		return defaultAgentRunIdleTimeout
	}
	return c.AgentRunIdleTimeout
}

func durationFromEnv(name string, fallback time.Duration) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func positiveIntFromEnv(name string, fallback int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

// RunConfig 持久化的项目启动配置。
type RunConfig struct {
	WorkDir         string             `json:"workDir"`
	Command         string             `json:"command"`
	EnvVars         map[string]string  `json:"envVars"`
	ExecutionTarget RunExecutionTarget `json:"executionTarget"`
	// Commands 是这个项目保存的多条启动命令（见 project_run_commands.go）。
	Commands []RunCommand `json:"commands"`
	// SelectedCommandID 是上次选中的命令 ID；启动/重启默认跑它。
	SelectedCommandID string `json:"selectedCommandId"`
}

// RunStatusResponse 是 GET /status 的响应。
type RunStatusResponse struct {
	Status          RunStatus          `json:"status"`
	ExecutionTarget RunExecutionTarget `json:"executionTarget"`
	StartedAt       *time.Time         `json:"startedAt"`
	PID             *int               `json:"pid"`
	ExitCode        *int               `json:"exitCode"`
	// Command 是当前（或最近一次）运行实际执行的命令行文本。前端拿它跟保存的命令
	// 列表比对，就能回答"现在跑的是哪一条"。恒为 runner 里生效的那条，
	// 不会因为用户在页面上改了选中项而变化。
	Command    string     `json:"command,omitempty"`
	RecentLogs []LogEntry `json:"recentLogs"`
}

type Server struct {
	fileMoveReceipts   fileMoveReceipts
	db                 *sql.DB
	config             Config
	remoteCredentialMu sync.RWMutex
	remoteCloudURL     string
	remoteCloudToken   string
	remoteInstanceID   string
	// remoteAgentHeartbeatAt 是"最近一次听到本机 Agent 说话"的时刻（Unix 纳秒，0 = 从未）。
	// Agent 每 750ms 心跳一次、每次都打 /api/remote/overview，那个处理器只被 Agent 令牌
	// 放行（`/api/remote/overview` **不在** desktopPairingPaths 里，否则页面自己就能刷这个
	// 读数，这一档就永远是绿的），所以这里记到的就是本机 Agent 的心跳。电脑端远程控制页要
	// 回答"这台电脑还活着吗"，但 `ready` 只说明"凭据存在"——进程死了它照样是 true。
	//
	// ⚠️ 语义边界：心跳从 `agent.syncSnapshot` 发，而那条 ticker 长在 `runConnection` 里 ——
	// **只在 Agent 与云端连接建立期间才跑**。所以"心跳停"= Agent 没在跑**或**它连不上云端，
	// 页面文案不许咬定其中一种（见 features/remote/desktop-service.ts 的 stale 档）。
	//
	// 放在内存里而不是写库：心跳频率是 1.3 次/秒，落盘会把唯一的 SQLite 连接打满。
	remoteAgentHeartbeatAt atomic.Int64
	// remoteOutboxWake broadcasts "the remote outbox changed" to held long-poll
	// requests so the Agent learns about a new event immediately instead of on
	// its next poll tick.
	remoteOutboxWakeMu sync.Mutex
	remoteOutboxWake   *remoteOutboxWaker
	storageMu          sync.Mutex
	storageDBMu        sync.Mutex
	storageDB          *sql.DB
	// externalSessionsMu 保护终端原生会话列表的 60 秒缓存（docs/59）。
	externalSessionsMu    sync.Mutex
	externalSessionsCache map[string]externalSessionsCacheEntry
	// storageReclaiming 为真表示后台正在做一次性空间回收（VACUUM，会长时间独占唯一那条
	// SQLite 连接）。对外暴露在存储用量接口里，让设置页能说明"这段时间为什么卡"。
	storageReclaiming atomic.Bool
	// checkpointSweepDelay 是启动到开始快照维护（清理 + 遗留快照转换）之间的静默期。
	// 生产用 checkpointSweepStartDelay（2 分钟）；测试里置 0，否则一条用例要白等两分钟。
	checkpointSweepDelay time.Duration
	// checkpointCleanupWait 是清理阶段在静默期之外最多再等空闲的时间。
	// 生产用 checkpointCleanupIdleWait（8 分钟）；等不到也要做，避免持续有运行时饿死清理。
	checkpointCleanupWait time.Duration
	dataLock              *dataDirLock
	httpMu                sync.Mutex
	httpServer            *http.Server
	// paths 回答"某个工具现在该用哪个可执行文件"。原先这是 Config 里两个不可变字段，
	// 被直接读 18 处 —— 平台把工具装到自己的目录之后（托管 prefix 不在 PATH 上），
	// 那 18 处全都不会知道。所有取值一律经它（见 agent_paths.go）。
	paths *agentPathResolver
	// runtimes 负责托管 Node 运行时的版本清单、下载与校验（见 runtime_manager.go）。
	runtimes        *nodeRuntimeManager
	runner          AgentRunner
	codexRunner     AgentRunner
	codebuddyRunner AgentRunner
	qoderRunner     AgentRunner
	opencodeRunner  AgentRunner
	cursorRunner    AgentRunner
	windowsRunner   AgentRunner
	wslRunner       AgentRunner // Windows 服务端下跨到 WSL 侧的 runner；无 WSL 时为 nil
	wslDistro       string      // 探测到的默认 WSL 发行版名；空表示无 WSL
	wslHome         string      // WSL 内当前用户的 Linux home 路径
	// wslMu 保护 wslRunner/wslDistro/wslHome 三个字段。启动期在 New() 写一次，但
	// ensureWSLRunner 可能于请求期补注册并再次写入，须与并发读者（wslAgentRunner()、
	// discoverLocalSkillRoots、terminal.go 的 wslDistro 读取）错开。
	wslMu                         sync.RWMutex
	wslProbeMu                    sync.Mutex // 串行化 wsl-local 的补注册探测：同一时刻仅一个 wsl.exe 探测在执行
	wslProbeAt                    time.Time  // 最近一次补注册探测的完成时刻（失败后据此冷却节流，避免高频轮询反复拉起 wsl.exe）
	runnerRegistry                *runnerRegistry
	runnerMaintenanceMu           sync.Mutex
	runnerUpdating                map[runnerAgentKey]bool
	runnerMessageAdmissions       map[runnerAgentKey]int
	conversationMessageAdmissions map[string]*conversationMessageAdmission
	runnerUpdateExecuting         map[string]bool
	// modelCatalogMu 保护 Codex 模型目录的单条缓存。探测要拉起 CLI（WSL/SSH 还要跨端），
	// 而目录只随 CLI 版本变化，故按 runner+项目路径缓存一小段时间（见 conversation_models.go）。
	modelCatalogMu      sync.Mutex
	modelCatalogAt      time.Time
	modelCatalogKey     string
	modelCatalogOptions []AgentModelOption
	modelCatalogNote    string
	// agentReadingsMu 保护"这台机器上的工具状态"读数缓存（按 runnerID 一条），
	// agentUpdateChecksMu 保护"最新版本"读数缓存（按 runner+agent 一条）。
	// 两份都只活在内存里：它们是**读数**不是事实，重启后重新探一遍即可。
	// 两个 map 一律懒初始化（见 agent_readings.go）—— 测试夹具大量使用
	// `&Server{...}` 字面量，不能要求它们先建 map。
	agentReadingsMu sync.Mutex
	agentReadings   map[string]agentReading

	// 登录态读数缓存（按 runner+agent 一条，见 agent_auth.go）。与上面两份同一条
	// 纪律：只活在内存里、懒初始化（测试夹具大量使用 &Server{...} 字面量）。
	agentAuthMu      sync.Mutex
	agentAuths       map[agentAuthKey]agentAuthReading
	agentAuthFlights map[agentAuthKey]*agentAuthFlight
	// remoteAgentProbeActive keeps remote snapshots from piling up goroutines
	// that only wait on the same WSL/SSH probe round. A failed cold probe gets
	// a short retry delay so rendering its terminal state does not immediately
	// start the same expensive WSL/SSH probe again.
	remoteAgentProbeMu         sync.Mutex
	remoteAgentProbeActive     map[string]bool
	remoteAgentProbeRetryAfter map[string]time.Time
	agentUpdateChecksMu        sync.Mutex
	agentUpdateChecks          map[agentUpdateCheckKey]agentUpdateCheck
	// commandCatalogMu 保护按「项目 + 工具」分开的命令目录缓存（见 project_commands.go）。
	// 目录来自 CLI 的 init 事件，优先从真实运行采样，冷启动时才由 commandProbeMu
	// 串行地拉起一次探针进程。不能收成一个槽：Qoder 和 Claude 的命令名不是同一套。
	commandCatalogMu sync.Mutex
	commandCatalogs  map[string]*commandCatalogEntry
	commandProbeMu   sync.Mutex
	// 插件管理（见 plugin_manager.go）。插件清单来自 CLI 自己的 JSON 输出，是读数不是
	// 事实：按 runner+agent+项目路径缓存一小段时间，任何写操作立即失效。写操作本身
	// 串行化，避免两个请求同时改同一份 CLI 配置。map 一律懒初始化。
	pluginCacheMu sync.Mutex
	pluginCache   map[string]pluginCacheEntry
	// pluginCacheEpoch 在每次写操作后递增，防止写前发起的列表查询把旧结果写回缓存。
	pluginCacheEpoch   uint64
	pluginFlightMu     sync.Mutex
	pluginFlights      map[string]*pluginListFlight
	pluginMutationMu   sync.Mutex
	pluginCapsMu       sync.Mutex
	pluginCaps         map[string]pluginCapabilitiesCache
	projectLifecycleMu sync.Mutex
	// checkpointLocks 串行化同一会话上的快照类 git 操作（见 checkpoint.go 的 checkpointLockSet）。
	checkpointLocks checkpointLockSet
	// runFinalizations records checkpoint work after the execution has finished.
	// A separate mutex avoids taking mu while a finalization transaction is open.
	runFinalizationMu      sync.Mutex
	runFinalizations       map[string]string
	historyPruneRevision   atomic.Uint64
	sshMu                  sync.Mutex
	sshPrepare             func(context.Context, SSHConnection) (*sshRunner, RunnerMeta, error)
	runtimeCtx             context.Context
	runtimeStop            context.CancelFunc
	runWG                  sync.WaitGroup
	closeOnce              sync.Once
	upgrader               websocket.Upgrader
	mu                     sync.Mutex
	closing                bool
	websocketWG            sync.WaitGroup
	subscribers            map[string]map[*websocket.Conn]*subscriber
	cancels                map[string]context.CancelFunc
	runTokens              map[string]string
	runContexts            map[string]string
	profileAdmissions      *profileRevisionAdmissionGate
	profileSecrets         *profileSecretStore
	profileRunCancels      map[string]map[string]context.CancelFunc
	quotaLeaseStops        map[string]context.CancelFunc
	streamingSetups        map[string]*streamingSetup
	projectWorkspaceLeases map[string]*projectWorkspaceLease
	workspaceAdmissionMu   sync.Mutex
	workspaceScopes        map[string]workspaceScope
	workspaceOperations    map[string]workspaceOperation
	workspaceAdmissions    map[string]WorkspaceAdmission
	supervisionMu          sync.Mutex
	supervisionCompletions map[string]chan struct{}
	// 同一会话的目录保护记录（reserve/own/release/discard）在本进程内串行：释放、
	// 重新申请和准入都会改同一条以会话 ID 为键的记录。它不跨进程——共用同一数据
	// 目录的两个实例之间只靠日志文件锁保护每一次单独变更。
	supervisionGuardMu    sync.Mutex
	supervisionGuardLocks map[string]*supervisionGuardLock
	// 有删除留下的墓碑待清理（产物被占用、目录保护记录删不掉）。worker 只在置位时
	// 才去补做：平时每轮维护不为此多查一次库、不碰目录保护日志。
	supervisionCleanupPending atomic.Bool
	supervisionWG             sync.WaitGroup
	supervisionWorker         *supervisionWorker
	supervisionTargets        *supervisionTargetConnections
	workspaceGuardTargets     *supervisionTargetConnections
	gitIndexLocks             map[string]*sync.Mutex
	gitIndexActive            map[string]bool
	runWorkspaceReleases      map[string]func()
	nonStreamingLaunches      map[string]*nonStreamingRunLaunch
	stoppingQueuedRuns        map[string]struct{} // queued runs claimed by force-stop, protected by mu
	// stopDeadlines 是每轮"已经受理停止、但还没进终态"的兜底计时器（见 armStopDeadline）。
	// 它不是主路径：正常停止由终结事件 / 进程退出收尾；只有两者都没发生时才会到点强制收尾。
	stopDeadlines map[string]*time.Timer
	// forcedStopRuns 记录"被停止兜底强制收尾、但进程可能还没退出"的 run（runID → conversationID）。
	// 只用来阻止同一会话在旧进程还活着时再起新一轮；正常收尾不会进这张表。
	forcedStopRuns map[string]string
	// finishRetries 记录终态落库失败后的重试次数（最多 3 次），见 scheduleFinishRetry。
	finishRetries  map[string]int
	gitStateTokens map[string]gitStateToken
	sessions       map[string]*activeAgentSession
	sessionManager *conversationSessionManager
	sessionMu      sync.Mutex
	streamMu       sync.Mutex
	approvals      map[string]*approvalWaiter
	// asks 是按 askID 索引的待答提问；askBudgets 按会话记录当前 run 已用掉的提问次数
	// （见 ask.go 的 beginAsk：上限是让提问不比审批更廉价的护栏）。
	asks       map[string]*askWaiter
	askBudgets map[string]*askBudget
	// mcpAutoApprove 保存各会话本次运行生效的 MCP 自动放行模式（按 conversationID）。
	// hook handler 据此直接返回 allow，避免重建 pending（settings.permissions.allow 无效）。
	mcpAutoApprove map[string][]string
	// mcpOAuthFlows 保存进行中的远程 MCP OAuth 授权流程（按随机 state 索引）。
	// 流程本身不落盘：发起后由用户在浏览器完成授权，回调命中即写入 token 并清理。
	mcpOAuthFlows map[string]*mcpOAuthFlow
	// 串行化 OAuth 回调提交、取消与临时配置回收，网络请求在锁外执行。
	mcpOAuthLifecycleMu sync.Mutex
	// mcpWriteMu 串行化 MCP 配置写入与「删除项目时的 MCP 快照+删除」。
	// 删除项目要先把密文引用读出来、再在事务里删行；读到写之间若有并发编辑，
	// 会漏收新引用（永久残留）或误吊销刚改成全局的 server 的凭据。
	mcpWriteMu sync.Mutex
	// mcpLastInject 记录每个项目最近一次 MCP 注入快照，供 GET /api/projects/{id}/mcp/status。
	// 仅内存态：它是「当前运行了什么」的观测，不是用户配置。
	mcpLastInject          map[string]projectMCPStatus
	usageMu                sync.Mutex
	runUsage               map[string]*runUsageAccumulator
	runManagers            map[string]projectRunnerInterface
	runManagersMu          sync.RWMutex
	runLogSubscribers      map[string]map[*websocket.Conn]*runLogSubscriber
	runLogSubMu            sync.Mutex
	notificationSubs       map[*websocket.Conn]*notificationSubscriber
	notificationSubMu      sync.Mutex
	processStatusSubs      map[*websocket.Conn]*processStatusSubscriber
	processStatusSubMu     sync.Mutex
	processStatusSequences map[string]uint64
	processStatusEpoch     uint64
	stateEventSubs         map[*websocket.Conn]*stateEventSubscriber
	stateEventSubMu        sync.Mutex
	notificationMu         sync.Mutex
	remoteCommandWake      chan struct{}
	orchestrationMu        sync.Mutex
	orchestrationActive    map[string]bool
	orchestrationCancels   map[string]context.CancelFunc
	orchestrationDone      map[string]chan struct{}
	orchestrationWG        sync.WaitGroup
	orchestrationOwner     string
	insightMu              sync.Mutex
	insightActive          map[string]bool               // 键为 insightRunKey(projectID, kind)：扫描与复核各自独立占用
	insightCancels         map[string]context.CancelFunc // 同上；运行中的扫描/复核按项目+种类可取消
	insightWG              sync.WaitGroup
	// availabilityMu 保护 codexProbeCache：各 SSH runner / 跨端目标的 codex 连通性
	// 探测结果短 TTL 缓存。项目列表接口只读这里，绝不同步探测远端
	// （探测与列表解耦的来龙去脉见 project_availability.go）。
	availabilityMu  sync.Mutex
	codexProbeCache map[string]codexProbeCacheEntry
	// snapshotSkillsMu 保护 snapshotSkillsCache / snapshotSkillsLoading / snapshotSkillsRetry：
	// **快照专用**的技能列表短 TTL 缓存。
	// 技能扫描（尤其 SSH 远端的 find+cat、WSL 的 wsl.exe 调用）比一次 SQL 贵几个数量级，
	// 绝不能挂在快照响应路径上同步执行：一次慢扫描就会让 Agent 的 60 秒 HTTP 超时丢掉
	// 整份快照，云端状态（项目 running、任务、会话）随之长期停留在旧值。
	// 现在快照只读缓存并触发后台补扫；技能只在安装/卸载时变化，60 秒的陈旧窗口完全够用。
	// 桌面端的 listSkills 不经过这里，仍是实时扫描。
	snapshotSkillsMu      sync.Mutex
	snapshotSkillsCache   map[string]snapshotSkillsEntry
	snapshotSkillsLoading map[string]struct{}
	snapshotSkillsRetry   map[string]time.Time
	// snapshotSkillsFailures 记录连续失败次数，用于指数退避。持续失败的项目（SSH 不可达、
	// WSL 未启动）如果只按固定间隔重试，数量一多就会把 3 个扫描槽位长期占满。
	snapshotSkillsFailures map[string]int
	// snapshotSkillsScan 允许测试替换后台扫描实现；生产为 nil 时使用 discoverProjectSkills。
	snapshotSkillsScan func(context.Context, Project, string, skillView) ([]Skill, error)
	// snapshotSkillsScanSlots 限制后台补扫的并发数。缓存集中过期时一次快照会触发
	// 多个项目的扫描；没有上限，十几个 wsl.exe / SSH find+cat 会同时压上来。
	snapshotSkillsScanSlots chan struct{}
	conflictSuggestMu       sync.Mutex
	conflictSuggestions     map[string]*gitConflictSuggestion
	conflictSuggestActive   map[string]bool
	terminals               *terminalManager
}

// runnerAgentKey scopes CLI maintenance to one tool on one Runner.
type runnerAgentKey struct {
	runnerID string
	agentID  string
}

type subscriber struct {
	conn           *websocket.Conn
	send           chan []byte
	closeOnce      sync.Once
	closeFrameOnce sync.Once
}

func (sub *subscriber) close() {
	sub.closeOnce.Do(func() { close(sub.send) })
}

func (sub *subscriber) closeWithStatus(code int, reason string) {
	sub.close()
	sub.closeFrameOnce.Do(func() { initiateWebSocketClose(sub.conn, code, reason) })
}

const (
	conversationSubscriberQueueSize = 256
	conversationWriteTimeout        = 10 * time.Second
	runLogSubscriberQueueSize       = 512
	runLogWriteTimeout              = 10 * time.Second
)

type runLogSubscriber struct {
	conn           *websocket.Conn
	send           chan LogEntry
	closeOnce      sync.Once
	closeFrameOnce sync.Once
}

func (sub *runLogSubscriber) close() {
	sub.closeOnce.Do(func() { close(sub.send) })
}

func (sub *runLogSubscriber) closeWithStatus(code int, reason string) {
	sub.close()
	sub.closeFrameOnce.Do(func() { initiateWebSocketClose(sub.conn, code, reason) })
}

type approvalWaiter struct {
	runID          string
	conversationID string
	decision       chan string
}

type activeAgentSession struct {
	workspaceGuardRelease func()
	agent                 AgentSession
	approvalToken         string
	runnerID              string
	agentID               string
	config                conversationSessionConfig
	configSet             bool
	activeRunID           string
	stopping              bool
	// stoppingSince 是进入 stopping 的时刻，由 markStopping 维护。它是 watcher
	// 判断"进程迟迟不退出"的唯一依据：没有它，任何一次杀不掉的进程都会让这条
	// 会话永远停在 stopping（见 waitForStreamingSessionExit）。
	stoppingSince time.Time
	runIDs        map[string]struct{}
	lastUsedAt    time.Time
	// mcpCleanup 释放本次会话落盘的 MCP 运行时配置（会话结束时调用）。
	mcpCleanup func()
}

// markStopping 把会话标记为正在退役并记录起始时刻。调用方必须持有 Server.mu。
// 重复调用不会刷新起始时刻：停止是一个状态，不是一个可以续期的动作。
func (session *activeAgentSession) markStopping() {
	if session.stopping {
		return
	}
	session.stopping = true
	session.stoppingSince = time.Now()
}

// logStoppingRejection 记录一次因为会话正在停止而被拒绝的准入。这类拒绝以前完全
// 静默，排查时只能靠重启前后对比去猜；带上"已经停了多久"，一眼就能看出进程是不是
// 卡住不退（正常退役只需秒级，卡住的会一直增长到 exitGrace 被兜底释放）。
func logStoppingRejection(stage, conversationID string, stoppingSince time.Time) {
	if stoppingSince.IsZero() {
		log.Printf("conversation %s: rejecting %s: native agent session is stopping", conversationID, stage)
		return
	}
	log.Printf("conversation %s: rejecting %s: native agent session has been stopping for %s", conversationID, stage, time.Since(stoppingSince).Round(time.Second))
}

// streamingSetup closes the gap between committing a streaming Run and
// admitting its first prompt to the persistent agent session. It is guarded
// by Server.mu.
type streamingSetup struct {
	cancelled   bool
	session     *activeAgentSession
	ownsSession bool
}

// nonStreamingRunLaunch keeps the process-only data needed to start a Run
// after an earlier turn in the same conversation has finished. The Run and
// user message themselves are already durable before this is recorded.
type nonStreamingRunLaunch struct {
	runner       AgentRunner
	conversation Conversation
	profile      *AgentRuntimeProfile
	runnerID     string
	projectPath  string
	prompt       string
}

type projectWorkspaceLease struct {
	owner   string
	holders int
	// teardown 表示项目删除已经加入这个租约。AI 运行之间可以共享租约，此时
	// owner 仍是第一个持有者（通常是 AI），光看 owner 无法知道删除正在进行；
	// Git / 文件等改写操作必须据此拒绝，否则会与删除过程中的 worktree 清理竞态。
	teardown bool
}

// projectWorkspaceOccupiedError keeps the lease owner out of the user-facing
// message while preserving a stable, actionable reason for API clients.
type projectWorkspaceOccupiedError struct {
	owner string
}

func (err *projectWorkspaceOccupiedError) Error() string {
	return "project workspace is occupied by another run or Git operation"
}

type Project struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Path        string `json:"-"`
	PathDisplay string `json:"pathDisplay"`
	FullPath    string `json:"fullPath"`
	Runner      string `json:"runner"`
	RunnerID    string `json:"runnerId"`
	Environment string `json:"environment"`
	// LocalRunner 表示项目跑在**服务端本机**的 runner 上（isLocalRunnerID：Windows
	// 服务端为 ""/windows-local，其余平台为 ""/wsl-local）。前端不能自己按 runner id
	// 拼这个判据——那是按平台的，Windows 服务端上的 wsl-local 项目会被误判成"本机"，
	// 而自动编排在派发时只认本机 runner（orchestration.go 的派发前置检查）。
	LocalRunner bool      `json:"localRunner"`
	GitBranch   string    `json:"gitBranch"`
	ClaudeReady bool      `json:"claudeReady"`
	CodexReady  bool      `json:"codexReady"`
	AgentReady  bool      `json:"agentReady"`
	CreatedAt   time.Time `json:"createdAt"`
	// DefaultProfileID is the agent profile applied to new conversations when no
	// explicit profile is requested, letting a project ride one credential.
	DefaultProfileID string `json:"defaultProfileId"`
}

type Conversation struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	// ClaudeSessionID is retained for clients and databases created before the
	// agent-neutral session migration. New execution code uses AgentSessionID.
	ClaudeSessionID             string `json:"claudeSessionId,omitempty"`
	AgentID                     string `json:"agentId"`
	AgentSessionID              string `json:"agentSessionId"`
	AgentRuntimeID              string `json:"agentRuntimeId"`
	AgentProfileRevisionID      string `json:"agentProfileRevisionId,omitempty"`
	ProjectAgentRouteRevisionID string `json:"projectAgentRouteRevisionId,omitempty"`
	ExecutionPolicy             string `json:"executionPolicy"`
	Status                      string `json:"status"`
	PermissionMode              string `json:"permissionMode"`
	// ModelOverride 是会话级模型覆盖（如 "opus"、"gpt-5.5"）。空串表示跟随项目
	// 配置（agent profile 的 model）或 CLI 自己的默认模型。它只影响 CLI 参数
	// --model / -c model=，不参与凭据注入。
	ModelOverride     string    `json:"modelOverride,omitempty"`
	Title             string    `json:"title"`
	Preview           string    `json:"preview,omitempty"`
	LastActivityAt    time.Time `json:"lastActivityAt"`
	ClaudeInitialized bool      `json:"-"`
	AgentInitialized  bool      `json:"-"`
	IsCurrent         bool      `json:"isCurrent"`
	IsOrchestration   bool      `json:"isOrchestration,omitempty"`
	CreatedAt         time.Time `json:"createdAt"`
	// Handoff only marks an internal context-transfer run. It is never stored
	// or sent to clients, and lets the runner exclude project MCP tools.
	Handoff bool `json:"-"`
	// PendingContextRebuild 为真表示"原生 CLI 会话已被重置，下一轮要把保留的对话历史
	// 重新喂回去"（会话回退到某个节点后由 rewindConversation 置位，喂完即清）。
	PendingContextRebuild bool `json:"-"`
	// ImportSourcePath 非空表示该会话是从终端原生 transcript 认领来的（docs/59）。
	// 路径只留在服务端：对外只暴露布尔标记，避免把本机用户名/目录结构带给所有客户端。
	ImportSourcePath string `json:"-"`
	Imported         bool   `json:"imported,omitempty"`
}

// recentConversations 返回结构：内嵌 Conversation 全部摘要字段并追加所属项目名。
type RecentConversation struct {
	Conversation
	ProjectName string `json:"projectName"`
}

// ConversationWorkspace is an immutable conversation reference to an
// execution directory. Multiple conversations may reference the same
// physical path; cleanup therefore checks live references before deleting it.
type ConversationWorkspace struct {
	ID             string     `json:"id"`
	ConversationID string     `json:"conversationId"`
	Generation     int        `json:"generation"`
	Mode           string     `json:"mode"`
	Path           string     `json:"path"`
	Branch         string     `json:"branch,omitempty"`
	BaseRevision   string     `json:"baseRevision,omitempty"`
	State          string     `json:"state"`
	Active         bool       `json:"active"`
	CreatedAt      time.Time  `json:"createdAt"`
	ArchivedAt     *time.Time `json:"archivedAt,omitempty"`
}

type runWorkspaceSnapshot struct {
	ID           string
	Path         string
	Branch       string
	BaseRevision string
}

type Message struct {
	ID              string              `json:"id"`
	ConversationID  string              `json:"conversationId"`
	RunID           string              `json:"runId,omitempty"`
	Role            string              `json:"role"`
	Content         string              `json:"content"`
	Attachments     []MessageAttachment `json:"attachments,omitempty"`
	ClientRequestID string              `json:"clientRequestId"`
	ParentToolUseID string              `json:"parentToolUseId,omitempty"`
	CreatedAt       time.Time           `json:"createdAt"`
}

type Shortcut struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Description   string    `json:"description"`
	Kind          string    `json:"kind"`
	Template      string    `json:"template"`
	Scope         string    `json:"scope"`
	DefaultAction string    `json:"defaultAction"`
	GroupName     string    `json:"groupName"`
	Pinned        bool      `json:"pinned"`
	Enabled       bool      `json:"enabled"`
	SortOrder     int       `json:"sortOrder"`
	ProjectIDs    []string  `json:"projectIds"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type ShortcutRun struct {
	ID              string     `json:"id"`
	ShortcutID      string     `json:"shortcutId"`
	ConversationID  string     `json:"conversationId"`
	RunID           string     `json:"runId"`
	RenderedContent string     `json:"renderedContent"`
	Action          string     `json:"action"`
	Status          string     `json:"status"`
	CreatedAt       time.Time  `json:"createdAt"`
	CompletedAt     *time.Time `json:"completedAt,omitempty"`
}

type runStartRecord struct {
	Shortcut        *ShortcutRun
	Task            *TaskRun
	Scheduled       *ScheduledTaskRun
	Handoff         *conversationHandoffRun
	WorktreePath    string
	ExecutionSource taskExecutionSource
}

type conversationHandoffRun struct{ ID string }

type Event struct {
	ID             string          `json:"id"`
	ConversationID string          `json:"conversationId"`
	RunID          string          `json:"runId"`
	Type           string          `json:"type"`
	Payload        json.RawMessage `json:"payload"`
	CreatedAt      time.Time       `json:"createdAt"`
}

// conversationPageCursor keeps independent positions for the two persisted
// streams. A timestamp alone is not enough because SQLite permits multiple
// records with the same created_at value.
type conversationPageCursor struct {
	Message *conversationPagePosition `json:"message,omitempty"`
	Event   *conversationPagePosition `json:"event,omitempty"`
}

type conversationListCursor struct {
	IsCurrent      bool      `json:"isCurrent"`
	LastActivityAt time.Time `json:"lastActivityAt"`
	ID             string    `json:"id"`
}

type conversationListPage struct {
	Items      []Conversation `json:"items"`
	NextCursor string         `json:"nextCursor"`
}

type conversationPagePosition struct {
	CreatedAt time.Time `json:"createdAt"`
	ID        string    `json:"id"`
}

const (
	maxConversationActivityCursors = 12
	conversationActivityEventLimit = 50
)

// conversationActivityRequest is bounded to the tabs open in one browser
// window. Full history is still read from getConversation when a tab activates.
type conversationActivityRequest struct {
	Cursors []conversationActivityCursor `json:"cursors"`
}

type conversationActivityCursor struct {
	ConversationID string                    `json:"conversationId"`
	After          *conversationPagePosition `json:"after,omitempty"`
}

type conversationActivityItem struct {
	ConversationID string                    `json:"conversationId"`
	Events         []Event                   `json:"events"`
	LatestPosition *conversationPagePosition `json:"latestPosition,omitempty"`
	Truncated      bool                      `json:"truncated"`
}

type conversationActivityResponse struct {
	Conversations          []conversationActivityItem `json:"conversations"`
	MissingConversationIDs []string                   `json:"missingConversationIds"`
}

func decodeConversationPageCursor(raw string) (conversationPageCursor, error) {
	if raw == "" {
		return conversationPageCursor{}, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return conversationPageCursor{}, errors.New("cursor is invalid")
	}
	var cursor conversationPageCursor
	if err := json.Unmarshal(decoded, &cursor); err != nil {
		return conversationPageCursor{}, errors.New("cursor is invalid")
	}
	for _, position := range []*conversationPagePosition{cursor.Message, cursor.Event} {
		if position != nil && (position.ID == "" || position.CreatedAt.IsZero()) {
			return conversationPageCursor{}, errors.New("cursor is invalid")
		}
	}
	return cursor, nil
}

func encodeConversationPageCursor(cursor conversationPageCursor) string {
	if cursor.Message == nil && cursor.Event == nil {
		return ""
	}
	encoded, err := json.Marshal(cursor)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(encoded)
}

func decodeConversationListCursor(raw string) (conversationListCursor, error) {
	if raw == "" {
		return conversationListCursor{}, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return conversationListCursor{}, errors.New("cursor is invalid")
	}
	var cursor conversationListCursor
	if err := json.Unmarshal(decoded, &cursor); err != nil || cursor.ID == "" || cursor.LastActivityAt.IsZero() {
		return conversationListCursor{}, errors.New("cursor is invalid")
	}
	return cursor, nil
}

func encodeConversationListCursor(cursor conversationListCursor) string {
	encoded, err := json.Marshal(cursor)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(encoded)
}

func New(ctx context.Context, config Config) (*Server, error) {
	return NewWithRunner(ctx, config, nil)
}

// NewWithRunner allows future AI CLIs to reuse the project and conversation services.
// A nil runner selects the built-in Claude Code CLI implementation.
func NewWithRunner(ctx context.Context, config Config, runner AgentRunner) (*Server, error) {
	if config.DataDir != "" {
		dataDir, err := filepath.Abs(config.DataDir)
		if err != nil {
			return nil, fmt.Errorf("resolve data directory: %w", err)
		}
		config.DataDir = dataDir
		if config.DatabasePath == "" {
			config.DatabasePath = filepath.Join(dataDir, "data", "milevia.db")
		}
	}
	if config.DatabasePath == "" {
		return nil, errors.New("database path is required")
	}
	var dataLock *dataDirLock
	if config.DataDir != "" {
		var err error
		dataLock, err = acquireDataDirLock(config.DataDir)
		if err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(config.DatabasePath), 0o755); err != nil {
		_ = dataLock.close()
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	// SQLite 的 busy_timeout / journal_mode 是连接级 SQLite pragma，并非文件持久化。旧实现只在
	// 初始化时手写 pragma，且 go-sqlite3 对重建连接也只会回落到它自己的默认 5000ms。在"单连接
	// 池 + WAL"下所有写是串行的，一次下发事务里会夹带 SSH/Codex 就绪探测等可达十余秒的外部
	// I/O（sshRunner.Ready 探活上限 15s），持锁窗口被拉得很长；这期间任何并发写排队超过
	// busy_timeout 即被拒，抛出 "database is locked"。把参数放进 DSN，让每条连接上任一写
	// 都有充足的等待窗口，避免瞬时/中长锁碰撞被直接转成 500。本机唯一写入端是 control-server
	// （单连接池），busy_timeout 只影响同进程内复用唯一连接排队时的等待上限，不引入跨进程阻塞。
	dsn := sqliteDSNWithConnectionPragmas(config.DatabasePath)
	pool, err := sql.Open("sqlite3", dsn)
	if err != nil {
		_ = dataLock.close()
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	pool.SetMaxOpenConns(1)
	// foreign_keys 需要 go-sqlite3 编译期 build tag 才能在 DSN 中被解析，故仍守在此处
	// pragma（未随 DSN 走）；它在迁移后的常规操作里主要约束关联删除的一致性，由本服务的
	// 单连接长期持有，不会因连接重建而丢失正确性。busy_timeout 已由 DSN 覆盖，不再重复。
	if _, err := pool.ExecContext(ctx, `pragma foreign_keys=on`); err != nil {
		pool.Close()
		_ = dataLock.close()
		return nil, fmt.Errorf("configure SQLite: %w", err)
	}
	// 解析器在 runner 之前建好并注入：runner 只在启动时构造一次，之后再改 Config
	// 是没用的（Config 按值复制）。
	paths := newAgentPathResolver(config)
	if runner == nil {
		approvalHook, err := filepath.Abs(config.ApprovalHook)
		if err != nil {
			pool.Close()
			_ = dataLock.close()
			return nil, fmt.Errorf("resolve approval hook: %w", err)
		}
		if info, err := os.Stat(approvalHook); err != nil || info.IsDir() {
			pool.Close()
			_ = dataLock.close()
			return nil, fmt.Errorf("approval hook is unavailable: %s", approvalHook)
		}
		config.ApprovalHook = approvalHook
		runner = newClaudeCLIRunner(config, paths)
	}
	codexRunner := newCodexCLIRunner(config, paths)
	codebuddyRunner := newCodebuddyManageRunner(config, paths)
	qoderRunner := newQoderManageRunner(config, paths)
	opencodeRunner := newOpenCodeManageRunner(config, paths)
	cursorRunner := newCursorCLIRunner(config, paths)
	runtimeCtx, runtimeStop := context.WithCancel(context.Background())
	s := &Server{db: pool, config: config, paths: paths, runtimes: newNodeRuntimeManager(), dataLock: dataLock, runner: runner, codexRunner: codexRunner, codebuddyRunner: codebuddyRunner, qoderRunner: qoderRunner, opencodeRunner: opencodeRunner, cursorRunner: cursorRunner, runnerRegistry: newRunnerRegistry(), runnerUpdating: map[runnerAgentKey]bool{}, runnerUpdateExecuting: map[string]bool{}, runtimeCtx: runtimeCtx, runtimeStop: runtimeStop, subscribers: map[string]map[*websocket.Conn]*subscriber{}, cancels: map[string]context.CancelFunc{}, runTokens: map[string]string{}, runContexts: map[string]string{}, profileAdmissions: newProfileRevisionAdmissionGate(), profileRunCancels: map[string]map[string]context.CancelFunc{}, quotaLeaseStops: map[string]context.CancelFunc{}, streamingSetups: map[string]*streamingSetup{}, projectWorkspaceLeases: map[string]*projectWorkspaceLease{}, gitIndexLocks: map[string]*sync.Mutex{}, runWorkspaceReleases: map[string]func(){}, nonStreamingLaunches: map[string]*nonStreamingRunLaunch{}, gitStateTokens: map[string]gitStateToken{}, sessions: map[string]*activeAgentSession{}, approvals: map[string]*approvalWaiter{}, asks: map[string]*askWaiter{}, askBudgets: map[string]*askBudget{}, mcpAutoApprove: map[string][]string{}, mcpOAuthFlows: map[string]*mcpOAuthFlow{}, mcpLastInject: map[string]projectMCPStatus{}, runUsage: map[string]*runUsageAccumulator{}, runManagers: map[string]projectRunnerInterface{}, runLogSubscribers: map[string]map[*websocket.Conn]*runLogSubscriber{}, notificationSubs: map[*websocket.Conn]*notificationSubscriber{}, processStatusSubs: map[*websocket.Conn]*processStatusSubscriber{}, processStatusSequences: map[string]uint64{}, processStatusEpoch: uint64(time.Now().UnixMicro()), stateEventSubs: map[*websocket.Conn]*stateEventSubscriber{}, orchestrationActive: map[string]bool{}, orchestrationCancels: map[string]context.CancelFunc{}, orchestrationDone: map[string]chan struct{}{}, orchestrationOwner: uuid.NewString(), insightActive: map[string]bool{}, insightCancels: map[string]context.CancelFunc{}, codexProbeCache: map[string]codexProbeCacheEntry{}, conflictSuggestions: map[string]*gitConflictSuggestion{}, conflictSuggestActive: map[string]bool{}}
	s.historyPruneRevision.Store(uint64(time.Now().UnixNano()))
	s.checkpointSweepDelay = checkpointSweepStartDelay
	s.checkpointCleanupWait = checkpointCleanupIdleWait
	s.sessionManager = newConversationSessionManager(s)
	s.remoteCommandWake = make(chan struct{}, 1)
	s.terminals = newTerminalManager(s)
	s.upgrader.CheckOrigin = func(r *http.Request) bool { return s.allowedOrigin(r.Header.Get("Origin")) }
	if config.SessionToken != "" {
		s.upgrader.Subprotocols = []string{s.websocketSessionProtocol()}
	}
	keyPath := filepath.Join(config.DataDir, "profile-master.key")
	if keyPath == filepath.Join("", "profile-master.key") {
		keyPath = filepath.Join(filepath.Dir(config.DatabasePath), "profile-master.key")
	}
	if manager, err := newProfileSecretStore(pool, keyPath); err != nil {
		runtimeStop()
		pool.Close()
		_ = dataLock.close()
		return nil, fmt.Errorf("initialize managed credential store: %w", err)
	} else {
		s.profileSecrets = manager
	}
	if err := s.migrate(ctx); err != nil {
		runtimeStop()
		pool.Close()
		_ = dataLock.close()
		return nil, err
	}
	if err := s.recoverWorkspaceAdmissions(ctx); err != nil {
		runtimeStop()
		pool.Close()
		_ = dataLock.close()
		return nil, fmt.Errorf("restore workspace admission protection: %w", err)
	}
	if err := s.recoverSupervisionSessions(ctx, time.Now().UTC()); err != nil {
		runtimeStop()
		pool.Close()
		_ = dataLock.close()
		return nil, fmt.Errorf("restore supervision state: %w", err)
	}
	// 上次删除若在“删库”与“删产物文件”之间中断，这里补做清理。失败不阻断启动：
	// 墓碑留着，下次启动再试。
	if err := s.sweepSupervisionDeletedSessions(ctx); err != nil {
		log.Printf("[supervision] 补做已删除会话的产物清理失败：%v", err)
		s.supervisionCleanupPending.Store(true)
	}
	// 把登记表里的实测路径载入解析器。顺序在 migrate 之后：表是 migrate 建的。
	// 载入失败不阻断启动（解析器还有 PATH 与平台兜底两级），但要如实记下来，
	// 否则"装过的东西忽然找不到了"会没有任何线索。
	if recorded, err := s.loadAgentInstallations(ctx, s.localRunnerID()); err != nil {
		log.Printf("[agents] 读取安装登记表失败，本次启动将回落到 PATH 查找：%v", err)
	} else {
		s.paths.load(recorded)
	}
	if err := s.recoverInterruptedRuns(ctx); err != nil {
		runtimeStop()
		pool.Close()
		_ = dataLock.close()
		return nil, err
	}
	if err := s.recoverInterruptedConversationHandoffs(ctx); err != nil {
		runtimeStop()
		pool.Close()
		_ = dataLock.close()
		return nil, err
	}
	s.reconcilePendingAsks(ctx)
	s.startRemoteCommandWorker()
	// 清理上次异常退出遗留的 MCP 运行时临时配置（正常路径由 defer 删除）。
	s.cleanupStaleMCPRuntimeFiles()
	go s.cleanupPendingMCPOAuthLoop(s.runtimeCtx)
	if err := s.recoverInterruptedScheduledTasks(ctx); err != nil {
		runtimeStop()
		pool.Close()
		_ = dataLock.close()
		return nil, err
	}
	if err := s.skipMissedScheduledTasks(ctx, time.Now().UTC()); err != nil {
		runtimeStop()
		pool.Close()
		_ = dataLock.close()
		return nil, err
	}
	if err := s.recoverGitOperations(ctx); err != nil {
		runtimeStop()
		pool.Close()
		_ = dataLock.close()
		return nil, err
	}
	// Register the native local runner for this server platform.
	s.runnerRegistry.register(s.localRunnerID(), runner, s.localRunnerMeta())
	// Windows 服务端：额外探测 WSL 并注册 wsl-local runner，使 Windows 桌面端可加载
	// WSL 内的项目目录（UNC 路径），加载后 AI 经 wsl.exe 在 WSL 侧执行。无 WSL / 探测
	// 失败时仅记日志跳过，绝不影响 windows-local（其注册在上行）。启动期 WSL 冷启动可能
	// 超过探测超时而失败——此时 wsl-local 缺失，由 ensureWSLRunner 在后续请求中按需补注册。
	if runtime.GOOS == "windows" && !s.config.DisableWSLProbe {
		if err := s.registerWSLRunner(ctx); err != nil {
			log.Printf("[wsl] wsl-local not registered at startup, will lazy-register on demand: %v", err)
		}
	}
	// Recover previously-connected SSH connections (failures are non-fatal).
	if err := s.recoverSSHConnections(ctx); err != nil {
		log.Printf("[ssh] failed to recover SSH connections: %v", err)
	}
	s.recoverOrchestration(ctx)
	s.startScheduledTaskLoop()
	s.sessionManager.start()
	if !s.config.DisableSupervisionWorker {
		s.startSupervisionWorkerLoop()
	}
	return s, nil
}

func sqliteDSNWithConnectionPragmas(dsn string) string {
	const parameters = "_busy_timeout=30000&_journal_mode=WAL"
	if !strings.Contains(dsn, "?") {
		return dsn + "?" + parameters
	}
	if strings.HasSuffix(dsn, "?") || strings.HasSuffix(dsn, "&") {
		return dsn + parameters
	}
	return dsn + "&" + parameters
}

func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.httpMu.Lock()
		s.mu.Lock()
		s.closing = true
		cancels := make([]context.CancelFunc, 0, len(s.cancels))
		runIDs := make([]string, 0, len(s.cancels))
		sessions := make([]AgentSession, 0, len(s.sessions))
		for runID, cancel := range s.cancels {
			cancels = append(cancels, cancel)
			runIDs = append(runIDs, runID)
		}
		for _, session := range s.sessions {
			session.markStopping()
			sessions = append(sessions, session.agent)
		}
		s.mu.Unlock()
		httpServer := s.httpServer
		s.httpMu.Unlock()
		// Upgraded connections are not regular HTTP requests. Notify them before
		// closing the listener so clients and the Vite proxy receive a WebSocket
		// close frame instead of a TCP reset.
		s.closeAllConversationSubscribers()
		s.closeAllRunLogSubscribers()
		s.closeAllNotificationSubscribers()
		s.closeAllProcessStatusSubscribers()
		s.closeAllStateEventSubscribers()
		if s.terminals != nil {
			s.terminals.closeAll()
		}
		s.waitForWebSocketSubscriptions()
		if httpServer != nil {
			_ = httpServer.Close()
		}
		s.runtimeStop()
		s.closeSupervisionTargetConnections()
		for _, cancel := range cancels {
			cancel()
		}
		for _, session := range sessions {
			session.Stop()
		}
		// 与 worker 的 Add 共用 gate；数据库关闭前等待托管进程和领域事实收口。
		s.supervisionMu.Lock()
		s.supervisionMu.Unlock()
		s.supervisionWG.Wait()
		// 长驻登录进程（Qoder）也要收掉：Windows 上父进程退出不会带走子进程，
		// 留下一个还在等浏览器授权的 node 进程，既占资源又会让下一次登录撞上
		// "已经有一次在进行中"的假象。
		if stopper, ok := s.qoderRunner.(loginProcessStopper); ok {
			stopper.stopLogin()
		}
		if stopper, ok := s.cursorRunner.(loginProcessStopper); ok {
			stopper.stopLogin()
		}
		// No new orchestration worker may start once closing is set. Wait for
		// existing workers before releasing their fenced leases to another server.
		s.orchestrationMu.Lock()
		s.orchestrationMu.Unlock()
		s.orchestrationWG.Wait()
		s.releaseOrchestrationLeases()
		// 与 orchestration 同理：先取 insightMu 与请求侧的 Add(1) 建立次序，
		// 再 Wait 以避免 WaitGroup 在计数为 0 时 Add/Wait 竞态。
		s.insightMu.Lock()
		s.insightMu.Unlock()
		s.insightWG.Wait()
		for _, runID := range runIDs {
			s.resolveRunApprovals(runID, "deny")
		}
		s.runManagersMu.RLock()
		runners := make([]projectRunnerInterface, 0, len(s.runManagers))
		for _, runner := range s.runManagers {
			runners = append(runners, runner)
		}
		s.runManagersMu.RUnlock()
		for _, runner := range runners {
			runner.Stop()
		}
		for _, runner := range s.runnerRegistry.all() {
			if sshR, ok := runner.(*sshRunner); ok {
				_ = sshR.client.close()
			}
		}
		s.runWG.Wait()
		s.storageDBMu.Lock()
		if s.storageDB != nil {
			_ = s.storageDB.Close()
			s.storageDB = nil
		}
		s.storageDBMu.Unlock()
		_ = s.db.Close()
		_ = s.dataLock.close()
	})
}

func (s *Server) Listen(addr string) error {
	return s.ListenWithReady(addr, nil)
}

// ListenWithReady invokes ready after the TCP listener owns its assigned port.
// It is used by the desktop sidecar launcher to discover a random loopback port.
func (s *Server) ListenWithReady(addr string, ready func(string)) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.ServeListener(listener, ready)
}

// ServeListener serves an already-bound listener. Desktop startup uses it to
// discover the assigned random port before runners receive their ControlURL.
func (s *Server) ServeListener(listener net.Listener, ready func(string)) error {
	s.httpMu.Lock()
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		s.httpMu.Unlock()
		_ = listener.Close()
		return nil
	}
	if s.httpServer != nil {
		s.mu.Unlock()
		s.httpMu.Unlock()
		_ = listener.Close()
		return errors.New("HTTP server is already listening")
	}
	httpServer := s.newHTTPServer()
	s.httpServer = httpServer
	s.mu.Unlock()
	s.httpMu.Unlock()

	listenURL := "http://" + listener.Addr().String()
	if err := s.dataLock.writeState(fmt.Sprintf("pid=%d\nstarted_at=%s\napi_base=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano), listenURL)); err != nil {
		log.Printf("write data directory lock state: %v", err)
	}
	if s.config.DataDir != "" {
		endpointPath := filepath.Join(s.config.DataDir, "milevia.endpoint")
		if err := os.WriteFile(endpointPath, []byte(listenURL+"\n"), 0o600); err != nil {
			log.Printf("write control endpoint: %v", err)
		}
	}
	serveResult := make(chan error, 1)
	go func() { serveResult <- httpServer.Serve(listener) }()
	if ready != nil {
		deadline := time.Now().Add(2 * time.Second)
		for {
			connection, dialErr := net.DialTimeout("tcp", listener.Addr().String(), 50*time.Millisecond)
			if dialErr == nil {
				_ = connection.Close()
				break
			}
			if time.Now().After(deadline) {
				log.Printf("control server accept loop did not become ready before timeout: %v", dialErr)
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		ready(listenURL)
	}
	err := <-serveResult
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) newHTTPServer() *http.Server {
	// WebSocket connections are hijacked by Gorilla and have their own
	// heartbeat/deadline policy. The subscription handlers replace the initial
	// read deadline immediately after upgrading the connection.
	return &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		IdleTimeout:       httpIdleTimeout,
		MaxHeaderBytes:    maxHTTPHeaderBytes,
	}
}

// slowRequestLogger 记录长时间未返回的 HTTP 请求（含仍卡住、尚未返回的）。
// 服务端没有 WriteTimeout，handler 理论上可以无限挂起；这类在途检测能在请求
// 还卡着的时候把端点名打到 stderr（桌面 dev 会回显 [control-server]），用于
// 定位前端"控制服务未在 15 秒内响应"类超时的真实慢端点。
// WebSocket 升级请求 hijack 后生命周期等于整条连接，天然长命，跳过；OPTIONS
// 是 CORS 预检，也跳过；长轮询是刻意挂起，同样跳过——否则 Agent 的 outbox 拉取
// 每 20 秒就会刷两条"慢请求"，把真正需要它报警的端点淹掉。
// longPollRequest reports whether the request is held open on purpose. The
// Agent's outbox poll waits for a change by design, so how long it takes says
// nothing about server health and must not be reported as a slow endpoint.
func longPollRequest(r *http.Request) bool {
	return r.URL.Path == "/api/remote/outbox" && r.URL.Query().Get("wait") != ""
}

func (s *Server) slowRequestLogger(next http.Handler) http.Handler {
	threshold := durationFromEnv("MILEVIA_SLOW_REQUEST_LOG", defaultSlowRequestLogThreshold)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions || websocket.IsWebSocketUpgrade(r) || longPollRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		requestID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if requestID == "" || len(requestID) > 128 || strings.ContainsAny(requestID, "\r\n") {
			requestID = uuid.NewString()
		}
		w.Header().Set("X-Request-ID", requestID)
		response := &requestLogResponseWriter{ResponseWriter: w}
		started := time.Now()
		finished := make(chan struct{})
		defer close(finished)
		go func() {
			timer := time.NewTimer(threshold)
			defer timer.Stop()
			select {
			case <-finished:
			case <-timer.C:
				stats := s.db.Stats()
				log.Printf("[request] id=%s phase=slow method=%s path=%s project=%s conversation=%s elapsed_ms=%d db_wait_count=%d db_wait_ms=%d",
					requestID, r.Method, r.URL.EscapedPath(), chi.URLParam(r, "projectID"), chi.URLParam(r, "conversationID"), time.Since(started).Milliseconds(), stats.WaitCount, stats.WaitDuration.Milliseconds())
			}
		}()
		next.ServeHTTP(response, r)
		if elapsed := time.Since(started); elapsed >= threshold || response.status >= http.StatusBadRequest {
			status := response.status
			if status == 0 {
				status = http.StatusOK
			}
			stats := s.db.Stats()
			phase := "complete"
			if status >= http.StatusBadRequest {
				phase = "error"
			}
			log.Printf("[request] id=%s phase=%s method=%s path=%s status=%d project=%s conversation=%s elapsed_ms=%d db_wait_count=%d db_wait_ms=%d",
				requestID, phase, r.Method, r.URL.EscapedPath(), status, chi.URLParam(r, "projectID"), chi.URLParam(r, "conversationID"), elapsed.Milliseconds(), stats.WaitCount, stats.WaitDuration.Milliseconds())
		}
	})
}

// detachWriteContext 让**写操作**不因为客户端挂断而中止。
//
// ── 为什么 ─────────────────────────────────────────────────────────────────
//
// 客户端断开（关页面、切走、浏览器自己的超时 abort）时，net/http 会取消
// `Request.Context()`。于是正在跑的 `git push`、npm 安装、终端起进程会在服务端被
// **杀掉**，而工作区里留下的是半成品 —— 用户看到的是"失败"，实际是"被中止了"。
// 这不是误报，是真失败，而且是最坏的一种：它把一个用户没打算取消的操作变成了中断。
//
// 这条道理本项目早就认过：docs/42 §19.2 B「installRuntime 用 r.Context() 且无超时 ⇒
// 关页面就取消远端安装（在那边留下半装文件）」，当时的修法是改用 s.runtimeCtx。
// 本次把它从"某一个 handler"推广成一条**写操作的统一规则** —— 否则每加一个会跑外部
// 进程的 handler，都要再有人想起来一次。
//
// ── 边界（四条，都有具体反例，不是洁癖）──────────────────────────────────
//
//  1. **只动非幂等方法**。GET 里混着长轮询（`/api/remote/outbox?wait=`）与文件下载，
//     它们的生命周期**本来就等于**连接 —— 客户端走了它们就该结束，脱开只会留下
//     一堆没人要的 goroutine。
//  2. **不动 `/api/internal/`**。`POST /api/internal/approvals/wait`（waitForApproval）
//     是刻意挂在连接上的 5 分钟长轮询，"客户端断开 → deny"正是它的语义：审批钩子
//     进程一死，那次工具调用就该被判拒绝。脱开它会让被取消的会话永远挂着等待。
//  3. **跳过 WebSocket 升级请求**（防御性）。升级之后这条连接被 hijack，它的生命周期
//     就是整条 socket，脱开等于让处理器在 socket 关掉后继续跑。
//  4. **不脱开 `POST …/tasks/draft`**。这是用户点「取消」就要停掉的只读分析：
//     脱开之后 Agent 会继续占着工作区租约和凭据额度，直到自己的超时。它不写任务。
//
// ── 脱开的是连接，不是服务端生命周期 ──────────────────────────────────────
//
// ctx 仍然挂在 `s.runtimeCtx` 上（用 AfterFunc 把它的取消接过来），所以进程退出时
// 这些操作照样被取消 —— 与 CLI 装/升级那几条路径现在用的语义一致。
func (s *Server) detachWriteContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions ||
			websocket.IsWebSocketUpgrade(r) || strings.HasPrefix(r.URL.Path, "/api/internal/") ||
			taskDraftRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		// runtimeCtx 为 nil 只可能出现在手工构造的测试 Server 上（New 一定会设），
		// 而 `context.AfterFunc(nil, …)` 是**空指针崩溃** —— 崩在中间件里，报错完全
		// 指不到原因。与其炸掉一个请求，不如如实退回"不脱开"。
		if s.runtimeCtx == nil {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
		stop := context.AfterFunc(s.runtimeCtx, cancel)
		// 处理器返回时就收回 ctx：与原先"ServeHTTP 返回即取消"的语义一致
		// （否则 handler 里起的 goroutine 会用着一个永远不会被取消的 ctx 活下去）。
		defer func() {
			stop()
			cancel()
		}()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) routes() http.Handler {
	r := chi.NewRouter()
	r.Use(s.cors)
	r.Use(s.slowRequestLogger)
	r.Use(s.detachWriteContext)
	r.Use(s.requireSession)
	r.Get("/api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	// Local Agent relay endpoints. 除 /api/remote/rpc 之外都只暴露控制类元数据；
	// 那个端点提供**项目沙箱内**的文件读写、该仓库的 Git 操作、**会话控制**
	// （停掉某条会话当前在跑的那一轮）与**优化建议操作**（列表 / 扫描 / 复核 / 转任务 /
	// 编辑 / 删除 / 不再提示 —— 烧的是电脑端的 AI 配额，名单见 remote_insights.go），
	// 全部复用既有 handler。
	// 前两类的路径一律经 Filesystem 的 resolvePath / resolveMutationPath /
	// remotePathWithinRoot 与 Git 侧的 validateGitPath 校验，出不了项目根；
	// 引用（ref / branch / startPoint）只能来自服务端列出的引用或严格校验的 SHA，
	// 不接受任意 revision 表达式。第三类不吃路径参数：落点是 `/api/conversations/{id}/stop`，
	// 而那个 id 只取自信封（见 remote_relay.go 的 relayScope 与 remote_conversation.go），
	// 调用方无法把它指向别的路由。第四类（优化建议）落点固定在 `/insights*` 之下，
	// 唯一的路径参数 findingID 经 UUID 形状校验后才进 URL（见 relayPathParamValidators），
	// 扫描 / 复核复用既有 handler 的互斥登记与配额预留。**不提供任何 Shell、命令执行、
	// 任意 `git` 子命令或任意 URL 转发能力。**
	//
	// 它存在的理由是手机端要能查看/编辑项目文件、完成受控的 Git 操作、把跑飞的一轮停下来、
	// 并处理优化建议，而这条通道是唯一一条不把文件内容与 diff 落进云端库的路径 ——
	// 详见 docs/40、docs/41、docs/46 与 remote_relay.go 顶部。改动这个命名空间的边界时，
	// 必须同时更新这段说明：一句已经失实的"这里只有控制类元数据"比没有注释更危险。
	r.Route("/api/remote", func(remote chi.Router) {
		remote.Use(s.remoteAgentOnly)
		remote.Post("/credentials", s.updateRemoteCredentials)
		remote.Get("/overview", s.remoteOverview)
		remote.Get("/snapshot", s.remoteSnapshot)
		remote.Post("/pairing", s.createRemotePairing)
		remote.Post("/pairing/confirm", s.confirmRemotePairing)
		remote.Get("/pairing/status", s.remotePairingStatus)
		remote.Get("/agent-status", s.remoteAgentStatus)
		remote.Get("/bindings", s.remoteBindings)
		remote.Post("/bindings/revoke", s.remoteRevokeBindings)
		remote.Post("/status", s.updateRemoteStatus)
		remote.Get("/outbox", s.remoteOutbox)
		remote.Post("/outbox/ack", s.ackRemoteOutbox)
		remote.Post("/outbox/fail", s.failRemoteOutbox)
		remote.Post("/commands", s.enqueueRemoteCommand)
		remote.Get("/commands/{commandID}", s.getRemoteCommand)
		remote.Patch("/commands/{commandID}", s.updateRemoteCommand)
		// 手机端的远程调用（文件 + Git）。Agent 只把帧原样转给这一个端点，
		// op 到具体 handler 的映射留在本进程（唯一一份名单，就地校验）。
		remote.Post("/rpc", s.relayRPCRequest)
	})
	if s.config.Mode == "desktop-api" && s.config.SessionToken != "" {
		r.Post("/api/internal/shutdown", s.shutdown)
	}
	r.Get("/api/preferences", s.getAppPreferences)
	r.Patch("/api/preferences", s.updateAppPreferences)
	// 工具目录：平台支持哪些 AI CLI 工具、每个工具叫什么、支持哪些权限模式。
	// 前端一律读它，不再自己维护名单（见 agent_catalog.go 的说明）。
	r.Get("/api/agents", s.listAgents)
	r.Get("/api/runners", s.listRunners)
	r.Get("/api/runners/{runnerID}/status", s.runnerStatus)
	r.Get("/api/runners/{runnerID}/agent-capability", s.runnerAgentCapability)
	r.Get("/api/runners/{runnerID}/agent-profiles", s.listAgentProfiles)
	r.Post("/api/runners/{runnerID}/agent-profiles", s.createAgentProfile)
	r.Patch("/api/agent-profiles/{profileID}", s.updateAgentProfile)
	r.Post("/api/agent-profiles/{profileID}/validate", s.validateAgentProfile)
	r.Get("/api/agent-profiles/{profileID}/quota-groups", s.listProfileQuotaGroups)
	r.Post("/api/agent-profiles/{profileID}/quota-groups", s.createProfileQuotaGroup)
	r.Post("/api/quota-groups/{quotaGroupID}/profiles/{profileID}", s.attachProfileQuotaGroup)
	r.Patch("/api/quota-groups/{quotaGroupID}", s.updateQuotaGroup)
	r.Get("/api/runners/{runnerID}/credential-pools", s.listCredentialPools)
	r.Post("/api/runners/{runnerID}/credential-pools", s.createCredentialPool)
	r.Post("/api/projects/{projectID}/agent-pool", s.setProjectAgentPool)
	r.Post("/api/agent-profiles/{profileID}/enable", s.enableAgentProfile)
	r.Post("/api/agent-profiles/{profileID}/disable", s.disableAgentProfile)
	r.Post("/api/agent-profile-revisions/{revisionID}/revoke", s.revokeAgentProfileRevision)
	r.Get("/api/agent-profile-revisions/{revisionID}/revocation-job", s.getRevocationJob)
	// 泛化路由：工具由 URL 参数指定，后端查目录。前端一律用这条，
	// 新增工具时不必再为它加一对路径（也不必在界面里把工具名映射成路径段）。
	r.Post("/api/runners/{runnerID}/agents/{agentID}/check-update", s.checkAgentStatus)
	r.Post("/api/runners/{runnerID}/agents/{agentID}/install", s.installAgentStatus)
	r.Post("/api/runners/{runnerID}/agents/{agentID}/update", s.updateAgentStatus)
	r.Post("/api/runners/{runnerID}/agents/{agentID}/login", s.runAgentLogin)
	r.Get("/api/runners/{runnerID}/agents/{agentID}/login-status", s.agentLoginStatus)
	// 托管 Node 运行时：它是工具的前置，不是目录里的工具，所以单独一组路由。
	r.Get("/api/runtimes/catalog", s.listRuntimeCatalog)
	r.Post("/api/runners/{runnerID}/runtime/install", s.installRuntime)
	// 某个 Runner 上"运行时 + 每个工具"的状态汇总：管理页唯一的数据来源。
	r.Get("/api/runners/{runnerID}/agents", s.listRunnerAgents)
	// 插件管理：把各 CLI 自己的插件子命令代理成一套统一接口（见 plugin_manager.go）。
	// 列表与详情带上能力位；写操作串行化且不自动确认 marketplace 命令。
	r.Get("/api/runners/{runnerID}/plugins", s.listRunnerPlugins)
	r.Get("/api/plugin-agents", s.listPluginAgents)
	r.Get("/api/runners/{runnerID}/plugins/{pluginID}/details", s.pluginDetailsHandler)
	r.Post("/api/runners/{runnerID}/plugins/install", s.installRunnerPlugin)
	r.Post("/api/runners/{runnerID}/plugins/{pluginID}/enable", s.setRunnerPluginEnabled)
	r.Post("/api/runners/{runnerID}/plugins/{pluginID}/disable", s.setRunnerPluginEnabled)
	r.Post("/api/runners/{runnerID}/plugins/{pluginID}/update", s.updateRunnerPlugin)
	r.Delete("/api/runners/{runnerID}/plugins/{pluginID}", s.uninstallRunnerPlugin)
	r.Post("/api/runners/{runnerID}/plugin-marketplaces", s.addPluginMarketplace)
	r.Put("/api/runners/{runnerID}/plugin-marketplaces", s.updatePluginMarketplaces)
	r.Delete("/api/runners/{runnerID}/plugin-marketplaces/{name}", s.removePluginMarketplace)
	// 跨端安装的逐主机授权与审计（默认关、可撤销）。
	r.Post("/api/runners/{runnerID}/remote-install/grant", s.grantRunnerInstall)
	r.Delete("/api/runners/{runnerID}/remote-install/grant", s.revokeRunnerInstall)
	r.Get("/api/runners/{runnerID}/install-audit", s.listInstallAuditHandler)
	// 故障诊断与修复（docs/43）。诊断**只读**、不进列表热路径（它要跑多次子进程、
	// 扫目录、读审计）；修复是写操作，走与安装/升级同一套闸门。
	r.Get("/api/runners/{runnerID}/agents/{agentID}/diagnose", s.diagnoseAgentHandler)
	r.Get("/api/runners/{runnerID}/diagnostics", s.listRunnerDiagnostics)
	r.Post("/api/runners/{runnerID}/agents/{agentID}/repair", s.repairAgentHandler)
	r.Get("/api/directories", s.listDirectories)
	r.Post("/api/directories/mkdir", s.createDirectory)
	r.Post("/api/projects/validate", s.validateProject)
	r.Get("/api/projects", s.listProjects)
	// 连通性探测独立于列表刷新：远端/跨端 codex 就绪度只在这里求值（见
	// project_availability.go），列表接口不再同步探活。
	r.Get("/api/projects/availability", s.listProjectAvailability)
	r.Get("/api/projects/statuses", s.listProjectStatuses)
	r.Get("/api/projects/processes/statuses", s.listProjectProcessStatuses)
	r.Post("/api/projects", s.createProject)
	r.Get("/api/projects/{projectID}", s.getProject)
	r.Delete("/api/projects/{projectID}", s.deleteProject)
	r.Patch("/api/projects/{projectID}/agent-profile", s.setProjectDefaultProfile)
	r.Get("/api/projects/{projectID}/agent-config", s.getProjectAgentConfig)
	r.Get("/api/projects/{projectID}/git/summary", s.gitSummary)
	r.Get("/api/projects/{projectID}/git/changes", s.gitChanges)
	r.Get("/api/projects/{projectID}/git/diff", s.gitDiff)
	r.Get("/api/projects/{projectID}/git/log", s.gitLog)
	r.Get("/api/projects/{projectID}/git/commits/{oid}", s.gitCommitDetail)
	r.Get("/api/projects/{projectID}/git/commits/{oid}/diff", s.gitCommitDiff)
	r.Get("/api/projects/{projectID}/git/branches", s.gitBranches)
	r.Get("/api/projects/{projectID}/git/operations", s.gitOperations)
	r.Post("/api/projects/{projectID}/git/stage", s.gitStage)
	r.Post("/api/projects/{projectID}/git/init", s.gitInit)
	r.Post("/api/projects/{projectID}/git/unstage", s.gitUnstage)
	r.Post("/api/projects/{projectID}/git/stage-all", s.gitStageAllFast)
	r.Post("/api/projects/{projectID}/git/unstage-all", s.gitUnstageAll)
	r.Post("/api/projects/{projectID}/git/commits", s.gitCommit)
	r.Post("/api/projects/{projectID}/git/commits/amend", s.gitAmendCommit)
	r.Post("/api/projects/{projectID}/git/discard", s.gitDiscard)
	r.Post("/api/projects/{projectID}/git/fetch", s.gitFetch)
	r.Post("/api/projects/{projectID}/git/pull", s.gitPull)
	r.Post("/api/projects/{projectID}/git/push", s.gitPush)
	r.Post("/api/projects/{projectID}/git/branches", s.gitCreateBranch)
	r.Post("/api/projects/{projectID}/git/switch", s.gitSwitchBranch)
	r.Get("/api/projects/{projectID}/git/stashes", s.gitStashes)
	r.Post("/api/projects/{projectID}/git/stashes", s.gitStashCreate)
	r.Post("/api/projects/{projectID}/git/stashes/apply", s.gitStashApply)
	r.Get("/api/projects/{projectID}/git/stashes/show", s.gitStashShow)
	r.Post("/api/projects/{projectID}/git/stashes/pop", s.gitStashPop)
	r.Post("/api/projects/{projectID}/git/stashes/drop", s.gitStashDrop)
	r.Post("/api/projects/{projectID}/git/stashes/clear", s.gitStashClear)
	r.Post("/api/projects/{projectID}/git/stashes/branch", s.gitStashBranch)
	r.Get("/api/projects/{projectID}/git/conflicts", s.gitConflicts)
	r.Get("/api/projects/{projectID}/git/conflicts/content", s.gitConflictContent)
	r.Post("/api/projects/{projectID}/git/conflicts/resolve", s.gitConflictResolve)
	r.Post("/api/projects/{projectID}/git/conflicts/abort", s.gitConflictAbort)
	r.Post("/api/projects/{projectID}/git/conflicts/continue", s.gitConflictContinue)
	r.Post("/api/projects/{projectID}/git/conflicts/suggest", s.gitConflictSuggest)
	r.Get("/api/projects/{projectID}/git/conflicts/suggestions/{suggestionID}", s.gitConflictSuggestionStatus)
	r.Post("/api/projects/{projectID}/git/conflicts/suggestions/{suggestionID}/cancel", s.gitConflictSuggestCancel)
	r.Get("/api/projects/{projectID}/tasks", s.listTasks)
	r.Post("/api/projects/{projectID}/tasks", s.createTask)
	// 整理只读、可取消；批量创建在一个事务里落成待办。都要写在 /tasks/{taskID} 之外。
	r.Post("/api/projects/{projectID}/tasks/draft", s.draftTask)
	r.Post("/api/projects/{projectID}/tasks/batch", s.createTaskBatch)
	r.Post("/api/projects/{projectID}/tasks/review-all", s.reviewAllTasks)
	// 任务导出/导入（docs/50）：导出只产出快照，导入在一个事务里重建 id、顺序与依赖。
	r.Get("/api/projects/{projectID}/tasks/export", s.exportTasks)
	r.Post("/api/projects/{projectID}/tasks/import", s.importTasks)
	r.Get("/api/conversations/recent", s.recentConversations)
	r.Get("/api/projects/{projectID}/scheduled-tasks", s.listScheduledTasks)
	r.Post("/api/projects/{projectID}/scheduled-tasks", s.createScheduledTask)
	r.Post("/api/projects/{projectID}/insights/scan", s.triggerInsightScan)
	r.Get("/api/projects/{projectID}/insights/engines", s.insightEngines)
	r.Post("/api/projects/{projectID}/insights/cancel", s.cancelInsightScan)
	r.Post("/api/projects/{projectID}/insights/verify", s.verifyInsightFindings)
	r.Post("/api/projects/{projectID}/insights/to-task", s.addInsightToTasks)
	// 批量删除：body 给 findingIds（删选中的）或 scope（open/invalidated/dismissed/all），
	// 两者都不给一律 400 —— 语义见 insights.go insightDeleteRequest。
	r.Post("/api/projects/{projectID}/insights/delete", s.deleteInsightFindings)
	r.Get("/api/projects/{projectID}/insights", s.listInsights)
	r.Delete("/api/projects/{projectID}/insights/{findingID}", s.deleteInsightFinding)
	r.Patch("/api/projects/{projectID}/insights/{findingID}", s.updateInsightFinding)
	r.Post("/api/projects/{projectID}/insights/{findingID}/to-task", s.addInsightToTask)
	// 「不再提示」：POST 标记、DELETE 恢复（语义见 insights.go setInsightDismissed）。
	r.Post("/api/projects/{projectID}/insights/{findingID}/dismiss", s.setInsightDismissed)
	r.Delete("/api/projects/{projectID}/insights/{findingID}/dismiss", s.clearInsightDismissed)
	r.Get("/api/projects/{projectID}/input-history", s.listProjectInputHistory)
	r.Get("/api/projects/{projectID}/orchestration/config", s.getOrchestrationConfig)
	s.registerSupervisionRoutes(r)
	r.Put("/api/projects/{projectID}/orchestration/config", s.updateOrchestrationConfig)
	r.Get("/api/projects/{projectID}/orchestration", s.listOrchestrationJobs)
	// 发布快照：把开发分支当前 HEAD 固定成 release/<sha> 供人工验收，并在用户确认
	// main 已包含该快照后，把快照内已集成的任务标记为已发布。
	r.Get("/api/projects/{projectID}/orchestration/releases", s.listReleaseSnapshots)
	r.Post("/api/projects/{projectID}/orchestration/releases", s.createReleaseSnapshot)
	r.Post("/api/projects/{projectID}/orchestration/releases/{releaseID}/confirm", s.confirmReleaseMergedToMain)
	r.Get("/api/projects/{projectID}/orchestration/batches", s.listOrchestrationBatches)
	r.Post("/api/projects/{projectID}/orchestration/batches", s.createOrchestrationBatch)
	r.Post("/api/projects/{projectID}/orchestration/batches/{batchID}/tasks", s.addTasksToOrchestrationBatch)
	r.Post("/api/projects/{projectID}/orchestration/batches/{batchID}/start", s.startOrchestrationBatch)
	r.Delete("/api/projects/{projectID}/orchestration/batches/{batchID}", s.deleteOrchestrationBatch)
	r.Post("/api/projects/{projectID}/orchestration/enqueue-batch", s.enqueueBatchForOrchestration)
	r.Patch("/api/projects/{projectID}/orchestration/order", s.reorderOrchestrationJobs)
	r.Get("/api/tasks/{taskID}", s.getTask)
	r.Patch("/api/tasks/{taskID}", s.updateTask)
	r.Delete("/api/tasks/{taskID}", s.deleteTask)
	r.Post("/api/tasks/{taskID}/dependencies", s.addTaskDependency)
	r.Put("/api/tasks/{taskID}/dependencies", s.replaceTaskDependencies)
	r.Delete("/api/tasks/{taskID}/dependencies/{predecessorTaskID}", s.deleteTaskDependency)
	r.Get("/api/tasks/{taskID}/runs", s.listTaskRuns)
	r.Get("/api/tasks/{taskID}/events", s.listTaskEvents)
	r.Post("/api/tasks/{taskID}/dispatch", s.dispatchTask)
	r.Post("/api/tasks/{taskID}/orchestration/enqueue", s.enqueueTaskForOrchestration)
	r.Post("/api/tasks/{taskID}/orchestration/merge-main", s.mergeTaskBranchToMain)
	r.Post("/api/tasks/{taskID}/orchestration/pause", s.pauseOrchestrationJob)
	r.Post("/api/tasks/{taskID}/orchestration/stop", s.stopOrchestrationJob)
	r.Post("/api/tasks/{taskID}/orchestration/resume", s.resumeOrchestrationJob)
	r.Post("/api/tasks/{taskID}/orchestration/decision", s.submitOrchestrationDecision)
	r.Post("/api/tasks/{taskID}/orchestration/cleanup", s.cleanupOrchestrationResources)
	r.Delete("/api/tasks/{taskID}/orchestration/dequeue", s.dequeueTaskFromOrchestration)
	r.Post("/api/tasks/{taskID}/review", s.reviewTask)
	r.Post("/api/tasks/{taskID}/reopen", s.reopenTask)
	r.Post("/api/tasks/{taskID}/stop", s.stopTask)
	r.Get("/api/scheduled-tasks/{scheduledTaskID}", s.getScheduledTask)
	r.Patch("/api/scheduled-tasks/{scheduledTaskID}", s.updateScheduledTask)
	r.Delete("/api/scheduled-tasks/{scheduledTaskID}", s.deleteScheduledTask)
	r.Post("/api/scheduled-tasks/{scheduledTaskID}/pause", s.pauseScheduledTask)
	r.Post("/api/scheduled-tasks/{scheduledTaskID}/resume", s.resumeScheduledTask)
	r.Post("/api/scheduled-tasks/{scheduledTaskID}/run", s.runScheduledTaskNow)
	r.Get("/api/scheduled-tasks/{scheduledTaskID}/runs", s.listScheduledTaskRuns)
	r.Get("/api/projects/{projectID}/conversations", s.listConversations)
	r.Post("/api/projects/{projectID}/conversations", s.createConversation)
	r.Get("/api/projects/{projectID}/external-sessions", s.listExternalSessions)
	r.Get("/api/projects/{projectID}/external-sessions/{externalID}/transcript", s.previewExternalSession)
	r.Post("/api/projects/{projectID}/external-sessions/{externalID}/adopt", s.adoptExternalSessionHandler)
	r.Delete("/api/projects/{projectID}/conversations", s.deleteProjectConversations)
	r.Post("/api/projects/{projectID}/conversations/activity", s.listConversationActivity)
	r.Post("/api/projects/{projectID}/terminal/sessions", s.createTerminal)
	r.Get("/api/projects/{projectID}/terminal/sessions", s.listTerminals)
	r.Delete("/api/projects/{projectID}/terminal/sessions/{sessionID}", s.deleteTerminal)
	r.Get("/api/projects/{projectID}/shortcuts", s.listShortcuts)
	r.Get("/api/projects/{projectID}/skills", s.listSkills)
	r.Get("/api/projects/{projectID}/plugins", s.listPlugins)
	r.Get("/api/projects/{projectID}/commands", s.projectCommands)
	r.Put("/api/projects/{projectID}/shortcuts/reorder", s.reorderShortcuts)
	r.Post("/api/shortcuts/defaults", s.seedDefaultShortcuts)
	r.Post("/api/shortcuts", s.createShortcut)
	r.Patch("/api/shortcuts/{shortcutID}", s.updateShortcut)
	r.Delete("/api/shortcuts/{shortcutID}", s.deleteShortcut)
	r.Get("/api/conversations/{conversationID}", s.getConversation)
	r.Get("/api/conversations/{conversationID}/input-history", s.listInputHistory)
	r.Get("/api/conversations/{conversationID}/usage", s.getConversationUsage)
	r.Get("/api/conversations/{conversationID}/checkpoints", s.listConversationCheckpoints)
	r.Post("/api/conversations/{conversationID}/rewind", s.rewindConversation)
	r.Post("/api/conversations/{conversationID}/clear", s.clearConversation)
	r.Post("/api/conversations/{conversationID}/handoff", s.startConversationHandoff)
	r.Get("/api/conversation-handoffs/{handoffID}", s.getConversationHandoff)
	// 手机端的停止入口（中继 conversation.stop 的落点）。桌面端按 run 停，见 /api/runs/{runID}/stop。
	r.Post("/api/conversations/{conversationID}/stop", s.stopConversationRuns)
	r.Delete("/api/conversations/{conversationID}", s.deleteConversation)
	r.Post("/api/conversations/{conversationID}/activate", s.activateConversation)
	r.Post("/api/conversations/{conversationID}/rebuild-imported", s.rebuildImportedConversation)
	r.Post("/api/conversations/{conversationID}/permission-mode", s.setConversationPermissionMode)
	r.Post("/api/conversations/{conversationID}/model", s.setConversationModel)
	r.Get("/api/conversations/{conversationID}/models", s.conversationModels)
	r.Post("/api/conversations/{conversationID}/reasoning-effort", s.setConversationReasoningEffort)
	r.Get("/api/conversations/{conversationID}/workspaces", s.listConversationWorkspaces)
	r.Post("/api/conversations/{conversationID}/workspaces", s.createConversationWorktree)
	r.Post("/api/conversations/{conversationID}/workspaces/{workspaceID}/activate", s.activateConversationWorkspace)
	r.Delete("/api/conversations/{conversationID}/workspaces/{workspaceID}", s.archiveConversationWorkspace)
	r.Post("/api/conversations/{conversationID}/messages", s.sendMessage)
	r.Post("/api/conversations/{conversationID}/shortcuts/{shortcutID}/preview", s.previewShortcut)
	r.Post("/api/conversations/{conversationID}/shortcuts/{shortcutID}/run", s.runShortcut)
	r.Get("/api/conversations/{conversationID}/shortcut-runs", s.listShortcutRuns)
	r.Post("/api/runs/{runID}/stop", s.stopRun)
	r.Get("/api/runs/{runID}/usage", s.getRunUsage)
	r.Post("/api/approvals/{approvalID}", s.resolveApproval)
	r.Post("/api/asks/{askID}", s.answerAsk)
	r.Post("/api/internal/approvals/wait", s.waitForApproval)
	r.Post(interactionMCPPath, s.interactionMCP)
	r.Get("/ws/conversations/{conversationID}", s.subscribe)
	r.Route("/api/projects/{projectID}/run", func(r chi.Router) {
		r.Get("/config", s.getRunConfig)
		r.Get("/worktrees", s.listProjectRunWorktrees)
		r.Put("/config", s.updateRunConfig)
		r.Post("/start", s.startProjectRun)
		r.Post("/stop", s.stopProjectRun)
		r.Post("/restart", s.restartProjectRun)
		r.Post("/logs/clear", s.clearProjectRunLogs)
		r.Get("/status", s.getProjectRunStatus)
	})
	r.Get("/ws/projects/{projectID}/run", s.subscribeRunLogs)
	r.Get("/ws/projects/{projectID}/terminal/{sessionID}", s.terminalWebSocket)
	r.Get("/ws/notifications", s.subscribeNotifications)
	r.Get("/ws/processes", s.subscribeProcessStatuses)
	r.Get("/ws/events", s.subscribeStateEvents)
	r.Get("/api/notifications", s.listNotifications)
	r.Post("/api/notifications/{notificationID}/dismiss", s.dismissNotification)
	r.Post("/api/notifications/dismiss-all", s.dismissAllNotifications)
	r.Get("/api/system/storage", s.getStorageUsage)
	r.Post("/api/system/storage/cleanup", s.cleanupStorage)
	s.registerSSHRoutes(r)
	s.registerMCPRoutes(r)
	s.registerFSRoutes(r)
	if s.config.Mode == "web" && s.config.WebRoot != "" {
		r.NotFound(s.serveWebApp)
	}
	return r
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); s.allowedOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Milevia-Session, "+supervisionIdempotencyHeader)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) allowedOrigin(origin string) bool {
	if origin == "" {
		return s.config.SessionToken == ""
	}
	if len(s.config.AllowedOrigins) > 0 {
		for _, allowed := range s.config.AllowedOrigins {
			if origin == allowed {
				return true
			}
		}
		return false
	}
	return isLocalWebOrigin(origin)
}

func isLocalWebOrigin(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false
	}
	return parsed.Hostname() == "localhost" || parsed.Hostname() == "127.0.0.1"
}

func (s *Server) websocketSessionProtocol() string {
	return "milevia-session." + s.config.SessionToken
}

func (s *Server) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.config.SessionToken == "" || r.URL.Path == "/api/health" || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		// The local Agent relay authenticates through remoteAgentOnly (an
		// explicit Agent token in production, or loopback in development),
		// rather than the browser's short-lived desktop session. Keep this
		// exception scoped to the relay namespace; every other desktop API
		// endpoint still requires X-Milevia-Session.
		if strings.HasPrefix(r.URL.Path, "/api/remote/") {
			next.ServeHTTP(w, r)
			return
		}
		// Claude hooks and SSH approval tunnels cannot carry the desktop page
		// session. The handler validates this separate, per-run secret before it
		// creates an approval waiter.
		// 内置 MCP 交互端点（提问通道）：与审批同理，CLI 进程带不了桌面会话头，
		// 只能靠 per-run token 进 handler 再校验一次。
		if r.URL.Path == interactionMCPPath && r.Header.Get("X-Auto-Approval-Token") != "" {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api/internal/approvals/wait" && r.Header.Get("X-Auto-Approval-Token") != "" {
			next.ServeHTTP(w, r)
			return
		}
		// The MCP OAuth callback is a top-level browser navigation, so it cannot
		// carry the desktop session header. It is guarded by the per-flow random
		// state instead: redeeming the authorization code requires a state value
		// that only the flow initiator and this server know.
		if r.URL.Path == mcpOAuthCallbackPath || r.URL.Path == mcpOAuthShortCallbackPath {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/mcp/oauth/prepare/") {
			next.ServeHTTP(w, r)
			return
		}
		if websocket.IsWebSocketUpgrade(r) {
			for _, protocol := range websocket.Subprotocols(r) {
				if protocol == s.websocketSessionProtocol() {
					next.ServeHTTP(w, r)
					return
				}
			}
		} else if r.Header.Get("X-Milevia-Session") == s.config.SessionToken || s.validDownloadTicket(r) {
			next.ServeHTTP(w, r)
			return
		}
		writeError(w, http.StatusUnauthorized, errors.New("invalid desktop session"))
	})
}

func (s *Server) serveWebApp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusNotFound, errors.New("route not found"))
		return
	}
	// BrowserRouter owns application routes only. Unknown API and WebSocket
	// paths must remain real 404s instead of returning HTML with a 200 status.
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/ws/") {
		writeError(w, http.StatusNotFound, errors.New("route not found"))
		return
	}
	cleanPath := pathpkg.Clean("/" + r.URL.Path)
	target := filepath.Join(s.config.WebRoot, filepath.FromSlash(strings.TrimPrefix(cleanPath, "/")))
	root := filepath.Clean(s.config.WebRoot) + string(os.PathSeparator)
	if !strings.HasPrefix(filepath.Clean(target)+string(os.PathSeparator), root) {
		writeError(w, http.StatusBadRequest, errors.New("invalid asset path"))
		return
	}
	if info, err := os.Stat(target); err == nil && !info.IsDir() {
		http.ServeFile(w, r, target)
		return
	}
	http.ServeFile(w, r, filepath.Join(s.config.WebRoot, "index.html"))
}

// shutdown is intentionally available only through the desktop session
// middleware. Closing on a separate goroutine lets the sidecar flush the HTTP
// response before it stops its listener and SQLite connections.
func (s *Server) shutdown(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "shutting_down"})
	go s.Close()
}

func ensureColumn(ctx context.Context, db *sql.DB, table, column, definition string) error {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("pragma table_info(%s)", table))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, fmt.Sprintf("alter table %s add column %s %s", table, column, definition))
	return err
}

// addColumnIfMissing 与 ensureColumn 同源，但额外报告"这次是否真的加了列"。一次性回填
// （例如给已有计划补一个"视为已开始"的标记）必须只在列新建那一次跑：无条件回填会在每次
// 启动时把后来才产生的数据也一并改掉。
func addColumnIfMissing(ctx context.Context, db *sql.DB, table, column, definition string) (bool, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("pragma table_info(%s)", table))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, err
		}
		if name == column {
			return false, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf("alter table %s add column %s %s", table, column, definition)); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Server) migrateProjectsRunnerPathUnique(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `pragma index_list(projects)`)
	if err != nil {
		return fmt.Errorf("inspect project indexes: %w", err)
	}
	uniqueIndexes := []string{}
	for rows.Next() {
		var sequence int
		var name, origin string
		var unique, partial int
		if err := rows.Scan(&sequence, &name, &unique, &origin, &partial); err != nil {
			rows.Close()
			return fmt.Errorf("read project index: %w", err)
		}
		if unique == 0 {
			continue
		}
		uniqueIndexes = append(uniqueIndexes, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate project indexes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close project indexes: %w", err)
	}
	needsRebuild := false
	for _, name := range uniqueIndexes {
		columns, err := s.projectIndexColumns(ctx, name)
		if err != nil {
			return err
		}
		if len(columns) == 1 && columns[0] == "path" {
			needsRebuild = true
		}
	}
	if !needsRebuild {
		return nil
	}

	if _, err := s.db.ExecContext(ctx, `pragma foreign_keys=off`); err != nil {
		return fmt.Errorf("disable foreign keys for project rebuild: %w", err)
	}
	restoreForeignKeys := func() error {
		_, err := s.db.ExecContext(ctx, `pragma foreign_keys=on`)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		_ = restoreForeignKeys()
		return fmt.Errorf("begin project rebuild: %w", err)
	}
	for _, statement := range []string{
		`create table projects_rebuilt (id text primary key, name text not null, path text not null, runner text not null, git_branch text not null, claude_ready integer not null, created_at datetime not null)`,
		`insert into projects_rebuilt (id,name,path,runner,git_branch,claude_ready,created_at) select id,name,path,runner,git_branch,claude_ready,created_at from projects`,
		`drop table projects`,
		`alter table projects_rebuilt rename to projects`,
		`create unique index projects_runner_path_unique on projects(runner,path)`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			_ = tx.Rollback()
			_ = restoreForeignKeys()
			return fmt.Errorf("rebuild projects table: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		_ = restoreForeignKeys()
		return fmt.Errorf("commit project rebuild: %w", err)
	}
	if err := restoreForeignKeys(); err != nil {
		return fmt.Errorf("restore foreign keys after project rebuild: %w", err)
	}
	return nil
}

func (s *Server) projectIndexColumns(ctx context.Context, indexName string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf("pragma index_info(%q)", indexName))
	if err != nil {
		return nil, fmt.Errorf("inspect project index columns: %w", err)
	}
	defer rows.Close()
	columns := []string{}
	for rows.Next() {
		var sequence, columnID int
		var name string
		if err := rows.Scan(&sequence, &columnID, &name); err != nil {
			return nil, fmt.Errorf("read project index column: %w", err)
		}
		columns = append(columns, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate project index columns: %w", err)
	}
	return columns, nil
}

func (s *Server) migrateRunWorkspaceColumns(ctx context.Context) error {
	for _, column := range []struct {
		name       string
		definition string
	}{
		{"agent_id", "text not null default 'claude-code'"},
		{"agent_runtime_id", "text not null default ''"},
		{"execution_policy", "text not null default 'approval_required'"},
		{"workspace_id", "text not null default ''"},
		{"workspace_path", "text not null default ''"},
		{"workspace_branch", "text not null default ''"},
		{"workspace_base_revision", "text not null default ''"},
		{"agent_run_id", "text not null default ''"},
		// 会话用量索引也需兼容尚无完成时间列的旧 runs 表。
		{"completed_at", "datetime"},
	} {
		if err := ensureColumn(ctx, s.db, "runs", column.name, column.definition); err != nil {
			return fmt.Errorf("add run %s: %w", column.name, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `create index if not exists runs_workspace on runs(workspace_id,created_at desc)`); err != nil {
		return fmt.Errorf("index runs by workspace: %w", err)
	}
	// 用量汇总按会话筛选，最近完成回合还需要按完成时间排序。
	if _, err := s.db.ExecContext(ctx, `create index if not exists runs_conversation_completed on runs(conversation_id,completed_at desc)`); err != nil {
		return fmt.Errorf("index runs by conversation: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `create index if not exists runs_conversation_running on runs(conversation_id,created_at desc) where status='running'`); err != nil {
		return fmt.Errorf("index running conversations: %w", err)
	}
	// 活跃 run 的计数（启动维护、checkpoint 转换期间每 2 秒一次）必须走索引：
	// runs 只随会话级联删除，大库里历史行很多，`status in (...)` 全表扫会独占那条
	// 唯一的 SQLite 连接。部分索引只收活跃行，代价接近零。
	if _, err := s.db.ExecContext(ctx, `create index if not exists runs_active_status on runs(status) where status in ('queued','running')`); err != nil {
		return fmt.Errorf("index active runs: %w", err)
	}
	return nil
}

func (s *Server) migrate(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `create table if not exists projects (id text primary key, name text not null, path text not null, runner text not null, git_branch text not null, claude_ready integer not null, created_at datetime not null);
create table if not exists conversations (id text primary key, project_id text not null references projects(id) on delete cascade, claude_session_id text not null unique, agent_id text not null default 'claude-code', agent_session_id text not null default '', agent_runtime_id text not null default '', execution_policy text not null default 'approval_required', active_workspace_id text not null default '', status text not null, permission_mode text not null default 'approval_required', title text not null default '新会话', last_activity_at datetime not null default current_timestamp, claude_initialized integer not null default 0, agent_initialized integer not null default 0, is_current integer not null default 1, created_at datetime not null);
	create table if not exists messages (id text primary key, conversation_id text not null references conversations(id) on delete cascade, run_id text not null default '', role text not null, content text not null, client_request_id text not null default '', parent_tool_use_id text not null default '', created_at datetime not null);
create table if not exists conversation_workspaces (id text primary key, conversation_id text not null references conversations(id) on delete cascade, generation integer not null, mode text not null, path text not null, branch text not null default '', base_revision text not null default '', state text not null default 'ready', created_at datetime not null, archived_at datetime, unique(conversation_id,generation));
create table if not exists runs (id text primary key, conversation_id text not null references conversations(id) on delete cascade, agent_id text not null default 'claude-code', agent_runtime_id text not null default '', execution_policy text not null default 'approval_required', workspace_id text not null default '', workspace_path text not null default '', workspace_branch text not null default '', workspace_base_revision text not null default '', agent_run_id text not null default '', status text not null, created_at datetime not null, completed_at datetime);
create table if not exists conversation_handoffs (id text primary key, source_conversation_id text not null references conversations(id) on delete cascade, target_conversation_id text references conversations(id) on delete set null, source_run_id text not null default '', target_run_id text not null default '', status text not null check(status in ('summarizing','initializing','completed','failed')), summary text not null default '', error_message text not null default '', created_at datetime not null, completed_at datetime);
create table if not exists events (id text primary key, conversation_id text not null references conversations(id) on delete cascade, run_id text not null references runs(id) on delete cascade, type text not null, payload text not null, created_at datetime not null);
create table if not exists run_usage (run_id text primary key references runs(id) on delete cascade, conversation_id text not null references conversations(id) on delete cascade, model text not null default '', context_window integer not null default 0, context_input_tokens integer not null default 0, input_tokens integer not null default 0, output_tokens integer not null default 0, cache_read_tokens integer not null default 0, cache_creation_tokens integer not null default 0, estimated_cost_usd real not null default 0, agent_turns integer not null default 0, model_steps integer not null default 0, tool_calls integer not null default 0, subagent_count integer not null default 0, duration_ms integer not null default 0, ttft_ms integer not null default 0, terminal_reason text not null default '', has_result integer not null default 0, completed_at datetime not null);
create table if not exists run_model_usage (run_id text not null references runs(id) on delete cascade, model text not null, input_tokens integer not null default 0, output_tokens integer not null default 0, cache_read_tokens integer not null default 0, cache_creation_tokens integer not null default 0, estimated_cost_usd real not null default 0, context_window integer not null default 0, primary key (run_id,model));
create table if not exists shortcuts (id text primary key, name text not null, description text not null default '', kind text not null, template text not null, scope text not null, default_action text not null, group_name text not null default '', pinned integer not null default 0, enabled integer not null default 1, sort_order integer not null default 0, created_at datetime not null, updated_at datetime not null);
create table if not exists shortcut_projects (shortcut_id text not null references shortcuts(id) on delete cascade, project_id text not null references projects(id) on delete cascade, primary key (shortcut_id,project_id));
create table if not exists shortcut_runs (id text primary key, shortcut_id text references shortcuts(id) on delete set null, conversation_id text not null references conversations(id) on delete cascade, run_id text unique references runs(id) on delete set null, rendered_content text not null, action text not null, status text not null, created_at datetime not null, completed_at datetime);
create table if not exists shortcut_audit_events (id text primary key, shortcut_id text references shortcuts(id) on delete set null, action text not null, payload text not null default '{}', created_at datetime not null);
create table if not exists app_metadata (key text primary key, value text not null);
	create table if not exists project_run_configs (project_id text primary key references projects(id) on delete cascade, work_dir text not null default '', command text not null default '', env_vars text not null default '{}', execution_target text not null default 'auto', commands text not null default '[]', selected_command_id text not null default '', updated_at datetime not null);
	create table if not exists project_insight_scans (id text primary key, project_id text not null references projects(id) on delete cascade, status text not null default 'running', error text not null default '', agent text not null default 'claude-code', repo_sha text not null default '', findings_count integer not null default 0, suppressed_count integer not null default 0, created_at datetime not null, started_at datetime, completed_at datetime);
	create table if not exists project_insights (id text primary key, project_id text not null references projects(id) on delete cascade, scan_id text not null references project_insight_scans(id) on delete cascade, type text not null, severity text not null default 'normal', title text not null, summary text not null, file_hint text not null default '', fingerprint text not null default '', status text not null default 'open', created_at datetime not null, updated_at datetime not null);
	create table if not exists project_insight_events (id text primary key, scan_id text not null references project_insight_scans(id) on delete cascade, seq integer not null, ts datetime not null, level text not null default 'info', message text not null);
	create table if not exists project_insight_verification_runs (id text primary key, project_id text not null references projects(id) on delete cascade, status text not null default 'running', error text not null default '', message text not null default '', total_count integer not null default 0, processed_count integer not null default 0, repo_sha text not null default '', created_at datetime not null, started_at datetime, completed_at datetime);
	create unique index if not exists projects_runner_path_unique on projects(runner,path);
	create unique index if not exists conversations_one_current_per_project on conversations(project_id) where is_current=1;
	create index if not exists conversation_workspaces_conversation on conversation_workspaces(conversation_id,generation desc);
	create index if not exists messages_conversation_created on messages(conversation_id,created_at desc);
	create index if not exists messages_conversation_insert_order on messages(conversation_id);
	create index if not exists events_conversation_created on events(conversation_id,created_at desc);
	create index if not exists events_conversation_created_id on events(conversation_id,created_at,id);
	create index if not exists run_usage_conversation_completed on run_usage(conversation_id,completed_at desc);
create index if not exists conversation_handoffs_source_status on conversation_handoffs(source_conversation_id,status);
	create index if not exists project_insight_scans_project on project_insight_scans(project_id,created_at desc);
	create index if not exists project_insights_project on project_insights(project_id,status);
	create index if not exists project_insights_scan on project_insights(scan_id);
	create index if not exists project_insight_events_scan on project_insight_events(scan_id,seq);
	create index if not exists project_insight_verification_runs_project on project_insight_verification_runs(project_id,created_at desc);
	create unique index if not exists project_insights_project_fingerprint on project_insights(project_id,fingerprint);`)
	if err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `create index if not exists events_conversation_replay_insert_order on events(conversation_id) where `+replayableEventsPredicate("events")); err != nil {
		return fmt.Errorf("index replayable events by insertion order: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `drop index if exists events_conversation_insert_order`); err != nil {
		return fmt.Errorf("remove redundant event insertion index: %w", err)
	}
	if err := s.migrateConversationHandoffs(ctx); err != nil {
		return fmt.Errorf("migrate conversation handoffs: %w", err)
	}
	if err := s.migrateCheckpoints(ctx); err != nil {
		return err
	}
	if err := s.migrateProjectsRunnerPathUnique(ctx); err != nil {
		return fmt.Errorf("migrate project path uniqueness: %w", err)
	}
	if err := s.migrateSSHConnections(ctx); err != nil {
		return fmt.Errorf("migrate ssh connections: %w", err)
	}
	if err := s.migrateAppPreferences(ctx); err != nil {
		return fmt.Errorf("migrate application preferences: %w", err)
	}
	if err := migrateMCPServers(ctx, s.db); err != nil {
		return fmt.Errorf("migrate mcp servers: %w", err)
	}
	if err := migrateMCPProjectBindings(ctx, s.db); err != nil {
		return fmt.Errorf("migrate mcp project bindings: %w", err)
	}
	if err := migrateMCPProjectSettings(ctx, s.db); err != nil {
		return fmt.Errorf("migrate mcp project settings: %w", err)
	}
	if err := migrateMCPOAuthTokens(ctx, s.db); err != nil {
		return fmt.Errorf("migrate mcp oauth tokens: %w", err)
	}
	if err := migrateMCPCallAudit(ctx, s.db); err != nil {
		return fmt.Errorf("migrate mcp call audit: %w", err)
	}
	if err := s.migratePersistedRunners(ctx); err != nil {
		return fmt.Errorf("migrate persisted runners: %w", err)
	}
	if err := s.migrateAgentProfiles(ctx); err != nil {
		return err
	}
	if err := s.migrateExternalSessions(ctx); err != nil {
		return err
	}
	// 一次性修复 v1 种子数据里已失效的 `/review` 默认命令（见函数注释与 docs/37 §2.4）。
	if err := s.migrateLegacyReviewShortcut(ctx, time.Now().UTC()); err != nil {
		return fmt.Errorf("migrate legacy review shortcut: %w", err)
	}
	if err := ensureColumn(ctx, s.db, "project_run_configs", "execution_target", "text not null default 'auto'"); err != nil {
		return fmt.Errorf("add project run execution target: %w", err)
	}
	// 多启动命令：老库只有单条 command，读取时会迁移成 commands 里的一条（见
	// project_run_commands.go），无需数据回填。
	if err := ensureColumn(ctx, s.db, "project_run_configs", "commands", "text not null default '[]'"); err != nil {
		return fmt.Errorf("add project run commands: %w", err)
	}
	if err := ensureColumn(ctx, s.db, "project_run_configs", "selected_command_id", "text not null default ''"); err != nil {
		return fmt.Errorf("add project run selected command: %w", err)
	}
	// 优化建议扫描的方向（主题 + 查找类型）：只读展示本次扫描聚焦，参与 prompt 组装，不参与去重。
	// 用 ensureColumn（幂等）而非改 create table heredoc——该表已存在，if not exists 不会补列。
	if err := ensureColumn(ctx, s.db, "project_insight_scans", "theme", "text not null default ''"); err != nil {
		return fmt.Errorf("add insight scan theme: %w", err)
	}
	if err := ensureColumn(ctx, s.db, "project_insight_scans", "focus_types", "text not null default ''"); err != nil {
		return fmt.Errorf("add insight scan focus types: %w", err)
	}
	// 本次扫描被「第 2 轮独立核实」剔除的候选（JSON 数组：[{title,reason}]）。规则 2
	// （必须核实）唯一可审计的来源：用户能看到哪几条被剔除、AI 给出的依据是什么。
	if err := ensureColumn(ctx, s.db, "project_insight_scans", "rejected_json", "text not null default ''"); err != nil {
		return fmt.Errorf("add insight scan rejections: %w", err)
	}
	// 建议再验证（re-verify）：验证状态/说明/时间存于建议行本身，供前端轮询与折叠展示。
	// verification_result 取值：''(未验证) | pending(验证中) | valid(仍存在) | invalid(已失效) | failed(失败)。
	if err := ensureColumn(ctx, s.db, "project_insights", "verification_result", "text not null default ''"); err != nil {
		return fmt.Errorf("add insight verification result: %w", err)
	}
	if err := ensureColumn(ctx, s.db, "project_insights", "verification_note", "text not null default ''"); err != nil {
		return fmt.Errorf("add insight verification note: %w", err)
	}
	if err := ensureColumn(ctx, s.db, "project_insights", "verified_at", "datetime"); err != nil {
		return fmt.Errorf("add insight verified at: %w", err)
	}
	for _, column := range []string{"evidence", "acceptance_criteria"} {
		if err := ensureColumn(ctx, s.db, "project_insights", column, "text not null default ''"); err != nil {
			return fmt.Errorf("add insight %s: %w", column, err)
		}
	}
	// project_insight_suppressions：编辑旧文案映射，只在建议/任务仍需防重时生效。
	// 用户编辑了建议（title/summary 变了），旧指纹（编辑前的原文）记进来，否则下次扫描
	// 会把编辑前的写法当成一条新建议再报一次，与编辑后的卡片并存。
	// 用户显式「不再提示」不走这张表：它落在 project_insights.status='dismissed' 上，
	// 因为那条建议本身还要在折叠区展示、还要可恢复。
	if _, err := s.db.ExecContext(ctx, `create table if not exists project_insight_suppressions (
		project_id text not null references projects(id) on delete cascade,
		fingerprint text not null,
		reason text not null default '',
		created_at datetime not null,
		primary key (project_id, fingerprint)
	);`); err != nil {
		return fmt.Errorf("create insight suppressions: %w", err)
	}
	if err := ensureColumn(ctx, s.db, "project_insight_suppressions", "canonical_fingerprint", "text not null default ''"); err != nil {
		return fmt.Errorf("add insight canonical fingerprint: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `create index if not exists insight_suppressions_canonical on project_insight_suppressions(project_id,canonical_fingerprint)`); err != nil {
		return fmt.Errorf("index insight canonical fingerprint: %w", err)
	}
	// 服务启动时，上次遗留的 pending 验证必然已不在此进程内跑（进程重启即中止），
	// 一律回退为未验证，避免前端对该建议永久轮询"验证中"。
	if _, err := s.db.ExecContext(ctx, `update project_insights set verification_result='' where verification_result='pending'`); err != nil {
		return fmt.Errorf("clear orphaned insight verifications: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `update project_insight_verification_runs set status='failed',error='验证被中断，请重新发起',message='验证被中断',completed_at=? where status='running'`, time.Now().UTC()); err != nil {
		return fmt.Errorf("clear orphaned insight verification runs: %w", err)
	}
	// 服务启动时，上次运行遗留的 "running" 扫描行必然已不在此进程内跑（进程重启即中止）。
	// 一律置为 failed，避免 triggerInsightScan 因残留 running 行而对该项目永久 409。
	if _, err := s.db.ExecContext(ctx, `update project_insight_scans set status='failed',error='分析被中断，请重新发起',completed_at=? where status='running'`, time.Now().UTC()); err != nil {
		return fmt.Errorf("clear orphaned insight scans: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `pragma table_info(conversations)`)
	if err != nil {
		return fmt.Errorf("inspect conversations schema: %w", err)
	}
	defer rows.Close()
	hasPermissionMode, hasTitle, hasLastActivity, hasAgentID := false, false, false, false
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue any
		var primaryKey int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			return fmt.Errorf("read conversations schema: %w", err)
		}
		if name == "permission_mode" {
			hasPermissionMode = true
		}
		if name == "title" {
			hasTitle = true
		}
		if name == "last_activity_at" {
			hasLastActivity = true
		}
		if name == "agent_id" {
			hasAgentID = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate conversations schema: %w", err)
	}
	if !hasPermissionMode {
		if _, err := s.db.ExecContext(ctx, `alter table conversations add column permission_mode text not null default 'approval_required'`); err != nil {
			return fmt.Errorf("add conversation permission mode: %w", err)
		}
	}
	if !hasTitle {
		if _, err := s.db.ExecContext(ctx, `alter table conversations add column title text not null default '新会话'`); err != nil {
			return fmt.Errorf("add conversation title: %w", err)
		}
	}
	if !hasLastActivity {
		if _, err := s.db.ExecContext(ctx, `alter table conversations add column last_activity_at datetime`); err != nil {
			return fmt.Errorf("add conversation last activity: %w", err)
		}
	}
	if !hasAgentID {
		if _, err := s.db.ExecContext(ctx, `alter table conversations add column agent_id text not null default 'claude-code'`); err != nil {
			return fmt.Errorf("add conversation agent id: %w", err)
		}
	}
	rows.Close()
	for _, column := range []struct {
		name       string
		definition string
	}{
		{"agent_session_id", "text not null default ''"},
		{"agent_initialized", "integer not null default 0"},
		{"agent_runtime_id", "text not null default ''"},
		{"execution_policy", "text not null default 'approval_required'"},
		{"active_workspace_id", "text not null default ''"},
		// 会话级模型覆盖：空串表示跟随项目配置 / CLI 默认（与 permission_mode 一样
		// 是"用户随时可切的执行参数"，不是凭据，故不进 agent_profile_revisions）。
		{"model_override", "text not null default ''"},
		// 会话回退把原生会话重置之后，用它标记"下一轮必须把保留的对话历史喂回去"。
		{"pending_context_rebuild", "integer not null default 0"},
		// 最近一次回退的落点与时刻：比"落点"晚、但发生在"回退时刻"之前的内容属于被丢掉的历史
		// （见 checkpointVisibility）。落点必须存下来，不能由节点状态推导 —— 回退后再成功跑
		// 一轮会生成新节点，那时"最新节点"会越过被丢掉的区间，让它重新出现。
		{"checkpoint_hidden_after", "datetime"},
		{"checkpoint_rewound_at", "datetime"},
	} {
		if err := ensureColumn(ctx, s.db, "conversations", column.name, column.definition); err != nil {
			return fmt.Errorf("add conversation %s: %w", column.name, err)
		}
	}
	if err := s.migrateRunWorkspaceColumns(ctx); err != nil {
		return err
	}
	// 回填会话回退的可见性落点：升级前用"最新 active 节点"推导边界，现在把它固化到会话行上
	// （否则已回退过的会话会突然变成"什么都看得见"）。放在这里而不是 migrateCheckpoints：
	// 那一步在这批列加上之前就跑完了，会话行上的列还不存在。
	if _, err := s.db.ExecContext(ctx, `update conversations set checkpoint_hidden_after=coalesce((select cc.created_at from conversation_checkpoints cc where cc.conversation_id=conversations.id and cc.status='active' order by cc.created_at desc,cc.id desc limit 1), checkpoint_rewound_at) where checkpoint_hidden_after is null and checkpoint_rewound_at is not null`); err != nil {
		return fmt.Errorf("backfill checkpoint visibility: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `update conversations set agent_session_id=case when agent_session_id='' then claude_session_id else agent_session_id end, agent_initialized=case when agent_initialized=0 then claude_initialized else agent_initialized end, agent_runtime_id=case when agent_runtime_id='' then coalesce((select nullif(runner_id,'') from projects where projects.id=conversations.project_id),(select runner from projects where projects.id=conversations.project_id),'') else agent_runtime_id end, execution_policy=case when execution_policy='' or execution_policy='approval_required' then permission_mode else execution_policy end`); err != nil {
		return fmt.Errorf("backfill agent conversation fields: %w", err)
	}
	// Every existing conversation starts with an explicit generation for the
	// project's shared directory. Future isolated worktrees will create a new
	// generation instead of mutating a Run's historical workspace snapshot.
	if _, err := s.db.ExecContext(ctx, `insert or ignore into conversation_workspaces (id,conversation_id,generation,mode,path,branch,base_revision,state,created_at)
		select 'project-shared:' || c.id,c.id,1,'project_shared',p.path,p.git_branch,'','ready',c.created_at
		from conversations c join projects p on p.id=c.project_id`); err != nil {
		return fmt.Errorf("backfill shared conversation workspaces: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `update conversations set active_workspace_id='project-shared:' || id where active_workspace_id=''`); err != nil {
		return fmt.Errorf("bind shared conversation workspaces: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `update runs set workspace_id=coalesce(nullif((select active_workspace_id from conversations where conversations.id=runs.conversation_id),''),''), workspace_path=coalesce(nullif((select path from conversation_workspaces where id=(select active_workspace_id from conversations where conversations.id=runs.conversation_id)),''),workspace_path), workspace_branch=coalesce(nullif((select branch from conversation_workspaces where id=(select active_workspace_id from conversations where conversations.id=runs.conversation_id)),''),workspace_branch), workspace_base_revision=coalesce(nullif((select base_revision from conversation_workspaces where id=(select active_workspace_id from conversations where conversations.id=runs.conversation_id)),''),workspace_base_revision) where workspace_id=''`); err != nil {
		return fmt.Errorf("backfill run workspace snapshots: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `update runs set agent_id=coalesce(nullif((select agent_id from conversations where conversations.id=runs.conversation_id),''),'claude-code'), agent_runtime_id=coalesce(nullif((select agent_runtime_id from conversations where conversations.id=runs.conversation_id),''),''), execution_policy=coalesce(nullif((select execution_policy from conversations where conversations.id=runs.conversation_id),''),'approval_required') where agent_runtime_id=''`); err != nil {
		return fmt.Errorf("backfill agent run fields: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `create unique index if not exists conversations_agent_session_unique on conversations(agent_runtime_id,agent_id,agent_session_id) where agent_session_id<>''`); err != nil {
		return fmt.Errorf("create agent session index: %w", err)
	}
	messageColumns, err := s.db.QueryContext(ctx, `pragma table_info(messages)`)
	if err != nil {
		return fmt.Errorf("inspect messages schema: %w", err)
	}
	hasMessageParent, hasMessageRun := false, false
	for messageColumns.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue any
		var primaryKey int
		if err := messageColumns.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			messageColumns.Close()
			return fmt.Errorf("read messages schema: %w", err)
		}
		if name == "parent_tool_use_id" {
			hasMessageParent = true
		}
		if name == "run_id" {
			hasMessageRun = true
		}
	}
	if err := messageColumns.Err(); err != nil {
		messageColumns.Close()
		return fmt.Errorf("iterate messages schema: %w", err)
	}
	messageColumns.Close()
	if !hasMessageParent {
		if _, err := s.db.ExecContext(ctx, `alter table messages add column parent_tool_use_id text not null default ''`); err != nil {
			return fmt.Errorf("add message parent tool use id: %w", err)
		}
	}
	if !hasMessageRun {
		if _, err := s.db.ExecContext(ctx, `alter table messages add column run_id text not null default ''`); err != nil {
			return fmt.Errorf("add message run id: %w", err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `create index if not exists messages_run_user_created on messages(run_id,created_at,id) where role='user'`); err != nil {
		return fmt.Errorf("index user messages by run: %w", err)
	}
	if err := ensureColumn(ctx, s.db, "messages", "attachments", "text not null default '[]'"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "messages", "client_request_id", "text not null default ''"); err != nil {
		return fmt.Errorf("add message client request id: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `create unique index if not exists messages_conversation_client_request_unique on messages(conversation_id,client_request_id) where client_request_id<>''`); err != nil {
		return fmt.Errorf("create message client request index: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `update conversations set last_activity_at=coalesce(last_activity_at,(select max(created_at) from messages where messages.conversation_id=conversations.id),created_at)`); err != nil {
		return fmt.Errorf("backfill conversation activity: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `update conversations set title=coalesce(nullif((select substr(trim(content),1,80) from messages where messages.conversation_id=conversations.id and role='user' order by created_at limit 1),''),'新会话') where title='' or title='新会话'`); err != nil {
		return fmt.Errorf("backfill conversation title: %w", err)
	}
	// Ensure shortcut_projects has the required project_id column.
	// An older database may have a shortcut_projects table without it.
	if err := s.ensureShortcutProjectID(ctx); err != nil {
		return fmt.Errorf("ensure shortcut_projects schema: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `create index if not exists conversations_project_activity on conversations(project_id,last_activity_at desc)`); err != nil {
		return fmt.Errorf("create conversation activity index: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `create index if not exists shortcuts_visible on shortcuts(scope,enabled,pinned,sort_order);
create index if not exists shortcut_projects_project on shortcut_projects(project_id);
create index if not exists shortcut_runs_conversation on shortcut_runs(conversation_id,created_at desc);
create index if not exists shortcut_audit_events_shortcut on shortcut_audit_events(shortcut_id,created_at desc);
create index if not exists messages_conversation_primary_created on messages(conversation_id,parent_tool_use_id,created_at desc);`); err != nil {
		return fmt.Errorf("create shortcut indexes: %w", err)
	}
	if err := s.migrateTasks(ctx); err != nil {
		return err
	}
	if err := s.migrateRemoteControl(ctx); err != nil {
		return fmt.Errorf("migrate remote control: %w", err)
	}
	if err := s.migrateScheduledTasks(ctx); err != nil {
		return err
	}
	if err := s.migrateOrchestration(ctx); err != nil {
		return err
	}
	if err := s.migrateTaskExecution(ctx); err != nil {
		return err
	}
	if err := s.migrateWorkspaceAdmissions(ctx); err != nil {
		return err
	}
	if err := s.migrateSupervisionRuns(ctx); err != nil {
		return err
	}
	if err := s.migrateSupervision(ctx); err != nil {
		return err
	}
	if err := s.migrateNotifications(ctx); err != nil {
		return err
	}
	// 通知没有指向 projects 的外键，删项目时级联带不走它们；这里清掉修复之前
	// 就已经失去项目的遗留行，避免通知中心一直显示点开即 404 的条目。
	if err := s.pruneOrphanedNotifications(ctx); err != nil {
		return fmt.Errorf("prune orphaned notifications: %w", err)
	}
	if err := s.migrateAgentInstallations(ctx); err != nil {
		return err
	}
	if err := s.migrateRunnerInstallGrants(ctx); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `create table if not exists conversation_model_settings (conversation_id text primary key references conversations(id) on delete cascade, reasoning_effort text not null default '')`); err != nil {
		return fmt.Errorf("create conversation model settings: %w", err)
	}
	return s.migrateGit(ctx)
}

// ensureShortcutProjectID verifies the shortcut_projects table has the
// project_id column and adds it if missing. This guards against databases
// created before the column was part of the schema.
func (s *Server) ensureShortcutProjectID(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `pragma table_info(shortcut_projects)`)
	if err != nil {
		// Unexpected error reading schema (e.g. database corruption).
		return fmt.Errorf("inspect shortcut_projects schema: %w", err)
	}
	defer rows.Close()
	hasProjectID := false
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue any
		var primaryKey int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			return fmt.Errorf("read shortcut_projects schema: %w", err)
		}
		if name == "project_id" {
			hasProjectID = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate shortcut_projects schema: %w", err)
	}
	if !hasProjectID {
		// The table exists but is missing project_id. Since SQLite does not
		// support adding columns with foreign-key constraints via ALTER TABLE,
		// and this table only contains association data (no independent
		// meaning), we drop and recreate it. Shortcut-to-project bindings
		// will be re-established when the user saves each shortcut again.
		if _, err := s.db.ExecContext(ctx, `drop table if exists shortcut_projects;
create table shortcut_projects (shortcut_id text not null references shortcuts(id) on delete cascade, project_id text not null references projects(id) on delete cascade, primary key (shortcut_id,project_id))`); err != nil {
			return fmt.Errorf("rebuild shortcut_projects: %w", err)
		}
	}
	return nil
}

func (s *Server) recoverInterruptedRuns(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin interrupted run recovery: %w", err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `select id,conversation_id from runs where status in ('queued','running') and not exists(select 1 from supervision_run_links l where l.run_id=runs.id)`)
	if err != nil {
		return fmt.Errorf("list interrupted runs: %w", err)
	}
	type interruptedRun struct{ id, conversationID string }
	runs := []interruptedRun{}
	for rows.Next() {
		var run interruptedRun
		if err := rows.Scan(&run.id, &run.conversationID); err != nil {
			rows.Close()
			return fmt.Errorf("read interrupted run: %w", err)
		}
		runs = append(runs, run)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close interrupted run list: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate interrupted runs: %w", err)
	}
	now := time.Now().UTC()
	if len(runs) > 0 {
		if _, err := tx.ExecContext(ctx, `update shortcut_runs set status='interrupted',completed_at=? where status in ('accepted','queued','running') and run_id in (select id from runs where status in ('queued','running') and not exists(select 1 from supervision_run_links l where l.run_id=runs.id))`, now); err != nil {
			return fmt.Errorf("mark interrupted shortcut runs: %w", err)
		}
		for _, run := range runs {
			if err := s.finishTaskRunTx(ctx, tx, run.id, "interrupted", "控制服务在任务完成前已重启，任务已中断。", now); err != nil {
				return fmt.Errorf("mark interrupted task run: %w", err)
			}
			if err := s.finishScheduledTaskRunTx(ctx, tx, run.id, "interrupted", "Milevia was closed before the scheduled task completed.", now); err != nil {
				return fmt.Errorf("mark interrupted scheduled task run: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `update runs set status='interrupted',completed_at=? where status in ('queued','running') and not exists(select 1 from supervision_run_links l where l.run_id=runs.id)`, now); err != nil {
			return fmt.Errorf("mark interrupted runs: %w", err)
		}
		for _, run := range runs {
			// Usage can be persisted after the CLI exits but before finishRun gets
			// its transaction. Reconcile it before releasing the admission lease.
			if err := s.reconcileQuotaUsageTx(ctx, tx, run.id); err != nil {
				return fmt.Errorf("reconcile interrupted run quota usage: %w", err)
			}
			if err := s.releaseQuotaReservations(ctx, tx, run.id); err != nil {
				return fmt.Errorf("release interrupted run quota reservations: %w", err)
			}
			if err := s.completeRevocationJobsForRunTx(ctx, tx, run.id); err != nil {
				return fmt.Errorf("complete interrupted run revocation: %w", err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `update conversations set status='idle' where status='running' and not exists(select 1 from supervision_run_links l join runs r on r.id=l.run_id where l.conversation_id=conversations.id and r.status in ('queued','running'))`); err != nil {
		return fmt.Errorf("release interrupted conversations: %w", err)
	}
	for _, run := range runs {
		if _, err := tx.ExecContext(ctx, `insert into events (id,conversation_id,run_id,type,payload,created_at) values (?,?,?,?,?,?)`, uuid.NewString(), run.conversationID, run.id, "run.interrupted", mustJSON(map[string]string{"status": "interrupted", "error": "控制服务在任务完成前已重启，任务已中断。"}), now); err != nil {
			return fmt.Errorf("record interrupted run: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit interrupted run recovery: %w", err)
	}
	// 通知：中断恢复后任务状态变为 action_required
	for _, run := range runs {
		var taskID, taskStatus string
		if err := s.db.QueryRowContext(s.runtimeCtx, `select task_id from task_runs where run_id=?`, run.id).Scan(&taskID); err != nil || taskID == "" {
			continue
		}
		if err := s.db.QueryRowContext(s.runtimeCtx, `select status from tasks where id=?`, taskID).Scan(&taskStatus); err != nil {
			continue
		}
		s.notifyTaskStatusChange(s.runtimeCtx, taskID, taskStatus)
	}
	return nil
}

func validPermissionMode(mode string) bool {
	return mode == "approval_required" || mode == "full_control" || mode == "read_only" || mode == "workspace_write"
}

// validAgentPolicy 现在读工具目录（agent_catalog.go），因为"某个工具支持哪些权限
// 模式"与"支持哪些工具"是同一类事实，必须只有一份。

func (c Conversation) sessionID() string {
	if c.AgentSessionID != "" {
		return c.AgentSessionID
	}
	return c.ClaudeSessionID
}

func (c Conversation) initialized() bool { return c.AgentInitialized || c.ClaudeInitialized }

func (c Conversation) executionPolicy() string {
	// Rows inserted by pre-migration callers have the new column's default but
	// no agent session yet. Their legacy permission is still authoritative.
	if c.AgentSessionID == "" {
		return c.PermissionMode
	}
	if c.ExecutionPolicy != "" {
		return c.ExecutionPolicy
	}
	return c.PermissionMode
}

func (s *Server) listDirectories(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	runnerID := r.URL.Query().Get("runner")
	if path == "" {
		path = s.config.AllowedRoot
	}
	// For SSH runners, use SFTP to list remote directories.
	if strings.HasPrefix(runnerID, "ssh-") {
		runner, ok := s.runnerRegistry.get(runnerID)
		if !ok {
			writeError(w, http.StatusBadRequest, errors.New("runner not found"))
			return
		}
		if sshR, ok := runner.(*sshRunner); ok {
			if r.URL.Query().Get("path") == "" {
				path = sshR.rootPath
			}
			path, err := sshR.canonicalProjectPath(r.Context(), path)
			if err != nil {
				writeError(w, http.StatusBadRequest, err)
				return
			}
			entries, err := sshR.client.readDir(r.Context(), path)
			if err != nil {
				writeError(w, http.StatusBadRequest, fmt.Errorf("无法读取远程目录：%w", err))
				return
			}
			// 远端路径必须用 "/" 分隔（buildRemoteDirItems 内部走 path 包）。
			// 此前用 filepath.Join 在 Windows 上产出 "\home\..."，浏览器回传后
			// readlink -f 把反斜杠当字面字符，解析结果越出 rootPath。
			items := buildRemoteDirItems(path, entries)
			parent := pathpkg.Dir(path)
			meta, _ := s.runnerRegistry.getMeta(runnerID)
			rootPath := "/"
			if len(meta.Roots) > 0 {
				rootPath = meta.Roots[0].Path
			}
			if !strings.HasPrefix(parent, rootPath) {
				parent = rootPath
			}
			writeJSON(w, http.StatusOK, map[string]any{"path": path, "parent": parent, "directories": items})
			return
		}
	}
	path, err := s.allowedPathForRunner(path, runnerID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	type item struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	items := make([]item, 0)
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			items = append(items, item{Name: entry.Name(), Path: filepath.Join(path, entry.Name())})
		}
	}
	sort.Slice(items, func(i, j int) bool { return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name) })
	// 计算 parent：不允许越过 runner 的任意一个 root
	parent := filepath.Dir(path)
	if isWSLUncPath(path) {
		// WSL UNC runner：EvalSymlinks 不可靠，parent 用字符串前缀判定，不越过任何 UNC root。
		if meta, ok := s.runnerRegistry.getMeta(runnerID); ok && len(meta.Roots) > 0 {
			withinUnc := false
			for _, root := range meta.Roots {
				if wslPathWithin(root.Path, parent) {
					withinUnc = true
					break
				}
			}
			if withinUnc {
				parent = wslUncNormalize(parent)
			} else {
				// parent 越过了所有 root，回退到当前路径所属的 root
				for _, root := range meta.Roots {
					if wslPathWithin(root.Path, wslUncNormalize(path)) {
						parent = wslUncNormalize(root.Path)
						break
					}
				}
			}
		} else {
			parent = wslUncNormalize(parent)
		}
	} else if meta, ok := s.runnerRegistry.getMeta(runnerID); ok && len(meta.Roots) > 0 {
		withinRoot := false
		for _, root := range meta.Roots {
			resolvedRoot, err := filepath.EvalSymlinks(root.Path)
			if err != nil {
				continue
			}
			if parent == resolvedRoot || strings.HasPrefix(parent, resolvedRoot+string(os.PathSeparator)) {
				withinRoot = true
				break
			}
		}
		if !withinRoot {
			// parent 越过了所有 root，回退到当前路径所属的 root
			for _, root := range meta.Roots {
				resolvedRoot, err := filepath.EvalSymlinks(root.Path)
				if err != nil {
					continue
				}
				if path == resolvedRoot || strings.HasPrefix(path, resolvedRoot+string(os.PathSeparator)) {
					parent = resolvedRoot
					break
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "parent": parent, "directories": items})
}

func (s *Server) createDirectory(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Path   string `json:"path"`
		Runner string `json:"runner"`
	}
	if !decode(w, r, &input) {
		return
	}
	runnerID := input.Runner
	if runnerID == "" {
		runnerID = s.localRunnerID()
	}
	if input.Path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path 必填"))
		return
	}
	// 校验文件夹名称
	name := filepath.Base(input.Path)
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") ||
		strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
		writeError(w, http.StatusBadRequest, errors.New("文件夹名称无效"))
		return
	}
	// SSH runner
	if strings.HasPrefix(runnerID, "ssh-") {
		runner, ok := s.runnerRegistry.get(runnerID)
		if !ok {
			writeError(w, http.StatusBadRequest, errors.New("未找到运行环境"))
			return
		}
		sshR, ok := runner.(*sshRunner)
		if !ok {
			writeError(w, http.StatusBadRequest, errors.New("运行环境不是 SSH 类型"))
			return
		}
		// 校验父目录路径在 SSH root 范围内
		parentPath := pathpkg.Dir(input.Path)
		resolvedParent, err := sshR.canonicalProjectPath(r.Context(), parentPath)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		fullPath := pathpkg.Join(resolvedParent, name)
		sftpClient, err := sshR.client.getSFTPClient(r.Context())
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		// 检查是否已存在
		if info, err := sftpClient.Stat(fullPath); err == nil {
			if info.IsDir() {
				writeError(w, http.StatusConflict, errors.New("目录已存在"))
			} else {
				writeError(w, http.StatusConflict, errors.New("同名文件已存在"))
			}
			return
		}
		if err := sftpClient.Mkdir(fullPath); err != nil {
			// SFTP Mkdir 在目录已存在时可能返回错误，尝试 Stat 区分
			if info, statErr := sftpClient.Stat(fullPath); statErr == nil && info.IsDir() {
				writeError(w, http.StatusConflict, errors.New("目录已存在"))
				return
			}
			writeError(w, http.StatusBadRequest, fmt.Errorf("无法创建远程目录：%w", err))
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"path": fullPath, "name": name})
		return
	}
	// 本地 runner
	parentPath := filepath.Dir(input.Path)
	resolvedParent, err := s.allowedPathForRunner(parentPath, runnerID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	fullPath := filepath.Join(resolvedParent, name)
	// 检查是否已存在
	if info, err := os.Stat(fullPath); err == nil {
		if info.IsDir() {
			writeError(w, http.StatusConflict, errors.New("目录已存在"))
		} else {
			writeError(w, http.StatusConflict, errors.New("同名文件已存在"))
		}
		return
	}
	if err := os.Mkdir(fullPath, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			writeError(w, http.StatusConflict, errors.New("目录已存在"))
			return
		}
		writeError(w, http.StatusBadRequest, fmt.Errorf("无法创建目录：%w", err))
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"path": fullPath, "name": name})
}

func (s *Server) validateProject(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Path   string `json:"path"`
		Runner string `json:"runner"`
	}
	if !decode(w, r, &input) {
		return
	}
	runnerID := input.Runner
	if runnerID == "" {
		runnerID = s.localRunnerID()
	}
	// For SSH runners, validate via SSH.
	if strings.HasPrefix(runnerID, "ssh-") {
		runner, ok := s.runnerRegistry.get(runnerID)
		if !ok {
			writeError(w, http.StatusBadRequest, errors.New("runner not found"))
			return
		}
		sshR, ok := runner.(*sshRunner)
		if !ok {
			writeError(w, http.StatusBadRequest, errors.New("runner is not an SSH runner"))
			return
		}
		path, err := sshR.canonicalProjectPath(r.Context(), input.Path)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if _, err := sshR.client.readDir(r.Context(), path); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("无法访问远程目录：%w", err))
			return
		}
		branch, gitReady := "", false
		if out, err := sshR.client.execCommand(r.Context(), fmt.Sprintf("cd %s && git rev-parse --abbrev-ref HEAD 2>/dev/null", shellQuote(path))); err == nil {
			branch = strings.TrimSpace(string(out))
			gitReady = branch != ""
		}
		if !gitReady {
			branch = "非 Git 目录"
		}
		var claudeVersion, codexVersion string
		var probes sync.WaitGroup
		probes.Go(func() { claudeVersion = sshR.Version(r.Context()) })
		probes.Go(func() { codexVersion = sshR.CodexVersion(r.Context()) })
		probes.Wait()
		claudeReady, codexReady := claudeVersion != "", codexVersion != ""
		meta, _ := s.runnerRegistry.getMeta(runnerID)
		writeJSON(w, http.StatusOK, map[string]any{
			"path":          path,
			"name":          pathpkg.Base(path),
			"gitReady":      gitReady,
			"gitBranch":     branch,
			"claudeReady":   claudeReady,
			"codexReady":    codexReady,
			"agentReady":    claudeReady || codexReady,
			"performance":   "remote",
			"runnerName":    meta.Name,
			"claudeVersion": claudeVersion,
			"codexVersion":  codexVersion,
		})
		return
	}
	path, err := s.allowedPathForRunner(input.Path, runnerID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		writeError(w, http.StatusBadRequest, errors.New("directory does not exist or is not accessible"))
		return
	}
	branch, gitReady := gitBranch(r.Context(), path)
	target := s.resolveAgentTargetEnv(runnerID, path)
	claudeReady, codexReady := s.agentCLIReady(r.Context(), target)
	claudeVersion, codexVersion := s.agentCLIVersion(r.Context(), target)
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "name": filepath.Base(path), "gitReady": gitReady, "gitBranch": branch, "claudeReady": claudeReady, "codexReady": codexReady, "agentReady": claudeReady || codexReady, "claudeVersion": claudeVersion, "codexVersion": codexVersion})
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Path   string `json:"path"`
		Name   string `json:"name"`
		Runner string `json:"runner"`
	}
	if !decode(w, r, &input) {
		return
	}
	runnerID := input.Runner
	if runnerID == "" {
		runnerID = s.localRunnerID()
	}
	// For SSH runners, skip local path validation.
	if strings.HasPrefix(runnerID, "ssh-") {
		s.projectLifecycleMu.Lock()
		projectRunner, ok := s.runnerRegistry.get(runnerID)
		s.projectLifecycleMu.Unlock()
		if !ok {
			writeError(w, http.StatusBadRequest, errors.New("runner not found"))
			return
		}
		sshR, ok := projectRunner.(*sshRunner)
		if !ok {
			writeError(w, http.StatusBadRequest, errors.New("runner is not an SSH runner"))
			return
		}
		path, err := sshR.canonicalProjectPath(r.Context(), input.Path)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		var claudeReady, codexReady bool
		var branch string
		var probes sync.WaitGroup
		probes.Go(func() { claudeReady = sshR.Ready(r.Context()) })
		probes.Go(func() { codexReady = sshR.CodexReady(r.Context()) })
		probes.Go(func() {
			if out, err := sshR.client.execCommand(r.Context(), fmt.Sprintf("cd %s && git rev-parse --abbrev-ref HEAD 2>/dev/null", shellQuote(path))); err == nil {
				branch = strings.TrimSpace(string(out))
			}
		})
		probes.Wait()
		if branch == "" {
			branch = "非 Git 目录"
		}
		name := strings.TrimSpace(input.Name)
		if name == "" {
			name = pathpkg.Base(path)
		}
		// 这把锁覆盖注册校验与数据库写入。上面的 SSH 调用不会因此拖慢
		// 其它项目的激活或发送。
		s.projectLifecycleMu.Lock()
		defer s.projectLifecycleMu.Unlock()
		if current, ok := s.runnerRegistry.get(runnerID); !ok || current != sshR {
			writeError(w, http.StatusConflict, errors.New("SSH 连接已变更，请重新选择项目"))
			return
		}
		meta, _ := s.runnerRegistry.getMeta(runnerID)
		p := Project{
			ID:          uuid.NewString(),
			Name:        name,
			Path:        path,
			PathDisplay: meta.Name + ":" + path,
			Runner:      runnerID,
			RunnerID:    runnerID,
			GitBranch:   branch,
			ClaudeReady: claudeReady,
			CodexReady:  codexReady,
			AgentReady:  claudeReady || codexReady,
			CreatedAt:   time.Now().UTC(),
		}
		s.decorateProjectPresentation(&p)
		_, err = s.db.ExecContext(r.Context(), `insert into projects (id,name,path,runner,runner_id,git_branch,claude_ready,created_at) values ($1,$2,$3,$4,$5,$6,$7,$8)`, p.ID, p.Name, p.Path, p.Runner, p.RunnerID, p.GitBranch, p.ClaudeReady, p.CreatedAt)
		if err != nil {
			var existing Project
			lookupErr := s.db.QueryRowContext(r.Context(), `select id,name,path,runner,git_branch,claude_ready,created_at from projects where path=$1 and runner=$2`, path, runnerID).Scan(&existing.ID, &existing.Name, &existing.Path, &existing.Runner, &existing.GitBranch, &existing.ClaudeReady, &existing.CreatedAt)
			if lookupErr == nil {
				existing.RunnerID = existing.Runner
				s.decorateProjectPresentation(&existing)
				existing.ClaudeReady, existing.CodexReady = claudeReady, codexReady
				existing.AgentReady = claudeReady || codexReady
				writeJSON(w, http.StatusOK, existing)
				return
			}
			writeError(w, http.StatusConflict, fmt.Errorf("create project: %w", err))
			return
		}
		writeJSON(w, http.StatusCreated, p)
		return
	}
	// 创建 WSL 项目依赖 wsl-local runner 的 roots 做范围校验与就绪探测；若启动期未注册
	// （WSL 冷启动超时），这里先按需补注册，避免"无法创建/加载 WSL 项目"。
	if runnerID == "wsl-local" {
		s.ensureWSLRunner()
	}
	path, err := s.allowedPathForRunner(input.Path, runnerID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	branch, gitReady := gitBranch(r.Context(), path)
	target := s.resolveAgentTargetEnv(runnerID, path)
	claudeReady, codexReady := s.agentCLIReady(r.Context(), target)
	// 不在加载时强制要求本机已装 Claude/Codex：环境不可用时项目照常登记，就绪度如实回落，
	// 用户后续可在 CLI 工具管理页安装，或直接加载空目录/非 git 项目。
	name := strings.TrimSpace(input.Name)
	if name == "" {
		name = filepath.Base(path)
	}
	if !gitReady {
		branch = "非 Git 目录"
	}
	p := Project{ID: uuid.NewString(), Name: name, Path: path, PathDisplay: filepath.Base(path), Runner: runnerID, RunnerID: runnerID, GitBranch: branch, ClaudeReady: claudeReady, CodexReady: codexReady, AgentReady: claudeReady || codexReady, CreatedAt: time.Now().UTC()}
	s.decorateProjectPresentation(&p)
	_, err = s.db.ExecContext(r.Context(), `insert into projects (id,name,path,runner,runner_id,git_branch,claude_ready,created_at) values ($1,$2,$3,$4,$5,$6,$7,$8)`, p.ID, p.Name, p.Path, p.Runner, p.RunnerID, p.GitBranch, p.ClaudeReady, p.CreatedAt)
	if err != nil {
		var existing Project
		lookupErr := s.db.QueryRowContext(r.Context(), `select id,name,path,runner,git_branch,claude_ready,created_at from projects where path=$1 and runner=$2`, path, runnerID).Scan(&existing.ID, &existing.Name, &existing.Path, &existing.Runner, &existing.GitBranch, &existing.ClaudeReady, &existing.CreatedAt)
		if lookupErr == nil {
			existing.RunnerID = existing.Runner
			s.decorateProjectPresentation(&existing)
			// 传入 createProject 已按目标环境计算的 codexReady，避免对 /mnt/ 项目重复探测本机 codex。
			s.decorateProjectAvailability(&existing, codexReady)
			writeJSON(w, http.StatusOK, existing)
			return
		}
		writeError(w, http.StatusConflict, fmt.Errorf("create project: %w", err))
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	if projectID == "" {
		writeError(w, http.StatusBadRequest, errors.New("project ID is required"))
		return
	}
	// Perform the destructive step (signal agent sessions, delete the project row
	// and its cascaded records, drop the workspace lease and managed-process
	// runner). deleteProjectLocked serializes it with message admission under
	// projectLifecycleMu so no new agent process can be started for the project
	// after it is gone; the lock is held only for this fast section, and final
	// process teardown runs in the background below.
	runners, conversationIDs, status, err := s.deleteProjectLocked(s.runtimeCtx, projectID)
	if status != http.StatusNoContent {
		writeError(w, status, err)
		return
	}
	// 项目通知已随事务删除：通知客户端重拉未读列表，别让角标停在旧数字。
	s.broadcastStateEvent(stEvNotifications, projectID)
	// 内存态的注入快照/免审批模式也在这里清掉（锁已全部释放，避免 mcpWriteMu→s.mu
	// 这类跨锁等待）。
	s.mu.Lock()
	delete(s.mcpLastInject, projectID)
	for conversationID := range conversationIDs {
		delete(s.mcpAutoApprove, conversationID)
	}
	s.mu.Unlock()

	// Background teardown: from this point the project row and its cascaded
	// conversations/runs are gone, so any new request to start a run is rejected
	// by projectRunManagerForExistingProject's existence check. Retire the
	// detached managed-process runner and wait for the signalled agent runs to
	// actually settle so a straggler cannot linger beyond the project's lifetime.
	// Both are tracked in runWG so Close() does not return until the project's
	// processes have actually been collected.
	for _, runner := range runners {
		if runner == nil {
			continue
		}
		s.runWG.Add(1)
		go func(runner projectRunnerInterface) {
			defer s.runWG.Done()
			_ = runner.Retire()
		}(runner)
	}
	if len(conversationIDs) > 0 {
		s.runWG.Add(1)
		go func() {
			defer s.runWG.Done()
			s.waitProjectAgentsStop(s.runtimeCtx, conversationIDs)
		}()
	}

	w.WriteHeader(http.StatusNoContent)
}

// deleteProjectLocked cancels and stops the project's agent sessions, then
// deletes the project row and its cascade, finally dropping the workspace lease
// and the managed-process runner. It acquires and releases projectLifecycleMu
// itself (via defer), serializing with message admission so no new agent process
// can be started for the project after it is gone. A future edit that adds an
// early return cannot accidentally skip the unlock and deadlock the server. It
// returns the released managed-process runner (nil if none), the set of
// conversation IDs that were active (empty if none), an HTTP status code
// (http.StatusNoContent on success), and the error to report when the status is
// not StatusNoContent.
func (s *Server) deleteProjectLocked(ctx context.Context, projectID string) (runners []projectRunnerInterface, conversationIDs map[string]struct{}, status int, resultErr error) {
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	var supervised bool
	if err := s.db.QueryRowContext(ctx, `select exists(select 1 from task_execution_claims c join tasks t on t.id=c.task_id where t.project_id=? and c.owner_kind='supervision')`, projectID).Scan(&supervised); err != nil {
		return nil, nil, http.StatusInternalServerError, err
	}
	if supervised {
		return nil, nil, http.StatusConflict, errTaskSupervised
	}
	releaseWorkspace, acquired := s.acquireProjectWorkspace(projectID, projectDeleteWorkspaceOwner)
	if !acquired {
		// Windows 上 WSL 项目的共享目录守卫由 wsl-local runner 承担。WSL 确实未安装时
		// 守卫无法建立（errSupervisionProcessUnsupported），删除会被误报成"工作区
		// 被占用"而永远完成不了。这种项目不可能有受守卫的进程，退回只取内存租约
		// 的准入：仍与消息准入互斥，但不再要求 WSL 侧的守卫。
		//
		// 只认「未安装」而不是「runner 未注册」：WSL 装了但探测失败（冷启动超时）时
		// 仍应保留守卫，等 runner 补注册后删除自然可用，避免绕过对真实 WSL 进程的隔离。
		if project, err := s.getProjectByID(ctx, projectID); err == nil && projectRunUsesWSLExec(project.Runner) && !wslInstalled() {
			log.Printf("[workspace] delete project %s without shared guard: WSL not installed", projectID)
			releaseWorkspace, acquired = s.acquireWorkspaceMode(projectID, projectDeleteWorkspaceOwner, false)
		}
	}
	if !acquired {
		return nil, nil, http.StatusConflict, s.projectWorkspaceOccupiedError(projectID)
	}
	defer releaseWorkspace()
	terminalDeletionStarted := false
	if s.terminals != nil {
		s.terminals.blockProject(projectID)
		terminalDeletionStarted = true
	}
	defer func() {
		if terminalDeletionStarted && status != http.StatusNoContent {
			s.terminals.restoreProject(projectID)
		}
	}()

	// Signal phase: cancel + stop every agent session for this project. These
	// calls do not wait for the processes to actually exit (they are fast),
	// which keeps the lock short and deletion responsive even when a project
	// has a long-running task. Final process teardown happens in the background.
	// Deleting is a user's explicit, idempotent intent rooted in the runtime
	// context, so a client disconnect mid-request cannot leave a half-deleted
	// project (processes stopped but the row still present).
	conversationIDs, err := s.signalProjectStop(ctx, projectID)
	if err != nil {
		return nil, nil, http.StatusConflict, fmt.Errorf("stop project agents: %w", err)
	}
	// 取消该项目运行中的优化建议扫描/复核：goroutine 会随 ctx 取消中止 agent 运行，
	// 避免删除项目后 agent 继续占用 runner/槽位跑无用功（其后续 DB 写因级联删除命中 0 行）。
	s.cancelInsightRun(projectID)
	// Stop project processes before removing their worktrees. A process with a
	// deleted cwd can outlive the project row and keep resources or locks alive.
	s.runManagersMu.RLock()
	managedRunners := make([]projectRunnerInterface, 0)
	for key, runner := range s.runManagers {
		if key == projectID || strings.HasPrefix(key, projectID+"|") {
			managedRunners = append(managedRunners, runner)
		}
	}
	s.runManagersMu.RUnlock()
	for _, runner := range managedRunners {
		if runner != nil {
			if err := runner.Retire(); err != nil {
				return nil, nil, http.StatusConflict, fmt.Errorf("stop project process: %w", err)
			}
		}
	}
	if s.terminals != nil {
		s.terminals.closeProject(projectID)
	}
	if err := s.removeProjectConversationWorktrees(ctx, projectID); err != nil {
		return nil, nil, http.StatusConflict, fmt.Errorf("clean project workspaces: %w", err)
	}
	// Foreign key cascades (on delete cascade) will clean up:
	//   conversations -> messages, runs, events, run_usage, run_model_usage
	//   shortcut_projects (via project_id), shortcut_runs (via conversation_id)
	//   tasks, task_runs, task_events, task_dependencies
	// MCP 各表都没有指向 projects 的外键，级联不会带走它们。先取出项目级定义与
	// OAuth 密文引用（删行之后引用就再也找不到），再在同一事务里删行。
	// mcpWriteMu 覆盖「快照 + 删除」整段：并发编辑会在快照之后引入新引用，或在快照
	// 之后把某条项目级 server 改成全局，前者导致密文永久残留、后者导致误吊销。
	s.mcpWriteMu.Lock()
	mcpLocked := true
	defer func() {
		if mcpLocked {
			s.mcpWriteMu.Unlock()
		}
	}()
	mcpServers, mcpTokens, mcpErr := s.projectMCPRowsForDeletion(ctx, projectID)
	if mcpErr != nil {
		return nil, nil, http.StatusInternalServerError, fmt.Errorf("inspect project MCP data: %w", mcpErr)
	}
	tx, txErr := s.db.BeginTx(ctx, nil)
	if txErr != nil {
		return nil, nil, http.StatusInternalServerError, txErr
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `delete from projects where id=$1`, projectID)
	if err != nil {
		return nil, nil, http.StatusInternalServerError, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return nil, nil, http.StatusInternalServerError, err
	}
	if changed != 1 {
		return nil, nil, http.StatusNotFound, errors.New("project not found")
	}
	// notifications 没有指向 projects 的外键（它冗余存了 project_name，以便在项目
	// 存在期间显示快照），所以级联不会带走它们。必须显式清理：否则通知中心会一直
	// 留着已删项目的条目，“查看”跳到不存在的项目、得到“项目不存在”的错误页。
	if _, err = tx.ExecContext(ctx, `delete from notifications where project_id<>'' and project_id=$1`, projectID); err != nil {
		return nil, nil, http.StatusInternalServerError, err
	}
	// 项目级 MCP：定义、项目开关、`.mcp.json` 放行设置、OAuth 令牌。全局定义与
	// 其它项目的定义不受影响。
	for _, statement := range []string{
		// 同时清理「其它项目」指向本项目 server 的历史孤儿绑定（修复前可写出这种行）。
		`delete from mcp_project_bindings where project_id=$1 or server_id in (select id from mcp_servers where scope='project' and project_id=$1)`,
		`delete from mcp_project_settings where project_id=$1`,
		`delete from mcp_oauth_tokens where server_id in (select id from mcp_servers where scope='project' and project_id=$1)`,
		`delete from mcp_servers where scope='project' and project_id=$1`,
	} {
		if _, err = tx.ExecContext(ctx, statement, projectID); err != nil {
			return nil, nil, http.StatusInternalServerError, fmt.Errorf("clean project MCP data: %w", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, http.StatusInternalServerError, err
	}
	// 密文回收必须在提交之后：项目行与 MCP 行都没了，失败只能记日志。用一个独立
	// 的后台超时上下文，避免请求 ctx 已取消时一条都回收不了。
	revokeCtx, revokeCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer revokeCancel()
	s.mcpOAuthLifecycleMu.Lock()
	for _, server := range mcpServers {
		s.cancelMCPServerFlows(server.ID)
		for _, ref := range collectSecretRefs(server.envRaw, server.headersRaw) {
			s.revokeProjectMCPCredential(revokeCtx, ref)
		}
	}
	s.mcpOAuthLifecycleMu.Unlock()
	for _, token := range mcpTokens {
		for _, ref := range []string{token.AccessTokenRef, token.RefreshTokenRef, token.ClientSecretRef} {
			s.revokeProjectMCPCredential(revokeCtx, ref)
		}
	}
	// MCP 行与密文都已处理完；终端/进程收尾不再需要占着 MCP 写锁。
	s.mcpWriteMu.Unlock()
	mcpLocked = false
	if s.terminals != nil {
		s.terminals.closeProject(projectID)
	}
	s.runManagersMu.Lock()
	for key, managedRunner := range s.runManagers {
		if key == projectID || strings.HasPrefix(key, projectID+"|") {
			runners = append(runners, managedRunner)
			delete(s.runManagers, key)
		}
	}
	s.runManagersMu.Unlock()
	s.closeProjectRunLogSubscribers(projectID)
	return runners, conversationIDs, http.StatusNoContent, nil
}

// signalProjectStop collects the project's agent sessions and issues
// cancellation / stop signals for them. All operations are non-blocking; this
// marks sessions as stopping and requests their contexts be cancelled, but does
// not wait for the underlying processes to reap. It returns the set of
// conversation IDs that were active so the caller can wait for them to settle
// in the background. The caller must hold projectLifecycleMu.
func (s *Server) signalProjectStop(ctx context.Context, projectID string) (map[string]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `select id from conversations where project_id=?`, projectID)
	if err != nil {
		return nil, err
	}
	conversationIDs := map[string]struct{}{}
	for rows.Next() {
		var conversationID string
		if err := rows.Scan(&conversationID); err != nil {
			rows.Close()
			return nil, err
		}
		conversationIDs[conversationID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	cancels := []context.CancelFunc{}
	sessions := []AgentSession{}
	runIDs := map[string]struct{}{}
	s.mu.Lock()
	for runID, conversationID := range s.runContexts {
		if _, ok := conversationIDs[conversationID]; ok {
			runIDs[runID] = struct{}{}
			if cancel := s.cancels[runID]; cancel != nil {
				cancels = append(cancels, cancel)
			}
		}
	}
	for conversationID, session := range s.sessions {
		if _, ok := conversationIDs[conversationID]; ok {
			session.markStopping()
			sessions = append(sessions, session.agent)
			if session.activeRunID != "" {
				runIDs[session.activeRunID] = struct{}{}
			}
		}
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	for _, session := range sessions {
		session.Stop()
	}
	for runID := range runIDs {
		s.resolveRunApprovals(runID, "deny")
	}
	return conversationIDs, nil
}

// waitProjectAgentsStop blocks until the in-memory runs and sessions that were
// signalled for deletion have fully settled. It is intended to run in a
// background goroutine (rooted at the service runtime context) so project
// deletion is not blocked by a slow-to-stop agent. The 15s cap bounds how long
// a straggler run may linger beyond the project's deletion. Note: the durable
// run rows are gone the moment the project row is cascade-deleted, so only the
// in-memory maps (runContexts / sessions) matter here.
func (s *Server) waitProjectAgentsStop(ctx context.Context, conversationIDs map[string]struct{}) {
	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.mu.Lock()
		active := false
		for _, conversationID := range s.runContexts {
			if _, ok := conversationIDs[conversationID]; ok {
				active = true
				break
			}
		}
		if !active {
			for conversationID := range s.sessions {
				if _, ok := conversationIDs[conversationID]; ok {
					active = true
					break
				}
			}
		}
		s.mu.Unlock()
		if !active {
			return
		}
		select {
		case <-waitCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

// listProjects 返回项目列表，**不做任何远端/跨端连通性探测**。
//
// 远端主机慢或离线时本接口仍在毫秒级返回，项目卡片不会被拖住：探活已拆到
// GET /api/projects/availability（见 project_availability.go）。因此这里只做本机
// exec.LookPath 级的廉价 codex 判定（整份列表只求值一次），远端/跨端 codex 就绪度
// 一律回落到"无法确定即不可用"，由 availability 接口单独提供、前端异步合并。
func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.projectRowsForListing(r.Context())
	if err != nil {
		writeError(w, 500, err)
		return
	}

	// 本机 codex 就绪只是 exec.LookPath（无远端 I/O），整个列表只求值一次。
	localCodexReady := false
	localCodexProbed := false
	for index := range projects {
		p := &projects[index]
		s.decorateProjectPresentation(p)
		probe := s.projectCodexProbe(p)
		switch {
		case probe.key == "":
			p.CodexReady = false
		case probe.local:
			if !localCodexProbed {
				localCodexProbed = true
				localCodexReady = probe.run(r.Context())
			}
			p.CodexReady = localCodexReady
		default:
			// 远端 / 跨端：不在列表接口同步探测，交由 availability 接口。
			p.CodexReady = false
		}
		p.AgentReady = p.ClaudeReady || p.CodexReady
	}
	writeJSON(w, 200, projects)
}

// getProject returns a single project by ID. Unlike listProjects it performs no
// remote Codex/Claude readiness probing, so it returns immediately even when an
// SSH runner is slow or unreachable. Callers that need the current readiness
// state should use GET /api/projects/availability instead.
func (s *Server) getProject(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	if projectID == "" {
		writeError(w, http.StatusBadRequest, errors.New("project ID is required"))
		return
	}
	p, err := s.getProjectByID(r.Context(), projectID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("project not found"))
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.decorateProjectPresentation(&p)
	// agentReady falls back to the persisted claude_ready flag; remote codex
	// readiness is intentionally not probed here.
	p.AgentReady = p.ClaudeReady
	writeJSON(w, 200, p)
}

// setProjectDefaultProfile sets (or clears, with profileId "") the agent profile
// applied to new conversations in a project. This is the "一键应用到项目" entry
// point: set it once and every subsequent conversation for that project uses the
// chosen profile and its managed credentials.
func (s *Server) setProjectDefaultProfile(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	var input struct {
		ProfileID string `json:"profileId"`
		AgentID   string `json:"agentId"`
	}
	if !decode(w, r, &input) {
		return
	}
	profileID := strings.TrimSpace(input.ProfileID)
	agentID := strings.TrimSpace(input.AgentID)
	var projectRunner string
	if err := s.db.QueryRowContext(r.Context(), `select coalesce(nullif(runner_id,''),runner) from projects where id=?`, projectID).Scan(&projectRunner); errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("project not found"))
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if profileID != "" {
		if !s.canManageProfileRunner(projectRunner) {
			writeError(w, http.StatusConflict, errors.New("target Runner Agent is not installed; remote managed credentials are unavailable"))
			return
		}
		tx, err := s.db.BeginTx(r.Context(), nil)
		if err != nil {
			writeError(w, 500, err)
			return
		}
		defer tx.Rollback()
		var state, profileAgentID, revisionID string
		err = tx.QueryRowContext(r.Context(), `select p2.agent_id,r.state,r.id from agent_profiles p2 join agent_profile_revisions r on r.id=p2.current_revision_id where p2.id=? and p2.runner_id=? and p2.enabled=1`, profileID, projectRunner).Scan(&profileAgentID, &state, &revisionID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && state != "active") {
			writeError(w, http.StatusConflict, errors.New("agent profile is unavailable for this project runner"))
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if agentID != "" && agentID != profileAgentID {
			writeError(w, http.StatusBadRequest, errors.New("agentId does not match the selected agent profile"))
			return
		}
		if err = s.replaceProjectAgentRouteTx(r.Context(), tx, projectID, profileAgentID, profileID, revisionID, "pinned"); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if err = tx.Commit(); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"profileId": profileID, "agentId": profileAgentID})
		return
	}
	if agentID == "" {
		// An older client cannot identify which of the independent Agent routes it
		// intended to clear. Preserve those routes and only clear the retired
		// compatibility column instead of unexpectedly disconnecting both agents.
		if _, err := s.db.ExecContext(r.Context(), `update projects set default_profile_id='' where id=?`, projectID); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"profileId": ""})
		return
	}
	if !validProfileAgent(agentID) {
		writeError(w, http.StatusBadRequest, errors.New("unsupported agent"))
		return
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	if err := s.replaceProjectAgentRouteTx(r.Context(), tx, projectID, agentID, "", "", "cli_managed"); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"profileId": "", "agentId": agentID})
}

// decorateProjectAvailability fills a project's Codex and combined Agent readiness
// by the project's own target environment (docs/20). localCodexReady is a cached
// probe for the server-local environment used by createProject; for projects whose
// target environment differs from the server (e.g. WSL server + /mnt/ project),
// the readiness is probed against that environment so the UI never reports "ready"
// for a CLI that actually lives on the other side.
//
// 探测对象由 projectCodexProbe 统一推导，与 GET /api/projects/availability 使用
// 同一套口径（见 project_availability.go）。列表刷新不调用本函数，避免被远端拖住。
func (s *Server) decorateProjectAvailability(project *Project, localCodexReady bool) {
	switch probe := s.projectCodexProbe(project); {
	case probe.key == "":
		project.CodexReady = false
	case probe.local:
		project.CodexReady = localCodexReady
	default:
		ctx, cancel := context.WithTimeout(context.Background(), projectAvailabilityProbeTimeout)
		defer cancel()
		project.CodexReady = probe.run(ctx)
	}
	project.AgentReady = project.ClaudeReady || project.CodexReady
}

func (s *Server) decorateProjectPresentation(project *Project) {
	project.FullPath = project.Path
	project.PathDisplay = filepath.Base(project.Path)
	// Environment 由项目 Runner 与路径解析出的 Agent 目标环境如实推导（docs/20 §3.5），
	// 不再用 /mnt/ 前缀单独猜测。
	project.Environment = string(s.resolveAgentTargetEnv(project.Runner, project.Path))
	// LocalRunner 与编排派发用的是同一个函数：前端只做展示与前置禁用，判据必须与
	// 服务端**逐字同源**，否则用户在界面上选完、建出计划，直到派发才 needs_human
	// 并冻结整个项目队列（orchestration.go 的 prepareAndDispatchOrchestrationJob）。
	project.LocalRunner = isLocalRunnerID(project.Runner)
	if !strings.HasPrefix(project.Runner, "ssh-") {
		return
	}
	project.Environment = "remote-linux"
	project.PathDisplay = project.Path
	if meta, ok := s.runnerRegistry.getMeta(project.Runner); ok {
		// 远程项目用 服务器名:路径 作为完整路径，标识它所在的主机
		project.FullPath = meta.Name + ":" + project.Path
		project.PathDisplay = meta.Name + ":" + project.Path
	}
}

type projectStatusItem struct {
	ID                string `json:"id"`
	Running           int    `json:"running"`
	ConversationCount int    `json:"conversationCount"`
	ActiveTitle       string `json:"activeTitle"`
	// 优化建议分析中（项目总览卡片闪烁状态用）。InsightsMessage 取该 running 扫描的
	// 最新一条进度消息，让卡片能展示"正在做什么"。
	InsightsRunning  int    `json:"insightsRunning"`
	InsightsMessage  string `json:"insightsMessage"`
	SupervisionState string `json:"supervisionState,omitempty"`
}

const maxConversationHistoryPerProject = 100

// pruneConversationHistoryTx keeps the newest conversations for a project.
// Active conversations and the current conversation are retained even when a
// project temporarily has more than the configured limit. 返回是否真的删了会话
// （调用方据此决定要不要广播通知失效信号，避免每次新建会话都触发一次重拉）。
func pruneConversationHistoryTx(ctx context.Context, tx *sql.Tx, projectID string) (bool, error) {
	var count int
	// 导入的终端会话不参与 100 条裁剪：它们另有一套独立上限
	// （maxImportedConversationsPerProject）。托管内部角色会话同样不参与裁剪
	// （删除 SQL 已排除它们）。count 与删除 SQL 必须同一口径——只豁免删除却把
	// 这些会话计入 count，会让一次新建会话就把正常历史删光（docs/59 §9）。
	if err := tx.QueryRowContext(ctx, `select count(*) from conversations where project_id=? and import_source_path='' and not exists(select 1 from supervision_conversation_links l where l.conversation_id=conversations.id)`, projectID).Scan(&count); err != nil {
		return false, err
	}
	excess := count - maxConversationHistoryPerProject
	if excess <= 0 {
		return false, nil
	}
	// 尚未派发的定时运行已经握着一个占位会话（排队等工作区空闲时会一直留着）。
	// 把它当普通历史淘汰，run.conversation_id 就指向一条不存在的会话，这一轮之后
	// 再也派发不出去 —— 所以这类会话不参与裁剪。
	rows, err := tx.QueryContext(ctx, `select id from conversations where project_id=? and import_source_path='' and is_current=0 and status not in ('running','active') and not exists(select 1 from supervision_conversation_links l where l.conversation_id=conversations.id) and not exists(select 1 from scheduled_task_runs r where r.conversation_id=conversations.id and r.status='`+scheduledRunQueued+`' and r.run_id='') order by last_activity_at asc,created_at asc,id asc limit ?`, projectID, excess)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	ids := make([]string, 0, excess)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return false, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `update git_task_records set conversation_id='' where conversation_id=?`, id); err != nil {
			return false, err
		}
		if err := deleteConversationNotificationsTx(ctx, tx, id); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `delete from conversations where id=?`, id); err != nil {
			return false, err
		}
	}
	return len(ids) > 0, nil
}

func (s *Server) pruneConversationHistories(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `select id from projects`)
	if err != nil {
		return err
	}
	projectIDs := []string{}
	for rows.Next() {
		var projectID string
		if err := rows.Scan(&projectID); err != nil {
			rows.Close()
			return err
		}
		projectIDs = append(projectIDs, projectID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	anyPruned := false
	for _, projectID := range projectIDs {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		prunedHistory, pruneErr := pruneConversationHistoryTx(ctx, tx, projectID)
		if pruneErr != nil {
			_ = tx.Rollback()
			return pruneErr
		}
		if err := tx.Commit(); err != nil {
			_ = tx.Rollback()
			return err
		}
		anyPruned = anyPruned || prunedHistory
	}
	// 裁剪可能删掉了仍带未读通知的旧会话（事务里已同步清通知），让客户端重拉角标。
	if anyPruned {
		s.broadcastStateEvent(stEvNotifications, "")
	}
	return nil
}

// StartBackgroundMaintenance starts work that may scan or cascade through a
// large history database. Callers should invoke it after the HTTP listener is
// available so maintenance cannot delay service readiness.
func (s *Server) StartBackgroundMaintenance() {
	s.startDefaultShortcutInitialization()
	// WSL 保活与数据库维护互不依赖，各自一个 goroutine：唤醒发行版要等冷启动（可达
	// 数十秒），不能让它排在历史裁剪后面，否则用户第一次点开 WSL 项目时它还没跑完。
	s.startWSLKeepAlive()
	s.startEventRetentionLoop()
	// 出队表也要有上界：投递不出去的事件若无限堆积，会拖住整个中继（见该文件的说明）。
	s.startRemoteOutboxRetentionLoop()
	// 手机下发命令的台账同样要有上界：终态命令的完整请求正文保留下来没有读者，
	// 长期只增不减会把库撑大（见 remote_command_retention.go）。
	s.startRemoteCommandRetentionLoop()
	s.startNotificationRetentionLoop()
	go func() {
		maintenanceStarted := time.Now()
		log.Printf("[maintenance] startup begin delay=%s", storageReclaimStartDelay)
		// All of the following jobs use the service's only SQLite connection. In
		// particular, the orphan-event scan and index creation can read the whole
		// events table. Do not start them immediately after the listener comes up:
		// the desktop must have a quiet interaction window before maintenance is
		// allowed to occupy the connection.
		if err := s.waitForIdleWindow(s.runtimeCtx, storageReclaimStartDelay); err != nil {
			if !errors.Is(err, context.Canceled) {
				log.Printf("[maintenance] startup maintenance skipped: %v", err)
			}
			return
		}
		maintenanceCtx, cancel := context.WithTimeout(s.runtimeCtx, storageCleanupTimeout)
		defer cancel()
		stageStarted := time.Now()
		if err := s.pruneConversationHistories(maintenanceCtx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("[maintenance] prune conversation history: %v", err)
		}
		log.Printf("[maintenance] prune conversation history finished elapsed_ms=%d", time.Since(stageStarted).Milliseconds())
		stageStarted = time.Now()
		if err := s.ensureConversationDeleteIntegrity(maintenanceCtx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("[maintenance] conversation delete integrity: %v", err)
		}
		log.Printf("[maintenance] conversation delete integrity finished elapsed_ms=%d", time.Since(stageStarted).Milliseconds())
		// 空间回收仍在同一批维护中执行，且共享有界上下文；客户端请求
		// 断开不会让删除/VACUUM 半途取消，也不会让维护无限期运行。
		stageStarted = time.Now()
		if err := s.ensureStorageReclaimed(maintenanceCtx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("[maintenance] storage reclaim: %v", err)
		}
		log.Printf("[maintenance] storage reclaim finished elapsed_ms=%d total_elapsed_ms=%d", time.Since(stageStarted).Milliseconds(), time.Since(maintenanceStarted).Milliseconds())
	}()
	// 会话快照的清理与转换单独一个 goroutine + 自己的预算：它主要是磁盘活（转换一份遗留
	// 拷贝快照要整目录读一遍再压缩），不该和空间回收抢同一份 30 分钟预算，也不该让回收等它。
	// 清理先等启动后的静默窗口（最多再等一段空闲，不会因机器一直忙而永远饿死）；
	// 每份转换再各自等一次空闲、开工后也随时可被新开始的运行打断
	// （见 sweepCheckpointSnapshots），不与用户的第一条消息抢磁盘。
	go func() {
		sweepCtx, cancel := context.WithTimeout(s.runtimeCtx, checkpointMaintenanceTimeout)
		defer cancel()
		s.sweepCheckpointSnapshots(sweepCtx)
	}()
}

func (s *Server) listProjectStatuses(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.QueryContext(r.Context(), `
		select
			p.id,
			case when exists(select 1 from conversations c where c.project_id = p.id and c.status = 'running'
				and not exists(select 1 from supervision_conversation_links l where l.conversation_id = c.id)) then 1 else 0 end,
			(select count(*) from conversations c where c.project_id = p.id and not exists(select 1 from supervision_conversation_links l where l.conversation_id = c.id)),
			coalesce((select c.title from conversations c where c.project_id = p.id and not exists(select 1 from supervision_conversation_links l where l.conversation_id = c.id) order by c.last_activity_at desc,c.id desc limit 1), ''),
			case when exists(select 1 from project_insight_scans sc where sc.project_id = p.id and sc.status = 'running')
				or exists(select 1 from project_insight_verification_runs vr where vr.project_id = p.id and vr.status = 'running') then 1 else 0 end,
			coalesce((select e.message from project_insight_events e join project_insight_scans sc on e.scan_id = sc.id
				where sc.project_id = p.id and sc.status = 'running' order by e.seq desc limit 1),
				(select vr.message from project_insight_verification_runs vr where vr.project_id = p.id and vr.status = 'running' order by vr.created_at desc limit 1), ''),
			coalesce((select ss.state from supervision_sessions ss where ss.project_id = p.id
				and ss.state not in ('draft','stopped','completed','completed_with_issues','failed')
				order by ss.updated_at desc, ss.id desc limit 1), '')
		from projects p
		order by p.created_at desc`)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	defer rows.Close()
	var items []projectStatusItem
	for rows.Next() {
		var item projectStatusItem
		if err := rows.Scan(&item.ID, &item.Running, &item.ConversationCount, &item.ActiveTitle, &item.InsightsRunning, &item.InsightsMessage, &item.SupervisionState); err != nil {
			writeError(w, 500, err)
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeError(w, 500, err)
		return
	}
	if items == nil {
		items = []projectStatusItem{}
	}
	writeJSON(w, 200, items)
}

func (s *Server) createConversation(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	newSession := r.URL.Query().Get("new") == "true"
	var input struct {
		PermissionMode string  `json:"permissionMode"`
		AgentID        string  `json:"agentId"`
		ProfileID      *string `json:"profileId"`
		WorkspaceID    string  `json:"workspaceId"`
	}
	if !decodeOptional(w, r, &input) {
		return
	}
	preferences, err := s.readAppPreferences(r.Context(), s.db.QueryRowContext)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if input.AgentID == "" {
		input.AgentID = preferences.DefaultAgentID
	}
	if input.PermissionMode == "" {
		switch input.AgentID {
		case "codex":
			input.PermissionMode = preferences.CodexPermissionMode
		case "claude-code":
			input.PermissionMode = preferences.ClaudePermissionMode
		default:
			// 目录里 2026-09-24 起不止两个工具：新工具的默认权限来自目录的
			// DefaultPermissionMode，**不**回落 Claude 的偏好 —— 那个回落是按
			// claude/codex 二元式写的，而 codebuddy 的权限面不含 approval_required，
			// 落进去会被下面的 validAgentPolicy 拒成 400（手机端接入 codebuddy 时实测撞上）。
			// 目录里没有的工具维持旧行为。
			if entry, ok := agentByID(input.AgentID); ok {
				input.PermissionMode = entry.DefaultPermissionMode
			} else {
				input.PermissionMode = preferences.ClaudePermissionMode
			}
		}
	}
	if !validAgentPolicy(input.AgentID, input.PermissionMode) {
		writeError(w, http.StatusBadRequest, errors.New("unsupported agent or execution policy"))
		return
	}
	if entry, ok := agentByID(input.AgentID); !ok || !entry.RunnableInProject {
		// 目录里已登记但平台还没实现会话的运行器，不能让它落进默认 Claude 分支。
		writeError(w, http.StatusBadRequest, errors.New("该工具尚未接通项目会话"))
		return
	}
	var projectRunner string
	var projectPathForTarget string
	if err := s.db.QueryRowContext(r.Context(), `select coalesce(nullif(runner_id,''),runner),path from projects where id=?`, projectID).Scan(&projectRunner, &projectPathForTarget); errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("project not found"))
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// Qoder 的会话面只在本机：它的可执行文件由控制服务这台机器的 PATH 解析。
	// 远端 / WSL 项目在这里就拒绝 —— 否则用户会先建好一个会话、发第一条消息才拿到
	// 503，而这在手机端尤其难看出原因。管理面（安装、版本、升级）仍走目录驱动的
	// 跨端通道，所以工具页在那些机器上照样能装、能升级。
	if input.AgentID == "qoder" && !isLocalRunnerID(projectRunner) {
		writeError(w, http.StatusBadRequest, errors.New(qoderLocalOnlyMessage))
		return
	}
	// CodeBuddy 同样只有本机会话面（见 codebuddyLocalOnlyMessage）。不在这里拦，
	// 用户会先建好会话，发第一条消息时才拿到 503。
	if input.AgentID == "codebuddy" && !isLocalRunnerID(projectRunner) {
		writeError(w, http.StatusBadRequest, errors.New(codebuddyLocalOnlyMessage))
		return
	}
	// Cursor 的会话面同样只在本机（可执行文件由控制服务的 PATH 解析）。
	if input.AgentID == "cursor" && !isLocalRunnerID(projectRunner) {
		writeError(w, http.StatusBadRequest, errors.New(cursorLocalOnlyMessage))
		return
	}
	// Resolve profile metadata before the short write transaction below. Runner
	// readiness checks may probe SSH/WSL and must not hold SQLite or the global
	// lifecycle lock while they wait on the network.
	now := time.Now().UTC()
	sessionID := uuid.NewString()
	c := Conversation{ID: uuid.NewString(), ProjectID: projectID, ClaudeSessionID: sessionID, AgentID: input.AgentID, AgentSessionID: sessionID, AgentRuntimeID: projectRunner, ExecutionPolicy: input.PermissionMode, Status: "idle", PermissionMode: input.PermissionMode, Title: "新会话", LastActivityAt: now, IsCurrent: true, CreatedAt: now}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	defer tx.Rollback()
	selection, err := s.profileRouteForNewConversationTx(r.Context(), tx, input.ProfileID, projectRunner, input.AgentID, projectID)
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	c.AgentProfileRevisionID = selection.ProfileRevisionID
	c.ProjectAgentRouteRevisionID = selection.RouteRevisionID
	var profile *AgentRuntimeProfile
	if input.AgentID == "codex" && !strings.HasPrefix(projectRunner, "ssh-") {
		profile, err = s.runtimeProfileTx(r.Context(), tx, selection.ProfileRevisionID, projectRunner, input.AgentID)
		if err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if input.AgentID == "codex" {
		if strings.HasPrefix(projectRunner, "ssh-") {
			runner, ok := s.runnerRegistry.get(projectRunner)
			if !ok {
				writeError(w, http.StatusServiceUnavailable, fmt.Errorf("SSH 连接不可用，请重新连接后再试"))
				return
			}
			codexR, ok := runner.(CodexCapableRunner)
			if !ok || !codexR.CodexReady(r.Context()) {
				writeError(w, http.StatusServiceUnavailable, errors.New("远程服务器上 Codex CLI 不可用或未登录"))
				return
			}
		} else {
			target := s.resolveAgentTargetEnv(projectRunner, projectPathForTarget)
			if target == agentTargetEnvWindows && runtime.GOOS != "windows" {
				// 跨端 Codex（WSL 服务端→Windows 侧）：按 Windows 目标环境探测。
				if !s.codexReadyForTarget(r.Context(), target) {
					writeError(w, http.StatusServiceUnavailable, agentTargetEnvUnavailable(target, "Codex"))
					return
				}
			} else if target == agentTargetEnvWSL && runtime.GOOS == "windows" {
				// Windows 服务端 + wsl-local：Codex 在 WSL 侧，按 WSL 目标探测，不测本机 Windows codex。
				if !s.codexReadyForTarget(r.Context(), target) {
					writeError(w, http.StatusServiceUnavailable, agentTargetEnvUnavailable(target, "Codex"))
					return
				}
			} else if profile == nil && selection.RouteRevisionID != "" {
				if binary, ok := s.codexRunner.(interface{ BinaryReady() bool }); !ok || !binary.BinaryReady() {
					writeError(w, http.StatusServiceUnavailable, errors.New("Codex CLI is unavailable"))
					return
				}
			} else if !s.codexUsableForProfile(r.Context(), profile) {
				writeError(w, http.StatusServiceUnavailable, errors.New("Codex CLI is unavailable or not logged in"))
				return
			}
		}
	}
	// is_current is the project-level current conversation shared by every
	// connected client. Keep its transition ordered so its partial unique index
	// is never briefly violated, but do not hold this lock during readiness
	// probes above.
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	tx, err = s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	if newSession {
		if _, err = tx.ExecContext(r.Context(), `update conversations set is_current=0 where project_id=$1 and is_current=1`, projectID); err != nil {
			writeError(w, 500, err)
			return
		}
	} else {
		var existing Conversation
		err = tx.QueryRowContext(r.Context(), `select id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,agent_profile_revision_id,project_agent_route_revision_id,execution_policy,status,permission_mode,model_override,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at from conversations where project_id=$1 and is_current=1`, projectID).Scan(&existing.ID, &existing.ProjectID, &existing.ClaudeSessionID, &existing.AgentID, &existing.AgentSessionID, &existing.AgentRuntimeID, &existing.AgentProfileRevisionID, &existing.ProjectAgentRouteRevisionID, &existing.ExecutionPolicy, &existing.Status, &existing.PermissionMode, &existing.ModelOverride, &existing.Title, &existing.LastActivityAt, &existing.ClaudeInitialized, &existing.AgentInitialized, &existing.IsCurrent, &existing.CreatedAt)
		if err == nil {
			if err = tx.Commit(); err != nil {
				writeError(w, 500, err)
				return
			}
			writeJSON(w, http.StatusOK, existing)
			return
		}
		if !errors.Is(err, sql.ErrNoRows) {
			writeError(w, 500, err)
			return
		}
	}
	if _, err = tx.ExecContext(r.Context(), `insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,agent_profile_revision_id,project_agent_route_revision_id,execution_policy,status,permission_mode,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at) values (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, c.ID, c.ProjectID, c.ClaudeSessionID, c.AgentID, c.AgentSessionID, c.AgentRuntimeID, c.AgentProfileRevisionID, c.ProjectAgentRouteRevisionID, c.ExecutionPolicy, c.Status, c.PermissionMode, c.Title, c.LastActivityAt, c.ClaudeInitialized, c.AgentInitialized, c.IsCurrent, c.CreatedAt); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err = ensureConversationWorkspaceTx(r.Context(), tx, c.ID, c.ProjectID, c.CreatedAt, strings.TrimSpace(input.WorkspaceID)); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	prunedHistory, pruneErr := pruneConversationHistoryTx(r.Context(), tx, c.ProjectID)
	if pruneErr != nil {
		writeError(w, http.StatusInternalServerError, pruneErr)
		return
	}
	if err = tx.Commit(); err != nil {
		writeError(w, 500, err)
		return
	}
	s.broadcastConversationEvent(Event{
		ID:             uuid.NewString(),
		ConversationID: c.ID,
		Type:           "conversation.created",
		Payload:        mustJSON(map[string]string{"conversationId": c.ID, "projectId": c.ProjectID}),
		CreatedAt:      c.CreatedAt,
	})
	// 新建会话会改变列表页的会话数与活跃标题。
	s.broadcastStateEvent(stEvProjects, c.ProjectID)
	// 同一事务里的历史裁剪可能删掉了仍带未读通知的旧会话。
	if prunedHistory {
		s.broadcastStateEvent(stEvNotifications, c.ProjectID)
	}
	writeJSON(w, http.StatusCreated, c)
}
func (s *Server) listConversations(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	limit := maxConversationHistoryPerProject
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > maxConversationHistoryPerProject {
			writeError(w, http.StatusBadRequest, fmt.Errorf("limit must be between 1 and %d", maxConversationHistoryPerProject))
			return
		}
		limit = parsed
	}
	offset := 0
	if rawOffset := r.URL.Query().Get("offset"); rawOffset != "" {
		parsed, err := strconv.Atoi(rawOffset)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, errors.New("offset must be a non-negative integer"))
			return
		}
		offset = parsed
	}
	if offset != 0 {
		writeError(w, http.StatusBadRequest, errors.New("offset pagination is no longer supported; use cursor"))
		return
	}
	cursor, err := decodeConversationListCursor(r.URL.Query().Get("cursor"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// 预览与搜索也按"回退之后看得见什么"过滤（同 checkpointVisibilityClause 的口径，
	// 只是这里要在一条 SQL 里对每行算）：否则会话列表/提示浮层会拿被回退掉的那句话当预览，
	// 搜一个只存在于被丢弃回合里的词也还能搜到。
	// 托管（supervision）内部角色会话不属于用户的普通对话目录：它们的 user 消息是
	// 100–370KB 的决策 JSON，混进来会让会话列表/搜索/预览全部失效（且前端渲染会卡死主线程）。
	// 托管页自己按 session 读取这些会话，不走这里。
	statement := `select c.id,c.project_id,c.claude_session_id,c.agent_id,c.agent_session_id,c.agent_runtime_id,c.agent_profile_revision_id,c.execution_policy,c.status,c.permission_mode,c.model_override,c.title,c.last_activity_at,c.claude_initialized,c.agent_initialized,c.is_current,c.created_at,coalesce((select content from messages m where m.conversation_id=c.id and m.parent_tool_use_id='' and (m.created_at <= coalesce(c.checkpoint_hidden_after, m.created_at) or m.created_at > coalesce(c.checkpoint_rewound_at, m.created_at)) order by m.created_at desc limit 1),''),exists(select 1 from git_task_records r where r.conversation_id=c.id) from conversations c where c.project_id=? and not exists(select 1 from supervision_conversation_links l where l.conversation_id=c.id) and (?='' or lower(c.title) like '%' || lower(?) || '%' or exists(select 1 from messages m where m.conversation_id=c.id and m.parent_tool_use_id='' and (m.created_at <= coalesce(c.checkpoint_hidden_after, m.created_at) or m.created_at > coalesce(c.checkpoint_rewound_at, m.created_at)) and lower(m.content) like '%' || lower(?) || '%'))`
	args := []any{chi.URLParam(r, "projectID"), query, query, query}
	if cursor.ID != "" {
		statement += ` and (c.last_activity_at < ? or (c.last_activity_at = ? and c.id < ?))`
		args = append(args, cursor.LastActivityAt, cursor.LastActivityAt, cursor.ID)
	}
	statement += ` order by c.last_activity_at desc,c.id desc limit ?`
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(r.Context(), statement, args...)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	defer rows.Close()
	items := []Conversation{}
	for rows.Next() {
		var c Conversation
		if err := rows.Scan(&c.ID, &c.ProjectID, &c.ClaudeSessionID, &c.AgentID, &c.AgentSessionID, &c.AgentRuntimeID, &c.AgentProfileRevisionID, &c.ExecutionPolicy, &c.Status, &c.PermissionMode, &c.ModelOverride, &c.Title, &c.LastActivityAt, &c.ClaudeInitialized, &c.AgentInitialized, &c.IsCurrent, &c.CreatedAt, &c.Preview, &c.IsOrchestration); err != nil {
			writeError(w, 500, err)
			return
		}
		c.Preview = compactConversationText(c.Preview, 120)
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		writeError(w, 500, err)
		return
	}
	nextCursor := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		nextCursor = encodeConversationListCursor(conversationListCursor{IsCurrent: last.IsCurrent, LastActivityAt: last.LastActivityAt, ID: last.ID})
	}
	writeJSON(w, http.StatusOK, conversationListPage{Items: items, NextCursor: nextCursor})
}

// recentConversations 返回跨所有项目、按最近活跃时间倒序的最近会话摘要（最多 limit 条）。
// 供托盘面板展示"最近会话"：每条附带项目名称，点击可跳回该项目的对应会话。
func (s *Server) recentConversations(w http.ResponseWriter, r *http.Request) {
	limit := 8
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 50 {
			writeError(w, http.StatusBadRequest, errors.New("limit must be between 1 and 50"))
			return
		}
		limit = parsed
	}
	// 列顺序与 listConversations 一致，末尾追加项目名；按最后活跃时间倒序取全项目最新会话。
	// 同样排除托管内部角色会话（与 listConversations 同口径）。
	statement := `select c.id,c.project_id,c.claude_session_id,c.agent_id,c.agent_session_id,c.agent_runtime_id,c.agent_profile_revision_id,c.execution_policy,c.status,c.permission_mode,c.model_override,c.title,c.last_activity_at,c.claude_initialized,c.agent_initialized,c.is_current,c.created_at,coalesce((select content from messages m where m.conversation_id=c.id and m.parent_tool_use_id='' and (m.created_at <= coalesce(c.checkpoint_hidden_after, m.created_at) or m.created_at > coalesce(c.checkpoint_rewound_at, m.created_at)) order by m.created_at desc limit 1),''),exists(select 1 from git_task_records r where r.conversation_id=c.id),coalesce(p.name,'') from conversations c left join projects p on p.id=c.project_id where exists(select 1 from messages mf where mf.conversation_id=c.id and mf.parent_tool_use_id='') and not exists(select 1 from supervision_conversation_links l where l.conversation_id=c.id) order by c.last_activity_at desc,c.id desc limit ?`
	rows, err := s.db.QueryContext(r.Context(), statement, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer rows.Close()
	items := []RecentConversation{}
	for rows.Next() {
		var rc RecentConversation
		if err := rows.Scan(&rc.ID, &rc.ProjectID, &rc.ClaudeSessionID, &rc.AgentID, &rc.AgentSessionID, &rc.AgentRuntimeID, &rc.AgentProfileRevisionID, &rc.ExecutionPolicy, &rc.Status, &rc.PermissionMode, &rc.ModelOverride, &rc.Title, &rc.LastActivityAt, &rc.ClaudeInitialized, &rc.AgentInitialized, &rc.IsCurrent, &rc.CreatedAt, &rc.Preview, &rc.IsOrchestration, &rc.ProjectName); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		rc.Preview = compactConversationText(rc.Preview, 120)
		items = append(items, rc)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) clearConversation(w http.ResponseWriter, r *http.Request) {
	conversationID := chi.URLParam(r, "conversationID")
	if s.isOrchestrationConversation(r.Context(), conversationID) {
		writeError(w, http.StatusConflict, errors.New("automatic orchestration conversations are read-only"))
		return
	}
	s.projectLifecycleMu.Lock()
	locked := true
	defer func() {
		if locked {
			s.projectLifecycleMu.Unlock()
		}
	}()
	if err := rejectActiveSupervisionConversation(r.Context(), s.db, conversationID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}

	var previous Conversation
	var projectRunner string
	var previousWorkspaceID string
	err := s.db.QueryRowContext(r.Context(), `select c.id,c.project_id,c.claude_session_id,c.agent_id,c.agent_session_id,c.agent_runtime_id,c.agent_profile_revision_id,c.project_agent_route_revision_id,c.execution_policy,c.status,c.permission_mode,c.model_override,c.title,c.last_activity_at,c.claude_initialized,c.agent_initialized,c.is_current,c.created_at,c.active_workspace_id,coalesce(nullif(p.runner_id,''),p.runner) from conversations c join projects p on p.id=c.project_id where c.id=?`, conversationID).Scan(&previous.ID, &previous.ProjectID, &previous.ClaudeSessionID, &previous.AgentID, &previous.AgentSessionID, &previous.AgentRuntimeID, &previous.AgentProfileRevisionID, &previous.ProjectAgentRouteRevisionID, &previous.ExecutionPolicy, &previous.Status, &previous.PermissionMode, &previous.ModelOverride, &previous.Title, &previous.LastActivityAt, &previous.ClaudeInitialized, &previous.AgentInitialized, &previous.IsCurrent, &previous.CreatedAt, &previousWorkspaceID, &projectRunner)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("conversation not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if previous.Status != "idle" {
		writeError(w, http.StatusConflict, errors.New("stop the active agent run before clearing the conversation"))
		return
	}
	if handingOff, err := s.conversationHandoffInProgress(r.Context(), conversationID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	} else if handingOff {
		writeError(w, http.StatusConflict, errors.New("context handoff is in progress"))
		return
	}

	now := time.Now().UTC()
	sessionID := uuid.NewString()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	// A cleared conversation remains readable history, but must never accept a
	// later turn: its native session is being stopped below. Preserve another
	// tab's shared selection when clearing a background conversation.
	fresh := Conversation{ID: uuid.NewString(), ProjectID: previous.ProjectID, ClaudeSessionID: sessionID, AgentID: previous.AgentID, AgentSessionID: sessionID, AgentRuntimeID: projectRunner, AgentProfileRevisionID: previous.AgentProfileRevisionID, ProjectAgentRouteRevisionID: previous.ProjectAgentRouteRevisionID, ExecutionPolicy: previous.executionPolicy(), Status: "idle", PermissionMode: previous.PermissionMode, ModelOverride: previous.ModelOverride, Title: "新会话", LastActivityAt: now, IsCurrent: previous.IsCurrent, CreatedAt: now}
	result, err := tx.ExecContext(r.Context(), `update conversations set is_current=0,status='archived' where id=? and status='idle'`, previous.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	changed, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if changed != 1 {
		writeError(w, http.StatusConflict, errors.New("conversation changed while clearing"))
		return
	}
	if _, err = tx.ExecContext(r.Context(), `insert into conversations (id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,agent_profile_revision_id,project_agent_route_revision_id,execution_policy,status,permission_mode,model_override,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at) values (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, fresh.ID, fresh.ProjectID, fresh.ClaudeSessionID, fresh.AgentID, fresh.AgentSessionID, fresh.AgentRuntimeID, fresh.AgentProfileRevisionID, fresh.ProjectAgentRouteRevisionID, fresh.ExecutionPolicy, fresh.Status, fresh.PermissionMode, fresh.ModelOverride, fresh.Title, fresh.LastActivityAt, fresh.ClaudeInitialized, fresh.AgentInitialized, fresh.IsCurrent, fresh.CreatedAt); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err = ensureConversationWorkspaceTx(r.Context(), tx, fresh.ID, fresh.ProjectID, fresh.CreatedAt, strings.TrimSpace(previousWorkspaceID)); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	prunedHistory, pruneErr := pruneConversationHistoryTx(r.Context(), tx, fresh.ProjectID)
	if pruneErr != nil {
		writeError(w, http.StatusInternalServerError, pruneErr)
		return
	}
	if err = tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// Mark the old session before another lifecycle operation can reactivate the
	// old conversation. Stopping the underlying local or remote process happens
	// after releasing the global lock because it may block.
	previousSession := s.markConversationSessionStopping(previous.ID)
	s.projectLifecycleMu.Unlock()
	locked = false
	// 清空会话时同一事务里的历史裁剪可能删掉了带未读通知的旧会话。
	if prunedHistory {
		s.broadcastStateEvent(stEvNotifications, fresh.ProjectID)
	}
	if previousSession != nil {
		// Stopping a native CLI may wait for a wedged child process. The old
		// conversation is already archived and marked stopping, so do not hold
		// the clear request open while the process is being reaped.
		go previousSession.Stop()
	}
	writeJSON(w, http.StatusCreated, fresh)
}

// markConversationSessionStopping prevents a new streaming turn from joining
// the existing session. Callers must hold projectLifecycleMu before invoking
// it so the conversation cannot be reactivated between clearing and marking.
func (s *Server) markConversationSessionStopping(conversationID string) AgentSession {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	session := s.sessions[conversationID]
	if session == nil || session.stopping {
		return nil
	}
	session.markStopping()
	return session.agent
}

// stopConversationSessions marks every managed session for the given
// conversations as stopping and stops its native agent. It releases no lock:
// callers must already hold projectLifecycleMu and must release it before
// awaiting the actual process exits (Stop may block).
func (s *Server) stopConversationSessions(conversationIDs []string) []AgentSession {
	if len(conversationIDs) == 0 {
		return nil
	}
	selected := make(map[string]struct{}, len(conversationIDs))
	for _, id := range conversationIDs {
		selected[id] = struct{}{}
	}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	sessions := make([]AgentSession, 0, len(conversationIDs))
	for conversationID, session := range s.sessions {
		if _, ok := selected[conversationID]; !ok || session.stopping {
			continue
		}
		session.markStopping()
		sessions = append(sessions, session.agent)
	}
	return sessions
}

// deleteConversation permanently removes a single conversation and its
// cascaded messages, runs, events, and workspaces. A running conversation is
// rejected; orchestration-owned conversations are read-only.
type deleteConversationsResult struct {
	Deleted    int      `json:"deleted"`
	Skipped    int      `json:"skipped"`
	DeletedIDs []string `json:"deletedIds,omitempty"`
}

func (s *Server) deleteConversation(w http.ResponseWriter, r *http.Request) {
	conversationID := chi.URLParam(r, "conversationID")
	// Root the destructive work in the service runtime context rather than the
	// HTTP request context: the web client aborts a slow DELETE after its 15 s
	// timeout, and cancelling the transaction mid-cascade would roll the
	// deletion back, leaving the conversation in place so the user's retry just
	// repeats the same stall. Deletion is an explicit, confirmed user intent, so
	// once it starts it should commit even if the client has given up waiting.
	if s.isOrchestrationConversation(s.runtimeCtx, conversationID) {
		writeError(w, http.StatusConflict, errors.New("automatic orchestration conversations are read-only"))
		return
	}
	s.projectLifecycleMu.Lock()
	locked := true
	defer func() {
		if locked {
			s.projectLifecycleMu.Unlock()
		}
	}()
	if err := rejectActiveSupervisionConversation(r.Context(), s.db, conversationID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}

	var projectID, status string
	err := s.db.QueryRowContext(s.runtimeCtx, `select p.id,c.status from conversations c join projects p on p.id=c.project_id where c.id=?`, conversationID).Scan(&projectID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("conversation not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if handingOff, err := s.conversationHandoffInProgress(s.runtimeCtx, conversationID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	} else if handingOff {
		writeError(w, http.StatusConflict, errors.New("context handoff is in progress"))
		return
	}
	if status != "idle" && status != "archived" {
		writeError(w, http.StatusConflict, errors.New("stop the active agent run before deleting the conversation"))
		return
	}
	releaseWorkspace, acquired := s.acquireProjectWorkspace(projectID, "conversation-delete:"+conversationID)
	if !acquired {
		writeError(w, http.StatusConflict, s.projectWorkspaceOccupiedError(projectID))
		return
	}
	defer releaseWorkspace()
	// Remove the conversation's isolated Git worktrees before the row is
	// dropped; after deletion the cascade makes them unreachable for project
	// cleanup. Git cleanup can take seconds, so release the global lifecycle
	// lock while it runs and reacquire it before the database delete. The final
	// delete remains serialized with project/conversation lifecycle changes.
	s.projectLifecycleMu.Unlock()
	locked = false
	cleanupCtx, cleanupCancel := context.WithTimeout(s.runtimeCtx, conversationWorktreeCleanupTimeout)
	if err := s.removeConversationWorktrees(cleanupCtx, projectID, conversationID); err != nil {
		log.Printf("delete conversation %s: remove isolated worktrees: %v", conversationID, err)
	}
	cleanupCancel()
	s.projectLifecycleMu.Lock()
	locked = true

	tx, err := s.db.BeginTx(s.runtimeCtx, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	// Keep task-run audit history after its conversation is removed. The
	// conversation foreign key is ON DELETE SET NULL, while the task's
	// last_task_run_id continues to point at the retained run record.
	// git_task_records.conversation_id is a plain reference, not a foreign key;
	// detach orchestration links instead of letting them dangle.
	if _, err := tx.ExecContext(s.runtimeCtx, `update git_task_records set conversation_id='' where conversation_id=?`, conversationID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 会话没了，“查看”指向它的通知就是死链；定时任务通知的目标不是会话，保留。
	if err := deleteConversationNotificationsTx(s.runtimeCtx, tx, conversationID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	result, err := tx.ExecContext(s.runtimeCtx, `delete from conversations where id=?`, conversationID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	changed, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if changed != 1 {
		writeError(w, http.StatusNotFound, errors.New("conversation not found"))
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 指向该会话的通知已一并删除：让客户端重拉未读列表。
	s.broadcastStateEvent(stEvNotifications, projectID)
	s.invalidateExternalSessionsCache(projectID)
	// Mark the old session before another lifecycle operation can reactivate
	// the conversation. Stopping the underlying native process happens after
	// releasing the global lock because it may block.
	previousSession := s.markConversationSessionStopping(conversationID)
	s.projectLifecycleMu.Unlock()
	locked = false
	if previousSession != nil {
		go previousSession.Stop()
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteProjectConversations permanently removes every deletable conversation
// in a project. Running conversations are rejected up front; orchestration
// conversations are read-only and reported as skipped. The destructive work is
// rooted in the service runtime context for the same reason as
// deleteConversation: a client that times out must not cancel the cascade and
// roll back an explicitly confirmed deletion.
func (s *Server) deleteProjectConversations(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	s.projectLifecycleMu.Lock()
	locked := true
	defer func() {
		if locked {
			s.projectLifecycleMu.Unlock()
		}
	}()

	var exists bool
	err := s.db.QueryRowContext(s.runtimeCtx, `select exists(select 1 from projects where id=?)`, projectID).Scan(&exists)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !exists {
		writeError(w, http.StatusNotFound, errors.New("project not found"))
		return
	}

	rows, err := s.db.QueryContext(s.runtimeCtx, `select id,status from conversations where project_id=?`, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	type conversationRef struct {
		id     string
		status string
	}
	all := []conversationRef{}
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		all = append(all, conversationRef{id: id, status: status})
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := rows.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// Orchestration ownership is a separate query; the conversation rows must be
	// closed first because the server's SQLite pool holds a single connection.
	// Orchestration conversations are read-only and skipped even when an agent
	// run is still active; only a non-orchestration running conversation rejects
	// the bulk deletion.
	ids := make([]string, 0, len(all))
	skipped := 0
	for _, item := range all {
		if err := rejectActiveSupervisionConversation(s.runtimeCtx, s.db, item.id); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		if s.isOrchestrationConversation(s.runtimeCtx, item.id) {
			skipped++
			continue
		}
		if item.status != "idle" && item.status != "archived" {
			writeError(w, http.StatusConflict, errors.New("stop the active agent run before deleting all conversations"))
			return
		}
		if handingOff, err := s.conversationHandoffInProgress(s.runtimeCtx, item.id); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		} else if handingOff {
			writeError(w, http.StatusConflict, errors.New("context handoff is in progress"))
			return
		}
		ids = append(ids, item.id)
	}

	if len(ids) == 0 {
		s.projectLifecycleMu.Unlock()
		locked = false
		writeJSON(w, http.StatusOK, deleteConversationsResult{Deleted: 0, Skipped: skipped})
		return
	}
	releaseWorkspace, acquired := s.acquireProjectWorkspace(projectID, "conversations-delete")
	if !acquired {
		writeError(w, http.StatusConflict, s.projectWorkspaceOccupiedError(projectID))
		return
	}
	defer releaseWorkspace()

	// Remove isolated worktrees owned by the conversations being deleted before
	// their workspace rows cascade away.
	cleanupCtx, cleanupCancel := context.WithTimeout(s.runtimeCtx, conversationWorktreeCleanupTimeout)
	for _, id := range ids {
		if err := s.removeConversationWorktrees(cleanupCtx, projectID, id); err != nil {
			log.Printf("delete project %s conversation %s worktrees: %v", projectID, id, err)
		}
	}
	cleanupCancel()

	tx, err := s.db.BeginTx(s.runtimeCtx, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	// Delete exactly the collected deletable conversations. A scoped status
	// predicate would also sweep skipped orchestration conversations, which must
	// stay owned by their task records.
	deleted := int64(0)
	for _, id := range ids {
		if _, err := tx.ExecContext(s.runtimeCtx, `update git_task_records set conversation_id='' where conversation_id=?`, id); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if err := deleteConversationNotificationsTx(s.runtimeCtx, tx, id); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		result, err := tx.ExecContext(s.runtimeCtx, `delete from conversations where id=?`, id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		affected, err := result.RowsAffected()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		deleted += affected
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 被删会话的通知已一并清掉：让客户端重拉未读列表。
	s.broadcastStateEvent(stEvNotifications, projectID)
	s.invalidateExternalSessionsCache(projectID)

	sessions := s.stopConversationSessions(ids)
	s.projectLifecycleMu.Unlock()
	locked = false
	for _, session := range sessions {
		// Native process termination can be slow (WSL / SSH teardown, and the
		// process-tree sweep that runs after it). The conversation rows are
		// already committed, so do not hold the HTTP request open for it.
		go session.Stop()
	}
	writeJSON(w, http.StatusOK, deleteConversationsResult{Deleted: int(deleted), Skipped: skipped, DeletedIDs: ids})
}

func (s *Server) getConversation(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "conversationID")
	messagesOnly := r.URL.Query().Get("messagesOnly") == "true"
	limit := 400
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > 1000 {
			writeError(w, http.StatusBadRequest, errors.New("limit must be between 1 and 1000"))
			return
		}
		limit = parsed
	}
	activeLimit := limit
	if rawLimit := r.URL.Query().Get("activeLimit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < limit || parsed > 1000 {
			writeError(w, http.StatusBadRequest, errors.New("activeLimit must be between limit and 1000"))
			return
		}
		activeLimit = parsed
	}
	cursor, err := decodeConversationPageCursor(r.URL.Query().Get("cursor"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var c Conversation
	err = s.db.QueryRowContext(r.Context(), `select id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,agent_profile_revision_id,execution_policy,status,permission_mode,model_override,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at,exists(select 1 from git_task_records r where r.conversation_id=conversations.id),coalesce(import_source_path,'') from conversations where id=$1`, id).Scan(&c.ID, &c.ProjectID, &c.ClaudeSessionID, &c.AgentID, &c.AgentSessionID, &c.AgentRuntimeID, &c.AgentProfileRevisionID, &c.ExecutionPolicy, &c.Status, &c.PermissionMode, &c.ModelOverride, &c.Title, &c.LastActivityAt, &c.ClaudeInitialized, &c.AgentInitialized, &c.IsCurrent, &c.CreatedAt, &c.IsOrchestration, &c.ImportSourcePath)
	if err != nil {
		writeError(w, 404, errors.New("conversation not found"))
		return
	}
	c.Imported = strings.TrimSpace(c.ImportSourcePath) != ""
	cutoff, rewoundAt, err := checkpointVisibilityFor(r.Context(), s.db, id)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	var activeRunID *string
	if runID := s.finalizingRunIDForConversation(id); runID != "" {
		activeRunID = &runID
	} else if c.Status == "running" {
		runID, found, err := s.activeRunIDForConversation(r.Context(), id)
		if err != nil {
			writeError(w, 500, err)
			return
		}
		if found {
			activeRunID = &runID
		}
	}
	if activeRunID != nil && r.URL.Query().Get("cursor") == "" && !messagesOnly {
		limit = activeLimit
	}
	var historyVersion string
	if r.URL.Query().Has("historyVersion") && r.URL.Query().Get("cursor") == "" && !messagesOnly {
		w.Header().Set("Cache-Control", "no-store")
		historyVersion, err = s.conversationHistoryVersion(r.Context(), c, activeRunID, cutoff, rewoundAt, limit)
		if err != nil {
			writeError(w, 500, err)
			return
		}
		if historyVersion == r.URL.Query().Get("historyVersion") {
			writeJSON(w, http.StatusOK, map[string]any{"historyVersion": historyVersion, "unchanged": true})
			return
		}
	}
	messageQuery := `select id,conversation_id,run_id,role,content,parent_tool_use_id,created_at,attachments,client_request_id from messages where conversation_id=?`
	messageArgs := []any{id}
	if clause, clauseArgs := checkpointVisibilityClause("created_at", cutoff, rewoundAt); clause != "" {
		messageQuery += " and " + clause
		messageArgs = append(messageArgs, clauseArgs...)
	}
	if cursor.Message != nil {
		messageQuery += ` and (created_at < ? or (created_at = ? and id < ?))`
		messageArgs = append(messageArgs, cursor.Message.CreatedAt, cursor.Message.CreatedAt, cursor.Message.ID)
	}
	messageQuery += ` order by created_at desc,id desc limit ?`
	messageArgs = append(messageArgs, limit+1)
	rows, err := s.db.QueryContext(r.Context(), messageQuery, messageArgs...)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	defer rows.Close()
	messages := []Message{}
	for rows.Next() {
		var m Message
		var rawAttachments string
		if err := rows.Scan(&m.ID, &m.ConversationID, &m.RunID, &m.Role, &m.Content, &m.ParentToolUseID, &m.CreatedAt, &rawAttachments, &m.ClientRequestID); err != nil {
			writeError(w, 500, err)
			return
		}
		m.Attachments = decodeAttachments(rawAttachments)
		messages = append(messages, m)
	}
	if err := rows.Err(); err != nil {
		writeError(w, 500, err)
		return
	}
	hasMoreMessages := len(messages) > limit
	if hasMoreMessages {
		messages = messages[:limit]
	}
	for left, right := 0, len(messages)-1; left < right; left, right = left+1, right-1 {
		messages[left], messages[right] = messages[right], messages[left]
	}
	// Remote history recovery needs the complete message transcript, but does not
	// render event replay cards. Avoid sending those often much larger payloads
	// through the bounded relay frame; the regular desktop endpoint keeps its
	// existing messages-and-events response.
	if messagesOnly {
		nextCursor := conversationPageCursor{}
		if hasMoreMessages && len(messages) > 0 {
			oldest := messages[0]
			nextCursor.Message = &conversationPagePosition{CreatedAt: oldest.CreatedAt, ID: oldest.ID}
		}
		writeJSON(w, 200, map[string]any{"conversation": c, "activeRunId": activeRunID, "messages": messages, "events": []Event{}, "hasMore": hasMoreMessages, "hasMoreMessages": hasMoreMessages, "nextCursor": encodeConversationPageCursor(nextCursor), "messagesCutoff": checkpointCutoffValue(cutoff), "messagesVisibleAfter": checkpointCutoffValue(rewoundAt)})
		return
	}
	// 分页只走可回放事件：过程遥测（stream_event、thinking_tokens 等）一条都渲染不出来，
	// 却能让 hasMore 永远为真 —— 界面上"加载更早记录"按钮就再也点不掉。详见
	// replayableEventsPredicate。
	eventQuery := `select id,conversation_id,run_id,type,payload,created_at from events where conversation_id=? and ` + replayableEventsPredicate("events")
	eventArgs := []any{id}
	if clause, clauseArgs := checkpointVisibilityClause("created_at", cutoff, rewoundAt); clause != "" {
		eventQuery += " and " + clause
		eventArgs = append(eventArgs, clauseArgs...)
	}
	if cursor.Event != nil {
		eventQuery += ` and (created_at < ? or (created_at = ? and id < ?))`
		eventArgs = append(eventArgs, cursor.Event.CreatedAt, cursor.Event.CreatedAt, cursor.Event.ID)
	}
	eventQuery += ` order by created_at desc,id desc limit ?`
	eventArgs = append(eventArgs, limit+1)
	erows, err := s.db.QueryContext(r.Context(), eventQuery, eventArgs...)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	defer erows.Close()
	events := []Event{}
	for erows.Next() {
		var e Event
		var payload string
		if err := erows.Scan(&e.ID, &e.ConversationID, &e.RunID, &e.Type, &payload, &e.CreatedAt); err != nil {
			writeError(w, 500, err)
			return
		}
		e.Payload = json.RawMessage(payload)
		events = append(events, e)
	}
	if err := erows.Err(); err != nil {
		writeError(w, 500, err)
		return
	}
	hasMoreEvents := len(events) > limit
	if hasMoreEvents {
		events = events[:limit]
	}
	for left, right := 0, len(events)-1; left < right; left, right = left+1, right-1 {
		events[left], events[right] = events[right], events[left]
	}
	nextCursor := conversationPageCursor{}
	if len(messages) > 0 {
		oldest := messages[0]
		nextCursor.Message = &conversationPagePosition{CreatedAt: oldest.CreatedAt, ID: oldest.ID}
	}
	if len(events) > 0 {
		oldest := events[0]
		nextCursor.Event = &conversationPagePosition{CreatedAt: oldest.CreatedAt, ID: oldest.ID}
	}
	// hasMore 的语义是"还有更早的**内容**可以翻"，两端都按这个口径算：messages 取不到更多、
	// 可回放事件也取不到更多时它才是 false。客户端据此显示"加载更早记录"按钮。
	hasMore := hasMoreMessages || hasMoreEvents
	if !hasMore {
		nextCursor = conversationPageCursor{}
	}
	// messagesCutoff：见 checkpointCutoffValue —— 客户端要拿它把**本地**那一份里比节点更新的
	// 消息也丢掉（它的列表是"本地内容 ∪ 这份回包"，只过滤服务端这份挡不住已被缓存的回合）。
	response := map[string]any{"conversation": c, "activeRunId": activeRunID, "messages": messages, "events": events, "hasMore": hasMore, "hasMoreMessages": hasMoreMessages, "nextCursor": encodeConversationPageCursor(nextCursor), "messagesCutoff": checkpointCutoffValue(cutoff), "messagesVisibleAfter": checkpointCutoffValue(rewoundAt)}
	if historyVersion != "" {
		response["historyVersion"] = historyVersion
	}
	writeJSON(w, http.StatusOK, response)
}

// Capture the version before reading the page. A write between the two reads
// can cause another refresh, but the page never claims to have seen that write.
// SQLite's conversation-only indexes include rowid as the implicit tie breaker,
// so out-of-order event timestamps still advance the version in insertion order.
func (s *Server) conversationHistoryVersion(ctx context.Context, c Conversation, activeRunID *string, cutoff, rewoundAt *time.Time, limit int) (string, error) {
	pruneRevision := s.historyPruneRevision.Load()
	var messageID, eventID sql.NullString
	err := s.db.QueryRowContext(ctx, `select
		(select id from messages where conversation_id=? order by rowid desc limit 1),
		(select id from events where conversation_id=? and `+replayableEventsPredicate("events")+` order by rowid desc limit 1)`, c.ID, c.ID).Scan(&messageID, &eventID)
	if err != nil {
		return "", err
	}
	version := sha256.Sum256(mustJSON([]any{c, activeRunID, cutoff, rewoundAt, limit, messageID.String, eventID.String, pruneRevision}))
	return base64.RawURLEncoding.EncodeToString(version[:]), nil
}

func (s *Server) listConversationActivity(w http.ResponseWriter, r *http.Request) {
	var input conversationActivityRequest
	if !decode(w, r, &input) {
		return
	}
	if len(input.Cursors) > maxConversationActivityCursors {
		writeError(w, http.StatusBadRequest, fmt.Errorf("at most %d conversation cursors are allowed", maxConversationActivityCursors))
		return
	}

	projectID := chi.URLParam(r, "projectID")
	seen := make(map[string]struct{}, len(input.Cursors))
	items := make([]conversationActivityItem, 0, len(input.Cursors))
	missingConversationIDs := make([]string, 0)
	for _, cursor := range input.Cursors {
		if cursor.ConversationID == "" {
			writeError(w, http.StatusBadRequest, errors.New("conversationId is required"))
			return
		}
		if _, duplicate := seen[cursor.ConversationID]; duplicate {
			writeError(w, http.StatusBadRequest, errors.New("conversationId must be unique"))
			return
		}
		seen[cursor.ConversationID] = struct{}{}
		if cursor.After != nil && (cursor.After.ID == "" || cursor.After.CreatedAt.IsZero()) {
			writeError(w, http.StatusBadRequest, errors.New("after cursor is invalid"))
			return
		}

		var conversationProjectID string
		var supervisionInternal bool
		err := s.db.QueryRowContext(r.Context(), `select c.project_id, exists(select 1 from supervision_conversation_links l where l.conversation_id=c.id) from conversations c where c.id=?`, cursor.ConversationID).Scan(&conversationProjectID, &supervisionInternal)
		if errors.Is(err, sql.ErrNoRows) {
			missingConversationIDs = append(missingConversationIDs, cursor.ConversationID)
			continue
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		// 托管内部角色会话对普通目录不可见：旧会话里残留的标签页会带着这些 ID 来对账，
		// 按“已不存在”回报，让前端自动摘掉幽灵标签（直链打开仍由详情接口兜底）。
		if supervisionInternal {
			missingConversationIDs = append(missingConversationIDs, cursor.ConversationID)
			continue
		}
		if conversationProjectID != projectID {
			writeError(w, http.StatusNotFound, errors.New("conversation not found in project"))
			return
		}

		item := conversationActivityItem{ConversationID: cursor.ConversationID, Events: []Event{}}
		var latest conversationPagePosition
		latestQuery := `select created_at,id from events where conversation_id=?`
		latestArgs := []any{cursor.ConversationID}
		if cutoff, rewoundAt, cutoffErr := checkpointVisibilityFor(r.Context(), s.db, cursor.ConversationID); cutoffErr != nil {
			writeError(w, http.StatusInternalServerError, cutoffErr)
			return
		} else if clause, clauseArgs := checkpointVisibilityClause("created_at", cutoff, rewoundAt); clause != "" {
			latestQuery += " and " + clause
			latestArgs = append(latestArgs, clauseArgs...)
		}
		latestQuery += ` order by created_at desc,id desc limit 1`
		err = s.db.QueryRowContext(r.Context(), latestQuery, latestArgs...).Scan(&latest.CreatedAt, &latest.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if err == nil {
			item.LatestPosition = &latest
		}

		query := `select id,conversation_id,run_id,type,payload,created_at from events where conversation_id=?`
		args := []any{cursor.ConversationID}
		cutoff, rewoundAt, cutoffErr := checkpointVisibilityFor(r.Context(), s.db, cursor.ConversationID)
		if cutoffErr != nil {
			writeError(w, http.StatusInternalServerError, cutoffErr)
			return
		}
		if clause, clauseArgs := checkpointVisibilityClause("created_at", cutoff, rewoundAt); clause != "" {
			query += " and " + clause
			args = append(args, clauseArgs...)
		}
		if cursor.After != nil {
			query += ` and (created_at > ? or (created_at = ? and id > ?))`
			args = append(args, cursor.After.CreatedAt, cursor.After.CreatedAt, cursor.After.ID)
		}
		query += ` order by created_at asc,id asc limit ?`
		args = append(args, conversationActivityEventLimit+1)
		rows, err := s.db.QueryContext(r.Context(), query, args...)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		for rows.Next() {
			var event Event
			var payload string
			if err := rows.Scan(&event.ID, &event.ConversationID, &event.RunID, &event.Type, &payload, &event.CreatedAt); err != nil {
				rows.Close()
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			event.Payload = json.RawMessage(payload)
			item.Events = append(item.Events, event)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		rows.Close()
		if len(item.Events) > conversationActivityEventLimit {
			item.Events = item.Events[:conversationActivityEventLimit]
			item.Truncated = true
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, conversationActivityResponse{Conversations: items, MissingConversationIDs: missingConversationIDs})
}

func (s *Server) listInputHistory(w http.ResponseWriter, r *http.Request) {
	conversationID := chi.URLParam(r, "conversationID")
	limit := 100
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 {
			writeError(w, http.StatusBadRequest, errors.New("limit must be a positive integer"))
			return
		}
		if parsed < limit {
			limit = parsed
		}
	}
	var exists bool
	if err := s.db.QueryRowContext(r.Context(), `select exists(select 1 from conversations where id=?)`, conversationID).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !exists {
		writeError(w, http.StatusNotFound, errors.New("conversation not found"))
		return
	}
	query := `select content from messages where conversation_id=? and role='user'`
	args := []any{conversationID}
	if cutoff, rewoundAt, cutoffErr := checkpointVisibilityFor(r.Context(), s.db, conversationID); cutoffErr != nil {
		writeError(w, http.StatusInternalServerError, cutoffErr)
		return
	} else if clause, clauseArgs := checkpointVisibilityClause("created_at", cutoff, rewoundAt); clause != "" {
		query += " and " + clause
		args = append(args, clauseArgs...)
	}
	query += ` order by created_at desc limit ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer rows.Close()
	history := make([]string, 0, limit)
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		history = append(history, content)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	for left, right := 0, len(history)-1; left < right; left, right = left+1, right-1 {
		history[left], history[right] = history[right], history[left]
	}
	writeJSON(w, http.StatusOK, history)
}

// listProjectInputHistory 返回项目级别的用户输入历史（最近 limit 条），
// 连续重复内容会被压缩为一条。与对话级别的历史不同，它在新建/清空对话后仍然保留。
func (s *Server) listProjectInputHistory(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	limit := 100
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 {
			writeError(w, http.StatusBadRequest, errors.New("limit must be a positive integer"))
			return
		}
		if parsed < limit {
			limit = parsed
		}
	}
	// ↑ 的输入历史是**项目级**的（跨会话），所以逐会话的可见性边界要在这里按行判断：
	// 被回退掉的那些提示词不该出现在候选里（它们描述的工作已经作废了）。
	// 托管内部角色会话的 user 消息是 100–370KB 的调度决策 JSON，不是用户输入：
	// 混进来会让一条 input-history 响应冲到 15MB，前端解析常驻内存还会按 Markdown 渲染。
	rows, err := s.db.QueryContext(r.Context(), `select messages.content from messages join conversations on conversations.id = messages.conversation_id where conversations.project_id = ? and messages.role = 'user' and not exists(select 1 from supervision_conversation_links l where l.conversation_id = conversations.id) and (conversations.checkpoint_hidden_after is null or messages.created_at <= conversations.checkpoint_hidden_after or messages.created_at > conversations.checkpoint_rewound_at) order by messages.created_at desc limit ?`, projectID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer rows.Close()
	history := make([]string, 0, limit)
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		history = append(history, content)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 反转为按时间正序（旧 -> 新）
	for left, right := 0, len(history)-1; left < right; left, right = left+1, right-1 {
		history[left], history[right] = history[right], history[left]
	}
	// 压缩连续重复项：连续多次输入相同内容只保留一条
	deduped := make([]string, 0, len(history))
	for _, content := range history {
		if len(deduped) > 0 && deduped[len(deduped)-1] == content {
			continue
		}
		deduped = append(deduped, content)
	}
	writeJSON(w, http.StatusOK, deduped)
}

func (s *Server) activateConversation(w http.ResponseWriter, r *http.Request) {
	conversationID := chi.URLParam(r, "conversationID")
	if s.isOrchestrationConversation(r.Context(), conversationID) {
		writeError(w, http.StatusConflict, errors.New("automatic orchestration conversations cannot be activated"))
		return
	}
	// Activation updates the project-level current conversation shared by every
	// connected client.
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	if err := rejectActiveSupervisionConversation(r.Context(), s.db, conversationID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	var conversation Conversation
	err = tx.QueryRowContext(r.Context(), `select id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,agent_profile_revision_id,execution_policy,status,permission_mode,model_override,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at from conversations where id=?`, conversationID).Scan(&conversation.ID, &conversation.ProjectID, &conversation.ClaudeSessionID, &conversation.AgentID, &conversation.AgentSessionID, &conversation.AgentRuntimeID, &conversation.AgentProfileRevisionID, &conversation.ExecutionPolicy, &conversation.Status, &conversation.PermissionMode, &conversation.ModelOverride, &conversation.Title, &conversation.LastActivityAt, &conversation.ClaudeInitialized, &conversation.AgentInitialized, &conversation.IsCurrent, &conversation.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("conversation not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if conversation.IsCurrent && conversation.Status != "archived" {
		writeJSON(w, http.StatusOK, conversation)
		return
	}
	// A cleared conversation keeps its native session ID and persisted messages
	// so it can be explicitly reopened from history. Only activation changes it
	// back to idle; direct stale sends remain rejected by startMessage.
	if conversation.Status == "archived" {
		s.mu.Lock()
		stopping := s.sessions[conversation.ID] != nil && s.sessions[conversation.ID].stopping
		s.mu.Unlock()
		if !stopping {
			if _, err = tx.ExecContext(r.Context(), `update conversations set status='idle' where id=? and status='archived'`, conversation.ID); err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			conversation.Status = "idle"
		}
	}
	if _, err = tx.ExecContext(r.Context(), `update conversations set is_current=0 where project_id=? and is_current=1`, conversation.ProjectID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if _, err = tx.ExecContext(r.Context(), `update conversations set is_current=1 where id=?`, conversation.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err = tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	conversation.IsCurrent = true
	// is_current 是跨端共享的选择。状态事件唤醒桌面端列表，远程事件
	// 推进手机快照版本并触发其刷新。
	s.broadcastStateEvent(stEvProjects, conversation.ProjectID)
	s.broadcastConversationEvent(Event{
		ID:             uuid.NewString(),
		ConversationID: conversation.ID,
		Type:           "conversation.activated",
		Payload:        mustJSON(map[string]string{"conversationId": conversation.ID, "projectId": conversation.ProjectID}),
		CreatedAt:      time.Now().UTC(),
	})
	writeJSON(w, http.StatusOK, conversation)
}

func (s *Server) setConversationPermissionMode(w http.ResponseWriter, r *http.Request) {
	var input struct {
		PermissionMode string `json:"permissionMode"`
	}
	if !decode(w, r, &input) {
		return
	}
	if s.isOrchestrationConversation(r.Context(), chi.URLParam(r, "conversationID")) {
		writeError(w, http.StatusConflict, errors.New("automatic orchestration conversations are read-only"))
		return
	}
	// Keep permission changes ordered with conversation clearing and activation.
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	if err := rejectActiveSupervisionConversation(r.Context(), s.db, chi.URLParam(r, "conversationID")); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}

	conversationID := chi.URLParam(r, "conversationID")
	var conversation Conversation
	err := s.db.QueryRowContext(r.Context(), `select id,project_id,claude_session_id,agent_id,agent_session_id,agent_runtime_id,agent_profile_revision_id,execution_policy,status,permission_mode,model_override,title,last_activity_at,claude_initialized,agent_initialized,is_current,created_at from conversations where id=$1`, conversationID).Scan(&conversation.ID, &conversation.ProjectID, &conversation.ClaudeSessionID, &conversation.AgentID, &conversation.AgentSessionID, &conversation.AgentRuntimeID, &conversation.AgentProfileRevisionID, &conversation.ExecutionPolicy, &conversation.Status, &conversation.PermissionMode, &conversation.ModelOverride, &conversation.Title, &conversation.LastActivityAt, &conversation.ClaudeInitialized, &conversation.AgentInitialized, &conversation.IsCurrent, &conversation.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("conversation not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !validAgentPolicy(conversation.AgentID, input.PermissionMode) {
		writeError(w, http.StatusBadRequest, errors.New("该 Agent 不支持这种执行策略"))
		return
	}
	if conversation.Status != "idle" {
		writeError(w, http.StatusConflict, errors.New("stop the active agent run before changing permission mode"))
		return
	}
	if handingOff, err := s.conversationHandoffInProgress(r.Context(), conversationID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	} else if handingOff {
		writeError(w, http.StatusConflict, errors.New("context handoff is in progress"))
		return
	}
	if !s.sessionManager.retireForConfiguration(conversationID) {
		writeError(w, http.StatusConflict, errors.New("the native agent session is stopping for the new permission mode; retry shortly"))
		return
	}
	result, err := s.db.ExecContext(r.Context(), `update conversations set permission_mode=?,execution_policy=? where id=? and status='idle'`, input.PermissionMode, input.PermissionMode, conversationID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	updated, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if updated != 1 {
		writeError(w, http.StatusConflict, errors.New("stop the active agent run before changing permission mode"))
		return
	}
	conversation.PermissionMode = input.PermissionMode
	conversation.ExecutionPolicy = input.PermissionMode
	writeJSON(w, http.StatusOK, conversation)
}

type shortcutInput struct {
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Kind          string   `json:"kind"`
	Template      string   `json:"template"`
	Scope         string   `json:"scope"`
	DefaultAction string   `json:"defaultAction"`
	GroupName     string   `json:"groupName"`
	Pinned        bool     `json:"pinned"`
	Enabled       *bool    `json:"enabled"`
	SortOrder     int      `json:"sortOrder"`
	ProjectIDs    []string `json:"projectIds"`
}

func validShortcut(shortcut shortcutInput) error {
	shortcut.Name = strings.TrimSpace(shortcut.Name)
	shortcut.Template = strings.TrimSpace(shortcut.Template)
	if shortcut.Name == "" || len([]rune(shortcut.Name)) > 64 {
		return errors.New("shortcut name must be between 1 and 64 characters")
	}
	if shortcut.Template == "" || len([]rune(shortcut.Template)) > 12000 {
		return errors.New("shortcut template must be between 1 and 12000 characters")
	}
	if shortcut.Kind != "prompt" && shortcut.Kind != "snippet" && shortcut.Kind != "command_request" {
		return errors.New("unsupported shortcut kind")
	}
	if shortcut.Scope != "local" && shortcut.Scope != "project" {
		return errors.New("unsupported shortcut scope")
	}
	if shortcut.DefaultAction != "fill" && shortcut.DefaultAction != "confirm" && shortcut.DefaultAction != "run" {
		return errors.New("unsupported shortcut action")
	}
	if shortcut.Kind == "snippet" && shortcut.DefaultAction != "fill" {
		return errors.New("snippets can only fill the composer")
	}
	if shortcut.Kind == "command_request" && shortcut.DefaultAction != "confirm" {
		return errors.New("command shortcuts require confirmation")
	}
	if shortcut.Scope == "project" && len(shortcut.ProjectIDs) == 0 {
		return errors.New("project shortcuts require at least one project")
	}
	return nil
}

func normalizedProjectIDs(ids []string) []string {
	seen := map[string]bool{}
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		result = append(result, id)
	}
	return result
}

func scanShortcut(row interface{ Scan(...any) error }) (Shortcut, error) {
	var shortcut Shortcut
	var pinned, enabled int
	err := row.Scan(&shortcut.ID, &shortcut.Name, &shortcut.Description, &shortcut.Kind, &shortcut.Template, &shortcut.Scope, &shortcut.DefaultAction, &shortcut.GroupName, &pinned, &enabled, &shortcut.SortOrder, &shortcut.CreatedAt, &shortcut.UpdatedAt)
	shortcut.Pinned = pinned != 0
	shortcut.Enabled = enabled != 0
	return shortcut, err
}

func (s *Server) shortcutProjectIDs(ctx context.Context, shortcutID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `select project_id from shortcut_projects where shortcut_id=? order by project_id`, shortcutID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projectIDs := []string{}
	for rows.Next() {
		var projectID string
		if err := rows.Scan(&projectID); err != nil {
			return nil, err
		}
		projectIDs = append(projectIDs, projectID)
	}
	return projectIDs, rows.Err()
}

func (s *Server) listShortcuts(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	includeDisabled := r.URL.Query().Get("includeDisabled") == "true"
	query := `select distinct s.id,s.name,s.description,s.kind,s.template,s.scope,s.default_action,s.group_name,s.pinned,s.enabled,s.sort_order,s.created_at,s.updated_at from shortcuts s left join shortcut_projects sp on sp.shortcut_id=s.id where (s.scope='local' or sp.project_id=?)`
	if !includeDisabled {
		query += ` and s.enabled=1`
	}
	query += ` order by s.sort_order,s.name`
	rows, err := s.db.QueryContext(r.Context(), query, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	shortcuts := []Shortcut{}
	for rows.Next() {
		shortcut, err := scanShortcut(rows)
		if err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		shortcuts = append(shortcuts, shortcut)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := rows.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	for index := range shortcuts {
		projectIDs, err := s.shortcutProjectIDs(r.Context(), shortcuts[index].ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		shortcuts[index].ProjectIDs = projectIDs
	}
	writeJSON(w, http.StatusOK, shortcuts)
}

type reorderShortcutsInput struct {
	Kind       string   `json:"kind"`
	OrderedIDs []string `json:"orderedIds"`
}

// reorderShortcuts 以提交的完整顺序一次性重写某类别（提示词/命令）在当前项目下可见
// 快捷方式的 sort_order。客户端必须提交该类别在当前项目下可见的全部 id（无增减），
// 服务端据此校验为一种排列后，在单个事务内按数组下标重新编号，保证原子与幂等。
func (s *Server) reorderShortcuts(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	var input reorderShortcutsInput
	if !decode(w, r, &input) {
		return
	}
	if input.Kind != "prompt" && input.Kind != "snippet" && input.Kind != "command_request" {
		writeError(w, http.StatusBadRequest, errors.New("invalid shortcut kind"))
		return
	}
	if len(input.OrderedIDs) == 0 {
		writeError(w, http.StatusBadRequest, errors.New("orderedIds must not be empty"))
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `select distinct s.id from shortcuts s left join shortcut_projects sp on sp.shortcut_id=s.id where s.kind=? and (s.scope='local' or sp.project_id=?)`, input.Kind, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	expected := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if !expected[id] {
			expected[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := rows.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	seen := map[string]bool{}
	for _, id := range input.OrderedIDs {
		if !expected[id] {
			writeError(w, http.StatusBadRequest, errors.New("orderedIds must contain exactly the visible shortcuts of this kind"))
			return
		}
		if seen[id] {
			writeError(w, http.StatusBadRequest, errors.New("orderedIds contains duplicates"))
			return
		}
		seen[id] = true
	}
	if len(seen) != len(expected) {
		writeError(w, http.StatusBadRequest, errors.New("orderedIds must contain exactly the visible shortcuts of this kind"))
		return
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	for index, id := range input.OrderedIDs {
		if _, err := tx.ExecContext(r.Context(), `update shortcuts set sort_order=?,updated_at=? where id=?`, index, now, id); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	if _, err := tx.ExecContext(r.Context(), `insert into shortcut_audit_events (id,shortcut_id,action,payload,created_at) values (?,?,?,?,?)`, uuid.NewString(), nil, "reordered", mustJSON(map[string]any{"kind": input.Kind, "count": len(input.OrderedIDs)}), now); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"reordered": len(input.OrderedIDs)})
}

func (s *Server) seedDefaultShortcuts(w http.ResponseWriter, r *http.Request) {
	seeded, created, err := s.ensureDefaultShortcuts(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seeded": seeded, "created": created})
}

func (s *Server) startDefaultShortcutInitialization() {
	s.runWG.Go(func() {
		s.initializeDefaultShortcuts(s.runtimeCtx, 30*time.Second)
	})
}

func (s *Server) initializeDefaultShortcuts(ctx context.Context, retryDelay time.Duration) {
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _, err := s.ensureDefaultShortcuts(attempt)
		cancel()
		if err == nil || ctx.Err() != nil {
			return
		}
		log.Printf("initialize default shortcuts: %v; retrying in %s", err, retryDelay)
		if !sleepWithContext(ctx, retryDelay) {
			return
		}
	}
}

func (s *Server) ensureDefaultShortcuts(ctx context.Context) (bool, int, error) {
	const seedKey = "common_shortcuts_v1"
	defaults := []struct {
		name, kind, template, group, action string
	}{
		{"了解项目", "prompt", "请快速了解当前项目的目录结构、技术栈和关键入口，简洁总结。", "常用提示词", "run"},
		{"检查状态", "prompt", "请检查当前项目的 Git 状态、未完成工作和明显风险，简洁总结。", "常用提示词", "run"},
		{"审查改动", "prompt", "请审查当前项目尚未提交的改动，指出风险、测试缺口和建议。", "常用提示词", "run"},
		{"清屏", "command_request", "/clear", "常用命令", "confirm"},
		{"压缩上下文", "command_request", "/compact", "常用命令", "confirm"},
		// 曾经是 `/review`：它已不在 Claude Code 2.1.266 的命令目录里（隐藏但可用，
		// 跑一次会真的执行、要花钱），换成目录内的技能命令（见 docs/37 §2.4）。
		{"代码审查", "command_request", "/code-review", "常用命令", "confirm"},
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback()
	var value string
	err = tx.QueryRowContext(ctx, `select value from app_metadata where key=?`, seedKey).Scan(&value)
	if err == nil {
		return false, 0, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, 0, err
	}
	now := time.Now().UTC()
	created := 0
	for _, shortcut := range defaults {
		var exists bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from shortcuts where scope='local' and kind=? and name=?)`, shortcut.kind, shortcut.name).Scan(&exists); err != nil {
			return false, 0, err
		}
		if exists {
			continue
		}
		id := uuid.NewString()
		if _, err := tx.ExecContext(ctx, `insert into shortcuts (id,name,description,kind,template,scope,default_action,group_name,pinned,enabled,sort_order,created_at,updated_at) values (?,?,?,?,?,'local',?,?,1,1,0,?,?)`, id, shortcut.name, "", shortcut.kind, shortcut.template, shortcut.action, shortcut.group, now, now); err != nil {
			return false, 0, err
		}
		if _, err := tx.ExecContext(ctx, `insert into shortcut_audit_events (id,shortcut_id,action,payload,created_at) values (?,?,?,?,?)`, uuid.NewString(), id, "created", mustJSON(map[string]any{"name": shortcut.name, "source": "default"}), now); err != nil {
			return false, 0, err
		}
		created++
	}
	if _, err := tx.ExecContext(ctx, `insert into app_metadata (key,value) values (?,?)`, seedKey, now.Format(time.RFC3339Nano)); err != nil {
		return false, 0, err
	}
	if created > 0 {
		if _, err := tx.ExecContext(ctx, `update remote_instance set snapshot_revision=snapshot_revision+1,updated_at=?`, now); err != nil {
			return false, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, 0, err
	}
	if created > 0 {
		s.broadcastStateEvent(stEvShortcuts, "")
	}
	return true, created, nil
}

// migrateLegacyReviewShortcut 修复 v1 种子数据里那条已失效的默认命令。
//
// common_shortcuts_v1 把「代码审查」写成 `/review`，而 Claude Code 2.1.266 的命令目录里
// 已经没有它（隐藏但仍可执行：跑一次会真的审查、要花钱，却不在任何可见列表里，见
// docs/37 §2.4）。defaults 数组只对新库生效，已有库需要一次定向修复。
//
// 只命中与种子完全一致的那一行（本地范围 + 命令类型 + 同名 + 同模板），用户改过的、
// 或另建的条目一律不动；修复写 shortcut_audit_events，与其它快捷方式管理操作同一套审计。
func (s *Server) migrateLegacyReviewShortcut(ctx context.Context, now time.Time) error {
	const fixedKey = "common_shortcuts_review_fix_v1"
	var value string
	err := s.db.QueryRowContext(ctx, `select value from app_metadata where key=?`, fixedKey).Scan(&value)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("inspect shortcut fix marker: %w", err)
	}
	var id string
	err = s.db.QueryRowContext(ctx, `select id from shortcuts where scope='local' and kind='command_request' and name='代码审查' and template='/review'`).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("find legacy review shortcut: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if id != "" {
		if _, err := tx.ExecContext(ctx, `update shortcuts set template='/code-review', updated_at=? where id=?`, now, id); err != nil {
			return fmt.Errorf("repair legacy review shortcut: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `insert into shortcut_audit_events (id,shortcut_id,action,payload,created_at) values (?,?,?,?,?)`,
			uuid.NewString(), id, "updated", mustJSON(map[string]any{"from": "/review", "to": "/code-review", "source": "migration"}), now); err != nil {
			return fmt.Errorf("audit legacy review shortcut: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `insert into app_metadata (key,value) values (?,?)`, fixedKey, now.Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("record shortcut fix marker: %w", err)
	}
	return tx.Commit()
}

func (s *Server) saveShortcut(w http.ResponseWriter, r *http.Request, id string, created bool) {
	var input shortcutInput
	if !decode(w, r, &input) {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	input.Description = strings.TrimSpace(input.Description)
	input.Template = strings.TrimSpace(input.Template)
	input.GroupName = strings.TrimSpace(input.GroupName)
	input.ProjectIDs = normalizedProjectIDs(input.ProjectIDs)
	if err := validShortcut(input); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	enabled := true
	createdAt := now
	if !created {
		var existingEnabled bool
		if err = tx.QueryRowContext(r.Context(), `select enabled,created_at from shortcuts where id=?`, id).Scan(&existingEnabled, &createdAt); errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("shortcut not found"))
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		enabled = existingEnabled
	}
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	if created {
		_, err = tx.ExecContext(r.Context(), `insert into shortcuts (id,name,description,kind,template,scope,default_action,group_name,pinned,enabled,sort_order,created_at,updated_at) values (?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, input.Name, input.Description, input.Kind, input.Template, input.Scope, input.DefaultAction, input.GroupName, input.Pinned, enabled, input.SortOrder, now, now)
	} else {
		result, updateErr := tx.ExecContext(r.Context(), `update shortcuts set name=?,description=?,kind=?,template=?,scope=?,default_action=?,group_name=?,pinned=?,enabled=?,sort_order=?,updated_at=? where id=?`, input.Name, input.Description, input.Kind, input.Template, input.Scope, input.DefaultAction, input.GroupName, input.Pinned, enabled, input.SortOrder, now, id)
		err = updateErr
		if err == nil {
			changed, changedErr := result.RowsAffected()
			if changedErr != nil {
				err = changedErr
			} else if changed != 1 {
				err = sql.ErrNoRows
			}
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("shortcut not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if _, err = tx.ExecContext(r.Context(), `delete from shortcut_projects where shortcut_id=?`, id); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if input.Scope == "project" {
		for _, projectID := range input.ProjectIDs {
			if _, err = tx.ExecContext(r.Context(), `insert into shortcut_projects (shortcut_id,project_id) values (?,?)`, id, projectID); err != nil {
				writeError(w, http.StatusBadRequest, errors.New("项目不可用"))
				return
			}
		}
	}
	action := "updated"
	if created {
		action = "created"
	}
	if _, err = tx.ExecContext(r.Context(), `insert into shortcut_audit_events (id,shortcut_id,action,payload,created_at) values (?,?,?,?,?)`, uuid.NewString(), id, action, mustJSON(map[string]any{"name": input.Name}), now); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err = tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	shortcut := Shortcut{ID: id, Name: input.Name, Description: input.Description, Kind: input.Kind, Template: input.Template, Scope: input.Scope, DefaultAction: input.DefaultAction, GroupName: input.GroupName, Pinned: input.Pinned, Enabled: enabled, SortOrder: input.SortOrder, ProjectIDs: input.ProjectIDs, CreatedAt: createdAt, UpdatedAt: now}
	writeJSON(w, map[bool]int{true: http.StatusCreated, false: http.StatusOK}[created], shortcut)
}

func (s *Server) createShortcut(w http.ResponseWriter, r *http.Request) {
	s.saveShortcut(w, r, uuid.NewString(), true)
}
func (s *Server) updateShortcut(w http.ResponseWriter, r *http.Request) {
	s.saveShortcut(w, r, chi.URLParam(r, "shortcutID"), false)
}

func (s *Server) deleteShortcut(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "shortcutID")
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(r.Context(), `delete from shortcuts where id=?`, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	changed, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if changed != 1 {
		writeError(w, http.StatusNotFound, errors.New("shortcut not found"))
		return
	}
	if _, err = tx.ExecContext(r.Context(), `insert into shortcut_audit_events (id,shortcut_id,action,payload,created_at) values (?,?,?,?,?)`, uuid.NewString(), nil, "deleted", mustJSON(map[string]string{"shortcutId": id}), time.Now().UTC()); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err = tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) shortcutForConversation(ctx context.Context, shortcutID, conversationID string) (Shortcut, Conversation, Project, error) {
	var conversation Conversation
	var project Project
	err := s.db.QueryRowContext(ctx, `select c.id,c.project_id,c.claude_session_id,c.agent_id,c.agent_session_id,c.agent_runtime_id,c.agent_profile_revision_id,c.execution_policy,c.status,c.permission_mode,c.model_override,c.title,c.last_activity_at,c.claude_initialized,c.agent_initialized,c.is_current,c.created_at,p.id,p.name,p.path,coalesce(nullif(p.runner_id,''),p.runner),p.git_branch,p.claude_ready,p.created_at from conversations c join projects p on p.id=c.project_id where c.id=?`, conversationID).Scan(&conversation.ID, &conversation.ProjectID, &conversation.ClaudeSessionID, &conversation.AgentID, &conversation.AgentSessionID, &conversation.AgentRuntimeID, &conversation.AgentProfileRevisionID, &conversation.ExecutionPolicy, &conversation.Status, &conversation.PermissionMode, &conversation.ModelOverride, &conversation.Title, &conversation.LastActivityAt, &conversation.ClaudeInitialized, &conversation.AgentInitialized, &conversation.IsCurrent, &conversation.CreatedAt, &project.ID, &project.Name, &project.Path, &project.Runner, &project.GitBranch, &project.ClaudeReady, &project.CreatedAt)
	if err != nil {
		return Shortcut{}, Conversation{}, Project{}, err
	}
	project.RunnerID = project.Runner
	row := s.db.QueryRowContext(ctx, `select s.id,s.name,s.description,s.kind,s.template,s.scope,s.default_action,s.group_name,s.pinned,s.enabled,s.sort_order,s.created_at,s.updated_at from shortcuts s where s.id=? and s.enabled=1 and (s.scope='local' or exists(select 1 from shortcut_projects sp where sp.shortcut_id=s.id and sp.project_id=?))`, shortcutID, project.ID)
	shortcut, err := scanShortcut(row)
	if err == nil {
		shortcut.ProjectIDs, err = s.shortcutProjectIDs(ctx, shortcut.ID)
	}
	return shortcut, conversation, project, err
}

func renderShortcut(shortcut Shortcut, conversation Conversation, project Project, variables map[string]string) (string, error) {
	values := map[string]string{"project.name": project.Name, "project.path": project.Path, "project.branch": project.GitBranch, "conversation.title": conversation.Title, "selection": strings.TrimSpace(variables["selection"]), "error": strings.TrimSpace(variables["error"])}
	for _, required := range []string{"selection", "error"} {
		if strings.Contains(shortcut.Template, "${"+required+"}") && values[required] == "" {
			return "", fmt.Errorf("%s is required", required)
		}
	}
	replacer := make([]string, 0, len(values)*2)
	for key, value := range values {
		replacer = append(replacer, "${"+key+"}", value)
	}
	rendered := strings.TrimSpace(strings.NewReplacer(replacer...).Replace(shortcut.Template))
	if strings.Contains(rendered, "${") {
		return "", errors.New("shortcut contains an unsupported variable")
	}
	if rendered == "" || len([]rune(rendered)) > 12000 {
		return "", errors.New("rendered shortcut is invalid")
	}
	if shortcut.Kind == "command_request" {
		if strings.HasPrefix(rendered, "/") {
			// Slash commands (e.g. /compact, /clear, /review) are native CLI
			// commands — pass them through verbatim so the CLI executes them
			// directly rather than treating them as a prompt to the model.
		} else {
			rendered = "请在当前项目中执行以下命令：\n`" + rendered + "`\n\n遵循当前权限模式；完成后总结结果。"
		}
	}
	return rendered, nil
}

func (s *Server) previewShortcut(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Variables map[string]string `json:"variables"`
	}
	if !decode(w, r, &input) {
		return
	}
	shortcut, conversation, project, err := s.shortcutForConversation(r.Context(), chi.URLParam(r, "shortcutID"), chi.URLParam(r, "conversationID"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("shortcut or conversation not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	rendered, err := renderShortcut(shortcut, conversation, project, input.Variables)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"shortcut": shortcut, "content": rendered, "requiresConfirmation": shortcut.DefaultAction == "confirm"})
}

func (s *Server) listShortcutRuns(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.QueryContext(r.Context(), `select id,coalesce(shortcut_id,''),conversation_id,coalesce(run_id,''),rendered_content,action,status,created_at,completed_at from shortcut_runs where conversation_id=? order by created_at desc limit 20`, chi.URLParam(r, "conversationID"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer rows.Close()
	items := []ShortcutRun{}
	for rows.Next() {
		var item ShortcutRun
		if err := rows.Scan(&item.ID, &item.ShortcutID, &item.ConversationID, &item.RunID, &item.RenderedContent, &item.Action, &item.Status, &item.CreatedAt, &item.CompletedAt); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) sendMessage(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Content         string              `json:"content"`
		Attachments     []MessageAttachment `json:"attachments"`
		ClientRequestID string              `json:"clientRequestId"`
	}
	if !decode(w, r, &input) {
		return
	}
	conversationID := chi.URLParam(r, "conversationID")

	// 会话正在跑的时候，这条消息默认**插进当前回合**而不是排队：Claude 系的
	// stream-json 会话支持在回合中途接收新的 user 帧，模型在下一次工具返回后
	// 就能看到并按它调整。只有做不到的情况（非流式 Runner、会话没有活跃回合、
	// 交接/编排等只读场景）才回落到原来的一次性 startMessage。
	//
	// 这里刻意不提供 mode 参数：想要"等这一轮彻底结束再说"的客户端走预约发送
	// （先等空闲再 POST），那是另一套已经存在的语义，不该在同一个接口里再分叉。
	if len(input.Attachments) == 0 {
		if m, runID, handled, status, err := s.trySteerMessage(r.Context(), conversationID, input.Content, input.ClientRequestID); handled {
			if err != nil {
				writeError(w, status, err)
				return
			}
			writeJSON(w, http.StatusAccepted, map[string]any{"message": m, "runId": runID})
			return
		}
	}
	m, runID, _, status, err := s.startMessage(r.Context(), conversationID, input.Content, input.ClientRequestID, nil, input.Attachments)
	if err != nil {
		writeError(w, status, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"message": m, "runId": runID})
}

// trySteerMessage 把一条用户消息注入**正在执行的回合**。
//
// 返回 handled=false 表示这次发送不该走插话（会话没在跑、Runner 不支持、交接或
// 只读场景），调用方应回落到普通的 startMessage —— 行为与改造前完全一致。
//
// 为什么不建新 Run：插话在 CLI 侧只是当前回合里多出来的一条 user 消息，不会产生
// 第二个 result。若在平台侧再建一个 Run，两个 Run 的 sink 会同时挂在同一个进程上，
// 用量记两遍、时间线两条并行、Stop 时还会互相判终态。所以插话只落一条 messages 行，
// run_id 复用当前回合。
func (s *Server) trySteerMessage(ctx context.Context, conversationID, content, clientRequestID string) (Message, string, bool, int, error) {
	content = strings.TrimSpace(content)
	clientRequestID = strings.TrimSpace(clientRequestID)
	if content == "" {
		// 空内容交给 startMessage 报出原有的 400，这里不抢它的文案。
		return Message{}, "", false, 0, nil
	}
	// 只读类会话不允许写入。这里只判断"能不能插话"，拒绝理由仍由 startMessage
	// 给出——两处文案必须一致，否则同一个限制会有两种说法。顺序也不能反：幂等重放
	// 必须排在它后面，否则一条重放的编排会话消息会被当成 202 成功，而 startMessage
	// 对同一请求返回的是 409。
	if s.isOrchestrationConversation(ctx, conversationID) || s.isScheduledConversation(ctx, conversationID) {
		return Message{}, "", false, 0, nil
	}
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()
	if closing {
		// 关停途中不再往任何会话里塞消息；交给 startMessage 回它的 503。
		return Message{}, "", false, 0, nil
	}
	if clientRequestID != "" {
		existing, found, err := messageForClientRequest(ctx, s.db, conversationID, clientRequestID)
		if err != nil {
			return Message{}, "", true, http.StatusInternalServerError, err
		}
		if found {
			// 幂等重放：这条消息已经投递过（插话或新回合皆可），原样返回。
			// 内容不一致必须拒绝 —— 与 startMessage 同一句文案，否则同一个约束
			// 会因为走了哪条路径而给出两种说法。
			if existing.Content != content || len(existing.Attachments) != 0 {
				return Message{}, "", true, http.StatusConflict, errors.New("client request ID was already used for different content")
			}
			return existing, existing.RunID, true, http.StatusAccepted, nil
		}
	}
	var status string
	var handingOff int
	err := s.db.QueryRowContext(ctx, "select c.status,(select count(*) from conversation_handoffs h where h.source_conversation_id=c.id and h.status in ('summarizing','initializing')) from conversations c where c.id=?", conversationID).Scan(&status, &handingOff)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, "", false, 0, nil
	}
	if err != nil {
		return Message{}, "", true, http.StatusInternalServerError, err
	}
	// status 是"有没有活跃回合"最便宜的粗筛：有回合在跑才会是 running。
	// 真正的裁决在 InjectPrompt 内部（session 自己的锁里），那里才不存在竞态。
	if status != "running" || handingOff > 0 {
		return Message{}, "", false, 0, nil
	}
	s.mu.Lock()
	session := s.sessions[conversationID]
	stopping := session != nil && session.stopping
	s.mu.Unlock()
	if session == nil || stopping {
		return Message{}, "", false, 0, nil
	}
	steerable, ok := session.agent.(SteerableAgentSession)
	if !ok {
		return Message{}, "", false, 0, nil
	}
	runID, err := steerable.InjectPrompt(content)
	if errors.Is(err, errNoActiveTurn) {
		return Message{}, "", false, 0, nil
	}
	if err != nil {
		// 写 stdin 失败基本等于会话进程已经死了：这条会话的回合会由 watcher 收尾。
		// 用 startMessage 同口径的 503（"会话不可用"），而不是 500，避免客户端把它
		// 当成平台 bug 去重试同一条注定失败的注入。
		return Message{}, "", true, http.StatusServiceUnavailable, err
	}
	// 先注入、再落库：反过来会留下一条"用户说了、模型没收到"的幽灵消息，比多一次
	// 重试更难解释。代价是落库失败时模型已经看到了这条指令，所以这里必须留日志。
	m := Message{ID: uuid.NewString(), ConversationID: conversationID, RunID: runID, Role: "user", Content: content, ClientRequestID: clientRequestID, CreatedAt: time.Now().UTC()}
	result, err := s.db.ExecContext(ctx, "insert into messages (id,conversation_id,run_id,role,content,client_request_id,parent_tool_use_id,created_at) values ($1,$2,$3,$4,$5,$6,$7,$8) on conflict do nothing", m.ID, m.ConversationID, m.RunID, m.Role, m.Content, clientRequestID, m.ParentToolUseID, m.CreatedAt)
	if err != nil {
		log.Printf("[steer] run %s already received the steering prompt but persisting its message failed: %v", runID, err)
		return Message{}, "", true, http.StatusInternalServerError, err
	}
	if clientRequestID != "" {
		if inserted, _ := result.RowsAffected(); inserted == 0 {
			existing, found, lookupErr := messageForClientRequest(ctx, s.db, conversationID, clientRequestID)
			if lookupErr != nil {
				return Message{}, "", true, http.StatusInternalServerError, lookupErr
			}
			if found {
				if existing.Content != content || len(existing.Attachments) != 0 {
					return Message{}, "", true, http.StatusConflict, errors.New("client request ID was already used for different content")
				}
				return existing, existing.RunID, true, http.StatusAccepted, nil
			}
		}
	}
	if _, err := s.db.ExecContext(ctx, "update conversations set last_activity_at=? where id=?", m.CreatedAt, conversationID); err != nil {
		log.Printf("[steer] update conversation activity for %s: %v", conversationID, err)
	}
	// 与普通发送同一条用户消息事件：移动端/多标签页靠它立刻看到这条插话。
	s.broadcastConversationEvent(Event{
		ID:             uuid.NewString(),
		ConversationID: conversationID,
		RunID:          runID,
		Type:           "user.message",
		Payload:        mustJSON(m),
		CreatedAt:      m.CreatedAt,
	})
	return m, runID, true, http.StatusAccepted, nil
}

func (s *Server) runShortcut(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Variables map[string]string `json:"variables"`
		Action    string            `json:"action"`
	}
	if !decode(w, r, &input) {
		return
	}
	conversationID, shortcutID := chi.URLParam(r, "conversationID"), chi.URLParam(r, "shortcutID")
	shortcut, conversation, project, err := s.shortcutForConversation(r.Context(), shortcutID, conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("shortcut or conversation not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if shortcut.Kind == "snippet" {
		writeError(w, http.StatusBadRequest, errors.New("snippets cannot run"))
		return
	}
	if input.Action != "confirm" && input.Action != "run" {
		writeError(w, http.StatusBadRequest, errors.New("shortcut action must run or confirm"))
		return
	}
	if shortcut.DefaultAction == "fill" {
		writeError(w, http.StatusBadRequest, errors.New("this shortcut only fills the composer"))
		return
	}
	if shortcut.DefaultAction == "confirm" && input.Action != "confirm" {
		writeError(w, http.StatusBadRequest, errors.New("shortcut requires confirmation"))
		return
	}
	if shortcut.DefaultAction == "run" && input.Action != "run" {
		writeError(w, http.StatusBadRequest, errors.New("shortcut is configured for immediate run"))
		return
	}
	content, err := renderShortcut(shortcut, conversation, project, input.Variables)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// 斜杠命令由 CLI 自己解释，而 Codex 的 `codex exec` 不解析斜杠命令（斜杠只存在于
	// 它的 TUI 层）：把 `/compact` 当普通提示词发过去，模型会去读一个叫 compact 的文件。
	// 界面按会话 agent 置灰入口，这里再兜一层，保证任何调用方都拿不到这种运行（docs/37 §3.6）。
	if conversation.AgentID == "codex" && slashCommandName(content) != "" {
		writeError(w, http.StatusBadRequest, errors.New("Codex 不支持斜杠命令：请改用自定义 shell 命令，或新建 Claude 会话"))
		return
	}
	shortcutRun := &ShortcutRun{ID: uuid.NewString(), ShortcutID: shortcut.ID, ConversationID: conversationID, RenderedContent: content, Action: input.Action, Status: "accepted", CreatedAt: time.Now().UTC()}
	m, runID, execution, status, err := s.startMessage(r.Context(), conversationID, content, "", &runStartRecord{Shortcut: shortcutRun})
	if err != nil {
		writeError(w, status, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"message": m, "runId": runID, "shortcutRun": execution.Shortcut})
}

type messageAdmission struct {
	agentID           string
	runnerID          string
	profileRevisionID string
}

func ensureSharedConversationWorkspaceTx(ctx context.Context, tx *sql.Tx, conversationID, projectID string, createdAt time.Time) error {
	workspaceID := "project-shared:" + conversationID
	result, err := tx.ExecContext(ctx, `insert or ignore into conversation_workspaces (id,conversation_id,generation,mode,path,branch,base_revision,state,created_at)
		select ?,?,1,'project_shared',path,git_branch,'','ready',? from projects where id=?`, workspaceID, conversationID, createdAt, projectID)
	if err != nil {
		return err
	}
	if inserted, _ := result.RowsAffected(); inserted == 0 {
		var exists bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from projects where id=?)`, projectID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return errors.New("project not found")
		}
	}
	_, err = tx.ExecContext(ctx, `update conversations set active_workspace_id=? where id=? and active_workspace_id=''`, workspaceID, conversationID)
	return err
}

// ensureConversationWorkspaceTx gives a new conversation a reference to the
// selected workspace directory while retaining the existing conversation-
// scoped workspace row shape. Physical cleanup is reference-aware.
func ensureConversationWorkspaceTx(ctx context.Context, tx *sql.Tx, conversationID, projectID string, createdAt time.Time, sourceWorkspaceID string) error {
	if sourceWorkspaceID == "" {
		return ensureSharedConversationWorkspaceTx(ctx, tx, conversationID, projectID, createdAt)
	}
	var source ConversationWorkspace
	var sourceProjectID string
	err := tx.QueryRowContext(ctx, `select c.project_id,w.id,w.conversation_id,w.generation,w.mode,w.path,w.branch,w.base_revision,w.state,w.created_at,w.archived_at
		from conversation_workspaces w join conversations c on c.id=w.conversation_id
		where w.id=? and c.project_id=?`, sourceWorkspaceID, projectID).Scan(
		&sourceProjectID, &source.ID, &source.ConversationID, &source.Generation, &source.Mode, &source.Path, &source.Branch, &source.BaseRevision, &source.State, &source.CreatedAt, &source.ArchivedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("selected conversation workspace was not found for this project")
	}
	if err != nil {
		return err
	}
	if sourceProjectID != projectID || source.State != "ready" || strings.TrimSpace(source.Path) == "" {
		return errors.New("selected conversation workspace is not ready")
	}
	var generation int
	if err := tx.QueryRowContext(ctx, `select coalesce(max(generation),0)+1 from conversation_workspaces where conversation_id=?`, conversationID).Scan(&generation); err != nil {
		return err
	}
	workspaceID := uuid.NewString()
	if _, err := tx.ExecContext(ctx, `insert into conversation_workspaces (id,conversation_id,generation,mode,path,branch,base_revision,state,created_at) values (?,?,?,?,?,?,?,?,?)`, workspaceID, conversationID, generation, source.Mode, source.Path, source.Branch, source.BaseRevision, "ready", createdAt); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `update conversations set active_workspace_id=? where id=?`, workspaceID, conversationID)
	return err
}

func workspaceSnapshotForConversationTx(ctx context.Context, tx *sql.Tx, conversationID, fallbackPath string) (runWorkspaceSnapshot, error) {
	snapshot := runWorkspaceSnapshot{Path: fallbackPath}
	err := tx.QueryRowContext(ctx, `select w.id,w.path,w.branch,w.base_revision
		from conversations c join conversation_workspaces w on w.id=c.active_workspace_id
		where c.id=?`, conversationID).Scan(&snapshot.ID, &snapshot.Path, &snapshot.Branch, &snapshot.BaseRevision)
	if errors.Is(err, sql.ErrNoRows) {
		// This fallback is only for databases created before the workspace
		// migration completed. New runs still record the directory they used.
		return snapshot, nil
	}
	if err != nil {
		return runWorkspaceSnapshot{}, err
	}
	if strings.TrimSpace(snapshot.Path) == "" {
		return runWorkspaceSnapshot{}, errors.New("conversation workspace path is empty")
	}
	return snapshot, nil
}

func (s *Server) messageAdmission(ctx context.Context, conversationID string) (messageAdmission, error) {
	var admission messageAdmission
	err := s.db.QueryRowContext(ctx, `select c.agent_id,coalesce(nullif(p.runner_id,''),p.runner),c.agent_profile_revision_id from conversations c join projects p on p.id=c.project_id where c.id=?`, conversationID).Scan(&admission.agentID, &admission.runnerID, &admission.profileRevisionID)
	return admission, err
}

type messageLookupQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func messageForClientRequest(ctx context.Context, query messageLookupQuerier, conversationID, clientRequestID string) (Message, bool, error) {
	var message Message
	var rawAttachments string
	err := query.QueryRowContext(ctx, `select id,conversation_id,run_id,role,content,parent_tool_use_id,created_at,attachments from messages where conversation_id=? and client_request_id=?`, conversationID, clientRequestID).Scan(&message.ID, &message.ConversationID, &message.RunID, &message.Role, &message.Content, &message.ParentToolUseID, &message.CreatedAt, &rawAttachments)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, err
	}
	message.Attachments = decodeAttachments(rawAttachments)
	message.ClientRequestID = clientRequestID
	return message, true, nil
}

func (s *Server) startMessage(ctx context.Context, conversationID, content, clientRequestID string, record *runStartRecord, attached ...[]MessageAttachment) (Message, string, *runStartRecord, int, error) {
	if err := rejectSupervisionConversationMessage(ctx, s.db, conversationID); err != nil {
		return Message{}, "", nil, http.StatusConflict, err
	}
	var attachments []MessageAttachment
	if len(attached) > 0 {
		attachments = attached[0]
	}
	content = strings.TrimSpace(content)
	clientRequestID = strings.TrimSpace(clientRequestID)
	if content == "" && len(attachments) == 0 {
		return Message{}, "", nil, http.StatusBadRequest, errors.New("message is required")
	}
	if s.isOrchestrationConversation(ctx, conversationID) && (record == nil || record.ExecutionSource != taskSourceOrchestration) {
		return Message{}, "", nil, http.StatusConflict, errors.New("automatic orchestration conversations are read-only")
	}
	if s.isScheduledConversation(ctx, conversationID) && (record == nil || record.Scheduled == nil) {
		return Message{}, "", nil, http.StatusConflict, errors.New("scheduled task conversations are read-only")
	}

	releaseConversationAdmission, err := s.lockConversationMessageAdmission(ctx, conversationID)
	if err != nil {
		return Message{}, "", nil, http.StatusRequestTimeout, err
	}
	defer releaseConversationAdmission()

	// Fast-path admission checks before hitting the database.
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()
	if closing {
		return Message{}, "", nil, http.StatusServiceUnavailable, errors.New("control service is shutting down")
	}
	admission, err := s.messageAdmission(ctx, conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, "", nil, http.StatusNotFound, errors.New("conversation not found")
	}
	if err != nil {
		return Message{}, "", nil, http.StatusInternalServerError, err
	}
	// Profile admission survives the readiness phase. Acquire it before the
	// lifecycle lock because that lock is released and reacquired around probing.
	var profileGate *sync.RWMutex
	if admission.profileRevisionID != "" {
		profileGate = s.profileAdmissions.gate(admission.profileRevisionID)
		profileGate.RLock()
		defer profileGate.RUnlock()
	}
	// No database transaction is held while waiting for these locks.
	s.projectLifecycleMu.Lock()
	lifecycleLocked := true
	defer func() {
		if lifecycleLocked {
			s.projectLifecycleMu.Unlock()
		}
	}()
	if err := rejectSupervisionConversationMessage(ctx, s.db, conversationID); err != nil {
		return Message{}, "", nil, http.StatusConflict, err
	}
	if clientRequestID != "" {
		existing, found, err := messageForClientRequest(ctx, s.db, conversationID, clientRequestID)
		if err != nil {
			return Message{}, "", nil, http.StatusInternalServerError, err
		}
		if found {
			if existing.Content != content || !sameAttachmentPaths(existing.Attachments, attachments) {
				return Message{}, "", nil, http.StatusConflict, errors.New("client request ID was already used for different content")
			}
			return existing, existing.RunID, record, http.StatusAccepted, nil
		}
	}
	// 本机会话适配器不应为远端旧会话先申请工作区保护或发起 RPC。
	// 放在幂等重放之后，保留已经接受过的请求回执。
	if !isLocalRunnerID(admission.runnerID) {
		var reason string
		switch admission.agentID {
		case "codebuddy":
			reason = codebuddyLocalOnlyMessage
		case "qoder":
			reason = qoderLocalOnlyMessage
		case "cursor":
			reason = cursorLocalOnlyMessage
		}
		if reason != "" {
			return Message{}, "", nil, http.StatusServiceUnavailable, errors.New(reason)
		}
	}
	// 只有"被停止兜底强制收尾、且进程可能还活着"的 run 才禁止新回合；
	// 正常收尾后 runContexts 会晚几毫秒才删，不能因此拒绝一次正常发送（既有测试
	// TestProfileModelStillReachesRunner 就命中过这个假阳性）。
	s.mu.Lock()
	waitingForForcedStop := false
	stoppingSession := s.sessions[conversationID] != nil && s.sessions[conversationID].stopping
	for runID, runConversationID := range s.forcedStopRuns {
		if runConversationID != conversationID {
			continue
		}
		if _, active := s.runContexts[runID]; active || stoppingSession {
			waitingForForcedStop = true
		} else {
			delete(s.forcedStopRuns, runID)
		}
	}
	s.mu.Unlock()
	// 注意：这里**不**按 session.stopping 拒绝。正常停止仍然必须走 streamMu 的
	// 串行化（并发准入测试钉着这个契约），而且流式准入自己会回"会话正在停止"。
	// 只有兜底强收（进程可能还活着）才需要在这里拦住新回合。
	if waitingForForcedStop {
		return Message{}, "", nil, http.StatusConflict, errors.New("上一轮运行还没有完全退出，请稍后重试")
	}
	releaseRunnerAdmission, admitted := s.reserveRunnerMessageAdmission(runnerAgentKey{runnerID: admission.runnerID, agentID: admission.agentID})
	if !admitted {
		return Message{}, "", nil, http.StatusConflict, errors.New("this AI CLI is being updated on this runner")
	}
	defer releaseRunnerAdmission()
	runID := uuid.NewString()
	m := Message{ID: uuid.NewString(), ConversationID: conversationID, RunID: runID, Role: "user", Content: content, Attachments: attachments, ClientRequestID: clientRequestID, CreatedAt: time.Now().UTC()}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, "", nil, http.StatusInternalServerError, err
	}
	defer tx.Rollback()
	if clientRequestID != "" {
		existing, found, err := messageForClientRequest(ctx, tx, conversationID, clientRequestID)
		if err != nil {
			return Message{}, "", nil, http.StatusInternalServerError, err
		}
		if found {
			if existing.Content != content || !sameAttachmentPaths(existing.Attachments, attachments) {
				return Message{}, "", nil, http.StatusConflict, errors.New("client request ID was already used for different content")
			}
			return existing, existing.RunID, record, http.StatusAccepted, nil
		}
	}
	var conversation Conversation
	var projectPath string
	var projectRunner, activeWorkspaceID, rewindBoundary string
	err = tx.QueryRowContext(ctx, `select c.id,c.project_id,c.claude_session_id,c.agent_id,c.agent_session_id,c.agent_runtime_id,c.agent_profile_revision_id,c.project_agent_route_revision_id,c.execution_policy,c.status,c.permission_mode,c.model_override,c.title,c.last_activity_at,c.claude_initialized,c.agent_initialized,c.is_current,c.created_at,c.pending_context_rebuild,p.path,coalesce(nullif(p.runner_id,''),p.runner),c.active_workspace_id,coalesce(cast(c.checkpoint_rewound_at as text),'') from conversations c join projects p on p.id=c.project_id where c.id=$1`, conversationID).Scan(&conversation.ID, &conversation.ProjectID, &conversation.ClaudeSessionID, &conversation.AgentID, &conversation.AgentSessionID, &conversation.AgentRuntimeID, &conversation.AgentProfileRevisionID, &conversation.ProjectAgentRouteRevisionID, &conversation.ExecutionPolicy, &conversation.Status, &conversation.PermissionMode, &conversation.ModelOverride, &conversation.Title, &conversation.LastActivityAt, &conversation.ClaudeInitialized, &conversation.AgentInitialized, &conversation.IsCurrent, &conversation.CreatedAt, &conversation.PendingContextRebuild, &projectPath, &projectRunner, &activeWorkspaceID, &rewindBoundary)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, "", nil, http.StatusNotFound, errors.New("conversation not found")
	}
	if err != nil {
		return Message{}, "", nil, http.StatusInternalServerError, err
	}
	// 会话回退之后原生会话是全新的：第一轮要把保留下来的对话历史重新喂回去。否则模型
	// 不但不记得被回退掉的回合（这是对的），连保留的那部分也不记得（这就错了）—— 而工作区
	// 已经按那一刻恢复，模型只能靠这段历史理解自己从哪来。
	//
	// 只加在**发出去的提示词**上，不写进用户那条消息：界面里看到的仍然只是用户打的那句话。
	prompt := content
	if conversation.PendingContextRebuild {
		preamble, preambleErr := s.contextRebuildPreamble(ctx, tx, conversationID)
		if preambleErr != nil {
			return Message{}, "", nil, http.StatusInternalServerError, preambleErr
		}
		if preamble != "" {
			prompt = preamble + "\n\n" + content
		}
	}
	if conversation.Status == "archived" {
		return Message{}, "", nil, http.StatusConflict, errors.New("conversation was cleared; start a new conversation from its history")
	}
	// Context handoffs deliberately run under a read-only sandbox. They still
	// use the durable conversation run pipeline, but never inherit a user's
	// workspace-write or full-control policy merely to summarize prior work.
	configuredPolicy := conversation.ExecutionPolicy
	if record != nil && record.Handoff != nil {
		if conversation.AgentID != "codex" {
			return Message{}, "", nil, http.StatusConflict, errors.New("context handoff is only supported for Codex conversations")
		}
		conversation.ExecutionPolicy = "read_only"
		conversation.Handoff = true
	}
	// Once a handoff has captured its source, accepting another ordinary turn
	// would let that turn finish between summary generation and archival, where
	// it would be absent from the new session's working context. The two
	// internal handoff runs are the only allowed turns until it reaches a
	// terminal state.
	if record == nil || record.Handoff == nil {
		var handingOff bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from conversation_handoffs where source_conversation_id=? and status in ('summarizing','initializing'))`, conversationID).Scan(&handingOff); err != nil {
			return Message{}, "", nil, http.StatusInternalServerError, err
		}
		if handingOff {
			return Message{}, "", nil, http.StatusConflict, errors.New("context handoff is in progress")
		}
	}
	if conversation.AgentProfileRevisionID == "" && conversation.ProjectAgentRouteRevisionID != "" {
		var routeMode string
		if err := tx.QueryRowContext(ctx, `select mode from project_agent_route_revisions where id=?`, conversation.ProjectAgentRouteRevisionID).Scan(&routeMode); err != nil {
			return Message{}, "", nil, http.StatusConflict, err
		}
		if routeMode == "pool" {
			selectedRevisionID, selectErr := s.selectPoolProfileRevisionTx(ctx, tx, conversation.ProjectAgentRouteRevisionID, projectRunner, conversation.AgentID)
			if selectErr != nil {
				return Message{}, "", nil, http.StatusTooManyRequests, selectErr
			}
			conversation.AgentProfileRevisionID = selectedRevisionID
			if _, err := tx.ExecContext(ctx, `update conversations set agent_profile_revision_id=? where id=? and agent_profile_revision_id=''`, selectedRevisionID, conversation.ID); err != nil {
				return Message{}, "", nil, http.StatusInternalServerError, err
			}
		}
	}
	profile, err := s.runtimeProfileTx(ctx, tx, conversation.AgentProfileRevisionID, projectRunner, conversation.AgentID)
	if err != nil {
		return Message{}, "", nil, http.StatusConflict, err
	}
	workspace, err := workspaceSnapshotForConversationTx(ctx, tx, conversation.ID, projectPath)
	if err != nil {
		return Message{}, "", nil, http.StatusConflict, err
	}
	if record != nil && record.WorktreePath != "" {
		// Automatic orchestration owns an independent task worktree outside the
		// conversation-workspace model. Preserve its actual path in the Run
		// snapshot until orchestration adopts versioned workspaces as well.
		workspace = runWorkspaceSnapshot{Path: record.WorktreePath}
	}
	projectRoot := projectPath
	projectPath = workspace.Path
	// Admit the conversation workspace before releasing the lifecycle lock. It
	// serializes concurrent turns for the same workspace while readiness probes
	// run without holding SQLite or the global lock.
	workspaceOwner := "conversation:" + conversation.ID
	workspaceKey := workspaceLeaseKey(Project{ID: conversation.ProjectID, Path: projectRoot}, ConversationWorkspace{ID: workspace.ID, Path: workspace.Path})
	s.rememberWorkspaceScope(workspaceKey, workspace.Path, projectRunner)
	releaseWorkspace, acquired := s.acquireWorkspaceMode(workspaceKey, workspaceOwner, false)
	if !acquired {
		return Message{}, "", nil, http.StatusConflict, s.workspaceOccupiedError(workspaceKey)
	}
	workspaceAdmitted := false
	defer func() {
		if !workspaceAdmitted {
			_ = tx.Rollback() // A later admission transaction may still be open.
			releaseWorkspace()
		}
	}()
	// All profile data needed by readiness checks is now in memory. Commit the
	// read/selection phase before probing SSH/WSL/CLI readiness.
	if err = tx.Commit(); err != nil {
		return Message{}, "", nil, http.StatusInternalServerError, err
	}
	s.projectLifecycleMu.Unlock()
	lifecycleLocked = false
	// The in-memory reservation above protects local lifecycle changes. Shared
	// target registration can perform RPC only after committing and unlocking.
	s.workspaceAdmissionMu.Lock()
	sharedScope := s.workspaceScopeLocked(workspaceKey)
	s.workspaceAdmissionMu.Unlock()
	releaseShared, sharedErr := s.beginSharedWorkspaceOperation(sharedScope, &workspaceGuardRecord{})
	if sharedErr != nil {
		return Message{}, "", nil, http.StatusConflict, sharedErr
	}
	releaseMemory := releaseWorkspace
	releaseWorkspace = func() { releaseShared(); releaseMemory() }
	// Validate only after idempotent replay and workspace admission. Metadata is
	// authoritative from the same root that the eventual CLI will execute in.
	attachments, err = s.validateMessageAttachments(ctx, resolvedConversationWorkspace{
		Project:        Project{ID: conversation.ProjectID, Runner: projectRunner, Path: projectRoot},
		Workspace:      ConversationWorkspace{ID: workspace.ID, Path: workspace.Path},
		ConversationID: conversation.ID,
	}, attachments)
	if err != nil {
		return Message{}, "", nil, http.StatusBadRequest, err
	}
	m.Attachments = attachments
	if refs := attachmentReferences(attachments); refs != "" {
		prompt += "\n\n" + refs
	}

	// Select the runner for this specific project by its target environment
	// (docs/20 §3.3). SSH projects resolve through the registry; local Windows/WSL
	// projects route to the runner for their resolved target environment so a
	// Windows project drives the Windows-side CLI and never silently falls back to
	// the WSL-side one.
	target := s.resolveAgentTargetEnv(projectRunner, projectPath)
	isSSH := strings.HasPrefix(projectRunner, "ssh-")
	runnerObj := s.runner // default to the server-level runner (tests may replace it)
	switch {
	case conversation.AgentID == "codebuddy":
		// CodeBuddy 走本机独立 runner（StreamingAgentRunner，多回合流式会话）。
		// 它的会话面只在本机：与 Qoder 同一条边界，不能拿本机 codebuddy 去跑
		// 远端路径（否则会在错误的环境里读/写文件）。
		if !isLocalRunnerID(projectRunner) {
			return Message{}, "", nil, http.StatusServiceUnavailable, errors.New(codebuddyLocalOnlyMessage)
		}
		runnerObj = s.codebuddyRunner
	case conversation.AgentID == "qoder":
		// Qoder 同样走本机独立 runner。它的会话面就在控制服务这台机器上（路径解析器
		// 查的是本机 PATH），因此 WSL / SSH 项目必须先如实拒绝 —— 不能拿本机的 qoder
		// 去跑一个远端路径，那会把"跑错机器"显示成"任务失败"。
		if !isLocalRunnerID(projectRunner) {
			return Message{}, "", nil, http.StatusServiceUnavailable, errors.New(qoderLocalOnlyMessage)
		}
		runnerObj = s.qoderRunner
	case conversation.AgentID == "cursor":
		// Cursor 的会话面只在本机（路径解析器查的是控制服务的 PATH）。远端项目在
		// 建会话时就被拦了；这里再守一次，防止旧会话或直接调用绕过那道检查。
		if !isLocalRunnerID(projectRunner) {
			return Message{}, "", nil, http.StatusServiceUnavailable, errors.New(cursorLocalOnlyMessage)
		}
		runnerObj = s.cursorRunner
	case conversation.AgentID == "opencode" && isSSH:
		r, ok := s.runnerRegistry.get(projectRunner)
		if !ok {
			return Message{}, "", nil, http.StatusServiceUnavailable, errors.New("SSH 连接不可用，请重新连接后再试")
		}
		openCodeR, ok := r.(OpenCodeCapableRunner)
		if !ok || !openCodeR.OpenCodeReady(ctx) {
			return Message{}, "", nil, http.StatusServiceUnavailable, errors.New("远程服务器上 OpenCode 不可用或未登录")
		}
		runnerObj = r
	case conversation.AgentID == "opencode":
		if target == agentTargetEnvWindows && runtime.GOOS != "windows" {
			return Message{}, "", nil, http.StatusServiceUnavailable, errors.New(opencodeWindowsBridgeMessage)
		}
		if !s.opencodeReadyForTarget(ctx, target) {
			return Message{}, "", nil, http.StatusServiceUnavailable, agentTargetEnvUnavailable(target, "OpenCode")
		}
		runnerObj = s.opencodeRunnerFor(target)
	case conversation.AgentID == "codex" && isSSH:
		r, ok := s.runnerRegistry.get(projectRunner)
		if !ok {
			return Message{}, "", nil, http.StatusServiceUnavailable, fmt.Errorf("SSH 连接不可用，请重新连接后再试")
		}
		codexR, ok := r.(CodexCapableRunner)
		if !ok || !codexR.CodexReady(ctx) {
			return Message{}, "", nil, http.StatusServiceUnavailable, errors.New("远程服务器上 Codex CLI 不可用或未登录")
		}
		runnerObj = r
	case conversation.AgentID == "codex":
		if target == agentTargetEnvWindows && runtime.GOOS != "windows" {
			// 跨端 Codex（WSL 服务端→Windows 侧）：经 Windows Agent Runner 驱动。
			if !s.codexReadyForTarget(ctx, target) {
				return Message{}, "", nil, http.StatusServiceUnavailable, agentTargetEnvUnavailable(target, "Codex")
			}
			runnerObj = s.codexRunnerFor(target)
		} else if target == agentTargetEnvWSL && runtime.GOOS == "windows" {
			// Windows 服务端 + wsl-local：Codex 在 WSL 侧，经 wslAgentRunner 驱动，不在本机 Windows 跑。
			if !s.codexReadyForTarget(ctx, target) {
				return Message{}, "", nil, http.StatusServiceUnavailable, agentTargetEnvUnavailable(target, "Codex")
			}
			runnerObj = s.codexRunnerFor(target)
		} else {
			if !s.codexUsableForProfile(ctx, profile) {
				return Message{}, "", nil, http.StatusServiceUnavailable, agentTargetEnvUnavailable(target, "Codex")
			}
			runnerObj = s.codexRunner
		}
	case conversation.AgentID != "codex" && isSSH:
		r, ok := s.runnerRegistry.get(projectRunner)
		if !ok {
			return Message{}, "", nil, http.StatusServiceUnavailable, fmt.Errorf("SSH 连接不可用，请重新连接后再试")
		}
		runnerObj = r
	default:
		runnerObj = s.agentClaudeRunnerFor(target)
	}
	if runnerObj == nil {
		return Message{}, "", nil, http.StatusServiceUnavailable, agentTargetEnvUnavailable(target, conversation.AgentID)
	}
	if conversation.AgentID == "claude-code" && !runnerObj.Ready(ctx) {
		return Message{}, "", nil, http.StatusServiceUnavailable, agentTargetEnvUnavailable(target, "Claude Code")
	}
	if conversation.AgentID == "codebuddy" && !runnerObj.Ready(ctx) {
		return Message{}, "", nil, http.StatusServiceUnavailable, agentTargetEnvUnavailable(target, "CodeBuddy")
	}
	if conversation.AgentID == "qoder" && !runnerObj.Ready(ctx) {
		return Message{}, "", nil, http.StatusServiceUnavailable, agentTargetEnvUnavailable(target, "Qoder CLI")
	}
	if conversation.AgentID == "cursor" && !runnerObj.Ready(ctx) {
		return Message{}, "", nil, http.StatusServiceUnavailable, agentTargetEnvUnavailable(target, "Cursor CLI")
	}
	streamingRunner, streaming := runnerObj.(StreamingAgentRunner)
	// Codex/OpenCode/Cursor run one-shot turns (non-streaming) even on SSH runners,
	// which otherwise implement StreamingAgentRunner for Claude Code.
	if conversation.AgentID == "codex" || conversation.AgentID == "opencode" || conversation.AgentID == "cursor" {
		streaming = false
		streamingRunner = nil
	}
	queuedNonStreaming := false
	// Lifecycle handlers take lifecycle -> stream. If a send or stop already
	// owns stream, wait for it without holding lifecycle or a DB transaction.
	s.projectLifecycleMu.Lock()
	for streaming && !s.streamMu.TryLock() {
		s.projectLifecycleMu.Unlock()
		s.streamMu.Lock()
		s.streamMu.Unlock()
		if err := ctx.Err(); err != nil {
			return Message{}, "", nil, http.StatusRequestTimeout, err
		}
		s.projectLifecycleMu.Lock()
	}
	lifecycleLocked = true
	if streaming {
		defer s.streamMu.Unlock()
		sessionConfig := newConversationSessionConfig(projectRunner, conversation, profile, projectPath)
		if err := s.sessionManager.ensureConfiguration(conversationID, sessionConfig); err != nil {
			return Message{}, "", nil, http.StatusConflict, err
		}
		if err := s.sessionManager.ensureCapacity(conversationID, projectRunner); err != nil {
			return Message{}, "", nil, http.StatusConflict, err
		}
	}
	admissionTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, "", nil, http.StatusInternalServerError, err
	}
	tx = admissionTx
	defer tx.Rollback()
	// The conversation was unlocked during readiness and attachment checks.
	// Refuse to publish a turn prepared for an archived or reconfigured view.
	var currentStatus string
	var sameSettings, handingOff bool
	err = tx.QueryRowContext(ctx, `select c.status,
		c.execution_policy=? and c.permission_mode=? and c.model_override=? and c.active_workspace_id=?
		and coalesce(cast(c.checkpoint_rewound_at as text),'')=? and p.path=? and coalesce(nullif(p.runner_id,''),p.runner)=?,
		exists(select 1 from conversation_handoffs h where h.source_conversation_id=c.id and h.status in ('summarizing','initializing'))
		from conversations c join projects p on p.id=c.project_id where c.id=?`,
		configuredPolicy, conversation.PermissionMode, conversation.ModelOverride, activeWorkspaceID, rewindBoundary, projectRoot, projectRunner, conversationID).
		Scan(&currentStatus, &sameSettings, &handingOff)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, "", nil, http.StatusNotFound, errors.New("conversation not found")
	}
	if err != nil {
		return Message{}, "", nil, http.StatusInternalServerError, err
	}
	if currentStatus == "archived" {
		return Message{}, "", nil, http.StatusConflict, errors.New("conversation was cleared; start a new conversation from its history")
	}
	if !sameSettings {
		return Message{}, "", nil, http.StatusConflict, errors.New("会话设置已变化，请刷新后重试")
	}
	if handingOff && (record == nil || record.Handoff == nil) {
		return Message{}, "", nil, http.StatusConflict, errors.New("context handoff is in progress")
	}
	if !streaming {
		queuedNonStreaming = currentStatus != "idle" || s.finalizingRunIDForConversation(conversationID) != ""
	}
	if record != nil && record.Task != nil {
		if err := s.validateTaskDispatchTx(ctx, tx, *record.Task, conversation, record.ExecutionSource == taskSourceOrchestration); err != nil {
			return Message{}, "", nil, http.StatusConflict, err
		}
		if err := admitTaskExecutionTx(ctx, tx, record.Task, record.ExecutionSource, m.CreatedAt); err != nil {
			return Message{}, "", nil, http.StatusConflict, err
		}
	}
	if (conversation.Title == "" || conversation.Title == "新会话") && (record == nil || record.Handoff == nil) {
		conversation.Title = conversationTitle(content)
	}
	result, updateErr := tx.ExecContext(ctx, `update conversations set status='running',title=?,last_activity_at=? where id=? and (status='idle' or ?=1)`, conversation.Title, m.CreatedAt, conversationID, boolToInt(streaming || queuedNonStreaming))
	err = updateErr
	if err == nil {
		var changed int64
		changed, err = result.RowsAffected()
		if err == nil && changed != 1 {
			return Message{}, "", nil, http.StatusConflict, errors.New("conversation already has a running agent turn")
		}
	}
	if err == nil {
		var result sql.Result
		result, err = tx.ExecContext(ctx, `insert into messages (id,conversation_id,run_id,role,content,client_request_id,parent_tool_use_id,created_at,attachments) values ($1,$2,$3,$4,$5,$6,$7,$8,$9) on conflict do nothing`, m.ID, m.ConversationID, m.RunID, m.Role, m.Content, clientRequestID, m.ParentToolUseID, m.CreatedAt, attachmentJSON(attachments))
		if err == nil && clientRequestID != "" {
			var changed int64
			changed, err = result.RowsAffected()
			if err == nil && changed == 0 {
				existing, found, lookupErr := messageForClientRequest(ctx, tx, conversationID, clientRequestID)
				if lookupErr != nil {
					err = lookupErr
				} else if !found {
					err = errors.New("message idempotency conflict without an existing message")
				} else if existing.Content != content || !sameAttachmentPaths(existing.Attachments, attachments) {
					return Message{}, "", nil, http.StatusConflict, errors.New("client request ID was already used for different content")
				} else {
					return existing, existing.RunID, record, http.StatusAccepted, nil
				}
			}
		}
	}
	if err == nil {
		status := "running"
		if streaming || queuedNonStreaming {
			status = "queued"
		}
		_, err = tx.ExecContext(ctx, `insert into runs (id,conversation_id,agent_id,agent_runtime_id,agent_profile_revision_id,project_agent_route_revision_id,execution_policy,workspace_id,workspace_path,workspace_branch,workspace_base_revision,agent_run_id,status,created_at) values ($1,$2,$3,$4,$5,(select project_agent_route_revision_id from conversations where id=$2),$6,$7,$8,$9,$10,$11,$12,$13)`, runID, conversationID, conversation.AgentID, projectRunner, conversation.AgentProfileRevisionID, conversation.executionPolicy(), workspace.ID, workspace.Path, workspace.Branch, workspace.BaseRevision, "", status, m.CreatedAt)
	}
	if err == nil && !queuedNonStreaming {
		err = s.reserveProfileQuotaTx(ctx, tx, runID, conversation.AgentProfileRevisionID)
	}
	if err == nil && record != nil && record.Shortcut != nil {
		record.Shortcut.RunID = runID
		_, err = tx.ExecContext(ctx, `insert into shortcut_runs (id,shortcut_id,conversation_id,run_id,rendered_content,action,status,created_at) values (?,?,?,?,?,?,?,?)`, record.Shortcut.ID, record.Shortcut.ShortcutID, record.Shortcut.ConversationID, record.Shortcut.RunID, record.Shortcut.RenderedContent, record.Shortcut.Action, record.Shortcut.Status, record.Shortcut.CreatedAt)
	}
	if err == nil && record != nil && record.Task != nil {
		if streaming || queuedNonStreaming {
			record.Task.Status = "queued"
		} else {
			record.Task.Status = "running"
			record.Task.StartedAt = &m.CreatedAt
		}
		record.Task.RunID = runID
		var sequence int
		err = tx.QueryRowContext(ctx, `select coalesce(max(sequence),0)+1 from task_runs where task_id=?`, record.Task.TaskID).Scan(&sequence)
		if err == nil {
			record.Task.Sequence = sequence
			_, err = tx.ExecContext(ctx, `insert into task_runs (id,task_id,conversation_id,run_id,sequence,status,prompt_snapshot,acceptance_snapshot,failure_reason,created_at,started_at,execution_source,execution_owner_id) values (?,?,?,?,?,?,?,?,?,?,?,?,?)`, record.Task.ID, record.Task.TaskID, record.Task.ConversationID, record.Task.RunID, record.Task.Sequence, record.Task.Status, record.Task.PromptSnapshot, record.Task.AcceptanceSnapshot, record.Task.FailureReason, record.Task.CreatedAt, record.Task.StartedAt, record.Task.ExecutionSource, record.Task.ExecutionOwnerID)
		}
		if err == nil && record.Task.ExecutionIntentID != "" {
			var result sql.Result
			result, err = tx.ExecContext(ctx, `update task_execution_intents set run_id=?,status='started',updated_at=? where id=? and run_id=''`, runID, m.CreatedAt, record.Task.ExecutionIntentID)
			if err == nil {
				var changed int64
				changed, err = result.RowsAffected()
				if err == nil && changed != 1 {
					err = errors.New("task execution intent was already linked to a run")
				}
			}
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `update tasks set status=?,last_task_run_id=?,updated_at=? where id=? and status in ('todo','action_required','awaiting_review')`, taskRunning, record.Task.ID, m.CreatedAt, record.Task.TaskID)
		}
		if err == nil {
			err = s.recordTaskEventTx(ctx, tx, record.Task.TaskID, record.Task.ID, "task.dispatched", map[string]string{"runId": runID, "status": record.Task.Status, "executionSource": string(record.Task.ExecutionSource), "executionOwnerId": record.Task.ExecutionOwnerID}, m.CreatedAt)
		}
	}
	if err == nil && record != nil && record.Scheduled != nil {
		status := scheduledRunRunning
		if streaming || queuedNonStreaming {
			status = scheduledRunQueued
		} else {
			record.Scheduled.StartedAt = &m.CreatedAt
		}
		record.Scheduled.Status = status
		record.Scheduled.RunID = runID
		result, updateErr := tx.ExecContext(ctx, `update scheduled_task_runs set run_id=?,status=?,started_at=?,failure_reason='' where id=? and status=? and conversation_id=? and run_id=''`, runID, status, record.Scheduled.StartedAt, record.Scheduled.ID, scheduledRunQueued, conversation.ID)
		if updateErr != nil {
			err = updateErr
		} else {
			var changed int64
			changed, err = result.RowsAffected()
			if err == nil && changed != 1 {
				err = errors.New("scheduled task run changed before dispatch")
			}
		}
	}
	if err != nil {
		var quotaErr *quotaAdmissionError
		if errors.As(err, &quotaErr) {
			return Message{}, "", nil, http.StatusTooManyRequests, fmt.Errorf("credential quota is cooling down; retry after %s", quotaErr.retryAfter.Round(time.Second))
		}
		return Message{}, "", nil, http.StatusInternalServerError, err
	}
	if err = tx.Commit(); err != nil {
		return Message{}, "", nil, http.StatusInternalServerError, err
	}
	// Mirror the persisted user message to the remote Agent relay so a mobile
	// client can observe the new turn before the assistant finishes.
	s.broadcastConversationEvent(Event{
		ID:             uuid.NewString(),
		ConversationID: conversation.ID,
		RunID:          runID,
		Type:           "user.message",
		Payload:        mustJSON(m),
		CreatedAt:      m.CreatedAt,
	})
	// runs 行与 conversations.status 都已提交，运行从这里开始算：立刻让总览页/项目页
	// 从"已就绪"切到"正在执行"。少了这条广播，卡片只能等 30 秒兜底轮询，短任务甚至
	// 整个生命周期都不会被显示成"正在执行"。
	s.broadcastStateEvent(stEvProjects, conversation.ProjectID)
	s.registerRunWorkspace(runID, releaseWorkspace)
	workspaceAdmitted = true
	if !queuedNonStreaming {
		s.startQuotaLeaseHeartbeat(runID)
	}
	if streaming {
		// A streaming runner can still be establishing its persistent process
		// after the Run row has been committed. Register a per-run cancellation
		// immediately so /runs/{id}/stop can cancel that setup window as well.
		runCtx, cancel := context.WithCancel(s.runtimeCtx)
		s.mu.Lock()
		s.cancels[runID] = cancel
		s.runContexts[runID] = conversation.ID
		s.registerProfileRunCancelLocked(conversation.AgentProfileRevisionID, runID, cancel)
		s.streamingSetups[runID] = &streamingSetup{}
		s.mu.Unlock()
		// The durable run, workspace lease and cancellation are registered.
		// Native setup may block on another host, so release project lifecycle
		// operations before starting it. streamMu still orders streaming sends and stops.
		s.projectLifecycleMu.Unlock()
		lifecycleLocked = false

		// 先让界面知道"这一轮正在拉起 CLI"，但**只在真的要新起进程时**：常驻会话
		// 还在的话这一轮是直接写 stdin，几毫秒就开始，闪一条"正在恢复会话上下文"
		// 反而成了噪音。大会话的 --resume 要几十秒才吐出第一条事件（实测 7.6 MB /
		// 3745 行 = 30~60 秒），那段空白才是需要解释的。
		if !s.hasLiveSession(conversation.ID) {
			s.announceSessionStarting(runID, conversation.ID, conversation.initialized())
		}
		s.submitStreamingRunWithProfile(runCtx, streamingRunner, runID, conversation, profile, projectRunner, projectPath, prompt)
		return m, runID, record, http.StatusAccepted, nil
	}
	if queuedNonStreaming {
		s.mu.Lock()
		if s.nonStreamingLaunches == nil {
			s.nonStreamingLaunches = map[string]*nonStreamingRunLaunch{}
		}
		s.nonStreamingLaunches[runID] = &nonStreamingRunLaunch{runner: runnerObj, conversation: conversation, profile: profile, runnerID: projectRunner, projectPath: projectPath, prompt: prompt}
		s.mu.Unlock()
		// 与另一端的停止并发：run 行可能在登记 launch 之前就被收成 stopped。再确认一次；
		// 不是 queued 就把刚登记的 launch 摘掉，避免一条永远不会被 startNext 选中的记录。
		var queuedStatus string
		if err := s.db.QueryRowContext(ctx, "select status from runs where id=?", runID).Scan(&queuedStatus); err == nil && queuedStatus != "queued" {
			s.mu.Lock()
			delete(s.nonStreamingLaunches, runID)
			s.mu.Unlock()
			return m, runID, record, http.StatusAccepted, nil
		}
		s.startNextNonStreamingRun(conversation.ID)
		return m, runID, record, http.StatusAccepted, nil
	}
	runCtx, cancel := context.WithCancel(s.runtimeCtx)
	runToken := uuid.NewString()
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		cancel()
		s.finishRun(runID, conversation.ID, "stopped", errors.New("control service is shutting down"))
		return Message{}, "", nil, http.StatusServiceUnavailable, errors.New("control service is shutting down")
	}
	s.runWG.Add(1)
	s.cancels[runID] = cancel
	s.runTokens[runID] = runToken
	s.runContexts[runID] = conversation.ID
	s.registerProfileRunCancelLocked(conversation.AgentProfileRevisionID, runID, cancel)
	s.mu.Unlock()
	s.beginRunUsage(runID, conversation.ID)
	go func() {
		defer s.runWG.Done()
		// Codex 事件流不带模型名，run 开始前把将使用的模型预置进 usage，
		// 使底部模型/上下文栏在任务进行中与结束后都能显示具体模型。
		// 放在后台 goroutine 内执行：WSL/SSH 探测默认模型可能需拉起远程进程，
		// 不阻塞发送请求的 Accepted 响应。
		s.seedRunUsageModel(runID, conversation.AgentID, runModel(conversation.ModelOverride, profile), runnerObj)
		s.runAgent(runCtx, runnerObj, runID, runToken, conversation, profile, projectRunner, projectPath, prompt)
	}()
	return m, runID, record, http.StatusAccepted, nil
}

func (s *Server) isOrchestrationConversation(ctx context.Context, conversationID string) bool {
	var exists bool
	err := s.db.QueryRowContext(ctx, `select exists(select 1 from git_task_records where conversation_id=?)`, conversationID).Scan(&exists)
	return err == nil && exists
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// runModel 解析一次运行实际要使用的模型：会话级覆盖 > 档案模型 > 空串（交给 CLI 自己的
// 配置）。这是全链路唯一的优先级判定点——构造 AgentRunRequest/AgentSessionRequest 时算好
// 再作为普通参数下传，runner 一律只读 request.Model（见 AgentRunRequest.Model 的说明）。
//
// override 传会话的 ModelOverride；没有会话上下文的运行路径（洞察扫描、编排评审）传空串，
// 它们本来就只该用档案模型。
func runModel(override string, profile *AgentRuntimeProfile) string {
	if model := strings.TrimSpace(override); model != "" {
		return model
	}
	if profile != nil {
		return strings.TrimSpace(profile.Model)
	}
	return ""
}

func (s *Server) acquireProjectWorkspace(projectID, owner string) (func(), bool) {
	return s.acquireWorkspace(projectID, owner)
}

// acquireProjectWorkspaceReason 保留被拒原因，供需要区分“目录正由任务托管持有”
// 与普通占用的入口使用。
func (s *Server) acquireProjectWorkspaceReason(projectID, owner string) (func(), error) {
	return s.acquireWorkspaceWithReason(projectID, owner, true)
}

// acquireGitIndexLock serializes only Git index mutations. It deliberately
// does not inspect or acquire the project workspace lease, so staging can run
// while an AI process continues editing the worktree.
func (s *Server) acquireGitIndexLock(workspaceKey string) (func(), bool) {
	releaseAdmission, err := s.beginWorkspaceOperation(workspaceKey, "git:index")
	if err != nil {
		return nil, false
	}
	s.mu.Lock()
	if s.gitIndexLocks == nil {
		s.gitIndexLocks = map[string]*sync.Mutex{}
	}
	lock := s.gitIndexLocks[workspaceKey]
	if lock == nil {
		lock = &sync.Mutex{}
		s.gitIndexLocks[workspaceKey] = lock
	}
	s.mu.Unlock()
	if !lock.TryLock() {
		releaseAdmission()
		return nil, false
	}
	var once sync.Once
	return func() { once.Do(func() { lock.Unlock(); releaseAdmission() }) }, true
}

// acquireWorkspace serializes operations against the actual directory they
// affect. project_shared keeps its historical project ID key; isolated
// worktrees use their cleaned absolute path and can therefore run in parallel.
func (s *Server) acquireWorkspace(workspaceKey, owner string) (func(), bool) {
	return s.acquireWorkspaceMode(workspaceKey, owner, true)
}

func (s *Server) acquireWorkspaceMode(workspaceKey, owner string, shared bool) (func(), bool) {
	release, err := s.acquireWorkspaceWithReason(workspaceKey, owner, shared)
	return release, err == nil
}

var errProjectWorkspaceBusy = errors.New("项目工作区正在被其他任务修改，请稍候再试")

// acquireWorkspaceWithReason 保留被拒原因：调用方需要区分“目录正由任务托管持有”
// 与普通占用，前者的出路是到任务托管页停止会话。
func (s *Server) acquireWorkspaceWithReason(workspaceKey, owner string, shared bool) (func(), error) {
	releaseAdmission, err := s.beginWorkspaceOperationMode(workspaceKey, owner, shared)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.projectWorkspaceLeases == nil {
		s.projectWorkspaceLeases = make(map[string]*projectWorkspaceLease)
	}
	if s.gitIndexActive[workspaceKey] && !isAIWorkspaceOwner(owner) {
		s.mu.Unlock()
		releaseAdmission()
		return nil, errProjectWorkspaceBusy
	}
	lease := s.projectWorkspaceLeases[workspaceKey]
	// AI runs edit the same directory concurrently, just like independent CLI
	// sessions. Keep the lease as a shared admission record so Git and other
	// workspace-mutating operations can still see that AI work is active.
	// teardown 必须单独判断：删除加入共享租约时 owner 仍写着先到的 AI，此时任何
	// 新持有者（包括新的 AI 运行）都不该再进来。释放路径不做这个判断，否则正在
	// 退出的旧持有者会释放失败、租约永久卡住。
	if lease != nil && ((lease.teardown && owner != projectDeleteWorkspaceOwner) || !workspaceLeaseCompatible(lease.owner, owner)) {
		s.mu.Unlock()
		releaseAdmission()
		return nil, errProjectWorkspaceBusy
	}
	if lease == nil {
		lease = &projectWorkspaceLease{owner: owner}
		s.projectWorkspaceLeases[workspaceKey] = lease
	}
	if owner == projectDeleteWorkspaceOwner {
		lease.teardown = true
	}
	lease.holders++
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			defer releaseAdmission()
			s.mu.Lock()
			defer s.mu.Unlock()
			current := s.projectWorkspaceLeases[workspaceKey]
			if current == nil || !workspaceLeaseCompatible(current.owner, owner) {
				return
			}
			if owner == projectDeleteWorkspaceOwner {
				current.teardown = false
			}
			current.holders--
			if current.holders == 0 {
				delete(s.projectWorkspaceLeases, workspaceKey)
			}
		})
	}, nil
}

func (s *Server) projectWorkspaceOccupiedError(projectID string) error {
	return s.workspaceOccupiedError(projectID)
}

func (s *Server) workspaceOccupiedError(workspaceKey string) error {
	s.workspaceAdmissionMu.Lock()
	for _, admission := range s.workspaceAdmissions {
		if s.admissionOverlapsLocked(admission, s.workspaceScopeLocked(workspaceKey)) {
			s.workspaceAdmissionMu.Unlock()
			return errWorkspaceSupervised
		}
	}
	s.workspaceAdmissionMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	lease := s.projectWorkspaceLeases[workspaceKey]
	if lease == nil {
		// The owner may have released the lease immediately after admission was
		// rejected. The retryable conflict remains correct, just without detail.
		return &projectWorkspaceOccupiedError{}
	}
	if lease.teardown {
		// 删除正在进行：租约 owner 可能写着先到的 AI 运行，但冲突的实际原因是删除。
		return &projectWorkspaceOccupiedError{owner: projectDeleteWorkspaceOwner}
	}
	return &projectWorkspaceOccupiedError{owner: lease.owner}
}

func (s *Server) registerRunWorkspace(runID string, release func()) {
	s.mu.Lock()
	s.runWorkspaceReleases[runID] = release
	s.mu.Unlock()
}

func (s *Server) startQuotaLeaseHeartbeat(runID string) {
	ctx, cancel := context.WithCancel(s.runtimeCtx)
	s.mu.Lock()
	if _, exists := s.quotaLeaseStops[runID]; exists {
		s.mu.Unlock()
		cancel()
		return
	}
	s.quotaLeaseStops[runID] = cancel
	s.runWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.runWG.Done()
		defer func() {
			s.mu.Lock()
			delete(s.quotaLeaseStops, runID)
			s.mu.Unlock()
		}()
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.renewQuotaReservations(ctx, runID); err != nil && ctx.Err() == nil {
					log.Printf("renew credential quota lease for run %s: %v", runID, err)
				}
			}
		}
	}()
}

func (s *Server) stopQuotaLeaseHeartbeat(runID string) {
	s.mu.Lock()
	cancel := s.quotaLeaseStops[runID]
	delete(s.quotaLeaseStops, runID)
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// registerProfileRunCancelLocked makes a Run visible to revision revocation
// before the admission lock is released. Caller must hold s.mu.
func (s *Server) registerProfileRunCancelLocked(revisionID, runID string, cancel context.CancelFunc) {
	if revisionID == "" {
		return
	}
	if s.profileRunCancels[revisionID] == nil {
		s.profileRunCancels[revisionID] = map[string]context.CancelFunc{}
	}
	s.profileRunCancels[revisionID][runID] = cancel
}

func (s *Server) unregisterProfileRunCancel(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for revisionID, cancels := range s.profileRunCancels {
		delete(cancels, runID)
		if len(cancels) == 0 {
			delete(s.profileRunCancels, revisionID)
		}
	}
}

func (s *Server) releaseRunWorkspace(runID string) {
	s.mu.Lock()
	if _, forced := s.forcedStopRuns[runID]; forced {
		if _, active := s.runContexts[runID]; active {
			s.mu.Unlock()
			return // Logical stop deadlines cannot certify process termination.
		}
	}
	release := s.runWorkspaceReleases[runID]
	delete(s.runWorkspaceReleases, runID)
	s.mu.Unlock()
	if release != nil {
		release()
	}
}

// A logical finalizer may already have committed while the process was still
// running. Its later exit must finish cleanup even if finishRun is now a replay.
func (s *Server) releaseTerminalRunWorkspace(runID string) {
	var status string
	if err := s.db.QueryRowContext(context.Background(), `select status from runs where id=?`, runID).Scan(&status); err == nil && status != "queued" && status != "running" {
		s.releaseRunWorkspace(runID)
	}
}

func (s *Server) submitStreamingRun(ctx context.Context, runner StreamingAgentRunner, runID string, conversation Conversation, projectPath, prompt string) {
	s.submitStreamingRunWithProfile(ctx, runner, runID, conversation, nil, sessionRunnerID(conversation), projectPath, prompt)
}

func (s *Server) submitStreamingRunWithProfile(ctx context.Context, runner StreamingAgentRunner, runID string, conversation Conversation, profile *AgentRuntimeProfile, runnerID, projectPath, prompt string) {
	// startMessage holds streamMu across admission and the ordered transport
	// write. streamingSetups separately lets a stop cancel initialization before
	// the first prompt is admitted.
	attachments, attachmentErr := s.runAttachments(ctx, runID, conversation.AgentID, runnerID, projectPath)
	if attachmentErr != nil {
		s.finishStreamingRun(runID, conversation.ID, attachmentErr)
		return
	}
	session, err := s.streamingSession(ctx, runner, runID, conversation, profile, runnerID, projectPath)
	if err != nil {
		s.finishStreamingRun(runID, conversation.ID, err)
		return
	}
	request := AgentRunRequest{AgentID: conversation.AgentID, Attachments: attachments, SessionID: conversation.sessionID(), ProjectPath: projectPath, Prompt: prompt, PermissionMode: conversation.executionPolicy(), Resume: conversation.initialized(), RunID: runID, Profile: profile, Model: runModel(conversation.ModelOverride, profile), ReasoningEffort: s.conversationReasoningEffort(ctx, conversation.ID)}
	if err := s.beginStreamingRun(ctx, runID); err != nil {
		s.finishStreamingRun(runID, conversation.ID, err)
		return
	}
	if err := session.Send(request, &agentRunSink{server: s, runID: runID, conversationID: conversation.ID, projectID: conversation.ProjectID, agentID: conversation.AgentID, streaming: true}); err != nil {
		s.finishStreamingRun(runID, conversation.ID, err)
		return
	}
}

func (s *Server) beginStreamingRun(ctx context.Context, runID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return context.Canceled
	}
	setup := s.streamingSetups[runID]
	if setup == nil || setup.cancelled {
		return context.Canceled
	}
	delete(s.streamingSetups, runID)
	delete(s.cancels, runID)
	return nil
}

func (s *Server) streamingSession(ctx context.Context, runner StreamingAgentRunner, runID string, conversation Conversation, profile *AgentRuntimeProfile, runnerID, projectPath string) (AgentSession, error) {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	s.mu.Lock()
	if session := s.sessions[conversation.ID]; session != nil {
		if session.stopping {
			stoppingSince := session.stoppingSince
			s.mu.Unlock()
			logStoppingRejection("streaming turn", conversation.ID, stoppingSince)
			return nil, errors.New("conversation is stopping")
		}
		setup := s.streamingSetups[runID]
		if setup == nil || setup.cancelled {
			s.mu.Unlock()
			return nil, context.Canceled
		}
		setup.session = session
		if session.runIDs == nil {
			session.runIDs = map[string]struct{}{}
		}
		session.runIDs[runID] = struct{}{}
		s.sessionManager.noteActivity(session)
		s.mu.Unlock()
		return session.agent, nil
	}
	if s.closing {
		s.mu.Unlock()
		return nil, errors.New("control service is shutting down")
	}
	s.mu.Unlock()
	token := uuid.NewString()
	var cliTicket workspaceGuardRecord
	releaseSessionGuard, err := s.beginSharedWorkspaceOperation(workspaceScope{Path: projectPath, OriginalPath: projectPath, RunnerID: runnerID}, &cliTicket)
	if err != nil {
		return nil, err
	}
	guardTransferred := false
	defer func() {
		if !guardTransferred {
			releaseSessionGuard()
		}
	}()
	// 新建持久会话时才生成 MCP 配置（会话内工具集固定，运行中的会话不热更新）。
	// 每次新建会话都带唯一后缀：同名运行时文件会让「旧会话的 cleanup」删掉新会话
	// 正在使用的配置（watchStreamingSession 在释放锁之后才执行 cleanup）。异常退出
	// 留下的文件由启动期 TTL 清理兜底。
	mcpKey := "sess-" + conversation.ID + "-" + uuid.NewString()
	injection := s.prepareMCPInjection(ctx, conversation.ProjectID, projectPath, conversation.AgentID, runnerID, mcpKey)
	s.setMCPAutoApprove(conversation.ID, injection.AutoApproveTools)
	agent, err := runner.StartSession(ordinaryCLIContext(ctx, s.config, cliTicket), AgentSessionRequest{SessionID: conversation.sessionID(), ProjectPath: projectPath, PermissionMode: conversation.executionPolicy(), Resume: conversation.initialized(), ConversationID: conversation.ID, ApprovalToken: token, Profile: profile, Model: runModel(conversation.ModelOverride, profile), ReasoningEffort: s.conversationReasoningEffort(ctx, conversation.ID), MCPConfigPath: injection.localConfigPath(), MCPConfigJSON: injection.remoteJSON(), MCPKey: mcpKey, StrictMCP: injection.Strict, MCPEnv: injection.Env, MCPAutoApproveTools: injection.AutoApproveTools, MCPStartupTimeout: injection.StartupTimeout})
	if err != nil {
		injection.done()
		s.clearMCPAutoApprove(conversation.ID)
		return nil, err
	}
	// Logical turn completion is not native session termination.
	guardTransferred = true
	watchFailedSetup := func() {
		go func() {
			select {
			case <-agent.Done():
				releaseSessionGuard()
			case <-time.After(s.sessionManager.exitGrace()):
			}
		}()
	}
	if err := ctx.Err(); err != nil {
		agent.Stop()
		watchFailedSetup()
		injection.done()
		s.clearMCPAutoApprove(conversation.ID)
		return nil, err
	}
	managed := &activeAgentSession{workspaceGuardRelease: releaseSessionGuard, agent: agent, approvalToken: token, runnerID: runnerID, agentID: conversation.AgentID, config: newConversationSessionConfig(runnerID, conversation, profile, projectPath), configSet: true, runIDs: map[string]struct{}{runID: {}}, lastUsedAt: s.sessionManager.now(), mcpCleanup: injection.cleanup}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		agent.Stop()
		watchFailedSetup()
		injection.done()
		s.clearMCPAutoApprove(conversation.ID)
		return nil, errors.New("control service is shutting down")
	}
	setup := s.streamingSetups[runID]
	if setup == nil || setup.cancelled {
		s.mu.Unlock()
		agent.Stop()
		watchFailedSetup()
		injection.done()
		s.clearMCPAutoApprove(conversation.ID)
		return nil, context.Canceled
	}
	s.sessions[conversation.ID] = managed
	setup.session = managed
	setup.ownsSession = true
	s.runWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.runWG.Done()
		s.watchStreamingSession(conversation.ID, managed)
	}()
	return agent, nil
}

// watchStreamingSession keeps the workspace lease held until the underlying
// process has actually exited. A stopped session may still flush output after
// Stop returns, so its active runs must not be finalized early.
//
// 等待有上限：只有会话被要求停止之后才开始计时（见 waitForStreamingSessionExit），
// 到点可结束会话的逻辑等待，但保留共享目录保护，不能据此证明目标静默。
func (s *Server) watchStreamingSession(conversationID string, managed *activeAgentSession) {
	exitConfirmed, exitErr := s.waitForStreamingSessionExit(managed)
	if !exitConfirmed {
		log.Printf("conversation %s: native agent exit remains unconfirmed after %s; retaining shared workspace protection", conversationID, s.sessionManager.exitGrace())
	}

	// Block new streaming admission while removing this stopped session and
	// snapshotting its admitted runs. A new session may start once the lock is
	// released, so only the captured IDs are eligible for this cleanup.
	s.streamMu.Lock()
	s.mu.Lock()
	if s.sessions[conversationID] != managed {
		s.mu.Unlock()
		s.streamMu.Unlock()
		return
	}
	stopping := managed.stopping
	runIDs := make([]string, 0, len(managed.runIDs))
	for runID := range managed.runIDs {
		runIDs = append(runIDs, runID)
		// finishStreamingRun normally removes these mappings. This watcher is
		// its fallback when the process exits without a TurnFinished callback.
		delete(s.cancels, runID)
		delete(s.runContexts, runID)
		delete(s.streamingSetups, runID)
		delete(s.forcedStopRuns, runID)
	}
	delete(s.sessions, conversationID)
	guardRelease := managed.workspaceGuardRelease
	managed.workspaceGuardRelease = nil
	cleanup := managed.mcpCleanup
	managed.mcpCleanup = nil
	s.mu.Unlock()
	s.streamMu.Unlock()
	if exitConfirmed && guardRelease != nil {
		guardRelease()
	}
	s.clearMCPAutoApprove(conversationID)
	if cleanup != nil {
		cleanup()
	}
	status := "failed"
	runErr := errors.New("streaming agent session ended unexpectedly")
	if stopping {
		status = "stopped"
		runErr = errors.New("streaming agent session stopped")
	} else if exitErr != nil {
		// Startup can fail before Send installs a turn sink. In that case this
		// fallback is the only finalizer: retain the native failure from Done.
		runErr = exitErr
	}
	for _, runID := range runIDs {
		s.unregisterProfileRunCancel(runID)
		s.recordUsagePersistenceError(runID, conversationID, s.persistRunUsage(runID, status))
		s.discardRunUsage(runID)
		s.resolveRunApprovals(runID, "deny")
		s.finishRun(runID, conversationID, status, runErr)
		if exitConfirmed {
			s.releaseTerminalRunWorkspace(runID)
		}
	}
	// 会话已经真正退出：之前被 runContexts 守卫挡住的排队非流式回合现在可以开始。
	s.startNextNonStreamingRun(conversationID)
}

// conversationSessionExitPoll 是"进程是否已退出"的巡检间隔，会按宽限期缩小以
// 保证测试与短宽限期也能及时响应。
const (
	conversationSessionExitPollFloor = 20 * time.Millisecond
	conversationSessionExitPollCeil  = 5 * time.Second
)

// waitForStreamingSessionExit 返回是否确认进程退出，以及 Done 中的原始退出错误。
//
// 会话还没被要求停止时这里无限期等待：正常运行的进程本来就不该被回收。一旦它被
// 标记 stopping，等待就有了上限——一个杀不掉的进程曾让会话永久停在 stopping，
// 每条新消息都只换来"会话正在停止，请稍后再试。"，只有重启控制服务才能恢复
// （Windows 侧 taskkill 曾被 3 秒上限掐断，详见 process_windows.go）。到达上限仍
// 不退出时放弃等待：宁可承担"疑似仍活着的进程"继续占着工作区的风险，也不能让整条
// 会话永久不可用。两种情况都在调用方留下日志。
func (s *Server) waitForStreamingSessionExit(managed *activeAgentSession) (bool, error) {
	grace := s.sessionManager.exitGrace()
	poll := grace / 4
	if poll < conversationSessionExitPollFloor {
		poll = conversationSessionExitPollFloor
	}
	if poll > conversationSessionExitPollCeil {
		poll = conversationSessionExitPollCeil
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	done := managed.agent.Done()
	for {
		select {
		case err := <-done:
			return true, err
		case <-ticker.C:
			// 进程可能恰好在 ticker 触发前退出，而 select 在两个 case 同时就绪时
			// 随机选取；这里先无阻塞确认一次，免得明明已经退出却走"超时释放"分支，
			// 留下一条误导性的日志。
			select {
			case err := <-done:
				return true, err
			default:
			}
			s.mu.Lock()
			stopping := managed.stopping
			if stopping && managed.stoppingSince.IsZero() {
				// 兜底：绕过 markStopping 直接置位的会话也应该有起点，否则它会
				// 退化成"无限期等待"。
				managed.stoppingSince = time.Now()
			}
			elapsed := time.Since(managed.stoppingSince)
			s.mu.Unlock()
			if stopping && elapsed >= grace {
				return false, nil
			}
		}
	}
}

// refreshConversationForRun reloads the fields that decide native-session resume.
// It intentionally leaves process-local markers (Handoff/PendingContextRebuild)
// untouched. A read failure keeps the snapshot: the run can still proceed, and the
// missing refresh is logged rather than turning a transient DB error into a failed run.
//
// Handoff runs force read_only in memory before admission (startMessage) without
// persisting it. Reloading the persisted policy would hand a summary run the user's
// workspace_write/full_control, so that override stays on the admission snapshot.
func (s *Server) refreshConversationForRun(ctx context.Context, c Conversation) Conversation {
	var projectID, agentID, agentSessionID, claudeSessionID, executionPolicy, permissionMode, modelOverride string
	var agentInitialized, claudeInitialized bool
	err := s.db.QueryRowContext(ctx, `select project_id,agent_id,coalesce(agent_session_id,''),coalesce(claude_session_id,''),coalesce(execution_policy,''),coalesce(permission_mode,''),coalesce(model_override,''),coalesce(agent_initialized,0),coalesce(claude_initialized,0) from conversations where id=?`, c.ID).Scan(
		&projectID, &agentID, &agentSessionID, &claudeSessionID, &executionPolicy, &permissionMode, &modelOverride, &agentInitialized, &claudeInitialized,
	)
	if err != nil {
		log.Printf("[run] refresh conversation %s before agent run: %v", c.ID, err)
		return c
	}
	c.ProjectID = projectID
	c.AgentID = agentID
	c.AgentSessionID = agentSessionID
	c.ClaudeSessionID = claudeSessionID
	if !c.Handoff {
		c.ExecutionPolicy = executionPolicy
		c.PermissionMode = permissionMode
	}
	c.ModelOverride = modelOverride
	c.AgentInitialized = agentInitialized
	c.ClaudeInitialized = claudeInitialized
	return c
}

func (s *Server) runAgent(ctx context.Context, runner AgentRunner, runID, runToken string, c Conversation, profile *AgentRuntimeProfile, runnerID, projectPath, prompt string) {
	// Queued non-streaming runs snapshot the Conversation at admission. A previous
	// turn may have initialized the native session in the meantime; use the current
	// row so the next turn resumes that session instead of silently starting a new one.
	c = s.refreshConversationForRun(ctx, c)
	injection := mcpInjection{}
	if !c.Handoff {
		// 一次性运行没有常驻会话，凭据只能挂 run：runTokens 在 runAgent 之前就已登记。
		identity := mcpInteractionIdentity{}
		if askAllowedForPolicy(c.executionPolicy()) {
			identity = mcpInteractionIdentity{RunID: runID, ApprovalToken: runToken}
		}
		injection = s.prepareMCPInjectionWith(ctx, c.ProjectID, projectPath, c.AgentID, runnerID, runID, identity)
	}
	defer injection.done()
	s.setMCPAutoApprove(c.ID, injection.AutoApproveTools)
	defer func() {
		s.clearMCPAutoApprove(c.ID)
		s.unregisterProfileRunCancel(runID)
		s.discardRunUsage(runID)
		s.resolveRunApprovals(runID, "deny")
		s.mu.Lock()
		_, forced := s.forcedStopRuns[runID]
		delete(s.cancels, runID)
		delete(s.runTokens, runID)
		delete(s.runContexts, runID)
		delete(s.forcedStopRuns, runID)
		s.mu.Unlock()
		if forced {
			s.releaseTerminalRunWorkspace(runID)
		}
		// A 的进程已经真正收尾，排队的下一轮现在才可以开始（见 startNextNonStreamingRun
		// 里的 runContexts 守卫：兜底收尾时它会被这条记录挡住）。
		s.startNextNonStreamingRun(c.ID)
	}()
	// 无输出看门狗：一次性运行的 CLI 卡住时（既不输出、也不退出、也不报错）此前会
	// 永久停在 running，只能靠重启控制服务恢复。这里只负责取消运行，终态与原因由
	// 下面统一收敛。流式会话不走这条路径（它有自己的三档超时）。
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	watchdog := newAgentRunIdleWatchdog(s.config.agentRunIdleTimeout(), func() {
		log.Printf("[run] %s produced no output for %s; cancelling the run", runID, s.config.agentRunIdleTimeout())
		cancelRun()
	})
	defer watchdog.stop()
	attachments, attachmentErr := s.runAttachments(ctx, runID, c.AgentID, runnerID, projectPath)
	err := attachmentErr
	if err == nil {
		err = s.runTrackedOrdinaryCLI(runCtx, runner, runnerID, AgentRunRequest{
			Attachments:         attachments,
			SessionID:           c.sessionID(),
			ProjectPath:         projectPath,
			Prompt:              prompt,
			PermissionMode:      c.executionPolicy(),
			Resume:              c.initialized(),
			RunID:               runID,
			RunToken:            runToken,
			AgentID:             c.AgentID,
			Profile:             profile,
			Model:               runModel(c.ModelOverride, profile),
			ReasoningEffort:     s.conversationReasoningEffort(ctx, c.ID),
			MCPConfigPath:       injection.localConfigPath(),
			MCPConfigJSON:       injection.remoteJSON(),
			MCPKey:              runID,
			StrictMCP:           injection.Strict,
			MCPEnv:              injection.Env,
			CodexMCPArgs:        injection.CodexArgs,
			OpenCodeConfig:      injection.OpenCodeConfig,
			MCPAutoApproveTools: injection.AutoApproveTools,
		}, &agentRunSink{server: s, runID: runID, conversationID: c.ID, projectID: c.ProjectID, agentID: c.AgentID, touch: watchdog.touch})
	}
	status := "completed"
	if watchdog.firedOnce() {
		// 看门狗已经取消过这次运行：把"卡死"如实报成失败并给出可读原因，
		// 否则用户只会看到一次莫名其妙的 stopped。
		status = "failed"
		err = errAgentRunIdleTimeout
	} else if ctx.Err() != nil {
		status = "stopped"
	} else if err != nil {
		status = "failed"
	}
	s.recordUsagePersistenceError(runID, c.ID, s.persistRunUsage(runID, status))
	s.finishRun(runID, c.ID, status, err)
}

// startNextNonStreamingRun claims the oldest durable queued Run for one
// conversation. Its launch data is intentionally process-local: after a
// service restart recoverInterruptedRuns finalizes queued Runs rather than
// attempting to recreate a CLI invocation with stale credentials.
func (s *Server) startNextNonStreamingRun(conversationID string) {
	s.mu.Lock()
	if s.closing || s.finalizingRunIDForConversation(conversationID) != "" {
		s.mu.Unlock()
		return
	}
	// 只有两种"旧进程可能还活着"的情况要拦住排队的下一轮：
	//   · 被停止兜底强收、但 runAgent 还没返回的 run（forcedStopRuns 里有、runContexts 还在）；
	//   · 正在退役的流式会话。
	// 不能对所有 runContexts 一刀切：正常一次性运行在 Run 返回后、defer 清 map 前有一小段
	// 窗口，那台进程已经结束，拦它只会把队列无故拖住（并让依赖"finishRun 后立即起下一轮"
	// 的用例挂起）。
	for runID, runConversationID := range s.forcedStopRuns {
		if runConversationID != conversationID {
			continue
		}
		if _, active := s.runContexts[runID]; active {
			s.mu.Unlock()
			return
		}
	}
	if session := s.sessions[conversationID]; session != nil && session.stopping {
		s.mu.Unlock()
		return
	}
	tx, err := s.db.BeginTx(s.runtimeCtx, nil)
	if err != nil {
		s.mu.Unlock()
		return
	}
	defer tx.Rollback()
	// finishRun publishes the owner while holding its transaction. Recheck
	// after acquiring the single DB connection, then claim the queue atomically.
	if s.finalizingRunIDForConversation(conversationID) != "" {
		s.mu.Unlock()
		return
	}
	var running int
	if err := tx.QueryRowContext(s.runtimeCtx, `select count(*) from runs where conversation_id=? and status='running'`, conversationID).Scan(&running); err != nil || running != 0 {
		s.mu.Unlock()
		return
	}
	var runID string
	if err := tx.QueryRowContext(s.runtimeCtx, `select id from runs where conversation_id=? and status='queued' order by created_at,id limit 1`, conversationID).Scan(&runID); err != nil {
		s.mu.Unlock()
		return
	}
	if _, stopping := s.stoppingQueuedRuns[runID]; stopping {
		s.mu.Unlock()
		return
	}
	launch := s.nonStreamingLaunches[runID]
	if launch == nil {
		s.mu.Unlock()
		return
	}
	result, err := tx.ExecContext(s.runtimeCtx, `update runs set status='running' where id=? and status='queued'`, runID)
	if err == nil {
		var changed int64
		changed, err = result.RowsAffected()
		if changed != 1 {
			err = errors.New("queued run changed before it could start")
		}
	}
	if err == nil {
		_, err = tx.ExecContext(s.runtimeCtx, `update task_runs set status='running',started_at=? where run_id=? and status='queued'`, time.Now().UTC(), runID)
	}
	if err == nil {
		err = s.reserveProfileQuotaTx(s.runtimeCtx, tx, runID, launch.conversation.AgentProfileRevisionID)
	}
	if err == nil {
		_, err = tx.ExecContext(s.runtimeCtx, `update scheduled_task_runs set status='running',started_at=?,failure_reason='' where run_id=? and status='queued'`, time.Now().UTC(), runID)
	}
	if err == nil {
		err = tx.Commit()
	} else {
		tx.Rollback()
	}
	if err != nil {
		s.mu.Unlock()
		// Quota cooldowns are transient. Keep the durable Run queued and retry
		// after the admission window instead of leaving it stranded forever.
		time.AfterFunc(5*time.Second, func() { s.startNextNonStreamingRun(conversationID) })
		return
	}
	delete(s.nonStreamingLaunches, runID)
	runCtx, cancel := context.WithCancel(s.runtimeCtx)
	runToken := uuid.NewString()
	s.runWG.Add(1)
	s.cancels[runID] = cancel
	s.runTokens[runID] = runToken
	s.runContexts[runID] = conversationID
	s.registerProfileRunCancelLocked(launch.conversation.AgentProfileRevisionID, runID, cancel)
	s.mu.Unlock()

	// This registers its own lifecycle lock and must run after the admission
	// critical section above is released.
	s.startQuotaLeaseHeartbeat(runID)
	s.beginRunUsage(runID, conversationID)
	go func() {
		defer s.runWG.Done()
		s.seedRunUsageModel(runID, launch.conversation.AgentID, runModel(launch.conversation.ModelOverride, launch.profile), launch.runner)
		s.runAgent(runCtx, launch.runner, runID, runToken, launch.conversation, launch.profile, launch.runnerID, launch.projectPath, launch.prompt)
	}()
}

type agentRunSink struct {
	server         *Server
	runID          string
	conversationID string
	projectID      string
	agentID        string
	streaming      bool

	// assistantMessageID is the CLI's own id for the reply currently streaming.
	// Sharing it between the incremental deltas and the finished message lets a
	// client update that reply in place instead of showing a duplicate.
	assistantMessageID string
	// deltaBuffer holds assistant text not yet emitted. Deltas are coalesced so
	// that one relay event per token never reaches the outbox or the cloud.
	deltaBuffer    strings.Builder
	deltaEmittedAt time.Time
	// touch 喂一次"无输出看门狗"（见 agentRunIdleWatchdog）。只有一次性运行
	// （runAgent 那条路径）会设置它：流式会话有自己的三档超时，不该被第二套计时器
	// 抢着收尾。
	touch func()
}

// assistantMessageEvent is the relayed form of a finished assistant message. It
// embeds the stored message and adds the CLI's own id, so a client that already
// rendered deltas can match them without that id having to become a database key.
type assistantMessageEvent struct {
	Message
	AgentMessageID string `json:"agentMessageId,omitempty"`
}

// SetAssistantMessageID adopts the CLI's id for the reply that is starting.
func (sink *agentRunSink) SetAssistantMessageID(messageID string) {
	sink.assistantMessageID = messageID
	// A new message starts clean: anything buffered belonged to the previous one.
	sink.deltaBuffer.Reset()
	sink.deltaEmittedAt = time.Time{}
}

// AssistantDelta records incremental assistant text and emits it once enough has
// accumulated. Emitting per token would multiply the local event log, the
// desktop outbox and the cloud's event table for a single reply.
func (sink *agentRunSink) AssistantDelta(delta string) {
	if delta != "" && sink.touch != nil {
		sink.touch()
	}
	if sink.assistantMessageID == "" || delta == "" {
		return
	}
	sink.deltaBuffer.WriteString(delta)
	if sink.deltaBuffer.Len() < assistantDeltaMaxBytes &&
		time.Since(sink.deltaEmittedAt) < assistantDeltaMinInterval {
		return
	}
	sink.flushAssistantDelta()
}

func (sink *agentRunSink) flushAssistantDelta() {
	if sink.assistantMessageID == "" || sink.deltaBuffer.Len() == 0 {
		return
	}
	text := sink.deltaBuffer.String()
	sink.deltaBuffer.Reset()
	sink.deltaEmittedAt = time.Now()
	// Relay-only: see enqueueRemoteDelta for why this must not be persisted as a
	// conversation event.
	sink.server.enqueueRemoteDelta(sink.runID, mustJSON(map[string]string{
		"messageId": sink.assistantMessageID,
		// The conversation travels with the delta: multi-session tabs mean the
		// client cannot assume the streaming reply belongs to the open view.
		"conversationId": sink.conversationID,
		"delta":          text,
	}))
}

func (sink *agentRunSink) Event(eventType string, payload json.RawMessage) {
	if sink.touch != nil {
		sink.touch()
	}
	sink.server.appendEvent(sink.runID, sink.conversationID, eventType, payload)
	sink.server.collectUsageEvent(sink.runID, sink.conversationID, eventType, payload)
	// 顺带采样 CLI 的命令目录（docs/37）：init 事件是"当前 CLI 到底支持哪些斜杠命令"
	// 的唯一完整来源，而每次真实运行本来就会产生一条。只认 system 事件，避免在每条
	// 事件上白付一次反序列化。
	if eventType == "system" {
		sink.server.observeCommandCatalog(sink.projectID, sink.agentID, payload)
	}
}

func (sink *agentRunSink) AssistantText(content, parentToolUseID string) {
	// The finished message supersedes whatever the incremental path streamed, so
	// drop the unflushed tail rather than emitting a delta that is about to be
	// overwritten. The CLI's id rides along on the event so a client can replace
	// the placeholder it built from deltas, while the stored row keeps its own
	// unique id so a replayed message can never collide with an existing one.
	agentMessageID := sink.assistantMessageID
	sink.assistantMessageID = ""
	sink.deltaBuffer.Reset()
	sink.deltaEmittedAt = time.Time{}
	m := Message{ID: uuid.NewString(), ConversationID: sink.conversationID, RunID: sink.runID, Role: "assistant", Content: content, ParentToolUseID: parentToolUseID, CreatedAt: time.Now().UTC()}
	if _, err := sink.server.db.ExecContext(context.Background(), `insert into messages (id,conversation_id,run_id,role,content,parent_tool_use_id,created_at) values ($1,$2,$3,$4,$5,$6,$7)`, m.ID, m.ConversationID, m.RunID, m.Role, m.Content, m.ParentToolUseID, m.CreatedAt); err != nil {
		log.Printf("persist assistant message for run %s: %v", sink.runID, err)
		sink.server.appendEvent(sink.runID, sink.conversationID, "stream.error", mustJSON(map[string]string{"error": "无法保存助手输出，刷新后该段内容可能不可用。"}))
		return
	}
	if _, err := sink.server.db.ExecContext(context.Background(), `update conversations set last_activity_at=? where id=?`, m.CreatedAt, sink.conversationID); err != nil {
		log.Printf("update conversation activity for run %s: %v", sink.runID, err)
	}
	// Raw CLI events differ by runtime. Broadcast the durable message as a
	// runtime-neutral event so every client can render it immediately.
	sink.server.appendEvent(sink.runID, sink.conversationID, "assistant.message", mustJSON(assistantMessageEvent{Message: m, AgentMessageID: agentMessageID}))
}

func (sink *agentRunSink) SessionIdentified(sessionID string) {
	if sessionID == "" {
		return
	}
	tx, err := sink.server.db.BeginTx(context.Background(), nil)
	if err != nil {
		log.Printf("[run] start agent session transaction for run %s: %v", sink.runID, err)
		return
	}
	defer tx.Rollback() //nolint:errcheck // harmless after commit; cleans up error paths
	if _, err := tx.ExecContext(context.Background(), `update conversations set agent_session_id=?,claude_session_id=case when agent_id='claude-code' then ? else claude_session_id end where id=?`, sessionID, sessionID, sink.conversationID); err != nil {
		log.Printf("[run] persist agent session for run %s: %v", sink.runID, err)
		return
	}
	if _, err := tx.ExecContext(context.Background(), `update runs set agent_run_id=? where id=?`, sessionID, sink.runID); err != nil {
		log.Printf("[run] persist agent run id for run %s: %v", sink.runID, err)
		return
	}
	if err := tx.Commit(); err != nil {
		log.Printf("[run] commit agent session for run %s: %v", sink.runID, err)
	}
}

func (sink *agentRunSink) SessionInitialized() {
	if _, err := sink.server.db.ExecContext(context.Background(), `update conversations set agent_initialized=true,claude_initialized=case when agent_id='claude-code' then true else claude_initialized end where id=?`, sink.conversationID); err != nil {
		log.Printf("[run] persist agent initialized for run %s: %v", sink.runID, err)
	}
}

func (sink *agentRunSink) TurnStarted() {
	if !sink.streaming {
		return
	}
	sink.server.beginRunUsage(sink.runID, sink.conversationID)
	_, _ = sink.server.db.ExecContext(context.Background(), `update runs set status='running' where id=? and status='queued'`, sink.runID)
	_, _ = sink.server.db.ExecContext(context.Background(), `update task_runs set status='running',started_at=? where run_id=? and status='queued'`, time.Now().UTC(), sink.runID)
	_, _ = sink.server.db.ExecContext(context.Background(), `update scheduled_task_runs set status='running',started_at=?,failure_reason='' where run_id=? and status='queued'`, time.Now().UTC(), sink.runID)
	sink.server.mu.Lock()
	sink.server.runContexts[sink.runID] = sink.conversationID
	if session := sink.server.sessions[sink.conversationID]; session != nil {
		session.activeRunID = sink.runID
	}
	sink.server.mu.Unlock()
}

func (sink *agentRunSink) TurnFinished(err error) {
	if !sink.streaming {
		return
	}
	sink.server.finishStreamingRun(sink.runID, sink.conversationID, err)
}

func (s *Server) finishStreamingRun(runID, conversationID string, runErr error) {
	s.unregisterProfileRunCancel(runID)
	s.mu.Lock()
	stopped := false
	if session := s.sessions[conversationID]; session != nil {
		stopped = session.stopping
		delete(session.runIDs, runID)
		if errors.Is(runErr, errClaudeTurnIdleTimeout) {
			// The CLI has stopped accepting turns after its watchdog fires. Keep
			// the session unavailable until Done removes it (or the exit grace
			// releases it), rather than letting a new Run reuse a known-stopped
			// process. The watchdog already killed the process itself.
			session.markStopping()
		}
		if session.activeRunID == runID {
			session.activeRunID = ""
		}
		s.sessionManager.noteActivity(session)
	}
	delete(s.cancels, runID)
	delete(s.runContexts, runID)
	delete(s.streamingSetups, runID)
	delete(s.forcedStopRuns, runID)
	s.mu.Unlock()
	status := "completed"
	// os.ErrClosed 是停止/强杀进程后管道被关闭的副产物（尤其 SSH 路径
	// readOutputLoop 把它作为 runErr 上报），应归为停止而非失败。
	if stopped || errors.Is(runErr, context.Canceled) || errors.Is(runErr, os.ErrClosed) {
		status = "stopped"
	} else if runErr != nil {
		status = "failed"
	}
	s.recordUsagePersistenceError(runID, conversationID, s.persistRunUsage(runID, status))
	s.discardRunUsage(runID)
	s.resolveRunApprovals(runID, "deny")
	s.finishRun(runID, conversationID, status, runErr)
}
func (s *Server) finishRun(runID, conversationID, status string, runErr error) {
	s.stopQuotaLeaseHeartbeat(runID)
	var finishFinalization func()
	tx, err := s.db.BeginTx(context.Background(), nil)
	committed := false
	if err == nil {
		var result sql.Result
		result, err = tx.ExecContext(context.Background(), `update runs set status=?,completed_at=? where id=? and status in ('queued','running')`, status, time.Now().UTC(), runID)
		if err == nil {
			var changed int64
			changed, err = result.RowsAffected()
			if err == nil && changed == 0 {
				// 已经有别的路径把它落成终态：兜底计时器与失败重试都不再需要。
				// Release the DB before taking s.mu in the cleanup helpers: queue
				// admission can already hold s.mu while waiting for this connection.
				tx.Rollback()
				s.disarmStopDeadline(runID)
				s.clearFinishRetry(runID)
				return
			}
			if err == nil && status == "completed" && runErr == nil {
				// Keep admission busy before committing the execution's terminal
				// status, through snapshot creation and the terminal event.
				finishFinalization = s.beginRunFinalization(runID, conversationID)
				defer finishFinalization()
			}
		}
		if err == nil {
			_, err = tx.ExecContext(context.Background(), `update conversations set status=case when exists(select 1 from runs where conversation_id=? and id<>? and status in ('queued','running')) then 'running' else 'idle' end,last_activity_at=? where id=?`, conversationID, runID, time.Now().UTC(), conversationID)
		}
		if err == nil {
			_, err = tx.ExecContext(context.Background(), `update shortcut_runs set status=?,completed_at=? where run_id=?`, status, time.Now().UTC(), runID)
		}
		if err == nil {
			failureReason := ""
			if runErr != nil {
				failureReason = errorText(runErr)
			}
			err = s.finishTaskRunTx(context.Background(), tx, runID, status, failureReason, time.Now().UTC())
		}
		if err == nil {
			failureReason := ""
			if runErr != nil {
				failureReason = errorText(runErr)
			}
			err = s.finishScheduledTaskRunTx(context.Background(), tx, runID, status, failureReason, time.Now().UTC())
		}
		if err == nil {
			err = s.recordQuotaFailure(context.Background(), tx, runID, runErr)
		}
		if err == nil {
			err = s.reconcileQuotaUsageTx(context.Background(), tx, runID)
		}
		if err == nil {
			err = s.releaseQuotaReservations(context.Background(), tx, runID)
		}
		if err == nil {
			err = s.completeRevocationJobsForRunTx(context.Background(), tx, runID)
		}
		if err == nil {
			err = tx.Commit()
			committed = err == nil
		}
		if err != nil {
			// 事务失败：run 仍是 running，**不要**摘兜底计时器，留给它 15 秒后重试。
			tx.Rollback()
		}
		if committed {
			// 只有真正提交成功才摘计时器：失败时摘掉就回到"永久 running 且无人再收"。
			s.disarmStopDeadline(runID)
			s.clearFinishRetry(runID)
		}
		if committed && status == "completed" {
			// 这一轮真的跑完了：回退时喂回去的历史已被原生会话吸收，标记可以清了。
			// 失败/被停止的回合**不清** —— 那时 CLI 可能压根没起来，下一轮重试必须重新喂一遍，
			// 否则模型会在一段全新的会话里继续（比多喂一次糟得多）。
			s.clearContextRebuildFlag(conversationID)
		}
		if committed {
			// 事务提交时 conversations.status 已经是 idle（见上面那条 update），先让总览页 /
			// 项目页刷新：它们是按这个字段聚合"正在执行"的。之前运行起止从不广播，只能靠
			// 30 秒兜底轮询，于是"刚开始跑"和"刚跑完"在卡片上都要错最多半分钟。
			s.broadcastStateEvent(stEvProjects, "")
		}
		if committed && status == "completed" && runErr == nil {
			var prompt string
			if err := s.db.QueryRowContext(context.Background(), `select content from messages where run_id=? and role='user' order by created_at asc,id asc limit 1`, runID).Scan(&prompt); err == nil {
				s.finalizeRunCheckpoint(runID, conversationID, prompt)
			}
		}
	}
	if !committed {
		// 事务没提交：run 仍是 running，不能广播终态、更不能释放工作区让别人进来。
		// 留一个短重试（最多 3 次），成功后再发 run.<status>。
		log.Printf("[run] finalize %s as %s failed: %v; will retry", runID, status, err)
		s.scheduleFinishRetry(runID, conversationID, status, runErr)
		return
	}
	payload := map[string]any{"status": status, "error": errorText(runErr)}
	// Attach taskId so the frontend can link error cards to the task detail page.
	{
		var payloadTaskID, payloadBatchID, payloadProjectID, payloadProjectName string
		if err := s.db.QueryRowContext(s.runtimeCtx, `select tr.task_id,coalesce(job.batch_id,''),coalesce(job.project_id,''),coalesce(project.name,'') from task_runs tr left join task_orchestration_jobs job on job.task_id=tr.task_id left join projects project on project.id=job.project_id where tr.run_id=?`, runID).Scan(&payloadTaskID, &payloadBatchID, &payloadProjectID, &payloadProjectName); err == nil && payloadTaskID != "" {
			payload["taskId"] = payloadTaskID
			if payloadBatchID != "" {
				payload["batchId"] = payloadBatchID
			}
			if payloadProjectID != "" {
				payload["projectId"] = payloadProjectID
			}
			if payloadProjectName != "" {
				payload["projectName"] = payloadProjectName
			}
		}
	}
	if details, ok := runErr.(interface{ ErrorDetails() map[string]string }); ok {
		for key, value := range details.ErrorDetails() {
			payload[key] = value
		}
	}
	payloadJSON, _ := json.Marshal(payload)
	s.appendEvent(runID, conversationID, "run."+status, payloadJSON)
	if finishFinalization != nil {
		finishFinalization()
	}
	s.releaseRunWorkspace(runID)
	if committed {
		s.startNextNonStreamingRun(conversationID)
		s.kickOrchestratorForRun(runID)
		s.notifyCompletedOrchestrationBatch(runID, conversationID)
		// 通知：任务运行结束后的状态变更（awaiting_review 或 action_required）
		var taskID string
		if err := s.db.QueryRowContext(s.runtimeCtx, `select task_id from task_runs where run_id=?`, runID).Scan(&taskID); err == nil && taskID != "" {
			var taskStatus string
			if err := s.db.QueryRowContext(s.runtimeCtx, `select status from tasks where id=?`, taskID).Scan(&taskStatus); err == nil {
				s.notifyTaskStatusChange(s.runtimeCtx, taskID, taskStatus)
			}
		}
		if scheduledRun, err := s.scheduledTaskRunByRunID(s.runtimeCtx, runID); err == nil {
			s.notifyScheduledTaskRun(scheduledRun.ID)
			if task, taskErr := s.scheduledTaskByID(s.runtimeCtx, scheduledRun.ScheduledTaskID); taskErr == nil {
				s.broadcastStateEvent(stEvScheduledTasks, task.ProjectID)
				// 定时运行结束会把该运行对应会话置闲，列表页 running/活跃标题随之变化。
				s.broadcastStateEvent(stEvProjects, task.ProjectID)
			}
		}
	}
}

// notifyCompletedOrchestrationBatch emits one project-level event after every
// task in the same started batch has reached a terminal run state. The check
// is deliberately based on task runs rather than orchestration job status:
// the orchestrator may still be cleaning up a worktree after the actual task
// run has finished, and that cleanup must not make the phone report late.
func (s *Server) notifyCompletedOrchestrationBatch(runID, conversationID string) {
	ctx := s.runtimeCtx
	var taskID, batchID, projectID string
	if err := s.db.QueryRowContext(ctx, `select tr.task_id,coalesce(job.batch_id,''),coalesce(job.project_id,'') from task_runs tr left join task_orchestration_jobs job on job.task_id=tr.task_id where tr.run_id=?`, runID).Scan(&taskID, &batchID, &projectID); err != nil || taskID == "" || batchID == "" || projectID == "" {
		return
	}
	s.notifyCompletedOrchestrationBatchByID(batchID, projectID, conversationID)
}

func (s *Server) notifyCompletedOrchestrationBatchByID(batchID, projectID, conversationID string) {
	ctx := s.runtimeCtx
	if batchID == "" || projectID == "" {
		return
	}
	now := time.Now().UTC()
	var projectName, batchName string
	if err := s.db.QueryRowContext(ctx, `select project.name,batch.name from orchestration_batches batch join projects project on project.id=batch.project_id where batch.id=?`, batchID).Scan(&projectName, &batchName); err != nil {
		return
	}
	var needsAction int
	if err := s.db.QueryRowContext(ctx, `select count(*) from task_orchestration_jobs job where job.batch_id=? and job.status in ('needs_human','stopped','removing')`, batchID).Scan(&needsAction); err != nil {
		return
	}
	// 多个任务可以几乎同时结束。把「是否全部结束」和「标记已通知」合成一次条件更新，
	// 只有抢到这一行的调用才能广播，避免同一批次被重复通知。
	claim, err := s.db.ExecContext(ctx, `update orchestration_batches set completion_notified_at=? where id=? and completion_notified_at is null and exists(select 1 from task_orchestration_jobs where batch_id=?) and not exists(select 1 from task_orchestration_jobs job where job.batch_id=? and (exists(select 1 from task_runs active where active.task_id=job.task_id and active.status in ('queued','running')) or (job.status in ('queued','paused','preparing','implementing','checking') and not exists(select 1 from task_runs succeeded where succeeded.task_id=job.task_id and succeeded.status='succeeded'))))`, now, batchID, batchID, batchID)
	if err != nil {
		return
	}
	claimed, err := claim.RowsAffected()
	if err != nil || claimed != 1 {
		return
	}
	body := "项目「" + projectName + "」的本次任务已全部完成"
	if needsAction > 0 {
		body = "项目「" + projectName + "」的本次任务已结束，有任务需要处理"
	}
	payload, _ := json.Marshal(map[string]any{
		"projectId": projectID, "projectName": projectName, "batchId": batchID,
		"batchName": batchName, "summary": body, "conversationId": conversationID,
	})
	// Keep the event identity stable across a retry. A transient relay failure
	// must not permanently suppress the notification.
	if err := s.broadcastConversationEventWithError(Event{ID: "orchestration-batch-completed:" + batchID, ConversationID: conversationID, Type: "project.batch_completed", Payload: payload, CreatedAt: now}); err != nil {
		// Keep the batch retryable when the durable mobile relay could not be
		// written. A later terminal-state check can retry it; the stable event ID
		// makes that retry idempotent.
		_, _ = s.db.ExecContext(ctx, `update orchestration_batches set completion_notified_at=null where id=? and completion_notified_at is not null`, batchID)
		return
	}
}

func (s *Server) notifyCompletedOrchestrationBatchForTask(taskID string) {
	var batchID, projectID, conversationID string
	if err := s.db.QueryRowContext(s.runtimeCtx, `select coalesce(job.batch_id,''),coalesce(job.project_id,''),coalesce((select tr.conversation_id from task_runs tr where tr.task_id=job.task_id order by tr.created_at desc,tr.id desc limit 1),'') from task_orchestration_jobs job where job.task_id=?`, taskID).Scan(&batchID, &projectID, &conversationID); err != nil {
		return
	}
	s.notifyCompletedOrchestrationBatchByID(batchID, projectID, conversationID)
}
func (s *Server) stopRun(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "runID")
	var conversationID string
	if err := s.db.QueryRowContext(r.Context(), `select conversation_id from runs where id=?`, id).Scan(&conversationID); err == nil && s.isOrchestrationConversation(r.Context(), conversationID) {
		writeError(w, http.StatusConflict, errOrchestrationStopRestricted)
		return
	}
	force := r.URL.Query().Get("force") == "true"

	if err := rejectActiveSupervisionConversation(r.Context(), s.db, conversationID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	started := time.Now()
	status, code, err := s.stopRunByID(r.Context(), id, force)
	elapsed := time.Since(started).Round(time.Millisecond)
	if err != nil {
		log.Printf("[stop] run=%s conversation=%s force=%t code=%d elapsed=%s error=%v", id, conversationID, force, code, elapsed, err)
		writeError(w, code, err)
		return
	}
	log.Printf("[stop] run=%s conversation=%s force=%t status=%s elapsed=%s", id, conversationID, force, status, elapsed)
	writeJSON(w, code, map[string]string{"status": status})
}

// stopConversationRuns 是**手机端**的停止入口（`POST /api/conversations/{conversationID}/stop`，
// 经中继的 conversation.stop op 抵达）：停掉这条会话当前在跑的那一轮。
//
// 它按会话停，与桌面端按 run 停（stopRun）是两件事，不是同一个端点的两份：
// 桌面端手里有 run id，手机端没有 —— 它只有"这条会话在跑"这一个判据（会话状态 + 实时事件）。
// 让手机端自己维护 run 生命周期，等于把链路里最容易做错的一段搬到最不容易测的一侧。
//
// 除此之外全部复用 stopRunByID 的语义：编排会话拒绝、`active_runs_present` 那条
// "还有排队中的请求，不能单独停这一个"、force 走 forceStopConversationRuns ——
// 手机端因此拿到与桌面端逐字相同的分支码，而不是一份自己猜出来的行为。
//
// 没有活跃的一轮时返回 `{"status":"idle"}`（200）而不是 404/409：这是一次幂等的空操作，
// 而"按下停止"与"那一轮恰好自己跑完"是常态竞态，报错等于把"其实已经停了"说成失败。
//
// 但**会话本身不存在**仍然是 404（与 getConversation / clearConversation 那一族一致）。
// 少了这道判据，一个已经被删掉的会话 id 会拿到 `200 {"status":"idle"}` —— 那是把
// "这条会话没了"说成"它现在没在跑"，用户会一直等一个不存在的会话。
func (s *Server) stopConversationRuns(w http.ResponseWriter, r *http.Request) {
	conversationID := strings.TrimSpace(chi.URLParam(r, "conversationID"))
	if conversationID == "" {
		writeError(w, http.StatusBadRequest, errors.New("conversationID is required"))
		return
	}
	var exists bool
	if err := s.db.QueryRowContext(r.Context(), `select exists(select 1 from conversations where id=?)`, conversationID).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !exists {
		writeError(w, http.StatusNotFound, errors.New("conversation not found"))
		return
	}
	if s.isOrchestrationConversation(r.Context(), conversationID) {
		writeError(w, http.StatusConflict, errOrchestrationStopRestricted)
		return
	}

	if err := rejectActiveSupervisionConversation(r.Context(), s.db, conversationID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	runID, found, err := s.activeRunIDForConversation(r.Context(), conversationID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !found {
		writeJSON(w, http.StatusOK, map[string]string{"status": "idle"})
		return
	}
	force := r.URL.Query().Get("force") == "true"
	started := time.Now()
	status, code, err := s.stopRunByID(r.Context(), runID, force)
	elapsed := time.Since(started).Round(time.Millisecond)
	if err != nil {
		log.Printf("[stop] conversation=%s run=%s force=%t code=%d elapsed=%s error=%v", conversationID, runID, force, code, elapsed, err)
		writeError(w, code, err)
		return
	}
	log.Printf("[stop] conversation=%s run=%s force=%t status=%s elapsed=%s", conversationID, runID, force, status, elapsed)
	writeJSON(w, code, map[string]string{"status": status})
}

func (s *Server) stopRunByID(ctx context.Context, id string, force bool) (string, int, error) {
	// A completed execution may still own its checkpoint, or share a persistent
	// session with a newer turn. A late stop must not cancel either of them.
	if status, code, err := s.completedRunStopResult(ctx, id); code != 0 {
		return status, code, err
	}
	if force {
		return s.forceStopConversationRuns(ctx, id)
	}
	// 排队中的非流式回合**还没有 cancel 函数**：它在 nonStreamingLaunches 里等前一轮结束，
	// 由 startNextNonStreamingRun 拉起。少了这一段，下面按 cancels / sessions 一定找不到它，
	// 最后落进"按 DB 状态原样返回"的兜底 —— 那一支会把 queued 当成"这一轮本来就没在跑"：
	// 桌面端据此收掉停止键，手机端提示"停不下来"，而它仍会在队列里照常开始。用户看到的就是
	// "点了停止，AI 还在跑，连点几次都没用"。
	//
	// 判据与流式会话那条一致：会话里还有别的活跃回合时，单独停这一条只会让用户以为停住了，
	// 返回 active_runs_present 交给调用方走"强制停止"（一次停掉整条会话）；只有它是唯一活跃
	// 回合时，才把它从队列里摘掉并直接收尾。
	s.mu.Lock()
	queuedLaunch, queuedLaunchFound := s.nonStreamingLaunches[id]
	s.mu.Unlock()
	if queuedLaunchFound {
		otherActive, err := s.otherActiveRunExists(ctx, queuedLaunch.conversation.ID, id)
		if err != nil {
			return "", http.StatusInternalServerError, err
		}
		if otherActive {
			return "", http.StatusConflict, errActiveRunsPresent
		}
		s.mu.Lock()
		// 查询与摘除之间可能已被 startNextNonStreamingRun 拉起：它同样在 s.mu 下把这一条
		// 移出 nonStreamingLaunches 并登记 cancels。以"此刻还在队列里"为准，让位给常规路径。
		_, stillQueued := s.nonStreamingLaunches[id]
		if stillQueued {
			delete(s.nonStreamingLaunches, id)
		}
		s.mu.Unlock()
		if stillQueued {
			s.resolveRunApprovals(id, "deny")
			s.finishRun(id, queuedLaunch.conversation.ID, "stopped", errQueuedRunStopped)
			return "stopping", http.StatusAccepted, nil
		}
	}
	s.mu.Lock()
	cancel, ok := s.cancels[id]
	conversationID := s.runContexts[id]
	session := s.sessions[conversationID]
	setup := s.streamingSetups[id]
	setupStop := setup != nil
	var setupAgent AgentSession
	if setupStop {
		setup.cancelled = true
		if setup.ownsSession && session == setup.session {
			session.markStopping()
			setupAgent = session.agent
		}
	}
	s.mu.Unlock()
	if setupStop {
		// 先挂兜底再发 Stop：SSH 的 Stop 是一次远端信号，连接半死时会阻塞很久，
		// 顺序反过来会让"15 秒兜底"在这个分支上永远挂不上。
		s.armStopDeadline(id, conversationID)
		if ok {
			cancel()
		}
		if setupAgent != nil {
			setupAgent.Stop()
		}
		s.resolveRunApprovals(id, "deny")
		return "stopping", http.StatusAccepted, nil
	}
	if session != nil {
		s.streamMu.Lock()
		defer s.streamMu.Unlock()
		if status, code, err := s.completedRunStopResult(ctx, id); code != 0 {
			return status, code, err
		}
		s.mu.Lock()
		session = s.sessions[conversationID]
		s.mu.Unlock()
		if session == nil {
			return "", http.StatusConflict, errors.New("streaming session is no longer active")
		}
		if err := s.ensureStreamingStopIsIsolated(ctx, conversationID, id); err != nil {
			return "", http.StatusConflict, err
		}
		s.mu.Lock()
		if s.sessions[conversationID] == session {
			session.markStopping()
		}
		s.mu.Unlock()
		// 同 setup 分支：先挂兜底，再发可能阻塞的 Stop。
		s.armStopDeadline(id, conversationID)
		session.agent.Stop()
		s.resolveRunApprovals(id, "deny")
		return "stopping", http.StatusAccepted, nil
	}
	if !ok {
		var status, queuedConversationID string
		err := s.db.QueryRowContext(ctx, `select status,conversation_id from runs where id=?`, id).Scan(&status, &queuedConversationID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", http.StatusNotFound, errors.New("run not found")
		}
		if err != nil {
			return "", http.StatusInternalServerError, err
		}
		s.mu.Lock()
		session = s.sessions[queuedConversationID]
		s.mu.Unlock()
		if session != nil {
			s.streamMu.Lock()
			defer s.streamMu.Unlock()
			if status, code, err := s.completedRunStopResult(ctx, id); code != 0 {
				return status, code, err
			}
			s.mu.Lock()
			session = s.sessions[queuedConversationID]
			s.mu.Unlock()
			if session == nil {
				return "", http.StatusConflict, errors.New("streaming session is no longer active")
			}
			if err := s.ensureStreamingStopIsIsolated(ctx, queuedConversationID, id); err != nil {
				return "", http.StatusConflict, err
			}
			s.mu.Lock()
			if s.sessions[queuedConversationID] == session {
				session.markStopping()
			}
			s.mu.Unlock()
			s.armStopDeadline(id, queuedConversationID)
			session.agent.Stop()
			s.resolveRunApprovals(id, "deny")
			return "stopping", http.StatusAccepted, nil
		}
		if status == "queued" {
			// 队列里已经没有它的发射记录（既不在 nonStreamingLaunches，也没有活跃会话）：
			// 这一条在本实例里永远不会被拉起（例如控制服务重启后残留的队列行）。停在它上面
			// 不能把 queued 当成"没在跑"回给调用方 —— 按 stopped 收尾才是用户按下的那个意思。
			s.resolveRunApprovals(id, "deny")
			s.finishRun(id, queuedConversationID, "stopped", errQueuedRunStopped)
			// 停止与准入并发时，startMessage 可能在"查不到 launch"之后才把记录登记进来；
			// 这里再删一次，缩小泄漏窗口（startMessage 自己的二次校验负责另一侧）。
			s.mu.Lock()
			delete(s.nonStreamingLaunches, id)
			s.mu.Unlock()
			return "stopping", http.StatusAccepted, nil
		}
		if status != "running" {
			return status, http.StatusOK, nil
		}
		return "", http.StatusConflict, errors.New("run is not controlled by this service instance")
	}
	s.armStopDeadline(id, conversationID)
	cancel()
	s.resolveRunApprovals(id, "deny")
	return "stopping", http.StatusAccepted, nil
}

// completedRunStopResult returns code zero only while the requested run is
// active. Call again after waiting for streamMu: admission may have advanced
// to another turn while the stop request was waiting for the lock. Holding
// streamMu then prevents new streaming admission until the stop is issued.
func (s *Server) completedRunStopResult(ctx context.Context, runID string) (string, int, error) {
	var status string
	err := s.db.QueryRowContext(ctx, `select status from runs where id=?`, runID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", http.StatusNotFound, errors.New("run not found")
	}
	if err != nil {
		return "", http.StatusInternalServerError, err
	}
	if status != "queued" && status != "running" {
		return status, http.StatusOK, nil
	}
	return "", 0, nil
}

// runStopDeadline 是"停止已受理"到"必须给出终态"之间的上限。
//
// 202 只代表停止请求被接受，真正的终态由终结事件或进程退出决定。只要其中一个环节没收敛
// （后裔进程占着 stdout、Run 永远不返回、远端进程杀不掉……），运行就会永久停在 running：
// 桌面端的停止键停在"再次停止"、手机端停在"停止中"，用户点多少次都没用，而且因为请求本身
// 是成功的，界面连一句错误都不会有。这里的上界保证即使清理链路失灵，运行也会在 15 秒内
// 进入 stopped 并广播出去；它只兜底，正常停止（秒级）根本走不到。
const runStopDeadline = 15 * time.Second

// errStopDeadline 是停止兜底触发时写进 run.stopped 事件的原因。
var errStopDeadline = errors.New("停止未在限定时间内完成，已强制结束该轮")

// armStopDeadline 给一轮已受理的停止挂兜底计时器。同一轮只挂一次：用户连点"再次停止"
// 不应该把上限一直往后推，否则又变回"永远在等"。
func (s *Server) armStopDeadline(runID, conversationID string) {
	s.armStopDeadlineWithin(runID, conversationID, runStopDeadline)
}

// armStopDeadlineWithin 是可注入上限的版本，单独拆出来只为让测试能用毫秒级验证
// "到点一定收尾"，生产代码不读可变的全局变量。
func (s *Server) armStopDeadlineWithin(runID, conversationID string, grace time.Duration) {
	if runID == "" {
		return
	}
	s.mu.Lock()
	if s.stopDeadlines == nil {
		s.stopDeadlines = map[string]*time.Timer{}
	}
	if _, exists := s.stopDeadlines[runID]; exists {
		s.mu.Unlock()
		return
	}
	s.stopDeadlines[runID] = time.AfterFunc(grace, func() { s.forceStopDeadline(runID, conversationID, grace) })
	s.mu.Unlock()
}

// disarmStopDeadline 由 finishRun 调用：正常路径先到终态时把兜底计时器摘掉。
func (s *Server) disarmStopDeadline(runID string) {
	s.mu.Lock()
	if timer := s.stopDeadlines[runID]; timer != nil {
		timer.Stop()
		delete(s.stopDeadlines, runID)
	}
	s.mu.Unlock()
}

// forceStopDeadline 在停止上界到点、而运行仍未进终态时强行收尾。
//
// 先按 DB 状态再确认一次：正常路径可能恰好在计时器触发前完成终态，那时这里必须什么都不做
// （finishRun 自身也会用 status in ('queued','running') 做最后一道幂等保护）。
func (s *Server) forceStopDeadline(runID, conversationID string, grace time.Duration) {
	s.mu.Lock()
	delete(s.stopDeadlines, runID)
	s.mu.Unlock()

	var status, storedConversationID string
	if err := s.db.QueryRowContext(s.runtimeCtx, "select status,coalesce(conversation_id,'') from runs where id=?", runID).Scan(&status, &storedConversationID); err != nil {
		return
	}
	if status != "queued" && status != "running" {
		return
	}
	if storedConversationID != "" {
		conversationID = storedConversationID
	}
	// 标记"这是兜底强收的回合"：它的进程可能还活着，禁止同一会话在此期间起新一轮。
	s.mu.Lock()
	if s.forcedStopRuns == nil {
		s.forcedStopRuns = map[string]string{}
	}
	s.forcedStopRuns[runID] = conversationID
	s.mu.Unlock()
	s.mu.Lock()
	session := s.sessions[conversationID]
	cancel := s.cancels[runID]
	// 只停**仍拥有这一轮**的会话：上一轮结束后同一条会话可能已经被新会话替换，
	// 盲目 Stop 会杀掉用户刚发起的新一轮。
	if session != nil {
		if _, owns := session.runIDs[runID]; !owns {
			session = nil
		}
	}
	s.mu.Unlock()
	log.Printf("[stop] run %s: no terminal state %s after the stop request; force-finalizing as stopped (the agent process may still be alive)", runID, grace.Round(time.Millisecond))
	// 非流式回合不在 sessions 里：补一次 cancel（通常停止入口已经调过，幂等），
	// 否则兜底只剩下"改状态"，连最后一次取消都没发。
	if cancel != nil {
		cancel()
	}
	if session != nil && session.agent != nil {
		s.mu.Lock()
		// Cancellation and scheduling can let the old turn finish after the
		// first ownership check. Recheck under the same lock as markStopping,
		// so a late deadline cannot retire a session now serving another turn.
		if _, owns := session.runIDs[runID]; !owns {
			session = nil
		} else if s.sessions[conversationID] == session {
			session.markStopping()
		}
		s.mu.Unlock()
		// 兜底路径里 Stop 必须是异步的：SSH 的 Stop 要发一次远端信号，连接半死时
		// 会阻塞很久，同步等它就等于让"15 秒兜底"自己也被卡住。终态先落库、UI 先收敛，
		// 进程回收尽力而为。
		if session != nil {
			go session.agent.Stop()
		}
	}
	s.resolveRunApprovals(runID, "deny")
	s.finishRun(runID, conversationID, "stopped", errStopDeadline)
	// 没有 runContexts 且没有正在退役的会话，说明进程已经收尾（或本来就是排队的回合）：
	// 标记没必要留着。会话还在 stopping 时必须保留，否则新回合会在旧进程可能还活着时进来。
	s.mu.Lock()
	if _, active := s.runContexts[runID]; !active {
		if session := s.sessions[conversationID]; session == nil || !session.stopping {
			delete(s.forcedStopRuns, runID)
		}
	}
	s.mu.Unlock()
}

// finishRetryLimit / finishRetryDelay 是终态落库失败后的短重试：SQLite busy、磁盘瞬断
// 这类错误通常几秒内恢复；重试成功后才会广播 run.<status> 并释放工作区。
const (
	finishRetryLimit = 3
	finishRetryDelay = 2 * time.Second
)

// scheduleFinishRetry 在 finishRun 事务失败时排一次重试；同一 run 最多 3 次。
func (s *Server) scheduleFinishRetry(runID, conversationID, status string, runErr error) {
	s.mu.Lock()
	if s.finishRetries == nil {
		s.finishRetries = map[string]int{}
	}
	attempt := s.finishRetries[runID]
	if attempt >= finishRetryLimit {
		delete(s.finishRetries, runID)
		s.mu.Unlock()
		log.Printf("[run] finalize %s gave up after %d retries; the run may stay running until the next stop or restart", runID, attempt)
		return
	}
	s.finishRetries[runID] = attempt + 1
	s.mu.Unlock()
	time.AfterFunc(finishRetryDelay, func() { s.finishRun(runID, conversationID, status, runErr) })
}

// clearFinishRetry 在终态确认后清理重试计数和强制停止时留下的排队状态。
func (s *Server) clearFinishRetry(runID string) {
	s.mu.Lock()
	delete(s.finishRetries, runID)
	delete(s.stoppingQueuedRuns, runID)
	delete(s.nonStreamingLaunches, runID)
	s.mu.Unlock()
}

// forceStopConversationRuns stops every active turn for the requested run's
// conversation. A streaming agent owns a single process for its queued turns,
// so stopping only the selected run would otherwise leave that process and its
// queued work active.
func (s *Server) forceStopConversationRuns(ctx context.Context, requestedRunID string) (string, int, error) {
	var conversationID, requestedStatus string
	err := s.db.QueryRowContext(ctx, `select conversation_id,status from runs where id=?`, requestedRunID).Scan(&conversationID, &requestedStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return "", http.StatusNotFound, errors.New("run not found")
	}
	if err != nil {
		return "", http.StatusInternalServerError, err
	}
	if requestedStatus != "queued" && requestedStatus != "running" {
		return requestedStatus, http.StatusOK, nil
	}

	// Serialize with streaming admission before collecting active runs. This
	// prevents a new queued turn from escaping the force-stop snapshot.
	s.streamMu.Lock()
	defer s.streamMu.Unlock()

	// Match queue admission's mu -> DB order. Keeping mu through the stop
	// snapshot and queue claim prevents a queued run from starting between them.
	s.mu.Lock()
	muLocked := true
	defer func() {
		if muLocked {
			s.mu.Unlock()
		}
	}()

	// Read the target and the stop set from one DB snapshot. Non-streaming
	// turns do not take streamMu and can advance while we wait for the DB.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", http.StatusInternalServerError, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `select status from runs where id=?`, requestedRunID).Scan(&requestedStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return "", http.StatusNotFound, errors.New("run not found")
	}
	if err != nil {
		return "", http.StatusInternalServerError, err
	}
	if requestedStatus != "queued" && requestedStatus != "running" {
		return requestedStatus, http.StatusOK, nil
	}

	type activeRun struct {
		id     string
		status string
	}
	rows, err := tx.QueryContext(ctx, `select id,status from runs where conversation_id=? and status in ('queued','running')`, conversationID)
	if err != nil {
		return "", http.StatusInternalServerError, err
	}
	activeRuns := []activeRun{}
	for rows.Next() {
		var run activeRun
		if err := rows.Scan(&run.id, &run.status); err != nil {
			rows.Close()
			return "", http.StatusInternalServerError, err
		}
		activeRuns = append(activeRuns, run)
	}
	if err := rows.Close(); err != nil {
		return "", http.StatusInternalServerError, err
	}
	if err := rows.Err(); err != nil {
		return "", http.StatusInternalServerError, err
	}
	if err := tx.Commit(); err != nil {
		return "", http.StatusInternalServerError, err
	}

	cancels := make([]context.CancelFunc, 0, len(activeRuns))
	var session AgentSession
	if activeSession := s.sessions[conversationID]; activeSession != nil {
		activeSession.markStopping()
		session = activeSession.agent
	}
	for _, run := range activeRuns {
		if cancel := s.cancels[run.id]; cancel != nil {
			cancels = append(cancels, cancel)
		}
		if run.status == "queued" {
			if s.stoppingQueuedRuns == nil {
				s.stoppingQueuedRuns = make(map[string]struct{})
			}
			s.stoppingQueuedRuns[run.id] = struct{}{}
			delete(s.nonStreamingLaunches, run.id)
		}
	}
	s.mu.Unlock()
	muLocked = false

	// 先给每条活跃回合挂兜底，再执行可能阻塞的取消/Stop：强制停止也必须有界。
	for _, run := range activeRuns {
		s.armStopDeadline(run.id, conversationID)
	}
	for _, cancel := range cancels {
		cancel()
	}
	if session != nil {
		session.Stop()
	}
	for _, run := range activeRuns {
		// 所有 queued 回合都不可能有进程在跑：有 launch 记录的已经摘掉，没记录的
		// （例如重启残留）也永远不会被拉起。强制停止必须把两类一起收尾，不能只处理
		// 有 launch 记录的那一类、让另一类在界面上继续显示排队 15 秒。
		if run.status == "queued" {
			s.finishRun(run.id, conversationID, "stopped", errQueuedRunStopped)
		}
	}
	for _, run := range activeRuns {
		s.resolveRunApprovals(run.id, "deny")
	}
	return "stopping", http.StatusAccepted, nil
}

// errActiveRunsPresent 是"这个会话还有排队/运行中的任务，不能单独停这一个"的哨兵。
//
// httpErrorCode 靠它给出稳定错误码 active_runs_present，客户端据此分支。判据必须是错误
// 类型而不是英文原文：原先那里比的是 err.Error() 的整串，把文案翻成中文的那一刻，
// 码会**静默**变空串，而调用方只是少了分支、不会报错。errNotSQLiteDatabase 是同型的先例。
var errActiveRunsPresent = errors.New("当前会话还有排队或运行中的任务，暂时无法单独停止此任务。")

// errQueuedRunStopped 是"这一轮还在队列里、被用户直接停掉"时写进运行记录的原因。
// 它只在 run.stopped 事件的 error 字段里出现；中文原文与其它停止原因同型。
var errQueuedRunStopped = errors.New("排队中的任务已停止")

// errOrchestrationStopRestricted 是"这条对话由自动编排接管，不能在这里停"的哨兵。
//
// 抽成哨兵而不是两处各写一句英文：按 run 停（stopRun）与按会话停（stopConversationRuns）
// 撞的是同一件事，文案与状态码必须只留一份解释。原文留在英文是因为它同时是
// localizedErrorText 翻译表的键（表按原文精确匹配），改一个字就会退回"未翻译"那条路。
var errOrchestrationStopRestricted = errors.New("stop automatic orchestration from the orchestration controls")

// activeRunIDForConversation 取这条会话当前**活跃的那一轮**。
//
// 「活跃」在这里只有一个定义：runs 里 status 为 queued/running 的那一批，按创建时间取最新。
// 取最新而不是最旧，是因为一个会话的 AI 进程会把后来的消息接成排队回合（见
// forceStopConversationRuns 的说明），于是"用户刚发的那条"才是他按下停止时想停的东西；
// 而只有一个活跃 run 时，最新与最旧是同一行，两种取法没有差别。
func (s *Server) activeRunIDForConversation(ctx context.Context, conversationID string) (string, bool, error) {
	var runID string
	err := s.db.QueryRowContext(ctx, `select id from runs where conversation_id=? and status in ('queued','running') order by created_at desc limit 1`, conversationID).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return runID, true, nil
}

// otherActiveRunExists 报告这条会话里除 runID 之外是否还有排队/运行中的回合。
//
// 停止的判据只该有一份：一条会话的 AI 进程会把后来的消息接成排队回合，所以"单独停这一条"
// 在还有别的回合时并不能让会话真正停下来。流式会话（ensureStreamingStopIsIsolated）与
// 排队中的非流式回合（stopRunByID）必须给出同一个答复：active_runs_present，让调用方
// 走强制停止。
func (s *Server) otherActiveRunExists(ctx context.Context, conversationID, runID string) (bool, error) {
	var otherActive bool
	if err := s.db.QueryRowContext(ctx, `select exists(select 1 from runs where conversation_id=? and id<>? and status in ('queued','running'))`, conversationID, runID).Scan(&otherActive); err != nil {
		return false, err
	}
	return otherActive, nil
}

func (s *Server) ensureStreamingStopIsIsolated(ctx context.Context, conversationID, runID string) error {
	otherActive, err := s.otherActiveRunExists(ctx, conversationID, runID)
	if err != nil {
		return err
	}
	if otherActive {
		return errActiveRunsPresent
	}
	return nil
}

func (s *Server) waitForApproval(w http.ResponseWriter, r *http.Request) {
	runID := r.Header.Get("X-Auto-Run-ID")
	conversationID := r.Header.Get("X-Auto-Conversation-ID")
	token := r.Header.Get("X-Auto-Approval-Token")
	if token == "" || (runID == "" && conversationID == "") {
		writeError(w, http.StatusUnauthorized, errors.New("approval credentials are required"))
		return
	}
	var input struct {
		HookEventName string          `json:"hook_event_name"`
		ToolName      string          `json:"tool_name"`
		ToolInput     json.RawMessage `json:"tool_input"`
		ToolUseID     string          `json:"tool_use_id"`
		ToolResponse  json.RawMessage `json:"tool_response"`
	}
	if !decode(w, r, &input) {
		return
	}
	// 审批通道同时服务 Bash 与 MCP 工具（mcp__ 前缀）。MCP 工具若不命中审批 hook 就
	// 会在 -p 非交互下被直接拒绝，因此这一放开是 MCP 功能能否跑通的前提，而非加固。
	// 其余工具名仍被拒绝，避免校验被放得过宽。见 docs/34 §8。
	if !isApprovableToolName(input.ToolName) || len(input.ToolInput) == 0 {
		writeError(w, http.StatusBadRequest, errors.New("only Bash and MCP tool approvals are supported"))
		return
	}
	approvalID := uuid.NewString()
	waiter := &approvalWaiter{runID: runID, decision: make(chan string, 1)}
	s.mu.Lock()
	if conversationID != "" {
		session := s.sessions[conversationID]
		if session == nil || session.approvalToken != token || session.activeRunID == "" {
			s.mu.Unlock()
			writeError(w, http.StatusUnauthorized, errors.New("approval session is not active"))
			return
		}
		runID = session.activeRunID
		waiter.runID = runID
	} else {
		if s.runTokens[runID] != token {
			s.mu.Unlock()
			writeError(w, http.StatusUnauthorized, errors.New("approval run is not active"))
			return
		}
		var active bool
		conversationID, active = s.runContexts[runID]
		if !active {
			s.mu.Unlock()
			writeError(w, http.StatusNotFound, errors.New("run not found"))
			return
		}
	}
	// 会话内提问是平台自己的工具，不是用户的动作：它必须直接放行，否则会先弹一次
	// "允许执行这条命令"，用户点完还要再答一次问题。也不写审计 —— 它不是真实工具调用。
	if input.ToolName == interactionApprovalToolName() {
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":            "PreToolUse",
				"permissionDecision":       "allow",
				"permissionDecisionReason": "会话内提问通道，无需审批。",
			},
		})
		return
	}
	// PostToolUse 复用同一条 hook 命令（见 mcpApprovalHooksSettingsJSON）：它只用于回填
	// 调用审计的执行结果，不需要等待裁决，记录后立即返回空对象。
	if input.HookEventName == "PostToolUse" {
		s.mu.Unlock()
		status, detail := mcpToolResultStatus(input.ToolResponse)
		s.recordMCPCallFinish(r.Context(), conversationID, runID, input.ToolUseID, input.ToolName, status, detail)
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	// 自动放行白名单：命中即直接返回 allow，不产生 pending 事件、不弹审批。
	// 必须在 hook handler 内判定——PreToolUse hook 是权限评估第 1 步且总会触发，
	// 写在 settings.permissions.allow 里的规则永远轮不到（见 docs/34 §8.4）。
	if patterns := s.runMCPAutoApprove(conversationID); mcpAutoApproveAllows(patterns, input.ToolName, input.ToolInput) {
		s.mu.Unlock()
		// 自动放行同样是一次真实调用，一并计入审计（decision=auto_allow）。
		s.recordMCPCallStart(r.Context(), conversationID, runID, input.ToolUseID, input.ToolName, "auto_allow", input.ToolInput)
		writeJSON(w, http.StatusOK, map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":            "PreToolUse",
				"permissionDecision":       "allow",
				"permissionDecisionReason": "工具调用已命中自动放行白名单（由项目操作者配置）。",
			},
		})
		return
	}
	waiter.conversationID = conversationID
	s.approvals[approvalID] = waiter
	s.mu.Unlock()

	// 参数经上限截断后再落事件：MCP 工具参数可能极大（如整份文件内容），原样写入会话
	// 事件会撑大数据库并拖慢前端。command 键保留原文，前端靠它锚定审批横幅（docs/34 §9）。
	truncatedInput := truncateApprovalToolInput(input.ToolInput)
	pending := map[string]any{"approvalId": approvalID, "status": "pending", "toolName": input.ToolName, "toolInput": truncatedInput, "toolUseId": input.ToolUseID}
	s.appendEvent(runID, conversationID, "approval.pending", mustJSON(pending))
	// 窗口缩在托盘里时，会话事件到不了人眼前。通知中心和系统弹窗走这一条。
	s.notifyApprovalPending(conversationID, approvalID, input.ToolName, truncatedInput)
	decision := "deny"
	// auditDecision 记录「为什么是这个结果」：用户裁决 / 客户端断开 / 超时。
	auditDecision := "timeout"
	select {
	case decision = <-waiter.decision:
		auditDecision = decision
	case <-r.Context().Done():
		auditDecision = "aborted"
	case <-time.After(5 * time.Minute):
		auditDecision = "timeout"
	}
	s.mu.Lock()
	delete(s.approvals, approvalID)
	s.mu.Unlock()
	s.dismissApprovalNotification(approvalID)
	s.recordMCPCallStart(r.Context(), conversationID, runID, input.ToolUseID, input.ToolName, auditDecision, input.ToolInput)
	result := map[string]any{"approvalId": approvalID, "status": decision, "toolName": input.ToolName, "toolInput": truncateApprovalToolInput(input.ToolInput), "toolUseId": input.ToolUseID}
	s.appendEvent(runID, conversationID, "approval."+decision, mustJSON(result))
	reason := "Command " + decision + " by the project operator."
	if strings.HasPrefix(input.ToolName, "mcp__") {
		reason = "MCP tool call " + decision + " by the project operator."
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       decision,
			"permissionDecisionReason": reason,
		},
	})
}

func (s *Server) resolveApproval(w http.ResponseWriter, r *http.Request) {
	approvalID := chi.URLParam(r, "approvalID")
	var input struct {
		Decision string `json:"decision"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Decision != "allow" && input.Decision != "deny" {
		writeError(w, http.StatusBadRequest, errors.New("decision must be allow or deny"))
		return
	}
	s.mu.Lock()
	waiter, ok := s.approvals[approvalID]
	if ok {
		delete(s.approvals, approvalID)
	}
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("pending approval not found"))
		return
	}
	waiter.decision <- input.Decision
	writeJSON(w, http.StatusAccepted, map[string]string{"status": input.Decision})
}

// resolveRunApprovals 同时取消该 run 名下所有待答提问。
//
// 两件事故意绑在同一个函数里：run 收尾的调用点有十来个，分成两个必须成对调用的
// 函数，迟早有一条路径只写了其中一个 —— 表现是 run 已经结束、卡片还在"等待你的
// 回答"。提问的等待预算比审批的 5 分钟长，漏一次就会挂很久。
func (s *Server) resolveRunApprovals(runID, decision string) {
	s.resolveRunAsks(runID)
	s.mu.Lock()
	waiters := make([]*approvalWaiter, 0)
	for approvalID, waiter := range s.approvals {
		if waiter.runID == runID {
			delete(s.approvals, approvalID)
			waiters = append(waiters, waiter)
		}
	}
	s.mu.Unlock()
	for _, waiter := range waiters {
		select {
		case waiter.decision <- decision:
		default:
		}
	}
}

// hasLiveSession 报告这条会话是否已有常驻原生进程。用于决定要不要给界面播报
// "正在恢复会话上下文"：常驻进程还在时这一轮只是往 stdin 写一行，几毫秒就开始，
// 再闪一条阶段提示纯属噪音。调用方必须已持 streamMu（sessions 的增删遵守
// streamMu → s.mu 的同一顺序）。
func (s *Server) hasLiveSession(conversationID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	session := s.sessions[conversationID]
	return session != nil && !session.stopping
}

// announceSessionStarting 在真正拉起原生 CLI 之前落一条状态事件。
//
// 为什么需要它：流式会话的启动 = 起进程 + 让 CLI 载入 --resume 历史。大会话在这段
// 时间里一条事件都不会产生（真机实测 7.6 MB / 3745 行要 30~60 秒），界面只能显示
// 笼统的"正在处理任务"，用户无从判断是慢还是卡死。这条事件让时间线与状态条能说出
// "正在恢复会话上下文"，并带上历史条数 —— 用户据此决定该等还是该开新会话。
//
// 历史条数只统计主消息（parent_tool_use_id 为空），与远端快照口径一致；查询走
// messages(conversation_id, created_at) 索引，代价与"列一次会话"同级。
// 只统计 resume 场景：新会话没有历史可载入，报 0 会让提示语自相矛盾。
func (s *Server) announceSessionStarting(runID, conversationID string, resume bool) {
	history := 0
	if resume {
		_ = s.db.QueryRowContext(s.runtimeCtx, `select count(*) from messages where conversation_id=? and parent_tool_use_id=''`, conversationID).Scan(&history)
	}
	s.appendEvent(runID, conversationID, "system", mustJSON(map[string]any{
		"type":            "system",
		"subtype":         "session_starting",
		"resume":          resume,
		"historyMessages": history,
	}))
}

func (s *Server) appendEvent(runID, conversationID, typ string, payload []byte) {
	e := Event{ID: uuid.NewString(), ConversationID: conversationID, RunID: runID, Type: typ, Payload: payload, CreatedAt: time.Now().UTC()}
	// thinking_tokens are high-frequency telemetry. Keep them out of SQLite and
	// the remote outbox; usage aggregation still runs from agentRunSink.Event.
	if isThinkingTokensEvent(typ, payload) {
		data, _ := json.Marshal(e)
		s.enqueueConversationEvent(e.ConversationID, data)
		return
	}
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		log.Printf("begin persist %s event for run %s: %v", typ, runID, err)
		return
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(context.Background(), `insert into events (id,conversation_id,run_id,type,payload,created_at) values ($1,$2,$3,$4,$5,$6)`, e.ID, e.ConversationID, e.RunID, e.Type, e.Payload, e.CreatedAt); err != nil {
		log.Printf("persist %s event for run %s: %v", typ, runID, err)
		return
	}
	relayed := false
	if s.remoteRelayConfigured() {
		// 带上会话标识：手机端要按会话归属"重试中 / 上下文压缩 / 执行失败"这类状态事件。
		if err := s.enqueueRemoteEventTxWithConversation(context.Background(), tx, e.ID, "", e.RunID, e.ConversationID, e.Type, e.Payload, e.CreatedAt); err != nil {
			log.Printf("queue remote %s event for run %s: %v", typ, runID, err)
			return
		}
		relayed = true
	}
	if err := tx.Commit(); err != nil {
		log.Printf("commit persist %s event for run %s: %v", typ, runID, err)
		return
	}
	if relayed {
		// Wake again after the commit so a held long-poll sees the row on its
		// first read instead of paying the grace re-read.
		s.wakeRemoteOutbox()
	}
	data, _ := json.Marshal(e)
	s.enqueueConversationEvent(e.ConversationID, data)
}

// broadcastConversationEvent delivers an already constructed event without
// persisting it. Most events belong to a Run and use appendEvent; orchestration
// status messages deliberately have no Run, while events.run_id is required.
func (s *Server) broadcastConversationEvent(event Event) {
	_ = s.broadcastConversationEventWithError(event)
}

func (s *Server) broadcastConversationEventWithError(event Event) error {
	var relayErr error
	if err := s.enqueueRemoteEventWithConversation(context.Background(), event.ID, "", event.RunID, event.ConversationID, event.Type, event.Payload, event.CreatedAt); err != nil {
		log.Printf("queue remote %s event: %v", event.Type, err)
		relayErr = err
	}
	data, _ := json.Marshal(event)
	s.enqueueConversationEvent(event.ConversationID, data)
	return relayErr
}

// enqueueConversationEvent keeps agent output independent from WebSocket I/O.
// A slow client is removed once its bounded queue is full; it can reconnect and
// recover durable events through the conversation HTTP endpoint. That endpoint
// replays only the events a client can render, so process telemetry dropped here
// is not recovered — nothing reads it (see replayableEventsPredicate).
func (s *Server) enqueueConversationEvent(conversationID string, data []byte) {
	toClose := make([]*subscriber, 0)
	s.mu.Lock()
	for conn, sub := range s.subscribers[conversationID] {
		select {
		case sub.send <- data:
		default:
			delete(s.subscribers[conversationID], conn)
			toClose = append(toClose, sub)
		}
	}
	if len(s.subscribers[conversationID]) == 0 {
		delete(s.subscribers, conversationID)
	}
	s.mu.Unlock()
	for _, sub := range toClose {
		log.Printf("[ws] /ws/conversations/%s subscriber queue full; closing slow client", conversationID)
		go sub.closeWithStatus(websocket.CloseTryAgainLater, "client is too slow")
	}
}

func (s *Server) removeConversationSubscriber(conversationID string, sub *subscriber) {
	removed := false
	s.mu.Lock()
	if current := s.subscribers[conversationID][sub.conn]; current == sub {
		delete(s.subscribers[conversationID], sub.conn)
		if len(s.subscribers[conversationID]) == 0 {
			delete(s.subscribers, conversationID)
		}
		removed = true
	}
	s.mu.Unlock()
	if removed {
		sub.close()
		// A failed writer has already removed this subscriber from the registry.
		// Closing the transport unblocks the owning reader and heartbeat so the
		// handler cannot outlive an unreachable subscription.
		if sub.conn != nil {
			_ = sub.conn.Close()
		}
	}
}

func (s *Server) closeAllConversationSubscribers() {
	s.mu.Lock()
	all := make([]*subscriber, 0)
	for _, subscribers := range s.subscribers {
		for _, sub := range subscribers {
			all = append(all, sub)
		}
	}
	s.subscribers = map[string]map[*websocket.Conn]*subscriber{}
	s.mu.Unlock()
	var closeWG sync.WaitGroup
	closeWG.Add(len(all))
	for _, sub := range all {
		go func(sub *subscriber) {
			defer closeWG.Done()
			sub.closeWithStatus(websocket.CloseGoingAway, "server shutting down")
		}(sub)
	}
	closeWG.Wait()
}

func (s *Server) subscribe(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "conversationID")
	path := "/ws/conversations/" + id
	if !s.beginWebSocketSubscription(w) {
		return
	}
	defer s.websocketWG.Done()
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	if s.isClosing() {
		initiateWebSocketClose(conn, websocket.CloseGoingAway, "server shutting down")
		waitForWebSocketClose(conn)
		return
	}
	stopHeartbeat := startWebSocketHeartbeat(conn, path)
	sub := &subscriber{conn: conn, send: make(chan []byte, conversationSubscriberQueueSize)}
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for data := range sub.send {
			_ = conn.SetWriteDeadline(time.Now().Add(conversationWriteTimeout))
			if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
				logWebSocketDisconnect(path, err)
				s.removeConversationSubscriber(id, sub)
				return
			}
		}
	}()
	if !s.addConversationSubscriber(id, sub) {
		stopHeartbeat()
		sub.closeWithStatus(websocket.CloseGoingAway, "server shutting down")
		waitForWebSocketClose(conn)
		<-writerDone
		return
	}
	defer func() {
		stopHeartbeat()
		s.removeConversationSubscriber(id, sub)
		_ = conn.Close()
		<-writerDone
	}()
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			logWebSocketDisconnect(path, err)
			return
		}
	}
}

// addConversationSubscriber atomically checks the service lifecycle and
// records the subscription, so Server.Close either observes it or rejects it.
func (s *Server) addConversationSubscriber(conversationID string, sub *subscriber) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	if s.subscribers[conversationID] == nil {
		s.subscribers[conversationID] = map[*websocket.Conn]*subscriber{}
	}
	s.subscribers[conversationID][sub.conn] = sub
	return true
}

func (s *Server) allowedPath(path string) (string, error) {
	absolute, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(s.config.AllowedRoot)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, absolute)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return "", errors.New("path is outside the Runner allowed root")
	}
	return absolute, nil
}

// allowedPathForRunner 校验路径是否在指定 runner 的任意一个 root 下。
// 对于 wsl-local runner，root 包括 WSL Home 和 /mnt/c、/mnt/d 等 Windows 挂载点。
func (s *Server) allowedPathForRunner(path string, runnerID string) (string, error) {
	// WSL UNC 路径：filepath.EvalSymlinks 对 9P UNC 不可靠，改用字符串前缀匹配。
	if isWSLUncPath(path) {
		// roots 来自 registry 的 wsl-local meta；若启动期 WSL 探测失败导致 runner 缺失，
		// 文件/目录操作会误判"path outside allowed roots"，先按需补注册。
		if runnerID == "wsl-local" {
			s.ensureWSLRunner()
		}
		meta, ok := s.runnerRegistry.getMeta(runnerID)
		if !ok || len(meta.Roots) == 0 {
			return "", errors.New("path is outside the Runner allowed roots")
		}
		for _, root := range meta.Roots {
			if wslPathWithin(root.Path, path) {
				norm := cleanWSLUnc(path)
				return norm, nil
			}
		}
		return "", errors.New("path is outside the Runner allowed roots")
	}
	absolute, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	// 从 runner 注册表获取所有 roots
	if meta, ok := s.runnerRegistry.getMeta(runnerID); ok && len(meta.Roots) > 0 {
		for _, root := range meta.Roots {
			resolvedRoot, err := filepath.EvalSymlinks(root.Path)
			if err != nil {
				continue
			}
			relative, err := filepath.Rel(resolvedRoot, absolute)
			if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
				return absolute, nil
			}
		}
		return "", errors.New("path is outside the Runner allowed roots")
	}
	// 回退到原有 allowedPath 逻辑
	return s.allowedPath(path)
}

// gitBranch 返回给定目录当前所在的分支名。
//
// 用轻量 git symbolic-ref --short HEAD 取代全量 git status --porcelain=v2
// （后者会扫描整个工作区，对 WSL UNC / 9P 路径可达数百毫秒；前者只读 HEAD ref）。
// 三种状态的语义与原实现一致：
//   - 正常分支（含未提交首个 commit 的 unborn HEAD）：输出分支名 → (branch, true)
//   - detached HEAD：symbolic-ref 失败但仍是 git 仓库 → ("HEAD", true)
//   - 非 git 目录：symbolic-ref 失败且 rev-parse 也失败 → ("", false)
func gitBranch(ctx context.Context, path string) (string, bool) {
	backend := newLocalGitBackend()
	out, err := backend.runGit(ctx, path, "symbolic-ref", "-q", "--short", "HEAD")
	if err == nil {
		if branch := strings.TrimSpace(string(out)); branch != "" {
			return branch, true
		}
	}
	// symbolic-ref 失败：可能是 detached HEAD，也可能是非 git 目录，用 rev-parse 区分。
	if _, err := backend.runGit(ctx, path, "rev-parse", "--is-inside-work-tree"); err != nil {
		return "", false
	}
	return "HEAD", true
}
func decode(w http.ResponseWriter, r *http.Request, target any) bool {
	return decodeJSON(w, r, target, false)
}

func decodeOptional(w http.ResponseWriter, r *http.Request, target any) bool {
	return decodeJSON(w, r, target, true)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any, allowEmpty bool) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBodyBytes))
	if err := decoder.Decode(target); err != nil {
		if errors.Is(err, io.EOF) && allowEmpty {
			return true
		}
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, http.StatusRequestEntityTooLarge, errors.New("request body too large"))
		} else {
			writeError(w, http.StatusBadRequest, errors.New("invalid JSON request"))
		}
		return false
	}
	return true
}

// decodeLimited 在 decode 的基础上强制 maxJSONBodyBytes 上限，失败时按超限/格式
// 错误分别返回 413/400。invalidMessage 用于保留各接口原有的提示文案。
func decodeLimited(w http.ResponseWriter, r *http.Request, target any, invalidMessage string) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)).Decode(target); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, http.StatusRequestEntityTooLarge, errors.New("request body too large"))
		} else {
			writeError(w, http.StatusBadRequest, errors.New(invalidMessage))
		}
		return false
	}
	return true
}

// decodeOptionalLenient 用于把请求体当作可选补充信息的接口（如插件启用/禁用）：
// 格式错误按原逻辑忽略，但体积仍受 maxJSONBodyBytes 限制，超限时拒绝请求。
func decodeOptionalLenient(w http.ResponseWriter, r *http.Request, target any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)).Decode(target)
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		writeError(w, http.StatusRequestEntityTooLarge, errors.New("request body too large"))
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}
func writeError(w http.ResponseWriter, status int, err error) {
	payload := map[string]any{"error": localizedHTTPErrorText(status, err)}
	if code := httpErrorCode(err); code != "" {
		payload["code"] = code
	}
	if details := httpErrorDetails(err); len(details) > 0 {
		payload["details"] = details
	}
	writeJSON(w, status, payload)
}

// httpErrorCode provides stable client behavior without coupling it to a
// localized error message.
func httpErrorCode(err error) string {
	if errors.Is(err, errNotSQLiteDatabase) {
		return "sqlite_not_database"
	}
	var occupied *projectWorkspaceOccupiedError
	if errors.As(err, &occupied) {
		return "workspace_occupied"
	}
	if errors.Is(err, errActiveRunsPresent) {
		return "active_runs_present"
	}
	// runner 离线：这里原来没这一支，于是 git 那条路径回的是**没有 code** 的 409，
	// 而手机端的码表里列着 `runner_offline`（mobile-git-request.ts）并注释"两边都能命中"
	// —— fs_handler 与 app.go 的另一处早就在给这个码了，git 这条漏了（2026-09-29 复查）。
	// 当前没有消费方分支，但"清单里列着、实际永不命中"是那类静默失效的坑。
	var offline *runnerOfflineError
	if errors.As(err, &offline) {
		return "runner_offline"
	}
	// Git 三态：手机端按种类分支（自动重取 / 清空选择 / 提示无改动），而它隔着四跳只能
	// 拿到文案。文案会被翻译、会被改措辞，拿它当判据是静默失效（见 errGitStateChanged
	// 上方的注释）。码是加法，客户端可以码优先、文案兜底。
	switch {
	case errors.Is(err, errGitStateChanged):
		return "git_state_changed"
	case errors.Is(err, errGitPathsGone):
		return "git_paths_gone"
	case errors.Is(err, errGitNoChanges):
		return "git_no_changes"
	}
	return ""
}

func httpErrorDetails(err error) map[string]string {
	var occupied *projectWorkspaceOccupiedError
	if !errors.As(err, &occupied) {
		return nil
	}
	kind, summary := projectWorkspaceOwnerSummary(occupied.owner)
	return map[string]string{"ownerKind": kind, "ownerSummary": summary}
}

func projectWorkspaceOwnerSummary(owner string) (kind, summary string) {
	switch {
	case strings.HasPrefix(owner, "conversation:"), strings.HasPrefix(owner, "run:"):
		return "ai_run", "另一项 AI 任务正在使用项目工作区"
	case strings.HasPrefix(owner, "git:"):
		return "git_operation", "Git 操作正在使用项目工作区"
	case strings.HasPrefix(owner, "fs:"):
		return "file_operation", "文件操作正在使用项目工作区"
	case strings.HasPrefix(owner, "insight-"):
		return "insight", "项目分析正在使用项目工作区"
	case strings.HasPrefix(owner, "orchestration-"):
		return "orchestration", "自动编排正在使用项目工作区"
	case owner == projectDeleteWorkspaceOwner:
		return "project_delete", "项目正在删除，请稍后重试"
	default:
		return "unknown", "另一项项目操作正在使用工作区"
	}
}

// taskFailureFallback 是 errorText 的兜底句：一条错误没被翻译时要给用户的那句话。
//
// 它不只是文案，还是**契约**：localizedErrorText 在翻不出来时会拼成
// `taskFailureFallbackPrefix + 英文原文`，而有两处要把这层前缀剥掉——
// orchestration.go 把 task_runs.failure_reason 提升成作业 last_error 时剥一次，
// insights.go 让优化建议扫描的原因直接可见时又剥一次。
//
// 那两处原先各自硬编码了一份字面量。这里改一个字、那边不会报错，只会静默失配，
// 用户看到的就是一句多余的"请查看任务日志后重试。"前缀——所以三处必须引用同一份。
const taskFailureFallback = "任务执行失败，请查看任务日志后重试。"

// taskFailureFallbackPrefix 是上面那句在 `fallback + "：" + message` 形态里的前缀。
const taskFailureFallbackPrefix = taskFailureFallback + "："

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return localizedErrorText(err, taskFailureFallback)
}

// localizedHTTPErrorText keeps internal implementation errors out of the UI
// while preserving actionable messages that have already been localized.
func localizedHTTPErrorText(status int, err error) string {
	fallback := "操作失败，请稍后重试。"
	switch status {
	case http.StatusBadRequest:
		fallback = "请求参数无效，请检查后重试。"
	case http.StatusRequestEntityTooLarge:
		fallback = "请求内容过大，请缩小后重试。"
	case http.StatusUnauthorized:
		fallback = "未授权访问，请重新登录后重试。"
	case http.StatusForbidden:
		fallback = "没有执行此操作的权限。"
	case http.StatusNotFound:
		fallback = "请求的资源不存在或已被删除。"
	case http.StatusConflict:
		fallback = "当前操作与进行中的操作冲突，请稍后重试。"
	case http.StatusGatewayTimeout:
		fallback = "操作超时，请稍后重试。"
	case http.StatusServiceUnavailable:
		fallback = "服务暂时不可用，请稍后重试。"
	case http.StatusInternalServerError:
		fallback = "服务内部错误，请稍后重试。"
	}
	text := localizedErrorText(err, fallback)
	// localizedErrorText 对管道关闭类错误返回空（供读循环跳过 stream.error）。
	// HTTP 错误响应始终需要一条可读文案，这里回退到 fallback。
	if text == "" {
		return fallback
	}
	return text
}

func localizedErrorText(err error, fallback string) string {
	if err == nil {
		return ""
	}

	message := strings.TrimSpace(err.Error())
	if message == "" {
		return fallback
	}
	if strings.Contains(message, errTaskExecutionClaimed.Error()) {
		return "任务已由其他执行来源管理，请先结束原执行或显式移出原队列。"
	}
	// 托管基线的两类错误已经写清了原因与可执行的出路（超限、忽略目录无法核对），
	// 忽略目录的保存校验同理。它们同样以 409/400 返回，且可能经过目标协议包装，
	// 不能再套上“操作冲突”兜底句。只认稳定哨兵：哈希不匹配、目标侧其它原因等
	// 仍走正常兜底与内部错误过滤。
	for _, prefix := range []string{supervisionSnapshotLimitPrefix, supervisionIgnoredProbePrefix, supervisionIgnoreRejectPrefix} {
		if index := strings.Index(message, prefix); index >= 0 {
			return message[index:]
		}
	}
	if strings.HasPrefix(message, "project workspace is occupied") {
		return "项目工作区正被其他 AI 任务或 Git 操作占用，请等待当前操作完成后重试。"
	}
	if strings.Contains(message, "orchestration worktree is still in use") {
		return "自动编排工作区仍被进程占用。已停止任务并等待释放；请关闭仍打开该工作区的终端、编辑器或 AI CLI 后重试清理。"
	}
	if strings.Contains(message, "wait for task execution to stop before cleanup") {
		return "任务进程尚未完全退出，暂时无法清理工作区。请稍后重试；若持续出现，请停止相关 AI CLI 后重试。"
	}
	if strings.Contains(message, "close processes locking task worktree") && strings.Contains(message, "access is denied") {
		return "无法关闭占用自动编排工作区的高权限进程。请以管理员身份关闭对应程序，或以管理员身份启动 Milevia 后重试。"
	}
	if strings.Contains(message, `exec: "sh": executable file not found`) {
		return "自动编排无法执行验证命令：系统找不到 sh。请升级服务端到支持 Windows 命令解释器的版本后，恢复队列并重试。"
	}
	if strings.Contains(message, "'ls' is not recognized as an internal or external command") || strings.Contains(message, "'ls' 不是内部或外部命令") {
		return "自动编排验证命令 ls 在当前 Windows 命令解释器中不可用。请重启应用以加载 PowerShell 验证支持后，再恢复队列重试。"
	}
	if strings.Contains(message, "orchestration batch still has unfinished tasks") {
		return "该编排任务还有未结束的子任务，暂时不能删除。请先在下方子任务列表里处理它们：可移出队列的先移出，执行中的先停止；若状态显示「待合并」，则需先合并至目标分支。"
	}
	// 直接模式（直接在已有分支上跑）的错误都带这段稳定哨兵。分支名（main/master/…）
	// 会被 containsUntranslatedEnglish 判成英文，所以必须在翻译表之前单独拦住，
	// 否则用户看到的是一句被套上通用前缀的、指不到分支名的提示。
	if strings.Contains(message, "direct mode ") {
		switch {
		case strings.Contains(message, "requires the project worktree to be on"):
			return "直接模式要求项目工作区正检出计划选定的分支。请先在项目目录里切到该分支（Milevia 不会替你切换），再重试。"
		case strings.Contains(message, "requires an existing local branch"):
			return "直接模式要求目标分支已存在于本地。请先在项目目录里创建该分支，再新建编排任务。"
		case strings.Contains(message, "requires a project on the server's own runner"):
			// 派发前置检查只认服务端本机 runner（isLocalRunnerID），所以这里能提前拦住
			// 的正是"项目跑在别的运行器上"这一种（Windows 服务端上的 WSL 项目是最常见的一例）。
			// 措辞与派发期那条（下面 translations 里的 automatic orchestration …）保持一致：
			// 同一件事在建计划与派发两个时点被看到，说法不该变。
			return "直接模式只支持运行在服务端本机运行器上的项目。当前项目不在本机运行器上（例如 Windows 服务端上的 WSL 项目），请更换项目运行器后再新建编排任务。"
		case strings.Contains(message, "target branch check"):
			return "直接模式的目标分支在项目仓库中不存在。请检查分支名后重建编排任务。"
		case strings.Contains(message, "target branch is missing"):
			return "直接模式没有指定目标分支。请重新新建编排任务并选定一个已存在的分支。"
		case strings.Contains(message, "target branch is invalid"):
			return "直接模式的目标分支名不合法。请重新新建编排任务并选定一个已存在的分支。"
		case strings.Contains(message, "task ended on"):
			return "直接模式的任务结束时工作区不在计划选定的分支上（Agent 可能自行切换了分支）。请确认改动落在哪个分支上，再决定如何处理这次任务。"
		}
		return "直接模式执行失败：请确认项目工作区正检出计划选定的分支后重试。"
	}

	// 隔离工作树模式的实现守卫：Agent 一轮跑完，工作树里却没有任何改动，就没有可提交、
	// 可合并的东西。原文是英文的，任它落到通用 fallback 上会变成「请查看任务日志后重试」
	// ——没有日志可看，而且同一条任务重试必然同样失败。这里如实说明，并把用户真正该看的
	// 地方（编排对话里 Agent 的回复）指出来。用 Contains 而不是精确匹配：这条错误的调用
	// 链只有一处，但包装一次就会让精确匹配静默失效，退回原来那句误导文案。
	if strings.Contains(message, "implementation produced no changes to commit") {
		return "Agent 在实现阶段没有产生任何文件改动，本次编排没有可提交的内容。请检查任务说明是否是一条可实施的改动要求，并到编排对话中查看 Agent 的回复。"
	}

	// 会话回退（rewindConversation）的拒绝原因。原文都是英文，不翻译的话用户看到的是
	// "当前操作与进行中的操作冲突，请稍后重试。：checkpoint has no file snapshot; …" ——
	// 既没说是哪一步不行，也没说还能做什么。这条链路里"没有代码快照"完全正常（远程 runner
	// 项目、快照创建失败的节点），必须点明"只能恢复对话"，用户才知道换个按钮试。
	if strings.Contains(message, "checkpoint snapshot unavailable") {
		return "该节点的代码快照已不可用（可能已被清理或所在项目已删除），只能恢复对话。"
	}
	if strings.Contains(message, "checkpoint has no file snapshot") {
		return "该节点没有代码快照（远程 runner 项目或快照创建失败），只能恢复对话。"
	}
	if strings.Contains(message, "remote runner does not support local checkpoint code restore") {
		return "远程 runner 项目不支持恢复代码，只能恢复对话。"
	}
	if strings.Contains(message, "conversation has an active run") {
		return "会话正在运行中，请先停止当前任务再回退。"
	}

	translations := map[string]string{
		"project not found":             "项目不存在或已被删除。",
		"project worktree is not clean": "项目工作区存在未提交或未跟踪的更改。请提交、暂存或清理这些更改后重试任务编排。",
		"automatic orchestration branch already exists for this task": "该任务当天的自动编排分支已存在。请确认是否为上次任务遗留的分支，处理后再重试。",
		"orchestration batch not found":                               "编排任务不存在或已被删除。",
		// 停止被拒（stopRun / stopConversationRuns）。手机端的"停止"按钮是它唯一能碰到的停止入口，
		// 原文是英文，不翻译的话用户看到的是"当前操作与进行中的操作冲突，请稍后重试。：stop automatic
		// orchestration from the orchestration controls" —— 既没说清发生了什么，也没说该去哪停。
		// 这句同时点明"为什么"与"该去哪"：编排对话的队列由编排面板接管（暂停/停止队列）。
		"stop automatic orchestration from the orchestration controls": "这条对话由自动编排任务接管，请在编排面板里暂停或停止它的队列。",
		"executionMode must be worktree or branch":                     "执行方式只能是「隔离工作树」或「直接写入已有分支」。",
		"task branch is not ready to confirm":                          "该任务分支尚未完成验证，暂时不能确认合并。",
		"main does not contain this task branch commit":                "main 尚未包含该任务分支的提交。请先合并分支，再确认完成。",
		"task branch status changed before confirmation":               "任务分支状态已变化，请刷新后重试确认。",
		"conversation not found":                                       "会话不存在或已被删除。",
		"checkpoint not found":                                         "该节点已不存在（可能已被清理），请刷新后重试。",
		"checkpointId is required":                                     "缺少要回退的节点，请刷新页面后重试。",
		"invalid rewind request":                                       "回退请求无效，请刷新页面后重试。",
		"mode must be conversation, code, or conversation_and_code":    "回退方式只能是「恢复对话」「恢复代码」或「恢复全部」。",
		"native agent session is still stopping":                       "会话正在重启，请稍后重试。",
		"run not found":                                                "任务运行记录不存在。",
		"invalid JSON request":                                         "请求内容不是有效的 JSON。",
		// 任务导出/导入（task_transfer.go）。文案必须是固定短句：这张表是精确匹配。
		"unsupported task export scope":                                         "任务导出范围只能是「仅未完成」或「全部任务」。",
		"unsupported task export file":                                          "无法识别的任务导出文件，请确认文件来自 Milevia 的任务导出。",
		"task export file version is not supported":                             "任务导出文件版本不受支持，请升级 Milevia 后重试。",
		"task export contains no tasks":                                         "任务导出文件里没有任务。",
		"task export contains too many tasks":                                   "任务导出文件包含的任务过多，请分批导出后再导入。",
		"task export selection contains too many tasks":                         "当前导出范围超过 2000 条任务，请缩小导出范围。",
		"task export selection is too large":                                    "当前导出范围超过 64MB，无法生成可导入的文件，请缩小导出范围。",
		"task export file is too large":                                         "任务导出文件过大，请分批导出后再导入。",
		"duplicate task key in export file":                                     "任务导出文件里的任务编号重复或格式不正确。",
		"task export references an unknown dependency":                          "任务导出文件里的依赖指向了不存在的任务。",
		"task export dependencies form a cycle":                                 "任务导出文件里的依赖关系存在循环，无法导入。",
		"task import dedupe creates a dependency cycle":                         "去重后任务依赖形成循环，请关闭去重后重试。",
		"conversation was cleared; start a new conversation from its history":   "该会话已清空，请先从历史记录恢复后再发送消息。",
		"activate this conversation before sending a message":                   "请先激活该会话，再发送消息。",
		"Codex is currently available only on the local WSL runner":             "Codex 目前仅支持本地 WSL 运行器。",
		"远程服务器上 Codex CLI 不可用或未登录":                                              "远程服务器上 Codex CLI 不可用或未登录。",
		"远程服务器上未安装 Codex CLI":                                                   "远程服务器上未安装 Codex CLI。",
		"此 Runner 不支持 Codex":                                                    "此运行器不支持 Codex。",
		"Codex CLI is unavailable or not logged in":                             "Codex CLI 不可用或尚未登录。",
		"Claude Code is unavailable or not logged in":                           "Claude Code 不可用或尚未登录。",
		"conversation is stopping":                                              "会话正在停止，请稍后再试。",
		"conversation already has a running agent turn":                         "该会话已有正在运行的 AI 任务。",
		"context handoff is in progress":                                        "上下文交接正在进行中，请等待完成或失败后再发送消息。",
		"cannot stop a task while this conversation has other queued task runs": "当前会话还有排队的任务，暂时无法单独停止此任务。",
		"queued task cannot be stopped independently":                           "排队中的任务无法单独停止。",
		"Git request timed out":                                                 "Git 操作超时，请稍后重试。",
		"project is not currently a readable Git repository":                    "当前项目不是可读取的 Git 仓库。",
		"runner not found":                                                      "运行器不存在。",
		"runner is not an SSH runner":                                           "当前运行器不是 SSH 运行器。",
		"another AI CLI is already being updated on this runner":                "该运行器上已有 AI CLI 正在更新。",
		// 派发前置检查（orchestration.go prepareAndDispatchOrchestrationJob）的原文。建计划时
		// 只拦掉了直接模式的这一类项目；隔离工作树模式的计划、任务页的单条「加入自动队列」，
		// 以及升级前就躺在队列里的作业都还会走到这里，而这条路径的代价是 needs_human 加整个
		// 项目队列冻结——所以文案必须说清是哪一侧的"本机"，否则 Windows 用户看着自己的
		// WSL 项目只会一头雾水。注意 projects.runner 建后不可改（全库没有 update 它的语句），
		// 所以这里不是"计划建完又被改坏"的场景。
		"automatic orchestration currently requires a local runner": "自动编排只支持运行在服务端本机运行器上的项目。当前项目不在本机运行器上（例如 Windows 服务端上的 WSL 项目），请更换项目运行器后再恢复队列。",
	}
	if translated, ok := translations[message]; ok {
		return translated
	}
	if errors.Is(err, context.Canceled) {
		return "操作已取消。"
	}
	// 进程被停止/强杀时，stdout/stderr 管道被关闭，bufio.Scanner 会拿到
	// os.ErrClosed（"read |0: file already closed"）。这是正常停止，不是流
	// 错误——返回空让读循环据此跳过 stream.error 上报，避免在对话历史里
	// 留下"流错误 / file already closed"。strings.Contains 兜底是因为
	// bufio.Scanner 包装后 errors.Is 不一定能 unwrap 到 os.ErrClosed。
	if errors.Is(err, os.ErrClosed) || strings.Contains(message, "file already closed") {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "操作超时，请稍后重试。"
	}
	const windowsCommitmentLimit = syscall.Errno(1455) // ERROR_COMMITMENT_LIMIT
	if runtime.GOOS == "windows" && errors.Is(err, windowsCommitmentLimit) {
		return "Windows 虚拟内存不足（错误 1455）。请关闭占用内存的程序，或增大系统分页文件后重试。"
	}
	// Internal Go errors (stack traces, panics) — keep the fallback only
	// to avoid leaking implementation details. Checked first so a wrapped
	// "… 失败" message can never carry a stack trace to the UI.
	if isInternalError(message) {
		return fallback
	}
	// Messages that already carry a descriptive Chinese failure label (e.g. the
	// update errors "更新 … 失败：<原因>") are self-explanatory and must be shown
	// as-is, rather than being buried under the generic "查看日志" fallback that
	// gives no reason. Pure Chinese errors also display directly.
	if containsChinese(message) && (strings.Contains(message, "失败") || !containsUntranslatedEnglish(message)) {
		return message
	}
	// English or mixed-language errors — keep the fallback as a prefix so
	// users always see a Chinese description, then append the original error.
	return fallback + "：" + message
}

// isInternalError detects Go runtime errors that would leak implementation
// details to the UI — stack traces, panics, and file/line references.
func isInternalError(message string) bool {
	return strings.Contains(message, ".go:") ||
		strings.Contains(message, "panic:") ||
		strings.Contains(message, "goroutine")
}

func containsChinese(value string) bool {
	for _, r := range value {
		if r >= '\u4e00' && r <= '\u9fff' {
			return true
		}
	}
	return false
}

func containsUntranslatedEnglish(value string) bool {
	allowed := map[string]bool{
		"AI": true, "API": true, "CLI": true, "Code": true, "CodeBuddy": true, "Codex": true, "Claude": true, "Cursor": true,
		"MCP": true, "Node": true, "OpenCode": true, "Qoder": true, "Windows": true, "npm": true,
		"Git": true, "HTTP": true, "ID": true, "JSON": true, "NUL": true,
		"SSH": true, "URL": true, "WSL": true,
		// 大小单位夹在中文说明里时不能被判成“未翻译英文”，否则整句会被套上
		// 与本意无关的兜底前缀。
		"KiB": true, "MiB": true, "GiB": true,
	}
	for index := 0; index < len(value); {
		if (value[index] < 'A' || value[index] > 'Z') && (value[index] < 'a' || value[index] > 'z') {
			index++
			continue
		}
		start := index
		for index < len(value) && ((value[index] >= 'A' && value[index] <= 'Z') || (value[index] >= 'a' && value[index] <= 'z')) {
			index++
		}
		word := value[start:index]
		if len(word) >= 3 && !allowed[word] {
			return true
		}
	}
	return false
}

func conversationTitle(content string) string { return compactConversationText(content, 80) }

func compactConversationText(content string, limit int) string {
	content = strings.Join(strings.Fields(content), " ")
	runes := []rune(content)
	if len(runes) <= limit {
		return content
	}
	return string(runes[:limit]) + "..."
}

// truncateRunes 按字符（rune）数截断，中文等多字节字符不会被从中间切开。
// limit 为负数时视为 0。截断结果不加省略号，调用方需要提示语时自行拼接。
func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}

func mustJSON(value any) []byte { data, _ := json.Marshal(value); return data }

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// codexUsableForProfile reports whether the local Codex binary can run the given
// bound profile. A managed api_key profile injects its own OPENAI_API_KEY, so it
// only needs the binary; cli_managed and profile-less runs also require a
// persisted CLI login.
func (s *Server) codexUsableForProfile(ctx context.Context, profile *AgentRuntimeProfile) bool {
	if codexRunner, ok := s.codexRunner.(*codexCLIRunner); ok {
		if profile != nil && profile.AuthMode == "api_key" {
			return codexRunner.BinaryReady()
		}
	}
	return s.codexRunner.Ready(ctx)
}

func (s *Server) localRunnerID() string {
	if runtime.GOOS == "windows" {
		return "windows-local"
	}
	return "wsl-local"
}

func isLocalRunnerID(id string) bool {
	if runtime.GOOS == "windows" {
		return id == "" || id == "windows-local"
	}
	return id == "" || id == "wsl-local"
}

func (s *Server) localRunnerMeta() RunnerMeta {
	if runtime.GOOS == "windows" {
		return s.windowsLocalMeta()
	}
	return s.wslLocalMeta()
}

// wslLocalMeta builds the RunnerMeta for the built-in WSL local runner.
func (s *Server) wslLocalMeta() RunnerMeta {
	roots := []RootEntry{
		{Name: "WSL Home", Path: s.config.AllowedRoot},
	}
	for _, drive := range []string{"c", "d", "e", "f"} {
		mntPath := filepath.Join("/mnt", drive)
		if info, err := os.Stat(mntPath); err == nil && info.IsDir() {
			roots = append(roots, RootEntry{
				Name:  fmt.Sprintf("Windows (%s:)", strings.ToUpper(drive)),
				Path:  mntPath,
				Label: "windows",
			})
		}
	}
	return RunnerMeta{
		ID:          "wsl-local",
		Name:        "WSL Local Runner",
		Environment: "wsl",
		Root:        s.config.AllowedRoot,
		Roots:       roots,
	}
}

func (s *Server) windowsLocalMeta() RunnerMeta {
	roots := []RootEntry{}
	for drive := 'C'; drive <= 'Z'; drive++ {
		path := string(drive) + `:\`
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			roots = append(roots, RootEntry{Name: "Windows (" + string(drive) + ":)", Path: path, Label: "windows"})
		}
	}
	return RunnerMeta{ID: "windows-local", Name: "Windows Local Runner", Environment: "windows", Root: s.config.AllowedRoot, Roots: roots}
}

// wslLocalRunnerMeta 构建 Windows 服务端下 wsl-local runner 的 RunnerMeta。roots 指向
// WSL 内当前用户的 home（UNC 路径），供导入页浏览。与 wslLocalMeta（WSL 服务端 Linux
// /mnt/ roots，供测试直接调用）区分，本函数仅 Windows 服务端注册时使用。
func (s *Server) wslLocalRunnerMeta(distro, home string) RunnerMeta {
	uncHome := wslToUncPath(home, distro)
	roots := []RootEntry{{Name: "WSL Home (" + distro + ")", Path: uncHome, Label: "wsl"}}
	return RunnerMeta{ID: "wsl-local", Name: "WSL Local Runner (" + distro + ")", Environment: "wsl", Root: uncHome, Roots: roots}
}

func (s *Server) listRunners(w http.ResponseWriter, r *http.Request) {
	metas := s.runnerRegistry.list()
	result := make([]map[string]any, len(metas))
	if r.URL.Query().Get("rootsOnly") == "1" {
		for index, meta := range metas {
			result[index] = map[string]any{"id": meta.ID, "root": meta.Root, "roots": meta.Roots}
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	// 各台机器**并行**探测：它们彼此无关，而耗时是叠加的。
	//
	// 串行时首屏耗时是各台之和（WSL 冷启动 7s 起，每台 SSH 再加一次往返与
	// 可能的 10s 连接超时），环境一多就撞上前端 15 秒的读超时（api.ts 的
	// requestTimeoutMs）；并行之后是其中**最慢的那一台**。
	var probes sync.WaitGroup
	for index, m := range metas {
		probes.Add(1)
		go func(index int, m RunnerMeta) {
			defer probes.Done()
			entry := map[string]any{
				"id":                m.ID,
				"name":              m.Name,
				"environment":       m.Environment,
				"root":              m.Root,
				"roots":             m.Roots,
				"profileManagement": s.canManageProfileRunner(m.ID),
			}
			if m.Host != "" {
				entry["host"] = m.Host
			}
			// 探测目录里每个工具的状态。两个旧字段由 agents[] **派生**（同源），
			// 不再各自探测一遍 —— 原先这里与 runnerStatus 是两段近乎逐行重复的代码。
			_, runnerRegistered := s.runnerRegistry.get(m.ID)
			// 通道断了就不去跑那批必然失败的探测（省掉一整轮远端连接超时），
			// 直接给出"通道断了"这一档：理由写通道断开的原因，**不是**"未安装"。
			var agents []AgentStatus
			if healthy, reason := s.probeChannelHealth(r.Context(), m); healthy {
				agents = s.probeAgents(r.Context(), m)
			} else {
				agents = s.channelUnavailableStatuses(m, reason)
			}
			entry["agents"] = agents
			for key, value := range legacyAgentFields(agents, runnerRegistered) {
				entry[key] = value
			}
			result[index] = entry
		}(index, m)
	}
	probes.Wait()
	writeJSON(w, http.StatusOK, result)
}

// runnerStatus returns the capability status for one Runner. The full list
// endpoint intentionally keeps its existing behavior for management pages,
// while the new-conversation dialog avoids probing unrelated remote Runners.
func (s *Server) runnerStatus(w http.ResponseWriter, r *http.Request) {
	runnerID := chi.URLParam(r, "runnerID")
	// Windows 服务端下 wsl-local 可能在启动期因 WSL 冷启动超时未注册（见 New()）。
	// 补一次按需探测，使新会话弹窗在 WSL 可用后无需重启应用即可恢复；其余 runner 直查。
	if runnerID == "wsl-local" {
		s.ensureWSLRunner()
	}
	m, ok := s.runnerRegistry.getMeta(runnerID)
	if !ok {
		if runnerID == "wsl-local" {
			writeError(w, http.StatusNotFound, errors.New("未检测到可用的 WSL 发行版（wsl-local 未注册）；请确认 WSL 已安装并设置了默认发行版，必要时重启 Milevia"))
			return
		}
		writeError(w, http.StatusNotFound, errors.New("runner not found"))
		return
	}
	entry := map[string]any{
		"id":                m.ID,
		"name":              m.Name,
		"environment":       m.Environment,
		"root":              m.Root,
		"roots":             m.Roots,
		"profileManagement": s.canManageProfileRunner(m.ID),
		// local 由服务端按 isLocalRunnerID 给出。前端不能自己用 runner id 判断本机，
		// 否则 Windows 上的 wsl-local 会被误当成能跑只在本机执行的分析引擎。
		"local": isLocalRunnerID(m.ID),
	}
	if m.Host != "" {
		entry["host"] = m.Host
	}
	// 工具之间互相独立，且每个探测都可能拉起一个远端进程。probeAgents 内部并发跑，
	// 因此一个慢环境不会把各工具的超时串起来累加。
	_, runnerRegistered := s.runnerRegistry.get(m.ID)
	agents := s.probeAgents(r.Context(), m)
	entry["agents"] = agents
	for key, value := range legacyAgentFields(agents, runnerRegistered) {
		entry[key] = value
	}

	writeJSON(w, http.StatusOK, entry)
}

func (s *Server) checkAgentUpdate(w http.ResponseWriter, r *http.Request, runner AgentRunner, runnerID, agentID string) {
	// 「最新版本是多少」是一次真实网络查询（实测 1.9~3.1s），而 registry 上的最新版
	// 几分钟内不会变 —— 按 (runner, agent) 缓存，见 agent_readings.go。
	key := agentUpdateCheckKey{runnerID: runnerID, agentID: agentID}
	if !forceRefresh(r) {
		if cached, ok := s.cachedAgentUpdateCheck(key); ok {
			writeAgentUpdateCheck(w, cached)
			return
		}
	}
	// autoUpdatable 区分"可应用内自动更新"与"有新版本但仅能到目标环境手动更新"。
	// 判据只有一处（agentAutoUpdatable）—— 管理页读的是同一个，两处各判一次
	// 就会对同一件事给出相反结论（一处给按钮、一处说"需手动更新"）。
	result := agentUpdateCheck{
		at:            time.Now().UTC(),
		autoUpdatable: agentAutoUpdatable(runner),
		current:       runner.Version(r.Context()),
	}
	available, latestVersion, err := runner.CheckUpdate(r.Context())
	if err != nil {
		// 缓存的是"这次没查到"这件事**本身**，回放时也必须原样回放 ——
		// 回落成"没有新版本"会把一次网络失败说成"已是最新"。
		result.errText = errorText(err)
	} else {
		result.available, result.latest = available, latestVersion
	}
	s.storeAgentUpdateCheck(key, result)
	writeAgentUpdateCheck(w, result)
}

// writeAgentUpdateCheck 是 check-update 响应**唯一**的写出点：缓存命中与首次查询
// 走同一条路 —— 两处各拼一份形状，迟早会出现"今天少一个键、明天多一个"。
func writeAgentUpdateCheck(w http.ResponseWriter, c agentUpdateCheck) {
	body := map[string]any{
		"updateAvailable": c.available,
		"autoUpdatable":   c.autoUpdatable,
		"currentVersion":  c.current,
	}
	if c.errText != "" {
		body["error"] = c.errText
		writeJSON(w, http.StatusInternalServerError, body)
		return
	}
	body["latestVersion"] = c.latest
	writeJSON(w, http.StatusOK, body)
}

// codexRunnerAdapter exposes a CodexCapableRunner (e.g. an SSH runner) through
// the AgentRunner interface so that updateAgent can drive Codex updates with the
// same locking and active-run checks as Claude Code.
type codexRunnerAdapter struct{ inner CodexCapableRunner }

func (a codexRunnerAdapter) Ready(ctx context.Context) bool     { return a.inner.CodexReady(ctx) }
func (a codexRunnerAdapter) Version(ctx context.Context) string { return a.inner.CodexVersion(ctx) }
func (a codexRunnerAdapter) Run(ctx context.Context, _ AgentRunRequest, _ AgentRunSink) error {
	return errors.New("codexRunnerAdapter does not support Run")
}
func (a codexRunnerAdapter) CheckUpdate(ctx context.Context) (bool, string, error) {
	return a.inner.CodexCheckUpdate(ctx)
}
func (a codexRunnerAdapter) Update(ctx context.Context) (string, string, error) {
	return a.inner.CodexUpdate(ctx)
}

// AutoUpdateSupported implements autoUpdateSupportedRunner。Codex 侧的自动升级能力由
// 内层 runner 的 CodexAutoUpdateSupported 决定；未实现该可选接口视为支持（默认 true）。
func (a codexRunnerAdapter) AutoUpdateSupported() bool {
	if c, ok := a.inner.(codexAutoUpdateSupportedRunner); ok {
		return c.CodexAutoUpdateSupported()
	}
	return true
}

// beginAgentMaintenance 是安装与升级**共用**的闸门。
//
// 三件事必须一起做，而且必须在同一处做（原先只有 updateAgent 里有，安装若各写
// 一份就一定会有一条路忘记检查活跃会话）：
//  1. 检查相应工具的消息准入占用（包括尚未落库的 run），再登记维护状态；
//  2. 拒绝有活跃会话/排队运行的环境，并**给出具体数量**而不是笼统的"忙"；
//  3. 登记维护状态，让界面能显示"更新中…"。
//
// 返回的第二个值为 false 时表示响应已经写好，调用方直接 return 即可。
func (s *Server) beginAgentMaintenance(w http.ResponseWriter, r *http.Request, runnerID, agentID, agentName string) (func(), bool) {
	maintenanceKey := runnerAgentKey{runnerID: runnerID, agentID: agentID}
	s.runnerMaintenanceMu.Lock()
	if s.runnerUpdateExecuting[runnerID] {
		s.runnerMaintenanceMu.Unlock()
		writeError(w, http.StatusConflict, errors.New("another AI CLI is already being updated on this runner"))
		return nil, false
	}

	// 运行时是所有工具的**前置**：换 node 会影响这台机器上任何一个正在跑的工具，
	// 所以这一档的活跃检查要比"这个工具自己"宽一档。否则对话正在跑时照样放行，
	// 而到位动作（mv node）会在会话底下把运行时换掉。
	anyAgent := agentID == runtimeAgentID
	pending := s.runnerMessageAdmissions[maintenanceKey]
	if anyAgent {
		pending = 0
		for key, count := range s.runnerMessageAdmissions {
			if key.runnerID == runnerID {
				pending += count
			}
		}
	}
	if pending > 0 {
		s.runnerMaintenanceMu.Unlock()
		writeError(w, http.StatusConflict, fmt.Errorf("cannot update %s while this runner has %d pending message admission(s)", agentName, pending))
		return nil, false
	}
	s.runnerUpdateExecuting[runnerID] = true
	s.runnerUpdating[maintenanceKey] = true
	s.runnerMaintenanceMu.Unlock()
	release := func() {
		s.runnerMaintenanceMu.Lock()
		defer s.runnerMaintenanceMu.Unlock()
		delete(s.runnerUpdateExecuting, runnerID)
		delete(s.runnerUpdating, maintenanceKey)
	}
	var active int
	var activeErr error
	if anyAgent {
		activeErr = s.db.QueryRowContext(r.Context(),
			`select count(*) from runs where agent_runtime_id=? and status in ('queued','running')`, runnerID).Scan(&active)
	} else {
		activeErr = s.db.QueryRowContext(r.Context(),
			`select count(*) from runs where agent_runtime_id=? and agent_id=? and status in ('queued','running')`, runnerID, agentID).Scan(&active)
	}
	if err := activeErr; err != nil {
		release()
		writeError(w, http.StatusInternalServerError, err)
		return nil, false
	}
	if active > 0 {
		release()
		writeError(w, http.StatusConflict, fmt.Errorf("cannot update %s while this runner has %d active or queued run(s)", agentName, active))
		return nil, false
	}
	s.mu.Lock()
	for _, session := range s.sessions {
		if session.runnerID == runnerID && (anyAgent || session.agentID == agentID || (session.agentID == "" && agentID == "claude-code")) {
			s.mu.Unlock()
			release()
			writeError(w, http.StatusConflict, fmt.Errorf("cannot update %s while this runner has an active session", agentName))
			return nil, false
		}
	}
	s.mu.Unlock()
	return release, true
}

// Register an admission until the request has published its run and session.
// Only the reservation map is locked while the request probes the CLI.
func (s *Server) reserveRunnerMessageAdmission(key runnerAgentKey) (func(), bool) {
	s.runnerMaintenanceMu.Lock()
	defer s.runnerMaintenanceMu.Unlock()
	if s.runnerUpdating[key] || s.runnerUpdating[runnerAgentKey{runnerID: key.runnerID, agentID: runtimeAgentID}] {
		return nil, false
	}
	if s.runnerMessageAdmissions == nil {
		s.runnerMessageAdmissions = make(map[runnerAgentKey]int)
	}
	s.runnerMessageAdmissions[key]++
	return func() {
		s.runnerMaintenanceMu.Lock()
		defer s.runnerMaintenanceMu.Unlock()
		if s.runnerMessageAdmissions[key] == 1 {
			delete(s.runnerMessageAdmissions, key)
		} else {
			s.runnerMessageAdmissions[key]--
		}
	}, true
}

type conversationMessageAdmission struct {
	occupied chan struct{}
	users    int
}

// Preserve admission order within a conversation while other conversations
// continue probing their own CLIs. Wait before acquiring lifecycle locks.
func (s *Server) lockConversationMessageAdmission(ctx context.Context, conversationID string) (func(), error) {
	s.runnerMaintenanceMu.Lock()
	gate := s.conversationMessageAdmissions[conversationID]
	if gate == nil {
		if s.conversationMessageAdmissions == nil {
			s.conversationMessageAdmissions = make(map[string]*conversationMessageAdmission)
		}
		gate = &conversationMessageAdmission{occupied: make(chan struct{}, 1)}
		s.conversationMessageAdmissions[conversationID] = gate
	}
	gate.users++
	s.runnerMaintenanceMu.Unlock()

	unregister := func() {
		s.runnerMaintenanceMu.Lock()
		defer s.runnerMaintenanceMu.Unlock()
		gate.users--
		if gate.users == 0 {
			delete(s.conversationMessageAdmissions, conversationID)
		}
	}
	select {
	case gate.occupied <- struct{}{}:
		release := func() {
			<-gate.occupied
			unregister()
		}
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	case <-ctx.Done():
		unregister()
		return nil, ctx.Err()
	}
}

// crossUpdateUsesNpmInstall 回答"这次跨端升级会不会走 npm 重装"。
//
// 只有平台自己装的（登记为 npm 类）才走重装 —— 那与 install 是同一条代码路径，
// 所以也要过同一道授权闸门。用户用官方安装器装的仍走 CLI 自带的 update，
// 那是本次改动之前就有的行为，不在此列。
func (s *Server) crossUpdateUsesNpmInstall(ctx context.Context, runnerID, agentID string) bool {
	if isLocalRunnerID(runnerID) {
		return false
	}
	recorded, hasRecord, err := s.recordedInstallation(ctx, runnerID, agentID)
	if err != nil {
		// 读不到登记时**保守地要求授权**：这一档只影响"要不要过闸门"，
		// 取安全方向（多要一次授权）比放行一个可能会走 npm 重装的操作要好。
		return true
	}
	if !hasRecord {
		return false
	}
	return recorded.InstallKind == installKindNpmManaged || recorded.InstallKind == installKindNpmSystem
}

func (s *Server) updateAgent(w http.ResponseWriter, r *http.Request, runnerID, agentID, agentName string, runner AgentRunner) {
	if s.crossUpdateUsesNpmInstall(r.Context(), runnerID, agentID) && !s.remoteInstallAllowed(r.Context(), runnerID) {
		writeError(w, http.StatusForbidden, fmt.Errorf("尚未授权在 %s 上安装；请先在该主机上确认一次", runnerID))
		return
	}
	release, ok := s.beginAgentMaintenance(w, r, runnerID, agentID, agentName)
	if !ok {
		return
	}
	defer release()

	updateCtx, cancel := context.WithTimeout(s.runtimeCtx, s.config.agentUpdateTimeout())
	defer cancel()
	previousVersion, currentVersion, err := s.performAgentUpdate(updateCtx, runnerID, agentID, runner)
	// 升级**无论成败**都作废读数：失败往往正是"留下了半成品"那一档（诊断要查的就是它），
	// 拿缓存里的"就绪"盖住，用户会以为升级压根没发生过。
	//
	// 走 npm 重装那条已经在 recordAgentInstallation 里失效过了，但**用户自己用官方
	// 安装器装的**走 runner.Update（performAgentUpdate 的兜底分支），不经过登记表
	// —— 少这一次，刚升完级的工具会带着旧版本号在界面上停一个 TTL。
	s.invalidateAgentReadings(runnerID)
	if err != nil {
		// 升级同样要留痕：跨端升级会在目标环境里重跑 npm（或执行 CLI 自带的 update），
		// 与安装是同一量级的写操作。
		_ = s.recordInstallAudit(updateCtx, installAuditEntry{
			RunnerID: runnerID, AgentID: agentID, Action: "update",
			FromVersion: previousVersion, Result: "failed", Detail: errorText(err),
		})
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success":         false,
			"previousVersion": previousVersion,
			"currentVersion":  currentVersion,
			"error":           errorText(err),
		})
		return
	}
	if err := s.recordInstallAudit(updateCtx, installAuditEntry{
		RunnerID: runnerID, AgentID: agentID, Action: "update",
		FromVersion: previousVersion, ToVersion: currentVersion, Result: "succeeded",
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success":         false,
			"previousVersion": previousVersion,
			"currentVersion":  currentVersion,
			"error":           errorText(fmt.Errorf("升级已完成（%s → %s），但审计记录写入失败：%w", previousVersion, currentVersion, err)),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":         true,
		"previousVersion": previousVersion,
		"currentVersion":  currentVersion,
	})
}

func (s *Server) loadRunConfig(ctx context.Context, projectID string) (RunConfig, error) {
	var c RunConfig
	var envJSON, commandsJSON string
	err := s.db.QueryRowContext(ctx, `select work_dir, command, env_vars, execution_target, commands, selected_command_id from project_run_configs where project_id=$1`, projectID).Scan(&c.WorkDir, &c.Command, &envJSON, &c.ExecutionTarget, &commandsJSON, &c.SelectedCommandID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RunConfig{}, nil
		}
		return RunConfig{}, err
	}
	if envJSON != "" {
		json.Unmarshal([]byte(envJSON), &c.EnvVars)
	}
	if commandsJSON != "" {
		json.Unmarshal([]byte(commandsJSON), &c.Commands)
	}
	c.ExecutionTarget = normalizeRunExecutionTarget(c.ExecutionTarget)
	// 补 ID、丢空行、修正选中项，并让旧库的单条 command 迁移成列表里的一条。
	normalizeRunCommands(&c)
	return c, nil
}

func (s *Server) saveRunConfig(ctx context.Context, projectID string, c RunConfig) error {
	envJSON, _ := json.Marshal(c.EnvVars)
	c.ExecutionTarget = normalizeRunExecutionTarget(c.ExecutionTarget)
	normalizeRunCommands(&c)
	commandsJSON, _ := json.Marshal(c.Commands)
	_, err := s.db.ExecContext(ctx,
		`insert into project_run_configs (project_id, work_dir, command, env_vars, execution_target, commands, selected_command_id, updated_at) values ($1,$2,$3,$4,$5,$6,$7,$8) on conflict(project_id) do update set work_dir=excluded.work_dir, command=excluded.command, env_vars=excluded.env_vars, execution_target=excluded.execution_target, commands=excluded.commands, selected_command_id=excluded.selected_command_id, updated_at=excluded.updated_at`,
		projectID, c.WorkDir, c.Command, string(envJSON), c.ExecutionTarget, string(commandsJSON), c.SelectedCommandID, time.Now().UTC())
	return err
}

// projectRunManagerForExistingProject rechecks project existence while holding
// the manager map lock. A concurrent deletion therefore either retires this
// runner after creation or prevents a new runner from being registered.
// 根据项目的 runner 类型创建对应的 projectRunner（本地或 SSH）。
// 先在锁外解析远端路径（SSH 往返），再持锁检查并注册 runner，避免长时间持锁。
func runManagerKey(projectID, workspacePath string) string {
	if strings.TrimSpace(workspacePath) == "" {
		return projectID
	}
	return projectID + "|" + filepath.Clean(workspacePath)
}

func (s *Server) projectRunManagerForExistingProject(ctx context.Context, projectID string) (projectRunnerInterface, error) {
	project, err := s.getProjectByID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return s.projectRunManagerForWorkspace(ctx, project, project.Path)
}

func (s *Server) projectRunManagerForWorkspace(ctx context.Context, project Project, workspacePath string) (projectRunnerInterface, error) {
	projectID := project.ID
	projectRoot := project.Path
	project.Path = workspacePath
	if project.Path == "" {
		return nil, errors.New("workspace path is empty")
	}
	key := projectID
	if !sameCleanPath(workspacePath, projectRoot) {
		key = runManagerKey(projectID, workspacePath)
	}
	broadcast := func(entry LogEntry) {
		s.broadcastRunLog(key, entry)
	}

	// SSH 项目需要先解析远端规范路径（含一次 SSH 往返），WSL 项目需要探测发行版与
	// Linux 路径，都放在锁外完成。
	type preparedRunner struct {
		runner projectRunnerInterface
	}
	var prepared *preparedRunner
	switch {
	case projectRunUsesWSLExec(project.Runner):
		// Windows 控制服务 + WSL 项目：经 wsl.exe 在 WSL 内运行（与 AI 会话、文件、Git
		// 同一条跨端链路）。
		s.ensureWSLRunner()
		distro := s.wslDistroName()
		if distro == "" {
			return nil, errWSLProjectRunUnavailable
		}
		if _, err := wslProjectRunRoot(project.Path, distro); err != nil {
			return nil, err
		}
		prepared = &preparedRunner{runner: newWSLProjectRunner(projectID, distro, broadcast)}
	case !isLocalRunnerID(project.Runner):
		agentRunner, ok := s.runnerRegistry.get(project.Runner)
		if !ok {
			return nil, &runnerOfflineError{RunnerID: project.Runner}
		}
		sshR, ok := agentRunner.(*sshRunner)
		if !ok {
			return nil, errors.New("runner 不是 SSH 类型")
		}
		repo, err := sshR.canonicalProjectPath(ctx, project.Path)
		if err != nil {
			return nil, err
		}
		prepared = &preparedRunner{runner: newSSHProjectRunner(projectID, sshR.client, repo, broadcast)}
	}

	s.runManagersMu.Lock()
	defer s.runManagersMu.Unlock()
	// 持锁后重新检查项目是否存在（并发删除可能在锁释放期间发生）。
	if _, err := s.getProjectByID(ctx, projectID); err != nil {
		return nil, err
	}
	if runner, ok := s.runManagers[key]; ok {
		return runner, nil
	}
	var runner projectRunnerInterface
	if prepared != nil {
		runner = prepared.runner
		admit := func(path string) (func(), error) {
			return s.beginWorkspaceOperationAtPath(project, path, "project-run")
		}
		switch typed := runner.(type) {
		case *sshProjectRunner:
			typed.workspaceAdmission = admit
		case *wslProjectRunner:
			typed.workspaceAdmission = admit
		}
	} else {
		local := newProjectRunner(projectID, "", "", nil, broadcast)
		local.workspaceAdmission = func(path string) (func(), error) {
			return s.beginWorkspaceOperationAtPath(project, path, "project-run")
		}
		runner = local
	}
	runner.setStatusListener(func(RunStatusEvent) {
		s.broadcastProjectProcessStatus(projectID)
		// 运行/停止切换通常伴随会话状态与活跃标题变化，顺带广播项目状态聚合失效信号。
		s.broadcastStateEvent(stEvProjects, projectID)
	})
	s.runManagers[key] = runner
	return runner, nil
}

// projectRunUsesWSLExec 报告"项目位于 WSL 内、由 Windows 控制服务经 wsl.exe 运行"。
// 非 Windows 服务端上 wsl-local 就是本机 runner（isLocalRunnerID 为真），不走这条路径。
func projectRunUsesWSLExec(runnerID string) bool {
	return runtime.GOOS == "windows" && runnerID == "wsl-local"
}

// errWSLProjectRunUnavailable 表示当前机器上探测不到可用的 WSL 发行版。
// 与"工作区被占用"不同，这是环境不可用，启动接口按 503 呈现。
var errWSLProjectRunUnavailable = errors.New("WSL 环境不可用：未检测到已安装的 WSL 发行版。请先在 Windows 上安装并启动一次 WSL，再启动项目命令")

// ensureProjectRunWSLRunner 在拿项目生命周期锁之前补一次 wsl-local 注册。
//
// WSL 项目的启动/重启请求会先做工作区准入核对，而核对需要已注册的 wslAgentRunner
// （workspaceGuardTargetPath 用它换算发行版内路径）。启动期探测失败时请求会在准入处
// 直接失败，永远走不到 manager 里的 ensureWSLRunner；这里提前补一次，并且不持生命周期
// 锁 —— 冷探测最坏 60 秒，不能把全局项目锁按住。
func (s *Server) ensureProjectRunWSLRunner(r *http.Request, projectID string) {
	if runtime.GOOS != "windows" || strings.TrimSpace(projectID) == "" {
		return
	}
	project, err := s.getProjectByID(r.Context(), projectID)
	if err != nil || !projectRunUsesWSLExec(project.Runner) {
		return
	}
	s.ensureWSLRunner()
}

// preflightWSLProjectRun 在准入核对之前把 WSL 侧的不可用原因说清楚。
//
// 准入对 WSL 路径的换算依赖发行版与发行版内路径，失败时只会返回统一的冲突错误；
// 不先检查的话，"没装 WSL"或"项目路径不属于该发行版"都会被报成"操作冲突，请稍后重试"。
func (s *Server) preflightWSLProjectRun(project Project, workspacePath string) error {
	if !projectRunUsesWSLExec(project.Runner) {
		return nil
	}
	distro := s.wslDistroName()
	if distro == "" {
		return errWSLProjectRunUnavailable
	}
	// 实际运行用的是解析后的工作区（会话 worktree 也可能是 WSL 路径），不是项目根。
	path := strings.TrimSpace(workspacePath)
	if path == "" {
		path = project.Path
	}
	if _, err := wslProjectRunRoot(path, distro); err != nil {
		return err
	}
	return nil
}

// projectRunAdmissionStatus 区分"工作区确实被别的操作占用"（409）与"执行环境不可用"
// （503）。后者包括 WSL 未安装、目标辅助程序构建产物缺失 —— 报成冲突会让用户以为是
// 瞬时占用而反复重试，而真正的原因（以及 manager 里准备好的诊断）永远不会出现。
func projectRunAdmissionStatus(err error) int {
	if errors.Is(err, errSupervisionProcessUnsupported) || errors.Is(err, errSupervisionTargetUnavailable) {
		return http.StatusServiceUnavailable
	}
	return http.StatusConflict
}

// resolveWSLProjectRunExecutionTarget 解析 WSL 项目的运行环境：项目本来就在 WSL 内，
// auto 与 wsl 都落到 WSL；显式选 Windows 是不可能的组合（项目路径是 \\wsl$\ UNC）。
func resolveWSLProjectRunExecutionTarget(requested RunExecutionTarget) (RunExecutionTarget, error) {
	switch normalizeRunExecutionTarget(requested) {
	case RunExecutionTargetAuto, RunExecutionTargetWSL:
		return RunExecutionTargetWSL, nil
	case RunExecutionTargetWindows:
		return "", errors.New("WSL 项目只能在 WSL 内运行，请把运行环境改为自动或 WSL")
	default:
		return "", errors.New("运行环境必须为 auto、wsl 或 windows")
	}
}

// validateRunExecutionTargetForProject 按项目 Runner 选择执行目标解析器：WSL 项目看
// WSL 规则，其余本机项目按项目路径推导。
func validateRunExecutionTargetForProject(project Project, requested RunExecutionTarget) error {
	if projectRunUsesWSLExec(project.Runner) {
		_, err := resolveWSLProjectRunExecutionTarget(requested)
		return err
	}
	_, err := resolveRunExecutionTarget(project.Path, requested)
	return err
}

func validateProjectRunConfig(project Project, cfg RunConfig) error {
	// 先规范化（cfg 是值拷贝，改不到调用方）：调用方可能只填了旧式单命令字段，
	// 也可能带着前端"添加一条"留下的空行。
	normalizeRunCommands(&cfg)
	if len(cfg.Commands) == 0 {
		return errors.New("请先配置启动命令")
	}
	if err := validateRunCommands(cfg.Commands); err != nil {
		return err
	}
	if err := validateRunEnvironmentVariables(cfg.EnvVars); err != nil {
		return err
	}
	return validateProjectRunWorkDir(project, cfg)
}

func validateProjectRunWorkDir(project Project, cfg RunConfig) error {
	if projectRunUsesWSLExec(project.Runner) {
		return validateWSLProjectRunWorkDir(project, cfg)
	}
	// SSH 远程项目的执行环境与工作目录在远端解析，跳过本地路径校验。
	if !isLocalRunnerID(project.Runner) {
		return nil
	}
	if _, err := resolveRunExecutionTarget(project.Path, cfg.ExecutionTarget); err != nil {
		return err
	}
	if filepath.IsAbs(cfg.WorkDir) {
		return errors.New("工作目录必须是项目内相对路径")
	}
	_, err := resolveProjectRunWorkDir(project.Path, cfg.WorkDir)
	return err
}

// validateWSLProjectRunWorkDir 校验 WSL 项目的执行目标与工作目录。工作目录只做词法
// 校验（WSL 内是否真实存在由启动脚本的 cd 兜底），避免保存配置依赖 wsl.exe 往返。
func validateWSLProjectRunWorkDir(project Project, cfg RunConfig) error {
	if err := validateRunExecutionTargetForProject(project, cfg.ExecutionTarget); err != nil {
		return err
	}
	linuxRoot, err := wslProjectRunRoot(project.Path, "")
	if err != nil {
		return err
	}
	_, err = resolveWSLProjectRunWorkDir(linuxRoot, cfg.WorkDir)
	return err
}

func (s *Server) validateProjectRunConfigWithWorktree(ctx context.Context, project Project, cfg RunConfig) error {
	normalizeRunCommands(&cfg)
	if len(cfg.Commands) == 0 {
		return errors.New("请先配置启动命令")
	}
	if err := validateRunCommands(cfg.Commands); err != nil {
		return err
	}
	if err := validateRunEnvironmentVariables(cfg.EnvVars); err != nil {
		return err
	}
	return s.validateProjectRunWorkDirWithWorktree(ctx, project, cfg)
}

func (s *Server) validateProjectRunWorkDirWithWorktree(ctx context.Context, project Project, cfg RunConfig) error {
	if projectRunUsesWSLExec(project.Runner) {
		// WSL 项目没有自动编排 worktree（listProjectRunWorktrees 对其返回空），
		// 工作目录只允许项目内的相对路径或项目内 Linux/UNC 绝对路径。
		return validateWSLProjectRunWorkDir(project, cfg)
	}
	if !isLocalRunnerID(project.Runner) {
		return nil
	}
	if filepath.IsAbs(cfg.WorkDir) {
		var exists bool
		err := s.db.QueryRowContext(ctx, `select exists(select 1 from task_orchestration_jobs job join git_task_records record on record.job_id=job.id where job.project_id=? and record.worktree_path=? and record.resources_cleaned_at is null)`, project.ID, cfg.WorkDir).Scan(&exists)
		if err != nil {
			return err
		}
		if !exists {
			return errors.New("工作目录必须是该项目可用的自动编排 worktree")
		}
		_, err = resolveProjectRunWorkDir(project.Path, cfg.WorkDir)
		return err
	}
	return validateProjectRunWorkDir(project, cfg)
}

func validateRunEnvironmentVariables(envVars map[string]string) error {
	for key, value := range envVars {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return errors.New("环境变量名称不能为空，且不能包含 = 或 NUL 字符")
		}
		if !isPosixEnvName(key) {
			return errors.New("环境变量名称只能包含字母、数字和下划线，且不能以数字开头")
		}
		if strings.ContainsRune(value, 0) {
			return errors.New("环境变量值不能包含 NUL 字符")
		}
	}
	return nil
}

// isPosixEnvName 检查是否为合法的 POSIX 环境变量名：
// 仅含字母、数字、下划线，且不以数字开头。
func isPosixEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if i == 0 && r >= '0' && r <= '9' {
			return false
		}
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}

func (s *Server) getProjectByID(ctx context.Context, projectID string) (Project, error) {
	var p Project
	err := s.db.QueryRowContext(ctx, `select id,name,path,coalesce(nullif(runner_id,''),runner),git_branch,claude_ready,created_at,coalesce(default_profile_id,'') from projects where id=$1`, projectID).Scan(&p.ID, &p.Name, &p.Path, &p.Runner, &p.GitBranch, &p.ClaudeReady, &p.CreatedAt, &p.DefaultProfileID)
	if err != nil {
		return Project{}, err
	}
	p.RunnerID = p.Runner
	s.rememberWorkspaceScope(p.ID, p.Path, p.Runner)
	return p, nil
}

func (s *Server) requireRunProject(w http.ResponseWriter, r *http.Request) bool {
	if _, err := s.getProjectByID(r.Context(), chi.URLParam(r, "projectID")); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("项目不存在"))
			return false
		}
		writeError(w, http.StatusInternalServerError, err)
		return false
	}
	return true
}

func (s *Server) getRunConfig(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	if !s.requireRunProject(w, r) {
		return
	}
	c, err := s.loadRunConfig(r.Context(), projectID)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if c.EnvVars == nil {
		c.EnvVars = map[string]string{}
	}
	if c.Commands == nil {
		c.Commands = []RunCommand{}
	}
	c.ExecutionTarget = normalizeRunExecutionTarget(c.ExecutionTarget)
	writeJSON(w, 200, c)
}

// listProjectRunWorktrees exposes only orchestration worktrees that belong to
// this project. The launcher still validates the chosen relative path, but the
// selector prevents users from needing to discover internal worktree paths.
func (s *Server) listProjectRunWorktrees(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	project, err := s.getProjectByID(r.Context(), projectID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("项目不存在"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !isLocalRunnerID(project.Runner) {
		writeJSON(w, http.StatusOK, []OrchestrationWorktree{})
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `select job.task_id,job.id,record.task_branch,record.worktree_path,job.status from task_orchestration_jobs job join git_task_records record on record.job_id=job.id where job.project_id=? and record.worktree_path<>'' and record.resources_cleaned_at is null order by job.queue_position`, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer rows.Close()
	items := []OrchestrationWorktree{}
	for rows.Next() {
		var item OrchestrationWorktree
		if err := rows.Scan(&item.TaskID, &item.JobID, &item.TaskBranch, &item.WorktreePath, &item.Status); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) updateRunConfig(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	project, err := s.getProjectByID(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("项目不存在"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var c RunConfig
	if !decode(w, r, &c) {
		return
	}
	// 丢弃空行、补齐 ID、修正选中项后再校验，这样前端点出来的空行不会让保存失败，
	// 而"只填了名称没填命令"的行会得到明确报错。
	normalizeRunCommands(&c)
	if err := validateRunCommands(c.Commands); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := validateRunEnvironmentVariables(c.EnvVars); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if isLocalRunnerID(project.Runner) || projectRunUsesWSLExec(project.Runner) {
		if err := validateRunExecutionTargetForProject(project, c.ExecutionTarget); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := s.validateProjectRunWorkDirWithWorktree(r.Context(), project, c); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	c.ExecutionTarget = normalizeRunExecutionTarget(c.ExecutionTarget)
	if err := s.saveRunConfig(r.Context(), projectID, c); err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, c)
}

func (s *Server) startProjectRun(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	s.ensureProjectRunWSLRunner(r, projectID)
	s.projectLifecycleMu.Lock()
	locked := true
	defer func() {
		if locked {
			s.projectLifecycleMu.Unlock()
		}
	}()
	resolved, err := s.resolveRequestWorkspaceFromRequest(r)
	project := resolved.Project
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, 404, fmt.Errorf("项目不存在"))
			return
		}
		writeError(w, 500, err)
		return
	}
	if err := s.preflightWSLProjectRun(project, resolved.Workspace.Path); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errWSLProjectRunUnavailable) {
			status = http.StatusServiceUnavailable
		}
		writeError(w, status, err)
		return
	}
	releaseAdmission, admissionErr := s.beginWorkspaceOperationAtPath(project, resolved.Workspace.Path, "project-run-request")
	if admissionErr != nil {
		writeError(w, projectRunAdmissionStatus(admissionErr), admissionErr)
		return
	}
	defer releaseAdmission()
	if !isLocalRunnerID(project.Runner) && !projectRunUsesWSLExec(project.Runner) {
		// SSH 等远程项目：校验 runner 在线，由 projectRunManagerForExistingProject 负责。
		// WSL 项目不在这里判 —— 补注册与"WSL 不可用"的具体原因都在 manager 里给。
		if _, ok := s.runnerRegistry.get(project.Runner); !ok {
			writeError(w, http.StatusConflict, &runnerOfflineError{RunnerID: project.Runner})
			return
		}
	}

	// 加载已保存配置
	cfg, err := s.loadRunConfig(r.Context(), projectID)
	if err != nil {
		writeError(w, 500, err)
		return
	}

	// 用请求体覆盖：前端只传 selectedCommandId（本次要跑哪一条）。也兼容旧写法 ——
	// 请求体直接给一条 command，临时跑一次（不落库），用于"改一条命令试一下"。
	// 注意旧写法里 envVars 的语义变了：过去是整包替换全局变量，现在是作为这条临时命令的
	// 专属变量**叠加**在全局之上（同名覆盖），与保存下来的多条命令完全一致。
	var req RunConfig
	if r.Body != http.NoBody {
		if !decode(w, r, &req) {
			return
		}
		if command := strings.TrimSpace(req.Command); command != "" && strings.TrimSpace(req.SelectedCommandID) == "" {
			cfg.Commands = append(cfg.Commands, RunCommand{ID: adHocRunCommandID, Command: command, EnvVars: req.EnvVars})
			req.SelectedCommandID = adHocRunCommandID
			if req.WorkDir != "" {
				cfg.WorkDir = req.WorkDir
			}
			if req.ExecutionTarget != "" {
				cfg.ExecutionTarget = req.ExecutionTarget
			}
		}
	}
	// WSL 项目的执行环境恒为 WSL。旧版保存过 windows 目标的配置在这里直接归位：
	// 运行页对 WSL 项目已锁定该选项，若仍按配置报错，用户没有任何办法改回来。
	if projectRunUsesWSLExec(project.Runner) {
		cfg.ExecutionTarget = RunExecutionTargetWSL
	}

	selected, err := cfg.resolveRunCommand(strings.TrimSpace(req.SelectedCommandID))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if cfg.EnvVars == nil {
		cfg.EnvVars = map[string]string{}
	}

	workspaceProject := project
	workspaceProject.Path = resolved.Workspace.Path
	if err := s.validateProjectRunConfigWithWorktree(r.Context(), workspaceProject, cfg); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	runner, err := s.projectRunManagerForWorkspace(r.Context(), project, resolved.Workspace.Path)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("项目不存在"))
			return
		}
		if errors.Is(err, errWSLProjectRunUnavailable) {
			writeError(w, http.StatusServiceUnavailable, err)
			return
		}
		if offline, ok := err.(*runnerOfflineError); ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runner_offline", "code": "runner_offline", "runnerId": offline.RunnerID})
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// Starting a local/WSL/SSH process may perform external I/O. The runner's
	// own operation mutex and retired state protect this operation; do not keep
	// the global lifecycle lock while waiting for it.
	s.projectLifecycleMu.Unlock()
	locked = false
	if err := runner.StartWithConfig(s.runtimeCtx, resolved.Workspace.Path, cfg.WorkDir, selected.Command, mergedRunEnvVars(cfg.EnvVars, selected), cfg.ExecutionTarget); err != nil {
		writeError(w, 409, err)
		return
	}
	writeJSON(w, 202, map[string]string{"status": "starting"})
}

func (s *Server) stopProjectRun(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	if !s.requireRunProject(w, r) {
		return
	}
	resolved, err := s.resolveRequestWorkspaceFromRequest(r)
	if err != nil {
		writeProjectResolveError(w, err)
		return
	}
	s.runManagersMu.RLock()
	runner, ok := s.runManagers[runManagerKeyForWorkspace(projectID, resolved.Workspace)]
	s.runManagersMu.RUnlock()
	if !ok {
		writeError(w, 404, fmt.Errorf("进程未在运行"))
		return
	}
	if err := runner.Stop(); err != nil {
		writeError(w, 409, err)
		return
	}
	writeJSON(w, 202, map[string]string{"status": "stopping"})
}

func (s *Server) restartProjectRun(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	s.ensureProjectRunWSLRunner(r, projectID)
	s.projectLifecycleMu.Lock()
	locked := true
	defer func() {
		if locked {
			s.projectLifecycleMu.Unlock()
		}
	}()
	resolved, err := s.resolveRequestWorkspaceFromRequest(r)
	project := resolved.Project
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, 404, fmt.Errorf("项目不存在"))
			return
		}
		writeError(w, 500, err)
		return
	}
	if err := s.preflightWSLProjectRun(project, resolved.Workspace.Path); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errWSLProjectRunUnavailable) {
			status = http.StatusServiceUnavailable
		}
		writeError(w, status, err)
		return
	}
	releaseAdmission, admissionErr := s.beginWorkspaceOperationAtPath(project, resolved.Workspace.Path, "project-run-request")
	if admissionErr != nil {
		writeError(w, projectRunAdmissionStatus(admissionErr), admissionErr)
		return
	}
	defer releaseAdmission()
	if !isLocalRunnerID(project.Runner) && !projectRunUsesWSLExec(project.Runner) {
		if _, ok := s.runnerRegistry.get(project.Runner); !ok {
			writeError(w, http.StatusConflict, &runnerOfflineError{RunnerID: project.Runner})
			return
		}
	}
	cfg, err := s.loadRunConfig(r.Context(), projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 与启动一致：请求体只带 selectedCommandId，指明重启后跑哪一条；不带则用配置里
	// 持久化的选中项。
	var req RunConfig
	if !decodeOptional(w, r, &req) {
		return
	}
	// 与启动一致：WSL 项目的执行环境恒为 WSL，旧配置里的 windows 目标在此归位。
	if projectRunUsesWSLExec(project.Runner) {
		cfg.ExecutionTarget = RunExecutionTargetWSL
	}
	selected, err := cfg.resolveRunCommand(strings.TrimSpace(req.SelectedCommandID))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if cfg.EnvVars == nil {
		cfg.EnvVars = map[string]string{}
	}
	workspaceProject := project
	workspaceProject.Path = resolved.Workspace.Path
	if err := s.validateProjectRunConfigWithWorktree(r.Context(), workspaceProject, cfg); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	runner, err := s.projectRunManagerForWorkspace(r.Context(), project, resolved.Workspace.Path)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("项目不存在"))
			return
		}
		if errors.Is(err, errWSLProjectRunUnavailable) {
			writeError(w, http.StatusServiceUnavailable, err)
			return
		}
		if offline, ok := err.(*runnerOfflineError); ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runner_offline", "code": "runner_offline", "runnerId": offline.RunnerID})
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.projectLifecycleMu.Unlock()
	locked = false
	if err := runner.RestartWithConfig(s.runtimeCtx, resolved.Workspace.Path, cfg.WorkDir, selected.Command, mergedRunEnvVars(cfg.EnvVars, selected), cfg.ExecutionTarget); err != nil {
		writeError(w, 409, err)
		return
	}
	writeJSON(w, 202, map[string]string{"status": "starting"})
}

func (s *Server) getProjectRunStatus(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	if !s.requireRunProject(w, r) {
		return
	}
	resolved, err := s.resolveRequestWorkspaceFromRequest(r)
	if err != nil {
		writeProjectResolveError(w, err)
		return
	}
	s.runManagersMu.RLock()
	runner, ok := s.runManagers[runManagerKeyForWorkspace(projectID, resolved.Workspace)]
	s.runManagersMu.RUnlock()
	if !ok {
		writeJSON(w, 200, RunStatusResponse{Status: RunStatusStopped, RecentLogs: []LogEntry{}})
		return
	}
	writeJSON(w, 200, runner.StatusSnapshot())
}

func (s *Server) clearProjectRunLogs(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	if !s.requireRunProject(w, r) {
		return
	}
	resolved, err := s.resolveRequestWorkspaceFromRequest(r)
	if err != nil {
		writeProjectResolveError(w, err)
		return
	}
	s.runManagersMu.RLock()
	runner, ok := s.runManagers[runManagerKeyForWorkspace(projectID, resolved.Workspace)]
	s.runManagersMu.RUnlock()
	if !ok {
		writeJSON(w, http.StatusOK, RunStatusResponse{Status: RunStatusStopped, RecentLogs: []LogEntry{}})
		return
	}
	runner.ClearLogs()
	writeJSON(w, http.StatusOK, runner.StatusSnapshot())
}

// subscribeRunLogs 处理 WebSocket 日志订阅。
func (s *Server) subscribeRunLogs(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	resolved, resolveErr := s.resolveRequestWorkspaceFromRequest(r)
	if resolveErr != nil {
		writeProjectResolveError(w, resolveErr)
		return
	}
	managerKey := runManagerKeyForWorkspace(projectID, resolved.Workspace)
	path := "/ws/projects/" + projectID + "/run"
	if !s.requireRunProject(w, r) {
		return
	}
	if !s.beginWebSocketSubscription(w) {
		return
	}
	defer s.websocketWG.Done()

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	if s.isClosing() {
		initiateWebSocketClose(conn, websocket.CloseGoingAway, "server shutting down")
		waitForWebSocketClose(conn)
		return
	}
	stopHeartbeat := startWebSocketHeartbeat(conn, path)

	sub := &runLogSubscriber{conn: conn, send: make(chan LogEntry, runLogSubscriberQueueSize)}
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for entry := range sub.send {
			_ = conn.SetWriteDeadline(time.Now().Add(runLogWriteTimeout))
			if err := conn.WriteJSON(entry); err != nil {
				logWebSocketDisconnect(path, err)
				_ = conn.Close()
				return
			}
		}
	}()
	if !s.registerRunLogSubscriber(r.Context(), managerKey, sub) {
		stopHeartbeat()
		sub.closeWithStatus(websocket.CloseGoingAway, "project log stream unavailable")
		waitForWebSocketClose(conn)
		<-writerDone
		return
	}

	defer func() {
		stopHeartbeat()
		s.runLogSubMu.Lock()
		delete(s.runLogSubscribers[managerKey], conn)
		s.runLogSubMu.Unlock()
		sub.close()
		_ = conn.Close()
		<-writerDone
	}()

	// 读取循环检测断开
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			logWebSocketDisconnect(path, err)
			return
		}
	}
}

// registerRunLogSubscriber adds a subscriber at the same log order point used
// by emitLog. History is queued before any later live entry can be enqueued.
func (s *Server) registerRunLogSubscriber(ctx context.Context, managerKey string, sub *runLogSubscriber) bool {
	s.runManagersMu.Lock()
	defer s.runManagersMu.Unlock()
	if _, err := s.getProjectByID(ctx, strings.SplitN(managerKey, "|", 2)[0]); err != nil {
		return false
	}
	runner := s.runManagers[managerKey]
	if runner == nil {
		return s.addRunLogSubscriber(managerKey, sub, nil)
	}
	registered := false
	runner.registerLogSubscriber(func(history []LogEntry) {
		registered = s.addRunLogSubscriber(managerKey, sub, history)
	})
	return registered
}

// addRunLogSubscriber atomically checks the service lifecycle and records the
// subscription, so Server.Close either observes this connection or rejects it.
func (s *Server) addRunLogSubscriber(projectID string, sub *runLogSubscriber, history []LogEntry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.runLogSubMu.Lock()
	defer s.runLogSubMu.Unlock()
	for _, entry := range history {
		sub.send <- entry
	}
	if s.runLogSubscribers[projectID] == nil {
		s.runLogSubscribers[projectID] = map[*websocket.Conn]*runLogSubscriber{}
	}
	s.runLogSubscribers[projectID][sub.conn] = sub
	return true
}

// broadcastRunLog enqueues logs without allowing a slow client to block a
// project process. A full queue disconnects that subscriber.
func (s *Server) broadcastRunLog(projectID string, entry LogEntry) {
	toClose := make([]*runLogSubscriber, 0)
	s.runLogSubMu.Lock()
	for conn, sub := range s.runLogSubscribers[projectID] {
		select {
		case sub.send <- entry:
		default:
			delete(s.runLogSubscribers[projectID], conn)
			toClose = append(toClose, sub)
		}
	}
	s.runLogSubMu.Unlock()
	for _, sub := range toClose {
		log.Printf("[ws] /ws/projects/%s/run subscriber queue full; closing slow client", projectID)
		go sub.closeWithStatus(websocket.CloseTryAgainLater, "client is too slow")
	}
}

func (s *Server) closeProjectRunLogSubscribers(projectID string) {
	s.runLogSubMu.Lock()
	var subs []*runLogSubscriber
	for key, entries := range s.runLogSubscribers {
		if key != projectID && !strings.HasPrefix(key, projectID+"|") {
			continue
		}
		for _, sub := range entries {
			subs = append(subs, sub)
		}
		delete(s.runLogSubscribers, key)
	}
	s.runLogSubMu.Unlock()
	var closeWG sync.WaitGroup
	closeWG.Add(len(subs))
	for _, sub := range subs {
		go func(sub *runLogSubscriber) {
			defer closeWG.Done()
			sub.closeWithStatus(websocket.CloseGoingAway, "project log stream closed")
		}(sub)
	}
	closeWG.Wait()
}

func (s *Server) closeAllRunLogSubscribers() {
	s.runLogSubMu.Lock()
	all := make([]*runLogSubscriber, 0)
	for _, subs := range s.runLogSubscribers {
		for _, sub := range subs {
			all = append(all, sub)
		}
	}
	s.runLogSubscribers = map[string]map[*websocket.Conn]*runLogSubscriber{}
	s.runLogSubMu.Unlock()
	var closeWG sync.WaitGroup
	closeWG.Add(len(all))
	for _, sub := range all {
		go func(sub *runLogSubscriber) {
			defer closeWG.Done()
			sub.closeWithStatus(websocket.CloseGoingAway, "server shutting down")
		}(sub)
	}
	closeWG.Wait()
}

// performAgentUpdate 按"该工具当前是怎么装上的"选升级路径（docs/42 §6.3）。
//
// 平台（或系统 npm）装的 → 直接重装最新版：布局是我们能算出来的，确定性最高，
// 而且与"安装"走同一条代码，于是不存在两条路行为不一致的可能。
// 只有**用户自己用官方安装器装的**才交给 CLI 自带的 update —— 那种布局我们不知道，
// 硬去猜会猜错，而猜错的表现是"升级之后跑不起来"。
//
// 最后一档还有一次兜底：CLI 自带的 update 失败之后，若实测确认这份工具是 npm 全局
// 装的，改用平台自己的 npm 原地重装（见 agent_update_fallback.go）。它不是"多试一次"
// —— 在 Windows + Node ≥ 22 上，npm 全局装的 CLI 走 update 是**必然**失败的。
//
// 注意这里**不**做闸门：调用方（updateAgent / installAgentFor）已经持有了。
func (s *Server) performAgentUpdate(ctx context.Context, runnerID, agentID string, runner AgentRunner) (string, string, error) {
	// 平台装的（登记为 npm 类）一律走"重装最新版"：布局是我们定的，直接指定包与
	// 版本确定性最高，而且 install 与 update 变成同一条代码路径（docs/42 §6.3）。
	// 用户自己装的先走 CLI 自带的 update（既有行为），失败了再由下面的兜底接手。
	recorded, hasRecord, err := s.recordedInstallation(ctx, runnerID, agentID)
	if err != nil {
		// 读不到登记就不知道"这份工具是怎么装上的"，也就不知道能不能接管升级 ——
		// 这时**不能**退化成"让 CLI 自己 update"（那可能改错东西），如实报错。
		return "", "", err
	}
	if hasRecord && (recorded.InstallKind == installKindNpmManaged || recorded.InstallKind == installKindNpmSystem) {
		installation, err := s.installAgentCLIFor(ctx, runnerID, agentID, "latest")
		if err != nil {
			// 登记了版本但升级失败时，previous 仍要如实报出来。
			return recorded.Version, "", err
		}
		return recorded.Version, installation.Version, nil
	}
	previous, current, err := runner.Update(ctx)
	if err == nil {
		return previous, current, nil
	}
	// 原生分发的工具（官方安装器）不经过 npm 编排：repairAgentViaNpm 会去确认一个
	// 不存在的 npm 包，报出的"已改用平台 npm 原地重装"也是假的。原样报出 CLI 的错误。
	if entry, ok := agentByID(agentID); ok && entry.InstallKind != InstallKindNpmGlobal {
		return previous, "", err
	}
	// 只有**本机**才尝试接手：跨端的 npm 在哪、装到哪个 prefix 由目标环境自己报
	// （installAgentCLICross），本机这套在那边不成立。这一档原样报出 CLI 的错，
	// 不追加任何本机才有的措辞。
	if !isLocalRunnerID(runnerID) {
		return previous, "", err
	}
	// CLI 自带的 update 失败了。若这份工具**实测**确实是 npm 全局装的，就用平台
	// 自己的 npm 原地重装一次 —— 理由见 agent_update_fallback.go（Windows 上
	// `claude update` 会把一次必然失败的进程启动报成"npm registry 不可达"）。
	//
	// 确认不了来源（pnpm / bun / 官方安装器）时 repairAgentViaNpm 会拒绝，于是
	// 报出去的是"CLI 的原文 + 为什么没有接手"—— 绝不为了"能升级"而另装第二份。
	installation, repairErr := s.repairAgentViaNpm(ctx, runnerID, agentID)
	if repairErr != nil {
		return previous, "", fmt.Errorf("%w；已改用平台 npm 原地重装，同样失败：%v", err, repairErr)
	}
	// 修复成功也登记了安装，于是下一次升级直接走上面那段确定性路径。
	return previous, installation.Version, nil
}

// installAgentFor 是 POST /api/runners/{runnerID}/agents/{agentID}/install。
//
// 与升级共用同一个闸门与同一条 npm 路径；差别只有"允许指定版本"这一点，
// 而版本号要过白名单（parseSemver）才允许拼进命令。
func (s *Server) installAgentFor(w http.ResponseWriter, r *http.Request, runnerID, agentID string) {
	entry, ok := agentByID(agentID)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Errorf("不支持的工具 %s", agentID))
		return
	}
	if !entry.SupportsInstall {
		writeError(w, http.StatusNotImplemented, fmt.Errorf("%s 不在平台内安装", entry.Name))
		return
	}
	// 跨端安装 = 在别人的机器上执行任意 npm 包代码并落一整套运行时，因此**必须**
	// 先有逐主机授权（docs/42 §9.1）。界面不给按钮不等于 API 会拒绝 —— 闸门只能
	// 落在服务端这一侧，否则"逐主机授权"就只是一句界面文案。
	if !s.remoteInstallAllowed(r.Context(), runnerID) {
		writeError(w, http.StatusForbidden, fmt.Errorf("尚未授权在 %s 上安装；请先在该主机上确认一次", runnerID))
		return
	}
	var request struct {
		Version string `json:"version"`
	}
	if !decodeOptional(w, r, &request) {
		return
	}

	release, ok := s.beginAgentMaintenance(w, r, runnerID, agentID, entry.Name)
	if !ok {
		return
	}
	defer release()

	installCtx, cancel := context.WithTimeout(s.runtimeCtx, s.config.agentUpdateTimeout())
	defer cancel()
	// 审计的 from 要读**这次操作之前**的版本：原先两端都填安装结果，
	// 审计里看不出"从哪个版本换到了哪个版本"。
	previousVersion := ""
	if recorded, _, err := s.recordedInstallation(installCtx, runnerID, agentID); err == nil {
		previousVersion = recorded.Version
	}

	installation, err := s.installAgentCLIFor(installCtx, runnerID, agentID, request.Version)
	if err != nil {
		// 失败也留痕：往一台机器上装东西失败，与成功一样需要可追溯 ——
		// 尤其是跨端（那是别人的生产机器）。
		_ = s.recordInstallAudit(installCtx, installAuditEntry{
			RunnerID: runnerID, AgentID: agentID, Action: "install",
			FromVersion: previousVersion, Result: "failed", Detail: errorText(err),
		})
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.recordInstallAudit(installCtx, installAuditEntry{
		RunnerID: runnerID, AgentID: agentID, Action: "install",
		FromVersion: previousVersion, ToVersion: installation.Version, Result: "succeeded",
	}); err != nil {
		// 说清"已经装好了、只是没记上"：否则用户会以为失败而重装一遍。
		writeError(w, http.StatusInternalServerError,
			fmt.Errorf("%s 已安装（%s），但审计记录写入失败：%w", entry.Name, installation.Version, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":     true,
		"version":     installation.Version,
		"binaryPath":  installation.BinaryPath,
		"installKind": installation.InstallKind,
	})
}
