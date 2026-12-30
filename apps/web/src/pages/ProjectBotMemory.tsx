import { useCallback, useEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { api } from "../lib/api";

type MemoryNote = {
  id: string; version: number; state: string; kind: string; text: string; path?: string;
  assignmentId: string; sourceEvent?: number; checkId?: string; sourceVersion?: number; reason?: string; updatedAt: string;
};
type RuleProposal = { id: string; version: number; oldRules: string; newRules: string; assignmentId: string; sourceEvent: number };
type MemoryPage = {
  state: { enabled: boolean; version: number }; notes: MemoryNote[]; hasMore: boolean;
  ruleProposal?: RuleProposal; waiting: number; failed: number; workspaceChanged?: boolean;
};
type MemorySource = { available: boolean; excerpt?: string; snapshot?: string; outcome?: string; runtime?: string; generation?: number; requirements?: number };

const message = (error: unknown) => error instanceof Error ? error.message : "无法操作项目记忆";

export function ProjectBotMemory({ base, conversationPath, correction }: {
  base: string; conversationPath: string; correction?: { eventId: number; priorEventId: number };
}) {
  const [tab, setTab] = useState<"active" | "pending">("active");
  const [offset, setOffset] = useState(0);
  const [data, setData] = useState<MemoryPage>();
  const [error, setError] = useState("");
  const [status, setStatus] = useState("");
  const [busy, setBusy] = useState(false);
  const [edit, setEdit] = useState<{ id: string; version: number; text: string }>();
  const [forget, setForget] = useState<{ id: string; version: number }>();
  const [source, setSource] = useState<{ id: string; value: MemorySource }>();
  const [loadedQuery, setLoadedQuery] = useState("");
  const loadSequence = useRef(0);
  const query = `${base}/memory?state=${tab}&offset=${offset}`;

  const load = useCallback(async (signal?: AbortSignal) => {
    const sequence = ++loadSequence.current;
    try {
      const next = await api<MemoryPage>(query, { signal }, 0);
      if (!signal?.aborted && sequence === loadSequence.current) {
        setData(next);
        setLoadedQuery(query);
      }
    } catch (cause) {
      if (!signal?.aborted && sequence === loadSequence.current) setError(message(cause));
    }
  }, [query]);

  useEffect(() => {
    const controller = new AbortController();
    void load(controller.signal);
    const timer = window.setInterval(() => void load(controller.signal), 15_000);
    return () => {
      controller.abort();
      window.clearInterval(timer);
    };
  }, [load]);

  const change = async (id: string, body: object, success: string) => {
    loadSequence.current++;
    setBusy(true);
    setError("");
    setStatus("");
    try {
      await api(`${base}/memory${id ? "/" + encodeURIComponent(id) : ""}`, {
        method: "PUT", body: JSON.stringify(body),
      });
      setStatus(success);
      setEdit(undefined);
      setForget(undefined);
      setSource(undefined);
    } catch (cause) {
      setError(message(cause));
    } finally {
      await load();
      setBusy(false);
    }
  };

  const readSource = async (id: string) => {
    if (source?.id === id) {
      setSource(undefined);
      return;
    }
    setBusy(true);
    setError("");
    try {
      setSource({ id, value: await api<MemorySource>(`${base}/memory/${encodeURIComponent(id)}`, undefined, 0) });
    } catch (cause) {
      setError(message(cause));
    } finally {
      setBusy(false);
    }
  };

  const state = data?.state;
  const proposal = data?.ruleProposal;
  const selectTab = (next: typeof tab) => {
    setTab(next);
    setOffset(0);
    setSource(undefined);
    setEdit(undefined);
    setForget(undefined);
    setError("");
  };
  return <div className="project-bot-memory">
    <p className="project-bot-agent-note">从本项目的新任务回执和用户纠正中整理经验，供后续对话使用。</p>
    {state && <div className="project-bot-memory-actions">
      <button type="button" className="secondary" disabled={busy} onClick={() => void change("", {
        enabled: !state.enabled, version: state.version,
      }, state.enabled ? "已关闭项目记忆" : "已开启项目记忆")}>{state.enabled ? "关闭项目记忆" : "开启项目记忆"}</button>
      {data?.workspaceChanged && <button type="button" className="secondary" disabled={busy} onClick={() => void change("", {
        enabled: true, version: state.version,
      }, "已绑定当前工作区")}>绑定当前工作区</button>}
      {state.enabled && correction && <button type="button" className="secondary" disabled={busy} onClick={() => void change("", {
        action: "correction", ...correction,
      }, "已提交最近的用户消息供整理")}>从最近的纠正学习</button>}
    </div>}
    {proposal?.id && <article className="project-bot-memory-note">
      <strong>项目规则变更提议</strong>
      <p>当前规则</p><pre>{proposal.oldRules || "空"}</pre>
      <p>拟保存规则</p><pre>{proposal.newRules || "空"}</pre>
      <div className="project-bot-memory-actions">
        <Link to={`${conversationPath}/${encodeURIComponent(proposal.assignmentId)}`}>查看来源对话</Link>
        <button className="secondary" type="button" disabled={busy} onClick={() => void change("rules", {
          action: "forget", version: proposal.version, text: proposal.id,
        }, "已驳回规则提议")}>驳回</button>
        <button className="primary" type="button" disabled={busy} onClick={() => void change("rules", {
          action: "approve", version: proposal.version, text: proposal.id,
        }, "已保存项目规则")}>确认规则变更</button>
      </div>
    </article>}
    <div className="project-bot-memory-actions" aria-label="记忆列表">
      <button type="button" className="secondary" aria-pressed={tab === "active"} disabled={busy} onClick={() => selectTab("active")}>已在用与回执</button>
      <button type="button" className="secondary" aria-pressed={tab === "pending"} disabled={busy} onClick={() => selectTab("pending")}>待确认</button>
      <button type="button" className="secondary" disabled={busy} onClick={() => { setError(""); void load(); }}>刷新</button>
    </div>
    {!!data?.waiting && <p role="status">有 {data.waiting} 条经验等待整理</p>}
    {!!data?.failed && <p role="status">有 {data.failed} 条经验整理失败</p>}
    {status && <p role="status">{status}</p>}
    {error && <p className="project-bot-error" role="alert">{error}</p>}
    {loadedQuery !== query && !error && <p>正在读取…</p>}
    {loadedQuery === query && !data?.notes.length && <p>暂无条目</p>}
    {loadedQuery === query && data?.notes.map(note => {
      const editing = edit?.id === note.id ? edit : undefined;
      const forgetting = forget?.id === note.id ? forget : undefined;
      const currentSource = source?.id === note.id ? source.value : undefined;
      return <article key={note.id} className="project-bot-memory-note">
        <p>{note.text}</p>
        <small>{note.kind === "check" ? "独立验证" : note.kind === "apply" ? "应用回执" : note.kind === "lesson" ? "任务经验" : "用户纠正"} · {new Date(note.updatedAt).toLocaleString()}</small>
        {note.path && <code>{note.path}</code>}
        {note.reason && <small>{note.reason}</small>}
        {editing && <label>记忆正文<textarea value={editing.text} rows={3} maxLength={220} disabled={busy}
          onChange={event => setEdit({ ...editing, text: event.target.value })} /></label>}
        {currentSource && <div className="project-bot-memory-source">
          {currentSource.available ? <>
            {currentSource.excerpt && <p>{currentSource.excerpt}</p>}
            {note.checkId && <p>检查编号 <code>{note.checkId}</code></p>}
            {note.sourceEvent && <p>消息编号 {note.sourceEvent}</p>}
            {currentSource.outcome && <p>检查结果 {currentSource.outcome === "passed" ? "通过" : currentSource.outcome}</p>}
            {currentSource.snapshot && <p>快照 <code>{currentSource.snapshot}</code></p>}
            {currentSource.runtime && <p>运行时标识 <code>{currentSource.runtime.slice(0, 12)}</code> · 候选代次 {currentSource.generation}</p>}
            <Link to={`${conversationPath}/${encodeURIComponent(note.assignmentId)}`}>打开来源对话</Link>
          </> : <p>该来源已不可用</p>}
        </div>}
        {forgetting && <p>忘记后，此条记忆将从后续对话中撤回。</p>}
        <div className="project-bot-memory-actions">
          <button className="secondary" type="button" disabled={busy} onClick={() => void readSource(note.id)}>{currentSource ? "收起来源" : "查看来源"}</button>
          {editing ? <>
            <button className="secondary" type="button" disabled={busy} onClick={() => setEdit(undefined)}>取消</button>
            <button className="primary" type="button" disabled={busy || !editing.text.trim()} onClick={() => void change(note.id, {
              action: "edit", text: editing.text, version: editing.version,
            }, "已保存修正")}>保存修正</button>
          </> : forgetting ? <>
            <button className="secondary" type="button" disabled={busy} onClick={() => setForget(undefined)}>取消</button>
            <button className="primary" type="button" disabled={busy} onClick={() => void change(note.id, {
              action: "forget", version: forgetting.version,
            }, "已忘记该条目")}>确认忘记</button>
          </> : <>
            {note.state === "pending" && <button className="primary" type="button" disabled={busy} onClick={() => void change(note.id, {
              action: "approve", version: note.version,
            }, "已确认该条目")}>确认</button>}
            {note.kind !== "apply" && <button className="secondary" type="button" disabled={busy} onClick={() => setEdit({ id: note.id, version: note.version, text: note.text })}>修正</button>}
            <button className="secondary" type="button" disabled={busy} onClick={() => setForget({ id: note.id, version: note.version })}>忘记</button>
          </>}
        </div>
      </article>;
    })}
    {loadedQuery === query && (offset > 0 || data?.hasMore) && <div className="project-bot-memory-actions">
      <button className="secondary" type="button" disabled={busy || !offset} onClick={() => setOffset(Math.max(0, offset - 20))}>上一页</button>
      <button className="secondary" type="button" disabled={busy || !data?.hasMore} onClick={() => setOffset(offset + 20)}>下一页</button>
    </div>}
  </div>;
}
