import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { createServer } from "vite";

const desktops = [
  { token: "fixture-token-1", instanceId: "pc1", name: "测试电脑一" },
  { token: "fixture-token-2", instanceId: "pc2", name: "测试电脑二" },
];

async function verifyPendingConversation(browser, base, scenario) {
  const page = await browser.newPage({ viewport: { width: 390, height: 844 }, serviceWorkers: "block" });
  page.setDefaultTimeout(12_000);
  const result = Promise.withResolvers();
  const lateResult = Promise.withResolvers();
  const messageReceipt = Promise.withResolvers();
  const firstSend = Promise.withResolvers();
  const firstObserved = Promise.withResolvers();
  const rejectedMessages = [Promise.withResolvers(), Promise.withResolvers()];
  const errors = [], messages = [];
  const createdAt = new Date().toISOString();
  const skill = { name: "回归技能", description: "保留引用", agent: "codex", env: "windows", source: "project" };
  const project = { id: "p1", name: "待建会话回归", runner: "local", environment: "windows", gitBranch: "main",
    tasks: [], skills: [skill], conversations: [], agentProbeOk: true, agentStatuses: [{ id: "codex", status: "ready" }] };
  const rejectedAway = scenario === "send-rejected-away";
  const rejectedInProjectList = scenario === "send-rejected-in-project-list";
  const directRejectedInProjectList = scenario === "direct-send-rejected-in-project-list";
  const directRejectionWithPending = scenario === "direct-rejection-with-pending";
  const directRejectionWithDraft = scenario === "direct-rejection-with-draft";
  const scheduledSend = scenario === "scheduled-send";
  const scheduledSwitch = scenario === "scheduled-send-switch-device";
  const receiptUnknown = scenario === "accepted-message-receipt-unknown";
  const retryTwoUnconfirmed = scenario === "retry-two-unconfirmed-messages";
  const lateLossAfterSwitch = scenario === "retry-late-unconfirmed-message-after-switch";
  const retryAfterSwitch = scenario === "retry-unconfirmed-message-after-switch" || lateLossAfterSwitch;
  const creationRejectedAway = scenario === "create-rejected-away";
  const creationDelayedAway = scenario === "create-delayed-away";
  const rejectInReverse = scenario === "queued-rejections-reverse";
  const editBetweenRejections = scenario === "queued-rejections-after-edit";
  const rejectTwoQueued = scenario === "queued-rejections" || rejectInReverse || editBetweenRejections;
  const rejectMessage = scenario === "send-rejected" || rejectedAway || rejectedInProjectList || directRejectedInProjectList ||
    directRejectionWithPending || directRejectionWithDraft || rejectTwoQueued;
  const otherProject = { ...project, id: "p2", name: "同一电脑的另一个项目", conversations: [
    { id: "other-conversation", title: "另一个项目的会话", agentId: "codex", status: "idle", isCurrent: true, lastActivityAt: createdAt, messages: [] },
  ] };
  let creationCount = 0;
  let creationChecks = 0;
  let revision = 1;
  let secondDesktopStatus = "idle";
  page.on("pageerror", (error) => errors.push(error.message));
  await page.addInitScript((devices) => {
    localStorage.setItem("milevia.cloud.devices", JSON.stringify(devices));
    localStorage.setItem("milevia.cloud.active", devices[0].token);
    localStorage.setItem("milevia.cloud.token", devices[0].token);
    const fetchOriginal = window.fetch.bind(window);
    let sequence = 0;
    window.fetch = (input, init) => {
      const url = new URL(input instanceof Request ? input.url : String(input), location.href);
      if (url.pathname !== "/v1/stream") return fetchOriginal(input, init);
      const body = new ReadableStream({ start(controller) {
        window.fixtureEvent = (event) => controller.enqueue(new TextEncoder().encode(`id: ${++sequence}\ndata: ${JSON.stringify(event)}\n\n`));
        init?.signal?.addEventListener("abort", () => controller.close(), { once: true });
      } });
      return Promise.resolve(new Response(body, { headers: { "Content-Type": "text/event-stream" } }));
    };
  }, desktops);
  await page.route("**/api/**", (route) => route.fulfill({ json: [] }));
  await page.route("**/v1/**", async (route) => {
    const request = route.request();
    const pathname = new URL(request.url()).pathname;
    const device = desktops.find(({ token }) => request.headers().authorization === `Bearer ${token}`) ?? desktops[0];
    if (pathname === "/v1/instances") return route.fulfill({ json: [{ ...device, status: "online", lastAgentSequence: 1 }] });
    if (pathname.endsWith("/overview")) return route.fulfill({ json: { lastAgentSequence: 1 } });
    if (pathname.endsWith("/snapshot")) return route.fulfill({ json: {
      snapshotRevision: revision, observedAt: createdAt,
      projects: device.instanceId === "pc1" ? (rejectedAway || creationRejectedAway || creationDelayedAway ? [project, otherProject] : [project])
        : [{ ...project, name: "另一台电脑的项目",
          conversations: scheduledSwitch || retryAfterSwitch ? [{ ...project.conversations[0], status: secondDesktopStatus }] : [] }],
    } });
    if (pathname.endsWith("/commands") && request.method() === "POST") {
      const command = request.postDataJSON();
      if (command.type === "conversation.create") return route.fulfill({ json: { commandId: `create-${++creationCount}`, status: "queued" } });
      assert.equal(command.type, "conversation.message");
      messages.push({ ...command.payload, key: request.headers()["idempotency-key"], instance: pathname.split("/")[3] });
      const count = messages.length;
      if (count === 1) {
        firstObserved.resolve();
        await firstSend.promise;
      }
      if ((retryTwoUnconfirmed && count <= 2) || (retryAfterSwitch && count === 1)) return route.abort("failed");
      return route.fulfill({ json: { commandId: `message-${count}`, status: "queued" } });
    }
    if (pathname === "/v1/commands/create-1") {
      const state = await (creationDelayedAway && ++creationChecks > 1 ? lateResult.promise : result.promise);
      return route.fulfill({ json: { commandId: "create-1", ...state } }).catch(() => {});
    }
    if (pathname === "/v1/commands/create-2") return route.fulfill({ json: { commandId: "create-2", status: "queued" } });
    if ((pathname === "/v1/commands/message-1" && receiptUnknown) || (pathname === "/v1/commands/message-2" && directRejectionWithPending)) {
      return route.fulfill({ json: { commandId: pathname.split("/").at(-1), ...await messageReceipt.promise } }).catch(() => {});
    }
    const rejectedIndex = ["/v1/commands/message-1", "/v1/commands/message-2"].indexOf(pathname);
    if (rejectTwoQueued && rejectedIndex >= 0) {
      await rejectedMessages[rejectedIndex].promise;
      return route.fulfill({ json: { commandId: `message-${rejectedIndex + 1}`, status: "failed",
        result: { error: rejectedIndex === 0 ? "第一条执行失败" : "第二条执行失败" } } });
    }
    if (pathname === "/v1/commands/message-1" && rejectMessage) return route.fulfill({ json: {
      commandId: "message-1", status: "failed", result: { error: "第一条执行失败" },
    } });
    if (pathname.startsWith("/v1/commands/message-")) return route.fulfill({ json: {
      commandId: pathname.split("/").at(-1), status: "completed", result: {},
    } });
    if (pathname.endsWith("/rpc")) return route.fulfill({ json: { ok: true, status: 200, data: [] } });
    return route.fulfill({ json: [] });
  });

  const input = page.getByRole("textbox", { name: "输入消息" });
  const send = page.getByRole("button", { name: "发送消息", exact: true });
  const messagesInView = page.locator(".mobile-message.user");
  async function switchDesktop(device = desktops[1], projectName = "另一台电脑的项目") {
    await page.getByRole("button", { name: "返回项目", exact: true }).click();
    await page.locator(".mobile-device-switch").click();
    await page.locator(".mobile-device-row-main").filter({ hasText: device.name }).click();
    const otherProject = page.locator(".mobile-project-choice").filter({ hasText: projectName });
    await otherProject.waitFor();
    return otherProject;
  }
  async function verifyReturnToSameConversation(expectedDraft, expectedMessageCount) {
    const notice = page.getByText(/第一条执行失败/);
    const leaked = await notice.waitFor({ timeout: 1200 })
      .then(() => true, (error) => { if (error.name !== "TimeoutError") throw error; return false; });
    assert.equal(leaked, false, "项目列表不能展示上一个会话的发送失败");
    await page.locator(".mobile-project-choice").filter({ hasText: project.name }).click();
    await notice.waitFor();
    assert.equal(await input.inputValue(), expectedDraft);
    if (rejectedInProjectList) assert.equal(await page.getByRole("button", { name: `移除技能 ${skill.name}` }).count(), 1);
    assert.equal(messages.length, expectedMessageCount);
    await page.getByRole("button", { name: "返回项目", exact: true }).click();
    await notice.waitFor({ state: "hidden" });
  }
  try {
    if (scenario === "switch-during-direct-send" || directRejectedInProjectList || scheduledSend || scheduledSwitch || receiptUnknown || retryTwoUnconfirmed ||
      directRejectionWithPending || directRejectionWithDraft || retryAfterSwitch) {
      project.conversations = [{ id: "existing-conversation", title: "已有会话", agentId: "codex", status: scheduledSend || scheduledSwitch ? "running" : "idle",
        isCurrent: true, lastActivityAt: createdAt, messages: [] }];
    }
    await page.goto(`${base}/mobile`);
    await page.locator(".mobile-project-choice").filter({ hasText: project.name }).click();
    if (retryAfterSwitch) {
      const content = "切换电脑前没有收到回执";
      if (!lateLossAfterSwitch) firstSend.resolve();
      const lost = page.waitForEvent("requestfailed", (request) => request.postDataJSON()?.payload?.content === content);
      await input.fill(content);
      await send.click();
      await firstObserved.promise;
      if (!lateLossAfterSwitch) {
        await lost;
        await page.getByText(/提交结果暂时无法确认/).waitFor();
      }

      const other = await switchDesktop();
      await other.click();
      if (lateLossAfterSwitch) {
        firstSend.resolve();
        await lost;
      }
      const acceptedByOther = page.waitForResponse((response) => response.request().postDataJSON()?.payload?.content === content);
      await input.fill(content);
      await send.click();
      await acceptedByOther;
      assert.equal(messages[1].instance, "pc2");
      assert.notEqual(messages[1].key, messages[0].key, "另一台电脑的同文消息应独立发送");
      assert.equal(await page.getByText(/提交结果暂时无法确认/).count(), 0);

      const originalProject = await switchDesktop(desktops[0], project.name);
      await originalProject.click();
      const retried = page.waitForResponse((response) => response.request().postDataJSON()?.payload?.content === content);
      await input.fill(content);
      await send.click();
      await retried;
      assert.deepEqual(messages.map(({ instance }) => instance), ["pc1", "pc2", "pc1"]);
      assert.equal(messages[2].key, messages[0].key, "切回原电脑后原样重试应沿用原请求 ID");
      assert.ok(messages.every(({ key, clientRequestId }) => key && key === clientRequestId));
      assert.deepEqual(errors, []);
      console.log(`通过移动消息投递回归 ${scenario}`);
      return;
    }
    if (retryTwoUnconfirmed) {
      const contents = ["第一条没有提交回执", "第二条没有提交回执"];
      firstSend.resolve();
      for (const content of contents) {
        const failed = page.waitForEvent("requestfailed", (request) => request.postDataJSON()?.payload?.content === content);
        await input.fill(content);
        await send.click();
        await failed;
        await page.getByText(/提交结果暂时无法确认/).waitFor();
        await page.waitForFunction((value) => document.querySelector('textarea[aria-label="输入消息"]')?.value === value, content);
      }
      assert.equal(messages.length, 2);
      for (const content of contents) {
        const accepted = page.waitForResponse((response) => response.request().postDataJSON()?.payload?.content === content);
        await input.fill(content);
        await send.click();
        await accepted;
      }
      assert.deepEqual(messages.map(({ content }) => content), [...contents, ...contents]);
      assert.notEqual(messages[0].key, messages[1].key);
      assert.deepEqual(messages.slice(2).map(({ key }) => key), messages.slice(0, 2).map(({ key }) => key),
        "同一会话的两条消息都应保留各自的原请求 ID");
      const newSend = page.waitForResponse((response) => response.request().postDataJSON()?.payload?.content === contents[0]);
      await input.fill(contents[0]);
      await send.click();
      await newSend;
      assert.equal(messages.length, 5);
      assert.notEqual(messages[4].key, messages[0].key, "成功取得受理回执后，同文新消息应使用新请求 ID");
      assert.ok(messages.every(({ key, clientRequestId }) => key && key === clientRequestId));
      assert.deepEqual(errors, []);
      console.log(`通过移动消息投递回归 ${scenario}`);
      return;
    }
    if (scheduledSwitch) {
      const text = "只发给第一台电脑的预约";
      await input.fill(text);
      await page.getByRole("button", { name: "预约", exact: true }).click();
      const leaked = page.waitForRequest((request) => request.postDataJSON()?.payload?.content === text, { timeout: 2500 })
        .then((request) => new URL(request.url()).pathname, (error) => { if (error.name !== "TimeoutError") throw error; return null; });
      const nextProject = await switchDesktop();
      await nextProject.click();
      await input.waitFor();
      assert.equal(await leaked, null, "第二台电脑不能触发第一台电脑的预约，即使会话 ID 相同");
      assert.equal(messages.length, 0);

      const otherText = "第二台电脑自己的预约";
      await page.waitForFunction(() => typeof window.fixtureEvent === "function");
      secondDesktopStatus = "running";
      revision++;
      await page.evaluate(() => window.fixtureEvent({ eventId: "second-desktop-running", type: "fixture.snapshot", payload: {} }));
      await input.fill(otherText);
      await page.getByRole("button", { name: "预约", exact: true }).click();
      const otherRequest = page.waitForRequest((request) => request.postDataJSON()?.payload?.content === otherText);
      const otherResponse = page.waitForResponse((response) => response.request().postDataJSON()?.payload?.content === otherText);
      secondDesktopStatus = "idle";
      revision++;
      await page.evaluate(() => window.fixtureEvent({ eventId: "second-desktop-idle", type: "fixture.snapshot", payload: {} }));
      const secondDesktopRequest = await otherRequest;
      assert.equal(new URL(secondDesktopRequest.url()).pathname, "/v1/instances/pc2/commands");
      assert.equal(secondDesktopRequest.headers().authorization, `Bearer ${desktops[1].token}`);
      await firstObserved.promise;
      firstSend.resolve();
      await otherResponse;

      const originalRequest = page.waitForRequest((request) => request.postDataJSON()?.payload?.content === text);
      const originalResponse = page.waitForResponse((response) => response.request().postDataJSON()?.payload?.content === text);
      revision++;
      project.conversations = [{ ...project.conversations[0], status: "idle" }];
      const originalProject = await switchDesktop(desktops[0], project.name);
      await originalProject.click();
      const request = await originalRequest;
      assert.equal(new URL(request.url()).pathname, "/v1/instances/pc1/commands");
      assert.equal(request.headers().authorization, `Bearer ${desktops[0].token}`);
      await originalResponse;
      assert.deepEqual(messages.map(({ content, instance }) => [content, instance]), [[otherText, "pc2"], [text, "pc1"]]);
      assert.deepEqual(errors, []);
      console.log(`通过移动消息投递回归 ${scenario}`);
      return;
    }
    if (directRejectionWithPending || directRejectionWithDraft) {
      await input.fill("第一条直发的正文");
      await page.getByRole("button", { name: "工具", exact: true }).click();
      await page.getByRole("button", { name: skill.name, exact: true }).click();
      const first = page.waitForRequest((request) => request.postDataJSON()?.type === "conversation.message");
      await send.click();
      await first;
      await firstObserved.promise;

      if (directRejectionWithPending) {
        const secondPolled = page.waitForRequest((request) => new URL(request.url()).pathname === "/v1/commands/message-2");
        await input.fill("仍在等待回执的第二条");
        await send.click();
        await secondPolled;
      }
      await input.fill("新输入的草稿");
      const rejected = page.waitForResponse((response) => new URL(response.url()).pathname === "/v1/commands/message-1");
      firstSend.resolve();
      await rejected;
      await messagesInView.getByText(/第一条直发的正文/).waitFor({ state: "hidden" });
      await page.getByText(/第一条执行失败/).waitFor();
      assert.equal(await input.inputValue(), "第一条直发的正文\n\n新输入的草稿");
      assert.equal(await page.getByRole("button", { name: `移除技能 ${skill.name}` }).count(), 1);
      if (directRejectionWithPending) {
        await messagesInView.getByText("仍在等待回执的第二条", { exact: true }).waitFor();
        assert.equal(messages.length, 2);
      } else {
        assert.equal(messages.length, 1);
      }
      assert.deepEqual(errors, []);
      console.log(`通过移动消息投递回归 ${scenario}`);
      return;
    }
    if (receiptUnknown) {
      await input.fill("云端已受理的消息");
      const submitted = page.waitForRequest((request) => request.postDataJSON()?.type === "conversation.message");
      const polled = page.waitForRequest((request) => new URL(request.url()).pathname === "/v1/commands/message-1");
      await send.click();
      await submitted;
      firstSend.resolve();
      await polled;
      await page.evaluate(() => {
        const now = Date.now.bind(Date);
        Date.now = () => now() + 31_000;
      });
      messageReceipt.resolve({ status: "queued" });
      await page.getByText(/消息已发出，状态暂时无法确认/).waitFor();
      await messagesInView.getByText("云端已受理的消息", { exact: true }).waitFor();
      assert.equal(await input.inputValue(), "", "拿不到执行终态不能诱导用户重复发送");
      assert.equal(messages.length, 1);
      assert.deepEqual(errors, []);
      console.log(`通过移动消息投递回归 ${scenario}`);
      return;
    }
    if (scheduledSend) {
      await input.fill("等空闲后发送的预约");
      await page.getByRole("button", { name: "工具", exact: true }).click();
      await page.getByRole("button", { name: skill.name, exact: true }).click();
      await page.getByRole("button", { name: "预约", exact: true }).click();
      assert.equal(messages.length, 0);
      await input.fill("等待期间输入的下一条草稿");
      const request = page.waitForRequest((item) => item.postDataJSON()?.type === "conversation.message");
      const response = page.waitForResponse((item) => item.request().postDataJSON()?.type === "conversation.message");
      await page.waitForFunction(() => typeof window.fixtureEvent === "function");
      revision++;
      project.conversations = [{ ...project.conversations[0], status: "idle" }];
      await page.evaluate(() => window.fixtureEvent({ eventId: "scheduled-send-idle", type: "fixture.snapshot", payload: {} }));
      await request;
      await firstObserved.promise;
      firstSend.resolve();
      await response;
      assert.equal(messages.length, 1);
      assert.equal(messages[0].conversationId, "existing-conversation");
      assert.equal(messages[0].content, `请使用技能 <${skill.name}>：${skill.description}\n\n等空闲后发送的预约`);
      assert.equal(messages[0].key, messages[0].clientRequestId);
      assert.equal(await input.inputValue(), "等待期间输入的下一条草稿");
      assert.deepEqual(errors, []);
      console.log(`通过移动消息投递回归 ${scenario}`);
      return;
    }
    if (directRejectedInProjectList) {
      await input.fill("已有会话直发的草稿");
      await send.click();
      await firstObserved.promise;
      await page.getByRole("button", { name: "返回项目", exact: true }).click();
      const rejected = page.waitForResponse((response) => new URL(response.url()).pathname === "/v1/commands/message-1");
      firstSend.resolve();
      await rejected;
      await verifyReturnToSameConversation("已有会话直发的草稿", 1);
      assert.deepEqual(errors, []);
      console.log(`通过待建会话回归 ${scenario}`);
      return;
    }
    if (scenario === "switch-during-direct-send") {
      const submitted = page.waitForResponse((response) => response.request().postDataJSON()?.payload?.content === "正式会话直发");
      await input.fill("正式会话直发");
      await send.click();
      await firstObserved.promise;
      assert.equal(messages[0].instance, "pc1");
      await switchDesktop();
      const oldPoll = page.waitForRequest((request) => new URL(request.url()).pathname === "/v1/commands/message-1", { timeout: 1200 })
        .then((request) => request.headers().authorization, (error) => { if (error.name !== "TimeoutError") throw error; return null; });
      firstSend.resolve();
      await submitted;
      assert.equal(await oldPoll, null, "切换电脑后不能继续查询上台电脑的直发命令");
      assert.deepEqual(errors, []);
      console.log(`通过待建会话回归 ${scenario}`);
      return;
    }
    const started = page.waitForRequest((request) => new URL(request.url()).pathname === "/v1/commands/create-1");
    await page.getByRole("button", { name: "创建会话", exact: true }).click();
    await started;
    for (const content of ["第一条", "第二条", "第三条"]) {
      await input.fill(content);
      const withSkill = content === "第一条" && (scenario === "reject" || creationRejectedAway || rejectMessage);
      if (withSkill) {
        await page.getByRole("button", { name: "工具", exact: true }).click();
        await page.getByRole("button", { name: skill.name, exact: true }).click();
      }
      await send.click();
      await messagesInView.getByText(withSkill ? /第一条/ : content, { exact: !withSkill }).waitFor();
    }
    assert.equal(messages.length, 0, "所有消息都应等待本条创建命令的回执");

    if (creationDelayedAway) {
      await page.getByRole("button", { name: "返回项目", exact: true }).click();
      await page.locator(".mobile-project-choice").filter({ hasText: otherProject.name }).click();
      const stillQueued = page.waitForResponse((response) => new URL(response.url()).pathname === "/v1/commands/create-1");
      await page.evaluate(() => {
        const now = Date.now.bind(Date);
        Date.now = () => now() + 31_000;
      });
      result.resolve({ status: "queued" });
      await stillQueued;
      const delayNotice = page.getByText(/电脑端尚未回执/);
      const leaked = await delayNotice.waitFor({ timeout: 1200 })
        .then(() => true, (error) => { if (error.name !== "TimeoutError") throw error; return false; });
      assert.equal(leaked, false, "延迟提示不应显示在另一个项目的会话里");
      await page.getByRole("button", { name: "返回项目", exact: true }).click();
      await page.locator(".mobile-project-choice").filter({ hasText: project.name }).click();
      await delayNotice.waitFor();
      const first = page.waitForRequest((request) => request.postDataJSON()?.type === "conversation.message");
      const third = page.waitForResponse((response) => response.request().postDataJSON()?.payload?.content === "第三条");
      lateResult.resolve({ status: "completed", result: { id: "created-conversation" } });
      await first;
      await delayNotice.waitFor({ state: "hidden" });
      firstSend.resolve();
      await third;
      assert.deepEqual(messages.map(({ content, conversationId }) => [content, conversationId]),
        ["第一条", "第二条", "第三条"].map((content) => [content, "created-conversation"]));
    } else if (creationRejectedAway) {
      await page.getByRole("button", { name: "返回项目", exact: true }).click();
      await page.locator(".mobile-project-choice").filter({ hasText: otherProject.name }).click();
      await input.fill("其他项目的草稿");
      const failure = page.waitForResponse((response) => new URL(response.url()).pathname === "/v1/commands/create-1");
      result.resolve({ status: "failed", result: { error: "原项目创建失败" } });
      await failure;
      const leaked = page.getByText(/原项目创建失败/).waitFor({ timeout: 1200 })
        .then(() => true, (error) => { if (error.name !== "TimeoutError") throw error; return false; });
      assert.equal(await leaked, false, "创建失败不应显示在另一个项目的会话里");
      assert.equal(await input.inputValue(), "其他项目的草稿");
      await page.getByRole("button", { name: "返回项目", exact: true }).click();
      await page.locator(".mobile-project-choice").filter({ hasText: project.name }).click();
      await page.getByRole("dialog").getByText(/原项目创建失败/).waitFor();
      await page.getByRole("button", { name: "创建会话", exact: true }).click();
      await input.waitFor();
      assert.equal(await input.inputValue(), "第一条\n\n第二条\n\n第三条");
      assert.equal(await page.getByRole("button", { name: `移除技能 ${skill.name}` }).count(), 1);
      assert.equal(messages.length, 0);
    } else if (scenario === "reject") {
      await input.fill("还没发送的草稿");
      result.resolve({ status: "failed", result: { error: "创建失败回归" } });
      await page.getByText(/创建失败回归/).waitFor();
      assert.equal(messages.length, 0);
      assert.equal(await messagesInView.count(), 0);
      await page.locator(".mobile-project-choice").filter({ hasText: project.name }).click();
      await page.getByRole("button", { name: "创建会话", exact: true }).click();
      await input.waitFor();
      assert.equal(await input.inputValue(), "第一条\n\n第二条\n\n第三条\n\n还没发送的草稿");
      assert.equal(await page.getByRole("button", { name: `移除技能 ${skill.name}` }).count(), 1);
      assert.equal(messages.length, 0, "恢复的内容仍须用户确认发送");
    } else if (scenario === "switch") {
      const otherProject = await switchDesktop();
      const late = page.waitForResponse((response) => new URL(response.url()).pathname === "/v1/commands/create-1");
      result.resolve({ status: "completed", result: { id: "abandoned-conversation" } });
      await late;
      await otherProject.click();
      await page.getByRole("button", { name: "创建会话", exact: true }).waitFor();
      assert.equal(messages.length, 0, "旧电脑的创建回执不能触发补发");
    } else {
      await page.waitForFunction(() => typeof window.fixtureEvent === "function");
      const snapshot = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith("/snapshot"));
      revision++;
      const newConversation = { id: "unrelated", status: "idle", title: "另一条会话", agentId: "codex", isCurrent: true,
        lastActivityAt: createdAt, messages: [] };
      async function publishCreatedConversation() {
        revision++;
        project.conversations = [{ ...newConversation, id: "created-conversation", title: "正式会话", messages: [
          { id: "saved", role: "assistant", content: "正式快照已接管", createdAt },
        ] }];
        await page.evaluate(() => window.fixtureEvent({ eventId: "refresh-after-create", type: "fixture.snapshot", payload: {} }));
        await page.getByText("正式快照已接管", { exact: true }).waitFor();
      }
      project.conversations = [newConversation];
      await page.evaluate(() => window.fixtureEvent({ eventId: "refresh-before-create", type: "fixture.snapshot", payload: {} }));
      await snapshot;
      assert.equal(messages.length, 0, "快照里出现其他会话不能触发补发");
      await input.fill("回执到来时的草稿");
      const first = page.waitForRequest((request) => request.postDataJSON()?.type === "conversation.message");
      result.resolve({ status: "completed", result: { conversation: { id: "created-conversation" } } });
      await first;
      await firstObserved.promise;
      const firstContent = rejectMessage ? `请使用技能 <${skill.name}>：${skill.description}\n\n第一条` : "第一条";
      assert.deepEqual(messages.map(({ content }) => content), [firstContent]);
      if (scenario === "switch-during-send") {
        await switchDesktop();
        const leaked = page.waitForRequest((request) => request.postDataJSON()?.payload?.content === "第二条", { timeout: 900 })
          .then(() => true, (error) => { if (error.name !== "TimeoutError") throw error; return false; });
        firstSend.resolve();
        assert.equal(await leaked, false, "切换设备后不能继续提交旧电脑尚未发出的消息");
        assert.equal(messages.length, 1);
        assert.deepEqual(errors, []);
        console.log(`通过待建会话回归 ${scenario}`);
        return;
      }
      if (scenario === "send-during-flush") {
        await publishCreatedConversation();
        const fourth = page.waitForResponse((response) => response.request().postDataJSON()?.payload?.content === "第四条");
        const third = page.waitForResponse((response) => response.request().postDataJSON()?.payload?.content === "第三条");
        await input.fill("第四条");
        await send.click();
        await messagesInView.getByText("第四条", { exact: true }).waitFor();
        firstSend.resolve();
        await Promise.all([third, fourth]);
        assert.deepEqual(messages.map(({ content }) => content), ["第一条", "第二条", "第三条", "第四条"]);
        assert.equal(new Set(messages.map(({ key }) => key)).size, 4);
        assert.ok(messages.every(({ conversationId, key, clientRequestId }) => conversationId === "created-conversation" && key && key === clientRequestId));
        assert.deepEqual(errors, []);
        console.log(`通过待建会话回归 ${scenario}`);
        return;
      }
      const third = page.waitForResponse((response) => response.request().postDataJSON()?.payload?.content === "第三条");
      if (rejectedAway || rejectedInProjectList) {
        await publishCreatedConversation();
        await page.getByRole("button", { name: "返回项目", exact: true }).click();
      }
      if (rejectedAway) {
        await page.locator(".mobile-project-choice").filter({ hasText: otherProject.name }).click();
        await input.fill("另一会话当前草稿");
      }
      const rejected = rejectedAway || rejectedInProjectList
        ? page.waitForResponse((response) => new URL(response.url()).pathname === "/v1/commands/message-1") : null;
      firstSend.resolve();
      await third;
      assert.deepEqual(messages.map(({ content, conversationId, instance }) => [content, conversationId, instance]),
        [firstContent, "第二条", "第三条"].map((content) => [content, "created-conversation", "pc1"]));
      assert.equal(new Set(messages.map(({ key }) => key)).size, 3);
      assert.ok(messages.every(({ key, clientRequestId }) => key && key === clientRequestId));
      if (rejectTwoQueued) {
        for (const index of rejectInReverse ? [1, 0] : [0, 1]) {
          rejectedMessages[index].resolve();
          await page.getByText(index === 0 ? /第一条执行失败/ : /第二条执行失败/).waitFor();
          if (editBetweenRejections && index === 0) await input.fill("手动编辑后的草稿");
        }
        const expected = editBetweenRejections ? "第二条\n\n手动编辑后的草稿" : "第一条\n\n第二条\n\n回执到来时的草稿";
        assert.equal(await input.inputValue(), expected, "恢复草稿应按原发送顺序，并保留用户手动编辑的内容");
        assert.equal(await page.getByRole("button", { name: `移除技能 ${skill.name}` }).count(), 1);
        assert.equal(await messagesInView.count(), 1);
        assert.equal(messages.length, 3);
        assert.deepEqual(errors, []);
        console.log(`通过移动消息投递回归 ${scenario}`);
        return;
      }
      if (rejectedInProjectList) {
        await rejected;
        await verifyReturnToSameConversation("第一条\n\n回执到来时的草稿", 3);
        assert.deepEqual(errors, []);
        console.log(`通过待建会话回归 ${scenario}`);
        return;
      } else if (rejectedAway) {
        await rejected;
        assert.equal(await input.inputValue(), "另一会话当前草稿");
        assert.equal(await page.getByText(/第一条执行失败/).count(), 0);
        await page.getByRole("button", { name: "返回项目", exact: true }).click();
        await page.locator(".mobile-project-choice").filter({ hasText: project.name }).click();
        await page.getByText("正式快照已接管", { exact: true }).waitFor();
        assert.equal(await messagesInView.count(), 2, "明确失败的消息已从时间线撤下");
        assert.equal(await input.inputValue(), "第一条", "回到原会话时恢复明确失败的正文");
        assert.equal(await page.getByRole("button", { name: `移除技能 ${skill.name}` }).count(), 1);
        await page.getByText(/第一条执行失败/).waitFor();
        assert.equal(messages.length, 3, "失败的草稿由用户决定是否重发");
      } else if (rejectMessage) {
        await page.getByText(/第一条执行失败/).waitFor({ timeout: 4000 });
        assert.equal(await input.inputValue(), "第一条\n\n回执到来时的草稿");
        assert.equal(await page.getByRole("button", { name: `移除技能 ${skill.name}` }).count(), 1);
        assert.equal(await messagesInView.count(), 2);
        assert.deepEqual(errors, []);
        console.log(`通过待建会话回归 ${scenario}`);
        return;
      }
      if (!rejectedAway) {
        assert.equal(await input.inputValue(), "回执到来时的草稿");
        assert.equal(await messagesInView.count(), 3);
        await publishCreatedConversation();
        assert.equal(await messagesInView.count(), 3, "快照接管时保留等待确认的消息气泡");
      }
    }
    assert.deepEqual(errors, []);
    console.log(`通过待建会话回归 ${scenario}`);
  } finally {
    result.resolve({ status: "failed" });
    lateResult.resolve({ status: "failed" });
    messageReceipt.resolve({ status: "failed" });
    for (const rejected of rejectedMessages) rejected.resolve();
    firstSend.resolve();
    await page.close();
  }
}

const server = await createServer({
  configFile: fileURLToPath(new URL("../vite.config.ts", import.meta.url)),
  cacheDir: fileURLToPath(new URL("../node_modules/.vite-mobile-pending-conversations-test", import.meta.url)),
  server: { host: "127.0.0.1", port: 0, hmr: false, ws: false },
  plugins: [{
    name: "pending-conversations-fixture",
    enforce: "pre",
    resolveId(id) { if (/\/cloud-url(?:\.ts)?$/.test(id)) return "\0pending-conversations-cloud"; },
    load(id) { if (id === "\0pending-conversations-cloud") return 'export const cloudURL = "";'; },
  }],
});
let browser;
try {
  await server.listen();
  const base = `http://127.0.0.1:${server.httpServer.address().port}`;
  browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined });
  for (const scenario of ["retry-unconfirmed-message-after-switch", "retry-late-unconfirmed-message-after-switch", "retry-two-unconfirmed-messages", "scheduled-send-switch-device", "direct-rejection-with-pending", "direct-rejection-with-draft", "queued-rejections", "queued-rejections-reverse", "queued-rejections-after-edit", "scheduled-send", "accepted-message-receipt-unknown", "direct-send-rejected-in-project-list", "send-rejected-in-project-list", "create-rejected-away", "create-delayed-away", "send-rejected-away", "switch-during-direct-send", "confirm", "reject", "switch", "switch-during-send", "send-rejected", "send-during-flush"]) {
    await verifyPendingConversation(browser, base, scenario);
  }
} finally {
  await browser?.close();
  await server.close();
}
