/** 一条启动命令。一个项目可以保存多条，启动时选中其中一条执行。 */
export interface RunCommand {
	/** 标识这一条；选中、去重、列表 key 都以它为准。 */
	id: string;
	/** 旧版配置里的展示名。仅为读取已有数据保留，界面和新配置均不再使用。 */
	name?: string;
	/** 实际执行的命令行。 */
	command: string;
	/** 这条命令专属的环境变量，启动时叠加在全局环境变量之上（同名覆盖）。 */
	envVars?: Record<string, string>;
}

export interface RunConfig {
	workDir: string;
	/** 所选命令的文本镜像（后端维护）。界面以 commands 为准，这个字段只为兼容旧契约保留。 */
	command: string;
	envVars: Record<string, string>;
	executionTarget: 'auto' | 'wsl' | 'windows';
	commands: RunCommand[];
	/** 上次选中的命令 ID。 */
	selectedCommandId: string;
}

export type RunStatus = 'stopped' | 'starting' | 'running' | 'stopping' | 'failed';

export interface RunStatusResponse {
	status: RunStatus;
	/** 后端解析后的真实执行目标：windows / wsl / auto / 空（SSH 远端） */
	executionTarget?: RunConfig['executionTarget'] | '';
	startedAt: string | null;
	pid: number | null;
	exitCode: number | null;
	/** 当前（或最近一次）运行实际执行的命令行文本；用来判断"跑的是哪一条"。 */
	command?: string;
	recentLogs: LogEntry[];
}

/** 生成命令 ID。非安全上下文（如局域网 http）没有 crypto.randomUUID，退回时间戳+随机串。 */
export function newRunCommandID(): string {
	return globalThis.crypto?.randomUUID?.() || `run-cmd-${Date.now()}-${Math.random().toString(36).slice(2)}`;
}

/** 新建一条空白启动命令。 */
export function createRunCommand(): RunCommand {
	return { id: newRunCommandID(), command: '' };
}

/** 命令在界面上的称呼：直接使用命令文本，空行用序号占位。 */
export function runCommandLabel(command: RunCommand, index = 0): string {
	return command.command.trim() || `命令 ${index + 1}`;
}

/** 这条命令是否"真实存在"。空命令的行只是「添加一条」留下的壳：后端保存时会丢弃，
 *  所以它既不该被选中，也不该被当成启动目标 —— 否则会发出一个后端不认识的命令 ID。 */
export function isRunnableCommand(command: RunCommand): boolean {
	return command.command.trim() !== '';
}

/** 当前选中的命令：选中项必须是一条**有命令文本的**行；否则回落到第一条这样的行。
 *  一条都没有时返回 undefined（对应"请先配置启动命令"，此时界面上没有任何圆点被选中，
 *  与后端"命令列表为空"的判定一致）。 */
export function selectedRunCommand(config: RunConfig): RunCommand | undefined {
	const commands = config.commands || [];
	return commands.find((item) => item.id === config.selectedCommandId && isRunnableCommand(item)) || commands.find(isRunnableCommand);
}

/** 命令列表的不可变更新：顺带修正选中项并同步 command 镜像，保证界面与后端规范化后的
 *  形态一致（选中项要么指向一条有命令文本的条目，要么为空）。 */
export function withRunCommands(config: RunConfig, commands: RunCommand[], selectedCommandId = config.selectedCommandId): RunConfig {
	const selected = selectedRunCommand({ ...config, commands, selectedCommandId });
	return { ...config, commands, selectedCommandId: selected?.id || '', command: selected?.command || '' };
}

/** 改名的结果。成功时才带出新的变量表（判别式联合，调用方 `if (result.ok)` 之后拿到的就是
 *  非空的新表），失败时只给原因。 */
export type EnvironmentVariableRename =
	| { ok: true; envVars: Record<string, string> }
	/** empty：新键名为空；duplicate：新键名已被别的变量占用；unchanged/missing：无需改名。 */
	| { ok: false; reason: "empty" | "duplicate" | "unchanged" | "missing" };

/** 改一条环境变量的键名。成功时带出新的变量表，失败时给出原因供界面提示。
 *
 *  键名冲突必须在这里挡住：`next[新键] = 值` 这种写法遇到已存在的同名键会**悄悄盖掉**那条
 *  变量的取值（用户把 PATH 改成 PWD，PWD 那一行连同它的值一起消失）。占用即拒绝，变量表
 *  原样不动，由界面回滚输入框并提示，用户的另一个变量不会被动。
 *  空键名同样拒绝 —— 键名框允许被清空，但清空不该往表里塞一条无名变量（后端会判成非法）。 */
export function renameEnvironmentVariable(envVars: Record<string, string>, oldKey: string, nextKey: string): EnvironmentVariableRename {
	const trimmed = nextKey.trim();
	if (!trimmed) return { ok: false, reason: "empty" };
	if (!Object.prototype.hasOwnProperty.call(envVars, oldKey)) return { ok: false, reason: "missing" };
	if (trimmed === oldKey) return { ok: false, reason: "unchanged" };
	if (Object.prototype.hasOwnProperty.call(envVars, trimmed)) return { ok: false, reason: "duplicate" };
	// 按键序重建而不是"删旧键再追加"：改名后这一行留在原处，不会跳到列表末尾。
	// 用 fromEntries（内部是 CreateDataProperty）而不是 `next[新键] = 值`：后者遇到 `__proto__`
	// 会被原型 setter 吃掉，变量会凭空消失 —— 而它是个合法的 POSIX 变量名，后端照收。
	return { ok: true, envVars: Object.fromEntries(Object.entries(envVars).map(([key, value]) => [key === oldKey ? trimmed : key, value])) };
}

export interface LogEntry {
	id: number;
	timestamp: string;
	stream: 'stdout' | 'stderr' | 'system';
	text: string;
}

export const logStyles = {
	system: { label: '系统', tone: 'system' },
	command: { label: '命令', tone: 'is-command' },
	info: { label: '输出', tone: 'is-info' },
	success: { label: '成功', tone: 'is-success' },
	warning: { label: '警告', tone: 'is-warning' },
	error: { label: '错误', tone: 'is-error' },
} as const;

export type RunLogPresentation = typeof logStyles[keyof typeof logStyles];

// 仅在分类副本中清理颜色与时间前缀，保留原文供渲染、复制。
const ansiSequence = /\x1b\[[0-?]*[ -/]*[@-~]/g;
const timestampPrefix = /^\[?(?:\d{4}-\d\d-\d\d[T ])?\d{1,2}:\d\d:\d\d(?:[.,]\d+)?(?:Z|[+-]\d\d:\d\d)?\]?[ \t]?/i;
const errorHeader = /^(?:(?:error|fatal|panic|exception|traceback|failed)(?=$|[\s:：\[!])|err!|err_pnpm_|elifecycle\b|错误[：:]|失败[：:]|(?:构建|编译|启动(?:服务)?)失败)/i;
const diagnosticError = /(?:^|\s)(?:error\s+TS\d+:|error\[E\d+\]|[\w.]+(?:Error|Exception):|command not found\b|cannot find module\b|no such file or directory\b|permission denied\b|failed to\b|build failed\b|internal server error\b|command failed\b)|:\s*not found\s*$/i;
const warningHeader = /^(?:(?:warn(?:ing)?|deprecated)(?=$|[\s:：\[!])|(?:\([^)]+\)\s*)?(?:\[\w+\]\s*)?\w*Warning:|警告[：:])/i;
const successMessage = /^(?:(?:found\s+)?0 errors?[.!]?(?:\s+watching for file changes\.?)?$|(?:build|compiled|built|compilation) (?:successful(?:ly)?|succeeded|completed successfully)\b)|(?:^|\s)完成[（(][\d.]+s[）)]$/i;

const toolPrefix = /^[ \t]*\[(?!(?:error|warn(?:ing)?|fatal|Nest|PARSE_ERROR)\])([^\]\r\n]+)\][ \t]?/i;
const nestPrefix = /^[ \t]*\[Nest\]\s+\d+\s+-\s+[^\r\n]{1,80}?\s+(?=(?:ERROR|WARN|FATAL|LOG|DEBUG|VERBOSE)\s)/;
const transformFailure = /^Transform failed with [1-9]\d* errors?:/i;
const parseDiagnostic = /^\[PARSE_ERROR\]/;
const processExit = /^(?:(?:process|command|child process) )?exit code:?\s+(-?\d+)\b|(?:^|\s)exited with code:?\s+(-?\d+)[.!]?$/i;
const compilerDiagnostic = /(?:\(\d+(?:,\d+)?\)|:\d+(?::\d+)?):\s*(?:fatal )?(error|warning)(?: [A-Z]+\d+)?:/i;

// 保留缩进，用于判断 Python 源码行。堆栈和首行使用相同的前缀规则。
function parseLog(entry: Pick<LogEntry, 'stream' | 'text'>) {
	if (entry.stream === 'system') return { source: 'system', raw: '', presentation: logStyles.system };
	let raw = entry.text.replace(ansiSequence, '').replace(timestampPrefix, '');
	let source: string = entry.stream;
	// concurrently 会将多个服务复用到同一管道。保留第一层服务名，避免串联不同服务的异常。
	for (let depth = 0; depth < 8; depth++) {
		const prefix = toolPrefix.exec(raw);
		if (!prefix) break;
		if (depth === 0) source += ':' + prefix[1];
		raw = raw.slice(prefix[0].length).replace(timestampPrefix, '');
	}
	raw = raw.replace(nestPrefix, '');
	return { source, raw, presentation: classifyMessage(raw.trim()) };
}

export function runLogPresentation(entry: Pick<LogEntry, 'stream' | 'text'>): RunLogPresentation {
	return parseLog(entry).presentation;
}

function classifyMessage(line: string): RunLogPresentation {
	const message = line.replace(/^npm\s+/i, '');
	if (/^\$\s+\S/.test(message)) return logStyles.command;
	if (transformFailure.test(message) || parseDiagnostic.test(message)) return logStyles.error;
	if (errorHeader.test(message) || /^\[(?:error|fatal)\]/i.test(message)) return logStyles.error;
	if (warningHeader.test(message) || /^\[warn(?:ing)?\]/i.test(message)) return logStyles.warning;
	// 汇总行中错误优先于警告，兼容两种排列顺序。
	const summary = /^(?:found\s+)?(\d+) (errors?|warnings?)[,，]\s*(\d+) (errors?|warnings?)[.!]?$/i.exec(message);
	if (summary) {
		const errorsFirst = /^error/i.test(summary[2]);
		if (Number(summary[errorsFirst ? 1 : 3])) return logStyles.error;
		return Number(summary[errorsFirst ? 3 : 1]) ? logStyles.warning : logStyles.success;
	}
	const diagnostic = compilerDiagnostic.exec(message);
	if (diagnostic) return diagnostic[1].toLowerCase() === 'warning' ? logStyles.warning : logStyles.error;
	if (diagnosticError.test(message)) return logStyles.error;
	if (/^(?:port\s+)?\d+ is (?:still )?occupied by\s+/i.test(message)) return logStyles.error;
	const exit = processExit.exec(message);
	if (exit) return Number(exit[1] ?? exit[2]) === 0 ? logStyles.success : logStyles.error;
	if (/^(?:found\s+)?[1-9]\d* errors?\b/i.test(message)) return logStyles.error;
	if (/^[1-9]\d* warnings?\b/i.test(message)) return logStyles.warning;
	if (/^(?:build|compiled|built|compilation)\b/i.test(message)) {
		if (/\b[1-9]\d* errors?\b/i.test(message)) return logStyles.error;
		if (/\bwith (?:[1-9]\d* )?warnings?\b/i.test(message)) return logStyles.warning;
	}
	return successMessage.test(message) ? logStyles.success : logStyles.info;
}

export type LogFilter = 'all' | keyof typeof logStyles;

const stackFrame = /^(?:at\s+(?=\S)(?:.*(?:\(|:\d+|\.java|<anonymous>|native\b))|Caused by:|Suppressed:|\.\.\. \d+ more|File ".+", line \d+|--- End of .*stack trace)/;
const pythonException = /^[\w.]*(?:Error|Exception|Interrupt|Exit)(?::|$)/;

export type StackContext = ReadonlyMap<string, "python" | "frames" | "transform">;

// mergeLogs 更新行时替换对象，淘汰行后弱引用可回收。只缓存单行解析，堆栈关系随窗口重算。
export function createLogClassifier() {
	const cache = new WeakMap<LogEntry, ReturnType<typeof parseLog>>();
	return (logs: LogEntry[], context?: StackContext) => classifyRunLogs(logs, context, cache);
}

export function classifyRunLogs(logs: LogEntry[], context?: StackContext, cache?: WeakMap<LogEntry, ReturnType<typeof parseLog>>) {
	const stacks = new Map(context);
	// 窗口外的异常只保留来源和类型，第一条仍可见的帧接替首行参与计数和跳转。
	const truncated = new Set(stacks.keys());
	const errors: LogEntry[] = [];
	let warnings = 0;
	const rows = logs.map(entry => {
		let parsed = cache?.get(entry);
		if (!parsed) {
			parsed = parseLog(entry);
			cache?.set(entry, parsed);
		}
		const { source, raw, presentation } = parsed;
		if (presentation === logStyles.system) {
			stacks.clear();
			truncated.clear();
		}
		const stack = stacks.get(source);
		const firstVisible = truncated.delete(source);
		const line = stack ? raw.trim() : '';
		// Vite 在失败摘要与第一条诊断之间可能输出空行，第二条诊断独立计数。
		if (stack === 'transform' && !line) {
			if (firstVisible) truncated.add(source);
			return { entry, presentation, continuation: false };
		}
		if (stack === 'transform' && parseDiagnostic.test(line)) {
			stacks.delete(source);
			if (firstVisible) errors.push(entry);
			return { entry, presentation, continuation: !firstVisible };
		}
		const pythonEnd = stack === 'python' && pythonException.test(line);
		if (stack && (stackFrame.test(line) || pythonEnd ||
			(stack === 'python' && /^\s+\S/.test(raw) && presentation === logStyles.info))) {
			if (pythonEnd) stacks.delete(source);
			if (firstVisible) errors.push(entry);
			return { entry, presentation: logStyles.error, continuation: !firstVisible };
		}
		stacks.delete(source);
		if (presentation === logStyles.error) {
			errors.push(entry);
			const kind = transformFailure.test(raw.trim()) ? 'transform'
				: /Traceback \(most recent call last\)/i.test(entry.text) ? 'python' : 'frames';
			stacks.set(source, kind);
		}
		if (presentation === logStyles.warning) warnings++;
		return { entry, presentation, continuation: false };
	});
	return { rows, errors, warnings, stacks };
}

// 服务端按 ID 合并轮询和实时消息。无服务端 ID 的本地行只能按对象区分。
export function runLogIdentity(entry: LogEntry): number | LogEntry {
	return entry.id > 0 ? entry.id : entry;
}

export function runLogText(entry: Pick<LogEntry, 'stream' | 'text'>): string {
	return entry.text;
}

export const statusLabels: Record<RunStatus, string> = {
	stopped: '已停止',
	starting: '启动中',
	running: '运行中',
	stopping: '停止中',
	failed: '异常退出',
};

export const statusColors: Record<RunStatus, string> = {
	stopped: '#6b7280',
	starting: '#f59e0b',
	running: '#10b981',
	stopping: '#f59e0b',
	failed: '#ef4444',
};

// 开发进程运行时长的展示口径（项目卡状态色带用，数据源是 runStartedAt）。
// 只认合法且不早于未来的时间；向上取整到分钟，满 1 小时换算成「X 小时 Y 分钟」。
// 时间非法或在未来时返回空串——「算不出」不许伪装成「刚运行 1 分钟」。
export function runDurationLabel(startedAt: string, now: number = Date.now()): string {
	const started = Date.parse(startedAt);
	if (Number.isNaN(started) || started > now) return '';
	const minutes = Math.max(1, Math.round((now - started) / 60_000));
	if (minutes < 60) return `已运行 ${minutes} 分钟`;
	const hours = Math.floor(minutes / 60);
	const rest = minutes % 60;
	return rest === 0 ? `已运行 ${hours} 小时` : `已运行 ${hours} 小时 ${rest} 分钟`;
}
