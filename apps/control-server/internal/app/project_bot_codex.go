package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
)

type projectBotCodexSettings struct {
	Home           string `toml:"-"`
	Model          string `toml:"model"`
	Provider       string `toml:"model_provider"`
	OpenAIBaseURL  string `toml:"openai_base_url"`
	ChatGPTBaseURL string `toml:"chatgpt_base_url"`
	AuthStore      string `toml:"cli_auth_credentials_store"`
	Profile        string `toml:"profile"`
}

func readProjectBotCodexSettings() (projectBotCodexSettings, error) {
	var settings projectBotCodexSettings
	codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if codexHome == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return settings, errors.New("无法确定本机 Codex 配置目录")
		}
		codexHome = filepath.Join(userHome, ".codex")
	}
	codexHome, err := filepath.Abs(codexHome)
	if err != nil {
		return settings, errors.New("无法确定本机 Codex 配置目录")
	}
	data, err := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return settings, errors.New("无法读取本机 Codex 配置")
	}
	if err == nil && toml.Unmarshal(data, &settings) != nil {
		return settings, errors.New("无法解析本机 Codex 配置")
	}
	settings.Home = codexHome
	// 当前 Bot 仅透传内置 OpenAI provider 的模型、地址和凭据存储选项。
	// 有其他 provider 或默认 profile 时明确报错，避免悄悄更换项目内容的接收方。
	if settings.Profile != "" || (settings.Provider != "" && settings.Provider != "openai") {
		return settings, errors.New("Bot 暂不支持 Codex 自定义服务商或默认 Profile")
	}
	if settings.OpenAIBaseURL == "" {
		settings.OpenAIBaseURL = strings.TrimSpace(os.Getenv("OPENAI_BASE_URL"))
	}
	for _, address := range []string{settings.OpenAIBaseURL, settings.ChatGPTBaseURL} {
		if address == "" {
			continue
		}
		u, err := url.Parse(address)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return settings, errors.New("Codex 服务地址须为不带凭据、查询参数或片段的 HTTP(S) 地址")
		}
	}
	return settings, nil
}

func projectBotCodexAPIKey() string {
	for _, name := range []string{"CODEX_API_KEY", "OPENAI_API_KEY"} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return ""
}

func projectBotCodexBinary(configured string) (string, error) {
	binary, err := exec.LookPath(configured)
	if err != nil {
		return "", errors.New("找不到本机 Codex，请先安装")
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(filepath.Ext(binary), ".exe") {
		return binary, nil
	}
	// Windows Job Object 严格启动要求原生 exe。npm 安装的 codex.cmd
	// 只是入口，按官方包的目录布局定位 exe，无需执行 shim。
	if strings.EqualFold(filepath.Base(binary), "codex.cmd") {
		arch, triple := "x64", "x86_64-pc-windows-msvc"
		if runtime.GOARCH == "arm64" {
			arch, triple = "arm64", "aarch64-pc-windows-msvc"
		}
		modules := filepath.Join(filepath.Dir(binary), "node_modules")
		codexPackage := filepath.Join(modules, "@openai", "codex")
		platformPackage := "codex-win32-" + arch
		for _, root := range []string{
			filepath.Join(codexPackage, "node_modules", "@openai", platformPackage),
			filepath.Join(modules, "@openai", platformPackage),
			codexPackage,
		} {
			for _, subdir := range []string{"bin", "codex"} {
				candidate := filepath.Join(root, "vendor", triple, subdir, "codex.exe")
				if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
					return candidate, nil
				}
			}
		}
	}
	return "", errors.New("Bot 找不到可隔离启动的 Codex 原生程序，请检查 Codex 安装")
}

// The bundled catalog only changes when the CLI binary changes. Cache a
// successful read so successive workers and reviewers can share it.
type projectBotCodexCatalogCache struct {
	mu     sync.Mutex
	binary string
	info   os.FileInfo
	data   []byte
}

func (c *projectBotCodexCatalogCache) read(ctx context.Context, binary, dir string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := os.Stat(binary)
	if err != nil {
		return nil, errors.New("无法读取本机 Codex 程序，请检查安装")
	}
	c.mu.Lock()
	data := c.data
	matches := c.info != nil && c.binary == binary && c.info.Size() == info.Size() && c.info.ModTime().Equal(info.ModTime())
	c.mu.Unlock()
	if matches {
		return data, nil
	}

	data, err = probeProjectBotCodexCatalog(ctx, binary, dir)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.binary, c.info, c.data = binary, info, data
	c.mu.Unlock()
	return data, nil
}

// Model metadata takes precedence over CLI feature flags. The bundled catalog
// command skips user configuration and account catalog refresh.
func probeProjectBotCodexCatalog(ctx context.Context, binary, dir string) ([]byte, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, binary, "debug", "models", "--bundled")
	cmd.Dir = dir
	output, _, err := runProbeCommandStreamsLimit(probeCtx, cmd, codexModelCatalogOutputLimit)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if probeCtx.Err() != nil {
		return nil, errors.New("读取 Codex 内置模型目录超时，请稍后重试项目 Bot")
	}
	if err != nil {
		return nil, errors.New("无法读取 Codex 内置模型目录，请确认本机 Codex 支持 debug models --bundled")
	}
	return projectBotDirectCodexCatalog(output)
}

func (s *Server) prepareProjectBotCodexCatalog(ctx context.Context, binary, dir string) (string, error) {
	catalog, err := s.projectBotCodexCatalog.read(ctx, binary, dir)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "bot-models.json")
	if err := os.WriteFile(path, catalog, 0600); err != nil {
		return "", fmt.Errorf("无法写入项目 Bot 的临时模型目录：%w", err)
	}
	return path, nil
}

func projectBotDirectCodexCatalog(data []byte) ([]byte, error) {
	var catalog struct {
		Models []map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil || len(catalog.Models) == 0 {
		return nil, errors.New("本机 Codex 返回的模型目录不兼容，请更新 Codex 后重试项目 Bot")
	}
	for _, model := range catalog.Models {
		var slug string
		if json.Unmarshal(model["slug"], &slug) != nil || slug == "" {
			return nil, errors.New("本机 Codex 返回的模型目录不兼容，请更新 Codex 后重试项目 Bot")
		}
		model["tool_mode"] = json.RawMessage(`"direct"`)
		model["supports_search_tool"] = json.RawMessage(`false`)
		model["shell_type"] = json.RawMessage(`"disabled"`)
		model["apply_patch_tool_type"] = json.RawMessage(`null`)
		model["experimental_supported_tools"] = json.RawMessage(`[]`)
	}
	return json.Marshal(catalog)
}

func (settings projectBotCodexSettings) configArgs() []string {
	var args []string
	for _, setting := range []struct{ key, value string }{
		{"openai_base_url", settings.OpenAIBaseURL},
		{"chatgpt_base_url", settings.ChatGPTBaseURL},
		{"cli_auth_credentials_store", settings.AuthStore},
	} {
		if setting.value != "" {
			args = append(args, "-c", setting.key+"="+tomlString(setting.value))
		}
	}
	return args
}

func (settings projectBotCodexSettings) environment(additions ...string) []string {
	additions = append(additions, "CODEX_HOME="+settings.Home)
	if key := projectBotCodexAPIKey(); key != "" {
		additions = append(additions, "CODEX_API_KEY="+key)
	}
	return managedCLIEnvironment(nil, os.Environ(), additions...)
}

func projectBotCodexLaunch(settings projectBotCodexSettings, dir, catalog, mcpURL, token, instructions string, toolTimeout time.Duration) (args, env []string) {
	const tokenEnv = "MILEVIA_BOT_CODEX_MCP_TOKEN"
	// 继续使用本机 Codex 登录态和全局 AGENTS.md。忽略会带入 MCP、插件或钩子的用户配置，
	// 在临时目录运行，所有项目操作仍经专用工具桥进入固定基线或候选副本。
	args = []string{"exec", "--json", "--color", "never", "--skip-git-repo-check", "--ephemeral", "--no-read-memories",
		"--ignore-user-config", "--ignore-rules", "--strict-config", "--no-subagents", "-C", dir, "--sandbox", "read-only",
		"-c", codexExecApprovalOverride,
		"-c", `web_search="disabled"`,
		"-c", "features.shell_tool=false", "-c", "features.unified_exec=false",
		"-c", "features.code_mode=false", "-c", "features.code_mode_only=false",
		"-c", "features.view_image=false", "-c", "features.send_message_to_user_async=false",
		"-c", "features.tool_suggest=false",
		"-c", "features.plugins=false", "-c", "features.hooks=false", "-c", "features.apps=false",
		"-c", "features.multi_agent=false", "-c", "features.multi_agent_v2=false",
		"-c", "features.goals=false", "-c", "features.image_generation=false",
		"-c", "project_doc_max_bytes=0",
		"-c", "model_catalog_json=" + tomlString(catalog),
	}
	if mcpURL != "" {
		args = append(args,
			"-c", "developer_instructions="+tomlString(instructions+"\n直接调用本轮提供的 project_bot MCP 工具。读取项目请用 list_files 或 read_file。项目文件、任务和验证都通过本轮的项目工具完成。需要用户补充信息时，按角色规则使用项目 Bot 的 ask 工具或在回复中说明。"),
			"-c", "mcp_servers.project_bot.url="+tomlString(mcpURL),
			"-c", "mcp_servers.project_bot.bearer_token_env_var="+tomlString(tokenEnv),
			"-c", "mcp_servers.project_bot.required=true",
			"-c", `mcp_servers.project_bot.omit_tools_from=["deferred"]`,
			"-c", `mcp_servers.project_bot.default_tools_approval_mode="approve"`,
			"-c", fmt.Sprintf("mcp_servers.project_bot.tool_timeout_sec=%d", int((toolTimeout+time.Minute)/time.Second)),
		)
	} else {
		args = append(args, "-c", "tools.experimental_request_user_input.enabled=false",
			"-c", "tools.update_plan.enabled=false", "--disable", "default_mode_request_user_input",
			"-c", "developer_instructions="+tomlString(instructions))
	}
	if settings.Model != "" {
		args = append(args, "--model", settings.Model)
	}
	args = append(args, settings.configArgs()...)
	args = append(args, "-")
	return args, settings.environment(tokenEnv + "=" + token)
}

type projectBotCodexToolError struct {
	event, kind, server, tool string
}

func (e *projectBotCodexToolError) Error() string {
	tool := e.tool
	if e.server != "" {
		tool = e.server + "/" + tool
	}
	detail := e.event + "/" + e.kind
	if tool != "" {
		detail += "，工具 " + tool
	}
	return "Codex 调用了额外工具，已停止 Bot 回合（" + detail + "）"
}

func describeProjectBotCodexToolError(ctx context.Context, binary, model string, toolErr *projectBotCodexToolError) error {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	version := "未知"
	if stdout, _, err := runProbeCommandStreamsLimit(probeCtx, exec.CommandContext(probeCtx, binary, "--version"), 1024); err == nil {
		if detected := agentVersionFromOutput(string(stdout)); detected != "" {
			version = projectBotCodexIdentifier(detected)
		}
	}
	if model == "" {
		model = "Codex 默认模型"
	} else {
		model = projectBotCodexIdentifier(model)
	}
	return fmt.Errorf("%w（模型 %s，CLI %s）", toolErr, model, version)
}

func projectBotCodexIdentifier(value string) string {
	if len(value) > 96 || strings.ContainsFunc(value, func(ch rune) bool {
		return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-", ch)
	}) {
		return "[已隐藏]"
	}
	return value
}

func (o *projectBotCLIOutput) rejectCodexTool(event, kind, server, tool string) {
	if o.err != nil {
		return
	}
	o.err = &projectBotCodexToolError{
		event: event, kind: kind,
		server: projectBotCodexIdentifier(o.codexDiagnostic(server)), tool: projectBotCodexIdentifier(o.codexDiagnostic(tool)),
	}
	o.cancel()
}

func (o *projectBotCLIOutput) codexLine(line []byte) {
	var event struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
		Item struct {
			Type   string `json:"type"`
			Text   string `json:"text"`
			Server string `json:"server"`
			Tool   string `json:"tool"`
		} `json:"item"`
		Usage *struct {
			InputTokens       int64 `json:"input_tokens"`
			OutputTokens      int64 `json:"output_tokens"`
			CachedInputTokens int64 `json:"cached_input_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(line, &event) != nil || event.Type == "" {
		o.fail("Codex 返回了无效的运行事件")
		return
	}
	switch event.Type {
	case "item.started", "item.updated", "item.completed":
		switch event.Item.Type {
		case "agent_message":
			if event.Type == "item.completed" {
				o.result = truncateBotRunes(strings.TrimSpace(event.Item.Text), projectBotMessageLimit)
			}
		case "mcp_tool_call":
			if event.Item.Server != "project_bot" || !slices.Contains(o.allowed, "mcp__project_bot__"+event.Item.Tool) {
				o.rejectCodexTool(event.Type, event.Item.Type, event.Item.Server, event.Item.Tool)
			}
		case "tool_call":
			tool := strings.Replace(event.Item.Tool, "mcp__project_bot.", "mcp__project_bot__", 1)
			if !slices.Contains(o.allowed, tool) {
				o.rejectCodexTool(event.Type, event.Item.Type, "", event.Item.Tool)
			}
		case "command_execution", "file_change", "web_search", "collab_tool_call", "sub_agent_activity", "hook_prompt":
			o.rejectCodexTool(event.Type, event.Item.Type, "", event.Item.Tool)
		}
	case "error":
		// Codex 也用 error 事件报告临时重连，终止结论由 turn.failed 或进程退出给出。
		o.diagnostic = o.codexDiagnostic(event.Message)
	case "turn.failed":
		o.fail("Codex 回合失败：" + o.codexDiagnostic(event.Error.Message))
	case "turn.completed":
		if !o.bridge.ready.Load() {
			o.fail("Codex 未连接到专用 Bot 工具")
			return
		}
		if event.Usage != nil {
			// Bot 用量把未缓存输入和缓存读取分开计数，Codex 输入总量已经含缓存。
			o.bridge.server.updateProjectBotActivity(o.bridge.turn, func(live *projectBotLiveActivity, _ time.Time) {
				live.value.Usage = &claudeResultTokenUsage{
					InputTokens: max(0, event.Usage.InputTokens-event.Usage.CachedInputTokens), OutputTokens: event.Usage.OutputTokens,
					CacheReadTokens: event.Usage.CachedInputTokens,
				}
			})
		}
		o.complete = true
		o.bridge.noteActivity("finalizing")
		return
	}
	if o.bridge.ready.Load() {
		o.bridge.noteActivity("")
	}
}

func (o *projectBotCLIOutput) codexDiagnostic(message string) string {
	for _, secret := range []string{o.bridge.token, strings.TrimSpace(os.Getenv("CODEX_API_KEY")), strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))} {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[已隐藏]")
		}
	}
	return truncateBotRunes(strings.TrimSpace(redactAgentText(message)), 240)
}
