// 附件引用胶囊（「内联胶囊」方案）：attachments state 在输入框里的投影。
//
// 纪律与 paste-card 同源 —— 数据与显示分家，但方向相反：
// - paste-card：完整原文存在卡片 data-full 里，序列化时**还原**；
// - att-pill：附件数据只在消息的 attachments 字段里，序列化时**贡献空串**
//   （lib/composer-paste.ts），文本草稿既不含文件名也不含路径。
//
// 单一真相：attachments state（ConversationPage）。胶囊 DOM 是投影，两个方向的
// 收敛都由页面在事件里调这里：
// - state → DOM：新增引用（光标处插入或末尾追加）、外部覆盖后重挂（草稿恢复/
//   历史翻阅/fill）、移除引用后摘节点；
// - DOM → state：键盘 Backspace 把胶囊节点删掉时（inputType 以 delete 开头），
//   state 跟着回收 —— 否则胶囊「复活」，界面与发送分家。
// × 按钮不走这条：它先改 state（updateAttachments），DOM 由 diff 顺手摘除。
import type { MessageAttachment } from "../lib/types";
import { normalizeAttachmentPath } from "../features/files/message-attachment-model";
import { fileResourceUrl, resolveProjectImageSource, type FsResourceScope } from "../features/files/fs-resource";

export const ATT_PILL_CLASS = "att-pill";

/** 图片扩展名粗判：只决定胶囊图标，媒体类型口径以 file-model.ts 为准。 */
function isImageName(name: string): boolean {
  return /\.(png|jpe?g|gif|webp|bmp|svg)$/i.test(name);
}

export function attachmentPillName(path: string): string {
  return path.split("/").pop() || path;
}

export type AttachmentPillScope = FsResourceScope;

export function formatAttachmentSize(size: number | undefined): string {
  if (size === undefined || Number.isNaN(size)) return "";
  if (size <= 0) return "0 B";
  if (size >= 1024 * 1024) return `${(size / (1024 * 1024)).toFixed(1)} MiB`;
  if (size >= 1024) return `${Math.max(1, Math.round(size / 1024))} KiB`;
  return `${size} B`;
}

/* ── 纯函数：DOM 胶囊路径与 state 的 diff（node 测试可直接跑） ── */

export function diffAttachmentPills(domPaths: readonly string[], wantedPaths: readonly string[]): { stale: string[]; missing: string[] } {
  const wanted = new Set(wantedPaths);
  const dom = new Set(domPaths);
  return {
    stale: domPaths.filter((path) => !wanted.has(path)),
    missing: wantedPaths.filter((path) => !dom.has(path)),
  };
}

/* ── 浏览器侧 DOM 行为 ── */

/** 读取编辑器里现有胶囊的 data-att-path（按 DOM 顺序）。 */
export function attachmentPillPaths(root: HTMLElement): string[] {
  return Array.from(root.querySelectorAll(`.${ATT_PILL_CLASS}[data-att-path]`)).map((node) => (node as HTMLElement).dataset.attPath ?? "");
}

function pillIcon(name: string): string {
  return isImageName(name)
    ? '<svg class="att-pill-ico" viewBox="0 0 24 24" aria-hidden="true"><rect x="3" y="5" width="18" height="14" rx="3"/><circle cx="12" cy="12" r="3.4"/><path d="M8 5l1.2-1.6h5.6L16 5"/></svg>'
    : '<svg class="att-pill-ico" viewBox="0 0 24 24" aria-hidden="true"><path d="M6 3h9l4 4v14H6z"/><path d="M14 3v5h5"/></svg>';
}

export function buildAttachmentPill(att: MessageAttachment, scope?: AttachmentPillScope): HTMLSpanElement {
  const pill = document.createElement("span");
  pill.className = ATT_PILL_CLASS;
  pill.contentEditable = "false";
  pill.dataset.attPath = normalizeAttachmentPath(att.path);
  const name = attachmentPillName(att.path);
  const size = formatAttachmentSize(att.size);
  pill.innerHTML =
    pillIcon(name) +
    `<b>${escapeHtml(name)}</b>` +
    (size ? `<small>${size}</small>` : "") +
    `<button type="button" class="att-pill-x" title="移除附件 ${escapeAttr(att.path)}" aria-label="移除附件 ${escapeAttr(att.path)}">×</button>`;
  attachPillHover(pill, att, scope);
  return pill;
}

/**
 * 把投影收敛到 state：摘掉 stale 节点、补挂 missing 胶囊（追加到末尾）。
 * 返回是否动过 DOM —— 没动就别触发多余的输入事件。
 */
export function syncAttachmentPills(root: HTMLElement, attachments: readonly MessageAttachment[], scope?: AttachmentPillScope): boolean {
  const wantedPaths = attachments.map((att) => normalizeAttachmentPath(att.path));
  const { stale, missing } = diffAttachmentPills(attachmentPillPaths(root), wantedPaths);
  let changed = false;
  for (const path of stale) {
    root.querySelector(`.${ATT_PILL_CLASS}[data-att-path="${CSS.escape(path)}"]`)?.remove();
    changed = true;
  }
  // 锚胶囊被摘（× 移除 / 键盘删除 / 正文重写洗掉）时浮层必须跟着收，
  // 否则就是一张指着空处的孤儿浮层 —— 与 hidePastePopIfDetached 同一条纪律。
  if (attPop && attPopPill && !attPopPill.isConnected) hideAttPop();
  for (const path of missing) {
    const att = attachments.find((item) => normalizeAttachmentPath(item.path) === path);
    if (!att) continue;
    root.appendChild(buildAttachmentPill(att, scope));
    changed = true;
  }
  return changed;
}

/* ── 悬浮预览浮层：与 paste-pop 同一套定位/关闭纪律 ──
   挂在 body 上用 fixed 定位（编辑区是滚动容器，absolute 会被裁掉）；
   mouseleave 延迟 120ms 再收（鼠标移进浮层的间隙不算离开）；浮层内滚动、
   Esc、窗口滚动/改窗都收；图片字节按 fs-resource 的口径取，objectURL 在
   浮层关闭时撤销 —— 不撤销就是每悬一次漏一块内存。 */

let attPop: HTMLDivElement | null = null;
let attPopPill: HTMLElement | null = null;
let attPopHideTimer: number | undefined;
let attPopController: AbortController | null = null;
let attPopObjectURL = "";

function escapeHtml(value: string): string {
  return value.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");
}

function escapeAttr(value: string): string {
  return escapeHtml(value);
}

function releaseAttPopImage(): void {
  attPopController?.abort();
  attPopController = null;
  if (attPopObjectURL) {
    URL.revokeObjectURL(attPopObjectURL);
    attPopObjectURL = "";
  }
}

function onAttPopScrollHide(event: Event): void {
  if (attPop && event.target instanceof Node && attPop.contains(event.target)) return;
  hideAttPop();
}

function onAttPopEscape(event: KeyboardEvent): void {
  if (event.key === "Escape") hideAttPop();
}

/** 收掉悬浮预览浮层：胶囊失联（sync 内）与页面卸载（ConversationPage cleanup）都会调。 */
export function hideAttPop(): void {
  window.clearTimeout(attPopHideTimer);
  window.removeEventListener("scroll", onAttPopScrollHide, true);
  window.removeEventListener("resize", onAttPopScrollHide, true);
  window.removeEventListener("keydown", onAttPopEscape);
  releaseAttPopImage();
  attPop?.remove();
  attPop = null;
  attPopPill = null;
}

function placeAttPop(pill: HTMLElement): void {
  if (!attPop) return;
  const rect = pill.getBoundingClientRect();
  attPop.style.display = "flex";
  const width = attPop.offsetWidth;
  attPop.style.left = `${Math.max(12, Math.min(rect.left, window.innerWidth - width - 16))}px`;
  const height = attPop.offsetHeight;
  // 上方放得下就朝上弹（输入框贴着窗口底），放不下才朝下。
  attPop.style.top = `${rect.top > height + 24 ? rect.top - height - 10 : rect.bottom + 10}px`;
}

function showAttPop(pill: HTMLElement, att: MessageAttachment, scope: AttachmentPillScope | undefined): void {
  if (attPop && attPopPill === pill) return;
  hideAttPop();
  attPopPill = pill;
  const pop = document.createElement("div");
  pop.className = "paste-pop att-pop";
  pop.setAttribute("role", "tooltip");
  const name = attachmentPillName(att.path);
  const image = isImageName(name);
  const head = document.createElement("div");
  head.className = "paste-pop-head";
  head.innerHTML =
    `<span class="paste-pop-title">${image ? "🖼️" : "📄"} ${escapeHtml(name)}</span>` +
    (att.size ? `<span class="paste-pop-sep">·</span><span>${formatAttachmentSize(att.size)}</span>` : "");
  const body = document.createElement("div");
  body.className = "att-pop-body";
  pop.append(head, body);
  attPop = pop;
  document.body.appendChild(pop);
  placeAttPop(pill);
  pop.addEventListener("mouseenter", () => window.clearTimeout(attPopHideTimer));
  pop.addEventListener("mouseleave", () => { attPopHideTimer = window.setTimeout(hideAttPop, 120); });
  // 浮层内容（图片加载）会让高度变化，重摆一次。
  const reposition = () => placeAttPop(pill);
  pop.addEventListener("load", reposition, true);
  window.addEventListener("scroll", onAttPopScrollHide, true);
  window.addEventListener("resize", onAttPopScrollHide, true);
  window.addEventListener("keydown", onAttPopEscape);
  // 浮层正文：图片走 fs-resource 的缩略图口径；非图片给路径/类型元信息。
  const metaHtml = `<div class="att-pop-meta">${escapeHtml(att.path)}${att.mediaType ? `<br>类型：${escapeHtml(att.mediaType)}` : ""}</div>`;
  if (image && scope?.projectId) {
    body.innerHTML = '<div class="att-pop-thumb"><span class="att-pop-loading" role="status" aria-label="缩略图加载中" /></div>';
    const controller = attPopController = new AbortController();
    void resolveProjectImageSource(fileResourceUrl("raw", att.path, scope), controller.signal)
      .then((source) => {
        if (attPop !== pop || controller.signal.aborted) {
          URL.revokeObjectURL(source);
          return;
        }
        attPopObjectURL = source;
        body.innerHTML = `<div class="att-pop-thumb"><img src="${source}" alt="${escapeHtml(name)}"></div>${metaHtml}`;
      })
      .catch((cause: unknown) => {
        if (attPop !== pop || controller.signal.aborted) return;
        const message = cause instanceof Error ? cause.message : "缩略图加载失败";
        body.innerHTML = `<div class="att-pop-error">${escapeHtml(message)}</div>${metaHtml}`;
      });
  } else {
    body.innerHTML = metaHtml;
  }
}

/** 悬浮预览接线：mouseenter/mouseleave 悬浮切换；触屏点按卡片切换（× 自行止泡）。 */
function attachPillHover(pill: HTMLElement, att: MessageAttachment, scope: AttachmentPillScope | undefined): void {
  pill.addEventListener("mouseenter", () => showAttPop(pill, att, scope));
  pill.addEventListener("mouseleave", () => { attPopHideTimer = window.setTimeout(hideAttPop, 120); });
  pill.addEventListener("click", (event) => {
    if ((event.target as HTMLElement | null)?.closest(".att-pill-x")) return;
    if (attPopPill === pill) hideAttPop();
    else showAttPop(pill, att, scope);
  });
}
