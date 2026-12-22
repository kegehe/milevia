import assert from "node:assert/strict";
import test from "node:test";
import type { ConversationWorkspace } from "../../lib/types.ts";
import { activeWorkspaceTitle, conversationWorkspaceLabel, isRemovableWorkspace, workspaceBranchName, workspaceDisplayLabel, workspaceTabLabel } from "./workspace-view.ts";

function workspace(overrides: Partial<ConversationWorkspace>): ConversationWorkspace {
  return {
    id: "w", conversationId: "c", generation: 1, mode: "project_shared", path: "/repo",
    state: "ready", active: false, createdAt: "2026-12-21T00:00:00Z", ...overrides,
  };
}

test("工作区展示标签区分项目主目录与隔离 Worktree 分支", () => {
  const shared = workspace({ mode: "project_shared", branch: "main" });
  const isolated = workspace({ mode: "isolated_worktree", branch: "milevia/conversation-abc-2", generation: 2 });
  assert.equal(workspaceDisplayLabel(shared), "项目主目录");
  assert.equal(workspaceDisplayLabel(isolated), "Worktree · milevia/conversation-abc-2");
  assert.equal(workspaceTabLabel(shared), "项目主目录");
  assert.equal(workspaceTabLabel(isolated), "milevia/conversation-abc-2");
  assert.equal(workspaceBranchName({ branch: "", generation: 3 }), "Worktree #3");
});

test("活动工作区标签与标题跟随当前分支", () => {
  const shared = workspace({ mode: "project_shared", active: false });
  const sharedActive = workspace({ mode: "project_shared", active: true });
  const isolated = workspace({ id: "w2", mode: "isolated_worktree", branch: "milevia/conversation-abc-2", generation: 2, active: true });
  assert.equal(conversationWorkspaceLabel([shared, isolated]), "milevia/conversation-abc-2");
  assert.equal(activeWorkspaceTitle([shared, isolated]), "Worktree · milevia/conversation-abc-2");
  assert.equal(conversationWorkspaceLabel([sharedActive, { ...isolated, active: false }]), "项目主目录");
  assert.equal(conversationWorkspaceLabel([]), "工作区");
});

test("只有服务端标记为可移除的闲置隔离工作区才允许清理", () => {
  const idle = workspace({ mode: "isolated_worktree", state: "ready", active: false, canRemove: true });
  assert.equal(isRemovableWorkspace(idle), true);
  assert.equal(isRemovableWorkspace({ ...idle, active: true }), false);
  assert.equal(isRemovableWorkspace({ ...idle, canRemove: false }), false);
  assert.equal(isRemovableWorkspace({ ...idle, mode: "project_shared" }), false);
});
