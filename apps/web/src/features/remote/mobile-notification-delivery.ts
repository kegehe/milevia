import { MOBILE_NOTIFICATION_CHANNEL, type MobileNotificationContent } from "../../lib/mobile-notify";
import type { DeviceStore } from "../../lib/mobile-devices";

export const MOBILE_NOTIFICATION_MAX_AGE_MS = 24 * 60 * 60 * 1000;
const MAX_PENDING = 100;
const MAX_DELIVERED = 1000;
const MAX_ATTEMPTS = 3;

export type NotificationDiagnostic = { at: number; status: "scheduled" | "failed"; message: string };
export type PendingMobileNotification = {
  id: string;
  eventType?: string;
  content: MobileNotificationContent;
  createdAt: number;
  attempts: number;
  retryAt: number;
  /**
   * 补发（断线/关 App/锁屏积压）的结果通知。
   *
   * 这类通知往往成批到达，逐条弹会在打开 App 时把之前跑过的任务重新弹一遍；
   * 汇总窗口结束后由 `sendDigest` 合成一条。实时后台通知不带这个标记，仍逐条投递。
   */
  digest?: boolean;
  olderResultsOmitted?: boolean;
};

type QueueState = {
  pending: PendingMobileNotification[];
  delivered: Array<{ id: string; at: number }>;
  diagnostic: NotificationDiagnostic | null;
};

/** 与 React 和原生插件隔离；持久化、并发去重与重试可直接做行为测试。 */
export class MobileNotificationDelivery {
  private state: QueueState = { pending: [], delivered: [], diagnostic: null };
  private running = false;
  private stopped = false;
  private timer: ReturnType<typeof setTimeout> | undefined;
  private readonly key: string;
  /** 当前补发批次的汇总窗口；只在内存里，重启后重新开始计时（旧记录立即可发）。 */
  private digestWindow: { start: number; last: number } | null = null;

  constructor(private readonly options: {
    scope: string;
    store: DeviceStore;
    send: (item: PendingMobileNotification) => Promise<void>;
    /** 补发批次合成一条；缺省时退回逐条 `send`（兼容旧调用与简单夹具）。 */
    sendDigest?: (items: PendingMobileNotification[]) => Promise<void>;
    enabled: () => boolean;
    shouldSend?: (item: PendingMobileNotification) => boolean;
    now?: () => number;
    onDiagnostic?: (diagnostic: NotificationDiagnostic) => void;
    /** 汇总窗口：最后一条结果后再等这么久，或从第一条起最多等这么久。 */
    digestQuietMs?: number;
    digestMaxWaitMs?: number;
    waitForReplayUntil?: () => number;
  }) {
    this.key = `milevia.notification-delivery.v1:${options.scope}`;
    try {
      const saved = JSON.parse(options.store.getItem(this.key) || "null") as QueueState | null;
      if (saved && Array.isArray(saved.pending) && Array.isArray(saved.delivered)) {
        this.state.pending = saved.pending.filter((item) => typeof item?.id === "string" && (item.eventType === undefined || typeof item.eventType === "string") && item.content &&
          (item.digest === undefined || typeof item.digest === "boolean") &&
          ["title", "body", "projectId", "conversationId", "taskId"].every((key) => typeof item.content[key as keyof MobileNotificationContent] === "string") &&
          Number.isFinite(item.createdAt) && Number.isInteger(item.attempts) && item.attempts >= 0 && Number.isFinite(item.retryAt))
          .map((item) => isRecoverableMobileNotification(item.eventType) ? { ...item, digest: true } : item);
        this.state.delivered = saved.delivered.filter((item) => typeof item?.id === "string" && Number.isFinite(item.at));
        if (saved.diagnostic && Number.isFinite(saved.diagnostic.at) &&
          ["scheduled", "failed"].includes(saved.diagnostic.status) && typeof saved.diagnostic.message === "string") this.state.diagnostic = saved.diagnostic;
      }
    } catch { /* 损坏的本地记录不阻断新事件。 */ }
    this.prune();
  }

  private now() { return this.options.now?.() ?? Date.now(); }

  private prune() {
    const oldest = this.now() - MOBILE_NOTIFICATION_MAX_AGE_MS;
    const recent = this.state.pending.filter((item) => item.createdAt >= oldest);
    const individual = recent.filter((item) => !item.digest).slice(-MAX_PENDING);
    const results = recent.filter((item) => item.digest);
    const digest = results.slice(-MAX_PENDING);
    // 积压结果与单条提醒分别限量，避免结果太多挤掉待审批通知。
    if (results.length > MAX_PENDING) digest[0] = { ...digest[0], olderResultsOmitted: true };
    this.state.pending = [...individual, ...digest];
    this.state.delivered = this.state.delivered.filter((item) => item.at >= oldest).slice(-MAX_DELIVERED);
  }

  private persist() {
    this.prune();
    // 不吞存储错误：持久化失败时不能让上游误以为已经安全接收并推进断点。
    this.options.store.setItem(this.key, JSON.stringify(this.state));
  }

  get diagnostic() { return this.state.diagnostic; }
  get pendingCount() { this.prune(); return this.state.pending.length; }

  enqueue(id: string, content: MobileNotificationContent, createdAt = this.now(), eventType?: string, options: { digest?: boolean } = {}): void {
    this.prune();
    if (!id || createdAt < this.now() - MOBILE_NOTIFICATION_MAX_AGE_MS ||
      this.state.delivered.some((item) => item.id === id) || this.state.pending.some((item) => item.id === id)) return;
    const previous = this.state;
    const digest = options.digest === true;
    this.state = { ...previous, pending: [...previous.pending, { id, content, createdAt, attempts: 0, retryAt: 0, ...(eventType ? { eventType } : {}), ...(digest ? { digest: true } : {}) }] };
    try { this.persist(); } catch (error) {
      // persist 内会裁剪满队列；保存失败时必须连同被裁剪的旧记录一起恢复。
      this.state = previous;
      throw error;
    }
    if (digest) {
      // 滚动窗口：最后一条结果之后静默一小段再汇总；一直有事件涌入时到上限就发。
      // 旧窗口已经到点（典型是上一批正在发送时新事件才到）必须重新开窗：
      // 沿用旧窗口会得到一个过去的截止时间，finally 就不会再排定时器，这条会永久滞留。
      const now = this.now();
      const expired = this.digestWindow !== null && now >= this.digestDeadline(this.digestWindow);
      this.digestWindow = this.digestWindow !== null && !expired
        ? { start: this.digestWindow.start, last: now }
        : { start: now, last: now };
    }
  }

  /** 前台已处理的事件也要去重；不能清除之前投递失败的待发送项。 */
  rememberHandled(id: string): void {
    this.prune();
    if (!id || this.state.pending.some((item) => item.id === id) || this.state.delivered.some((item) => item.id === id)) return;
    const previous = this.state;
    this.state = { ...previous, delivered: [...previous.delivered, { id, at: this.now() }] };
    try { this.persist(); } catch (error) { this.state = previous; throw error; }
  }

  /** 启动、回前台或权限恢复时重新尝试；自动重试每轮最多三次。 */
  resume(): Promise<void> {
    for (const item of this.state.pending) { item.attempts = 0; item.retryAt = 0; }
    return this.flush();
  }

  private settle(item: PendingMobileNotification, diagnostic = this.state.diagnostic): void {
    this.settleMany([item], diagnostic);
  }

  private settleMany(items: PendingMobileNotification[], diagnostic = this.state.diagnostic): void {
    if (items.length === 0) return;
    const settled = new Set(items.map((item) => item.id));
    const next: QueueState = {
      pending: this.state.pending.filter((entry) => !settled.has(entry.id)),
      delivered: [...this.state.delivered, ...items.map((item) => ({ id: item.id, at: this.now() }))].slice(-MAX_DELIVERED),
      diagnostic,
    };
    this.state = next;
    // 系统已接受的通知即使遇到本地写入失败，本次运行也不再调用原生投递。
    this.options.store.setItem(this.key, JSON.stringify(next));
  }

  /** 还有重试次数的补发项；次数耗尽的项留在队列里但不再驱动定时器。 */
  private get sendableDigest(): PendingMobileNotification[] {
    return this.state.pending.filter((item) => item.digest && item.attempts < MAX_ATTEMPTS);
  }

  private digestDeadline(window: { start: number; last: number }): number {
    const quiet = this.options.digestQuietMs ?? 1200;
    const maxWait = this.options.digestMaxWaitMs ?? 5000;
    return Math.min(window.start + maxWait, window.last + quiet);
  }

  private digestReadyAt(): number | null {
    if (this.sendableDigest.length === 0) return null;
    const deadline = Math.max(this.digestWindow ? this.digestDeadline(this.digestWindow) : 0, this.options.waitForReplayUntil?.() ?? 0);
    return deadline || null;
  }

  /** 补发结果合成一条投递；实时通知不走这里。 */
  private async flushDigest(): Promise<void> {
    // 发送是异步的：发送期间可能新到补发项、retryAt 可能被 resume() 清零、
    // 或者窗口在慢发送期间过期。每轮结束后回到顶部重新判定，否则这些项会
    // 因为 finally 算不出未来唤醒时间而滞留在队列里。
    for (;;) {
      const now = this.now();
      // 所有补发项都已耗尽重试次数：保留记录但关闭汇总窗口，不能让定时器空转。
      if (this.sendableDigest.length === 0) {
        this.digestWindow = null;
        return;
      }
      const due = this.sendableDigest.filter((item) => item.retryAt <= now);
      if (due.length === 0) return;
      const readyAt = this.digestReadyAt();
      if (readyAt !== null && now < readyAt) return;
      const allowed: PendingMobileNotification[] = [];
      const skipped: PendingMobileNotification[] = [];
      for (const item of due) {
        if (this.stopped || !this.options.enabled()) break;
        if (this.options.shouldSend && !this.options.shouldSend(item)) skipped.push(item);
        else allowed.push(item);
      }
      // 用户关闭分类或进入免打扰后，补发项也静默处理，不误报发送成功。
      if (skipped.length) this.settleMany(skipped);
      if (allowed.length === 0) {
        if (this.stopped || !this.options.enabled()) return;
        continue;
      }
      // 收集期间开关被关掉时保持待发送，不能借已收集的 allowed 继续投递。
      if (this.stopped || !this.options.enabled()) return;
      try {
        if (this.options.sendDigest) await this.options.sendDigest(allowed);
        else for (const item of allowed) await this.options.send(item);
        if (this.stopped) return;
        this.settleMany(allowed, { at: this.now(), status: "scheduled", message: "通知已交给系统，请在通知栏确认显示。" });
      } catch (error) {
        if (this.stopped) return;
        const message = error instanceof Error ? error.message.slice(0, 250) : "系统通知发送失败";
        for (const item of allowed) {
          item.attempts++;
          item.retryAt = this.now() + (item.attempts === 1 ? 1000 : 5000);
        }
        this.state.diagnostic = { at: this.now(), status: "failed", message };
        this.persist();
        this.options.onDiagnostic?.(this.state.diagnostic!);
        // 这次失败不该连累发送期间新到、窗口已过期的项；回到顶部重新判定。
        continue;
      }
      this.options.onDiagnostic?.(this.state.diagnostic!);
    }
  }

  async flush(): Promise<void> {
    if (this.stopped || this.running) return;
    if (this.timer !== undefined) clearTimeout(this.timer);
    this.timer = undefined;
    this.running = true;
    try {
      this.prune();
      for (const item of [...this.state.pending]) {
        if (this.stopped || !this.options.enabled()) break;
        // 补发项统一在汇总窗口结束后投递，不能被逐条发送绕过。
        if (item.digest) continue;
        if (item.attempts >= MAX_ATTEMPTS || item.retryAt > this.now()) continue;
        try {
          if (this.options.shouldSend && !this.options.shouldSend(item)) {
            // 用户关闭分类或进入免打扰后，已排队的普通通知也应静默处理，不误报发送成功。
            this.settle(item);
            continue;
          }
          await this.options.send(item);
          if (this.stopped) return;
          this.settle(item, { at: this.now(), status: "scheduled", message: "通知已交给系统，请在通知栏确认显示。" });
        } catch (error) {
          if (this.stopped) return;
          item.attempts++;
          item.retryAt = this.now() + (item.attempts === 1 ? 1000 : 5000);
          this.state.diagnostic = { at: this.now(), status: "failed", message: error instanceof Error ? error.message.slice(0, 250) : "系统通知发送失败" };
          this.persist();
        }
        this.options.onDiagnostic?.(this.state.diagnostic!);
      }
      if (!this.stopped && this.options.enabled()) await this.flushDigest();
    } finally {
      this.running = false;
      // 不能在这里 `return`：finally 里的 return 会吞掉 try 中未预期的异常。
      if (!this.stopped && this.options.enabled()) {
        const now = this.now();
        // 下一条要等的时间：普通项看 retryAt，补发项看汇总窗口与各自的 retryAt。
        const retries = this.state.pending.filter((item) => !item.digest && item.attempts < MAX_ATTEMPTS);
        const waitTimes = retries.map((item) => item.retryAt);
        const digestReadyAt = this.digestReadyAt();
        // 窗口已经到点时不再加（否则会得到一个过去的时间，导致 100ms 空转）；
        // 重试中的补发项由各自的 retryAt 唤醒。
        if (digestReadyAt !== null && digestReadyAt > now) waitTimes.push(digestReadyAt);
        waitTimes.push(...this.sendableDigest.filter((item) => item.retryAt > now).map((item) => item.retryAt));
        if (waitTimes.length) {
          this.timer = setTimeout(() => { void this.flush().catch((error) => console.warn("[mobile-notifications]", error)); },
            Math.max(100, Math.min(...waitTimes) - now));
        }
      }
    }
  }

  stop() {
    this.stopped = true;
    if (this.timer !== undefined) clearTimeout(this.timer);
  }
}

/** 恢复时只补结果通知，不重放过时的“正在运行 / 等待审批”等中间状态。 */
export function isRecoverableMobileNotification(type: unknown): boolean {
  return typeof type === "string" && (type === "project.batch_completed" ||
    /^(run\.(completed|failed|stopped|interrupted)|task\.(done|awaiting_review|run_succeeded|run_failed|run_stopped|run_interrupted))$/.test(type));
}

type NativeNotificationAPI = {
  checkPermissions: () => Promise<{ display: string }>;
  areEnabled: () => Promise<{ value: boolean }>;
  createChannel: (channel: typeof MOBILE_NOTIFICATION_CHANNEL) => Promise<void>;
  listChannels: () => Promise<{ channels: Array<{ id: string; importance?: number }> }>;
  schedule: (options: { notifications: Array<{
    id: number; title: string; body: string; channelId: string; autoCancel: boolean; isExactNotification: boolean;
    extra: MobileNotificationContent & { instanceId: string };
  }> }) => Promise<unknown>;
};

export async function sendNativeMobileNotification(api: NativeNotificationAPI, id: number, content: MobileNotificationContent, instanceId: string, isCurrent = () => true): Promise<void> {
  if ((await api.checkPermissions()).display !== "granted" || !(await api.areEnabled()).value) {
    throw new Error("系统尚未允许 Milevia 发送通知，请在系统通知设置中开启。");
  }
  // 创建失败必须上报并重试，不能忽略后继续向不存在的渠道投递。
  try {
    await api.createChannel({ ...MOBILE_NOTIFICATION_CHANNEL });
    const channel = (await api.listChannels()).channels.find((item) => item.id === MOBILE_NOTIFICATION_CHANNEL.id);
    if (!channel || channel.importance === 0) throw new Error("“任务通知”类别未开启，请在系统通知设置中允许。");
  } catch (error) {
    // Android 7（项目 minSdk 24）没有渠道 API，插件明确返回 UNAVAILABLE。
    // 仅跳过这个能力缺失；权限、创建失败、渠道关闭等真实错误仍向上抛。
    if (!error || typeof error !== "object" || !("code" in error) || error.code !== "UNAVAILABLE") throw error;
  }
  if (!isCurrent()) throw new Error("通知所属设备已切换，暂停发送。");
  await api.schedule({ notifications: [{
    id, title: content.title, body: content.body, channelId: MOBILE_NOTIFICATION_CHANNEL.id,
    extra: { ...content, instanceId }, autoCancel: true, isExactNotification: false,
  }] });
}
