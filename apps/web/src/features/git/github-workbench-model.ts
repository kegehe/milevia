import type { APIError } from "../../lib/api";

export type GitHubRequest = <T>(path: string, init?: RequestInit) => Promise<T>;
export type GitHubRemote = { name: string; repo: string };
export type GitHubSourcePush = { remote: string; branch: string; setUpstream: boolean; head: string; repo: string };
export type GitHubRunTarget = { runId: number; jobId?: number };
export type GitHubPull = {
  number: number;
  title: string;
  draft: boolean;
  state?: string;
  merged_at?: string | null;
  head: { ref: string; sha: string; repo?: { full_name: string } | null };
  base: { ref: string };
};
export type GitHubRun = {
  id: number;
  name: string;
  displayTitle?: string;
  event: string;
  status: string;
  conclusion?: string;
  headBranch?: string;
  headSHA?: string;
  htmlURL?: string;
  createdAt?: string;
  runNumber: number;
  runAttempt: number;
  pullRequests?: { number: number; repoURL: string }[];
};

const pendingWrites = new Map<string, string>();

// Retain the request ID across panel remounts and reloads. Persist only the
// fingerprint and ID, since review text and workflow inputs can be sensitive.
export async function githubWriteReceipt(path: string, payload: unknown) {
  const [pathname, query] = path.split("?", 2);
  const repo = new URLSearchParams(query).get("repo");
  // Multiple remote names and projects can point at the same GitHub resource.
  const resource = repo ? [repo.toLowerCase(), pathname.replace(/^\/api\/projects\/[^/]+\/github\//, "")] : [path];
  const hash = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(JSON.stringify([resource, payload])));
  const fingerprint = Array.from(new Uint8Array(hash), (byte) => byte.toString(16).padStart(2, "0")).join("");
  const key = "milevia:github-write:" + fingerprint;
  let id = pendingWrites.get(key);
  try {
    id ||= sessionStorage.getItem(key) || undefined;
  } catch {
    // Keep in-memory deduplication if the webview blocks session storage.
  }
  if (!id) {
    id = crypto.randomUUID();
    try { sessionStorage.setItem(key, id); } catch { /* in-memory fallback */ }
  }
  pendingWrites.set(key, id);
  return {
    id,
    acknowledge() {
      if (pendingWrites.get(key) === id) pendingWrites.delete(key);
      try {
        if (sessionStorage.getItem(key) === id) sessionStorage.removeItem(key);
      } catch { /* in-memory fallback */ }
    },
  };
}

export function githubAPIError(cause: unknown): APIError {
  return (cause instanceof Error ? cause : new Error("请求失败，请重试。")) as APIError;
}

export function githubOperationError(cause: unknown): string {
  const error = githubAPIError(cause);
  if (error.status && error.status < 500) return error.message;
  return "操作结果尚未确认。请先刷新，核对 GitHub 上的实际状态。";
}
