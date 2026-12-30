package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const maxCodexDiagnosticBytes = 4 * 1024

// codexTurnCompletion keeps the JSONL reader and process owner coordinated.
// `codex exec` is one turn per process, so a terminal turn event is authoritative
// even if a CLI child keeps the inherited output pipes open afterwards.
type codexTurnCompletion struct {
	once sync.Once
	done chan struct{}
}

func newCodexTurnCompletion() *codexTurnCompletion {
	return &codexTurnCompletion{done: make(chan struct{})}
}

func (completion *codexTurnCompletion) finish() {
	if completion != nil {
		completion.once.Do(func() { close(completion.done) })
	}
}

func (completion *codexTurnCompletion) finished() bool {
	if completion == nil {
		return false
	}
	select {
	case <-completion.done:
		return true
	default:
		return false
	}
}

// codexExitPrefix 是"Codex CLI 进程异常结束"这类错误的固定前缀。
// 与 claudeExitPrefix 同理：必须含"失败"才过得了 localizedErrorText 的直通判据
// （后面必然跟着 Go 的英文退出描述），长度也受同一份 240 字节预算约束。
const codexExitPrefix = "Codex 运行失败："

const codexAdditionalStdinNotice = "Reading additional input from stdin..."

var (
	codexBearerPattern              = regexp.MustCompile(`(?i)\b(authorization\s*[:=]\s*)bearer\s+[^\s,;]+`)
	codexSensitiveAssignmentPattern = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:api[_-]?key|token|password|secret|authorization|credential)[a-z0-9_.-]*)\s*([:=])\s*([^\s,;]+)`)
	codexHomePattern                = regexp.MustCompile(`(?i)\b(CODEX_HOME\s*[:=]\s*)[^\s,;]+`)
	codexAuthPathPattern            = regexp.MustCompile("(?i)(?:~|[a-z]:)?(?:[/\\\\][^ \\t\\r\\n\\\"'`/\\\\]+)*[/\\\\]\\.codex[/\\\\]auth\\.json")
	codexAPIKeyPattern              = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}\b`)
)

// codexCLIRunner runs one non-interactive Codex turn per platform Run. Codex
// persists its own thread; the server stores the thread ID returned as JSONL.
type codexCLIRunner struct {
	config Config
	// paths 是可注入的路径解析器；nil 时回落到 config.CodexPath（测试里常用）。
	paths *agentPathResolver
}

// codexDefaultModelRunner 由能报告“CLI 默认模型”的 Codex runner 实现（本机 / WSL / SSH）。
// Codex 的 exec --json 事件流只含 token 用量、不含模型名，usage 追踪在 cli_managed
// （无档案模型）场景下只能从 CLI 自己的 config.toml 读取默认模型，见 seedRunUsageModel。
type codexDefaultModelRunner interface {
	codexDefaultModel(ctx context.Context) string
}

var codexProfileSkillsMu sync.Mutex

func newCodexCLIRunner(config Config, paths *agentPathResolver) AgentRunner {
	return &codexCLIRunner{config: config, paths: paths}
}

// codexCommandContext handles npm's Windows .cmd shim explicitly. CreateProcess
// cannot launch a batch file directly, while `codex` resolved through PATHEXT
// commonly points to codex.cmd.
//
// 2026-09-15 修正：此前把脚本路径按 `"path"` 手工加引号，实测在 Windows 上**必失败**——
// Go 的参数转义是面向 CommandLineToArgvW 的，会把引号转义成 \"，而 cmd.exe 解析的是 /c
// 之后的原始命令行，于是它把带引号的整串当成命令名去找，报
// 「'"C:\...\codex.cmd"' 不是内部或外部命令」。后果不只是模型目录探测失败：任何
// windows-local 项目上的 Codex 都起不来，而 LookPath 仍报告二进制"存在"（所以 UI 上
// 看到的是 codex 就绪、版本号却是空的）。
//
// 修法：路径不含空白时不加引号（npm shim 位于 %APPDATA%\npm\codex.cmd，永远不含空白），
// 每个用户参数仍作为独立 argv 交给 Go 转义——绝不能手工拼命令串，否则含引号/shell 元字符
// 的 prompt 会被破坏。含空白的安装路径无法用单个 token 表达，仍按旧方式处理（未验证可用）。
func codexCommandContext(ctx context.Context, path string, args ...string) *exec.Cmd {
	if runtime.GOOS != "windows" {
		return exec.CommandContext(ctx, path, args...)
	}
	lower := strings.ToLower(path)
	if !strings.HasSuffix(lower, ".cmd") && !strings.HasSuffix(lower, ".bat") {
		return exec.CommandContext(ctx, path, args...)
	}
	script := path
	if strings.ContainsAny(path, " \t") {
		script = `"` + path + `"`
	}
	return exec.CommandContext(ctx, "cmd.exe", append([]string{"/d", "/c", script}, args...)...)
}

// codexBinary 是取 codex 可执行文件的唯一入口（理由同 claudeBinary）。
func (r *codexCLIRunner) codexBinary() string {
	if r.paths != nil {
		if path := r.paths.Path("codex"); path != "" {
			return path
		}
	}
	return r.config.CodexPath
}

func (r *codexCLIRunner) Ready(parent context.Context) bool {
	// Readiness is an execution capability check, not an authentication check.
	// Codex may be authenticated by CC Switch, CODEX_HOME, environment
	// variables, or a managed API-key profile; all of those are valid without
	// `codex login status` succeeding.  The actual run will report auth errors
	// with the appropriate context if configuration is invalid.
	return r.BinaryReady()
}

// BinaryReady reports whether the Codex binary is present, independent of any
// CLI login state. A managed api_key profile injects its own credential, so it
// only needs the binary, not a persisted login.
func (r *codexCLIRunner) BinaryReady() bool {
	_, err := exec.LookPath(r.codexBinary())
	return err == nil
}

func (r *codexCLIRunner) Version(parent context.Context) string {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	cmd := codexCommandContext(ctx, r.codexBinary(), "--version")
	out, err := runProbeCommand(ctx, cmd)
	if err != nil {
		return ""
	}
	return agentVersionFromOutput(string(out))
}

func (r *codexCLIRunner) CheckUpdate(parent context.Context) (bool, string, error) {
	local := r.Version(parent)
	if local == "" {
		return false, "", errors.New("Codex CLI is not installed")
	}
	latest, err := latestAgentVersion(parent, "codex")
	if err != nil {
		return false, "", err
	}
	available, err := updateAvailableFrom(local, latest)
	if err != nil {
		return false, latest, err
	}
	return available, latest, nil
}

func (r *codexCLIRunner) Update(parent context.Context) (string, string, error) {
	previous := r.Version(parent)
	if previous == "" {
		return "", "", errors.New("Codex CLI is not installed")
	}
	recovery, recoveryErr := prepareNpmCLIRecovery(parent, r.codexBinary(), codexNpmCLIInstall)
	ctx, cancel := context.WithTimeout(parent, r.config.agentUpdateTimeout())
	defer cancel()
	var out bytes.Buffer
	cmd := codexCommandContext(ctx, r.codexBinary(), "update")
	configureProcessGroup(cmd)
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return r.finishFailedUpdate(previous, fmt.Errorf("update Codex 失败：%w%s", err, updateOutputDetail(out.String())), recovery, recoveryErr)
	}
	current := r.Version(context.Background())
	if current == "" {
		return r.finishFailedUpdate(previous, errors.New("update Codex 失败：更新后 Codex 未通过健康检查"), recovery, recoveryErr)
	}
	return previous, current, nil
}

func (r *codexCLIRunner) finishFailedUpdate(previous string, updateErr error, recovery npmCLIRecovery, recoveryErr error) (string, string, error) {
	if r.Version(context.Background()) != "" {
		return previous, "", updateErr
	}
	if recoveryErr != nil {
		return previous, "", fmt.Errorf("%w；自动回滚不可用：%v", updateErr, recoveryErr)
	}
	recovered, err := rollbackInterruptedNpmInstall(recovery.prefix, previous, recovery.install)
	if err != nil {
		return previous, "", fmt.Errorf("%w；自动回滚失败：%v", updateErr, err)
	}
	if current := r.Version(context.Background()); current != recovered {
		return previous, "", fmt.Errorf("%w；自动回滚失败：rollback health check failed (version %q)", updateErr, current)
	}
	return previous, recovered, fmt.Errorf("%w；已自动回滚到 Codex %s", updateErr, recovered)
}

var codexNpmCLIInstall = npmCLIInstall{
	scope: "@openai", packageName: "codex", commandName: "codex", binPath: "bin/codex.js",
}

func rollbackInterruptedNpmCodexInstall(prefix, previous string) (string, error) {
	return rollbackInterruptedNpmInstall(prefix, previous, codexNpmCLIInstall)
}

// Codex exec cannot receive an interactive approval. Explicitly override the
// policy on resume as well, since Codex can restore it from the saved thread.
const codexExecApprovalOverride = `approval_policy="never"`

// codexExecArgs 装配本地与 WSL 的 `codex exec` 参数（本机 Codex 是"能不能把模型传下去"唯一
// 没有被测试覆盖的路径，抽成纯函数后可直接断言，见 TestCodexExecArgsPassModel）。
//
// profileArgs 由 profileLaunch 产出（凭据/端点注入），schemaPath 非空时先落 --output-schema，
// policy 是调用方已校验过的 sandbox 值。prompt 始终通过 stdin 提供，末尾的 "-"
// 是 CLI 的 stdin 标记：Windows npm .cmd 会截断 argv 中的多行文本，也有命令长度限制。
// resume 分支不带 -C/--sandbox 是既有行为。
func codexExecArgs(request AgentRunRequest, profileArgs, effortArgs []string, schemaPath, policy string) []string {
	args := []string{"exec"}
	if request.PromptOptimization {
		args = append(args, codexPromptOptimizationArgs...)
	}
	if schemaPath != "" {
		args = append(args, "--output-schema", schemaPath)
	}
	args = append(args, profileArgs...)
	// MCP 注入：Codex 没有 --mcp-config，改由 -c 点号路径逐 server 注入；密钥只写变量名
	// （env_vars / env_http_headers），真值随进程环境提供，因此 argv 与配置文件都不含明文。
	args = append(args, request.CodexMCPArgs...)
	if request.Model != "" {
		args = append(args, "-c", fmt.Sprintf("model=%q", request.Model))
	}
	// The exec option is inherited by resume.
	args = append(args, effortArgs...)
	// --skip-git-repo-check：新建目录常常还不是 git 仓库，缺这个开关时 CLI 直接以
	// "Not inside a trusted directory and --skip-git-repo-check was not specified" 退出，
	// 用户看到的就是一句「工具输出异常」。SSH/WSL 两处 runner 同样会踩到，三处 resume 分支一起补上。
	imageArgs := []string{}
	for _, attachment := range request.Attachments {
		if nativeImageMediaType(attachment.MediaType) {
			imageArgs = append(imageArgs, "--image", attachment.Path)
		}
	}
	if request.Resume {
		args = append(args, "resume", "-c", fmt.Sprintf("sandbox_mode=%q", policy), "-c", codexExecApprovalOverride, "--json", "--skip-git-repo-check", request.SessionID)
		args = append(args, imageArgs...)
		args = append(args, "-")
	} else {
		args = append(args, "-c", fmt.Sprintf("sandbox_mode=%q", policy), "-c", codexExecApprovalOverride, "--json", "--skip-git-repo-check", "--color", "never", "-C", request.ProjectPath, "--sandbox", policy)
		args = append(args, imageArgs...)
		args = append(args, "-")
	}
	return args
}

func codexExecShellPrompt(request AgentRunRequest) (stdin, arguments string) {
	if request.PromptOptimization {
		return "", " -"
	}
	return codexShellPrompt(request.Prompt, []string{"--", request.Prompt})
}

func (r *codexCLIRunner) Run(ctx context.Context, request AgentRunRequest, sink AgentRunSink) error {
	if instructions, ok := codexReviewInstructions(request.AgentID, request.Prompt); ok {
		if len(request.Attachments) > 0 {
			return errors.New("Codex 原生代码审查当前不支持附件，请先移除附件")
		}
		request.Prompt = instructions
		return r.runReview(ctx, request, sink)
	}
	binary := r.codexBinary()
	if runtime.GOOS == "windows" {
		if err := validateAttachmentShimArgs(binary, request.Attachments); err != nil {
			return err
		}
	}
	policy, err := codexSandbox(request.PermissionMode)
	if err != nil {
		return err
	}
	schemaPath := ""
	if len(request.OutputSchema) > 0 {
		var cleanup func()
		schemaPath, cleanup, err = writeCodexOutputSchema(request.OutputSchema)
		if err != nil {
			return err
		}
		defer cleanup()
	}
	profileArgs, environment, closeProfile, err := r.profileLaunch(ctx, request.Profile)
	if err != nil {
		return err
	}
	defer closeProfile()
	if len(request.MCPEnv) > 0 {
		environment = append(environment, request.MCPEnv...)
	}
	if request.PromptOptimization {
		probeCtx, cancel := context.WithTimeout(ctx, codexPromptOptimizationMCPBudget)
		probe := codexCommandContext(probeCtx, binary, "mcp", "list", "--json")
		probe.Dir, probe.Env = request.ProjectPath, environment
		output, _, probeErr := runProbeCommandStreamsLimit(probeCtx, probe, codexPromptOptimizationMCPLimit)
		cancel()
		request.CodexMCPArgs, err = codexPromptOptimizationMCPArgs(output, probeErr)
		if err != nil {
			return err
		}
	}
	effortArgs := probeCodexEffortArgs(ctx, binary, "exec", request.ReasoningEffort)
	args := codexExecArgs(request, profileArgs, effortArgs, schemaPath, policy)
	cmd := codexCommandContext(context.Background(), binary, args...)
	cmd.Dir = request.ProjectPath
	cmd.Env = environment
	// os/exec 并发复制 stdin 与读取输出，避免长 prompt 填满管道后与 CLI 互相等待。
	// Wait 会检查复制错误；进程结束或取消时也会关闭 stdin，不遗留写入 goroutine。
	cmd.Stdin = strings.NewReader(request.Prompt)
	configureProcessGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open Codex stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("open Codex stderr: %w", err)
	}
	codexHome := localCodexHome(codexHomeEnv(cmd.Environ()), cmd.Dir)
	sink, finishContext := observeCodexContext(ctx, sink, localCodexRollouts(codexHome), nil, false)
	defer finishContext()
	images := &codexGeneratedImages{home: codexHome, launched: time.Now()}
	if err := startOrdinaryCLICommand(ctx, cmd, r.config); err != nil {
		return fmt.Errorf("start Codex: %w", err)
	}
	// 进程树放进 Job Object：turn.completed 之后仍握着输出管道的后裔（dev server、
	// playwright、后台 shell）会随句柄关闭一起结束，不再变成谁也杀不到的孤儿。
	releaseTree := containAgentProcess(cmd)
	defer releaseTree()
	completion := newCodexTurnCompletion()
	done := make(chan struct{})
	defer close(done)
	// Cancellation and turn completion both reclaim the CLI and its children,
	// including a process that has not consumed a large stdin prompt yet. 收尾有界：
	// 见 watchAgentProcess（终结事件后先等自然退出；仍不收敛会强杀并关闭输出读端，
	// 不允许运行永久停在 running）。
	go watchAgentProcess(ctx, cmd, completion.done, done, stdout, stderr)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); readCodexStream(ctx, stdout, sink, request.ProjectPath, completion, images) }()
	go func() { defer wg.Done(); readCodexStderr(stderr, sink) }()
	wg.Wait()
	err = waitOrdinaryCLICommand(cmd)
	if completion.finished() {
		// The expected termination after turn.completed may produce a non-zero
		// process exit. The completed turn is the user-visible outcome.
		return nil
	}
	if err != nil {
		return fmt.Errorf(codexExitPrefix+"%w", err)
	}
	return nil
}

func (r *codexCLIRunner) runReview(ctx context.Context, request AgentRunRequest, sink AgentRunSink) error {
	profileArgs, environment, closeProfile, err := r.profileLaunch(ctx, request.Profile)
	if err != nil {
		return err
	}
	defer closeProfile()

	binary := r.codexBinary()
	effortArgs := probeCodexEffortArgs(ctx, binary, "review", request.ReasoningEffort)
	args := codexReviewArgs(request, profileArgs, effortArgs)
	args = append(args, codexReviewTargetArgs(request.Prompt, true)...)
	cmd := codexCommandContext(context.Background(), binary, args...)
	cmd.Dir = request.ProjectPath
	cmd.Env = environment
	if request.Prompt != "" {
		cmd.Stdin = strings.NewReader(request.Prompt)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open Codex review stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("open Codex review stderr: %w", err)
	}
	if err := startOrdinaryCLICommand(ctx, cmd, r.config); err != nil {
		return fmt.Errorf("start Codex review: %w", err)
	}
	releaseTree := containAgentProcess(cmd)
	defer releaseTree()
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

func writeCodexOutputSchema(input json.RawMessage) (string, func(), error) {
	schema, err := codexOutputSchema(input)
	if err != nil {
		return "", func() {}, err
	}
	file, err := os.CreateTemp("", "milevia-codex-schema-*.json")
	if err != nil {
		return "", func() {}, fmt.Errorf("create Codex output schema: %w", err)
	}
	path := file.Name()
	cleanup := func() { _ = os.Remove(path) }
	if _, err := file.Write(schema); err != nil {
		file.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("write Codex output schema: %w", err)
	}
	if err := file.Close(); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("close Codex output schema: %w", err)
	}
	return path, cleanup, nil
}

// codexOutputSchema adapts the shared insight contracts for Codex's structured
// output API, whose response schema must have an object at its root. The
// insight parser already accepts the equivalent {"findings": [...]} envelope.
func codexOutputSchema(schema json.RawMessage) (json.RawMessage, error) {
	if !json.Valid(schema) {
		return nil, errors.New("invalid Codex output schema")
	}
	trimmed := bytes.TrimSpace(schema)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("Codex output schema root must be a JSON object")
	}
	var root struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(schema, &root); err != nil {
		return nil, errors.New("invalid Codex output schema")
	}
	if root.Type == "" || root.Type == "object" {
		return schema, nil
	}
	if root.Type != "array" {
		return nil, errors.New("Codex output schema root type must be object or array")
	}
	wrapped, err := json.Marshal(map[string]any{
		"type":                 "object",
		"properties":           map[string]json.RawMessage{"findings": schema},
		"required":             []string{"findings"},
		"additionalProperties": false,
	})
	if err != nil {
		return nil, fmt.Errorf("wrap Codex output schema: %w", err)
	}
	return wrapped, nil
}

func (r *codexCLIRunner) profileLaunch(ctx context.Context, profile *AgentRuntimeProfile) ([]string, []string, func(), error) {
	return r.profileLaunchWithSkills(ctx, profile, codexUserSkillsDir())
}

func (r *codexCLIRunner) profileLaunchWithSkills(_ context.Context, profile *AgentRuntimeProfile, skillsSource string) ([]string, []string, func(), error) {
	if strings.TrimSpace(skillsSource) == "" {
		skillsSource = codexUserSkillsDir()
	}
	environment := managedCLIEnvironment(profile, os.Environ())
	if profile == nil || profile.AuthMode != "api_key" {
		return nil, environment, func() {}, nil
	}
	// Always isolate CODEX_HOME for a managed key, including the official
	// endpoint. Otherwise a user's persisted model_provider could redirect this
	// process and its managed key to a different endpoint.
	dir, err := r.codexProfileHome(profile)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create isolated Codex provider directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, nil, fmt.Errorf("create isolated Codex provider directory: %w", err)
	}
	if err := provisionCodexProfileSkills(skillsSource, dir); err != nil {
		return nil, nil, nil, fmt.Errorf("make Codex skills available to isolated provider: %w", err)
	}
	// Codex uses this environment for provider authentication, but tool commands
	// must never inherit the managed API key.
	config := "[shell_environment_policy]\nexclude = [\"OPENAI_API_KEY\"]\n"
	args := []string{"-c", `shell_environment_policy.exclude=["OPENAI_API_KEY"]`}
	if profile.BaseURL != "" {
		// Codex custom providers are configuration-backed, not a generic
		// OPENAI_BASE_URL substitution. Keep the provider name and wire protocol
		// under our control.
		// The managed endpoint currently exposes the Responses HTTP stream but
		// does not provide a stable WebSocket upgrade path. Explicitly disable
		// WebSockets so a dropped upgrade cannot consume the turn retry budget
		// before falling back to HTTPS.
		config += "\nmodel_provider = \"milevia\"\n\n[model_providers.milevia]\nname = \"Milevia managed provider\"\nbase_url = \"" + strings.ReplaceAll(profile.BaseURL, "\"", "") + "\"\nwire_api = \"responses\"\nenv_key = \"OPENAI_API_KEY\"\nsupports_websockets = false\nstream_max_retries = 2\nrequest_max_retries = 2\n"
		args = append([]string{"-c", `model_provider="milevia"`}, args...)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(config), 0o600); err != nil {
		return nil, nil, nil, fmt.Errorf("write isolated Codex provider config: %w", err)
	}
	environment = managedCLIEnvironment(profile, environment, "CODEX_HOME="+dir)
	// This directory must survive the Run: Codex stores the thread rollout here,
	// and a later `exec resume` needs to see the same files. It is scoped by the
	// immutable profile revision, so credentials/configuration changes get a new
	// isolated home without mixing threads between profiles.
	return args, environment, func() {}, nil
}

// provisionCodexProfileSkills exposes the user's skills to a managed-profile
// CODEX_HOME without inheriting its config or authentication files. A symlink
// keeps the profile in sync with skill installs; on Windows installations that
// disallow symlink creation, a regular-file copy provides the same layout.
func provisionCodexProfileSkills(source, profileHome string) error {
	if sourceAbs, sourceErr := filepath.Abs(source); sourceErr == nil {
		if targetAbs, targetErr := filepath.Abs(filepath.Join(profileHome, "skills")); targetErr == nil && filepath.Clean(sourceAbs) == filepath.Clean(targetAbs) {
			return nil
		}
	}
	target := filepath.Join(profileHome, "skills")
	info, err := os.Stat(source)
	if errors.Is(err, os.ErrNotExist) {
		codexProfileSkillsMu.Lock()
		defer codexProfileSkillsMu.Unlock()
		if removeErr := os.RemoveAll(target); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return removeErr
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("Codex skills path is not a directory: %s", source)
	}

	codexProfileSkillsMu.Lock()
	defer codexProfileSkillsMu.Unlock()
	if targetInfo, err := os.Lstat(target); err == nil {
		if targetInfo.Mode()&os.ModeSymlink != 0 {
			resolved, resolveErr := filepath.EvalSymlinks(target)
			if resolveErr == nil && !isWSLUncPath(source) {
				resolved, _ = filepath.Abs(resolved)
				expected, _ := filepath.Abs(source)
				if filepath.Clean(resolved) == filepath.Clean(expected) {
					return nil
				}
			}
			if err := os.Remove(target); err != nil {
				return err
			}
		} else if !targetInfo.IsDir() {
			if err := os.Remove(target); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !isWSLUncPath(source) {
		if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
			if err := os.Symlink(source, target); err == nil {
				return nil
			}
		} else if err != nil {
			return err
		}
	}
	if err := syncCodexSkillTree(source, target); err != nil {
		_ = os.RemoveAll(target)
		return err
	}
	return nil
}

func syncCodexSkillTree(source, target string) error {
	if sourceAbs, sourceErr := filepath.Abs(source); sourceErr == nil {
		if targetAbs, targetErr := filepath.Abs(target); targetErr == nil && filepath.Clean(sourceAbs) == filepath.Clean(targetAbs) {
			return nil
		}
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if existing, statErr := os.Lstat(target); statErr == nil && existing.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("Codex skills target must not be a symbolic link: %s", target)
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if err := os.MkdirAll(target, info.Mode().Perm()); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		sourcePath := filepath.Join(source, entry.Name())
		targetPath := filepath.Join(target, entry.Name())
		if entry.Type()&os.ModeSymlink != 0 {
			// Do not reproduce links from a user skill tree, but do remove a
			// stale copy from an earlier sync.
			if err := os.RemoveAll(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if entry.IsDir() {
			if existing, statErr := os.Lstat(targetPath); statErr == nil {
				if existing.Mode()&os.ModeSymlink != 0 || !existing.IsDir() {
					if err := os.RemoveAll(targetPath); err != nil {
						return err
					}
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return statErr
			}
			if err := syncCodexSkillTree(sourcePath, targetPath); err != nil {
				return err
			}
			continue
		}
		fileInfo, err := entry.Info()
		if err != nil {
			return err
		}
		if !fileInfo.Mode().IsRegular() {
			if err := os.RemoveAll(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if existing, statErr := os.Lstat(targetPath); statErr == nil && (existing.Mode()&os.ModeSymlink != 0 || existing.IsDir()) {
			if err := os.RemoveAll(targetPath); err != nil {
				return err
			}
		} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		input, err := os.Open(sourcePath)
		if err != nil {
			return err
		}
		output, err := os.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fileInfo.Mode().Perm())
		if err != nil {
			_ = input.Close()
			return err
		}
		_, err = io.Copy(output, input)
		closeOutputErr := output.Close()
		closeInputErr := input.Close()
		if err != nil {
			return err
		}
		if closeOutputErr != nil {
			return closeOutputErr
		}
		if closeInputErr != nil {
			return closeInputErr
		}
	}
	targetEntries, err := os.ReadDir(target)
	if err != nil {
		return err
	}
	present := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		present[entry.Name()] = struct{}{}
	}
	for _, entry := range targetEntries {
		if _, ok := present[entry.Name()]; !ok {
			if err := os.RemoveAll(filepath.Join(target, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *codexCLIRunner) codexProfileHome(profile *AgentRuntimeProfile) (string, error) {
	root := r.config.DataDir
	if root == "" {
		var err error
		root, err = os.UserConfigDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(root, "milevia")
	}
	identity := "default"
	if profile != nil && profile.RevisionID != "" {
		identity = profile.RevisionID
	} else if profile != nil {
		digest := sha256.Sum256([]byte(profile.AgentID + "\x00" + profile.BaseURL + "\x00" + profile.Model))
		identity = fmt.Sprintf("anonymous-%x", digest[:8])
	}
	// Revision IDs are UUIDs today, but keep the path safe if that contract
	// changes; the digest also avoids placing endpoint/key material in a path.
	if profile != nil && profile.RevisionID != "" {
		digest := sha256.Sum256([]byte(identity))
		identity = fmt.Sprintf("revision-%x", digest[:8])
	}
	return filepath.Join(root, "codex", "profiles", identity), nil
}

// codexConfigModelPattern 匹配 config.toml 顶层 `model = "..."` / `model = '...'`。
// Codex 的 config.toml 形如：
//
//	model_provider = "custom"
//	model = "gpt-5.6-terra"
//	model_reasoning_effort = "high"
//
//	[model_providers.custom]
//	...
//
// 只有第一个 [section] 之前的顶层 model 才是当前生效模型；provider 段内同名键不读。
var codexConfigModelPattern = regexp.MustCompile(`^[ \t]*model[ \t]*=[ \t]*("([^"]*)"|'([^']*)')`)

// codexModelFromConfig 从 codex config.toml 文本中提取顶层生效的 model 名。
// 找不到（使用官方 provider 内建默认、文件不存在或不可解析）时返回空串。
func codexModelFromConfig(data []byte) string {
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			break // 进入 provider 段后不再属于顶层配置
		}
		if match := codexConfigModelPattern.FindStringSubmatch(trimmed); match != nil {
			if match[2] != "" {
				return match[2]
			}
			return match[3]
		}
	}
	return ""
}

// codexDefaultModel 返回本机 cli_managed（无档案模型）Codex 将使用的默认模型。
// 生效的 CODEX_HOME 取环境变量，否则为 ~/.codex（与 codex CLI 的解析一致）。
// 读取或解析失败返回空串，调用方回退到仅显示工具名。
func (r *codexCLIRunner) codexDefaultModel(ctx context.Context) string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = filepath.Join(userHome, ".codex")
	}
	data, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		return ""
	}
	return codexModelFromConfig(data)
}

func (r *codexCLIRunner) codexCLIConfig(context.Context) CLIConfigSnapshot {
	return localCodexCLIConfig()
}

// codexModelCatalog 列出本机 Codex 的可用模型目录（modelCatalogRunner 实现）。
// `codex debug models` 输出 JSON 目录，含 slug / display_name / description / visibility；
// 属调试子命令，解析失败或版本不支持时返回错误，由调用方回退到静态表。
func (r *codexCLIRunner) codexModelCatalog(ctx context.Context) ([]AgentModelOption, error) {
	cmd := codexCommandContext(ctx, r.codexBinary(), "debug", "models")
	output, _, err := runProbeCommandStreamsLimit(ctx, cmd, codexModelCatalogOutputLimit)
	if err != nil {
		return nil, fmt.Errorf("run codex debug models: %w", err)
	}
	options := parseCodexModelCatalog(output)
	if len(options) == 0 {
		return nil, errors.New("codex debug models returned no usable model")
	}
	return options, nil
}

func codexSandbox(policy string) (string, error) {
	switch policy {
	case "read_only":
		return "read-only", nil
	case "workspace_write":
		return "workspace-write", nil
	case "full_control":
		return "danger-full-access", nil
	default:
		return "", fmt.Errorf("unsupported Codex execution policy: %s", policy)
	}
}

func readCodexJSONL(ctx context.Context, reader io.Reader, sink AgentRunSink, projectPath string, completions ...*codexTurnCompletion) {
	var completion *codexTurnCompletion
	if len(completions) > 0 {
		completion = completions[0]
	}
	readCodexStream(ctx, reader, sink, projectPath, completion, nil)
}

func readCodexStream(ctx context.Context, reader io.Reader, sink AgentRunSink, projectPath string, completion *codexTurnCompletion, images *codexGeneratedImages) {
	var pendingImage bool
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		line, media, err := sanitizeAgentOutput(decodeAgentOutputBytes(scanner.Bytes()))
		if err != nil {
			sink.Event("stream.error", mustJSON(map[string]string{"error": errorText(err)}))
			continue
		}
		var event struct {
			Type     string          `json:"type"`
			ThreadID string          `json:"thread_id"`
			UnixMS   json.RawMessage `json:"unix_ms"`
			Item     struct {
				Type    string          `json:"type"`
				Tool    json.RawMessage `json:"tool"`
				Text    string          `json:"text"`
				Changes []struct {
					Path string `json:"path"`
					Kind string `json:"kind"`
				} `json:"changes"`
			} `json:"item"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			sink.Event("stream.error", mustJSON(map[string]string{"error": errorText(err)}))
			continue
		}
		if event.Type == codexContextClockEvent {
			var unixMS int64
			if observer, ok := sink.(*codexContextObserver); ok && json.Unmarshal(event.UnixMS, &unixMS) == nil && unixMS > 0 {
				observer.setLaunchClock(time.UnixMilli(unixMS).UTC())
			}
			continue
		}
		// When running locally, enrich file_change items with the actual file
		// content or git diff so the UI can show what changed. SSH runners
		// pass an empty projectPath and skip this — the files are remote.
		emitted := line
		if projectPath != "" && event.Type == "item.completed" && event.Item.Type == "file_change" && len(event.Item.Changes) > 0 {
			if enriched := enrichCodexFileChange(ctx, line, projectPath); enriched != nil {
				emitted = enriched
			}
		}
		sink.Event(event.Type, emitted)
		media.emit(sink)
		if event.Type == "thread.started" && event.ThreadID != "" {
			if images != nil {
				images.setThread(event.ThreadID)
			}
			sink.SessionIdentified(event.ThreadID)
			sink.SessionInitialized()
		}
		if images != nil && len(media) == 0 && event.Type == "item.completed" && event.Item.Type == "tool_call" && bytes.Equal(event.Item.Tool, []byte(`"image_generation"`)) {
			pendingImage = !images.capture(ctx, sink)
		}
		if event.Type == "item.completed" && event.Item.Type == "agent_message" && strings.TrimSpace(event.Item.Text) != "" {
			sink.AssistantText(event.Item.Text, "")
		}
		if event.Type == "turn.completed" {
			if pendingImage {
				images.capture(ctx, sink)
			}
			completion.finish()
		}
	}
	if err := scanner.Err(); err != nil {
		// errorText 对停止时管道关闭（os.ErrClosed）返回空，据此跳过上报，
		// 避免正常停止在对话历史里留下"流错误 / file already closed"。
		if text := errorText(err); text != "" {
			sink.Event("stream.error", mustJSON(map[string]string{"error": text}))
		}
	}
}

// PowerShell 5.1 默认按本地代码页读取无 BOM 文件。父进程的输出编码无法改变
// 子进程 Get-Content 的解码方式。只在发给模型的会话上下文里提示，不改用户配置。
func withCodexWindowsHints(agent string, target agentTargetEnv, prompt string) string {
	if agent != "codex" || target != agentTargetEnvWindows {
		return prompt
	}
	const encodingHint = "Windows 文件操作提示：在 PowerShell 中读取 UTF-8 源文件请用 Get-Content -LiteralPath $path -Encoding UTF8。遇到乱码或异常问号，先用 [IO.File]::ReadAllBytes($path) 核对原始字节，按实际编码重读后再生成补丁，不要用损坏的文本匹配。写入时保留原编码、BOM 和换行格式。"
	const buildHint = "在 Windows 上为任务组织构建与 HTTP 验证时，直接运行项目的构建命令，使用独立的工具调用执行 HTTP 探测。需要验证构建期间的服务状态时，可以并行发起两个调用。"
	return encodingHint + "\n" + buildHint + "\n\n" + prompt
}

func readCodexStderr(reader io.Reader, sink AgentRunSink) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	// 同 claude readStderr：解码 wsl.exe 的 UTF-16LE 主机侧警告；非 WSL 路径行为不变。
	scanner.Split(wslStderrSplit)
	for scanner.Scan() {
		if text := strings.TrimSpace(decodeAgentOutputLine(scanner.Bytes())); text != "" {
			// Codex may announce non-interactive stdin on stderr. This is an
			// informational notice, not a diagnostic to display as an error.
			if text == codexAdditionalStdinNotice {
				continue
			}
			// Codex 0.148 emits a bare `!` on stderr as a progress/status
			// marker in JSON mode. It is not an actionable diagnostic.
			if strings.Trim(text, "!?.:;,-_~ \t\r\n") == "" {
				continue
			}
			sink.Event("stderr", mustJSON(map[string]string{"message": codexDiagnostic(text)}))
		}
	}
}

// sanitizeAgentJSONL removes credentials and binary fields for consumers
// that do not persist media.
func sanitizeAgentJSONL(line []byte) (json.RawMessage, error) {
	payload, err := decodeAgentJSONL(line)
	if err != nil {
		return nil, err
	}
	return json.Marshal(redactAgentJSONValue(payload, ""))
}

func decodeAgentJSONL(line []byte) (any, error) {
	var payload any
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	if !json.Valid(line) {
		return nil, errors.New("invalid agent JSON event")
	}
	if err := decoder.Decode(&payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func sanitizeAgentOutput(line []byte) (json.RawMessage, mediaOutputs, error) {
	payload, err := decodeAgentJSONL(line)
	if err != nil {
		return nil, nil, err
	}
	return sanitizeAgentPayload(payload)
}

func sanitizeAgentPayload(payload any) (json.RawMessage, mediaOutputs, error) {
	sanitized, err := json.Marshal(redactAgentJSONValue(payload, ""))
	if err != nil {
		return nil, nil, err
	}
	return json.RawMessage(sanitized), extractAgentMedia(payload), nil
}

// sanitizeCodexJSONL is kept for existing callers and tests.
func sanitizeCodexJSONL(line []byte) (json.RawMessage, error) {
	return sanitizeAgentJSONL(line)
}

func redactAgentJSONValue(value any, field string) any {
	switch typed := value.(type) {
	case map[string]any:
		redacted := make(map[string]any, len(typed))
		for key, item := range typed {
			if redactBinaryField(typed, key, item) {
				redacted[key] = "[REDACTED_IMAGE]"
				continue
			}
			if mediaBlock(typed["type"]) && (key == "source" || key == "file") {
				if source, ok := item.(map[string]any); ok {
					copySource := make(map[string]any, len(source))
					for sourceKey, sourceValue := range source {
						if sourceKey == "data" || sourceKey == "base64" || sourceKey == "bytes" {
							copySource[sourceKey] = "[REDACTED_IMAGE]"
						} else {
							copySource[sourceKey] = redactAgentJSONValue(sourceValue, sourceKey)
						}
					}
					redacted[key] = copySource
					continue
				}
			}
			redacted[key] = redactAgentJSONValue(item, key)
		}
		return redacted
	case []any:
		redacted := make([]any, len(typed))
		for index, item := range typed {
			redacted[index] = redactAgentJSONValue(item, field)
		}
		return redacted
	case string:
		if isSensitiveAgentField(field) {
			return "[REDACTED]"
		}
		return redactAgentOutputText(typed)
	default:
		return value
	}
}

func isSensitiveAgentField(field string) bool {
	field = strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(field, "_", ""), "-", ""))
	return strings.Contains(field, "apikey") || strings.Contains(field, "token") || strings.Contains(field, "password") || strings.Contains(field, "secret") || strings.Contains(field, "authorization") || strings.Contains(field, "credential") || strings.Contains(field, "codexhome")
}

func redactAgentText(value string) string {
	// The same checks run on entire source files during supervised edits.
	// Skip a regexp only when a literal required by it is absent.
	if strings.ContainsAny(value, ":=") {
		value = codexBearerPattern.ReplaceAllString(value, "${1}[REDACTED]")
		value = codexSensitiveAssignmentPattern.ReplaceAllStringFunc(value, func(assignment string) string {
			parts := codexSensitiveAssignmentPattern.FindStringSubmatch(assignment)
			name, separator, assigned := parts[1], parts[2], parts[3]
			// 保留代码对象里的已知数值计数，避免脱敏破坏实施结果。
			if separator == ":" && (name == "inTokens" || name == "outTokens") {
				if _, err := strconv.ParseUint(strings.TrimRight(assigned, "]})"), 10, 64); err == nil {
					return assignment
				}
			}
			return name + separator + "[REDACTED]"
		})
		value = codexHomePattern.ReplaceAllString(value, "${1}[REDACTED_PATH]")
	}
	if strings.Contains(value, ".") {
		value = codexAuthPathPattern.ReplaceAllString(value, "[REDACTED_PATH]")
	}
	if strings.Contains(value, "sk-") {
		value = codexAPIKeyPattern.ReplaceAllString(value, "[REDACTED]")
	}
	return value
}

// redactCodexText is kept for existing callers that redact Codex-specific
// file diffs. The implementation is deliberately shared with Claude output.
func redactCodexText(value string) string { return redactAgentOutputText(value) }

func codexDiagnostic(value string) string {
	value = redactCodexText(value)
	if len(value) <= maxCodexDiagnosticBytes {
		return value
	}
	return truncateUTF8(value, maxCodexDiagnosticBytes) + "... [TRUNCATED]"
}

const (
	maxCodexFileDiffBytes      = 64 * 1024
	maxCodexChangePreviewBytes = 8 * maxCodexFileDiffBytes
	codexPreviewTruncated      = "\n... [已截断]"
)

// enrichCodexFileChange attaches the actual file content or git diff to a
// file_change item so the UI can show what Codex modified. It re-serializes
// the payload with an added "diff" field on each change. Returns nil if the
// payload cannot be processed.
func enrichCodexFileChange(ctx context.Context, line json.RawMessage, projectPath string) json.RawMessage {
	if ctx.Err() != nil {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal(line, &payload); err != nil {
		return nil
	}
	itemRaw, ok := payload["item"]
	if !ok {
		return nil
	}
	item, ok := itemRaw.(map[string]any)
	if !ok {
		return nil
	}
	changesRaw, ok := item["changes"].([]any)
	if !ok {
		return nil
	}
	absProject, err := filepath.Abs(projectPath)
	if err != nil {
		return nil
	}
	gitDir := filepath.Join(absProject, ".git")
	// Share a deadline and an output budget across files, keeping all change metadata.
	previewCtx, cancel := context.WithTimeout(ctx, gitCommandTimeout)
	defer cancel()
	remaining := maxCodexChangePreviewBytes
	for _, changeRaw := range changesRaw {
		if remaining == 0 || previewCtx.Err() != nil {
			break
		}
		change, ok := changeRaw.(map[string]any)
		if !ok {
			continue
		}
		path, _ := change["path"].(string)
		if path == "" {
			continue
		}
		kind, _ := change["kind"].(string)
		diff := codexFileChangeDiff(previewCtx, absProject, gitDir, path, kind)
		if diff == "" {
			continue
		}
		// The original JSONL was already sanitized, but this preview came from disk.
		diff = redactCodexText(diff)
		if len(diff) > remaining {
			if remaining >= len(codexPreviewTruncated) {
				change["diff"] = truncateUTF8(diff, remaining-len(codexPreviewTruncated)) + codexPreviewTruncated
			}
			break
		}
		change["diff"] = diff
		remaining -= len(diff)
	}
	result, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return result
}

// codexFileChangeDiff returns the content to display for a single file change:
//   - add: the full file content (if small enough)
//   - modify: a git diff against HEAD
//   - delete: a placeholder marker
//
// The path may be relative or absolute; the resolved path (with symlinks
// evaluated) must stay inside the project root to prevent directory-traversal
// and symlink-based information leaks.
func codexFileChangeDiff(ctx context.Context, projectRoot, gitDir, changePath, kind string) string {
	cleanRoot := filepath.Clean(projectRoot)
	// On Windows, EvalSymlinks can return a canonical path with a different
	// casing or 8.3 component than filepath.Abs. Resolve the root too so the
	// containment check compares like-for-like paths.
	if resolvedRoot, err := filepath.EvalSymlinks(cleanRoot); err == nil {
		cleanRoot = resolvedRoot
	}
	var absPath string
	if filepath.IsAbs(changePath) {
		absPath = filepath.Clean(changePath)
	} else {
		absPath = filepath.Clean(filepath.Join(cleanRoot, changePath))
	}
	// Evaluate symlinks so a symlink pointing outside the project root cannot
	// leak arbitrary file contents through the diff field.
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = resolved
	}
	if !isWithinPath(absPath, cleanRoot) {
		return ""
	}
	relPath, err := filepath.Rel(cleanRoot, absPath)
	if err != nil {
		return ""
	}
	switch kind {
	case "add":
		info, err := os.Stat(absPath)
		if err != nil || !info.Mode().IsRegular() {
			return ""
		}
		file, err := os.Open(absPath)
		if err != nil {
			return ""
		}
		defer file.Close()
		// Read one extra byte to distinguish a complete preview from a truncated one.
		content, err := io.ReadAll(io.LimitReader(file, maxCodexFileDiffBytes+1))
		if err != nil {
			return ""
		}
		if !isProbablyText(content) {
			return "（二进制文件，无法预览）"
		}
		if len(content) > maxCodexFileDiffBytes {
			return truncateUTF8(string(content), maxCodexFileDiffBytes) + codexPreviewTruncated
		}
		return string(content)
	case "modify":
		return codexGitDiff(ctx, gitDir, projectRoot, relPath)
	case "delete":
		return "（文件已删除）"
	default:
		return codexGitDiff(ctx, gitDir, projectRoot, relPath)
	}
}

// isWithinPath reports whether target is equal to or nested inside root.
// It handles the root-"/" edge case where appending a separator would
// produce "//" and break the prefix check.
func isWithinPath(target, root string) bool {
	target = filepath.Clean(target)
	root = filepath.Clean(root)
	if runtime.GOOS == "windows" {
		target = strings.ToLower(target)
		root = strings.ToLower(root)
	}
	relative, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

// codexGitDiff runs `git diff HEAD -- <path>` in the project root and returns
// the patch output. Returns an empty string if git is unavailable, the
// repository has no HEAD (freshly initialised), or the diff is empty.
func codexGitDiff(ctx context.Context, gitDir, projectRoot, relPath string) string {
	if _, err := os.Stat(gitDir); err != nil {
		return ""
	}
	cmd := exec.CommandContext(ctx, "git", "--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "HEAD", "--", relPath)
	cmd.Dir = projectRoot
	cmd.Env = append(gitCommandEnvironment(os.Environ()),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	)
	configureProcessGroup(cmd)
	var out bytes.Buffer
	cmd.Stdout = &cappedWriter{buf: &out, limit: maxCodexFileDiffBytes + 1}
	cmd.WaitDelay = probePipeCloseGrace
	if err := cmd.Run(); err != nil {
		return ""
	}
	if out.Len() > maxCodexFileDiffBytes {
		return truncateUTF8(out.String(), maxCodexFileDiffBytes) + codexPreviewTruncated
	}
	return out.String()
}

// truncateUTF8 cuts the string to at most maxBytes, backing up to the last
// valid UTF-8 rune boundary so we never split a multi-byte character.
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// Walk backward from the boundary to find a valid rune start.
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// isProbablyText checks whether the byte slice looks like text (no NUL bytes
// in the first 512 bytes), mirroring how git and file(1) distinguish text
// from binary.
func isProbablyText(data []byte) bool {
	limit := len(data)
	if limit > 512 {
		limit = 512
	}
	for i := 0; i < limit; i++ {
		if data[i] == 0 {
			return false
		}
	}
	return true
}
