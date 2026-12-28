import { useEffect, useState } from "react";
import type { GitChange, GitStash } from "./git-model";
import CustomSelect from "../../components/CustomSelect";

export type GitStashAction = "create" | "apply" | "pop" | "drop" | "clear" | "branch";
type GitStashConfirmationBase = { stateToken?: string };
export type GitStashConfirmation =
  | (GitStashConfirmationBase & { type: "stash-create" })
  | (GitStashConfirmationBase & { type: "stash-clear"; stashes: GitStash[] })
  | (GitStashConfirmationBase & { type: "stash-apply" | "stash-pop" | "stash-drop" | "stash-branch" | "stash-show"; stash: GitStash });
type StashDetail = { content: string; truncated: boolean };

export function isStashConfirmation(value: { type: string }): value is GitStashConfirmation {
  return value.type.startsWith("stash-");
}

export function GitStashDialog({ confirmation, changes, blocked, busy, branch, close, loadDetail, execute }: {
  confirmation: GitStashConfirmation;
  changes: GitChange[];
  blocked: boolean;
  busy: boolean;
  branch: string;
  close: () => void;
  loadDetail: (stash: GitStash) => Promise<StashDetail>;
  execute: (action: GitStashAction, payload: Record<string, unknown>, onError: (message: string) => void) => Promise<unknown>;
}) {
  const action = confirmation.type.slice(6) as GitStashAction | "show";
  const stash = "stash" in confirmation ? confirmation.stash : null;
  const [message, setMessage] = useState("");
  const [scope, setScope] = useState("untracked");
  const [keepIndex, setKeepIndex] = useState(false);
  const [restoreIndex, setRestoreIndex] = useState(true);
  const [branchName, setBranchName] = useState("");
  const [selectFiles, setSelectFiles] = useState(false);
  const [paths, setPaths] = useState<string[]>([]);
  const [error, setError] = useState("");
  const [detail, setDetail] = useState<StashDetail | null>(null);
  const [retry, setRetry] = useState(0);
  const viewing = action === "show";
  useEffect(() => {
    if (!viewing || !stash) return;
    let cancelled = false;
    setDetail(null);
    setError("");
    void loadDetail(stash).then((value) => { if (!cancelled) setDetail(value); }, (cause: unknown) => { if (!cancelled) setError(cause instanceof Error ? cause.message : "无法读取 Stash 内容"); });
    return () => { cancelled = true; };
    // 工作台后台刷新不应重置正在阅读的补丁。
  }, [viewing, stash?.oid, retry]);

  const title = ({ create: "收起改动（Stash）", apply: "应用 Stash (apply)", pop: "弹出 Stash (pop)", drop: "删除 Stash", clear: "清空全部 Stash", branch: "从 Stash 创建分支", show: "Stash 内容" })[action];
  const destructive = action === "drop" || action === "clear";
  const restoring = action === "apply" || action === "pop" || action === "branch";
  const eligible = changes.filter((change) => scope === "staged" ? change.staged : scope === "tracked" ? !change.untracked : true);
  const selected = paths.filter((path) => eligible.some((change) => change.path === path));
  const stagedOutsideSelection = selectFiles && changes.some((change) => change.staged && !selected.includes(change.path));
  const createEmpty = action === "create" && (selectFiles ? selected.length === 0 : scope !== "all" && eligible.length === 0);
  const disabled = busy || ((action === "create" || restoring) && blocked) || (restoring && changes.length > 0) || createEmpty || stagedOutsideSelection || (action === "branch" && !branchName.trim());
  const confirm = () => {
    if (viewing || disabled) return;
    setError("");
    const payload: Record<string, unknown> = { ...(confirmation.stateToken ? { stateToken: confirmation.stateToken } : {}), ...(stash ? { oid: stash.oid, ref: stash.ref } : {}) };
    if (action === "create") Object.assign(payload, { message, scope, keepIndex: scope !== "staged" && keepIndex, paths: selectFiles ? selected : [] });
    if (action === "apply" || action === "pop") payload.restoreIndex = restoreIndex;
    if (action === "branch") payload.branch = branchName.trim();
    if (confirmation.type === "stash-clear") payload.expectedStashes = confirmation.stashes.map((item) => `${item.ref}:${item.oid}`);
    void execute(action, payload, setError);
  };
  return <div className="backdrop git-confirmation-backdrop" role="dialog" aria-modal="true" aria-labelledby="git-stash-dialog-title"><section className={`modal git-confirmation-dialog${destructive ? " destructive" : ""}${viewing ? " git-stash-detail-dialog" : ""}`}>
    <header><div><span>{viewing ? "查看改动" : destructive ? "删除备份" : "临时保存"}</span><h2 id="git-stash-dialog-title">{title}</h2></div><button type="button" className="secondary" disabled={busy} aria-label="关闭" onClick={close}>关闭</button></header>
    <div className="git-confirmation-body">
      {stash && <><pre>{stash.subject}</pre><small>{stash.ref} · {stash.oid}</small></>}
      {action === "create" && <>
        <p className="git-confirmation-lead">保存选定改动并从工作区收起。默认包含已暂存、未暂存及未跟踪文件；忽略文件需单独选择。</p>
        <div className="git-confirmation-scope"><span>当前改动</span><b>{changes.filter((item) => !item.untracked).length} 个受跟踪文件、{changes.filter((item) => item.untracked).length} 个未跟踪文件</b><small>之后可恢复改动和原有暂存状态。</small></div>
        <label className="git-stash-message">保存范围<CustomSelect value={scope} disabled={busy} onChange={value => setScope(value)} options={[{ value: "untracked", label: "受跟踪 + 未跟踪文件 (-u)" }, { value: "tracked", label: "仅受跟踪文件" }, { value: "all", label: "全部，包含忽略文件 (-a)" }, { value: "staged", label: "仅暂存区 (--staged)" }]} /></label>
        {scope === "all" && <p className="git-stash-hint">将包含忽略文件（可能有构建产物、依赖或本地配置），并从工作区移走。指定文件时仅处理勾选的文件。</p>}
        <label className="git-confirmation-check"><input type="checkbox" checked={scope !== "staged" && keepIndex} disabled={busy || scope === "staged"} onChange={(event) => setKeepIndex(event.target.checked)} />保留暂存区 (--keep-index)</label>
        <label className="git-confirmation-check"><input type="checkbox" checked={selectFiles} disabled={busy} onChange={(event) => setSelectFiles(event.target.checked)} />仅收起指定文件</label>
        {selectFiles && <div className="git-stash-file-options">{eligible.length === 0 ? <p>当前范围没有可选择的改动文件。</p> : eligible.map((change) => <label key={change.path} className="git-confirmation-check"><input type="checkbox" checked={selected.includes(change.path)} disabled={busy} onChange={(event) => setPaths((current) => event.target.checked ? [...current, change.path] : current.filter((path) => path !== change.path))} /><code>{change.path}</code></label>)}{stagedOutsideSelection && <p className="git-confirmation-error" role="alert">列表外还有已暂存改动；请一并选择这些文件，或先取消暂存后再按文件收起。</p>}<small>忽略文件未列入工作区变更；需要收起它们时请选择“全部”并取消指定文件。</small></div>}
        <label className="git-stash-message">说明（可选）<input value={message} maxLength={200} disabled={busy} placeholder="例如：切换分支前的进行中改动" onChange={(event) => setMessage(event.target.value)} /></label>
        {(keepIndex || selectFiles || scope === "staged" || scope === "tracked") && <p className="git-stash-hint">此保存方式可能保留工作区改动；完成后请检查变更列表再切换分支或移除工作区。</p>}
      </>}
      {(action === "apply" || action === "pop") && <>
        <p className="git-confirmation-lead">将改动恢复到 <b>{branch || "当前 HEAD"}</b>。</p>
        <label className="git-confirmation-check"><input type="checkbox" checked={restoreIndex} disabled={busy} onChange={(event) => setRestoreIndex(event.target.checked)} />恢复原有暂存状态</label>
        <div className="git-confirmation-scope"><span>操作说明</span><b>{action === "pop" ? "恢复成功后删除该条 Stash" : "恢复后保留 Stash 备份"}</b><small>出现冲突时备份仍然保留，请在工作区解决。跨分支无法还原暂存区时，可取消恢复暂存状态后重试。</small></div>
      </>}
      {action === "branch" && <><p className="git-confirmation-lead">从这条 Stash 的原始提交创建并切换到新分支，恢复改动及暂存状态。恢复成功后删除这条 Stash；失败时保留备份，分支可能已经创建并切换。</p><label className="git-stash-message">新分支名称<input value={branchName} disabled={busy} placeholder="例如：feature/restore-work" onChange={(event) => setBranchName(event.target.value)} /></label></>}
      {action === "drop" && <div className="git-confirmation-risk"><span>永久删除</span><p>仅删除上方这条 Stash 备份，不恢复其中改动。当前工作区内容不会改变，此操作无法在页面中撤销。</p></div>}
      {confirmation.type === "stash-clear" && <><div className="git-confirmation-risk"><span>永久删除</span><p>将删除同一仓库所有工作区共享的全部 {confirmation.stashes.length} 条 Stash，不恢复其中改动。此操作无法在页面中撤销。</p></div><ul className="git-stash-clear-list">{confirmation.stashes.map((item) => <li key={`${item.ref}:${item.oid}`}><code>{item.ref}</code> {item.subject}</li>)}</ul></>}
      {viewing && (!detail && !error ? <p role="status">正在读取 Stash 内容…</p> : detail && <>{detail.truncated && <p role="status">补丁过大，仅展示前 48 KiB；完整内容请在终端使用 git stash show -u -p 查看。</p>}<pre className="git-stash-patch">{detail.content || "没有可显示的文件差异"}</pre></>)}
      {error && <div className="git-confirmation-error" role="alert"><b>操作未完成</b><span>{error}</span>{viewing && <button type="button" className="secondary" onClick={() => setRetry((value) => value + 1)}>重试</button>}</div>}
    </div>
    <footer><button type="button" className="secondary" disabled={busy} onClick={close}>{viewing ? "关闭" : "取消"}</button>{!viewing && <button type="button" className={destructive ? "primary danger" : "primary"} disabled={disabled} onClick={confirm}>{busy ? "处理中" : ({ create: "确认收起", apply: "确认应用", pop: "确认弹出", drop: "确认删除", clear: "确认清空", branch: "创建分支并恢复" })[action]}</button>}</footer>
  </section></div>;
}
