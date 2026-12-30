// 通用工具函数 — 从 App.tsx 提取

export function contentToText(value: unknown): string {
  if (typeof value === "string") return value;
  if (Array.isArray(value)) return value.map(contentToText).filter(Boolean).join("\n");
  if (value && typeof value === "object") {
    const data = value as Record<string, unknown>;
    if (data.type === "image" || data.type === "image_url" || data.type === "output_image") return "";
    if (typeof data.text === "string") return data.text;
    if (typeof data.content === "string") return data.content;
    return JSON.stringify(value, null, 2);
  }
  return value == null ? "" : String(value);
}

// 目录/仓库名常含下划线；正文无衬线字体下 `_` 太细又贴基线，容易被误读成空格。
// 这类“字面目录名”统一挂 .literal-name（等宽渲染），保证下划线清晰可辨。
export function literalNameClass(name: string | undefined | null): string | undefined {
  return name && name.includes("_") ? "literal-name" : undefined;
}

// WSL 项目在 Windows 侧是 UNC 路径（\\wsl$\Ubuntu\home\root\projects 或
// \\wsl.localhost\Ubuntu\...）。界面上已有企鹅图标标明 WSL 环境，再重复一遍
// 发行版前缀只会挤占路径本身的位置，所以展示时剥掉前缀、转成 Linux 风格路径。
export function workspacePathForDisplay(path: string): string {
  const matched = /^\\\\wsl(?:\$|\.localhost)\\([^\\]+)(?:\\(.*))?$/i.exec(path);
  if (!matched) return path;
  const rest = (matched[2] ?? "").replaceAll("\\", "/");
  return `/${rest}`;
}

export function formatTime(value: string): string {
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "" : date.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit" });
}

export function formatHistoryTime(value: string): string {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  return date.toLocaleString("zh-CN", { month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit" });
}

export function formatTokens(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return "0";
  if (value >= 1_000_000) return `${(value / 1_000_000).toFixed(value >= 10_000_000 ? 0 : 1)}m`;
  if (value >= 1_000) return `${(value / 1_000).toFixed(value >= 10_000 ? 0 : 1)}k`;
  return String(value);
}

export function formatDuration(value: number): string {
  if (!Number.isFinite(value) || value < 0) return "--";
  const seconds = Math.floor(value / 1000);
  if (seconds < 60) return `${seconds}s`;
  const minutes = Math.floor(seconds / 60);
  return minutes < 60 ? `${minutes}m ${seconds % 60}s` : `${Math.floor(minutes / 60)}h ${minutes % 60}m`;
}

// 没有费用数据（缺失、NaN）和「确实没花钱」在数值上都是 0，打印 $0.0000 会让人误以为
// 已经统计过且结果为 0。这类无数据的场合统一走占位符，与同组其它指标的 "--" 保持一致。
export function formatCost(value: number): string {
  return Number.isFinite(value) && value > 0 ? `$${value.toFixed(4)}` : "--";
}

export function runDuration(run: import("./types").RunUsage | undefined, now: number): number {
  if (!run) return 0;
  if (run.durationMs > 0) return run.durationMs;
  const startedAt = run.startedAt ? new Date(run.startedAt).getTime() : Number.NaN;
  return Number.isNaN(startedAt) ? 0 : Math.max(0, now - startedAt);
}

export function usageInputWithoutCache(
  agentID: import("./types").AgentID,
  usage: Pick<import("./types").RunUsage, "inputTokens" | "cacheReadTokens" | "cacheCreationTokens">,
): number {
  // Codex reports cache reads and writes as subsets of input_tokens.
  if (agentID === "codex") {
    return Math.max(0, usage.inputTokens - usage.cacheReadTokens - usage.cacheCreationTokens);
  }
  return usage.inputTokens;
}

export function conversationContextView(
  usage: import("./types").ConversationUsageResponse | null,
  run: string | boolean,
  loadFailed: boolean,
) {
  const context = usage?.context;
  const current = !run || (typeof run === "string" ? context?.runId === run : context?.status === "running");
  const reading = (context?.contextUsedTokens ?? context?.contextInputTokens) ? context : usage?.previousContext;
  const previous = Boolean(reading && (reading !== context || !current || loadFailed));
  const recordedAt = previous ? (reading === context ? context?.contextRecordedAt ?? context?.completedAt : usage?.previousContext?.recordedAt) : undefined;
  const tokens = reading?.contextUsedTokens ?? reading?.contextInputTokens ?? 0;
  const window = reading?.contextWindow ?? context?.contextWindow ?? 0;
  const ratio = tokens > 0 && window > 0 ? tokens / window * 100 : null;
  const percent = ratio === null ? null : Math.min(100, Math.round(ratio));
  const level = previous || ratio === null ? "pending" : ratio >= 85 ? "danger" : ratio >= 70 ? "warning" : "normal";
  let status: string;
  if (previous) status = "最近一次读数";
  else if (ratio !== null) status = level === "danger" ? "上下文即将用尽" : level === "warning" ? "上下文接近上限" : "余量充足";
  else if (tokens) status = "窗口大小未知";
  else if (loadFailed) status = "上下文读取失败";
  else if (run && !current) status = "等待工具上报";
  else if (usage?.contextReason) status = usage.contextReason;
  else if (run || context?.status === "running") status = "等待工具上报";
  else if (!usage) status = "正在读取上下文";
  else if (context?.runId) status = "工具未提供上下文读数";
  else status = "暂无上下文读数";

  let used = "—";
  if (percent !== null) used = `${formatTokens(tokens)} / ${formatTokens(window)}`;
  else if (tokens) used = `已用 ${formatTokens(tokens)} tokens`;
  else if (window > 0) used = `窗口 ${formatTokens(window)} tokens`;
  const label = percent !== null ? `上下文 ${used}（${percent}%） · ${status}`
    : used !== "—" ? `上下文 ${used} · ${status}` : status;
  return { percent, level, status, used, label, previous, recordedAt, tokens, window };
}

export function requiredShortcutVariables(template: string): ("selection" | "error")[] {
  return (["selection", "error"] as const).filter((key) => template.includes(`\${${key}}`));
}

export function isNarrowConversationLayout(): boolean {
  return window.matchMedia("(max-width: 820px)").matches;
}

export function websocketAssistantMessageID(eventID: string, index: number): string {
  return `${eventID}:assistant-text:${index}`;
}

export function isTemporaryMessage(item: import("./types").Message): boolean {
  return item.id.includes(":assistant-text:");
}

export function mergeConversationItems<T extends { id: string; createdAt: string }>(history: T[], live: T[]): T[] {
  const items = new Map<string, T>();
  for (const item of history) items.set(item.id, item);
  for (const item of live) items.set(item.id, item);
  const merged = [...items.values()].sort((left, right) => new Date(left.createdAt).getTime() - new Date(right.createdAt).getTime());
  return merged.length === live.length && merged.every((item, index) => item === live[index]) ? live : merged;
}

function sameMessage(left: import("./types").Message, right: import("./types").Message): boolean {
  return left.id === right.id && left.runId === right.runId && left.clientRequestId === right.clientRequestId &&
    left.role === right.role && left.content === right.content && left.parentToolUseId === right.parentToolUseId && left.createdAt === right.createdAt &&
    (left.parts === right.parts || JSON.stringify(left.parts) === JSON.stringify(right.parts)) &&
    (left.attachments === right.attachments || Boolean(left.attachments && right.attachments && left.attachments.length === right.attachments.length &&
      left.attachments.every((item, index) => {
        const other = right.attachments![index];
        return item.path === other.path && item.mediaType === other.mediaType && item.size === other.size;
      })));
}

export function mergeReloadMessages(dbMessages: import("./types").Message[], currentMessages: import("./types").Message[]): import("./types").Message[] {
  const canonicalIndex = new Map<string, import("./types").Message>();
  for (const msg of dbMessages) {
    if (msg.role !== "assistant") continue;
    const key = msg.runId + "::" + (msg.parentToolUseId || "") + "::" + msg.content;
    canonicalIndex.set(key, msg);
  }

  const filtered = currentMessages.filter((item) => {
    if (!isTemporaryMessage(item)) return true;
    const key = (item.runId || "") + "::" + (item.parentToolUseId || "") + "::" + item.content;
    return !canonicalIndex.has(key);
  });

  // HTTP 每次反序列化都会产生新对象；内容一致时保留原消息与列表引用。
  // 内容、附件或服务端的规范消息 ID 变化时仍正常替换。
  const byID = new Map(currentMessages.map((message) => [message.id, message]));
  const stableMessages = dbMessages.map((message) => {
    const current = byID.get(message.id);
    return current && sameMessage(current, message) ? current : message;
  });
  const merged = mergeConversationItems([...filtered, ...stableMessages], []);
  return merged.length === currentMessages.length && merged.every((item, index) => item === currentMessages[index]) ? currentMessages : merged;
}

export function agentStatusLabel(status: import("./types").AgentStatus): string {
  return ({ pending: "等待开始", running: "执行中", completed: "已完成", failed: "执行失败", stopped: "已停止", unresolved: "结果未收齐" })[status];
}

export function agentSummary(input: Record<string, any>): string {
  const value = input.description || input.prompt || input.task || input.agent_type || input.subagent_type;
  return typeof value === "string" && value.trim() ? value.trim().replace(/\s+/g, " ") : "执行子任务";
}

export function toolSummary(part: Record<string, any>): string {
  const input = typeof part.input === "object" && part.input ? part.input as Record<string, any> : {};
  const value = input.command || input.description || input.path || input.prompt || input.query;
  return typeof value === "string" && value.trim() ? value.trim() : "";
}
