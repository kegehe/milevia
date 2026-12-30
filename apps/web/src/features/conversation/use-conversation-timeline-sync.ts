import { useEffect, useRef, type RefObject } from "react";
import { asRecord, type api } from "../../lib/api";
import { dropAfterCutoff } from "../../lib/conversation-cutoff";
import { mediaParts } from "../../lib/conversation-media";
import { isFinishedRunEvent, reconcileActiveRun } from "../../lib/conversation-run-state";
import { coalesceRefresh, type RefreshFn } from "../../lib/refresh-coalesce";
import { createWebSocket } from "../../lib/runtime";
import { eventMessageParts } from "../../lib/timeline";
import type { Conversation, Event, Message } from "../../lib/types";
import { isTemporaryMessage, mergeConversationItems, mergeReloadMessages, websocketAssistantMessageID } from "../../lib/utils";
import { conversationHistoryWindow, type ConversationReplayPage, type useConversationTimeline } from "./use-conversation-timeline";

type TimelineSyncOptions = {
  conversationID?: string;
  conversationRef: RefObject<Conversation | null>;
  projectIDRef: RefObject<string | undefined>;
  projectApi: typeof api;
  timeline: ReturnType<typeof useConversationTimeline>["updates"];
  documentVisible: boolean;
  retractedMessageRuns: RefObject<Set<string>>;
  fail: (message: string) => void;
  clearStopping: () => void;
  onRewindDetected: () => void;
  onRunFinished: (runID: string) => void;
  recordAssistantOutput: (runID: string, content: string, parts?: Message["parts"], parent?: string) => void;
  refreshCodeBuddyCommands: (projectID: string | undefined, isCurrent: () => boolean) => void;
  refreshConversationCheckpoints: (conversationID: string) => Promise<void>;
  refreshUsage: RefreshFn;
};

// Replay and live events feed the same timeline. Each connection owns its replay version
// and cancels its outstanding history requests when the conversation changes.
export function useConversationTimelineSync({
  conversationID, conversationRef, projectIDRef, projectApi, timeline, documentVisible, retractedMessageRuns,
  fail, clearStopping, onRewindDetected, onRunFinished, recordAssistantOutput, refreshCodeBuddyCommands,
  refreshConversationCheckpoints, refreshUsage,
}: TimelineSyncOptions) {
  const lastReloadRequestedAt = useRef(0);
  const lastReloadRunID = useRef<string | null>(null);
  const pollHistoryRef = useRef<(() => Promise<boolean>) | null>(null);

  useEffect(() => {
    const conversation = conversationRef.current;
    if (!conversationID || conversation?.id !== conversationID) return undefined;
    const projectID = projectIDRef.current;
    const { setMessages, setEvents, setRun, setPagination, setPendingInteractionIds,
      historyVisibilityRef, olderHistoryRequestRef, pagedBackRef, finishedRunIds,
      runSnapshotRequestVersion, runRef, rememberFinishedRun } = timeline;
    let cancelled = false;
    let socket: WebSocket;
    let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
    let reconnectAttempts = 0;
    let hasOpenedSocket = false;
    let historyVersion = "";
    let historyActiveRunID: string | null = null;
    let forceNext = false;
    const abort = new AbortController();
    const isCurrentConversation = () => !cancelled && conversationRef.current?.id === conversation.id;

    // 历史请求可能因重连而排队。实时收到的待处理交互在服务端快照确认前必须保留，
    // 否则后一个排队请求会用暂时为空的 pendingInteractionIds 把新审批或提问抹掉。
    // 终态事件到达后再按交互 ID 清除，避免旧审批被重新显示。
    const livePendingInteractions = new Map<string, string>();
    const interactionKey = (event: Event): string => {
      const payload = asRecord(event.payload);
      if (event.type.startsWith("approval.") && typeof payload.approvalId === "string" && payload.approvalId) {
        return `approval:${payload.approvalId}`;
      }
      if (event.type.startsWith("ask.") && typeof payload.askId === "string" && payload.askId) {
        return `ask:${payload.askId}`;
      }
      return "";
    };
    const refreshHistory = coalesceRefresh(async () => {
      if (!isCurrentConversation()) return;
      const conditional = !forceNext;
      forceNext = false;
      const runAtRequest = runRef.current;
      const runSnapshotVersion = ++runSnapshotRequestVersion.current;
      const visibilityAtRequest = historyVisibilityRef.current;
      const version = conditional ? encodeURIComponent(historyVersion) : "";
      const data = await projectApi<
        | { unchanged: true; historyVersion: string }
        | (ConversationReplayPage & { unchanged?: false; historyVersion?: string })
      >(`/api/conversations/${conversation.id}?limit=150&activeLimit=400&historyVersion=${version}`, { signal: abort.signal });
      if (!isCurrentConversation() || historyVisibilityRef.current !== visibilityAtRequest) return;
      if (!data.unchanged) {
        const hadHistory = historyVersion !== "";
        historyVersion = data.historyVersion || "";
        historyActiveRunID = data.activeRunId;
        const visibilityChanged = data.messagesCutoff !== visibilityAtRequest.messagesCutoff ||
          data.messagesVisibleAfter !== visibilityAtRequest.messagesVisibleAfter;
        if (visibilityChanged) {
          historyVisibilityRef.current = conversationHistoryWindow(data);
          olderHistoryRequestRef.current?.abort();
          // 新的回退边界无法描述更早的分支和提前入队的消息。重新以服务端首屏为准。
          if (data.messagesCutoff) {
            setMessages([]);
            setEvents([]);
            onRewindDetected();
            pagedBackRef.current = false;
          }
        }
        data.messages.forEach((message) => { if (message.role === "assistant") recordAssistantOutput(message.runId || "", message.content, mediaParts(message.parts), message.parentToolUseId); });
        const filteredMessages = data.messages.filter((message) => !(message.role === "user" && message.runId && retractedMessageRuns.current.has(message.runId)));
        // Merge live messages, then apply the server's rewind boundaries to both sources.
        setMessages((current) => dropAfterCutoff(mergeReloadMessages(filteredMessages, current), data.messagesCutoff, data.messagesVisibleAfter));
        const persistedFinishedRuns = data.events.filter((event) => isFinishedRunEvent(event.type)).map((event) => event.runId);
        const latestFinishedRun = persistedFinishedRuns[persistedFinishedRuns.length - 1];
        const recoveredFinish = latestFinishedRun && !finishedRunIds.current.has(latestFinishedRun);
        for (const runID of persistedFinishedRuns) rememberFinishedRun(runID);
        if (data.pendingInteractionIds) {
          const pending = new Set(data.pendingInteractionIds);
          for (const id of livePendingInteractions.keys()) pending.add(id);
          for (const id of data.pendingInteractionIds) livePendingInteractions.delete(id);
          setPendingInteractionIds(pending);
        }
        const replayEvents = data.pendingInteractions?.length ? [...data.pendingInteractions, ...data.events] : data.events;
        setEvents((current) => dropAfterCutoff(mergeConversationItems(replayEvents, current), data.messagesCutoff, data.messagesVisibleAfter));
        // Only the older-page loader may advance a cursor already moved back.
        if (!pagedBackRef.current) {
          setPagination(data);
        }
        const recoveredStart = data.activeRunId && data.activeRunId !== runAtRequest && !finishedRunIds.current.has(data.activeRunId);
        if (visibilityChanged || (conditional && hadHistory && (recoveredStart || recoveredFinish))) {
          void refreshUsage();
          if (recoveredFinish || visibilityChanged) void refreshConversationCheckpoints(conversation.id);
        }
      }
      // The last run snapshot might have lost a race with WebSocket. A matching
      // history version still confirms its active run, so reconcile it again.
      const activeRunID = historyActiveRunID;
      setRun((current) => reconcileActiveRun(current, runAtRequest, activeRunID, finishedRunIds.current, { version: runSnapshotVersion, latestVersion: runSnapshotRequestVersion.current }));
      if (runSnapshotVersion === runSnapshotRequestVersion.current && runAtRequest && runRef.current === runAtRequest &&
        (!activeRunID || finishedRunIds.current.has(runAtRequest))) {
        clearStopping();
      }
    });

    const reload = async (runID?: string, conditional = false): Promise<boolean> => {
      if (!isCurrentConversation()) return false;
      if (!conditional) {
        forceNext = true;
        if (runID) lastReloadRunID.current = runID;
        lastReloadRequestedAt.current = Date.now();
      }
      try {
        await refreshHistory(!conditional);
        return isCurrentConversation();
      } catch (cause) {
        if (!conditional && isCurrentConversation()) fail(cause instanceof Error ? cause.message : "无法刷新会话");
        return false;
      }
    };

    const connect = () => {
      if (!isCurrentConversation()) return;
      reconnectAttempts++;
      socket = createWebSocket(`/ws/conversations/${conversation.id}`);
      socket.onopen = () => {
        if (!isCurrentConversation()) return;
        reconnectAttempts = 0;
        const reconnecting = hasOpenedSocket;
        hasOpenedSocket = true;
        if (reconnecting) {
          void reload();
          void refreshUsage();
          void refreshConversationCheckpoints(conversation.id);
          return;
        }
        // 首次 HTTP 加载失败时，实时连接建立后补试一次；成功时不重复请求相同历史。
        void initialHistoryLoad.then((loaded) => {
          if (!loaded && isCurrentConversation()) void reload();
        });
      };
      socket.onmessage = (raw) => {
        if (!isCurrentConversation()) return;
        const event = JSON.parse(raw.data) as Event;
        const isVisible = historyVisibilityRef.current.isVisible;
        const eventVisible = !isVisible || isVisible(event.createdAt);
        if (eventVisible && (event.type === "approval.pending" || event.type === "ask.pending")) {
          const key = interactionKey(event);
          if (key) livePendingInteractions.set(event.id, key);
          setPendingInteractionIds((ids) => ids && !ids.has(event.id) ? new Set(ids).add(event.id) : ids);
        }
        if (eventVisible && event.type !== "approval.pending" && event.type !== "ask.pending" &&
          (event.type.startsWith("approval.") || event.type.startsWith("ask."))) {
          const key = interactionKey(event);
          if (key) {
            for (const [id, pendingKey] of livePendingInteractions) {
              if (pendingKey === key) livePendingInteractions.delete(id);
            }
          }
        }
        if (eventVisible) setEvents((old) => old.some((item) => item.id === event.id) ? old : [...old, event]);
        if (event.type === "assistant.message") {
          const m = asRecord(event.payload);
          if (typeof m.id === "string" && typeof m.content === "string") {
            const canonicalID = String(m.id);
            const canonicalContent = String(m.content);
            const canonicalRunID = event.runId;
            const canonicalParent = typeof m.parentToolUseId === "string" ? m.parentToolUseId : "";
            const canonicalCreatedAt = typeof m.createdAt === "string" ? m.createdAt : event.createdAt;
            if (isVisible && !isVisible(canonicalCreatedAt)) return;
            const canonicalParts = mediaParts(m.parts);
            recordAssistantOutput(canonicalRunID, canonicalContent, canonicalParts, canonicalParent);
            setMessages((old) => {
              const filtered = old.filter((item) => {
                if (!isTemporaryMessage(item) || item.role !== "assistant") return true;
                if (item.runId !== canonicalRunID) return true;
                if ((item.parentToolUseId || "") !== canonicalParent) return true;
                if (item.content !== canonicalContent) return true;
                return false;
              });
              return mergeConversationItems(
                filtered,
                [{ id: canonicalID, runId: canonicalRunID, role: "assistant" as const, content: canonicalContent, parts: canonicalParts, parentToolUseId: canonicalParent, createdAt: canonicalCreatedAt }],
              );
            });
          }
          return;
        }
        if (!eventVisible) return;
        if (event.type === "system" && asRecord(event.payload).subtype === "init" && conversation.agentId === "codebuddy") {
          refreshCodeBuddyCommands(projectID, isCurrentConversation);
        }
        if (event.type === "assistant") {
          const content = eventMessageParts(event);
          const parentToolUseId = typeof asRecord(event.payload).parent_tool_use_id === "string" ? asRecord(event.payload).parent_tool_use_id : "";
          for (const [index, part] of content.entries()) {
            if (part?.type !== "text" || typeof part.text !== "string") continue;
            const textPart = part.text;
            recordAssistantOutput(event.runId, textPart);
            setMessages((old) => {
              const alreadyCanonical = old.some(
                (item) =>
                  item.role === "assistant" &&
                  item.runId === event.runId &&
                  (item.parentToolUseId || "") === parentToolUseId &&
                  item.content === textPart &&
                  !isTemporaryMessage(item),
              );
              if (alreadyCanonical) return old;
              return mergeConversationItems(old, [
                {
                  id: websocketAssistantMessageID(event.id, index),
                  runId: event.runId,
                  role: "assistant" as const,
                  content: textPart,
                  parentToolUseId,
                  createdAt: event.createdAt,
                },
              ]);
            });
          }
        }
        if (event.type === "usage.updated" || event.type.startsWith("run.")) {
          void refreshUsage();
        }
        if (event.type === "run.finalizing" && !finishedRunIds.current.has(event.runId)) {
          runSnapshotRequestVersion.current += 1; // Reject an idle HTTP response issued before this phase.
          setRun(event.runId);
          clearStopping();
        }
        if (event.type === "run.started" && !finishedRunIds.current.has(event.runId)) {
          setRun((active) => active || event.runId);
        }
        if (isFinishedRunEvent(event.type)) {
          const runPayload = asRecord(event.payload);
          if (typeof runPayload.interruptedMarker === "string" && runPayload.interruptedMarker) {
            const markerMessage: Message = { id: `${event.id}:interrupted`, runId: event.runId, role: "assistant", content: runPayload.interruptedMarker, createdAt: event.createdAt };
            setMessages((old) => mergeConversationItems(old, [markerMessage]));
          }
          onRunFinished(event.runId);
          // 不在这里清理 retractedMessageRuns。
          // 如果之前 stopRun 标记了撤回，需要在后续 reload 中过滤用户消息。
          // reload 完成后 recordAssistantOutput 会根据情况清理（如果有助手输出），
          // 否则 run 结束后 retractedMessageRuns 中的条目由大小限制或对话切换清理。
          rememberFinishedRun(event.runId);
          setRun((active) => active === event.runId ? "" : active);
          clearStopping();
          // 节点就是这一轮跑完后生成的，终态一到就重新拉列表：否则"刚跑完的这一轮"永远不会
          // 出现在回退入口里（新会话甚至因为列表为空而一直是灰按钮）。run.started 不必拉。
          void refreshConversationCheckpoints(conversation.id);
          const sameRun = lastReloadRunID.current === event.runId;
          const recentReload = Date.now() - lastReloadRequestedAt.current < 500;
          if (!sameRun || !recentReload) {
            void reload(event.runId);
          }
        }
      };
      socket.onerror = () => {
        // onclose fires after this, handling reconnection
      };
      socket.onclose = (closeEvent) => {
        if (!isCurrentConversation()) return;
        if (closeEvent.code === 1000) return;
        const maxAttempts = 12;
        if (reconnectAttempts >= maxAttempts) {
          fail("实时连接已断开，请刷新页面重新建立连接。");
          clearStopping();
          // 这里不能凭"连接断了"就清空 run：后端很可能还在跑，清掉会让停止按钮消失、
          // 页面显示成空闲，用户除了刷新没有别的办法。reload 会按服务端 activeRunId
          // 给出权威答案；它自己失败时保留旧值，至少停止按钮还在。
          void reload();
          return;
        }
        const delay = Math.min(500 * Math.pow(2, reconnectAttempts - 1), 15_000);
        reconnectTimer = setTimeout(connect, delay);
      };
    };

    // 历史消息不应依赖实时连接。WebSocket 建立慢或不可用时，仍要立即显示已持久化内容。
    pollHistoryRef.current = () => reload(undefined, true);
    const initialHistoryLoad = reload();
    connect();

    return () => {
      cancelled = true;
      pollHistoryRef.current = null;
      abort.abort();
      olderHistoryRequestRef.current?.abort();
      if (reconnectTimer) clearTimeout(reconnectTimer);
      try { socket.close(); } catch { /* already closed */ }
    };
  }, [conversationID, conversationRef, projectIDRef, projectApi, fail, timeline, retractedMessageRuns,
    clearStopping, onRewindDetected, onRunFinished, recordAssistantOutput, refreshCodeBuddyCommands,
    refreshConversationCheckpoints, refreshUsage]);

  const prevRunPollVisible = useRef(documentVisible);
  useEffect(() => {
    const becameVisible = documentVisible && !prevRunPollVisible.current;
    prevRunPollVisible.current = documentVisible;
    if (!conversationID) return undefined;
    if (!documentVisible) return undefined;
    // A remote dispatch may be missed even when the local run appears idle.
    const poll = () => pollHistoryRef.current?.();
    if (becameVisible) void poll();
    const interval = window.setInterval(() => { void poll(); }, 15_000);
    return () => window.clearInterval(interval);
  }, [documentVisible, conversationID]);

  async function loadOlderPage(historyCursor: string, prepareScroll: () => (isCurrent: () => boolean) => void): Promise<boolean> {
    const { setMessages, setEvents, setPagination, setLoadingOlderHistory, historyVisibilityRef,
      olderHistoryRequestRef, pagedBackRef } = timeline;
    if (!conversationID || !historyCursor || olderHistoryRequestRef.current) return false;
    const visibilityAtRequest = historyVisibilityRef.current;
    const abort = new AbortController();
    olderHistoryRequestRef.current = abort;
    const restoreScroll = prepareScroll();
    const isCurrent = () => conversationRef.current?.id === conversationID && historyVisibilityRef.current === visibilityAtRequest;
    setLoadingOlderHistory(true);
    try {
      const data = await projectApi<ConversationReplayPage>(`/api/conversations/${conversationID}?limit=400&cursor=${encodeURIComponent(historyCursor)}`, { signal: abort.signal, cache: "no-store" });
      if (abort.signal.aborted || !isCurrent()) return false;
      data.messages.forEach((message) => { if (message.role === "assistant") recordAssistantOutput(message.runId || "", message.content, mediaParts(message.parts), message.parentToolUseId); });
      // 过滤掉被撤回的用户消息
      const olderMessages = data.messages.filter((message) => !(message.role === "user" && message.runId && retractedMessageRuns.current.has(message.runId)));
      const { messagesCutoff, messagesVisibleAfter } = visibilityAtRequest;
      setMessages((current) => mergeConversationItems(dropAfterCutoff(olderMessages, messagesCutoff, messagesVisibleAfter), current));
      setEvents((current) => mergeConversationItems(dropAfterCutoff(data.events, messagesCutoff, messagesVisibleAfter), current));
      setPagination(data);
      // 从这一刻起游标不再是"最新一页的边界"，最新页回包不许再覆盖它。
      pagedBackRef.current = true;
      restoreScroll(isCurrent);
      return true;
    } catch (cause) {
      if (!abort.signal.aborted && conversationRef.current?.id === conversationID) fail(cause instanceof Error ? cause.message : "无法加载更早的会话历史");
      return false;
    } finally {
      if (olderHistoryRequestRef.current === abort) {
        olderHistoryRequestRef.current = null;
        setLoadingOlderHistory(false);
      }
    }
  }

  return loadOlderPage;
}
