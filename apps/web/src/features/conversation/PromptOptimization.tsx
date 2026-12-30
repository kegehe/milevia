import { useLayoutEffect, useRef, useState } from "react";
import "./prompt-optimization.css";

const promptOptimizationLimit = 12_000;

function validPrompt(value: string) {
  return Boolean(value) && !value.startsWith("/") && Array.from(value).length <= promptOptimizationLimit;
}

type OptimizationStatus =
  | { kind: "pending" }
  | { kind: "message" | "error"; text: string };

export function usePromptOptimization({ scope, draft, readDraft, writeDraft, request }: {
  scope: string;
  draft: string;
  readDraft: () => string;
  writeDraft: (value: string) => void;
  request: (text: string, signal: AbortSignal) => Promise<unknown>;
}) {
  const [status, setStatus] = useState<OptimizationStatus | null>(null);
  const [applied, setApplied] = useState<{ original: string; optimized: string } | null>(null);
  const active = useRef<AbortController | null>(null);
  const draftVersion = useRef(0);
  const composing = useRef(false);

  function startComposition() {
    composing.current = true;
    draftVersion.current += 1;
  }

  function endComposition() {
    composing.current = false;
  }

  function dismiss() {
    active.current?.abort();
    active.current = null;
    setStatus(null);
  }

  useLayoutEffect(() => {
    setStatus(null);
    setApplied(null);
    return () => {
      active.current?.abort();
      active.current = null;
      composing.current = false;
    };
  }, [scope]);

  useLayoutEffect(() => {
    draftVersion.current += 1;
    setApplied((previous) => previous?.optimized === draft ? previous : null);
  }, [draft]);

  async function optimize() {
    const original = readDraft();
    const input = original.trim();
    if (active.current || composing.current || !scope || !validPrompt(input)) return;
    const version = draftVersion.current;
    const controller = new AbortController();
    active.current = controller;
    setStatus({ kind: "pending" });
    try {
      const result = await request(input, controller.signal);
      if (controller.signal.aborted) return;
      if (draftVersion.current !== version || readDraft() !== original) {
        setStatus({ kind: "message", text: "草稿已修改，可以重新优化。" });
        return;
      }
      const optimized = typeof result === "string" ? result.replace(/\r\n?/g, "\n").trim() : "";
      if (!validPrompt(optimized)) throw new Error("AI 没有返回可用的提示词，请重试。");
      if (optimized === input.replace(/\r\n?/g, "\n")) {
        setStatus({ kind: "message", text: "当前提示词已经清楚。" });
        return;
      }
      writeDraft(optimized);
      setApplied({ original, optimized });
      setStatus(null);
    } catch (cause) {
      if (!controller.signal.aborted) {
        setStatus({ kind: "error", text: cause instanceof Error ? cause.message : "提示词优化失败。" });
      }
    } finally {
      if (active.current === controller) active.current = null;
    }
  }

  function undo() {
    if (!applied || active.current || composing.current || readDraft() !== applied.optimized) return;
    writeDraft(applied.original);
    setApplied(null);
    setStatus(null);
  }

  const input = draft.trim();
  const disabledReason = !input ? "请输入要优化的提示词" : input.startsWith("/") ? "斜杠命令无需优化" : !validPrompt(input) ? "提示词最多支持 12000 个字符" : "";
  return {
    optimize, undo, dismiss, startComposition, endComposition, disabledReason, status,
    canUndo: Boolean(applied && applied.optimized === draft && status?.kind !== "pending"),
    pending: status?.kind === "pending",
    available: Boolean(scope) && !disabledReason,
  };
}

type PromptOptimization = ReturnType<typeof usePromptOptimization>;

export function PromptOptimizationButton({ optimization, className, disabled }: { optimization: PromptOptimization; className: string; disabled?: boolean }) {
  const label = optimization.pending ? "正在优化提示词" : "优化提示词";
  return <button className={className} type="button" title={optimization.pending ? label : optimization.disabledReason || label} aria-label={label} aria-busy={optimization.pending || undefined} disabled={disabled || optimization.pending || !optimization.available} onClick={() => void optimization.optimize()}>
    <svg className="prompt-optimization-icon" viewBox="0 0 24 24" aria-hidden="true">
      <path d="m10 4 1.8 5.2L17 11l-5.2 1.8L10 18l-1.8-5.2L3 11l5.2-1.8L10 4ZM19 3v4m-2-2h4m-3 10v5m-2.5-2.5h5" />
    </svg>
  </button>;
}

export function PromptOptimizationNotice({ optimization, cancelLabel = "取消优化" }: { optimization: PromptOptimization; cancelLabel?: string }) {
  const { status, canUndo, undo, dismiss } = optimization;
  if (!status && !canUndo) return null;
  const text = status?.kind === "pending" ? "正在优化提示词…" : status?.text || "已优化提示词";
  return <div className="prompt-optimization-notice" data-error={status?.kind === "error" || undefined}>
    <span role={status?.kind === "error" ? "alert" : "status"}>{text}</span>
    <div className="prompt-optimization-actions">
      {canUndo && <button type="button" onClick={undo}>恢复原文</button>}
      {status?.kind === "pending" && <button type="button" onClick={dismiss}>{cancelLabel}</button>}
      {status && status.kind !== "pending" && <button type="button" onClick={dismiss} aria-label="关闭提示词优化通知">关闭</button>}
    </div>
  </div>;
}
