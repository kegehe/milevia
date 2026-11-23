import type { Event } from "./types";

function isTimelineTelemetry(event: Event): boolean {
  if (event.type === "usage.updated" || event.type === "tool_progress") return true;
  if (event.type !== "system") return false;
  const payload = event.payload as { subtype?: unknown; status?: unknown; compact_result?: unknown } | null;
  return payload?.subtype === "task_progress" ||
    (payload?.subtype === "status" && payload.status === "requesting" && !payload.compact_result);
}

/**
 * 用量与工具进度不建卡，但会参与启动状态和 Agent 起始时间判断。
 * 为这两种用途保留必要的代表事件，其余更新不使整条时间线失效。
 * 原始 events 仍完整保留，供运行状态等其他消费者使用。
 */
export function createTimelineEventSelector() {
  let previous: Event[] = [];
  return (events: Event[]): Event[] => {
    const telemetry = new Set<Event>();
    const lastContentAt = new Map<string, number>();
    const startingAt = new Map<string, number>();
    for (const event of events) {
      if (isTimelineTelemetry(event)) {
        telemetry.add(event);
        continue;
      }
      const at = Date.parse(event.createdAt) || -Infinity;
      lastContentAt.set(event.runId, Math.max(lastContentAt.get(event.runId) ?? -Infinity, at));
      const payload = event.payload as { subtype?: unknown } | null;
      if (event.type === "system" && payload?.subtype === "session_starting") {
        startingAt.set(event.runId, Math.max(startingAt.get(event.runId) ?? -Infinity, at));
      }
    }
    const seenRuns = new Set<string>();
    const endedStarting = new Set<string>();
    const selected = events.filter((event) => {
      const firstInRun = !seenRuns.has(event.runId);
      seenRuns.add(event.runId);
      if (!telemetry.has(event)) return true;
      const start = startingAt.get(event.runId);
      const lastContent = lastContentAt.get(event.runId) ?? -Infinity;
      // 已有更晚的普通事件时，启动卡本来就已结束；否则保留首个使它结束的遥测。
      const endsStarting = start !== undefined && lastContent <= start &&
        (Date.parse(event.createdAt) || -Infinity) > start && !endedStarting.has(event.runId);
      if (endsStarting) endedStarting.add(event.runId);
      return (firstInRun && lastContentAt.has(event.runId)) || endsStarting;
    });
    if (selected.length === previous.length && selected.every((event, index) => event === previous[index])) return previous;
    previous = selected;
    return selected;
  };
}
