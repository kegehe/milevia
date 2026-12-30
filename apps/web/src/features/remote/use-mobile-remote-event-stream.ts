import { createContext, useContext, useEffect, useMemo, useRef } from "react";
import { advanceMobileStreamCursor, deduplicateMobileEvents } from "./mobile-stream-state";

export type SharedMobileEvent = { instanceID: string; activeToken: string; event: MessageEvent };
export const MobileRemoteEventStreamContext = createContext<{
  subscribe: (handler: (message: SharedMobileEvent) => void) => () => void;
} | null>(null);

export const streamIdleTimeoutMs = 45_000;

export async function consumeMobileEventStream(url: string, token: string, lastEventID: string, onMessage: (event: MessageEvent) => void, signal: AbortSignal) {
  const headers = new Headers({ Accept: "text/event-stream", Authorization: `Bearer ${token}` });
  if (lastEventID) headers.set("Last-Event-ID", lastEventID);
  const controller = new AbortController();
  const abortByCaller = () => controller.abort();
  if (signal.aborted) controller.abort();
  else signal.addEventListener("abort", abortByCaller, { once: true });
  let idleTimer: number | undefined;
  const armIdleWatchdog = () => {
    if (idleTimer !== undefined) window.clearTimeout(idleTimer);
    idleTimer = window.setTimeout(() => controller.abort(), streamIdleTimeoutMs);
  };
  try {
    armIdleWatchdog();
    const response = await fetch(url, { headers, signal: controller.signal });
    if (!response.ok) throw new Error(`stream request failed (${response.status})`);
    if (!response.body) throw new Error("stream response has no body");
    const reader = response.body.getReader();
    const decoder = new TextDecoder();
    let buffer = "";
    let eventID = "";
    let data: string[] = [];
    let dispatched = 0;
    const dispatch = () => {
      if (data.length > 0) {
        onMessage(new MessageEvent("message", { data: data.join("\n"), lastEventId: eventID }));
        dispatched += 1;
      }
      data = [];
      eventID = "";
    };
    const processLine = (line: string) => {
      if (line === "") { dispatch(); return; }
      if (line.startsWith(":")) return;
      const separator = line.indexOf(":");
      const field = separator < 0 ? line : line.slice(0, separator);
      const value = separator < 0 ? "" : line.slice(separator + 1).replace(/^ /, "");
      if (field === "id") eventID = value;
      if (field === "data") data.push(value);
    };
    armIdleWatchdog();
    while (!controller.signal.aborted) {
      const next = await reader.read();
      // 缺少空行的帧可能只收到一部分。重连后从上一条完整事件补收。
      if (next.done || controller.signal.aborted) break;
      armIdleWatchdog();
      buffer += decoder.decode(next.value, { stream: true });
      const lines = buffer.split(/\r?\n/);
      buffer = lines.pop() || "";
      for (const line of lines) {
        processLine(line);
        // 回放的大块响应需要定期让出主线程，项目卡片和交互才能及时绘制。
        if (dispatched >= 64) {
          dispatched = 0;
          if (!document.hidden) await new Promise<void>((resolve) => window.setTimeout(resolve, 0));
          if (controller.signal.aborted) return;
        }
      }
    }
  } finally {
    controller.abort();
    if (idleTimer !== undefined) window.clearTimeout(idleTimer);
    signal.removeEventListener("abort", abortByCaller);
  }
}

// 周期兜底刷新传 silent：移动网络抖动时，非静默的失败会每 10 秒弹一次
// “当前显示的是最近一次同步快照”，而这条兜底的本意只是安静地对齐状态。
type RefreshSnapshot = (options?: { silent?: boolean; background?: boolean }) => Promise<unknown> | unknown;

export function useMobileRemoteEventStream(options: {
  instanceID: string;
  activeToken: string;
  deviceEpoch: number;
  reconnectEpoch?: number;
  visible: boolean;
  streamURL: string;
  isCurrentToken: (token: string) => boolean;
  onEvent: (event: MessageEvent) => boolean;
  refreshSnapshot: RefreshSnapshot;
  refreshGit: () => void;
  prepareCursor?: (signal: AbortSignal, cursor: string) => Promise<string>;
  onCursor?: (cursor: string) => void;
  onError?: (error: unknown) => void;
}) {
  const shared = useContext(MobileRemoteEventStreamContext);
  // 同一设备回到前台时重连，旧片段仍留在页面里。保留本次运行已处理的序号。
  const seenSequences = useMemo(() => new Set<string>(), [options.instanceID, options.activeToken, options.deviceEpoch, options.streamURL]);
  const eventRef = useRef(options.onEvent);
  const refreshSnapshotRef = useRef(options.refreshSnapshot);
  const refreshGitRef = useRef(options.refreshGit);
  const isCurrentTokenRef = useRef(options.isCurrentToken);
  const visibleRef = useRef(options.visible);
  const wasVisibleRef = useRef(options.visible);
  const cursorRef = useRef(options.onCursor);
  const errorRef = useRef(options.onError);
  const prepareCursorRef = useRef(options.prepareCursor);
  cursorRef.current = options.onCursor;
  errorRef.current = options.onError;
  prepareCursorRef.current = options.prepareCursor;
  eventRef.current = options.onEvent;
  refreshSnapshotRef.current = options.refreshSnapshot;
  refreshGitRef.current = options.refreshGit;
  isCurrentTokenRef.current = options.isCurrentToken;
  visibleRef.current = options.visible;
  useEffect(() => {
    if (!options.instanceID || !options.activeToken) return;
    const controller = new AbortController();
    let stopped = false;
    let lastEventID = "";
    let fallbackTimer: number | null = null;
    let refreshTimer: number | null = null;
    let gitRefreshTimer: number | null = null;
    // 兜底快照轮询在 effect 内无条件启动，shared 常驻连接模式下同样生效。
    // 页面会认领大多数实时事件（返回 true 表示不需要额外刷新），而项目磁贴的
    // running、任务/会话结构只存在于快照里，必须有一条周期性的权威对齐通道。
    // 10 秒：控制服务的快照组装已不再做技能扫描（毫秒级响应），而手机端停在
    // 项目列表页时，“运行中/未运行”只能靠它更新。
    const startFallbackTimer = () => {
      if (fallbackTimer !== null) return;
      fallbackTimer = window.setInterval(() => {
        if (visibleRef.current) void refreshSnapshotRef.current({ silent: true, background: true });
      }, 10_000);
    };
    const scheduleSnapshotRefresh = () => {
      if (refreshTimer !== null) return;
      refreshTimer = window.setTimeout(() => {
        refreshTimer = null;
        if (visibleRef.current) void refreshSnapshotRef.current({ background: true });
      }, 500);
    };
    const scheduleGitRefresh = () => {
      if (gitRefreshTimer !== null) return;
      gitRefreshTimer = window.setTimeout(() => {
        gitRefreshTimer = null;
        if (visibleRef.current) refreshGitRef.current();
      }, 3000);
    };
    const wait = (delay: number) => new Promise<void>((resolve) => {
      const done = () => { window.clearTimeout(timer); controller.signal.removeEventListener("abort", done); resolve(); };
      const timer = window.setTimeout(done, delay);
      controller.signal.addEventListener("abort", done, { once: true });
    });
    const runStream = async () => {
      let retryDelay = 1000;
      const handleEvent = deduplicateMobileEvents((event) => {
        if (!eventRef.current(event)) {
          scheduleSnapshotRefresh();
          scheduleGitRefresh();
        }
      }, seenSequences);
      const deliver = (event: MessageEvent) => {
        if (stopped || !isCurrentTokenRef.current(options.activeToken)) return;
        handleEvent(event);
        // 事件处理后单独保存断点。写入失败时可以重试保存，已应用的片段只处理一次。
        const nextCursor = advanceMobileStreamCursor(lastEventID, event.lastEventId);
        if (nextCursor !== lastEventID) {
          cursorRef.current?.(nextCursor);
          lastEventID = nextCursor;
        }
      };
      while (!stopped && !controller.signal.aborted && isCurrentTokenRef.current(options.activeToken)) {
        try {
          lastEventID = await prepareCursorRef.current?.(controller.signal, lastEventID) ?? lastEventID;
          if (stopped || controller.signal.aborted || !isCurrentTokenRef.current(options.activeToken)) break;
          await consumeMobileEventStream(options.streamURL, options.activeToken, lastEventID, deliver, controller.signal);
          if (stopped || controller.signal.aborted || !isCurrentTokenRef.current(options.activeToken)) break;
          await wait(retryDelay);
          retryDelay = 1000;
        } catch (error) {
          if (stopped || controller.signal.aborted || !isCurrentTokenRef.current(options.activeToken)) break;
          errorRef.current?.(error);
          startFallbackTimer();
          await wait(retryDelay);
          retryDelay = Math.min(retryDelay * 2, 30_000);
        }
      }
    };
    startFallbackTimer();
    // 页面只订阅常驻连接，进入设置页时仅移除页面监听，不关闭连接。
    const unsubscribe = shared?.subscribe((message) => {
      if (stopped || message.instanceID !== options.instanceID || message.activeToken !== options.activeToken ||
        !isCurrentTokenRef.current(options.activeToken)) return;
      if (!eventRef.current(message.event)) {
        scheduleSnapshotRefresh();
        scheduleGitRefresh();
      }
    });
    if (!shared) void runStream();
    return () => {
      stopped = true;
      unsubscribe?.();
      controller.abort();
      if (fallbackTimer !== null) window.clearInterval(fallbackTimer);
      if (refreshTimer !== null) window.clearTimeout(refreshTimer);
      if (gitRefreshTimer !== null) window.clearTimeout(gitRefreshTimer);
    };
  }, [options.instanceID, options.activeToken, options.deviceEpoch, options.streamURL, shared, options.reconnectEpoch, seenSequences]);
  useEffect(() => {
    const wasVisible = wasVisibleRef.current;
    wasVisibleRef.current = options.visible;
    if (!options.visible || wasVisible || !options.instanceID) return;
    void refreshSnapshotRef.current({ background: true });
    refreshGitRef.current();
  }, [options.visible, options.instanceID]);
}
