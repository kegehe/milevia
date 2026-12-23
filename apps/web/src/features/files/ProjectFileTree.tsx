import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type ButtonHTMLAttributes, type CSSProperties, type HTMLAttributes } from "react";
import {
  Tree,
  TreeItem,
  TreeItemIndex,
  UncontrolledTreeEnvironment,
} from "react-complex-tree";
import type { TreeEnvironmentRef, TreeRenderProps } from "react-complex-tree";
import type { FileEntry, TreeResponse, SearchResponse } from "./file-model";
import { getDirPath, getFileIcon } from "./file-model";
import { FileIcon } from "./FileIcon";
import { topLevelMoveSources, type FileMoveSource } from "./file-move";
import { useFileTreeDrag } from "./use-file-tree-drag";
import type { DownloadSelection } from "./use-project-download";

// sessionStorage key：暂存要添加到对话的文件路径
const ADD_TO_CHAT_KEY = "milevia_add_file_to_chat";

// 树 id，用于向环境查询/修改视图状态（展开项、选中项、焦点项）
const TREE_ID = "file-tree";

// React Complex Tree uses item IDs as object keys and in CSS selectors.
export function treeItemIndex(path: string): string {
  return path ? `~${encodeURIComponent(path)}` : "root";
}

function treeItemPath(index: string): string {
  return index.startsWith("~") ? decodeURIComponent(index.slice(1)) : "";
}

// 搜索结果列表的 id 与列表项 id 前缀：输入框按 combobox 的写法指向它们
// （aria-controls / aria-activedescendant），键盘选中的那条才能被读屏念出来。
// 与 TREE_ID 同一个前提：页面上同时只会有一棵树。
const SEARCH_LIST_ID = "file-tree-search-results";
const SEARCH_OPTION_ID_PREFIX = "file-tree-search-option-";
// 搜索会遍历整个项目；短暂等待用户停下输入，避免每个字符都触发一次遍历。
const LIVE_SEARCH_DEBOUNCE_MS = 250;

async function copyToClipboard(text: string): Promise<boolean> {
  if (navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // fall through to legacy method
    }
  }
  let textarea: HTMLTextAreaElement | undefined;
  let needsExactCopy = false;
  let exactCopy = false;
  const writeOriginalText = (event: ClipboardEvent) => {
    event.preventDefault();
    if (!event.clipboardData) return;
    event.clipboardData.setData("text/plain", text);
    exactCopy = true;
  };
  try {
    textarea = document.createElement("textarea");
    textarea.value = text;
    needsExactCopy = textarea.value !== text;
    textarea.setAttribute("readonly", "");
    textarea.style.position = "fixed";
    textarea.style.opacity = "0";
    document.body.append(textarea);
    textarea.select();
    if (needsExactCopy) document.addEventListener("copy", writeOriginalText);
    return document.execCommand("copy") && (!needsExactCopy || exactCopy);
  } catch {
    return false;
  } finally {
    if (needsExactCopy) document.removeEventListener("copy", writeOriginalText);
    textarea?.remove();
  }
}

// ─── 类型 ────────────────────────────────────────────────────────────────────

interface ProjectFileTreeProps {
  projectId: string;
  conversationId?: string;
  copyAbsolutePath?: boolean;
  request: <T>(path: string, init?: RequestInit) => Promise<T>;
  onFileSelect: (path: string, name: string, workspaceId?: string) => void;
  onCreateFile: (dirPath: string, workspaceId?: string) => void;
  onCreateDir: (dirPath: string, workspaceId?: string) => void;
  onWorkspaceLoaded?: (workspaceId?: string) => void;
  onRefresh?: () => void;
  onUpload?: (target: FileUploadTarget) => void;
  uploadToSelection?: boolean;
  uploading?: boolean;
  dropPath?: string;
  resolveUploadTargetRef?: React.RefObject<ResolveTreeUploadTarget | null>;
  onRename: (path: string, name: string, workspaceId?: string) => void;
  onMove?: (sources: FileMoveSource[], target?: FileMoveSource) => void;
  moveBlocked?: boolean;
  onDelete: (path: string, name: string, isDir: boolean, workspaceId?: string) => void;
  onAddToChat?: (path: string) => void;
  onOpenInExplorer?: (path: string, workspaceId: string) => Promise<unknown>;
  onDownload?: (entry: DownloadSelection) => void;
  onDragDownload?: (entry: DownloadSelection) => void;
  readOnly: boolean;
  // 刷新文件树。传 dirPath 表示只重新拉取该目录的子项（删除/新建/重命名等
  // 定点更新用，保留其它目录的展开状态）；preferPath 是刷新后希望保持焦点的路径
  // （改名后的新路径）。都不传则做一次全量刷新。
  refreshRef?: React.MutableRefObject<((dirPath?: string, preferPath?: string) => void) | null>;
  /**
   * 当前打开着的文件路径。搜索结果里据此标出"已打开"——
   * 多结果之间来回切换时，得先看得见自己现在站在哪一条上。缺省（不传）则不标。
   */
  activePath?: string;
}

export interface FileUploadTarget {
  dirPath: string;
  workspaceId?: string;
}

export type ResolveTreeUploadTarget = (itemId: string) => (FileUploadTarget & { itemPath: string }) | undefined;

interface FileTreeItemData {
  name: string;
  path: string;
  absolutePath?: string;
  workspaceId?: string;
  isDir: boolean;
  icon: string;
  /**
   * 这个目录**读不到**（权限不足、或读到一半被删掉）。服务端在批量取树时只把它标出来、
   * 不让整棵树失败（见 control-server 的 readTree），所以界面必须说出来。
   *
   * 不说的话它和"空目录"长得一模一样 —— 用户会以为什么都没有，而真相是"没读到"。
   * 这正是本项目明令禁止的那种写法：把"读不到"写成"没有"。
   */
  unreadable?: boolean;
}

function uploadDirectory(entry: Pick<FileTreeItemData, "path" | "isDir">): string {
  return entry.isDir ? entry.path : getDirPath(entry.path);
}

function TreeActionIcon({ name }: { name: "new-file" | "new-folder" | "upload" | "refresh" }) {
  const paths = {
    "new-file": <><path d="M5 2.8h6.4L16 7.4v9.8a1.8 1.8 0 0 1-1.8 1.8H5A1.8 1.8 0 0 1 3.2 17.2V4.6A1.8 1.8 0 0 1 5 2.8Z" /><path d="M11.2 2.9v4.6h4.6M9.6 11v5M7.1 13.5h5" /></>,
    "new-folder": <><path d="M2.8 6.2A1.8 1.8 0 0 1 4.6 4.4h3l1.8 2h6.1a1.8 1.8 0 0 1 1.8 1.8v7.2a1.8 1.8 0 0 1-1.8 1.8H4.6a1.8 1.8 0 0 1-1.8-1.8V6.2Z" /><path d="M10 10v5M7.5 12.5h5" /></>,
    refresh: <><path d="M16.6 7.8A6.7 6.7 0 1 0 18 12" /><path d="M16.6 3.8v4h-4" /></>,
    upload: <><path d="M10 13V3m-4 4 4-4 4 4M3 12v4a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2v-4" /></>,
  };
  return <svg className="file-tree-action-icon" viewBox="0 0 20 20" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.55" strokeLinecap="round" strokeLinejoin="round">{paths[name]}</svg>;
}

// ─── Provider ────────────────────────────────────────────────────────────────

// 具名导出以便单测直接驱动它（与 git-model.ts 导出 CommitHistory 同一惯例）：
// 「重新列举目录时保留已加载子项」「清掉已消失条目」这两条不变量都是纯逻辑，
// 用真实 provider + 假 fetch 测比源码 grep 可靠。
export class FileTreeProvider {
  private items: Map<string, TreeItem<FileTreeItemData>> = new Map();
  private listeners: Set<(changedItemIds: TreeItemIndex[]) => void> = new Set();
  private fetchFn: (path: string) => Promise<TreeResponse>;
  private onLoadingChange?: (loading: boolean) => void;
  private onError?: (message: string) => void;
  private onRootLoaded?: (response: TreeResponse) => void;
  // 记录每个目录正在进行的请求，防止重复请求与旧请求覆盖新数据
  private pendingLoads = new Map<string, Promise<void>>();
  private pendingLoadIDs = new Map<string, number>();
  private nextLoadID = 0;
  // 按目录追踪的加载代次，仅丢弃同一目录的过期请求（避免跨目录干扰）
  private dirEpochs = new Map<string, number>();

  constructor(
    fetchFn: (path: string) => Promise<TreeResponse>,
    onLoadingChange?: (loading: boolean) => void,
    onError?: (message: string) => void,
    onRootLoaded?: (response: TreeResponse) => void
  ) {
    this.fetchFn = fetchFn;
    this.onLoadingChange = onLoadingChange;
    this.onError = onError;
    this.onRootLoaded = onRootLoaded;
    this.items.set("root", {
      index: "root",
      data: { name: "/", path: "", isDir: true, icon: "folder" },
      isFolder: true,
      children: [],
    });
  }

  // TreeDataProvider 接口
  async getTreeItem(itemId: TreeItemIndex): Promise<TreeItem<FileTreeItemData>> {
    const item = this.items.get(String(itemId));
    if (item) return item;
    // 占位项：UncontrolledTreeEnvironment 在 onMissingItems 时会请求
    return {
      index: itemId,
      data: { name: String(itemId), path: String(itemId), isDir: false, icon: "file" },
      isFolder: false,
    };
  }

  async getTreeItems(itemIds: TreeItemIndex[]): Promise<TreeItem<FileTreeItemData>[]> {
    return Promise.all(itemIds.map((id) => this.getTreeItem(id)));
  }

  async onChangeItemChildren(itemId: TreeItemIndex, newChildren: TreeItemIndex[]): Promise<void> {
    const item = this.items.get(String(itemId));
    if (item) {
      item.children = newChildren;
    }
    this.notifyChange([itemId]);
  }

  onDidChangeTreeData(
    listener: (changedItemIds: TreeItemIndex[]) => void
  ): { dispose: () => void } {
    this.listeners.add(listener);
    return { dispose: () => this.listeners.delete(listener) };
  }

  private notifyChange(changedItemIds: TreeItemIndex[] = []) {
    this.listeners.forEach((fn) => fn(changedItemIds));
  }

  private setLoading(loading: boolean) {
    this.onLoadingChange?.(loading);
  }

  /**
   * 加载目录子项。
   * - 同一目录的并发请求合并为一个（返回同一个 Promise）
   * - 强制刷新时丢弃旧请求结果（epoch 机制）
   */
  async loadChildren(parentPath: string, parentIndex: string, force = false): Promise<void> {
    const cacheKey = parentPath;

    // 已有进行中的请求：强制刷新则跳过旧 Promise 重新发起，否则复用
    const existing = this.pendingLoads.get(cacheKey);
    if (existing && !force) return existing;

    const myEpoch = (this.dirEpochs.get(cacheKey) || 0) + 1;
    const loadID = ++this.nextLoadID;
    const requestedWorkspace = this.items.get("root")?.data.workspaceId;
    this.dirEpochs.set(cacheKey, myEpoch);
    const promise = (async () => {
      this.setLoading(true);
      try {
        const listing = await this.fetchFn(parentPath);
        const { entries, workspaceId } = listing;
        // 过期请求：同一目录有更新的请求发起，丢弃本次结果
        if (this.dirEpochs.get(cacheKey) !== myEpoch) return;
        const root = this.items.get("root");
        if (requestedWorkspace !== root?.data.workspaceId) return;
        // 首次加载或手动全量刷新可以接纳新工作区，上传后的定点根刷新沿用原工作区。
        if ((parentPath || requestedWorkspace !== undefined) && workspaceId !== requestedWorkspace) {
          throw new Error("工作区已切换，请刷新文件树后重试。");
        }
        if (!parentPath && root) {
          root.data = { ...root.data, workspaceId };
        }

        const childIndices: TreeItemIndex[] = [];
        for (const entry of entries || []) {
          const index = treeItemIndex(entry.path);
          const data: FileTreeItemData = {
            name: entry.name,
            path: entry.path,
            absolutePath: entry.absolutePath,
            workspaceId,
            isDir: entry.isDir,
            icon: getFileIcon(entry),
            unreadable: entry.unreadable,
          };
          // 复用目录中仍然存在的条目，保留它已经加载过的子项。否则「刷新父目录」
          // 会把已展开的子目录内容清空（表现为展开却空白，且因为不再是展开动作、
          // onExpandItem 不会再触发，只能靠手动折叠再展开救回来）。
          const previous = this.items.get(String(index));
          const treeItem: TreeItem<FileTreeItemData> =
            previous && previous.isFolder === entry.isDir && previous.data.workspaceId === workspaceId
              ? { ...previous, data, isFolder: entry.isDir }
              : {
                  index,
                  data,
                  isFolder: entry.isDir,
                  children: entry.isDir ? [] : undefined,
                };
          this.items.set(String(index), treeItem);
          childIndices.push(index);
        }

        const parent = this.items.get(String(parentIndex));
        if (parent) {
          parent.children = childIndices;
        }
        // 丢弃从根不可达的条目（被删除的文件/目录、重命名后失效的旧子树）。
        // 既避免 items 无限增长，也避免"删掉再用同名新建"时复用回旧的子项。
        //
        // 这里不能只在 parent 存在时清理：父目录如果在本次请求飞行途中被删掉并被
        // prune 移出 map，本次写进去的子项就成了"谁也不指向"的孤儿，之后不会再有人
        // 清理它们，等这个路径被重新创建时就会带着旧子项复活。孤儿不可能可达，
        // 直接清掉即可，下一次 loadChildren 会把它们重新拉回来。
        this.pruneUnreachable();
        // 同时通知 parent 和所有子项，让 UncontrolledTreeEnvironment 一次性写入 currentItems
        this.notifyChange([parentIndex, ...childIndices]);
        if (!parentPath) this.onRootLoaded?.(listing);
      } catch (err) {
        if (this.dirEpochs.get(cacheKey) !== myEpoch) return;
        this.onError?.(err instanceof Error ? err.message : "加载目录失败");
      } finally {
        // 不应由过期请求清理后来请求；被 refreshAll 作废但没有后继请求的
        // Promise 则仍需在这里自行清理。
        if (this.pendingLoadIDs.get(cacheKey) === loadID) {
          this.pendingLoads.delete(cacheKey);
          this.pendingLoadIDs.delete(cacheKey);
        }
        // 仅在没有其他进行中请求时关闭 loading
        if (this.pendingLoads.size === 0) this.setLoading(false);
      }
    })();
    this.pendingLoads.set(cacheKey, promise);
    this.pendingLoadIDs.set(cacheKey, loadID);
    return promise;
  }

  /**
   * 刷新指定目录：保留其子项的展开状态，仅重新加载该目录内容。
   * 若 parentPath 为空则刷新根目录。
   */
  refreshDir(parentPath: string, parentIndex: string) {
    return this.loadChildren(parentPath, parentIndex, true);
  }

  /**
   * 补拉「环境认为已展开、但缓存里还没有内容」的目录。
   *
   * 用在 provider 被重建（切换项目/会话）之后：环境的展开状态还在，但这些目录在新缓存里
   * 只是空壳（children = []），界面就成了"展开着却空白"，而因为不再是展开动作，
   * onExpandItem 不会补触发。
   *
   * 三条硬约束：
   * - **按深度升序、逐个 await**。深层目录的条目要等它父目录的列举结果落进缓存后才存在，
   *   并发跑或顺序反了都会被 loadChildren 里的孤儿清理丢掉，等于没补。
   * - **只补缓存里已有的目录条目**。查不到说明磁盘上已经删掉、或它的父目录没列出来
   *   （例如它的祖先被折叠着），这时补拉会白跑一趟甚至报 404。
   * - **已有内容的目录跳过**，否则每次展开都会把它重复拉一遍。
   */
  async restoreExpandedDirs(expandedPaths: TreeItemIndex[], skipPath?: string): Promise<void> {
    const ordered = [...new Set(expandedPaths.map((index) => treeItemPath(String(index))))]
      .filter((path) => path && path !== skipPath)
      .sort((a, b) => a.split("/").length - b.split("/").length || a.localeCompare(b));
    for (const path of ordered) {
      const index = treeItemIndex(path);
      const item = this.items.get(index);
      if (!item?.isFolder) continue;
      if ((item.children?.length ?? 0) > 0) continue;
      await this.loadChildren(path, index);
    }
  }

  /**
   * 从根开始标记可达条目，未标记的（已删除 / 改名后失效）从缓存里移除。
   * 只能清理已经被父目录列举过、但如今不再挂载的条目。
   */
  private pruneUnreachable() {
    const reachable = new Set<string>();
    const walk = (index: string) => {
      if (reachable.has(index)) return;
      reachable.add(index);
      const item = this.items.get(index);
      for (const child of item?.children ?? []) {
        walk(String(child));
      }
    };
    walk("root");
    for (const key of [...this.items.keys()]) {
      if (!reachable.has(key)) this.items.delete(key);
    }
  }

  /**
   * 全量刷新：清除所有已加载内容，配合组件层 key 重建 UncontrolledTreeEnvironment。
   * 已展开的子目录在用户再次展开时会重新拉取。
   */
  refreshAll() {
    // 不能清空 epoch。旧请求若为 1，而新请求在清空后也变为 1，就会重新
    // 获得写入资格。递增所有已知目录的 epoch 可同时作废仍在飞行的请求。
    for (const key of new Set([...this.dirEpochs.keys(), ...this.pendingLoads.keys()])) {
      this.dirEpochs.set(key, (this.dirEpochs.get(key) || 0) + 1);
    }
    // 新树重新展开同名目录时，需要立即发出新请求。
    this.pendingLoads.clear();
    this.pendingLoadIDs.clear();
    const root = this.items.get("root");
    this.items.clear();
    if (root) {
      root.children = [];
      root.data = { ...root.data, workspaceId: undefined };
      this.items.set("root", root);
    }
  }

  getItem(index: string): TreeItem<FileTreeItemData> | undefined {
    return this.items.get(index);
  }
}

// ─── 组件 ────────────────────────────────────────────────────────────────────

/**
 * 把一次取树的"完整性"折成一句话。
 *
 * 两个来源必须分开说：`truncated` 是**这次没取全**（条目超配额），
 * `skippedDirs` 是**按约定跳过的依赖目录**（node_modules 等，属预期行为）。
 * 合成一句"部分内容已隐藏"会让用户分不清"项目就是这样"还是"工具没给我看全"。
 * 两者都没有时返回 null —— 不摆一句"全部显示"占位。
 */
function treeSummaryText(res: TreeResponse): string | null {
  const parts: string[] = [];
  if (res.truncated) parts.push("条目太多，只显示了前面一部分");
  const skipped = Number(res.skippedDirs) || 0;
  if (skipped > 0) parts.push(`已隐藏 ${skipped} 个依赖目录`);
  return parts.length ? parts.join(" · ") : null;
}

/**
 * 服务端 `/fs/search` 的硬上限。本地与 SFTP 两条后端各写了一遍，但都是 100
 * （apps/control-server/internal/app/filesystem.go 的 LocalFilesystem.Search / SFTPFilesystem.Search，
 * 后者是 `find … | head -100`）；两边也都只回**文件**、不回目录，所以这里可以按文件处理。
 *
 * 命中数正好等于它时，多半是**被截断了**，但也可能真的刚好这么多 —— 所以界面上的措辞
 * 是"只列出前 N 个"，而不是断言"还有更多"。
 */
const SEARCH_RESULT_LIMIT = 100;

/** 搜索结果的条数说明。到上限时必须说出来，否则用户会以为这就是全部命中。 */
export function searchResultSummary(count: number): string {
  if (count >= SEARCH_RESULT_LIMIT) return `只列出前 ${SEARCH_RESULT_LIMIT} 个`;
  return `${count} 个匹配`;
}

/**
 * 把 `text` 按 `query` 切成"命中 / 未命中"交替的片段，供界面把命中的那几个字标出来。
 *
 * 多条结果里同一个文件名的重复度很高（`index.ts` 满项目都是），只标命中的位置，
 * 用户才能一眼看出"为什么它算命中"。大小写不敏感，与服务端 `Search` 的判据一致。
 */
export function splitSearchMatch(text: string, query: string): { text: string; hit: boolean }[] {
  const needle = query.trim().toLowerCase();
  if (!needle) return [{ text, hit: false }];
  const haystack = text.toLowerCase();
  const parts: { text: string; hit: boolean }[] = [];
  let from = 0;
  for (let at = haystack.indexOf(needle); at !== -1; at = haystack.indexOf(needle, from)) {
    if (at > from) parts.push({ text: text.slice(from, at), hit: false });
    parts.push({ text: text.slice(at, at + needle.length), hit: true });
    from = at + needle.length;
  }
  if (from < text.length) parts.push({ text: text.slice(from), hit: false });
  return parts;
}

export function ProjectFileTree({
  projectId,
  conversationId,
  copyAbsolutePath,
  request,
  onFileSelect,
  onCreateFile,
  onCreateDir,
  onWorkspaceLoaded,
  onRefresh,
  onUpload,
  uploadToSelection,
  uploading,
  dropPath,
  resolveUploadTargetRef,
  onRename,
  onMove,
  moveBlocked,
  onDelete,
  onAddToChat,
  onOpenInExplorer,
  onDownload,
  onDragDownload,
  readOnly,
  refreshRef,
  activePath,
}: ProjectFileTreeProps) {
  const [searchQuery, setSearchQuery] = useState("");
  /**
   * 上一次搜索的结果列表。null = 没有在列结果。
   *
   * 这个状态存在的理由：以前搜索命中多条时**只打开第一条**，其余匹配项无从查看，
   * 用户只能反复改关键词一个个试。现在命中多条就列出来让他挑，挑中的那条标出来，
   * 列表留在原地可以来回切（命中恰好一条仍然直接打开，不多一次点击）。
   */
  const [searchResults, setSearchResults] = useState<{
    /** 这份结果对应的查询词，用来在列表标题里说清"列的是什么的匹配"。 */
    query: string;
    entries: FileEntry[];
    workspaceId?: string;
    activeIndex: number;
  } | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  /**
   * 有一次搜索正在飞。
   *
   * 服务端对 `/fs/search` **没有预算**（全树遍历，见 lib/api.ts 的长任务表），慢是合法的。
   * 不给指示的话，用户按下回车后界面上什么都不动，会以为没生效而反复按 —— 每次按都真发一次请求。
   */
  const [searchPending, setSearchPending] = useState(false);
  /**
   * 这次取树"是不是全给了"的一句话说明（手机端一次多拿几层时才可能出现）。
   *
   * 它存在的理由：服务端会按忽略名单跳掉 node_modules 这类目录、也会在条目超配额时裁剪。
   * 这两件事**必须让用户看见** —— 否则他看到的就是一棵"少了几个目录"的树，
   * 而以为那就是项目全貌。跳依赖目录与"没取全"是两件事，措辞也分开。
   */
  const [treeSummary, setTreeSummary] = useState<string | null>(null);
  // 全量刷新时递增，强制 UncontrolledTreeEnvironment 重建以清除内部 currentItems/viewState 残留
  const [treeKey, setTreeKey] = useState(0);
  const [selectedItems, setSelectedItems] = useState<TreeItemIndex[]>([]);
  const downloadDragStarted = useRef(false);
  const [contextMenu, setContextMenu] = useState<{
    x: number;
    y: number;
    path: string;
    absolutePath?: string;
    workspaceId?: string;
    name: string;
    isDir: boolean;
    copiedKind?: "relative" | "absolute";
  } | null>(null);
  const [copyingPath, setCopyingPath] = useState(false);
  const explorerScopeRef = useRef(0);
  // 菜单中的路径属于打开菜单时的工作区，切换后不能交给新工作区的操作回调。
  useLayoutEffect(() => {
    setContextMenu(null);
    setError(null);
    return () => { explorerScopeRef.current += 1; };
  }, [projectId, conversationId, request, onOpenInExplorer]);
  const environmentRef = useRef<TreeEnvironmentRef<FileTreeItemData, never> | null>(null);
  // 结果列表容器。键盘上下选中的那条要跟着滚进可视区，否则用 ↑↓ 选到列表外的项时看不见。
  const searchListRef = useRef<HTMLDivElement | null>(null);
  const searchInputRef = useRef<HTMLInputElement | null>(null);
  const searchDebounceRef = useRef<number | null>(null);
  /**
   * 搜索请求的序号，用来丢弃过期响应。输入一变、或又发了一次搜索，先前那次的结果就不作数。
   *
   * 没有它就有这条：输入「inde」回车（请求在飞）→ 接着敲成「index」→ 那次响应回来，
   * 列表挂出来的却是「inde」的命中，而输入框里写着「index」。点下去打开的是**上一个词**
   * 命中的文件 —— 正是这次要修的毛病换了个样子重现。
   */
  const searchSeqRef = useRef(0);
  const searchRequestRef = useRef<AbortController | null>(null);

  /**
   * 作废"当前这一次"搜索：还在飞的响应回来会被丢掉，界面也不再显示"搜索中"。
   *
   * 改词、刷树都算改换了前提，都要走这里 —— 三处各写一遍 `searchSeqRef.current += 1`
   * 迟早会漏掉一处，而漏掉的那处表现出来的正是这次要修的那类毛病（过期的东西挂在屏幕上）。
   */
  const invalidateSearch = useCallback(() => {
    searchSeqRef.current += 1;
    searchRequestRef.current?.abort();
    searchRequestRef.current = null;
    setSearchPending(false);
  }, []);

  const cancelScheduledSearch = useCallback(() => {
    if (searchDebounceRef.current === null) return;
    window.clearTimeout(searchDebounceRef.current);
    searchDebounceRef.current = null;
  }, []);

  /**
   * 换了项目 / 会话就等于换了工作区，上一个工作区的搜索结果（路径、"已打开"标记）在这里没有意义。
   *
   * 项目切换时整个页面本来就会卸载重挂（ProjectLayout 在 project.id 不匹配时只渲染"加载项目中"，
   * 不渲染 Outlet），会话切换却**不会** —— 树那边对此是有准备的（见下面 provider 重建那段注释），
   * 所以搜索状态得自己清。还在飞的那次搜索也要一并作废，否则它会把旧工作区的结果挂上来。
   */
  useEffect(() => {
    cancelScheduledSearch();
    invalidateSearch();
    setSearchResults(null);
    setSearchQuery("");
    return () => { searchRequestRef.current?.abort(); };
  }, [projectId, conversationId, invalidateSearch, cancelScheduledSearch]);

  const showError = useCallback((message: string) => {
    setError(message);
  }, []);

  const fetchDir = useCallback(
    (path: string): Promise<TreeResponse> => {
      const params = new URLSearchParams();
      if (path) params.set("path", path);
		if (conversationId) params.set("conversationId", conversationId);
      if (copyAbsolutePath) params.set("includeAbsolutePath", "true");
      else params.set("includeWorkspaceId", "true");
      if (uploadToSelection) params.set("pathSeparator", "slash");
      return request<TreeResponse>(
        `/api/projects/${projectId}/fs/tree?${params.toString()}`
      );
    },
    [projectId, request, conversationId, copyAbsolutePath, uploadToSelection]
  );

  const currentProviderRef = useRef<FileTreeProvider | null>(null);
  const provider = useMemo(() => {
    const next = new FileTreeProvider(
      fetchDir,
      (loading) => { if (currentProviderRef.current === next) setLoading(loading); },
      (message) => { if (currentProviderRef.current === next) showError(message); },
      (listing) => {
        if (currentProviderRef.current !== next) return;
        setTreeSummary(treeSummaryText(listing));
        onWorkspaceLoaded?.(listing.workspaceId);
      },
    );
    return next;
  }, [fetchDir, onWorkspaceLoaded, showError]);

  // 展开状态可以跨工作区恢复，上传所用的选中项只属于当前工作区。
  useLayoutEffect(() => {
    currentProviderRef.current = provider;
    setTreeSummary(null);
    if (resolveUploadTargetRef) {
      resolveUploadTargetRef.current = (itemId) => {
        const entry = provider.getItem(itemId)?.data;
        return entry && { dirPath: uploadDirectory(entry), workspaceId: entry.workspaceId, itemPath: entry.path };
      };
    }
    const environment = environmentRef.current;
    if (uploadToSelection && environment?.viewState[TREE_ID]?.selectedItems?.length) {
      environment.selectItems([], TREE_ID);
    }
    return () => {
      currentProviderRef.current = null;
      if (resolveUploadTargetRef) resolveUploadTargetRef.current = null;
    };
  }, [provider, resolveUploadTargetRef, uploadToSelection]);

  // 补拉「环境认为已展开、但缓存里还没内容」的目录，见 provider.restoreExpandedDirs。
  const restoreExpandedDirs = useCallback(
    async (skipPath?: string) => {
      if (currentProviderRef.current !== provider) return;
      const expanded = environmentRef.current?.viewState[TREE_ID]?.expandedItems ?? [];
      if (expanded.length === 0) return;
      await provider.restoreExpandedDirs(expanded, skipPath);
    },
    [provider]
  );

  // 初始加载根目录。provider 被重建（切换项目/会话）时同样走这里：新缓存里只有根目录，
  // 之前展开过的目录会变成空壳，所以根目录拉完再按展开状态补拉一次。
  useEffect(() => {
    void provider
      .loadChildren("", "root")
      .then(() => restoreExpandedDirs());
  }, [provider, restoreExpandedDirs]);

  /**
   * 收敛环境的焦点与选中项。
   *
   * 定点刷新不会重建环境，因此删除/改名之后 viewState 里可能残留指向已不存在条目的
   * focusedItem / selectedItems；而 react-complex-tree 的热键是拿它直接查
   * environment.items 的（回车 → onPrimaryAction、F2 → 重命名），命中环境里还留着的
   * 旧条目就会去打开 / 重命名一个已经被删掉的文件。这里把它们挪到仍然存在的条目上。
   *
   * 延时到宏任务：环境写入新条目是异步的（onDidChangeTreeData → getTreeItems →
   * writeItems），必须等它落地后再改视图状态，否则拿到的是还没更新的 items。
   */
  const settleEnvironmentSelection = useCallback(
    (dirPath: string, preferPath?: string) => {
      window.setTimeout(() => {
        if (currentProviderRef.current !== provider) return;
        const environment = environmentRef.current;
        const state = environment?.viewState[TREE_ID];
        if (!environment || !state) return;
        // 环境里的 items 只增不减，判存活要以数据源为准
        const alive = (id: TreeItemIndex) => provider.getItem(String(id)) !== undefined;
        const selected = state.selectedItems ?? [];
        const keptSelected = selected.filter(alive);
        if (keptSelected.length !== selected.length) {
          environment.selectItems(keptSelected, TREE_ID);
        }
        // 只在焦点确实指向已消失的条目时才动它；没有焦点时交给环境自己初始化。
        if (state.focusedItem === undefined || alive(state.focusedItem)) return;
        // 落点：改名后的新路径（改名时传进来）→ 仍被选中的条目 →
        // 刚刷新的目录里第一个条目 → 该目录本身
        const parentIndex = treeItemIndex(dirPath);
        const preferredIndex = preferPath === undefined ? undefined : treeItemIndex(preferPath);
        const fallback =
          (preferredIndex !== undefined && alive(preferredIndex) ? preferredIndex : undefined) ??
          keptSelected[0] ??
          provider.getItem(parentIndex)?.children?.[0] ??
          (dirPath ? parentIndex : undefined);
        if (fallback !== undefined && environment.items[fallback] !== undefined) {
          environment.focusItem(fallback, TREE_ID, false);
        }
      }, 0);
    },
    [provider]
  );

  /**
   * 刷新文件树：
   * - 传 dirPath：只重新拉取该目录的子项。展开状态由 UncontrolledTreeEnvironment
   *   自己保管，只要不重建它，其余目录的展开状态与滚动位置都不会丢。
   *   preferPath 是刷新后希望保持焦点的路径（如改名后的新路径）。
   * - 不传：全量刷新（工具栏「刷新」），清缓存并重建环境，展开状态会重置。
   */
  const refreshTree = useCallback(
    (dirPath?: string, preferPath?: string) => {
      // 结果列表是**某一刻**树快照上的命中：新建/改名/删除之后它列的路径可能已经不存在，
      // 点下去只会得到一个"文件不存在"。刷了树就把它撤掉，让用户重搜一次。
      cancelScheduledSearch();
      setSearchResults(null);
      invalidateSearch(); // 顺手作废还在飞的那次搜索，免得它把旧结果又挂回来
      if (dirPath === undefined) {
        provider.refreshAll();
        setError(null);
        setTreeSummary(null);
        setSelectedItems([]);
        setTreeKey((k) => k + 1);
        void provider.loadChildren("", "root", true);
        return;
      }
      void provider
        .refreshDir(dirPath, treeItemIndex(dirPath))
        .then(() => settleEnvironmentSelection(dirPath, preferPath));
    },
    [provider, settleEnvironmentSelection, invalidateSearch, cancelScheduledSearch]
  );

  // 暴露刷新方法给父组件
  useEffect(() => {
    if (refreshRef) {
      refreshRef.current = refreshTree;
    }
    return () => {
      if (refreshRef) refreshRef.current = null;
    };
  }, [provider, refreshRef, refreshTree]);

  // 自动清除错误
  useEffect(() => {
    if (!error) return;
    const timer = setTimeout(() => setError(null), 5000);
    return () => clearTimeout(timer);
  }, [error]);

  // 点击外部关闭右键菜单
  useEffect(() => {
    if (!contextMenu) return;
    const close = () => setContextMenu(null);
    const closeOnContextMenu = (e: MouseEvent) => {
      e.preventDefault();
      setContextMenu(null);
    };
    document.addEventListener("click", close);
    document.addEventListener("contextmenu", closeOnContextMenu);
    const timer = contextMenu.copiedKind ? window.setTimeout(close, 1000) : undefined;
    return () => {
      document.removeEventListener("click", close);
      document.removeEventListener("contextmenu", closeOnContextMenu);
      window.clearTimeout(timer);
    };
  }, [contextMenu]);

  async function copyMenuPath(event: React.MouseEvent, kind: "relative" | "absolute") {
    event.stopPropagation();
    if (!contextMenu || copyingPath) return;
    const path = kind === "absolute" ? contextMenu.absolutePath : contextMenu.path;
    if (!path) return;
    setCopyingPath(true);
    const copied = await copyToClipboard(path);
    setCopyingPath(false);
    setContextMenu((current) => {
      if (current !== contextMenu) return current;
      return copied ? { ...current, copiedKind: kind } : null;
    });
    if (!copied) showError("复制路径失败");
  }

  // 打开搜索结果里的第 index 条。列表不关 —— 用户接下来多半还要切到别的匹配项上。
  const openSearchResult = useCallback(
    (index: number) => {
      const entry = searchResults?.entries[index];
      if (!entry) return;
      setSearchResults({ ...searchResults, activeIndex: index });
      onFileSelect(entry.path, entry.name, searchResults?.workspaceId);
      // 点一条不可聚焦的 div 会把焦点从输入框带走，↑↓/回车随后就没反应了 ——
      // 用完这个列表的人正是要接着切下一条的，所以把焦点还回去。
      // 触屏上不还：还了会弹出软键盘，而手机端点开文件后整棵树随即被推进去（白弹一次）。
      const el = searchInputRef.current;
      if (el && window.matchMedia?.("(hover: hover)").matches !== false) el.focus();
    },
    [searchResults, onFileSelect]
  );

  // 移动高亮项，到头回卷。
  const moveSearchActive = useCallback((delta: number) => {
    setSearchResults((prev) => {
      if (!prev || prev.entries.length === 0) return prev;
      const len = prev.entries.length;
      return { ...prev, activeIndex: (prev.activeIndex + delta + len) % len };
    });
  }, []);

  // 搜索
  const handleSearch = useCallback(async (openSingleResult = true) => {
    const query = searchQuery.trim();
    if (!query) {
      setSearchResults(null);
      return;
    }
    const seq = ++searchSeqRef.current;
    searchRequestRef.current?.abort();
    const controller = new AbortController();
    searchRequestRef.current = controller;
    setSearchPending(true);
    try {
      const params = new URLSearchParams({ query });
      if (conversationId) params.set("conversationId", conversationId);
      if (copyAbsolutePath) params.set("includeAbsolutePath", "true");
      else params.set("includeWorkspaceId", "true");
      if (uploadToSelection) params.set("pathSeparator", "slash");
      const workspaceId = provider.getItem("root")?.data.workspaceId;
      if (workspaceId) params.set("workspaceId", workspaceId);
      const res = await request<SearchResponse>(
        `/api/projects/${projectId}/fs/search?${params.toString()}`,
        { signal: controller.signal }
      );
      // 等这段时间里词被改过、或又搜过一次：这份结果已经不是用户要看的了，丢掉。
      if (seq !== searchSeqRef.current || controller.signal.aborted) return;
      if (provider !== currentProviderRef.current || workspaceId !== provider.getItem("root")?.data.workspaceId) return;
      if (uploadToSelection && (!workspaceId || res.workspaceId !== workspaceId)) {
        throw new Error("工作区已切换，请刷新文件树后重试。");
      }
      const entries = res.entries || [];
      if (entries.length === 0) {
        setSearchResults(null);
        if (openSingleResult) showError("未找到匹配的文件");
        else setError(null);
        return;
      }
      // 只命中一条就直接打开：没有"挑哪一个"的问题，多一次点击纯属仪式感。
      // 命中多条则列出来让用户自己挑 —— 直接打开第一条正是以前那个毛病的来源。
      const only = entries[0];
      if (openSingleResult && entries.length === 1 && only) {
        setSearchResults(null);
        onFileSelect(only.path, only.name, res.workspaceId);
        setError(null); // 上一次"未找到"的红条不能留在屏幕上，这次明明找到了
        return;
      }
      setSearchResults({ query, entries, workspaceId: res.workspaceId, activeIndex: 0 });
      setError(null);
    } catch (err) {
      if (seq !== searchSeqRef.current || controller.signal.aborted) return;
      setSearchResults(null);
      showError(err instanceof Error ? err.message : "搜索失败");
    } finally {
      // 只有"这一趟仍是最新的一趟"时才由它收尾；否则收尾权在更新那趟（或改词/刷树）手上，
      // 这里清掉会把它们的"搜索中"也一并抹掉。
      if (searchRequestRef.current === controller) {
        searchRequestRef.current = null;
        if (!controller.signal.aborted) setSearchPending(false);
      }
    }
  }, [searchQuery, projectId, request, onFileSelect, showError, conversationId, copyAbsolutePath, provider, uploadToSelection]);

  // 输入停止后立即更新匹配列表。实时搜索只展示结果，不能因为输入时恰好唯一命中就擅自跳转文件。
  useEffect(() => {
    cancelScheduledSearch();
    invalidateSearch();
    setSearchResults(null);
    if (!searchQuery.trim()) return;
    searchDebounceRef.current = window.setTimeout(() => {
      searchDebounceRef.current = null;
      void handleSearch(false);
    }, LIVE_SEARCH_DEBOUNCE_MS);
    return cancelScheduledSearch;
  }, [searchQuery, handleSearch, invalidateSearch, cancelScheduledSearch]);

  // 键盘操作都挂在输入框上（焦点一直在那儿）：↑↓ 换选中项，回车打开，Esc 收起。
  const handleSearchKeyDown = useCallback(
    (e: React.KeyboardEvent<HTMLInputElement>) => {
      if (e.key === "Enter") {
        e.preventDefault();
        // 列表开着时回车是"打开高亮那条"，没开才是"搜一次"。
        // 搜索不受取树的 loading 影响（两条链路互不依赖），所以这里不再等它 ——
        // 否则展开一个目录的那几秒里，回车会静悄悄什么都不做。
        if (searchResults) openSearchResult(searchResults.activeIndex);
        else {
          cancelScheduledSearch();
          void handleSearch();
        }
        return;
      }
      // Esc 排在最前：它要管的是"列表开着"和"搜索还在飞"两种状态，而下面那行
      // `if (!searchResults) return` 会把第二种挡在外面 —— 在飞时按 Esc 就成了没反应，
      // 几百毫秒后列表照样冒出来。
      if (e.key === "Escape") {
        // 没东西可取消时别吞掉 Esc（树那边可能还有别的用途）。
        if (!searchResults && !searchPending && searchDebounceRef.current === null) return;
        e.preventDefault();
        // "我不要这个列表了"：光把已摆出来的收起来不够，在飞的那次也得作废。
        invalidateSearch();
        cancelScheduledSearch();
        setSearchResults(null);
        return;
      }
      if (!searchResults) return;
      if (e.key === "ArrowDown") {
        e.preventDefault();
        moveSearchActive(1);
      } else if (e.key === "ArrowUp") {
        e.preventDefault();
        moveSearchActive(-1);
      }
    },
    [searchResults, searchPending, handleSearch, openSearchResult, moveSearchActive, invalidateSearch, cancelScheduledSearch]
  );

  // 键盘换行后把选中项滚进可视区。`block: "nearest"` 保证已经在视野里时不动。
  useEffect(() => {
    if (!searchResults) return;
    const active = searchListRef.current?.querySelector<HTMLElement>("[data-active='true']");
    active?.scrollIntoView({ block: "nearest" });
  }, [searchResults]);

  // 刷新
  const handleRefresh = useCallback(() => {
    if (onRefresh) onRefresh();
    else refreshTree();
  }, [onRefresh, refreshTree]);

  const toolbarUploadTarget = (): FileUploadTarget | { error: string } => {
    const [first, ...others] = uploadToSelection ? selectedItems : [];
    const source = provider.getItem(String(first ?? "root"))?.data;
    if (!source) return { error: "所选条目已失效，请重新选择上传位置" };
    const dirPath = uploadDirectory(source);
    for (const index of others) {
      const entry = provider.getItem(String(index))?.data;
      if (!entry || entry.workspaceId !== source.workspaceId) return { error: "所选条目已失效，请重新选择上传位置" };
      if (dirPath !== uploadDirectory(entry)) return { error: "所选条目指向多个目录，请选定一个上传位置" };
    }
    return { dirPath, workspaceId: source.workspaceId };
  };
  const uploadTarget = toolbarUploadTarget();
  const awaitingUploadWorkspace = !("error" in uploadTarget) && !uploadTarget.workspaceId;

  const rootWorkspace = provider.getItem("root")?.data.workspaceId;
  const canMove = !!onMove && !!rootWorkspace && !readOnly && !moveBlocked;
  const moveSources = (index: TreeItemIndex): FileMoveSource[] => {
    const selection = environmentRef.current?.viewState[TREE_ID]?.selectedItems ?? [];
    const items = selection.includes(index) ? selection : [index];
    return topLevelMoveSources(items.flatMap((id) => {
      const entry = provider.getItem(String(id))?.data;
      return entry?.path && entry.workspaceId === rootWorkspace ? [entry] : [];
    }));
  };
  const resolveMoveDirectory = (target: EventTarget | null) => {
    if (!(target instanceof Element)) return;
    if (target.closest("[data-file-move-root]")) return provider.getItem("root")?.data;
    const row = target.closest("[data-rct-item-container]");
    const item = row?.querySelector("[data-rct-item-id]")?.getAttribute("data-rct-item-id");
    const entry = item ? provider.getItem(item)?.data : undefined;
    const title = row?.querySelector<HTMLElement>("[data-file-upload-path]");
    return entry?.isDir && !entry.unreadable && entry.workspaceId === title?.dataset.fileUploadWorkspace ? entry : undefined;
  };
  const expandMoveDirectory = useCallback((path: string) => {
    const index = treeItemIndex(path);
    const environment = environmentRef.current;
    if (currentProviderRef.current !== provider || !environment?.items[index]?.isFolder) return;
    if (!environment.viewState[TREE_ID]?.expandedItems?.includes(index)) environment.expandItem(index, TREE_ID);
  }, [provider]);
  const moveDrag = useFileTreeDrag(canMove, provider, treeKey, resolveMoveDirectory, expandMoveDirectory,
    (sources, target) => {
      if (sources.some(({ path, workspaceId, isDir }) => {
        const entry = provider.getItem(treeItemIndex(path))?.data;
        return !entry || entry.workspaceId !== workspaceId || entry.isDir !== isDir;
      })) {
        setError("部分拖拽条目已失效，请重新选择。");
        return;
      }
      onMove?.(sources, target);
    });

  return (
    <div className="file-tree-container" onDragEnter={moveDrag.over} onDragOver={moveDrag.over}
      onDragLeave={moveDrag.leave} onDrop={moveDrag.drop} onDragEnd={moveDrag.reset}>
      {/* 树头：标题与操作钮一行（方案B 卡片化改版）。手机页自带「项目文件」标题胶囊，
          所以 .mobile-files 下只藏标题文字、保留操作钮 —— 藏整行会让手机端失去新建与刷新。 */}
      <div className="file-tree-head">
        <span className="file-tree-title" data-file-move-root={moveDrag.dragging ? "true" : undefined}
          data-file-move-active={moveDrag.hoveredPath === "" ? "true" : undefined}>
          {moveDrag.dragging ? "移到项目根目录" : "项目文件"}
        </span>
        <div className="file-tree-head-actions">
          {!readOnly && <>
            {onUpload && <button
              type="button"
              className="file-tree-action"
              onClick={() => {
                const target = toolbarUploadTarget();
                if ("error" in target) setError(target.error);
                else onUpload(target);
              }}
              disabled={uploading || awaitingUploadWorkspace}
              title={"error" in uploadTarget ? uploadTarget.error : awaitingUploadWorkspace ? "请先加载文件树以确认上传工作区" : uploadTarget.dirPath ? `上传文件到 ${uploadTarget.dirPath}` : "上传文件到项目根目录"}
              aria-label="上传文件"
            ><TreeActionIcon name="upload" /></button>}
            <button type="button" className="file-tree-action" onClick={() => onCreateFile("", provider.getItem("root")?.data.workspaceId)} title="新建文件" aria-label="新建文件"><TreeActionIcon name="new-file" /></button>
            <button type="button" className="file-tree-action" onClick={() => onCreateDir("", provider.getItem("root")?.data.workspaceId)} title="新建目录" aria-label="新建目录"><TreeActionIcon name="new-folder" /></button>
          </>}
          <button
            type="button"
            className="file-tree-refresh"
            onClick={handleRefresh}
            // 减少动态效果时图标不转，状态要靠文字兜底：悬停提示与读屏都能听出「正在加载」。
            // 用「加载」而不是「刷新」：这个 loading 同时覆盖目录展开等加载，不只工具栏刷新。
            title={loading ? "正在加载…" : "刷新"}
            aria-busy={loading}
            disabled={loading}
          >
            <TreeActionIcon name="refresh" />
          </button>
        </div>
      </div>
      <div className="file-tree-toolbar">        <div className="file-tree-search">
          <input
            type="text"
            placeholder="搜索文件..."
            ref={searchInputRef}
            // 输入框 + 下方结果列表 = 一个 combobox：键盘的 ↑↓/回车都落在输入框上，
            // 选中项通过 aria-activedescendant 指出去（列表项本身不可聚焦）。
            role="combobox"
            aria-expanded={searchResults !== null}
            // 列表没摆出来时这个 id 在文档里不存在，别留一个指空的 aria-controls。
            aria-controls={searchResults ? SEARCH_LIST_ID : undefined}
            aria-autocomplete="list"
            aria-activedescendant={
              searchResults ? `${SEARCH_OPTION_ID_PREFIX}${searchResults.activeIndex}` : undefined
            }
            value={searchQuery}
            onChange={(e) => {
              setSearchQuery(e.target.value);
            }}
            onKeyDown={handleSearchKeyDown}
          />
        </div>
      </div>

      {/* 搜索在飞时的一行说明。`/fs/search` 是全树遍历、服务端没给它预算，慢是正常的；
          没有这一行，用户会以为回车没生效而反复按。 */}
      {searchPending && (
        <p className="file-tree-search-pending" role="status">搜索中…</p>
      )}

      {/* 搜索命中的文件列表。以前这里直接把第一条打开、其余匹配无从查看，
          用户只能反复改关键词一个个试。列表不随打开动作关闭 —— 要的就是在结果之间来回切。 */}
      {searchResults && (
        <div className="file-tree-search-results">
          <div className="file-tree-search-results-head">
            {/* 拆成两个 span：窄侧栏下被截掉的应该是关键词（它自己就在上面的输入框里），
                而不是"几个匹配"这句真正要读的信息。 */}
            <span className="file-tree-search-results-query">「{searchResults.query}」</span>
            <span className="file-tree-search-results-count">{searchResultSummary(searchResults.entries.length)}</span>
            <span className="file-tree-search-results-hint">↑↓ 选择 · 回车打开</span>
            <button
              type="button"
              className="file-tree-search-results-close"
              onClick={() => setSearchResults(null)}
              title="关闭结果列表"
              aria-label="关闭结果列表"
            >
              ×
            </button>
          </div>
          <div
            className="file-tree-search-results-list"
            id={SEARCH_LIST_ID}
            ref={searchListRef}
            role="listbox"
            aria-label="匹配的文件"
          >
            {searchResults.entries.map((entry, index) => {
              const active = index === searchResults.activeIndex;
              return (
                <div
                  key={entry.path}
                  id={`${SEARCH_OPTION_ID_PREFIX}${index}`}
                  role="option"
                  aria-selected={active}
                  data-active={active ? "true" : undefined}
                  className={`file-tree-search-result ${active ? "active" : ""}`}
                  // 路径会按侧栏宽度截断，而"同名文件靠哪条目录区分"全靠这一行 —— 给全路径备着。
                  title={entry.path}
                  onClick={() => openSearchResult(index)}
                  onContextMenu={(e) => {
                    e.preventDefault();
                    // 必须 stopPropagation：下面那个 document 上的 contextmenu 监听是"关菜单"用的，
                    // 让它跑到就会把刚开的菜单立刻关掉（树里的行也是这么处理的）。
                    e.stopPropagation();
                    // 与树里的行共用一套菜单：右键一条搜索结果该和右键树里的文件一样。
                    // 桌面端正式版抑制了 WebView2 的默认右键菜单（main.tsx），
                    // 不接这套菜单的话这里右键**完全没反应**。
                    setContextMenu({
                      x: e.clientX,
                      y: e.clientY,
                      path: entry.path,
                      absolutePath: entry.absolutePath,
                      workspaceId: searchResults.workspaceId,
                      name: entry.name,
                      isDir: false,
                    });
                  }}
                  onMouseEnter={() => {
                    // 鼠标划过就跟着改高亮，否则 ↑↓ 的选中项和鼠标下面的那条会错位。
                    if (!active) setSearchResults((prev) => (prev ? { ...prev, activeIndex: index } : prev));
                  }}
                >
                  <FileIcon iconKey={getFileIcon(entry)} size={15} />
                  <span className="file-tree-search-result-name">
                    {splitSearchMatch(entry.name, searchResults.query).map((part, i) =>
                      part.hit ? (
                        <mark key={i} className="file-tree-search-result-hit">{part.text}</mark>
                      ) : (
                        <span key={i}>{part.text}</span>
                      )
                    )}
                  </span>
                  {activePath === entry.path && <span className="file-tree-search-result-open">已打开</span>}
                  <span className="file-tree-search-result-dir">{getDirPath(entry.path) || "项目根目录"}</span>
                </div>
              );
            })}
          </div>
        </div>
      )}

      {error && (
        <div className="file-tree-error" role="alert">
          <span>{error}</span>
          <button onClick={() => setError(null)}>×</button>
        </div>
      )}

      {/* 取树时被隐藏/裁掉的部分要说出来。看不到这句的用户会以为这棵树就是项目全貌，
          而实际上 node_modules 这类目录被跳过了。 */}
      {treeSummary && <p className="file-tree-summary" role="status">{treeSummary}</p>}

      {/* 右键菜单挂在整个树容器上，而不是挂在标题那段文字上。
          树的行结构是 <div data-rct-item-container><箭头/><button data-rct-item-id>标题</button></div>：
          标题（.file-tree-item）只是按钮里的一段内容，宽度只到文字末尾，而按钮、箭头、
          行的内边距与缩进都在它外面。以前 handler 挂在标题上，所以只有右键正好落在文字上
          才有反应，文字右边一点点、箭头、行尾空白全都点不出来。这里统一在容器接收，
          再用被点中的行反查条目 —— 整条（含内边距与缩进）都能右键。 */}
      <div
        className="file-tree-body"
        ref={moveDrag.bodyRef}
        aria-keyshortcuts={canMove ? "Control+Shift+M" : undefined}
        onKeyDown={(event) => {
          if (!canMove || !event.ctrlKey || !event.shiftKey || event.code !== "KeyM") return;
          if (event.target instanceof Element && event.target.closest("input, textarea")) return;
          const index = environmentRef.current?.viewState[TREE_ID]?.focusedItem;
          if (index === undefined) return;
          const sources = moveSources(index);
          if (!sources.length) return;
          event.preventDefault();
          onMove?.(sources);
        }}
        onClick={uploadToSelection ? (e) => {
          if (selectedItems.length && e.target instanceof Element && !e.target.closest("[data-rct-item-container]")) {
            environmentRef.current?.selectItems([], TREE_ID);
          }
        } : undefined}
        onContextMenu={(e) => {
          const target = e.target as HTMLElement | null;
          // 改名时行里是输入框，那里的右键该留给它自己（粘贴等）。
          if (!target || target.closest("input, textarea")) return;
          const row = target.closest("[data-rct-item-container]");
          if (!row) return; // 树下面的空白不是条目，不弹条目菜单
          const id = row.querySelector("[data-rct-item-id]")?.getAttribute("data-rct-item-id");
          if (id == null) return;
          // 以数据源为准：环境里的条目只增不减，被删掉的旧行仍可能挂在 DOM 上。
          const entry = provider.getItem(id)?.data;
          if (!entry) return;
          const title = row.querySelector<HTMLElement>("[data-file-upload-path]");
          if (entry.workspaceId !== title?.dataset.fileUploadWorkspace) return;
          e.preventDefault();
          e.stopPropagation();
          setContextMenu({
            x: e.clientX,
            y: e.clientY,
            path: entry.path,
            absolutePath: entry.absolutePath,
            workspaceId: entry.workspaceId,
            name: entry.name,
            isDir: entry.isDir,
          });
        }}
      >
        <UncontrolledTreeEnvironment
          key={treeKey}
          ref={environmentRef}
          dataProvider={provider}
          // 文件侧栏较窄，显式保留清晰的层级缩进。
          renderDepthOffset={16}
          {...(onDragDownload && onDownload ? { renderItem: ({ item, depth, children, title, context, arrow }) => (
            <li {...context.itemContainerWithChildrenProps} className={context.isSelected ? "rct-tree-item-li rct-tree-item-li-selected" : "rct-tree-item-li"}>
              <div {...context.itemContainerWithoutChildrenProps} className="rct-tree-item-title-container"
                style={{ "--depthOffset": (depth + 1) * 16 + "px" } as CSSProperties}>
                {arrow}
                {context.isRenaming
                  ? <div {...context.interactiveElementProps as HTMLAttributes<HTMLDivElement>} className="rct-tree-item-button">{title}</div>
                  : <button {...context.interactiveElementProps as ButtonHTMLAttributes<HTMLButtonElement>} type="button" className="rct-tree-item-button">{title}</button>}
                {!context.isRenaming && rootWorkspace && item.data.workspaceId === rootWorkspace && !item.data.unreadable && (
                  <button
                    type="button"
                    className="file-tree-download-handle"
                    draggable
                    title="拖到桌面或资源管理器下载，点击可选择保存位置"
                    aria-label={"下载 " + item.data.name}
                    onPointerDown={() => { downloadDragStarted.current = false; }}
                    onKeyDown={(event) => {
                      if (event.key === "Enter" || event.key === " ") event.stopPropagation();
                    }}
                    onClick={(event) => {
                      event.stopPropagation();
                      if (event.detail && downloadDragStarted.current) return;
                      onDownload({ ...item.data, workspaceId: rootWorkspace });
                    }}
                    onDragStart={(event) => {
                      event.preventDefault();
                      event.stopPropagation();
                      downloadDragStarted.current = true;
                      onDragDownload({ ...item.data, workspaceId: rootWorkspace });
                    }}
                  >
                    <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.4" aria-hidden="true">
                      <path d="M8 2v8m-3-3 3 3 3-3M3 10v4h10v-4" strokeLinecap="round" strokeLinejoin="round" />
                    </svg>
                  </button>
                )}
              </div>
              {children}
            </li>
          ) } satisfies TreeRenderProps<FileTreeItemData> : {})}
          getItemTitle={(item) => item.data.name}
          viewState={{}}
          canRename={!readOnly}
          canReorderItems={false}
          canDropOnFolder={false}
          canDragAndDrop={false}
          onSelectItems={uploadToSelection ? setSelectedItems : undefined}
          onCollapseItem={uploadToSelection ? (item) => {
            const prefix = `${item.data.path}/`;
            const visibleSelection = selectedItems.filter((index) => !treeItemPath(String(index)).startsWith(prefix));
            if (visibleSelection.length !== selectedItems.length) {
              environmentRef.current?.selectItems(visibleSelection, TREE_ID);
            }
          } : undefined}
          onPrimaryAction={(item) => {
            // 环境里的 items 只增不减：被删掉的条目可能还留着旧引用，
            // 这里以数据源为准，避免回车打开一个已经不存在的文件。
            if (!item) return;
            const entry = provider.getItem(String(item.index))?.data;
            if (!entry || entry.isDir || entry.workspaceId !== item.data.workspaceId) return;
            onFileSelect(entry.path, entry.name, entry.workspaceId);
          }}
          onExpandItem={(item) => {
            // item 是 TreeItem<FileTreeItemData> 对象
            if (item.data.isDir) {
              const children = item.children || [];
              // 无子项时加载；已有子项时直接复用（刷新通过右键菜单）
              if (children.length === 0) {
                void provider
                  .loadChildren(item.data.path, String(item.index))
                  // 展开的目录里可能还记着更深的展开项（曾经展开过后折叠了祖先，
                  // 环境里仍留在 expandedItems 里），顺手把那些空壳一起补上。
                  .then(() => restoreExpandedDirs(item.data.path));
              }
            }
          }}
          renderItemTitle={({ item, title, context }) => {
            const isFocused = context.isSelected || context.isFocused;
            return (
              <div
                className={`file-tree-item ${isFocused ? "selected" : ""}`}
                draggable={canMove && item.data.workspaceId === rootWorkspace}
                onDragStart={(event) => moveDrag.start(event, moveSources(item.index))}
                data-file-move-active={moveDrag.hoveredPath === item.data.path ? "true" : undefined}
                data-file-upload-directory={uploadDirectory(item.data)}
                data-file-upload-path={item.data.path}
                data-file-upload-workspace={item.data.workspaceId}
                data-file-upload-active={dropPath === item.data.path ? "true" : undefined}
              >
                <span className="file-tree-item-icon">
                  <FileIcon iconKey={item.data.icon} expanded={item.data.isDir && context.isExpanded} size={16} />
                </span>
                <span className="file-tree-item-name">{title}</span>
                {/* 读不到的目录必须说出来：不说它就和空目录长得一模一样。
                    文字而不是图标 —— 一个没有图例的小角标在手机上等于没写。
                    ⚠️ 解释只放在**这个角标**里，不要塞进 `getItemTitle`：
                    那个返回值同时被当成行内可见标签用，塞进去会变成
                    「locked（这个目录读不到）  读不到」——同一句话说两遍。 */}
                {item.data.unreadable && <span className="file-tree-item-unreadable" title="这个目录读不到">读不到</span>}
              </div>
            );
          }}
          renderItemArrow={({ item, context }) => {
            if (!item.data.isDir) return <span className="file-tree-arrow-spacer" />;
            return (
              <span
                className={`file-tree-arrow ${context.isExpanded ? "expanded" : ""}`}
                {...context.arrowProps}
              >
                <svg viewBox="0 0 16 16" aria-hidden="true"><path d="m6 4 4 4-4 4" /></svg>
              </span>
            );
          }}
        >
          <Tree treeId={TREE_ID} rootItem="root" treeLabel="文件浏览器" />
        </UncontrolledTreeEnvironment>
      </div>

      {/* 右键菜单 */}
      {contextMenu && (
        <div
          className="file-tree-context-menu"
          style={{
            left: Math.max(0, Math.min(contextMenu.x, window.innerWidth - 160)),
            top: Math.max(0, Math.min(contextMenu.y, window.innerHeight - 320)),
          }}
        >
          {contextMenu.isDir && !readOnly && (
            <>
              {onUpload && <button disabled={uploading} onClick={() => {
                onUpload({ dirPath: contextMenu.path, workspaceId: contextMenu.workspaceId });
                setContextMenu(null);
              }}>上传文件到此目录</button>}
              <button
                onClick={() => {
                  onCreateFile(contextMenu.path, contextMenu.workspaceId);
                  setContextMenu(null);
                }}
              >
                新建文件
              </button>
              <button
                onClick={() => {
                  onCreateDir(contextMenu.path, contextMenu.workspaceId);
                  setContextMenu(null);
                }}
              >
                新建目录
              </button>
            </>
          )}
          {contextMenu.isDir && (
            <button
              onClick={() => {
                refreshTree(contextMenu.path);
                setContextMenu(null);
              }}
            >
              刷新目录
            </button>
          )}
          {!contextMenu.isDir && (
            <button
              onClick={() => {
                onFileSelect(contextMenu.path, contextMenu.name, contextMenu.workspaceId);
                setContextMenu(null);
              }}
            >
              打开
            </button>
          )}
          {onOpenInExplorer && contextMenu.workspaceId && (
            <button
              type="button"
              onClick={() => {
                const workspaceId = contextMenu.workspaceId;
                if (!workspaceId) return;
                const scope = explorerScopeRef.current;
                setContextMenu(null);
                void onOpenInExplorer(contextMenu.path, workspaceId).catch((error: unknown) => {
                  if (scope !== explorerScopeRef.current) return;
                  showError(typeof error === "string" ? error : "无法在资源管理器中打开。");
                });
              }}
            >
              在资源管理器中打开
            </button>
          )}
          {onDownload && rootWorkspace && contextMenu.workspaceId === rootWorkspace && (
            <button type="button" onClick={() => {
              onDownload({ ...contextMenu, workspaceId: rootWorkspace });
              setContextMenu(null);
            }}>下载到本机…</button>
          )}
          {onMove && !readOnly && (
            <button type="button" disabled={!canMove} onClick={() => {
              const sources = moveSources(treeItemIndex(contextMenu.path));
              setContextMenu(null);
              if (sources.length) onMove(sources);
            }}>移动到…</button>
          )}
          {!readOnly && (
            <button
              onClick={() => {
                onRename(contextMenu.path, contextMenu.name, contextMenu.workspaceId);
                setContextMenu(null);
              }}
            >
              重命名
            </button>
          )}
          {!readOnly && (
            <button
              className="danger"
              onClick={() => {
                onDelete(contextMenu.path, contextMenu.name, contextMenu.isDir, contextMenu.workspaceId);
                setContextMenu(null);
              }}
            >
              删除
            </button>
          )}
          <div className="file-tree-context-menu-separator" />
          <button type="button" disabled={copyingPath} onClick={(event) => void copyMenuPath(event, "relative")}>
            {contextMenu.copiedKind === "relative"
              ? (copyAbsolutePath ? "已复制相对路径" : "已复制路径")
              : (copyAbsolutePath ? "复制相对路径" : "复制路径")}
          </button>
          {copyAbsolutePath && (
            <button
              type="button"
              disabled={copyingPath || !contextMenu.absolutePath}
              onClick={(event) => void copyMenuPath(event, "absolute")}
            >
              {contextMenu.copiedKind === "absolute" ? "已复制绝对路径" : "复制绝对路径"}
            </button>
          )}
          {!contextMenu.isDir && (
            <button
              onClick={() => {
                if (onAddToChat) {
                  onAddToChat(contextMenu.path);
                } else {
                  sessionStorage.setItem(ADD_TO_CHAT_KEY, contextMenu.path);
                  window.location.href = `/projects/${projectId}/conversations?addFile=true`;
                }
                setContextMenu(null);
              }}
            >
              添加到对话
            </button>
          )}
        </div>
      )}
    </div>
  );
}
