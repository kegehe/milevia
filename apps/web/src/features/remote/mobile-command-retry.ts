// 仅为提交响应丢失的原请求保留幂等键。正常受理后立即释放，同内容的新操作仍有独立 ID。
export type UnconfirmedCommand = { body: string; key: string };

export class CloudRequestRejected extends Error {}

export function commandRetryKey(previous: UnconfirmedCommand | undefined, body: string, createKey: () => string) {
  return previous?.body === body ? previous.key : createKey();
}

export async function submitMobileCommand<T extends { commandId: string }>(
  retries: Map<string, UnconfirmedCommand>,
  scope: string,
  request: UnconfirmedCommand,
  send: () => Promise<T>,
): Promise<T> {
  const retry = retries.get(scope)?.key === request.key;
  retries.delete(scope);
  try {
    const result = await send();
    if (!result?.commandId) throw new Error("云端未返回命令 ID");
    return result;
  } catch (error) {
    if (error instanceof CloudRequestRejected && !retry) throw error;
    retries.set(scope, request);
    throw new Error("提交结果暂时无法确认。请先检查电脑端状态，原样重试会沿用同一条命令。");
  }
}
