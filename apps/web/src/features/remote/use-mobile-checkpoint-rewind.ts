import { useCallback, useEffect, useRef, useState } from "react";
import { CloudRequestRejected } from "./mobile-command-retry";
import { INSTANCE_OFFLINE_CODE, type MobileRpcReply, type MobileRpcTransport } from "./mobile-rpc";

const receiptPollMs = 2_500;
const receiptRPCTimeoutMs = 10_000;
// 接受响应可能丢失。电脑尚未登记这条请求时，先给中继留足送达时间。
const missingReceiptGraceMs = 90_000;

type PendingRewind = { requestId: string; startedAt: number };
type RewindTracking = { scope: string; controller: AbortController; pending?: PendingRewind };
type RewindReceipt = { requestId: string; status: number; code?: string; error?: string };
type RewindResult = { error?: string; refresh: boolean; refreshCheckpoints?: boolean };

function readPending(scope: string): PendingRewind | undefined {
  try {
    const value = JSON.parse(localStorage.getItem(scope) || "null") as Partial<PendingRewind> | null;
    if (typeof value?.requestId === "string" && /^[A-Za-z0-9-]{1,80}$/.test(value.requestId) &&
      typeof value.startedAt === "number" && Number.isFinite(value.startedAt)) {
      return { requestId: value.requestId, startedAt: value.startedAt };
    }
  } catch { /* 本地存储不可用时仍可跟踪当前页面。 */ }
}

function receiptFrom(reply: MobileRpcReply, pending: PendingRewind): RewindReceipt | undefined {
  if (!reply.ok || !reply.data || typeof reply.data !== "object") return;
  const receipt = reply.data as Partial<RewindReceipt>;
  if (receipt.requestId === pending.requestId && typeof receipt.status === "number" &&
    (receipt.status === 0 || (Number.isInteger(receipt.status) && receipt.status >= 200 && receipt.status <= 599))) {
    return { requestId: pending.requestId, status: receipt.status, code: receipt.code, error: receipt.error };
  }
}

function waitForPoll(signal: AbortSignal, delay: number): Promise<void> {
  return new Promise((resolve) => {
    if (signal.aborted) { resolve(); return; }
    const finish = () => {
      clearTimeout(timer);
      signal.removeEventListener("abort", finish);
      resolve();
    };
    const timer = setTimeout(finish, delay);
    signal.addEventListener("abort", finish, { once: true });
  });
}

export function useMobileCheckpointRewind(scope: string, request: MobileRpcTransport, onFinish: (result: RewindResult) => void) {
  const latest = useRef({ scope, request, onFinish });
  latest.current = { scope, request, onFinish };
  const trackingRef = useRef<RewindTracking | null>(null);
  const memory = useRef(new Map<string, PendingRewind>());
  const [waitingScope, setWaitingScope] = useState("");

  const isCurrent = useCallback((tracking: RewindTracking) => !tracking.controller.signal.aborted &&
    trackingRef.current === tracking && latest.current.scope === tracking.scope, []);

  const finish = useCallback((tracking: RewindTracking, result: RewindResult) => {
    if (!isCurrent(tracking)) return;
    memory.current.delete(tracking.scope);
    try {
      if (readPending(tracking.scope)?.requestId === tracking.pending?.requestId) localStorage.removeItem(tracking.scope);
    } catch { /* 已清除内存回执。 */ }
    tracking.pending = undefined;
    setWaitingScope("");
    latest.current.onFinish(result);
  }, [isCurrent]);

  const finishReceipt = useCallback((tracking: RewindTracking, receipt: RewindReceipt | undefined) => {
    if (!receipt?.status) return false;
    const ok = receipt.status < 300;
    finish(tracking, {
      error: ok ? undefined : receipt.error || "回退失败",
      refresh: ok || receipt.code === "checkpoint_code_restore_incomplete" || receipt.code === "checkpoint_rewind_interrupted",
      refreshCheckpoints: receipt.code === "checkpoint_workspace_unavailable",
    });
    return true;
  }, [finish]);

  const poll = useCallback(async (tracking: RewindTracking, pending: PendingRewind) => {
    const { signal } = tracking.controller;
    let delay = receiptPollMs;
    while (isCurrent(tracking)) {
      await waitForPoll(signal, delay);
      if (!isCurrent(tracking)) return;
      try {
        const reply = await latest.current.request("conversation.rewind.status", { requestId: pending.requestId }, receiptRPCTimeoutMs, signal);
        if (!isCurrent(tracking) || finishReceipt(tracking, receiptFrom(reply, pending))) return;
        const missing = !reply.ok && reply.code === "checkpoint_rewind_not_found";
        if (missing && Date.now() - pending.startedAt >= missingReceiptGraceMs) {
          finish(tracking, { error: "电脑端未找到回退回执。请核对会话和工作区后再决定是否重试。", refresh: true });
          return;
        }
        delay = reply.ok || missing ? receiptPollMs : Math.min(delay * 2, 15_000);
      } catch {
        delay = Math.min(delay * 2, 15_000);
      }
    }
  }, [finish, finishReceipt, isCurrent]);

  useEffect(() => {
    if (!scope) return;
    const pending = memory.current.get(scope) || readPending(scope);
    const tracking = { scope, controller: new AbortController(), pending };
    trackingRef.current = tracking;
    setWaitingScope(pending ? scope : "");
    if (pending) void poll(tracking, pending);
    return () => tracking.controller.abort();
  }, [scope, poll]);

  function start(checkpointId: string, mode: string, requestId: string): boolean {
    const tracking = trackingRef.current;
    if (!tracking || !isCurrent(tracking) || tracking.pending) return false;
    const saved = readPending(tracking.scope);
    if (saved) {
      tracking.pending = saved;
      setWaitingScope(tracking.scope);
      void poll(tracking, saved);
      return true;
    }
    const pending = { requestId, startedAt: Date.now() };
    tracking.pending = pending;
    memory.current.set(tracking.scope, pending);
    try { localStorage.setItem(tracking.scope, JSON.stringify(pending)); } catch { /* 已保留内存回执。 */ }
    setWaitingScope(tracking.scope);

    const { signal } = tracking.controller;
    void (async () => {
      try {
        const reply = await request("conversation.rewind.start", { checkpointId, mode, requestId }, receiptRPCTimeoutMs, signal);
        if (!isCurrent(tracking) || finishReceipt(tracking, receiptFrom(reply, pending))) return;
        if (!reply.ok && reply.status >= 400 && reply.status < 500 && reply.status !== 408 && reply.code !== INSTANCE_OFFLINE_CODE) {
          const error = reply.status === 400 && reply.error === "不支持的远程操作"
            ? "当前电脑端不支持回退结果查询，请更新电脑端后重试。"
            : reply.error || "电脑端拒绝了回退请求";
          finish(tracking, { error, refresh: false });
          return;
        }
      } catch (cause) {
        if (cause instanceof CloudRequestRejected) {
          finish(tracking, { error: cause.message, refresh: false });
          return;
        }
      }
      void poll(tracking, pending);
    })();
    return true;
  }

  return { start, waiting: Boolean(scope && waitingScope === scope) };
}
