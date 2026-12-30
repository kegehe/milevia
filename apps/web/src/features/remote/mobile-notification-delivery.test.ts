import assert from "node:assert/strict";
import test from "node:test";
import { MobileNotificationDelivery, MOBILE_NOTIFICATION_MAX_AGE_MS, isRecoverableMobileNotification, sendNativeMobileNotification } from "./mobile-notification-delivery";
import { advanceMobileStreamCursor, initializeMobileStreamCursor, mobileStreamScope, readMobileNotificationBaseline, readMobileStreamCursor, saveMobileStreamCursor } from "./mobile-stream-state";
import { MOBILE_NOTIFICATION_CHANNEL, shouldPresentMobileNotification } from "../../lib/mobile-notify";

const content = { title: "任务已完成", body: "测试任务", projectId: "p1", conversationId: "c1", taskId: "t1" };
function memoryStore() {
  const values = new Map<string, string>();
  return { values, getItem: (key: string) => values.get(key) ?? null, setItem: (key: string, value: string) => { values.set(key, value); }, removeItem: (key: string) => { values.delete(key); } };
}

test("同一事件并发投递只发送一次，成功记录重启后仍去重", async (t) => {
  const store = memoryStore();
  let sends = 0;
  let complete!: () => void;
  const delivery = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true, send: async () => {
    sends++;
    await new Promise<void>((resolve) => { complete = resolve; });
  } });
  t.after(() => delivery.stop());
  delivery.enqueue("e1", content);
  const first = delivery.flush();
  delivery.enqueue("e1", content);
  await delivery.flush();
  assert.equal(sends, 1);
  complete();
  await first;
  assert.equal(delivery.pendingCount, 0);
  assert.equal(delivery.diagnostic?.status, "scheduled");
  const restored = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true, send: async () => { sends++; } });
  t.after(() => restored.stop());
  restored.enqueue("e1", content);
  await restored.flush();
  assert.equal(sends, 1);
});

test("失败保留待投递记录，重启后能补发，成功后不再重发", async (t) => {
  const store = memoryStore();
  const failing = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true, send: async () => { throw new Error("渠道创建失败"); } });
  t.after(() => failing.stop());
  failing.enqueue("e1", content);
  await failing.flush();
  assert.equal(failing.pendingCount, 1);
  assert.equal(failing.diagnostic?.message, "渠道创建失败");
  failing.stop();
  let sends = 0;
  const restored = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true, send: async () => { sends++; } });
  t.after(() => restored.stop());
  await restored.resume();
  assert.equal(sends, 1);
  assert.equal(restored.pendingCount, 0);
  restored.enqueue("e1", content);
  await restored.flush();
  assert.equal(sends, 1);
});

test("自动重试有上限，恢复权限或回前台后可以重新尝试", async (t) => {
  let clock = 100_000;
  let sends = 0;
  let failing = true;
  const delivery = new MobileNotificationDelivery({ scope: "a", store: memoryStore(), enabled: () => true, now: () => clock, send: async () => {
    sends++;
    if (failing) throw new Error("通知被禁用");
  } });
  t.after(() => delivery.stop());
  delivery.enqueue("e1", content);
  for (let i = 0; i < 5; i++) { await delivery.flush(); clock += 10_000; }
  assert.equal(sends, 3);
  assert.equal(delivery.pendingCount, 1);
  failing = false;
  await delivery.resume();
  assert.equal(sends, 4);
  assert.equal(delivery.pendingCount, 0);
});

test("开关关闭或设备失效时暂停发送，不丢待发送记录", async (t) => {
  let enabled = false;
  let sends = 0;
  const delivery = new MobileNotificationDelivery({ scope: "a", store: memoryStore(), enabled: () => enabled, send: async () => { sends++; } });
  t.after(() => delivery.stop());
  delivery.enqueue("e1", content);
  await delivery.flush();
  assert.equal(sends, 0);
  enabled = true;
  await delivery.resume();
  assert.equal(sends, 1);
});

test("设备独立存储，过期通知不补发，待投递集合最多保留100条", async (t) => {
  const store = memoryStore();
  const clock = MOBILE_NOTIFICATION_MAX_AGE_MS + 1000;
  const first = new MobileNotificationDelivery({ scope: "first", store, enabled: () => false, now: () => clock, send: async () => {} });
  const other = new MobileNotificationDelivery({ scope: "other", store, enabled: () => false, now: () => clock, send: async () => {} });
  t.after(() => { first.stop(); other.stop(); });
  first.enqueue("expired", content, 0);
  assert.equal(first.pendingCount, 0);
  for (let i = 0; i < 150; i++) first.enqueue(`e${i}`, content);
  assert.equal(first.pendingCount, 100);
  assert.equal(other.pendingCount, 0);
});

test("存储失败会向上游报错，恢复存储后同一事件能重新安全入队", () => {
  const store = memoryStore();
  let failing = true;
  const save = store.setItem;
  store.setItem = (key, value) => { if (failing) throw new Error("quota"); save(key, value); };
  const delivery = new MobileNotificationDelivery({ scope: "a", store, enabled: () => false, send: async () => {} });
  assert.throws(() => delivery.enqueue("e1", content), /quota/);
  assert.equal(delivery.pendingCount, 0);
  failing = false;
  delivery.enqueue("e1", content);
  const restored = new MobileNotificationDelivery({ scope: "a", store, enabled: () => false, send: async () => {} });
  assert.equal(restored.pendingCount, 1);
});

test("恢复结果通知，不补发过时的运行中或审批状态", () => {
  for (const type of ["project.batch_completed", "run.completed", "run.failed", "task.run_succeeded"]) assert.equal(isRecoverableMobileNotification(type), true);
  for (const type of ["task.created", "run.started", "approval.pending", "assistant.delta", undefined]) assert.equal(isRecoverableMobileNotification(type), false);
});

function nativeAPI() {
  const payloads: unknown[] = [];
  return {
    payloads,
    checkPermissions: async () => ({ display: "granted" }), areEnabled: async () => ({ value: true }),
    createChannel: async () => {}, listChannels: async () => ({ channels: [{ ...MOBILE_NOTIFICATION_CHANNEL, importance: 4 }] }),
    schedule: async (options: unknown) => { payloads.push(options); },
  };
}

test("原生投递等待渠道创建，携带实例目标并明确禁用精确闹钟", async () => {
  const api = nativeAPI();
  let created = false;
  api.createChannel = async () => { created = true; };
  api.schedule = async (options) => { assert.equal(created, true); api.payloads.push(options); };
  await sendNativeMobileNotification(api, 123, content, "pc1");
  assert.deepEqual(api.payloads, [{ notifications: [{ id: 123, title: content.title, body: content.body, channelId: MOBILE_NOTIFICATION_CHANNEL.id,
    extra: { ...content, instanceId: "pc1" }, autoCancel: true, isExactNotification: false }] }]);
});

test("系统总开关、渠道关闭或渠道创建失败均报错，不调用schedule", async () => {
  const disabled = nativeAPI();
  disabled.areEnabled = async () => ({ value: false });
  await assert.rejects(sendNativeMobileNotification(disabled, 1, content, "pc1"), /系统尚未允许/);
  assert.equal(disabled.payloads.length, 0);
  const channelOff = nativeAPI();
  channelOff.listChannels = async () => ({ channels: [{ ...MOBILE_NOTIFICATION_CHANNEL, importance: 0 }] });
  await assert.rejects(sendNativeMobileNotification(channelOff, 1, content, "pc1"), /类别未开启/);
  assert.equal(channelOff.payloads.length, 0);
  const failure = nativeAPI();
  failure.createChannel = async () => { throw new Error("native failure"); };
  await assert.rejects(sendNativeMobileNotification(failure, 1, content, "pc1"), /native failure/);
  assert.equal(failure.payloads.length, 0);
});

test("权限检查期间切换设备或卸载服务，不向旧设备发送", async () => {
  const api = nativeAPI();
  await assert.rejects(sendNativeMobileNotification(api, 1, content, "pc1", () => false), /设备已切换/);
  assert.equal(api.payloads.length, 0);
});

test("Android 7 不支持通知渠道 API 时仍能发送即时通知", async () => {
  const api = nativeAPI();
  api.createChannel = async () => { throw Object.assign(new Error("not available"), { code: "UNAVAILABLE" }); };
  await sendNativeMobileNotification(api, 1, content, "pc1");
  assert.equal(api.payloads.length, 1);
});

test("队列满时新记录存储失败，原有100条记录都应保留", () => {
  const store = memoryStore();
  const delivery = new MobileNotificationDelivery({ scope: "a", store, enabled: () => false, send: async () => {} });
  for (let i = 0; i < 100; i++) delivery.enqueue(`e${i}`, content);
  const save = store.setItem;
  store.setItem = () => { throw new Error("quota"); };
  assert.throws(() => delivery.enqueue("overflow", content), /quota/);
  assert.equal(delivery.pendingCount, 100);
  store.setItem = save;
});

test("前台已处理的事件重启后也不再投递，待发送事件不会被前台回扫删除", async (t) => {
  const store = memoryStore();
  let sends = 0;
  const first = new MobileNotificationDelivery({ scope: "a", store, enabled: () => false, send: async () => {} });
  t.after(() => first.stop());
  first.rememberHandled("viewed");
  first.enqueue("pending", content);
  first.rememberHandled("pending");
  assert.equal(first.pendingCount, 1);
  assert.equal(first.diagnostic, null);
  const restored = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true, send: async (item) => {
    assert.equal(item.id, "pending");
    sends++;
  } });
  t.after(() => restored.stop());
  restored.enqueue("viewed", content);
  await restored.resume();
  assert.equal(sends, 1);
});

test("前台去重记录持久化失败时回滚，事件仍可重新处理", async (t) => {
  const store = memoryStore();
  let sends = 0;
  const delivery = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true, send: async () => { sends++; } });
  t.after(() => delivery.stop());
  const save = store.setItem;
  store.setItem = () => { throw new Error("quota"); };
  assert.throws(() => delivery.rememberHandled("viewed"), /quota/);
  store.setItem = save;
  delivery.enqueue("viewed", content);
  await delivery.flush();
  assert.equal(sends, 1);
});

test("补发结果合批发送，实时通知仍逐条", async (t) => {
  let clock = 100_000;
  const singles: string[] = [];
  const digests: string[][] = [];
  const delivery = new MobileNotificationDelivery({ scope: "a", store: memoryStore(), enabled: () => true, now: () => clock,
    send: async (item) => { singles.push(item.id); },
    sendDigest: async (items) => { digests.push(items.map((item) => item.id)); },
    digestQuietMs: 1000, digestMaxWaitMs: 5000 });
  t.after(() => delivery.stop());
  delivery.enqueue("live", content);
  await delivery.flush();
  assert.deepEqual(singles, ["live"]);
  delivery.enqueue("r1", content, clock, "run.completed", { digest: true });
  await delivery.flush();
  assert.equal(digests.length, 0, "汇总窗口内先不发");
  delivery.enqueue("r2", content, clock, "task.run_succeeded", { digest: true });
  await delivery.flush();
  assert.equal(digests.length, 0);
  clock += 1001;
  await delivery.flush();
  assert.deepEqual(digests, [["r1", "r2"]]);
  assert.equal(delivery.pendingCount, 0);
});

test("补发持续涌入时，最迟窗口到点仍然发送", async (t) => {
  let clock = 100_000;
  const digests: string[][] = [];
  const delivery = new MobileNotificationDelivery({ scope: "a", store: memoryStore(), enabled: () => true, now: () => clock,
    send: async () => {}, sendDigest: async (items) => { digests.push(items.map((item) => item.id)); },
    digestQuietMs: 1000, digestMaxWaitMs: 3000 });
  t.after(() => delivery.stop());
  for (let i = 0; i < 4; i++) {
    delivery.enqueue(`r${i}`, content, clock, "run.completed", { digest: true });
    await delivery.flush();
    clock += 900;
  }
  // 首条在 100000 入队；只按"最后一条后静默"会拖到 103700，最迟窗口把它压在 103000。
  assert.equal(digests.length, 0);
  clock = 103001;
  await delivery.flush();
  assert.deepEqual(digests, [["r0", "r1", "r2", "r3"]]);
});

test("冷启动补发跨越多个汇总窗口时，等追上云端序号后只投递一次", async (t) => {
  let clock = 100_000;
  let replayUntil = clock + 30_000;
  const digests: string[][] = [];
  const store = memoryStore();
  const previous = new MobileNotificationDelivery({ scope: "a", store, enabled: () => false, now: () => clock, send: async () => {} });
  previous.enqueue("saved", content, clock, "run.completed");
  previous.stop();
  const delivery = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true, now: () => clock,
    waitForReplayUntil: () => replayUntil, send: async () => assert.fail("不应逐条补发"),
    sendDigest: async (items) => { digests.push(items.map((item) => item.id)); } });
  t.after(() => delivery.stop());
  await delivery.resume();
  for (const id of ["first", "last"]) {
    clock += 6000;
    delivery.enqueue(id, content, clock, "run.completed", { digest: true });
    await delivery.flush();
    assert.deepEqual(digests, []);
  }
  replayUntil = 0;
  clock += 1300;
  await delivery.flush();
  assert.deepEqual(digests, [["saved", "first", "last"]]);
});

test("过多补发结果不会挤掉待审批通知，重启仍能标记截断的汇总", async (t) => {
  const store = memoryStore();
  const previous = new MobileNotificationDelivery({ scope: "a", store, enabled: () => false, send: async () => {} });
  previous.enqueue("approval", content, Date.now(), "approval.pending");
  for (let i = 0; i < 120; i++) previous.enqueue(`result-${i}`, content, Date.now(), "run.completed", { digest: true });
  previous.stop();
  const singles: string[] = [];
  const digests: string[][] = [];
  const delivery = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true,
    send: async (item) => { singles.push(item.id); }, sendDigest: async (items) => {
      digests.push(items.map((item) => item.id));
      assert.ok(items.some((item) => item.olderResultsOmitted));
    } });
  t.after(() => delivery.stop());
  await delivery.resume();
  assert.deepEqual(singles, ["approval"]);
  assert.equal(digests.length, 1);
  assert.equal(digests[0].length, 100);
  assert.equal(digests[0][0], "result-20");
});

test("系统接收通知后发生存储故障，本次运行也不会再弹一次", async (t) => {
  const store = memoryStore();
  const save = store.setItem;
  let sends = 0;
  const delivery = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true, send: async () => {
    sends++;
    store.setItem = () => { throw new Error("quota"); };
  } });
  t.after(() => delivery.stop());
  delivery.enqueue("sent", content);
  await assert.rejects(delivery.flush(), /quota/);
  store.setItem = save;
  delivery.enqueue("sent", content);
  await delivery.flush();
  assert.equal(sends, 1);
});

test("补发汇总失败保留整批，重试成功后不再补发", async (t) => {
  let attempts = 0;
  let failing = true;
  const delivery = new MobileNotificationDelivery({ scope: "a", store: memoryStore(), enabled: () => true,
    send: async () => {}, sendDigest: async () => { attempts++; if (failing) throw new Error("系统通知发送失败"); },
    digestQuietMs: 0, digestMaxWaitMs: 0 });
  t.after(() => delivery.stop());
  delivery.enqueue("r1", content, Date.now(), "run.completed", { digest: true });
  delivery.enqueue("r2", content, Date.now(), "run.failed", { digest: true });
  await delivery.flush();
  assert.equal(attempts, 1);
  assert.equal(delivery.pendingCount, 2, "整批失败要整批保留");
  assert.equal(delivery.diagnostic?.status, "failed");
  failing = false;
  await delivery.resume();
  assert.equal(attempts, 2);
  assert.equal(delivery.pendingCount, 0);
});

test("汇总发送期间新到的补发项会重新开窗，不会滞留在队列里", async (t) => {
  const digests: string[][] = [];
  let release!: () => void;
  let started!: () => void;
  const sendStarted = new Promise<void>((resolve) => { started = resolve; });
  const delivery = new MobileNotificationDelivery({
    scope: "a", store: memoryStore(), enabled: () => true,
    send: async () => {},
    sendDigest: async (items) => {
      digests.push(items.map((item) => item.id));
      if (digests.length === 1) { started(); await new Promise<void>((resolve) => { release = resolve; }); }
    },
    // 最迟窗口比静默窗口短：开始发送时旧窗口一定已经到点。
    digestQuietMs: 300, digestMaxWaitMs: 150,
  });
  t.after(() => delivery.stop());
  delivery.enqueue("a", content, Date.now(), "run.completed", { digest: true });
  await delivery.flush();
  await sendStarted;
  await new Promise((resolve) => setTimeout(resolve, 30));
  // 第一批还在发送挂起时新到一条。沿用旧窗口会得到一个过去的截止时间，
  // finally 既没有未来窗口、也没有 retryAt 可等，就再也不会排定时器。
  delivery.enqueue("b", content, Date.now(), "run.completed", { digest: true });
  await delivery.flush();
  assert.deepEqual(digests, [["a"]]);
  release();
  const deadline = Date.now() + 3000;
  while (digests.length < 2 && Date.now() < deadline) await new Promise((resolve) => setTimeout(resolve, 10));
  assert.deepEqual(digests, [["a"], ["b"]], "等待发送期间到达的结果必须自动补发");
  assert.equal(delivery.pendingCount, 0);
});

test("发送耗时超过汇总窗口时，新到项在发送结束后立即补发", async (t) => {
  const digests: string[][] = [];
  let release!: () => void;
  let started!: () => void;
  const sendStarted = new Promise<void>((resolve) => { started = resolve; });
  const delivery = new MobileNotificationDelivery({
    scope: "a", store: memoryStore(), enabled: () => true,
    send: async () => {},
    sendDigest: async (items) => {
      digests.push(items.map((item) => item.id));
      if (digests.length === 1) { started(); await new Promise<void>((resolve) => { release = resolve; }); }
    },
    digestQuietMs: 40, digestMaxWaitMs: 80,
  });
  t.after(() => delivery.stop());
  delivery.enqueue("a", content, Date.now(), "run.completed", { digest: true });
  await delivery.flush();
  await sendStarted;
  delivery.enqueue("b", content, Date.now(), "run.completed", { digest: true });
  await delivery.flush();
  // 发送返回前，b 的汇总窗口也已经过期；finally 算不出未来唤醒时间。
  await new Promise((resolve) => setTimeout(resolve, 140));
  release();
  const deadline = Date.now() + 3000;
  while (digests.length < 2 && Date.now() < deadline) await new Promise((resolve) => setTimeout(resolve, 10));
  assert.deepEqual(digests, [["a"], ["b"]], "慢发送结束后必须重新检查到期项");
  assert.equal(delivery.pendingCount, 0);
});

test("补发标记随队列持久化，重启后合并发送；没有标记的旧记录仍逐条", async (t) => {
  const store = memoryStore();
  const first = new MobileNotificationDelivery({ scope: "a", store, enabled: () => false, send: async () => {}, sendDigest: async () => {} });
  first.enqueue("r1", content, Date.now(), "run.completed", { digest: true });
  first.enqueue("r2", content, Date.now(), "run.failed", { digest: true });
  first.stop();
  const digests: string[][] = [];
  const restored = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true,
    send: async () => {}, sendDigest: async (items) => { digests.push(items.map((item) => item.id)); } });
  t.after(() => restored.stop());
  await restored.resume();
  assert.deepEqual(digests, [["r1", "r2"]], "重启后多条补发仍要合成一条");

  const legacyStore = memoryStore();
  legacyStore.setItem("milevia.notification-delivery.v1:a", JSON.stringify({
    pending: [{ id: "legacy", content, createdAt: Date.now(), attempts: 0, retryAt: 0 }], delivered: [], diagnostic: null,
  }));
  const singles: string[] = [];
  const legacy = new MobileNotificationDelivery({ scope: "a", store: legacyStore, enabled: () => true,
    send: async (item) => { singles.push(item.id); }, sendDigest: async (items) => { digests.push(items.map((item) => item.id)); } });
  t.after(() => legacy.stop());
  await legacy.resume();
  assert.deepEqual(singles, ["legacy"]);
  assert.equal(digests.length, 1, "旧记录不应被当成补发批次");
});

test("通知分类开关和跨午夜免打扰生效，高优先级仍服从总开关", () => {
  const preferences = { systemNotificationsEnabled: true, taskNotificationsEnabled: true, lowPriorityNotificationsEnabled: false,
    quietHoursEnabled: false, quietHoursStart: "22:00", quietHoursEnd: "08:00" };
  const night = new Date(2026, 9, 27, 23, 0);
  const day = new Date(2026, 9, 27, 12, 0);
  assert.equal(shouldPresentMobileNotification("run.completed", preferences, night), true);
  assert.equal(shouldPresentMobileNotification("run.started", preferences, night), false);
  assert.equal(shouldPresentMobileNotification("run.completed", { ...preferences, taskNotificationsEnabled: false }, day), false);
  assert.equal(shouldPresentMobileNotification("run.failed", { ...preferences, quietHoursEnabled: true }, night), false);
  assert.equal(shouldPresentMobileNotification("run.failed", { ...preferences, quietHoursEnabled: true }, day), true);
  assert.equal(shouldPresentMobileNotification("approval.pending", { ...preferences, quietHoursEnabled: true, taskNotificationsEnabled: false }, night), true);
  assert.equal(shouldPresentMobileNotification("approval.pending", { ...preferences, systemNotificationsEnabled: false }, night), false);
});

test("排队重试前重新检查偏好，静默处理不会误记为已发送或在重启后补发", async (t) => {
  const store = memoryStore();
  let allowed = true;
  let sends = 0;
  const delivery = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true, shouldSend: () => allowed, send: async () => {
    sends++;
    throw new Error("原生发送失败");
  } });
  t.after(() => delivery.stop());
  delivery.enqueue("e1", content, Date.now(), "run.completed");
  await delivery.flush();
  assert.equal(sends, 1);
  allowed = false;
  await delivery.resume();
  assert.equal(delivery.pendingCount, 0);
  assert.equal(sends, 1);
  assert.equal(delivery.diagnostic?.status, "failed", "静默处理不能写发送成功诊断");
  const restored = new MobileNotificationDelivery({ scope: "a", store, enabled: () => true, send: async () => { sends++; } });
  t.after(() => restored.stop());
  restored.enqueue("e1", content);
  await restored.resume();
  assert.equal(sends, 1);
});

test("服务端先追赶再回扫时，内存断点也不能回退", () => {
  assert.equal(advanceMobileStreamCursor("105", "104"), "105");
  assert.equal(advanceMobileStreamCursor("105", "106"), "106");
  assert.equal(advanceMobileStreamCursor("", "0"), "0");
  for (const value of ["", "-1", "NaN", "9007199254740992"]) assert.equal(advanceMobileStreamCursor("105", value), "105");
});

test("接收断点保留零、单调推进，并按服务器与实例隔离", () => {
  const store = memoryStore();
  const a = mobileStreamScope("https://a.example/v1/stream?instanceId=pc1");
  const b = mobileStreamScope("https://a.example/v1/stream?instanceId=pc2");
  const otherServer = mobileStreamScope("https://b.example/v1/stream?instanceId=pc1");
  assert.equal(readMobileStreamCursor(store, a), null);
  saveMobileStreamCursor(store, a, "0");
  assert.equal(readMobileStreamCursor(store, a), "0");
  saveMobileStreamCursor(store, a, "10");
  saveMobileStreamCursor(store, a, "8");
  assert.equal(readMobileStreamCursor(store, a), "10");
  assert.equal(readMobileStreamCursor(store, b), null);
  assert.equal(readMobileStreamCursor(store, otherServer), null);
  for (const value of ["-1", "NaN", "", "9007199254740992"]) saveMobileStreamCursor(store, a, value);
  assert.equal(readMobileStreamCursor(store, a), "10");
});

test("第一次建立最新基线，重新启动保留已有断点，不重新跳到最新", async (t) => {
  const store = memoryStore();
  let calls = 0;
  t.mock.method(globalThis, "fetch", async (_url: string, init: RequestInit) => {
    calls++;
    assert.equal(new Headers(init.headers).get("Authorization"), "Bearer test-token");
    return new Response(JSON.stringify({ lastAgentSequence: calls === 1 ? 10 : 50 }));
  });
  const first = await initializeMobileStreamCursor(store, "pc1", "/overview", "test-token", new AbortController().signal);
  assert.deepEqual(first, { cursor: "10", replayThrough: 10 });
  assert.equal(readMobileNotificationBaseline(store, "pc1"), "10");
  assert.equal(calls, 1);
  saveMobileStreamCursor(store, "pc1", "15");
  assert.deepEqual(await initializeMobileStreamCursor(store, "pc1", "/overview", "test-token", new AbortController().signal), { cursor: "15", replayThrough: 50 });
  assert.equal(readMobileNotificationBaseline(store, "pc1"), "10", "首次基线不随断点推进");
  assert.equal(calls, 2);
});

test("概览读取失败时仍用已有断点建立通知基线", async (t) => {
  const store = memoryStore();
  saveMobileStreamCursor(store, "pc1", "15");
  t.mock.method(globalThis, "fetch", async () => { throw new Error("概览读取失败"); });
  assert.deepEqual(await initializeMobileStreamCursor(store, "pc1", "/overview", "test-token", new AbortController().signal), { cursor: "15", replayThrough: 15 });
  assert.equal(readMobileNotificationBaseline(store, "pc1"), "15");
});

test("基线写入后断点保存失败，重试仍从原基线恢复而不跳过新事件", async (t) => {
  const store = memoryStore();
  let calls = 0;
  t.mock.method(globalThis, "fetch", async () => {
    calls++;
    return new Response(JSON.stringify({ lastAgentSequence: calls === 1 ? 10 : 200 }));
  });
  const save = store.setItem;
  store.setItem = (key, value) => { if (key.startsWith("milevia.stream-cursor")) throw new Error("quota"); save(key, value); };
  await assert.rejects(initializeMobileStreamCursor(store, "pc1", "/overview", "test-token", new AbortController().signal), /quota/);
  assert.equal(readMobileNotificationBaseline(store, "pc1"), "10");
  assert.equal(readMobileStreamCursor(store, "pc1"), null);
  store.setItem = save;
  assert.deepEqual(await initializeMobileStreamCursor(store, "pc1", "/overview", "test-token", new AbortController().signal), { cursor: "10", replayThrough: 200 });
  assert.equal(calls, 2);
});

test("空实例保存零断点，基线请求失败或返回无效格式时不写断点", async (t) => {
  const store = memoryStore();
  let mode = "empty";
  t.mock.method(globalThis, "fetch", async () => mode === "error" ? new Response("error", { status: 503 }) : new Response(JSON.stringify(mode === "empty" ? { lastAgentSequence: 0 } : {})));
  assert.deepEqual(await initializeMobileStreamCursor(store, "empty", "/overview", "test-token", new AbortController().signal), { cursor: "0", replayThrough: 0 });
  mode = "error";
  await assert.rejects(initializeMobileStreamCursor(store, "failure", "/overview", "test-token", new AbortController().signal), /503/);
  assert.equal(readMobileStreamCursor(store, "failure"), null);
  mode = "invalid";
  await assert.rejects(initializeMobileStreamCursor(store, "invalid", "/overview", "test-token", new AbortController().signal), /格式无效/);
  assert.equal(readMobileStreamCursor(store, "invalid"), null);
});
