// 提示卡（方案 A）的渲染断言。
//
// 走的是本仓既有的「读源码钉行为」路子（同 `ProjectRunPanel.test.mjs`）：组件挂在
// Tauri 的 `invoke` 上，node:test 里跑不起来；而这里要守的恰恰是"界面上到底写没写
// 那句话"，纯函数测不到。
//
// 回归的是一条**死字段**：Rust 侧一直在往 `download.error` 写后台下载失败的原因
// （还专门做了中文化），前端却没有任何读者 —— 静默下载失败时提示卡只说一句"后台
// 下载未完成"，用户拿不到任何原因。这里钉住"它必须被渲染出来"。
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

const source = await readFile(new URL("./UpdateBanner.tsx", import.meta.url), "utf8");
const css = await readFile(new URL("./updater.css", import.meta.url), "utf8");

test("后台下载失败的原因要渲染在提示卡上，不能只说「未完成」", () => {
  assert.match(source, /const downloadError = downloadFailureReason\(status\);/);
  // 原因接在"后台下载未完成"后面，而不是被丢掉
  assert.match(
    source,
    /后台下载未完成\$\{downloadError \? `：\$\{downloadError\}` : ""\}，点击后重新下载并安装/,
  );
  // 原因是卡片里的独立一行（.update-card-reason），不再是一行 nowrap 的副标题
  assert.match(source, /className="update-card-reason" title=\{downloadError \?\? undefined\}\>\{reasonLine\}/);
  assert.match(css, /\.update-card-reason[\s\S]*?overflow-wrap: anywhere/);
});

test("title 只在有失败原因时挂，没有原因不留空 title", () => {
  // `?? undefined` 保证 downloadError 为 null 时 title 也整个不渲染
  assert.match(source, /title=\{downloadError \?\? undefined\}/);
  // 没有失败原因时不留一个空 title（悬停弹出"当前 v0.1.7"这种无意义提示）
  assert.doesNotMatch(source, /title=\{downloadError\}/);
});

test("「稍后」收成小圆点，且按版本号记录 —— 新版本公告要能自动展开", () => {
  assert.match(source, /const \[minimizedVersion, setMinimizedVersion\]/);
  // 收起点开即复原
  assert.match(source, /className="update-card-dot"[\s\S]*?onClick=\{\(\) => setMinimizedVersion\(null\)\}/);
  // 稍后记的是当前版本号，不是布尔值
  assert.match(source, /onClick=\{\(\) => setMinimizedVersion\(update\.version\)\}/);
});

test("✕ 是「不再提示此版本」，走 dismissedVersion 按版本关闭", () => {
  assert.match(source, /aria-label="不再提示此版本"/);
  assert.match(source, /onClick=\{\(\) => setDismissedVersion\(update\.version\)\}/);
});

test("旧横幅类名死透：组件与样式里都不再引用 update-banner", () => {
  assert.doesNotMatch(source, /update-banner/);
  assert.doesNotMatch(css, /\.update-banner/);
});
