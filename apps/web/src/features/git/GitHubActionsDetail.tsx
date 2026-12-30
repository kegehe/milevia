import { useEffect, useRef, useState } from "react";
import CustomSelect from "../../components/CustomSelect";
import { ExternalLink } from "../../components/ExternalLink";
import { githubAPIError, githubOperationError, githubWriteReceipt, type GitHubRequest, type GitHubRun, type GitHubRunTarget } from "./github-workbench-model";

type Job = {
  id: number;
  name: string;
  status: string;
  conclusion?: string;
  steps: { name: string; status: string; conclusion?: string }[];
};
type RunDetail = {
  run: GitHubRun;
  attempt: number;
  attemptStatus: string;
  attemptConclusion?: string;
  jobs: Job[];
  selectedJob?: Job | null;
  hasMore: boolean;
};
type Action = "rerun" | "rerun-failed-jobs" | "cancel";
const labels: Record<Action, string> = { rerun: "重跑整次", "rerun-failed-jobs": "重跑失败 Job", cancel: "取消运行" };
const statuses: Record<string, string> = {
  in_progress: "进行中", queued: "排队中", pending: "等待中", waiting: "等待操作", completed: "已完成",
  success: "成功", failure: "失败", cancelled: "已取消", skipped: "已跳过", timed_out: "超时", action_required: "等待操作", neutral: "中性",
};

type JobLogData = { log: string; truncated?: boolean; evidenceId?: string; target?: { title?: string; blocked?: string } };
function JobLog({ request, url, sendURL, conversationId }: {
  request: GitHubRequest;
  url: string;
  sendURL: string;
  conversationId?: string;
}) {
  const [result, setResult] = useState<JobLogData | null>(null);
  const [sendNotice, setSendNotice] = useState("");
  const [sendExpired, setSendExpired] = useState(false);
  const [sent, setSent] = useState(false);
  const [sending, setSending] = useState(false);
  const sentLock = useRef(false);
  const [notice, setNotice] = useState("");
  const [revision, setRevision] = useState(0);
  const [copied, setCopied] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    void request<JobLogData>(url, { signal: controller.signal }).then((response) => {
      if (!controller.signal.aborted) setResult(response);
    }).catch((cause) => {
      if (!controller.signal.aborted) setNotice(githubAPIError(cause).message);
    });
    return () => controller.abort();
  }, [request, revision, url]);
  async function send() {
    if (!result?.evidenceId || !conversationId || sentLock.current) return;
    sentLock.current = true;
    setSending(true);
    setSendNotice("");
    try {
      await request(sendURL, { method: "POST", body: JSON.stringify({ evidenceId: result.evidenceId, conversationId }) });
      setSent(true);
    } catch (cause) {
      const error = githubAPIError(cause);
      setSendExpired(["github_preview_expired", "github_stale", "github_workspace_changed"].includes(error.code || ""));
      setSendNotice(githubOperationError(cause));
    } finally {
      sentLock.current = false;
      setSending(false);
    }
  }
  return <div className="github-ci-preview">
    {notice ? <p role="alert">{notice} <button className="secondary" type="button" onClick={() => { setNotice(""); setRevision((value) => value + 1); }}>重试日志</button></p>
      : !result ? <p role="status">正在读取 Job 日志…</p>
      : result.log ? <>
        <pre aria-label="Job 日志" tabIndex={0}>{result.log}</pre>
        {result.truncated && <small>已截取部分日志。完整日志见 GitHub 运行详情。</small>}
        <button type="button" className="secondary" onClick={() => void navigator.clipboard.writeText(result.log)
          .then(() => setCopied(true)).catch(() => setSendNotice("无法访问剪贴板，可选中日志手动复制。"))}>{copied ? "日志已复制" : "复制日志"}</button>
        {result.target?.title && <small>目标会话 · {result.target.title}</small>}
        {result.target?.blocked && <small>{result.target.blocked}</small>}
        {sent ? <p role="status">已发给会话。</p> : result.evidenceId && !sendExpired && <button className="primary" disabled={sending}
          type="button" onClick={() => void send()}>{sending ? "正在发送…" : "发给此会话"}</button>}
        {sendNotice && <p role="alert">{sendNotice} {sendExpired && <button className="secondary" type="button" onClick={() => {
          setResult(null);
          setSendNotice("");
          setSendExpired(false);
          setRevision((value) => value + 1);
        }}>重新读取日志</button>}</p>}
      </> : <p>此 Job 没有可显示的日志。</p>}
  </div>;
}

export function GitHubActionsDetail({ request, apiRoot, query, repo, target, conversationId, onBack, onPull, onOperation }: {
  request: GitHubRequest;
  apiRoot: string;
  query: string;
  repo: string;
  target: GitHubRunTarget;
  conversationId?: string;
  onBack: () => void;
  onPull: (number: number) => void;
  onOperation: () => void;
}) {
  const [attempt, setAttempt] = useState<number>();
  const [originJob, setOriginJob] = useState(target.jobId);
  const [jobID, setJobID] = useState(target.jobId);
  const [detail, setDetail] = useState<RunDetail | null>(null);
  const [revision, setRevision] = useState(0);
  const [page, setPage] = useState(1);
  const [loading, setLoading] = useState(true);
  const [notice, setNotice] = useState("");
  const [readError, setReadError] = useState("");
  const [confirm, setConfirm] = useState<{ action: Action; attempt: number }>();
  const [waiting, setWaiting] = useState<{ action: Action; attempt: number; uncertain?: boolean }>();
  const [busy, setBusy] = useState(false);
  const pending = useRef(false);
  const alive = useRef(true);
  const path = apiRoot + "/actions/runs/" + target.runId;
  const current = detail?.run;
  const isLatest = Boolean(detail && detail.attempt === current?.runAttempt);
  const viewedStatus = detail?.attemptConclusion || detail?.attemptStatus || (isLatest ? current?.conclusion || current?.status : undefined);
  const isLive = current && current.status !== "completed";
  const awaiting = waiting && current && waiting.attempt === current.runAttempt &&
    (waiting.action !== "cancel" || current.status !== "completed");

  useEffect(() => {
    alive.current = true;
    return () => { alive.current = false; };
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    let url = path + "?" + query + "&page=" + page;
    if (originJob) url += "&job=" + originJob;
    else if (attempt) url += "&attempt=" + attempt;
    void request<RunDetail>(url, { signal: controller.signal }).then((value) => {
      if (controller.signal.aborted) return;
      setDetail((previous) => {
        if (page === 1 || !previous || previous.attempt !== value.attempt) return value;
        const seen = new Set(previous.jobs.map((job) => job.id));
        return { ...value, jobs: [...previous.jobs, ...value.jobs.filter((job) => !seen.has(job.id))] };
      });
      setLoading(false);
      setReadError("");
    }).catch((cause) => {
      if (controller.signal.aborted) return;
      setReadError(githubAPIError(cause).message);
      setLoading(false);
    });
    return () => controller.abort();
  }, [attempt, originJob, page, path, query, request, revision]);

  useEffect(() => {
    if (busy || loading || page !== 1 || !isLatest || (!isLive && !awaiting)) return;
    const timeout = window.setTimeout(() => {
      if (!document.hidden) refreshVisible();
      else {
        // Wait for visibility before polling a hidden workbench.
        document.addEventListener("visibilitychange", refreshVisible, { once: true });
      }
    }, 6500);
    function refreshVisible() {
      if (document.hidden) return;
      setLoading(true);
      setRevision((value) => value + 1);
    }
    return () => {
      window.clearTimeout(timeout);
      document.removeEventListener("visibilitychange", refreshVisible);
    };
  }, [awaiting, busy, isLatest, isLive, loading, page, revision]);

  function selectAttempt(next?: number) {
    setConfirm(undefined);
    setOriginJob(undefined);
    setJobID(undefined);
    setAttempt(next);
    setDetail(null);
    setNotice("");
    setReadError("");
    setPage(1);
    setLoading(true);
    setRevision((value) => value + 1);
  }

  async function submit(action: Action) {
    if (!current || !isLatest || loading || pending.current) return;
    const activeAttempt = current.runAttempt;
    pending.current = true;
    setBusy(true);
    setNotice("");
    try {
      await request(path + "/operation?" + query, { method: "POST", body: JSON.stringify({ action, attempt: activeAttempt }) });
      if (alive.current) {
        setWaiting({ action, attempt: activeAttempt });
        selectAttempt();
        onOperation();
      }
    } catch (cause) {
      if (alive.current) {
        const error = githubAPIError(cause);
        if (error.code === "github_outcome_unknown" || !error.status || error.status >= 500) {
          setWaiting({ action, attempt: activeAttempt, uncertain: true });
          selectAttempt();
        } else if (error.code === "github_stale") {
          selectAttempt();
        }
        setNotice(githubOperationError(cause));
      }
    } finally {
      pending.current = false;
      if (alive.current) {
        setBusy(false);
        setConfirm(undefined);
      }
    }
  }

  const listedJobs = detail?.jobs || [];
  const selectedJob = detail?.selectedJob;
  const jobs = selectedJob && !listedJobs.some((job) => job.id === selectedJob.id)
    ? [selectedJob, ...listedJobs]
    : listedJobs;
  function logView(job: number, number: number) {
    const params = new URLSearchParams(query);
    params.set("attempt", String(number));
    if (conversationId) params.set("conversationId", conversationId);
    return <JobLog key={number + ":" + job} request={request} url={path + "/jobs/" + job + "/log?" + params}
      sendURL={apiRoot + "/send"} conversationId={conversationId} />;
  }
  const canRerun = !readError && isLatest && current?.status === "completed" && !awaiting;
  const canCancel = !readError && isLatest && Boolean(current && ["queued", "in_progress", "waiting", "pending", "requested"].includes(current.status)) &&
    (!awaiting || waiting?.action !== "cancel");
  const confirmCurrent = confirm?.attempt === current?.runAttempt;
  const linkedPulls = (current?.pullRequests || []).filter((pull) => pull.repoURL?.toLowerCase() === "https://api.github.com/repos/" + repo.toLowerCase());
  return <section className="github-ci-card github-ci-form" aria-label="CI 运行详情">
    <header className="github-ci-toolbar">
      <div><h2>{current?.displayTitle || current?.name || "运行详情"}</h2>
        {current && <small>#{current.runNumber} · {current.headBranch || "分离 HEAD"}{viewedStatus && " · " + (statuses[viewedStatus] || viewedStatus)}</small>}
      </div>
      <div className="github-ci-actions">
        <button className="secondary" type="button" onClick={onBack}>返回运行列表</button>
        <button className="secondary" type="button" disabled={busy} onClick={() => { setPage(1); setNotice(""); setReadError(""); setLoading(true); setRevision((value) => value + 1); }}>刷新运行</button>
        <ExternalLink href={"https://github.com/" + repo + "/actions/runs/" + target.runId}>在 GitHub 查看</ExternalLink>
      </div>
    </header>
    {notice && <p role="alert">{notice}</p>}
    {readError && <p role="alert">{readError} <button className="secondary" type="button" disabled={loading}
      onClick={() => { setReadError(""); setLoading(true); setRevision((value) => value + 1); }}>重试读取运行</button></p>}
    {awaiting && <p role="status">{waiting?.uncertain ? "正在核对 GitHub 上的操作结果…" : waiting?.action === "cancel" ? "GitHub 已接收取消请求，正在等待运行停止…" : "GitHub 已接收重跑请求，正在等待新一次运行…"}</p>}
    {loading && !detail && <p role="status">正在读取 Jobs…</p>}
    {current && detail && <>
      <div className="github-ci-actions">
        <CustomSelect aria-label="运行次数" value={String(detail.attempt)}
          options={Array.from({ length: current.runAttempt }, (_, index) => ({ value: String(current.runAttempt - index),
            label: "第 " + (current.runAttempt - index) + " 次" + (index === 0 ? " · 最新" : "") }))}
          onChange={(value) => selectAttempt(Number(value) === current.runAttempt ? undefined : Number(value))} disabled={busy} />
        {linkedPulls.map((pull) => <button className="secondary" type="button" key={pull.number} onClick={() => onPull(pull.number)}>查看 PR #{pull.number}</button>)}
        {canRerun && <>
          {["failure", "timed_out"].includes(current.conclusion || "") && <button className="secondary" type="button" disabled={busy} onClick={() => setConfirm({ action: "rerun-failed-jobs", attempt: current.runAttempt })}>{labels["rerun-failed-jobs"]}</button>}
          <button className="secondary" type="button" disabled={busy} onClick={() => setConfirm({ action: "rerun", attempt: current.runAttempt })}>{labels.rerun}</button>
        </>}
        {canCancel && <button className="secondary" type="button" disabled={busy} onClick={() => setConfirm({ action: "cancel", attempt: current.runAttempt })}>{labels.cancel}</button>}
      </div>
      {confirm && <section className="github-ci-card" aria-label={labels[confirm.action]}>
        <p>{labels[confirm.action]} · {current.name} #{current.runNumber} · 第 {confirm.attempt} 次 · {current.headBranch || "分离 HEAD"}</p>
        <div className="github-ci-actions">
          <button className="primary" type="button" disabled={busy || loading || !isLatest || !confirmCurrent || (confirm.action === "cancel" ? !canCancel : !canRerun)} onClick={() => void submit(confirm.action)}>确认{labels[confirm.action]}</button>
          <button className="secondary" type="button" disabled={busy} onClick={() => setConfirm(undefined)}>返回</button>
        </div>
      </section>}
      {jobs.length === 0 && !loading && <small>本次运行还没有可显示的 Job。</small>}
      <ul className="github-ci-statuses">
        {jobs.map((job) => <li key={job.id}>
          <div className="github-ci-check-row">
            <span>{statuses[job.conclusion || job.status] || job.status}</span><strong>{job.name}</strong>
            <button className="secondary" type="button" aria-expanded={jobID === job.id}
              onClick={() => setJobID((previous) => previous === job.id ? undefined : job.id)}>
              {job.status === "completed" ? (jobID === job.id ? "收起日志" : "查看日志") : (jobID === job.id ? "收起步骤" : "查看步骤")}
            </button>
          </div>
          {jobID === job.id && <>
            {!!job.steps?.length && <ol className="github-ci-steps">{job.steps.map((step, index) => <li key={index}>{step.name} · {statuses[step.conclusion || step.status] || step.status}</li>)}</ol>}
            {job.status === "completed" ? logView(job.id, detail.attempt) : <small role="status">Job 完成后可查看日志。</small>}
          </>}
        </li>)}
      </ul>
      {detail.hasMore && !readError && <button className="secondary" type="button" disabled={loading} onClick={() => { setLoading(true); setPage((value) => value + 1); }}>加载更多 Job</button>}
    </>}
  </section>;
}

type Workflow = { id: number; name: string; path: string; state: string };
export function GitHubWorkflowDispatch({ request, url, query, repo, defaultRef, onClose, onDispatched }: {
  request: GitHubRequest;
  url: string;
  query: string;
  repo: string;
  defaultRef?: string;
  onClose: () => void;
  onDispatched: () => void;
}) {
  const [workflows, setWorkflows] = useState<Workflow[]>([]);
  const [listError, setListError] = useState("");
  const [page, setPage] = useState(1);
  const [more, setMore] = useState(false);
  const [notice, setNotice] = useState("");
  const [selected, setSelected] = useState("");
  const [ref, setRef] = useState(defaultRef || "");
  const [inputs, setInputs] = useState("");
  const [readError, setReadError] = useState("");
  const [confirm, setConfirm] = useState(false);
  const [busy, setBusy] = useState(false);
  const [loading, setLoading] = useState(true);
  const [revision, setRevision] = useState(0);
  const pending = useRef(false);
  const active = useRef(true);
  useEffect(() => {
    active.current = true;
    return () => { active.current = false; };
  }, []);
  useEffect(() => {
    const controller = new AbortController();
    void request<{ items: Workflow[]; hasMore: boolean }>(url + "?" + query + "&page=" + page, { signal: controller.signal }).then((result) => {
      if (controller.signal.aborted) return;
      setWorkflows((previous) => page === 1 ? result.items : [...previous, ...result.items.filter((item) => !previous.some((workflow) => workflow.id === item.id))]);
      setListError("");
      setMore(result.hasMore);
      setLoading(false);
    }).catch((cause) => {
      if (controller.signal.aborted) return;
      setListError(githubAPIError(cause).message);
      setLoading(false);
    });
    return () => controller.abort();
  }, [page, query, request, revision, url]);

  const workflow = workflows.find((item) => String(item.id) === selected);
  function parseInputs() {
    const parsed: unknown = inputs.trim() ? JSON.parse(inputs) : {};
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed) || Object.values(parsed).some((value) => typeof value !== "string")) {
      throw new Error("请输入 JSON 对象，所有工作流输入值均使用字符串。");
    }
    return parsed;
  }

  async function submit() {
    if (!workflow || !ref.trim() || pending.current) return;
    setNotice("");
    let parsed: unknown;
    try {
      parsed = parseInputs();
    } catch {
      setNotice("请输入 JSON 对象，所有工作流输入值均使用字符串。");
      return;
    }
    if (!confirm) {
      setConfirm(true);
      return;
    }
    const endpoint = url + "/" + workflow.id + "/dispatch?" + query;
    const fields = Object.entries(parsed as Record<string, string>).sort(([a], [b]) => a.localeCompare(b));
    const payload = { ref: ref.trim(), inputs: Object.fromEntries(fields) };
    pending.current = true;
    setBusy(true);
    try {
      const receipt = await githubWriteReceipt(endpoint, payload);
      await request(endpoint, { method: "POST", body: JSON.stringify({ ...payload, requestId: receipt.id }) });
      if (active.current) {
        receipt.acknowledge();
        onDispatched();
      }
    } catch (cause) {
      const error = githubAPIError(cause);
      setNotice(error.code === "github_invalid_input"
        ? "GitHub 拒绝触发。请确认工作流配置了 workflow_dispatch，分支或标签存在，并填写所需输入。"
        : githubOperationError(cause));
    } finally {
      pending.current = false;
      setBusy(false);
    }
  }

  return <form className="github-ci-card github-ci-form" onSubmit={(event) => { event.preventDefault(); void submit(); }}>
    <h2>手动触发工作流</h2>
    <label>工作流
      <CustomSelect aria-label="工作流" value={selected} disabled={busy || confirm}
        options={[{ value: "", label: "选择工作流" }, ...workflows.filter((item) => item.state === "active").map((item) => ({ value: String(item.id), label: item.name, description: item.path }))]}
        onChange={setSelected} />
    </label>
    {more && !listError && <button className="secondary" type="button" disabled={loading || confirm} onClick={() => { setLoading(true); setPage((value) => value + 1); }}>加载更多工作流</button>}
    {loading && <p role="status">正在读取工作流…</p>}
    <label>分支或标签<input value={ref} onChange={(event) => setRef(event.target.value)} disabled={busy || confirm} required maxLength={250} /></label>
    <label>工作流输入（JSON，可选）<textarea rows={3} value={inputs} onChange={(event) => setInputs(event.target.value)} disabled={busy || confirm} maxLength={10000} /></label>
    {listError && <p role="alert">{listError} <button className="secondary" type="button" disabled={loading || confirm}
      onClick={() => { setListError(""); setLoading(true); setRevision((value) => value + 1); }}>重试工作流列表</button></p>}
    {notice && <p role="alert">{notice}</p>}
    {confirm && workflow && <p role="status">即将在 {repo}:{ref.trim()} 触发「{workflow.name}」。{/deploy|release|publish|部署|发布/i.test(workflow.name + workflow.path) ? "此工作流可能发布版本或部署服务。" : "工作流会按所选分支或标签上的配置执行。"}{inputs.trim() && <code className="github-ci-description">{inputs}</code>}</p>}
    <div className="github-ci-actions">
      <button className="primary" type="submit" disabled={!workflow || !ref.trim() || busy}>{busy ? "正在提交…" : confirm ? "确认触发" : "检查触发参数"}</button>
      <button className="secondary" type="button" disabled={busy} onClick={confirm ? () => setConfirm(false) : onClose}>{confirm ? "返回修改" : "取消"}</button>
    </div>
  </form>;
}
