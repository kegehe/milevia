import { asRecord } from "../../lib/api";
import { latestCheckpointVisibility, type CheckpointVisibility } from "../../lib/conversation-cutoff";
import { isPendingConversationID } from "../../lib/conversation-mutations";

export type ConversationHistoryPage<M> = CheckpointVisibility & { messages: M[]; nextCursor: string; pageSize?: number; hasMore: boolean; loading: boolean; error: string };
export type HistoryState<M, I> = {
  pages: Record<string, ConversationHistoryPage<M>>;
  directory: I[] | null;
  directoryProjectID: string;
  directoryCursor: string;
  directoryLoading: boolean;
  directoryError: string;
};
export type HistoryAdapters<M, I> = {
  request: (projectID: string, conversationID: string, op: string, params: Record<string, string>, timeoutMs: number, signal?: AbortSignal) => Promise<{ ok: boolean; status?: number; error?: string; data?: unknown }>;
  messages: (value: unknown) => M[];
  index: (value: unknown) => I | null;
  merge: (previous: M[], next: M[]) => M[];
  // filterRewound 把"会话回退节点"的可见性套用在这份历史页上：分页缓存是**本地**的，
  // 电脑端（或另一台手机）回退之后，这里存着的被丢掉的那几轮不会自己消失。服务端每份
  // history 回包都带 messagesCutoff / messagesVisibleAfter，用它把缓存里被回退掉的条目滤掉。
  // 不传就不滤（老调用方）。
  filterRewound?: (messages: M[], cutoff: string | undefined, visibleAfter: string | undefined) => M[];
};

// 一个控制器只服务一台设备上的一个项目。请求不能在 await 后换用新设备的适配器。
export function createMobileConversationHistory<M, I>(options: HistoryAdapters<M, I> & {
  isCurrent: () => boolean;
}) {
  let state: HistoryState<M, I> = { pages: {}, directory: null, directoryProjectID: "", directoryCursor: "", directoryLoading: false, directoryError: "" };
  let active = true;
  let generation = 0;
  let directoryGeneration = 0;
  const listeners = new Set<() => void>();
  const loads = new Map<string, { controller: AbortController; promise: Promise<void> }>();
  let directoryRequest: AbortController | undefined;
  const current = (epoch: number) => active && generation === epoch && options.isCurrent();
  const publish = (patch: Partial<HistoryState<M, I>>) => {
    state = { ...state, ...patch };
    listeners.forEach((listener) => listener());
  };
  const updatePage = (id: string, patch: Partial<ConversationHistoryPage<M>>) => {
    const previous = state.pages[id] || { messages: [], nextCursor: "", hasMore: false, loading: false, error: "" };
    publish({ pages: { ...state.pages, [id]: { ...previous, ...patch } } });
  };
  const load = (projectID: string, conversationID: string, cursor = "", initialPageSize = 50, restart = false): Promise<void> => {
    const epoch = generation;
    if (!current(epoch) || !projectID || !conversationID || isPendingConversationID(conversationID)) return Promise.resolve();
    // 同一会话的缩页重试共用一个请求。回退后的首屏可以取代在途旧页。
    const key = JSON.stringify([projectID, conversationID]);
    const pending = loads.get(key);
    if (pending && !restart) return pending.promise;
    pending?.controller.abort();
    const controller = new AbortController();
    const valid = () => current(epoch) && loads.get(key) === flight;
    const run = async () => {
      let next = cursor;
      let pageSize = cursor ? state.pages[conversationID]?.pageSize ?? initialPageSize : initialPageSize;
      try {
        while (valid()) {
          const params: Record<string, string> = { limit: String(pageSize), messagesOnly: "true" };
          if (next) params.cursor = next;
          const reply = await options.request(projectID, conversationID, "conversation.history", params, 30_000, controller.signal);
          if (!valid()) return;
          if (!reply.ok && reply.status === 413 && pageSize > 1) {
            pageSize = Math.max(1, Math.floor(pageSize / 2));
            continue;
          }
          if (!reply.ok) throw new Error(reply.error || "无法读取会话历史");
          const page = asRecord(reply.data);
          if (!Array.isArray(page.messages)) throw new Error("电脑端返回了无效的会话历史");
          const receivedBoundary = {
            messagesCutoff: typeof page?.messagesCutoff === "string" ? page.messagesCutoff : undefined,
            messagesVisibleAfter: typeof page?.messagesVisibleAfter === "string" ? page.messagesVisibleAfter : undefined,
          };
          const previous = state.pages[conversationID];
          const boundary = latestCheckpointVisibility(receivedBoundary, previous);
          if (boundary !== receivedBoundary) {
            throw new Error("历史回包早于当前会话，请刷新后重试");
          }
          if (next && (previous?.messagesVisibleAfter !== boundary.messagesVisibleAfter ||
            previous?.messagesCutoff !== boundary.messagesCutoff)) {
            // 旧游标可能已经跨过新版的首屏，必须从首屏重新查询。
            updatePage(conversationID, { ...boundary, messages: [], nextCursor: "", hasMore: false });
            next = "";
            continue;
          }
          const merged = options.merge(next ? previous?.messages || [] : [], options.messages(page?.messages));
          const messages = options.filterRewound ? options.filterRewound(merged, boundary?.messagesCutoff, boundary?.messagesVisibleAfter) : merged;
          const nextCursor = typeof page?.nextCursor === "string" ? page.nextCursor : "";
          const hasMore = page?.hasMoreMessages === true && Boolean(nextCursor);
          if (hasMore && nextCursor === next) throw new Error("电脑端返回了重复的历史游标，请稍后重试");
          updatePage(conversationID, {
            messages,
            messagesCutoff: boundary?.messagesCutoff,
            messagesVisibleAfter: boundary?.messagesVisibleAfter,
            nextCursor, pageSize, hasMore, loading: false, error: "",
          });
          return;
        }
      } catch (cause) {
        if (valid()) updatePage(conversationID, { loading: false, error: cause instanceof Error ? cause.message : "无法读取会话历史" });
      }
    };
    const flight = { controller, promise: Promise.resolve().then(run).finally(() => { if (loads.get(key) === flight) loads.delete(key); }) };
    loads.set(key, flight);
    updatePage(conversationID, { loading: true, error: "", nextCursor: cursor });
    return flight.promise;
  };
  const loadDirectory = async (projectID: string, cursor = "") => {
    const epoch = generation;
    if (!current(epoch) || !projectID) return;
    directoryRequest?.abort();
    const controller = new AbortController();
    directoryRequest = controller;
    const requestGeneration = ++directoryGeneration;
    const valid = () => current(epoch) && directoryGeneration === requestGeneration;
    publish({ directoryLoading: true, directoryError: "" });
    try {
      const reply = await options.request(projectID, "", "conversation.list", cursor ? { limit: "100", cursor } : { limit: "100" }, 20_000, controller.signal);
      if (!valid()) return;
      if (!reply.ok) throw new Error(reply.error || "无法读取电脑端会话目录");
      const page = asRecord(reply.data);
      if (!Array.isArray(page.items)) throw new Error("电脑端返回了无效的会话目录");
      const nextCursor = typeof page?.nextCursor === "string" ? page.nextCursor : "";
      if (nextCursor && nextCursor === cursor) throw new Error("电脑端返回了重复的会话目录游标，请稍后重试");
      const collected = cursor && state.directoryProjectID === projectID ? [...(state.directory ?? [])] : [];
      for (const entry of page.items) {
        const item = options.index(entry);
        if (item) collected.push(item);
      }
      publish({ directory: collected, directoryProjectID: projectID, directoryCursor: nextCursor });
    } catch (cause) {
      if (valid()) publish({ directoryError: cause instanceof Error ? cause.message : "无法读取电脑端会话目录" });
    } finally {
      if (valid()) {
        directoryRequest = undefined;
        publish({ directoryLoading: false });
      }
    }
  };
  return {
    getSnapshot: () => state,
    subscribe: (listener: () => void) => { listeners.add(listener); return () => { listeners.delete(listener); }; },
    load, reload: (projectID: string, conversationID: string) => load(projectID, conversationID, "", 50, true), loadDirectory,
    activate: () => { active = true; },
    dispose: () => {
      active = false;
      generation += 1;
      directoryRequest?.abort();
      directoryRequest = undefined;
      for (const { controller } of loads.values()) controller.abort();
      loads.clear();
    },
  };
}
