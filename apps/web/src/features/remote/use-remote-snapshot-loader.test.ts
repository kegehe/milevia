import assert from "node:assert/strict";
import test from "node:test";
import { createRemoteSnapshotLoader } from "./use-remote-snapshot-loader";

type Snapshot = { snapshotRevision: number; projects: string[] };

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((ok, fail) => { resolve = ok; reject = fail; });
  return { promise, resolve, reject };
}

function setup(request: (path: string) => Promise<Snapshot>, cache: string | null = null, writeCache: (target: string, value: Snapshot) => void = () => undefined) {
  const revision = { current: -1 };
  const generation = { current: 0 };
  const paths: string[] = [];
  const applied: Snapshot[] = [];
  const loader = createRemoteSnapshotLoader(() => ({
    instanceID: () => "instance-a",
    readToken: () => "token-a",
    request: (path) => { paths.push(path); return request(path); },
    requestPath: (id, baseline, force) => `/snapshots/${id}?revision=${baseline}&force=${force}`,
    normalize: (value) => {
      if (!Array.isArray(value.projects)) throw new Error("invalid snapshot");
      return { ...value, snapshotRevision: Number.isFinite(value.snapshotRevision) ? value.snapshotRevision : 0 };
    },
    mergeSnapshot: (value) => ({ ...value, projects: [...value.projects, "merged"] }),
    setSnapshot: (value) => applied.push(value),
    reportError: () => undefined,
    readCache: () => cache,
    writeCache,
    unavailableMessage: "unavailable",
  }), revision, generation);
  return { loader, revision, generation, paths, applied };
}

test("remote snapshot loader ignores a superseded request", async () => {
  const first = deferred<Snapshot>();
  const second = deferred<Snapshot>();
  let calls = 0;
  const state = setup(() => (++calls === 1 ? first.promise : second.promise));
  const oldRequest = state.loader();
  const currentRequest = state.loader();
  second.resolve({ snapshotRevision: 2, projects: ["new"] });
  first.resolve({ snapshotRevision: 1, projects: ["old"] });
  assert.equal((await oldRequest).outcome, "skipped");
  assert.equal((await currentRequest).outcome, "updated");
  assert.deepEqual(state.applied, [{ snapshotRevision: 2, projects: ["new", "merged"] }]);
});

test("a burst of background refreshes shares a slow first snapshot without discarding it", async () => {
  const pending = deferred<Snapshot>();
  const state = setup(() => pending.promise);
  const first = state.loader();
  for (let index = 0; index < 100; index++) assert.equal(state.loader({ background: true, silent: true }), first);
  assert.equal(state.paths.length, 1);
  pending.resolve({ snapshotRevision: 1, projects: ["visible"] });
  assert.equal((await first).outcome, "updated");
  assert.deepEqual(state.applied[0].projects, ["visible", "merged"]);
});

test("a forced background refresh waits behind the conditional read and runs once", async () => {
  const pending = deferred<Snapshot>();
  let calls = 0;
  const state = setup(() => ++calls === 1 ? pending.promise : Promise.resolve({ snapshotRevision: 2, projects: ["probe ready"] }));
  const first = state.loader();
  const forced = state.loader({ background: true, force: true });
  assert.equal(state.loader({ background: true, force: true }), forced);
  assert.equal(calls, 1);
  pending.resolve({ snapshotRevision: 1, projects: ["visible"] });
  await first;
  assert.equal((await forced).outcome, "updated");
  assert.deepEqual(state.paths, ["/snapshots/instance-a?revision=-1&force=false", "/snapshots/instance-a?revision=1&force=true"]);
});

test("invalidating a request also invalidates its queued forced refresh", async () => {
  const pending = deferred<Snapshot>();
  const state = setup(() => pending.promise);
  const first = state.loader();
  const forced = state.loader({ background: true, force: true });
  state.generation.current++;
  pending.resolve({ snapshotRevision: 1, projects: ["previous device"] });
  assert.equal((await first).outcome, "skipped");
  assert.equal((await forced).outcome, "skipped");
  assert.equal(state.paths.length, 1);
});

test("cached projects render while the first authoritative snapshot is still in flight", async () => {
  const pending = deferred<Snapshot>();
  const state = setup(() => pending.promise, JSON.stringify({ snapshotRevision: 1, projects: ["cached"] }));
  const request = state.loader({ cacheFirst: true });
  assert.deepEqual(state.applied[0].projects, ["cached", "merged"]);
  pending.resolve({ snapshotRevision: 2, projects: ["current"] });
  assert.equal((await request).outcome, "updated");
  assert.deepEqual(state.applied[1].projects, ["current", "merged"]);
});

test("an older network response keeps cached projects and reports the synchronization delay", async () => {
  const state = setup(async () => ({ snapshotRevision: 0, projects: [] }), JSON.stringify({ snapshotRevision: 3, projects: ["cached"] }));
  await state.loader({ cacheOnly: true });
  const stale = await state.loader({ force: true });
  assert.equal(stale.outcome, "failed");
  assert.equal(stale.snapshot, null);
  assert.match(stale.reason || "", /正在等待电脑重新同步/);
  assert.equal(state.revision.current, 3);
  assert.deepEqual(state.applied, [{ snapshotRevision: 3, projects: ["cached", "merged"] }]);
});

test("a failed refresh does not replace equal-revision live state with cached data", async () => {
  const cached = JSON.stringify({ snapshotRevision: 3, projects: ["cached"] });
  const state = setup(async () => { throw new Error("offline"); }, cached);
  await state.loader({ cacheOnly: true });
  assert.equal((await state.loader()).outcome, "failed");
  assert.equal(state.applied.length, 1);
});

test("remote snapshot loader ignores an old device epoch even when its token is reused", async () => {
  const pending = deferred<Snapshot>();
  let scope = 1;
  const revision = { current: -1 };
  const generation = { current: 0 };
  const applied: Snapshot[] = [];
  const loader = createRemoteSnapshotLoader(() => ({
    instanceID: () => "instance-a",
    readToken: () => "token-a",
    scopeKey: scope,
    request: () => pending.promise,
    requestPath: () => "/snapshots/instance-a",
    normalize: (value) => value,
    mergeSnapshot: (value) => value,
    setSnapshot: (value) => applied.push(value),
    reportError: () => undefined,
    readCache: () => null,
    writeCache: () => undefined,
    unavailableMessage: "unavailable",
  }), revision, generation);
  const request = loader();
  scope = 2;
  pending.resolve({ snapshotRevision: 1, projects: ["old"] });
  assert.deepEqual(await request, { outcome: "skipped", snapshot: null });
  assert.deepEqual(applied, []);
});

test("remote snapshot loader sends force refresh through the request path", async () => {
  const state = setup(async () => ({ snapshotRevision: 1, projects: [] }));
  await state.loader({ force: true });
  assert.deepEqual(state.paths, ["/snapshots/instance-a?revision=-1&force=true"]);
});

test("offline restore merges the server snapshot exactly once", async () => {
  const source = { snapshotRevision: 3, projects: ["server"] };
  let cache = "";
  const online = setup(async () => source, null, (_, value) => { cache = JSON.stringify(value); });
  const loaded = await online.loader();
  const offline = setup(async () => { throw new Error("offline"); }, cache);
  const restored = await offline.loader({ cacheOnly: true });
  assert.deepEqual(restored.snapshot, loaded.snapshot);
  assert.deepEqual(JSON.parse(cache), source);
});

test("remote snapshot loader merges realtime state into cached fallback", async () => {
  const state = setup(async () => { throw new Error("offline"); }, JSON.stringify({ snapshotRevision: 3, projects: ["cached"] }));
  const result = await state.loader();
  assert.equal(result.outcome, "failed");
  assert.deepEqual(result.snapshot, { snapshotRevision: 3, projects: ["cached", "merged"] });
});

test("remote snapshot loader can restore cached data immediately after instance lookup fails", async () => {
  const state = setup(async () => { throw new Error("unexpected network request"); }, JSON.stringify({ snapshotRevision: 3, projects: ["cached"] }));
  const result = await state.loader({ cacheOnly: true });
  assert.deepEqual(state.paths, []);
  assert.deepEqual(result, { outcome: "failed", snapshot: { snapshotRevision: 3, projects: ["cached", "merged"] }, reason: "unavailable" });
  assert.equal(state.revision.current, 3);
});

test("remote snapshot loader keeps the successful response if local storage is full", async () => {
  let requests = 0;
  const state = setup(
    async () => {
      if (++requests > 1) throw new Error("offline again");
      return { snapshotRevision: 4, projects: ["latest"] };
    },
    JSON.stringify({ snapshotRevision: 3, projects: ["cached"] }),
    () => { throw new DOMException("Storage is full", "QuotaExceededError"); },
  );
  const result = await state.loader();
  assert.deepEqual(result, { outcome: "updated", snapshot: { snapshotRevision: 4, projects: ["latest", "merged"] } });
  assert.deepEqual(await state.loader(), { outcome: "failed", snapshot: null, reason: "offline again" });
  assert.deepEqual(state.applied, [{ snapshotRevision: 4, projects: ["latest", "merged"] }]);
  assert.equal(state.revision.current, 4);
});

test("remote snapshot loader skips when no instance is selected", async () => {
  const revision = { current: -1 };
  const generation = { current: 0 };
  const loader = createRemoteSnapshotLoader(() => ({
    instanceID: () => "",
    readToken: () => "token-a",
    request: async () => ({ snapshotRevision: 1, projects: [] }),
    requestPath: () => "",
    normalize: (value) => value,
    mergeSnapshot: (value) => value,
    setSnapshot: () => undefined,
    reportError: () => undefined,
    readCache: () => null,
    writeCache: () => undefined,
    unavailableMessage: "unavailable",
  }), revision, generation);
  assert.deepEqual(await loader(), { outcome: "skipped", snapshot: null });
});
