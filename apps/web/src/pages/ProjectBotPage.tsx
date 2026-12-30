import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type FormEvent } from "react";
import { Link, useNavigate, useParams, useSearchParams } from "react-router-dom";
import { api, apiWithTimeout } from "../lib/api";
import { useAgentCatalog } from "../lib/agent-registry";
import { apiURL, sessionHeaders } from "../lib/runtime";
import { useLiveStateEvents } from "../components/LiveEventsProvider";
import { botActivityLabel, ProjectBotActivity, ProjectBotTokenUsage, useBotHeartbeatStale, type BotActivity, type BotUsageSummary } from "./ProjectBotActivity";
import { ProjectBotMessage, type BotEvent } from "./ProjectBotMessage";
import "./project-bot.css";
import { ProjectBotMemory } from "./ProjectBotMemory";
import { BotMediaDraft, ProjectBotMediaSettings, botMediaBytes, botMediaCount, uploadBotMedia, type BotMedia } from "./ProjectBotMedia";
import CustomSelect from "../components/CustomSelect";

type Assignment = { id: string; title: string; state: string; version: number; revision?: string; code: boolean; resultVersion: number; agentId?: string };
type BotSettings = { enabled: boolean; rules: string; agentId: string };
type BotList = BotSettings & { supported: boolean; code: boolean; homeId: string; assignments: Assignment[]; source?: "git" | "folder"; sourceError?: string };
type BotAgentOption = { id: string; name: string; available: boolean; reason?: string };
type Task = { id: string; title: string; state: string; hasDraft?: boolean };
type Question = { id: string; taskId?: string; text: string };
type Check = { id: string; taskId: string; command: string; state: string; output: string; reviewer: boolean; current: boolean };
type Patch = { resultVersion: number; revision: string; patch: string; candidateId?: string; generation: number };
type GoalReview = { taskId: string; instruction: string; checkIds: string[]; finding?: string };
const acceptanceLabels = { passed: "已通过", failed: "未通过", blocked: "暂无法验证", pending: "待验证" };
type AcceptanceCheck = { behavior: string; state: keyof typeof acceptanceLabels };
type Detail = { goalReview?: GoalReview[]; acceptanceChecks?: AcceptanceCheck[]; resultDeliverable?: boolean; parallelTasks?: number; assignment: Assignment; tasks: Task[]; questions: Question[]; events: BotEvent[]; activity?: BotActivity; chatActivity?: BotActivity; usage?: BotUsageSummary; active: boolean; workActive?: boolean; checkExitPending?: boolean; queued: boolean; chatPending: boolean; chatActive?: boolean; chatNeedsRetry?: boolean; serviceWaiting?: boolean; changes?: Array<{ path: string; deleted: boolean }>; checks?: Check[] };
type EventsPage = { events: BotEvent[]; hasMore: boolean };
type BoardTask = { id: string; title: string; description?: string; status: string };
type BotMessageRequest = { id: string; path: string; text: string; taskIds: string[]; mediaIds?: string[] };

const stateLabels: Record<string, string> = {
  open: "可继续", paused: "已暂停", stopping: "正在停止", stopped: "已停止", uncertain: "等待确认进程退出", stop_uncertain: "已请求停止，等待进程确认",
  queued: "待执行", running: "执行中", waiting: "等你回答", waiting_dependency: "等待前置任务", reported: "正在收尾", review: "等待复核", done: "已完成", blocked: "遇到阻塞", cancelled: "已取消",
  board_changed: "看板任务已变更，请重新委托",
  paused_queued: "已暂停", paused_review: "已暂停复核", paused_waiting: "已暂停，待回答", pausing: "正在暂停", cancelling: "正在停止",
  passed: "通过", failed: "失败", interrupted: "中断", unknown: "退出待确认",
};

function getError(cause: unknown) {
  return cause instanceof Error ? cause.message : "无法操作 Bot";
}

function mergeBotEvents(current: BotEvent[], incoming: BotEvent[]) {
  const byId = new Map(current.map(event => [event.id, event]));
  let changed = false;
  for (const event of incoming) {
    if (event.kind === "evidence" || event.kind === "chat_answer") continue;
    const existing = byId.get(event.id);
    if (!existing || (event.media && JSON.stringify(existing.media) !== JSON.stringify(event.media))) {
      byId.set(event.id, event);
      changed = true;
    }
  }
  return changed ? [...byId.values()].sort((a, b) => a.id - b.id) : current;
}

function formatBotCheckCommand(value: string) {
  try {
    const command = JSON.parse(value) as { program: string; args: string[]; directory?: string };
    const call = [command.program, ...command.args.map(arg => /\s|"|^$/.test(arg) ? JSON.stringify(arg) : arg)].join(" ");
    return command.directory && command.directory !== "." ? `${command.directory} · ${call}` : call;
  } catch {
    return value;
  }
}

const PATCH_PREVIEW_LIMIT = 128 * 1024;
const TASK_REFERENCE_LIMIT = 12;
const EXAMPLE_MESSAGE = "先查登录失败，再修复并跑测试";
// Match the whitespace and final punctuation accepted by projectBotInput.immediateCommand.
const botStopCommand = /^\p{White_Space}*(?:立即停止|立刻停止|立刻停|立即停止当前工作|立刻停止当前工作)(?:\p{White_Space}*[。！!.]+)?\p{White_Space}*$/u;

const botIconPaths = {
  bot: "M12 7V4m-3 8h.01M15 12h.01m-5 4h4M8 7h8a3 3 0 0 1 3 3v6a3 3 0 0 1-3 3H8a3 3 0 0 1-3-3v-6a3 3 0 0 1 3-3Z",
  plus: "M12 5v14M5 12h14",
  history: "M4 11a8 8 0 1 1 2 6m-2-6V5m0 6h6m2-3v4l3 2",
  work: "M8 5h8m-9 2H6v13h12V7h-1m-7 4h4m-4 4h4",
  settings: "M4 7h5m4 0h7M4 17h9m4 0h3M9 4v6m8 4v6",
  reference: "M10 14l4-4m-6 6-1 1a3 3 0 0 1-4-4l4-4a3 3 0 0 1 4 0m2 6a3 3 0 0 0 4 0l4-4a3 3 0 0 0-4-4l-1 1",
  send: "M12 19V5m-6 6 6-6 6 6",
  down: "M12 5v14m-6-6 6 6 6-6",
};

function BotIcon({ name }: { name: keyof typeof botIconPaths }) {
  return <svg className="project-bot-icon" viewBox="0 0 24 24" aria-hidden="true"><path d={botIconPaths[name]} /></svg>;
}

function readBotSessionValue(key: string): string {
  try {
    return window.sessionStorage.getItem(key) ?? "";
  } catch {
    return "";
  }
}

function writeBotSessionValue(key: string, value: string) {
  try {
    if (value) window.sessionStorage.setItem(key, value);
    else window.sessionStorage.removeItem(key);
  } catch {
    // Keep the current input usable when browser storage is unavailable.
  }
}

function readBotSessionJSON(key: string): unknown {
  const saved = readBotSessionValue(key);
  if (!saved) return;
  try {
    return JSON.parse(saved);
  } catch {
    return undefined;
  }
}

function isBotTaskSelection(value: unknown): value is string[] {
  return Array.isArray(value) && value.length <= TASK_REFERENCE_LIMIT && value.every(id => typeof id === "string");
}

function readBotMessageRequest(key: string): BotMessageRequest | undefined {
  const request = readBotSessionJSON(key) as BotMessageRequest | undefined;
  if (typeof request?.id === "string" && typeof request.path === "string" && typeof request.text === "string" &&
    isBotTaskSelection(request.taskIds)) return request;
}

export default function ProjectBotPage() {
  const { projectId, assignmentId } = useParams();
  return <ProjectBotWorkspace key={`${projectId}/${assignmentId ?? ""}`} projectId={projectId ?? ""} assignmentId={assignmentId} />;
}

function ProjectBotWorkspace({ projectId, assignmentId }: { projectId: string; assignmentId?: string }) {
  const [search] = useSearchParams();
  const navigate = useNavigate();
  const agentCatalog = useAgentCatalog();
  const conversationKey = `${encodeURIComponent(projectId)}.${encodeURIComponent(assignmentId ?? "")}`;
  const draftKey = `milevia.bot.draft.${conversationKey}`;
  const draftTasksKey = `milevia.bot.draft-tasks.${conversationKey}`;
  const draftMediaKey = `milevia.bot.draft-media.${conversationKey}`;
  const draftQuestionKey = `milevia.bot.draft-question.${conversationKey}`;
  const draftRequestKey = `milevia.bot.request.${conversationKey}`;
  const [list, setList] = useState<BotList>();
  const [detail, setDetail] = useState<Detail>();
  const [draft, setDraft] = useState(() => readBotSessionValue(draftKey));
  const [media, setMedia] = useState<BotMedia[]>(() => {
    const saved = readBotSessionJSON(draftMediaKey);
    return Array.isArray(saved) ? saved.filter(item => typeof item?.id === "string" && typeof item.name === "string" && typeof item.mimeType === "string" && typeof item.size === "number").slice(0, botMediaCount) : [];
  });
  const [uploading, setUploading] = useState(false);
  const [mediaFiles, setMediaFiles] = useState<Record<string, File>>({});
  const attachmentPicker = useRef<HTMLInputElement>(null);
  const mediaUpload = useRef<AbortController | undefined>(undefined);
  const [replyQuestionId, setReplyQuestionId] = useState(() => readBotSessionValue(draftQuestionKey));
  const [savedRequest] = useState(() => readBotMessageRequest(draftRequestKey));
  const [rulesDraft, setRulesDraft] = useState<string>();
  const [agentDraft, setAgentDraft] = useState<string>();
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [memoryOpen, setMemoryOpen] = useState(false);
  const [agentOptions, setAgentOptions] = useState<BotAgentOption[]>();
  const [agentOptionsError, setAgentOptionsError] = useState("");
  const [agentOptionsRetry, setAgentOptionsRetry] = useState(0);
  const [pickerOpen, setPickerOpen] = useState(false);
  const [boardTasks, setBoardTasks] = useState<BoardTask[]>();
  const boardTitleCounts = useMemo(() => {
    const counts = new Map<string, number>();
    for (const task of boardTasks ?? []) {
      const title = task.title.toLowerCase();
      counts.set(title, (counts.get(title) ?? 0) + 1);
    }
    return counts;
  }, [boardTasks]);
  const [boardError, setBoardError] = useState("");
  const [boardRetry, setBoardRetry] = useState(0);
  const [taskIDs, setTaskIDs] = useState(() => {
    const selection = readBotSessionJSON(draftTasksKey);
    if (isBotTaskSelection(selection)) return selection;
    return savedRequest?.text === draft ? savedRequest.taskIds : [];
  });
  const [patch, setPatch] = useState<{ source: string; value: Patch; note?: string }>();
  const [patchBusy, setPatchBusy] = useState<"preview" | "workspace">();
  const [patchError, setPatchError] = useState("");
  const [previewOpen, setPreviewOpen] = useState(false);
  const [events, setEvents] = useState<BotEvent[]>([]);
  const eventsRef = useRef(events);
  const [olderBusy, setOlderBusy] = useState(false);
  const [olderEnd, setOlderEnd] = useState(false);
  const olderRequest = useRef<AbortController | null>(null);
  const patchRequest = useRef<AbortController | null>(null);
  const [error, setError] = useState("");
  const [historyError, setHistoryError] = useState("");
  const [pending, setPending] = useState(false);
  const [sendingMessage, setSendingMessage] = useState(false);
  const [submittedVersion, setSubmittedVersion] = useState(0);
  const [stopConfirmation, setStopConfirmation] = useState<Pick<Assignment, "state" | "version">>();
  const [syncFailed, setSyncFailed] = useState(false);
  const refreshBot = useRef<() => void>(() => {});
  const savedSettings = useRef<BotSettings | undefined>(undefined);
  const currentWrite = useRef<AbortController | null>(null);
  const submittingMessage = useRef(false);
  const draftRequest = useRef(savedRequest);
  const stopRequest = useRef<BotMessageRequest | undefined>(undefined);
  const newConversationRequest = useRef<BotMessageRequest | undefined>(undefined);
  const composeInput = useRef<HTMLTextAreaElement>(null);
  const referenceTrigger = useRef<HTMLButtonElement>(null);
  const referencePicker = useRef<HTMLFieldSetElement>(null);
  const scrollArea = useRef<HTMLDivElement>(null);
  const header = useRef<HTMLElement>(null);
  const preview = useRef<HTMLDialogElement>(null);
  const previewInvoker = useRef<HTMLElement | undefined>(undefined);
  const lastEventRead = useRef(0);
  const followLatest = useRef(true);
  const prependAnchor = useRef<{ eventId: string; offset: number } | undefined>(undefined);
  const [atLatest, setAtLatest] = useState(true);
  const base = `/api/projects/${encodeURIComponent(projectId)}/bots`;
  const memoryCorrection = useMemo(() => {
    let userEvent: BotEvent | undefined;
    for (let i = events.length - 1; i >= 0; i--) {
      const event = events[i];
      if (!userEvent && ["chat", "answer", "chat_answer"].includes(event.kind)) userEvent = event;
      else if (userEvent && event.kind === "bot") return { eventId: userEvent.id, priorEventId: event.id };
    }
    return undefined;
  }, [events]);
  const page = `/projects/${encodeURIComponent(projectId)}/bots`;
  const assignmentURL = `${base}/assignments/${encodeURIComponent(assignmentId ?? "")}`;

  const showEvents = useCallback((incoming: BotEvent[], preservePosition = false) => {
    const current = eventsRef.current;
    const merged = mergeBotEvents(current, incoming);
    if (merged === current) return;
    const timeline = scrollArea.current;
    if (preservePosition && timeline && !prependAnchor.current) {
      const top = timeline.getBoundingClientRect().top;
      const firstVisible = Array.from(timeline.querySelectorAll<HTMLElement>("[data-event-id]")).find(node => node.getBoundingClientRect().bottom > top);
      if (firstVisible?.dataset.eventId) prependAnchor.current = { eventId: firstVisible.dataset.eventId, offset: firstVisible.getBoundingClientRect().top - top };
    }
    eventsRef.current = merged;
    setEvents(merged);
  }, []);

  useEffect(() => () => { currentWrite.current?.abort(); patchRequest.current?.abort(); olderRequest.current?.abort(); }, []);

  useEffect(() => { writeBotSessionValue(draftKey, draft); }, [draftKey, draft]);
  useEffect(() => { writeBotSessionValue(draftQuestionKey, replyQuestionId); }, [draftQuestionKey, replyQuestionId]);
  useEffect(() => { writeBotSessionValue(draftMediaKey, media.length ? JSON.stringify(media) : ""); }, [draftMediaKey, media]);
  useEffect(() => () => mediaUpload.current?.abort(), []);
  useEffect(() => {
    // An explicitly cleared selection overrides the original request on reload.
    writeBotSessionValue(draftTasksKey, taskIDs.length || draftRequest.current ? JSON.stringify(taskIDs) : "");
  }, [draftTasksKey, taskIDs]);

  useEffect(() => {
    const closeOutside = (event: PointerEvent) => {
      if (!(event.target instanceof Node)) return;
      if (preview.current?.open && preview.current.contains(event.target)) return;
      const menu = header.current?.querySelector<HTMLDetailsElement>(".project-bot-menu[open]");
      // CustomSelect 可能在 pointerdown 时就移除选项，事件路径仍保留它所在的菜单。
      if (menu && !event.composedPath().includes(menu)) menu.open = false;
    };
    document.addEventListener("pointerdown", closeOutside);
    return () => document.removeEventListener("pointerdown", closeOutside);
  }, []);

  useLayoutEffect(() => {
    const tab = document.getElementById("workspace-tab-bots");
    const strip = tab?.parentElement;
    if (!tab || !strip) return;
    const reveal = () => {
      const bounds = tab.getBoundingClientRect();
      const viewport = strip.getBoundingClientRect();
      if (bounds.right > viewport.right - 8) strip.scrollLeft += bounds.right - viewport.right + 8;
      if (bounds.left < viewport.left + 8) strip.scrollLeft += bounds.left - viewport.left - 8;
    };
    reveal();
    const observer = new ResizeObserver(reveal);
    observer.observe(strip);
    return () => observer.disconnect();
  }, []);

  useLayoutEffect(() => {
    const timeline = scrollArea.current;
    if (!timeline) return;
    const anchor = prependAnchor.current;
    prependAnchor.current = undefined;
    if (anchor) {
      const message = timeline.querySelector(`[data-event-id="${anchor.eventId}"]`);
      if (message) timeline.scrollTop += message.getBoundingClientRect().top - timeline.getBoundingClientRect().top - anchor.offset;
    } else if (followLatest.current) {
      timeline.scrollTop = timeline.scrollHeight;
    }
  }, [events, detail?.questions.length]);

  useEffect(() => {
    const timeline = scrollArea.current;
    if (!timeline) return;
    const observer = new ResizeObserver(() => {
      if (followLatest.current) timeline.scrollTop = timeline.scrollHeight;
    });
    observer.observe(timeline);
    return () => observer.disconnect();
  }, []);

  useEffect(() => {
    const dialog = preview.current;
    if (previewOpen && dialog && !dialog.open) dialog.showModal();
    if (!previewOpen && dialog?.open) dialog.close();
  }, [previewOpen]);

  useEffect(() => {
    if (!pickerOpen) return;
    const controller = new AbortController();
    setBoardError("");
    void api<BoardTask[]>(`/api/projects/${encodeURIComponent(projectId)}/tasks`, { signal: controller.signal }).then(tasks => {
      if (!controller.signal.aborted) setBoardTasks(tasks);
    }).catch(cause => {
      if (!controller.signal.aborted) setBoardError(getError(cause));
    });
    return () => controller.abort();
  }, [pickerOpen, projectId, boardRetry]);

  useLiveStateEvents(event => {
    if (event.type === "all" || (event.type === "project-bot" && event.projectId === projectId)) refreshBot.current();
  });

  useEffect(() => {
    const controller = new AbortController();
    let timer: number | undefined;
    let loading = false;
    let refreshPending = false;
    let latestConversation: BotEvent[] | undefined;
    let syncingHistory = false;

    // Recent messages render immediately. Advance the replay cursor only
    // through messages read without a gap so a failed replay can resume.
    const syncHistory = async () => {
      if (syncingHistory) return;
      syncingHistory = true;
      try {
        while (latestConversation && !controller.signal.aborted) {
          const conversation = latestConversation;
          latestConversation = undefined;
          const previous = lastEventRead.current;
          if (previous && conversation.length >= 100 && conversation[0].id > previous) {
            let cursor = previous;
            const upper = conversation[0].id;
            while (cursor < upper) {
              const missed = await api<EventsPage>(`${assignmentURL}/events?after=${cursor}`, { signal: controller.signal });
              if (controller.signal.aborted) return;
              showEvents(missed.events, !followLatest.current);
              const end = missed.events.at(-1)?.id ?? cursor;
              lastEventRead.current = Math.max(lastEventRead.current, end);
              if (!missed.hasMore || end <= cursor) break;
              cursor = end;
            }
          }
          lastEventRead.current = Math.max(lastEventRead.current, conversation.at(-1)?.id ?? 0);
        }
        if (!controller.signal.aborted) setHistoryError("");
      } catch (cause) {
        if (!controller.signal.aborted) setHistoryError(`补读 Bot 消息暂时失败，正在重试 · ${getError(cause)}`);
      } finally {
        syncingHistory = false;
      }
    };

    const load = async () => {
      loading = true;
      refreshPending = false;
      let delay = 8000;
      try {
        const previousSettings = savedSettings.current;
        const loadedList = await api<BotList>(`${base}/`, { signal: controller.signal });
        if (controller.signal.aborted) return;
        // 旧列表仍可更新对话索引，但可能带着保存前的设置。
        const latestSettings = savedSettings.current;
        const nextList = latestSettings && latestSettings !== previousSettings ? { ...loadedList, ...latestSettings } : loadedList;
        // First-send receipts and staged attachments use the root conversation's draft key.
        const rootDraft = !assignmentId && (submittingMessage.current || mediaUpload.current || readBotSessionValue(draftKey).trim() || readBotSessionValue(draftMediaKey));
        if (!assignmentId && nextList.homeId && !rootDraft) {
          void navigate(`${page}/${encodeURIComponent(nextList.homeId)}`, { replace: true });
          return;
        }
        setList(nextList);
        if (assignmentId) {
          const next = await api<Detail>(assignmentURL, { signal: controller.signal });
          if (controller.signal.aborted) return;
          setDetail(next);
          if (next.active || nextList.enabled && !next.chatNeedsRetry && (next.chatPending || next.queued && next.assignment.state === "open")) delay = 2200;
          latestConversation = next.events.filter(event => event.kind !== "evidence");
          showEvents(latestConversation);
          void syncHistory();
        }
        setSyncFailed(false);
        setError(current => current.startsWith("读取 Bot") ? "" : current);
      } catch (cause) {
        if (!controller.signal.aborted) {
          setSyncFailed(true);
          setError(`读取 Bot 失败 · ${getError(cause)}`);
          delay = 2200;
        }
      } finally {
        loading = false;
        if (!controller.signal.aborted) timer = window.setTimeout(load, refreshPending ? 100 : delay);
      }
    };
    refreshBot.current = () => {
      if (refreshPending) return;
      refreshPending = true;
      if (!loading) {
        window.clearTimeout(timer);
        timer = window.setTimeout(load, 100);
      }
    };
    void load();
    return () => { controller.abort(); window.clearTimeout(timer); refreshBot.current = () => {}; };
  }, [assignmentId, assignmentURL, base, draftKey, draftMediaKey, navigate, page, showEvents]);

  useEffect(() => {
    if (!settingsOpen) return;
    const controller = new AbortController();
    setAgentOptions(undefined);
    setAgentOptionsError("");
    void apiWithTimeout<BotAgentOption[]>(`${base}/agents`, { signal: controller.signal }, 0, 30_000).then(options => {
      if (!controller.signal.aborted) setAgentOptions(options);
    }).catch(cause => {
      if (!controller.signal.aborted) setAgentOptionsError(getError(cause));
    });
    return () => controller.abort();
  }, [base, settingsOpen, agentOptionsRetry]);

  const write = async <T,>(path: string, value: object, method = "POST") => {
    if (currentWrite.current) return;
    const controller = new AbortController();
    currentWrite.current = controller;
    setPending(true);
    setError("");
    try {
      const result = await api<T>(path, { method, body: JSON.stringify(value), signal: controller.signal }, 0);
      if (controller.signal.aborted) return;
      refreshBot.current();
      return result;
    } catch (cause) {
      if (!controller.signal.aborted) setError(getError(cause));
    } finally {
      currentWrite.current = null;
      if (!controller.signal.aborted) setPending(false);
    }
  };

  const saveSettings = async (patch: Partial<BotSettings>) => {
    const settings = await write<BotSettings>(`${base}/settings`, patch, "PUT");
    if (settings) {
      savedSettings.current = settings;
      setList(previous => previous && { ...previous, ...settings });
    }
    return settings;
  };

  const message = async (path: string, text: string, references: string[], requestRef = draftRequest, mediaIds: string[] = []) => {
    const fromDraft = requestRef === draftRequest;
    let request = requestRef.current;
    if (request?.path !== path || request.text !== text || request.taskIds.length !== references.length ||
      request.taskIds.some((id, index) => id !== references[index]) ||
      JSON.stringify(request.mediaIds ?? []) !== JSON.stringify(mediaIds)) {
      request = { id: crypto.randomUUID(), path, text, taskIds: references, mediaIds };
      requestRef.current = request;
      if (fromDraft) writeBotSessionValue(draftRequestKey, JSON.stringify(request));
    }
    const result = await write<Assignment>(path, { text, taskIds: references, clientRequestId: request.id, ...(mediaIds.length ? { mediaIds } : {}) });
    if (result) {
      requestRef.current = undefined;
      if (fromDraft) writeBotSessionValue(draftRequestKey, "");
      if (result.id === assignmentId && (result.state === "stopping" || result.state === "stop_uncertain" || result.state === "stopped")) {
        setStopConfirmation({ state: result.state, version: result.version });
      }
    }
    return result;
  };

  const loadPatch = useCallback(async (taskId?: string, version?: number, note?: string) => {
    previewInvoker.current = document.activeElement instanceof HTMLElement ? document.activeElement : undefined;
    patchRequest.current?.abort();
    const controller = new AbortController();
    patchRequest.current = controller;
    setPatch(undefined);
    setPatchBusy("preview");
    setPatchError("");
    setPreviewOpen(true);
    try {
      const query = taskId ? `?taskId=${encodeURIComponent(taskId)}` : version ? `?version=${version}` : "";
      const value = await apiWithTimeout<Patch>(`${assignmentURL}/changes${query}`, { signal: controller.signal }, 0, 60_000);
      if (!controller.signal.aborted) setPatch({ source: taskId ?? "", value, note });
    } catch (cause) {
      if (!controller.signal.aborted) setPatchError(getError(cause));
    } finally {
      if (!controller.signal.aborted) setPatchBusy(undefined);
    }
  }, [assignmentURL]);

  const linkedResult = Number(search.get("resultVersion"));
  useEffect(() => {
    if (!assignmentId || !Number.isSafeInteger(linkedResult) || linkedResult < 1) return;
    const timer = window.setTimeout(() => void loadPatch(undefined, linkedResult), 0);
    return () => window.clearTimeout(timer);
  }, [assignmentId, linkedResult, loadPatch]);

  const closePreview = () => {
    patchRequest.current?.abort();
    setPatchBusy(undefined);
    setPatch(undefined);
    setPatchError("");
    setPreviewOpen(false);
    window.requestAnimationFrame(() => previewInvoker.current?.focus());
  };

  const downloadFile = (file: Blob, filename: string) => {
    const url = URL.createObjectURL(file);
    const link = document.createElement("a");
    link.href = url;
    link.download = filename;
    link.click();
    window.setTimeout(() => URL.revokeObjectURL(url), 1000);
  };

  const downloadPatch = () => {
    if (!patch?.value.patch) return;
    downloadFile(new Blob([patch.value.patch], { type: "text/x-diff;charset=utf-8" }), patch.source ? "milevia-bot-draft.patch" : `milevia-bot-result-${patch.value.resultVersion}.patch`);
  };

  const downloadWorkspace = async () => {
    if (!patch) return;
    patchRequest.current?.abort();
    const controller = new AbortController();
    patchRequest.current = controller;
    setPatchBusy("workspace");
    setPatchError("");
    try {
      const query = patch.source ? new URLSearchParams({
        taskId: patch.source,
        candidateId: patch.value.candidateId ?? "",
        generation: String(patch.value.generation),
      }) : new URLSearchParams({ version: String(patch.value.resultVersion) });
      const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(120_000)]);
      const response = await fetch(apiURL(`${assignmentURL}/workspace?${query}`), { headers: sessionHeaders(), signal });
      if (!response.ok) {
        const failure: { error?: string } | undefined = await response.json().catch(() => undefined);
        throw new Error(failure?.error || `无法导出工作副本（${response.status}）`);
      }
      const file = await response.blob();
      if (!controller.signal.aborted) downloadFile(file, patch.source ? "milevia-bot-draft.zip" : `milevia-bot-result-${patch.value.resultVersion}.zip`);
    } catch (cause) {
      if (!controller.signal.aborted) setPatchError(getError(cause));
    } finally {
      if (!controller.signal.aborted) setPatchBusy(undefined);
    }
  };

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (!canSubmit || currentWrite.current || submittingMessage.current) return;
    submittingMessage.current = true;
    setSendingMessage(true);
    try {
      const answering = !!replyPath && !stopMessage;
      const references = canSend && !answering && !stopMessage ? taskIDs : [];
      const path = answering ? replyPath : assignmentId ? `${assignmentURL}/messages` : `${base}/assignments`;
      const result = await message(path, draft, references, draftRequest, stopMessage ? [] : media.map(part => part.id));
      if (!result) {
        if (references.length) setBoardRetry(retry => retry + 1);
        return;
      }
      if (result.id === assignmentId) setSubmittedVersion(result.version);
      const currentDraft = composeInput.current?.value ?? draft;
      writeBotSessionValue(draftKey, currentDraft === draft ? "" : currentDraft);
      if (!answering) {
        writeBotSessionValue(draftTasksKey, "");
        setTaskIDs([]);
      }
      writeBotSessionValue(draftQuestionKey, "");
      setReplyQuestionId("");
      if (!stopMessage) {
        writeBotSessionValue(draftMediaKey, "");
        setMedia([]);
        setMediaFiles({});
      }
      setDraft(current => current === draft ? "" : current);
      setPickerOpen(false);
      if (result.id !== assignmentId) {
        void navigate(`${page}/${encodeURIComponent(result.id)}`, { replace: true });
      } else {
        goToLatest();
        composeInput.current?.focus();
      }
    } finally {
      submittingMessage.current = false;
      setSendingMessage(false);
    }
  };

  // A read that started before the stop may return after its receipt.
  const confirmedStop = detail && stopConfirmation && detail.assignment.version < stopConfirmation.version ? stopConfirmation : undefined;
  const state = confirmedStop?.state ?? detail?.assignment.state;
  const active = confirmedStop ? confirmedStop.state !== "stopped" : !!detail?.active;
  const workActive = active && (detail?.workActive ?? !detail?.chatActive);
  const pinnedFolder = detail?.assignment.revision?.startsWith("folder:");
  const folderMode = detail?.assignment.revision ? pinnedFolder : list?.source === "folder";
  const sourceError = pinnedFolder ? "" : list?.sourceError;
  const canSend = list?.supported && list.enabled && !sourceError && (!assignmentId || !!detail);
  const hasMediaWork = detail?.events.some(event => event.media?.some(part => part.state === "queued" || part.state === "processing"));
  const canStop = list?.supported && (active || !confirmedStop && hasMediaWork);
  const stopMessage = !!canStop && botStopCommand.test(draft);
  const canReply = canSend && !!assignmentId && (state === "open" || state === "paused");
  const replyQuestion = detail?.questions.find(question => question.id === replyQuestionId);
  const replyPath = replyQuestionId ? `${assignmentURL}/questions/${encodeURIComponent(replyQuestionId)}/answer` : "";
  const canRetryAnswer = !!replyPath && draftRequest.current?.path === replyPath && draftRequest.current.text === draft;
  const canSubmit = stopMessage || (!!canSend && !uploading && (!!draft.trim() || media.length > 0) && (!replyQuestionId || !!canReply && (!!replyQuestion || canRetryAnswer)));
  const addMedia = async (files: File[]) => {
    if (!canSend || pending || mediaUpload.current || !files.length) return;
    if (media.length + files.length > botMediaCount || media.reduce((sum, file) => sum + file.size, 0) + files.reduce((sum, file) => sum + file.size, 0) > botMediaBytes) {
      setError("每条消息最多添加 8 个附件，总计不能超过 32 MiB。");
      return;
    }
    const controller = new AbortController();
    mediaUpload.current = controller;
    setUploading(true);
    setError("");
    try {
      for (const file of files) {
        const item = await uploadBotMedia(base, assignmentId ?? "", file, controller.signal);
        if (controller.signal.aborted) return;
        setMedia(current => [...current, item]);
        setMediaFiles(current => ({ ...current, [item.id]: file }));
      }
    } catch (cause) {
      if (!controller.signal.aborted) setError(getError(cause));
    } finally {
      if (mediaUpload.current === controller) mediaUpload.current = undefined;
      if (!controller.signal.aborted) setUploading(false);
    }
  };
  const startReply = (question: Question) => {
    setReplyQuestionId(question.id);
    setPickerOpen(false);
    composeInput.current?.focus();
  };
  const isHistory = !!(assignmentId && list && list.homeId !== assignmentId);
  const openNewConversation = async () => {
    if (!canSend || !assignmentId || isHistory || currentWrite.current || submittingMessage.current) return;
    const command = folderMode ? "从当前目录开启新对话" : "开启新对话";
    const result = await message(`${assignmentURL}/messages`, command, [], newConversationRequest);
    if (result) void navigate(`${page}/${encodeURIComponent(result.id)}`, { replace: true });
  };
  const composePlaceholder = !canSend ? "发送「立即停止」结束当前执行"
    : replyQuestionId ? "输入这条问题的答复"
    : taskIDs.length ? "输入消息，已附带看板任务"
    : canStop ? "单独发送「立即停止」可结束执行"
    : detail?.questions.length ? "可直接回答，或在问题下选择「回复」"
    : isHistory ? "给 Bot 的消息" : "把想做的事告诉我";
  useLayoutEffect(() => {
    if (pickerOpen) referencePicker.current?.focus();
  }, [pickerOpen]);
  const total = detail?.tasks.filter(task => task.state !== "cancelled").length ?? 0;
  const done = detail?.tasks.filter(task => task.state === "done").length ?? 0;
  const allDone = total > 0 && done === total;
  const goals = detail?.goalReview ?? [];
  const acceptanceChecks = detail?.acceptanceChecks ?? [];
  const nextAcceptance = acceptanceChecks.find(check => check.state !== "passed");
  const pendingVerification = detail?.resultDeliverable === false && !!detail.assignment.resultVersion ||
    goals.some(goal => !goal.finding || !goal.checkIds.length);
  const acceptanceMessage = pendingVerification && acceptanceChecks.length
    ? nextAcceptance ? `${nextAcceptance.state === "pending" ? "待验收" : acceptanceLabels[nextAcceptance.state]} · ${nextAcceptance.behavior}` : "验收检查已通过，等待确认最终成果。"
    : undefined;
  const completed = allDone && !pendingVerification;
  const candidateResult = !!detail?.assignment.resultVersion && (detail.resultDeliverable === false ||
    (detail.resultDeliverable === undefined && goals.length > 0 && (!completed || !!detail.questions.length)));
  const historicalPatch = !!patch && !patch.source && !!detail && patch.value.resultVersion < detail.assignment.resultVersion;
  const patchLabel = historicalPatch ? "历史补丁" : patch?.value.resultVersion !== detail?.assignment.resultVersion ? "补丁"
    : candidateResult ? "候选补丁" : "交付补丁";
  const blocked = detail?.tasks.some(task => task.state === "blocked" || task.state === "waiting_dependency" || task.state === "board_changed");
  const stopping = state === "stopping" || state === "stop_uncertain";
  const uncertain = stopping || state === "uncertain";
  const heartbeatStale = useBotHeartbeatStale(detail?.activity, active && !uncertain);
  const chatHeartbeatStale = useBotHeartbeatStale(detail?.chatActivity, workActive && !!detail?.chatActive && !uncertain);
  const stale = active && !uncertain && (syncFailed || heartbeatStale || detail?.checkExitPending || detail?.activity?.turnState === "unknown");
  const staleMessage = syncFailed ? "暂未同步到最新状态，正在重试。"
    : detail?.checkExitPending ? "正在确认验证进程是否退出。" : "暂未收到运行心跳，正在确认。";
  const accepted = !!detail && detail.assignment.version < submittedVersion;
  const queued = !confirmedStop && !!list?.enabled && !detail?.chatNeedsRetry && !!(accepted || detail?.chatPending || state === "open" && detail?.queued);
  const awaitingReply = !!detail?.questions.length && !active && !queued;
  let chatProgress = "";
  if (workActive && !uncertain) {
    if (chatHeartbeatStale || detail?.chatActivity?.turnState === "unknown") chatProgress = "Bot 回复状态暂待确认";
    else if (detail?.chatActive) chatProgress = "Bot 正在回复";
    else if (detail?.chatNeedsRetry) chatProgress = "上一条消息已保留";
    else if (list?.enabled && (accepted || detail?.chatPending)) chatProgress = "Bot 已收到，等待回复";
  }
  let progress = "";
  if (uncertain) progress = stateLabels[state ?? ""];
  else if (stale) progress = "运行状态暂待确认";
  else if (active && detail?.parallelTasks && !detail.chatActive) progress = "两项任务并行执行中";
  else if (active) progress = botActivityLabel(detail?.activity?.phase) ?? (detail?.chatActive ? "Bot 正在回复" : "Agent 正在执行");
  else if (sendingMessage) progress = "正在发送";
  else if (detail?.chatNeedsRetry && list?.enabled) progress = "上一轮未完成，消息已保留";
  else if (detail?.serviceWaiting) progress = "服务暂忙，将自动接续";
  else if (queued) progress = "等待执行";
  else if (state === "stopped") progress = stateLabels.stopped;
  else if (awaitingReply) progress = "等你回答";
  else if (detail?.activity?.failed) progress = "执行失败";
  else if (detail?.activity?.turnState === "interrupted" && state === "open" && !completed && !blocked) progress = "执行中断";
  else if (state === "paused") progress = stateLabels.paused;
  else if (allDone && pendingVerification) progress = "组合验收待核对";
  else if (completed) progress = goals.length ? "组合验收通过" : "任务已完成";
  else if (blocked) progress = detail?.assignment.resultVersion ? "部分完成" : "有任务阻塞";
  const showActivity = canStop || !!progress && (active || sendingMessage || queued || !!detail?.activity || pendingVerification);
  const visibleActivity = detail?.checkExitPending || !active && (sendingMessage || queued) ? undefined : detail?.activity;
  const progressTone = progress === "执行失败" ? "error" : stale || uncertain || detail?.chatNeedsRetry ? "attention"
    : active ? detail?.activity?.phase ?? "working" : awaitingReply || blocked ? "attention" : completed ? "done" : "idle";
  const taskTitles = new Map(detail?.tasks.map(task => [task.id, task.title]));
  const stopWork = canStop && assignmentId ? () => {
    if (currentWrite.current || uncertain && state !== "uncertain") return;
    void message(`${assignmentURL}/messages`, "立即停止", [], stopRequest);
  } : undefined;
  const questionKey = (task: string | undefined, text: string) => JSON.stringify([task || "", text]);
  const pendingQuestions = new Map<string, Question | null>();
  for (const question of detail?.questions ?? []) {
    const key = questionKey(question.taskId, question.text);
    pendingQuestions.set(key, pendingQuestions.has(key) ? null : question);
  }
  const questionEvents = new Map(events.filter(event => event.kind === "question").map(event => [questionKey(event.taskId, event.text), event.id]));
  const missingQuestions = detail?.questions.filter(question => {
    const key = questionKey(question.taskId, question.text);
    return !pendingQuestions.get(key) || !questionEvents.has(key);
  }) ?? [];
  const hasMessages = events.length > 0 || missingQuestions.length > 0;
  const evidence = detail?.events.filter(event => event.kind === "evidence") ?? [];
  const patchText = patch?.value.patch ?? "";
  const missingTaskIDs = boardTasks ? taskIDs.filter(id => !boardTasks.some(task => task.id === id)) : [];
  const patchPreview = patchText.slice(0, PATCH_PREVIEW_LIMIT).split("\n", 1601);
  const patchTruncated = patchText.length > PATCH_PREVIEW_LIMIT || patchPreview.length > 1600;

  const loadOlder = async () => {
    if (!events[0] || olderBusy) return;
    const controller = new AbortController();
    olderRequest.current = controller;
    setOlderBusy(true);
    try {
      const result = await api<EventsPage>(`${assignmentURL}/events?before=${events[0].id}`, { signal: controller.signal });
      if (!controller.signal.aborted) {
        showEvents(result.events, true);
        setOlderEnd(!result.hasMore);
      }
    } catch (cause) {
      if (!controller.signal.aborted) setError(getError(cause));
    } finally {
      if (!controller.signal.aborted) setOlderBusy(false);
    }
  };
  const history = list?.assignments.filter(item => item.id !== list.homeId) ?? [];
  const selectedAgent = agentDraft ?? list?.agentId ?? "claude-code";
  const selectedAgentOption = agentOptions?.find(option => option.id === selectedAgent);
  const agentChanged = agentDraft !== undefined && agentDraft !== list?.agentId;
  const rulesChanged = rulesDraft !== undefined && rulesDraft !== list?.rules;
  const conversationAgentId = detail?.assignment.agentId;
  const conversationAgentName = agentOptions?.find(option => option.id === conversationAgentId)?.name
    ?? agentCatalog.find(agent => agent.id === conversationAgentId)?.name ?? conversationAgentId;

  const hasWorkDetails = Boolean(detail && (detail.tasks.length || detail.assignment.resultVersion || detail.checks?.length || evidence.length || detail.usage));
  const enableBot = () => void saveSettings({ enabled: true });
  const title = isHistory && detail ? detail.assignment.title : "项目 Bot";
  function goToLatest() {
    prependAnchor.current = undefined;
    const timeline = scrollArea.current;
    if (timeline) timeline.scrollTop = timeline.scrollHeight;
    followLatest.current = true;
    setAtLatest(true);
  }

  return <section className="workspace-tab-panel project-bot" id="workspace-panel-bots" role="tabpanel" aria-labelledby="workspace-tab-bots">
    <div className="project-bot-frame">
      <header className="project-bot-header" ref={header} onBlur={event => {
        const menu = event.target.closest<HTMLDetailsElement>(".project-bot-menu[open]");
        if (menu && event.relatedTarget && !menu.contains(event.relatedTarget)) menu.open = false;
      }} onKeyDown={event => {
        if (event.key !== "Escape") return;
        const menu = event.currentTarget.querySelector<HTMLDetailsElement>(".project-bot-menu[open]");
        if (menu) {
          menu.open = false;
          menu.querySelector("summary")?.focus();
        }
      }}>
        <div className="project-bot-identity">
          <span className="project-bot-mark"><BotIcon name="bot" /></span>
          <div className="project-bot-heading">
            <h2 title={isHistory ? title : undefined}>{title}</h2>
            <div className="project-bot-heading-status">
              <span className="project-bot-progress" role="status" data-tone={progressTone} data-live={active && !stale && !uncertain || undefined}>{progress}</span>
              <span className="project-bot-progress" role="status" data-tone="replying">{chatProgress !== progress && chatProgress}</span>
              {conversationAgentName && <span className="project-bot-current-agent" title="当前对话的 Agent">{conversationAgentName}</span>}
            </div>
          </div>
        </div>
        <div className="project-bot-controls">
          {list?.supported && !list.enabled && hasMessages && <button className="primary" type="button" disabled={pending} onClick={enableBot}>开启试验</button>}
          {list?.supported && list.enabled && detail && state === "paused" && !workActive && <button className="secondary" type="button" disabled={pending} onClick={() => {
            void write(`${assignmentURL}/control`, { action: "resume", version: detail.assignment.version });
          }}>继续工作</button>}
          {isHistory ? <Link className="project-bot-control" to={page}>主对话</Link> :
            canSend && assignmentId && <button className="secondary" type="button" disabled={pending || sendingMessage} onClick={() => void openNewConversation()}><BotIcon name="plus" />新对话</button>}
          {!!history.length && <details className="project-bot-menu" name="project-bot-panels">
            <summary className="project-bot-control"><BotIcon name="history" />历史对话</summary>
            <div className="project-bot-menu-panel project-bot-history">
              {history.map(item => <Link className="project-bot-assignment" key={item.id} aria-current={assignmentId === item.id ? "page" : undefined} to={`${page}/${encodeURIComponent(item.id)}`}>{item.title}</Link>)}
            </div>
          </details>}
          {detail && hasWorkDetails && <details className="project-bot-menu" name="project-bot-panels">
            <summary className="project-bot-control"><BotIcon name="work" />工作详情</summary>
            <div className="project-bot-menu-panel project-bot-work">
              {detail.usage && <section aria-label="对话 Token 用量">
                <h3>对话 Token 用量</h3>
                <ProjectBotTokenUsage usage={detail.usage} />
                <p>已记录的 {detail.usage.recordedTurns} 个回合中，{detail.usage.reportedTurns} 个有用量回执。</p>
              </section>}
              {!!detail.tasks.length && <section aria-label="任务详情">
                <h3>任务</h3>
                <ul>{detail.tasks.map(task => <li key={task.id}><span>{task.title}</span><small className="project-bot-task-state" data-state={task.state}>{stateLabels[task.state] ?? task.state}</small>
                  {task.hasDraft && <button className="secondary" type="button" disabled={!!patchBusy} onClick={() => void loadPatch(task.id)}>查看草稿</button>}
                </li>)}</ul>
              </section>}
              {!!detail.assignment.resultVersion && <section aria-label={candidateResult ? "候选成果" : "交付成果"}>
                <h3>第 {detail.assignment.resultVersion} 版成果</h3>
                {acceptanceChecks.length > 0 ? <details className="project-bot-check">
                  <summary>{acceptanceChecks.filter(check => check.state === "passed").length} / {acceptanceChecks.length} 项验收检查已通过</summary>
                  <ul>{acceptanceChecks.map((check, index) => <li key={index}>
                    <span>{check.behavior}</span><small className="project-bot-task-state" data-state={check.state}>{acceptanceLabels[check.state]}</small>
                  </li>)}</ul>
                </details> : !!goals.length && <details className="project-bot-check">
                  <summary>{goals.filter(goal => !!goal.finding).length} / {goals.length} 项已核对组合结果</summary>
                  {goals.map(goal => <div key={goal.taskId}>
                    <strong>{taskTitles.get(goal.taskId) ?? "代码任务"}</strong>
                    <p>{goal.instruction}</p>
                    <p>{goal.finding || (goal.checkIds.length ? "等待核对用户场景" : "当前组合版本缺少通过的检查")}</p>
                  </div>)}
                </details>}
                <ul>{detail.changes?.map(file => <li key={file.path}><code>{file.path}</code>{file.deleted && <small>删除</small>}</li>)}</ul>
                <button className="secondary" type="button" disabled={!!patchBusy} onClick={() => void loadPatch(undefined, detail.assignment.resultVersion)}>{candidateResult ? "查看候选补丁" : "查看交付补丁"}</button>
              </section>}
              {!!detail.checks?.length && <section aria-label="验证回执">
                <h3>验证回执</h3>
                {detail.checks.map(check => <details className="project-bot-check" key={check.id}><summary>{check.reviewer ? "独立复核" : "Agent 检查"} · {stateLabels[check.state] ?? check.state}{check.current ? " · 当前成果" : ""}</summary>
                  <code>{formatBotCheckCommand(check.command)}</code><pre tabIndex={0} aria-label="检查输出">{check.output || "暂无输出"}</pre>
                </details>)}
              </section>}
              {!!evidence.length && <details><summary>已读取的文件</summary><ul>{evidence.map(event => <li key={event.id}><code>{event.text}</code></li>)}</ul></details>}
            </div>
          </details>}
          {list?.supported && <details className="project-bot-menu" name="project-bot-panels" onToggle={event => setSettingsOpen(event.currentTarget.open)}>
            <summary className="project-bot-control"><BotIcon name="settings" />设置</summary>
            <div className="project-bot-menu-panel">
              <form className="project-bot-rules" onSubmit={async event => {
                event.preventDefault();
                if ((!rulesChanged && !agentChanged) || (agentChanged && !selectedAgentOption?.available)) return;
                if (await saveSettings({
                  rules: rulesChanged ? rulesDraft : undefined,
                  agentId: agentChanged ? agentDraft : undefined,
                })) {
                  setRulesDraft(undefined);
                  setAgentDraft(undefined);
                }
              }}>
                <span className="project-bot-agent-label" id="project-bot-agent-label">执行 Agent</span>
                <CustomSelect id="project-bot-agent" aria-label="执行 Agent" aria-describedby="project-bot-agent-note" value={selectedAgent} disabled={pending || !agentOptions} onChange={value => setAgentDraft(value)} options={[...(!selectedAgentOption ? [{ value: selectedAgent, label: agentOptions ? "当前选项不可用" : agentOptionsError ? "读取失败" : "正在检查…" }] : []), ...(agentOptions?.map(option => ({ value: option.id, label: (option.name) + (option.available ? "" : `（${option.reason || "不可用"}）`), disabled: !option.available })) ?? [])]} />

                <p className="project-bot-agent-note" id="project-bot-agent-note">从新对话生效。{selectedAgent === "codex" ? "使用本机 Codex 的 OpenAI 服务配置与凭据。" : "额度沿用所选 Agent 的本机配置。"}
                  {conversationAgentName && conversationAgentId !== selectedAgent && `当前对话使用 ${conversationAgentName}。`}
                  {selectedAgentOption?.reason && ` ${selectedAgentOption.reason}。`}
                </p>
                {agentOptionsError && <div className="project-bot-picker-error"><span role="alert">{agentOptionsError}</span>
                  <button className="secondary" type="button" onClick={() => setAgentOptionsRetry(retry => retry + 1)}>重试</button>
                </div>}
                <label>项目规则和偏好<textarea rows={4} maxLength={4000} disabled={pending} value={rulesDraft ?? list.rules} onChange={event => setRulesDraft(event.target.value)} /></label>
                <div className="project-bot-settings-actions">
                  {list.enabled && <button className="secondary" type="button" disabled={pending} onClick={async event => {
                    const menu = event.currentTarget.closest("details");
                    if (await saveSettings({ enabled: false })) {
                      if (menu?.open) {
                        menu.open = false;
                        menu.querySelector("summary")?.focus();
                      }
                    }
                  }}>关闭试验</button>}
                  <button className="primary" type="submit" disabled={pending || (!rulesChanged && !agentChanged) || (agentChanged && !selectedAgentOption?.available)}>保存设置</button>
                </div>
              </form>
              {settingsOpen && <ProjectBotMediaSettings base={base} />}
              <details className="project-bot-memory-panel" onToggle={event => setMemoryOpen(event.currentTarget.open)}>
                <summary>项目记忆</summary>
                {settingsOpen && memoryOpen && <ProjectBotMemory base={base} conversationPath={page} correction={memoryCorrection} />}
              </details>
            </div>
          </details>}
        </div>
      </header>
      <div className="project-bot-feed">
        <div className="project-bot-timeline" role="region" aria-label="Bot 对话" tabIndex={0} ref={scrollArea}
          onScroll={event => {
            const node = event.currentTarget;
            const end = node.scrollHeight - node.clientHeight - node.scrollTop < 50;
            followLatest.current = end;
            setAtLatest(end);
          }}>
          {sourceError && <p className="project-bot-notice is-warning" role="status">{sourceError}</p>}
          {canSend && folderMode && <p className="project-bot-notice">{pinnedFolder
            ? "本对话使用固定目录快照。可发送「检查目录变化」，或「从当前目录开启新对话」。"
            : "Bot 会创建目录快照，修改和测试在独立副本中进行。"}</p>}
          {canSend && !list?.code && <p className="project-bot-notice">可提问和调查代码。修改代码需要通过本机隔离检查。</p>}
          {!hasMessages && (!sourceError || !list?.enabled || syncFailed) && <div className="project-bot-empty">
            {list && !list.supported ? <><h3>当前项目无法使用 Bot</h3><p>项目 Bot 支持 Windows 本机项目。</p></>
            : list && !list.enabled ? <><h3>启用项目 Bot</h3><p>在对话中调查代码、引用看板任务，或安排 Bot 执行和验证。</p><button className="primary" type="button" disabled={pending} onClick={enableBot}>开启试验</button></>
            : canSend ? <><h3>想让 Bot 帮你做什么？</h3><p>可以直接提问，或描述要执行的任务。</p>
              <button className="secondary project-bot-example" type="button" disabled={pending || !!draft} onClick={() => {
                setDraft(EXAMPLE_MESSAGE);
                composeInput.current?.focus();
              }}>试试「{EXAMPLE_MESSAGE}」</button>
            </> : syncFailed ? <><h3>暂时无法读取对话</h3><button className="secondary" type="button" onClick={() => refreshBot.current()}>重试</button></>
            : <p role="status">正在加载对话…</p>}
          </div>}
          {(detail?.events.filter(event => event.kind !== "evidence").length ?? 0) >= 100 && !olderEnd &&
            <button className="secondary project-bot-older" type="button" disabled={olderBusy} onClick={() => void loadOlder()}>{olderBusy ? "正在读取…" : "读取较早消息"}</button>}
          {events.map(event => {
            const key = questionKey(event.taskId, event.text);
            const question = event.kind === "question" && questionEvents.get(key) === event.id ? pendingQuestions.get(key) : undefined;
            return <ProjectBotMessage key={event.id} event={event} mediaBase={assignmentURL} taskTitle={event.taskId ? taskTitles.get(event.taskId) : undefined}
              waiting={!!question} replyBusy={pending} onReply={question && canReply ? () => startReply(question) : undefined}
              patchBusy={!!patchBusy} onArtifact={(version, note) => void loadPatch(undefined, version, note)} />;
          })}
          {missingQuestions.map(question => <ProjectBotMessage key={question.id}
            event={{ kind: "question", text: question.text }} waiting patchBusy={false}
            taskTitle={question.taskId ? taskTitles.get(question.taskId) : undefined}
            replyBusy={pending} onReply={canReply ? () => startReply(question) : undefined} />)}
        </div>
        {!atLatest && <button className="secondary project-bot-latest" type="button" onClick={() => {
          goToLatest();
          scrollArea.current?.focus({ preventScroll: true });
        }}><BotIcon name="down" />回到最新消息</button>}
      </div>
      {(error || historyError) && <div className="project-bot-errors">
        {error && <p className="project-bot-error" role="alert">{error}</p>}
        {historyError && <p className="project-bot-error" role="alert">{historyError}</p>}
      </div>}
      {showActivity && <ProjectBotActivity key={visibleActivity?.turnId ?? "pending"} activity={visibleActivity}
        label={!active && (queued || sendingMessage) ? progress : "本轮活动"}
        active={active && !uncertain} stopping={stopping} pendingStop={pending} stale={stale} staleMessage={staleMessage}
        acceptanceMessage={acceptanceMessage} taskTitles={taskTitles} completed={done} total={total} onStop={stopWork} />}
      {(canSend || canStop) && <form className="project-bot-compose" onSubmit={submit} onDragOver={event => {
        if (event.dataTransfer.types.includes("Files")) event.preventDefault();
      }} onDrop={event => {
        if (!event.dataTransfer.files.length) return;
        event.preventDefault();
        void addMedia(Array.from(event.dataTransfer.files));
      }} onKeyDown={event => {
        if (!pickerOpen || !canSend || event.key !== "Escape" || event.nativeEvent.isComposing) return;
        event.preventDefault();
        setPickerOpen(false);
        referenceTrigger.current?.focus();
      }}>
        {replyQuestionId && <div className="project-bot-reply-target" aria-live="polite">
          <div>
            <strong>{replyQuestion?.taskId && taskTitles.has(replyQuestion.taskId) ? `回复 · ${taskTitles.get(replyQuestion.taskId)}` : "回复问题"}</strong>
            <p>{replyQuestion?.text ?? (canRetryAnswer ? "可重试发送以确认答复是否已保存。" : "这条问题已关闭，可以取消回复。")}</p>
          </div>
          <button className="secondary" type="button" disabled={pending} onClick={() => { setReplyQuestionId(""); composeInput.current?.focus(); }}>取消回复</button>
        </div>}
        {canSend && !replyQuestionId && pickerOpen && <fieldset ref={referencePicker} tabIndex={-1} className="project-bot-reference-picker" id="project-bot-task-picker">
          <legend>选择看板任务</legend>
          {boardError && <div className="project-bot-picker-error">
            <span role="alert">{boardError}</span><button className="secondary" type="button" onClick={() => setBoardRetry(retry => retry + 1)}>重试</button>
          </div>}
          {missingTaskIDs.length > 0 && <div className="project-bot-picker-error">
            <span>有 {missingTaskIDs.length} 项引用已不在看板</span>
            <button className="secondary" type="button" disabled={pending} onClick={() => setTaskIDs(ids => ids.filter(id => !missingTaskIDs.includes(id)))}>移除失效引用</button>
          </div>}
          {boardTasks?.map(item => {
            const duplicateTitle = (boardTitleCounts.get(item.title.toLowerCase()) ?? 0) > 1;
            const description = duplicateTitle ? item.description?.trim().replace(/\s+/g, " ") : undefined;
            const snippet = description && (description.length > 100 ? `${description.slice(0, 100)}…` : description);
            return <label key={item.id}>
              <input type="checkbox" checked={taskIDs.includes(item.id)} disabled={pending || taskIDs.length >= TASK_REFERENCE_LIMIT && !taskIDs.includes(item.id)} onChange={event => setTaskIDs(ids => event.target.checked ? [...ids, item.id] : ids.filter(id => id !== item.id))} />
              <span>{item.title}{duplicateTitle && <small>{snippet && `${snippet} · `}任务编号 {item.id.slice(0, 8)}</small>}</span>
            </label>;
          })}
          {!boardTasks && !boardError && <p role="status">正在读取看板…</p>}
          {boardTasks?.length === 0 && missingTaskIDs.length === 0 && <p>看板还没有任务。</p>}
        </fieldset>}
        {(media.length > 0 || uploading) && <div className="project-bot-media-drafts" aria-label="待发送附件">
          {media.map(item => <BotMediaDraft key={item.id} item={item} file={mediaFiles[item.id]} disabled={pending || uploading} remove={() => {
            setMedia(current => current.filter(part => part.id !== item.id));
            setMediaFiles(current => { const next = { ...current }; delete next[item.id]; return next; });
            const query = new URLSearchParams({ assignment: assignmentId ?? "" });
            void api(`${base}/media/${encodeURIComponent(item.id)}?${query}`, { method: "DELETE" }, 0).catch(() => undefined);
          }} />)}
          {uploading && <><span role="status">正在上传附件…</span><button type="button" className="secondary" onClick={() => {
            mediaUpload.current?.abort();
            setUploading(false);
          }}>取消上传</button></>}
        </div>}
        <textarea ref={composeInput} aria-label="给 Bot 的消息" placeholder={composePlaceholder} value={draft} maxLength={8000} disabled={!assignmentId && pending} onChange={event => setDraft(event.target.value)}
          onPaste={event => {
            const files = Array.from(event.clipboardData.files);
            if (!files.length) return;
            event.preventDefault();
            void addMedia(files);
          }}
          onKeyDown={event => {
            if (event.key === "Enter" && !event.shiftKey && !event.nativeEvent.isComposing && event.keyCode !== 229) {
              event.preventDefault();
              if (canSubmit && !pending) event.currentTarget.form?.requestSubmit();
            }
          }} />
        <div className="project-bot-compose-actions">
          {canSend && <><button className="secondary project-bot-reference" type="button" disabled={pending || uploading} onClick={() => attachmentPicker.current?.click()}>添加附件</button>
            <input hidden type="file" multiple ref={attachmentPicker} onChange={event => {
              const files = Array.from(event.currentTarget.files ?? []);
              event.currentTarget.value = "";
              void addMedia(files);
            }} /></>}
          {canSend && !replyQuestionId && <button ref={referenceTrigger} className="secondary project-bot-reference" type="button" aria-expanded={pickerOpen} aria-controls={pickerOpen ? "project-bot-task-picker" : undefined} disabled={pending} onClick={() => setPickerOpen(open => !open)}><BotIcon name="reference" />引用任务{taskIDs.length ? ` (${taskIDs.length})` : ""}</button>}
          <span className="project-bot-shortcuts"><kbd>Enter</kbd> 发送 <span aria-hidden="true">·</span> <kbd>Shift</kbd> + <kbd>Enter</kbd> 换行</span>
          <button className="primary project-bot-send" type="submit" disabled={pending || sendingMessage || !canSubmit}>{sendingMessage ? "正在发送…" : pending ? "请稍候…" : "发送"}<BotIcon name="send" /></button>
        </div>
      </form>}
    </div>
    <dialog ref={preview} className="project-bot-dialog" aria-labelledby="project-bot-preview-title" onClose={closePreview}>
      <div className="project-bot-dialog-inner">
        <header>
          <h3 id="project-bot-preview-title">{patch ? patch.source ? "候选草稿" : `第 ${patch.value.resultVersion} 版${patchLabel}` : "补丁预览"}</h3>
          <button className="secondary" type="button" onClick={() => preview.current?.close()}>关闭预览</button>
        </header>
        {patchError && <p className="project-bot-error" role="alert">{patchError}</p>}
        {patchBusy === "preview" && <p className="project-bot-note" role="status">正在生成补丁…</p>}
        {patch && <>
          {historicalPatch && <p className="project-bot-note">{patch.note || `当前成果为第 ${detail.assignment.resultVersion} 版。`}</p>}
          <pre className="project-bot-patch" tabIndex={0} aria-label="补丁内容">{patchText ? patchPreview.slice(0, 1600).map((line, index) =>
            <span key={index} className={line.startsWith("+") && !line.startsWith("+++") ? "is-add" : line.startsWith("-") && !line.startsWith("---") ? "is-remove" : undefined}>{line}{"\n"}</span>)
            : "当前没有文件差异"}</pre>
          {patchTruncated && <p className="project-bot-note">这里只显示补丁的开头，下载可获取完整内容。</p>}
          <footer>
            <button className="secondary" type="button" disabled={!patch.value.patch} onClick={downloadPatch}>下载补丁</button>
            <button className="primary" type="button" disabled={!!patchBusy} onClick={() => void downloadWorkspace()}>{patchBusy === "workspace" ? "正在生成工作副本…" : "下载工作副本"}</button>
          </footer>
        </>}
      </div>
    </dialog>
  </section>;
}
