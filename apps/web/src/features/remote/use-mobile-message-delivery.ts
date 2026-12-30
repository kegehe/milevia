import { useCallback, useRef, useState, type Dispatch, type SetStateAction } from "react";
import { isPendingConversationID } from "../../lib/conversation-mutations";
import type { MessageAttachment } from "../../lib/types";
import type { UnconfirmedCommand } from "./mobile-command-retry";
import { prepareConversationMessage, submitConversationMessage, type MobileMessageDraft, type MobileMessageTransport } from "./mobile-message-delivery";
import {
  mergeMobileSkillRefs,
  type createPendingConversationRegistry,
  type MobileComposerDraft,
  type MobileConversationMessage,
} from "./mobile-pending-conversations";
import { hasOtherPendingMessages, type PendingMessage } from "./snapshot-pending-message-merge";
import type { RecoveredDraftPart } from "./use-mobile-message-draft";

type PendingConversations = ReturnType<typeof createPendingConversationRegistry>;

type DeliveryOptions = {
  pendingConversations: PendingConversations;
  transport: MobileMessageTransport & {
    readUnconfirmed: () => ReadonlyMap<string, UnconfirmedCommand>;
    createRequestID: () => string;
    onAccepted: (command: { commandId: string; status: string }) => void;
  };
  // HTTP snapshots and SSE reconcile this same pending-message map in the page.
  timeline: {
    pendingMessages: Map<string, Map<string, PendingMessage>>;
    followNewMessage: () => void;
    addOptimistic: (conversationID: string, message: MobileConversationMessage) => void;
    removeOptimistic: (conversationID: string, requestID: string) => void;
    markProcessing: (conversationID: string) => void;
    clearProcessing: (conversationID: string) => void;
    refresh: () => void;
    refreshPendingCard: () => void;
  };
  composer: {
    clear: () => void;
    setText: Dispatch<SetStateAction<string>>;
    restoreText: (parts: readonly RecoveredDraftPart[]) => void;
    setSkills: Dispatch<SetStateAction<MobileComposerDraft["skillRefs"]>>;
    setQuote: Dispatch<SetStateAction<MobileComposerDraft["quote"]>>;
    prepareAttachmentRestore: (conversationID: string, files: MessageAttachment[]) => () => void;
  };
  openConversationID: string;
  isConversationOpen: (conversationID: string) => boolean;
  reportError: (message: string) => void;
};

export function useMobileMessageDelivery({
  pendingConversations, transport, timeline, composer, openConversationID, isConversationOpen, reportError,
}: DeliveryOptions) {
  const nextSendOrder = useRef(0);
  const [notice, setNotice] = useState<{
    registry: PendingConversations;
    conversationID: string;
    reason: string;
  } | null>(null);

  const showNotice = useCallback((conversationID: string, reason: string) => {
    setNotice({ registry: pendingConversations, conversationID, reason });
  }, [pendingConversations]);

  function restoreDraft(conversationID: string, message: MobileComposerDraft, reason: string, parts?: readonly RecoveredDraftPart[]) {
    if (parts) composer.restoreText(parts);
    else composer.setText((current) => current.trim() ? current : message.draft);
    composer.setSkills((current) => {
      if (parts) return mergeMobileSkillRefs(message.skillRefs, current);
      return current.length ? current : message.skillRefs;
    });
    composer.setQuote((current) => current ?? message.quote);
    showNotice(conversationID, reason);
  }

  function restoreOnReopen(conversationID: string) {
    const rejected = pendingConversations.takeRejectedDraft(conversationID);
    if (rejected) restoreDraft(conversationID, rejected.draft, rejected.reason, rejected.parts);
  }

  async function dispatch(conversationID: string, message: MobileConversationMessage) {
    if (!transport.isCurrentDevice()) return;
    const order = nextSendOrder.current++;
    const restoreAttachments = composer.prepareAttachmentRestore(conversationID, message.attachments ?? []);
    timeline.markProcessing(conversationID);
    return submitConversationMessage(conversationID, message, transport, {
      onAccepted(acceptance) {
        transport.onAccepted(acceptance);
        // Bound optimistic records that still await reconciliation by snapshot or SSE.
        const queued = timeline.pendingMessages.get(conversationID);
        while (queued && queued.size > 50) {
          const oldest = queued.keys().next().value;
          if (!oldest) break;
          queued.delete(oldest);
        }
        timeline.refresh();
      },
      onResult(result) {
        if (result.kind === "completed") {
          timeline.refresh();
          return;
        }
        const stillOpen = isConversationOpen(conversationID);
        const pending = timeline.pendingMessages.get(conversationID);
        if (result.kind === "receipt-unknown") {
          // An accepted command may already be running. Its optimistic message remains visible.
          const anotherPending = hasOtherPendingMessages(pending, message.requestId);
          if (stillOpen && !anotherPending) showNotice(conversationID, "消息已发出，状态暂时无法确认；稍后会自动更新");
          return;
        }

        timeline.clearProcessing(conversationID);
        pending?.delete(message.requestId);
        if (pending?.size === 0) timeline.pendingMessages.delete(conversationID);
        timeline.removeOptimistic(conversationID, message.requestId);
        restoreAttachments();

        const confirmed = result.kind === "execution-rejected" || result.confirmed;
        if (!stillOpen) {
          if (confirmed) pendingConversations.rememberRejectedDraft(conversationID, message, result.reason, order);
          return;
        }
        const parts = confirmed ? [{ order, text: message.draft }] : undefined;
        restoreDraft(conversationID, message, result.reason, parts);
      },
    });
  }

  async function deliver(
    target: { id: string; isOrchestration?: boolean },
    draft: MobileMessageDraft,
    clearComposer: boolean,
  ) {
    if (!transport.isCurrentDevice()) return;
    if (!draft.draft && draft.skillRefs.length === 0 && !draft.quote && draft.attachments.length === 0) return;
    if (target.isOrchestration) {
      reportError("历史系统会话只能查看");
      return;
    }

    const conversationID = target.id;
    const message = prepareConversationMessage(
      conversationID, draft, transport.readUnconfirmed(), transport.createRequestID,
    );
    timeline.followNewMessage();
    const pending = timeline.pendingMessages.get(conversationID) ?? new Map<string, PendingMessage>();
    const { requestId, content, createdAt, attachments } = message;
    pending.set(requestId, { requestId, content, createdAt, attachments });
    timeline.pendingMessages.set(conversationID, pending);
    timeline.addOptimistic(conversationID, message);
    if (clearComposer) composer.clear();
    reportError("");
    setNotice(null);

    // A temporary conversation and a queue that is already draining both accept new messages at the tail.
    const queued = pendingConversations.enqueue(conversationID, message);
    if (queued || isPendingConversationID(conversationID)) return;
    if (pendingConversations.hasResolvedCard(conversationID)) timeline.refreshPendingCard();
    await dispatch(conversationID, message);
  }

  return {
    deliver,
    sendQueued: dispatch,
    restoreOnReopen,
    showNotice,
    notice: notice?.registry === pendingConversations && notice.conversationID === openConversationID ? notice.reason : undefined,
  };
}
