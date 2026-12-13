import { useEffect, useRef, useState, type ReactNode } from "react";
import { Link, useParams, useSearchParams } from "react-router-dom";
import ReactMarkdown from "react-markdown";
import remarkGfm from "remark-gfm";
import { api } from "../lib/api";
import { ExternalLink } from "../components/ExternalLink";
import { AgentLogo } from "../components/AgentLogo";
import { agentLogoKey, formatToolVersion } from "../lib/cli-tools-view";
import { markdownCodeComponents } from "../components/MarkdownCodeBlock";
import { apiURL, sessionHeaders } from "../lib/runtime";
import type { Task } from "../features/tasks/task-model";
import { type RoleConfigs, type Budget, type Session, type Detail, type Capabilities, type ProcessEntry, type ProcessPage, label, terminal, mergeProcess } from "../features/supervision/model";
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
function Raw({ title, value }: { title: string; value: unknown }) { return <details><summary>{title}</summary><pre>{pretty(value)}</pre></details>; }
type PresetKey = "fast" | "std" | "deep" | "custom";
const presetNames: Record<PresetKey, string> = { fast: "快速", std: "标准", deep: "深度", custom: "自定义" };
const phaseSteps = (phase: string) => ["implementing", "implemented"].includes(phase) ? 1 : ["verifying", "verified", "needs_repair"].includes(phase) ? 2 : ["reviewing", "reviewed"].includes(phase) ? 3 : phase === "accepted" ? 4 : 0;
const phaseClass = (phase: string) => ["implementing", "implemented"].includes(phase) ? "imp" : ["verifying", "verified", "needs_repair"].includes(phase) ? "ver" : ["reviewing", "reviewed"].includes(phase) ? "rev" : phase === "accepted" ? "acc" : "pen";
const phaseTitles: Record<string, string> = { scheduler: "调度 Agent 正在规划下一步", implementation: "实施 Agent 执行中", verification: "测试执行中", review: "独立审查执行中", waiting: "等待复查", idle: "暂无进行中的步骤" };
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
  const title = progress.phase === "idle" && reason ? label(reason) : phaseTitles[progress.phase] ?? label(progress.phase);
  // 每秒都在变，不能给 role=status：那会让读屏软件每秒播报一次。
  return <p className="supervision-live" aria-live="off">
    {Number.isFinite(started) && <span>{startText(started, now)} 启动</span>}
    <span>{title}{Number.isFinite(phaseAt) && executing && <>（已 {elapsedText(now - phaseAt)}）</>}</span>
    {executing && task && <span className="supervision-live-task" title={task}>任务：{task}</span>}
    {Number.isFinite(progressAt) && <span>{waiting ? "上次复查" : "上次进展"} {elapsedText(now - progressAt)}前</span>}
    {silent >= 300000 && <span className="supervision-live-hint">Agent 回合执行期间这里不会刷新，单轮上限 {Math.round(maxTurnMillis / 60000)} 分钟；长时间没有输出可先暂停核查。</span>}
  </p>;
}
function ProtectionSummary({ state }: { state: string }) {
  if (state === "not_acquired") return null;
  return <p role="status" className="supervision-protection">{state === "released"
    ? "工作区已交还，可以继续其他操作。"
    : state === "unknown"
      ? "工作区保护状态待核对，暂不能清理产物。"
      : "正在核对执行资源并交还工作区；交还完成前，目录仍受托管保护，暂不能清理产物。"}</p>;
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
    <p>运行时数据目录（如 storage、uploads）不进入托管基线：其中的改动不算代码变更，计划也不能修改这些路径。直接位于忽略目录下的项目规则文件（AGENTS.md、CLAUDE.md）仍会纳入规则集，更深层的规则不会被读取。依赖目录（node_modules、.venv、venv、vendor）、依赖锁定文件与环境配置文件（如 go.sum、.env）不能忽略。单个目录自身超过 64 MiB 或 1 万项时会自动排除并记为缺口，无需在这里声明；这里只用于多个中等目录合计超预算的情况。修改后，进行中的会话需要核对并接受目录漂移；只是新增忽略目录（基线只收窄、没有源码变化）时会自动接受，取消忽略必须手动接受。</p>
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
      {overBudget.map(path => <li key={`over:${path}`}><code>{path}</code><span>自身超过基线预算（64 MiB / 1 万项）被自动排除；本次会话内保持排除，即使之后缩小到预算以内。如需重新纳入，请新建托管会话。</span></li>)}
      {ignored.map(path => <li key={`ignored:${path}`}><code>{path}</code><span>项目声明忽略</span></li>)}
    </ul>
  </details>;
}
// 与会话页、编排页共用同一套 Markdown 渲染：代码块带复制按钮、外链走 ExternalLink、
// 跳过内嵌 HTML。托管过程里的实施/测试输出经常是带代码块的段落，裸 ReactMarkdown
// 会和对话页看起来完全不是一回事。
const supervisionMarkdownComponents = {
  ...markdownCodeComponents,
  a: ({ href, children }: { href?: string; children?: ReactNode }) => <ExternalLink href={href} target="_blank" rel="noreferrer">{children}</ExternalLink>,
};
function MarkdownBody({ content }: { content: string }) {
  return <div className="markdown"><ReactMarkdown remarkPlugins={[remarkGfm]} skipHtml components={supervisionMarkdownComponents}>{content}</ReactMarkdown></div>;
}
// 角色头像只取一个字：对话页用 Agent 名首字母，这里用角色首字，颜色沿用角色的强调色。
const roleBadges: Record<string, string> = { scheduler: "调", implementation: "实", test: "测", review: "审" };
// 能按正常排版阅读的条目：消息正文、运行配置、测试输出。其余是 CLI 的原始执行事件
// （assistant/user/system/usage.updated/result…），默认折叠，避免把过程流淹没。
const renderableEntry = (entry: ProcessEntry) => Boolean(entry.content) || entry.type === "supervision.runtime" || entry.type === "verification.output";
function AgentContent({ entry }: { entry: ProcessEntry }) {
  if (entry.type === "supervision.runtime") {
    const payload = object(entry.payload); const cli = object(payload?.cli); const authentication = object(payload?.authentication);
    if (typeof cli?.agentId === "string" && typeof cli.version === "string" && typeof payload?.targetId === "string") return <><div className="markdown"><p>执行配置：{cli.agentId} · {cli.version} · {payload.targetId}</p>{(authentication?.source === "profile" || authentication?.source === "cli_managed") && <p>认证来源：{authentication.source === "profile" ? "项目认证档案" : "CLI 现有配置"}</p>}</div><Raw title="CLI 路径、协议与输入指纹" value={payload} /></>;
  }
  if (!entry.content) {
    const payload = entry.payload as { text?: string; stream?: string } | undefined;
    // 测试执行器输出的是命令原始输出，按代码块渲染（与会话页的工具输出同一种观感）。
    return entry.type === "verification.output" && payload?.text ? <><small className="supervision-entry-task">{payload.stream}</small><div className="markdown"><pre>{payload.text}</pre></div></> : <Raw title={entry.type ?? "执行事件"} value={entry.payload} />;
  }
  let parsed: Record<string, unknown> | undefined;
  try { parsed = object(JSON.parse(entry.content)); } catch { /* 普通对话按 Markdown 展示 */ }
  // Invalid model output is deliberately retained by the backend for diagnosis.
  // Rendering it must not assume it has already passed the role schema checks.
  const instruction = object(object(parsed?.job)?.spec)?.instruction;
  const summary = typeof parsed?.reason === "string" ? parsed.reason : typeof parsed?.summary === "string" ? parsed.summary : undefined;
  const actionInstruction = object(parsed?.action)?.instruction;
  const editPaths = Array.isArray(parsed?.edits) && parsed.edits.every(edit => typeof object(edit)?.path === "string")
    ? parsed.edits.map(edit => object(edit)!.path as string) : undefined;
  if (entry.role === "user") return <>{typeof instruction === "string" && instruction && <div className="markdown"><p>{instruction}</p></div>}<Raw title="完整上下文 / 下发内容" value={entry.content} /></>;
  if (summary) return <><div className="markdown"><p>{summary}</p>{typeof actionInstruction === "string" && actionInstruction && <blockquote>{actionInstruction}</blockquote>}{editPaths && <p>文件变更：{editPaths.join("、") || "无"}</p>}{(parsed?.verdict === "pass" || parsed?.verdict === "fail") && <p><strong>审查：{parsed.verdict === "pass" ? "通过" : "未通过"}</strong></p>}</div><Raw title="完整结构化输出" value={parsed} /></>;
  return <MarkdownBody content={entry.content} />;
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
  const [capabilities, setCapabilities] = useState<Capabilities | null>(null); const [selected, setSelected] = useState<string[]>(() => params.getAll("task"));
  const [roles, setRoles] = useState<RoleConfigs>({}); const [rolesOpen, setRolesOpen] = useState(false);
  const [workspaceOpen, setWorkspaceOpen] = useState(false);
  const [agent, setAgent] = useState("claude-code"); const [budget, setBudget] = useState<Budget | null>(null);
  const [preset, setPreset] = useState<PresetKey>("std");
  const [detail, setDetail] = useState<Detail | null>(null); const [entries, setEntries] = useState<ProcessEntry[]>([]);
  const [tab, setTab] = useState("all"); const [focusTask, setFocusTask] = useState("");
  const [showRawEvents, setShowRawEvents] = useState(false);
  const [instruction, setInstruction] = useState(""); const [instructionTask, setInstructionTask] = useState(""); const [immediate, setImmediate] = useState(false);
  const [answers, setAnswers] = useState<Record<string, string>>({}); const [manualNote, setManualNote] = useState(""); const [manualPoint, setManualPoint] = useState(""); const [manualPassed, setManualPassed] = useState(true);
  const [error, setError] = useState(""); const [loading, setLoading] = useState(true); const [busy, setBusy] = useState(""); const [acceptDrift, setAcceptDrift] = useState(false); const [budgetOpen, setBudgetOpen] = useState(false);
  const [artifact, setArtifact] = useState<{ url: string; title: string; image: boolean } | null>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);
  // 删除在途是独立于 busy 的状态：切换会话会把 busy 清掉，但删除请求还没回来。
  const [deleting, setDeleting] = useState(false);
  const generation = useRef(0); const [refresh, setRefresh] = useState(0);
  const defaultAgentProject = useRef<string | undefined>(undefined);
  const savedIgnores = useRef<{ paths: string[]; at: number; projectId: string } | null>(null);
  const projectRef = useRef(projectId); projectRef.current = projectId;
  const focusRef = useRef("");
  const [changes, setChanges] = useState<Changes | null>(null);
  const [diff, setDiff] = useState<{ path: string; note: string; rows: DiffRow[]; added: number; removed: number } | null>(null);
  useEffect(() => { focusRef.current = focusTask; }, [focusTask]);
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
  useEffect(() => { let alive = true; setSessions([]);
    void api<Session[]>(`/api/projects/${projectId}/supervision`).then(list => {
      if (alive) setSessions(list);
    }).catch(cause => { if (alive) setError(message(cause)); });
    return () => { alive = false; };
  }, [projectId, refresh]);
  useEffect(() => {
    const current = ++generation.current; let timer: number; let disposed = false; let afterMessage = 0; let afterEvent = 0; let firstPage = true;
    setDetail(null); setEntries([]); setError(""); setFocusTask(""); focusRef.current = ""; setChanges(null); setDiff(null); setAcceptDrift(false); setBudgetOpen(false); setRolesOpen(false); setWorkspaceOpen(false); setRoles({}); setAnswers({}); setArtifact(null); setConfirmDelete(false); setBusy(""); setInstruction(""); setInstructionTask(""); setImmediate(false); setManualNote(""); setManualPoint(""); setManualPassed(true);
    if (!sessionID) return;
    const poll = async () => {
      let settled = false;
      try {
        const requestedTask = focusRef.current;
        const value = await api<Detail>(`/api/supervision/${sessionID}?taskId=${encodeURIComponent(requestedTask)}`);
        if (disposed || current !== generation.current) return;
        if (value.session.projectId !== projectId) throw Error("该托管会话不属于当前项目");
        settled = terminal(value.session.state);
        if (requestedTask === focusRef.current) setDetail(previous => previous && previous.session.stateVersion > value.session.stateVersion ? previous : value);
        setSessions(list => { const known = list.find(item => item.id === value.session.id); return known && known.stateVersion > value.session.stateVersion ? list : [value.session, ...list.filter(item => item.id !== value.session.id)]; });
        let more = true; let pages = 0;
        while (more && pages++ < 8) {
          // 首屏从最新一条往回取（tail=1）。正序游标只能拿到最早的消息，长会话要等
          // 好几轮轮询才追到正在发生的事。
          const page = await api<ProcessPage>(`/api/supervision/${sessionID}/process?afterMessage=${afterMessage}&afterEvent=${afterEvent}${firstPage ? "&tail=1" : ""}`);
          if (disposed || current !== generation.current) return;
          firstPage = false;
          setEntries(previous => mergeProcess(previous, [...page.messages, ...page.events])); afterMessage = page.afterMessage; afterEvent = page.afterEvent; more = page.hasMore;
        }
      } catch (cause) { if (!disposed) setError(message(cause)); }
      // 终态会话的数据基本不再变化，降频到 10 秒，避免页面开着就每 2 秒空转。
      if (!disposed) timer = window.setTimeout(() => void poll(), settled ? 10000 : 2000);
    };
    void poll(); return () => { disposed = true; window.clearTimeout(timer); };
  }, [sessionID, projectId]);
  useEffect(() => () => { if (artifact) URL.revokeObjectURL(artifact.url); }, [artifact]);
  async function act(name: string, work: (stillCurrent: () => boolean) => Promise<unknown>) {
    const current = generation.current; setBusy(name); setError("");
    try { await work(() => current === generation.current); if (current === generation.current && sessionID) { const requestedTask = focusRef.current; const value = await api<Detail>(`/api/supervision/${sessionID}?taskId=${encodeURIComponent(requestedTask)}`); if (current === generation.current && requestedTask === focusRef.current) setDetail(previous => previous && previous.session.stateVersion > value.session.stateVersion ? previous : value); } }
    catch (cause) { if (current === generation.current) setError(message(cause)); }
    finally { if (current === generation.current) setBusy(""); }
  }
  const post = (path: string, body: unknown) => supervisionWrite(`/api/supervision/${sessionID}/${path}`, "POST", body);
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
  const sessionOptions = ss && ss.projectId === projectId
    ? [ss, ...sessions.filter(item => item.id !== ss.id)] : sessions;
  const focused = detail?.tasks.find(task => task.taskId === focusTask) ?? detail?.tasks[0]; const plan = detail?.plans.find(item => item.taskId === focused?.taskId);
  // 过程流里混着 CLI 的原始执行事件（assistant/user/system/usage.updated/result…），
  // 单条可达十几 KB。默认只显示能正常阅读的条目：消息正文、运行配置、测试输出；
  // 原始事件收进开关，需要排查时再展开（完整内容在“打开角色原始会话”里也有）。
  const inScope = (entry: ProcessEntry) => (tab === "all" || entry.agentRole === tab) && (!focusTask || entry.taskId === focusTask || !entry.taskId);
  const rawEntries = entries.filter(entry => inScope(entry) && !renderableEntry(entry));
  const visibleEntries = entries.filter(entry => inScope(entry) && (showRawEvents || renderableEntry(entry)));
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
    const node = transcriptRef.current;
    if (node) node.scrollTop = node.scrollHeight;
    transcriptStick.current = true;
    setAtLatest(true);
  };
  // 换会话 / 换标签 / 换任务都重新贴底：否则上一处往上翻过的状态会被带进新内容。
  useEffect(() => { transcriptStick.current = true; setAtLatest(true); }, [sessionID, tab, focusTask]);
  useEffect(() => {
    const node = transcriptRef.current;
    if (node && transcriptStick.current) node.scrollTop = node.scrollHeight;
  }, [visibleEntries.length, sessionID, tab, focusTask]);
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
    <header className="supervision-heading"><div className="supervision-actions"><select aria-label="托管会话" value={sessionID} onChange={e => chooseSession(e.target.value)}><option value="">新建托管</option>{sessionOptions.map(item => <option key={item.id} value={item.id}>{time(item.createdAt)} · {label(item.state)}</option>)}</select><button onClick={() => { if (sessionID) chooseSession(""); else setRefresh(v => v + 1); }}>新建 / 刷新</button></div></header>
    {error && <div className="supervision-error" role="alert">{error}<button onClick={() => setError("")}>关闭</button></div>}{loading && <p role="status">正在读取任务与托管能力…</p>}
    {!sessionID && !loading && <form className="supervision-create" onSubmit={e => { e.preventDefault(); if (!budget || !selectedTaskIDs.length || selectedTaskIDs.length > (capabilities?.maxTasks ?? 500)) return; const current = generation.current; void act("create", async () => { const created = await supervisionWrite<Session>(`/api/projects/${projectId}/supervision`, "POST", { taskIds: selectedTaskIDs, schedulerAgentId: agent, roles, budget }); if (current !== generation.current) return; setSessions(list => [created, ...list]); chooseSession(created.id); }); }}>
      {capabilities?.target && <div className="supervision-env-line"><span><strong>执行环境</strong>{capabilities.target.environment} · {capabilities.target.runnerId}{capabilities.target.reason && ` · ${capabilities.target.reason}`}</span></div>}
      <div className="supervision-step"><h3>选择任务{selectedTaskIDs.length > 0 && <small className="supervision-step-count">已选 {selectedTaskIDs.length} 项</small>}</h3>{skippedSelections > 0 && <p role="status">已排除 {skippedSelections} 项当前不可托管或已不存在的预选任务。</p>}<div className="supervision-task-picker">{eligibleTasks.map(task => <label key={task.id}><input type="checkbox" checked={selected.includes(task.id)} onChange={e => setSelected(ids => e.target.checked ? [...ids, task.id] : ids.filter(id => id !== task.id))} /><span>{task.title}</span><small>{task.status}</small></label>)}{tasks.length === 0 && <p>当前项目还没有任务。<Link to="../tasks/board">前往任务看板</Link></p>}</div></div>
      <div className="supervision-step"><h3>执行 Agent</h3><div className="supervision-agent-grid" role="radiogroup" aria-label="项目环境 Agent">{capabilities?.agents.map(item => {
        const selected = agent === item.agentId; const unavailable = !item.available;
        const status = unavailable ? (item.state ? label(item.state) : "不可用") : item.state && item.state !== "ready" ? label(item.state) : "已就绪";
        // 副标题：不可用工具说明原因；原因与状态行重复时（如「受控适配待实现」/
        // 「适配待实现」）不再复述一遍。可用工具显示版本，没有版本就说环境来源。
        const hint = unavailable
          ? item.reason && !(item.state && item.reason.includes(label(item.state))) ? item.reason : ""
          : formatToolVersion(item.version) || "项目目标环境";
        return <button type="button" key={item.agentId} role="radio" aria-checked={selected} className={`supervision-agent-card${selected ? " selected" : ""}`} disabled={unavailable} title={item.reason ?? (unavailable ? `${item.name ?? item.agentId} 不可用` : item.name ?? item.agentId)} onClick={() => setAgent(item.agentId)}>
          <span className={`supervision-agent-mark ${item.agentId}`}><AgentMark agentId={item.agentId} /></span>
          <span className="supervision-agent-copy"><b>{item.name ?? item.agentId}</b>{hint && <small>{hint}</small>}</span>
          <span className={`supervision-agent-state ${unavailable ? "unavailable" : ""}`}>{status}</span>
          {selected && <i className="supervision-agent-check" aria-hidden="true">✓</i>}
          {item.agentId === capabilities.defaultAgentId && <em className="supervision-agent-default">默认</em>}
        </button>;
      })}</div></div>
      <div className="supervision-step"><h3>资源预算<small className="supervision-step-count">默认标准档</small></h3><div className="supervision-preset-row">{budgetPresets.map(item => <button type="button" key={item.key} className={`supervision-preset-chip${preset === item.key ? " on" : ""}`} aria-pressed={preset === item.key} disabled={!!busy} onClick={() => applyPreset(item.key)}><strong>{item.name}</strong><small>{item.hint}</small></button>)}</div><details className="supervision-advanced"><summary>高级：角色级配置、自定义预算与基线忽略目录<span className="supervision-advanced-sum">{advancedSummary}</span></summary><div className="supervision-advanced-body"><RoleFields value={roles} change={setRoles} capabilities={capabilities} fallback={agent} />{budget && <BudgetFields value={budget} change={value => { setBudget(value); setPreset("custom"); }} />}{projectId && capabilities && <BaselineIgnores key={`ignores:${projectId}`} projectId={projectId} paths={capabilities.ignoredPaths ?? []} dropped={capabilities.ignoredPathsDropped ?? []} loadError={capabilities.ignoredPathsError} reload={() => void reloadIgnores()} changed={(paths, savedProject) => { if (savedProject !== projectRef.current) return; savedIgnores.current = { paths, at: Date.now(), projectId: savedProject }; setCapabilities(current => current ? { ...current, ignoredPaths: paths, ignoredPathsDropped: [], ignoredPathsError: undefined } : current); }} />}</div></details></div>
      <div className="supervision-create-foot"><button className="primary" disabled={!!busy || !selectedTaskIDs.length || selectedTaskIDs.length > (capabilities?.maxTasks ?? 500) || !capabilities?.agents.find(item => item.agentId === agent)?.available}>创建托管草稿（{selectedTaskIDs.length} 项 · {presetLabel}）</button></div>
    </form>}
    {sessionID && !detail && <p role="status">正在回读托管状态与历史过程…</p>}
    {ss && detail && <>
      <div className="supervision-status"><div className="supervision-status-main"><span className="supervision-ring" aria-hidden="true"><svg viewBox="0 0 46 46" width="46" height="46"><circle className="bg" cx="23" cy="23" r="19" /><circle className="fg" cx="23" cy="23" r="19" style={{ strokeDasharray: `${ringPct * 1.194} 120` }} /></svg><b>{ringPct}%</b></span><div className="supervision-meters"><div className="supervision-state-line"><strong>{label(ss.state)}</strong>{ss.reason && <code title={ss.reason}>{label(ss.reason)}</code>}{ss.recoveryState !== "ready" && <span>恢复核对：{label(ss.recoveryState)}</span>}</div>{active && detail.progress && <LiveProgress progress={detail.progress} serverTime={detail.serverTime} reason={ss.state === "running" || ss.state === "finalizing" ? ss.reason : undefined} task={detail.tasks.find(item => item.taskId === detail.progress?.taskId)?.taskSnapshot.title} maxTurnMillis={ss.budget.maxTurnMillis} />}<div className="supervision-meter"><span>调用 {ss.usedTurns} / {ss.budget.maxAgentTurns}（执行预占 {ss.reservedTurns}；最终验收保留 {ss.budget.finalReservePercent}%）</span><div className="bar"><i style={{ width: `${turnPct}%` }} /></div></div><div className="supervision-meter"><span title="预算口径：只在服务端写入会话状态时累计，Agent 回合进行中不会实时变化；实时进度见状态行">活动 {Math.ceil(ss.activeMillis / 60000)} / {Math.ceil(ss.budget.maxActiveMillis / 60000)} 分钟</span><div className="bar"><i className="blue" style={{ width: `${timePct}%` }} /></div></div>{detail.storage && <div className="supervision-meter" title="统计源码、对话、计划、证据和产物的逻辑字节；共享数据库页、索引和 WAL 不计入会话预算"><span>存储 {(detail.storage.bytes / 1048576).toFixed(1)} / {Math.round(detail.storage.limitBytes / 1048576)} MiB{detail.storage.reservedBytes ? `（产物预占 ${(detail.storage.reservedBytes / 1048576).toFixed(1)} MiB）` : ""}{detail.storage.diskFreeBytes !== undefined ? ` · 磁盘可用 ${(detail.storage.diskFreeBytes / 1073741824).toFixed(1)} GiB` : ""}</span><div className="bar"><i className="amber" style={{ width: `${storagePct}%` }} /></div></div>}</div></div><div className="supervision-actions">
        {ss.state === "draft" && <button className="primary" disabled={!!busy} onClick={() => void startSupervision()}>{busy === "start" ? "正在核对执行环境…" : "启动托管"}</button>}
        {ss.state === "draft" && <button disabled={!!busy || deleting} onClick={() => confirmDelete ? void removeSession() : setConfirmDelete(true)}>{confirmDelete ? "确认删除草稿（不可恢复）" : "删除草稿"}</button>}
        {ss.state === "draft" && confirmDelete && <button disabled={!!busy} onClick={() => setConfirmDelete(false)}>取消删除</button>}
        {active && ["running", "finalizing"].includes(ss.state) && <button disabled={!!busy} onClick={() => void act("pause", () => post("control", { stateVersion: ss.stateVersion, action: "pause" }))}>暂停</button>}
        {active && ["paused", "needs_input"].includes(ss.state) && <button disabled={!!busy} onClick={() => void act("resume", () => post("control", { stateVersion: ss.stateVersion, action: "resume", acceptDrift }))}>核对并继续</button>}
        {active && <button disabled={!!busy || ss.control === "stop"} onClick={() => void act("stop", () => post("control", { stateVersion: ss.stateVersion, action: "stop" }))}>停止并交还任务</button>}
        {["draft", "paused", "needs_input"].includes(ss.state) && <button disabled={!!busy || ss.recoveryState !== "ready"} onClick={() => { setRoles(ss.roles ?? {}); setRolesOpen(v => !v); }}>角色配置</button>}
        {!terminal(ss.state) && <button onClick={() => { setBudget(ss.budget); setBudgetOpen(v => !v); }}>调整预算</button>}
      </div></div>
      {detail.schedulerError && <p className="supervision-error supervision-scheduler-error" role="alert">{detail.schedulerError}</p>}
      {active && ["paused", "needs_input"].includes(ss.state) && <label className="supervision-drift"><input type="checkbox" checked={acceptDrift} onChange={e => setAcceptDrift(e.target.checked)} />接受当前目录 / 规则变更并重新验收（保留启动基线与历史）</label>}
      {detail.wait && <p role="status" className="supervision-wait">正在等待：{detail.wait.condition} · 下次复查：{time(detail.wait.nextCheckAt)}（每30秒核对目录与依赖，复查到点后重新判断；连续三轮无新事实将交还处理）</p>}
      {budgetOpen && budget && <form className="supervision-budget-edit" onSubmit={e => { e.preventDefault(); void act("budget", async stillCurrent => { await supervisionWrite(`/api/supervision/${sessionID}/budget`, "PUT", { stateVersion: ss.stateVersion, budget }); if (stillCurrent()) setBudgetOpen(false); }); }}><BudgetFields value={budget} change={value => { setBudget(value); setPreset("custom"); }} /><button disabled={!!busy}>保存预算</button></form>}
      {rolesOpen && <form className="supervision-budget-edit" onSubmit={e => { e.preventDefault(); void act("roles", async stillCurrent => { await supervisionWrite(`/api/supervision/${sessionID}/roles`, "PUT", { stateVersion: ss.stateVersion, roles }); if (stillCurrent()) setRolesOpen(false); }); }}><RoleFields value={roles} change={setRoles} capabilities={capabilities} fallback={ss.schedulerAgentId ?? "claude-code"} /><button disabled={!!busy}>保存角色配置</button></form>}
      <Raw title="问题与回答历史（过期回答不触发执行）" value={detail.questions} />
      <Raw title="当前角色配置" value={{ defaultAgentId: ss.schedulerAgentId, roles: ss.roles ?? {} }} />
      <div className="supervision-grid"><aside className="supervision-tasks"><h3>选中任务 <small>{detail.tasks.length}</small></h3><button className={!focusTask ? "selected" : ""} onClick={() => setFocusTask("")}>查看全部过程</button>{detail.tasks.map(task => <button className={focusTask === task.taskId ? "selected" : ""} key={task.taskId} onClick={() => { setFocusTask(task.taskId); setManualPoint(""); }}><strong>{task.taskSnapshot.title ?? task.taskId}</strong><span className="supervision-task-meta"><em className={`ph ph-${phaseClass(task.phase)}`}>{label(task.phase)}</em><small>证据{label(task.evidenceFreshness)}</small></span><span className="supervision-mini-steps" aria-hidden="true">{[1, 2, 3, 4].map(step => <i key={step} className={step <= phaseSteps(task.phase) ? `d${step}` : ""} />)}</span><small>要求 v{task.requirementsRevision} / 计划 v{task.planRevision} · 修复 {task.fixRounds}</small></button>)}</aside>
      <main className="supervision-process"><div className="supervision-process-tabs" role="tablist" aria-label="Agent 过程">{[["all", "全部过程"], ["scheduler", "调度对话"], ["implementation", "实施"], ["test", "测试"], ["review", "审查"], ["events", "调度事件"]].map(([key, title]) => <button role="tab" aria-selected={tab === key} key={key} onClick={() => setTab(key)}>{title}</button>)}</div>
        {tab !== "events" && rawEntries.length > 0 && <label className="supervision-raw-toggle"><input type="checkbox" checked={showRawEvents} onChange={event => setShowRawEvents(event.target.checked)} />显示原始执行事件（{rawEntries.length}）</label>}
        <div className="supervision-transcript" role="log" aria-live="off" ref={transcriptRef} onScroll={trackTranscriptStick}>{tab !== "events" ? <>{visibleEntries.length === 0 && <p className="supervision-empty">{ss.state === "draft" ? "启动后，这里会持续保存各角色的下发内容、对话和实际执行结果。" : rawEntries.length > 0 && !showRawEvents ? "本次记录只有原始执行事件，勾选上方开关即可查看。" : "暂无该角色的过程记录，任务状态仍会自动刷新。"}</p>}{visibleEntries.map(entry => <article key={entry.id} className={`message supervision-message role-${entry.agentRole ?? "system"}${entry.role === "user" ? " input" : ""}`}><header><span className="message-avatar" aria-hidden="true">{roleBadges[entry.agentRole] ?? "·"}</span><b>{label(entry.agentRole)}</b>{entry.role === "user" && <span className="supervision-input-tag">下发</span>}<time>{time(entry.createdAt)}</time></header>{entry.taskId && <small className="supervision-entry-task">{detail.tasks.find(task => task.taskId === entry.taskId)?.taskSnapshot.title ?? entry.taskId}</small>}<AgentContent entry={entry} />{entry.conversationId && <Link className="supervision-origin-link" to={`../conversations/${entry.conversationId}`}>打开角色原始会话 →</Link>}</article>)}</> : <>{[...detail.events].reverse().map(event => <article key={event.seq}><header>#{event.seq} {event.type} <time>{time(event.createdAt)}</time></header><Raw title="事件内容" value={event.payload} /></article>)}{detail.eventsTruncated && <p>仅显示最近 150 条领域事件；角色对话与执行过程从历史分页完整回读。</p>}</>}</div>
        {!atLatest && <button type="button" className="supervision-jump-latest" onClick={jumpToLatest}>↓ 回到最新</button>}
        {active && <form className="supervision-instruction" onSubmit={e => { e.preventDefault(); void act("instruction", async stillCurrent => { await post("instructions", { stateVersion: ss.stateVersion, taskId: instructionTask, content: instruction, immediate }); if (stillCurrent()) setInstruction(""); }); }}><label>补充要求<textarea required maxLength={16000} value={instruction} onChange={e => setInstruction(e.target.value)} placeholder="补充目标、限制或发现的问题…" /></label><div className="supervision-actions"><select aria-label="补充要求范围" value={instructionTask} onChange={e => setInstructionTask(e.target.value)}><option value="">全局要求</option>{detail.tasks.map(task => <option key={task.taskId} value={task.taskId}>{task.taskSnapshot.title}</option>)}</select><label><input type="checkbox" checked={immediate} onChange={e => setImmediate(e.target.checked)} />中断当前回合后处理</label><button disabled={!!busy || !instruction.trim()}>发送要求</button></div></form>}
      </main>
      <aside className="supervision-inspector"><h3>{focused?.taskSnapshot.title ?? "计划与验收"}</h3>{focused && <p>{focused.taskSnapshot.description}</p>}{plan ? <><p>{plan.plan.goal}</p><small>计划 v{plan.revision} · {label(plan.status)}</small><Raw title="执行范围与依赖" value={{ scope: plan.plan.scope, dependsOn: plan.plan.dependsOn, environment: plan.plan.environment, limitations: plan.plan.limitations }} /><h4>验收要求</h4>{plan.plan.acceptance.map(point => <div className="supervision-point" key={point.id}><strong>{point.id} · {point.critical ? "关键 · " : ""}{label(point.kind)}</strong><p>{point.requirement}</p><small>{point.verification}</small></div>)}</> : <p>Agent 尚未生成任务计划。</p>}
        {detail.questions.filter(q => !q.answered && !q.expired).map(q => <form className="supervision-question" key={q.id} onSubmit={e => { e.preventDefault(); void act("answer", () => post(`questions/${q.id}/answer`, { answer: answers[q.id] })); }}><strong>Agent 需要确认</strong><p>{q.question}</p><textarea aria-label="回答 Agent" required value={answers[q.id] ?? ""} onChange={e => setAnswers(values => ({ ...values, [q.id]: e.target.value }))} /><button disabled={!!busy}>提交回答</button></form>)}
        <h4>验证证据</h4>{detail.evidence.filter(item => item.taskId === focused?.taskId).map(item => <div className="supervision-evidence" key={item.id}><strong>{label(item.kind)} · {item.passed ? "通过" : "未通过"}</strong><small>{item.revisionId === detail.projectContext?.revisionId && item.planRevision === focused?.planRevision && item.requirementsRevision === focused?.requirementsRevision ? "当前版本" : "历史 / 已过期"} · {time(item.createdAt)}</small><Raw title="实际执行与判定依据" value={item.details} />{item.kind === "browser" && (detail.artifacts?.some(asset => asset.executionId === item.executionId && asset.state === "cleaned") ? <p>原始产物已清理，结构化报告与哈希保留。</p> : <div className="supervision-actions"><button onClick={() => void act("artifact", () => openArtifact(item.executionId, "screenshot.png"))}>截图</button><button onClick={() => void act("artifact", () => openArtifact(item.executionId, "report.json"))}>报告</button></div>)}</div>)}
        {active && plan?.plan.acceptance.some(point => point.kind === "manual") && <form onSubmit={e => { e.preventDefault(); void act("manual", async stillCurrent => { await post("manual-evidence", { stateVersion: ss.stateVersion, taskId: focused?.taskId, pointId: manualPoint, note: manualNote, passed: manualPassed }); if (stillCurrent()) setManualNote(""); }); }}><h4>记录人工验收</h4><select aria-label="人工验收点" required value={manualPoint} onChange={e => setManualPoint(e.target.value)}><option value="">选择验收点</option>{plan.plan.acceptance.filter(point => point.kind === "manual").map(point => <option key={point.id} value={point.id}>{point.id} · {point.requirement}</option>)}</select><textarea aria-label="实际操作与结果" placeholder="记录实际操作和结果" required value={manualNote} onChange={e => setManualNote(e.target.value)} /><label><input type="checkbox" checked={manualPassed} onChange={e => setManualPassed(e.target.checked)} />人工验收通过</label><button disabled={!!busy}>保存记录</button></form>}
        {detail.evidenceTruncated && <p>仅显示最近100条证据；完整执行结果可在过程历史中回读。</p>}
        <h4>工作区代码变更</h4><button disabled={!!busy || !detail.projectContext} onClick={() => void act("changes", loadChanges)}>比较启动基线与当前快照</button>
        {changes && <div>{changes.changes.length === 0 && <p>暂无代码差异。</p>}{changes.changes.map(change => <div key={change.path}><button disabled={!!busy || !change.readable || Math.max(change.beforeSize, change.afterSize) > 320 * 1024} onClick={() => void act("diff", () => loadDiff(change))}>{change.path}</button><small>{change.beforeSha256.slice(0, 8)} → {change.afterSha256.slice(0, 8)}</small></div>)}</div>}
        {diff && <details open><summary>{diff.path} <small className="supervision-diff-stat">{diff.note ? `${diff.note} · ` : ""}+{diff.added} −{diff.removed}</small></summary><div className="supervision-diff">{diff.rows.map((row, index) => row.kind === "skip" ? <div key={index} className="diff-skip">… {row.text}</div> : <div key={index} className={`diff-row ${row.kind}`}><span className="diff-no" aria-hidden="true">{row.oldNo ?? ""}</span><span className="diff-no" aria-hidden="true">{row.newNo ?? ""}</span><code>{row.text || " "}</code></div>)}</div></details>}
        {detail.projectContext && <ExcludedPaths context={detail.projectContext} />}{detail.projectContext && <Raw title="代码快照与项目规则" value={detail.projectContext} />}<Raw title="角色派发与结果历史" value={detail.jobs.filter(job => !focusTask || job.taskId === focusTask)} />
      </aside></div>
      {terminal(ss.state) && detail.protection && <ProtectionSummary state={detail.protection.state} />}
      {terminal(ss.state) && <section className="supervision-report"><h3>托管结果：{label(ss.state)}</h3><p>候选通过 {detail.tasks.filter(task => task.phase === "accepted").length} / {detail.tasks.length} 项。工作区成果及全部过程已保留。</p><button disabled={!!busy || protectionHeld || !detail.artifacts?.some(asset => asset.state === "present")} onClick={() => void act("clean", () => api(`/api/supervision/${sessionID}/artifacts`, { method: "DELETE" }))}>清理原始截图与报告文件（保留结构化结果）</button><button disabled={!!busy || protectionHeld || deleting} onClick={() => confirmDelete ? void removeSession() : setConfirmDelete(true)}>{confirmDelete ? "确认删除会话（不可恢复）" : "删除会话"}</button>{confirmDelete && <button disabled={!!busy} onClick={() => setConfirmDelete(false)}>取消删除</button>}{detail.tasks.filter(task => task.phase !== "accepted").map(task => <p key={task.taskId}>{task.taskSnapshot.title}：{label(task.phase)}</p>)}<Raw title="未完成原因与收口记录" value={detail.events.filter(event => ["task.disposition", "session.completed", "session.completed_with_issues", "session.failed", "session.stopped"].includes(event.type))} /></section>}
    </>}
    {workspaceOpen && projectId && <WorkspaceOperationsDialog key={projectId} projectId={projectId} close={() => setWorkspaceOpen(false)} start={() => { setWorkspaceOpen(false); if (ss) void act("start", () => post("start", { stateVersion: ss.stateVersion })); }} />}
    {artifact && <dialog open className="supervision-artifact" aria-label={artifact.title}><button onClick={() => setArtifact(null)}>关闭</button><a href={artifact.url} download={artifact.title}>下载 {artifact.title}</a>{artifact.image ? <img src={artifact.url} alt="浏览器验收截图" /> : <iframe src={artifact.url} title="浏览器执行报告" sandbox="" />}</dialog>}
  </section>;
}
