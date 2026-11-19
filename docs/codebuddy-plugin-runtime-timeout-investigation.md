# CodeBuddy 插件运行时初始化超时排查

2026-11-16，用户反馈另一台电脑在对话页使用 CodeBuddy 时失败，并补充终端交互正常：

```text
任务执行失败，请查看任务日志后重试。：Plugin runtime refresh settled wait exceeded 5000ms
```

## 代码结论

- `app.go` 的 `submitStreamingRunWithProfile` → `streamingSession` → `codebuddyCLIRunner.StartSession` 启动目标电脑上的 CLI，再通过 `streamJSONSession.Send` 发送输入。
- 启动参数为 `-p --input-format stream-json --output-format stream-json`。`stream_json_session.go` 原来只将 `result` 中的 `is_error` / `error*` subtype 作为失败，并把原始结果交给 `turnFailure`。
- 仓库没有定义这条插件错误或插件刷新 5000ms 门槛。`codebuddy_runner.go` 中版本探测的 5 秒、`stream_json_session.go` 中停止后强杀的 5 秒，均不控制 CLI 插件刷新。
- **确认的 Milevia 漏洞**：CodeBuddy 的 `CliExecutor.writeError` 在首轮投递失败时会发 `{"type":"error","error":"…"}`，不保证补发 `result` 或退出。Milevia 原来仅转发 error 事件，当前回合的 sink 没有释放，后续消息继续排队，可能表现为整个会话无法继续使用。
- 修复后识别 CodeBuddy 独立 error 帧，记录终态原因、停止会话，等原生进程回收后由 `watch` / `finish` 结束当前及排队回合，不再复用失效进程。首条输入前的 error 也同样处理。没有自动重发任务。
- 补充修复收尾竞态：先完成已接收回合的 `TurnFinished`，再发布 `Done`。否则服务端退出 watcher 可能抢先以通用失败落库，导致原始超时原因丢失。回调仍在锁外执行，允许回调调用 `Stop`；启动失败后发送首条消息也直接返回已记录的原始原因。
- 再次复查补齐发送并发边界：回合收尾等待该回合的启动回调返回，避免极早退出时 `TurnFinished` 先落库、迟到的 `TurnStarted` 又注册运行状态；真正写入前重新检查会话状态，已知失败后不再投递；写入失败与独立 error 并发时优先返回已记录的 CLI 原因，避免管道关闭把失败误归为停止。退出错误也供仍在发送中的调用读取。
- 当 `result` 是通用失败描述、`error` 才含插件超时原文时，诊断提示保留 `error` 中的具体原因。
- 再次检查服务端兜底：原来的 `waitForStreamingSessionExit` 只返回退出是否确认，会丢弃 `Done` 携带的错误。没有来得及安装回合 sink 的运行只能由 watcher 收尾，原始错误因而仍可能被通用提示覆盖。现在等待函数同时返回退出错误，watcher 在非主动停止时保留该原因；正常退出但未收到回合结果仍使用原有兜底，主动停止仍为 stopped，退出未确认时仍保留工作区保护。
- 原实现没有 CodeBuddy 专用 `turnError`，英文错误经过 `localizedErrorText` 后被加上通用“查看任务日志”前缀。现在对该错误说明插件初始化超时和已确认的版本兼容问题，保留原始错误。

## 官方版本对照与慢启动复现

从 npm registry 读取各版本官方 headless bundle 后确认：

| 版本 | 插件运行时等待行为 |
| --- | --- |
| 2.181.0 / 2.182.0 | `waitForRefreshSettled` 等待 `refreshTail`，没有这条 5000ms 错误 |
| 2.183.0 | 新增固定 5000ms 等待上限；`waitForPluginRuntimeRefresh` 直接 await，异常可传播为投递失败 |
| 2.184.0 | 保留固定 5000ms 等待上限；`waitForPluginRuntimeRefresh` 捕获异常、记录 warning 并继续 |

下载 2.183.0 / 2.184.0 到独立临时目录，只在临时副本的 startup refresh 开始处注入 16 秒延迟，保持原始 5000ms 超时及其他逻辑。未改用户全局 CLI 或插件配置。两版依赖声明相同，本次使用已安装的对应版本依赖。

- 旧 Milevia + 2.183.0 慢启动：CLI 日志报完全相同的 `Plugin runtime refresh settled wait exceeded 5000ms`；`TestCodebuddyLiveSessionTurn` 一直等到外层 90 秒取消，最终以管道关闭 / context deadline 错误结束，确认独立 error 帧收尾缺失。
- 修复后 + 同一 2.183.0 慢启动副本：`TestCodebuddyLiveStartupErrorSettlesSession` 通过，约 15 秒内按原始错误结束当前及排队回合，确认原生会话退出；不会拖到取消超时。
- 2.184.0 同样慢启动：记录超时 warning，连续两轮真实模型对话通过，约 24 秒。
- 检查电脑原装 2.181.0 和临时官方 2.184.0 的无故障注入连续两轮对话也分别通过，约 14 秒和 13 秒。

这证明 2.183.0 存在可触发相同错误的上游缺陷，同时 Milevia 的错误帧处理会放大故障。故障电脑的实际 CLI 版本尚未提供，不能断言它一定使用 2.183.0；仍需确认 Milevia 和终端是否使用同一份 CLI。

## 已有证据与边界

检查电脑安装的 CodeBuddy 包版本为 2.181.0；其 headless bundle 中 `PluginRuntimeRefreshService.waitForRefreshSettled()` 为 `await this.refreshTail`，没有该 5000ms 错误字符串。这说明不同 CLI 构建的等待实现可能不同，不能用检查电脑的版本推断故障电脑的版本，也不能断言某个版本一定修复了所有插件启动问题。

检查电脑的辅助日志显示，未启用插件时也会执行 startup runtime refresh，个别刷新耗时超过 5 秒。它只能说明慢初始化可能触及这一门槛，不是用户故障现场的复现证据。

尚未取得故障电脑的实际 CLI 版本、安装路径、插件配置和对应失败日志，不能确认其具体慢启动原因。官方版本对照和故障注入已复现相同错误及 Milevia 回合不收尾的问题。

## 在故障电脑上处理

1. 在 Milevia 的“CLI 工具”页确认 CodeBuddy 的实际安装路径与版本；若是 2.183.0，更新至 2.184.0 或更高版本，以免终端更新了另一份全局 CLI。
2. 再次运行任务；更新前后记录版本。终端中的 `codebuddy --version` 只有与 Milevia 解析到同一安装路径时才有比较意义。
3. 若仍失败，查看该 CLI 使用的配置目录下 `logs/<日期>/*.log`，通常为 `~/.codebuddy/logs/`；使用自定义配置目录时以实际目录为准。对照出错时间的 `[PluginRuntime] refresh started/completed`、插件加载和 MCP 日志，定位未完成或耗时较长的阶段。
4. 有自定义插件或 MCP 时逐项停用并复测，先备份相关配置；不要直接清空登录信息、会话历史或整个配置目录。

不要通过放宽任务权限、固定 sleep、修改停止宽限期来处理此错误。也不要在发送首条输入前盲等 `system/init`；该协议的初始化事件可能依赖首条输入。

## 本次验证

- `npm view @tencent-ai/codebuddy-code version --fetch-retries=0 --fetch-timeout=15000` 返回 `2.184.0`。这是排查时的 registry 读数，不代表已在故障电脑验证该版本。
- 在 `apps/control-server` 执行 `go test ./internal/app -run 'Test(CodebuddyPluginRuntimeTimeoutResult|CodebuddyTurnErrorPreservesOtherFailures|StreamJSONSession)' -count=1 -timeout=120s` 通过，覆盖失败帧两个错误字段、中文提示、原始错误保留、避免自动重发，以及共享会话的串行和收尾行为。
- 加入 `CodebuddyTopLevelError` 测试后通过，覆盖独立 error、排队回合收尾、首条输入前失败、失败后拒绝发送及迟到 result 不得冒充成功。真实慢启动故障测试需显式设置 `CODEBUDDY_TEST_EXPECT_PLUGIN_TIMEOUT=1` 和 `CODEBUDDY_TEST_BIN`，常规测试不会注入故障。
- 新增无需安装 CLI、无需联网的真实子进程回归 `TestCodebuddyProcessFailurePersistsAndConversationRecovers`：通过 stdin/stdout 管道输出独立 error 后保持存活，验证原生进程回收、当前及排队 Run 全部失败、原始原因落库、每个 Run 只产生一次终态事件、运行状态释放；同一会话随后启动新进程，warning 不打断执行，连续两轮成功。使用真实 `streamingSession`、`agentRunSink` 和数据库收尾链路。
- `TestCodebuddyDoneFollowsAllTurnCallbacks` 确定性验证退出通知不能先于任一已接收回合的收尾回调，并验证回调调用 `Stop` 不死锁。
- `TestCodebuddyStartupFailureDuringSendPreservesCause` 覆盖写入前和写入期间失败，`TestCodebuddyProcessExitWaitsForTurnStarted` 覆盖启动回调与退出并发；另补 warning 和 Qoder 独立 error 不被新分支误杀的边界测试。故障注入活体测试现在强制要求有效的 `CODEBUDDY_TEST_BIN`，不会静默回退到用户安装的 CLI；子进程夹具即使在 setup 失败时也会启动回收看护。
- 带 `-race` 的相关回归通过，覆盖 CodeBuddy 错误收尾、共享 stream-json、Qoder 参数/错误/注入，以及服务端流式会话排队、停止、退出、超时和重新创建。
- 最终收尾顺序修复后，核心回归重复 10 次通过；原装 2.181.0 和还原为官方原文的临时 2.184.0 各连续两轮真实对话通过，分别约 15 秒、13 秒。未更新全局 CLI。
- 再次复查后，核心回归重复 20 次通过；相关流式会话回归通过 `-race`，新增发送并发与任务状态断言的核心回归再以 `-race -count=3` 通过。子进程夹具同时覆盖普通对话和排队任务，检查 `task_runs` 的状态、完成时间、原始失败原因，以及任务恢复后的成功状态。`go vet ./internal/app` 通过；官方 2.184.0 两轮真实对话复测通过，约 16 秒。
- `TestCodebuddyFailureBeforeSendPersistsCause` 在修复服务端兜底前，确实复现原始插件错误被 `streaming agent session ended unexpectedly` 覆盖；修复后通过，同时覆盖正常退出无结果和主动停止的状态与提示。
- 服务端兜底修复后，相关回归以 `-race -shuffle=on -cpu=1,4 -count=2` 通过（约 47 秒），覆盖错误收尾、排队、停止、重建、Qoder 和真实普通 CLI 容器的多回合生命周期；`go vet ./internal/app` 与相关文件的 `git diff --check` 通过。
- 未更改故障电脑的 CLI、插件或权限配置；未执行提交或发布。
