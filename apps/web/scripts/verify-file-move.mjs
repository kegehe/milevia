import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer, transformWithEsbuild } from "vite";

const entry = `
import React from "react";
import { createRoot } from "react-dom/client";
import { FilesPanel } from "/src/features/files/FilesPanel.tsx";
import "/src/files.css";
const request = async (path, init) => {
  const response = await fetch(path, init);
  const data = await response.json();
  if (!response.ok) throw Object.assign(new Error(data.error), { status: response.status });
  return data;
};
const registerNavigationGuard = () => {};
function Harness() {
  const [occupied, setOccupied] = React.useState(false);
  window.setOccupied = setOccupied;
  return <FilesPanel projectId="fixture" runner="local" request={request} isWorkspaceOccupied={occupied}
    initialPath={new URLSearchParams(location.search).get("file")}
    registerNavigationGuard={registerNavigationGuard} />;
}
createRoot(document.getElementById("root")).render(<Harness />);
`;

const server = await createServer({
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  optimizeDeps: { include: ["react/jsx-runtime"] },
  plugins: [{
    name: "file-move-browser-test",
    resolveId(id) { if (id === "/__file-move.tsx") return "\0file-move.tsx"; },
    async load(id) {
      if (id === "\0file-move.tsx") return (await transformWithEsbuild(entry, "test.tsx", { loader: "tsx", jsx: "automatic" })).code;
    },
    configureServer(vite) {
      vite.middlewares.use((req, res, next) => {
        if (req.url?.split("?", 1)[0] !== "/__file-move-test") return next();
        res.setHeader("Content-Type", "text/html; charset=utf-8");
        res.end('<html><head><style>*{box-sizing:border-box}html,body,#root{height:100%;margin:0}#root{display:flex}.files-panel{height:100%}</style></head><body><div id="root"></div><script type="module" src="/__file-move.tsx"></script></body></html>');
      });
    },
  }],
  server: { host: "127.0.0.1", port: 14327, hmr: false },
});

function getName(path) { return path.slice(path.lastIndexOf("/") + 1); }
function getParent(path) { return path.slice(0, Math.max(0, path.lastIndexOf("/"))); }

async function verify(page, url) {
  page.setDefaultTimeout(12_000);
  const files = new Map();
  const writes = [];
  const moves = [];
  const deletes = [];
  const receipts = new Map();
  const previewRequests = [];
  const previewAliases = new Map([["src\\NOTES\\DRAFT.MD", "src/notes/draft.md"], ["SRC\\LATE.MD", "src/late.md"]]);
  let statStarted;
  let releaseStat;
  const statReceived = new Promise((resolve) => { statStarted = resolve; });
  const heldStat = new Promise((resolve) => { releaseStat = resolve; });
  let loseMoveReply = false;
  let receiptReady = true;
  let receiptMissing = false;
  let loseRemoteReply = false;
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  let nextVersion = 0;
  const add = (path, content) => files.set(path, { content, version: `entry:${++nextVersion}` });
  for (const path of ["src", "src/notes", "target", "target/inner"]) add(path);
  for (const path of ["src/report.md", "src/a.md", "src/collision.md", "src/retry.md", "src/notes/draft.md", "target/collision.md", "target/already.md"]) add(path, "original");
  for (let index = 0; index < 40; index++) add(`scroll-${index}.txt`, "fixture");
  const handleRoute = async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    const requestedPath = url.searchParams.get("path") ?? "";
    const path = previewAliases.get(requestedPath) ?? requestedPath;
    let response;
    if (url.pathname.endsWith("/tree")) {
      response = { workspaceId: "workspace", entries: [...files].filter(([name]) => getParent(name) === path).map(([name, file]) => ({
        name: getName(name), path: name, isDir: file.content === undefined,
      })) };
    } else if (url.pathname.endsWith("/move")) {
      assert.equal(url.searchParams.get("workspaceId"), "workspace");
      const { requestId, moves: requests } = req.postDataJSON();
      assert.ok(requestId);
      assert.equal(receipts.has(requestId), false);
      moves.push(requests);
      response = { results: requests.map(({ oldPath, targetDir, expected }) => {
        const newPath = [targetDir, getName(oldPath)].filter(Boolean).join("/");
        const file = files.get(oldPath);
        if (!file || expected && expected !== file.version) return { oldPath, error: "来源已变化", code: "source_changed" };
        if (oldPath === newPath) return { oldPath, error: "文件已在目标目录中", code: "already_in_target" };
        if (files.has(newPath)) return { oldPath, error: "文件已存在", code: "destination_exists", version: file.version };
        for (const [path, entry] of [...files]) {
          if (path !== oldPath && !path.startsWith(`${oldPath}/`)) continue;
          files.delete(path);
          files.set(newPath + path.slice(oldPath.length), entry);
        }
        return { oldPath, newPath, version: file.version };
      }) };
      if (loseRemoteReply) {
        loseRemoteReply = false;
        response.results = response.results.map((result) => {
          assert.ok(result.newPath);
          add(result.oldPath, files.get(result.newPath).content);
          return { oldPath: result.oldPath, error: "SFTP 远端移动结果待确认", code: "move_unconfirmed" };
        });
      }
      receipts.set(requestId, response.results);
      if (loseMoveReply) {
        loseMoveReply = false;
        return route.abort();
      }
    } else if (url.pathname.endsWith("/move-result")) {
      assert.equal(url.searchParams.get("workspaceId"), "workspace");
      const results = receipts.get(url.searchParams.get("requestId"));
      response = results && !receiptMissing ? (receiptReady ? { status: "complete", results } : { status: "pending" }) : { status: "missing" };
    } else if (url.pathname.endsWith("/write")) {
      const body = req.postDataJSON();
      assert.equal(url.searchParams.get("workspaceId"), "workspace");
      writes.push(body);
      const entry = files.get(body.path);
      assert.ok(entry);
      entry.content = body.content;
      response = { version: "saved" };
    } else if (url.pathname.endsWith("/remove")) {
      assert.equal(req.method(), "DELETE");
      deletes.push(path);
      for (const entry of files.keys()) {
        if (entry === path || entry.startsWith(`${path}/`)) files.delete(entry);
      }
      response = { ok: true };
    } else if (url.pathname.endsWith("/stat") || url.pathname.endsWith("/read")) {
      assert.equal(url.searchParams.get("pathSeparator"), "slash");
      previewRequests.push({ endpoint: url.pathname.split("/").at(-1), path: requestedPath });
      const file = files.get(path);
      const stat = { path, name: getName(path), size: file.content.length, isText: true, mimeType: "text/plain", isDir: false };
      response = url.pathname.endsWith("/stat") ? stat : { path, content: file.content, version: "initial", stat };
      if (requestedPath === "SRC\\LATE.MD") {
        statStarted();
        await heldStat;
      }
    } else throw new Error(`Unexpected route ${url}`);
    await route.fulfill({ json: response });
  };
  await page.route("**/api/projects/fixture/fs/**", handleRoute);
  await page.goto(`${url}?file=${encodeURIComponent("src\\NOTES\\DRAFT.MD")}`, { waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.evaluate(() => {
    const recentDrags = window.fileMoveTestDragEvents = [];
    for (const type of ["dragstart", "dragover", "drop", "dragend"]) {
      window.addEventListener(type, (event) => {
        recentDrags.push({ type, target: event.target.closest?.("[data-rct-item-container]")?.textContent,
          transfer: [...event.dataTransfer.types], effect: event.dataTransfer.dropEffect, allowed: event.dataTransfer.effectAllowed,
          position: [event.clientX, event.clientY] });
        if (recentDrags.length > 12) recentDrags.shift();
      });
    }
  });
  const row = (path) => page.locator(`[data-file-upload-path="${path}"]`);
  const status = (text) => page.locator(".files-move-status").getByRole("status").getByText(text, { exact: true });
  const waitStatus = async (text) => {
    try {
      await status(text).waitFor();
    } catch (error) {
      const feedback = await page.locator(".files-move-status, .files-error, .file-tree-error").allTextContents();
      const events = await page.evaluate(() => window.fileMoveTestDragEvents);
      throw new Error(`Expected move status ${text}. Actual feedback: ${JSON.stringify(feedback)}. Last request: ${JSON.stringify(moves.at(-1))}. Drag events: ${JSON.stringify(events)}`, { cause: error });
    }
  };
  const button = (name) => page.getByRole("button", { name, exact: true });
  const drag = (source, target) => row(source).dragTo(row(target), { targetPosition: { x: 30, y: 10 } });
  const beginDrag = async (source) => {
    await row(source).scrollIntoViewIfNeeded();
    const box = await row(source).boundingBox();
    assert.ok(box);
    await page.mouse.move(box.x + 35, box.y + box.height / 2);
    await page.mouse.down();
    await page.mouse.move(box.x + 55, box.y + box.height / 2, { steps: 5 });
    await page.getByText("移到项目根目录", { exact: true }).waitFor();
  };
  const hover = async (locator) => {
    const box = await locator.boundingBox();
    assert.ok(box);
    await page.mouse.move(box.x + 24, box.y + box.height / 2, { steps: 10 });
    await page.mouse.move(box.x + 26, box.y + box.height / 2);
  };
  const moveViaPicker = async (source, directory) => {
    await row(source).click({ button: "right" });
    await button("移动到…").click();
    const dialog = page.getByRole("dialog", { name: "移动 1 项" });
    if (directory) await dialog.getByRole("button", { name: directory, exact: true }).click();
    await dialog.getByRole("button", { name: "移动到此处", exact: true }).click();
  };

  await row("src").click();
  await drag("src", "src/notes");
  assert.equal(moves.length, 0);
  await beginDrag("src/report.md");
  await hover(row("target"));
  await row("target/inner").waitFor();
  assert.equal(await row("target").getAttribute("data-file-move-active"), "true");
  await page.mouse.up();
  await waitStatus("已移动 1 项");
  assert.ok(files.has("target/report.md"));

  await beginDrag("target/report.md");
  const rootTarget = page.getByText("移到项目根目录", { exact: true });
  await hover(rootTarget);
  await page.mouse.up();
  await row("report.md").waitFor();
  assert.ok(files.has("report.md"));

  const initialDraft = page.locator('[data-file-tab="src/notes/draft.md"]');
  await initialDraft.waitFor();
  assert.ok(previewRequests.some(({ endpoint, path }) => endpoint === "stat" && path === "src\\NOTES\\DRAFT.MD"));
  assert.ok(previewRequests.some(({ endpoint, path }) => endpoint === "read" && path === "src/notes/draft.md"));
  await row("src/notes").click();
  await row("src/notes/draft.md").click();
  assert.equal(await page.locator("[data-file-tab]").count(), 1);
  await button("编辑").click();
  await page.locator(".cm-content").fill("未保存草稿");
  await drag("src/notes", "target");
  const draft = page.locator('[data-file-tab="target/notes/draft.md"]');
  await draft.locator(".file-tab-dirty").waitFor();
  await page.locator(".file-editor-save").click();
  await draft.locator(".file-tab-dirty").waitFor({ state: "hidden" });
  assert.deepEqual(writes.at(-1), { path: "target/notes/draft.md", content: "未保存草稿", expectedVersion: "initial" });

  await row("src/a.md").click({ modifiers: ["Control"] });
  await row("src/collision.md").click({ modifiers: ["Control"] });
  await row("target/already.md").click({ modifiers: ["Control"] });
  await drag("src/a.md", "target");
  await waitStatus("已移动 1 项，1 项已在目标目录，1 项失败");
  assert.deepEqual(moves.at(-1).map((move) => move.oldPath), ["src/a.md", "src/collision.md", "target/already.md"]);
  assert.ok(files.has("src/collision.md"));
  files.delete("target/collision.md");
  await button("重试失败项").click();
  await waitStatus("已移动 2 项，1 项已在目标目录");
  assert.deepEqual(moves.at(-1).map((move) => move.oldPath), ["src/collision.md"]);
  assert.ok(files.has("target/collision.md"));

  add("src/a.md", "new content");
  await button("撤销移动").click();
  await waitStatus("已撤销 1 项，1 项失败");
  assert.equal(files.get("src/a.md").content, "new content");
  assert.ok(files.has("src/collision.md"));
  files.delete("src/a.md");
  await button("撤销移动").click();
  await waitStatus("已撤销 1 项");
  assert.ok(files.has("src/a.md"));

  await row("src/a.md").click({ button: "right" });
  await button("移动到…").click();
  const dialog = page.getByRole("dialog", { name: "移动 1 项" });
  await dialog.getByRole("button", { name: "target", exact: true }).click();
  await dialog.getByRole("button", { name: "inner", exact: true }).click();
  await dialog.getByRole("button", { name: "移动到此处", exact: true }).click();
  await waitStatus("已移动 1 项");
  assert.ok(files.has("target/inner/a.md"));

  await row("src/collision.md").click();
  await page.keyboard.press("Control+Shift+M");
  await dialog.waitFor();
  await page.keyboard.press("Escape");
  await dialog.waitFor({ state: "hidden" });

  await beginDrag("src/collision.md");
  const body = page.locator(".file-tree-body");
  const scroller = await body.boundingBox();
  const initialScroll = await body.evaluate((element) => element.scrollTop);
  const bottom = await page.evaluate(() => window.innerHeight);
  const edge = Math.min(bottom, scroller.y + scroller.height) - 4;
  await page.mouse.move(scroller.x + 40, edge, { steps: 10 });
  await page.mouse.move(scroller.x + 42, edge);
  await page.waitForFunction((initial) => document.querySelector(".file-tree-body").scrollTop > initial, initialScroll);
  await page.mouse.move(scroller.x + scroller.width + 60, scroller.y + scroller.height / 2);
  await page.mouse.up();

  await row("src/collision.md").click();
  await button("编辑").click();
  await page.locator(".cm-content").fill("待核对草稿");
  const requestsBeforeLostReply = moves.length;
  await page.evaluate(() => Object.defineProperty(crypto, "randomUUID", { value: undefined }));
  loseMoveReply = true;
  receiptReady = false;
  await drag("src/collision.md", "target");
  await waitStatus("已移动 0 项，1 项待确认");
  assert.equal(await page.locator(".file-editor-save").isDisabled(), true);
  assert.ok(files.has("target/collision.md"));
  receiptReady = true;
  await page.evaluate(() => window.setOccupied(true));
  await page.waitForFunction(() => document.querySelector('[data-file-upload-path="target"]')?.draggable === false);
  await button("核对移动结果").click();
  await waitStatus("已移动 1 项");
  assert.equal(moves.length, requestsBeforeLostReply + 1);
  const recovered = page.locator('[data-file-tab="target/collision.md"] .file-tab-dirty');
  await recovered.waitFor();
  await page.evaluate(() => window.setOccupied(false));
  await page.locator(".file-editor-save").click();
  await recovered.waitFor({ state: "hidden" });
  assert.equal(writes.at(-1).path, "target/collision.md");
  assert.equal(writes.at(-1).content, "待核对草稿");

  add("target/retry.md", "conflicting file");
  await drag("src/retry.md", "target");
  await waitStatus("已移动 0 项，1 项失败");
  files.delete("target/retry.md");
  add("src/retry.md", "replacement");
  await button("重试失败项").click();
  await page.getByText("src/retry.md · 来源已变化", { exact: true }).waitFor();
  assert.equal(files.get("src/retry.md").content, "replacement");
  await button("重试失败项").waitFor({ state: "hidden" });

  await row("target/collision.md").click();
  await button("编辑").click();
  await page.locator(".cm-content").fill("远端断线时的草稿");
  const writesBeforeRemoteLoss = writes.length;
  loseRemoteReply = true;
  await moveViaPicker("target/collision.md", "src");
  await waitStatus("已移动 0 项，1 项待确认");
  const frozenDraft = page.getByRole("textbox", { name: "未保存草稿" });
  await frozenDraft.waitFor();
  assert.equal(await frozenDraft.inputValue(), "远端断线时的草稿");
  await page.locator(".file-editor-save").waitFor({ state: "hidden" });
  assert.equal(files.get("target/collision.md").content, "待核对草稿");
  assert.equal(writes.length, writesBeforeRemoteLoss);

  await row("src/retry.md").click();
  await button("编辑").click();
  await page.locator(".cm-content").fill("回执过期的草稿");
  loseMoveReply = true;
  receiptMissing = true;
  await moveViaPicker("src/retry.md", "target");
  await waitStatus("已移动 0 项，1 项待确认");
  await button("核对移动结果").waitFor();
  add("src/retry.md", "replacement");
  await row("src").click({ button: "right" });
  await button("删除").click();
  await page.getByText("请先核对相关文件的移动结果，再修改路径。", { exact: true }).waitFor();
  assert.equal(deletes.length, 0);
  await button("核对移动结果").click();
  await button("结束核对并刷新").click();
  await frozenDraft.waitFor();
  assert.equal(await frozenDraft.inputValue(), "回执过期的草稿");
  assert.equal(files.get("src/retry.md").content, "replacement");
  assert.equal(writes.length, writesBeforeRemoteLoss);

  await moveViaPicker("src/retry.md", "");
  await waitStatus("已移动 1 项");
  assert.equal(files.get("retry.md").content, "replacement");
  assert.equal(await frozenDraft.inputValue(), "回执过期的草稿");
  assert.equal(await page.locator('[data-file-tab="src/retry.md"]').count(), 1);
  assert.equal(await page.locator('[data-file-tab="retry.md"]').count(), 0);

  add("src/retry.md", "a later replacement");
  await page.locator(".file-tree-refresh").click();
  await row("src").click();
  await row("src/retry.md").click({ button: "right" });
  await button("删除").click();
  const deletion = page.getByRole("dialog", { name: "确认删除" });
  await deletion.getByRole("button", { name: "删除", exact: true }).click();
  await deletion.waitFor({ state: "hidden" });
  assert.deepEqual(deletes, ["src/retry.md"]);
  assert.equal(files.has("src/retry.md"), false);
  assert.equal(await frozenDraft.inputValue(), "回执过期的草稿");
  assert.equal(await page.locator('[data-file-tab="src/retry.md"]').count(), 1);

  await page.evaluate(() => window.setOccupied(true));
  await page.waitForFunction(() => document.querySelector('[data-file-upload-path="target"]')?.draggable === false);
  assert.deepEqual(errors, []);

  add("src/late.md", "late preview");
  const latePage = await page.context().newPage();
  try {
    await latePage.route("**/api/projects/fixture/fs/**", handleRoute);
    await latePage.goto(`${url}?file=${encodeURIComponent("SRC\\LATE.MD")}`);
    const pendingResponse = latePage.waitForResponse((res) => new URL(res.url()).searchParams.get("path") === "SRC\\LATE.MD");
    await statReceived;
    await latePage.locator('[data-file-upload-path="src"]').click();
    await latePage.locator('[data-file-upload-path="src/late.md"]').click({ button: "right" });
    await latePage.getByRole("button", { name: "移动到…", exact: true }).click();
    const dialog = latePage.getByRole("dialog", { name: "移动 1 项" });
    await dialog.getByRole("button", { name: "target", exact: true }).click();
    await dialog.getByRole("button", { name: "移动到此处", exact: true }).click();
    await latePage.locator(".files-move-status").getByText("已移动 1 项", { exact: true }).waitFor();
    releaseStat();
    await (await pendingResponse).finished();
    await latePage.evaluate(() => new Promise(requestAnimationFrame));
    assert.equal(await latePage.locator("[data-file-tab]").count(), 0);
    assert.equal(previewRequests.some(({ endpoint, path }) => endpoint === "read" && path === "src/late.md"), false);
  } finally {
    releaseStat();
    await latePage.close();
  }
  console.log("PASS: drag, batch moves, retry and undo, receipt recovery, and Windows aliases including late reads");
}

let browser;
try {
  await server.listen();
  const base = `http://127.0.0.1:${server.httpServer.address().port}`;
  browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined });
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  const page = await context.newPage();
  await verify(page, `${base}/__file-move-test`);
} finally {
  await browser?.close();
  await server.close();
}
