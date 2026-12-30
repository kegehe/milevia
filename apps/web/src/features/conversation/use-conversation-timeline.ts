import { useMemo, useRef, useState } from "react";
import { checkpointVisibilityFilter, type CheckpointVisibility } from "../../lib/conversation-cutoff";
import type { Event, Message } from "../../lib/types";

type ConversationHistoryWindow = CheckpointVisibility & { isVisible?: (createdAt: string) => boolean };

export type ConversationReplayPage = CheckpointVisibility & {
  messages: Message[];
  events: Event[];
  pendingInteractions?: Event[];
  pendingInteractionIds?: string[];
  activeRunId: string | null;
  hasMore: boolean;
  hasMoreMessages: boolean;
  nextCursor: string;
};

export function conversationHistoryWindow({ messagesCutoff, messagesVisibleAfter }: CheckpointVisibility): ConversationHistoryWindow {
  return { messagesCutoff, messagesVisibleAfter, isVisible: checkpointVisibilityFilter(messagesCutoff, messagesVisibleAfter) };
}

export function useConversationTimeline() {
  const [messages, setMessages] = useState<Message[]>([]);
  const [events, setEvents] = useState<Event[]>([]);
  const [run, setRun] = useState("");
  const [pendingInteractionIds, setPendingInteractionIds] = useState<ReadonlySet<string>>();
  const [hasMoreHistory, setHasMoreHistory] = useState(false);
  const [hasMoreMessageHistory, setHasMoreMessageHistory] = useState(false);
  const [historyCursor, setHistoryCursor] = useState("");
  const [loadingOlderHistory, setLoadingOlderHistory] = useState(false);
  const historyVisibilityRef = useRef<ConversationHistoryWindow>({});
  const olderHistoryRequestRef = useRef<AbortController | null>(null);
  const pagedBackRef = useRef(false);
  const finishedRunIds = useRef(new Set<string>());
  const runSnapshotRequestVersion = useRef(0);
  const runRef = useRef("");
  runRef.current = run;

  const updates = useMemo(() => {
    const clearItems = () => {
      setMessages([]);
      setEvents([]);
      setRun("");
    };

    const setPagination = (page: Pick<ConversationReplayPage, "hasMore" | "hasMoreMessages" | "nextCursor">) => {
      setHasMoreHistory(page.hasMore);
      setHasMoreMessageHistory(page.hasMoreMessages);
      setHistoryCursor(page.nextCursor || "");
    };

    return {
      setMessages,
      setEvents,
      setRun,
      setPendingInteractionIds,
      setLoadingOlderHistory,
      setPagination,
      historyVisibilityRef,
      olderHistoryRequestRef,
      pagedBackRef,
      finishedRunIds,
      runSnapshotRequestVersion,
      runRef,
      clearItems,
      reset() {
        historyVisibilityRef.current = {};
        olderHistoryRequestRef.current?.abort();
        olderHistoryRequestRef.current = null;
        setPendingInteractionIds(undefined);
        clearItems();
        finishedRunIds.current.clear();
        setPagination({ hasMore: false, hasMoreMessages: false, nextCursor: "" });
        pagedBackRef.current = false;
        setLoadingOlderHistory(false);
      },
      replaceRewindHistory(page: ConversationReplayPage) {
        historyVisibilityRef.current = conversationHistoryWindow(page);
        setMessages(page.messages || []);
        setEvents(page.events || []);
        setRun(page.activeRunId || "");
        setPagination(page);
      },
      appendMessage(message: Message) {
        setMessages((items) => [...items, message]);
      },
      retractUserMessage(runID: string) {
        setMessages((items) => items.filter((item) => !(item.role === "user" && item.runId === runID)));
      },
      rememberFinishedRun(runID: string) {
        const finished = finishedRunIds.current;
        finished.add(runID);
        if (finished.size > 128) {
          const oldest = finished.values().next().value;
          if (oldest !== undefined) finished.delete(oldest);
        }
      },
    };
  }, []);

  return { messages, events, run, pendingInteractionIds, hasMoreHistory, hasMoreMessageHistory, historyCursor, loadingOlderHistory, updates };
}
