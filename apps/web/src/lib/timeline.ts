// Timeline 构建逻辑 — 从 App.tsx 提取

import type { Event, Message, ToolAction, ToolOutput, AgentExecution, AgentNode, AgentLog, TimelineItem, Approval, ApprovalEvent, SystemItem, SystemVariant, Ask, AskQuestion } from "./types";
import { asRecord } from "./api";
import { runStatusIsFinished } from "./conversation-run-state";
import { contentToText, agentSummary, toolSummary, formatTokens, formatDuration } from "./utils";

const ignoredCodexStderr = new Set(["Reading additional input from stdin..."]);

// allowedTechnicalTerms 是 app.go 的 containsUntranslatedEnglish 那份白名单的**逐词拷贝**
// （顺序也照抄；大小单位 KiB/MiB/GiB 与其它技术词同等对待）。localizedErrorDetail 是服务端那套本地化的镜像，判定必须与它
// 完全一致 —— **包括这份表**，因为差异就出在表上。
//
// 2026-10-08 对齐：这里原先写的是"先 replace 掉一份术语表、再看还剩没有 [A-Za-z]{3,}"，
// 与服务端有**两处**实测偏差：
//  1. **表不同**：那份多了 NAT/localhost/wsl（服务端表里没有）、少了 NUL。于是
//     `含 NUL 说明` 在服务端直通、在前端被套兜底；含 wsl 的则反过来。
//  2. **断词规则不同**：Go 只按 ASCII 字母断词，`NUL2`/`NUL_x`/`JSON2`/`2NUL` 都含白名单词
//     `NUL`/`JSON` 因而直通；而旧写法用的 `\b` 把数字与下划线也当作词字符，`NUL2` 既不被
//     replace 掉、又整体是一个 ≥3 的字母段，被判成残留英文。上面四个形态实测在服务端
//     全是直通（`ID_1` 也直通，但那是另一个原因：`ID` 只有 2 个字母，两侧都走不到这个分支）。
//
// 别凭记忆补词，也别改断词规则：timeline.test.ts 里有用例直接从 app.go 读出这份表逐词
// 比对，另有一条钉住数字/下划线紧邻的形态。
const allowedTechnicalTerms = new Set([
  "AI", "API", "CLI", "Code", "CodeBuddy", "Codex", "Claude", "Cursor", "Git", "HTTP", "ID", "JSON", "MCP", "NUL", "Node", "OpenCode", "Qoder", "SSH", "URL", "WSL", "Windows", "npm", "KiB", "MiB", "GiB",
]);

// rawOutputTerms 在 app.go 那份之外多了三个词（NAT / localhost / wsl 小写），**只**用于
// 本地化根本不经手的那几条路径 —— 工具结果、Codex 的命令/文件输出、聚合后的原始 stderr。
//
// 它们与服务端无从对齐，因为服务端在这几条链上只做搬运、不做本地化：tool_result 与
// item.* 是 CLI 事件原样转发，stderr 更是逐行发事件。所以"这条原始输出要不要包一层兜底"的口径由
// 前端自己定，取宽一点：wsl.exe 的 UTF-16LE 主机侧警告
// 「wsl: 检测到 localhost 代理配置，但未镜像到 WSL。NAT 模式下的 WSL 不支持 localhost
// 代理。」本身已经是可读中文 —— 而这三个词**不在**服务端白名单里（实测：服务端会把它判成
// 残留英文并套兜底前缀），多包一层"工具输出异常：…"只会把这条可读的中文弄坏。
//
// 反过来，**服务端本地化过**的文案（run.failed / error / turn.failed / stream.error 的
// detail）一律走 allowedTechnicalTerms，与 app.go 严格同表 —— 那些文案在服务端已经被
// containsUntranslatedEnglish 判过一道，前端再判时换表就会让两端形态分叉。
const rawOutputTerms = new Set([...allowedTechnicalTerms, "NAT", "localhost", "wsl"]);

// hasUntranslatedEnglish 与 app.go 的 containsUntranslatedEnglish **逐字同构**：按 ASCII
// 字母切出连续字母段，「长度 ≥ 3 且不在白名单里」才算残留英文。
//
// 两个不许动的细节：
//  - **不用 \b 断词**。JS 的 \b 把数字与下划线也算 \w，于是 `NUL2`、`NUL_x` 会被切出
//    一个不在表里的 `NUL2`，与服务端的 `NUL` 判决相反（Go 只认字母）。见文件顶部第 2 条。
//  - **门槛是 ≥ 3**。1~2 个字母的拉丁片段（no / px / os …）两侧都放过，不要"顺手收紧"。
function hasUntranslatedEnglish(value: string, allowed: Set<string> = allowedTechnicalTerms): boolean {
  for (const word of value.match(/[A-Za-z]+/g) || []) {
    if (word.length >= 3 && !allowed.has(word)) return true;
  }
  return false;
}

function isIgnoredCLIStderr(message: string): boolean {
  return ignoredCodexStderr.has(message.trim());
}

// Codex wraps shell commands as `/usr/bin/zsh -lc 'actual command'` (or sh).
// Strip the wrapper so the tool card shows the real command the model ran.
function unwrapCodexShell(command: string): string {
  const match = command.match(/^(?:\/[^\s'"]+\/)?(?:zsh|sh|bash)\s+-lc\s+['"](.*)['"]$/s);
  if (match) return match[1];
  return command;
}

// shortenPath reduces an absolute path to its last two segments for compact
// display in tool card descriptions.
function shortenPath(path: string): string {
  const segments = path.split("/").filter(Boolean);
  if (segments.length <= 2) return segments.join("/") || path;
  return segments.slice(-2).join("/");
}

function firstText(...values: unknown[]): string {
  for (const value of values) {
    if (typeof value === "string" && value.trim()) return value.trim();
  }
  return "";
}

// isInternalError detects Go runtime errors that would leak implementation
// details to the UI \u2014 stack traces, panics, and file/line references.
function isInternalError(message: string): boolean {
  return message.includes(".go:") || message.includes("panic:") || message.includes("goroutine");
}

// allowed 只在"本地化不经手"的原始输出那几条链上传 rawOutputTerms；凡是服务端已经判过的
// 文案（run.failed / error / turn.failed / stream.error 的 detail）都用默认表，与 app.go
// 严格同表。传错表不会报错，只会让同一条错误在两端形态不同 —— 动这个参数前先看上面
// rawOutputTerms 的说明。
function localizedErrorDetail(value: unknown, fallback: string, allowed: Set<string> = allowedTechnicalTerms, prefix = fallback): string {
  const detail = typeof value === "string" ? value.trim() : "";
  if (!detail) return fallback;
  // Internal Go errors (stack traces, panics) — keep the fallback only.
  //
  // ⚠️ 这一条必须排在中文分支**之前**，与 app.go 的 localizedErrorText 同序：服务端先判
  // isInternalError（那里的注释写着 "Checked first so a wrapped '… 失败' message can never
  // carry a stack trace to the UI"），再判中文直通。顺序反了的话，一条**含中文**又带
  // `.go:`/`panic:` 的错误会在前端原样上屏（把 Go 栈帧带给用户），而服务端会换成兜底句
  // —— 同一个错误在两端的形态不一致，正是这个文件反复强调要避免的那件事
  // （2026-09-29 对齐：原来这一条排在中文分支之后）。
  if (isInternalError(detail)) return fallback;
  // 含中文时按 app.go 的 localizedErrorText 的**同一条**判据决定要不要套兜底前缀：
  // 含“失败”就直通，否则跑 hasUntranslatedEnglish（与 containsUntranslatedEnglish 同一套
  // 算法、同一份词表），没有残留英文才直通。
  //
  // 那个“失败”分支不是可有可无的：进程退出这类错误的真实形态是「中文包装 + Go 的
  // 英文退出描述」（如 “Codex 运行失败：exit status 1”），只有它能让这句直通；
  // 少了它，桌面端与手机端会在同一条错误上给出不同形态（这里多套一层“请查看任务日志
  // 后重试。”，服务端那边不套）——判据必须与 app.go 逐条对齐。
  if (/[\u4e00-\u9fff]/.test(detail)) {
    if (detail.includes("失败")) return detail;
    if (!hasUntranslatedEnglish(detail, allowed)) return detail;
  }
  // English or mixed-language errors \u2014 keep the fallback as a prefix, then
  // append the original error so users can see the real cause.
  return prefix + "\uff1a" + detail;
}

// Codex 的裸退出诊断：只有退出码、没有可读原因。桌面端靠它决定这条失败要不要
// 先压着——同一个 run 里若还有更详细的诊断，就不必重复展示（见 buildTimeline 的
// fallbackTerminalFailures）。
//
// 两种措辞都要认，缺一不可：
//  - 英文那份是**历史事件**。events 表里的旧记录会经 HTTP 分页与 WS 回放原样带出来，
//    已落库的原文不会因为服务端换了文案而改变；
//  - 中文那份是 2026-09 之后服务端产出的形态（codexExitPrefix + Go 的退出描述）。
// 只认英文的话，新事件的 deferFallback 恒为 false，界面会多出一条只有退出码的卡。
function isGenericCodexExit(detail: string): boolean {
  return /^(?:Codex exited: |Codex 运行失败：)exit status \d+\.?$/.test(detail.trim());
}

// getAskEvent 把一条 ask.* 事件折成"这次提问当前是什么状态"。
// 与服务端 ask.go 的事件族一一对应：pending 建卡，其余四条收口。
// 返回 null 表示这条事件与提问无关（或字段残缺，宁可少一张卡也不要渲染半张）。
export function getAskEvent(event: Event): { askId: string; status: Ask["status"]; questions?: AskQuestion[]; answers?: Record<string, string>; notes?: string } | null {
  if (!event.type.startsWith("ask.")) return null;
  const payload = asRecord(event.payload);
  const askId = typeof payload.askId === "string" ? payload.askId : "";
  if (!askId) return null;
  const rawQuestions = Array.isArray(payload.questions) ? payload.questions.map(asRecord) : [];
  const questions: AskQuestion[] = rawQuestions.map((question) => ({
    id: String(question.id || ""),
    header: String(question.header || ""),
    question: String(question.question || ""),
    kind: question.kind === "text" || question.kind === "number" ? question.kind : "choice",
    options: Array.isArray(question.options)
      ? question.options.map((option: unknown) => {
          const record = asRecord(option);
          return { label: String(record.label || ""), description: typeof record.description === "string" ? record.description : undefined };
        })
      : undefined,
    multiSelect: Boolean(question.multiSelect),
    placeholder: typeof question.placeholder === "string" ? question.placeholder : undefined,
    min: typeof question.min === "number" ? question.min : undefined,
    max: typeof question.max === "number" ? question.max : undefined,
    step: typeof question.step === "number" ? question.step : undefined,
    unit: typeof question.unit === "string" ? question.unit : undefined,
  }));
  const answers = asRecord(payload.answers);
  const normalizedAnswers: Record<string, string> = {};
  for (const [key, value] of Object.entries(answers)) {
    if (typeof value === "string") normalizedAnswers[key] = value;
  }
  return {
    askId,
    status: event.type.slice(4) as Ask["status"],
    questions: questions.length > 0 ? questions : undefined,
    answers: Object.keys(normalizedAnswers).length > 0 ? normalizedAnswers : undefined,
    notes: typeof payload.notes === "string" ? payload.notes : undefined,
  };
}

export function getApproval(event: Event): Approval | null {
  if (!event.type.startsWith("approval.")) return null;
  const payload = asRecord(event.payload);
  if (!payload.approvalId) return null;
  const decision = event.type.slice("approval.".length);
  const status = decision === "allow" || decision === "deny" ? decision : payload.status;
  return {
    approvalId: String(payload.approvalId),
    status: status === "allow" || status === "deny" ? status : "pending",
    toolName: String(payload.toolName || "Bash"),
    toolInput: asRecord(payload.toolInput),
    toolUseId: typeof payload.toolUseId === "string" ? payload.toolUseId : undefined,
  };
}

// ---- system 事件 → system timeline items ----
// Claude CLI 的斜杠命令（如 /compact）和后台任务会产生 system 类型事件，
// 这些事件携带重要的会话状态信息（压缩进度、token 统计、API 重试、后台任务等），
// 需要解析并展示在时间线上。
//
// 抽成纯函数是因为手机端也要展示同一批事件：同一条事件在电脑上说
// "API 重试中 · 第 2/5 次重试：服务过载"，在手机上必须是同一句话，
// 各写一份枚举迟早会漂移。tool_progress 是长时间运行工具的心跳事件
// （每 ~31s 一次），与 ToolCard 的"执行中"状态指示器冗余、多次心跳会产生
// 噪音卡片，这里直接返回 null。
export function systemItemFromEvent(event: Event): SystemItem | null {
  if (event.type !== "system") return null;
  const payload = asRecord(event.payload);
  const subtype = String(payload.subtype || "");
  const base = { id: event.id, createdAt: event.createdAt, runId: event.runId };
  if (subtype === "status") {
    const status = String(payload.status || "");
    const compactResult = String(payload.compact_result || "");
    if (status === "compacting") {
      return { ...base, variant: "compact", title: "正在压缩上下文", detail: "Claude 正在压缩对话上下文以释放 token 空间…" };
    }
    if (compactResult === "success") {
      return { ...base, variant: "compact_result", title: "上下文压缩完成" };
    }
    if (compactResult) {
      // metadata.state 让手机端不必再抄一遍"有 detail 就是失败"的判定：压缩失败
      // 必须显示成故障色，而不是跟着成功一起变绿。
      return { ...base, variant: "compact_result", title: "上下文压缩失败", detail: `压缩结果：${compactResult}`, metadata: { state: "failed" } };
    }
    return null;
  }
  if (subtype === "compact_boundary") {
    const meta = asRecord(payload.compact_metadata);
    const preTokens = Number(meta.pre_tokens) || 0;
    const postTokens = Number(meta.post_tokens) || 0;
    const dropped = Number(meta.cumulative_dropped_tokens) || 0;
    const durationMs = Number(meta.duration_ms) || 0;
    const parts: string[] = [];
    if (preTokens && postTokens) parts.push(`${formatTokens(preTokens)} → ${formatTokens(postTokens)}`);
    if (dropped) parts.push(`减少 ${formatTokens(dropped)}`);
    if (durationMs) parts.push(`耗时 ${formatDuration(durationMs)}`);
    return {
      ...base, variant: "compact_boundary", title: "上下文压缩摘要",
      detail: parts.join(" · ") || undefined,
      metadata: meta as Record<string, unknown>,
    };
  }
  if (subtype === "api_retry") {
    const attempt = Number(payload.attempt) || 0;
    const maxRetries = Number(payload.max_retries) || 0;
    const errorStatus = Number(payload.error_status) || 0;
    // 常见错误码/标识本地化，其余原样展示。
    const errorLabel = (() => {
      const raw = String(payload.error || "").trim();
      if (!raw) return "";
      const known: Record<string, string> = { rate_limit: "速率限制", overloaded: "服务过载", server_error: "服务器错误", timeout: "请求超时" };
      // 未登记的标识符也给中文外壳：原样英文会在「API 重试中」这句中文里显得突兀，
      // 而它本身是机器码（如 authentication_error），保留在括号里不影响搜索。
      return known[raw] || `接口错误（${raw}）`;
    })();
    const errorPart = errorLabel ? `：${errorLabel}${errorStatus ? ` (${errorStatus})` : ""}` : errorStatus ? ` (${errorStatus})` : "";
    return {
      ...base, variant: "api_retry", title: "API 重试中",
      detail: attempt && maxRetries ? `第 ${attempt}/${maxRetries} 次重试${errorPart}` : undefined,
    };
  }
  // 服务端在拉起 CLI 之前落的一条状态事件。大会话的 --resume 要几十秒才产生第一条
  // 事件（真机实测 7.6 MB / 3745 行 = 30~60 秒），没有这条的话，这段时间在界面上
  // 只剩一句笼统的「正在处理任务」，用户无从判断是慢还是卡死。
  //
  // 历史条数只用来解释「为什么慢」，不换算成预计时长 —— 那个数在这台机器上
  // 波动很大（冷盘、并发、CLI 版本），预测错了比不预测更糟。
  if (subtype === "session_starting") {
    const resume = payload.resume === true;
    const history = Number(payload.historyMessages) || 0;
    return {
      ...base,
      variant: "session",
      title: resume ? "正在恢复会话上下文" : "正在启动 Claude 会话",
      detail: resume
        ? (history > 0 ? `载入 ${history} 条历史消息；历史越长启动越慢，可在空闲时新建会话` : "正在加载这条会话的本地历史…")
        : "正在拉起 Claude Code 进程…",
    };
  }
  if (subtype === "task_started" || subtype === "task_notification" || subtype === "task_updated" || subtype === "background_tasks_changed") {
    let title = "后台任务";
    let detail = "";
    let state: "success" | "failed" | "info" = "info";
    if (subtype === "task_started") {
      title = "后台任务启动";
      detail = String(payload.description || payload.summary || "").trim();
    } else if (subtype === "task_notification") {
      const taskStatus = String(payload.status || "");
      // CLI 有时用英文模板生成 summary，需要逐模版提取描述并本地化；
      // 匹配不到就原样展示，保证任何英文原文都至少能被读到。
      const rawSummary = String(payload.summary || "").trim();
      const bgMatch = rawSummary.match(/^Background command "(.+)" (completed|failed) \(exit code (\d+)\)$/);
      // 「上一会话的后台代理没有完成记录」——通常是会话退出时该代理仍在运行或尚未回写。
      const recordMatch = rawSummary.match(/^No completion record was found for background agent "([^"]*)"(?: from the previous session)?\.?/);
      // 摘要模板优先提供 detail，taskStatus 决定最终标题与状态；两者信息都尽量保留。
      const matchedDetail = bgMatch
        ? `${bgMatch[2] === "failed" ? "失败" : "完成"}（退出码 ${bgMatch[3]}）${bgMatch[1]}`
        : recordMatch
          ? `「${recordMatch[1]}」可能仍在运行，或其进程已在会话退出后终止。`
          : rawSummary;
      // No-completion-record 本质是「无记录」的中性态，而非成功/失败二分；
      // 一旦摘要命中 recordMatch，就以它为准，压制可能自相矛盾的 taskStatus。
      if (recordMatch) { title = "后台代理未找到完成记录"; state = "info"; }
      else if (taskStatus === "failed") { title = "后台任务失败"; state = "failed"; }
      else if (taskStatus === "completed") { title = "后台任务完成"; state = "success"; }
      else if (bgMatch) {
        title = bgMatch[2] === "failed" ? "后台任务失败" : "后台任务完成";
        state = bgMatch[2] === "failed" ? "failed" : "success";
      } else { title = "后台任务通知"; }
      detail = matchedDetail;
    } else if (subtype === "task_updated") {
      const patch = asRecord(payload.patch);
      if (patch.is_backgrounded) { title = "任务转入后台"; }
      else return null; // 无意义的状态更新，跳过
    } else {
      // background_tasks_changed
      const tasks = Array.isArray(payload.tasks) ? payload.tasks.map(asRecord) : [];
      if (tasks.length === 0) { title = "后台任务已全部完成"; }
      else {
        title = "后台任务列表更新";
        detail = tasks.map((t) => String(t.description || t.task_type || "")).filter(Boolean).join("、");
      }
    }
    return {
      ...base, variant: "task", title, detail: detail || undefined,
      metadata: { state },
    };
  }
  // 其它 system 子类型（init 等）不展示在时间线上
  return null;
}

// EventDiagnostic 是失败类事件解析出的一条诊断。deferFallback 标记「这条信息
// 只是进程退出码、没有可读原因」，桌面端会等同一 run 有没有更详细的诊断再决定
// 是否展示它（见 buildTimeline）。
export type EventDiagnostic = { title: string; detail: string; deferFallback: boolean };

// eventDiagnostic 解析失败类事件。桌面与手机共用：CLI 的失败诊断散落在
// run.failed / error / turn.failed / stream.error 四种类型里，各自字段还不一样，
// 解析规则只能有一份。
export function eventDiagnostic(event: Event): EventDiagnostic | null {
  const payload = asRecord(event.payload);
  const rawDetail = firstText(
    payload.message,
    payload.detail,
    payload.reason,
    typeof payload.error === "string" ? payload.error : "",
    asRecord(payload.error).message,
    asRecord(payload.error).detail,
    asRecord(payload.error).reason,
    asRecord(payload.error).code,
  );
  // Older runs saved the English or Chinese Windows message before the server handled error 1455.
  if (event.type === "run.failed"
    && /^(?:任务执行失败，请查看任务日志后重试。：)?start Codex: (?:The paging file is too small for this operation to complete\.?|页面文件太小，无法完成操作。?)$/i.test(rawDetail)) {
    return {
      title: "执行失败",
      detail: "Windows 虚拟内存不足（错误 1455）。请关闭占用内存的程序，或增大系统分页文件后重试。",
      deferFallback: false,
    };
  }
  const detail = localizedErrorDetail(rawDetail, "任务执行失败，请查看任务日志后重试。");
  if (event.type === "run.failed" || event.type === "run.interrupted") {
    return { title: event.type === "run.interrupted" ? "执行中断" : "执行失败", detail, deferFallback: isGenericCodexExit(rawDetail) };
  }
  if (event.type === "error" || event.type === "turn.failed") {
    return { title: "执行错误", detail, deferFallback: false };
  }
  if (event.type === "stream.error") {
    return { title: "流错误", detail, deferFallback: false };
  }
  return null;
}

const codexApprovalNotice = "当前 Codex 会话配置了人工审批。后台运行无法接收人工确认，需要审批的操作会被拒绝。";
const notionStartupNotice = "Notion MCP 启动未完成，本轮无法使用 Notion。";
const notionAuthorizationNotice = "本轮无法使用 Notion MCP，请在对应运行环境中重新授权。";

function localizedCodexToolMessage(message: string): { text: string; isError?: true } | null {
  const plain = message.includes("\x1b[") ? message.replace(/\x1b\[[0-9;]*m/g, "").trim() : message;
  if (/^(?:\S+\s+)?ERROR codex_core::tools::router: error=exec_command failed: CreateProcess \{ message: "Rejected\(/.test(plain)) {
    const end = /\\?"\)" \}$/.exec(plain);
    if (end && plain.slice(0, end.index).endsWith(" rejected: blocked by policy")) {
      return { text: "Codex 执行策略拒绝了这条命令，命令未启动。", isError: true };
    }
    // 手机快照可能只保留日志开头，此时只能从 CreateProcess 的拒绝确认命令未启动。
    if (!end) return { text: "Codex 拒绝了这条命令，命令未启动。日志不完整，无法确认拒绝原因。", isError: true };
  }
  if (message === "Warning: -c/--config for model_reasoning_effort is deprecated. Use --effort <LEVEL>.") {
    return { text: "Codex CLI 已弃用通过 -c 设置推理强度的方式，推荐使用 --effort。" };
  }
  if (/^WARNING: This thread is configured to ask a human for approval\./.test(message)
    || /^- To (?:review requests yourself, run this turn from the TUI\.|change the thread's saved reviewer, pass .* to `codex exec resume`\.|disable approval prompts for this and future turns, pass .* to `codex exec resume`\.)$/.test(message)) {
    return { text: codexApprovalNotice };
  }
  if (/^(?:\S+\s+)?WARN codex_mcp_startup: MCP server unavailable server_name="notion" reason="startup still pending; omitted from this turn"$/.test(message)) {
    return { text: notionStartupNotice };
  }
  if (/^(?:\S+\s+)?ERROR rmcp::transport::worker: /.test(message)) {
    if (message.includes("AuthRequired(AuthRequiredError")
      && message.includes("https://mcp.notion.com/.well-known/oauth-protected-resource/")) {
      return { text: notionAuthorizationNotice };
    }
    if (message.includes("when Client(HttpRequest(")
      && message.includes("error sending request for url (https://mcp.notion.com/mcp)")) {
      return { text: "Notion MCP 请求发送异常。请检查网络或代理，并在 MCP 管理中测试连接。" };
    }
  }
  const session = /^(?:\S+\s+)?ERROR codex_core::tools::router: error=write_stdin failed: Unknown process id (\d+)$/.exec(message);
  return session ? { text: `Codex 命令会话 ${session[1]} 已失效。需要该命令的结果时，请重新运行该命令。` } : null;
}

// CLI 把匹配失败的上下文逐行写到 stderr，没有结束标记。仅折叠能识别的
// 源码行，遇到其他输出立即结束，避免吞掉随后到达的独立故障。
const patchMismatch = /^(?:\d{4}-\d\d-\d\dT\S+\s+)?ERROR codex_core::tools::router: error=apply_patch verification failed: Failed to find expected lines in (.+)$/;
function isPatchSourceLine(line: string, patchTarget: string): boolean {
  if (/^<(?:ERROR|FATAL|WARN|WARNING|PANIC)>/i.test(line)) return false;
  // codexDiagnostic 会截断超长行，结尾的括号和分号可能已被截掉。
  const truncated = line.endsWith("... [TRUNCATED]");
  if (/\.go:$/i.test(patchTarget)) {
    // 形如 error(...) 的诊断也符合调用外观，优先保留在错误摘要中。
    if (/^(?:error|warn(?:ing)?|fatal|panic|fail(?:ed|ure)?|exit)\s*\(/i.test(line)) return false;
    if (/^(?:case\s+.+:|default:)(?:\s*\/\/.*)?$/.test(line) || /^\/\/(?:\s|$|go:)/.test(line)) return true;
    // 用 gofmt 的等号空格区分普通赋值与 stderr 的 key=value 字段。
    const goCall = /^(?:(?:\w+\s*,\s*)*\w+(?:\s*:=\s*|\s+=\s+))?[A-Za-z_]\w*(?:\.[A-Za-z_]\w*)*\(/;
    if ((truncated || line.endsWith(")")) && goCall.test(line)) return true;
  }
  if (truncated) {
    return /^(?:await\s+[\w$.]+\s*\(|expect\(|(?:const|let|var)\s+[\w$]+\s*=)/.test(line);
  }
  // 方括号日志、JSON、进程警告和 key=value 诊断也可能紧跟在源码之后。
  // 不凭首字符或等号判断，无法确认的行继续走普通错误展示。
  return /^(?:await\s+\S.*[;)]|expect\(.*\);?|(?:const|let|var)\s+\S.*=.+|(?:return|import|export)\s+\S.*;|(?:function|def|class|if|for|func)\s+\S.*[{:])$/.test(line)
    || /^<\/?[a-zA-Z][\w.:-]*(?:\s[^>]*)?\/?>$/.test(line)
    || /^[{}()[\],;]+$/.test(line)
    || /^[\w$.]+\s*\(.*\);$/.test(line);
}

// cliOutputDiagnostic 把一次运行的多行 stderr 合成一条诊断。
//
// CLI 是每条 stderr 一个事件（进度行、编译器提示、真实报错混在一起），逐条展示会刷屏，
// 所以桌面按 run 聚合成一条"CLI 输出"；手机端也共用这条聚合规则（它把后续行并进同一条卡），
// 两个界面对同一次失败给出的原因才会是同一段文字。
export function cliOutputDiagnostic(messages: string[]): { title: string; detail: string; rawOutput?: string; noticeOnly: boolean } | null {
  const translations = new Set<string>();
  const details: string[] = [];
  const rawOutput: string[] = [];
  const patches = new Map<string, number>();
  let incompletePaths = 0;
  let patchTarget: string | undefined;
  let noticeOnly = true;
  function addOutput(message: string, translation = localizedCodexToolMessage(message)) {
    if (!message || isIgnoredCLIStderr(message)) return;
    if (!translation || translation.isError) noticeOnly = false;
    if (translation) {
      if (!translations.has(translation.text)) details.push(translation.text);
      translations.add(translation.text);
      rawOutput.push(message);
    } else {
      details.push(message);
    }
  }
  for (const chunk of messages) {
    if (!patchTarget && !chunk.includes("\n") && !chunk.includes("error=apply_patch verification failed:")) {
      addOutput(chunk.trim());
      continue;
    }
    // 首行和源码可能分属不同事件。只提取确认属于补丁的行，其他段落保留内部格式。
    const lines = chunk.split(/\r?\n/);
    let start = 0;
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i].trim();
      if (!line) continue;
      const target = patchMismatch.exec(line)?.[1];
      const translation = target ? null : localizedCodexToolMessage(line);
      const ignored = isIgnoredCLIStderr(line);
      if (target) {
        // 手机快照按字节裁剪，可能只留下路径前缀。不能将前缀当成文件名或合并键。
        if (target.endsWith(":") && target.length > 1) {
          const path = target.slice(0, -1);
          patches.set(path, (patches.get(path) ?? 0) + 1);
        } else {
          incompletePaths++;
        }
        patchTarget = target;
      } else if (!ignored && (!patchTarget || !isPatchSourceLine(line, patchTarget))) {
        patchTarget = undefined;
        if (!translation) continue;
      }
      if (start < i) addOutput(lines.slice(start, i).join("\n").trim(), null);
      if (translation) addOutput(line, translation);
      else if (!ignored) rawOutput.push(line);
      start = i + 1;
    }
    if (start < lines.length) addOutput(lines.slice(start).join("\n").trim(), null);
  }
  if (!details.length && !patches.size && !incompletePaths) return null;
  if (translations.has(notionAuthorizationNotice) && translations.delete(notionStartupNotice)) {
    details.splice(details.indexOf(notionStartupNotice), 1);
  }
  const labels = new Map<string, number>();
  const files = Array.from(patches, ([path, count]) => {
    const label = shortenPath(path.replace(/\\/g, "/"));
    labels.set(label, (labels.get(label) ?? 0) + 1);
    return { path, label, count };
  });
  const summaries = files.map(({ path, label, count }) => {
    const file = labels.get(label) === 1 ? label : path;
    return file + " 未找到补丁要匹配的原文" + (count > 1 ? "（" + count + " 次）" : "") + "。";
  });
  if (incompletePaths) {
    summaries.push("未找到补丁要匹配的原文" + (incompletePaths > 1 ? "（" + incompletePaths + " 次）" : "") + "，文件路径不完整。");
  }
  const detail = details.join("\n");
  const fallback = "工具输出异常，请查看任务日志后重试。";
  const localized = noticeOnly ? detail : localizedErrorDetail(detail, fallback, rawOutputTerms, "工具输出异常");
  // 内部错误触发整组日志兜底时，仍保留已本地化的诊断。
  const visible = localized === fallback ? [...translations, fallback] : [localized];
  // 不拆开输出堆栈。仅对独立的已知错误补充固定文案，避免把认证失败一起隐藏。
  if (localized === fallback && details.some((line) => /^(?:\[ERROR\][ \t]*)?authentication failed[.!]?$/im.test(line))) {
    visible.unshift("身份验证失败，请检查登录状态。");
  }
  return {
    title: noticeOnly ? "CLI 提示" : "CLI 输出",
    detail: [...summaries, ...visible].filter(Boolean).join("\n"),
    rawOutput: rawOutput.length ? rawOutput.join("\n") : undefined,
    noticeOnly,
  };
}

export function buildTimeline(messages: Message[], events: Event[], pendingInteractionIds?: ReadonlySet<string>): TimelineItem[] {
  const results = new Map<string, ToolOutput>();
  const runStatuses = new Map<string, string>();
  // 每个 run 最后一条事件的时间：判断"这条会话启动阶段是否已经结束"要用它。
  // 预先算一遍（O(n)），否则每张 system 卡都要再扫一次事件表 —— 大会话 × 多轮 =
  // 每次渲染都做一遍 O(n²)，而 buildTimeline 是随流式输出反复调用的。
  const lastEventAtByRun = new Map<string, number>();
  const approvalStates = new Map<string, ApprovalEvent>();
  // 提问状态按 askId 聚合：pending 建卡，终态事件覆盖状态与答案。
  const askStates = new Map<string, { ask: Ask; createdAt: string; runId: string; pendingId?: string }>();
  for (const event of events) {
    const at = Date.parse(event.createdAt) || -Infinity;
    const known = lastEventAtByRun.get(event.runId);
    if (known === undefined || at > known) lastEventAtByRun.set(event.runId, at);
    if (event.type === "user") {
      for (const part of eventMessageParts(event)) {
        if (part?.type === "tool_result" && part.tool_use_id) {
          const isError = Boolean(part.is_error);
          const content = contentToText(part.content);
          results.set(`${event.runId}\0${part.tool_use_id}`, { content: isError ? localizedErrorDetail(content, "工具执行失败，请查看任务日志后重试。", rawOutputTerms) : content, isError });
        }
      }
    }
    if (event.type.startsWith("run.") && event.type !== "run.finalizing" && !runStatusIsFinished(runStatuses.get(event.runId) ?? "")) {
      runStatuses.set(event.runId, event.type.slice(4));
    }
    const approval = getApproval(event);
    if (approval && (approval.status !== "pending" || !pendingInteractionIds || pendingInteractionIds.has(event.id))) {
      const previous = approvalStates.get(approval.approvalId);
      // 历史补页和实时事件可能交错，已裁决的审批不能再变回待处理。
      if (!previous || approval.status !== "pending" || previous.approval.status === "pending") {
        approvalStates.set(approval.approvalId, { approval, runId: event.runId, createdAt: event.createdAt });
      }
    }
    const askEvent = getAskEvent(event);
    if (askEvent) {
      const existing = askStates.get(askEvent.askId);
      askStates.set(askEvent.askId, {
        ask: {
          askId: askEvent.askId,
          status: askEvent.status === "pending" && existing ? existing.ask.status : askEvent.status,
          questions: askEvent.questions || existing?.ask.questions || [],
          answers: askEvent.answers || existing?.ask.answers,
          notes: askEvent.notes || existing?.ask.notes,
        },
        // 卡片的落点固定在 pending 那一刻：终态事件只是改状态，不能把卡挪到时间线末尾。
        createdAt: askEvent.status === "pending" ? event.createdAt : existing?.createdAt || event.createdAt,
        runId: existing?.runId || event.runId,
        pendingId: askEvent.status === "pending" ? event.id : existing?.pendingId,
      });
    }
  }
  // 旧分页可能只有提问，答案在中间缺失的页。保留带答案的历史，只有仍可作答的提问才建待处理卡。
  for (const [id, entry] of askStates) {
    if (entry.ask.status !== "pending") continue;
    if (runStatusIsFinished(runStatuses.get(entry.runId) ?? "") ||
      (pendingInteractionIds && !pendingInteractionIds.has(entry.pendingId ?? ""))) {
      askStates.delete(id);
    }
  }
  const approvalsByRun = new Map<string, ApprovalEvent[]>();
  for (const approval of approvalStates.values()) {
    const approvals = approvalsByRun.get(approval.runId);
    if (approvals) approvals.push(approval);
    else approvalsByRun.set(approval.runId, [approval]);
  }
  for (const approvals of approvalsByRun.values()) {
    approvals.sort((left, right) => Date.parse(left.createdAt) - Date.parse(right.createdAt));
  }
  const usedApprovals = new Set<string>();

  const tools: ToolAction[] = [];
  for (const event of events) {
    if (event.type !== "assistant") continue;
    const payload = asRecord(event.payload);
    if (payload.parent_tool_use_id) continue;
    for (const part of eventMessageParts(event)) {
      if (part?.type !== "tool_use" || !part.id) continue;
      if (part.name === "Agent") continue;
      const input = asRecord(part.input);
      const command = typeof input.command === "string" ? input.command : "";
      const toolUseId = String(part.id);
      // 锚定优先用 tool_use_id（对 Bash 与 MCP 工具都成立）；旧事件没有该字段时
      // 回退到 Bash 命令文本匹配，兼容历史数据。
      const matched = approvalsByRun.get(event.runId)?.find((item) => {
        if (usedApprovals.has(item.approval.approvalId)) return false;
        if (item.approval.toolUseId) return item.approval.toolUseId === toolUseId;
        if (new Date(item.createdAt).getTime() < new Date(event.createdAt).getTime()) return false;
        const approvalCommand = item.approval.toolInput.command;
        return typeof approvalCommand === "string" && approvalCommand !== "" && approvalCommand === command;
      });
      if (matched) usedApprovals.add(matched.approval.approvalId);
      tools.push({
        id: String(part.id),
        runId: event.runId,
        name: String(part.name || "Tool"),
        input,
        createdAt: event.createdAt,
        output: results.get(`${event.runId}\0${part.id}`),
        approval: matched?.approval.status === "pending" && runStatusIsFinished(runStatuses.get(event.runId) ?? "")
          ? undefined
          : matched?.approval,
        runStatus: runStatuses.get(event.runId),
      });
    }
  }
  // 审批事件可能来自子代理，或审批对应的工具调用已在历史分页之外。
  // 只要本轮仍有待处理审批，就保留可操作的卡片。
  for (const { approval, runId, createdAt } of approvalStates.values()) {
    const status = runStatuses.get(runId);
    if (approval.status !== "pending" || usedApprovals.has(approval.approvalId) || runStatusIsFinished(status ?? "")) continue;
    tools.push({
      id: `approval:${approval.approvalId}`,
      runId,
      name: approval.toolName,
      input: approval.toolInput,
      createdAt,
      approval,
      runStatus: status,
    });
  }

  const codexTools = new Map<string, ToolAction>();
  for (const event of events) {
    if (event.type !== "item.started" && event.type !== "item.completed") continue;
    const item = asRecord(asRecord(event.payload).item);
    const itemType = String(item.type || "");
    if (itemType !== "command_execution" && itemType !== "file_change" && itemType !== "mcp_tool_call") continue;
    const id = String(item.id || event.id);
    const key = `codex:${event.runId}:${id}`;
    const changes = Array.isArray(item.changes) ? item.changes.map(asRecord) : [];
    const changeLabel = (kind: string): string => {
      switch (String(kind)) {
        case "add": return "新增";
        case "modify": return "修改";
        case "delete": return "删除";
        default: return "修改";
      }
    };
    const changeSummary = changes.map((change) => `${changeLabel(String(change.kind || ""))} ${shortenPath(String(change.path || "文件"))}`).join("\n");
    const changeDescription = changes.length > 0 ? changeSummary.replace(/\n/g, "、") : "修改项目文件";
    const mcp = itemType === "mcp_tool_call";
    const input = mcp ? asRecord(item.arguments) : itemType === "command_execution"
      ? { command: unwrapCodexShell(String(item.command || "")), description: "执行命令" }
      : { description: changeDescription, changes };
    const existing = codexTools.get(key);
    const changeDiffs = changes.map((change) => {
      const diff = typeof change.diff === "string" ? change.diff.trim() : "";
      const header = `${changeLabel(String(change.kind || ""))} ${shortenPath(String(change.path || "文件"))}`;
      return diff ? `${header}\n${diff}` : header;
    }).join("\n\n");
    const outputText = mcp ? contentToText(asRecord(item.result).content ?? asRecord(item.error).message) : itemType === "command_execution" ? String(item.aggregated_output || item.output || "") : changeDiffs || changeSummary;
    const failed = Number(item.exit_code ?? item.exitCode ?? 0) !== 0 || item.status === "failed" || item.status === "error" ||
      (mcp && (item.error != null || item.result?.isError === true || item.result?.is_error === true));
    codexTools.set(key, {
      id: key,
      runId: event.runId,
      name: mcp ? `mcp__${String(item.server || "MCP")}__${String(item.tool || "工具")}` : itemType === "command_execution" ? "终端命令" : "文件修改",
      input,
      createdAt: existing?.createdAt || event.createdAt,
      output: event.type === "item.completed" ? { content: failed ? localizedErrorDetail(outputText, "命令执行失败，请查看任务日志后重试。", rawOutputTerms) : outputText || "已完成", isError: failed } : existing?.output,
      runStatus: runStatuses.get(event.runId),
    });
  }
  tools.push(...codexTools.values());

  // Tool events and messages paginate independently. A media-only message is
  // still visible when its tool is outside the current window (or on a fork).
  const mediaOwners = new Map<string, ToolAction>();
  for (const tool of tools) {
    const id = tool.id.replace(`codex:${tool.runId}:`, "");
    if (tool.output) mediaOwners.set(`${tool.runId}\0${id}`, tool);
  }
  const visibleMessages = messages.filter((message) => {
    const first = message.parts?.[0];
    if (!first?.toolUseId || message.content || message.role !== "assistant") return true;
    const owner = mediaOwners.get(`${message.runId}\0${first.toolUseId}`);
    if (!owner?.output) return true;
    const parts = message.parts!.map((part) => ({ ...part, messageId: message.id }));
    owner.output = { ...owner.output, parts: [...(owner.output.parts ?? []), ...parts] };
    return false;
  });

  // system 事件（上下文压缩、API 重试、后台任务）的解析与手机端共用一份实现：
  // 见 systemItemFromEvent，这里只负责收集。
  const systemItems: SystemItem[] = [];
  for (const event of events) {
    const item = systemItemFromEvent(event);
    if (!item) continue;
    // 「正在恢复会话上下文」是**进行中**的读数，不是历史事实：这一轮结束后它已经
    // 不成立了，留在时间线上就是一句永远为真的假话（与 api_retry/compact 不同，
    // 那些记录的是"发生过一次重试/压缩"，回看时仍然成立）。所以只在 run 还活着时
    // 收进时间线；它同时仍参与 latestActiveStage 的状态条推导（那里直接读事件）。
    if (item.variant === "session") {
      const status = runStatuses.get(event.runId) || "";
      if (status && status !== "running" && status !== "queued") continue;
      // 与状态条同一判据：这一轮只要已经产生过更晚的事件（init / assistant / 工具），
      // "正在恢复"就已经不成立了。留着一张永远为真的旧卡，比不留更糟。
      const startedAt = Date.parse(item.createdAt) || -Infinity;
      const lastAt = lastEventAtByRun.get(event.runId);
      if (lastAt !== undefined && lastAt > startedAt) continue;
    }
    systemItems.push(item);
  }

  const errorItems: TimelineItem[] = [];
  const detailedRuns = new Set<string>();
  const seenDiagnostics = new Set<string>();
  const fallbackTerminalFailures: Array<{ event: Event; detail: string }> = [];
  const codexFastFailEvents = new Map<string, { event: Event; detail: string }>();
  const stderrDiagnostics = new Map<string, { event: Event; messages: string[] }>();
  const addDiagnostic = (event: Event, title: string, detail: string, detailed = true, rawOutput?: string) => {
    const normalized = detail.trim();
    if (!normalized) return;
    const key = `${event.runId}:${normalized}`;
    if (seenDiagnostics.has(key)) return;
    seenDiagnostics.add(key);
    if (detailed) detailedRuns.add(event.runId);
    const payload = asRecord(event.payload);
    const taskId = typeof payload.taskId === "string" && payload.taskId ? payload.taskId : undefined;
    errorItems.push({ kind: "error", id: event.id, createdAt: event.createdAt, runId: event.runId, title, detail: normalized, taskId, rawOutput });
  };
  for (const event of events) {
    const payload = asRecord(event.payload);
    const diagnostic = eventDiagnostic(event);
    if (diagnostic) {
      if (event.type === "run.failed" && event.runId && /^Codex 运行失败：托管进程退出码 3221226505\.?$/.test(diagnostic.detail)) {
        codexFastFailEvents.set(event.runId, { event, detail: diagnostic.detail });
      } else if (diagnostic.deferFallback) {
        fallbackTerminalFailures.push({ event, detail: diagnostic.detail });
      } else {
        addDiagnostic(event, diagnostic.title, diagnostic.detail);
      }
    }
    if (event.type === "stderr" && typeof payload.message === "string" && payload.message.trim() && !isIgnoredCLIStderr(payload.message)) {
      const existing = stderrDiagnostics.get(event.runId);
      if (existing) existing.messages.push(payload.message.trim());
      else stderrDiagnostics.set(event.runId, { event, messages: [payload.message.trim()] });
    }
  }
  // Windows 的快速失败退出码有多种原因。用同一轮的分配错误确认后，将原文移到终态卡。
  for (const [runId, { event, detail }] of codexFastFailEvents) {
    const stderr = stderrDiagnostics.get(runId);
    const allocationError = stderr?.messages.find((message) => /^memory allocation of \d+ bytes failed$/.test(message));
    if (stderr && allocationError) {
      stderr.messages = stderr.messages.filter((message) => message !== allocationError);
      addDiagnostic(event, "执行失败", `Codex 内存分配失败（${allocationError}）`);
    } else {
      addDiagnostic(event, "执行失败", detail);
    }
  }
  // CLI often emits one stderr event per line. Present one diagnostic per run
  // while retaining the complete output, instead of showing a card for every
  // progress line and compiler message.
  for (const { event, messages } of stderrDiagnostics.values()) {
    const diagnostic = cliOutputDiagnostic(messages);
    if (!diagnostic) continue;
    if (diagnostic.noticeOnly) {
      const system: SystemItem = { id: event.id, createdAt: event.createdAt, runId: event.runId, variant: "session", title: diagnostic.title, detail: diagnostic.detail, rawOutput: diagnostic.rawOutput };
      systemItems.push(system);
    } else {
      addDiagnostic(event, diagnostic.title, diagnostic.detail, false, diagnostic.rawOutput);
    }
  }
  // A structured error can replace a generic exit status. Stderr may contain
  // unrelated diagnostics and cannot establish the outcome of the turn.
  for (const { event, detail } of fallbackTerminalFailures) {
    if (!detailedRuns.has(event.runId)) addDiagnostic(event, "执行失败", detail, false);
  }
  const timeline: TimelineItem[] = [
    ...visibleMessages.map((message) => ({ kind: "message" as const, id: message.id, createdAt: message.createdAt, message })),
    ...tools.map((action) => ({ kind: "tool" as const, id: `tool:${action.runId}:${action.id}`, createdAt: action.createdAt, action })),
    ...systemItems.map((system) => ({ kind: "system" as const, id: system.id, createdAt: system.createdAt, system })),
    // 没有题目的事件不建卡：启动对账写出的 ask.cancelled 可能落在回放窗口边缘，
    // 只剩一条终态、没有 pending 的题目，渲染出来就是一张空卡。
    ...[...askStates.values()].filter((entry) => entry.ask.questions.length > 0).map((entry) => ({ kind: "ask" as const, id: entry.ask.askId, createdAt: entry.createdAt, runId: entry.runId, ask: entry.ask })),
    ...errorItems,
  ];
  return timeline.sort((left, right) => new Date(left.createdAt).getTime() - new Date(right.createdAt).getTime());
}

export function eventMessageParts(event: Event): Record<string, any>[] {
  const message = asRecord(event.payload).message;
  const content = typeof message === "string" ? message : asRecord(message).content;
  if (typeof content === "string") return content.trim() ? [{ type: "text", text: content }] : [];
  if (Array.isArray(content)) return content.map(asRecord);
  const block = asRecord(content);
  return typeof block.type === "string" ? [block] : [];
}

export function buildAgentExecutions(events: Event[], messages: Message[] = []): AgentExecution[] {
  const nodes = new Map<string, AgentNode>();
  const toolOwners = new Map<string, string>();
  const key = (runId: string, id: string) => `${runId}\0${id}`;
  const runStatuses = new Map<string, string>();
  const runCreatedAt = new Map<string, string>();
  const ensureNode = (id: string, runId: string, parentId: string | undefined, name: string, summary: string, createdAt: string) => {
    const existing = nodes.get(key(runId, id));
    if (existing) return existing;
    const node: AgentNode = { id, runId, parentId, name, summary, createdAt, status: "pending", logs: [], children: [] };
    nodes.set(key(runId, id), node);
    return node;
  };
  const appendLog = (ownerID: string | undefined, log: AgentLog) => {
    if (!ownerID) return;
    const owner = nodes.get(ownerID);
    if (!owner) return;
    owner.logs.push(log);
    if (owner.status === "pending") owner.status = "running";
  };

  for (const event of events) {
    if (!runCreatedAt.has(event.runId)) runCreatedAt.set(event.runId, event.createdAt);
    if (event.type.startsWith("run.") && event.type !== "run.finalizing") runStatuses.set(event.runId, event.type.slice(4));
    const payload = asRecord(event.payload);
    const parentID = typeof payload.parent_tool_use_id === "string" && payload.parent_tool_use_id ? payload.parent_tool_use_id : undefined;
    const parentKey = parentID ? key(event.runId, parentID) : "";
    if (event.type === "assistant") {
      for (const part of eventMessageParts(event)) {
        if (part.type === "tool_use" && typeof part.id === "string") {
          const name = typeof part.name === "string" ? part.name : "Tool";
          const input = asRecord(part.input);
          if (name === "Agent") ensureNode(part.id, event.runId, parentID, name, agentSummary(input), event.createdAt);
          toolOwners.set(key(event.runId, part.id), parentKey);
          appendLog(parentKey, { id: event.id + part.id, createdAt: event.createdAt, kind: "tool", title: name, detail: toolSummary(part) });
        }
        if (part.type === "text" && typeof part.text === "string" && part.text.trim()) appendLog(parentKey, { id: event.id + part.text, createdAt: event.createdAt, kind: "text", title: "输出", detail: part.text.trim() });
      }
      continue;
    }
    if (event.type === "user") {
      for (const part of eventMessageParts(event)) {
        if (part.type !== "tool_result" || typeof part.tool_use_id !== "string") continue;
        const toolKey = key(event.runId, part.tool_use_id);
        const ownerID = toolOwners.get(toolKey);
        const isError = Boolean(part.is_error);
        const output = contentToText(part.content);
        appendLog(ownerID, { id: event.id + part.tool_use_id, createdAt: event.createdAt, kind: "result", title: isError ? "工具失败" : "工具结果", detail: isError ? localizedErrorDetail(output, "工具执行失败，请查看任务日志后重试。", rawOutputTerms) : output, isError });
        const agent = nodes.get(toolKey);
        if (agent) agent.status = part.is_error ? "failed" : "completed";
      }
    }
    if (event.type === "stream.error") appendLog(parentKey, { id: event.id, createdAt: event.createdAt, kind: "error", title: "流错误", detail: localizedErrorDetail(payload.error, "无法读取工具输出，请稍后重试。"), isError: true });
  }

  // Native media is absent from the sanitized event log. Attach its durable
  // message to the same agent without leaking it into the primary transcript.
  for (const message of messages) {
    if (!message.runId || !message.parentToolUseId || !message.parts?.length) continue;
    const owner = nodes.get(key(message.runId, message.parentToolUseId));
    if (!owner) continue;
    owner.logs.push({ id: message.id, createdAt: message.createdAt, kind: "result", title: "媒体输出", detail: "", parts: message.parts });
  }

  const executions = new Map<string, AgentExecution>();
  for (const node of nodes.values()) {
    const execution = executions.get(node.runId) || { runId: node.runId, status: runStatuses.get(node.runId) || "running", incomplete: false, agents: [], createdAt: runCreatedAt.get(node.runId) || node.createdAt };
    executions.set(node.runId, execution);
    if (node.logs.some((log) => log.parts)) node.logs.sort((a, b) => Date.parse(a.createdAt) - Date.parse(b.createdAt));
    const parent = node.parentId && nodes.get(key(node.runId, node.parentId));
    if (parent) parent.children.push(node);
    else execution.agents.push(node);
  }
  for (const execution of executions.values()) {
    execution.status = runStatuses.get(execution.runId) || execution.status;
    if (["completed", "failed", "stopped", "interrupted", "cancelled"].includes(execution.status)) {
      const markUnresolved = (node: AgentNode) => {
        if (node.status === "pending" || node.status === "running") {
          if (execution.status === "completed") {
            node.status = "unresolved";
            execution.incomplete = true;
          } else {
            node.status = execution.status === "failed" ? "failed" : "stopped";
          }
        }
        node.children.forEach(markUnresolved);
      };
      execution.agents.forEach(markUnresolved);
    }
  }
  return [...executions.values()].sort((left, right) => new Date(left.createdAt).getTime() - new Date(right.createdAt).getTime());
}

export function subagentTextIndex(events: Event[]): Map<string, number[]> {
  const index = new Map<string, number[]>();
  for (const event of events) {
    const payload = asRecord(event.payload);
    if (event.type !== "assistant" || !payload.parent_tool_use_id) continue;
    const eventTime = new Date(event.createdAt).getTime();
    for (const part of eventMessageParts(event)) {
      if (part.type !== "text" || typeof part.text !== "string") continue;
      const times = index.get(part.text) || [];
      times.push(eventTime);
      index.set(part.text, times);
    }
  }
  return index;
}

export function isSubagentMessage(message: Message, indexedTexts: Map<string, number[]>): boolean {
  if (message.parentToolUseId) return true;
  if (message.runId) return false;
  if (message.role !== "assistant") return false;
  const messageTime = new Date(message.createdAt).getTime();
  return (indexedTexts.get(message.content) || []).some((eventTime) => Math.abs(eventTime - messageTime) <= 5_000);
}

export function flattenAgents(agents: AgentNode[]): AgentNode[] {
  return agents.flatMap((agent) => [agent, ...flattenAgents(agent.children)]);
}

export function timelineContentVersion(timeline: TimelineItem[], executions: AgentExecution[]): string {
  const timelineVersion = timeline.map((item) => {
    if (item.kind === "message") return `message:${item.id}:${item.message.content.length}`;
    if (item.kind === "tool") {
      return `tool:${item.id}:${item.action.output?.content.length || 0}:${item.action.approval?.status || ""}:${item.action.runStatus || ""}`;
    }
    if (item.kind === "system") return `system:${item.id}:${item.system.title}:${item.system.detail?.length || 0}`;
    // 提问卡片也要进版本签名：否则答完之后列表认为"内容没变"，卡片停在等待态。
    if (item.kind === "ask") return `ask:${item.id}:${item.ask.status}:${Object.keys(item.ask.answers || {}).length}`;
    return `error:${item.id}:${item.detail.length}`;
  });
  const nodeVersion = (node: AgentNode): string => [
    node.id,
    node.status,
    ...node.logs.map((log) => `${log.id}:${log.detail.length}`),
    ...node.children.map(nodeVersion),
  ].join(":");
  const executionVersion = executions.map((execution) => `${execution.runId}:${execution.status}:${execution.agents.map(nodeVersion).join(",")}`);
  return [...timelineVersion, ...executionVersion].join("|");
}
