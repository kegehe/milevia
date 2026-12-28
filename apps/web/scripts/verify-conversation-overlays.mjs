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

async function mockAPI(route) {
  const { pathname, searchParams } = new URL(route.request().url());
  const conversationRoute = /^\/api\/conversations\/([^/]+)(\/activate)?$/.exec(pathname);
  let data;
  if (pathname === "/api/projects/p") {
    data = project;
  } else if (pathname === "/api/projects/p/conversations") {
    data = { items: [current, ...history], nextCursor: "" };
  } else if (conversationRoute) {
    const conversation = [current, ...history].find(({ id }) => id === conversationRoute[1]);
    if (!conversation) return route.fulfill({ status: 404, json: { error: "会话不存在" } });
    const hasError = conversation === current;
    data = conversationRoute[2] ? { ...conversation, isCurrent: true } : {
      conversation, messages: hasError ? messages : [], events: hasError ? events : [],
      activeRunId: null, hasMore: false, hasMoreMessages: false, nextCursor: "",
    };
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

async function verifyIndependentWorkspaceLabels(browser, base) {
  const page = await browser.newPage({ serviceWorkers: "block" });
  page.setDefaultTimeout(10_000);
  const fixtures = [
    { id: current.id, generation: 1 },
    { id: history[0].id, generation: 2 },
    { id: history[1].id, generation: 3 },
  ].map((item) => ({ ...item, started: Promise.withResolvers(), response: Promise.withResolvers(), reads: 0 }));
  const [active, fast, slow] = fixtures;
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
      await route.fulfill({ json: {
        items: [{
          id: `${id}-workspace`, active: true, state: "ready", mode: "isolated_worktree", generation: fixture.generation,
          branch: `milevia/conversation-${id}-${fixture.generation}`,
        }],
        capabilities: { canCreateIsolated: true },
      } });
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
    await label(active).filter({ hasText: /^milevia\/conversation-current-1$/ }).waitFor();
    assert.equal(await label(slow).textContent(), "工作区");
    slow.response.resolve();
    await label(slow).filter({ hasText: /^milevia\/conversation-history-1-3$/ }).waitFor();
    assert.deepEqual(fixtures.map((item) => item.reads), [1, 1, 1], "恢复标签时每个工作区只读取一次");
    console.log("通过工作区标签：快速请求先显示，慢请求结束前无需重复查询");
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
  await verifyLiveContext(browser, base);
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
