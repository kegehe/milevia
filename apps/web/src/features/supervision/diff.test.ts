import assert from "node:assert/strict";
import test from "node:test";
import { diffRows } from "./diff.ts";

test("托管变更：只显示改动行与上下文，长段未变化折叠", () => {
	const before = ["a", "b", "c", "d", "e", "f", "g", "h", "i", "j"].join("\n");
	const after = ["a", "b", "c", "d", "E", "f", "g", "h", "i", "j"].join("\n");
	const result = diffRows(before, after);
	assert.deepEqual([result.added, result.removed], [1, 1]);
	const changed = result.rows.filter(row => row.kind === "del" || row.kind === "add");
	assert.deepEqual(changed.map(row => [row.kind, row.text]), [["del", "e"], ["add", "E"]]);
	// 行号必须仍指向原文件位置：删除行用旧行号，新增行用新行号。
	assert.equal(changed[0].oldNo, 5);
	assert.equal(changed[1].newNo, 5);
	// 头尾的未变化行被折叠，而不是整份文件铺开。
	assert.equal(result.rows[0].kind, "skip");
	assert.equal(result.rows.at(-1)?.kind, "skip");
});

test("托管变更：新增文件、删除文件、无差异", () => {
	const added = diffRows("", "one\ntwo");
	assert.deepEqual([added.added, added.removed], [2, 0]);
	assert.deepEqual(added.rows.map(row => row.kind), ["add", "add"]);

	const removed = diffRows("one\ntwo", "");
	assert.deepEqual([removed.added, removed.removed], [0, 2]);
	assert.deepEqual(removed.rows.map(row => row.kind), ["del", "del"]);

	const same = diffRows("same\ntext", "same\ntext");
	assert.deepEqual([same.added, same.removed], [0, 0]);
	assert.deepEqual(same.rows.map(row => row.kind), ["skip"]);
});

test("托管变更：大文件退化为整块替换但不丢内容", () => {
	// 2000 × 2000 超过 LCS 上限，走退化路径；结果仍应包含全部删除与新增行。
	const before = Array.from({ length: 2000 }, (_, index) => `old-${index}`).join("\n");
	const after = Array.from({ length: 2000 }, (_, index) => `new-${index}`).join("\n");
	const result = diffRows(before, after);
	assert.equal(result.removed, 2000);
	assert.equal(result.added, 2000);
});
