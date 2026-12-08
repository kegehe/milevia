import { hash } from "node:crypto";
import { readFileSync } from "node:fs";
import { defineConfig } from "vite";
import { fileURLToPath } from "node:url";

const controlURL = process.env.VITE_CONTROL_URL || "http://127.0.0.1:8080";
const websocketURL = controlURL.replace(/^http/, "ws");
const cloudURL = process.env.VITE_CLOUD_URL || "";
const webRoot = fileURLToPath(new URL(".", import.meta.url));

export default defineConfig({
  root: webRoot,
  plugins: [{
    name: "milevia-offline-shell",
    apply: "build",
    generateBundle: {
      order: "post",
      handler(_, bundle) {
        const shell = bundle["index.html"];
        if (shell?.type !== "asset") return;

        const assets = new Set<string>();
        function collectStartupAssets(fileName: string) {
          const output = bundle[fileName];
          if (!output || assets.has(fileName)) return;
          assets.add(fileName);
          if (output.type === "chunk") {
            output.imports.forEach(collectStartupAssets);
            output.viteMetadata?.importedCss.forEach(collectStartupAssets);
          }
        }
        for (const output of Object.values(bundle)) {
          if (output.type !== "chunk") continue;
          const moduleID = output.facadeModuleId?.replaceAll("\\", "/");
          // 手机端入口会按需加载这些 chunk，包括离线重载后，以及没有已打开
          // 页面时的 Service Worker 更新。
          if (output.isEntry || moduleID?.endsWith("/src/App.tsx") ||
              moduleID?.endsWith("/src/components/MobileRemoteProvider.tsx") ||
              moduleID?.endsWith("/src/stores/useProjectStore.tsx") ||
              moduleID?.endsWith("/src/pages/SettingsPage.tsx") ||
              moduleID?.endsWith("/src/pages/MobileRemotePage.tsx")) {
            collectStartupAssets(output.fileName);
          }
        }

        const urls = [...assets].sort().map((fileName) => `/${fileName}`);
        const shellHash = hash("sha256", shell.source);
        const id = hash("sha256", JSON.stringify([shellHash, urls])).slice(0, 12);
        const worker = readFileSync(new URL("./public/sw.js", import.meta.url), "utf8");
        const source = worker.replace('const BUILD = { id: "dev", assets: [] };',
          `const BUILD = ${JSON.stringify({ id, shellHash, assets: urls })};`);
        if (source === worker) this.error("Service Worker 的预缓存配置注入失败");
        this.emitFile({ type: "asset", fileName: "sw.js", source });
      },
    },
  }],
  server: {
    proxy: {
      "/api": controlURL,
      "/ws": { target: websocketURL, ws: true },
      ...(cloudURL ? { "/v1": { target: cloudURL, changeOrigin: true, secure: true } } : {}),
    },
  },
});
