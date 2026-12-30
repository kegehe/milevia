package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// 本文件实现 wslAgentRunner 的 Run / StartSession：经 wsl.exe 在 WSL 内执行
// claude / codex / opencode CLI。复用 claudeCLIRunner / codexCLIRunner / OpenCode
// 的参数组装与输出解析（args / sessionArgs / profileLaunch / readOutput / readStderr /
// readCodexJSONL / readOpenCodeJSONL），仅进程拉起由本文件实现为 wsl.exe 版本。
//
// 命令形态：wsl.exe -d <distro> --cd <linuxWorkDir> -- <cli> <args>
//   - --cd 设置 WSL 内工作目录（request.ProjectPath 为 UNC，经 uncToWslPath 转换）。
//   - 环境变量经 WSLENV 透传到 WSL 内进程（/u 后缀不转路径）。
//   - 进程清理走 configureProcessGroup / terminateProcessGroup（主进程立即终止 +
//     枚举回收 Windows 侧后代，见 process_windows.go）。包装器异常结束不证明Linux
//     后代已退出，普通目录保护会保留未确认令牌。

// wslForwardEnvKeys 是需经 WSLENV 透传到 WSL 内的环境变量名前缀。managedCLIEnvironment
// 返回的 KEY=VAL 中匹配这些前缀的变量，既设到 wsl.exe 进程 Env，又加入 WSLENV。
// MCP_ 前缀承载 MCP 配置文件里 ${MCP_SEC_*} 占位符的密钥真值（见 mcp_config.go）。
var wslForwardEnvKeys = []string{
	"AUTO_",
	"ANTHROPIC_",
	"OPENAI_",
	"CODEX_HOME",
	"CODEX_",
	"CLAUDE_",
	"OPENCODE_",
	"MCP_",
	// WSL 内同样是 Windows 项目路径（/mnt/<盘符>/）在跑 python 脚本，同样会按 GBK
	// 输出中文；这两个变量必须透传，否则 UTF-8 注入到 wsl.exe 就断了（见
	// output_encoding.go 的 utf8ChildEnv）。
	"PYTHONIOENCODING",
	"PYTHONUTF8",
}

// wslBuildEnv 把 managedCLIEnvironment 产生的 env 列表（KEY=VAL）拆为：
//   - cmdEnv：os.Environ() 之外额外注入 wsl.exe 进程的环境（KEY=VAL 原样）
//   - wslenv：需透传到 WSL 内的变量名列表（用 /u 后缀），拼成 WSLENV 值
//
// os.Environ() 已含 PATH/USERPROFILE 等 Windows 变量；额外注入的是 AUTO_*/凭据等。
func wslBuildEnv(managedEnv []string, extraForward ...string) (cmdEnv []string, wslenv string) {
	extra := map[string]bool{}
	for _, name := range extraForward {
		name = strings.TrimSpace(name)
		if name != "" {
			extra[strings.ToUpper(name)] = true
		}
	}
	var forwarded []string
	for _, item := range managedEnv {
		cmdEnv = append(cmdEnv, item)
		name, _, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(name)
		matched := extra[upper]
		if !matched {
			for _, prefix := range wslForwardEnvKeys {
				if strings.HasPrefix(upper, prefix) {
					matched = true
					break
				}
			}
		}
		if matched {
			forwarded = append(forwarded, name+"/u")
		}
	}
	if len(forwarded) > 0 {
		wslenv = strings.Join(forwarded, ":")
	}
	return cmdEnv, wslenv
}

// envNames 从 KEY=VAL 列表中取出变量名。
func envNames(pairs []string) []string {
	names := make([]string, 0, len(pairs))
	for _, item := range pairs {
		name, _, ok := strings.Cut(item, "=")
		if ok && strings.TrimSpace(name) != "" {
			names = append(names, name)
		}
	}
	return names
}

// wslCodexEnvironment makes the persistent managed CODEX_HOME accessible to
// the Linux Codex process. The control service owns this directory on Windows,
// while WSL sees the same files through /mnt/<drive>.
func wslCodexEnvironment(environment []string) []string {
	result := append([]string(nil), environment...)
	for index, item := range result {
		if key, home, found := strings.Cut(item, "="); found && strings.EqualFold(key, "CODEX_HOME") {
			result[index] = "CODEX_HOME=" + windowsToWSLMntPath(home)
		}
	}
	return result
}

// wslLinuxWorkDir 把请求的 UNC 项目路径转为 WSL 内 Linux 路径；转换失败时回退到
// WSL home（$HOME），保证 claude/codex 总有合法工作目录。
func (r *wslAgentRunner) wslLinuxWorkDir(projectPath string) string {
	if linux, ok := uncToWslPath(projectPath, r.distro); ok && linux != "" {
		return linux
	}
	return r.claude.config.AllowedRoot // 兜底；正常路径下 uncToWslPath 必成功
}

// wslClaudeCommand 构造在 WSL 内执行 claude 的 wsl.exe 命令。
//
// wsl.exe 会把 `--` 后的所有参数重组为单条命令行，交给发行版默认 shell（本机为 zsh）
// 重新展开执行——而非原样作为 argv 透传。若 `--settings <json>`（含 { } [ ] " 等
// shell 特殊字符）或 prompt 未经保护，zsh 会做 glob/花括号展开并把 JSON 拆散/报
// "no matches found" / "bad pattern"，导致审批 hook 无法注册、整个会话以 exit 1 失败。
// 更糟的是参数还要穿过 Go 的 Windows argv 转义（含 " 的实参会被改写为 \" ），单引号
// 包裹无法同时兼顾两层。因此对有 shell 特殊字符的参数用 wslEncodeArg 做 base64 编码：
// 编码串不含任何 shell 特殊字符，可原样穿过 Windows argv；再以 $(echo <b64> | base64 -d)
// 命令替换形式放入命令行，zsh 展开后还原出与原始 argv 完全等值的字面量，JSON/prompt
// 均不被破坏。
func (r *wslAgentRunner) wslClaudeCommand(ctx context.Context, args []string, env []string, linuxWorkDir string) *exec.Cmd {
	cmdEnv, wslenv := wslBuildEnv(env)
	if wslenv != "" {
		cmdEnv = append(cmdEnv, "WSLENV="+wslenv)
	}
	wslArgs := []string{"-d", r.distro, "--cd", linuxWorkDir, "--", r.claude.claudeBinary()}
	for _, a := range args {
		wslArgs = append(wslArgs, wslEncodeArg(a))
	}
	cmd := wslCommand(ctx, wslArgs...)
	cmd.Env = cmdEnv
	configureProcessGroup(cmd)
	return cmd
}

// wslEncodeArg 对单个参数做 WSL 安全编码。若参数不含任何 shell/Windows argv 特殊字符，
// 原样返回（保持命令可读、参数语义不变）；否则把它 base64 编码，返回
// `$(echo <b64> | base64 -d)` 命令替换形式：wsl.exe 经 zsh 展开后，该参数被还原为等值
// 的字面量单 token。base64 仅含 [A-Za-z0-9+/=]，不含空格/引号/反斜杠等会被 Go 的
// Windows argv 转义或 zsh 括配的字符，故能在两层间无损穿越。空串原样返回（不编码，
// 避免把空参数变成整个 decode 表达式）。
func wslEncodeArg(arg string) string {
	if arg == "" {
		return arg
	}
	special := false
	for _, r := range arg {
		if strings.ContainsRune(" \t\n'\"\\{}[]()*?$;&|<>#~`", r) {
			special = true
			break
		}
	}
	if !special {
		return arg
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(arg))
	return "$(echo " + encoded + " | base64 -d)"
}

// wslInnerToken 把单个参数编码为 WSL sh 脚本体内可安全插入的"双引号包裹的 base64 命令
// 替换"token：`"$(echo <b64> | base64 -d)"`。与 wslEncodeArg 同源，但外层是双引号——
// wslNativeCommand 里脚本体经外层 base64 解码为字面文本后被 sh 逐字解析，双引号保证命令
// 替换结果不被字段切分，参数（尤其含空格/引号的 prompt）保持为单个 argv。
func wslInnerToken(arg string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(arg))
	return `"$(echo ` + encoded + ` | base64 -d)"`
}

// wslNativeCommand 在 WSL 内经一条自包含 shell 脚本启动原生 CLI（codex / claude / opencode）。
//
// 形态为 `wsl.exe -d <distro> -- sh -c <base64脚本>`：`--` 让默认 shell（zsh）重展开
// 那一个 base64 token（命令替换还原出脚本；不能用 `-e`——它会按空格把 -c 的实参在进 sh
// 前拆开、引号丢失，实测 `export: bad variable name`）。脚本体为
// `export PATH=...; cd "<workdir>"; exec <cli> <args>`：
//   - wslPathPrefix 前置用户原生 npm bin 目录，确保 codex 解析到 WSL 原生二进制，
//     而非 WSL PATH 混入的 Windows 挂载 npm shim（其在 Linux 平台缺平台可选二进制、
//     一跑即崩）；
//   - 工作目录在脚本内用 cd 显式设置，绕开 `--cd <linux绝对路径>` 在部分 WSL 版本上
//     报 Wsl/ERROR_PATH_NOT_FOUND 的问题；
//   - 每个参数经 wslInnerToken 双引号包裹的 base64 编码，命令替换不被字段切分。
func (r *wslAgentRunner) wslNativeCommand(ctx context.Context, cli string, args []string, env []string, linuxWorkDir string, extraForward ...string) *exec.Cmd {
	tokens := make([]string, 0, len(args))
	for _, a := range args {
		tokens = append(tokens, wslInnerToken(a))
	}
	script := r.wslPathPrefix()
	if linuxWorkDir != "" {
		// cd 失败必须中止：否则 CLI 会带着会话权限在 WSL 家目录里跑起来，
		// 把“项目目录不存在”变成“在错误目录里读/写文件”（与 SSH 路径同一条）。
		script += "; cd " + wslInnerToken(linuxWorkDir) + " || exit 1"
	}
	asm := strings.Join(tokens, " ")
	script += "; exec " + cli
	if asm != "" {
		script += " " + asm
	}
	cmdEnv, wslenv := wslBuildEnv(env, extraForward...)
	if wslenv != "" {
		cmdEnv = append(cmdEnv, "WSLENV="+wslenv)
	}
	// 用 `--` 形式（与 wslClaudeCommand 同）而非 `-e`：wsl.exe -e 会按空格把 -c 的
	// 参数在进 sh 之前就被拆开、引号丢失（实测 `export: bad variable name`），而 `--`
	// 交给默认 shell（zsh）重展开，base64 token 经命令替换无损还原为脚本。整条脚本作为
	// 一个 base64 token 传给 sh -c，PATH 前缀与 cd 在脚本内生效。
	cmd := wslCommand(ctx, "-d", r.distro, "--", "sh", "-c", wslEncodeArg(script))
	cmd.Env = cmdEnv
	configureProcessGroup(cmd)
	return cmd
}

// wslAgentRun 执行 Claude、Codex 或 OpenCode 的一次性会话（非流式 CLI Run）。
func wslAgentRun(ctx context.Context, r *wslAgentRunner, request AgentRunRequest, sink AgentRunSink) error {
	linuxWorkDir := r.wslLinuxWorkDir(request.ProjectPath)

	if request.AgentID == "codex" {
		return r.runCodexOnce(ctx, request, sink, linuxWorkDir)
	}
	if request.AgentID == "opencode" {
		return r.runOpenCodeOnce(ctx, request, sink, linuxWorkDir)
	}
	return r.runClaudeOnce(ctx, request, sink, linuxWorkDir)
}

// runOpenCodeOnce 在 WSL 内执行一轮 OpenCode。事件解析复用本机 runner 的实现；
// 这里只负责把进程放进 WSL、把 OPENCODE_* 环境经 WSLENV 透传进去。
func (r *wslAgentRunner) runOpenCodeOnce(ctx context.Context, request AgentRunRequest, sink AgentRunSink, linuxWorkDir string) error {
	args, err := opencodeExecArgs(request)
	if err != nil {
		return err
	}
	// 必须带 os.Environ()：wsl.exe 的 cmd.Env 一旦非 nil 就会整体替换进程环境，
	// 只给 OPENCODE_* 会连同 SystemRoot/PATH 一起丢掉。
	environment, err := opencodeProcessEnvironment(request, "")
	if err != nil {
		return err
	}
	cmd, err := r.wslOrdinaryCLICommand(ctx, "opencode", args, environment, linuxWorkDir, envNames(request.MCPEnv)...)
	if err != nil {
		return err
	}
	defer stopOrdinaryCLITransport(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("open OpenCode stdin (wsl): %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open OpenCode stdout (wsl): %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("open OpenCode stderr (wsl): %w", err)
	}
	if err := startOrdinaryCLITransport(cmd); err != nil {
		return fmt.Errorf("start OpenCode (wsl): %w", err)
	}
	promptErr := writeOpenCodePrompt(stdin, request.Prompt)

	completion := newOpenCodeCompletion()
	done := make(chan struct{})
	defer close(done)
	// 收尾有界：WSL 里的后裔进程（dev server / setsid）会继续握着 wsl.exe 的
	// stdout/stderr，单杀进程组不会让 reader EOF；超时后关闭读端才能收敛。
	go watchAgentProcess(ctx, cmd, completion.done, done, stdout, stderr)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); readOpenCodeJSONL(stdout, sink, completion) }()
	go func() { defer wg.Done(); readOpenCodeStderr(stderr, sink, completion) }()
	wg.Wait()
	err = waitOrdinaryCLICommand(cmd)
	noteWorkspaceWSLExit(r.distro, ctx, err, true, linuxWorkDir)
	if completion.finished() {
		if failure := completion.failure(); failure != nil {
			return failure
		}
		if writeErr := waitOpenCodePrompt(promptErr); writeErr != nil {
			return fmt.Errorf("写入 OpenCode 提示词失败：%w", writeErr)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf(opencodeExitPrefix+"%w", err)
	}
	if writeErr := waitOpenCodePrompt(promptErr); writeErr != nil {
		return fmt.Errorf("写入 OpenCode 提示词失败：%w", writeErr)
	}
	return nil
}

// runClaudeOnce 在 WSL 内执行一次性 claude Run。
func (r *wslAgentRunner) runClaudeOnce(ctx context.Context, request AgentRunRequest, sink AgentRunSink, linuxWorkDir string) error {
	args, err := r.claude.args(request)
	if err != nil {
		return err
	}
	environment, profileArgs, closeProfile, err := r.claude.profileLaunch(ctx, request.Profile, append([]string{
		"AUTO_CONTROL_URL=" + r.claude.config.ControlURL,
		"AUTO_APPROVAL_RUN_ID=" + request.RunID,
		"AUTO_APPROVAL_TOKEN=" + request.RunToken,
	}, request.MCPEnv...))
	if err != nil {
		return err
	}
	defer closeProfile()
	// 与 claudeCLIRunner.Run 相同：PromptViaStdin（只读执行用）时 profileArgs 追加末尾，
	// 且 prompt 经 stdin 提供（wsl 上一次性 claude 与 --allowedTools 都依赖 stdin）。
	if request.PromptViaStdin {
		args = append(args, profileArgs...)
	}
	cmd, err := r.wslOrdinaryCLICommand(ctx, r.claude.claudeBinary(), args, environment, linuxWorkDir)
	if err != nil {
		return err
	}
	defer stopOrdinaryCLITransport(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open Claude stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("open Claude stderr: %w", err)
	}
	var stdin io.WriteCloser
	if request.PromptViaStdin {
		pipe, err := cmd.StdinPipe()
		if err != nil {
			return fmt.Errorf("open Claude stdin (wsl): %w", err)
		}
		stdin = pipe
	}
	if err := startOrdinaryCLITransport(cmd); err != nil {
		return fmt.Errorf("start Claude (wsl): %w", err)
	}

	// PromptViaStdin：后台 goroutine 写 prompt 再关 stdin，避免阻塞主流程（与本地 Run 一致，
	// 也不会因大 prompt 撑满管道而与后续 reader 互相阻塞——reader 已在此前启动）。
	var stderrTail = &stderrCapture{}
	// 与本地 Run 一致：包一层 sink 记录 CLI 自报的失败原因（见 claudeResultErrorDetail）。
	recorded := &claudeResultErrorSink{AgentRunSink: sink}
	// 终结事件（result）转成收尾信号：只监听 ctx 的话，WSL 侧后裔握着输出管道时
	// wg.Wait 永远不返回（见 watchAgentProcess 的上界）。
	signal := newTerminalSignalSink(recorded, "result")
	done := make(chan struct{})
	defer close(done)
	go watchAgentProcess(ctx, cmd, signal.done, done, stdout, stderr)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); r.claude.readOutput(stdout, signal) }()
	go func() { defer wg.Done(); r.claude.readStderrCapture(stderr, signal, stderrTail) }()
	if stdin != nil {
		go func() {
			_, _ = io.WriteString(stdin, request.Prompt)
			_ = stdin.Close()
		}()
	}
	wg.Wait()
	waitErr := waitOrdinaryCLICommand(cmd)
	noteWorkspaceWSLExit(r.distro, ctx, waitErr, true, linuxWorkDir)
	if err := waitErr; err != nil {
		// 与本地 Run 一致：成功的终结 result 已经完整到达时，非零退出码不再判失败
		// （收尾看护在自然退出窗口后回收进程树 / CLI 自身清理失败 / stderr 只剩告警）。
		// 必须放在失败详情之前，否则 stderr 的告警行会把成功运行又拉回失败；取消仍如实报错，
		// 工作区治理类失败也不豁免（见 claudeGovernanceFailure）。
		if claudeRunExitSucceeded(recorded, ctx, err) {
			return nil
		}
		// 与 claudeCLIRunner.Run 一致（规则见 claudeRunFailureDetail）。
		if detail := claudeRunFailureDetail(recorded.failureResult(), stderrTail.tail()); detail != "" {
			return fmt.Errorf(claudeExitPrefix+"%w %s", err, detail)
		}
		return fmt.Errorf(claudeExitPrefix+"%w", err)
	}
	return nil
}

// runCodexOnce 在 WSL 内执行一次性 codex Run。codex 的 -C 项目路径需用 Linux 形式。
func (r *wslAgentRunner) runCodexOnce(ctx context.Context, request AgentRunRequest, sink AgentRunSink, linuxWorkDir string) error {
	if instructions, ok := codexReviewInstructions(request.AgentID, request.Prompt); ok {
		if len(request.Attachments) > 0 {
			return errors.New("Codex 原生代码审查当前不支持附件，请先移除附件")
		}
		request.Prompt = instructions
		return r.runCodexReview(ctx, request, sink, linuxWorkDir)
	}
	policy, err := codexSandbox(request.PermissionMode)
	if err != nil {
		return err
	}
	var schemaPath string
	if len(request.OutputSchema) > 0 {
		path, cleanup, err := writeCodexOutputSchema(request.OutputSchema)
		if err != nil {
			return err
		}
		defer cleanup()
		schemaPath = windowsToWSLMntPath(path)
	}
	profileArgs, environment, closeProfile, err := r.codex.profileLaunchWithSkills(ctx, request.Profile, r.codexSkillsRoot)
	if err != nil {
		return err
	}
	defer closeProfile()
	environment = wslCodexEnvironment(environment)
	environment = append(environment, request.MCPEnv...)
	wslRequest := request
	wslRequest.ProjectPath = linuxWorkDir
	binary := r.codex.codexBinary()
	if request.PromptOptimization {
		probeCtx, cancel := context.WithTimeout(ctx, codexPromptOptimizationMCPBudget)
		probe := r.wslNativeCommand(probeCtx, shellQuote(binary), []string{"mcp", "list", "--json"}, environment, linuxWorkDir)
		output, _, probeErr := runProbeCommandStreamsLimit(probeCtx, probe, codexPromptOptimizationMCPLimit)
		cancel()
		wslRequest.CodexMCPArgs, err = codexPromptOptimizationMCPArgs(output, probeErr)
		if err != nil {
			return err
		}
	}
	setup, effortArg := codexShellEffort(binary, "exec", request.ReasoningEffort)
	args := codexExecArgs(wslRequest, profileArgs, nil, schemaPath, policy)
	// 替换本机 runner 末尾的 stdin 标记，保留 WSL 的提示词传参语义。
	promptInput, promptArgs := codexExecShellPrompt(request)

	clock := ""
	if _, ok := sink.(codexContextSink); ok {
		clock = codexContextClockCommand
	}
	command := setup + clock + promptInput + "exec " + shellQuote(binary) + " exec" + effortArg +
		codexShellArgs(args[1:len(args)-1]) + promptArgs
	cmd, err := r.wslOrdinaryCLIScript(ctx, command, environment, linuxWorkDir, envNames(request.MCPEnv)...)
	if err != nil {
		return err
	}
	defer stopOrdinaryCLITransport(cmd)
	if request.PromptOptimization {
		cmd.Stdin = strings.NewReader(request.Prompt)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open Codex stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("open Codex stderr: %w", err)
	}
	sink, finishContext := observeCodexContext(ctx, sink, r.codexRollouts(linuxWorkDir, codexHomeEnv(environment)), nil, true)
	defer finishContext()
	if err := startOrdinaryCLITransport(cmd); err != nil {
		return fmt.Errorf("start Codex (wsl): %w", err)
	}

	completion := newCodexTurnCompletion()
	done := make(chan struct{})
	defer close(done)
	// 原先 ctx 分支是空体（取消时既不杀进程也不收尾），由 exec.CommandContext 的默认
	// Kill 兜着；这里统一走 watchAgentProcess：取消与 turn.completed 都要回收进程树，
	// 并且 WSL 侧后裔握着输出管道时有上界。
	go watchAgentProcess(ctx, cmd, completion.done, done, stdout, stderr)

	var wg sync.WaitGroup
	wg.Add(2)
	// projectPath 传空：codex 的 file_change 富化（git diff/读文件）只在本地 OS 侧做，
	// wsl-local 项目文件位于 WSL 内，Windows 进程读 Linux 路径会失败，故跳过（同 SSH）。
	go func() { defer wg.Done(); readCodexJSONL(ctx, stdout, sink, "", completion) }()
	go func() { defer wg.Done(); readCodexStderr(stderr, sink) }()
	wg.Wait()
	err = waitOrdinaryCLICommand(cmd)
	noteWorkspaceWSLExit(r.distro, ctx, err, true, linuxWorkDir)
	if completion.finished() {
		return nil
	}
	if err != nil {
		return fmt.Errorf(codexExitPrefix+"%w", err)
	}
	return nil
}

func (r *wslAgentRunner) runCodexReview(ctx context.Context, request AgentRunRequest, sink AgentRunSink, linuxWorkDir string) error {
	profileArgs, environment, closeProfile, err := r.codex.profileLaunchWithSkills(ctx, request.Profile, r.codexSkillsRoot)
	if err != nil {
		return err
	}
	defer closeProfile()
	environment = wslCodexEnvironment(environment)

	binary := r.codex.codexBinary()
	setup, effortArg := codexShellEffort(binary, "review", request.ReasoningEffort)
	args := codexReviewArgs(request, profileArgs, nil)
	promptInput, promptArgs := codexShellPrompt(request.Prompt, codexReviewTargetArgs(request.Prompt, false))
	command := setup + promptInput + "exec " + shellQuote(binary) + codexShellArgs(args) + effortArg + promptArgs
	cmd, err := r.wslOrdinaryCLIScript(ctx, command, environment, linuxWorkDir)
	if err != nil {
		return err
	}
	defer stopOrdinaryCLITransport(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open Codex review stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("open Codex review stderr: %w", err)
	}
	if err := startOrdinaryCLITransport(cmd); err != nil {
		return fmt.Errorf("start Codex review (wsl): %w", err)
	}
	done := make(chan struct{})
	defer close(done)
	go watchAgentProcess(ctx, cmd, nil, done, stdout, stderr)

	var output bytes.Buffer
	outputWriter := &cappedWriter{buf: &output, limit: maxCodexReviewOutputBytes + 1}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(outputWriter, stdout)
	}()
	go func() {
		defer wg.Done()
		readCodexStderr(stderr, sink)
	}()
	wg.Wait()
	err = waitOrdinaryCLICommand(cmd)
	noteWorkspaceWSLExit(r.distro, ctx, err, true, linuxWorkDir)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf(codexExitPrefix+"%w", err)
	}
	if output.Len() > maxCodexReviewOutputBytes {
		return errors.New("Codex review output exceeded the size limit")
	}
	review := strings.TrimSpace(output.String())
	if review == "" {
		return errors.New("Codex review completed without a report")
	}
	sink.AssistantText(redactCodexText(review), "")
	return nil
}

// wslAgentStartSession 在 WSL 内启动 Claude 长驻会话（流式 stdin/stdout JSONL）。
// 复用 claudeCLISession 的管道读写与超时/清理逻辑，仅进程为 wsl.exe 包裹。
func wslAgentStartSession(ctx context.Context, r *wslAgentRunner, request AgentSessionRequest) (AgentSession, error) {
	args, err := r.claude.sessionArgs(request)
	if err != nil {
		return nil, err
	}
	launchEnv := append([]string{
		"AUTO_CONTROL_URL=" + r.claude.config.ControlURL,
		"AUTO_APPROVAL_CONVERSATION_ID=" + request.ConversationID,
		"AUTO_APPROVAL_TOKEN=" + request.ApprovalToken,
	}, request.MCPEnv...)
	// MCP_TIMEOUT 走 MCP_ 前缀，wslForwardEnvKeys 已覆盖，无需再改 WSLENV 名单。
	launchEnv = append(launchEnv, mcpTimeoutEnv(request.MCPStartupTimeout)...)
	environment, profileArgs, closeProfile, err := r.claude.profileLaunch(ctx, request.Profile, launchEnv)
	if err != nil {
		return nil, err
	}
	args = append(args, profileArgs...)
	linuxWorkDir := r.wslLinuxWorkDir(request.ProjectPath)
	cmd, err := r.wslOrdinaryCLICommand(ctx, r.claude.claudeBinary(), args, environment, linuxWorkDir)
	if err != nil {
		closeProfile()
		return nil, err
	}
	transportTransferred := false
	defer func() {
		if !transportTransferred {
			stopOrdinaryCLITransport(cmd)
		}
	}()
	// 同本地流式会话：给 reader 5 秒读完退出前的最后几帧，再关父端读管道。
	cmd.WaitDelay = agentProcessTeardownGrace

	stdin, err := cmd.StdinPipe()
	if err != nil {
		closeProfile()
		return nil, fmt.Errorf("open Claude stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		closeProfile()
		return nil, fmt.Errorf("open Claude stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		closeProfile()
		return nil, fmt.Errorf("open Claude stderr: %w", err)
	}
	if err := startOrdinaryCLITransport(cmd); err != nil {
		closeProfile()
		return nil, fmt.Errorf("start Claude (wsl): %w", err)
	}
	transportTransferred = true
	session := &claudeCLISession{
		cmd:                    cmd,
		stdin:                  stdin,
		done:                   make(chan error, 1),
		processDone:            make(chan struct{}),
		turnIdleTimeout:        r.claude.config.ClaudeTurnIdleTimeout,
		initialResponseTimeout: r.claude.config.ClaudeInitialResponseTimeout,
		toolResultTimeout:      r.claude.config.ClaudeToolResultTimeout,
	}
	// 与本地流式会话同一条收尾约定：wsl.exe 放进 KILL_ON_JOB_CLOSE 作业，
	// cmd.Wait 一返回就先关树、再等 reader。注意 Job 管不到 WSL 里的 Linux 侧进程，
	// 这里能保证的是 Windows 侧包装器与管道写端不再把收尾拖住。
	releaseTree := containAgentProcess(cmd)
	var readers sync.WaitGroup
	readers.Add(2)
	go func() { defer readers.Done(); session.readOutput(stdout) }()
	go func() { defer readers.Done(); session.readStderr(stderr) }()
	go func() {
		select {
		case <-ctx.Done():
			session.Stop()
		case <-session.processDone:
		}
	}()
	go func() {
		defer releaseTree()
		err := waitOrdinaryCLICommand(cmd)
		noteWorkspaceWSLExit(r.distro, ctx, err, true, linuxWorkDir)
		releaseTree()
		readersDone := make(chan struct{})
		go func() { readers.Wait(); close(readersDone) }()
		select {
		case <-readersDone:
		case <-time.After(30 * time.Second):
		}
		if err == nil && session.hasTurns() {
			err = fmt.Errorf("Claude 会话在完成未结束的对话轮次之前就结束了")
		}
		if err != nil {
			err = fmt.Errorf(claudeExitPrefix+"%w", err)
		}
		session.finish(err)
		close(session.processDone)
		session.done <- err
		close(session.done)
		closeProfile()
	}()
	return session, nil
}
