import { timestampNanoseconds } from "../../lib/timestamps";

export type RoleConfig = { agentId: string; profileId?: string; model?: string; reasoningEffort?: string };
export type RoleConfigs = Partial<Record<"scheduler" | "implementation" | "review", RoleConfig>>;
export type Budget = { maxStorageBytes?: number; maxActiveMillis: number; maxAgentTurns: number; maxTurnMillis: number; maxFixRounds: number; maxTransientRetries: number; finalReservePercent: number };
export type Session = { schedulerAgentId?: string; roles?: RoleConfigs; id: string; projectId: string; state: string; stateVersion: number; reason?: string; control?: string; recoveryState: string; budget: Budget; activeMillis: number; usedTurns: number; reservedTurns: number; createdAt: string; workspaceHeld?: boolean };
export type SelectedTask = { taskId: string; phase: string; requirementsRevision: number; planRevision: number; evidenceFreshness: string; implementationStarted: boolean; fixRounds: number; taskSnapshot: { title?: string; description?: string } };
export type Point = { id: string; requirement: string; kind: string; verification: string; critical: boolean };
export type Plan = { taskId: string; revision: number; status: string; plan: { goal: string; scope: string[]; dependsOn: string[]; acceptance: Point[]; environment: string[]; limitations: string[] } };
export type Evidence = { id: string; taskId: string; executionId: string; kind: string; revisionId: string; requirementsRevision: number; planRevision: number; passed: boolean; invalidated?: boolean; details: unknown; createdAt: string };
export type ProcessEntry = { cursor: number; id: string; runId: string; agentRole: string; taskId: string; createdAt: string; role?: string; content?: string; type?: string; payload?: unknown; conversationId?: string };
export type ProcessPage = { messages: ProcessEntry[]; events: ProcessEntry[]; afterMessage: number; afterEvent: number; hasMore: boolean; beforeMessage?: number; beforeEvent?: number; hasOlder?: boolean };
// 服务端给出的“现在在做什么”快照：界面不靠自己猜最后一条事件，否则调度思考和卡死分不开。
// serverTime 是同一响应里的服务端时钟，前端用它给时间戳做差，不受本机时钟偏差影响。
export type Progress = { startedAt?: string; phase: string; phaseStartedAt?: string; taskId?: string; lastProgressAt?: string };
export type SupervisionResult = { completed: number; total: number; issues: { taskId: string; title: string; phase: string; reason?: string }[] };
export type AnswerReceipt = { late?: boolean };
export const lateAnswerMessage = "问题已失效，回答仅存入历史记录。";
export type Detail = { result?: SupervisionResult; progress?: Progress; serverTime?: string; schedulerError?: string; captureError?: string; protection?: { state: string; target: boolean; finalization: string }; wait?: { condition: string; nextCheckAt: string; rounds: number } | null; storage?: { reservedBytes?: number; bytes: number; limitBytes: number; diskFreeBytes?: number; diskReserveBytes: number; accounting: string }; artifacts?: { executionId: string; asset: string; state: string; sha256: string }[]; evidenceTruncated?: boolean; jobsTruncated?: boolean; session: Session; tasks: SelectedTask[]; plans: Plan[]; jobs: { executionId: string; taskId: string; kind: string; planRevision: number; requirementsRevision: number; state: string; spec: unknown; result: unknown; error: string; createdAt: string }[]; evidence: Evidence[]; questions: { id: string; taskId: string; question: string; expired?: boolean; answered: boolean; answer: string }[]; events: { seq: number; type: string; payload: unknown; createdAt: string }[]; projectContext?: { id: string; revisionId: string; rulesHash: string; rules: unknown; entries: number; ignored?: string[]; overBudget?: string[] }; eventsTruncated: boolean };
export type AgentCapability = { agentId: string; name?: string; state?: string; available: boolean; reason?: string; version?: string; supportsProfiles?: boolean; reasoningEfforts?: string[] };
export type Capabilities = { profiles?: { id: string; name: string; agentId: string; model: string }[]; agents: AgentCapability[]; target?: { targetId?: string; runnerId: string; environment: string; local: boolean; state: string; reason?: string }; defaultAgentId: string; defaultBudget: Budget; ignoredPaths?: string[]; ignoredPathsDropped?: string[]; ignoredPathsError?: string; maxTasks: number };
export const terminal = (state: string) => ["stopped", "completed", "completed_with_issues", "failed"].includes(state);
export const finalized = (state: string) => state === "completed" || state === "completed_with_issues";
export const sessionInHistory = (session: Session) => !session.workspaceHeld && (session.state === "draft" || terminal(session.state));
const labels: Record<string, string> = { draft: "待启动", running: "托管中", pausing: "正在暂停", paused: "已暂停", needs_input: "需要处理", finalizing: "最终验收", stopping: "正在停止", stopped: "已停止", completed: "全部完成", completed_with_issues: "部分完成", failed: "失败", pending: "待分析", ready: "就绪", blocked: "暂时受阻", planning: "计划待审查", implementing: "实施中", implemented: "已实施", verifying: "测试中", verified: "测试已返回", reviewing: "独立审查中", reviewed: "审查已返回", needs_repair: "待诊断修复", accepted: "候选通过", deferred: "暂缓", unresolved: "未解决", scheduler: "全局调度", implementation: "实施 Agent", test: "测试执行器", review: "独立审查 Agent", verification: "真实测试", fresh: "有效", stale: "已过期", missing: "无证据", review_required: "验收变更待审查", command: "命令验证", browser: "浏览器验证", manual: "人工验证", acceptance: "候选验收" };
Object.assign(labels, { user_pause: "用户暂停", user_stop: "用户停止", budget_exhausted: "总预算已用尽", work_budget_exhausted: "工作预算已用尽，正在验收已有成果", transient_retry_wait: "临时故障退避等待", workspace_or_rules_drift: "目录或项目规则已变化", file_application_incomplete: "文件应用中断，需要核对", recovery_review_required: "恢复需要核对当前变更", no_progress: "连续调度未取得进展", user_question: "等待用户回答", scheduler_execution_failed: "调度执行失败", scheduler_start_failed: "调度启动失败", storage_budget_exhausted: "存储预算已用尽", amendment_interrupt: "正在处理补充要求", reconciling: "正在核对", outcome_unknown: "中断结果待核对" });
labels.disk_space_low = "数据磁盘余量不足";
labels.workspace_capture_failed = "工作区基线采集失败";
labels.workspace_protection_conflict = "工作区正被其他托管会话保护，需要先停止那个会话";
labels.target_observation_recovery = "目标观察授权已到期，正在只读核对";
labels.storage_limit = "存储预算已用尽";
labels.credential_revoked = "认证档案已吊销，执行已撤销";
labels.waiting_workspace = "正在等待工作区安全交接";
labels.invalid_scheduler_output = "调度结果校验失败";
Object.assign(labels, { target_finalization: "正在封存最终验收结果", target_finalization_failed: "最终封存失败，需要核对目录和依赖后恢复", target_finalization_unconfirmed: "最终交接中断，正在核对目标状态", target_finalization_limit: "最终检查规格超限，请停止后按较小批次重新托管", target_finalization_blocked: "目标最终封存被既有记录或授权阻断，需要停止后重新托管" });
Object.assign(labels, { adapter_pending: "适配待实现", validation_pending: "适配已接入，待真实验收", environment_unavailable: "目标环境不可用", capability_unavailable: "能力核对未通过", probe_required: "启动时核对", unknown_cli: "未知 CLI", not_installed: "未安装" });
export const label = (value: string) => labels[value] ?? value;
export const resultPhaseLabel = (phase: string) => phase === "accepted" ? "候选通过，尚未最终验收" : label(phase);
const progressLabels: Record<string, string> = { scheduler: "正在规划下一步", implementation: "正在实施任务", verification: "测试执行中", review: "独立审查执行中", waiting: "等待复查", idle: "暂无进行中的步骤" };
export const progressLabel = (phase: string) => progressLabels[phase] ?? label(phase);
const processStageLabels: Record<string, string> = {
  execution_preparing: "正在准备执行环境。",
  execution_started: "执行已启动，正在处理任务。",
  response_received: "已收到任务回复，正在整理结果。",
  verification_preparing: "正在准备验收环境。",
  verification_environment: "正在核对验收环境。",
  verification_started: "验收检查已启动。",
};
export function processStageText(payload: unknown) {
  const stage = (payload as { stage?: unknown } | null)?.stage;
  return typeof stage === "string" ? processStageLabels[stage] : undefined;
}
export function protectionMessage(state?: string) {
  switch (state) {
    case "released": return "工作区已交还，可以继续其他操作。";
    case "unknown": return "工作区保护状态待核对，暂不能清理产物。";
    case undefined:
    case "not_acquired": return "";
    default: return "正在核对执行资源并交还工作区，交还完成前目录仍受托管保护。";
  }
}
export function mergeSessions(previous: Session[], next: Session[]): Session[] {
  const sessions = new Map(previous.map(session => [session.id, session]));
  for (const session of next) {
    if ((sessions.get(session.id)?.stateVersion ?? 0) <= session.stateVersion) sessions.set(session.id, session);
  }
  return [...sessions.values()].sort((a, b) => Number(sessionInHistory(a)) - Number(sessionInHistory(b)) || compareCreatedAt(b.createdAt, a.createdAt) || b.id.localeCompare(a.id));
}

function compareCreatedAt(left: string, right: string) {
  if (left === right) return 0;
  const a = timestampNanoseconds(left);
  const b = timestampNanoseconds(right);
  if (a === null) return b === null ? left.localeCompare(right) : -1;
  if (b === null) return 1;
  return a < b ? -1 : a > b ? 1 : 0;
}

function compareProcess(a: ProcessEntry, b: ProcessEntry) {
  return compareCreatedAt(a.createdAt, b.createdAt) || a.cursor - b.cursor || a.id.localeCompare(b.id);
}

export function mergeProcess(previous: ProcessEntry[], next: ProcessEntry[]): ProcessEntry[] {
  if (next.length === 0) return previous;
  const incoming = new Map(next.map(entry => [entry.id, entry]));
  const sorted = [...incoming.values()].sort(compareProcess);
  const entries: ProcessEntry[] = [];
  let position = 0;
  for (const entry of previous) {
    if (incoming.has(entry.id)) continue;
    while (position < sorted.length && compareProcess(sorted[position], entry) < 0) entries.push(sorted[position++]);
    entries.push(entry);
  }
  return entries.concat(sorted.slice(position));
}
