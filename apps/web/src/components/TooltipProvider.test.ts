// 行为测试：直接驱动 TooltipProvider 实际使用的 createTooltipEventHandlers。
// 事件目标通过 resolveTarget 注入，不需要真实 DOM；不再读取 .tsx 源码做正则断言，
// 因此改格式不会误报，而触摸/手写笔过滤、键盘焦点放行这些逻辑被改坏会直接失败。

import assert from "node:assert/strict";
import { test } from "node:test";
import { createTooltipEventHandlers, attachTooltipEventListeners, isHoverPointerType } from "./TooltipProvider";

test("only mouse pointers are treated as hover-capable", () => {
  assert.equal(isHoverPointerType("mouse"), true);
  assert.equal(isHoverPointerType("touch"), false);
  assert.equal(isHoverPointerType("pen"), false);
  assert.equal(isHoverPointerType(""), false);
});

function setup() {
  const shown: HTMLElement[] = [];
  const hidden: (HTMLElement | undefined)[] = [];
  const anchor = { id: "anchor" } as unknown as HTMLElement;
  const other = { id: "other" } as unknown as HTMLElement;
  const handlers = createTooltipEventHandlers({
    showTooltip: (target) => shown.push(target),
    hideTooltip: (target) => hidden.push(target),
    resolveTarget: (node) => (node === anchor || node === other ? (node as HTMLElement) : null),
  });
  return { handlers, shown, hidden, anchor, other };
}

const pointer = (target: unknown, pointerType: string) => ({ target, pointerType }) as unknown as PointerEvent;
const focus = (target: unknown) => ({ target }) as unknown as FocusEvent;

test("hovering a mouse over a tooltipable target shows it", () => {
  const { handlers, shown, hidden, anchor } = setup();

  handlers.pointerOver(pointer(anchor, "mouse"));

  assert.deepEqual(shown, [anchor]);
  assert.deepEqual(hidden, []);
});

test("touch, pen and unknown pointers never open a tooltip from pointerover", () => {
  for (const pointerType of ["touch", "pen", ""]) {
    const { handlers, shown, hidden, anchor } = setup();

    handlers.pointerOver(pointer(anchor, pointerType));

    assert.deepEqual(shown, [], `${pointerType || "unknown"} 不应打开提示`);
    assert.deepEqual(hidden, [undefined], `${pointerType || "unknown"} 应清理旧提示`);
  }
});

test("pointerdown only clears the tooltip for non-hover input", () => {
  const touch = setup();
  touch.handlers.pointerDown(pointer(touch.anchor, "touch"));
  assert.deepEqual(touch.hidden, [undefined]);

  const pen = setup();
  pen.handlers.pointerDown(pointer(pen.anchor, "pen"));
  assert.deepEqual(pen.hidden, [undefined]);

  const mouse = setup();
  mouse.handlers.pointerDown(pointer(mouse.anchor, "mouse"));
  assert.deepEqual(mouse.hidden, [], "鼠标点击不应抢在 focus 之前清掉提示");
});

test("touch or pen input is filtered before focus can reopen a tooltip", () => {
  for (const pointerType of ["touch", "pen"]) {
    const { handlers, shown, anchor } = setup();

    handlers.pointerDown(pointer(anchor, pointerType));
    handlers.focusIn(focus(anchor));

    assert.deepEqual(shown, [], `${pointerType} 点按后 focus 不应重新打开提示`);
  }
});

test("keyboard focus still opens a tooltip", () => {
  const { handlers, shown, anchor } = setup();

  handlers.keyDown();
  handlers.focusIn(focus(anchor));

  assert.deepEqual(shown, [anchor]);
});

test("focus before any pointer input is treated as keyboard and opens the tooltip", () => {
  const { handlers, shown, anchor } = setup();

  handlers.focusIn(focus(anchor));

  assert.deepEqual(shown, [anchor]);
  assert.equal(handlers.readInputModality(), "unknown");
});

test("registers every listener in the capture phase and removes the same ones", () => {
  const added: [string, EventListenerOrEventListenerObject, boolean | AddEventListenerOptions | undefined][] = [];
  const removed: [string, EventListenerOrEventListenerObject, boolean | EventListenerOptions | undefined][] = [];
  const target = {
    addEventListener: (type: string, listener: EventListenerOrEventListenerObject | null, options?: boolean | AddEventListenerOptions) => {
      added.push([type, listener as EventListenerOrEventListenerObject, options]);
    },
    removeEventListener: (type: string, listener: EventListenerOrEventListenerObject | null, options?: boolean | EventListenerOptions) => {
      removed.push([type, listener as EventListenerOrEventListenerObject, options]);
    },
  } as unknown as Parameters<typeof attachTooltipEventListeners>[0];
  const handlers = createTooltipEventHandlers({ showTooltip: () => undefined, hideTooltip: () => undefined });

  const detach = attachTooltipEventListeners(target, handlers);

  assert.deepEqual(
    added.map(([type]) => type).sort(),
    ["focusin", "focusout", "keydown", "pointerdown", "pointerout", "pointerover"],
  );
  assert.ok(added.every(([, , capture]) => capture === true), "监听必须全部走捕获阶段");
  detach();
  assert.deepEqual(removed, added, "清理必须移除注册时的同一批监听");
});
