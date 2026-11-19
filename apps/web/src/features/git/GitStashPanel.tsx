import { formatGitTime, type GitStash } from "./git-model";
import type { GitStashConfirmation } from "./GitStashDialog";

export function GitStashPanel({ stashes, busy, dirty, blocked, hasHead, request }: {
  stashes: GitStash[] | null;
  busy: boolean;
  dirty: boolean;
  blocked: boolean;
  hasHead: boolean;
  request: (confirmation: GitStashConfirmation) => void;
}) {
  const unavailableReason = !hasHead ? "创建首次提交后才能使用 Stash" : blocked ? "请先完成当前 Git 操作并解决冲突" : "";
  return <section className="git-change-group git-stash-panel" aria-label="暂存">
    <header><h3>暂存{stashes ? ` · ${stashes.length}` : ""}</h3><div className="git-stash-actions"><button type="button" className="secondary danger" disabled={busy || !stashes?.length} onClick={() => request({ type: "stash-clear", stashes: stashes! })}>清空全部</button><button type="button" className="secondary" disabled={busy || Boolean(unavailableReason)} title={unavailableReason || "选择保存范围、保留暂存区或指定文件"} onClick={() => request({ type: "stash-create" })}>收起改动</button></div></header>
    <p className="git-stash-hint">同一仓库的工作区共享 Stash。apply 保留记录；pop 仅在恢复成功后删除记录，冲突时保留。</p>
    {stashes === null ? <p className="git-stash-hint" role="status">无法读取 Stash 列表，请点击顶部刷新重试。</p>
      : stashes.length === 0 ? <p className="git-stash-hint">没有收起的改动</p>
        : <ul className="git-stash-list">{stashes.map((stash) => <li key={`${stash.ref}:${stash.oid}`}>
          <div><b title={stash.subject}>{stash.subject}</b><small>{stash.ref} · {stash.oid.slice(0, 8)} · {formatGitTime(stash.createdAt)}</small>
            <div className="git-stash-actions">
              <button type="button" className="secondary" disabled={busy} onClick={() => request({ type: "stash-show", stash })}>查看内容</button>
              {([ ["apply", "应用 (apply)"], ["pop", "弹出 (pop)"], ["branch", "创建分支"] ] as const).map(([action, label]) => <button key={action} type="button" className="secondary" disabled={busy || dirty || Boolean(unavailableReason)} title={unavailableReason || (dirty ? "请先提交、收起或丢弃当前改动，再恢复 Stash" : label)} onClick={() => request({ type: `stash-${action}`, stash })}>{label}</button>)}
              <button type="button" className="secondary danger" disabled={busy} onClick={() => request({ type: "stash-drop", stash })}>删除</button>
            </div>
          </div>
        </li>)}</ul>}
  </section>;
}
