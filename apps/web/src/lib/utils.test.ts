import assert from "node:assert/strict";
import test from "node:test";
import type { ConversationUsageResponse } from "./types";
import { conversationContextView, formatCost, usageInputWithoutCache, workspacePathForDisplay } from "./utils";

// 0 / 缺失 / NaN 都要走占位符：这些情况在数值上无法和「确实没花钱」区分，
// 打印 $0.0000 会被读成「统计完了，结果是 0 元」。
test("formatCost 对无费用数据返回占位符", () => {
  assert.equal(formatCost(0), "--");
  assert.equal(formatCost(Number.NaN), "--");
  assert.equal(formatCost(Number.POSITIVE_INFINITY), "--");
  assert.equal(formatCost(-1), "--");
});

test("formatCost 对正数保留四位小数", () => {
  assert.equal(formatCost(0.0001), "$0.0001");
  assert.equal(formatCost(1.23456), "$1.2346");
});

test("Codex 用量构成只计一次已包含在输入中的缓存 Token", () => {
  const usage = { inputTokens: 1000, cacheReadTokens: 600, cacheCreationTokens: 100 };
  assert.equal(usageInputWithoutCache("codex", usage), 300);
  assert.equal(usageInputWithoutCache("claude-code", usage), 1000);
});

test("Codex 上下文使用最近一次请求的占用并保留采样时间", () => {
  const sampledAt = "2026-12-29T02:12:19Z";
  const usage = {
    context: { runId: "previous", status: "completed", inputTokens: 88_126_332, contextInputTokens: 145_180, contextUsedTokens: 146_404, contextWindow: 475_000, contextRecordedAt: sampledAt },
  } as ConversationUsageResponse;
  const previous = conversationContextView(usage, "next", false);
  assert.equal(previous.tokens, 146_404);
  assert.equal(previous.percent, 31);
  assert.equal(previous.recordedAt, sampledAt);
  assert.equal(previous.status, "最近一次读数");

  const waiting = conversationContextView({
    ...usage,
    context: { ...usage.context, runId: "next", status: "running", contextInputTokens: 0, contextUsedTokens: undefined, contextWindow: 0 },
    previousContext: { contextInputTokens: 145_180, contextUsedTokens: 146_404, contextWindow: 475_000, recordedAt: sampledAt },
  }, "next", false);
  assert.equal(waiting.tokens, 146_404);
  assert.equal(waiting.previous, true);
  assert.equal(waiting.recordedAt, sampledAt);
});

test("上下文在新一轮上报前保留上次读数，上报后使用当前读数", () => {
  const usage = {
    context: { runId: "current", status: "running", available: false, contextInputTokens: 0, contextWindow: 100000 },
    previousContext: { contextInputTokens: 50000, contextWindow: 200000, recordedAt: "2026-12-26T03:00:00Z" },
  } as ConversationUsageResponse;

  const previous = conversationContextView(usage, "current", false);
  assert.equal(previous.percent, 25);
  assert.equal(previous.previous, true);
  assert.equal(previous.level, "pending");
  assert.equal(previous.status, "最近一次读数");
  assert.equal(previous.recordedAt, "2026-12-26T03:00:00Z");

  const waiting = conversationContextView({ ...usage, previousContext: undefined }, "current", false);
  assert.equal(waiting.percent, null);
  assert.equal(waiting.status, "等待工具上报");

  const unavailable = conversationContextView({
    ...usage,
    previousContext: undefined,
    contextReason: "当前 Codex 执行方式未提供上下文读数",
  }, "current", false);
  assert.equal(unavailable.percent, null);
  assert.equal(unavailable.status, "当前 Codex 执行方式未提供上下文读数");

  const live = { ...usage, context: { ...usage.context, available: true, contextInputTokens: 71000 } };
  assert.equal(conversationContextView(live, "current", false).percent, 71);
  assert.equal(conversationContextView(live, "current", false).level, "warning");
  assert.equal(conversationContextView(live, "next", false).previous, true);
  assert.equal(conversationContextView(live, true, true).previous, true);
  const completed = { ...live, context: { ...live.context, status: "completed", completedAt: "2026-12-26T03:05:00Z" } };
  const mobilePrevious = conversationContextView(completed, true, false);
  assert.equal(mobilePrevious.previous, true);
  assert.equal(mobilePrevious.recordedAt, "2026-12-26T03:05:00Z");

  live.context.contextWindow = 0;
  const tokenOnly = conversationContextView(live, "current", false);
  assert.equal(tokenOnly.percent, null);
  assert.equal(tokenOnly.used, "已用 71k tokens");
  assert.equal(tokenOnly.status, "窗口大小未知");
  assert.equal(conversationContextView(null, "", true).status, "上下文读取失败");
});

// WSL 项目卡片上已有企鹅图标，路径只保留发行版内部的部分，避免 \\wsl$\Ubuntu 挤占位置。
test("workspacePathForDisplay 剥掉 WSL UNC 前缀", () => {
  assert.equal(workspacePathForDisplay("\\\\wsl$\\Ubuntu\\home\\root\\projects"), "/home/root/projects");
  assert.equal(workspacePathForDisplay("\\\\wsl.localhost\\Ubuntu\\home\\dev"), "/home/dev");
  assert.equal(workspacePathForDisplay("\\\\WSL$\\Ubuntu\\srv\\app"), "/srv/app");
});

// 非 WSL 路径原样返回：Windows 盘符、Linux 绝对路径都不能被误改。
test("workspacePathForDisplay 保留非 WSL 路径", () => {
  for (const path of ["D:\\projects\\milevia", "/home/root/projects", "\\\\server\\share\\dir"]) {
    assert.equal(workspacePathForDisplay(path), path);
  }
});
