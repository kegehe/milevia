// 「切换模型」弹窗（方案③ 双栏卡阵）真实渲染探针：
// 挂载真实 MobileModelSheet + 真实 mobile-remote.css，18 条模型目录，验证
// ① 骨架限高后标题/头部完整可见、sheet 不超出视口；② 列表可滚动；
// ③ 分段推理强度与品牌徽标色；④ 自定义/空态不缩水。
// 结构断言在 src/features/remote/mobile-model-sheet.test.mjs。
import { fileURLToPath } from "node:url";
import { mkdirSync } from "node:fs";
import path from "node:path";
import assert from "node:assert/strict";
import { chromium } from "playwright";
import { createServer } from "vite";

const ROOT = "D:/projects/Programs/milevia";
mkdirSync(path.join(ROOT, ".tmp"), { recursive: true });

const probeID = "\0model-sheet-verify";
const models = {
  conversationId: "c", agentId: "claude-code", selected: "claude-opus-4-5", effective: "claude-opus-4-5",
  source: "cli_default", customAllowed: true, reasoningEffort: "medium",
  reasoningOptions: ["low", "medium", "high"], reasoningCustomAllowed: true,
  note: "切换后下一条消息生效。会话正在运行时不能换。",
  models: Array.from({ length: 18 }, (_, i) => ({
    id: ["claude-opus-4-5", "claude-opus-4-5-fast", "claude-sonnet-4-5", "claude-sonnet-4-5-thinking", "claude-haiku-4-5", "claude-opusplan-4-5", "gpt-5.4", "gpt-5.4-mini", "gemini-3-pro", "gemini-3-flash", "deepseek-v4", "deepseek-r2", "qwen3-max", "qwen3-coder", "kimi-k2.5", "glm-5", "glm-5-air", "doubao-1.8-pro"][i],
    label: ["Opus 4.5", "Opus 4.5 Fast", "Sonnet 4.5", "Sonnet 4.5 Thinking", "Haiku 4.5", "Opus Plan Mode", "GPT-5.4", "GPT-5.4 Mini", "Gemini 3 Pro", "Gemini 3 Flash", "DeepSeek V4", "DeepSeek R2", "Qwen3 Max", "Qwen3 Coder", "Kimi K2.5", "GLM-5", "GLM-5 Air", "豆包 1.8 Pro"][i],
    description: i % 3 === 0 ? "示例描述一行" : "",
  })),
};

const entry = `
import { createElement as h } from "react";
import { createRoot } from "react-dom/client";
import { MobileModelSheet } from "/src/features/remote/MobileSessionDock.tsx";
import "/src/style.css";
import "/src/pages/mobile-remote.css";

const params = new URLSearchParams(location.search);
const loading = params.get("loading") === "1";
const customEffort = params.get("customEffort") === "1";
const noOptions = params.get("noOptions") === "1";
const models = loading ? null : { ...${JSON.stringify(models)}, reasoningEffort: customEffort ? "thinking" : ${JSON.stringify(models.reasoningEffort)}, reasoningOptions: noOptions ? [] : ${JSON.stringify(models.reasoningOptions)} };
const noop = () => {};
createRoot(document.getElementById("root")).render(h("div", { style: { minHeight: "100dvh", background: "#eef4f0" } },
  h(MobileModelSheet, { models, busy: false, onClose: noop, onSelect: noop, onReasoning: noop }),
));
`;

const server = await createServer({
  configFile: false,
  root: fileURLToPath(new URL("../", import.meta.url)),
  cacheDir: fileURLToPath(new URL("../node_modules/.vite-model-sheet-verify", import.meta.url)),
  server: { host: "127.0.0.1", port: 0, hmr: false, ws: false },
  plugins: [{
    name: "model-sheet-verify",
    resolveId(id) { if (id === "/model-sheet-verify.js" || id === probeID) return probeID; },
    load(id) { if (id === probeID) return entry; },
    configureServer(vite) {
      vite.middlewares.use((req, res, next) => {
        if (!req.url?.startsWith("/__model_sheet_verify")) return next();
        res.setHeader("Content-Type", "text/html; charset=utf-8");
        res.end('<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><div id="root"></div><script type="module" src="/model-sheet-verify.js"></script>');
      });
    },
  }],
});

let browser;
let page;
try {
  await server.listen();
  const base = `http://127.0.0.1:${server.httpServer.address().port}/__model_sheet_verify`;
  browser = await chromium.launch({ headless: true });
  page = await browser.newPage({ viewport: { width: 412, height: 915 } });
  page.setDefaultTimeout(15_000);
  await page.goto(base, { waitUntil: "commit" });
  await page.locator(".mobile-model-sheet").waitFor();
  await page.waitForTimeout(300);

  // ① 骨架限高：sheet 不超出视口，标题完整可见（这就是本轮要修的 bug）。
  const metrics = await page.evaluate(() => {
    const sheet = document.querySelector(".mobile-model-sheet");
    const title = document.querySelector("#mobile-model-title");
    const rect = sheet.getBoundingClientRect();
    return {
      sheetHeight: rect.height, viewport: window.innerHeight,
      titleTop: title.getBoundingClientRect().top,
      scroll: document.querySelector(".mobile-model-scroll"),
    };
  });
  assert.ok(metrics.sheetHeight <= metrics.viewport, `sheet 高 ${metrics.sheetHeight} 不得超出视口 ${metrics.viewport}`);
  assert.ok(metrics.titleTop >= 0, "标题不得被顶出屏幕");
  console.log(`通过骨架限高：sheet ${Math.round(metrics.sheetHeight)}px ≤ 视口 ${metrics.viewport}px，标题完整可见`);

  // ② 内容区真的可滚动（18 条超过限高）。
  const scrollOk = await page.evaluate(() => {
    const el = document.querySelector(".mobile-model-scroll");
    const before = el.scrollTop;
    el.scrollTop = 200;
    return { scrollable: el.scrollHeight > el.clientHeight, moved: el.scrollTop !== before, back: (el.scrollTop = before, true) };
  });
  assert.ok(scrollOk.scrollable && scrollOk.moved, "模型列表应可滚动");

  // ③ hero 当前模型 + 卡格选中态 + 品牌徽标。
  assert.ok(await page.locator(".mobile-model-hero").getByText("Opus 4.5").isVisible());
  assert.ok(await page.locator(".mobile-model-hero").getByText("✓ 当前").isVisible());
  const cards = page.locator(".mobile-model-card");
  assert.equal(await cards.count(), 18);
  assert.equal(await cards.nth(0).getAttribute("aria-pressed"), "true");
  assert.equal(await cards.nth(0).evaluate((el) => getComputedStyle(el, "::after").content), '"✓"');
  // 品牌徽标：claude 陶土、gpt 深绿（判据在 modelBrandColor 纯函数）。
  assert.equal(await cards.nth(0).locator(".mobile-model-mark").evaluate((el) => getComputedStyle(el).backgroundColor), "rgb(194, 96, 63)");
  assert.equal(await cards.nth(6).locator(".mobile-model-mark").evaluate((el) => getComputedStyle(el).backgroundColor), "rgb(31, 122, 104)");
  console.log("通过 hero/选中态/品牌徽标");

  // ④ 推理强度分段：4 档、medium 选中、无原生 select。
  const seg = page.locator(".mobile-model-reasoning .mobile-priority-option");
  assert.equal(await seg.count(), 4);
  assert.equal(await seg.nth(2).getAttribute("aria-checked"), "true");
  assert.equal(await page.locator(".mobile-model-sheet select").count(), 0);
  console.log("通过推理强度分段化（无原生 select）");

  // ⑤ 自定义表单不缩水。
  assert.ok(await page.locator("#mobile-model-custom").isVisible());
  assert.ok(await page.locator("#mobile-model-variant").isVisible());
  console.log("通过自定义模型名/variant 表单");

  // ⑤b 自定义 effort 不在标准档位：多渲染一个选中段（旧 select 语义）。
  {
    const custom = await browser.newPage({ viewport: { width: 412, height: 915 } });
    await custom.goto(base + "?customEffort=1", { waitUntil: "commit" });
    await custom.locator(".mobile-model-sheet").waitFor();
    const seg = custom.locator(".mobile-model-reasoning .mobile-priority-option");
    assert.equal(await seg.count(), 5, "默认 + 3 档 + 自定义 effort 共 5 段");
    assert.equal(await seg.nth(4).getAttribute("aria-checked"), "true");
    assert.equal(await seg.nth(4).innerText(), "thinking");
    await custom.close();
    console.log("通过自定义 effort 场景：分段多渲染选中项");
  }

  // ⑤c 无标准档位但有自定义 variant：表单仍可见、分段不渲染。
  {
    const noOpt = await browser.newPage({ viewport: { width: 412, height: 915 } });
    await noOpt.goto(base + "?noOptions=1", { waitUntil: "commit" });
    await noOpt.locator(".mobile-model-sheet").waitFor();
    assert.ok(await noOpt.locator("#mobile-model-variant").isVisible(), "自定义 variant 表单不许消失");
    assert.equal(await noOpt.locator(".mobile-model-reasoning").count(), 0, "无标准档位时不渲染分段");
    await noOpt.close();
    console.log("通过无标准档位场景：variant 表单保留");
  }

  // ⑥ models=null（加载中）：空态 + 无 hero + 目录计数不说「0 个」。
  {
    const loading = await browser.newPage({ viewport: { width: 412, height: 915 } });
    await loading.goto(base + "?loading=1", { waitUntil: "commit" });
    await loading.locator(".mobile-model-sheet").waitFor();
    assert.ok(await loading.getByText("正在读取可用模型…").isVisible());
    assert.equal(await loading.locator(".mobile-model-hero").count(), 0);
    assert.equal(await loading.getByText("模型目录 · 0 个").count(), 0, "加载中不许把「读不到」写成「0 个」");
    await loading.close();
    console.log("通过加载态：空态文案、无 hero、不说 0 个");
  }

  console.log("全部通过");
} catch (error) {
  if (page) {
    console.error("=== 失败现场 ===");
    console.error(await page.locator(".mobile-model-sheet").innerText().catch((e) => "no sheet: " + e.message));
  }
  console.error(error);
  throw error;
} finally {
  await browser?.close();
  await server.close();
}
