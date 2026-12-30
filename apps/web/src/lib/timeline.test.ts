import assert from "node:assert/strict";
import test from "node:test";

import { buildTimeline, cliOutputDiagnostic, eventDiagnostic } from "./timeline.ts";
import type { Event, TimelineItem } from "./types.ts";

const at = "2026-07-30T11:29:00.000Z";

const mismatch = (time: string, path = "D:\\aurum\\(dashboard)\\library\\page.spec.tsx") =>
  `2026-12-27T${time}Z ERROR codex_core::tools::router: error=apply_patch verification failed: Failed to find expected lines in ${path}:`;

test("patch retries fold source excerpts without asserting recovery or hiding terminal failure", () => {
  const lines = [
    mismatch("03:12:03.516122"),
    "await userEvent.click(screen.getByRole('button', { name: '鏌ョ湅 Asset 0 璇︽儏' }));",
    "await waitFor(() => expect(vi.mocked(getAsset)).toHaveBeenCalledWith('a0'));",
    "expect(await screen.findByText('鐢熸垚灏侀潰')).toBeInTheDocument();",
    mismatch("03:12:24.682370"),
    "await userEvent.click(screen.getByRole('button', { name: '?? Asset 0 ???' }));",
    "expect(await screen.findByText('??????')).toBeInTheDocument();",
  ];
  const timeline = buildTimeline([], [
    ...lines.map((message, i) => event(String(i), "stderr", { message })),
    event("end", "run.failed", { error: "Codex 运行失败：exit status 1" }),
  ]);
  const [notice] = timeline.filter((item) => item.kind === "system");
  assert.equal(notice.system.detail, "library/page.spec.tsx 未找到补丁要匹配的原文（2 次）。");
  assert.equal(notice.system.rawOutput, lines.join("\n"));
  assert.deepEqual(timeline.filter((item) => item.kind === "error").map((item) => item.detail), ["Codex 运行失败：exit status 1"]);
  assert.deepEqual(cliOutputDiagnostic([lines.join("\r\n")]), cliOutputDiagnostic(lines));
});

test("patch classification is independent of how lines are grouped into events", () => {
  const lines = [
    mismatch("03:12:03"), "await click();", "expect(x);",
    mismatch("03:12:24"), "await click();", "expect(x);",
  ];
  const expected = cliOutputDiagnostic(lines);
  assert.equal(expected?.noticeOnly, true);
  assert.equal(expected?.rawOutput, lines.join("\n"));
  // 每个相邻行之间都可能是消息边界，也可能只是换行。
  for (let mask = 0; mask < 2 ** (lines.length - 1); mask++) {
    const chunks = [lines[0]];
    for (let i = 1; i < lines.length; i++) {
      if (mask & (1 << (i - 1))) chunks.push(lines[i]);
      else chunks[chunks.length - 1] += "\r\n" + lines[i];
    }
    assert.deepEqual(cliOutputDiagnostic(chunks), expected, String(mask));
  }
});

test("Go patch context stays in the raw output instead of becoming a separate error", () => {
  const lines = [
    mismatch("07:39:44.890929", "D:\\projects\\Programs\\milevia\\apps\\cloud-control\\internal\\cloud\\rpc.go"),
    "case <-ctx.Done():",
    "// 文案里的秒数取自**这次实际用的**超时（不是写死 20 —— 写死的话，一个把超时",
    'writeError(w, http.StatusGatewayTimeout, fmt.Errorf("电脑端没有在 %s 内回应这次请求", rpcTimeoutText(timeout)))',
  ];
  const expected = {
    title: "CLI 提示",
    detail: "cloud/rpc.go 未找到补丁要匹配的原文。",
    rawOutput: lines.join("\n"),
    noticeOnly: true,
  };
  assert.deepEqual(cliOutputDiagnostic(lines), expected);
  assert.deepEqual(cliOutputDiagnostic([lines.join("\r\n")]), expected);

  const failure = "//server/share: access denied";
  const mixed = cliOutputDiagnostic([...lines, failure, "// 后续输出"]);
  assert.equal(mixed?.noticeOnly, false);
  assert.equal(mixed?.rawOutput, expected.rawOutput);
  assert.ok(mixed?.detail.includes(failure));
  assert.ok(mixed?.detail.includes("// 后续输出"));
});

test("Go patch context handles assignments and truncated calls while keeping diagnostics visible", () => {
  const header = mismatch("07:39:44", "D:/app/cloud/rpc.go");
  const lines = [
    header,
    "case <-time.After(5 * time.Second): // race-instrumented child processes delay exit",
    "if input.CancelOnDisconnect && s.rpcRequestHub().cancel(requestID) {",
    '_ = s.agentWrite(instanceID, session, map[string]string{"kind": "rpc.cancel", "requestId": requestID})',
    "}",
    '//go:generate go run ./generate',
    'writeError(w, http.StatusGatewayTimeout, fmt.Errorf("' + "超时".repeat(300) + "... [TRUNCATED]",
  ];
  const expected = {
    title: "CLI 提示",
    detail: "cloud/rpc.go 未找到补丁要匹配的原文。",
    rawOutput: lines.join("\n"),
    noticeOnly: true,
  };
  assert.deepEqual(cliOutputDiagnostic(lines), expected);
  assert.deepEqual(cliOutputDiagnostic([lines.join("\r\n")]), expected);

  for (const failure of [
    "error(connection refused)",
    "warning(exit status 1)",
    "error=transport(timeout)",
    "go: cannot find main module",
  ]) {
    const output = cliOutputDiagnostic([...lines, failure]);
    assert.equal(output?.noticeOnly, false, failure);
    assert.equal(output?.rawOutput, expected.rawOutput, failure);
    assert.ok(output?.detail.includes(failure), failure);
    assert.deepEqual(cliOutputDiagnostic([[...lines, failure].join("\n")]), output);
  }
});

test("mixed stderr preserves ordinary paragraphs and does not swallow errors after notices", () => {
  const header = mismatch("03:12:03");
  const warning = "WARNING: This thread is configured to ask a human for approval.";
  const failure = "build failure\n  line one\n\n    line two";
  const output = cliOutputDiagnostic([header, "await run();\n" + warning + "\n" + failure]);
  assert.equal(output?.noticeOnly, false);
  assert.ok(output?.detail.includes(failure));
  assert.equal(output?.rawOutput, [header, "await run();", warning].join("\n"));
  assert.equal(cliOutputDiagnostic([warning + "\nauthentication failed"])?.noticeOnly, false);
});

test("Codex reasoning effort deprecation is a notice and preserves real failures", () => {
  const warning = "Warning: -c/--config for model_reasoning_effort is deprecated. Use --effort <LEVEL>.";
  const notice = cliOutputDiagnostic([warning]);
  assert.equal(notice?.title, "CLI 提示");
  assert.equal(notice?.noticeOnly, true);
  assert.equal(notice?.rawOutput, warning);
  assert.match(notice!.detail, /推理强度.*--effort/);

  const failure = "authentication failed";
  const mixed = cliOutputDiagnostic([warning + "\n" + failure]);
  assert.equal(mixed?.noticeOnly, false);
  assert.match(mixed!.detail, /authentication failed/);
  assert.equal(mixed?.rawOutput, warning);
  assert.equal(cliOutputDiagnostic([warning.replace("-c/--config", "--other")])?.noticeOnly, false);

  const timeline = buildTimeline([], [
    event("warning", "stderr", { message: warning }),
    event("end", "run.failed", { error: "Codex 运行失败：exit status 1" }),
  ]);
  assert.ok(timeline.some((item) => item.kind === "system" && item.system.rawOutput === warning));
  assert.ok(timeline.some((item) => item.kind === "error" && item.detail.includes("exit status 1")));
});

test("identifies Codex command policy rejections without changing the run outcome", () => {
  const message = '2026-12-28T04:15:00.294909Z ERROR codex_core::tools::router: error=exec_command failed: CreateProcess { message: "Rejected(\\"powershell.exe -Command ...1275 chars truncated... rejected: blocked by policy\\")" }';
  const detail = "Codex 执行策略拒绝了这条命令，命令未启动。";
  assert.deepEqual(cliOutputDiagnostic([message]), {
    title: "CLI 输出",
    detail,
    rawOutput: message,
    noticeOnly: false,
  });

  const mixed = cliOutputDiagnostic([message + "\n" + "build failure"]);
  assert.equal(mixed?.rawOutput, message);
  assert.ok(mixed?.detail.includes(detail));
  assert.ok(mixed?.detail.includes("build failure"));
  const accessDenied = message.replace('Rejected(\\"powershell.exe -Command ...1275 chars truncated... rejected: blocked by policy\\")', "Access is denied");
  assert.ok(cliOutputDiagnostic([accessDenied])?.detail.includes("Access is denied"));
  const approval = message.replace("blocked by policy", "human approval is required");
  assert.ok(cliOutputDiagnostic([approval])?.detail.includes("human approval is required"));

  const finished = buildTimeline([], [
    event("stderr", "stderr", { message }),
    event("done", "run.completed", { status: "completed" }),
  ]);
  assert.deepEqual(finished.filter((item) => item.kind === "error").map((item) => item.detail), [detail]);

  const failed = buildTimeline([], [
    event("stderr", "stderr", { message }),
    event("done", "run.failed", { error: "Codex 运行失败：exit status 1" }),
  ]);
  assert.deepEqual(failed.filter((item) => item.kind === "error").map((item) => item.detail), [detail, "Codex 运行失败：exit status 1"]);
});

test("recognizes colored and truncated Codex command rejections", () => {
  const message = '2026-12-28T04:15:00.294909Z \x1b[31mERROR\x1b[0m \x1b[2mcodex_core::tools::router\x1b[0m: \x1b[3merror\x1b[0m=exec_command failed: CreateProcess { message: "Rejected(\\"powershell.exe -Command ';
  const full = message + "x".repeat(1600) + ' rejected: blocked by policy\\")" }';
  assert.deepEqual(cliOutputDiagnostic([full]), {
    title: "CLI 输出",
    detail: "Codex 执行策略拒绝了这条命令，命令未启动。",
    rawOutput: full,
    noticeOnly: false,
  });

  for (const partial of [full.slice(0, 1000), full.slice(0, 1000) + "... [TRUNCATED]"]) {
    assert.deepEqual(cliOutputDiagnostic([partial]), {
      title: "CLI 输出",
      detail: "Codex 拒绝了这条命令，命令未启动。日志不完整，无法确认拒绝原因。",
      rawOutput: partial,
      noticeOnly: false,
    });
  }
});

test("snapshot truncation preserves patch severity without guessing the missing file name", () => {
  const full = mismatch("03:12:03", "D:/" + "dir&/".repeat(550) + "file.ts");
  const partial = full.slice(0, 1000);
  for (const line of [partial, partial + "... [TRUNCATED]"]) {
    const result = cliOutputDiagnostic([line]);
    assert.equal(result?.noticeOnly, true);
    assert.equal(result?.rawOutput, line);
    assert.equal(result?.detail, "未找到补丁要匹配的原文，文件路径不完整。");
  }
  const mixed = cliOutputDiagnostic([partial, "await run();", "authentication failed"]);
  assert.equal(mixed?.noticeOnly, false);
  assert.match(mixed!.detail, /authentication failed/);
  assert.doesNotMatch(mixed!.detail, /dir&|await run/);
});

test("truncated Codex source stays folded only inside a patch excerpt", () => {
  const header = mismatch("03:12:03");
  const source = "await userEvent.click('" + "封面".repeat(680) + "... [TRUNCATED]";
  const failure = "ERROR failed to connect... [TRUNCATED]";
  const output = cliOutputDiagnostic([header, source, failure]);
  assert.equal(output?.rawOutput, [header, source].join("\n"));
  assert.ok(output?.detail.includes(failure));
  assert.doesNotMatch(output!.detail, /封面/);
  assert.equal(cliOutputDiagnostic([source])?.noticeOnly, false);
});

test("independent diagnostics immediately after a patch stay visible", () => {
  for (const line of [
    "[ERROR] Authentication failed", '{"error":"request failed"}', "(node:321) UnhandledPromiseRejectionWarning",
    "status=403", "error=quota exceeded", "main.go:42: panic: failed", "import failed: cannot find module",
    "return code 1", "<ERROR> request failed", "<ERROR>", "//server/share: access denied",
  ]) {
    const header = mismatch("03:12:03");
    const output = cliOutputDiagnostic([header, line]);
    assert.equal(output?.noticeOnly, false, line);
    assert.equal(output?.rawOutput, header);
    assert.ok(output?.detail.includes("工具输出异常"));
  }
});

test("a panic cannot hide a separate authentication failure or expose stack details", () => {
  const output = cliOutputDiagnostic([mismatch("03:12:03"), "authentication failed", "panic: private", "private.go:42"]);
  assert.equal(output?.noticeOnly, false);
  assert.match(output!.detail, /身份验证失败/);
  assert.doesNotMatch(output!.detail, /private|panic/);
  assert.doesNotMatch(output!.rawOutput ?? "", /private|panic/);
});

test("patch labels disambiguate equal suffixes and keep retry counts per file", () => {
  const first = "D:/first/app/page.tsx";
  const second = "D:/second/app/page.tsx";
  const output = cliOutputDiagnostic([mismatch("03:12:03", first), mismatch("03:12:04", second), mismatch("03:12:05", first)]);
  assert.deepEqual(output?.detail.split("\n"), [
    first + " 未找到补丁要匹配的原文（2 次）。",
    second + " 未找到补丁要匹配的原文。",
  ]);
});

test("unrelated multiline stderr retains indentation and blank lines", () => {
  const message = "build failure\n  first line\n\n    second line";
  assert.equal(cliOutputDiagnostic([message])?.detail, "工具输出异常：" + message);
});

test("patch notices stay separate by path and stop at unrelated stderr", () => {
  const headers = [mismatch("03:12:03"), mismatch("03:12:24", "/repo/other/page.spec.tsx")];
  const output = cliOutputDiagnostic([...headers, "const x = 1;", "authentication failed", "await next()"]);
  assert.equal(output?.noticeOnly, false);
  assert.match(output!.detail, /library\/page.*\nother\/page/);
  assert.match(output!.detail, /authentication failed\nawait next/);
  assert.doesNotMatch(output!.detail, /。：|const x/);
  assert.equal(cliOutputDiagnostic(["await next()"])?.noticeOnly, false);
  assert.equal(cliOutputDiagnostic([...headers, "panic: internal diagnostic"])?.noticeOnly, false);
});

function event(id: string, type: string, payload: unknown): Event {
  return { id, type, payload, runId: "run-1", createdAt: at };
}

test("localizes 'No completion record' background-task notices in Chinese", () => {
  const timeline = buildTimeline([], [
    event("sys", "system", { type: "system", subtype: "task_notification", summary: 'No completion record was found for background agent "审查News/订阅/日报页面" from the previous session. It may have been stopped, or it may have been running when the previous Claude Code process exited — either way its transcript is saved on disk, so its progress is not lost.' }),
  ]);
  // 从 TimelineItem 直接提取 system 成员，别手抄形状：手写谓词要么漏字段、要么把
  // variant 写成宽的 string，会因不可赋值给 TimelineItem 而整段收窄失效（TS2677）。
  const system = timeline.find((item): item is Extract<TimelineItem, { kind: "system" }> => item.kind === "system");
  assert.ok(system, "expected a system item");
  assert.equal(system.system.title, "后台代理未找到完成记录");
  assert.equal(system.system.detail, "「审查News/订阅/日报页面」可能仍在运行，或其进程已在会话退出后终止。");
});

test("keeps template detail even when taskStatus already decides the title", () => {
  // 当 payload.status 标记失败、且 summary 是英文 Background command 模板时，
  // 标题由状态决定，但 detail 必须仍保留退出码与命令名（不可丢失）。
  const timeline = buildTimeline([], [
    event("sys", "system", { type: "system", subtype: "task_notification", status: "failed", summary: 'Background command "npm run build" failed (exit code 1)' }),
  ]);
  const system = timeline.find((item) => item.kind === "system") as { kind: "system"; system: { title: string; detail?: string } } | undefined;
  assert.ok(system, "expected a system item");
  assert.equal(system.system.title, "后台任务失败");
  assert.equal(system.system.detail, "失败（退出码 1）npm run build");
});

test("recordMatch overrides a contradictory failed taskStatus (extreme combo)", () => {
  // 极端防御：CLI 同时发 status=failed 又发 No-completion-record 摘要时，
  // 后者是更具体的中性特征，应主导标题与状态，避免「失败标题 + 中性正文」的自相矛盾。
  const timeline = buildTimeline([], [
    event("sys", "system", { type: "system", subtype: "task_notification", status: "failed", summary: 'No completion record was found for background agent "X" from the previous session.' }),
  ]);
  const system = timeline.find((item) => item.kind === "system") as { kind: "system"; system: { title: string; detail?: string; metadata?: { state?: string } } } | undefined;
  assert.ok(system, "expected a system item");
  assert.equal(system.system.title, "后台代理未找到完成记录");
  assert.equal(system.system.detail, "「X」可能仍在运行，或其进程已在会话退出后终止。");
  assert.equal(system.system.metadata?.state, "info");
});

test("keeps unrecognized background-task summaries verbatim (graceful fallback)", () => {
  const timeline = buildTimeline([], [
    event("sys", "system", { type: "system", subtype: "task_notification", summary: "Some brand new CLI wording that changes constantly" }),
  ]);
  const system = timeline.find((item) => item.kind === "system") as { kind: "system"; system: { title: string; detail?: string } } | undefined;
  assert.ok(system, "expected a system item");
  assert.equal(system.system.title, "后台任务通知");
  assert.equal(system.system.detail, "Some brand new CLI wording that changes constantly");
});

test("appends original English errors after the Chinese fallback", () => {
  const timeline = buildTimeline([], [
    event("detail", "error", { message: "Authentication expired. Run codex login." }),
    event("terminal", "run.failed", { error: "Codex exited: exit status 1" }),
  ]);

  const errors = timeline.filter((item) => item.kind === "error");
  assert.deepEqual(errors.map((item) => [item.title, item.detail]), [["执行错误", "任务执行失败，请查看任务日志后重试。：Authentication expired. Run codex login."]]);
});

test("appends original English turn failure details after the Chinese fallback", () => {
  const detailed = buildTimeline([], [event("turn", "turn.failed", { error: { message: "Request rejected by the service" } })]);
  assert.deepEqual(detailed.filter((item) => item.kind === "error").map((item) => item.detail), ["任务执行失败，请查看任务日志后重试。：Request rejected by the service"]);

  const fallback = buildTimeline([], [event("terminal", "run.failed", { error: "Codex exited: exit status 1" })]);
  assert.deepEqual(fallback.filter((item) => item.kind === "error").map((item) => item.detail), ["任务执行失败，请查看任务日志后重试。：Codex exited: exit status 1"]);
});

test("keeps a Chinese-led runner failure verbatim instead of re-wrapping it", () => {
  // 服务端已经把这类错误本地化过了（中文包装 + Go 的英文退出描述）。判据是“含失败就直通”，
  // 与 app.go 的 localizedErrorText 逐条一致。少了这条，同一句错误在桌面端会多套一层
  // “任务执行失败，请查看任务日志后重试。”，与手机端给出的形态不一致。
  const timeline = buildTimeline([], [event("terminal", "run.failed", { error: "Codex 运行失败：exit status 1" })]);
  const details = timeline.filter((item) => item.kind === "error").map((item) => item.detail);
  assert.deepEqual(details, ["Codex 运行失败：exit status 1"]);
});

test("explains Windows paging-file errors saved by older Codex runs", () => {
  for (const error of [
    "任务执行失败，请查看任务日志后重试。：start Codex: The paging file is too small for this operation to complete.",
    "start Codex: 页面文件太小，无法完成操作。",
  ]) {
    const diagnostic = eventDiagnostic(event("terminal", "run.failed", { error }));
    assert.equal(diagnostic?.detail, "Windows 虚拟内存不足（错误 1455）。请关闭占用内存的程序，或增大系统分页文件后重试。");
    assert.equal(diagnostic?.deferFallback, false);
  }
  const otherError = eventDiagnostic(event("terminal", "run.failed", { error: "start Codex: access denied" }));
  assert.match(otherError?.detail || "", /start Codex: access denied$/);
});

test("defers a bare Codex exit status in both wordings", () => {
  // 这个判据原先没有任何用例守着。它必须同时认中文与英文两种措辞：英文那份是 events 表里
  // 的历史事件（回放时原文不变），中文那份是新服务端产出的形态。
  for (const wording of ["Codex exited: exit status 1", "Codex 运行失败：exit status 1"]) {
    const diagnostic = eventDiagnostic(event("terminal", "run.failed", { error: wording }));
    assert.ok(diagnostic, `没有解析出诊断：${wording}`);
    assert.equal(diagnostic.deferFallback, true, `没有被判定为可延后：${wording}`);
  }
  // 带上可读原因就不再是“只有退出码”，不该被压着。
  const detailed = eventDiagnostic(event("terminal", "run.failed", { error: "Codex 运行失败：exit status 1（CLI：rate limit）" }));
  assert.equal(detailed?.deferFallback, false);
});

test("coalesces multiple CLI stderr events from one run into one diagnostic", () => {
  const timeline = buildTimeline([], [
    event("stderr-1", "stderr", { message: "> @milevia/web@0.0.1 build" }),
    event("stderr-2", "stderr", { message: "src/features/tasks/TaskQueue.tsx(534,10): error TS2554" }),
    event("stderr-3", "stderr", { message: "src/features/tasks/TaskQueue.tsx(568,234): error TS2554" }),
  ]);

  const errors = timeline.filter((item) => item.kind === "error");
  assert.equal(errors.length, 1);
  assert.match(errors[0].detail, /@milevia\/web@0\.0\.1 build/);
  assert.match(errors[0].detail, /TS2554/);
  assert.match(errors[0].detail, /\n/);
});

test("keeps the terminal failure when the same run has unrelated stderr", () => {
  const timeline = buildTimeline([], [
    event("stderr", "stderr", { message: "WARNING: optional configuration was skipped" }),
    event("terminal", "run.failed", { error: "Codex 运行失败：exit status 1" }),
  ]);
  assert.deepEqual(timeline.filter((item) => item.kind === "error").map((item) => item.title), ["CLI 输出", "执行失败"]);
});

test("explains Codex tool notices and keeps an otherwise unexplained run failure", () => {
  const notion = String.raw`2026-11-19T11:49:01.877789Z ERROR rmcp::transport::worker: worker quit with fatal: Transport channel closed, when AuthRequired(AuthRequiredError { www_authenticate_header: "Bearer realm=\"OAuth\", resource_metadata=\"https://mcp.notion.com/.well-known/oauth-protected-resource/mcp\", scope=\"default\"" })`;
  const staleSession = "2026-11-19T11:49:12.455095Z ERROR codex_core::tools::router: error=write_stdin failed: Unknown process id 66765";
  const timeline = buildTimeline([], [
    event("notion", "stderr", { message: notion }),
    event("session", "stderr", { message: staleSession }),
    event("terminal", "run.failed", { error: "Codex 运行失败：exit status 1" }),
  ]);

  const errors = timeline.filter((item) => item.kind === "error");
  const notices = timeline.filter((item) => item.kind === "system");
  assert.deepEqual(notices.map((item) => item.system.detail), [
    "本轮无法使用 Notion MCP，请在对应运行环境中重新授权。\nCodex 命令会话 66765 已失效。需要该命令的结果时，请重新运行该命令。",
  ]);
  assert.equal(notices[0].system.rawOutput, [notion, staleSession].join("\n"));
  assert.deepEqual(errors.map((item) => item.detail), ["Codex 运行失败：exit status 1"]);
  const mixed = buildTimeline([], [
    event("notion", "stderr", { message: notion }),
    event("internal", "stderr", { message: "panic: internal diagnostic" }),
    event("terminal", "run.failed", { error: "Codex 运行失败：exit status 1" }),
  ]).filter((item) => item.kind === "error");
  assert.match(mixed[0]?.detail || "", /本轮无法使用 Notion MCP/);
  assert.doesNotMatch(mixed[0]?.detail || "", /panic: internal diagnostic/);
  assert.equal(mixed[1]?.detail, "Codex 运行失败：exit status 1");
});

test("recognizes timestamped write_stdin notices with extra spacing", () => {
  // 时间戳与级别之间可能出现多个空格；`(?:\S+ )?` 只吃掉一个。
  const line = "2026-12-08T06:00:21.944839Z  ERROR codex_core::tools::router: error=write_stdin failed: Unknown process id 66765";
  const timeline = buildTimeline([], [event("stale", "stderr", { message: line })]);
  const notices = timeline.filter((item) => item.kind === "system");
  assert.equal(notices.length, 1);
  assert.equal(notices[0]?.system.title, "CLI 提示");
  assert.match(notices[0]?.system.detail ?? "", /66765/);
  assert.equal(timeline.filter((item) => item.kind === "error").length, 0);
});

test("coalesces repeated Notion transport errors without mislabeling them as OAuth", () => {
  const message = (time: string) => `2026-11-19T${time}Z ERROR rmcp::transport::worker: worker quit with fatal: Transport channel closed, when Client(HttpRequest(HttpRequest("http/request failed: error sending request for url (https://mcp.notion.com/mcp)")))`;
  const events = ["11:51:24.351658", "11:51:24.891718", "11:51:26.124513"].map((time) => event(time, "stderr", { message: message(time) }));
  const timeline = buildTimeline([], [...events, event("completed", "run.completed", { status: "completed" })]);
  assert.deepEqual(timeline.filter((item) => item.kind === "system").map((item) => item.system.detail), [
    "Notion MCP 请求发送异常。请检查网络或代理，并在 MCP 管理中测试连接。",
  ]);
  assert.equal(timeline.filter((item) => item.kind === "error").length, 0);
});

test("shows the Codex approval and Notion startup/OAuth logs as notices on a completed turn", () => {
  const approval = "WARNING: This thread is configured to ask a human for approval. `codex exec` runs non-interactively and immediately rejects approval requests it receives.";
  const guidance = [
    "- To review requests yourself, run this turn from the TUI.",
    "- To change the thread's saved reviewer, pass --config 'approvals_reviewer=\"auto_review\"' to `codex exec resume`.",
    "- To disable approval prompts for this and future turns, pass --config 'approval_policy=\"never\"' to `codex exec resume`.",
  ];
  const startup = '2026-12-08T06:00:21.944839Z  WARN codex_mcp_startup: MCP server unavailable server_name="notion" reason="startup still pending; omitted from this turn"';
  const auth = '2026-12-08T06:00:22.210767Z ERROR rmcp::transport::worker: worker quit with fatal: Transport channel closed, when AuthRequired(AuthRequiredError { resource_metadata=https://mcp.notion.com/.well-known/oauth-protected-resource/mcp })';
  const lines = [approval, ...guidance, startup, auth];
  const timeline = buildTimeline([], [
    ...lines.map((message, index) => event(`stderr-${index}`, "stderr", { message })),
    event("completed", "run.completed", { status: "completed" }),
  ]);
  assert.equal(timeline.length, 1);
  const notice = timeline[0];
  assert.equal(notice.kind, "system");
  assert.equal(notice.system.title, "CLI 提示");
  assert.match(notice.system.detail ?? "", /人工审批/);
  assert.match(notice.system.detail ?? "", /本轮无法使用 Notion MCP/);
  assert.doesNotMatch(notice.system.detail ?? "", /工具输出异常|启动未完成/);
  assert.equal(notice.system.rawOutput, lines.join("\n"));
});

test("shows the Codex memory error on the terminal card while preserving other CLI output", () => {
  const message = "memory allocation of 32768 bytes failed";
  const exit = "Codex 运行失败：托管进程退出码 3221226505";
  const terminal = {
    ...event("terminal", "run.failed", { error: exit, taskId: "task-1" }),
    createdAt: "2026-07-30T11:34:00.000Z",
  };
  const warning = event("warning", "stderr", { message: "MCP authentication required" });
  const stderr = event("stderr", "stderr", { message });

  const errors = buildTimeline([], [warning, terminal, stderr]).filter((item) => item.kind === "error");
  assert.deepEqual(errors.map((item) => item.id), ["warning", "terminal"]);
  assert.match(errors[0].detail, /MCP authentication required/);
  assert.doesNotMatch(errors[0].detail, /memory allocation/);
  assert.equal(errors[1].title, "执行失败");
  assert.equal(errors[1].createdAt, terminal.createdAt);
  assert.equal(errors[1].taskId, "task-1");
  assert.equal(errors[1].detail, `Codex 内存分配失败（${message}）`);
});

test("keeps the managed process exit when the run has no confirmed Codex memory error", () => {
  const exit = "Codex 运行失败：托管进程退出码 3221226505";
  const terminal = event("terminal", "run.failed", { error: exit });
  const warning = event("warning", "stderr", { message: "MCP authentication required" });
  const retry = event("retry", "error", { message: "Reconnecting... 2/5" });
  const otherRun = { ...event("oom", "stderr", { message: "memory allocation of 32768 bytes failed" }), runId: "run-2" };

  for (const events of [[terminal], [warning, retry, otherRun, terminal]]) {
    const terminalError = buildTimeline([], events).find((item) => item.kind === "error" && item.id === terminal.id);
    assert.ok(terminalError?.kind === "error");
    assert.equal(terminalError.detail, exit);
  }
});

test("renders decoded WSL launcher warning as readable detail, no fallback prefix", () => {
  // wsl.exe 的 UTF-16LE 主机侧警告经服务端解码后是含技术术语（wsl/localhost/NAT）的
  // 纯中文；不应被当作"未翻译英文"而包上"工具输出异常：..." 前缀。
  //
  // 这三个词是前端**多出来**的（app.go 的白名单里没有它们），只挂在"本地化不经手"的
  // 原始输出链上（rawOutputTerms）。别把它们挪进默认表：那样 run.failed / error 的判定
  // 就与服务端不同表了 —— 见下面那条同表用例。
  const timeline = buildTimeline([], [
    event("stderr-wsl", "stderr", { message: "wsl: 检测到 localhost 代理配置，但未镜像到 WSL。NAT 模式下的 WSL 不支持 localhost 代理。" }),
  ]);
  const errors = timeline.filter((item) => item.kind === "error");
  assert.equal(errors.length, 1);
  assert.equal(errors[0].title, "CLI 输出");
  assert.equal(errors[0].detail, "wsl: 检测到 localhost 代理配置，但未镜像到 WSL。NAT 模式下的 WSL 不支持 localhost 代理。");
});

// 原始输出的宽表不许外溢到**服务端已经判过**的诊断上。
//
// 两边是两条不同的链：
//  - rawOutputTerms（宽表）：工具结果、Codex 输出、聚合 stderr。服务端在这些链上只做搬运
//    （tool_result / item.* 原样转发，stderr 逐行发事件），本地化根本没经手，
//    所以口径由前端自己定，取宽一点 —— 一条含 wsl/NAT 的可读中文不该被套前缀。
//  - allowedTechnicalTerms（窄表 = app.go 那份）：run.failed / error / turn.failed /
//    stream.error 的 detail 在服务端已经被 localizedErrorText 判过一道，前端再判时必须
//    同表，否则同一条错误在两端形态不同。
test("原始输出的宽表不外溢到服务端已判过的诊断上", () => {
  const wslNotice = "wsl: 检测到 localhost 代理配置，但未镜像到 WSL。";

  // 宽表这一侧：工具结果（原始输出）原样保留。
  const timeline = buildTimeline([], [
    event("a1", "assistant", { message: { content: [{ type: "tool_use", id: "tu1", name: "Bash", input: { command: "ls" } }] } }),
    event("u1", "user", { message: { content: [{ type: "tool_result", tool_use_id: "tu1", is_error: true, content: wslNotice }] } }),
  ]);
  const toolItem = timeline.find((item): item is Extract<TimelineItem, { kind: "tool" }> => item.kind === "tool");
  assert.ok(toolItem, "expected a tool item");
  assert.equal(
    toolItem.action.output?.content,
    wslNotice,
    "工具结果这条原始输出链被换成了窄表 —— 可读的中文又被套上了兜底前缀",
  );

  // 窄表那一侧：同一条文案若走**服务端已判过**的诊断链，前端必须用窄表 —— 也就是把 wsl
  // 也当成残留英文（服务端实测就是这么判的）。
  //
  // ⚠️ 这一句里不能出现"失败"二字：那个分支在查白名单**之前**就 return 了，写进去会把
  // 这张表的作用整个遮掉，断言再怎么写都恒真（这条用例的第一版就是这个毛病）。
  const diagnostic = eventDiagnostic(event("e1", "run.failed", {
    error: "说明：wsl 已完成，请稍后重试。",
  }));
  assert.equal(
    diagnostic?.detail,
    "任务执行失败，请查看任务日志后重试。：说明：wsl 已完成，请稍后重试。",
    "诊断链上 wsl 被放过了 —— 前端在这里用了宽表，而服务端用的是窄表",
  );
});

// 残留英文的判据必须与 app.go 的 containsUntranslatedEnglish **同表同算法**。
//
// 2026-10-08 之前这里用的是一份**不同的表**：多了 NAT/localhost/wsl（服务端表里没有，
// 实测服务端会把它们判成残留英文），少了 NUL。于是 `含 NUL 说明` 这类纯中文文案在服务端
// 原样直通、在前端却被套上"任务执行失败，请查看任务日志后重试。"，`wsl/NAT/localhost`
// 则反过来 —— 同一个错误在任务卡、通知与桌面/手机时间线上形态不一致。
//
// 注意判据的**长度门槛两端一致**：1~2 个字母的拉丁片段（no / ls / px）两边都放过，
// 不要试图"顺手收紧"成 {1,} —— 那会和服务端分叉，而且是更难查的一种分叉。
test("英文残留判据与服务端同表：NUL 放过，NAT/localhost/wsl 也算残留", () => {
  const passes = (text: string) => eventDiagnostic(event("e", "run.failed", { error: text }))?.detail;

  // NUL 在 app.go 的白名单里 → 两端都必须原样直通。
  assert.equal(
    passes("环境变量名称不能为空，且不能包含 = 或 NUL 字符"),
    "环境变量名称不能为空，且不能包含 = 或 NUL 字符",
    "NUL 没被放过 —— 词表比 app.go 少了一个词（原先就是少了它）",
  );

  // NAT / localhost / wsl 不在 app.go 的白名单里 → 两端都必须套兜底前缀。
  // 这三个词只允许出现在 rawOutputTerms（原始输出那几条链），不许回到本地化这条链上。
  for (const term of ["NAT", "localhost", "wsl"]) {
    assert.equal(
      passes(`说明：${term} 已完成`),
      `任务执行失败，请查看任务日志后重试。：说明：${term} 已完成`,
      `${term} 被当成技术术语放过了 —— 它只属于 rawOutputTerms，不属于本地化这条链`,
    );
  }

  // 门槛长度也别动：3 个字母的残留要判为残留，1~2 个的两端一样放过。
  assert.equal(passes("说明：var 已完成"), "任务执行失败，请查看任务日志后重试。：说明：var 已完成");
  assert.equal(passes("操作完成：见 no 目录"), "操作完成：见 no 目录");
});

// 断词规则也必须与服务端一致：Go 只按 ASCII 字母切词，数字与下划线不是词字符。
//
// 所以 `NUL2` 会被切成白名单里的 `NUL` + 残留的 `2`，**直通**。旧写法用的是 `\b`，而 JS
// 的 \b 把数字/下划线也算 \w —— `NUL2` 既 replace 不掉、又整体成一个 ≥3 字母段，被判成
// 残留英文。实测这四个形态在服务端全是直通，前端也必须一样。
test("断词规则与服务端一致：数字/下划线紧邻白名单词仍算直通", () => {
  const passes = (text: string) => eventDiagnostic(event("e", "run.failed", { error: text }))?.detail;
  for (const text of ["说明：NUL2 已完成", "说明：NUL_x 已完成", "说明：JSON2 已完成", "说明：2NUL 已完成"]) {
    assert.equal(
      passes(text),
      text,
      `${text} 被判成了残留英文 —— 断词又用回 \\b 了（前端的 \\b 把数字/下划线也算词字符，服务端不算）`,
    );
  }
  // 反面：紧邻数字只是**不断词**，不等于放过真正的英文残留。
  assert.equal(passes("说明：var2 已完成"), "任务执行失败，请查看任务日志后重试。：说明：var2 已完成");
});

// 白名单是一份**拷贝**：app.go 那边加/删一个词，这里必须同步，否则两端形态又分叉。
// 与其等它静默漂移，不如直接从 app.go 把词表读出来比。读不到文件（例如只拷了 web 目录
// 的环境）就跳过，别把一个文件系统依赖变成红灯。
//
// ⚠️ 必须双向比（`deepEqual` 集合相等），不能只做"服务端每个词前端都放过"：
// **多出来的词才是最初那起 bug 的成因**（NAT/localhost/wsl 就是这么跑偏的），
// 单向检查对它完全无感。这条用例的第一版就是单向的。
test("allowedTechnicalTerms 与 app.go 的词表集合相等（双向，多的词也算漂移）", async () => {
  const { readFile } = await import("node:fs/promises");
  const source = await readFile(
    new URL("../../../control-server/internal/app/app.go", import.meta.url),
    "utf8",
  ).catch(() => "");
  if (!source) return;

  const body = source.slice(source.indexOf("func containsUntranslatedEnglish"));
  assert.ok(body.length > 0, "app.go 里找不到 containsUntranslatedEnglish");
  const block = body.slice(0, body.indexOf("}"));
  const serverTerms = [...block.matchAll(/"([A-Za-z]+)":\s*true/g)].map((match) => match[1]);
  // 锚点自证：抠不到就说明解析退化了，别让它悄悄对一个空集通过（同 mobile-remote-agent.test.mjs 的写法）。
  assert.ok(serverTerms.length >= 10, `从 app.go 解析出的词表太短：${JSON.stringify(serverTerms)}`);

  // 前端那张表没有导出（它是实现细节），同样从源码里抠；两个 set 字面量各自一行。
  const frontend = await readFile(new URL("./timeline.ts", import.meta.url), "utf8");
  const narrow = frontend.match(/const allowedTechnicalTerms = new Set\(\[([^\]]*)\]\)/)?.[1] ?? "";
  assert.ok(narrow.includes("NUL"), "抠不到 allowedTechnicalTerms 的字面量（改成多行/换写法了？）");
  const webTerms = [...narrow.matchAll(/"([A-Za-z]+)"/g)].map((match) => match[1]);

  const sort = (terms: string[]) => [...terms].sort();
  assert.deepEqual(
    sort(webTerms),
    sort(serverTerms),
    "前端 allowedTechnicalTerms 与 app.go 的词表不是同一个集合（少一个词或多一个词都算漂移；"
      + "多出来的词正是 NAT/localhost/wsl 那起 bug 的成因）",
  );

  // 行为抽查：证明上面抠出来的字面量**真的**被判定逻辑用着，而不是一个已失效的常量。
  for (const term of serverTerms) {
    const diagnostic = eventDiagnostic(event("t", "run.failed", { error: `说明：${term} 已完成` }));
    assert.equal(
      diagnostic?.detail,
      `说明：${term} 已完成`,
      `${term} 在 app.go 的白名单里，前端却没放过它 —— 表抠对了但没接进判定`,
    );
  }
  assert.equal(
    eventDiagnostic(event("t2", "run.failed", { error: "说明：wsl 已完成" }))?.detail,
    "任务执行失败，请查看任务日志后重试。：说明：wsl 已完成",
    "本地化这条链上 wsl 被放过了 —— 宽表（rawOutputTerms）外溢了",
  );
});

// 宽表只能等于"窄表 + 那三个原始输出专用词"。写死比较，避免以后有人往宽表里再塞词
// 而没人发现（宽表一旦长出新词，本地化链与原始输出链的分界就没人守了）。
test("rawOutputTerms 只比窄表多 NAT / localhost / wsl 三个词", async () => {
  const { readFile } = await import("node:fs/promises");
  const frontend = await readFile(new URL("./timeline.ts", import.meta.url), "utf8").catch(() => "");
  if (!frontend) return;
  const raw = frontend.match(/const rawOutputTerms = new Set\(\[\.\.\.allowedTechnicalTerms,([^\]]*)\]\)/)?.[1] ?? "";
  assert.ok(raw.trim(), "抠不到 rawOutputTerms 的定义（改成别的写法了？锚点要跟着更新）");
  const extra = [...raw.matchAll(/"([A-Za-z]+)"/g)].map((match) => match[1]);
  assert.deepEqual([...extra].sort(), ["NAT", "localhost", "wsl"]);
});

test("unwraps Codex shell wrapper and labels command execution as terminal command", () => {
  const timeline = buildTimeline([], [
    event("cmd-start", "item.started", { item: { id: "item_1", type: "command_execution", command: "/usr/bin/zsh -lc 'cat hello.txt'", aggregated_output: "", exit_code: null, status: "in_progress" } }),
    event("cmd-done", "item.completed", { item: { id: "item_1", type: "command_execution", command: "/usr/bin/zsh -lc 'cat hello.txt'", aggregated_output: "hello\n", exit_code: 0, status: "completed" } }),
  ]);
  const tools = timeline.filter((item) => item.kind === "tool");
  assert.equal(tools.length, 1);
  const action = (tools[0] as any).action;
  assert.equal(action.name, "终端命令");
  assert.equal(action.input.command, "cat hello.txt");
  assert.equal(action.output?.content, "hello\n");
});

test("formats Codex file_change with readable Chinese labels", () => {
  const timeline = buildTimeline([], [
    event("file-done", "item.completed", { item: { id: "item_2", type: "file_change", changes: [{ path: "/tmp/proj/hello.txt", kind: "add" }, { path: "/tmp/proj/foo.py", kind: "modify" }], status: "completed" } }),
  ]);
  const tools = timeline.filter((item) => item.kind === "tool");
  assert.equal(tools.length, 1);
  const action = (tools[0] as any).action;
  assert.equal(action.name, "文件修改");
  assert.ok(action.input.description.includes("新增"), `description should contain 新增: ${action.input.description}`);
  assert.ok(action.input.description.includes("修改"), `description should contain 修改: ${action.input.description}`);
  assert.ok(action.output?.content.includes("新增"), `output should contain 新增: ${action.output?.content}`);
});

// 失败诊断的判据顺序必须与服务端一致：**先判内部错误，再判中文直通**。
//
// 两个判据都在 localizedErrorDetail 里，顺序决定一条"含中文 + 带 Go 栈帧痕迹"的错误
// 会不会原样上屏。服务端 localizedErrorText 明确先判 isInternalError
// （"Checked first so a wrapped '… 失败' message can never carry a stack trace to the UI"）；
// 前端原来把中文分支排在前面，于是同一条错误在桌面端会把 `.go:` / `panic:` 带给用户，
// 而服务端那边是兜底句 —— 两端形态不一致（2026-09-29 对齐）。
test("含中文的 Go 内部错误也要被换成兜底句（判据顺序与服务端一致）", () => {
  const diagnostic = eventDiagnostic(event("e1", "run.failed", {
    error: "任务执行失败：panic: runtime error (cli/runner.go:42)",
  }));
  assert.ok(diagnostic, "这条事件应当解析出诊断");
  assert.equal(
    diagnostic.detail,
    "任务执行失败，请查看任务日志后重试。",
    "含中文的栈帧被原样上屏了 —— isInternalError 又被排到中文分支后面",
  );
  // 反面：普通的中文失败原因**不许**被换成兜底句（那正是"失败"分支存在的理由）。
  const readable = eventDiagnostic(event("e2", "run.failed", { error: "Codex 运行失败：exit status 1" }));
  assert.equal(readable?.detail, "Codex 运行失败：exit status 1");
});

test("MCP approval attaches by tool use ID and remains actionable when the tool is outside the replay window", () => {
  const input = { query: "summary" };
  const tool = event("mcp-tool", "assistant", {
    message: { content: [{ type: "tool_use", id: "tool-mcp", name: "mcp__test__lookup", input }] },
  });
  const approval = { ...event("approval", "approval.pending", {
    approvalId: "approval", status: "pending", toolUseId: "tool-mcp", toolName: "mcp__test__lookup", toolInput: input,
  }), createdAt: "2026-07-30T11:28:59.999Z" };
  const tools = buildTimeline([], [tool, approval]).filter((item) => item.kind === "tool");
  assert.equal(tools.length, 1);
  assert.equal(tools[0].action.approval?.approvalId, "approval");
  const paged = buildTimeline([], [approval]).find((item) => item.kind === "tool");
  assert.equal(paged?.action.approval?.approvalId, "approval");
  assert.equal(buildTimeline([], [approval], new Set()).length, 0);
  assert.equal(buildTimeline([], [approval], new Set([approval.id])).length, 1);
  const resolved = event("allow", "approval.allow", { ...approval.payload as object, status: "allow" });
  assert.equal(buildTimeline([], [approval, resolved]).length, 0);
  assert.equal(buildTimeline([], [resolved, approval]).length, 0);
  const noInput = event("empty-input", "approval.pending", {
    approvalId: "empty-input", status: "pending", toolName: "mcp__test__status", toolInput: null,
  });
  const waiting = buildTimeline([], [noInput]).find((item) => item.kind === "tool");
  assert.equal(waiting?.action.approval?.approvalId, "empty-input");
  assert.equal(buildTimeline([], [approval, event("end", "run.failed", {})]).some((item) => item.kind === "tool"), false);
});

test("ask.pending 建卡，终态事件只改状态、不挪位置", () => {
  const questions = [{ id: "q1", header: "数据库", question: "选哪个？", options: [{ label: "PG" }, { label: "SQLite" }] }];
  const pendingAt = "2026-10-28T10:00:00.000Z";
  const timeline = buildTimeline([], [
    { id: "a1", type: "ask.pending", runId: "run-1", createdAt: pendingAt, payload: { askId: "ask-1", status: "pending", questions } } as Event,
    { id: "a2", type: "ask.answered", runId: "run-1", createdAt: "2026-10-28T10:00:30.000Z", payload: { askId: "ask-1", status: "answered", answers: { q1: "PG" } } } as Event,
  ]);
  const asks = timeline.filter((item): item is Extract<TimelineItem, { kind: "ask" }> => item.kind === "ask");
  assert.equal(asks.length, 1);
  assert.equal(asks[0].ask.status, "answered");
  assert.equal(asks[0].ask.answers?.q1, "PG");
  // 卡片的落点必须是提问那一刻：终态事件只是收口。
  assert.equal(asks[0].createdAt, pendingAt);
});

test("补回迟到的提问正文时，不恢复已经结束的作答入口", () => {
  const openedAt = "2026-10-28T10:00:00.000100Z";
  const endedAt = "2026-10-28T10:00:00.000200Z";
  const finished = { ...event("a-end", "ask.answered", { askId: "a", answers: { q: "是" } }), createdAt: endedAt };
  const pending = { ...event("z-start", "ask.pending", { askId: "a", questions: [{ id: "q", header: "确认", question: "继续？" }] }), createdAt: openedAt };
  assert.equal(buildTimeline([], [pending], new Set()).length, 0);
  assert.equal(buildTimeline([], [pending], new Set([pending.id])).length, 1);
  const ask = buildTimeline([], [finished, pending], new Set()).find((item) => item.kind === "ask");
  assert.equal(ask?.ask.status, "answered");
  assert.deepEqual(ask?.ask.answers, { q: "是" });
  assert.equal(ask?.createdAt, openedAt);
});

test("只有终态、没有题目的 ask 事件不建卡", () => {
  const timeline = buildTimeline([], [
    { id: "a1", type: "ask.cancelled", runId: "run-1", createdAt: at, payload: { askId: "ask-x", status: "cancelled" } } as Event,
  ]);
  assert.equal(timeline.filter((item) => item.kind === "ask").length, 0);
});

test("ask.expired 把卡片标成已超时并保留题目", () => {
  const questions = [{ id: "q1", header: "部署", question: "现在发布吗？", options: [{ label: "是" }, { label: "否" }] }];
  const timeline = buildTimeline([], [
    { id: "a1", type: "ask.pending", runId: "run-1", createdAt: at, payload: { askId: "ask-2", status: "pending", questions } } as Event,
    { id: "a2", type: "ask.expired", runId: "run-1", createdAt: at, payload: { askId: "ask-2", status: "expired" } } as Event,
  ]);
  const ask = timeline.find((item): item is Extract<TimelineItem, { kind: "ask" }> => item.kind === "ask");
  assert.ok(ask);
  assert.equal(ask?.ask.status, "expired");
  assert.equal(ask?.ask.questions.length, 1);
});
