import { useCallback, useState } from "react";
import { useOutletContext, useParams } from "react-router-dom";
import { invoke } from "@tauri-apps/api/core";
import { FilesPanel } from "../features/files/FilesPanel";
import { OPEN_FILE_STORAGE_KEY } from "../features/files/file-model";
import { useProjectContext } from "../stores/useProjectStore";
import { useActiveConversationId } from "../lib/use-active-conversation";
import { isDesktop } from "../lib/runtime";
import type { ProjectLayoutOutletContext } from "../components/ProjectLayout";
import "../files.css";

export default function FilesPage() {
  const { projectId } = useParams<{ projectId: string }>();
  const { project, registerNavigationGuard, navigateWithGuard } = useOutletContext<ProjectLayoutOutletContext>();
  const { api, projectStatuses } = useProjectContext();
  const conversationId = useActiveConversationId(projectId);
  // 只读一次：消费后立刻清掉，避免下次进入文件页又自动打开同一个文件。
  const [initialPath, setInitialPath] = useState<string | null>(() => sessionStorage.getItem(OPEN_FILE_STORAGE_KEY));
  const consumeInitialPath = useCallback(() => {
    sessionStorage.removeItem(OPEN_FILE_STORAGE_KEY);
    setInitialPath(null);
  }, []);

  // 检查当前项目是否有 AI 运行中
  const status = projectStatuses[projectId ?? ""];
  const isWorkspaceOccupied = status?.running === true;

  const handleAddToChat = useCallback((path: string) => {
    if (!projectId) return;
    sessionStorage.setItem("milevia_add_file_to_chat", path);
    navigateWithGuard(`/projects/${projectId}/conversations?addFile=true`);
  }, [projectId, navigateWithGuard]);

  const openInExplorer = useCallback((path: string, workspaceId: string) => {
    return invoke("open_project_entry_in_explorer", { projectId, conversationId, workspaceId, path });
  }, [projectId, conversationId]);

  if (!projectId || !project) return null;
  return (
    <FilesPanel
      projectId={projectId}
      conversationId={conversationId}
      copyAbsolutePath
      runner={project.runner}
      request={api}
      isWorkspaceOccupied={isWorkspaceOccupied}
      onAddToChat={handleAddToChat}
      onOpenInExplorer={isDesktop() && (project.localRunner || project.runner === "wsl-local") ? openInExplorer : undefined}
      nativeDownload={isDesktop()}
      registerNavigationGuard={registerNavigationGuard}
      initialPath={initialPath}
      onInitialPathConsumed={consumeInitialPath}
    />
  );
}
