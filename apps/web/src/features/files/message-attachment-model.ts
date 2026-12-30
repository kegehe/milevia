import type { ContentPart, MessageAttachment } from "../../lib/types";

// Match the server's path spelling before optimistic messages or drafts are
// compared. Keep '..' intact so the server can reject it rather than hide it.
export function normalizeAttachmentPath(path: string): string {
  const value = path.trim().replaceAll("\\", "/");
  const normalized = value.split("/").filter((part) => part !== "" && part !== ".").join("/");
  // Preserve an absolute prefix so the server rejects it rather than silently
  // treating an absolute filename as a different workspace-relative file.
  return value.startsWith("/") ? `/${normalized}` : normalized;
}

export function mergeMessageAttachments(...groups: readonly MessageAttachment[][]): MessageAttachment[] {
  const files = new Map<string, MessageAttachment>();
  for (const group of groups) for (const file of group) {
    const path = normalizeAttachmentPath(file.path);
    if (path && !files.has(path)) files.set(path, { ...file, path });
  }
  // Restoration must not silently discard files. The composer/server enforce
  // the send limits and let the user remove excess files if drafts are merged.
  return [...files.values()];
}

export function readAttachmentDraft(raw: string | null): MessageAttachment[] {
  try {
    const saved: unknown = JSON.parse(raw || "[]");
    return mergeMessageAttachments(Array.isArray(saved) ? saved.filter((item): item is MessageAttachment =>
      item !== null && typeof item === "object" && typeof item.path === "string" && item.path.length <= 1024 &&
      (item.size === undefined || (typeof item.size === "number" && Number.isFinite(item.size) && item.size >= 0)) &&
      (item.mediaType === undefined || typeof item.mediaType === "string")
    ) : []);
  } catch { return []; }
}

export function attachmentMessageBody(message: { content: string; attachments?: MessageAttachment[]; parts?: ContentPart[] }): string {
  if (!message.content && !message.attachments?.length && message.parts?.length) {
    return message.parts.map(({ artifact }) => artifact.relativePath || artifact.filename).join("\n");
  }
  return [message.content, ...(message.attachments || []).map((file) => `@${file.path}`)].filter(Boolean).join("\n\n");
}

// 粘贴文本的「像不像工作区路径」初筛：只拦明显不是的（空白、带 scheme 的 URL、
// 超长、没有扩展名结尾），把存在性判断留给 fs/stat —— 纯函数不许假装知道
// 工作区里有什么，「读不到」不等于「没有」。初筛宁松勿严：误报会多一次
// stat 请求，漏报会让用户少一个引用入口。
const PATH_TOKEN_RE = /^[\w\u4e00-\u9fff~@][\w\u4e00-\u9fff.\-/+()\[\]\u3000-\u30ff]*\.[A-Za-z0-9]{1,8}$/;

export function looksLikeAttachmentPath(token: string): boolean {
  const value = token.trim();
  if (!value || /\s/.test(value)) return false;
  if (value.length > 512) return false;
  // http:// / mailto: / file:/// 这类带 scheme 的一律不是工作区相对路径。
  if (/^[a-z][a-z0-9+.-]*:/i.test(value)) return false;
  return PATH_TOKEN_RE.test(value);
}
