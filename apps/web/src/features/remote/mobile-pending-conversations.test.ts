import assert from "node:assert/strict";
import test from "node:test";
import type { PendingConversation } from "../../lib/conversation-mutations";
import { createPendingConversationRegistry, waitForPendingConversationReceipt, type MobileConversationMessage } from "./mobile-pending-conversations";

const createdAt = "2026-12-30T00:00:00Z";
const message = (requestId: string) => ({ requestId, content: `${requestId} with references`, draft: requestId, skillRefs: [], quote: null, createdAt });

function pending(suffix: string): PendingConversation {
  return { id: `pending-conversation-${suffix}`, projectId: "p", agentId: "codex", createdAt, seenRevision: 4, commandId: "" };
}

test("two creations in one project claim only their own receipt and queue", async () => {
  const registry = createPendingConversationRegistry(() => {});
  const a = pending("a"), b = pending("b");
  registry.register(a);
  registry.register(b);
  registry.bindCommand(a.id, "command-a");
  registry.bindCommand(b.id, "command-b");
  registry.enqueue(a.id, message("a1"));
  registry.enqueue(a.id, message("a2"));
  registry.enqueue(b.id, message("b1"));

  const snapshot = (snapshotRevision: number, project = "p") => ({ snapshotRevision, projects: [
    { id: project, conversations: [{ id: "real-a" }, { id: "real-b" }, { id: "unrelated" }] },
  ] });
  assert.deepEqual(registry.adoptSnapshot(snapshot(5)), []);
  assert.equal(registry.acceptReceipt(a.id, "command-b", "real-b"), null);
  assert.equal(registry.acceptReceipt(b.id, "command-b", a.id), null);
  assert.equal(registry.isWaitingForReceipt(b.id, "command-b"), true);
  registry.markAwaitingLateReceipt(b.id, "command-a");
  assert.equal(registry.isAwaitingLateReceipt(b.id), false);
  registry.markAwaitingLateReceipt(b.id, "command-b");
  assert.equal(registry.isAwaitingLateReceipt(b.id), true);
  assert.equal(registry.isAwaitingLateReceipt(a.id), false);

  assert.deepEqual(registry.acceptReceipt(b.id, "command-b", "real-b"), {
    pendingID: b.id, realID: "real-b", projectID: "p",
  });
  assert.equal(registry.acceptReceipt(b.id, "command-b", "real-b"), null);
  assert.equal(registry.isAwaitingLateReceipt(b.id), false);
  assert.equal(registry.hasResolvedCard("real-b"), true);
  assert.deepEqual(registry.adoptSnapshot(snapshot(4)), []);
  assert.deepEqual(registry.adoptSnapshot(snapshot(5, "another-project")), []);
  assert.deepEqual(registry.adoptSnapshot(snapshot(5)), ["real-b"]);
  assert.equal(registry.hasResolvedCard("real-b"), false);
  const submitted: MobileConversationMessage[] = [];
  await registry.flushMessages("real-b", () => true, async (item) => { submitted.push(item); });
  assert.deepEqual(submitted, [message("b1")]);
  assert.equal(registry.acceptReceipt(a.id, "command-a", "real-a")?.realID, "real-a");
  await registry.flushMessages("real-a", () => true, async (item) => { submitted.push(item); });
  assert.deepEqual(submitted, [message("b1"), message("a1"), message("a2")]);
});

test("creation failure only removes an unresolved card and returns its original drafts once", () => {
  const registry = createPendingConversationRegistry(() => {});
  const a = pending("a"), b = pending("b");
  const skill = { name: "review", description: "Review changes", agent: "codex", env: "windows", source: "project" };
  const quote = { id: "quoted", role: "user" as const, content: "original quote" };
  const queued = { ...message("a1"), skillRefs: [skill], quote };
  registry.register(a);
  registry.register(b);
  registry.enqueue(a.id, queued);
  registry.enqueue(a.id, { ...message("a2"), skillRefs: [skill] });
  registry.bindCommand(b.id, "command-b");
  registry.acceptReceipt(b.id, "command-b", "real-b");
  registry.markAwaitingLateReceipt(a.id, "command-a");
  assert.deepEqual(registry.discard(a.id, "creation rejected", { draft: "unsent", skillRefs: [skill], quote: null }), { kind: "discarded" });
  assert.equal(registry.isAwaitingLateReceipt(a.id), false);
  assert.equal(registry.discard(a.id, "duplicate"), null);
  assert.deepEqual(registry.discard(b.id, "already resolved"), { kind: "already-resolved" });
  assert.equal(registry.creationFailure(a.projectId)?.reason, "creation rejected");
  assert.equal(registry.creationFailure("another-project"), undefined);
  assert.equal(registry.takeRecoveredDraft("another-project"), undefined);
  assert.equal(createPendingConversationRegistry(() => {}).takeRecoveredDraft(a.projectId), undefined);
  assert.deepEqual(registry.takeRecoveredDraft(a.projectId), { draft: "a1\n\na2\n\nunsent", skillRefs: [skill], quote });
  assert.equal(registry.takeRecoveredDraft(a.projectId), undefined);
  assert.equal(registry.creationFailure(a.projectId), undefined);
  assert.deepEqual(registry.list().map((item) => item.resolvedId), ["real-b"]);
});

test("messages rejected during a conversation switch can be recovered only in their original conversation", () => {
  const registry = createPendingConversationRegistry(() => {});
  const firstQuote = { id: "quoted", role: "assistant" as const, content: "quoted answer" };
  const skill = { name: "review", description: "Review changes", agent: "codex", env: "windows", source: "project" };
  registry.rememberRejectedDraft("original", message("second"), "second rejected", 2);
  registry.rememberRejectedDraft("original", { ...message("first"), skillRefs: [skill], quote: firstQuote }, "first rejected", 1);

  assert.equal(registry.takeRejectedDraft("other"), undefined);
  assert.equal(createPendingConversationRegistry(() => {}).takeRejectedDraft("original"), undefined);
  assert.deepEqual(registry.takeRejectedDraft("original"), {
    draft: { draft: "first\n\nsecond", skillRefs: [skill], quote: firstQuote },
    parts: [{ order: 1, text: "first" }, { order: 2, text: "second" }],
    reason: "first rejected",
  });
  assert.equal(registry.takeRejectedDraft("original"), undefined);
});

test("a delayed receipt continues in the background and a later device switch discards the result", async () => {
  const polled = Promise.withResolvers<void>();
  const release = Promise.withResolvers<{ commandId: string; status: string; result: unknown }>();
  let active = true;
  let delayed = 0;
  const wait = waitForPendingConversationReceipt("create", {
    stillWaiting: () => active,
    wait: async () => null,
    pollLate: async (commandID) => { assert.equal(commandID, "create"); polled.resolve(); return release.promise; },
    onDelayed: () => { delayed++; },
    describeFailure: () => "",
  });
  await polled.promise;
  assert.equal(delayed, 1);
  active = false;
  release.resolve({ commandId: "create", status: "completed", result: { id: "old-desktop" } });
  assert.equal(await wait, null);
});

test("foreground and background receipts keep their original ID precedence and failure messages", async () => {
  const completed = { commandId: "create", status: "completed", result: { id: "older-shape", conversation: { id: "embedded" } } };
  const options = { stillWaiting: () => true, wait: async () => completed, pollLate: async () => completed,
    onDelayed: () => {}, describeFailure: () => "电脑端拒绝" };
  assert.deepEqual(await waitForPendingConversationReceipt("create", options), { kind: "confirmed", realID: "embedded" });
  assert.deepEqual(await waitForPendingConversationReceipt("create", { ...options, wait: async () => null }), { kind: "confirmed", realID: "older-shape" });
  assert.equal(await waitForPendingConversationReceipt("other", options), null);
  assert.deepEqual(await waitForPendingConversationReceipt("create", { ...options, wait: async () => ({ commandId: "create", status: "failed" }) }),
    { kind: "failed", reason: "无法创建会话：电脑端拒绝" });
  assert.deepEqual(await waitForPendingConversationReceipt("create", { ...options, wait: async () => null, pollLate: async () => null }),
    { kind: "failed", reason: "仍未取得创建回执，排队消息未发送，请刷新后检查会话列表" });
});

test("the queue survives snapshot adoption, submits new messages at the tail, and stops on device change", async () => {
  for (const changeDevice of [false, true]) {
    const registry = createPendingConversationRegistry(() => {});
    const conversation = pending("a");
    const realID = "real-a";
    registry.register(conversation);
    registry.bindCommand(conversation.id, "command-a");
    for (const id of ["a1", "a2", "a3"]) registry.enqueue(conversation.id, message(id));
    registry.acceptReceipt(conversation.id, "command-a", realID);
    const first = Promise.withResolvers<void>();
    const sent: string[] = [];
    let active = true;
    const flush = registry.flushMessages(realID, () => active, async ({ requestId }) => {
      sent.push(requestId);
      if (requestId === "a1") await first.promise;
    });
    assert.deepEqual(sent, ["a1"]);
    assert.deepEqual(registry.adoptSnapshot({ snapshotRevision: 5, projects: [{ id: "p", conversations: [{ id: realID }] }] }), [realID]);
    assert.equal(registry.enqueue(realID, message("a4")), true);
    assert.equal(registry.enqueue("other", message("a5")), false);
    await registry.flushMessages(realID, () => active, async () => { assert.fail("queue already has an active flush"); });
    active = !changeDevice;
    first.resolve();
    await flush;
    assert.deepEqual(sent, changeDevice ? ["a1"] : ["a1", "a2", "a3", "a4"]);
    assert.equal(registry.enqueue(realID, message("a5")), false);
  }
});
