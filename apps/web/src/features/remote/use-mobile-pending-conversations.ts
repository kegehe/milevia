import { useCallback, useLayoutEffect, useMemo, useRef, useState } from "react";
import { readActiveToken } from "../../lib/mobile-devices";
import { createPendingConversationRegistry } from "./mobile-pending-conversations";

export function useMobilePendingConversations(instanceID: string, deviceEpoch: number, token: string) {
  const [pendingConversationRevision, setRevision] = useState(0);
  const markPendingConversationsChanged = useCallback(() => setRevision((current) => current + 1), []);
  const scope = useMemo(() => ({ instanceID, deviceEpoch, token, registry: createPendingConversationRegistry(markPendingConversationsChanged) }),
    [instanceID, deviceEpoch, token, markPendingConversationsChanged]);
  const activeScope = useRef<typeof scope | null>(null);

  useLayoutEffect(() => {
    activeScope.current = scope;
    return () => { activeScope.current = null; };
  }, [scope]);

  // The device selector writes the token before React commits the new page state.
  const isCurrentMobileDevice = useCallback(() => activeScope.current === scope && readActiveToken() === scope.token, [scope]);
  return { pendingConversations: scope.registry, pendingConversationRevision, markPendingConversationsChanged, isCurrentMobileDevice };
}
