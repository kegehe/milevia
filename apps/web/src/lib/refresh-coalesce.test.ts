import assert from "node:assert/strict";
import test from "node:test";
import { coalesceRefresh } from "./refresh-coalesce.ts";

const tick = () => new Promise((resolve) => setTimeout(resolve, 0));
function deferred() {
  let resolve!: () => void;
  const promise = new Promise<void>((done) => { resolve = done; });
  return { promise, resolve };
}

test("同一轮同步通知只发一次请求", async () => {
  let calls = 0;
  const refresh = coalesceRefresh(async () => { calls++; });
  const requests = Array.from({ length: 20 }, () => refresh());
  assert.ok(requests.every((request) => request === requests[0]));
  await Promise.all(requests);
  assert.equal(calls, 1);
});

test("在飞期间的新变更只补刷一次，等待者覆盖尾部请求，最大并发为一", async () => {
  const first = deferred(), tail = deferred();
  let calls = 0, active = 0, maximum = 0, settled = false;
  const refresh = coalesceRefresh(async () => {
    calls++; active++; maximum = Math.max(maximum, active);
    await (calls === 1 ? first.promise : tail.promise);
    active--;
  });
  const request = refresh();
  void request.then(() => { settled = true; });
  await tick();
  for (let i = 0; i < 20; i++) assert.equal(refresh(), request);
  first.resolve(); await tick();
  assert.equal(calls, 2); assert.equal(settled, false);
  tail.resolve(); await request;
  assert.equal(maximum, 1); assert.equal(settled, true);
});

test("兜底轮询复用在飞请求而不安排尾部补刷", async () => {
  const pending = deferred();
  let calls = 0;
  const refresh = coalesceRefresh(async () => { calls++; await pending.promise; });
  const request = refresh(); await tick();
  assert.equal(refresh(false), request);
  pending.resolve(); await request;
  assert.equal(calls, 1);
});

test("串行调用均刷新；失败后可重试", async () => {
  let calls = 0;
  const refresh = coalesceRefresh(async () => { if (++calls === 1) throw new Error("first"); });
  await assert.rejects(refresh(), /first/);
  await refresh(); await refresh();
  assert.equal(calls, 3);
});

test("尾部失败由共享 Promise 返回，不产生游离的 rejection", async () => {
  const pending = deferred();
  let calls = 0;
  const refresh = coalesceRefresh(async () => {
    if (++calls === 1) await pending.promise;
    else throw new Error("tail");
  });
  const request = refresh(); await tick();
  assert.equal(refresh(), request);
  const rejected = assert.rejects(request, /tail/);
  pending.resolve(); await rejected;
  await assert.rejects(refresh(), /tail/);
});

test("首个请求失败时仍处理期间收到的新变更", async () => {
  const pending = deferred();
  let calls = 0;
  const refresh = coalesceRefresh(async () => {
    if (++calls === 1) { await pending.promise; throw new Error("stale"); }
  });
  const request = refresh(); await tick(); refresh(); pending.resolve();
  await request;
  assert.equal(calls, 2);
});

test("补刷期间再次变更不会漏刷，中间失败仍串行收敛到最新结果", async () => {
  const gates = [deferred(), deferred(), deferred()];
  let calls = 0, active = 0, maximum = 0, value = 0;
  const refresh = coalesceRefresh(async () => {
    const index = calls++;
    active++;
    maximum = Math.max(maximum, active);
    try {
      // 第四次调用意味着兜底轮询或通知错误地多排了一轮，立即失败而非挂住测试。
      assert.ok(index < gates.length);
      await gates[index].promise;
      if (index === 1) throw new Error("intermediate failure");
      value = index + 1;
    } finally {
      active--;
    }
  });
  const request = refresh();
  await tick();
  refresh();
  gates[0].resolve();
  await tick();
  assert.equal(calls, 2);
  assert.equal(value, 1);
  for (let i = 0; i < 10; i++) assert.equal(refresh(), request);
  gates[1].resolve();
  await tick();
  assert.equal(calls, 3);
  assert.equal(refresh(false), request);
  gates[2].resolve();
  await request;
  assert.equal(value, 3);
  assert.equal(calls, 3);
  assert.equal(active, 0);
  assert.equal(maximum, 1);
});
