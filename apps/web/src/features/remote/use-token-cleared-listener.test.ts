// 行为测试：用真实 EventTarget 驱动 subscribeTokenCleared，验证只注册一次、
// 转发最新回调、退订生效。不再读取 .ts 源码做正则断言。

import assert from "node:assert/strict";
import test from "node:test";
import { subscribeTokenCleared } from "./use-token-cleared-listener";

const EVENT = "milevia:token-cleared";

test("forwards the latest callback through a single subscription", () => {
  const target = new EventTarget();
  const calls: string[] = [];
  let current = () => { calls.push("first"); };

  const unsubscribe = subscribeTokenCleared(() => current, target);

  target.dispatchEvent(new Event(EVENT));
  current = () => { calls.push("latest"); };
  target.dispatchEvent(new Event(EVENT));
  unsubscribe();

  assert.deepEqual(calls, ["first", "latest"]);
});

test("unsubscribes with the same listener so no handler leaks", () => {
  const added: [string, EventListenerOrEventListenerObject][] = [];
  const removed: [string, EventListenerOrEventListenerObject][] = [];
  const target = {
    addEventListener: (type: string, listener: EventListenerOrEventListenerObject | null) => { added.push([type, listener as EventListenerOrEventListenerObject]); },
    removeEventListener: (type: string, listener: EventListenerOrEventListenerObject | null) => { removed.push([type, listener as EventListenerOrEventListenerObject]); },
  };

  const unsubscribe = subscribeTokenCleared(() => () => undefined, target);
  unsubscribe();

  assert.equal(added.length, 1);
  assert.deepEqual(added, removed, "退订必须移除注册时的同一个监听器");
  assert.equal(added[0][0], EVENT);
});

test("stops forwarding after unsubscribe", () => {
  const target = new EventTarget();
  let calls = 0;
  const unsubscribe = subscribeTokenCleared(() => () => { calls++; }, target);

  target.dispatchEvent(new Event(EVENT));
  unsubscribe();
  target.dispatchEvent(new Event(EVENT));

  assert.equal(calls, 1);
});
