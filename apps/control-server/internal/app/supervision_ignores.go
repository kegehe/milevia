package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// 运行时数据目录（storage、uploads、缩略图缓存等）不属于源码输入，可能比整个
// 仓库大几个数量级。固定排除策略无法预知项目把这些目录叫什么；让用户按项目
// 显式声明，并由服务端冻结进清单，是唯一不靠猜也不允许 Agent 自行隐藏源码的
// 做法。被忽略的路径在清单中保留为 project_ignored 缺口：计划不能声称已覆盖
// 或修改这些路径，改动也不进入代码差异与验收证据。
const (
	supervisionIgnoreLimit     = 64
	supervisionIgnorePathLimit = 200
)

// 保存校验的拒绝原因共用稳定前缀：本地化据此原样展示，不让自解释的中文原因
// 被无关的兜底句盖住，也不依赖具体措辞。
const supervisionIgnoreRejectPrefix = "托管忽略目录配置无效："

func migrateSupervisionProjectIgnores(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `create table if not exists supervision_project_ignores (
		project_id text primary key references projects(id) on delete cascade,
		paths text not null default '[]',
		updated_at datetime not null
	)`)
	return err
}

// normalizeSupervisionIgnores 校验并规范化用户声明的相对路径。
// 反斜杠按 Windows 习惯转成正斜杠；去重按字面值，大小写交给目标环境的
// 路径语义决定（Windows 控制器也可能服务 Linux 目标）。
func normalizeSupervisionIgnores(values []string) ([]string, error) {
	return normalizeSupervisionIgnoreValues(values, nil)
}

// normalizeSupervisionIgnoreValues 的 legacy 非空时，把库里已有的非法项在本
// 次保存中静默清理：收紧校验后遗留的旧数据不能把人锁死在“每项都非法、删哪项
// 都整体 400”的状态。
func normalizeSupervisionIgnoreValues(values []string, legacy map[string]bool) ([]string, error) {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, raw := range values {
		value := normalizeSupervisionIgnoreValue(raw)
		if value == "" {
			continue
		}
		if err := validateSupervisionIgnorePath(value); err != nil {
			if legacy != nil && legacy[strings.TrimSpace(raw)] {
				continue
			}
			return nil, err
		}
		// 去重必须与大小写无关的“路径等价”分开：Windows 控制器可能服务 Linux
		// 目标，Storage/ 与 storage/ 在目标上是两个目录，不能按控制器 OS 合并。
		if seen[value] {
			continue
		}
		if len(out) >= supervisionIgnoreLimit {
			return nil, fmt.Errorf("%s最多 %d 项", supervisionIgnoreRejectPrefix, supervisionIgnoreLimit)
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out, nil
}

func normalizeSupervisionIgnoreValue(raw string) string {
	value := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	value = strings.TrimPrefix(value, "./")
	return strings.TrimSuffix(value, "/")
}

func validateSupervisionIgnorePath(value string) error {
	if len(value) > supervisionIgnorePathLimit {
		return fmt.Errorf("%s路径最长 %d 字节（当前 %d 字节）", supervisionIgnoreRejectPrefix, supervisionIgnorePathLimit, len(value))
	}
	if !validSupervisionIgnorePath(value) {
		return fmt.Errorf("%s必须是项目内的相对路径：%s", supervisionIgnoreRejectPrefix, value)
	}
	if supervisionIsRule(value) {
		return errors.New(supervisionIgnoreRejectPrefix + "不能忽略项目规则文件")
	}
	// 依赖目录由验证环境指纹另行核对；忽略它会让依赖被替换后旧证据仍然有效。
	for _, segment := range strings.Split(value, "/") {
		if supervisionDependencySegment(segment) {
			return errors.New(supervisionIgnoreRejectPrefix + "依赖目录（node_modules、.venv、venv、vendor）不能忽略")
		}
	}
	// 依赖锁定文件与敏感运行配置本来就排除在基线正文之外、只参与环境指纹；忽略
	// 它们只会让依赖或配置被替换后旧证据仍然有效。
	if supervisionEnvironmentHashedFile(value) {
		return errors.New(supervisionIgnoreRejectPrefix + "依赖锁定文件与环境配置文件（如 go.sum、package-lock.json、.env）由验证环境核对，不能忽略")
	}
	return nil
}

// supervisionLockFileNames 是验证环境指纹必定读取的依赖锁定文件。
var supervisionLockFileNames = []string{"package-lock.json", "pnpm-lock.yaml", "yarn.lock", "go.sum", "Cargo.lock", "requirements.txt", "pyproject.toml"}

// supervisionEnvironmentHashedFile 判断路径本身是否是环境指纹读取的文件
// （依赖锁定文件或敏感运行配置）。
func supervisionEnvironmentHashedFile(name string) bool {
	base := strings.ToLower(path.Base(name))
	for _, lock := range supervisionLockFileNames {
		if base == strings.ToLower(lock) {
			return true
		}
	}
	return supervisionSnapshotExclusion(name, false) != ""
}

func supervisionDependencySegment(segment string) bool {
	switch strings.ToLower(segment) {
	case "node_modules", ".venv", "venv", "vendor":
		return true
	}
	return false
}

func validSupervisionIgnorePath(value string) bool {
	if value == "" || value == "." {
		return false
	}
	if strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\:*?[]\x00") || path.Clean(value) != value {
		return false
	}
	if value == ".." || strings.HasPrefix(value, "../") {
		return false
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." || strings.TrimRight(segment, ". ") != segment {
			return false
		}
	}
	return true
}

// supervisionSnapshotIgnored 判断清单中的路径是否被项目忽略。目录按前缀覆盖，
// 因此忽略 storage 同时覆盖 storage/ 下的所有层级。
func supervisionSnapshotIgnored(name string, ignores []string, windows bool) bool {
	if len(ignores) == 0 || name == "" || name == "." {
		return false
	}
	key := name
	if windows {
		key = strings.ToLower(key)
	}
	for _, ignored := range ignores {
		target := ignored
		if windows {
			target = strings.ToLower(target)
		}
		if key == target || strings.HasPrefix(key, target+"/") {
			return true
		}
	}
	return false
}

func supervisionManifestIgnored(name string, manifest supervisionWorkspaceManifest) bool {
	return supervisionSnapshotIgnored(name, manifest.Ignored, supervisionManifestWindows(manifest))
}

// supervisionPathCaseInsensitive 按目录的实际语义判断忽略匹配是否应忽略大小写。
// Windows 用逐目录标志；其它系统把目录名首字母换大小写后看能否解析到同一目录
// （不创建任何文件）。探测不了时按区分大小写处理。
func supervisionPathCaseInsensitive(dir string) bool {
	if runtime.GOOS == "windows" {
		return directoryIgnoresPathCase(dir)
	}
	runes := []rune(filepath.Base(dir))
	swapped := false
	for i, r := range runes {
		if r >= 'a' && r <= 'z' {
			runes[i], swapped = r-'a'+'A', true
			break
		}
		if r >= 'A' && r <= 'Z' {
			runes[i], swapped = r+'a'-'A', true
			break
		}
	}
	if !swapped {
		return false // 目录名没有 ASCII 字母：探测不了，按区分大小写处理。
	}
	original, err := os.Stat(dir)
	if err != nil {
		return false
	}
	other, err := os.Stat(filepath.Join(filepath.Dir(dir), string(runes)))
	if err != nil {
		return false
	}
	return os.SameFile(original, other)
}

// supervisionIgnoreNarrowingOnly 判断新清单是否只是比已接受基线多忽略了目录。
// 忽略配置是用户显式动作，多忽略只会让基线覆盖更少（失败方向是“少覆盖”），因此
// 可以自动接受；少忽略（覆盖变多）、伴随任何源码/规则变化、或被忽略范围之外有
// 任何条目差异，都必须由用户显式接受。
func supervisionIgnoreNarrowingOnly(accepted, collected supervisionWorkspaceManifest) bool {
	windows := supervisionManifestWindows(collected)
	if len(collected.Ignored) == 0 {
		return false
	}
	for _, name := range accepted.Ignored {
		if !supervisionSnapshotIgnored(name, collected.Ignored, windows) {
			return false // 原来被忽略的路径不再被忽略：覆盖变多。
		}
	}
	narrowed := false
	for _, name := range collected.Ignored {
		if !supervisionSnapshotIgnored(name, accepted.Ignored, windows) {
			narrowed = true // 至少新增了一项忽略，否则漂移来自别处。
		}
	}
	if !narrowed {
		return false
	}
	previous := make(map[string]supervisionSnapshotEntry, len(accepted.Entries))
	for _, entry := range accepted.Entries {
		previous[supervisionPathKey(collected, entry.Path)] = entry
	}
	for _, entry := range collected.Entries {
		if entry.Kind == "excluded" && entry.Gap == "project_ignored" {
			continue // 忽略配置的缺口条目本身。
		}
		key := supervisionPathKey(collected, entry.Path)
		if before, exists := previous[key]; !exists || before != entry {
			return false // 新增或变化的条目：不是“只有忽略范围变了”。
		}
		delete(previous, key)
	}
	for key := range previous {
		if !supervisionSnapshotIgnored(key, collected.Ignored, windows) {
			return false // 消失的条目不在新忽略范围内：真实变化。
		}
	}
	return true
}

// supervisionStickyLimit 是沿用的自动排除目录数量上限。
const supervisionStickyLimit = 256

// normalizeSupervisionSticky 规范化已接受基线里自动排除的目录。粘性只对“目录”有
// 意义，这里只做路径安全校验（相对、规范化、不越出项目），不套用用户声明忽略目录
// 的其它规则；任何不合规项直接丢弃——安全失败方向是扫描更多内容，而不是排除更多。
func normalizeSupervisionSticky(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, raw := range values {
		value := normalizeSupervisionIgnoreValue(raw)
		if value == "" || seen[value] || !validSupervisionIgnorePath(value) || len(out) >= supervisionStickyLimit {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

// loadSupervisionStickyOverBudget 读取会话当前基线里因超出预算而被自动排除的目录，
// 供后续采集沿用（粘性排除）。尚无基线或清单损坏按空处理：粘性只是防抖手段，丢失
// 它最多让目录重新参与判定，不会让采集失败或漏掉内容。
func loadSupervisionStickyOverBudget(ctx context.Context, q sqlQueryer, sessionID string) ([]string, error) {
	var manifest string
	err := q.QueryRowContext(ctx, `select r.manifest from supervision_context_state st join supervision_project_contexts c on c.id=st.current_id and c.session_id=st.session_id join supervision_revisions r on r.id=c.revision_id where st.session_id=?`, sessionID).Scan(&manifest)
	if errors.Is(err, sql.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var parsed supervisionWorkspaceManifest
	if json.Unmarshal([]byte(manifest), &parsed) != nil {
		return []string{}, nil
	}
	return normalizeSupervisionSticky(supervisionOverBudgetPaths(parsed)), nil
}

func loadSupervisionProjectIgnores(ctx context.Context, q sqlQueryer, projectID string) ([]string, error) {
	valid, _, err := readSupervisionProjectIgnores(ctx, q, projectID)
	return valid, err
}

// readSupervisionProjectIgnores 读取项目配置并按当前规则过滤：不合规的旧项直接
// 停用并随 dropped 返回，不让它们让每次采集、环境核对和目标请求都硬失败。安全
// 失败方向是“扫描更多内容”，页面拿到 dropped 后可提示用户保存一次以清除。
func readSupervisionProjectIgnores(ctx context.Context, q sqlQueryer, projectID string) (valid, dropped []string, err error) {
	valid, dropped = []string{}, []string{}
	var raw string
	err = q.QueryRowContext(ctx, `select paths from supervision_project_ignores where project_id=?`, projectID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return valid, dropped, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var stored []string
	if json.Unmarshal([]byte(raw), &stored) != nil {
		// 损坏的配置按“没有忽略”处理：安全失败方向是扫描更多内容，而不是让
		// 能力接口 500、页面完全打不开。用户保存一次即可覆盖这条记录。
		return valid, dropped, nil
	}
	accepted := map[string]bool{}
	for _, raw := range stored {
		value := normalizeSupervisionIgnoreValue(raw)
		if value == "" {
			continue
		}
		if validateSupervisionIgnorePath(value) != nil || accepted[value] || len(accepted) >= supervisionIgnoreLimit {
			dropped = append(dropped, raw)
			continue
		}
		accepted[value] = true
		valid = append(valid, value)
	}
	sort.Strings(valid)
	return valid, dropped, nil
}

// loadSupervisionRevisionIgnores 读取某个已接受基线（指定 revision）清单里记录的
// 忽略范围。工作项绑定的是它被授权时的基线，而不是会话“当前”基线：期间若发生过
// 漂移接受，按当前上下文扫描会把证据算在另一套范围上。
func loadSupervisionRevisionIgnores(ctx context.Context, q sqlQueryer, sessionID, revisionID string) ([]string, error) {
	ignores, _, err := loadSupervisionRevisionScope(ctx, q, sessionID, revisionID)
	return ignores, err
}

// loadSupervisionRevisionScope 读取某个已接受基线（指定 revision）的忽略范围与
// 自动排除的目录。工作项绑定的是它被授权时的基线，而不是会话“当前”基线。
func loadSupervisionRevisionScope(ctx context.Context, q sqlQueryer, sessionID, revisionID string) (ignores, overBudget []string, err error) {
	if revisionID == "" {
		return []string{}, []string{}, nil
	}
	var manifest string
	err = q.QueryRowContext(ctx, `select r.manifest from supervision_project_contexts c join supervision_revisions r on r.id=c.revision_id where c.session_id=? and c.revision_id=? order by c.created_at desc limit 1`, sessionID, revisionID).Scan(&manifest)
	if errors.Is(err, sql.ErrNoRows) {
		// 找不到基线就不能猜：按空列表扫描会让证据落在另一套范围上，
		// 也不能让别的会话/版本借到清单。
		return nil, nil, fmt.Errorf("托管基线上下文不存在：%s", revisionID)
	}
	if err != nil {
		return nil, nil, err
	}
	var parsed supervisionWorkspaceManifest
	if json.Unmarshal([]byte(manifest), &parsed) != nil {
		return nil, nil, errors.New("托管基线清单损坏")
	}
	return supervisionBaselineIgnores(parsed.Ignored), supervisionOverBudgetPaths(parsed), nil
}

// supervisionBaselineIgnores 按当前规则过滤已接受基线清单里的忽略项：规则收紧后
// 旧基线里的项按“停用”处理（范围变小、随后产生显式漂移），而不是让绑定该基线
// 的采集、环境核对、目标请求和交接整体报错。所有消费基线清单的地方都必须用它。
func supervisionBaselineIgnores(ignored []string) []string {
	if len(ignored) == 0 {
		return []string{}
	}
	legacy := make(map[string]bool, len(ignored))
	for _, item := range ignored {
		legacy[item] = true
	}
	valid, err := normalizeSupervisionIgnoreValues(ignored, legacy)
	if err != nil || valid == nil {
		return []string{}
	}
	return valid
}

type supervisionIgnoreStore interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func saveSupervisionProjectIgnores(ctx context.Context, q supervisionIgnoreStore, projectID string, paths []string) error {
	raw, _ := json.Marshal(paths)
	if len(paths) == 0 {
		_, err := q.ExecContext(ctx, `delete from supervision_project_ignores where project_id=?`, projectID)
		return err
	}
	_, err := q.ExecContext(ctx, `insert into supervision_project_ignores(project_id,paths,updated_at) values (?,?,?)
		on conflict(project_id) do update set paths=excluded.paths,updated_at=excluded.updated_at`, projectID, string(raw), time.Now().UTC())
	return err
}

func (s *Server) supervisionIgnoresHTTP(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	if _, err := s.getProjectByID(r.Context(), projectID); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	paths, dropped, err := readSupervisionProjectIgnores(r.Context(), s.db, projectID)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"paths": paths, "dropped": dropped})
}

func (s *Server) updateSupervisionIgnoresHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Paths         []string `json:"paths"`
		ExpectedPaths []string `json:"expectedPaths"`
	}
	if !decode(w, r, &input) {
		return
	}
	projectID := chi.URLParam(r, "projectID")
	if _, err := s.getProjectByID(r.Context(), projectID); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	// 读取、比对与写入放在同一个事务里：整表替换的并发校验不能只靠单条语句的
	// 串行化，否则两个窗口都能通过校验后互相覆盖。
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	existing, dropped, err := readSupervisionProjectIgnores(r.Context(), tx, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 整表替换必须基于客户端读到的同一份列表：读取失败或另一个窗口改过之后，
	// 盲目覆盖会静默清空已配置项。旧客户端不带 expectedPaths 时跳过该校验。
	if input.ExpectedPaths != nil {
		expected := append([]string{}, input.ExpectedPaths...)
		sort.Strings(expected)
		if !slices.Equal(existing, expected) {
			writeError(w, http.StatusConflict, errors.New("忽略目录列表已被其他操作修改，请刷新后重试"))
			return
		}
	}
	// 库里已有的项（含已停用的旧非法项）在本次保存中静默清理，新提交的非法项仍拒绝。
	legacy := make(map[string]bool, len(existing)+len(dropped))
	for _, item := range existing {
		legacy[item] = true
	}
	for _, item := range dropped {
		legacy[item] = true
	}
	paths, err := normalizeSupervisionIgnoreValues(input.Paths, legacy)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := saveSupervisionProjectIgnores(r.Context(), tx, projectID, paths); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"paths": paths})
}
