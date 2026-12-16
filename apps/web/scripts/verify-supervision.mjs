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
import '/src/style.css';
import '/src/markdown.css';
import SupervisionPage from '/src/pages/SupervisionPage.tsx';
import DashboardPage from '/src/pages/DashboardPage.tsx';
import {LiveEventsProvider} from '/src/components/LiveEventsProvider.tsx';
import {ProjectProvider} from '/src/stores/useProjectStore.tsx';
import {UIPreferencesProvider} from '/src/stores/useUIPreferences.tsx';
function Harness(){const navigate=useNavigate();window.switchSupervisionProject=()=>navigate('/projects/q/supervision');return <Routes><Route path='/projects/:projectId/supervision' element={<SupervisionPage/>}/><Route path='/projects/p/dashboard' element={<UIPreferencesProvider><LiveEventsProvider><ProjectProvider><DashboardPage/></ProjectProvider></LiveEventsProvider></UIPreferencesProvider>}/></Routes>}
createRoot(document.getElementById('root')).render(<BrowserRouter><Harness/></BrowserRouter>);
`;
const server = await createServer({
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  optimizeDeps: { include: ["react/jsx-runtime"] },
  resolve: { alias: [{ find: /^.*\/cloud-url(?:\.ts)?$/, replacement: "\0supervision-test-cloud" }] },
  plugins: [{
    name: "supervision-browser-verification",
    resolveId(id) { if (id === "/__supervision-test.tsx") return "\0supervision-test.tsx"; if (id === "\0supervision-test-cloud") return id; },
    async load(id) { if (id === "\0supervision-test-cloud") return 'export const cloudURL = "";'; if (id === "\0supervision-test.tsx") return (await transformWithEsbuild(entry, "supervision-test.tsx", { loader: "tsx", jsx: "automatic" })).code; },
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
  let longTaskTitle = false;
  let workspaceOperations = [
    { id: "unknown-writer", path: "C:/project/unknown", state: "unconfirmed", updatedAt: "2026-11-05T01:00:00Z" },
    { id: "finished-writer", path: "C:/project/finished", state: "release_pending", updatedAt: "2026-11-05T01:00:00Z" },
  ];
  let loseInstructionResponse = true; let appliedInstructions = 0; const instructionReceipts = new Map();
  let failInstructionReadback = false;
  let failProcessTail = false;
  let emptyProcessTail = false;
  let holdProcessTail, releaseProcessTail;
  let delayDetail = false, releaseDetail, detailEntered;
  let holdDefaultDetail = false, releaseDefaultDetail, defaultDetailEntered;
  const defaultDetailHeld = new Promise(resolve => { releaseDefaultDetail = resolve; });
  const defaultDetailRequested = new Promise(resolve => { defaultDetailEntered = resolve; });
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
      if (request.method() === "DELETE" && pathname === "/api/supervision/s1") {
        assert.equal(url.searchParams.get("stateVersion"), String(session.stateVersion));
        assert(protectionReleased);
        created = false;
        return route.fulfill({ status: 204 });
      }
      const body = request.postDataJSON(); const key = request.headers()["idempotency-key"];
      if (request.method() === "POST" || request.method() === "PUT") assert(key, "supervision write must carry a stable request key");
      writes.push({ path: pathname, method: request.method(), body, key });
      if (pathname.endsWith("/instructions")) {
        if (instructionReceipts.has(key)) {
          assert.equal(instructionReceipts.get(key), request.postData());
          failInstructionReadback = true;
          return route.fulfill({ status: 202, json: { accepted: true } });
        }
        instructionReceipts.set(key, request.postData()); appliedInstructions++; session = { ...session, stateVersion: session.stateVersion + 1 };
        if (loseInstructionResponse) { loseInstructionResponse = false; return route.abort("failed"); }
      }
      if (pathname === "/api/projects/p/supervision") { created = true; session = { ...session, schedulerAgentId: body.schedulerAgentId, roles: body.roles }; return route.fulfill({ status: 201, json: session }); }
      if (pathname.endsWith("/start")) session = { ...session, state: "running", stateVersion: session.stateVersion + 1 };
      if (pathname.endsWith("/control")) session = { ...session, state: { pause: "paused", resume: "running", stop: "stopped" }[body.action], stateVersion: session.stateVersion + 1 };
      if (pathname.endsWith("/answer")) {
        answered = true;
        return route.fulfill({ status: 202, json: { accepted: true, late: true } });
      }
      if (pathname.endsWith("/roles")) { session = { ...session, roles: body.roles, stateVersion: session.stateVersion + 1 }; return route.fulfill({ status: 204 }); }
      if (pathname.endsWith("/budget")) session = { ...session, budget: body.budget, stateVersion: session.stateVersion + 1 };
      if (pathname.endsWith("/artifacts")) cleaned = true;
      if (pathname.endsWith("/instructions") || pathname.endsWith("/manual-evidence")) return route.fulfill({ status: 202, json: { accepted: true } });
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
      if (failInstructionReadback) {
        return route.fulfill({ status: 503, json: { error: "测试用状态读取失败" } });
      }
      const value = detail();
      if (session.state === "needs_input") value.schedulerError = schedulerError;
      if (value.evidence[0]) {
        value.evidence[0].invalidated = true;
        const attempt = { ...value.evidence[0], kind: "command", passed: false, invalidated: false };
        value.evidence.push(
          { ...attempt, id: "interrupted", details: { interrupted: true, exitCode: 1 } },
          { ...attempt, id: "not-executed", details: { notExecuted: true, exitCode: -1 } },
          { ...attempt, id: "assertion-failed", details: { exitCode: 1 } },
        );
      }
      if (longTaskTitle) value.tasks[0].taskSnapshot.title = "连续运行的长任务名称".repeat(12);
      if (session.state === "completed_with_issues") value.result = {
        completed: 1, total: 2,
        issues: [{ taskId: "t2", title: "核验外部签名数据", phase: "unresolved", reason: "外部签名数据未交付" }],
      };
      if (session.state === "completed_with_issues") {
        value.tasks.push({ ...value.tasks[0], taskId: "t2", taskSnapshot: { title: "核验签名数据" } });
        if (url.searchParams.get("taskId") === "t2") {
          value.evidence = [{ ...value.evidence[0], taskId: "t2", kind: "review", details: { summary: "第二项任务的验收记录" } }];
        }
      }
      if (holdDefaultDetail && !url.searchParams.get("taskId")) { defaultDetailEntered(); await defaultDetailHeld; }
      if (delayDetail) { detailEntered(); await delayed; }
      return respond(value);
    }
    if (pathname.endsWith("/process")) {
      assert.equal(url.searchParams.get("outputOnly"), "1");
      const after = Number(url.searchParams.get("afterMessage"));
      if (session.state === "draft") return respond({ messages: [], events: [], afterMessage: 0, afterEvent: 0, hasMore: false });
      if (url.searchParams.has("beforeMessage")) return respond({ messages: [{ cursor: 1, id: "history", role: "assistant", content: "更早的过程记录", agentRole: "scheduler", createdAt: "2026-11-03T01:00:00Z" }], events: [], hasOlder: false });
      if (after === 0) {
        if (failProcessTail) return route.fulfill({ status: 409, json: { error: "测试用过程记录读取失败" } });
        if (emptyProcessTail) return respond({ messages: [], events: [], afterMessage: 0, afterEvent: 0, hasMore: false, hasOlder: false });
        if (holdProcessTail) {
          await holdProcessTail;
          return respond({ messages: [{ cursor: 9, id: "latest", role: "assistant", content: "最新的过程记录", agentRole: "scheduler", createdAt: "2026-11-03T01:04:00Z" }], events: [], afterMessage: 9, afterEvent: 6, hasMore: false, beforeMessage: 9, hasOlder: true });
        }
        return respond({ messages: [{ cursor: 2, id: "m1", role: "assistant", content: JSON.stringify({ reason: "先处理可独立推进的加法任务", action: { type: "dispatch_implementation", instruction: "修复加法并保留已有断言" } }), agentRole: "scheduler", createdAt: "2026-11-03T01:01:00Z" }], events: [], afterMessage: 2, afterEvent: 0, hasMore: true, beforeMessage: 2, hasOlder: true });
      }
      if (after === 2) return respond({ messages: [
        { cursor: 3, id: "m2", role: "assistant", content: JSON.stringify({ summary: "已完成加法修复", edits: [{ path: "src/math.cjs" }] }), taskId: "t1", agentRole: "implementation", createdAt: "2026-11-03T01:02:00Z" },
        { cursor: 7, id: "m6", role: "user", content: JSON.stringify({ job: { spec: { instruction: "把加法实现补完整，并保留 item.qty*item.price 与 qty*price 的已有断言" } } }), taskId: "t1", agentRole: "implementation", createdAt: "2026-11-03T01:01:30Z" },
        { cursor: 8, id: "review", role: "assistant", content: "```json\n" + JSON.stringify({ verdict: "fail", summary: "仍需验证边界条件", blockers: ["负数路径缺少验证"], cliVersion: "hidden-review-version" }) + "\n```", taskId: "t1", agentRole: "review", createdAt: "2026-11-03T01:02:30Z" },
        ...[
          { summary: "错误类型的编辑保留待诊断", edits: "invalid-array" },
          { summary: "空编辑项保留待诊断", edits: [null] },
          { summary: { invalid: "object summary" }, action: { instruction: {} }, edits: [null] },
        ].map((content, index) => ({ cursor: index + 4, id: `invalid-${index}`, role: "assistant", content: JSON.stringify(content), taskId: "t1", agentRole: "implementation", createdAt: "2026-11-03T01:02:01Z" })),
      ], events: [...["behavior checked", "\n  ", "next line"].map((text, i) => ({ cursor: i + 4, id: "output" + i, runId: "check", type: "verification.output", payload: { text, stream: "stdout" }, taskId: "t1", agentRole: "test", createdAt: "2026-11-03T01:03:00Z" })), { cursor: 2, id: "runtime1", type: "supervision.runtime", payload: { protocolVersion: 1, targetId: "windows-local", cli: { agentId: "claude-code", path: "C:/tools/claude.exe", version: "test-cli-version", contract: "claude-controlled-input-v1" }, role: "scheduler", authentication: { source: "cli_managed" }, inputSha256: "synthetic-input-hash" }, taskId: "", agentRole: "scheduler", createdAt: "2026-11-03T01:00:30Z" }, { cursor: 3, id: "raw1", type: "system", payload: { subtype: "init", model: "test-model" }, taskId: "", agentRole: "scheduler", createdAt: "2026-11-03T01:00:31Z" }], afterMessage: 8, afterEvent: 6, hasMore: false });
      return respond({ messages: [], events: [], afterMessage: after, afterEvent: 6, hasMore: false });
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
  assert.match(await live.textContent(), /正在实施任务（已 \d+ 分 \d+ 秒）/);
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
  await page.getByText("已完成加法修复", { exact: true }).waitFor();
  await page.getByText("错误类型的编辑保留待诊断", { exact: true }).waitFor();
  await page.getByText("空编辑项保留待诊断", { exact: true }).waitFor();
  const transcript = page.locator(".supervision-transcript");
  await transcript.getByText("src/math.cjs", { exact: true }).waitFor();
  await transcript.getByText("负数路径缺少验证", { exact: true }).waitFor();
  await transcript.locator(".timeline-entry .message.user .markdown").getByText("把加法实现补完整，并保留 item.qty*item.price 与 qty*price 的已有断言", { exact: true }).waitFor();
  await transcript.locator(".timeline-entry .message.assistant .message-avatar").first().waitFor();
  await transcript.getByRole("button", { name: "复制消息" }).first().waitFor();
  assert.doesNotMatch(await transcript.textContent(), /test-cli-version|hidden-review-version|claude-code|认证来源|完整上下文|完整结构化输出/);
  assert.equal(await page.getByLabel(/显示原始执行事件/).count(), 0);
  await page.getByRole("tab", { name: "测试", exact: true }).click();
  const output = page.locator(".supervision-transcript pre").filter({ hasText: "behavior checked" });
  await output.waitFor();
  assert.match(await output.textContent(), /behavior checked\n  next line/, "split whitespace must survive log rendering");
  await page.getByRole("tab", { name: "全部过程" }).click();
  await page.getByLabel("回答 Agent").fill("包括负数，按现有断言验收");
  await page.getByRole("button", { name: "提交回答" }).click();
  await page.getByRole("status").filter({ hasText: "问题已失效，回答仅存入历史记录。" }).waitFor();
  await page.getByRole("button", { name: "提交回答" }).waitFor({ state: "detached" });
  await page.getByPlaceholder("补充目标、限制或发现的问题…").fill("保留用户已有修改");
  await page.getByRole("button", { name: "发送要求" }).click();
  await page.getByRole("alert").waitFor();
  assert.equal(await page.getByPlaceholder("补充目标、限制或发现的问题…").inputValue(), "保留用户已有修改");
  await page.getByRole("button", { name: "发送要求" }).click();
  await page.waitForFunction(() => document.querySelector(".supervision-instruction textarea")?.value === "");
  const readbackError = page.getByRole("alert").filter({ hasText: "读取托管状态失败。测试用状态读取失败" });
  await readbackError.waitFor();
  failInstructionReadback = false;
  const instructionWrites = writes.filter(write => write.path.endsWith("/instructions"));
  assert.equal(instructionWrites.length, 2); assert.equal(instructionWrites[0].key, instructionWrites[1].key);
  assert.deepEqual(instructionWrites[0].body, instructionWrites[1].body); assert.equal(appliedInstructions, 1);
  assert(writes.some(write => write.path.endsWith("/instructions") && write.body.content === "保留用户已有修改" && write.body.immediate === false));
  session = { ...session, state: "needs_input", reason: "scheduler_execution_failed", stateVersion: session.stateVersion + 1 };
  const diagnostic = page.getByRole("alert").filter({ hasText: schedulerError });
  await diagnostic.waitFor();
  assert.equal(await readbackError.count(), 0);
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
  await page.getByText(/^历史 \/ 已过期/).waitFor();
  const evidenceCards = page.locator(".supervision-evidence");
  const interruptedEvidence = evidenceCards.filter({ hasText: "命令验证 · 已中断" });
  await interruptedEvidence.getByText(/^历史记录/).waitFor({ timeout: 2500 });
  const unstartedEvidence = evidenceCards.filter({ hasText: "命令验证 · 未执行" });
  await unstartedEvidence.getByText(/^当前版本/).waitFor({ timeout: 2500 });
  assert.equal(await evidenceCards.filter({ hasText: "命令验证 · 未通过" }).count(), 1, "only an executed failure should be shown as failed");
  assert.equal(await page.getByRole("button", { name: "报告", exact: true }).count(), 0, "missing report must not be offered");
  await page.screenshot({ path: path.join(os.tmpdir(), `milevia-supervision-ui-${mobile ? "mobile" : "desktop"}.png`), fullPage: true });
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth + 1), false, "page overflows horizontally");
  if (mobile) {
    longTaskTitle = true;
    await page.locator(".supervision-live-task").getByText(/连续运行的长任务名称/).waitFor();
    const overflow = await page.locator(".supervision-page").evaluate(panel => panel.scrollWidth > panel.clientWidth + 1);
    assert.equal(overflow, false, "long active task title causes horizontal overflow");
    longTaskTitle = false;
  }
  assert.equal(await page.locator(".supervision-transcript .message").count(), 7, "process pagination lost or duplicated conversation messages");
  await page.getByRole("button", { name: "停止并交还任务" }).click();
  await page.getByRole("heading", { name: "托管结果：已停止" }).waitFor();
  await page.getByText("正在核对执行资源并交还工作区，交还完成前目录仍受托管保护。", { exact: true }).waitFor();
  await page.getByText("已验收 0 / 1 项", { exact: true }).waitFor();
  await page.getByText("预算已用", { exact: true }).waitFor();
  assert(await page.getByRole("button", { name: "清理原始截图与报告文件（保留结构化结果）" }).isDisabled(), "cleanup was enabled before release proof");
  assert(await page.getByRole("button", { name: "删除托管记录" }).isDisabled(), "deletion was enabled before release proof");
  protectionReleased = true;
  await page.getByText("工作区已交还，可以继续其他操作。", { exact: true }).waitFor();
  await page.getByRole("button", { name: "清理原始截图与报告文件（保留结构化结果）" }).click();
  await page.getByText("原始产物已清理，结构化报告与哈希保留。", { exact: true }).waitFor();
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth + 1), false, "terminal actions overflow horizontally");
  session = { ...session, state: "failed", stateVersion: session.stateVersion + 1 };
  await page.getByRole("heading", { name: "托管结果：失败" }).waitFor();
  assert((await page.locator(".supervision-report details pre").textContent()).includes("session.failed"), "failure report lost its terminal event");
  session = { ...session, state: "completed_with_issues", stateVersion: session.stateVersion + 1 };
  await page.getByRole("heading", { name: "托管结果：部分完成" }).waitFor();
  await page.getByText("已验收 1 / 2 项", { exact: true }).waitFor();
  await page.getByText("外部签名数据未交付", { exact: true }).waitFor();
  if (!mobile) {
    await page.reload({ waitUntil: "domcontentloaded" });
    await page.getByRole("button", { name: "加载更早记录" }).click();
    const olderRecord = transcript.getByText("更早的过程记录", { exact: true });
    await olderRecord.waitFor();
    const jump = page.getByRole("button", { name: "↓ 回到最新" });
    failProcessTail = true;
    await jump.click();
    await page.getByRole("alert").filter({ hasText: "测试用过程记录读取失败" }).waitFor({ timeout: 2500 });
    assert(await olderRecord.isVisible(), "failed tail request cleared history");
    failProcessTail = false;
    holdProcessTail = new Promise(resolve => { releaseProcessTail = resolve; });
    const requestedTail = page.waitForRequest(request => {
      const url = new URL(request.url());
      return url.pathname === "/api/supervision/s1/process" && url.searchParams.get("tail") === "1";
    }, { timeout: 2500 });
    await jump.click();
    try {
      await requestedTail;
      assert(await olderRecord.isVisible(), "returning to latest cleared history before the tail arrived");
    } finally { releaseProcessTail(); }
    await transcript.getByText("最新的过程记录", { exact: true }).waitFor();
    assert.equal(await olderRecord.count(), 0, "tail was merged with history instead of replacing it");
    await page.getByRole("button", { name: "加载更早记录" }).click();
    await olderRecord.waitFor();
    emptyProcessTail = true;
    await jump.click();
    await transcript.getByText("暂无对话记录。", { exact: true }).waitFor({ timeout: 2500 });
    holdDefaultDetail = true;
    await defaultDetailRequested;
    await page.locator(".supervision-tasks").getByRole("button", { name: /核验签名数据/ }).click();
    await page.getByText("第二项任务的验收记录", { exact: true }).waitFor({ timeout: 2500 });
    holdDefaultDetail = false;
    releaseDefaultDetail();
    await page.locator(".supervision-tasks").getByRole("button", { name: "查看全部过程" }).click();
    await page.getByText("原始产物已清理，结构化报告与哈希保留。", { exact: true }).waitFor();
  }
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
  await page.goto(`${base}/projects/p/supervision?session=s1`);
  await page.getByRole("button", { name: "删除托管记录" }).click();
  await page.getByRole("button", { name: "取消删除" }).click();
  assert.equal(created, true);
  await page.getByRole("button", { name: "删除托管记录" }).click();
  await page.getByRole("button", { name: "确认删除", exact: true }).click();
  await page.getByRole("button", { name: /创建托管草稿/ }).waitFor();
  assert.equal(await page.locator('select[aria-label="托管会话"] option[value="s1"]').count(), 0);
  assert.equal(created, false);
  assert.deepEqual(errors, []); await context.close();
}
async function verifyDashboard() {
  const page = await browser.newPage();
  try {
    let supervisionState;
    let acceptSocket;
    const socketReady = new Promise(resolve => { acceptSocket = resolve; });
    await page.routeWebSocket("**/ws/events", acceptSocket);
    await page.route("**/api/**", route => {
      const path = new URL(route.request().url()).pathname;
      if (path === "/api/projects") return route.fulfill({ json: [{ id: "p", name: "托管状态验证项目", pathDisplay: "C:/repo", fullPath: "C:/repo", runner: "windows-local", environment: "windows", localRunner: true, gitBranch: "main", agentReady: true, codexReady: true, claudeReady: true }] });
      if (path === "/api/projects/statuses") return route.fulfill({ json: [{ id: "p", running: 0, conversationCount: 0, activeTitle: "", insightsRunning: 0, insightsMessage: "", supervisionState }] });
      return route.fulfill({ json: path === "/api/preferences" ? {} : [] });
    });
    await page.goto(`${base}/projects/p/dashboard`, { waitUntil: "domcontentloaded" });
    const card = page.locator(".project-card[data-project-id=p]");
    const status = card.locator(".project-band-status");
    await status.getByText("已就绪", { exact: true }).waitFor();
    const socket = await socketReady;
    supervisionState = "running";
    socket.send(JSON.stringify({ id: "start", type: "projects", projectId: "p" }));
    await status.getByText("任务托管中", { exact: true }).waitFor();
    await page.getByRole("button", { name: /进行中/ }).click();
    await card.waitFor();
    await page.getByRole("button", { name: /全部/ }).first().click();
    supervisionState = "paused";
    socket.send(JSON.stringify({ id: "pause", type: "projects", projectId: "p" }));
    await status.getByText("托管已暂停", { exact: true }).waitFor();
    supervisionState = undefined;
    socket.send(JSON.stringify({ id: "stop", type: "projects", projectId: "p" }));
    await status.getByText("已就绪", { exact: true }).waitFor();
  } finally {
    await page.close();
  }
}

async function verifyAndroidRoute() {
  const page = await browser.newPage({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
  const errors = [];
  page.on("pageerror", error => errors.push(error.message));
  await page.addInitScript(() => {
    window.Capacitor = { getPlatform: () => "android", isNativePlatform: () => true };
    localStorage.setItem("milevia.cloud.devices", JSON.stringify([{ token: "fixture-token", instanceId: "pc", name: "测试电脑" }]));
    localStorage.setItem("milevia.cloud.active", "fixture-token");
  });
  const project = { id: "p", name: "安卓测试项目", runner: "local", tasks: [{ id: "t1", title: "远程托管任务", status: "todo" }], conversations: [{ id: "c", title: "对话", status: "idle", isCurrent: true, agentId: "codex", messages: [] }] };
  let session;
  let questions = [];
  let listUnavailable = true;
  let capabilitiesUnavailable = true;
  let statusUnavailable = true;
  let processHeld = false;
  let appendProcessMessage = false;
  let processIncremental = false;
  let markProcessRequested, releaseProcess;
  const processRequested = new Promise(resolve => { markProcessRequested = resolve; });
  const processResponse = new Promise(resolve => { releaseProcess = resolve; });
  const writes = [];
  await page.route("**/api/**", route => route.fulfill({ json: {} }));
  await page.route("**/v1/**", async route => {
    const path = new URL(route.request().url()).pathname;
    if (path === "/v1/instances") return route.fulfill({ json: [{ instanceId: "pc", name: "测试电脑", status: "online" }] });
    if (path.endsWith("/snapshot")) return route.fulfill({ json: { snapshotRevision: 1, projects: [project] } });
    if (path === "/v1/stream") return route.fulfill({ contentType: "text/event-stream", body: ": connected\n\n" });
    if (!path.endsWith("/rpc")) return route.fulfill({ json: [] });
    const request = route.request().postDataJSON();
    if (!request.op.startsWith("supervision.")) return route.fulfill({ json: { ok: true, status: 200, data: [] } });
    assert.equal(request.projectId, "p");
    const { op, params } = request;
    let data;
    if (op === "supervision.list") {
      if (listUnavailable) {
        return route.fulfill({ json: { ok: false, status: 503, error: "会话暂时不可用" } });
      }
      data = session ? [session] : [];
    } else if (op === "supervision.capabilities") {
      if (capabilitiesUnavailable) {
        return route.fulfill({ json: { ok: false, status: 503, error: "工具暂时不可用" } });
      }
      data = { maxTasks: 500, defaultAgentId: "codex", agents: [{ agentId: "codex", name: "Codex", available: true }] };
    }
    else if (op === "supervision.status" && statusUnavailable) return route.fulfill({ json: { ok: false, status: 503, error: "状态暂时不可用" } });
    else if (op === "supervision.status") data = {
      session, questions: session.state === "stopped" ? [{ id: "old", question: "停止前遗留的问题" }] : questions, progress: { phase: "implementation" },
      protection: { state: session.state === "stopped" ? "released" : "owned" },
      result: session.state === "stopped" ? { completed: 0, total: 1, issues: [{ taskId: "t1", title: "远程托管任务", phase: "unresolved", reason: "外部签名数据未交付" }] } : undefined,
    };
    else if (op === "supervision.process") {
      if (processHeld && session.state === "running") {
        markProcessRequested();
        await processResponse;
      }
      const afterMessage = Number(params.afterMessage ?? 0);
      const afterEvent = Number(params.afterEvent ?? 0);
      if (appendProcessMessage && afterMessage === 1 && afterEvent === 2) processIncremental = true;
      const messages = session.state === "draft" ? [] : [{ id: "m", cursor: 1, createdAt: new Date().toISOString(), agentRole: "implementation", content: "电脑端执行日志" }];
      if (appendProcessMessage) messages.push({ id: "m2", cursor: 3, createdAt: new Date().toISOString(), agentRole: "implementation", content: "电脑端后续日志" });
      data = {
        messages: messages.filter(item => item.cursor > afterMessage),
        events: session.state === "draft" || afterEvent >= 2 ? [] : [{ id: "progress", cursor: 2, createdAt: new Date().toISOString(), agentRole: "implementation", type: "supervision.progress", payload: { stage: "execution_preparing" } }],
        afterMessage: messages.at(-1)?.cursor ?? afterMessage,
        afterEvent: session.state === "draft" ? 0 : 2,
      };
    }
    else if (op === "supervision.delete") {
      assert.equal(params.supervisionID, session.id);
      assert.equal(params.stateVersion, String(session.stateVersion));
      assert.equal(session.state, "stopped");
      session = undefined;
      return route.fulfill({ json: { ok: true, status: 204 } });
    }
    else {
      assert(params.requestKey);
      writes.push({ op, input: params.input });
      if (op === "supervision.create") session = { id: "s", projectId: "p", budget, state: "draft", stateVersion: 1, createdAt: new Date().toISOString() };
      if (op === "supervision.start") {
        session = { ...session, state: "running", stateVersion: session.stateVersion + 1 };
      }
      if (op === "supervision.answer") {
        questions = [];
        return route.fulfill({ json: { ok: true, status: 202, data: { accepted: true, late: true } } });
      }
      if (op === "supervision.control") session = { ...session, state: { pause: "paused", resume: "running", stop: "stopped" }[params.input.action], stateVersion: session.stateVersion + 1 };
      data = session;
    }
    return route.fulfill({ json: { ok: true, status: 200, data } });
  });
  try {
    await page.goto(`${base}/mobile`);
    await page.locator('.mobile-project-choice[data-card-id="p"]').click();
    await page.getByRole("button", { name: "更多操作" }).click();
    await page.getByRole("menuitem", { name: "任务托管" }).click();
    const panel = page.getByRole("dialog", { name: "任务托管" });
    await panel.getByText("会话暂时不可用").waitFor();
    listUnavailable = false;
    await panel.getByRole("button", { name: "重试读取" }).click();
    await panel.getByText("工具暂时不可用").waitFor();
    capabilitiesUnavailable = false;
    await panel.getByRole("button", { name: "重试读取" }).click();
    await panel.getByRole("checkbox", { name: "远程托管任务" }).check();
    await panel.getByRole("button", { name: "创建托管草稿" }).click();
    await panel.getByText(/状态暂时不可用/).waitFor();
    statusUnavailable = false;
    await panel.getByRole("button", { name: "重试读取" }).click();
    processHeld = true;
    await panel.getByRole("button", { name: "启动托管" }).click();
    assert.equal(await panel.getByText(/状态暂时不可用/).count(), 0);
    await processRequested;
    questions = [{ id: "q", question: "是否继续验证？" }];
    session = { ...session, stateVersion: session.stateVersion + 1 };
    try {
      await panel.getByRole("textbox", { name: "是否继续验证？" }).waitFor({ timeout: 6500 });
    } finally { processHeld = false; releaseProcess(); }
    await panel.getByText("电脑端执行日志").waitFor();
    await panel.getByText("正在准备执行环境。", { exact: true }).waitFor();
    appendProcessMessage = true;
    await panel.getByText("电脑端后续日志").waitFor({ timeout: 6500 });
    assert.equal(processIncremental, true, "mobile process polling repeated the whole tail");
    assert.equal(await panel.getByText("电脑端执行日志").count(), 1);
    await panel.getByText("正在实施任务", { exact: true }).waitFor();
    await panel.getByRole("textbox", { name: "是否继续验证？" }).fill("继续");
    await panel.getByRole("button", { name: "提交回答" }).click();
    await panel.getByRole("status").filter({ hasText: "问题已失效，回答仅存入历史记录。" }).waitFor();
    await panel.getByRole("button", { name: "暂停", exact: true }).click();
    await panel.getByRole("button", { name: "核对并继续" }).click();
    await page.evaluate(() => {
      const setItem = Storage.prototype.setItem;
      window.supervisionStorageDenied = false;
      Storage.prototype.setItem = function (key, value) {
        if (this === sessionStorage && key.startsWith("milevia.supervision.write:")) {
          window.supervisionStorageDenied = true;
          throw new DOMException("Storage is full", "QuotaExceededError");
        }
        setItem.call(this, key, value);
      };
    });
    await panel.getByRole("button", { name: "停止并交还" }).click();
    await panel.locator(".mobile-supervision-status").getByText("已停止").waitFor();
    await panel.getByText("已验收 0 / 1 项", { exact: true }).waitFor();
    await panel.getByText("外部签名数据未交付", { exact: true }).waitFor();
    await panel.getByText("工作区已交还，可以继续其他操作。", { exact: true }).waitFor();
    assert.equal(await page.evaluate(() => window.supervisionStorageDenied), true);
    assert.equal(await panel.getByRole("button", { name: "提交回答" }).count(), 0);
    assert.deepEqual(writes.map(write => write.input.action ?? write.op), ["supervision.create", "supervision.start", "supervision.answer", "pause", "resume", "stop"]);
    assert.deepEqual(writes[0].input.taskIds, ["t1"]);
    await panel.getByRole("button", { name: "删除托管记录" }).click();
    await panel.getByRole("button", { name: "确认删除", exact: true }).click();
    await panel.getByRole("button", { name: "创建托管草稿" }).waitFor();
    assert.equal(await panel.locator('option[value="s"]').count(), 0);
    assert.equal(session, undefined);
    assert.deepEqual(errors, []);
  } finally {
    await page.close();
  }
}

try {
  browser = await chromium.launch({ headless: true });
  await verify(false); console.log("PASS: desktop create/start/process/pagination/control/instructions/budget/evidence/artifacts/diff/project-switch");
  await verify(true); console.log("PASS: narrow desktop layout and no horizontal overflow");
  await verifyAndroidRoute(); console.log("PASS: Android app route creates, starts, answers, pauses, resumes and stops via relay");
  await verifyDashboard(); console.log("PASS: dashboard updates supervision state from project events");
} finally { await browser?.close(); await server.close(); }
