// Browser behavior of the shared desktop/mobile attachment composer. Uses an
// in-memory filesystem fixture; never invokes a model or touches user projects.
import assert from "node:assert/strict";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer, transformWithEsbuild } from "vite";

const entry = `
import React,{useState} from 'react';import{createRoot}from'react-dom/client';
import{MessageAttachmentPicker}from'/src/features/files/MessageAttachments.tsx';
import{MobileModelSheet}from'/src/features/remote/MobileSessionDock.tsx';
import '/src/features/files/message-attachments.css';
function ModelHarness(){const[effort,setEffort]=useState('Deep'),[busy,setBusy]=useState(false);return <MobileModelSheet models={{models:[],reasoningEffort:effort,reasoningOptions:['low','high'],reasoningCustomAllowed:true}} busy={busy} onClose={()=>{}} onSelect={()=>{}} onReasoning={value=>{setBusy(true);setTimeout(()=>{setEffort(value);setBusy(false)},200)}}/>}
function Harness(){const[files,setFiles]=useState([]),[busy,setBusy]=useState(false),[error,setError]=useState(''),[id,setID]=useState('first');
const request=async(url,init)=>{if(init?.method==='PUT'){const body=JSON.parse(init.body);if(body.path.endsWith('/bad.txt'))throw Error('fixture failed');await new Promise(r=>setTimeout(r,300));}return {isDir:false,size:3,mimeType:'text/plain'}};
return <main style={{padding:20,position:'fixed',bottom:20,left:0,right:0}}><button onClick={()=>{setID('second');setFiles([])}}>Switch</button><output>{error}</output><div data-testid="files">{files.map(f=><p key={f.path}>{f.path}</p>)}</div><MessageAttachmentPicker key={id} projectID="p" mobile={location.search.includes('mobile')} disabled={busy} attachments={files} request={request} onBusy={setBusy} onFail={setError} onRemove={path=>setFiles(old=>old.filter(f=>f.path!==path))} onAdd={added=>setFiles(old=>[...old,...added])}/><button disabled={busy}>Send</button></main>}
createRoot(document.getElementById('root')).render(location.search.includes('model')?<ModelHarness/>:<Harness/>);`;
const server = await createServer({
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  cacheDir: fileURLToPath(new URL("../node_modules/.vite-message-attachments-test", import.meta.url)),
  server: { host: "127.0.0.1", port: 0, hmr: false, ws: false },
  resolve: { alias: [{ find: /^.*\/cloud-url(?:\.ts)?$/, replacement: "\0attachment-cloud" }] },
  plugins: [{
    name: "attachment-browser-fixture",
    resolveId(id) { if (id === "/__attachments.tsx") return "\0attachments.tsx"; if (id === "\0attachment-cloud") return id; },
    async load(id) { if (id === "\0attachment-cloud") return 'export const cloudURL = "";'; if (id === "\0attachments.tsx") return (await transformWithEsbuild(entry, "attachments.tsx", { loader: "tsx", jsx: "automatic" })).code; },
    configureServer(vite) { vite.middlewares.use((req,res,next)=>{
      if (!req.url.startsWith('/attachment-fixture')) return next();
      res.setHeader('Content-Type','text/html; charset=utf-8');
      res.end('<html><head><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__attachments.tsx"></script></body></html>');
    }); },
  }],
});
let browser;
async function verifyMobileConversation(browser, base) {
  const context = await browser.newContext({ viewport: { width: 390, height: 844 }, permissions: ["clipboard-read", "clipboard-write"] });
  const page = await context.newPage();
  const errors = [], sent = [];
  let snapshotRequests = 0, releaseFailure, releaseSnapshot;
  let holdSnapshotRefresh = false;
  const failureGate = new Promise(resolve => { releaseFailure = resolve; });
  const snapshotGate = new Promise(resolve => { releaseSnapshot = resolve; });
  const files = [{ path: "docs/existing.txt", mediaType: "text/plain", size: 7 }];
  const createdAt = new Date().toISOString();
  const messages = [
    { id: "old-file", clientRequestId: "old-file-request", role: "user", content: "", attachments: files, createdAt },
    { id: "old-text", clientRequestId: "old-text-request", role: "user", content: "再试试", attachments: files, createdAt },
  ];
  const conversation = { id: "c1", title: "当前会话", status: "idle", agentId: "codex", isCurrent: true, lastActivityAt: createdAt, messages };
  const otherConversation = { ...conversation, id: "c2", isCurrent: false, status: "running", messages: [] };
  const project = { id: "p1", name: "远程附件回归", runner: "local", environment: "windows", gitBranch: "main", tasks: [], conversations: [conversation, otherConversation], skills: [] };
  page.on("pageerror", error => errors.push(error.message));
  await page.addInitScript(() => {
    localStorage.setItem("milevia.cloud.devices", JSON.stringify([{ token: "fixture-token", instanceId: "pc1", name: "回归电脑" }]));
    localStorage.setItem("milevia.cloud.active", "fixture-token");
    localStorage.setItem("milevia.cloud.token", "fixture-token");
    const fetchOriginal = window.fetch.bind(window);
    window.fetch = (input, init) => {
      const url = input instanceof Request ? input.url : String(input);
      if (!new URL(url, location.href).pathname.endsWith("/v1/stream")) return fetchOriginal(input, init);
      const body = new ReadableStream({
        start(controller) {
          const encoder = new TextEncoder();
          window.sendFixtureEvents = (events) => {
            const frames = events.map((event) => `id: ${event.eventId}\ndata: ${JSON.stringify(event)}\n\n`);
            controller.enqueue(encoder.encode(frames.join("")));
          };
          init?.signal?.addEventListener("abort", () => controller.close(), { once: true });
        },
      });
      return Promise.resolve(new Response(body, { headers: { "Content-Type": "text/event-stream" } }));
    };
  });
  await page.route("**/api/**", route => route.fulfill({ contentType: "application/json", body: "[]" }));
  await page.route("**/v1/**", async route => {
    const request = route.request(), p = new URL(request.url()).pathname;
    let data = [];
    if (p === "/v1/instances") data = [{ instanceId: "pc1", name: "回归电脑", status: "online", lastAgentSequence: 1 }];
    else if (p.endsWith("/snapshot")) {
      snapshotRequests++;
      if (holdSnapshotRefresh) await snapshotGate;
      data = { snapshotRevision: 1, observedAt: createdAt, projects: [project] };
    } else if (p.endsWith("/commands")) {
      sent.push(request.postDataJSON()); data = { commandId: "failed-message", status: "queued" };
    } else if (p === "/v1/commands/failed-message") {
      await failureGate; data = { commandId: "failed-message", status: "failed", result: { error: "回归：文件不可用" } };
    } else if (p.endsWith("/rpc")) {
      const body = request.postDataJSON();
      let value = [];
      if (body.op === "conversation.history") value = { conversation, messages, events: [], activeRunId: null, hasMore: false, hasMoreMessages: false, nextCursor: "" };
      else if (body.op === "conversation.list") value = { items: [conversation], nextCursor: "" };
      else if (body.op === "conversation.usage") value = { context: { model: "" }, session: { taskCount: 0 } };
      else if (body.op === "conversation.checkpoints") value = { checkpoints: [] };
      data = { ok: true, status: 200, data: value };
    }
    await route.fulfill({ contentType: "application/json", body: JSON.stringify(data) });
  });
  try {
    await page.goto(`${base}/mobile`);
    await page.locator(".mobile-project-choice").filter({ hasText: project.name }).click();
    await page.locator(".mobile-message.user").first().waitFor();
    const first = page.locator(".mobile-message.user").first();
    await first.locator(".mobile-message-more").click();
    await first.getByRole("button", { name: "复制这条消息", exact: true }).click();
    assert.equal(await page.evaluate(() => navigator.clipboard.readText()), "@docs/existing.txt", "手机纯附件复制不能是空串");
    await first.getByRole("button", { name: "引用我这条消息到输入框", exact: true }).click();
    assert.equal(await page.locator(".mobile-quote-ref-text").innerText(), "@docs/existing.txt");
    await page.locator(".mobile-quote-ref-remove").click();
    await first.locator(".mobile-message-more").click();
    await first.getByRole("button", { name: "把这条消息的原文填回输入框", exact: true }).click();
    await page.getByRole("button", { name: "移除附件 docs/existing.txt", exact: true }).waitFor();
    await page.getByRole("button", { name: "工具", exact: true }).click();
    await page.getByRole("button", { name: "清空草稿", exact: true }).click();
    await page.getByRole("button", { name: "移除附件 docs/existing.txt", exact: true }).waitFor({ state: "hidden" });
    assert.equal(sent.length, 0, "填回附件或清空草稿不能自动发送");
    await first.locator(".mobile-message-more").click();
    await first.getByRole("button", { name: "把这条消息的原文填回输入框", exact: true }).click();
    await page.getByRole("button", { name: "移除附件 docs/existing.txt", exact: true }).waitFor();
    await page.getByRole("textbox", { name: "输入消息", exact: true }).fill("再试试");
    const before = snapshotRequests;
    const nextSnapshot = page.waitForResponse(response => response.url().includes("/snapshot"));
    await page.getByRole("button", { name: "发送消息", exact: true }).click();
    await page.waitForFunction(() => document.querySelectorAll(".mobile-message.user[data-transient=true]").length === 1);
    await nextSnapshot;
    assert.ok(snapshotRequests > before);
    assert.equal(await page.locator(".mobile-message.user").count(), 3, "旧的同内容同附件历史不能确认新的待发请求");
    assert.equal(sent.length, 1);
    assert.deepEqual(sent[0].payload.attachments, files);
    releaseFailure();
    await page.waitForFunction(() => document.querySelector("textarea[aria-label='输入消息']")?.value === "再试试");
    await page.getByRole("button", { name: "移除附件 docs/existing.txt", exact: true }).waitFor();
    await page.getByText(/消息执行失败/).waitFor();
    assert.equal(await page.locator(".mobile-message.user[data-transient=true]").count(), 0);
    holdSnapshotRefresh = true;
    await page.waitForFunction(() => typeof window.sendFixtureEvents === "function");
    await page.evaluate((createdAt) => window.sendFixtureEvents([
      { eventId: "2", type: "assistant.delta", createdAt, payload: { conversationId: "c1", messageId: "streamed", delta: "同批流式回复" } },
      { eventId: "3", type: "run.completed", createdAt, payload: { conversationId: "c2", status: "completed" } },
    ]), createdAt);
    await page.getByText("同批流式回复", { exact: true }).waitFor();
    assert.deepEqual(errors, []);
    console.log("PASS MobileRemotePage: attachment round trip, failure restores draft, terminal event preserves another conversation's same-batch delta");
  } finally { releaseFailure(); releaseSnapshot(); await context.close(); }
}
// ── 桌面附件入口（「内联胶囊」方案）：粘贴文件 / 拖拽文件 / 粘贴工作区路径 ──
async function pasteFiles(page, files) {
  await page.evaluate((list) => {
    const dt = new DataTransfer();
    for (const item of list) dt.items.add(new File([item.buffer], item.name, { type: item.mimeType }));
    document.querySelector(".composer-edit").dispatchEvent(new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true }));
  }, files);
}
async function pasteText(page, text) {
  await page.evaluate((value) => {
    const dt = new DataTransfer();
    dt.setData("text/plain", value);
    document.querySelector(".composer-edit").dispatchEvent(new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true }));
  }, text);
}
async function dragFilesToComposer(page, files) {
  const dt = await page.evaluateHandle((list) => {
    const transfer = new DataTransfer();
    for (const item of list) transfer.items.add(new File([item.buffer], item.name, { type: item.mimeType }));
    return transfer;
  }, files);
  const card = page.locator(".composer-card");
  await card.dispatchEvent("dragenter", { dataTransfer: dt });
  await card.dispatchEvent("dragover", { dataTransfer: dt });
}
// 草稿口径：按 serializeComposer 同规则读取编辑器文本（胶囊贡献空串）——
// 探针自己实现一遍最小序列化，避免为测试暴露生产函数。
async function composerDraft(page) {
  return page.evaluate(() => {
    const serialize = (node) => Array.from(node.childNodes).map((child) => {
      if (child.nodeType === Node.TEXT_NODE) return child.textContent ?? "";
      if (child.classList?.contains("att-pill")) return "";
      if (child.tagName === "BR") return "\n";
      if (child.tagName === "DIV" || child.tagName === "P") return serialize(child) + "\n";
      return serialize(child);
    }).join("");
    return serialize(document.querySelector(".composer-edit")).replace(/\n+$/, "");
  });
}
async function verifyConversationPage(browser, base) {
  const page = await browser.newPage({ viewport: { width: 1280, height: 900 } });
  const errors = [], fileRequests = [], discoveryRequests = [], sent = [];
  let activeWorkspace = "workspace-1";
  let activeRunId = null;
  let reasoningEffort = "Deep";
  const reasoningRequests = [];
  const conversation = { id: "attachment-conversation", projectId: "p", title: "附件回归", status: "idle", agentId: "claude-code", permissionMode: "approval_required", isCurrent: true, createdAt: "2026-11-06T00:00:00Z" };
  const messages = [{ id: "initial", role: "user", content: "附件测试已就绪", createdAt: conversation.createdAt }];
  page.on("pageerror", error => errors.push(error.message));
  await page.routeWebSocket(/\/ws\//, socket => socket.close());
  await page.route("**/api/**", async route => {
    const request = route.request(), url = new URL(request.url()), p = url.pathname;
    let data = [], status = 200;
    if (p === "/api/projects/p") data = { id: "p", name: "附件回归", fullPath: "fixture", pathDisplay: "fixture", runner: "local", environment: "windows", localRunner: true, claudeReady: true, agentReady: true };
    else if (p === "/api/projects/p/conversations") data = request.method() === "GET" ? { items: [conversation], nextCursor: "" } : conversation;
    else if (p === "/api/conversations/attachment-conversation/activate") data = conversation;
    else if (p === "/api/conversations/attachment-conversation") data = { conversation, messages, events: [], activeRunId, hasMore: false, hasMoreMessages: false, nextCursor: "" };
    else if (p === "/api/conversations/attachment-conversation/messages") {
      const body = request.postDataJSON(); sent.push(body);
      activeRunId = `fixture-run-${sent.length}`;
      const message = { id: `sent-${sent.length}`, runId: activeRunId, conversationId: conversation.id, role: "user", content: body.content, attachments: body.attachments, createdAt: conversation.createdAt };
      messages.push(message); data = { message, runId: activeRunId }; status = 202;
    } else if (/\/api\/runs\/fixture-run-\d+\/stop/.test(p)) {
      activeRunId = null; data = { status: "stopped" };
    } else if (p.includes("/fs/")) {
      fileRequests.push({ path: p, conversationID: url.searchParams.get("conversationId") });
      if (p.endsWith("/stat") && url.searchParams.get("path")?.includes("missing")) {
        // 「查无此文件」的 stat：路径识别必须回落为普通文本粘贴，不能吞掉用户的粘贴。
        status = 404; data = { error: "fixture: 文件不存在" };
      } else if (p.endsWith("/raw") && url.searchParams.get("path")?.endsWith("good.png")) {
        // 悬浮缩略图的字节来源：1×1 PNG，验证胶囊浮层真的取到了图。
        await route.fulfill({ contentType: "image/png", body: Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==", "base64") });
        return;
      } else {
        data = p.endsWith("/stat") ? { isDir: false, size: 7, mimeType: "text/plain" } : {};
      }
    } else if (p.endsWith("/skills") || p.endsWith("/plugins")) {
      discoveryRequests.push(url.searchParams.get("conversationId"));
      data = p.endsWith("/plugins") ? { plugins: [], note: "fixture" } : [];
    } else if (p.includes("/workspaces/") && p.endsWith("/activate")) { activeWorkspace = p.split("/").at(-2); data = {}; }
    else if (p.endsWith("/workspaces")) data = {
      items: ["workspace-1", "workspace-2"].map((id, i) => ({ id, conversationId: conversation.id, mode: i ? "isolated_worktree" : "project_shared", state: "ready", active: activeWorkspace === id, generation: i + 1, branch: i ? "milevia/conversation-fixture-2" : "main", canRemove: false, removeReason: i ? "工作区有未提交改动，请先提交或放弃改动" : "" })),
      capabilities: { canCreateIsolated: true },
    };
    else if (p.endsWith("/usage")) data = { context: { model: "" }, session: { taskCount: 0 } };
    else if (p.endsWith("/checkpoints")) data = { checkpoints: [] };
    else if (p.endsWith("/activity")) data = { conversations: [], missingConversationIds: [] };
    else if (p.endsWith("/commands")) data = { commands: [], authoritative: false, customAllowed: true };
    else if (p.endsWith("/models")) data = { models: [], reasoningOptions: ["low", "high"], reasoningCustomAllowed: true, reasoningEffort };
    else if (p.endsWith("/reasoning-effort")) {
      const body = request.postDataJSON(); reasoningRequests.push(body.reasoningEffort);
      await new Promise(resolve => setTimeout(resolve, 200));
      reasoningEffort = body.reasoningEffort; data = { reasoningEffort };
    }
    else if (/\/(shortcuts|input-history|tasks|statuses)(\/|$)/.test(p)) data = [];
    else { status = 404; data = { error: "未模拟的辅助接口" }; }
    await route.fulfill({ status, contentType: "application/json", body: JSON.stringify(data) });
  });
  try {
    await page.goto(`${base}/projects/p/conversations/${conversation.id}`);
    await page.locator(".message.user").filter({ hasText: "附件测试已就绪" }).waitFor();
    // ① 粘贴不存在的路径：stat 不到 → 回落为普通文本粘贴（不吞内容、不冒胶囊）。
    //    放在空编辑器上测——后面 fill("") 清正文时，Ctrl+A+Delete 语义本就连引用一起清。
    await pasteText(page, "docs/missing-report.docx");
    await page.getByRole("button", { name: "移除附件 docs/missing-report.docx", exact: true }).waitFor({ state: "hidden" });
    // ② 粘贴普通句子（不像路径）：原样进文本，不冒胶囊。
    await pasteText(page, "普通粘贴这一句话");
    await page.getByRole("button", { name: /移除附件 .*普通粘贴这一句话/ }).waitFor({ state: "hidden" });
    await page.locator(".composer-edit").fill("");
    // ③ 粘贴文件 → 上传 → 内联胶囊出现在编辑器里。
    await pasteFiles(page, [{ name: "uploaded.txt", mimeType: "text/plain", buffer: Buffer.from("fixture") }]);
    await page.getByRole("button", { name: /移除附件 .*uploaded.txt/ }).waitFor();
    // ④ 工作区切换 → 附件按工作区隔离，胶囊随之隐藏。
    await page.getByRole("combobox", { name: "会话工作区", exact: true }).selectOption("workspace-2");
    await page.getByRole("button", { name: /移除附件 .*uploaded.txt/ }).waitFor({ state: "hidden" });
    assert.equal(sent.length, 0, "切换工作区不能自动发送旧附件");
    // ⑤ 重新粘贴文件（文本 + 图片）+ 粘贴工作区路径（从文件树复制的那种）→ 三颗胶囊。
    await pasteFiles(page, [
      { name: "uploaded.txt", mimeType: "text/plain", buffer: Buffer.from("fixture") },
      { name: "good.png", mimeType: "image/png", buffer: Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==", "base64") },
    ]);
    await page.getByRole("button", { name: /移除附件 .*uploaded.txt/ }).waitFor();
    await pasteText(page, "docs/existing.txt");
    await page.getByRole("button", { name: "移除附件 docs/existing.txt", exact: true }).waitFor();
    // ⑤a 悬浮预览：文本胶囊给元信息；图片胶囊真的取到缩略图（web 端 apiURL 直连 fixture）。
    const textPill = page.locator(".att-pill").filter({ hasText: "uploaded.txt" });
    await textPill.hover();
    await page.locator(".att-pop").waitFor();
    assert.match(await page.locator(".att-pop").innerText(), /类型：text\/plain/);
    assert.equal(await page.locator(".att-pop img").count(), 0);
    await page.mouse.move(8, 8);
    await page.locator(".att-pop").waitFor({ state: "hidden" });
    const imagePill = page.locator(".att-pill").filter({ hasText: "good.png" });
    await imagePill.hover();
    await page.locator(".att-pop img").waitFor();
    assert.equal(await page.locator(".att-pop img").getAttribute("alt"), "good.png");
    await page.mouse.move(8, 8);
    await page.locator(".att-pop").waitFor({ state: "hidden" });
    // ④ 拖拽文件 → 绿框浮层亮起 → 松手上传 → 胶囊；再点 × 撤引用（× 是唯一移除入口）。
    await dragFilesToComposer(page, [{ name: "dropped.txt", mimeType: "text/plain", buffer: Buffer.from("drop") }]);
    await page.locator(".composer-att-overlay").waitFor({ state: "visible" });
    await page.locator(".composer-card").dispatchEvent("drop", { dataTransfer: await page.evaluateHandle(() => {
      const dt = new DataTransfer();
      dt.items.add(new File(["drop"], "dropped.txt", { type: "text/plain" }));
      return dt;
    }) });
    await page.locator(".composer-att-overlay").waitFor({ state: "hidden" });
    const droppedPill = page.getByRole("button", { name: /移除附件 .*dropped.txt/ });
    await droppedPill.waitFor();
    await droppedPill.click();
    await droppedPill.waitFor({ state: "hidden" });
    // ⑥ 粘贴普通句子（不像路径）已在开头空编辑器上测过；此处直接进入预约发送流程。
    // Freeze browser timers so a new draft can be composed before the 400 ms
    // scheduled-send delay, independently of the speed of this machine.
    await page.clock.install({ time: new Date("2026-11-06T00:00:00Z") });
    await page.clock.pauseAt(new Date("2026-11-06T00:00:01Z"));
    await page.getByRole("button", { name: "发送方式", exact: true }).click();
    await page.getByRole("menuitem", { name: /预约发送/ }).click();
    await page.locator(".composer-pending").waitFor();
    await pasteText(page, "docs/new-draft.txt");
    await page.getByRole("button", { name: "移除附件 docs/new-draft.txt", exact: true }).waitFor();
    await page.locator(".composer-edit").fill("later draft");
    await page.clock.runFor(500);
    await page.waitForFunction(() => document.querySelectorAll(".message.user").length === 2);
    assert.equal(sent.length, 1);
    assert.equal(sent[0].content, "");
    assert.equal(sent[0].attachments.length, 3);
    assert.equal(await composerDraft(page), "later draft", "预约发送不能清掉后来写的正文");
    await page.getByRole("button", { name: "移除附件 docs/new-draft.txt", exact: true }).waitFor();
    await page.locator(".composer-stop").click();
    await page.getByRole("button", { name: "移除附件 docs/existing.txt", exact: true }).waitFor();
    await page.getByRole("button", { name: /移除附件 .*uploaded.txt/ }).waitFor();
    await page.getByRole("button", { name: "移除附件 docs/new-draft.txt", exact: true }).waitFor();
    assert.equal(await composerDraft(page), "later draft", "停止纯附件消息应合并恢复附件并保留新正文");
    await page.getByRole("button", { name: "发送方式", exact: true }).click();
    await page.getByRole("menuitem", { name: /预约发送/ }).click();
    await page.locator(".composer-edit").fill("newer draft");
    await page.locator(".composer-pending-cancel").click();
    assert.equal(await composerDraft(page), "newer draft\nlater draft");
    await page.getByRole("button", { name: "移除附件 docs/existing.txt", exact: true }).waitFor();
    await page.getByRole("button", { name: "移除附件 docs/new-draft.txt", exact: true }).click();
    await page.locator(".composer-model-trigger").click();
    const effortSelect = page.locator(".model-menu-effort select");
    await effortSelect.waitFor();
    assert.equal(await effortSelect.inputValue(), "Deep", "自定义推理强度不能显示成默认值");
    await page.locator("#composer-custom-variant").fill("Deeper");
    await page.locator("#composer-custom-variant").locator("..").getByRole("button", { name: "使用", exact: true }).click();
    assert.equal(await effortSelect.isDisabled(), true, "推理强度切换请求期间必须禁用重复操作");
    await page.waitForFunction(() => document.querySelector(".model-menu-effort select")?.value === "Deeper");
    assert.deepEqual(reasoningRequests, ["Deeper"]);
    await page.getByRole("button", { name: "关闭", exact: true }).click();
    // 保留正文直接发送（fill("") 的 Ctrl+A+Delete 语义会连引用一起清掉，是胶囊方案的预期行为）：
    // 断言点在「胶囊里的附件随消息一起发出」。
    await page.locator(".composer-send").click();
    await page.waitForFunction(() => document.querySelectorAll(".message.user").length === 2);
    assert.equal(sent.length, 2);
    assert.equal(sent[1].content, "newer draft\nlater draft");
    assert.equal(sent[1].attachments.length, 3);
    assert.ok(sent[1].attachments.some(file => file.path === "docs/existing.txt"));
    assert.ok(fileRequests.some(item => item.path.endsWith("/write")));
    assert.ok(fileRequests.every(item => item.conversationID === conversation.id), JSON.stringify(fileRequests));
    assert.ok(discoveryRequests.includes(conversation.id));
    assert.deepEqual(errors, []);
    await page.screenshot({ path: path.join(os.tmpdir(), "milevia-conversation-attachments.png") });
    console.log("PASS ConversationPage: paste-file upload, workspace scoping, paste-path reference (stat-gated, fallback keeps text), drag-drop overlay, pill removal, attachment-only POST/history, scheduled send preserves newer draft, cancellation merges draft, stop restores attachment-only draft, custom reasoning display and busy state");
  } finally { await page.close(); }
}
try {
  await server.listen();
  browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined });
  for (const mobile of [false,true]) {
    const page = await browser.newPage({ viewport: mobile ? {width:390,height:844} : {width:1280,height:900} });
    const errors=[];page.on('pageerror',error=>errors.push(error.message));
    if (mobile) await page.addInitScript(() => {
      // Reproduce the crypto capability exposed by a LAN HTTP page.
      Object.defineProperty(globalThis.crypto, "randomUUID", { configurable: true, value: undefined });
    });
    await page.goto(`http://127.0.0.1:${server.httpServer.address().port}/attachment-fixture${mobile?'?mobile':''}`);
    if (!mobile) {
      // 桌面端组件不再渲染任何入口 UI（回形针 + 锚定弹窗已整体删除）：
      // 桌面入口全部长在输入框上，行为回归在 verifyConversationPage 里以真实页面覆盖。
      await page.waitForTimeout(300);
      assert.equal(await page.getByRole('button',{name:'添加附件'}).count(), 0);
      assert.equal(await page.locator('.message-attachment-picker').count(), 0);
      assert.deepEqual(errors,[]);
      console.log('PASS desktop: picker renders no entry UI (inline-pill scheme; composer owns the entries)');
      await page.close();
      continue;
    }
    await page.getByRole('button',{name:'添加附件',exact:true}).click();
    // mobile 是底部动作面板（dialog，复用 .mobile-sheet 骨架）。
    const panel = page.getByRole('dialog',{name:'添加附件'});
    await panel.waitFor();
    const box=await panel.boundingBox();assert.ok(box.x>=0&&box.x+box.width<=390);
    // mobile 有两个 file input（「照片」accept=image/*、「文件」不限类型），取「文件」那个；
    // 两个 input 挂在 picker 根节点上（在 backdrop 外，面板关着也能 setInputFiles）。
    const fileInput = page.locator('.message-attachment-picker input[type=file]').last();
    await fileInput.setInputFiles([
      {name:'bad.txt',mimeType:'text/plain',buffer:Buffer.from('bad')},
      {name:'good.png',mimeType:'image/png',buffer:Buffer.from('good')},
    ]);
    await page.waitForFunction(()=>document.querySelector('button:last-child')?.disabled===true);
    await page.getByTestId('files').getByText(/good.png/).waitFor();
    assert.match(await page.getByTestId('files').textContent(), /\.milevia-attachments\/upload-[a-z0-9-]+\/good\.png/);
    assert.match(await page.locator('output').textContent(),/bad.txt/);
    assert.equal(await page.getByTestId('files').getByText(/bad.txt/).count(),0);
    // 上传成功后面板自动收起，重新打开；面板里应有已选胶囊（可移除）与配额条。
    await page.getByRole('button',{name:'添加附件',exact:true}).click();
    await page.getByText(/已选 1 \/ 8 · 共/).waitFor();
    // chip 的 aria-label 用完整存储路径（.milevia-attachments/upload-…/good.png），所以按后缀匹配。
    await page.getByRole('button',{name:/移除附件 .*good\.png$/}).click();
    await page.getByText(/已选 0 \/ 8 · 共/).waitFor();
    // 行的可访问名是「标题+说明」拼接，用标题锚定正则；「工作区路径」子串会撞上「文件」行的说明。
    await page.getByRole('button',{name:/^工作区路径引用/}).click();
    await page.getByRole('textbox',{name:'附件路径'}).fill('docs/existing.txt');
    await page.getByRole('button',{name:'引用',exact:true}).click();
    await page.getByTestId('files').getByText('docs/existing.txt').waitFor();
    const screenshot=path.join(os.tmpdir(),'milevia-attachments-mobile.png');
    await page.screenshot({path:screenshot});
    await fileInput.setInputFiles({name:'late.txt',mimeType:'text/plain',buffer:Buffer.from('late')});
    await page.getByRole('button',{name:'Switch',exact:true}).click();
    await page.waitForTimeout(500);
    assert.equal(await page.getByTestId('files').textContent(),'');
    assert.deepEqual(errors,[]);
    console.log(`PASS mobile: partial upload, busy send, path reference, conversation switch; ${screenshot}`);
    await page.close();
  }
  const modelPage = await browser.newPage({ viewport: { width: 390, height: 844 } });
  const modelErrors = [];
  modelPage.on("pageerror", (error) => modelErrors.push(error.message));
  modelPage.on("console", (message) => { if (message.type() === "error") modelErrors.push(`console: ${message.text()}`); });
  try {
    await modelPage.goto(`http://127.0.0.1:${server.httpServer.address().port}/attachment-fixture?model`);
    // 模型面板的推理强度是分段按钮（radiogroup），旧 select 已被工作区的改版替换。
    const group = modelPage.getByRole("radiogroup", { name: "推理强度" });
    await group.waitFor();
    assert.deepEqual(modelErrors, []);
    assert.equal(await group.locator("button[aria-checked=true]").innerText(), "Deep", "自定义推理强度不能显示成默认值");
    const variantInput = modelPage.getByRole("textbox", { name: /自定义 variant/ });
    await variantInput.fill("Deeper");
    await variantInput.locator("../..").getByRole("button", { name: "使用", exact: true }).click();
    // 推理请求往返期间（fixture 延迟 200ms）档位必须禁用重复操作。
    assert.equal(await group.locator("button[disabled]").count() > 0, true, "推理强度切换请求期间必须禁用重复操作");
    await modelPage.waitForFunction(() => document.querySelector(".mobile-model-reasoning")?.textContent?.includes("Deeper"));
    console.log("PASS mobile model sheet: custom reasoning remains selected after applying a variant");
  } catch (cause) {
    console.error("model page errors:", JSON.stringify(modelErrors, null, 2));
    try {
      const body = await modelPage.evaluate(() => document.body.innerHTML);
      console.error("model page body (first 1500):", body.slice(0, 1500));
    } catch {}
    throw cause;
  } finally { await modelPage.close(); }
  await verifyConversationPage(browser, `http://127.0.0.1:${server.httpServer.address().port}`);
  await verifyMobileConversation(browser, `http://127.0.0.1:${server.httpServer.address().port}`);
} finally { await browser?.close();await server.close(); }
