# 68 - Windows 桌面助手调研与实施方案

2026-12-24 · 适用范围为 Milevia Windows 桌面端。

## 当前接入

在 Windows 桌面端首页右上角点击「桌面助手」，或从 Milevia 托盘右键菜单打开。按住麦克风或 `Ctrl+Alt+Space` 说话，松开后提交。首次使用可在助手窗口按住麦克风按钮启用语音。也可打字后按回车。首次控制窗口时，助手会提示授权，确认后继续处理当前指令。全局快捷键会尝试推荐前台窗口，也可手动选择。位置和控件可在「工具与设置」查看。

试试说「帮我往下翻一页」「点一下计算器的等号」或「指出保存」。滚动、点击和写入会显示对应的确认。勾选「此窗口在前台时，允许直接滚动」后，同一授权窗口在前台时可以直接滚动。`Ctrl+Alt+Esc` 停止并撤销当前窗口授权。`Ctrl+Alt+Enter` 可在目标窗口确认已显示的外部动作。模型、项目会话和操作耗时位于「工具与设置」。

从仓库根目录运行 `pnpm --filter @milevia/desktop dev`，开发入口会构建本机控制服务和桌面宿主。

| 功能 | 当前配置与实现 |
| --- | --- |
| 本机语音 | 默认使用 Windows 安装的 System.Speech 识别器。可在助手「语音与模型」填写本机 Whisper 端口。兼容服务需在 `127.0.0.1` 提供 `/v1/audio/transcriptions`，例如 whisper.cpp server 绑定回环地址并设置对应推理路径。转写在松键后提交，也可输入文字。已配置本机 Ollama 时，未匹配本机指令的请求可交给窗口分析。 |
| 选窗、预览和动作 | Windows Graphics Capture 只采集选定窗口。控件指引显示在窗口预览上。UI Automation 提供指定计算器按键、可验证的滚动区域和记事本空白编辑框写入。执行前重新核对当前窗口及控件身份，滚动和写入尽量回读结果。 |
| 视觉与实时模型 | 单帧视觉可配置本机 Ollama 或 OpenAI。实时支持 OpenAI GPT‑Live‑1.2 的 WebRTC 连接及 Gemini Live 的 `BidiGenerateContent` WebSocket。云端共享需显式启用，使用用户填写的独立 API Key。当前面板中的密钥只保留到窗口关闭。 |
| 项目转交 | 支持文本和用户明确保存到项目的 JPEG 附件。发送前显示会话、工作区和执行权限，控制服务最终受理时复核并返回 Run ID。项目截图保存后遵循现有项目附件规则。委派后的项目 Run 可从回执单独停止。 |
| 耗时 | 助手面板可查看最近 20 次选窗后截图、观察、识别、动作和建连等原生请求的耗时。记录存在本机内存，包含操作、毫秒数和是否返回成功。语音句末、实际可见变化以及跨产品 P95 需要独立测量。 |

本机操作、实时模型和项目转交共用一个桌面助手入口。Skydive 同级速度和跨应用成功率按同机对测结果判断。

窗口列表使用系统采集对象绑定原窗口。取得原窗口的画面后才读取控件或执行动作，采集结束后撤销授权。全局确认快捷键只接受界面已显示的提案。Gemini 连接结束时同时撤销本机采集和操作授权。转交发送后若回执丢失，原样重开确认或重载助手沿用原请求 ID。重试记录只保存内容指纹和请求 ID。

已在 Windows 10 19045 的隔离窗口验证原生截图像素、UI Automation 控件读取和停止后释放采集。界面测试覆盖模拟麦克风、动作确认、截图保存响应丢失后的核对和转交重试。控制服务测试覆盖历史会话截图附件、目标复核和请求幂等。本机没有已安装的 Windows 语音识别器，真实语音转写、云模型联调、Windows 11 和 Skydive 同机测速仍待验证。

常用指令在本机识别和执行。需要连续理解语音和画面时接实时模型。涉及仓库分析、修改和测试时，交给指定项目的现有 Claude Code 或 Codex 会话。

可按住快捷键说「打开当前项目的日志」「点一下计算器的等号」或「把这段报错交给当前项目的 Codex 排查」。转交使用当前选择的项目和会话，用户需先预览并确认。

## 1. 调研结论

| 方案 | 证据与取舍 |
| --- | --- |
| 截图加项目会话 | 适合解释报错、分析 UI、修复代码。现有 Codex Runner 以 `codex exec` 按回合启动，可接图片和普通项目上下文。实时捕获、连续操作与本地紧急停止由桌面助手负责。[Codex Runner](../apps/control-server/internal/app/codex_runner.go#L234) |
| Opensky 式操作 | 本地命令可以跳过云端模型。作者用生成语音和模拟桌面测 Gemini Live，句末到首个动作准备好约 1.16–1.31 秒，中位数按连接方式分别统计，实际点击和应用响应在计时范围之外。其 Windows 控件助手在动作前复查窗口和控件身份，值得参考。[延迟测试](https://github.com/saadkamal/opensky/blob/main/docs/latency.md) · [Windows 控件助手](https://github.com/saadkamal/opensky/blob/main/app/controls/windows-helper.cs#L1428) |
| Skydive 式闭环 | Skydive 将持续桌面视频与语音送入模型，操作期间继续更新观察。OpenAI 公布的 17× 和 26× 是对旧版 ChatGPT 电脑操作的提速，OSWorld 2.1 的约 2 分钟是整项任务均值，两组指标采用各自的测量口径。[OpenAI 技术说明](https://openai.com/index/meet-skydive/#a-new-era-of-computing) |
| 专用开放推理栈 | FlashCUA 在一张 B300 上用 Qwen4 和定制推理栈做 30 目标视觉反应测试，平均每个目标 219 ms，同场 Skydive 为 504 ms。MiniSkydive 论文的 13 项实时交互测试则分别给 MiniSkydive 和 Skydive 453.0、814.7 分，满分 1000。开放方案已有单项追平的证据，速度、连续协作质量和部署成本仍需分别比较。专用 GPU 推理作为后续性能路线。[FlashCUA](https://cmu-l3.github.io/blog/2026/flashcua/#reaction-test) · [Skydive-Arena](https://arxiv.org/html/2612.35593v1) |

**本机已有验证。** Windows 10 19045 的交互会话能访问 UI Automation，系统报告支持 Windows Graphics Capture。自建 WPF 窗口做了 4 轮、每轮 100 次热态采样，查找控件到触发按钮事件的中位数约 **5–11 ms**，P95 约 **13–19 ms**。测试窗口获得过焦点。测量范围是已知控件的查找与调用，麦克风、真实窗口捕获、模型推理、应用重绘和后台窗口操作仍待测。此前托盘、Codex 与中继的 12 项既有定向测试通过。

## 2. 架构与职责

```mermaid
flowchart LR
    U["快捷键、文字、按住说话"] --> H["Windows 桌面助手"]
    W["授权窗口"] --> O["窗口与控件观察"]
    O --> H
    H --> L["本机指令与控件定位"]
    H --> V["可选实时语音与视觉模型"]
    L --> X["本机授权检查与动作执行"]
    V --> X
    X --> W
    H --> G["项目目标确认"]
    G --> C["Go 控制服务"]
    C --> P["现有项目 API 与 Agent 会话"]
```

| 层 | 实现决定 |
| --- | --- |
| React / Tauri | 在现有桌面壳增加独立悬浮条，复用托盘的窗口创建与定位能力。悬浮条展示目标窗口、录音或共享状态、动作预览与停止。状态显示保持目标应用焦点，进入文字输入或审批时暂停外部动作。Tauri 默认允许各 WebView 调用已注册的应用命令，助手命令须通过 `AppManifest::commands` 和独立 capability 限定到指定窗口，Rust 再校验当前会话与授权。通用 Web、移动端与托盘 IPC 均不提供桌面动作入口。[Tauri 窗口实现](../apps/desktop/src-tauri/src/main.rs#L1904) · [现有 capability](../apps/desktop/src-tauri/capabilities/default.json) · [Tauri 命令权限](https://v2.tauri.app/security/capabilities/) |
| Windows 执行器 | Rust 宿主负责会话、授权和停止。UI Automation 放在专用工作线程，按需查询目标窗口，订阅焦点与结构变化，执行前回读控件。首期由桌面助手显式枚举与确认顶层窗口，并用同一个已验证的 HWND 调用 Windows Graphics Capture 的 `CreateForWindow`，避免采集对象和操作对象各自选取。采集、推理、执行独立调度并只保留最新待处理帧。UI Automation 超时单独限制，宿主停止不能依赖阻塞的 COM 调用返回。若真实应用中的挂起无法在宿主内隔离，试用前将相关调用放入可回收的本机 helper。[指定窗口捕获](https://learn.microsoft.com/en-us/windows/win32/api/windows.graphics.capture.interop/nf-windows-graphics-capture-interop-igraphicscaptureiteminterop-createforwindow) · [UI Automation 事件](https://learn.microsoft.com/en-us/windows/win32/winauto/uiauto-eventsoverview) · [UI Automation 线程要求](https://learn.microsoft.com/en-us/windows/win32/winauto/uiauto-threading) |
| Go 控制服务 | 项目状态、运行日志和项目 Agent 经现有 API 访问，项目操作继续走原有权限与运行准入。助手的专项受理接口绑定确认目标、文本和用户选中的截图附件。桌面执行器授权由本机管理。[项目与会话 API](../apps/control-server/internal/app/app.go#L1683) |
| 手机与云中继 | 首轮原型在登录且解锁的 Windows 用户会话内运行。后续手机可以复用配对、任务下发和状态展示。现有 JSON RPC 单帧上限 384 KiB，连续音视频需要独立媒体连接和窗口授权。Windows 服务进程与交互式桌面有会话隔离。[远程 RPC](../apps/cloud-control/internal/cloud/rpc.go#L20) · [Windows 交互式服务边界](https://learn.microsoft.com/en-us/windows/win32/services/interactive-services) |

### 2.1 三条执行路径

1. **本机指令。** 识别有明确定义的中文或英文短指令。Milevia 自身功能调用既有 API，外部窗口走控件操作。按住期间采集，松键后交给 Windows 识别器或本机 Whisper。全局停止快捷键独立于麦克风、语音模型和悬浮窗焦点。sherpa-onnx 为流式识别对测候选。[whisper.cpp](https://github.com/ggml-org/whisper.cpp) · [sherpa-onnx 流式中英模型](https://k2-fsa.github.io/sherpa/onnx/pretrained_models/online-transducer/zipformer-transducer-models.html)
2. **实时理解。** 先用单帧视觉模型建立基线，测量一轮「截图、提出动作、本机复验、应用生效」的耗时和成功率。再用 Gemini Live 的 JPEG 帧和工具回调跑通最小连续闭环，其约 1 FPS 的视觉输入适合验证流程和中途改口。GPT‑Live‑1.2 并行验证连续视频和委派延迟。客户端委派由 Milevia 提供所需画面，Responses 委派使用采样帧。三种方式共用本机动作边界；谁读取画面、谁选择动作以及本机是否参与定位，均在结果中说明。[GPT‑Live 委派与图像](https://developers.openai.com/api/docs/guides/live-delegation#add-images-and-visual-context) · [Gemini Live 视频与工具](https://aistudio.google.com/docs/live-api/duplex#live-video)
3. **项目任务。** 打开日志调用既有项目入口。仓库分析、修改与测试交给现有 Agent，转交按 §2.2 校验目标与核对回执。桌面停止只结束桌面工作，项目任务使用该次回执里的 Run ID 单独停止。[项目运行入口](../apps/control-server/internal/app/app.go#L10185) · [Milevia 停止入口](../apps/control-server/internal/app/app.go#L1687)

### 2.2 需提前验证的集成链路

- **原生帧到实时模型。** Windows Graphics Capture 返回原生帧，GPT‑Live 的实时视频入口使用 WebRTC 视频轨。原型并行验证原生帧到兼容视频轨、窄窗口文字清晰度、端到端延迟与停止后的轨道释放。Gemini Live 可先用同一份已授权画面的 JPEG 帧验证工具往返。云端原型使用测试窗口与独立 API 凭据，密钥与会话信令由本机后端管理，WebView 只接收建立连接所需的数据。现有 Tauri CSP 供多个窗口共用，原型优先沿用现有边界；若媒体方案依赖 WebView 直连供应商，先验证助手可独立隔离其网络权限。已登录的 Codex CLI 会话和实时 API 使用独立的凭据与计费。[GPT‑Live WebRTC](https://developers.openai.com/api/docs/guides/voice-webrtc) · [Gemini Live 视频输入](https://aistudio.google.com/docs/live-api/duplex#live-video) · [Tauri CSP](../apps/desktop/src-tauri/tauri.conf.json#L13)
- **文本转交的目标与回执。** 普通消息入口只收文本、附件和请求 ID，无附件请求可能进入现有回合。助手需要在本机控制服务增加受约束的受理入口，复用现有会话准入、工作区和消息持久化逻辑。确认时展示并绑定项目、会话、工作区、Runner、Agent 和有效执行权限。服务端在创建 Run 的最终事务内检查目标仍匹配、会话空闲且没有旧回合收尾，条件不满足时保留草稿。已有同一请求的回执优先返回，超时后按同一会话和请求 ID 核对或原样重试，改目标或内容须重新确认。界面分别显示「发送结果待确认」「已受理」和实际运行状态。普通会话消息可能同步到已配对手机，确认页沿用现有会话的数据边界。[普通消息入口](../apps/control-server/internal/app/app.go#L5703) · [最终准入事务](../apps/control-server/internal/app/app.go#L6458) · [消息与 Run 提交后广播](../apps/control-server/internal/app/app.go#L6602)
- **截图到项目会话。** 本机观察截图存在内存。由用户勾选并确认随任务发送时，项目附件使用确认工作区及请求 ID 保存为 JPEG，沿用现有附件读取与保留规则。保存响应丢失时按原路径核对相同内容，再使用同一请求发送。[附件读取与 Runner 边界](../apps/control-server/internal/app/message_attachments.go#L174)
- **凭据与可用地区。** GPT‑Live 和 Gemini Live 分别检查目标地区、账号权限、模型可用性与预算。接入失败时明确显示原因，本机操作和项目转交照常可用。云端试验默认关闭，由用户选择供应商和共享范围。[OpenAI API 地区](https://developers.openai.com/api/docs/supported-countries) · [Gemini API 地区](https://ai.google.dev/gemini-api/docs/available-regions)

## 3. 操作边界

- **观察与操作分别授权。** 绑定本机用户会话、顶层窗口句柄、进程身份和授权代次。Windows 可能重用 HWND，窗口销毁即使发生在同一进程也必须作废当前目标。布局、焦点和缩放变化使旧控件引用失效。切窗或弹窗时暂停，锁屏、注销、桌面断开或执行器退出时撤销授权并停止捕获，恢复后由用户重新开始。窗口捕获失败、最小化或无有效帧时提示恢复或重新选择。输出范围始终限本次选定窗口。[HWND 重用](https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-iswindow) · [Windows 会话事件](https://learn.microsoft.com/en-us/windows/win32/termserv/wm-wtssession-change)
- **只对可验证的目标写入。** 实际写入要求目标位于前台并提供支持的 UI Automation 模式。模型依照本机短期控件引用提出动作，提交时核对授权、窗口、控件及焦点。目标同名、权限不足或效果未知时进入指引。网页、窗口标题和画面中的文字作为观察内容。[UI Automation](https://learn.microsoft.com/en-us/windows/win32/winauto/uiauto-uiautomationoverview) · [Windows 前台限制](https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-setforegroundwindow)
- **停止与动作提交有明确边界。** 单个桌面会话最多一个写动作在途。停止、改口和目标变化先在宿主撤销旧代次。执行端在系统调用前用同一个本机状态原子领取执行权，排队和预检都不算领取。撤销先发生时拒绝领取。领取先发生时视为一个在途动作，可能在停止后才显现效果。宿主立即显示「已停止接收新动作」，在途结果另行回报。超时后先检查实际状态，未知结果禁止自动重试。若调用进程挂起，回收 helper 后仍需核对目标；新会话必须在旧执行器退出或确认无在途写入后才能恢复。取消模型委派与媒体连接异步进行，迟到结果按会话和代次丢弃。[UI Automation Invoke 行为](https://learn.microsoft.com/en-us/windows/win32/api/uiautomationclient/nf-uiautomationclient-iuiautomationinvokepattern-invoke) · [GPT‑Live 打断与后端工作](https://developers.openai.com/api/docs/guides/live)
- **分别验证应用确认与效果。** 以读回控件状态或新画面为准，动作被接收、UI Automation 返回和任务完成各自记录。状态改变后再提交依赖它的下一步。断线或超时后沿用原动作标识核对结果，持续动作看不到预期变化时暂停，避免反复点击。
- **音频、画面和凭据单独管理。** 默认按住说话，云端实时模式先展示接收方、共享范围和计费，并经用户开启。停止分享时结束媒体轨和对应模型会话，丢弃迟到事件。临时画面和音频在本机内存保留为主，有落盘需求时使用受限临时位置并在到期、退出与下次启动时清理。诊断记录耗时、动作类型和结果码。已发送的数据受供应商处理规则约束，停止分享不撤回已传数据。[GPT‑Live 停止视频与历史帧](https://developers.openai.com/api/docs/guides/voice-webrtc)

**焦点变化的处理。** 在快捷键按下时记录已授权窗口及本轮来源。只显示状态的悬浮条不接收焦点。进入文本输入或确认界面时，暂停写入并使旧控件引用失效。用户确认后，等目标回到前台，再取新控件状态和画面。重新定位后如果控件、原有内容或预期效果与确认时不同，需要重新确认。原窗口已销毁时，由用户重新选择。

### 3.1 首轮控件与快捷键支持

| 场景 | 可执行条件与降级 |
| --- | --- |
| 计算器按钮与滚动 | 计算器使用可识别且支持 `InvokePattern` 的按钮。滚动要求目标容器支持 `ScrollPattern` 且相应方向可滚动。按显示结果或滚动位置回读效果。找不到唯一目标时给出指引。 |
| 文本输入 | 首个写入样例用自建单行编辑框，条件是可写 `ValuePattern`、允许写入已验证控件、当前值符合预期。把 `SetValue` 明确为整体设值。记事本、多行编辑、浏览器富文本、浏览器地址栏和命令输入框单独探测，首轮仅对已验证的普通编辑区开放写入。密码、受保护或无法确认用途的控件只允许安全降级。[ValuePattern 行为](https://learn.microsoft.com/en-us/dotnet/api/system.windows.automation.valuepattern.setvalue) · [Edit 控件属性](https://learn.microsoft.com/en-us/windows/win32/winauto/uiauto-supporteditcontroltype) |
| 浏览器页内查找 | 先测用户手动打开查找框后的识别与指引。只有浏览器及版本通过控件写入和结果回读测试，才列入受控执行。 |
| 按住说话 | Tauri 提供按下和释放事件，Windows 后端通过轮询识别释放。验证组合键冲突、先松修饰键、释放丢失、自动连发与锁屏。异常或超过录音时限时取消该次指令，停止键独立注册并提供可见停止按钮。停止键注册失败时保留文字和指引，关闭真实动作执行。[Tauri 快捷键](https://v2.tauri.app/plugin/global-shortcut/) · [Windows 后端源码](https://github.com/tauri-apps/global-hotkey/blob/dev/src/platform_impl/windows/mod.rs) |

兼容性记录按 Windows 版本、应用版本和操作列出读取、指引、写入与结果回读。试用前至少在目标 Windows 10 19045 和一台受支持的 Windows 11 环境核对。对窗口捕获、麦克风或快捷键不具备条件的机器，分别保留适用的入口。语音模型随包或按需下载的取舍，在量出模型体积、冷启动时间和 CPU 占用后确定。分发前核对模型权重许可，下载方式需有版本和完整性校验。模型缺失、损坏或初始化失败时保留文字入口。

## 4. 验收项目与通过条件

| 项目 | 链路 | 通过条件 |
| --- | --- | --- |
| Windows 原生动作 | 选窗、真实帧、窗口观察、执行、结果回读和停止。 | 覆盖焦点变化、目标关闭重建、最小化、锁定、COM 延迟、停止竞态、100% / 150% 缩放和双屏。使用真实麦克风核对按住时序、误识别和降级。 |
| 项目转交 | 项目与会话选择、目标确认、文本和图片附件、回执及停止指定 Run。 | 覆盖确认后目标变化、会话变忙、网络超时和回执迟到。同一次确认只产生一个 Run。 |
| 视觉与实时模式 | 单帧视觉、Gemini Live 和 GPT‑Live‑1.2 共用同一执行器。 | 用隔离窗口验证打断、改口、画面变化和断线。按 §4.2 同口径对比单帧基线。 |

### 4.1 Windows 验证用例

用自建测试窗口验证原生采集与停止。用计算器、记事本和可滚动窗口验证控件操作，记录执行结果与实际变化。用浏览器验证页内查找指引。云端对测使用隔离测试窗口。

| 验收用例 | 结果判定 |
| --- | --- |
| 前台测试窗口收到「点一下按钮」「写入测试文字」「滚动一页」 | 应用事件与可见结果一致，同一次指令只作用一次。词不确定、目标不唯一或值已变化时，给出指引或要求重新确认。 |
| 预览后出现弹窗、用户切窗，或目标在同一进程中关闭重建 | 测试窗口及新窗口均无旧动作。有意切回时重新观察才允许继续。 |
| 阻塞一个系统调用，随后停止、返回迟到结果并重新开启 | 停止仍可生效，旧回包不产生后续动作。对在途动作标记结果并回读，新授权前检查旧执行器已退出或没有在途写入。 |
| 用测试窗口授权并捕获，再停止共享 | 画面来自本次指定窗口，旧帧不进入下一次会话。未取得 API 权限时记录供应商阻塞，本机阶段照常验收。 |

### 4.2 测量口径

使用本机单调时钟，分别记录实际语音句末、松键、转写结果可用、采集帧可用、模型首个完整动作、执行器接收、系统调用开始和首个可见变化。用独立录音或录屏标记句末与画面变化，审批等待单列。主要场景先各跑至少 30 次作为探索，关键延迟门槛各至少跑 100 次。分别报告硬件、系统版本、冷启动、热态、网络、有效样本数、超时和误动作。

实时适配器交错运行同一批任务，固定每个任务的超时和成功判据。成功样本延迟用于定位瓶颈，选型另看同期完成率与全体试次耗时。全体试次按完成时间比较，未正确完成计为跑满任务时限。成功率差距接近试验波动时扩大样本复测。零错误写入是这批试验的通过条件，可靠性来自失败用例、受控目标和执行时校验。[NIST 二项比例区间](https://www.itl.nist.gov/div898/software/dataplot/refman2/auxillar/exacbino.htm)

| 指标 | 原型验收 |
| --- | --- |
| 明确的本地语音指令 | 按住说话模式以松键到首个可见动作设 **P50 ≤ 400 ms、P95 ≤ 800 ms**，句末到动作同期报告作为实际体感。首轮门槛为支持的明确指令成功率 **≥ 95%**，错误写入 **0 次**。模糊、否定、噪声和权限撤销样本单列，按是否安全拒绝验收。 |
| 视觉反应 | 从随机目标实际出现到正确点击，报告 P50、P95、漏点和误点。随机目标不暴露给 UI Automation 或 DOM，结果以实际点击事件为准。Skydive、Opensky 与 Milevia 记录具体版本、档位及网络。无法复现相同条件时按各自结果记录。 |
| 中断 | 从宿主收到全局停止信号到撤销生效，原型设 **P95 ≤ 100 ms**，并单列实际按键到停止生效。撤销后旧代次 **零新增执行权领取**，已领取的至多一个在途动作单独核对。分别测按键、语音打断与关闭共享。关闭共享须实测媒体停止发送和迟到回包丢弃。 |
| 多步任务 | 用记事本、计算器、浏览器和本地开发预览。逐项检查最终应用状态，报告成功率、通过样本耗时、所有样本耗时、超时和错误动作。 |
| 实时模式选型 | 单独测建连、首个可见动作、改口后首次正确动作和整项任务。建议原型以成功率至少提高 10 个百分点且全体试次的任务 P95 增幅不超过 10%，或成功率至少持平且改口到正确动作的 P50 至少缩短 20% 为通过线。改口失败也计为跑满改口测试时限。两条都须满足零错误写入，结果同时报告建连与静候成本、每个成功任务成本、样本数、超时和网络。 |

以上数值是验收目标，已有公开实测见 §1。以同机、同任务、同口径的数据判断是否达到 Skydive 的通用操作速度。
