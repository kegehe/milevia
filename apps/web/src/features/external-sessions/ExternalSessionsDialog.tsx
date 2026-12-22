import { memo, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import ReactMarkdown from "react-markdown";
import remarkGfm from "remark-gfm";
import { ExternalLink } from "../../components/ExternalLink";
import { markdownCodeComponents } from "../../components/MarkdownCodeBlock";
import { api, asRecord } from "../../lib/api";
import type { Event, ExternalSession, ExternalSessionList, ExternalTranscriptPage, Message } from "../../lib/types";
import "./external-sessions.css";

/**
 * 终端原生会话面板（docs/59）。
 *
 * 列表只读 external_sessions 的元数据；预览按稳定 ID cursor 从最新往回翻；认领前要求
 * 用户确认关闭终端里的会话。预览是只读的，渲染规则比主时间线简单（消息气泡 + 工具行），
 * 避免把主时间线的交互状态带进来。
 */

const REASON_TEXT: Record<string, string> = {
  cwd_mismatch: "工作目录不是项目根目录",
  config_dir_mismatch: "Claude 配置目录与项目不一致",
  file_missing: "终端记录已不存在",
  file_changed: "终端记录已被改写，请重新扫描",
  busy: "会话可能仍在终端里运行",
  limit_reached: "导入数量已达上限",
  parse_failed: "无法解析该记录",
  runner_mismatch: "运行环境不一致",
  other_project: "已属于另一个项目",
  adopted: "已导入",
  empty: "没有可导入的对话",
};

const MAX_RENDER_CHARS = 20_000;

type PreviewItem = { kind: "message"; at: string; message: Message } | { kind: "event"; at: string; event: Event };

function MarkdownImage({ src, alt }: { src?: string; alt?: string }) {
  const label = alt?.trim() || "未命名图片";
  const externalImage = src && /^https:\/\//i.test(src) ? src : "";
  return <span className="markdown-image-reference" role="note">图片：{externalImage ? <ExternalLink href={externalImage} target="_blank" rel="noreferrer">{label}</ExternalLink> : label}</span>;
}

// 和主时间线（ConversationMessage）共用同一套 Markdown 规则：GFM、代码块复制按钮、
// 外链改道、图片只展示引用不自动加载；memo 避免加载更早一页时重排已有消息。
const PreviewMarkdown = memo(function PreviewMarkdown({ content }: { content: string }) {
  return <ReactMarkdown remarkPlugins={[remarkGfm]} skipHtml components={{ ...markdownCodeComponents, a: ({ href, children }) => <ExternalLink href={href} target="_blank" rel="noreferrer">{children}</ExternalLink>, img: ({ src, alt }) => <MarkdownImage src={src} alt={alt} /> }}>{content}</ReactMarkdown>;
});

function previewItemKey(item: PreviewItem): string {
  return item.kind === "message" ? `m:${item.message.id}` : `e:${item.event.id}`;
}

function clampText(value: string): string {
  if (value.length <= MAX_RENDER_CHARS) return value;
  return `${value.slice(0, MAX_RENDER_CHARS)}\n…（内容过长，已截断）`;
}

function formatWhen(value?: string): string {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  const diff = Date.now() - date.getTime();
  const minute = 60_000;
  const hour = 60 * minute;
  const day = 24 * hour;
  if (diff < minute) return "刚刚";
  if (diff < hour) return `${Math.floor(diff / minute)} 分钟前`;
  if (diff < day) return `${Math.floor(diff / hour)} 小时前`;
  if (diff < 7 * day) return `${Math.floor(diff / day)} 天前`;
  return date.toLocaleDateString();
}

function toolSummary(name: string, input: Record<string, any>): string {
  if (typeof input.command === "string" && input.command.trim()) return input.command.trim();
  if (typeof input.file_path === "string" && input.file_path.trim()) return input.file_path.trim();
  if (typeof input.path === "string" && input.path.trim()) return input.path.trim();
  if (typeof input.pattern === "string" && input.pattern.trim()) return input.pattern.trim();
  if (typeof input.description === "string" && input.description.trim()) return input.description.trim();
  const keys = Object.keys(input);
  return keys.length ? keys.slice(0, 3).join(" / ") : name;
}

function eventTextResult(event: Event): { id: string; text: string; isError: boolean }[] {
  if (event.type !== "user") return [];
  const payload = asRecord(event.payload);
  const content = asRecord(payload.message).content;
  if (!Array.isArray(content)) return [];
  const results: { id: string; text: string; isError: boolean }[] = [];
  for (const part of content) {
    const block = asRecord(part);
    if (block.type !== "tool_result" || typeof block.tool_use_id !== "string") continue;
    let text = "";
    if (typeof block.content === "string") text = block.content;
    else if (Array.isArray(block.content)) {
      text = block.content
        .map((item: unknown) => {
          const inner = asRecord(item);
          return inner.type === "text" && typeof inner.text === "string" ? inner.text : "";
        })
        .filter(Boolean)
        .join("\n");
    }
    results.push({ id: block.tool_use_id, text, isError: Boolean(block.is_error) });
  }
  return results;
}

function eventToolUses(event: Event): { id: string; name: string; summary: string }[] {
  if (event.type !== "assistant") return [];
  const payload = asRecord(event.payload);
  const content = asRecord(payload.message).content;
  if (!Array.isArray(content)) return [];
  const uses: { id: string; name: string; summary: string }[] = [];
  for (const part of content) {
    const block = asRecord(part);
    if (block.type !== "tool_use" || typeof block.id !== "string") continue;
    const name = typeof block.name === "string" ? block.name : "Tool";
    if (name === "Agent" || name === "Task") continue;
    uses.push({ id: block.id, name, summary: toolSummary(name, asRecord(block.input)) });
  }
  return uses;
}

export function ExternalSessionsDialog({ projectId, close, onAdopted }: { projectId: string; close: () => void; onAdopted: (conversationId: string) => void }) {
  const [sessions, setSessions] = useState<ExternalSession[]>([]);
  const [supported, setSupported] = useState(true);
  const [unsupportedReason, setUnsupportedReason] = useState("");
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [adoptingID, setAdoptingID] = useState("");
  const [confirming, setConfirming] = useState<ExternalSession | null>(null);
  const [previewSession, setPreviewSession] = useState<ExternalSession | null>(null);
  const [previewItems, setPreviewItems] = useState<PreviewItem[]>([]);
  const [previewCursor, setPreviewCursor] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState("");
  const [previewTruncated, setPreviewTruncated] = useState(false);
  const [, setClockTick] = useState(0);
  const previewRequest = useRef(0);
  const previewSessionID = useRef("");
  const listRequest = useRef(0);
  const openRef = useRef(true);

  // StrictMode 会在开发模式下额外执行一次挂载-清理-重新挂载；挂载时显式置回 true。
  useEffect(() => {
    openRef.current = true;
    return () => { openRef.current = false; };
  }, []);
  // 相对时间在面板开着时也要走。
  useEffect(() => {
    const timer = window.setInterval(() => setClockTick((value) => value + 1), 60_000);
    return () => window.clearInterval(timer);
  }, []);

  const loadSessions = useCallback(async (refresh: boolean) => {
    const request = ++listRequest.current;
    setLoading(true);
    setError("");
    try {
      const page = await api<ExternalSessionList>(`/api/projects/${projectId}/external-sessions${refresh ? "?refresh=1" : ""}`);
      if (request !== listRequest.current) return;
      setSessions(page.items || []);
      setSupported(page.supported !== false);
      setUnsupportedReason(page.reason || "");
    } catch (cause) {
      if (request === listRequest.current) setError(cause instanceof Error ? cause.message : "无法读取终端会话");
    } finally {
      if (request === listRequest.current) setLoading(false);
    }
  }, [projectId]);

  // 切换项目时先清空，避免旧项目的行还在列表里被点击。
  useEffect(() => {
    setSessions([]);
    setConfirming(null);
    void loadSessions(false);
  }, [loadSessions]);

  const backToList = useCallback(() => {
    previewRequest.current++;
    previewSessionID.current = "";
    setPreviewSession(null);
    setPreviewItems([]);
    setPreviewCursor("");
    setPreviewError("");
    setPreviewTruncated(false);
    setPreviewLoading(false);
  }, []);

  const appendPreview = useCallback((page: ExternalTranscriptPage, replace: boolean) => {
    const next: PreviewItem[] = [];
    for (const message of page.messages || []) next.push({ kind: "message", at: message.createdAt, message });
    for (const event of page.events || []) next.push({ kind: "event", at: event.createdAt, event });
    setPreviewItems((current) => {
      if (replace) return next;
      // 更早的一页直接前插；按稳定 ID 去重，避免文件增长/重试时出现重复行。
      const known = new Set(current.map(previewItemKey));
      const fresh = next.filter((item) => !known.has(previewItemKey(item)));
      return [...fresh, ...current];
    });
    setPreviewCursor(page.nextCursor || "");
  }, []);

  const openPreview = useCallback(async (session: ExternalSession) => {
    const request = ++previewRequest.current;
    previewSessionID.current = session.id;
    setPreviewSession(session);
    setPreviewItems([]);
    setPreviewCursor("");
    setPreviewError("");
    setPreviewTruncated(false);
    setPreviewLoading(true);
    try {
      const page = await api<ExternalTranscriptPage>(`/api/projects/${projectId}/external-sessions/${session.id}/transcript?limit=200`);
      if (request !== previewRequest.current || previewSessionID.current !== session.id) return;
      if (page.supported === false) {
        setPreviewError(page.reason === "wsl_unsupported" ? "当前环境暂不支持预览 WSL 项目里的终端会话。" : "当前环境暂不支持预览终端会话。");
        return;
      }
      setPreviewTruncated(Boolean(page.truncated));
      appendPreview(page, true);
    } catch (cause) {
      if (request === previewRequest.current && previewSessionID.current === session.id) {
        setPreviewError(cause instanceof Error ? cause.message : "无法读取会话内容");
      }
    } finally {
      if (request === previewRequest.current) setPreviewLoading(false);
    }
  }, [appendPreview, projectId]);

  const loadMorePreview = useCallback(async () => {
    const session = previewSession;
    if (!session || !previewCursor || previewLoading) return;
    const request = previewRequest.current;
    setPreviewLoading(true);
    setPreviewError("");
    try {
      const page = await api<ExternalTranscriptPage>(`/api/projects/${projectId}/external-sessions/${session.id}/transcript?limit=200&cursor=${encodeURIComponent(previewCursor)}`);
      if (request !== previewRequest.current || previewSessionID.current !== session.id) return;
      if (page.stale) {
        setPreviewItems([]);
        setPreviewCursor("");
        setPreviewError("会话内容已变化，请返回列表重新打开预览。");
        return;
      }
      appendPreview(page, false);
    } catch (cause) {
      if (request === previewRequest.current && previewSessionID.current === session.id) {
        setPreviewError(cause instanceof Error ? cause.message : "无法加载更早的记录");
      }
    } finally {
      if (request === previewRequest.current) setPreviewLoading(false);
    }
  }, [appendPreview, previewCursor, previewLoading, previewSession, projectId]);

  const adopt = useCallback(async (session: ExternalSession) => {
    if (session.adoptedConversationId) {
      onAdopted(session.adoptedConversationId);
      return;
    }
    setAdoptingID(session.id);
    setError("");
    try {
      const result = await api<{ conversationId: string }>(`/api/projects/${projectId}/external-sessions/${session.id}/adopt`, { method: "POST" });
      // 用户已经关掉面板：不再强行切会话，导入结果仍在项目历史里。
      if (!openRef.current) return;
      onAdopted(result.conversationId);
    } catch (cause) {
      if (openRef.current) setError(cause instanceof Error ? cause.message : "无法继续该会话");
    } finally {
      if (openRef.current) setAdoptingID("");
    }
  }, [onAdopted, projectId]);

  useEffect(() => {
    const handler = (event: KeyboardEvent) => {
      if (event.key !== "Escape" || adoptingID) return;
      if (previewSessionID.current) backToList();
      else close();
    };
    document.addEventListener("keydown", handler);
    return () => document.removeEventListener("keydown", handler);
  }, [adoptingID, backToList, close]);

  const toolResults = useMemo(() => {
    const map = new Map<string, { text: string; isError: boolean }>();
    for (const item of previewItems) {
      if (item.kind !== "event") continue;
      for (const result of eventTextResult(item.event)) map.set(result.id, { text: result.text, isError: result.isError });
    }
    return map;
  }, [previewItems]);

  const previewRows = useMemo(() => {
    const rows: ReactNode[] = [];
    for (const item of previewItems) {
      if (item.kind === "message") {
        rows.push(
          <div key={item.message.id} className={`xs-bubble xs-${item.message.role}`}>
            <span className="xs-role">{item.message.role === "user" ? "用户" : "助手"}</span>
            <div className="xs-text markdown"><PreviewMarkdown content={clampText(item.message.content)} /></div>
          </div>,
        );
        continue;
      }
      for (const tool of eventToolUses(item.event)) {
        const result = toolResults.get(tool.id);
        rows.push(
          <div key={`${item.event.id}-${tool.id}`} className="xs-tool">
            <span className="xs-tool-name">{tool.name}</span>
            <code>{tool.summary}</code>
            {result && (result.text || result.isError) && (
              <details className={result.isError ? "xs-tool-result error" : "xs-tool-result"}>
                <summary>{result.isError ? "执行失败" : "输出"}</summary>
                <pre>{clampText(result.text || "（无输出）")}</pre>
              </details>
            )}
          </div>,
        );
      }
    }
    return rows;
  }, [previewItems, toolResults]);

  return (
    <div
      className="backdrop history-backdrop"
      role="dialog"
      aria-modal="true"
      aria-labelledby="external-sessions-title"
      onClick={(event) => { if (event.target === event.currentTarget && !adoptingID) close(); }}
    >
      <section className="modal external-sessions-modal">
        <header>
          <div className="external-sessions-heading">
            <div>
              <h2 id="external-sessions-title">{previewSession ? "终端会话预览" : "来自终端的会话"}</h2>
              <small>{previewSession ? previewSession.title : "在终端里直接跑过的 Claude Code 会话"}</small>
            </div>
          </div>
          <button type="button" className="external-sessions-close" title="关闭" aria-label="关闭" disabled={Boolean(adoptingID)} autoFocus onClick={close}>×</button>
        </header>

        {error && <p className="xs-empty xs-error" role="alert">{error}</p>}

        {previewSession ? (
          <div className="xs-preview">
            <div className="xs-preview-toolbar">
              <button type="button" className="secondary" disabled={Boolean(adoptingID)} onClick={backToList}>返回列表</button>
              <span>{previewSession.cwd}</span>
            </div>
            <div className="xs-transcript">
              {previewLoading && previewItems.length === 0 && <p className="xs-empty">正在读取会话…</p>}
              {previewError && <p className="xs-empty xs-error" role="alert">{previewError}</p>}
              {previewTruncated && <p className="xs-empty xs-reason">该记录超过解析上限，预览只包含前面的内容，导入也会被拒绝。</p>}
              {!previewLoading && !previewError && previewItems.length === 0 && <p className="xs-empty">没有可显示的内容</p>}
              {previewRows}
            </div>
            {previewCursor && <button type="button" className="secondary xs-more" disabled={previewLoading || Boolean(adoptingID)} onClick={() => void loadMorePreview()}>{previewLoading ? "加载中…" : "加载更早"}</button>}
          </div>
        ) : (
          <>
            <div className="xs-toolbar">
              <span>{loading ? "正在扫描…" : `${sessions.length} 个终端会话`}</span>
              <button type="button" className="secondary" disabled={loading || Boolean(adoptingID)} onClick={() => void loadSessions(true)}>重新扫描</button>
            </div>
            {confirming && (
              <div className="xs-confirm" role="alertdialog" aria-label="确认继续这个终端会话">
                <div>
                  <b>{confirming.title}</b>
                  <span>继续后 Milevia 会接管这个终端会话。请先关闭终端里仍在运行的这个会话，避免两边同时写入。</span>
                </div>
                <div className="xs-confirm-actions">
                  <button type="button" className="secondary" disabled={Boolean(adoptingID)} onClick={() => setConfirming(null)}>取消</button>
                  <button type="button" className="primary" disabled={Boolean(adoptingID)} onClick={() => { const target = confirming; setConfirming(null); void adopt(target); }}>确认继续</button>
                </div>
              </div>
            )}
            {!loading && !supported && (
              <p className="xs-empty">{unsupportedReason === "wsl_unsupported" ? "WSL 项目里的终端会话暂不支持扫描（后续版本提供）。" : "当前环境暂不支持扫描终端会话。"}</p>
            )}
            {!loading && supported && sessions.length === 0 && !error && (
              <p className="xs-empty">没有找到该项目目录下的终端会话。只有在这个目录里直接运行 Claude Code 产生的会话才会出现在这里。</p>
            )}
            <div className="xs-list">
              {sessions.map((session) => {
                const disabled = Boolean(adoptingID) || (!session.adoptable && !session.adoptedConversationId);
                const reason = session.adoptedConversationId ? "" : REASON_TEXT[session.reason || ""] || (session.adoptable ? "" : session.reason || "");
                return (
                  <div key={session.id} className="xs-row">
                    <div className="xs-row-main">
                      <div className="xs-title">{session.title || "未命名会话"}</div>
                      <div className="xs-meta">
                        <span>Claude</span>
                        {(session.endedAt || session.startedAt) && <span>{formatWhen(session.endedAt || session.startedAt)}</span>}
                        {session.gitBranch && <span>{session.gitBranch}</span>}
                        {session.adoptedConversationId && <span className="xs-adopted">已导入</span>}
                      </div>
                      <div className="xs-path">{session.cwd}</div>
                      {reason && <div className="xs-reason">{reason}</div>}
                    </div>
                    <div className="xs-actions">
                      <button type="button" className="secondary" disabled={Boolean(adoptingID)} onClick={() => void openPreview(session)}>预览</button>
                      <button
                        type="button"
                        className="primary"
                        disabled={disabled}
                        title={reason || ""}
                        onClick={() => session.adoptedConversationId ? void adopt(session) : setConfirming(session)}
                      >
                        {adoptingID === session.id ? "导入中…" : session.adoptedConversationId ? "打开" : "继续这个会话"}
                      </button>
                    </div>
                  </div>
                );
              })}
            </div>
          </>
        )}
      </section>
    </div>
  );
}
