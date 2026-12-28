import { cliOutputDiagnostic } from "../../lib/timeline";
import { mergeStderrEvents, type StderrEvent } from "./snapshot-notice-merge";

type Notice = { id: string; stderrEvents?: StderrEvent[] };

// 旧版缓存保存的是卡片。只恢复可校验的日志字段，重新分类，不复用旧标题或交互状态。
export function restoreCachedStderr(record: Record<string, unknown>) {
  const { id, runId, createdAt, stderrLines } = record;
  if (record.type || record.merge !== "append" || typeof runId !== "string" ||
      typeof createdAt !== "string" || typeof id !== "string" || id !== "stderr:" + (runId || createdAt) ||
      !Array.isArray(stderrLines) || !stderrLines.every((line) => typeof line === "string")) return null;
  const saved = record.stderrEvents;
  const stderrEvents: StderrEvent[] = stderrLines.map((message, index) => {
    const event = Array.isArray(saved) ? saved[index] : undefined;
    if (event?.message === message && typeof event.id === "string" && typeof event.createdAt === "string") {
      return { id: event.id, message, createdAt: event.createdAt };
    }
    return { id: "", message, createdAt };
  });
  const output = cliOutputDiagnostic(stderrLines);
  if (!output) return null;
  return {
    id, runId, createdAt, merge: "append" as const, stderrEvents, stderrLines,
    variant: output.noticeOnly ? "session" as const : "error" as const,
    title: output.title, detail: output.detail, rawOutput: output.rawOutput,
  };
}

// 固定时间窗从首条开始计时。持续输出不会把刷新时间不断往后推。
export function createStderrBatch<N extends Notice>(publish: (entry: { conversationId: string; notice: N }) => void) {
  let first: { conversationId: string; notice: N } | undefined;
  let events: StderrEvent[] = [];
  let timer: ReturnType<typeof setTimeout> | undefined;

  function clear() {
    clearTimeout(timer);
    timer = undefined;
    first = undefined;
    events = [];
  }

  function flush() {
    if (!first) return;
    const entry = first;
    const pending = events;
    clear();
    if (pending.length === 1) return publish(entry);
    const stderrEvents = mergeStderrEvents([], pending);
    const stderrLines = stderrEvents.map((event) => event.message);
    const output = cliOutputDiagnostic(stderrLines);
    if (!output) return;
    publish({
      conversationId: entry.conversationId,
      notice: {
        ...entry.notice, createdAt: stderrEvents[0].createdAt, stderrEvents, stderrLines,
        variant: output.noticeOnly ? "session" : "error",
        title: output.title, detail: output.detail, rawOutput: output.rawOutput,
      },
    });
  }

  function push(entry: { conversationId: string; notice: N }) {
    const incoming = entry.notice.stderrEvents;
    if (!incoming?.length) {
      flush();
      return publish(entry);
    }
    if (first && (first.conversationId !== entry.conversationId || first.notice.id !== entry.notice.id)) flush();
    if (!first) {
      first = entry;
      timer = setTimeout(flush, 32);
    }
    events.push(...incoming);
  }

  return { push, flush, clear };
}
