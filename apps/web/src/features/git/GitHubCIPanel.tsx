import { useEffect, useRef, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { ExternalLink } from "../../components/ExternalLink";
import { ServiceLogo } from "../../components/ServiceLogo";
import type { APIError } from "../../lib/api";
import { isDesktop, openExternal } from "../../lib/runtime";
import CustomSelect from "../../components/CustomSelect";
import { GitHubActionsDetail, GitHubWorkflowDispatch } from "./GitHubActionsDetail";
import { GitHubCreatePullForm, GitHubPullDetailPanel } from "./GitHubPullWorkbench";
import type { GitHubRequest as Request, GitHubRemote as Remote, GitHubPull as Pull, GitHubRun as WorkflowRun, GitHubRunTarget, GitHubSourcePush } from "./github-workbench-model";

type Check = { id: string; name: string; status: string; conclusion?: string; app?: string; url?: string; required?: boolean; runId?: number; jobId?: number };
type Target = { conversationId: string; title: string; branch: string; head: string; dirty: boolean; blocked: string };
type Preview = {
  check: Check;
  logState: "available" | "external" | "unavailable" | "empty";
  log?: string;
  notice?: string;
  truncated?: boolean;
  workflow?: string;
  attempt?: number;
  steps?: string[];
  target?: Target;
  evidenceId?: string;
};
type Login = {
  status: "idle" | "preparing" | "waiting" | "cancelling" | "connected" | "failed";
  attemptId?: string;
  code?: string;
  url?: string;
  message?: string;
  canInstall?: boolean;
  phase?: "checking" | "downloading" | "verifying";
  downloaded?: number;
  total?: number;
};

function connectionActive(status: Login["status"]) {
  return status === "preparing" || status === "waiting" || status === "cancelling";
}

function needsGitHubConnection(code?: string) {
  return code === "github_cli_missing" || code === "github_auth_required";
}

let openedGitHubLogin = "";

function asError(cause: unknown): APIError {
  return (cause instanceof Error ? cause : new Error("请求失败，请重试。")) as APIError;
}

function checkFailed(check: Check) {
  return check.status === "completed" && ["failure", "timed_out", "error"].includes(check.conclusion || "");
}

function checkLabel(check: Check) {
  if (checkFailed(check)) return check.conclusion === "timed_out" ? "超时" : "失败";
  if (check.status === "waiting" || check.conclusion === "action_required") return "等待操作";
  if (check.status !== "completed") return check.status === "in_progress" ? "进行中" : "等待中";
  switch (check.conclusion) {
    case "success": return "通过";
    case "skipped": return "已跳过";
    case "neutral": return "中性";
    case "cancelled": return "已取消";
    case "stale": return "已失效";
    default: return check.conclusion || "已完成";
  }
}

function checkURL(value?: string) {
  if (!value) return undefined;
  try {
    const parsed = new URL(value);
    return parsed.protocol === "https:" && !parsed.username && !parsed.password ? parsed.href : undefined;
  } catch {
    return undefined;
  }
}

export function GitHubCIPanel({ view, pushRevision, projectID, conversationId, localBranch, request, onViewChange, onPush }: {
  view: "pr" | "ci";
  pushRevision: number;
  projectID: string;
  conversationId?: string;
  localBranch?: string;
  request: Request;
  onViewChange: (view: "pr" | "ci") => void;
  onPush: (push: GitHubSourcePush) => void;
}) {
  const apiRoot = `/api/projects/${encodeURIComponent(projectID)}/github`;
  const [remotes, setRemotes] = useState<Remote[] | null>(null);
  const [remoteName, setRemoteName] = useState("");
  const [run, setRun] = useState<GitHubRunTarget>();
  const [pullNumber, setPullNumber] = useState<number>();
  const [revision, setRevision] = useState(0);
  const [remoteError, setRemoteError] = useState<APIError | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    void request<{ remotes: Remote[] }>(`${apiRoot}/remotes`, { signal: controller.signal }).then((response) => {
      if (controller.signal.aborted) return;
      setRemotes(response.remotes);
      setRemoteName((previous) => response.remotes.find((remote) => remote.name === previous)?.name
        || response.remotes.find((remote) => remote.name === "upstream")?.name
        || response.remotes.find((remote) => remote.name === "origin")?.name
        || response.remotes[0]?.name || "");
    }).catch((cause: unknown) => {
      if (!controller.signal.aborted) setRemoteError(asError(cause));
    });
    return () => controller.abort();
  }, [apiRoot, request, revision]);

  function refresh() {
    setRemotes(null);
    setRun(undefined);
    setPullNumber(undefined);
    setRemoteError(null);
    setRevision((value) => value + 1);
  }

  const remote = remotes?.find((remote) => remote.name === remoteName);
  return <section id={`git-view-${view}`} className="github-ci" role="tabpanel" aria-labelledby={`git-tab-${view}`}>
    <div className="github-ci-toolbar github-ci-repository">
      {remotes && remotes.length > 1 ? <label><span>GitHub 仓库</span>
        <CustomSelect value={remoteName} onChange={(value) => { setRemoteName(value); setRun(undefined); setPullNumber(undefined); }} options={remotes.map((item) => ({ value: item.name, label: (item.name) + ("· ") + (item.repo) }))} />
      </label> : <strong>{remote?.repo || "GitHub"}</strong>}
      <button type="button" className="secondary" onClick={refresh} disabled={!remotes && !remoteError}>刷新仓库</button>
    </div>
    {remoteError ? <p className="github-ci-note" role="alert">{remoteError.message}</p>
      : !remotes ? <p className="github-ci-note" role="status">正在识别 GitHub 仓库…</p>
      : !remote ? <p className="github-ci-note">当前项目没有 GitHub 远端。添加 github.com 的远端后刷新。</p>
      : view === "ci" ? <GitHubActions key={`actions:${apiRoot}:${remote.name}:${remote.repo}`} request={request} apiRoot={apiRoot} remote={remote} localBranch={localBranch} conversationId={conversationId} target={run} onRun={setRun} onPull={(number) => { setPullNumber(number); onViewChange("pr"); }} />
      : <GitHubPulls key={`pulls:${apiRoot}:${remote.name}:${remote.repo}`} request={request} apiRoot={apiRoot} projectID={projectID} remote={remote} conversationId={conversationId} selection={pullNumber} onSelect={setPullNumber} onRun={(target) => { setRun(target); onViewChange("ci"); }} onPush={onPush} pushRevision={pushRevision} />}
  </section>;
}

function actionRunLabel(run: WorkflowRun) {
  if (run.status !== "completed") return run.status === "in_progress" ? "进行中" : run.status === "queued" ? "排队中" : "等待中";
  switch (run.conclusion) {
    case "success": return "成功";
    case "failure": return "失败";
    case "cancelled": return "已取消";
    case "skipped": return "已跳过";
    case "timed_out": return "超时";
    case "neutral": return "中性";
    default: return run.conclusion || "已完成";
  }
}

function actionRunTone(run: WorkflowRun) {
  if (run.status !== "completed") return "pending";
  if (run.conclusion === "success") return "success";
  if (["failure", "timed_out"].includes(run.conclusion || "")) return "failed";
  return "neutral";
}

function actionRunEventLabel(event: string) {
  switch (event) {
    case "push": return "推送";
    case "pull_request": return "PR";
    case "workflow_dispatch": return "手动运行";
    case "schedule": return "定时运行";
    default: return event || "其他触发";
  }
}

function formatActionRunTime(value?: string) {
  if (!value) return "时间未知";
  const timestamp = Date.parse(value);
  if (!Number.isFinite(timestamp)) return "时间未知";
  return new Intl.DateTimeFormat("zh-CN", { dateStyle: "short", timeStyle: "short" }).format(timestamp);
}

function GitHubActions({ request, apiRoot, remote, localBranch, conversationId, target, onRun, onPull }: {
  request: Request;
  apiRoot: string;
  remote: Remote;
  localBranch?: string;
  conversationId?: string;
  target?: GitHubRunTarget;
  onRun: (target?: GitHubRunTarget) => void;
  onPull: (number: number) => void;
}) {
  const [runs, setRuns] = useState<WorkflowRun[] | null>(null);
  const [hasMore, setHasMore] = useState(false);
  const [page, setPage] = useState(1);
  const [error, setError] = useState<APIError | null>(null);
  const [revision, setRevision] = useState(0);
  const [loading, setLoading] = useState(true);
  const [event, setEvent] = useState("");
  const [workflow, setWorkflow] = useState("");
  const [workflowPage, setWorkflowPage] = useState(0);
  const [workflowLoading, setWorkflowLoading] = useState(false);
  const [workflowRevision, setWorkflowRevision] = useState(0);
  const [workflowOptions, setWorkflowOptions] = useState<{ id: number; name: string }[]>([]);
  const [moreWorkflows, setMoreWorkflows] = useState(false);
  const [workflowNotice, setWorkflowNotice] = useState("");
  const [status, setStatus] = useState("");
  const [branchInput, setBranchInput] = useState("");
  const [branch, setBranch] = useState("");
  const [dispatch, setDispatch] = useState(false);
  const [feedback, setFeedback] = useState("");
  const repoQuery = new URLSearchParams({ remote: remote.name, repo: remote.repo }).toString();
  const filterQuery = new URLSearchParams();
  if (event) filterQuery.set("event", event);
  if (workflow) filterQuery.set("workflow", workflow);
  if (status) filterQuery.set("status", status);
  if (branch) filterQuery.set("branch", branch);
  const filters = filterQuery.toString();
  const runListOpen = !target && !dispatch;

  useEffect(() => {
    if (!workflowPage || !runListOpen) return;
    const controller = new AbortController();
    setWorkflowLoading(true);
    setWorkflowNotice("");
    const url = apiRoot + "/actions/workflows?" + repoQuery + "&page=" + workflowPage;
    void request<{ items: { id: number; name: string }[]; hasMore: boolean }>(url, { signal: controller.signal }).then((result) => {
      if (controller.signal.aborted) return;
      setWorkflowOptions((previous) => workflowPage === 1 ? result.items : [...previous, ...result.items.filter((item) => !previous.some((entry) => item.id === entry.id))]);
      setMoreWorkflows(result.hasMore);
    }).catch((cause) => {
      if (!controller.signal.aborted) setWorkflowNotice(asError(cause).message);
    }).finally(() => {
      if (!controller.signal.aborted) setWorkflowLoading(false);
    });
    return () => controller.abort();
  }, [apiRoot, repoQuery, request, runListOpen, workflowPage, workflowRevision]);

  useEffect(() => {
    if (!runListOpen) return;
    const controller = new AbortController();
    setLoading(true);
    setError((current) => needsGitHubConnection(current?.code) ? current : null);
    const url = apiRoot + "/actions/runs?" + repoQuery + "&page=" + page + (filters ? "&" + filters : "");
    void request<{ runs: WorkflowRun[]; hasMore: boolean }>(url, { signal: controller.signal }).then((response) => {
      if (controller.signal.aborted) return;
      setRuns((previous) => {
        if (page === 1) return response.runs;
        const existing = new Set((previous || []).map((run) => run.id));
        return [...(previous || []), ...response.runs.filter((run) => !existing.has(run.id))];
      });
      setHasMore(response.hasMore);
      setError(null);
      setLoading(false);
    }).catch((cause: unknown) => {
      if (!controller.signal.aborted) {
        setError(asError(cause));
        setLoading(false);
      }
    });
    return () => controller.abort();
  }, [apiRoot, filters, page, repoQuery, request, revision, runListOpen]);

  function refresh() {
    setRuns(null);
    setHasMore(false);
    setError((current) => needsGitHubConnection(current?.code) ? current : null);
    setLoading(true);
    setPage(1);
    setRevision((value) => value + 1);
  }

  if (target) {
    return <GitHubActionsDetail key={target.runId} request={request} apiRoot={apiRoot}
      query={repoQuery} repo={remote.repo} target={target} conversationId={conversationId} onBack={() => { onRun(); refresh(); }}
      onPull={onPull} onOperation={() => { onRun({ runId: target.runId }); refresh(); }} />;
  }
  if (dispatch) {
    return <GitHubWorkflowDispatch request={request} url={apiRoot + "/actions/workflows"} query={repoQuery} repo={remote.repo}
      defaultRef={localBranch} onClose={() => setDispatch(false)}
      onDispatched={() => { setDispatch(false); setFeedback("GitHub 已接收触发请求。运行出现后可在列表中查看。"); refresh(); }} />;
  }
  if (error?.code === "github_cli_missing" || error?.code === "github_auth_required" || error?.code === "github_permission" || error?.code === "github_not_found") {
    return <GitHubConnect request={request} problem={error} reload={refresh} checking={loading} repo={remote.repo} view="ci" />;
  }

  return <section className="github-ci-actions-panel" aria-labelledby="github-ci-actions-heading">
    <header className="github-ci-toolbar">
      <h2 id="github-ci-actions-heading">GitHub Actions</h2>
      <div className="github-ci-actions">
        <button type="button" className="secondary" onClick={refresh} disabled={loading && !runs}>刷新 Actions</button>
        <button type="button" className="secondary" onClick={() => { setFeedback(""); setDispatch(true); }}>手动触发</button>
      </div>
    </header>
    <form className="github-ci-filters" onSubmit={(event) => {
      event.preventDefault();
      setBranch(branchInput.trim()); refresh();
    }}>
      <CustomSelect aria-label="触发事件" value={event} onChange={(value) => { setEvent(value); refresh(); }}
        options={[{ value: "", label: "所有事件" }, { value: "push", label: "推送" }, { value: "pull_request", label: "PR" },
          { value: "workflow_dispatch", label: "手动运行" }, { value: "schedule", label: "定时运行" }]} />
      <CustomSelect aria-label="运行状态" value={status} onChange={(value) => { setStatus(value); refresh(); }}
        options={[{ value: "", label: "所有状态" }, { value: "in_progress", label: "运行中" }, { value: "success", label: "成功" },
          { value: "failure", label: "失败" }, { value: "queued", label: "排队中" }, { value: "cancelled", label: "已取消" }]} />
      {workflowPage ? <CustomSelect aria-label="按工作流筛选" value={workflow}
        options={[{ value: "", label: "所有工作流" }, ...workflowOptions.map((item) => ({ value: String(item.id), label: item.name }))]}
        onChange={(value) => { setWorkflow(value); refresh(); }} />
        : <button className="secondary" type="button" onClick={() => setWorkflowPage(1)}>按工作流筛选</button>}
      {moreWorkflows && !workflowNotice && <button className="secondary" type="button" disabled={workflowLoading} onClick={() => setWorkflowPage((value) => value + 1)}>更多工作流</button>}
      <input aria-label="按分支筛选" placeholder="分支名" maxLength={250} value={branchInput} onChange={(event) => setBranchInput(event.target.value)} />
      <button type="submit" className="secondary">筛选分支</button>
    </form>
    {workflowNotice && <p className="github-ci-note" role="alert">{workflowNotice} <button className="secondary"
      type="button" onClick={() => setWorkflowRevision((value) => value + 1)}>重试工作流列表</button></p>}
    {feedback && <p className="github-ci-note" role="status">{feedback}</p>}
    {runs?.length ? <ul className="github-ci-action-list">{runs.map((run) => <li key={run.id}>
      <div className="github-ci-action-main">
        <span className={"github-ci-action-status " + actionRunTone(run)}>{actionRunLabel(run)}</span>
        <strong title={run.displayTitle || run.name}>{run.name || run.displayTitle || "GitHub Actions"}</strong>
        <small>{actionRunEventLabel(run.event)} · {run.headBranch || "分离 HEAD"} · #{run.runNumber} · {formatActionRunTime(run.createdAt)}</small>
      </div>
      <button type="button" className="secondary" onClick={() => onRun({ runId: run.id })}>查看运行详情</button>
    </li>)}</ul> : null}
    {error ? <p className="github-ci-note" role="alert">{error.message} <button className="secondary" type="button" onClick={() => {
      setLoading(true);
      setError(null);
      setRevision((value) => value + 1);
    }}>重试 Actions</button></p>
      : runs === null ? <p className="github-ci-note" role="status">正在读取 Actions 运行记录…</p>
      : runs.length === 0 ? <p className="github-ci-note">没有符合条件的 Actions 运行记录。</p>
      : hasMore && <button className="secondary github-ci-load" type="button" disabled={loading} onClick={() => {
        setLoading(true);
        setPage((value) => value + 1);
      }}>{loading ? "加载中…" : "加载更多 Actions"}</button>}
  </section>;
}

function GitHubPulls({ request, apiRoot, projectID, remote, conversationId, selection, onSelect, onRun, onPush, pushRevision }: {
  request: Request;
  apiRoot: string;
  projectID: string;
  remote: Remote;
  conversationId?: string;
  selection?: number;
  onSelect: (number?: number) => void;
  onRun: (target: GitHubRunTarget) => void;
  onPush: (push: GitHubSourcePush) => void;
  pushRevision: number;
}) {
  const repoQuery = new URLSearchParams({ remote: remote.name, repo: remote.repo }).toString();
  const createQuery = new URLSearchParams(repoQuery);
  if (conversationId) createQuery.set("conversationId", conversationId);
  const [pulls, setPulls] = useState<Pull[]>([]);
  const [page, setPage] = useState(1);
  const [hasMore, setHasMore] = useState(false);
  const [version, setVersion] = useState(0);
  const [pullError, setPullError] = useState<APIError | null>(null);
  const [loading, setLoading] = useState(true);
  const [filter, setFilter] = useState("open");
  const [creating, setCreating] = useState(false);
  const [feedback, setFeedback] = useState("");

  useEffect(() => {
    const controller = new AbortController();
    void request<{ pulls: Pull[]; hasMore: boolean }>(apiRoot + "/pulls?" + repoQuery + "&page=" + page + "&state=" + filter, { signal: controller.signal }).then((response) => {
      if (controller.signal.aborted) return;
      setPulls((previous) => page === 1 ? response.pulls : [...previous, ...response.pulls.filter((pull) => !previous.some((seen) => seen.number === pull.number))]);
      setHasMore(response.hasMore);
      setPullError(null);
      setLoading(false);
    }).catch((cause: unknown) => {
      if (controller.signal.aborted) return;
      setPullError(asError(cause));
      setLoading(false);
    });
    return () => controller.abort();
  }, [apiRoot, page, filter, repoQuery, request, version]);

  function reload() {
    setPage(1);
    retryPage();
  }
  function retryPage() {
    setPullError((current) => needsGitHubConnection(current?.code) ? current : null);
    setLoading(true);
    setVersion((value) => value + 1);
  }

  if (pullError?.code === "github_cli_missing" || pullError?.code === "github_auth_required" || pullError?.code === "github_permission" || pullError?.code === "github_not_found") {
    return <GitHubConnect request={request} problem={pullError} reload={reload} checking={loading} repo={remote.repo} view="pr" />;
  }

  return <>
    <div className="github-ci-toolbar">
      <div className="github-ci-actions">
        <CustomSelect aria-label="PR 状态" value={filter} onChange={(value) => { setFilter(value); onSelect(); setPulls([]); reload(); }}
          options={[{ value: "open", label: "开放的 PR" }, { value: "closed", label: "已结束的 PR" }, { value: "all", label: "全部 PR" }]} disabled={creating} />
        <button className="secondary" type="button" onClick={reload} disabled={loading}>刷新 PR 列表</button>
      </div>
      {!creating && <button type="button" className="primary" onClick={() => { setCreating(true); setFeedback(""); }}>新建 PR</button>}
    </div>
    {feedback && <p className="github-ci-note" role="status">{feedback}</p>}
    {creating ? <GitHubCreatePullForm request={request} url={apiRoot + "/pulls?" + createQuery} repo={remote.repo}
      onCancel={() => setCreating(false)} onPush={onPush} pushRevision={pushRevision} onCreated={(pull, message) => {
        setCreating(false); setFeedback(message); setFilter("open"); onSelect(pull.number); reload();
      }} />
      : <div className="github-ci-grid">
        <section className="github-ci-pulls" aria-label="PR 列表">
          {pulls.length > 0 && <ul className="github-ci-list">
            {pulls.map((pull) => <li key={pull.number}>
              <button className="github-ci-pull" type="button" aria-pressed={selection === pull.number} onClick={() => { onSelect(pull.number); setFeedback(""); }}>
                <strong title={"#" + pull.number + " " + pull.title}>#{pull.number} {pull.title}</strong>
                <small><span>{pull.head.ref} → {pull.base.ref}</span>{pull.merged_at ? <b>已合并</b> : pull.state === "closed" ? <b>已关闭</b> : pull.draft ? <b>草稿</b> : null}</small>
              </button>
            </li>)}
          </ul>}
          {pullError ? <p className="github-ci-note" role="alert">{pullError.message} {pullError.code !== "github_remote_changed" && <button className="secondary" type="button" onClick={retryPage}>重试</button>}</p>
            : loading ? <p className="github-ci-note" role="status">正在读取 PR…</p>
            : pulls.length === 0 ? <p className="github-ci-note">{filter === "open" ? "这个仓库目前没有开放的 PR。" : "没有符合条件的 PR。"}</p>
            : hasMore ? <button className="secondary github-ci-load" type="button" onClick={() => { setLoading(true); setPage((value) => value + 1); }}>加载更多 PR</button> : null}
        </section>
        {selection ? <GitHubPullDetailPanel key={selection} request={request} path={apiRoot + "/pulls/" + selection}
          query={repoQuery} number={selection} repo={remote.repo} onChanged={reload}
          renderChecks={(pull, refresh) => <GitHubChecks key={pull.head.sha} request={request} apiRoot={apiRoot} projectID={projectID}
            repoQuery={repoQuery} pull={pull} conversationId={conversationId} reloadPulls={() => { reload(); refresh(); }} onRun={onRun} />} />
          : pulls.length > 0 && <p className="github-ci-placeholder">选择一个 PR 查看详情。</p>}
      </div>}
  </>;
}

function GitHubSetup({ title, children }: { title: string; children: ReactNode }) {
  return <section className="github-ci-setup" aria-label={title}>
    <div className="github-ci-emblem" aria-hidden="true">
      <span className="github-ci-terminal" />
      <span className="github-ci-logo"><ServiceLogo service="github" size={25} fallback={null} /></span>
    </div>
    <h2>{title}</h2>
    {children}
  </section>;
}

function GitHubCLISetup({ repo, view, checking, reload }: {
  repo: string; view: "pr" | "ci"; checking: boolean; reload: () => void;
}) {
  const [retried, setRetried] = useState(false);
  const pulls = view === "pr";
  const webURL = `https://github.com/${repo}/${pulls ? "pulls" : "actions"}`;
  return <GitHubSetup title={pulls ? "在工作台管理 PR" : "在工作台查看 GitHub Actions"}>
    <p>未检测到 GitHub CLI。请在运行 Milevia 的电脑上安装，完成后点击「重新检查」，按提示登录 GitHub。</p>
    <div className="github-ci-actions">
      <ExternalLink className="github-ci-install" href="https://cli.github.com/" rel="noopener noreferrer">
        安装 GitHub CLI <ArrowUpRight />
      </ExternalLink>
      <button type="button" className="secondary" aria-disabled={checking || undefined} onClick={() => {
        if (checking) return;
        setRetried(true);
        reload();
      }}>
        <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
          <path d="M13 5.8A5.5 5.5 0 1 0 13.4 10M13 2.5v3.3H9.7" />
        </svg>
        {checking ? "检查中…" : "重新检查"}
      </button>
    </div>
    <div role="status" className="github-ci-setup-status">
      {checking ? "正在检查 GitHub CLI…" : retried && <>仍未检测到 GitHub CLI。请在新终端运行 <code>gh --version</code> 确认安装。</>}
    </div>
    <footer>
      <ExternalLink href={webURL} rel="noopener noreferrer">
        {pulls ? "在 GitHub 网页查看 PR" : "在 GitHub 网页查看 Actions"} <ArrowUpRight />
      </ExternalLink>
    </footer>
  </GitHubSetup>;
}

function ArrowUpRight() {
  return <svg viewBox="0 0 16 16" width="15" height="15" stroke="currentColor" fill="none" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    <path d="M4 12 12 4M4.5 4H12v7.5" />
  </svg>;
}

function GitHubConnect({ request, problem, reload, checking, repo, view }: {
  request: Request;
  problem: APIError;
  reload: () => void;
  checking: boolean;
  repo: string;
  view: "pr" | "ci";
}) {
  const [login, setLogin] = useState<Login>({ status: "idle" });
  const [discovered, setDiscovered] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [copied, setCopied] = useState(false);
  const refreshed = useRef("");
  const startedHere = useRef(false);
  const missing = problem.code === "github_cli_missing";
  const needsConnection = needsGitHubConnection(problem.code);
  const active = connectionActive(login.status);
  const browserUrl = `https://github.com/${repo}/${view === "pr" ? "pulls" : "actions"}`;

  useEffect(() => {
    const controller = new AbortController();
    void request<Login>("/api/github/login", { signal: controller.signal }).then((result) => {
      if (controller.signal.aborted || startedHere.current) return;
      const resume = connectionActive(result.status) || (missing && result.status === "failed") ||
        (needsConnection && result.status === "connected");
      setLogin(resume ? result : { status: "idle", attemptId: result.attemptId, canInstall: result.canInstall });
    }).catch(() => {}).finally(() => {
      if (!controller.signal.aborted) setDiscovered(true);
    });
    return () => controller.abort();
  }, [missing, needsConnection, request]);

  useEffect(() => {
    if (busy || !login.attemptId || !active) return;
    const controller = new AbortController();
    const url = `/api/github/login?attemptId=${encodeURIComponent(login.attemptId)}`;
    let timer: ReturnType<typeof setTimeout>;
    async function poll() {
      try {
        const result = await request<Login>(url, { signal: controller.signal });
        if (controller.signal.aborted) return;
        if (result.attemptId && result.code && result.url && openedGitHubLogin !== result.attemptId && isDesktop()) {
          openedGitHubLogin = result.attemptId;
          void navigator.clipboard?.writeText(result.code).then(() => setCopied(true)).catch(() => {});
          void openExternal(result.url);
        }
        setError("");
        setLogin(result);
        if (connectionActive(result.status)) timer = setTimeout(() => void poll(), 750);
      } catch (cause) {
        if (!controller.signal.aborted) {
          setError(`${asError(cause).message} 正在重新检查连接状态。`);
          timer = setTimeout(() => void poll(), 2500);
        }
      }
    }
    void poll();
    return () => { controller.abort(); clearTimeout(timer); };
  }, [active, busy, login.attemptId, request]);

  useEffect(() => {
    if (login.status === "connected" && login.attemptId && refreshed.current !== login.attemptId) {
      refreshed.current = login.attemptId;
      reload();
    }
  }, [login.attemptId, login.status, reload]);

  async function start() {
    if (busy || active || checking) return;
    startedHere.current = true;
    setBusy(true);
    setError("");
    setCopied(false);
    try {
      setLogin(await request<Login>(missing ? "/api/github/login?install=1" : "/api/github/login", { method: "POST" }));
    } catch (cause) {
      const failure = asError(cause);
      if (!failure.status || failure.status >= 500) {
        // The server may have accepted the request before the response was lost.
        const snapshot = await request<Login>("/api/github/login").catch(() => undefined);
        const newAttempt = snapshot?.attemptId && snapshot.attemptId !== login.attemptId;
        if (snapshot && (connectionActive(snapshot.status) ||
            (newAttempt && (snapshot.status === "connected" || snapshot.status === "failed")))) {
          setLogin(snapshot);
          return;
        }
      }
      setError(failure.message);
    } finally {
      setBusy(false);
    }
  }

  async function cancel() {
    if (!login.attemptId) return;
    setBusy(true);
    try {
      setLogin(await request<Login>(`/api/github/login?attemptId=${encodeURIComponent(login.attemptId)}`, { method: "DELETE" }));
      setError("");
    } catch (cause) {
      setError(asError(cause).message);
    } finally {
      setBusy(false);
    }
  }

  async function copyCode() {
    if (!login.code) return;
    try {
      await navigator.clipboard.writeText(login.code);
      setCopied(true);
    } catch {
      setError("可选中页面上的授权码手动复制。");
    }
  }

  const refreshing = login.status === "connected" && checking;
  if (missing && discovered && !login.canInstall && !active && !refreshing) {
    return <GitHubCLISetup repo={repo} view={view} checking={checking} reload={reload} />;
  }

  const downloading = login.phase === "downloading" && Boolean(login.total);
  return <GitHubSetup title={login.status === "waiting" ? "授权 GitHub" : "连接 GitHub"}>
    {login.status === "preparing" ? <>
      <p role="status">{downloading ? "正在下载 GitHub CLI…" : login.phase === "verifying" ? "正在校验并安装 GitHub CLI…" : "正在检查 GitHub 连接…"}</p>
      {downloading && <progress className="github-ci-install-progress" aria-label="GitHub CLI 下载进度" value={login.downloaded ?? 0} max={login.total} />}
      <button type="button" className="github-ci-cancel" disabled={busy} onClick={() => void cancel()}>取消连接</button>
    </> : login.status === "waiting" ? <>
      {login.code && login.url ? <>
        <p>在浏览器中输入授权码，完成后这里会自动刷新。</p>
        <code className="github-ci-code">{login.code}</code>
        <div className="github-ci-actions">
          <ExternalLink className="github-ci-install" href={login.url} rel="noopener noreferrer">打开 GitHub 授权 <ArrowUpRight /></ExternalLink>
          <button className="secondary" type="button" onClick={() => void copyCode()}>{copied ? "授权码已复制" : "复制授权码"}</button>
        </div>
      </> : <p role="status">正在发起 GitHub 授权…</p>}
      <button type="button" className="github-ci-cancel" disabled={busy} onClick={() => void cancel()}>取消连接</button>
    </> : login.status === "cancelling" ? <p role="status">正在取消连接…</p> : refreshing ? <p role="status">正在刷新 GitHub 数据…</p> : missing && !discovered ? <p role="status">正在检查 GitHub 连接…</p> : <>
      <p>{missing ? "Milevia 会按需下载 GitHub CLI，约 15 MB。" : problem.message}</p>
      <div className="github-ci-actions">
        <button type="button" className="primary" disabled={busy || checking} onClick={() => void start()}>{busy ? "正在连接…" : "连接 GitHub"}</button>
        {!missing && problem.code !== "github_auth_required" && <button type="button" className="secondary" onClick={reload}>重新检查权限</button>}
      </div>
    </>}
    {(error || login.message) && <p role="alert">{error || login.message}</p>}
    {missing && !active && !refreshing && <footer>
      {(error || login.status === "failed") && <>
        <ExternalLink href="https://cli.github.com/" rel="noopener noreferrer">手动安装 <ArrowUpRight /></ExternalLink>
        <button type="button" className="github-ci-cancel" disabled={checking} onClick={reload}>{checking ? "检查中…" : "重新检查"}</button>
      </>}
      <ExternalLink href={browserUrl} rel="noopener noreferrer">{view === "pr" ? "在 GitHub 网页查看 PR" : "在 GitHub 网页查看 Actions"} <ArrowUpRight /></ExternalLink>
    </footer>}
  </GitHubSetup>;
}

function GitHubChecks({ request, apiRoot, projectID, repoQuery, pull, conversationId, reloadPulls, onRun }: {
  request: Request;
  apiRoot: string;
  projectID: string;
  repoQuery: string;
  pull: Pull;
  conversationId?: string;
  reloadPulls: () => void;
  onRun: (target: GitHubRunTarget) => void;
}) {
  const path = `${apiRoot}/pulls/${pull.number}`;
  const query = `${repoQuery}&head=${encodeURIComponent(pull.head.sha)}`;
  const [checks, setChecks] = useState<Check[] | null>(null);
  const [checksError, setChecksError] = useState<APIError | null>(null);
  const [failure, setFailure] = useState<{ checkId: string; expanded: boolean } | null>(null);
  const [revision, setRevision] = useState(0);
  const heading = useRef<HTMLElement>(null);

  useEffect(() => {
    heading.current?.scrollIntoView({ block: "nearest" });
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    void request<{ checks: Check[] }>(`${path}/checks?${query}`, { signal: controller.signal }).then((response) => {
      if (!controller.signal.aborted) setChecks(response.checks);
    }).catch((cause: unknown) => {
      if (!controller.signal.aborted) setChecksError(asError(cause));
    });
    return () => controller.abort();
  }, [path, query, request, revision]);

  function refreshChecks() {
    setChecksError(null);
    setChecks(null);
    setFailure(null);
    setRevision((value) => value + 1);
  }

  const ordered = checks?.slice().sort((a, b) => Number(checkFailed(b)) - Number(checkFailed(a)));
  return <div className="github-ci-checks">
    <header className="github-ci-toolbar" ref={heading}>
      <h2>提交检查</h2>
      <div className="github-ci-actions">
        <button type="button" className="secondary" onClick={refreshChecks} disabled={!checks && !checksError}>刷新 checks</button>
      </div>
    </header>
    {checksError ? <div className="github-ci-note" role="alert">{checksError.message} {(checksError.code === "github_stale" || checksError.code === "github_auth_required") && <button className="secondary" type="button" onClick={reloadPulls}>刷新 PR 列表</button>}</div>
      : !ordered ? <p className="github-ci-note" role="status">正在读取 checks…</p>
      : ordered.length === 0 ? <p className="github-ci-note">这个提交还没有上报 checks。</p>
      : <ul className="github-ci-statuses">{ordered.map((check) => {
        const selected = failure?.checkId === check.id;
        const expanded = selected && failure.expanded;
        return <li key={check.id}>
          <div className="github-ci-check-row">
            <span className={checkFailed(check) ? "github-ci-failed" : undefined}>{checkLabel(check)}</span>
            <span title={check.name}>{check.name}{check.required && <small>必需检查</small>}{check.app && <small>{check.app}</small>}</span>
            <div className="github-ci-actions">{check.runId ? <button className="secondary" type="button" onClick={() => onRun({ runId: check.runId!, jobId: check.jobId })}>在 CI 查看</button> : null}
            {checkFailed(check) ? <button type="button" className="secondary" aria-expanded={expanded} aria-controls={selected ? "github-ci-failure" : undefined} onClick={() => setFailure({ checkId: check.id, expanded: !expanded })}>{expanded ? "收起" : "查看失败"}</button>
              : checkURL(check.url) ? <ExternalLink href={checkURL(check.url)} rel="noopener noreferrer">详情</ExternalLink> : null}</div>
          </div>
          {selected && <GitHubFailure key={conversationId || ""} expanded={expanded} request={request} url={`${path}/preview?${query}`} sendURL={`${apiRoot}/send`} projectID={projectID} conversationId={conversationId} check={check} reloadPulls={reloadPulls} />}
        </li>;
      })}</ul>}
  </div>;
}

function GitHubFailure({ expanded, request, url, sendURL, projectID, conversationId, check, reloadPulls }: {
  expanded: boolean;
  request: Request;
  url: string;
  sendURL: string;
  projectID: string;
  conversationId?: string;
  check: Check;
  reloadPulls: () => void;
}) {
  const [preview, setPreview] = useState<Preview | null>(null);
  const [previewError, setPreviewError] = useState<APIError | null>(null);
  const [actionError, setActionError] = useState<APIError | null>(null);
  const [version, setVersion] = useState(0);
  const [sending, setSending] = useState(false);
  const [sent, setSent] = useState(false);
  const [copied, setCopied] = useState(false);
  const sendingRef = useRef(false);
  const previewHeading = useRef<HTMLElement>(null);

  useEffect(() => {
    if (expanded) previewHeading.current?.scrollIntoView({ block: "nearest" });
  }, [expanded]);

  useEffect(() => {
    const controller = new AbortController();
    void request<Preview>(url, { method: "POST", body: JSON.stringify({ checkId: check.id, conversationId }), signal: controller.signal }).then((response) => {
      if (!controller.signal.aborted) setPreview(response);
    }).catch((cause: unknown) => {
      if (!controller.signal.aborted) setPreviewError(asError(cause));
    });
    return () => controller.abort();
  }, [check.id, conversationId, request, url, version]);

  async function send() {
    if (sendingRef.current || !preview?.evidenceId || !conversationId) return;
    sendingRef.current = true;
    setSending(true);
    setActionError(null);
    try {
      await request<{ messageId: string; runId: string }>(sendURL, {
        method: "POST", body: JSON.stringify({ evidenceId: preview.evidenceId, conversationId }),
      });
      setSent(true);
    } catch (cause) {
      setActionError(asError(cause));
    } finally {
      sendingRef.current = false;
      setSending(false);
    }
  }

  async function copy() {
    try {
      await navigator.clipboard.writeText([check.name, checkURL(check.url), preview?.log].filter(Boolean).join("\n\n"));
      setCopied(true);
    } catch {
      setActionError(asError(new Error("无法访问剪贴板，可选中日志手动复制。")));
    }
  }

  function refreshPreview() {
    setPreviewError(null);
    setActionError(null);
    setCopied(false);
    setPreview(null);
    setVersion((value) => value + 1);
  }

  return <section id="github-ci-failure" className="github-ci-preview" aria-label="失败日志" hidden={!expanded}>
    <header className="github-ci-toolbar" ref={previewHeading}>
      <strong>失败日志</strong>
      {checkURL(check.url) && <ExternalLink href={checkURL(check.url)} rel="noopener noreferrer">原始 check</ExternalLink>}
    </header>
    {previewError ? <p className="github-ci-note" role="alert">{previewError.message} {previewError.code === "github_stale" || previewError.code === "github_auth_required"
      ? <button type="button" className="secondary" onClick={reloadPulls}>刷新 PR 列表</button>
      : <button type="button" className="secondary" onClick={refreshPreview}>重试</button>}</p>
      : !preview ? <p className="github-ci-note" role="status">正在读取失败日志…</p>
      : <>
        {(preview.workflow || preview.attempt) && <p>{[preview.workflow, preview.attempt && `第 ${preview.attempt} 次运行`].filter(Boolean).join(" · ")}</p>}
        {!!preview.steps?.length && <ul className="github-ci-steps">{preview.steps.map((step, index) => <li key={`${index}:${step}`}>{step}</li>)}</ul>}
        {preview.notice && <p className="github-ci-note">{preview.notice}</p>}
        {preview.log && <><pre tabIndex={0} aria-label="失败日志摘录">{preview.log}</pre>{preview.truncated && <small>已截取部分日志。完整输出见原始 check。</small>}</>}
        {preview.target?.title && <p className="github-ci-target">目标会话 <strong>{preview.target.title}</strong>{preview.target.head && <> · {preview.target.branch || "分离 HEAD"} · <code>{preview.target.head.slice(0, 10)}</code></>}{preview.target.dirty && " · 含未提交改动"}</p>}
        {preview.target?.blocked && <p className="github-ci-note">{preview.target.blocked}</p>}
        <div className="github-ci-actions">
          {sent ? <span role="status">已发送。 <Link to={`/projects/${encodeURIComponent(projectID)}/conversations/${encodeURIComponent(conversationId || "")}`}>打开会话</Link></span>
            : preview.evidenceId ? <button className="primary" type="button" disabled={sending} onClick={() => void send()}>{sending ? "正在发送…" : "发给此会话"}</button> : null}
          {preview.log && <button className="secondary" type="button" onClick={() => void copy()}>{copied ? "日志已复制" : "复制日志"}</button>}
          {!preview.evidenceId && (preview.logState === "unavailable" || (preview.target?.blocked && conversationId)) && <button className="secondary" type="button" onClick={refreshPreview}>重新打开预览</button>}
        </div>
        {actionError && <p className="github-ci-note" role="alert">{actionError.message} {actionError.code === "github_stale" || actionError.code === "github_auth_required"
          ? <button type="button" className="secondary" onClick={reloadPulls}>刷新 PR 列表</button>
          : (actionError.code === "github_workspace_changed" || actionError.code === "github_preview_expired") && <button type="button" className="secondary" onClick={refreshPreview}>重新打开预览</button>}</p>}
      </>}
  </section>;
}
