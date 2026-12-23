import { lazy, Suspense, useEffect, type ReactNode } from "react";
import { createBrowserRouter, RouterProvider, Route, Routes, useLocation } from "react-router-dom";
import { Capacitor } from "@capacitor/core";
import { UIPreferencesProvider } from "./stores/useUIPreferences";
import { TooltipProvider } from "./components/TooltipProvider";
import { PageLoadError } from "./components/PageLoadError";
import { loadAgentCatalog } from "./lib/agent-registry";
import { isDesktop } from "./lib/runtime";

const DesktopApp = lazy(() => import("./DesktopApp"));
const MobileRemotePage = lazy(() => import("./pages/MobileRemotePage"));
const SettingsPage = lazy(() => import("./pages/SettingsPage"));
const MobileProviders = lazy(async () => {
  const [{ MobileRemoteProvider }, { ProjectProvider }] = await Promise.all([
    import("./components/MobileRemoteProvider"),
    import("./stores/useProjectStore"),
  ]);
  return { default: ({ children }: { children: ReactNode }) => (
    <ProjectProvider><MobileRemoteProvider>{children}</MobileRemoteProvider></ProjectProvider>
  ) };
});

function PageLoading() {
  return (
    <div role="status" aria-live="polite" style={{ padding: 24 }}>
      正在加载页面…
    </div>
  );
}

function AppRoutes() {
  const location = useLocation();
  const pathname = location.pathname.replace(/\/+$/, "").toLowerCase();
  const mobileRoute = pathname === "/mobile" || pathname === "/mobile/settings";
  // 浏览器远程页使用移动端服务，Tauri 的远程管理页仍使用本地服务。
  if (!Capacitor.isNativePlatform() && (isDesktop() || !mobileRoute)) return <DesktopApp />;

  return (
    <MobileProviders>
      <Routes>
        <Route path="/settings" element={<SettingsPage />} />
        <Route path="/mobile/settings" element={<SettingsPage homePath="/mobile" />} />
        <Route path="*" element={<MobileRemotePage />} />
      </Routes>
    </MobileProviders>
  );
}

const router = createBrowserRouter([{ path: "*", element: <AppRoutes />, errorElement: <PageLoadError /> }]);

export function App() {
  useEffect(() => {
    void loadAgentCatalog().catch(() => undefined);
  }, []);

  return (
    <TooltipProvider>
      <UIPreferencesProvider>
        <Suspense fallback={<PageLoading />}>
          <RouterProvider router={router} />
        </Suspense>
      </UIPreferencesProvider>
    </TooltipProvider>
  );
}
