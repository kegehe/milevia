// Use the actual routed pages with local fixtures. No CLI, network or project access.
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer } from "vite";

const server = await createServer({
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  cacheDir: fileURLToPath(new URL("../node_modules/.vite-media-test", import.meta.url)),
  server: { host: "127.0.0.1", port: 0, hmr: false, ws: false },
  resolve: { alias: [{ find: /^.*\/cloud-url(?:\.ts)?$/, replacement: "\0media-cloud" }] },
  plugins: [{
    name: "media-browser-fixture",
    resolveId(id) { if (id === "\0media-cloud") return id; },
    load(id) { if (id === "\0media-cloud") return 'export const cloudURL = "";'; },
  }],
});
const png = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==", "base64");
const html = `<!doctype html><meta http-equiv="refresh" content="0;url=https://tracking.invalid/">
  <script>document.body.textContent = "脚本已执行";</script><h1>报告</h1>
  <img src="https://tracking.invalid/image"><style>body{background:url(https://tracking.invalid/css)}</style>
  <form action="https://tracking.invalid/form"><button>发送</button></form><a href="https://tracking.invalid/link">跳转</a>`;
const part = (type, filename, mimeType) => ({ type, artifact: { id: filename, source: "workspace", relativePath: filename, workspaceId: "w", filename, mimeType } });
const parts = [part("image", "图.png", "image/png"), part("html", "report.html", "text/html"), part("audio", "song.wav", "audio/wav"), part("video", "demo.webm", "video/webm"), part("image", "diagram.svg", "image/svg+xml")];
const createdAt = new Date().toISOString();
const messages = [{ id: "m", runId: "run", role: "assistant", content: "![图](图.png) [报告](report.html) [外部同名文件](/elsewhere/report.html)\n![远程](https://tracking.invalid/remote.png)", parts, createdAt }];
messages.push({ id: "native", runId: "run", role: "assistant", content: "", createdAt,
  parts: [{ type: "image", artifact: { id: "native.png", filename: "native.png", source: "inline", mimeType: "image/png", size: png.length } }] });
const conversation = { id: "c", projectId: "p", title: "媒体预览", status: "idle", agentId: "codex", permissionMode: "approval_required", isCurrent: true, createdAt, lastActivityAt: createdAt, messages };
const project = { id: "p", name: "多媒体回归", fullPath: "fixture", pathDisplay: "fixture", runner: "local", environment: "windows", localRunner: true, claudeReady: true, agentReady: true, gitBranch: "main", tasks: [], conversations: [conversation], skills: [] };
const history = { conversation, messages, events: [], activeRunId: null, hasMore: false, hasMoreMessages: false, nextCursor: "" };
// The mobile WAV crosses a chunk boundary.
const wav = Buffer.alloc(13 * 16000 + 44);
wav.write("RIFF"); wav.writeUInt32LE(wav.length - 8, 4); wav.write("WAVEfmt ", 8);
wav.writeUInt32LE(16, 16); wav.writeUInt16LE(1, 20); wav.writeUInt16LE(1, 22);
wav.writeUInt32LE(8000, 24); wav.writeUInt32LE(16000, 28); wav.writeUInt16LE(2, 32);
wav.writeUInt16LE(16, 34); wav.write("data", 36); wav.writeUInt32LE(wav.length - 44, 40);

let browser;
try {
  await server.listen();
  browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined });
  const base = `http://127.0.0.1:${server.httpServer.address().port}`;
  for (const mobile of [false, true]) {
    const page = await browser.newPage({ viewport: mobile ? { width: 390, height: 844 } : { width: 1280, height: 900 } });
    page.setDefaultTimeout(12_000);
    const errors = [], remoteReads = [], external = [];
    page.on("console", msg => { if (msg.type() === "error" && msg.text().includes("Error")) console.error(msg.text().slice(0, 850)); });
    page.on("pageerror", (err) => errors.push(err.message));
    page.on("request", (request) => { if (request.url().includes("tracking.invalid")) external.push(request.url()); });
    await page.route("https://tracking.invalid/**", (route) => route.abort());
    await page.routeWebSocket(/\/ws\//, (socket) => socket.close());
    if (mobile) await page.addInitScript(() => {
      if (window !== window.top) return;
      localStorage.setItem("milevia.cloud.devices", JSON.stringify([{ token: "fixture-token", instanceId: "pc1", name: "电脑" }]));
      localStorage.setItem("milevia.cloud.active", "fixture-token");
      localStorage.setItem("milevia.cloud.token", "fixture-token");
    });
    // One second of 64x48 blue frames, generated with ffmpeg color + libvpx.
    const video = Buffer.from("GkXfo59ChoEBQveBAULygQRC84EIQoKEd2VibUKHgQJChYECGFOAZwH/////////EU2bdKtNu4tTq4QVSalmU6yBoU27i1OrhBZUrmtTrIHNTbuMU6uEElTDZ1OsggEa7AEAAAAAAABoAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAVSalmpyrXsYMPQkBNgI1MYXZmNjIuMTIuMTAyV0GNTGF2ZjYyLjEyLjEwMhZUrmvIrgEAAAAAAAA/14EBc8WIqh+f1is8TAGcgQAitZyDdW5kiIEAhoVWX1ZQOIOBASPjg4QO5rKA4JCwgUC6gTCagQJVsIRVuYEBElTDZ9hzc6BjwIBnyJpFo4dFTkNPREVSRIeNTGF2ZjYyLjEyLjEwMnNzsmPAi2PFiKofn9YrPEwBZ8ihRaOHRU5DT0RFUkSHlExhdmM2Mi4yOC4xMDIgbGlidnB4H0O2dUCO54EAo8GBAACAUAMAnQEqQAAwAABHCIWFiIWEiAICAnWqA/gCBwjVZ5mPN9IA/v9NEv/8WFfxYV/FhX/xYV/8/M7txfzmAKOWgQD6ANEBAAUQrAAYABhYL/QACIwAAKOWgQH0ANEBAAUQrAAYABhYL/QACIwAAKOWgQLuANEBAAUQrAAYABhYL/QACIwAAA==", "base64");
    await page.route("**/api/**", async (route) => {
      const url = new URL(route.request().url()), p = url.pathname;
      const id = url.searchParams.get("artifactId");
      if (p === "/api/conversations/c/media-ticket") return route.fulfill({ json: { ticket: "limited", expires: "123" } });
      if (p === "/api/conversations/c/media") {
        assert.equal(url.searchParams.get("messageId"), id === "native.png" ? "native" : "m");
        if (id === "图.png" || id === "native.png") return route.fulfill({ contentType: "image/png", body: png });
        if (id === "diagram.svg") return route.fulfill({ contentType: "text/plain", body: '<svg xmlns="http://www.w3.org/2000/svg"><script>alert(0)</script><image href="https://tracking.invalid/svg"/><text>图表</text></svg>' });
        if (id === "report.html") return route.fulfill({ contentType: "text/plain; charset=utf-8", body: html });
        assert.equal(url.searchParams.get("ticket"), "limited");
        return route.fulfill({ contentType: id === "song.wav" ? "audio/wav" : "video/webm", body: id === "song.wav" ? wav : video });
      }
      const data = p.endsWith("/plugins") ? { plugins: [] } : p.endsWith("/models") ? { models: [] } : p.includes("/mcp") ? { servers: [] } : p === "/api/projects/p" ? project : p === "/api/projects/p/conversations" ? { items: [conversation] } :
        p === "/api/conversations/c" ? history : p.endsWith("/activate") ? conversation :
        p.endsWith("/workspaces") ? { items: [{ id: "w", active: true, state: "ready", path: "fixture", mode: "project_shared", branch: "main", generation: 1 }], capabilities: {} } :
        p.endsWith("/usage") ? { context: {}, session: {} } : p.endsWith("/checkpoints") ? { checkpoints: [] } :
        p.endsWith("/activity") ? { conversations: [], missingConversationIds: [] } : p.endsWith("/commands") ? { commands: [] } : /\/(skills|shortcuts|input-history|tasks|statuses)(\/|$)/.test(p) ? [] : null;
      if (data === null) return route.fulfill({ status: 404, json: { error: "测试未配置" } });
      await route.fulfill({ json: data });
    });
    await page.route("**/v1/**", async (route) => {
      const p = new URL(route.request().url()).pathname;
      if (p.endsWith("/instances")) return route.fulfill({ json: [{ instanceId: "pc1", name: "电脑", status: "online", lastAgentSequence: 1 }] });
      if (p.endsWith("/overview")) return route.fulfill({ json: { lastAgentSequence: 1 } });
      if (p.endsWith("/snapshot")) {
        const limited = [{ ...messages[0], parts: parts.slice(0, 2) }, messages[1]];
        return route.fulfill({ json: { snapshotRevision: 1, observedAt: createdAt, projects: [{ ...project, conversations: [{ ...conversation, messages: limited }] }] } });
      }
      if (p.endsWith("/rpc")) {
        const body = route.request().postDataJSON();
        let data = body.op === "conversation.history" ? history : body.op === "conversation.list" ? { items: [conversation] } : {};
        if (body.op === "conversation.media") {
          remoteReads.push(body);
          assert.equal(body.conversationId, "c");
          const { artifactId } = body.params;
          assert.equal(body.params.messageId, artifactId === "native.png" ? "native" : "m");
          const offset = Number(body.params.offset);
          assert.equal(body.params.version, offset === 0 ? "" : "v");
          const file = artifactId === "song.wav" ? wav : artifactId === "demo.webm" ? video : artifactId === "report.html" ? Buffer.from(html) : png;
          const mimeType = parts.find((part) => part.artifact.id === artifactId)?.artifact.mimeType ?? "image/png";
          data = { data: file.subarray(offset, offset + 192 * 1024).toString("base64"), size: file.length, offset, version: "v", mimeType };
        }
        return route.fulfill({ json: { ok: true, status: 200, data } });
      }
      return route.fulfill({ json: [] });
    });
    try {
      await page.goto(base + (mobile ? "/mobile" : "/projects/p/conversations/c"));
      if (mobile) {
        await page.locator(".mobile-project-choice").filter({ hasText: project.name }).click();
        await page.getByRole("button", { name: "预览图片" }).first().waitFor();
        assert.equal(remoteReads.length, 0);
        await page.getByRole("button", { name: "图", exact: true }).click();
        await page.locator('[data-artifact="native.png"] [data-open-media]').click();
      } else {
        await page.locator('[data-artifact="native.png"] img').waitFor();
        await page.locator('[data-artifact="图.png"]').scrollIntoViewIfNeeded();
      }
      await page.waitForFunction(() => [...document.querySelectorAll(".chat-media img")].filter((image) => image.naturalWidth === 1).length === 2);
      assert.equal(await page.locator(".chat-media-link").filter({ hasText: "外部同名文件" }).count(), 0);
      await page.getByRole("button", { name: "报告", exact: true }).click();
      const frame = page.frameLocator(".chat-media iframe");
      await frame.getByRole("heading", { name: "报告" }).waitFor();
      assert.equal(await page.locator(".chat-media iframe").getAttribute("sandbox"), "");
      assert.equal(await frame.locator("script, [href], [action], meta[http-equiv=refresh]").count(), 0);
      await page.getByRole("button", { name: "查看源码" }).click();
      assert.match(await page.locator(".chat-media pre").innerText(), /<script>/);
      assert.equal(await page.locator(".chat-media-list").evaluateAll((lists) => lists.every((el) => el.scrollWidth <= el.clientWidth + 1)), true);
      if (!mobile) {
        await page.locator('[data-artifact="diagram.svg"] button').click();
        await page.frameLocator('iframe[aria-label="diagram.svg"]').locator("svg text").waitFor({ state: "attached" });
        assert.equal(await page.frameLocator('iframe[aria-label="diagram.svg"]').locator("script, [href]").count(), 0);
      }
      await page.getByRole("button", { name: "预览音频" }).click();
      await page.getByRole("button", { name: "预览视频" }).click();
      await page.waitForFunction(() => document.querySelector(".chat-media video")?.videoWidth === 64 && document.querySelector(".chat-media audio")?.duration === 13);
      if (mobile) assert.deepEqual(remoteReads.filter(({ params }) => params.artifactId === "song.wav").map(({ params }) => params.offset), ["0", "196608"]);
      assert.deepEqual(external, []);
      assert.deepEqual(errors, []);
      console.log(mobile ? "Mobile conversation media passed" : "Desktop conversation media passed");
    } catch (err) {
      console.error(errors, (await page.locator("body").innerText()).slice(0, 1200));
      throw err;
    } finally { await page.close(); }
  }
} finally { await browser?.close(); await server.close(); }
