// 优化建议「全部添加为任务」弹层（F-1 彩底胶囊）：只守「接线还在不在」与「同源约定破没破」。
//
// 行为层（读数、按钮数量、截断退化、遮罩规则）在 scripts/verify-add-all-dialog.mjs 的
// 真实渲染探针里；纯函数行为在 insights-model.test.ts。这里守三件结构性的事：
//   1) InsightsPanel 接上了 AddAllTasksDialog，旧的通用 ConfirmDialog 版弹层不再存在；
//   2) 组件里「算得准才给数量」的判据没有被绕开；
//   3) 胶囊的五个类型配色与列表卡片 .insight-stamp.insight-type-* 是同一套字面量
//      （两处字面量若被单方面改掉，界面会出现"同一个类型两种颜色"）。
// 用扫源码正则验优先级只会自证，所以顺序/同源类断言一律写成 indexOf 比较。
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

// 读源码前先统一行尾：本仓工作区是 CRLF（`.gitattributes` 的 eol=lf 只在提交时生效），
// 以后谁在这里写 `\n` 锚点都会静默失配。
const normalize = (text) => text.replace(/\r\n/g, "\n");
const panel = normalize(await readFile(new URL("./InsightsPanel.tsx", import.meta.url), "utf8"));
const model = normalize(await readFile(new URL("./insights-model.ts", import.meta.url), "utf8"));
const styles = normalize(await readFile(new URL("./insights.css", import.meta.url), "utf8"));
const dialog = normalize(await readFile(new URL("./AddAllTasksDialog.tsx", import.meta.url), "utf8"));

/** 断言"不该出现"之前先剥注释：注释里原样写出的属性名会把否定断言喂饱。 */
const stripComments = (text) => text.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

test("弹层接线：AddAllTasksDialog 恰好一处，旧 ConfirmDialog 版弹层已移除", () => {
  const code = stripComments(panel);
  assert.equal((code.match(/<AddAllTasksDialog/g) ?? []).length, 1);
  assert.match(code, /mobile=\{isMobile\}/);
  assert.match(code, /onConfirm=\{addAllToTasks\}/);
  // 旧的通用弹层（只有一段文字 + 不带数量的「全部添加」）不许残留第二份口径。
  assert.equal((code.match(/title="全部添加为任务"/g) ?? []).length, 0, "标题只应出现在 AddAllTasksDialog.tsx");
});

test("判据收口：弹层的类型统计必须来自 insightTaskBreakdown，不许在组件里另数一遍", () => {
  assert.match(model, /export function insightTaskBreakdown\(findings: InsightFinding\[\]\): InsightTaskTypeStat\[\]/);
  assert.match(dialog, /const stats = insightTaskBreakdown\(findings\);/);
  // 组件里不许出现手写的类型计数（for/if 数 verificationResult 之类）。
  const code = stripComments(dialog);
  assert.doesNotMatch(code, /normalizeInsightVerification/);
  assert.doesNotMatch(code, /normalizeInsightType/);
});

test("数量纪律：按钮只在列表未截断（findings.length === openCount）时才带条数", () => {
  const code = stripComments(dialog);
  assert.match(code, /const countable = findings\.length === openCount;/);
  assert.match(code, /convertTotal !== null \? `全部添加（\$\{convertTotal\} 条）` : "全部添加"/);
  // 截断时必须说出来，不许把不完整的统计当完整的呈现。
  assert.match(code, /上方统计只含列表内建议/);
});

test("胶囊配色与列表卡片 insight-type-* 同源（五组字面量两处一致）", () => {
  const types = ["bug", "style", "optimization", "feature", "cleanup"];
  for (const type of types) {
    const stampAnchor = `.insight-stamp.insight-type-${type} {`;
    const pillAnchor = `.insight-addall-pill.insight-type-${type} {`;
    const stampRule = styles.slice(styles.indexOf(stampAnchor));
    const pillRule = styles.slice(styles.indexOf(pillAnchor));
    assert.ok(stampRule.length > 0, `列表卡片的 ${stampAnchor} 规则存在`);
    assert.ok(pillRule.length > 0, `弹层胶囊的 ${pillAnchor} 规则存在`);
    // 从两条规则里各自抠出全部色值字面量，要求集合一致（顺序无关）。
    const colors = (rule) => rule.slice(0, rule.indexOf("}")).match(/#[0-9a-fA-F]{6}/g) ?? [];
    assert.deepEqual(
      [...colors(pillRule)].sort(),
      [...colors(stampRule)].sort(),
      `${type} 胶囊配色与列表卡片 stamp 不同源`,
    );
  }
});

test("桌面容器调宽必须带 .confirm-dialog 前缀（裸类名压不过 .modal 的 min(720px)）", () => {
  // (0,2,0) 特异性压过 .modal (0,1,0)，与规则先后无关；宽度覆盖不允许靠位置生效。
  assert.ok(styles.includes(".confirm-dialog.insight-addall-dialog { width:"), "宽度覆盖写在 insights.css 且带双类名前缀");
});

test("手机端必须自己接住 onConfirm 的失败（桌面由 ConfirmDialog 的 confirmError 兜底）", () => {
  const code = stripComments(dialog);
  assert.match(code, /const handleConfirm = async/);
  assert.match(code, /catch \(cause\)/);
  assert.match(code, /inline-error insight-addall-error/);
  // 不允许出现裸的 void onConfirm()（会吞掉 rethrow，留下未处理 rejection）。
  assert.doesNotMatch(code, /void onConfirm\(\)/);
});

test("手机端复用开始分析抽屉的容器与遮罩（不另造一套底部弹层）", () => {
  const code = stripComments(dialog);
  assert.match(code, /className="insights-drawer-backdrop"/);
  assert.match(code, /className="insights-drawer insights-addall-sheet"/);
  assert.match(code, /className="insights-drawer-start"/);
  // 遮罩关闭要「按下与松开都在遮罩上」，与 ConfirmDialog / 开始分析抽屉同一规则。
  assert.match(code, /backdropDown\.current = event\.target === event\.currentTarget/);
  assert.match(code, /backdropDown\.current && event\.target === event\.currentTarget/);
});
