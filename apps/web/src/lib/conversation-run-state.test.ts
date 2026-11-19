import assert from "node:assert/strict";
import test from "node:test";
import { isFinishedRunEvent, reconcileActiveRun } from "./conversation-run-state";

test("启动、排队和进度事件不能清除运行态", () => {
  for (const type of ["run.started", "run.queued", "run.progress", "assistant", "result"]) {
    assert.equal(isFinishedRunEvent(type), false, type);
  }
  for (const status of ["completed", "failed", "stopped", "interrupted", "cancelled"]) {
    assert.equal(isFinishedRunEvent(`run.${status}`), true);
  }
});

test("旧空闲快照不能清除刚开始或刚切换的回合", () => {
  assert.equal(reconcileActiveRun("new", "", null, new Set()), "new");
  assert.equal(reconcileActiveRun("new", "old", "old", new Set()), "new");
});

test("旧运行快照不能复活已结束的回合", () => {
  assert.equal(reconcileActiveRun("", "old", "old", new Set()), "");
  assert.equal(reconcileActiveRun("", "", "old", new Set(["old"])), "");
});

test("无并发变化时按服务端纠正状态，也能发现其他设备发起的任务", () => {
  assert.equal(reconcileActiveRun("old", "old", null, new Set()), "");
  assert.equal(reconcileActiveRun("", "", "remote", new Set()), "remote");
});

test("轮询与重连请求重叠时，旧响应不能让更新的运行快照丢失", () => {
  const finished = new Set<string>();
  let current = "old-run";
  // 两次请求都在 old-run 可见时发出；旧请求报空闲，新请求已看到 next-run。
  current = reconcileActiveRun(current, "old-run", null, finished, { version: 1, latestVersion: 2 });
  current = reconcileActiveRun(current, "old-run", "next-run", finished, { version: 2, latestVersion: 2 });
  assert.equal(current, "next-run");
  // 回包顺序反过来，也不能把 next-run 清空。
  current = reconcileActiveRun(current, "old-run", null, finished, { version: 1, latestVersion: 2 });
  assert.equal(current, "next-run");
});
