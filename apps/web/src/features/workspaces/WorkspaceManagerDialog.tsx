import { useEffect, useMemo, useState } from "react";
import { createPortal } from "react-dom";
import { ConfirmDialog } from "../../components/ConfirmDialog";
import type { ConversationWorkspace, ConversationWorkspaceCapabilities } from "../../lib/types";
import { isRemovableWorkspace, workspaceBranchName, workspaceDisplayLabel } from "./workspace-view";
import "./workspace-manager.css";

/**
 * 管理工作区弹层。
 *
 * 头部只保留「工作区选择 + 新建 Worktree」，移除动作统一收在这里，避免切换工作区后
 * 顶部突然冒出另一组「移除目标」下拉框。每项提前展示当前 / 闲置、分支名、目录以及
 * 不可移除的原因；真正删除仍由服务端在锁内校验。
 */
export function WorkspaceManagerDialog({ items, capabilities, busy, onActivate, onRemove, onClose }: {
  items: ConversationWorkspace[];
  capabilities: ConversationWorkspaceCapabilities | null;
  busy: boolean;
  onActivate: (workspace: ConversationWorkspace) => Promise<void>;
  onRemove: (workspace: ConversationWorkspace) => Promise<void>;
  onClose: () => void;
}) {
  const [actionError, setActionError] = useState("");
  const [activatingID, setActivatingID] = useState("");
  const [confirming, setConfirming] = useState<ConversationWorkspace | null>(null);
  const [removing, setRemoving] = useState(false);

  const visible = useMemo(() => items
    .filter((item) => item.state === "ready")
    .sort((left, right) => Number(Boolean(right.active)) - Number(Boolean(left.active)) || right.generation - left.generation), [items]);

  const pending = busy || removing || Boolean(activatingID);

  useEffect(() => {
    const handler = (event: KeyboardEvent) => {
      if (event.key !== "Escape" || pending) return;
      if (confirming) {
        setConfirming(null);
        return;
      }
      onClose();
    };
    document.addEventListener("keydown", handler);
    return () => document.removeEventListener("keydown", handler);
  }, [confirming, onClose, pending]);

  const activate = async (workspace: ConversationWorkspace) => {
    if (pending || workspace.active) return;
    setActionError("");
    setActivatingID(workspace.id);
    try {
      await onActivate(workspace);
    } catch (cause) {
      setActionError(cause instanceof Error ? cause.message : "无法切换会话工作区");
    } finally {
      setActivatingID("");
    }
  };

  const remove = async (workspace: ConversationWorkspace) => {
    setRemoving(true);
    try {
      await onRemove(workspace);
      setConfirming(null);
    } finally {
      setRemoving(false);
    }
  };

  return (
    <div
      className="backdrop workspace-manager-backdrop"
      role="dialog"
      aria-modal="true"
      aria-labelledby="workspace-manager-title"
      onClick={(event) => { if (event.target === event.currentTarget && !pending && !confirming) onClose(); }}
    >
      <section className="modal workspace-manager-dialog">
        <header>
          <div>
            <h2 id="workspace-manager-title">管理工作区</h2>
            <small>隔离 Worktree 使用独立 Git 目录和专用分支；项目主目录跟随项目当前分支。</small>
          </div>
          <button type="button" className="workspace-manager-close" title="关闭" aria-label="关闭" disabled={pending} autoFocus onClick={onClose}>×</button>
        </header>
        {actionError && <p className="wm-error" role="alert">{actionError}</p>}
        {capabilities && !capabilities.canCreateIsolated && capabilities.createReason && (
          <p className="wm-capability-note" role="note">新建隔离 Worktree 暂不可用：{capabilities.createReason}</p>
        )}
        <div className="wm-list">
          {visible.length === 0 && <p className="wm-empty">当前会话没有可管理的工作区。</p>}
          {visible.map((workspace) => {
            const isolated = workspace.mode === "isolated_worktree";
            const idleIsolated = isolated && !workspace.active;
            const canRemove = isRemovableWorkspace(workspace);
            const removeReason = idleIsolated ? (workspace.removeReason || "当前不满足移除条件") : "";
            const label = workspaceDisplayLabel(workspace);
            return (
              <article key={workspace.id} className={`wm-item${workspace.active ? " active" : ""}`}>
                <div className="wm-item-main">
                  <div className="wm-item-heading">
                    <b className={`wm-kind${isolated ? " worktree" : ""}`}>{isolated ? "Worktree" : "项目主目录"}</b>
                    {workspace.active ? <span className="wm-badge current">当前使用中</span> : <span className="wm-badge idle">{isolated ? "闲置" : "默认目录"}</span>}
                    {isolated && <span className="wm-generation">#{workspace.generation}</span>}
                  </div>
                  <div className="wm-branch" title={isolated ? label : "跟随项目当前分支"}>
                    {isolated ? <code>{workspaceBranchName(workspace)}</code> : <span>跟随项目当前分支</span>}
                  </div>
                  <div className="wm-path" title={workspace.path}>{workspace.path}</div>
                  {isolated && workspace.baseRevision && <div className="wm-meta">基线提交 <code>{workspace.baseRevision.slice(0, 12)}</code></div>}
                  {idleIsolated && !canRemove && <p className="wm-reason">{removeReason}</p>}
                </div>
                <div className="wm-actions">
                  {!workspace.active && (
                    <button
                      type="button"
                      className="secondary wm-switch-btn"
                      disabled={pending}
                      onClick={() => void activate(workspace)}
                    >
                      {activatingID === workspace.id ? "切换中…" : "切换使用"}
                    </button>
                  )}
                  {idleIsolated && (
                    <>
                      {canRemove ? (
                        <button
                          type="button"
                          className="secondary wm-remove-btn"
                          disabled={pending}
                          onClick={() => { setActionError(""); setConfirming(workspace); }}
                        >移除闲置 Worktree</button>
                      ) : (
                        <button
                          type="button"
                          className="secondary wm-remove-btn"
                          disabled
                          title={removeReason}
                        >移除闲置 Worktree</button>
                      )}
                    </>
                  )}
                </div>
              </article>
            );
          })}
        </div>
      </section>
      {confirming && createPortal(
        <ConfirmDialog
          title="移除闲置 Worktree"
          danger
          confirmLabel="移除闲置 Worktree"
          busyLabel="正在移除…"
          busy={removing}
          message={<>
            将移除 <b>{workspaceDisplayLabel(confirming)}</b> 的独立目录和专用分支，历史运行记录会保留。
            该操作要求工作区没有未提交改动，且专用分支已合并到当前分支。
          </>}
          onConfirm={() => remove(confirming)}
          onCancel={() => { if (!removing) setConfirming(null); }}
        />,
        document.body,
      )}
    </div>
  );
}
