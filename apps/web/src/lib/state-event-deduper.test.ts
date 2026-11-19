import assert from "node:assert/strict";
import test from "node:test";
import { createStateEventDeduper } from "./state-event-deduper";

test("同一广播经 WS 和多个窗口转发只采纳一次", () => {
  const accept = createStateEventDeduper();
  assert.equal(accept({ id: "broadcast-1" }), true);
  assert.equal(accept({ id: "broadcast-1" }), false);
  assert.equal(accept({ id: "broadcast-1" }), false);
  assert.equal(accept({ id: "broadcast-2" }), true);
});

test("独立窗口分别去重；旧服务端无 ID 的事件仍可用", () => {
  const first = createStateEventDeduper(), second = createStateEventDeduper();
  assert.equal(first({ id: "1" }), true);
  assert.equal(second({ id: "1" }), true);
  assert.equal(first({}), true); assert.equal(first({}), true);
});

test("去重缓存有界，不随长期运行持续增长", () => {
  const accept = createStateEventDeduper(2);
  accept({ id: "1" }); accept({ id: "2" }); accept({ id: "3" });
  assert.equal(accept({ id: "2" }), false);
  assert.equal(accept({ id: "1" }), true);
});
