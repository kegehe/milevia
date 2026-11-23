import assert from "node:assert/strict";
import test from "node:test";
import { Capacitor } from "@capacitor/core";

const installed = { version: "1.0.0", build: "1" };
// App 注册时读取原生方法清单，此后通过 nativePromise 调用 getInfo。
Object.assign(globalThis, { androidBridge: {} });
Object.assign(Capacitor, {
  PluginHeaders: [{ name: "App", methods: [{ name: "getInfo", rtype: "promise" }] }],
  nativePromise: async () => installed,
});
const { checkMobileUpdate, MOBILE_UPDATE_MANIFEST_URLS } = await import("./mobile-update");
const [primary, fallback] = MOBILE_UPDATE_MANIFEST_URLS;

const release = { version: "1.1.0", versionCode: 2, url: "https://example.com/milevia.apk" };
const manifest = (android: typeof release) => Response.json({ platforms: { android } });
const flush = () => new Promise<void>((resolve) => setImmediate(resolve));

function stallUntilAbort(signal: AbortSignal, abort: (error: DOMException) => void) {
  signal.addEventListener("abort", () => abort(new DOMException("Aborted", "AbortError")), { once: true });
}

for (const phase of ["响应头", "响应正文"]) {
  test(`主源${phase}停滞 8 秒后切换备用源并返回更新`, async (t) => {
    t.mock.timers.enable({ apis: ["setTimeout"] });
    const tried: string[] = [];
    let primarySignal: AbortSignal | undefined;
    let primaryResponse: Response | undefined;
    t.mock.method(globalThis, "fetch", async (url: string, { signal }: { signal: AbortSignal }) => {
      tried.push(url);
      if (url === fallback) {
        assert.equal(signal.aborted, false);
        return manifest(release);
      }
      primarySignal = signal;
      if (phase === "响应头") return new Promise<Response>((_, reject) => stallUntilAbort(signal, reject));
      primaryResponse = new Response(new ReadableStream({
        start(controller) {
          controller.enqueue(new TextEncoder().encode('{"platforms":'));
          stallUntilAbort(signal, (error) => controller.error(error));
        },
      }));
      return primaryResponse;
    });

    const pending = checkMobileUpdate(new AbortController().signal);
    await flush();
    if (phase === "响应正文") assert.equal(primaryResponse?.bodyUsed, true);
    t.mock.timers.tick(7_999);
    await flush();
    assert.deepEqual(tried, [primary]);
    assert.equal(primarySignal?.aborted, false);

    t.mock.timers.tick(1);
    const update = await pending;
    assert.deepEqual(tried, [primary, fallback]);
    assert.equal(primarySignal?.aborted, true);
    assert.equal(update?.release.versionCode, release.versionCode);
    assert.equal(update?.release.url, release.url);
  });
}

test("主源正常返回已安装版本时以主源为准", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const caller = new AbortController();
  const tried: string[] = [];
  let requestSignal: AbortSignal | undefined;
  t.mock.method(globalThis, "fetch", async (url: string, { signal }: { signal: AbortSignal }) => {
    tried.push(url);
    requestSignal = signal;
    return manifest(url === primary ? { ...release, version: installed.version, versionCode: Number(installed.build) } : release);
  });
  assert.equal(await checkMobileUpdate(caller.signal), null);
  caller.abort();
  t.mock.timers.tick(8_000);
  assert.deepEqual(tried, [primary]);
  assert.equal(requestSignal?.aborted, false);
});

test("主源返回 HTTP 错误时中止未读正文并立即切换备用源", async (t) => {
  const tried: string[] = [];
  let primarySignal: AbortSignal | undefined;
  t.mock.method(globalThis, "fetch", async (url: string, { signal }: { signal: AbortSignal }) => {
    tried.push(url);
    if (url === fallback) return manifest(release);
    primarySignal = signal;
    return new Response(new ReadableStream(), { status: 503 });
  });
  const update = await checkMobileUpdate();
  assert.deepEqual(tried, [primary, fallback]);
  assert.equal(primarySignal?.aborted, true);
  assert.equal(update?.release.versionCode, release.versionCode);
});

test("两个源都停滞时各自有 8 秒预算，随后结束检查", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const tried: string[] = [];
  const signals: AbortSignal[] = [];
  t.mock.method(globalThis, "fetch", (url: string, { signal }: { signal: AbortSignal }) => {
    tried.push(url);
    signals.push(signal);
    return new Promise<Response>((_, reject) => stallUntilAbort(signal, reject));
  });

  const pending = assert.rejects(checkMobileUpdate(), { name: "AbortError" });
  await flush();
  t.mock.timers.tick(8_000);
  await flush();
  assert.deepEqual(tried, [primary, fallback]);
  assert.deepEqual(signals.map((signal) => signal.aborted), [true, false]);

  t.mock.timers.tick(7_999);
  assert.equal(signals[1].aborted, false);
  t.mock.timers.tick(1);
  await pending;
  assert.equal(signals[1].aborted, true);
});

test("调用方取消时终止当前请求并停止检查", async (t) => {
  const caller = new AbortController();
  const tried: string[] = [];
  t.mock.method(globalThis, "fetch", (url: string, { signal }: { signal: AbortSignal }) => {
    tried.push(url);
    return new Promise<Response>((_, reject) => stallUntilAbort(signal, reject));
  });
  const pending = assert.rejects(checkMobileUpdate(caller.signal), { name: "AbortError" });
  await flush();
  caller.abort();
  await pending;
  assert.deepEqual(tried, [primary]);
});
