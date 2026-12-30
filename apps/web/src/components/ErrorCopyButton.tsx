import { useEffect, useRef, useState } from "react";
import { copyToClipboard } from "../lib/clipboard";

type ErrorContent = { detail: string; rawOutput?: string };
type CopyResult = ErrorContent & { copied: boolean };

export function ErrorCopyButton({ detail, rawOutput }: ErrorContent) {
  const copying = useRef(false);
  const [result, setResult] = useState<CopyResult | null>(null);

  useEffect(() => {
    if (!result) return;
    const timer = window.setTimeout(() => setResult(null), 1600);
    return () => window.clearTimeout(timer);
  }, [result]);

  async function copyError() {
    if (copying.current) return;
    copying.current = true;
    setResult(null);
    const content = rawOutput && detail !== rawOutput
      ? `${detail}\n\nCLI 原始输出：\n${rawOutput}`
      : detail;
    const copied = await copyToClipboard(content);
    copying.current = false;
    setResult({ detail, rawOutput, copied });
  }

  // 同一轮的 stderr 会继续追加，旧结果只对点击时的内容有效。
  const feedback = result?.detail === detail && result.rawOutput === rawOutput ? result : null;
  const label = feedback ? (feedback.copied ? "复制成功" : "复制失败") : "复制错误";
  const hint = rawOutput ? "复制错误详情和 CLI 原始输出" : "复制错误详情";
  return (
    <button type="button" className="secondary error-copy" onClick={copyError}
      title={feedback?.copied === false ? "复制失败，请检查剪贴板权限" : hint}>
      <span aria-live="polite">{label}</span>
    </button>
  );
}
