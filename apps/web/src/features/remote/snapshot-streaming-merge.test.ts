import assert from "node:assert/strict";
import test from "node:test";
import { mergeSnapshotStreamingMessages, updateSnapshotStreamingMessage } from "./snapshot-streaming-merge";

type Message = { id: string; content: string; role: string; createdAt: string };
type Snapshot = { projects: Array<{ conversations: Array<{ id: string; messages: Message[] }> }> };

const placeholder = (id: string, chunk: { content: string; createdAt: string }): Message => ({
  id: "stream-" + id,
  content: chunk.content,
  role: "assistant",
  createdAt: chunk.createdAt,
});

test("流式消息在快照尚未持久化时补入对应会话", () => {
  const snapshot: Snapshot = { projects: [{ conversations: [{ id: "c1", messages: [] }] }] };
  const streaming = new Map([["m1", { conversationId: "c1", content: "正在输出", createdAt: "2026-01-01" }]]);
  const merged = mergeSnapshotStreamingMessages(snapshot, streaming, placeholder);
  assert.deepEqual(merged.projects[0].conversations[0].messages, [placeholder("m1", streaming.get("m1")!)]);
});

test("流式缓冲用最新文本覆盖快照中的占位消息", () => {
  const snapshot: Snapshot = { projects: [{ conversations: [{ id: "c1", messages: [placeholder("m1", { content: "旧文本", createdAt: "2026-01-01" })] }] }] };
  const streaming = new Map([["m1", { conversationId: "c1", content: "新文本", createdAt: "2026-01-01" }]]);
  const merged = mergeSnapshotStreamingMessages(snapshot, streaming, placeholder);
  assert.equal(merged.projects[0].conversations[0].messages[0].content, "新文本");
});

test("流式更新只替换目标会话及项目，并保持旧消息和未命中快照的引用", () => {
  const original = { id: "old", content: "旧消息", role: "assistant", createdAt: "2026-01-01" };
  const otherConversation = { id: "c2", messages: [] };
  const otherProject = { conversations: [{ id: "c3", messages: [] }] };
  const snapshot: Snapshot = { projects: [
    { conversations: [{ id: "c1", messages: [original] }, otherConversation] },
    otherProject,
  ] };
  const first = placeholder("m1", { content: "正在", createdAt: "2026-01-02" });
  const latest = { ...first, content: "正在输出" };
  const appended = updateSnapshotStreamingMessage(snapshot, "c1", first);
  const updated = updateSnapshotStreamingMessage(appended, "c1", latest);
  assert.deepEqual(updated.projects[0].conversations[0].messages, [original, latest]);
  assert.equal(updated.projects[0].conversations[0].messages[0], original);
  assert.equal(updated.projects[0].conversations[1], otherConversation);
  assert.equal(updated.projects[1], otherProject);
  assert.deepEqual(snapshot.projects[0].conversations[0].messages, [original]);
  assert.equal(updateSnapshotStreamingMessage(updated, "unknown", first), updated);
});
