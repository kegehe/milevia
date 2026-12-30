import { createContext, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { loadConversationMedia, mediaParts, messageHTML, staticHTML, type MediaSource } from "../lib/conversation-media";
import type { ContentPart } from "../lib/types";
import { MarkdownCodeBlock } from "./MarkdownCodeBlock";

export const ConversationMediaSource = createContext<MediaSource>("");
const labels = { image: "图片", video: "视频", audio: "音频", html: "网页" };

// Only a server-authorized reference can be opened by a Markdown link.
// Local links never navigate the webview to a file:// URL or an app route.
export function MediaLink({ path, parts, children, fallback }: {
  path?: string;
  parts?: ContentPart[];
  children?: ReactNode;
  fallback: ReactNode;
}) {
  if (!path || !parts?.length || /^(?:[a-z]+:|\/\/)/i.test(path)) return fallback;
  let name: string;
  try {
    name = decodeURIComponent(path.split(/[?#]/, 1)[0]).replaceAll("\\", "/").replace(/^\.\//, "");
  } catch { return fallback; }
  // Absolute paths may name a different workspace with the same file suffix.
  // Their validated cards remain available even when there is no exact link.
  const file = mediaParts(parts)?.find(({ artifact }) => artifact.relativePath === name);
  if (!file) return fallback;
  return <button type="button" className="chat-media-link" title={file.artifact.relativePath} onClick={(event) => {
    const media = event.currentTarget.closest("article")?.querySelectorAll<HTMLElement>(".chat-media");
    const card = Array.from(media ?? []).find((item) => item.dataset.artifact === file.artifact.id);
    card?.querySelector<HTMLButtonElement>("[data-open-media]")?.click();
    card?.scrollIntoView({ block: "nearest" });
  }}>{children || file.artifact.filename}</button>;
}

function HTMLPreview({ html, name, showSource = true }: { html: string; name: string; showSource?: boolean }) {
  const [expanded, setExpanded] = useState(false);
  const [source, setSource] = useState(false);
  const doc = useMemo(() => staticHTML(html), [html]);
  return <>
    <div className="chat-media-controls">
      <small>静态预览 · 已禁用脚本和外部资源</small>
      {showSource && <button type="button" onClick={() => setSource(!source)}>{source ? "返回预览" : "查看源码"}</button>}
      {!source && <button type="button" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>{expanded ? "收起" : "展开"}</button>}
    </div>
    {source ? <MarkdownCodeBlock><code>{html}</code></MarkdownCodeBlock> :
      <iframe title={name} aria-label={name} sandbox="" referrerPolicy="no-referrer" srcDoc={doc} className={expanded ? "expanded" : undefined} />}
  </>;
}

function InlineHTML({ html, standalone }: { html: string; standalone: boolean }) {
  const [open, setOpen] = useState(false);
  return <div className="chat-media">
    <div className="chat-media-head"><span>HTML</span><button type="button" aria-expanded={open} onClick={() => setOpen(!open)}>{open ? "关闭预览" : "预览网页"}</button></div>
    {open && <HTMLPreview html={html} name="HTML 静态预览" showSource={standalone} />}
  </div>;
}

export function MediaCard({ part, messageId, load }: { part: ContentPart; messageId: string; load?: (signal: AbortSignal) => Promise<Blob | string> }) {
  const transport = useContext(ConversationMediaSource);
  const ref = useRef<HTMLDivElement>(null);
  const [active, setActive] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [expanded, setExpanded] = useState(false);
  const [resource, setResource] = useState<{ url?: string; html?: string }>();
  const [error, setError] = useState("");
  const [percent, setPercent] = useState(0);
  const { artifact, type } = part;
  const name = artifact.relativePath || artifact.filename;

  // Only desktop images near the viewport load automatically. Mobile network
  // traffic and the lifetime of playback tickets start with a user gesture.
  useEffect(() => {
    if (type !== "image" || artifact.mimeType === "image/svg+xml" || (!load && (typeof transport !== "string" || !transport)) || !ref.current) return;
    if (!window.IntersectionObserver) { setActive(true); return; }
    const observer = new IntersectionObserver((entries) => {
      if (entries.some((entry) => entry.isIntersecting)) {
        setActive(true);
        observer.disconnect();
      }
    }, { rootMargin: "240px" });
    observer.observe(ref.current);
    return () => observer.disconnect();
  }, [type, transport, artifact.mimeType, load]);

  // A history refresh creates fresh message objects. The resource key stays
  // stable, so a playing video or a remote transfer can continue undisturbed.
  const { id, mimeType, source, filename } = artifact;
  const stablePart = useMemo<ContentPart>(() => ({ artifact: { id, mimeType, source, filename }, type }), [id, mimeType, source, filename, type]);
  useEffect(() => {
    if (!active || (!load && !transport)) return;
    const controller = new AbortController();
    const { signal } = controller;
    let objectURL = "";
    setResource(undefined);
    setError("");
    setPercent(0);
    void (load ? load(signal) : loadConversationMedia(transport, messageId, stablePart, signal, setPercent)).then(async (value) => {
      if (signal.aborted) return;
      if (typeof value === "string") setResource({ url: value });
      else if (stablePart.type === "html" || stablePart.artifact.mimeType === "image/svg+xml") {
        const html = await value.text();
        if (!signal.aborted) setResource({ html });
      } else {
        objectURL = URL.createObjectURL(value);
        setResource({ url: objectURL });
      }
    }).catch((err) => { if (!signal.aborted) setError(err instanceof Error ? err.message : "无法读取媒体"); });
    return () => {
      controller.abort();
      if (objectURL) URL.revokeObjectURL(objectURL);
    };
  }, [active, attempt, messageId, stablePart, transport, load]);

  const failed = () => setError("文件不可用或当前设备不支持此格式");
  const retry = () => { setActive(true); setAttempt((value) => value + 1); };
  return <div className="chat-media" ref={ref} data-artifact={artifact.id}>
    <div className="chat-media-head">
      <span title={name}>{name}</span>
      {error ? <button type="button" data-open-media onClick={retry}>重试</button> :
        !active ? <button type="button" data-open-media onClick={() => setActive(true)}>预览{labels[type]}</button> :
        <button type="button" onClick={() => { setActive(false); setResource(undefined); setPercent(0); }}>{resource ? "关闭预览" : "取消"}</button>}
    </div>
    {error ? <small role="status">{error}</small> : active && (
      !resource ? <small role="status">正在读取{percent ? ` ${percent}%` : "…"}</small> :
      resource.html !== undefined ? <HTMLPreview html={resource.html} name={name} /> :
      type === "video" ? <video aria-label={name} controls playsInline preload="metadata" src={resource.url} onError={failed} /> :
      type === "audio" ? <audio aria-label={name} controls preload="metadata" src={resource.url} onError={failed} /> :
      <button type="button" className="chat-media-image" aria-label={expanded ? "缩小图片" : "放大图片"} aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>
        <img src={resource.url} alt={artifact.filename} onError={failed} />
      </button>
    )}
  </div>;
}

export function ConversationMedia({ messageId, parts, content = "" }: {
  messageId?: string;
  parts?: (ContentPart & { messageId?: string })[];
  content?: string;
}) {
  const html = useMemo(() => messageHTML(content), [content]);
  const files = mediaParts(parts);
  if (!html.length && !files?.length) return null;
  return <div className="chat-media-list">
    {files?.map((part) => {
      const owner = "messageId" in part && typeof part.messageId === "string" ? part.messageId : messageId;
      return owner && <MediaCard key={`${owner}:${part.artifact.id}`} part={part} messageId={owner} />;
    })}
    {html.map((source, index) => <InlineHTML key={index} html={source} standalone={source === content} />)}
  </div>;
}
