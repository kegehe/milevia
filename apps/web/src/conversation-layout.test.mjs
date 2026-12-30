import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

const stylesheet = await readFile(new URL("./conversation.css", import.meta.url), "utf8");
// 原理：剪贴板实现已抽到 lib/clipboard.ts（消息复制与代码块复制共用）。
const clipboard = await readFile(new URL("./lib/clipboard.ts", import.meta.url), "utf8");
// 代码已重构，相关代码现在分布在这些文件中：
const types = await readFile(new URL("./lib/types.ts", import.meta.url), "utf8");
const timelineLib = await readFile(new URL("./lib/timeline.ts", import.meta.url), "utf8");
const utilsLib = await readFile(new URL("./lib/utils.ts", import.meta.url), "utf8");
const projectLayout = await readFile(new URL("./components/ProjectLayout.tsx", import.meta.url), "utf8");
const projectLayoutStyles = await readFile(new URL("./components/project-layout.css", import.meta.url), "utf8");
const conversationPage = await readFile(new URL("./pages/ConversationPage.tsx", import.meta.url), "utf8");
const timelineSync = await readFile(new URL("./features/conversation/use-conversation-timeline-sync.ts", import.meta.url), "utf8");
const conversationMessage = await readFile(new URL("./components/ConversationMessage.tsx", import.meta.url), "utf8");
const conversationLayoutHook = await readFile(new URL("./lib/use-conversation-layout.ts", import.meta.url), "utf8");
const taskQueue = await readFile(new URL("./features/tasks/TaskQueue.tsx", import.meta.url), "utf8");
const taskStyles = await readFile(new URL("./tasks.css", import.meta.url), "utf8");
const gitWorkbench = await readFile(new URL("./features/git/GitWorkbench.tsx", import.meta.url), "utf8");
const runPanel = await readFile(new URL("./features/run/ProjectRunPanel.tsx", import.meta.url), "utf8");
const runStyles = await readFile(new URL("./run.css", import.meta.url), "utf8");
const runIndicatorStyles = await readFile(new URL("./run-indicator.css", import.meta.url), "utf8");

const workspaceStyles = stylesheet.slice(stylesheet.indexOf("/* Desktop conversation workspace:"));
const conversationContentStyles = stylesheet.slice(stylesheet.indexOf("/* 对话内容："));

test("desktop shortcut edit buttons reserve space before hover and keyboard focus", () => {
  const base = stylesheet.match(/\.quick-block \.quick-tag-edit\s*\{([^}]*)\}/)?.[1] ?? "";
  assert.match(base, /\bwidth:\s*[1-9]\d*px;/);
  assert.match(base, /opacity:\s*0;/);
  assert.doesNotMatch(base, /transition:[^;]*\bwidth\b/);
  for (const state of ["hover", "focus-within"]) {
    const selector = `.quick-block .quick-tag:${state} .quick-tag-edit`;
    const active = stylesheet.slice(stylesheet.indexOf(selector)).split("}")[0];
    assert.match(active, /opacity:\s*1;/);
    assert.doesNotMatch(active, /\bwidth:/);
  }
});

test("message bubbles use their content width without exceeding the reading measure", () => {
  assert.match(stylesheet, /\.message\s*\{[^}]*display:\s*flex;[^}]*min-width:\s*0;[^}]*width:\s*min\(760px,\s*100%\);[^}]*flex-direction:\s*column;[^}]*align-items:\s*flex-start;/s);
  assert.match(conversationContentStyles, /\.message\s*\{\s*width:\s*fit-content;\s*max-width:\s*min\(832px,\s*100%\);\s*\}/);
  assert.match(conversationContentStyles, /\.message\.user\s*\{\s*width:\s*fit-content;\s*max-width:\s*min\(680px,\s*100%\);\s*\}/);
  assert.match(conversationContentStyles, /\.message\s*>\s*\.markdown\s*\{\s*width:\s*fit-content;\s*max-width:\s*100%;/);
});

test("每条消息（用户与 AI 回复）都能从图标按钮复制", () => {
  // 剪贴板实现：现代 API 优先，非安全上下文 / 权限拒绝时退回 execCommand。
  assert.match(clipboard, /try \{\s*const clipboard = [^;]*navigator\.clipboard[^;]*;/);
  assert.match(clipboard, /if \(clipboard\?\.writeText\) \{\s*await clipboard\.writeText\(content\);\s*return true;\s*}\s*} catch \{/);
  assert.match(clipboard, /document\.execCommand\("copy"\)/);
  assert.match(clipboard, /try \{\s*textarea\.select\(\);[\s\S]*?\} finally \{\s*textarea\.remove\(\);/);
  // 消息按钮在写入失败时给出提示，而不是静默失败。
  assert.match(conversationPage, /copyContent=\{attachmentMessageBody\(message\)\}/);
  assert.match(conversationMessage, /import \{ copyToClipboard \} from "\.\.\/lib\/clipboard";/);
  assert.match(conversationMessage, /contentRef\.current = copyContent;/);
  assert.match(conversationMessage, /async function copy\(content = contentRef\.current\) \{/);
  assert.match(conversationMessage, /if \(!\(await copyToClipboard\(content\)\)\) \{/);
  // 复制按钮不区分角色：用户消息与 AI 回复都带一个（AI 回复此前只能靠框选整段复制）。
  // 2026-11-17 改版（F′ 常驻琉璃座）：按钮常驻在磨砂玻璃动作条里，显形策略
  // （reveal / data-keep）与行内轮数小字已死，代价说明走 data-tip 提示卡。
  assert.doesNotMatch(conversationMessage, /message-copy reveal|data-keep/);
  assert.match(conversationMessage, /<div className="message-actions glass">\s*<button type="button" className=\{`message-copy\$\{copied \? " copied" : ""\}`\}/);
  assert.match(conversationMessage, /data-tip=\{copied \? "已复制" : "复制消息"\}/);
  assert.match(conversationMessage, /copied\s*\? <svg className="message-action-icon message-copy-check"/);
  // 「已复制」小签挂在按钮内（绝对定位到按钮上方），1.5s 后随 copied 态一起消失。
  assert.match(conversationMessage, /\{copied && <span className="copy-toast" role="status">已复制<\/span>\}/);
  // 伪元素画法已死：css 里不再有 ::before/::after 画的双矩形。
  assert.doesNotMatch(stylesheet, /\.message-copy::before/);
  assert.doesNotMatch(stylesheet, /\.message-copy::after/);
  assert.match(stylesheet, /\.message-copy,\s*\n\.message-rewind \{[\s\S]*?width: 26px;[\s\S]*?height: 26px;/);
  assert.match(stylesheet, /\.message-copy\.copied \{ opacity: 1; color: #287a48; \}/);
  assert.match(stylesheet, /\.message-action-icon \{ width: 15px; height: 15px;/);
});

test("stopping an unanswered direct prompt restores it to the composer", () => {
  assert.match(conversationPage, /\{run && <button className="runner-stop" type="button" disabled=\{readOnly \|\| finalizing\} onClick=\{onStop\}/);
  // 2026-10-26 起输入区是 contenteditable 的 .composer-edit；禁用态走 data-disabled
  // （变体优先 data-*），状态集合与旧 textarea 的 disabled 完全一致，一条不许少。
  assert.match(conversationPage, /data-disabled=\{\(readOnlyConversation \|\| sending \|\| clearing \|\| handingOff \|\| changingModel \|\| Boolean\(shortcutBusy\)\) \|\| undefined\}/);
  // 卡外细语行的调用点：usage 读数与 runner 状态同行呈现，三者的顺序必须固定。
  assert.match(conversationPage, /usage=\{usage\} readOnly=\{readOnlyConversation\} stopping=\{stopping\} finalizing=\{savingCheckpoint\} onStop=\{\(\) => void stopRun\(\)\}/);
  // 分支胶囊挂在 meta 行 runner 之后，数据来自会话级 git summary（conversationId 决定读哪个工作区）。
  // 但它必须**只对 Git 项目**渲染：`/api/projects/{id}/git/summary` 对非 Git 目录一律 409
  // （后端 writeGitReadError），画出来就是一条永远「读取失败」、点了也永远失败的胶囊。
  // 判据与 GitWorkbenchPage / 手机端共用 NON_GIT_BRANCH 哨兵，不许就地另写一份。
  assert.match(conversationPage, /import \{ NON_GIT_BRANCH \} from "\.\.\/lib\/types";/);
  assert.match(conversationPage, /\{isGitRepo && gitWorkspaceID !== undefined && <ComposerBranchPill key=\{[^}]+\}[\s\S]*?projectID=\{projectID\} conversationID=\{conversationID\} runKey=\{run\} \/>\}/);
  assert.match(conversationPage, /api<GitBranch\[]>\(`\/api\/projects\/\$\{projectID\}\/git\/branches/);
  assert.match(conversationPage, /api<\{ status: string; errorMessage\?: string \}>\(`\/api\/projects\/\$\{projectID\}\/git\/switch/);
  assert.doesNotMatch(conversationPage, /onClick=\{\(\) => navigate\(`\/projects\/\$\{projectID\}\/git`\)\}/);
  assert.match(conversationPage, /isGitRepo=\{project\.gitBranch !== NON_GIT_BRANCH\}/);
  // 哨兵的字面值同时钉住：它是前后端约定（Go 侧 app.go / git_operations.go 三处写同一个串），
  // 改这里就必须同步改后端，否则判据会静默失真。
  assert.match(types, /export const NON_GIT_BRANCH = "非 Git 目录";/);
  assert.match(conversationPage, /`\/api\/projects\/\$\{projectID\}\/git\/summary\$\{query\}`/);
  // MCP 托盘和可直接打开用量详情的读数都在工具坞内。
  const dockBlock = conversationPage.match(/<div className="composer-dock">[\s\S]*?<\/div>\s*<\/div>/)?.[0] ?? "";
  assert.ok(dockBlock, "找不到工具坞区块");
  assert.match(dockBlock, /<ComposerMcpTray projectID=\{project\.id\} agentID=\{conversation\?\.agentId \|\| "claude-code"\} runKey=\{run\} \/>/);
  assert.match(dockBlock, /<ComposerContext usage=\{usage\} run=\{run\} loadFailed=\{usageLoadFailed\} to=\{dialogParamURL\(location, "usage", "true"\)/);
  assert.match(conversationPage, /<Link className="composer-usage-open" to=\{to\} aria-haspopup="dialog"/);
  assert.match(conversationPage, /<UsageDialog [^>]*usage=\{usage\}[^>]*detailed=\{usageIsDetailed\}/);
  assert.match(dockBlock, /composer-send-wrap/);
  // MCP 托盘只摆前 4 个，其余在 ⋯ 里（菜单本来就逐条列全）。
  // 上限来自实测，不是拍脑袋：托盘 flex:none 不缩，1200–1300px 视口下右栏占掉栅格第三列、
  // 对话区只剩 510px，第 5 个 tile 起就把发送键挤出卡片（5 个溢 18px、8 个溢 114px）。
  assert.match(conversationPage, /const mcpTrayVisibleLimit = 4;/);
  const traySlice = conversationPage.match(/const trayServers = [^\n]*/)?.[0] ?? "";
  assert.match(traySlice, /status\?\.servers\.slice\(0, mcpTrayVisibleLimit\)/);
  assert.match(conversationPage, /trayServers\.length > 0 \? trayServers\.map\(/);
  // 托盘摆不下的那些**必须**还在 ⋯ 的菜单里（菜单仍走全量 status.servers）。
  assert.match(conversationPage, /\{status\.servers\.map\(\(srv\) => \(/);
  // 托盘问的是「本会话现在能用哪些」，请求必须带会话视角：不带 scope=session 时服务端
  // 返回的是「最近一次注入」的历史快照 —— 用户之后在「MCP 连接」里停用某个 server，它
  // 照样挂在托盘上说已连接（管理页却显示已停用）。
  assert.match(conversationPage, /\/api\/projects\/\$\{projectID\}\/mcp\/status\?scope=session&agentId=\$\{encodeURIComponent\(agentID\)\}/);
  // 文案口径：用户看到的是「已连接」，不是实现细节「已注入」；空态同样说「已连接」。
  const mcpTileTitle = conversationPage.match(/const tileTitle = [^\n]*\n[^\n]*/)?.[0] ?? "";
  assert.ok(mcpTileTitle.includes("已连接（"), "托盘 tile 的提示必须说已连接");
  assert.ok(!mcpTileTitle.includes("已注入"), "托盘 tile 不得再出现已注入");
  assert.match(conversationPage, /本次会话还没有已连接的 MCP 服务器/);
  // 工具坞的换行必须在**基类**：视口宽度不是工具坞宽度的可靠代理 —— 1200px 起右侧任务栏
  // 变成栅格第三列（对话区骤降到 510px），821–905px 又是一个窄档，两处都在 ≤820px 那条
  // media query 够不到的地方，只在那里写 flex-wrap 就会把发送键挤出卡片压到任务栏上
  // （实测 821px + 2 个 server 溢 20px、4 个溢 84px；换行后全档 0 溢出）。
  const dockBase = stylesheet.match(/(^|\n)\.composer-dock \{[^}]*\}/)?.[0] ?? "";
  assert.ok(dockBase.includes("flex-wrap: wrap"), "工具坞基类必须自带 flex-wrap: wrap");
  assert.match(stylesheet, /\.composer-dock \.composer-send-wrap \{ margin-left: auto; \}/);
  // 发送按钮必须保持「form 内默认 submit」语义：不得显式声明 type 属性。
  const sendBtn = conversationPage.match(/<button className="primary composer-action composer-send"[^>]*>/)?.[0] ?? "";
  assert.ok(sendBtn && !sendBtn.includes("type="), "发送按钮不得写 type 属性（submit 语义）");
  // 悬停抬升只给可点的 tile（错误态 / ⋯ 才是 button）：已连接的 server 是纯展示 span
  // （cursor: default、无 onClick），给它同样的抬升等于许诺一个点不动的按钮。
  assert.match(stylesheet, /button\.mcp-tile:hover \{/);
  assert.doesNotMatch(stylesheet, /(^|\n)\.mcp-tile:hover \{/);
  // 分支胶囊同一类问题（上面两条同样用浏览器实测过）：
  // ① 读取中那一档是 <span>（没有 onClick），指针与悬停只能给 button，否则「…」也会假装可点；
  // ② 每个**状态类**的悬停必须显式写 —— 状态类 (0,2,0) 与通用 button.branch-pill:hover 平级
  //    又排在后面，不写就会被整个盖掉（detached 曾经悬停一像素都不变）。
  const branchBase = stylesheet.match(/(^|\n)\.branch-pill \{[^}]*\}/)?.[0] ?? "";
  assert.ok(branchBase, "找不到 .branch-pill 基类");
  assert.ok(!branchBase.includes("cursor"), ".branch-pill 基类不得自带 cursor（它会命中不可点的 span）");
  assert.match(stylesheet, /button\.branch-pill \{ cursor: pointer; \}/);
  assert.match(stylesheet, /button\.branch-pill:hover \{/);
  assert.match(stylesheet, /\.branch-pill\.detached:hover \{/);
  assert.match(stylesheet, /\.branch-pill\.error:hover \{/);
  assert.doesNotMatch(stylesheet, /(^|\n)\.branch-pill:hover \{/);
  assert.match(stylesheet, /\.runner-stop \{ display: none; \}/);
  assert.match(stylesheet, /@media \(max-width: 820px\) \{[\s\S]*?\.runner-stop \{[\s\S]*?display:\s*inline-flex;[\s\S]*?\.composer-action\.composer-stop \{ display: none; \}/);
  assert.match(conversationPage, /const pendingUserDrafts = useRef\(new Map<string, string>\(\)\);/);  assert.match(conversationPage, /const assistantOutputRuns = useRef\(new Set<string>\(\)\);/);
  assert.match(conversationPage, /const recordAssistantOutput = useCallback[\s\S]*?if \(outputs\.size > 128\)[\s\S]*?pendingUserDrafts\.current\.delete\(runID\);/);
  assert.match(conversationPage, /pendingUserDrafts\.current\.set\(data\.runId, data\.message\.content\)/);
  assert.match(conversationPage, /const shouldRetractMessage = !assistantOutputRuns\.current\.has\(runID\);\s*const draftToRestore = shouldRetractMessage \? pendingUserDrafts\.current\.get\(runID\) : undefined;/s);
  const restoreBody = conversationPage.match(/const restorePendingUserDraft = [\s\S]*?\n  \};/)?.[0] ?? "";
  assert.match(restoreBody, /draft === undefined && !files\.length/);
  assert.match(restoreBody, /conversationRef\.current\?\.id !== conversationID \|\| conversationRouteVersion\.current !== routeVersion/);
  assert.match(restoreBody, /assistantOutputRuns\.current\.has\(runID\)/);
  assert.match(restoreBody, /addAttachments\(files\)/);
  assert.match(restoreBody, /setText\(\(current\) => current === "" \? draft \?\? "" : current\);/);
  assert.match(conversationPage, /saveConversationDraft\(projectId, conversationID, restoredText\)/);
  // routeVersion 现在先于 conversationID 捕获（停止锁用 conversationId|routeVersion 做键）。
  assert.match(conversationPage, /const routeVersion = conversationRouteVersion\.current;[\s\S]{0,320}?const conversationID = conversation\.id;\s*const runID = run;/s);
  assert.match(conversationPage, /restorePendingUserDraft\(conversationID, routeVersion, runID, draftToRestore, attachmentsToRestore\);/);
  // 强制停止也必须按终态判据收尾：非终态（还在排队 / 不由本机控制）时不能撤回消息、
  // 不能恢复草稿，否则用户会以为那一轮已经没了。
  assert.match(conversationPage, /stopRunInternal\(true, runID\)\.then\(\(result\) => \{[\s\S]{0,240}?runStatusIsFinished\(result\)[\s\S]{0,240}?retractUserMessage\(\);/);
  // 停止失败/超时必须就近上屏：全局错误条在页面顶部，长对话里根本看不到。
  assert.match(conversationPage, /const \[stopNotice, setStopNotice\] = useState\(""\);/);
  assert.match(conversationPage, /composer-stop-note/);
  // 20s 兜底现在写成可重排的 check（请求在飞时每 5s 复查一次），复位与提示仍在同一个函数里。
  assert.match(conversationPage, /const check = \(\) => \{[\s\S]{0,500}?setStopping\(false\);[\s\S]{0,240}?setStopNotice\("停止请求已发出/);
  assert.match(timelineSync, /onRunFinished\(event\.runId\);[\s\S]*?rememberFinishedRun\(event\.runId\);/);
  assert.match(conversationPage, /const clearFinishedRunDrafts = useCallback\(\(runID: string\) => \{\s*pendingUserDrafts\.current\.delete\(runID\);\s*pendingUserAttachments\.current\.delete\(runID\);\s*assistantOutputRuns\.current\.delete\(runID\);/);
});

test("branch status card opens upward and keeps a single source for its readings", () => {
  // 分支胶囊在 composer 最底行：向下弹（top 锚定）会整卡跑出视口——
  // 2026-10-20 的原始 bug。卡片必须 bottom 锚定向上弹，且旧 .branch-menu 不得复活。
  const branchCard = stylesheet.match(/(^|\n)\.branch-card \{[^}]*\}/)?.[0] ?? "";
  assert.ok(branchCard, "找不到 .branch-card 基类");
  assert.ok(branchCard.includes("bottom: calc(100% + 8px)"), "分支状态卡必须 bottom 锚定向上弹出");
  assert.ok(!branchCard.includes("top:"), "分支状态卡不得用 top 锚定向下弹（页面最底行会跑出视口）");
  assert.ok(branchCard.includes("z-index: 20"), "分支状态卡要有 z-index 才能盖过输入卡");
  assert.doesNotMatch(stylesheet, /(^|\n)\.branch-menu[\s{]/);
  // detached 与正常分支共用同一份卡片 JSX（原先两份菜单各写一遍）。
  assert.equal((conversationPage.match(/branch-card" role="group"/g) ?? []).length, 1, "状态卡 JSX 必须只有一份（收口在 branchCard 变量）");
  // 卡内读数与胶囊同源：都消费 dirtyCount / head.ahead/behind，不许出现第二套判据。
  assert.match(conversationPage, /className="stat amber">\{\`\$\{dirtyCount\}处未提交改动\`\}/);
  // 胶囊箭头不设 color：随胶囊文字色走（detached 琥珀 / hover 加深），钉死会在 detached 里混进绿。
  const chevron = stylesheet.match(/(^|\n)\.branch-chevron \{[^}]*\}/)?.[0] ?? "";
  assert.ok(chevron && !chevron.includes("color:"), ".branch-chevron 不得钉死 color（要继承胶囊文字色）");
});

test("persisted conversation history loads without waiting for the realtime socket", () => {
  assert.match(timelineSync, /const refreshHistory = coalesceRefresh\(async \(\) => \{[\s\S]*?setMessages\(\(current\) => dropAfterCutoff\(mergeReloadMessages\(filteredMessages, current\), data\.messagesCutoff, data\.messagesVisibleAfter\)\);/);
  assert.match(timelineSync, /const initialHistoryLoad = reload\(\);\s*connect\(\);/);
  assert.match(timelineSync, /void initialHistoryLoad\.then\(\(loaded\) => \{\s*if \(!loaded && isCurrentConversation\(\)\) void reload\(\);\s*}\);/s);
  assert.match(timelineSync, /let hasOpenedSocket = false;/);
  assert.match(timelineSync, /const reconnecting = hasOpenedSocket;\s*hasOpenedSocket = true;\s*if \(reconnecting\) \{\s*void reload\(\);\s*void refreshUsage\(\);\s*void refreshConversationCheckpoints\(conversation\.id\);\s*return;\s*}/s);
  assert.match(conversationPage, /const abort = new AbortController\(\);/);
  assert.match(conversationPage, /`\/api\/conversations\/\$\{urlConversationId\}\?limit=1`, \{ signal: abort\.signal \}/);
  assert.match(conversationPage, /if \(!isCurrentRoute\(\)\) return;[\s\S]*?rememberConversationTab\(detail\.conversation\.id\)/);
  assert.doesNotMatch(conversationPage, /\/api\/conversations\/\$\{urlConversationId\}\/activate/);
  assert.match(conversationPage, /return \(\) => \{ cancelled = true; abort\.abort\(\); \};/);
  assert.match(conversationPage, /if \(detail\.conversation\.projectId !== projectId\) \{\s*removeUnavailableConversationTabs\(\[urlConversationId\]\);\s*return;/s);
  assert.match(conversationPage, /if \(conversationRef\.current\?\.id === detail\.conversation\.id\) setConversation\(detail\.conversation\);\s*else resetConversationView\(detail\.conversation\);/s);
  assert.match(conversationPage, /const removeUnavailableConversationTabs = useCallback\(\(conversationIDs: string\[\]\) => \{/);
  assert.match(conversationPage, /removeUnavailableConversationTabs\(\(data\.missingConversationIds \|\| \[\]\)\.filter\(isCurrent\)\);/);
  assert.match(conversationPage, /cause as \{ status\?: unknown \}\)\.status === 404\) \{\s*removeUnavailableConversationTabs\(\[urlConversationId\]\);/s);
  assert.match(conversationPage, /const params = new URLSearchParams\(\{ limit: "100" \}\);\s*if \(query\.trim\(\)\) params\.set\("q", query\.trim\(\)\);\s*if \(cursor\) params\.set\("cursor", cursor\);/s);
  assert.match(conversationPage, /const page = await projectApi<ConversationHistoryPage>/);
  assert.match(conversationPage, /setConversationHistoryCursor\(page\.nextCursor\);/);
});

test("background conversation polling preserves search results and advances activity cursors", () => {
  assert.match(conversationPage, /after: state\.readPositions\[conversationId\]/);
  assert.match(conversationPage, /if \(!historyQuery\.trim\(\)\) void requestConversationHistory\("", "", false, true\)\.catch\(\(\) => undefined\);/);
  assert.match(conversationPage, /\[conversationTabs\.openConversationIds\.length, documentVisible, historyQuery, projectId, requestConversationHistory\]/);
  assert.match(conversationPage, /summaryOnly: true/);
  assert.match(conversationPage, /event\.type === "conversation-activity"/);
  assert.match(conversationPage, /event\.type === "conversation-reply"/);
  assert.match(conversationPage, /\[documentVisible, openTabIDs, projectId, syncConversationActivity\]/);
  // 摘要独立于历史搜索。页面隐藏时，两个轮询都暂停。
  assert.match(conversationPage, /if \(!projectId \|\| !documentVisible \|\| !openTabIDs\) return;/);
  assert.match(conversationPage, /if \(!documentVisible\) return;\s*const refreshBackgroundTabs = \(\) => \{/);
  assert.match(conversationPage, /refreshBackgroundTabs\(\);\s*const timer = window\.setInterval\(refreshBackgroundTabs, 8_000\);/);
});

test("shared current conversation refreshes immediately and only frees a tab after activation", () => {
  assert.match(conversationPage, /useLiveStateEventsFor\("projects", projectId, useCallback/);
  assert.match(conversationPage, /if \(!historyQuery\.trim\(\)\) void requestConversationHistory\("", "", false, true\)/);
  assert.match(conversationPage, /sharedCurrent\.id !== urlConversationId && !readClosedConversationIds\(projectId \|\| ""\)\.includes\(sharedCurrent\.id\)[\s\S]*?selectConversationTab\(sharedCurrent\.id, true\)/);
  const selectBody = conversationPage.match(/const selectConversationTab = useCallback\([\s\S]*?\n  \}, \[fail, navigate, projectApi, projectId, rememberConversationTab, urlConversationId\]\);/)?.[0] ?? "";
  assert.ok(selectBody, "找不到共享会话切换函数");
  assert.match(selectBody, /await projectApi<Conversation>\(`\/api\/conversations\/\$\{conversationID\}\/activate`/);
  assert.match(selectBody, /if \(makeRoomForSharedConversation\) \{/);
  assert.ok(selectBody.indexOf("await projectApi<Conversation>") < selectBody.indexOf("if (makeRoomForSharedConversation)"), "激活失败前不应释放本地标签");
});

test("selecting an already-open conversation tab navigates before shared activation resolves", () => {
  const selectBody = conversationPage.match(/const selectConversationTab = useCallback\([\s\S]*?\n  \}, \[fail, navigate, projectApi, projectId, rememberConversationTab, urlConversationId\]\);/)?.[0] ?? "";
  assert.ok(selectBody, "conversation tab selection handler exists");
  const alreadyOpenBranch = selectBody.match(/if \(alreadyOpen\) \{[\s\S]*?\n    \}/)?.[0] ?? "";
  assert.match(alreadyOpenBranch, /rememberConversationTab\(conversationID\)/);
  assert.match(alreadyOpenBranch, /navigate\(`\/projects\/\$\{projectId\}\/conversations\/\$\{conversationID\}`\)/);
  assert.match(alreadyOpenBranch, /void projectApi<Conversation>\([\s\S]*?\/activate/);
  assert.ok(alreadyOpenBranch.indexOf("rememberConversationTab(") < alreadyOpenBranch.indexOf("navigate("));
  assert.ok(alreadyOpenBranch.indexOf("navigate(") < alreadyOpenBranch.indexOf("void projectApi<Conversation>"));
});

test("stale shared-current refreshes cannot undo a recent local tab selection", () => {
  assert.match(conversationPage, /pendingSharedSelectionRef = useRef<\{ conversationID: string \} \| null>\(null\)/);
  assert.match(conversationPage, /const pendingSelection = followShared \? null : \{ conversationID \}/);
  assert.match(conversationPage, /pendingSharedSelectionRef\.current === pendingSelection\) pendingSharedSelectionRef\.current = null/);
  assert.match(conversationPage, /const mayFollowSharedSelection = sharedSelectionShouldFollow\(sharedCurrent\.id\);[\s\S]*?sharedCurrent\.id !== urlConversationId/);
  assert.match(conversationPage, /const mayFollowSharedSelection = sharedSelectionShouldFollow\(sharedCurrent\.id\);[\s\S]*?sharedCurrent\.id === urlConversationId/);
});

test("closing the last tab leaves an empty workspace instead of recreating it", () => {
  assert.match(conversationPage, /const next = restored \|\| list\.find\(\(item\) => item\.isCurrent && !closed\.has\(item\.id\)\) \|\| list\.find\(\(item\) => !closed\.has\(item\.id\)\) \|\| \(list\.length === 0/);
  assert.match(conversationPage, /setConversation\(next\);[\s\S]*?if \(!next\) \{/);
  assert.match(conversationPage, /setConversation\(null\);\s*timelineUpdates\.clearItems\(\);\s*setUsage\(null\);/);
});

test("the HTTP fallback poll also pauses while the window is hidden", () => {
  assert.match(conversationPage, /import \{ useDocumentVisible \} from "\.\.\/lib\/useDocumentVisible";/);
  assert.match(conversationPage, /const documentVisible = useDocumentVisible\(\);/);
  // 这条效果 setup 时不主动拉取（首次加载交给 WebSocket 那侧），所以回到前台必须显式
  // 补一次；「由隐藏转为可见」那一跳靠这个 ref 认出来。ref 必须在 !run 守卫之前无条件
  // 同步，否则 run 为空的那些可见性变化不更新它，下次启动运行会被误判成"刚从后台回来"。
  assert.match(timelineSync, /const prevRunPollVisible = useRef\(documentVisible\);/);
  assert.match(timelineSync, /const becameVisible = documentVisible && !prevRunPollVisible\.current;/);
  assert.match(timelineSync, /prevRunPollVisible\.current = documentVisible;/);
  assert.match(timelineSync, /if \(!conversationID\) return undefined;/);
  assert.match(timelineSync, /if \(!documentVisible\) return undefined;/);
  assert.match(timelineSync, /if \(becameVisible\) void poll\(\);\s*const interval = window\.setInterval\(\(\) => \{ void poll\(\); \}, 15_000\);/);
  assert.match(timelineSync, /const poll = \(\) => pollHistoryRef\.current\?\.\(\);[\s\S]*?\}, \[documentVisible, conversationID\]\);/);
});

test("task queue polling pauses while the window is hidden", () => {
  // 任务队列挂在对话页的侧栏上，裸 10s 轮询会跟着对话页一起在后台空跑。
  assert.match(taskQueue, /import \{ useDocumentVisible \} from "\.\.\/\.\.\/lib\/useDocumentVisible";/);
  assert.match(taskQueue, /const documentVisible = useDocumentVisible\(\);/);
  assert.match(taskQueue, /const prevVisibleRef = useRef\(documentVisible\);/);
  assert.match(taskQueue, /const becameVisible = documentVisible && !prevVisibleRef\.current;\s*prevVisibleRef\.current = documentVisible;\s*if \(!documentVisible\) return;\s*if \(becameVisible\) void loadTasks\(\)\.catch\(\(\) => undefined\);/);
  assert.match(taskQueue, /const interval = window\.setInterval\(\(\) => \{ void loadTasks\(\)\.catch\(\(\) => undefined\); \}, 10_000\);/);
  assert.match(taskQueue, /\}, \[documentVisible, loadTasks\]\);/);
});

test("opening the history dialog issues one refresh and never renders a pending list as empty", () => {
  const page = conversationPage.replace(/\r\n/g, "\n");
  // ① 被超越的刷新必须自报家门，不能返回空数组让调用方误判成"项目里没有会话"。
  assert.match(page, /type ConversationHistoryResult = \{ items: Conversation\[\]; stale: boolean \};/);
  assert.match(page, /const requestVersion = background \? conversationHistoryRequestVersion\.current : \+\+conversationHistoryRequestVersion\.current;/);
  assert.match(page, /if \(requestVersion !== conversationHistoryRequestVersion\.current\) return \{ items: \[\], stale: true \};/);
  assert.match(page, /return \{ items, stale: false \};/);
  // ② 无 id 分支只重试、绝不拿 stale 的空白去判空 —— 那会 POST 出一个凭空多出来的会话，
  //    并把历史列表覆盖成那一条。
  assert.match(page, /if \(result\.stale\) return;\n\s*const list = result\.items;/);
  assert.match(page, /for \(let attempt = 0; result\.stale && attempt < 3 && !cancelled && !conversationTransitionRef\.current; attempt\+\+\) \{/);
  assert.doesNotMatch(page, /const list = await refreshConversationHistory\(\);/);
  // ③ 打开弹窗时父组件已经刷过一次，弹窗不该再补一次必然被作废的搜索。
  assert.match(page, /if \(query === historyQuery\) return;\n\s*const timer = window\.setTimeout\(\(\) => search\(query\), 200\);/);
  // ④ 空列表的三种真相必须分开：还在请求 / 请求失败 / 真的没有。
  assert.match(page, /const emptyText = loading \? "正在加载会话…" : error \? `会话列表加载失败：\$\{error\}` : "没有匹配的会话";/);
  assert.match(page, /const emptyClass = loading \? "history-empty history-loading" : error \? "history-empty history-error" : "history-empty";/);
  assert.match(conversationPage, /<p className=\{emptyClass\}>\{emptyText\}<\/p>/);
  assert.match(conversationPage, /historyQuery=\{historyQuery\} loading=\{historyLoading\} error=\{historyError\}/);
  assert.match(page, /if \(!background && requestVersion === conversationHistoryRequestVersion\.current\) \{\n\s*setHistoryError\(cause instanceof Error \? cause\.message : "无法加载会话列表"\);\n\s*\}/);
  assert.match(page, /setHistoryError\(""\);/);
  assert.match(stylesheet, /\.history-loading \{[^}]*animation: history-loading-pulse/);
  assert.match(stylesheet, /@keyframes history-loading-pulse/);
  assert.match(stylesheet, /@media \(prefers-reduced-motion: reduce\) \{ \.history-loading \{ animation: none; \} \}/);
  assert.match(stylesheet, /\.history-error \{\s*color: #c45034; \}/);
  // ⑤ 只有最后一次请求才有资格结束加载态，否则会先闪一下"没有匹配的会话"。
  assert.match(page, /if \(!background && requestVersion === conversationHistoryRequestVersion\.current\) setHistoryLoading\(false\);/);
  // ⑥ 同一种刷新只发一次：打开弹窗与"切回对话 Tab 后的会话恢复"要的是同一份列表，
  //    各发一次的话后发的那次必然把先发的作废掉。键里必须带 projectId —— 直接从一个项目
  //    跳到另一个项目时本组件不重挂载，少了它新项目会复用上一个项目正在飞行的请求。
  assert.match(page, /const conversationHistoryInflight = useRef\(new Map<string, Promise<ConversationHistoryResult>>\(\)\);/);
  assert.match(page, /const key = `\$\{projectId\}\|\$\{background \? "bg" : "fg"\}\|\$\{query\}\|\$\{cursor\}\|\$\{append \? "1" : "0"\}`;/);
  assert.match(page, /const running = inflight\.get\(key\);\n\s*if \(running\) return running;/);
  assert.match(page, /inflight\.delete\(key\);\n\s*\/\/ 只有"最后一次"请求才有资格结束加载态/);
  // ⑦ 内部"补全/纠正 URL"的导航统一带上弹窗参数，不能顺手把用户刚打开的弹窗关掉。
  assert.match(page, /const DIALOG_SEARCH_PARAMS = \["history", "new", "usage", "execution", "config"\] as const;/);
  assert.match(page, /const conversationURL = useCallback\(\(conversationID\?: string\) => \{/);
  assert.match(page, /DIALOG_SEARCH_PARAMS\.forEach\(\(name\) => \{ const value = searchParamsRef\.current\.get\(name\); if \(value !== null\) carried\.set\(name, value\); \}\);/);
  assert.match(page, /return `\$\{base\}\$\{query \? `\?\$\{query\}` : ""\}`;/);
  // 恢复会话 / 切到相邻会话 / 打开失败回退，三处都要走它。
  assert.match(page, /navigate\(conversationURL\(next\.id\), \{ replace: true \}\);/);
  assert.match(page, /navigate\(conversationURL\(next\.activeConversationId \|\| undefined\), \{ replace: true \}\);/);
  assert.match(page, /navigate\(conversationURL\(fallbackID\), \{ replace: true \}\);/);
  assert.match(page, /if \(urlConversationId\) (?:void )?navigate\(conversationURL\(\), \{ replace: true \}\);/);
  assert.match(page, /readOnlyConversation, clearing, fail, refreshConversationHistory, projectApi, navigate, conversationURL, rememberConversationTab/);
  // ⑧ 切项目后旧项目那份列表结果必须被认出且丢弃（不是"新项目没有会话"）。
  assert.match(page, /const projectIDRef = useRef\(projectId\);\n\s*projectIDRef\.current = projectId;/);
  assert.match(page, /if \(requestProjectID !== projectIDRef\.current\) return \{ items: \[\], stale: true \};/);
  assert.match(page, /const requestProjectID = projectId;/);
});

test("invalid conversation routes always navigate away from an unavailable URL", () => {
  assert.match(conversationPage, /const previous = conversationTabsRef\.current;\s*let next = previous;/s);
  assert.match(conversationPage, /if \(next !== previous\) \{[\s\S]*?setConversationTabs\(next\);\s*\}/s);
  assert.match(conversationPage, /if \(currentRouteID && unavailable\.has\(currentRouteID\)\) \{[\s\S]*?navigate\(conversationURL\(next\.activeConversationId \|\| undefined\), \{ replace: true \}\);/s);
});

test("conversation tabs use roving keyboard navigation and name their panel", () => {
  assert.match(conversationPage, /const navigateConversationTabs = \(event: React\.KeyboardEvent<HTMLElement>\) => \{/);
  assert.match(conversationPage, /\["ArrowLeft", "ArrowRight", "Home", "End"\]/);
  assert.match(conversationPage, /data-conversation-id=\{id\}[\s\S]*?role="tab" tabIndex=\{active \? 0 : -1\} aria-controls="conversation-panel"/);
  assert.match(conversationPage, /className="conversation-tab-list" role="tablist" onKeyDown=\{navigateConversationTabs\}/);
  assert.match(conversationPage, /className="chat-center" id="conversation-panel" role="tabpanel" aria-labelledby=/);
  assert.match(stylesheet, /\.conversation-tab > button:first-child:focus-visible \{[^}]*outline: 2px solid #2b7b68;/s);
});

test("conversation tabs label the active tool from the catalog", () => {
  // 工具名来自服务端目录（agentDisplayName），不再是一句"不是 codex 就是 Claude Code"
  // 的三元式 —— 那种写法会把新增工具静默标成 Claude Code。
  assert.match(conversationPage, /conversation && <span className="conversation-tab-agent">\{agentDisplayName\(conversation\.agentId\)\}<\/span>/);
  assert.match(stylesheet, /\.conversation-tab-agent\s*\{[^}]*white-space:\s*nowrap;/s);
});

test("the new-conversation tool icon defers to the shared official-logo criteria", () => {
  // 官方图标判据只有一份（lib/cli-tools-view.ts 的 agentLogoKey，与 Cli管理页同源）——
  // 弹窗里不再按工具 ID 逐个手绘图形；手绘 SVG 只剩"没有官方图标"那一档的中性兜底。
  assert.match(conversationPage, /function AgentToolIcon\(\{ agent \}: \{ agent: AgentID \}\) \{\s*\n\s*const logo = agentLogoKey\(agent\);/);
  assert.match(conversationPage, /import \{[^}]*\bagentLogoKey\b[^}]*\} from "\.\.\/lib\/cli-tools-view";/);
  // 反面：弹窗组件里不许再出现按工具 ID 分支画图标的老写法（它会把新增工具画成
  // 兜底图形之外的东西，或把某个已知工具的图标盖到别的工具头上）。
  assert.doesNotMatch(conversationPage, /if \(agent === "claude-code"\) return <svg className="new-conversation-agent-icon"/);
  // 不可用的卡片上，官方图标要随卡片一起置灰（img 不吃 color，必须另有 filter）。
  assert.match(stylesheet, /\.new-conversation-agent-card:disabled \.new-conversation-agent-mark img \{[^}]*filter: grayscale\(1\);/s);
  // 徽标类图标（自带底色，CodeBuddy / Qoder）铺满整块牌子，牌子的底色与边框让位 ——
  // 缩在中间就是"小徽标浮在大底板上"。
  assert.match(stylesheet, /\.new-conversation-agent-mark:has\(img\[data-logo-badge\]\) \{ border-color: transparent; background: transparent; \}/);
  assert.match(stylesheet, /\.new-conversation-agent-mark img\[data-logo-badge\] \{ width: 100%; height: 100%; border-radius: inherit; \}/);
  // 中性档判据是"牌位里没有官方 <img>"（:not(:has(img))），**不按工具 ID 枚举** ——
  // 旧写法 :not(.claude-code):not(.codex):not(.codebuddy) 在 Qoder 加入徽标家族时
  // 漏排了：(0,4,0) 的中性底压过 :has 让位那条 (0,2,1)，徽标外圈留一圈灰底灰边。
  assert.match(stylesheet, /\.new-conversation-agent-mark:not\(:has\(img\)\) \{/);
  // 反面：按 ID 枚举的中性档不许回来（它每加一个徽标类工具就要补一个 :not，漏一个就出灰圈）。
  assert.doesNotMatch(stylesheet, /\.new-conversation-agent-mark:not\(\.claude-code\)/);
  // OpenCode / Cursor 官方标是单色黑，给 Cli管理页「其他厂商」同档蓝灰底；
  // 落回基底暖米的话，颜色在说"这是 Claude"。
  assert.match(stylesheet, /\.new-conversation-agent-mark\.opencode, \.new-conversation-agent-mark\.cursor \{/);
});

test("mobile conversation tabs replace the open-tab list with a history dialog trigger", () => {
  assert.match(conversationPage, /function ConversationTabStrip\([\s\S]*?openHistory: \(\) => void;/);
  assert.match(conversationPage, /className="conversation-tab-history"[\s\S]*?onClick=\{openHistory\}/);
  assert.match(conversationPage, /<ConversationTabStrip[\s\S]*?openHistory=\{openConversationHistory\}/);
  assert.match(stylesheet, /@media \(max-width: 820px\)[\s\S]*?\.conversation-tab-list \{ display: none; \}[\s\S]*?\.conversation-tab-history \{[\s\S]*?display: inline-flex;/);
});

test("all composer text sources are cached and conversation switches use the target draft", () => {
  assert.match(conversationPage, /const setComposerText = useCallback/);
  assert.match(conversationPage, /if \(conversationRef\.current\?\.id === conversationID\) setComposerText\(preview\.content, conversationID\);/);
  assert.match(conversationPage, /setComposerText\(inputHistory\[historyIndex\.current!\], undefined, false\);/);
  assert.match(conversationPage, /setComposerText\(draftBeforeHistory\.current, undefined, false\);/);
  assert.match(conversationPage, /const nextDraft = projectId \? getConversationDraft\(projectId, next\.id\) : "";/);
  assert.doesNotMatch(conversationPage, /resetConversationView\(next, false\)/);
});

test("input-history previews do not replace the unsent draft when the page closes", () => {
  assert.match(conversationPage, /const textToPersist = historyIndex\.current === null \? textRef\.current : draftBeforeHistory\.current;/);
  assert.match(conversationPage, /saveConversationDraft\(projectId, conversationID, textToPersist\);/);
});

test("scheduled send holds input until the conversation plus subagents go idle", () => {
  // 预约入口：发送按钮旁的下拉里提供「预约发送」
  assert.match(conversationPage, /composer-send-wrap/, "发送按钮有下拉容器");
  assert.match(conversationPage, /composer-send-more[\s\S]*?aria-expanded=\{showSendMenu\}/, "有切换下拉的小箭头");
  // 立即发送的说明随是否支持插话而不同（canSteer），不能写死一句文案。
  assert.match(conversationPage, /<b>立即发送<\/b><small>\{canSteer \?/s, "下拉提供立即发送");
  assert.match(conversationPage, /<b>预约发送<\/b><small>等当前任务（含子代理）全部结束后，作为新的一轮发送<\/small>/, "下拉提供预约发送说明");
  // 预约：把内容暂存到 ref 驱动的 state，清空输入框
  assert.match(conversationPage, /const scheduleSend = \(\) => \{[\s\S]*?pendingSendRef\.current = content;[\s\S]*?setPendingSendContent\(content\);[\s\S]*?setComposerText\("", conversation\.id\);/s);
  // 取消失约：把内容写回输入框
  assert.match(conversationPage, /const cancelScheduledSend = \(\) => \{[\s\S]*?setComposerText\(existing \? `\$\{existing\}\\n\$\{pending\}` : pending, conversationID\);/s);
  // 空闲判定：主回合结束 且 没有任何子代理仍在运行
  assert.match(conversationPage, /const isConversationIdle = useCallback\(\(\) => \{[\s\S]*?if \(run\) return false;[\s\S]*?for \(const execution of agentExecutions\)[\s\S]*?agent\.status === "running" \|\| agent\.status === "pending"\) return false;/s);
  // 预约判据必须是 `=== null`：只引用技能、没有正文时 pending 是空串，
  // 真值判断会把它当成"没有预约"，预约条挂着却永远不挂起发送。
  assert.match(conversationPage, /if \(pendingSendRef\.current === null\) \{/, "空串预约不能被当成没有预约");
  assert.doesNotMatch(conversationPage, /if \(!pendingSendRef\.current\) \{/, "预约判据不许用真值");
  assert.match(conversationPage, /if \(!fired && pendingSendRef\.current !== null\)/, "拦截重试同样区分空串");
  // 触发：空闲才真正 sendContent（第一个参数是用户正文 draft，技能引用另走 skillRefs 选项）
  assert.match(conversationPage, /if \(!isConversationIdle\(\)\) return false;\s*[\s\S]*?const request = sendContentRef\.current\(draft[,;][\s\S]*?await request;/s);
  // 预约进行中的提示条与取消按钮。
  // 判据是 `!== null` 而不是真值：只引用了一颗技能、一行正文都没写时 content 是空串，
  // 用真值判断会让"预约条"整条消失（预约其实已经生效），用户看不到也取消不掉。
  assert.match(conversationPage, /pendingSendContent !== null && <div className="composer-pending"/);
  assert.match(conversationPage, /composer-pending-cancel[\s\S]*?onClick=\{cancelScheduledSend\}/);
  assert.match(stylesheet, /\.send-menu\s*\{\s*position:\s*absolute;[\s\S]*?bottom:\s*calc\(100%\s*\+\s*8px\);/s);
  assert.match(stylesheet, /\.composer-pending\s*\{[\s\S]*?border:\s*1px solid #d0c98a;/s);
});

test("user-triggered stop or clear cancels a pending scheduled send", () => {
  // 用户主动停止（stopRun）时清空预约，避免停止后又把预约自动发射开启新一轮；不写回输入框以保留草稿恢复
  assert.match(conversationPage, /const stopRun = async \(\) => \{[\s\S]*?clearScheduledSend\(\);/s);
  // 用户主动清空（clearCurrentConversation）时清空预约，避免内容落入被清空的旧会话草稿或被 reset 覆盖。
  // 断言必须锁在这个函数体里：文件后面（stopRun）还有一处 clearScheduledSend()，用 `[\s\S]*?` 跨过去
  // 会被那一处满足 —— 把这里那句删掉也照样绿（2026-09-12 已用变异证明）。先抠函数体再断言。
  const clearBody = conversationPage.match(/const clearCurrentConversation = async \(skipRunGuard = false\) => \{[\s\S]*?\n  \};/)?.[0] ?? "";
  assert.ok(clearBody, "找不到 clearCurrentConversation");
  assert.match(clearBody, /clearScheduledSend\(\);/);
  // 只有用户主动点"撤回预约"按钮才把内容写回输入框
  assert.match(conversationPage, /const cancelScheduledSend = \(\) => \{[\s\S]*?clearScheduledSend\(\);[\s\S]*?setComposerText\(existing \? `\$\{existing\}\\n\$\{pending\}` : pending, conversationID\);/s);
  // 普通发送（含键盘 Enter 提交）会收起发送方式下拉
  assert.match(conversationPage, /const send = \(event: FormEvent\) => \{\s*event\.preventDefault\(\);\s*if \(changingModel\) return;\s*setShowSendMenu\(false\);/s);
});

test("a failed send restores the original draft without changing another conversation's editor", () => {
  assert.match(conversationPage, /const conversationID = conversation\.id;\s*const clientRequestId = options\.clientRequestId \?\? crypto\.randomUUID\(\);\s*const routeVersion = conversationRouteVersion\.current;\s*const content = composeSkillMessage\(draft, refs\);\s*setSending\(true\);/s);
  const catchBody = conversationPage.match(/catch \(cause\) \{\s*if \(!conversationPageActiveRef\.current \|\| conversationRef\.current\?\.id !== conversationID \|\| projectIDRef\.current !== projectId\) \{([\s\S]*?)return false;/s)?.[1];
  assert.ok(catchBody, "离开原会话后应先退出，再恢复当前视图草稿");
  assert.match(catchBody, /restoreStoredDraft\(conversationID, rawContent, files, refs\)/);
  // 合并恢复草稿时不能按发送上限截断，超出的附件应保留给用户处理。
  const restore = conversationPage.match(/const restoreStoredDraft = useCallback\([\s\S]*?\n  \}, \[/)?.[0] ?? "";
  assert.match(restore, /localStorage\.setItem\(key, JSON\.stringify\(merged\)\)/);
  assert.doesNotMatch(restore, /\.slice\(0, 8\)/);
  assert.doesNotMatch(catchBody, /setComposerText|setSkillRefs|updateAttachments|setAttachments/);
});

test("switching conversations from the history dialog closes it before moving the tab", () => {
  // 顺序不能反。closeHistory 现在按 locationRef 里的**最新 location** 拼绝对地址，而
  // locationRef 要到下次渲染才更新 —— 同一次点击里先切 Tab 再关弹窗，它拿到的还是旧会话
  // 的 pathname，会把 selectConversationTab 刚 push 出去的新会话 URL replace 回旧会话；
  // 症状是"在历史弹窗里点另一个会话，怎么点都切不过去"。真浏览器证据（两次 pushState c2 → c1）见
  // .tmp/probe-skill-refs-desktop.mjs 的"切会话"段，变异见 .tmp/mutation-skill-refs.py 的 m16。
  assert.match(conversationPage, /closeHistory\(\);\s*await selectConversationTab\(item\.id\);/);
  assert.doesNotMatch(conversationPage, /selectConversationTab\(item\.id\);\s*closeHistory\(\);/);
});

test("conversation entries keep card styles separate from their layout and align user messages to the reading column", () => {
  assert.match(conversationPage, /const entryClass = item\.kind === "message" \? "message-entry" : item\.kind === "error" \? "error-entry" : item\.kind;/);
  assert.match(conversationPage, /className=\{`timeline-entry \$\{entryClass\}`\}/);
  assert.doesNotMatch(conversationPage, /className=\{`timeline-entry \$\{item\.kind\}`\}/);
  assert.match(stylesheet, /\.timeline-entry\.message-entry,\s*\.timeline-entry\.tool,\s*\.timeline-entry\.system,\s*\.timeline-entry\.error-entry\s*\{\s*display:\s*flex;\s*width:\s*min\(832px,\s*100%\);\s*margin-right:\s*auto;\s*margin-left:\s*auto;\s*padding:\s*0;\s*\}/s);
  assert.match(stylesheet, /\.timeline-entry\.message-entry:has\(\.message\.user\)\s*\{\s*justify-content:\s*flex-end;\s*\}/);
  assert.match(stylesheet, /\.message\.user\s*\{\s*align-items:\s*flex-end;\s*margin-left:\s*auto;\s*margin-right:\s*0;\s*\}/);
  assert.match(stylesheet, /\.timeline::before\s*\{\s*display:\s*none;\s*\}/);
  assert.match(stylesheet, /\.timeline-entry::before\s*\{\s*display:\s*none;\s*\}/);
  assert.match(stylesheet, /\.chat-center \.scroll-buttons\s*\{[^}]*right:\s*18px;[^}]*bottom:\s*calc\(var\(--composer-height,\s*0px\)\s*\+\s*18px\);/s);
  assert.match(stylesheet, /\.scroll-btn-icon\s*\{[^}]*stroke:\s*currentColor;/s);
  assert.match(conversationPage, /<ScrollNavigationIcon direction="top"\s*\/>/);
  assert.match(conversationPage, /<ScrollNavigationIcon direction="bottom"\s*\/>/);
  assert.match(stylesheet, /@media \(min-width: 821px\) and \(max-width: 1199px\)[\s\S]*?\.task-queue-rail\s*\{[^}]*right:\s*16px;/s);
  assert.match(conversationContentStyles, /\.chat-center > \.timeline\s*\{[^}]*padding:\s*28px\s+24px\s+24px;/s);
  assert.match(conversationContentStyles, /@media \(max-width: 820px\)[\s\S]*?\.chat-center > \.timeline\s*\{[^}]*padding:\s*20px\s+16px\s+max\(32px,\s*var\(--composer-height,\s*0px\)\)\s+16px;/s);
});

test("用户消息圆点轨：悬浮预览、点击跳转、当前态随视口高亮", () => {
  // 结构：圆点轨是 chat-center 里的独立组件，渲染在滚动按钮之前；没有用户消息时不渲染。
  assert.match(conversationPage, /const UserMessageDotsRail = memo\(function UserMessageDotsRail\(/);
  assert.match(conversationPage, /<UserMessageDotsRail messages=\{userMessages\} activeIndex=\{userMessageNavigationIndex\} onJump=\{scrollToUserMessage\} \/>/);
  assert.match(conversationPage, /if \(messages\.length === 0\) return null;/);
  // 当前态判据唯一：圆点高亮直接吃 userMessageNavigationIndex，不在圆点轨里重算视口位置。
  assert.match(conversationPage, /className=\{`message-dot-btn\$\{index === activeIndex \? " active" : ""\}`\}/);
  // 交互：点击圆点复用 scrollToUserMessage；预览卡 = 序号 · 时间（formatTime）+ 消息本体摘要。
  assert.match(conversationPage, /onClick=\{\(\) => onJump\(index\)\}/);
  assert.match(conversationPage, /第 \{previewIndex \+ 1\} 条 · \{formatTime\(previewMessage\.createdAt\)\}/);
  assert.match(conversationPage, /<span className="message-dots-preview-body">\{previewMessage\.content\}<\/span>/);
  // 布局：圆点轨叠加在 timeline 行右缘，本体不接收指针（不挡时间线）；轨道消息多时内部自滚动。
  assert.match(stylesheet, /\.message-dots-wrap\s*\{[^}]*grid-row:\s*2;[^}]*position:\s*absolute;[^}]*inset:\s*0;[^}]*pointer-events:\s*none;/s);
  assert.match(stylesheet, /\.message-dots\s*\{[^}]*overflow-y:\s*auto;[^}]*scrollbar-width:\s*none;/s);
  // 底部必须避开滚动按钮组（占 row2 底部约 164px），消息多时圆点不许落到按钮面板背后。
  assert.match(stylesheet, /\.message-dots\s*\{[^}]*bottom:\s*176px;/s);
  // 预览卡必须自己恢复 pointer-events（wrap 是 none 且该属性继承），否则移上去就关闭、点击跳转失效。
  assert.match(stylesheet, /\.message-dots-preview\s*\{[^}]*position:\s*absolute;[^}]*right:\s*36px;[^}]*pointer-events:\s*auto;/s);
  // 窄屏触屏没有悬浮场景，且已有上一条/下一条按钮：整列收起。
  assert.match(stylesheet, /@media \(max-width: 820px\)\s*\{\s*\.message-dots-wrap\s*\{\s*display:\s*none;\s*\}\s*\}/);
});

test("desktop canvas uses three working columns without a page inset", () => {
  assert.match(workspaceStyles, /\.conversation-canvas\s*\{[^}]*width:\s*100%;[^}]*grid-template-columns:\s*minmax\(260px,\s*300px\)\s+minmax\(440px,\s*1fr\)\s+minmax\(280px,\s*340px\);[^}]*margin:\s*0;/s);
  assert.match(conversationPage, /<aside className="quick-tag-rail"[\s\S]*?<section className="chat-center"[^>]*>\s*<ConversationTabStrip[\s\S]*?<section className="timeline"[\s\S]*?<aside className="task-queue-rail"/);
});

test("stop and clear retries with force and reports a force-stop failure", () => {
  assert.match(conversationPage, /\/api\/runs\/\$\{runID\}\/stop\?force=true/);
  assert.match(conversationPage, /function requiresForceStop\(cause: unknown\): boolean[\s\S]*?active_runs_present/);
  assert.match(conversationPage, /if \(requiresForceStop\(cause\)\)/);
  assert.doesNotMatch(conversationPage, /message\.includes\("queued"\)/);
  // 往返之后先校验会话仍是同一条（A 的停止结果不能改 B 的状态），再复位 stopping。
  assert.match(conversationPage, /const result = await stopRunInternal\(false\);[\s\S]{0,240}?if \(!stillHere\(\)\) return;[\s\S]{0,160}?if \(result !== "stopping"\) setStopping\(false\);/s);
  assert.match(conversationPage, /projectApi<\{ conversation: Conversation; activeRunId: string \| null \}>\(`\/api\/conversations\/\$\{conversationID\}\?limit=1`\)/);
  assert.match(conversationPage, /status\.conversation\.status === "idle" && !status\.activeRunId/);
  assert.match(conversationPage, /await stopRunInternal\(true\);\s*}\s*catch \(forceCause\) \{\s*fail\(forceCause instanceof Error \? forceCause\.message : "无法强制停止任务"\);\s*setStopping\(false\);\s*return;/s);
  assert.doesNotMatch(conversationPage, /try \{ await stopRunInternal\(true\); \} catch \{ \/\* best effort \*\/ \}/);
});

test("head actions portal into the project header so the canvas grid stays clean", () => {
  // 操作栏(权限/历史/新会话)通过 createPortal 渲染到 .project-head 的
  // .head-actions-slot，不参与 .conversation-canvas 网格布局。
  // display: contents 会让 .head-actions 漏到网格挤占左列首行，必须避免。
  assert.doesNotMatch(stylesheet, /\.head-actions-menu\s*\{[^}]*display:\s*contents/s);
  assert.match(conversationPage, /createPortal[\s\S]*head-actions-menu[\s\S]*head-actions-slot/);
  assert.match(projectLayout, /head-actions-slot/);
  assert.match(projectLayoutStyles, /\.head-actions-slot\s*\{/);
});

test("project workspaces expose global request failures", () => {
  assert.match(projectLayout, /const \{ error: globalError, setError: setGlobalError, refreshStatuses \} = useProjectContext\(\);/);
  assert.match(projectLayout, /\{globalError && <div className="error-notice" role="alert"><ErrorAlertIcon \/><span>\{globalError\}<\/span><button type="button" title="关闭错误提示" aria-label="关闭错误提示" onClick=\{\(\) => setGlobalError\(""\)\}><svg[\s\S]*?<\/svg><\/button><\/div>\}/);
  assert.match(projectLayout, /<button className="back-projects" type="button" title="返回项目列表" aria-label="返回项目列表"[\s\S]*?<BackProjectsIcon \/><\/button>\s*<h2[^>]*>\{project\.name\}<\/h2>/);
  assert.doesNotMatch(projectLayout, /<label>\{project\.runner\}<\/label>/);
  assert.doesNotMatch(projectLayout, /<code>\{project\.pathDisplay\}<\/code>/);
});

test("desktop conversation is a full-height three-column workspace", () => {
  assert.match(projectLayoutStyles, /\.chat\s*\{[^}]*height:\s*100dvh;[^}]*min-height:\s*0;[^}]*overflow:\s*hidden;/s);
  assert.match(workspaceStyles, /\.conversation-canvas\s*\{[^}]*position:\s*relative;[^}]*width:\s*100%;[^}]*min-height:\s*0;[^}]*grid-template-columns:\s*minmax\(260px,\s*300px\)\s+minmax\(440px,\s*1fr\)\s+minmax\(280px,\s*340px\);/s);
  assert.match(workspaceStyles, /\.quick-tag-rail\s*\{[^}]*align-self:\s*stretch;[^}]*min-height:\s*0;[^}]*overflow-y:\s*auto;/s);
  assert.match(workspaceStyles, /\.task-queue-rail\s*\{[^}]*display:\s*flex;[^}]*min-width:\s*0;[^}]*min-height:\s*0;[^}]*border-left:/s);
  assert.match(workspaceStyles, /\.task-queue-rail \.task-queue-list\s*\{[^}]*min-height:\s*0;[^}]*flex:\s*1;[^}]*overflow-y:\s*auto;/s);
  assert.match(workspaceStyles, /\.chat-center\s*\{[^}]*display:\s*grid;[^}]*min-height:\s*0;[^}]*grid-template-rows:\s*auto\s+minmax\(0,\s*1fr\)\s+auto;/s);
  assert.match(workspaceStyles, /\.chat-center\s*>\s*\.conversation-tab-strip\s*\{[^}]*min-width:\s*0;/s);
  assert.match(workspaceStyles, /\.chat-center > \.timeline\s*\{[^}]*min-height:\s*0;[^}]*overflow-y:\s*auto;/s);
  assert.match(workspaceStyles, /\.chat-center > \.composer\s*\{[^}]*position:\s*static;/s);
  assert.match(workspaceStyles, /@media \(min-width: 821px\) and \(max-width: 1199px\)[\s\S]*?\.task-queue-rail\s*\{[^}]*position:\s*absolute;[^}]*top:\s*56px;[^}]*right:\s*16px;/s);
  assert.match(workspaceStyles, /@media \(max-width: 820px\)[\s\S]*?\.conversation-canvas\s*\{[^}]*grid-template-columns:\s*minmax\(0,\s*1fr\);[^}]*grid-template-rows:\s*auto\s+auto\s+minmax\(0,\s*1fr\);/s);
  assert.match(workspaceStyles, /@media \(max-width: 820px\)[\s\S]*?\.task-queue-rail\s*\{[^}]*grid-column:\s*1;[^}]*grid-row:\s*2;/s);
});

test("task queue has one named landmark", () => {
  assert.match(conversationPage, /<aside className="task-queue-rail" aria-label="任务队列"( data-collapsed=\{conversationPanels\.taskQueue \? "true" : undefined\})?>/);
  assert.match(taskQueue, /return <div className=\{`task-queue \$\{mobileOpen \? "mobile-open" : ""\}`\}>/);
  assert.doesNotMatch(taskQueue, /<section className=\{`task-queue[^>]*aria-label="任务队列"/);
});

test("shortcut and task cards keep their intrinsic row heights", () => {
  // 方案 F 色块分区：左栏是纵向色块流（.quick-actions-row 为 flex column），
  // 块内条目是 hug 胶囊（.quick-block .quick-tag 为 inline-flex + align-items: center），
  // 不再有“两列行高被拉伸”的旧问题；这里钉住纵向流与胶囊的居中排布。
  assert.match(stylesheet, /\.quick-actions-row\s*\{[^}]*flex-direction:\s*column;[^}]*align-items:\s*stretch;/s);
  assert.match(stylesheet, /\.quick-block \.quick-tag\s*\{[^}]*align-items:\s*center;/s);
  assert.match(taskStyles, /\.task-queue-list\s*\{[^}]*align-content:\s*start;[^}]*gap:\s*6px;/s);
});

test("conversation content reserves space for its controls without legacy footer padding", () => {
  assert.match(workspaceStyles, /\.chat-center > \.timeline\s*\{[^}]*padding:\s*32px\s+0\s+20px\s+16px;/s);
  assert.match(workspaceStyles, /@media \(max-width: 820px\)[\s\S]*?\.chat-center > \.timeline\s*\{[^}]*padding:\s*20px\s+0\s+max\(32px, var\(--composer-height, 0px\)\)\s+16px;/);
  assert.doesNotMatch(workspaceStyles, /padding-bottom:\s*(?:130|160)px;/);
  assert.match(conversationPage, /const updateBottomSafeArea = \(\) => \{\s*const followBottom = !autoFollowPaused && userNearBottom\.current;\s*const composerHeight = `\$\{Math\.ceil\(composer\.getBoundingClientRect\(\)\.height\)\}px`;\s*timelineElement\.style\.setProperty\("--composer-height", composerHeight\);\s*timelineElement\.parentElement\?\.style\.setProperty\("--composer-height", composerHeight\);\s*if \(!followBottom\) return;/s);
  assert.match(conversationPage, /const observer = new ResizeObserver\(updateBottomSafeArea\);/);
  assert.match(conversationPage, /if \(userNearBottom\.current\) scrollToBottom\("auto"\);/);
});

test("Codex and Claude use the same version check and update controls", () => {
  // 两个工具走**同一条**泛化端点，工具由 agentID 带上。原先那句
  // `agentID === "codex" ? "codex" : "claude"` 是"把工具名映射成路径段"，
  // 新增工具会被指向 Claude 的路径；这里额外钉住它不许回来。
  assert.match(conversationPage, /\/api\/runners\/\$\{encodeURIComponent\(runnerID\)\}\/agents\/\$\{encodeURIComponent\(agentID\)\}\/check-update/);
  assert.match(conversationPage, /\/api\/runners\/\$\{runnerID\}\/agents\/\$\{encodeURIComponent\(agentID\)\}\/update/);
  assert.doesNotMatch(conversationPage, /agentPath/);
  assert.match(conversationPage, /!run && tool\?\.status === "ready" && <button type="button" className="runner-inline-btn"/);
  // 确认弹窗走专属皮肤类（.modal.update-confirm-dialog），标题的 kicker 仍带工具名 ——
  // 旧断言钉的是 h2「确认更新 {toolName}」，方案A 改版后工具名移进 label、h2 只说事。
  assert.match(conversationPage, /modal update-confirm-dialog/);
  assert.match(conversationPage, /<label>更新 \{toolName\}<\/label>/);
  assert.match(conversationPage, /update-confirm-version is-latest/);
  assert.doesNotMatch(conversationPage, /status: "ready" as const/);
});

test("approval and task-board views keep working inside the workspace", () => {
  assert.match(workspaceStyles, /\.chat-center > \.composer\.has-approval\s*\{[^}]*padding-top:\s*0;/s);
  assert.match(workspaceStyles, /\.chat-center \.approval-banner-body\s*\{[^}]*width:\s*100%;[^}]*min-width:\s*0;[^}]*flex-wrap:\s*wrap;[^}]*padding:\s*12px\s+0;/s);
  assert.match(projectLayoutStyles, /\.workspace-content > \.workspace-tab-panel\s*\{[^}]*min-height:\s*0;[^}]*flex:\s*1;[^}]*overflow:\s*auto;/);
});

test("Git workbench, project runner, and terminal are first-class workspace tabs", () => {
  // Types 在 lib/types.ts
  assert.match(types, /type WorkspaceTab = "conversation" \| "tasks" \| "files" \| "git" \| "run" \| "terminal" \| "insights" \| "bots";/);
  // ProjectLayout 管理 workspace tabs
  assert.match(projectLayout, /const \[workspaceTab, setWorkspaceTab\] = useState<WorkspaceTab>/);
  assert.match(projectLayout, /<nav className="workspace-tabs" role="tablist" aria-label="项目工作区" onKeyDown=\{navigateWorkspaceTabs\}>/);
  assert.match(projectLayout, /role="tab" aria-controls="workspace-panel-git"/);
  assert.match(projectLayout, /role="tab" aria-controls="workspace-panel-terminal"/);
  assert.match(projectLayout, /const navigateWorkspaceTabs = \(event: React\.KeyboardEvent<HTMLElement>\) => \{/);
  assert.match(projectLayout, /\["ArrowLeft", "ArrowRight", "Home", "End"\]/);
  assert.doesNotMatch(projectLayout, /const \[showGit, setShowGit\]/);
  assert.doesNotMatch(projectLayout, /const \[showRun, setShowRun\]/);
  assert.match(projectLayout, /import "\.\/project-layout\.css";/);
  assert.match(projectLayoutStyles, /\.workspace-tabs\s*\{[^}]*display:\s*flex;[^}]*overflow-x:\s*auto;/s);
  assert.match(projectLayoutStyles, /\.workspace-content\s*\{[^}]*display:\s*flex;[^}]*min-height:\s*0;[^}]*flex:\s*1;[^}]*overflow:\s*hidden;/s);
  // 装载 effect：`active && isGitRepo` 时发首屏读取，依赖 [active, isGitRepo, reload]。
  // 写成多行是因为它开头还有一句"身份变了就作废在飞的冲突总览"（见 GitWorkbench 里的说明）。
  assert.match(
    gitWorkbench,
    /useEffect\(\(\) => \{[\s\S]*?if \(active && isGitRepo\) void reload\("initial"\)\.catch\(\(\) => undefined\);\s*\}, \[active, isGitRepo, reload\]\);/,
  );
  assert.match(runPanel, /if \(!active\) return;/);
  // 左右分栏：.run-body 水平排列，左侧日志 flex:1，右侧启动台侧栏保持受控宽度并可独立滚动。
  assert.match(runStyles, /\.run-body\s*\{[^}]*display:\s*flex;[^}]*min-height:\s*0;[^}]*overflow:\s*hidden;/s);
  assert.match(runStyles, /\.run-sidebar\s*\{[^}]*width:\s*360px;[^}]*min-width:\s*320px;[^}]*max-width:\s*420px;[^}]*overflow-y:\s*auto;/s);
  // F2 启动台改版：状态英雄条 + 命令 chips（点谁启动谁）+ 配置默认折叠 + 底部操作按钮。
  assert.match(runStyles, /\.run-launchpad\s*\{/);
  assert.match(runStyles, /\.run-launch-hero\.is-running \.run-launch-dot\s*\{[^}]*background:\s*#25705f;/s);
  assert.match(runPanel, /启动命令 · 点谁启动谁/);
  assert.match(runPanel, /className=\{`run-command-chip\$\{selected \? " is-selected" : ""\}`\}/);
  assert.match(runPanel, /run-launch-primary is-danger/);
  assert.match(runPanel, /启动、重启前会自动保存未保存的配置改动/);
  // 配置默认收起，添加命令时自动展开（chips 只能选不能编辑）。
  assert.match(runPanel, /\{configExpanded && <section className="run-config">/);
  assert.match(runPanel, /setConfigExpanded\(true\);\s*updateConfig/);
  // 折叠时未保存改动不能失去可见性：toggle 转琥珀色（原来「保存 •」常驻的信号）。
  assert.match(runPanel, /run-launch-toggle\$\{configDirty && !configExpanded \? " is-dirty" : ""\}/);
  assert.match(runStyles, /\.run-launch-toggle\.is-dirty\s*\{[^}]*background:\s*#fff6e4;/s);
  // 清除日志改为「图标 + 文字」按钮，不再是孤立图标。
  assert.match(runPanel, /<ClearIcon \/><span>清除日志<\/span>/);
  // 日志流过滤 chips：过滤失败时必须与「真的没有日志」分开说（三态纪律）。
  assert.match(runPanel, /run-log-filters/);
  assert.match(runPanel, /当前过滤下没有日志行/);
  assert.doesNotMatch(runPanel, /run-status-details/);
  // 过滤切换走 applyLogFilter（贴底游标复位），自动滚动 effect 依赖可见内容签名而非数组引用。
  assert.match(runPanel, /const applyLogFilter = useCallback\(\(filter: LogFilter\)/);
  assert.match(runPanel, /const visibleSignature = /);
  assert.doesNotMatch(runPanel, /\}, \[visibleLogs\]\);/);
  // 清除日志的水位线推进用发起时的 maxClearedId 快照，updater 里不得再按 prev 推进。
  assert.match(runPanel, /const maxClearedId = logs\.reduce/);
  assert.match(runPanel, /entry\.id <= 0 \|\| entry\.id > maxClearedId/);
  assert.doesNotMatch(runPanel, /for \(const entry of prev\) clearedThroughLogIDRef/);
  // 命令 chips 与过滤 chips 统一 group+aria-pressed（radio 语义需要 roving tabindex，此处不适用）。
  assert.match(runPanel, /aria-pressed=\{selected\}/);
  assert.doesNotMatch(runPanel, /role="radio"/);
  // 日志终端使用浅薄荷底色与足够的文字对比度，并保留 ANSI 语义颜色。
  assert.match(runStyles, /\.run-log-terminal\s*\{[^}]*background:\s*#f4faf6;/s);
  assert.match(runStyles, /\.run-log-terminal\s*\{[^}]*color:\s*#29473d;/s);
  assert.match(runPanel, /toAnsiSegments\(runLogText\(entry\)\)/);
  assert.match(runStyles, /\.ansi-green, \.ansi-bright-green\s*\{\s*color:\s*#287156;/);
  // 移动端回退为上下布局
  assert.match(runStyles, /@media \(max-width: 820px\)\s*\{[\s\S]*?\.run-body\s*\{[^}]*flex-direction:\s*column;[^}]*overflow-y:\s*auto;/s);
});

test("switching projects does not render an outlet with the previous project context", () => {
  // 切换项目时，若 project 与当前路由 id 不匹配，显示全屏 loading 而非带旧 project 的 outlet。
  assert.match(projectLayout, /if \(loading \|\| !project \|\| project\.id !== projectId\)/);
  // 用单项目接口而非全量列表：不必为一屏数据拉整份列表，且单项目接口不做任何探活。
  assert.match(projectLayout, /api<Project>\(`\/api\/projects\/\$\{projectId\}`\)/);
  // 不再重置 setProject(null)——保留旧数据但靠 id 不匹配守卫，避免全屏闪烁。
  assert.doesNotMatch(projectLayout, /setProject\(null\);/);
});

test("non-git projects still open the Git workspace with an init empty state", () => {
  // 非 git 项目不再被重定向到默认工作区，顶部标签栏始终渲染 Git 工作台入口。
  assert.doesNotMatch(projectLayout, /project\.gitBranch === NON_GIT_BRANCH/);
  assert.doesNotMatch(projectLayout, /endsWith\("\/git"\).*NON_GIT_BRANCH/);
  assert.match(projectLayout, /data-workspace-tab="git"/);
  // 工作台把非 git 状态传入，渲染「初始化 Git 仓库」空态，并走 /git/init 初始化。
  assert.match(gitWorkbench, /initialIsGitRepo/);
  assert.match(gitWorkbench, /git-init-empty/);
  assert.match(gitWorkbench, /\/git\/init/);
  assert.match(gitWorkbench, /未初始化 Git 仓库/);
  // 空态只在非 git 时跳出，不再尝试读取仓库状态。
  assert.match(gitWorkbench, /if \(active && isGitRepo\)/);
});

test("new-conversation dialog offers a jump to the CLI tools manager when none is available", () => {
  // 无可用工具时给出「去管理 CLI 工具」入口，点击关闭弹窗并跳到 /cli-tools。
  assert.match(conversationPage, /new-conversation-manage-tools/);
  assert.match(conversationPage, /去管理 CLI 工具/);
  assert.match(conversationPage, /navigate\("\/cli-tools"\)/);
  assert.match(conversationPage, /runnableAgentEntries\.length > 0 && !runnableAgentEntries\.some\(\(entry\) => isAgentAvailable\(catalogAgentID\(entry\)\)\)/);
  // 配套样式存在。
  assert.match(stylesheet, /\.new-conversation-manage-tools\s*\{/);
});

test("conversation follows streaming updates and explicitly follows dispatched messages", () => {
  assert.match(timelineLib, /function timelineContentVersion\(timeline: TimelineItem\[\], executions: AgentExecution\[\]\): string/);
  assert.match(conversationPage, /const visibleContentVersion = useMemo\(\(\) => timelineContentVersion\(timeline, agentExecutions\), \[timeline, agentExecutions\]\);/);
  assert.match(conversationPage, /scrollToBottom\("auto"\);/);
  assert.match(conversationPage, /\[visibleContentVersion, run, autoFollowPaused, scrollToBottomNextFrame\]/);
  assert.doesNotMatch(conversationPage, /\[timeline\.length, run, autoFollowPaused, scrollToBottom\]/);
  // 窄屏下 timeline overflow: visible，滚动容器是 window
  assert.match(conversationPage, /if \(isNarrowConversationLayout\(\)\) \{\s*\/\/ 窄屏下 timeline overflow: visible/s);
  assert.match(conversationPage, /window\.scrollTo\(\{ top: document\.documentElement\.scrollHeight, behavior \}\);/);
  assert.match(conversationPage, /container\.scrollTo\(\{ top: Math\.max\(0, container\.scrollHeight - container\.clientHeight\), behavior \}\);/);
  // scrollToBottomNextFrame 延迟一帧确保 DOM 更新后再读取 scrollHeight
  assert.match(conversationPage, /const scrollToBottomNextFrame = useCallback\(\(behavior: ScrollBehavior = "auto"\) => \{\s*requestAnimationFrame\(\(\) => scrollToBottom\(behavior\)\);/s);
  assert.match(conversationPage, /const followAfterDispatch = useCallback\(\(\) => \{\s*userNearBottom\.current = true;\s*setHasNewContent\(false\);\s*scrollToBottomNextFrame\("auto"\);/s);
  assert.match(conversationPage, /setRun\(finishedRunIds\.current\.has\(data\.runId\) \? "" : data\.runId\);\s*followAfterDispatch\(\);/);
  assert.match(utilsLib, /export function isNarrowConversationLayout/);
  assert.match(conversationPage, /useEffect\(\(\) => \{\s*userNearBottom\.current = true;\s*setHasNewContent\(false\);/s);
});

test("conversation controls navigate direct user messages and continue through older pages", () => {
  assert.match(conversationPage, /const userMessages = useMemo\(\(\) => primaryMessages\.filter\(\(message\) => message\.role === "user"\)/);
  assert.match(conversationPage, /const userMessageElements = useRef\(new Map<string, HTMLDivElement>\(\)\)/);
  assert.match(conversationPage, /data-user-message-id=\{isUserMessage \? item\.message\.id : undefined\}/);
  assert.match(conversationPage, /const goToPreviousUserMessage = \(\) => \{/);
  assert.match(conversationPage, /if \(loadingOlderHistory\) return;/);
  assert.match(conversationPage, /if \(index === -1 && hasMoreMessageHistory\)/);
  assert.match(conversationPage, /setPendingPreviousUserMessageID\(userMessages\[0\]\.id\)/);
  assert.match(conversationPage, /hasMoreMessageHistory/);
  assert.match(conversationPage, /void loadOlderHistory\(\)\.then/);
  assert.match(conversationPage, /disabled=\{loadingOlderHistory \|\| \(userMessageNavigationIndex <= 0 && !hasMoreMessageHistory\)\}/);
  assert.match(conversationPage, /if \(conversationRef\.current\?\.id !== conversationID\) return;/);
  assert.match(conversationPage, /let low = 0;\s*let high = userMessages\.length - 1;/s);
  assert.match(conversationPage, /const scheduleCurrentUserMessageIndexUpdate = useCallback/);
  assert.match(conversationPage, /if \(userMessageIndexFrame\.current !== null\) return;/);
  assert.match(conversationPage, /title="上一条我的消息"/);
  assert.match(conversationPage, /title="下一条我的消息"/);
  assert.match(stylesheet, /\.scroll-btn:disabled\s*\{/);
});

test("clearing context closes the current tab and starts a fresh conversation with the current agent and policy", () => {
  assert.match(conversationPage, /const clearConversationContext = \(\) => \{/);
  assert.match(conversationPage, /title: "关闭并新建会话"/);
  assert.match(conversationPage, /message: "将关闭当前会话并打开一个新的空白会话。当前内容仍可在历史会话中恢复。"/);
  assert.match(conversationPage, /const clearCurrentConversation = async \(skipRunGuard = false\) => \{/);
  assert.match(conversationPage, /`\/api\/conversations\/\$\{conversationID\}\/clear`/);
  assert.match(conversationPage, /const replaceConversationTab = useCallback\(\(closedConversationID: string, nextConversationID: string\) => \{[\s\S]*?closeConversationTab\(conversationTabsRef\.current, closedConversationID\);[\s\S]*?openConversationTab\(closed, nextConversationID\);/);
  assert.match(conversationPage, /if \(!clearStillOwnsView\(\)\) return;\s*replaceConversationTab\(conversationID, next\.id\);\s*resetConversationView\(next\);/s);
  assert.match(conversationPage, /if \(conversationTransitionRef\.current \|\| !conversation \|\| readOnlyConversation \|\| sending \|\| clearing \|\| stopping \|\| handingOff \|\| shortcutBusy\) return;/);
  assert.match(timelineSync, /const isCurrentConversation = \(\) => !cancelled && conversationRef\.current\?\.id === conversation\.id;/);
  assert.match(timelineSync, /socket\.onmessage = \(raw\) => \{\s*if \(!isCurrentConversation\(\)\) return;/s);
  assert.match(conversationPage, /if \(sending \|\| clearing \|\| stopping \|\| shortcutBusy\) \{ closeHistory\(\); return; \}/);
  assert.match(conversationPage, /disabled=\{readOnlyConversation \|\| !!run \|\| clearing \|\| stopping \|\| handingOff \|\| changingPermission\}/);
  assert.match(conversationPage, /if \(!conversation \|\| readOnlyConversation \|\| conversation\.permissionMode === permissionMode \|\| run \|\| clearing \|\| stopping \|\| handingOff\) return;/);
  assert.match(conversationPage, /if \(!conversation \|\| run \|\| clearing \|\| stopping \|\| handingOff\) return;/);
  assert.match(conversationPage, /const current = result\.items\.find\(\(item\) => item\.isCurrent\);/);
  assert.match(conversationPage, /if \(conversationRef\.current\?\.id !== conversationID\) return;\s*setConversation\(updated\);/s);
  assert.match(conversationPage, /const conversationTransitionRef = useRef\(false\);/);
  assert.match(conversationPage, /const pendingConfirmBusyRef = useRef\(false\);/);
  assert.match(conversationPage, /if \(conversationTransitionRef\.current \|\| !conversation \|\| sending \|\| clearing \|\| shortcutBusy \|\| \(!skipRunGuard && run\)\) return;/);
  assert.match(conversationPage, /for \(let attempt = 0; attempt < 4; attempt\+\+\)/);
  assert.match(conversationPage, /if \(status !== 409 \|\| attempt === 3\) throw cause;/);
  assert.match(conversationPage, /busy=\{pendingConfirmBusy\}/);
  assert.match(conversationPage, /if \(!run\) \{\s*return clearCurrentConversation\(\);/s);
  assert.match(conversationPage, /setRun\(\(active\) => active === currentRun \? "" : active\);\s*return clearCurrentConversation\(true\);/s);
  assert.match(conversationPage, /const conversationRouteVersion = useRef\(0\);/);
  assert.match(conversationPage, /useLayoutEffect\(\(\) => \{\s*conversationRouteVersion\.current\+\+;/s);
  assert.match(conversationPage, /conversationRouteVersion\.current\+\+;/);
  assert.match(conversationPage, /if \(!projectId \|\| conversationTransitionRef\.current\) return;/);
  assert.match(conversationPage, /const clearStillOwnsView = \(\) =>/);
  assert.match(conversationPage, /conversationRouteVersion\.current === routeVersion/);
  assert.match(conversationPage, /setHasNewContent\(false\);\s*userNearBottom\.current = true;/);
  assert.match(conversationPage, /<TaskQueue projectID=\{project\.id\} conversationID=\{conversation\?\.id \|\| ""\}[\s\S]*?dispatchDisabled=\{clearing \|\| stopping \|\| handingOff \|\| !conversation\}/);
  assert.match(taskQueue, /conversationId: dispatchConversationID/);
  assert.match(taskQueue, /conversationIDRef\.current !== dispatchConversationID/);
  assert.match(taskQueue, /setDispatching\(false\);\s*setRedispatchingTaskID\(null\);/);
  assert.match(taskQueue, /const redispatchRequest = useRef\(0\);/);
  assert.match(conversationPage, /<button className="composer-icon-btn danger composer-clear" type="button" title="清空内容并新建对话" aria-label="清空内容并新建对话" disabled=\{readOnlyConversation \|\| sending \|\| clearing \|\| stopping \|\| Boolean\(shortcutBusy\) \|\| handingOff\} onClick=\{clearConversationContext\}><ComposerActionIcon action="clear" \/><\/button>/);
  assert.match(conversationPage, /<button className="composer-icon-btn composer-continue" type="button" title="继续任务" aria-label="继续任务" disabled=\{readOnlyConversation \|\| savingCheckpoint \|\| sending \|\| clearing \|\| stopping \|\| handingOff\} onClick=\{\(\) => void sendContent\("继续", false\)\}><ComposerActionIcon action="continue" \/><\/button>/);
  assert.match(conversationPage, /<button className="primary composer-action composer-send" disabled=\{readOnlyConversation \|\| \(!text\.trim\(\) && skillRefs\.length === 0 && attachments\.length === 0\) \|\| attachmentBusy \|\| workspaceBusy \|\| savingCheckpoint \|\| sending \|\| clearing \|\| stopping \|\| Boolean\(shortcutBusy\) \|\| handingOff\}><ComposerActionIcon action="send" \/>/);
});

test("/clear in the composer and the 清屏 shortcut route through the app clear flow", () => {
  // /clear 是 CLI 的"清屏"命令，但 headless 模式下 CLI 只发 conversation_reset、
  // 不会在应用界面清空历史。输入框键入 /clear 必须拦截并走应用自己的清空流程。
  // 判据用 draft（用户写的正文）而不是 content（拼上技能引用后的上线文本）：
  // 拦截必须在拼接之前完成，否则带着引用的 "/clear" 会绕过这条分支直接发给 CLI。
  assert.match(conversationPage, /if \(draft === "\/clear"\) \{[\s\S]*?clearConversationContext\(\);[\s\S]*?return false;/s);
  // 模板恰好为 /clear 的快捷项（默认"清屏"）同样拦截，不再 POST 给后端/CLI。
  assert.match(conversationPage, /if \(shortcut\.template\.trim\(\) === "\/clear"\) \{[\s\S]*?clearConversationContext\(\);[\s\S]*?return;/s);
  // 其它斜杠命令（/compact 等）仍原样发送，保证原生 CLI 命令链路不受影响。
  assert.match(conversationPage, /const action = shortcut\.defaultAction === "confirm" \? "confirm" : "run";/);
});

test("history dialog deletes one conversation and clears all history", () => {
  // 单条历史对话删除：先确认，再 DELETE，随后关闭对应 Tab 并刷新历史。
  assert.match(conversationPage, /const deleteHistoryConversation = \(item: Conversation\) => \{/);
  assert.match(conversationPage, /title: "删除会话"/);
  assert.match(conversationPage, /confirmLabel: "删除"/);
  assert.match(conversationPage, /const deleteHistoryConversationConfirmed = async \(conversationID: string\) => \{/);
  assert.match(conversationPage, /apiWithTimeout\(`\/api\/conversations\/\$\{conversationID\}`, \{ method: "DELETE" \}, 0, 120_000\)/);
  assert.match(conversationPage, /removeUnavailableConversationTabs\(\[conversationID\]\);/);
  // 历史系统会话是只读记录，不渲染删除按钮。
  assert.match(conversationPage, /!orchestration && <button type="button" className="history-item-delete"/);
  assert.match(conversationPage, /title="删除此会话"/);

  // 全部历史对话清除：确认后 DELETE 项目级端点，按返回的 deletedIds 关闭 Tab。
  // 方案C：影响清单 + 按住 1.2 秒确认（holdMs），不再用一键 confirmLabel。
  assert.match(conversationPage, /const deleteAllHistoryConversations = \(\) => \{/);
  assert.match(conversationPage, /title: "清除全部历史对话"/);
  assert.match(conversationPage, /holdMs: 1200,/);
  assert.match(conversationPage, /holdLabel: "按住 1\.2 秒确认清除",/);
  assert.match(conversationPage, /\{ tone: "del", text: <>永久删除项目下全部会话历史，<b>包含所有消息与运行记录<\/b>，无法恢复<\/> \}/);
  assert.match(conversationPage, /\{ tone: "keep", text: "历史系统会话保留（只读）" \}/);
  // 计数诚实性：搜索态下列表是过滤结果不代表总量（DELETE 删的是项目下全部），必须不给数字。
  assert.match(conversationPage, /const searching = historyQuery\.trim\(\) !== "";/);
  assert.match(conversationPage, /const meta = searching \? undefined :/);
  assert.match(conversationPage, /const deleteAllHistoryConversationsConfirmed = async \(\) => \{/);
	assert.match(conversationPage, /apiWithTimeout<\{ deleted: number; skipped: number; deletedIds\?: string\[\] \}>\(`\/api\/projects\/\$\{projectId\}\/conversations`, \{ method: "DELETE" \}, 0, 120_000\)/);
  assert.match(conversationPage, /deletedIDs = result\.deletedIds \|\| \[\];/);
  assert.match(conversationPage, /removeUnavailableConversationTabs\(deletedIDs\);/);
  assert.match(conversationPage, /className="secondary history-delete-all"/);
  assert.match(conversationPage, />清除全部<\/button>/);

  // 样式配套：行内删除按钮与页脚批量清除按钮。
  assert.match(stylesheet, /\.history-item-delete\s*\{[^}]*width:\s*28px;/s);
  assert.match(stylesheet, /\.history-item-delete:hover:not\(:disabled\)[^{]*\{[^}]*color:\s*#c45034;/);
  assert.match(stylesheet, /\.history-footer-actions\s*\{[^}]*display:\s*flex;[^}]*gap:\s*8px;/s);
  assert.match(stylesheet, /\.history-footer-actions \.history-delete-all\s*\{[^}]*color:\s*#b04a2e;/);
});

test("creating a conversation keeps the newly navigated route", () => {
  const newConversation = conversationPage.match(/const newConversation = async[\s\S]*?\r?\n  };\r?\n\r?\n  const clearConversationContext/);
  assert.ok(newConversation, "newConversation handler should exist");
  assert.match(newConversation[0], /`\/api\/projects\/\$\{projectId\}\/conversations\?new=true`/);
  assert.match(newConversation[0], /navigate\(`\/projects\/\$\{projectId\}\/conversations\/\$\{next\.id\}`, \{ replace: true \}\);/);
  // The target route omits ?new, so a second search-param navigation here
  // would resolve against the old conversation route and undo this redirect.
  assert.doesNotMatch(newConversation[0], /navigate\(`\/projects\/\$\{projectId\}\/conversations\/\$\{next\.id\}`, \{ replace: true \}\);[\s\S]*closeNewConversation\(\);/);
});

test("new conversations start from the configured default permission", () => {
  // 默认权限模式由服务端偏好按工具索引给出；拿不到时用目录声明的默认值，
  // 而不是回落到另一个工具的设置。
  assert.match(conversationPage, /const permissionForAgent = \(agent: AgentID\): PermissionMode => defaults\.agentPermissionModes\?\.\[agent\] \?\? agentEntry\(agent\)\?\.defaultPermissionMode/);
});

test("wide and narrow screens sort prompts and commands in separate vertical lists", () => {
  // 方案 F：左栏是纵向色块流，提示词/命令各自一块浅色底板（.quick-block），块内胶囊换行铺开。
  assert.match(stylesheet, /\.quick-actions-row\s*\{[^}]*display:\s*flex;[^}]*flex-direction:\s*column;/s);
  assert.match(stylesheet, /\.quick-block\.prompt-block\s*\{[^}]*background:\s*#e9f4ec;/s);
  assert.match(stylesheet, /\.quick-block\.command-block\s*\{[^}]*background:\s*#eff4dd;/s);
  assert.match(stylesheet, /\.quick-block \.quick-tag-list\s*\{[^}]*flex-wrap:\s*wrap;/s);
  assert.match(stylesheet, /\.quick-tag-list\.sortable\s*\{[^}]*list-style:\s*none;[^}]*margin:\s*0;[^}]*padding:\s*0;/s);
  assert.match(stylesheet, /\.quick-tag-list\.sortable \.quick-tag-item\s*\{[^}]*cursor:\s*grab;/s);
  assert.match(stylesheet, /\.quick-tag-item\.dragging\s*\{[^}]*opacity:\s*\.55;/);
  assert.match(stylesheet, /\.quick-tag-item\.drop-over\s*>[^}]*\.quick-tag\s*\{[^}]*border-color:\s*#2b6c5e;/);
  // quick-actions-mobile 响应式变体已随「窄屏快捷方式收进 composer 菜单」下线，
  // 死样式连同这里的旧断言一起移除（见下一个测试）。
  assert.match(stylesheet, /@media \(max-width: 820px\)[\s\S]*?\.quick-actions-row\s*\{[^}]*display:\s*none;/);
  assert.match(conversationPage, /function ShortcutSortableList\(/);
  assert.match(conversationPage, /const reorderKind = useCallback\(async \(kind/s);
  assert.match(conversationPage, /`\/api\/projects\/\$\{projectId\}\/shortcuts\/reorder`/);
  // 标签的 title 现在承载三种状态（可用 / 当前 CLI 未提供 / Codex 不可用，见 docs/37），
  // 但"停用"仍是默认分支的那句提示，这里锁住它没有被顺手丢掉。
  assert.match(conversationPage, /: shortcut\.enabled \? shortcut\.template : `\$\{shortcut\.template\}\\n\\n\$\{shortcut\.name\}已停用`;/);
  assert.doesNotMatch(stylesheet, /\.quick-actions-row\s*\{[^}]*overflow-x:\s*auto/s);
});

test("mobile shortcuts collapse into the composer action menu", () => {
  assert.match(conversationPage, /const \[showMobileShortcuts, setShowMobileShortcuts\] = useState\(false\);/);
  assert.match(conversationPage, /className=\{`composer-mobile-shortcut-toggle\$\{showMobileShortcuts \? " open" : ""\}`\}/);
  assert.match(conversationPage, /aria-controls="mobile-shortcut-menu" aria-expanded=\{showMobileShortcuts\}/);
  assert.match(conversationPage, /\{showMobileShortcuts && <section className="mobile-shortcut-menu" id="mobile-shortcut-menu" aria-label="快捷操作">/);
  assert.match(conversationPage, /renderItem=\{renderMobilePromptCell\}/);
  assert.match(conversationPage, /renderItem=\{renderMobileCommandCell\}/);
  assert.match(conversationPage, /\{renderSkillGroup\(\)\}/);
  assert.match(conversationPage, /if \(event\.key === "Escape"\) setShowMobileShortcuts\(false\);/);
  assert.match(stylesheet, /@media \(max-width: 820px\) \{[\s\S]*?\.quick-tag-rail \{ display: none; \}[\s\S]*?\.composer-mobile-shortcut-toggle \{/);
  assert.match(stylesheet, /\.mobile-shortcut-menu \{[\s\S]*?max-height: min\(44dvh, 360px\);[\s\S]*?overflow-y: auto;/);
});

test("agent work is progressive: primary chat stays clean and trace details remain available", () => {
  assert.match(timelineLib, /function subagentTextIndex\(events: Event\[\]\)/);
  assert.match(timelineLib, /function isSubagentMessage\(message: Message, indexedTexts: Map<string, number\[\]>\)/);
  assert.match(timelineLib, /if \(message\.runId\) return false;/);
  assert.match(utilsLib, /function mergeConversationItems<T extends \{ id: string; createdAt: string \}>/);
  assert.match(utilsLib, /function websocketAssistantMessageID\(eventID: string, index: number\)/);
  assert.match(conversationPage, /const primaryMessages = useMemo\(\(\) => messages\.filter\(\(message\) => !isSubagentMessage\(message, knownSubagentTexts\)\)/);
  assert.match(conversationPage, /const agentExecutions = useMemo\(\(\) => buildAgentExecutions\(timelineEvents, messages\)/);
  assert.match(conversationPage, /<ConversationMedia messageId=\{log\.id\} parts=\{log\.parts\}/);
  assert.match(timelineLib, /\["completed", "failed", "stopped", "interrupted", "cancelled"\]\.includes\(execution\.status\)/);
  assert.match(conversationPage, /loadOlderHistory/);
  assert.match(conversationPage, /<AgentExecutionCard key=\{execution\.runId\}/);
  assert.match(conversationPage, /<AgentExecutionDialog execution=/);
  assert.match(timelineLib, /node\.status = "unresolved"/);
  // reload 合完本地消息之后还要按会话回退节点的可见性再滤一遍（本地缓存里可能有被丢掉的回合）。
  assert.match(timelineSync, /setMessages\(\(current\) => dropAfterCutoff\(mergeReloadMessages\(filteredMessages, current\), data\.messagesCutoff, data\.messagesVisibleAfter\)\)/);
  assert.match(timelineSync, /const replayEvents = data\.pendingInteractions\?\.length \? \[\.\.\.data\.pendingInteractions, \.\.\.data\.events\] : data\.events;/);
  assert.match(timelineSync, /setEvents\(\(current\) => dropAfterCutoff\(mergeConversationItems\(replayEvents, current\), data\.messagesCutoff, data\.messagesVisibleAfter\)\)/);
  assert.match(stylesheet, /\.agent-execution-card\s*\{/);
  assert.match(stylesheet, /\.agent-execution-dialog\s*\{/);
});

test("known Codex stdin notices do not render as errors", () => {
  assert.match(timelineLib, /const ignoredCodexStderr = new Set\(\["Reading additional input from stdin\.\.\."\]\);/);
  assert.match(timelineLib, /function isIgnoredCLIStderr\(message: string\): boolean/);
  assert.match(timelineLib, /event\.type === "stderr"[\s\S]*?!isIgnoredCLIStderr\(payload\.message\)/);
});

test("conversation side modules collapse through header toggles and persist per project", () => {
  // 折叠状态按项目持久化到 localStorage。
  assert.match(conversationPage, /import \{ readConversationPanels, writeConversationPanels[\s\S]*?conversation-panels/);
  assert.match(conversationPage, /const \[conversationPanelsState, setConversationPanelsState\] = useState<\{ projectId: string; collapsed: ConversationPanelsState \}>/);
  assert.match(conversationPage, /const conversationPanels = conversationPanelsState\.collapsed;/);
  assert.match(conversationPage, /writeConversationPanels\(projectId, conversationPanelsState\.collapsed\)/);
  // 方案 F：提示词 / 命令 / 技能是三个独立色块，各自折叠（shortcuts / commands / skills）。
  assert.match(conversationPage, /className="quick-block-title" aria-expanded=\{!conversationPanels\.shortcuts\}[\s\S]*?toggleConversationPanel\("shortcuts"\)/);
  assert.match(conversationPage, /className="quick-block-title" aria-expanded=\{!conversationPanels\.commands\}[\s\S]*?toggleConversationPanel\("commands"\)/);
  assert.match(conversationPage, /renderSkillGroup\(\{ collapsible: true, collapsed: conversationPanels\.skills, onToggle: \(\) => toggleConversationPanel\("skills"\) \}\)/);
  assert.match(conversationPage, /toggleConversationPanel\("shortcuts"\)/);
  // 旧版「提示词+命令合并折叠」的键不许回来；commands 是独立键。
  assert.doesNotMatch(conversationPage, /conversationPanels\.prompt/);
  // 折叠箭头会随折叠状态翻转（展开朝上、折叠朝下）。
  assert.match(stylesheet, /\.quick-block\.collapsed \.quick-block-title \.quick-tag-heading-chevron \{[^}]*transform: rotate\(180deg\);/s);
  // 任务队列标题提供折叠箭头；折叠后在宽屏收敛为右侧窄条。
  assert.match(taskQueue, /task-queue-fold[\s\S]*?aria-expanded=\{!collapsed\}[\s\S]*?onClick=\{\(\) => onToggleCollapsed\?\.\(\)\}/);
  // 任务栏已由可调整宽度的布局 hook 管理；data-collapsed 在 hook 中随实际显示状态写入。
  assert.match(conversationPage, /const panes = useConversationLayout\(!readOnlyConversation\);/);
  assert.match(conversationPage, /className="conversation-canvas" ref=\{panes\.canvasRef\}/);
  assert.match(conversationPage, /collapsed=\{panes\.wide && panes\.rightCollapsedVisual\} onToggleCollapsed=\{\(\) => panes\.togglePane\("right"\)\} onExpandCollapsed=\{\(\) => panes\.expandPane\("right"\)\}/);
  assert.match(conversationLayoutHook, /const rightRail = canvas\.querySelector<HTMLElement>\(":scope > \.task-queue-rail"\);/);
  assert.match(conversationLayoutHook, /if \(rightRail\) setFlag\(rightRail, "collapsed", displayed\.rightCollapsed\);/);
  assert.match(stylesheet, /\.task-queue-rail\[data-collapsed="true"\] \.task-queue-panel \{\s*display:\s*none;\s*\}/);
});

test("run indicator stage word joins the per-run text-variant lottery", () => {
  // 文字位变体（K 高亮扫过 / L 填色擦除 / M 弹跳字符 / N 双色脉冲 / O 液态填充）：
  // 与图形位同一套 runId 哈希机制的第二条随机轴 —— 判据在 lib/run-indicator.ts
  //（pickRunTextVariant，种子加 ":text" 后缀与图形位抽取独立），页面只消费不另判。
  assert.match(conversationPage, /import \{[^}]*\bformatStageClock\b[^}]*\bindicatorClockStart\b[^}]*\blatestActiveStage\b[^}]*\bpickRunIndicatorVariant\b[^}]*\bpickRunTextVariant\b[^}]*\bsplitLabelChars\b[^}]*\} from "\.\.\/lib\/run-indicator";/);
  assert.match(conversationPage, /const runTextVariant = run \? pickRunTextVariant\(run\) : null;/);
  assert.match(conversationPage, /indicatorClockStart\(\{ runId: run, stage: stageItem, messages, events, startedAt: currentRun \}\)/);
  assert.match(conversationPage, /<RunIndicatorView variant=\{runIndicatorVariant\} textVariant=\{runTextVariant\} label=\{stageLabel\} stageStartMs=\{clock\.stageStartMs\} totalStartMs=\{clock\.totalStartMs\} \/>/);
  assert.match(conversationPage, /formatStageClock\(now - stageStartMs, 0\)/);
  assert.match(conversationPage, /formatStageClock\(now - totalStartMs, 0\)/);
  assert.match(conversationPage, /stageClock \? `共 \$\{totalClock\}` : totalClock/);
  // 阶段词 span 必须带上 rt- 变体类：丢了它 = 五种文字动效一个都不会出现。
  assert.match(conversationPage, /className=\{`ri-stage rt-\$\{textVariant\}`\}/);
  // 弹跳变体逐字起舞（拆字 + 按字符序内联 delay）；其余变体必须整段渲染 —— 渐变
  // clip:text 的背景要铺满整段，拆开高光就扫不过去了。
  assert.match(conversationPage, /if \(textVariant !== "bounce"\) return label;/);
  assert.match(conversationPage, /splitLabelChars\(label\)\.map\(\(ch, index\) => \(/);
  assert.match(conversationPage, /animationDelay: `\$\{index \* 70\}ms`/);
  // CSS：5 个变体一个不能少（少一个 = 抽到它的 run 的文字没有任何动效）。
  // bounce 作用于拆字后的子 span，选择器带 " span" 后缀，其余整段。
  for (const variant of ["shimmerPro", "wipe", "bounce", "pulse", "liquid"]) {
    assert.match(runIndicatorStyles, new RegExp(`\\.run-indicator \\.ri-stage\\.rt-${variant}( span)?, \\.mobile-agent-processing-stage \\.rt-${variant}( span)? \\{`));
  }
  // 降级块必须显式列出同选择器（具体度压过降级块是复发坑），且 clip:text 变体的
  // 填充色要捞回来 —— 否则动画停了文字仍是透明的，「看得见的降级」才算降级。
  const degraded = runIndicatorStyles.match(/@media \(prefers-reduced-motion: reduce\) \{[\s\S]*?\.ri-stage\.rt-shimmerPro[\s\S]*?\}\s*\}/)?.[0] ?? "";
  assert.ok(degraded, "找不到文字位变体的降级块");
  for (const variant of ["shimmerPro", "wipe", "bounce", "pulse", "liquid"]) {
    assert.match(degraded, new RegExp(`rt-${variant}`));
  }
  assert.match(degraded, /-webkit-text-fill-color: #4c6b60/);
});
