import assert from "node:assert/strict";

export async function verifyConversationSplit(page) {
  const left = page.locator('.pane-splitter[data-side="left"]');
  const right = page.locator('.pane-splitter[data-side="right"]');
  await left.waitFor();
  const expectWidth = width => page.waitForFunction(px => document.querySelector(".quick-tag-rail")?.offsetWidth === px, width);
  await expectWidth(300);
  assert.equal(await right.isVisible(), false);
  assert.equal(await left.getAttribute("aria-valuenow"), "300");
  const canvasWidth = await page.locator(".conversation-canvas").evaluate(el => el.clientWidth);
  assert.equal(await page.locator(".chat-center").evaluate(el => el.offsetWidth), canvasWidth - 308);
  const tasks = page.locator(".task-queue-mobile-toggle");
  await tasks.click();
  await page.locator(".task-queue-panel").waitFor();
  await tasks.click();
  await page.locator(".task-queue-panel").waitFor({ state: "hidden" });
  await left.hover();
  await page.mouse.down();
  await page.mouse.move(100, 300, { steps: 8 });
  await page.mouse.up();
  await expectWidth(40);
  await page.locator(".pane-rail-expand").click();
  await page.waitForFunction(() => document.querySelector(".quick-tag-rail").offsetWidth >= 220);
  await left.press("Home");
  await expectWidth(40);
  assert.equal(await left.getAttribute("aria-valuenow"), "40");
  await page.reload();
  await left.waitFor();
  await expectWidth(40);
  for (const width of [820, 821, 1199, 1200, 960]) {
    await page.setViewportSize({ width, height: 720 });
    await expectWidth(width <= 820 ? 0 : 40);
    assert.equal(await left.isVisible(), width >= 821);
    assert.equal(await right.isVisible(), width >= 1200);
    await page.waitForFunction(w => {
      const value = document.querySelector(".conversation-canvas").style.getPropertyValue("--pane-right");
      return w < 821 ? !value : w < 1200 ? value === "0px" : parseFloat(value) > 0;
    }, width);
    assert.equal(await left.getAttribute("aria-valuenow"), width >= 821 ? "40" : null);
    assert.equal(await right.getAttribute("aria-valuenow"), width >= 1200 ? "320" : null);
  }
  const saved = await page.evaluate(() => localStorage.getItem("milevia:conversation-layout"));
  await left.hover();
  await left.evaluate(el => el.addEventListener("pointerdown", e => { el.dataset.testPointer = String(e.pointerId); }, { once: true }));
  await page.mouse.down();
  await page.mouse.move(400, 300);
  await left.evaluate(el => el.dispatchEvent(new PointerEvent("pointercancel", { bubbles: true, pointerId: Number(el.dataset.testPointer) })));
  await page.mouse.up();
  assert.equal(await page.evaluate(() => localStorage.getItem("milevia:conversation-layout")), saved);
  await expectWidth(40);
  // A hidden splitter must stop tracking the pointer when the layout changes.
  for (const [handle, from, to] of [[right, 1280, 960], [left, 960, 820]]) {
    await page.setViewportSize({ width: from, height: 720 });
    await handle.hover();
    await handle.evaluate(el => el.addEventListener("pointerdown", e => { el.dataset.testPointer = String(e.pointerId); }, { once: true }));
    await page.mouse.down();
    await page.mouse.move(440, 300);
    assert.equal(await handle.getAttribute("data-dragging"), "true");
    await page.setViewportSize({ width: to, height: 720 });
    await page.waitForFunction(w => {
      const value = document.querySelector(".conversation-canvas").style.getPropertyValue("--pane-right");
      return w === 820 ? !value : value === "0px";
    }, to);
    assert.equal(await handle.getAttribute("data-dragging"), null);
    assert.equal(await handle.evaluate(el => el.hasPointerCapture(Number(el.dataset.testPointer))), false);
    await page.mouse.move(500, 300);
    await page.mouse.up();
    await page.setViewportSize({ width: 1280, height: 720 });
    await expectWidth(40);
    await page.waitForFunction(() => document.querySelector(".task-queue-rail").offsetWidth === 320);
  }
  await right.press("Enter");
  await page.waitForFunction(() => document.querySelector(".task-queue-rail").offsetWidth === 44);
  await page.setViewportSize({ width: 960, height: 720 });
  await tasks.waitFor();
  await left.press("Enter");
  await page.waitForFunction(() => document.querySelector(".quick-tag-rail").offsetWidth >= 220);
  await page.setViewportSize({ width: 1280, height: 720 });
  await page.waitForFunction(() => document.querySelector(".task-queue-rail").offsetWidth === 44);
  await page.goto(`${page.url()}?readonly=true`);
  await left.waitFor();
  assert.equal(await right.count(), 0);
  await left.press("End");
  await page.waitForFunction(() => document.querySelector(".quick-tag-rail").offsetWidth > 500);
  await page.setViewportSize({ width: 821, height: 720 });
  await page.waitForFunction(() => {
    const rail = document.querySelector(".quick-tag-rail");
    const splitter = document.querySelector('.pane-splitter[data-side="left"]');
    return rail.offsetWidth > 40 && rail.offsetWidth < 500 && Number(splitter.getAttribute("aria-valuenow")) === rail.offsetWidth;
  });
}
