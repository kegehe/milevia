import assert from "node:assert/strict";
import test from "node:test";

import {
  filterFindingsByType,
  insightFindingCounts,
  insightTaskBreakdown,
  insightScanStage,
  insightScanStageLabels,
  insightSelectionSummary,
  insightSeverityLabels,
  insightThemeLabels,
  insightThemes,
  insightTypeLabels,
  insightLinkedTaskLabel,
  insightVerificationLabels,
  isInsightDismissed,
  maxInsightEventSeq,
  normalizeInsightSeverity,
  normalizeInsightTheme,
  normalizeInsightType,
  normalizeInsightVerification,
  pruneInsightSelection,
  sortFindings,
  toggleInsightSelection,
  toggleInsightSelectionAll,
  toggleInsightType,
  verificationSegments,
  type InsightFinding,
  type InsightType,
} from "./insights-model.ts";

const makeFinding = (id: string, overrides: Partial<InsightFinding> = {}): InsightFinding => ({
  id,
  projectId: "p1",
  scanId: "s1",
  type: "optimization",
  severity: "normal",
  title: `Title ${id}`,
  summary: "Summary text",
  status: "open",
  createdAt: "2026-08-11T00:00:00Z",
  ...overrides,
});

test("sorts findings by type then severity", () => {
  const f1 = makeFinding("high-bug", { type: "bug", severity: "high" });
  const f2 = makeFinding("low-feature", { type: "feature", severity: "low" });
  const f3 = makeFinding("normal-style", { type: "style", severity: "normal" });
  // 乱序输入：feature 应排在 bug 之后。
  const sorted = sortFindings([f3, f2, f1]);
  assert.deepEqual(
    sorted.map((f) => f.id),
    ["high-bug", "normal-style", "low-feature"],
  );
});

test("sorts findings by severity within same type", () => {
  const low = makeFinding("low", { type: "bug", severity: "low" });
  const high = makeFinding("high", { type: "bug", severity: "high" });
  const normal = makeFinding("normal", { type: "bug", severity: "normal" });
  assert.deepEqual(
    sortFindings([normal, low, high]).map((f) => f.id),
    ["high", "normal", "low"],
  );
});

test("filters findings by type", () => {
  const bug = makeFinding("b", { type: "bug" });
  const feature = makeFinding("f", { type: "feature" });
  const all = filterFindingsByType([bug, feature], "all");
  const bugs = filterFindingsByType([bug, feature], "bug");
  assert.equal(all.length, 2);
  assert.deepEqual(bugs.map((f) => f.id), ["b"]);
});

test("unknown type filter yields empty", () => {
  const bug = makeFinding("b", { type: "bug" });
  assert.deepEqual(filterFindingsByType([bug], "feature" as InsightType), []);
});

test("counts findings by type", () => {
  const findings = [
    makeFinding("1", { type: "bug" }),
    makeFinding("2", { type: "bug" }),
    makeFinding("3", { type: "feature" }),
    makeFinding("4", { type: "cleanup" }),
  ];
  assert.deepEqual(insightFindingCounts(findings), { all: 4, bug: 2, style: 0, optimization: 0, feature: 1, cleanup: 1 });
});

test("normalizes invalid type and severity", () => {
  assert.equal(normalizeInsightType("weird"), "optimization");
  assert.equal(normalizeInsightType("bug"), "bug");
  assert.equal(normalizeInsightType("cleanup"), "cleanup");
  assert.equal(normalizeInsightSeverity("extreme"), "normal");
  assert.equal(normalizeInsightSeverity("high"), "high");
});

test("labels map to Chinese user-facing text", () => {
  assert.equal(insightTypeLabels.bug, "有 bug");
  assert.equal(insightTypeLabels.feature, "可新增功能");
  assert.equal(insightTypeLabels.cleanup, "可清理项");
  assert.equal(insightSeverityLabels.high, "高");
});

test("normalizes theme to a known value, unknown → empty (全面分析)", () => {
  assert.equal(normalizeInsightTheme("security"), "security");
  assert.equal(normalizeInsightTheme("stability"), "stability");
  assert.equal(normalizeInsightTheme("bogus"), "");
  assert.equal(normalizeInsightTheme(""), "");
  assert.equal(normalizeInsightTheme(undefined), "");
});

test("theme labels render Chinese for every known theme", () => {
  assert.equal(insightThemeLabels.security, "安全");
  assert.equal(insightThemeLabels.performance, "性能");
  assert.equal(insightThemeLabels.ux, "UX");
  assert.equal(insightThemeLabels.architecture, "架构");
  assert.equal(insightThemeLabels.stability, "稳定性");
  assert.equal(insightThemeLabels[""], "全面分析");
  // 列表不含空串（空串在 UI 单独当作"全部"）。
  assert.ok(!insightThemes.includes(""));
  assert.equal(insightThemes.length, 5);
});

test("normalizes verification result to a known value, unknown → 未验证", () => {
  assert.equal(normalizeInsightVerification("pending"), "pending");
  assert.equal(normalizeInsightVerification("valid"), "valid");
  assert.equal(normalizeInsightVerification("invalid"), "invalid");
  assert.equal(normalizeInsightVerification("failed"), "failed");
  assert.equal(normalizeInsightVerification("bogus"), "");
  assert.equal(normalizeInsightVerification(""), "");
  assert.equal(normalizeInsightVerification(undefined), "");
});

test("verification result labels render Chinese for every known state", () => {
  assert.equal(insightVerificationLabels[""], "未验证");
  assert.equal(insightVerificationLabels.pending, "验证中…");
  assert.equal(insightVerificationLabels.valid, "已复核 · 仍存在");
  assert.equal(insightVerificationLabels.invalid, "已失效");
  assert.equal(insightVerificationLabels.failed, "验证失败");
});

test("finding carries verification fields through sorting", () => {
  const verified = makeFinding("v", { severity: "high", verificationResult: "valid", verificationNote: "src/List.tsx 仍未做分页", verifiedAt: "2026-08-14T10:00:00Z" });
  const stale = makeFinding("s", { severity: "normal", verificationResult: "invalid" });
  const failed = makeFinding("f", { severity: "low", verificationResult: "failed" });
  const sorted = sortFindings([failed, stale, verified]);
  assert.deepEqual(
    sorted.map((f) => f.id),
    ["v", "s", "f"],
  );
  assert.equal(sorted[0].verificationNote, "src/List.tsx 仍未做分页");
  assert.equal(normalizeInsightVerification(sorted[1].verificationResult), "invalid");
});

test("toggleInsightType keeps at least one type selected", () => {
  // 取消到只剩一项时，再取消应保持原样：空数组在后端等价于"全查"，与用户意图相反。
  assert.deepEqual(toggleInsightType(["bug"], "bug"), ["bug"]);
  assert.deepEqual(toggleInsightType(["bug", "style"], "bug"), ["style"]);
  assert.deepEqual(toggleInsightType(["bug"], "feature"), ["bug", "feature"]);
});

test("maxInsightEventSeq returns the largest seq", () => {
  assert.equal(maxInsightEventSeq([]), 0);
  assert.equal(maxInsightEventSeq([
    { id: "a", seq: 3, ts: "t", level: "info", message: "m" },
    { id: "b", seq: 11, ts: "t", level: "info", message: "m" },
    { id: "c", seq: 7, ts: "t", level: "info", message: "m" },
  ]), 11);
});

test("insightLinkedTaskLabel describes the linked task state", () => {
  assert.equal(insightLinkedTaskLabel(makeFinding("a")), null);
  assert.equal(insightLinkedTaskLabel(makeFinding("a", { linkedTaskStatus: "todo" })), "已转为任务 · 待办");
  assert.equal(insightLinkedTaskLabel(makeFinding("a", { linkedTaskStatus: "running" })), "已转为任务 · 进行中");
  // 终态后可重新添加（后端不再拦截）。
  assert.equal(insightLinkedTaskLabel(makeFinding("a", { linkedTaskStatus: "done" })), "已转为任务 · 已完成（可重新添加）");
  assert.equal(insightLinkedTaskLabel(makeFinding("a", { linkedTaskStatus: "cancelled" })), "已转为任务 · 已取消（可重新添加）");
});

// ─── 批量删除：选择集 ─────────────────────────────────────────────────────

test("toggleInsightSelection adds and removes without mutating the source set", () => {
  const base = new Set(["a"]);
  const added = toggleInsightSelection(base, "b");
  assert.deepEqual([...added].sort(), ["a", "b"]);
  const removed = toggleInsightSelection(added, "a");
  assert.deepEqual([...removed], ["b"]);
  // 原集合必须原地不动：React 靠引用比较发现变化，原地改同一个 Set 会让界面不更新。
  assert.deepEqual([...base], ["a"]);
  assert.notEqual(added, base);
});

test("toggleInsightSelectionAll fills a partial selection and clears a complete one", () => {
  const ids = ["a", "b", "c"];
  const partial = toggleInsightSelectionAll(new Set(["a"]), ids);
  assert.deepEqual([...partial].sort(), ["a", "b", "c"]);
  // 已经全选 → 整体取消（一个按钮两种动作，与任务看板的组头复选框同义）。
  assert.deepEqual([...toggleInsightSelectionAll(partial, ids)], []);
  // 别的范围（折叠区）选中的 id 不受影响。
  const mixed = toggleInsightSelectionAll(new Set(["z"]), ids);
  assert.deepEqual([...toggleInsightSelectionAll(mixed, ids)], ["z"]);
});

test("toggleInsightSelectionAll on an empty list is a no-op, not a clear", () => {
  // 空列表若被判成"已全选"，点一下会把已有的选择清空 —— 空列表上这个按钮本来就该没有动作。
  assert.deepEqual([...toggleInsightSelectionAll(new Set(["a"]), [])], ["a"]);
});

test("pruneInsightSelection drops ids that are no longer listed", () => {
  const selected = new Set(["a", "b", "c"]);
  assert.deepEqual([...pruneInsightSelection(selected, ["b", "c", "d"])].sort(), ["b", "c"]);
  assert.deepEqual([...pruneInsightSelection(selected, [])], []);
  assert.deepEqual([...selected].sort(), ["a", "b", "c"]);
});

test("insightSelectionSummary decides all/partial with every/some, not by counts", () => {
  const ids = ["a", "b"];
  assert.deepEqual(insightSelectionSummary(new Set(), ids), { total: 2, picked: 0, all: false, partial: false });
  assert.deepEqual(insightSelectionSummary(new Set(["a"]), ids), { total: 2, picked: 1, all: false, partial: true });
  assert.deepEqual(insightSelectionSummary(new Set(["a", "b"]), ids), { total: 2, picked: 2, all: true, partial: false });
  // 关键反例：选择集里有可见列表之外的 id 时，个数「碰巧相等」也不能判成全选。
  assert.deepEqual(insightSelectionSummary(new Set(["a", "z"]), ids), { total: 2, picked: 1, all: false, partial: true });
  // 空列表：不是全选（否则按钮会显示成"取消选择全选"）。
  assert.deepEqual(insightSelectionSummary(new Set(["z"]), []), { total: 0, picked: 0, all: false, partial: false });
});

test("isInsightDismissed only matches the dismissed status", () => {
  assert.equal(isInsightDismissed(makeFinding("a")), false);
  assert.equal(isInsightDismissed(makeFinding("a", { status: "open" })), false);
  assert.equal(isInsightDismissed(makeFinding("a", { status: "dismissed" })), true);
});

test("verificationSegments maps progress onto capped segments, one segment per suggestion below cap", () => {
  // 复核 8/13：13 条 ≤ 36 段上限，一段一条；done=8 段完成，当前处理的是下标 8 那段。
  assert.deepEqual(verificationSegments(8, 13), { done: 8, segments: 13 });
  assert.deepEqual(verificationSegments(0, 13), { done: 0, segments: 13 });
  // 超上限按比例压缩：200 条压到 36 段，99/200 ≈ 17.8 段完成。
  assert.deepEqual(verificationSegments(99, 200), { done: 17, segments: 36 });
  // 全部处理完：满段，没有"进行中"段。
  assert.deepEqual(verificationSegments(13, 13), { done: 13, segments: 13 });
  assert.deepEqual(verificationSegments(50, 13), { done: 13, segments: 13 });
  // 读不到总数（0/负数/非数）：0 段，调用方不渲染刻度行，不假装有进度。
  assert.deepEqual(verificationSegments(0, 0), { done: 0, segments: 0 });
  assert.deepEqual(verificationSegments(3, -1), { done: 0, segments: 0 });
  assert.deepEqual(verificationSegments(3, Number.NaN), { done: 0, segments: 0 });
  // 进度计数异常越界（processed > total 或负数）夹到 [0, segments]，不出负段/超段。
  assert.deepEqual(verificationSegments(-4, 13), { done: 0, segments: 13 });
  assert.deepEqual(verificationSegments(Number.NaN, 13), { done: 0, segments: 13 });
  // 浮点雷区回归（曾用 p/t*t 写法，这三组 done 会被舍入算少 1）：
  assert.deepEqual(verificationSegments(15, 22), { done: 15, segments: 22 });
  assert.deepEqual(verificationSegments(13, 23), { done: 13, segments: 23 });
  assert.deepEqual(verificationSegments(15, 26), { done: 15, segments: 26 });
  // 结构化断言：未压缩路径（total ≤ 上限）必须逐条相等——一段一条是这条刻度的承诺。
  for (let total = 1; total <= 36; total++) {
    for (let processed = 0; processed <= total; processed++) {
      const { done, segments } = verificationSegments(processed, total);
      assert.equal(done, processed, `processed=${processed}/${total}`);
      assert.equal(segments, total, `processed=${processed}/${total}`);
    }
  }
});

// ── 扫描阶段推导（P1 阶段流水线）────────────────────────────────────────
// 字面量必须与 control-server insights.go emit 的稳定前缀一一对应；实时工具
// 活动（"正在…"）不参与映射，不能把阶段拉回去。
test("insightScanStage: 无事件停在准备阶段", () => {
  assert.equal(insightScanStage([]), 0);
  assert.equal(insightScanStageLabels[0], "准备");
});

test("insightScanStage: 按后端字面量前缀推进到最大阶段", () => {
  const event = (message: string) => ({ id: message, seq: 1, ts: "t", level: "info" as const, message });
  assert.equal(insightScanStage([event("开始优化建议分析…")]), 0, "开场白仍属准备");
  assert.equal(insightScanStage([event("第 1 轮：通读项目代码，收集候选发现…")]), 1);
  assert.equal(insightScanStage([event("第 1 轮完成，收集到 9 条候选发现")]), 1, "第 1 轮完成仍在通读阶段");
  assert.equal(insightScanStage([event("第 2 轮：逐项核实 9 条候选…")]), 2);
  assert.equal(insightScanStage([event("第 2 轮：核实候选 3-5/9…")]), 2, "分批核实仍在核实阶段");
  assert.equal(insightScanStage([event("核实完成，确认 7 条有效")]), 2, "核实完成尚未进入汇总");
  assert.equal(insightScanStage([event("正在去重并写入建议…")]), 3);
});

test("insightScanStage: 阶段只进不退，实时工具活动不改变阶段", () => {
  const event = (seq: number, message: string) => ({ id: String(seq), seq, ts: "t", level: "info" as const, message });
  const events = [
    event(1, "第 1 轮：通读项目代码，收集候选发现…"),
    event(2, "正在读取 storage 模块的写入路径"),
    event(3, "第 2 轮：逐项核实 9 条候选…"),
    event(4, "正在核实：导出报告的文件名含非法字符"),
  ];
  assert.equal(insightScanStage(events), 2);
});

// ── 「全部添加为任务」弹层的类型读数（AddAllTasksDialog 的唯一判据来源） ──

test("insightTaskBreakdown: 按类型汇总可转换与复核中跳过的条数", () => {
  const findings = [
    makeFinding("1", { type: "bug" }),
    makeFinding("2", { type: "bug", verificationResult: "pending" }),
    makeFinding("3", { type: "style" }),
    makeFinding("4", { type: "optimization", verificationResult: "valid" }),
  ];
  assert.deepEqual(insightTaskBreakdown(findings), [
    { type: "bug", convert: 1, skipped: 1 },
    { type: "style", convert: 1, skipped: 0 },
    { type: "optimization", convert: 1, skipped: 0 },
  ]);
});

test("insightTaskBreakdown: 顺序跟 insightTypeOrder，空类型不返回", () => {
  const findings = [
    makeFinding("1", { type: "cleanup" }),
    makeFinding("2", { type: "feature" }),
    makeFinding("3", { type: "bug" }),
  ];
  assert.equal(
    insightTaskBreakdown(findings).map((stat) => stat.type).join(","),
    "bug,feature,cleanup",
  );
});

test("insightTaskBreakdown: 整类型复核中也返回（convert=0 保留），未验证不计跳过", () => {
  const findings = [
    makeFinding("1", { type: "style", verificationResult: "pending" }),
    makeFinding("2", { type: "style", verificationResult: "pending" }),
    makeFinding("3", { type: "bug" }),
  ];
  assert.deepEqual(insightTaskBreakdown(findings), [
    { type: "bug", convert: 1, skipped: 0 },
    { type: "style", convert: 0, skipped: 2 },
  ]);
});

test("insightTaskBreakdown: 同指纹已有未完成任务按跳过计（终态不算），与服务端去重同语义", () => {
  const findings = [
    makeFinding("1", { type: "bug", linkedTaskStatus: "running" }),
    makeFinding("2", { type: "bug", linkedTaskStatus: "done" }),
    makeFinding("3", { type: "style", linkedTaskStatus: "cancelled" }),
    makeFinding("4", { type: "style", linkedTaskStatus: "awaiting_review" }),
    makeFinding("5", { type: "optimization", linkedTaskStatus: "某新状态" }),
  ];
  assert.deepEqual(insightTaskBreakdown(findings), [
    { type: "bug", convert: 1, skipped: 1 },
    { type: "style", convert: 1, skipped: 1 },
    { type: "optimization", convert: 0, skipped: 1 },
  ]);
});

test("insightTaskBreakdown: pending 且已有未完成任务只计一次跳过", () => {
  const findings = [makeFinding("1", { type: "bug", verificationResult: "pending", linkedTaskStatus: "running" })];
  assert.deepEqual(insightTaskBreakdown(findings), [{ type: "bug", convert: 0, skipped: 1 }]);
});

test("insightTaskBreakdown: 非法类型/验证状态按归一结果计入（不让脏数据掉出统计）", () => {
  const findings = [
    makeFinding("1", { type: "garbage" as InsightType }),
    makeFinding("2", { type: "bug", verificationResult: "bogus" as never }),
  ];
  assert.deepEqual(insightTaskBreakdown(findings), [
    { type: "bug", convert: 1, skipped: 0 },
    { type: "optimization", convert: 1, skipped: 0 },
  ]);
});

test("insightTaskBreakdown: 空列表返回空数组（弹层据此退化为纯文案）", () => {
  assert.deepEqual(insightTaskBreakdown([]), []);
});
