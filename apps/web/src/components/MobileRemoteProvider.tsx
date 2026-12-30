import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useNavigate } from "react-router-dom";
import { Capacitor, type PluginListenerHandle } from "@capacitor/core";
import { App as CapacitorApp } from "@capacitor/app";
import { LocalNotifications } from "@capacitor/local-notifications";
import { Toaster } from "sonner";
import { cloudURL } from "../features/remote/cloud-url";
import { MobileRemoteEventStreamContext, useMobileRemoteEventStream, type SharedMobileEvent } from "../features/remote/use-mobile-remote-event-stream";
import { mobileStreamScope, initializeMobileStreamCursor, readMobileNotificationBaseline, saveMobileStreamCursor } from "../features/remote/mobile-stream-state";
import { MobileNotificationDelivery, MOBILE_NOTIFICATION_MAX_AGE_MS, isRecoverableMobileNotification, sendNativeMobileNotification, type NotificationDiagnostic } from "../features/remote/mobile-notification-delivery";
import { MOBILE_DEVICES_CHANGED_EVENT, markDeviceRevoked, readActiveToken, readDevices, reconcileDevices, setActiveToken, updateDevice } from "../lib/mobile-devices";
import { isBackloggedMobileEvent, mobileNotificationContent, mobileNotificationDigest, notificationIDFromEventID, shouldNotifyWhileAway, shouldPresentMobileNotification, toNotificationPermission } from "../lib/mobile-notify";
import { useDocumentVisible } from "../lib/useDocumentVisible";
import { useUIPreferences } from "../stores/useUIPreferences";

type NotificationTarget = { instanceId: string; projectId: string; conversationId: string; taskId: string };
type MobileNotifications = {
  permission: NotificationPermission | "unsupported";
  requestPermission: () => Promise<NotificationPermission | "unsupported">;
  testNotification: () => Promise<void>;
  diagnostic: NotificationDiagnostic | null;
  pendingTarget: NotificationTarget | null;
  clearTarget: () => void;
};

const MobileNotificationsContext = createContext<MobileNotifications | null>(null);
const replayIdleTimeoutMs = 30_000;
export function useMobileNotifications() { return useContext(MobileNotificationsContext); }

function initialPermission(): NotificationPermission | "unsupported" {
  if (Capacitor.isNativePlatform()) return "default";
  return typeof Notification === "undefined" ? "unsupported" : Notification.permission;
}

function currentConnection() {
  const token = readActiveToken();
  const device = readDevices().find((item) => item.token === token && !item.revoked);
  return { activeToken: device ? token : "", instanceID: device?.instanceId || "" };
}

function isCurrentMobileToken(token: string): boolean {
  return !!token && token === readActiveToken() && readDevices().some((item) => item.token === token && !item.revoked);
}

/** 常驻于移动端路由之上：一条事件连接，同时供页面刷新和系统通知使用。 */
export function MobileRemoteProvider({ children }: { children: ReactNode }) {
  const navigate = useNavigate();
  const navigateRef = useRef(navigate);
  navigateRef.current = navigate;
  const { localPreferences, updateLocalPreferences } = useUIPreferences();
  const preferencesRef = useRef(localPreferences);
  preferencesRef.current = localPreferences;
  const [connection, setConnection] = useState(() => { reconcileDevices(); return currentConnection(); });
  const connectionRef = useRef(connection);
  connectionRef.current = connection;
  const [permission, setPermission] = useState(initialPermission);
  const [diagnostic, setDiagnostic] = useState<NotificationDiagnostic | null>(null);
  const [pendingTarget, setPendingTarget] = useState<NotificationTarget | null>(null);
  const backgroundRef = useRef(false);
  const awaySinceRef = useRef<number | null>(document.hidden ? Date.now() : null);
  const awayIntervalsRef = useRef<Array<{ start: number; end: number }>>([]);
  const visible = useDocumentVisible();
  const [resumeEpoch, setResumeEpoch] = useState(0);
  const startedAtRef = useRef(Date.now());
  const queueRef = useRef<MobileNotificationDelivery | null>(null);
  const replayRef = useRef({ through: 0, until: 0, checkingUntil: 0 });
  const handlersRef = useRef(new Set<(message: SharedMobileEvent) => void>());
  const sharedStream = useMemo(() => ({ subscribe: (handler: (message: SharedMobileEvent) => void) => {
    handlersRef.current.add(handler);
    return () => { handlersRef.current.delete(handler); };
  } }), []);
  const streamURL = connection.instanceID ? `${cloudURL}/v1/stream?${new URLSearchParams({ instanceId: connection.instanceID })}` : "";
  const scope = streamURL ? mobileStreamScope(streamURL) : "";
  const allowsNotification = useCallback((type: string) => shouldPresentMobileNotification(type, preferencesRef.current) &&
    (Capacitor.isNativePlatform() || preferencesRef.current.notifyWhenHidden), []);

  const reportError = useCallback((error: unknown) => {
    const message = error instanceof Error ? error.message : "通知连接异常";
    setDiagnostic({ at: Date.now(), status: "failed", message: message.slice(0, 250) });
    // 仅记录错误原因，不输出令牌、事件正文或用户消息。
    console.warn("[mobile-notifications]", message);
  }, []);

  const syncPermission = useCallback(async () => {
    const next = Capacitor.isNativePlatform()
      ? toNotificationPermission((await LocalNotifications.checkPermissions()).display)
      : initialPermission();
    setPermission(next);
    return next;
  }, []);

  const requestPermission = useCallback(async () => {
    const next = Capacitor.isNativePlatform()
      ? toNotificationPermission((await LocalNotifications.requestPermissions()).display)
      : typeof Notification === "undefined" ? "unsupported" : await Notification.requestPermission();
    setPermission(next);
    if (next === "granted") {
      // 先更新 ref，避免同一轮事件循环里的首条通知仍读到旧开关。
      preferencesRef.current = { ...preferencesRef.current, systemNotificationsEnabled: true };
      updateLocalPreferences({ systemNotificationsEnabled: true });
      void queueRef.current?.resume().catch(reportError);
    }
    return next;
  }, [reportError, updateLocalPreferences]);

  useEffect(() => {
    const sync = () => setConnection((previous) => {
      const next = currentConnection();
      return previous.activeToken === next.activeToken && previous.instanceID === next.instanceID ? previous : next;
    });
    window.addEventListener(MOBILE_DEVICES_CHANGED_EVENT, sync);
    window.addEventListener("storage", sync);
    sync();
    return () => {
      window.removeEventListener(MOBILE_DEVICES_CHANGED_EVENT, sync);
      window.removeEventListener("storage", sync);
    };
  }, []);

  useEffect(() => {
    if (!connection.activeToken || connection.instanceID) return;
    // 旧配对记录可能只有令牌。设置页启动也必须能回填电脑标识，不能依赖项目页先挂载。
    const token = connection.activeToken;
    let cancelled = false;
    let loading = false;
    let retry: ReturnType<typeof setTimeout> | undefined;
    let request: AbortController | undefined;
    const resolveInstance = async () => {
      if (cancelled || loading || !isCurrentMobileToken(token) || currentConnection().instanceID) return;
      if (retry !== undefined) clearTimeout(retry);
      loading = true;
      request = new AbortController();
      const timer = setTimeout(() => request?.abort(), 15_000);
      try {
        const response = await fetch(`${cloudURL}/v1/instances`, { headers: { Authorization: `Bearer ${token}` }, signal: request.signal });
        if (!response.ok) {
          if (!cancelled && isCurrentMobileToken(token) && (response.status === 401 || response.status === 403)) markDeviceRevoked(token);
          throw new Error(`无法恢复通知所属电脑 (${response.status})`);
        }
        const instances: unknown = await response.json();
        const info = Array.isArray(instances) ? instances[0] : null;
        if (!info || typeof info.instanceId !== "string" || !info.instanceId) throw new Error("尚未获取通知所属电脑，请检查电脑连接。");
        if (!cancelled && !request.signal.aborted && isCurrentMobileToken(token) && !currentConnection().instanceID) {
          updateDevice(token, { instanceId: info.instanceId, name: typeof info.name === "string" ? info.name : "" });
        }
      } catch (error) {
        if (!cancelled) reportError(error);
      } finally {
        clearTimeout(timer);
        loading = false;
        if (!cancelled && isCurrentMobileToken(token) && !currentConnection().instanceID) retry = setTimeout(() => { void resolveInstance(); }, 15_000);
      }
    };
    const onOnline = () => { void resolveInstance(); };
    window.addEventListener("online", onOnline);
    void resolveInstance();
    return () => {
      cancelled = true;
      request?.abort();
      if (retry !== undefined) clearTimeout(retry);
      window.removeEventListener("online", onOnline);
    };
  }, [connection.activeToken, connection.instanceID, reportError]);

  useEffect(() => {
    if (!scope) { queueRef.current = null; setDiagnostic(null); return; }
    const instanceId = connection.instanceID;
    const token = connection.activeToken;
    let cancelled = false;
    replayRef.current = { through: 0, until: 0, checkingUntil: Date.now() + 3_000 };
    const canSend = () => !cancelled && preferencesRef.current.systemNotificationsEnabled && isCurrentMobileToken(token);
    const allowsItem = (item: { eventType?: string }) => !item.eventType || allowsNotification(item.eventType);
    const queue = new MobileNotificationDelivery({
      scope, store: localStorage,
      waitForReplayUntil: () => Math.max(replayRef.current.until, replayRef.current.checkingUntil),
      enabled: () => preferencesRef.current.systemNotificationsEnabled && isCurrentMobileToken(token),
      // 旧队列未保存事件类型，保留原投递语义；新事件在每次重试时重新检查用户偏好。
      shouldSend: allowsItem,
      send: async (item) => {
        const id = notificationIDFromEventID(`${scope}:${item.id}`);
        if (Capacitor.isNativePlatform()) await sendNativeMobileNotification(LocalNotifications, id, item.content, instanceId,
          () => canSend() && allowsItem(item));
        else {
          if (typeof Notification === "undefined" || Notification.permission !== "granted") throw new Error("浏览器尚未允许系统通知。");
          new Notification(item.content.title, { body: item.content.body, tag: `${scope}:${item.id}` });
        }
      },
      // 断线/关 App 期间的补发结果合成一条；否则打开 App 会把之前跑过的任务逐条重弹。
      sendDigest: async (items) => {
        const single = items.length === 1 ? items[0] : null;
        const digest = mobileNotificationDigest(items);
        const content = items.some((item) => item.olderResultsOmitted === true)
          ? { ...digest, title: "近期任务结果", body: `较早的结果未纳入汇总。${digest.body}` }
          : digest;
        const id = notificationIDFromEventID(single ? `${scope}:${single.id}` : `${scope}:digest:${items[0].id}:${items[items.length - 1].id}:${items.length}`);
        if (Capacitor.isNativePlatform()) await sendNativeMobileNotification(LocalNotifications, id, content, instanceId,
          () => canSend() && items.every(allowsItem));
        else {
          if (typeof Notification === "undefined" || Notification.permission !== "granted") throw new Error("浏览器尚未允许系统通知。");
          new Notification(content.title, { body: content.body, tag: single ? `${scope}:${single.id}` : `${scope}:digest:${items[0].id}:${items[items.length - 1].id}:${items.length}` });
        }
      },
      onDiagnostic: (value) => { setDiagnostic(value); if (value.status === "failed") console.warn("[mobile-notifications]", value.message); },
    });
    queueRef.current = queue;
    setDiagnostic(queue.diagnostic);
    void queue.resume().catch(reportError);
    return () => { cancelled = true; queue.stop(); if (queueRef.current === queue) queueRef.current = null; };
  }, [scope, connection.activeToken, connection.instanceID, reportError, allowsNotification]);

  useEffect(() => {
    if (localPreferences.systemNotificationsEnabled) void queueRef.current?.resume().catch(reportError);
  }, [localPreferences.systemNotificationsEnabled, reportError]);

  useEffect(() => {
    let cancelled = false;
    let stateChanges = 0;
    const listeners: PluginListenerHandle[] = [];
    const keep = (handle: PluginListenerHandle) => { if (cancelled) void handle.remove(); else listeners.push(handle); };
    const resume = () => {
      void syncPermission().then(() => { if (!cancelled) return queueRef.current?.resume(); }).catch(reportError);
    };
    resume();
    const recordAwayState = () => {
      const away = document.hidden || backgroundRef.current;
      if (away && awaySinceRef.current === null) awaySinceRef.current = Date.now();
      if (!away && awaySinceRef.current !== null) {
        awayIntervalsRef.current = [...awayIntervalsRef.current, { start: awaySinceRef.current, end: Date.now() }].slice(-20);
        awaySinceRef.current = null;
        // WebView 解冻时旧连接可能仍在读积压。用已保存断点重连，先确定这次补发边界。
        if (connectionRef.current.instanceID) {
          replayRef.current.checkingUntil = Date.now() + 3_000;
          setResumeEpoch((epoch) => epoch + 1);
        }
      }
    };
    const onVisible = () => { recordAwayState(); if (!document.hidden) resume(); };
    window.addEventListener("online", resume);
    document.addEventListener("visibilitychange", onVisible);
    if (Capacitor.isNativePlatform()) {
      const initialStateRevision = stateChanges;
      void CapacitorApp.getState().then(({ isActive }) => {
        if (!cancelled && stateChanges === initialStateRevision) { backgroundRef.current = !isActive; recordAwayState(); }
      }).catch(reportError);
      void CapacitorApp.addListener("appStateChange", ({ isActive }) => {
        stateChanges++;
        backgroundRef.current = !isActive;
        recordAwayState();
        if (isActive) resume();
      }).then(keep).catch(reportError);
      void LocalNotifications.addListener("localNotificationActionPerformed", ({ notification }) => {
        const extra = notification.extra as Partial<NotificationTarget> | undefined;
        if (!extra || (!extra.projectId && !extra.taskId && !extra.conversationId)) return;
        const target = {
          instanceId: typeof extra.instanceId === "string" ? extra.instanceId : connectionRef.current.instanceID,
          projectId: typeof extra.projectId === "string" ? extra.projectId : "",
          conversationId: typeof extra.conversationId === "string" ? extra.conversationId : "",
          taskId: typeof extra.taskId === "string" ? extra.taskId : "",
        };
        const device = readDevices().find((item) => item.instanceId === target.instanceId && !item.revoked);
        if (!device) return;
        if (readActiveToken() !== device.token) setActiveToken(device.token);
        setPendingTarget(target);
        void navigateRef.current("/mobile");
      }).then(keep).catch(reportError);
    }
    return () => {
      cancelled = true;
      for (const handle of listeners) void handle.remove();
      window.removeEventListener("online", resume);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [reportError, syncPermission]);

  useMobileRemoteEventStream({
    ...connection, deviceEpoch: 0, reconnectEpoch: resumeEpoch, visible, streamURL,
    isCurrentToken: isCurrentMobileToken,
    prepareCursor: async (signal, resumeCursor) => {
      const { cursor, replayThrough } = await initializeMobileStreamCursor(localStorage, scope,
        `${cloudURL}/v1/instances/${encodeURIComponent(connection.instanceID)}/overview`, connection.activeToken, signal, resumeCursor);
      if (!signal.aborted && isCurrentMobileToken(connection.activeToken)) {
        const through = Math.max(replayRef.current.through, replayThrough);
        replayRef.current = { through, until: through > Number(cursor) ? Date.now() + replayIdleTimeoutMs : 0, checkingUntil: 0 };
        void queueRef.current?.flush().catch(reportError);
      }
      return cursor;
    },
    onCursor: (cursor) => {
      saveMobileStreamCursor(localStorage, scope, cursor);
      const replay = replayRef.current;
      if (replay.until && Number(cursor) >= replay.through) {
        replay.until = 0;
        void queueRef.current?.flush().catch(reportError);
      }
    },
    onError: (error) => {
      reportError(error);
      if (error instanceof Error && /\(401\)|\(403\)/.test(error.message)) {
        markDeviceRevoked(connection.activeToken);
        window.dispatchEvent(new Event("milevia:token-cleared"));
      }
    },
    onEvent: (event) => {
      const value = JSON.parse(String(event.data)) as { eventId?: string; type?: string; createdAt?: string; taskId?: string; payload?: unknown };
      const baseline = readMobileNotificationBaseline(localStorage, scope);
      if (baseline === null) throw new Error("通知接收基线不可用，请检查本地存储。");
      const sequence = Number(event.lastEventId);
      const afterBaseline = sequence > Number(baseline);
      const replayed = sequence > 0 && sequence <= replayRef.current.through;
      if (replayed && replayRef.current.until > Date.now()) replayRef.current.until = Date.now() + replayIdleTimeoutMs;
      const createdAt = Date.parse(value.createdAt || "");
      const recent = !Number.isFinite(createdAt) || createdAt >= Date.now() - MOBILE_NOTIFICATION_MAX_AGE_MS;
      const away = shouldNotifyWhileAway({ isNative: Capacitor.isNativePlatform(), nativeInBackground: backgroundRef.current, documentHidden: document.hidden });
      // 锁屏期间积压、回前台才被 JS 处理的完成事件，也属于补发，不能按“此刻在前台”丢弃。
      const missedWhileAway = awayIntervalsRef.current.some((interval) => createdAt >= interval.start && createdAt <= interval.end);
      const recoverable = isRecoverableMobileNotification(value.type);
      const recovered = (replayed || (Number.isFinite(createdAt) && (createdAt < startedAtRef.current || missedWhileAway))) && recoverable;
      // 解冻/重连时 SSE 读循环可能先于前后台回调处理积压，那时 away 为真、离场区间未闭合，
      // recovered 兜不住；"事件已经放了多久"是独立于回调顺序的判据。
      // 只汇总结果类事件：审批/提问这类可操作状态即使积压也要单独弹，不能埋进结果摘要。
      const backlog = isBackloggedMobileEvent(createdAt) && recoverable;
      const content = mobileNotificationContent(value);
      if (content && value.eventId && afterBaseline) {
        const actionable = value.type === "approval.pending" || value.type === "ask.pending" || value.type === "task.action_required";
        if (recent && (away || recovered) && (!replayed || recoverable || actionable) && allowsNotification(value.type || "")) {
          // 补发（断线/关 App/锁屏积压）的结果聚合成一条，避免打开 App 时逐条重弹。
          queueRef.current?.enqueue(value.eventId, content, Number.isFinite(createdAt) ? createdAt : Date.now(), value.type, { digest: recovered || backlog });
          void queueRef.current?.flush().catch(reportError);
        } else {
          queueRef.current?.rememberHandled(value.eventId);
        }
      }
      for (const handler of handlersRef.current) {
        try { handler({ ...connection, event }); } catch (error) { reportError(error); }
      }
      return true;
    },
    refreshSnapshot: () => {}, refreshGit: () => {},
  });

  const testNotification = useCallback(async () => {
    try {
      if (!Capacitor.isNativePlatform()) throw new Error("测试通知仅适用于手机 App。");
      await sendNativeMobileNotification(LocalNotifications, notificationIDFromEventID(`milevia-test:${Date.now()}`), {
        title: "Milevia 测试通知", body: "收到这条通知，说明系统通知通道可以使用。", projectId: "", conversationId: "", taskId: "",
      }, connectionRef.current.instanceID);
      setDiagnostic({ at: Date.now(), status: "scheduled", message: "测试通知已交给系统，请查看通知栏。" });
    } catch (error) { reportError(error); throw error; }
  }, [reportError]);

  const clearTarget = useCallback(() => setPendingTarget(null), []);
  return <MobileRemoteEventStreamContext.Provider value={sharedStream}>
    <MobileNotificationsContext.Provider value={{ permission, requestPermission, testNotification, diagnostic, pendingTarget, clearTarget }}>
      {children}
      <Toaster position="top-center" />
    </MobileNotificationsContext.Provider>
  </MobileRemoteEventStreamContext.Provider>;
}
