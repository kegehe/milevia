const finishedRunStatuses = new Set(["completed", "failed", "stopped", "interrupted", "cancelled"]);

export function runStatusIsFinished(status: string): boolean {
  return finishedRunStatuses.has(status);
}

export function isFinishedRunEvent(type: string): boolean {
  return type.startsWith("run.") && runStatusIsFinished(type.slice(4));
}

// HTTP 是请求时刻的快照；等待期间已发生的启动/结束事件优先，不能被旧响应覆盖。
export function reconcileActiveRun(
  current: string,
  runAtRequest: string,
  snapshot: string | null,
  finishedRuns: ReadonlySet<string>,
  requestOrder?: { version: number; latestVersion: number },
): string {
  if (requestOrder && requestOrder.version !== requestOrder.latestVersion) return current;
  if (current !== runAtRequest) return current;
  return snapshot && !finishedRuns.has(snapshot) ? snapshot : "";
}
