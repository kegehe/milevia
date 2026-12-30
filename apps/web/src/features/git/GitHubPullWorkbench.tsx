import { useEffect, useRef, useState, type ReactNode } from "react";
import CustomSelect from "../../components/CustomSelect";
import { ExternalLink } from "../../components/ExternalLink";
import { githubAPIError, githubOperationError, githubWriteReceipt, type GitHubPull, type GitHubRemote, type GitHubRequest, type GitHubSourcePush } from "./github-workbench-model";

type CreationContext = {
  branch: string;
  head: string;
  workspaceId: string;
  upstream: string;
  dirty: boolean;
  pushRemotes: GitHubRemote[];
  defaultBranch: string;
};

export function GitHubCreatePullForm({ request, url, repo, onCancel, onCreated, onPush, pushRevision }: {
  request: GitHubRequest;
  url: string;
  repo: string;
  onCancel: () => void;
  onCreated: (pull: GitHubPull, message: string) => void;
  onPush: (push: GitHubSourcePush) => void;
  pushRevision: number;
}) {
  const [context, setContext] = useState<CreationContext | null>(null);
  const [revision, setRevision] = useState(0);
  const [sourceName, setSourceName] = useState("");
  const [base, setBase] = useState("");
  const [title, setTitle] = useState("");
  const [body, setBody] = useState("");
  const [draft, setDraft] = useState(false);
  const [notice, setNotice] = useState("");
  const [pushNeeded, setPushNeeded] = useState(false);
  const [busy, setBusy] = useState(false);
  const pending = useRef(false);
  const active = useRef(true);

  useEffect(() => {
    active.current = true;
    return () => { active.current = false; };
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    setContext(null);
    setNotice("");
    setPushNeeded(false);
    void request<CreationContext>(url.replace("/pulls?", "/pull-creation?"), { signal: controller.signal }).then((value) => {
      if (controller.signal.aborted) return;
      setContext(value);
      setBase((previous) => previous || value.defaultBranch);
      setSourceName((previous) => {
        const preferred = value.pushRemotes.find((remote) => value.upstream?.startsWith(remote.name + "/"));
        return value.pushRemotes.find((remote) => remote.name === previous)?.name
          || preferred?.name || value.pushRemotes.find((remote) => remote.name === "origin")?.name || value.pushRemotes[0]?.name || "";
      });
    }).catch((cause) => {
      if (!controller.signal.aborted) setNotice(githubAPIError(cause).message);
    });
    return () => controller.abort();
  }, [request, revision, url, pushRevision]);

  const source = context?.pushRemotes.find((remote) => remote.name === sourceName);
  const sameBranch = source?.repo === repo && context?.branch === base.trim();
  async function submit() {
    if (!context || !source || pending.current || sameBranch) return;
    pending.current = true;
    setBusy(true);
    setNotice("");
    setPushNeeded(false);
    try {
      const result = await request<{ pull: GitHubPull; existing?: boolean; headChanged?: boolean }>(url, {
        method: "POST",
        body: JSON.stringify({ workspaceId: context.workspaceId, source, headSha: context.head, branch: context.branch, base: base.trim(), title, body, draft }),
      });
      if (active.current) onCreated(result.pull, result.existing ? "已打开此分支对应的 PR。" : result.headChanged
        ? "PR 已创建。源分支在创建时更新过，请核对 PR 中的提交。" : "PR 已创建。");
    } catch (cause) {
      if (active.current) {
        setPushNeeded(githubAPIError(cause).code === "github_push_needed");
        setNotice(githubOperationError(cause));
      }
    } finally {
      pending.current = false;
      if (active.current) setBusy(false);
    }
  }

  return <form className="github-ci-card github-ci-form" onSubmit={(event) => { event.preventDefault(); void submit(); }}>
    <h2>创建 PR</h2>
    {context ? <>
      <label>源仓库
        <CustomSelect aria-label="源仓库" value={sourceName} disabled={busy}
          options={context.pushRemotes.map((remote) => ({ value: remote.name, label: remote.name + " · " + remote.repo }))}
          onChange={(value) => { setSourceName(value); setPushNeeded(false); setNotice(""); }}
          placeholder="没有可推送的 GitHub 远端" />
      </label>
      <p>源分支 <strong>{context.branch}</strong> · <code>{context.head.slice(0, 10)}</code></p>
      {context.dirty && <small>PR 包含已推送的提交。工作区里的未提交改动仍留在本地。</small>}
      <label>目标分支 · {repo}<input value={base} onChange={(event) => setBase(event.target.value)} required maxLength={250} disabled={busy} /></label>
      <label>标题<input value={title} onChange={(event) => setTitle(event.target.value)} required maxLength={256} disabled={busy} /></label>
      <label>说明<textarea aria-label="PR 说明" value={body} onChange={(event) => setBody(event.target.value)} rows={4} maxLength={16000} disabled={busy} /></label>
      <label className="github-ci-inline"><input type="checkbox" checked={draft} onChange={(event) => setDraft(event.target.checked)} disabled={busy} />创建为草稿</label>
      {sameBranch && <p role="status">请选择不同的目标分支。</p>}
    </> : !notice && <p role="status">正在读取当前分支和目标仓库…</p>}
    {notice && <p role="alert">{notice}</p>}
    <div className="github-ci-actions">
      <button className="primary" type="submit" disabled={busy || !source || sameBranch || !base.trim() || !title.trim()}>{busy ? "正在创建…" : "创建 PR"}</button>
      {pushNeeded && source && context && <button className="secondary" type="button" disabled={busy} onClick={() => onPush({ remote: source.name, branch: context.branch, setUpstream: !context.upstream, head: context.head, repo: source.repo })}>推送源分支</button>}
      <button className="secondary" type="button" disabled={busy} onClick={() => setRevision((value) => value + 1)}>更新分支信息</button>
      <button className="secondary" type="button" disabled={busy} onClick={onCancel}>返回列表</button>
    </div>
  </form>;
}

type Review = { id?: string; author?: { login: string } | null; state: string; bodyText: string; submittedAt?: string };
type Detail = {
  title: string; body: string; state: string; isDraft: boolean;
  headRefName: string; headRefOid: string; baseRefName: string; baseRefOid: string;
  mergeMethods: string[] | null; mergeBlocked: string; mergeStateStatus: string; mergeCommit?: { oid: string } | null;
  reviewDecision?: string; author?: { Login?: string; login?: string } | null; viewer?: string;
  viewerCanUpdate: boolean; viewerDidAuthor: boolean; reviews?: { nodes: Review[] };
  headRepository?: { nameWithOwner: string } | null;
  canEnqueue?: boolean; isInMergeQueue?: boolean; mergeQueueEntry?: { state: string; position: number };
};
type FileItem = { filename: string; status: string; additions: number; deletions: number; patch: string; patchTruncated?: boolean };
type CommitItem = { sha: string; message: string; author: string };
type InlineComment = { id: number; path: string; line?: number; original_line?: number; side: "LEFT" | "RIGHT"; body: string; user: string };
type DiffLocation = { side: "LEFT" | "RIGHT"; line: number };

function pullDiffLocations(patch: string) {
  const result: DiffLocation[] = [];
  let oldLine = 0, newLine = 0;
  for (const text of patch.split("\n")) {
    const hunk = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(text);
    if (hunk) {
      oldLine = Number(hunk[1]);
      newLine = Number(hunk[2]);
    } else if (text.startsWith("+") && newLine > 0) {
      result.push({ side: "RIGHT", line: newLine++ });
    } else if (text.startsWith("-") && oldLine > 0) {
      result.push({ side: "LEFT", line: oldLine++ });
    } else if (text.startsWith(" ")) {
      oldLine++;
      newLine++;
    }
  }
  return result;
}

function PullFileDiff({ item, canComment, onComment }: {
  item: FileItem;
  canComment: boolean;
  onComment?: (path: string, location: DiffLocation, body: string) => Promise<void>;
}) {
  const [commenting, setCommenting] = useState(false);
  const locations = canComment && commenting ? pullDiffLocations(item.patch) : [];
  const [selected, setSelected] = useState("");
  const [body, setBody] = useState("");
  const [notice, setNotice] = useState("");
  const [busy, setBusy] = useState(false);
  const pending = useRef(false);
  async function submit() {
    const location = locations.find((item) => item.side + ":" + item.line === selected);
    if (!onComment || !location || !body.trim() || pending.current) return;
    pending.current = true;
    setBusy(true);
    setNotice("");
    try {
      await onComment(item.filename, location, body);
      setBody("");
      setCommenting(false);
    } catch (cause) {
      setNotice(githubOperationError(cause));
    } finally {
      pending.current = false;
      setBusy(false);
    }
  }
  return <details>
    <summary>{item.filename} <small>{item.status} · +{item.additions} −{item.deletions}</small></summary>
    {item.patch ? <pre>{item.patch}</pre> : <p>GitHub 未提供内联差异。请在 GitHub 查看文件。</p>}
    {item.patchTruncated && <small>此处只显示部分差异。请在 GitHub 查看完整文件差异。</small>}
    {canComment && item.patch && (commenting ? <form className="github-ci-card github-ci-form" onSubmit={(event) => { event.preventDefault(); void submit(); }}>
      <CustomSelect aria-label="评论行" value={selected} disabled={busy} options={[
        { value: "", label: "选择改动行" }, ...locations.map((location) => ({
          value: location.side + ":" + location.line, label: (location.side === "RIGHT" ? "新增" : "删除") + " · 第 " + location.line + " 行",
        })),
      ]} onChange={setSelected} />
      {!locations.length && <small>此差异没有可评论的增删行。</small>}
      <label>行评论<textarea value={body} maxLength={16000} rows={3} disabled={busy} onChange={(event) => setBody(event.target.value)} /></label>
      {notice && <p role="alert">{notice}</p>}
      <div className="github-ci-actions">
        <button className="primary" type="submit" disabled={busy || !selected || !body.trim() || !locations.length}>提交行评论</button>
        <button className="secondary" type="button" disabled={busy} onClick={() => setCommenting(false)}>取消</button>
      </div>
    </form> : <button className="secondary" type="button" onClick={() => setCommenting(true)}>评论改动行</button>)}
  </details>;
}
const mergeTitles: Record<string, string> = { merge: "创建合并提交", squash: "压缩合并", rebase: "变基合并" };
const reviewLabels: Record<string, string> = { APPROVED: "已批准", CHANGES_REQUESTED: "要求修改", REVIEW_REQUIRED: "需要审查", COMMENTED: "评论", DISMISSED: "已撤回" };

function GitHubPullHistory({ request, url, kind, onComment }: {
  request: GitHubRequest;
  url: string;
  kind: "files" | "commits" | "comments";
  onComment?: (path: string, location: DiffLocation, body: string) => Promise<void>;
}) {
  const [items, setItems] = useState<(FileItem | CommitItem | InlineComment)[]>([]);
  const [page, setPage] = useState(1);
  const [more, setMore] = useState(false);
  const [loading, setLoading] = useState(true);
  const [notice, setNotice] = useState("");
  const [revision, setRevision] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    void request<{ items: (FileItem | CommitItem | InlineComment)[]; hasMore: boolean }>(url + "&page=" + page, { signal: controller.signal }).then((result) => {
      if (controller.signal.aborted) return;
      setItems((previous) => page === 1 ? result.items : [...previous, ...result.items]);
      setMore(result.hasMore);
      setLoading(false);
    }).catch((cause) => {
      if (controller.signal.aborted) return;
      setNotice(githubAPIError(cause).message);
      setLoading(false);
    });
    return () => controller.abort();
  }, [page, request, revision, url]);

  return <div className="github-ci-card">
    {loading && <p role="status">正在读取{kind === "files" ? "文件差异" : kind === "commits" ? "提交" : "行评论"}…</p>}
    {items.map((item) => "patch" in item
      ? <PullFileDiff key={item.filename} item={item} canComment={Boolean(onComment)} onComment={onComment} />
      : "path" in item ? <div key={item.id}>
        <small>{item.user} · {item.path}{item.line ? " · 第 " + item.line + " 行" : " · 原差异第 " + item.original_line + " 行"}</small>
        <p className="github-ci-description">{item.body}</p>
      </div> : <p key={item.sha}><code>{item.sha.slice(0, 10)}</code> {item.message} <small>{item.author}</small></p>)}
    {!loading && !notice && items.length === 0 && <p>暂无记录。</p>}
    {notice && <p role="alert">{notice} <button className="secondary" type="button" onClick={() => { setNotice(""); setLoading(true); setRevision((value) => value + 1); }}>重试</button></p>}
    {!notice && more && <button className="secondary" type="button" disabled={loading} onClick={() => { setLoading(true); setPage((value) => value + 1); }}>加载更多</button>}
  </div>;
}

export function GitHubPullDetailPanel({ request, path, query, number, repo, onChanged, renderChecks }: {
  request: GitHubRequest;
  path: string;
  query: string;
  number: number;
  repo: string;
  onChanged: () => void;
  renderChecks: (pull: GitHubPull, refresh: () => void) => ReactNode;
}) {
  const [detail, setDetail] = useState<Detail | null>(null);
  const [revision, setRevision] = useState(0);
  const [readError, setReadError] = useState("");
  const [feedback, setFeedback] = useState<{ message: string; error?: boolean } | null>(null);
  const [section, setSection] = useState<"checks" | "files" | "commits" | "comments">("checks");
  const [method, setMethod] = useState("");
  const [confirmation, setConfirmation] = useState<"" | "merge" | "enqueue" | "ready" | "close" | "reopen">("");
  const [busy, setBusy] = useState(false);
  const [editing, setEditing] = useState<{ title: string; body: string } | null>(null);
  const [title, setTitle] = useState("");
  const [body, setBody] = useState("");
  const [review, setReview] = useState("");
  const [reviewAction, setReviewAction] = useState("comment");
  const pending = useRef(false);
  const active = useRef(true);
  useEffect(() => {
    active.current = true;
    return () => { active.current = false; };
  }, []);
  useEffect(() => {
    const controller = new AbortController();
    void request<Detail>(path + "?" + query, { signal: controller.signal }).then((result) => {
      if (controller.signal.aborted) return;
      setDetail(result);
      setMethod((previous) => result.mergeMethods?.includes(previous) ? previous : result.mergeMethods?.[0] || "");
    }).catch((cause) => {
      if (!controller.signal.aborted) setReadError(githubAPIError(cause).message);
    });
    return () => controller.abort();
  }, [path, query, request, revision]);

  function refresh() {
    setConfirmation("");
    setDetail(null);
    setReadError("");
    setRevision((value) => value + 1);
  }

  async function send(action: string) {
    if (!detail || pending.current) return;
    pending.current = true;
    setBusy(true);
    setFeedback(null);
    try {
      if (action === "merge") {
        const result = await request<Detail>(path + "/merge?" + query, {
          method: "POST",
          body: JSON.stringify({ method, head: detail.headRefOid, base: detail.baseRefName, baseSha: detail.baseRefOid, viewer: detail.viewer }),
        });
        if (active.current) setFeedback({ message: "PR 已合并" + (result.mergeCommit?.oid ? " · " + result.mergeCommit.oid.slice(0, 10) : "") + "。" });
      } else {
        const reviewOperation = action === "approve" || action === "comment" || action === "request_changes";
        const endpoint = path + "/operation?" + query;
        const subject = { action, head: detail.headRefOid, viewer: detail.viewer };
        const payload = reviewOperation ? { ...subject, body: review } : action === "edit"
          ? { ...subject, title, body, original: editing }
          : { ...subject, base: detail.baseRefName, baseSha: detail.baseRefOid };
        const receipt = reviewOperation ? await githubWriteReceipt(endpoint, payload) : undefined;
        await request(endpoint, { method: "POST", body: JSON.stringify({ ...payload, requestId: receipt?.id }) });
        if (active.current) {
          if (reviewOperation) {
            setReview("");
            receipt?.acknowledge();
          }
          setEditing(null);
          setFeedback({ message: reviewOperation ? "审查已提交。" : action === "enqueue" ? "GitHub 已确认入队或合并。" : "PR 已更新。" });
        }
      }
      if (active.current) {
        onChanged();
        refresh();
      }
    } catch (cause) {
      if (active.current) {
        setFeedback({ message: githubOperationError(cause), error: true });
        if (githubAPIError(cause).code === "github_stale" || githubAPIError(cause).code === "github_outcome_unknown" || !githubAPIError(cause).status) refresh();
        setConfirmation("");
      }
    } finally {
      pending.current = false;
      if (active.current) setBusy(false);
    }
  }

  async function commentOnLine(filename: string, location: DiffLocation, text: string) {
    if (!detail) return;
    const endpoint = path + "/operation?" + query;
    const payload = { action: "line_comment", head: detail.headRefOid, baseSha: detail.baseRefOid, viewer: detail.viewer,
      path: filename, side: location.side, line: location.line, body: text };
    const receipt = await githubWriteReceipt(endpoint, payload);
    await request(endpoint, { method: "POST", body: JSON.stringify({ ...payload, requestId: receipt.id }) });
    if (active.current) {
      receipt.acknowledge();
      setFeedback({ message: "行评论已提交。" });
      setSection("comments");
    }
  }

  const editConflict = Boolean(detail && editing && (detail.title !== editing.title || detail.body !== editing.body));
  const open = detail?.state === "OPEN";
  const historySection = section === "checks" ? "files" : section;
  const status = detail?.state === "MERGED" ? "已合并" : open ? detail.isDraft ? "草稿" : "开放" : "已关闭";
  const checkPull = detail && {
    number, title: detail.title, draft: detail.isDraft, head: { ref: detail.headRefName, sha: detail.headRefOid }, base: { ref: detail.baseRefName },
  };
  const confirmationLabel = confirmation === "merge" ? "确认合并" : confirmation === "enqueue" ? "确认加入合并队列" : confirmation === "ready" ? "确认标记为可审查" : confirmation === "close" ? "确认关闭 PR" : "确认重新打开 PR";

  return <section className="github-ci-checks" aria-label="PR 详情">
    <header className="github-ci-toolbar">
      <div><h2>{detail ? "#" + number + " " + detail.title : "PR #" + number}</h2>
        {detail && <small>{status} · {detail.headRepository && detail.headRepository.nameWithOwner + ":"}{detail.headRefName} → {detail.baseRefName} · {detail.headRefOid.slice(0, 10)}{detail.viewer ? " · GitHub 账号 " + detail.viewer : ""}</small>}
      </div>
      <div className="github-ci-actions">
        <ExternalLink href={"https://github.com/" + repo + "/pull/" + number}>在 GitHub 查看</ExternalLink>
        <button className="secondary" type="button" onClick={refresh} disabled={busy}>刷新 PR</button>
      </div>
    </header>
    {feedback && <p className="github-ci-note" role={feedback.error ? "alert" : "status"}>{feedback.message}</p>}
    {readError ? <p className="github-ci-note" role="alert">{readError}</p> : !detail ? <p role="status">正在读取 PR 详情…</p> : <>
      {detail.body && !editing && <div className="github-ci-card github-ci-description">{detail.body}</div>}
      {detail.mergeCommit?.oid && <small>合并提交 <code>{detail.mergeCommit.oid}</code></small>}
      {detail.reviewDecision && <small>审查状态 · {reviewLabels[detail.reviewDecision] || detail.reviewDecision}</small>}
      {open && detail.mergeStateStatus === "UNSTABLE" && <small>存在未通过的检查。GitHub 会按目标分支的规则验证合并。</small>}
      {open && detail.isInMergeQueue && <p role="status">已加入合并队列{detail.mergeQueueEntry?.position ? " · 排位 " + detail.mergeQueueEntry.position : ""}。</p>}
      {open && !detail.isInMergeQueue && detail.mergeBlocked && <p className="github-ci-note">{detail.mergeBlocked}</p>}
      <div className="github-ci-actions">
        {open && !detail.mergeBlocked && !!detail.mergeMethods?.length && <>
          <CustomSelect aria-label="合并方式" value={method} disabled={busy || Boolean(confirmation)}
            options={detail.mergeMethods.map((value) => ({ value, label: mergeTitles[value] || value }))} onChange={setMethod} />
          <button className="primary" disabled={busy || Boolean(confirmation)} type="button" onClick={() => setConfirmation("merge")}>合并 PR</button>
        </>}
        {detail.canEnqueue && <button className="primary" disabled={busy || Boolean(confirmation)} type="button" onClick={() => setConfirmation("enqueue")}>加入合并队列</button>}
        {detail.viewerCanUpdate && detail.state !== "MERGED" && <>
          <button className="secondary" type="button" disabled={busy || Boolean(editing) || Boolean(confirmation)} onClick={() => {
            setTitle(detail.title);
            setBody(detail.body);
            setEditing({ title: detail.title, body: detail.body });
          }}>编辑</button>
          {open && detail.isDraft && <button className="secondary" type="button" disabled={busy || Boolean(confirmation)} onClick={() => setConfirmation("ready")}>标记为可审查</button>}
          <button className="secondary" type="button" disabled={busy || Boolean(confirmation)} onClick={() => setConfirmation(open ? "close" : "reopen")}>{open ? "关闭 PR" : "重新打开 PR"}</button>
        </>}
      </div>
      {confirmation && <section className="github-ci-card" aria-label={confirmationLabel}>
        <p>{confirmationLabel} · #{number}{(confirmation === "merge" || confirmation === "enqueue") &&
          " → " + repo + ":" + detail.baseRefName + " · " + detail.headRefOid.slice(0, 10) + (confirmation === "merge" ? " · " + (mergeTitles[method] || method) : "")}</p>
        {(confirmation === "merge" || confirmation === "enqueue") && detail.baseRefName === "main" &&
          <small>合并后可能触发目标分支上的 CI 或部署工作流。</small>}
        <div className="github-ci-actions">
          <button className="primary" type="button" disabled={busy} onClick={() => void send(confirmation)}>{busy ? "正在提交…" : confirmationLabel}</button>
          <button className="secondary" type="button" disabled={busy} onClick={() => setConfirmation("")}>取消</button>
        </div>
      </section>}
      {editing && <form className="github-ci-card github-ci-form" onSubmit={(event) => { event.preventDefault(); void send("edit"); }}>
        <label>标题<input value={title} onChange={(event) => setTitle(event.target.value)} required maxLength={256} disabled={busy} /></label>
        <label>说明<textarea aria-label="PR 说明" value={body} onChange={(event) => setBody(event.target.value)} rows={4} maxLength={16000} disabled={busy} /></label>
        {editConflict && <details>
          <summary>查看 GitHub 上的最新标题和说明</summary>
          <p><strong>{detail.title}</strong></p>
          <p className="github-ci-description">{detail.body}</p>
          <button className="secondary" type="button" disabled={busy}
            onClick={() => setEditing({ title: detail.title, body: detail.body })}>以最新内容为基准保留我的草稿</button>
        </details>}
        <div className="github-ci-actions"><button className="primary" disabled={busy || editConflict || !title.trim()} type="submit">保存 PR</button>
          <button className="secondary" disabled={busy} type="button" onClick={() => setEditing(null)}>取消</button></div>
      </form>}
      <div className="github-ci-actions" role="group" aria-label="PR 内容">
        {open && <button className="secondary" aria-pressed={section === "checks"} type="button" onClick={() => setSection("checks")}>检查</button>}
        <button className="secondary" aria-pressed={section === "files" || (!open && section === "checks")} type="button" onClick={() => setSection("files")}>文件差异</button>
        <button className="secondary" aria-pressed={section === "commits"} type="button" onClick={() => setSection("commits")}>提交记录</button>
        <button className="secondary" aria-pressed={section === "comments"} type="button" onClick={() => setSection("comments")}>行评论</button>
      </div>
      {open && section === "checks" && checkPull ? renderChecks(checkPull, refresh)
        : <GitHubPullHistory key={section + detail.headRefOid + detail.baseRefOid}
          request={request} kind={historySection}
          onComment={open && detail.viewer && historySection === "files" ? commentOnLine : undefined}
          url={path + "/" + historySection + "?" + query + "&head=" + detail.headRefOid + "&baseSha=" + detail.baseRefOid} />}
      {!!detail.reviews?.nodes.length && <details className="github-ci-card">
        <summary>审查记录</summary>
        {detail.reviews.nodes.map((item, index) => <div key={item.id || index}>
          <p><strong>{item.author?.login || "GitHub 用户"}</strong> · {reviewLabels[item.state] || item.state}</p>
          {item.bodyText && <p className="github-ci-description">{item.bodyText}</p>}
        </div>)}
      </details>}
      {open && detail.viewer && <form className="github-ci-card github-ci-form" onSubmit={(event) => { event.preventDefault(); void send(reviewAction); }}>
        <label>审查操作
          <CustomSelect aria-label="审查操作" value={reviewAction} disabled={busy} onChange={setReviewAction}
            options={[{ value: "comment", label: "发表评论" }, { value: "approve", label: "批准", disabled: detail.viewerDidAuthor },
              { value: "request_changes", label: "请求修改", disabled: detail.viewerDidAuthor }]} />
        </label>
        <label>审查意见<textarea rows={3} value={review} onChange={(event) => setReview(event.target.value)} disabled={busy} maxLength={16000} /></label>
        <button className="secondary" type="submit" disabled={busy || (reviewAction !== "approve" && !review.trim())}>提交审查</button>
      </form>}
    </>}
  </section>;
}
