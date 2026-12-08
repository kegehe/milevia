import { lazy, Suspense, useEffect, type ComponentType } from "react";
import { Navigate, Route, Routes, useLocation, useNavigate, useParams } from "react-router-dom";
import { NotificationProvider } from "./components/NotificationProvider";
import { NotificationInvalidationBridge } from "./components/NotificationInvalidationBridge";
import { ProcessStatusProvider } from "./components/ProcessStatusProvider";
import { LiveEventsProvider } from "./components/LiveEventsProvider";
import { ProjectProvider, useProjectContext } from "./stores/useProjectStore";
import { UpdateBanner } from "./features/updater/UpdateBanner";
import { WorkspacePageLoadError } from "./components/WorkspacePanelErrorBoundary";

function lazyWorkspacePage(load: () => Promise<{ default: ComponentType }>) {
  return lazy(() => load().catch((cause) => { throw new WorkspacePageLoadError(cause); }));
}

const DashboardPage = lazy(() => import("./pages/DashboardPage"));
const ImportProjectPage = lazy(() => import("./pages/ImportProjectPage"));
const SSHManagerPage = lazy(() => import("./pages/SSHManagerPage"));
const loadProjectLayout = () => import("./components/ProjectLayout");
const loadConversationPage = () => import("./pages/ConversationPage");
const ProjectLayout = lazy(loadProjectLayout);
const ConversationPage = lazyWorkspacePage(loadConversationPage);
const TaskBoardPage = lazyWorkspacePage(() => import("./pages/TaskBoardPage"));
const ScheduledTasksPage = lazyWorkspacePage(() => import("./pages/ScheduledTasksPage"));
const OrchestrationPage = lazyWorkspacePage(() => import("./pages/OrchestrationPage"));
const SupervisionPage = lazyWorkspacePage(() => import("./pages/SupervisionPage"));
const GitWorkbenchPage = lazyWorkspacePage(() => import("./pages/GitWorkbenchPage"));
const ProjectRunPage = lazyWorkspacePage(() => import("./pages/ProjectRunPage"));
const InsightsPage = lazyWorkspacePage(() => import("./pages/InsightsPage"));
const FilesPage = lazyWorkspacePage(() => import("./pages/FilesPage"));
const AgentProfilesPage = lazy(() => import("./pages/AgentProfilesPage"));
const McpManagerPage = lazy(() => import("./pages/McpManagerPage"));
const CliToolsPage = lazy(() => import("./pages/CliToolsPage"));
const PluginsPage = lazy(() => import("./pages/PluginsPage"));
const TerminalPage = lazyWorkspacePage(() => import("./pages/TerminalPage"));
const SettingsPage = lazy(() => import("./pages/SettingsPage"));
const MobileRemotePage = lazy(() => import("./pages/MobileRemotePage"));

function PageLoading() {
  return (
    <div role="status" aria-live="polite" style={{ padding: 24 }}>
      正在加载页面…
    </div>
  );
}

declare global {
  interface Window {
    /** 托盘面板通过 Rust 注入触发的主窗口客户端路由导航钩子。 */
    __mileviaNavigate?: (path: string) => void;
  }
}

function NavigationBridge() {
  const navigate = useNavigate();
  useEffect(() => {
    window.__mileviaNavigate = (path: string) => navigate(path);
    return () => {
      delete window.__mileviaNavigate;
    };
  }, [navigate]);
  return null;
}

function RedirectToTaskBoard() {
  const { projectId } = useParams<{ projectId: string }>();
  return <Navigate to={`/projects/${projectId}/tasks/board`} replace />;
}

function PreloadConversationRoute() {
  const { pathname } = useLocation();
  const { projectsLoaded, projects } = useProjectContext();
  useEffect(() => {
    if (pathname !== "/" || !projectsLoaded || projects.length === 0) return;
    const preload = () => { void Promise.all([loadProjectLayout(), loadConversationPage()]).catch(() => {}); };
    if (!window.requestIdleCallback) {
      const timer = window.setTimeout(preload, 350);
      return () => window.clearTimeout(timer);
    }
    const id = window.requestIdleCallback(preload, { timeout: 1_500 });
    return () => window.cancelIdleCallback(id);
  }, [pathname, projectsLoaded, projects.length]);
  return null;
}

export default function DesktopApp() {
  return (
    <NotificationProvider>
      <LiveEventsProvider>
        <ProcessStatusProvider>
          <ProjectProvider>
            <NotificationInvalidationBridge />
            <NavigationBridge />
            <PreloadConversationRoute />
            <UpdateBanner />
            <Suspense fallback={<PageLoading />}>
              <Routes>
                <Route path="/" element={<DashboardPage />} />
                <Route path="/projects/import" element={<ImportProjectPage />} />
                <Route path="/ssh-manager" element={<SSHManagerPage />} />
                <Route path="/mcp-manager" element={<McpManagerPage />} />
                <Route path="/cli-tools" element={<CliToolsPage />} />
                <Route path="/plugins" element={<PluginsPage />} />
                <Route path="/agent-profiles" element={<AgentProfilesPage />} />
                <Route path="/settings" element={<SettingsPage />} />
                <Route path="/mobile" element={<MobileRemotePage />} />
                <Route path="/projects/:projectId" element={<ProjectLayout />}>
                  <Route index element={<Navigate to="conversations" replace />} />
                  <Route path="conversations" element={<ConversationPage />} />
                  <Route path="conversations/:conversationId" element={<ConversationPage />} />
                  <Route path="tasks" element={<RedirectToTaskBoard />} />
                  <Route path="tasks/board" element={<TaskBoardPage />} />
                  <Route path="tasks/board/:taskId" element={<TaskBoardPage />} />
                  <Route path="tasks/schedules" element={<ScheduledTasksPage />} />
                  <Route path="tasks/schedules/:scheduledTaskId" element={<ScheduledTasksPage />} />
                  <Route path="tasks/:taskId" element={<TaskBoardPage />} />
                  <Route path="orchestration" element={<OrchestrationPage />} />
                  <Route path="supervision" element={<SupervisionPage />} />
                  <Route path="files" element={<FilesPage />} />
                  <Route path="git" element={<GitWorkbenchPage />} />
                  <Route path="run" element={<ProjectRunPage />} />
                  <Route path="terminal" element={<TerminalPage />} />
                  <Route path="insights" element={<InsightsPage />} />
                </Route>
                <Route path="*" element={<Navigate to="/" replace />} />
              </Routes>
            </Suspense>
          </ProjectProvider>
        </ProcessStatusProvider>
      </LiveEventsProvider>
    </NotificationProvider>
  );
}
