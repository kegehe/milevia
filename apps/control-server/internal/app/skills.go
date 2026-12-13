package app

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// Skill 描述一处 CLI 技能，供对话页展示与引用；发现不代表已经启用。
// 发现以文件系统扫描为唯一真实来源（不依赖 CLI 子命令，见 docs/22）。
type Skill struct {
	// Name 是技能的标识符（frontmatter name 或目录名），如 "frontend-design"。
	Name string `json:"name"`
	// Description 是 frontmatter 的 description，用于预览/悬浮提示；缺失时回退为目录名。
	Description string `json:"description"`
	// Agent 标识技能所属 CLI，与 AgentID 一致。
	Agent string `json:"agent"`
	// Managed is false when the CLI may discover the skill itself but Milevia
	// does not provide install/enable lifecycle management for that CLI.
	Managed bool `json:"managed"`
	// Env 标识技能运行的环境："windows"、"wsl" 或 "remote-linux"。
	Env string `json:"env"`
	// Source 标识技能来源："user"、"project" 或 "plugin"。
	Source string `json:"source"`
	// BackgroundSource 可选来源描述（如 "claude-plugins-official/external_plugins/discord"）。
	BackgroundSource string `json:"backgroundSource,omitempty"`
}

const (
	skillAgentClaude      = "claude-code"
	skillAgentCodex       = "codex"
	skillSourceUser       = "user"
	skillSourceProject    = "project"
	skillSourcePlugin     = "plugin"
	skillFile             = "SKILL.md"
	skillFrontmatterDelim = "---"
	// remoteSkillOutputMarker 是远端 find+cat 输出中，分隔「路径」与「下一文件」的 ASCII 哨兵。
	// 用长 ASCII 串（而非 NUL 字节）以兼容远端 /bin/sh（dash/busybox）对 printf 的处理；
	// 该串几乎不可能出现在路径或 SKILL.md 正文中。
	remoteSkillOutputMarker = "###MILEVIA-SKILL-DELIM###"
)

// skillScanRoot 描述一次本地目录扫描：在哪、扫哪个 CLI、来源、环境与优先级。
type skillScanRoot struct {
	absPath string // 包含 <name>/SKILL.md 的直接父目录（skills 根），或插件树根
	agent   string // 该 root 下的技能所属 CLI
	source  string // "user"、"project" 或 "plugin"
	env     string // "windows"、"wsl" 或 "remote-linux"
	// pluginRoot 为 true 表示 absPath 是 ~/.claude/plugins 树，需递归进入名为 skills 的目录。
	pluginRoot bool
	// recursive 表示技能根允许用分类目录包裹技能。Codex 内置技能位于
	// ~/.codex/skills/.system/<name>/SKILL.md，而非一层目录。
	recursive bool
	// priority 用于同名去重：数值越大越优先（project > plugin > user）。
	priority int
}

// skillScan 记录扫描到的 skill 与其来源，用于解析 frontmatter 后输出 Skill。
type skillScan struct {
	skillFile string // SKILL.md 的绝对路径
	nameHint  string // 目录名（description/name 缺失时的回退）
	root      skillScanRoot
	content   *string // 扫描时已读取的内容，用于跨端发现
}

// parseSkillFrontmatter 解析 SKILL.md 首对 --- 之间的 YAML，仅取 name/description。
// 手写轻量解析，不引入 yaml 依赖：`key: value` 拆键值并去引号；
// 遇到 `key:`（多行标量 / 嵌套块）跳过后续缩进行；忽略一切陌生键；不因未知键而失败。
func parseSkillFrontmatter(content string) (name, description string) {
	scanner := bufio.NewScanner(strings.NewReader(content))
	scanner.Buffer(make([]byte, 64*1024), 64*1024)

	first := true
	inNested := false
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if first {
			if trimmed != skillFrontmatterDelim {
				return "", "" // 首行不是 ---，无 frontmatter
			}
			first = false
			continue
		}
		if trimmed == skillFrontmatterDelim {
			break // frontmatter 结束
		}
		if trimmed == "" {
			continue
		}
		if line != trimmed && inNested {
			continue // 嵌套块内的缩进行：忽略
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		value := strings.TrimSpace(line[colon+1:])
		if value == "" {
			inNested = true // 空值 / 嵌套块开始
			continue
		}
		inNested = false
		value = strings.Trim(value, `"'`)
		switch key {
		case "name":
			if name == "" {
				name = value
			}
		case "description":
			if description == "" {
				description = value
			}
		}
	}
	return name, description
}

// discoverLocalSkillRoots 依据目标环境返回需要本地扫描的根目录列表（含来源与优先级）。
// Windows 控制服务通过 UNC 读取 WSL 技能。控制服务运行在 Linux 时直接使用本机路径。
func (s *Server) discoverLocalSkillRoots(target agentTargetEnv, projectPath string) []skillScanRoot {
	env := string(target)
	roots := []skillScanRoot{}

	if target == agentTargetEnvWSL && runtime.GOOS == "windows" {
		// WSL 用户级 + 插件树：把 WSL Linux home 转成可读的 UNC 后纳入扫描。
		// wslHome/wslDistro 未探测到（无 WSL）时跳过，退化为「仅项目级」。
		homePath, distro := s.wslUserHomeDistro()
		if homePath != "" && distro != "" {
			home := wslToUncPath(homePath, distro)
			roots = append(roots, skillRootsForPaths(home, projectPath, env, filepath.Join(home, ".codex", "skills"), "")...)
			return filterHostAccessibleSkillRoots(roots)
		}
		roots = append(roots, skillRootsForPaths("", projectPath, env, "", "")...)
		return filterHostAccessibleSkillRoots(roots)
	}

	roots = append(roots, skillRootsForPaths(homeDir(), projectPath, env, codexUserSkillsDir(), strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")))...)
	return filterHostAccessibleSkillRoots(roots)
}

// filterHostAccessibleSkillRoots 丢弃本机无法安全访问的根目录。
//
// WSL UNC 根目录在本机未安装 WSL 时会被 os.ReadDir/Stat 触发 Windows 的 9P 重定向服务，
// 进而拉起 wsl.exe 安装提示（见 errWSLUncHostAccess）；这类根直接跳过，扫描结果按
// "该环境没有技能"处理，而不是让整个请求报错。
func filterHostAccessibleSkillRoots(roots []skillScanRoot) []skillScanRoot {
	accessible := roots[:0]
	for _, root := range roots {
		if guardWSLUncHostAccess(root.absPath) != nil {
			continue
		}
		accessible = append(accessible, root)
	}
	return accessible
}

func homeDir() string {
	if home, err := os.UserHomeDir(); err == nil {
		return home
	}
	return ""
}

// codexUserSkillsDir follows CODEX_HOME when it is explicitly configured.
// That is the same skills location used by a CLI-managed Codex process.
func codexUserSkillsDir() string {
	if home := strings.TrimSpace(os.Getenv("CODEX_HOME")); home != "" {
		return filepath.Join(home, "skills")
	}
	return filepath.Join(homeDir(), ".codex", "skills")
}

func scanLocalSkills(ctx context.Context, roots []skillScanRoot) ([]skillScan, error) {
	var scans []skillScan
	var scanErr error
	var walk func(skillScanRoot, string, bool)
	walk = func(root skillScanRoot, dir string, inSkillsDir bool) {
		if ctx.Err() != nil {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				scanErr = err
			}
			return
		}
		recursive := root.recursive || root.pluginRoot
		for _, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			if !entry.IsDir() {
				continue
			}
			name := entry.Name()
			if recursive && (name == ".git" || name == ".hg" || name == "node_modules") {
				continue
			}
			child := filepath.Join(dir, name)
			childIsSkills := !root.pluginRoot || inSkillsDir || strings.EqualFold(name, "skills")
			if childIsSkills {
				file := filepath.Join(child, skillFile)
				info, err := os.Stat(file)
				if err == nil && !info.IsDir() {
					scans = append(scans, skillScan{skillFile: file, nameHint: name, root: root})
					continue
				}
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					scanErr = err
				}
			}
			if recursive {
				walk(root, child, childIsSkills)
			}
		}
	}
	for _, root := range roots {
		walk(root, root.absPath, false)
	}
	return scans, errors.Join(scanErr, ctx.Err())
}

// resolveSkillScans 解析 frontmatter、按优先级去重，输出按 agent 分组、名称排序的 Skill 列表。
func resolveSkillScans(scans []skillScan) ([]Skill, error) {
	type parsed struct {
		name, desc string
		root       skillScanRoot
	}
	// 优先保留优先级高（数值大）的同 (agent,name) 记录。
	best := map[[2]string]parsed{}
	var readErr error
	for _, sc := range scans {
		var content string
		if sc.content != nil {
			content = *sc.content
		} else {
			var err error
			content, err = readSkillMetadata(sc.skillFile)
			if err != nil {
				readErr = err
				continue
			}
		}
		name, desc := parseSkillFrontmatter(content)
		if name == "" {
			name = sc.nameHint
		}
		if desc == "" {
			desc = sc.nameHint
		}
		key := [2]string{sc.root.agent, name}
		cur := parsed{name: name, desc: desc, root: sc.root}
		if existing, ok := best[key]; !ok || cur.root.priority > existing.root.priority {
			best[key] = cur
		}
	}

	out := make([]Skill, 0, len(best))
	for key, p := range best {
		out = append(out, Skill{
			Name:        p.name,
			Description: p.desc,
			Agent:       key[0],
			Managed:     false,
			Env:         p.root.env,
			Source:      p.root.source,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Agent != out[j].Agent {
			return out[i].Agent < out[j].Agent
		}
		return out[i].Name < out[j].Name
	})
	return out, readErr
}

type skillView string

const (
	skillViewBase    skillView = "base"
	skillViewPlugins skillView = "plugins"
)

func (view skillView) includes(root skillScanRoot, agentID string) bool {
	return (agentID == "" || root.agent == agentID) &&
		(view == "" || root.pluginRoot == (view == skillViewPlugins))
}

func (s *Server) discoverProjectSkills(ctx context.Context, project Project, agentID string, view skillView) ([]Skill, error) {
	target := s.resolveAgentTargetEnv(project.Runner, project.Path)

	if target == agentTargetEnvRemote {
		return s.discoverSkillsRemote(ctx, project, agentID, view)
	}

	roots := s.discoverLocalSkillRoots(target, project.Path)
	roots = slices.DeleteFunc(roots, func(root skillScanRoot) bool { return !view.includes(root, agentID) })
	var scans []skillScan
	var scanErr error
	if target == agentTargetEnvWSL && runtime.GOOS == "windows" {
		scans, scanErr = s.scanWSLSkills(ctx, roots)
		if scanErr != nil && len(scans) == 0 && ctx.Err() == nil {
			scanCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
			defer cancel()
			var fallbackErr error
			scans, fallbackErr = scanLocalSkills(scanCtx, roots)
			// 回退扫描成功即代表这些 roots 已经扫完，原生扫描的 incomplete 已过期；
			// 继续上报会让 /skills 误判为「部分读不到」，远程快照还会反复退避重扫。
			// UNC 也可能把原生扫描确认「不可访问」的根报成不存在，此时保留更具体的原生错误。
			if fallbackErr == nil {
				scanErr = nil
			} else if home, _ := s.wslUserHomeDistro(); home != "" && !errors.Is(scanErr, errSkillScanIncomplete) {
				scanErr = fallbackErr
			}
		}
	} else {
		scans, scanErr = scanLocalSkills(ctx, roots)
	}
	if slices.ContainsFunc(scans, func(scan skillScan) bool { return scan.root.pluginRoot }) {
		disabled, err := s.skillPluginState(ctx, project, agentID, view)
		if err != nil && view == skillViewPlugins {
			return nil, err
		}
		scanErr = errors.Join(scanErr, err)
		scans = filterDisabledPluginScans(scans, disabled)
	}
	skills, readErr := resolveSkillScans(scans)
	return skills, errors.Join(scanErr, readErr)
}

func (s *Server) skillPluginState(ctx context.Context, project Project, agentID string, view skillView) ([]string, error) {
	if view == skillViewPlugins {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
	}
	return s.disabledPluginPaths(ctx, project, agentID)
}

const nativeSkillOutputLimit = 8 << 20
const skillFindPrune = "-type d \\( -name .git -o -name .hg -o -name node_modules \\) -prune -o"
const skillScanComplete = "MILEVIA_SKILL_SCAN_COMPLETE"

var errSkillScanIncomplete = errors.New("技能扫描未完成")

// 在一次 WSL 进程中完成遍历与读取。结果保留 UNC 路径，使禁用插件过滤
// 与本地扫描使用同一种路径表示。
func (s *Server) scanWSLSkills(ctx context.Context, roots []skillScanRoot) ([]skillScan, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	distro := s.wslDistroName()
	if distro == "" {
		return nil, errSkillScanIncomplete
	}
	var commands []string
	for i, root := range roots {
		dir, ok := uncToWslPath(root.absPath, distro)
		if !ok {
			return nil, errSkillScanIncomplete
		}
		depth, match := "", ""
		switch {
		case root.pluginRoot:
			match = " -path '*/skills/*/SKILL.md'"
		case !root.recursive:
			depth = " -maxdepth 2"
		}
		quoted := shellQuote(dir)
		commands = append(commands, skillFindCommand(quoted, "-H "+quoted+depth+" -mindepth 2 "+skillFindPrune+
			" -name SKILL.md"+match+" \\( -type f -o -type l \\)"+
			" -exec sh -c "+shellQuote(nativeSkillRecords)+" sh "+strconv.Itoa(i)+" {} +"))
	}
	wsl, err := wslExePath()
	if err != nil {
		return nil, err
	}
	scanCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	script := "{\n" + skillScanScript(commands) + "\n} | head -c " + strconv.Itoa(nativeSkillOutputLimit+1)
	out, err := runWSLProbe(scanCtx, wsl, "-d", distro, "-e", "sh", "-c", script)
	if err != nil {
		return nil, err
	}
	out, err = skillScanOutput(out)
	return parseWSLSkillRecords(out, roots, distro), err
}

func skillFindCommand(dir, arguments string) string {
	return "if skill_root_state " + dir + "; then find " + arguments +
		" 2>/dev/null || scan_failed=1; elif [ \"$?\" -ne 1 ]; then scan_failed=1; fi"
}

func skillScanScript(commands []string) string {
	return skillRootStateScript + "\nscan_failed=0\n" + strings.Join(commands, "\n") +
		"\nif [ \"$scan_failed\" = 0 ]; then printf '%s' " + skillScanComplete + "; fi"
}

// 返回 0 表示根目录可遍历，1 表示根目录不存在，2 表示权限导致无法发现。
// 仅靠一次 -e 测试区分不了后两种情况。
const skillRootStateScript = `
skill_root_state() {
  skill_ancestor=$1
  while [ ! -e "$skill_ancestor" ]; do
    [ ! -L "$skill_ancestor" ] || return 2
    case "$skill_ancestor" in
      /|.) return 2 ;;
      */*) skill_ancestor=${skill_ancestor%/*}; skill_ancestor=${skill_ancestor:-/} ;;
      *) skill_ancestor=. ;;
    esac
  done
  [ -d "$skill_ancestor" ] && [ -x "$skill_ancestor" ] || return 2
  [ "$skill_ancestor" = "$1" ]
}
`

func skillScanOutput(out []byte) ([]byte, error) {
	if len(out) > nativeSkillOutputLimit || !bytes.HasSuffix(out, []byte(skillScanComplete)) {
		return out, errSkillScanIncomplete
	}
	return out[:len(out)-len(skillScanComplete)], nil
}

// 限制读取长度，并在 YAML 头部结束时停止输出。YAML 的解释留在 Go 侧，
// 保证本地与跨环境发现的结果一致。
// 输出记录前先捕获 head 的退出状态；单个文件失败时继续处理其余文件，
// 让调用方仍能使用成功发现的那部分结果。
const readSkillHeader = `metadata=$(head -c 131072 -- "$file") || { scan_failed=1; continue; }`
const skillMetadataReader = `printf '%s\n' "$metadata" | tr -d '\000' | awk '
  NR == 1 && $0 !~ /^[[:space:]]*---[[:space:]]*$/ { exit }
  { print }
  NR > 1 && $0 ~ /^[[:space:]]*---[[:space:]]*$/ { exit }
' || scan_failed=1`

const nativeSkillRecords = `
index=$1
shift
scan_failed=0
for file do
  [ -f "$file" ] || continue
  ` + readSkillHeader + `
  printf '%s\000%s\000' "$index" "$file"
  ` + skillMetadataReader + `
  printf '\000'
done
exit "$scan_failed"
`

func parseWSLSkillRecords(out []byte, roots []skillScanRoot, distro string) []skillScan {
	fields := bytes.Split(out, []byte{0})
	var scans []skillScan
	directories := make(map[int]map[string]bool)
	for i := 0; i+3 < len(fields); i += 3 {
		index, err := strconv.Atoi(string(fields[i]))
		if err != nil || index < 0 || index >= len(roots) {
			continue
		}
		file := string(fields[i+1])
		dir := path.Dir(file)
		root := roots[index]
		base, _ := uncToWslPath(root.absPath, distro)
		if path.Base(file) != skillFile || !strings.HasPrefix(file, strings.TrimRight(base, "/")+"/") {
			continue
		}
		content := string(fields[i+2])
		scans = append(scans, skillScan{skillFile: wslToUncPath(file, distro), nameHint: path.Base(dir), root: root, content: &content})
		if directories[root.priority] == nil {
			directories[root.priority] = make(map[string]bool)
		}
		directories[root.priority][dir] = true
	}
	// 本地遍历在找到技能目录后不再下钻。
	return slices.DeleteFunc(scans, func(scan skillScan) bool {
		file, _ := uncToWslPath(scan.skillFile, distro)
		for dir := path.Dir(path.Dir(file)); dir != "/" && dir != "."; dir = path.Dir(dir) {
			if directories[scan.root.priority][dir] {
				return true
			}
		}
		return false
	})
}

// listSkills 返回项目中当前环境可用的技能。`?agentId=` 可按 CLI 过滤。
// 不带 view 的请求保持旧的数组响应。
func (s *Server) listSkills(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	project, err := s.getProjectByID(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("项目不存在"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if conversationID := r.URL.Query().Get("conversationId"); conversationID != "" {
		workspace, resolveErr := s.resolveRequestWorkspace(r.Context(), projectID, conversationID)
		if resolveErr != nil {
			writeError(w, http.StatusConflict, resolveErr)
			return
		}
		project.Path = workspace.Workspace.Path
	}
	// 历史 WSL UNC 工作区在本机未安装 WSL 时不能扫描：os.ReadDir/Stat 会触发
	// Windows 拉起 wsl.exe 安装提示（见 errWSLUncHostAccess）。
	if err := guardWSLUncHostAccess(project.Path); err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	view := skillView(r.URL.Query().Get("view"))
	if view != "" && view != skillViewBase && view != skillViewPlugins {
		writeError(w, http.StatusBadRequest, errors.New("unknown skill view"))
		return
	}
	skills, scanErr := s.discoverProjectSkills(r.Context(), project, r.URL.Query().Get("agentId"), view)
	if skills == nil {
		skills = []Skill{}
	}
	if view == "" {
		writeJSON(w, http.StatusOK, skills)
		return
	}
	status := "complete"
	if scanErr != nil {
		status = "failed"
		if len(skills) > 0 {
			status = "partial"
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": skills, "status": status})
}

// discoverSkillsRemote 在一次 SSH 会话里解析 HOME 并读取技能元数据。
func (s *Server) discoverSkillsRemote(ctx context.Context, project Project, agentID string, view skillView) ([]Skill, error) {
	runner, ok := s.runnerRegistry.get(project.Runner)
	if !ok {
		return nil, errSkillScanIncomplete
	}
	sshR, ok := runner.(*sshRunner)
	if !ok {
		return nil, errSkillScanIncomplete
	}
	proj := filepath.ToSlash(project.Path)

	// 在同一次 SSH 会话里解析用户 home。项目路径本身就是绝对路径，
	// 不依赖远端 shell 的环境。
	const homePlaceholder = "/__milevia_skill_home__"
	var cmds []string
	seen := map[string]bool{}
	for _, root := range skillRootsForPaths(homePlaceholder, proj, "remote-linux", "", "") {
		if !view.includes(root, agentID) {
			continue
		}
		dir := shellQuote(filepath.ToSlash(root.absPath))
		if root.source != skillSourceProject {
			dir = `"$HOME"` + shellQuote(strings.TrimPrefix(filepath.ToSlash(root.absPath), homePlaceholder))
		}
		if seen[dir] {
			continue
		}
		seen[dir] = true
		depth, match := "", ""
		switch {
		case root.pluginRoot:
			match = " -path '*/skills/*/SKILL.md'"
		case !root.recursive:
			// 与本地、WSL 扫描一致：非递归根只看技能根下的一层目录。
			depth = " -maxdepth 2"
		}
		cmds = append(cmds, skillFindAndCat(dir, depth, match))
	}
	if len(cmds) == 0 {
		return nil, nil
	}
	scanCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	script := "printf '%s\\n' \"$HOME\"\n" + skillScanScript(cmds)
	out, _, err := sshR.client.execCommandSeparate(scanCtx, script, nativeSkillOutputLimit)
	cancel()
	if err != nil {
		return nil, err
	}
	out, scanErr := skillScanOutput(out)
	home, output, ok := strings.Cut(string(out), "\n")
	if !ok || home == "" {
		return nil, errSkillScanIncomplete
	}
	if len(out) > nativeSkillOutputLimit {
		// 丢弃最后一条：它的元数据可能已被从文件中间截断。
		if last := strings.LastIndex(output, remoteSkillOutputMarker); last >= 0 {
			output = output[:last]
		} else {
			return nil, errSkillScanIncomplete
		}
	}
	skills := resolveRemoteSkillOutput(output, home, proj, agentID, nil, view)
	if slices.ContainsFunc(skills, func(skill Skill) bool { return skill.Source == skillSourcePlugin }) {
		disabled, err := s.skillPluginState(ctx, project, agentID, view)
		if err != nil && view == skillViewPlugins {
			return nil, err
		}
		scanErr = errors.Join(scanErr, err)
		if len(disabled) > 0 {
			skills = resolveRemoteSkillOutput(output, home, proj, agentID, disabled, view)
		}
	}
	return skills, scanErr
}

func skillFindAndCat(dir, depth, match string) string {
	read := `scan_failed=0
for file do
  ` + readSkillHeader + `
  printf '\n%s%s\n' '` + remoteSkillOutputMarker + `' "$file"
  ` + skillMetadataReader + `
done
exit "$scan_failed"`
	return skillFindCommand(dir, dir+" -mindepth 2"+depth+" "+skillFindPrune+" -type f -name SKILL.md"+match+
		" -exec sh -c "+shellQuote(read)+" sh {} +")
}

// parseRemoteSkillOutput 解析远端 find+cat 的输出（每条以 marker+路径开头，随后是文件内容，
// 直到下一个 marker 或末尾），逐文件解析 frontmatter。
func parseRemoteSkillOutput(output, home, projectPath, agentID string) []Skill {
	return parseRemoteSkillOutputExcept(output, home, projectPath, agentID, nil)
}

// parseRemoteSkillOutputExcept 与 parseRemoteSkillOutput 相同，但丢弃落在已禁用插件目录下的技能。
func parseRemoteSkillOutputExcept(output, home, projectPath, agentID string, disabled []string) []Skill {
	return resolveRemoteSkillOutput(output, home, projectPath, agentID, disabled, "")
}

func resolveRemoteSkillOutput(output, home, projectPath, agentID string, disabled []string, view skillView) []Skill {
	// Use the same explicit root priorities as local discovery, independent of
	// find output order. Only the deepest matching root owns a nested project.
	type remoteSkillRecord struct {
		dir   string
		name  string
		desc  string
		roots []skillScanRoot
	}
	// 与本地、WSL 扫描保持一致：技能目录内部不再下钻。远端 find 会递归列出
	// 所有 SKILL.md，这里先收集同一优先级下的技能目录，再丢掉落在其内部的记录，
	// 否则同一个技能会以子目录名多出一条（SSH 项目与本地项目列表不一致）。
	skillDirs := map[int]map[string]bool{}
	var records []remoteSkillRecord
	for _, block := range strings.Split(output, remoteSkillOutputMarker) {
		block = strings.TrimPrefix(block, "\n")
		if block == "" {
			continue
		}
		nl := strings.IndexByte(block, '\n')
		if nl < 0 {
			continue
		}
		filePath := strings.TrimSpace(block[:nl])
		content := block[nl+1:]
		if filePath == "" {
			continue
		}
		// 已禁用的插件不再提供技能。
		if pluginPathInAny(filePath, disabled) {
			continue
		}
		name, description := parseSkillFrontmatter(content)
		if name == "" {
			name = filepath.Base(filepath.Dir(filepath.ToSlash(filePath)))
		}
		if description == "" {
			description = name
		}
		dir := path.Dir(filePath)
		var roots []skillScanRoot
		for _, root := range skillRootsForRemotePath(filePath, home, projectPath) {
			if !view.includes(root, agentID) {
				continue
			}
			roots = append(roots, root)
			if skillDirs[root.priority] == nil {
				skillDirs[root.priority] = map[string]bool{}
			}
			skillDirs[root.priority][dir] = true
		}
		if len(roots) == 0 {
			continue
		}
		records = append(records, remoteSkillRecord{dir: dir, name: name, desc: description, roots: roots})
	}
	skills := []Skill{}
	index := map[string]int{} // agent:name → skills 下标
	priorities := map[string]int{}
	for _, record := range records {
		for _, root := range record.roots {
			if remoteSkillDirNested(record.dir, skillDirs[root.priority]) {
				continue
			}
			agent, source := root.agent, root.source
			key := agent + ":" + record.name
			skill := Skill{Name: record.name, Description: record.desc, Agent: agent, Env: "remote-linux", Source: source, Managed: false}
			if i, ok := index[key]; ok {
				if root.priority >= priorities[key] {
					skills[i] = skill
					priorities[key] = root.priority
				}
				continue
			}
			index[key] = len(skills)
			priorities[key] = root.priority
			skills = append(skills, skill)
		}
	}
	sort.Slice(skills, func(i, j int) bool {
		if skills[i].Agent != skills[j].Agent {
			return skills[i].Agent < skills[j].Agent
		}
		return skills[i].Name < skills[j].Name
	})
	return skills
}

// remoteSkillDirNested 判断 dir 是否位于同一优先级下另一个技能目录的内部。
func remoteSkillDirNested(dir string, skillDirs map[string]bool) bool {
	for ancestor := path.Dir(dir); ancestor != "/" && ancestor != "."; ancestor = path.Dir(ancestor) {
		if skillDirs[ancestor] {
			return true
		}
	}
	return false
}

// skillAgentForRemotePath 依据远端路径判断技能所属 CLI。
func skillAgentForRemotePath(filePath string) string {
	p := filepath.ToSlash(filePath)
	for _, dir := range skillDirectories {
		if strings.Contains(p, "/"+filepath.ToSlash(dir.user)+"/") || strings.Contains(p, "/"+filepath.ToSlash(dir.project)+"/") {
			return dir.agent
		}
	}
	for _, dir := range pluginDirectories {
		if strings.Contains(p, "/"+filepath.ToSlash(dir.root)+"/") {
			return dir.agent
		}
	}
	return skillAgentClaude
}

// skillSourceForRemotePath 依据远端路径判断技能来源（user/project/plugin）。
func skillSourceForRemotePath(filePath, home, projectPath string) string {
	if roots := skillRootsForRemotePath(filePath, home, projectPath); len(roots) > 0 {
		return roots[0].source
	}
	return skillSourceUser
}

func skillRootsForRemotePath(filePath, home, projectPath string) []skillScanRoot {
	p := filepath.ToSlash(filepath.Clean(filePath))
	var matches []skillScanRoot
	longest := 0
	for _, root := range skillRootsForPaths(home, projectPath, "remote-linux", "", "") {
		prefix := strings.TrimRight(filepath.ToSlash(root.absPath), "/") + "/"
		if !strings.HasPrefix(p, prefix) || len(prefix) < longest {
			continue
		}
		if len(prefix) > longest {
			matches = nil
			longest = len(prefix)
		}
		matches = append(matches, root)
	}
	return matches
}

// readFileBestEffort 读取文件，失败返回空串；用于不可靠的 SKILL.md 读取。
func readFileBestEffort(path string) string {
	content, _ := readSkillMetadata(path)
	return content
}

func readSkillMetadata(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errSkillScanIncomplete
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 128<<10))
	if err != nil {
		return "", err
	}
	return string(data), nil
}
