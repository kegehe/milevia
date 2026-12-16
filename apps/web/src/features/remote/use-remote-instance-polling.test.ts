// 行为测试：用假定时器直接驱动 startRemoteInstancePolling，验证无令牌不跑、
// 可见时才挂 5 秒轮询、单飞与清理。不再读取 .ts 源码做正则断言。

import assert from "node:assert/strict";
import test from "node:test";
import { startRemoteInstancePolling } from "./use-remote-instance-polling";

function fakeHost() {
  let nextID = 1;
  const timers = new Map<number, { handler: () => void; timeout: number }>();
  const cleared: number[] = [];
  return {
    host: {
      setInterval: (handler: () => void, timeout: number) => {
        const id = nextID++;
        timers.set(id, { handler, timeout });
        return id;
      },
      clearInterval: (id: number) => {
        cleared.push(id);
        timers.delete(id);
      },
    },
    timers,
    cleared,
    fireAll: () => [...timers.values()].forEach((timer) => timer.handler()),
  };
}

function deferred() {
  let resolve!: () => void;
  const promise = new Promise<void>((ok) => { resolve = ok; });
  return { promise, resolve };
}

const flush = () => new Promise<void>((resolve) => setImmediate(resolve));

test("does nothing without an active token", () => {
  const fake = fakeHost();
  let loads = 0;

  const stop = startRemoteInstancePolling({ activeToken: "  ", visible: true, load: async () => { loads++; } }, fake.host);

  assert.equal(loads, 0);
  assert.equal(fake.timers.size, 0);
  stop();
  assert.deepEqual(fake.cleared, []);
});

test("loads immediately and then polls every five seconds while visible", async () => {
  const fake = fakeHost();
  let loads = 0;

  const stop = startRemoteInstancePolling({ activeToken: "token", visible: true, load: async () => { loads++; } }, fake.host);

  assert.equal(loads, 1, "有令牌时应立即加载一次");
  assert.equal(fake.timers.size, 1);
  assert.deepEqual([...fake.timers.values()].map((timer) => timer.timeout), [5000]);

  await flush();
  fake.fireAll();
  await flush();
  assert.equal(loads, 2);

  const timerID = [...fake.timers.keys()][0];
  stop();
  assert.deepEqual(fake.cleared, [timerID]);
});

test("loads once without scheduling when the page is hidden", async () => {
  const fake = fakeHost();
  let loads = 0;

  const stop = startRemoteInstancePolling({ activeToken: "token", visible: false, load: async () => { loads++; } }, fake.host);

  assert.equal(loads, 1, "隐藏时也要补一次，避免切回页面之前完全没数据");
  assert.equal(fake.timers.size, 0);

  stop();
  assert.deepEqual(fake.cleared, []);
});

test("never overlaps two loads while one is still in flight", async () => {
  const fake = fakeHost();
  const first = deferred();
  let loads = 0;
  const load = () => {
    loads++;
    return loads === 1 ? first.promise : Promise.resolve();
  };

  const stop = startRemoteInstancePolling({ activeToken: "token", visible: true, load }, fake.host);
  assert.equal(loads, 1);

  fake.fireAll();
  await flush();
  assert.equal(loads, 1, "上一次还没回来时不应再发请求");

  first.resolve();
  await flush();
  fake.fireAll();
  await flush();
  assert.equal(loads, 2);

  stop();
});

test("cleanup stops timer-driven loads", async () => {
  const fake = fakeHost();
  let loads = 0;

  const stop = startRemoteInstancePolling({ activeToken: "token", visible: true, load: async () => { loads++; } }, fake.host);
  const [{ handler }] = [...fake.timers.values()];

  stop();
  handler();
  await flush();

  assert.equal(loads, 1, "清理后即使定时回调被触发也不应继续加载");
});
