import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium, devices } from "playwright";
import { createServer } from "vite";

const probe = "\0mobile-project-drag-probe";
const cloud = "\0mobile-project-drag-cloud";
const entry = `
  import "/src/style.css";
  import { createRoot } from "react-dom/client";
  import { createElement as h } from "react";
  import { MemoryRouter } from "react-router-dom";
  import { UIPreferencesProvider } from "/src/stores/useUIPreferences.tsx";
  import { MobileRemoteProvider } from "/src/components/MobileRemoteProvider.tsx";
  import MobileRemotePage from "/src/pages/MobileRemotePage.tsx";
  createRoot(document.getElementById("root")).render(h(MemoryRouter, null,
    h(UIPreferencesProvider, null, h(MobileRemoteProvider, null, h(MobileRemotePage)))));
`;
const server = await createServer({
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  cacheDir: fileURLToPath(new URL("../node_modules/.vite-mobile-project-drag-test", import.meta.url)),
  server: { host: "127.0.0.1", port: 0, hmr: false, ws: false },
  resolve: { alias: [{ find: /^.*\/cloud-url(?:\.ts)?$/, replacement: cloud }] },
  plugins: [{
    name: "mobile-project-drag-probe",
    resolveId(id) { return id === "/mobile-project-drag-probe.js" ? probe : id === cloud ? cloud : undefined; },
    load(id) {
      if (id === probe) return entry;
      if (id === cloud) return 'export const cloudURL = "";';
    },
    configureServer(vite) {
      vite.middlewares.use("/__mobile_project_drag", (_req, res) => {
        res.setHeader("Content-Type", "text/html; charset=utf-8");
        res.end('<!doctype html><meta name="viewport" content="width=device-width, initial-scale=1"><div id="root"></div><script type="module" src="/mobile-project-drag-probe.js"></script>');
      });
    },
  }],
});

const projects = Array.from({ length: 32 }, (_, index) => ({
  id: `p${index + 1}`, name: `项目 ${index + 1}`, runner: "codex", tasks: [],
  conversations: [{ id: "current", title: "当前会话", status: "idle", agentId: "codex", isCurrent: true, messages: [] }],
}));
let browser;
try {
  await server.listen();
  browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined });
  const page = await browser.newPage({ ...devices["Pixel 7"], reducedMotion: process.env.MILEVIA_DRAG_REDUCED_MOTION === "1" ? "reduce" : "no-preference" });
  const pageErrors = [];
  page.on("pageerror", error => pageErrors.push(error.message));
  await page.addInitScript(() => {
    window.Capacitor = { getPlatform: () => "android", isNativePlatform: () => true };
    localStorage.setItem("milevia.cloud.devices", JSON.stringify([
      { token: "test-token", instanceId: "pc1", name: "测试电脑一" },
      { token: "second-token", instanceId: "pc2", name: "测试电脑二" },
    ]));
    localStorage.setItem("milevia.cloud.active", "test-token");
  });
  await page.route("**/api/preferences", route => route.fulfill({ json: {} }));
  let snapshot = { snapshotRevision: 1, projects };
  await page.route("**/v1/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === "/v1/instances") {
      const second = route.request().headers().authorization === "Bearer second-token";
      return route.fulfill({ json: [{ instanceId: second ? "pc2" : "pc1", name: second ? "测试电脑二" : "测试电脑一", status: "online" }] });
    }
    if (path === "/v1/instances/pc2/snapshot") return route.fulfill({ json: { snapshotRevision: 1, projects } });
    if (path.endsWith("/snapshot")) return route.fulfill({ json: snapshot });
    if (path === "/v1/stream") return route.fulfill({ contentType: "text/event-stream", body: ": connected\n\n" });
    return route.fulfill({ json: [] });
  });

  const cdp = await page.context().newCDPSession(page);
  const touch = (type, point) => cdp.send("Input.dispatchTouchEvent", { type, touchPoints: point ? [point] : [] });
  const cards = page.locator(".mobile-project-choice[data-card-id]");
  const ghost = page.locator(".card-drag-ghost");
  const order = () => cards.evaluateAll(elements => elements.map(el => el.dataset.cardId));
  const savedOrder = (instanceID = "pc1") => page.evaluate(id => JSON.parse(localStorage.getItem(`milevia:mobile-project-order:${id}`)), instanceID);
  const card = id => page.locator(`[data-card-id="${id}"]`);
  const waitForCardsToSettle = () => page.waitForFunction(() =>
    !document.querySelector(".card-drag-ghost") && ![...document.querySelectorAll("[data-card-id]")]
      .some(card => card.getAnimations().some(animation => animation.playState === "running")));
  const pointIn = async (locator, xRatio, yRatio) => {
    const rect = await locator.boundingBox();
    assert.ok(rect);
    return { x: Math.round(rect.x + xRatio * rect.width), y: Math.round(rect.y + yRatio * rect.height) };
  };
  const open = async () => {
    await page.goto(`http://127.0.0.1:${server.httpServer.address().port}/__mobile_project_drag`);
    await cards.first().waitFor();
    await page.evaluate(() => window.scrollTo(0, 0));
  };

  await open();
  const initialOrder = await order();
  assert.equal(initialOrder.length, projects.length);
  const swipeStart = await pointIn(card("p7"), 0.4, 0.5);
  await touch("touchStart", swipeStart);
  for (const dy of [24, 62, 112, 170]) await touch("touchMove", { x: swipeStart.x, y: swipeStart.y - dy });
  await touch("touchEnd");
  await page.waitForFunction(() => scrollY > 30);
  assert.deepEqual(await order(), initialOrder, "滑动卡片正文只滚动页面");

  await open();
  const viewportHeight = await page.evaluate(() => innerHeight);
  const nearEdge = { ...(await pointIn(card("p1"), 0.3, 0.5)), y: viewportHeight - 40 };
  const edgeProject = await page.evaluate(({ x, y }) => document.elementFromPoint(x, y)?.closest("[data-card-id]")?.dataset.cardId, nearEdge);
  assert.ok(edgeProject);
  await touch("touchStart", nearEdge);
  await ghost.waitFor();
  await touch("touchMove", { x: nearEdge.x, y: nearEdge.y + 3 });
  await page.waitForTimeout(150);
  assert.equal(await page.evaluate(() => scrollY), 0, "靠近底边长按后轻微抖动不自动滚动");
  const longPressTarget = await pointIn(cards.nth(initialOrder.indexOf(edgeProject) - 2), 0.2, 0.5);
  await touch("touchMove", longPressTarget);
  await page.waitForFunction(({ id, index }) =>
    [...document.querySelectorAll(".mobile-project-grid [data-card-id]")].findIndex(el => el.dataset.cardId === id) < index,
  { id: edgeProject, index: initialOrder.indexOf(edgeProject) });
  assert.equal(await savedOrder(), null, "拖动预览不写入本机顺序");
  await touch("touchCancel");
  await ghost.waitFor({ state: "detached" });
  assert.deepEqual(await order(), initialOrder, "取消长按拖拽后恢复顺序");
  assert.equal(await savedOrder(), null, "取消后保留原有存储");

  const longPressPoint = await pointIn(card("p1"), 0.3, 0.5);
  await touch("touchStart", longPressPoint);
  await ghost.waitFor();
  await touch("touchMove", { ...longPressPoint, y: longPressPoint.y + 30 });
  await touch("touchMove", { x: longPressPoint.x, y: viewportHeight - 12 });
  await page.waitForFunction(() => scrollY > innerHeight);
  await touch("touchEnd");
  await ghost.waitFor({ state: "detached" });
  const reordered = await order();
  assert.ok(reordered.indexOf("p1") > 12, "长按拖拽可将卡片移到首屏以外");
  assert.deepEqual(await savedOrder(), reordered, "松手保存最终顺序");
  const finalScroll = await page.evaluate(() => scrollY);
  await page.waitForTimeout(100);
  assert.equal(await page.evaluate(() => scrollY), finalScroll, "松手后停止自动滚动");

  await open();
  assert.deepEqual(await order(), reordered, "刷新后保留排序");

  // 让最后一次 move 与 up 在同一个任务中发生，帧循环来不及刷新落点。
  const fastStart = await pointIn(cards.first(), 0.3, 0.5);
  const nearbySlot = await pointIn(cards.nth(1), 0.85, 0.5);
  const finalSlot = await pointIn(cards.nth(5), 0.85, 0.5);
  await page.evaluate(({ start, nearby, end }) => {
    const send = (type, point, target = window) => target.dispatchEvent(new PointerEvent(type, {
      bubbles: true, button: 0, buttons: type === "pointerup" ? 0 : 1, isPrimary: true, pointerType: "mouse", pointerId: 99, clientX: point.x, clientY: point.y,
    }));
    send("pointerdown", start, document.elementFromPoint(start.x, start.y));
    send("pointermove", nearby);
    send("pointermove", end);
    send("pointerup", end);
  }, { start: fastStart, nearby: nearbySlot, end: finalSlot });
  const fastOrder = [...reordered];
  fastOrder.splice(5, 0, fastOrder.shift());
  assert.deepEqual(await order(), fastOrder, "快速松手使用最终落点");
  assert.deepEqual(await savedOrder(), fastOrder);
  await waitForCardsToSettle();

  const switchComputer = async (name, count) => {
    await page.locator(".mobile-device-switch").click();
    await page.locator(".mobile-device-row-main").filter({ hasText: name }).click();
    await page.waitForFunction(({ name, count }) => document.querySelector(".mobile-device-who")?.textContent.includes(name) &&
      document.querySelectorAll(".mobile-project-choice[data-card-id]").length === count, { name, count });
  };
  // 两台电脑使用相同的项目 ID。切换时，新列表不能继承上一台的拖拽占位。
  await page.locator(".mobile-device-switch").click();
  const oldCard = await pointIn(cards.first(), 0.3, 0.5);
  const oldTarget = await pointIn(cards.nth(3), 0.85, 0.5);
  await page.evaluate(({ start, end }) => {
    const card = document.querySelector(".mobile-project-choice[data-card-id]");
    const move = (type, target, point) => target.dispatchEvent(new PointerEvent(type, {
      bubbles: true, isPrimary: true, pointerType: "mouse", pointerId: 98,
      button: 0, buttons: 1, clientX: point.x, clientY: point.y,
    }));
    move("pointerdown", card, start);
    move("pointermove", window, end);
  }, { start: oldCard, end: oldTarget });
  await ghost.waitFor();
  await page.locator(".mobile-device-row-main").filter({ hasText: "测试电脑二" }).evaluate(button => button.click());
  await page.waitForFunction(count => document.querySelector(".mobile-device-who")?.textContent.includes("测试电脑二") &&
    document.querySelectorAll(".mobile-project-choice[data-card-id]").length === count, projects.length);
  assert.equal(await ghost.count(), 0, "切换电脑时清除浮起卡片");
  assert.equal(await page.locator(".is-drag-slot, body.card-drag-active").count(), 0);
  assert.deepEqual(await savedOrder(), fastOrder, "切换电脑时取消拖动预览");
  assert.deepEqual(await order(), initialOrder, "第二台电脑从自己的顺序开始");
  const secondStart = await pointIn(cards.first(), 0.3, 0.5);
  const secondTarget = await pointIn(cards.nth(3), 0.85, 0.5);
  await page.mouse.move(secondStart.x, secondStart.y);
  await page.mouse.down();
  await page.mouse.move(secondTarget.x, secondTarget.y);
  await page.mouse.up();
  await waitForCardsToSettle();
  assert.notDeepEqual(await order(), initialOrder);
  assert.deepEqual(await savedOrder("pc2"), await order());
  await switchComputer("测试电脑一", projects.length);
  assert.deepEqual(await order(), fastOrder, "切回第一台电脑后保留自己的顺序");
  assert.deepEqual(await savedOrder(), fastOrder);

  const interruptedId = fastOrder[0];
  const interruptStart = await pointIn(card(interruptedId), 0.3, 0.5);
  await touch("touchStart", interruptStart);
  await ghost.waitFor();
  await touch("touchMove", await pointIn(cards.nth(3), 0.85, 0.5));
  snapshot = { snapshotRevision: 2, projects: projects.filter(project => project.id !== interruptedId) };
  await page.locator(".mobile-refresh").evaluate(button => button.click());
  await card(interruptedId).waitFor({ state: "detached" });
  await ghost.waitFor({ state: "detached" });
  await touch("touchEnd");
  assert.deepEqual(await order(), fastOrder.filter(id => id !== interruptedId), "远端删除拖动中的卡片时取消预览");
  assert.deepEqual(await savedOrder(), fastOrder, "远端刷新打断手势时保留上次保存的排序");
  await waitForCardsToSettle();

  const regrabbed = await cards.first().evaluate(async card => {
    const rect = card.getBoundingClientRect();
    const x = rect.left + rect.width * 0.3;
    const y = rect.top + rect.height * 0.5;
    const send = (type, pointerId, dy = 0, target = window) => target.dispatchEvent(new PointerEvent(type, {
      bubbles: true, button: 0, buttons: type === "pointerup" || type === "pointercancel" ? 0 : 1, isPrimary: true, pointerType: "mouse", pointerId, clientX: x, clientY: y + dy,
    }));
    const nextFrame = () => new Promise(resolve => requestAnimationFrame(resolve));
    send("pointerdown", 100, 0, card);
    send("pointermove", 100, 12);
    await nextFrame();
    send("pointerup", 100, 12);
    await nextFrame();

    const target = document.elementFromPoint(x, y);
    if (target?.closest("[data-card-id]") !== card) return false;
    send("pointerdown", 101, 0, target);
    send("pointermove", 101, 12);
    await new Promise(resolve => setTimeout(resolve, 250));
    const stillDragging = card.classList.contains("is-drag-slot") && Boolean(document.querySelector(".card-drag-ghost"));
    send("pointercancel", 101);
    return stillDragging;
  });
  assert.ok(regrabbed, "落座动画期间同一张卡片可以重新抓起");
  await waitForCardsToSettle();

  const beforeMouseDrag = await order();
  const mouseStart = await pointIn(cards.first(), 0.3, 0.5);
  const mouseTarget = await pointIn(cards.nth(3), 0.85, 0.5);
  await page.mouse.move(mouseStart.x, mouseStart.y);
  await page.mouse.down();
  await page.mouse.move(mouseTarget.x, mouseTarget.y);
  await page.waitForFunction(firstId => document.querySelector(".mobile-project-grid [data-card-id]")?.dataset.cardId !== firstId, beforeMouseDrag[0]);
  // 模拟在窗口外松开鼠标，窗口只收到返回后的无按键 pointermove。
  await page.evaluate(() => window.dispatchEvent(new PointerEvent("pointermove", { pointerType: "mouse", pointerId: 1, buttons: 0 })));
  await ghost.waitFor({ state: "detached" });
  await page.mouse.up();
  assert.deepEqual(await order(), beforeMouseDrag, "丢失鼠标松手事件时取消预览");
  assert.deepEqual(await savedOrder(), fastOrder);
  await waitForCardsToSettle();

  const tap = await pointIn(cards.first(), 0.3, 0.5);
  await touch("touchStart", tap);
  await ghost.waitFor();
  await page.keyboard.press("Escape");
  await page.waitForTimeout(700);
  await touch("touchEnd");
  assert.equal(await cards.count(), projects.length - 1, "取消后延迟松手不会打开项目");
  await page.touchscreen.tap(tap.x, tap.y);
  await cards.first().waitFor({ state: "detached" });
  assert.deepEqual(pageErrors, []);
  console.log("PASS mobile project drag: swipe, long press, cancel, autoscroll, fast release, persistence, device switch, snapshot update, tap");
} finally {
  await browser?.close();
  await server.close();
}
