import { verifyConversationSplit } from "./verify-conversation-split.mjs";
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import net from "node:net";
import { chromium } from "playwright";
import { createServer } from "vite";

const createdAt = "2026-11-21T02:00:00Z";
const current = {
  id: "current", projectId: "p", title: "执行错误回归", status: "idle", agentId: "claude-code",
  permissionMode: "approval_required", isCurrent: true, createdAt, lastActivityAt: createdAt,
};
const history = Array.from({ length: 12 }, (_, index) => ({
  ...current, id: `history-${index}`, title: `历史会话 ${index + 1}`, isCurrent: false,
}));
const target = history[1];
const messages = [{ id: "m1", role: "user", content: "执行测试任务", createdAt }];
const events = [{
  id: "e1", runId: "r1", projectId: "p", conversationId: current.id, type: "error", createdAt,
  payload: { message: "执行出错，错误详情。\n".repeat(30) },
}];
const project = {
  id: "p", name: "弹窗回归", runner: "local", environment: "windows", localRunner: true,
  fullPath: "fixture", pathDisplay: "fixture", claudeReady: true, agentReady: true,
};
const activeConversationByPage = new WeakMap();

async function mockAPI(route) {
  const { pathname, searchParams } = new URL(route.request().url());
  const conversationRoute = /^\/api\/conversations\/([^/]+)(\/activate)?$/.exec(pathname);
  const page = route.request().frame().page();
  const activeID = activeConversationByPage.get(page) ?? current.id;
  let data;
  if (pathname === "/api/projects/p") {
    data = project;
  } else if (pathname === "/api/projects/p/conversations") {
    data = { items: [current, ...history].map((item) => ({ ...item, isCurrent: item.id === activeID })), nextCursor: "" };
  } else if (conversationRoute) {
    const conversation = [current, ...history].find(({ id }) => id === conversationRoute[1]);
    if (!conversation) return route.fulfill({ status: 404, json: { error: "会话不存在" } });
    const hasError = conversation === current;
    if (conversationRoute[2]) {
      if (activeConversationByPage.has(page)) activeConversationByPage.set(page, conversation.id);
      data = { ...conversation, isCurrent: true };
    } else {
      data = { conversation: { ...conversation, isCurrent: conversation.id === activeID },
        messages: hasError ? messages : [], events: hasError ? events : [],
        activeRunId: null, hasMore: false, hasMoreMessages: false, nextCursor: "" };
    }
  } else if (pathname.endsWith("/usage")) {
    data = { conversationId: pathname.split("/").at(-2), available: true, context: { model: "" }, session: { taskCount: 0 } };
  } else if (pathname.endsWith("/commands")) {
    data = { commands: [], authoritative: false, customAllowed: true };
  } else if (pathname.endsWith("/plugins")) {
    data = { plugins: [], note: "" };
  } else if (pathname.endsWith("/skills")) {
    const skill = { name: "fixture-skill", description: "Fixture skill", agent: current.agentId, source: "project", env: "windows" };
    data = searchParams.get("view") === "plugins"
      ? { status: "partial", skills: [
        { ...skill, source: "plugin", description: "Shadowed fixture skill" },
        { ...skill, source: "plugin", name: "fixture-plugin-skill" },
      ] }
      : { status: "complete", skills: [skill] };
  } else if (pathname.endsWith("/models")) {
    data = { models: [] };
  } else if (pathname.endsWith("/checkpoints")) {
    data = { checkpoints: [] };
  } else if (pathname.endsWith("/activity")) {
    data = { conversations: [], missingConversationIds: [] };
  } else if (/\/(shortcuts|input-history|tasks|statuses|workspaces|skills|notifications)(\/|$)/.test(pathname)) {
    data = [];
  } else {
    return route.fulfill({ status: 404, json: { error: "未模拟的辅助接口" } });
  }
  await route.fulfill({ json: data });
}

async function verifyTimelineReplay(browser, base) {
  const page = await browser.newPage({ serviceWorkers: "block" });
  page.setDefaultTimeout(10_000);
  const readCurrent = (url) => url.pathname === "/api/conversations/current";
  const isOlderRead = (url) => readCurrent(url) && url.searchParams.has("cursor");
  const releaseOlderRead = Promise.withResolvers();
  const socketReady = Promise.withResolvers();
  let socket;
  let version = 1;
  const anchor = { id: "anchor", role: "user", content: "回退保留的消息", createdAt };
  const old = { id: "old", role: "user", content: "较早的历史消息", createdAt: "2026-11-21T01:59:00Z" };
  const reply = { id: "reply", runId: "run", role: "assistant", content: "只显示一次的回复", createdAt: "2026-11-21T02:01:00Z" };
  const missed = { id: "missed", role: "user", content: "断线期间持久化的消息", createdAt: "2026-11-21T02:02:00Z" };
  const rewindMarker = { id: "after-rewind", role: "user", content: "回退后的新消息", createdAt: "2026-11-21T02:04:00Z" };
  const cursors = [];

  try {
    await page.routeWebSocket((url) => url.pathname === "/ws/conversations/current", (connection) => {
      socket = connection;
      socketReady.resolve();
    });
    await page.route("**/api/**", mockAPI);
    await page.route(readCurrent, async (route) => {
      const { searchParams } = new URL(route.request().url());
      const result = { conversation: current, messages: [anchor], events: [], activeRunId: null,
        historyVersion: String(version), hasMore: true, hasMoreMessages: true, nextCursor: "older-1" };
      const cursor = searchParams.get("cursor");
      if (cursor) {
        cursors.push(cursor);
        if (cursor === "older-1") return route.fulfill({ json: { ...result, messages: [old], nextCursor: "older-2" } });
        await releaseOlderRead.promise;
        return route.fulfill({ json: { ...result, messages: [{ ...reply, id: "late", content: "已作废的分页回包" }] } }).catch(() => {});
      }
      if (version === 2) result.messages.push(reply, missed);
      if (version === 3) Object.assign(result, {
        messages: [anchor, rewindMarker], messagesCutoff: anchor.createdAt, messagesVisibleAfter: "2026-11-21T02:03:00Z",
        hasMore: false, hasMoreMessages: false, nextCursor: "",
      });
      return route.fulfill({ json: result });
    });

    await page.goto(`${base}/projects/p/conversations/current`);
    await page.getByText(anchor.content, { exact: true }).waitFor();
    const earlier = page.getByRole("button", { name: "加载更早记录" });
    await earlier.click();
    await page.getByText(old.content, { exact: true }).waitFor();

    const visibleReply = page.getByText(reply.content, { exact: true });
    await Promise.race([socketReady.promise, page.waitForTimeout(5_000).then(() => { throw new Error("会话实时连接未建立"); })]);
    socket.send(JSON.stringify({ id: "temporary", type: "assistant", runId: reply.runId, createdAt: reply.createdAt,
      payload: { message: { content: reply.content } } }));
    await visibleReply.waitFor();
    socket.send(JSON.stringify({ id: "canonical", type: "assistant.message", runId: reply.runId, createdAt: reply.createdAt,
      payload: reply }));
    version = 2;
    socket.close({ code: 1012 });
    await page.getByText(missed.content, { exact: true }).waitFor();
    assert.equal(await visibleReply.count(), 1);

    const pendingRead = page.waitForRequest((request) => isOlderRead(new URL(request.url())));
    await earlier.click();
    await pendingRead;
    assert.deepEqual(cursors, ["older-1", "older-2"], "重连读取最新页后仍要从上一页游标继续");

    const abortedRead = page.waitForEvent("requestfailed", {
      predicate: (request) => new URL(request.url()).searchParams.get("cursor") === "older-2",
    });
    version = 3;
    socket.close({ code: 1012 });
    await page.getByText(rewindMarker.content, { exact: true }).waitFor();
    await abortedRead;
    releaseOlderRead.resolve();
    assert.equal(await visibleReply.count(), 0);
    assert.equal(await page.getByText("已作废的分页回包", { exact: true }).count(), 0);
    assert.equal(await earlier.count(), 0);
    await page.getByText(anchor.content, { exact: true }).waitFor();
    console.log("通过时间线回归：重连去重、分页游标保留、回退取消旧分页。");
  } finally {
    releaseOlderRead.resolve();
    await page.close();
  }
}

async function verifyModelCatalogRequests(browser, base) {
  const page = await browser.newPage({ serviceWorkers: "block" });
  page.setDefaultTimeout(15_000);
  activeConversationByPage.set(page, current.id);
  await page.addInitScript(({ currentID, targetID }) => {
    sessionStorage.setItem("milevia.conversation-tabs.v1:p", JSON.stringify({
      openConversationIds: [currentID, targetID], activeConversationId: currentID,
      readPositions: {}, latestPositions: {}, unreadConversationIds: [],
    }));
  }, { currentID: current.id, targetID: target.id });
  const initial = Promise.withResolvers();
  const refresh = Promise.withResolvers();
  const currentCatalog = (url) => url.pathname === `/api/conversations/${current.id}/models`;
  let currentReads = 0;
  let refreshing = false;
  try {
    await page.route("**/api/**", mockAPI);
    await page.route(currentCatalog, async (route) => {
      currentReads += 1;
      if (refreshing) {
        await refresh.promise;
        await route.fulfill({ json: { effective: "stale-model", models: [] } }).catch(() => {});
        return;
      }
      await initial.promise;
      await route.fulfill({ json: { effective: "current-model", models: [{ id: "current-model" }] } });
    });
    await page.route((url) => url.pathname === `/api/conversations/${target.id}/models`, (route) =>
      route.fulfill({ json: { effective: "target-model", models: [{ id: "target-model" }] } }));

    const prefetchStarted = page.waitForRequest((request) => currentCatalog(new URL(request.url())));
    await page.goto(`${base}/projects/p/conversations/${current.id}`);
    await prefetchStarted;
    const trigger = page.locator(".composer-model-trigger");
    const menu = page.getByRole("dialog", { name: /选择.*模型/ });
    await trigger.click();
    await menu.getByText("正在读取可用模型…").waitFor();
    initial.resolve();
    await menu.getByRole("button", { name: "current-model", exact: true }).waitFor();
    assert.equal(currentReads, 1, "预取和打开菜单应当共享一次目录请求");

    await menu.getByRole("button", { name: "关闭", exact: true }).click();
    refreshing = true;
    const refreshStarted = page.waitForRequest((request) => currentCatalog(new URL(request.url())));
    await trigger.click();
    await refreshStarted;
    const aborted = page.waitForEvent("requestfailed", {
      predicate: (request) => currentCatalog(new URL(request.url())),
    });
    await page.getByRole("button", { name: "会话历史", exact: true }).click();
    await page.getByRole("dialog", { name: "会话历史" }).getByRole("button", { name: new RegExp(`^${target.title} `) }).click();
    await page.waitForURL(`${base}/projects/p/conversations/${target.id}`);
    await aborted;
    refresh.resolve();
    await trigger.getByText("target-model", { exact: true }).waitFor();
    assert.equal(await menu.count(), 0);
  } finally {
    initial.resolve();
    refresh.resolve();
    await page.close();
  }
  console.log("通过模型目录回归：预取与打开共用请求，切换会话取消旧请求");
}

async function verifyLiveContext(browser, base) {
  const page = await browser.newPage();
  page.setDefaultTimeout(15_000);
  const summaryReady = Promise.withResolvers();
  const detailReady = Promise.withResolvers();
  const socketReady = Promise.withResolvers();
  let usageConversationId = current.id;
  let context = { runId: "r1", status: "running", contextInputTokens: 0, contextWindow: 100000, startedAt: createdAt };
  try {
    await page.routeWebSocket((url) => url.pathname === "/ws/conversations/current", (socket) => socketReady.resolve(socket));
    await page.route("**/api/**", mockAPI);
    await page.route((url) => url.pathname === "/api/conversations/current", (route) => route.fulfill({
      json: { conversation: { ...current, status: "running" }, messages, events: [], activeRunId: "r1" },
    }));
    const isUsage = (url) => url.pathname === "/api/conversations/current/usage";
    const isSummary = (url) => url.searchParams.get("summaryOnly") === "true";
    await page.route(isUsage, async (route) => {
      const summary = isSummary(new URL(route.request().url()));
      await (summary ? summaryReady.promise : detailReady.promise);
      await route.fulfill({ json: {
        conversationId: usageConversationId, available: true, context, currentRun: context,
        previousContext: context.contextInputTokens ? undefined : { contextInputTokens: 50000, contextWindow: 200000, recordedAt: createdAt },
        session: summary ? { taskCount: 2 } : { taskCount: 2, inputTokens: 50000, outputTokens: 0, cacheReadTokens: 0, cacheCreationTokens: 0, estimatedCostUsd: 0 },
      } });
    });
    const summaryStarted = page.waitForRequest((request) => {
      const url = new URL(request.url());
      return isUsage(url) && isSummary(url);
    }, { timeout: 120_000 });
    await Promise.all([
      summaryStarted,
      page.goto(base + "/projects/p/conversations/current", { waitUntil: "domcontentloaded", timeout: 120_000 }),
    ]);
    const readout = page.getByRole("link", { name: /^使用状态/ });
    summaryReady.resolve();
    await readout.getByText("50k / 200k（25%）", { exact: true }).waitFor();
    await readout.getByText("上次上下文", { exact: true }).waitFor();
    assert.equal(await readout.locator("time").getAttribute("datetime"), createdAt);
    await page.setViewportSize({ width: 390, height: 844 });
    assert.ok(await readout.isVisible());
    assert.ok(await readout.evaluate((el) => el.getBoundingClientRect().right <= innerWidth));
    await readout.click();
    const dialog = page.getByRole("dialog", { name: "使用状态" });
    await dialog.waitFor();
    await dialog.getByText("最近一次读数", { exact: true }).waitFor();
    await dialog.getByText("50k / 200k", { exact: true }).waitFor();
    assert.equal(await dialog.getByText("会话累计 tokens").count(), 0);

    detailReady.resolve();
    await dialog.getByText("会话累计 tokens").waitFor();
    context = { ...context, contextInputTokens: 71000 };
    await Promise.all([
      socketReady.promise.then((socket) => socket.send(JSON.stringify({
        id: "usage-live", type: "usage.updated", conversationId: current.id, runId: context.runId, createdAt, payload: {},
      }))),
      dialog.getByText("71k / 100k", { exact: true }).waitFor(),
    ]);
    await page.locator(".composer-usage-open").getByText("71k / 100k（71%）", { exact: true }).waitFor();
    assert.equal(await dialog.getByText("最近一次读数", { exact: true }).count(), 0);
    usageConversationId = "other";
    const socket = await socketReady.promise;
    socket.send(JSON.stringify({ id: "usage-mismatch", type: "usage.updated", conversationId: current.id, runId: context.runId, createdAt, payload: {} }));
    const retry = dialog.getByRole("button", { name: "重试" });
    await retry.waitFor();
    await dialog.getByText("71k / 100k", { exact: true }).waitFor();
    usageConversationId = current.id;
    context = { ...context, contextInputTokens: 82000 };
    await retry.click();
    await dialog.getByText("82k / 100k", { exact: true }).waitFor();
    console.log("通过上下文用量回归，覆盖底栏常驻读数、窄屏、打开详情和实时更新");
  } finally {
    summaryReady.resolve();
    detailReady.resolve();
    await page.close();
  }
}

async function verifyPromptOptimizationUndoLifetime(browser, base) {
  const page = await browser.newPage({ serviceWorkers: "block" });
  page.setDefaultTimeout(8_000);
  try {
    await page.route("**/api/**", mockAPI);
    const original = "检查登录流程";
    const optimized = "检查登录流程并总结发现的问题。";
    let calls = 0;
    await page.route("**/prompt-optimization", (route) => {
      calls += 1;
      return route.fulfill({ json: { text: optimized } });
    });
    await page.goto(`${base}/projects/p/conversations/${current.id}`);
    const composer = page.locator(".composer-edit");
    const optimize = page.getByRole("button", { name: "优化提示词", exact: true });
    const undo = page.getByRole("button", { name: "恢复原文", exact: true });
    await page.locator(".error-card").waitFor();
    await composer.fill(original);
    await optimize.click();
    await undo.waitFor();
    assert.equal(await composer.textContent(), optimized);
    await composer.fill("开始另一份草稿");
    await undo.waitFor({ state: "hidden" });
    await composer.fill(optimized);
    assert.equal(await undo.count(), 0);

    await composer.dispatchEvent("compositionstart", { data: "" });
    await optimize.click();
    assert.equal(calls, 1);
    assert.equal(await composer.textContent(), optimized);
    await composer.dispatchEvent("compositionend", { data: "" });
  } finally {
    await page.close();
  }
  console.log("Prompt optimization undo lifetime passed");
}

async function verifyUnsavedFileNavigation(browser, base) {
  const page = await browser.newPage();
  page.setDefaultTimeout(15_000);
  try {
    await page.route("**/api/**", mockAPI);
    await page.route("**/api/projects/p/fs/**", (route) => {
      const action = new URL(route.request().url()).pathname.split("/").at(-1);
      const stat = { name: "draft.txt", path: "draft.txt", isDir: false, size: 4, isText: true, mimeType: "text/plain" };
      return route.fulfill({ json: action === "tree" ? { workspaceId: "workspace-a", entries: [stat] }
        : action === "stat" ? stat : { content: "text", stat, version: "v1" } });
    });
    await page.goto(base + "/projects/p/conversations/current", { waitUntil: "domcontentloaded", timeout: 60_000 });
    await page.waitForFunction(() => typeof window.__mileviaNavigate === "function");
    await page.evaluate(() => window.__mileviaNavigate("/projects/p/files"));
    await page.getByText("draft.txt", { exact: true }).first().click();
    await page.getByRole("button", { name: "编辑", exact: true }).click();
    const editor = page.locator(".file-editor .cm-content");
    await editor.fill("保留草稿");
    await page.locator(".file-tab-dirty").waitFor();
    const dialog = page.getByRole("dialog", { name: "放弃未保存的更改？" });
    for (const leave of [
      () => page.evaluate(() => window.__mileviaNavigate("/projects/p/conversations/current")),
      () => page.evaluate(() => history.back()),
      () => page.locator(".back-projects").click(),
    ]) {
      await leave();
      await dialog.getByRole("button", { name: "取消" }).click();
      await dialog.waitFor({ state: "hidden" });
      assert.equal(new URL(page.url()).pathname, "/projects/p/files");
      assert.equal(await editor.textContent(), "保留草稿");
    }
    await page.evaluate(() => history.back());
    await dialog.getByRole("button", { name: "放弃更改" }).click();
    await page.waitForURL("**/projects/p/conversations/current");
    console.log("通过未保存文件离开保护，覆盖托盘跳转、后退、项目导航、取消与放弃");
  } finally {
    await page.close();
  }
}

async function verifyHistory(browser, base, viewport) {
  const page = await browser.newPage({ viewport });
  const pageErrors = [];
  page.on("pageerror", (error) => pageErrors.push(error.message));
  page.setDefaultTimeout(10_000);
  const pluginResponse = Promise.withResolvers();
  let pluginsRequested = false;
  let pluginSkillReads = 0;
  const pluginSkillsRequested = Promise.withResolvers();
  let branchStateReads = 0;
  let branchSwitches = 0;
  let activeWorkspace = "first";
  try {
    await page.routeWebSocket("**/*", (socket) => socket.close());
    await page.route("**/api/**", mockAPI);
    await page.route("**/api/projects/p/git/**", async (route) => {
      const { pathname, searchParams } = new URL(route.request().url());
      const overview = searchParams.get("view") === "overview";
      if (!overview && searchParams.get("workspaceId") !== activeWorkspace) {
        await route.fulfill({ status: 409, json: { error: "工作区已切换，请刷新分支状态后重试。" } });
        return;
      }
      if (pathname.endsWith("/summary")) {
        if (!overview) branchStateReads++;
        await route.fulfill({ json: {
          head: { branch: "main", oid: "abcdef0", ahead: 0, behind: 0 },
          workspaceId: activeWorkspace,
          worktree: {}, changes: [], stateToken: overview ? "" : `token-${activeWorkspace}`,
        } });
      } else if (pathname.endsWith("/branches")) {
        await route.fulfill({ json: [{ name: "main", current: true }, { name: "feature", current: false }] });
      } else if (pathname.endsWith("/switch")) {
        branchSwitches++;
        assert.equal(searchParams.get("conversationId"), current.id);
        assert.deepEqual(route.request().postDataJSON(), { branch: "feature", remote: false, stateToken: `token-${activeWorkspace}` });
        await route.fulfill({ json: { status: "succeeded" } });
      } else {
        await route.fallback();
      }
    });
    await page.route((url) => url.pathname === "/api/projects/p/plugins" ||
      (url.pathname === "/api/projects/p/skills" && url.searchParams.get("view") === "plugins"), async (route) => {
      if (new URL(route.request().url()).pathname.endsWith("/skills")) {
        pluginSkillsRequested.resolve();
        if (++pluginSkillReads === 1) {
          await route.fulfill({ json: { status: "failed", skills: [] } });
          return;
        }
      } else {
        pluginsRequested = true;
      }
      await pluginResponse.promise;
      await route.fallback();
    });
    const conversationURL = `${base}/projects/p/conversations`;
    await page.goto(`${conversationURL}/${current.id}`);
    const errorCard = page.locator(".error-card");
    await errorCard.hover();
    await page.locator(".skill-block .quick-block-count").filter({ hasText: /^1$/ }).waitFor({ state: "attached" });
    const pluginSkillsPending = await Promise.race([
      pluginSkillsRequested.promise.then(() => true),
      page.waitForTimeout(2_000).then(() => false),
    ]);
    assert.ok(pluginSkillsPending, "普通技能应在插件技能请求挂起时可见");
    assert.ok(pluginsRequested, "插件请求应在技能显示时仍处于等待状态");
    pluginResponse.resolve();
    await page.locator(".skill-block .quick-block-count").filter({ hasText: /^2$/ }).waitFor({ state: "attached" });
    assert.equal(pluginSkillReads, 2, "插件目录就绪后只补查一次");
    await page.getByText("部分插件技能未能读取。").waitFor({ state: "attached" });
    assert.equal(await page.locator(".skill-block .skill-tag").filter({ hasText: /^fixture-skill$/ }).getAttribute("data-tooltip-desc"), "Fixture skill");

    // 长错误有独立滚动区。模拟剪贴板延迟，验证连点只写入一次且包含全部行。
    await page.evaluate(() => {
      window.errorWrites = [];
      Object.defineProperty(navigator, "clipboard", { configurable: true, value: {
        writeText(text) {
          window.errorWrites.push(text);
          return new Promise(resolve => { window.finishErrorCopy = resolve; });
        },
      } });
    });
    const copyError = errorCard.getByRole("button", { name: "复制错误" });
    await copyError.dblclick();
    assert.deepEqual(await page.evaluate(() => window.errorWrites), [events[0].payload.message.trim()]);
    await page.evaluate(() => window.finishErrorCopy());
    await errorCard.getByRole("button", { name: "复制成功" }).waitFor();
    await copyError.waitFor();
    await page.evaluate(() => { delete navigator.clipboard; });

    if (viewport.width === 1280) {
      await page.getByRole("button", { name: "main", exact: true }).click();
      assert.equal(branchStateReads, 0, "打开分支列表无需读取完整工作区令牌");
      await page.getByRole("button", { name: "feature", exact: true }).click();
      const confirmSwitch = page.getByRole("dialog", { name: "切换分支" });
      await confirmSwitch.waitFor();
      assert.equal(branchStateReads, 1);
      assert.equal(branchSwitches, 0);
      await confirmSwitch.getByRole("button", { name: "切换分支", exact: true }).click();
      await confirmSwitch.waitFor({ state: "hidden" });
      assert.equal(branchSwitches, 1);

      const branchButton = page.getByRole("button", { name: "main", exact: true });
      const feature = page.getByRole("button", { name: "feature", exact: true });
      const retry = page.getByRole("button", { name: "读取失败", exact: true });
      await branchButton.click();
      await feature.waitFor();
      activeWorkspace = "second";
      await feature.click();
      await retry.waitFor();
      assert.equal(await confirmSwitch.count(), 0);
      assert.equal(branchSwitches, 1);
      await retry.click();

      await branchButton.click();
      await feature.click();
      await confirmSwitch.waitFor();
      activeWorkspace = "third";
      await confirmSwitch.getByRole("button", { name: "切换分支", exact: true }).click();
      await retry.waitFor();
      assert.equal(branchSwitches, 1);
      await errorCard.hover();
    }

    const openHistory = page.getByRole("button", { name: "会话历史", exact: true });
    const dialog = page.getByRole("dialog", { name: "会话历史" });
    await openHistory.click();
    const historyRow = dialog.getByRole("button", { name: new RegExp(`^${target.title} `) });
    await historyRow.scrollIntoViewIfNeeded();
    const point = await historyRow.evaluate((row) => {
      // 只检测错误卡和可见历史条目的交集，避免点到条目未被遮挡的一侧。
      const button = row.getBoundingClientRect();
      const card = document.querySelector(".error-card").getBoundingClientRect();
      const list = row.closest(".history-list").getBoundingClientRect();
      const left = Math.max(button.left, card.left, list.left, 0);
      const top = Math.max(button.top, card.top, list.top, 0);
      const right = Math.min(button.right, card.right, list.right, innerWidth);
      const bottom = Math.min(button.bottom, card.bottom, list.bottom, innerHeight);
      if (right <= left || bottom <= top) return null;
      const x = (left + right) / 2;
      const y = (top + bottom) / 2;
      return { x, y, hitsHistory: row.contains(document.elementFromPoint(x, y)) };
    });
    assert.ok(point, "测试中的会话历史条目应与执行错误卡片实际重叠");
    assert.ok(point.hitsHistory, "执行错误卡片拦截了会话历史条目的点击");
    await page.mouse.click(point.x, point.y);
    await page.waitForURL(`${conversationURL}/${target.id}`);
    await dialog.waitFor({ state: "hidden" });

    await page.goto(`${conversationURL}/${current.id}`);
    await errorCard.waitFor();
    await openHistory.click();
    await dialog.getByRole("button", { name: "关闭", exact: true }).first().click();
    await dialog.waitFor({ state: "hidden" });
    assert.deepEqual(pageErrors, []);
    console.log(`通过 ${viewport.width}×${viewport.height}：点击重叠区域可切换会话，历史弹窗可关闭`);
  } finally {
    pluginResponse.resolve();
    await page.close();
  }
}

async function verifyConversationTabStatus(browser, base) {
  const page = await browser.newPage({ viewport: { width: 1440, height: 900 }, serviceWorkers: "block" });
  page.setDefaultTimeout(5000);
  const tabs = [current, history[0], history[1]];
  const sockets = new Set();
  const reconnected = Promise.withResolvers();
  let reconnecting = false;
  let pausedSummary;
  const pauseNextSummary = () => {
    const started = Promise.withResolvers();
    const release = Promise.withResolvers();
    pausedSummary = { started, release };
    const received = Promise.race([started.promise, page.waitForTimeout(3000).then(() => { throw new Error("后台标签未实时刷新"); })]);
    return { started: received, release: release.resolve };
  };
  let activePhase = "running";
  let phase = "waiting_approval";
  let reply;
  let repliedWhileWaiting = false;
  const replySocket = Promise.withResolvers();
  try {
    await page.addInitScript((ids) => {
      if (sessionStorage.getItem("milevia.conversation-tabs.v1:p")) return;
      sessionStorage.setItem("milevia.conversation-tabs.v1:p", JSON.stringify({ openConversationIds: ids, activeConversationId: ids[0] }));
    }, tabs.map((tab) => tab.id));
    await page.routeWebSocket("**/ws/events", (ws) => {
      sockets.add(ws);
      ws.onClose(() => sockets.delete(ws));
      if (reconnecting) reconnected.resolve(ws);
    });
    const approvalSockets = new Set();
    const holdReconnect = Promise.withResolvers();
    const confirmedHistory = "已同步审批记录";
    const resolvedSnapshot = Promise.withResolvers();
    const reconnectApproval = Promise.withResolvers();
    const openedApproval = Promise.withResolvers();
    let approvalResolved = false;
    await page.routeWebSocket(`**/ws/conversations/${tabs[1].id}`, (ws) => {
      approvalSockets.add(ws);
      ws.onClose(() => approvalSockets.delete(ws));
      if (approvalResolved) reconnectApproval.resolve(ws);
      else openedApproval.resolve();
    });
    await page.routeWebSocket(`**/ws/conversations/${tabs[2].id}`, (ws) => replySocket.resolve(ws));
    await page.route("**/api/**", mockAPI);
    await page.route((url) => url.pathname === `/api/conversations/${tabs[2].id}`, (route) => route.fulfill({ json: {
      conversation: tabs[2], messages: reply ? [{ ...reply, runId: "reply-run", role: "assistant", content: "后台会话的新回复" }] : [], events: [],
    } }));
    await page.route("**/api/projects/p/conversations/activity", async (route) => {
      const { summaryOnly, cursors } = route.request().postDataJSON();
      assert.equal(summaryOnly, true);
      const conversations = cursors.map(({ conversationId, after }) => {
        const tab = tabs.find((item) => item.id === conversationId);
        const summary = { title: tab.title, agentId: tab.agentId, phase: activePhase, queuedCount: 0 };
        if (tab === tabs[1]) Object.assign(summary, { phase, queuedCount: 1 });
        if (tab === tabs[2]) Object.assign(summary, { phase: repliedWhileWaiting ? "waiting_approval" : "completed", latestReply: reply, hasUnreadReply: !!reply && after?.id !== reply.id });
        return { conversationId, summary };
      });
      if (pausedSummary) {
        const paused = pausedSummary;
        pausedSummary = undefined;
        paused.started.resolve();
        await paused.release.promise;
      }
      return route.fulfill({ json: { conversations, missingConversationIds: [] } });
    });
    await page.goto(base + "/projects/p/conversations/current");
    const status = (index) => page.locator(`#conversation-tab-${tabs[index].id} .conversation-tab-state`);
    await status(1).filter({ hasText: "待审批" }).waitFor();
    assert.match(await status(0).innerText(), /运行中/);
    assert.match(await status(2).innerText(), /已完成/);
    assert.equal(await page.locator(".conversation-tab-unread").count(), 0);
    assert.ok(sockets.size > 0);
    const invalidate = (index = 1, type = "conversation-activity") => {
      for (const ws of sockets) ws.send(JSON.stringify({ type, conversationId: tabs[index].id }));
    };
    await status(1).evaluate((node) => {
      window.seenTabLabels = [];
      new MutationObserver(() => window.seenTabLabels.push(node.textContent)).observe(node, { childList: true, subtree: true, characterData: true });
    });
    const stale = pauseNextSummary();
    phase = "completed";
    invalidate();
    await stale.started;
    phase = "waiting_answer";
    reply = { createdAt, id: "new-reply" };
    invalidate();
    await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
    stale.release();
    await status(1).filter({ hasText: "待回答" }).waitFor();
    await page.locator(`#conversation-tab-${tabs[2].id} .conversation-tab-unread`).waitFor();
    assert.doesNotMatch(await page.evaluate(() => window.seenTabLabels.join(",")), /已完成/, "旧响应不能短暂覆盖待处理状态");
    assert.match(await status(1).locator("xpath=ancestor::button").getAttribute("aria-label"), /待回答.*1/);

    const first = pauseNextSummary();
    activePhase = "finalizing";
    invalidate(0);
    await first.started;
    const second = pauseNextSummary();
    phase = "running";
    invalidate(1);
    await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
    first.release();
    try {
      await second.started;
      await status(0).filter({ hasText: "收尾中" }).waitFor();
      assert.match(await status(1).innerText(), /待回答/);
    } finally {
      second.release();
    }
    const phaseUpdate = pauseNextSummary();
    phase = "finalizing";
    invalidate();
    await phaseUpdate.started;
    const replyUpdate = pauseNextSummary();
    invalidate(1, "conversation-reply");
    await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
    phaseUpdate.release();
    try {
      await replyUpdate.started;
      await status(1).filter({ hasText: "收尾中" }).waitFor();
    } finally {
      replyUpdate.release();
    }

    for (const [next, label] of [["running", "运行中"], ["finalizing", "收尾中"], ["failed", "执行失败"]]) {
      phase = next;
      invalidate();
      await status(1).filter({ hasText: label }).waitFor();
    }
    assert.equal(await page.locator(".conversation-tab-unread").count(), 1);
    await page.setViewportSize({ width: 900, height: 720 });
    assert.equal(await page.locator(".conversation-tab-state").evaluateAll((nodes) => nodes.every((node) =>
      node.scrollWidth <= node.clientWidth && node.getBoundingClientRect().right <= node.closest("button").getBoundingClientRect().right)), true);
    await page.setViewportSize({ width: 1440, height: 900 });
    await page.reload();
    await status(1).filter({ hasText: "执行失败" }).waitFor();
    assert.equal(await page.locator(".conversation-tab-unread").count(), 1);
    await status(2).click();
    await page.getByText("后台会话的新回复", { exact: true }).first().waitFor();
    await page.locator(".conversation-tab-unread").waitFor({ state: "detached" });
    assert.match(await status(1).innerText(), /执行失败/);

    // 待审批时自动跟随会暂停。回复已渲染，但用户还停在原来的底部。
    const activeSocket = await replySocket.promise;
    const sendToActive = (id, type, payload, timestamp = createdAt) => activeSocket.send(JSON.stringify({
      id, type, runId: "reply-run", createdAt: timestamp, payload,
    }));
    sendToActive("tool", "assistant", { message: { content: [
      { type: "tool_use", id: "tool-echo", name: "Bash", input: { command: "echo test" } },
    ] } });
    sendToActive("approve", "approval.pending", { approvalId: "approval-echo", toolName: "Bash", status: "pending", toolInput: { command: "echo test" } });
    await page.locator(".approval-banner").waitFor();
    const timeline = page.locator(".timeline");
    await timeline.evaluate((node) => { node.scrollTop = node.scrollHeight; });
    await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
    reply = { createdAt: "2026-11-21T02:00:01Z", id: "long-reply" };
    sendToActive("reply-event", "assistant.message", { ...reply, content: "审批期间的长回复\n\n" + "尚未查看这一段\n\n".repeat(140) }, reply.createdAt);
    await timeline.getByText("审批期间的长回复", { exact: true }).waitFor();
    const scroll = await timeline.evaluate((node) => ({ height: node.clientHeight, content: node.scrollHeight, offset: node.scrollTop, browserWidth: window.innerWidth }));
    assert.ok(scroll.content - scroll.offset - scroll.height > 64, JSON.stringify(scroll));
    repliedWhileWaiting = true;
    invalidate(2);
    await status(2).filter({ hasText: "待审批" }).waitFor();
    await page.locator(".conversation-tab-unread").waitFor();
    await page.getByRole("button", { name: "回到底部", exact: true }).click();
    await page.locator(".conversation-tab-unread").waitFor({ state: "detached" });

    reconnecting = true;
    phase = "stopped";
    for (const ws of sockets) ws.close();
    const ws = await Promise.race([reconnected.promise, page.waitForTimeout(3000).then(() => { throw new Error("状态连接未重连"); })]);
    ws.send(JSON.stringify({ type: "all" }));
    await status(1).filter({ hasText: "已停止" }).waitFor();

    // 模拟审批原始事件已被后续输出挤出首屏，详情通过独立字段返回仍能处理的审批。
    const pendingApproval = {
      id: "old-mcp-event", runId: "mcp-run", type: "approval.pending", createdAt,
      payload: { approvalId: "old-mcp", toolName: "mcp__example__status", toolUseId: "mcp-status", toolInput: null },
    };

    await page.route((url) => url.pathname === `/api/conversations/${tabs[1].id}`, async (route) => {
      const url = new URL(route.request().url());
      const older = url.searchParams.has("cursor");
      if (approvalResolved && url.searchParams.has("historyVersion")) {
        resolvedSnapshot.resolve();
        await holdReconnect.promise;
      }
      await route.fulfill({ json: {
        conversation: tabs[1], activeRunId: "mcp-run", messages: !older && approvalResolved ? [
          { id: "history-confirmed", runId: "mcp-run", role: "user", createdAt, content: confirmedHistory },
        ] : [], events: older ? [pendingApproval] : [],
        hasMore: !older, nextCursor: older ? "" : "older-interactions",
        pendingInteractionIds: older ? undefined : approvalResolved ? [] : [pendingApproval.id],
        pendingInteractions: older || approvalResolved ? [] : [pendingApproval],
      } });
    });
    phase = "waiting_approval";
    invalidate(1);
    await status(1).filter({ hasText: "待审批" }).waitFor();
    await status(1).click();
    await page.locator(".approval-banner").getByRole("button", { name: "允许执行" }).waitFor();
    await Promise.race([openedApproval.promise, page.waitForTimeout(3000).then(() => { throw new Error("审批会话未建立连接"); })]);
    // 其他窗口审批完成后，又有大量新日志。重连的历史首屏既没有 pending，也没有 allow。
    approvalResolved = true;
    phase = "running";
    invalidate(1);
    // 不在客户端注入旧审批的 allow：保持旧 pending 留在前端缓存，覆盖真实丢帧场景。
    for (const ws of approvalSockets) ws.close();
    const approvalWS = await Promise.race([reconnectApproval.promise, page.waitForTimeout(3000).then(() => { throw new Error("审批页面未重连"); })]);
    await status(1).filter({ hasText: "运行中" }).waitFor();
    await Promise.race([resolvedSnapshot.promise, page.waitForTimeout(3000).then(() => { throw new Error("重连未补拉会话"); })]);
    // HTTP 已经取到旧快照，实时通道先送来一条新的审批。快照不能抹去这条请求。
    const liveCommand = { id: "in-flight", type: "approval.pending", runId: "mcp-run", conversationId: tabs[1].id, createdAt, payload: {
      approvalId: "in-flight", status: "pending", toolName: "Bash", toolInput: { command: "echo during-reload" },
    } };
    const liveBanner = page.locator(".approval-banner").filter({ hasText: "echo during-reload" });
    for (const ws of approvalSockets) ws.send(JSON.stringify(liveCommand));
    try {
      await liveBanner.waitFor();
    } catch (error) {
      console.error("审批复测", await page.locator(".approval-banner, .ask-card").allInnerTexts(), approvalSockets.size);
      throw error;
    } finally {
      holdReconnect.resolve();
    }
    await page.locator(".timeline").getByText(confirmedHistory, { exact: true }).first().waitFor();
    await liveBanner.waitFor();
    assert.equal(await page.locator(".approval-banner").filter({ hasText: "mcp__example__status" }).count(), 0, "其他窗口处理完成的审批不再显示");
    assert.equal(await liveBanner.count(), 1, "重连期间新到达的审批仍然显示");
    for (const ws of approvalSockets) ws.send(JSON.stringify({ ...liveCommand, id: "decided", type: "approval.deny", payload: { ...liveCommand.payload, status: "deny" } }));
    await page.locator(".approval-banner").waitFor({ state: "detached" });
    await page.locator(".load-earlier-history").click();
    await page.locator(".load-earlier-history").waitFor({ state: "detached" });
    assert.equal(await page.locator(".approval-banner").count(), 0, "旧分页不能恢复已裁决的审批");
    for (const ws of approvalSockets) ws.send(JSON.stringify({ ...pendingApproval, id: "new-approval", payload: { ...pendingApproval.payload, approvalId: "live-mcp" } }));
    await page.locator(".approval-banner").getByRole("button", { name: "允许执行" }).waitFor();
    await page.locator(".approval-banner").getByRole("button", { name: "允许执行" }).click({ trial: true });
    console.log("通过多会话标签、未读、审批补回、单标签快照失效及重连验证");
  } finally {
    await page.close();
  }
}

async function verifyIndependentWorkspaceLabels(browser, base) {
  const page = await browser.newPage({ serviceWorkers: "block", hasTouch: true });
  page.setDefaultTimeout(10_000);
  const fixtures = [
    { id: current.id, generation: 1 },
    { id: history[0].id, generation: 2 },
    { id: history[1].id, generation: 3 },
  ].map((item) => ({ ...item, started: Promise.withResolvers(), response: Promise.withResolvers(), reads: 0 }));
  const [active, fast, slow] = fixtures;
  const longBranch = "milevia/conversation-current-1/feature/workspace-selector-with-a-long-branch-name";
  const extraWorktrees = Array.from({ length: 12 }, (_, index) => ({
    id: `worktree-${index}`, state: "ready", mode: "isolated_worktree", branch: `feature/worktree-${index}`,
  }));
  let selectedWorkspace = `${active.id}-workspace`;
  try {
    await page.addInitScript(({ activeID, tabIDs }) => {
      sessionStorage.setItem("milevia.conversation-tabs.v1:p", JSON.stringify({
        openConversationIds: tabIDs, activeConversationId: activeID,
      }));
    }, { activeID: active.id, tabIDs: fixtures.map((item) => item.id) });
    await page.routeWebSocket("**/*", (socket) => socket.close());
    await page.route("**/api/**", mockAPI);
    await page.route("**/api/conversations/*/workspaces", async (route) => {
      const id = new URL(route.request().url()).pathname.split("/")[3];
      const fixture = fixtures.find((item) => item.id === id);
      if (!fixture) return route.fallback();
      fixture.reads++;
      fixture.started.resolve();
      await fixture.response.promise;
      const worktree = {
        id: `${id}-workspace`, active: id !== active.id || selectedWorkspace === `${id}-workspace`,
        state: "ready", mode: "isolated_worktree", generation: fixture.generation,
        branch: id === active.id ? longBranch : `milevia/conversation-${id}-${fixture.generation}`,
      };
      await route.fulfill({ json: {
        items: id === active.id ? [worktree, ...extraWorktrees, { id: "main", active: selectedWorkspace === "main", state: "ready", mode: "project_shared" }] : [worktree],
        capabilities: { canCreateIsolated: true },
      } });
    });
    await page.route(`**/api/conversations/${active.id}/workspaces/*/activate`, async (route) => {
      assert.equal(route.request().method(), "POST");
      selectedWorkspace = new URL(route.request().url()).pathname.split("/").at(-2);
      await route.fulfill({ json: {} });
    });
    await page.goto(`${base}/projects/p/conversations/${active.id}`);
    await page.locator(".error-card").waitFor();
    for (const fixture of fixtures) {
      await fixture.started.promise;
    }

    const label = ({ id }) => page.locator(`#conversation-tab-${id} .conversation-tab-workspace`);
    fast.response.resolve();
    await label(fast).filter({ hasText: /^milevia\/conversation-history-0-2$/ }).waitFor();
    active.response.resolve();
    await label(active).filter({ hasText: longBranch }).waitFor();
    assert.equal(await label(slow).textContent(), "工作区");
    slow.response.resolve();
    await label(slow).filter({ hasText: /^milevia\/conversation-history-1-3$/ }).waitFor();
    assert.deepEqual(fixtures.map((item) => item.reads), [1, 1, 1], "恢复标签时每个工作区只读取一次");
    console.log("通过工作区标签：快速请求先显示，慢请求结束前无需重复查询");

    const picker = page.getByRole("combobox", { name: "会话工作区" });
    const list = page.getByRole("listbox", { name: "会话工作区" });
    const create = page.getByRole("button", { name: "新建隔离 Worktree" });
    await picker.getByText(longBranch, { exact: true }).waitFor();
    const pickerBox = await picker.boundingBox();
    const createBox = await create.boundingBox();
    assert.equal(pickerBox.height, createBox.height);
    assert.equal(pickerBox.y, createBox.y);
    assert.ok(await picker.locator(".custom-select-value").evaluate((element) => element.scrollWidth > element.clientWidth));
    await picker.hover();
    const tooltip = page.getByRole("tooltip").filter({ hasText: longBranch });
    await tooltip.waitFor();
    await picker.getByText("工作区", { exact: true }).click();
    await list.getByRole("option", { name: `${longBranch} Worktree`, exact: true, selected: true }).waitFor();
    await tooltip.waitFor({ state: "hidden" });
    await picker.press("Escape");
    await list.waitFor({ state: "hidden" });
    assert.ok(await picker.evaluate((element) => element === document.activeElement));

    await page.setViewportSize({ width: 390, height: 844 });
    await page.getByRole("button", { name: "操作", exact: true }).click();
    const narrowPickerBox = await picker.boundingBox();
    const narrowCreateBox = await create.boundingBox();
    assert.ok(narrowPickerBox.height >= 44);
    assert.equal(narrowPickerBox.width, narrowCreateBox.width);
    await picker.press("ArrowDown");
    await list.waitFor();
    const listBox = await list.boundingBox();
    assert.ok(listBox.x >= 0 && listBox.x + listBox.width <= 390);

    const row = await list.getByRole("option", { name: "feature/worktree-2 Worktree", exact: true }).boundingBox();
    const x = Math.round(row.x + row.width / 2);
    const y = Math.round(row.y + row.height / 2);
    const cdp = await page.context().newCDPSession(page);
    await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x, y }] });
    for (const offset of [20, 50, 80, 110]) {
      await cdp.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: [{ x, y: y - offset }] });
    }
    await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
    assert.ok(await list.isVisible(), "手指滑动时应保持工作区列表打开");
    await page.waitForFunction(() => document.querySelector(".conversation-workspace-picker .custom-select-options")?.scrollTop > 0);
    assert.equal(selectedWorkspace, `${active.id}-workspace`, "滑动列表不应切换工作区");

    await picker.press("End");
    await picker.press("Enter");
    await picker.getByText("项目主目录", { exact: true }).waitFor();
    await list.waitFor({ state: "hidden" });
    assert.equal(selectedWorkspace, "main");

    await picker.tap();
    await list.getByRole("option", { name: `${longBranch} Worktree`, exact: true }).tap();
    await picker.getByText(longBranch, { exact: true }).waitFor();
    await list.waitFor({ state: "hidden" });
    assert.equal(selectedWorkspace, `${active.id}-workspace`);
    console.log("通过页头工作区：桌面对齐、长分支名、触屏滚动、点按与键盘切换");
  } finally {
    for (const fixture of fixtures) fixture.response.resolve();
    await page.close();
  }
}

async function verifyPageLoadRecovery(browser, base, modulePath, routePath = "/", errorText = "页面加载失败。") {
  const page = await browser.newPage({ serviceWorkers: "block" });
  try {
    await page.route("**/api/**", mockAPI);
    await page.routeWebSocket("**/*", (socket) => socket.close());
    const match = (url) => url.pathname === modulePath;
    await page.route(match, (route) => route.fulfill({ status: 503, body: "Temporary module load failure" }));
    await page.goto(base + routePath);
    await page.getByText(errorText, { exact: true }).waitFor();
    await page.unroute(match);
    await Promise.all([
      page.waitForResponse((response) => match(new URL(response.url())) && response.ok()),
      page.getByRole("button", { name: "重新加载", exact: true }).click(),
    ]);
    await page.getByRole("button", { name: "重新加载", exact: true }).waitFor({ state: "hidden" });
    if (routePath !== "/") await page.locator(".error-card").waitFor();
    console.log(`通过 ${modulePath}：模块加载失败后可重新加载`);
  } finally {
    await page.close();
  }
}

async function verifyRemoteSettingsNavigation(browser, base) {
  const page = await browser.newPage({ serviceWorkers: "block" });
  try {
    await page.route("**/api/**", mockAPI);
    await page.routeWebSocket("**/*", (socket) => socket.close());
    await page.goto(base);
    await page.getByRole("button", { name: "远程控制", exact: true }).click();
    await page.locator(".mobile-home-settings").click();
    await page.waitForURL(base + "/mobile/settings");
    await page.getByRole("heading", { name: "Milevia 设置", exact: true }).waitFor();
    await page.goBack();
    await page.waitForURL(base + "/mobile");
    await page.locator(".mobile-home-settings").waitFor();
    await page.goForward();
    await page.getByRole("button", { name: "返回首页", exact: true }).click();
    await page.waitForURL(base + "/mobile");
    await page.locator(".mobile-home-settings").waitFor();
    await page.goto(base + "/mobile/settings/");
    await page.getByRole("heading", { name: "Milevia 设置", exact: true }).waitFor();
    console.log("通过移动网页设置：从首页进入、前进后退、返回远程页和直接打开");

    await page.addInitScript((origin) => {
      window.__MILEVIA_DESKTOP_RUNTIME__ = {
        apiBase: origin, wsBase: origin.replace("http:", "ws:"), sessionToken: "fixture",
      };
    }, base);
    await page.goto(base + "/mobile");
    await page.locator(".desktop-remote").waitFor();
    await page.waitForFunction(() => typeof window.__mileviaNavigate === "function");
    await page.evaluate(() => window.__mileviaNavigate("/settings"));
    await page.waitForURL(base + "/settings");
    await page.getByRole("heading", { name: "Milevia 设置", exact: true }).waitFor();
    console.log("通过桌面远程管理：直接打开后仍可通过桌面导航进入设置");
  } finally {
    await page.close();
  }
}

async function verifyShortcutSync(browser, base) {
  const context = await browser.newContext({ serviceWorkers: "block" });
  try {
    const page = await context.newPage();
    const other = await context.newPage();
    const sockets = new Map();
    let reads = 0;
    const shortcutPath = "/api/projects/p/shortcuts";
    const shortcutReads = (url) => url.pathname === shortcutPath;
    let shortcuts = [];
    for (const tab of [page, other]) {
      await tab.route("**/api/**", mockAPI);
      await tab.routeWebSocket("**/*", (ws) => ws.close());
      await tab.routeWebSocket("**/ws/events", (ws) => {
        sockets.set(tab, ws);
        ws.onClose(() => {
          if (sockets.get(tab) === ws) sockets.delete(tab);
        });
      });
      await tab.route(shortcutReads, (route) => {
        if (tab === page) reads++;
        return route.fulfill({ json: shortcuts });
      });
    }
    await page.addInitScript(() => {
      const channel = new BroadcastChannel("app-state-events");
      window.receivedStateEventIDs = [];
      channel.onmessage = ({ data }) => window.receivedStateEventIDs.push(data.payload?.id);
    });
    const conversationURL = base + "/projects/p/conversations/current";
    await page.goto(conversationURL);
    await page.locator(".error-card").waitFor();
    await other.goto(conversationURL);
    await other.locator(".error-card").waitFor();
    const ownSocket = sockets.get(page);
    const otherSocket = sockets.get(other);
    assert.ok(ownSocket && otherSocket);

    const ownRefresh = page.waitForResponse((response) => shortcutReads(new URL(response.url())));
    ownSocket.send(JSON.stringify({ id: "own-all", type: "all" }));
    await ownRefresh;
    const before = reads;
    const otherRefresh = other.waitForResponse((response) => shortcutReads(new URL(response.url())));
    otherSocket.send(JSON.stringify({ id: "other-all", type: "all" }));
    await otherRefresh;

    shortcuts = [{ id: "seed", name: "初始化后的快捷方式", kind: "prompt", template: "fixture", scope: "local", enabled: true, pinned: true, projectIds: [] }];
    otherSocket.send(JSON.stringify({ id: "shortcuts-change", type: "shortcuts" }));
    await page.getByRole("button", { name: "初始化后的快捷方式", exact: true }).waitFor();
    assert.equal(reads, before + 1);
    const forwarded = await page.evaluate(() => window.receivedStateEventIDs);
    assert.ok(forwarded.includes("shortcuts-change"));
    assert.ok(!forwarded.includes("other-all"));
    console.log("通过快捷方式同步：本窗口补读、跨窗口变更通知和其他窗口连接隔离");
  } finally {
    await context.close();
  }
}

const testPort = await new Promise((resolve, reject) => {
  const probe = net.createServer();
  probe.once("error", reject);
  probe.listen(0, "127.0.0.1", () => {
    const address = probe.address();
    if (!address || typeof address === "string") {
      probe.close();
      reject(new Error("无法分配回归测试端口"));
      return;
    }
    probe.close(() => resolve(address.port));
  });
});

const server = await createServer({
  configFile: false,
  root: fileURLToPath(new URL("../", import.meta.url)),
  cacheDir: "node_modules/.vite-conversation-overlays-test",
  server: { host: "127.0.0.1", port: testPort, strictPort: true, hmr: false, ws: false },
});
let browser;
try {
  await server.listen();
  const base = `http://127.0.0.1:${server.httpServer.address().port}`;
  browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined });
  await verifyTimelineReplay(browser, base);
  await verifyModelCatalogRequests(browser, base);
  await verifyLiveContext(browser, base);
  await verifyPromptOptimizationUndoLifetime(browser, base);
  await verifyUnsavedFileNavigation(browser, base);
  const splitPage = await browser.newPage({ viewport: { width: 960, height: 720 }, serviceWorkers: "block" });
  splitPage.setDefaultTimeout(8000);
  await splitPage.route("**/api/**", mockAPI);
  await splitPage.goto(`${base}/projects/p/conversations/${current.id}`);
  await verifyConversationSplit(splitPage);
  await splitPage.close();
  console.log("Split layout passed");
  await verifyHistory(browser, base, { width: 1280, height: 720 });
  await verifyHistory(browser, base, { width: 800, height: 740 });
  await verifyConversationTabStatus(browser, base);
  await verifyIndependentWorkspaceLabels(browser, base);
  await verifyPageLoadRecovery(browser, base, "/src/App.tsx");
  await verifyPageLoadRecovery(browser, base, "/src/DesktopApp.tsx");
  await verifyPageLoadRecovery(browser, base, "/src/pages/ConversationPage.tsx", "/projects/p/conversations/current", "面板加载失败");
  await verifyRemoteSettingsNavigation(browser, base);
  await verifyShortcutSync(browser, base);
} finally {
  await browser?.close();
  await server.close();
}
