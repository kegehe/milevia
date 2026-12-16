import { api } from "../../lib/api";

type PendingWrite = { identity: string; key: string; body: string };
type Storage = Pick<globalThis.Storage, "getItem" | "setItem">;
const prefix = "milevia.supervision.write:";
// Mirror pending requests for this page if browser storage becomes unavailable.
// A null override also prevents a failed cleanup from reviving an old request.
const requestCache = new Map<string, string | null>();

function updateRequestStorage(name: string, value: string | null) {
  requestCache.set(name, value);
  try {
    if (value === null) {
      globalThis.sessionStorage.removeItem(name);
      requestCache.delete(name);
    } else globalThis.sessionStorage.setItem(name, value);
  } catch { /* The current page can continue using the cached value. */ }
}

const requestStorage: Storage = {
  getItem(name) {
    if (requestCache.has(name)) return requestCache.get(name) ?? null;
    try {
      const value = globalThis.sessionStorage.getItem(name);
      if (value !== null) requestCache.set(name, value);
      return value;
    }
    catch { return null; }
  },
  setItem: updateRequestStorage,
};

function pendingSupervisionWrites(storage: Storage, name: string): PendingWrite[] {
  try {
    const saved: unknown = JSON.parse(storage.getItem(name) ?? "null");
    return (Array.isArray(saved) ? saved : [saved]).filter((item): item is PendingWrite =>
      typeof item?.identity === "string" && typeof item.key === "string" && typeof item.body === "string");
  } catch {
    return [];
  }
}

// Retain the exact body and key after an ambiguous network failure. A refreshed
// stateVersion must not turn "retry" into a second instruction or new session.
export function prepareSupervisionWrite(storage: Storage, path: string, method: string, value: unknown): PendingWrite {
  const body = JSON.stringify(value);
  const identity = JSON.stringify(value && typeof value === "object" && !Array.isArray(value)
    ? Object.fromEntries(Object.entries(value).filter(([name]) => name !== "stateVersion")) : value);
  const name = prefix + method + " " + path;
  const saved = pendingSupervisionWrites(storage, name);
  const previous = saved.find(item => item.identity === identity);
  if (previous) return previous;
  // LAN HTTP pages may lack randomUUID; this is a deduplication ID, not a token.
  const key = globalThis.crypto?.randomUUID?.() ?? `supervision-${Date.now()}-${Math.random().toString(36).slice(2)}-${Math.random().toString(36).slice(2)}`;
  const pending = { identity, key, body };
  storage.setItem(name, JSON.stringify([...saved, pending]));
  return pending;
}

export async function sendSupervisionWrite<T>(path: string, method: "POST" | "PUT", value: unknown, send: (pending: PendingWrite) => Promise<T>): Promise<T> {
  const name = prefix + method + " " + path;
  const pending = prepareSupervisionWrite(requestStorage, path, method, value);
  const clear = () => {
    // A late response cannot remove a newer request's receipt.
    const saved = pendingSupervisionWrites(requestStorage, name);
    const remaining = saved.filter(item => item.key !== pending.key);
    if (remaining.length === saved.length) return;
    updateRequestStorage(name, remaining.length ? JSON.stringify(remaining) : null);
  };
  try {
    const result = await send(pending);
    clear();
    return result;
  } catch (cause) {
    const status = (cause as { status?: number } | null)?.status;
    if (status && status >= 400 && status < 500 && status !== 408) clear();
    throw cause;
  }
}

export function supervisionWrite<T = unknown>(path: string, method: "POST" | "PUT", value: unknown): Promise<T> {
  return sendSupervisionWrite(path, method, value, pending => api<T>(path, { method, body: pending.body, headers: { "Idempotency-Key": pending.key } }));
}
