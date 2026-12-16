import assert from "node:assert/strict";
import test from "node:test";
import { formatSize } from "./format-size";

// 三个页面（文件树、手机端提示、设置页存储统计）共用这一个出口，
// 这些断言就是它们的显示契约。
test("formatSize 对不足 1 KB 的值用整数 B", () => {
  assert.equal(formatSize(0), "0 B");
  assert.equal(formatSize(1), "1 B");
  assert.equal(formatSize(1023), "1023 B");
  assert.equal(formatSize(1023.6), "1.0 KB");
});

test("formatSize 从 1 KB 起固定一位小数", () => {
  assert.equal(formatSize(1024), "1.0 KB");
  assert.equal(formatSize(10 * 1024), "10.0 KB");
  assert.equal(formatSize(1536), "1.5 KB");
});

test("formatSize 的单位一路到 TB/PB，不会停在 GB", () => {
  assert.equal(formatSize(1024 ** 4), "1.0 TB");
  assert.equal(formatSize(1024 ** 5), "1.0 PB");
});

test("formatSize 对负数与非有限值给占位符", () => {
  assert.equal(formatSize(-1), "—");
  assert.equal(formatSize(Number.NaN), "—");
  assert.equal(formatSize(Number.POSITIVE_INFINITY), "—");
});
