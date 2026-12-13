// 托管页的代码变更对比。
//
// 后端只给出两个版本的完整文件（启动基线快照 / 当前快照），没有统一 diff；直接把
// 两份全文上下铺开，改一个字符也要在几百行里肉眼找。这里在前端算一份行级差异：
// 先裁掉共同前缀/后缀（托管改动通常只有几行），只对中间块做 LCS；过大时退化为
// “整块删除 + 整块新增”，仍然比两份全文好读，也不会把页面卡住。
export type DiffKind = "same" | "add" | "del" | "skip";
export type DiffRow = { kind: DiffKind; text: string; oldNo?: number; newNo?: number };
export type DiffResult = { rows: DiffRow[]; added: number; removed: number };

/** LCS 单元格上限：超过就退化，避免大文件把主线程算住。 */
const CELL_LIMIT = 1_000_000;
/** 改动行前后保留的上下文行数。 */
const CONTEXT = 3;

const splitLines = (text: string) => text === "" ? [] : text.split("\n");

type Op = { kind: "same" | "add" | "del"; text: string };

function middleOps(before: string[], after: string[]): Op[] {
	if (before.length * after.length > CELL_LIMIT) {
		return [...before.map(text => ({ kind: "del" as const, text })), ...after.map(text => ({ kind: "add" as const, text }))];
	}
	const n = before.length, m = after.length;
	const table = Array.from({ length: n + 1 }, () => new Uint32Array(m + 1));
	for (let i = n - 1; i >= 0; i--) {
		for (let j = m - 1; j >= 0; j--) {
			table[i][j] = before[i] === after[j] ? table[i + 1][j + 1] + 1 : Math.max(table[i + 1][j], table[i][j + 1]);
		}
	}
	const ops: Op[] = [];
	let i = 0, j = 0;
	while (i < n && j < m) {
		if (before[i] === after[j]) { ops.push({ kind: "same", text: before[i] }); i++; j++; }
		else if (table[i + 1][j] >= table[i][j + 1]) { ops.push({ kind: "del", text: before[i] }); i++; }
		else { ops.push({ kind: "add", text: after[j] }); j++; }
	}
	while (i < n) ops.push({ kind: "del", text: before[i++] });
	while (j < m) ops.push({ kind: "add", text: after[j++] });
	return ops;
}

export function diffRows(before: string, after: string): DiffResult {
	const a = splitLines(before), b = splitLines(after);
	let start = 0;
	while (start < a.length && start < b.length && a[start] === b[start]) start++;
	let endA = a.length, endB = b.length;
	while (endA > start && endB > start && a[endA - 1] === b[endB - 1]) { endA--; endB--; }
	const ops: Op[] = [
		...a.slice(0, start).map(text => ({ kind: "same" as const, text })),
		...middleOps(a.slice(start, endA), b.slice(start, endB)),
		...a.slice(endA).map(text => ({ kind: "same" as const, text })),
	];
	const numbered: DiffRow[] = [];
	let oldNo = 1, newNo = 1, added = 0, removed = 0;
	for (const op of ops) {
		if (op.kind === "same") numbered.push({ kind: "same", text: op.text, oldNo: oldNo++, newNo: newNo++ });
		else if (op.kind === "del") { numbered.push({ kind: "del", text: op.text, oldNo: oldNo++ }); removed++; }
		else { numbered.push({ kind: "add", text: op.text, newNo: newNo++ }); added++; }
	}
	// 只保留改动附近的上下文，其余折叠成“N 行未变化”，长文件也只需要看几屏。
	const keep = new Array<boolean>(numbered.length).fill(false);
	numbered.forEach((row, index) => {
		if (row.kind === "same") return;
		for (let k = Math.max(0, index - CONTEXT); k <= Math.min(numbered.length - 1, index + CONTEXT); k++) keep[k] = true;
	});
	const rows: DiffRow[] = [];
	for (let index = 0; index < numbered.length; index++) {
		if (keep[index]) { rows.push(numbered[index]); continue; }
		let end = index;
		while (end < numbered.length && !keep[end]) end++;
		rows.push({ kind: "skip", text: `${end - index} 行未变化` });
		index = end - 1;
	}
	return { rows, added, removed };
}
