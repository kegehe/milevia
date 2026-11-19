import { useSyncExternalStore } from "react";
import { Channel, invoke } from "@tauri-apps/api/core";
import { toast } from "sonner";

export interface DownloadSelection {
  path: string;
  name: string;
  isDir: boolean;
  workspaceId: string;
}

interface DownloadProgress {
  stage: "preparing" | "selecting" | "transferring";
  received: number;
  total: number;
  completedFiles: number;
  totalFiles: number;
}

type Transfer = Omit<DownloadProgress, "stage"> & {
  jobId: string;
  stage: DownloadProgress["stage"] | "starting";
  name: string;
  cancelling?: boolean;
};

// The native job and gesture outlive the files route.
let activeTransfer: Transfer | null = null;
let outgoingGesture: symbol | null = null;
const listeners = new Set<() => void>();

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

function publishTransfer(transfer: Transfer | null) {
  activeTransfer = transfer;
  for (const listener of listeners) listener();
}

function getTransfer() {
  return activeTransfer;
}

function isDraggingOut() {
  return outgoingGesture !== null;
}

export function useProjectDownload(projectId: string, conversationId?: string) {
  const transfer = useSyncExternalStore(subscribe, getTransfer, () => null);
  const request = ({ path, workspaceId, isDir }: DownloadSelection) => ({
    projectId, conversationId, workspaceId, isDir, path,
  });

  async function download(selection: DownloadSelection) {
    if (activeTransfer) {
      toast.info("请等待当前下载完成。");
      return;
    }
    const jobId = crypto.randomUUID();
    const name = selection.name;
    publishTransfer({ jobId, name, stage: "starting", received: 0, total: 0, completedFiles: 0, totalFiles: 0 });
    try {
      const progress = new Channel<DownloadProgress>((value) => {
        if (activeTransfer?.jobId === jobId) {
          publishTransfer({ ...value, jobId, name, cancelling: activeTransfer.cancelling });
        }
      });
      const result: { files: number; skipped: number } | null = await invoke("download_project_entry", {
        request: request(selection), jobId, progress,
      });
      if (result) {
        const count = selection.isDir ? " · " + result.files + " 个文件" : "";
        const skipped = result.skipped ? "，已跳过 " + result.skipped + " 个链接或特殊条目" : "";
        toast.success(
          selection.isDir ? "文件夹已下载" : "文件已下载",
          { description: name + count + skipped },
        );
      }
    } catch (reason) {
      if (reason === "下载已取消。") toast.info("下载已取消");
      else toast.error("下载失败", { description: String(reason) });
    } finally {
      if (getTransfer()?.jobId === jobId) publishTransfer(null);
    }
  }

  async function cancel() {
    const current = activeTransfer;
    if (!current || current.cancelling || (current.stage !== "preparing" && current.stage !== "transferring")) return;
    const { jobId } = current;
    publishTransfer({ ...current, cancelling: true });
    try {
      await invoke("cancel_project_download", { jobId });
    } catch (reason) {
      if (activeTransfer?.jobId === jobId) publishTransfer({ ...activeTransfer, cancelling: false });
      toast.error("无法取消下载", { description: String(reason) });
    }
  }

  async function drag(selection: DownloadSelection) {
    if (isDraggingOut()) return;
    const gesture = Symbol();
    outgoingGesture = gesture;
    const endGesture = () => {
      if (outgoingGesture === gesture) outgoingGesture = null;
    };
    try {
      const gestureEnded = new Channel<null>(endGesture);
      await invoke("drag_project_entry", { request: request(selection), gestureEnded });
    } catch (reason) {
      toast.error("拖出下载失败", { description: String(reason) });
    } finally {
      endGesture();
    }
  }

  return { transfer, download, cancel, drag, isDraggingOut };
}
