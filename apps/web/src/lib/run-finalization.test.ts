import assert from "node:assert/strict";
import test from "node:test";
import { checkpointFinalizationStage, latestActiveStage } from "./run-indicator";
import { isFinishedRunEvent, reconcileActiveRun } from "./conversation-run-state";
import type { Event } from "./types";
import { buildAgentExecutions, buildTimeline } from "./timeline";

const saving: Event = {
  id: "saving", runId: "run-1", type: "run.finalizing",
  payload: { phase: "checkpoint" }, createdAt: "2026-11-14T02:00:00Z",
};

test("快照等待是独立阶段，不能冒充执行中或提前结束回合", () => {
  assert.equal(isFinishedRunEvent(saving.type), false);
  const stage = latestActiveStage([saving], "run-1");
  assert.equal(stage?.title, "执行已完成，正在保存回退快照");
  assert.equal(stage?.metadata?.phase, "checkpoint");
  assert.equal(checkpointFinalizationStage([saving], "other"), null);
  assert.equal(reconcileActiveRun("run-1", "run-1", "run-1", new Set()), "run-1");
});

test("重连乱序回放时终态优先，不能重新显示保存中", () => {
  for (const type of ["run.completed", "run.failed", "run.stopped"]) {
    const terminal = { ...saving, id: type, type, createdAt: "2026-11-14T02:01:00Z" };
    assert.equal(checkpointFinalizationStage([terminal, saving], "run-1"), null);
    assert.equal(checkpointFinalizationStage([saving, terminal], "run-1"), null);
  }
});

test("快照收尾覆盖此前尚未清除的 CLI 阶段，保留真实开始时间", () => {
  const compact = { ...saving, id: "compact", type: "system", payload: { subtype: "status", status: "compacting" }, createdAt: "2026-11-14T01:59:00Z" };
  const stage = latestActiveStage([saving, compact], "run-1");
  assert.equal(stage?.id, "saving");
  assert.equal(stage?.createdAt, saving.createdAt);
  assert.equal(checkpointFinalizationStage([saving], ""), null);
});

test("迟到的快照阶段不能覆盖工具和子代理的终态", () => {
  const assistant: Event = { ...saving, id: "tools", type: "assistant", payload: {
    message: { content: [
      { type: "tool_use", id: "agent", name: "Agent", input: { description: "inspect" } },
      { type: "tool_use", id: "shell", name: "Bash", input: { command: "echo test" } },
    ] },
  } };
  const completed = { ...saving, id: "done", type: "run.completed" };
  for (const events of [[assistant, saving, completed], [assistant, completed, saving]]) {
    const tools = buildTimeline([], events).filter((item) => item.kind === "tool");
    assert.equal(tools.length, 1);
    assert.equal(tools[0].action.runStatus, "completed");
    const execution = buildAgentExecutions(events)[0];
    assert.equal(execution.status, "completed");
    assert.equal(execution.agents[0].status, "unresolved");
  }
});
