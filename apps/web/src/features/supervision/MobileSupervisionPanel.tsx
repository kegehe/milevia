import { useEffect, useRef, useState } from "react";
import type { MobileRpcTransport } from "../remote/mobile-rpc";
import { label, progressLabel, processStageText, protectionMessage, lateAnswerMessage, mergeProcess, mergeSessions, sessionInHistory, terminal, type AnswerReceipt, type Capabilities, type Detail, type ProcessEntry, type ProcessPage, type Session } from "./model";
import { SupervisionResultSummary } from "./SupervisionResultSummary";
import { sendSupervisionWrite } from "./requests";
import "../optimization/mobile-optimization.css";
import "./mobile-supervision.css";

type MobileStatus = Pick<Detail, "session" | "progress" | "protection" | "questions" | "captureError" | "schedulerError" | "result">;
type Task = { id: string; title?: string | null; description?: string | null; status: string };

function errorText(cause: unknown) {
  return cause instanceof Error ? cause.message : String(cause);
}

function processText(entry: ProcessEntry) {
  if (entry.type === "verification.output") return (entry.payload as { text?: string } | null)?.text;
  if (entry.type === "supervision.progress") return processStageText(entry.payload);
  return entry.content;
}

export function MobileSupervisionPanel({ instanceId, projectId, projectName, tasks, transport, onClose }: {
  instanceId: string;
  projectId: string;
  projectName: string;
  tasks: Task[];
  transport: MobileRpcTransport;
  onClose: () => void;
}) {
  const [sessions, setSessions] = useState<Session[]>([]);
  const [selected, setSelected] = useState<string>();
  const [caps, setCaps] = useState<Capabilities>();
  const [agent, setAgent] = useState("");
  const [picked, setPicked] = useState<string[]>([]);
  const [detail, setDetail] = useState<MobileStatus>();
  const [entries, setEntries] = useState<ProcessEntry[]>([]);
  const [answers, setAnswers] = useState<Record<string, string>>({});
  const [lateAnswer, setLateAnswer] = useState(false);
  const [instruction, setInstruction] = useState("");
  const [acceptDrift, setAcceptDrift] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [setupError, setSetupError] = useState("");
  const [statusError, setStatusError] = useState("");
  const [processError, setProcessError] = useState("");
  const [refresh, setRefresh] = useState(0);
  const [retrySetup, setRetrySetup] = useState(0);
  const [before, setBefore] = useState<Session>();
  const closeButton = useRef<HTMLButtonElement>(null);
  const mounted = useRef(false);
  // Keep the watermarks across refreshes and control actions in the same session.
  const processCursor = useRef({ afterMessage: 0, afterEvent: 0 });

  async function read<T>(op: string, params: unknown, signal?: AbortSignal) {
    const reply = await transport(`supervision.${op}`, params, undefined, signal);
    if (!reply.ok) throw Error(reply.error || "读取托管信息失败");
    return reply.data as T;
  }

  useEffect(() => {
    mounted.current = true;
    const prior = document.activeElement;
    closeButton.current?.focus();
    return () => {
      mounted.current = false;
      if (prior instanceof HTMLElement) prior.focus();
    };
  }, []);

  useEffect(() => {
    if (selected !== undefined) return;
    const controller = new AbortController();
    void read<Session[]>("list", {}, controller.signal).then(list => {
      if (controller.signal.aborted) return;
      const history = list.filter(sessionInHistory);
      setSetupError("");
      setSessions(current => mergeSessions(current, list));
      setBefore(history.length === 100 ? history[99] : undefined);
      setSelected(current => current ?? list[0]?.id ?? "");
    }).catch(cause => { if (!controller.signal.aborted) setSetupError(errorText(cause)); });
    return () => controller.abort();
  }, [selected, transport, retrySetup]);

  useEffect(() => {
    if (selected !== "" || caps) return;
    const controller = new AbortController();
    void read<Capabilities>("capabilities", {}, controller.signal).then(value => {
      if (controller.signal.aborted) return;
      setSetupError("");
      setCaps(value);
      const preferred = value.agents.find(item => item.agentId === value.defaultAgentId && item.available) ?? value.agents.find(item => item.available);
      setAgent(preferred?.agentId ?? "");
    }).catch(cause => { if (!controller.signal.aborted) setSetupError(errorText(cause)); });
    return () => controller.abort();
  }, [caps, selected, transport, retrySetup]);

  useEffect(() => {
    processCursor.current = { afterMessage: 0, afterEvent: 0 };
    setEntries([]);
    setDetail(undefined);
    setAnswers({});
    setLateAnswer(false);
    setInstruction("");
    setAcceptDrift(false);
    setProcessError("");
    setStatusError("");
    setSetupError("");
  }, [selected]);

  useEffect(() => {
    if (!selected) return;
    const controller = new AbortController();
    let timer = 0;
    async function poll() {
      let nextPoll = 4000;
      try {
        const value = await read<MobileStatus>("status", { supervisionID: selected }, controller.signal);
        if (controller.signal.aborted) return;
        setStatusError("");
        setDetail(current => current && current.session.stateVersion > value.session.stateVersion ? current : value);
        setSessions(list => mergeSessions(list, [value.session]));
        if (terminal(value.session.state) && !value.session.workspaceHeld && value.protection?.state !== "releasing") nextPoll = 12000;
      } catch (cause) {
        if (!controller.signal.aborted) setStatusError(errorText(cause));
      }
      if (!controller.signal.aborted) timer = window.setTimeout(() => void poll(), nextPoll);
    }
    void poll();
    return () => { controller.abort(); window.clearTimeout(timer); };
  }, [selected, transport, refresh]);

  // 过程读取可能在中继上等待，状态和待回答的问题仍按各自的间隔刷新。
  const processTerminal = detail?.session.id === selected && terminal(detail?.session.state ?? "");
  useEffect(() => {
    if (!selected) return;
    const controller = new AbortController();
    let timer = 0;
    async function poll() {
      try {
        const cursor = processCursor.current;
        const page = await read<ProcessPage>("process", {
          supervisionID: selected,
          tail: "1",
          afterMessage: String(cursor.afterMessage),
          afterEvent: String(cursor.afterEvent),
        }, controller.signal);
        if (!controller.signal.aborted) {
          processCursor.current = { afterMessage: page.afterMessage, afterEvent: page.afterEvent };
          const incoming = [...page.messages, ...page.events];
          if (incoming.length) {
            setEntries(previous => {
              const merged = mergeProcess(previous, incoming);
              const messages = merged.filter(entry => !entry.type).sort((a, b) => a.cursor - b.cursor).slice(-20);
              const events = merged.filter(entry => entry.type).sort((a, b) => a.cursor - b.cursor).slice(-40);
              return mergeProcess([], [...messages, ...events]);
            });
          }
          setProcessError("");
        }
      } catch (cause) {
        if (!controller.signal.aborted) setProcessError(errorText(cause));
      }
      if (!controller.signal.aborted) timer = window.setTimeout(() => void poll(), processTerminal ? 12000 : 4000);
    }
    void poll();
    return () => { controller.abort(); window.clearTimeout(timer); };
  }, [selected, transport, refresh, processTerminal]);

  async function loadHistory() {
    if (!before || busy) return;
    setBusy(true);
    try {
      const list = await read<Session[]>("list", { before: before.id, beforeAt: before.createdAt });
      if (!mounted.current) return;
      setSessions(current => mergeSessions(current, list));
      setBefore(list.length === 100 ? list[99] : undefined);
    } catch (cause) {
      if (mounted.current) setError(errorText(cause));
    } finally {
      if (mounted.current) setBusy(false);
    }
  }

  async function write(op: string, input: Record<string, unknown>, pathParams: Record<string, string> = {}, after?: (value: unknown) => void) {
    if (busy) return;
    setBusy(true);
    setError("");
    const scope = ["mobile", instanceId, projectId, op, ...Object.values(pathParams)].join("/");
    try {
      const value = await sendSupervisionWrite(scope, "POST", input, async pending => {
        const reply = await transport(`supervision.${op}`, { ...pathParams, requestKey: pending.key, input: JSON.parse(pending.body) }, op === "start" || op === "control" ? 120000 : 20000);
        if (!reply.ok) throw Object.assign(Error(reply.error || "托管操作失败"), { status: reply.status });
        return reply.data;
      });
      if (mounted.current) {
        if (op === "start" || op === "control") {
          const updated = value as Session | undefined;
          if (updated && updated.id === selected) {
            setDetail(current => current && current.session.stateVersion <= updated.stateVersion ? { ...current, session: updated } : current);
            setSessions(current => mergeSessions(current, [updated]));
          }
        }
        after?.(value);
      }
    } catch (cause) {
      if (mounted.current) setError(errorText(cause));
    } finally {
      if (mounted.current) { setBusy(false); setRefresh(value => value + 1); }
    }
  }

  const session = detail?.session?.id === selected ? detail?.session : undefined;
  const active = session && session.state !== "draft" && !terminal(session.state);
  const handoff = session && terminal(session.state) ? protectionMessage(detail?.protection?.state) : "";
  const canDelete = !!session && (session.state === "draft" ||
    (terminal(session.state) && !session.workspaceHeld && ["released", "not_acquired"].includes(detail?.protection?.state ?? "")));
  useEffect(() => { setConfirmDelete(false); }, [selected, session?.state, canDelete]);

  async function deleteSession() {
    if (!session || !canDelete || busy) return;
    setBusy(true);
    setError("");
    try {
      const reply = await transport("supervision.delete", {
        supervisionID: session.id,
        stateVersion: String(session.stateVersion),
      }, 120000);
      if (!reply.ok) throw Error(reply.error || "删除托管记录失败");
      if (!mounted.current) return;
      setSessions(list => list.filter(item => item.id !== session.id));
      setSelected("");
    } catch (cause) {
      if (mounted.current) setError(errorText(cause));
    } finally {
      if (mounted.current) {
        setBusy(false);
        setConfirmDelete(false);
        setRefresh(value => value + 1);
      }
    }
  }
  const availableTasks = tasks.filter(task => task.status === "todo" || task.status === "action_required");
  const taskIds = picked.filter(id => availableTasks.some(task => task.id === id));
  const pathParams = { supervisionID: selected ?? "" };
  const control = (action: string) => session && void write("control", { action, stateVersion: session.stateVersion, acceptDrift: action === "resume" && acceptDrift }, pathParams);
  const answerQuestion = (questionId: string) => {
    if (!answers[questionId]?.trim()) return;
    setLateAnswer(false);
    void write("answer", { answer: answers[questionId] }, { ...pathParams, questionID: questionId }, value => {
      setLateAnswer((value as AnswerReceipt | undefined)?.late === true);
    });
  };
  return <section className="mobile-optimization mobile-supervision" role="dialog" aria-modal="true" aria-labelledby="mobile-supervision-title">
    <header className="mobile-optimization-header"><div><small>{projectName}</small><h2 id="mobile-supervision-title">任务托管</h2></div><button ref={closeButton} type="button" onClick={onClose} aria-label="关闭任务托管">×</button></header>
    <div className="mobile-optimization-content mobile-supervision-content">
      {error && <p role="alert">{error} <button type="button" onClick={() => { setError(""); setRefresh(value => value + 1); }}>关闭提示</button></p>}
      {setupError && <p role="alert">{setupError} <button type="button" onClick={() => { setSetupError(""); setRetrySetup(value => value + 1); }}>重试读取</button></p>}
      {statusError && <p role="alert">读取托管状态失败。{statusError} <button type="button" onClick={() => setRefresh(value => value + 1)}>重试读取</button></p>}
      {lateAnswer && <p role="status">{lateAnswerMessage}</p>}
      {selected === undefined && !setupError && <p role="status">正在读取托管会话…</p>}
      <label>托管会话<select value={selected ?? ""} disabled={busy || selected === undefined} onChange={event => { setSelected(event.target.value); setError(""); }}>
        <option value="">新建托管</option>{sessions.map(item => <option value={item.id} key={item.id}>{label(item.state)} · {new Date(item.createdAt).toLocaleString()}</option>)}
      </select></label>
      {before && <button type="button" disabled={busy} onClick={() => void loadHistory()}>更早的会话</button>}
      {selected === "" && <form onSubmit={event => { event.preventDefault(); if (agent && taskIds.length && caps && taskIds.length <= caps.maxTasks) void write("create", { taskIds, schedulerAgentId: agent }, {}, value => { const created = value as Session; setSessions(list => mergeSessions(list, [created])); setSelected(created.id); }); }}>
        <label>调度工具<select value={agent} disabled={busy || !caps} onChange={event => setAgent(event.target.value)}><option value="">选择可用工具</option>{caps?.agents.map(item => <option key={item.agentId} value={item.agentId} disabled={!item.available}>{item.name ?? item.agentId}{item.available ? "" : ` · ${label(item.state ?? "capability_unavailable")}`}</option>)}</select></label>
        <fieldset><legend>选择任务</legend>{availableTasks.map(task => <label key={task.id}><input type="checkbox" checked={picked.includes(task.id)} onChange={event => setPicked(previous => event.target.checked ? [...previous, task.id] : previous.filter(id => id !== task.id))} />{task.title || task.description || task.id}</label>)}{availableTasks.length === 0 && <p>当前没有可托管的任务</p>}</fieldset>
        <button type="submit" disabled={busy || !agent || !taskIds.length || taskIds.length > (caps?.maxTasks ?? 0)}>创建托管草稿</button>
      </form>}
      {session && <>
        <div className="mobile-supervision-status"><strong>{label(session.state)}</strong>{session.reason && <span>{label(session.reason)}</span>}
          {active && detail?.progress && <span>{progressLabel(detail.progress.phase)}</span>}<small>已用回合 {session.usedTurns} / {session.budget.maxAgentTurns}</small></div>
        {terminal(session.state) && detail?.result && <section aria-label="托管结果"><SupervisionResultSummary result={detail.result} /></section>}
        {handoff && <p role="status">{handoff}</p>}
        {detail?.captureError && <p role="alert">{detail.captureError}</p>}{detail?.schedulerError && <p role="alert">{detail.schedulerError}</p>}
        <div className="mobile-supervision-actions">
          {session.state === "draft" && <button type="button" disabled={busy} onClick={() => void write("start", { stateVersion: session.stateVersion }, pathParams)}>启动托管</button>}
          {active && ["running", "finalizing"].includes(session.state) && <button type="button" disabled={busy} onClick={() => control("pause")}>暂停</button>}
          {active && ["paused", "needs_input"].includes(session.state) && <button type="button" disabled={busy} onClick={() => control("resume")}>核对并继续</button>}
          {active && session.state !== "stopping" && <button type="button" disabled={busy} onClick={() => control("stop")}>停止并交还</button>}
          {canDelete && <button type="button" disabled={busy} onClick={() => setConfirmDelete(true)}>删除托管记录</button>}
        </div>
        {canDelete && confirmDelete && <div className="mobile-supervision-actions">
          <p role="status">永久删除这次托管的过程、证据和产物。任务看板中的任务及项目文件会保留。</p>
          <button type="button" disabled={busy} onClick={() => void deleteSession()}>确认删除</button>
          <button type="button" disabled={busy} onClick={() => setConfirmDelete(false)}>取消</button>
        </div>}
        {active && ["paused", "needs_input"].includes(session.state) && <label><input type="checkbox" checked={acceptDrift} onChange={event => setAcceptDrift(event.target.checked)} />接受当前目录与规则变化并重新验收</label>}
        {active && session.state !== "stopping" && session.control !== "stop" && detail?.questions.filter(question => !question.answered && !question.expired).map(question => <form key={question.id} onSubmit={event => { event.preventDefault(); answerQuestion(question.id); }}>
          <label>{question.question}<textarea value={answers[question.id] ?? ""} maxLength={4000} onChange={event => setAnswers(current => ({ ...current, [question.id]: event.target.value }))} /></label><button disabled={busy || !answers[question.id]?.trim()}>提交回答</button>
        </form>)}
        {active && session.state !== "stopping" && <form onSubmit={event => { event.preventDefault(); if (instruction.trim()) void write("instructions", { content: instruction, stateVersion: session.stateVersion }, pathParams, () => setInstruction("")); }}><label>补充要求<textarea value={instruction} maxLength={6000} onChange={event => setInstruction(event.target.value)} /></label><button disabled={busy || !instruction.trim()}>提交要求</button></form>}
        <h3>近期过程</h3>{processError && <p role="status">{processError}</p>}
        {entries.map(entry => { const content = processText(entry); return typeof content === "string" && content ? <article key={entry.id}><small>{label(entry.agentRole)} · {new Date(entry.createdAt).toLocaleTimeString()}</small><pre>{content}</pre></article> : null; })}
      </>}
    </div>
  </section>;
}
