import assert from "node:assert/strict";
import test from "node:test";
import { mergeProcess, mergeSessions, type ProcessEntry, type Session } from "./model";

test("托管历史按实际时间排序，保留同一毫秒内的精度", () => {
  const whole = "2026-12-16T00:12:05Z";
  const fraction = "2026-12-16T00:12:05.1Z";
  const later = "2026-12-16T08:12:05.100000001+08:00";
  const message = (id: string, cursor: number, createdAt: string): ProcessEntry =>
    ({ id, cursor, createdAt, runId: "run", agentRole: "test", taskId: "task" });
  const first = message("first", 3, whole);
  const second = message("second", 2, fraction);
  const third = message("third", 1, later);
  assert.deepEqual(mergeProcess(mergeProcess([], [third, first]), [second]), [first, second, third]);

  const session = (id: string, createdAt: string): Session => ({
    id, projectId: "project", state: "completed", stateVersion: 1, createdAt, recoveryState: "ready",
    activeMillis: 0, usedTurns: 0, reservedTurns: 0,
    budget: { maxActiveMillis: 1000, maxAgentTurns: 7, maxTurnMillis: 1000, maxFixRounds: 1, maxTransientRetries: 1, finalReservePercent: 20 },
  });
  const sessions = [session("first", whole), session("second", fraction), session("third", later)];
  assert.deepEqual(mergeSessions([], sessions).map(item => item.id), ["third", "second", "first"]);
});
