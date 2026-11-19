// 真实 Provider + 原生 BroadcastChannel；只替换服务端 WebSocket 帧来源。
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer } from "vite";

const probeID = "\0state-events-probe";
const entry = `
import { createElement as h, useEffect } from "react";
import { createRoot } from "react-dom/client";
import { LiveEventsProvider, useLiveStateEventsFor } from "/src/components/LiveEventsProvider.tsx";
function Probe() {
  useLiveStateEventsFor("all", undefined, event => { window.__probe.events.push(event); });
  useLiveStateEventsFor("projects", "p1", event => { window.__probe.projects.push(event); });
  useEffect(() => { window.__probe.mounted = true; }, []);
  return null;
}
const root = createRoot(document.getElementById("root"));
window.__probe.unmount = () => root.unmount();
root.render(h(LiveEventsProvider, null, h(Probe)));
`;

const server = await createServer({
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  cacheDir: fileURLToPath(new URL("../node_modules/.vite-state-events-test", import.meta.url)),
  server: { host: "127.0.0.1", port: 0, hmr: false, ws: false },
  plugins: [{
    name: "state-events-probe",
    resolveId(id) { if (id === "/state-events-probe.js" || id === probeID) return probeID; },
    load(id) { if (id === probeID) return entry; },
    configureServer(vite) {
      vite.middlewares.use((req, res, next) => {
        if (!req.url?.startsWith("/__state_events")) return next();
        res.setHeader("Content-Type", "text/html; charset=utf-8");
        res.end('<div id="root"></div><script type="module" src="/state-events-probe.js"></script>');
      });
    },
  }],
});

let browser;
try {
  await server.listen();
  browser = await chromium.launch({ headless: true });
  const context = await browser.newContext();
  const pageErrors = [];
  const forbiddenRequests = [];
  await context.route("**/api/**", route => {
    forbiddenRequests.push(route.request().url());
    return route.abort();
  });
  await context.addInitScript(() => {
    const probe = window.__probe = { events: [], projects: [], broadcasts: [], sockets: [], channels: [] };
    const NativeBroadcastChannel = window.BroadcastChannel;
    window.BroadcastChannel = class extends NativeBroadcastChannel {
      constructor(name) {
        super(name);
        probe.channels.push(this);
        this.addEventListener("message", event => { probe.broadcasts.push(event.data); });
      }
      close() { this.wasClosed = true; super.close(); }
    };
    window.WebSocket = class {
      static OPEN = 1;
      static CLOSED = 3;
      readyState = 1;
      constructor(url) { this.url = String(url); probe.sockets.push(this); }
      close() { this.readyState = 3; }
    };
  });
  const pages = await Promise.all([context.newPage(), context.newPage()]);
  await Promise.all(pages.map(async page => {
    page.on("pageerror", error => pageErrors.push(error.message));
    await page.goto(`http://127.0.0.1:${server.httpServer.address().port}/__state_events`);
    await page.waitForFunction(() => window.__probe.mounted && window.__probe.channels.length === 1 && window.__probe.sockets.length === 1);
  }));
  const [first, second] = pages;
  const emit = (page, event) => page.evaluate(event => {
    const socket = window.__probe.sockets[0];
    if (socket.readyState !== WebSocket.OPEN) throw new Error("fixture socket is closed");
    socket.onmessage({ data: JSON.stringify(event) });
  }, event);
  const delivered = (page, event, count = 1) => page.waitForFunction(({ event, count }) =>
    window.__probe.broadcasts.filter(message => message?.type === "state" &&
      message.payload?.id === event.id && message.payload?.projectId === event.projectId).length >= count,
  { event, count });
  const events = page => page.evaluate(() => window.__probe.events);

  // 本窗 WS 先到、另一窗 BC 先到：同一 ID 都只能处理一次。
  const shared = { id: "shared", type: "projects", projectId: "p1" };
  await emit(first, shared);
  await delivered(second, shared);
  await emit(second, shared);
  await delivered(first, shared);
  assert.deepEqual(await events(first), [shared]);
  assert.deepEqual(await events(second), [shared]);
  console.log("PASS shared ID: WS/BC arrival orders");

  const changed = { ...shared, id: "next-change" };
  await emit(second, changed);
  await delivered(first, changed);
  await emit(first, changed);
  await delivered(second, changed);
  for (const page of pages) assert.deepEqual(await events(page), [shared, changed]);
  console.log("PASS distinct IDs: identical payloads remain distinct");

  // 旧服务端没有 ID，OPEN 不能证明本窗已经收到帧，仍需接收其他窗口的转发。
  const legacy = { type: "projects", projectId: "legacy-open" };
  await emit(first, legacy);
  await delivered(second, legacy);
  assert.equal(await second.evaluate(() => window.__probe.sockets[0].readyState), 1);
  assert.deepEqual(await events(second), [shared, changed, legacy], "OPEN socket must not suppress legacy BC recovery");
  console.log("PASS legacy fallback: local WS remains OPEN");

  await second.evaluate(() => window.__probe.sockets[0].close());
  const disconnected = { type: "projects", projectId: "legacy-disconnected" };
  await emit(first, disconnected);
  await delivered(second, disconnected);
  assert.deepEqual(await events(second), [shared, changed, legacy, disconnected]);
  console.log("PASS legacy fallback: local WS disconnected");

  const task = { id: "task", type: "scheduled-tasks", projectId: "p1" };
  await emit(first, task);
  await delivered(second, task);
  for (const page of pages) {
    assert.deepEqual(await page.evaluate(() => window.__probe.projects), [shared, changed]);
    assert.deepEqual(await events(page), [shared, changed, legacy, disconnected, task]);
    await page.evaluate(() => window.__probe.unmount());
    assert.equal(await page.evaluate(() => window.__probe.channels.every(channel => channel.wasClosed)), true);
    assert.equal(await page.evaluate(() => window.__probe.sockets.every(socket => socket.readyState === 3)), true);
  }
  assert.deepEqual(pageErrors, []);
  assert.deepEqual(forbiddenRequests, []);
  console.log("PASS wildcard/project filters and unmount cleanup");
} finally {
  await browser?.close();
  await server.close();
}
