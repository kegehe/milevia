import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer } from "vite";

const server = await createServer({
  root: fileURLToPath(new URL("../", import.meta.url)),
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  server: { host: "127.0.0.1", port: 0 },
});
await server.listen();
let browser;

try {
  browser = await chromium.launch();
  const page = await browser.newPage({ viewport: { width: 1280, height: 900 }, acceptDownloads: true, permissions: ["clipboard-read", "clipboard-write"] });
  const errors = [];
  page.on("pageerror", error => errors.push(error.message));
  let stateSocket;
  await page.routeWebSocket("**/*", ws => {
    if (new URL(ws.url()).pathname === "/ws/events") {
      stateSocket = ws;
      ws.onClose(() => { if (stateSocket === ws) stateSocket = undefined; });
      ws.send(JSON.stringify({ type: "all" }));
      return;
    }
    if (new URL(ws.url()).pathname.startsWith("/ws/")) return;
    ws.connectToServer();
  });

  let enabled = false;
  let assignment;
  let goalReview;
  let resultDeliverable;
  let taskReopened = false;
  let freshConversation;
  let projectSource = "git";
  let projectSourceError;
  let freshMessage = "已开启新对话。发来下一项任务时，Bot 会使用当前的 Git 提交或目录快照。";
  let acceptedMessage;
  let taskQuestion = true;
  let rules = "";
  let botAgentId = "claude-code";
  let holdNextBotList;
  let cursor = 0;
  let active = false;
  let chatQueued = false;
  let activity;
  let chatActivity;
  let usage;
  let checkExitPending = false;
  let needsRetry = false;
  let staleStopAssignment;
  let holdHistoryCatchup;
  let holdRetryMessageReceipt;
  const uncertainSendIDs = [];
  let boardTaskPresent = true;
  let sameTitleTaskPresent = true;
  const removedReferenceRequests = [];
  let finishFirstSend;
  const firstSendGate = new Promise(resolve => { finishFirstSend = resolve; });
  const agentOptions = [
    { id: "claude-code", name: "Claude Code", available: true },
    { id: "codex", name: "Codex", available: true },
  ];
  const previousConversation = { id: "old", title: "旧对话 · " + "很长的项目标题".repeat(8), state: "stopped", resultVersion: 0 };
  const patch = "diff --git a/math.cjs b/math.cjs\n-exports.beta = () => 0;\n+exports.beta = () => 7;\n";
  const largePatch = patch + "+x".repeat(270).concat("\n").repeat(1605);
  const project = { id: "p", name: "Bot fixture", path: "C:/bot-fixture", runner: "windows-local" };
  const otherProject = { ...project, id: "other", name: "Other fixture", path: "C:/other-fixture", agentReady: true };
  let dashboardBotActivity;
  let dashboardConversationRunning = false;
  let dashboardProjectReads = 0;
  const bot = "/api/projects/p/bots";
  const item = `${bot}/assignments/a1`;
  const events = [];
  const add = (kind, text, extra = {}) => events.push({ id: ++cursor, kind, text, at: "2026-12-17T09:32:00+08:00", ...extra });
  const markdown = [
    "### 检查通过",
    "",
    "- 已修改 `math.cjs`。",
    "- `beta()` 返回 **7**。",
    "",
    "| 文件 | 检查 | 结果 | 分支 | 说明 |",
    "| --- | --- | --- | --- | --- |",
    "| math.cjs | beta-check.cjs | 通过 | main | 已复核 |",
    "",
    "```js",
    "exports.beta = () => 7; // " + "long-text-".repeat(25),
    "```",
    "",
    "[项目文档](https://example.invalid/docs) [相对路径](../../settings) ![外部图片说明](https://example.invalid/no-load.png)",
    "",
    "<span data-message-html>原始标签</span>",
  ].join("\n");

  await page.route("**/api/**", async route => {
    const request = route.request();
    const pathname = new URL(request.url()).pathname.replace(/\/$/, "");
    const send = json => route.fulfill({ status: 200, json });
    if (pathname === "/api/projects") {
      dashboardProjectReads++;
      return send([project, otherProject]);
    }
    if (pathname === "/api/projects/statuses") return send([
      { id: "p", running: Number(dashboardConversationRunning), conversationCount: Number(dashboardConversationRunning), activeTitle: dashboardConversationRunning ? "项目会话" : "", insightsRunning: 0, botActivity: dashboardBotActivity },
      { id: "other", running: 1, conversationCount: 1, activeTitle: "普通会话", insightsRunning: 0 },
    ]);
    if (pathname === "/api/projects/p") return send(project);
    if (pathname === "/api/projects/p/tasks") return send(boardTaskPresent ? [
      { id: "source-1", title: "修复计算", description: "修复桌面端计算", status: "todo" },
      ...(sameTitleTaskPresent ? [{ id: "source-2", title: "修复计算", description: "修复手机端计算", status: "todo" }] : []),
    ] : []);
    if (pathname === bot) {
      const value = { supported: true, enabled, rules, agentId: botAgentId, code: true, source: projectSource, sourceError: projectSourceError, homeId: freshConversation?.id ?? assignment?.id ?? "",
        assignments: assignment ? [freshConversation, assignment, previousConversation].filter(Boolean) : [] };
      if (holdNextBotList) {
        const hold = holdNextBotList;
        holdNextBotList = undefined;
        hold.started();
        await hold.until;
      }
      return send(value);
    }
    if (pathname === `${bot}/agents`) return send(agentOptions);
    if (pathname === `${bot}/settings`) {
      const settings = request.postDataJSON();
      enabled = settings.enabled ?? enabled;
      rules = settings.rules ?? rules;
      botAgentId = settings.agentId ?? botAgentId;
      return send({ enabled, rules, agentId: botAgentId });
    }
    if (pathname === `${bot}/assignments`) {
      acceptedMessage = request.postDataJSON();
      assignment = { id: "a1", state: "open", version: 2, title: acceptedMessage.text, revision: "12345678", code: true, resultVersion: 0, agentId: botAgentId };
      add("chat", acceptedMessage.text);
      add("question", "期望值是什么？", { taskId: "t1" });
      stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
      await firstSendGate;
      return send(assignment);
    }
    if (pathname === item) return send({
      assignment: staleStopAssignment ?? assignment, goalReview, resultDeliverable, events: events.slice(-100), active: active || checkExitPending || !!chatActivity, workActive: active || checkExitPending, checkExitPending, activity, queued: active,
      chatActivity, usage, chatPending: !!chatActivity || chatQueued || needsRetry, chatActive: !!chatActivity, chatNeedsRetry: needsRetry,
      tasks: [{ id: "t1", title: "修复计算", kind: "code", hasDraft: !taskQuestion, state: taskQuestion ? "waiting" : taskReopened ? "queued" : "done" }],
      questions: taskQuestion ? [{ id: "q1", taskId: "t1", text: "期望值是什么？" }] : [],
      changes: taskQuestion ? [] : [{ path: "math.cjs", deleted: false }],
      checks: taskQuestion ? [] : [{ id: "check-1", taskId: "t1", command: '{"program":"node","args":["beta-check.cjs"]}', state: "passed", output: "beta passed", current: true, reviewer: true }],
    });
    if (pathname === `${bot}/assignments/old`) return send({ assignment: previousConversation, events: [], active: false, queued: false, tasks: [], questions: [] });
    if (pathname === `${bot}/assignments/${freshConversation?.id}`) return send({
      assignment: freshConversation,
      events: [{ id: cursor, kind: "status", text: freshMessage }],
      active: false, queued: false, tasks: [], questions: [],
    });
    if (pathname === `${bot}/assignments/fresh/messages` && request.postDataJSON().text === "从当前目录开启新对话") {
      freshMessage = "已开启新对话。发来下一项任务时，Bot 会读取当前项目目录。上一段对话的任务、草稿和成果可从历史对话查看。";
      freshConversation = { id: "folder-fresh", title: "新对话", state: "open", version: 1, resultVersion: 0 };
      return send(freshConversation);
    }
    if (pathname === `${item}/events`) {
      const params = new URL(request.url()).searchParams;
      if (params.has("after") && holdHistoryCatchup) {
        const held = holdHistoryCatchup;
        holdHistoryCatchup = undefined;
        await held;
        return route.fulfill({ status: 400, json: { error: "历史读取暂时中断" } });
      }
      const selected = params.has("after") ? events.filter(event => event.id > Number(params.get("after")))
        : events.filter(event => event.id < Number(params.get("before"))).reverse();
      return send({ events: selected.slice(0, 50), hasMore: selected.length > 50 });
    }
    if (pathname === `${item}/control`) {
      assert.deepEqual(request.postDataJSON(), { action: "resume", version: assignment.version });
      assignment = { ...assignment, state: "open", version: assignment.version + 1 };
      return send({ accepted: true });
    }
    if (pathname === `${item}/messages`) {
      const body = request.postDataJSON();
      assert.equal(body.mode, undefined);
      if (body.text === "立即停止") {
        assert.ok(active || checkExitPending);
        assert.deepEqual(body.taskIds, []);
        assignment = { ...assignment, state: checkExitPending ? "stop_uncertain" : "stopping", version: assignment.version + 1 };
        add("command", body.text);
        return send(assignment);
      }
      if (body.text === "开启新对话") {
        add("command", body.text);
        freshConversation = { id: "fresh", title: "新对话", state: "open", version: 1, resultVersion: 0 };
        return send(freshConversation);
      }
      if (body.text === "检查消息回执") {
        if (!uncertainSendIDs.includes(body.clientRequestId)) {
          add("chat", body.text);
          assignment = { ...assignment, version: assignment.version + 1 };
        }
        uncertainSendIDs.push(body.clientRequestId);
        assert.deepEqual(body.taskIds, ["source-1"]);
        if (uncertainSendIDs.length === 1) return route.abort("failed");
        return send(assignment);
      }
      if (body.text === "检查已删除的引用") {
        removedReferenceRequests.push(body);
        if (body.taskIds.length) return route.fulfill({ status: 409, json: { error: "引用的看板任务已移除或不属于此项目" } });
        add("chat", body.text);
        assignment = { ...assignment, version: assignment.version + 1 };
        return send(assignment);
      }
      add("chat", body.text);
      if (body.text === "查一下进度") {
        assignment = { ...assignment, version: assignment.version + 1 };
      } else if (body.text === "期望值是 7") {
        taskQuestion = false;
        assignment = { ...assignment, version: assignment.version + 1, resultVersion: 1 };
        add("report", "计算已验证。", { taskId: "t1" });
        add("bot", markdown);
      } else if (body.text === "把补丁发我") {
        add("artifact", "第 1 版候选可下载，组合验收尚未完成。", { resultVersion: 1 });
        assignment = { ...assignment, resultVersion: 2 };
      } else if (body.text === "先暂停所有工作" || body.text === "继续手头的工作") {
        assignment = { ...assignment, state: body.text.startsWith("先暂停") ? "paused" : "open", version: assignment.version + 1 };
      } else if (body.text === "保留这条消息等下继续") {
        needsRetry = true;
        stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
        await holdRetryMessageReceipt;
      } else if (body.text === "继续处理上一条消息") {
        needsRetry = false;
        chatQueued = true;
        add("bot", "已恢复上一条消息。");
      } else if (body.text === "查一下进度，先暂停 B") {
        assert.equal(active, true);
        const now = new Date().toISOString();
        chatActivity = { turnId: "fixture-chat", turnState: "running", phase: "replying", startedAt: now, heartbeatAt: now };
        assignment = { ...assignment, version: assignment.version + 1 };
      } else {
        assert.fail(`Unexpected chat: ${body.text}`);
      }
      return send(assignment);
    }
    if (pathname === `${item}/changes`) {
      const version = new URL(request.url()).searchParams.get("version");
      assert.ok(version === "1" || version === "2");
      return send({ resultVersion: Number(version), revision: "12345678", patch: version === "1" ? patch : largePatch });
    }
    if (pathname === `${item}/workspace`) {
      assert.equal(new URL(request.url()).searchParams.get("version"), "1");
      return route.fulfill({ status: 200, contentType: "application/zip", body: Buffer.from("workspace fixture") });
    }
    return send([]);
  });

  const base = `http://127.0.0.1:${server.httpServer.address().port}`;
  await page.goto(`${base}/projects/p/bots`);
  await page.getByRole("tab", { name: "Bot", exact: true }).waitFor();
  assert.equal(await page.locator("#workspace-tab-supervision").count(), 0);
  assert.equal(await page.locator("#workspace-tab-orchestration").count(), 0);
  await page.getByRole("button", { name: "开启试验" }).click();
  const example = page.getByRole("button", { name: /试试.*登录失败/ });
  const emptyComposer = page.getByRole("textbox", { name: "给 Bot 的消息" });
  await example.press("Enter");
  assert.equal(await emptyComposer.inputValue(), "先查登录失败，再修复并跑测试");
  assert.ok(await emptyComposer.evaluate(node => document.activeElement === node));
  assert.ok(await example.isDisabled());
  assert.equal(assignment, undefined, "the example should populate a draft without submitting it");
  await emptyComposer.fill("");
  await page.getByText("设置", { exact: true }).click();
  const agentPicker = page.getByRole("combobox", { exact: true });
  await page.waitForFunction(() => document.querySelector('[role="combobox"]')?.textContent?.trim() === "Claude Code");
  assert.equal((await agentPicker.textContent()).trim(), "Claude Code");
  await agentPicker.click();
  const agentOptionsList = page.getByRole("listbox").getByRole("option");
  const codexOption = agentOptionsList.filter({ hasText: /^Codex$/ });
  await codexOption.waitFor();
  assert.equal(await agentOptionsList.count(), 2);
  assert.equal(await agentOptionsList.filter({ hasText: "Claude Code" }).count(), 1);
  await codexOption.click();
  const rulesInput = page.getByRole("textbox", { name: "项目规则和偏好" });
  await rulesInput.fill("优先运行项目内的检查脚本");
  function holdBotList() {
    let release, started;
    const requested = new Promise(resolve => { started = resolve; });
    const until = new Promise(resolve => { release = resolve; });
    holdNextBotList = { started, until };
    return { requested, release };
  }
  const staleSettings = holdBotList();
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await staleSettings.requested;
  const saveRules = page.waitForResponse(response => response.url().endsWith("/settings") && response.request().method() === "PUT");
  await page.getByRole("button", { name: "保存设置" }).click();
  const savedSettingsResponse = await saveRules;
  assert.equal(savedSettingsResponse.ok(), true);
  assert.equal(rules, "优先运行项目内的检查脚本");
  assert.equal(botAgentId, "codex");
  const freshSettings = holdBotList();
  staleSettings.release();
  try {
    await freshSettings.requested;
    assert.equal((await agentPicker.textContent()).trim(), "Codex", "旧列表响应覆盖了刚保存的 Agent");
    assert.equal(await rulesInput.inputValue(), rules, "旧列表响应覆盖了刚保存的项目规则");
  } finally {
    freshSettings.release();
  }
  await page.keyboard.press("Escape");
  const referenceTrigger = page.getByRole("button", { name: "引用任务", exact: true });
  const referencePicker = page.getByRole("group", { name: "选择看板任务" });
  await referenceTrigger.press("Enter");
  await referencePicker.getByRole("checkbox").first().waitFor();
  assert.ok(await referencePicker.evaluate(node => document.activeElement === node), "opening the picker did not move keyboard focus inside");
  await page.keyboard.press("Tab");
  assert.ok(await referencePicker.getByRole("checkbox").first().evaluate(node => document.activeElement === node));
  await page.keyboard.press("Escape");
  await referencePicker.waitFor({ state: "hidden" });
  assert.ok(await referenceTrigger.evaluate(node => document.activeElement === node));
  await page.getByRole("button", { name: "引用任务" }).click();
  await page.getByRole("checkbox", { name: /修复计算.*修复手机端计算/ }).waitFor({ timeout: 3000 });
  await page.getByRole("checkbox", { name: /修复计算.*修复桌面端计算/ }).check();
  sameTitleTaskPresent = false;
  await page.getByRole("textbox", { name: "给 Bot 的消息" }).fill("完成计算修复并运行检查");
  const firstRefresh = page.waitForResponse(async response =>
    new URL(response.url()).pathname === `${bot}/` && (await response.json()).homeId === "a1");
  await page.getByRole("button", { name: "发送" }).click();
  await firstRefresh;
  // Allow the refreshed list to render while the write response is still held.
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  const firstSendPath = new URL(page.url()).pathname;
  finishFirstSend();
  assert.equal(firstSendPath, "/projects/p/bots", "a live refresh navigated away before the first message receipt");
  await page.waitForURL("**/projects/p/bots/a1");
  assert.equal(await page.evaluate(() => sessionStorage.getItem("milevia.bot.draft.p.")), null);
  assert.equal(acceptedMessage.mode, undefined);
  assert.deepEqual(acceptedMessage.taskIds, ["source-1"]);
  assert.match(acceptedMessage.clientRequestId, /^[0-9a-f-]{36}$/);
  await page.getByLabel("Bot 对话", { exact: true }).getByText("期望值是什么？").first().waitFor();
  await page.getByText("待回复", { exact: true }).waitFor();
  assert.equal(await page.getByRole("textbox").count(), 1);
  const composer = page.getByRole("textbox", { name: "给 Bot 的消息" });
  await composer.fill("中文输入");
  await composer.dispatchEvent("keydown", { key: "Enter", isComposing: true });
  assert.equal(await composer.inputValue(), "中文输入");
  await composer.press("Shift+Enter");
  assert.equal(await composer.inputValue(), "中文输入\n");
  const say = async text => {
    await composer.fill(text);
    await composer.press("Enter");
    await page.getByLabel("Bot 对话", { exact: true }).getByText(text, { exact: true }).waitFor();
  };
  await say("期望值是 7");
  await page.getByRole("heading", { name: "检查通过" }).waitFor();
  await page.getByRole("table").waitFor();
  await page.getByRole("button", { name: "复制代码" }).click();
  await page.getByRole("button", { name: "已复制到剪贴板" }).waitFor();
  assert.match(await page.evaluate(() => navigator.clipboard.readText()), /exports\.beta = \(\) => 7/);
  assert.equal(await page.getByRole("link", { name: "项目文档" }).getAttribute("target"), "_blank");
  assert.equal(await page.getByRole("link", { name: "相对路径" }).count(), 0);
  assert.equal(await page.getByRole("img", { name: "外部图片说明" }).count(), 0);
  await page.getByText("<span data-message-html>原始标签</span>", { exact: true }).waitFor();
  assert.equal(await page.locator("[data-message-html]").count(), 0);
  await say("把补丁发我");
  const artifact = page.getByRole("button", { name: "查看第 1 版成果" });
  await artifact.click();
  const dialog = page.getByRole("dialog", { name: "第 1 版补丁", exact: true });
  await dialog.locator("pre").waitFor();
  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "下载补丁" }).click();
  assert.equal((await download).suggestedFilename(), "milevia-bot-result-1.patch");
  const workspace = page.waitForEvent("download");
  await page.getByRole("button", { name: "下载工作副本" }).click();
  assert.equal((await workspace).suggestedFilename(), "milevia-bot-result-1.zip");
  await page.keyboard.press("Escape");
  await dialog.waitFor({ state: "hidden" });
  await page.waitForFunction(() => document.activeElement?.textContent?.includes("查看第 1 版成果"));
  await page.getByText("工作详情", { exact: true }).click();
  await page.getByText("独立复核 · 通过 · 当前成果", { exact: true }).click();
  await page.getByText("node beta-check.cjs", { exact: true }).waitFor();
  await page.getByRole("button", { name: "查看交付补丁" }).click();
  const newestDialog = page.getByRole("dialog", { name: "第 2 版交付补丁" });
  await newestDialog.getByText("这里只显示补丁的开头，下载可获取完整内容。").waitFor();
  assert.ok((await newestDialog.locator("pre").textContent()).length < largePatch.length);
  const fullPatchDownload = page.waitForEvent("download");
  await newestDialog.getByRole("button", { name: "下载补丁" }).click();
  assert.equal(await readFile(await (await fullPatchDownload).path(), "utf8"), largePatch);
  await newestDialog.locator("pre").click();
  await page.keyboard.press("Escape");
  await newestDialog.waitFor({ state: "hidden" });
  await page.waitForFunction(() => document.activeElement?.textContent?.includes("查看交付补丁"));
  await page.keyboard.press("Escape");
  await say("先暂停所有工作");
  await page.getByRole("status").filter({ hasText: "已暂停" }).waitFor();
  goalReview = [{ taskId: "t1", instruction: "复核最终计算", checkIds: ["check-1"] }];
  await say("继续手头的工作");
  await page.getByText("组合验收待核对", { exact: true }).waitFor();
  assert.equal(await page.getByText("任务已完成", { exact: true }).count(), 0);
  const workSummary = page.getByText("工作详情", { exact: true });
  const workWasOpen = await workSummary.locator("..").getAttribute("open") !== null;
  if (!workWasOpen) await workSummary.click();
  await page.getByRole("button", { name: "查看候选补丁" }).waitFor();
  resultDeliverable = false;
  goalReview = undefined;
  taskReopened = true;
  assignment = { ...assignment, version: assignment.version + 1 };
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await page.getByRole("region", { name: "任务详情" }).getByText("待执行", { exact: true }).waitFor();
  await page.getByRole("button", { name: "查看候选补丁" }).click();
  const reopenedDraft = page.getByRole("dialog", { name: "第 2 版候选补丁", exact: true });
  await reopenedDraft.waitFor();
  await page.keyboard.press("Escape");
  await reopenedDraft.waitFor({ state: "hidden" });
  if (!workWasOpen) await workSummary.click();
  taskReopened = false;
  resultDeliverable = true;
  goalReview = [{ taskId: "t1", instruction: "复核最终计算", checkIds: ["check-1"], finding: "组合版本的计算结果是 7" }];
  await say("查一下进度");
  await page.getByText("组合验收通过", { exact: true }).waitFor();
  goalReview = undefined;
  await say("查一下进度");
  await page.getByText("任务已完成", { exact: true }).waitFor();
  await composer.fill("切换页面前的未发送文字");
  await page.goto(`${base}/projects/p/bots`);
  await page.waitForURL("**/projects/p/bots/a1");
  await page.getByText("期望值是 7", { exact: true }).waitFor();
  assert.equal(await composer.inputValue(), "切换页面前的未发送文字");
  await composer.fill("");
  await page.getByRole("button", { name: "引用任务" }).click();
  await page.getByRole("checkbox", { name: "修复计算" }).check();
  await composer.fill("检查消息回执");
  await composer.press("Enter");
  await page.getByRole("alert").first().waitFor();
  await page.reload();
  await composer.waitFor();
  assert.equal(await composer.inputValue(), "检查消息回执");
  boardTaskPresent = false;
  await page.getByRole("button", { name: "引用任务 (1)", exact: true }).click();
  const removeMissing = page.getByRole("button", { name: "移除失效引用", exact: true });
  await removeMissing.waitFor({ timeout: 3000 });
  await composer.press("Enter");
  await page.waitForFunction(() => document.querySelector('[aria-label="给 Bot 的消息"]')?.value === "");
  assert.equal(uncertainSendIDs.length, 2);
  assert.equal(uncertainSendIDs[1], uncertainSendIDs[0], "retry lost the original client request ID after reload");
  await page.getByText("检查消息回执", { exact: true }).waitFor();
  assert.equal(await page.getByText("检查消息回执", { exact: true }).count(), 1);
  boardTaskPresent = true;
  await page.getByRole("button", { name: "引用任务", exact: true }).click();
  await page.getByRole("checkbox", { name: "修复计算" }).check();
  await composer.fill("检查消息回执");
  await composer.press("Enter");
  await page.waitForFunction(() => document.querySelector('[aria-label="给 Bot 的消息"]')?.value === "");
  assert.equal(uncertainSendIDs.length, 3);
  assert.notEqual(uncertainSendIDs[2], uncertainSendIDs[0], "a new send reused a confirmed request ID");
  await page.getByRole("button", { name: "引用任务", exact: true }).click();
  await page.getByRole("checkbox", { name: "修复计算" }).check();
  boardTaskPresent = false;
  await composer.fill("检查已删除的引用");
  await composer.press("Enter");
  await page.getByRole("alert").filter({ hasText: "引用的看板任务已移除" }).waitFor();
  await removeMissing.waitFor({ timeout: 3000 });
  await removeMissing.click();
  await page.reload();
  await page.getByRole("button", { name: "引用任务", exact: true }).waitFor({ timeout: 3000 });
  assert.equal(await composer.inputValue(), "检查已删除的引用");
  await composer.press("Enter");
  await page.getByText("检查已删除的引用", { exact: true }).waitFor();
  assert.deepEqual(removedReferenceRequests.map(request => request.taskIds), [["source-1"], []]);
  assert.notEqual(removedReferenceRequests[0].clientRequestId, removedReferenceRequests[1].clientRequestId);
  boardTaskPresent = true;
  const layoutMetrics = () => page.evaluate(() => {
    const rect = selector => document.querySelector(selector)?.getBoundingClientRect();
    const timeline = rect(".project-bot-timeline");
    const form = rect(".project-bot-compose");
    const tab = rect("#workspace-tab-bots");
    const strip = rect(".workspace-tabs");
    return { frameWidth: rect(".project-bot-frame")?.width, timelineBottom: timeline?.bottom, formTop: form?.top,
      formBottom: form?.bottom, tabRight: tab?.right, tabLeft: tab?.left, stripRight: strip?.right, stripLeft: strip?.left,
      width: document.documentElement.clientWidth, scrollWidth: document.documentElement.scrollWidth, height: window.innerHeight };
  });
  for (const viewport of [{ width: 1280, height: 900 }, { width: 390, height: 760 }, { width: 320, height: 640 }]) {
    await page.setViewportSize(viewport);
    await page.waitForFunction(() => document.querySelector("#workspace-tab-bots").getBoundingClientRect().right <= innerWidth);
    const layout = await layoutMetrics();
    assert.ok(layout.frameWidth <= 864 && layout.scrollWidth <= layout.width, JSON.stringify(layout));
    assert.ok(layout.timelineBottom <= layout.formTop + 1 && layout.formBottom <= layout.height + 1, JSON.stringify(layout));
    assert.ok(layout.tabRight <= layout.stripRight && layout.tabLeft >= layout.stripLeft, JSON.stringify(layout));
    if (process.env.MILEVIA_BOT_VISUAL_DIR && viewport.width !== 320) {
      await page.screenshot({ path: join(process.env.MILEVIA_BOT_VISUAL_DIR, `chat-${viewport.width}.png`) });
      await artifact.click();
      await dialog.locator("pre").waitFor();
      await page.screenshot({ path: join(process.env.MILEVIA_BOT_VISUAL_DIR, `patch-${viewport.width}.png`) });
      await page.keyboard.press("Escape");
      await dialog.waitFor({ state: "hidden" });
    }
  }
  await page.getByText("历史对话", { exact: true }).click();
  await page.getByRole("link", { name: previousConversation.title }).click();
  await page.getByRole("heading", { name: previousConversation.title }).waitFor();
  assert.doesNotMatch(await composer.getAttribute("placeholder"), /开启新对话/);
  await page.getByRole("link", { name: "主对话" }).click();
  await page.waitForURL("**/projects/p/bots/a1");
  await artifact.waitFor();
  await page.getByText("设置", { exact: true }).click();
  await page.getByRole("button", { name: "关闭试验" }).click();
  await composer.waitFor({ state: "hidden" });
  await page.locator(".project-bot-header").getByRole("button", { name: "开启试验" }).click();
  await composer.waitFor();

  active = true;
  const startedAt = new Date(Date.now() - 8000).toISOString();
  activity = {
    turnId: "fixture-turn", turnState: "running", phase: "checking", taskId: "t1", action: "运行 node 验证",
    startedAt, heartbeatAt: new Date().toISOString(), lastActivityAt: new Date().toISOString(),
    recent: [{ label: "修改候选副本", taskId: "t1", at: startedAt }],
  };
  assert.ok(stateSocket, "Bot page subscribed to state events");
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  const activityCard = page.getByRole("region", { name: "Bot 活动" });
  await activityCard.getByText("运行 node 验证", { exact: true }).waitFor({ timeout: 2000 });
  const tokenUsage = activityCard.getByText("本轮 Token 用量", { exact: true });
  assert.equal(await tokenUsage.count(), 0, "missing usage was displayed");
  assert.equal(await page.getByRole("status").filter({ hasText: "Bot 已收到，等待回复" }).count(), 0);
  await activityCard.getByText(/本轮已运行/).waitFor();
  await activityCard.getByText("1/1 项任务完成", { exact: true }).waitFor();
  await activityCard.getByText("最近动作", { exact: true }).click();
  await activityCard.getByText("修改候选副本 · 修复计算", { exact: true }).waitFor();
  await activityCard.getByText("最近动作", { exact: true }).click();
  await page.emulateMedia({ reducedMotion: "reduce" });
  assert.equal(await activityCard.locator(".project-bot-activity-dots i").first().evaluate(node => getComputedStyle(node).animationName), "none");
  const viewportBeforeActivity = page.viewportSize();
  await page.setViewportSize({ width: 390, height: 760 });
  await activityCard.getByRole("button", { name: "停止", exact: true }).waitFor();
  assert.ok(await activityCard.evaluate(node => node.scrollWidth <= node.clientWidth));
  await page.setViewportSize({ width: 320, height: 400 });
  await referenceTrigger.press("Enter");
  await referencePicker.waitFor();
  assert.ok(await page.locator(".project-bot").evaluate(node => getComputedStyle(node).overflowY === "auto" && node.scrollHeight > node.clientHeight),
    "short windows must allow scrolling to controls below the conversation");
  for (const control of [activityCard.getByRole("button", { name: "停止", exact: true }), page.getByRole("button", { name: "发送", exact: true })]) {
    await control.scrollIntoViewIfNeeded();
    assert.ok(await control.evaluate(node => {
      const { x, y, width, height } = node.getBoundingClientRect();
      return node.contains(document.elementFromPoint(x + width / 2, y + height / 2));
    }), "a control was clipped in the short window");
  }
  await page.keyboard.press("Escape");
  await referencePicker.waitFor({ state: "hidden" });
  await page.setViewportSize(viewportBeforeActivity);
  activity = { ...activity, heartbeatAt: new Date(Date.now() - 30_000).toISOString() };
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await activityCard.getByText("运行状态暂待确认", { exact: true }).waitFor();
  assert.equal(await activityCard.locator(".project-bot-activity-dots").count(), 0);
  activity = { ...activity, heartbeatAt: new Date().toISOString() };
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await activityCard.getByText("运行 node 验证", { exact: true }).waitFor();

  await say("查一下进度，先暂停 B");
  const chatProgress = page.getByRole("status").filter({ hasText: "Bot 正在回复" });
  await chatProgress.waitFor();
  await activityCard.getByText("运行 node 验证", { exact: true }).waitFor();
  chatActivity = undefined;
  add("bot", "A 仍在验证，B 已暂停。");
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await page.getByText("A 仍在验证，B 已暂停。", { exact: true }).waitFor();
  await chatProgress.waitFor({ state: "hidden" });
  await activityCard.getByText("运行 node 验证", { exact: true }).waitFor();

  // Simulate a suspended window missing more events than the detail response carries.
  let finishHistoryCatchup;
  holdHistoryCatchup = new Promise(resolve => { finishHistoryCatchup = resolve; });
  const historyCatchupStarted = page.waitForRequest(request => {
    const url = new URL(request.url());
    return url.pathname === `${item}/events` && url.searchParams.has("after");
  });
  const firstBurst = cursor + 1;
  for (let n = 0; n < 130; n++) add("bot", `后台消息 ${n}`);
  active = true;
  const timeline = page.getByRole("region", { name: "Bot 对话", exact: true });
  await timeline.evaluate(node => { node.scrollTop = 0; });
  await page.getByRole("button", { name: "回到最新消息" }).waitFor();
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await historyCatchupStarted;
  activity = { ...activity, action: "运行 go 验证", heartbeatAt: new Date().toISOString() };
  const liveReply = "补读历史期间的新回复。";
  const anchorID = firstBurst + 100;
  let anchorOffset;
  add("bot", liveReply);
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  try {
    await activityCard.getByText("运行 go 验证", { exact: true }).waitFor({ timeout: 2000 });
    await page.getByText(liveReply, { exact: true }).waitFor({ timeout: 2000 });
    assert.ok(await timeline.evaluate(node => node.scrollTop < 50), "a live reply moved the reader away from the old messages");
    anchorOffset = await timeline.evaluate((node, id) => {
      const message = node.querySelector(`[data-event-id="${id}"]`);
      node.scrollTop += message.getBoundingClientRect().top - node.getBoundingClientRect().top;
      return message.getBoundingClientRect().top - node.getBoundingClientRect().top;
    }, anchorID);
  } finally {
    finishHistoryCatchup();
  }
  await page.getByRole("alert").filter({ hasText: "补读 Bot 消息暂时失败" }).waitFor();
  await activityCard.getByText("运行 go 验证", { exact: true }).waitFor();
  await timeline.locator(`[data-event-id="${firstBurst}"]`).waitFor({ timeout: 15_000 });
  await page.getByText("后台消息 129", { exact: true }).waitFor();
  await page.getByRole("alert").filter({ hasText: "补读 Bot 消息暂时失败" }).waitFor({ state: "hidden" });
  const offsetAfterReplay = await timeline.evaluate((node, id) => node.querySelector(`[data-event-id="${id}"]`).getBoundingClientRect().top - node.getBoundingClientRect().top, anchorID);
  assert.ok(Math.abs(offsetAfterReplay - anchorOffset) < 2, "history replay moved the message the reader was viewing");
  assert.equal(await page.getByText(liveReply, { exact: true }).count(), 1);
  await page.getByRole("button", { name: "回到最新消息" }).click();
  assert.ok(await timeline.evaluate(node => node.scrollHeight - node.scrollTop - node.clientHeight < 50));
  await page.reload();
  await page.getByText("后台消息 129", { exact: true }).waitFor();
  const older = page.getByRole("button", { name: "读取较早消息" });
  await older.click();
  await page.getByText("后台消息 0", { exact: true }).waitFor();
  assert.equal(await page.getByText("后台消息 0", { exact: true }).count(), 1);
  active = false;
  activity = { ...activity, phase: "finalizing", turnState: "finished", finishedAt: new Date().toISOString() };
  let finishRetryMessageReceipt;
  holdRetryMessageReceipt = new Promise(resolve => { finishRetryMessageReceipt = resolve; });
  const latestButton = page.getByRole("button", { name: "回到最新消息" });
  try {
    await timeline.evaluate(node => { node.scrollTop = 0; });
    await latestButton.waitFor();
    await say("保留这条消息等下继续");
    assert.ok(await timeline.evaluate(node => node.scrollTop < 50));
  } finally {
    finishRetryMessageReceipt();
  }
  await page.getByRole("button", { name: "正在发送…" }).waitFor({ state: "hidden" });
  assert.ok(await timeline.evaluate(node => node.scrollHeight - node.clientHeight - node.scrollTop < 50), "accepted message was already visible in the feed, but sending did not scroll to the bottom");
  await page.getByRole("status").filter({ hasText: "上一轮未完成，消息已保留" }).waitFor();
  await say("继续处理上一条消息");
  await page.getByText("已恢复上一条消息。", { exact: true }).waitFor();
  await activityCard.getByText("等待执行", { exact: true }).waitFor();
  assert.equal(await activityCard.getByText(/本轮用时|最近动作/).count(), 0, "the queued message inherited activity from the previous turn");
  chatQueued = false;
  active = true;
  activity = { ...activity, finishedAt: undefined, turnState: "running", heartbeatAt: new Date().toISOString() };
  await page.getByText("设置", { exact: true }).click();
  await page.getByRole("button", { name: "关闭试验" }).click();
  await page.getByPlaceholder("发送「立即停止」结束当前执行").waitFor();
  await composer.fill("这条草稿应当保留");
  staleStopAssignment = assignment;
  await activityCard.getByRole("button", { name: "停止", exact: true }).click();
  const stoppingButton = activityCard.getByRole("button", { name: "正在停止…", exact: true });
  await stoppingButton.waitFor({ timeout: 3000 });
  assert.equal(await stoppingButton.isDisabled(), true);
  await page.getByText("立即停止", { exact: true }).waitFor();
  assert.equal(await composer.inputValue(), "这条草稿应当保留");
  await page.getByRole("status").filter({ hasText: "正在停止" }).waitFor();
  staleStopAssignment = undefined;
  active = false;
  activity = { ...activity, turnState: "interrupted", finishedAt: new Date().toISOString() };
  assignment = { ...assignment, state: "stopped", version: assignment.version + 1 };
  await page.getByText("已停止", { exact: true }).waitFor();
  await page.locator(".project-bot-header").getByRole("button", { name: "开启试验" }).click();
  await composer.waitFor();
  active = true;
  activity = { ...activity, turnId: "fixture-next-work", turnState: "running", finishedAt: undefined, heartbeatAt: new Date().toISOString() };
  assignment = { ...assignment, state: "open", version: assignment.version + 1 };
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await activityCard.getByRole("button", { name: "停止", exact: true }).waitFor();
  await referenceTrigger.click();
  await referencePicker.getByRole("checkbox", { name: "修复计算" }).check();
  projectSourceError = "暂时无法读取项目基线";
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await page.getByPlaceholder("发送「立即停止」结束当前执行").waitFor();
  const messageAttemptsBeforeSourceError = uncertainSendIDs.length;
  await composer.fill("检查消息回执");
  assert.ok(await page.getByRole("button", { name: "发送", exact: true }).isDisabled());
  await composer.press("Enter");
  assert.equal(await composer.inputValue(), "检查消息回执");
  projectSourceError = undefined;
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await page.getByRole("button", { name: "引用任务 (1)", exact: true }).waitFor();
  assert.ok(await composer.evaluate(node => document.activeElement === node), "recovering task references took focus away from the draft");
  assert.equal(await composer.inputValue(), "检查消息回执");
  projectSourceError = "暂时无法读取项目基线";
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await page.getByPlaceholder("发送「立即停止」结束当前执行").waitFor();
  staleStopAssignment = assignment;
  await composer.fill("\uFEFF立即停止");
  assert.ok(await page.getByRole("button", { name: "发送", exact: true }).isDisabled());
  await composer.fill("\u0085立刻停止！\u0085");
  assert.ok(await page.getByRole("button", { name: "发送", exact: true }).isEnabled());
  await composer.fill("立即停止");
  await composer.press("Enter");
  await stoppingButton.waitFor({ timeout: 3000 });
  assert.equal(await stoppingButton.isDisabled(), true);
  assert.equal(uncertainSendIDs.length, messageAttemptsBeforeSourceError);
  staleStopAssignment = undefined;
  projectSourceError = undefined;
  active = false;
  activity = { ...activity, turnState: "interrupted", finishedAt: new Date().toISOString() };
  assignment = { ...assignment, state: "stopped", version: assignment.version + 1 };
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await page.getByText("已停止", { exact: true }).waitFor();
  checkExitPending = true;
  assignment = { ...assignment, state: "open", version: assignment.version + 1 };
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await activityCard.getByText("正在确认验证进程是否退出。", { exact: true }).waitFor();
  await activityCard.getByRole("button", { name: "停止", exact: true }).click();
  await page.getByRole("status").filter({ hasText: "等待进程确认" }).waitFor();
  checkExitPending = false;
  assignment = { ...assignment, state: "stopped", version: assignment.version + 1 };
  activity = {
    ...activity, usage: { input_tokens: 1234, output_tokens: 26, cache_read_input_tokens: 410, cache_creation_input_tokens: 0 },
  };
  usage = {
    input_tokens: 2834, output_tokens: 155, cache_read_input_tokens: 835, cache_creation_input_tokens: 40,
    reportedTurns: 2, recordedTurns: 3,
  };
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await page.getByText("已停止", { exact: true }).waitFor();
  await tokenUsage.click();
  for (const label of ["未缓存输入 1,234", "输出 26", "缓存读取 410", "缓存写入 0"]) {
    await activityCard.getByText(label, { exact: true }).waitFor();
  }
  assert.ok(await activityCard.evaluate(node => node.scrollWidth <= node.clientWidth));
  await tokenUsage.click();
  await page.getByText("工作详情", { exact: true }).click();
  const usageSummary = page.getByRole("region", { name: "对话 Token 用量" });
  await usageSummary.getByText("未缓存输入 2,834", { exact: true }).waitFor();
  await usageSummary.getByText("已记录的 3 个回合中，2 个有用量回执。", { exact: true }).waitFor();
  await page.getByText("工作详情", { exact: true }).click();
  await composer.fill("开启新对话");
  await composer.press("Enter");
  await page.waitForURL("**/projects/p/bots/fresh");
  await page.getByText(freshMessage, { exact: true }).waitFor();
  assert.equal(await composer.inputValue(), "");
  await page.getByText("历史对话", { exact: true }).click();
  await page.getByRole("link", { name: assignment.title }).click();
  await page.getByText("工作详情", { exact: true }).click();
  await page.getByRole("button", { name: "查看交付补丁" }).waitFor();
  assert.equal(await composer.inputValue(), "");
  await page.getByRole("link", { name: "主对话" }).click();
  await page.waitForURL("**/projects/p/bots/fresh");
  projectSource = "folder";
  freshConversation = { ...freshConversation, revision: "folder:fixture", version: freshConversation.version + 1 };
  stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
  await page.getByText("本对话使用固定目录快照。", { exact: false }).waitFor();
  await composer.fill("从当前目录开启新对话");
  await composer.press("Enter");
  await page.getByText("Bot 会创建目录快照，修改和测试在独立副本中进行。", { exact: true }).waitFor();
  await page.goto(new URL("/projects/p/bots/a1?resultVersion=1", page.url()).href);
  await page.getByRole("dialog", { name: "第 1 版补丁", exact: true }).waitFor();

  assignment = { ...assignment, state: "paused", version: assignment.version + 1 };
  await page.goto(new URL("/projects/p/bots/a1", page.url()).href);
  const resume = page.getByRole("button", { name: "继续工作" });
  await resume.waitFor();
  const resumed = page.waitForResponse(response => response.url().endsWith("/control") && response.ok());
  await resume.click();
  await resumed;
  await resume.waitFor({ state: "hidden" });

  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(base);
  const botCard = page.locator('[data-project-id="p"]');
  const otherCard = page.locator('[data-project-id="other"]');
  await botCard.getByText("工具不可用", { exact: true }).waitFor();
  await otherCard.getByText("正在执行", { exact: true }).waitFor();
  await page.waitForFunction(() => document.querySelectorAll(".project-card").length === 2);
  const showBotState = async (activity, label) => {
    dashboardBotActivity = activity;
    stateSocket.send(JSON.stringify({ type: "project-bot", projectId: "p" }));
    await botCard.getByText(label, { exact: true }).waitFor({ timeout: 5000 });
  };
  await showBotState("replying", "Bot 回复中");
  const projectReads = dashboardProjectReads;
  dashboardConversationRunning = true;
  await showBotState("working", "Bot 执行中");
  await botCard.getByText("会话执行中 · 项目会话", { exact: true }).waitFor({ timeout: 5000 });
  dashboardConversationRunning = false;
  const bandFits = await botCard.locator(".project-band").evaluate(band => band.scrollWidth <= band.clientWidth);
  assert.equal(bandFits, true);
  await page.getByRole("button", { name: /进行中$/ }).click();
  await botCard.waitFor();
  await otherCard.waitFor();
  await showBotState("stopping", "Bot 停止中");
  await showBotState("checking_exit", "Bot 等待退出");
  await page.getByRole("button", { name: /全部$/ }).click();
  await showBotState(undefined, "工具不可用");
  assert.equal(dashboardProjectReads, projectReads, "Bot status events refetched the project list");
  await page.getByRole("button", { name: /进行中$/ }).click();
  await botCard.waitFor({ state: "hidden" });
  await otherCard.waitFor();
  assert.deepEqual(errors, []);
  console.log("Bot browser verification passed: concurrent chat and work, live activity during history replay and retry, heartbeat recovery, narrow layouts, reduced motion, versioned downloads, immediate stop and a new main conversation");
} finally {
  await browser?.close();
  await server.close();
}
