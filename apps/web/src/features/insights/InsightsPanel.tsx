import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { toast } from "sonner";
import { ConfirmDialog } from "../../components/ConfirmDialog";
import { AddAllTasksDialog } from "./AddAllTasksDialog";
import { AgentLogo } from "../../components/AgentLogo";
import { agentLogoKey } from "../../lib/cli-tools-view";
import { useDocumentVisible } from "../../lib/useDocumentVisible";
import type { AgentID, RunnerInfo } from "../../lib/types";
import { catalogAgentID, runnerAgentReady, type AgentCatalogEntry } from "../../lib/agent-registry";
import {
  filterFindingsByType,
  insightFindingCounts,
  insightLinkedTaskLabel,
  insightScanStage,
  insightScanStageLabels,
  insightSelectionSummary,
  insightSeverityLabels,
  insightThemeLabels,
  insightThemes,
  insightTypeLabels,
  insightTypeOrder,
  insightVerificationLabels,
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
  type InsightEvent,
  type InsightFilter,
  type InsightFinding,
  type InsightScan,
  type InsightsResponse,
  type InsightTheme,
  type InsightType,
  type InsightVerificationResult,
  type InsightVerificationRun,
} from "./insights-model";

type Request = <T>(path: string, init?: RequestInit) => Promise<T>;
type InsightAgent = AgentID;

// 分析引擎同时看协议和当前环境：没接通只读分析的不出现；只支持本机的工具
// 在 WSL / SSH 上即使探测为就绪也不出现。local 必须用服务端给的读数。
function insightEngineAvailable(entry: AgentCatalogEntry, runner: RunnerInfo | null): boolean {
  if (entry.supportsProjectInsights !== true || !runnerAgentReady(runner, entry.id)) return false;
  if (entry.projectInsightsLocalOnly === true && runner?.local !== true) return false;
  return true;
}

// 类型图标：贴合现有 20/24 描边图标风格。
function TypeIcon({ type }: { type: InsightType }) {
  const icons: Record<InsightType, ReactNode> = {
    bug: <path d="M12 4.5a3 3 0 0 1 3 3v1a3 3 0 0 1-3 3 3 3 0 0 1-3-3v-1a3 3 0 0 1 3-3Zm-3 6.5 1.6 1H13l1.6-1M9 12.5 7 15M15 12.5 17 15M12 12.5V17" />,
    style: <><path d="M12 3.5a8.5 8.5 0 1 0 0 17h1.2a2.3 2.3 0 0 0 0-4.6H12a2.3 2.3 0 0 1 0-4.6h5.5a2.3 2.3 0 0 0 2.3-2.3A8.5 8.5 0 0 0 12 3.5Z" /><circle cx="8.5" cy="9.5" r="1" /><circle cx="12" cy="7.5" r="1" /></>,
    optimization: <path d="M12 3.5v2M3.5 12h2M18.5 12h2M12 18.5v2M5.6 5.6 7 7M17 17l1.4 1.4M5.6 18.4 7 17M17 7l1.4-1.4" />,
    feature: <path d="M12 5v14M5 12h14" />,
    cleanup: <><path d="m5 16 9-9 4 4-9 9H5v-4Z" /><path d="m13 8 2-2 4 4-2 2M4 20h16" /></>,
  };
  return <svg className="insight-type-icon" viewBox="0 0 24 24" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round">{icons[type]}</svg>;
}

// 选择模式下整张卡都可以点（命中区域太小的话，批量删除会变成"瞄准复选框"的体力活）。
// 但卡片里本来就有按钮/链接，**控件优先**：判据取「最近的可交互祖先」，与卡片拖拽那条规则同源
// ——点「编辑」「查看文件」不该顺带把这张卡选上。真正的勾选控件是卡片上那颗原生复选框
// （可 Tab 到、可用空格切换），整卡点击只是鼠标的顺路。
function isCardControl(target: EventTarget | null): boolean {
  return target instanceof HTMLElement && target.closest("button,a,input,select,textarea,label,summary") !== null;
}

// 把进度事件时间戳格式化为 HH:MM:SS（日志行紧凑展示）。
function formatLogTime(ts: string): string {
  const date = new Date(ts);
  if (Number.isNaN(date.getTime())) return "";
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
}

// 把已耗时毫秒格式化为 mm:ss（超一小时进位到 h:mm:ss）。环形计时中心与横幅 chip 共用。
function formatElapsed(ms: number): string {
  const total = Math.max(0, Math.floor(ms / 1000));
  const h = Math.floor(total / 3600);
  const pad = (n: number) => String(n).padStart(2, "0");
  return h > 0 ? `${h}:${pad(Math.floor((total % 3600) / 60))}:${pad(total % 60)}` : `${pad(Math.floor(total / 60))}:${pad(total % 60)}`;
}

export function InsightsPanel({ variant, projectID, runnerID, request, fail, onOpenFile, defaultAgentID, onAgentChange }: {
  variant: "desktop" | "mobile";
  projectID: string;
  runnerID: string;
  request: Request;
  fail: (message: string) => void;
  defaultAgentID?: InsightAgent;
  onAgentChange?: (agentID: InsightAgent) => void;
  // 点击卡片的"查看文件"时跳转到文件页并打开该文件（未提供则只展示路径）。
  onOpenFile?: (path: string) => void;
}) {
  const isMobile = variant === "mobile";
  // 工具目录给出平台支持项；当前项目 Runner 的状态决定哪些项实际可用于分析。
  const [agentOptions, setAgentOptions] = useState<AgentCatalogEntry[]>([]);
  const [agentRunner, setAgentRunner] = useState<RunnerInfo | null>(null);
  const [agentRunnerLoading, setAgentRunnerLoading] = useState(true);
  const [agentRunnerError, setAgentRunnerError] = useState("");
  const [scan, setScan] = useState<InsightScan | null>(null);
  const [{ findings, openCount, openRevision }, setOpenFindings] = useState<{ findings: InsightFinding[]; openCount: number; openRevision?: string }>({ findings: [], openCount: 0 });
  const [listLoaded, setListLoaded] = useState(false);
  const [listError, setListError] = useState("");
  const [events, setEvents] = useState<InsightEvent[]>([]);
  const [hasScan, setHasScan] = useState(false);
  const [suppressed, setSuppressed] = useState(0);
  const [truncated, setTruncated] = useState(false);
  const [findingsLimit, setFindingsLimit] = useState(0);
  const [foldedTruncated, setFoldedTruncated] = useState(false);
  const [filter, setFilter] = useState<InsightFilter>("all");
  const [theme, setTheme] = useState<InsightTheme>("");
  const [agent, setAgent] = useState<InsightAgent>(defaultAgentID ?? "claude-code");
  // 默认全部分类选中：后端对"全部类型全勾选"会归一为空（全查），故 UI 初始即全部勾选，
  // 既符合后端语义也让"全部分类"按钮保持激活态；用户仍可逐个取消来收窄（最后一项
  // 由 toggleInsightType 拦住，见那里的说明）。
  const [focusTypes, setFocusTypes] = useState<InsightType[]>([...insightTypeOrder]);
  const [busy, setBusy] = useState(false);
  const [invalidated, setInvalidated] = useState<InsightFinding[]>([]);
  const [dismissed, setDismissed] = useState<InsightFinding[]>([]);
  const [verification, setVerification] = useState<InsightVerificationRun | null>(null);
  const [showInvalidated, setShowInvalidated] = useState(false);
  const [showDismissed, setShowDismissed] = useState(false);
  const [showRejected, setShowRejected] = useState(false);
  const [showSettings, setShowSettings] = useState(true);
  // 手机端在抽屉内配置并启动，引擎与查找类型默认显示摘要。
  const [startDrawerOpen, setStartDrawerOpen] = useState(false);
  const [drawerEngineOpen, setDrawerEngineOpen] = useState(false);
  const [drawerTypesOpen, setDrawerTypesOpen] = useState(false);
  // 日志开关两端共用：桌面端默认展开（沿用旧 PC 行为：日志直接显示），手机端默认折叠。
  const [showScanLog, setShowScanLog] = useState(!isMobile);
  // 已耗时走秒读数：仅运行中每秒刷新；startedAt 读不到时不渲染耗时。
  const [elapsedNow, setElapsedNow] = useState(() => Date.now());
  const [isSubmittingVerification, setIsSubmittingVerification] = useState(false);
  const [addAllBusy, setAddAllBusy] = useState(false);
  // 「全部添加为任务」的确认框：批量转换会一次硬删全部建议，误触成本高，需确认。
  const [confirmAddAll, setConfirmAddAll] = useState<{ findings: InsightFinding[]; count: number; revision: string } | null>(null);
  // 批量删除：选择模式 + 选择集（跨有效 / 已失效 / 已忽略三个列表共用一份 id 集）。
  // 记录打开确认框时的范围，后续列表刷新不会替用户确认新范围。
  const [selectMode, setSelectMode] = useState(false);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [bulkDeleting, setBulkDeleting] = useState(false);
  const [confirmBulkDelete, setConfirmBulkDelete] = useState<null | "selected" | { revision: string; count: number; hidden: number }>(null);
  const allDelete = confirmBulkDelete === "selected" ? null : confirmBulkDelete;
  // 验证中的建议 id 集合：驱动轮询。即使 POST 后的立即刷新失败，轮询仍会继续
  // 直到结果落库（loadInsights 会把它同步为"当前确实 pending 的 id"）。
  const [verifyInFlight, setVerifyInFlight] = useState<Set<string>>(new Set());
  const verifySubmitting = useRef<Set<string> | null>(null);
  const mountedRef = useRef(true);
  // 异步回调可能跨越项目切换；用当前渲染的 projectID 拦住旧项目请求回写界面。
  // 在 layout effect 而不是 render 里更新：并发渲染被中断时不会把 ref 提前改成未提交的项目。
  const activeProjectRef = useRef(projectID);
  const isActiveProject = () => mountedRef.current && projectID === activeProjectRef.current;
  const agentSelectionInitializedRef = useRef(false);
  const requestVersion = useRef(0);
  const listRequestPending = useRef(false);
  const insightsHeadingRef = useRef<HTMLHeadingElement>(null);
  const scanIdRef = useRef<string | null>(null);
  const logRef = useRef<HTMLDivElement | null>(null);
  // 已拉取到的最大事件 seq：轮询时只取增量，避免每次把整份日志重传。
  const eventSeqRef = useRef(0);
  // 抽屉遮罩关闭要求「按下与松开都在遮罩上」（与 ConfirmDialog 同一规则：从卡片文字
  // 按下、拖到遮罩松手的选字操作会让 click 落在遮罩上，只判 click 会误关）。
  const drawerBackdropDown = useRef(false);

  const availableAgentOptions = useMemo(
    () => agentOptions.filter((entry) => insightEngineAvailable(entry, agentRunner)),
    [agentOptions, agentRunner],
  );

  useEffect(() => {
    let cancelled = false;
    setAgentRunner(null);
    setAgentOptions([]);
    setAgentRunnerLoading(true);
    setAgentRunnerError("");
    void request<{ entries: AgentCatalogEntry[]; runner: RunnerInfo }>(`/api/projects/${encodeURIComponent(projectID)}/insights/engines`)
      .then(({ entries, runner }) => {
        if (!cancelled) {
          setAgentOptions(entries);
          setAgentRunner(runner);
        }
      })
      .catch((cause) => {
        if (!cancelled) setAgentRunnerError(cause instanceof Error ? cause.message : "无法读取当前环境的分析引擎状态");
      })
      .finally(() => {
        if (!cancelled) setAgentRunnerLoading(false);
      });
    return () => { cancelled = true; };
  }, [projectID, request, runnerID]);

  useEffect(() => {
    if (agentRunnerLoading || availableAgentOptions.length === 0) return;
    if (!availableAgentOptions.some((entry) => catalogAgentID(entry) === agent)) {
      setAgent(catalogAgentID(availableAgentOptions[0]));
    }
  }, [agent, agentRunnerLoading, availableAgentOptions]);

  const loadInsights = useCallback(async () => {
    // 旧项目挂起动作在切换后仍可能调用到这里；不能让它抢走新项目的请求版本或把旧数据写回界面。
    if (projectID !== activeProjectRef.current) return undefined;
    const version = ++requestVersion.current;
    listRequestPending.current = true;
    // 增量拉取进度事件：把「上一次拿到事件的扫描 id + 该扫描的最大 seq」一起交给服务端，
    // 由它判断游标是否属于当前这次扫描。只按 seq 过滤是不行的——客户端手上的游标可能
    // 属于上一次扫描，而新扫描的 seq 从 1 重开，会把它开头的事件永久漏掉。
    const cursorScan = scanIdRef.current;
    const sinceSeq = cursorScan !== null ? eventSeqRef.current : 0;
    const cursorQuery = cursorScan !== null && sinceSeq > 0
      ? `?sinceScan=${encodeURIComponent(cursorScan)}&sinceSeq=${sinceSeq}`
      : "";
    const res = await request<InsightsResponse>(
      `/api/projects/${projectID}/insights${cursorQuery}`,
    ).catch((cause) => {
      if (mountedRef.current && projectID === activeProjectRef.current && version === requestVersion.current) {
        setListError(cause instanceof Error && cause.message ? cause.message : "请稍后重试");
      }
      throw cause;
    }).finally(() => {
      if (version === requestVersion.current) listRequestPending.current = false;
    });
    if (!mountedRef.current || projectID !== activeProjectRef.current || version !== requestVersion.current) return undefined;
    setListLoaded(true);
    setListError("");
    setScan(res.scan);
    if (!agentSelectionInitializedRef.current) {
      agentSelectionInitializedRef.current = true;
      const initialAgent = defaultAgentID ?? res.scan?.agent ?? res.defaultAgent;
      // 最终由目标电脑返回的可用目录校正选择，不依赖手机端同源的桌面目录。
      if (initialAgent) {
        setAgent(initialAgent as InsightAgent);
      }
    }
    setOpenFindings({ findings: res.findings, openCount: res.openCount ?? res.findings.length, openRevision: res.openRevision });
    setInvalidated(res.invalidated ?? []);
    setDismissed(res.dismissed ?? []);
    // 选择集跟着刷新收敛：被删掉 / 已转任务 / 刚被判失效的建议不该继续挂在选择集里，
    // 否则界面写着「已选 3 条」而列表上一条都看不到，删除请求还会带着这些幽灵 id 出去。
    // 没变化时返回原引用：2 秒轮询下每次换身份会让整棵树白重渲染。
    const listedIds = [...res.findings, ...(res.invalidated ?? []), ...(res.dismissed ?? [])].map((f) => f.id);
    setSelected((prev) => {
      if (prev.size === 0) return prev;
      const next = pruneInsightSelection(prev, listedIds);
      return next.size === prev.size ? prev : next;
    });
    setTruncated(res.truncated === true);
    setFindingsLimit(res.findingsLimit ?? 0);
    setFoldedTruncated(res.foldedTruncated === true);
    setVerification(res.verification ?? null);
    // 提交中的复核可能还没有写入服务端。旧列表只能更新已提交的复核状态。
    const pending = new Set(verifySubmitting.current ?? []);
    for (const list of [res.findings, res.invalidated, res.dismissed]) {
      for (const f of list ?? []) {
        if (f.verificationResult === "pending" && !f.verificationInterrupted) pending.add(f.id);
      }
    }
    setVerifyInFlight(pending);
    // 进度事件：切换了扫描（scan id 变化）则整体替换，避免新旧日志混排。服务端在
    // sinceScan 与当前扫描不符时会返回全量，因此替换用的 incoming 一定是完整的。
    const scanId = res.scan?.id ?? null;
    const scanChanged = scanId !== scanIdRef.current;
    const incoming = res.events ?? [];
    scanIdRef.current = scanId;
    if (scanChanged) {
      eventSeqRef.current = maxInsightEventSeq(incoming);
      setEvents(incoming);
    } else {
      eventSeqRef.current = Math.max(eventSeqRef.current, maxInsightEventSeq(incoming));
      setEvents((prev) => {
        const known = new Set(prev.map((event) => event.id));
        const fresh = incoming.filter((event) => !known.has(event.id));
        return fresh.length > 0 ? [...prev, ...fresh] : prev;
      });
    }
    setHasScan(res.hasScan);
    setSuppressed(res.suppressedCount);
    return res.scan;
  }, [defaultAgentID, projectID, request]);

  const refreshAfterFindingChange = (removedID?: string) => {
    if (!isActiveProject()) return;
    if (removedID) {
      const keep = (finding: InsightFinding) => finding.id !== removedID;
      setOpenFindings((current) => {
        const remaining = current.findings.filter(keep);
        const removed = current.findings.length - remaining.length;
        return removed ? { ...current, findings: remaining, openCount: Math.max(0, current.openCount - removed) } : current;
      });
      setInvalidated((current) => current.filter(keep));
      setDismissed((current) => current.filter(keep));
      setSelected((current) => current.has(removedID) ? toggleInsightSelection(current, removedID) : current);
      setVerifyInFlight((current) => current.has(removedID) ? toggleInsightSelection(current, removedID) : current);
    }
    const refresh = loadInsights();
    const version = requestVersion.current;
    void refresh.catch((cause) => {
      if (!isActiveProject() || version !== requestVersion.current) return;
      const detail = cause instanceof Error && cause.message ? `：${cause.message}` : "";
      const message = removedID ? "建议已删除，刷新列表失败" : "刷新建议列表失败";
      fail(`${message}${detail}`);
    });
  };

  const getInsightsHeading = () => insightsHeadingRef.current;

  useEffect(() => {
    mountedRef.current = true;
    return () => { mountedRef.current = false; };
  }, []);

  useEffect(() => {
    agentSelectionInitializedRef.current = false;
    setAgent(defaultAgentID ?? "claude-code");
    setFocusTypes([...insightTypeOrder]);
    // 切换项目：清掉上一个项目的列表数据、事件游标与日志，避免在新列表返回前
    // 还显示旧项目的扫描/建议，也保证新项目走「正在读取优化建议…」的加载态。
    setScan(null);
    setOpenFindings({ findings: [], openCount: 0 });
    setListLoaded(false);
    setHasScan(false);
    setInvalidated([]);
    setDismissed([]);
    setVerification(null);
    setSuppressed(0);
    setTruncated(false);
    setFindingsLimit(0);
    setFoldedTruncated(false);
    setVerifyInFlight(new Set());
    verifySubmitting.current = null;
    setIsSubmittingVerification(false);
    setBusy(false);
    setAddAllBusy(false);
    setBulkDeleting(false);
    setShowInvalidated(false);
    setShowDismissed(false);
    setShowRejected(false);
    scanIdRef.current = null;
    eventSeqRef.current = 0;
    setEvents([]);
    // 选择集是"上一个项目的 id"，留着必然全部失配（删除按钮还会带着它们发出去）。
    setSelectMode(false);
    setSelected(new Set());
    setConfirmBulkDelete(null);
    setConfirmAddAll(null);
    setListError("");
  }, [defaultAgentID, projectID]);

  useLayoutEffect(() => {
    activeProjectRef.current = projectID;
  }, [projectID]);

  useEffect(() => {
    void loadInsights().catch(() => undefined);
  }, [loadInsights]);

  // 扫描/复核及关联任务进行中时保持读数更新。否则任务完成后，旧的关联状态
  // 会让「添加到任务」一直禁用，直到用户重新打开面板。
  const anyVerifying = isSubmittingVerification || verification?.status === "running" || verifyInFlight.size > 0;
  const canStartScan = !busy && !agentRunnerLoading && !agentRunnerError && availableAgentOptions.length > 0;
  const canStartVerification = canStartScan && !anyVerifying;
  const hasActiveLinkedTask = findings.some((finding) =>
    !!finding.linkedTaskStatus && finding.linkedTaskStatus !== "done" && finding.linkedTaskStatus !== "cancelled",
  );
  // 页面不可见（窗口最小化/切到后台标签页）时暂停轮询，避免空耗请求与电量；
  // 仅在从「不可见」回到「可见」的那一下补拉一次，补齐后台期间服务器侧已推进的状态。
  const documentVisible = useDocumentVisible();
  const prevDocumentVisible = useRef(documentVisible);
  useEffect(() => {
    const becameVisible = documentVisible && !prevDocumentVisible.current;
    prevDocumentVisible.current = documentVisible;
    if (!documentVisible) return;
    if (becameVisible && !listRequestPending.current) void loadInsights().catch(() => undefined);
    const active = scan?.status === "running" || anyVerifying || hasActiveLinkedTask;
    const interval = window.setInterval(() => {
      // 请求比轮询间隔慢时，连续发新请求会让每份响应都因版本过期被丢弃。
      if (listRequestPending.current) return;
      void loadInsights().catch(() => undefined);
    }, active ? 2_000 : 8_000);
    return () => window.clearInterval(interval);
  }, [documentVisible, scan?.status, anyVerifying, hasActiveLinkedTask, loadInsights]);

  // 新进度事件到达时把日志滚到底部，始终展示最新一条分析信息。
  useEffect(() => {
    if (scan?.status !== "running" || !showScanLog) return;
    const el = logRef.current;
    if (el) el.scrollTop = el.scrollHeight;
  }, [events.length, scan?.status, showScanLog]);

  // 已耗时走秒：仅运行中每秒刷新一次（两端同源，PC 的环形计时同样消费）；
  // 停止/完成后定时器随之拆除。
  useEffect(() => {
    if (scan?.status !== "running") return;
    setElapsedNow(Date.now());
    const timer = window.setInterval(() => setElapsedNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [scan?.status]);

  // 抽屉打开时 Esc 可关（busy 中不关，避免把"正在启动"的请求关成无反馈）。
  useEffect(() => {
    if (!startDrawerOpen) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !busy) setStartDrawerOpen(false);
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [startDrawerOpen, busy]);

  const startScan = async () => {
    if (busy || agentRunnerLoading || agentRunnerError || availableAgentOptions.length === 0) return;
    setBusy(true);
    try {
      const startedScan = await request<InsightScan>(`/api/projects/${projectID}/insights/scan`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ agent, theme, types: focusTypes }),
      });
      if (!isActiveProject()) return;
      // 启动响应已包含新扫描。立即显示进度并启用轮询，列表暂时读不到时也能继续同步。
      setScan(startedScan);
      setHasScan(true);
      setSuppressed(startedScan.suppressedCount);
      scanIdRef.current = startedScan.id;
      eventSeqRef.current = 0;
      setEvents([]);
      setStartDrawerOpen(false);
      void loadInsights().catch(() => undefined);
    } catch (cause) {
      if (!isActiveProject()) return;
      // 启动响应可能在服务端接受扫描后丢失。先同步实际状态，已开始时由进度面板接管。
      let currentScan: InsightScan | null | undefined;
      let loadFailed = false;
      try {
        currentScan = await loadInsights();
      } catch {
        loadFailed = true;
      }
      if (!isActiveProject()) return;
      // undefined 表示这次读取被更新的请求取代；结论交给那次请求，不能据此报失败。
      if (!loadFailed && currentScan === undefined) return;
      if (loadFailed || currentScan?.status !== "running") {
        fail(cause instanceof Error ? cause.message : "启动分析失败，请重试");
      }
    } finally {
      if (isActiveProject()) setBusy(false);
    }
  };

  // 停止运行中的扫描/复核：取消通过 context 传播给后台 worker，agent 进程被终止，
  // 扫描/复核记录置为 cancelled。kind 指明停哪一种——扫描与复核现在可以同时进行
  // （见后端 insightRunScan/insightRunVerify），各自的「停止」只该停自己那个。
  // 取消是异步的，POST 后立即拉一次让状态尽快收敛。
  const cancelScan = async (kind: "scan" | "verify") => {
    if (busy) return;
    setBusy(true);
    try {
      await request(`/api/projects/${projectID}/insights/cancel`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ kind }),
      });
      if (!isActiveProject()) return;
      await loadInsights().catch(() => undefined);
    } catch (cause) {
      if (isActiveProject()) fail(cause instanceof Error ? cause.message : "停止分析失败，请重试");
    } finally {
      if (isActiveProject()) setBusy(false);
    }
  };

  const toggleType = (type: InsightType) => {
    setFocusTypes((prev) => toggleInsightType(prev, type));
  };

  const selectAgent = (nextAgent: InsightAgent) => {
    agentSelectionInitializedRef.current = true;
    setAgent(nextAgent);
    onAgentChange?.(nextAgent);
  };

  // 复核指定建议。空数组由服务端解析为当前全部有效建议，结果通过轮询更新。
  // 复核与扫描互不阻塞（后端按"项目 × 种类"分别占用）：一次漫长的初扫进行中也能发起，
  // 两者共用凭据时后端会先排队等待额度，面板上仍显示"正在复核"而不是直接报错。
  const verifyFindings = async (findingIds: string[]) => {
    // 服务端同一项目只允许一次复核。ref 也拦住 React 更新按钮前的重复提交。
    if (!canStartVerification || verifySubmitting.current) return;
    const targets = findingIds.length > 0 ? findingIds : findings.map((finding) => finding.id);
    const submitting = new Set(targets);
    verifySubmitting.current = submitting;
    setIsSubmittingVerification(true);
    setVerifyInFlight(submitting);
    try {
      await request(`/api/projects/${projectID}/insights/verify`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ agent, findingIds }),
      });
    } catch (cause) {
      if (mountedRef.current && projectID === activeProjectRef.current) {
        setVerifyInFlight((prev) => {
          const next = new Set(prev);
          for (const id of targets) next.delete(id);
          return next;
        });
        fail(cause instanceof Error ? cause.message : "验证启动失败，请重试");
      }
    } finally {
      if (verifySubmitting.current === submitting) verifySubmitting.current = null;
      if (mountedRef.current && projectID === activeProjectRef.current) setIsSubmittingVerification(false);
    }
    if (!mountedRef.current || projectID !== activeProjectRef.current) return;
    // 刷新失败也保留 in-flight：轮询会持续，直到 loadInsights 同步为"实际 pending"。
    await loadInsights().catch(() => undefined);
  };

  // 一键把当前全部有效建议添加为任务：后端逐条转换并硬删建议，复核中/已失效自动跳过。
  // 返回 created/skipped/failed 汇总；刷新后已转换的建议从列表消失。
  const addAllToTasks = async () => {
    if (!confirmAddAll || addAllBusy || running || busy) return;
    if (confirmAddAll.revision !== openRevision) throw new Error("有效建议已变化，请关闭弹窗并重新确认");
    setAddAllBusy(true);
    try {
      const res = await request<{ created: number; skipped: number; failed: number }>(`/api/projects/${projectID}/insights/to-task`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ expectedOpenRevision: confirmAddAll.revision }),
      });
      if (!isActiveProject()) return;
      if (res.created > 0) {
        const parts = [`已将 ${res.created} 条建议添加为任务`];
        if (res.skipped > 0) parts.push(`跳过 ${res.skipped} 条当前不可转换的建议`);
        if (res.failed > 0) parts.push(`${res.failed} 条失败`);
        toast.success(parts.join("，"));
      } else if (res.failed > 0) {
        const parts = [`添加失败（${res.failed} 条），请重试`];
        if (res.skipped > 0) parts.unshift(`跳过 ${res.skipped} 条当前不可转换的建议`);
        toast.error(parts.join("，"));
      } else if (res.skipped > 0) {
        toast.info(`当前没有可添加的建议，跳过 ${res.skipped} 条当前不可转换的建议`);
      } else {
        toast.info("当前没有可添加为任务的建议");
      }
      setConfirmAddAll(null); // 后端已返回（含 created=0）：关闭确认框，toast 已说明结果
      await loadInsights().catch(() => undefined);
    } catch (cause) {
      if (isActiveProject()) void loadInsights().catch(() => undefined);
      if (isActiveProject()) throw cause instanceof Error ? cause : new Error("批量添加任务失败，请重试");
    } finally {
      if (isActiveProject()) setAddAllBusy(false);
    }
  };

  // ─── 批量删除 ──────────────────────────────────────────────────────────
  //
  // 两条路径共用一个端点（POST /insights/delete）：删选中的给 findingIds，删全部给 scope。
  // 都是**硬删**，与卡片上的单条「删除」完全同义 —— 指纹一起消失，下次扫描该问题可能再次
  // 出现。确认框里必须把这句话说全，否则用户会以为删除等于"这个问题已经不存在了"。

  const toggleSelect = (id: string) => setSelected((prev) => toggleInsightSelection(prev, id));

  // 退出选择模式时清空选择集：留着它，下次进来会看到"已选 N 条"却没有勾选动作发生过。
  const exitSelectMode = () => {
    setSelectMode(false);
    setSelected(new Set());
  };

  // 删选中的：整批一次请求。后端把"已不在列表里"的条数算进 skipped 并在提示里说明，
  // 不当失败（另一台设备/另一个标签页刚删掉的情况很常见）。
  const deleteSelected = async () => {
    const ids = [...selected];
    if (bulkDeleting) return;
    // 确认框开着的时候列表还在轮询：选中的建议若全被别处删掉，选择集会当场收敛成空。
    // 此时**必须收起确认框**（否则它顶着"删除 0 条"永远挂着，点确认还什么都不发生）。
    if (ids.length === 0) {
      setConfirmBulkDelete(null);
      toast.info("选中的建议已不在列表里，无需删除");
      return;
    }
    setBulkDeleting(true);
    try {
      const res = await request<{ deleted: number; skipped: number }>(`/api/projects/${projectID}/insights/delete`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ findingIds: ids }),
      });
      if (!isActiveProject()) return;
      // 一条都没删掉（全被别处删过了）不能说成"成功删除 0 条"——那是"没做成"。
      if (res.deleted > 0) {
        const parts = [`已删除 ${res.deleted} 条建议`];
        if (res.skipped > 0) parts.push(`另有 ${res.skipped} 条已不在列表里，未处理`);
        toast.success(parts.join("，"));
      } else {
        toast.info(`选中的 ${res.skipped} 条建议已不在列表里，未做改动`);
      }
      setConfirmBulkDelete(null);
      setSelected(new Set());
      await loadInsights().catch(() => undefined);
    } catch (cause) {
      // 失败时**保留选择集**并把确认框留在屏上：后端把整批包在一个事务里，失败即一条都没删，
      // 所以"还能再点一次"是真的。若后端改成部分成功（分批不包事务），这里就必须改成重新拉列表。
      if (isActiveProject()) throw cause instanceof Error ? cause : new Error("批量删除失败，请重试");
    } finally {
      if (isActiveProject()) setBulkDeleting(false);
    }
  };

  // 删全部有效建议：范围由后端按与列表同一套谓词解析（未失效且未被「不再提示」），
  // 所以截断（>findingsLimit）时也能一次删干净，不会只删掉看得见的那部分。
  const deleteAllOpen = async () => {
    if (bulkDeleting || !allDelete) return;
    if (allDelete.revision !== openRevision || anyVerifying) {
      throw new Error("有效建议或复核状态已变化，请关闭确认框后重新确认");
    }
    setBulkDeleting(true);
    try {
      const res = await request<{ deleted: number; skipped: number }>(`/api/projects/${projectID}/insights/delete`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ scope: "open", expectedOpenRevision: allDelete.revision }),
      });
      if (!isActiveProject()) return;
      if (res.deleted > 0) toast.success(`已删除全部 ${res.deleted} 条有效建议`);
      else toast.info("当前没有可删除的有效建议");
      setConfirmBulkDelete(null);
      setSelected(new Set());
      await loadInsights().catch(() => undefined);
    } catch (cause) {
      if (!isActiveProject()) return;
      await loadInsights().catch(() => undefined);
      throw cause instanceof Error ? cause : new Error("批量删除失败，请重试");
    } finally {
      if (isActiveProject()) setBulkDeleting(false);
    }
  };

  // 「不再提示」/「恢复」：用户对某条建议的显式处置。标记后该建议移入折叠区，且后续
  // 扫描不再上报它（与"删除"不同：删除是硬删，下次扫描会重新报告）。
  const setDismissedState = async (id: string, nextDismissed: boolean) => {
    try {
      await request(`/api/projects/${projectID}/insights/${id}/dismiss`, {
        method: nextDismissed ? "POST" : "DELETE",
        headers: { "Content-Type": "application/json" },
        body: nextDismissed ? "{}" : undefined,
      });
      if (!isActiveProject()) return;
      await loadInsights().catch(() => undefined);
    } catch (cause) {
      if (isActiveProject()) fail(cause instanceof Error ? cause.message : "操作失败，请重试");
    }
  };
  // 空 = 全查（后端语义），故 "全部分类" 是一个单向"全选"动作而非可切换的开关——
  // 不存在有意义的"关掉=不查"状态（清空仍等价于全查）。全选后 user 仍可逐个取消来收窄。
  const allTypesSelected = focusTypes.length === insightTypeOrder.length;
  const selectAllTypes = () => setFocusTypes([...insightTypeOrder]);

  const running = scan?.status === "running";
  const failed = scan?.status === "failed";
  const hasStoredFindings = openCount > 0 || invalidated.length > 0 || dismissed.length > 0 || foldedTruncated;
  const counts = insightFindingCounts(findings);
  // 横幅统计 chip 用：高严重度条数（severity 可能是线上原值，过一遍归一）。
  const highCount = findings.filter((f) => normalizeInsightSeverity(f.severity) === "high").length;
  const sorted = sortFindings(findings);
  const visible = filterFindingsByType(sorted, filter);
  // 「全选」的作用域 = 当前筛选下的可见有效建议。选择集里可能还有折叠区（已失效 / 已忽略）
  // 勾上的 id，所以「已选 N 条」按选择集全局算，「全选」复选框的 all/partial 按可见集合算。
  const visibleIds = visible.map((f) => f.id);
  const bulkSelection = insightSelectionSummary(selected, visibleIds);
  // 已选里来自折叠区的条数：确认框要说清"这次不止删列表上看得见的那些"。
  const selectedFoldedCount =
    invalidated.filter((f) => selected.has(f.id)).length + dismissed.filter((f) => selected.has(f.id)).length;
  const hasDeletable = findings.length > 0 || invalidated.length > 0 || dismissed.length > 0;
  // 上次扫描的聚焦方向（用于结果汇总行展示）。
  const lastTheme = normalizeInsightTheme(scan?.theme);
  const lastFocus = (scan?.focusTypes ?? []).map(normalizeInsightType);
  const focusLabel = lastTheme !== "" || lastFocus.length > 0
    ? `本次聚焦：${lastTheme !== "" ? insightThemeLabels[lastTheme] : "全面"}${lastFocus.length > 0 ? ` · ${lastFocus.map((t) => insightTypeLabels[t]).join("、")}` : ""}`
    : null;

  // ── P1 进度视图的派生读数 ──
  // 阶段：按事件字面量推断（过渡方案，见 insights-model.ts 注释）；环填充 = (阶段+1)/4。
  // 两端同源消费（PC 的环形计时与阶段流水线与手机共用同一读数）。
  const scanStage = running ? insightScanStage(events) : 0;
  const insightStageCount = insightScanStageLabels.length;
  const ringFill = Math.round(((scanStage + 1) / insightStageCount) * 100);
  const latestEvent = events.length > 0 ? events[events.length - 1] : null;
  // startedAt 只在运行时消费；解析失败视为读不到（不渲染耗时，不猜 0）。
  const scanStartedMs = useMemo(() => {
    if (!scan?.startedAt) return null;
    const t = new Date(scan.startedAt).getTime();
    return Number.isNaN(t) ? null : t;
  }, [scan?.startedAt]);
  const scanElapsedMs = running && scanStartedMs !== null ? Math.max(0, elapsedNow - scanStartedMs) : null;
  // 抽屉里引擎摘要行用的当前选中项；选项列表本身可能还在加载。
  const selectedEngineEntry = availableAgentOptions.find((entry) => catalogAgentID(entry) === agent);
  const drawerEngineLogo = selectedEngineEntry ? agentLogoKey(catalogAgentID(selectedEngineEntry)) : "";

  // 扫描已在进行（本机启动成功 / 其它设备启动）就收起抽屉：抽屉压着的正是这次分析的进度视图。
  useEffect(() => {
    if (running) setStartDrawerOpen(false);
  }, [running]);

  const engineMessage = agentRunnerLoading ? (
    <span className="insights-agent-state">正在检测当前环境的分析引擎…</span>
  ) : agentRunnerError ? (
    <span className="insights-agent-state insights-agent-state-error" role="alert">{agentRunnerError}</span>
  ) : availableAgentOptions.length === 0 ? (
    <span className="insights-agent-state">当前环境没有可用的分析引擎</span>
  ) : null;
  const enginePicker = (
    <div className="insights-agent-options" role="radiogroup" aria-label="选择分析引擎">
      {availableAgentOptions.map((entry) => {
        const id = catalogAgentID(entry);
        const logo = agentLogoKey(id);
        return <label key={id} className={`insights-agent-option${agent === id ? " active" : ""}${anyVerifying ? " locked" : ""}`}>
          <input type="radio" className="insights-agent-radio" name="insight-agent" value={id} checked={agent === id} disabled={anyVerifying} onChange={() => selectAgent(id)} />
          <span className={`insights-agent-tile${logo ? ` logo-${logo}` : ""}`} aria-hidden="true">
            {logo ? <AgentLogo logo={logo} size={17} /> : (
              <svg className="insights-agent-glyph" viewBox="0 0 24 24"><path d="M12 3.5 20 8v8l-8 4.5L4 16V8l8-4.5Z" /><path d="M12 3.5V12m0 0 8-4m-8 4-8-4" /></svg>
            )}
          </span>
          <span className="insights-agent-text">
            <span className="insights-agent-name">{entry.name}</span>
            <span className="insights-agent-ready"><i />就绪</span>
          </span>
        </label>;
      })}
    </div>
  );
  const themePicker = (
    <div className="insights-theme-chips" role="radiogroup" aria-label="聚焦主题">
      <button
        type="button"
        className={theme === "" ? "active" : ""}
        onClick={() => setTheme("")}
      >
        全面分析
      </button>
      {insightThemes.map((th) => (
        <button
          key={th}
          type="button"
          className={theme === th ? "active" : ""}
          onClick={() => setTheme(theme === th ? "" : th)}
        >
          {insightThemeLabels[th]}
        </button>
      ))}
    </div>
  );
  const typePicker = (
    <div className="insights-type-options">
      <button
        type="button"
        className={`insights-select-all${allTypesSelected ? " active" : ""}`}
        onClick={selectAllTypes}
        disabled={allTypesSelected}
      >
        全部分类
      </button>
      {insightTypeOrder.map((type) => (
        <label key={type} className="insights-type-option">
          <input type="checkbox" checked={focusTypes.includes(type)} onChange={() => toggleType(type)} />
          {insightTypeLabels[type]}
        </label>
      ))}
    </div>
  );
  const progressLog = running && showScanLog ? (
    <div className="insights-progress-log" ref={logRef} aria-label="分析进度">
      {events.length === 0 ? (
        <span className="insights-progress-idle">正在准备分析器…</span>
      ) : (
        events.map((event) => (
          <span key={event.id} className={`insights-log-line insight-log-${event.level}`}>
            <i aria-hidden="true" />
            <small>{formatLogTime(event.ts)}</small>
            <span>{event.message}</span>
          </span>
        ))
      )}
    </div>
  ) : null;

  return (
    <div className="insights">
      {/* 方案F：深绿头版横幅——标题/统计 chip/主操作都在横幅上，深底只承载「判断 + 主行动」，
          排障素材仍留在下方面板（「如实」不等于「全摊开」）。 */}
      <header className="insights-banner">
        <div className="insights-banner-in">
          <div className="insights-banner-copy">
            <h2 ref={insightsHeadingRef} tabIndex={-1}>优化建议</h2>
            <p>使用 AI 分析项目并给出改进建议。</p>
            {hasScan && (
              <div className="insights-banner-stats">
                <span className="insights-stat-chip"><b>{openCount}</b> 条有效</span>
                {scan && scan.findingsCount > 0 && <span className="insights-stat-chip"><b className="up">+{scan.findingsCount}</b> 本次新增</span>}
                {highCount > 0 && <span className="insights-stat-chip"><b>{highCount}</b> 条高严重度</span>}
                {focusLabel && <span className="insights-stat-chip">{focusLabel}</span>}
              </div>
            )}
            {isMobile && running && (
              <div className="insights-banner-stats">
                <span className="insights-stat-chip">阶段 <b>{insightScanStageLabels[scanStage]}</b></span>
                {scanElapsedMs !== null && <span className="insights-stat-chip"><b>{formatElapsed(scanElapsedMs)}</b> 已耗时</span>}
              </div>
            )}
          </div>
          <div className="insights-banner-acts">
            {running ? (
              <button
                type="button"
                className="insight-stop"
                disabled={busy}
                onClick={() => void cancelScan("scan")}
                title="停止本次分析，已收集的结果不会保留，可随时重新发起"
              >
                {busy ? "正在停止…" : "停止分析"}
              </button>
            ) : (
              <button
                type="button"
                className="insight-banner-primary"
                disabled={!isMobile && !canStartScan}
                onClick={isMobile ? () => setStartDrawerOpen(true) : () => void startScan()}
              >
                开始分析
              </button>
            )}
            <button
              type="button"
              className="insight-banner-ghost"
              onClick={() => void verifyFindings([])}
              disabled={!canStartVerification || openCount === 0}
              title="调用 AI 复核当前全部有效建议是否仍然成立（项目可能已被其它任务迭代修改；分析进行中也可以发起，两者共用凭据时后端会先排队等额度）"
            >
              {anyVerifying ? "正在验证…" : "验证全部建议"}
            </button>
          </div>
        </div>
      </header>

      {/* 浮层白面板：上缘压住横幅（负 margin），所有内容都住在这张卡里 */}
      <div className="insights-panel">

      {!isMobile && !running && (
        <section className="insights-pickers" aria-label="选择分析方向">
          <div className="insights-pickers-head">
            <span className="insights-pickers-title">分析设置</span>
            <button
              type="button"
              className="insights-pickers-toggle"
              onClick={() => setShowSettings((value) => !value)}
              aria-expanded={showSettings}
            >
              {showSettings ? "收起 ▴" : "展开 ▾"}
            </button>
          </div>
          {showSettings && (
            <div className="insights-pickers-body">
              <div className="insights-picker">
                <span className="insights-picker-label">分析引擎</span>
                {engineMessage ?? enginePicker}
              </div>
              <div className="insights-picker">
                <span className="insights-picker-label">聚焦主题</span>
                {themePicker}
              </div>
              <div className="insights-picker">
                <span className="insights-picker-label">查找类型</span>
                {typePicker}
              </div>
            </div>
          )}
        </section>
      )}

      {listError && (
        <section className="insights-failed" role="alert">
          <b>无法读取优化建议</b>
          <span>{listError}</span>
          <button type="button" className="secondary" onClick={() => {
            if (!listRequestPending.current) void loadInsights().catch(() => undefined);
          }}>重试读取</button>
        </section>
      )}

      {!listLoaded && !listError && !running && <section className="insights-empty" role="status">正在读取优化建议…</section>}

      {listLoaded && !listError && !hasScan && !running && (
        <section className="insights-empty">
          <p>还没有分析记录。点击「开始分析」，AI 会主动审视项目并列出值得改进的地方（只读、不改动你的代码）。</p>
        </section>
      )}

      {running && (
        <section className="insights-scan-prog" role="status">
          <div className="insights-scan-prog-top">
            {/* 环形计时（摆位 A）：填充比例 = 阶段进度，中心走秒 = now − startedAt。
                环只是装饰性读数（aria-hidden），阶段与耗时都有可读文本兜底。
                startedAt 读不到时显示 "--:--"，不猜 0。两端同源（方案 C：环形+流水线上 PC）。 */}
            <div className="insights-ring-host" aria-hidden="true">
              <div className="insights-ring" style={{ "--insights-ring-fill": `${ringFill}%` } as CSSProperties} />
              <div className="insights-ring-center">
                <b>{scanElapsedMs !== null ? formatElapsed(scanElapsedMs) : "--:--"}</b>
                <small>已耗时</small>
              </div>
            </div>
            <div className="insights-scan-prog-copy">
              <b>{latestEvent ? latestEvent.message : "正在准备分析器…"}</b>
              <small>
                阶段 {insightScanStageLabels[scanStage]}（{scanStage + 1}/{insightStageCount}）
                {scan?.startedAt ? ` · 已开始：${new Date(scan.startedAt).toLocaleString()}` : ""}
                · 项目较大时可能需要十几分钟或更久
              </small>
            </div>
          </div>
          {/* 阶段流水线：4 段与后端实际流程对应（见 insightScanStage 注释）。 */}
          <div className="insights-stages" aria-hidden="true">
            {insightScanStageLabels.map((label, index) => (
              <div key={label} className={`insights-stage${index < scanStage ? " done" : index === scanStage ? " cur" : ""}`}>
                <i>{index < scanStage ? "✓" : index + 1}</i>
                <span>{label}</span>
              </div>
            ))}
          </div>
          <div className="insights-scan-prog-foot">
            <button
              type="button"
              className="insights-scan-log-toggle"
              onClick={() => setShowScanLog((v) => !v)}
              aria-expanded={showScanLog}
            >
              {showScanLog ? "隐藏日志 ▴" : "查看日志 ▾"}
            </button>
          </div>
          {progressLog}
        </section>
      )}

      {/* 复核可与扫描同时进行：两者各有进度块，扫描进行中也要显示复核进度，
          否则用户会以为复核没在跑（正是"边扫边核"场景的关键反馈）。 */}
      {verification?.status === "running" && (() => {
        // 分段点阵：一段刻度对应一条建议（超过上限按比例压缩），done=完成段，
        // 下标 done 那段是"正在处理"。totalCount 读不到时不渲染刻度行。
        const { done: segDone, segments: segTotal } = verificationSegments(verification.processedCount, verification.totalCount);
        return (
          <section className="insights-verification-progress" role="status">
            <span className="insights-spinner" aria-hidden="true" />
            <div className="insights-verification-copy">
              <b>正在复核建议 <em>{verification.processedCount}/{verification.totalCount}</em></b>
              <small>{verification.message || "正在读取当前项目代码"}</small>
              {segTotal > 0 && (
                <span className="insights-verification-dots" aria-hidden="true">
                  {Array.from({ length: segTotal }, (_, i) => (
                    <i key={i} className={i < segDone ? "done" : i === segDone && segDone < segTotal ? "cur" : undefined} />
                  ))}
                </span>
              )}
            </div>
            <button
              type="button"
              className="insight-stop"
              disabled={busy}
              onClick={() => void cancelScan("verify")}
              title="停止本次复核，结果不会保留"
            >
              停止
            </button>
          </section>
        );
      })()}

      {verification?.status === "failed" && !anyVerifying && (
        <section className="insights-failed" role="alert">
          <b>建议复核未完成</b>
          <span>{verification.error || verification.message || "请重新验证"}</span>
        </section>
      )}

      {failed && scan?.error && (
        <section className="insights-failed" role="alert">
          <b>分析未完成</b>
          <span>{scan.error}</span>
        </section>
      )}

      {scan?.status === "cancelled" && (
        <section className="insights-failed cancelled" role="status">
          <b>分析已取消</b>
          <span>已停止本次分析，未产生新建议；可随时重新发起。</span>
        </section>
      )}

      {/* 扫描进行中同样展示既有建议列表：复核与扫描可以并行，而"验证"入口就在卡片上，
          把列表藏起来会让这次能力在实际界面上到不了手。 */}
      {hasScan && (!failed || hasStoredFindings) && (
        <>
          <div className="insights-summary">
            {/* 有效数是动作行的锚（「全部…」都作用于它）；新增/聚焦已在横幅 chip 上，不再重复。 */}
            <span>共 {openCount} 条有效建议</span>
            {suppressed > 0 && <span className="insights-suppressed">已忽略 {suppressed} 条此前报告过的建议</span>}
            {scan && scan.rejected && scan.rejected.length > 0 && (
              <button
                type="button"
                className={`insights-rejected-toggle${showRejected ? " active" : ""}`}
                onClick={() => setShowRejected((v) => !v)}
                title="查看本次分析在第 2 轮独立核实中被剔除的候选及其原因"
              >
                核实剔除 {scan.rejected.length} 条
              </button>
            )}
            <span className="insights-summary-actions">
              <button
                type="button"
                className="insight-add-all"
                onClick={() => { if (openRevision) setConfirmAddAll({ findings, count: openCount, revision: openRevision }); }}
                disabled={running || busy || addAllBusy || openCount === 0 || !openRevision}
                title="把当前全部有效建议一键添加为任务（复核中的、已有未完成任务的自动跳过）"
              >
                {addAllBusy ? "正在添加…" : "全部添加为任务"}
              </button>
              {/* 「验证全部」已上移到横幅（与「开始分析」同列）；这里保留批量与折叠区开关。 */}
              <button
                type="button"
                className={`insight-bulk-toggle${selectMode ? " active" : ""}`}
                onClick={() => (selectMode ? exitSelectMode() : setSelectMode(true))}
                disabled={!selectMode && (busy || !hasDeletable)}
                title="进入多选，批量删除建议（可勾选若干条删除，或一次清空全部有效建议）"
              >
                {selectMode ? "退出多选" : "多选"}
              </button>
              {invalidated.length > 0 && (
                <button
                  type="button"
                  className={`insight-invalidated-toggle${showInvalidated ? " active" : ""}`}
                  onClick={() => setShowInvalidated((v) => !v)}
                  title="查看经验证已失效、从有效列表隐藏的建议"
                >
                  已失效 {invalidated.length} 条
                </button>
              )}
              {dismissed.length > 0 && (
                <button
                  type="button"
                  className={`insight-dismissed-toggle${showDismissed ? " active" : ""}`}
                  onClick={() => setShowDismissed((v) => !v)}
                  title="查看已设为「不再提示」的建议（这些建议不会被后续分析再次上报）"
                >
                  已忽略 {dismissed.length} 条
                </button>
              )}
            </span>
          </div>

          {truncated && (
            <section className="insights-notice" role="status">
              有效建议共 {openCount} 条，列表仅显示最近 {findingsLimit} 条；处理掉一部分后即可看到其余。「全部添加为任务」「验证全部」「全部删除」作用于全部 {openCount} 条，不只是上面看到的这些。
            </section>
          )}
          {foldedTruncated && <section className="insights-notice" role="status">已失效或已忽略的建议内容较多，本次仅显示部分；清理部分记录后可查看其余。</section>}

          {scan && scan.rejected && scan.rejected.length > 0 && showRejected && (
            <section className="insights-rejected" aria-label="被核实剔除的候选">
              <div className="insights-rejected-head">
                <b>第 2 轮核实剔除的候选</b>
                <small>这些候选在独立核实中被判定为不成立（伪需求 / 假 bug / 项目已具备），未写入建议列表。若认为判断有误，可点「开始分析」重新分析或在编辑后自行添加。</small>
              </div>
              <ul>
                {scan.rejected.map((item, index) => (
                  <li key={`${item.title}-${index}`}>
                    <b>{item.title}</b>
                    {item.reason ? <span>{item.reason}</span> : <span className="muted">（未给出原因）</span>}
                  </li>
                ))}
              </ul>
            </section>
          )}

          {/* 选择条：一个「全选」、一句范围说明、一个已选计数、两个删除动作。
              两条删除路径的差别必须写在按钮上（选中 N 条 vs 全部有效），否则用户点了
              「全部删除」会以为它只删自己勾的那几条。 */}
          {selectMode && (
            <section className="insights-bulk" role="group" aria-label="批量删除建议">
              <label
                className="insights-bulk-select-all"
                title={filter === "all" ? "选中当前列表里的全部有效建议" : `只选中「${insightTypeLabels[filter]}」筛选出的建议`}
              >
                <input
                  type="checkbox"
                  className="insight-check"
                  checked={bulkSelection.all}
                  disabled={bulkSelection.total === 0}
                  ref={(el) => { if (el) el.indeterminate = bulkSelection.partial; }}
                  onChange={() => setSelected((prev) => toggleInsightSelectionAll(prev, visibleIds))}
                  aria-label={bulkSelection.all ? "取消选择当前列表" : "全选当前列表"}
                />
                <span>{bulkSelection.all ? "取消全选" : "全选"}</span>
              </label>
              <span className="insights-bulk-hint" data-scope={filter === "all" ? "all" : "filtered"}>
                {filter === "all"
                  ? "点卡片或复选框即可勾选；展开的「已失效 / 已忽略」也能一起勾"
                  : `筛选生效：全选只作用于「${insightTypeLabels[filter]}」下的 ${bulkSelection.total} 条`}
              </span>
              <span className="insights-bulk-count">已选 <b>{selected.size}</b> 条</span>
              <button
                type="button"
                className="danger"
                disabled={bulkDeleting || selected.size === 0}
                onClick={() => setConfirmBulkDelete("selected")}
                title="批量删除勾选的建议（硬删，无法恢复）"
              >
                {bulkDeleting && confirmBulkDelete === "selected" ? "删除中…" : `删除选中 (${selected.size})`}
              </button>
              {/* 复核进行中不给「全部删除」：它会把这批建议删掉，而复核 worker 已经按批次
                  把它们送给 agent 了 —— 那些调用既停不下来也已经花掉，进度条还会继续数到 N
                  （用户看到"复核 300/500"而列表是空的）。想立刻清空就先点复核进度块上的「停止」。
                  「删除选中」不受这条限制：它等价于逐张点卡片上的「删除」，本来就是允许的。 */}
              <button
                type="button"
                className="danger ghost"
                disabled={bulkDeleting || openCount === 0 || anyVerifying || !openRevision}
                onClick={() => {
                  if (openRevision) setConfirmBulkDelete({ revision: openRevision, count: openCount, hidden: Math.max(0, openCount - findings.length) });
                }}
                title={anyVerifying
                  ? "复核进行中：先停止复核（或等它跑完）再全部删除，否则这些建议会被白核一遍"
                  : openRevision ? "删除全部有效建议" : "无法确认完整删除范围，可用多选删除已查看的建议"}
              >
                {bulkDeleting && allDelete ? "删除中…" : "全部删除"}
              </button>
            </section>
          )}

          <div className="insights-filters" role="tablist" aria-label="按类型筛选">
            <button type="button" className={filter === "all" ? "active" : ""} onClick={() => setFilter("all")}>全部 <small>{counts.all}</small></button>
            {insightTypeOrder.map((type) => (
              <button key={type} type="button" className={filter === type ? "active" : ""} onClick={() => setFilter(type)}>
                {insightTypeLabels[type]} <small>{counts[type]}</small>
              </button>
            ))}
          </div>

          <ul className="insights-list">
            {visible.map((finding) => (
              <InsightsFindingCard
                key={finding.id}
                finding={finding}
                projectID={projectID}
                request={request}
                onChanged={refreshAfterFindingChange}
                fallbackFocus={getInsightsHeading}
                onDismissed={(next) => void setDismissedState(finding.id, next)}
                fail={fail}
                selectable={selectMode}
                selected={selected.has(finding.id)}
                onToggleSelect={() => toggleSelect(finding.id)}
                verifying={verifyInFlight.has(finding.id)}
                canVerify={canStartVerification}
                onVerify={() => void verifyFindings([finding.id])}
                onOpenFile={onOpenFile}
              />
            ))}
            {visible.length === 0 && <li className="insights-none">当前筛选下没有发现。</li>}
          </ul>

          {invalidated.length > 0 && showInvalidated && (
            <section className="insights-invalidated" aria-label="已失效建议">
              <div className="insights-invalidated-head">
                <b>已失效建议</b>
                <small>AI 复核确认这些建议在当前代码里已不成立（问题已修复 / 功能已实现 / 伪建议）。如需恢复可重新验证或删除。</small>
              </div>
              <ul className="insights-list">
                {invalidated.map((finding) => (
                  <InsightsFindingCard
                    key={finding.id}
                    finding={finding}
                    projectID={projectID}
                    request={request}
                    onChanged={refreshAfterFindingChange}
                    fallbackFocus={getInsightsHeading}
                    onDismissed={(next) => void setDismissedState(finding.id, next)}
                    fail={fail}
                    invalidated
                    selectable={selectMode}
                    selected={selected.has(finding.id)}
                    onToggleSelect={() => toggleSelect(finding.id)}
                    verifying={verifyInFlight.has(finding.id)}
                    canVerify={canStartVerification}
                    onVerify={() => void verifyFindings([finding.id])}
                    onOpenFile={onOpenFile}
                  />
                ))}
              </ul>
            </section>
          )}

          {dismissed.length > 0 && showDismissed && (
            <section className="insights-dismissed" aria-label="已忽略建议">
              <div className="insights-dismissed-head">
                <b>已设为不再提示的建议</b>
                <small>这些建议不会再出现在后续分析的结果里（分析器不会再报告同一问题）。恢复后会重新进入有效列表。</small>
              </div>
              <ul className="insights-list">
                {dismissed.map((finding) => (
                  <InsightsFindingCard
                    key={finding.id}
                    finding={finding}
                    projectID={projectID}
                    request={request}
                    onChanged={refreshAfterFindingChange}
                    fallbackFocus={getInsightsHeading}
                    onDismissed={(next) => void setDismissedState(finding.id, next)}
                    fail={fail}
                    dismissed
                    selectable={selectMode}
                    selected={selected.has(finding.id)}
                    onToggleSelect={() => toggleSelect(finding.id)}
                    verifying={verifyInFlight.has(finding.id)}
                    canVerify={canStartVerification}
                    onVerify={() => void verifyFindings([finding.id])}
                    onOpenFile={onOpenFile}
                  />
                ))}
              </ul>
            </section>
          )}
        </>
      )}
      </div>

      {confirmBulkDelete === "selected" && createPortal(
        <ConfirmDialog
          title="删除选中的建议"
          message={<>
            确定删除选中的 <b>{selected.size}</b> 条建议？删除后无法恢复，下次扫描时这些问题可能重新出现（如果它们还没被修好）。若只是想不再看到某条，用「不再提示」更好。
            {selectedFoldedCount > 0 && <>其中 {selectedFoldedCount} 条来自「已失效 / 已忽略」折叠区。</>}
          </>}
          confirmLabel={`删除 ${selected.size} 条`}
          danger
          busy={bulkDeleting}
          onConfirm={deleteSelected}
          onCancel={() => setConfirmBulkDelete(null)}
        />,
        document.body,
      )}

      {allDelete && createPortal(
        <ConfirmDialog
          title="删除全部有效建议"
          message={<>
            确定删除当前全部 <b>{allDelete.count}</b> 条有效建议？删除后无法恢复。
            {allDelete.hidden > 0 && <>其中 {allDelete.hidden} 条未在列表中显示。</>}
            {(allDelete.revision !== openRevision || anyVerifying) && <>有效建议或复核状态已变化，请关闭确认框后重新确认。</>}
          </>}
          confirmLabel="全部删除"
          danger
          busy={bulkDeleting}
          onConfirm={deleteAllOpen}
          onCancel={() => setConfirmBulkDelete(null)}
        />,
        document.body,
      )}

      {confirmAddAll && (
        <AddAllTasksDialog
          mobile={isMobile}
          findings={confirmAddAll.findings}
          openCount={confirmAddAll.count}
          busy={addAllBusy}
          onConfirm={addAllToTasks}
          onCancel={() => setConfirmAddAll(null)}
        />
      )}

      {/* S3：开始分析的底部抽屉。配置与启动合一——主题是主决策面，引擎/类型默认
          收成一行摘要（点「更改」展开），启动按钮文案随主题实时变化。
          引擎不可用（加载中 / 出错 / 无可用）时抽屉照常打开并如实说明原因，
          启动按钮禁用——比在横幅上禁用按钮更能回答"为什么点不了"。 */}
      {isMobile && startDrawerOpen && createPortal(
        <div
          className="insights-drawer-backdrop"
          role="dialog"
          aria-modal="true"
          aria-label="开始一次分析"
          onMouseDown={(event) => { drawerBackdropDown.current = event.target === event.currentTarget; }}
          onClick={(event) => { if (drawerBackdropDown.current && event.target === event.currentTarget && !busy) setStartDrawerOpen(false); }}
        >
          <section className="insights-drawer">
            <div className="insights-drawer-grab" aria-hidden="true" />
            <header className="insights-drawer-head">
              <b>开始一次分析</b>
              <small>只读 · 不改动你的代码</small>
            </header>
            <div className="insights-drawer-block">
              <span className="insights-drawer-label">聚焦主题</span>
              {themePicker}
            </div>
            <div className="insights-drawer-block">
              <span className="insights-drawer-label">分析引擎</span>
              {engineMessage ?? (drawerEngineOpen || !selectedEngineEntry ? enginePicker : (
                <div className="insights-drawer-summary">
                  <span className={`insights-agent-tile${drawerEngineLogo ? ` logo-${drawerEngineLogo}` : ""}`} aria-hidden="true">
                    {drawerEngineLogo ? <AgentLogo logo={drawerEngineLogo} size={17} /> : (
                      <svg className="insights-agent-glyph" viewBox="0 0 24 24"><path d="M12 3.5 20 8v8l-8 4.5L4 16V8l8-4.5Z" /><path d="M12 3.5V12m0 0 8-4m-8 4-8-4" /></svg>
                    )}
                  </span>
                  <span className="insights-drawer-summary-text">
                    <b>{selectedEngineEntry.name}</b>
                    <small className="insights-agent-ready"><i />就绪</small>
                  </span>
                  <button type="button" className="insights-drawer-edit" onClick={() => setDrawerEngineOpen(true)}>更改</button>
                </div>
              ))}
            </div>
            <div className="insights-drawer-block">
              <span className="insights-drawer-label">查找类型</span>
              {drawerTypesOpen ? typePicker : (
                <div className="insights-drawer-summary">
                  <span className="insights-drawer-summary-text">
                    <b>{allTypesSelected ? "全部分类" : focusTypes.map((t) => insightTypeLabels[t]).join("、")}</b>
                  </span>
                  <button type="button" className="insights-drawer-edit" onClick={() => setDrawerTypesOpen(true)}>更改</button>
                </div>
              )}
            </div>
            <button
              type="button"
              className="insights-drawer-start"
              disabled={!canStartScan}
              title={canStartScan ? undefined : "分析引擎不可用或正在检测，无法启动"}
              onClick={() => void startScan()}
            >
              {/* 不做「正在启动…」态：busy 是跨操作共享标志，别的操作进行中会误标；
                  启动请求本身很短，禁用态已足够。 */}
              {`开始分析 · ${theme === "" ? "全面" : insightThemeLabels[theme]}`}
            </button>
          </section>
        </div>,
        document.body,
      )}
    </div>
  );
}

function ActionIcon({ name }: { name: "edit" | "delete" | "task" }) {
  if (name === "edit") return <path d="m14.5 5 2-2a1.4 1.4 0 0 1 2 0l2 2a1.4 1.4 0 0 1 0 2l-9.3 9.3-3.6.6.6-3.6 9.3-9.3Z" />;
  if (name === "delete") return <path d="M5 6.5h14M9 6.5V4.5h6v2M6.5 6.5l.7 13h9.6l.7-13M10 10v6M14 10v6" />;
  return <><path d="M8.5 6.5h10M8.5 12h10M8.5 17.5h10" /><path d="m4.7 6.5.9.9 1.8-2M4.7 12l.9.9 1.8-2M4.7 17.5l.9.9 1.8-2" /></>;
}

// 添加到任务图标（清单样式）：把建议转为任务，经任务下发执行。
function AddTaskIcon() {
  return <svg className="insight-action-icon" viewBox="0 0 24 24" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round"><ActionIcon name="task" /></svg>;
}

// 验证图标（盾牌 + 勾）：卡片「验证」动作按钮。
function VerifyIcon() {
  return (
    <svg className="insight-action-icon" viewBox="0 0 24 24" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round">
      <path d="M12 3.5 5.5 6v5c0 4.2 2.6 7.6 6.5 9.5 3.9-1.9 6.5-5.3 6.5-9.5V6L12 3.5Z" />
      <path d="m9 12 2 2 4-4" />
    </svg>
  );
}

// 验证中的内联旋转小圆点（按钮/徽章复用）。
function InsightVerifySpinner() {
  return <i className="insight-verify-spin" aria-hidden="true" />;
}

// 把验证时间格式化为 MM-DD HH:MM:SS（紧凑展示）。
function formatVerifyTime(ts: string): string {
  const date = new Date(ts);
  if (Number.isNaN(date.getTime())) return "";
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${formatLogTime(ts)}`;
}

// 卡片上的验证状态徽章：仍存在 / 已失效 / 验证失败 / 验证中；未验证不渲染。
function InsightVerifyBadge({ result, note, verifiedAt }: {
  result: InsightVerificationResult;
  note?: string;
  verifiedAt?: string | null;
}) {
  if (result === "pending") {
    return <span className="insight-verify-badge pending" title="AI 正在复核此建议…"><InsightVerifySpinner />{insightVerificationLabels.pending}</span>;
  }
  if (result === "valid") {
    const when = verifiedAt ? ` · ${formatVerifyTime(verifiedAt)}` : "";
    return <span className="insight-verify-badge valid" title={note || "AI 复核确认该建议仍成立"}>✓ {insightVerificationLabels.valid}{when}</span>;
  }
  if (result === "invalid") {
    return <span className="insight-verify-badge invalid">✗ {insightVerificationLabels.invalid}</span>;
  }
  if (result === "failed") {
    return <span className="insight-verify-badge failed" title={note || "验证失败，可重试"}>✗ {insightVerificationLabels.failed}</span>;
  }
  return null;
}

export function InsightsFindingCard({ finding, projectID, request, onChanged, fallbackFocus, onDismissed, fail, invalidated = false, dismissed = false, selectable = false, selected = false, onToggleSelect, verifying = false, canVerify = true, onVerify, onOpenFile }: {
  finding: InsightFinding;
  projectID: string;
  request: Request;
  /** 传入已确认删除的建议 ID 时，先移除该条，再刷新列表。 */
  onChanged: (removedID?: string) => void;
  fallbackFocus?: () => HTMLElement | null;
  // 切换「不再提示」状态（true=设为不再提示，false=恢复）。
  onDismissed: (nextDismissed: boolean) => void;
  fail: (message: string) => void;
  invalidated?: boolean;
  dismissed?: boolean;
  // 批量删除：选择模式下卡片上出现复选框，且整卡可点（控件优先，见 isCardControl）。
  selectable?: boolean;
  selected?: boolean;
  onToggleSelect?: () => void;
  // 面板级 in-flight 标记：POST 后立即为 true，轮询拿到 pending 后仍为 true，
  // 结果落库（loadInsights 同步 verifyInFlight）后变回 false。
  verifying?: boolean;
  canVerify?: boolean;
  onVerify?: () => void;
  onOpenFile?: (path: string) => void;
}) {
  const type = normalizeInsightType(finding.type);
  const severity = normalizeInsightSeverity(finding.severity);
  const verificationResult = finding.verificationInterrupted && !verifying ? "failed" : normalizeInsightVerification(finding.verificationResult);
  const verificationNote = finding.verificationInterrupted && !verifying ? "上次复核结果未能保存，请重新验证" : finding.verificationNote;
  const isVerifying = verifying || verificationResult === "pending";
  const linkedLabel = insightLinkedTaskLabel(finding);
  const [editing, setEditing] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const [draft, setDraft] = useState({ title: finding.title, summary: finding.summary, evidence: finding.evidence ?? "", acceptanceCriteria: finding.acceptanceCriteria ?? "", severity, type });
  const editBaseline = useRef(draft);
  const [saving, setSaving] = useState(false);
  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => { mountedRef.current = false; };
  }, []);

  const beginEdit = () => {
    const current = { title: finding.title, summary: finding.summary, evidence: finding.evidence ?? "", acceptanceCriteria: finding.acceptanceCriteria ?? "", severity, type };
    editBaseline.current = current;
    setDraft(current);
    setEditing(true);
  };

  const saveEdit = async () => {
    const title = draft.title.trim();
    if (!title) {
      fail("标题不能为空");
      return;
    }
    // 未改动的字段不发送，避免把旧建议的列表预览覆盖到数据库。
    const edited = { ...draft, title, summary: draft.summary.trim(), evidence: draft.evidence.trim(), acceptanceCriteria: draft.acceptanceCriteria.trim() };
    const changed = (Object.keys(edited) as (keyof typeof edited)[]).filter((key) => edited[key] !== editBaseline.current[key].trim());
    if (changed.length === 0) {
      setEditing(false);
      return;
    }
    setSaving(true);
    try {
      await request(`/api/projects/${projectID}/insights/${finding.id}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(Object.fromEntries(changed.map((key) => [key, edited[key]]))),
      });
      setEditing(false);
      onChanged();
    } catch (cause) {
      fail(cause instanceof Error ? cause.message : "保存失败，请重试");
    } finally {
      setSaving(false);
    }
  };

  const remove = async () => {
    setSaving(true);
    try {
      await request(`/api/projects/${projectID}/insights/${finding.id}`, { method: "DELETE" });
      if (mountedRef.current) setConfirming(false);
      onChanged(finding.id);
    } catch (cause) {
      if (mountedRef.current) throw cause instanceof Error ? cause : new Error("删除失败，请重试");
    } finally {
      if (mountedRef.current) setSaving(false);
    }
  };

  // 把建议转为任务：后端在同一事务里创建任务并硬删该建议，刷新后从列表消失。
  // 转任务后仍硬删建议；扫描跳过已有未完成任务覆盖的问题，任务完成或取消后仍可
  // 重新发现尚未解决的问题。任务状态不等于修复证据，不能永久抑制该问题。
  // 同一问题已有未完成任务时后端会拒绝（409），避免反复堆重复任务。
  const addToTask = async () => {
    if (saving) return;
    setSaving(true);
    try {
      await request(`/api/projects/${projectID}/insights/${finding.id}/to-task`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      toast.success("已添加到任务");
      onChanged();
    } catch (cause) {
      if (mountedRef.current) fail(cause instanceof Error ? cause.message : "添加到任务失败，请重试");
    } finally {
      if (mountedRef.current) setSaving(false);
    }
  };

  if (editing) {
    return (
      <li className={`insight-card editing`}>
        <span className={`insight-card-type insight-type-${type}`}><TypeIcon type={type} />{insightTypeLabels[type]}</span>
        {finding.contentTruncated && <small>这条旧建议内容较长，输入框显示摘要。保存时只替换你编辑过的字段。</small>}
        <label className="insight-edit-field">
          <span>标题</span>
          <input autoFocus value={draft.title} onChange={(e) => setDraft((d) => ({ ...d, title: e.target.value }))} placeholder="一句话标题" />
        </label>
        <label className="insight-edit-field">
          <span>说明</span>
          <textarea value={draft.summary} onChange={(e) => setDraft((d) => ({ ...d, summary: e.target.value }))} rows={3} placeholder="面向用户的两三句说明" />
        </label>
        <label className="insight-edit-field insight-edit-severity">
          <span>类型</span>
          <select value={draft.type} onChange={(e) => setDraft((d) => ({ ...d, type: e.target.value as InsightType }))}>
            {insightTypeOrder.map((t) => <option key={t} value={t}>{insightTypeLabels[t]}</option>)}
          </select>
        </label>
        <label className="insight-edit-field">
          <span>分析依据</span>
          <textarea value={draft.evidence} onChange={(e) => setDraft((d) => ({ ...d, evidence: e.target.value }))} rows={3} maxLength={2000} placeholder="相关代码、影响及待验证的假设" />
        </label>
        <label className="insight-edit-field">
          <span>验收要点</span>
          <textarea value={draft.acceptanceCriteria} onChange={(e) => setDraft((d) => ({ ...d, acceptanceCriteria: e.target.value }))} rows={3} maxLength={2000} placeholder="检查步骤与预期结果" />
        </label>
        <label className="insight-edit-field insight-edit-severity">
          <span>严重度</span>
          <select value={draft.severity} onChange={(e) => setDraft((d) => ({ ...d, severity: e.target.value as InsightFinding["severity"] }))}>
            <option value="high">高</option>
            <option value="normal">普通</option>
            <option value="low">低</option>
          </select>
        </label>
        <div className="insight-card-actions">
          <button type="button" className="secondary" disabled={saving} onClick={() => setEditing(false)}>取消</button>
          <button type="button" className="primary" disabled={saving} onClick={() => void saveEdit()}>{saving ? "保存中" : "保存"}</button>
        </div>
      </li>
    );
  }

  return (
    <li
      className={`insight-card${invalidated ? " invalidated" : ""}${dismissed ? " dismissed" : ""}${selectable ? " selectable" : ""}${selectable && selected ? " selected" : ""}`}
      onClick={selectable ? (event) => { if (isCardControl(event.target)) return; onToggleSelect?.(); } : undefined}
    >
      {/* 方案F 骨架：类型色「图标章」在左，正文在右。复选框与类型徽标同一行
          （新增一个网格行会让每张卡凭空长高一行，任务看板批量管理踩过同一个坑）；
          徽标只留文字——图标已由左侧的章承担，同一事实不在卡片上画两遍。 */}
      <span className={`insight-stamp insight-type-${type}`} aria-hidden="true"><TypeIcon type={type} /></span>
      <div className="insight-card-body">
      <div className="insight-card-top">
        {selectable && (
          <input
            type="checkbox"
            className="insight-check"
            checked={selected}
            onChange={() => onToggleSelect?.()}
            aria-label={`选择「${finding.title}」`}
            title={selected ? "取消选择" : "选择此建议"}
          />
        )}
        <span className={`insight-card-type insight-type-${type}`}>{insightTypeLabels[type]}</span>
      </div>
      <b>{finding.title}</b>
      <p>{finding.summary}</p>
      {finding.contentTruncated && <small>内容较长，此处显示摘要。</small>}
      {(finding.evidence || finding.acceptanceCriteria) && (
        <details className="insight-details">
          <summary>依据与验收要点</summary>
          <dl>
            {finding.evidence && <><dt>分析依据</dt><dd>{finding.evidence}</dd></>}
            {finding.acceptanceCriteria && <><dt>验收要点</dt><dd>{finding.acceptanceCriteria}</dd></>}
          </dl>
        </details>
      )}
      {/* AI 验证的判断依据：仍存在/失效/失败的说明。失败 note 已自带失败语义，不再加前缀。 */}
      {(verificationResult === "valid" || verificationResult === "failed") && verificationNote && (
        <p className={`insight-verify-reason${verificationResult === "failed" ? " failed" : ""}`}>
          {verificationResult === "valid" ? "复核：" : ""}{verificationNote}
        </p>
      )}
      {invalidated && finding.verificationNote && (
        <p className="insight-verify-reason invalidated">失效原因：{finding.verificationNote}</p>
      )}
      <div className="insight-card-foot">
        <span className={`insight-severity insight-severity-${severity}`}>{insightSeverityLabels[severity]}</span>
        {finding.fileHint && (
          onOpenFile
            ? <button type="button" className="insight-file link" title={`打开 ${finding.fileHint}`} onClick={() => onOpenFile(finding.fileHint!)}>{finding.fileHint}</button>
            : <span className="insight-file" title={finding.fileHint}>{finding.fileHint}</span>
        )}
        {linkedLabel && <span className={`insight-linked-task${finding.linkedTaskStatus === "done" || finding.linkedTaskStatus === "cancelled" ? " terminal" : ""}`} title={finding.linkedTaskTitle || undefined}>{linkedLabel}</span>}
        <InsightVerifyBadge result={verificationResult} note={verificationNote} verifiedAt={finding.verifiedAt} />
      </div>
      <div className="insight-card-actions">
        {!dismissed && (
          <button
            type="button"
            className="insight-action"
            onClick={onVerify}
            disabled={isVerifying || saving || !canVerify}
            title="调用 AI 复核此建议在当前代码里是否仍然成立（项目可能已被其它任务迭代修改）"
          >
            {isVerifying ? <InsightVerifySpinner /> : <VerifyIcon />}
            {isVerifying ? "验证中…" : verificationResult !== "" || invalidated ? "重新验证" : "验证"}
          </button>
        )}
        {!invalidated && !dismissed && (
          <button type="button" className="insight-action" onClick={() => void addToTask()} disabled={saving || isVerifying || finding.verificationInterrupted || (!!finding.linkedTaskStatus && finding.linkedTaskStatus !== "done" && finding.linkedTaskStatus !== "cancelled")} title={finding.verificationInterrupted ? "上次复核结果未能保存，请重新验证" : linkedLabel && finding.linkedTaskStatus !== "done" && finding.linkedTaskStatus !== "cancelled" ? linkedLabel : "添加到任务，通过任务下发执行（复核中暂不可转）"}><AddTaskIcon />添加到任务</button>
        )}
        {!invalidated && (
          <button type="button" className="insight-action" onClick={beginEdit} disabled={saving} title="编辑此建议">编辑</button>
        )}
        {dismissed ? (
          <button type="button" className="insight-action" onClick={() => onDismissed(false)} disabled={saving} title="恢复此建议，让它重新进入有效列表">恢复</button>
        ) : (
          <button type="button" className="insight-action" onClick={() => onDismissed(true)} disabled={saving || isVerifying} title="不再提示：此建议移入已忽略列表，后续分析也不再上报同一问题">不再提示</button>
        )}
        <button type="button" className="insight-action danger" onClick={() => setConfirming(true)} disabled={saving} title="删除此建议">删除</button>
      </div>
      </div>
      {confirming && createPortal(
        <ConfirmDialog
          title="删除建议"
          message={<>确定删除"<b>{finding.title}</b>"？删除后无法恢复，下次扫描该问题可能再次出现。若只是不想再看到它，请改用「不再提示」。</>}
          confirmLabel="删除"
          danger
          busy={saving}
          fallbackFocus={fallbackFocus}
          onConfirm={remove}
          onCancel={() => setConfirming(false)}
        />,
        document.body,
      )}
    </li>
  );
}
