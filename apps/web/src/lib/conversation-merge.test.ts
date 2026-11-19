import assert from "node:assert/strict";
import test from "node:test";
import type { Event, Message } from "./types";
import { mergeConversationItems, mergeReloadMessages } from "./utils";
import { dropAfterCutoff } from "./conversation-cutoff";

const message: Message = { id: "m1", runId: "r1", role: "user", content: "hello", createdAt: "2026-11-17T00:00:00Z", attachments: [{ path: "file", mediaType: "text/plain", size: 4 }] };
const copy = <T,>(value: T): T => JSON.parse(JSON.stringify(value));

test("相同 HTTP 历史保留消息与事件数组引用，含无变化的回退过滤", () => {
  const messages = [message];
  assert.equal(mergeReloadMessages(copy(messages), messages), messages);
  assert.equal(dropAfterCutoff(messages, undefined), messages);
  assert.equal(dropAfterCutoff(messages, "2026-11-17T01:00:00Z"), messages);
  const events: Event[] = [{ id: "e1", runId: "r1", type: "assistant", payload: {}, createdAt: message.createdAt }];
  assert.equal(mergeConversationItems(copy(events), events), events);
});

test("服务端修订消息内容、关联或附件时正常替换", () => {
  for (const patch of [{ content: "changed" }, { runId: "r2" }, { parentToolUseId: "agent" }, { clientRequestId: "request" }, { createdAt: "2026-11-17T00:01:00Z" }, { role: "assistant" as const }, { attachments: undefined }, { attachments: [{ path: "file", mediaType: "text/plain", size: 8 }] }]) {
    const messages = [message], changed = { ...copy(message), ...patch };
    const result = mergeReloadMessages([changed], messages);
    assert.notEqual(result, messages); assert.deepEqual(result, [changed]);
  }
});

test("保留流式内容，规范消息到账后移除临时副本，历史排序不变", () => {
  const draft: Message = { id: "e1:assistant-text:0", runId: "r1", role: "assistant", content: "answer", createdAt: "2026-11-17T00:00:01Z" };
  const current = [message, draft];
  assert.equal(mergeReloadMessages([copy(message)], current), current);
  const canonical = { ...draft, id: "canonical" };
  assert.deepEqual(mergeReloadMessages([canonical, copy(message)], current), [message, canonical]);
  assert.deepEqual(dropAfterCutoff([message, canonical], message.createdAt), [message]);
});

test("新增事件仍正常加入，重复 ID 仍以本地实时版本为准", () => {
  const live = [{ id: "e1", createdAt: message.createdAt, value: "live" }];
  const older = { id: "e0", createdAt: "2026-11-16T00:00:00Z", value: "older" };
  assert.equal(mergeConversationItems([{ ...live[0], value: "db" }], live), live);
  assert.deepEqual(mergeConversationItems([older], live), [older, ...live]);
});
