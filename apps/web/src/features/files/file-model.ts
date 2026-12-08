/**
 * 文件浏览器类型定义与工具函数
 */

import type { FilePreviewKind } from "./source-language";
export { detectLanguage } from "./source-language";

// ─── API 响应类型 ───────────────────────────────────────────────────────────

export interface FileEntry {
  name: string;
  path: string;
  absolutePath?: string;
  isDir: boolean;
  size?: number;
  modTime?: string;
  /**
   * 只在带 `depth` 的 `/fs/tree` 响应里出现（手机端一次多拿几层时）。
   * 桌面端的扁平调用不带它，所以是可选的。
   *
   * 判据分工：`children` 缺席且 `unreadable` 不为真 ⇒ **空目录**；
   * `unreadable` 为真 ⇒ **这个目录读不到**（权限、或读到一半被删掉）。
   * 两者都不能靠"有没有 children"单独区分，别把它们合成一个字段。
   */
  children?: FileEntry[];
  unreadable?: boolean;
}

export interface FileInfo {
  name: string;
  path: string;
  isDir: boolean;
  size: number;
  modTime: string;
  mode: string;
  isText: boolean;
  mimeType: string;
}

export type FileOmittedReason = "too_large" | "binary" | "unsupported_text_encoding";
export const unsupportedTextPreviewMessage = "只读 · 此文件无法按 UTF-8 文本安全预览或编辑。";

export interface FileContent {
  content: string;
  encoding?: "base64";
  version: string;
  stat: FileInfo;
  /** 服务端可按文件编码或中继大小限制禁止编辑。 */
  editable?: boolean;
  /** `editable` 为 false 时的原因，用来在界面上说清"为什么不能改"。 */
  readOnlyReason?: "file_too_large" | "binary_file" | "unsupported_text_encoding";
}

export interface TreeResponse {
  entries: FileEntry[];
  workspaceId?: string;
  /** 条目太多、这次没取全（配额被裁）。**必须如实告诉用户**，不能静默丢弃。 */
  truncated?: boolean;
  /**
   * 因忽略名单跳过的依赖/构建目录数（node_modules、.git、dist 等）。
   *
   * 它与 `truncated` 是两件事：跳过依赖目录是**预期行为**（"隐藏了 3 个依赖目录"），
   * `truncated` 才是"这次没取全"。合成一个布尔量就没法对用户说清是哪一种。
   */
  skippedDirs?: number;
}

export interface SearchResponse {
  entries: FileEntry[];
  workspaceId?: string;
}

// ─── UI 状态类型 ────────────────────────────────────────────────────────────

export interface OpenFile {
  movePathUnconfirmed?: boolean;
  tabId: number;
  path: string;
  name: string;
  content: string;
  originalContent: string;
  version: string;
  language: string;
  isDirty: boolean;
  stat: FileInfo;
  previewKind: FilePreviewKind;
  previewRefresh?: { error?: string };
  contentLoaded: boolean;
  /**
   * 服务端省略预览内容时的原因与说明。
   *
   * 非空时这个标签页只能渲染元信息卡：内容字段是空的，而 `previewKind` 是按扩展名
   * 算出来的（一个大 .ts 文件仍然算出 "source"）—— 按它渲染就是一个空白编辑器，
   * 用户会以为文件是空的。手机端才有这个状态。
   */
  omitted?: { message: string; reason: FileOmittedReason };
  /** 打开文件时服务端返回的编辑限制。 */
  editable?: boolean;
  readOnlyReason?: FileContent["readOnlyReason"];
}

// ─── 语言检测 ───────────────────────────────────────────────────────────────

/**
 * 获取文件图标键（用于 FileIcon 组件）
 */
export function getFileIcon(entry: FileEntry): string {
  if (entry.isDir) return "folder";
  const lower = entry.name.toLowerCase();
  // 按完整文件名匹配
  const nameMap: Record<string, string> = {
    makefile: "shell",
    dockerfile: "shell",
    rakefile: "ruby",
    gemfile: "ruby",
    procfile: "shell",
    vagrantfile: "ruby",
    license: "file",
    readme: "md",
    changelog: "md",
  };
  if (nameMap[lower]) return nameMap[lower];
  // dotfile 前缀匹配（.env.local, .env.production 等也应显示为 config 图标）
  const dotPrefixMap: Record<string, string> = {
    ".env": "config",
    ".gitignore": "git",
    ".dockerignore": "config",
    ".eslintrc": "config",
    ".prettierrc": "config",
    ".editorconfig": "config",
    ".babelrc": "config",
    ".npmrc": "config",
    ".nvmrc": "config",
    ".pylintrc": "config",
  };
  for (const prefix of Object.keys(dotPrefixMap)) {
    if (lower === prefix || lower.startsWith(prefix + ".")) {
      return dotPrefixMap[prefix];
    }
  }
  // 按扩展名匹配
  const ext = lower.includes(".")
    ? "." + lower.split(".").pop()!
    : "";
  const iconKeyMap: Record<string, string> = {
    ".ts": "ts",
    ".tsx": "ts",
    ".js": "js",
    ".jsx": "js",
    ".mjs": "js",
    ".cjs": "js",
    ".css": "css",
    ".scss": "css",
    ".less": "css",
    ".html": "html",
    ".htm": "html",
    ".vue": "html",
    ".svelte": "html",
    ".json": "json",
    ".json5": "json",
    ".jsonc": "json",
    ".md": "md",
    ".markdown": "md",
    ".mdx": "md",
    ".py": "py",
    ".go": "go",
    ".rs": "rust",
    ".rb": "ruby",
    ".java": "java",
    ".kt": "java",
    ".scala": "java",
    ".yaml": "config",
    ".yml": "config",
    ".toml": "config",
    ".ini": "config",
    ".cfg": "config",
    ".conf": "config",
    ".sh": "shell",
    ".bash": "shell",
    ".zsh": "shell",
    ".sql": "sql",
    ".graphql": "config",
    ".gql": "config",
    ".png": "image",
    ".jpg": "image",
    ".jpeg": "image",
    ".gif": "image",
    ".xml": "html",
    ".svg": "image",
    ".map": "json",
    ".c": "config",
    ".h": "config",
    ".cpp": "config",
    ".hpp": "config",
    ".cs": "config",
    ".dart": "config",
    ".swift": "config",
    ".lua": "config",
    ".r": "config",
    ".proto": "config",
    ".diff": "config",
    ".patch": "config",
    ".log": "config",
    ".txt": "file",
    ".webp": "image",
    ".ico": "image",
    ".pdf": "file",
    ".db": "sql",
    ".sqlite": "sql",
    ".sqlite3": "sql",
    ".zip": "zip",
    ".tar": "zip",
    ".gz": "zip",
    ".lock": "lock",
  };
  return iconKeyMap[ext] || "file";
}

/**
 * 格式化文件大小
 */
export function formatSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return "—";
  if (bytes === 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB", "PB"];
  const i = Math.min(Math.floor(Math.log(bytes) / Math.log(1024)), units.length - 1);
  const value = bytes / Math.pow(1024, i);
  return value.toFixed(i === 0 ? 0 : 1) + " " + units[i];
}

/**
 * 把文件的修改时间转成给界面的一句话。同一事实只有这一个格式化出口：
 * 今天 → 「今天 HH:mm」；今年 → 「M月D日 HH:mm」；更早带上年份。
 * 解析不了就返回空串，由调用方决定要不要把这段省掉（不许显示成 "Invalid Date"）。
 */
export function formatModTime(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  const now = new Date();
  const pad = (n: number) => String(n).padStart(2, "0");
  const time = `${pad(date.getHours())}:${pad(date.getMinutes())}`;
  const sameDay =
    date.getFullYear() === now.getFullYear() &&
    date.getMonth() === now.getMonth() &&
    date.getDate() === now.getDate();
  if (sameDay) return `今天 ${time}`;
  const monthDay = `${date.getMonth() + 1}月${date.getDate()}日`;
  if (date.getFullYear() === now.getFullYear()) return `${monthDay} ${time}`;
  return `${date.getFullYear()}年${monthDay} ${time}`;
}

/**
 * 判断文件是否为图片（SVG 除外，SVG 是文本文件可编辑）
 */
export function isImageFile(mimeType: string): boolean {
  return mimeType.startsWith("image/") && mimeType !== "image/svg+xml";
}

/**
 * 判断文件是否可编辑（文本文件且非图片）
 */
export function isEditableFile(stat: FileInfo): boolean {
  return stat.isText && !isImageFile(stat.mimeType);
}

/**
 * 获取文件路径中的目录部分
 */
export function getDirPath(path: string): string {
  const idx = path.lastIndexOf("/");
  return idx >= 0 ? path.substring(0, idx) : "";
}

/**
 * 获取文件路径中的文件名部分
 */
export function getBaseName(path: string): string {
  const idx = path.lastIndexOf("/");
  return idx >= 0 ? path.substring(idx + 1) : path;
}

/**
 * 校验用户输入的文件名 / 目录名（新建与重命名共用）。返回错误文案，null 表示通过。
 *
 * 只拦「把名字接在父目录后面会逃出父目录」的两种写法：
 *   - 含路径分隔符 —— 一段名字变成了多段路径；
 *   - 整个名字就是 `.` / `..` —— `dir/..` 直接指到上级。
 *
 * 注意这里**不能**用 `name.includes("..")`：子串在单个路径段里没有任何越界能力，
 * `v1..2.md`、`config..bak` 都是正常文件名（2026-09-29 修的子串误拦）。
 * 真正的越界由服务端 resolvePath 按解析后的父目录判定，前端不必定更严的规则。
 */
export function validateFileName(name: string): string | null {
  const trimmed = name.trim();
  if (!trimmed) return "文件名不能为空";
  if (trimmed.includes("/") || trimmed.includes("\\")) return "文件名不能包含路径分隔符";
  if (trimmed === "." || trimmed === "..") return "文件名不能是 . 或 ..";
  return null;
}

// ─── 跨页面深链用的会话内传参 key ────────────────────────────────────────────
// 其它页面跳到文件页时，通过 sessionStorage 传"要打开哪个文件"（与"添加到对话"的
// milevia_add_file_to_chat 同一套路）。放在 feature 模块里而不是某个页面里，避免
// 页面之间互相 import。
export const OPEN_FILE_STORAGE_KEY = "milevia_open_file";
