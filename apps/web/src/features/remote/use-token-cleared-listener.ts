import { useEffect, useRef } from "react";

type EventTargetLike = Pick<EventTarget, "addEventListener" | "removeEventListener">;

// 订阅/退订逻辑单独暴露：用真实 EventTarget 就能验证"只注册一次、总是转发最新回调、
// 退订后不再触发"，不需要挂载 React。
export function subscribeTokenCleared(readCallback: () => () => void, target: EventTargetLike = globalThis): () => void {
  const listener = () => readCallback()();
  target.addEventListener("milevia:token-cleared", listener);
  return () => target.removeEventListener("milevia:token-cleared", listener);
}

export function useTokenClearedListener(onTokenCleared: () => void) {
  const callbackRef = useRef(onTokenCleared);
  callbackRef.current = onTokenCleared;

  useEffect(() => subscribeTokenCleared(() => callbackRef.current), []);
}
