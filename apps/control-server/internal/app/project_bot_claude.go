package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// safe-mode 仍允许 CLI 自带插件。显式关闭已知内置插件；新增或被策略强制开启的
// 插件仍由 init 清单拒绝，不能因为“内置”便当作已隔离。
const projectBotClaudeBaseSettings = `{"disableAllHooks":true,"disableBundledSkills":true,"enabledPlugins":{"cc-plugin-sec-default@builtin":false,"cc-plugin-agents-md@builtin":false,"cc-plugin-telemetry@builtin":false,"cc-plugin-plugin-authoring@builtin":false,"cc-plugin-mods-guide@builtin":false,"cc-plugin-tips@builtin":false,"cc-plugin-mermaid@builtin":false,"cc-plugin-responsive-mode@builtin":false,"cc-plugin-diff@builtin":false,"cc-plugin-you-should-know@builtin":false,"cc-plugin-easel@builtin":false,"cc-plugin-claude-test@builtin":false,"cc-plugin-privacy@builtin":false}}`

const projectBotClaudeProbeEnv = `{"ANTHROPIC_BASE_URL":"http://127.0.0.1:9","ANTHROPIC_API_KEY":"milevia-bot-probe","ANTHROPIC_AUTH_TOKEN":"","CLAUDE_CODE_USE_BEDROCK":"0","CLAUDE_CODE_USE_VERTEX":"0"}`

type projectBotClaudeInstallation struct {
	file    os.FileInfo
	plugins []string
}

// The executable identity invalidates the inventory on replacement without
// starting a separate version process. The real init still checks the tools.
var projectBotClaudePluginCache = struct {
	sync.Mutex
	entries map[string]projectBotClaudeInstallation
}{entries: map[string]projectBotClaudeInstallation{}}

func forgetProjectBotClaudePlugins(binary string) {
	projectBotClaudePluginCache.Lock()
	defer projectBotClaudePluginCache.Unlock()
	delete(projectBotClaudePluginCache.entries, binary)
}

// projectBotClaudeSettings 在固定设置之外，把本机 CLI 实际会
// 加载的插件逐个显式关闭。内置插件清单随 CLI 版本变化、用户还可能安装了插件，
// 硬编码名单会过期；这里用一次不触发模型调用的探测读回真实清单。探测不出清单时
// 直接失败：正式运行的 init 清单（plugins 必须为空）会拒绝继续，提前失败能说清
// 原因，而不是让每一轮都撞上同一句“未建立隔离环境”。
func projectBotClaudeSettings(ctx context.Context, binary, dir string, env []string) (string, error) {
	settings := map[string]any{}
	if json.Unmarshal([]byte(projectBotClaudeBaseSettings), &settings) != nil {
		return "", errors.New("Bot CLI 固定隔离设置损坏")
	}
	plugins, _ := settings["enabledPlugins"].(map[string]any)
	if plugins == nil {
		plugins = map[string]any{}
	}
	info, err := os.Stat(binary)
	if err != nil {
		return "", errors.New("无法读取本机 Claude 程序文件")
	}
	projectBotClaudePluginCache.Lock()
	installation, cached := projectBotClaudePluginCache.entries[binary]
	projectBotClaudePluginCache.Unlock()
	if !cached || !os.SameFile(installation.file, info) || installation.file.Size() != info.Size() || !installation.file.ModTime().Equal(info.ModTime()) {
		found, err := discoverProjectBotClaudePlugins(ctx, binary, dir, env)
		if err != nil {
			return "", err
		}
		installation = projectBotClaudeInstallation{file: info, plugins: found}
		projectBotClaudePluginCache.Lock()
		projectBotClaudePluginCache.entries[binary] = installation
		projectBotClaudePluginCache.Unlock()
	}
	for _, id := range installation.plugins {
		plugins[id] = false
	}
	settings["enabledPlugins"] = plugins
	raw, err := json.Marshal(settings)
	if err != nil {
		return "", errors.New("Bot CLI 隔离设置无法序列化")
	}
	return string(raw), nil
}

// discoverProjectBotClaudePlugins 读回 CLI 的 init 事件里的插件标识（source）。
// 探测只需要 init：把 API 指向不可达地址，模型调用不会真的发生；读到 init 立即
// 结束进程，不等待它退出。init 里没有 plugins 字段与正式运行的判据一致：缺字段
// 不等于“没有插件”，必须报错。
func discoverProjectBotClaudePlugins(ctx context.Context, binary, dir string, env []string) ([]string, error) {
	probeSettings := map[string]any{}
	if json.Unmarshal([]byte(projectBotClaudeBaseSettings), &probeSettings) != nil {
		return nil, errors.New("Bot CLI 固定隔离设置损坏")
	}
	probeEnv := map[string]any{}
	if json.Unmarshal([]byte(projectBotClaudeProbeEnv), &probeEnv) != nil {
		return nil, errors.New("Bot CLI 探测设置损坏")
	}
	probeSettings["env"] = probeEnv
	raw, err := json.Marshal(probeSettings)
	if err != nil {
		return nil, errors.New("Bot CLI 探测设置无法序列化")
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, binary, "--print", "--verbose", "--output-format", "stream-json",
		"--safe-mode", "--tools", "", "--disable-slash-commands", "--no-chrome",
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--settings", string(raw),
		"--setting-sources", "user", "--permission-mode", "dontAsk", "--permission-prompts", "none",
		"--no-session-persistence", "--system-prompt", "probe")
	cmd.Dir = dir
	// 用与正式运行相同的环境构造方式覆盖，而不是在末尾追加同名变量：环境块里出现
	// 两个同名变量时哪个生效是实现定义的，追加可能输给档案里的真实端点。
	cmd.Env = managedCLIEnvironment(nil, env, "ANTHROPIC_BASE_URL=http://127.0.0.1:9", "ANTHROPIC_API_KEY=milevia-bot-probe", "ANTHROPIC_AUTH_TOKEN=", "CLAUDE_CODE_USE_BEDROCK=0", "CLAUDE_CODE_USE_VERTEX=0")
	cmd.Stdin = strings.NewReader("{}")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, errors.New("无法读取Bot CLI 的插件清单")
	}
	// 管道被后裔占住时 Wait 不该无限等；进程树按探针命令的同一套方式收口（作业
	// 对象 / 进程组强杀），否则包装器拉起的孙进程会漏在外面。
	cmd.WaitDelay = probePipeCloseGrace
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, errors.New("无法启动Bot CLI 探测插件清单")
	}
	release := containAgentProcess(cmd)
	defer func() {
		terminateProcessGroup(cmd)
		if runtime.GOOS != "windows" {
			forceTerminateProcessGroup(cmd)
		}
		_ = cmd.Wait()
		release()
	}()
	type probeResult struct {
		plugins []string
		err     error
	}
	// 读管道放在单独的 goroutine 里：CLI 迟迟不发 init、又有后裔握着 stdout 写端时，
	// 主 goroutine 不会跟着挂住。超时后返回，由 defer 结束整棵进程树，管道随之关闭。
	result := make(chan probeResult, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			var event struct {
				Type    string          `json:"type"`
				Subtype string          `json:"subtype"`
				Plugins json.RawMessage `json:"plugins"`
			}
			if json.Unmarshal(scanner.Bytes(), &event) != nil || event.Type != "system" || event.Subtype != "init" {
				continue
			}
			var entries []struct {
				Name   string `json:"name"`
				Source string `json:"source"`
			}
			if len(event.Plugins) == 0 || string(event.Plugins) == "null" || json.Unmarshal(event.Plugins, &entries) != nil {
				result <- probeResult{err: errors.New("Bot CLI 没有返回可核对的插件清单，无法确认隔离环境")}
				return
			}
			out := []string{}
			for _, plugin := range entries {
				// 关闭键用 source 与 name 两种写法：enabledPlugins 以“名称@市场”为键，
				// 不同版本的 init 给出的标识形状不同，只关一种可能静默不生效。
				if plugin.Source != "" {
					out = append(out, plugin.Source)
				}
				if plugin.Name != "" && plugin.Name != plugin.Source {
					out = append(out, plugin.Name)
				}
			}
			result <- probeResult{plugins: out}
			return
		}
		result <- probeResult{err: errors.New("Bot CLI 没有返回初始化清单，无法确认隔离环境")}
	}()
	select {
	case found := <-result:
		if found.err != nil {
			return nil, found.err
		}
		return found.plugins, nil
	case <-probeCtx.Done():
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, errors.New("探测 Bot CLI 插件清单超时，Claude 尚未返回初始化事件")
	}
}

func projectBotCLIEnvironment() []string {
	// 先解析现有认证，再强制隔离设置，档案 Env 也不能覆盖它们。
	environment := os.Environ()
	return managedCLIEnvironment(nil, environment, "CLAUDE_CODE_SAFE_MODE=1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "CLAUDE_CODE_ENABLE_TELEMETRY=0",
		"AUTO_APPROVAL_TOKEN=", "AUTO_APPROVAL_RUN_ID=", "AUTO_CONTROL_URL=",
		"CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS=0")
}
