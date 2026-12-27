import { formatHistoryTime, type conversationContextView } from "../lib/utils";
import "./conversation-context-readout.css";

export function ConversationContextReadout({ context }: { context: ReturnType<typeof conversationContextView> }) {
  return (
    <span className="conversation-context-readout" data-level={context.level}>
      <span>{context.previous ? "上次上下文" : "上下文"}</span>
      {context.used !== "—" && <b>{context.used}{context.percent !== null && `（${context.percent}%）`}</b>}
      {context.percent === null && <span>{context.previous ? "窗口大小未知" : context.status}</span>}
      {context.recordedAt && <time dateTime={context.recordedAt} title="上次统计保存时间">{formatHistoryTime(context.recordedAt)}</time>}
    </span>
  );
}
