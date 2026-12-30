// 任务看板页 — 包装 features/tasks/TaskBoard

import { useParams, useNavigate } from "react-router-dom";
import { TaskBoard } from "../features/tasks/TaskBoard";
import { useProjectContext } from "../stores/useProjectStore";
import { TasksSubnav } from "./TasksSubnav";

export default function TaskBoardPage() {
  const { projectId, taskId } = useParams<{ projectId: string; taskId?: string }>();
  const navigate = useNavigate();
  const { api, setError, projects } = useProjectContext();

  if (!projectId) return null;

  return (
    <div className="workspace-tab-panel">
      <TasksSubnav projectId={projectId} active="board" />
      <TaskBoard
        key={projectId}
        projectID={projectId}
        projectName={projects.find((project) => project.id === projectId)?.name || ""}
        initialTaskID={taskId}
        request={api}
        fail={setError}
        onDispatched={(conversationId) => {
          void navigate(`/projects/${projectId}/conversations/${conversationId}`);
        }}
      />
    </div>
  );
}
