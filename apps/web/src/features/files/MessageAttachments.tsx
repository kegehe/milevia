import { useEffect, useRef, useState } from "react";
import type { MessageAttachment } from "../../lib/types";
import { uploadFiles } from "./file-upload";
import { normalizeAttachmentPath } from "./message-attachment-model";

type Props = {
  projectID: string;
  disabled: boolean;
  mobile?: boolean;
  attachments: MessageAttachment[];
  request: <T>(path: string, init?: RequestInit) => Promise<T>;
  onAdd: (attachments: MessageAttachment[]) => void;
  onBusy: (busy: boolean) => void;
  onFail: (message: string) => void;
  /** 移除一个已选附件（按 path）。mobile 面板里的胶囊删除按钮用到。 */
  onRemove?: (path: string) => void;
  /** mobile 面板开关。提供时走受控（页面要在返回键链条里收面板）；缺省用内部 state。 */
  sheetOpen?: boolean;
  onSheetOpenChange?: (open: boolean) => void;
};

export async function uploadMessageFiles(files: File[], projectID: string, request: Props["request"], mobile = false, signal = new AbortController().signal, onFail?: (message: string) => void): Promise<MessageAttachment[]> {
  signal.throwIfAborted();
  if (files.length > 8) throw new Error("每条消息最多添加 8 个附件");
  if (files.reduce((sum, file) => sum + file.size, 0) > 20 * 1024 * 1024) throw new Error("附件总计不能超过 20 MiB");
  const base = `.milevia-attachments`;
  // LAN HTTP may lack randomUUID. This directory ID is not an auth token;
  // createOnly writes still reject accidental filename collisions.
  const id = globalThis.crypto?.randomUUID?.() ?? `upload-${Date.now()}-${Math.random().toString(36).slice(2)}-${Math.random().toString(36).slice(2)}`;
  const dir = `${base}/${id}`;
  const endpoint = `/api/projects/${projectID}/fs`;
  // The filesystem endpoints enforce the conversation workspace and write lease.
  await request(`${endpoint}/mkdir`, { method: "POST", body: JSON.stringify({ path: base }), signal });
  await request(`${endpoint}/mkdir`, { method: "POST", body: JSON.stringify({ path: dir }), signal });
  const result = await uploadFiles({ files, dirPath: dir, endpoint: `${endpoint}/write`, request, mobile, signal });
  signal.throwIfAborted();
  if (result.failures.length) {
    const message = result.failures.map((failure) => `${failure.name}：${failure.message}`).join("；");
    if (!result.uploaded.length) throw new Error(message);
    onFail?.(message);
  }
  return result.uploaded.map((path) => {
    const file = files.find((file) => path === `${dir}/${file.name}`);
    return { path, mediaType: file?.type, size: file?.size };
  });
}

export function MessageAttachmentPicker({ projectID, disabled, attachments, request, onAdd, onFail, onBusy, onRemove, mobile = false, sheetOpen, onSheetOpenChange }: Props) {
  const input = useRef<HTMLInputElement>(null);
  const imageInput = useRef<HTMLInputElement>(null);
  const fileInput = useRef<HTMLInputElement>(null);
  const controller = useRef(new AbortController());
  const busyRef = useRef(false);
  useEffect(() => {
    const current = new AbortController(); controller.current = current;
    return () => { current.abort(); onBusy(false); };
  }, []);
  const [busy, setBusy] = useState(false);
  const changeBusy = (value: boolean) => { busyRef.current = value; setBusy(value); onBusy(value); };
  const [path, setPath] = useState("");
  const [pathOpen, setPathOpen] = useState(false);
  const [uncontrolledOpen, setUncontrolledOpen] = useState(false);
  const open = mobile ? sheetOpen ?? uncontrolledOpen : uncontrolledOpen;
  const setOpen = (value: boolean) => { setUncontrolledOpen(value); onSheetOpenChange?.(value); };
  // 桌面浏览器直接开手机版时 Escape 也能收面板；安卓返回键走页面 backHandler（受控开关）。
  useEffect(() => {
    if (!mobile || !open) return;
    const onKey = (event: KeyboardEvent) => { if (event.key === "Escape" && !busyRef.current) setOpen(false); };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [mobile, open]);
  const addFiles = async (files: File[]) => {
    if (!files.length || disabled || busyRef.current) return;
    const current = controller.current;
    changeBusy(true);
    try {
      if (files.length + attachments.length > 8) throw new Error("每条消息最多添加 8 个附件");
      if (files.reduce((sum, file) => sum + file.size, 0) + attachments.reduce((sum, a) => sum + (a.size || 0), 0) > 20 * 1024 * 1024) throw new Error("附件总计不能超过 20 MiB");
      const added = await uploadMessageFiles(files, projectID, request, mobile, current.signal, onFail);
      if (!current.signal.aborted) { onAdd(added); setOpen(false); }
    } catch (cause) { if (!current.signal.aborted) onFail(cause instanceof Error ? cause.message : "附件上传失败"); }
    finally { if (!current.signal.aborted) changeBusy(false); }
  };
  const addPath = async () => {
    if (!path.trim() || disabled || busyRef.current) return;
    const current = controller.current;
    changeBusy(true);
    try {
      const info = await request<{ isDir: boolean; mimeType: string; size: number }>(`/api/projects/${projectID}/fs/stat?path=${encodeURIComponent(path.trim())}`, { signal: current.signal });
      if (info.isDir) throw new Error("请选择文件");
      if (attachments.length >= 8) throw new Error("每条消息最多添加 8 个附件");
      if (info.size > 10 * 1024 * 1024 || info.size + attachments.reduce((sum, a) => sum + (a.size || 0), 0) > 20 * 1024 * 1024) throw new Error("单个附件最多 10 MiB，总计最多 20 MiB");
      if (current.signal.aborted) return;
      onAdd([{ path: normalizeAttachmentPath(path), mediaType: info.mimeType, size: info.size }]);
      setPath(""); setPathOpen(false); setOpen(false);
    } catch (cause) { if (!current.signal.aborted) onFail(cause instanceof Error ? cause.message : "附件添加失败"); }
    finally { if (!current.signal.aborted) changeBusy(false); }
  };
  if (mobile) {
    const totalBytes = attachments.reduce((sum, a) => sum + (a.size || 0), 0);
    const quotaPct = Math.min(100, Math.round((totalBytes / (20 * 1024 * 1024)) * 100));
    const fmtSize = (b: number) => b === 0 ? "0" : b >= 1024 * 1024 ? `${(b / (1024 * 1024)).toFixed(1)} MiB` : `${Math.max(1, Math.round(b / 1024))} KiB`;
    const close = () => { if (!busyRef.current) setOpen(false); };
    return <span className="message-attachment-picker">
      <button type="button" className="composer-icon-btn" title="添加图片或文件附件" aria-label="添加附件" aria-expanded={open} disabled={disabled || busy} onClick={() => setOpen(!open)}><svg className="composer-action-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="m8 12 6-6a3 3 0 0 1 4 4l-8 8a5 5 0 0 1-7-7l8-8" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" /></svg></button>
      {/* 「照片」「文件」是两个 input：accept 只影响系统选择器的初始过滤，最终都走同一条上传链路。 */}
      <input ref={imageInput} type="file" accept="image/*" multiple hidden disabled={disabled || busy} onChange={(event) => { const files = Array.from(event.target.files ?? []); event.target.value = ""; void addFiles(files); }} />
      <input ref={fileInput} type="file" multiple hidden disabled={disabled || busy} onChange={(event) => { const files = Array.from(event.target.files ?? []); event.target.value = ""; void addFiles(files); }} />
      {open && <div className="mobile-sheet-backdrop" role="dialog" aria-modal="true" aria-labelledby="mobile-attachment-title" onClick={(event) => { if (event.target === event.currentTarget) close(); }}>
        <section className="mobile-sheet mobile-attachment-sheet">
          <header><h2 id="mobile-attachment-title">添加附件</h2><button type="button" onClick={close} disabled={busy} aria-label="关闭">×</button></header>
          <div className="mobile-attachment-actions">
            <button type="button" disabled={disabled || busy} onClick={() => imageInput.current?.click()}>
              <span className="mobile-attachment-act-icon" aria-hidden="true"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round"><rect x="3" y="5" width="18" height="14" rx="3" /><circle cx="12" cy="12" r="3.4" /><path d="M8 5l1.2-1.6h5.6L16 5" /></svg></span>
              <span className="mobile-attachment-act-text"><b>{busy ? "上传中…" : "照片"}</b><small>≤ 256 KiB 的 PNG / JPEG / GIF / WebP 直接作为图片输入；更大的图建议走「工作区路径」引用</small></span>
            </button>
            <button type="button" disabled={disabled || busy} onClick={() => fileInput.current?.click()}>
              <span className="mobile-attachment-act-icon" aria-hidden="true"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round"><path d="M4 7a2 2 0 0 1 2-2h4l2 2.5h6a2 2 0 0 1 2 2V17a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2z" /></svg></span>
              <span className="mobile-attachment-act-text"><b>文件</b><small>任意类型，按工作区路径引用给 Agent</small></span>
            </button>
            <button type="button" disabled={disabled || busy} onClick={() => setPathOpen(true)}>
              <span className="mobile-attachment-act-icon" aria-hidden="true"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round"><path d="M10 14a3.5 3.5 0 0 0 5 0l3-3a3.5 3.5 0 0 0-5-5l-1 1" /><path d="M14 10a3.5 3.5 0 0 0-5 0l-3 3a3.5 3.5 0 0 0 5 5l1-1" /></svg></span>
              <span className="mobile-attachment-act-text"><b>工作区路径</b><small>引用已经在工作区里的文件，如 docs/design.png</small></span>
            </button>
          </div>
          {pathOpen && <form className="mobile-attachment-path" onSubmit={(event) => { event.preventDefault(); void addPath(); }}>
            <input aria-label="附件路径" value={path} disabled={disabled || busy} onChange={(event) => setPath(event.target.value)} placeholder="例如 docs/design.png" autoFocus />
            <button type="submit" disabled={disabled || busy || !path.trim()}>引用</button>
          </form>}
          {attachments.length > 0 && onRemove && <div className="mobile-attachment-chips" role="group" aria-label="已添加的附件">
            {attachments.map((attachment) => <span className="mobile-attachment-chip" key={attachment.path} title={attachment.path}><span>{attachment.path.split("/").pop()}</span><button type="button" disabled={disabled || busy} aria-label={`移除附件 ${attachment.path}`} onClick={() => onRemove(attachment.path)}>×</button></span>)}
          </div>}
          <footer className="mobile-attachment-quota">
            <div className="mobile-attachment-quota-line"><span>已选 {attachments.length} / 8 · 共 {fmtSize(totalBytes)}</span><span>上限 20 MiB</span></div>
            <div className="mobile-attachment-quota-bar" aria-hidden="true"><i style={{ width: `${quotaPct}%` }} /></div>
            <small>手机上传单个 ≤ 256 KiB（超出建议走「工作区路径」引用）；每条消息最多 8 个附件。</small>
          </footer>
        </section>
      </div>}
    </span>;
  }
  return <span className="message-attachment-picker">
    <button type="button" className="composer-icon-btn" title="添加图片或文件附件" aria-label="添加附件" disabled={disabled || busy} onClick={() => setOpen(!open)}><svg className="composer-action-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="m8 12 6-6a3 3 0 0 1 4 4l-8 8a5 5 0 0 1-7-7l8-8" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" /></svg></button>
    <input ref={input} type="file" multiple hidden disabled={disabled || busy} onChange={(event) => { const files = Array.from(event.target.files ?? []); event.target.value = ""; void addFiles(files); }} />
    {open && <span className="message-attachment-menu" role="group" aria-label="添加附件">
      <button type="button" disabled={disabled || busy} onClick={() => input.current?.click()}>{busy ? "上传中…" : "上传图片 / 文件"}</button>
      <label>或填写工作区相对路径<input aria-label="附件路径" disabled={disabled || busy} value={path} onChange={(event) => setPath(event.target.value)} placeholder="例如 docs/design.png" onKeyDown={(event) => { if (event.key === "Enter") { event.preventDefault(); void addPath(); } }} /></label>
      <button type="button" disabled={disabled || busy || !path.trim()} onClick={() => void addPath()}>引用文件</button>
      <small>上传的附件保存在当前工作区，可在文件页管理。</small>
      <small>单个最多 10 MiB，总计 20 MiB；Claude / CodeBuddy 对不超过 5 MiB 的 PNG、JPEG、GIF、WebP 使用图片输入，其他文件通过路径引用。</small>
    </span>}
  </span>;
}
