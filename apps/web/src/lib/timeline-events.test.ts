import assert from "node:assert/strict";
import test from "node:test";
import type { Event } from "./types";
import { createTimelineEventSelector } from "./timeline-events";
import { buildAgentExecutions, buildTimeline, subagentTextIndex } from "./timeline";
import { dropAfterCutoff } from "./conversation-cutoff";

const event = (id: string, type: string, seconds: number, payload: unknown = {}, runId = "r1"): Event =>
  ({ id, type, runId, payload, createdAt: new Date(Date.UTC(2026, 10, 17, 0, 0, seconds)).toISOString() });
const starting = event("starting", "system", 1, { subtype: "session_starting", resume: true });
const agent = event("agent", "assistant", 3, { message: { content: [{ type: "tool_use", id: "agent1", name: "Agent", input: { description: "work" } }] } });

test("不改变可见内容的遥测复用时间线输入，真实事件仍使其失效", () => {
  const select = createTimelineEventSelector();
  const first = select([agent]);
  assert.equal(select([agent, event("u1", "usage.updated", 4)]), first);
  assert.equal(select([agent, event("u2", "usage.updated", 5)]), first);
  assert.equal(select([agent, event("tool", "tool_progress", 5), event("task", "system", 6, { subtype: "task_progress" }),
    event("pulse", "system", 7, { subtype: "status", status: "requesting" })]), first);
  assert.notEqual(select([agent, event("compact", "system", 7, { subtype: "status", status: "requesting", compact_result: "success" })]), first);
  assert.notEqual(select([agent, event("done", "run.completed", 6)]), first);
});

test("遥测结束启动状态时仍更新，后续遥测不再重复计算", () => {
  const select = createTimelineEventSelector();
  const first = select([starting]);
  const usage = event("usage", "usage.updated", 2);
  const ended = select([starting, usage]);
  assert.notEqual(ended, first);
  assert.equal(buildTimeline([], ended).some((item) => item.kind === "system" && item.system.variant === "session"), false);
  assert.equal(select([starting, usage, event("u2", "usage.updated", 3)]), ended);
});

test("投影与完整事件在时间线、Agent 起始时间及子代理索引上保持等价", () => {
  const earlyUsage = event("early", "usage.updated", 0);
  const laterStarting = event("later-start", "system", 6, { subtype: "session_starting" });
  const cases = [
    [earlyUsage], [earlyUsage, agent], [starting, event("u1", "usage.updated", 2)],
    [starting, event("tool", "tool_progress", 2)],
    [event("task", "system", 0, { subtype: "task_progress" }), agent],
    [starting, event("pulse", "system", 2, { subtype: "status", status: "requesting" })],
    [starting, event("u1", "usage.updated", 0)],
    [earlyUsage, starting, agent, event("u2", "usage.updated", 4), laterStarting],
    [earlyUsage, starting, agent, laterStarting, event("u3", "usage.updated", 7), event("u4", "usage.updated", 8)],
    [starting, event("other", "usage.updated", 9, {}, "r2")],
  ];
  for (const events of cases) {
    const selected = createTimelineEventSelector()(events);
    assert.deepEqual(buildTimeline([], selected), buildTimeline([], events));
    assert.deepEqual(buildAgentExecutions(selected), buildAgentExecutions(events));
    assert.deepEqual(subagentTextIndex(selected), subagentTextIndex(events));
  }
});

test("多回合、乱序时间戳及重复启动阶段的投影保持等价", () => {
  let seed = 17;
  const random = (limit: number) => { seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0; return seed % limit; };
  for (let sample = 0; sample < 200; sample++) {
    const select = createTimelineEventSelector();
    const events: Event[] = [];
    for (let i = 0; i < 16; i++) {
      const type = ["usage.updated", "usage.updated", "system", "assistant", "run.completed"][random(5)];
      const payload = type === "system" ? { subtype: "session_starting" } : type === "assistant" ?
        { message: { content: [{ type: "tool_use", id: `agent-${i}`, name: "Agent", input: { description: "work" } }] } } : {};
      events.push(event(`e-${i}`, type, random(12), payload, `r${random(3)}`));
      const selected = select(events);
      assert.deepEqual(buildTimeline([], selected), buildTimeline([], events));
      assert.deepEqual(buildAgentExecutions(selected), buildAgentExecutions(events));
      assert.deepEqual(subagentTextIndex(selected), subagentTextIndex(events));
    }
  }
});

test("翻页补历史、HTTP 重载修订及回退后继续运行时，复用 selector 仍与原始事件等价", () => {
  const select = createTimelineEventSelector();
  const recent = [agent, event("recent-usage", "usage.updated", 5)];
  const history = [event("early-usage", "usage.updated", 0), starting, event("started-usage", "usage.updated", 2), ...recent];
  const revised = history.map((item) => ({ ...item, payload: structuredClone(item.payload) }));
  const revisedAgent = revised.find((item) => item.id === agent.id)!;
  revisedAgent.payload = { message: { content: [{ type: "tool_use", id: "agent1", name: "Agent", input: { description: "revised work" } }] } };
  const rewound = dropAfterCutoff(revised, starting.createdAt);
  const resumed = [...rewound,
    event("r2-start", "system", 10, { subtype: "session_starting" }, "r2"),
    event("r2-usage", "usage.updated", 11, {}, "r2"),
    event("r2-agent", "assistant", 12, { message: { content: [{ type: "tool_use", id: "agent2", name: "Agent", input: { description: "new run" } }] } }, "r2"),
    event("r2-output", "assistant", 13, { parent_tool_use_id: "agent2", message: { content: [{ type: "text", text: "child output" }] } }, "r2"),
    event("r2-finished", "run.completed", 14, {}, "r2"),
  ];
  const snapshots = [recent, history, revised, rewound, resumed, [], [starting]];
  for (const events of snapshots) {
    const before = structuredClone(events);
    Object.freeze(events);
    const selected = select(events);
    assert.deepEqual(buildTimeline([], selected), buildTimeline([], events));
    assert.deepEqual(buildAgentExecutions(selected), buildAgentExecutions(events));
    assert.deepEqual(subagentTextIndex(selected), subagentTextIndex(events));
    assert.deepEqual(events, before, "投影不得修改原始事件");
  }
  const restored = buildTimeline([], select(rewound));
  assert.equal(restored.some((item) => item.kind === "system" && item.system.variant === "session"), true);
});
