import { useCallback, useEffect, useState } from "react";
import { MediaCard } from "../components/ConversationMedia";
import "../components/conversation-media.css";
import { api } from "../lib/api";
import { apiURL, sessionHeaders } from "../lib/runtime";

export type BotMedia = { id: string; name: string; mimeType: string; size: number; state?: string; analysis?: string; error?: string };
type MediaAnalysis = Pick<BotMedia, "state" | "analysis" | "error">;
type MediaSettings = { configured: boolean; videoProcessing: boolean };

export const botMediaBytes = 32 * 1024 * 1024;
export const botMediaCount = 8;

export async function uploadBotMedia(base: string, assignment: string, file: File, signal: AbortSignal): Promise<BotMedia> {
  const query = new URLSearchParams({ assignment, name: file.name });
  const response = await fetch(apiURL(`${base}/media?${query}`), {
    method: "POST", body: file, signal, headers: { ...sessionHeaders(), "Content-Type": "application/octet-stream" },
  });
  if (!response.ok) {
    const error = await response.json().catch(() => null);
    throw new Error(error?.error || "无法上传附件");
  }
  return response.json();
}

export function BotMediaDraft({ item, file, remove, disabled }: { item: BotMedia; file?: File; remove: () => void; disabled: boolean }) {
  const [preview, setPreview] = useState("");
  const isImage = /^(image\/(png|jpeg|webp|gif|bmp))$/.test(item.mimeType);
  useEffect(() => {
    if (!file || !isImage) return;
    const url = URL.createObjectURL(file);
    setPreview(url);
    return () => URL.revokeObjectURL(url);
  }, [file, isImage]);
  return <div className="project-bot-media-draft">
    {preview && <img src={preview} alt="" />}
    <span title={item.name}>{item.name}</span>
    <button type="button" className="secondary" disabled={disabled} onClick={remove} aria-label={`移除 ${item.name}`}>移除</button>
  </div>;
}

export function ProjectBotMediaItem({ base, part }: { base: string; part: BotMedia }) {
  const endpoint = `${base}/media/${encodeURIComponent(part.id)}`;
  const mediaType = part.mimeType.startsWith("image/") ? "image" : part.mimeType.startsWith("audio/") ? "audio" : part.mimeType.startsWith("video/") ? "video" : undefined;
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [analysis, setAnalysis] = useState<{ source: BotMedia; value: MediaAnalysis }>();
  const [analysisRequest, setAnalysisRequest] = useState(0);
  const status = analysis?.source === part ? analysis.value : part;
  useEffect(() => {
    if (!analysisRequest) return;
    const controller = new AbortController();
    let timer: number | undefined;
    const refresh = async () => {
      try {
        const value = await api<MediaAnalysis>(`${endpoint}/analysis`, { signal: controller.signal }, 0);
        if (controller.signal.aborted) return;
        setAnalysis({ source: part, value });
        if (value.state === "queued" || value.state === "processing") timer = window.setTimeout(refresh, 2200);
      } catch (cause) {
        if (!controller.signal.aborted) setError(cause instanceof Error ? cause.message : "无法读取媒体分析进度");
      }
    };
    void refresh();
    return () => { controller.abort(); window.clearTimeout(timer); };
  }, [analysisRequest, endpoint, part]);
  const load = useCallback(async (signal: AbortSignal) => {
    if (mediaType === "audio" || mediaType === "video") {
      const ticket = await api<{ url: string }>(`${endpoint}/ticket`, { method: "POST", signal }, 0);
      return apiURL(ticket.url);
    }
    const response = await fetch(apiURL(endpoint), { signal, headers: sessionHeaders() });
    if (!response.ok) throw new Error("无法读取附件");
    return response.blob();
  }, [endpoint, mediaType]);
  const act = async (action: "cancel" | "retry" | "download") => {
    setError("");
    setBusy(true);
    try {
      if (action === "download") {
        const ticket = await api<{ url: string }>(`${endpoint}/ticket`, { method: "POST" }, 0);
        const anchor = document.createElement("a");
        anchor.href = apiURL(`${ticket.url}&download=1`);
        anchor.download = part.name;
        anchor.click();
      } else {
        const { state } = await api<MediaAnalysis>(`${endpoint}/analysis`, { method: "POST", body: JSON.stringify({ action }) }, 0);
        setAnalysis({ source: part, value: { ...status, error: "", state } });
        setAnalysisRequest(current => current + 1);
      }
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : "媒体操作失败");
    } finally {
      setBusy(false);
    }
  };
  return <div className="project-bot-media-item">
    {mediaType ? <MediaCard messageId={part.id} load={load} part={{ type: mediaType, artifact: { id: part.id, filename: part.name, mimeType: part.mimeType, source: "inline", size: part.size } }} /> : <strong>{part.name}</strong>}
    <div className="project-bot-media-actions">
      <button type="button" className="secondary" disabled={busy} onClick={() => void act("download")} aria-label={`下载 ${part.name}`}>下载</button>
      {(status.state === "queued" || status.state === "processing") && <><span role="status">{status.state === "queued" ? "等待媒体处理" : "正在分析媒体"}</span><button type="button" className="secondary" disabled={busy} onClick={() => void act("cancel")}>取消分析</button></>}
      {(status.state === "failed" || status.state === "cancelled" || status.state === "partial") && <><span>{status.error || "分析已取消"}</span><button type="button" className="secondary" disabled={busy} onClick={() => void act("retry")}>重试分析</button></>}
    </div>
    {status.analysis && <details><summary>媒体资料</summary><p>{status.analysis}</p></details>}
    {error && <p role="alert">{error}</p>}
  </div>;
}

export function ProjectBotMediaSettings({ base }: { base: string }) {
  const [open, setOpen] = useState(false);
  const [settings, setSettings] = useState<MediaSettings>();
  const [key, setKey] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  useEffect(() => {
    if (!open) return;
    const controller = new AbortController();
    setError("");
    void api<MediaSettings>(`${base}/media-settings`, { signal: controller.signal }).then(setSettings).catch(cause => {
      if (!controller.signal.aborted) setError(cause instanceof Error ? cause.message : "无法读取媒体设置");
    });
    return () => controller.abort();
  }, [base, open]);
  const save = async (apiKey: string) => {
    setBusy(true);
    setError("");
    try {
      setSettings(await api<MediaSettings>(`${base}/media-settings`, { method: "PUT", body: JSON.stringify({ apiKey }) }, 0));
      setKey("");
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : "无法保存媒体设置");
    } finally {
      setBusy(false);
    }
  };
  return <details className="project-bot-media-settings" onToggle={event => setOpen(event.currentTarget.open)}>
    <summary>媒体服务</summary>
    {open && <form className="project-bot-rules" onSubmit={event => { event.preventDefault(); if (!busy && key.trim()) void save(key); }}>
      <p>语音转写和图片生成使用此项目配置的 OpenAI API 密钥。录屏分析需要 FFmpeg。</p>
      {settings && <p>{settings.configured ? "已配置媒体服务密钥" : "待配置媒体服务密钥"} · {settings.videoProcessing ? "FFmpeg 可用" : "FFmpeg 不可用"}</p>}
      <label>OpenAI API 密钥<input type="password" autoComplete="off" value={key} onChange={event => setKey(event.target.value)} maxLength={512} /></label>
      {error && <p role="alert">{error}</p>}
      <div className="project-bot-settings-actions">
        {settings?.configured && <button type="button" className="secondary" disabled={busy} onClick={() => void save("")}>移除密钥</button>}
        <button type="submit" className="primary" disabled={busy || !key.trim()}>保存媒体设置</button>
      </div>
    </form>}
  </details>;
}
