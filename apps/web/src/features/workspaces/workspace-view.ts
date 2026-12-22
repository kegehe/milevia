import type { ConversationWorkspace } from "../../lib/types";

// 工作区在界面上的统一称呼：project_shared 是项目主目录，isolated_worktree 才展示分支名。
// 以前只显示「工作区 #N」，用户看不出提交会落在哪条 Git 分支上。
export function workspaceBranchName(workspace: Pick<ConversationWorkspace, "branch" | "generation">): string {
  const branch = (workspace.branch || "").trim();
  return branch || `Worktree #${workspace.generation}`;
}

export function workspaceDisplayLabel(workspace: Pick<ConversationWorkspace, "mode" | "branch" | "generation">): string {
  if (workspace.mode !== "isolated_worktree") return "项目主目录";
  return `Worktree · ${workspaceBranchName(workspace)}`;
}

export function workspaceTabLabel(workspace: Pick<ConversationWorkspace, "mode" | "branch" | "generation">): string {
  if (workspace.mode !== "isolated_worktree") return "项目主目录";
  return workspaceBranchName(workspace);
}

export function conversationWorkspaceLabel(items: ConversationWorkspace[]): string {
  const active = items.find((item) => item.active && item.state === "ready");
  return active ? workspaceTabLabel(active) : "工作区";
}

export function activeWorkspaceTitle(items: ConversationWorkspace[]): string {
  const active = items.find((item) => item.active && item.state === "ready");
  return active ? workspaceDisplayLabel(active) : "";
}

export function isRemovableWorkspace(workspace: ConversationWorkspace): boolean {
  return workspace.mode === "isolated_worktree" && workspace.state === "ready" && !workspace.active && workspace.canRemove === true;
}
