import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

import { serializeComposer } from "./lib/composer-paste.ts";
import { diffAttachmentPills, attachmentPillName, formatAttachmentSize } from "./lib/attachment-pills.ts";
import { looksLikeAttachmentPath } from "./features/files/message-attachment-model.ts";

// 附件引用胶囊（「内联胶囊」方案）的防线条目：
// ① 序列化纪律：胶囊对发送文本贡献空串 —— 显示与发送不分家；
// ② 投影 diff：DOM 胶囊与 attachments state 双向收敛的判据只有一份；
// ③ 路径初筛：粘贴文本「像不像工作区路径」，存在性判断归 fs/stat；
// ④ 结构断言：桌面端弹窗与回形针入口确实被删除，样式死代码一并清掉。
//
// 换行先归一化成 LF（仓库 core.autocrlf=true，CRLF 锚点会静默失配）。
const normalize = (text) => text.replace(/\r\n/g, "\n");
const page = normalize(await readFile(new URL("./pages/ConversationPage.tsx", import.meta.url), "utf8"));
const pillsLib = normalize(await readFile(new URL("./lib/attachment-pills.ts", import.meta.url), "utf8"));
const pasteLib = normalize(await readFile(new URL("./lib/composer-paste.ts", import.meta.url), "utf8"));
const model = normalize(await readFile(new URL("./features/files/message-attachment-model.ts", import.meta.url), "utf8"));
const picker = normalize(await readFile(new URL("./features/files/MessageAttachments.tsx", import.meta.url), "utf8"));
const attachmentsCss = normalize(await readFile(new URL("./features/files/message-attachments.css", import.meta.url), "utf8"));
const conversationCss = normalize(await readFile(new URL("./conversation.css", import.meta.url), "utf8"));

function textNode(value) {
  return { nodeType: 3, textContent: value, childNodes: [] };
}
function pillNode(path) {
  return {
    nodeType: 1,
    tagName: "SPAN",
    classList: { contains: (name) => name === "att-pill" },
    textContent: path,
    childNodes: [textNode(path)],
  };
}
function brNode() {
  return { nodeType: 1, tagName: "BR", textContent: "", childNodes: [] };
}

test("serializeComposer 对 att-pill 贡献空串（附件数据走 attachments 字段）", () => {
  const root = {
    nodeType: 1,
    tagName: "DIV",
    childNodes: [textNode("参考 "), pillNode("docs/design.png"), textNode(" 重做"), brNode(), textNode("第二行")],
  };
  assert.equal(serializeComposer(root), "参考  重做\n第二行");
  // 纯胶囊（无文字）：草稿必须是空串，胶囊不能把文件名漏进发送文本。
  assert.equal(serializeComposer({ nodeType: 1, tagName: "DIV", childNodes: [pillNode("a.png"), pillNode("b.pdf")] }), "");
  // 块级元素后的胶囊不算行内内容：其后的游离文本仍要补换行。
  assert.equal(
    serializeComposer({
      nodeType: 1, tagName: "DIV",
      childNodes: [{ nodeType: 1, tagName: "DIV", childNodes: [textNode("a")] }, pillNode("b.png"), textNode("tail")],
    }),
    "a\ntail",
  );
});

test("diffAttachmentPills 双向收敛：stale 摘除、missing 补挂", () => {
  assert.deepEqual(diffAttachmentPills(["a.png", "b.pdf"], ["b.pdf", "c.md"]), { stale: ["a.png"], missing: ["c.md"] });
  assert.deepEqual(diffAttachmentPills([], []), { stale: [], missing: [] });
  assert.deepEqual(diffAttachmentPills(["a.png"], []), { stale: ["a.png"], missing: [] });
  assert.deepEqual(diffAttachmentPills([], ["a.png"]), { stale: [], missing: ["a.png"] });
});

test("胶囊命名与尺寸格式化", () => {
  assert.equal(attachmentPillName("docs/design.png"), "design.png");
  assert.equal(attachmentPillName("README.md"), "README.md");
  assert.equal(formatAttachmentSize(1887437), "1.8 MiB");
  assert.equal(formatAttachmentSize(24576), "24 KiB");
  assert.equal(formatAttachmentSize(undefined), "");
});

test("looksLikeAttachmentPath 初筛：拦 URL/空白/无扩展名，放行常规路径", () => {
  assert.equal(looksLikeAttachmentPath("docs/design.png"), true);
  assert.equal(looksLikeAttachmentPath("README.md"), true);
  assert.equal(looksLikeAttachmentPath("src/lib/composer-paste.ts"), true);
  assert.equal(looksLikeAttachmentPath("https://example.com/a.png"), false);
  assert.equal(looksLikeAttachmentPath("mailto:a@b.com"), false);
  assert.equal(looksLikeAttachmentPath("普通的一句话"), false);
  assert.equal(looksLikeAttachmentPath("两段 路径.png"), false);
  assert.equal(looksLikeAttachmentPath(""), false);
});

test("页面只消费胶囊判据，不许出现第二份字面量", () => {
  // 同步/构建判据都在 lib：页面里不许再写 data-att-path 的构造或 querySelectorAll(".att-pill") 的第二份实现。
  assert.match(pillsLib, /export const ATT_PILL_CLASS = "att-pill";/);
  assert.match(pillsLib, /export function diffAttachmentPills\(/);
  assert.match(page, /syncAttachmentPills\(el, attachmentsRef\.current, \{/);
  assert.doesNotMatch(page, /querySelectorAll\(["'`]\.att-pill/);
  // 序列化跳过判据在 composer-paste.ts（与 paste-card 同一个函数体）。
  assert.match(pasteLib, /contains\("att-pill"\)/);
});

test("悬浮缩略图共用 fs-resource 的取字节口径，不许第二份 fetch", async () => {
  // URL 拼接与桌面 blob 取字节的判据只在 fs-resource.ts：FileViewer 与胶囊浮层都从这里拿。
  const fsResource = normalize(await readFile(new URL("./features/files/fs-resource.ts", import.meta.url), "utf8"));
  const fileViewer = normalize(await readFile(new URL("./features/files/FileViewer.tsx", import.meta.url), "utf8"));
  assert.match(fsResource, /export function fileResourceUrl\(/);
  assert.match(fsResource, /export async function resolveProjectImageSource\(/);
  assert.match(fsResource, /sessionHeaders\(\)/);
  assert.match(fileViewer, /import \{ fileResourceUrl, projectResponseError, resolveProjectImageSource \} from "\.\/fs-resource";/);
  assert.doesNotMatch(fileViewer, /function fileResourceUrl\(/);
  assert.doesNotMatch(fileViewer, /async function responseError\(/);
  // 胶囊浮层：挂 hover、走共享判据、objectURL 在关闭时撤销。
  assert.match(pillsLib, /function attachPillHover\(/);
  assert.match(pillsLib, /resolveProjectImageSource\(fileResourceUrl\("raw", att\.path, scope\)/);
  assert.match(pillsLib, /URL\.revokeObjectURL\(attPopObjectURL\)/);
  assert.match(page, /projectId: project\.id, conversationId: conversation\?\.id \}/);
});

test("桌面端回形针与弹窗已删除，样式死代码一并清掉", () => {
  // 桌面组件分支不再渲染任何入口（手机端面板保留）。
  assert.doesNotMatch(picker, /上传图片 \/ 文件/);
  assert.doesNotMatch(picker, /message-attachment-menu/);
  assert.doesNotMatch(page, /MessageAttachmentPicker/);
  assert.doesNotMatch(page, /message-attachment-menu/);
  // 页面用拖拽/粘贴/路径识别接住桌面入口。
  assert.match(page, /startAttachmentUpload/);
  assert.match(page, /looksLikeAttachmentPath/);
  assert.match(page, /composer-att-overlay/);
  assert.doesNotMatch(attachmentsCss, /\.message-attachment-menu/);
  assert.match(conversationCss, /\.composer \.att-pill/);
  assert.match(conversationCss, /\.composer-att-overlay/);
});
