import assert from "node:assert/strict";
import test from "node:test";
import { prepareSupervisionWrite, sendSupervisionWrite } from "./requests";

function storage() {
  const entries = new Map<string, string>();
  return { getItem: (key: string) => entries.get(key) ?? null, setItem: (key: string, value: string) => { entries.set(key, value); }, removeItem: (key: string) => { entries.delete(key); } };
}

test("托管写入响应丢失后按原始版本和请求标识重试", () => {
  const store = storage();
  const original = prepareSupervisionWrite(store, "/api/supervision/s/instructions", "POST", { stateVersion: 1, content: "保留改动" });
  const retry = prepareSupervisionWrite(store, "/api/supervision/s/instructions", "POST", { stateVersion: 4, content: "保留改动" });
  assert.deepEqual(retry, original);
  assert.equal(JSON.parse(retry.body).stateVersion, 1);
  const changed = prepareSupervisionWrite(store, "/api/supervision/s/instructions", "POST", { stateVersion: 4, content: "补充新要求" });
  assert.notEqual(changed.key, original.key);
  assert.deepEqual(prepareSupervisionWrite(store, "/api/supervision/s/instructions", "POST", { stateVersion: 5, content: "保留改动" }), original);
});

test("托管请求标识按会话、项目和操作隔离", () => {
  const store = storage(); const body = { stateVersion: 1, action: "pause" };
  const first = prepareSupervisionWrite(store, "/api/supervision/s/control", "POST", body);
  const second = prepareSupervisionWrite(store, "/api/supervision/other/control", "POST", body);
  assert.notEqual(first.key, second.key);
  assert.deepEqual(prepareSupervisionWrite(store, "/api/supervision/s/control", "POST", body), first);
});

test("同一接口的新请求成功后仍能重试先前丢失响应的请求", async t => {
  const store = storage();
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, "sessionStorage");
  Object.defineProperty(globalThis, "sessionStorage", { configurable: true, value: store });
  t.after(() => descriptor ? Object.defineProperty(globalThis, "sessionStorage", descriptor) : Reflect.deleteProperty(globalThis, "sessionStorage"));
  const path = "/api/supervision/s/instructions";
  const original = prepareSupervisionWrite(store, path, "POST", { stateVersion: 1, content: "第一条" });
  // 旧版在每个接口下保存单条待确认请求。
  store.setItem(`milevia.supervision.write:POST ${path}`, JSON.stringify(original));
  const newer = await sendSupervisionWrite(path, "POST", { stateVersion: 2, content: "第二条" }, async pending => pending);
  assert.notEqual(newer.key, original.key);
  assert.deepEqual(await sendSupervisionWrite(path, "POST", { stateVersion: 3, content: "第一条" }, async pending => pending), original);
  assert.equal(store.getItem(`milevia.supervision.write:POST ${path}`), null);
});

test("会话存储拒绝访问时，停止仍能发出并使用原请求标识重试", async t => {
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, "sessionStorage");
  Object.defineProperty(globalThis, "sessionStorage", {
    configurable: true,
    get() { throw new DOMException("Storage is blocked", "SecurityError"); },
  });
  t.after(() => descriptor ? Object.defineProperty(globalThis, "sessionStorage", descriptor) : Reflect.deleteProperty(globalThis, "sessionStorage"));
  const path = "/api/supervision/storage-denied/control";
  let sent: ReturnType<typeof prepareSupervisionWrite> | undefined;
  await assert.rejects(sendSupervisionWrite(path, "POST", { stateVersion: 1, action: "stop" }, async pending => {
    sent = pending;
    throw new Error("连接中断");
  }), /连接中断/);
  assert.ok(sent);
  const retry = await sendSupervisionWrite(path, "POST", { stateVersion: 2, action: "stop" }, async pending => pending);
  assert.deepEqual(retry, sent);
});

test("已确认的托管请求不会因会话存储清理失败而报错或重用旧标识", async t => {
  const store = storage();
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, "sessionStorage");
  Object.defineProperty(globalThis, "sessionStorage", { configurable: true, value: {
    ...store,
    removeItem() { throw new DOMException("Storage removal is blocked", "SecurityError"); },
  } });
  t.after(() => descriptor ? Object.defineProperty(globalThis, "sessionStorage", descriptor) : Reflect.deleteProperty(globalThis, "sessionStorage"));
  const path = "/api/supervision/storage-cleanup/control";
  const first = await sendSupervisionWrite(path, "POST", { stateVersion: 1, action: "pause" }, async pending => pending);
  const next = await sendSupervisionWrite(path, "POST", { stateVersion: 3, action: "pause" }, async pending => pending);
  assert.notEqual(next.key, first.key);
  assert.equal(JSON.parse(next.body).stateVersion, 3);
});

test("请求发出后存储读失败仍会清除已确认的请求", async t => {
  const store = storage();
  let blocked = false;
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, "sessionStorage");
  Object.defineProperty(globalThis, "sessionStorage", { configurable: true, value: {
    ...store,
    getItem(key: string) {
      if (blocked) throw new DOMException("Storage read is blocked", "SecurityError");
      return store.getItem(key);
    },
  } });
  t.after(() => descriptor ? Object.defineProperty(globalThis, "sessionStorage", descriptor) : Reflect.deleteProperty(globalThis, "sessionStorage"));
  const path = "/api/supervision/storage-read/control";
  await sendSupervisionWrite(path, "POST", { stateVersion: 1, action: "pause" }, async pending => {
    blocked = true;
    return pending;
  });
  assert.equal(store.getItem(`milevia.supervision.write:POST ${path}`), null);
});
