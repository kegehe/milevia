// 行为测试：直接对待确认任务域的 Map/Set 逻辑跑用例，覆盖登记、临时 ID 替换、
// 忙碌标记与清空。不再读取 .ts 源码做正则断言。

import assert from "node:assert/strict";
import test from "node:test";
import { isPendingTaskID, type PendingTaskMutation } from "../../lib/task-mutations";
import {
  clearPendingTaskMap,
  dropPendingTaskFromMap,
  notePendingCommandInMap,
  resolvePendingCreateInMap,
  trackPendingTaskInMap,
  withTaskBusy,
} from "./use-mobile-pending-tasks";

const optimisticID = "pending-task-abc";

function createMutation(overrides: Partial<PendingTaskMutation> = {}): PendingTaskMutation {
  return {
    commandId: "",
    kind: "create",
    projectId: "project-1",
    taskId: optimisticID,
    task: {
      id: optimisticID,
      title: "新任务",
      description: "描述",
      priority: "medium",
      status: "todo",
      updatedAt: "2026-12-13T00:00:00.000Z",
    },
    ...overrides,
  };
}

test("tracks mutations by task id and lets a later mutation replace the earlier one", () => {
  const pending = new Map<string, PendingTaskMutation>();
  trackPendingTaskInMap(pending, createMutation());
  assert.equal(pending.get(optimisticID)?.kind, "create");

  const update = createMutation({ kind: "update", patch: { title: "改过" } });
  trackPendingTaskInMap(pending, update);
  assert.equal(pending.size, 1);
  assert.deepEqual(pending.get(optimisticID)?.patch, { title: "改过" });
});

test("attaches a command id only to an existing mutation", () => {
  const pending = new Map<string, PendingTaskMutation>();
  trackPendingTaskInMap(pending, createMutation());

  notePendingCommandInMap(pending, optimisticID, "command-1");
  assert.equal(pending.get(optimisticID)?.commandId, "command-1");

  notePendingCommandInMap(pending, optimisticID, "");
  assert.equal(pending.get(optimisticID)?.commandId, "command-1", "空命令号不应覆盖已有值");

  notePendingCommandInMap(pending, "missing", "command-2");
  assert.equal(pending.has("missing"), false);
});

test("replaces a pending create id with the real id and carries the command id", () => {
  const pending = new Map<string, PendingTaskMutation>();
  trackPendingTaskInMap(pending, createMutation());

  const resolved = resolvePendingCreateInMap(pending, optimisticID, "task-real-1", "command-9");

  assert.deepEqual(resolved, { taskID: "task-real-1", replacedFrom: optimisticID });
  assert.equal(pending.has(optimisticID), false);
  const mutation = pending.get("task-real-1");
  assert.equal(mutation?.taskId, "task-real-1");
  assert.equal(mutation?.task?.id, "task-real-1");
  assert.equal(mutation?.commandId, "command-9");
  assert.equal(isPendingTaskID(mutation?.task?.id || ""), false);
});

test("keeps the pending id when there is nothing to resolve", () => {
  const missing = new Map<string, PendingTaskMutation>();
  assert.deepEqual(resolvePendingCreateInMap(missing, optimisticID, "task-real-1", "c"), {
    taskID: optimisticID,
    replacedFrom: null,
  });
  assert.equal(missing.size, 0);

  const sameID = new Map<string, PendingTaskMutation>();
  trackPendingTaskInMap(sameID, createMutation());
  assert.deepEqual(resolvePendingCreateInMap(sameID, optimisticID, optimisticID, "c"), {
    taskID: optimisticID,
    replacedFrom: null,
  });
  assert.equal(sameID.has(optimisticID), true);
});

test("does not fabricate a real id for non-create mutations", () => {
  const pending = new Map<string, PendingTaskMutation>();
  trackPendingTaskInMap(pending, createMutation({ kind: "update", patch: { title: "改过" } }));

  assert.deepEqual(resolvePendingCreateInMap(pending, optimisticID, "task-real-1", "c"), {
    taskID: optimisticID,
    replacedFrom: null,
  });
  assert.deepEqual(pending.get(optimisticID)?.patch, { title: "改过" });
});

test("drop and clear report whether anything changed", () => {
  const pending = new Map<string, PendingTaskMutation>();
  trackPendingTaskInMap(pending, createMutation());

  assert.equal(dropPendingTaskFromMap(pending, "missing"), false);
  assert.equal(dropPendingTaskFromMap(pending, optimisticID), true);
  assert.equal(pending.size, 0);

  assert.equal(clearPendingTaskMap(pending), false);
  trackPendingTaskInMap(pending, createMutation());
  assert.equal(clearPendingTaskMap(pending), true);
  assert.equal(pending.size, 0);
});

test("busy set updates are immutable and idempotent", () => {
  const idle = new Set<string>();

  const busy = withTaskBusy(idle, "task-1", true);
  assert.deepEqual([...busy], ["task-1"]);
  assert.deepEqual([...idle], [], "原集合不应被修改");

  const again = withTaskBusy(busy, "task-1", true);
  assert.deepEqual([...again], ["task-1"]);

  const cleared = withTaskBusy(again, "task-1", false);
  assert.deepEqual([...cleared], []);
  assert.deepEqual([...again], ["task-1"]);
});
