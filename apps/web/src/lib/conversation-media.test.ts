import assert from "node:assert/strict";
import test from "node:test";
import { mediaParts, messageHTML, readRemoteMedia } from "./conversation-media";
import { buildAgentExecutions, buildTimeline, eventMessageParts } from "./timeline";
import { mergeReloadMessages } from "./utils";
import type { ContentPart, Event, Message } from "./types";

const part: ContentPart = { type: "image", artifact: { id: "image", source: "inline", mimeType: "image/png", filename: "image.png" } };
const createdAt = "2026-12-29T01:00:00Z";
const message: Message = { id: "m", runId: "r", role: "assistant", content: "", createdAt, parts: [{ ...part, toolUseId: "shot" }] };

test("单个图片对象或字符串内容不会打断时间线回放", () => {
  const frame = (content: unknown): Event => ({ id: "e", runId: "r", type: "assistant", createdAt, payload: { message: { content } } });
  assert.equal(buildTimeline([message], [frame({ type: "image", data: "[REDACTED_IMAGE]" })])[0].kind, "message");
  assert.deepEqual(eventMessageParts(frame("![图](out.png)")), [{ type: "text", text: "![图](out.png)" }]);
  assert.deepEqual(eventMessageParts(frame({ type: "text", text: "结果" })), [{ type: "text", text: "结果" }]);
});

test("Codex 的 MCP 失败结果不能显示成已完成", () => {
  for (const item of [{ result: { isError: true, content: [{ type: "text", text: "render failed" }] } }, { error: { message: "render failed" } }]) {
    const [tool] = buildTimeline([], [{ id: "e", runId: "r", type: "item.completed", createdAt, payload: { item: { id: "mcp1", type: "mcp_tool_call", ...item } } }]);
    assert.ok(tool.kind === "tool" && tool.action.output?.isError);
  }
});

test("媒体消息可以单独回放，工具事件到齐后只在对应卡片展示一次", () => {
  assert.equal(buildTimeline([message], [])[0].kind, "message");
  const events: Event[] = [
    { id: "a", runId: "r", type: "assistant", createdAt, payload: { message: { content: [{ type: "tool_use", name: "screenshot", id: "shot" }] } } },
    { id: "b", runId: "r", type: "user", createdAt, payload: { message: { content: [{ type: "tool_result", tool_use_id: "shot", content: [{ type: "image", data: "[REDACTED_IMAGE]" }, { type: "text", text: "完成" }] }] } } },
  ];
  const timeline = buildTimeline([message], events);
  assert.equal(timeline.length, 1);
  const tool = timeline[0];
  assert.ok(tool.kind === "tool" && tool.action.output);
  assert.equal(tool.action.output.parts?.[0].messageId, message.id);
  assert.equal(tool.action.output.content, "完成");
  assert.equal(buildTimeline([{ ...message, runId: "different" }], events).length, 2);
});

test("子代理媒体只归入本轮子代理过程", () => {
  const events: Event[] = [{ id: "agent", runId: "r", type: "assistant", createdAt, payload: { message: { content: [{ type: "tool_use", name: "Agent", id: "sub" }] } } }];
  const child = { ...message, parentToolUseId: "sub" };
  const logs = buildAgentExecutions(events, [child, { ...child, runId: "other" }])[0].agents[0].logs;
  assert.equal(logs.length, 1);
  assert.equal(logs[0].parts?.[0].artifact.id, "image");
  const runs = buildAgentExecutions([...events, { ...events[0], id: "other-agent", runId: "other" }], [child, { ...child, id: "other-media", runId: "other" }]);
  assert.equal(runs.length, 2);
  for (const run of runs) {
    assert.deepEqual(run.agents[0].logs.map((log) => log.id), [run.runId === "r" ? "m" : "other-media"]);
  }
});

test("Markdown 示例里的 HTML 不生成预览，外层 HTML 允许更长的结束围栏", () => {
  assert.deepEqual(messageHTML("````markdown\n```html\n<div>示例</div>\n```\n````"), []);
  assert.deepEqual(messageHTML("~~~html\n<div>结果</div>\n~~~~"), ["<div>结果</div>\n"]);
});

test("Codex 不同轮次重用 item id 时媒体归属正确", () => {
  const timeline = buildTimeline([message], ["r", "other"].map((runId) => ({
    id: runId, type: "item.completed", runId, createdAt,
    payload: { item: { id: "shot", type: "mcp_tool_call", tool: "capture", server: "browser", result: { content: [{ type: "image" }] } } },
  })));
  assert.equal(timeline.length, 2);
  for (const item of timeline) {
    assert.ok(item.kind === "tool");
    assert.equal(item.action.output?.parts?.length, item.action.runId === "r" ? 1 : undefined);
  }
});

test("历史合并保留媒体并拒绝不完整的远程引用", () => {
  assert.equal(mergeReloadMessages([message], [{ ...message, parts: undefined }])[0].parts?.length, 1);
  assert.deepEqual(mediaParts([null, {}, { ...part, type: "html" }, part]), [part]);
  assert.deepEqual(messageHTML("```html\n<h1>Hello</h1>\n```"), ["<h1>Hello</h1>\n"]);
  assert.deepEqual(messageHTML("```js\nalert(1)\n```"), []);
  assert.equal(messageHTML("<!doctype html><title>示例</title>").length, 1);
});

test("手机分块读取校验大小、版本和偏移，支持取消", async () => {
  const size = 192 * 1024 + 3;
  const controller = new AbortController();
  const progress: number[] = [];
  const read = (corrupt: boolean) => readRemoteMedia(async (op, params) => {
    const { offset, version, messageId } = params as Record<string, string>;
    assert.equal(messageId, "m");
    assert.equal(op, "conversation.media");
    assert.equal(version, offset === "0" ? "" : "v");
    const data = Buffer.alloc(offset === "0" ? size - 3 : 3, offset === "0" ? 1 : 2).toString("base64");
    return { ok: true, status: 200, data: { offset: Number(offset), size, data, version: corrupt && version ? "changed" : "v", mimeType: "image/png" } };
  }, "m", part, controller.signal, (pct) => progress.push(pct));
  const file = await read(false);
  assert.equal(file.size, size);
  assert.equal(new Uint8Array(await file.arrayBuffer()).at(-1), 2);
  assert.equal(progress.at(-1), 100);
  await assert.rejects(read(true), /变化/);
  controller.abort();
  await assert.rejects(read(false), { name: "AbortError" });
});
