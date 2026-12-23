import { isWithinQuietHours, priorityForType } from "./notifications";

// 手机端系统通知的纯逻辑。
//
// 单独成文件、**不 import 任何 Capacitor 模块**，是为了能被 `node --test` 直接跑
// （同 features/updater/android-release.ts 与 lib/mobile-devices.ts 的既有做法）。
// 插件调用与待投递队列由 MobileRemoteProvider 持有，本文件只回答"该不该发、发什么、跳哪"。
//
// 背景：手机端的系统通知有两条通道，语义完全不同 ——
//   · 原生包（Capacitor Android）走 @capacitor/local-notifications 的**本地通知**，
//     由 App 自己把已经拿到的事件丢进系统通知栏。不需要服务器、不需要 FCM/厂商推送，
//     但**前提是 App 进程还活着**。
//   · 浏览器（手机直接开网页）走 Web Notification API，判定见 lib/notifications.ts
//     的 webNotificationsSupported —— 它回答的是"Web Notification 能不能用"，
//     原生包里那个答案仍然是不能用（Android WebView 不把 Web Notification 接到通知栏）。
// 两者不要合并成一个函数：同一个问题"能不能发通知"，两边成立的理由不同。

/** 当前环境的通知投递通道。 */
export function notificationBackend(env: {
  isNativePlatform: boolean;
  hasNotificationAPI: boolean;
}): "native" | "web" | "none" {
  if (env.isNativePlatform) return "native";
  return env.hasNotificationAPI ? "web" : "none";
}

/**
 * 插件权限态 → 页面既有的 `NotificationPermission | "unsupported"` 口径。
 *
 * 插件用的是 `'prompt' | 'prompt-with-rationale' | 'granted' | 'denied'`，后两者与
 * `NotificationPermission` 同名；前两者都是"还没授权"，一律映射成 `"default"` ——
 * 页面上那两颗「开启通知」入口判的就是 `=== "default"`，映射过来它们的判定一个字不用改。
 *
 * 读不出可识别的取值时返回 `"unsupported"`：收起入口，而不是留一颗点了没反应的哑按钮。
 */
export function toNotificationPermission(display: unknown): NotificationPermission | "unsupported" {
  if (display === "granted" || display === "denied" || display === "default") return display;
  if (display === "prompt" || display === "prompt-with-rationale") return "default";
  return "unsupported";
}

/**
 * 是否值得打扰用户。
 *
 * 会话消息（`assistant.delta` / `assistant.message` 等）不在其中：用户回到 App 就能看到，
 * 不需要额外提醒。等待回答和审批只在 pending 时提醒一次。
 */
export function isInterruptingMobileEvent(type: unknown): boolean {
  return typeof type === "string" && (/^(task\.|run\.)/.test(type) || type === "approval.pending" || type === "ask.pending" || type === "project.batch_completed");
}

/** 与设置页的分类开关和免打扰约定一致；审批类仍须服从系统通知总开关。 */
export function shouldPresentMobileNotification(type: string, preferences: {
  systemNotificationsEnabled: boolean;
  taskNotificationsEnabled: boolean;
  lowPriorityNotificationsEnabled: boolean;
  quietHoursEnabled: boolean;
  quietHoursStart: string;
  quietHoursEnd: string;
}, now = new Date()): boolean {
  if (!preferences.systemNotificationsEnabled) return false;
  const priority = type === "ask.pending" ? "high" : priorityForType(type);
  if (priority === "high") return true;
  if (preferences.quietHoursEnabled && isWithinQuietHours(now, preferences.quietHoursStart, preferences.quietHoursEnd)) return false;
  return priority === "normal" ? preferences.taskNotificationsEnabled : preferences.lowPriorityNotificationsEnabled;
}

export interface MobileNotificationContent {
  title: string;
  body: string;
  /** 点通知后要跳去的项目 / 会话。都可能为空，此时靠 taskId 反查（见下）。 */
  projectId: string;
  conversationId: string;
  /**
   * 任务 id —— 点通知时定位项目的依据。
   *
   * 两个来源都要取，缺一不可：
   *   · **信封上的 `taskId`**：`task.*` 事件走 `recordTaskEventTx`，任务 id 落在 outbox 行的
   *     `task_id` 列上，由 Agent 转发成信封字段；这类事件的 payload 里没有项目/会话字段
   *     （`remoteEventPayloadWithConversation` 只给显式传了 conversationID 的那条重载补写，
   *     而 `recordTaskEventTx` 走的是不带会话的那条）。
   *   · **payload 里的 `taskId`**：运行结束时控制端主动塞进 payload 的那个
   *     （`app.go` 的 `payload["taskId"] = payloadTaskID`），因为前端要把错误卡链回任务详情。
   *     这类事件（`run.*`）的信封 taskId 反而是空的。
   * 只取其中一个，就会有一半的事件点通知后没反应。
   */
  taskId: string;
}

/**
 * 从 SSE 事件里取出通知文案与跳转目标。
 *
 * 项目批次完成事件优先使用服务端生成的 `payload.summary`；普通运行事件使用中文状态。
 * 批次中的单个成功运行返回 null，避免把中间状态误报成项目完成。
 */
export function mobileNotificationContent(event: { type?: unknown; taskId?: unknown; payload?: unknown }): MobileNotificationContent | null {
  if (!isInterruptingMobileEvent(event.type)) return null;
  const payload = event.payload && typeof event.payload === "object" ? event.payload as Record<string, unknown> : {};
  const summary = typeof payload.summary === "string" ? payload.summary : "";
  const status = typeof payload.status === "string" ? payload.status : "";
  const projectName = typeof payload.projectName === "string" ? payload.projectName.trim() : "";
  const type = typeof event.type === "string" ? event.type : "";
  // 批次中的单个运行结束不代表项目批次完成，等服务端发出的唯一项目事件。
  if (type === "run.completed" && typeof payload.batchId === "string" && payload.batchId !== "") return null;
  const statusLabel: Record<string, string> = {
    completed: "任务已完成",
    succeeded: "任务已完成",
    done: "任务已完成",
    awaiting_review: "任务等待验收",
    action_required: "任务需要处理",
    failed: "任务执行失败",
    stopped: "任务已停止",
    interrupted: "任务已中断",
  };
  const interaction = type === "ask.pending" ? "有问题等待回答" : type === "approval.pending" ? "有操作等待审批" : "";
  return {
    title: interaction || (type === "project.batch_completed" ? "项目任务完成" : "任务状态提醒"),
    body: interaction ? "请打开项目查看并处理" : summary || (type === "run.completed" && projectName
      ? `项目「${projectName}」的任务已完成`
      : status ? (statusLabel[status] || `任务状态：${status}`) : "任务状态已更新"),
    projectId: typeof payload.projectId === "string" ? payload.projectId : "",
    conversationId: typeof payload.conversationId === "string" ? payload.conversationId : "",
    // 信封优先，payload 兜底（两者的来源见 taskId 字段的说明）。
    taskId: typeof event.taskId === "string" && event.taskId
      ? event.taskId
      : typeof payload.taskId === "string" ? payload.taskId : "",
  };
}

export type MobileDigestEntry = {
  id: string;
  content: MobileNotificationContent;
  eventType?: string;
  createdAt: number;
};

type MobileResultClass = "completed" | "review" | "failed" | "stopped" | "other";

const MOBILE_RESULT_LABELS: Record<MobileResultClass, string> = {
  completed: "已完成",
  review: "等待验收",
  failed: "失败",
  stopped: "已停止",
  other: "有更新",
};

const MOBILE_RESULT_ORDER: MobileResultClass[] = ["completed", "review", "failed", "stopped", "other"];

function mobileResultClass(type: string | undefined): MobileResultClass {
  if (!type) return "other";
  if (type.includes("awaiting_review")) return "review";
  if (type.includes("failed") || type.includes("interrupted") || type.includes("action_required")) return "failed";
  if (type.includes("stopped")) return "stopped";
  if (type.includes("completed") || type.includes("succeeded") || type.includes("done") || type.includes("accepted")) return "completed";
  return "other";
}

/**
 * 批量的"补发"结果通知汇总成一条。
 *
 * 背景：手机端从持久断点重放断线/关 App 期间的事件时，逐条弹通知会把之前跑过的
 * 任务一条条重新弹一遍。补发属于"回顾"，一条汇总就够；实时后台通知仍逐条投递。
 *
 * 同一个任务会同时产生 `run.completed` 与 `task.run_succeeded` 两条结果事件，
 * 这里按 taskId 去重（后到的状态覆盖先到的），否则汇总数字会翻倍。只有一条结果时
 * 原样返回它的文案，不做任何改写。
 */
export function mobileNotificationDigest(items: readonly MobileDigestEntry[]): MobileNotificationContent {
  const ordered = [...items].sort((left, right) => left.createdAt - right.createdAt);
  const latest = ordered[ordered.length - 1];
  if (!latest) {
    return { title: "任务结果提醒", body: "任务状态已更新", projectId: "", conversationId: "", taskId: "" };
  }
  const classes = new Map<string, MobileResultClass>();
  // 编排批次会同时重放每个成员的 task.run_* 与服务端唯一的那条 project.batch_completed。
  // 成员结果已经能说明"完成了几个任务"，批次事件再算一条会让单任务批次也显示成
  // 「2 条任务结果」——正是这次改动要消除的重复，只是换了个粒度。
  const hasTaskResult = ordered.some((item) => item.content.taskId !== "");
  const counted: MobileDigestEntry[] = [];
  for (const item of ordered) {
    if (hasTaskResult && item.eventType === "project.batch_completed") continue;
    counted.push(item);
    classes.set(item.content.taskId || `event:${item.id}`, mobileResultClass(item.eventType));
  }
  if (classes.size <= 1) {
    // 批次事件通常最新。只剩一条结果时要返回被计入的那条，不能拿被跳过的批次文案
    // 覆盖掉唯一的任务结果（例如一个失败任务 + 一个无关批次的组合）。
    return (counted[counted.length - 1] ?? latest).content;
  }
  const counts = new Map<MobileResultClass, number>();
  for (const result of classes.values()) counts.set(result, (counts.get(result) || 0) + 1);
  const summary = MOBILE_RESULT_ORDER
    .filter((result) => counts.get(result))
    .map((result) => `${counts.get(result)} 个${MOBILE_RESULT_LABELS[result]}`)
    .join(" · ");
  return {
    title: `${classes.size} 条任务结果`,
    body: `${summary}，点按查看最近结果`,
    // 点汇总通知落到最近一条结果，避免只把用户丢回项目列表。
    projectId: latest.content.projectId,
    conversationId: latest.content.conversationId,
    taskId: latest.content.taskId,
  };
}

/** 处理时刻比事件发生时刻晚这么多，说明它是积压后重放而不是实时到达。 */
export const MOBILE_NOTIFICATION_BACKLOG_MS = 15_000;

/**
 * 事件是否属于"积压重放"。
 *
 * 不能只看前后台状态：进程解冻/断线重连时，SSE 读循环可能先于
 * `appStateChange` / `visibilitychange` 处理积压事件 —— 那一刻 `away` 仍为真、
 * 离场区间也还没闭合（`missedWhileAway` 为假），只靠 recovered 会把整批积压
 * 当成实时后台通知逐条弹出。用"事件已经放了多久"这条独立判据兜住这个时序。
 * 实时事件通常在毫秒级被处理；15 秒的余量足够吸收网络抖动与 JS 调度。
 */
export function isBackloggedMobileEvent(createdAt: number, now = Date.now()): boolean {
  return Number.isFinite(createdAt) && now - createdAt >= MOBILE_NOTIFICATION_BACKLOG_MS;
}

/**
 * 找出通知该跳到哪个项目。
 *
 * 优先信 `projectId`；它缺失时（`task.*` 事件都是这种情况）按 `taskId` 回快照里反查 ——
 * 旧版电脑端等待事件只带会话 ID，最后再按会话反查。
 */
export function pickNotificationProject<T extends { id: string; tasks: { id: string }[]; conversations?: { id: string }[] }>(
  projects: T[],
  target: { projectId: string; taskId: string; conversationId?: string },
): T | undefined {
  if (target.projectId) return projects.find((item) => item.id === target.projectId);
  if (target.taskId) return projects.find((item) => item.tasks.some((task) => task.id === target.taskId));
  if (target.conversationId) return projects.find((item) => item.conversations?.some((entry) => entry.id === target.conversationId));
  return undefined;
}

/**
 * 事件 id 是字符串，而插件的通知 id 必须是 32 位整数 —— 取稳定哈希。
 *
 * 必须是纯函数且无随机量：同一条事件每次要得到同一个 id，这样重复投递会**覆盖**同一条
 * 通知，而不是在通知栏里堆出一串。结果固定落在 `[0, 0x7fffffff]`（`x & 0x7fffffff` 拿到的是
 * 非负 int32，`Math.abs` 会在 -2147483648 上溢出到 int32 之外），0 让给 1 以保证非零。
 */
export function notificationIDFromEventID(eventId: string): number {
  let hash = 0;
  for (let i = 0; i < eventId.length; i++) hash = (hash * 31 + eventId.charCodeAt(i)) | 0;
  return (hash & 0x7fffffff) || 1;
}

/**
 * 现在该不该发"你看不见，所以提醒你"的通知。
 *
 * 浏览器只能看 `document.hidden`。原生包多一条更可靠的信号：Capacitor 的前后台事件
 * （`App.addListener("appStateChange")`）—— Android WebView 里 `visibilitychange` 是否
 * 可靠触发**没有验证记录**，若它不触发，只判 `document.hidden` 会让通知永远发不出去；
 * 反过来它若在 App 前台误判成 hidden，只判它就会在用户正看着时弹通知。两条取或，
 * 任一条说"用户不在看"就提醒。
 */
export function shouldNotifyWhileAway(env: {
  isNative: boolean;
  nativeInBackground: boolean;
  documentHidden: boolean;
}): boolean {
  return env.documentHidden || (env.isNative && env.nativeInBackground);
}

/**
 * Android 通知渠道。
 *
 * ⚠️ 两个必须一次做对的点：
 *  1. `channelId` 指向**不存在**的渠道时，通知**不会发出**（不是退回默认渠道）——
 *     所以必须在发通知之前把渠道建好。
 *  2. 渠道一旦创建，**配置不可改**：改重要性/震动/声音只能换一个新的 id。
 * 因此重要性定为 4（HIGH）：横幅弹出 + 声音 + 震动。任务完成这类提醒要的就是"打断一下"；
 * 定成 3（DEFAULT）只会静默躺在通知栏里，等于没提醒。
 *
 * 这里只放纯数据、不带插件类型，调用方建渠道时再转成插件的 `Channel`。
 */
export const MOBILE_NOTIFICATION_CHANNEL = {
  id: "milevia-tasks",
  name: "任务通知",
  description: "任务完成、失败与需要人工介入时提醒",
  importance: 4,
  vibration: true,
} as const;
