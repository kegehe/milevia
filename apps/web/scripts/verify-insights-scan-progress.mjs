// 「扫描进行中」进度块（方案 C 两端同源）真实渲染探针：
// 挂载真实 InsightsPanel（桌面/手机两变体），适配器驱动 running 态，验证
// 环形走秒真的在走、阶段流水线与事件推断一致、startedAt 缺省不猜 0、日志开关两端各按默认。
// 结构/接线断言在 insights-scan-progress.test.mjs（node 扫源码）。
import { fileURLToPath } from "node:url";
import { mkdirSync } from "node:fs";
import path from "node:path";
import assert from "node:assert/strict";
import { chromium } from "playwright";
import { createServer } from "vite";

const ROOT = "D:/projects/Programs/milevia";
mkdirSync(path.join(ROOT, ".tmp"), { recursive: true });

const probeID = "\0scan-progress-probe";
const now = new Date();
const startedAt = new Date(now.getTime() - 754_000); // 已跑 12:34
const iso = (d) => d.toISOString();
const finding = (id, type, severity, title) => ({
  id, projectId: "p", scanId: "s", type, severity, title,
  summary: "探针：该建议来自扫描结果列表。", status: "open", createdAt: iso(now),
});
const findings = [finding("f1", "bug", "high", "合并重复的轮询定时器"), finding("f2", "optimization", "normal", "导出报告的文件名含非法字符")];
// 事件推进到阶段 2（逐项核实）。
const events = [
  { id: "e1", seq: 1, level: "info", ts: iso(startedAt), message: "开始优化建议分析…" },
  { id: "e2", seq: 2, level: "info", ts: iso(startedAt), message: "第 1 轮：通读项目代码，收集候选发现…" },
  { id: "e3", seq: 3, level: "info", ts: iso(now), message: "第 1 轮完成，收集到 9 条候选发现" },
  { id: "e4", seq: 4, level: "info", ts: iso(now), message: "第 2 轮：逐项核实 9 条候选…" },
];
// 无 startedAt 的扫描：耗时必须显示 "--:--"（不猜 0），说明行不出现「已开始」。
const scanNoStart = { id: "s2", projectId: "p", status: "running", findingsCount: 0, suppressedCount: 0, createdAt: iso(now) };

const entry = `
import { createElement as h } from "react";
import { createRoot } from "react-dom/client";
import { InsightsPanel } from "/src/features/insights/InsightsPanel.tsx";
import "/src/style.css";
import "/src/features/insights/insights.css";

const variant = new URLSearchParams(location.search).get("variant") || "desktop";
const missingStart = new URLSearchParams(location.search).get("missingStart") === "1";
const scan = missingStart
  ? ${JSON.stringify(scanNoStart)}
  : ${JSON.stringify({ id: "s", projectId: "p", status: "running", findingsCount: 0, suppressedCount: 0, createdAt: iso(startedAt), startedAt: iso(startedAt) })};
const findings = ${JSON.stringify(findings)};
const events = ${JSON.stringify(events)};
const request = async (path) => {
  if (path === "/api/projects/p/insights") {
    return { defaultAgent: "claude-code", scan, findings, events, hasScan: true, suppressedCount: 0, openCount: findings.length, verification: null };
  }
  if (path === "/api/projects/p/insights/engines") {
    return { entries: [{ id: "claude-code", name: "Claude Code", supportsProjectInsights: true }], runner: { id: "local", local: true, agents: [{ id: "claude-code", status: "ready" }] } };
  }
  return {};
};
createRoot(document.getElementById("root")).render(h(InsightsPanel, {
  variant, projectID: "p", runnerID: "local",
  request, fail: () => {}, defaultAgentID: "claude-code", onAgentChange() {}, onOpenFile() {},
}));
`;

const server = await createServer({
  configFile: false,
  root: fileURLToPath(new URL("../", import.meta.url)),
  cacheDir: fileURLToPath(new URL("../node_modules/.vite-scan-progress-test", import.meta.url)),
  server: { host: "127.0.0.1", port: 0, hmr: false, ws: false },
  plugins: [{
    name: "scan-progress-probe",
    resolveId(id) { if (id === "/scan-progress-probe.js" || id === probeID) return probeID; },
    load(id) { if (id === probeID) return entry; },
    configureServer(vite) {
      vite.middlewares.use((req, res, next) => {
        if (!req.url?.startsWith("/__scan_progress")) return next();
        res.setHeader("Content-Type", "text/html; charset=utf-8");
        res.end('<!doctype html><meta charset="utf-8"><div id="root"></div><script type="module" src="/scan-progress-probe.js"></script>');
      });
    },
  }],
});

let browser;
try {
  await server.listen();
  const base = `http://127.0.0.1:${server.httpServer.address().port}/__scan_progress`;
  browser = await chromium.launch({ headless: true });

  const open = async (query) => {
    const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
    page.setDefaultTimeout(15_000);
    await page.goto(base + (query ?? ""), { waitUntil: "commit" });
    await page.locator(".insights-scan-prog").waitFor();
    return page;
  };

  // ── 桌面：环形走秒、阶段流水线、日志默认展开 ──
  {
    const page = await open();
    const center = page.locator(".insights-ring-center b");
    const first = await center.innerText();
    assert.match(first, /^\d{1,2}:\d{2}$/, "走秒读数应为 mm:ss（或 h:mm:ss）");
    await page.waitForTimeout(1_100);
    const second = await center.innerText();
    assert.notEqual(second, first, "环形中心走秒应每秒推进");
    // 阶段流水线与事件推断一致：4 段、第 3 段（下标 2）为 cur。
    const stages = page.locator(".insights-stages .insights-stage");
    assert.equal(await stages.count(), 4);
    assert.equal(await stages.nth(2).evaluate((el) => el.classList.contains("cur")), true, "事件推进到阶段 2 时第 3 段应为 cur");
    assert.equal(await stages.nth(0).evaluate((el) => el.classList.contains("done")), true);
    // 环填充 = (阶段+1)/4 = 75%。
    const fill = await page.locator(".insights-ring").evaluate((el) => el.style.getPropertyValue("--insights-ring-fill"));
    assert.equal(fill, "75%");
    // PC 日志默认展开，开关可收起。
    assert.ok(await page.locator(".insights-progress-log").isVisible(), "桌面端日志应默认展开");
    await page.getByRole("button", { name: "隐藏日志 ▴", exact: true }).click();
    assert.equal(await page.locator(".insights-progress-log").count(), 0, "收起后日志应移除");
    await page.close();
    console.log("通过桌面端：走秒推进、阶段流水线与事件一致、环填充、日志默认展开+开关");
  }

  // ── 手机：同一结构，日志默认折叠 ──
  {
    const page = await open("?variant=mobile");
    assert.match(await page.locator(".insights-ring-center b").innerText(), /^\d{1,2}:\d{2}$/);
    assert.equal(await page.locator(".insights-progress-log").count(), 0, "手机端日志应默认折叠");
    await page.getByRole("button", { name: "查看日志 ▾", exact: true }).click();
    assert.ok(await page.locator(".insights-progress-log").isVisible());
    await page.close();
    console.log("通过手机端：同源结构、日志默认折叠+开关");
  }

  // ── startedAt 缺省：--:--（不猜 0），说明行无「已开始」 ──
  {
    const page = await open("?missingStart=1");
    assert.equal(await page.locator(".insights-ring-center b").innerText(), "--:--");
    assert.equal(await page.getByText("已开始").count(), 0, "startedAt 读不到时不渲染开始时刻");
    await page.close();
    console.log("通过缺省场景：--:-- 不猜 0");
  }

  console.log("全部通过");
} catch (error) {
  console.error(error);
  throw error;
} finally {
  await browser?.close();
  await server.close();
}
