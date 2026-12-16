import { useEffect, useRef } from "react";

export type RemoteInstancePollingOptions = {
  activeToken: string;
  visible: boolean;
  load: () => Promise<unknown>;
};

type TimerHost = {
  setInterval: (handler: () => void, timeout: number) => number;
  clearInterval: (id: number) => void;
};

// 轮询的生命周期规则：无令牌不跑；有令牌先立即跑一次；只有可见时才挂 5 秒定时器；
// 同一时刻只允许一个请求在飞。抽出来是为了能用假定时器验证这些边界，
// 而不是靠源码正则。
export function startRemoteInstancePolling(options: RemoteInstancePollingOptions, host: TimerHost = window): () => void {
  if (!options.activeToken.trim()) return () => undefined;
  let loading = false;
  let stopped = false;
  async function poll() {
    if (loading || stopped) return;
    loading = true;
    try {
      await options.load();
    } finally {
      loading = false;
    }
  }
  void poll();
  if (!options.visible) return () => { stopped = true; };
  const timer = host.setInterval(() => { void poll(); }, 5000);
  return () => {
    stopped = true;
    host.clearInterval(timer);
  };
}

export function useRemoteInstancePolling(options: RemoteInstancePollingOptions & { deviceEpoch: number }) {
  const loadRef = useRef(options.load);
  loadRef.current = options.load;

  useEffect(() => startRemoteInstancePolling({
    activeToken: options.activeToken,
    visible: options.visible,
    load: () => loadRef.current(),
  }), [options.activeToken, options.deviceEpoch, options.visible]);
}
