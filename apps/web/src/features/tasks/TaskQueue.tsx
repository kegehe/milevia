import { FormEvent, MouseEvent, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { Link } from "react-router-dom";
import { toast } from "sonner";
import CustomSelect from "../../components/CustomSelect";

import { anchorForSlot, botManagesTask, canOfferDispatch, canOfferReview, canRedispatch, filterQueueTasks, isSameSlot, positionForMove, priorityLabels, Priority, Request, sortQueueTasks, statusLabels, taskDisplayStatus, taskDisplayStatusClass, taskRunStatusLabel, taskRunStatusTone, Task, TaskDetail, TaskFilter, TaskRun, taskDisplayTitle, taskQueueNote } from "./task-model";
import { ConfirmDialog } from "../../components/ConfirmDialog";
import { useDocumentVisible } from "../../lib/useDocumentVisible";
import { persistTaskQuickDraft, readTaskQuickDraft } from "../../lib/task-quick-draft";
import { TaskDraftAssist } from "./TaskDraftAssist";

type DispatchedMessage = { id: string; role: "user" | "assistant"; content: string; createdAt: string };
type DispatchResult = { message: DispatchedMessage; runId: string };

const filters: { id: TaskFilter; label: string }[] = [
  { id: "active", label: "全部" },
  { id: "todo", label: "待处理" },
  { id: "running", label: "执行中" },
  { id: "awaiting_review", label: "待验收" },
];

type QueueDragData = { taskID: string; sourceIndex: number };

// dataTransfer 回退通道的数据可能来自外部或已损坏：解析失败或结构不合法时返回 null，
// 由调用方按"无有效拖拽数据"静默忽略，不让异常打断 drop 流程。
function parseQueueDragData(raw: string): QueueDragData | null {
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return null;
    const { taskID } = parsed as { taskID?: unknown };
    if (typeof taskID !== "string" || !taskID) return null;
    return parsed as QueueDragData;
  } catch {
    return null;
  }
}

// WebView2 上 dataTransfer 的自定义 MIME 数据往返不可靠（getData 常读回空），
// 拖拽目标数据改走内存：拖拽源写入、拖放目标读取。行组件彼此独立，故用模块级 ref。
const queueDragPayloadRef: { current: QueueDragData | null } = { current: null };
type PendingConfirm = { title: string; message?: React.ReactNode; confirmLabel?: string; danger?: boolean; className?: string; icon?: React.ReactNode; centered?: boolean; object?: { title: string; meta?: string }; onConfirm: () => void; onCancel: () => void } | null;
type ExecutionPolicy = "approval_required" | "full_control" | "read_only" | "workspace_write";

function policyLabel(policy?: ExecutionPolicy): string {
  if (policy === "full_control") return "完全控制";
  if (policy === "read_only") return "仅分析";
  if (policy === "workspace_write") return "项目内执行";
  return "默认权限";
}

function TaskQueueIcon() {
  return <svg className="task-queue-title-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="M5 6.5h14M5 12h14M5 17.5h14M7.5 6.5v0M7.5 12v0M7.5 17.5v0" /></svg>;
}

// 头部折叠箭头：展开态朝上（点击收起任务队列），折叠后朝下（点击展开），旋转交给 CSS。
function TaskQueueFoldIcon() {
  return <svg className="task-queue-fold-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="m6 14.5 6-6 6 6" /></svg>;
}

// 一键验收确认弹窗标题图标：对勾徽标，与待验收态的语义呼应。
function ReviewAllIcon() {
  return <svg className="review-all-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="M4.5 12.5 9.8 18 19.5 6.5" /></svg>;
}

// 下发确认弹窗标题图标：纸飞机，与队列里"下发任务"按钮的语义一致。
function DispatchIcon() {
  return <svg className="task-dispatch-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="m21 3-7.6 18-3.3-7.1L3 10.6 21 3Z" /><path d="m10.1 13.9 4.3-4.3" /></svg>;
}

function DispatchCloseIcon() {
  return <svg className="task-dispatch-close-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="m7 7 10 10M17 7 7 17" /></svg>;
}

// 详情面板工具按钮图标：编辑（铅笔）、完整详情（跳转任务页）、删除（垃圾桶）。
// 三个都是"通用工具"，统一 28×28 图标按钮形态，文字含义交给 title / aria-label。
function EditTaskIcon() {
  return <svg className="task-inline-tool-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="M4 20h3.6L19 8.6 15.4 5 4 16.4V20Z" /><path d="m14.4 6 3.6 3.6" /></svg>;
}

function OpenTaskBoardIcon() {
  return <svg className="task-inline-tool-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="M6 18 18 6" /><path d="M9 6h9v9" /></svg>;
}

function DeleteTaskIcon() {
  return <svg className="task-inline-tool-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="M4 7h16" /><path d="M9.5 7V4.5h5V7" /><path d="m6.5 7 1 13h9l1-13" /></svg>;
}

function CloseIcon() {
  return <svg className="task-inline-close-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="m7 7 10 10M17 7 7 17" /></svg>;
}

export function TaskQueue({ projectID, conversationID, permissionMode, request, fail, dispatchDisabled = false, onDispatched, openBoard, collapsed = false, onToggleCollapsed, onExpandCollapsed }: { projectID: string; conversationID: string; permissionMode?: ExecutionPolicy; request: Request; fail: (message: string) => void; dispatchDisabled?: boolean; onDispatched: (message: DispatchedMessage, runID: string) => void; openBoard: (taskID?: string) => void; collapsed?: boolean; onToggleCollapsed?: () => void; onExpandCollapsed?: () => void }) {
  const [tasks, setTasks] = useState<Task[]>([]);
  const [filter, setFilter] = useState<TaskFilter>("active");
  const [query, setQuery] = useState("");
  const [confirmingTaskID, setConfirmingTaskID] = useState<string | null>(null);
  const [detail, setDetail] = useState<TaskDetail | null>(null);
  const [loadingDetail, setLoadingDetail] = useState(false);
  const [dispatching, setDispatching] = useState(false);
  const [mobileOpen, setMobileOpen] = useState(false);
  const [quickCreateOpen, setQuickCreateOpen] = useState(() => Boolean(readTaskQuickDraft(projectID)));
  const [quickDescription, setQuickDescription] = useState(() => readTaskQuickDraft(projectID));
  const [quickCreating, setQuickCreating] = useState(false);
  const [draftPending, setDraftPending] = useState(false);
  const [draftHold, setDraftHold] = useState(false);
  const onDraftState = useCallback((state: { pending: boolean; holdSubmit: boolean }) => {
    setDraftPending(state.pending);
    setDraftHold(state.holdSubmit);
  }, []);
  const [reviewNote, setReviewNote] = useState("");
  const [reviewingTaskID, setReviewingTaskID] = useState<string | null>(null);
  const [reviewSubmitting, setReviewSubmitting] = useState(false);
  const [redispatchingTaskID, setRedispatchingTaskID] = useState<string | null>(null);
  const [approvingAll, setApprovingAll] = useState(false);
  const [inlineDetailID, setInlineDetailID] = useState<string | null>(null);
  const [inlineEditRequestedID, setInlineEditRequestedID] = useState<string | null>(null);
  const [inlineEditingID, setInlineEditingID] = useState<string | null>(null);
  const [inlineDetail, setInlineDetail] = useState<TaskDetail | null>(null);
  const [inlineDetailLoading, setInlineDetailLoading] = useState(false);
  const [inlineBusy, setInlineBusy] = useState("");
  const [pendingConfirm, setPendingConfirm] = useState<PendingConfirm>(null);
  const [deletingTask, setDeletingTask] = useState(false);
  const searchRef = useRef<HTMLInputElement>(null);
  const queueToggleRef = useRef<HTMLButtonElement>(null);
  const confirmationRequest = useRef(0);
  const inlineRequest = useRef(0);
  const redispatchRequest = useRef(0);
  const reviewAllRequest = useRef(0);
  const tasksRequestVersion = useRef(0);
  const pinLockRef = useRef(false);
  const mountedRef = useRef(true);
  const conversationIDRef = useRef(conversationID);
  conversationIDRef.current = conversationID;
  // 页面可见性：任务队列挂在对话页侧栏上，窗口最小化/切到后台时不该继续空跑轮询。
  const documentVisible = useDocumentVisible();
  const prevVisibleRef = useRef(documentVisible);

  useEffect(() => {
    mountedRef.current = true;
    return () => { mountedRef.current = false; };
  }, []);

  useEffect(() => {
    confirmationRequest.current++;
    inlineRequest.current++;
    redispatchRequest.current++;
    setConfirmingTaskID(null);
    setDetail(null);
    setLoadingDetail(false);
    setDispatching(false);
    setRedispatchingTaskID(null);
    setApprovingAll(false);
    setInlineDetailID(null);
    setInlineEditRequestedID(null);
    setInlineEditingID(null);
    setInlineDetail(null);
    setInlineDetailLoading(false);
    setInlineBusy("");
  }, [conversationID]);

  // 快速创建框是侧栏组件的一部分，切换到项目其它页面时组件会卸载；
  // 用项目级草稿保存输入，回来时恢复未提交内容。
  useEffect(() => {
    const draft = readTaskQuickDraft(projectID);
    setQuickDescription(draft);
    setQuickCreateOpen(Boolean(draft));
  }, [projectID]);

  const updateQuickDescription = (text: string) => {
    setQuickDescription(text);
    persistTaskQuickDraft(projectID, text);
  };

  const loadTasks = useCallback(async () => {
    const requestVersion = ++tasksRequestVersion.current;
    const next = await request<Task[]>(`/api/projects/${projectID}/tasks`);
    if (mountedRef.current && requestVersion === tasksRequestVersion.current) setTasks(next);
    return next;
  }, [projectID, request]);

  const refreshAfterDelete = (taskID: string) => {
    setTasks((current) => current.filter((task) => task.id !== taskID));
    const refresh = loadTasks();
    const requestVersion = tasksRequestVersion.current;
    void refresh.catch((cause) => {
      if (mountedRef.current && requestVersion === tasksRequestVersion.current) {
        fail(cause instanceof Error ? cause.message : "无法刷新任务队列");
      }
    });
  };

  useEffect(() => { void loadTasks().catch((cause) => { if (mountedRef.current) fail(cause instanceof Error ? cause.message : "无法加载任务队列"); }); }, [fail, loadTasks]);
  // 兜底轮询：仅页面可见时每 10s 拉一次；不可见时停掉，只在「不可见 → 可见」那一跳补拉
  // 一次（否则窗口在后台放久了，切回来看到的还是旧队列，要再等一个周期）。
  useEffect(() => {
    const becameVisible = documentVisible && !prevVisibleRef.current;
    prevVisibleRef.current = documentVisible;
    if (!documentVisible) return;
    if (becameVisible) void loadTasks().catch(() => undefined);
    const interval = window.setInterval(() => { void loadTasks().catch(() => undefined); }, 10_000);
    return () => window.clearInterval(interval);
  }, [documentVisible, loadTasks]);

  const queueTasks = useMemo(() => {
    const term = query.trim().toLowerCase();
    const filtered = term ? tasks.filter((task) => task.title.toLowerCase().includes(term) || task.description.toLowerCase().includes(term)) : tasks;
    return sortQueueTasks(filterQueueTasks(filtered, filter));
  }, [filter, query, tasks]);
  const taskCounts = useMemo(() => Object.fromEntries(filters.map((item) => [item.id, filterQueueTasks(tasks, item.id).length])) as Record<TaskFilter, number>, [tasks]);
  const manualReviewCount = tasks.filter(canOfferReview).length;
  const confirmingTask = tasks.find((task) => task.id === confirmingTaskID);

  const closeConfirmation = () => {
    if (dispatching) return;
    confirmationRequest.current++;
    setConfirmingTaskID(null);
    setDetail(null);
    setLoadingDetail(false);
  };

  const openConfirmation = async (event: MouseEvent<HTMLButtonElement>, taskID: string) => {
    event.stopPropagation();
    if (dispatchDisabled) return;
    const requestID = ++confirmationRequest.current;
    setConfirmingTaskID(taskID);
    setDetail(null);
    setLoadingDetail(true);
    try {
      const next = await request<TaskDetail>(`/api/tasks/${taskID}`);
      if (confirmationRequest.current === requestID && mountedRef.current) setDetail(next);
    } catch (cause) {
      if (confirmationRequest.current === requestID && mountedRef.current) {
        fail(cause instanceof Error ? cause.message : "无法检查任务下发条件");
        setConfirmingTaskID(null);
      }
    } finally {
      if (confirmationRequest.current === requestID && mountedRef.current) setLoadingDetail(false);
    }
  };

  const openInlineDetail = async (taskID: string, edit = false) => {
    const requestID = ++inlineRequest.current;
    setInlineDetailID(taskID);
    setInlineEditRequestedID(edit ? taskID : null);
    setInlineEditingID(null);
    setInlineDetail(null);
    setInlineDetailLoading(true);
    setInlineBusy("");
    // 内联详情已含完整的验收操作：打开详情时收起行内验收面板，避免两套验收 UI 并存。
    if (reviewingTaskID === taskID) { setReviewingTaskID(null); setReviewNote(""); }
    try {
      const next = await request<TaskDetail>(`/api/tasks/${taskID}`);
      if (inlineRequest.current === requestID && mountedRef.current) setInlineDetail(next);
    } catch (cause) {
      if (inlineRequest.current === requestID && mountedRef.current) fail(cause instanceof Error ? cause.message : "无法加载任务详情");
    } finally {
      if (inlineRequest.current === requestID && mountedRef.current) setInlineDetailLoading(false);
    }
  };

  const closeInlineDetail = () => {
    inlineRequest.current++;
    setInlineDetailID(null);
    setInlineEditRequestedID(null);
    setInlineEditingID(null);
    setInlineDetail(null);
    setInlineDetailLoading(false);
    setInlineBusy("");
  };

  // Read-only details close when the pointer moves outside the detail panel; editing stays open.
  useEffect(() => {
    if (!inlineDetailID || inlineEditingID === inlineDetailID) return;
    const handleOutsidePointerDown = (event: PointerEvent) => {
      const target = event.target;
      if (!(target instanceof Element)) return;
      if (target.closest(".task-inline-detail, .confirm-dialog-backdrop")) return;
      closeInlineDetail();
    };
    document.addEventListener("pointerdown", handleOutsidePointerDown, true);
    return () => document.removeEventListener("pointerdown", handleOutsidePointerDown, true);
  }, [inlineDetailID, inlineEditingID]);

  const inlineDispatch = async () => {
    if (dispatchDisabled || !conversationID || !inlineDetail || !inlineDetail.canDispatch) return;
    if (!mountedRef.current) return;
    if (inlineDetail.reviewNote) {
      setConfirmingTaskID(inlineDetail.id);
      setDetail(inlineDetail);
      closeInlineDetail();
      return;
    }
    const requestID = inlineRequest.current;
    const dispatchConversationID = conversationID;
    setInlineBusy("dispatch");
    try {
      const result = await request<DispatchResult>(`/api/tasks/${inlineDetail.id}/dispatch`, { method: "POST", body: JSON.stringify({ conversationId: dispatchConversationID, expectedDescription: inlineDetail.description }) });
      if (inlineRequest.current !== requestID || conversationIDRef.current !== dispatchConversationID || !mountedRef.current) return;
      onDispatched(result.message, result.runId);
      closeInlineDetail();
      await loadTasks();
    } catch (cause) {
      if (inlineRequest.current !== requestID || conversationIDRef.current !== dispatchConversationID || !mountedRef.current) return;
      fail(cause instanceof Error ? cause.message : "无法下发任务");
      void loadTasks().catch(() => undefined);
    } finally {
      if (inlineRequest.current === requestID && mountedRef.current) setInlineBusy("");
    }
  };

  const inlineTransition = async (action: "reopen" | "stop") => {
    if (!inlineDetail) return;
    if (!mountedRef.current) return;
    const taskID = inlineDetail.id;
    const requestID = ++inlineRequest.current;
    setInlineBusy(action);
    try {
      await request(`/api/tasks/${taskID}/${action}`, { method: "POST", body: "{}" });
      if (!mountedRef.current || inlineRequest.current !== requestID) return;
      const next = await request<TaskDetail>(`/api/tasks/${taskID}`);
      if (!mountedRef.current || inlineRequest.current !== requestID) return;
      setInlineDetail(next);
      await loadTasks();
    } catch (cause) { if (mountedRef.current && inlineRequest.current === requestID) fail(cause instanceof Error ? cause.message : "无法更新任务"); }
    finally { if (mountedRef.current && inlineRequest.current === requestID) setInlineBusy(""); }
  };

  const inlineDelete = () => {
    if (!inlineDetail) return;
    setPendingConfirm({
      title: "删除任务？",
      centered: true,
      danger: true,
      confirmLabel: "删除",
      object: { title: taskDisplayTitle(inlineDetail), meta: deleteObjectMeta(inlineDetail.runs.length, inlineDetail.lastRun) },
      onConfirm: () => void (async () => {
        if (!mountedRef.current) return;
        const taskID = inlineDetail.id;
        const requestID = ++inlineRequest.current;
        setDeletingTask(true);
        setInlineBusy("delete");
        try {
          await request(`/api/tasks/${taskID}`, { method: "DELETE" });
          if (!mountedRef.current || inlineRequest.current !== requestID) return;
          closeInlineDetail();
          refreshAfterDelete(taskID);
        } catch (cause) { if (mountedRef.current && inlineRequest.current === requestID) fail(cause instanceof Error ? cause.message : "无法删除任务"); }
        finally {
          if (mountedRef.current) {
            if (inlineRequest.current === requestID) setInlineBusy("");
            setDeletingTask(false);
            setPendingConfirm(null);
          }
        }
      })(),
      onCancel: () => { if (mountedRef.current) setPendingConfirm(null); },
    });
  };

  // 任务列表行的快速删除：不依赖打开内联详情，直接用列表里的任务快照弹确认框。
  const deleteTask = (task: Task) => {
    if (!mountedRef.current) return;
    setPendingConfirm({
      title: "删除任务？",
      centered: true,
      danger: true,
      confirmLabel: "删除",
      object: { title: taskDisplayTitle(task), meta: deleteObjectMeta(undefined, task.lastRun) },
      onConfirm: () => void (async () => {
        if (!mountedRef.current) return;
        const taskID = task.id;
        setDeletingTask(true);
        try {
          await request(`/api/tasks/${taskID}`, { method: "DELETE" });
          if (!mountedRef.current) return;
          // 行删除可能发生在内联详情或内联验收打开时：一并关闭，避免残留指向已删任务的界面。
          if (inlineDetailID === taskID) closeInlineDetail();
          if (reviewingTaskID === taskID) { setReviewingTaskID(null); setReviewNote(""); }
          refreshAfterDelete(taskID);
        } catch (cause) { if (mountedRef.current) fail(cause instanceof Error ? cause.message : "无法删除任务"); }
        finally {
          if (mountedRef.current) {
            setDeletingTask(false);
            setPendingConfirm(null);
          }
        }
      })(),
      onCancel: () => { if (mountedRef.current) setPendingConfirm(null); },
    });
  };

  const inlineEdit = async (patch: { description: string; priority: Priority }): Promise<{ ok: boolean; message?: string }> => {
    if (!inlineDetail) return { ok: false };
    if (!mountedRef.current) return { ok: false };
    const taskID = inlineDetail.id;
    // 不传 position：后端 Position 为指针，nil 时保留原值，避免用可能过期的 inlineDetail 快照
    // 覆盖拖拽后的最新排序位（详情面板打开期间任务仍可被拖拽重排）。
    const requestID = ++inlineRequest.current;
    setInlineBusy("edit");
    try {
      const expected = { description: inlineDetail.description, priority: inlineDetail.priority };
      await request(`/api/tasks/${taskID}`, { method: "PATCH", body: JSON.stringify({ ...patch, expected }) });
      if (!mountedRef.current || inlineRequest.current !== requestID) return { ok: false };
      const next = await request<TaskDetail>(`/api/tasks/${taskID}`);
      if (!mountedRef.current || inlineRequest.current !== requestID) return { ok: false };
      setInlineDetail(next);
      // 列表刷新失败不影响保存结果：PATCH 已成功，队列留给下一次轮询（10s）收敛即可，
      // 否则会把一次成功保存误报成"保存失败"。
      void loadTasks().catch(() => undefined);
      return { ok: true };
    } catch (cause) {
      // 保存失败不弹全局错误横幅（远离编辑表单，容易被忽略/遮挡队列头部），
      // 而是把错误消息原样返回，由内联编辑表单紧贴保存按钮展示。
      if (mountedRef.current && inlineRequest.current === requestID) return { ok: false, message: cause instanceof Error ? cause.message : "无法保存任务" };
      return { ok: false };
    } finally { if (mountedRef.current && inlineRequest.current === requestID) setInlineBusy(""); }
  };

  const inlineReview = async (action: "accept" | "request_changes", note: string) => {
    if (!inlineDetail) return;
    if (action === "request_changes" && !note.trim()) { fail("请填写需要修改的原因"); return; }
    const taskID = inlineDetail.id;
    const requestID = ++inlineRequest.current;
    try {
      await request(`/api/tasks/${taskID}/review`, { method: "POST", body: JSON.stringify({ action, note: action === "accept" ? "" : note }) });
      if (!mountedRef.current || inlineRequest.current !== requestID) return;
      const next = await request<TaskDetail>(`/api/tasks/${taskID}`);
      if (!mountedRef.current || inlineRequest.current !== requestID) return;
      setInlineDetail(next);
      await loadTasks();
    } catch (cause) { if (mountedRef.current && inlineRequest.current === requestID) fail(cause instanceof Error ? cause.message : "无法提交验收"); }
  };

  const dispatch = async (reviewNote?: string) => {
    if (dispatchDisabled || !conversationID || !detail || detail.id !== confirmingTaskID || !detail.canDispatch) return;
    if (!mountedRef.current) return;
    const dispatchConversationID = conversationID;
    const requestID = ++confirmationRequest.current;
    setDispatching(true);
    try {
      const result = await request<DispatchResult>(`/api/tasks/${detail.id}/dispatch`, { method: "POST", body: JSON.stringify({ conversationId: dispatchConversationID, expectedDescription: detail.description, reviewNote }) });
      if (confirmationRequest.current !== requestID || conversationIDRef.current !== dispatchConversationID || !mountedRef.current) return;
      onDispatched(result.message, result.runId);
      setConfirmingTaskID(null);
      setDetail(null);
      await loadTasks();
    } catch (cause) {
      if (confirmationRequest.current === requestID && conversationIDRef.current === dispatchConversationID && mountedRef.current) {
        fail(cause instanceof Error ? cause.message : "无法下发任务");
        void loadTasks().catch(() => undefined);
      }
    } finally {
      if (confirmationRequest.current === requestID && mountedRef.current) setDispatching(false);
    }
  };

  const confirmTransition = () => {
    setPendingConfirm({
      title: "重新打开",
      message: "确认重新打开该任务？",
      onConfirm: () => { if (mountedRef.current) { setPendingConfirm(null); void inlineTransition("reopen"); } },
      onCancel: () => { if (mountedRef.current) setPendingConfirm(null); },
    });
  };

  const submitReview = async (taskID: string, action: "accept" | "request_changes") => {
    if (reviewSubmitting) return;
    if (action === "request_changes" && !reviewNote.trim()) { fail("请填写需要修改的原因"); return; }
    if (!mountedRef.current) return;
    setReviewSubmitting(true);
    try {
      await request(`/api/tasks/${taskID}/review`, { method: "POST", body: JSON.stringify({ action, note: action === "accept" ? "" : reviewNote }) });
      if (!mountedRef.current) return;
      setReviewingTaskID(null);
      setReviewNote("");
      await loadTasks();
    } catch (cause) {
      if (mountedRef.current) fail(cause instanceof Error ? cause.message : "无法提交验收");
    } finally {
      if (mountedRef.current) setReviewSubmitting(false);
    }
  };

  const redispatchTask = async (event: MouseEvent<HTMLButtonElement>, taskID: string) => {
    event.stopPropagation();
    if (dispatchDisabled || !conversationID) return;
    if (!mountedRef.current) return;
    const task = tasks.find((item) => item.id === taskID);
    if (!task) return;
    if (task.status === "action_required") return openConfirmation(event, taskID);
    const dispatchConversationID = conversationID;
    const requestID = ++redispatchRequest.current;
    setRedispatchingTaskID(taskID);
    try {
      const result = await request<DispatchResult>(`/api/tasks/${taskID}/dispatch`, { method: "POST", body: JSON.stringify({ conversationId: dispatchConversationID, expectedDescription: task.description }) });
      if (redispatchRequest.current !== requestID || conversationIDRef.current !== dispatchConversationID || !mountedRef.current) return;
      onDispatched(result.message, result.runId);
      // 重新下发后任务进入执行态：关闭可能指向待验收快照的内联详情/验收面板，
      // 避免残留按钮对已运行任务发出 409。
      if (inlineDetailID === taskID) closeInlineDetail();
      if (reviewingTaskID === taskID) { setReviewingTaskID(null); setReviewNote(""); }
      await loadTasks();
    } catch (cause) {
      if (redispatchRequest.current === requestID && conversationIDRef.current === dispatchConversationID && mountedRef.current) fail(cause instanceof Error ? cause.message : "无法重新下发任务");
    } finally {
      if (redispatchRequest.current === requestID && mountedRef.current) setRedispatchingTaskID(null);
    }
  };

  const handleQueueDrop = async (taskID: string, targetIndex: number) => {
    const task = tasks.find((t) => t.id === taskID);
    if (!task) return;
    // 锚点规则见 anchorForSlot：取「落点上一行 + after」（贴头则取首行 + before）。
    const target = anchorForSlot(queueTasks, targetIndex);
    if (!target || target.anchorID === taskID) return;
    if (!mountedRef.current) return;
    try {
      // position 必须按**服务端最新列表**算：本地 tasks 最长可能落后一个轮询周期
      // （另一个视图/另一台设备刚重排过），用过期快照算出来的位置会与真实顺序错位——
      // 用户看到的就是"我拖到这里，它却落在别处"。锚点仍然取自用户拖拽时看到的那一行，
      // 所以"放到这一行之前/之后"的意图被完整保留。
      const latest = await loadTasks();
      if (!mountedRef.current) return;
      // 已经是这个位置（"拖到自己正下方"等无效手势）且没有置顶要解除：真正无操作，不写，
      // 免得把间隙越挤越小。注意置顶任务即使位置没变也必须写——否则置顶没被解除，
      // 界面依旧把它渲染在最前，"拖到别处"看起来毫无变化。
      const sameSlot = isSameSlot(latest, taskID, target.anchorID, target.placement);
      const unpin = Boolean(task.pinned);
      if (sameSlot && !unpin) return;
      let position: number | null = null;
      if (!sameSlot) {
        position = positionForMove(latest, taskID, target.anchorID, target.placement);
        // 算不出安全落点（锚点已被删／历史数据里有重复 position）：列表刚拉过已是新的，
        // 不改服务端数据，提示用户重试即可。
        if (position === null) {
          fail("任务顺序数据异常，已重新同步，请再试一次");
          return;
        }
      }
      // 拖动置顶任务时同时解除置顶（拖拽本身就是"把它放到这里"的新意图；置顶也可由
      // 「取消置顶」按钮单独解除，那里不改 position）。后端 Position/Pinned 都是指针，
      // 不带该字段即保留原值，所以只在需要时才放进去。
      const body: Record<string, unknown> = {};
      if (position !== null) body.position = position;
      if (unpin) body.pinned = false;
      await request(`/api/tasks/${task.id}`, { method: "PATCH", body: JSON.stringify(body) });
      if (!mountedRef.current) return;
      await loadTasks();
    } catch (cause) { if (mountedRef.current) fail(cause instanceof Error ? cause.message : "无法调整任务顺序"); }
  };

  const confirmReviewAll = () => {
    const count = manualReviewCount;
    if (count === 0 || approvingAll) return;
    setPendingConfirm({
      title: "一键验收",
      confirmLabel: "确认验收",
      className: "review-all-dialog",
      icon: <ReviewAllIcon />,
      message: <>将验收当前项目 <b className="review-all-count">{count}</b> 个人工待验收任务，标记为完成。</>,
      onConfirm: () => void (async () => {
        if (!mountedRef.current) return;
        // 批量验收使用独立请求令牌，避免与单任务确认（confirmationRequest）相互串扰。
        const requestID = ++reviewAllRequest.current;
        setPendingConfirm(null);
        setApprovingAll(true);
        try {
          const result = await request<{ accepted: number; skipped: number; total: number }>(`/api/projects/${projectID}/tasks/review-all`, { method: "POST", body: "{}" });
          if (reviewAllRequest.current !== requestID || !mountedRef.current) return;
          if (result.skipped > 0) toast.success(`已验收 ${result.accepted} 个任务，${result.skipped} 个已跳过`);
          else if (result.total > 0) toast.success(`已验收 ${result.accepted} 个任务`);
        } catch (cause) {
          if (reviewAllRequest.current === requestID && mountedRef.current) fail(cause instanceof Error ? cause.message : "一键验收失败");
        } finally {
          if (reviewAllRequest.current === requestID && mountedRef.current) setApprovingAll(false);
          void loadTasks().catch(() => undefined);
        }
      })(),
      onCancel: () => { if (mountedRef.current) setPendingConfirm(null); },
    });
  };

  const setPinned = async (taskID: string, pinned: boolean) => {
    if (pinLockRef.current || !mountedRef.current) return;
    const task = tasks.find((t) => t.id === taskID);
    if (!task) return;
    pinLockRef.current = true;
    // 置顶只切换 pinned 标记，不改 position：pinned 优先排序会让它稳居第一，
    // 而保留原 position 使取消置顶时自然回到原位，也避免 position 反复减一负向漂移。
    // 【勿改】这里**不能**回传 t.position：tasks 快照最多可能过期 10s（轮询周期），
    // 期间别的端（手机远程页）拖拽改过的位置会被这个旧值覆盖回去。后端 Position 是指针，
    // 不带该字段就会保留原值，所以"不改 position"必须靠不带，而不是靠回传旧值。
    const patch = (pinned: boolean) => JSON.stringify({ pinned });
    try {
      if (pinned) {
        // 单置顶：点谁谁到第一个，同时取消其它任务原来的置顶。
        await request(`/api/tasks/${task.id}`, { method: "PATCH", body: patch(true) });
        const others = tasks.filter((t) => t.pinned && t.id !== taskID);
        for (const other of others) {
          await request(`/api/tasks/${other.id}`, { method: "PATCH", body: patch(false) });
        }
      } else {
        await request(`/api/tasks/${task.id}`, { method: "PATCH", body: patch(false) });
      }
      if (!mountedRef.current) return;
      await loadTasks();
    } catch (cause) { if (mountedRef.current) fail(cause instanceof Error ? cause.message : "无法置顶任务"); }
    finally { pinLockRef.current = false; }
  };

  const quickCreate = async (event: FormEvent) => {
    event.preventDefault();
    if (!quickDescription.trim() || quickCreating || draftHold) return;
    if (!mountedRef.current) return;
    setQuickCreating(true);
    try {
      // position: 0 是服务端约定的"追加到队列末尾"哨兵值：服务端会把它改写成
      // max(position)+1（见 control-server task.go createTask），所以新建任务恒在队列最后。
      await request<Task>(`/api/projects/${projectID}/tasks`, { method: "POST", body: JSON.stringify({ description: quickDescription.trim(), priority: "normal", position: 0 }) });
      // 请求成功即代表任务已经创建；即使用户在请求期间切换页面，也不能把旧草稿恢复成重复任务。
      persistTaskQuickDraft(projectID, "");
      if (!mountedRef.current) return;
      setQuickDescription("");
      setQuickCreateOpen(false);
      await loadTasks();
    } catch (cause) {
      if (mountedRef.current) fail(cause instanceof Error ? cause.message : "无法创建任务");
    } finally {
      if (mountedRef.current) setQuickCreating(false);
    }
  };

  const closeQuickCreate = () => {
    if (quickCreating) return;
    setQuickCreateOpen(false);
    setQuickDescription("");
    persistTaskQuickDraft(projectID, "");
  };

  const onDraftCreated = useCallback(async () => {
    persistTaskQuickDraft(projectID, "");
    setQuickDescription("");
    setQuickCreateOpen(false);
    await loadTasks();
  }, [loadTasks, projectID]);

  return <div className={`task-queue ${mobileOpen ? "mobile-open" : ""}`}>
    {/* 方案 A2 折叠把手：宽屏栏折叠后渲染贴顶悬浮胶囊；非折叠分支保留移动端抽屉按钮。
        徽标只在有活动任务时渲染（修掉旧版空圆点），active>0 时加 running 类驱动呼吸灯。 */}
    {collapsed
      ? <button ref={queueToggleRef} type="button" className={`task-rail-handle${taskCounts.active > 0 ? " running" : ""}`} aria-expanded={false} title="展开任务队列" aria-label="展开任务队列" onClick={() => (onExpandCollapsed ?? onToggleCollapsed)?.()}>{taskCounts.active > 0 && <b className="task-rail-badge">{taskCounts.active}</b>}<span>任务</span></button>
      : <button ref={queueToggleRef} type="button" className="task-queue-mobile-toggle" aria-expanded={mobileOpen} onClick={() => setMobileOpen((open) => !open)}>任务 <b>{taskCounts.active}</b></button>}
    <div className="task-queue-panel">
      <header className="task-queue-head"><div><TaskQueueIcon /><span>任务队列</span><b>{taskCounts.active}</b></div><div className="task-queue-head-actions">{manualReviewCount > 0 && <button type="button" className="task-queue-review-all" disabled={approvingAll} title="一键验收人工待验收任务" aria-label="一键验收人工待验收任务" onClick={confirmReviewAll}>{approvingAll ? "验收中" : "一键验收"}{!approvingAll && <b>{manualReviewCount}</b>}</button>}<button type="button" className="task-queue-add" title="快速创建任务" aria-label="快速创建任务" onClick={() => setQuickCreateOpen(true)}>+</button><button type="button" className="task-queue-all" onClick={() => openBoard()}>查看全部</button><button type="button" className="task-queue-fold" title={collapsed ? "展开任务队列" : "收起任务队列"} aria-label={collapsed ? "展开任务队列" : "收起任务队列"} aria-expanded={!collapsed} onClick={() => onToggleCollapsed?.()}><TaskQueueFoldIcon /></button></div></header>
      {quickCreateOpen && <TaskDraftAssist projectID={projectID} text={quickDescription} request={request} disabled={quickCreating} onUseDescription={updateQuickDescription} onCreated={onDraftCreated} onState={onDraftState} fail={fail}>{(controls) => <form className="task-queue-quick-create" onSubmit={(event) => void quickCreate(event)}><textarea autoFocus required maxLength={12000} rows={2} value={quickDescription} disabled={quickCreating || draftPending} onChange={(event) => updateQuickDescription(event.target.value)} onKeyDown={(event) => { if (event.key === "Enter" && !event.ctrlKey && !event.shiftKey) { event.preventDefault(); if (draftHold || quickCreating) return; const form = event.currentTarget.form; if (form) form.requestSubmit(); } }} placeholder="输入任务说明，回车快速创建…" />{controls.panel}<div className="task-queue-quick-create-actions">{controls.button}<button type="button" className="secondary" disabled={quickCreating} onClick={closeQuickCreate}>取消</button><button type="submit" className="primary" disabled={!quickDescription.trim() || quickCreating || draftHold}>{quickCreating ? "创建中" : "创建"}</button></div></form>}</TaskDraftAssist>}
      <div className="task-queue-search"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="M11 4a7 7 0 1 0 0 14 7 7 0 0 0 0-14Z" /><path d="m16 16 4 4" /></svg><input ref={searchRef} type="search" value={query} placeholder="搜索任务…" aria-label="搜索任务" onChange={(event) => setQuery(event.target.value)} /></div>
      <nav className="task-queue-filters" aria-label="任务筛选">{filters.map((item) => <button type="button" key={item.id} className={filter === item.id ? "active" : ""} aria-pressed={filter === item.id} onClick={() => setFilter(item.id)}>{item.label}<span>{taskCounts[item.id]}</span></button>)}</nav>
      <div className="task-queue-list">{queueTasks.length === 0 ? <p className="task-queue-empty">当前筛选没有任务。</p> : queueTasks.map((task, index) => <TaskQueueRow key={task.id} task={task} index={index} open={(edit = false) => void openInlineDetail(task.id, edit)} confirm={openConfirmation} redispatch={redispatchTask} redispatching={redispatchingTaskID === task.id} dispatchDisabled={dispatchDisabled} openReview={(taskID) => { setReviewingTaskID(taskID); setReviewNote(""); }} closeReview={() => { setReviewingTaskID(null); setReviewNote(""); }} reviewingTaskID={reviewingTaskID} reviewNote={reviewNote} setReviewNote={setReviewNote} reviewSubmitting={reviewSubmitting} submitReview={submitReview} onDrop={handleQueueDrop} setInlineEditingID={setInlineEditingID}
        inlineDetailID={inlineDetailID}
        inlineDetail={inlineDetail}
        inlineEditRequestedID={inlineEditRequestedID}
        inlineDetailLoading={inlineDetailLoading}
        inlineBusy={inlineBusy}
        closeInlineDetail={closeInlineDetail}
        inlineDispatch={inlineDispatch}
        inlineTransition={inlineTransition}
        inlineDelete={inlineDelete}
        deleteTask={deleteTask}
        inlineEdit={inlineEdit}
        inlineReview={inlineReview}
        openBoard={openBoard}
        confirmTransition={confirmTransition}
        setPinned={setPinned}
      />)}</div>
    </div>
    {confirmingTask && createPortal(<DispatchConfirmation task={confirmingTask} detail={detail} loading={loadingDetail} dispatching={dispatching} dispatchDisabled={dispatchDisabled} permissionMode={permissionMode} close={closeConfirmation} openBoard={() => openBoard(confirmingTask.id)} dispatch={dispatch} />, document.body)}
    {pendingConfirm && createPortal(<ConfirmDialog title={pendingConfirm.title} message={pendingConfirm.message} confirmLabel={pendingConfirm.confirmLabel} danger={pendingConfirm.danger} busy={deletingTask} busyLabel="删除中" centered={pendingConfirm.centered} object={pendingConfirm.object} className={pendingConfirm.className} icon={pendingConfirm.icon} fallbackFocus={() => searchRef.current?.getClientRects().length ? searchRef.current : queueToggleRef.current} onConfirm={pendingConfirm.onConfirm} onCancel={pendingConfirm.onCancel} />, document.body)}
  </div>;
}

function TaskQueueRow({ task, index, open, confirm, redispatch, redispatching, dispatchDisabled, openReview, closeReview, reviewingTaskID, reviewNote, setReviewNote, reviewSubmitting, submitReview, onDrop, setInlineEditingID, inlineDetailID, inlineDetail, inlineEditRequestedID, inlineDetailLoading, inlineBusy, closeInlineDetail, inlineDispatch, inlineTransition, inlineDelete, deleteTask, inlineEdit, inlineReview, openBoard, confirmTransition, setPinned }: { task: Task; index: number; open: (edit?: boolean) => void; confirm: (event: MouseEvent<HTMLButtonElement>, taskID: string) => Promise<void>; redispatch: (event: MouseEvent<HTMLButtonElement>, taskID: string) => Promise<void>; redispatching: boolean; dispatchDisabled: boolean; openReview: (taskID: string) => void; closeReview: () => void; reviewingTaskID: string | null; reviewNote: string; setReviewNote: (value: string) => void; reviewSubmitting: boolean; submitReview: (taskID: string, action: "accept" | "request_changes") => Promise<void>; onDrop: (taskID: string, targetIndex: number) => Promise<void>; setInlineEditingID: (taskID: string | null) => void; inlineDetailID: string | null; inlineDetail: TaskDetail | null; inlineEditRequestedID: string | null; inlineDetailLoading: boolean; inlineBusy: string; closeInlineDetail: () => void; inlineDispatch: () => Promise<void>; inlineTransition: (action: "reopen" | "stop") => Promise<void>; inlineDelete: () => void; deleteTask: (task: Task) => void; inlineEdit: (patch: { description: string; priority: Priority }) => Promise<{ ok: boolean; message?: string }>; inlineReview: (action: "accept" | "request_changes", note: string) => Promise<void>; openBoard: (taskID?: string) => void; confirmTransition: () => void; setPinned: (taskID: string, pinned: boolean) => Promise<void> }) {
  const [isDragging, setIsDragging] = useState(false);
  const [dragOverPosition, setDragOverPosition] = useState<"before" | "after" | null>(null);
  const [hoverOpen, setHoverOpen] = useState(false);
  const [pinning, setPinning] = useState(false);
  const rowRef = useRef<HTMLElement | null>(null);
  const hoverTimer = useRef<number | undefined>(undefined);
  const canHover = useMemo(() => typeof window !== "undefined" && window.matchMedia("(hover: hover) and (pointer: fine)").matches, []);
  const didDragRef = useRef(false);
  const mouseDownPosRef = useRef<{ x: number; y: number } | null>(null);
  const queued = task.status === "running" && task.lastRun?.status === "queued";
  const note = taskQueueNote(task);
  const isReviewing = reviewingTaskID === task.id && canOfferReview(task);
  const reviewRef = useRef<HTMLDivElement>(null);

  const handlePinToTop = async (event: MouseEvent<HTMLButtonElement>) => {
    event.stopPropagation();
    if (pinning) return;
    setPinning(true);
    try { await setPinned(task.id, !task.pinned); } finally { setPinning(false); }
  };
  useEffect(() => {
    if (!isReviewing || !reviewRef.current) return;
    reviewRef.current.scrollIntoView({ behavior: "smooth", block: "center" });
  }, [isReviewing]);

  // 当行进入内联详情或验收态时，关闭悬浮预览，避免重叠。
  useEffect(() => {
    if (inlineDetailID === task.id || isReviewing) setHoverOpen(false);
  }, [inlineDetailID, isReviewing, task.id]);

  // 卸载时清理悬浮计时器。
  useEffect(() => () => { if (hoverTimer.current) window.clearTimeout(hoverTimer.current); }, []);

  // 任务切换（列表刷新后行被复用到新任务）时关闭悬浮预览。
  useEffect(() => { setHoverOpen(false); }, [task.id]);

  const showHover = () => {
    if (hoverTimer.current) window.clearTimeout(hoverTimer.current);
    if (!canHover || isDragging || inlineDetailID === task.id || isReviewing) return;
    hoverTimer.current = window.setTimeout(() => setHoverOpen(true), 280);
  };
  const hideHover = () => {
    if (hoverTimer.current) window.clearTimeout(hoverTimer.current);
    // 延迟关闭，给鼠标从行移动到悬浮卡片留出衔接时间。
    hoverTimer.current = window.setTimeout(() => setHoverOpen(false), 120);
  };

  const handleMouseDown = (e: React.MouseEvent) => {
    mouseDownPosRef.current = { x: e.clientX, y: e.clientY };
  };
  const handleDragStart = (e: React.DragEvent) => {
    e.stopPropagation();
    if (hoverTimer.current) window.clearTimeout(hoverTimer.current);
    setHoverOpen(false);
    setIsDragging(true);
    didDragRef.current = true;
    const data: QueueDragData = { taskID: task.id, sourceIndex: index };
    queueDragPayloadRef.current = data;
    e.dataTransfer.setData("application/x-queue-drag", JSON.stringify(data));
    e.dataTransfer.effectAllowed = "move";
  };
  const handleDragEnd = () => {
    setIsDragging(false);
    setDragOverPosition(null);
    queueDragPayloadRef.current = null;
    setTimeout(() => { didDragRef.current = false; }, 200);
  };
  const handleClick = (e: React.MouseEvent, edit = false) => {
    // Suppress click if a real drag just happened (dragstart fired)
    if (didDragRef.current) { e.preventDefault(); e.stopPropagation(); return; }
    // 键盘激活（Tab+Enter/Space）时 e.detail 为 0，且没有 mousedown 可对照：
    // 直接放行，否则会用上一次鼠标点击留下的 mouseDownPosRef 算出一个大位移，
    // 把键盘打开行/编辑误判为拖拽而吞掉。
    if (e.detail === 0) { open(edit); return; }
    // Also suppress if the mouse moved more than a few pixels — the user
    // intended to drag even if the browser didn't fire dragstart.
    const down = mouseDownPosRef.current;
    if (down) {
      const dx = e.clientX - down.x;
      const dy = e.clientY - down.y;
      if (Math.sqrt(dx * dx + dy * dy) > 4) { e.preventDefault(); e.stopPropagation(); return; }
    }
    open(edit);
  };
  const handleDragOverRow = (e: React.DragEvent) => {
    e.preventDefault(); e.stopPropagation();
    e.dataTransfer.dropEffect = "move";
    const rect = e.currentTarget.getBoundingClientRect();
    setDragOverPosition(e.clientY < rect.top + rect.height / 2 ? "before" : "after");
  };
  const handleDropRow = (e: React.DragEvent) => {
    e.preventDefault(); e.stopPropagation();
    setDragOverPosition(null);
    // 优先读内存 payload（WebView2 可靠通道）；仅在缺失时回退 dataTransfer（浏览器通道）。
    let dragData: QueueDragData | null = queueDragPayloadRef.current;
    queueDragPayloadRef.current = null;
    if (!dragData) {
      const data = e.dataTransfer.getData("application/x-queue-drag");
      if (!data) return;
      dragData = parseQueueDragData(data);
      if (!dragData) return;
    }
    if (dragData.taskID === task.id) return;
    const rect = e.currentTarget.getBoundingClientRect();
    void onDrop(dragData.taskID, e.clientY < rect.top + rect.height / 2 ? index : index + 1);
  };

  return <article ref={rowRef} className={`task-queue-row${isDragging ? " dragging" : ""}${dragOverPosition ? ` drag-over-${dragOverPosition}` : ""}`} draggable onDragStart={handleDragStart} onDragEnd={handleDragEnd} onDragOver={handleDragOverRow} onDrop={handleDropRow} onMouseDown={handleMouseDown} onMouseEnter={showHover} onMouseLeave={hideHover} onClick={(e) => { if (didDragRef.current) { e.preventDefault(); e.stopPropagation(); } }}>
    <button type="button" className="task-queue-open" onClick={handleClick}>
      <span className={`task-status ${taskDisplayStatusClass(task)}`}>{taskDisplayStatus(task)}</span>
      <b>{taskDisplayTitle(task)}</b>
      {note && <small>{note}</small>}
    </button>
    <div className="task-queue-row-actions">
      {canOfferDispatch(task) && <button type="button" className="task-queue-dispatch" draggable={false} disabled={dispatchDisabled} title="下发任务" aria-label="下发任务" onClick={(event) => void confirm(event, task.id)}><svg viewBox="0 0 24 24" aria-hidden="true"><path d="m21 3-7.6 18-3.3-7.1L3 10.6 21 3Z" /><path d="m10.1 13.9 4.3-4.3" /></svg></button>}
      {canRedispatch(task) && !isReviewing && <button type="button" className={`task-queue-redispatch${task.status === "awaiting_review" ? " awaiting-review" : ""}`} draggable={false} disabled={dispatchDisabled || redispatching} title={redispatching ? "正在重新下发" : "重新下发任务"} aria-label={redispatching ? "正在重新下发" : "重新下发任务"} onClick={(event) => void redispatch(event, task.id)}><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M19 8V4l-2.8 2.8A7.5 7.5 0 1 0 19 13" /><path d="M19 4v4h-4" /></svg></button>}
      {canOfferReview(task) && !isReviewing && inlineDetailID !== task.id && <button type="button" className="task-queue-review" draggable={false} title="验收" aria-label="验收" onClick={(event) => { event.stopPropagation(); openReview(task.id); }}><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M4.5 12.5 9.8 18 19.5 6.5" /></svg></button>}
      <button type="button" className="task-queue-pin" draggable={false} disabled={pinning} title={task.pinned ? "取消置顶" : "置顶"} aria-label={task.pinned ? "取消置顶" : "置顶"} onClick={(event) => void handlePinToTop(event)}>
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M14.4 6L14 4H7.7L8 6 5 9.3c-.3.3-.5.7-.5 1.1 0 .4.3.6.6.6h4.2l-1.2 6.2c-.1.4.2.8.6.8.2 0 .4-.1.5-.2L15 12l3.9.1c.4 0 .6-.3.6-.6 0-.4-.2-.8-.5-1.1L14.4 6z" /></svg>
      </button>
      {(task.status === "todo" || task.status === "action_required") && <button type="button" className="task-queue-edit secondary" draggable={false} title="编辑任务" aria-label="编辑任务" onClick={(event) => { event.stopPropagation(); handleClick(event, true); }}><svg viewBox="0 0 24 24" aria-hidden="true"><path d="m5 16.5-.8 3.3 3.3-.8L18 8.5 15.5 6 5 16.5Z" /><path d="m14.5 7 2.5 2.5" /></svg></button>}
      {!botManagesTask(task) && <button type="button" className="task-queue-delete" draggable={false} title="删除任务" aria-label="删除任务" onClick={(event) => { event.stopPropagation(); deleteTask(task); }}><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M4.5 6.8h15" /><path d="M9.8 6.8V5.4A1.4 1.4 0 0 1 11.2 4h1.6a1.4 1.4 0 0 1 1.4 1.4v1.4" /><path d="M6.6 6.8l.7 12a1.4 1.4 0 0 0 1.4 1.3h6.6a1.4 1.4 0 0 0 1.4-1.3l.7-12" /><path d="M10 10.6v5.4M14 10.6v5.4" /></svg></button>}
    </div>
    {isReviewing && <div className="task-queue-inline-review" ref={reviewRef}>
      <textarea autoFocus required disabled={reviewSubmitting} value={reviewNote} onChange={(event) => setReviewNote(event.target.value)} placeholder="说明需要补充或修改的内容，留空即确认完成…" onDragStart={(e) => e.stopPropagation()} />
      <div className="task-queue-inline-review-actions">
        <button type="button" className="secondary" draggable={false} disabled={reviewSubmitting} onClick={(event) => { event.stopPropagation(); submitReview(task.id, "accept"); }}>确认完成</button>
        <button type="button" className="primary" draggable={false} disabled={!reviewNote.trim() || reviewSubmitting} onClick={(event) => { event.stopPropagation(); submitReview(task.id, "request_changes"); }}>{reviewSubmitting ? "提交中" : "要求修改"}</button>
        <button type="button" className="danger-text" draggable={false} disabled={reviewSubmitting} onClick={(event) => { event.stopPropagation(); closeReview(); }}>取消</button>
      </div>
    </div>}
    {inlineDetailID === task.id && <InlineTaskDetail detail={inlineDetail} loading={inlineDetailLoading} busy={inlineBusy} initialEditing={inlineEditRequestedID === task.id} onEditingChange={(editing) => setInlineEditingID(editing ? task.id : null)} dispatchDisabled={dispatchDisabled} close={closeInlineDetail} dispatch={inlineDispatch} transition={inlineTransition} deleteTask={inlineDelete} edit={inlineEdit} review={inlineReview} openBoard={() => openBoard(inlineDetailID)} confirmTransition={confirmTransition} />}
    {hoverOpen && rowRef.current && createPortal(<TaskHoverCard task={task} anchor={rowRef.current} onEnter={showHover} onLeave={hideHover} />, document.body)}
  </article>;
}

function TaskHoverCard({ task, anchor, onEnter, onLeave }: { task: Task; anchor: HTMLElement; onEnter: () => void; onLeave: () => void }) {
  const [pos, setPos] = useState<{ left: number; top: number } | null>(null);
  const margin = 10;

  useLayoutEffect(() => {
    const place = () => {
      const rect = anchor.getBoundingClientRect();
      const cardW = 340;
      const cardMaxH = 420;
      const vw = window.innerWidth;
      const vh = window.innerHeight;
      let left: number;
      // 优先放在行的右侧；右侧空间不足时放左侧。
      if (rect.right + margin + cardW <= vw) left = rect.right + margin;
      else if (rect.left - margin - cardW >= 0) left = rect.left - margin - cardW;
      else left = Math.max(margin, Math.min(rect.right + margin, vw - margin - cardW));
      let top: number;
      // 尽量贴着行顶部；若下方放不下则上移，保证卡片不超出视口上下边界。
      if (rect.top + cardMaxH <= vh) {
        top = rect.top;
      } else {
        top = Math.max(margin, Math.min(rect.top, vh - margin - cardMaxH));
      }
      setPos({ left, top });
    };
    place();
    window.addEventListener("resize", place);
    window.addEventListener("scroll", place, true);
    return () => { window.removeEventListener("resize", place); window.removeEventListener("scroll", place, true); };
  }, [anchor]);

  const note = taskQueueNote(task);
  const queued = task.status === "running" && task.lastRun?.status === "queued";
  const hasContent = Boolean(task.description || task.blockedBy.length > 0 || task.lastRun);

  return <div className="task-hover-card" role="tooltip" style={pos ? { left: pos.left, top: pos.top, maxHeight: 420, opacity: 1 } : { opacity: 0 }} onMouseEnter={onEnter} onMouseLeave={onLeave}>
    <div className="task-hover-card-head">
      <span className={`task-status ${taskDisplayStatusClass(task)}`}>{queued ? "队列中" : taskDisplayStatus(task)}</span>
      <b>{taskDisplayTitle(task)}</b>
      <span className={`task-hover-priority priority-${task.priority}`}>{priorityLabels[task.priority]}优先级</span>
    </div>
    {note && <p className="task-hover-note">{note}</p>}
    {hasContent ? <>
      {task.description && <div className="task-hover-section"><b>任务说明</b><p>{task.description}</p></div>}
      {task.blockedBy.length > 0 && <div className="task-hover-section"><b>依赖阻塞</b><p>{task.blockedBy.map((item) => item.title).join("、")}</p></div>}
      {task.lastRun && <div className="task-hover-section"><b>最近执行</b><p>第 {task.lastRun.sequence} 次 · {taskRunStatusLabel(task.lastRun.status)}{task.lastRun.failureReason ? `：${task.lastRun.failureReason}` : ""}</p></div>}
    </> : <p className="task-hover-empty">该任务暂无详细说明。</p>}
    <p className="task-hover-hint">点击查看完整详情与操作</p>
  </div>;
}

function DispatchConfirmation({ task, detail, loading, dispatching, dispatchDisabled, permissionMode, close, openBoard, dispatch }: { task: Task; detail: TaskDetail | null; loading: boolean; dispatching: boolean; dispatchDisabled: boolean; permissionMode?: ExecutionPolicy; close: () => void; openBoard: () => void; dispatch: (reviewNote?: string) => Promise<void> }) {
  const [includeNote, setIncludeNote] = useState(false);
  const canDispatch = Boolean(detail?.canDispatch) && !loading && !dispatchDisabled;
  const eligibility = loading ? "正在检查任务状态..." : detail?.canDispatch ? "任务满足下发条件。" : detail?.blockReason || "当前任务不能下发。";
  const description = detail?.description || task.description;
  return <div className="backdrop task-dispatch-backdrop" role="dialog" aria-modal="true" aria-labelledby="task-dispatch-title">
    <section className="modal task-dispatch-dialog">
      <header>
        <div className="task-dispatch-heading">
          <span className="task-dispatch-heading-icon" aria-hidden="true"><DispatchIcon /></span>
          <div>
            <h2 id="task-dispatch-title">确认下发</h2>
            <p>请核对任务信息，确认后将进入执行环境。</p>
          </div>
        </div>
        <button type="button" className="task-dispatch-close" title="关闭" aria-label="关闭" disabled={dispatching} onClick={close}><DispatchCloseIcon /></button>
      </header>
      <div className="task-dispatch-body">
        <div className="task-dispatch-title">
          <div className="task-dispatch-tags">
            <span className={`task-status ${task.status}`}>{statusLabels[task.status]}</span>
            <em className={`task-dispatch-priority priority-${task.priority}`}>{priorityLabels[task.priority]}优先级</em>
          </div>
          <h3>{taskDisplayTitle(task)}</h3>
          {description && <p className="task-dispatch-description">{description}</p>}
          {detail?.reviewNote && <label><input type="checkbox" checked={includeNote} onChange={(event) => setIncludeNote(event.target.checked)} /> 附上本轮修改意见「{detail.reviewNote}」</label>}
        </div>
        <dl>
          <div><dt>当前权限</dt><dd>{policyLabel(permissionMode)}</dd></div>
          <div><dt>状态检查</dt><dd className={canDispatch ? "eligible" : loading ? "checking" : "blocked"}>{eligibility}</dd></div>
        </dl>
      </div>
      <footer>
        <button type="button" className="secondary" disabled={dispatching} onClick={openBoard}>查看完整详情</button>
        <span>
          <button type="button" className="secondary" disabled={dispatching} onClick={close}>取消</button>
          <button type="button" className="primary" disabled={!canDispatch || dispatching} onClick={() => void dispatch(includeNote ? detail?.reviewNote : undefined)}>{dispatching ? "下发中" : "确认下发"}</button>
        </span>
      </footer>
    </section>
  </div>;
}

function InlineTaskDetail({ detail, loading, busy, initialEditing = false, onEditingChange, dispatchDisabled, close, dispatch, transition, deleteTask, edit, review, openBoard, confirmTransition }: { detail: TaskDetail | null; loading: boolean; busy: string; initialEditing?: boolean; onEditingChange: (editing: boolean) => void; dispatchDisabled: boolean; close: () => void; dispatch: () => Promise<void>; transition: (action: "reopen" | "stop") => Promise<void>; deleteTask: () => void; edit: (patch: { description: string; priority: Priority }) => Promise<{ ok: boolean; message?: string }>; review: (action: "accept" | "request_changes", note: string) => Promise<void>; openBoard: () => void; confirmTransition: () => void }) {
  const detailRef = useRef<HTMLDivElement>(null);
  const editActionsRef = useRef<HTMLDivElement>(null);
  const [localReviewNote, setLocalReviewNote] = useState("");
  const [localReviewSubmitting, setLocalReviewSubmitting] = useState(false);
  // 内联编辑态：进入时用当前 detail 快照初始化，保存成功后由父组件刷新 detail 并退出编辑。
  const [editing, setEditing] = useState(initialEditing);
  const [editDescription, setEditDescription] = useState("");
  const [editPriority, setEditPriority] = useState<Priority>("normal");
  // 保存失败的错误消息：紧贴保存按钮展示，避免只出现在页面右上角的全局错误横幅
  // （离编辑表单远、且会盖住任务队列头部，用户容易错过导致以为"无法保存"）。
  const [saveError, setSaveError] = useState("");
  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => { mountedRef.current = false; };
  }, []);

  useEffect(() => { if (detailRef.current && detail) detailRef.current.scrollIntoView({ behavior: "smooth", block: "center" }); }, [detail]);

  // 切换到其它任务（detail.id 变化）时退出编辑态，避免把上一任务的草稿带到新任务。
  useEffect(() => {
    if (!detail) {
      setEditing(false);
      return;
    }
    if (!initialEditing || (detail.status !== "todo" && detail.status !== "action_required")) {
      setEditing(false);
      return;
    }
    setEditDescription(detail.description);
    setEditPriority(detail.priority);
    setSaveError("");
    setEditing(true);
  }, [detail?.id, initialEditing]);

  useEffect(() => {
    onEditingChange(Boolean(detail && editing));
  }, [detail, editing, onEditingChange]);

  // 快速编辑进入时，编辑表单可能比任务队列可见区域更高：若底部操作（保存/取消）被
  // 滚动容器截断，把它们滚入视野，避免看不到保存按钮而无法保存。仅在实际越出可视
  // 区域时滚动，高度足够的屏幕上不做无谓跳动。saveError 出现会让表单变高、把操作栏
  // 往下推，需要重新滚动一次，否则保存按钮会被新出现的报错顶出可视区。
  useEffect(() => {
    if (!editing || !detail || !editActionsRef.current) return;
    const actions = editActionsRef.current;
    let container = actions.parentElement;
    while (container) {
      const style = window.getComputedStyle(container);
      const scrollable = (style.overflowY === "auto" || style.overflowY === "scroll") && container.scrollHeight > container.clientHeight;
      if (scrollable) {
        const containerRect = container.getBoundingClientRect();
        const actionsRect = actions.getBoundingClientRect();
        if (actionsRect.bottom > containerRect.bottom + 1) {
          actions.scrollIntoView({ behavior: "smooth", block: "end" });
        } else if (actionsRect.top < containerRect.top - 1) {
          actions.scrollIntoView({ behavior: "smooth", block: "start" });
        }
        break;
      }
      container = container.parentElement;
    }
  }, [editing, detail, saveError]);

  if (loading) return <div className="task-inline-detail"><div className="task-inline-detail-body"><p className="task-inline-loading">加载任务详情...</p></div></div>;
  if (!detail) return <div className="task-inline-detail"><div className="task-inline-detail-body"><p className="task-inline-loading">无法加载任务详情。</p></div></div>;

  const queued = detail.status === "running" && detail.lastRun?.status === "queued";
  const reviewBusy = Boolean(busy) || localReviewSubmitting;
  const editBusy = busy === "edit";
  // 仅待处理/需处理状态可编辑：后端禁止在 running/awaiting_review 下改执行内容
  // （会与进行中或待验收的 run 冲突，返回 409），与任务页详情弹窗的编辑入口一致。
  const canEdit = detail.status === "todo" || detail.status === "action_required";
  const canReviewInline = canOfferReview(detail);
  // 三个通用工具共用同一个忙碌口径：验收提交中／删除中都算忙，别让在途请求和危险操作抢跑。
  const toolBusy = reviewBusy || Boolean(busy);
  const deleteLabel = busy === "delete" ? "删除中" : "删除任务";
  // 说明 / 执行记录 / 阻塞原因三者全空时，内容块整块不渲染——否则会留下一条没有内容的分隔线。
  // 判据放在这里而不是交给 CSS `:empty`：React 渲染出的空文本节点会让 `:empty` 失效，
  // 而"要不要渲染"只能有一处判据（`:empty` 与这里的判断会各自为政）。
  const hasDescription = detail.description.trim().length > 0;
  const hasBody = hasDescription || detail.runs.length > 0 || Boolean(detail.blockReason || detail.bot);

  const startEdit = () => {
    setEditDescription(detail.description);
    setEditPriority(detail.priority);
    setSaveError("");
    setEditing(true);
  };
  const cancelEdit = () => { if (!editBusy) setEditing(false); };
  const saveEdit = async () => {
    if (editBusy || !mountedRef.current) return;
    if (!editDescription.trim()) return;
    const result = await edit({ description: editDescription.trim(), priority: editPriority });
    // 保存失败时在表单内保留错误信息并保留用户输入，便于查看原因后重试。
    if (!result.ok) {
      if (result.message && mountedRef.current) setSaveError(result.message);
      return;
    }
    // 仅在保存成功（父组件已刷新 detail）后退出编辑态。
    if (mountedRef.current) setEditing(false);
  };

  const doReview = async (action: "accept" | "request_changes") => {
    if (localReviewSubmitting) return;
    if (action === "request_changes" && !localReviewNote.trim()) return;
    if (!mountedRef.current) return;
    setLocalReviewSubmitting(true);
    try { await review(action, localReviewNote); if (mountedRef.current) setLocalReviewNote(""); }
    finally { if (mountedRef.current) setLocalReviewSubmitting(false); }
  };

  return <div className="task-inline-detail" data-status={detail.status} data-task-inline-detail-id={detail.id} ref={detailRef} onDragStart={(e) => e.stopPropagation()}>
    <div className="task-inline-detail-head">
      <div className="task-inline-detail-title">
        <span className="task-inline-meta">
          <span className={`task-status ${taskDisplayStatusClass(detail)}`}>{taskDisplayStatus(detail)}</span>
          <span className={`task-inline-priority priority-${detail.priority}`}>{priorityLabels[detail.priority]}优先级</span>
        </span>
        <b>{taskDisplayTitle(detail)}</b>
      </div>
      <button type="button" className="task-inline-close" title="关闭详情" aria-label="关闭详情" disabled={reviewBusy || editBusy} onClick={close}><CloseIcon /></button>
    </div>
    {detail.reviewNote && <p className="task-inline-description">本轮修改意见「{detail.reviewNote}」</p>}
    {editing ? <form className="task-inline-edit-form" onSubmit={(event) => { event.preventDefault(); void saveEdit(); }}>
      <label className="task-inline-edit-field"><span>任务说明</span><textarea required maxLength={12000} value={editDescription} disabled={editBusy} onChange={(event) => setEditDescription(event.target.value)} placeholder="说明背景、范围、限制和需要完成的实现。" /></label>
      <label className="task-inline-edit-field task-inline-edit-priority"><span>优先级</span><CustomSelect value={editPriority} disabled={editBusy} onChange={value => setEditPriority(value as Priority)} options={Object.entries(priorityLabels).map(([value, label]) => ({ value: value, label: label }))} /></label>
      {saveError && <p className="task-inline-edit-error" role="alert">{saveError}</p>}
      <div className="task-inline-edit-actions" ref={editActionsRef}>
        <button type="button" className="secondary" disabled={editBusy} onClick={cancelEdit}>取消</button>
        <button type="submit" className="primary" disabled={editBusy || !editDescription.trim()}>{editBusy ? "保存中" : "保存"}</button>
      </div>
    </form> : <>
    {hasBody && <div className="task-inline-detail-body">
      {hasDescription && <p className="task-inline-description">{detail.description}</p>}
      {detail.bot && <Link to={detail.bot.url}>在 Bot 对话中查看任务</Link>}
      {detail.runs.length > 0 && <div className="task-inline-section"><b>执行记录</b><div className="task-inline-runs">{detail.runs.map((run) => <span key={run.id} className="task-inline-run"><i className={`task-inline-run-dot ${taskRunStatusTone(run.status)}`} aria-hidden="true" /><em>第 {run.sequence} 次 · {taskRunStatusLabel(run.status)}</em><small>{formatDate(run.createdAt)}</small></span>)}</div></div>}
      {detail.blockReason && <p className="task-dispatch-reason">{detail.blockReason}</p>}
    </div>}
    {/* 操作条：一排优先——左侧主操作（该状态最多一个实底）、右侧通用工具，中间自动撑开。
        实测操作行内宽 ≥214px（栏宽 ≥320px）就是单行，更窄才按组换行（不溢出、不横滚）。
        读数（创建时间、执行次数）不进操作条——它不属于操作，混进来会让人以为不可点。 */}
    <div className="task-inline-detail-actions">
      {canReviewInline && <div className="task-inline-review-note">
        <textarea autoFocus required aria-label="要求修改的说明" disabled={localReviewSubmitting} value={localReviewNote} onChange={(event) => setLocalReviewNote(event.target.value)} placeholder="说明需要修改的内容…" />
      </div>}
      <div className="task-inline-action-row">
        {(detail.status === "todo" || detail.status === "action_required") && detail.canDispatch && <button type="button" className="task-inline-action primary" disabled={dispatchDisabled || Boolean(busy)} onClick={() => void dispatch()}>{busy === "dispatch" ? "下发中" : "下发"}</button>}
        {detail.status === "running" && !botManagesTask(detail) && <button type="button" className="task-inline-action warn" disabled={Boolean(busy) || queued} onClick={() => void transition("stop")}>{queued ? "队列中" : busy === "stop" ? "停止中" : "停止任务"}</button>}
        {canReviewInline && <>
          <button type="button" className="task-inline-action primary" disabled={reviewBusy} onClick={() => void doReview("accept")}>{localReviewSubmitting ? "提交中" : "确认完成"}</button>
          <button type="button" className="task-inline-action secondary" disabled={!localReviewNote.trim() || reviewBusy} onClick={() => void doReview("request_changes")}>{localReviewSubmitting ? "提交中" : "要求修改"}</button>
        </>}
        {detail.status === "done" && <button type="button" className="task-inline-action secondary" disabled={Boolean(busy)} onClick={confirmTransition}>重新打开</button>}
        <span className="task-inline-action-tools">
          {canEdit && <button type="button" className="task-inline-tool" title="编辑" aria-label="编辑" disabled={toolBusy} onClick={() => startEdit()}><EditTaskIcon /></button>}
          <button type="button" className="task-inline-tool" title="完整详情" aria-label="完整详情" disabled={toolBusy} onClick={openBoard}><OpenTaskBoardIcon /></button>
          {!botManagesTask(detail) && <button type="button" className="task-inline-tool danger" title={deleteLabel} aria-label={deleteLabel} disabled={toolBusy} onClick={() => void deleteTask()}><DeleteTaskIcon /></button>}
        </span>
      </div>
    </div>
    </>}
  </div>;
}

function formatDate(value: string): string {
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "" : date.toLocaleString("zh-CN", { month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit" });
}

// 删除确认弹窗对象卡的元信息：有几个事实念几个，都读不到就不渲染（别把「读不到」写成「没有」）。
// 行内删除拿得到完整 runs（总数）；列表行快照只有 lastRun，就只念最近一次。日期念法复用本页 formatDate。
// 注意：必须放在 formatDate 之后——task-model.test.ts 把「InlineTaskDetail 到 formatDate」圈为组件区，
// 断言其中不出现 formatDate/创建/上次执行（读数不进操作条），这个帮助函数不能落进那个区间。
function deleteObjectMeta(runCount: number | undefined, lastRun?: TaskRun): string | undefined {
  const parts: string[] = [];
  if (typeof runCount === "number" && runCount > 0) parts.push(`执行记录${runCount}次`);
  if (lastRun) parts.push(`最近运行${formatDate(lastRun.createdAt)}`);
  return parts.length > 0 ? parts.join(" · ") : undefined;
}
