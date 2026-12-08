// 浏览器验证文件选择、系统拖放、目标目录、同名保护和工作区切换。
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer, transformWithEsbuild } from "vite";

const entry = `
import React from "react";
import { createRoot } from "react-dom/client";
import { FilesPanel } from "/src/features/files/FilesPanel.tsx";
const request = async (path, init) => {
  const response = await fetch(path, init);
  const data = await response.json();
  if (!response.ok) throw Object.assign(new Error(data.error), { status: response.status, code: data.code });
  return data;
};
const registerNavigationGuard = (guard) => { window.fileNavigationGuard = guard; };
function Harness() {
  const [occupied, setOccupied] = React.useState(false);
  const [conversationId, setConversationId] = React.useState("first");
  const [projectId, setProjectId] = React.useState("p");
  const [channel, setChannel] = React.useState(0);
  const scopedRequest = React.useMemo(() => (path, init) => request(path, init), [channel]);
  window.setOccupied = setOccupied;
  window.setConversation = setConversationId;
  window.setProject = setProjectId;
  window.switchTransport = () => setChannel((value) => value + 1);
  return <FilesPanel projectId={projectId} conversationId={conversationId} runner="local" request={scopedRequest}
    mobile={new URLSearchParams(location.search).has("mobile")}
    isWorkspaceOccupied={occupied} registerNavigationGuard={registerNavigationGuard} />;
}
createRoot(document.getElementById("root")).render(<Harness />);
`;
const server = await createServer({
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  plugins: [{
    name: "file-upload-browser-test",
    resolveId(id) { if (id === "/__file-upload-test.tsx") return "\0file-upload-test.tsx"; },
    async load(id) {
      if (id === "\0file-upload-test.tsx") return (await transformWithEsbuild(entry, "test.tsx", { loader: "tsx", jsx: "automatic" })).code;
    },
    configureServer(vite) {
      vite.middlewares.use((req, res, next) => {
        if (!req.url.startsWith("/__file-upload-test?")) return next();
        res.setHeader("Content-Type", "text/html; charset=utf-8");
        res.end('<html><head><style>html,body,#root{height:100%;margin:0}#root{display:flex}.files-panel{height:100%}</style></head><body><div id="root"></div><script type="module" src="/__file-upload-test.tsx"></script></body></html>');
      });
    },
  }],
  server: { host: "127.0.0.1", port: 0, hmr: false },
});
await server.listen();
const base = `http://127.0.0.1:${server.httpServer.address().port}`;
let browser;

async function verify(mobile) {
  const context = await browser.newContext({ viewport: mobile ? { width: 390, height: 844 } : { width: 1280, height: 800 } });
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  const files = new Map();
  const writes = [];
  const trees = [];
  let workspaceRevision = 1;
  const workspaceFor = (url) => `${url.pathname.split("/")[3]}/${url.searchParams.get("conversationId") ?? "shared"}/${workspaceRevision}`;
  const matchesTree = (req, conversation, path) => {
    const url = new URL(req.url());
    return url.pathname.endsWith("/tree") && url.searchParams.get("conversationId") === conversation && (url.searchParams.get("path") || "") === path;
  };
  const delayedTrees = new Map();
  const delayTree = (conversationId, path) => {
    const key = `${conversationId}:${path}`;
    let resume;
    delayedTrees.set(key, new Promise((resolve) => { resume = resolve; }));
    return () => { delayedTrees.delete(key); resume(); };
  };
  await page.route("**/api/**", async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    let status = 200;
    let data;
    if (req.method() === "PUT") {
      const body = req.postDataJSON();
      writes.push({ ...body, conversationId: url.searchParams.get("conversationId") });
      assert.equal(body.encoding, "base64");
      assert.equal(body.createOnly, true);
      if (!mobile && body.workspaceId !== workspaceFor(url)) {
        status = 409;
        data = { error: "工作区已切换，请刷新文件树后重试。", code: "workspace_changed" };
      } else if (files.has(body.path)) { status = 409; data = { error: "文件已存在" }; }
      else { files.set(body.path, Buffer.from(body.content, "base64")); data = { status: "ok", version: "v1" }; }
    } else if (url.pathname.endsWith("/tree")) {
      const dir = url.searchParams.get("path") || "";
      const conversation = url.searchParams.get("conversationId");
      const delay = delayedTrees.get(`${conversation}:${dir}`);
      if (delay) await delay;
      trees.push(dir);
      const directories = conversation === "new-tree" ? ["fresh"] : ["assets", "docs"];
      data = { entries: [
        ...(dir === "" ? directories.map((name) => ({ name, path: name, isDir: true })) : []),
        ...[...files].filter(([path]) => (path.includes("/") ? path.slice(0, path.lastIndexOf("/")) : "") === dir)
          .map(([path, bytes]) => ({ name: path.split("/").pop(), path, size: bytes.length, isDir: false })),
      ] };
      if (url.searchParams.get("includeWorkspaceId") === "true") data.workspaceId = workspaceFor(url);
      if (dir === "" && workspaceRevision === 3) data.skippedDirs = 1;
    } else if (url.pathname.endsWith("/stat") || url.pathname.endsWith("/read")) {
      const path = url.searchParams.get("path");
      const bytes = files.get(path);
      assert.ok(bytes, `Unknown test file ${path}`);
      data = { path, content: bytes.toString(), size: bytes.length, isText: true, mimeType: "text/plain", version: "v1" };
    } else throw new Error(`Unexpected API: ${url}`);
    await route.fulfill({ status, contentType: "application/json", body: JSON.stringify(data) });
  });
  const payload = (name, buffer) => ({ name, buffer, mimeType: "application/octet-stream" });
  const expectSummary = (text) => page.locator(".files-upload-summary").getByText(text, { exact: true }).waitFor();
  const uploadButton = page.getByRole("button", { name: "上传文件", exact: true });
  const expectUploadTitle = (title) => uploadButton.and(page.getByTitle(title, { exact: true })).waitFor();
  const selectFiles = async (files) => {
    const chooserPromise = page.waitForEvent("filechooser");
    await uploadButton.click();
    await (await chooserPromise).setFiles(files);
  };
  const uploadAndCheckPath = async (name, expectedPath) => {
    const response = page.waitForResponse((res) => res.request().method() === "PUT");
    await selectFiles(payload(name, Buffer.from(name)));
    assert.equal((await response).request().postDataJSON().path, expectedPath);
    await expectSummary("已上传 1 个文件");
  };
  try {
    await page.goto(`${base}/__file-upload-test?${mobile ? "mobile=1" : "desktop=1"}`);
    await page.getByRole("button", { name: "上传文件", exact: true }).waitFor();
    const panel = page.locator(".files-panel");
    assert.equal(await panel.evaluate(element => getComputedStyle(element).display), "flex");
    assert.equal(await panel.evaluate(element => getComputedStyle(element).getPropertyValue("--file-bg").trim()), "#fbfefb");
    const image = Buffer.from([137, 80, 78, 71, 0, 255, 254]);
    const pdf = Buffer.from("%PDF-1.7\n\x00\xff", "binary");
    const chooserPromise = page.waitForEvent("filechooser");
    await page.getByRole("button", { name: "上传文件", exact: true }).click();
    await (await chooserPromise).setFiles([payload("图片.png", image), payload("report.pdf", pdf)]);
    await expectSummary("已上传 2 个文件");
    assert.deepEqual(files.get("图片.png"), image);
    assert.deepEqual(files.get("report.pdf"), pdf);
    await page.locator(".file-tree-item-name").getByText("report.pdf", { exact: true }).waitFor();
    assert.ok(writes.every((write) => write.conversationId === "first"));

    await selectFiles([payload("图片.png", Buffer.from("overwrite")), payload("empty.bin", Buffer.alloc(0))]);
    await expectSummary("已上传 1 个文件，1 个失败");
    await page.getByText("图片.png：文件已存在", { exact: true }).waitFor();
    assert.deepEqual(files.get("图片.png"), image);
    assert.equal(files.get("empty.bin").length, 0);

    const assets = page.locator(".file-tree-item", { hasText: "assets" });
    const docs = page.locator(".file-tree-item", { hasText: "docs" });
    await assets.click();
    if (mobile) {
      await expectUploadTitle("上传文件到项目根目录");
      await uploadAndCheckPath("mobile-picker.txt", "mobile-picker.txt");
    } else {
      await expectUploadTitle("上传文件到 assets");
      await uploadAndCheckPath("selected-folder.txt", "assets/selected-folder.txt");
      const nestedFile = page.locator('[data-file-upload-path="assets/selected-folder.txt"]');
      await nestedFile.click();
      await expectUploadTitle("上传文件到 assets");
      await uploadAndCheckPath("selected-file.txt", "assets/selected-file.txt");

      await page.locator('[data-file-upload-path="assets/selected-file.txt"]').click({ modifiers: ["ControlOrMeta"] });
      await uploadAndCheckPath("same-directory.txt", "assets/same-directory.txt");

      await docs.click({ modifiers: ["ControlOrMeta"] });
      const beforeAmbiguous = writes.length;
      const ambiguousMessage = "所选条目指向多个目录，请选定一个上传位置";
      await expectUploadTitle(ambiguousMessage);
      const unexpectedChooser = page.waitForEvent("filechooser", { timeout: 500 }).catch(() => null);
      await uploadButton.click();
      await page.getByRole("alert").getByText(ambiguousMessage, { exact: true }).waitFor();
      assert.equal(await unexpectedChooser, null);
      assert.equal(writes.length, beforeAmbiguous);

      const treeBody = page.locator(".file-tree-body");
      const bounds = await treeBody.boundingBox();
      await treeBody.click({ position: { x: 8, y: Math.floor(bounds.height) - 8 } });
      await expectUploadTitle("上传文件到项目根目录");
      await uploadAndCheckPath("cleared-selection.txt", "cleared-selection.txt");

      await nestedFile.click();
      const collapse = assets.locator("xpath=ancestor::li[1]").locator(".file-tree-arrow").first();
      const assetsButton = assets.locator("xpath=ancestor::button[1]");
      await assetsButton.focus();
      await assetsButton.press("ArrowLeft");
      await nestedFile.waitFor({ state: "hidden" });
      await expectUploadTitle("上传文件到项目根目录");
      await collapse.click();
      await nestedFile.waitFor();

      // 按钮和拖放分别用选中项及落点，即使目标不同。
      await docs.click();
      await expectUploadTitle("上传文件到 docs");
    }
    await assets.click({ button: "right" });
    const dirChooserPromise = page.waitForEvent("filechooser");
    await page.getByRole("button", { name: "上传文件到此目录", exact: true }).click();
    await (await dirChooserPromise).setFiles(payload("nested.pdf", pdf));
    await expectSummary("已上传 1 个文件");
    assert.deepEqual(files.get("assets/nested.pdf"), pdf);
    assert.equal(trees.at(-1), "assets");

    const transfer = await page.evaluateHandle(() => {
      const data = new DataTransfer();
      data.items.add(new File([new Uint8Array([0, 255, 1, 128])], "drop.bin"));
      return data;
    });
    await assets.dispatchEvent("dragover", { dataTransfer: transfer });
    await page.getByText("松开以上传到 assets", { exact: true }).waitFor();
    if (!mobile) await assets.and(page.locator("[data-file-upload-active]")).waitFor();
    await assets.dispatchEvent("drop", { dataTransfer: transfer });
    await expectSummary("已上传 1 个文件");
    assert.deepEqual(files.get("assets/drop.bin"), Buffer.from([0, 255, 1, 128]));
    assert.equal(await page.locator(".files-drop-hint").count(), 0);
    assert.equal(await page.locator("[data-file-upload-active]").count(), 0);

    if (!mobile) {
      const nestedFile = page.locator('[data-file-upload-path="assets/selected-folder.txt"]');
      const fileRowTransfer = await page.evaluateHandle(() => {
        const data = new DataTransfer();
        data.items.add(new File(["first"], "first.txt"));
        data.items.add(new File(["second"], "second.txt"));
        return data;
      });
      await nestedFile.dispatchEvent("dragover", { dataTransfer: fileRowTransfer });
      await nestedFile.and(page.locator("[data-file-upload-active]")).waitFor();
      await nestedFile.dispatchEvent("dragleave", { dataTransfer: fileRowTransfer });
      await page.locator("[data-file-upload-active]").waitFor({ state: "hidden" });
      await nestedFile.dispatchEvent("drop", { dataTransfer: fileRowTransfer });
      await expectSummary("已上传 2 个文件");
      assert.equal(files.get("assets/first.txt").toString(), "first");
      assert.equal(files.get("assets/second.txt").toString(), "second");
    }

    const rootTransfer = await page.evaluateHandle(() => {
      const data = new DataTransfer();
      data.items.add(new File(["root"], "root.txt"));
      return data;
    });
    await page.locator(".files-panel").dispatchEvent("drop", { dataTransfer: rootTransfer });
    await expectSummary("已上传 1 个文件");
    assert.equal(files.get("root.txt").toString(), "root");

    const arrowTransfer = await page.evaluateHandle(() => {
      const data = new DataTransfer();
      data.items.add(new File(["arrow"], "arrow.bin"));
      return data;
    });
    const folderArrow = assets.locator("xpath=ancestor::li[1]").locator(".file-tree-arrow").first();
    await folderArrow.dispatchEvent("dragover", { dataTransfer: arrowTransfer });
    await page.getByText("松开以上传到 assets", { exact: true }).waitFor();
    const arrowResponse = page.waitForResponse((response) => response.request().method() === "PUT");
    await folderArrow.dispatchEvent("drop", { dataTransfer: arrowTransfer });
    await arrowResponse;
    assert.equal(writes.at(-1).path, "assets/arrow.bin", "目录行的展开箭头也应使用该目录作为上传目标");

    const paddingTransfer = await page.evaluateHandle(() => {
      const data = new DataTransfer();
      data.items.add(new File(["padding"], "padding.bin"));
      return data;
    });
    const folderRow = assets.locator("xpath=ancestor::*[@data-rct-item-container][1]");
    const paddingResponse = page.waitForResponse((response) => response.request().method() === "PUT");
    await folderRow.dispatchEvent("drop", { dataTransfer: paddingTransfer });
    await paddingResponse;
    assert.equal(writes.at(-1).path, "assets/padding.bin", "目录行留白也应使用该目录作为上传目标");

    if (!mobile) {
      const releaseOldRefresh = delayTree("first", "assets");
      const releaseNewRoot = delayTree("new-tree", "");
      try {
        const oldRefresh = page.waitForRequest((req) => matchesTree(req, "first", "assets"));
        await assets.click();
        await uploadAndCheckPath("before-switch.txt", "assets/before-switch.txt");
        await oldRefresh;

        const newRoot = page.waitForRequest((req) => matchesTree(req, "new-tree", ""));
        await page.evaluate(() => window.setConversation("new-tree"));
        await newRoot;
        const unavailable = "目标条目已失效，请在文件树加载后重新拖入";
        await assets.dispatchEvent("dragover", { dataTransfer: transfer });
        await page.locator(".files-drop-hint").getByText(unavailable, { exact: true }).waitFor();
        assert.equal(await page.locator("[data-file-upload-active]").count(), 0);
        const unexpectedWrite = page.waitForRequest((req) => req.method() === "PUT", { timeout: 750 }).catch(() => null);
        await assets.dispatchEvent("drop", { dataTransfer: transfer });
        await page.locator(".files-error").getByText(unavailable, { exact: true }).waitFor();
        assert.equal(await unexpectedWrite, null, "旧目录行不能写入新工作区或其根目录");

        releaseNewRoot();
        await page.locator('[data-file-upload-path="fresh"]').click();
        await expectUploadTitle("上传文件到 fresh");
        const lateResponse = page.waitForResponse((res) => matchesTree(res.request(), "first", "assets"));
        releaseOldRefresh();
        await (await lateResponse).finished();
        await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
        await uploadAndCheckPath("after-switch.txt", "fresh/after-switch.txt");
      } finally {
        releaseOldRefresh();
        releaseNewRoot();
      }
      await page.evaluate(() => window.setConversation("first"));
    }

    // 菜单中的目录也来自打开菜单时的工作区，不能跨切换继续使用。
    for (const change of ["conversation", "project", "transport"]) {
      await assets.click({ button: "right" });
      await page.getByRole("button", { name: "上传文件到此目录", exact: true }).waitFor();
      await page.evaluate((change) => {
        if (change === "conversation") window.setConversation("menu-switched");
        if (change === "project") window.setProject("menu-project");
        if (change === "transport") window.switchTransport();
      }, change);
      await page.getByRole("button", { name: "上传文件到此目录", exact: true }).waitFor({ state: "hidden", timeout: 3000 });
      assert.equal(await page.getByRole("button", { name: "上传文件到此目录", exact: true }).count(), 0,
        `跨 ${change} 切换后不能保留旧目录的上传菜单`);
    }
    await page.evaluate(() => window.setProject("p"));
    await page.evaluate(() => window.setConversation("first"));

    for (const change of ["conversation", "project", "transport"]) {
      if (!mobile) {
        await assets.click();
        await expectUploadTitle("上传文件到 assets");
      }
      const pendingChooser = page.waitForEvent("filechooser");
      await page.getByRole("button", { name: "上传文件", exact: true }).click();
      const oldChooser = await pendingChooser;
      const beforePickerSwitch = writes.length;
      await page.evaluate((change) => {
        if (change === "conversation") window.setConversation("picker-switched");
        if (change === "project") window.setProject("q");
        if (change === "transport") window.switchTransport();
      }, change);
      await expectUploadTitle("上传文件到项目根目录");
      await page.locator(".files-upload-status").waitFor({ state: "hidden" });
      const unexpectedWrite = page.waitForRequest((req) => req.method() === "PUT", { timeout: 750 }).catch(() => null);
      await oldChooser.setFiles(payload(`old-picker-${change}.bin`, image));
      assert.equal((await unexpectedWrite)?.method(), undefined, `旧选择器跨 ${change} 切换后不得写入`);
      assert.equal(writes.length, beforePickerSwitch);
    }
    await page.evaluate(() => window.setProject("p"));
    await page.evaluate(() => window.setConversation("first"));

    if (!mobile) await page.locator('[data-file-upload-path="assets"][data-file-upload-workspace="p/first/1"]').waitFor();
    await page.evaluate(() => window.setOccupied(true));
    await page.getByRole("button", { name: "上传文件", exact: true }).waitFor({ state: "hidden" });
    const beforeLocked = writes.length;
    await page.locator(".files-panel").dispatchEvent("drop", { dataTransfer: rootTransfer });
    await page.getByText("工作区正被占用，暂时无法上传文件", { exact: true }).waitFor();
    assert.equal(writes.length, beforeLocked);
    await page.evaluate(() => window.setOccupied(false));
    await page.getByRole("button", { name: "上传文件", exact: true }).waitFor();

    if (mobile) {
      const beforeLarge = writes.length;
      await selectFiles(payload("large.pdf", Buffer.alloc(256 * 1024 + 1)));
      await expectSummary("已上传 0 个文件，1 个失败");
      await page.getByText("large.pdf：手机端单个文件最大支持 256 KiB，请在电脑端上传较大文件", { exact: true }).waitFor();
      assert.equal(writes.length, beforeLarge);
    }

    await page.evaluate(() => {
      const original = File.prototype.arrayBuffer;
      File.prototype.arrayBuffer = async function () {
        await new Promise((resolve) => { window.releaseFileRead = resolve; });
        return original.call(this);
      };
      window.restoreFileRead = () => { File.prototype.arrayBuffer = original; };
    });
    await selectFiles([payload("stale.bin", image), payload("never.bin", pdf)]);
    await page.getByText("正在上传文件（0/2）…", { exact: true }).waitFor();
    assert.equal(await page.getByRole("button", { name: "上传文件", exact: true }).isDisabled(), true);
    const beforeSwitch = writes.length;
    await page.evaluate(() => window.setConversation("second"));
    await page.locator(".files-upload-status").waitFor({ state: "hidden" });
    await page.evaluate(() => { window.restoreFileRead(); window.releaseFileRead(); });
    await selectFiles(payload("fresh.bin", image));
    await expectSummary("已上传 1 个文件");
    assert.equal(writes.length, beforeSwitch + 1);
    assert.equal(writes.at(-1).conversationId, "second");
    assert.equal(files.has("stale.bin"), false);

    if (!mobile) {
      await assets.click();
      await expectUploadTitle("上传文件到 assets");
      const pendingChooser = page.waitForEvent("filechooser");
      await uploadButton.click();
      const staleChooser = await pendingChooser;
      const beforeWorkspaceChange = writes.length;
      workspaceRevision++;
      await staleChooser.setFiles([payload("stale-workspace.txt", image), payload("skip-workspace.txt", image)]);
      await expectSummary("已上传 0 个文件，2 个失败");
      await page.getByText("stale-workspace.txt：工作区已切换，请刷新文件树后重试。", { exact: true }).waitFor();
      assert.equal(writes.length, beforeWorkspaceChange + 1, "切换工作区后停止整批上传");
      assert.equal(writes.at(-1).workspaceId, "p/second/1");

      const staleMenu = page.waitForEvent("filechooser");
      await assets.click({ button: "right" });
      await page.getByRole("button", { name: "上传文件到此目录", exact: true }).click();
      await (await staleMenu).setFiles(payload("stale-menu.txt", image));
      await expectSummary("已上传 0 个文件，1 个失败");
      assert.equal(writes.at(-1).workspaceId, "p/second/1");

      for (const [landing, path] of [[assets, "assets/drop.bin"], [page.locator(".files-panel"), "root.txt"]]) {
        const response = page.waitForResponse((res) => res.request().method() === "PUT");
        await landing.dispatchEvent("drop", { dataTransfer: path === "root.txt" ? rootTransfer : transfer });
        const rejected = await response;
        assert.equal(rejected.status(), 409);
        assert.equal(rejected.request().postDataJSON().workspaceId, "p/second/1");
        assert.equal(rejected.request().postDataJSON().path, path);
        await expectSummary("已上传 0 个文件，1 个失败");
      }
      assert.equal(files.has("assets/stale-workspace.txt"), false);
      assert.equal(files.has("assets/skip-workspace.txt"), false);
      assert.equal(files.has("assets/stale-menu.txt"), false);

      await page.locator(".file-tree-refresh").click();
      await page.locator('[data-file-upload-path="assets"][data-file-upload-workspace="p/second/2"]').waitFor();
      await uploadAndCheckPath("new-workspace-root.txt", "new-workspace-root.txt");
      assert.equal(writes.at(-1).workspaceId, "p/second/2");
      await assets.click();
      await uploadAndCheckPath("new-workspace-folder.txt", "assets/new-workspace-folder.txt");
      assert.equal(writes.at(-1).workspaceId, "p/second/2");

      const oldChild = page.locator('[data-file-upload-path="assets/new-workspace-folder.txt"]');
      await oldChild.waitFor();
      const releaseRootRefresh = delayTree("second", "");
      try {
        const refresh = page.waitForRequest((req) => matchesTree(req, "second", ""));
        const rootDrop = await page.evaluateHandle(() => {
          const data = new DataTransfer();
          data.items.add(new File(["root"], "automatic-refresh.txt"));
          return data;
        });
        const response = page.waitForResponse((res) => res.request().method() === "PUT");
        await page.locator(".files-panel").dispatchEvent("drop", { dataTransfer: rootDrop });
        const written = await response;
        assert.equal(written.status(), 200);
        assert.equal(written.request().postDataJSON().workspaceId, "p/second/2");
        await refresh;
        workspaceRevision++;
        releaseRootRefresh();

        const switched = "工作区已切换，请刷新文件树后重试。";
        await page.locator(".file-tree-error").getByText(switched, { exact: true }).waitFor();
        const oldAssets = assets.and(page.locator('[data-file-upload-workspace="p/second/2"]'));
        await oldAssets.waitFor();
        assert.equal(await oldAssets.locator("xpath=ancestor::li[1]").getAttribute("aria-selected"), "true");
        await oldChild.waitFor();
        assert.equal(await page.locator(".file-tree-summary").count(), 0, "旧文件树不能显示新工作区的摘要");

        await selectFiles(payload("after-automatic-refresh.txt", image));
        await expectSummary("已上传 0 个文件，1 个失败");
        assert.equal(writes.at(-1).workspaceId, "p/second/2");
        assert.equal(files.has("assets/after-automatic-refresh.txt"), false);

        await page.locator(".file-tree-refresh").click();
        const newAssets = assets.and(page.locator('[data-file-upload-workspace="p/second/3"]'));
        await newAssets.waitFor();
        assert.notEqual(await newAssets.locator("xpath=ancestor::li[1]").getAttribute("aria-selected"), "true");
        await page.locator(".file-tree-summary").getByText("已隐藏 1 个依赖目录", { exact: true }).waitFor();
        assert.equal(await page.locator(".file-tree-error").count(), 0);
        await expectUploadTitle("上传文件到项目根目录");
        await newAssets.click();
        await uploadAndCheckPath("after-manual-refresh.txt", "assets/after-manual-refresh.txt");
        assert.equal(writes.at(-1).workspaceId, "p/second/3");
      } finally {
        releaseRootRefresh();
      }
    }
    assert.deepEqual(errors, []);
    console.log(`PASS: ${mobile ? "mobile" : "desktop"} picker targets, binary bytes, conflicts, row/arrow drops, lock, workspace switch, stale pickers`);
  } finally {
    await context.close();
  }
}

async function verifyFileWorkspace() {
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  const page = await context.newPage();
  const stored = new Map([["workspace-a", "原工作区正文"], ["workspace-b", "新工作区正文"]]);
  const calls = [];
  let workspaceId = "workspace-a";
  let filePath = "review.md";
  let formerTargetPath;
  let caseInsensitive = false;
  let delayedAction;
  const delayNext = (action) => {
    let release;
    const ready = new Promise((resolve) => { release = resolve; });
    delayedAction = { action, ready };
    return release;
  };
  await page.route("**/api/**", async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    const action = url.pathname.split("/").at(-1);
    const expected = url.searchParams.get("workspaceId");
    calls.push({ action, expected, workspaceId });
    let status = 200;
    let data;
    if (expected && expected !== workspaceId) {
      status = 409;
      data = { error: "工作区已切换，请刷新文件树后重试。", code: "workspace_changed" };
    } else if (action === "tree") {
      data = { workspaceId, entries: [
        { name: "docs", path: "docs", isDir: true },
        ...(filePath ? [{ name: filePath, path: filePath, isDir: false }] : []),
        ...(formerTargetPath ? [{ name: formerTargetPath, path: formerTargetPath, isDir: false }] : []),
      ] };
    } else if (action === "read" || action === "stat") {
      const path = url.searchParams.get("path");
      const content = path === formerTargetPath ? "旧目标正文" : stored.get(workspaceId);
      const stat = { name: path, path, size: Buffer.byteLength(content), isText: true, mimeType: "text/plain" };
      data = action === "stat" ? stat : { content, stat, version: "same-version" };
    } else if (action === "write") {
      stored.set(workspaceId, req.postDataJSON().content);
      data = { status: "ok", version: "saved-version" };
    } else if (action === "rename" || action === "remove") {
      const body = action === "rename" ? req.postDataJSON() : null;
      if (action === "rename" && caseInsensitive && body.openPaths?.includes("TARGET.md")) {
        status = 409;
        data = { error: "目标路径下仍有打开的文件，请先关闭对应标签再重命名。", code: "file_tab_conflict" };
      } else {
        filePath = action === "rename" ? body.newPath : "";
        data = { status: "ok" };
      }
    } else {
      throw new Error(`Unexpected API ${url}`);
    }
    if (delayedAction?.action === action) {
      const { ready } = delayedAction;
      delayedAction = undefined;
      await ready;
    }
    await route.fulfill({ status, contentType: "application/json", body: JSON.stringify(data) });
  });

  const fileRow = (id, path = "review.md") => page.locator(`[data-file-upload-path="${path}"][data-file-upload-workspace="${id}"]`);
  const matchesAction = (req, action) => new URL(req.url()).pathname.endsWith(`/fs/${action}`);
  const preview = page.locator(".file-viewer-markdown");
  const alert = page.locator(".files-error");
  const readPreview = (value) => preview.getByText(value, { exact: true }).waitFor();
  const expectRejected = async (action, submit) => {
    const response = page.waitForResponse((res) => new URL(res.url()).pathname.endsWith(`/fs/${action}`));
    await submit();
    assert.equal((await response).status(), 409);
    await alert.getByText("工作区已切换，请刷新文件树后重试。", { exact: true }).waitFor();
    assert.deepEqual(calls.findLast((call) => call.action === action), { action, expected: "workspace-a", workspaceId: "workspace-b" });
  };

  try {
    await page.goto(`${base}/__file-upload-test?desktop=1`);
    const releaseFirstRead = delayNext("read");
    try {
      const firstRead = page.waitForRequest((req) => matchesAction(req, "read"));
      await fileRow("workspace-a").click();
      const staleRead = await firstRead;
      workspaceId = "workspace-b";
      await page.locator(".file-tree-refresh").click();
      await fileRow("workspace-b").waitFor();
      stored.set("workspace-a", "切回后的正文");
      workspaceId = "workspace-a";
      await page.locator(".file-tree-refresh").click();
      await fileRow("workspace-a").click();
      await readPreview("切回后的正文");
      assert.equal(calls.filter((call) => call.action === "read").length, 2);

      const lateRead = page.waitForResponse((res) => res.request() === staleRead);
      releaseFirstRead();
      await (await lateRead).finished();
      await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
      await readPreview("切回后的正文");
      assert.equal(await preview.getByText("原工作区正文", { exact: true }).count(), 0);
    } finally {
      releaseFirstRead();
    }
    assert.deepEqual(calls.findLast((call) => call.action === "read"), { action: "read", expected: "workspace-a", workspaceId: "workspace-a" });
    await page.getByRole("button", { name: "编辑", exact: true }).click();
    const editor = page.locator(".file-editor .cm-content");
    await editor.fill("原工作区未保存的草稿");
    await page.locator(".file-tab-dirty").waitFor();
    await page.evaluate(() => window.setOccupied(true));
    const readonlyEditor = page.locator(".file-editor-codemirror .cm-content");
    await readonlyEditor.waitFor();
    await page.locator(".file-editor-readonly").getByText("AI 运行中，编辑已锁定，未保存草稿已保留。", { exact: true }).waitFor();
    assert.equal(await page.locator(".file-editor-save").isDisabled(), true);
    assert.equal(await readonlyEditor.getAttribute("contenteditable"), "false");
    assert.equal(await page.locator(".file-tab-dirty").count(), 1);
    assert.equal(await page.evaluate(() => typeof window.fileNavigationGuard), "function");
    const writesWhileLocked = calls.filter((call) => call.action === "write").length;
    await page.locator(".file-editor-codemirror").click();
    await page.keyboard.press("Control+s");
    assert.equal(calls.filter((call) => call.action === "write").length, writesWhileLocked);
    await page.evaluate(() => window.setOccupied(false));
    await page.waitForFunction(() => document.querySelector(".file-editor-codemirror .cm-content")?.getAttribute("contenteditable") === "true");
    assert.equal(await page.locator(".file-tab-dirty").count(), 1);
    assert.equal(await page.locator(".file-editor-save").isDisabled(), false);

    workspaceId = "workspace-b";
    await expectRejected("write", () => page.locator(".file-editor-save").click());
    const docs = page.locator('[data-file-upload-path="docs"]');
    await docs.click({ button: "right" });
    await page.locator(".file-tree-context-menu button.danger").click();
    await expectRejected("remove", () => page.getByRole("dialog", { name: "确认删除" }).getByRole("button", { name: "删除", exact: true }).click());
    await page.getByRole("dialog", { name: "确认删除" }).getByRole("button", { name: "取消", exact: true }).click();

    await docs.click({ button: "right" });
    await page.locator(".file-tree-context-menu").getByRole("button", { name: "重命名", exact: true }).click();
    const rename = page.getByRole("dialog", { name: "重命名" });
    await rename.getByRole("textbox").fill("renamed");
    await expectRejected("rename", () => rename.getByRole("button", { name: "确认", exact: true }).click());
    await rename.getByRole("button", { name: "取消", exact: true }).click();

    await page.getByRole("button", { name: "新建目录", exact: true }).click();
    const mkdir = page.getByRole("dialog", { name: "新建目录" });
    await mkdir.getByRole("textbox").fill("new-folder");
    await expectRejected("mkdir", () => mkdir.getByRole("button", { name: "创建", exact: true }).click());
    await mkdir.getByRole("button", { name: "取消", exact: true }).click();

    await page.locator(".file-tree-refresh").click();
    await fileRow("workspace-b").click();
    await readPreview("新工作区正文");
    assert.deepEqual(calls.findLast((call) => call.action === "read"), { action: "read", expected: "workspace-b", workspaceId: "workspace-b" });
    assert.equal(await page.locator(".file-tab-dirty").count(), 0);
    await page.evaluate(() => window.fileNavigationGuard(() => {}));
    const discard = page.getByRole("dialog", { name: "放弃未保存的更改？" });
    await discard.getByText(/review\.md/).waitFor();
    await discard.getByRole("button", { name: "取消", exact: true }).click();

    workspaceId = "workspace-a";
    await page.locator(".file-tree-refresh").click();
    await fileRow("workspace-a").click();
    await readPreview("原工作区未保存的草稿");
    await page.locator(".file-tab-dirty").waitFor();
    await page.getByRole("button", { name: "编辑", exact: true }).click();
    const releaseSave = delayNext("write");
    try {
      const saving = page.waitForRequest((req) => matchesAction(req, "write"));
      await page.locator(".file-editor-save").click();
      await saving;
      assert.equal(await page.locator(".file-editor-cancel").isDisabled(), true);
      await fileRow("workspace-a").click({ button: "right" });
      await page.locator(".file-tree-context-menu").getByRole("button", { name: "重命名", exact: true }).click();
      const renameDuringSave = page.getByRole("dialog", { name: "重命名" });
      await renameDuringSave.getByRole("textbox").fill("saved.md");
      await renameDuringSave.getByRole("button", { name: "确认", exact: true }).click();
      await page.locator('[data-file-tab="saved.md"][aria-selected="true"]').waitFor();
      const saved = page.waitForResponse((res) => matchesAction(res, "write"));
      releaseSave();
      assert.equal((await saved).status(), 200);
    } finally {
      releaseSave();
    }
    await page.locator(".file-tab-dirty").waitFor({ state: "hidden" });
    await readPreview("原工作区未保存的草稿");
    assert.equal(stored.get("workspace-a"), "原工作区未保存的草稿");
    assert.equal(stored.get("workspace-b"), "新工作区正文");

    for (const action of ["rename", "remove"]) {
      await page.reload({ waitUntil: "domcontentloaded" });
      const oldPath = filePath;
      const row = fileRow("workspace-a", oldPath);
      const releaseRead = delayNext("read");
      try {
        const reading = page.waitForRequest((req) => matchesAction(req, "read"));
        await row.click();
        const staleRead = await reading;
        await row.click({ button: "right" });
        const menu = page.locator(".file-tree-context-menu");
        if (action === "rename") {
          await menu.getByRole("button", { name: "重命名", exact: true }).click();
          const dialog = page.getByRole("dialog", { name: "重命名" });
          await dialog.getByRole("textbox").fill("renamed.md");
          await dialog.getByRole("button", { name: "确认", exact: true }).click();
        } else {
          await menu.locator("button.danger").click();
          await page.getByRole("dialog", { name: "确认删除" }).getByRole("button", { name: "删除", exact: true }).click();
        }
        await row.waitFor({ state: "hidden" });
        await page.locator('[aria-busy="true"].files-empty').waitFor({ state: "hidden" });
        if (action === "rename") {
          await fileRow("workspace-a", "renamed.md").click();
          await readPreview("原工作区未保存的草稿");
        }
        const lateRead = page.waitForResponse((res) => res.request() === staleRead);
        releaseRead();
        await (await lateRead).finished();
        await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
        assert.equal(await page.locator(`[data-file-tab="${oldPath}"]`).count(), 0);
      } finally {
        releaseRead();
      }
    }

    filePath = "review.md";
    formerTargetPath = "target.md";
    const refreshTree = page.locator(".file-tree-refresh");
    const targetRow = fileRow("workspace-a", "target.md");
    await refreshTree.click();
    await targetRow.click();
    await readPreview("旧目标正文");
    await page.getByRole("button", { name: "编辑", exact: true }).click();
    await editor.fill("旧目标未保存的草稿");
    const targetTab = page.locator('[data-file-tab="target.md"]');
    await targetTab.locator(".file-tab-dirty").waitFor();
    formerTargetPath = undefined;
    await refreshTree.click();
    await targetRow.waitFor({ state: "hidden" });
    const sourceRow = fileRow("workspace-a");
    await sourceRow.click();
    await readPreview("原工作区未保存的草稿");
    const renameFile = async (row, name) => {
      await row.click({ button: "right" });
      await page.locator(".file-tree-context-menu").getByRole("button", { name: "重命名", exact: true }).click();
      const dialog = page.getByRole("dialog", { name: "重命名" });
      await dialog.getByRole("textbox").fill(name);
      await dialog.getByRole("button", { name: "确认", exact: true }).click();
      return dialog;
    };
    const renameCalls = calls.filter((call) => call.action === "rename").length;
    const targetConflict = await renameFile(sourceRow, "target.md");
    await alert.getByText("目标路径下仍有打开的文件，请先关闭对应标签再重命名。", { exact: true }).waitFor();
    assert.equal(calls.filter((call) => call.action === "rename").length, renameCalls);
    await targetConflict.getByRole("button", { name: "取消", exact: true }).click();
    await targetTab.locator(".file-tab-dirty").waitFor();
    await targetTab.locator("xpath=..").locator(".file-tab-close").click();
    await page.getByRole("dialog", { name: "放弃未保存的更改？" }).getByRole("button", { name: "放弃更改", exact: true }).click();
    await targetTab.waitFor({ state: "hidden" });
    await renameFile(sourceRow, "target.md");
    await targetRow.click();
    await readPreview("原工作区未保存的草稿");
    assert.equal(await targetTab.count(), 1);

    await targetTab.locator("xpath=..").locator(".file-tab-close").click();
    formerTargetPath = "TARGET.md";
    await refreshTree.click();
    const uppercaseRow = fileRow("workspace-a", "TARGET.md");
    await uppercaseRow.click();
    await readPreview("旧目标正文");
    await page.getByRole("button", { name: "编辑", exact: true }).click();
    await editor.fill("大写路径的草稿");
    const uppercaseTab = page.locator('[data-file-tab="TARGET.md"]');
    await uppercaseTab.locator(".file-tab-dirty").waitFor();
    formerTargetPath = undefined;
    filePath = "review.md";
    await refreshTree.click();
    await sourceRow.waitFor();
    caseInsensitive = true;
    const rejectedRename = page.waitForResponse((res) => matchesAction(res, "rename"));
    const aliasConflict = await renameFile(sourceRow, "target.md");
    assert.equal((await rejectedRename).status(), 409);
    await alert.getByText("目标路径下仍有打开的文件，请先关闭对应标签再重命名。", { exact: true }).waitFor();
    assert.equal(filePath, "review.md");
    await uppercaseTab.locator(".file-tab-dirty").waitFor();
    caseInsensitive = false;
    await aliasConflict.getByRole("button", { name: "确认", exact: true }).click();
    await sourceRow.waitFor({ state: "hidden" });
    assert.equal(filePath, "target.md");
    await uppercaseTab.locator(".file-tab-dirty").waitFor();

    await page.reload({ waitUntil: "domcontentloaded" });
    stored.set("workspace-a", '{"status":"saved"}');
    await targetRow.click();
    await preview.waitFor();
    await page.getByRole("button", { name: "编辑", exact: true }).click();
    await editor.fill('{"status":"draft"}');
    await targetTab.locator(".file-tab-dirty").waitFor();
    await renameFile(targetRow, "target.json");
    const jsonTab = page.locator('[data-file-tab="target.json"]');
    await jsonTab.locator(".file-tab-dirty").waitFor();
    await page.locator(".file-editor-save").click();
    await jsonTab.locator(".file-tab-dirty").waitFor({ state: "hidden" });
    await page.locator(".json-viewer").getByText('"draft"', { exact: true }).waitFor();
    assert.equal(await preview.count(), 0);
    assert.equal(stored.get("workspace-a"), '{"status":"draft"}');
    console.log("PASS: workspace isolation, drafts, save across rename, path reuse, and late file reads");
  } finally {
    await context.close();
  }
}

try {
  browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined });
  await verify(false);
  await verify(true);
  await verifyFileWorkspace();
} finally {
  await browser?.close();
  await server.close();
}
