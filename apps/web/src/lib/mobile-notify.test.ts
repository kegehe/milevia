import { test } from "node:test";
import assert from "node:assert/strict";
import {
  MOBILE_NOTIFICATION_CHANNEL,
  MOBILE_NOTIFICATION_BACKLOG_MS,
  isBackloggedMobileEvent,
  isInterruptingMobileEvent,
  mobileNotificationContent,
  mobileNotificationDigest,
  notificationBackend,
  notificationIDFromEventID,
  pickNotificationProject,
  shouldNotifyWhileAway,
  shouldPresentMobileNotification,
  toNotificationPermission,
} from "./mobile-notify";

test("原生包走本地通知通道，浏览器走 Web Notification", () => {
  assert.equal(notificationBackend({ isNativePlatform: true, hasNotificationAPI: false }), "native");
  // 原生包里 window.Notification 恒为 undefined（Android WebView 不接系统通知栏），
  // 但通道仍然是 native —— 这正是当初把原生判成 "unsupported" 的那个误会。
  assert.equal(notificationBackend({ isNativePlatform: true, hasNotificationAPI: true }), "native");
  assert.equal(notificationBackend({ isNativePlatform: false, hasNotificationAPI: true }), "web");
  assert.equal(notificationBackend({ isNativePlatform: false, hasNotificationAPI: false }), "none");
});

test("插件的 prompt 两态映射成 default，才能让既有的开启通知入口照常渲染", () => {
  assert.equal(toNotificationPermission("granted"), "granted");
  assert.equal(toNotificationPermission("denied"), "denied");
  assert.equal(toNotificationPermission("prompt"), "default");
  assert.equal(toNotificationPermission("prompt-with-rationale"), "default");
  // 已经是页面口径的值原样透传
  assert.equal(toNotificationPermission("default"), "default");
  // 读不出可识别取值时收起入口，而不是留一颗点了没反应的按钮
  assert.equal(toNotificationPermission(undefined), "unsupported");
  assert.equal(toNotificationPermission("something-else"), "unsupported");
});

test("等待回答与审批能提醒并定位项目，不重复提示已处理事件", () => {
  const project = { id: "p", tasks: [], conversations: [{ id: "c" }] };
  const preferences = {
    systemNotificationsEnabled: true, quietHoursEnabled: true, quietHoursStart: "00:00", quietHoursEnd: "23:59",
    taskNotificationsEnabled: false, lowPriorityNotificationsEnabled: false,
  };
  for (const type of ["ask.pending", "approval.pending"]) {
    const content = mobileNotificationContent({ type, payload: { conversationId: "c", status: "pending" } });
    assert.ok(content);
    assert.match(content.title, type === "ask.pending" ? /回答/ : /审批/);
    assert.equal(pickNotificationProject([project], content), project);
    assert.equal(shouldPresentMobileNotification(type, preferences), true);
    assert.equal(shouldPresentMobileNotification(type, { ...preferences, systemNotificationsEnabled: false }), false);
  }
  for (const type of ["ask.answered", "approval.allow", "approval.deny"]) assert.equal(mobileNotificationContent({ type }), null);
});

test("只有任务/运行/提问/审批/项目批次完成事件打断用户，会话消息不打扰", () => {
  assert.equal(isInterruptingMobileEvent("task.done"), true);
  assert.equal(isInterruptingMobileEvent("task.awaiting_review"), true);
  assert.equal(isInterruptingMobileEvent("run.completed"), true);
  assert.equal(isInterruptingMobileEvent("approval.pending"), true);
  assert.equal(isInterruptingMobileEvent("project.batch_completed"), true);
  // 会话消息回到 App 就能看到
  assert.equal(isInterruptingMobileEvent("assistant.delta"), false);
  assert.equal(isInterruptingMobileEvent("assistant.message"), false);
  assert.equal(isInterruptingMobileEvent("conversation.created"), false);
  assert.equal(isInterruptingMobileEvent("taskforce.done"), false);
  assert.equal(isInterruptingMobileEvent(undefined), false);
  assert.equal(isInterruptingMobileEvent(42), false);
});

test("通知文案使用中文，并等待项目批次完成事件", () => {
  assert.deepEqual(
    mobileNotificationContent({ type: "task.done", taskId: "t1", payload: { summary: "任务已完成", projectId: "p1", conversationId: "c1" } }),
    { title: "任务状态提醒", body: "任务已完成", projectId: "p1", conversationId: "c1", taskId: "t1" },
  );
  assert.equal(
    mobileNotificationContent({ type: "run.failed", payload: { status: "failed" } })?.body,
    "任务执行失败",
  );
  assert.equal(
    mobileNotificationContent({ type: "run.completed", payload: { status: "completed", projectName: "Alpha" } })?.body,
    "项目「Alpha」的任务已完成",
  );
  assert.equal(mobileNotificationContent({ type: "task.action_required", payload: {} })?.body, "任务状态已更新");
  assert.equal(mobileNotificationContent({ type: "task.done" })?.body, "任务状态已更新");
  assert.equal(mobileNotificationContent({ type: "run.completed", payload: { status: "completed", batchId: "batch-1" } }), null);
  assert.deepEqual(
    mobileNotificationContent({ type: "project.batch_completed", payload: { projectId: "p1", conversationId: "c1", summary: "项目「Alpha」的本次任务已全部完成" } }),
    { title: "项目任务完成", body: "项目「Alpha」的本次任务已全部完成", projectId: "p1", conversationId: "c1", taskId: "" },
  );
  // 不值得打扰的事件直接不给内容
  assert.equal(mobileNotificationContent({ type: "assistant.delta", payload: { delta: "x" } }), null);
  // 跳转目标缺失时给空串、不给 undefined，调用方判空即可
  assert.deepEqual(
    mobileNotificationContent({ type: "task.done", payload: { summary: "s" } }),
    { title: "任务状态提醒", body: "s", projectId: "", conversationId: "", taskId: "" },
  );
  // payload 不是对象时不能抛
  assert.equal(mobileNotificationContent({ type: "task.done", payload: "not-an-object" })?.body, "任务状态已更新");
  // taskId 有两个来源，缺一不可：task.* 事件只在**信封**上有（payload 里没有项目/会话字段），
  // run.* 事件反过来 —— 信封为空，是控制端主动塞进 payload 的。
  assert.equal(mobileNotificationContent({ type: "task.created", taskId: "t9", payload: { status: "todo" } })?.taskId, "t9");
  assert.equal(mobileNotificationContent({ type: "run.completed", payload: { status: "completed", taskId: "t7" } })?.taskId, "t7");
  // 两个都有时信封优先
  assert.equal(mobileNotificationContent({ type: "run.completed", taskId: "t1", payload: { taskId: "t2" } })?.taskId, "t1");
  // 信封是空串时同样要往 payload 退（不能把空串当成"有值"）
  assert.equal(mobileNotificationContent({ type: "run.completed", taskId: "", payload: { taskId: "t2" } })?.taskId, "t2");
  assert.equal(mobileNotificationContent({ type: "task.created", taskId: 42, payload: {} })?.taskId, "");
  assert.equal(mobileNotificationContent({ type: "task.created", payload: { taskId: 42 } })?.taskId, "");
});

test("补发结果汇总成一条，同一任务的两条事件只算一次", () => {
  const task = (taskId: string, conversationId: string) => ({ title: "任务状态提醒", body: "任务已完成", projectId: "p1", conversationId, taskId });
  const items = [
    { id: "e1", eventType: "run.completed", createdAt: 1, content: task("t1", "c1") },
    { id: "e2", eventType: "task.run_succeeded", createdAt: 2, content: task("t1", "c1") },
    { id: "e3", eventType: "run.failed", createdAt: 3, content: { ...task("t2", "c2"), body: "任务执行失败" } },
    { id: "e4", eventType: "task.awaiting_review", createdAt: 4, content: { ...task("t3", "c3"), body: "任务等待验收" } },
  ];
  assert.deepEqual(mobileNotificationDigest(items), {
    title: "3 条任务结果",
    body: "1 个已完成 · 1 个等待验收 · 1 个失败，点按查看最近结果",
    // 点击落到最近一条结果，而不是被丢回项目列表。
    projectId: "p1",
    conversationId: "c3",
    taskId: "t3",
  });
  // 只有一条时不改写文案（单条补发仍保持原来的具体信息）。
  assert.deepEqual(mobileNotificationDigest([items[0]]), items[0].content);
  // 同一任务的 run.completed + task.run_succeeded：后到的状态覆盖先到的。
  assert.deepEqual(mobileNotificationDigest([items[0], items[1]]), items[1].content);
  // 同一任务先失败后成功，只保留最新状态，不把两次结果都算进去。
  const retried = { id: "e5", eventType: "task.run_succeeded", createdAt: 5, content: task("t2", "c2") };
  assert.deepEqual(mobileNotificationDigest([items[2], retried]), retried.content);
  // 编排批次：成员结果已在计数里，批次完成事件不能再算一条，否则单任务批次会显示 2 条。
  const batch = { id: "e6", eventType: "project.batch_completed", createdAt: 6, content: { title: "项目任务完成", body: "项目「Alpha」的本次任务已全部完成", projectId: "p1", conversationId: "cb", taskId: "" } };
  assert.deepEqual(mobileNotificationDigest([...items, batch]), {
    title: "3 条任务结果",
    body: "1 个已完成 · 1 个等待验收 · 1 个失败，点按查看最近结果",
    projectId: "p1",
    conversationId: "cb",
    taskId: "",
  });
  // 没有成员结果时（例如批次事件单独补发），批次仍然要算一条。
  assert.equal(mobileNotificationDigest([batch]).title, "项目任务完成");
  // 批次与窗口内的失败任务无关时，批次通常最新，但不能用批次文案吞掉唯一的失败结果。
  const failure = { id: "e7", eventType: "run.failed", createdAt: 7, content: { title: "任务状态提醒", body: "任务执行失败", projectId: "pa", conversationId: "ca", taskId: "ta" } };
  assert.deepEqual(mobileNotificationDigest([failure, { ...batch, createdAt: 8 }]), failure.content);
  assert.equal(mobileNotificationDigest([items[0], failure, { ...batch, createdAt: 8 }]).title, "2 条任务结果");
  // 同类结果合并成一个计数，不逐条列。
  assert.equal(mobileNotificationDigest([items[0], items[3]]).body, "1 个已完成 · 1 个等待验收，点按查看最近结果");
  assert.equal(mobileNotificationDigest([]).body, "任务状态已更新");
});

test("积压重放按耗时判定，不依赖前后台回调的先后顺序", () => {
  const now = 1_000_000;
  assert.equal(isBackloggedMobileEvent(now, now), false);
  assert.equal(isBackloggedMobileEvent(now - MOBILE_NOTIFICATION_BACKLOG_MS + 1, now), false);
  assert.equal(isBackloggedMobileEvent(now - MOBILE_NOTIFICATION_BACKLOG_MS, now), true);
  assert.equal(isBackloggedMobileEvent(now - 60_000, now), true);
  // 时间戳缺失/非法时不能误判成积压。
  assert.equal(isBackloggedMobileEvent(Number.NaN, now), false);
});

test("跳转目标优先 projectId，缺失时按 taskId 反查项目", () => {
  const projects = [
    { id: "p1", tasks: [{ id: "t1" }] },
    { id: "p2", tasks: [{ id: "t2" }, { id: "t3" }] },
  ];
  assert.equal(pickNotificationProject(projects, { projectId: "p2", taskId: "" })?.id, "p2");
  // projectId 优先：即使 taskId 指向另一个项目也以 projectId 为准
  assert.equal(pickNotificationProject(projects, { projectId: "p1", taskId: "t3" })?.id, "p1");
  // task.* 事件只有 taskId —— 这正是必须反查的那条路
  assert.equal(pickNotificationProject(projects, { projectId: "", taskId: "t3" })?.id, "p2");
  // 找不到就返回 undefined，让调用方挂起，而不是随便跳一个项目
  assert.equal(pickNotificationProject(projects, { projectId: "missing", taskId: "" }), undefined);
  assert.equal(pickNotificationProject(projects, { projectId: "", taskId: "missing" }), undefined);
  assert.equal(pickNotificationProject(projects, { projectId: "", taskId: "" }), undefined);
  assert.equal(pickNotificationProject([], { projectId: "", taskId: "t1" }), undefined);
});

test("通知 id 稳定、非零、且落在 int32 非负区间内", () => {
  assert.equal(notificationIDFromEventID("evt-1"), notificationIDFromEventID("evt-1"));
  assert.notEqual(notificationIDFromEventID("evt-1"), notificationIDFromEventID("evt-2"));
  // 空串也要给非零 id：Android 上 0 是保留值
  const empty = notificationIDFromEventID("");
  assert.equal(empty, 1);
  for (const value of ["", "evt-1", "0".repeat(200), "\u0000\u0001", "task.done-12345"]) {
    const id = notificationIDFromEventID(value);
    assert.ok(Number.isInteger(id), `${value} → ${id} 不是整数`);
    assert.ok(id > 0 && id <= 0x7fffffff, `${value} → ${id} 超出 int32 非负区间`);
  }
});

test("前后台判定：两条信号取或，原生多一条 appStateChange", () => {
  // 浏览器只有 document.hidden 这一条
  assert.equal(shouldNotifyWhileAway({ isNative: false, nativeInBackground: true, documentHidden: false }), false);
  assert.equal(shouldNotifyWhileAway({ isNative: false, nativeInBackground: false, documentHidden: true }), true);
  // 原生：任一条说"用户不在看"就提醒
  assert.equal(shouldNotifyWhileAway({ isNative: true, nativeInBackground: true, documentHidden: false }), true);
  assert.equal(shouldNotifyWhileAway({ isNative: true, nativeInBackground: false, documentHidden: true }), true);
  assert.equal(shouldNotifyWhileAway({ isNative: true, nativeInBackground: false, documentHidden: false }), false);
});

test("通知渠道用高重要性，否则通知只会静默躺在通知栏里", () => {
  assert.equal(MOBILE_NOTIFICATION_CHANNEL.importance, 4);
  assert.equal(MOBILE_NOTIFICATION_CHANNEL.vibration, true);
  assert.ok(MOBILE_NOTIFICATION_CHANNEL.id.length > 0);
});
