/**
 * 字节数的唯一显示出口。
 *
 * 文件树、手机端文件提示、设置页存储统计原先各有一份实现，同一个数值会显示成
 * 「1.0 KB」和「1.00 KB」两种写法，手机端还把单位封顶在 GB（1 TB 会显示成
 * 「1024.0 GB」）。要改精度或单位只需要改这里。
 *
 * 规则：0 与不足 1 KB 显示整数 B；1 KB 及以上固定一位小数；单位最高到 PB。
 */

const UNITS = ["B", "KB", "MB", "GB", "TB", "PB"];

export function formatSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return "—";
  // 先取整再判断阈值：1023.6 字节四舍五入后是 1024，应该显示 1.0 KB 而不是 1024 B。
  const size = Math.round(bytes);
  if (size < 1024) return `${size} B`;
  let value = size;
  let index = 0;
  // 用循环而不是 log：1024 的整数次幂在浮点 log 下可能落到 2.999…，会少进一位。
  while (value >= 1024 && index < UNITS.length - 1) {
    value /= 1024;
    index += 1;
  }
  return `${value.toFixed(1)} ${UNITS[index]}`;
}
