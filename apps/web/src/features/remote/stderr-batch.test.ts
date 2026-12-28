import assert from "node:assert/strict";
import test from "node:test";
import { createStderrBatch, restoreCachedStderr } from "./stderr-batch";
import type { StderrEvent } from "./snapshot-notice-merge";

type Notice = { id: string; createdAt?: string; stderrEvents?: StderrEvent[]; stderrLines?: string[]; variant?: string; rawOutput?: string };
function entry(i: number, message = "same", conversationId = "c", id = "stderr:r") {
  const event = { id: String(i), message, createdAt: new Date(i).toISOString() };
  return { conversationId, notice: { id, stderrEvents: [event], stderrLines: [message] } };
}

test("legacy cached stderr is reclassified with or without event metadata", () => {
  const line = "ERROR codex_core::tools::router: error=apply_patch verification failed: Failed to find expected lines in D:/app/page.tsx:";
  const event = { id: "e", message: line, createdAt: new Date(1).toISOString() };
  const cached = { id: "stderr:r", runId: "r", merge: "append", createdAt: event.createdAt, stderrLines: [line], title: "old", variant: "error" };
  for (const stderrEvents of [undefined, [event]]) {
    const notice = restoreCachedStderr(JSON.parse(JSON.stringify({ ...cached, stderrEvents })));
    assert.equal(notice?.variant, "session");
    assert.equal(notice?.title, "CLI 提示");
    assert.equal(notice?.rawOutput, line);
    assert.equal(notice?.stderrEvents[0].id, stderrEvents ? "e" : "");
  }
  assert.equal(restoreCachedStderr({ ...cached, type: "stderr" }), null);
  assert.equal(restoreCachedStderr({ ...cached, stderrLines: [null] }), null);
  assert.equal(restoreCachedStderr({ ...cached, merge: "replace" }), null);
});

test("a burst publishes once, keeps distinct repeated lines and ignores redelivery", () => {
  const output: Notice[] = [];
  const batch = createStderrBatch<Notice>(({ notice }) => output.push(notice));
  for (let i = 0; i < 2000; i++) batch.push(entry(i));
  batch.push(entry(1));
  batch.flush();
  batch.flush();
  assert.equal(output.length, 1);
  assert.equal(output[0].stderrLines?.length, 2000);
});

test("a timer flush sorts patch lines and recomputes the notice before display", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const output: Notice[] = [];
  const batch = createStderrBatch<Notice>(({ notice }) => output.push(notice));
  const header = "ERROR codex_core::tools::router: error=apply_patch verification failed: Failed to find expected lines in a.ts:";
  batch.push(entry(2, "await click();"));
  t.mock.timers.tick(31);
  batch.push(entry(1, header));
  assert.equal(output.length, 0);
  t.mock.timers.tick(1);
  assert.equal(output[0].variant, "session");
  assert.equal(output[0].createdAt, new Date(1).toISOString());
  assert.equal(output[0].rawOutput, header + "\nawait click();");
});

test("conversation, run and non-stderr boundaries flush immediately, reset discards pending events", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const output: string[] = [];
  const batch = createStderrBatch<Notice>(({ conversationId, notice }) => output.push(conversationId + "/" + notice.id));
  batch.push(entry(1));
  batch.push(entry(2, "same", "d"));
  batch.push(entry(3, "same", "d", "stderr:s"));
  batch.push({ conversationId: "d", notice: { id: "failed" } });
  assert.deepEqual(output, ["c/stderr:r", "d/stderr:r", "d/stderr:s", "d/failed"]);
  batch.push(entry(4));
  batch.clear();
  t.mock.timers.tick(64);
  assert.equal(output.length, 4);
});
