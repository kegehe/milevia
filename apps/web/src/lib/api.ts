// API 请求封装 — 从 App.tsx 提取

import { apiURL, sessionHeaders } from "./runtime";

/**
 * 普通请求的等待上限。
 *
 * 它同时是一道**健康探针**：服务端忙到 15 秒还不回话（单 SQLite 连接被长事务占住、
 * SSH/WSL 慢探测）时，早一点说出来比让用户盯着转圈好。所以这个数**不该**为了
 * 迁就长任务而放大 —— 长任务由下面那张表单独领预算。
 */
const requestTimeoutMs = 15_000;

/** 探测类长任务：服务端自己有 10~45 秒的预算（registry 查询、逐工具探测）。 */
const probeTimeoutMs = 60_000;
/**
 * 「执行环境清单」的等待上限 —— 它不是一个探测，是**一串探测的聚合器**。
 *
 * 服务端给它的是两段**串行**预算：先问通道（`channelHealthTimeout` 30 秒），再探工具
 * （`agentProbeTimeout` 45 秒）；各台机器并行，所以最慢的那一台可以合法地走到约 75 秒。
 *
 * 而且远不止一轮：`probeAgentsFor` 在"接到一轮已经超时的探测"时**不采纳**它
 * （accepted=false，那样不会把不完整的读数写进缓存），等待者会**重做一整轮**。于是
 * 一次读的合法上限是两轮 ≈ 90 秒，加上单轮本身可能超出 45 秒（实测一轮 65 秒 ——
 * 探针的子进程不响应取消时就是这样），最坏约 110 秒。2026-10-30 本机抓到一次
 * 84.4 秒才正常返回的 200（同样的读在 27~65 秒之间波动）。
 *
 * 所以它不是 60 秒那一档能装下的：60 秒、甚至 90 秒都会在"重做一轮"的机器上
 * 复现同一条假失败。取 120 秒贴着这个上限，不取更整的数 —— 再大就只是把真卡死
 * （服务端确实没在跑）也拖到两分钟以后才报。
 */
const runnerListTimeoutMs = 120_000;
/** 外部进程/网络类长任务：服务端按 30 秒~2 分钟设计（单条 git 命令、MCP 探针、SSH 握手、UAC 等待）。 */
const externalTaskTimeoutMs = 120_000;
/**
 * 托管启动：服务端要为每个角色同步核对一次 CLI 能力，最多三个不同 Agent 串行。
 * 本地目标每次 5~15 秒；远端目标每次 connect + capability 共用 35 秒预算，最坏约 105 秒。
 * 取 150 秒贴着这个上限，再大就只是把真卡死也拖到更久之后才报。
 */
const supervisionStartTimeoutMs = 150_000;
/** 起草任务。服务端 taskDraftTimeout 是 90 秒；这里多留 10 秒，让服务端的超时文案先回来。 */
const taskDraftTimeoutMs = 100_000;
/**
 * 单台 runner 的插件清单：服务端在同一个请求里**串行**跑 list(30s)、marketplaces(30s)
 * 和首次能力探测 --help(10s)，每次 CLI 还有 5 秒的管道收尾宽限，单飞 leader 的硬上限
 * 是 90 秒。客户端必须比服务端上限更宽，否则会被服务端自己的超时抢先，用户看到的是
 * "客户端超时"而不是服务端的原因。
 */
const pluginListTimeoutMs = 110_000;
/**
 * 「回退到某个节点」的等待上限。
 *
 * 服务端 `checkpointRewindTimeout = 10 * time.Minute`：回退要把整棵工作区写回去，而且
 * 它跑在**服务运行时上下文**上（不跟 HTTP 请求走），客户端提前断开不会终止服务端。
 * 这里多留 1 分钟，让服务端自己的超时文案先回来，也避免把一次其实会成功的回退判成失败。
 *
 * ⚠️ 这条调用是**破坏性 POST**（会改写/删除工作区文件），`apiWithTimeout` 的第三个实参
 * 是**重试次数**，不是毫秒；必须传 0。历史上这里传了 180_000，5xx 时同一个回退请求
 * 会被反复重发。
 */
export const checkpointRewindTimeoutMs = 11 * 60_000;
/** 安装类长任务：服务端按 15 分钟设计（`Config.AgentUpdateTimeout`，见 `defaultAgentUpdateTimeout`）。 */
const installTimeoutMs = 16 * 60_000;
/** 插件写操作：服务端 `pluginMutationTimeout` 是 5 分钟；多留 1 分钟让服务端文案先回来。 */
const pluginMutationTimeoutMs = 6 * 60_000;

/**
 * 长任务端点表 —— **唯一一份**。
 *
 * 为什么需要它：`api()` 原先对所有请求都用同一个 15 秒预算，而服务端有一整族端点的
 * **设计上限是分钟级**（`AUTO_AGENT_UPDATE_TIMEOUT` 默认 15 分钟、`gitCommandTimeout` 30 秒、
 * `agentProbeTimeout` 45 秒、MCP 探针 25 秒、终端 UAC 2 分钟……）。两边的预算一错位，
 * 症状就是**执行超过 15 秒的操作被判成失败**：装/升级 CLI、跑 git 写操作、诊断、SSH
 * 连接，全都会在界面上报一句"控制服务未在 15 秒内响应"，而其中一部分（走
 * `s.runtimeCtx` 的那些）服务端其实还在跑、最后是成功的 —— 用户看到的是假失败，
 * 更糟的是他会据此**再点一次**。
 *
 * 入表的判据只有一条：**服务端能在这件事上合法地花超过 15 秒**。它有两种成立方式，
 * 每条都要指得出依据，指不出就别放进来 —— 一张"看着像长任务"的表会把真正的卡死
 * （服务端真挂了）也拖到分钟级才报，那正是上面那个 15 秒要防的事：
 *   - 服务端给了**明确预算**（git 命令 30s、MCP 探针 25s、CLI 装/升级 15min……）；
 *   - 或者它**根本没有预算**，花多久都算正常（全树遍历 `fs/search`、要打多次外部
 *     网络往返的 OAuth 起始）。这一档同样不能用 15 秒去判失败。
 *
 * 分档照抄服务端的预算量级，不搞"一律给满"：
 *   - `probeTimeoutMs`  ｜ registry 往返、逐工具探测
 *   - `externalTaskTimeoutMs` ｜ 单条 git 命令（30s）、MCP 探针（25s）、SSH 握手、终端 UAC（2min）
 *   - `checkpointRewindTimeoutMs` ｜ 回退节点（服务端 checkpointRewindTimeout = 10min）
 *   - `installTimeoutMs` ｜ npm 全局安装/升级、运行时下载（15min）
 *
 * ⚠️ **必须带方法**。同一条路径上往往同时挂着读与写（`GET /api/projects` 列项目、
 * `POST /api/projects` 建项目；`GET /git/branches` 列分支、`POST /git/branches` 建分支；
 * `GET /api/ssh-connections` 列连接、`POST` 建连接）。只按路径匹配的话，那些**快**的读
 * 会跟着拿到分钟级预算 —— 那既丢掉了 15 秒的早发现，又让它们失去"重试一次"的资格。
 */
const longRunningEndpoints: Array<{ methods: string[]; pattern: RegExp; timeoutMs: number }> = [
	{ methods: ["POST"], pattern: /^\/api\/conversations\/[^/]+\/rewind$/, timeoutMs: checkpointRewindTimeoutMs },
	// 终端会话导入（docs/59）：预览要扫 20MB transcript，认领要在一个事务里物化几千条事件。
	{ methods: ["GET"], pattern: /^\/api\/projects\/[^/]+\/external-sessions(\/|$)/, timeoutMs: externalTaskTimeoutMs },
	{ methods: ["POST"], pattern: /^\/api\/projects\/[^/]+\/external-sessions\/[^/]+\/adopt$/, timeoutMs: externalTaskTimeoutMs },
	{ methods: ["POST"], pattern: /^\/api\/conversations\/[^/]+\/rebuild-imported$/, timeoutMs: externalTaskTimeoutMs },
	{ methods: ["POST"], pattern: /^\/api\/projects\/[^/]+\/fs\/move$/, timeoutMs: externalTaskTimeoutMs },
	// ── 装 / 升级 / 修复 / 运行时 ── 服务端一律取 agentUpdateTimeout（默认 15 分钟）
	{ methods: ["POST"], pattern: /^\/api\/runners\/[^/]+\/(agents\/[^/]+\/(install|update|repair)|runtime\/install)$/, timeoutMs: installTimeoutMs },
// 登录态是**探测**：Qoder 的 `status` 冷启动实测 7.5 秒（node + 70MB bundle），
// 服务端给它 20 秒预算。不放进这一档的话，前端 15 秒先放弃，用户看到"请求超时"，
// 而真实结论可能只是"还没读完"——那会诱导他去重复登录一次。
{ methods: ["GET"], pattern: /^\/api\/runners\/[^/]+\/agents\/[^/]+\/login-status$/, timeoutMs: probeTimeoutMs },

	// ── git 写操作 ── **全部**写操作。判据是"它们统统走同一个 backend"：单条 git 命令
	// 的上限是 gitCommandTimeout = 30 秒（git.go 的 localGitBackend.runGit），SSH 项目还要
	// 叠加远端往返。所以 `git add` 在超大仓库上、`fetch/pull/push` 在慢网络上，都能合法地
	// 超过 15 秒 —— 按"这条看着快不快"逐条挑，只会挑漏（stage/stage-all 当初就是这么被漏掉的）。
	// 读操作不在此列（GET 那一档另有 2x 重试兜底，见文件的说明）。
	// 手机端的同一族操作早已按这个量级分档（features/git/mobile-git-request.ts:26-30）。
	{ methods: ["POST"], pattern: /^\/api\/projects\/[^/]+\/git\/[^/]+/, timeoutMs: externalTaskTimeoutMs },

	// ── 会起外部进程或走网络的其他写操作 ──
	// MCP 探针上限 mcpDefaultProbeTimeout = 25 秒、runtime-check 20 秒。
	// （`/api/mcp/preview` 不在此列：它是纯解析、不起进程，快。）
	{ methods: ["POST"], pattern: /^\/api\/mcp\/(test-draft|import|runtime-check)$/, timeoutMs: externalTaskTimeoutMs },
	{ methods: ["POST"], pattern: /^\/api\/mcp\/servers\/[^/]+\/(test|oauth\/start)$/, timeoutMs: externalTaskTimeoutMs },
	// SSH：preflight 是 4 次远端往返（echo / readDir / claude --version / 审批隧道）；
	// `PUT /{id}` 那条是"改完顺手连一次"（带 connect:true），同样要握手。
	{ methods: ["POST"], pattern: /^\/api\/ssh-connections(\/preflight|\/[^/]+\/(test|connect))?$/, timeoutMs: externalTaskTimeoutMs },
	{ methods: ["PUT"], pattern: /^\/api\/ssh-connections\/[^/]+$/, timeoutMs: externalTaskTimeoutMs },
	// 终端：起进程本身是同步阻塞的，走 RunAsAdmin 时上限 2 分钟（terminalElevationPromptTimeout）。
	// 列表是 GET，不在这一档。
	{ methods: ["POST", "DELETE"], pattern: /^\/api\/projects\/[^/]+\/terminal\/sessions(\/[^/]+)?$/, timeoutMs: externalTaskTimeoutMs },
	// 建 worktree（跑 git worktree add）
	{ methods: ["POST"], pattern: /^\/api\/conversations\/[^/]+\/workspaces$/, timeoutMs: externalTaskTimeoutMs },
	// 新建会话需要做 profile/runner 就绪检查；SSH/跨环境项目可能包含网络探测。
	{ methods: ["POST"], pattern: /^\/api\/projects\/[^/]+\/conversations$/, timeoutMs: externalTaskTimeoutMs },
	// 发消息会在入库前执行 runner 就绪、workspace 和额度准入检查。
	{ methods: ["POST"], pattern: /^\/api\/conversations\/[^/]+\/messages$/, timeoutMs: externalTaskTimeoutMs },
	// 任务下发复用会话启动流水线，可能等待 runner/额度/工作区。
	{ methods: ["POST"], pattern: /^\/api\/tasks\/[^/]+\/dispatch$/, timeoutMs: externalTaskTimeoutMs },
	// 任务导入是同步长事务（单连接 + 最多 2000 条），且服务端已 detach 写上下文：
	// 15 秒一到只会得到假失败，用户会重复提交。导出是整表序列化，同样按长任务给预算。
	{ methods: ["POST"], pattern: /^\/api\/projects\/[^/]+\/tasks\/import$/, timeoutMs: externalTaskTimeoutMs },
	// 起草任务会只读阅读当前仓库，服务端上限 90 秒。15 秒预算会把正常起草判成失败。
	{ methods: ["POST"], pattern: /^\/api\/projects\/[^/]+\/tasks\/draft$/, timeoutMs: taskDraftTimeoutMs },
	{ methods: ["GET"], pattern: /^\/api\/projects\/[^/]+\/tasks\/export$/, timeoutMs: externalTaskTimeoutMs },
	// 编排的两条重活（合并分支 / 清理工作区资源）：
	//   · merge-main 是**一串** git 命令（status → rev-parse → merge-base --is-ancestor →
	//     merge --no-ff），单条上限就是 gitCommandTimeout = 30 秒，慢盘/大仓库上叠起来超 15 秒很正常；
	//   · cleanup 服务端自建 30 秒上下文（orchestration.go 的 WithTimeout）+ 10 秒收尾事务，
	//     中间还有 closeWorktreeLockingProcesses —— 那是"等占用工作区的进程退出"，
	//     本项目实测这类等待要 15~17 秒。
	// 它们都是写操作、都已被 detachWriteContext 脱开：客户端 15 秒放弃之后服务端照样跑完并成功，
	// 于是用户看到的是"控制服务未在 15 秒内响应"，再点一次合并会撞 409（分支已合并）。
	// 同族的 pause/resume/stop 不进这张表：它们是单条事务，快得能当假死探测用。
	{ methods: ["POST"], pattern: /^\/api\/tasks\/[^/]+\/orchestration\/(merge-main|cleanup)$/, timeoutMs: externalTaskTimeoutMs },
	// 建项目 / 校验项目：SSH 分支要三次远端往返
	{ methods: ["POST"], pattern: /^\/api\/projects(\/validate)?$/, timeoutMs: externalTaskTimeoutMs },
	// 分析 / 再验证在登记运行前会同步探测当前引擎（requireInsightAgentReady，
	// agentProbeTimeout = 45 秒）。不能套用普通请求的 15 秒预算而提前取消探测。
	{ methods: ["POST"], pattern: /^\/api\/projects\/[^/]+\/insights\/(scan|verify)$/, timeoutMs: probeTimeoutMs },
	{ methods: ["GET"], pattern: /^\/api\/projects\/[^/]+\/insights\/engines$/, timeoutMs: probeTimeoutMs },
	// 批量把建议转成任务 / 删除：N 条 finding = N 次写库，服务端在单事务里同步做完
	{ methods: ["POST"], pattern: /^\/api\/projects\/[^/]+\/insights\/(to-task|delete)$/, timeoutMs: externalTaskTimeoutMs },
	// 停止/重启项目运行：服务端先按 pidfile 结束进程组（10 秒上限），再等 wsl.exe 退出
	// （5+5 秒）。WSL 项目这一步可能合法地超过默认的 15 秒。
	{ methods: ["POST"], pattern: /^\/api\/projects\/[^/]+\/run\/(stop|restart)$/, timeoutMs: 45_000 },
	// 删项目：服务端**无界**（deleteProjectLocked 用 s.runtimeCtx），要删会话、停 runner、
	// 清 worktree。同族的"删会话"早就在 ConversationPage 里单独放宽到 120 秒，这条漏在外面。
	// 它还是写操作 —— 已被 detachWriteContext 脱开，所以 15 秒一到只得到"删除失败"，
	// 而刷新之后项目**没了**（用户会以为没删掉，再删一次）。
	{ methods: ["DELETE"], pattern: /^\/api\/projects\/[^/]+$/, timeoutMs: externalTaskTimeoutMs },
	// 清空会话：一个事务里裁剪历史，进程收尾挪在锁外（源码注释明说 may block）。
	{ methods: ["POST"], pattern: /^\/api\/conversations\/[^/]+\/clear$/, timeoutMs: externalTaskTimeoutMs },
	// 保存文件：服务端一次超时都没有（filesystem.go 里没有 WithTimeout），SSH 项目存大文件
	// 会超 15 秒。同样是写操作、同样已脱开 —— "保存失败"而文件其实写进去了，是最坏的一种：
	// 用户会重试，于是要么重复保存、要么撞上 workspace 冲突。
	{ methods: ["PUT"], pattern: /^\/api\/projects\/[^/]+\/fs\/write$/, timeoutMs: externalTaskTimeoutMs },
	// 全树遍历（本机 filepath.WalkDir，无时间上限，只靠命中条数收尾）
	{ methods: ["GET"], pattern: /^\/api\/projects\/[^/]+\/fs\/search$/, timeoutMs: externalTaskTimeoutMs },

	// ── 探测类 ──
	// 逐工具探测受 agentProbeTimeout = 45 秒约束；这里是"读一台机器上的全部工具"
	{ methods: ["GET"], pattern: /^\/api\/runners\/[^/]+\/(agents|diagnostics)$/, timeoutMs: probeTimeoutMs },
	// 插件清单：服务端单次 CLI 查询上限 30 秒，但一次请求要串行跑 list、市场与能力探测
	// 三步（最坏约 70 秒），所以不能用 60 秒那一档。项目插件接口服务端自己限 45 秒。
	{ methods: ["GET"], pattern: /^\/api\/runners\/[^/]+\/plugins(\/[^/]+\/details)?$/, timeoutMs: pluginListTimeoutMs },
	{ methods: ["GET"], pattern: /^\/api\/projects\/[^/]+\/plugins$/, timeoutMs: probeTimeoutMs },
	// 技能列表要扫磁盘、插件树，SSH 项目还要跨端 find；禁用过滤本身又是一次插件查询。
	{ methods: ["GET"], pattern: /^\/api\/projects\/[^/]+\/skills$/, timeoutMs: probeTimeoutMs },
	// 插件写操作：服务端 pluginMutationTimeout = 5 分钟（安装要从市场拉取并可能执行命令）。
	// PUT 是"刷新市场"（同样要拉远端清单），漏掉它会让刷新卡在默认 15 秒。
	{ methods: ["POST", "PUT", "DELETE"], pattern: /^\/api\/runners\/[^/]+\/(plugins|plugin-marketplaces)(\/|$)/, timeoutMs: pluginMutationTimeoutMs },
	// **执行环境清单本身也是探测**：它把上面那条对每台机器各跑一遍（外加一次通道健康
	// 检查），所以它是全站最慢的一次读。漏在表外的代价是 CLI 管理页必然报错 ——
	// 15 秒到的第一次放弃、30 秒的第二次放弃，而服务端 27~84 秒才正常返回，
	// 于是用户看到的是"控制服务持续未响应，请重启 Milevia"（2026-10-30 用真实
	// 前端模块打真实服务复现：旧预算 45.8 秒就落了这条错误）。
	{ methods: ["GET"], pattern: /^\/api\/runners$/, timeoutMs: runnerListTimeoutMs },
	// 同一份探测的单机形态（新会话弹窗、对话页状态条用它）。listRunners 会先做通道
	// 健康检查再探工具，这条路却没有；且 wsl-local 在服务端会先同步补一次 WSL 注册
	// （最多 2×30 秒），之后才探工具（45 秒）。60 秒装不下冷启动，请求会被前端取消，
	// 对话页随后把健康但慢的运行器显示成「不可用」且没有重试。故与列表接口同一档预算。
	{ methods: ["GET"], pattern: /^\/api\/runners\/[^/]+\/status$/, timeoutMs: runnerListTimeoutMs },
	{ methods: ["GET"], pattern: /^\/api\/runners\/[^/]+\/agents\/[^/]+\/diagnose$/, timeoutMs: probeTimeoutMs },
	// registry 往返：实测 2~3 秒/次，最坏一次 14.6 秒才失败（docs/42 §25）—— 正好贴着 15 秒
	{ methods: ["POST"], pattern: /^\/api\/runners\/[^/]+\/agents\/[^/]+\/check-update$/, timeoutMs: probeTimeoutMs },
	{ methods: ["GET"], pattern: /^\/api\/runtimes\/catalog$/, timeoutMs: probeTimeoutMs },
	// ── 任务托管 ──
	// 启动（start）会为每个角色同步跑一次 CLI 探测，角色跟随不同 Agent 时最多串行三次：
	// 本地目标 claude 是 --version + --help 各 5 秒硬超时，codebuddy/opencode 约 10 秒、
	// cursor 约 15 秒；远端目标每次 connect + capability 共用 35 秒预算，三次最坏约 105 秒。
	// 它必须比服务端上限更宽，否则 15 秒一到只得到"控制服务未在 15 秒内响应"的假失败，
	// 而服务端其实还在跑（写操作已被 detachWriteContext 脱开）；用户据此以为没启动，
	// 再点一次会撞 409（状态已变化）。
	{ methods: ["POST"], pattern: /^\/api\/supervision\/[^/]+\/start$/, timeoutMs: supervisionStartTimeoutMs },
	// 暂停/停止/继续要等进程收敛与工作区交还（本机实测 taskkill 需 15~17 秒）。
	{ methods: ["POST"], pattern: /^\/api\/supervision\/[^/]+\/(control|instructions|manual-evidence|questions\/[^/]+\/answer)$/, timeoutMs: externalTaskTimeoutMs },
	{ methods: ["PUT"], pattern: /^\/api\/supervision\/[^/]+\/(budget|roles)$/, timeoutMs: externalTaskTimeoutMs },
	// 删除会话 / 清理产物：删会话在提交后同步逐个 os.RemoveAll 产物目录，清理产物每条记录
	// 还要单独提交。两者都是写操作且已被 detachWriteContext 脱开 —— 15 秒被判失败时会话或
	// 文件其实已经删掉，用户再点一次只会撞 404。
	{ methods: ["DELETE"], pattern: /^\/api\/supervision\/[^/]+(\/artifacts)?$/, timeoutMs: externalTaskTimeoutMs },
];

/**
 * 给出这次请求的等待预算。
 *
 * 命中长任务的请求**一律不重试**：那张幂等重试（GET 放宽到 2x）是为"服务端瞬时忙"设计的，
 * 用在分钟级的重活上等于把整件事**再跑一遍** —— 一次 push、一次 npm 安装都不是能随便重发的。
 */
function requestBudgetMs(path: string, method: string): number {
	const query = path.indexOf("?");
	const bare = query >= 0 ? path.slice(0, query) : path;
	for (const entry of longRunningEndpoints) {
		if (entry.methods.includes(method) && entry.pattern.test(bare)) return entry.timeoutMs;
	}
	return requestTimeoutMs;
}

/** 把等待上限写成给人看的时长（"90 秒" / "16 分钟"）。 */
function formatWait(ms: number): string {
	const seconds = Math.round(ms / 1000);
	return seconds >= 60 ? `${Math.round(seconds / 60)} 分钟` : `${seconds} 秒`;
}

export type APIError = Error & {
  status: number;
  code?: string;
  details?: Record<string, string>;
};

/** 这次请求的方法。预算与重试资格都要看它（同一条路径上常常同时挂着读与写）。 */
const requestMethod = (init?: RequestInit) => (init?.method ?? "GET").toUpperCase();

function retryCountFor(init?: RequestInit, path = ""): number {
  const method = requestMethod(init);
  if (requestBudgetMs(path, method) > requestTimeoutMs) return 0;
  return method === "GET" || method === "HEAD" || method === "OPTIONS" ? 2 : 0;
}

export async function api<T>(path: string, init?: RequestInit, retries = retryCountFor(init, path)): Promise<T> {
	return apiWithTimeout<T>(path, init, retries, requestBudgetMs(path, requestMethod(init)));
}

/**
 * 显式给预算的那个入口（调用方知道得比表多时用它：整库清理 31 分钟、批量删会话 2 分钟）。
 *
 * 参数顺序是 `(path, init, retries, timeoutMs)` —— 第三个是**重试次数**，第四个才是毫秒。
 * 破坏性写操作必须传 `retries = 0`；即便忘传，非幂等方法也会被下面的兜底钳成 0。
 *
 * 省略 `timeoutMs` 时**同样查表** —— 两个入口如果连默认值都不一样，就会长出
 * "为什么这个调用没有拿到长预算"这种只看调用点看不出来的差别。
 */
export async function apiWithTimeout<T>(path: string, init?: RequestInit, retries = retryCountFor(init, path), timeoutMs = requestBudgetMs(path, requestMethod(init))): Promise<T> {
  // 非幂等请求（POST/PUT/PATCH/DELETE）**永远不自动重试**：一次回退、合并或保存被重发，
  // 等于把破坏性操作再执行一遍。`retries` 是调用方传进来的次数，它没有类型保护 ——
  // 历史上回退调用把毫秒预算传在了这个位置（180_000），于是 5xx 会被反复重发。
  // 这里按方法兜底，让任何调用点都改不坏；真正需要重试的只有幂等的读。
  const method = requestMethod(init);
  const idempotent = method === "GET" || method === "HEAD" || method === "OPTIONS";
  if (!idempotent) retries = 0;
  let lastError: unknown;
  const signal = init?.signal;
  // 服务端忙（单 SQLite 连接被长事务占住、SSH/WSL 慢探测等）时，一次 15s 超时
  // 往往只是瞬时抖动而非服务不可用。幂等方法（GET/HEAD/OPTIONS）最多给一次
  // 放宽到 2x 的重试机会；仍超时才提示重启，避免单个慢请求误导用户。
  let timeoutRetried = false;
  for (let attempt = 0; attempt <= retries; attempt++) {
    if (signal?.aborted) throw new DOMException("Aborted", "AbortError");
    const headers = sessionHeaders(init?.headers);
    if (!headers.has("Content-Type")) headers.set("Content-Type", "application/json");
    const attemptTimeoutMs = timeoutRetried ? timeoutMs * 2 : timeoutMs;
    const controller = new AbortController();
    const timeout = globalThis.setTimeout(() => controller.abort(), attemptTimeoutMs);
    const abort = () => controller.abort();
    signal?.addEventListener("abort", abort, { once: true });
    try {
      const response = await fetch(apiURL(path), { ...init, headers, signal: controller.signal });
      if (response.ok) {
        if (response.status === 204 || response.status === 205) return undefined as T;
        try {
          return await response.json() as T;
        } catch (cause: unknown) {
          if (controller.signal.aborted || (cause instanceof DOMException && cause.name === "AbortError")) throw cause;
          throw new Error("服务响应格式无效，请稍后重试。");
        }
      }
      const body = await response.json().catch((cause: unknown) => {
        if (controller.signal.aborted || (cause instanceof DOMException && cause.name === "AbortError")) throw cause;
        return null;
      });
      const message = body?.error || `请求失败（状态码 ${response.status}）`;
      const error = new Error(message) as APIError;
      error.status = response.status;
      if (typeof body?.code === "string") error.code = body.code;
      if (body?.details && typeof body.details === "object" && !Array.isArray(body.details)) error.details = body.details as Record<string, string>;
      if (response.status >= 400 && response.status < 500) throw error;
      lastError = error;
    } catch (cause: unknown) {
      if (signal?.aborted) throw new DOMException("Aborted", "AbortError");
      if (controller.signal.aborted) {
        // 超时包含响应头和正文读取；写请求不重试，避免重复提交仍在执行的操作。
        const long = timeoutMs > requestTimeoutMs;
        lastError = new Error(
          timeoutRetried
            ? "控制服务持续未响应，请重启 Milevia 后重试。"
            : long
              ? `这项操作超过 ${formatWait(timeoutMs)}仍未返回。服务端可能仍在后台继续执行 —— 稍后刷新即可看到结果，不要重复提交。`
              : `控制服务未在 ${Math.round(attemptTimeoutMs / 1000)} 秒内响应，请稍后重试。`,
        );
        if (timeoutRetried || attempt >= retries) throw lastError;
        timeoutRetried = true;
      } else if (cause instanceof TypeError) {
        lastError = new Error("无法连接到服务，请检查服务是否在运行。");
      } else {
        throw cause;
      }
    } finally {
      // 直到正文解析完成才释放截止时间和调用方取消监听。
      globalThis.clearTimeout(timeout);
      signal?.removeEventListener("abort", abort);
    }
    if (attempt < retries) await new Promise((resolve) => setTimeout(resolve, 500 * (attempt + 1)));
  }
  throw lastError;
}

/** 安全地将未知值转换为可索引对象，用于 WebSocket 事件负载的防御性访问。
 *  返回 any 是为了兼容 .content[]/.entries() 等深度链式访问——这是有意的设计取舍。 */
export function asRecord(value: unknown): Record<string, any> {
  if (value === null || value === undefined) return Object.create(null) as Record<string, any>;
  if (typeof value !== "object") return Object.create(null) as Record<string, any>;
  if (Array.isArray(value)) return Object.create(null) as Record<string, any>;
  return value as Record<string, any>;
}
