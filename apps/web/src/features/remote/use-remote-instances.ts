import { useCallback, useRef, useState } from "react";

export type RemoteInstance = {
  instanceId: string;
  name: string;
  status: string;
  lastSeenAt?: string;
};

export type InstanceLoadResult<T extends RemoteInstance> = {
  instances: T[];
  outcome: "ok" | "failed" | "superseded";
  reason?: string;
};

type InstanceSelection<T extends RemoteInstance> = {
  token: string;
  scopeKey: unknown;
  instances: T[];
  instanceID: string;
};

function selectionFor<T extends RemoteInstance>(selection: InstanceSelection<T> | null, token: string, scopeKey: unknown) {
  return selection?.token === token && selection.scopeKey === scopeKey ? selection : null;
}

export function useRemoteInstances<T extends RemoteInstance>(options: {
  activeToken: string;
  readToken: () => string;
  readCachedInstanceID: (token: string) => string;
  scopeKey?: unknown;
  request: () => Promise<T[]>;
  patchDevice: (token: string, value: { instanceId: string; name: string; status: string; lastSeenAt: string }) => unknown;
  reportError: (message: string) => void;
}) {
  const [selection, setSelection] = useState<InstanceSelection<T> | null>(null);
  const activeSelection = selectionFor(selection, options.activeToken, options.scopeKey);
  const requestGenerationRef = useRef(0);
  const optionsRef = useRef(options);
  optionsRef.current = options;

  const clearInstances = useCallback(() => {
    requestGenerationRef.current += 1;
    setSelection(null);
  }, []);

  const loadInstances = useCallback(async (): Promise<InstanceLoadResult<T>> => {
    const current = optionsRef.current;
    const requestGeneration = ++requestGenerationRef.current;
    const superseded: InstanceLoadResult<T> = { instances: [], outcome: "superseded" };
    const requestToken = current.readToken();
    const requestScope = current.scopeKey;
    if (!requestToken) {
      setSelection(null);
      return { instances: [], outcome: "ok" };
    }
    current.reportError("");
    try {
      const result = await current.request();
      if (requestGeneration !== requestGenerationRef.current || requestToken !== optionsRef.current.readToken() || requestScope !== optionsRef.current.scopeKey) return superseded;
      const nextInstances = Array.isArray(result) ? result : [];
      setSelection((previous) => {
        const selectedID = selectionFor(previous, requestToken, requestScope)?.instanceID;
        const instanceID = nextInstances.find((item) => item.instanceId === selectedID)?.instanceId || nextInstances[0]?.instanceId || "";
        return { token: requestToken, scopeKey: requestScope, instances: nextInstances, instanceID };
      });
      if (nextInstances.length > 0) {
        const info = nextInstances[0];
        try {
          current.patchDevice(requestToken, {
            instanceId: info.instanceId || "",
            name: info.name || "",
            status: info.status || "",
            lastSeenAt: info.lastSeenAt || "",
          });
        } catch { /* 本地设备记录写入失败时，保留已取得的实例列表。 */ }
      }
      if (!Array.isArray(result)) current.reportError("云端返回了无效的电脑实例列表");
      return { instances: nextInstances, outcome: "ok" };
    } catch (cause) {
      if (requestGeneration !== requestGenerationRef.current || requestToken !== optionsRef.current.readToken() || requestScope !== optionsRef.current.scopeKey) return superseded;
      const networkFailure = cause instanceof TypeError;
      const timedOut = cause instanceof DOMException && cause.name === "TimeoutError";
      if (networkFailure || timedOut) {
        // 断网或请求超时时，用当前令牌对应的实例 ID 读取本地快照。
        const cachedInstanceID = current.readCachedInstanceID(requestToken);
        if (cachedInstanceID) {
          setSelection((previous) => selectionFor(previous, requestToken, requestScope)?.instanceID
            ? previous
            : { token: requestToken, scopeKey: requestScope, instances: [], instanceID: cachedInstanceID });
        }
      }
      const reason = networkFailure ? "无法连接云端，请确认 keyanjia.info:8443 已放行并可访问" : cause instanceof Error ? cause.message : "无法加载电脑实例";
      current.reportError(reason);
      return { instances: [], outcome: "failed", reason };
    }
  }, []);

  // 配对记录已经确认过实例。在线状态返回前也可以显示该实例的本地快照。
  const instanceID = activeSelection?.instanceID ?? (options.activeToken ? options.readCachedInstanceID(options.activeToken) : "");
  return { instances: activeSelection?.instances ?? [], instanceID, clearInstances, loadInstances };
}
