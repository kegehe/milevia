import assert from "node:assert/strict";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer } from "vite";

const createdAt = "2026-11-21T02:00:00Z";
const project = {
  id: "p", name: "确认弹窗回归", runner: "local", environment: "windows",
  localRunner: true, fullPath: "fixture", pathDisplay: "fixture", claudeReady: true, agentReady: true,
};
const conversation = {
  id: "c", projectId: "p", title: "弹窗测试", status: "idle", agentId: "claude-code",
  permissionMode: "approval_required", isCurrent: true, createdAt, lastActivityAt: createdAt,
};
const task = {
  id: "task", title: "待删除任务", description: "任务说明", status: "todo", priority: "normal",
  position: 1, dependsOn: [], blockedBy: [], blocks: [], createdAt, updatedAt: createdAt,
};
const inlineTask = { ...task, id: "inline-task", title: "内联详情任务" };
const boardTask = { ...task, id: "board-task", title: "看板任务" };
const batchTask = { ...task, id: "batch-task", title: "批量删除任务", position: 2 };
const failingBatchTask = { ...task, id: "failing-batch-task", title: "删除失败后保留的任务", position: 3 };
const scheduledTask = {
  id: "schedule", projectId: "p", title: "待删除定时任务", prompt: "任务说明", skills: [],
  agentId: "claude-code", permissionMode: "approval_required", scheduleType: "daily",
  timezone: "Asia/Shanghai", timeOfDay: "10:00", weekdays: [], enabled: true, createdAt, updatedAt: createdAt,
};
const mcpServer = {
  id: "mcp-fixture", name: "fixture", displayName: "测试服务", description: "", transport: "stdio",
  command: "fixture", scope: "global", environments: ["windows"], agents: ["claude-code"],
  enabled: true, startupTimeoutSec: 30, toolTimeoutSec: 30, source: "manual",
};
const sshConnection = {
  id: "ssh-fixture", name: "测试连接", host: "fixture.invalid", port: 22, user: "fixture",
  authMethod: "key", rootPath: "/fixture", status: "disconnected",
};
const insight = {
  id: "insight", projectId: "p", scanId: "scan", type: "bug", severity: "normal",
  title: "待删除的建议", summary: "确认弹窗回归", status: "open", createdAt,
};
const editableInsight = { ...insight, id: "editable-insight", title: "待编辑的建议" };
const convertibleInsight = { ...insight, id: "convertible-insight", title: "待转为任务的建议" };
const stackModule = "/__confirm-dialog-stack.js";
const stackFixture = `
import React, { useState } from "react";
import { createPortal } from "react-dom";
import { createRoot } from "react-dom/client";
import { ConfirmDialog } from "/src/components/ConfirmDialog.tsx";
import "/src/style.css";

const h = React.createElement;
function Fixture() {
  const [first, setFirst] = useState(false);
  const [second, setSecond] = useState(false);
  const [backgroundClicks, setBackgroundClicks] = useState(0);
  const [confirmations, setConfirmations] = useState(0);
  const [showSecondTrigger, setShowSecondTrigger] = useState(true);
  window.removeSecondTrigger = () => setShowSecondTrigger(false);
  const dialogs = h(React.Fragment, null,
    second && h(ConfirmDialog, {
      title: "第二层确认", centered: true,
      onCancel: () => setSecond(false), onConfirm: () => setSecond(false),
    }),
    first && h(ConfirmDialog, {
      title: "第一层确认",
      message: showSecondTrigger && h("button", { onClick: () => setSecond(true) }, "打开第二层"),
      onCancel: () => setFirst(false),
      onConfirm: async () => {
        setConfirmations((value) => value + 1);
        await new Promise((resolve) => setTimeout(resolve, 100));
      },
    }),
  );
  return h("main", null,
    h("button", { onClick: () => setFirst(true) }, "打开第一层"),
    h("output", { id: "confirmations" }, confirmations),
    h("section", { inert: true, id: "previously-inert" }, h("button", null, "原本禁用的背景控件")),
    h("article", { onClick: () => setBackgroundClicks((value) => value + 1) },
      h("output", { id: "background-clicks" }, backgroundClicks),
      createPortal(dialogs, document.body),
    ),
  );
}
createRoot(document.getElementById("root")).render(h(React.StrictMode, null, h(Fixture)));
`;
let tasks = [task];
let schedules = [scheduledTask];
let sshConnections = [sshConnection];
let mcpServers = [mcpServer];
let insights = [insight, editableInsight, convertibleInsight];
let sessions = ["t1", "t2"].map((id) => ({ id, projectId: "p", environment: "windows", status: "running", createdAt }));
let heldRefresh;
let heldMcpRead;
const deletes = [];
const pendingDeletes = new Map();

async function mockAPI(route) {
  const path = new URL(route.request().url()).pathname;
  if (path === "/api/projects/p/insights/editable-insight" && route.request().method() === "PATCH") {
    const update = route.request().postDataJSON();
    insights = insights.map((item) => item.id === editableInsight.id ? { ...item, ...update } : item);
    return route.fulfill({ status: 204 });
  }
  if (path === "/api/projects/p/insights/convertible-insight/to-task" && route.request().method() === "POST") {
    insights = insights.filter((item) => item.id !== convertibleInsight.id);
    return route.fulfill({ status: 204 });
  }
  if (route.request().method() === "DELETE") {
    const { promise, resolve } = Promise.withResolvers();
    deletes.push(path);
    pendingDeletes.set(path, resolve);
    const status = await promise ?? 204;
    pendingDeletes.delete(path);
    if (status !== 204) return route.fulfill({ status, json: { error: "模拟删除失败" } });
    if (path.startsWith("/api/tasks/")) tasks = tasks.filter(({ id }) => path !== `/api/tasks/${id}`);
    else if (path === "/api/scheduled-tasks/schedule") schedules = [];
    else if (path === "/api/ssh-connections/ssh-fixture") sshConnections = [];
    else if (path === "/api/mcp/servers/mcp-fixture") mcpServers = [];
    else if (path === "/api/projects/p/insights/insight") insights = insights.filter((item) => item.id !== insight.id);
    else if (path.startsWith("/api/projects/p/terminal/sessions/")) {
      sessions = sessions.filter(({ id }) => !path.endsWith(`/${id}`));
    } else {
      return route.fulfill({ status: 404, json: { error: "未模拟的删除接口" } });
    }
    return route.fulfill({ status: 204 });
  }
  if (path === heldRefresh?.path) {
    const status = await heldRefresh.promise;
    if (status) return route.fulfill({ status, json: { error: "模拟列表刷新失败" } });
  }
  if (path === "/api/projects/p") return route.fulfill({ json: project });
  if (path === "/api/mcp/servers") {
    const snapshot = mcpServers;
    if (heldMcpRead) {
      const gate = heldMcpRead;
      heldMcpRead = null;
      await gate.promise;
    }
    return route.fulfill({ json: snapshot });
  }
  if (path === "/api/ssh-connections") return route.fulfill({ json: sshConnections });
  if (path === "/api/projects/p/insights/engines") return route.fulfill({ json: { entries: [], runner: null } });
  if (path === "/api/projects/p/insights") {
    return route.fulfill({ json: { scan: null, hasScan: true, findings: insights, events: [], openCount: insights.length, suppressedCount: 0 } });
  }
  if (path === "/api/projects/p/conversations") return route.fulfill({ json: { items: [conversation], nextCursor: "" } });
  if (path === "/api/conversations/c") {
    return route.fulfill({ json: { conversation, messages: [], events: [], activeRunId: null, hasMore: false, hasMoreMessages: false, nextCursor: "" } });
  }
  if (path.startsWith("/api/tasks/")) {
    const detail = tasks.find(({ id }) => path === `/api/tasks/${id}`);
    if (!detail) return route.fulfill({ status: 404, json: { error: "任务不存在" } });
    return route.fulfill({ json: { ...detail, runs: [], events: [], verificationRuns: [], canDispatch: true } });
  }
  if (path.endsWith("/activity")) return route.fulfill({ json: { conversations: [], missingConversationIds: [] } });
  if (path.endsWith("/usage")) return route.fulfill({ json: { context: {}, session: { taskCount: 0 } } });
  if (path.endsWith("/commands")) return route.fulfill({ json: { commands: [], customAllowed: true } });
  if (path.endsWith("/plugins")) return route.fulfill({ json: { plugins: [] } });
  if (path.endsWith("/mcp/status")) return route.fulfill({ json: { servers: [] } });
  if (path.endsWith("/git/summary")) return route.fulfill({ json: { changes: [], head: { oid: "abcdef1234567", branch: "main" } } });
  if (path.endsWith("/terminal/sessions")) return route.fulfill({ json: { sessions, maxPerProject: 8 } });
  if (path.endsWith("/scheduled-tasks")) return route.fulfill({ json: schedules });
  if (path.endsWith("/tasks")) return route.fulfill({ json: tasks });
  return route.fulfill({ json: [] });
}

async function assertFocus(locator, message) {
  await locator.evaluate((element, text) => {
    if (document.activeElement !== element) throw new Error(`${text}。实际焦点：${document.activeElement?.outerHTML.slice(0, 200)}`);
  }, message);
}

async function verifyDialog(page, { trigger, title, confirmLabel, fallback, deletePath, refreshPath, refreshStatus, centered = false, keepTrigger = false, verifyFailure = false, failingDeletePath }) {
  const deleteCount = () => deletes.filter((path) => path === deletePath).length;
  const previousDeletes = deleteCount();
  const dialog = page.getByRole("dialog", { name: title, exact: true });
  const cancel = dialog.getByRole("button", { name: "取消", exact: true });
  const confirm = dialog.getByRole("button", { name: confirmLabel, exact: true });
  const close = dialog.getByRole("button", { name: "关闭", exact: true });
  const open = async () => {
    await trigger.focus();
    await page.keyboard.press("Enter");
    await assertFocus(cancel, `${title}应聚焦取消按钮`);
  };
  await open();
  assert.ok((await dialog.ariaSnapshot()).includes(`dialog "${title}"`));
  await trigger.evaluate((button) => button.focus());
  await assertFocus(cancel, "背景按钮应无法获得焦点");
  await cancel.evaluate(async (button) => {
    button.blur();
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
  await assertFocus(cancel, "焦点意外丢失时应回到取消按钮");
  await page.keyboard.press("Control+c");
  assert.equal(await page.evaluate(() => window.backgroundShortcuts), 0, "弹窗按键不能触发页面快捷键");

  await page.keyboard.press("Tab");
  await assertFocus(confirm, "从取消按 Tab 应聚焦确认");
  await page.keyboard.press("Tab");
  await assertFocus(centered ? cancel : close, "末尾按 Tab 应回到第一个按钮");
  await page.keyboard.press("Shift+Tab");
  await assertFocus(confirm, "首个按钮按 Shift+Tab 应回到确认");
  await page.keyboard.press("Shift+Tab");
  await assertFocus(cancel, "反向循环应经过取消");
  await page.keyboard.press("Enter");
  await dialog.waitFor({ state: "hidden" });
  await assertFocus(trigger, "取消后应恢复触发按钮焦点");
  assert.equal(deleteCount(), previousDeletes, "取消不能发送删除请求");

  await open();
  if (centered) {
    await page.keyboard.press("Escape");
    await dialog.waitFor({ state: "hidden" });
    await assertFocus(trigger, "Esc 关闭后应恢复触发按钮焦点");
    await open();
  }
  const submit = async () => {
    await page.keyboard.press("Tab");
    const requests = [deletePath, failingDeletePath].filter(Boolean).map((path) =>
      page.waitForRequest((item) => item.method() === "DELETE" && new URL(item.url()).pathname === path));
    await page.keyboard.press("Enter");
    await Promise.all(requests);
    await dialog.locator("button:disabled").first().waitFor();
  };
  if (verifyFailure) {
    await submit();
    pendingDeletes.get(deletePath)(409);
    await dialog.waitFor({ state: "hidden" });
    await page.getByRole("alert").filter({ hasText: "模拟删除失败" }).waitFor();
    await assertFocus(trigger, "删除失败后应恢复触发按钮焦点");
    await open();
  }
  await submit();
  await assertFocus(dialog, "所有按钮禁用时应聚焦弹窗");
  await page.keyboard.press("Shift+Tab");
  await page.keyboard.press("Tab");
  await assertFocus(dialog, "处理中应保留焦点");
  await page.keyboard.press("Escape");
  assert.ok(await dialog.isVisible(), "处理中不能取消");
  const refreshGate = refreshPath ? Promise.withResolvers() : null;
  if (refreshGate) heldRefresh = { path: refreshPath, promise: refreshGate.promise };
  const refreshRequest = refreshPath && page.waitForRequest((item) => item.method() === "GET" && new URL(item.url()).pathname === refreshPath);
  pendingDeletes.get(deletePath)();
  if (failingDeletePath) pendingDeletes.get(failingDeletePath)(409);
  try {
    await refreshRequest;
    await dialog.waitFor({ state: "hidden" });
    if (keepTrigger) assert.ok(await trigger.isDisabled(), "不可用的触发按钮应保持禁用");
    else await trigger.waitFor({ state: "detached" });
    await assertFocus(fallback, "列表刷新仍在进行时应恢复焦点");
    assert.equal(deleteCount(), previousDeletes + (verifyFailure ? 2 : 1));
  } finally {
    heldRefresh = null;
    refreshGate?.resolve(refreshStatus);
  }
  console.log(`通过 ${title}：可访问名称、键盘循环、取消与确认后的焦点`);
}

const server = await createServer({
  configFile: false,
  root: fileURLToPath(new URL("../", import.meta.url)),
  cacheDir: "node_modules/.vite-confirm-dialog-test",
  server: { host: "127.0.0.1", port: 0, hmr: false, ws: false },
  plugins: [{
    name: "confirm-dialog-stack-fixture",
    resolveId(source) { if (source === stackModule) return source; },
    load(id) { if (id === stackModule) return stackFixture; },
  }],
});
let browser;
let page;
let staleMcpRead;
const pageErrors = [];
try {
  await server.listen();
  const base = `http://127.0.0.1:${server.httpServer.address().port}/projects/p`;
  browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined });
  page = await browser.newPage({ viewport: { width: 1440, height: 900 }, serviceWorkers: "block" });
  page.setDefaultTimeout(10_000);
  page.on("pageerror", (error) => pageErrors.push(error.message));
  await page.addInitScript(() => {
    window.backgroundShortcuts = 0;
    window.addEventListener("keydown", (event) => {
      if (event.ctrlKey && event.key === "c") window.backgroundShortcuts += 1;
    });
  });
  await page.route("**/api/**", mockAPI);
  const ready = JSON.stringify({ type: "ready", status: "running" });
  const initialTerminal = Promise.withResolvers();
  let holdFirstConnection = true;
  await page.routeWebSocket("**/ws/**", (socket) => {
    const id = new URL(socket.url()).pathname.split("/").at(-1);
    if (!["t1", "t2"].includes(id)) return socket.close();
    socket.onMessage((data) => {
      if (typeof data !== "string" || JSON.parse(data).type !== "attach") return;
      if (id === "t1" && holdFirstConnection) {
        holdFirstConnection = false;
        initialTerminal.resolve(socket);
        return;
      }
      socket.send(ready);
    });
  });

  // 直接导航时，任务样式必须在打开任何会话页之前就加载好。
  for (const [path, list] of [
    ["board", ".task-board-columns"],
    ["schedules", ".scheduled-task-list"],
  ]) {
    await page.goto(`${base}/tasks/${path}`);
    const taskList = page.locator(list);
    await taskList.waitFor();
    assert.equal(await taskList.evaluate(element => getComputedStyle(element).display), "grid");
    const taskNavIcon = page.locator(".tasks-subnav button.active svg");
    assert.equal(await taskNavIcon.evaluate(element => getComputedStyle(element).width), "15px");
  }

  await page.goto(`${base}/conversations/c`);
  const queueDelete = page.locator(".task-queue-delete");
  await queueDelete.press("Enter");
  await page.getByRole("dialog", { name: "删除任务？" }).waitFor();
  await page.setViewportSize({ width: 800, height: 900 });
  const queueToggle = page.locator(".task-queue-mobile-toggle");
  await queueToggle.waitFor();
  await page.keyboard.press("Escape");
  await assertFocus(queueToggle, "窄屏隐藏队列后应恢复到队列开关");
  await page.setViewportSize({ width: 1440, height: 900 });
  await verifyDialog(page, {
    trigger: queueDelete, title: "删除任务？", confirmLabel: "删除", centered: true,
    fallback: page.getByRole("searchbox", { name: "搜索任务" }), deletePath: "/api/tasks/task",
    refreshPath: "/api/projects/p/tasks", verifyFailure: true,
  });
  const managedReview = { ...task, id: "managed-review", title: "Bot 复核任务", status: "awaiting_review",
    bot: { state: "review", url: "/projects/p/bots/assignment" } };
  tasks = [managedReview, { ...task, id: "manual-review", title: "人工待验收任务", status: "awaiting_review" }];
  await page.reload();
  const managedRow = page.locator(".task-queue-row").filter({ hasText: managedReview.title });
  await managedRow.getByText("等待 Bot 复核", { exact: true }).waitFor();
  assert.equal(await managedRow.getByRole("button", { name: "验收", exact: true }).count(), 0);
  assert.equal(await managedRow.getByRole("button", { name: "重新下发任务", exact: true }).count(), 0);
  await managedRow.locator(".task-queue-open").click();
  const botLink = managedRow.getByRole("link", { name: "在 Bot 对话中查看任务" });
  await botLink.waitFor();
  assert.equal(await botLink.getAttribute("href"), managedReview.bot.url);
  assert.equal(await managedRow.getByRole("button", { name: "确认完成", exact: true }).count(), 0);
  assert.equal(await page.getByRole("button", { name: "一键验收人工待验收任务" }).locator("b").textContent(), "1");
  tasks = [inlineTask];
  await page.reload();
  await page.locator(".task-queue-open").press("Enter");
  const inlineDelete = page.locator(".task-inline-tool.danger");
  await inlineDelete.click();
  const inlineConfirm = page.getByRole("dialog", { name: "删除任务？" });
  await inlineConfirm.getByRole("button", { name: "取消", exact: true }).click();
  await inlineConfirm.waitFor({ state: "hidden" });
  await assertFocus(inlineDelete, "鼠标取消后内联详情应保持打开并恢复焦点");
  await verifyDialog(page, {
    trigger: inlineDelete, title: "删除任务？", confirmLabel: "删除", centered: true,
    fallback: page.getByRole("searchbox", { name: "搜索任务" }), deletePath: "/api/tasks/inline-task",
    refreshPath: "/api/projects/p/tasks",
  });

  tasks = [boardTask, batchTask, failingBatchTask];
  await page.goto(`${base}/tasks/board/board-task`);
  await verifyDialog(page, {
    trigger: page.locator(".task-detail-delete"), title: "删除任务", confirmLabel: "确认",
    fallback: page.getByRole("searchbox", { name: "搜索任务" }), deletePath: "/api/tasks/board-task",
    refreshPath: "/api/projects/p/tasks",
  });
  await page.getByRole("button", { name: "批量管理" }).click();
  await page.getByRole("checkbox", { name: "全选当前可见任务" }).check();
  const batch = page.locator(".task-batch-bar");
  await verifyDialog(page, {
    trigger: batch.locator(".danger"), title: "批量删除任务", confirmLabel: "确认", keepTrigger: true,
    fallback: batch.getByRole("button", { name: "取消" }), deletePath: "/api/tasks/batch-task",
    refreshPath: "/api/projects/p/tasks", failingDeletePath: "/api/tasks/failing-batch-task",
  });
  await page.getByRole("alert").filter({ hasText: "1 个任务删除失败" }).waitFor();
  await page.getByText(failingBatchTask.title, { exact: true }).waitFor();
  assert.equal(await page.getByText(batchTask.title, { exact: true }).count(), 0);

  await page.goto(`${base}/tasks/board`);
  const scheduleNav = page.getByRole("button", { name: "定时任务", exact: true });
  await scheduleNav.click();
  const scheduleDelete = page.locator(".scheduled-task-actions button.danger");
  await scheduleDelete.press("Enter");
  await page.getByRole("dialog", { name: "删除定时任务" }).waitFor();
  await page.goBack();
  await page.waitForURL(`${base}/tasks/board`);
  await scheduleNav.click();
  await page.waitForURL(`${base}/tasks/schedules`);
  await verifyDialog(page, {
    trigger: scheduleDelete, title: "删除定时任务", confirmLabel: "删除",
    fallback: page.locator(".scheduled-workspace-head button"), deletePath: "/api/scheduled-tasks/schedule",
    refreshPath: "/api/projects/p/scheduled-tasks",
  });

  await page.goto(`${base}/insights`);
  const insightsHeading = page.getByRole("heading", { name: "优化建议", exact: true });
  await insightsHeading.waitFor();
  const insightsTab = page.getByRole("tab", { name: "优化建议", exact: true });
  assert.equal(await insightsTab.locator("svg").evaluate(icon => getComputedStyle(icon).width), "16px");
  assert.equal(await page.getByRole("tablist", { name: "项目工作区" }).evaluate(tabs => getComputedStyle(tabs).display), "flex");
  assert.equal(await page.locator(".workspace-tab-panel").evaluate(panel => getComputedStyle(panel).overflowY), "auto");
  const insightCard = (title) => page.locator(".insight-card").filter({ hasText: title });
  await verifyDialog(page, {
    trigger: insightCard(insight.title).locator(".insight-action.danger"), title: "删除建议", confirmLabel: "删除",
    fallback: insightsHeading, deletePath: "/api/projects/p/insights/insight",
    refreshPath: "/api/projects/p/insights", refreshStatus: 409,
  });
  await page.getByRole("alert").filter({ hasText: "建议已删除，刷新列表失败：模拟列表刷新失败" }).waitFor();
  await page.getByRole("button", { name: "重试读取", exact: true }).waitFor();
  await page.getByText("共 2 条有效建议", { exact: true }).waitFor();
  await assertFocus(insightsHeading, "建议列表刷新失败后应保留焦点");
  await insightCard(editableInsight.title).getByRole("button", { name: "编辑", exact: true }).click();
  await page.getByRole("textbox", { name: "标题", exact: true }).fill("更新后的建议");
  await page.getByRole("button", { name: "保存", exact: true }).click();
  await insightCard("更新后的建议").waitFor();
  await page.getByText("共 2 条有效建议", { exact: true }).waitFor();
  await insightCard(convertibleInsight.title).getByRole("button", { name: "添加到任务", exact: true }).click();
  await insightCard(convertibleInsight.title).waitFor({ state: "detached" });
  await page.getByText("共 1 条有效建议", { exact: true }).waitFor();

  await page.goto(`${base}/terminal`);
  const firstTerminal = page.locator('[data-terminal-tab="t1"] + button');
  const socket = await Promise.race([initialTerminal.promise, delay(5000, null, { ref: false })]);
  assert.ok(socket, "首个终端应连接并开始等待 ready");
  await firstTerminal.press("Enter");
  const closeConfirm = page.getByRole("dialog", { name: "关闭终端", exact: true });
  await closeConfirm.getByRole("button", { name: "取消", exact: true }).press("Enter");
  await assertFocus(firstTerminal, "等待终端连接时取消也应恢复原焦点");
  await socket.close();
  await page.getByRole("button", { name: "重新连接" }).click();
  await page.locator(".terminal-status.running").waitFor();
  await assertFocus(page.locator(".xterm-helper-textarea"), "手动重连后终端应正常取得焦点");
  const nextTerminal = page.locator('[data-terminal-tab="t2"]');
  await verifyDialog(page, {
    trigger: firstTerminal, title: "关闭终端", confirmLabel: "关闭终端",
    fallback: nextTerminal, deletePath: "/api/projects/p/terminal/sessions/t1", verifyFailure: true,
  });
  await page.locator(".terminal-status.running").waitFor();
  await assertFocus(nextTerminal, "终端连接就绪后应保留恢复的焦点");
  await verifyDialog(page, {
    trigger: page.locator('[data-terminal-tab="t2"] + button'), title: "关闭终端", confirmLabel: "关闭终端",
    fallback: page.locator(".terminal-tab-add"), deletePath: "/api/projects/p/terminal/sessions/t2",
  });

  staleMcpRead = Promise.withResolvers();
  heldMcpRead = staleMcpRead;
  await page.goto(new URL("/mcp-manager", base).href);
  await page.getByRole("button", { name: "高级设置", exact: true }).click();
  await page.getByRole("button", { name: "手动配置", exact: true }).click();
  const form = page.locator('.ssh-form-backdrop[aria-labelledby="mcp-form-title"]');
  await form.getByLabel("名称", { exact: true }).fill("fixture");
  await form.getByLabel("启动命令", { exact: true }).fill("fixture");
  await form.getByLabel(/自动放行模式/).fill("mcp__fixture__read");
  const save = form.getByRole("button", { name: "保存", exact: true });
  await save.press("Enter");
  const nestedConfirm = page.getByRole("dialog", { name: "确认自动放行范围", exact: true });
  await nestedConfirm.getByRole("button", { name: "取消", exact: true }).click();
  await nestedConfirm.waitFor({ state: "hidden" });
  await assertFocus(save, "二次确认取消后应恢复原表单的保存按钮焦点");
  console.log("通过 MCP 二次确认的鼠标点击与焦点恢复");
  await form.getByRole("button", { name: "关闭", exact: true }).click();
  const mcpDelete = page.getByRole("button", { name: "删除 fixture", exact: true });
  const mcpDeletePath = "/api/mcp/servers/mcp-fixture";
  await mcpDelete.press("Enter");
  const mcpConfirm = page.getByRole("dialog", { name: "删除 MCP server", exact: true });
  const mcpSubmit = mcpConfirm.getByRole("button", { name: "删除", exact: true });
  const mcpCancel = mcpConfirm.getByRole("button", { name: "取消", exact: true });
  for (let attempt = 0; attempt < 2; attempt++) {
    const request = page.waitForRequest((item) => item.method() === "DELETE" && new URL(item.url()).pathname === mcpDeletePath);
    await mcpSubmit.press("Enter");
    await request;
    await mcpConfirm.locator("button:disabled").first().waitFor();
    const error = mcpConfirm.getByRole("alert");
    assert.equal(await error.textContent(), "", "重试时应清除上一条错误");
    pendingDeletes.get(mcpDeletePath)(409);
    await error.getByText("模拟删除失败", { exact: true }).waitFor();
    assert.match(await mcpConfirm.ariaSnapshot(), /alert: 模拟删除失败/);
    await assertFocus(mcpCancel, "执行失败后应聚焦安全操作");
    await page.keyboard.press("Shift+Tab");
    await assertFocus(error, "可滚动的错误内容应支持键盘聚焦");
    await page.keyboard.press("Tab");
    await assertFocus(mcpCancel, "从错误提示按 Tab 应回到取消按钮");
  }
  await mcpCancel.click();
  await assertFocus(mcpDelete, "失败后取消应恢复 MCP 删除按钮焦点");
  console.log("通过 MCP 弹窗内错误提示、重试与取消");
  await verifyDialog(page, {
    trigger: mcpDelete, title: "删除 MCP server", confirmLabel: "删除",
    fallback: page.locator(".mcp-bar-actions button"), deletePath: mcpDeletePath,
    refreshPath: "/api/mcp/servers", refreshStatus: 409,
  });
  await page.getByRole("alert").filter({ hasText: "模拟列表刷新失败" }).waitFor();
  assert.equal(await mcpDelete.count(), 0, "MCP 列表刷新失败不能恢复已删服务");
  await assertFocus(page.locator(".mcp-bar-actions button"), "MCP 列表刷新失败后应保留焦点");
  const staleResponse = page.waitForResponse((response) => new URL(response.url()).pathname === "/api/mcp/servers" && response.ok());
  staleMcpRead.resolve();
  await (await staleResponse).finished();
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  assert.equal(await mcpDelete.count(), 0, "旧版 MCP 列表响应不能恢复已删服务");
  await page.getByRole("alert").filter({ hasText: "模拟列表刷新失败" }).waitFor();

  await page.goto(new URL("/ssh-manager", base).href);
  await verifyDialog(page, {
    trigger: page.getByRole("button", { name: "删除连接 测试连接", exact: true }), title: "删除SSH连接", confirmLabel: "删除",
    fallback: page.getByRole("button", { name: "添加连接", exact: true }), deletePath: "/api/ssh-connections/ssh-fixture",
    refreshPath: "/api/ssh-connections", refreshStatus: 409,
  });
  await page.getByRole("alert").filter({ hasText: "模拟列表刷新失败" }).waitFor();
  await assertFocus(page.getByRole("button", { name: "添加连接", exact: true }), "SSH 列表刷新失败后应保留焦点");

  await page.route("**/__confirm-dialog-stack", (route) => route.fulfill({
    contentType: "text/html",
    body: `<!doctype html><meta charset="utf-8"><div id="root"></div><script type="module" src="${stackModule}"></script>`,
  }));
  await page.goto(new URL("/__confirm-dialog-stack", base).href, { waitUntil: "commit" });
  const firstTrigger = page.getByRole("button", { name: "打开第一层", exact: true });
  await firstTrigger.press("Enter");
  const first = page.getByRole("dialog", { name: "第一层确认", exact: true });
  await first.getByRole("heading").click();
  const secondTrigger = first.getByRole("button", { name: "打开第二层", exact: true });
  await secondTrigger.press("Enter");
  const second = page.getByRole("dialog", { name: "第二层确认", exact: true });
  const layers = await second.evaluate((element) => {
    const secondBackdrop = element.parentElement;
    const firstBackdrop = secondBackdrop.nextElementSibling;
    return { firstInert: firstBackdrop.inert, firstZ: Number(getComputedStyle(firstBackdrop).zIndex), secondZ: Number(getComputedStyle(secondBackdrop).zIndex) };
  });
  assert.ok(layers.firstInert && layers.secondZ > layers.firstZ, "后打开的确认框应出现在第一层之前");
  const secondCancel = second.getByRole("button", { name: "取消", exact: true });
  await assertFocus(secondCancel, "第二层确认框应获得焦点");
  await secondCancel.click();
  await second.waitFor({ state: "hidden" });
  await assertFocus(secondTrigger, "关闭第二层应回到第一层的触发按钮");
  await first.getByRole("button", { name: "确认", exact: true }).evaluate((button) => {
    button.click();
    button.click();
  });
  await page.waitForFunction(() => document.querySelector("#confirmations")?.textContent !== "0");
  assert.equal(await page.locator("#confirmations").textContent(), "1", "连续激活确认按钮只应提交一次");
  await first.getByRole("button", { name: "取消", exact: true }).press("Enter");
  await first.waitFor({ state: "hidden" });
  await assertFocus(firstTrigger, "关闭第一层应回到页面的触发按钮");
  assert.equal(await page.locator("#background-clicks").textContent(), "0", "Portal 点击应留在确认框内");
  console.log("通过两层确认框的绘制顺序、焦点恢复和 Portal 点击隔离");
  for (let index = 0; index < 10; index++) {
    await firstTrigger.press("Enter");
    await assertFocus(first.getByRole("button", { name: "取消", exact: true }), "重复打开时焦点应落在取消");
    if (index === 0) {
      await secondTrigger.focus();
      await page.evaluate(() => window.removeSecondTrigger());
      await page.waitForFunction(() => document.activeElement?.textContent === "取消");
      await page.evaluate(() => {
        const button = document.createElement("button");
        button.id = "late-background-button";
        button.textContent = "后来挂载的背景按钮";
        document.body.append(button);
      });
      await page.waitForFunction(() => document.getElementById("late-background-button")?.inert);
      await page.locator("#late-background-button").evaluate((button) => button.focus());
      await assertFocus(first.getByRole("button", { name: "取消", exact: true }), "动态背景按钮无法夺取焦点");
    }
    await first.getByRole("button", { name: "取消", exact: true }).press("Enter");
    await first.waitFor({ state: "hidden" });
    await assertFocus(firstTrigger, "重复关闭时应恢复触发按钮");
    assert.deepEqual(await page.locator("[inert]").evaluateAll((elements) => elements.map((element) => element.id)), ["previously-inert"]);
    assert.equal(await page.locator(".confirm-dialog-backdrop.is-active").count(), 0);
  }
  assert.ok(await page.locator("#late-background-button").isEnabled());
  await page.locator("#late-background-button").focus();
  await assertFocus(page.locator("#late-background-button"), "关闭后动态背景按钮应恢复正常");
  console.log("通过重复开关、动态背景隔离、控件卸载失焦及原有 inert 状态恢复");
  assert.deepEqual(pageErrors, []);
} catch (error) {
  if (pageErrors.length) console.error(pageErrors);
  if (page) console.error(await page.locator("body").innerText());
  throw error;
} finally {
  staleMcpRead?.resolve();
  for (const release of pendingDeletes.values()) release();
  await browser?.close();
  await server.close();
}
