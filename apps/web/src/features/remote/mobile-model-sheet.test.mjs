// 移动端「切换模型」弹窗重设计（方案③ 双栏卡阵）：只守「接线还在不在」「判据收口」「骨架防护」。
// 行为层（无溢出、滚动、分段选择、品牌徽标色）在 scripts/verify-model-sheet.mjs 真实渲染探针里。
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

const normalize = (text) => text.replace(/\r\n/g, "\n");
const dock = normalize(await readFile(new URL("./MobileSessionDock.tsx", import.meta.url), "utf8"));
const styles = normalize(await readFile(new URL("../../pages/mobile-remote.css", import.meta.url), "utf8"));

/** 断言"不该出现"之前先剥注释。 */
const stripComments = (text) => text.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

/** MobileModelSheet 函数体（到下一个导出函数为止）。 */
const modelSheetFn = dock.slice(dock.indexOf("export function MobileModelSheet"), dock.indexOf("export function MobilePermissionSheet"));

test("品牌色判据收口：modelBrandColor 纯函数导出，弹层不许内联另映射", () => {
  assert.match(dock, /export function modelBrandColor\(id: string\): string/);
  const code = stripComments(modelSheetFn);
  assert.match(code, /modelBrandColor\(current\)/);
  assert.match(code, /modelBrandColor\(option\.id\)/);
  // 组件里不许出现手写的品牌色字面量（映射只在纯函数里一份）。
  assert.doesNotMatch(code, /#c2603f|#1f7a68|#35608a|#7b4b6d/);
});

test("骨架防护：.mobile-sheet 限高可滚，模型弹窗 header 固定 + 内容区独立滚动", () => {
  assert.match(styles, /\.mobile-sheet \{ max-height: calc\(100dvh - 32px\); overflow-y: auto;/);
  assert.match(styles, /\.mobile-model-sheet \{ display: flex; flex-direction: column; overflow-y: hidden; \}/);
  assert.match(styles, /\.mobile-model-scroll \{ flex: 1; min-height: 0; overflow-y: auto;/);
  const code = stripComments(modelSheetFn);
  assert.match(code, /className="mobile-sheet-grabber"/);
  assert.match(code, /className="mobile-model-scroll"/);
});

test("手机端纪律：推理强度不许用原生 select（改分段选择器，复用线上 mobile-priority-picker）", () => {
  const code = stripComments(modelSheetFn);
  assert.doesNotMatch(code, /<select/);
  assert.match(code, /className="mobile-priority-picker mobile-model-reasoning"/);
  // 「默认」档必须是显式选项（对应 reasoningEffort 为空）。
  assert.match(code, /aria-checked=\{!models\?\.reasoningEffort\}/);
});

test("自定义 variant 表单的门控不依赖标准档位（旧实现只看 reasoningCustomAllowed）", () => {
  const code = stripComments(modelSheetFn);
  assert.match(code, /Boolean\(onReasoning\) && models\?\.reasoningCustomAllowed/);
  // showReasoning 片段里不许包含 variant 表单（嵌进去会把"只有自定义档位"的 agent 做没）。
  const start = code.indexOf("{showReasoning && <>");
  const end = code.indexOf("</>", start);
  assert.ok(start >= 0 && end > start, "showReasoning 片段存在");
  const fragment = code.slice(start, end);
  assert.doesNotMatch(fragment, /mobile-model-variant/);
});

test("自定义 effort 不在标准档位时，分段要多渲染一个选中项（旧 select 语义不许丢）", () => {
  const code = stripComments(modelSheetFn);
  assert.match(code, /!reasoningChoices\.includes\(models\.reasoningEffort\)/);
});

test("功能不缩水：自定义模型名与自定义 variant 表单、空态文案都要保留", () => {
  const code = stripComments(modelSheetFn);
  assert.match(code, /mobile-model-custom/);
  assert.match(code, /自定义 variant/);
  assert.match(code, /mobile-sheet-empty/);
  assert.match(code, /这个工具没有内置模型目录，可以在下面填写模型名。/);
  assert.match(code, /正在读取可用模型…/);
  // note 兜底文案：models 未加载时也要如实说明生效时机。
  assert.match(code, /models\?\.note \|\| "切换后下一条消息生效/);
});

test("当前模型 hero：始终展示真实生效的那个（自定义名不在目录里也要显示）", () => {
  const code = stripComments(modelSheetFn);
  assert.match(code, /const currentOption = options\.find\(\(option\) => option\.id === current\);/);
  assert.match(code, /const heroLabel = currentOption\?\.label \|\| current;/);
  assert.match(code, /mobile-model-now/);
});

test("CSS：新类名齐备且卡格选中态带 ✓ 角标", () => {
  for (const cls of [".mobile-model-hero {", ".mobile-model-mark {", ".mobile-model-grid {", ".mobile-model-card {", ".mobile-model-cap {", ".mobile-model-note {"]) {
    assert.ok(styles.includes(cls), `缺少 ${cls}`);
  }
  assert.match(styles, /\.mobile-model-card\.selected::after \{ content: "✓";/);
  // 徽标 hero 放大版的背景必须限定在 hero 内，不许 !important 波及卡格（上一轮 mock 踩过）。
  assert.match(styles, /\.mobile-model-hero \.mobile-model-mark \{[^}]*rgba\(255, 255, 255, \.18\)/);
});
