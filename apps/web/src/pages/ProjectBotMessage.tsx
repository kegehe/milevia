import { memo } from "react";
import ReactMarkdown, { defaultUrlTransform, type Components } from "react-markdown";
import remarkGfm from "remark-gfm";
import { markdownCodeComponents } from "../components/MarkdownCodeBlock";

export type BotEvent = { id: number; kind: string; text: string; taskId?: string; resultVersion?: number; at?: string };

const userMessageKinds = new Set(["chat", "work", "code", "ask", "answer", "command"]);
const timeFormat = new Intl.DateTimeFormat("zh-CN", { hour: "2-digit", minute: "2-digit", hour12: false });
const markdownComponents: Components = {
  ...markdownCodeComponents,
  a: ({ href, children }) => href ? <a href={href} target="_blank" rel="noopener noreferrer">{children}</a> : <span>{children}</span>,
  img: ({ alt }) => alt ? <span>{alt}</span> : null,
  table: ({ children }) => <div className="project-bot-table" tabIndex={0} role="region" aria-label="消息表格"><table>{children}</table></div>,
};

const BotMarkdown = memo(function BotMarkdown({ text }: { text: string }) {
  return <div className="markdown project-bot-markdown"><ReactMarkdown remarkPlugins={[remarkGfm]} components={markdownComponents}
    urlTransform={url => /^https?:\/\//i.test(url) ? defaultUrlTransform(url) : ""}>{text}</ReactMarkdown></div>;
});

export function ProjectBotMessage({ event, taskTitle, waiting, patchBusy, onArtifact }: {
  event: BotEvent;
  taskTitle?: string;
  waiting: boolean;
  patchBusy: boolean;
  onArtifact: (version?: number) => void;
}) {
  const timestamp = event.at ? new Date(event.at) : undefined;
  const time = timestamp && Number.isFinite(timestamp.valueOf())
    ? <time dateTime={event.at} title={timestamp.toLocaleString("zh-CN")}>{timeFormat.format(timestamp)}</time> : null;
  const user = userMessageKinds.has(event.kind);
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
  return <article className={`project-bot-message${user ? " is-user" : ""}${waiting ? " is-waiting" : ""}`} data-event-id={event.id}>
    <header><strong>{user ? "我" : "Bot"}</strong>{waiting && <span>待回复</span>}{time}</header>
    {user ? <p className="project-bot-text">{event.text}</p> : <BotMarkdown text={event.text} />}
    {event.kind === "artifact" && <button className="secondary" type="button" disabled={patchBusy} onClick={() => onArtifact(event.resultVersion)}>
      {event.resultVersion ? `查看第 ${event.resultVersion} 版成果` : "查看当前成果"}
    </button>}
  </article>;
}
