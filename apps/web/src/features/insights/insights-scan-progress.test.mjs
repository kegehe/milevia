// 优化建议「扫描进行中」进度块（方案 C：环形计时 + 阶段流水线两端同源）：
// 只守「接线还在不在」与「门槛拆干净没有」。行为层（走针、阶段推断、日志开关）
// 在 scripts/verify-insights-scan-progress.mjs 的真实渲染探针里。
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

// 读源码前先统一行尾：本仓工作区是 CRLF。
const normalize = (text) => text.replace(/\r\n/g, "\n");
const panel = normalize(await readFile(new URL("./InsightsPanel.tsx", import.meta.url), "utf8"));
const styles = normalize(await readFile(new URL("./insights.css", import.meta.url), "utf8"));

/** 断言"不该出现"之前先剥注释：注释里原样写出的属性名会把否定断言喂饱。 */
const stripComments = (text) => text.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
const code = stripComments(panel);

test("阶段推断不再有 isMobile 门槛（PC 与手机共用同一读数）", () => {
  assert.match(code, /const scanStage = running \? insightScanStage\(events\) : 0;/);
  assert.doesNotMatch(code, /isMobile && running \? insightScanStage/);
});

test("走秒定时器两端同源（PC 的环形计时同样消费，不许 !isMobile 拦住）", () => {
  const effect = panel.slice(panel.indexOf("已耗时走秒"), panel.indexOf("}, [scan?.status]);"));
  const stripped = stripComments(effect);
  assert.match(stripped, /if \(scan\?\.status !== "running"\) return;/);
  assert.doesNotMatch(stripped, /isMobile/);
});

test("running 块两端同源：恰一处 insights-scan-prog，旧 PC 简版块已删", () => {
  assert.equal((code.match(/className="insights-scan-prog"/g) ?? []).length, 1, "两端共用同一个 running 块");
  assert.equal((code.match(/className="insights-progress"/g) ?? []).length, 0, "旧 PC 简版块（.insights-progress）不应残留");
  assert.match(code, /"--:--"/, "startedAt 读不到时显示 --:--，不猜 0");
  // 环只是装饰性读数，中心走秒与阶段流水线都有可读文本兜底（aria-hidden 只在装饰节点上）。
  assert.match(code, /<div className="insights-ring-host" aria-hidden="true">/);
  assert.match(code, /<div className="insights-stages" aria-hidden="true">/);
});

test("日志开关两端共用，桌面默认展开（沿用旧 PC 行为）", () => {
  assert.match(code, /useState\(!isMobile\)/);
  assert.match(code, /const progressLog = running && showScanLog \? \(/);
  // 旧的无条件展示 gate 不许残留。
  assert.doesNotMatch(code, /\(!isMobile \|\| showScanLog\)/);
});

test("CSS：旧 PC 简版块的死规则已删，日志与环形规则保留", () => {
  assert.equal(styles.includes(".insights-progress {"), false, ".insights-progress 死规则应删除");
  assert.equal(styles.includes(".insights-progress-head"), false);
  assert.equal(styles.includes(".insights-progress-copy"), false);
  assert.ok(styles.includes(".insights-progress-log {"), "日志区规则仍被 progressLog 使用");
  assert.ok(styles.includes(".insights-scan-prog {"), "两端共用的进度块规则存在");
});
