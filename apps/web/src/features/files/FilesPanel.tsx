import { useCallback, useEffect, useImperativeHandle, useLayoutEffect, useMemo, useRef, useState, type Ref, type SetStateAction } from "react";
import { ProjectFileTree, type FileUploadTarget, type ResolveTreeUploadTarget } from "./ProjectFileTree";
import { FileViewer, type FileViewerMedia } from "./FileViewer";
import { FileEditor } from "./FileEditor";
import { FileTabs } from "./FileTabs";
import type { FileContent, FileInfo, OpenFile, TreeResponse } from "./file-model";
import { detectLanguage, getBaseName, getDirPath, isEditableFile, validateFileName } from "./file-model";
import { formatSize } from "../../lib/format-size";
import { getPreviewKind, isTextPreview } from "./source-language";
import { contentOmittedFrom } from "./mobile-fs-request";
import { FileIcon } from "./FileIcon";
import { useCodeFontSize } from "./useCodeFontSize";
import { useProjectDownload } from "./use-project-download";
import { droppedFiles, uploadFiles, type UploadResult } from "./file-upload";
import { FileMoveDialog } from "./FileMoveDialog";
import { canMoveTo, isPathAtOrBelow, moveDestination, remapPathAfterChanges, validMoveResults, type FileMove, type FileMoveResult, type FileMoveSource } from "./file-move";
import type { NavigationGuard } from "../../components/ProjectLayout";
import "../../files.css";
import "./code-file-view.css";

interface FilesPanelProps {
  projectId: string;
  conversationId?: string;
  copyAbsolutePath?: boolean;
  runner: string;
  request: <T>(path: string, init?: RequestInit) => Promise<T>;
  isWorkspaceOccupied: boolean;
  onAddToChat?: (path: string) => void;
  onOpenInExplorer?: (path: string, workspaceId: string) => Promise<unknown>;
  nativeDownload?: boolean;
  registerNavigationGuard: (guard: NavigationGuard | null) => void;
  onRefreshTree?: () => void;
  // 进入面板时自动打开的文件（相对项目根的路径）。用于从其它页面深链跳到某个文件，
  // 例如优化建议卡片的「查看文件」。只在挂载后消费一次。
  initialPath?: string | null;
  // initialPath 被消费后回调，让持有方清掉它（避免下次进入又打开同一个文件）。
  onInitialPathConsumed?: () => void;
  // 手机端才传的两个能力，见 FileViewer 的 props 说明。
  media?: FileViewerMedia;
  disableDownload?: boolean;
  /**
   * 手机端布局。它决定三件事：编辑器开软换行 + 软键盘避让、不给下载入口、
   * 以及"保存"按钮不带 Ctrl+S 后缀（手机上没有那个键）。
   */
  mobile?: boolean;
  ref?: Ref<FilesPanelHandle>;
}

/**
 * 让外层（手机页）能替安卓返回键"退一层"。
 *
 * 面板内部的"文件列表 ⇄ 查看器"是它自己的状态，外层看不见；而返回键的顺序是
 * 目录 → 视图 → 最小化。把这件事暴露成一个方法，比在外层猜一个布尔量再回传进去可靠：
 * 面板永远是那个知道"现在还有没有上一层"的地方。
 */
export interface FilesPanelHandle {
  /** 退出查看器回到文件列表。返回 false 表示已经在文件列表上（外层该退整个视图了）。 */
  showTree: () => boolean;
}

const MAX_OPEN_TABS = 10;
const MAX_FILE_MOVES_PER_REQUEST = 100;
const EMPTY_OPEN_FILES: OpenFile[] = [];
const workspaceChangedMessage = "工作区已切换，请刷新文件树后重试。";

function isPossibleRenameTarget(path: string, destination: string): boolean {
  return isPathAtOrBelow(path.toUpperCase(), destination.toUpperCase());
}

interface MoveFeedback {
  undo: boolean;
  results: FileMoveResult[];
  retry: FileMove[];
  recovery?: { requestId: string; moves: FileMove[]; missing?: boolean };
}

interface WorkspaceMoves {
  history: FileMove[][];
  feedback?: MoveFeedback;
}

function moveAffectsPath(moves: FileMove[], path: string, includeDescendants = false): boolean {
  const affects = (other: string) => isPossibleRenameTarget(path, other) || (includeDescendants && isPossibleRenameTarget(other, path));
  return moves.some(({ oldPath, targetDir }) => affects(oldPath) || affects(moveDestination(oldPath, targetDir)));
}

type FileDropTarget = (FileUploadTarget & { itemPath?: string }) | { dirPath: null; itemPath?: never; workspaceId?: never };

const unavailableDropTargetMessage = "目标条目已失效，请在文件树加载后重新拖入";

function fileDropTarget(target: EventTarget | null, resolveTarget: ResolveTreeUploadTarget | null): FileDropTarget {
  // 箭头、缩进与行内留白都属于该条目，但在 react-complex-tree 中不在标题节点里。
  const row = target instanceof Element ? target.closest("[data-rct-item-container]") : null;
  if (!row) {
    const workspaceId = resolveTarget?.("root")?.workspaceId;
    return !workspaceId ? { dirPath: null } : { dirPath: "", workspaceId };
  }
  const itemId = row.querySelector("[data-rct-item-id]")?.getAttribute("data-rct-item-id");
  const entry = itemId ? resolveTarget?.(itemId) : undefined;
  const title = row.querySelector<HTMLElement>("[data-file-upload-directory]");
  // 工作区切换或刷新期间，旧行可能还留在 DOM 上。命中旧行时阻止上传。
  if (!entry || !entry.workspaceId ||
      entry.dirPath !== title?.dataset.fileUploadDirectory || entry.workspaceId !== title?.dataset.fileUploadWorkspace) {
    return { dirPath: null };
  }
  return entry;
}

export function FilesPanel({
  projectId,
  conversationId,
  copyAbsolutePath,
  runner,
  request,
  isWorkspaceOccupied,
  onAddToChat,
  onOpenInExplorer,
  nativeDownload,
  registerNavigationGuard,
  onRefreshTree,
  initialPath,
  onInitialPathConsumed,
  media,
  disableDownload,
  mobile,
  ref,
}: FilesPanelProps) {
	const workspaceQuery = conversationId ? `conversationId=${encodeURIComponent(conversationId)}` : "";
	// 记忆化：它被三个提交回调写在依赖里，每次渲染都换新函数会让那三个回调白重建，
	// 也让「依赖列表」失去意义（submitDelete 曾经因此漏了它）。
	const withWorkspace = useCallback(
		(path: string, workspaceId?: string) => {
      const query = [workspaceQuery, workspaceId ? `workspaceId=${encodeURIComponent(workspaceId)}` : ""].filter(Boolean).join("&");
      return query ? `${path}${path.includes("?") ? "&" : "?"}${query}` : path;
    },
		[workspaceQuery]
	);
  const { fontSize, increase, decrease, canIncrease, canDecrease } = useCodeFontSize();
  const treeContext = useMemo(() => ({ projectId, conversationId, request }), [projectId, conversationId, request]);
  const [loadedWorkspace, setLoadedWorkspace] = useState<{ context: typeof treeContext; id?: string }>();
  const workspaceId = loadedWorkspace?.context === treeContext ? loadedWorkspace.id : undefined;
  const onWorkspaceLoaded = useCallback((id?: string) => {
    setLoadedWorkspace((current) => current?.context === treeContext && current.id === id ? current : { context: treeContext, id });
  }, [treeContext]);
  const tabScope = JSON.stringify([projectId, workspaceId ?? null, workspaceId ? null : conversationId ?? null]);
  const tabScopeRef = useRef(tabScope);
  const [tabsByWorkspace, setTabsByWorkspace] = useState(() => new Map<string, OpenFile[]>());
  const openFiles = tabsByWorkspace.get(tabScope) ?? EMPTY_OPEN_FILES;
  const allTabsRef = useRef(tabsByWorkspace);
  allTabsRef.current = tabsByWorkspace;
  const setOpenFiles = useCallback((update: SetStateAction<OpenFile[]>) => {
    setTabsByWorkspace((current) => {
      const previous = current.get(tabScope) ?? EMPTY_OPEN_FILES;
      const files = typeof update === "function" ? update(previous) : update;
      if (files === previous) return current;
      const next = new Map(current);
      if (files.length) next.set(tabScope, files);
      else next.delete(tabScope);
      return next;
    });
  }, [tabScope]);
  const [activeFilePath, setActiveFilePath] = useState<string | null>(null);
  const [editingFile, setEditingFile] = useState<string | null>(null);
  const [showNewFileDialog, setShowNewFileDialog] = useState<{
    dirPath: string;
    workspaceId?: string;
    type: "file" | "dir";
  } | null>(null);
  const [newFileName, setNewFileName] = useState("");
  const [showRenameDialog, setShowRenameDialog] = useState<{
    path: string;
    name: string;
    workspaceId?: string;
  } | null>(null);
  const [renameValue, setRenameValue] = useState("");
  const [moveSelection, setMoveSelection] = useState<FileMoveSource[] | null>(null);
  const [workspaceMoves, setWorkspaceMoves] = useState(() => new Map<string, WorkspaceMoves>());
  const moveState = workspaceMoves.get(tabScope);
  const moveFeedback = moveState?.feedback;
  const moveRecovery = moveFeedback?.recovery;
  const [moveActivity, setMoveActivity] = useState<"moving" | "checking" | null>(null);
  const moving = moveActivity !== null;
  const moveInFlight = useRef<{ scope: string; moves: FileMove[] } | null>(null);
  const [showDeleteConfirm, setShowDeleteConfirm] = useState<{
    path: string;
    name: string;
    isDir: boolean;
    workspaceId?: string;
  } | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [isSaving, setIsSaving] = useState(false);
  const [uploadProgress, setUploadProgress] = useState<{ completed: number; total: number } | null>(null);
  const [uploadResult, setUploadResult] = useState<UploadResult | null>(null);
  const [dropTarget, setDropTarget] = useState<FileDropTarget | null>(null);
  const resolveUploadTargetRef = useRef<ResolveTreeUploadTarget | null>(null);
  const uploadInputRef = useRef<HTMLInputElement | null>(null);
  const uploadSelectionRef = useRef<{
    target: FileUploadTarget;
    projectId: string;
    conversationId?: string;
    request: FilesPanelProps["request"];
  } | null>(null);
  const uploadControllerRef = useRef<AbortController | null>(null);
  const occupiedRef = useRef(isWorkspaceOccupied);
  occupiedRef.current = isWorkspaceOccupied;
  const [pendingDiscard, setPendingDiscard] = useState<{ files: OpenFile[]; proceed: () => void; cancel?: () => void } | null>(null);
  const [mobileView, setMobileView] = useState<"tree" | "editor">("tree");
  const [openingFile, setOpeningFile] = useState<{ path: string; name: string } | null>(null);
  const openSelectionRef = useRef(0);
  // 返回键要能"退一层"，但"现在到底有没有上一层"只有这里知道 ——
  // 外层拿不到 mobileView，也不该去猜一个布尔量再回传进来。
  useImperativeHandle(ref, () => ({
    showTree: () => {
      if (mobileView === "tree") return false;
      openSelectionRef.current += 1;
      setOpeningFile(null);
      setMobileView("tree");
      return true;
    },
  }), [mobileView]);
  // 刷新文件树：只重新拉取发生变化的目录，避免整棵树折叠、丢失滚动位置
  const treeRefreshRef = useRef<((dirPath?: string, preferPath?: string) => void) | null>(null);
  const dialogRef = useRef<HTMLElement | null>(null);
  const dialogOpenerRef = useRef<HTMLElement | null>(null);
  // 同一请求可以被重复点选，selection 记录它现在代表的最后一次选择。
  const pendingOpens = useRef(new Map<string, { scope: string; path: string; selection: number; pathUnresolved?: boolean }>());
  const renameTargets = useRef(new Map<string, string>());
  const savingRef = useRef(false);
  // 删除确认的「删除」按钮是默认焦点（回车即确认），且弹窗在请求返回前不会关闭；
  // 双击、连按回车都会再触发一次 submitDelete，这里用 ref 做同步的防重复提交
  // （与上面的 savingRef 同一套路）。
  const deleteInFlightRef = useRef(false);

  // 用 ref 跟踪 openFiles 最新值，避免陈旧闭包问题
  const openFilesRef = useRef(openFiles);
  openFilesRef.current = openFiles;
  const editingFileRef = useRef(editingFile);
  editingFileRef.current = editingFile;

  const readOnly = isWorkspaceOccupied;
  const projectDownload = useProjectDownload(projectId, conversationId);
  const transfer = nativeDownload ? projectDownload.transfer : null;
  const activeFile = openFiles.find((f) => f.path === activeFilePath) || null;
  const activeDialog = showNewFileDialog ? "create" : showRenameDialog ? "rename" : showDeleteConfirm ? "delete" : moveSelection ? "move" : pendingDiscard ? "discard" : null;

  useLayoutEffect(() => {
    if (tabScopeRef.current === tabScope) return;
    tabScopeRef.current = tabScope;
    // 快速切回同一工作区时，重新点击文件应发起新的读取。
    pendingOpens.current.clear();
    openSelectionRef.current += 1;
    editingFileRef.current = null;
    setOpeningFile(null);
    setActiveFilePath(null);
    setEditingFile(null);
    setShowNewFileDialog(null);
    setShowRenameDialog(null);
    setShowDeleteConfirm(null);
    setMoveSelection(null);
    setPendingDiscard(null);
    setMobileView("tree");
    setError(null);
    uploadSelectionRef.current = null;
    uploadControllerRef.current?.abort();
    uploadControllerRef.current = null;
    setUploadProgress(null);
    setUploadResult(null);
    setDropTarget(null);
  }, [tabScope]);

  const checkFileWorkspace = useCallback((expectedWorkspace?: string) => {
    if (tabScopeRef.current !== tabScope) return false;
    if (expectedWorkspace && expectedWorkspace === workspaceId) return true;
    setError(workspaceChangedMessage);
    return false;
  }, [tabScope, workspaceId]);

  const viewerRequest = useCallback(<T,>(url: string, init?: RequestInit) => (
    request<T>(workspaceId ? `${url}${url.includes("?") ? "&" : "?"}workspaceId=${encodeURIComponent(workspaceId)}` : url, init)
  ), [request, workspaceId]);

  // 切换项目、会话或传输通道时停止旧批次，旧结果不进入新工作区。
  useEffect(() => {
    setUploadProgress(null);
    setUploadResult(null);
    setDropTarget(null);
    return () => {
      uploadSelectionRef.current = null;
      uploadControllerRef.current?.abort();
      uploadControllerRef.current = null;
    };
  }, [projectId, conversationId, request]);

  const startUpload = useCallback(async (files: File[], { dirPath, workspaceId }: FileUploadTarget) => {
    if (moveInFlight.current) return;
    if (files.length === 0) return;
    if (occupiedRef.current || uploadControllerRef.current) {
      setError(occupiedRef.current ? "工作区正被占用，暂时无法上传文件" : "请等待当前上传完成");
      return;
    }
    const controller = new AbortController();
    uploadControllerRef.current = controller;
    setUploadResult(null);
    setUploadProgress({ completed: 0, total: files.length });
    try {
      const result = await uploadFiles({
        files, dirPath, workspaceId, mobile, signal: controller.signal,
        endpoint: withWorkspace(`/api/projects/${projectId}/fs/write`),
        request: (path, init) => {
          if (occupiedRef.current) throw new Error("工作区正被占用，暂时无法上传文件");
          return request(path, init);
        },
        onProgress: (completed) => {
          if (!controller.signal.aborted) setUploadProgress({ completed, total: files.length });
        },
      });
      if (!controller.signal.aborted) {
        setUploadResult(result);
        if (!result.workspaceChanged && result.uploaded.length > 0 && tabScopeRef.current === tabScope) treeRefreshRef.current?.(dirPath);
      }
    } catch (err) {
      if (!controller.signal.aborted) setError(err instanceof Error ? err.message : "上传失败");
    } finally {
      if (uploadControllerRef.current === controller) {
        uploadControllerRef.current = null;
        setUploadProgress(null);
      }
    }
  }, [mobile, projectId, request, tabScope, withWorkspace]);

  const chooseUpload = useCallback((target: FileUploadTarget) => {
    if (moveInFlight.current) return;
    if (occupiedRef.current || uploadControllerRef.current) return;
    if (!target.workspaceId) {
      setError("无法确认上传工作区，请刷新文件树后重试。");
      return;
    }
    uploadSelectionRef.current = { target, projectId, conversationId, request };
    uploadInputRef.current?.click();
  }, [mobile, projectId, conversationId, request]);

  const requestDiscard = useCallback((files: OpenFile[], proceed: () => void, cancel?: () => void) => {
    if (moveInFlight.current) {
      cancel?.();
      return;
    }
    const dirtyFiles = files.filter((file) => file.isDirty);
    if (dirtyFiles.length === 0) {
      proceed();
      return;
    }
    setPendingDiscard({ files: dirtyFiles, proceed, cancel });
  }, []);

  const hasDirtyFiles = [...tabsByWorkspace.values()].some((files) => files.some((file) => file.isDirty));

  useEffect(() => {
    if (!hasDirtyFiles && !moving) {
      registerNavigationGuard(null);
      return;
    }
    registerNavigationGuard((proceed, cancel) => requestDiscard([...allTabsRef.current.values()].flat(), proceed, cancel));
    return () => registerNavigationGuard(null);
  }, [hasDirtyFiles, moving, registerNavigationGuard, requestDiscard]);

  useEffect(() => {
    if (!hasDirtyFiles && !moving) return;
    const warnBeforeUnload = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = "";
    };
    window.addEventListener("beforeunload", warnBeforeUnload);
    return () => window.removeEventListener("beforeunload", warnBeforeUnload);
  }, [hasDirtyFiles, moving]);

  const closeActiveDialog = useCallback(() => {
    setShowNewFileDialog(null);
    setShowRenameDialog(null);
    setShowDeleteConfirm(null);
    setMoveSelection(null);
    // ESC / 点遮罩 = 取消放弃，用户的未保存编辑照旧留着
    pendingDiscard?.cancel?.();
    setPendingDiscard(null);
  }, [pendingDiscard]);

  useEffect(() => {
    if (!activeDialog) return;
    if (!dialogOpenerRef.current) {
      dialogOpenerRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    }
    const dialog = dialogRef.current;
    const focusableSelector = 'button:not(:disabled), input:not(:disabled), [tabindex]:not([tabindex="-1"])';
    // 默认焦点的优先级：显式标记 data-autofocus（删除确认里的「删除」按钮，回车即确认）
    // → 输入框（新建 / 重命名弹窗，回车即提交）→ 第一个可聚焦按钮。
    // 顺序不能省：右上角关闭按钮在 DOM 里排在输入框前面，若直接用 "input, button"
    // 会按文档序命中「x」，默认焦点被抢走，回车就变成了取消。
    const focusFirst = () => {
      const target =
        dialog?.querySelector<HTMLElement>("[data-autofocus]:not(:disabled)") ??
        dialog?.querySelector<HTMLElement>("input:not(:disabled)") ??
        dialog?.querySelector<HTMLElement>("button:not(:disabled)");
      target?.focus();
    };
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") { event.preventDefault(); closeActiveDialog(); return; }
      if (event.key !== "Tab" || !dialog) return;
      const focusable = [...dialog.querySelectorAll<HTMLElement>(focusableSelector)];
      if (focusable.length === 0) return;
      const first = focusable[0];
      const last = focusable[focusable.length - 1];
      if (event.shiftKey && document.activeElement === first) { event.preventDefault(); last.focus(); }
      else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first.focus(); }
    };
    requestAnimationFrame(focusFirst);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("keydown", onKeyDown);
      // 焦点归还必须延后一帧。回车按下时浏览器对该次 keydown 的默认动作（激活「当时
      // 获得焦点」的元素）发生在监听器与微任务之后：若在这里同步把焦点还给触发按钮，
      // 紧接着的默认动作就会再点它一次——表现为回车提交后弹窗刚关又被重新打开。
      const opener = dialogOpenerRef.current;
      dialogOpenerRef.current = null;
      requestAnimationFrame(() => {
        if (opener?.isConnected) opener.focus();
      });
    };
  }, [activeDialog, closeActiveDialog]);

  const invalidateFileOpens = useCallback((path: string) => {
    let canceledSelection = false;
    for (const [key, pending] of pendingOpens.current) {
      if (pending.scope === tabScope && (pending.pathUnresolved || isPathAtOrBelow(pending.path, path))) {
        canceledSelection ||= pending.selection === openSelectionRef.current;
        pendingOpens.current.delete(key);
      }
    }
    if (tabScopeRef.current === tabScope) {
      setOpeningFile((current) => canceledSelection || (current && isPathAtOrBelow(current.path, path)) ? null : current);
    }
  }, [tabScope]);

  const readFilePreview = useCallback(async (path: string, name: string, targetWorkspace?: string,
    shouldRead: (resolvedPath: string) => boolean = () => true, canonicalize = false) => {
    const pathQuery = (value: string) => `path=${encodeURIComponent(value)}${mobile ? "" : "&pathSeparator=slash"}`;
    const stat = await request<FileInfo>(withWorkspace(`/api/projects/${projectId}/fs/stat?${pathQuery(path)}`, targetWorkspace));
    const resolvedPath = canonicalize && stat.path ? stat.path : path;
    const resolvedName = canonicalize && stat.path ? getBaseName(resolvedPath) : name;
    const previewKind = getPreviewKind(resolvedName, stat.isText, stat.mimeType, stat.size);
    let res: FileContent | null = null;
    let omitted: OpenFile["omitted"];
    if (shouldRead(resolvedPath) && isTextPreview(previewKind)) {
      try {
        res = await request<FileContent>(withWorkspace(`/api/projects/${projectId}/fs/read?${pathQuery(resolvedPath)}`, targetWorkspace));
      } catch (error) {
        const reason = contentOmittedFrom(error);
        if (!reason) throw error;
        omitted = reason;
      }
    }
    return { stat: res?.stat ?? stat, path: resolvedPath, name: resolvedName, previewKind, res, omitted };
  }, [mobile, projectId, request, withWorkspace]);

  const refreshRenamedPreview = useCallback(async (file: OpenFile, path: string, targetWorkspace: string | undefined, refresh: NonNullable<OpenFile["previewRefresh"]>) => {
    const name = getBaseName(path);
    try {
      const { stat, previewKind, res, omitted } = await readFilePreview(path, name, targetWorkspace, () => !file.contentLoaded);
      setOpenFiles((current) => current.map((tab) => {
        if (tab.tabId !== file.tabId || tab.path !== path || tab.previewRefresh !== refresh) return tab;
        const loaded = !tab.contentLoaded && res ? {
          content: res.content, originalContent: res.content, version: res.version,
          contentLoaded: true, editable: res.editable, readOnlyReason: res.readOnlyReason,
        } : {};
        return { ...tab, ...loaded, stat, previewKind, omitted, previewRefresh: undefined };
      }));
    } catch (error) {
      setOpenFiles((current) => current.map((tab) => tab.tabId === file.tabId && tab.path === path && tab.previewRefresh === refresh
        ? { ...tab, previewRefresh: { error: error instanceof Error ? error.message : "无法更新文件预览" } }
        : tab));
    }
  }, [readFilePreview, setOpenFiles]);

  // 打开文件
  const openFile = useCallback(
    async (path: string, name: string, targetWorkspace = workspaceId, canonicalize = false) => {
      if (!checkFileWorkspace(targetWorkspace)) return;
      const pathChanging = (candidate: string) => {
        const renameTarget = renameTargets.current.get(tabScope);
        if (renameTarget && isPossibleRenameTarget(candidate, renameTarget)) {
          setError("该路径正在重命名，请稍后再打开。");
          return true;
        }
        const moving = moveInFlight.current;
        if ((moving?.scope === tabScope && moveAffectsPath(moving.moves, candidate)) ||
          (moveRecovery && moveAffectsPath(moveRecovery.moves, candidate))) {
          setError("该路径的移动结果尚待确认，请核对后再打开。");
          return true;
        }
        return false;
      };
      if (pathChanging(path)) return;
      const openKey = JSON.stringify([tabScope, path]);
      // 如果已打开，切换到该标签
      const current = openFilesRef.current;
      const existing = current.find((f) => f.path === path);
      if (existing) {
        openSelectionRef.current += 1;
        setOpeningFile(null);
        setActiveFilePath(path);
        setMobileView("editor");
        return;
      }

      // 防止同一文件的并发请求
      const existingRequest = pendingOpens.current.get(openKey);
      if (existingRequest) {
        existingRequest.selection = ++openSelectionRef.current;
        setOpeningFile({ path, name });
        setMobileView("editor");
        return;
      }
      const tabId = ++openSelectionRef.current;
      const pending = { scope: tabScope, path, selection: tabId, pathUnresolved: canonicalize };
      pendingOpens.current.set(openKey, pending);
      setOpeningFile({ path, name });
      setMobileView("editor");

      const isCurrent = () => pendingOpens.current.get(openKey) === pending &&
        tabScopeRef.current === tabScope && openSelectionRef.current === pending.selection;
      try {
        let blocked = false;
        const preview = await readFilePreview(path, name, targetWorkspace, (resolvedPath) => {
          if (pendingOpens.current.get(openKey) !== pending) return false;
          pending.path = resolvedPath;
          pending.pathUnresolved = false;
          blocked = isCurrent() && pathChanging(resolvedPath);
          return !blocked && !openFilesRef.current.some((file) => file.path === resolvedPath);
        }, canonicalize);
        if (!isCurrent() || blocked) return;
        const { stat, previewKind, res, omitted, path: resolvedPath, name: resolvedName } = preview;
        if (openFilesRef.current.some((file) => file.path === resolvedPath)) {
          setActiveFilePath(resolvedPath);
          return;
        }
        const newFile: OpenFile = {
          tabId,
          path: resolvedPath,
          name: resolvedName,
          content: res?.content ?? "",
          originalContent: res?.content ?? "",
          version: res?.version ?? "",
          language: detectLanguage(resolvedName),
          isDirty: false,
          stat,
          previewKind,
          contentLoaded: Boolean(res),
          omitted,
          editable: res?.editable,
          readOnlyReason: res?.readOnlyReason,
        };

        // 超出上限且无可关闭的干净标签时拒绝打开
        if (openFilesRef.current.length >= MAX_OPEN_TABS) {
          const hasCleanClosable = openFilesRef.current.some(
            (f) => !f.isDirty && f.path !== resolvedPath
          );
          if (!hasCleanClosable) {
            setError("标签数已达上限，请先保存或关闭某个标签");
            return;
          }
        }

        setOpenFiles((prev) => {
          if (prev.some((file) => file.path === resolvedPath)) return prev;
          // 超出上限时自动关闭最早未修改的标签
          let files = [...prev];
          if (files.length >= MAX_OPEN_TABS) {
            const oldestClean = files.find((f) => !f.isDirty && f.path !== resolvedPath);
            if (oldestClean) {
              files = files.filter((f) => f.path !== oldestClean.path);
            }
          }
          return [...files, newFile];
        });
        setActiveFilePath(resolvedPath);
        setMobileView("editor");
      } catch (err) {
        if (isCurrent()) {
          setError(err instanceof Error ? err.message : "无法打开文件");
        }
      } finally {
        if (pendingOpens.current.get(openKey) === pending) {
          pendingOpens.current.delete(openKey);
          if (tabScopeRef.current === tabScope && openSelectionRef.current === pending.selection) setOpeningFile(null);
        }
      }
    },
    [checkFileWorkspace, moveRecovery, readFilePreview, setOpenFiles, tabScope, workspaceId]
  );

  // 深链打开指定文件（如优化建议卡片的「查看文件」）。只消费一次：打开后通知持有方清掉，
  // 否则下次回到文件页会再次自动打开同一个文件。
  const initialPathConsumedRef = useRef<string | null>(null);
  useEffect(() => {
    const target = initialPath?.trim();
    if (!target || initialPathConsumedRef.current === target || !workspaceId) return;
    initialPathConsumedRef.current = target;
    const name = target.split(/[\\/]/).pop() || target;
    void openFile(target, name, workspaceId, !mobile);
    onInitialPathConsumed?.();
  }, [initialPath, mobile, openFile, onInitialPathConsumed, workspaceId]);

  // 关闭标签
  const closeTab = useCallback(
    (path: string) => {
      const file = openFilesRef.current.find((item) => item.path === path);
      if (!file) return;
      requestDiscard([file], () => {
        if (tabScopeRef.current !== tabScope) return;
        setOpenFiles((prev) => prev.filter((f) => f.path !== path));
        setActiveFilePath((prevActive) => {
          if (prevActive !== path) return prevActive;
          const current = openFilesRef.current.filter((f) => f.path !== path);
          if (current.length > 0) {
            const idx = openFilesRef.current.findIndex((f) => f.path === path);
            return current[Math.min(idx, current.length - 1)]?.path || null;
          }
          return null;
        });
        if (editingFileRef.current === path) setEditingFile(null);
      });
    },
    [requestDiscard, setOpenFiles, tabScope]
  );

  // 关闭其他标签
  const closeOthers = useCallback(
    (path: string) => {
      const toClose = openFilesRef.current.filter((file) => file.path !== path);
      requestDiscard(toClose, () => {
        if (tabScopeRef.current !== tabScope) return;
        setOpenFiles((prev) => prev.filter((f) => f.path === path));
        setActiveFilePath(path);
        if (editingFileRef.current && editingFileRef.current !== path) setEditingFile(null);
      });
    },
    [requestDiscard, setOpenFiles, tabScope]
  );

  // 关闭所有标签
  const closeAll = useCallback(() => {
    requestDiscard(openFilesRef.current, () => {
      if (tabScopeRef.current !== tabScope) return;
      setOpenFiles([]);
      setActiveFilePath(null);
      setEditingFile(null);
    });
  }, [requestDiscard, setOpenFiles, tabScope]);

  // 关闭左侧标签
  const closeLeft = useCallback(
    (path: string) => {
      const current = openFilesRef.current;
      const idx = current.findIndex((f) => f.path === path);
      if (idx <= 0) return;
      const toClose = current.slice(0, idx);
      requestDiscard(toClose, () => {
        if (tabScopeRef.current !== tabScope) return;
        const closedPaths = new Set(toClose.map((file) => file.path));
        setOpenFiles((prev) => prev.filter((file) => !closedPaths.has(file.path)));
        if (editingFileRef.current && closedPaths.has(editingFileRef.current)) setEditingFile(null);
        setActiveFilePath((prevActive) => prevActive && closedPaths.has(prevActive) ? path : prevActive);
      });
    },
    [requestDiscard, setOpenFiles, tabScope]
  );

  // 关闭右侧标签
  const closeRight = useCallback(
    (path: string) => {
      const current = openFilesRef.current;
      const idx = current.findIndex((f) => f.path === path);
      if (idx < 0 || idx >= current.length - 1) return;
      const toClose = current.slice(idx + 1);
      requestDiscard(toClose, () => {
        if (tabScopeRef.current !== tabScope) return;
        const closedPaths = new Set(toClose.map((file) => file.path));
        setOpenFiles((prev) => prev.filter((file) => !closedPaths.has(file.path)));
        if (editingFileRef.current && closedPaths.has(editingFileRef.current)) setEditingFile(null);
        setActiveFilePath((prevActive) => prevActive && closedPaths.has(prevActive) ? path : prevActive);
      });
    },
    [requestDiscard, setOpenFiles, tabScope]
  );

  // 进入编辑模式
  const enterEditMode = useCallback(() => {
    const currentActive = openFilesRef.current.find(
      (f) => f.path === activeFilePath
    );
    if (currentActive && currentActive.contentLoaded && currentActive.editable !== false && isEditableFile(currentActive.stat) && !readOnly) {
      setEditingFile(currentActive.path);
    }
  }, [activeFilePath, readOnly]);

  // 编辑器内容变更
  const handleEditorChange = useCallback(
    (content: string) => {
      if (tabScopeRef.current !== tabScope) return;
      const currentEditing = editingFileRef.current;
      if (!currentEditing) return;
      setOpenFiles((prev) =>
        prev.map((f) =>
          f.path === currentEditing
            ? { ...f, content, isDirty: content !== f.originalContent }
            : f
        )
      );
    },
    [setOpenFiles, tabScope]
  );

  // 保存文件
  const saveFile = useCallback(async () => {
    if (savingRef.current || moveInFlight.current || readOnly || !checkFileWorkspace(workspaceId)) return;
    const currentEditing = editingFileRef.current;
    if (!currentEditing) return;
    if (moveRecovery && moveAffectsPath(moveRecovery.moves, currentEditing)) {
      setError("该文件的移动结果尚待确认，请核对后再保存。");
      return;
    }
    const file = openFilesRef.current.find((f) => f.path === currentEditing);
    if (!file || file.editable === false) return;
    if (file.movePathUnconfirmed) {
      setError("文件位置无法确认，请从文件树重新打开后再保存。");
      return;
    }

    savingRef.current = true;
    setIsSaving(true);

    try {
      const result = await request<{ version: string }>(withWorkspace(`/api/projects/${projectId}/fs/write`, workspaceId), {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ path: file.path, content: file.content, expectedVersion: file.version }),
      });
      setOpenFiles((prev) =>
        prev.map((f) =>
          f.tabId === file.tabId
            ? {
                ...f,
                originalContent: file.content,
                version: result.version,
                isDirty: f.content !== file.content,
              }
            : f
        )
      );
      if (tabScopeRef.current === tabScope) {
        const savedTab = openFilesRef.current.find((f) => f.tabId === file.tabId);
        if (savedTab?.content === file.content) {
          setEditingFile((path) => path === savedTab.path ? null : path);
        }
      }
    } catch (err) {
      if (tabScopeRef.current !== tabScope) return;
      const status = (err as Error & { status?: number }).status;
      if (status === 409) {
        setError(err instanceof Error ? err.message : "文件已被修改，请重新加载后再保存");
      } else {
        setError(err instanceof Error ? err.message : "保存失败");
      }
    } finally {
      savingRef.current = false;
      setIsSaving(false);
    }
  }, [checkFileWorkspace, moveRecovery, projectId, readOnly, request, setOpenFiles, tabScope, withWorkspace, workspaceId]);

  // 取消编辑
  const cancelEdit = useCallback(() => {
    if (savingRef.current || tabScopeRef.current !== tabScope) return;
    const currentEditing = editingFileRef.current;
    if (!currentEditing) return;
    setOpenFiles((prev) =>
      prev.map((f) =>
        f.path === currentEditing
          ? { ...f, content: f.originalContent, isDirty: false }
          : f
      )
    );
    setEditingFile(null);
  }, [setOpenFiles, tabScope]);

  // 新建文件
  const handleCreateFile = useCallback((dirPath: string, workspaceId?: string) => {
    if (!checkFileWorkspace(workspaceId)) return;
    dialogOpenerRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    setShowNewFileDialog({ dirPath, workspaceId, type: "file" });
    setNewFileName("");
  }, [checkFileWorkspace]);

  // 新建目录
  const handleCreateDir = useCallback((dirPath: string, workspaceId?: string) => {
    if (!checkFileWorkspace(workspaceId)) return;
    dialogOpenerRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    setShowNewFileDialog({ dirPath, workspaceId, type: "dir" });
    setNewFileName("");
  }, [checkFileWorkspace]);

  // 提交新建
  const submitNewFile = useCallback(async () => {
    if (moveInFlight.current) return;
    if (!showNewFileDialog || !newFileName.trim() || !checkFileWorkspace(showNewFileDialog.workspaceId)) return;
    const nameError = validateFileName(newFileName);
    if (nameError) {
      setError(nameError);
      return;
    }
    try {
      const path = showNewFileDialog.dirPath
        ? `${showNewFileDialog.dirPath}/${newFileName.trim()}`
        : newFileName.trim();
      if (showNewFileDialog.type === "file") {
        await request(withWorkspace(`/api/projects/${projectId}/fs/write`, showNewFileDialog.workspaceId), {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ path, content: "", createOnly: true }),
        });
      } else {
        await request(withWorkspace(`/api/projects/${projectId}/fs/mkdir`, showNewFileDialog.workspaceId), {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ path }),
        });
      }
      if (tabScopeRef.current !== tabScope) return;
      setShowNewFileDialog((current) => current === showNewFileDialog ? null : current);
      treeRefreshRef.current?.(showNewFileDialog.dirPath);
    } catch (err) {
      if (tabScopeRef.current === tabScope) setError(err instanceof Error ? err.message : "创建失败");
    }
  }, [checkFileWorkspace, showNewFileDialog, newFileName, projectId, request, tabScope, withWorkspace]);

  const checkMovePaths = useCallback((...paths: string[]) => {
    const inProgress = moveInFlight.current;
    const affected = moveRecovery?.moves ?? (inProgress?.scope === tabScope ? inProgress.moves : undefined);
    if (!affected || !paths.some((path) => moveAffectsPath(affected, path, true))) return true;
    setError(moveRecovery ? "请先核对相关文件的移动结果，再修改路径。" : "相关文件正在移动，请稍后再修改路径。");
    return false;
  }, [moveRecovery, tabScope]);

  // 重命名
  const handleRename = useCallback((path: string, name: string, workspaceId?: string) => {
    if (!checkFileWorkspace(workspaceId) || !checkMovePaths(path)) return;
    dialogOpenerRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    setShowRenameDialog({ path, name, workspaceId });
    setRenameValue(name);
  }, [checkFileWorkspace, checkMovePaths]);

  const applyPathChanges = useCallback((changes: { oldPath: string; newPath: string }[], targetWorkspace?: string) => {
    if (!changes.length) return;
    const currentTabs = allTabsRef.current.get(tabScope) ?? EMPTY_OPEN_FILES;
    const unconfirmedPaths = new Set(currentTabs.filter((file) => file.movePathUnconfirmed).map((file) => file.path));
    const remap = (path: string) => unconfirmedPaths.has(path) ? path : remapPathAfterChanges(path, changes);
    for (const { oldPath, newPath } of changes) {
      if (oldPath !== newPath) invalidateFileOpens(oldPath);
    }
    const refresh: NonNullable<OpenFile["previewRefresh"]> = {};
    const changedTabs = currentTabs.filter((file) => {
      const nextPath = remap(file.path);
      return nextPath !== file.path && (getBaseName(nextPath) !== file.name || file.previewRefresh);
    });
    setOpenFiles((previous) => previous.map((file) => {
      if (file.movePathUnconfirmed) return file;
      const nextPath = remap(file.path);
      if (nextPath === file.path) return file;
      const name = getBaseName(nextPath);
      return {
        ...file,
        path: nextPath,
        name,
        language: detectLanguage(name),
        stat: { ...file.stat, path: nextPath, name },
        previewRefresh: name !== file.name || file.previewRefresh ? refresh : undefined,
      };
    }));
    for (const file of changedTabs) void refreshRenamedPreview(file, remap(file.path), targetWorkspace, refresh);
    if (tabScopeRef.current !== tabScope) return;
    setActiveFilePath((path) => path ? remap(path) : null);
    setEditingFile((path) => path ? remap(path) : null);
  }, [invalidateFileOpens, refreshRenamedPreview, setOpenFiles, tabScope]);

  const submitRename = useCallback(async () => {
    if (!showRenameDialog || !renameValue.trim() || !checkFileWorkspace(showRenameDialog.workspaceId)) return;
    if (renameTargets.current.has(tabScope) || moveInFlight.current) return;
    const nameError = validateFileName(renameValue);
    if (nameError) {
      setError(nameError);
      return;
    }
    const oldPath = showRenameDialog.path;
    const dir = getDirPath(oldPath);
    const newPath = dir ? `${dir}/${renameValue.trim()}` : renameValue.trim();
    if (!checkMovePaths(oldPath, newPath)) return;
    if (oldPath !== newPath) {
      if (openFilesRef.current.some((file) => isPathAtOrBelow(file.path, newPath))) {
        setError("目标路径下仍有打开的文件，请先关闭对应标签再重命名。");
        return;
      }
      for (const pending of pendingOpens.current.values()) {
        if (pending.scope === tabScope && isPathAtOrBelow(pending.path, newPath)) {
          setError("目标路径下有文件正在打开，请稍后重试。");
          return;
        }
      }
    }
    // 只把可能的大小写别名交给服务端，由目标目录决定这些名称是否等价。
    const openPaths = oldPath === newPath ? [] : [
      ...openFilesRef.current.map((file) => file.path),
      ...[...pendingOpens.current.values()].filter((pending) => pending.scope === tabScope).map((pending) => pending.path),
    ].filter((path) => isPossibleRenameTarget(path, newPath) && !isPathAtOrBelow(path, oldPath));
    renameTargets.current.set(tabScope, newPath);
    try {
      await request(withWorkspace(`/api/projects/${projectId}/fs/rename`, showRenameDialog.workspaceId), {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ oldPath, newPath, openPaths: openPaths.length ? openPaths : undefined }),
      });
      applyPathChanges([{ oldPath, newPath }], showRenameDialog.workspaceId);
      if (tabScopeRef.current !== tabScope) return;
      setShowRenameDialog((current) => current === showRenameDialog ? null : current);
      // 第二个参数：如果焦点原本在被改名的条目上，让它落到改名后的新路径上
      treeRefreshRef.current?.(getDirPath(newPath), newPath);
    } catch (err) {
      if (tabScopeRef.current === tabScope) setError(err instanceof Error ? err.message : "重命名失败");
    } finally {
      renameTargets.current.delete(tabScope);
    }
  }, [checkFileWorkspace, checkMovePaths, showRenameDialog, renameValue, projectId, request, applyPathChanges, tabScope, withWorkspace]);

  const loadMoveDirectories = useCallback(async (dir: string, signal: AbortSignal) => {
    const query = `path=${encodeURIComponent(dir)}&includeWorkspaceId=true&pathSeparator=slash`;
    const response = await request<TreeResponse>(withWorkspace(`/api/projects/${projectId}/fs/tree?${query}`, workspaceId), { signal });
    if (response.workspaceId !== workspaceId) throw new Error(workspaceChangedMessage);
    return response.entries.filter((entry) => entry.isDir);
  }, [projectId, request, withWorkspace, workspaceId]);

  const markUnconfirmedTabs = useCallback((moves: FileMove[]) => {
    if (!moves.length) return;
    let canceledSelection = false;
    for (const [key, pending] of pendingOpens.current) {
      if (pending.scope === tabScope && (pending.pathUnresolved || moveAffectsPath(moves, pending.path))) {
        canceledSelection ||= pending.selection === openSelectionRef.current;
        pendingOpens.current.delete(key);
      }
    }
    if (tabScopeRef.current === tabScope) {
      setOpeningFile((pending) => canceledSelection || (pending && moveAffectsPath(moves, pending.path)) ? null : pending);
    }
    setOpenFiles((files) => files.map((file) => moveAffectsPath(moves, file.path) ? { ...file, movePathUnconfirmed: true } : file));
  }, [setOpenFiles, tabScope]);

  const runFileMoves = useCallback(async (moves: FileMove[], mode: "move" | "undo" | "retry", recoveryId?: string) => {
    if (!moves.length || !workspaceId || !checkFileWorkspace(workspaceId) || moveInFlight.current) return;
    if (recoveryId ? recoveryId !== moveRecovery?.requestId : !!moveRecovery) return;
    if (!recoveryId && (occupiedRef.current || savingRef.current || renameTargets.current.has(tabScope) || deleteInFlightRef.current || uploadControllerRef.current)) {
      setError("当前工作区正在执行写入操作，请稍后再移动。");
      return;
    }
    moveInFlight.current = { scope: tabScope, moves };
    setMoveActivity(recoveryId ? "checking" : "moving");
    setMoveSelection(null);
    setError(null);
    const results: FileMoveResult[] = [];
    const refresh = new Map<string, string | undefined>();
    const retry: FileMove[] = [];
    const uncertain = new Set<string>();
    const unresolvedMoves: FileMove[] = [];
    let recovery: MoveFeedback["recovery"];
    const readReceipt = (id: string) => request<{ status: "complete" | "pending" | "missing"; results?: FileMoveResult[] }>(
      withWorkspace(`/api/projects/${projectId}/fs/move-result?requestId=${encodeURIComponent(id)}`, workspaceId),
      { signal: AbortSignal.timeout(5_000) },
    ).catch(() => undefined);
    const record = (chunk: FileMove[], reply: FileMoveResult[]) => {
      results.push(...reply);
      for (const [index, result] of reply.entries()) {
        if (!result.error || result.code === "already_in_target") continue;
        if (result.code === "move_unconfirmed") {
          uncertain.add(result.oldPath);
          unresolvedMoves.push(chunk[index]);
          refresh.set(getDirPath(result.oldPath), undefined);
          refresh.set(chunk[index].targetDir, undefined);
        } else if (result.code !== "source_changed" && result.version) {
          retry.push({ ...chunk[index], expected: result.version });
        }
      }
    };
    try {
      for (let start = 0; start < moves.length; start += MAX_FILE_MOVES_PER_REQUEST) {
        const chunk = moves.slice(start, start + MAX_FILE_MOVES_PER_REQUEST);
        if (tabScopeRef.current !== tabScope) {
          const remaining = moves.slice(start);
          retry.push(...remaining.filter((move) => move.expected));
          results.push(...remaining.map(({ oldPath }) => ({ oldPath, error: workspaceChangedMessage })));
          break;
        }
        if (start === 0 && recoveryId) {
          const receipt = await readReceipt(recoveryId);
          if (receipt?.status === "complete" && validMoveResults(receipt.results, chunk)) {
            record(chunk, receipt.results);
            break;
          }
          if (tabScopeRef.current === tabScope) {
            setError(receipt?.status === "missing" ? "服务端没有这次移动的记录，无法确认结果。" : "暂时无法确认移动结果，请稍后再核对。");
          }
          if (receipt?.status === "missing") {
            setWorkspaceMoves((current) => {
              const previous = current.get(tabScope);
              const feedback = previous?.feedback;
              if (!previous || !feedback?.recovery) return current;
              return new Map(current).set(tabScope, { ...previous, feedback: { ...feedback, recovery: { ...feedback.recovery, missing: true } } });
            });
          }
          return;
        }
        const openPaths = [
          ...(allTabsRef.current.get(tabScope) ?? EMPTY_OPEN_FILES).map((file) =>
            file.movePathUnconfirmed ? file.path : remapPathAfterChanges(file.path, results)),
          ...[...pendingOpens.current.values()].filter((pending) => pending.scope === tabScope)
            .map((pending) => remapPathAfterChanges(pending.path, results)),
        ];
        const requestId = globalThis.crypto?.randomUUID?.() ??
          `move-${Date.now()}-${Math.random().toString(36).slice(2)}-${Math.random().toString(36).slice(2)}`;
        try {
          const response = await request<{ results: FileMoveResult[] }>(withWorkspace(`/api/projects/${projectId}/fs/move`, workspaceId), {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ requestId, moves: chunk, openPaths }),
          });
          if (!validMoveResults(response.results, chunk)) throw new Error("移动结果格式无效");
          record(chunk, response.results);
        } catch (error) {
          const { status, code } = (error ?? {}) as { status?: number; code?: string };
          if ((status && status >= 400 && status < 500) || code === "runner_offline") {
            const remaining = moves.slice(start);
            retry.push(...remaining.filter((move) => move.expected));
            const message = error instanceof Error ? error.message : "移动失败";
            results.push(...remaining.map(({ oldPath }) => ({ oldPath, error: message })));
            break;
          }
          const receipt = await readReceipt(requestId);
          if (receipt?.status === "complete" && validMoveResults(receipt.results, chunk)) {
            record(chunk, receipt.results);
            continue;
          }
          recovery = { requestId, moves: chunk };
          results.push(...chunk.map(({ oldPath }) => ({ oldPath, error: "移动结果待确认", code: "move_unconfirmed" })));
          results.push(...moves.slice(start + chunk.length).map(({ oldPath }) => ({
            oldPath, error: "该项尚未提交，请刷新目录后重新选择。",
          })));
          break;
        }
      }
      const succeeded = results.filter((result) => result.newPath !== undefined);
      applyPathChanges(succeeded, workspaceId);
      for (const { oldPath, targetDir } of recovery?.moves ?? []) {
        invalidateFileOpens(oldPath);
        invalidateFileOpens(moveDestination(oldPath, targetDir));
      }
      markUnconfirmedTabs(unresolvedMoves);
      if (tabScopeRef.current === tabScope) {
        for (const { oldPath, newPath } of succeeded) {
          const sourceDir = getDirPath(oldPath);
          if (!refresh.has(sourceDir)) refresh.set(sourceDir, undefined);
          refresh.set(getDirPath(newPath), newPath);
        }
        for (const [dir, preferPath] of refresh) treeRefreshRef.current?.(dir, preferPath);
      }
      const inverse = succeeded.map(({ oldPath, newPath, version }) => ({
        oldPath: newPath, targetDir: getDirPath(oldPath), expected: version,
      })).reverse();
      setWorkspaceMoves((current) => {
        const previous = current.get(tabScope);
        const history = previous?.history ?? [];
        const prior = mode === "retry" || recoveryId ? previous?.feedback : undefined;
        const attempted = new Set(results.map(({ oldPath }) => oldPath));
        let nextHistory = history;
        const nextResults = prior ? [...prior.results.filter(({ oldPath }) => !attempted.has(oldPath)), ...results] : results;
        if (mode === "undo") {
          const restored = new Set(succeeded.map(({ oldPath }) => oldPath));
          const outstanding = (history.at(-1) ?? moves).filter(({ oldPath }) => !restored.has(oldPath) && !uncertain.has(oldPath));
          nextHistory = [...history.slice(0, -1), ...(outstanding.length ? [outstanding] : [])];
        } else if (prior) {
          if (inverse.length) {
            nextHistory = prior.results.some(({ newPath }) => newPath !== undefined)
              ? [...history.slice(0, -1), [...inverse, ...(history.at(-1) ?? [])]]
              : [...history, inverse];
          }
        } else if (inverse.length) {
          nextHistory = [...history, inverse];
        }
        const nextRetry = [...(prior?.retry.filter(({ oldPath }) => !attempted.has(oldPath)) ?? []), ...retry];
        return new Map(current).set(tabScope, { history: nextHistory, feedback: { undo: mode === "undo", results: nextResults, retry: nextRetry, recovery } });
      });
    } finally {
      moveInFlight.current = null;
      setMoveActivity(null);
    }
  }, [applyPathChanges, checkFileWorkspace, invalidateFileOpens, markUnconfirmedTabs, moveRecovery, projectId, request, tabScope, withWorkspace, workspaceId]);

  const handleTreeMove = useCallback((sources: FileMoveSource[], target?: FileMoveSource) => {
    if (!sources.length || !checkFileWorkspace(sources[0].workspaceId)) return;
    if (!target) {
      dialogOpenerRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      setMoveSelection(sources);
      return;
    }
    if (!canMoveTo(sources, target)) return;
    const moves = sources.map(({ path }) => ({ oldPath: path, targetDir: target.path }));
    void runFileMoves(moves, "move");
  }, [checkFileWorkspace, runFileMoves]);

  // 删除
  const handleDelete = useCallback((path: string, name: string, isDir: boolean, workspaceId?: string) => {
    if (!checkFileWorkspace(workspaceId) || !checkMovePaths(path)) return;
    dialogOpenerRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    setShowDeleteConfirm({ path, name, isDir, workspaceId });
  }, [checkFileWorkspace, checkMovePaths]);

  const submitDelete = useCallback(async () => {
    if (!showDeleteConfirm || deleteInFlightRef.current || !checkFileWorkspace(showDeleteConfirm.workspaceId)) return;
    if (moveInFlight.current || !checkMovePaths(showDeleteConfirm.path)) return;
    deleteInFlightRef.current = true;
    try {
      await request(
        withWorkspace(`/api/projects/${projectId}/fs/remove?path=${encodeURIComponent(showDeleteConfirm.path)}`, showDeleteConfirm.workspaceId),
        { method: "DELETE" }
      );
      const removedPath = showDeleteConfirm.path;
      invalidateFileOpens(removedPath);
      const unconfirmedPaths = new Set((allTabsRef.current.get(tabScope) ?? EMPTY_OPEN_FILES)
        .filter((file) => file.movePathUnconfirmed).map((file) => file.path));
      setOpenFiles((prev) => prev.filter((file) => file.movePathUnconfirmed || !isPathAtOrBelow(file.path, removedPath)));
      if (tabScopeRef.current !== tabScope) return;
      const retainUnremovedPath = (path: string | null) =>
        path && !unconfirmedPaths.has(path) && isPathAtOrBelow(path, removedPath) ? null : path;
      setActiveFilePath(retainUnremovedPath);
      setEditingFile(retainUnremovedPath);
      setShowDeleteConfirm((current) => current === showDeleteConfirm ? null : current);
      treeRefreshRef.current?.(getDirPath(removedPath));
    } catch (err) {
      if (tabScopeRef.current === tabScope) setError(err instanceof Error ? err.message : "删除失败");
    } finally {
      deleteInFlightRef.current = false;
    }
  }, [checkFileWorkspace, checkMovePaths, showDeleteConfirm, projectId, request, invalidateFileOpens, setOpenFiles, tabScope, withWorkspace]);

  // 自动清除错误
  useEffect(() => {
    if (!error) return;
    const timer = setTimeout(() => setError(null), 5000);
    return () => clearTimeout(timer);
  }, [error]);

  const isRemote = runner.startsWith("ssh-");
  const uploadBlocked = readOnly ? "工作区正被占用，暂时无法上传文件" : uploadProgress ? "请等待当前上传完成" : moving ? "请等待当前移动完成" : null;
  const dropPath = mobile || uploadBlocked ? undefined : dropTarget?.itemPath;
  const moveBlocked = readOnly || moving || isSaving || uploadProgress !== null;
  const lastMove = moveState?.history.at(-1);
  const movedCount = moveFeedback?.results.filter((result) => result.newPath !== undefined).length ?? 0;
  const skippedCount = moveFeedback?.results.filter((result) => result.error && result.code === "already_in_target").length ?? 0;
  const unconfirmedCount = moveFeedback?.results.filter((result) => result.error && result.code === "move_unconfirmed").length ?? 0;
  const failedCount = (moveFeedback?.results.length ?? 0) - movedCount - skippedCount - unconfirmedCount;

  return (
    <div className="files-panel"
      onDragOverCapture={(event) => {
        if (!Array.from(event.dataTransfer.types).includes("Files")) return;
        event.preventDefault();
        event.stopPropagation();
        if (nativeDownload && projectDownload.isDraggingOut()) {
          event.dataTransfer.dropEffect = "none";
          return;
        }
        const target = fileDropTarget(event.target, resolveUploadTargetRef.current);
        event.dataTransfer.dropEffect = uploadBlocked || target.dirPath === null ? "none" : "copy";
        setDropTarget((current) => current?.dirPath === target.dirPath && current?.itemPath === target.itemPath &&
          current?.workspaceId === target.workspaceId ? current : target);
      }}
      onDragLeave={(event) => {
        if (!(event.relatedTarget instanceof Node) || !event.currentTarget.contains(event.relatedTarget)) setDropTarget(null);
      }}
      onDropCapture={(event) => {
        if (!Array.from(event.dataTransfer.types).includes("Files")) return;
        event.preventDefault();
        event.stopPropagation();
        setDropTarget(null);
        if (nativeDownload && projectDownload.isDraggingOut()) return;
        const target = fileDropTarget(event.target, resolveUploadTargetRef.current);
        if (uploadBlocked || target.dirPath === null) {
          setError(uploadBlocked ?? unavailableDropTargetMessage);
          return;
        }
        const { files, hasDirectories } = droppedFiles(event.dataTransfer);
        if (hasDirectories) setError("暂不支持上传文件夹，请选择其中的文件");
        void startUpload(files, target);
      }}
    >
      <input ref={uploadInputRef} type="file" multiple hidden aria-label="选择要上传的文件" onChange={(event) => {
        const files = Array.from(event.currentTarget.files ?? []);
        event.currentTarget.value = "";
        const selection = uploadSelectionRef.current;
        uploadSelectionRef.current = null;
        // 原生选择器可能跨越工作区/通道切换；只接收打开时仍有效的那次选择。
        if (!selection || selection.projectId !== projectId || selection.conversationId !== conversationId || selection.request !== request) return;
        void startUpload(files, selection.target);
      }} />
      {dropTarget !== null && <div className={`files-drop-hint${mobile ? "" : " files-drop-hint-compact"}`} role="status">
        {uploadBlocked ?? (dropTarget.dirPath === null ? unavailableDropTargetMessage : `松开以上传到 ${dropTarget.dirPath || "项目根目录"}`)}
      </div>}
      {transfer && <div className="files-upload-status" role="status" aria-live="polite">
        <div className="files-upload-summary">
          <span>
            {transfer.cancelling ? "正在取消下载" : transfer.stage === "selecting" ? "请选择保存位置" : transfer.stage === "transferring" ? "正在下载" : "正在准备下载"} · {transfer.name}
            {transfer.stage === "transferring" && transfer.total > 0 && (
              <>（{formatSize(transfer.received)} / {formatSize(transfer.total)}）</>
            )}
            {transfer.stage === "transferring" && transfer.total === 0 && transfer.totalFiles > 0 && (
              <>（{transfer.completedFiles} / {transfer.totalFiles} 个文件）</>
            )}
          </span>
          {(transfer.stage === "preparing" || transfer.stage === "transferring") && <button type="button" disabled={transfer.cancelling}
            onClick={() => void projectDownload.cancel()}>取消</button>}
        </div>
      </div>}
      {uploadProgress && <div className="files-upload-status" role="status" aria-live="polite">
        正在上传文件（{uploadProgress.completed}/{uploadProgress.total}）…
      </div>}
      {uploadResult && <div className="files-upload-status" role="status" aria-live="polite">
        <div className="files-upload-summary"><span>已上传 {uploadResult.uploaded.length} 个文件{uploadResult.failures.length > 0 ? `，${uploadResult.failures.length} 个失败` : ""}</span><button type="button" aria-label="关闭上传结果" onClick={() => setUploadResult(null)}>×</button></div>
        {uploadResult.failures.length > 0 && <ul>{uploadResult.failures.map((failure, index) => <li key={index}>{failure.name}：{failure.message}</li>)}</ul>}
      </div>}
      {moveActivity && <div className="files-upload-status" role="status">{moveActivity === "checking" ? "正在核对移动结果…" : "正在处理文件移动…"}</div>}
      {!moving && (moveFeedback || lastMove) && <div className="files-upload-status files-move-status">
        <div className="files-upload-summary">
          <span role="status">{moveFeedback && `已${moveFeedback.undo ? "撤销" : "移动"} ${movedCount} 项${skippedCount ? `，${skippedCount} 项已在目标目录` : ""}${failedCount ? `，${failedCount} 项失败` : ""}${unconfirmedCount ? `，${unconfirmedCount} 项待确认` : ""}`}</span>
          <div className="files-move-actions">
            {moveRecovery && <button type="button" onClick={() =>
              void runFileMoves(moveRecovery.moves, moveFeedback?.undo ? "undo" : "retry", moveRecovery.requestId)}>核对移动结果</button>}
            {moveRecovery?.missing && <button type="button" onClick={() => {
              const unconfirmed = moveRecovery.moves;
              markUnconfirmedTabs(unconfirmed);
              for (const dir of new Set(moveRecovery.moves.flatMap(({ oldPath, targetDir }) => [getDirPath(oldPath), targetDir]))) {
                treeRefreshRef.current?.(dir);
              }
              setWorkspaceMoves((current) => {
                const previous = current.get(tabScope);
                if (!previous?.feedback) return current;
                const { feedback, history } = previous;
                const unresolved = new Set(unconfirmed.map(({ oldPath }) => oldPath));
                const outstanding = (history.at(-1) ?? []).filter(({ oldPath }) => !unresolved.has(oldPath));
                const nextHistory = feedback.undo ? [...history.slice(0, -1), ...(outstanding.length ? [outstanding] : [])] : history;
                return new Map(current).set(tabScope, { history: nextHistory, feedback: { ...feedback, recovery: undefined } });
              });
            }}>结束核对并刷新</button>}
            {!moveRecovery && moveFeedback && !moveFeedback.undo && moveFeedback.retry.length > 0 &&
              <button type="button" disabled={moveBlocked} onClick={() => void runFileMoves(moveFeedback.retry, "retry")}>重试失败项</button>}
            {!moveRecovery && lastMove && <button type="button" disabled={moveBlocked} onClick={() => void runFileMoves(lastMove, "undo")}>撤销移动</button>}
            {!moveRecovery && moveFeedback?.undo && failedCount > 0 && lastMove && <button type="button" disabled={moveBlocked} onClick={() => {
              setWorkspaceMoves((current) => new Map(current).set(tabScope, { history: (current.get(tabScope)?.history ?? []).slice(0, -1) }));
            }}>跳过未撤销项</button>}
          </div>
        </div>
        {moveFeedback && <details open={failedCount > 0 || unconfirmedCount > 0}>
          <summary>查看每项结果</summary>
          <ul>{moveFeedback.results.map((result, index) => (
            <li key={`${result.oldPath}:${index}`} data-move-error={result.error && result.code !== "already_in_target" ? "true" : undefined}>
              {result.oldPath}{result.error ? ` · ${result.error}` : ` → ${result.newPath}`}
            </li>
          ))}</ul>
        </details>}
      </div>}
      {/* 错误提示 */}
      {error && (
        <div className="files-error">
          <span>{error}</span>
          <button onClick={() => setError(null)}>×</button>
        </div>
      )}

      {/* 移动端返回按钮 */}
      {mobileView === "editor" && (
        <button
          className="files-mobile-back"
          onClick={() => {
            openSelectionRef.current += 1;
            setOpeningFile(null);
            setMobileView("tree");
          }}
        >
          ← 文件列表
        </button>
      )}

      <div className="files-content">
        {/* 文件树 */}
        <div className={`files-tree ${mobileView === "editor" ? "hidden-mobile" : ""}`}>
          <ProjectFileTree
            projectId={projectId}
            conversationId={conversationId}
            copyAbsolutePath={copyAbsolutePath}
            request={request}
            onFileSelect={openFile}
            onCreateFile={handleCreateFile}
            onCreateDir={handleCreateDir}
            onWorkspaceLoaded={onWorkspaceLoaded}
            onRefresh={onRefreshTree}
            onUpload={chooseUpload}
            uploadToSelection={!mobile}
            uploading={uploadProgress !== null}
            dropPath={dropPath}
            resolveUploadTargetRef={resolveUploadTargetRef}
            onRename={handleRename}
            onMove={mobile ? undefined : handleTreeMove}
            moveBlocked={moveBlocked || !!moveRecovery}
            onDelete={handleDelete}
            onAddToChat={onAddToChat}
            onOpenInExplorer={onOpenInExplorer}
            onDownload={nativeDownload ? projectDownload.download : undefined}
            onDragDownload={nativeDownload ? projectDownload.drag : undefined}
            readOnly={readOnly}
            refreshRef={treeRefreshRef}
            activePath={activeFilePath || undefined}
          />
        </div>

        {/* 查看器/编辑器 */}
        <div id="file-content-panel" role="tabpanel" aria-label="文件内容" className={`files-editor ${mobileView === "tree" ? "hidden-mobile" : ""}`}>
          {/* 标签栏 */}
          <FileTabs
            openFiles={openFiles}
            activeFilePath={activeFilePath}
            onTabSelect={(path) => {
              openSelectionRef.current += 1;
              setOpeningFile(null);
              setActiveFilePath(path);
              setMobileView("editor");
            }}
            onTabClose={closeTab}
            onCloseOthers={closeOthers}
            onCloseAll={closeAll}
            onCloseLeft={closeLeft}
            onCloseRight={closeRight}
          />

          {/* 文件内容区 */}
          {openingFile ? (
            <div className="files-empty" role="status" aria-live="polite" aria-busy="true">
              <span className="files-empty-text">正在打开 {openingFile.name}…</span>
            </div>
          ) : activeFile?.movePathUnconfirmed ? (
            <div className="files-unconfirmed-file">
              <p role="alert">文件位置无法确认。{activeFile.isDirty ? "请复制下方草稿，再关闭标签，从文件树重新打开。" : "请关闭该标签，从文件树重新打开。"}</p>
              {activeFile.isDirty && <textarea aria-label="未保存草稿" value={activeFile.content} readOnly spellCheck={false} />}
            </div>
          ) : activeFile ? (
            editingFile === activeFile.path && activeFile.contentLoaded && activeFile.editable !== false ? (
              <FileEditor
                key={activeFile.tabId}
                content={activeFile.content}
                stat={activeFile.stat}
                isSaving={isSaving}
                saveBlocked={moving || (!!moveRecovery && moveAffectsPath(moveRecovery.moves, activeFile.path))}
                onChange={handleEditorChange}
                onSave={saveFile}
                onCancel={cancelEdit}
                readOnly={readOnly}
                fontSize={fontSize}
                mobile={mobile}
              />
            ) : activeFile.previewRefresh ? (
              <div className="files-empty" role="status" aria-busy={!activeFile.previewRefresh.error}>
                {activeFile.previewRefresh.error ? (
                  <>
                    <span className="files-empty-text">{activeFile.previewRefresh.error}</span>
                    <button type="button" onClick={() => {
                      const refresh = {};
                      setOpenFiles((files) => files.map((file) => file.tabId === activeFile.tabId ? { ...file, previewRefresh: refresh } : file));
                      void refreshRenamedPreview(activeFile, activeFile.path, workspaceId, refresh);
                    }}>重试</button>
                  </>
                ) : <span className="files-empty-text">正在更新文件预览…</span>}
              </div>
            ) : (
              <FileViewer
                key={JSON.stringify([tabScope, activeFile.path])}
                content={activeFile.content}
                stat={activeFile.stat}
                previewKind={activeFile.previewKind}
                omittedMessage={activeFile.omitted?.message}
                editable={activeFile.editable}
                readOnlyReason={activeFile.readOnlyReason}
                projectId={projectId}
                conversationId={conversationId}
                workspaceId={workspaceId}
                request={viewerRequest}
                media={media}
                disableDownload={disableDownload}
                onDownload={nativeDownload && workspaceId ? () => void projectDownload.download({
                  path: activeFile.path, name: activeFile.stat.name, isDir: false, workspaceId,
                }) : undefined}
                mobile={mobile}
                onEdit={enterEditMode}
                readOnly={readOnly}
                fontSize={fontSize}
                onIncreaseFont={increase}
                onDecreaseFont={decrease}
                canIncreaseFont={canIncrease}
                canDecreaseFont={canDecrease}
              />
            )
          ) : (
            <div className="files-empty">
              <FileIcon iconKey="folder" size={36} />
              <div className="files-empty-text">
                {isRemote ? "选择文件查看" : "选择文件查看或编辑"}
              </div>
              {readOnly && (
                <div className="files-empty-hint">
                  AI 运行中，文件编辑已锁定
                </div>
              )}
            </div>
          )}
        </div>
      </div>

      {/* 放弃未保存的更改（关标签 / 关闭全部 / 导航守卫都会走到这里） */}
      {pendingDiscard && (
        <div className="files-dialog-backdrop" onClick={closeActiveDialog} role="presentation">
          <section ref={dialogRef} className="files-dialog" role="dialog" aria-modal="true" aria-labelledby="discard-unsaved-title" onClick={(e) => e.stopPropagation()}>
            <header><h3 id="discard-unsaved-title">放弃未保存的更改？</h3></header>
            <p>以下文件有未保存的编辑：{pendingDiscard.files.map((file) => file.name).join("、")}。继续操作将丢失这些更改。</p>
            <div className="files-dialog-actions">
              {/* 默认焦点给「取消」而不是破坏性的「放弃更改」：这个弹窗可能由回车/导航触发，
                  误按回车不能直接丢掉用户没保存的编辑。 */}
              <button type="button" data-autofocus onClick={closeActiveDialog}>取消</button>
              <button type="button" className="primary danger" onClick={() => { const action = pendingDiscard.proceed; setPendingDiscard(null); action(); }}>放弃更改</button>
            </div>
          </section>
        </div>
      )}

      {showNewFileDialog && (
        <div className="files-dialog-backdrop" onClick={closeActiveDialog}>
          <section ref={dialogRef} className="files-dialog" role="dialog" aria-modal="true" aria-labelledby="file-create-title" onClick={(e) => e.stopPropagation()}>
            <header><h3 id="file-create-title">{showNewFileDialog.type === "file" ? "新建文件" : "新建目录"}</h3><button type="button" className="files-dialog-close" title="关闭" aria-label="关闭" onClick={closeActiveDialog}>x</button></header>
            <input
              type="text"
              value={newFileName}
              onChange={(e) => setNewFileName(e.target.value)}
              onKeyDown={(e) => e.key === "Enter" && submitNewFile()}
              placeholder={
                showNewFileDialog.type === "file" ? "文件名（如 new-file.ts）" : "目录名"
              }
              autoFocus
            />
            <div className="files-dialog-actions">
              <button type="button" className="primary" onClick={submitNewFile}>
                创建
              </button>
              <button type="button" onClick={closeActiveDialog}>取消</button>
            </div>
          </section>
        </div>
      )}

      {/* 重命名对话框 */}
      {moveSelection && workspaceId && <FileMoveDialog dialogRef={dialogRef} sources={moveSelection} workspaceId={workspaceId}
        disabled={moveBlocked} loadDirectories={loadMoveDirectories} onClose={closeActiveDialog} onMove={handleTreeMove} />}

      {showRenameDialog && (
        <div className="files-dialog-backdrop" onClick={closeActiveDialog}>
          <section ref={dialogRef} className="files-dialog" role="dialog" aria-modal="true" aria-labelledby="file-rename-title" onClick={(e) => e.stopPropagation()}>
            <header><h3 id="file-rename-title">重命名</h3><button type="button" className="files-dialog-close" title="关闭" aria-label="关闭" onClick={closeActiveDialog}>x</button></header>
            <input
              type="text"
              value={renameValue}
              onChange={(e) => setRenameValue(e.target.value)}
              onKeyDown={(e) => e.key === "Enter" && submitRename()}
              autoFocus
            />
            <div className="files-dialog-actions">
              <button type="button" className="primary" onClick={submitRename}>
                确认
              </button>
              <button type="button" onClick={closeActiveDialog}>取消</button>
            </div>
          </section>
        </div>
      )}

      {/* 删除确认 */}
      {showDeleteConfirm && (
        <div className="files-dialog-backdrop" onClick={closeActiveDialog}>
          <section ref={dialogRef} className="files-dialog files-dialog-danger" role="dialog" aria-modal="true" aria-labelledby="file-delete-title" onClick={(e) => e.stopPropagation()}>
            <header><h3 id="file-delete-title">确认删除</h3><button type="button" className="files-dialog-close" title="关闭" aria-label="关闭" onClick={closeActiveDialog}>x</button></header>
            <p>
              确定要删除「{showDeleteConfirm.name}」
              {showDeleteConfirm.isDir ? " 及其所有内容" : ""}吗？此操作不可撤销。
            </p>
            <div className="files-dialog-actions">
              <button type="button" className="danger" data-autofocus onClick={submitDelete}>
                删除
              </button>
              <button type="button" onClick={closeActiveDialog}>取消</button>
            </div>
          </section>
        </div>
      )}
    </div>
  );
}
