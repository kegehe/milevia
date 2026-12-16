package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const supervisionSnapshotPolicy = "source-manifest-v3"
const supervisionSnapshotFileLimit = 4 << 20
const supervisionSnapshotTotalLimit = 128 << 20
const supervisionSnapshotReadLimit = 512 << 20
const supervisionSnapshotEntryLimit = 10000

const supervisionRulesLimit = 256 << 10

// 超限失败必须指明出路：固定排除策略覆盖不到项目的运行时数据目录，
// 用户能做的只有把这些目录显式排除或移出项目。稳定前缀供错误本地化识别，
// 不能只靠“托管基线”四个字，否则哈希不匹配这类内部错误也会被原样透出。
const supervisionSnapshotLimitPrefix = "托管基线超限："
const supervisionSnapshotLimitHint = "请把运行时数据目录（如 storage、uploads）加入项目的托管忽略目录，或移出项目目录；远程目标需使用同版本的目标 helper"

// 忽略目录无法探测（权限等）时的稳定前缀：与“发现规则文件”分开，避免把 I/O
// 失败说成规则冲突。
const supervisionIgnoredProbePrefix = "忽略目录无法核对："

var errSupervisionSnapshotChanged = errors.New("采集期间工作区或项目规则发生变化")

type supervisionSnapshotEntry struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Target string `json:"target,omitempty"`
	Gap    string `json:"gap,omitempty"`
}

type supervisionSourceRule struct {
	Source  string `json:"source"`
	Scope   string `json:"scope"`
	SHA256  string `json:"sha256"`
	Content string `json:"content"`
}

type supervisionWorkspaceManifest struct {
	Policy   string `json:"policy"`
	TargetOS string `json:"targetOs,omitempty"`
	// 采集时目录的实际大小写语义。仅在与 TargetOS 的默认语义不同时记录（Windows
	// 上逐目录敏感、macOS/casefold 卷不敏感），计划与编辑校验据此折叠大小写，
	// 不再只按 TargetOS 推断。
	CaseInsensitive   *bool                      `json:"caseInsensitive,omitempty"`
	Directory         string                     `json:"directory"`
	DirectoryIdentity string                     `json:"directoryIdentity"`
	Ignored           []string                   `json:"ignored,omitempty"`
	Entries           []supervisionSnapshotEntry `json:"entries"`
}

type supervisionCollectedContext struct {
	RevisionID             string
	Manifest               supervisionWorkspaceManifest
	Rules                  []supervisionSourceRule
	RulesHash              string
	Blobs                  map[string][]byte
	TargetTextReplacements bool
}

func supervisionSHA256(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// 不沿用 shadow Git 的忽略清单：被 gitignore 忽略的源文件仍须纳入。
// 排除项在清单中保留，计划不能把其中的路径当作已覆盖输入。
func supervisionSnapshotExclusion(name string, directory bool) string {
	base := strings.ToLower(path.Base(name))
	if directory {
		switch base {
		case ".git", ".svn", "node_modules", ".venv", "venv", "__pycache__", ".cache", ".next", "dist", "build", "target", "coverage", ".ssh", ".aws", ".azure":
			return "excluded_directory"
		}
	}
	if base == ".env" || strings.HasPrefix(base, ".env.") || base == ".npmrc" || base == ".pypirc" || base == ".netrc" || base == "id_rsa" || base == "id_ed25519" || base == "auth.json" || strings.Contains(base, "credentials") || strings.HasPrefix(base, "secrets.") {
		return "sensitive_path"
	}
	switch path.Ext(base) {
	case ".pem", ".key", ".pfx", ".p12":
		return "sensitive_path"
	}
	return ""
}

// 构建/测试可重建产物不参与源码版本；依赖目录仍由验证环境指纹另行核对。
// 排除策略固定在 manifest policy 中，不能由 Agent 自定义以隐藏源码变化。
func supervisionGeneratedPath(name string, directory bool) bool {
	base := strings.ToLower(path.Base(name))
	if directory {
		switch base {
		case "__pycache__", ".cache", ".tmp", ".pytest_cache", ".ruff_cache", ".mypy_cache", ".next", "dist", "build", "target", "coverage", "test-results", "playwright-report":
			return true
		}
	}
	// SQLite 的 -wal/-shm/-journal 旁路文件随运行中的数据库持续变化，不是稳定输入：
	// 留着它们会让双次采集在数据库运行时必然不一致。
	return strings.HasSuffix(base, ".tsbuildinfo") || strings.HasSuffix(base, ".pyc") || base == ".coverage" ||
		strings.HasSuffix(base, "-wal") || strings.HasSuffix(base, "-shm") || strings.HasSuffix(base, "-journal")
}

// supervisionOverBudgetPaths 返回基线采集时因自身超出预算而被自动排除的目录。
func supervisionOverBudgetPaths(manifest supervisionWorkspaceManifest) []string {
	out := []string{}
	for _, entry := range manifest.Entries {
		if entry.Gap == "over_budget_directory" {
			out = append(out, entry.Path)
		}
	}
	return out
}

// supervisionAppendDirectoryRules 读取目录直接子级中的项目规则文件并加入规则。
// 忽略目录与自动排除的目录都不进入基线，但直接子级的规则是授权输入，不能悄悄
// 丢掉（两种排除用同一套语义）。按固定文件名探测，与目录有多少项无关；遍历时
// 已经读到的规则不重复。更深层的规则不在保证范围内。
func supervisionAppendDirectoryRules(root *os.Root, name string, caseInsensitive bool, out *supervisionCollectedContext) error {
	for index, base := range []string{"agents", "claude"} {
		candidates := supervisionRuleNameVariants
		if caseInsensitive {
			candidates = supervisionRuleCanonicalNames[index : index+1]
		}
		for _, candidate := range candidates {
			if !strings.EqualFold(candidate, base+".md") {
				continue
			}
			rulePath := path.Join(name, candidate)
			known := false
			for _, rule := range out.Rules {
				if rule.Source == rulePath || (caseInsensitive && strings.EqualFold(rule.Source, rulePath)) {
					known = true
				}
			}
			if known {
				break
			}
			info, err := root.Lstat(filepath.FromSlash(rulePath))
			if err != nil {
				if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
					continue
				}
				return fmt.Errorf("%s%s 下的项目规则文件无法读取（目录权限不足或不可访问）", supervisionIgnoredProbePrefix, name)
			}
			if !info.Mode().IsRegular() || info.Size() > supervisionRulesLimit {
				return errors.New("项目规则无法安全读取或超限，不能静默忽略")
			}
			file, err := root.Open(filepath.FromSlash(rulePath))
			if err != nil {
				return fmt.Errorf("%s%s 下的项目规则文件无法读取（目录权限不足或不可访问）", supervisionIgnoredProbePrefix, name)
			}
			data, readErr := io.ReadAll(io.LimitReader(file, supervisionRulesLimit+1))
			file.Close()
			if readErr != nil || len(data) > supervisionRulesLimit || int64(len(data)) != info.Size() {
				return errSupervisionSnapshotChanged
			}
			if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 || codexAPIKeyPattern.Match(data) || codexBearerPattern.Match(data) || bytes.Contains(data, []byte("PRIVATE KEY-----")) {
				return errors.New("项目规则存在无法保留的内容，不能静默忽略")
			}
			out.Rules = append(out.Rules, supervisionSourceRule{Source: rulePath, Scope: name, SHA256: supervisionSHA256(data), Content: string(data)})
			break
		}
	}
	return nil
}

func supervisionIsRule(name string) bool {
	base := path.Base(name)
	return strings.EqualFold(base, "AGENTS.md") || strings.EqualFold(base, "CLAUDE.md")
}

// supervisionRuleCanonicalNames 是大小写不敏感文件系统上只需探测的两个名字（任何
// 大小写都命中同一个文件）。
var supervisionRuleCanonicalNames = []string{"AGENTS.md", "CLAUDE.md"}

// supervisionRuleNameVariants 按 supervisionIsRule 的 EqualFold 语义枚举规则文件
// 名的全部等价写法：每个字母位取 unicode.SimpleFold 折叠轨道上的全部字符（大小写
// 以及 ſ、K 这类与 ASCII 字母互相折叠的非 ASCII 字符），后缀取 .md 的四种大小写。
// 轨道直接向标准库取，EqualFold 认定为规则的名字就一定在变体里。只枚举字母与后缀
// 字母：把 '.' 之类的其它位也翻转会得到含控制字符的非法文件名。
var supervisionRuleNameVariants = func() []string {
	out := []string{}
	for _, base := range []string{"agents", "claude"} {
		orbits := make([][]rune, 0, len(base))
		for _, letter := range base {
			orbit := []rune{letter}
			for next := unicode.SimpleFold(letter); next != letter; next = unicode.SimpleFold(next) {
				orbit = append(orbit, next)
			}
			orbits = append(orbits, orbit)
		}
		indexes := make([]int, len(orbits))
		for {
			name := make([]rune, 0, len(base)+3)
			for position, orbit := range orbits {
				name = append(name, orbit[indexes[position]])
			}
			for _, suffix := range []string{".md", ".MD", ".Md", ".mD"} {
				out = append(out, string(name)+suffix)
			}
			position := len(orbits) - 1
			for ; position >= 0; position-- {
				indexes[position]++
				if indexes[position] < len(orbits[position]) {
					break
				}
				indexes[position] = 0
			}
			if position < 0 {
				break
			}
		}
	}
	return out
}()

// 预判只读元数据，但元数据也有成本：一棵“每个子目录都刚好不超预算、合计却很大”
// 的树会让预判无休止地统计下去。超过这个总量后不再预判，由遍历时的运行计数
// （读正文、超出即回滚）决定——那是旧的、已验证的行为。变量只为让测试能把预判
// 整体关掉来验证这条退路。
var supervisionMeasureProbeLimit = 16 * supervisionSnapshotEntryLimit

// supervisionDirectoryMeasure 是一个目录在排除超预算子目录之后、仍要进入清单的
// 条目数与正文字节数。known 为 false 表示预判没有完成，不能据此下结论。
type supervisionDirectoryMeasure struct {
	entries int
	bytes   int
	known   bool
}

func (m supervisionDirectoryMeasure) over(budget int) bool {
	return m.entries > budget || m.bytes > supervisionSnapshotTotalLimit
}

// supervisionMeasureWorkspace 在读取任何正文之前，用 Lstat 元数据自底向上统计每个
// 目录的清单规模。超预算的目录本来就不可能被覆盖，先判定再记成缺口，比“先读
// 到预算上限再回滚”省，也避免“为了判定而读取”把采集成本放大。
//
// 判定按“排除超预算子目录之后还剩多少”计算，而不是整棵子树的原始规模：只有自己
// 剩下的内容仍然超出预算的目录才被排除，含多个超预算子目录的父目录与其中的真实
// 源码不会被连带丢掉。计数规则与正式遍历一致：忽略、生成产物不占条目；符号链接、
// 特殊文件、固定排除目录、应用数据目录、粘性目录与超大文件各占一个条目且不计
// 正文；单个目录的统计在超出预算时立即停止（剩余只会让它更大）。
func supervisionMeasureWorkspace(ctx context.Context, root *os.Root, admission WorkspaceAdmission, storage string, ignores, sticky []string, caseInsensitive bool, rootBudget int) (map[string]supervisionDirectoryMeasure, error) {
	measures := map[string]supervisionDirectoryMeasure{}
	stats := 0
	var measure func(dir string, budget int) (supervisionDirectoryMeasure, error)
	measure = func(dir string, budget int) (m supervisionDirectoryMeasure, err error) {
		if err := ctx.Err(); err != nil {
			return m, err
		}
		if stats > supervisionMeasureProbeLimit {
			return m, nil // 预判预算耗尽：交回遍历时的运行计数。
		}
		m.known, m.entries = true, 1
		byteLimit := supervisionSnapshotTotalLimit
		if dir == "." {
			byteLimit = supervisionSnapshotReadLimit
		}
		over := func() bool { return m.entries > budget || m.bytes > byteLimit }
		file, err := root.Open(filepath.FromSlash(dir))
		if err != nil {
			return m, err
		}
		defer file.Close()
		finish := func() (supervisionDirectoryMeasure, error) {
			measures[dir] = m
			return m, nil
		}
		for {
			batch, readErr := file.ReadDir(1024)
			for _, item := range batch {
				name := path.Join(dir, item.Name())
				if supervisionSnapshotIgnored(name, ignores, caseInsensitive) || supervisionGeneratedPath(name, item.IsDir()) {
					continue
				}
				stats++
				info, err := root.Lstat(filepath.FromSlash(name))
				if err != nil {
					return m, err
				}
				m.entries++
				if over() {
					return finish()
				}
				if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
					continue
				}
				absolute := filepath.Join(admission.CanonicalPath, filepath.FromSlash(name))
				withinStorage := absolute == storage || isPathWithin(storage, absolute)
				if !info.IsDir() {
					// 遍历时被排除的普通文件（敏感路径、应用数据目录）不读正文，只占一个条目。
					if supervisionSnapshotExclusion(name, false) == "" && !withinStorage && info.Size() <= supervisionSnapshotFileLimit {
						m.bytes += int(info.Size())
						if over() {
							return finish()
						}
					}
					continue
				}
				if supervisionSnapshotIgnored(name, sticky, caseInsensitive) || supervisionSnapshotExclusion(name, true) != "" || withinStorage {
					continue // 遍历时只占一个缺口条目。
				}
				child, err := measure(name, supervisionSnapshotEntryLimit)
				if err != nil {
					return m, err
				}
				if child.known && !child.over(supervisionSnapshotEntryLimit) {
					m.entries += child.entries - 1
					m.bytes += child.bytes
				}
				// 子目录预判未完成时，已统计的部分仍是下界：已经超预算就可以定论，
				// 否则本目录也不能定论，交回遍历时的运行计数。
				if over() || !child.known {
					m.known = child.known
					return finish()
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				return m, readErr
			}
		}
		return finish()
	}
	if _, err := measure(".", rootBudget); err != nil {
		return nil, err
	}
	return measures, nil
}

// collectSupervisionWorkspace 的双重完整采集比较内容与行为元数据，不用 mtime 证明内容相同。
// ignores 是项目级托管忽略目录；它进入清单（而不只是跳过），因此改变忽略配置本身
// 也会改变版本指纹。
func collectSupervisionWorkspace(ctx context.Context, admission WorkspaceAdmission, storageRoot string, ignores ...string) (supervisionCollectedContext, error) {
	return collectSupervisionWorkspaceSticky(ctx, admission, storageRoot, ignores, nil)
}

// collectSupervisionWorkspaceSticky 的 sticky 是已接受基线里因超出预算而被排除的
// 目录：同一会话后续采集沿用，避免目录规模在阈值附近波动时反复产生漂移。第二趟
// 扫描沿用第一趟的判定结果，避免目录在两趟之间跨过阈值造成“采集期间发生变化”。
func collectSupervisionWorkspaceSticky(ctx context.Context, admission WorkspaceAdmission, storageRoot string, ignores, sticky []string) (supervisionCollectedContext, error) {
	return collectSupervisionWorkspaceMode(ctx, admission, storageRoot, ignores, sticky, true)
}

func collectSupervisionWorkspaceMode(ctx context.Context, admission WorkspaceAdmission, storageRoot string, ignores, sticky []string, retainBlobs bool) (supervisionCollectedContext, error) {
	normalized, err := normalizeSupervisionIgnores(ignores)
	if err != nil {
		return supervisionCollectedContext{}, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		first, err := scanSupervisionWorkspace(ctx, admission, storageRoot, normalized, sticky, false)
		if err != nil {
			return first, err
		}
		second, err := scanSupervisionWorkspace(ctx, admission, storageRoot, normalized, normalizeSupervisionSticky(append(append([]string{}, sticky...), supervisionOverBudgetPaths(first.Manifest)...)), retainBlobs)
		if err != nil {
			return second, err
		}
		if first.RevisionID == second.RevisionID && first.RulesHash == second.RulesHash {
			return second, nil
		}
	}
	return supervisionCollectedContext{}, errSupervisionSnapshotChanged
}

// The first pass computes the same manifest and rules without retaining file bodies.
func scanSupervisionWorkspace(ctx context.Context, admission WorkspaceAdmission, storageRoot string, ignores, sticky []string, retainBlobs bool) (supervisionCollectedContext, error) {
	out := supervisionCollectedContext{Manifest: supervisionWorkspaceManifest{Policy: supervisionSnapshotPolicy, TargetOS: runtime.GOOS, Directory: admission.CanonicalPath, DirectoryIdentity: admission.DirectoryIdentity, Ignored: ignores, Entries: []supervisionSnapshotEntry{}}, Rules: []supervisionSourceRule{}, Blobs: map[string][]byte{}}
	if err := verifyWorkspaceAdmissionPath(admission); err != nil {
		return out, err
	}
	root, err := os.OpenRoot(admission.OriginalPath)
	if err != nil {
		return out, err
	}
	defer root.Close()
	storage, err := filepath.Abs(storageRoot)
	if err != nil {
		return out, err
	}
	// 应用数据目录不允许成为被采集项目本身，避免把数据库/凭据或快照再次复制。
	storage, err = canonicalWorkspacePath(storage)
	if err != nil {
		return out, err
	}
	if storage == admission.CanonicalPath || isPathWithin(storage, admission.CanonicalPath) {
		return out, errors.New("项目目录位于应用数据目录内，无法建立隔离的托管基线")
	}
	// 忽略匹配的大小写按目录实际语义，而不是主机 OS（macOS 默认卷、Linux casefold
	// 与 Windows 逐目录敏感都不跟随 runtime.GOOS）。
	caseInsensitive := supervisionPathCaseInsensitive(admission.CanonicalPath)
	if defaultInsensitive := runtime.GOOS == "windows"; caseInsensitive != defaultInsensitive {
		out.Manifest.CaseInsensitive = &caseInsensitive
	}
	// 根目录的清单名额要为显式忽略的缺口条目留出来；单个目录是否超预算只看自身的
	// 10000 项，不因用户多声明了一条忽略而改变。
	rootBudget := supervisionSnapshotEntryLimit - len(ignores)
	measures, err := supervisionMeasureWorkspace(ctx, root, admission, storage, ignores, sticky, caseInsensitive, rootBudget)
	if err != nil {
		return out, err
	}
	// 项目本身超出预算：不能把整个项目记成缺口，直接如实失败，且不需要先读任何正文。
	if m := measures["."]; m.known && (m.entries > rootBudget || m.bytes > supervisionSnapshotReadLimit) {
		if m.bytes > supervisionSnapshotReadLimit {
			return out, fmt.Errorf("%s预计读取超过 %d MiB；%s", supervisionSnapshotLimitPrefix, supervisionSnapshotReadLimit>>20, supervisionSnapshotLimitHint)
		}
		return out, fmt.Errorf("%s清单超过 %d 个文件/目录项；%s", supervisionSnapshotLimitPrefix, rootBudget, supervisionSnapshotLimitHint)
	}
	// 已粘性排除但已不存在的目录，仍要在原来的位置留下缺口条目（见 stickyChildren）。
	sticky = normalizeSupervisionSticky(sticky) // 去重并排序：重复项会让同一目录被补记两次。
	stickyChildren := map[string][]string{}
	for _, name := range sticky {
		parent := path.Dir(name)
		stickyChildren[parent] = append(stickyChildren[parent], path.Base(name))
	}
	var total, files, scopedRead, actualRead int
	// exclude 把目录记为缺口并读取其直接子级的项目规则。
	exclude := func(name string) (bool, error) {
		if err := supervisionAppendDirectoryRules(root, name, caseInsensitive, &out); err != nil {
			return false, err
		}
		out.Manifest.Entries = append(out.Manifest.Entries, supervisionSnapshotEntry{Path: name, Kind: "excluded", Gap: "over_budget_directory"})
		return true, nil
	}
	// walk 返回 (excluded, err)：excluded 表示该目录自身超出基线预算，已记为
	// over_budget_directory 缺口，父目录继续处理其余子项。
	var walk func(string) (bool, error)
	walk = func(name string) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		info, err := root.Lstat(filepath.FromSlash(name))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if supervisionSnapshotIgnored(name, ignores, caseInsensitive) || supervisionGeneratedPath(name, true) {
					// 已被忽略或属于生成产物的路径按配置/策略处理，与它是否存在无关；
					// 它只会作为已删除的粘性子项出现在这里。
					return false, nil
				}
				if supervisionSnapshotIgnored(name, sticky, caseInsensitive) {
					// 基线里被自动排除的目录已被删除：保留缺口条目，运行时数据目录的
					// 清理不应让同一会话产生漂移。
					out.Manifest.Entries = append(out.Manifest.Entries, supervisionSnapshotEntry{Path: name, Kind: "excluded", Gap: "over_budget_directory"})
					return false, nil
				}
			}
			return false, err // 不把无法枚举的树当作空树。
		}
		entry := supervisionSnapshotEntry{Path: name, Mode: uint32(info.Mode().Perm())}
		if supervisionIsRule(name) && (!info.Mode().IsRegular() || info.Size() > supervisionRulesLimit) {
			return false, errors.New("项目规则无法安全读取或超限，不能静默忽略")
		}
		// 忽略先于生成产物判断：用户显式声明的目录必须在清单里留下缺口，
		// 即使它同时是 dist/build 这类固定生成目录。
		if supervisionSnapshotIgnored(name, ignores, caseInsensitive) {
			if supervisionIsRule(name) {
				return false, errors.New("项目规则文件不能加入托管忽略目录")
			}
			if info.IsDir() {
				if err := supervisionAppendDirectoryRules(root, name, caseInsensitive, &out); err != nil {
					return false, err
				}
			}
			return false, nil // 缺口条目在采集结束后按配置统一追加，与目录是否存在、权限位无关。
		}
		if supervisionGeneratedPath(name, info.IsDir()) {
			return false, nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			entry.Kind, entry.Gap = "symlink", "link_input_not_resolved"
			entry.Target, err = root.Readlink(filepath.FromSlash(name))
			if err != nil {
				return false, err
			}
			out.Manifest.Entries = append(out.Manifest.Entries, entry)
			return false, nil // 不读取链接目标，尤其不能读取项目外文件。
		}
		if name != "." {
			absolute := filepath.Join(admission.CanonicalPath, filepath.FromSlash(name))
			if absolute == storage || isPathWithin(storage, absolute) {
				entry.Kind, entry.Gap = "excluded", "application_storage"
			} else if exclusion := supervisionSnapshotExclusion(name, info.IsDir()); exclusion != "" {
				entry.Kind, entry.Gap = "excluded", exclusion
			}
			if entry.Kind == "excluded" {
				out.Manifest.Entries = append(out.Manifest.Entries, entry)
				return false, nil
			}
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			entry.Kind, entry.Gap = "unsupported", "special_file"
			out.Manifest.Entries = append(out.Manifest.Entries, entry)
			return false, nil
		}
		if info.Mode().IsRegular() && info.Size() > supervisionSnapshotFileLimit {
			entry.Kind, entry.Size, entry.Gap = "file", info.Size(), "file_size_limit"
			out.Manifest.Entries = append(out.Manifest.Entries, entry)
			return false, nil
		}
		file, err := root.Open(filepath.FromSlash(name))
		if err != nil {
			return false, err
		}
		defer file.Close()
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) || opened.Mode() != info.Mode() {
			return false, errSupervisionSnapshotChanged
		}
		if info.IsDir() {
			entry.Kind = "directory"
			if name != "." {
				// 先按元数据判定是否超出预算（不读正文）；已接受基线里被排除的目录沿用。
				// 预判未覆盖的目录（预判预算耗尽）继续由下面的运行计数判定。
				if supervisionSnapshotIgnored(name, sticky, caseInsensitive) {
					return exclude(name)
				}
				if m, measured := measures[name]; measured && m.known && m.over(supervisionSnapshotEntryLimit) {
					return exclude(name)
				}
			}
			startEntries, startRules := len(out.Manifest.Entries), len(out.Rules)
			startTotal, startFiles, startRead := total, files, scopedRead
			out.Manifest.Entries = append(out.Manifest.Entries, entry)
			budget := supervisionSnapshotEntryLimit
			if name == "." {
				budget = rootBudget
			}
			// producing 只数会真正进入清单的子项：忽略与生成产物不占条目。必须与预判
			// 的计数一致，否则刚好卡在预算内的目录会被误判为超预算。生成产物连名字都
			// 不记（遍历它没有任何效果），并在超出预算时立即停止读取：子项名单不能
			// 随目录规模无限增长。
			var children []string
			producing, overBudget, reason := 0, false, "entries"
			for {
				batch, readErr := file.ReadDir(256)
				for _, item := range batch {
					child := path.Join(name, item.Name())
					ignored := supervisionSnapshotIgnored(child, ignores, caseInsensitive)
					if !ignored && supervisionGeneratedPath(child, item.IsDir()) {
						continue
					}
					children = append(children, item.Name())
					if !ignored {
						producing++
					}
					if len(out.Manifest.Entries)-startEntries+producing > budget {
						overBudget, reason = true, "entries"
						break
					}
				}
				if overBudget || errors.Is(readErr, io.EOF) {
					break
				}
				if readErr != nil {
					return false, readErr
				}
			}
			if extra := stickyChildren[name]; len(extra) > 0 {
				present := make(map[string]bool, len(children))
				for _, child := range children {
					present[supervisionPathKey(out.Manifest, child)] = true
				}
				for _, child := range extra {
					if !present[supervisionPathKey(out.Manifest, child)] {
						children = append(children, child) // 已删除的粘性目录：按原位置补记缺口。
						// 与读取到的子项同一判据：被忽略或属于生成产物的路径不占条目。
						childPath := path.Join(name, child)
						if !supervisionSnapshotIgnored(childPath, ignores, caseInsensitive) && !supervisionGeneratedPath(childPath, true) {
							producing++
						}
					}
				}
			}
			if !overBudget && len(out.Manifest.Entries)-startEntries+producing > budget {
				overBudget = true
			}
			sort.Strings(children)
			// 预判之后目录仍可能增长；读取过程中继续核对，超出即回滚。
			for _, child := range children {
				if overBudget {
					break
				}
				excluded, err := walk(path.Join(name, child))
				if err != nil {
					return false, err
				}
				switch {
				case total-startTotal > supervisionSnapshotTotalLimit:
					overBudget, reason = true, "bytes"
				case name != "." && scopedRead-startRead > supervisionSnapshotTotalLimit:
					overBudget, reason = true, "bytes"
				case len(out.Manifest.Entries)-startEntries > budget:
					overBudget, reason = true, "entries"
				}
				if excluded {
					continue // 子目录已记为缺口，不计入本目录的内容。
				}
			}
			if !overBudget {
				return false, nil
			}
			if name == "." {
				// 项目本身超出预算：不能把整个项目记成缺口，只能如实失败。
				if reason == "bytes" {
					return false, fmt.Errorf("%s保留正文累计超过 %d MiB（已读取 %d 个文件）%s；%s", supervisionSnapshotLimitPrefix, supervisionSnapshotTotalLimit>>20, files, supervisionLargestSnapshotDirectories(out.Manifest.Entries), supervisionSnapshotLimitHint)
				}
				return false, fmt.Errorf("%s清单超过 %d 个文件/目录项；%s", supervisionSnapshotLimitPrefix, budget, supervisionSnapshotLimitHint)
			}
			dropped := out.Manifest.Entries[startEntries:]
			out.Manifest.Entries = out.Manifest.Entries[:startEntries]
			// 子树里读到的规则同样要回滚：第二趟扫描会把本目录当作粘性缺口直接排除，
			// 只补它直接子级的规则；留着这些规则会让两趟的规则指纹不同。
			out.Rules = out.Rules[:startRules]
			total, files, scopedRead = startTotal, startFiles, startRead
			if len(dropped) > 0 {
				kept := map[string]bool{}
				for _, keptEntry := range out.Manifest.Entries {
					if keptEntry.Kind == "file" && keptEntry.Gap == "" {
						kept[keptEntry.SHA256] = true
					}
				}
				for _, item := range dropped {
					if item.Kind == "file" && item.Gap == "" && !kept[item.SHA256] {
						delete(out.Blobs, item.SHA256)
					}
				}
			}
			return exclude(name)
		}
		if actualRead+int(info.Size()) > supervisionSnapshotReadLimit {
			return false, fmt.Errorf("%s已读取 %d MiB，无法继续采集 %q；%s", supervisionSnapshotLimitPrefix, actualRead>>20, name, supervisionSnapshotLimitHint)
		}
		data, err := io.ReadAll(io.LimitReader(file, supervisionSnapshotFileLimit+1))
		if err != nil {
			return false, err
		}
		if len(data) > supervisionSnapshotFileLimit || int64(len(data)) != info.Size() {
			return false, errSupervisionSnapshotChanged
		}
		actualRead += len(data)
		scopedRead += len(data)
		files++
		entry.Kind, entry.Size, entry.SHA256 = "file", int64(len(data)), supervisionSHA256(data)
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			entry.Gap = "binary_content_not_retained"
		} else if codexAPIKeyPattern.Match(data) || codexBearerPattern.Match(data) || bytes.Contains(data, []byte("PRIVATE KEY-----")) {
			entry.Gap = "sensitive_content_not_retained"
		} else {
			total += len(data)
			if retainBlobs {
				out.Blobs[entry.SHA256] = data
			}
			if supervisionIsRule(name) {
				out.Rules = append(out.Rules, supervisionSourceRule{Source: name, Scope: path.Dir(name), SHA256: entry.SHA256, Content: string(data)})
			}
		}
		out.Manifest.Entries = append(out.Manifest.Entries, entry)
		if supervisionIsRule(name) && entry.Gap != "" {
			return false, errors.New("项目规则存在无法保留的内容，不能静默忽略")
		}
		return false, nil
	}
	if _, err := walk("."); err != nil {
		return out, err
	}
	// 忽略路径的缺口条目按配置生成（固定 Mode，不依赖目录是否存在或权限位），
	// 因此运行时数据目录的懒创建与权限变化不会造成“目录漂移”。
	for _, ignored := range ignores {
		out.Manifest.Entries = append(out.Manifest.Entries, supervisionSnapshotEntry{Path: ignored, Kind: "excluded", Gap: "project_ignored"})
	}
	// 遍历没有走到、且已不存在的粘性目录（祖先被删除或不再展开）在这里补记缺口；
	// 条目顺序与原基线不同时会如实产生漂移，而不是悄悄换一种顺序。
	if len(sticky) > 0 {
		excluded := []string{}
		for _, entry := range out.Manifest.Entries {
			if entry.Kind == "excluded" {
				excluded = append(excluded, entry.Path)
			}
		}
		for _, name := range sticky {
			if supervisionSnapshotIgnored(name, excluded, caseInsensitive) {
				continue // 已记录，或被已排除的祖先覆盖。
			}
			covered := false
			for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
				if supervisionSnapshotIgnored(parent, ignores, caseInsensitive) || supervisionSnapshotIgnored(parent, sticky, caseInsensitive) || supervisionGeneratedPath(parent, true) || supervisionSnapshotExclusion(parent, true) != "" {
					covered = true // 祖先本就不展开，基线里也没有它的条目。
					break
				}
			}
			if covered {
				continue
			}
			if _, err := root.Lstat(filepath.FromSlash(name)); err == nil || !errors.Is(err, os.ErrNotExist) {
				continue // 仍存在：遍历时已按实际类型处理。
			}
			out.Manifest.Entries = append(out.Manifest.Entries, supervisionSnapshotEntry{Path: name, Kind: "excluded", Gap: "over_budget_directory"})
			excluded = append(excluded, name)
		}
	}
	// 忽略配置的缺口条目在遍历时已由 rootBudget 预留名额；这里核对含它们与补记的
	// 粘性条目在内的总名额，不能再扣一次。
	if len(out.Manifest.Entries) > supervisionSnapshotEntryLimit {
		return out, fmt.Errorf("%s清单超过 %d 个文件/目录项；%s", supervisionSnapshotLimitPrefix, supervisionSnapshotEntryLimit, supervisionSnapshotLimitHint)
	}
	// 回滚掉的子树不再被清单引用，其正文不能留在内容表里冒充已覆盖输入。
	referenced := map[string]bool{}
	for _, entry := range out.Manifest.Entries {
		if entry.Kind == "file" && entry.Gap == "" {
			referenced[entry.SHA256] = true
		}
	}
	for hash := range out.Blobs {
		if !referenced[hash] {
			delete(out.Blobs, hash)
		}
	}
	// 项目外祖先规则只作为显式规则来源读取，不扫描祖先目录的其他内容。
	var ancestors []string
	for parent := filepath.Dir(admission.CanonicalPath); ; parent = filepath.Dir(parent) {
		ancestors = append(ancestors, parent)
		if filepath.Dir(parent) == parent {
			break
		}
	}
	var inherited []supervisionSourceRule
	for i := len(ancestors) - 1; i >= 0; i-- {
		parentRoot, err := os.OpenRoot(ancestors[i])
		if err != nil {
			return out, err
		}
		for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
			rule, err := readSupervisionAncestorRule(ctx, parentRoot, ancestors[i], name)
			if err != nil {
				parentRoot.Close()
				return out, err
			}
			if rule != nil {
				inherited = append(inherited, *rule)
			}
		}
		parentRoot.Close()
	}
	out.Rules = append(inherited, out.Rules...)
	rulesJSON, _ := json.Marshal(out.Rules)
	if len(rulesJSON) > supervisionRulesLimit {
		return out, errors.New("项目规则超过 256 KiB")
	}
	if err := verifyWorkspaceAdmissionPath(admission); err != nil {
		return out, err
	}
	manifestJSON, _ := json.Marshal(out.Manifest)
	out.RevisionID, out.RulesHash = supervisionSHA256(manifestJSON), supervisionSHA256(rulesJSON)
	return out, nil
}

func supervisionLargestSnapshotDirectories(entries []supervisionSnapshotEntry) string {
	byDirectory := make(map[string]int64)
	for _, entry := range entries {
		directory, _, nested := strings.Cut(entry.Path, "/")
		if nested && entry.Kind == "file" && entry.Gap == "" {
			byDirectory[directory] += entry.Size
		}
	}
	directories := make([]string, 0, len(byDirectory))
	for directory := range byDirectory {
		directories = append(directories, directory)
	}
	sort.Slice(directories, func(i, j int) bool {
		a, b := directories[i], directories[j]
		if byDirectory[a] == byDirectory[b] {
			return a < b
		}
		return byDirectory[a] > byDirectory[b]
	})
	details := []string{}
	for _, directory := range directories[:min(3, len(directories))] {
		details = append(details, fmt.Sprintf("%s %.1f MiB", directory, float64(byDirectory[directory])/(1<<20)))
	}
	if len(details) == 0 {
		return ""
	}
	return "，占用最多的已扫描目录为 " + strings.Join(details, "、")
}

func readSupervisionAncestorRule(ctx context.Context, root *os.Root, directory, name string) (*supervisionSourceRule, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > supervisionRulesLimit {
		return nil, errors.New("祖先项目规则无法安全读取或超限")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errSupervisionSnapshotChanged
	}
	data, err := io.ReadAll(io.LimitReader(file, supervisionRulesLimit+1))
	if err != nil || len(data) > supervisionRulesLimit || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 || redactAgentText(string(data)) != string(data) {
		return nil, errors.New("祖先项目规则包含不可保留内容或超限")
	}
	return &supervisionSourceRule{Source: filepath.Join(directory, name), Scope: ".", SHA256: supervisionSHA256(data), Content: string(data)}, nil
}
