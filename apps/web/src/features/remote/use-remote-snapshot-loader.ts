import { useCallback, useRef } from "react";
import { isCurrentRemoteRequest } from "./remote-request-guard";

export type SnapshotWithRevision = { snapshotRevision: number };
export type SnapshotFetchOutcome = "updated" | "unchanged" | "failed" | "skipped";
export type SnapshotFetchResult<S> = { outcome: SnapshotFetchOutcome; snapshot: S | null; reason?: string };
export type SnapshotLoadOptions = { force?: boolean; instanceId?: string; silent?: boolean; cacheOnly?: boolean; cacheFirst?: boolean; background?: boolean };

type MutableNumber = { current: number };

export type RemoteSnapshotLoaderOptions<S extends SnapshotWithRevision> = {
  instanceID: () => string;
  readToken: () => string;
  scopeKey?: unknown;
  request: (path: string) => Promise<S & { unchanged?: boolean }>;
  requestPath: (instanceID: string, baseline: number, force: boolean) => string;
  normalize: (value: S & { unchanged?: boolean }) => S;
  mergeSnapshot: (snapshot: S, baseline: number) => S;
  setSnapshot: (snapshot: S, instanceID: string) => void;
  reportError: (message: string) => void;
  readCache: (instanceID: string) => string | null;
  writeCache: (instanceID: string, snapshot: S) => void;
  unavailableMessage: string;
  cacheFailureMessage?: string;
};

// Kept outside React so request races and cache fallback can be tested without
// rendering a component. The refs belong to the hook and are invalidated when
// the selected remote instance changes.
export function createRemoteSnapshotLoader<S extends SnapshotWithRevision>(
  options: () => RemoteSnapshotLoaderOptions<S>,
  revisionRef: MutableNumber,
  generationRef: MutableNumber,
) {
  let inFlight: {
    target: string;
    token: string;
    scope: unknown;
    generation: number;
    force: boolean;
    promise: Promise<SnapshotFetchResult<S>>;
    followUp?: Promise<SnapshotFetchResult<S>>;
  } | undefined;
  const load = async (loadOptions?: SnapshotLoadOptions): Promise<SnapshotFetchResult<S>> => {
    const current = options();
    const selectedInstanceID = current.instanceID();
    const target = loadOptions?.instanceId || selectedInstanceID;
    if (!target) return { outcome: "skipped", snapshot: null };
    const requestGeneration = ++generationRef.current;
    const requestToken = current.readToken();
    const requestScope = current.scopeKey;
    let baseline = loadOptions?.instanceId && loadOptions.instanceId !== selectedInstanceID ? -1 : revisionRef.current;
    const restoreCachedSnapshot = (reason?: string, warn = true): SnapshotFetchResult<S> => {
      try {
        const cached = current.readCache(target);
        if (cached) {
          const cachedSnapshot = current.normalize(JSON.parse(cached) as S);
          if (cachedSnapshot.snapshotRevision > baseline) {
            const merged = current.mergeSnapshot(cachedSnapshot, Number.NEGATIVE_INFINITY);
            baseline = cachedSnapshot.snapshotRevision;
            revisionRef.current = baseline;
            current.setSnapshot(merged, target);
            if (warn && !loadOptions?.silent) current.reportError("当前显示的是最近一次同步快照");
            return { outcome: "failed", snapshot: merged, reason: current.cacheFailureMessage || current.unavailableMessage };
          }
        }
      } catch { /* 缓存不可用时保留网络错误。 */ }
      if (reason && !loadOptions?.silent) current.reportError(reason);
      return { outcome: "failed", snapshot: null, reason: reason || current.unavailableMessage };
    };

    // 实例列表已有网络错误，先显示缓存，等待列表恢复后再同步快照。
    if (loadOptions?.cacheOnly) return restoreCachedSnapshot();
    const cached = loadOptions?.cacheFirst ? restoreCachedSnapshot(undefined, false).snapshot : null;
    try {
      const response = await current.request(current.requestPath(target, baseline, loadOptions?.force === true));
      if (!isCurrentRemoteRequest(requestGeneration, generationRef.current, requestToken, options().readToken()) || requestScope !== options().scopeKey) {
        return { outcome: "skipped", snapshot: null };
      }
      if (response?.unchanged) {
        current.reportError("");
        return { outcome: "unchanged", snapshot: null };
      }
      const snapshot = current.normalize(response);
      if (requestGeneration === generationRef.current && snapshot.snapshotRevision >= baseline) {
        const merged = current.mergeSnapshot(snapshot, baseline);
        revisionRef.current = snapshot.snapshotRevision;
        current.setSnapshot(merged, target);
        try {
          // 恢复时会重新解析服务端事件并合并本地状态。缓存已渲染的通知会丢失
          // type/payload，还会把临时消息与未确认的 stderr 写进持久缓存。
          current.writeCache(target, snapshot);
        } catch { /* 本地存储配额不足时，继续显示已取得的新快照。 */ }
        return { outcome: merged.snapshotRevision > baseline ? "updated" : "unchanged", snapshot: merged };
      }
      const reason = "云端快照比手机已同步的版本旧，正在等待电脑重新同步";
      if (!loadOptions?.silent) current.reportError(reason);
      return { outcome: "failed", snapshot: null, reason };
    } catch (cause) {
      if (!isCurrentRemoteRequest(requestGeneration, generationRef.current, requestToken, options().readToken()) || requestScope !== options().scopeKey) {
        return { outcome: "skipped", snapshot: null };
      }
      const reason = cause instanceof Error ? cause.message : current.unavailableMessage;
      if (cached) {
        if (!loadOptions?.silent) current.reportError("当前显示的是最近一次同步快照");
        return { outcome: "failed", snapshot: cached, reason };
      }
      return restoreCachedSnapshot(reason);
    }
  };

  const loadSnapshot = (loadOptions?: SnapshotLoadOptions): Promise<SnapshotFetchResult<S>> => {
    const current = options();
    const target = loadOptions?.instanceId || current.instanceID();
    const token = current.readToken();
    const scope = current.scopeKey;
    // SSE 和定时轮询可能比快照回包更快。后台请求复用在途结果，下一次轮询会继续对账。
    if (loadOptions?.background && inFlight?.target === target && inFlight.token === token &&
      inFlight.scope === scope && inFlight.generation === generationRef.current) {
      const request = inFlight;
      if (!loadOptions.force || request.force) return request.promise;
      // 有条件的响应可能只返回 unchanged。等它落地后再补一次强制读取。
      request.followUp ??= request.promise.then(() => {
        const latest = options();
        if (latest.instanceID() !== target || latest.scopeKey !== scope ||
          !isCurrentRemoteRequest(request.generation, generationRef.current, token, latest.readToken())) {
          return { outcome: "skipped", snapshot: null };
        }
        return loadSnapshot(loadOptions);
      });
      return request.followUp;
    }
    const promise = load(loadOptions);
    const request = { target, token, scope, generation: generationRef.current, force: loadOptions?.force === true, promise };
    inFlight = request;
    const clear = () => { if (inFlight === request) inFlight = undefined; };
    void promise.then(clear, clear);
    return promise;
  };
  return loadSnapshot;
}

export function useRemoteSnapshotLoader<S extends SnapshotWithRevision>(options: RemoteSnapshotLoaderOptions<S>) {
  const revisionRef = useRef(-1);
  const generationRef = useRef(0);
  const optionsRef = useRef(options);
  optionsRef.current = options;
  const loadRef = useRef(createRemoteSnapshotLoader(() => optionsRef.current, revisionRef, generationRef));
  const resetSnapshotRevision = useCallback(() => {
    // Invalidate a request from the previous instance before its completion can
    // update the new instance's screen.
    generationRef.current += 1;
    revisionRef.current = -1;
  }, []);
  return { loadSnapshot: loadRef.current, snapshotRevisionRef: revisionRef, resetSnapshotRevision };
}
