import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { PageLoadError } from "./components/PageLoadError";
import { Capacitor } from "@capacitor/core";
import "./style.css";
import "./markdown.css";
import "./notification.css";
import "./components/context-menu.css";
import "./features/files/message-attachments.css";
import { getDesktopRuntime, isDesktop } from "./lib/runtime";
import { purgeServiceWorkerState, serviceWorkerPolicy } from "./lib/service-worker";

// 托盘面板窗口通过 Rust 注入 mode:"tray" 分流渲染：绕过主应用路由，
// 只挂载轻量的品牌弹出面板（不含 WebSocket 轮询等主窗逻辑）。
const isTray = getDesktopRuntime()?.mode === "tray";
const isDesktopAssistantWindow = getDesktopRuntime()?.mode === "desktop-assistant";

// Service Worker 只在「真正的网页」上注册：桌面端（Tauri）与手机 App（Capacitor）
// 的页面资源都是随包的本地文件，缓存它们没有收益，只会让 SW 缓存里的旧外壳引用
// 新安装包里已不存在的 /assets/index-<hash>.js，升级后第一次启动白屏
// （完整链路见 lib/service-worker.ts 顶部）。应用外壳走的是「主动注销 + 清缓存」，
// 否则已经装过旧版本的机器不会因为这次改动而恢复。
const serviceWorkerDecision = serviceWorkerPolicy({
  isTray,
  isDesktop: isDesktop(),
  isNativePlatform: Capacitor.isNativePlatform(),
  protocol: window.location.protocol,
});
if (serviceWorkerDecision === "purge") {
  void purgeServiceWorkerState();
} else if (serviceWorkerDecision === "register" && "serviceWorker" in navigator) {
  // 浏览器不支持 Service Worker 时 navigator.serviceWorker 根本不存在，直接注册会抛错。
  window.addEventListener("load", () => { void navigator.serviceWorker.register("/sw.js"); });
}

// 仅桌面端正式版（Tauri WebView 中，且非 vite dev）隐藏 WebView2 的默认右键菜单
// （返回/刷新/另存为/打印 等浏览器菜单），但保留文本输入处的系统编辑菜单
// （剪切/复制/粘贴/全选）。
// - 开发模式保留完整菜单，便于右键“检查元素”调试前端。
// - Web 端（移动远程页等）不抑制：浏览器自有右键/长按菜单（复制、保存图片等）仍可用。
if (!import.meta.env.DEV && isDesktop()) {
  document.addEventListener(
    "contextmenu",
    (event) => {
      // 仅文本编辑控件（输入框/文本域/可编辑富文本，含 CodeMirror 编辑器的
      // .cm-content）保留系统编辑菜单（剪切/复制/粘贴/全选）；checkbox/radio/range
      // 等非文本输入与其余位置一律抑制 WebView2 默认菜单（返回/刷新/另存为/打印）。
      // 应用自身的自定义右键菜单（文件树/文件标签页等）在各自的 onContextMenu 中
      // preventDefault，不受影响。
      const target = event.target;
      if (
        target instanceof Element &&
        target.closest(
          "input:not([type]), input[type='text'], input[type='search'], input[type='url'], " +
            "input[type='tel'], input[type='email'], input[type='password'], input[type='number'], " +
            "textarea, [contenteditable]:not([contenteditable='false'])",
        )
      ) {
        return;
      }
      event.preventDefault();
    },
    true, // 捕获阶段，先于 React 合成事件执行
  );
}

function showPageLoadError(error: unknown): void {
  console.error("[Milevia] 页面加载失败", error);
  root.render(<PageLoadError />);
}

const root = createRoot(document.getElementById("root")!, { onUncaughtError: showPageLoadError });
root.render(<div role="status" aria-live="polite" style={{ padding: 24 }}>正在加载页面…</div>);

async function bootstrap() {
  if (isDesktopAssistantWindow) {
    const { DesktopAssistant } = await import("./features/desktop-assistant/DesktopAssistant");
    root.render(<DesktopAssistant />);
    return;
  }
  if (isTray) {
    const { TrayPanel } = await import("./tray/TrayPanel");
    root.render(
      <StrictMode>
        <TrayPanel />
      </StrictMode>,
    );
    return;
  }

  const { App } = await import("./App");
  root.render(
    <StrictMode>
      <App />
    </StrictMode>,
  );
}

void bootstrap().catch(showPageLoadError);

