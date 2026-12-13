import { useEffect, useRef, useState } from "react";
import { api } from "../../lib/api";

type Operation = { id: string; path: string; state: "active" | "unconfirmed" | "release_pending"; updatedAt: string };
const stateText = { active: "执行中", unconfirmed: "退出状态待核对", release_pending: "已结束，等待交还" };

export async function loadWorkspaceOperations(projectId: string) {
  return api<Operation[]>(`/api/projects/${projectId}/workspace-operations`);
}

/** 启动托管被普通运行的目录占用挡住时弹出的说明框。
 *  平时不渲染：绝大多数用户不需要知道"目录保护"这回事，只有在真正挡住启动时
 *  才把占用记录和可做的处理摆出来。 */
export function WorkspaceOperationsDialog({ projectId, close, start }: { projectId: string; close: () => void; start: () => void }) {
  const [operations, setOperations] = useState<Operation[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState("");
  const [refresh, setRefresh] = useState(0);
  const dialog = useRef<HTMLDialogElement>(null);
  // 用原生模态：焦点进弹窗、背后页面不可点。非模态 <dialog open> 只是"看起来像弹窗"，
  // 键盘用户仍会 Tab 到后面的「删除草稿」等按钮。
  useEffect(() => {
    const node = dialog.current;
    if (node && !node.open) node.showModal();
  }, []);
  useEffect(() => {
    let disposed = false;
    let timer: ReturnType<typeof setTimeout>;
    // 刷新时不清空列表：空列表会让记录全部消失、面板高度跳动；项目切换由父级 key 重挂。
    setError(""); setBusy("");
    async function poll() {
      try {
        const value = await loadWorkspaceOperations(projectId);
        if (!disposed) { setOperations(value); setError(""); setLoaded(true); }
      } catch (cause) { if (!disposed) { setError(cause instanceof Error ? cause.message : String(cause)); setLoaded(true); } }
      if (!disposed) timer = setTimeout(() => void poll(), 5000);
    }
    void poll();
    return () => { disposed = true; clearTimeout(timer); };
  }, [projectId, refresh]);
  async function reconcile(operation: Operation) {
    setBusy(operation.id); setError("");
    try {
      await api(`/api/projects/${projectId}/workspace-operations/${operation.id}/reconcile`, { method: "POST" });
      setRefresh(value => value + 1);
    } catch (cause) { setError(cause instanceof Error ? cause.message : String(cause)); }
    finally { setBusy(""); }
  }
  // 关闭前先走原生 close()：remove 一个 showModal 打开的 <dialog> 会把焦点丢给
  // <body>，下次 Tab 从文档顶部重新开始；close() 会把焦点还给「启动托管」按钮。
  const dismiss = () => { const node = dialog.current; if (node?.open) node.close(); close(); };
  const startAndClose = () => { const node = dialog.current; if (node?.open) node.close(); start(); };
  return <dialog ref={dialog} className="supervision-workspace-dialog" aria-label="项目目录被其他运行占用" onCancel={event => { event.preventDefault(); dismiss(); }}>
    <header><h3>项目目录被其他运行占用</h3><button type="button" onClick={dismiss}>关闭</button></header>
    <p>托管启动前需要独占项目目录。下面的操作还没有交还：执行中的要先结束；已结束的会自动重试，也可以手动重试；退出状态待核对的，要先确认原目标已经停止。</p>
    {error && <p role="alert">{error}</p>}
    {!loaded && <p>正在读取目录占用…</p>}
    {/* 读失败时不能同时说“目录已交还”：错误可能只是超时/凭据失效，并不代表没占用。 */}
    {loaded && !error && !operations.length && <p>目录已交还，可以启动托管。</p>}
    {operations.map(operation => <div key={operation.id}>
      <p>{stateText[operation.state]} · <code>{operation.path}</code></p>
      <p>最近记录：{new Date(operation.updatedAt).toLocaleString()}</p>
      {operation.state === "unconfirmed" && <p>请先核对并停止原目标上的执行。仅有进程退出猜测或手动停止声明不会解除保护；核对按钮只接受目标已交还的回执。</p>}
      {operation.state !== "active" && <button type="button" disabled={!!busy} onClick={() => void reconcile(operation)}>{busy === operation.id ? "正在核对…" : operation.state === "release_pending" ? "重试交还" : "核对目标交还状态"}</button>}
    </div>)}
    <footer>
      <button type="button" onClick={dismiss}>取消</button>
      <button type="button" className="primary" onClick={startAndClose}>{operations.length ? "仍然启动" : "继续启动"}</button>
    </footer>
  </dialog>;
}
