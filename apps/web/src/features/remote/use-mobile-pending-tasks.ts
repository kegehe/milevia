import { useCallback, useRef, useState } from "react";
import { withResolvedCreateID, type PendingTaskMutation } from "../../lib/task-mutations";

// 待确认任务域的纯逻辑。每条规则错了的表现都是卡片状态错乱（临时 id 不换、
// 忙碌标记不落、清空后旧命令还挂在新实例上），因此这里不靠读源码断言，
// 而是直接对 Map/Set 做行为用例。
export function trackPendingTaskInMap(pending: Map<string, PendingTaskMutation>, mutation: PendingTaskMutation) {
  pending.set(mutation.taskId, mutation);
}

export function notePendingCommandInMap(pending: Map<string, PendingTaskMutation>, taskID: string, commandId: string) {
  const mutation = pending.get(taskID);
  if (mutation && commandId) pending.set(taskID, { ...mutation, commandId });
}

export function resolvePendingCreateInMap(
  pending: Map<string, PendingTaskMutation>,
  pendingID: string,
  realID: string,
  commandId: string,
): { taskID: string; replacedFrom: string | null } {
  const mutation = pending.get(pendingID);
  if (!mutation || realID === pendingID) return { taskID: pendingID, replacedFrom: null };
  const resolved = { ...withResolvedCreateID(mutation, realID), commandId };
  if (resolved.taskId === pendingID) return { taskID: pendingID, replacedFrom: null };
  pending.delete(pendingID);
  pending.set(resolved.taskId, resolved);
  return { taskID: resolved.taskId, replacedFrom: pendingID };
}

export function dropPendingTaskFromMap(pending: Map<string, PendingTaskMutation>, taskID: string) {
  return pending.delete(taskID);
}

export function clearPendingTaskMap(pending: Map<string, PendingTaskMutation>) {
  const changed = pending.size > 0;
  pending.clear();
  return changed;
}

export function withTaskBusy(current: Set<string>, taskID: string, busy: boolean) {
  const next = new Set(current);
  if (busy) next.add(taskID);
  else next.delete(taskID);
  return next;
}

export function useMobilePendingTasks() {
  const pendingTaskRef = useRef(new Map<string, PendingTaskMutation>());
  const [pendingTaskRevision, setPendingTaskRevision] = useState(0);
  const [pendingTaskBusy, setPendingTaskBusy] = useState<Set<string>>(() => new Set());
  const markPendingTasksChanged = useCallback(() => setPendingTaskRevision((current) => current + 1), []);
  const setTaskBusy = useCallback((taskID: string, busy: boolean) => {
    setPendingTaskBusy((current) => withTaskBusy(current, taskID, busy));
  }, []);
  const trackPendingTask = useCallback((mutation: PendingTaskMutation) => {
    trackPendingTaskInMap(pendingTaskRef.current, mutation);
    markPendingTasksChanged();
  }, [markPendingTasksChanged]);
  const notePendingCommand = useCallback((taskID: string, commandId: string) => {
    notePendingCommandInMap(pendingTaskRef.current, taskID, commandId);
  }, []);
  const resolvePendingCreate = useCallback((pendingID: string, realID: string, commandId: string) => {
    const resolved = resolvePendingCreateInMap(pendingTaskRef.current, pendingID, realID, commandId);
    if (resolved.replacedFrom === null) return resolved.taskID;
    setTaskBusy(resolved.replacedFrom, false);
    setTaskBusy(resolved.taskID, true);
    markPendingTasksChanged();
    return resolved.taskID;
  }, [markPendingTasksChanged, setTaskBusy]);
  const dropPendingTask = useCallback((taskID: string) => {
    if (dropPendingTaskFromMap(pendingTaskRef.current, taskID)) markPendingTasksChanged();
  }, [markPendingTasksChanged]);
  const clearPendingTasks = useCallback(() => {
    const changed = clearPendingTaskMap(pendingTaskRef.current);
    setPendingTaskBusy(new Set());
    if (changed) markPendingTasksChanged();
  }, [markPendingTasksChanged]);
  return { pendingTaskRef, pendingTaskRevision, pendingTaskBusy, setPendingTaskBusy, markPendingTasksChanged, setTaskBusy, trackPendingTask, notePendingCommand, resolvePendingCreate, dropPendingTask, clearPendingTasks };
}
