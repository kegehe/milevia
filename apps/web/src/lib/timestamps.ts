/** Date 只保留毫秒，此处补回 RFC3339Nano 的小数部分。 */
export function timestampNanoseconds(value: string): bigint | null {
  const milliseconds = Date.parse(value);
  if (!Number.isFinite(milliseconds)) return null;
  const fraction = /\.(\d+)(?:Z|[+-]\d{2}:\d{2})$/.exec(value)?.[1] ?? "";
  const remainingNs = fraction.padEnd(9, "0").slice(3, 9);
  return BigInt(milliseconds) * 1_000_000n + BigInt(remainingNs);
}
