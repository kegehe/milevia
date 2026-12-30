export const MAX_OPEN_CONVERSATION_TABS = 12;
const MAX_CLOSED_CONVERSATION_IDS = 200;

export type ConversationActivityPosition = {
  createdAt: string;
  id: string;
};

export type ConversationTabSummary = {
  title: string;
  agentId: string;
  phase: string;
  queuedCount: number;
  latestReply?: ConversationActivityPosition;
  hasUnreadReply: boolean;
};

const tabPhases: Record<string, { icon: string; label: string }> = {
  waiting_answer: { icon: "?", label: "待回答" },
  waiting_approval: { icon: "…", label: "待审批" },
  running: { icon: "▶", label: "运行中" },
  queued: { icon: "◷", label: "排队中" },
  finalizing: { icon: "◩", label: "收尾中" },
  completed: { icon: "✓", label: "已完成" },
  failed: { icon: "!", label: "执行失败" },
  stopped: { icon: "■", label: "已停止" },
  interrupted: { icon: "Ⅱ", label: "已中断" },
  cancelled: { icon: "×", label: "已取消" },
  archived: { icon: "▣", label: "已归档" },
  idle: { icon: "○", label: "空闲" },
  syncing: { icon: "…", label: "同步中" },
};

export function conversationTabStatus(summary: ConversationTabSummary | undefined, fallback?: string) {
  const phase = summary?.phase ?? (fallback === "running" || fallback === "archived" ? fallback : "syncing");
  const status = tabPhases[phase] ?? tabPhases.syncing;
  const queued = summary?.queuedCount ?? 0;
  const detail = queued > 0 && phase !== "queued" ? `${status.label}，另有 ${queued} 条排队中` : status.label;
  return { ...status, phase, detail };
}

export type ConversationTabsState = {
  openConversationIds: string[];
  activeConversationId: string | null;
  readPositions: Record<string, ConversationActivityPosition>;
  latestPositions: Record<string, ConversationActivityPosition | null>;
  unreadConversationIds: string[];
};

type StorageLike = Pick<Storage, "getItem" | "setItem">;

const tabListeners = new Map<string, Set<() => void>>();

function storageKey(projectId: string): string {
  return `milevia.conversation-tabs.v1:${encodeURIComponent(projectId)}`;
}

function closedStorageKey(projectId: string): string {
  return `milevia.closed-conversations.v1:${encodeURIComponent(projectId)}`;
}

const emptyState = (): ConversationTabsState => ({ openConversationIds: [], activeConversationId: null, readPositions: {}, latestPositions: {}, unreadConversationIds: [] });

function validPosition(value: unknown): ConversationActivityPosition | null {
  if (!value || typeof value !== "object") return null;
  const record = value as Record<string, unknown>;
  return typeof record.createdAt === "string" && record.createdAt && typeof record.id === "string" && record.id
    ? { createdAt: record.createdAt, id: record.id }
    : null;
}

function positionsForOpenTabs(value: unknown, openConversationIds: string[]): Record<string, ConversationActivityPosition> {
  if (!value || typeof value !== "object") return {};
  const positions: Record<string, ConversationActivityPosition> = {};
  const record = value as Record<string, unknown>;
  openConversationIds.forEach((id) => {
    const position = validPosition(record[id]);
    if (position) positions[id] = position;
  });
  return positions;
}

function validState(value: unknown): ConversationTabsState | null {
  if (!value || typeof value !== "object") return null;
  const record = value as Record<string, unknown>;
  if (!Array.isArray(record.openConversationIds) || !record.openConversationIds.every((id) => typeof id === "string" && id.length > 0)) return null;
  const openConversationIds = [...new Set(record.openConversationIds)].slice(0, MAX_OPEN_CONVERSATION_TABS);
  const activeConversationId = typeof record.activeConversationId === "string" && openConversationIds.includes(record.activeConversationId)
    ? record.activeConversationId
    : openConversationIds[0] || null;
  // 旧版本保存的是任意事件的位置。保留打开顺序和选择，用第一份回复摘要重新建立基线。
  if (record.cursorKind !== "reply") return { ...emptyState(), openConversationIds, activeConversationId };
  const readPositions = positionsForOpenTabs(record.readPositions, openConversationIds);
  const latestPositions: ConversationTabsState["latestPositions"] = positionsForOpenTabs(record.latestPositions, openConversationIds);
  const savedPositions = record.latestPositions as Record<string, unknown> | undefined;
  for (const id of openConversationIds) {
    if (savedPositions?.[id] === null) latestPositions[id] = null;
  }
  const unreadConversationIds = Array.isArray(record.unreadConversationIds)
    ? [...new Set(record.unreadConversationIds.filter((id): id is string => typeof id === "string" && openConversationIds.includes(id)))]
    : [];
  return { openConversationIds, activeConversationId, readPositions, latestPositions, unreadConversationIds };
}

export function readConversationTabs(projectId: string, storage: StorageLike | null = typeof window === "undefined" ? null : window.sessionStorage): ConversationTabsState {
  if (!storage || !projectId) return emptyState();
  try {
    return validState(JSON.parse(storage.getItem(storageKey(projectId)) || "null")) || emptyState();
  } catch {
    return emptyState();
  }
}

export function writeConversationTabs(projectId: string, state: ConversationTabsState, storage: StorageLike | null = typeof window === "undefined" ? null : window.sessionStorage): void {
  if (!storage || !projectId) return;
  storage.setItem(storageKey(projectId), JSON.stringify({ ...state, cursorKind: "reply" }));
  tabListeners.get(projectId)?.forEach((listener) => listener());
}

export function readClosedConversationIds(projectId: string, storage: StorageLike | null = typeof window === "undefined" ? null : window.sessionStorage): string[] {
  if (!storage || !projectId) return [];
  try {
    const value = JSON.parse(storage.getItem(closedStorageKey(projectId)) || "null");
    return Array.isArray(value) ? [...new Set(value.filter((id): id is string => typeof id === "string" && id.length > 0))] : [];
  } catch {
    return [];
  }
}

export function markConversationTabClosed(projectId: string, conversationId: string, storage: StorageLike | null = typeof window === "undefined" ? null : window.sessionStorage): void {
  if (!storage || !projectId || !conversationId) return;
  const ids = readClosedConversationIds(projectId, storage).filter((id) => id !== conversationId);
  ids.push(conversationId);
  // Keep this auxiliary session state bounded even when a project has a long
  // history of short-lived conversations.
  storage.setItem(closedStorageKey(projectId), JSON.stringify(ids.slice(-MAX_CLOSED_CONVERSATION_IDS)));
}

export function clearConversationTabClosed(projectId: string, conversationId: string, storage: StorageLike | null = typeof window === "undefined" ? null : window.sessionStorage): void {
  if (!storage || !projectId || !conversationId) return;
  const ids = readClosedConversationIds(projectId, storage).filter((id) => id !== conversationId);
  storage.setItem(closedStorageKey(projectId), JSON.stringify(ids));
}

export function subscribeConversationTabs(projectId: string, listener: () => void): () => void {
  if (!projectId) return () => undefined;
  let listeners = tabListeners.get(projectId);
  if (!listeners) {
    listeners = new Set();
    tabListeners.set(projectId, listeners);
  }
  listeners.add(listener);
  return () => {
    listeners?.delete(listener);
    if (listeners?.size === 0) tabListeners.delete(projectId);
  };
}

export function openConversationTab(state: ConversationTabsState, conversationId: string): ConversationTabsState | null {
  if (!conversationId) return state;
  if (state.openConversationIds.includes(conversationId)) return { ...state, activeConversationId: conversationId };
  if (state.openConversationIds.length >= MAX_OPEN_CONVERSATION_TABS) return null;
  return { ...state, openConversationIds: [...state.openConversationIds, conversationId], activeConversationId: conversationId };
}

export function closeConversationTab(state: ConversationTabsState, conversationId: string): ConversationTabsState {
  const index = state.openConversationIds.indexOf(conversationId);
  if (index < 0) return state;
  const openConversationIds = state.openConversationIds.filter((id) => id !== conversationId);
  const activeConversationId = state.activeConversationId === conversationId
    ? openConversationIds[index] || openConversationIds[index - 1] || null
    : state.activeConversationId;
  const { [conversationId]: _readPosition, ...readPositions } = state.readPositions;
  const { [conversationId]: _latestPosition, ...latestPositions } = state.latestPositions;
  return { ...state, openConversationIds, activeConversationId, readPositions, latestPositions, unreadConversationIds: state.unreadConversationIds.filter((id) => id !== conversationId) };
}

export function recordConversationActivity(state: ConversationTabsState, conversationId: string, latestPosition: ConversationActivityPosition | null, hasUnreadReply: boolean, readImmediately: boolean): ConversationTabsState {
  if (!state.openConversationIds.includes(conversationId)) return state;
  const previous = state.latestPositions[conversationId];
  const alreadyUnread = state.unreadConversationIds.includes(conversationId);
  const sameReply = previous === latestPosition || (previous != null && previous.id === latestPosition?.id);
  if (sameReply && (!readImmediately || !alreadyUnread)) return state;

  // undefined 表示尚未同步，null 表示已经同步过且没有回复。首次同步用历史回复建立已读位置。
  const firstSnapshot = previous === undefined && !state.readPositions[conversationId];
  const latestPositions = { ...state.latestPositions, [conversationId]: latestPosition };
  const readPositions = { ...state.readPositions };
  const unread = new Set(state.unreadConversationIds);
  if (!latestPosition || firstSnapshot || readImmediately || !hasUnreadReply) {
    if (latestPosition) readPositions[conversationId] = latestPosition;
    else delete readPositions[conversationId];
    unread.delete(conversationId);
  } else {
    unread.add(conversationId);
  }
  return { ...state, readPositions, latestPositions, unreadConversationIds: [...unread] };
}

export function markConversationTabRead(state: ConversationTabsState, conversationId: string): ConversationTabsState {
  const latestPosition = state.latestPositions[conversationId];
  if (!state.unreadConversationIds.includes(conversationId)) return state;
  const readPositions = latestPosition ? { ...state.readPositions, [conversationId]: latestPosition } : state.readPositions;
  return { ...state, readPositions, unreadConversationIds: state.unreadConversationIds.filter((id) => id !== conversationId) };
}
