import { memo, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { type RunLogPresentation, type LogEntry, type RunCommand, type RunConfig, type RunStatusResponse, createRunCommand, isRunnableCommand, renameEnvironmentVariable, runCommandLabel, createLogClassifier, classifyRunLogs, type StackContext, logStyles, runLogIdentity, type LogFilter, runLogText, selectedRunCommand, statusLabels, withRunCommands } from "./run-model";
import { type AnsiSegment, toAnsiSegments } from "./ansi";
import { toast } from "sonner";
import { linkifyText } from "./linkify";
import { createWebSocket } from "../../lib/runtime";
import { ExternalLink } from "../../components/ExternalLink";
import CustomSelect from "../../components/CustomSelect";

type Request = <T>(path: string, init?: RequestInit) => Promise<T>;

const MAX_LOG_ENTRIES = 2_000;
const LOG_BOTTOM_THRESHOLD = 64;
const RECONNECT_MAX_DELAY = 10_000;

const logFilters = Object.keys(logStyles) as (keyof typeof logStyles)[];

/** 空白启动配置。用函数而不是共享常量，避免多个面板实例共用同一个可变对象。 */
function emptyRunConfig(): RunConfig {
	return { workDir: "", command: "", envVars: {}, executionTarget: "auto", commands: [], selectedCommandId: "" };
}

/** 补齐后端可能返回 null 的字段（老配置没有 commands），并清理旧版名称字段。 */
function normalizeRunConfig(config: RunConfig): RunConfig {
	const commands = (config.commands || []).map(({ id, command, envVars }) => ({ id, command, ...(envVars ? { envVars } : {}) }));
	return { ...emptyRunConfig(), ...config, envVars: config.envVars || {}, commands };
}

type LogWindow = { logs: LogEntry[]; context?: StackContext };

function mergeLogs(window: LogWindow, entries: LogEntry[]): LogWindow {
	const previous = window.logs;
	let merged = previous;
	for (const entry of entries) {
		const index = entry.id > 0 ? merged.findIndex((item) => item.id === entry.id) : -1;
		if (index >= 0) {
			const current = merged[index];
			if (current.timestamp === entry.timestamp && current.stream === entry.stream && current.text === entry.text) continue;
			merged = [...merged];
			merged[index] = entry;
			continue;
		}
		if (merged === previous) merged = [...previous];
		merged.push(entry);
	}
	if (merged === previous) return window;
	merged.sort((a, b) => a.id - b.id);
	if (merged.length <= MAX_LOG_ENTRIES) return { ...window, logs: merged };
	const evicted = merged.slice(0, -MAX_LOG_ENTRIES);
	const { stacks } = classifyRunLogs(evicted, window.context);
	// 限制来源数量，避免动态前缀长期累积。无需保留被移除的原文。
	while (stacks.size > MAX_LOG_ENTRIES) stacks.delete(stacks.keys().next().value!);
	return { logs: merged.slice(-MAX_LOG_ENTRIES), context: stacks };
}

function environmentValidationError(envVars: Record<string, string>): string | null {
	for (const [key, value] of Object.entries(envVars)) {
		if (!key || key.includes("=") || key.includes("\0")) return "环境变量名称不能为空，且不能包含 = 或 NUL 字符";
		if (value.includes("\0")) return "环境变量值不能包含 NUL 字符";
	}
	return null;
}

/** 逐条校验启动命令：带专属变量的空命令会被后端拒绝，这里先给出可读提示。
 *  命令与变量全都空的行是"添加一条"留下的空壳，保存时后端会忽略它，故不报错。 */
function commandsValidationError(commands: RunCommand[]): string | null {
	for (const [index, command] of commands.entries()) {
		const envVars = command.envVars || {};
		if (!isRunnableCommand(command) && Object.keys(envVars).length) return `第 ${index + 1} 条启动命令不能为空`;
		const envError = environmentValidationError(envVars);
		if (envError) return `启动命令「${runCommandLabel(command, index)}」：${envError}`;
	}
	return null;
}

function nextEnvironmentVariableKey(envVars: Record<string, string>): string {
	let suffix = 1;
	let key = "ENV_VAR";
	while (Object.prototype.hasOwnProperty.call(envVars, key)) {
		suffix += 1;
		key = `ENV_VAR_${suffix}`;
	}
	return key;
}

/** 环境变量编辑器。全局一份、每条命令各一份，两处共用同一实现，
 *  免得"全局那份能增删改、命令那份悄悄少一个按钮"。
 *
 *  键名框走"草稿 + 离开这一行时提交"而不是逐键 onChange：逐键改写变量表的写法里，删到最后一个
 *  字符会回落成旧键（框里永远清不空），改成已存在的键名则会静默覆盖那一条的取值。 */
function EnvironmentVarsEditor({ envVars, onChange, addLabel = "添加环境变量" }: { envVars: Record<string, string>; onChange: (next: Record<string, string>) => void; addLabel?: string }) {
	// 键名框里正在编辑、尚未提交的键名（按被改的那一行记）。值框不需要草稿：它改的是同一个
	// 键名，逐键更新不会改变表结构。
	const [renameDraft, setRenameDraft] = useState<{ key: string; value: string } | null>(null);
	const [renameError, setRenameError] = useState<string | null>(null);
	// 草稿所属的那一行已经不在了（被删掉、或整个配置被换掉）时草稿一律作废：否则这一行后来
	// 若以同名重新出现（比如别的行改名成了它），框里会冒出上一行的残留文字。
	const draft = renameDraft && Object.prototype.hasOwnProperty.call(envVars, renameDraft.key) ? renameDraft : null;

	const commitRename = (oldKey: string) => {
		if (!draft || draft.key !== oldKey) return;
		// 草稿先收掉：提交后这个输入框要立刻回到"显示变量的真实键名"，而不是停在没有生效的草稿上。
		setRenameDraft(null);
		const result = renameEnvironmentVariable(envVars, oldKey, draft.value);
		if (result.ok) { setRenameError(null); onChange(result.envVars); return; }
		if (result.reason === "duplicate") {
			// 不想用 toast：命令专属环境变量在 <details> 里，面板切走时浮层会留在原地。
			setRenameError(`环境变量 ${draft.value.trim()} 已存在，未改名`);
			return;
		}
		setRenameError(null);
	};

	return <div className="run-env-vars">
		{Object.entries(envVars).map(([k, v]) => (
			<div key={k} className="run-env-var" onBlur={(e) => {
				// 焦点只在这一行内换框（键名 → 值、→ 移除按钮）时先不提交：提交会重建这一行，把刚点
				// 进去的那个框连焦点一起换掉，用户得再点一次。离开整行（含点「保存」）才提交，此时
				// 键名与值一起落库；回车走 blur，relatedTarget 为空，同样提交。
				const target = e.relatedTarget;
				if (target instanceof Node && e.currentTarget.contains(target)) return;
				commitRename(k);
			}}>
				<input type="text" className="run-env-key" value={draft?.key === k ? draft.value : k} placeholder="KEY" onChange={(e) => {
					setRenameDraft({ key: k, value: e.target.value });
					setRenameError(null);
				}} onKeyDown={(e) => { if (e.key === "Enter") e.currentTarget.blur(); }} />
				<span>=</span>
				<input type="text" value={v} placeholder="VALUE" onChange={(e) => onChange({ ...envVars, [k]: e.target.value })} />
				<button type="button" className="run-env-remove" title={`移除环境变量 ${k}`} aria-label={`移除环境变量 ${k}`} onClick={() => {
					// 删掉的那一行可能正带着没提交的草稿，也可能正是"键名被占用"提示里的占位者。
					setRenameDraft(null);
					setRenameError(null);
					const next = { ...envVars };
					delete next[k];
					onChange(next);
				}}><CloseIcon /></button>
			</div>
		))}
		<button type="button" className="secondary" onClick={() => onChange({ ...envVars, [nextEnvironmentVariableKey(envVars)]: "" })}><PlusIcon />{addLabel}</button>
		{renameError ? <p className="run-env-error" role="status">{renameError}</p> : null}
	</div>;
}

// 未变化的行复用已有渲染结果，避免每次接收日志或计时刷新都重新解析 ANSI 和链接。
const RunLogLine = memo(function RunLogLine({ entry, presentation, continuation, selected }: {
	entry: LogEntry;
	presentation: RunLogPresentation;
	continuation: boolean;
	selected: boolean;
}) {
	const classes = ["run-log-line", presentation.tone, continuation && "is-frame", selected && "is-current-error"];
	return <div className={classes.filter(Boolean).join(" ")}>
		<time>{new Date(entry.timestamp).toLocaleTimeString()}</time>
		<span className="run-log-stream" aria-label={presentation.label}>{presentation.label}</span>
		<pre>{toAnsiSegments(runLogText(entry)).map((segment, index) => <LogSegment key={index} segment={segment} />)}</pre>
	</div>;
});

/** 渲染单条日志中的一个文本片段：把其中的 http/https 地址渲染成可点击链接。
 *  保持 ANSI 颜色类在链接上，未着色的链接继承行文字颜色。
 *
 *  链路走 `ExternalLink`（而不是手写 `<a>` + openExternal）：桌面端"点开外链"只有那一条
 *  通路，判据（分平台/分按键/分协议）都在 `lib/external-link.ts`。手写一份的代价是它会
 *  悄悄漂移 —— 这里原本漏了中键（中键只发 `auxclick`，桌面端点了没反应）。 */
function LogSegment({ segment }: { segment: AnsiSegment }) {
	const parts = linkifyText(segment.text);
	if (parts.length === 1 && !parts[0].url) {
		return <span className={segment.className}>{parts[0].text}</span>;
	}
	return <>{parts.map((part, index) => {
		if (part.url) {
			return <ExternalLink key={index} href={part.url} className={`run-log-link${segment.className ? ` ${segment.className}` : ""}`} rel="noreferrer">{part.text}</ExternalLink>;
		}
		return <span key={index} className={segment.className}>{part.text}</span>;
	})}</>;
}

export function ProjectRunPanel({ projectID, conversationId, request, fail, active, isRemote = false, wslProject = false }: { projectID: string; conversationId?: string; request: Request; fail: (message: string) => void; active: boolean; isRemote?: boolean; wslProject?: boolean }) {
	const [config, setConfig] = useState<RunConfig>(emptyRunConfig);
	const [status, setStatus] = useState<RunStatusResponse | null>(null);
	const [{ logs, context }, setLogWindow] = useState<LogWindow>({ logs: [] });
	const [hasNewLogs, setHasNewLogs] = useState(false);
	const [busy, setBusy] = useState("");
	// 日志流过滤与配置展开态：都是本面板的浏览偏好，切换项目/会话时一并复位。
	const [currentError, setCurrentError] = useState<ReturnType<typeof runLogIdentity> | null>(null);
	const [logFilter, setLogFilter] = useState<LogFilter>("all");
	const [configExpanded, setConfigExpanded] = useState(false);
	// 是否有未保存的改动。与 configDirtyRef 同源，但需要触发重渲染来标注「保存」按钮。
	const [configDirty, setConfigDirty] = useState(false);
	const [now, setNow] = useState(() => Date.now());
	const logTerminalRef = useRef<HTMLDivElement>(null);
	const logNearBottomRef = useRef(true);
	const wsRef = useRef<WebSocket | null>(null);
	const pollRef = useRef<ReturnType<typeof setInterval> | null>(null);
	const reconnectTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
	const reconnectAttemptRef = useRef(0);
	const activeProjectIDRef = useRef<string | null>(null);
	const clearedThroughLogIDRef = useRef(0);
	const configDirtyRef = useRef(false);
	const configRevisionRef = useRef(0);
	const statusRequestVersionRef = useRef(0);
	const workspaceGenerationRef = useRef(0);
	const renderedWorkspaceKeyRef = useRef(`${projectID}:${conversationId || ""}`);

	const workspaceQuery = conversationId ? `?conversationId=${encodeURIComponent(conversationId)}` : "";
	const basePath = `/api/projects/${projectID}/run`;
	const withWorkspace = (path: string) => `${path}${path.includes("?") ? "&" : "?"}${conversationId ? `conversationId=${encodeURIComponent(conversationId)}` : ""}`;
	// 运行环境为 Windows cmd 时提示写法（反斜杠、不加 ./ 前缀）。优先用后端解析后的
	// 真实目标（status.executionTarget，SSH 远端为 ""），未加载时退回配置近似判断。
	// WSL 项目的项目目录在 WSL 内（\\wsl$ UNC），执行环境只能是 WSL，不再让用户选。
	const fixedTarget = isRemote ? "" : wslProject ? "wsl" : "";
	const resolvedTarget = status?.executionTarget ?? (fixedTarget || config.executionTarget || "auto");
	const isWindowsTarget = resolvedTarget === "windows";
	const mergeIncomingLogs = useCallback((entries: LogEntry[]) => {
		const visibleEntries = entries.filter((entry) => entry.id <= 0 || entry.id > clearedThroughLogIDRef.current);
		setLogWindow((prev) => mergeLogs(prev, visibleEntries));
	}, []);

	const loadConfig = useCallback(async () => {
		const revision = configRevisionRef.current;
		const workspaceGeneration = workspaceGenerationRef.current;
		try {
			const c = await request<RunConfig>(withWorkspace(`${basePath}/config`));
			if (activeProjectIDRef.current === projectID && workspaceGeneration === workspaceGenerationRef.current && revision === configRevisionRef.current && !configDirtyRef.current) { setConfig(normalizeRunConfig(c)); setConfigDirty(false); }
		}
		catch (cause) {
			if (activeProjectIDRef.current === projectID && workspaceGeneration === workspaceGenerationRef.current) fail(cause instanceof Error ? cause.message : "加载配置失败");
		}
	}, [basePath, request, fail, projectID, conversationId]);
	const updateConfig = (next: RunConfig) => {
		configDirtyRef.current = true;
		configRevisionRef.current += 1;
		setConfigDirty(true);
		setConfig(next);
	};

	const loadStatus = useCallback(async () => {
		const requestVersion = ++statusRequestVersionRef.current;
		try {
			const s = await request<RunStatusResponse>(withWorkspace(`${basePath}/status`));
			if (activeProjectIDRef.current !== projectID || requestVersion !== statusRequestVersionRef.current) return;
			setStatus(s);
			mergeIncomingLogs(s.recentLogs);
		} catch { /* 轮询忽略错误 */ }
	}, [basePath, request, projectID, mergeIncomingLogs, conversationId]);

	useEffect(() => {
		const workspaceKey = `${projectID}:${conversationId || ""}`;
		if (renderedWorkspaceKeyRef.current === workspaceKey) return;
		renderedWorkspaceKeyRef.current = workspaceKey;
		workspaceGenerationRef.current += 1;

		configDirtyRef.current = false;
		configRevisionRef.current = 0;
		statusRequestVersionRef.current += 1;
		clearedThroughLogIDRef.current = 0;
		logNearBottomRef.current = true;
		setConfig(emptyRunConfig());
		setConfigDirty(false);
		reconnectAttemptRef.current = 0;
		setStatus(null);
		setLogWindow({ logs: [] });
		setHasNewLogs(false);
		setBusy("");
		setCurrentError(null);
		setLogFilter("all");
		setConfigExpanded(false);
	}, [projectID, conversationId]);

	useEffect(() => {
		if (!active) return;
		let disposed = false;
		activeProjectIDRef.current = projectID;
		void loadConfig();
		void loadStatus();

		const connect = () => {
			if (disposed) return;
			const ws = createWebSocket(`/ws/projects/${projectID}/run${workspaceQuery}`);
			wsRef.current = ws;

			ws.onmessage = (raw: MessageEvent) => {
				if (disposed) return;
				try { mergeIncomingLogs([JSON.parse(raw.data) as LogEntry]); }
				catch { /* 忽略无法解析的消息 */ }
			};
			ws.onopen = () => {
				if (disposed) { ws.close(); return; }
				reconnectAttemptRef.current = 0;
				void loadStatus();
			};
			ws.onerror = () => { if (!disposed) ws.close(); };
			ws.onclose = () => {
				if (wsRef.current === ws) wsRef.current = null;
				if (disposed) return;
				const delay = Math.min(1_000 * 2 ** reconnectAttemptRef.current, RECONNECT_MAX_DELAY);
				reconnectAttemptRef.current += 1;
				reconnectTimerRef.current = setTimeout(() => {
					reconnectTimerRef.current = null;
					void loadStatus();
					connect();
				}, delay);
			};
		};
		connect();

		pollRef.current = setInterval(() => { void loadStatus(); }, 10000);

		return () => {
			disposed = true;
			if (activeProjectIDRef.current === projectID) activeProjectIDRef.current = null;
			if (reconnectTimerRef.current) { clearTimeout(reconnectTimerRef.current); reconnectTimerRef.current = null; }
			wsRef.current?.close();
			wsRef.current = null;
			if (pollRef.current) { clearInterval(pollRef.current); pollRef.current = null; }
		};
	}, [projectID, active, loadConfig, loadStatus, mergeIncomingLogs]);

	// 过滤是纯展示层的裁剪：mergeLogs / clearedThroughLogIDRef 仍以全量 logs 为准，
	// 切换过滤不会漏掉或误清任何一条服务端日志。
	const classifyLogs = useMemo(createLogClassifier, []);
	const { rows, errors, warnings } = useMemo(() => classifyLogs(logs, context), [logs, context, classifyLogs]);
	const errorIndex = currentError === null ? -1 : errors.findIndex(entry => runLogIdentity(entry) === currentError);
	const selectedError = errors[errorIndex];
	const visibleLogs = useMemo(() => logFilter === "all" ? rows :
		rows.filter(row => row.presentation === logStyles[logFilter]), [rows, logFilter]);
	const jumpToError = (direction: -1 | 1) => {
		if (!errors.length) return;
		if (logFilter !== "error" && logFilter !== "all") setLogFilter("all");
		const start = errorIndex < 0 && direction < 0 ? 0 : errorIndex;
		setCurrentError(runLogIdentity(errors[(start + direction + errors.length) % errors.length]));
		setJumpVersion(version => version + 1);
	};
	const [jumpVersion, setJumpVersion] = useState(0);
	// 缓冲区满时，隐藏的新行也会挤掉可见的旧行。只跟踪可见末行，不能按行数提示有新日志。
	const visibleSignature = visibleLogs.length ? runLogIdentity(visibleLogs[visibleLogs.length - 1].entry) : null;
	// 切换过滤是一次「换一个视图」：贴底游标复位，自动滚到新视图底部，而不是把上一个
	// 视图的「向上滚过」状态带过来凭空点亮「跳到最新」。
	const applyLogFilter = useCallback((filter: LogFilter) => {
		if (filter === logFilter) return;
		logNearBottomRef.current = true;
		setHasNewLogs(false);
		setCurrentError(null);
		setLogFilter(filter);
	}, [logFilter]);

	useEffect(() => {
		const terminal = logTerminalRef.current;
		if (!terminal) return;
		if (visibleSignature === null) {
			logNearBottomRef.current = true;
			setHasNewLogs(false);
			return;
		}
		if (logNearBottomRef.current) {
			terminal.scrollTo({ top: terminal.scrollHeight, behavior: "auto" });
			setHasNewLogs(false);
		} else {
			setHasNewLogs(true);
		}
	}, [visibleSignature, logFilter]);

	useEffect(() => {
		if (!jumpVersion) return;
		const terminal = logTerminalRef.current;
		const target = terminal?.querySelector<HTMLElement>(".is-current-error");
		if (!terminal || !target) return;
		terminal.scrollTop += target.getBoundingClientRect().top - terminal.getBoundingClientRect().top - terminal.clientHeight / 3;
		logNearBottomRef.current = terminal.scrollHeight - terminal.scrollTop - terminal.clientHeight <= LOG_BOTTOM_THRESHOLD;
		setHasNewLogs(false);
	}, [jumpVersion]);

	useEffect(() => {
		if (status?.status !== "running" || !status.startedAt) return;
		const refresh = () => setNow(Date.now());
		refresh();
		const timer = setInterval(refresh, 1_000);
		return () => clearInterval(timer);
	}, [status?.status, status?.startedAt]);

	const handleLogScroll = () => {
		const terminal = logTerminalRef.current;
		if (!terminal) return;
		const nearBottom = terminal.scrollHeight - terminal.scrollTop - terminal.clientHeight <= LOG_BOTTOM_THRESHOLD;
		logNearBottomRef.current = nearBottom;
		if (nearBottom) setHasNewLogs(false);
	};

	const jumpToLatestLogs = () => {
		const terminal = logTerminalRef.current;
		if (!terminal) return;
		logNearBottomRef.current = true;
		terminal.scrollTo({ top: terminal.scrollHeight, behavior: "smooth" });
		setHasNewLogs(false);
	};

	// 启动命令列表的增删改选。统一走 withRunCommands，保证"选中项始终指向存在的条目、
	// command 镜像与所选命令一致"，与后端规范化后的形态对齐。
	const commands = config.commands || [];
	const selectedCommand = selectedRunCommand(config);
	const updateCommand = (id: string, patch: Partial<RunCommand>) => {
		updateConfig(withRunCommands(config, commands.map((item) => (item.id === id ? { ...item, ...patch } : item))));
	};
	const addCommand = () => {
		// 只追加、不抢选中：新行还没有命令文本，既不能被选中（选中项必须是一条真命令），
		// 也不该把当前选中项顶掉。填好命令后再点它的圆点即可。
		// chips 只能「选」不能「编辑」，所以添加新命令时自动展开配置表单，让输入框就在眼前。
		setConfigExpanded(true);
		updateConfig(withRunCommands(config, [...commands, createRunCommand()]));
	};
	const removeCommand = (id: string) => {
		// 删掉的正好是选中项时不必特判：withRunCommands 找不到那个 ID 就会回落到第一条真命令。
		updateConfig(withRunCommands(config, commands.filter((item) => item.id !== id)));
	};
	const selectCommand = (id: string) => updateConfig(withRunCommands(config, commands, id));

	// 远程项目的执行环境固定为 auto、WSL 项目固定为 wsl，避免旧值被持久化。
	const configPayload = (): RunConfig => (isRemote ? { ...config, executionTarget: "auto" } : wslProject ? { ...config, executionTarget: "wsl" } : config);
	const configValidationError = () => environmentValidationError(config.envVars || {}) || commandsValidationError(commands);

	/** 把未保存的改动落库。启动/重启前必须做一次：后端是按**保存的**配置解析选中的命令 ID 的，
	 *  不先保存的话，刚添加还没保存的那条会被判成"已不存在"。改动本来就没有时是空操作。 */
	const persistPendingConfig = async (): Promise<boolean> => {
		if (!configDirtyRef.current) return true;
		const validationError = configValidationError();
		if (validationError) { fail(validationError); return false; }
		configDirtyRef.current = false;
		setConfigDirty(false);
		try {
			await request(withWorkspace(`${basePath}/config`), { method: "PUT", body: JSON.stringify(configPayload()) });
			return true;
		} catch (cause) {
			configDirtyRef.current = true;
			setConfigDirty(true);
			fail(cause instanceof Error ? cause.message : "保存配置失败");
			return false;
		}
	};

	const saveConfig = async () => {
		const validationError = configValidationError();
		if (validationError) { fail(validationError); return; }
		setBusy("save");
		const revision = configRevisionRef.current;
		const workspaceGeneration = workspaceGenerationRef.current;
		try {
			await request(withWorkspace(`${basePath}/config`), { method: "PUT", body: JSON.stringify(configPayload()) });
			if (workspaceGeneration === workspaceGenerationRef.current && revision === configRevisionRef.current) {
				configDirtyRef.current = false;
				setConfigDirty(false);
				toast.success("启动配置已保存");
			}
		}
		catch (cause) { if (workspaceGeneration === workspaceGenerationRef.current) fail(cause instanceof Error ? cause.message : "保存配置失败"); }
		finally { if (workspaceGeneration === workspaceGenerationRef.current) setBusy(""); }
	};

	// 启动/重启把当前选中的命令 ID 一并发给后端：选中项可能还没保存，后端只认请求里的
	// 这一份，不会去猜配置里的旧值。
	const selectedCommandBody = () => JSON.stringify({ selectedCommandId: selectedCommand?.id || "" });

	const handleStart = async () => {
		setBusy("start");
		const workspaceGeneration = workspaceGenerationRef.current;
		try {
			if (!(await persistPendingConfig())) return;
			await request(withWorkspace(`${basePath}/start`), { method: "POST", body: selectedCommandBody() });
			if (workspaceGeneration === workspaceGenerationRef.current) void loadStatus();
		}
		catch (cause) { if (workspaceGeneration === workspaceGenerationRef.current) fail(cause instanceof Error ? cause.message : "启动失败"); }
		finally { if (workspaceGeneration === workspaceGenerationRef.current) setBusy(""); }
	};

	const handleStop = async () => {
		setBusy("stop");
		const workspaceGeneration = workspaceGenerationRef.current;
		try { await request(withWorkspace(`${basePath}/stop`), { method: "POST" }); if (workspaceGeneration === workspaceGenerationRef.current) void loadStatus(); }
		catch (cause) { if (workspaceGeneration === workspaceGenerationRef.current) fail(cause instanceof Error ? cause.message : "停止失败"); }
		finally { if (workspaceGeneration === workspaceGenerationRef.current) setBusy(""); }
	};

	const handleRestart = async () => {
		setBusy("restart");
		const workspaceGeneration = workspaceGenerationRef.current;
		try {
			if (!(await persistPendingConfig())) return;
			await request(withWorkspace(`${basePath}/restart`), { method: "POST", body: selectedCommandBody() });
			if (workspaceGeneration === workspaceGenerationRef.current) void loadStatus();
		}
		catch (cause) { if (workspaceGeneration === workspaceGenerationRef.current) fail(cause instanceof Error ? cause.message : "重启失败"); }
		finally { if (workspaceGeneration === workspaceGenerationRef.current) setBusy(""); }
	};

	const handleClearLogs = async () => {
		setBusy("clear-logs");
		const workspaceGeneration = workspaceGenerationRef.current;
		// 水位线推进到「发起清除那一刻」的最大服务端日志 id 快照，而不是确认返回后 updater
		// 里的 prev 最大 id：updater 是延迟执行的，响应返回与 updater 执行之间若恰好有 WS
		// 推来清空之后的新日志，按 prev 推进会把这条新日志误标成「已清除」——它从此被
		// recentLogs 回放的过滤器拦住，服务端还留着、界面上却永远消失。
		const maxClearedId = logs.reduce((max, entry) => (entry.id > max ? entry.id : max), 0);
		try {
			const next = await request<RunStatusResponse>(withWorkspace(`${basePath}/logs/clear`), { method: "POST" });
			if (activeProjectIDRef.current !== projectID || workspaceGeneration !== workspaceGenerationRef.current) return;
			// Only after the server confirms the clear should the local log state
			// advance, otherwise a failed request would leave the UI empty while
			// the server still retains the logs (and loadStatus would filter them).
			// id <= 0 的条目没有服务端 id（服务端清除动作管不到它们），保留。
			setLogWindow(prev => ({ logs: prev.logs.filter(entry => entry.id <= 0 || entry.id > maxClearedId) }));
			clearedThroughLogIDRef.current = Math.max(clearedThroughLogIDRef.current, maxClearedId);
			// 视图即将清空：贴底游标复位，别让「跳到最新」浮钮停在一个空终端上。
			logNearBottomRef.current = true;
			setHasNewLogs(false);
			setCurrentError(null);
			setStatus(next);
		} catch (cause) {
			if (workspaceGeneration === workspaceGenerationRef.current) {
				fail(cause instanceof Error ? cause.message : "清除日志失败");
				void loadStatus();
			}
		} finally {
			if (workspaceGeneration === workspaceGenerationRef.current) setBusy("");
		}
	};

	const running = status?.status === "running";
	// 正在跑的是哪一条：拿后端回报的**实际命令行**去列表里对，而不是看当前选中项 ——
	// 运行期间用户改选中项不该让标签跟着变。
	const runningCommand = running && status?.command ? commands.find((item) => item.command.trim() === status.command?.trim()) : undefined;
	const transitioning = status?.status === "starting" || status?.status === "stopping";
	const statusLabel = status ? statusLabels[status.status] : statusLabels.stopped;
	const statusKey = status?.status || "stopped";
	const uptime = status?.startedAt ? formatUptime(new Date(status.startedAt), now) : "";
	// 启动台摘要行：执行环境 / 工作目录 / 变量数量，全部只读展示，编辑入口在「展开配置」里。
	const runnableCommands = commands.filter(isRunnableCommand);
	const targetLabel = resolvedTarget === "windows" ? "Windows" : resolvedTarget === "wsl" ? "WSL" : resolvedTarget === "auto" ? "自动" : "远程";
	const trimmedWorkDir = config.workDir.trim();
	const workDirLabel = trimmedWorkDir || "项目根目录";
	const globalEnvCount = Object.keys(config.envVars || {}).length;
	const commandEnvCount = commands.reduce((count, item) => count + Object.keys(item.envVars || {}).length, 0);
	const runningCommandText = status?.command ? (runningCommand ? runCommandLabel(runningCommand, commands.indexOf(runningCommand)) : status.command) : "";
	const configSummary = `运行环境 ${targetLabel} · 工作目录 ${workDirLabel} · 环境变量 ${globalEnvCount} 个${commandEnvCount ? ` · 命令变量 ${commandEnvCount} 个` : ""}`;

	return <section id="workspace-panel-run" className="run-panel workspace-panel" role="tabpanel" aria-labelledby="workspace-tab-run" hidden={!active}>
			<div className="run-body">
				<section className="run-log-section">
					<header>
						<div className="run-section-heading"><span className="run-section-mark"><TerminalIcon /></span><div><h3>运行日志</h3><small>{logs.length ? logs.length + " 行 · " + warnings + " 条警告 · " + errors.length + " 条错误" : "等待服务输出"}</small></div></div>
						<div className="run-log-tools">
							<div className="run-error-nav" role="group" aria-label="错误定位">
								<button type="button" disabled={!errors.length} title="上一条错误" aria-label="上一条错误" onClick={() => jumpToError(-1)}><DownIcon /></button>
								<span aria-live="polite">{errorIndex + 1} / {errors.length}</span>
								<button type="button" disabled={!errors.length} title="下一条错误" aria-label="下一条错误" onClick={() => jumpToError(1)}><DownIcon /></button>
							</div>
							<button type="button" className="run-log-clear" title="清除当前日志" aria-label="清除当前日志" disabled={logs.length === 0 || busy !== ""} onClick={() => void handleClearLogs()}><ClearIcon /><span>清除日志</span></button>
						</div>
					</header>
					<div className="run-log-filters" role="group" aria-label="按类型筛选日志">
						<button type="button" className={logFilter === "all" ? "selected" : ""} aria-pressed={logFilter === "all"} onClick={() => applyLogFilter("all")}>全部</button>
						{logFilters.map(key => <button key={key} type="button" className={logFilter === key ? "selected" : ""} aria-pressed={logFilter === key} onClick={() => applyLogFilter(key)}>{logStyles[key].label}</button>)}
					</div>
					<div className="run-log-terminal-wrap">
						<div ref={logTerminalRef} className="run-log-terminal" onScroll={handleLogScroll}>
						{logs.length === 0 ? <div className="run-log-empty">尚未有日志输出。配置并启动命令后，日志将显示在此处。</div>
							: visibleLogs.length === 0 ? <div className="run-log-empty">当前过滤下没有日志行，切回「全部」可查看完整输出。</div>
							: visibleLogs.map(({ entry, presentation, continuation }, i) => (
								<RunLogLine key={entry.id || [entry.timestamp, i].join("-")} entry={entry}
									presentation={presentation} continuation={continuation} selected={entry === selectedError} />
							))}
						</div>
						{hasNewLogs && <button type="button" className="run-log-jump" title="跳转到最新日志" aria-label="跳转到最新日志" onClick={jumpToLatestLogs}><DownIcon /></button>}
					</div>
				</section>

				<aside className="run-sidebar run-launchpad">
					<section className="run-launch-status">
						<header className="run-launch-head">
							<h3>启动台</h3>
							<div className={`run-status-badge ${statusKey}`} aria-live="polite"><i></i>{statusLabel}</div>
						</header>
						<div className={`run-launch-hero is-${statusKey}`}>
							<div className="run-launch-hero-main">
								<i className="run-launch-dot" aria-hidden="true"></i>
								<b>{statusLabel}</b>
								{running && uptime ? <span className="run-launch-uptime">已运行<b>{uptime}</b></span> : null}
							</div>
							<p className="run-launch-meta">{status?.pid ? `PID ${status.pid}` : "PID —"}{runningCommandText ? ` · ${runningCommandText}` : ""}{status?.exitCode !== null && status?.exitCode !== undefined && status.status !== "running" ? ` · 退出码 ${status.exitCode}` : ""}</p>
						</div>
					</section>

					<section className="run-launch-commands">
						<p className="run-launch-label">启动命令 · 点谁启动谁</p>
						{runnableCommands.length === 0 ? <p className="run-config-hint">还没有启动命令，点「添加」创建一条，例如 <code>npm run dev</code>。</p>
							: <div className="run-command-chips" role="group" aria-label="选择启动命令">
								{runnableCommands.map((item) => {
									const selected = item.id === selectedCommand?.id;
									return <button key={item.id} type="button" aria-pressed={selected} className={`run-command-chip${selected ? " is-selected" : ""}`} title={selected ? "启动/重启将执行这一条" : `点击选中：${item.command.trim()}`} onClick={() => selectCommand(item.id)}><i aria-hidden="true"></i><span>{item.command.trim()}</span></button>;
								})}
							</div>}
						<button type="button" className="run-command-chip is-add" onClick={addCommand}><PlusIcon />添加</button>
					</section>

					<section className="run-launch-summary">
						<p className="run-launch-summary-text" title={configSummary}>{configSummary}</p>
						<button type="button" className={`run-launch-toggle${configDirty && !configExpanded ? " is-dirty" : ""}`} aria-expanded={configExpanded} title={configDirty && !configExpanded ? "有未保存的改动；启动、重启时会自动保存，也可展开配置后手动保存" : undefined} onClick={() => setConfigExpanded((value) => !value)}>{configExpanded ? "收起配置" : "展开配置"}</button>
					</section>

					{configExpanded && <section className="run-config">
						<header className="run-sidebar-heading"><div><h3>命令与环境</h3></div><button type="button" className={`run-save-config${configDirty ? " is-dirty" : ""}`} title={configDirty ? "有未保存的改动；启动、重启时会自动保存" : "保存启动配置"} disabled={busy === "save"} onClick={saveConfig}>{busy === "save" ? "保存中" : configDirty ? "保存 •" : "保存"}</button></header>
						<div className="run-config-row">
							<label htmlFor="run-execution-target">运行环境</label>
							<CustomSelect id="run-execution-target" value={isRemote ? "auto" : wslProject ? "wsl" : (config.executionTarget || "auto")} onChange={value => updateConfig({ ...config, executionTarget: value as RunConfig["executionTarget"] })} disabled={isRemote || wslProject} options={[{ value: "auto", label: isRemote ? "远程" : "自动" }, ...(!isRemote && !wslProject ? [{ value: "windows", label: "Windows" }] : []), ...(!isRemote ? [{ value: "wsl", label: wslProject ? "WSL（项目位于 WSL 内）" : "WSL" }] : [])]} />
						</div>
						<div className="run-config-row">
							<label>工作目录</label>
							<input type="text" value={config.workDir} placeholder={isRemote ? "远程工作目录，例如 /srv/app" : "留空使用项目根目录，也可填写项目子目录"} onChange={(e) => updateConfig({ ...config, workDir: e.target.value })} />
						</div>
						<div className="run-config-row">
							<label>启动命令</label>
							<div className="run-commands">
								{commands.length === 0 ? <p className="run-config-hint">还没有启动命令。点下方按钮添加一条，例如 <code>npm run dev</code>。</p> : null}
								{commands.map((item, index) => {
									const runnable = isRunnableCommand(item);
									return <div key={item.id} className={`run-command${runnable ? "" : " is-blank"}${item.id === selectedCommand?.id ? " is-selected" : ""}`}>
										<label className="run-command-pick" title={runnable ? "选中后，启动/重启执行这一条" : "填好命令文本后才能选中"}>
											<input type="radio" name={`run-command-${projectID}`} checked={item.id === selectedCommand?.id} disabled={!runnable} onChange={() => selectCommand(item.id)} />
											<span>{runCommandLabel(item, index)}</span>
										</label>
										<div className="run-command-fields">
											<input type="text" value={item.command} aria-label={`第 ${index + 1} 条启动命令`} placeholder="例如: npm run dev" onChange={(e) => updateCommand(item.id, { command: e.target.value })} />
											<button type="button" className="run-env-remove" title="删除这条启动命令" aria-label={`删除启动命令 ${runCommandLabel(item, index)}`} onClick={() => removeCommand(item.id)}><CloseIcon /></button>
										</div>
										<details className="run-command-env">
											<summary>命令专属环境变量{Object.keys(item.envVars || {}).length ? `（${Object.keys(item.envVars || {}).length}）` : "（需要覆盖全局时再填）"}</summary>
											<EnvironmentVarsEditor envVars={item.envVars || {}} addLabel="添加命令变量" onChange={(next) => updateCommand(item.id, { envVars: next })} />
										</details>
									</div>;
								})}
								<button type="button" className="secondary run-command-add" onClick={addCommand}><PlusIcon />添加一条启动命令</button>
								{commands.length > 1 && <p className="run-config-hint">启动、重启执行左侧圆点选中的那条；选中项随「保存」一并持久化。</p>}
								{isWindowsTarget && <p className="run-config-hint">由 Windows cmd 执行：路径用反斜杠、不要加 ./ 前缀，例如用 start.bat 而非 ./start.bat</p>}
							</div>
						</div>
						<div className="run-config-row">
							<label>环境变量</label>
							<EnvironmentVarsEditor envVars={config.envVars || {}} onChange={(next) => updateConfig({ ...config, envVars: next })} />
						</div>
					</section>}

					<div className="run-launch-spacer" aria-hidden="true"></div>
					<div className="run-launch-actions">
						{running ? <button type="button" className="run-launch-primary is-danger" disabled={transitioning || busy !== ""} onClick={handleStop}><StopIcon />{busy === "stop" ? "停止中" : "停止"}</button>
							: <button type="button" className="run-launch-primary" disabled={transitioning || busy !== ""} title={selectedCommand ? `启动：${runCommandLabel(selectedCommand, commands.indexOf(selectedCommand))}` : "请先配置启动命令"} onClick={handleStart}><PlayIcon />{busy === "start" ? "启动中" : "启动"}</button>}
						<button type="button" className="run-launch-secondary" disabled={busy !== ""} onClick={handleRestart}><RestartIcon />{busy === "restart" ? "重启中" : "重启"}</button>
					</div>
					<p className="run-launch-hint">启动、重启前会自动保存未保存的配置改动</p>
				</aside>
			</div>
	</section>;
}

function TerminalIcon() { return <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round"><rect x="2" y="2.5" width="12" height="11" rx="1.5" /><path d="m5 6 2 2-2 2M9.5 10h1.5" /></svg>; }
function ClearIcon() { return <svg viewBox="0 0 16 16" width="15" height="15" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round"><path d="M3 4.5h10M6 2.5h4M5 4.5l.5 9h5l.5-9" /></svg>; }
function DownIcon() { return <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round"><path d="M8 2.5v9M4.5 8.5 8 12l3.5-3.5" /></svg>; }
function PlayIcon() { return <svg viewBox="0 0 16 16" width="15" height="15" fill="currentColor"><path d="M5 3.2c0-.7.8-1.1 1.4-.7l5 3.1a1 1 0 0 1 0 1.7l-5 3.1A.8.8 0 0 1 5 9.7V3.2Z" /></svg>; }
function StopIcon() { return <svg viewBox="0 0 16 16" width="15" height="15" fill="currentColor"><rect x="4" y="4" width="8" height="8" rx="1" /></svg>; }
function RestartIcon() { return <svg viewBox="0 0 16 16" width="15" height="15" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round"><path d="M13 6A5.3 5.3 0 1 0 13.4 10" /><path d="M13 2.5V6H9.5" /></svg>; }
function PlusIcon() { return <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round"><path d="M8 3v10M3 8h10" /></svg>; }
function CloseIcon() { return <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round"><path d="m4 4 8 8M12 4l-8 8" /></svg>; }

function formatUptime(startedAt: Date, now: number): string {
	const diff = now - startedAt.getTime();
	const seconds = Math.floor(diff / 1000);
	if (seconds < 60) return `${seconds}s`;
	const minutes = Math.floor(seconds / 60);
	if (minutes < 60) return `${minutes}m ${seconds % 60}s`;
	const hours = Math.floor(minutes / 60);
	return `${hours}h ${minutes % 60}m`;
}
