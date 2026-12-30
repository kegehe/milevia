import { apiURL, sessionHeaders } from "./runtime";
import type { ContentPart } from "./types";
import type { MobileRpcReply } from "../features/remote/mobile-rpc";

export type MediaTransport = (op: string, params: unknown, timeout: number, signal: AbortSignal, cancel: boolean) => Promise<MobileRpcReply>;
export type MediaSource = string | MediaTransport;

export function mediaParts(value: unknown): ContentPart[] | undefined {
  if (!Array.isArray(value)) return;
  const parts = value.filter((part): part is ContentPart => {
    const file = part?.artifact;
    return typeof file?.id === "string" && !!file.id && typeof file.filename === "string" && !!file.filename && typeof file.mimeType === "string" &&
      (file.relativePath === undefined || typeof file.relativePath === "string") &&
      (part.toolUseId === undefined || typeof part.toolUseId === "string") &&
      ((file.source === "workspace" && !!file.relativePath) || (file.source === "inline" && part.type === "image")) &&
      (part.type === "html" ? file.mimeType === "text/html" :
        ["image", "video", "audio"].includes(part.type) && file.mimeType.startsWith(part.type + "/"));
  });
  return parts.length ? parts : undefined;
}

// A series of bounded RPCs, never a base64 field on the conversation itself.
// Reject partial, reordered or changed files before creating a playable Blob.
export async function readRemoteMedia(transport: MediaTransport, messageId: string, part: ContentPart, signal: AbortSignal, progress: (percent: number) => void) {
  const chunks: BlobPart[] = [];
  let size = 0, offset = 0, version = "";
  do {
    signal.throwIfAborted();
    const reply = await transport("conversation.media", { messageId, artifactId: part.artifact.id, offset: String(offset), version }, 30_000, signal, true);
    signal.throwIfAborted();
    if (!reply.ok) throw new Error(reply.error || "无法读取电脑上的媒体文件");
    const chunk = reply.data as { version: string; data: string; size: number; offset: number; mimeType: string };
    if (!chunk || typeof chunk.data !== "string" || !chunk.data.length || chunk.data.length > 256 * 1024 ||
      !Number.isSafeInteger(chunk.size) || chunk.size < 1 || chunk.size > 32 * 1024 * 1024 ||
      chunk.offset !== offset || typeof chunk.version !== "string" || !chunk.version || chunk.mimeType !== part.artifact.mimeType ||
      (offset && (chunk.version !== version || chunk.size !== size))) throw new Error("媒体文件已变化或分块不完整");
    size = chunk.size;
    version = chunk.version;
    const data = Uint8Array.from(atob(chunk.data), (ch) => ch.charCodeAt(0));
    if (data.length !== Math.min(192 * 1024, size - offset)) throw new Error("媒体分块大小不符");
    chunks.push(data);
    offset += data.length;
    progress(Math.floor(offset * 100 / size));
  } while (offset < size);
  return new Blob(chunks, { type: part.artifact.mimeType });
}

export async function loadConversationMedia(source: MediaSource, messageId: string, part: ContentPart, signal: AbortSignal, progress: (percent: number) => void): Promise<Blob | string> {
  if (typeof source === "function") return readRemoteMedia(source, messageId, part, signal, progress);
  const path = `/api/conversations/${encodeURIComponent(source)}/media`;
  const query = new URLSearchParams({ messageId, artifactId: part.artifact.id });
  const streaming = part.type === "audio" || part.type === "video";
  const res = await fetch(apiURL(`${path}${streaming ? "-ticket" : ""}?${query}`), {
    method: streaming ? "POST" : "GET", headers: sessionHeaders(), signal,
  });
  if (!res.ok) throw new Error("文件不可用，请检查原工作区、格式或文件大小");
  if (streaming) {
    const { ticket, expires } = await res.json();
    query.set("ticket", ticket);
    query.set("expires", expires);
    return apiURL(`${path}?${query}`);
  }
  const blob = await res.blob();
  if (part.type === "image" && part.artifact.mimeType !== "image/svg+xml" && blob.type !== part.artifact.mimeType) throw new Error("图片格式不符");
  return blob;
}

export function messageHTML(body: string): string[] {
  if (!body || body.length > 2 * 1024 * 1024) return [];
  if (/^\s*(?:<!doctype\s+html\b|<html\b|<(?:div|section|article|main|body|svg)\b[\s\S]*<\/(?:div|section|article|main|body|svg)>\s*$)/i.test(body)) return [body];
  const sources: string[] = [];
  let fence = "", start = -1;
  for (const match of body.matchAll(/^ {0,3}(`{3,}|~{3,})([^\r\n]*)(?:\r?\n|$)/gm)) {
    const info = match[2].trim();
    if (!fence) {
      fence = match[1];
      start = /^(html|svg)$/i.test(info) ? match.index + match[0].length : -1;
    } else if (!info && match[1].startsWith(fence)) {
      if (start >= 0) sources.push(body.slice(start, match.index));
      if (sources.length === 4) break;
      fence = "";
    }
  }
  return sources;
}

// The template is inert. Remove navigation (including meta refresh) before
// serialization. The sandbox and the leading CSP apply even to malformed markup.
export function staticHTML(source: string): string {
  const template = document.createElement("template");
  template.innerHTML = source;
  template.content.querySelectorAll("script,meta,link,base,iframe,frame,object,embed,portal,template,foreignObject,animate,animateMotion,animateTransform,set,noscript").forEach((el) => el.remove());
  // Discard resource-bearing CSS before it reaches the frame's preload
  // scanner. Escapes/comments can obscure url(), image-set() and @import.
  const networkCSS = /\\|\/\*|@import|(?:url|image|image-set|src)\s*\(/i;
  for (const el of template.content.querySelectorAll("*")) {
    if (el.localName === "style" && networkCSS.test(el.textContent ?? "")) {
      el.remove();
      continue;
    }
    for (const attr of [...el.attributes]) {
      const key = attr.localName.toLowerCase();
      if (/^on|^(href|action|formaction|target|srcdoc|srcset|ping|poster|autofocus|background|autoplay)$/.test(key) ||
        (key === "style" && networkCSS.test(attr.value)) ||
        (/^(?:fill|stroke|filter|clip-path|mask|cursor|marker-.*)$/.test(key) && networkCSS.test(attr.value) && !/^url\(#[\w.-]+\)$/.test(attr.value)) ||
        (key === "src" && !(el.localName === "img" && /^data:image\/(png|jpeg|gif|webp);base64,/i.test(attr.value)))) {
        el.removeAttributeNode(attr);
      }
    }
  }
  return `<!doctype html><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; img-src data:; base-uri 'none'; form-action 'none'"><meta name="referrer" content="no-referrer"><style>body{overflow-wrap:anywhere}img,svg{max-width:100%}</style>${template.innerHTML}`;
}
