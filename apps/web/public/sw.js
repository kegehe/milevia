// Milevia 远程页的 Service Worker —— 只服务于「真正的网页」（手机浏览器打开远程页）。
//
// 桌面端（Tauri）与手机 App（Capacitor）**不注册**本文件，并且会主动注销历史注册、
// 清空 CacheStorage，原因见 src/lib/service-worker.ts 顶部：随包发布的本地资源一旦被
// SW 缓存，升级后旧外壳会引用新包里已不存在的 /assets/index-<hash>.js，
// 而缺资源的请求会被兜底成 HTML，最终表现为白屏。
//
// 这份脚本仍然要写得足够安全，原因同上：网页那边服务端也可能对缺失路径返回
// SPA 兜底的 index.html，缓存与兜底策略一旦写松，同样的白屏会在网页上重演。
//
// Vite 构建时写入对应的版本和入口依赖。修改缓存策略时递增下面的缓存版本。
const BUILD = { id: "dev", assets: [] };
const CACHE = `milevia-shell-v7-${BUILD.id}`;
const STARTUP_ASSETS = new Set(BUILD.assets);
// 只清理本应用自己的缓存：同一个 origin 上可能有别的页面也用 CacheStorage，
// 不能因为版本升级就把别人的东西删掉。
const CACHE_PREFIX = "milevia-shell-";
const SHELL = "/index.html";
const STATIC_DESTINATIONS = new Set(["script", "style", "image", "font", "manifest", "worker", "sharedworker"]);
const SCRIPT_TYPES = /^(?:application|text)\/(?:x-)?(?:java|ecma)script$|^text\/(?:javascript1\.[0-5]|jscript|livescript)$/;

function mediaType(response) {
  return (response.headers.get("content-type") || "").split(";", 1)[0].trim().toLowerCase();
}

function isHTML(type) {
  return type === "text/html" || type === "application/xhtml+xml";
}

function isAssetType(type, path) {
  if (/\.m?js$/.test(path)) return SCRIPT_TYPES.test(type);
  if (path.endsWith(".css")) return type === "text/css";
  return !isHTML(type);
}

async function precacheShell(repair = false) {
  const cache = await caches.open(CACHE).catch((cause) => {
    // 无法建立新缓存时保留已有 Worker。首次安装仍可接管并提供在线访问。
    if (!repair && self.registration.active) throw cause;
    return null;
  });
  if (!cache) return;
  const savedShell = repair ? await cache.match(SHELL) : undefined;
  const cachedShell = savedShell && isHTML(mediaType(savedShell)) ? savedShell : undefined;
  let assets = BUILD.assets;
  if (repair) {
    const cachedAssets = await Promise.all(assets.map((url) => cache.match(url)));
    assets = assets.filter((url, index) => {
      const cached = cachedAssets[index];
      return !cached || !isAssetType(mediaType(cached), url);
    });
    if (cachedShell && assets.length === 0) return;
  }
  const shell = cachedShell || await fetch(SHELL, { cache: "reload" });
  if (!shell.ok || shell.type !== "basic" || !isHTML(mediaType(shell))) throw new Error("milevia: invalid app shell");
  if (BUILD.shellHash) {
    // 发布交接时 HTML 与 Worker 可能来自不同构建，确认为同一版本后再接管。
    const digest = await crypto.subtle.digest("SHA-256", await shell.clone().arrayBuffer());
    const shellHash = Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, "0")).join("");
    if (shellHash !== BUILD.shellHash) throw new Error("milevia: app shell version mismatch");
  }

  // 首次加载的脚本和样式可能早于 Worker 接管，安装时主动下载同一版本的入口依赖。
  await Promise.all(assets.map(async (url) => {
    const response = await fetch(url, { cache: "reload" });
    if (!response.ok || response.type !== "basic" || !isAssetType(mediaType(response), url)) {
      throw new Error(`milevia: invalid startup asset ${url}`);
    }
    await cache.put(url, response);
  }));
  if (!cachedShell) await cache.put(SHELL, shell);
  if (!repair) {
    await Promise.all(["/manifest.webmanifest", "/milevia-mark.svg"].map((url) => cache.add(url).catch(() => undefined)));
  }
}

let shellRepair;

self.addEventListener("install", (event) => {
  event.waitUntil(precacheShell().then(() => self.skipWaiting()));
});

self.addEventListener("activate", (event) => {
  event.waitUntil(
    caches
      .keys()
      // 清掉历史版本的缓存：旧外壳是白屏的源头，必须随版本一起作废。
      .then((keys) =>
        Promise.all(
          keys
            .filter((key) => key !== CACHE && key.startsWith(CACHE_PREFIX))
            .map((key) => caches.delete(key)),
        ),
      )
      // 清理失败不应连累接管：拿不到缓存列表也得 claim。
      .catch(() => undefined)
      .then(() => self.clients.claim()),
  );
});

self.addEventListener("fetch", (event) => {
  const request = event.request;
  const url = new URL(request.url);
  if (request.method !== "GET" || url.origin !== self.location.origin) return;
  if (/^\/(api|v1|ws|health|updates)(\/|$)/.test(url.pathname)) return;

  const isNavigation = request.mode === "navigate";
  if (!isNavigation && !url.pathname.startsWith("/assets/") && !STATIC_DESTINATIONS.has(request.destination)) return;

  event.respondWith(fetch(request).then((response) => {
    const type = mediaType(response);
    if (isNavigation) {
      if (response.ok && response.type === "basic" && isHTML(type)) {
        // CacheStorage 可能单独被清理，联网打开页面时补齐当前版本的缺失条目。
        shellRepair ||= precacheShell(true).catch(() => undefined).finally(() => { shellRepair = undefined; });
        event.waitUntil(shellRepair);
      }
      return response;
    }
    // 服务器的 SPA 兜底也可能把 HTML 返回给缺失的资源。
    if (isHTML(type)) return Response.error();
    if (response.ok && response.type === "basic" && isAssetType(type, url.pathname)) {
      const copy = response.clone();
      event.waitUntil(caches.open(CACHE).then((cache) => cache.put(request, copy)).catch(() => undefined));
    }
    return response;
  }, async (cause) => {
    // 构建产物的内容由指纹 URL 确定。预缓存和浏览器的模块请求可能带不同的 Origin 头。
    const ignoreVary = !isNavigation && !url.search && STARTUP_ASSETS.has(url.pathname);
    const cached = await caches.match(isNavigation ? SHELL : request, { cacheName: CACHE, ignoreVary }).catch(() => undefined);
    if (cached) {
      const type = mediaType(cached);
      if (isNavigation ? isHTML(type) : isAssetType(type, url.pathname)) return cached;
    }
    throw cause;
  }));
});
