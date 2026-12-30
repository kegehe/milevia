import { memo } from "react";
import ReactMarkdown, { defaultUrlTransform, type Components } from "react-markdown";
import remarkGfm from "remark-gfm";
import { ExternalLink } from "../components/ExternalLink";
import { markdownCodeComponents } from "../components/MarkdownCodeBlock";
import { ProjectBotMediaItem, type BotMedia } from "./ProjectBotMedia";

export type BotEvent = { id: number; kind: string; text: string; taskId?: string; resultVersion?: number; at?: string; media?: BotMedia[] };

const userMessageKinds = new Set(["chat", "work", "code", "ask", "answer", "command"]);
const timeFormat = new Intl.DateTimeFormat("zh-CN", { hour: "2-digit", minute: "2-digit", hour12: false });
const historyTimeFormat = new Intl.DateTimeFormat("zh-CN", {
  year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", hour12: false,
});
const markdownComponents: Components = {
  ...markdownCodeComponents,
  a: ({ href, children }) => href ? <ExternalLink href={href} target="_blank" rel="noopener noreferrer">{children}</ExternalLink> : <span>{children}</span>,
  img: ({ alt }) => alt ? <span>{alt}</span> : null,
  table: ({ children }) => <div className="project-bot-table" tabIndex={0} role="region" aria-label="消息表格"><table>{children}</table></div>,
};

const BotMarkdown = memo(function BotMarkdown({ text }: { text: string }) {
  return <div className="markdown project-bot-markdown"><ReactMarkdown remarkPlugins={[remarkGfm]} components={markdownComponents}
    urlTransform={url => /^https?:\/\//i.test(url) ? defaultUrlTransform(url) : ""}>{text}</ReactMarkdown></div>;
});

export function ProjectBotMessage({ event, taskTitle, waiting, patchBusy, onArtifact, onReply, replyBusy, mediaBase }: {
  event: Omit<BotEvent, "id"> & { id?: number };
  taskTitle?: string;
  waiting: boolean;
  patchBusy: boolean;
  onArtifact?: (version?: number, note?: string) => void;
  onReply?: () => void;
  replyBusy?: boolean;
  mediaBase?: string;
}) {
  const timestamp = event.at ? new Date(event.at) : undefined;
  const time = timestamp && Number.isFinite(timestamp.valueOf())
    ? <time dateTime={event.at} title={timestamp.toLocaleString("zh-CN")}>
      {(timestamp.toDateString() === new Date().toDateString() ? timeFormat : historyTimeFormat).format(timestamp)}
    </time> : null;
  const user = userMessageKinds.has(event.kind);
  const question = event.kind === "question";
  if (event.kind === "status" || event.kind === "task_reference") {
    return <div className="project-bot-event-note" data-event-id={event.id}>
      <span>{event.kind === "task_reference" ? "看板引用" : taskTitle || "状态"}</span>
      <p>{event.text}</p>{time}
    </div>;
  }
  if (event.kind === "report") {
    return <details className="project-bot-report" data-event-id={event.id}>
      <summary>{taskTitle ? `Agent 报告 · ${taskTitle}` : "Agent 报告"} {time}</summary>
      <BotMarkdown text={event.text} />
    </details>;
  }
  return <article className={`project-bot-message${user ? " is-user" : ""}${question ? " is-question" : ""}${waiting ? " is-waiting" : ""}`} data-event-id={event.id}>
    <header><strong>{user ? "我" : "Bot"}</strong>{waiting && <span>待回复</span>}
      {taskTitle && (question || event.kind === "answer") && <small>{event.kind === "answer" ? `回复 · ${taskTitle}` : taskTitle}</small>}
      {time}
    </header>
    {event.text && (user ? <p className="project-bot-text">{event.text}</p> : <BotMarkdown text={event.text} />)}
    {mediaBase && event.media?.map(part => <ProjectBotMediaItem key={part.id} base={mediaBase} part={part} />)}
    {onReply && <button className="secondary" type="button" disabled={replyBusy} aria-label={taskTitle ? `回复「${taskTitle}」的问题` : "回复此问题"} onClick={onReply}>回复</button>}
    {event.kind === "artifact" && onArtifact && <button className="secondary" type="button" disabled={patchBusy} onClick={() => onArtifact(event.resultVersion, event.text)}>
      {event.resultVersion ? `查看第 ${event.resultVersion} 版成果` : "查看当前成果"}
    </button>}
  </article>;
}
