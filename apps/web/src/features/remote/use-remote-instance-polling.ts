import { useEffect, useRef } from "react";

export function useRemoteInstancePolling(options: {
  activeToken: string;
  deviceEpoch: number;
  visible: boolean;
  load: () => Promise<unknown>;
}) {
  const loadRef = useRef(options.load);
  loadRef.current = options.load;

  useEffect(() => {
    if (!options.activeToken.trim()) return;
    let loading = false;
    async function poll() {
      if (loading) return;
      loading = true;
      try {
        await loadRef.current();
      } finally {
        loading = false;
      }
    }
    void poll();
    if (!options.visible) return;
    const timer = window.setInterval(() => { void poll(); }, 5000);
    return () => window.clearInterval(timer);
  }, [options.activeToken, options.deviceEpoch, options.visible]);
}
