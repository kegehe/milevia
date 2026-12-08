import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { after, before, test } from "node:test";
import { build } from "esbuild";
import { chromium } from "playwright";

const webRoot = fileURLToPath(new URL("../", import.meta.url));
const { outputFiles: [script] } = await build({
  absWorkingDir: webRoot,
  stdin: { resolveDir: webRoot, loader: "tsx", contents: `
    import { createRoot } from "react-dom/client";
    import { createMobileFsRequest } from "./src/features/files/mobile-fs-request";
    import { SqliteViewer } from "./src/features/files/SqliteViewer";

    const root = createRoot(document.getElementById("root"));
    window.calls = [];
    const request = (url, init) => new Promise((resolve, reject) => {
      const { pathname, searchParams } = new URL(url, "http://localhost");
      const params = Object.fromEntries(searchParams);
      window.calls.push({ endpoint: pathname.split("/").at(-1), params, signal: init?.signal, resolve, reject });
    });
    const relay = createMobileFsRequest({
      transport: (op, params, _timeoutMs, signal) => new Promise(resolve => {
        window.calls.push({ endpoint: op.split(".").at(-1), params, signal, resolve, mobile: true });
      }),
    });
    window.openDatabase = (path, mobile) => root.render(
      <SqliteViewer projectId="project" path={path} request={mobile ? relay.request : request} onNotDatabase={() => {
        document.body.dataset.binaryFallback = path;
      }} />
    );
  ` },
  bundle: true,
  jsx: "automatic",
  write: false,
});

const path = "sample & copy.sqlite3";
const schema = { columns: [{ name: "name", type: "TEXT" }] };
const people = { name: "people", type: "table" };
const broken = { name: "broken_view", type: "view" };
const rows = (offset, name, hasMore = false) => ({
  columns: ["name"], rows: [[{ kind: "text", value: name }]], limit: 100, offset, hasMore,
});

let browser;
before(async () => { browser = await chromium.launch({ channel: process.env.PLAYWRIGHT_CHANNEL || undefined }); });
after(async () => { await browser?.close(); });

async function openPreview(t, tables = [people, broken], mobile = false) {
  const page = await browser.newPage({ viewport: { width: 320, height: 280 } });
  t.after(() => page.close());
  page.setDefaultTimeout(5000);
  await page.setContent('<div id="root" class="files-panel" style="height: 240px"></div>');
  await page.addStyleTag({ path: fileURLToPath(new URL("../src/files.css", import.meta.url)) });
  await page.addStyleTag({ path: fileURLToPath(new URL("../src/features/files/code-file-view.css", import.meta.url)) });
  await page.addScriptTag({ content: script.text });
  await page.evaluate(({ path, mobile }) => window.openDatabase(path, mobile), { path, mobile });
  await reply(page, 0, "tables", { path }, { tables });
  return page;
}

async function reply(page, index, endpoint, params, payload) {
  await page.waitForFunction(i => !!window.calls[i], index);
  const call = await page.evaluate(({ index, payload }) => {
    const { endpoint, params, resolve, reject, mobile } = window.calls[index];
    if (mobile) resolve(payload?.code
      ? { ok: false, status: 400, code: payload.code, error: payload.message }
      : { ok: true, status: 200, data: payload });
    else if (typeof payload === "string") reject(new Error(payload));
    else if (payload?.code) reject(Object.assign(new Error(payload.message), { code: payload.code }));
    else resolve(payload);
    return { endpoint, params };
  }, { index, payload });
  assert.equal(call.endpoint, endpoint);
  for (const [key, value] of Object.entries(params)) assert.equal(call.params[key], value);
}

async function assertAborted(page, index) {
  assert.equal(await page.evaluate(i => window.calls[i]?.signal?.aborted, index), true);
}

test("a broken view leaves healthy tables selectable and only the active read can finish", async t => {
  const page = await openPreview(t);
  const tableButton = page.getByRole("button", { name: /people/ });
  const viewButton = page.getByRole("button", { name: /broken_view/ });
  await reply(page, 1, "schema", { table: "people" }, schema);
  await reply(page, 2, "rows", { table: "people", offset: "0" }, rows(0, "healthy row"));
  await page.getByText("healthy row").waitFor();

  await viewButton.click();
  await reply(page, 3, "schema", { table: "broken_view" }, "no such table: main.missing");
  await page.getByRole("alert").waitFor();
  assert.ok(await tableButton.isVisible());
  assert.equal(await page.getByText("healthy row").count(), 0);
  await assertAborted(page, 4);

  await page.getByRole("button", { name: "重试", exact: true }).click();
  await reply(page, 5, "schema", { table: "broken_view" }, schema);
  await tableButton.click();
  await reply(page, 7, "schema", { table: "people" }, schema);
  await reply(page, 8, "rows", { table: "people", offset: "0" }, rows(0, "healthy row"));
  await page.getByText("healthy row").waitFor();
  await assertAborted(page, 6);
  await reply(page, 6, "rows", { table: "broken_view", offset: "0" }, rows(0, "stale row"));
  assert.equal(await page.getByText("stale row").count(), 0);
});

test("pagination keeps the last good page visible and retries the failed offset", async t => {
  const page = await openPreview(t);
  await reply(page, 1, "schema", { table: "people" }, schema);
  await reply(page, 2, "rows", { table: "people", offset: "0" }, rows(0, "page one", true));
  await page.getByRole("button", { name: "下一页" }).click();
  await reply(page, 3, "rows", { table: "people", offset: "100" }, "context deadline exceeded ".repeat(100));
  const error = page.getByRole("alert");
  await error.waitFor();
  assert.match(await error.textContent(), /第 2 页加载失败/);
  assert.ok(await page.getByText("第 1 页", { exact: true }).isVisible());
  assert.ok(await page.getByText("page one").isVisible());
  assert.ok(await page.getByRole("button", { name: /broken_view/ }).isVisible());
  assert.ok(await page.locator(".sqlite-table-wrap").evaluate(element => element.clientHeight > 30));
  await page.getByRole("button", { name: "重试第 2 页" }).click();
  await reply(page, 4, "rows", { table: "people", offset: "100" }, rows(100, "page two"));
  await page.getByText("page two").waitFor();

  await page.getByRole("button", { name: "上一页" }).click();
  await reply(page, 5, "rows", { table: "people", offset: "0" }, "读取超时");
  await page.getByRole("button", { name: "重试第 1 页" }).click();
  await reply(page, 6, "rows", { table: "people", offset: "0" }, rows(0, "page one", true));
  await page.getByText("page one").waitFor();
  assert.equal(await error.count(), 0);

  await page.getByRole("button", { name: "下一页" }).click();
  await page.waitForFunction(() => !!window.calls[7]);
  await page.getByRole("button", { name: /broken_view/ }).click();
  await reply(page, 8, "schema", { table: "broken_view" }, "no such table: main.missing");
  await error.waitFor();
  await assertAborted(page, 7);
  await reply(page, 7, "rows", { table: "people", offset: "100" }, "late timeout");
  assert.match(await error.textContent(), /main\.missing/);
});

for (const mobile of [false, true]) {
  test(`switching databases cancels the old list and preserves the binary fallback (${mobile ? "mobile relay" : "desktop"})`, async t => {
    const page = await openPreview(t, [], mobile);
    await page.getByText("数据库中没有可显示的表或视图。").waitFor();
    await page.evaluate(mobile => window.openDatabase("pending.db", mobile), mobile);
    await page.waitForFunction(() => !!window.calls[1]);
    await page.evaluate(mobile => window.openDatabase("current.db", mobile), mobile);
    const invalid = { code: "sqlite_not_database", message: "无效文件" };
    await reply(page, 2, "tables", { path: "current.db" }, invalid);
    await page.waitForFunction(() => document.body.dataset.binaryFallback === "current.db");
    await assertAborted(page, 1);
    await reply(page, 1, "tables", { path: "pending.db" }, invalid);
    assert.equal(await page.evaluate(() => document.body.dataset.binaryFallback), "current.db");
  });
}
