// 「全部添加为任务」弹层（F-1 彩底胶囊）真实渲染探针。
//
// 结构/同源断言在 src/features/insights/insights-addall.test.mjs（node 扫源码）；
// 纯函数行为在 insights-model.test.ts。这里守的是「接了线、行为也对」的那一半：
// 桌面 / 手机两个容器真的能开能关、胶囊读数与按钮数量算得对、截断时退化为
// 不带数量的「全部添加」并说出统计只含列表内、busy 态可用、遮罩按下+松开才关闭。
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer } from "vite";

const fixtureModule = "/__add-all-fixture.js";
const createdAt = "2026-11-21T02:00:00Z";
const finding = (id, type, verificationResult = "") => ({
  id, projectId: "p", scanId: "s", type, severity: "normal",
  title: `建议 ${id}`, summary: "说明", status: "open", createdAt, verificationResult,
});
// 5 条可见：bug 3（1 条复核中）、style 1、feature 1（复核中）；cleanup 空类型不渲染。
const findings = [
  finding("b1", "bug"),
  finding("b2", "bug"),
  finding("b3", "bug", "pending"),
  finding("s1", "style"),
  finding("f1", "feature", "pending"),
];

const fixture = `
import React, { useState } from "react";
import { createRoot } from "react-dom/client";
import { AddAllTasksDialog } from "/src/features/insights/AddAllTasksDialog.tsx";
import "/src/style.css";
import "/src/features/insights/insights.css";

const h = React.createElement;
const findings = ${JSON.stringify(findings)};

function Fixture() {
  const [scenario, setScenario] = useState(null);
  const [busy, setBusy] = useState(false);
  const [confirmations, setConfirmations] = useState(0);
  const confirm = async () => {
    setBusy(true);
    await new Promise((resolve) => setTimeout(resolve, 80));
    setConfirmations((value) => value + 1);
    setBusy(false);
    setScenario(null);
  };
  const failConfirm = async () => {
    setBusy(true);
    await new Promise((resolve) => setTimeout(resolve, 60));
    setBusy(false);
    throw new Error("模拟转换失败");
  };
  const dialogs = {
    desktop: h(AddAllTasksDialog, { mobile: false, findings, openCount: 5, busy, onConfirm: confirm, onCancel: () => setScenario(null) }),
    mobile: h(AddAllTasksDialog, { mobile: true, findings, openCount: 5, busy, onConfirm: confirm, onCancel: () => setScenario(null) }),
    "truncated-desktop": h(AddAllTasksDialog, { mobile: false, findings, openCount: 9, busy, onConfirm: confirm, onCancel: () => setScenario(null) }),
    "truncated-mobile": h(AddAllTasksDialog, { mobile: true, findings, openCount: 9, busy, onConfirm: confirm, onCancel: () => setScenario(null) }),
    "empty-desktop": h(AddAllTasksDialog, { mobile: false, findings: [], openCount: 2, busy, onConfirm: confirm, onCancel: () => setScenario(null) }),
    "empty-mobile": h(AddAllTasksDialog, { mobile: true, findings: [], openCount: 2, busy, onConfirm: confirm, onCancel: () => setScenario(null) }),
    "mobile-fail": h(AddAllTasksDialog, { mobile: true, findings, openCount: 5, busy, onConfirm: failConfirm, onCancel: () => setScenario(null) }),
  };
  return h("main", null,
    h("button", { onClick: () => setScenario("desktop") }, "桌面：常规"),
    h("button", { onClick: () => setScenario("mobile") }, "手机：常规"),
    h("button", { onClick: () => setScenario("truncated-desktop") }, "桌面：截断"),
    h("button", { onClick: () => setScenario("truncated-mobile") }, "手机：截断"),
    h("button", { onClick: () => setScenario("empty-desktop") }, "桌面：空列表"),
    h("button", { onClick: () => setScenario("empty-mobile") }, "手机：空列表"),
    h("button", { onClick: () => setScenario("mobile-fail") }, "手机：失败"),
    h("output", { id: "confirmations" }, confirmations),
    scenario && dialogs[scenario],
  );
}
createRoot(document.getElementById("root")).render(h(React.StrictMode, null, h(Fixture)));
`;

const server = await createServer({
  configFile: false,
  root: fileURLToPath(new URL("../", import.meta.url)),
  cacheDir: "node_modules/.vite-add-all-dialog-test",
  server: { host: "127.0.0.1", port: 0, hmr: false, ws: false },
  plugins: [{
    name: "add-all-dialog-fixture",
    resolveId(source) { if (source === fixtureModule) return source; },
    load(id) { if (id === fixtureModule) return fixture; },
  }],
});
let browser;
let page;
const pageErrors = [];
try {
  await server.listen();
  const base = `http://127.0.0.1:${server.httpServer.address().port}`;
  browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined });
  page = await browser.newPage({ viewport: { width: 1280, height: 900 } });
  page.setDefaultTimeout(10_000);
  page.on("pageerror", (error) => pageErrors.push(error.message));
  await page.route("**/__add-all-page", (route) => route.fulfill({
    contentType: "text/html",
    body: `<!doctype html><meta charset="utf-8"><div id="root"></div><script type="module" src="${fixtureModule}"></script>`,
  }));
  await page.goto(new URL("/__add-all-page", base).href, { waitUntil: "commit" });

  const scenario = async (name) => {
    await page.getByRole("button", { name, exact: true }).click();
  };

  // ── 桌面 · 常规 ──────────────────────────────────────────────────────
  await scenario("桌面：常规");
  const desktop = page.getByRole("dialog", { name: "全部添加为任务", exact: true });
  await desktop.waitFor();
  // 胶囊按类型渲染：bug 2 转换 + 跳 1；空类型 cleanup 不渲染。
  const bugPill = desktop.locator(".insight-addall-pill.insight-type-bug");
  assert.equal(await bugPill.count(), 1);
  assert.equal((await bugPill.innerText()).replace(/\s/g, ""), "2有bug跳1");
  assert.equal(await desktop.locator(".insight-addall-pill.insight-type-cleanup").count(), 0, "空类型不渲染胶囊");
  // feature 整类型复核中：胶囊保留（0 转换 + 跳 1）。
  const featurePill = desktop.locator(".insight-addall-pill.insight-type-feature");
  assert.equal((await featurePill.innerText()).replace(/\s/g, ""), "0可新增功能跳1");
  // 胶囊必须是 inline-flex（ConfirmDialog 的 message 包在 <p> 里，div 会是非法嵌套）。
  // 注意 computed display 会是 "flex"：flex item 的 inline-* 会被 blockify，所以要断言
  // CSSOM 里的 specified 值而不是 computed 值。
  const specifiedDisplay = await page.evaluate(() => {
    for (const sheet of Array.from(document.styleSheets)) {
      try {
        for (const rule of Array.from(sheet.cssRules ?? [])) {
          if (rule.selectorText === ".insight-addall-pill" && rule.style?.display) return rule.style.display;
        }
      } catch { /* 跨域忽略 */ }
    }
    return null;
  });
  assert.equal(specifiedDisplay, "inline-flex");
  // 确认按钮带换算后的条数：5 条有效 − 2 条复核中 = 3。
  const confirm = desktop.getByRole("button", { name: "全部添加（3 条）", exact: true });
  await confirm.click();
  await desktop.getByRole("button", { name: "正在添加…", exact: true }).waitFor();
  await desktop.waitFor({ state: "hidden" });
  assert.equal(await page.locator("#confirmations").textContent(), "1", "busy 结束后应提交一次并关闭");
  console.log("通过桌面容器：胶囊读数、空类型不渲染、确认按钮换算条数、busy 态");

  // ── 手机 · 常规 ──────────────────────────────────────────────────────
  await scenario("手机：常规");
  const sheet = page.locator(".insights-addall-sheet");
  await sheet.waitFor();
  assert.equal((await sheet.locator(".insight-addall-pill.insight-type-bug").innerText()).replace(/\s/g, ""), "2有bug跳1");
  const mobileConfirm = sheet.getByRole("button", { name: "全部添加（3 条任务）", exact: true });
  assert.ok(await mobileConfirm.isVisible());
  // 取消可关；重开后再验遮罩「按下与松开都在遮罩上」才关。
  await sheet.getByRole("button", { name: "取消", exact: true }).click();
  await sheet.waitFor({ state: "hidden" });
  await scenario("手机：常规");
  const backdrop = page.locator(".insights-drawer-backdrop");
  await backdrop.hover({ position: { x: 10, y: 10 } });
  await page.mouse.down();
  await page.mouse.up();
  await sheet.waitFor({ state: "hidden" });
  // 从抽屉内按下、拖到遮罩松手：不应关闭（选字操作 protection）。
  await scenario("手机：常规");
  const grab = page.locator(".insights-addall-sheet .insights-drawer-grab");
  await grab.hover();
  await page.mouse.down();
  await backdrop.hover({ position: { x: 10, y: 10 } });
  await page.mouse.up();
  await sheet.waitFor({ state: "visible", timeout: 1_000 }).catch(() => {});
  assert.ok(await sheet.isVisible(), "按下点在抽屉内时遮罩点击不应关闭");
  await sheet.getByRole("button", { name: "取消", exact: true }).click();
  await sheet.waitFor({ state: "hidden" });
  console.log("通过手机容器：抽屉渲染、取消、遮罩按下+松开规则");

  // ── 截断：统计只含列表内，必须说出来，按钮退化不带数量 ────────────────
  await scenario("桌面：截断");
  const truncated = page.getByRole("dialog", { name: "全部添加为任务", exact: true });
  await truncated.waitFor();
  assert.ok((await truncated.locator(".insight-addall-note").innerText()).includes("列表外还有 4 条"));
  await truncated.getByRole("button", { name: "全部添加", exact: true }).waitFor();
  assert.equal(await truncated.getByRole("button", { name: /全部添加（/ }).count(), 0, "截断时按钮不许带数量");
  await truncated.getByRole("button", { name: "取消", exact: true }).click();
  await scenario("手机：截断");
  const truncatedSheet = page.locator(".insights-addall-sheet");
  await truncatedSheet.waitFor();
  assert.ok((await truncatedSheet.locator(".insight-addall-note").innerText()).includes("列表外还有 4 条"));
  await truncatedSheet.getByRole("button", { name: "全部添加", exact: true }).waitFor();
  await truncatedSheet.getByRole("button", { name: "取消", exact: true }).click();
  console.log("通过截断场景：说明出现、按钮两端都退化为不带数量");

  // ── 手机端转换失败：错误行出现、弹层保持、无未处理 rejection ──────────
  await scenario("手机：失败");
  const failSheet = page.locator(".insights-addall-sheet");
  await failSheet.waitFor();
  await failSheet.getByRole("button", { name: "全部添加（3 条任务）", exact: true }).click();
  await failSheet.locator(".insight-addall-error").waitFor();
  assert.ok((await failSheet.locator(".insight-addall-error").innerText()).includes("模拟转换失败"));
  assert.ok(await failSheet.isVisible(), "失败后弹层应保持打开以便重试");
  await failSheet.getByRole("button", { name: "全部添加（3 条任务）", exact: true }).click();
  assert.ok(await failSheet.isVisible(), "busy 复位后可再次提交");
  await failSheet.getByRole("button", { name: "取消", exact: true }).click();
  await failSheet.waitFor({ state: "hidden" });
  console.log("通过手机端失败场景：错误行出现、弹层保持、busy 复位");

  // ── 空列表：胶囊一个都没有时退化为纯文案 ────────────────────────────
  await scenario("桌面：空列表");
  const empty = page.getByRole("dialog", { name: "全部添加为任务", exact: true });
  await empty.waitFor();
  assert.equal(await empty.locator(".insight-addall-pill").count(), 0);
  assert.ok((await empty.innerText()).includes("将把当前全部 2 条有效建议一次性添加为任务"));
  await empty.getByRole("button", { name: "取消", exact: true }).click();
  await scenario("手机：空列表");
  const emptySheet = page.locator(".insights-addall-sheet");
  await emptySheet.waitFor();
  assert.ok((await emptySheet.innerText()).includes("将把当前全部 2 条有效建议一次性添加为任务"));
  console.log("通过空列表场景：无胶囊时退化为纯文案");

  assert.deepEqual(pageErrors, [], "页面不应有未捕获错误");
  console.log("全部通过");
} catch (error) {
  if (pageErrors.length) console.error(pageErrors);
  if (page) console.error(await page.locator("body").innerText());
  throw error;
} finally {
  await browser?.close();
  await server.close();
}
