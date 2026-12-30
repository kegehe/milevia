import { memo, useEffect, useRef, useState, type ReactNode } from "react";
import ReactMarkdown from "react-markdown";
import remarkGfm from "remark-gfm";
import { copyToClipboard } from "../lib/clipboard";
import { isDesktop } from "../lib/runtime";
import { formatTime } from "../lib/utils";
import { selectedTextWithin, useContextMenu } from "./ContextMenu";
import { ExternalLink } from "./ExternalLink";
import { isOversizedPlainTextMessage, LargeMessageText } from "./LargeMessageText";
import { ConversationMedia, MediaLink } from "./ConversationMedia";
import type { ContentPart } from "../lib/types";
import { markdownCodeComponents } from "./MarkdownCodeBlock";

export function MarkdownImage({ src, alt }: { src?: string; alt?: string }) {
  const label = alt?.trim() || "未命名图片";
  const externalImage = src && /^https:\/\//i.test(src) ? src : "";
  return <span className="markdown-image-reference" role="note">图片：{externalImage ? <ExternalLink href={externalImage} target="_blank" rel="noreferrer">{label}</ExternalLink> : label}</span>;
}

const Markdown = memo(function Markdown({ content, parts }: { content: string; parts?: ContentPart[] }) {
  if (isOversizedPlainTextMessage(content)) return <LargeMessageText content={content} />;
  return <ReactMarkdown remarkPlugins={[remarkGfm]} skipHtml components={{
    ...markdownCodeComponents,
    a: ({ href, children }) => <MediaLink path={href} parts={parts} fallback={<ExternalLink href={href} target="_blank" rel="noreferrer">{children}</ExternalLink>}>{children}</MediaLink>,
    img: ({ src, alt }) => <MediaLink path={src} parts={parts} fallback={<MarkdownImage src={src} alt={alt} />}>{alt}</MediaLink>,
  }}>{content}</ReactMarkdown>;
});

export const ConversationMessage = memo(function ConversationMessage({ role, speaker, createdAt, content, copyContent = content, plainText = false, fail, action, messageId, parts }: {
  messageId?: string;
  parts?: ContentPart[];
  role: "user" | "assistant";
  speaker: string;
  createdAt: string;
  content: string;
  copyContent?: string;
  plainText?: boolean;
  fail: (message: string) => void;
  action?: ReactNode;
}) {
  const [copied, setCopied] = useState(false);
  const copiedTimer = useRef<number | null>(null);
  const contentRef = useRef(copyContent);
  contentRef.current = copyContent;
  const { openMenu, menu } = useContextMenu();

  useEffect(() => () => {
    if (copiedTimer.current !== null) window.clearTimeout(copiedTimer.current);
  }, []);

  async function copy(content = contentRef.current) {
    if (!(await copyToClipboard(content))) {
      fail("无法复制消息，请检查浏览器剪贴板权限。");
      return;
    }
    setCopied(true);
    if (copiedTimer.current !== null) window.clearTimeout(copiedTimer.current);
    copiedTimer.current = window.setTimeout(() => setCopied(false), 1500);
  }

  return <article className={`message ${role}`} onContextMenu={event => {
    if (!isDesktop()) return;
    const selection = selectedTextWithin(event.currentTarget);
    openMenu(event, "消息操作", [
      { label: "复制选中内容", disabled: !selection, action: () => void copy(selection) },
      { label: "复制消息", action: () => void copy() },
    ]);
  }}>
    {menu}
    <header><span className="message-avatar">{speaker.slice(0, 1).toUpperCase()}</span><b>{speaker}</b><time>{formatTime(createdAt)}</time></header>
    <div className="markdown">{plainText
      ? isOversizedPlainTextMessage(content) ? <LargeMessageText content={content} /> : <p className="message-plain-text">{content}</p>
      : <Markdown content={content} parts={parts} />}</div>
    {role === "assistant" && messageId && <ConversationMedia messageId={messageId} parts={parts} content={plainText ? "" : content} />}
    <div className="message-actions glass">
      <button type="button" className={`message-copy${copied ? " copied" : ""}`} data-tip={copied ? "已复制" : "复制消息"} aria-label={copied ? "已复制消息" : "复制消息"} onClick={() => void copy()}>
        {copied
          ? <svg className="message-action-icon message-copy-check" viewBox="0 0 24 24" aria-hidden="true"><path d="M5 12.5 10 17.5 19 7" /></svg>
          : <svg className="message-action-icon" viewBox="0 0 24 24" aria-hidden="true"><rect x="9" y="9" width="11" height="11" rx="2" /><path d="M5 15V6a2 2 0 0 1 2-2h9" /></svg>}
        {copied && <span className="copy-toast" role="status">已复制</span>}
      </button>
      {action && <><span className="message-actions-sep" aria-hidden="true"></span>{action}</>}
    </div>
  </article>;
});
