// 真实手机面板 + 实际 REST→RPC 适配器；目标电脑回包由可控夹具提供。
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer } from "vite";

const probeID = "\0mobile-insights-probe";
const entry = `
import { createElement as h } from "react";
import { createRoot } from "react-dom/client";
import { MobileOptimizationPanel } from "/src/features/optimization/MobileOptimizationPanel.tsx";
import { createMobileInsightsRequest } from "/src/features/insights/mobile-insights-request.ts";
const mode = new URLSearchParams(location.search).get("mode");
const now = new Date().toISOString();
// 项目名可由 URL 覆盖：关闭键热区的长标题用例要另开一页量布局，不能停在短标题上。
const projectName = new URLSearchParams(location.search).get("name") || "目标项目";
const finding = { id: "00000000-0000-0000-0000-000000000001", projectId: "p", scanId: "s", type: "bug", severity: "high", title: "回归建议", summary: "检查真实交互", status: "open", createdAt: now };
const findings = mode === "slow-verify"
  ? [finding, { ...finding, id: "00000000-0000-0000-0000-000000000002", title: "另一条建议" }]
  : [finding];
const state = window.__insights = { calls: [], errors: [], scan: null, pendingLists: [] };
if (mode === "list-retry" || mode === "stale-delete") {
  state.scan = { id: "s", projectId: "p", status: "completed", findingsCount: 1, suppressedCount: 0, createdAt: now };
  state.failNextList = mode === "list-retry";
  state.openRevision = "original";
  state.changeScope = () => {
    findings.push({ ...finding, id: "00000000-0000-0000-0000-000000000002", title: "另一端新增建议" });
    state.openRevision = "changed";
  };
  state.startElsewhere = () => {
    state.scan = { ...state.scan, id: "other-scan", status: "running" };
  };
}
if (mode === "linked") {
  state.scan = { id: "s", projectId: "p", status: "completed", findingsCount: 1, suppressedCount: 0, createdAt: now };
  finding.linkedTaskStatus = "running";
  finding.linkedTaskTitle = "关联任务";
  state.finishLinkedTask = () => { finding.linkedTaskStatus = "done"; };
}
if (mode === "failed-with-history") {
  state.scan = { id: "new-scan", projectId: "p", status: "failed", error: "项目代码在分析中发生变化", findingsCount: 0, suppressedCount: 0, createdAt: now };
  state.verification = { id: "v", status: "failed", error: "写入分析结果失败，请重试", totalCount: 1, processedCount: 1, createdAt: now };
  finding.verificationResult = "pending";
  finding.verificationInterrupted = true;
}
const entries = [
  { id: "claude-code", name: "Claude Code", supportsProjectInsights: true },
  { id: "codex", name: "Codex", supportsProjectInsights: true },
  { id: "qoder", name: "Qoder CLI", supportsProjectInsights: true, projectInsightsLocalOnly: true },
  { id: "codebuddy", name: "CodeBuddy", supportsProjectInsights: false },
];
const adapter = createMobileInsightsRequest({ transport: async (op, params, timeoutMs) => {
  state.calls.push({ op, params, timeoutMs });
  let data = {};
  if (op === "insights.engines") {
    await new Promise(resolve => { state.releaseEngines = resolve; });
    if (mode === "error") return { ok: false, status: 503, error: "目标电脑状态读取失败" };
    data = { entries, runner: { id: "target", local: mode !== "ssh", agents: entries.map(entry => ({ id: entry.id, status: mode === "unavailable" || entry.id === "codex" ? "unavailable" : "ready" })) } };
  } else if (op === "insights.list") {
    if (state.failNextList) {
      state.failNextList = false;
      state.failedListCount = (state.failedListCount ?? 0) + 1;
      return { ok: false, status: 503, error: "建议列表暂不可用" };
    }
    if (mode === "slow-list" && state.scan?.status === "running") {
      await new Promise(resolve => state.pendingLists.push(resolve));
    }
    const events = (mode === "refresh-error" || mode === "slow-list") && state.scan
      ? [{ id: "e", seq: 1, level: "info", ts: now, message: "分析日志已恢复" }]
      : [];
    data = { defaultAgent: "codex", scan: state.scan, findings, events, hasScan: !!state.scan, suppressedCount: 0, openCount: findings.length, openRevision: state.openRevision, verification: state.verification };
  } else if (op === "insights.delete") {
    if (params.scope !== "open" || params.expectedOpenRevision !== state.openRevision) {
      return { ok: false, status: 409, error: "有效建议已发生变化，请刷新后重新确认删除范围" };
    }
    data = { deleted: findings.length, skipped: 0 };
    findings.length = 0;
  } else if (op === "insights.scan") {
    if (mode === "scan-rejected") return { ok: false, status: 409, error: "项目当前无法开始分析" };
    state.scan = { id: "s", projectId: "p", status: "running", findingsCount: 0, suppressedCount: 0, createdAt: now };
    if (mode === "scan-response-lost") throw new Error("启动响应连接中断");
    state.failNextList = mode === "refresh-error";
    data = state.scan;
  } else if (op === "insights.cancel") {
    state.scan.status = "cancelled";
  } else if (op === "insights.verify") {
    if (state.verification?.status === "running" || state.verifySubmitting) return { ok: false, status: 409, error: "该项目正在复核建议，请稍候再试" };
    if (mode === "slow-verify" && params.findingIds.length === 1) {
      state.verifySubmitting = true;
      await new Promise(resolve => { state.releaseVerify = resolve; });
      state.verifySubmitting = false;
      state.failNextList = true;
      state.verification = { id: "v", status: "running", message: "服务端正在复核", totalCount: 1, processedCount: 0, createdAt: now };
      state.finishVerify = () => { state.verification = null; };
    }
    for (const item of findings) {
      if (params.findingIds.length === 0 || params.findingIds.includes(item.id)) {
        item.verificationResult = "valid";
        item.verificationInterrupted = false;
      }
    }
    if (mode === "failed-with-history") state.verification = { ...state.verification, status: "completed", error: "" };
  } else throw new Error("unexpected operation: " + op);
  return { ok: true, status: 200, data: structuredClone(data) };
} });
createRoot(document.getElementById("root")).render(h(MobileOptimizationPanel, {
  project: { id: "p", name: projectName, runner: "target" }, defaultAgentID: "codex",
  request: adapter.request, fail: message => state.errors.push(message), onClose() {}, onAgentChange() {},
}));
`;

const server = await createServer({
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  cacheDir: fileURLToPath(new URL("../node_modules/.vite-mobile-insights-test", import.meta.url)),
  server: { host: "127.0.0.1", port: 0, hmr: false, ws: false },
  plugins: [{
    name: "mobile-insights-probe",
    resolveId(id) { if (id === "/mobile-insights-probe.js" || id === probeID) return probeID; },
    load(id) { if (id === probeID) return entry; },
    configureServer(vite) {
      vite.middlewares.use((req, res, next) => {
        if (!req.url?.startsWith("/__mobile_insights")) return next();
        res.setHeader("Content-Type", "text/html; charset=utf-8");
        res.end('<div id="root"></div><script type="module" src="/mobile-insights-probe.js"></script>');
      });
    },
  }],
});

let browser;
try {
  await server.listen();
  browser = await chromium.launch({ headless: true });
  const forbidden = [];
  const pageErrors = [];
  for (const mode of ["local", "ssh", "linked", "unavailable", "error", "refresh-error", "slow-list", "slow-verify", "scan-response-lost", "scan-rejected"]) {
    // local 这一轮按 360px 手机视口跑：关闭键热区的外扩量要在这里量（最窄的常见
    // 安卓宽度，按钮右侧只剩 16px 头栏内边距，热区不能溢出屏幕）。
    const page = await browser.newPage({ viewport: { width: mode === "local" ? 360 : 412, height: 915 } });
    page.setDefaultTimeout(8_000);
    if (mode === "slow-list" || mode === "slow-verify") await page.clock.install();
    page.on("pageerror", error => pageErrors.push(error.message));
    await page.route("**/api/**", route => {
      forbidden.push(route.request().url());
      return route.abort();
    });
    await page.goto(`http://127.0.0.1:${server.httpServer.address().port}/__mobile_insights?mode=${mode}`);
    await page.waitForFunction(() => typeof window.__insights?.releaseEngines === "function");
    // 关闭键的热区：视觉盒固定 32×32（与顶栏图标同档），可点范围必须靠 ::after 补到
    // 44×44。这里量的是**实际命中**，不是 CSS 文本：elementFromPoint 落在伪元素上会
    // 返回它的宿主按钮，所以四周各取内缩 1px 的点，必须四点都归这颗按钮；热区边界
    // 外 2px 则必须不归它（防止外扩量被顺手改大、压到标题或面板正文）。
    if (mode === "local") {
      const hit = await page.evaluate(() => {
        const button = document.querySelector(".mobile-optimization-header > button");
        if (!button) return null;
        const box = button.getBoundingClientRect();
        const after = getComputedStyle(button, "::after");
        const px = value => parseFloat(value) || 0;
        // inset 是"到各自边的距离"，负值即向外扩：left/top 取加、right/bottom 取减。
        const hot = {
          left: box.left + px(after.left),
          top: box.top + px(after.top),
          right: box.right - px(after.right),
          bottom: box.bottom - px(after.bottom),
        };
        const owns = (x, y) => document.elementFromPoint(x, y)?.closest("button") === button;
        const cx = (box.left + box.right) / 2;
        const cy = (box.top + box.bottom) / 2;
        return {
          width: box.width,
          height: box.height,
          position: after.position,
          content: after.content,
          hotWidth: hot.right - hot.left,
          hotHeight: hot.bottom - hot.top,
          inside: [owns(hot.left + 1, cy), owns(hot.right - 1, cy), owns(cx, hot.top + 1), owns(cx, hot.bottom - 1)],
          outsideRight: owns(hot.right + 2, cy),
        };
      });
      assert.ok(hit, "优化建议浮层应有右上角关闭键");
      assert.deepEqual([hit.width, hit.height], [32, 32], "关闭键视觉盒应保持 32×32");
      assert.equal(hit.position, "absolute", "热区必须由 ::after 绝对定位承担");
      assert.notEqual(hit.content, "none", "::after 必须有内容才可命中");
      assert.deepEqual([hit.hotWidth, hit.hotHeight], [44, 44], "关闭键可点范围应为 44×44");
      assert.deepEqual(hit.inside, [true, true, true, true], "44×44 热区四边都应命中关闭键");
      assert.equal(hit.outsideRight, false, "热区之外不应再算到关闭键");
      // 长项目名会把标题撑到占满剩余宽度（space-between 的间隙归零），热区左沿不能
      // 越过标题盒 —— 否则点标题最后一行的右端就会把浮层关掉。另开一页把项目名换成
      // 超长文本再量：直接改 React 管的 DOM 会留下失效的文本节点引用，不如重开一页。
      const longName = "超长项目名称".repeat(12);
      const longPage = await browser.newPage({ viewport: { width: 360, height: 915 } });
      longPage.setDefaultTimeout(8_000);
      longPage.on("pageerror", error => pageErrors.push(error.message));
      await longPage.route("**/api/**", route => {
        forbidden.push(route.request().url());
        return route.abort();
      });
      await longPage.goto(`http://127.0.0.1:${server.httpServer.address().port}/__mobile_insights?mode=local&name=${encodeURIComponent(longName)}`);
      await longPage.waitForFunction(() => typeof window.__insights?.releaseEngines === "function");
      const overlap = await longPage.evaluate(() => {
        const title = document.querySelector("#mobile-optimization-title");
        const button = document.querySelector(".mobile-optimization-header > button");
        if (!title || !button) return null;
        const box = button.getBoundingClientRect();
        return {
          text: title.textContent,
          titleRight: title.getBoundingClientRect().right,
          hotLeft: box.left + (parseFloat(getComputedStyle(button, "::after").left) || 0),
        };
      });
      await longPage.close();
      assert.ok(overlap, "应能读到标题与关闭键的布局盒");
      assert.equal(overlap.text, longName);
      assert.ok(overlap.titleRight <= overlap.hotLeft + 0.01,
        `长标题时热区不得伸进标题盒：标题右沿 ${overlap.titleRight}，热区左沿 ${overlap.hotLeft}`);
      // 顺手证明这条断言不是空的：长标题确实折满到预约的 6px 边界（差值应≈0）。
      assert.ok(overlap.hotLeft - overlap.titleRight <= 1,
        `标题与热区之间应只剩预约量（±1px）：标题右沿 ${overlap.titleRight}，热区左沿 ${overlap.hotLeft}`);
    }
    // S3：横幅「开始分析」只开抽屉，真正的启动按钮在抽屉里（引擎不可用时抽屉内如实说明）。
    const start = page.getByRole("button", { name: "开始分析", exact: true });
    const drawerStart = page.locator(".insights-drawer-start");
    const verifyAll = page.getByRole("button", { name: "验证全部建议", exact: true });
    await start.click();
    assert.equal(await drawerStart.isDisabled(), true, "探测完成前不能发起分析");
    await page.evaluate(() => window.__insights.releaseEngines());
    if (mode === "error" || mode === "unavailable") {
      await page.getByText(mode === "error" ? "目标电脑状态读取失败" : "当前环境没有可用的分析引擎", { exact: true }).waitFor();
      assert.equal(await drawerStart.isDisabled(), true);
      assert.equal(await verifyAll.isDisabled(), true);
      assert.equal(await page.getByRole("radio").count(), 0);
    } else {
      // 引擎探测期间查找类型的更改按钮会先出现，限定到引擎区再等待按钮。
      const engineBlock = page.locator(".insights-drawer-block").filter({
        has: page.getByText("分析引擎", { exact: true }),
      });
      await engineBlock.getByRole("button", { name: "更改", exact: true }).click();
      await page.locator('input[name="insight-agent"][value="claude-code"]').waitFor({ state: "attached" });
      assert.equal(await page.getByRole("radio").count(), mode === "ssh" ? 1 : 2);
      assert.equal(await page.locator('input[value="codex"]').count(), 0, "不可用工具不出现");
      assert.equal(await page.locator('input[value="codebuddy"]').count(), 0, "不支持分析的工具不出现");
      if (mode === "linked") {
        const convert = page.getByRole("button", { name: "添加到任务", exact: true });
        assert.equal(await convert.isDisabled(), true);
        await page.evaluate(() => window.__insights.finishLinkedTask());
        await page.waitForFunction(() => [...document.querySelectorAll("button")].some(button => button.textContent.trim() === "添加到任务" && !button.disabled), undefined, { timeout: 7000 });
      }
      await drawerStart.click();
      if (mode === "scan-rejected") {
        await page.waitForFunction(() => window.__insights.errors.includes("项目当前无法开始分析"));
        await drawerStart.and(page.locator(":enabled")).waitFor();
        assert.equal(await page.locator(".insights-scan-prog").count(), 0);
        console.log(`PASS mobile insights: ${mode}`);
        await page.close();
        continue;
      }
      const progress = page.locator(".insights-scan-prog");
      await progress.waitFor();
      assert.equal(await progress.locator(".insights-progress-log").count(), 0);
      await progress.locator(".insights-scan-log-toggle").click();
      const log = progress.locator(".insights-progress-log");
      await log.waitFor();
      if (mode === "slow-list") {
        await page.waitForFunction(() => window.__insights.pendingLists.length === 1);
        await page.clock.runFor(2_100);
        assert.equal(await page.evaluate(() => window.__insights.pendingLists.length), 1, "轮询应等待上一条列表响应");
        await page.evaluate(() => window.__insights.pendingLists.shift()());
      }
      if (mode === "refresh-error" || mode === "slow-list") await log.getByText("分析日志已恢复").waitFor();
      await page.getByRole("button", { name: "停止分析", exact: true }).click();
      await verifyAll.click();
      const firstCard = page.locator(".insight-card").filter({ hasText: "回归建议" });
      const firstVerify = firstCard.getByRole("button", { name: "重新验证", exact: true });
      if (mode === "slow-verify") {
        const otherVerify = page.locator(".insight-card").filter({ hasText: "另一条建议" })
          .getByRole("button", { name: "重新验证", exact: true });
        await otherVerify.waitFor();
        await firstVerify.and(page.locator(":enabled")).evaluate((first, other) => {
          first.click();
          other.click();
        }, await otherVerify.elementHandle());
        await page.waitForFunction(() => typeof window.__insights.releaseVerify === "function");
        await page.clock.runFor(2_100);
        assert.equal(await firstCard.getByRole("button", { name: "验证中…", exact: true }).isDisabled(), true);
        assert.equal(await otherVerify.isDisabled(), true, "提交复核时另一条建议应禁用");
        const batchBusy = page.getByRole("button", { name: "正在验证…", exact: true });
        assert.equal(await batchBusy.isDisabled(), true);
        await page.evaluate(() => window.__insights.releaseVerify());
        await page.waitForFunction(() => window.__insights.failedListCount === 1);
        await page.clock.runFor(2_100);
        await page.getByText("服务端正在复核").waitFor();
        assert.equal(await otherVerify.isDisabled(), true, "服务端复核期间应保持禁用");
        assert.equal(await batchBusy.isDisabled(), true);
        await page.evaluate(() => window.__insights.finishVerify());
        await page.clock.runFor(2_100);
        await otherVerify.and(page.locator(":enabled")).waitFor();
        await verifyAll.and(page.locator(":enabled")).waitFor();
      } else {
        await firstVerify.click();
      }
      await page.waitForFunction(() => window.__insights.calls.filter(call => call.op === "insights.verify").length === 2);
      const { calls, errors } = await page.evaluate(() => window.__insights);
      assert.deepEqual(errors, []);
      for (const op of ["insights.engines", "insights.scan", "insights.verify"]) {
        assert.ok(calls.filter(call => call.op === op).every(call => call.timeoutMs === 60_000));
      }
      assert.equal(calls.find(call => call.op === "insights.scan").params.agent, "claude-code");
      assert.deepEqual(calls.filter(call => call.op === "insights.verify").map(call => call.params.findingIds), [[], ["00000000-0000-0000-0000-000000000001"]]);
    }
    console.log(`PASS mobile insights: ${mode}`);
    await page.close();
  }
  const recoveryPage = await browser.newPage({ viewport: { width: 412, height: 915 } });
  recoveryPage.on("pageerror", error => pageErrors.push(error.message));
  await recoveryPage.clock.install();
  const probeURL = `http://127.0.0.1:${server.httpServer.address().port}/__mobile_insights`;
  await recoveryPage.goto(`${probeURL}?mode=list-retry`);
  await recoveryPage.getByText("无法读取优化建议").waitFor();
  assert.equal(await recoveryPage.getByText(/还没有分析记录/).count(), 0);
  await recoveryPage.getByRole("button", { name: "重试读取", exact: true }).click();
  await recoveryPage.getByText("回归建议", { exact: true }).waitFor();
  await recoveryPage.evaluate(() => window.__insights.startElsewhere());
  await recoveryPage.clock.runFor(8_100);
  await recoveryPage.getByRole("button", { name: "停止分析", exact: true }).waitFor();
  console.log("PASS mobile insights: initial list recovery and idle scan discovery");

  await recoveryPage.goto(`${probeURL}?mode=stale-delete`);
  await recoveryPage.getByText("回归建议", { exact: true }).waitFor();
  await recoveryPage.getByRole("button", { name: "多选", exact: true }).click();
  await recoveryPage.getByRole("button", { name: "全部删除", exact: true }).click();
  const dialog = recoveryPage.getByRole("dialog", { name: "删除全部有效建议" });
  await dialog.getByText(/确定删除当前全部 1 条/).waitFor();
  await recoveryPage.evaluate(() => window.__insights.changeScope());
  await dialog.getByRole("button", { name: "全部删除", exact: true }).click();
  await dialog.getByText("有效建议已发生变化，请刷新后重新确认删除范围").waitFor();
  await dialog.getByText(/确定删除当前全部 1 条/).waitFor();
  await dialog.getByRole("button", { name: "取消", exact: true }).click();
  await recoveryPage.getByText("另一端新增建议", { exact: true }).waitFor();
  await recoveryPage.getByRole("button", { name: "全部删除", exact: true }).click();
  await dialog.getByText(/确定删除当前全部 2 条/).waitFor();
  await dialog.getByRole("button", { name: "全部删除", exact: true }).click();
  await dialog.waitFor({ state: "hidden" });
  await recoveryPage.getByText("共 0 条有效建议", { exact: true }).waitFor();
  console.log("PASS mobile insights: stale destructive confirmation and fresh retry");

  await recoveryPage.goto(`${probeURL}?mode=failed-with-history`);
  await recoveryPage.getByText("分析未完成", { exact: true }).waitFor();
  await recoveryPage.getByText("建议复核未完成", { exact: true }).waitFor();
  const historicalCard = recoveryPage.locator(".insight-card").filter({ hasText: "回归建议" });
  await historicalCard.waitFor();
  assert.equal(await historicalCard.getByRole("button", { name: "添加到任务", exact: true }).isDisabled(), true);
  await recoveryPage.waitForFunction(() => typeof window.__insights.releaseEngines === "function");
  await recoveryPage.evaluate(() => window.__insights.releaseEngines());
  await historicalCard.getByRole("button", { name: "重新验证", exact: true }).click();
  await historicalCard.getByRole("button", { name: "添加到任务", exact: true }).and(recoveryPage.locator(":enabled")).waitFor();
  assert.equal(await recoveryPage.getByText("建议复核未完成", { exact: true }).count(), 0);
  console.log("PASS mobile insights: scan failure preserves history and interrupted verification can be retried");
  await recoveryPage.close();
  assert.deepEqual(forbidden, [], "手机面板不得依赖同源桌面 API");
  assert.deepEqual(pageErrors, []);
} finally {
  await browser?.close();
  await server.close();
}
