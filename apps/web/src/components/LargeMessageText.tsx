import { memo } from "react";

// 单条超长消息不走 Markdown 解析。
//
// react-markdown + remark-gfm 对超长单行文本的解析耗时随长度超线性增长：
// 实测 164KB 单行 JSON 约 0.8 秒，363KB 约 10 秒（dev 浏览器里还要叠加 DOM 布局，
// 主线程能被堵到 30 秒以上）。托管（supervision）调度决策包就是这种形态，一旦进入
// 普通对话页，整个窗口会彻底卡死。
//
// 后端已经把托管内部角色会话排除出普通对话目录；这里再按体积兜底，保证任何来源的
// 超长消息都只按纯文本折叠展示，不再触发 Markdown 解析。
export const MARKDOWN_MESSAGE_CHAR_LIMIT = 64 * 1024;

export function isOversizedPlainTextMessage(content: string): boolean {
  return content.length > MARKDOWN_MESSAGE_CHAR_LIMIT;
}

export const LargeMessageText = memo(function LargeMessageText({ content }: { content: string }) {
  return <details className="large-message-text">
    <summary>超长消息（{content.length} 字符），已按纯文本折叠显示，点击展开</summary>
    <pre>{content}</pre>
  </details>;
});
