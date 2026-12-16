// 行为测试：直接调用 useMobilePairingClaim 内部的 submitMobilePairingClaim，
// 注入假的 request/device/忙碌与错误回调，断言可观察的调用顺序与结果。
// 不再读取 .ts 源码做正则断言。

import assert from "node:assert/strict";
import test from "node:test";
import { submitMobilePairingClaim, type MobilePairingClaimOptions } from "./use-mobile-pairing-claim";

const input = { code: "123456", validationError: "校验码无效", failureError: "配对失败" };

function setup(request?: MobilePairingClaimOptions["request"]) {
  const events: string[] = [];
  const errors: string[] = [];
  const requests: { path: string; init: RequestInit }[] = [];
  const options: MobilePairingClaimOptions = {
    request: request ?? (async <T>(path: string, init: RequestInit) => {
      requests.push({ path, init });
      return { instanceId: "instance-1", status: "pending" } as T;
    }),
    device: () => ({ deviceName: "我的手机", platform: "android" }),
    setBusy: (busy) => events.push(`busy:${busy}`),
    clearError: () => events.push("clear"),
    reportError: (message) => errors.push(message),
  };
  return { options, events, errors, requests };
}

test("rejects incomplete codes and blank pairing IDs before any network request", async () => {
  for (const candidate of ["", "12345", "1234567", "abcdef"]) {
    const { options, requests, errors, events } = setup();
    const result = await submitMobilePairingClaim(options, { ...input, code: candidate });
    assert.equal(result, null);
    assert.deepEqual(requests, [], `${candidate} 不应发请求`);
    assert.deepEqual(errors, [input.validationError]);
    assert.deepEqual(events, [], "校验失败不应切换忙碌状态");
  }

  const { options, requests, errors } = setup();
  assert.equal(await submitMobilePairingClaim(options, { ...input, pairingID: "   " }), null);
  assert.deepEqual(requests, []);
  assert.deepEqual(errors, [input.validationError]);
});

test("valid code posts a trimmed device payload and toggles busy around the request", async () => {
  const { options, requests, events } = setup();

  const result = await submitMobilePairingClaim(options, { ...input, code: " 123456 " });

  assert.deepEqual(result, { instanceId: "instance-1", status: "pending" });
  assert.deepEqual(events, ["busy:true", "clear", "busy:false"]);
  assert.equal(requests.length, 1);
  assert.equal(requests[0].path, "/v1/pairings/claim");
  assert.equal(requests[0].init.method, "POST");
  assert.deepEqual(JSON.parse(String(requests[0].init.body)), {
    code: "123456",
    deviceName: "我的手机",
    platform: "android",
  });
});

test("a scanned pairing ID selects the per-pairing claim endpoint", async () => {
  const { options, requests } = setup();

  await submitMobilePairingClaim(options, { ...input, pairingID: " pair/1 " });

  assert.equal(requests[0].path, "/v1/pairings/pair%2F1/claim");
});

test("network failures surface the error and always release the busy flag", async () => {
  const withError = setup(async () => { throw new Error("云端拒绝配对"); });
  assert.equal(await submitMobilePairingClaim(withError.options, input), null);
  assert.deepEqual(withError.errors, ["云端拒绝配对"]);
  assert.deepEqual(withError.events, ["busy:true", "clear", "busy:false"]);

  const withNonError = setup(async () => { throw "offline"; });
  assert.equal(await submitMobilePairingClaim(withNonError.options, input), null);
  assert.deepEqual(withNonError.errors, [input.failureError]);
  assert.equal(withNonError.events.at(-1), "busy:false");
});
