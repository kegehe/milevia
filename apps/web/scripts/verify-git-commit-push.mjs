// 真实浏览器验证「提交并推送」和 GitHub Actions 分页。
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer, transformWithEsbuild } from "vite";

const entry = `
import React from "react";
import { createRoot } from "react-dom/client";
import { GitWorkbench } from "/src/features/git/GitWorkbench.tsx";
import "/src/style.css";
import "/src/git.css";
const request = async (path, init) => {
  const response = await fetch(path, init);
  const data = await response.json();
  if (!response.ok) throw Object.assign(new Error(data.error), { status: response.status, code: data.code });
  return data;
};
function Harness() {
  const [workspace] = React.useState({ projectID: "p", conversationId: "first" });
  return <GitWorkbench {...workspace} active
    mobile={new URLSearchParams(location.search).has("mobile")} request={request}
    fail={(message) => { document.getElementById("errors").textContent = message; }} />;
}
createRoot(document.getElementById("root")).render(<Harness />);
`;

const server = await createServer({
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  plugins: [{
    name: "git-commit-push-browser-test",
    resolveId(id) { if (id === "/__git-commit-push-test.tsx") return "\0git-commit-push-test.tsx"; },
    async load(id) {
      if (id === "\0git-commit-push-test.tsx") return (await transformWithEsbuild(entry, "test.tsx", { loader: "tsx", jsx: "automatic" })).code;
    },
    configureServer(vite) {
      vite.middlewares.use((req, res, next) => {
        if (!req.url.startsWith("/__git-commit-push-test?")) return next();
        res.setHeader("Content-Type", "text/html; charset=utf-8");
        res.end('<html><head><style>html,body,#root{height:100%;margin:0}.git-workbench{height:100%}</style></head><body><div id="errors"></div><div id="root"></div><script type="module" src="/__git-commit-push-test.tsx"></script></body></html>');
      });
    },
  }],
  server: { host: "127.0.0.1", port: 0 },
});
await server.listen();
const base = `http://127.0.0.1:${server.httpServer.address().port}`;
let browser;

async function verify({ mobile = false, pushFailure = false, commitFailure = false, detached = false, noUpstream = false, needsAttention = false, transportFailure = false } = {}) {
  const context = await browser.newContext({ viewport: mobile ? { width: 390, height: 844 } : { width: 1280, height: 900 } });
  const page = await context.newPage();
  const pageErrors = [];
  page.on("pageerror", (error) => pageErrors.push(error.message));
  const writes = [];
  let committed = false;
  let pushed = false;
  let tokenVersion = 1;
  await page.route("**/api/**", async (route) => {
    const req = route.request();
    const suffix = new URL(req.url()).pathname.split("/git/")[1];
    let data = [];
    let status = 200;
    if (req.method() === "POST") {
      const payload = req.postDataJSON();
      writes.push({ suffix, payload });
      if (suffix === "commits") {
        assert.equal(payload.message, "改了 README");
        if (transportFailure) {
          // 传输层失败：连接直接断掉（不是服务端回绝）—— fetch 会抛 TypeError
          await route.abort();
          return;
        }
        if (commitFailure) {
          await route.fulfill({ status: 202, contentType: "application/json", body: JSON.stringify({ operationId: "op-1", status: "failed", errorMessage: "没有可提交的已暂存改动" }) });
          return;
        }
        if (needsAttention) {
          await route.fulfill({ status: 202, contentType: "application/json", body: JSON.stringify({ operationId: "op-1", status: "needs_attention", errorMessage: "Git 操作已执行，但无法读取最新仓库状态" }) });
          return;
        }
        committed = true;
        tokenVersion = 2;
      } else if (suffix === "push") {
        assert.equal(payload.branch, "main");
        assert.equal(payload.remote, "origin");
        if (pushFailure) {
          await route.fulfill({ status: 202, contentType: "application/json", body: JSON.stringify({ operationId: "op-2", status: "failed", errorMessage: "推送被拒绝，远端有本地没有的提交" }) });
          return;
        }
        pushed = true;
        tokenVersion = 3;
      } else {
        throw new Error(`unexpected write: ${suffix}`);
      }
      data = { operationId: "op", status: "succeeded" };
      status = 202;
    } else if (suffix === "summary") {
      data = {
        repositoryState: "ready",
        stateToken: `token-${tokenVersion}`,
        head: { oid: committed ? "c".repeat(40) : "b".repeat(40), branch: "main", detached, upstream: noUpstream ? "" : "origin/main", ahead: pushed ? 0 : (committed ? 1 : 0), behind: 0 },
        worktree: { staged: committed ? 0 : 1, modified: 0, untracked: 0, deleted: 0, renamed: 0, conflicted: 0 },
        changes: committed ? [] : [{ path: "README.md", staged: true, modified: false, untracked: false }],
      };
    } else if (suffix === "conflicts") {
      data = { context: { operationType: "none" }, files: [] };
    } else if (suffix === "branches") {
      data = [{ name: "main", current: true, remote: false }];
    } else if (suffix === "operations") {
      data = [];
    }
    await route.fulfill({ status, contentType: "application/json", body: JSON.stringify(data) });
  });

  try {
    await page.goto(`${base}/__git-commit-push-test?${mobile ? "mobile=1" : "desktop=1"}`);
    const submit = page.getByRole("button", { name: /^提交( \d+ 个已暂存文件)?$/ });
    await submit.waitFor();

    // ⚠️ 手机端**没有**这个下拉箭头（移动端 DOM 是定稿契约，docs/41 §6.2）。
    const caret = page.getByRole("button", { name: "提交与推送方式", exact: true });
    if (mobile) {
      assert.equal(await page.locator("#git-tab-pr, #git-tab-ci").count(), 0);
      // 手机端：等页面稳定后再数 —— Vite 首次预构建依赖时会重载一次页面，
      // 那一次量到的是空 DOM（偶发失败就是这么来的）。
      await submit.waitFor();
      await page.waitForTimeout(300);
      assert.equal(await caret.count(), 0, "the dropdown trigger must not exist on mobile");
      console.log("PASS: mobile keeps the original commit button, no dropdown trigger");
      return;
    }
    await caret.waitFor();

    await page.getByRole("textbox", { name: "提交信息" }).fill("改了 README");
    // 等 React 把重渲染跑完 —— 否则量到的是「信息还空着」那一份（提交键是灰的）。
    await page.waitForFunction(() => document.querySelector(".git-commit-submit")?.disabled === false);
    // ⚠️ 还要等背景色**过渡完**：.primary 有 160ms 的 background 过渡，
    // 刚变成可用的那一帧算出来还是禁用态的灰绿色。
    await page.waitForFunction(() => {
      const node = document.querySelector(".git-commit-submit");
      return node !== null && getComputedStyle(node).backgroundColor === "rgb(200, 232, 90)";
    });
    // ── 视觉与几何：分裂按钮必须真的拼成一颗胶囊 ──
    // 提交键与箭头：同高、紧贴、左右圆角互补。
    const submitBox = await submit.boundingBox();
    const caretBox = await caret.boundingBox();
    assert.ok(Math.abs(submitBox.y - caretBox.y) < 1, "the caret must align with the submit button vertically");
    assert.ok(Math.abs(submitBox.height - caretBox.height) < 1, "the caret must have the same height as the submit button");
    assert.ok(Math.abs(submitBox.x + submitBox.width - caretBox.x) < 1, "the caret must sit right against the submit button");
    // border-radius 的顺序是 上左 上右 下右 下左：
    // 提交键左端圆右端方（方的那边交给箭头），箭头左端方右端圆。
    const submitRadius = await submit.evaluate((node) => getComputedStyle(node).borderRadius);
    const caretRadius = await caret.evaluate((node) => getComputedStyle(node).borderRadius);
    assert.match(submitRadius, /999px 0px 0px 999px/, `submit right corners must be square, got ${submitRadius}`);
    assert.match(caretRadius, /0px 999px 999px 0px/, `caret right corners must be round, got ${caretRadius}`);
    // 配色一致（同一颗黄绿色胶囊，不是两个颜色）。
    const submitBg = await submit.evaluate((node) => getComputedStyle(node).backgroundColor);
    const caretBg = await caret.evaluate((node) => getComputedStyle(node).backgroundColor);
    assert.equal(caretBg, submitBg, `the caret must match the submit button color (submit ${submitBg} vs caret ${caretBg})`);

    // 打开下拉菜单
    await caret.click();
    const menu = page.getByRole("menu", { name: "提交与推送方式", exact: true });
    await menu.waitFor();
    const item = page.getByRole("menuitem", { name: /提交并推送/ });
    await item.waitFor();
    assert.match(await item.textContent(), /提交并推送到 origin\/main/);
    // 弹层挂在 body 上（提交面板在 overflow:auto 的侧栏里，绝对定位会被裁掉）
    assert.equal(await page.evaluate(() => document.querySelector(".git-commit-menu")?.parentElement?.tagName), "BODY");
    // 菜单：整个落在视口内、不被侧栏裁掉。
    const menuBox = await menu.boundingBox();
    assert.ok(menuBox.width >= 200 && menuBox.width <= 320, `menu width ${menuBox.width} is off`);
    assert.ok(menuBox.x >= 0 && menuBox.y >= 0, "the menu must be fully inside the viewport");
    assert.ok(menuBox.y + menuBox.height <= 900, "the menu must not overflow the bottom of the viewport");

    if (detached) {
      // 游离指针推不了 —— 菜单项灰掉并说明原因
      assert.equal(await item.isDisabled(), true);
      assert.match(await item.textContent(), /游离指针状态无法推送/);
      console.log("PASS: detached HEAD disables the push entry with a reason");
      return;
    }

    await item.click();
    const dialog = page.getByRole("dialog", { name: "提交并推送", exact: true });
    await dialog.waitFor();
    await dialog.getByText("先创建提交，再推送，两步合成一次操作", { exact: true }).waitFor();
    await dialog.getByRole("button", { name: "确认提交并推送", exact: true }).click();

    if (commitFailure) {
      // 提交段失败：确认框**留着**（用户改好信息就能重试），且说清"什么都没发生"
      await dialog.getByText(/本地没有产生任何提交，可以直接重试/).waitFor();
      assert.equal(await dialog.getByRole("button", { name: "确认提交并推送", exact: true }).isDisabled(), false);
      assert.deepEqual(writes.map((write) => write.suffix), ["commits"]);
      console.log("PASS: a failed commit keeps the dialog open and says nothing was created");
      return;
    }
    if (needsAttention) {
      // 结果不确定：不能说"什么都没发生"，也不能让人就地重试（可能已经提交了）
      await page.getByText(/无法确认/).first().waitFor();
      assert.equal(await page.getByRole("dialog").count(), 0, "an unconfirmed commit must not leave the dialog open for a blind retry");
      console.log("PASS: an unconfirmed commit says so and does not invite a blind retry");
      return;
    }
    if (transportFailure) {
      // 传输层失败：服务端**可能**已经把提交建出来了 —— 不能说"什么都没发生"，
      // 确认框也必须收掉（留着它等于把"再提交一次"的按钮摆在用户面前）。
      await page.getByText(/提交是否落地无法确认/).waitFor();
      assert.equal(await page.getByRole("dialog").count(), 0, "a transport failure must close the dialog so the commit is not made twice");
      assert.deepEqual(writes.map((write) => write.suffix), ["commits"]);
      console.log("PASS: a transport failure says the outcome is unknown and closes the dialog");
      return;
    }
    if (pushFailure) {
      // 推送段失败：提交已在本地 —— 确认框必须收掉（否则再点一次就多一个提交）
      await page.getByText(/提交已在本地创建，不要重复提交/).waitFor();
      assert.equal(await page.getByRole("dialog").count(), 0, "a failed push must close the dialog so the commit is not made twice");
      assert.deepEqual(writes.map((write) => write.suffix), ["commits", "push"]);
      console.log("PASS: a failed push says the commit exists and closes the dialog");
      return;
    }

    // 成功：两段都跑过，第二个用**对账后重新签发**的令牌
    await page.getByText(/已提交，已推送/).waitFor();
    assert.deepEqual(writes.map((write) => write.suffix), ["commits", "push"]);
    assert.equal(writes[0].payload.stateToken, "token-1");
    assert.equal(writes[1].payload.stateToken, "token-2", "the push must use the token issued after the commit");
    assert.deepEqual(pageErrors, []);
    console.log("PASS: commit and push run in sequence with a relayed token");
  } finally {
    await context.close();
  }
}

async function verifyGitHubSetup() {
  const page = await browser.newPage();
  const missing = { status: 503, json: { code: "github_cli_missing", error: "需要安装 GitHub CLI。安装后刷新即可连接。" } };
  let checks = 0;
  let ciChecks = 0;
  let authorized = false;
  const waiting = { status: "waiting", attemptId: "setup", code: "ABCD-1234", url: "https://github.com/login/device" };
  let finishCheck;
  const pending = new Promise((resolve) => { finishCheck = resolve; });
  await page.route("**/api/projects/p/git/**", route => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith("/summary")) {
      return route.fulfill({ json: {
        repositoryState: "ready", stateToken: "token",
        head: { oid: "b".repeat(40), branch: "main", upstream: "origin/main", ahead: 0, behind: 0 },
        worktree: { staged: 0, modified: 0, untracked: 0, deleted: 0, renamed: 0, conflicted: 0 },
        changes: [],
      } });
    }
    if (path.endsWith("/conflicts")) return route.fulfill({ json: { context: { operationType: "none" }, files: [] } });
    return route.fulfill({ json: [] });
  });
  await page.route("**/api/projects/p/github/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith("/remotes")) return route.fulfill({ json: { remotes: [{ name: "origin", repo: "acme/example" }] } });
    if (path.endsWith("/actions/runs")) {
      return route.fulfill(++ciChecks === 1 ? missing : { json: { runs: [], hasMore: false } });
    }
    assert.ok(path.endsWith("/pulls"));
    checks++;
    if (checks === 2) await pending;
    if (checks <= 2) return route.fulfill(missing);
    if (checks === 3) return route.fulfill({ status: 401, json: { code: "github_auth_required", error: "请先连接 GitHub。" } });
    return route.fulfill({ json: { pulls: [], hasMore: false } });
  });
  await page.route(/\/api\/github\/login(?:\?|$)/, route => {
    if (route.request().method() === "POST") return route.fulfill({ json: waiting });
    const attempt = new URL(route.request().url()).searchParams.get("attemptId");
    return route.fulfill({ json: attempt === "setup" ? (authorized ? { status: "connected", attemptId: "setup" } : waiting) : { status: "idle" } });
  });
  try {
    await page.goto(base + "/__git-commit-push-test?github-setup=1");
    const pr = page.getByRole("tab", { name: "PR", exact: true });
    await pr.click();
    const card = page.locator(".github-ci-setup");
    const check = card.getByRole("button", { name: "重新检查" });
    await check.waitFor();
    assert.equal(await card.getByRole("link", { name: "安装 GitHub CLI" }).getAttribute("href"), "https://cli.github.com/");
    assert.equal(await card.getByRole("link", { name: /查看 PR/ }).getAttribute("href"), "https://github.com/acme/example/pulls");
    for (const [width, height] of [[1280, 800], [540, 500], [390, 700], [320, 480]]) {
      await page.setViewportSize({ width, height });
      const dimensions = await card.evaluate(node => {
        const panel = node.closest(".github-ci");
        const body = node.closest(".git-workbench-body");
        const rect = node.getBoundingClientRect();
        const bounds = panel.getBoundingClientRect();
        return {
          offset: rect.left + rect.width / 2 - (bounds.left + bounds.width / 2),
          overflow: Math.max(body.scrollWidth - body.clientWidth, node.scrollWidth - node.clientWidth),
        };
      });
      assert.ok(Math.abs(dimensions.offset) < 2 && dimensions.overflow <= 1, "setup layout at " + width + ": " + JSON.stringify(dimensions));
      if (width === 320) {
        const webLink = await card.getByRole("link", { name: /查看 PR/ }).boundingBox();
        assert.ok(webLink && webLink.y + webLink.height <= height, "the browser fallback should fit in the short window");
      }
    }
    await check.click();
    const checking = card.getByRole("button", { name: "检查中…" });
    await checking.waitFor();
    assert.ok(await checking.isDisabled());
    assert.equal(await checking.evaluate(node => node === document.activeElement), true);
    await page.keyboard.press("Enter");
    assert.equal(checks, 2);
    finishCheck();
    await card.getByRole("status").getByText(/仍未检测到/).waitFor();
    await check.click();
    await card.getByRole("button", { name: "连接 GitHub" }).click();
    await card.getByText("ABCD-1234", { exact: true }).waitFor();
    assert.equal(await card.getByRole("link", { name: "打开 GitHub 授权" }).getAttribute("href"), "https://github.com/login/device");
    authorized = true;
    const emptyPulls = page.getByText("这个仓库目前没有开放的 PR。", { exact: true });
    await emptyPulls.waitFor();
    await page.getByRole("tab", { name: "CI", exact: true }).click();
    assert.equal(await card.getByRole("link", { name: /查看 Actions/ }).getAttribute("href"), "https://github.com/acme/example/actions");
    await check.click();
    await page.getByText("没有符合条件的 Actions 运行记录。", { exact: true }).waitFor();
    await pr.click();
    await emptyPulls.waitFor();
    assert.equal(await card.count(), 0);
    console.log("PASS: GitHub CLI setup, browser links, narrow layouts, retry and login handoff");
  } finally {
    finishCheck();
    await page.close();
  }
}

async function verifyManagedGitHubConnection() {
  const page = await browser.newPage();
  page.setDefaultTimeout(8000);
  let posts = 0;
  let connected = false;
  let stalePRResponse = false;
  let authRequired = false;
  let authFailures = 0;
  let phase = { status: "idle", canInstall: true };
  const attempt = (status, data = {}) => ({ canInstall: true, attemptId: String(posts), status, ...data });
  await page.route("**/api/projects/p/**", route => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith("/summary")) return route.fulfill({ json: {
      repositoryState: "ready", stateToken: "token",
      head: { oid: "b".repeat(40), branch: "main" },
      worktree: { staged: 0, modified: 0, untracked: 0, deleted: 0, renamed: 0, conflicted: 0 },
      changes: [],
    } });
    if (path.endsWith("/conflicts")) return route.fulfill({ json: { context: { operationType: "none" }, files: [] } });
    if (path.endsWith("/remotes")) return route.fulfill({ json: { remotes: [{ name: "origin", repo: "acme/example" }] } });
    if (path.endsWith("/pulls") || path.endsWith("/actions/runs")) {
      if (authRequired) {
        authFailures++;
        return route.fulfill({ status: 401, json: { code: "github_auth_required", error: "请重新连接 GitHub。" } });
      }
      const stale = path.endsWith("/pulls") && stalePRResponse;
      if (stale) stalePRResponse = false;
      return route.fulfill(connected && !stale ? { json: { pulls: [], runs: [], hasMore: false } } : {
        status: 503, json: { code: "github_cli_missing", error: "需要 GitHub CLI。" },
      });
    }
    return route.fulfill({ json: [] });
  });
  await page.route(/\/api\/github\/login(?:\?|$)/, route => {
    if (route.request().method() === "POST") {
      assert.equal(new URL(route.request().url()).searchParams.get("install"), "1");
      posts++;
      phase = attempt("preparing", { phase: "downloading", downloaded: 5, total: 10 });
      if (posts === 1) return route.abort();
    }
    return route.fulfill({ json: phase });
  });
  try {
    await page.goto(base + "/__git-commit-push-test?github-managed=1");
    const pr = page.getByRole("tab", { name: "PR", exact: true });
    await pr.click();
    const card = page.locator(".github-ci-setup");
    const connect = card.getByRole("button", { name: "连接 GitHub", exact: true });
    await connect.waitFor();
    assert.equal(await card.getByRole("link", { name: "手动安装" }).count(), 0);
    await connect.click();
    const progress = card.getByRole("progressbar", { name: "GitHub CLI 下载进度" });
    await progress.waitFor();
    assert.equal(await progress.getAttribute("value"), "5");
    phase = attempt("failed", { message: "GitHub CLI 下载包校验失败，请重试或手动安装。" });
    await card.getByRole("alert").getByText(/校验失败/).waitFor();
    assert.equal(await card.getByRole("link", { name: "手动安装" }).getAttribute("href"), "https://cli.github.com/");
    await connect.click();
    await progress.waitFor();
    await page.getByRole("tab", { name: "CI", exact: true }).click();
    await progress.waitFor();
    assert.equal(posts, 2, "switching tabs must resume the active download");
    phase = attempt("waiting", { code: "ABCD-1234", url: "https://github.com/login/device" });
    await card.getByText("ABCD-1234", { exact: true }).waitFor();
    connected = true;
    phase = attempt("connected");
    await page.getByText("没有符合条件的 Actions 运行记录。", { exact: true }).waitFor();
    stalePRResponse = true;
    await pr.click();
    await page.getByText("这个仓库目前没有开放的 PR。", { exact: true }).waitFor();
    assert.equal(posts, 2, "installation and authorization use the same connection request");
    authRequired = true;
    const checkedAuth = page.waitForResponse(response =>
      response.url().includes("/actions/runs") && response.status() === 401 && authFailures === 2);
    await page.getByRole("tab", { name: "CI", exact: true }).click();
    await checkedAuth;
    await card.getByText("请重新连接 GitHub。", { exact: true }).waitFor();
    assert.equal(authFailures, 2, "a historical success triggers only one recheck when authorization is no longer valid");
    assert.equal(posts, 2, "a read-only recheck must not open a new authorization attempt");
    console.log("PASS: GitHub response-loss recovery, integrity failure retry, tab switch and completed-connection refresh");
  } finally {
    await page.close();
  }
}

async function verifyActionsRetry() {
  const page = await browser.newPage();
  const duplicateKeys = [];
  const requestedPages = [];
  let pullRequests = 0;
  await page.route("**/api/projects/p/git/**", route => route.fulfill({ status: 503, json: { error: "Git unavailable" } }));
  page.on("console", (message) => {
    if (message.text().includes("same key")) duplicateKeys.push(message.text());
  });
  await page.route("**/api/projects/p/github/**", (route) => {
    const url = new URL(route.request().url());
    if (url.pathname.endsWith("/remotes")) return route.fulfill({ json: { remotes: [{ name: "origin", repo: "acme/example" }] } });
    if (url.pathname.endsWith("/pulls")) {
      pullRequests++;
      return route.fulfill({ json: { pulls: [], hasMore: false } });
    }
    const pageNumber = Number(url.searchParams.get("page"));
    requestedPages.push(pageNumber);
    if (pageNumber === 2 && requestedPages.length === 2) {
      return route.fulfill({ status: 502, json: { error: "读取第 2 页失败" } });
    }
    return route.fulfill({ json: {
      runs: [{ id: pageNumber, name: `Workflow ${pageNumber}`, status: "completed", conclusion: "success", event: "push", runNumber: pageNumber, runAttempt: 1 }],
      hasMore: pageNumber === 1,
    } });
  });
  try {
    await page.goto(`${base}/__git-commit-push-test?actions=1`);
    const pr = page.getByRole("tab", { name: "PR", exact: true });
    const ci = page.getByRole("tab", { name: "CI", exact: true });
    await pr.click();
    await page.getByRole("tabpanel", { name: "PR" }).getByText("这个仓库目前没有开放的 PR。", { exact: true }).waitFor();
    assert.deepEqual(requestedPages, []);
    await page.setViewportSize({ width: 480, height: 800 });
    await pr.press("ArrowRight");
    await page.getByRole("tabpanel", { name: "CI" }).waitFor();
    assert.equal(await ci.getAttribute("aria-selected"), "true");
    assert.equal(await page.locator("#git-view-pr").count(), 0);
    const firstRun = page.getByText("Workflow 1", { exact: true });
    await firstRun.waitFor();
    await page.getByRole("button", { name: "加载更多 Actions" }).click();
    const alert = page.getByRole("alert").filter({ hasText: "读取第 2 页失败" });
    await alert.waitFor();
    assert.ok(await firstRun.isVisible());
    await alert.getByRole("button", { name: "重试 Actions" }).click();
    await page.getByText("Workflow 2", { exact: true }).waitFor();
    assert.ok(await firstRun.isVisible());
    assert.deepEqual(requestedPages, [1, 2, 2]);
    await page.route("**/api/github/login", route => route.fulfill({ json: { status: "idle" } }));
    await page.route("**/github/actions/runs?*", route => route.fulfill({
      status: 403, json: { code: "github_permission", error: "缺少 Actions 权限" },
    }), { times: 1 });
    await page.getByRole("button", { name: "刷新 Actions" }).click();
    await page.getByRole("button", { name: "连接 GitHub" }).waitFor();
    await page.getByRole("button", { name: "重新检查权限" }).click();
    await firstRun.waitFor();
    assert.deepEqual(requestedPages, [1, 2, 2, 1]);
    assert.equal(pullRequests, 1);
    assert.deepEqual(duplicateKeys, []);
    console.log("PASS: Actions keeps loaded runs and retries the failed page");
  } finally {
    await page.close();
  }
}

async function verifyGitHubWorkbench() {
  const page = await browser.newPage({ viewport: { width: 900, height: 760 } });
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  const firstHead = "a".repeat(40);
  const nextHead = "b".repeat(40);
  const baseSha = "c".repeat(40);
  let head = firstHead;
  let created = false;
  let merged = false;
  let attempt = 1;
  let checkRunning = true;
  let focusedLogRequests = 0;
  let creates = 0;
  let pushed = false;
  let inlineComment;
  let pullDescription = "改动说明";
  let edits = 0;
  let dispatchID;
  let selectedRemote = "upstream";
  let workflowPageTwoRequests = 0;
  let jobPageTwoRequests = 0;
  let cancelState = "in_progress";
  const writes = [];
  const pull = () => ({
    number: 17, title: "改善界面", state: merged ? "closed" : "open", draft: false,
    head: { ref: "feature/ux", sha: head, repo: { full_name: "fork/example" } }, base: { ref: "main" },
  });
  const run = () => ({
    id: 71, name: "合并前回归检查", runNumber: 31, runAttempt: attempt, status: "completed",
    conclusion: attempt === 1 ? "failure" : "success", event: "pull_request", headBranch: "feature/ux",
    pullRequests: [{ number: 17, repoURL: "https://api.github.com/repos/acme/example" }],
  });
  await page.route("**/api/projects/p/git/**", (route) => {
    const pathname = new URL(route.request().url()).pathname;
    if (pathname.endsWith("/summary")) return route.fulfill({ json: {
      repositoryState: "ready", stateToken: pushed ? "pushed-token" : "source-token",
      head: { oid: firstHead, branch: "feature/ux", detached: false, upstream: "origin/feature/ux", ahead: pushed ? 0 : 1, behind: 0 },
      worktree: { staged: 0, modified: 0, untracked: 0, deleted: 0, renamed: 0, conflicted: 0 }, changes: [],
    } });
    if (pathname.endsWith("/conflicts")) return route.fulfill({ json: { context: { operationType: "none" }, files: [] } });
    if (pathname.endsWith("/push")) {
      assert.deepEqual(route.request().postDataJSON(), {
        remote: "origin", branch: "feature/ux", setUpstream: false, expectedHead: firstHead, expectedRepo: "fork/example", stateToken: "source-token",
      });
      pushed = true;
      writes.push("push");
      return route.fulfill({ status: 202, json: { operationId: "fixture", status: "succeeded" } });
    }
    return route.fulfill({ json: [] });
  });
  await page.route("**/api/projects/p/github/**", async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const path = url.pathname.split("/github/")[1];
    const post = request.method() === "POST";
    if (path === "remotes") return route.fulfill({ json: { remotes: [{ name: selectedRemote, repo: "acme/example" }] } });
    if (path === "pull-creation") return route.fulfill({ json: {
      workspaceId: "worktree", branch: "feature/ux", head, upstream: "origin/feature/ux", defaultBranch: "main",
      pushRemotes: [{ name: "origin", repo: "fork/example" }],
    } });
    if (path === "pulls" && !post) return route.fulfill({ json: { pulls: created && !merged ? [pull()] : [], hasMore: false } });
    if (path === "pulls" && post) {
      creates++;
      const payload = request.postDataJSON();
      assert.equal(payload.source.repo, "fork/example");
      assert.equal(payload.base, "main");
      assert.equal(payload.headSha, firstHead);
      if (!pushed) return route.fulfill({ status: 409, json: { code: "github_push_needed", error: "请先核对并推送当前分支。" } });
      created = true;
      return route.fulfill({ status: 201, json: { pull: pull() } });
    }
    if (path === "pulls/17") return route.fulfill({ json: {
      title: pull().title, body: pullDescription, state: merged ? "MERGED" : "OPEN", isDraft: false, viewerCanUpdate: true,
      headRefOid: head, baseRefOid: baseSha, headRefName: "feature/ux", baseRefName: "main", viewer: "fixture",
      mergeMethods: ["squash"], mergeBlocked: merged ? "此 PR 已结束。" : "", mergeCommit: merged ? { oid: baseSha } : null,
    } });
    if (path === "pulls/17/files") return route.fulfill({ json: { items: [
      { filename: "README.md", patch: "@@ -0,0 +1 @@\n+说明", status: "modified", additions: 1, deletions: 0 },
    ], hasMore: false } });
    if (path === "pulls/17/operation") {
      const payload = request.postDataJSON();
      if (payload.action === "edit") {
        assert.deepEqual(payload.original, { title: "改善界面", body: pullDescription });
        if (++edits === 1) {
          pullDescription = "GitHub 上更新的说明";
          return route.fulfill({ status: 409, json: { code: "github_stale", error: "PR 标题或说明已被修改" } });
        }
        pullDescription = payload.body;
        return route.fulfill({ json: {} });
      }
      assert.equal(payload.action, "line_comment");
      assert.equal(payload.head, firstHead);
      assert.equal(payload.side, "RIGHT");
      assert.equal(payload.line, 1);
      inlineComment = { id: 313, path: payload.path, line: payload.line, body: payload.body, user: "fixture" };
      return route.fulfill({ status: 202, json: { state: "accepted" } });
    }
    if (path === "pulls/17/comments") return route.fulfill({ json: { items: inlineComment ? [inlineComment] : [], hasMore: false } });
    if (path === "pulls/17/checks") return route.fulfill({ json: { checks: [
      { id: "frontend", name: "前端测试", status: "completed", conclusion: "failure", runId: 71, jobId: 91 },
    ] } });
    if (path === "actions/runs/71") {
      const focused = url.searchParams.get("job") === "91";
      const selectedAttempt = focused ? 1 : Number(url.searchParams.get("attempt") || attempt);
      const running = focused && checkRunning;
      const conclusion = running ? undefined : selectedAttempt === 1 ? "failure" : "success";
      const status = running ? "in_progress" : "completed";
      const job = { id: selectedAttempt === 1 ? 91 : 92, name: "前端测试", status, conclusion,
        steps: [{ name: "执行测试", status, conclusion }] };
      return route.fulfill({ json: { run: { ...run(), ...(running ? { status, conclusion } : {}) },
        attempt: selectedAttempt, attemptStatus: status, attemptConclusion: conclusion, hasMore: focused,
        jobs: focused ? [{ id: 95, name: "其他 Job", status: "completed", conclusion: "success", steps: [] }] : [job],
        selectedJob: focused ? job : null,
      } });
    }
    if (path === "actions/runs/71/jobs/91/log") {
      focusedLogRequests++;
      assert.equal(checkRunning, false);
      assert.equal(url.searchParams.get("attempt"), "1");
      return route.fulfill({ json: { log: "fixture failure from Job" } });
    }
    if (path === "actions/runs/71/operation") {
      assert.deepEqual(request.postDataJSON(), { action: "rerun-failed-jobs", attempt: 1 });
      writes.push("rerun");
      attempt++;
      return route.fulfill({ status: 202, json: { state: "accepted" } });
    }
    if (path === "pulls/17/merge") {
      const payload = request.postDataJSON();
      assert.deepEqual(payload, { method: "squash", head, base: "main", baseSha, viewer: "fixture" });
      if (head === firstHead) {
        head = nextHead;
        return route.fulfill({ status: 409, json: { code: "github_stale", error: "PR 的源提交已变化，请刷新后重新确认。" } });
      }
      merged = true;
      writes.push("merge");
      return route.fulfill({ json: { state: "MERGED", mergeCommit: { oid: baseSha } } });
    }
    const pushRun = { ...run(), id: 72, name: "Push 验证", displayTitle: "Push 验证", event: "push", runAttempt: 1,
      runNumber: 32, conclusion: "failure", pullRequests: [] };
    if (path === "actions/runs/72") {
      const page = url.searchParams.get("page");
      if (page === "2") {
        jobPageTwoRequests++;
        if (jobPageTwoRequests === 1) return route.fulfill({ status: 502, json: { error: "Job 第 2 页读取失败" } });
        return route.fulfill({ json: { run: pushRun, attempt: 1, hasMore: false,
          jobs: [{ id: 94, name: "后续 Job", status: "completed", conclusion: "success", steps: [] }] } });
      }
      assert.equal(page, "1");
      return route.fulfill({ json: { run: pushRun, attempt: 1, hasMore: true,
        jobs: [{ id: 93, name: "Push 测试", status: "completed", conclusion: "failure", steps: [] }] } });
    }
    if (path === "actions/runs/72/jobs/93/log") return route.fulfill({ json: { log: "fixture failure from push" } });
    const cancelRun = { ...pushRun, id: 73, runNumber: 33, name: "可取消的运行", displayTitle: "可取消的运行",
      status: cancelState, conclusion: cancelState === "completed" ? "cancelled" : undefined };
    if (path === "actions/runs/73") return route.fulfill({ json: {
      run: cancelRun, attempt: 1, attemptStatus: cancelRun.status, attemptConclusion: cancelRun.conclusion, jobs: [], hasMore: false,
    } });
    if (path === "actions/runs/73/operation") {
      assert.equal(cancelState, "in_progress");
      assert.deepEqual(request.postDataJSON(), { action: "cancel", attempt: 1 });
      writes.push("cancel");
      cancelState = "completed";
      return route.fulfill({ status: 202, json: { state: "accepted" } });
    }
    if (path === "actions/runs") return route.fulfill({ json: { runs: [run(), pushRun, cancelRun], hasMore: false } });
    if (path === "actions/workflows") {
      if (url.searchParams.get("page") === "2") {
        workflowPageTwoRequests++;
        if (workflowPageTwoRequests === 1) return route.fulfill({ status: 502, json: { error: "第 2 页读取失败" } });
        return route.fulfill({ json: { items: [{ id: 55, name: "另一项测试", path: ".github/workflows/other.yml", state: "active" }], hasMore: false } });
      }
      return route.fulfill({ json: { items: [{ id: 54, name: "回归测试", path: ".github/workflows/test.yml", state: "active" }], hasMore: true } });
    }
    if (path === "actions/workflows/54/dispatch") {
      const payload = request.postDataJSON();
      assert.equal(payload.ref, "feature/ux");
      assert.deepEqual(payload.inputs, { suite: "web" });
      assert.match(payload.requestId, /^[0-9a-f-]{36}$/);
      if (!dispatchID) {
        dispatchID = payload.requestId;
        writes.push("dispatch");
        return route.fulfill({ status: 409, json: { code: "github_outcome_unknown", error: "暂未确认触发结果" } });
      }
      assert.equal(payload.requestId, dispatchID);
      return route.fulfill({ status: 202, json: { state: "accepted" } });
    }
    errors.push("Unexpected route " + path);
    return route.fulfill({ status: 404, json: { error: "Unexpected test route" } });
  });
  try {
    await page.goto(base + "/__git-commit-push-test?github-workbench=1");
    await page.getByRole("tab", { name: "PR", exact: true }).click();
    await page.getByRole("button", { name: "新建 PR" }).click();
    await page.getByLabel("标题", { exact: true }).fill("改善界面");
    const create = page.getByRole("button", { name: "创建 PR", exact: true });
    await create.click();
    await page.getByRole("button", { name: "推送源分支" }).click();
    await page.getByRole("dialog").getByText("fork/example", { exact: true }).waitFor();
    await page.getByRole("dialog").getByRole("button", { name: "确认推送" }).click();
    await page.getByRole("dialog").waitFor({ state: "hidden" });
    await create.click();
    await page.getByRole("heading", { name: "#17 改善界面" }).waitFor();
    assert.equal(creates, 2);
    await page.getByRole("button", { name: "编辑", exact: true }).click();
    await page.getByLabel("PR 说明", { exact: true }).fill("我的说明草稿");
    await page.getByRole("button", { name: "保存 PR" }).click();
    await page.getByRole("alert").filter({ hasText: "PR 标题或说明已被修改" }).waitFor();
    const savePull = page.getByRole("button", { name: "保存 PR" });
    await savePull.waitFor();
    assert.equal(await savePull.isDisabled(), true);
    assert.equal(await page.getByLabel("PR 说明", { exact: true }).inputValue(), "我的说明草稿");
    await page.getByText("查看 GitHub 上的最新标题和说明", { exact: true }).click();
    await page.getByText("GitHub 上更新的说明", { exact: true }).waitFor();
    await page.getByRole("button", { name: "以最新内容为基准保留我的草稿" }).click();
    await savePull.click();
    await page.getByText("我的说明草稿", { exact: true }).waitFor();
    assert.equal(edits, 2);
    await page.getByRole("button", { name: "文件差异" }).click();
    await page.getByText("README.md", { exact: false }).click();
    await page.locator("pre").filter({ hasText: "+说明" }).waitFor();
    await page.getByRole("button", { name: "评论改动行" }).click();
    await page.getByRole("combobox", { name: "评论行" }).click();
    await page.getByRole("option", { name: "新增 · 第 1 行" }).click();
    await page.getByLabel("行评论", { exact: true }).fill("补充一下这个说明");
    await page.getByRole("button", { name: "提交行评论" }).click();
    await page.getByText("补充一下这个说明", { exact: true }).waitFor();
    await page.getByRole("button", { name: "检查", exact: true }).click();
    await page.getByRole("button", { name: "在 CI 查看" }).click();
    await page.getByText("Job 完成后可查看日志。", { exact: true }).waitFor();
    await page.getByText("执行测试 · 进行中", { exact: true }).waitFor();
    assert.equal(focusedLogRequests, 0);
    checkRunning = false;
    await page.getByRole("button", { name: "刷新运行", exact: true }).click();
    await page.getByText("fixture failure from Job", { exact: true }).waitFor();
    assert.equal(focusedLogRequests, 1);
    await page.getByRole("button", { name: "重跑失败 Job", exact: true }).click();
    await page.getByRole("button", { name: "确认重跑失败 Job", exact: true }).click();
    const runAttempts = page.getByRole("combobox", { name: "运行次数" });
    await runAttempts.getByText("第 2 次 · 最新").waitFor();
    await runAttempts.click();
    await page.getByRole("option", { name: "第 1 次", exact: true }).click();
    await page.getByText("#31 · feature/ux · 失败", { exact: true }).waitFor();
    assert.equal(await page.getByRole("button", { name: "重跑整次" }).count(), 0);
    await page.getByRole("button", { name: "查看 PR #17" }).click();
    await page.getByRole("button", { name: "合并 PR", exact: true }).click();
    await page.getByRole("button", { name: "确认合并", exact: true }).click();
    await page.getByRole("alert").filter({ hasText: "源提交已变化" }).waitFor();
    assert.deepEqual(writes, ["push", "rerun"]);
    await page.getByRole("button", { name: "合并 PR", exact: true }).click();
    await page.getByRole("button", { name: "确认合并", exact: true }).click();
    await page.getByText(/PR 已合并/).waitFor();
    await page.getByRole("tab", { name: "CI", exact: true }).click();
    await page.getByRole("button", { name: "返回运行列表" }).click();
    await page.getByRole("listitem").filter({ hasText: "Push 验证" }).getByRole("button", { name: "查看运行详情" }).click();
    await page.getByRole("button", { name: "查看日志", exact: true }).click();
    await page.getByText("fixture failure from push", { exact: true }).waitFor();
    await page.getByRole("button", { name: "加载更多 Job", exact: true }).click();
    await page.getByRole("alert").filter({ hasText: "Job 第 2 页读取失败" }).waitFor();
    await page.getByRole("button", { name: "重试读取运行" }).click();
    await page.getByText("后续 Job", { exact: true }).waitFor();
    await page.getByText("fixture failure from push", { exact: true }).waitFor();
    assert.equal(jobPageTwoRequests, 2);
    await page.getByRole("button", { name: "返回运行列表" }).click();
    await page.getByRole("listitem").filter({ hasText: "可取消的运行" }).getByRole("button", { name: "查看运行详情" }).click();
    await page.getByRole("button", { name: "取消运行", exact: true }).click();
    assert.equal(writes.includes("cancel"), false);
    await page.getByRole("button", { name: "确认取消运行", exact: true }).click();
    await page.getByText("#33 · feature/ux · 已取消", { exact: true }).waitFor();
    assert.equal(await page.getByRole("button", { name: "取消运行", exact: true }).count(), 0);
    await page.getByRole("button", { name: "返回运行列表" }).click();
    async function openDispatch() {
      await page.getByRole("button", { name: "手动触发", exact: true }).click();
    }
    async function confirmDispatch() {
      await page.getByRole("combobox", { name: "工作流", exact: true }).click();
      await page.getByRole("option", { name: /回归测试/ }).click();
      await page.getByLabel("分支或标签").fill("feature/ux");
      await page.getByLabel("工作流输入（JSON，可选）").fill('{"suite":"web"}');
      await page.getByRole("button", { name: "检查触发参数" }).click();
      await page.getByRole("button", { name: "确认触发" }).click();
    }
    await openDispatch();
    await page.getByRole("button", { name: "加载更多工作流" }).click();
    await page.getByRole("alert").filter({ hasText: "第 2 页读取失败" }).waitFor();
    await page.getByRole("button", { name: "重试工作流列表" }).click();
    await page.getByRole("button", { name: "加载更多工作流" }).waitFor({ state: "hidden" });
    await confirmDispatch();
    await page.getByRole("alert").filter({ hasText: "暂未确认触发结果" }).waitFor();
    selectedRemote = "mirror";
    await page.reload();
    await page.getByRole("tab", { name: "CI", exact: true }).click();
    await openDispatch();
    await confirmDispatch();
    await page.getByText(/已接收触发请求/).waitFor();
    assert.equal(workflowPageTwoRequests, 2);
    assert.deepEqual(writes, ["push", "rerun", "merge", "cancel", "dispatch"]);
    assert.deepEqual(errors, []);
    console.log("PASS: fork PR, CI logs and pagination retry, stale merge recovery, cancel confirmation, and dispatch deduplication after reload");
  } finally {
    await page.close();
  }
}

try {
  browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined });
  await verify();
  await verify({ mobile: true });
  await verify({ commitFailure: true });
  await verify({ needsAttention: true });
  await verify({ transportFailure: true });
  await verify({ pushFailure: true });
  await verify({ detached: true });
  await verify({ noUpstream: true });
  console.log("PASS: first push establishes the upstream");
  await verifyGitHubSetup();
  await verifyManagedGitHubConnection();
  await verifyActionsRetry();
  await verifyGitHubWorkbench();
} finally {
  await browser?.close();
  await server.close();
}

