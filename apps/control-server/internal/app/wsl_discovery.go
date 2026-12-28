package app

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path"
	"strings"
	"time"
	"unicode/utf16"
)

// 本文件实现 Windows 桌面端对 WSL 的探测与路径转换。服务端运行于 Windows 时，
// wsl-local runner 的发行版发现、home 探测以及 UNC 路径（\\wsl$\... 或
// \\wsl.localhost\...）与 WSL 内 Linux 路径之间的互转都在此完成。
//
// 所有探测函数在无 WSL（wsl.exe 不存在或执行失败）时返回明确错误，调用方据此
// 跳过 wsl-local runner 注册，绝不影响 windows-local。本文件不加 build tag：
// Linux 上 exec.LookPath("wsl.exe") 自然失败，函数内 OS 无关，CI 可编译。

// wslDiscoveryProbeTimeout 是启动期 WSL 探测的兜底超时。探测 home 的
// `wsl.exe -d <distro> -e sh -c 'echo $HOME'` 会冷启动 WSL 发行版（首次启动需拉起
// 轻量虚拟机，实测可达数秒到十几秒），5s 档过紧会让冷启动场景下的 wsl-local 注册失败
// 且进程存活期内不重试。这里放宽到 30s；探测仍以 ctx 自带截止时间为准（更早时提前返回）。
const wslDiscoveryProbeTimeout = 30 * time.Second

// errWSLNotInstalled 表示本机确实没有安装 WSL。
//
// 现代 Windows 的 C:\Windows\System32\wsl.exe 是一个常驻存根——即使 WSL 完全没装它也存在，
// 一旦被执行就会弹出交互式“按任意键安装适用于 Linux 的 Windows 子系统…（60s 超时）”提示。
// 因此不能只凭 wsl.exe 存在就认为 WSL 可用。
var errWSLNotInstalled = errors.New("WSL 未安装（wsl.exe 仅为系统存根），跳过探测")

// errWSLUncHostAccess 表示本机没有安装 WSL，因此拒绝访问 \\wsl$ / \\wsl.localhost 路径。
//
// 这不是普通的存在性错误：Windows 的 9P 重定向服务（P9RdrService）会在**任何进程**
// stat WSL UNC 路径时拉起 `wsl.exe --update --confirm --prompt-before-exit`，也就弹出
// 交互式安装提示。历史数据（已删除的 WSL 项目、旧会话的工作区路径）会长期留在数据库里，
// 任何一次按需的 stat 都会复现这个骚扰。所有会对 WSL UNC 下发文件系统调用的入口都必须
// 先过 wslUncHostAccessible / guardWSLUncHostAccess，未安装时直接失败，绝不 stat。
var errWSLUncHostAccess = errors.New("WSL 未安装：本机不访问 WSL UNC 路径（避免触发 WSL 安装提示）")

// wslUncHostAccessible 报告路径能否安全地下发文件系统调用。
// 非 WSL UNC 路径恒为 true；WSL UNC 路径要求本机确实安装了 WSL。
func wslUncHostAccessible(path string) bool {
	// 补分隔符以识别只到主机名的普通 UNC。
	if isWSLUncPath(path+`\`) || isExtendedWSLUncPath(path) {
		return wslInstalled()
	}
	return true
}

// isExtendedWSLUncPath 识别扩展长度形式的 WSL UNC（\\?\UNC\wsl$\... 或
// \\?\UNC\wsl.localhost\...，含只到主机名的根形式）。
//
// isWSLUncPath/wslUncNormalize 只认普通 UNC；扩展前缀会绕过它们。虽然当前应用
// 不会生成这种路径，但它是客户端可控的入参，若放任它进入 EvalSymlinks/Stat，
// 同样会让 Windows 的 9P 服务拉起 wsl.exe 安装提示。门禁必须按名字先拦住。
func isExtendedWSLUncPath(p string) bool {
	lower := strings.ToLower(strings.ReplaceAll(p, `/`, `\`))
	rest, ok := strings.CutPrefix(lower, `\\?\unc\`)
	if !ok {
		rest, ok = strings.CutPrefix(lower, `\\.\unc\`)
	}
	if !ok {
		return false
	}
	for _, host := range []string{`wsl$`, `wsl.localhost`} {
		if rest == host || strings.HasPrefix(rest, host+`\`) {
			return true
		}
	}
	return false
}

// guardWSLUncHostAccess 在路径是 WSL UNC 且本机未安装 WSL 时返回错误，
// 调用方据此在**任何** os.Stat / os.Open / EvalSymlinks 之前退出。
func guardWSLUncHostAccess(path string) error {
	if wslUncHostAccessible(path) {
		return nil
	}
	return errWSLUncHostAccess
}

// wslCommand constructs a WSL process only after the real-installation gate has
// passed. A stale WSL project can outlive the WSL feature on the host, so every
// request-time command must use this helper instead of invoking the System32
// stub directly. When the gate fails, the returned command fails at Start
// without touching wsl.exe or triggering Windows' installation prompt.
func wslCommand(ctx context.Context, args ...string) *exec.Cmd {
	wslPath, err := wslExePath()
	if err != nil {
		return &exec.Cmd{Args: append([]string{"wsl.exe"}, args...), Err: err}
	}
	cmd := exec.CommandContext(ctx, wslPath, args...)
	cmd.Args[0] = "wsl.exe"
	return cmd
}

// detectDefaultWSLDistro 返回 WSL 默认发行版名（如 "Ubuntu"）。
// wsl.exe --list --quiet 的输出为 UTF-16LE（通常带 BOM），需解码后取第一个非空行。
// ctx 无截止时间时兜底 wslDiscoveryProbeTimeout 超时，避免 WSL 互操作挂起阻塞启动。
func detectDefaultWSLDistro(ctx context.Context) (string, error) {
	wslPath, err := wslExePath()
	if err != nil {
		// 原样返回：wslExePath 会区分“本机未安装 WSL（存根）”与“找不到 wsl.exe”，
		// 保留原因便于日志定位。
		return "", err
	}
	probeCtx := ctx
	if _, hasDeadline := probeCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		probeCtx, cancel = context.WithTimeout(probeCtx, wslDiscoveryProbeTimeout)
		defer cancel()
	}
	out, err := runWSLProbe(probeCtx, wslPath, "--list", "--quiet")
	if err != nil {
		return "", err
	}
	for _, name := range strings.Split(decodeUTF16LE(out), "\n") {
		name = strings.TrimSpace(name)
		if name != "" {
			return name, nil
		}
	}
	return "", errors.New("wsl.exe 未返回任何发行版")
}

// detectWSLHome 返回指定发行版内当前用户的 Linux home 路径（如 "/home/user"）。
// wsl.exe -e sh -c '...' 的 stdout 为 UTF-8。ctx 无截止时间时兜底
// wslDiscoveryProbeTimeout——此命令会冷启动 WSL 发行版，超时过紧会导致注册失败。
func detectWSLHome(ctx context.Context, distro string) (string, error) {
	wslPath, err := wslExePath()
	if err != nil {
		return "", err
	}
	probeCtx := ctx
	if _, hasDeadline := probeCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		probeCtx, cancel = context.WithTimeout(probeCtx, wslDiscoveryProbeTimeout)
		defer cancel()
	}
	out, err := runWSLProbe(probeCtx, wslPath, "-d", distro, "-e", "sh", "-c", "echo $HOME")
	if err != nil {
		return "", err
	}
	home := strings.TrimSpace(string(out))
	if home == "" {
		return "", errors.New("WSL home 探测为空")
	}
	return home, nil
}

// runWSLProbe uses direct buffers and explicit process cleanup so a cancelled
// WSL probe cannot leave an inherited output pipe blocking the caller.
func runWSLProbe(ctx context.Context, wslPath string, args ...string) ([]byte, error) {
	cmd := exec.Command(wslPath, args...)
	configureProcessGroup(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return nil, err
		}
		return stdout.Bytes(), nil
	case <-ctx.Done():
		terminateProcessGroup(cmd)
		select {
		case <-done:
		case <-time.After(time.Second):
			_ = cmd.Process.Kill()
		}
		return nil, ctx.Err()
	}
}

// decodeUTF16LE 把 UTF-16LE 字节流（可能带 BOM）解码为 UTF-8 字符串。
// wsl.exe 的 --list / --status 输出即此编码。
func decodeUTF16LE(b []byte) string {
	// 去除 UTF-16 LE BOM（FF FE）。
	b = bytes.TrimPrefix(b, []byte{0xFF, 0xFE})
	if len(b)%2 != 0 {
		// 长度奇数：丢弃末尾半字，避免解码越界。
		b = b[:len(b)-1]
	}
	units := make([]uint16, len(b)/2)
	for i := range units {
		units[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
	}
	return string(utf16.Decode(units))
}

// uncToWslPath 把 WSL 的 UNC 路径（\\wsl$\Ubuntu\home\user 或 \\wsl.localhost\Ubuntu\...）
// 转换为 WSL 内的 Linux 路径（/home/user）。非 WSL UNC 前缀返回 ("", false)。
// distro 用于校验 UNC 中的发行段与探测到的默认发行版一致。
func uncToWslPath(uncPath, distro string) (string, bool) {
	var rest string
	matched := false
	for _, prefix := range []string{`\\wsl$\`, `\\wsl.localhost\`} {
		if strings.HasPrefix(uncPath, prefix) {
			rest = uncPath[len(prefix):]
			matched = true
			break
		}
		// 大小写不敏感匹配前缀（\\WSL$\... 也接受）。
		if len(uncPath) >= len(prefix) && strings.EqualFold(uncPath[:len(prefix)], prefix) {
			rest = uncPath[len(prefix):]
			matched = true
			break
		}
	}
	if !matched {
		return "", false
	}
	// rest 形如 "Ubuntu\home\user"；剥去发行段。
	sep := strings.IndexAny(rest, `/\`)
	if sep < 0 {
		// 仅 \\wsl$\Ubuntu，根视角，返回 "/"。
		return "/", true
	}
	distroSeg := rest[:sep]
	if distro != "" && !strings.EqualFold(distroSeg, distro) {
		return "", false
	}
	linuxRest := strings.ReplaceAll(rest[sep:], `\`, `/`)
	linuxRest = strings.TrimPrefix(linuxRest, `/`)
	if linuxRest == "" {
		return "/", true
	}
	return `/` + linuxRest, true
}

// wslToUncPath 把 WSL 内 Linux 路径（/home/user）转换为 UNC 路径（\\wsl$\Ubuntu\home\user）。
func wslToUncPath(linuxPath, distro string) string {
	linuxPath = strings.TrimPrefix(strings.ReplaceAll(linuxPath, `/`, `\`), `\`)
	return `\\wsl$\` + distro + `\` + linuxPath
}

// wslUNCRoot 返回某发行版的 UNC 根（\\wsl$\Ubuntu），用于 roots 探测的基线。
func wslUNCRoot(distro string) string {
	return `\\wsl$\` + distro
}

// windowsToWSLMntPath 把 Windows 路径（C:\foo\bar.exe）转换为 WSL 内的 /mnt 互操作路径
// （/mnt/c/foo/bar.exe）。供 wslAgentRunner 把 Windows 侧的 approval hook 可执行文件
// 暴露给 WSL 内 claude 的 sh 调用。非 Windows 盘符路径原样返回。
//
// Windows 桌面端传入的 approval hook 可执行路径可能是 \\?\ 扩展长度前缀形式
// （\\?\D:\...\milevia-approval.exe，见 main.rs 的 --approval-hook 参数）。这类前缀让
// 盘符判断 winPath[1]==':' 失效，直接经 ReplaceAll 会产出 /?/D:/... 的畸形路径，且
// //?/ 会被 WSL 内 zsh 当成 glob 模式（"no matches found"），导致 claude 审批 hook 无法
// 启动、整个会话失败。故先剥离 \\?\（含 \\?\UNC\）前缀，再做盘符转换。
func windowsToWSLMntPath(winPath string) string {
	p := winPath
	// 剥离 Windows 扩展长度路径前缀：
	//   \\?\D:\...   -> D:\...        （盘符形式）
	//   \\?\UNC\host\share\... -> \\host\share\... （UNC 形式，保持 \\ 让后续原样返回）
	switch {
	case strings.HasPrefix(p, `\\?\UNC\`):
		p = `\\` + p[len(`\\?\UNC\`):]
	case strings.HasPrefix(p, `\\?\`):
		p = p[len(`\\?\`):]
	}
	if len(p) >= 2 && p[1] == ':' {
		drive := strings.ToLower(string(p[0]))
		rest := strings.ReplaceAll(p[2:], `\`, `/`)
		rest = strings.TrimPrefix(rest, `/`)
		if rest == "" {
			return `/mnt/` + drive
		}
		return `/mnt/` + drive + `/` + rest
	}
	return strings.ReplaceAll(p, `\`, `/`)
}

// 本段为 WSL UNC 路径的"字符串前缀校验"基础设施。
//
// 背景：WSL 的项目路径以 UNC（\\wsl$\Ubuntu\... 或 \\wsl.localhost\Ubuntu\...）形式
// 存储并复用 LocalFilesystem / allowedPathForRunner 做范围校验。但这些校验函数依赖
// filepath.EvalSymlinks，而实测 EvalSymlinks 对 UNC（9P 文件系统）不可靠——Windows API
// 报 "The system cannot find" 而失败，导致 WSL 项目无法浏览/创建。因此对 WSL UNC 路径
// 改用具前缀关系的纯字符串匹配，不触发文件系统解析。

// isWSLUncPath 报告路径是否为 WSL UNC（\\wsl$... / \\wsl.localhost... 或正斜杠变体）。
func isWSLUncPath(p string) bool {
	return wslUncNormalize(p) != ""
}

// wslUncNormalize 把 WSL UNC 路径归一为规范反斜杠形式（\\wsl$\Ubuntu\home\... 或
// \\wsl.localhost\Ubuntu\...）。非 WSL UNC 路径返回空串。斜杠方向不敏感，不解析文件系统。
func wslUncNormalize(p string) string {
	// 先统一为反斜杠；//wsl$、/wsl$ 等正斜杠变体都可被识别。
	bs := strings.ReplaceAll(p, `/`, `\`)
	lower := strings.ToLower(bs)
	// 剥离可能的双反斜杠中的冗余（\\wsl$\ 与 \\\\wsl$\ 都收敛到两反斜杠）。
	for !strings.HasPrefix(lower, `\\wsl$\`) && !strings.HasPrefix(lower, `\\wsl.localhost\`) && strings.HasPrefix(lower, `\\`) {
		bs = bs[1:]
		lower = lower[1:]
	}
	prefix := ""
	if strings.HasPrefix(lower, `\\wsl.localhost\`) {
		prefix = `\\wsl.localhost\`
	} else if strings.HasPrefix(lower, `\\wsl$\`) {
		prefix = `\\wsl$\`
	} else {
		return ""
	}
	// 保留前缀 + 后续路径（发行段 + 内容），去尾部分隔符。
	rest := strings.TrimRight(bs[len(prefix):], `\`)
	if rest == "" {
		return strings.TrimRight(prefix, `\`) // 仅 \\wsl$\Ubuntu（发行根）
	}
	return prefix + rest
}

// cleanWSLUnc 保留 UNC 主机和发行版，按斜杠语义清理共享内的路径。
func cleanWSLUnc(value string) string {
	normalized := wslUncNormalize(value)
	host, rest, ok := strings.Cut(strings.TrimPrefix(normalized, `\\`), `\`)
	distro, relative, _ := strings.Cut(rest, `\`)
	if !ok || distro == "" || distro == "." || distro == ".." {
		return ""
	}
	clean := path.Clean("/" + strings.ReplaceAll(relative, `\`, "/"))
	return `\\` + host + `\` + distro + strings.ReplaceAll(strings.TrimRight(clean, "/"), "/", `\`)
}

// wslPathWithin 比较已清理的 UNC 路径，含相等。
func wslPathWithin(root, candidate string) bool {
	nr := cleanWSLUnc(root)
	nc := cleanWSLUnc(candidate)
	if nr == "" || nc == "" {
		return false
	}
	// 大小写不敏感（发行段与路径段）。
	nrL, ncL := strings.ToLower(nr), strings.ToLower(nc)
	if ncL == nrL {
		return true
	}
	return strings.HasPrefix(ncL, nrL+`\`)
}

// wslJoin joinUnc 把相对子路径安全地追加到 UNC root，返回规范 UNC 形式。
// 拒绝绝对/上层越界片段（".."/绝对路径），防路径逃逸。
func wslJoinUnc(root, child string) (string, bool) {
	nr := cleanWSLUnc(root)
	if nr == "" || child == "" {
		return "", false
	}
	relative := strings.ReplaceAll(child, `\`, "/")
	if strings.HasPrefix(relative, "/") || strings.Contains(relative, ":") {
		return "", false
	}
	clean := path.Clean(relative)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return nr + `\` + strings.ReplaceAll(clean, "/", `\`), true
}
