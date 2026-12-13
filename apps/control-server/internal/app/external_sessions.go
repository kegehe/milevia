package app

// 终端原生会话的发现层（docs/59）。
//
// 这一层只读磁盘：扫 Claude Code 的 transcript，抽元数据写进 external_sessions，
// 不改 conversations、不碰 transcript 本身。认领（把会话变成 Milevia 会话）在
// external_sessions_import.go 里独立实现。

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	externalAgentClaude = "claude-code"

	externalScanLimit      = 300
	externalScanBudget     = 3 * time.Second
	externalParseHeadBytes = 256 << 10
	externalParseTailBytes = 64 << 10
	externalMaxLineBytes   = 10 << 20

	externalSessionsCacheTTL = 60 * time.Second
	externalBusyWindow       = 30 * time.Second
	externalStaleAfter       = 7 * 24 * time.Hour

	// maxImportedConversationsPerProject 防止导入会话无限增长：它们不参与 100 条裁剪，
	// 每条又可能带十几 MB 事件。
	maxImportedConversationsPerProject = 50
)

type externalSessionsCacheEntry struct {
	at     time.Time
	items  []ExternalSession
	reason string
}

// ExternalSession 是一行 external_sessions 的对外视图。
type ExternalSession struct {
	ID                    string     `json:"id"`
	RunnerID              string     `json:"runnerId"`
	AgentID               string     `json:"agentId"`
	AgentSessionID        string     `json:"agentSessionId"`
	Cwd                   string     `json:"cwd"`
	Title                 string     `json:"title"`
	GitBranch             string     `json:"gitBranch,omitempty"`
	Model                 string     `json:"model,omitempty"`
	CLIVersion            string     `json:"cliVersion,omitempty"`
	UserTurns             int        `json:"userTurns"`
	StartedAt             *time.Time `json:"startedAt,omitempty"`
	EndedAt               *time.Time `json:"endedAt,omitempty"`
	AdoptedConversationID string     `json:"adoptedConversationId,omitempty"`
	Adoptable             bool       `json:"adoptable"`
	Reason                string     `json:"reason,omitempty"`

	sourcePath      string
	sourceConfigDir string
	fileMTime       time.Time
	fileMTimeUnix   int64
	fileSize        int64
	parseState      string
}

// externalScanError 表示当前项目/环境暂不支持扫描，调用方据此返回 supported=false。
type externalScanError struct{ reason string }

func (e *externalScanError) Error() string { return e.reason }

func externalScanSupport(project Project) (bool, string) {
	runnerID := project.RunnerID
	if runnerID == "" {
		runnerID = project.Runner
	}
	if !isLocalRunnerID(runnerID) {
		return false, "runner_unsupported"
	}
	// Windows 服务端的 WSL 项目走 UNC（\\wsl$\...），需要 wsl.exe 才能读发行版内 home。
	// P2 再做；在那之前明确不支持，避免任何 \\wsl$ stat 弹出安装框。
	if runtime.GOOS == "windows" && isWSLUncPath(project.Path) {
		return false, "wsl_unsupported"
	}
	return true, ""
}

func (s *Server) migrateExternalSessions(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `create table if not exists external_sessions (
	id text primary key,
	runner_id text not null,
	agent_id text not null,
	agent_session_id text not null,
	source_path text not null,
	source_config_dir text not null default '',
	cwd text not null default '',
	title text not null default '',
	git_branch text not null default '',
	model text not null default '',
	cli_version text not null default '',
	user_turns integer not null default 0,
	started_at datetime,
	ended_at datetime,
	file_mtime_ms integer not null default 0,
	file_size integer not null default 0,
	parse_state text not null default 'indexed',
	adopted_conversation_id text references conversations(id) on delete set null,
	seen_at datetime not null,
	created_at datetime not null
);`); err != nil {
		return fmt.Errorf("create external sessions: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `create unique index if not exists external_sessions_identity on external_sessions(runner_id,agent_id,agent_session_id)`); err != nil {
		return fmt.Errorf("index external sessions identity: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `create index if not exists external_sessions_runner_seen on external_sessions(runner_id,seen_at desc)`); err != nil {
		return fmt.Errorf("index external sessions seen: %w", err)
	}
	if err := ensureColumn(ctx, s.db, "conversations", "import_source_path", "text not null default ''"); err != nil {
		return fmt.Errorf("add conversation import source: %w", err)
	}
	return nil
}

func externalSessionID(runnerID, agentID, sessionID string) string {
	sum := sha1.Sum([]byte(runnerID + "|" + agentID + "|" + sessionID))
	return hex.EncodeToString(sum[:])[:20]
}

// claudeConfigDirs 返回该项目下 Claude Code 实际会使用的 config dir。
//
// 子进程的环境由 managedCLIEnvironment 决定：profile.Env 覆盖继承来的进程环境，
// 两者都没有时才落到 ~/.claude。扫描必须用同一个目录 —— 否则会把「默认 home 里的旧会话」
// 列成可认领，而 --resume 在进程的 CLAUDE_CONFIG_DIR 下根本找不到它。
//
// 解析刻意不走 projectRuntimeProfile：那条路径会为 api_key 档案解密凭据、并按 pool 策略
// 推进 credential_pool_state —— 只是打开一次「来自终端」面板不该产生这些副作用。
func (s *Server) claudeConfigDirs(ctx context.Context, project Project) []string {
	configDir, known := s.projectClaudeConfigDir(ctx, project)
	if !known {
		return nil
	}
	if configDir == "" {
		configDir = strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
	}
	if configDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		configDir = filepath.Join(home, ".claude")
	}
	return []string{filepath.Clean(configDir)}
}

// projectClaudeConfigDir 只读地解析项目的 Claude 配置目录（可能为空 = 用进程环境）。
// known=false 表示无法确定（档案不可用、pool 成员目录不一致）。
func (s *Server) projectClaudeConfigDir(ctx context.Context, project Project) (string, bool) {
	runnerID := project.RunnerID
	if runnerID == "" {
		runnerID = project.Runner
	}
	var mode, revisionID, poolRevisionID string
	err := s.db.QueryRowContext(ctx, `select rr.mode,coalesce(rr.profile_revision_id,''),coalesce(rr.pool_revision_id,'')
		from project_agent_routes pr join project_agent_route_revisions rr on rr.id=pr.current_revision_id
		where pr.project_id=? and pr.agent_id=? and pr.enabled=1`, project.ID, externalAgentClaude).Scan(&mode, &revisionID, &poolRevisionID)
	if errors.Is(err, sql.ErrNoRows) {
		// 没有项目路由时，createConversation 会回落到项目的默认档案。
		var profileID string
		if err := s.db.QueryRowContext(ctx, `select coalesce(default_profile_id,'') from projects where id=?`, project.ID).Scan(&profileID); err != nil {
			return "", false
		}
		if profileID == "" {
			return "", true
		}
		var current string
		if err := s.db.QueryRowContext(ctx, `select coalesce(current_revision_id,'') from agent_profiles where id=? and runner_id=? and agent_id=?`, profileID, runnerID, externalAgentClaude).Scan(&current); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", true
			}
			return "", false
		}
		if current == "" {
			return "", true
		}
		dir, err := s.profileRevisionConfigDir(ctx, current)
		return dir, err == nil
	}
	if err != nil {
		return "", false
	}
	switch mode {
	case "pinned":
		if revisionID == "" {
			return "", true
		}
		dir, err := s.profileRevisionConfigDir(ctx, revisionID)
		return dir, err == nil
	case "cli_managed":
		return "", true
	case "pool":
		if poolRevisionID == "" {
			return "", true
		}
		// 先收集候选 revision（单连接：不能一边迭代 rows 一边查库），再逐个读 options。
		rows, err := s.db.QueryContext(ctx, `select m.profile_revision_id
			from credential_pool_revision_members m join agent_profiles p on p.id=m.profile_id
			where m.pool_revision_id=? and m.enabled=1 and p.enabled=1 and p.runner_id=? and p.agent_id=?
			order by m.profile_revision_id`, poolRevisionID, runnerID, externalAgentClaude)
		if err != nil {
			return "", false
		}
		revisions := make([]string, 0, 8)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return "", false
			}
			revisions = append(revisions, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", false
		}
		rows.Close()
		dir := ""
		first := true
		for _, id := range revisions {
			candidate, err := s.profileRevisionConfigDir(ctx, id)
			if err != nil {
				return "", false
			}
			candidate = strings.TrimSpace(candidate)
			if first {
				dir = candidate
				first = false
				continue
			}
			if !strings.EqualFold(candidate, dir) {
				// 池成员落在不同目录：发送时选谁不确定，扫描结果无法保证可续接。
				return "", false
			}
		}
		return dir, true
	default:
		return "", true
	}
}

func (s *Server) profileRevisionConfigDir(ctx context.Context, revisionID string) (string, error) {
	var optionsJSON string
	if err := s.db.QueryRowContext(ctx, `select options_json from agent_profile_revisions where id=?`, revisionID).Scan(&optionsJSON); err != nil {
		return "", err
	}
	env, err := unmarshalProfileOptions(optionsJSON)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(env["CLAUDE_CONFIG_DIR"]), nil
}

// claudeProjectBucket 复刻 Claude Code 的项目桶命名：非字母数字统一替换成 '-'。
// 只用于缩小扫描范围；命中与否最终以 transcript 内的 cwd 为准。
func claudeProjectBucket(projectPath string) string {
	var builder strings.Builder
	for _, r := range projectPath {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			builder.WriteRune(r)
		} else {
			builder.WriteByte('-')
		}
	}
	return builder.String()
}

// normalizeExternalPath 把 Windows / UNC / POSIX 路径压成可比较的形式。
func normalizeExternalPath(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if isWSLUncPath(value) {
		return strings.ToLower(cleanWSLUnc(value))
	}
	if runtime.GOOS == "windows" || strings.Contains(value, `\`) {
		return strings.ToLower(filepath.Clean(value))
	}
	return path.Clean(value)
}

// externalCwdRelation 判断 transcript 的 cwd 与项目路径的关系。
func externalCwdRelation(cwd, projectPath string) (same bool, inside bool) {
	left, right := normalizeExternalPath(cwd), normalizeExternalPath(projectPath)
	if left == "" || right == "" {
		return false, false
	}
	if left == right {
		return true, true
	}
	separator := "/"
	if strings.Contains(right, `\`) {
		separator = `\`
	}
	return false, strings.HasPrefix(left, strings.TrimRight(right, separator)+separator)
}

type externalTranscriptMeta struct {
	SessionID  string
	Cwd        string
	GitBranch  string
	Version    string
	Model      string
	Slug       string
	Title      string
	FirstUser  string
	StartedAt  time.Time
	EndedAt    time.Time
	messageCnt int
}

type externalTranscriptEnvelope struct {
	Type                      string          `json:"type"`
	Subtype                   string          `json:"subtype"`
	SessionID                 string          `json:"sessionId"`
	Cwd                       string          `json:"cwd"`
	GitBranch                 string          `json:"gitBranch"`
	Version                   string          `json:"version"`
	Timestamp                 string          `json:"timestamp"`
	Slug                      string          `json:"slug"`
	AiTitle                   string          `json:"aiTitle"`
	IsSidechain               bool            `json:"isSidechain"`
	IsMeta                    bool            `json:"isMeta"`
	IsCompactSummary          bool            `json:"isCompactSummary"`
	IsVisibleInTranscriptOnly bool            `json:"isVisibleInTranscriptOnly"`
	Message                   json.RawMessage `json:"message"`
}

var externalInjectedPrefixes = []string{
	"<local-command-caveat>",
	"<local-command-stdout>",
	"<command-name>",
	"<command-message>",
	"<bash-input>",
	"<system-reminder>",
}

func isExternalInjectedText(text string) bool {
	trimmed := strings.TrimSpace(text)
	for _, prefix := range externalInjectedPrefixes {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

func externalTranscriptTimestamp(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return time.Time{}
	}
	return parsed.UTC()
}

// externalUserText 从一条 user 记录里取出真实提示词与 tool_result 标记。
func externalUserText(message json.RawMessage) (text string, hasToolResult bool) {
	if len(message) == 0 {
		return "", false
	}
	var envelope struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(message, &envelope); err != nil || len(envelope.Content) == 0 {
		return "", false
	}
	if envelope.Content[0] == '"' {
		var value string
		if json.Unmarshal(envelope.Content, &value) == nil {
			return value, false
		}
		return "", false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(envelope.Content, &blocks); err != nil {
		return "", false
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		switch block.Type {
		case "tool_result":
			hasToolResult = true
		case "text":
			if strings.TrimSpace(block.Text) != "" {
				parts = append(parts, block.Text)
			}
		}
	}
	return strings.Join(parts, "\n"), hasToolResult
}

func externalAssistantText(message json.RawMessage) string {
	if len(message) == 0 {
		return ""
	}
	var envelope struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(message, &envelope); err != nil {
		return ""
	}
	parts := make([]string, 0, len(envelope.Content))
	for _, block := range envelope.Content {
		if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func sanitizeExternalTitle(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > 120 {
		value = string(runes[:120])
	}
	return value
}

// readExternalTranscriptMeta 只读头尾：头部拿身份/cwd/首条提示词，尾部拿最新标题与结束时间。
// 这是列表扫描的热路径，任何全量读取都会让 200+ 个文件变成秒级。
func readExternalTranscriptMeta(sourcePath string, size int64) (externalTranscriptMeta, error) {
	var meta externalTranscriptMeta
	file, err := os.Open(sourcePath)
	if err != nil {
		return meta, err
	}
	defer file.Close()

	head, err := readExternalRange(file, 0, externalParseHeadBytes)
	if err != nil {
		return meta, err
	}
	for _, line := range splitCompleteLines(head, false) {
		var envelope externalTranscriptEnvelope
		if err := json.Unmarshal(line, &envelope); err != nil {
			continue
		}
		if meta.SessionID == "" {
			meta.SessionID = envelope.SessionID
		}
		if meta.Cwd == "" {
			meta.Cwd = envelope.Cwd
		}
		if meta.GitBranch == "" {
			meta.GitBranch = envelope.GitBranch
		}
		if meta.Version == "" {
			meta.Version = envelope.Version
		}
		if meta.Slug == "" {
			meta.Slug = envelope.Slug
		}
		if meta.Title == "" && !envelope.IsSidechain && (envelope.Type == "ai-title" || envelope.Type == "custom-title") && strings.TrimSpace(envelope.AiTitle) != "" {
			meta.Title = envelope.AiTitle
		}
		if timestamp := externalTranscriptTimestamp(envelope.Timestamp); !timestamp.IsZero() && meta.StartedAt.IsZero() {
			meta.StartedAt = timestamp
		}
		if meta.FirstUser == "" && envelope.Type == "user" && !envelope.IsSidechain && !envelope.IsMeta && !envelope.IsCompactSummary && !envelope.IsVisibleInTranscriptOnly {
			text, hasToolResult := externalUserText(envelope.Message)
			if !hasToolResult && strings.TrimSpace(text) != "" && !isExternalInjectedText(text) {
				meta.FirstUser = text
			}
		}
	}

	if size > 0 {
		offset := size - externalParseTailBytes
		if offset < 0 {
			offset = 0
		}
		tail, tailErr := readExternalRange(file, offset, externalParseTailBytes)
		if tailErr == nil {
			for _, line := range splitCompleteLines(tail, offset > 0) {
				var envelope externalTranscriptEnvelope
				if err := json.Unmarshal(line, &envelope); err != nil {
					continue
				}
				if envelope.IsSidechain {
					continue
				}
				if (envelope.Type == "ai-title" || envelope.Type == "custom-title") && strings.TrimSpace(envelope.AiTitle) != "" {
					meta.Title = envelope.AiTitle
				}
				if envelope.Type == "assistant" {
					var message struct {
						Model string `json:"model"`
					}
					if json.Unmarshal(envelope.Message, &message) == nil && message.Model != "" {
						meta.Model = message.Model
					}
				}
				if timestamp := externalTranscriptTimestamp(envelope.Timestamp); !timestamp.IsZero() {
					meta.EndedAt = timestamp
				}
			}
		}
	}
	meta.Title = sanitizeExternalTitle(meta.Title)
	if meta.Title == "" {
		meta.Title = sanitizeExternalTitle(meta.FirstUser)
	}
	if meta.Title == "" {
		meta.Title = sanitizeExternalTitle(meta.Slug)
	}
	if meta.Title == "" && meta.SessionID != "" {
		short := meta.SessionID
		if len(short) > 8 {
			short = short[:8]
		}
		meta.Title = "终端会话 " + short
	}
	return meta, nil
}

func readExternalRange(file *os.File, offset, limit int64) ([]byte, error) {
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	buffer := make([]byte, limit)
	read, err := io.ReadFull(file, buffer)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buffer[:read], nil
}

// splitCompleteLines 按行切分；dropFirst 用于尾部读取时丢掉可能被截断的第一行。
func splitCompleteLines(data []byte, dropFirst bool) [][]byte {
	lines := make([][]byte, 0, 32)
	start := 0
	for index := 0; index < len(data); index++ {
		if data[index] != '\n' {
			continue
		}
		line := data[start:index]
		start = index + 1
		if dropFirst {
			dropFirst = false
			continue
		}
		if len(line) > 0 && len(line) <= externalMaxLineBytes {
			lines = append(lines, line)
		}
	}
	return lines
}

type externalScanCandidate struct {
	path      string
	configDir string
	size      int64
	modified  time.Time
	// preferred 表示文件落在当前项目路径编码出的 bucket 里。候选有 300 条上限，
	// 多项目共用同一个 home 时，本项目会话必须先于其它项目进入候选窗口。
	preferred bool
}

func (s *Server) scanExternalSessions(ctx context.Context, project Project) ([]ExternalSession, error) {
	if supported, reason := externalScanSupport(project); !supported {
		return nil, &externalScanError{reason: reason}
	}
	runnerID := project.RunnerID
	if runnerID == "" {
		runnerID = project.Runner
	}
	configDirs := s.claudeConfigDirs(ctx, project)
	if len(configDirs) == 0 {
		return nil, &externalScanError{reason: "config_dir_unknown"}
	}
	candidates, err := collectExternalTranscripts(configDirs, project.Path)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(externalScanBudget)
	sort.Slice(candidates, func(left, right int) bool {
		if candidates[left].preferred != candidates[right].preferred {
			return candidates[left].preferred
		}
		return candidates[left].modified.After(candidates[right].modified)
	})
	if len(candidates) > externalScanLimit {
		candidates = candidates[:externalScanLimit]
	}
	seen := make(map[string]struct{}, len(candidates))
	seenSessions := make(map[string]struct{}, len(candidates))
	sessions := make([]ExternalSession, 0, len(candidates))
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			return sessions, ctx.Err()
		}
		if time.Now().After(deadline) {
			break
		}
		meta, metaErr := readExternalTranscriptMeta(candidate.path, candidate.size)
		if metaErr != nil || meta.SessionID == "" || meta.Cwd == "" {
			continue
		}
		same, inside := externalCwdRelation(meta.Cwd, project.Path)
		if !same && !inside {
			continue
		}
		sessionKey := runnerID + "|" + externalAgentClaude + "|" + meta.SessionID
		if _, duplicate := seenSessions[sessionKey]; duplicate {
			continue
		}
		seenSessions[sessionKey] = struct{}{}
		record := ExternalSession{
			ID:              externalSessionID(runnerID, externalAgentClaude, meta.SessionID),
			RunnerID:        runnerID,
			AgentID:         externalAgentClaude,
			AgentSessionID:  meta.SessionID,
			Cwd:             meta.Cwd,
			Title:           meta.Title,
			GitBranch:       meta.GitBranch,
			Model:           meta.Model,
			CLIVersion:      meta.Version,
			sourcePath:      candidate.path,
			sourceConfigDir: candidate.configDir,
			fileMTime:       candidate.modified,
			fileSize:        candidate.size,
			parseState:      "indexed",
		}
		if !meta.StartedAt.IsZero() {
			started := meta.StartedAt
			record.StartedAt = &started
		}
		if !meta.EndedAt.IsZero() {
			ended := meta.EndedAt
			record.EndedAt = &ended
		}
		conversationID, conversationProject, importSource, found, ownedErr := s.externalSessionConversation(ctx, runnerID, externalAgentClaude, meta.SessionID)
		if ownedErr != nil {
			log.Printf("external session ownership %s: %v", record.ID, ownedErr)
		}
		if found && !(conversationProject == project.ID && strings.TrimSpace(importSource) != "") {
			// Milevia 自己创建的会话也在这里留下 transcript：先判归属再写库，避免
			// external_sessions 表随普通会话数量膨胀。
			continue
		}
		if err := s.upsertExternalSession(ctx, record); err != nil {
			log.Printf("external session scan %s: %v", candidate.path, err)
			continue
		}
		seen[record.ID] = struct{}{}
		if found {
			// 已认领的会话留在列表里，显示「已导入」并可跳回。
			record.AdoptedConversationID = conversationID
			record.Adoptable = false
			record.Reason = "adopted"
			sessions = append(sessions, record)
			continue
		}
		record.Adoptable, record.Reason = s.externalAdoptability(ctx, project, &record, configDirs)
		sessions = append(sessions, record)
	}
	if err := s.cleanupExternalSessions(ctx, runnerID, seen); err != nil {
		log.Printf("external session cleanup: %v", err)
	}
	sort.SliceStable(sessions, func(left, right int) bool {
		leftTime := externalSessionSortTime(sessions[left])
		rightTime := externalSessionSortTime(sessions[right])
		return leftTime.After(rightTime)
	})
	return sessions, nil
}

func externalSessionSortTime(session ExternalSession) time.Time {
	if session.EndedAt != nil {
		return *session.EndedAt
	}
	if session.StartedAt != nil {
		return *session.StartedAt
	}
	return time.Time{}
}

func collectExternalTranscripts(configDirs []string, projectPath string) ([]externalScanCandidate, error) {
	candidates := make([]externalScanCandidate, 0, 64)
	preferredBucket := strings.ToLower(claudeProjectBucket(projectPath))
	for _, configDir := range configDirs {
		projectsRoot := filepath.Join(configDir, "projects")
		buckets, err := os.ReadDir(projectsRoot)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			// 一个不可读的配置目录不该让整个列表 500：记录后继续。
			log.Printf("external session scan %s: %v", projectsRoot, err)
			continue
		}
		for _, bucket := range buckets {
			if !bucket.IsDir() || bucket.Type()&os.ModeSymlink != 0 {
				continue
			}
			bucketPath := filepath.Join(projectsRoot, bucket.Name())
			entries, readErr := os.ReadDir(bucketPath)
			if readErr != nil {
				continue
			}
			for _, entry := range entries {
				// 只读顶层：<session-id>/subagents/*.jsonl 与父会话同 sessionId，进来会撞唯一键。
				if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
					continue
				}
				if !strings.HasSuffix(strings.ToLower(entry.Name()), ".jsonl") {
					continue
				}
				info, infoErr := entry.Info()
				if infoErr != nil || !info.Mode().IsRegular() {
					continue
				}
				candidates = append(candidates, externalScanCandidate{
					path:      filepath.Join(bucketPath, entry.Name()),
					configDir: configDir,
					size:      info.Size(),
					modified:  info.ModTime(),
					preferred: preferredBucket != "" && strings.ToLower(bucket.Name()) == preferredBucket,
				})
			}
		}
	}
	return candidates, nil
}

func (s *Server) upsertExternalSession(ctx context.Context, record ExternalSession) error {
	now := time.Now().UTC()
	var startedAt, endedAt any
	if record.StartedAt != nil {
		startedAt = *record.StartedAt
	}
	if record.EndedAt != nil {
		endedAt = *record.EndedAt
	}
	_, err := s.db.ExecContext(ctx, `insert into external_sessions
		(id,runner_id,agent_id,agent_session_id,source_path,source_config_dir,cwd,title,git_branch,model,cli_version,user_turns,started_at,ended_at,file_mtime_ms,file_size,parse_state,seen_at,created_at)
		values (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		on conflict(runner_id,agent_id,agent_session_id) do update set
			source_path=excluded.source_path,
			source_config_dir=excluded.source_config_dir,
			cwd=excluded.cwd,
			title=excluded.title,
			git_branch=excluded.git_branch,
			model=excluded.model,
			cli_version=excluded.cli_version,
			started_at=excluded.started_at,
			ended_at=excluded.ended_at,
			file_mtime_ms=excluded.file_mtime_ms,
			file_size=excluded.file_size,
			seen_at=excluded.seen_at`,
		record.ID, record.RunnerID, record.AgentID, record.AgentSessionID, record.sourcePath,
		record.sourceConfigDir, record.Cwd, record.Title, record.GitBranch, record.Model,
		record.CLIVersion, record.UserTurns, startedAt, endedAt, record.fileMTime.UnixMilli(),
		record.fileSize, record.parseState, now, now)
	return err
}

// externalSessionConversation 回答「这个原生 session 是否已经被某个 Milevia 会话占用」。
// found 为真时返回会话 id、所属项目与导入来源：Milevia 自己创建的会话必须排除，
// 已认领的导入会话则要留在列表里显示「已导入」。
func (s *Server) externalSessionConversation(ctx context.Context, runnerID, agentID, sessionID string) (id, projectID, importSource string, found bool, err error) {
	err = s.db.QueryRowContext(ctx, `select id,project_id,coalesce(import_source_path,'') from conversations where agent_session_id=? and agent_runtime_id=? and agent_id=?`, sessionID, runnerID, agentID).Scan(&id, &projectID, &importSource)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, nil
	}
	if err != nil {
		return "", "", "", false, err
	}
	return id, projectID, importSource, true, nil
}

// externalAdoptability 只做静态判断；真正的文件复核在认领事务里再做一次。
func (s *Server) externalAdoptability(ctx context.Context, project Project, session *ExternalSession, configDirs []string) (bool, string) {
	if session.parseState == "failed" {
		return false, "parse_failed"
	}
	// 「是否已认领」只看 adopted_conversation_id 是否指向仍存在的会话（docs/59 §4）。
	// 历史重建会换掉 agent_session_id，ownership 查询就找不到它了，所以必须先判这里。
	var adopted string
	_ = s.db.QueryRowContext(ctx, `select coalesce(adopted_conversation_id,'') from external_sessions where id=?`, session.ID).Scan(&adopted)
	if adopted != "" {
		var alive int
		if err := s.db.QueryRowContext(ctx, `select exists(select 1 from conversations where id=?)`, adopted).Scan(&alive); err == nil && alive == 1 {
			session.AdoptedConversationID = adopted
			return false, "adopted"
		}
	}
	same, _ := externalCwdRelation(session.Cwd, project.Path)
	if !same {
		return false, "cwd_mismatch"
	}
	if session.sourceConfigDir != "" {
		matched := false
		for _, dir := range configDirs {
			if sameCleanPath(dir, session.sourceConfigDir) {
				matched = true
				break
			}
		}
		if !matched {
			return false, "config_dir_mismatch"
		}
	}
	if time.Since(session.fileMTime) < externalBusyWindow {
		return false, "busy"
	}
	if info, err := os.Stat(session.sourcePath); err != nil {
		return false, "file_missing"
	} else if info.Size() < session.fileSize {
		return false, "file_changed"
	}
	var imported int
	if err := s.db.QueryRowContext(ctx, `select count(*) from conversations where project_id=? and import_source_path<>''`, project.ID).Scan(&imported); err == nil && imported >= maxImportedConversationsPerProject {
		return false, "limit_reached"
	}
	return true, ""
}

// cleanupExternalSessions 删除已经消失的文件对应的行；已认领的保留，因为它还承担
// 「这条会话是从终端导入的」这一展示信息。
func (s *Server) cleanupExternalSessions(ctx context.Context, runnerID string, seen map[string]struct{}) error {
	rows, err := s.db.QueryContext(ctx, `select id,source_path,file_size,adopted_conversation_id,seen_at from external_sessions where runner_id=?`, runnerID)
	if err != nil {
		return err
	}
	type staleRow struct {
		id      string
		path    string
		adopted sql.NullString
		seenAt  time.Time
	}
	stale := make([]staleRow, 0)
	for rows.Next() {
		var item staleRow
		var size int64
		if err := rows.Scan(&item.id, &item.path, &size, &item.adopted, &item.seenAt); err != nil {
			rows.Close()
			return err
		}
		if _, ok := seen[item.id]; ok {
			continue
		}
		stale = append(stale, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, item := range stale {
		if item.adopted.Valid && item.adopted.String != "" {
			continue
		}
		// 文件暂时不可用（网络盘/卷未挂载）不该立刻丢掉元数据：docs/59 §5.2 的 7 天宽限。
		if time.Since(item.seenAt) < externalStaleAfter {
			continue
		}
		if _, err := os.Stat(item.path); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `delete from external_sessions where id=? and adopted_conversation_id is null`, item.id); err != nil {
			return err
		}
	}
	return nil
}

// externalSessionsForProject 带 60 秒缓存地返回列表；refresh 时强制重扫。
func (s *Server) externalSessionsForProject(ctx context.Context, project Project, refresh bool) ([]ExternalSession, string, error) {
	s.externalSessionsMu.Lock()
	if !refresh && s.externalSessionsCache != nil {
		if entry, ok := s.externalSessionsCache[project.ID]; ok && time.Since(entry.at) < externalSessionsCacheTTL {
			s.externalSessionsMu.Unlock()
			return entry.items, entry.reason, nil
		}
	}
	s.externalSessionsMu.Unlock()

	items, err := s.scanExternalSessions(ctx, project)
	reason := ""
	var unsupported *externalScanError
	if errors.As(err, &unsupported) {
		items = []ExternalSession{}
		reason = unsupported.reason
		err = nil
	}
	if err != nil {
		return nil, "", err
	}
	s.externalSessionsMu.Lock()
	if s.externalSessionsCache == nil {
		s.externalSessionsCache = make(map[string]externalSessionsCacheEntry)
	}
	s.externalSessionsCache[project.ID] = externalSessionsCacheEntry{at: time.Now(), items: items, reason: reason}
	s.externalSessionsMu.Unlock()
	return items, reason, nil
}
