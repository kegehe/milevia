import { type KeyboardEvent, type ReactNode, useEffect, useId, useLayoutEffect, useRef, useState } from "react";

export interface ConfirmDialogObject {
  title: string;
  meta?: string;
}

/** 影响清单的一项：del 红叉（会被删掉/不可恢复），keep 绿勾（会保留/不受影响）。 */
export interface ConfirmImpactItem {
  tone: "del" | "keep";
  text: ReactNode;
}

export interface ConfirmDialogProps {
  title: string;
  message?: ReactNode;
  confirmLabel?: string;
  busyLabel?: string;
  danger?: boolean;
  busy?: boolean;
  className?: string;
  icon?: ReactNode;
  /** 居中轻量版式（删除任务确认，方案D）：无标题栏与关闭按钮，居中警示图标 + 标题，
   *  底部按钮等宽铺满，支持 Esc 和点击遮罩关闭。 */
  centered?: boolean;
  /** 按住确认版式（清除全部历史对话，方案C）：标题行 + 影响清单 + 按住进度的确认按钮 +
   *  取消链接。按住 holdMs 毫秒才触发 onConfirm，松手即取消；键盘按住 Enter/Space 同样
   *  支持（keydown 开始、keyup 取消，快速一按永远不会确认）。用于不可恢复的批量删除。 */
  holdMs?: number;
  /** holdMs 模式下确认按钮的静态文案（按住过程中显示"松手即取消…"）。 */
  holdLabel?: string;
  /** 标题下的小字元信息（如会话数）。只在能算准时给出，取不到就退化为纯文案。 */
  meta?: string;
  /** 影响清单：把要删什么、留什么摆出来看。 */
  impact?: ConfirmImpactItem[];
  /** 操作对象卡片：把要删的东西摆出来看。标题必填；元信息读不到就不传、不渲染。 */
  object?: ConfirmDialogObject;
  /** 触发控件已移除或不可用时的焦点落点。 */
  fallbackFocus?: () => HTMLElement | null;
  alternateActions?: { label: string; onClick: () => void }[];
  /** 确认失败且弹窗仍打开时，显示抛出的错误以便重试。 */
  onConfirm: () => void | Promise<void>;
  onCancel: () => void;
}

function ConfirmCloseIcon() {
  return <svg className="confirm-dialog-close-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="m7 7 10 10M17 7 7 17" /></svg>;
}

// 居中版式的默认警示图标沿用 .error-notice 的红色描边和浅红背景。
function ConfirmWarnIcon() {
  return <svg className="confirm-dialog-warn-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="M12 4.2 21 19.5H3L12 4.2Z" /><path d="M12 10.2v4.4" /><path d="M12 17.2v.2" /></svg>;
}

const openBackdrops: HTMLDivElement[] = [];
const blockedElements = new Set<HTMLElement>();

function updateInertBackground() {
  const topBackdrop = openBackdrops.at(-1) ?? null;
  for (const backdrop of openBackdrops) {
    backdrop.classList.toggle("is-active", backdrop === topBackdrop);
  }
  const next = new Set<HTMLElement>();
  // 行内和 Portal 弹窗共用同一规则：只隔离最上层弹窗到 body 路径上的兄弟节点。
  for (let node: HTMLElement | null = topBackdrop; node?.parentElement; node = node.parentElement) {
    for (const sibling of node.parentElement.children) {
      if (sibling !== node && sibling instanceof HTMLElement) next.add(sibling);
    }
    if (node.parentElement === document.body) break;
  }
  for (const element of blockedElements) {
    if (!next.has(element)) {
      element.inert = false;
      blockedElements.delete(element);
    }
  }
  for (const element of next) {
    if (!element.inert) {
      element.inert = true;
      blockedElements.add(element);
    }
  }
}

function focusElement(element: HTMLElement | null | undefined) {
  if (!element?.isConnected || element.matches(":disabled") || element.closest("[inert]")) return false;
  element.focus({ preventScroll: true });
  return document.activeElement === element;
}

const tabbableSelector = "a[href], button, input, select, textarea, summary, iframe, [tabindex], [contenteditable='true']";

function tabbableElements(scope: HTMLElement) {
  return Array.from(scope.querySelectorAll<HTMLElement>(tabbableSelector))
    .filter((element) => (element.tabIndex >= 0 || (element.isContentEditable && !element.hasAttribute("tabindex")))
      && !element.matches(":disabled") && !element.closest("[inert]")
      && element.getClientRects().length > 0 && getComputedStyle(element).visibility === "visible")
    .sort((a, b) => (a.tabIndex > 0 ? a.tabIndex : Infinity) - (b.tabIndex > 0 ? b.tabIndex : Infinity));
}

export function ConfirmDialog({ title, message, confirmLabel = "确认", busyLabel = "处理中", danger, busy, className, icon, centered, holdMs, holdLabel = "按住确认", meta, impact, object, fallbackFocus, alternateActions, onConfirm, onCancel }: ConfirmDialogProps) {
  const [confirmError, setConfirmError] = useState("");
  // holdMs 模式：按住期间 fill 从 0 过渡到 100%，transitionend 才真正提交确认；
  // 提前松手（鼠标抬起 / 指针丢失 / 按键抬起）走 cancelHold，宽度退回 0。
  const [holding, setHolding] = useState(false);
  const holdDoneRef = useRef(false);
  const holdBtnRef = useRef<HTMLButtonElement>(null);
  const hold = holdMs !== undefined && holdMs > 0;
  const titleId = useId();
  const backdropRef = useRef<HTMLDivElement>(null);
  const panelRef = useRef<HTMLElement>(null);
  const cancelRef = useRef<HTMLButtonElement>(null);
  const confirmingRef = useRef(false);
  const triggerRef = useRef<HTMLElement | null | undefined>(undefined);
  const returnScopeRef = useRef<HTMLElement | null>(null);
  const fallbackFocusRef = useRef(fallbackFocus);
  fallbackFocusRef.current = fallbackFocus;
  // 遮罩点击关闭要求「按下与松开都在遮罩上」：从卡片文字按下、拖到遮罩松手的选字操作
  // 会让 click 落在遮罩上，只判 click 会把弹窗误关。
  const backdropDown = useRef(false);

  useLayoutEffect(() => {
    const backdrop = backdropRef.current;
    if (!backdrop) return;
    if (triggerRef.current === undefined) {
      const active = document.activeElement;
      triggerRef.current = active instanceof HTMLElement && active !== document.body ? active : null;
      returnScopeRef.current = triggerRef.current?.closest("article, section, main, [role='dialog']") ?? null;
    }
    openBackdrops.push(backdrop);
    updateInertBackground();
    const keepFocusInside = () => {
      if (openBackdrops.at(-1) !== backdrop || !document.hasFocus() || backdrop.contains(document.activeElement)) return;
      if (!focusElement(cancelRef.current ?? holdBtnRef.current)) focusElement(panelRef.current);
    };
    let blurTimer: number | undefined;
    const restoreAfterBlur = (event: FocusEvent) => {
      if (event.relatedTarget instanceof Node && backdrop.contains(event.relatedTarget)) return;
      // 原生 Tab 先触发 focusout，再聚焦下一项，等浏览器完成这次切换。
      window.clearTimeout(blurTimer);
      blurTimer = window.setTimeout(keepFocusInside, 0);
    };
    const observer = new MutationObserver((records) => {
      if (records.some(({ target }) => !backdrop.contains(target))) updateInertBackground();
      queueMicrotask(keepFocusInside);
    });
    // 动态挂载到 body 的 Portal 也需要被隔离，只监听弹窗路径上的容器。
    for (let parent = backdrop.parentElement; parent; parent = parent.parentElement) {
      observer.observe(parent, { childList: true });
      if (parent === document.body) break;
    }
    // 焦点落到 body 时浏览器可能不发送 focusin，例如当前控件被卸载。
    observer.observe(backdrop, { childList: true, subtree: true });
    backdrop.addEventListener("focusout", restoreAfterBlur);
    document.addEventListener("focusin", keepFocusInside);
    window.addEventListener("focus", keepFocusInside);
    return () => {
      window.clearTimeout(blurTimer);
      observer.disconnect();
      backdrop.removeEventListener("focusout", restoreAfterBlur);
      document.removeEventListener("focusin", keepFocusInside);
      window.removeEventListener("focus", keepFocusInside);
      const wasTopmost = openBackdrops.at(-1) === backdrop;
      openBackdrops.splice(openBackdrops.indexOf(backdrop), 1);
      updateInertBackground();
      if (!wasTopmost) return;
      const nextBackdrop = openBackdrops.at(-1);
      // 等同一轮提交移除背景控件、挂载替代控件，以及 Strict Mode 的 effect 重跑。
      queueMicrotask(() => {
        if (openBackdrops.at(-1) !== nextBackdrop) return;
        const active = document.activeElement;
        if (active && active !== document.body && !backdrop.contains(active)) return;
        if (focusElement(triggerRef.current) || focusElement(fallbackFocusRef.current?.())) return;
        const scope = nextBackdrop ?? returnScopeRef.current;
        if (scope?.isConnected && focusElement(tabbableElements(scope)[0])) return;
        if (nextBackdrop) focusElement(nextBackdrop.querySelector<HTMLElement>(".confirm-dialog"));
        else focusElement(tabbableElements(document.body)[0]);
      });
    };
  }, []);

  useLayoutEffect(() => {
    const backdrop = backdropRef.current;
    const active = document.activeElement;
    if (!backdrop || openBackdrops.at(-1) !== backdrop) return;
    if (backdrop.contains(active) && active !== panelRef.current && !active?.matches(":disabled")) return;
    // hold 模式没有 footer 取消键，初始焦点落到按住按钮：按住才确认、松手即取消，
    // 键盘用户误按一下 Enter 也不会触发删除。
    if (!focusElement(cancelRef.current ?? holdBtnRef.current)) focusElement(panelRef.current);
  }, [busy]);

  const handleKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    // Portal 里的 React 事件也会冒泡到页面，避免触发背后的快捷键。
    event.stopPropagation();
    if ((centered || hold) && event.key === "Escape") {
      event.preventDefault();
      if (!busy) onCancel();
    }
    if (event.key !== "Tab") return;
    const controls = tabbableElements(event.currentTarget);
    const active = document.activeElement;
    const index = controls.indexOf(active as HTMLElement);
    if (index === -1 || (event.shiftKey ? index === 0 : index === controls.length - 1)) {
      event.preventDefault();
      const next = event.shiftKey ? controls.at(-1) : controls[0];
      (next ?? panelRef.current)?.focus();
    }
  };

  const shownIcon = icon ?? (danger ? <ConfirmWarnIcon /> : null);
  const startHold = () => {
    if (busy || confirmingRef.current) return;
    holdDoneRef.current = false;
    setHolding(true);
  };
  const cancelHold = () => {
    // 已走到 transitionend（holdDoneRef 置位）就不再回退，交给 onConfirm 的忙碌态接管。
    if (holdDoneRef.current) return;
    setHolding(false);
  };
  // 窗口失去焦点（Alt+Tab、系统通知抢焦点）时，keyup 不会送回按钮，填充会一路走到
  // transitionend 并执行删除。按住期间丢焦点一律视为松手：破坏性操作宁可多按一次。
  useEffect(() => {
    if (!holding) return;
    const cancelOnBlur = () => {
      if (!holdDoneRef.current) setHolding(false);
    };
    window.addEventListener("blur", cancelOnBlur);
    return () => window.removeEventListener("blur", cancelOnBlur);
  }, [holding]);
  const handleConfirm = async () => {
    if (busy || confirmingRef.current || openBackdrops.at(-1) !== backdropRef.current) return;
    confirmingRef.current = true;
    setConfirmError("");
    try {
      await onConfirm();
    } catch (cause) {
      setConfirmError(cause instanceof Error && cause.message ? cause.message : "操作失败，请重试");
    } finally {
      confirmingRef.current = false;
    }
  };

  return (
    <div
      ref={backdropRef}
      className="backdrop confirm-dialog-backdrop"
      onKeyDown={handleKeyDown}
      onMouseDown={(event) => {
        event.stopPropagation();
        backdropDown.current = event.target === event.currentTarget;
        if (backdropDown.current) event.preventDefault();
      }}
      onClick={(event) => {
        // Portal 的 React 点击事件仍会冒泡到触发弹窗的卡片。
        event.stopPropagation();
        if ((centered || hold) && backdropDown.current && event.target === event.currentTarget && !busy) onCancel();
      }}
    >
      <section
        ref={panelRef}
        className={`modal confirm-dialog${centered ? " confirm-dialog-centered" : ""}${hold ? " confirm-dialog-hold" : ""}${className ? ` ${className}` : ""}`}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        tabIndex={-1}
      >
        {hold ? <>
          <div className="confirm-dialog-hold-head">
            {shownIcon && <span className="confirm-dialog-hold-icon">{shownIcon}</span>}
            <div className="confirm-dialog-hold-titles">
              <h2 id={titleId}>{title}</h2>
              {meta && <small>{meta}</small>}
            </div>
          </div>
          {impact && impact.length > 0 && <ul className="confirm-dialog-impact">{impact.map((item, index) => <li key={index}><span className={`confirm-dialog-impact-ic ${item.tone}`} aria-hidden="true">{item.tone === "del" ? "✕" : "✓"}</span><span>{item.text}</span></li>)}</ul>}
          {message && <p className="permission-confirmation confirm-dialog-hold-note">{message}</p>}
        </> : centered ? <>
          {shownIcon && <span className="confirm-dialog-centered-icon">{shownIcon}</span>}
          <h2 id={titleId}>{title}</h2>
          {object && <div className="confirm-dialog-object"><b>{object.title}</b>{object.meta && <small>{object.meta}</small>}</div>}
          {message && <p className="permission-confirmation">{message}</p>}
        </> : <>
          <header>
            <div className="confirm-dialog-heading">{icon && <span className="confirm-dialog-icon">{icon}</span>}<h2 id={titleId}>{title}</h2></div>
            <button type="button" className="confirm-dialog-close" title="关闭" aria-label="关闭" disabled={busy} onClick={onCancel}><ConfirmCloseIcon /></button>
          </header>
          <p className="permission-confirmation">{message}</p>
        </>}
        <p className="inline-error confirm-dialog-error" role="alert" tabIndex={confirmError ? 0 : undefined}>{confirmError}</p>
        {hold ? (
          <div className="confirm-dialog-hold-actions">
            <button
              ref={holdBtnRef}
              type="button"
              className="confirm-dialog-hold-btn"
              disabled={busy}
              onPointerDown={(event) => {
                // 只响应主键（左键/触摸/笔）：右键按下也会发 pointerdown，不能启动填充。
                if (busy || (event.pointerType === "mouse" && event.button !== 0)) return;
                // 捕获指针：按住后拖出按钮再松手，pointerup 仍落在按钮上，不会漏掉取消。
                event.currentTarget.setPointerCapture?.(event.pointerId);
                startHold();
              }}
              onPointerUp={cancelHold}
              onPointerCancel={cancelHold}
              onLostPointerCapture={cancelHold}
              onBlur={cancelHold}
              onKeyDown={(event) => {
                // 键盘等价物：按住 Enter/Space 开始填充，抬起取消；repeat 时不重启。
                if ((event.key === "Enter" || event.key === " ") && !event.repeat) {
                  event.preventDefault();
                  startHold();
                }
              }}
              onKeyUp={(event) => { if (event.key === "Enter" || event.key === " ") cancelHold(); }}
              onContextMenu={(event) => event.preventDefault()}
            >
              <span
                className="confirm-dialog-hold-fill"
                aria-hidden="true"
                style={{ width: holding ? "100%" : "0%", transitionDuration: holding ? `${holdMs ?? 1200}ms` : "120ms" }}
                onTransitionEnd={(event) => {
                  if (event.target !== event.currentTarget || !holding) return;
                  holdDoneRef.current = true;
                  setHolding(false);
                  void handleConfirm();
                }}
              />
              <span className="confirm-dialog-hold-text">{busy ? busyLabel : holding ? "松手即取消…" : holdLabel}</span>
            </button>
            <button type="button" className="confirm-dialog-hold-cancel" disabled={busy} onClick={onCancel}>取消，什么都不删</button>
          </div>
        ) : (
          <footer>
            {alternateActions?.map(({ label, onClick }) => <button key={label} type="button" className="secondary" disabled={busy} onClick={onClick}>{label}</button>)}
            <button ref={cancelRef} type="button" className="secondary" disabled={busy} onClick={onCancel}>取消</button>
            <button type="button" className={danger ? "primary danger" : "primary"} disabled={busy} onClick={() => void handleConfirm()}>
              {busy ? busyLabel : confirmLabel}
            </button>
          </footer>
        )}
      </section>
    </div>
  );
}
