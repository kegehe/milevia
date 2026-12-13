// 独立托管页的真实浏览器交互验证；API 使用可控夹具，执行器闭环另有 Go 集成测试。
import assert from "node:assert/strict";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer, transformWithEsbuild } from "vite";

const entry = `
import React from 'react'; import {createRoot} from 'react-dom/client';
import {BrowserRouter,Routes,Route,useNavigate} from 'react-router-dom';
// main.tsx 里是全局引入的；夹具绕过了它，这里补上才能按真实样式渲染代码块与正文排版。
import '/src/markdown.css';
import SupervisionPage from '/src/pages/SupervisionPage.tsx';
function Harness(){const navigate=useNavigate();window.switchSupervisionProject=()=>navigate('/projects/q/supervision');return <Routes><Route path='/projects/:projectId/supervision' element={<SupervisionPage/>}/></Routes>}
createRoot(document.getElementById('root')).render(<BrowserRouter><Harness/></BrowserRouter>);
`;
const server = await createServer({
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  plugins: [{
    name: "supervision-browser-verification",
    resolveId(id) { if (id === "/__supervision-test.tsx") return "\0supervision-test.tsx"; },
    async load(id) { if (id === "\0supervision-test.tsx") return (await transformWithEsbuild(entry, "supervision-test.tsx", { loader: "tsx", jsx: "automatic" })).code; },
    configureServer(vite) {
      vite.middlewares.use((req, res, next) => {
        if (!req.url.startsWith("/projects/")) return next();
        res.setHeader("Content-Type", "text/html; charset=utf-8");
        res.end('<html><head><meta name="viewport" content="width=device-width,initial-scale=1"><style>html,body,#root{height:100%;margin:0;font-family:system-ui}*{box-sizing:border-box}</style></head><body><div id="root"></div><script type="module" src="/__supervision-test.tsx"></script></body></html>');
      });
    },
  }],
  server: { host: "127.0.0.1", port: 0 },
});
await server.listen();
const base = `http://127.0.0.1:${server.httpServer.address().port}`;
const budget = { maxActiveMillis: 14400000, maxAgentTurns: 200, maxTurnMillis: 1800000, maxFixRounds: 3, maxTransientRetries: 2, finalReservePercent: 20 };
let browser;
async function verify(mobile) {
  const context = await browser.newContext({ viewport: mobile ? { width: 390, height: 844 } : { width: 1440, height: 1050 } });
  if (mobile) await context.addInitScript(() => Object.defineProperty(globalThis.crypto, "randomUUID", { value: undefined }));
  const page = await context.newPage(); const errors = []; page.on("pageerror", error => errors.push(error.message));
  let session = { id: "s1", projectId: "p", state: "draft", stateVersion: 1, budget, usedTurns: 0, reservedTurns: 0, activeMillis: 0, recoveryState: "ready", createdAt: "2026-11-03T01:00:00Z" };
  let created = false, answered = false, cleaned = false, protectionReleased = false; const writes = [];
  let workspaceOperations = [
    { id: "unknown-writer", path: "C:/project/unknown", state: "unconfirmed", updatedAt: "2026-11-05T01:00:00Z" },
    { id: "finished-writer", path: "C:/project/finished", state: "release_pending", updatedAt: "2026-11-05T01:00:00Z" },
  ];
  let loseInstructionResponse = true; let appliedInstructions = 0; const instructionReceipts = new Map();
  let delayDetail = false, releaseDetail, detailEntered;
  const schedulerError = "调度 CLI 未建立无工具、无 MCP、无插件的运行环境";
  const delayed = new Promise(resolve => { releaseDetail = resolve; });
  const entered = new Promise(resolve => { detailEntered = resolve; });
  const minutesAgo = value => new Date(Date.now() - value * 60000).toISOString();
  let staleProgress = false;
  const detail = () => ({ progress: session.state === "draft" ? { phase: "idle" } : { startedAt: minutesAgo(12), phase: session.state === "running" ? "implementation" : "idle", phaseStartedAt: minutesAgo(4), taskId: "t1", lastProgressAt: minutesAgo(staleProgress ? 9 : 3) }, serverTime: new Date().toISOString(), protection: { state: session.state === "draft" ? "not_acquired" : ["stopped", "completed", "completed_with_issues", "failed"].includes(session.state) ? protectionReleased ? "released" : "releasing" : "owned", target: false, finalization: "" }, wait: session.state === "running" ? { condition: "等待测试环境准备", nextCheckAt: "2026-11-03T02:00:00Z", rounds: 1 } : null, storage: { bytes: 3145728, limitBytes: 2147483648, diskFreeBytes: 10737418240, diskReserveBytes: 268435456, accounting: "logical_payload" }, session, tasks: [{ taskId: "t1", phase: session.state === "draft" ? "pending" : "implemented", requirementsRevision: 1, planRevision: 1, evidenceFreshness: "stale", fixRounds: 0, taskSnapshot: { title: "修复加法与边界条件", description: "完成选中的任务并独立验收" } }], plans: [{ taskId: "t1", revision: 1, status: "ready", plan: { goal: "加法行为符合需求", scope: ["src/math.cjs"], dependsOn: [], environment: ["Node"], limitations: [], acceptance: [{ id: "behavior", requirement: "正负数加法正确", kind: "command", verification: "真实断言", critical: true }] } }], jobs: [], evidence: session.state === "draft" ? [] : [{ id: "e1", taskId: "t1", executionId: "x1", kind: "browser", passed: true, revisionId: "current", requirementsRevision: 1, planRevision: 1, details: { exitCode: 0, stdout: "behavior checked" }, createdAt: "2026-11-03T01:03:00Z" }], questions: session.state !== "draft" && !answered ? [{ id: "q1", taskId: "t1", question: "失败边界是否包括负数？", answered: false }] : [], events: [{ seq: 1, type: session.state === "failed" ? "session.failed" : "work_item.dispatched", payload: { instruction: "修复选中的加法任务" }, createdAt: "2026-11-03T01:01:00Z" }], eventsTruncated: false, projectContext: { id: "pc1", revisionId: "current", rulesHash: "rules", rules: [], entries: 2 }, artifacts: [{ executionId: "x1", asset: "screenshot.png", state: cleaned ? "cleaned" : "present", sha256: "hash" }] });
  await page.route("**/api/**", async route => {
    const request = route.request(); const url = new URL(request.url()); const pathname = url.pathname;
    const respond = data => route.fulfill({ status: 200, json: data });
    if (pathname.includes("/workspace-operations")) {
      if (request.method() === "GET") return respond(pathname.startsWith("/api/projects/p/") ? workspaceOperations : []);
      if (pathname.includes("/unknown-writer/")) return route.fulfill({ status: 409, json: { error: "目标退出状态仍未确认" } });
      workspaceOperations = workspaceOperations.filter(operation => operation.id !== "finished-writer");
      return respond({ state: "released" });
    }
    if (pathname.includes("/supervision-profiles") || pathname.includes("/supervision-profile-revisions")) {
      throw new Error(`supervision profile endpoint called from the supervision page: ${pathname}`);
    }
    if (request.method() !== "GET") {
      const body = request.postDataJSON(); const key = request.headers()["idempotency-key"];
      if (request.method() === "POST" || request.method() === "PUT") assert(key, "supervision write must carry a stable request key");
      writes.push({ path: pathname, method: request.method(), body, key });
      if (pathname.endsWith("/instructions")) {
        if (instructionReceipts.has(key)) { assert.equal(instructionReceipts.get(key), request.postData()); return route.fulfill({ status: 202, json: { accepted: true } }); }
        instructionReceipts.set(key, request.postData()); appliedInstructions++; session = { ...session, stateVersion: session.stateVersion + 1 };
        if (loseInstructionResponse) { loseInstructionResponse = false; return route.abort("failed"); }
      }
      if (pathname === "/api/projects/p/supervision") { created = true; session = { ...session, schedulerAgentId: body.schedulerAgentId, roles: body.roles }; return route.fulfill({ status: 201, json: session }); }
      if (pathname.endsWith("/start")) session = { ...session, state: "running", stateVersion: session.stateVersion + 1 };
      if (pathname.endsWith("/control")) session = { ...session, state: { pause: "paused", resume: "running", stop: "stopped" }[body.action], stateVersion: session.stateVersion + 1 };
      if (pathname.endsWith("/answer")) answered = true;
      if (pathname.endsWith("/roles")) { session = { ...session, roles: body.roles, stateVersion: session.stateVersion + 1 }; return route.fulfill({ status: 204 }); }
      if (pathname.endsWith("/budget")) session = { ...session, budget: body.budget, stateVersion: session.stateVersion + 1 };
      if (pathname.endsWith("/artifacts")) cleaned = true;
      if (pathname.endsWith("/instructions") || pathname.endsWith("/answer") || pathname.endsWith("/manual-evidence")) return route.fulfill({ status: 202, json: { accepted: true } });
      return respond(session);
    }
    if (pathname.endsWith("/capabilities")) return respond({ profiles: [{ id: "review-profile", name: "独立审查认证", agentId: "claude-code", model: "sonnet" }], target: { targetId: "native:windows-local", runnerId: "windows-local", environment: "windows", local: true, state: "ready" }, agents: [
      { agentId: "claude-code", name: "Claude Code", available: true, state: "probe_required", supportsProfiles: true, reasoningEfforts: ["low", "medium", "high"] },
      { agentId: "codex", name: "Codex", available: false, state: "adapter_pending", reason: "无隔离适配", supportsProfiles: true, reasoningEfforts: ["low", "medium", "high", "xhigh"] },
      // 只用于验证页面遵守后端元数据；不代表该工具的生产执行已完成适配。
      { agentId: "codebuddy", name: "CodeBuddy", available: true, state: "probe_required", supportsProfiles: false, reasoningEfforts: [] },
      ...["qoder", "opencode", "cursor"].map(agentId => ({ agentId, available: false, state: "adapter_pending", reason: "受控适配待实现", supportsProfiles: false, reasoningEfforts: [] })),
    ], defaultAgentId: pathname.startsWith("/api/projects/q/") ? "codex" : "claude-code", defaultBudget: budget, maxTasks: 500 });
    if (pathname.endsWith("/tasks")) return respond([{ id: pathname.includes("/q/") ? "q-task" : "t1", title: pathname.includes("/q/") ? "另一个项目的任务" : "修复加法与边界条件", status: "todo" }, { id: "t2", title: "无关任务", status: "todo" }, { id: "t-review", title: "待验收任务不可托管", status: "awaiting_review" }]);
    if (pathname === "/api/projects/p/supervision") return respond(created ? [session] : []);
    if (pathname === "/api/projects/q/supervision") return respond([]);
    if (pathname === "/api/supervision/s1") {
      const value = detail();
      if (session.state === "needs_input") value.schedulerError = schedulerError;
      if (delayDetail) { detailEntered(); await delayed; }
      return respond(value);
    }
    if (pathname.endsWith("/process")) {
      const after = Number(url.searchParams.get("afterMessage"));
      if (session.state === "draft") return respond({ messages: [], events: [], afterMessage: 0, afterEvent: 0, hasMore: false });
      if (after === 0) return respond({ messages: [{ cursor: 1, id: "m1", role: "assistant", content: JSON.stringify({ reason: "先处理可独立推进的加法任务", action: { type: "dispatch_implementation", instruction: "修复加法并保留已有断言" } }), agentRole: "scheduler", createdAt: "2026-11-03T01:01:00Z" }], events: [], afterMessage: 1, afterEvent: 0, hasMore: true });
      if (after === 1) return respond({ messages: [
        { cursor: 2, id: "m2", role: "assistant", content: JSON.stringify({ summary: "已完成加法修复", edits: [{ path: "src/math.cjs" }] }), taskId: "t1", agentRole: "implementation", createdAt: "2026-11-03T01:02:00Z" },
        { cursor: 6, id: "m6", role: "user", content: JSON.stringify({ job: { spec: { instruction: "把加法实现补完整，并保留已有断言" } } }), taskId: "t1", agentRole: "implementation", createdAt: "2026-11-03T01:01:30Z" },
        ...[
          { summary: "错误类型的编辑保留待诊断", edits: "invalid-array" },
          { summary: "空编辑项保留待诊断", edits: [null] },
          { summary: { invalid: "object summary" }, action: { instruction: {} }, edits: [null] },
        ].map((content, index) => ({ cursor: index + 3, id: `invalid-${index}`, role: "assistant", content: JSON.stringify(content), taskId: "t1", agentRole: "implementation", createdAt: "2026-11-03T01:02:01Z" })),
      ], events: [{ cursor: 1, id: "v1", type: "verification.output", payload: { text: "behavior checked", stream: "stdout" }, taskId: "t1", agentRole: "test", createdAt: "2026-11-03T01:03:00Z" }, { cursor: 2, id: "runtime1", type: "supervision.runtime", payload: { protocolVersion: 1, targetId: "windows-local", cli: { agentId: "claude-code", path: "C:/tools/claude.exe", version: "test-cli-version", contract: "claude-controlled-input-v1" }, role: "scheduler", authentication: { source: "cli_managed" }, inputSha256: "synthetic-input-hash" }, taskId: "", agentRole: "scheduler", createdAt: "2026-11-03T01:00:30Z" }, { cursor: 3, id: "raw1", type: "system", payload: { subtype: "init", model: "test-model" }, taskId: "", agentRole: "scheduler", createdAt: "2026-11-03T01:00:31Z" }], afterMessage: 6, afterEvent: 3, hasMore: false });
      return respond({ messages: [], events: [], afterMessage: 6, afterEvent: 3, hasMore: false });
    }
    if (pathname.endsWith("/changes")) return respond({ baselineRevisionId: "before", currentRevisionId: "current", changes: [{ path: "src/math.cjs", beforeSha256: "old", afterSha256: "new", readable: true, beforeSize: 20, afterSize: 20 }] });
    if (pathname.endsWith("/source")) {
      // 20 行文件、第 2 与第 19 行各改一处：用来验证行号、上下文折叠和多处改动的渲染。
      const lines = Array.from({ length: 20 }, (_, index) => `// line ${index + 1}`);
      if (url.searchParams.get("revisionId") === "current") { lines[1] = "// line 2 changed"; lines[18] = "// line 19 changed"; }
      return route.fulfill({ body: lines.join("\n"), contentType: "text/plain" });
    }
    if (pathname.endsWith("/screenshot.png")) return route.fulfill({ body: Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aRz8AAAAASUVORK5CYII=", "base64"), contentType: "image/png" });
    return respond({});
  });
  await page.goto(`${base}/projects/p/supervision?task=t-review&task=missing`, { waitUntil: "domcontentloaded", timeout: 60000 });
  await page.getByRole("heading", { name: "选择任务" }).waitFor();
  assert.equal(await page.locator(".supervision-task-picker").getByText("待验收任务不可托管", { exact: true }).count(), 0, "picker offered a task state rejected by the backend");
  assert(await page.getByRole("button", { name: /^创建托管草稿（0 项 ·/ }).isDisabled(), "ineligible URL selections enabled creation");
  assert.equal(await page.locator(".supervision-workspace-dialog").count(), 0, "workspace occupancy dialog rendered without a start attempt");
  await page.goto(`${base}/projects/p/supervision?task=t1&task=t-review&task=missing&task=t1`, { waitUntil: "domcontentloaded", timeout: 60000 });
  await page.getByText("已排除 2 项当前不可托管或已不存在的预选任务。", { exact: true }).waitFor();
  assert.equal(await page.getByRole("button", { name: "托管认证档案", exact: true }).count(), 0, "supervision page still offered profile management");
  assert.equal(await page.getByRole("button", { name: "管理当前目标的托管认证档案", exact: true }).count(), 0, "session page still offered profile management");
  assert.match(await page.locator(".supervision-env-line").textContent(), /执行环境windows · windows-local/);
  await page.locator(".supervision-advanced > summary").click();
  assert.equal(await page.getByLabel(/认证档案/).count(), 0, "supervision roles still offered a profile selector");
  assert.equal(await page.getByLabel("实施 Agent CLI", { exact: true }).locator("option").count(), 7, "CLI catalog was shortened");
  assert.equal(await page.getByLabel("实施 Agent CLI", { exact: true }).locator('option[value="codex"]').getAttribute("disabled"), "", "unavailable CLI option must be disabled");
  await page.getByLabel("实施 Agent CLI", { exact: true }).selectOption("codebuddy");
  assert.equal(await page.getByLabel("实施 Agent思考强度", { exact: true }).count(), 0, "tool inherited another CLI's efforts");
  await page.getByLabel("实施 Agent CLI", { exact: true }).selectOption("");
  await page.getByLabel("实施 Agent模型", { exact: true }).fill("opus");
  await page.getByLabel("独立审查 Agent思考强度", { exact: true }).selectOption("medium");
  await page.getByRole("button", { name: /^创建托管草稿（1 项 ·/ }).click();
  assert.equal(writes[0].body.roles.implementation.model, "opus");
  assert.equal(writes[0].body.roles.review.profileId, undefined, "supervision role still sent a profile");
  assert.deepEqual(writes[0].body.taskIds, ["t1"]);
  await page.getByRole("button", { name: "启动托管" }).click();
  // 启动前发现项目目录被普通运行占用：弹窗说明，而不是在页面上常驻一块没人看得懂的
  // "目录保护"面板。记录仍要能核对/重试，然后允许继续启动（服务端会再判定一次）。
  const workspaceDialog = page.getByRole("dialog", { name: "项目目录被其他运行占用" });
  await workspaceDialog.waitFor();
  await workspaceDialog.getByText(/退出状态待核对 ·/).waitFor();
  await workspaceDialog.screenshot({ path: path.join(os.tmpdir(), `milevia-supervision-workspace-dialog-${mobile ? "mobile" : "desktop"}.png`) });
  await workspaceDialog.getByRole("button", { name: "核对目标交还状态", exact: true }).click();
  await workspaceDialog.getByRole("alert").waitFor();
  assert.equal(workspaceOperations.length, 2, "unknown execution was force released by the UI");
  await workspaceDialog.getByRole("button", { name: "重试交还", exact: true }).click();
  await workspaceDialog.getByText(/已结束，等待交还 ·/).waitFor({ state: "detached" });
  assert.equal(workspaceOperations.length, 1, "confirmed release did not recover");
  await workspaceDialog.getByRole("button", { name: "仍然启动", exact: true }).click();
  await page.locator(".supervision-wait").waitFor();
  // 实时进度：服务端快照 + 本地走表。没有这一行，界面上分不清“调度思考”和“卡死”。
  const live = page.locator(".supervision-live");
  await live.waitFor();
  assert.match(await live.textContent(), /\d{2}:\d{2} 启动/);
  assert.match(await live.textContent(), /实施 Agent 执行中（已 \d+ 分 \d+ 秒）/);
  assert.match(await live.textContent(), /上次进展 \d+ 分 \d+ 秒前/);
  // 执行中必须带出“在做哪一项”，否则多任务会话里只知道有人在工作。
  assert.match(await live.textContent(), /任务：修复加法与边界条件/);
  // 这一行在手机宽度下必须能换行而不是撑出横向滚动。
  assert(await live.evaluate(node => node.scrollWidth <= node.clientWidth), "live progress line overflowed");
  // 超过 5 分钟没有新消息时才提示“Agent 回合可能还在跑”，否则这句会变成背景噪音。
  staleProgress = true;
  await page.locator(".supervision-live-hint").waitFor({ timeout: 15000 });
  assert.match(await page.locator(".supervision-live-hint").textContent(), /单轮上限 30 分钟/);
  staleProgress = false;
  await page.locator(".supervision-transcript").evaluate(node => { node.scrollTop = 0; });
  // 往上翻查历史后必须给出回程入口，否则用户既不会被自动跟随、也不知道下面有新内容。
  await page.getByRole("button", { name: "↓ 回到最新" }).waitFor();
  await page.locator(".supervision-transcript").screenshot({ path: path.join(os.tmpdir(), `milevia-supervision-transcript-top-${mobile ? "mobile" : "desktop"}.png`) });
  await page.locator(".supervision-transcript").evaluate(node => { node.scrollTop = node.scrollHeight; });
  await page.locator(".supervision-transcript").screenshot({ path: path.join(os.tmpdir(), `milevia-supervision-transcript-${mobile ? "mobile" : "desktop"}.png`) });
  assert.match(await page.locator(".supervision-wait").textContent(), /正在等待：等待测试环境准备.*下次复查：/);
  await page.getByText("先处理可独立推进的加法任务", { exact: true }).waitFor();
  await page.getByText("执行配置：claude-code · test-cli-version · windows-local", { exact: true }).waitFor();
  await page.getByText("认证来源：CLI 现有配置", { exact: true }).waitFor();
  await page.getByText("已完成加法修复", { exact: true }).waitFor();
  await page.getByText("错误类型的编辑保留待诊断", { exact: true }).waitFor();
  await page.getByText("空编辑项保留待诊断", { exact: true }).waitFor();
  // 过程条目必须复用对话页的消息卡片结构，否则正文排版、代码块和复制按钮都会另起一套。
  assert(await page.locator(".supervision-transcript .supervision-message .markdown").count() > 0, "transcript messages are not rendered as conversation-style cards");
  assert(await page.locator(".supervision-transcript .supervision-message .message-avatar").count() > 0, "transcript messages lost their role avatar");
  assert.match(await page.locator(".supervision-transcript .supervision-message header b").first().textContent(), /实施 Agent|全局调度|测试执行器|独立审查 Agent/);
  // 下发内容（user 角色）必须带“下发”标记，且正文按消息卡片渲染。
  await page.getByText("把加法实现补完整，并保留已有断言", { exact: true }).waitFor();
  assert.equal(await page.locator(".supervision-message.input .supervision-input-tag").textContent(), "下发");
  // CLI 原始执行事件默认隐藏，避免把过程流淹成一片 JSON；开关必须能把它们放出来。
  const rawToggle = page.getByLabel(/显示原始执行事件（1）/);
  await rawToggle.waitFor();
  assert.equal(await rawToggle.isChecked(), false);
  assert.equal(await page.getByText("system", { exact: true }).count(), 0, "raw CLI event was not collapsed by default");
  await rawToggle.check();
  await page.getByText("system", { exact: true }).waitFor();
  await rawToggle.uncheck();
  await page.getByText("system", { exact: true }).waitFor({ state: "detached" });
  await page.getByRole("tab", { name: "测试", exact: true }).click();
  await page.locator(".supervision-transcript pre").getByText("behavior checked", { exact: true }).waitFor();
  await page.getByRole("tab", { name: "全部过程" }).click();
  await page.getByLabel("回答 Agent").fill("包括负数，按现有断言验收");
  await page.getByRole("button", { name: "提交回答" }).click();
  await page.getByRole("button", { name: "提交回答" }).waitFor({ state: "detached" });
  await page.getByPlaceholder("补充目标、限制或发现的问题…").fill("保留用户已有修改");
  await page.getByRole("button", { name: "发送要求" }).click();
  await page.getByRole("alert").waitFor();
  assert.equal(await page.getByPlaceholder("补充目标、限制或发现的问题…").inputValue(), "保留用户已有修改");
  await page.getByRole("button", { name: "发送要求" }).click();
  await page.waitForFunction(() => document.querySelector(".supervision-instruction textarea")?.value === "");
  const instructionWrites = writes.filter(write => write.path.endsWith("/instructions"));
  assert.equal(instructionWrites.length, 2); assert.equal(instructionWrites[0].key, instructionWrites[1].key);
  assert.deepEqual(instructionWrites[0].body, instructionWrites[1].body); assert.equal(appliedInstructions, 1);
  assert(writes.some(write => write.path.endsWith("/instructions") && write.body.content === "保留用户已有修改" && write.body.immediate === false));
  session = { ...session, state: "needs_input", reason: "scheduler_execution_failed", stateVersion: session.stateVersion + 1 };
  const diagnostic = page.getByRole("alert").filter({ hasText: schedulerError });
  await diagnostic.waitFor();
  await page.getByRole("button", { name: "核对并继续" }).click();
  await diagnostic.waitFor({ state: "detached" });
  await page.getByRole("button", { name: "暂停", exact: true }).click();
  await page.locator(".supervision-wait").waitFor({ state: "detached" });
  await page.getByRole("button", { name: "角色配置", exact: true }).click();
  await page.getByLabel("独立审查 Agent模型", { exact: true }).fill("sonnet");
  await page.locator(".supervision-role-fields").scrollIntoViewIfNeeded();
  assert(await page.locator(".supervision-role-fields fieldset").evaluateAll(fields => fields.every(field => field.scrollWidth <= field.clientWidth)), "role form has horizontal overflow");
  await page.screenshot({ path: path.join(os.tmpdir(), `milevia-supervision-roles-${mobile ? "mobile" : "desktop"}.png`) });
  await page.getByRole("button", { name: "保存角色配置" }).click();
  await page.getByRole("button", { name: "保存角色配置" }).waitFor({ state: "detached" });
  assert(writes.some(write => write.path.endsWith("/roles") && write.body.roles.review.model === "sonnet" && write.body.roles.implementation.model === "opus"));
  await page.getByRole("button", { name: "核对并继续" }).click();
  await page.getByRole("button", { name: "调整预算" }).click();
  await page.getByLabel("Agent 调用次数").fill("220");
  await page.getByRole("button", { name: "保存预算" }).click();
  await page.getByRole("button", { name: "保存预算" }).waitFor({ state: "detached" });
  await page.getByRole("button", { name: "比较启动基线与当前快照" }).click();
  await page.getByRole("button", { name: "src/math.cjs", exact: true }).click();
  await page.getByText("// line 2 changed", { exact: true }).waitFor();
  // 变更必须是行级差异：两处改动 = 两行删除 + 两行新增，中间 10 行未变化折叠起来。
  assert.equal(await page.locator(".supervision-diff .diff-row.add code").count(), 2);
  assert.equal(await page.locator(".supervision-diff .diff-row.del code").count(), 2);
  assert.equal(await page.locator(".supervision-diff .diff-skip").textContent(), "… 10 行未变化");
  // 行号：删除行只占旧行号、新增行只占新行号，且指向原文件位置（第 2、19 行）。
  assert.equal(await page.locator(".supervision-diff .diff-row.del .diff-no").nth(0).textContent(), "2");
  assert.equal(await page.locator(".supervision-diff .diff-row.add .diff-no").nth(1).textContent(), "2");
  assert.equal(await page.locator(".supervision-diff .diff-row.del .diff-no").nth(2).textContent(), "19");
  assert.equal(await page.locator(".supervision-diff .diff-row.add .diff-no").nth(3).textContent(), "19");
  await page.getByRole("button", { name: "截图", exact: true }).click();
  await page.getByRole("img", { name: "浏览器验收截图" }).waitFor();
  await page.getByRole("dialog").getByRole("button", { name: "关闭" }).click();
  await page.screenshot({ path: path.join(os.tmpdir(), `milevia-supervision-ui-${mobile ? "mobile" : "desktop"}.png`), fullPage: true });
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth + 1), false, "page overflows horizontally");
  assert.equal(await page.locator(".supervision-message").count(), 8, "process pagination lost or duplicated runtime, valid or invalid output entries");
  await page.getByRole("button", { name: "停止并交还任务" }).click();
  await page.getByRole("heading", { name: "托管结果：已停止" }).waitFor();
  await page.getByText("正在核对执行资源并交还工作区；交还完成前，目录仍受托管保护，暂不能清理产物。", { exact: true }).waitFor();
  assert(await page.getByRole("button", { name: "清理原始截图与报告文件（保留结构化结果）" }).isDisabled(), "cleanup was enabled before release proof");
  protectionReleased = true;
  await page.getByText("工作区已交还，可以继续其他操作。", { exact: true }).waitFor();
  await page.getByRole("button", { name: "清理原始截图与报告文件（保留结构化结果）" }).click();
  await page.getByText("原始产物已清理，结构化报告与哈希保留。", { exact: true }).waitFor();
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth + 1), false, "terminal actions overflow horizontally");
  session = { ...session, state: "failed", stateVersion: session.stateVersion + 1 };
  await page.getByRole("heading", { name: "托管结果：失败" }).waitFor();
  assert((await page.locator(".supervision-report details pre").textContent()).includes("session.failed"), "failure report lost its terminal event");
  delayDetail = true; await entered;
  await page.evaluate(() => window.switchSupervisionProject()); releaseDetail();
  await page.getByText("另一个项目的任务", { exact: true }).waitFor();
  const configuredAgent = page.getByRole("radiogroup", { name: "项目环境 Agent" }).getByRole("radio", { name: /^Codex/ });
  assert.equal(await configuredAgent.getAttribute("aria-checked"), "true", "unavailable configured CLI silently fell back to another tool");
  assert(await configuredAgent.isDisabled(), "unavailable configured CLI became selectable");
  // 卡片必须带官方工具图标，而不是退回字母牌（Codex 在白名单里）。
  assert.equal(await configuredAgent.locator(".supervision-agent-mark img").count(), 1, "agent card lost its product icon");
  await page.locator(".supervision-agent-grid").evaluate(element => element.scrollIntoView({ block: "center" }));
  await page.locator(".supervision-page").screenshot({ path: path.join(os.tmpdir(), `milevia-supervision-agents-${mobile ? "mobile" : "desktop"}.png`) });
  assert.equal(await page.locator(".supervision-status").count(), 0, "old session response overwrote new project");
  assert.deepEqual(errors, []); await context.close();
}
try {
  browser = await chromium.launch({ headless: true });
  await verify(false); console.log("PASS: desktop create/start/process/pagination/control/instructions/budget/evidence/artifacts/diff/project-switch");
  await verify(true); console.log("PASS: mobile interactions and no horizontal overflow");
} finally { await browser?.close(); await server.close(); }
