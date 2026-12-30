import type { MessageAttachment } from "../../lib/types";
import { composeSkillMessage } from "../conversation/compose-skill-message";
import { CloudRequestRejected, commandRetryKey, type UnconfirmedCommand } from "./mobile-command-retry";
import type { MobileComposerDraft, MobileConversationMessage, MobileMessageQuote } from "./mobile-pending-conversations";

export type MobileMessageDraft = MobileComposerDraft & { attachments: MessageAttachment[] };

const QUOTE_MAX_CHARS = 1200;

function quoteBlock(quote: MobileMessageQuote): string {
  const clipped = quote.content.length > QUOTE_MAX_CHARS;
  const body = clipped ? `${quote.content.slice(0, QUOTE_MAX_CHARS)}\n（引用内容过长，已截断）` : quote.content;
  return body.split("\n").map((line) => (line ? `> ${line}` : ">")).join("\n");
}

function withQuoteBlock(text: string, quote: MobileMessageQuote | null): string {
  if (!quote) return text;
  const body = text.trim();
  return body ? `${quoteBlock(quote)}\n\n${body}` : quoteBlock(quote);
}

function messageCommand(conversationID: string, content: string, attachments: MessageAttachment[]) {
  return { type: "conversation.message" as const, payload: { conversationId: conversationID, content, attachments } };
}

export function prepareConversationMessage(
  conversationID: string,
  input: MobileMessageDraft,
  unconfirmed: ReadonlyMap<string, UnconfirmedCommand>,
  createRequestID: () => string,
): MobileConversationMessage {
  const { draft, quote, skillRefs, attachments } = input;
  // Keep the user's original draft alongside the wire text. Skill instructions precede quotes on both clients.
  const content = composeSkillMessage(withQuoteBlock(draft, quote), skillRefs);
  // The serialized command is also the local retry scope. Each distinct message keeps its own request ID.
  const body = JSON.stringify(messageCommand(conversationID, content, attachments));
  return { draft, quote, skillRefs, attachments, requestId: commandRetryKey(unconfirmed.get(body), body, createRequestID), createdAt: new Date().toISOString(), content };
}

type Acceptance = { commandId: string; status: string };
type Receipt = Acceptance & { result?: unknown };

export type MessageDeliveryResult =
  | { kind: "completed" }
  | { kind: "receipt-unknown" }
  | { kind: "execution-rejected"; reason: string }
  | { kind: "submission-failed"; reason: string; confirmed: boolean };

export type MobileMessageTransport = {
  isCurrentDevice: () => boolean;
  submit: (scope: string, body: ReturnType<typeof messageCommand>, requestID: string) => Promise<Acceptance>;
  waitForReceipt: (commandID: string, isCurrentDevice: () => boolean) => Promise<Receipt | null>;
  describeFailure: (result: unknown) => string;
};

// The queue advances on acceptance. Execution receipts settle independently.
export async function submitConversationMessage(
  conversationID: string,
  message: MobileConversationMessage,
  { isCurrentDevice, submit, waitForReceipt, describeFailure }: MobileMessageTransport,
  { onAccepted, onResult }: { onAccepted: (acceptance: Acceptance) => void; onResult: (result: MessageDeliveryResult) => void },
): Promise<void> {
  if (!isCurrentDevice()) return;
  try {
    const command = messageCommand(conversationID, message.content, message.attachments ?? []);
    const accepted = await submit(JSON.stringify(command), command, message.requestId);
    if (!isCurrentDevice()) return;
    onAccepted(accepted);
    void waitForReceipt(accepted.commandId, isCurrentDevice).then((receipt) => {
      if (!isCurrentDevice()) return;
      if (!receipt) onResult({ kind: "receipt-unknown" });
      else if (receipt.status === "completed") onResult({ kind: "completed" });
      else onResult({
        kind: "execution-rejected",
        reason: `消息执行失败：${describeFailure(receipt.result) || "输入内容仍保留在输入框"}`,
      });
    });
  } catch (cause) {
    if (!isCurrentDevice()) return;
    // The retry helper retains the request ID if the submission outcome is unknown.
    onResult({
      kind: "submission-failed",
      reason: cause instanceof Error ? cause.message : "消息发送失败",
      confirmed: cause instanceof CloudRequestRejected,
    });
  }
}
