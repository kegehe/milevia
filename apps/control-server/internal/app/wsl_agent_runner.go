package app

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// wslAgentRunner 在 Windows 服务端下为 wsl-local 项目跨到 WSL 侧执行 Claude/Codex CLI。
// 它只在服务端运行于 Windows 且探测到 WSL 时被构造（见 app.go New()）。与
// windowsAgentRunner（WSL→Windows 方向）对称，本 runner 方向为 Windows→WSL。
//
// 执行能力分级：
//   - 就绪探测 / 版本 / 更新检查：经 wsl.exe -d <distro> -e sh -c '...' 真实探测，绝不
//     静默回退 Windows 侧。
//   - Claude 长驻会话（StartSession）与一次性 Run、Codex 一次性 Run：经 wsl.exe 包裹
//     claude/codex，stdin/stdout 双向管道转发，terminateProcessGroup 回收进程树。
//
// 复用 claudeCLIRunner / codexCLIRunner 的纯方法（args/sessionArgs/profileLaunch/
// readOutput/readStderr/approvalHookCommand）组装参数与解析输出，仅进程拉起部分由
// 本 runner 自行实现为 wsl.exe 版本，避免改动现有 runner 的执行路径。
type wslAgentRunner struct {
	config          Config
	distro          string           // 探测到的默认发行版，如 "Ubuntu"
	claude          *claudeCLIRunner // 复用 args/sessionArgs/profileLaunch/readOutput/readStderr
	codex           *codexCLIRunner  // 复用 codex Run 的 profileLaunch/args 组装
	codexSkillsRoot string           // WSL 用户级 Codex skills 的 Windows UNC 路径

	// background 是后台刷新用的生命周期上下文（服务端 runtimeCtx），不受任何单个请求
	// 的取消影响；为零值时退回 context.Background()（仅测试会走到）。
	background context.Context
	// probeFn 执行一次真实探测，默认是 wslBridgeProbe；抽成字段是为了让测试注入假探测。
	probeFn func(ctx context.Context, command string) (string, error)

	mu     sync.Mutex
	probes map[string]wslProbeEntry

	nodeBinMu       sync.Mutex
	nodeBin         string
	nodeBinResolved bool
	nodeBinLookup   chan struct{}
}

// wslProbeEntry 是一次 WSL 探测的缓存条目。
type wslProbeEntry struct {
	at      time.Time // 写入时刻
	value   string    // stdout（已 TrimSpace）；就绪类探测用 ready 判定
	ready   bool      // err == nil
	has     bool      // 是否探测过：区分"从未探测"与"探测过但失败"
	command string    // 该探测键对应的命令，供保活唤醒后按需重探
	// done 非 nil 表示该键有一次探测在飞，关闭即结束。它同时充当 singleflight：
	// 同一时刻每个键最多一个 wsl.exe，无论是首次探测还是后台刷新。
	done chan struct{}
}

// fresh 报告条目是否还在保鲜期内。失败结果用更短的 TTL，免得一次冷启动超时把
// "不可用"钉住太久；成功结果可以缓存久一些，因为 CLI 是否安装几秒内不会变。
func (e wslProbeEntry) fresh(now time.Time) bool {
	if !e.has {
		return false
	}
	ttl := wslProbeFreshTTL
	if !e.ready {
		ttl = wslProbeFailureTTL
	}
	return now.Sub(e.at) < ttl
}

// 探测缓存的保鲜期与超时。
//
// 背景（真机实测）：WSL2 发行版空闲后会自动 Stopped，之后每个 wsl.exe 调用都要付
// 冷启动代价。旧实现有两条互相叠加的坑：wslBridgeProbe 的兜底超时只有 5s（冷启动
// 必然撞墙），而 cachedReady 把"失败"也按 5s 缓存；claudeVersion / codexVersion /
// codexModelCatalog 更是完全没有缓存。结果是冷启动窗口内 /api/runners、
// /api/runners/{id}/status、/api/projects/availability 一律稳定 5s 起，把前端那 6 条
// HTTP/1.1 连接占满，用户在项目页的其它请求只能排队，15s/30s 双双超时。
//
// 现在统一走 stale-while-revalidate：缓存过期但已有旧值时**立即返回旧值**并在后台
// 刷新，请求线程永不等待 WSL；只有"从未探测过"才同步探测，且用较宽的超时对接冷启动。
const (
	// wslProbeFreshTTL 是成功探测结果的保鲜期。
	wslProbeFreshTTL = 60 * time.Second
	// wslProbeFailureTTL 是失败探测结果的保鲜期，取得比成功短。
	//
	// 取舍：这是"新鲜但慢"与"陈旧但快"之间的选择。旧实现每次过期都同步重探，冷启动
	// 时每个点位都要等 5s（实测冷启动一次 wsl.exe 要 7s 以上），把前端那 6 条 HTTP/1.1
	// 连接占满 —— 那正是要修的故障。代价是缓存的 false 最多"陈旧"这么久：像
	// sendMessage 的就绪闸门（app.go）会据此回 503，用户重试一次即可（后台刷新通常
	// 在一秒内就把真值写回）。保活常驻 WSL 之后，这种冷启动窗口本身也很少见。
	wslProbeFailureTTL = 10 * time.Second
	// wslProbeFirstTimeout 是"从未探测过"时同步探测的超时，需覆盖 WSL 冷启动。
	wslProbeFirstTimeout = 20 * time.Second
	// wslProbeRefreshTimeout 是后台刷新的超时，不在请求路径上，可以给得更宽。
	wslProbeRefreshTimeout = 30 * time.Second
)

// 探测键与命令。同一个探测键只缓存一份结果：`codex --version` 同时回答"就绪吗"
// （跑得起来才算就绪）与"版本号是多少"，共用一个键，避免同一条命令探两次。
const (
	wslProbeKeyClaudeReady   = "claude-ready"
	wslProbeKeyClaudeVersion = "claude-version"
	wslProbeKeyCodexCLI      = "codex-cli"
	wslProbeKeyCodexModel    = "codex-default-model"
	wslProbeKeyCodexCatalog  = "codex-model-catalog"

	wslProbeCommandClaudeAuth   = "claude auth status"
	wslProbeCommandClaudeVer    = "claude --version"
	wslProbeCommandCodexVer     = "codex --version"
	wslProbeCommandCodexModel   = `codex_home="${CODEX_HOME:-$HOME/.codex}"; cat "$codex_home/config.toml" 2>/dev/null`
	wslProbeCommandClaudeConfig = `claude_config_dir="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"; cat "$claude_config_dir/settings.json" 2>/dev/null`
	wslProbeCommandCodexCat     = "codex debug models"
)

// newWSLAgentRunner 构造 WSL runner。background 是后台刷新用的生命周期上下文，
// 传 nil 时退回 context.Background()（测试用）。
func newWSLAgentRunner(config Config, distro string, background context.Context) *wslAgentRunner {
	claude := &claudeCLIRunner{config: config}
	// WSL 内 claude 通过 sh 执行审批 hook，hook 经 stdin 接收 JSON（非 argv）。
	// 把 Windows 侧 ApprovalHook 可执行文件转为 /mnt/<盘符>/... 互操作路径，WSL 默认
	// 开启互操作即可直接执行 .exe；用引号包裹以容忍路径含空格。
	if config.ApprovalHook != "" {
		hook := config.ApprovalHook
		claude.approvalHookOverride = func() string {
			return `"` + windowsToWSLMntPath(hook) + `"`
		}
	}
	runner := &wslAgentRunner{
		config:     config,
		distro:     distro,
		claude:     claude,
		codex:      &codexCLIRunner{config: config},
		background: background,
		probes:     map[string]wslProbeEntry{},
	}
	runner.probeFn = runner.wslBridgeProbe
	return runner
}

// backgroundContext 返回后台刷新应使用的上下文。
func (r *wslAgentRunner) backgroundContext() context.Context {
	if r.background != nil {
		return r.background
	}
	return context.Background()
}

// wslPathPrefix 返回在 WSL 内把平台托管/原生 npm bin 目录前置到 PATH 的 shell 语句前缀。
//
// 背景：wsl.exe 不会继承 Windows 侧 PATH，而是为默认 shell 重建一份，且会把 Windows
// npm 全局目录（/mnt/c/Users/.../AppData/Roaming/npm）混进 PATH 并置于用户原生目录之前。
// 于是 WSL 内裸 `codex` 会命中 Windows 那个 npm shim——它在 Linux 平台缺
// @openai/codex-linux-x64 可选二进制，一跑即抛 "Missing optional dependency"。用户原生
// 目录（$HOME/.npm-global/bin、$HOME/.local/bin、$HOME/.opencode/bin）里的同名单文件
// 才是可在 Linux 执行的版本；平台装的则落在托管 npm-global/bin。探测与运行都前置这些
// 目录，保证"WSL 项目用 WSL 原生那一份"，不被 Windows shim 劫持。
func (r *wslAgentRunner) wslPathPrefix() string {
	prefix, _ := r.wslPathPrefixContext(context.Background())
	return prefix
}

func (r *wslAgentRunner) wslPathPrefixContext(ctx context.Context) (string, error) {
	nodeBin, err := r.zshNodeBinContext(ctx)
	if err != nil {
		return "", err
	}
	// $HOME 必须在双引号里展开；nodeBin 由 zsh 解析出来，单独用 shellQuote 保护。
	prefix := `export PATH="` + crossManagedPathValue + `:$PATH"`
	if nodeBin == "" {
		return prefix, nil
	}
	return "export PATH=" + shellQuote(nodeBin) + `:` + crossManagedPathValue + `:$PATH`, nil
}

func (r *wslAgentRunner) zshNodeBinContext(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	r.nodeBinMu.Lock()
	if r.nodeBinResolved {
		nodeBin := r.nodeBin
		r.nodeBinMu.Unlock()
		return nodeBin, nil
	}
	done := r.nodeBinLookup
	if done == nil {
		done = make(chan struct{})
		r.nodeBinLookup = done
		// Discovery remains shared and may populate the cache after a request
		// times out; each waiter independently respects its own deadline.
		go func() {
			nodeBin := r.resolveZshNodeBin()
			r.nodeBinMu.Lock()
			r.nodeBin = nodeBin
			r.nodeBinResolved = true
			r.nodeBinLookup = nil
			close(done)
			r.nodeBinMu.Unlock()
		}()
	}
	r.nodeBinMu.Unlock()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-done:
		r.nodeBinMu.Lock()
		nodeBin := r.nodeBin
		r.nodeBinMu.Unlock()
		return nodeBin, nil
	}
}

func (r *wslAgentRunner) resolveZshNodeBin() string {
	ctx, cancel := context.WithTimeout(r.backgroundContext(), 10*time.Second)
	defer cancel()
	wslPath, err := wslExePath()
	if err != nil {
		return ""
	}
	cmd := exec.CommandContext(ctx, wslPath, "-d", r.distro, "-e", "zsh", "-ic", "command -v node")
	out, _, err := runProbeCommandStreamsLimit(ctx, cmd, 8<<10)
	if err != nil {
		return ""
	}
	for lines := strings.Split(strings.TrimSpace(string(out)), "\n"); len(lines) > 0; lines = lines[:len(lines)-1] {
		node := strings.TrimSpace(lines[len(lines)-1])
		if strings.HasPrefix(node, "/") && strings.HasSuffix(node, "/bin/node") {
			return strings.TrimSuffix(node, "/node")
		}
	}
	return ""
}

// wslBridgeProbe 在 WSL 内执行一条 sh 命令，返回 stdout 文本（UTF-8）。找不到 wsl.exe
// 或命令失败均如实返回错误，不降级为 Windows 侧。执行前先施加 wslPathPrefix，使
// claude/codex 就绪与版本探测解析到 WSL 原生二进制，而非 Windows 挂载的 npm shim。
//
// ctx 无截止时间时兜底 5s —— 调用方都应自行给出超时：探测缓存（probe）走
// wslProbeFirstTimeout / wslProbeRefreshTimeout，跨端 MCP 检查走 mcpRuntimeCheckTimeout。
// 这条兜底只防"忘了传超时"把请求挂死。
func (r *wslAgentRunner) wslBridgeProbe(ctx context.Context, command string) (string, error) {
	probeCtx := ctx
	if _, hasDeadline := probeCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		probeCtx, cancel = context.WithTimeout(probeCtx, 5*time.Second)
		defer cancel()
	}
	if command == wslProbeCommandCodexCat {
		return r.crossRunLimited(probeCtx, command, codexModelCatalogOutputLimit)
	}
	wslPath, err := wslExePath()
	if err != nil {
		return "", fmt.Errorf("无法访问 wsl.exe：%w", err)
	}
	prefix, err := r.wslPathPrefixContext(probeCtx)
	if err != nil {
		return "", err
	}
	full := prefix + ";" + command
	cmd := exec.CommandContext(probeCtx, wslPath, "-d", r.distro, "-e", "sh", "-c", full)
	configureProcessGroup(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("WSL 探测失败：%s: %w", strings.TrimSpace(string(out)), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// probe 返回某个探测键的结果，走 stale-while-revalidate：
//
//   - 缓存还在保鲜期内 → 直接返回；
//   - 已过期但探测过 → **立即返回旧值**，同时确保后台有一次刷新在飞；
//   - 从未探测过 → 起一次探测，最多等调用方自己的 deadline。
//
// 三条共同点：**探测本身跑在生命周期上下文上，永远不会被某个调用方的取消带走**。
// 这不只是省事：缓存是共享状态，如果它的产出取决于"最先发起的那个请求有多有耐心"，
// 那么冷启动时每个提前放弃的请求都会把已经跑了一半的探测丢掉，下一个调用者还得从头
// 再等一遍（wsl.exe 冷启动实测 7s 起）。调用方等不等得起只决定它自己拿到什么，不决定
// 缓存写不写、别人要不要重来。
//
// 同一个探测键同一时刻最多一个在飞（singleflight）：真机上一次探测就是一次跨端进程
// 创建，项目页一次会并发打好几个读接口，不去重就会叠成一串 wsl.exe。
func (r *wslAgentRunner) probe(ctx context.Context, key, command string) wslProbeEntry {
	cached, done := r.beginProbe(key, command)
	if done == nil {
		return *cached
	}
	// 从未探测过：必须给个答案，但只等调用方自己的预算，超了就如实说"还没结论"。
	select {
	case <-done:
		r.mu.Lock()
		result := r.probes[key]
		r.mu.Unlock()
		return result
	case <-ctx.Done():
		return wslProbeEntry{command: command}
	}
}

// beginProbe 在**同一次加锁**里决定这次调用该怎么走：命中缓存 / 返回旧值并确保后台刷新 /
// 需要等一次首次探测。
//
// 读条目与发起探测必须落在同一把锁内。分两次加锁的话，两次之间别的 goroutine 可能已经
// 探完并把结果写进缓存，这里却又拉起一次多余的 wsl.exe —— 这正是偶发多探一次的根因
// （TestWSLProbeCacheSingleflightsFirstProbe 钉的就是它，单跑 -race 十次才会撞上一次）。
// done 为 nil 时返回的是可直接使用的缓存快照。
func (r *wslAgentRunner) beginProbe(key, command string) (*wslProbeEntry, chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.probes[key]
	if entry.fresh(time.Now()) {
		return &entry, nil
	}
	if entry.has {
		r.startProbeLocked(key, command, wslProbeRefreshTimeout)
		return &entry, nil
	}
	return nil, r.startProbeLocked(key, command, wslProbeFirstTimeout)
}

// startProbe 确保该探测键有一次在飞的探测，返回它的完成信号；已有在飞的直接复用。
func (r *wslAgentRunner) startProbe(key, command string, timeout time.Duration) chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.startProbeLocked(key, command, timeout)
}

// startProbeLocked 是 startProbe 的"调用方已持锁"版本：起一个后台探测（backgroundContext
// 生命周期上下文，超时由 timeout 控制），结束后清掉在飞标记、关闭 done 并唤醒等待者。
// 写缓存在关闭 done 之前完成，等到的调用者一定能看到新值。
func (r *wslAgentRunner) startProbeLocked(key, command string, timeout time.Duration) chan struct{} {
	entry := r.probes[key]
	if entry.done != nil {
		return entry.done
	}
	done := make(chan struct{})
	entry.done = done
	if entry.command == "" {
		entry.command = command
	}
	r.probes[key] = entry

	go func() {
		// 收尾用 defer：无论如何都要清掉在飞标记并放行等待者，否则这个探测键会永久卡在
		// "在飞"状态，之后每次调用都只能等到自己的 deadline。
		defer func() {
			r.mu.Lock()
			current := r.probes[key]
			current.done = nil
			r.probes[key] = current
			r.mu.Unlock()
			close(done)
		}()
		r.runProbe(r.backgroundContext(), key, command, timeout)
	}()
	return done
}

// runProbe 同步执行一次探测并写回缓存。timeout 与 ctx 的 deadline 取更早的那个。
//
// ctx 只应是生命周期上下文（见 startProbeLocked）。它到期意味着"这次没探出结论"，
// 而不是"探测对象不可用"，所以这种情况不写缓存 —— 否则服务停机时的一次半途而废，
// 会在失败保鲜期内把探测键钉成"不可用"。
func (r *wslAgentRunner) runProbe(ctx context.Context, key, command string, timeout time.Duration) wslProbeEntry {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	value, err := r.probeFn(probeCtx, command)
	entry := wslProbeEntry{at: time.Now(), value: strings.TrimSpace(value), ready: err == nil, has: true, command: command}
	if err != nil && ctx.Err() != nil {
		return entry
	}
	r.mu.Lock()
	// 保留并发置上的在飞标记：它归 startProbe 的收尾清，这里不覆盖。
	entry.done = r.probes[key].done
	r.probes[key] = entry
	r.mu.Unlock()
	return entry
}

// refreshFailedProbes 把此前失败的探测在后台重探一遍，供保活刚唤醒发行版之后调用。
//
// 刻意**只动失败的条目**、且不阻塞调用方：
//   - 清空整个缓存是不行的 —— 下一次请求就会从"命中缓存"退化成同步探测，把 WSL 冷启动
//     的时间又搬回请求路径上，正好是我们整套改动要消灭的东西；
//   - 成功的条目本来就还在保鲜期内，重探只是白拉起 wsl.exe。
//
// 唤醒前那些失败结果会被重探覆盖，用户不需要等 10s 的失败保鲜期自然过期。
func (r *wslAgentRunner) refreshFailedProbes() {
	// 先取快照再重探：逐个重探后若又失败，条目仍是"失败"状态，边遍历边补会变成
	// 后台无限重探。一次唤醒只重探一轮，下一轮由下一次保活触发。
	r.mu.Lock()
	pending := make(map[string]string)
	for key, entry := range r.probes {
		if entry.ready || entry.done != nil || entry.command == "" {
			continue
		}
		pending[key] = entry.command
	}
	r.mu.Unlock()
	// startProbe 自带 singleflight，重复触发不会叠加探测。
	for key, command := range pending {
		r.startProbe(key, command, wslProbeRefreshTimeout)
	}
}

// codexDefaultModel 返回 WSL 内 cli_managed（无档案模型）Codex 将使用的默认模型。
// WSL 内 codex 默认读 $HOME/.codex/config.toml；经 wslBridgeProbe 原样 cat 后按顶层
// model 键解析。读取/解析失败返回空串，调用方回退到仅显示工具名。探测缓存见 probe。
func (r *wslAgentRunner) codexDefaultModel(ctx context.Context) string {
	entry := r.probe(ctx, wslProbeKeyCodexModel, wslProbeCommandCodexModel)
	if !entry.ready {
		return ""
	}
	return codexModelFromConfig([]byte(entry.value))
}

func (r *wslAgentRunner) codexCLIConfig(ctx context.Context) CLIConfigSnapshot {
	entry := r.probe(ctx, wslProbeKeyCodexModel, wslProbeCommandCodexModel)
	if !entry.ready {
		return CLIConfigSnapshot{Source: "cli", SourceLabel: "WSL Codex CLI 配置", CredentialState: "unavailable", Error: "无法读取 WSL 内 Codex config.toml"}
	}
	view := parseCodexCLIConfig([]byte(entry.value))
	view.SourceLabel = "WSL Codex CLI 配置"
	view.Readable = true
	return view
}

func (r *wslAgentRunner) claudeCLIConfig(ctx context.Context) CLIConfigSnapshot {
	entry := r.probe(ctx, "claude-cli-config", wslProbeCommandClaudeConfig)
	if !entry.ready {
		return CLIConfigSnapshot{Source: "cli", SourceLabel: "WSL Claude Code CLI 配置", CredentialState: "unavailable", Error: "无法读取 WSL 内 Claude settings.json"}
	}
	view := parseClaudeCLIConfig([]byte(entry.value))
	view.SourceLabel = "WSL Claude Code CLI 配置"
	view.Readable = true
	return view
}

// codexModelCatalog 列出 WSL 内 Codex 的模型目录（modelCatalogRunner 实现）。
// 与 codexDefaultModel 一样经 wslBridgeProbe 拉起 WSL 内进程，失败即由调用方回退静态表。
func (r *wslAgentRunner) codexModelCatalog(ctx context.Context) ([]AgentModelOption, error) {
	entry := r.probe(ctx, wslProbeKeyCodexCatalog, wslProbeCommandCodexCat)
	if !entry.ready {
		return nil, errors.New("codex debug models unavailable in WSL")
	}
	options := parseCodexModelCatalog([]byte(entry.value))
	if len(options) == 0 {
		return nil, errors.New("codex debug models returned no usable model (wsl)")
	}
	return options, nil
}

func (r *wslAgentRunner) claudeReady(ctx context.Context) bool {
	// 与原版 claudeCLIRunner.Ready 语义一致：验证 WSL 内 claude 已安装且已登录
	// （auth status 可执行）。仅测 command -v 会误报未登录为就绪。
	return r.probe(ctx, wslProbeKeyClaudeReady, wslProbeCommandClaudeAuth).ready
}

func (r *wslAgentRunner) codexReady(ctx context.Context) bool {
	// 仅测 command -v 不够：WSL 的 PATH 混入的 Windows 挂载 npm shim 也能被找到，但它在
	// Linux 平台缺 codex-linux-x64，无法真正运行。故在施加 wslPathPrefix 后代真跑一遍
	// `codex --version`，能跑才判就绪，避免"假就绪→一跑就崩"。需先探测到默认发行版，
	// 否则 wslBridgeProbe 必失败、如实返回不可用。
	return r.probe(ctx, wslProbeKeyCodexCLI, wslProbeCommandCodexVer).ready
}

func (r *wslAgentRunner) claudeVersion(ctx context.Context) string {
	// 输出形如 "2.1.218 (Claude Code)"：归一化交给唯一那处实现（agentVersionFromOutput）。
	return agentVersionFromOutput(r.probe(ctx, wslProbeKeyClaudeVersion, wslProbeCommandClaudeVer).value)
}

func (r *wslAgentRunner) codexVersion(ctx context.Context) string {
	// 输出形如 "codex-cli 0.155.1"（产品名在**前**）。原先这里原样返回、由调用处
	// 再归一化一次；现在两个 runner 的 Version() 口径一致 —— 否则同一个 Codex
	// 在 Windows 上显示 0.155.1、在 WSL 上显示 "codex-cli 0.155.1"。
	return agentVersionFromOutput(r.probe(ctx, wslProbeKeyCodexCLI, wslProbeCommandCodexVer).value)
}

// ── crossShellRunner：目录驱动的工具（catalogAgentBackend 用）────────────────
//
// 这三个方法让 WSL runner 能按**目录条目**服务任意工具，而不是每个工具各加一组方法。
// Claude / Codex 的专属方法留在各自的位置：它们有额外语义（就绪要看登录态、探测键被
// 保活唤醒依赖），不属于这一层。

// crossProbe 在 WSL 内执行 `name args...` 并拿回 stdout，**走既有读数缓存**。
//
// 探测键按**命令**取，用同一个字符串：同一条命令在同一个 runner 上永远指同一件事，
// 因此天然与那些语义键（claude-version / codex-cli）不冲突，也不会两个工具用同一条
// 命令时重复探测。这里绕开缓存是**不行**的：这个方法会被 /api/runners 的每个工具
// 各调一次，而一次冷启动的 wsl.exe 实测 7s 起（见本文件顶部那段背景）。
func (r *wslAgentRunner) crossProbe(ctx context.Context, name string, args ...string) (string, bool) {
	command := wslNativeProbeCommand(name, args...)
	entry := r.probe(ctx, "agent-cmd:"+command, command)
	return entry.value, entry.ready
}

// wslNativeProbeCommand 拼出探测命令，并在其中钉住一条判据：
// **经 /mnt/ 命中的不算这台机器上的安装**。
//
// 为什么必须钉：WSL 的 PATH 里有 /mnt/c/...，而 Windows 的 npm 全局目录
// （/mnt/c/Users/<u>/AppData/Roaming/npm）也在其中。挂在那个目录下的命令**解析得到、
// 也跑得起来**（经 WSL 互操作拉起 Windows 的 node），可它是**另一台机器上的安装**：
// 2026-10-09 真机实测 `codebuddy --version` 在 WSL 里打印 2.162.0，而那个文件是
// /mnt/c/Users/.../AppData/Roaming/npm/codebuddy。
//
// 不加这条判据的后果有两层，都在管理页上：① 卡片把"WSL 里没装"说成"已安装 2.162.0"
// （那是假读数）；② 于是它走"可更新"那一档，给出一个会把升级落到 **Windows 那份**上的
// 按钮 —— 一台机器上的操作改了另一台机器的文件。与 wslPathPrefix 的注释同一条纪律：
// **WSL 项目就用 WSL 原生那一份**。
//
// 判据取解析结果而不是"PATH 里有没有 /mnt"：只从 PATH 里删掉 /mnt/* 会连带删掉
// 用户可能合法需要的其它 Windows 工具，而且改 PATH 是给整条执行链用的（同一份
// wslPathPrefix 也供会话使用）；这里只回答"这个命令在这台机器上是谁"。
//
// 用 `command -v` 而不是 `which`：前者是 sh 内建，任何发行版都有。
//
// 两条出口**都不打印任何东西**：探针只认 (值, 是否成功)，而 wslBridgeProbe 把 stderr
// 丢在 ExitError 里没人读（runProbe 只存 value/ready）—— 写一条没人读的输出，按本仓的
// 规矩就是缺陷。调用方那一档要说的"未安装或不可执行"由 agentUnavailableReasonText 出。
func wslNativeProbeCommand(name string, args ...string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, shellQuote(name))
	for _, arg := range args {
		parts = append(parts, shellQuote(arg))
	}
	return "cmd=$(command -v " + shellQuote(name) + " 2>/dev/null || true)\n" +
		`case "$cmd" in ""|/mnt/*) exit 127;; esac` + "\n" +
		"exec " + strings.Join(parts, " ")
}

// crossRun 在 WSL 内跑一段脚本（升级这类短命令）。
func (r *wslAgentRunner) crossRun(ctx context.Context, script string) (string, error) {
	return r.wslRunScript(ctx, script)
}

// crossProbeFresh 与 crossProbe 同义，但**同步真探一次**：不看缓存，也不复用在飞的
// 探测（freshProbeRunner 的 WSL 实现）。
//
// 只有升级那条路用它，而且是那条路上的**每一次**取版本（升级前、升级后的健康检查、
// 回滚后的核对）—— 缓存读数永远不会阻塞等待新值（见 probe 的三条分支），拿它当
// "升完级还健康吗"的判据等于永远判健康。
//
// 自己带 20s 上限：调用方给的 ctx 可能是整段升级的预算（分钟级），而这里要的只是一条
// 探测命令的答复；没有上限的话，一次 WSL 卡死会把升级流程连同回滚一起拖住。
func (r *wslAgentRunner) crossProbeFresh(ctx context.Context, name string, args ...string) (string, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, wslProbeFirstTimeout)
	defer cancel()
	value, err := r.probeFn(probeCtx, wslNativeProbeCommand(name, args...))
	return strings.TrimSpace(value), err == nil
}

// crossWhere 是"在哪台机器上"的说法，只用于报错文案。
func (r *wslAgentRunner) crossWhere() string { return "WSL 内" }

// 编译期钉住能力面：签名写歪了只会表现为"这个 runner 突然不支持目录驱动"（断言失败
// 落到 agentBackend 的"尚未接通"分支），而那是一条**看起来像数据问题**的静默降级。
var _ crossShellRunner = (*wslAgentRunner)(nil)

// 同上，freshProbeRunner 是**可选**接口，写歪了不会报错、只会静默退回缓存的旧读数
// （也就是升级后健康检查读到升级前的版本）。这条断言是它唯一的守卫。
var _ freshProbeRunner = (*wslAgentRunner)(nil)
var _ OpenCodeCapableRunner = (*wslAgentRunner)(nil)

// Ready implements AgentRunner（Claude 就绪，用于 claude 分发与 createProject 校验）。
func (r *wslAgentRunner) Ready(parent context.Context) bool { return r.claudeReady(parent) }

// CodexReady implements CodexCapableRunner，供 codexRunnerFor(wsl) 调用处断言。
func (r *wslAgentRunner) CodexReady(parent context.Context) bool { return r.codexReady(parent) }

// Version implements AgentRunner（Claude 版本）。
func (r *wslAgentRunner) Version(parent context.Context) string { return r.claudeVersion(parent) }

// CodexVersion implements CodexCapableRunner。
func (r *wslAgentRunner) CodexVersion(parent context.Context) string { return r.codexVersion(parent) }

// OpenCodeReady / OpenCodeVersion implement OpenCodeCapableRunner。
// 走目录驱动的 crossProbe（带缓存），能报出版本才算就绪；不把 /mnt/ 命中的
// Windows 安装算成 WSL 侧安装（判据在 wslNativeProbeCommand）。
func (r *wslAgentRunner) OpenCodeReady(parent context.Context) bool {
	return r.OpenCodeVersion(parent) != ""
}

func (r *wslAgentRunner) OpenCodeVersion(parent context.Context) string {
	out, ok := r.crossProbe(parent, "opencode", "--version")
	if !ok {
		return ""
	}
	return agentVersionFromOutput(out)
}

// CheckUpdate implements AgentRunner。与 claudeCLIRunner / sshRunner 语义一致：先取 WSL
// 内探测到的本机版本，再查 npm registry 最新版并比较。npm registry 版本号跨平台唯一，
// 故查询在本机执行即可（见 latestNpmPackageVersion），不用跨界再拉起一次 wsl.exe。
func (r *wslAgentRunner) CheckUpdate(parent context.Context) (bool, string, error) {
	local := r.claudeVersion(parent)
	if local == "" {
		return false, "", errors.New("WSL 内未安装 Claude Code")
	}
	latest, err := latestNpmPackageVersion(parent, "@anthropic-ai/claude-code")
	if err != nil {
		return false, "", err
	}
	// 与 Codex 侧（以及本机）同一条判据：semver 比较，**不是**字符串不等 ——
	// 本地装了比 registry 更新的预发布版时，字符串不等会把降级报成"有更新"。
	available, err := updateAvailableFrom(local, latest)
	if err != nil {
		return false, latest, err
	}
	return available, latest, nil
}

// CodexCheckUpdate implements CodexCapableRunner，与 codexCLIRunner 的语义一致。
func (r *wslAgentRunner) CodexCheckUpdate(parent context.Context) (bool, string, error) {
	local := r.codexVersion(parent)
	if local == "" {
		return false, "", errors.New("WSL 内未安装 Codex CLI")
	}
	latest, err := latestNpmPackageVersion(parent, "@openai/codex")
	if err != nil {
		return false, "", err
	}
	available, err := updateAvailableFrom(local, latest)
	if err != nil {
		return false, latest, err
	}
	return available, latest, nil
}

// AutoUpdateSupported implements autoUpdateSupportedRunner。
//
// 跨端（Windows→WSL）的升级**现在支持**：平台装的那份走 npm 重装，用户自己装的走
// WSL 内的 `<cli> update`（两条路都在 wsl_agent_update.go 里）。
//
// 原先是 false —— 那是"跨端升级尚未就绪"的旧状态，在安装通道做通之后就不成立了。
// 留着它会让同一件事在界面两处给出相反结论：管理页给升级按钮、对话页说"需手动更新"。
func (r *wslAgentRunner) AutoUpdateSupported() bool { return true }

// CodexAutoUpdateSupported implements codexAutoUpdateSupportedRunner。
func (r *wslAgentRunner) CodexAutoUpdateSupported() bool { return true }

// Update / CodexUpdate 见 wsl_agent_update.go（与 SSH 侧共用一套升级编排）。

// Run implements AgentRunner。经 wsl.exe 在 WSL 内执行 Claude/Codex 一次性会话。
// 详见 wslAgentRun。
func (r *wslAgentRunner) Run(ctx context.Context, request AgentRunRequest, sink AgentRunSink) error {
	return wslAgentRun(ctx, r, request, sink)
}

// StartSession implements StreamingAgentRunner。经 wsl.exe 在 WSL 内启动 Claude
// 长驻会话。详见 wslAgentStartSession。
func (r *wslAgentRunner) StartSession(ctx context.Context, request AgentSessionRequest) (AgentSession, error) {
	return wslAgentStartSession(ctx, r, request)
}
