import assert from "node:assert/strict";
import test from "node:test";
import { mergeSnapshotNotices, mergeStderrEvents } from "./snapshot-notice-merge";

test("out-of-order stderr keeps Go timestamp precision within one millisecond", () => {
  const header = { id: "h", message: "patch", createdAt: "2026-12-27T03:12:03.5161Z" };
  const source = { id: "s", message: "await run();", createdAt: "2026-12-27T03:12:03.516100001Z" };
  assert.deepEqual(mergeStderrEvents([source], [header]), [header, source]);
  assert.deepEqual(mergeStderrEvents([], [source, header]), [header, source]);
});

test("stderr replay keeps identical source lines from different attempts and restores order", () => {
  const first = { id: "1", message: "await run();", createdAt: "2026-12-27T03:12:03Z" };
  const retry = { ...first, id: "2", createdAt: "2026-12-27T03:12:24Z" };
  const shortened = { ...first, message: "await" };
  assert.deepEqual(mergeStderrEvents([retry, shortened], [first, retry]), [first, retry]);
  assert.deepEqual(mergeStderrEvents([first], [shortened]), [first]);
});

type Notice = { id: string; merge?: "append" | "replace"; stderrLines?: string[] };
type Snapshot = { projects: Array<{ conversations: Array<{ id: string; notices?: Notice[] }> }> };

const parse = (value: unknown): Notice[] => Array.isArray(value) ? value as Notice[] : [];
const combine = (server: Notice[], local: Notice[]) => [...server, ...local.filter((notice) => !server.some((item) => item.id === notice.id))];

test("快照确认普通通知后消费本地缓冲", () => {
  const pending = new Map([["c1", [{ id: "n1" }]]]);
  const snapshot: Snapshot = { projects: [{ conversations: [{ id: "c1", notices: [{ id: "n1" }] }] }] };
  const merged = mergeSnapshotNotices(snapshot, pending, parse, combine);
  assert.equal(pending.has("c1"), false);
  assert.deepEqual(merged.projects[0].conversations[0].notices, [{ id: "n1" }]);
});

test("replace 通知在快照带回旧记录时继续保留本地终态", () => {
  const pending = new Map([["c1", [{ id: "n1", merge: "replace" }]]]);
  const snapshot: Snapshot = { projects: [{ conversations: [{ id: "c1", notices: [{ id: "n1" }] }] }] };
  const merged = mergeSnapshotNotices(snapshot, pending, parse, combine);
  assert.deepEqual(pending.get("c1"), [{ id: "n1", merge: "replace" }]);
  assert.deepEqual(merged.projects[0].conversations[0].notices, [{ id: "n1" }]);
});

test("older snapshots retain later stderr lines until the snapshot contains them", () => {
  const startup: Notice = { id: "stderr:run", merge: "append", stderrLines: ["Notion startup pending"] };
  const authorization: Notice = { ...startup, stderrLines: [...startup.stderrLines!, "Notion auth required"] };
  const pending = new Map([["c1", [authorization]]]);
  const snapshot = (notice: Notice): Snapshot => ({ projects: [{ conversations: [{ id: "c1", notices: [notice] }] }] });
  const mergeLines = (server: Notice[], local: Notice[]) => [{
    ...server[0],
    stderrLines: [...new Set([...(server[0].stderrLines ?? []), ...(local[0]?.stderrLines ?? [])])],
  }];
  const merged = mergeSnapshotNotices(snapshot(startup), pending, parse, mergeLines);
  assert.deepEqual(merged.projects[0].conversations[0].notices, [authorization]);
  assert.deepEqual(pending.get("c1"), [authorization]);

  const caughtUp = mergeSnapshotNotices(snapshot(authorization), pending, parse, mergeLines);
  assert.deepEqual(caughtUp.projects[0].conversations[0].notices, [authorization]);
  assert.equal(pending.has("c1"), false);
});

test("快照截断过的长行仍算已确认，不会让 pending 永远清不掉", () => {
  const full = `${"x".repeat(1200)} tail`;
  const truncated = full.slice(0, 1000);
  const notice: Notice = { id: "stderr:run", merge: "append", stderrLines: [full] };
  const pending = new Map([["c1", [notice]]]);
  const snapshot: Snapshot = { projects: [{ conversations: [{ id: "c1", notices: [{ id: "stderr:run", merge: "append", stderrLines: [truncated] }] }] }] };
  const merged = mergeSnapshotNotices(snapshot, pending, parse, combine);
  assert.equal(pending.has("c1"), false);
  assert.deepEqual(merged.projects[0].conversations[0].notices?.[0].stderrLines, [truncated]);
});

test("a snapshot with one of two identical stderr events leaves the other pending", () => {
  const first = { id: "1", message: "same", createdAt: "2026-12-27T03:12:03Z" };
  const retry = { ...first, id: "2" };
  const saved = { id: "stderr:r", merge: "append" as const, stderrLines: ["same"], stderrEvents: [first] };
  const local = { ...saved, stderrLines: ["same", "same"], stderrEvents: [first, retry] };
  const pending = new Map([["c", [local]]]);
  for (const notice of [saved, local]) {
    const snapshot = { projects: [{ conversations: [{ id: "c", notices: [notice] }] }] };
    mergeSnapshotNotices(snapshot, pending, () => [notice], (server) => server);
    assert.equal(pending.has("c"), notice === saved);
  }
});
