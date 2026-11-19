import { useEffect, useRef, useState, type Ref } from "react";
import { FileIcon } from "./FileIcon";
import { canMoveTo, isPathAtOrBelow, type FileMoveSource } from "./file-move";
import { getDirPath, type FileEntry } from "./file-model";

interface FileMoveDialogProps {
  dialogRef: Ref<HTMLElement>;
  sources: FileMoveSource[];
  workspaceId: string;
  disabled: boolean;
  loadDirectories: (path: string, signal: AbortSignal) => Promise<FileEntry[]>;
  onClose: () => void;
  onMove: (sources: FileMoveSource[], target: FileMoveSource) => void;
}

export function FileMoveDialog({ dialogRef, sources, workspaceId, disabled, loadDirectories, onClose, onMove }: FileMoveDialogProps) {
  const [path, setPath] = useState("");
  const [attempt, setAttempt] = useState(0);
  const [listing, setListing] = useState<{ path: string; directories?: FileEntry[]; error?: string }>();
  const pathRef = useRef<HTMLSpanElement>(null);
  const navigated = useRef(false);
  const current = listing?.path === path ? listing : undefined;
  const target = { path, workspaceId, isDir: true };

  useEffect(() => {
    const controller = new AbortController();
    void loadDirectories(path, controller.signal).then((directories) => {
      if (!controller.signal.aborted) setListing({ path, directories });
    }, (error: unknown) => {
      if (!controller.signal.aborted) setListing({ path, error: error instanceof Error ? error.message : "无法加载目录" });
    });
    return () => controller.abort();
  }, [path, loadDirectories, attempt]);

  function navigate(nextPath: string) {
    navigated.current = true;
    setListing(undefined);
    setPath(nextPath);
  }

  useEffect(() => {
    if (navigated.current) pathRef.current?.focus();
  }, [path]);

  return (
    <div className="files-dialog-backdrop" onClick={onClose}>
      <section ref={dialogRef} className="files-dialog files-move-dialog" role="dialog" aria-modal="true"
        aria-labelledby="files-move-title" onClick={(event) => event.stopPropagation()}>
        <header>
          <h3 id="files-move-title">移动 {sources.length} 项</h3>
          <button type="button" className="files-dialog-close" aria-label="关闭" onClick={onClose}>×</button>
        </header>
        <div className="files-move-directory">
          <button type="button" disabled={!path} onClick={() => navigate(getDirPath(path))}>返回上一级</button>
          <span ref={pathRef} tabIndex={-1} title={path}>{path || "项目根目录"}</span>
        </div>
        <div className="files-move-directories" aria-label="目标目录" aria-busy={!current}>
          {!current && <p role="status">正在加载目录…</p>}
          {current?.error && <p role="alert">{current.error} <button type="button" onClick={() => {
            setListing(undefined);
            setAttempt((value) => value + 1);
          }}>重试</button></p>}
          {current?.directories?.length === 0 && <p>没有子目录</p>}
          {current?.directories?.map((directory) => (
            <button key={directory.path} type="button" disabled={directory.unreadable || sources.some((source) =>
              source.isDir && isPathAtOrBelow(directory.path, source.path))} onClick={() => navigate(directory.path)}>
              <FileIcon iconKey="folder" size={16} />
              {directory.name}
            </button>
          ))}
        </div>
        <div className="files-dialog-actions">
          <button type="button" data-autofocus onClick={onClose}>取消</button>
          <button type="button" className="primary" disabled={disabled || !current?.directories || !canMoveTo(sources, target)}
            onClick={() => onMove(sources, target)}>移动到此处</button>
        </div>
      </section>
    </div>
  );
}
