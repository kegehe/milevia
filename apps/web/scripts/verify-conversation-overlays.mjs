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
  const pathname = new URL(route.request().url()).pathname;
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
    data = { context: { model: "" }, session: { taskCount: 0 } };
  } else if (pathname.endsWith("/commands")) {
    data = { commands: [], authoritative: false, customAllowed: true };
  } else if (pathname.endsWith("/plugins")) {
    data = { plugins: [], note: "" };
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

async function verifyHistory(browser, base, viewport) {
  const page = await browser.newPage({ viewport });
  const pageErrors = [];
  page.on("pageerror", (error) => pageErrors.push(error.message));
  page.setDefaultTimeout(10_000);
  try {
    await page.routeWebSocket("**/*", (socket) => socket.close());
    await page.route("**/api/**", mockAPI);
    const conversationURL = `${base}/projects/p/conversations`;
    await page.goto(`${conversationURL}/${current.id}`);
    const errorCard = page.locator(".error-card");
    await errorCard.hover();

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
    await page.close();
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
  await verifyHistory(browser, base, { width: 1280, height: 720 });
  await verifyHistory(browser, base, { width: 800, height: 740 });
} finally {
  await browser?.close();
  await server.close();
}
