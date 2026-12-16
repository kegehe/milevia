import { useEffect, useMemo, useRef, useState } from "react";
import { Link, useParams, useSearchParams } from "react-router-dom";
import { api } from "../lib/api";
import { ConversationMessage } from "../components/ConversationMessage";
import { MARKDOWN_MESSAGE_CHAR_LIMIT } from "../components/LargeMessageText";
import { AgentLogo } from "../components/AgentLogo";
import { agentLogoKey } from "../lib/cli-tools-view";
import { apiURL, sessionHeaders } from "../lib/runtime";
import type { Task } from "../features/tasks/task-model";
import { type RoleConfigs, type Budget, type Session, type Detail, type Evidence, type Capabilities, type ProcessEntry, type ProcessPage, type AnswerReceipt, label, terminal, finalized, progressLabel, processStageText, protectionMessage, lateAnswerMessage, mergeProcess, mergeSessions, sessionInHistory } from "../features/supervision/model";
import { SupervisionResultSummary } from "../features/supervision/SupervisionResultSummary";
import { supervisionWrite } from "../features/supervision/requests";
import { diffRows, type DiffRow } from "../features/supervision/diff";
import { WorkspaceOperationsDialog, loadWorkspaceOperations } from "../features/supervision/WorkspaceOperations";
// 过程条目复用对话页的消息卡片（.message / .message-avatar / .markdown）。
// 和编排页一样显式引入，否则能否拿到这套样式取决于用户是否先打开过会话页。
import "../conversation.css";
import "./supervision.css";

const pretty = (value: unknown) => typeof value === "string" ? value : JSON.stringify(value, null, 2);
const time = (value: string) => new Date(value).toLocaleString();
const message = (cause: unknown) => cause instanceof Error ? cause.message : String(cause);
const object = (value: unknown): Record<string, unknown> | undefined => value !== null && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : undefined;
// 终端/测试输出的 ANSI 颜色与控制序列：页面是富文本，不渲染转义码，否则用户会看到 `[31m` 之类的乱码。
const terminalEscape = /\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])/g;
const stripTerminalFormatting = (text: string) => text.replace(terminalEscape, "");
const formatVerificationOutput = (text: string) => {
  const clean = stripTerminalFormatting(text);
  // 超长输出会走 ConversationMessage 的纯文本折叠（跳过 Markdown），不需要代码块缩进。
  if (clean.length > MARKDOWN_MESSAGE_CHAR_LIMIT) return { content: clean, copyContent: clean };
  return { content: clean.split("\n").map(line => `    ${line}`).join("\n"), copyContent: clean };
};
function agentSpeaker(agentRole?: string, type?: string) {
  if (type === "verification.output") return "测试执行器";
  if (type === "supervision.progress") return "进度";
  switch (agentRole) {
    case "scheduler": return "全局调度 Agent";
    case "implementation": return "实施 Agent";
    case "test": return "测试执行器";
    case "review": return "独立审查 Agent";
    default: return "助手";
  }
}
function Raw({ title, value }: { title: string; value: unknown }) { return <details><summary>{title}</summary><pre>{pretty(value)}</pre></details>; }
type PresetKey = "fast" | "std" | "deep" | "custom";
const presetNames: Record<PresetKey, string> = { fast: "快速", std: "标准", deep: "深度", custom: "自定义" };
const phaseSteps = (phase: string) => ["implementing", "implemented"].includes(phase) ? 1 : ["verifying", "verified", "needs_repair"].includes(phase) ? 2 : ["reviewing", "reviewed"].includes(phase) ? 3 : phase === "accepted" ? 4 : 0;
const phaseClass = (phase: string) => ["implementing", "implemented"].includes(phase) ? "imp" : ["verifying", "verified", "needs_repair"].includes(phase) ? "ver" : ["reviewing", "reviewed"].includes(phase) ? "rev" : phase === "accepted" ? "acc" : "pen";
const acceptanceEvidenceLabels: Record<string, string> = { fresh: "验收证据有效", stale: "需重新验收", missing: "尚未验收" };
const executingPhases = ["scheduler", "implementation", "verification", "review"];
const elapsedText = (ms: number) => { const seconds = Math.max(0, Math.round(ms / 1000)); return seconds < 60 ? `${seconds} 秒` : seconds < 3600 ? `${Math.floor(seconds / 60)} 分 ${seconds % 60} 秒` : `${Math.floor(seconds / 3600)} 小时 ${Math.floor(seconds % 3600 / 60)} 分`; };
// 只报“启动于哪个时间点”，不报累计工时：会话可以暂停、续跑、跨天，
// 累计墙钟既会把暂停算进去，又会变成 52:14:03 这种读不出来的数字。
const startText = (started: number, now: number) => {
  const date = new Date(started);
  const clock = `${String(date.getHours()).padStart(2, "0")}:${String(date.getMinutes()).padStart(2, "0")}`;
  return date.toDateString() === new Date(now).toDateString() ? clock : `${date.getMonth() + 1}/${date.getDate()} ${clock}`;
};
// 进度快照由服务端给出（progress），这里只做逐秒走表。独立成组件是为了让每秒的重渲染
// 只落在这一行，不把整页再渲染一遍（整页已经有 2 秒一次的轮询刷新）。
function LiveProgress({ progress, serverTime, reason, task, maxTurnMillis }: { progress: NonNullable<Detail["progress"]>; serverTime?: string; reason?: string; task?: string; maxTurnMillis: number }) {
  const [local, setLocal] = useState(() => Date.now());
  useEffect(() => { const timer = window.setInterval(() => setLocal(Date.now()), 1000); return () => window.clearInterval(timer); }, []);
  // 用服务端时钟校正本机偏差（手机端/局域网页面可能差几分钟），每轮轮询重新对齐一次。
  const [offset, setOffset] = useState(0);
  useEffect(() => { const server = serverTime ? Date.parse(serverTime) : NaN; if (Number.isFinite(server)) setOffset(server - Date.now()); }, [serverTime]);
  const now = local + offset;
  const started = progress.startedAt ? Date.parse(progress.startedAt) : NaN;
  const phaseAt = progress.phaseStartedAt ? Date.parse(progress.phaseStartedAt) : NaN;
  const progressAt = progress.lastProgressAt ? Date.parse(progress.lastProgressAt) : NaN;
  const executing = executingPhases.includes(progress.phase);
  const waiting = progress.phase === "waiting";
  const silent = executing && Number.isFinite(progressAt) ? now - progressAt : 0;
  // 空闲时的原因（正在封存最终验收、退避等待…）比“暂无进行中的步骤”更能说明事实。
  const title = progress.phase === "idle" && reason ? label(reason) : progressLabel(progress.phase);
  // 每秒都在变，不能给 role=status：那会让读屏软件每秒播报一次。
  return <p className="supervision-live" aria-live="off">
    {Number.isFinite(started) && <span>{startText(started, now)} 启动</span>}
    <span>{title}{Number.isFinite(phaseAt) && executing && <>（已 {elapsedText(now - phaseAt)}）</>}</span>
    {executing && task && <span className="supervision-live-task" title={task}>任务：{task}</span>}
    {Number.isFinite(progressAt) && <span>{waiting ? "上次复查" : "上次进展"} {elapsedText(now - progressAt)}前</span>}
    {silent >= 300000 && <span className="supervision-live-hint">Agent 回合执行期间这里不会刷新，单轮上限 {Math.round(maxTurnMillis / 60000)} 分钟；长时间没有输出可先暂停核查。</span>}
  </p>;
}
function EvidenceSummary({ item }: { item: Evidence }) {
  const details = object(item.details);
  if (!details) return null;
  if (typeof details.error === "string" && details.error) {
    return <p className="supervision-evidence-note">{stripTerminalFormatting(details.error)}</p>;
  }
  if (item.kind === "command" && typeof details.exitCode === "number" && details.exitCode >= 0) {
    return <small>退出码 {details.exitCode}</small>;
  }
  if (item.kind === "browser") {
    const steps = object(details.browserResult)?.steps;
    if (Array.isArray(steps) && steps.length > 0) return <small>通过 {steps.filter(step => object(step)?.passed === true).length} / {steps.length} 个浏览器步骤</small>;
  }
  if (item.kind === "review" && typeof details.summary === "string" && details.summary) {
    return <p className="supervision-evidence-note">{details.summary}</p>;
  }
  return null;
}
function BaselineIgnores({ projectId, paths, dropped, loadError, changed, reload }: { projectId: string; paths: string[]; dropped: string[]; loadError?: string; changed: (paths: string[], savedProject: string) => void; reload: () => void }) {
  const [draft, setDraft] = useState(""); const [saving, setSaving] = useState(false); const [error, setError] = useState("");
  // 读取失败时列表未知：整表覆盖会静默清空已配置项，所以入口全部停用。
  const disabled = saving || !!loadError;
  async function save(next: string[]) {
    setSaving(true); setError("");
    try {
      // expectedPaths 让服务端拒绝基于陈旧列表的覆盖（另一个窗口或读取失败之后）。
      const saved = await api<{ paths: string[] }>(`/api/projects/${projectId}/supervision/ignores`, { method: "PUT", body: JSON.stringify({ paths: next, expectedPaths: paths }) });
      setDraft(""); changed(saved.paths ?? next, projectId);
    } catch (cause) {
      setError(message(cause));
      if ((cause as { status?: number } | null)?.status === 409) reload();
    }
    finally { setSaving(false); }
  }
  return <details className="supervision-ignores">
    <summary>托管基线忽略目录<small>{paths.length ? `${paths.length} 项` : "未配置"}</small></summary>
    <p>运行时数据目录（如 storage、uploads）不进入托管基线：其中的改动不算代码变更，计划也不能修改这些路径。直接位于忽略目录下的项目规则文件（AGENTS.md、CLAUDE.md）仍会纳入规则集，更深层的规则不会被读取。依赖目录（node_modules、.venv、venv、vendor）、依赖锁定文件与环境配置文件（如 go.sum、.env）不能忽略。基线的文件内容上限为 128 MiB，清单最多 1 万项。单个目录超出上限时会自动排除并记为缺口。修改后，进行中的会话需要核对并接受目录漂移；只是新增忽略目录（基线只收窄、没有源码变化）时会自动接受，取消忽略必须手动接受。</p>
    {loadError && <p role="alert">读取已保存的忽略目录失败：{loadError}</p>}
    {dropped.length > 0 && <p role="status">以下已保存项不符合当前规则，已自动停用；保存一次即可清除：{dropped.join("、")}</p>}
    <div className="supervision-ignore-list">{paths.map(item => <span key={item}><code>{item}</code><button type="button" disabled={disabled} onClick={() => void save(paths.filter(path => path !== item))}>移除</button></span>)}{paths.length === 0 && <small>{loadError ? "读取失败，列表未知" : "当前没有忽略任何目录"}</small>}</div>
    {/* 不能用 <form>：编辑器位于“新建托管”表单内部，嵌套表单里的提交按钮会触发外层提交。 */}
    <div className="supervision-ignore-form">
      <input aria-label="要忽略的相对目录" maxLength={200} placeholder="例如 storage" value={draft} disabled={!!loadError} onChange={event => setDraft(event.target.value)} onKeyDown={event => { if (event.key === "Enter") { event.preventDefault(); const value = draft.trim(); if (value && !disabled) void save([...paths, value]); } }} />
      <button type="button" disabled={disabled || !draft.trim()} onClick={() => { const value = draft.trim(); if (value) void save([...paths, value]); }}>添加并保存</button>
      {!loadError && (paths.length > 0 || dropped.length > 0) && <button type="button" disabled={disabled} onClick={() => void save([])}>清空全部</button>}
    </div>
    {error && <p role="alert">{error}</p>}
  </details>;
}
function ExcludedPaths({ context }: { context: NonNullable<Detail["projectContext"]> }) {
  const ignored = context.ignored ?? []; const overBudget = context.overBudget ?? [];
  if (ignored.length === 0 && overBudget.length === 0) return null;
  return <details className="supervision-ignores supervision-excluded">
    <summary>基线未覆盖的目录<small>{ignored.length + overBudget.length} 项</small></summary>
    <p>这些目录不进入托管基线：其中的改动不算代码变更，计划也不能修改这些路径。直接位于其下的项目规则文件（AGENTS.md、CLAUDE.md）仍会纳入规则集，更深层的规则不会被读取。</p>
    <ul>
      {overBudget.map(path => <li key={`over:${path}`}><code>{path}</code><span>采集时超出基线预算，本次会话已自动排除此目录。如需重新纳入，请新建托管会话。</span></li>)}
      {ignored.map(path => <li key={`ignored:${path}`}><code>{path}</code><span>项目声明忽略</span></li>)}
    </ul>
  </details>;
}
function transcriptContent(entry: ProcessEntry): { content: string; copyContent?: string } | undefined {
  if (entry.type === "supervision.progress") {
    const content = processStageText(entry.payload);
    return content ? { content } : undefined;
  }
  if (entry.type === "verification.output") {
    const text = object(entry.payload)?.text;
    if (typeof text !== "string" || !text.trim()) return;
    return formatVerificationOutput(text);
  }
  if (!entry.content?.trim() || (entry.role !== "user" && entry.role !== "assistant")) return;
  const source = entry.content.trim();
  const fencedJSON = source.match(/^```(?:json)?\s*\r?\n([\s\S]*?)\r?\n```$/i);
  let parsed: Record<string, unknown> | undefined;
  try {
    const value: unknown = JSON.parse(fencedJSON?.[1] ?? source);
    parsed = object(value);
    if (!parsed) {
      if (Array.isArray(value)) return;
      return { content: typeof value === "string" ? value : entry.content };
    }
  } catch {
    // 无法解析的模型输出保留展示，方便诊断调度/角色失败原因。
    return { content: entry.content };
  }
  if (entry.role === "user") {
    const instruction = object(object(parsed.job)?.spec)?.instruction;
    return typeof instruction === "string" && instruction.trim() ? { content: instruction } : undefined;
  }
  const summary = typeof parsed.reason === "string" ? parsed.reason : parsed.summary;
  const action = object(parsed.action);
  // 派发实施/审查的 instruction 已由对应角色的“任务”消息完整呈现，这里不再重复一遍。
  const details = [summary, action?.question, action?.condition]
    .filter((value): value is string => typeof value === "string" && value.trim() !== "");
  const paths = Array.isArray(parsed.edits) ? parsed.edits.map(edit => object(edit)?.path) : [];
  const changedFiles = paths.filter((path): path is string => typeof path === "string" && !!path.trim());
  if (changedFiles.length) {
    const items = changedFiles.map(path => `- ${path.replace(/[\\\x60*_\[\]<>]/g, "\\$&")}`);
    details.push(`文件变更\n\n${items.join("\n")}`);
  }
  if (parsed.verdict === "pass" || parsed.verdict === "fail") details.push(parsed.verdict === "pass" ? "Agent 审查结论 · 通过" : "Agent 审查结论 · 未通过");
  const blockers: unknown[] = Array.isArray(parsed.blockers) ? parsed.blockers : [];
  const content = [...new Set([...details, ...blockers.filter((value): value is string => typeof value === "string" && !!value.trim())])].join("\n\n");
  return content ? { content } : undefined;
}

type Changes = { baselineRevisionId: string; currentRevisionId: string; changes: { path: string; beforeSha256: string; afterSha256: string; readable: boolean; beforeSize: number; afterSize: number }[] };

function BudgetFields({ value, change }: { value: Budget; change: (value: Budget) => void }) {
  const fields: [keyof Budget, string, number, number, number][] = [["maxStorageBytes", "存储预算（MiB）", 1048576, 16, 65536], ["maxActiveMillis", "活动时间（分钟）", 60000, 1, 525600], ["maxAgentTurns", "Agent 调用次数", 1, 1, 100000], ["maxTurnMillis", "单轮上限（分钟）", 60000, 1, 30], ["maxFixRounds", "每任务修复次数", 1, 0, 100], ["maxTransientRetries", "临时故障重试次数", 1, 0, 100], ["finalReservePercent", "最终验收预留（%）", 1, 1, 90]];
  return <div className="supervision-budget-fields">{fields.map(([key, title, unit, min, max]) => <label key={key}>{title}<input type="number" min={min} max={max} required value={(value[key] ?? (key === "maxStorageBytes" ? 2147483648 : 0)) / unit} onChange={e => change({ ...value, [key]: Number(e.target.value) * unit })} /></label>)}</div>;
}

function AgentMark({ agentId }: { agentId: string }) {
  const logo = agentLogoKey(agentId);
  if (logo) return <AgentLogo logo={logo} size={34} />;
  // 目录里将来新增、还没有官方白名单图标的工具回落到中性图形；绝不能回落到某个
  // 已知工具的图标——那会让新工具在界面上冒充身份。
  return <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 3.5 20 8v8l-8 4.5L4 16V8l8-4.5Z" /><path d="M12 3.5V12m0 0 8-4m-8 4-8-4" /></svg>;
}

function RoleFields({ value, change, capabilities, fallback }: { value: RoleConfigs; change: (value: RoleConfigs) => void; capabilities: Capabilities | null; fallback: string }) {
  return <div className="supervision-role-fields">{(["scheduler", "implementation", "review"] as const).map(role => {
    const config = value[role] ?? { agentId: "" }; const agentId = config.agentId || value.scheduler?.agentId || fallback;
    const capability = capabilities?.agents.find(agent => agent.agentId === agentId);
    const efforts = capability?.reasoningEfforts ?? [];
    const update = (patch: Partial<typeof config>) => change({ ...value, [role]: { ...config, ...patch } });
    return <fieldset key={role}><legend>{label(role)}</legend>
      <label>CLI<select aria-label={`${label(role)} CLI`} value={config.agentId} onChange={e => update({ agentId: e.target.value, profileId: "", reasoningEffort: "" })}><option value="">跟随默认 Agent</option>{capabilities?.agents.map(agent => <option key={agent.agentId} value={agent.agentId} disabled={!agent.available}>{agent.name ?? agent.agentId}{agent.state && agent.state !== "ready" ? `（${label(agent.state)}）` : !agent.available ? "（不可用）" : ""}</option>)}</select></label>
      {capability?.reason && <p>{capability.reason}</p>}
      <p>认证：使用该 Agent 在项目目标环境的 CLI 登录与配置。</p>
      <label>模型<input aria-label={`${label(role)}模型`} maxLength={128} placeholder="跟随 CLI 默认" value={config.model ?? ""} onChange={e => update({ model: e.target.value })} /></label>
      {(efforts.length > 0 || config.reasoningEffort) && <label>思考强度<select aria-label={`${label(role)}思考强度`} value={config.reasoningEffort ?? ""} onChange={e => update({ reasoningEffort: e.target.value })}><option value="">CLI 默认</option>{efforts.map(effort => <option key={effort} value={effort}>{effort}</option>)}{config.reasoningEffort && !efforts.includes(config.reasoningEffort) && <option value={config.reasoningEffort}>原配置（当前不可选）</option>}</select></label>}
    </fieldset>;
  })}<p>各角色独立使用所选配置；测试执行器运行实际检查，不调用模型。调整已启动会话的配置前，请先暂停并等待执行结束。</p></div>;
}

export default function SupervisionPage() {
  const { projectId } = useParams(); const [params, setParams] = useSearchParams(); const sessionID = params.get("session") ?? "";
  const [sessions, setSessions] = useState<Session[]>([]); const [tasks, setTasks] = useState<Task[]>([]);
  const [sessionBefore, setSessionBefore] = useState<Session>();
  const [loadingSessions, setLoadingSessions] = useState(false);
  const sessionListGeneration = useRef(0);
  const [capabilities, setCapabilities] = useState<Capabilities | null>(null); const [selected, setSelected] = useState<string[]>(() => params.getAll("task"));
  const [roles, setRoles] = useState<RoleConfigs>({}); const [rolesOpen, setRolesOpen] = useState(false);
  const [workspaceOpen, setWorkspaceOpen] = useState(false);
  const [agent, setAgent] = useState("claude-code"); const [budget, setBudget] = useState<Budget | null>(null);
  const [preset, setPreset] = useState<PresetKey>("std");
  const [detailRead, setDetail] = useState<{ value: Detail; task: string; request: number } | null>(null);
  const detail = detailRead?.value.session.id === sessionID && detailRead.value.session.projectId === projectId ? detailRead.value : null;
  const [detailError, setDetailError] = useState("");
  const detailRequest = useRef(0);
  const [entries, setEntries] = useState<ProcessEntry[]>([]);
  const processEntries = useRef<ProcessEntry[]>([]);
  const historyMode = useRef(false);
  const reloadTail = useRef<(() => void) | null>(null);
  const [browsingHistory, setBrowsingHistory] = useState(false);
  const [loadingLatest, setLoadingLatest] = useState(false);
  const [tab, setTab] = useState("all"); const [focusTask, setFocusTask] = useState("");
  const [instruction, setInstruction] = useState(""); const [instructionTask, setInstructionTask] = useState(""); const [immediate, setImmediate] = useState(false);
  const [answers, setAnswers] = useState<Record<string, string>>({}); const [manualNote, setManualNote] = useState(""); const [manualPoint, setManualPoint] = useState(""); const [manualPassed, setManualPassed] = useState(true);
  const [lateAnswer, setLateAnswer] = useState(false);
  const [error, setError] = useState(""); const [loading, setLoading] = useState(true); const [busy, setBusy] = useState(""); const [acceptDrift, setAcceptDrift] = useState(false); const [budgetOpen, setBudgetOpen] = useState(false);
  const [artifact, setArtifact] = useState<{ url: string; title: string; image: boolean } | null>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);
  // 过程历史的分页：首屏/轮询只拿最新一段，hasOlder 表示更早还有记录。
  const [hasOlder, setHasOlder] = useState(false); const [loadingOlder, setLoadingOlder] = useState(false);
  const olderCursor = useRef({ message: 0, event: 0 }); const olderBusy = useRef(false);
  // 删除在途是独立于 busy 的状态：切换会话会把 busy 清掉，但删除请求还没回来。
  const [deleting, setDeleting] = useState(false);
  const generation = useRef(0); const [refresh, setRefresh] = useState(0);
  const defaultAgentProject = useRef<string | undefined>(undefined);
  const savedIgnores = useRef<{ paths: string[]; at: number; projectId: string } | null>(null);
  const projectRef = useRef(projectId); projectRef.current = projectId;
  const focusRef = useRef("");
  const supervisedState = useRef<string | undefined>(undefined);
  supervisedState.current = detail?.session.state;
  const [changes, setChanges] = useState<Changes | null>(null);
  const [diff, setDiff] = useState<{ path: string; note: string; rows: DiffRow[]; added: number; removed: number } | null>(null);
  useEffect(() => { setSelected(params.getAll("task")); }, [projectId]);
  // 只刷新忽略列表，不复用整页刷新：后者会重置用户正在填写的任务选择、预算与档位。
  async function reloadIgnores() {
    const id = projectId ?? "";
    if (!id) return;
    try {
      const latest = await api<{ paths: string[]; dropped?: string[] }>(`/api/projects/${id}/supervision/ignores`);
      if (projectRef.current !== id) return;
      const paths = latest.paths ?? [];
      savedIgnores.current = { paths, at: Date.now(), projectId: id };
      setCapabilities(current => current ? { ...current, ignoredPaths: paths, ignoredPathsDropped: latest.dropped ?? [], ignoredPathsError: undefined } : current);
    } catch { /* 保留当前列表；下一次保存仍按 expectedPaths 校验，不会盲目覆盖。 */ }
  }
  function saveIgnoreView(paths: string[], savedProject: string) {
    if (savedProject !== projectRef.current) return;
    savedIgnores.current = { paths, at: Date.now(), projectId: savedProject };
    setCapabilities(current => current ? { ...current, ignoredPaths: paths, ignoredPathsDropped: [], ignoredPathsError: undefined } : current);
  }
  useEffect(() => { let alive = true; const startedAt = Date.now(); savedIgnores.current = null; setLoading(true); setError(""); setTasks([]); setCapabilities(null);
    void Promise.all([api<Task[]>(`/api/projects/${projectId}/tasks`), api<Capabilities>(`/api/projects/${projectId}/supervision/capabilities`)]).then(([taskList, caps]) => {
      if (!alive) return;
      // 在途请求可能早于一次保存返回：让较新的保存结果覆盖它，否则随后的“移除”
      // 会用这份陈旧列表把刚添加的项写回去。保存必须属于当前项目。
      const saved = savedIgnores.current;
      const newer = !!saved && saved.projectId === projectId && saved.at >= startedAt;
      const effective = newer ? { ...caps, ignoredPaths: saved!.paths, ignoredPathsError: undefined } : caps;
      if (newer) savedIgnores.current = null;
      setTasks(taskList); setCapabilities(effective); setBudget(effective.defaultBudget); setPreset("std");
      if (defaultAgentProject.current !== projectId) {
        defaultAgentProject.current = projectId;
        setAgent(effective.defaultAgentId);
      }
    }).catch(cause => { if (alive) setError(message(cause)); }).finally(() => { if (alive) setLoading(false); });
    return () => { alive = false; };
  }, [projectId, refresh]);
  useEffect(() => { let alive = true; sessionListGeneration.current++; setSessions([]); setSessionBefore(undefined); setLoadingSessions(false);
    void api<Session[]>(`/api/projects/${projectId}/supervision`).then(list => {
      if (alive) {
        const history = list.filter(sessionInHistory);
        setSessions(current => mergeSessions(current, list));
        setSessionBefore(history.length === 100 ? history[99] : undefined);
      }
    }).catch(cause => { if (alive) setError(message(cause)); });
    return () => { alive = false; };
  }, [projectId, refresh]);
  async function loadOlderSessions() {
    if (!sessionBefore || loadingSessions) return;
    setLoadingSessions(true);
    const project = projectId;
    const currentGeneration = sessionListGeneration.current;
    const stillCurrent = () => projectRef.current === project && sessionListGeneration.current === currentGeneration;
    try {
      const cursor = new URLSearchParams({ before: sessionBefore.id, beforeAt: sessionBefore.createdAt });
      const list = await api<Session[]>(`/api/projects/${project}/supervision?${cursor}`);
      if (!stillCurrent()) return;
      setSessions(current => mergeSessions(current, list));
      setSessionBefore(list.length === 100 ? list[99] : undefined);
    } catch (cause) {
      if (stillCurrent()) setError(message(cause));
    } finally {
      if (stillCurrent()) setLoadingSessions(false);
    }
  }
  function storeProcess(next: ProcessEntry[], mode: "older" | "tail" | "forward") {
    const merged = mergeProcess(mode === "tail" ? [] : processEntries.current, next);
    if (merged === processEntries.current) return;
    const older = mode === "older";
    const keep = new Set<string>();
    const windowFor = (events: boolean, limit: number) => {
      const items = merged.filter(entry => !!entry.type === events);
      if (items.length <= limit) {
        for (const item of items) keep.add(item.id);
        return;
      }
      // The backend's cursor remains usable after dropping rows in either
      // direction. Returning to live mode requests the tail again.
      // Storage cursors follow insert order. Presentation timestamps can
      // arrive out of order, in particular after a remote reconnect.
      items.sort((a, b) => a.cursor - b.cursor);
      const retained = older ? items.slice(0, limit) : items.slice(-limit);
      for (const item of retained) keep.add(item.id);
      if (!older) {
        olderCursor.current[events ? "event" : "message"] = retained[0].cursor;
        setHasOlder(true);
      }
    };
    windowFor(false, 400);
    windowFor(true, 800);
    processEntries.current = merged.filter(entry => keep.has(entry.id));
    setEntries(processEntries.current);
  }
  useEffect(() => {
    generation.current++;
    setLateAnswer(false);
    processEntries.current = []; historyMode.current = false; setBrowsingHistory(false); setLoadingLatest(false);
    setDetail(null); setDetailError(""); setEntries([]); setError(""); setFocusTask(""); focusRef.current = ""; setChanges(null); setDiff(null); setAcceptDrift(false); setBudgetOpen(false); setRolesOpen(false); setWorkspaceOpen(false); setRoles({}); setAnswers({}); setArtifact(null); setConfirmDelete(false); setBusy(""); setInstruction(""); setInstructionTask(""); setImmediate(false); setManualNote(""); setManualPoint(""); setManualPassed(true); setHasOlder(false); setLoadingOlder(false); olderCursor.current = { message: 0, event: 0 }; olderBusy.current = false;
  }, [sessionID, projectId]);

  async function refreshDetail(signal?: AbortSignal) {
    const current = generation.current;
    const task = focusRef.current;
    const request = ++detailRequest.current;
    const stillCurrent = () => !signal?.aborted && current === generation.current && task === focusRef.current;
    let value: Detail;
    try {
      value = await api<Detail>(`/api/supervision/${sessionID}?view=page&taskId=${encodeURIComponent(task)}`, { signal }, 0);
    } catch (cause) {
      if (stillCurrent() && request === detailRequest.current) throw cause;
      return;
    }
    if (!stillCurrent()) return;
    if (value.session.id !== sessionID || value.session.projectId !== projectId) throw Error("该托管会话不属于当前项目");
    setDetail(previous => {
      if (previous?.value.session.id === sessionID) {
        const previousVersion = previous.value.session.stateVersion;
        if (previousVersion > value.session.stateVersion || (previousVersion === value.session.stateVersion && previous.request > request)) return previous;
      }
      return { value, task, request };
    });
    if (request === detailRequest.current) {
      setDetailError("");
      setSessions(list => mergeSessions(list, [value.session]));
    }
    return value;
  }

  useEffect(() => {
    if (!sessionID) return;
    const controller = new AbortController();
    let timer: number;
    async function poll() {
      let delay = 6000;
      try {
        const value = await refreshDetail(controller.signal);
        if (value && terminal(value.session.state)) {
          delay = value.session.workspaceHeld || value.protection?.state === "releasing" ? 2000 : 10000;
        }
      } catch (cause) {
        if (!controller.signal.aborted) setDetailError(message(cause));
      }
      if (!controller.signal.aborted) timer = window.setTimeout(() => void poll(), delay);
    }
    void poll();
    return () => { controller.abort(); window.clearTimeout(timer); };
  }, [sessionID, projectId, focusTask]);

  const loadedSession = detail?.session.id;
  useEffect(() => {
    if (!loadedSession) return;
    const current = generation.current;
    let controller = new AbortController();
    let timer: number;
    let afterMessage = 0, afterEvent = 0, firstPage = true;
    const poll = async (signal: AbortSignal, restoringHistory = false) => {
      try {
        let more = !historyMode.current; let pages = 0;
        while (more && pages++ < 8) {
          // 首屏从最新一条往回取（tail=1）。正序游标只能拿到最早的消息，长会话要等
          // 好几轮轮询才追到正在发生的事。
          const wasFirst = firstPage;
          const page = await api<ProcessPage>(`/api/supervision/${loadedSession}/process?outputOnly=1&afterMessage=${afterMessage}&afterEvent=${afterEvent}${wasFirst ? "&tail=1" : ""}`, { signal });
          if (signal.aborted || current !== generation.current) return;
          if (historyMode.current) break;
          firstPage = false;
          if (wasFirst) {
            olderCursor.current = { message: page.beforeMessage ?? 0, event: page.beforeEvent ?? 0 };
            setHasOlder(!!page.hasOlder);
            setLoadingLatest(false);
            setBrowsingHistory(false);
            if (restoringHistory) {
              transcriptStick.current = true;
              setAtLatest(true);
            }
          }
          const outputs = page.events.filter(event => event.type === "verification.output" || event.type === "supervision.progress");
          storeProcess([...page.messages, ...outputs], wasFirst ? "tail" : "forward");
          afterMessage = page.afterMessage; afterEvent = page.afterEvent; more = page.hasMore;
        }
      } catch (cause) {
        if (signal.aborted || current !== generation.current) return;
        if (restoringHistory && firstPage) {
          historyMode.current = true;
          setLoadingLatest(false);
        }
        setError(message(cause));
      }
      // 终态会话的数据基本不再变化，降频到 10 秒，避免页面开着就每 2 秒空转。
      if (!signal.aborted) timer = window.setTimeout(() => void poll(signal), terminal(supervisedState.current ?? "") ? 10000 : 2000);
    };
    reloadTail.current = () => {
      controller.abort(); window.clearTimeout(timer);
      controller = new AbortController();
      historyMode.current = false;
      afterMessage = 0; afterEvent = 0; firstPage = true;
      setLoadingLatest(true);
      setError("");
      void poll(controller.signal, true);
    };
    void poll(controller.signal);
    return () => { reloadTail.current = null; controller.abort(); window.clearTimeout(timer); };
  }, [loadedSession, projectId]);
  useEffect(() => () => { if (artifact) URL.revokeObjectURL(artifact.url); }, [artifact]);
  async function loadOlder() {
    if (olderBusy.current || loadingLatest || !sessionID) return;
    const cursor = olderCursor.current;
    if (!cursor.message && !cursor.event) return;
    const current = generation.current;
    const wasBrowsing = historyMode.current;
    historyMode.current = true; setBrowsingHistory(true);
    olderBusy.current = true; setLoadingOlder(true);
    try {
      const page = await api<ProcessPage>(`/api/supervision/${sessionID}/process?outputOnly=1&beforeMessage=${cursor.message}&beforeEvent=${cursor.event}`);
      if (current !== generation.current || !historyMode.current) return;
      const outputs = page.events.filter(event => event.type === "verification.output" || event.type === "supervision.progress");
      olderCursor.current = { message: page.beforeMessage ?? cursor.message, event: page.beforeEvent ?? cursor.event };
      setHasOlder(!!page.hasOlder);
      storeProcess([...page.messages, ...outputs], "older");
    } catch (cause) {
      if (current === generation.current && historyMode.current) {
        historyMode.current = wasBrowsing; setBrowsingHistory(wasBrowsing); setError(message(cause));
      }
    }
    finally { if (current === generation.current) { olderBusy.current = false; setLoadingOlder(false); } }
  }
  async function act(name: string, work: (stillCurrent: () => boolean) => Promise<unknown>) {
    const current = generation.current; setBusy(name); setError("");
    const stillCurrent = () => current === generation.current;
    try {
      await work(stillCurrent);
      if (stillCurrent() && sessionID) {
        try { await refreshDetail(); }
        catch (cause) { if (stillCurrent()) setDetailError(message(cause)); }
      }
    } catch (cause) {
      if (stillCurrent()) setError(message(cause));
    } finally {
      if (stillCurrent()) setBusy("");
    }
  }
  const post = <T,>(path: string, body: unknown) => supervisionWrite<T>(`/api/supervision/${sessionID}/${path}`, "POST", body);
  const answerQuestion = (questionId: string) => void act("answer", async stillCurrent => {
    setLateAnswer(false);
    const receipt = await post<AnswerReceipt>(`questions/${questionId}/answer`, { answer: answers[questionId] });
    if (stillCurrent()) setLateAnswer(receipt?.late === true);
  });
  // 删除后不能再回读该会话的详情，所以不走 act()。
  async function removeSession() {
    if (!ss || deleting) return;
    const current = generation.current; const target = sessionID;
    setDeleting(true); setBusy("delete"); setError("");
    try {
      await api(`/api/supervision/${target}?stateVersion=${ss.stateVersion}`, { method: "DELETE" });
      // 从列表里去掉被删的会话与当前选中项无关；其余清理只对发起删除时的那个会话
      // 生效——请求在途时用户可能已经切到别的会话，不能把它清空。
      setSessions(list => list.filter(item => item.id !== target));
      if (current !== generation.current) return;
      setConfirmDelete(false); setDetail(null); setEntries([]);
      chooseSession(""); setRefresh(value => value + 1);
    } catch (cause) { if (current === generation.current) setError(message(cause)); }
    finally { setDeleting(false); if (current === generation.current) setBusy(""); }
  }
  const ss = detail?.session; const active = ss && !terminal(ss.state) && ss.state !== "draft";
  const result = ss && detail && terminal(ss.state) ? detail.result ?? {
    completed: finalized(ss.state) ? detail.tasks.filter(task => task.phase === "accepted").length : 0,
    total: detail.tasks.length,
    issues: detail.tasks.filter(task => !finalized(ss.state) || task.phase !== "accepted").map(task => {
      const disposition = detail.events
        .filter(event => event.type === "task.disposition")
        .map(event => object(event.payload))
        .find(payload => payload?.taskId === task.taskId);
      return {
        taskId: task.taskId,
        title: task.taskSnapshot.title ?? "",
        phase: task.phase,
        reason: disposition?.disposition === task.phase && typeof disposition.reason === "string" ? disposition.reason : undefined,
      };
    }),
  } : undefined;
  const handoff = result ? protectionMessage(detail?.protection?.state) : "";
  // 启动前先看项目目录有没有被普通运行占用：有就把占用记录和处理方式摆进弹窗，
  // 没有就直接启动。读取失败不拦人——服务端启动时自己还会再判定一次。
  const startSupervision = async () => {
    if (!ss || busy) return;
    const current = generation.current;
    if (projectId) {
      // 预检是异步的：先占住 busy，否则双击会并发发起两次启动。
      setBusy("start");
      try {
        if ((await loadWorkspaceOperations(projectId)).length) {
          if (current !== generation.current) return;
          setWorkspaceOpen(true); setBusy(""); return;
        }
      } catch { /* 交给服务端判定 */ }
      // 预检期间切了会话就放弃这次启动。busy 已由会话重置逻辑清空，这里不能再清一次，
      // 否则会把新会话正在进行的操作误标成空闲。
      if (current !== generation.current) return;
    }
    void act("start", () => post("start", { stateVersion: ss.stateVersion }));
  };
  // 二次确认只在 armed 的那个状态下有效：会话状态一变（启动、结束）就撤销，
  // 否则草稿上点过的确认会在终态报告里变成“一次点击即删除”。
  const armedState = ss ? `${sessionID}:${ss.state}` : "";
  useEffect(() => { setConfirmDelete(false); }, [armedState]);
  const protectionHeld = !!detail?.protection && !["released", "not_acquired"].includes(detail.protection.state);
  const turnPct = ss && ss.budget.maxAgentTurns > 0 ? Math.min(100, Math.round(ss.usedTurns / ss.budget.maxAgentTurns * 100)) : 0;
  const timePct = ss && ss.budget.maxActiveMillis > 0 ? Math.min(100, Math.round(ss.activeMillis / ss.budget.maxActiveMillis * 100)) : 0;
  const storagePct = detail?.storage?.limitBytes ? Math.min(100, Math.round(detail.storage.bytes / detail.storage.limitBytes * 100)) : 0;
  const ringPct = Math.max(turnPct, timePct, storagePct);
  const budgetPresets: { key: PresetKey; name: string; hint: string; patch: Partial<Budget> }[] = capabilities && budget ? [
    { key: "fast", name: "⚡ 快速", hint: `单轮 ${Math.round(Math.max(60000, capabilities.defaultBudget.maxTurnMillis / 2) / 60000)} 分钟 · 修复 2 次 · 适合小改动`, patch: { maxTurnMillis: Math.max(60000, Math.round(capabilities.defaultBudget.maxTurnMillis / 2)), maxFixRounds: 2, maxTransientRetries: 3 } },
    { key: "std", name: "◐ 标准", hint: "项目默认预算 · 多数任务够用", patch: { ...capabilities.defaultBudget } },
    { key: "deep", name: "◈ 深度", hint: "修复 10 次 · 适合跨文件重构", patch: { maxFixRounds: 10, maxTransientRetries: 10 } },
  ] : [];
  const applyPreset = (key: PresetKey) => { const item = budgetPresets.find(p => p.key === key); if (!item || !budget) return; setBudget({ ...budget, ...item.patch }); setPreset(key); };
  const presetLabel = presetNames[preset];
  const advancedSummary = `角色${Object.keys(roles).length ? "已自定义" : "跟随默认"} · 预算${presetLabel}`;
  const eligibleTasks = tasks.filter(task => task.status === "todo" || task.status === "action_required");
  const eligibleIDs = new Set(eligibleTasks.map(task => task.id));
  const selectedTaskIDs = [...new Set(selected)].filter(id => eligibleIDs.has(id));
  const skippedSelections = new Set(selected).size - selectedTaskIDs.length;
  const ignorePanel = projectId && capabilities && <BaselineIgnores key={`ignores:${projectId}`} projectId={projectId} paths={capabilities.ignoredPaths ?? []} dropped={capabilities.ignoredPathsDropped ?? []} loadError={capabilities.ignoredPathsError} reload={() => void reloadIgnores()} changed={saveIgnoreView} />;
  const sessionOptions = ss && ss.projectId === projectId
    ? [ss, ...sessions.filter(item => item.id !== ss.id)] : sessions;
  const focused = detail?.tasks.find(task => task.taskId === focusTask) ?? detail?.tasks[0]; const plan = detail?.plans.find(item => item.taskId === focused?.taskId);
  const loadingTaskEvidence = detailRead?.task !== focusTask;
  const latestJob = focused && detail?.jobs.find(job => job.taskId === focused.taskId && job.planRevision === focused.planRevision && job.requirementsRevision === focused.requirementsRevision);
  const failedJob = focused?.phase === "needs_repair" && !loadingTaskEvidence && latestJob?.state === "failed" ? latestJob : undefined;
  function focusOnTask(taskId: string) {
    if (focusRef.current === taskId) return;
    focusRef.current = taskId;
    setFocusTask(taskId);
    setDetailError("");
    setManualPoint("");
    setManualNote("");
    setManualPassed(true);
  }
  const transcript = useMemo(() => {
    const items: { entry: ProcessEntry; content: string; copyContent?: string }[] = [];
    const outputRuns = new Map<string, { index: number; text: string }>();
    for (const entry of entries) {
      if (entry.type === "verification.output") {
        const text = object(entry.payload)?.text;
        if (typeof text !== "string" || text === "") continue;
        const key = entry.runId || entry.id;
        const existing = outputRuns.get(key);
        if (existing) { existing.text += text; continue; }
        outputRuns.set(key, { index: items.length, text });
        items.push({ entry, content: "", copyContent: "" });
        continue;
      }
      const message = transcriptContent(entry);
      if (message) items.push({ entry, ...message });
    }
    // 同一次检查的输出原本按管道分块写成多条事件，这里按 runId 合并成一条消息，
    // 避免测试输出在对话里炸成上百张碎片卡片。
    const outputByIndex = new Map([...outputRuns.values()].map(group => [group.index, group.text]));
    return items.flatMap((item, index) => {
      const output = outputByIndex.get(index);
      if (output === undefined) return [item];
      return output.trim() ? [{ ...item, ...formatVerificationOutput(output) }] : [];
    });
  }, [entries]);
  const visibleEntries = transcript.filter(({ entry }) =>
    (tab === "all" || entry.agentRole === tab) && (!focusTask || !entry.taskId || entry.taskId === focusTask));
  // 过程是持续追加的日志：贴底时自动跟随最新，用户往上翻查历史时不再被拽回去。
  const transcriptRef = useRef<HTMLDivElement | null>(null);
  const transcriptStick = useRef(true);
  // 离开底部时要给回程入口：没有它，用户翻查历史后既不会被自动跟随，也不知道上面有新内容。
  const [atLatest, setAtLatest] = useState(true);
  const trackTranscriptStick = () => {
    const node = transcriptRef.current;
    if (!node) return;
    const stick = node.scrollHeight - node.scrollTop - node.clientHeight < 48;
    transcriptStick.current = stick;
    setAtLatest(stick);
  };
  const jumpToLatest = () => {
    transcriptStick.current = true;
    if (historyMode.current) {
      reloadTail.current?.();
      return;
    }
    const node = transcriptRef.current;
    if (node) node.scrollTop = node.scrollHeight;
    setAtLatest(true);
  };
  // 换会话 / 换标签 / 换任务都重新贴底：否则上一处往上翻过的状态会被带进新内容。
  useEffect(() => { transcriptStick.current = true; setAtLatest(true); }, [sessionID, tab, focusTask]);
  useEffect(() => {
    const node = transcriptRef.current;
    if (node && transcriptStick.current) node.scrollTop = node.scrollHeight;
  }, [entries, sessionID, tab, focusTask]);
  const chooseSession = (id: string) => setParams(id ? { session: id } : {});
  async function openArtifact(execution: string, asset: string) {
    const current = generation.current; const response = await fetch(apiURL(`/api/supervision/${sessionID}/artifacts/${execution}/${asset}`), { headers: sessionHeaders() });
    if (!response.ok) throw Error("无法读取浏览器产物"); const blob = await response.blob();
    if (current === generation.current) setArtifact({ url: URL.createObjectURL(blob), title: asset, image: asset.endsWith(".png") });
  }
  async function loadChanges() {
    const current = generation.current;
    const value = await api<Changes>(`/api/supervision/${sessionID}/changes`);
    if (current === generation.current) setChanges(value);
  }
  async function loadDiff(change: Changes["changes"][number]) {
    if (!changes) return;
    const current = generation.current;
    // 缺失的一侧按空内容参与比较：新增文件就是整页绿色、删除就是整页红色。
    // 用“（文件不存在）”占位反而会把它当成新增的一行，读起来像文件里真出现了这句话。
    const read = async (revision: string, hash: string) => {
      if (!hash) return "";
      const response = await fetch(apiURL(`/api/supervision/${sessionID}/source?revisionId=${revision}&path=${encodeURIComponent(change.path)}`), { headers: sessionHeaders() });
      if (!response.ok) throw Error("无法读取该版本文件");
      return response.text();
    };
    const [before, after] = await Promise.all([read(changes.baselineRevisionId, change.beforeSha256), read(changes.currentRevisionId, change.afterSha256)]);
    // 两个版本都会完整读回，这里只按行算出改动，页面不再铺两份全文。
    const note = !change.beforeSha256 ? "新增文件" : !change.afterSha256 ? "已删除" : "";
    if (current === generation.current) setDiff({ path: change.path, note, ...diffRows(before, after) });
  }
  return <section id="workspace-panel-supervision" role="tabpanel" className="supervision-page" aria-labelledby="workspace-tab-supervision">
    <header className="supervision-heading"><div className="supervision-actions"><select aria-label="托管会话" value={sessionID} onChange={e => chooseSession(e.target.value)}><option value="">新建托管</option>{sessionOptions.map(item => <option key={item.id} value={item.id}>{time(item.createdAt)} · {label(item.state)}{item.workspaceHeld && terminal(item.state) ? " · 正在交还" : ""}</option>)}</select><button onClick={() => { if (sessionID) chooseSession(""); else setRefresh(v => v + 1); }}>新建 / 刷新</button>{sessionBefore && <button type="button" disabled={loadingSessions} onClick={() => void loadOlderSessions()}>更早的会话</button>}</div></header>
    {error && <div className="supervision-error" role="alert">{error}<button onClick={() => setError("")}>关闭</button></div>}
    {detailError && <p className="supervision-error" role="alert">读取托管状态失败。{detailError}</p>}
    {lateAnswer && <p role="status">{lateAnswerMessage}</p>}
    {loading && !sessionID && <p role="status">正在读取任务与托管能力…</p>}
    {!sessionID && !loading && <form className="supervision-create" onSubmit={e => { e.preventDefault(); if (!budget || !selectedTaskIDs.length || selectedTaskIDs.length > (capabilities?.maxTasks ?? 500)) return; const current = generation.current; void act("create", async () => { const created = await supervisionWrite<Session>(`/api/projects/${projectId}/supervision`, "POST", { taskIds: selectedTaskIDs, schedulerAgentId: agent, roles, budget }); if (current !== generation.current) return; setSessions(list => mergeSessions(list, [created])); chooseSession(created.id); }); }}>
      {capabilities?.target && <div className="supervision-env-line"><span><strong>执行环境</strong>{capabilities.target.environment} · {capabilities.target.runnerId}{capabilities.target.reason && ` · ${capabilities.target.reason}`}</span></div>}
      <div className="supervision-step"><h3>选择任务{selectedTaskIDs.length > 0 && <small className="supervision-step-count">已选 {selectedTaskIDs.length} 项</small>}</h3>{skippedSelections > 0 && <p role="status">已排除 {skippedSelections} 项当前不可托管或已不存在的预选任务。</p>}<div className="supervision-task-picker">{eligibleTasks.map(task => <label key={task.id}><input type="checkbox" checked={selected.includes(task.id)} onChange={e => setSelected(ids => e.target.checked ? [...ids, task.id] : ids.filter(id => id !== task.id))} /><span>{task.title}</span><small>{task.status}</small></label>)}{tasks.length === 0 && <p>当前项目还没有任务。<Link to="../tasks/board">前往任务看板</Link></p>}</div></div>
      <div className="supervision-step"><h3>执行 Agent</h3><div className="supervision-agent-grid" role="radiogroup" aria-label="项目环境 Agent">{capabilities?.agents.map(item => {
        const selected = agent === item.agentId; const unavailable = !item.available;
        const status = unavailable ? (item.state ? label(item.state) : "不可用") : item.state && item.state !== "ready" ? label(item.state) : "已就绪";
        // 副标题：不可用工具说明原因；原因与状态行重复时（如「受控适配待实现」/
        // 「适配待实现」）不再复述一遍。可用工具显示环境来源。
        const hint = unavailable
          ? item.reason && !(item.state && item.reason.includes(label(item.state))) ? item.reason : ""
          : "项目目标环境";
        return <button type="button" key={item.agentId} role="radio" aria-checked={selected} className={`supervision-agent-card${selected ? " selected" : ""}`} disabled={unavailable} title={item.reason ?? (unavailable ? `${item.name ?? item.agentId} 不可用` : item.name ?? item.agentId)} onClick={() => setAgent(item.agentId)}>
          <span className={`supervision-agent-mark ${item.agentId}`}><AgentMark agentId={item.agentId} /></span>
          <span className="supervision-agent-copy"><b>{item.name ?? item.agentId}</b>{hint && <small>{hint}</small>}</span>
          <span className={`supervision-agent-state ${unavailable ? "unavailable" : ""}`}>{status}</span>
          {selected && <i className="supervision-agent-check" aria-hidden="true">✓</i>}
          {item.agentId === capabilities.defaultAgentId && <em className="supervision-agent-default">默认</em>}
        </button>;
      })}</div></div>
      <div className="supervision-step"><h3>资源预算<small className="supervision-step-count">默认标准档</small></h3><div className="supervision-preset-row">{budgetPresets.map(item => <button type="button" key={item.key} className={`supervision-preset-chip${preset === item.key ? " on" : ""}`} aria-pressed={preset === item.key} disabled={!!busy} onClick={() => applyPreset(item.key)}><strong>{item.name}</strong><small>{item.hint}</small></button>)}</div><details className="supervision-advanced"><summary><span className="supervision-advanced-title">高级：角色级配置、自定义预算与基线忽略目录</span><span className="supervision-advanced-sum">{advancedSummary}</span></summary><div className="supervision-advanced-body"><RoleFields value={roles} change={setRoles} capabilities={capabilities} fallback={agent} />{budget && <BudgetFields value={budget} change={value => { setBudget(value); setPreset("custom"); }} />}{ignorePanel}</div></details></div>
      <div className="supervision-create-foot"><button className="primary" disabled={!!busy || !selectedTaskIDs.length || selectedTaskIDs.length > (capabilities?.maxTasks ?? 500) || !capabilities?.agents.find(item => item.agentId === agent)?.available}>创建托管草稿（{selectedTaskIDs.length} 项 · {presetLabel}）</button></div>
    </form>}
    {sessionID && !detail && <p role="status">正在回读托管状态与历史过程…</p>}
    {ss && detail && <>
      <div className="supervision-status"><div className="supervision-status-main"><span className="supervision-budget-ring" title="回合、时间和存储预算中最高的使用比例"><span className="supervision-ring"><svg aria-hidden="true" viewBox="0 0 46 46" width="46" height="46"><circle className="bg" cx="23" cy="23" r="19" /><circle className="fg" cx="23" cy="23" r="19" style={{ strokeDasharray: `${ringPct * 1.194} 120` }} /></svg><b>{ringPct}%</b></span><small>预算已用</small></span><div className="supervision-meters"><div className="supervision-state-line"><strong>{label(ss.state)}</strong>{ss.reason && <code title={ss.reason}>{label(ss.reason)}</code>}{ss.recoveryState !== "ready" && <span>恢复核对：{label(ss.recoveryState)}</span>}</div>{active && detail.progress && <LiveProgress progress={detail.progress} serverTime={detail.serverTime} reason={ss.state === "running" || ss.state === "finalizing" ? ss.reason : undefined} task={detail.tasks.find(item => item.taskId === detail.progress?.taskId)?.taskSnapshot.title} maxTurnMillis={ss.budget.maxTurnMillis} />}<div className="supervision-meter"><span>调用 {ss.usedTurns} / {ss.budget.maxAgentTurns}（执行预占 {ss.reservedTurns}；最终验收保留 {ss.budget.finalReservePercent}%）</span><div className="bar"><i style={{ width: `${turnPct}%` }} /></div></div><div className="supervision-meter"><span title="预算口径：只在服务端写入会话状态时累计，Agent 回合进行中不会实时变化；实时进度见状态行">活动 {Math.ceil(ss.activeMillis / 60000)} / {Math.ceil(ss.budget.maxActiveMillis / 60000)} 分钟</span><div className="bar"><i className="blue" style={{ width: `${timePct}%` }} /></div></div>{detail.storage && <div className="supervision-meter" title="统计源码、对话、计划、证据和产物的逻辑字节；共享数据库页、索引和 WAL 不计入会话预算"><span>存储 {(detail.storage.bytes / 1048576).toFixed(1)} / {Math.round(detail.storage.limitBytes / 1048576)} MiB{detail.storage.reservedBytes ? `（产物预占 ${(detail.storage.reservedBytes / 1048576).toFixed(1)} MiB）` : ""}{detail.storage.diskFreeBytes !== undefined ? ` · 磁盘可用 ${(detail.storage.diskFreeBytes / 1073741824).toFixed(1)} GiB` : ""}</span><div className="bar"><i className="amber" style={{ width: `${storagePct}%` }} /></div></div>}</div></div><div className="supervision-actions">
        {ss.state === "draft" && <button className="primary" disabled={!!busy} onClick={() => void startSupervision()}>{busy === "start" ? "正在核对执行环境…" : "启动托管"}</button>}
        {(ss.state === "draft" || terminal(ss.state)) && <button disabled={!!busy || protectionHeld || !!ss.workspaceHeld || deleting} onClick={() => setConfirmDelete(true)}>删除托管记录</button>}
        {active && ["running", "finalizing"].includes(ss.state) && <button disabled={!!busy} onClick={() => void act("pause", () => post("control", { stateVersion: ss.stateVersion, action: "pause" }))}>暂停</button>}
        {active && ["paused", "needs_input"].includes(ss.state) && <button disabled={!!busy} onClick={() => void act("resume", () => post("control", { stateVersion: ss.stateVersion, action: "resume", acceptDrift }))}>核对并继续</button>}
        {active && <button disabled={!!busy || ss.control === "stop"} onClick={() => void act("stop", () => post("control", { stateVersion: ss.stateVersion, action: "stop" }))}>停止并交还任务</button>}
        {["draft", "paused", "needs_input"].includes(ss.state) && <button disabled={!!busy || ss.recoveryState !== "ready"} onClick={() => { setRoles(ss.roles ?? {}); setRolesOpen(v => !v); }}>角色配置</button>}
        {!terminal(ss.state) && <button onClick={() => { setBudget(ss.budget); setBudgetOpen(v => !v); }}>调整预算</button>}
      </div></div>
      {(ss.state === "draft" || terminal(ss.state)) && confirmDelete && <div className="supervision-actions">
        <p role="status">永久删除这次托管的过程、证据和产物。任务看板中的任务及项目文件会保留。</p>
        <button disabled={!!busy || protectionHeld || !!ss.workspaceHeld || deleting} onClick={() => void removeSession()}>确认删除</button>
        <button disabled={!!busy || deleting} onClick={() => setConfirmDelete(false)}>取消删除</button>
      </div>}
      {detail.captureError && <><p className="supervision-error" role="alert">{detail.captureError}</p>{ignorePanel}</>}{detail.schedulerError && <p className="supervision-error supervision-scheduler-error" role="alert">{detail.schedulerError}</p>}
      {active && ["paused", "needs_input"].includes(ss.state) && <label className="supervision-drift"><input type="checkbox" checked={acceptDrift} onChange={e => setAcceptDrift(e.target.checked)} />接受当前目录 / 规则变更并重新验收（保留启动基线与历史）</label>}
      {detail.wait && <p role="status" className="supervision-wait">正在等待：{detail.wait.condition} · 下次复查：{time(detail.wait.nextCheckAt)}（每30秒核对目录与依赖，复查到点后重新判断；连续三轮无新事实将交还处理）</p>}
      {budgetOpen && budget && <form className="supervision-budget-edit" onSubmit={e => { e.preventDefault(); void act("budget", async stillCurrent => { await supervisionWrite(`/api/supervision/${sessionID}/budget`, "PUT", { stateVersion: ss.stateVersion, budget }); if (stillCurrent()) setBudgetOpen(false); }); }}><BudgetFields value={budget} change={value => { setBudget(value); setPreset("custom"); }} /><button disabled={!!busy}>保存预算</button></form>}
      {rolesOpen && <form className="supervision-budget-edit" onSubmit={e => { e.preventDefault(); void act("roles", async stillCurrent => { await supervisionWrite(`/api/supervision/${sessionID}/roles`, "PUT", { stateVersion: ss.stateVersion, roles }); if (stillCurrent()) setRolesOpen(false); }); }}><RoleFields value={roles} change={setRoles} capabilities={capabilities} fallback={ss.schedulerAgentId ?? "claude-code"} /><button disabled={!!busy}>保存角色配置</button></form>}
      {result && <section className="supervision-report">
        <h3>托管结果：{label(ss.state)}</h3>
        <SupervisionResultSummary result={result} />
        {handoff && <p role="status" className="supervision-protection">{handoff}</p>}
        <button disabled={!!busy || protectionHeld || !detail.artifacts?.some(asset => asset.state === "present")} onClick={() => void act("clean", () => api(`/api/supervision/${sessionID}/artifacts`, { method: "DELETE" }))}>清理原始截图与报告文件（保留结构化结果）</button>
        <Raw title="收口诊断记录" value={detail.events.filter(event => ["task.disposition", "session.completed", "session.completed_with_issues", "session.failed", "session.stopped"].includes(event.type))} />
      </section>}
      <div className="supervision-grid"><aside className="supervision-tasks"><h3>选中任务 <small>{detail.tasks.length}</small></h3><button className={!focusTask ? "selected" : ""} onClick={() => focusOnTask("")}>查看全部过程</button>{detail.tasks.map(task => <button className={focusTask === task.taskId ? "selected" : ""} key={task.taskId} onClick={() => focusOnTask(task.taskId)}><strong>{task.taskSnapshot.title ?? task.taskId}</strong><span className="supervision-task-meta"><em className={`ph ph-${phaseClass(task.phase)}`}>{finalized(ss.state) && task.phase === "accepted" ? "已验收" : label(task.phase)}</em><small>{acceptanceEvidenceLabels[task.evidenceFreshness] ?? label(task.evidenceFreshness)}</small></span><span className="supervision-mini-steps" aria-hidden="true">{[1, 2, 3, 4].map(step => <i key={step} className={step <= phaseSteps(task.phase) ? `d${step}` : ""} />)}</span><small>要求 v{task.requirementsRevision} / 计划 v{task.planRevision} · 修复 {task.fixRounds}</small></button>)}</aside>
      <main className="supervision-process">
        <div className="supervision-process-tabs" role="tablist" aria-label="托管对话">{[["all", "全部过程"], ["scheduler", "调度对话"], ["implementation", "实施"], ["test", "测试"], ["review", "审查"]].map(([key, title]) => <button role="tab" aria-selected={tab === key} key={key} onClick={() => setTab(key)}>{title}</button>)}</div>
        <div className="supervision-transcript" role="log" aria-live="off" ref={transcriptRef} onScroll={trackTranscriptStick}>
          <div className="timeline">
            {hasOlder && <div className="supervision-load-older"><button type="button" disabled={loadingOlder || loadingLatest} onClick={() => void loadOlder()}>{loadingOlder ? "正在加载更早记录…" : "加载更早记录"}</button></div>}
            {visibleEntries.length === 0 && <p className="supervision-empty">{ss.state === "draft" ? "启动后将在这里显示托管对话和测试输出。" : "暂无对话记录。"}</p>}
            {visibleEntries.map(({ entry, content, copyContent }) => <div className="timeline-item" key={entry.id}>
              <div className="timeline-entry message-entry">
                <ConversationMessage role={entry.role === "user" ? "user" : "assistant"}
                  speaker={entry.role === "user" ? "任务" : agentSpeaker(entry.agentRole, entry.type)}
                  createdAt={entry.createdAt} content={content} copyContent={copyContent} plainText={entry.role === "user"} fail={setError} />
              </div>
            </div>)}
          </div>
        </div>
        {(!atLatest || browsingHistory) && <button type="button" className="supervision-jump-latest" disabled={loadingLatest} onClick={jumpToLatest}>{loadingLatest ? "正在加载最新记录…" : "↓ 回到最新"}</button>}
        {active && <form className="supervision-instruction" onSubmit={e => { e.preventDefault(); void act("instruction", async stillCurrent => { await post("instructions", { stateVersion: ss.stateVersion, taskId: instructionTask, content: instruction, immediate }); if (stillCurrent()) setInstruction(""); }); }}><label>补充要求<textarea required maxLength={16000} value={instruction} onChange={e => setInstruction(e.target.value)} placeholder="补充目标、限制或发现的问题…" /></label><div className="supervision-actions"><select aria-label="补充要求范围" value={instructionTask} onChange={e => setInstructionTask(e.target.value)}><option value="">全局要求</option>{detail.tasks.map(task => <option key={task.taskId} value={task.taskId}>{task.taskSnapshot.title}</option>)}</select><label><input type="checkbox" checked={immediate} onChange={e => setImmediate(e.target.checked)} />中断当前回合后处理</label><button disabled={!!busy || !instruction.trim()}>发送要求</button></div></form>}
      </main>
      <aside className="supervision-inspector"><h3>{focused?.taskSnapshot.title ?? "计划与验收"}</h3>{focused && <p>{focused.taskSnapshot.description}</p>}{plan ? <><p>{plan.plan.goal}</p><small>计划 v{plan.revision} · {label(plan.status)}</small><Raw title="执行范围与依赖" value={{ scope: plan.plan.scope, dependsOn: plan.plan.dependsOn, environment: plan.plan.environment, limitations: plan.plan.limitations }} /><h4>验收要求</h4>{plan.plan.acceptance.map(point => <div className="supervision-point" key={point.id}><strong>{point.id} · {point.critical ? "关键 · " : ""}{label(point.kind)}</strong><p>{point.requirement}</p><small>{point.verification}</small></div>)}</> : <p>Agent 尚未生成任务计划。</p>}
        {active && detail.questions.filter(q => !q.answered && !q.expired).map(q => <form className="supervision-question" key={q.id} onSubmit={e => { e.preventDefault(); answerQuestion(q.id); }}><strong>Agent 需要确认</strong><p>{q.question}</p><textarea aria-label="回答 Agent" required value={answers[q.id] ?? ""} onChange={e => setAnswers(values => ({ ...values, [q.id]: e.target.value }))} /><button disabled={!!busy}>提交回答</button></form>)}
        {failedJob?.error && <p className="supervision-evidence-note"><strong>{label(failedJob.kind)}结果未通过</strong> {failedJob.error}</p>}
        <h4>验证证据</h4>
        {loadingTaskEvidence && !detailError && <p role="status">正在读取此任务的验证证据…</p>}
        {!loadingTaskEvidence && detail.evidence.filter(item => item.taskId === focused?.taskId).map(item => {
          const check = item.kind === "command" || item.kind === "browser" ? object(item.details) : undefined;
          const interrupted = check?.interrupted === true;
          const outcome = interrupted ? "已中断" : check?.notExecuted === true ? "未执行" : item.passed ? "通过" : "未通过";
          const current = !item.invalidated && item.revisionId === detail.projectContext?.revisionId
            && item.planRevision === focused?.planRevision && item.requirementsRevision === focused?.requirementsRevision;
          const assets = item.kind === "browser" ? detail.artifacts?.filter(asset => asset.executionId === item.executionId) ?? [] : [];
          const available = assets.filter(asset => asset.state === "present" && ["screenshot.png", "report.json"].includes(asset.asset));
          return <div className="supervision-evidence" key={item.id}>
            <strong>{label(item.kind)} · {outcome}</strong>
            <small>{interrupted ? "历史记录" : current ? "当前版本" : "历史 / 已过期"} · {time(item.createdAt)}</small>
            <EvidenceSummary item={item} />
            <Raw title="实际执行与判定依据" value={item.details} />
            {available.length > 0 && <div className="supervision-actions">
              {available.map(asset => <button key={asset.asset} onClick={() => void act("artifact", () => openArtifact(item.executionId, asset.asset))}>{asset.asset === "screenshot.png" ? "截图" : "报告"}</button>)}
            </div>}
            {assets.some(asset => asset.state === "cleaned") && <p>原始产物已清理，结构化报告与哈希保留。</p>}
          </div>;
        })}
        {active && plan?.plan.acceptance.some(point => point.kind === "manual") && <form onSubmit={e => { e.preventDefault(); void act("manual", async stillCurrent => { await post("manual-evidence", { stateVersion: ss.stateVersion, taskId: focused?.taskId, pointId: manualPoint, note: manualNote, passed: manualPassed }); if (stillCurrent()) setManualNote(""); }); }}><h4>记录人工验收</h4><select aria-label="人工验收点" required value={manualPoint} onChange={e => setManualPoint(e.target.value)}><option value="">选择验收点</option>{plan.plan.acceptance.filter(point => point.kind === "manual").map(point => <option key={point.id} value={point.id}>{point.id} · {point.requirement}</option>)}</select><textarea aria-label="实际操作与结果" placeholder="记录实际操作和结果" required value={manualNote} onChange={e => setManualNote(e.target.value)} /><label><input type="checkbox" checked={manualPassed} onChange={e => setManualPassed(e.target.checked)} />人工验收通过</label><button disabled={!!busy}>保存记录</button></form>}
        {!loadingTaskEvidence && detail.evidenceTruncated && <p>仅显示最近100条证据；完整执行结果可在过程历史中回读。</p>}
        <h4>工作区代码变更</h4><button disabled={!!busy || !detail.projectContext} onClick={() => void act("changes", loadChanges)}>比较启动基线与当前快照</button>
        {changes && <div>{changes.changes.length === 0 && <p>暂无代码差异。</p>}{changes.changes.map(change => <div key={change.path}><button disabled={!!busy || !change.readable || Math.max(change.beforeSize, change.afterSize) > 320 * 1024} onClick={() => void act("diff", () => loadDiff(change))}>{change.path}</button><small>{change.beforeSha256.slice(0, 8)} → {change.afterSha256.slice(0, 8)}</small></div>)}</div>}
        {diff && <details open><summary>{diff.path} <small className="supervision-diff-stat">{diff.note ? `${diff.note} · ` : ""}+{diff.added} −{diff.removed}</small></summary><div className="supervision-diff">{diff.rows.map((row, index) => row.kind === "skip" ? <div key={index} className="diff-skip">… {row.text}</div> : <div key={index} className={`diff-row ${row.kind}`}><span className="diff-no" aria-hidden="true">{row.oldNo ?? ""}</span><span className="diff-no" aria-hidden="true">{row.newNo ?? ""}</span><code>{row.text || " "}</code></div>)}</div></details>}
        {detail.projectContext && <ExcludedPaths context={detail.projectContext} />}{detail.projectContext && <Raw title="代码快照与项目规则" value={detail.projectContext} />}
      </aside></div>

    </>}
    {workspaceOpen && projectId && <WorkspaceOperationsDialog key={projectId} projectId={projectId} close={() => setWorkspaceOpen(false)} start={() => { setWorkspaceOpen(false); if (ss) void act("start", () => post("start", { stateVersion: ss.stateVersion })); }} />}
    {artifact && <dialog open className="supervision-artifact" aria-label={artifact.title}><button onClick={() => setArtifact(null)}>关闭</button><a href={artifact.url} download={artifact.title}>下载 {artifact.title}</a>{artifact.image ? <img src={artifact.url} alt="浏览器验收截图" /> : <iframe src={artifact.url} title="浏览器执行报告" sandbox="" />}</dialog>}
  </section>;
}
