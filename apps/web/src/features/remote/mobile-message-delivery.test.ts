import assert from "node:assert/strict";
import test from "node:test";
import { CloudRequestRejected } from "./mobile-command-retry";
import { prepareConversationMessage, submitConversationMessage, type MessageDeliveryResult, type MobileMessageTransport } from "./mobile-message-delivery";
import { mergeRecoveredDraftParts } from "./use-mobile-message-draft";

const draft = {
  draft: "用户正文",
  skillRefs: [{ name: "review", description: "检查改动", agent: "codex", env: "windows", source: "project" }],
  quote: { id: "quote", role: "assistant" as const, content: "引用的回复\n\n第二段" },
  attachments: [{ path: "docs/example.txt" }],
};

const accepted = { commandId: "command-1", status: "queued" };
const message = prepareConversationMessage("c1", draft, new Map(), () => "request-1");

function transport(overrides: Partial<MobileMessageTransport> = {}): MobileMessageTransport {
  return {
    isCurrentDevice: () => true,
    submit: async () => accepted,
    waitForReceipt: async () => ({ ...accepted, status: "completed" }),
    describeFailure: (result) => String(result),
    ...overrides,
  };
}

test("message preparation preserves the original draft, wire content, and retry identity", () => {
  assert.equal(message.draft, draft.draft);
  assert.equal(message.quote, draft.quote);
  assert.equal(message.skillRefs, draft.skillRefs);
  assert.equal(message.content, "请使用技能 <review>：检查改动\n\n> 引用的回复\n>\n> 第二段\n\n用户正文");
  const previous = {
    key: message.requestId,
    body: JSON.stringify({ type: "conversation.message", payload: { conversationId: "c1", content: message.content, attachments: draft.attachments } }),
  };
  const unconfirmed = new Map([[previous.body, previous]]);
  assert.equal(prepareConversationMessage("c1", draft, unconfirmed, () => "fresh").requestId, "request-1");
  assert.equal(prepareConversationMessage("c1", { ...draft, attachments: [] }, unconfirmed, () => "fresh").requestId, "fresh");
  assert.equal(prepareConversationMessage("c2", draft, unconfirmed, () => "fresh").requestId, "fresh");
});

test("the next queued submission can start before the accepted command reaches a terminal state", async () => {
  const receipt = Promise.withResolvers<typeof accepted>();
  const result = Promise.withResolvers<MessageDeliveryResult>();
  const events: string[] = [];
  await submitConversationMessage("c1", message, transport({
    submit: async (scope, command, requestID) => {
      assert.equal(scope, JSON.stringify(command));
      assert.equal(command.payload.conversationId, "c1");
      assert.equal(command.payload.content, message.content);
      assert.deepEqual(command.payload.attachments, draft.attachments);
      assert.equal(requestID, message.requestId);
      return accepted;
    },
    waitForReceipt: () => receipt.promise,
  }), {
    onAccepted: (command) => { events.push(command.commandId); },
    onResult: (value) => { events.push(value.kind); result.resolve(value); },
  });

  assert.deepEqual(events, ["command-1"]);
  receipt.resolve({ ...accepted, status: "completed" });
  assert.deepEqual(await result.promise, { kind: "completed" });
});

test("delivery distinguishes a lost receipt from terminal rejection and submission failure", async () => {
  const cases: [Partial<MobileMessageTransport>, MessageDeliveryResult][] = [
    [{ waitForReceipt: async () => null }, { kind: "receipt-unknown" }],
    [{ waitForReceipt: async () => ({ ...accepted, status: "failed", result: "电脑端拒绝" }) },
      { kind: "execution-rejected", reason: "消息执行失败：电脑端拒绝" }],
    [{ submit: async () => { throw new CloudRequestRejected("参数无效"); } },
      { kind: "submission-failed", reason: "参数无效", confirmed: true }],
    [{ submit: async () => { throw new Error("提交结果暂时无法确认"); } },
      { kind: "submission-failed", reason: "提交结果暂时无法确认", confirmed: false }],
  ];
  for (const [overrides, expected] of cases) {
    const result = Promise.withResolvers<MessageDeliveryResult>();
    await submitConversationMessage("c1", message, transport(overrides), {
      onAccepted: () => {},
      onResult: result.resolve,
    });
    assert.deepEqual(await result.promise, expected);
  }
});

test("changing devices discards both an outstanding acceptance and an outstanding receipt", async () => {
  let current = true;
  const acceptance = Promise.withResolvers<typeof accepted>();
  const submission = submitConversationMessage("c1", message, transport({
    isCurrentDevice: () => current,
    submit: () => acceptance.promise,
    waitForReceipt: () => assert.fail("must not poll an old device"),
  }), {
    onAccepted: () => assert.fail("must not apply an old acceptance"),
    onResult: () => assert.fail("must not apply an old result"),
  });
  current = false;
  acceptance.resolve(accepted);
  await submission;

  current = true;
  const receipt = Promise.withResolvers<typeof accepted>();
  await submitConversationMessage("c1", message, transport({
    isCurrentDevice: () => current,
    waitForReceipt: () => receipt.promise,
  }), {
    onAccepted: () => {},
    onResult: () => assert.fail("must not apply a receipt from the previous device"),
  });
  current = false;
  receipt.resolve({ ...accepted, status: "completed" });
  await receipt.promise;
});

test("restored draft text follows submission order in either receipt order", () => {
  const first = { order: 1, text: "first" };
  const second = { order: 2, text: "second" };
  for (const parts of [[first, second], [second, first]]) {
    let draft = { text: "already typed" };
    for (const part of parts) draft = mergeRecoveredDraftParts(draft, [part]);
    assert.equal(draft.text, "first\n\nsecond\n\nalready typed");
    assert.equal(mergeRecoveredDraftParts(draft, [first]).text, draft.text);
  }
});
