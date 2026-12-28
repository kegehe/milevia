import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import { createLogClassifier, classifyRunLogs, createRunCommand, isRunnableCommand, renameEnvironmentVariable, runCommandLabel, runDurationLabel, runLogIdentity, runLogPresentation, runLogText, selectedRunCommand, withRunCommands, type RunConfig } from "./run-model.ts";

function baseConfig(overrides: Partial<RunConfig> = {}): RunConfig {
	return { workDir: "", command: "", envVars: {}, executionTarget: "auto", commands: [], selectedCommandId: "", ...overrides };
}

test("resolves the selected command and falls back to the first one", () => {
	const commands = [
		{ id: "a", name: "开发环境", command: "npm run dev" },
		{ id: "b", name: "预发", command: "npm run dev:staging" },
	];
	assert.equal(selectedRunCommand(baseConfig({ commands, selectedCommandId: "b" }))?.id, "b");
	// 选中项被删/未选时回落到第一条，界面不会出现"没有选中项"的空态。
	assert.equal(selectedRunCommand(baseConfig({ commands, selectedCommandId: "gone" }))?.id, "a");
	assert.equal(selectedRunCommand(baseConfig({ commands, selectedCommandId: "" }))?.id, "a");
	assert.equal(selectedRunCommand(baseConfig()), undefined);
});

test("never treats a command without command text as the selected one", () => {
	// 空行只是「添加一条」留下的壳，后端保存时会丢弃它。若界面把它当成选中项，启动时就会
	// 发出一个后端不认识的命令 ID（"选中的启动命令已不存在"）。
	const commands = [
		{ id: "a", name: "开发环境", command: "npm run dev" },
		{ id: "blank", name: "", command: "" },
	];
	assert.equal(isRunnableCommand(commands[0]), true);
	assert.equal(isRunnableCommand(commands[1]), false);
	assert.equal(isRunnableCommand({ id: "b", name: "预发", command: "   " }), false);

	assert.equal(selectedRunCommand(baseConfig({ commands, selectedCommandId: "blank" }))?.id, "a");
	// 全部是空行时没有任何选中项，与后端"命令列表为空 → 请先配置启动命令"的判定一致。
	assert.equal(selectedRunCommand(baseConfig({ commands: [commands[1]], selectedCommandId: "blank" })), undefined);
	// 反之，列表里只要还有一条真命令，选中项就不会停在空行上。
	assert.equal(selectedRunCommand(baseConfig({ commands: [...commands, { id: "c", name: "", command: "go run ." }], selectedCommandId: "blank" }))?.id, "a");
});

test("keeps the selected command valid and the command mirror in sync on every edit", () => {
	const commands = [
		{ id: "a", name: "开发环境", command: "npm run dev" },
		{ id: "b", name: "预发", command: "npm run dev:staging" },
	];

	// 删除选中项后自动落到剩下的第一条，command 镜像跟着变。
	const removed = withRunCommands(baseConfig({ commands, selectedCommandId: "b" }), commands.filter((item) => item.id !== "a"));
	assert.equal(removed.selectedCommandId, "b");
	assert.equal(removed.command, "npm run dev:staging");
	const removedSelected = withRunCommands(baseConfig({ commands, selectedCommandId: "b" }), commands.filter((item) => item.id !== "b"), "");
	assert.equal(removedSelected.selectedCommandId, "a");
	assert.equal(removedSelected.command, "npm run dev");

	// 追加一条空命令不会顶掉当前选中项，镜像也不动。
	const appended = withRunCommands(baseConfig({ commands, selectedCommandId: "a", command: "npm run dev" }), [...commands, createRunCommand()]);
	assert.equal(appended.selectedCommandId, "a");
	assert.equal(appended.command, "npm run dev");

	// 清空所有命令时不能留下悬空的选中项或旧命令。
	const cleared = withRunCommands(baseConfig({ commands, selectedCommandId: "b", command: "npm run dev:staging" }), []);
	assert.deepEqual(cleared.commands, []);
	assert.equal(cleared.selectedCommandId, "");
	assert.equal(cleared.command, "");

	// 原配置不被就地修改（React 依赖引用变化决定重渲染）。
	const original = baseConfig({ commands, selectedCommandId: "a" });
	withRunCommands(original, [], "");
	assert.equal(original.selectedCommandId, "a");
});

test("renames an environment variable without clobbering its namesake", () => {
	const envVars = { PATH: "/usr/bin", PWD: "/home/app" };

	// 改名成已存在的键：拒绝，而不是把 PWD 的值悄悄覆盖掉。
	assert.deepEqual(renameEnvironmentVariable(envVars, "PATH", "PWD"), { ok: false, reason: "duplicate" });
	assert.equal(envVars.PWD, "/home/app");

	// 正常改名成功，且这一行留在原来的位置（不因"删旧键再追加"跳到末尾）。
	const renamed = renameEnvironmentVariable(envVars, "PATH", "NODE_PATH");
	assert.deepEqual(renamed, { ok: true, envVars: { NODE_PATH: "/usr/bin", PWD: "/home/app" } });
	assert.ok(renamed.ok);
	// deepEqual 不看键序，行序要单独钉：键序就是界面上的行序。
	assert.deepEqual(Object.keys(renamed.envVars), ["NODE_PATH", "PWD"]);
	// 原表不被就地修改。
	assert.deepEqual(envVars, { PATH: "/usr/bin", PWD: "/home/app" });

	// 首尾空白由改名收敛掉，据此判重。
	assert.deepEqual(renameEnvironmentVariable(envVars, "PATH", "  PWD  "), { ok: false, reason: "duplicate" });
	assert.deepEqual(renameEnvironmentVariable(envVars, "PATH", "  HOME  "), { ok: true, envVars: { HOME: "/usr/bin", PWD: "/home/app" } });

	// 键名被清空时不落库（空键名后端会判成非法），框里可以清空但不能就此产生一条无名变量。
	assert.deepEqual(renameEnvironmentVariable(envVars, "PATH", "   "), { ok: false, reason: "empty" });
	// 没改、或那一行已经不在了：同样不改动变量表。
	assert.deepEqual(renameEnvironmentVariable(envVars, "PATH", "PATH"), { ok: false, reason: "unchanged" });
	assert.deepEqual(renameEnvironmentVariable(envVars, "GONE", "OTHER"), { ok: false, reason: "missing" });

	// `__proto__` 是合法的 POSIX 变量名（后端 isPosixEnvName 放行）。重建映射时若写成
	// `next[新键] = 值`，这一项会被原型 setter 吃掉、变量凭空消失，所以走 Object.fromEntries。
	const proto = renameEnvironmentVariable({ PATH: "/usr/bin" }, "PATH", "__proto__");
	assert.deepEqual(proto, { ok: true, envVars: Object.fromEntries([["__proto__", "/usr/bin"]]) });
	assert.ok(proto.ok);
	assert.equal(Object.prototype.hasOwnProperty.call(proto.envVars, "__proto__"), true);
});

test("labels a command by its text, then by position", () => {
	assert.equal(runCommandLabel({ id: "a", name: " 开发环境 ", command: "npm run dev" }, 0), "npm run dev");
	assert.equal(runCommandLabel({ id: "a", name: "", command: " npm run dev " }, 0), "npm run dev");
	assert.equal(runCommandLabel({ id: "a", name: "", command: "" }, 2), "命令 3");
	// 每条新建的命令 ID 都不同：列表 key 与选中判定都靠它。
	assert.notEqual(createRunCommand().id, createRunCommand().id);
	assert.equal("name" in createRunCommand(), false);
});

test("uses semantic labels for standard-error logs", () => {
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "Info Waiting for your frontend dev server" }), { label: "输出", tone: "is-info" });
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "Warn Waiting for your frontend dev server" }), { label: "警告", tone: "is-warning" });
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "Error failed to start" }), { label: "错误", tone: "is-error" });
});

test("treats build-tool success/progress lines on stderr as plain output, not errors", () => {
	// cargo/编译器把成功、进度与 info 信息也写到 stderr，这些无害行不能标成“错误输出”。
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "Running DevCommand (`cargo run --no-default-features --color always --`)" }), { label: "输出", tone: "is-info" });
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "Running BeforeDevCommand (`npm run dev`)" }), { label: "输出", tone: "is-info" });
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "Finished `dev` profile [unoptimized + debuginfo] target(s) in 0.63s" }), { label: "输出", tone: "is-info" });
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "Info Watching D:\\projects\\Programs\\Levitaire\\src-tauri for changes..." }), { label: "输出", tone: "is-info" });
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "Compiling levitaire v0.1.0 (D:\\projects\\Programs\\Levitaire\\src-tauri\\src)" }), { label: "输出", tone: "is-info" });
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "Running `target\\debug\\levitaire.exe`" }), { label: "输出", tone: "is-info" });
	// 真正的错误与死代码警告仍保留各自语义。
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "error[E0433]: failed to resolve" }), { label: "错误", tone: "is-error" });
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "warning: struct `QuickInputSnippet` is never constructed" }), { label: "警告", tone: "is-warning" });
	assert.deepEqual(runLogPresentation({ stream: "stderr", text: "warning: `levitaire` (bin \"levitaire\") generated 2 warnings" }), { label: "警告", tone: "is-warning" });
});

test("shows the original error log text verbatim", () => {
  assert.equal(runLogText({ stream: "stderr", text: "Error failed to start" }), "Error failed to start");
  assert.equal(runLogText({ stream: "stderr", text: "npm ERR! code ERESOLVE" }), "npm ERR! code ERESOLVE");
  assert.equal(runLogText({ stream: "stderr", text: "ModuleNotFoundError: Cannot find module x" }), "ModuleNotFoundError: Cannot find module x");
  assert.equal(runLogText({ stream: "stderr", text: "sh: vite: not found" }), "sh: vite: not found");
  assert.equal(runLogText({ stream: "stderr", text: "permission denied" }), "permission denied");
  assert.equal(runLogText({ stream: "stderr", text: "exit code 1" }), "exit code 1");
  assert.equal(runLogText({ stream: "stderr", text: "go: module example.com/foo: malformed module path" }), "go: module example.com/foo: malformed module path");
  assert.equal(runLogText({ stream: "stderr", text: "错误：配置无效" }), "错误：配置无效");
});

test("两个输出通道按相同规则分类，原文保持不变", () => {
	const examples = {
		命令: ["$ node scripts/dev.mjs", "$ pnpm build:preview && pnpm --filter @aurum/api build", "$ tsc -p tsconfig.json", "$ nest build", "14:08:34 \x1b[31m$ echo Error: failed\x1b[0m"],
		输出: ["[dev] 检查端口占用...", "[ports] 3000 is free", "Listening on port 3000", "Use --warning to show warnings", "$  ", "No errors found"],
		成功: ["[dev] build:api 完成（4.7s）", "Found 0 errors.", "0 errors, 0 warnings", "Build completed successfully", "Process exited with code 0"],
		警告: ["npm WARN deprecated xyz", "[api] [WARN] failed to load optional plugin", "0 errors, 2 warnings", "警告：配置缺失", "(node:123) [DEP0005] DeprecationWarning: Buffer"],
		错误: ["npm ERR! code ERESOLVE", " ERR_PNPM_RECURSIVE_RUN_FIRST_FAIL  build", "[14:08:35] \x1b[31merror TS2322: Type\x1b[0m", "src/main.ts(1,2): error TS2304: name", "Process exited with code 1", "Found 1 error.", "错误：配置无效", "sh: vite: not found", "TypeError: invalid", "[dev] build failed", "[vite] Internal server error: invalid import", "[dev] [ERROR] invalid", "Exit code: 2", "[dev] 构建失败"],
	};
	for (const stream of ["stdout", "stderr"] as const) {
		for (const [label, lines] of Object.entries(examples)) {
			for (const text of lines) {
				const entry = { stream, text };
				assert.equal(runLogPresentation(entry).label, label, text);
				assert.equal(runLogText(entry), text);
			}
		}
	}
	assert.equal(runLogPresentation({ stream: "system", text: "Error: stopped" }).label, "系统");
});

test("日志徽标按语义着色，不依赖输出通道", () => {
	const styles = readFileSync(new URL("../../run.css", import.meta.url), "utf8");
	assert.match(styles, /grid-template-columns:\s*70px\s+52px\s+minmax\(0,\s*1fr\)/);
	assert.doesNotMatch(styles, /\.run-log-line\.(stderr|stdout)/);
	for (const tone of ["system", "is-command", "is-success", "is-warning", "is-error"]) {
		assert.ok(styles.includes(".run-log-line." + tone + " .run-log-stream"));
	}
});

test("runDurationLabel 按分钟向上取整，满一小时换算成小时", () => {
	const now = Date.parse("2026-10-10T12:00:00Z");
	assert.equal(runDurationLabel("2026-10-10T11:59:30Z", now), "已运行 1 分钟");
	assert.equal(runDurationLabel("2026-10-10T11:57:00Z", now), "已运行 3 分钟");
	assert.equal(runDurationLabel("2026-10-10T10:00:00Z", now), "已运行 2 小时");
	assert.equal(runDurationLabel("2026-10-10T10:02:00Z", now), "已运行 1 小时 58 分钟");
});

test("runDurationLabel 对非法或未来的时间返回空串（算不出不许伪装成刚运行）", () => {
	const now = Date.parse("2026-10-10T12:00:00Z");
	assert.equal(runDurationLabel("not-a-time", now), "");
	assert.equal(runDurationLabel("2026-10-10T12:00:01Z", now), "");
});

test("堆栈只计一次错误，保留交错的进度行并在系统事件处断开", () => {
	const lines = ["Error: bad", "progress", "    at main (index.js:1)", "Caused by: TypeError: bad", "warning: test", "    at unrelated", "Traceback (most recent call last):", '  File "a.py", line 1', "    raise ValueError()", "ValueError: bad", "Error: second", "stop", "    at unrelated"];
	const { rows, errors, warnings } = classifyRunLogs(lines.map((text, id) => ({
		id, text, timestamp: "", stream: id === 11 ? "system" : id === 1 ? "stdout" : "stderr",
	})));
	assert.deepEqual(errors.map(entry => entry.id), [0, 6, 10]);
	assert.equal(warnings, 1);
	assert.deepEqual(rows.filter(row => row.continuation).map(row => row.entry.id), [2, 3, 7, 8, 9]);
	assert.deepEqual(rows.filter(row => row.presentation.label === "错误").map(row => row.entry.id), [0, 2, 3, 6, 7, 8, 9, 10]);
});

test("工具前缀、文件位置和构建汇总不掩盖实际级别", () => {
	const examples = [
		["[Nest] 123 - 12/27/2026, 2:08:38 PM ERROR [Server] boom", "错误"],
		["[Nest] 123 - 12/27/2026, 2:08:38 PM WARN [Server] timeout", "警告"],
		["foo.cpp:8:2: error: invalid", "错误"],
		["main.cs(5,3): warning CS0001: failed to load", "警告"],
		["error.log updated", "输出"],
		["warning.json saved", "输出"],
		["Build completed successfully with 2 warnings", "警告"],
		["Compiled with warnings.", "警告"],
		["Build completed with 2 errors", "错误"],
		["[dev] $ node error.js", "命令"],
	];
	for (const [text, expected] of examples) {
		assert.equal(runLogPresentation({ stream: "stdout", text }).label, expected, text);
	}
});

test("带服务名和时间的堆栈跟随异常，普通英文句子不并入堆栈", () => {
	const lines = ["[api] Error: crash", "[api]     at main (a.js:5:2)", "14:08:34 [api] at a.js:6:2", "at noon", "[api] Traceback (most recent call last):", '[api]   File "main.py", line 1', "[api]     raise Exception()", "[api] Exception: bad"];
	const { rows, errors } = classifyRunLogs(lines.map((text, id) => ({ id, text, timestamp: "", stream: "stderr" })));
	assert.deepEqual(errors.map(entry => entry.id), [0, 4]);
	assert.deepEqual(rows.filter(row => row.continuation).map(row => row.entry.id), [1, 2, 5, 6, 7]);
});

test("并行启动的服务各自关联堆栈，命令和退出信息保留所属服务的语义", () => {
	const lines = [
		"\x1b[34m[api]\x1b[0m [Nest] 42 - 12/27/2026, 2:08:38 PM ERROR [Server] boom",
		"[worker] at main (a.js:1)", "[worker] Error: stopped", "[web] $ pnpm dev",
		"[api]     at start (api.js:1)", "[worker]     at stop (worker.js:2)",
		"[api] node scripts/dev-api.mjs exited with code 1",
		"[web] pnpm --filter @aurum/web dev exited with code 0",
		"[dev] 启动服务失败：spawn ENOENT", "[ports] 3000 is still occupied by 123",
		"[ports] 3001 is free", "[api] $ echo exited with code 1",
	];
	const { rows, errors } = classifyRunLogs(lines.map((text, id) => ({ id, text, timestamp: "", stream: "stderr" })));
	assert.deepEqual(errors.map(entry => entry.id), [0, 2, 6, 8, 9]);
	assert.deepEqual(rows.filter(row => row.continuation).map(row => row.entry.id), [4, 5]);
	assert.deepEqual(rows.map(row => row.presentation.label), [
		"错误", "输出", "错误", "命令", "错误", "错误", "错误", "成功", "错误", "错误", "输出", "命令",
	]);
});

test("缓存命中时仍按当前窗口重算堆栈，替换同 ID 的行后重新分类", () => {
	const classify = createLogClassifier();
	const head = { id: 1, stream: "stderr" as const, text: "Error: test", timestamp: "" };
	const frame = { ...head, id: 2, text: "    at main (a.js:1)" };
	assert.equal(classify([head, frame]).rows[1].continuation, true);
	assert.equal(classify([frame]).rows[0].presentation.label, "输出");
	const updated = classify([{ ...head, text: "warning: test" }, frame]);
	assert.equal(updated.errors.length, 0);
	assert.equal(updated.warnings, 1);
	assert.equal(updated.rows[1].continuation, false);
});

test("时间戳保留 Python 源码缩进，指示符和异常末行不重复计数", () => {
	const lines = ["Traceback (most recent call last):", '  File "sample.py", line 1, in <module>', "    result = 1/0", "             ~^~", "ZeroDivisionError: division by zero", "    at noon"];
	const { rows, errors } = classifyRunLogs(lines.map((line, id) => ({ id, text: "[api] 14:08:34 " + line, timestamp: "", stream: "stderr" })));
	assert.equal(errors.length, 1);
	assert.deepEqual(rows.filter(row => row.continuation).map(row => row.entry.id), [1, 2, 3, 4]);
});

test("混合汇总优先报告错误，缩进的普通句子不当作调用栈", () => {
	const lines = ["0 warnings, 1 error", "    at noon", "2 warnings, 1 error", "0 warnings, 0 errors", "1 warning, 0 errors", "[api]   [worker] $ node dev.js"];
	const { rows } = classifyRunLogs(lines.map((text, id) => ({ id, text, timestamp: "", stream: "stdout" })));
	assert.deepEqual(rows.map(row => row.presentation.label), ["错误", "输出", "错误", "成功", "警告", "命令"]);
});

test("同 ID 刷新保留定位，满窗口仅淘汰旧错误时可见末行不变", () => {
	const classify = createLogClassifier();
	const logs = Array.from({ length: 2000 }, (_, i) => ({
		id: i + 1, timestamp: "", stream: "stderr" as const, text: i < 100 ? "Error: old" : "progress",
	}));
	const initial = classify(logs).errors;
	const updated = { ...logs[0], text: "Error: updated" };
	assert.equal(runLogIdentity(initial[0]), runLogIdentity(updated));
	const next = classify([...logs.slice(1), { ...logs[1999], id: 2001 }]).errors;
	assert.equal(next.length, 99);
	assert.equal(runLogIdentity(initial[99]), runLogIdentity(next[98]));
	assert.notEqual(runLogIdentity(updated), runLogIdentity({ ...updated, id: 2002 }));
	const local = { ...updated, id: 0 };
	assert.notEqual(runLogIdentity(local), runLogIdentity({ ...local }));
});

test("窗口淘汰异常首行后，第一条保留的栈帧可定位，清空或更换来源不会延续", () => {
	const classify = createLogClassifier();
	const lines = ["[api] Error: bad", "[worker] at other (other.js:1)", "[api] at main (a.js:1)", "[api] at caller (b.js:2)"];
	const logs = lines.map((text, id) => ({ id, text, stream: "stderr" as const, timestamp: "" }));
	const { stacks } = classify(logs.slice(0, 1));
	const remaining = classify(logs.slice(1), stacks);
	assert.deepEqual(remaining.errors, [logs[2]]);
	assert.deepEqual(remaining.rows.map(row => row.presentation.label), ["输出", "错误", "错误"]);
	assert.deepEqual(remaining.rows.map(row => row.continuation), [false, false, true]);
	const next = classify(logs.slice(1, 3), stacks);
	assert.deepEqual(classify(logs.slice(3), next.stacks).errors, [logs[3]]);
	assert.equal(classify(logs.slice(1)).errors.length, 0);
	assert.equal(classify([{ ...logs[0], stream: "system" }, ...logs.slice(1)], stacks).errors.length, 0);
});

test("Vite 转换失败摘要和首条解析诊断只计一次，独立诊断仍为错误", () => {
	const lines = ["Transform failed with 1 error:", "", "\x1b[31m[PARSE_ERROR] \x1b[0mUnexpected token"];
	const logs = lines.map((text, id) => ({ id, text, stream: "stderr" as const, timestamp: "" }));
	const { rows, errors } = classifyRunLogs(logs);
	assert.deepEqual(errors, [logs[0]]);
	assert.equal(rows[2].continuation, true);
	assert.equal(rows[2].presentation.label, "错误");
	assert.deepEqual(classifyRunLogs(logs.slice(2)).errors, [logs[2]]);
});
