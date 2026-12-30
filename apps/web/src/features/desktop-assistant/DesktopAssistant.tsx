import { useEffect, useRef, useState } from "react";
import { invoke } from "@tauri-apps/api/core";
import { listen } from "@tauri-apps/api/event";
import { api, type APIError } from "../../lib/api";
import { permissionCopy } from "../../lib/agent-registry";
import { apiURL, sessionHeaders } from "../../lib/runtime";
import type { MessageAttachment, PermissionMode, Project } from "../../lib/types";
import CustomSelect from "../../components/CustomSelect";
import { FILE_UPLOAD_LIMIT, uploadFiles } from "../files/file-upload";
import { audioPlayer, bytes64, decode64, microphone, prepareMicrophone, waitForIceGathering, wave } from "./media";
import "./desktop-assistant.css";

type WindowChoice = { id: string; title: string };
type NativeStatus = { target?: WindowChoice; stopAvailable: boolean; talkAvailable: boolean; applyAvailable: boolean; talkActive: boolean };
type Rect = [number, number, number, number];
type Control = { name: string; bounds: Rect; actions: string[] };
type Inspection = { id: string; controls: Control[] };
type Timing = { operation: string; durationMs: number; succeeded: boolean };
type Proposal = { id?: string; description: string; text?: string; bounds?: Rect; windowBounds?: Rect };
type Conversation = { id: string; title: string; agentId: string; status: string; isOrchestration?: boolean };
type Target = { projectId: string; workspaceId: string; path: string; runner: string; agent: string; policy: string };
type Handoff = {
  id: string; retryKey: string; targetDigest: string; conversationId: string; target: Target; content: string;
  jpeg?: string; imageDigest?: string; restored?: boolean; legacyRetryKey?: string;
};
type PendingHandoff = Pick<Handoff, "id" | "imageDigest"> & { targetDigest?: string };
type ConversationPage = { items: Conversation[]; nextCursor?: string };
type LiveKind = "gemini" | "openai";
type GeminiPacket = {
  serverContent?: {
    interrupted?: boolean;
    outputTranscription?: { text?: string };
    inputTranscription?: { text?: string };
    modelTurn?: { parts?: Array<{ inlineData?: { data?: string } }> };
  };
  toolCallCancellation?: unknown;
};
type OpenAILiveEvent = {
  type?: string; delta?: string; start_ms?: number; end_ms?: number; offset_ms?: number;
  delegation?: { id?: string; target?: string };
};
type RecordingSource = "shortcut" | "keyboard" | number;
type Recording = { source: RecordingSource; draftVersion: number; capture?: Awaited<ReturnType<typeof microphone>>; chunks: Int16Array[]; timer?: number; finishing?: boolean };
type LiveSession = { id: string; abort: AbortController; close?: () => void; player?: ReturnType<typeof audioPlayer> };

const call = <T,>(type: string, data: Record<string, unknown> = {}) =>
  invoke<T>("desktop_assistant", { request: { type, ...data } });

const asError = (cause: unknown) => cause instanceof Error ? cause.message : String(cause);
async function fingerprint(value: string) {
  return bytes64(new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(value))));
}

const attachmentFolder = ".milevia-attachments";
const screenshotPath = (id: string) => `${attachmentFolder}/desktop-${id}.jpg`;

function attachmentWorkspace(target: Target, conversationId: string) {
  const workspaceId = target.workspaceId || `project-shared:${target.projectId}`;
  const filesystem = `/api/projects/${encodeURIComponent(target.projectId)}/fs`;
  const query = new URLSearchParams({ workspaceId, expectedRunner: target.runner, expectedWorkspacePath: target.path });
  if (target.workspaceId) query.set("conversationId", conversationId);
  return { workspaceId, filesystem, query };
}

async function readScreenshot(target: Target, conversationId: string, path: string, expectedSize?: number) {
  const { filesystem, query } = attachmentWorkspace(target, conversationId);
  query.set("path", path);
  const response = await fetch(apiURL(`${filesystem}/raw?${query}`), {
    headers: sessionHeaders(), redirect: "error", signal: AbortSignal.timeout(8000),
  });
  if (!response.ok) throw new Error("无法读取原转交截图，请核对项目工作区");
  const length = Number(response.headers.get("Content-Length"));
  if (length > FILE_UPLOAD_LIMIT || (expectedSize !== undefined && length > 0 && length !== expectedSize)) {
    throw new Error("原转交截图已变化，请核对项目工作区");
  }
  const bytes = new Uint8Array(await response.arrayBuffer());
  if (bytes.byteLength > FILE_UPLOAD_LIMIT || (expectedSize !== undefined && bytes.byteLength !== expectedSize)) {
    throw new Error("原转交截图已变化，请核对项目工作区");
  }
  return bytes64(bytes);
}

async function readHandoffReceipt(endpoint: string, id: string) {
  try {
    const { runId } = await api<{ runId: string }>(`${endpoint}?clientRequestId=${encodeURIComponent(id)}`);
    if (!runId) throw new Error("项目没有返回有效的转交回执");
    return runId;
  } catch (cause) {
    if ((cause as Partial<APIError> | undefined)?.status === 404) return undefined;
    throw cause;
  }
}
const timingNames: Record<string, string> = { inspect: "观察控件", snapshot: "截图", local: "本机指令",
  execute: "执行动作", transcribe: "语音转写", analyze: "视觉分析", connect: "连接实时模型" };

const iconPaths = {
  window: "M4 6h16v12H4z M4 9h16 M7 7.5h.1 M9 7.5h.1",
  refresh: "M19 8v4h-4 M19 12a7 7 0 1 0-2 5",
  scan: "M4 9V5h4 M16 5h4v4 M20 15v4h-4 M8 19H4v-4 M4 12h16",
  terminal: "m6 8 4 4-4 4 M13 16h5",
  mic: "M10 6a2 2 0 0 1 4 0v6a2 2 0 0 1-4 0z M7 11v1a5 5 0 0 0 10 0v-1 M12 17v3 M9 20h6",
  project: "M4 7h6l2 2h8v9H4z M8 13h8 m-2-2 2 2-2 2",
  settings: "M4 6h6m4 0h6 M4 12h10m4 0h2 M4 18h3m4 0h9 M10 4v4 M14 10v4 M7 16v4",
  clock: "M20 12a8 8 0 1 1-16 0 8 8 0 0 1 16 0z M12 8v4l3 2",
  stop: "M8 8h8v8H8z",
};

function AssistantIcon({ name }: { name: keyof typeof iconPaths }) {
  return <svg className="assistant-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d={iconPaths[name]} /></svg>;
}

export function DesktopAssistant() {
  const [status, setStatus] = useState<NativeStatus>();
  const [timings, setTimings] = useState<Timing[]>();
  const [windows, setWindows] = useState<WindowChoice[]>([]);
  const [target, setTarget] = useState<WindowChoice>();
  const [quickScroll, setQuickScroll] = useState(false);
  const [image, setImage] = useState("");
  const [inspection, setInspection] = useState<Inspection>();
  const [proposal, setProposal] = useState<Proposal>();
  const [text, setText] = useState("");
  const [notice, setNotice] = useState("");
  const [recording, setRecording] = useState(false);
  const [voiceReady, setVoiceReady] = useState(false);
  const [whisperPort, setWhisperPort] = useState("");
  const [openaiKey, setOpenaiKey] = useState("");
  const [geminiKey, setGeminiKey] = useState("");
  const [geminiModel, setGeminiModel] = useState("gemini-live-1");
  const [model, setModel] = useState("gpt-6.1-terra");
  const [ollamaPort, setOllamaPort] = useState("");
  const [cloudConsent, setCloudConsent] = useState(false);
  const [live, setLive] = useState<LiveKind>();
  const [pending, setPending] = useState(false);
  const [projects, setProjects] = useState<Project[]>([]);
  const [projectId, setProjectId] = useState("");
  const [conversationId, setConversationId] = useState("");
  const [conversations, setConversations] = useState<Conversation[]>([]);
  const [conversationCursor, setConversationCursor] = useState("");
  const [loadingConversations, setLoadingConversations] = useState(false);
  const [withImage, setWithImage] = useState(false);
  const [handoff, setHandoff] = useState<Handoff>();
  const [projectPanelOpen, setProjectPanelOpen] = useState(false);
  const [receipt, setReceipt] = useState<{ runId: string; conversationId: string; projectId: string }>();
  const [handoffError, setHandoffError] = useState("");
  const [handoffBusy, setHandoffBusy] = useState(false);
  const savedAttachment = useRef<{ id: string; attachment: MessageAttachment } | undefined>(undefined);
  const recordingState = useRef<Recording | undefined>(undefined);
  const conversationRequest = useRef<AbortController | undefined>(undefined);
  const liveState = useRef<LiveSession | undefined>(undefined);
  const listeners = useRef<{ talk: (pressed: boolean) => void }>({ talk: () => undefined });
  const interaction = useRef(0);
  const draftVersion = useRef(0);

  function report(cause: unknown) { setNotice(asError(cause)); }

  useEffect(() => {
    if (proposal?.id) void call("present_proposal", { id: proposal.id }).catch(report);
  }, [proposal?.id]);

  function cancelRecording(source?: RecordingSource) {
    const current = recordingState.current;
    if (!current || (source !== undefined && (current.source !== source || current.finishing))) return false;
    recordingState.current = undefined;
    window.clearTimeout(current.timer);
    current.capture?.close();
    setRecording(false);
    return true;
  }

  function cancelHold(source: "keyboard" | number) {
    if (cancelRecording(source)) setNotice("录音已取消，未提交指令");
  }

  function clearLocal() {
    interaction.current++;
    cancelRecording();
    const session = liveState.current;
    liveState.current = undefined;
    session?.abort.abort();
    session?.close?.();
    setLive(undefined);
    setTarget(undefined);
    setQuickScroll(false);
    setImage("");
    setInspection(undefined);
    setProposal(undefined);
  }

  async function stop() {
    clearLocal();
    try { await call("stop"); setNotice("已停止接收桌面动作"); } catch (cause) { report(cause); }
  }

  async function refreshWindows() {
    try { setWindows(await call<WindowChoice[]>("windows")); } catch (cause) { report(cause); }
  }

  useEffect(() => {
    let mounted = true;
    const cancelKeyboardHold = () => cancelHold("keyboard");
    window.addEventListener("blur", cancelKeyboardHold);
    const subscriptions = [
      listen<boolean>("desktop-assistant-talk", (event) => listeners.current.talk(event.payload)),
      listen("desktop-assistant-stopped", () => { clearLocal(); setNotice("已停止接收桌面动作"); }),
      listen<{ id: string; result: { Ok?: string; Err?: string } }>("desktop-assistant-action", ({ payload }) => {
        setProposal((current) => current?.id === payload.id ? undefined : current);
        setNotice(payload.result.Ok ?? payload.result.Err ?? "已处理动作");
      }),
      listen<{ id: string; proposal: Proposal }>("desktop-assistant-proposal", ({ payload }) => {
        if (liveState.current?.id !== payload.id) return;
        setProposal(payload.proposal);
        setNotice(payload.proposal.description);
      }),
      listen<string>("desktop-assistant-live-ended", ({ payload }) => {
        if (liveState.current?.id !== payload) return;
        clearLocal();
        setNotice("实时连接已结束，请重新选窗");
      }),
      listen<{ id: string; packet: GeminiPacket }>("desktop-assistant-gemini", ({ payload }) => {
        if (liveState.current?.id !== payload.id) return;
        const content = payload.packet.serverContent;
        const player = liveState.current?.player;
        if (!player) return;
        if (content?.interrupted || payload.packet.toolCallCancellation) {
          player.interrupt();
          setProposal(undefined);
        }
        if (content?.inputTranscription?.text) setText(content.inputTranscription.text);
        if (content?.outputTranscription?.text) setNotice(content.outputTranscription.text);
        for (const part of content?.modelTurn?.parts ?? []) {
          if (part.inlineData?.data) {
            try { player.play(part.inlineData.data); } catch { setNotice("无法播放实时音频"); }
          }
        }
      }),
    ];
    void Promise.all(subscriptions).then(() => call<NativeStatus>("status")).then((current) => {
      if (!mounted) return;
      setStatus(current);
      setTarget(current.target);
      if (current.talkActive) listeners.current.talk(true);
    }).catch(report);
    void refreshWindows();
    void api<Project[]>("/api/projects").then((items) => { if (mounted) setProjects(items); }).catch(report);
    return () => {
      mounted = false;
      window.removeEventListener("blur", cancelKeyboardHold);
      subscriptions.forEach((subscription) => void subscription.then((unlisten) => unlisten()).catch(() => {}));
      clearLocal();
    };
  }, []);

  async function loadConversations(project: string, cursor: string, signal: AbortSignal) {
    setLoadingConversations(true);
    try {
      const query = new URLSearchParams({ limit: "100" });
      if (cursor) query.set("cursor", cursor);
      const reply = await api<ConversationPage>(`/api/projects/${encodeURIComponent(project)}/conversations?${query}`, { signal });
      if (signal.aborted) return;
      const items = reply.items.filter((item) => !item.isOrchestration);
      setConversations((current) => {
        if (!cursor) return items;
        const known = new Set(current.map((item) => item.id));
        return [...current, ...items.filter((item) => !known.has(item.id))];
      });
      setConversationCursor(reply.nextCursor ?? "");
    } catch (cause) { if (!signal.aborted) report(cause); }
    finally { if (!signal.aborted) setLoadingConversations(false); }
  }

  useEffect(() => {
    const request = new AbortController();
    conversationRequest.current = request;
    setConversations([]);
    setConversationId("");
    setConversationCursor("");
    setLoadingConversations(false);
    if (projectId) void loadConversations(projectId, "", request.signal);
    return () => request.abort();
  }, [projectId]);

  async function selectWindow(id: string) {
    if (!id) { await stop(); return; }
    clearLocal();
    const operation = interaction.current;
    try {
      const next = await call<WindowChoice>("select", { id });
      if (operation !== interaction.current) return;
      setTarget(next);
      setNotice("已授权观察指定窗口");
      await observe();
    } catch (cause) { if (operation === interaction.current) report(cause); }
  }

  async function observe() {
    const operation = interaction.current;
    setProposal(undefined);
    const [frame, list] = await Promise.allSettled([call<string>("snapshot"), call<Inspection>("inspect")]);
    if (operation !== interaction.current) return;
    if (frame.status === "fulfilled") setImage(frame.value);
    else { setImage(""); report(frame.reason); }
    if (list.status === "fulfilled") setInspection(list.value);
    else { setInspection(undefined); report(list.reason); }
  }

  async function local(command: string) {
    const operation = interaction.current;
    const clean = command.trim().replace(/[。！.!]$/, "");
    if (/^(停止|停一下|stop)$/i.test(clean)) { await stop(); return; }
    setProposal(undefined);
    setInspection(undefined);
    if (/^(把|将).+(交给|转交给)(当前|所选)?项目|^(交给|转交给)(当前|所选)?项目/i.test(clean)) {
      await call("cancel_proposal");
      if (operation !== interaction.current) return;
      setProjectPanelOpen(true);
      if (!conversationId) { setNotice("请选择项目与会话，再预览转交"); return; }
      await prepareHandoff(command.trim());
      return;
    }
    if (/^(打开(当前)?项目(的)?日志|看(当前)?项目日志|open project logs)$/i.test(clean)) {
      await call("cancel_proposal");
      if (operation !== interaction.current) return;
      if (!projectId) { setNotice("请先选择项目"); return; }
      await invoke("navigate_main", { path: `/projects/${encodeURIComponent(projectId)}/run` });
      setNotice("已打开项目运行与日志");
      return;
    }
    const result = await call<Proposal>("local", { text: command });
    if (operation === interaction.current) { setProposal(result); setNotice(result.description); }
  }

  async function startRecording(source: RecordingSource) {
    if (recordingState.current || liveState.current) return;
    interaction.current++;
    setProposal(undefined);
    void call("cancel_proposal").catch(report);
    const current: Recording = { source, draftVersion: draftVersion.current, chunks: [] };
    recordingState.current = current;
    setRecording(true);
    current.timer = window.setTimeout(() => {
      if (recordingState.current !== current) return;
      cancelRecording(source);
      setNotice("录音已超时，未提交指令");
    }, 25000);
    try {
      const capture = await microphone((chunk) => { if (recordingState.current === current) current.chunks.push(chunk); });
      if (recordingState.current !== current || current.finishing) capture.close();
      else { current.capture = capture; setVoiceReady(true); }
    } catch (cause) {
      if (recordingState.current === current) {
        cancelRecording(source);
        report(cause);
      }
    }
  }

  async function finishRecording(source: RecordingSource) {
    const current = recordingState.current;
    if (!current || current.source !== source || current.finishing) return;
    const operation = interaction.current;
    current.finishing = true;
    window.clearTimeout(current.timer);
    try {
      await current.capture?.finish();
      if (recordingState.current !== current || operation !== interaction.current) return;
      recordingState.current = undefined;
      setRecording(false);
      if (!current.chunks.length) { setNotice("未收到可识别的录音，请重新按住说话"); return; }
      setNotice("正在本机转写…");
      const result = await call<string>("transcribe", { audio: wave(current.chunks), port: Number(whisperPort) });
      if (operation !== interaction.current) return;
      if (draftVersion.current !== current.draftVersion) {
        setNotice("已保留你输入的指令，语音转写未提交");
        return;
      }
      setText(result);
      setNotice("已转写");
      await local(result);
    } catch (cause) {
      if (recordingState.current === current) cancelRecording();
      if (operation === interaction.current) report(cause);
    }
  }

  listeners.current.talk = (pressed) => { void (pressed ? startRecording("shortcut") : finishRecording("shortcut")); };

  async function analyze(input: string, using: "configured" | "openai" = "configured", valid = () => true) {
    let port: number | undefined;
    if (using === "configured" && ollamaPort !== "") {
      const value = ollamaPort.trim();
      port = Number(value);
      if (!/^\d+$/.test(value) || port < 1 || port > 65535) {
        throw new Error("Ollama 端口须为 1 到 65535 之间的整数");
      }
    }
    if (port === undefined && !cloudConsent) throw new Error("请先确认向所选云端共享窗口和输入");
    const operation = interaction.current;
    const reply = await call<{ message: string; proposal: Proposal | null }>("analyze", {
      text: input, key: openaiKey, model, port,
    });
    if (operation !== interaction.current || !valid()) throw new Error("指令已停止或更新");
    setProposal(reply.proposal ?? undefined);
    setNotice(reply.message || reply.proposal?.description || "模型已完成观察");
    return reply.message || reply.proposal?.description || "已完成观察";
  }

  async function openLive(kind: LiveKind) {
    if (!target || !cloudConsent || liveState.current || recordingState.current) return;
    interaction.current++;
    const session: LiveSession = { id: crypto.randomUUID(), abort: new AbortController() };
    liveState.current = session;
    setLive(kind);
    setNotice("正在连接实时模型…");
    const timeout = window.setTimeout(() => { if (liveState.current === session) void stop(); }, 300_000);
    try {
      if (kind === "gemini") {
        const player = audioPlayer();
        session.player = player;
        session.close = () => { window.clearTimeout(timeout); player.close(); };
        await call("gemini_start", { key: geminiKey, model: geminiModel, id: session.id });
        session.abort.signal.throwIfAborted();
        const input = await microphone((chunk) => {
          if (!session.abort.signal.aborted) {
            void call("gemini_audio", { id: session.id, audio: bytes64(new Uint8Array(chunk.buffer, chunk.byteOffset, chunk.byteLength)) }).catch((cause: unknown) => {
              if (liveState.current === session) void stop().then(() => setNotice(`实时音频发送失败，请重新连接 · ${asError(cause)}`));
            });
          }
        });
        if (session.abort.signal.aborted) input.close();
        else session.close = () => { window.clearTimeout(timeout); player.close(); input.close(); };
      } else {
        const peer = new RTCPeerConnection();
        const channel = peer.createDataChannel("oai-events");
        const audio = new Audio();
        audio.autoplay = true;
        const canvas = document.createElement("canvas");
        canvas.width = 960; canvas.height = 720;
        const painter = canvas.getContext("2d");
        if (!painter) { peer.close(); throw new Error("当前 WebView 无法启动视频画布"); }
        const video = canvas.captureStream(4);
        const videoTracks = video.getVideoTracks();
        videoTracks.forEach((track) => { track.enabled = false; });
        let mic: MediaStream | undefined;
        let frameTimer: number | undefined;
        let delegationTimer: number | undefined;
        let connectionTimer: number | undefined;
        session.close = () => {
          window.clearTimeout(timeout);
          window.clearTimeout(frameTimer);
          window.clearTimeout(delegationTimer);
          window.clearTimeout(connectionTimer);
          mic?.getTracks().forEach((track) => track.stop());
          video.getTracks().forEach((track) => track.stop());
          peer.close();
          audio.srcObject = null;
        };
        mic = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true } });
        if (session.abort.signal.aborted) { session.close(); return; }
        const audioTracks = mic.getAudioTracks();
        audioTracks.forEach((track) => { track.enabled = false; peer.addTrack(track, mic!); });
        videoTracks.forEach((track) => peer.addTransceiver(track, { direction: "sendonly" }));
        peer.ontrack = (event) => { audio.srcObject = event.streams[0] ?? new MediaStream([event.track]); };
        const endLive = (message: string) => {
          if (liveState.current === session) void stop().then(() => setNotice(message));
        };
        let sessionStarted = false;
        let sharing = false;
        let mediaGeneration = 0;
        let fragments: Array<{ text: string; start: number; end: number }> = [];
        let generation = 0;
        let delegatedThrough = 0;
        let pendingDelegation: { id: string; from: number; through: number } | undefined;
        const handled = new Set<string>();
        async function capture(current: number) {
          const active = () => !session.abort.signal.aborted && sharing && mediaGeneration === current;
          if (!active()) return;
          try {
            const frame = await call<string>("snapshot");
            if (!active()) return;
            const bitmap = await createImageBitmap(new Blob([decode64(frame)], { type: "image/jpeg" }));
            try {
              if (!active()) return;
              if (canvas.width !== bitmap.width || canvas.height !== bitmap.height) { canvas.width = bitmap.width; canvas.height = bitmap.height; }
              painter!.drawImage(bitmap, 0, 0);
            } finally { bitmap.close(); }
          } catch (cause) {
            if (active()) endLive(asError(cause));
          } finally {
            if (active()) frameTimer = window.setTimeout(() => void capture(current), 250);
          }
        }
        function updateSharing() {
          if (session.abort.signal.aborted) return;
          const ready = sessionStarted && peer.connectionState === "connected" && channel.readyState === "open";
          if (ready === sharing) return;
          sharing = ready;
          mediaGeneration++;
          window.clearTimeout(frameTimer);
          window.clearTimeout(connectionTimer);
          audioTracks.forEach((track) => { track.enabled = ready; });
          videoTracks.forEach((track) => { track.enabled = ready; });
          if (ready) {
            setNotice("实时共享中，操作由你确认");
            void capture(mediaGeneration);
          } else {
            window.clearTimeout(delegationTimer);
            pendingDelegation = undefined;
            fragments = [];
            setNotice("OpenAI 实时连接中断，已暂停共享");
            connectionTimer = window.setTimeout(() => endLive("OpenAI 实时连接未恢复，已停止共享"), 10_000);
          }
        }
        channel.onopen = updateSharing;
        channel.onclose = () => endLive("OpenAI 实时连接已结束");
        channel.onerror = () => endLive("OpenAI 实时连接失败");
        peer.onconnectionstatechange = () => {
          if (peer.connectionState === "failed") endLive("OpenAI 实时连接失败");
          else if (peer.connectionState === "closed") endLive("OpenAI 实时连接已结束");
          else updateSharing();
        };
        function scheduleDelegation(delegation: NonNullable<typeof pendingDelegation>) {
          window.clearTimeout(delegationTimer);
          const current = generation;
          const currentMedia = mediaGeneration;
          const eligible = ({ start, end }: { start: number; end: number }) => start >= delegation.from && end <= delegation.through;
          const valid = () => !session.abort.signal.aborted && sharing && mediaGeneration === currentMedia && generation === current;
          delegationTimer = window.setTimeout(() => {
            if (!valid()) return;
            pendingDelegation = undefined;
            const input = fragments.filter(eligible).map((fragment) => fragment.text).join("").trim().slice(-2400);
            fragments = fragments.filter(({ start }) => start >= delegation.through);
            const say = (content: string) => {
              if (channel.readyState === "open" && valid()) {
                channel.send(JSON.stringify({ type: "session.commentary.append", event_id: crypto.randomUUID(), delegation_id: delegation.id, content }));
              }
            };
            if (input) void analyze(input, "openai", valid).then(say).catch((cause) => say(asError(cause)));
            else say("请复述指令，或在 Milevia 面板输入。");
          }, fragments.some(eligible) ? 220 : 1200);
        }
        channel.onmessage = (event: MessageEvent<string>) => {
          if (session.abort.signal.aborted) return;
          let message: OpenAILiveEvent;
          try { message = JSON.parse(event.data) as OpenAILiveEvent; } catch { return; }
          const type = message.type ?? "";
          if (type === "session.closed") { endLive("OpenAI 实时连接已结束"); return; }
          if (type === "session.started") { sessionStarted = true; updateSharing(); return; }
          if (!sharing) return;
          if (type === "session.input_transcript.delta" && message.delta) {
            const { start_ms: start, end_ms: end } = message;
            if (typeof start !== "number" || typeof end !== "number" || end < start
              || start < (pendingDelegation?.from ?? delegatedThrough)) return;
            generation++;
            fragments.push({ text: message.delta, start, end });
            if (fragments.length > 200) fragments.shift();
            setText(fragments.map((fragment) => fragment.text).join("").slice(-2400));
            setProposal(undefined);
            void call("cancel_proposal").catch(report);
            if (pendingDelegation) scheduleDelegation(pendingDelegation);
          }
          const id = type === "session.delegation.created" && message.delegation?.target === "client" ? message.delegation.id : undefined;
          const through = message.offset_ms;
          if (!id || handled.has(id) || typeof through !== "number" || through <= delegatedThrough) return;
          handled.add(id);
          generation++;
          setProposal(undefined);
          void call("cancel_proposal").catch(report);
          pendingDelegation = { id, from: delegatedThrough, through };
          delegatedThrough = through;
          scheduleDelegation(pendingDelegation);
        };
        await peer.setLocalDescription(await peer.createOffer());
        await waitForIceGathering(peer, session.abort.signal);
        session.abort.signal.throwIfAborted();
        const answer = await call<{ sdp: string }>("openai_live", { key: openaiKey, sdp: peer.localDescription?.sdp ?? "" });
        session.abort.signal.throwIfAborted();
        connectionTimer = window.setTimeout(() => endLive("OpenAI 实时连接未就绪，已停止共享"), 10_000);
        await peer.setRemoteDescription({ type: "answer", sdp: answer.sdp });
      }
      if (kind === "gemini" && !session.abort.signal.aborted) setNotice("实时共享中，操作由你确认");
    } catch (cause) {
      if (!session.abort.signal.aborted) { await stop(); report(cause); }
    } finally {
      if (session.abort.signal.aborted) window.clearTimeout(timeout);
    }
  }

  async function prepareHandoff(content = text.trim()) {
    content = content.trim();
    if (!projectId || !conversationId || !content || handoffBusy || handoff) return;
    setHandoffBusy(true);
    setHandoffError("");
    try {
      const endpoint = `/api/conversations/${encodeURIComponent(conversationId)}/desktop-handoff`;
      const picked = await api<Target>(endpoint);
      if (picked.projectId !== projectId) throw new Error("会话不属于当前项目");
      let jpeg = withImage && image ? image : undefined;
      const identity = [conversationId, picked.projectId, picked.workspaceId, picked.path, picked.runner, picked.agent, picked.policy, content];
      const retryKey = `milevia:desktop-handoff:v3:${await fingerprint(JSON.stringify([conversationId, projectId, content]))}`;
      const targetDigest = await fingerprint(JSON.stringify(identity));
      const v2Key = `milevia:desktop-handoff:v2:${targetDigest}`;
      const stableRecord = localStorage.getItem(retryKey);
      const v2Record = stableRecord === null ? localStorage.getItem(v2Key) : null;
      const previous = stableRecord ?? v2Record;
      const legacyKey = previous === null ? `milevia:desktop-handoff:${await fingerprint(JSON.stringify([...identity, jpeg]))}` : undefined;
      const legacyId = legacyKey ? localStorage.getItem(legacyKey) : null;
      const pending = previous === null ? undefined : JSON.parse(previous) as PendingHandoff;
      const id = pending?.id ?? legacyId ?? crypto.randomUUID();
      if (!/^[\da-f]{8}(?:-[\da-f]{4}){3}-[\da-f]{12}$/i.test(id) || (previous && !pending?.id)) {
        throw new Error("原转交记录损坏，请先在项目会话核对运行回执");
      }
      const legacyRetryKey = v2Record !== null ? v2Key : legacyId ? legacyKey : undefined;
      if (pending || legacyId) {
        const runId = await readHandoffReceipt(endpoint, id);
        if (runId) {
          showHandoffReceipt(runId, { retryKey, legacyRetryKey, conversationId, target: picked });
          return;
        }
      }
      if (stableRecord !== null && pending?.targetDigest !== targetDigest) {
        throw new Error("原转交尚无回执，且会话的执行设置已变化，请先核对原运行");
      }
      let imageDigest = jpeg ? await fingerprint(jpeg) : undefined;
      if (pending?.imageDigest) {
        jpeg = await readScreenshot(picked, conversationId, screenshotPath(id));
        imageDigest = await fingerprint(jpeg);
        if (imageDigest !== pending.imageDigest) throw new Error("原转交截图已变化，请先在项目会话核对运行回执");
      } else if (legacyId && jpeg) {
        if (await readScreenshot(picked, conversationId, screenshotPath(id)) !== jpeg) {
          throw new Error("原转交截图已变化，请先在项目会话核对运行回执");
        }
      } else if (pending) {
        jpeg = undefined;
        imageDigest = undefined;
      }
      setHandoff({ id, retryKey, targetDigest, conversationId, target: picked, content, jpeg, imageDigest,
        restored: Boolean(pending || legacyId), legacyRetryKey });
    } catch (cause) { setHandoffError(asError(cause)); }
    finally { setHandoffBusy(false); }
  }

  function showHandoffReceipt(runId: string, confirmed: Pick<Handoff, "retryKey" | "legacyRetryKey" | "conversationId" | "target">) {
    localStorage.removeItem(confirmed.retryKey);
    if (confirmed.legacyRetryKey) localStorage.removeItem(confirmed.legacyRetryKey);
    setReceipt({ runId, conversationId: confirmed.conversationId, projectId: confirmed.target.projectId });
    savedAttachment.current = undefined;
    setHandoff(undefined);
  }

  async function sendHandoff(confirmed: Handoff) {
    setHandoffBusy(true);
    setHandoffError("");
    try {
      const { id, retryKey, target: picked } = confirmed;
      const endpoint = `/api/conversations/${encodeURIComponent(confirmed.conversationId)}/desktop-handoff`;
      const pendingRecord = JSON.stringify({ id, imageDigest: confirmed.imageDigest, targetDigest: confirmed.targetDigest });
      const retrying = confirmed.restored || localStorage.getItem(retryKey) === pendingRecord;
      if (retrying) {
        const runId = await readHandoffReceipt(endpoint, id);
        if (runId) { showHandoffReceipt(runId, confirmed); return; }
        if (confirmed.jpeg && await readScreenshot(picked, confirmed.conversationId, screenshotPath(id)) !== confirmed.jpeg) {
          throw new Error("原转交截图已变化，请先在项目会话核对运行回执");
        }
      }
      let attachment = savedAttachment.current?.id === id ? savedAttachment.current.attachment : undefined;
      if (!attachment && confirmed.jpeg) {
        const file = new File([decode64(confirmed.jpeg)], `desktop-${id}.jpg`, { type: "image/jpeg" });
        const path = screenshotPath(id);
        if (!retrying) {
          const { filesystem, workspaceId, query } = attachmentWorkspace(picked, confirmed.conversationId);
          await api(`${filesystem}/mkdir?${query}`, {
            method: "POST", body: JSON.stringify({ path: attachmentFolder }),
          }, 0);
          const saved = await uploadFiles({
            files: [file], dirPath: attachmentFolder, workspaceId, endpoint: `${filesystem}/write?${query}`,
            request: (path, options) => api(path, options, 0), signal: new AbortController().signal,
          });
          if (!saved.uploaded[0]) {
            if (saved.workspaceChanged) throw new Error("工作区已切换，请重新确认");
            const existing = await readScreenshot(picked, confirmed.conversationId, path, file.size);
            if (existing !== confirmed.jpeg) {
              throw new Error(saved.failures[0]?.message || "保存截图失败");
            }
          }
        }
        attachment = { path, mediaType: file.type, size: file.size };
        savedAttachment.current = { id, attachment };
      }
      // The recovery key survives target changes. The fingerprint still binds a retry to the confirmed target.
      localStorage.setItem(retryKey, pendingRecord);
      if (confirmed.legacyRetryKey) localStorage.removeItem(confirmed.legacyRetryKey);
      const reply = await api<{ runId: string }>(endpoint, {
        method: "POST", body: JSON.stringify({ clientRequestId: id, content: confirmed.content, target: picked, attachments: attachment ? [attachment] : [] }),
      }, 0).catch((cause: unknown) => {
        const status = (cause as Partial<APIError> | undefined)?.status;
        if (!retrying && status && status >= 400 && status < 500 && status !== 408) localStorage.removeItem(retryKey);
        throw cause;
      });
      if (!reply?.runId) throw new Error("尚未取得项目运行回执，请按原请求核对");
      showHandoffReceipt(reply.runId, confirmed);
    } catch (cause) { setHandoffError(asError(cause)); }
    finally { setHandoffBusy(false); }
  }

  function reportButton(work: () => Promise<unknown>) {
    return () => {
      setPending(true);
      void work().catch(report).finally(() => setPending(false));
    };
  }

  const outline = proposal?.bounds && proposal.windowBounds ? (() => {
    const [x, y, right, bottom] = proposal.bounds!;
    const [left, top, endX, endY] = proposal.windowBounds!;
    return { left: `${(x - left) * 100 / (endX - left)}%`, top: `${(y - top) * 100 / (endY - top)}%`,
      width: `${(right - x) * 100 / (endX - left)}%`, height: `${(bottom - y) * 100 / (endY - top)}%` };
  })() : undefined;

  return <main className="desktop-assistant">
    <header className="assistant-header">
      <div className="assistant-header-inner">
        <div className="assistant-identity">
          <img src="/milevia-mark.svg" alt="" width="36" height="36" />
          <h1>桌面助手</h1>
        </div>
        <button type="button" className="assistant-button assistant-stop" aria-label="停止助手" aria-keyshortcuts={status?.stopAvailable ? "Control+Alt+Escape" : undefined} onClick={() => void stop()}>
          <AssistantIcon name="stop" />停止助手{status?.stopAvailable && <kbd>Ctrl Alt Esc</kbd>}
        </button>
      </div>
    </header>

    <div className="assistant-workspace">
      <section className="assistant-panel assistant-observation" aria-labelledby="assistant-observation-title">
        <div className="assistant-panel-heading">
          <h2 id="assistant-observation-title"><AssistantIcon name="window" />窗口观察</h2>
          <span className="assistant-window-state" data-authorized={Boolean(target)}><i />{target ? "已选定窗口" : "未选择窗口"}</span>
        </div>
        <div className="assistant-window-picker">
          <CustomSelect
            aria-label="授权窗口"
            value={target?.id ?? ""}
            disabled={Boolean(live)}
            tooltip={target?.title}
            onChange={(value) => void selectWindow(value)}
            options={[
              { value: "", label: "选择要观察的窗口" },
              ...(target && !windows.some((choice) => choice.id === target.id) ? [{ value: target.id, label: target.title }] : []),
              ...windows.map((choice) => ({ value: choice.id, label: choice.title })),
            ]}
          />
          <button type="button" className="assistant-button assistant-icon-button" aria-label="刷新窗口" title="刷新窗口列表" onClick={() => void refreshWindows()}><AssistantIcon name="refresh" /></button>
        </div>
        <div className="assistant-stage" data-image={Boolean(image)}>
          {image ? <figure className="assistant-preview">
            <img src={'data:image/jpeg;base64,' + image} alt={target?.title || "窗口预览"} />
            {outline && <span className="assistant-preview-outline" style={outline} />}
          </figure> : <div className="assistant-stage-empty">
            <AssistantIcon name="scan" />
            <strong>{target ? "暂无窗口预览" : "选择窗口查看预览"}</strong>
            <span>{target ? "点击「重新观察」获取画面" : "预览仅包含你选定的窗口"}</span>
          </div>}
        </div>
        {target && <div className="assistant-observation-tools">
          <button type="button" className="assistant-button assistant-quiet" disabled={pending} onClick={reportButton(observe)}><AssistantIcon name="refresh" />重新观察</button>
          {status?.stopAvailable && <label className="assistant-check assistant-quick-scroll" title="快捷滚动只对当前前台窗口生效">
            <input type="checkbox" checked={quickScroll} onChange={(event) => {
              const enabled = event.target.checked;
              void call("quick_scroll", { enabled }).then(() => setQuickScroll(enabled)).catch(report);
            }} />前台窗口直接滚动
          </label>}
        </div>}
        {inspection && inspection.controls.length > 0 && <details className="assistant-control-details">
          <summary><span>可见控件 <span className="assistant-count">{inspection.controls.length}</span></span><i className="assistant-chevron" /></summary>
          <ul className="assistant-controls">
            {inspection.controls.map((control, index) => <li key={index}>
              <span>{control.name || "未命名控件"}</span>
              <div className="assistant-control-actions">
                {["point", ...control.actions].map((kind) => <button key={kind} className="assistant-button assistant-small" type="button" disabled={pending} onClick={reportButton(async () => {
                  const result = await call<Proposal>("propose", {
                    observation: inspection.id, action: { kind, index, text: kind === "set_text" ? text : "" },
                  });
                  setProposal(result); setNotice(result.description);
                })}>{({ point: "指引", invoke: "点击", scroll: "向下滚动", set_text: "写入" } as Record<string, string>)[kind]}</button>)}
              </div>
            </li>)}
          </ul>
        </details>}
      </section>

      <section className="assistant-panel assistant-command" aria-labelledby="assistant-command-title">
        <div className="assistant-panel-heading">
          <h2 id="assistant-command-title"><AssistantIcon name="terminal" /><label htmlFor="assistant-command-input">指令</label></h2>
          {recording && <span className="assistant-recording-indicator"><i />正在录音</span>}
        </div>
        <textarea id="assistant-command-input" rows={3} value={text} placeholder="试试「向下滚动」或「打开当前项目日志」" onChange={(event) => {
          draftVersion.current++;
          setText(event.target.value);
        }} />
        <div className="assistant-command-actions">
          <button type="button" className="assistant-button assistant-primary" disabled={pending || !text.trim()} onClick={reportButton(() => local(text))}><AssistantIcon name="terminal" />本机指令</button>
          <button type="button" className="assistant-button" disabled={!target || pending || !text.trim()} onClick={reportButton(() => analyze(text))}><AssistantIcon name="scan" />分析窗口</button>
          <button type="button" className="assistant-button assistant-talk" data-recording={recording} disabled={Boolean(live)}
            onPointerDown={(event) => {
              if (!event.isPrimary || event.button !== 0 || recordingState.current) return;
              event.currentTarget.setPointerCapture(event.pointerId);
              void startRecording(event.pointerId);
            }}
            onPointerUp={(event) => { if (event.button === 0) void finishRecording(event.pointerId); }}
            onPointerCancel={(event) => cancelHold(event.pointerId)}
            onLostPointerCapture={(event) => cancelHold(event.pointerId)}
            onBlur={() => cancelHold("keyboard")}
            onKeyDown={(event) => {
              if (event.code !== "Space" || event.ctrlKey || event.altKey || event.metaKey) return;
              event.preventDefault();
              if (!event.repeat) void startRecording("keyboard");
            }}
            onKeyUp={(event) => {
              if (event.code !== "Space") return;
              event.preventDefault();
              void finishRecording("keyboard");
            }}>
            <AssistantIcon name="mic" />{recording ? "松开转写" : "按住说话"}
          </button>
        </div>
        {status?.talkAvailable && <div className="assistant-voice-shortcut">
          <span>全局语音 <kbd>Ctrl Alt Space</kbd></span>
          {!voiceReady && <button type="button" className="assistant-button assistant-quiet assistant-small" onClick={reportButton(async () => {
            await prepareMicrophone(); setVoiceReady(true);
          })}>启用语音</button>}
        </div>}
        {notice && <p className={proposal?.id && notice === proposal.description ? "assistant-status-hidden" : "assistant-status"} role="status">{notice}</p>}
        {proposal?.id && <section className="assistant-confirmation" aria-label="待确认动作">
          <h3>待确认动作</h3>
          <strong>{proposal.description}</strong>
          {proposal.text && <p className="assistant-command-preview">{proposal.text}</p>}
          <div className="assistant-actions">
            <button type="button" className="assistant-button assistant-primary" disabled={pending || !status?.stopAvailable} onClick={reportButton(async () => {
              setNotice(await call<string>("execute", { id: proposal.id })); setProposal(undefined);
            })}>确认执行</button>
            <button type="button" className="assistant-button" onClick={() => { setProposal(undefined); void call("cancel_proposal").catch(report); }}>取消</button>
          </div>
          {status?.applyAvailable && <small>也可回到目标窗口按 <kbd>Ctrl Alt Enter</kbd> 确认</small>}
        </section>}
      </section>

      <details className="assistant-disclosure assistant-project" open={projectPanelOpen || Boolean(handoff || receipt)} onToggle={(event) => setProjectPanelOpen(event.currentTarget.open)}>
        <summary><span><AssistantIcon name="project" />交给项目会话</span><i className="assistant-chevron" /></summary>
        <div className="assistant-disclosure-body">
          <div className="assistant-fields">
            <label className="assistant-field">项目
              <CustomSelect
                aria-label="项目"
                value={projectId}
                disabled={handoffBusy || Boolean(handoff)}
                onChange={setProjectId}
                options={[{ value: "", label: "选择项目" }, ...projects.map((item) => ({ value: item.id, label: item.name }))]}
              />
            </label>
            <label className="assistant-field">会话
              <CustomSelect
                aria-label="会话"
                value={conversationId}
                disabled={!projectId || handoffBusy || Boolean(handoff)}
                onChange={setConversationId}
                options={[{ value: "", label: loadingConversations ? "正在读取会话…" : "选择会话" }, ...conversations.map((item) => ({ value: item.id, label: `${item.title} · ${item.agentId}` }))]}
              />
            </label>
          </div>
          {conversationCursor && <button type="button" className="assistant-button assistant-quiet assistant-small" disabled={loadingConversations || handoffBusy || Boolean(handoff)} onClick={() => {
            const signal = conversationRequest.current?.signal;
            if (signal) void loadConversations(projectId, conversationCursor, signal);
          }}>{loadingConversations ? "正在加载…" : "加载更多会话"}</button>}
          <label className="assistant-check assistant-attachment-option"><input type="checkbox" disabled={!image || Boolean(handoff)} checked={withImage && Boolean(image)} onChange={(event) => setWithImage(event.target.checked)} />把预览截图保存到项目并作为附件发送</label>
          {!handoff && <div className="assistant-actions"><button type="button" className="assistant-button assistant-primary" disabled={handoffBusy || !conversationId || !text.trim()} onClick={() => void prepareHandoff()}>预览转交</button></div>}
          {handoff && <section className="assistant-confirmation" aria-label="转交确认">
            <h3>转交确认</h3>
            <strong>{projects.find((item) => item.id === handoff.target.projectId)?.name} · {conversations.find((item) => item.id === handoff.conversationId)?.title}</strong>
            <dl className="assistant-target-facts">
              <div><dt>工作区</dt><dd>{handoff.target.path}</dd></div>
              <div><dt>执行环境</dt><dd>{handoff.target.runner} · {handoff.target.agent}</dd></div>
              <div><dt>执行权限</dt><dd>{permissionCopy[handoff.target.policy as PermissionMode]?.title ?? handoff.target.policy}</dd></div>
            </dl>
            <pre className="assistant-command-preview">{handoff.content}</pre>
            {handoff.jpeg && <img className="assistant-attachment" src={'data:image/jpeg;base64,' + handoff.jpeg} alt="将要保存并发送的截图" />}
            {handoff.restored && <p>发现一笔待核对的转交，将沿用原请求{handoff.jpeg ? "与原截图" : ""}。</p>}
            <small>内容进入该会话，也可能同步到已配对的手机。</small>
            <div className="assistant-actions">
              <button type="button" className="assistant-button assistant-primary" disabled={handoffBusy} onClick={() => void sendHandoff(handoff)}>{handoffBusy ? "正在确认受理…" : handoffError || handoff.restored ? "核对或重试原请求" : "确认发送"}</button>
              <button type="button" className="assistant-button" disabled={handoffBusy} onClick={() => { setHandoff(undefined); setHandoffError(""); }}>关闭确认</button>
            </div>
          </section>}
          {handoffError && <p className="assistant-error" role="alert">{handoffError}</p>}
          {receipt && <section className="assistant-receipt" aria-label="转交回执">
            <p>会话已受理，执行结果见会话。</p>
            <div className="assistant-actions">
              <button type="button" className="assistant-button assistant-primary" onClick={reportButton(() => invoke("navigate_main", { path: "/projects/" + encodeURIComponent(receipt.projectId) + "/conversations/" + encodeURIComponent(receipt.conversationId) }))}>打开会话</button>
              <button type="button" className="assistant-button assistant-danger-quiet" onClick={reportButton(async () => {
                await api("/api/runs/" + encodeURIComponent(receipt.runId) + "/stop", { method: "POST", body: "{}" }, 0);
                setNotice("已请求停止该次项目运行");
              })}>停止此项目运行</button>
            </div>
          </section>}
        </div>
      </details>

      <div className="assistant-utilities">
        <details className="assistant-disclosure">
          <summary><span><AssistantIcon name="settings" />语音与模型</span><i className="assistant-chevron" /></summary>
          <div className="assistant-disclosure-body assistant-settings">
            <fieldset>
              <legend>本机服务</legend>
              <div className="assistant-fields">
                <div className="assistant-field">
                  <label htmlFor="assistant-whisper-port">Whisper 端口</label>
                  <input id="assistant-whisper-port" aria-describedby="assistant-whisper-hint" value={whisperPort} inputMode="numeric" onChange={(event) => setWhisperPort(event.target.value)} />
                  <small id="assistant-whisper-hint">留空使用 Windows 语音识别</small>
                </div>
                <div className="assistant-field">
                  <label htmlFor="assistant-ollama-port">Ollama 端口</label>
                  <input id="assistant-ollama-port" aria-describedby="assistant-ollama-hint" value={ollamaPort} inputMode="numeric" onChange={(event) => setOllamaPort(event.target.value)} />
                  <small id="assistant-ollama-hint">留空使用 OpenAI 视觉分析</small>
                </div>
              </div>
            </fieldset>
            <fieldset>
              <legend>模型和凭据</legend>
              <div className="assistant-fields">
                <label className="assistant-field">视觉模型 ID<input value={model} onChange={(event) => setModel(event.target.value)} /></label>
                <label className="assistant-field">Gemini Live 模型 ID<input value={geminiModel} onChange={(event) => setGeminiModel(event.target.value)} /></label>
                <label className="assistant-field">OpenAI API Key<input type="password" autoComplete="off" value={openaiKey} onChange={(event) => setOpenaiKey(event.target.value)} /></label>
                <label className="assistant-field">Gemini API Key<input type="password" autoComplete="off" value={geminiKey} onChange={(event) => setGeminiKey(event.target.value)} /></label>
              </div>
            </fieldset>
            <div className="assistant-cloud">
              <label className="assistant-check"><input type="checkbox" checked={cloudConsent} onChange={(event) => {
                setCloudConsent(event.target.checked); if (!event.target.checked) void stop();
              }} />允许所选云服务接收授权窗口和语音，按供应商用量计费</label>
              <div className="assistant-actions">
                <button type="button" className="assistant-button" disabled={!target || !cloudConsent || !openaiKey || Boolean(live) || recording} onClick={() => void openLive("openai")}>OpenAI Live</button>
                <button type="button" className="assistant-button" disabled={!target || !cloudConsent || !geminiKey || Boolean(live) || recording} onClick={() => void openLive("gemini")}>Gemini Live</button>
              </div>
            </div>
          </div>
        </details>
        <details className="assistant-disclosure">
          <summary><span><AssistantIcon name="clock" />操作耗时</span><i className="assistant-chevron" /></summary>
          <div className="assistant-disclosure-body">
            <div className="assistant-actions"><button type="button" className="assistant-button" onClick={reportButton(async () => setTimings(await call<Timing[]>("timings")))}>读取最近记录</button></div>
            {timings?.length === 0 && <p className="assistant-muted">暂无操作记录</p>}
            {timings && timings.length > 0 && <ul className="assistant-controls assistant-timings">{[...timings].reverse().map((timing, index) =>
              <li key={index}><span>{timingNames[timing.operation] ?? timing.operation}</span><time dateTime={"PT" + timing.durationMs / 1000 + "S"}>{timing.durationMs} ms</time><span className="assistant-timing-status">{timing.succeeded ? "已返回" : "未完成"}</span></li>)}</ul>}
          </div>
        </details>
      </div>
    </div>
  </main>;
}
