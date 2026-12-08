// sw.js 的行为测试 —— 在 Node 里搭一个够用的假 Service Worker 作用域，
// 把真实的 public/sw.js 跑起来，验证缓存与兜底策略。
//
// 为什么值得单独测：这份脚本的兜底一旦写松，就会把缓存里的 index.html 当成
// JS/CSS 交给页面（或者把服务端兜底的 HTML 存进资源 key），最终表现为
// 「升级后白屏」。这些分支只在断网 / 升级瞬间才会走到，手测很难覆盖。

import assert from "node:assert/strict";
import { hash } from "node:crypto";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const ORIGIN = "https://milevia.test";
const SOURCE = await readFile(new URL("../public/sw.js", import.meta.url), "utf8");
const STARTUP_ASSET = "/assets/index-abc.js";
const STARTUP_SHELL = '<!doctype html><script type="module" src="/assets/index-abc.js"></script>';
const BUILT_SOURCE = SOURCE.replace('const BUILD = { id: "dev", assets: [] };',
  `const BUILD = ${JSON.stringify({ id: "test", shellHash: hash("sha256", STARTUP_SHELL), assets: [STARTUP_ASSET] })};`);
const CACHE_NAME = vm.runInNewContext(`${BUILT_SOURCE}\nCACHE`, { self: { addEventListener() {} } });

function fakeResponse({ body = "", contentType = "text/plain", ok = true, type = "basic", vary = null } = {}) {
  return {
    ok,
    type,
    body,
    headers: { get: (name) => ({ "content-type": contentType, vary })[name.toLowerCase()] ?? null },
    arrayBuffer: async () => new TextEncoder().encode(body).buffer,
    clone: () => fakeResponse({ body, contentType, ok, type, vary }),
  };
}

const html = (body) => fakeResponse({ body, contentType: "text/html" });

function fakeRequest(url, { mode = "same-origin", method = "GET", destination = "" } = {}) {
  return { url: new URL(url, ORIGIN).href, method, mode, destination };
}

/** 建一个假 SW 作用域，返回派发事件与观测缓存的能力。 */
function createScope({
  network = () => fakeResponse({}),
  cachedShell = null,
  cachedAssets = [],
  existingCaches = [],
  failOpen = false,
  failKeys = false,
  hasActiveWorker = false,
} = {}) {
  const handlers = new Map();
  const stores = new Map();
  const calls = { skipWaiting: 0, claim: 0 };

  for (const name of existingCaches) stores.set(name, new Map());
  const store = (name) => {
    if (!stores.has(name)) stores.set(name, new Map());
    return stores.get(name);
  };
  const keyOf = (input) => (typeof input === "string" ? new URL(input, ORIGIN).href : input.url);

  if (cachedShell) store(CACHE_NAME).set(`${ORIGIN}/index.html`, cachedShell);
  for (const [url, response, cacheName = CACHE_NAME] of cachedAssets) {
    store(cacheName).set(keyOf(url), response);
  }

  const sandbox = {
    URL,
    Response,
    crypto,
    // 真实 fetch 不会同步抛错，失败一律是 rejected promise；桩也要照这个语义来。
    fetch: (input) => {
      try {
        return Promise.resolve(network(keyOf(input)));
      } catch (error) {
        return Promise.reject(error);
      }
    },
    caches: {
      match: async (input, { cacheName, ignoreVary }) => {
        const cached = stores.get(cacheName)?.get(keyOf(input));
        if (!ignoreVary && cached?.headers.get("vary") === "Origin" && input.headers?.get("origin")) return undefined;
        return cached;
      },
      keys: async () => {
        if (failKeys) throw new Error("keys unavailable");
        return [...stores.keys()];
      },
      delete: async (name) => stores.delete(name),
      open: async (name) => {
        if (failOpen) throw new Error("cache storage unavailable");
        const entries = store(name);
        return {
          match: async (input) => entries.get(keyOf(input)),
          add: async (url) => {
            const res = await network(new URL(url, ORIGIN).href);
            if (!res.ok) throw new Error(`add failed: ${url}`);
            entries.set(keyOf(url), res);
          },
          put: async (input, res) => { entries.set(keyOf(input), res); },
        };
      },
    },
    self: {
      location: { origin: ORIGIN },
      registration: { active: hasActiveWorker ? {} : null },
      addEventListener: (type, handler) => handlers.set(type, handler),
      skipWaiting: () => { calls.skipWaiting += 1; return Promise.resolve(); },
      clients: { claim: () => { calls.claim += 1; return Promise.resolve(); } },
    },
  };
  vm.runInNewContext(BUILT_SOURCE, sandbox, { filename: "sw.js" });

  /** 派发一次 fetch；handler 没调 respondWith（例如 api 请求）时返回 undefined。 */
  const dispatchFetch = (request) => {
    let responded;
    const waits = [];
    handlers.get("fetch")({ request, respondWith: (promise) => { responded = promise; }, waitUntil: (promise) => waits.push(promise) });
    return responded?.then(async (response) => {
      await Promise.all(waits);
      return response;
    });
  };
  const dispatchLifecycle = async (type) => {
    let waited;
    handlers.get(type)({ waitUntil: (promise) => { waited = promise; } });
    await waited;
  };

  return {
    dispatchFetch,
    dispatchLifecycle,
    cachedUrls: () => [...stores.values()].flatMap((entries) => [...entries.keys()]).sort(),
    storeNames: () => [...stores.keys()],
    calls,
  };
}

// ── 兜底策略 ────────────────────────────────────────────────────────────────

test("断网时只返回当前版本下 URL 完全相同的静态资源", async () => {
  const script = fakeResponse({ contentType: "text/javascript", body: "console.log(1)" });
  const scope = createScope({
    network: () => { throw new Error("network down"); },
    cachedAssets: [[STARTUP_ASSET, script], ["/assets/old.js", script, "milevia-shell-v2"]],
  });
  assert.equal(await scope.dispatchFetch(fakeRequest(STARTUP_ASSET)), script);
  await assert.rejects(scope.dispatchFetch(fakeRequest(`${STARTUP_ASSET}?new`)), /network down/);
  await assert.rejects(scope.dispatchFetch(fakeRequest("/assets/old.js")), /network down/);
});

test("脚本缺失或同 URL 的缓存条目是 HTML 时，请求仍失败", async () => {
  const scope = createScope({
    network: () => { throw new Error("network down"); },
    cachedShell: html("<!doctype html>外壳"),
    cachedAssets: [["/assets/invalid.js", html("<!doctype html>外壳")]],
  });
  await assert.rejects(scope.dispatchFetch(fakeRequest(STARTUP_ASSET)), /network down/);
  await assert.rejects(scope.dispatchFetch(fakeRequest("/assets/invalid.js")), /network down/);
});

test("断网时指纹入口资源可以跨 Origin 请求头差异命中预缓存", async () => {
  const script = fakeResponse({ contentType: "text/javascript", vary: "Origin" });
  const otherAsset = "/assets/dynamic.js";
  const scope = createScope({
    network: () => { throw new Error("network down"); },
    cachedAssets: [[STARTUP_ASSET, script], [otherAsset, script]],
  });
  const origin = new Headers({ Origin: ORIGIN });
  assert.equal(await scope.dispatchFetch({ ...fakeRequest(STARTUP_ASSET), headers: origin }), script);
  await assert.rejects(scope.dispatchFetch({ ...fakeRequest(otherAsset), headers: origin }), /network down/);
});

test("导航请求失败时回退到缓存外壳（网页的离线可用性保留）", async () => {
  const scope = createScope({
    network: () => { throw new Error("network down"); },
    cachedShell: html("<!doctype html>上一版外壳"),
  });
  const fallback = await scope.dispatchFetch(fakeRequest("/mobile?pairingId=example", { mode: "navigate" }));
  assert.equal(fallback.body, "<!doctype html>上一版外壳");
});

test("服务端把 HTML 兜底给脚本请求时，返回网络失败", async () => {
  const scope = createScope({ network: () => html("<!doctype html>index") });
  const response = await scope.dispatchFetch(fakeRequest(STARTUP_ASSET));
  assert.equal(response.type, "error");
  assert.deepEqual(scope.cachedUrls(), []);
});

test("正常的 JS 响应会被缓存", async () => {
  const scope = createScope({
    network: () => fakeResponse({ body: "console.log(1)", contentType: "text/javascript" }),
  });
  await scope.dispatchFetch(fakeRequest(STARTUP_ASSET));
  assert.deepEqual(scope.cachedUrls(), [`${ORIGIN}${STARTUP_ASSET}`]);
});

test("在线返回的异常 MIME 不会覆盖现有脚本缓存", async () => {
  const script = fakeResponse({ body: "console.log(1)", contentType: "text/javascript" });
  let offline = false;
  const scope = createScope({
    cachedAssets: [[STARTUP_ASSET, script]],
    network: () => {
      if (offline) throw new Error("offline");
      return fakeResponse({ body: "upstream error", contentType: "text/plain" });
    },
  });
  await scope.dispatchFetch(fakeRequest(STARTUP_ASSET));
  offline = true;
  assert.equal(await scope.dispatchFetch(fakeRequest(STARTUP_ASSET)), script);
});

test("服务器返回脚本 404 时透传原状态", async () => {
  const missing = fakeResponse({ body: "not found", ok: false });
  const scope = createScope({
    network: () => missing,
  });
  assert.equal(await scope.dispatchFetch(fakeRequest(STARTUP_ASSET)), missing);
  assert.deepEqual(scope.cachedUrls(), []);
});

test("业务请求、跨域请求和非 GET 请求直接交给网络", () => {
  const scope = createScope();
  assert.equal(scope.dispatchFetch(fakeRequest("/api/projects")), undefined);
  assert.equal(scope.dispatchFetch(fakeRequest("/v1", { mode: "navigate" })), undefined);
  assert.equal(scope.dispatchFetch(fakeRequest("/v1/snapshot")), undefined);
  assert.equal(scope.dispatchFetch(fakeRequest("/ws/events")), undefined);
  assert.equal(scope.dispatchFetch(fakeRequest("/health", { mode: "navigate" })), undefined);
  assert.equal(scope.dispatchFetch(fakeRequest("/updates/latest.json", { mode: "navigate" })), undefined);
  assert.equal(scope.dispatchFetch(fakeRequest("/business/operation")), undefined);
  assert.equal(scope.dispatchFetch(fakeRequest("https://other.test/script.js", { destination: "script" })), undefined);
  assert.equal(scope.dispatchFetch(fakeRequest(STARTUP_ASSET, { method: "POST" })), undefined);
});

// ── 生命周期 ────────────────────────────────────────────────────────────────

test("activate 只清本应用的历史缓存，不动同一 origin 上别人的缓存", async () => {
  const scope = createScope({ existingCaches: ["milevia-shell-v1", "some-other-cache", CACHE_NAME] });
  await scope.dispatchLifecycle("activate");
  assert.deepEqual(scope.storeNames().sort(), ["some-other-cache", CACHE_NAME].sort());
  assert.equal(scope.calls.claim, 1, "清完缓存要 claim 客户端");
});

test("缓存全 miss 的离线导航要明确失败，不能 resolve 成 undefined", async () => {
  const scope = createScope({ network: () => { throw new Error("offline"); } });
  await assert.rejects(scope.dispatchFetch(fakeRequest("/", { mode: "navigate" })));
});

test("install 在接管前缓存页面外壳和入口资源，图标失败不影响接管", async () => {
  const scope = createScope({
    network: (url) => {
      if (url.endsWith("/index.html")) return html(STARTUP_SHELL);
      if (url.endsWith(STARTUP_ASSET)) return fakeResponse({ contentType: "application/javascript; charset=utf-8" });
      if (url.endsWith("/milevia-mark.svg")) throw new Error("icon unavailable");
      return fakeResponse();
    },
  });
  await scope.dispatchLifecycle("install");
  assert.deepEqual(scope.cachedUrls(), [STARTUP_ASSET, "/index.html", "/manifest.webmanifest"].map((url) => ORIGIN + url));
  assert.equal(scope.calls.skipWaiting, 1);
});

test("入口脚本拿到 SPA 的 HTML 兜底时，安装失败并保留当前 Worker", async () => {
  const scope = createScope({ network: () => html(STARTUP_SHELL) });
  await assert.rejects(scope.dispatchLifecycle("install"), /invalid startup asset/);
  assert.deepEqual(scope.cachedUrls(), []);
  assert.equal(scope.calls.skipWaiting, 0);
});

test("过期的页面外壳会使新版 Worker 安装失败，旧缓存仍保留", async () => {
  const oldCache = "milevia-shell-v3-old";
  const scope = createScope({
    network: () => html("<!doctype html><script src='/assets/old.js'></script>"),
    cachedAssets: [["/index.html", html("old"), oldCache]],
  });
  await assert.rejects(scope.dispatchLifecycle("install"), /app shell version mismatch/);
  assert.deepEqual(scope.cachedUrls(), [`${ORIGIN}/index.html`]);
  assert.ok(scope.storeNames().includes(oldCache));
  assert.equal(scope.calls.skipWaiting, 0);
});

test("联网导航补齐缺失的启动资源，断网时可再次使用外壳", async () => {
  const requests = [];
  let offline = false;
  const scope = createScope({
    cachedAssets: [[STARTUP_ASSET, fakeResponse({ contentType: "text/javascript" })]],
    network: (url) => {
      if (offline) throw new Error("offline");
      requests.push(new URL(url).pathname);
      return html(STARTUP_SHELL);
    },
  });
  await scope.dispatchFetch(fakeRequest("/mobile", { mode: "navigate" }));
  assert.deepEqual(requests, ["/mobile", "/index.html"]);
  offline = true;
  const shell = await scope.dispatchFetch(fakeRequest("/mobile", { mode: "navigate" }));
  assert.equal(shell.body, STARTUP_SHELL);
});

test("联网导航会补回缺失的脚本并保留完整的缓存外壳", async () => {
  const requests = [];
  const scope = createScope({
    cachedShell: html(STARTUP_SHELL),
    network: (url) => {
      const path = new URL(url).pathname;
      requests.push(path);
      if (path === STARTUP_ASSET) return fakeResponse({ contentType: "text/javascript" });
      return html(STARTUP_SHELL);
    },
  });
  await scope.dispatchFetch(fakeRequest("/mobile", { mode: "navigate" }));
  assert.deepEqual(requests, ["/mobile", STARTUP_ASSET]);
  assert.deepEqual(scope.cachedUrls(), [`${ORIGIN}${STARTUP_ASSET}`, `${ORIGIN}/index.html`]);
});

test("首次安装时 CacheStorage 打不开，Worker 仍能接管在线访问", async () => {
  const install = createScope({ failOpen: true });
  await install.dispatchLifecycle("install");
  assert.equal(install.calls.skipWaiting, 1);

  const activate = createScope({ failKeys: true });
  await activate.dispatchLifecycle("activate");
  assert.equal(activate.calls.claim, 1);
});

test("升级时未能建立新缓存，保留已经接管的 Worker 和旧缓存", async () => {
  const oldCache = "milevia-shell-v5-old";
  const scope = createScope({ failOpen: true, hasActiveWorker: true, existingCaches: [oldCache] });
  await assert.rejects(scope.dispatchLifecycle("install"), /cache storage unavailable/);
  assert.deepEqual(scope.storeNames(), [oldCache]);
  assert.equal(scope.calls.skipWaiting, 0);
});

test("缓存名包含当前构建版本", () => {
  assert.match(CACHE_NAME, /^milevia-shell-v\d+-test$/);
});
