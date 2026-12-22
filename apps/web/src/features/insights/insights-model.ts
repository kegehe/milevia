// 项目主动优化建议（Insights）前端模型 —— 见 docs/25-项目主动优化建议实现方案.md
// 纯函数与类型集中在 model 里便于单测，组件只负责渲染与交互。

export type InsightType = "bug" | "style" | "optimization" | "feature" | "cleanup";
export type InsightSeverity = "low" | "normal" | "high";
export type InsightScanStatus = "running" | "completed" | "failed" | "cancelled";

// 主题方向（空串 = 全面分析）。
export type InsightTheme = "security" | "performance" | "ux" | "architecture" | "stability" | "";

export type InsightScan = {
  id: string;
  projectId: string;
  status: InsightScanStatus;
  error?: string;
  agent?: string;
  theme?: string;
  focusTypes?: string[];
  findingsCount: number;
  suppressedCount: number;
  // 本次扫描被核实环节剔除的候选（含依据）。
  rejected?: InsightRejection[];
  createdAt: string;
  startedAt?: string | null;
  completedAt?: string | null;
};

export type InsightFinding = {
  id: string;
  projectId: string;
  scanId: string;
  type: InsightType;
  severity: InsightSeverity;
  title: string;
  summary: string;
  fileHint?: string;
  evidence?: string;
  acceptanceCriteria?: string;
  status: string;
  createdAt: string;
  // 建议再验证（re-verify）落库状态：''=未验证 | pending=验证中 | valid=确认仍存在 |
  // invalid=已失效（从有效列表隐藏） | failed=验证失败（可重试）。
  verificationResult?: InsightVerificationResult;
  verificationNote?: string;
  verifiedAt?: string | null;
  verificationInterrupted?: boolean;
  // 该建议已转成的任务的状态/标题（后端按指纹关联，仅存在同指纹任务时非空）。
  linkedTaskStatus?: string;
  linkedTaskTitle?: string;
  contentTruncated?: boolean;
};

// 「已转任务」对用户可见的文案：任务到终态后说明可以重新处理。
export const insightTaskStatusLabels: Record<string, string> = {
  todo: "待办",
  running: "进行中",
  awaiting_review: "待复核",
  action_required: "需处理",
  done: "已完成",
  cancelled: "已取消",
};

/** 任务终态：与后端 insightTaskTerminal（done/cancelled）一一对应，终态意味着
 *  「该问题已被处理过一轮」，可重新为同一建议建任务。 */
function insightTaskTerminal(status: string): boolean {
  return status === "done" || status === "cancelled";
}

/** 已关联任务的展示文案；任务已完成/取消时提示可重新转任务。 */
export function insightLinkedTaskLabel(finding: InsightFinding): string | null {
  const status = finding.linkedTaskStatus;
  if (!status) return null;
  const label = insightTaskStatusLabels[status] ?? status;
  const base = `已转为任务 · ${label}`;
  return insightTaskTerminal(status) ? `${base}（可重新添加）` : base;
}

// 「不再提示」状态：用户显式处置过的建议，折叠展示、不再被扫描上报。
export function isInsightDismissed(finding: InsightFinding): boolean {
  return finding.status === "dismissed";
}

// 建议再验证的结果状态，与后端 insightVerify* 常量一一对应。
export type InsightVerificationResult = "" | "pending" | "valid" | "invalid" | "failed";

export type InsightVerificationRun = {
  id: string;
  status: "running" | "completed" | "failed" | "cancelled";
  error?: string;
  message?: string;
  totalCount: number;
  processedCount: number;
  createdAt: string;
  startedAt?: string | null;
  completedAt?: string | null;
};

// 一条被「第 2 轮独立核实」剔除的候选（含 AI 给出的依据）。规则 2 的可审计性来源：
// 用户需要看到哪几条被剔除、为什么，否则无从发现模型误判。
export type InsightRejection = {
  title: string;
  reason?: string;
};

export type InsightsResponse = {
  defaultAgent?: string;
  scan: InsightScan | null;
  findings: InsightFinding[];
  events: InsightEvent[];
  hasScan: boolean;
  suppressedCount: number;
  openCount: number;
  openRevision?: string;
  verification?: InsightVerificationRun | null;
  // 经验证已失效、从有效列表隐藏的建议（折叠展示，含 AI 判断依据）。
  invalidated?: InsightFinding[];
  // 用户点了「不再提示」的建议（折叠展示，可恢复）。
  dismissed?: InsightFinding[];
  // 列表触到后端上限（findingsLimit）时为 true，前端提示"仅显示最近 N 条"。
  truncated?: boolean;
  findingsLimit?: number;
  foldedTruncated?: boolean;
};

// 一条分析过程中的进度消息（"分析信息"滚动展示）。level 与后端一一对应。
export type InsightEventLevel = "info" | "success" | "warn" | "error";
export type InsightEvent = {
  id: string;
  seq: number;
  ts: string;
  level: InsightEventLevel;
  message: string;
};

// ── 扫描阶段（P1 阶段流水线）─────────────────────────────────────────────
// 4 段与 control-server runProjectInsightScan 的实际流程一一对应：
//   准备（加载历史 / Git 版本校验 / 额度排队）→ 第 1 轮通读分析 → 第 2 轮逐项核实 → 汇总落库。
// ⚠️ 这是**前端过渡方案**：InsightEvent 目前没有结构化 stage 字段，只能按后端 emit 的
// 稳定字面量前缀映射（"第 1 轮：通读项目代码…""第 2 轮：逐项核实 N 条候选…"
// "正在去重并写入建议…"，见 insights.go）。agent 工具活动的实时消息（"正在…"）不参与
// 映射，不会把阶段拉回去。后端若补 stage 字段，应改为直接读取、删掉这份关键词表。
export const insightScanStageLabels = ["准备", "通读分析", "逐项核实", "汇总落库"] as const;

export function insightScanStage(events: InsightEvent[]): number {
  let stage = 0;
  for (const event of events) {
    const message = event.message;
    if (message.startsWith("第 1 轮")) stage = Math.max(stage, 1);
    else if (message.startsWith("第 2 轮")) stage = Math.max(stage, 2);
    else if (message.startsWith("核实完成")) stage = Math.max(stage, 2);
    else if (message.startsWith("正在去重并写入")) stage = Math.max(stage, 3);
  }
  return stage;
}

export const insightTypeLabels: Record<InsightType, string> = {
  bug: "有 bug",
  style: "样式问题",
  optimization: "可优化项",
  feature: "可新增功能",
  cleanup: "可清理项",
};

export const insightSeverityLabels: Record<InsightSeverity, string> = {
  low: "低",
  normal: "普通",
  high: "高",
};

export const insightTypeOrder: InsightType[] = ["bug", "style", "optimization", "feature", "cleanup"];

// 扫描可选择聚焦的主题方向（暂不含"全面分析"空串值，以便 UI 单独当作"全部"渲染）。
export const insightThemes: InsightTheme[] = ["security", "performance", "ux", "architecture", "stability"];

export const insightThemeLabels: Record<InsightTheme, string> = {
  security: "安全",
  performance: "性能",
  ux: "UX",
  architecture: "架构",
  stability: "稳定性",
  "": "全面分析",
};

/** 把后端任意字符串归一为合法主题；非法/空 → ""（全面分析）。 */
export function normalizeInsightTheme(value?: string): InsightTheme {
  if (value === "security" || value === "performance" || value === "ux" || value === "architecture" || value === "stability" || value === "") {
    return value;
  }
  return "";
}

const severityRank: Record<InsightSeverity, number> = { high: 0, normal: 1, low: 2 };

export function isInsightType(value: string): value is InsightType {
  return (insightTypeOrder as string[]).includes(value);
}

function isInsightSeverity(value: string): value is InsightSeverity {
  return value === "high" || value === "normal" || value === "low";
}

/** 把后端任意字符串归一为合法类型/严重度。 */
export function normalizeInsightType(value?: string): InsightType {
  return isInsightType(value ?? "") ? (value as InsightType) : "optimization";
}
export function normalizeInsightSeverity(value?: string): InsightSeverity {
  return isInsightSeverity(value ?? "") ? (value as InsightSeverity) : "normal";
}

// 建议再验证状态标签（卡片徽章 / 已失效折叠区）。
export const insightVerificationLabels: Record<InsightVerificationResult, string> = {
  "": "未验证",
  pending: "验证中…",
  valid: "已复核 · 仍存在",
  invalid: "已失效",
  failed: "验证失败",
};

/** 把后端任意字符串归一为合法验证状态；非法/缺省 → ""（未验证）。 */
export function normalizeInsightVerification(value?: string): InsightVerificationResult {
  if (value === "pending" || value === "valid" || value === "invalid" || value === "failed") return value;
  return "";
}

/** 复核分段点阵的最大刻度数：超过后按比例压缩，避免刻度细到不可辨。 */
export const INSIGHT_VERIFY_DOTS_MAX = 36;

/**
 * 复核分段点阵映射：把 (processedCount, totalCount) 摊到最多 maxSegments 段刻度上。
 * 返回 done = 已完成段数（刻度下标 < done）；当前正在处理的段 = 下标 done 本身
 * （processedCount < total 时存在，全部处理完则没有"进行中"段）。
 * total ≤ 0（读不到总数）返回 0 段——调用方据此不渲染刻度行，不假装有进度。
 */
export function verificationSegments(
  processedCount: number,
  totalCount: number,
  maxSegments: number = INSIGHT_VERIFY_DOTS_MAX,
): { done: number; segments: number } {
  if (!Number.isFinite(totalCount) || totalCount <= 0) return { done: 0, segments: 0 };
  const segments = Math.max(1, Math.min(maxSegments, Math.floor(totalCount)));
  const processed = Number.isFinite(processedCount) ? Math.max(0, processedCount) : 0;
  if (processed === 0) return { done: 0, segments };
  if (processed >= totalCount) return { done: segments, segments };
  // 先整数乘后除：total ≤ 上限（segments === totalCount）时 (p*segments)/totalCount 恒等于 p，
  // 不会像 p/totalCount*totalCount 那样因浮点舍入把 done 算少 1（15/22、13/23、15/26 实测踩雷）。
  return { done: Math.floor((processed * segments) / totalCount), segments };
}

export type InsightFilter = InsightType | "all";

// 排序：动态类型在前，同类型内 high → normal → low → created_at 升序（稳定）。
export function sortFindings(findings: InsightFinding[]): InsightFinding[] {
  return [...findings].sort((a, b) => {
    const ta = insightTypeOrder.indexOf(normalizeInsightType(a.type));
    const tb = insightTypeOrder.indexOf(normalizeInsightType(b.type));
    if (ta !== tb) return ta - tb;
    const sa = severityRank[normalizeInsightSeverity(a.severity)];
    const sb = severityRank[normalizeInsightSeverity(b.severity)];
    if (sa !== sb) return sa - sb;
    return a.createdAt.localeCompare(b.createdAt);
  });
}

export function filterFindingsByType(findings: InsightFinding[], filter: InsightFilter): InsightFinding[] {
  if (filter === "all") return findings;
  return findings.filter((f) => normalizeInsightType(f.type) === filter);
}

/**
 * 切换一个查找类型的勾选。**至少保留一项**：后端把"空数组"与"全选"都归一为"全查"，
 * 因此取消最后一项得到的不是"什么都不查"，而是"查全部"——与用户意图正好相反。
 * 这里直接拦住，避免出现"一项没勾却查得最多"的迷惑状态。
 */
export function toggleInsightType(types: InsightType[], type: InsightType): InsightType[] {
  if (types.includes(type)) {
    if (types.length <= 1) return types;
    return types.filter((t) => t !== type);
  }
  return [...types, type];
}

/** 进度事件里最大的 seq（用于增量拉取；无事件时为 0）。 */
export function maxInsightEventSeq(events: InsightEvent[]): number {
  let max = 0;
  for (const event of events) {
    if (event.seq > max) max = event.seq;
  }
  return max;
}

// ─── 批量删除：选择集（纯函数，便于单测）──────────────────────────────────
//
// 选择集一律是不可变 `Set`：所有操作返回**新集合**，让 React 的 `useState` 靠引用比较
// 就能发现变化（原地 `add/delete` 后 setState 同一个引用 = 界面不动）。

/** 勾选 / 取消一条。 */
export function toggleInsightSelection(selected: ReadonlySet<string>, id: string): Set<string> {
  const next = new Set(selected);
  if (next.has(id)) next.delete(id);
  else next.add(id);
  return next;
}

/**
 * 「全选当前列表」：传入的一批**全都已选**时整体取消，否则整体补上。
 * 与任务看板里分组头复选框的语义一致 —— 一个按钮两种动作，已全选时按钮的可访问名要改口，
 * 否则读屏用户听到的动作与结果正好相反。
 */
export function toggleInsightSelectionAll(selected: ReadonlySet<string>, ids: readonly string[]): Set<string> {
  const next = new Set(selected);
  const complete = ids.length > 0 && ids.every((id) => next.has(id));
  for (const id of ids) {
    if (complete) next.delete(id);
    else next.add(id);
  }
  return next;
}

/**
 * 丢掉已经不在列表里的 id。每次刷新（含 2s 轮询）后都要做：否则被删掉 / 已转任务 /
 * 刚被判失效的建议会留在选择集里 —— 界面显示「已选 3 条」，列表上却一条都看不到，
 * 而且删除请求会带着这些幽灵 id 发出去（让后端 skipped 计数凭空变大）。
 */
export function pruneInsightSelection(selected: ReadonlySet<string>, keep: readonly string[]): Set<string> {
  const alive = new Set(keep);
  const next = new Set<string>();
  for (const id of selected) if (alive.has(id)) next.add(id);
  return next;
}

/** 「全选」复选框与范围提示的读数。 */
export type InsightSelectionSummary = {
  // 传入集合（当前筛选下的可见列表）的总数与其中已选数。
  total: number;
  picked: number;
  // 按 every/some 算，**不要**拿个数比大小：选择集里可能还有别的范围（已失效/已忽略折叠区）
  // 选中的 id，个数碰巧相等时复选框会显示"全选"，实际却还有可见建议没勾上。
  all: boolean;
  partial: boolean;
};

export function insightSelectionSummary(selected: ReadonlySet<string>, ids: readonly string[]): InsightSelectionSummary {
  let picked = 0;
  for (const id of ids) if (selected.has(id)) picked += 1;
  return {
    total: ids.length,
    picked,
    all: ids.length > 0 && picked === ids.length,
    partial: picked > 0 && picked < ids.length,
  };
}

export function insightFindingCounts(findings: InsightFinding[]): Record<InsightFilter, number> {
  const counts: Record<InsightFilter, number> = { all: findings.length, bug: 0, style: 0, optimization: 0, feature: 0, cleanup: 0 };
  for (const f of findings) counts[normalizeInsightType(f.type)] += 1;
  return counts;
}

// ── 「全部添加为任务」弹层的类型读数 ─────────────────────────────────────
// 分类维度是建议类型（与列表的类型筛选 / insight-type-* 色同源），不是严重度。
// 换算判据只有这一份：弹层与任何新渲染点都必须调它，不许各自再数一遍。

export type InsightTaskTypeStat = {
  type: InsightType;
  // 该类型里本次会真正转成任务的条数（不含会被跳过的）。
  convert: number;
  // 该类型里本次会被跳过的条数：复核中（pending），或同指纹已有未完成任务
  // （服务端 convertInsightToTask 的 pending 删除防护 + activeTask 去重都会按跳过计数）。
  skipped: number;
};

/** 同指纹已有未完成任务 → 服务端按跳过处理；终态判定与 insightLinkedTaskLabel 同源。 */
function insightLinkedTaskActive(finding: InsightFinding): boolean {
  const status = finding.linkedTaskStatus;
  return !!status && !insightTaskTerminal(status);
}

/** 按类型汇总可转换 / 跳过的条数；空类型不返回；顺序跟 insightTypeOrder。 */
export function insightTaskBreakdown(findings: InsightFinding[]): InsightTaskTypeStat[] {
  const stats = new Map<InsightType, InsightTaskTypeStat>();
  for (const finding of findings) {
    const type = normalizeInsightType(finding.type);
    const stat = stats.get(type) ?? { type, convert: 0, skipped: 0 };
    if (normalizeInsightVerification(finding.verificationResult) === "pending" || insightLinkedTaskActive(finding)) stat.skipped += 1;
    else stat.convert += 1;
    stats.set(type, stat);
  }
  return insightTypeOrder
    .map((type) => stats.get(type))
    .filter((stat): stat is InsightTaskTypeStat => stat !== undefined);
}
