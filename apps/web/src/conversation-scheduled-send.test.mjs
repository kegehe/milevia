import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";
import ts from "typescript";
import { mergeMessageAttachments, readAttachmentDraft } from "./features/files/message-attachment-model.ts";
import { composeSkillMessage } from "./features/conversation/compose-skill-message.ts";

// 执行页面中的原函数，模拟页面切换和 HTTP 回包，不需要浏览器或真实 CLI。
const page = await readFile(new URL("./pages/ConversationPage.tsx", import.meta.url), "utf8");
const block = (start, end) => {
  const first = page.indexOf(start);
  const last = page.indexOf(end, first);
  assert.ok(first >= 0 && last > first, start);
  return page.slice(first, last);
};
const source = ts.transpileModule([
  block("function mergeDraftAndPending(", "// ---- 子组件"),
  block("const setComposerText = useCallback(", "// text →"),
  block("// 回包可能来自已经卸载的会话页。", "const recordAssistantOutput ="),
  block("const sendContent = async (rawContent:", "const sendContentRef ="),
  block("const scheduleSend = () =>", "const clearScheduledSend ="),
  block("const fireScheduledSend = useCallback(", "const fireScheduledSendRef ="),
  "globalThis.actions = { scheduleSend, fireScheduledSend, sendContent, returnScheduledDraft };",
].join("\n"), { compilerOptions: { target: ts.ScriptTarget.ES2022 } }).outputText
  .replace("const activeDraftComposers = new Map();", "const activeDraftComposers = sharedDraftComposers;");

function setup({ drafts = new Map(), storage = new Map(), sharedDraftComposers = new Map() } = {}) {
  const noop = () => {};
  const state = {
    drafts, storage, sharedDraftComposers, text: "", skillRefs: [], attachments: [], projectId: "p", conversation: { id: "a" },
    useCallback: (fn) => fn, useEffect: (fn) => { state.cleanup = fn(); }, crypto: { randomUUID },
    useLayoutEffect: (fn) => { state.disposeDraftComposer = fn(); },
    localStorage: { getItem: (key) => storage.get(key), setItem: (key, value) => storage.set(key, value) },
    saveConversationDraft: (_, id, text) => drafts.set(id, text), getConversationDraft: (_, id) => drafts.get(id) || "",
    flushConversationDraft: noop, readAttachmentDraft, mergeMessageAttachments,
    updateAttachments: (files) => {
      state.attachmentsRef.current = files;
      storage.set("milevia-attachments:p:a", JSON.stringify(files));
    },
    setSending: noop, setText: noop, setShowPermissionMenu: noop, setShowSendMenu: noop, setPendingSendContent: noop, setSkillRefs: noop,
    composeSkillMessage, slashCommandName: () => "", isConversationIdle: () => true,
    isConversationIdleRef: { current: () => true }, unavailableConversationIdsRef: { current: new Set() },
    conversationPageActiveRef: { current: true }, projectIDRef: { current: "p" },
    attachmentConversationRef: { current: "a" }, attachmentsRef: { current: [] },
    setAttachments: (files) => { state.attachments = files; },
    window: { setTimeout: (fn) => { state.retry = fn; return 1; }, clearTimeout: () => { state.retry = null; } },
  };
  for (const key of ["sending", "clearing", "stopping", "handingOff", "shortcutBusy", "changingModel", "attachmentBusy", "workspaceBusy", "readOnlyConversation", "savingCheckpoint"]) state[key] = false;
  for (const key of ["pendingSendRef", "pendingSendSkillRefsRef", "pendingSendAttachmentsRef", "pendingSendConversationRef", "pendingSendRequestIDRef", "wasScheduledIdleRef", "scheduledSendTimerRef", "scheduledRequestRef", "cancelScheduledRetryRef", "textRef", "conversationRef", "historyIndex", "draftBeforeHistory", "conversationRouteVersion", "sendContentRef"]) state[key] = { current: null };
  state.conversationRef.current = state.conversation;
  vm.runInNewContext(source, state);
  state.sendContentRef.current = state.actions.sendContent;
  return state;
}

test("纯附件预约不能被覆盖，离页时合并后来输入的草稿", () => {
  const s = setup();
  s.attachments = [{ path: "a.txt" }];
  s.actions.scheduleSend();
  s.text = s.textRef.current = "new";
  s.attachments = [{ path: "b.txt" }];
  s.updateAttachments(s.attachments);
  s.actions.scheduleSend();
  s.conversationPageActiveRef.current = false;
  s.cleanup();
  assert.equal(s.drafts.get("a"), "new");
  assert.deepEqual(JSON.parse(s.storage.get("milevia-attachments:p:a")), [{ path: "b.txt" }, { path: "a.txt" }]);
});

test("普通发送切换会话后失败，只合并回原草稿", async () => {
  const s = setup();
  s.projectApi = async () => {
    s.conversationRef.current = { id: "b" };
    s.textRef.current = "B";
    s.drafts.set("a", "later");
    throw new Error("offline");
  };
  await s.actions.sendContent("original");
  assert.equal(s.drafts.get("a"), "later\noriginal");
  assert.equal(s.textRef.current, "B");
});

test("退避期间离页取消后续尝试并还原预约", async () => {
  const s = setup();
  s.text = "queued";
  s.actions.scheduleSend();
  let attempts = 0;
  s.sendContentRef.current = async () => ++attempts > 1;
  const done = s.actions.fireScheduledSend();
  await new Promise(setImmediate);
  assert.equal(typeof s.retry, "function");
  s.conversationPageActiveRef.current = false;
  s.cleanup();
  await done;
  assert.equal(s.retry, null);
  assert.equal(attempts, 1);
  assert.equal(s.drafts.get("a"), "queued");
});

test("预约失败前切走又切回，正文与附件合并进正在编辑的草稿", async () => {
  const s = setup();
  s.text = "queued";
  s.attachments = [{ path: "queued.txt" }];
  s.actions.scheduleSend();
  let finish;
  s.sendContentRef.current = () => new Promise((resolve) => { finish = resolve; });
  const done = s.actions.fireScheduledSend();
  s.conversationRef.current = { id: "b" };
  s.actions.returnScheduledDraft();
  s.conversationRef.current = { id: "a" };
  s.textRef.current = "current";
  s.drafts.set("a", "current");
  s.updateAttachments([{ path: "current.txt" }]);
  finish(false);
  await done;
  assert.equal(s.textRef.current, "current\nqueued");
  assert.deepEqual(s.attachments, [{ path: "current.txt" }, { path: "queued.txt" }]);
});

test("重新挂载后收到旧页面的预约失败，草稿退到新的输入框", async () => {
  const previous = setup();
  previous.text = "queued";
  previous.actions.scheduleSend();
  let finish;
  previous.sendContentRef.current = () => new Promise((resolve) => { finish = resolve; });
  const done = previous.actions.fireScheduledSend();
  previous.disposeDraftComposer();
  previous.conversationPageActiveRef.current = false;
  previous.cleanup();
  const current = setup(previous);
  current.drafts.set("a", "new");
  finish(false);
  await done;
  assert.equal(current.textRef.current, "new\nqueued");
  assert.equal(current.drafts.get("a"), "new\nqueued");
});

test("预约已发出，切换会话后根据迟到的回包决定是否退回", async () => {
  for (const accepted of [true, false]) {
    const s = setup();
    s.text = "queued";
    s.actions.scheduleSend();
    let finish;
    s.projectApi = () => new Promise((resolve, reject) => { finish = accepted ? resolve : reject; });
    const done = s.actions.fireScheduledSend();
    s.conversationRef.current = { id: "b" };
    s.actions.returnScheduledDraft();
    finish();
    await done;
    assert.equal(s.drafts.get("a"), accepted ? "" : "queued");
  }
});
