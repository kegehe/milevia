import { apiURL, isDesktop, sessionHeaders } from "../../lib/runtime";

// 项目文件资源地址与图片字节来源的**唯一判据**。
// FileViewer（ProjectImage / DownloadLink / MarkdownImage）与附件胶囊的悬浮缩略图
// 共用这里的 URL 拼接与取字节口径 —— 桌面宿主里 <img> 带不了会话头，必须
// fetch 成 blob 再 objectURL（调用方负责撤销）；web 端直接用 apiURL 地址。
// 任何一处要改鉴权/参数拼接，都只改这个文件。

export interface FsResourceScope {
  projectId: string;
  conversationId?: string;
  workspaceId?: string;
}

export function fileResourceUrl(action: "raw" | "download", path: string, { projectId, conversationId, workspaceId }: FsResourceScope): string {
  const query = new URLSearchParams({ path });
  if (conversationId) query.set("conversationId", conversationId);
  if (workspaceId) query.set("workspaceId", workspaceId);
  return `/api/projects/${projectId}/fs/${action}?${query}`;
}

export async function projectResponseError(response: Response): Promise<string> {
  const body = await response.json().catch(() => null);
  return typeof body?.error === "string" ? body.error : `请求失败（状态码 ${response.status}）`;
}

export async function resolveProjectImageSource(url: string, signal?: AbortSignal): Promise<string> {
  if (!isDesktop()) return apiURL(url);
  const response = await fetch(apiURL(url), { headers: sessionHeaders(), signal });
  if (!response.ok) throw new Error(await projectResponseError(response));
  return URL.createObjectURL(await response.blob());
}
