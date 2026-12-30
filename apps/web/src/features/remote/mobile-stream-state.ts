import type { DeviceStore } from "../../lib/mobile-devices";

export function mobileStreamScope(streamURL: string): string {
  const url = new URL(streamURL, "https://localhost");
  return `${url.origin}/${encodeURIComponent(url.searchParams.get("instanceId") || "")}`;
}

function readCursor(store: DeviceStore, key: string): string | null {
  try {
    const value = store.getItem(key);
    return value !== null && /^(0|[1-9]\d*)$/.test(value) && Number.isSafeInteger(Number(value)) ? value : null;
  } catch { return null; }
}

export function readMobileStreamCursor(store: DeviceStore, scope: string): string | null {
  return readCursor(store, `milevia.stream-cursor.v1:${scope}`);
}

export function readMobileNotificationBaseline(store: DeviceStore, scope: string): string | null {
  return readCursor(store, `milevia.notification-baseline.v1:${scope}`);
}

export function advanceMobileStreamCursor(previous: string, incoming: string): string {
  if (!/^(0|[1-9]\d*)$/.test(incoming) || !Number.isSafeInteger(Number(incoming))) return previous;
  return !previous || Number(incoming) > Number(previous) ? incoming : previous;
}

// 断点之后云端还会回查最近 100 个序号。按本次订阅实际处理过的序号去重，
// 不能按 <= 游标过滤，否则会漏掉乱序补送的事件。处理抛错时仍允许重试。
export function deduplicateMobileEvents(deliver: (event: MessageEvent) => void, seen = new Set<string>()) {
  return (event: MessageEvent) => {
    const id = event.lastEventId;
    if (id && seen.has(id)) return;
    deliver(event);
    if (!id) return;
    seen.add(id);
    if (seen.size > 256) seen.delete(seen.values().next().value!);
  };
}

function initializeNotificationBaseline(store: DeviceStore, scope: string, cursor: string): void {
  // 基线固定为首次接收的位置，不能随断点推进，否则重启会漏掉离线期间的结果。
  if (readMobileNotificationBaseline(store, scope) === null) {
    store.setItem(`milevia.notification-baseline.v1:${scope}`, cursor);
  }
}

/** 只有事件处理完（包括写入待投递队列）后，才允许推进持久断点。 */
export function saveMobileStreamCursor(store: DeviceStore, scope: string, cursor: string): void {
  if (!/^(0|[1-9]\d*)$/.test(cursor) || !Number.isSafeInteger(Number(cursor))) return;
  const previous = readMobileStreamCursor(store, scope);
  if (previous !== null && Number(previous) >= Number(cursor)) return;
  store.setItem(`milevia.stream-cursor.v1:${scope}`, cursor);
}

export async function initializeMobileStreamCursor(store: DeviceStore, scope: string, overviewURL: string, token: string, signal: AbortSignal, resumeCursor = "") {
  const stored = readMobileStreamCursor(store, scope) ?? readMobileNotificationBaseline(store, scope);
  const saved = advanceMobileStreamCursor(stored ?? "", resumeCursor) || null;
  if (saved !== null) {
    initializeNotificationBaseline(store, scope, saved);
    saveMobileStreamCursor(store, scope, saved);
  }
  // 只读取序号。每次连接都用当前云端序号划定这批补发的终点。
  const controller = new AbortController();
  const abort = () => controller.abort();
  if (signal.aborted) controller.abort();
  else signal.addEventListener("abort", abort, { once: true });
  const timer = setTimeout(abort, saved === null ? 15_000 : 3_000);
  let newest: number;
  try {
    const response = await fetch(overviewURL, { headers: { Authorization: `Bearer ${token}` }, signal: controller.signal });
    if (!response.ok) throw new Error(`无法建立通知接收断点 (${response.status})`);
    const overview = await response.json();
    newest = overview?.lastAgentSequence;
    if (!Number.isSafeInteger(newest) || newest < 0) throw new Error("通知事件序号格式无效");
    if (controller.signal.aborted) throw new Error("建立通知接收断点已取消或超时");
  } catch (cause) {
    // 已有断点时，概览超时也可以继续接收事件，按事件时间判断是否补发。
    if (saved !== null && !signal.aborted) return { cursor: saved, replayThrough: Number(saved) };
    throw cause;
  } finally {
    clearTimeout(timer);
    signal.removeEventListener("abort", abort);
    controller.abort();
  }
  const cursor = saved ?? String(newest);
  initializeNotificationBaseline(store, scope, cursor);
  saveMobileStreamCursor(store, scope, cursor);
  return { cursor, replayThrough: Math.max(Number(cursor), newest) };
}
