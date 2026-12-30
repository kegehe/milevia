import { isPendingConversationID, matchPendingConversation, type PendingConversation, type PendingConversationMessage } from "../../lib/conversation-mutations";
import type { MessageAttachment } from "../../lib/types";
import type { RecoveredDraftPart } from "./use-mobile-message-draft";

export type MobileMessageQuote = { id: string; role: "user" | "assistant"; content: string };

// Skills discovered by the connected desktop. The source also identifies the composer chip.
export type RemoteSkill = { name: string; description: string; agent: string; env: string; source: string };

export type MobileComposerDraft = {
  draft: string;
  skillRefs: RemoteSkill[];
  quote: MobileMessageQuote | null;
};

export type MobileConversationMessage = PendingConversationMessage & MobileComposerDraft & {
  attachments?: MessageAttachment[];
};

export function mergeMobileSkillRefs(first: readonly RemoteSkill[], second: readonly RemoteSkill[]): RemoteSkill[] {
  const unique = new Map<string, RemoteSkill>();
  for (const skill of [...first, ...second]) {
    const key = JSON.stringify([skill.source, skill.name]);
    if (!unique.has(key)) unique.set(key, skill);
  }
  return Array.from(unique.values());
}

function mergeComposerDrafts(first: MobileComposerDraft, second: MobileComposerDraft): MobileComposerDraft {
  return {
    draft: [first.draft, second.draft].filter((part) => part.trim()).join("\n\n"),
    skillRefs: mergeMobileSkillRefs(first.skillRefs, second.skillRefs),
    quote: second.quote ?? first.quote,
  };
}

type ConversationSnapshot = {
  snapshotRevision: number;
  projects: { id: string; conversations: { id: string }[] }[];
};

// A matching creation receipt moves the queue to the real ID. The queue survives
// snapshot adoption so messages sent during the flush can join its tail.
export function createPendingConversationRegistry(onChange: () => void) {
  const entries = new Map<string, { conversation: PendingConversation; queue: MobileConversationMessage[]; awaitingLateReceipt: boolean }>();
  const deferredByConversation = new Map<string, { queue: MobileConversationMessage[]; flushing: boolean }>();
  const failedCreationsByProject = new Map<string, { reason: string; draft?: MobileComposerDraft }>();
  const rejectedByConversation = new Map<string, { draft: MobileComposerDraft; reason: string; order: number }[]>();

  function isWaitingForReceipt(id: string, commandID: string) {
    const item = entries.get(id)?.conversation;
    return item !== undefined && !item.resolvedId && item.commandId === commandID;
  }

  return {
    register(conversation: PendingConversation) {
      entries.set(conversation.id, { conversation, queue: [], awaitingLateReceipt: false });
      onChange();
    },
    list() {
      return Array.from(entries.values(), ({ conversation }) => conversation);
    },
    bindCommand(id: string, commandID: string) {
      const entry = entries.get(id);
      if (!entry || entry.conversation.resolvedId) return false;
      entry.conversation = { ...entry.conversation, commandId: commandID };
      return true;
    },
    isWaitingForReceipt,
    markAwaitingLateReceipt(id: string, commandID: string) {
      const entry = entries.get(id);
      if (!entry || entry.awaitingLateReceipt || !isWaitingForReceipt(id, commandID)) return;
      entry.awaitingLateReceipt = true;
      onChange();
    },
    isAwaitingLateReceipt(id: string) {
      const entry = entries.get(id);
      return Boolean(entry?.awaitingLateReceipt && !entry.conversation.resolvedId);
    },
    enqueue(id: string, message: MobileConversationMessage) {
      const entry = entries.get(id);
      const queue = entry && !entry.conversation.resolvedId ? entry.queue : deferredByConversation.get(id)?.queue;
      if (!queue) return false;
      queue.push(message);
      onChange();
      return true;
    },
    hasResolvedCard(realID: string) {
      return Array.from(entries.values()).some(({ conversation }) => conversation.resolvedId === realID);
    },
    acceptReceipt(id: string, commandID: string, realID: string) {
      const entry = entries.get(id);
      if (!entry || !isWaitingForReceipt(id, commandID) || !realID || isPendingConversationID(realID)) return null;
      const { queue, conversation } = entry;
      entry.conversation = { ...conversation, resolvedId: realID };
      entry.queue = [];
      if (queue.length > 0) {
        const deferred = deferredByConversation.get(realID);
        if (deferred) deferred.queue.push(...queue);
        else deferredByConversation.set(realID, { queue, flushing: false });
      }
      onChange();
      return { pendingID: id, realID, projectID: conversation.projectId };
    },
    async flushMessages(
      realID: string,
      isCurrentDevice: () => boolean,
      send: (message: MobileConversationMessage) => Promise<void>,
    ) {
      const deferred = deferredByConversation.get(realID);
      if (!deferred || deferred.flushing) return;
      deferred.flushing = true;
      try {
        for (const message of deferred.queue) {
          if (!isCurrentDevice()) return;
          await send(message);
        }
      } finally {
        deferredByConversation.delete(realID);
      }
    },
    adoptSnapshot(snapshot: ConversationSnapshot) {
      const adoptedIDs: string[] = [];
      for (const [pendingID, { conversation }] of entries) {
        if (!(snapshot.snapshotRevision > conversation.seenRevision)) continue;
        const project = snapshot.projects.find((item) => item.id === conversation.projectId);
        const realID = matchPendingConversation(conversation, project?.conversations);
        if (!realID) continue;
        entries.delete(pendingID);
        adoptedIDs.push(realID);
      }
      if (adoptedIDs.length > 0) onChange();
      return adoptedIDs;
    },
    discard(id: string, reason: string, composer?: MobileComposerDraft) {
      const entry = entries.get(id);
      if (!entry) return null;
      if (entry.conversation.resolvedId) return { kind: "already-resolved" as const };
      entries.delete(id);
      const projectID = entry.conversation.projectId;
      const previous = failedCreationsByProject.get(projectID)?.draft ?? { draft: "", skillRefs: [], quote: null };
      const queued = entry.queue.reduce<MobileComposerDraft>(mergeComposerDrafts, previous);
      const recovered = composer ? mergeComposerDrafts(queued, composer) : queued;
      const canRecover = Boolean(recovered.draft.trim() || recovered.skillRefs.length || recovered.quote);
      failedCreationsByProject.set(projectID, { reason, draft: canRecover ? recovered : undefined });
      onChange();
      return { kind: "discarded" as const };
    },
    creationFailure(projectID: string) {
      return failedCreationsByProject.get(projectID);
    },
    takeRecoveredDraft(projectID: string) {
      const recovered = failedCreationsByProject.get(projectID)?.draft;
      failedCreationsByProject.delete(projectID);
      return recovered;
    },
    rememberRejectedDraft(conversationID: string, { draft, skillRefs, quote }: MobileComposerDraft, reason: string, order: number) {
      const rejected = rejectedByConversation.get(conversationID) ?? [];
      rejected.push({ draft: { draft, skillRefs, quote }, reason, order });
      rejectedByConversation.set(conversationID, rejected);
    },
    takeRejectedDraft(conversationID: string) {
      const rejected = rejectedByConversation.get(conversationID);
      rejectedByConversation.delete(conversationID);
      if (!rejected?.length) return undefined;
      const reason = rejected[rejected.length - 1].reason;
      rejected.sort((first, second) => first.order - second.order);
      const parts: RecoveredDraftPart[] = rejected.map(({ order, draft }) => ({ order, text: draft.draft }));
      const draft = rejected.reduce<MobileComposerDraft>(
        (current, item) => mergeComposerDrafts(current, item.draft),
        { draft: "", skillRefs: [], quote: null },
      );
      return { draft, parts, reason };
    },
  };
}

type CommandReceipt = { commandId: string; status: string; result?: unknown };
type WaitForReceipt = (commandID: string, stillWaiting: () => boolean) => Promise<CommandReceipt | null>;

function conversationIDFromReceipt(result: unknown, waitedInBackground: boolean): string {
  if (!result || typeof result !== "object") return "";
  const value = result as { id?: unknown; conversation?: { id?: unknown } };
  // Preserve the normal response's embedded-conversation preference and the
  // older background response's top-level ID fallback.
  if (!waitedInBackground && typeof value.conversation?.id === "string" && value.conversation.id.trim()) {
    return value.conversation.id;
  }
  if (typeof value.id === "string") return value.id;
  return typeof value.conversation?.id === "string" ? value.conversation.id : "";
}

export async function waitForPendingConversationReceipt(commandID: string, options: {
  stillWaiting: () => boolean;
  wait: WaitForReceipt;
  pollLate: WaitForReceipt;
  onDelayed: () => void;
  describeFailure: (result: unknown) => string;
}) {
  const { stillWaiting, wait, pollLate, onDelayed, describeFailure } = options;
  if (!stillWaiting()) return null;
  let receipt = await wait(commandID, stillWaiting);
  if (!stillWaiting()) return null;
  const waitedInBackground = !receipt;
  if (!receipt) {
    onDelayed();
    receipt = await pollLate(commandID, stillWaiting);
    if (!stillWaiting()) return null;
  }
  if (!receipt) return { kind: "failed" as const, reason: "仍未取得创建回执，排队消息未发送，请刷新后检查会话列表" };
  if (receipt.commandId !== commandID) return null;
  if (receipt.status !== "completed") {
    return { kind: "failed" as const, reason: `无法创建会话：${describeFailure(receipt.result) || "请检查电脑端 Agent 状态"}` };
  }
  const realID = conversationIDFromReceipt(receipt.result, waitedInBackground);
  return realID
    ? { kind: "confirmed" as const, realID }
    : { kind: "failed" as const, reason: "创建回执缺少会话 ID，排队消息未发送，请刷新后检查会话列表" };
}
