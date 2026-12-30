import { useEffect, useMemo, useRef, useSyncExternalStore } from "react";
import { createMobileConversationHistory, type HistoryAdapters } from "./mobile-conversation-history";

export function useMobileConversationHistory<M, I>(options: HistoryAdapters<M, I> & {
  instanceID: string;
  activeToken: string;
  deviceEpoch: number;
  projectID: string;
  readToken: () => string;
}) {
  const scope = JSON.stringify([options.instanceID, options.activeToken, options.deviceEpoch, options.projectID]);
  const scopeRef = useRef({ key: scope, options });
  // 同一作用域的控制器始终使用创建时的适配器，切换作用域时才换一套。
  if (scopeRef.current.key !== scope) scopeRef.current = { key: scope, options };
  const controller = useMemo(() => {
    const currentOptions = scopeRef.current.options;
    return createMobileConversationHistory({
      ...currentOptions,
      isCurrent: () => Boolean(currentOptions.instanceID) && scopeRef.current.key === scope && currentOptions.readToken() === currentOptions.activeToken,
    });
  }, [scope]);
  const state = useSyncExternalStore(controller.subscribe, controller.getSnapshot, controller.getSnapshot);
  useEffect(() => {
    controller.activate();
    return () => controller.dispose();
  }, [controller]);
  return { ...state, load: controller.load, reload: controller.reload, loadDirectory: controller.loadDirectory };
}
