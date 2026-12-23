import assert from "node:assert/strict";
import test from "node:test";
import { CloudRequestRejected, commandRetryKey, submitMobileCommand, type UnconfirmedCommand } from "./mobile-command-retry";

for (const scope of ["task.create:p", "message:c"]) {
  test(`${scope} 提交后响应丢失，原样重试只落一条命令`, async () => {
    const retries = new Map<string, UnconfirmedCommand>();
    const commands = new Map<string, string>();
    let calls = 0;
    const submit = (body: string) => {
      const key = commandRetryKey(retries.get(scope), body, () => `key-${calls}`);
      return submitMobileCommand(retries, scope, { body, key }, async () => {
        commands.set(key, body);
        if (++calls === 1) throw new TypeError("connection closed");
        return { commandId: key };
      });
    };
    await assert.rejects(submit("original"), /暂时无法确认/);
    assert.equal(commandRetryKey(retries.get(scope), "edited", () => "different"), "different");
    assert.equal((await submit("original")).commandId, "key-0");
    assert.equal(commands.size, 1);
    await submit("original");
    assert.equal(commands.size, 2);
  });
}

test("明确拒绝不保留幂等键", async () => {
  const retries = new Map<string, UnconfirmedCommand>();
  await assert.rejects(submitMobileCommand(retries, "task", { key: "k", body: "{}" }, async () => {
    throw new CloudRequestRejected("电脑不在线");
  }), /电脑不在线/);
  assert.equal(retries.size, 0);
});
