import { useEffect, useState } from "react";

export type BotActivity = {
  turnId: string;
  turnState: string;
  failed?: boolean;
  phase: string;
  action?: string;
  taskId?: string;
  startedAt: string;
  lastActivityAt?: string;
  heartbeatAt?: string;
  finishedAt?: string;
  recent?: { label: string; taskId?: string; at: string }[];
  usage?: BotTokenUsage;
};

type BotTokenUsage = {
  input_tokens: number;
  output_tokens: number;
  cache_read_input_tokens: number;
  cache_creation_input_tokens: number;
};

export type BotUsageSummary = BotTokenUsage & { reportedTurns: number; recordedTurns: number };

const tokenCount = new Intl.NumberFormat("zh-CN");

export function ProjectBotTokenUsage({ usage }: { usage: BotTokenUsage }) {
  return <div className="project-bot-activity-meta">
    <span>未缓存输入 {tokenCount.format(usage.input_tokens)}</span>
    <span>输出 {tokenCount.format(usage.output_tokens)}</span>
    <span>缓存读取 {tokenCount.format(usage.cache_read_input_tokens)}</span>
    <span>缓存写入 {tokenCount.format(usage.cache_creation_input_tokens)}</span>
  </div>;
}

export function botActivityLabel(phase?: string) {
  const labels: Record<string, string> = {
    starting: "正在启动", replying: "Bot 正在回复", analyzing: "正在分析",
    planning: "正在安排任务", working: "Agent 正在执行", checking: "正在验证", finalizing: "正在整理结果",
  };
  return phase ? labels[phase] : undefined;
}

function timestamp(value?: string) {
  const parsed = value ? Date.parse(value) : NaN;
  return Number.isFinite(parsed) ? parsed : undefined;
}

export function useBotHeartbeatStale(activity: BotActivity | undefined, active: boolean) {
  const lastHeartbeat = active ? timestamp(activity?.heartbeatAt) ?? timestamp(activity?.startedAt) : undefined;
  const [expired, setExpired] = useState<number>();
  useEffect(() => {
    if (lastHeartbeat === undefined) return;
    const timer = window.setTimeout(() => setExpired(lastHeartbeat), Math.max(0, lastHeartbeat + 18_000 - Date.now()));
    return () => window.clearTimeout(timer);
  }, [lastHeartbeat]);
  return lastHeartbeat !== undefined && expired === lastHeartbeat;
}

function duration(seconds: number) {
  if (seconds >= 3600) return `${Math.floor(seconds / 3600)} 小时 ${Math.floor(seconds % 3600 / 60)} 分`;
  if (seconds >= 60) return `${Math.floor(seconds / 60)} 分 ${seconds % 60} 秒`;
  return `${seconds} 秒`;
}

export function ProjectBotActivity({ activity, label, active, stopping, pendingStop, stale, staleMessage, acceptanceMessage, taskTitles, completed, total, onStop }: {
  activity?: BotActivity;
  label: string;
  active: boolean;
  stopping: boolean;
  pendingStop: boolean;
  stale: boolean;
  staleMessage: string;
  acceptanceMessage?: string;
  taskTitles: Map<string, string>;
  completed: number;
  total: number;
  onStop?: () => void;
}) {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    if (!active) return;
    setNow(Date.now());
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [active, activity?.turnId]);
  const started = timestamp(activity?.startedAt);
  const finished = timestamp(activity?.finishedAt);
  const lastActivity = timestamp(activity?.lastActivityAt);
  const elapsedUntil = finished ?? (stale ? timestamp(activity?.heartbeatAt) ?? started : now);
  const elapsed = started !== undefined && elapsedUntil !== undefined && (active || finished !== undefined)
    ? duration(Math.floor(Math.max(0, elapsedUntil - started) / 1000)) : undefined;
  const sinceActivity = lastActivity === undefined ? undefined : Math.floor(Math.max(0, now - lastActivity) / 1000);
  const task = activity?.taskId ? taskTitles.get(activity.taskId) : undefined;
  const action = active ? activity?.action : finished && activity?.phase ? botActivityLabel(activity.phase) : undefined;
  const recent = activity?.recent ?? [];
  const usage = activity?.usage;
  return <section className="project-bot-activity" aria-label="Bot 活动" data-phase={stale ? "uncertain" : activity?.phase} data-live={active && !stopping && !stale || undefined}>
    <div className="project-bot-activity-main">
      <div className="project-bot-activity-title">
        {active && !stopping && !stale && <span className="project-bot-activity-dots" aria-hidden="true"><i /><i /><i /></span>}
        <strong>{stale ? "运行状态暂待确认" : label}</strong>
        {task && <span className="project-bot-activity-task">{task}</span>}
      </div>
      {action && !stale && !stopping && <p>{active ? action : `本轮最后阶段 · ${action}`}</p>}
      {stale && <p role="status">{staleMessage}</p>}
      {acceptanceMessage && !stale && !stopping && <p title={acceptanceMessage} className="project-bot-acceptance-summary">{acceptanceMessage}</p>}
      {(elapsed || total > 0 || active && !stale && sinceActivity !== undefined) && <div className="project-bot-activity-meta">
        {elapsed && <span>{finished ? "本轮用时" : stale ? "上次确认已运行" : "本轮已运行"} {elapsed}</span>}
        {total > 0 && <span>{completed}/{total} 项任务完成</span>}
        {active && !stopping && !stale && sinceActivity !== undefined && <span>{sinceActivity < 5 ? "刚刚有活动" : sinceActivity >= 12 ? `暂时没有新活动 · ${duration(sinceActivity)} 前有更新` : `${duration(sinceActivity)} 前有活动`}</span>}
      </div>}
      {(recent.length > 0 || usage) && <div className="project-bot-activity-details">
        {recent.length > 0 && <details className="project-bot-activity-recent">
          <summary>最近动作</summary>
          <ol>{recent.map((item, index) => <li key={`${item.at}/${index}`}>{item.label}{item.taskId && taskTitles.get(item.taskId) ? ` · ${taskTitles.get(item.taskId)}` : ""}</li>)}</ol>
        </details>}
        {usage && <details className="project-bot-activity-recent">
          <summary>本轮 Token 用量</summary>
          <ProjectBotTokenUsage usage={usage} />
        </details>}
      </div>}
    </div>
    {onStop && <button className="secondary project-bot-activity-stop" type="button" disabled={pendingStop || stopping} onClick={onStop}>{stopping ? "正在停止…" : "停止"}</button>}
  </section>;
}
