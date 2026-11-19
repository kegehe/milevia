import { useEffect, useRef, useState } from "react";

import { formatGitTime, type GitStash } from "./git-model";
import type { GitStashConfirmation } from "./GitStashDialog";

/** 行内操作图标：16 viewBox / stroke 1.5 / 圆角线帽，成对语义（apply 入栈、pop 出栈）。 */
function ApplyIcon() { return <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round"><path d="M3 10.5V12a1.5 1.5 0 0 0 1.5 1.5h7A1.5 1.5 0 0 0 13 12v-1.5" /><path d="M8 2.5V9" /><path d="M5.5 6.5 8 9l2.5-2.5" /></svg>; }
function PopIcon() { return <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round"><path d="M3 11v.5A1.5 1.5 0 0 0 4.5 13h7a1.5 1.5 0 0 0 1.5-1.5V11" /><path d="M8 8V2.5" /><path d="M5.5 5 8 2.5 10.5 5" /></svg>; }
function BranchIcon() { return <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round"><circle cx="4.5" cy="3.5" r="1.8" /><circle cx="4.5" cy="12.5" r="1.8" /><circle cx="11.5" cy="3.5" r="1.8" /><path d="M4.5 5.3v5.4M11.5 5.3c0 2.8-2.6 3.4-5.2 4.2" /></svg>; }
function DropIcon() { return <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round"><path d="M2.5 4.5h11" /><path d="M6 4.5V3a1 1 0 0 1 1-1h2a1 1 0 0 1 1 1v1.5" /><path d="m4 4.5.5 8.2a1.2 1.2 0 0 0 1.2 1.1h4.6a1.2 1.2 0 0 0 1.2-1.1l.5-8.2" /><path d="M6.5 7v4M9.5 7v4" /></svg>; }
function ChevronIcon({ open }: { open: boolean }) { return <svg viewBox="0 0 16 16" width="12" height="12" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round" style={{ transform: open ? "rotate(180deg)" : "none", transition: "transform 160ms ease" }}><path d="m4.5 6.5 3.5 3.5 3.5-3.5" /></svg>; }

/**
 * 「暂存」tab 的左右布局视图（**桌面端专用**；手机端仍用侧栏里的 GitStashPanel）。
 *
 * 布局对齐「变更」tab 的语言：左窗格一条分组卡（头行 = 标题 + 计数 + 主操作，
 * 行间 hairline、选中行左侧 2px 强调条），右窗格详情面板（浅底头行 + 深色
 * patch 区，与 .git-diff 同款配色）。行内操作全部图标化，hover 行才浮现
 * （VS Code 同款），点击行本体即可展开/收起 patch。
 *
 * 功能与 GitStashPanel 完全同源：同一组确认动作（openStashConfirmation）、
 * 同一个详情接口（loadStashDetail）。
 */
export function GitStashesView({ stashes, busy, dirty, blocked, hasHead, request, loadDetail }: {
  stashes: GitStash[] | null;
  busy: boolean;
  dirty: boolean;
  blocked: boolean;
  hasHead: boolean;
  request: (confirmation: GitStashConfirmation) => void;
  loadDetail: (stash: GitStash) => Promise<{ content: string; truncated: boolean }>;
}) {
  const unavailableReason = !hasHead ? "创建首次提交后才能使用 Stash" : blocked ? "请先完成当前 Git 操作并解决冲突" : "";
  const applyBlockedReason = unavailableReason || (dirty ? "请先提交、收起或丢弃当前改动，再恢复 Stash" : "");
  // 展开的 stash（key = ref:oid）与其 patch。patch 跟随展开项，收起即丢弃。
  const [openKey, setOpenKey] = useState<string | null>(null);
  const [openStash, setOpenStash] = useState<GitStash | null>(null);
  const [patch, setPatch] = useState<string | null>(null);
  const [patchLoading, setPatchLoading] = useState(false);
  const [patchTruncated, setPatchTruncated] = useState(false);
  const [patchError, setPatchError] = useState("");
  // 详情请求守卫（与 GitBar 的 opsRequest 同款）：快速连点两条 stash 时，
  // 先发出的 loadDetail 后返回会把 patch 覆盖成前一条的内容 —— 只认最后一次请求。
  const detailRequest = useRef(0);
  const toggle = (stash: GitStash) => {
    const key = `${stash.ref}:${stash.oid}`;
    if (openKey === key) { setOpenKey(null); setOpenStash(null); setPatch(null); return; }
    const requestID = ++detailRequest.current;
    setOpenKey(key);
    setOpenStash(stash);
    setPatch(null);
    setPatchError("");
    setPatchTruncated(false);
    setPatchLoading(true);
    loadDetail(stash)
      .then((detail) => { if (requestID !== detailRequest.current) return; setPatch(detail.content); setPatchTruncated(detail.truncated); })
      .catch((cause) => { if (requestID !== detailRequest.current) return; setPatchError(cause instanceof Error ? cause.message : "无法读取 Stash 内容"); })
      .finally(() => { if (requestID === detailRequest.current) setPatchLoading(false); });
  };
  // stash 被弹出/删除后（写后对账会刷新 stashes），展开项已经不存在了 ——
  // 详情面板继续挂着旧内容等于在展示一个已消失的对象，自动收起。
  useEffect(() => {
    if (openKey !== null && stashes !== null && !stashes.some((stash) => `${stash.ref}:${stash.oid}` === openKey)) {
      setOpenKey(null);
      setOpenStash(null);
      setPatch(null);
      setPatchError("");
      setPatchLoading(false);
    }
  }, [openKey, stashes]);
  return <section className="git-stashes-view" aria-label="暂存">
    <div className="git-stashes-body">
      <div className="git-stashes-pane">
        <header className="git-stashes-head">
          <h3>暂存{stashes ? ` · ${stashes.length}` : ""}</h3>
          <div className="git-stash-actions">
            <button type="button" className="secondary danger" disabled={busy || !stashes?.length} onClick={() => request({ type: "stash-clear", stashes: stashes! })}>清空全部</button>
            <button type="button" className="secondary" disabled={busy || Boolean(unavailableReason)} title={unavailableReason || "选择保存范围、保留暂存区或指定文件"} onClick={() => request({ type: "stash-create" })}>收起改动</button>
          </div>
        </header>
        {stashes === null ? <p className="git-stash-hint" role="status">无法读取 Stash 列表，请点击顶部刷新重试。</p>
          : stashes.length === 0 ? <div className="git-stashes-empty"><b>没有收起的改动</b><span>工作区有未提交改动时，点上方「收起改动」把它们暂存起来。</span></div>
            : <ul className="git-stashes-list">{stashes.map((stash) => {
              const key = `${stash.ref}:${stash.oid}`;
              const open = openKey === key;
              return <li key={key} className={open ? "open" : ""}>
                <div className="git-stash-card-head">
                  <button type="button" className="git-stash-card-toggle" onClick={() => toggle(stash)} aria-expanded={open}>
                    <span className="git-stash-card-chevron"><ChevronIcon open={open} /></span>
                    <span className="git-stash-card-text"><b title={stash.subject}>{stash.subject}</b><small>{stash.ref} · {stash.oid.slice(0, 8)} · {formatGitTime(stash.createdAt)}</small></span>
                  </button>
                  <div className="git-stash-actions">
                    <button type="button" className="git-icon-btn" title="应用 (apply)：恢复改动并保留这条暂存" aria-label="应用 (apply)" disabled={busy || applyBlockedReason !== ""} onClick={() => request({ type: "stash-apply", stash })}><ApplyIcon /></button>
                    <button type="button" className="git-icon-btn" title="弹出 (pop)：恢复改动并删除这条暂存，冲突时保留" aria-label="弹出 (pop)" disabled={busy || applyBlockedReason !== ""} onClick={() => request({ type: "stash-pop", stash })}><PopIcon /></button>
                    <button type="button" className="git-icon-btn" title="从这条暂存创建分支" aria-label="创建分支" disabled={busy || applyBlockedReason !== ""} onClick={() => request({ type: "stash-branch", stash })}><BranchIcon /></button>
                    <button type="button" className="git-icon-btn danger" title="删除这条暂存" aria-label="删除" disabled={busy} onClick={() => request({ type: "stash-drop", stash })}><DropIcon /></button>
                  </div>
                </div>
              </li>;
            })}</ul>}
      </div>
      <aside className="git-stashes-detail" aria-label="暂存内容" hidden={openStash === null}>
        {openStash === null ? null : <>
          <header><b>{openStash.subject}</b><small>{openStash.ref} · {openStash.oid.slice(0, 8)} · {formatGitTime(openStash.createdAt)}</small>{patchTruncated ? <span className="git-stash-truncated">内容过长已截断</span> : null}</header>
          {patchLoading ? <p className="git-stash-hint" role="status">正在读取暂存内容…</p>
            : patchError ? <p className="git-stash-hint" role="alert">{patchError}</p>
              : <pre className="git-stash-inline-patch">{patch ?? ""}</pre>}
        </>}
      </aside>
    </div>
  </section>;
}
