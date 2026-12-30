import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { consumeMobileEventStream } from "./use-mobile-remote-event-stream";
import { deduplicateMobileEvents } from "./mobile-stream-state";

test("重连回放跳过已处理帧，补收乱序帧，保留处理失败的重试机会", () => {
  const processed: string[] = [];
  const seen = new Set<string>();
  let fail = true;
  const handle = (event: MessageEvent) => {
    if (event.lastEventId === "14" && fail) {
      fail = false;
      throw new Error("入队失败");
    }
    processed.push(event.lastEventId);
  };
  let deliver = deduplicateMobileEvents(handle, seen);
  const send = (lastEventId: string) => deliver(new MessageEvent("message", { lastEventId }));
  ["10", "11", "13"].forEach(send);
  deliver = deduplicateMobileEvents(handle, seen);
  ["10", "11", "12"].forEach(send);
  assert.throws(() => send("14"));
  send("14");
  assert.deepEqual(processed, ["10", "11", "13", "12", "14"]);
  deliver = deduplicateMobileEvents(handle);
  send("10");
  assert.equal(processed.at(-1), "10", "另一台设备可以使用相同的事件序号");
});

const source = await readFile(new URL("./use-mobile-remote-event-stream.ts", import.meta.url), "utf8");

test("移动端事件流携带认证和断点，并监测静默断流", () => {
  assert.match(source, /Authorization: `Bearer \$\{token\}`/);
  assert.match(source, /headers\.set\("Last-Event-ID", lastEventID\)/);
  assert.match(source, /export const streamIdleTimeoutMs = 45_000;/);
  assert.match(source, /idleTimer = window\.setTimeout\(\(\) => controller\.abort\(\), streamIdleTimeoutMs\)/);
});

test("移动端事件流按设备、令牌与可见性隔离生命周期", () => {
  assert.match(source, /\[options\.instanceID, options\.activeToken, options\.deviceEpoch, options\.streamURL, shared, options\.reconnectEpoch, seenSequences\]/);
  assert.match(source, /if \(stopped \|\| !isCurrentTokenRef\.current\(options\.activeToken\)\) return;/);
  assert.match(source, /if \(!options\.visible \|\| wasVisible \|\| !options\.instanceID\) return;/);
  assert.match(source, /void refreshSnapshotRef\.current\(\{ background: true \}\);\s*refreshGitRef\.current\(\);/);
});

test("共享常驻连接下仍启动 10 秒兜底快照轮询", () => {
  // 项目磁贴的 running、任务与会话结构只存在于快照里；实时事件被页面认领后
  // 不会再触发刷新，因此兜底轮询必须在 shared 模式（不跑 runStream）下也启动。
  assert.match(source, /\}, 10_000\);/);
  assert.match(source, /startFallbackTimer\(\);\s*\n\s*\/\/ 页面只订阅常驻连接/);
  // 周期兜底必须静默：移动网络抖动时不能每 10 秒弹一次同步失败提示。
  assert.match(source, /void refreshSnapshotRef\.current\(\{ silent: true, background: true \}\);/);
});

test("移动端事件流清理所有轮询和节流定时器", () => {
  assert.match(source, /window\.clearInterval\(fallbackTimer\)/);
  assert.match(source, /window\.clearTimeout\(refreshTimer\)/);
  assert.match(source, /window\.clearTimeout\(gitRefreshTimer\)/);
  assert.match(source, /controller\.abort\(\);/);
});

test("事件解析跨字节块，携带零断点与认证，回调失败时中止旧连接", async (t) => {
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, "window");
  Object.defineProperty(globalThis, "window", { configurable: true, value: globalThis });
  t.after(() => {
    if (descriptor) Object.defineProperty(globalThis, "window", descriptor);
    else Reflect.deleteProperty(globalThis, "window");
  });
  let requestSignal: AbortSignal | undefined;
  t.mock.method(globalThis, "fetch", async (_url: string, init: RequestInit) => {
    assert.equal(new Headers(init.headers).get("Last-Event-ID"), "0");
    assert.equal(new Headers(init.headers).get("Authorization"), "Bearer test-token");
    requestSignal = init.signal as AbortSignal;
    const encoder = new TextEncoder();
    return new Response(new ReadableStream({ start(controller) {
      for (const chunk of [": keepalive\n\nid: 1\nda", "ta: {\"ok\":\n", "data: true}\n\n"]) controller.enqueue(encoder.encode(chunk));
      controller.close();
    } }));
  });
  let calls = 0;
  await assert.rejects(consumeMobileEventStream("/v1/stream", "test-token", "0", (event) => {
    calls++;
    assert.equal(event.lastEventId, "1");
    assert.deepEqual(JSON.parse(event.data), { ok: true });
    throw new Error("持久入队失败");
  }, new AbortController().signal), /持久入队失败/);
  assert.equal(calls, 1);
  assert.equal(requestSignal?.aborted, true);
});

test("断流时只交付结束分隔符已到达的事件", async (t) => {
  const original = Object.getOwnPropertyDescriptor(globalThis, "window");
  Object.defineProperty(globalThis, "window", { configurable: true, value: globalThis });
  t.after(() => {
    if (original) Object.defineProperty(globalThis, "window", original);
    else Reflect.deleteProperty(globalThis, "window");
  });
  t.mock.method(globalThis, "fetch", async () => new Response(`id: 1\ndata: {}\n\nid: 2\ndata: {}\n`));
  const ids: string[] = [];
  await consumeMobileEventStream("/v1/stream", "test-token", "0", (event) => ids.push(event.lastEventId), new AbortController().signal);
  assert.deepEqual(ids, ["1"]);
});
