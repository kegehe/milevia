package app

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// cloudRequestTimeout 是打云端控制接口时**必须**自带的上限。
//
// 为什么不能只靠 `r.Context()`：`detachWriteContext` 让写操作不再随客户端断开而取消
// （那是为了让 git push / npm 安装跑完），副作用是这些调用在客户端走掉之后**再没有人取消
// 它们** —— 而 `http.DefaultClient` 没有 Timeout，云端不回应就会永久挂住一个 goroutine，
// 连带把这次请求占着的资源一起留在那儿。所以给一条自己的上限：足够云端把一次配对/撤销
// 做完，又不至于把请求挂死。
//
// 20 秒与云端 rpc 层的默认等待同一个量级（cloud-control 的 rpcDefaultTimeout）：
// 这里都是控制面的小请求，不存在需要等几分钟的情况。
const cloudRequestTimeout = 20 * time.Second

// cloudHTTPClient 专供上面的控制接口调用，不用 http.DefaultClient（它没有上限）。
var cloudHTTPClient = &http.Client{Timeout: cloudRequestTimeout}

// RemoteInstance is the stable identity and health view sent to the cloud.
type RemoteInstance struct {
	InstanceID        string    `json:"instanceId"`
	Status            string    `json:"status"`
	LastAgentSequence int64     `json:"lastAgentSequence"`
	SnapshotRevision  int64     `json:"snapshotRevision"`
	ObservedAt        time.Time `json:"observedAt"`
}

type remoteOutboxItem struct {
	EventID       string          `json:"eventId"`
	AgentSequence int64           `json:"agentSequence"`
	Type          string          `json:"type"`
	TaskID        string          `json:"taskId"`
	TaskRunID     string          `json:"taskRunId,omitempty"`
	Payload       json.RawMessage `json:"payload"`
	CreatedAt     time.Time       `json:"createdAt"`
}

// maxRemoteOutboxAttempts bounds delivery retries for a single event. Reaching
// it removes the event from the delivery window (it stays in the table as a
// durable record and is reported in the log), which is what stops one
// permanently undeliverable event from blocking every event behind it.
const maxRemoteOutboxAttempts = 20

// remoteCommandTimeout bounds one remote command's execution. The command
// worker is intentionally serial, so an unbounded execution would stall the
// whole remote queue.
const remoteCommandTimeout = 60 * time.Second

type remoteSnapshot struct {
	SnapshotRevision int64                   `json:"snapshotRevision"`
	ObservedAt       time.Time               `json:"observedAt"`
	Projects         []remoteSnapshotProject `json:"projects"`
	// Shortcuts 是电脑端的「常用提示词 / 常用命令」库，手机端输入条的「＋」面板与桌面端
	// 左侧快捷栏展示同一份数据（用户明确要求"同源"）。
	//
	// 放在顶层而不是每个项目里：一份快捷方式可能被多个项目共用（shortcut_projects 是多对多），
	// 每个项目复制一遍既膨胀负载又会出现"同一份数据在快照里有两个版本"。作用域信息随
	// projectIds 一起下发，由手机端按当前项目过滤（规则与 listShortcuts 的 SQL 完全一致：
	// scope='local' 或绑定到该项目）。
	Shortcuts []remoteSnapshotShortcut `json:"shortcuts"`
}

type remoteSnapshotProject struct {
	ID            string                       `json:"id"`
	Name          string                       `json:"name"`
	Runner        string                       `json:"runner"`
	Environment   string                       `json:"environment"`
	Running       bool                         `json:"running"`
	GitBranch     string                       `json:"gitBranch"`
	CreatedAt     time.Time                    `json:"createdAt"`
	Tasks         []remoteSnapshotTask         `json:"tasks"`
	Conversations []remoteSnapshotConversation `json:"conversations"`
	// Skills 是该项目在当前会话所用 CLI 下可用的技能（扫描本机 / 远端文件系统得到）。
	// 挂在项目上而不是顶层：技能是"项目 + CLI"两个维度的产物（项目级 SKILL.md 目录会覆盖
	// 用户级同名技能），脱离项目就没有意义。详见 skills.go 的 discoverProjectSkills。
	Skills []Skill `json:"skills"`
	// 手机端无法直接访问 Runner 状态接口，因此把统一探测结果随项目快照下发。
	// 状态缺失时客户端应按不可用处理，避免把未知状态误报成可用。
	AgentStatuses []AgentStatus `json:"agentStatuses,omitempty"`
	AgentProbeOK  bool          `json:"agentProbeOk"`
	// AgentProbePending 区分"正在检测"与"探测结束但没有可回放读数"。
	// 后者不能让客户端无限重试。
	AgentProbePending bool   `json:"agentProbePending,omitempty"`
	AgentProbeError   string `json:"agentProbeError,omitempty"`
}

// remoteSnapshotShortcut 是 Shortcut 的裁剪版：只带手机端渲染与执行需要的字段。
// 刻意不下发 createdAt/updatedAt —— 手机端一次都没用上，白白让每个快照都多几百字节。
type remoteSnapshotShortcut struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Kind          string   `json:"kind"`
	Template      string   `json:"template"`
	Scope         string   `json:"scope"`
	DefaultAction string   `json:"defaultAction"`
	GroupName     string   `json:"groupName,omitempty"`
	Pinned        bool     `json:"pinned"`
	Enabled       bool     `json:"enabled"`
	SortOrder     int      `json:"sortOrder"`
	ProjectIDs    []string `json:"projectIds"`
}

type remoteSnapshotTask struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	Priority    string    `json:"priority"`
	Status      string    `json:"status"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type remoteSnapshotConversation struct {
	ID             string                  `json:"id"`
	Title          string                  `json:"title"`
	Status         string                  `json:"status"`
	AgentID        string                  `json:"agentId"`
	PermissionMode string                  `json:"permissionMode,omitempty"`
	ModelOverride  string                  `json:"modelOverride,omitempty"`
	LastActivityAt time.Time               `json:"lastActivityAt"`
	IsCurrent      bool                    `json:"isCurrent"`
	Messages       []remoteSnapshotMessage `json:"messages"`
	// MessagesCutoff 是这条会话"当前回退节点"的时间（RFC3339，空串表示没有节点）。
	// 手机端的消息是**本地缓存 ∪ 快照**（历史分页 + 实时事件都在本地留过一份），
	// 只靠快照过滤挡不住已经被缓存的、被回退掉的那些消息 —— 客户端要拿它把本地缓存里
	// 比节点更新的消息也丢掉（见 apps/web/src/lib/conversation-cutoff.ts）。
	MessagesCutoff string `json:"messagesCutoff,omitempty"`
	// MessagesVisibleAfter 是最近一次回退的时刻：客户端过滤时，比它更新的消息**要留着**
	// （那是回退之后新发生的回合，哪怕是失败的）。判据与服务端的 checkpointVisibilityClause 一致。
	MessagesVisibleAfter string `json:"messagesVisibleAfter,omitempty"`
	// Notices 是最近的状态/诊断事件原文（API 重试、上下文压缩、执行失败等）。
	// 实时的 outbox 事件只在运行中送达，手机重进页面或中途刷新时看不到它们，
	// 所以快照要一并回放，否则"执行失败"这类关键信息一刷新就消失了。
	Notices []remoteSnapshotNotice `json:"notices"`
}

type remoteSnapshotMessage struct {
	Parts           []ContentPart       `json:"parts,omitempty"`
	ID              string              `json:"id"`
	RunID           string              `json:"runId,omitempty"`
	Role            string              `json:"role"`
	Content         string              `json:"content"`
	CreatedAt       time.Time           `json:"createdAt"`
	Attachments     []MessageAttachment `json:"attachments,omitempty"`
	ClientRequestID string              `json:"clientRequestId"`
}

// remoteSnapshotNotice carries one status/diagnostic event verbatim: the phone
// parses it with the same rules the desktop timeline uses, so the two surfaces
// cannot drift into describing the same event differently.
type remoteSnapshotNotice struct {
	ID        string          `json:"id"`
	RunID     string          `json:"runId,omitempty"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"createdAt"`
}

// Mobile receives durable message events in real time. The snapshot is only a
// bounded recovery/bootstrap view, so do not rebuild every historical
// conversation on each sync. Older desktop history remains in SQLite and is
// deliberately outside the mobile relay's hot path.
const (
	remoteSnapshotConversationsPerProject = 1
	// 手机端每个会话最多带这么多条消息。它只是防"几千条短消息"的兜底，真正起作用的是
	// 下面的**总字节预算**：条数上限卡死 20 时，实测的几个活跃会话在手机上只能看到
	// 27~115 条里的 20 条（字符数只剩 30%~53%），而这点量根本撑不起"翻一下刚才说了什么"，
	// 于是用户看到的就是"移动端会丢掉一些历史信息"。
	remoteSnapshotMessagesPerConversation = 200
	// remoteSnapshotMessageBudget 是单个会话的**内容字节**预算，从最新往回装、装不下为止。
	//
	// 用字节而不是条数当闸门：一条 3 万字符的长回复和一条"好"占的配额天差地别，按条数算
	// 只能取两者的较大公约数（旧的 20 条 × 2000 字符），要么裁掉一半对话，要么让快照爆炸。
	// 24 KiB 的取值依据是真机实测：抽查的会话里最大的一个全量消息只有 20.7 KB，也就是说
	// 正常对话在手机上可以**一条不落**地看到底部这一整段。
	//
	// 它不包含每条消息的 JSON 固定开销（id/role/createdAt 约 190 字节/条），所以单会话
	// 序列化后的真实上限 ≈ 24 KiB + 200 条 × 190 B ≈ 62 KB —— 条数上限把开销也一起封住了。
	// 8 个项目全满约 500 KB，远小于云端 32 MB 的快照上限，所以没有为此再压窗口。
	remoteSnapshotMessageBudget = 24 << 10
	// remoteSnapshotMessageReserve 是**留给其余消息**的预算下限：任何一条消息最多吃掉
	// (预算 - reserve)。
	//
	// 没有这条，一条超长粘贴就会把整个窗口挤成一条：实测库里最长的一条消息 47 KB，
	// 预算只有 24 KB，它一旦落在最新那条，手机重进页面就只剩这一条消息 —— 用户看到的现象
	// 与"历史记录没了"一模一样。留下 6 KiB，任何输入下窗口都至少还装得下二十来条短消息。
	// 代价是超过 18 KiB 的消息在手机上会被截断（实测全库 11364 条里只有 8 条，0.07%），
	// 且带截断标记、桌面端原文不动。
	remoteSnapshotMessageReserve = 6 << 10
	// remoteSnapshotMessageMinBytes 是单条消息值得带回去的最小字节数：预算见底时，与其
	// 塞进去半句话，不如整条不带。
	remoteSnapshotMessageMinBytes = 512
	// remoteSnapshotMessageTruncated 是截断标记。以前超长消息是**静默**截断的：手机上看到的
	// 就是一段完整的话，用户没有任何办法知道后半段没了。宁可多一行提示词，也不能假装完整。
	remoteSnapshotMessageTruncated       = "\n\n…（内容过长，手机上已截断）"
	remoteSnapshotNoticesPerConversation = 24
	remoteSnapshotNoticePayloadLimit     = 4096
	// remoteSnapshotNoticeFieldChars 是单条 payload 里**每个字符串字段**的上限。超预算的
	// payload 按字段裁剪（见 shrinkNoticePayload），而不是整条换成 {}。
	remoteSnapshotNoticeFieldChars = 1000
	// 快捷方式库的配额。库是用户手工维护的，正常几十条；给上限是为了防"导入了上千条提示词"
	// 把每个快照都撑到几百 KB（快照每次有事件推进就要重传一次，3 秒节流）。
	remoteSnapshotShortcuts             = 200
	remoteSnapshotShortcutTemplateLimit = 2000
	// 技能扫描（本地目录 / 远端 SSH find+cat / WSL wsl.exe）比一次 SQL 贵得多，而技能只在
	// 安装/卸载时才变。快照路径只读这层 60 秒缓存，扫描在后台补；桌面端的 listSkills 仍是
	// 实时扫描、不受影响。
	remoteSnapshotSkillsTTL = 60 * time.Second
	// remoteSnapshotSkillsScanTimeout 是后台补扫的目标上限（本地扫描 / WSL 4 秒 /
	// SSH 15 秒都受这个 ctx 约束）。快照不等待它，槽位并发限制在 3。注意插件状态查询
	// 内部还有自己的 WSL 发现超时，极端情况下单次补扫可能略超这个值。
	remoteSnapshotSkillsScanTimeout = 30 * time.Second
	// remoteSnapshotSkillsRetryDelay 是扫描失败后的首次重试间隔，后续按指数退避
	// （30s → 60s → … → 10m）。没有退避，一个持续失败的项目（SSH 不可达、WSL 未启动）
	// 会被每个快照请求反复触发后台扫描，数量一多就把扫描槽位长期占满。
	remoteSnapshotSkillsRetryDelay = 30 * time.Second
	remoteSnapshotSkillsRetryMax   = 10 * time.Minute
	// remoteSnapshotSkillsScanConcurrency 与旧的同步实现保持一致：最多 3 个项目同时扫描。
	remoteSnapshotSkillsScanConcurrency = 3
)

// remoteNoticeTypesSQL 是快照回放要带的"运行状态/诊断"事件类型（SQL 片段，值全部是
// 本文件的字面常量，不含任何用户输入）。approval.% 用 LIKE 覆盖 pending/allow/deny/
// aborted/timeout："卡在等工具确认"是重新打开会话时最需要看到的状态，漏掉它用户只会
// 以为程序死了。普通 stderr 仍由实时通道收集。回放审批、Notion 授权提示和补丁
// 匹配失败的首行，避免成批源码上下文挤占快照配额。
const remoteNoticeTypesSQL = `type in ('system','run.failed','run.interrupted','error','turn.failed','stream.error') or type like 'approval.%' or type like 'ask.%'
or (type = 'stderr' and (
	instr(cast(payload as text), 'WARNING: This thread is configured to ask a human for approval.') > 0
	or instr(cast(payload as text), 'ERROR codex_core::tools::router: error=apply_patch verification failed: Failed to find expected lines in ') > 0
	or (instr(cast(payload as text), 'WARN codex_mcp_startup: MCP server unavailable server_name=\"notion\"') > 0
		and instr(cast(payload as text), 'startup still pending; omitted from this turn') > 0)
	or (instr(cast(payload as text), 'ERROR rmcp::transport::worker:') > 0
		and instr(cast(payload as text), 'AuthRequired(AuthRequiredError') > 0
		and instr(cast(payload as text), 'https://mcp.notion.com/.well-known/oauth-protected-resource/') > 0)
))`

// remoteNoticeReplayPredicate 是快照运行记录的完整取数条件：类型命中 remoteNoticeTypesSQL、
// 不是渲染不出来的空转子类型（unrenderedSystemSubtypePredicate）、也不是历史遗留的
// thinking_tokens。
//
// "哪些 system 事件渲染不出来"这条判定与会话历史分页共用一份实现（见 event_replay.go），
// 因为两边答错的代价是同一个：窗口是按条数算的，一条占位却不出卡片的事件，顶掉的就是
// 一条真内容。手机端这边窗口只有 24 格（remoteSnapshotNoticesPerConversation），
// 真机实测过滤前只有 4~10 格是真卡片 —— 一张"后台任务启动"卡片 2~4 分钟就被挤出去，
// 手机上刚看到、退出再进来就没了。
//
// 三段都必须压在 limit 之前 —— 先取 24 条再过滤，窗口仍是被心跳占满的那 24 条。
func remoteNoticeReplayPredicate(alias string) string {
	return "(" + remoteNoticeTypesSQL + ") and not " + unrenderedSystemSubtypePredicate(alias) + " and not " + thinkingTokensPredicate(alias)
}

type remoteCommand struct {
	CommandID      string          `json:"commandId"`
	Type           string          `json:"type"`
	ProjectID      string          `json:"projectId,omitempty"`
	TaskID         string          `json:"taskId,omitempty"`
	IdempotencyKey string          `json:"idempotencyKey"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	ExpiresAt      time.Time       `json:"expiresAt"`
}

var errRemoteCommandExpired = errors.New("remote command expired")

func remoteCommandHash(command remoteCommand) string {
	value := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s", command.Type, command.ProjectID, command.TaskID, command.IdempotencyKey, string(command.Payload))
	digest := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", digest[:])
}

// migrateRemoteControl creates only local durable state. Cloud credentials and
// project source files are intentionally not stored in these tables.
func (s *Server) migrateRemoteControl(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
create table if not exists remote_instance (
		instance_id text primary key,
		status text not null default 'agent_unavailable',
		last_agent_sequence integer not null default 0,
		snapshot_revision integer not null default 0,
		last_seen_at datetime,
		updated_at datetime not null
);
create table if not exists remote_outbox (
		event_id text primary key,
		agent_sequence integer not null unique,
		type text not null,
		task_id text not null default '',
		task_run_id text not null default '',
		payload text not null default '{}',
		created_at datetime not null,
		attempts integer not null default 0,
		next_attempt_at datetime,
		last_error text not null default ''
);
create index if not exists remote_outbox_pending on remote_outbox(next_attempt_at,agent_sequence);
	create table if not exists processed_remote_commands (
		command_id text primary key,
		idempotency_key text not null,
		type text not null,
		status text not null,
		result text not null default '{}',
		received_at datetime not null,
		updated_at datetime not null,
		expires_at datetime not null,
		last_replayed_at datetime,
		request_payload text not null default '{}',
		request_hash text not null default ''
	);
create unique index if not exists processed_remote_commands_idempotency
	on processed_remote_commands(idempotency_key,type);
create index if not exists processed_remote_commands_retention
	on processed_remote_commands(status,updated_at);
`)
	if err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "processed_remote_commands", "request_hash", "text not null default ''"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "processed_remote_commands", "request_payload", "text not null default '{}' "); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "processed_remote_commands", "last_replayed_at", "datetime"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, s.db, "remote_instance", "snapshot_revision", "integer not null default 0"); err != nil {
		return err
	}
	// 已安装版本以前只用事件序列作为快照版本。把既有值接过来，后续 CLI 探测
	// 完成时才能在不伪造业务事件的前提下单独推进快照版本。
	if _, err := s.db.ExecContext(ctx, `update remote_instance set snapshot_revision=last_agent_sequence where snapshot_revision=0`); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `update processed_remote_commands set status='indeterminate',updated_at=? where status='executing'`, time.Now().UTC()); err != nil {
		return err
	}
	var instanceID string
	err = s.db.QueryRowContext(ctx, `select instance_id from remote_instance limit 1`).Scan(&instanceID)
	if errors.Is(err, sql.ErrNoRows) {
		instanceID = uuid.NewString()
		_, err = s.db.ExecContext(ctx, `insert into remote_instance(instance_id,status,updated_at) values(?,?,?)`, instanceID, "agent_unavailable", time.Now().UTC())
	}
	if err != nil {
		return err
	}
	if configured := strings.TrimSpace(s.config.RemoteInstanceID); configured != "" {
		var current string
		if err := s.db.QueryRowContext(ctx, `select instance_id from remote_instance limit 1`).Scan(&current); err == nil && current != configured {
			if _, err := s.db.ExecContext(ctx, `update remote_instance set instance_id=? where instance_id=?`, configured, current); err != nil {
				return err
			}
		}
	}
	return nil
}

// desktopPairingPaths are the only relay endpoints the desktop page itself
// calls: generating a pairing QR code and confirming a pairing request. Both
// describe an action taken by the person sitting at the computer, so they
// cannot be driven by the Agent's process token alone. Keep this list explicit
// and tiny — every other relay endpoint must stay Agent-only, otherwise a
// compromised page session could synthesize Agent sync traffic.
var desktopPairingPaths = map[string]bool{
	"/api/remote/pairing":         true,
	"/api/remote/pairing/confirm": true,
	"/api/remote/pairing/status":  true,
	"/api/remote/agent-status":    true,
	// 当前绑定的是哪台手机。它和生成二维码一样属于"坐在电脑前的人要看的信息"，
	// 所以也走会话令牌这条路；只读，不改任何状态。
	"/api/remote/bindings": true,
	// 主动断开当前手机（手机丢了 / 准备换设备）。它是**坐在电脑前的人**的动作，
	// 和「确认绑定」同一性质：都是电脑端在处置自己的绑定关系。
	"/api/remote/bindings/revoke": true,
}

// validDesktopSession reports whether the request carries the desktop page's
// one-start session token. Only desktop-api mode issues that token; web mode
// has no session and must never satisfy this check.
func (s *Server) validDesktopSession(r *http.Request) bool {
	if s.config.Mode != "desktop-api" {
		return false
	}
	expected := strings.TrimSpace(s.config.SessionToken)
	if expected == "" {
		return false
	}
	provided := strings.TrimSpace(r.Header.Get("X-Milevia-Session"))
	return provided != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

// remoteAgentOnly keeps the relay API off the public desktop/web surface. A
// deployment should set AUTO_REMOTE_AGENT_TOKEN; loopback is accepted only as
// a development fallback when the relay runs beside control-server.
func (s *Server) remoteAgentOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The desktop page holds the session token, not the Agent token, so
		// pairing would otherwise be unreachable from the UI that triggers it.
		if desktopPairingPaths[strings.TrimSuffix(r.URL.Path, "/")] && s.validDesktopSession(r) {
			next.ServeHTTP(w, r)
			return
		}
		if token := strings.TrimSpace(s.config.RemoteAgentToken); token != "" {
			provided := r.Header.Get("X-Milevia-Agent-Token")
			if subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
				writeError(w, http.StatusUnauthorized, errors.New("invalid agent token"))
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		// 桌面宿主会为 sidecar 与 Agent 注入同一随机进程令牌。绝不能在
		// desktop-api 模式降级为“任意 loopback 进程均可信”，否则本机其他
		// 程序可篡改远程凭据或伪造 Agent 同步。
		if s.config.Mode == "desktop-api" {
			writeError(w, http.StatusUnauthorized, errors.New("remote agent token is not configured"))
			return
		}
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			writeError(w, http.StatusUnauthorized, errors.New("remote agent token is not configured"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) updateRemoteStatus(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Status string `json:"status"`
	}
	if !decode(w, r, &input) {
		return
	}
	allowed := map[string]bool{"online": true, "user_session_unavailable": true, "machine_offline": true, "agent_unavailable": true, "sync_error": true}
	if !allowed[input.Status] {
		writeError(w, http.StatusBadRequest, errors.New("invalid remote status"))
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `update remote_instance set status=?,last_seen_at=?,updated_at=?`, input.Status, time.Now().UTC(), time.Now().UTC()); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": input.Status})
}

// updateRemoteCredentials receives the Agent's per-installation cloud
// credential over the authenticated loopback channel. The token remains in
// process memory; the Agent keeps the durable, DPAPI-protected copy.
func (s *Server) updateRemoteCredentials(w http.ResponseWriter, r *http.Request) {
	var input struct {
		CloudURL   string `json:"cloudUrl"`
		InstanceID string `json:"instanceId"`
		AgentToken string `json:"agentToken"`
	}
	if !decode(w, r, &input) {
		return
	}
	input.CloudURL = strings.TrimRight(strings.TrimSpace(input.CloudURL), "/")
	input.InstanceID = strings.TrimSpace(input.InstanceID)
	input.AgentToken = strings.TrimSpace(input.AgentToken)
	if input.CloudURL == "" || input.InstanceID == "" || input.AgentToken == "" {
		writeError(w, http.StatusBadRequest, errors.New("cloudUrl, instanceId and agentToken are required"))
		return
	}
	parsed, err := url.Parse(input.CloudURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		writeError(w, http.StatusBadRequest, errors.New("cloudUrl must be an absolute HTTP(S) URL"))
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `update remote_instance set instance_id=?,updated_at=?`, input.InstanceID, time.Now().UTC()); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.remoteCredentialMu.Lock()
	s.remoteCloudURL = input.CloudURL
	s.remoteCloudToken = input.AgentToken
	s.remoteInstanceID = input.InstanceID
	s.remoteCredentialMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"status": "configured", "instanceId": input.InstanceID})
}

func (s *Server) remoteCloudCredentials() (cloudURL, cloudToken, instanceID string) {
	s.remoteCredentialMu.RLock()
	cloudURL, cloudToken, instanceID = s.remoteCloudURL, s.remoteCloudToken, s.remoteInstanceID
	s.remoteCredentialMu.RUnlock()
	if cloudURL == "" {
		cloudURL = strings.TrimRight(s.config.RemoteCloudURL, "/")
	}
	if cloudToken == "" {
		cloudToken = s.config.RemoteCloudToken
	}
	if instanceID == "" {
		instanceID = s.config.RemoteInstanceID
	}
	return strings.TrimRight(strings.TrimSpace(cloudURL), "/"), strings.TrimSpace(cloudToken), strings.TrimSpace(instanceID)
}

func (s *Server) createRemotePairing(w http.ResponseWriter, r *http.Request) {
	cloudURL, cloudToken, instanceID := s.remoteCloudCredentials()
	if cloudURL == "" || cloudToken == "" {
		writeError(w, http.StatusServiceUnavailable, errors.New("remote Agent is not ready; wait for registration or check milevia-agent.log"))
		return
	}
	if instanceID == "" {
		if err := s.db.QueryRowContext(r.Context(), `select instance_id from remote_instance limit 1`).Scan(&instanceID); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodPost, cloudURL+"/v1/agent/pairings", nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	request.Header.Set("X-Milevia-Agent-Token", cloudToken)
	request.Header.Set("X-Milevia-Instance-ID", instanceID)
	response, err := cloudHTTPClient.Do(request)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		writeError(w, http.StatusBadGateway, fmt.Errorf("cloud pairing failed (%d)", response.StatusCode))
		return
	}
	var value any
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusCreated, value)
}

func (s *Server) confirmRemotePairing(w http.ResponseWriter, r *http.Request) {
	var input struct {
		PairingID string `json:"pairingId"`
	}
	if !decode(w, r, &input) {
		return
	}
	pairingID := strings.TrimSpace(input.PairingID)
	if pairingID == "" {
		writeError(w, http.StatusBadRequest, errors.New("pairingId is required"))
		return
	}
	cloudURL, cloudToken, instanceID := s.remoteCloudCredentials()
	if cloudURL == "" || cloudToken == "" {
		writeError(w, http.StatusServiceUnavailable, errors.New("remote Agent is not ready; wait for registration or check milevia-agent.log"))
		return
	}
	if instanceID == "" {
		if err := s.db.QueryRowContext(r.Context(), `select instance_id from remote_instance limit 1`).Scan(&instanceID); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodPost, cloudURL+"/v1/agent/pairings/"+url.PathEscape(pairingID)+"/confirm", nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	request.Header.Set("X-Milevia-Agent-Token", cloudToken)
	request.Header.Set("X-Milevia-Instance-ID", instanceID)
	response, err := cloudHTTPClient.Do(request)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusConflict {
		writeError(w, http.StatusConflict, errors.New("配对无法确认，请检查扫码状态或重新生成二维码"))
		return
	}
	if response.StatusCode >= 300 {
		writeError(w, http.StatusBadGateway, fmt.Errorf("cloud pairing confirmation failed (%d)", response.StatusCode))
		return
	}
	var value any
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

// remotePairingStatus relays the cloud's pairing-session state to the desktop
// page. The page cannot reach the cloud directly — its origin is the tauri
// protocol, which the cloud's allowed-origin list rejects — so without this
// relay the UI cannot tell that the phone has scanned and submitted, and the
// user is left clicking "confirm" blind.
func (s *Server) remotePairingStatus(w http.ResponseWriter, r *http.Request) {
	pairingID := strings.TrimSpace(r.URL.Query().Get("pairingId"))
	if pairingID == "" {
		writeError(w, http.StatusBadRequest, errors.New("pairingId is required"))
		return
	}
	cloudURL, _, _ := s.remoteCloudCredentials()
	if cloudURL == "" {
		writeError(w, http.StatusServiceUnavailable, errors.New("remote cloud is not configured"))
		return
	}
	// Pairing status carries no secret beyond the random session id, so the
	// cloud serves it publicly and this relay adds no credential of its own.
	request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, cloudURL+"/v1/pairings/"+url.PathEscape(pairingID)+"/status", nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	response, err := cloudHTTPClient.Do(request)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		writeError(w, http.StatusBadGateway, fmt.Errorf("cloud pairing status failed (%d)", response.StatusCode))
		return
	}
	var value any
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

// remoteRevokeBindings 是「解除绑定」按钮的后半段：把这台电脑当前绑定的手机断开。
// 手机丢了、或者准备换设备时，用户必须能在电脑前自己处置 —— 否则只能靠手机来解绑，
// 而那台手机可能已经不在了。
func (s *Server) remoteRevokeBindings(w http.ResponseWriter, r *http.Request) {
	cloudURL, cloudToken, instanceID := s.remoteCloudCredentials()
	if cloudURL == "" || cloudToken == "" || instanceID == "" {
		writeError(w, http.StatusServiceUnavailable, errors.New("remote Agent is not ready; wait for registration or check milevia-agent.log"))
		return
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodPost, cloudURL+"/v1/agent/bindings/revoke", nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	request.Header.Set("X-Milevia-Agent-Token", cloudToken)
	request.Header.Set("X-Milevia-Instance-ID", instanceID)
	response, err := cloudHTTPClient.Do(request)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		writeError(w, http.StatusBadGateway, fmt.Errorf("cloud unbind failed (%d)", response.StatusCode))
		return
	}
	var value any
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

// remoteAgentStatus tells the desktop page whether the computer-side Agent has
// registered with the cloud and published its credential. Without it the page
// cannot distinguish "the cloud is unreachable" from "this computer was never
// enrolled", and clicking "generate QR code" would only ever return 503. The
// agent token itself is never returned — only whether one exists.
//
// lastAgentHeartbeatAt 回答的是另一个问题：**服务还活着吗**。ready 只看凭据在不在，
// Agent 进程崩了它依然是 true —— 于是页面会显示"已就绪"，而手机端其实什么都收不到。
// 心跳时刻让页面能把"收不到心跳"这一档说出来。空字符串表示这次进程启动后还没听到过心跳
// （刚启动 / 从没连上）。⚠️ 心跳只在 Agent 与云端连接建立期间才有（见 remoteOverview），
// 所以它是"没在跑"与"连不上云端"两种原因的共同表现，调用方不许只挑一种说。
func (s *Server) remoteAgentStatus(w http.ResponseWriter, r *http.Request) {
	cloudURL, cloudToken, instanceID := s.remoteCloudCredentials()
	heartbeat := ""
	if nanos := s.remoteAgentHeartbeatAt.Load(); nanos > 0 {
		heartbeat = time.Unix(0, nanos).UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ready":                cloudURL != "" && cloudToken != "",
		"cloudUrl":             cloudURL,
		"instanceId":           instanceID,
		"lastAgentHeartbeatAt": heartbeat,
	})
}

// remoteBindings relays "现在绑在这台电脑上的是哪台手机"。
//
// 一台电脑同一时间只服务一台手机（云端在确认绑定的事务里顶替），所以配对卡片在
// 生成二维码之前必须能说出"你要顶掉的是谁" —— 没有这个信息，用户点完确认才发现
// 另一台手机被踢掉，只能事后猜。只读、且只读自己这台实例。
func (s *Server) remoteBindings(w http.ResponseWriter, r *http.Request) {
	cloudURL, cloudToken, instanceID := s.remoteCloudCredentials()
	if cloudURL == "" || cloudToken == "" || instanceID == "" {
		// 还没注册远程服务时不算错误：页面按"没有绑定信息"渲染即可，
		// 把 503 抛给用户只会让他以为绑定坏了。
		writeJSON(w, http.StatusOK, map[string]any{"instanceId": "", "bindings": []any{}, "ready": false})
		return
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, cloudURL+"/v1/agent/bindings", nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	request.Header.Set("X-Milevia-Agent-Token", cloudToken)
	request.Header.Set("X-Milevia-Instance-ID", instanceID)
	response, err := cloudHTTPClient.Do(request)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		writeError(w, http.StatusBadGateway, fmt.Errorf("cloud bindings lookup failed (%d)", response.StatusCode))
		return
	}
	var value any
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func (s *Server) enqueueRemoteCommand(w http.ResponseWriter, r *http.Request) {
	var command remoteCommand
	if !decode(w, r, &command) {
		return
	}
	command.Type = strings.TrimSpace(command.Type)
	command.IdempotencyKey = strings.TrimSpace(command.IdempotencyKey)
	// conversation.shortcut 让手机端触发电脑端**同一条**快捷方式执行路径
	// （/api/conversations/{id}/shortcuts/{id}/preview|run）：模板里的 ${project.path}
	// 这类变量只有电脑端渲染得出来，命令类快捷方式的 shell 包装也只在服务端有一份实现，
	// 手机端本地拼一遍就会与桌面端分叉。详见 executeRemoteCommand。
	allowed := map[string]bool{"task.create": true, "task.update": true, "task.delete": true, "task.dispatch": true, "task.stop": true, "task.review": true, "task.reopen": true, "conversation.create": true, "conversation.message": true, "conversation.shortcut": true}
	if !allowed[command.Type] || command.IdempotencyKey == "" {
		writeError(w, http.StatusBadRequest, errors.New("type and idempotencyKey are required and must be supported"))
		return
	}
	if len(command.Payload) > 256*1024 {
		writeError(w, http.StatusRequestEntityTooLarge, errors.New("remote command payload is too large"))
		return
	}
	if command.CommandID == "" {
		command.CommandID = uuid.NewString()
	}
	hash := remoteCommandHash(command)
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var existingID, existingHash, existingStatus string
	var existingExpiry time.Time
	err = tx.QueryRowContext(r.Context(), `select command_id,request_hash,status,expires_at from processed_remote_commands where idempotency_key=? and type=?`, command.IdempotencyKey, command.Type).Scan(&existingID, &existingHash, &existingStatus, &existingExpiry)
	if err == nil {
		if existingHash != "" && existingHash != hash {
			_ = tx.Rollback()
			writeError(w, http.StatusConflict, errors.New("idempotency key conflicts with a different command"))
			return
		}
		// The cloud renews its wait when the Agent reports receipt again. Keep
		// the terminal result available if this attempt also loses its reply.
		now := time.Now().UTC()
		if command.CommandID == existingID && !existingExpiry.After(now) && slices.Contains(remoteCommandTerminalStatuses, existingStatus) {
			if _, err = tx.ExecContext(r.Context(), `update processed_remote_commands set last_replayed_at=? where command_id=? and (last_replayed_at is null or last_replayed_at<?)`, now, existingID, now); err == nil {
				err = tx.Commit()
			}
		}
		_ = tx.Rollback()
		if err != nil {
			log.Printf("record remote command replay %s: %v", existingID, err)
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"commandId": existingID, "status": existingStatus, "idempotent": true})
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// The relay replays commands with their original deadline to recover lost
	// results. The delivery window applies only when adding a new command.
	now := time.Now().UTC()
	if command.ExpiresAt.IsZero() {
		command.ExpiresAt = now.Add(5 * time.Minute)
	}
	if !command.ExpiresAt.After(now) || command.ExpiresAt.After(now.Add(15*time.Minute)) {
		_ = tx.Rollback()
		writeError(w, http.StatusBadRequest, errors.New("expiresAt must be within the next 15 minutes"))
		return
	}
	result := json.RawMessage(`{}`)
	requestBody := mustJSON(command)
	_, err = tx.ExecContext(r.Context(), `insert into processed_remote_commands(command_id,idempotency_key,type,status,result,received_at,updated_at,expires_at,request_payload,request_hash) values(?,?,?,?,?,?,?,?,?,?)`, command.CommandID, command.IdempotencyKey, command.Type, "queued", string(result), now, now, command.ExpiresAt.UTC(), requestBody, hash)
	if err != nil {
		_ = tx.Rollback()
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err = tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.wakeRemoteCommandWorker()
	writeJSON(w, http.StatusAccepted, map[string]any{"commandId": command.CommandID, "status": "queued", "idempotent": false})
}

func (s *Server) wakeRemoteCommandWorker() {
	if s.remoteCommandWake == nil {
		return
	}
	select {
	case s.remoteCommandWake <- struct{}{}:
	default:
	}
}

// remoteRelayConfigured reports whether the cloud relay is fully configured.
// When it is not configured there is no consumer to drain the outbox, so task
// events stay local and ordinary desktop deployments do not accumulate data.
func (s *Server) remoteRelayConfigured() bool {
	// The local Agent token only protects the loopback relay API; it does not
	// imply that an Agent is configured to drain the outbox. Require both cloud
	// settings so standalone desktop installs do not accumulate undeliverable
	// events indefinitely.
	cloudURL, cloudToken, _ := s.remoteCloudCredentials()
	return cloudURL != "" && cloudToken != ""
}

func (s *Server) enqueueRemoteEventTx(ctx context.Context, tx *sql.Tx, eventID, taskID, taskRunID, typ string, payload []byte, now time.Time) error {
	return s.enqueueRemoteEventTxWithConversation(ctx, tx, eventID, taskID, taskRunID, "", typ, payload, now)
}

// enqueueRemoteEventTxWithConversation is the conversation-aware form of
// enqueueRemoteEventTx. The outbox row has no conversation column and the CLI
// payloads carry none either, so without stamping the identifier here a relayed
// status event (API retry, context compaction) or execution failure arrives on
// the phone with nothing to attribute it to.
func (s *Server) enqueueRemoteEventTxWithConversation(ctx context.Context, tx *sql.Tx, eventID, taskID, taskRunID, conversationID, typ string, payload []byte, now time.Time) error {
	// 手机快照只包含当前会话，切换会话后仍须能从待处理通知定位项目。
	if conversationID != "" && (typ == "ask.pending" || typ == "approval.pending") {
		var projectID string
		if err := tx.QueryRowContext(ctx, `select project_id from conversations where id=?`, conversationID).Scan(&projectID); err == nil {
			payload = remoteEventPayloadWithID(payload, "projectId", projectID)
		}
	}
	payload = compactRemoteEventPayload(typ, remoteEventPayloadWithConversation(payload, conversationID))
	if _, err := tx.ExecContext(ctx, `update remote_instance set last_agent_sequence=last_agent_sequence+1,snapshot_revision=snapshot_revision+1,updated_at=?`, now); err != nil {
		return err
	}
	var sequence int64
	if err := tx.QueryRowContext(ctx, `select last_agent_sequence from remote_instance limit 1`).Scan(&sequence); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `insert or ignore into remote_outbox(event_id,agent_sequence,type,task_id,task_run_id,payload,created_at) values(?,?,?,?,?,?,?)`, eventID, sequence, typ, taskID, taskRunID, string(payload), now); err != nil {
		return err
	}
	// Wake any held long-poll request so the Agent forwards this event now
	// rather than on its next tick. This fires from inside the caller's
	// transaction: waking a moment early only costs a re-read (see
	// remoteOutboxWakeGrace), while waking late would cost a poll interval on
	// every single event. Callers that own their transaction also wake once
	// more after commit, which makes the common path exact.
	s.wakeRemoteOutbox()
	return nil
}

// remoteEventPayloadWithConversation stamps the conversation identifier into the
// relayed copy of an event payload.
//
// The desktop transcript keeps the original payload; only the outbox copy is
// decorated. Mobile needs it because status/diagnostic events (API retry,
// context compaction, execution failure) are produced by the CLI and therefore
// carry no conversation field of their own, while the outbox envelope has no
// conversation column either — without this stamp the phone can only guess which
// conversation a "正在压缩上下文" or "执行失败" notice belongs to.
func remoteEventPayloadWithConversation(payload []byte, conversationID string) []byte {
	return remoteEventPayloadWithID(payload, "conversationId", conversationID)
}

func remoteEventPayloadWithID(payload []byte, field, id string) []byte {
	if id == "" || len(payload) == 0 {
		return payload
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(payload, &object) != nil || object == nil {
		return payload
	}
	if _, exists := object[field]; exists {
		return payload
	}
	encoded, err := json.Marshal(id)
	if err != nil {
		return payload
	}
	object[field] = encoded
	merged, err := json.Marshal(object)
	if err != nil {
		return payload
	}
	return merged
}

// Remote events are notifications; the complete conversation content is
// recovered from the snapshot. Keep large assistant/tool payloads out of the
// Agent WebSocket frame, whose read limit is intentionally conservative.
func compactRemoteEventPayload(typ string, payload []byte) []byte {
	// Keep small lifecycle payloads (especially conversation.created, which
	// carries the new conversation ID) so mobile can switch views without
	// waiting for a full snapshot. Oversized payloads remain recoverable from
	// the snapshot and must not occupy the Agent WebSocket frame.
	if len(payload) > 256<<10 {
		return []byte(`{}`)
	}
	return payload
}

// enqueueRemoteEvent persists a conversation event for the Agent relay when
// the event was not created inside an existing business transaction (for
// example, orchestration status messages).
func (s *Server) enqueueRemoteEvent(ctx context.Context, eventID, taskID, taskRunID, typ string, payload []byte, now time.Time) error {
	return s.enqueueRemoteEventWithConversation(ctx, eventID, taskID, taskRunID, "", typ, payload, now)
}

// enqueueRemoteEventWithConversation is enqueueRemoteEvent plus the conversation
// stamp described on remoteEventPayloadWithConversation.
func (s *Server) enqueueRemoteEventWithConversation(ctx context.Context, eventID, taskID, taskRunID, conversationID, typ string, payload []byte, now time.Time) error {
	if !s.remoteRelayConfigured() {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.enqueueRemoteEventTxWithConversation(ctx, tx, eventID, taskID, taskRunID, conversationID, typ, payload, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Wake again after the commit so a held poll sees the row on its first
	// read instead of paying the grace re-read.
	s.wakeRemoteOutbox()
	return nil
}

// enqueueRemoteDelta relays an incremental assistant chunk to the mobile relay
// without persisting it or broadcasting it to local subscribers.
//
// Deltas are phone-facing only. The desktop transcript is built from the raw CLI
// envelopes, while every event that goes through appendEvent is stored in the
// conversation's event history and reloaded with it — so persisting one row per
// chunk would bloat that history, and every client's event timeline, for a
// payload no local view renders.
func (s *Server) enqueueRemoteDelta(runID string, payload []byte) {
	if !s.remoteRelayConfigured() {
		return
	}
	if err := s.enqueueRemoteEvent(context.Background(), uuid.NewString(), "", runID, "assistant.delta", payload, time.Now().UTC()); err != nil {
		log.Printf("queue remote assistant.delta event: %v", err)
	}
}

func (s *Server) remoteOverview(w http.ResponseWriter, r *http.Request) {
	// 这个端点就是 Agent 的心跳：它在 750ms 的 tick 里无条件打一次（见 agent.syncSnapshot
	// 开头那次 localGet，它在任何节流判断之前）。记下来才能回答"远程服务到底在不在跑"。
	s.remoteAgentHeartbeatAt.Store(time.Now().UnixNano())
	var item RemoteInstance
	// SQLite returns an expression such as coalesce(...) as text even when both
	// source columns contain timestamps. Scan the raw value and normalize it so
	// the relay health endpoint works with both SQLite and PostgreSQL drivers.
	var observedAt any
	if err := s.db.QueryRowContext(r.Context(), `select instance_id,status,last_agent_sequence,snapshot_revision,coalesce(last_seen_at,updated_at) from remote_instance limit 1`).Scan(&item.InstanceID, &item.Status, &item.LastAgentSequence, &item.SnapshotRevision, &observedAt); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	parsed, err := parseRemoteTimestamp(observedAt)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	item.ObservedAt = parsed
	writeJSON(w, http.StatusOK, item)
}

// advanceRemoteSnapshotRevision records a change that belongs in the mobile
// snapshot but is not a relay event, such as a completed background CLI probe.
func (s *Server) advanceRemoteSnapshotRevision(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `update remote_instance set snapshot_revision=snapshot_revision+1,updated_at=?`, time.Now().UTC())
	return err
}

func parseRemoteTimestamp(value any) (time.Time, error) {
	switch raw := value.(type) {
	case time.Time:
		return raw, nil
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999"} {
			if parsed, err := time.Parse(layout, raw); err == nil {
				return parsed, nil
			}
		}
		return time.Time{}, fmt.Errorf("invalid remote timestamp %q", raw)
	case []byte:
		return parseRemoteTimestamp(string(raw))
	default:
		return time.Time{}, fmt.Errorf("invalid remote timestamp type %T", value)
	}
}

// remoteConversationNotices replays the recent status/diagnostic events of one
// conversation in ascending order, so the phone timeline can interleave them
// with messages using a single rule.
//
// 取的是"真能渲染成卡片"的那些：窗口定长，被心跳占掉的位置就是用户看不到的卡片
// （见 unrenderedSystemSubtypePredicate）。
type remoteSnapshotQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readRemoteConversationNotices(ctx context.Context, queryer remoteSnapshotQueryer, conversationID string, cutoff, rewoundAt *time.Time) ([]remoteSnapshotNotice, error) {
	query := fmt.Sprintf(`select id,run_id,type,payload,created_at from events where conversation_id=? and %s`, remoteNoticeReplayPredicate("events"))
	args := []any{conversationID}
	// 回退过的会话：被回退掉的那些回合的状态事件同样不能再上屏（否则手机端会拿回
	// 一堆用户刚在电脑端丢掉的卡片，而这些卡片背后的事件在会话详情里已经被挡住）。
	if clause, clauseArgs := checkpointVisibilityClause("created_at", cutoff, rewoundAt); clause != "" {
		query += " and " + clause
		args = append(args, clauseArgs...)
	}
	query += ` order by created_at desc,id desc limit ?`
	args = append(args, remoteSnapshotNoticesPerConversation)
	rows, err := queryer.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]remoteSnapshotNotice, 0, remoteSnapshotNoticesPerConversation)
	for rows.Next() {
		var item remoteSnapshotNotice
		var runID sql.NullString
		var payload string
		if err := rows.Scan(&item.ID, &runID, &item.Type, &payload, &item.CreatedAt); err != nil {
			return nil, err
		}
		item.RunID = runID.String
		item.Payload = json.RawMessage(shrinkNoticePayload(payload))
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for left, right := 0, len(items)-1; left < right; left, right = left+1, right-1 {
		items[left], items[right] = items[right], items[left]
	}
	return items, nil
}

func (s *Server) remoteConversationNotices(ctx context.Context, conversationID string) ([]remoteSnapshotNotice, error) {
	cutoff, rewoundAt, err := checkpointVisibilityFor(ctx, s.db, conversationID)
	if err != nil {
		return nil, err
	}
	return readRemoteConversationNotices(ctx, s.db, conversationID, cutoff, rewoundAt)
}

func remoteConversationNoticesTx(ctx context.Context, tx *sql.Tx, conversationID string) ([]remoteSnapshotNotice, error) {
	// 判据跑在调用方的事务上：只有一条 SQLite 连接，事务里再去 s.db 查会死锁。
	cutoff, rewoundAt, err := checkpointVisibilityFor(ctx, tx, conversationID)
	if err != nil {
		return nil, err
	}
	return readRemoteConversationNotices(ctx, tx, conversationID, cutoff, rewoundAt)
}

// shrinkNoticePayload 把超出中继预算的 payload 裁到预算之内，**保留 JSON 结构**。
//
// 以前这里是 `payload = "{}"`，理由是"截断的 JSON 还不如没有，反正事件本身已经告诉手机
// 发生了什么"。后半句是错的：手机的渲染完全由 payload 里的 subtype 驱动
// （noticeFromEventFields → systemItemFromEvent），payload 变成 {} 之后整张卡片直接消失，
// 手机什么也看不到，而那一条事件照样占着窗口的一个位置。
//
// 真机上撞到的正是"后台任务"：task_notification 的 summary 是后台代理交回来的整份报告，
// 三四千字符很常见（实测 5384 字节的一条），于是**同一张卡片实时看得到、退出再进来就没了**
// ——实时通道的预算是 256 KiB（compactRemoteEventPayload），快照这边却是 4 KiB。
//
// 现在按字段裁：字符串逐字段截到 remoteSnapshotNoticeFieldChars，结构（subtype/status/
// task_id…）原样保留，手机仍然渲染得出"后台任务完成 + 截短后的摘要"。预算还是超（字段特别
// 多或者嵌套结构特别大）就把每个字段的上限折半再来一次；连下限都压不进去才退回 {}——
// 到那一步说明这条事件的形状已经不适合进快照了。
//
// **返回值一定不超预算**（除非入参本来就没超）：预算存在的意义就是给快照封顶，任何一条
// 溜过去都会把它重新变成"最坏情况不可知"。所以裁不动的一律退 {}，包括根本不是 JSON 对象的
// 那些——手机端本来也只认对象，退 {} 与保留原样在它那边是同一个结果，差别只在字节数。
//
// **已知缺口（当前形状下不可达，但换一种形状就会踩到）**：只有**字符串字段**会被裁。
// 如果一个超大 payload 的体积长在数组/嵌套对象上（例如 background_tasks_changed 的 tasks
// 里塞了几百个任务），字符串裁剪帮不上忙，这一条最终会退成 {} —— 卡片又消失一次。
// 没有顺手加"截断数组"是因为那种降级会说谎：tasks 变空之后客户端渲染的是
// "后台任务已全部完成"（见 timeline.ts 的 background_tasks_changed 分支），而事实并非如此；
// 宁可不显示，也不能显示一句反话。真出现这种事件时，正确做法是给该子类型单独定降级规则，
// 而不是在这里通用地砍数组。实测库里 12 条超预算的 notice 全是字符串字段撑大的
// （task_notification 的 summary），这条路径一次都没走到。
func shrinkNoticePayload(payload string) string {
	if len(payload) <= remoteSnapshotNoticePayloadLimit {
		return payload
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &fields); err != nil {
		return `{}`
	}
	fieldLimit := remoteSnapshotNoticeFieldChars
	for {
		trimmed, err := json.Marshal(truncateNoticeFields(fields, fieldLimit))
		if err != nil {
			return `{}`
		}
		if len(trimmed) <= remoteSnapshotNoticePayloadLimit {
			return string(trimmed)
		}
		if fieldLimit <= remoteSnapshotNoticeFieldChars/8 {
			return `{}`
		}
		fieldLimit /= 2
	}
}

// truncateNoticeFields 把每个字符串字段截到 limit 个字符（按 rune 边界，中文不会被切半个）。
// 数字、布尔、null 和嵌套结构原样返回：结构里可能有手机端要用的判定字段
// （例如 task_updated 的 patch.is_backgrounded），截断它们只会让卡片判错。
func truncateNoticeFields(fields map[string]json.RawMessage, limit int) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(fields))
	for key, raw := range fields {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			out[key] = raw
			continue
		}
		if len(text) <= limit {
			out[key] = raw
			continue
		}
		encoded, err := json.Marshal(truncateUTF8(text, limit))
		if err != nil {
			out[key] = raw
			continue
		}
		out[key] = encoded
	}
	return out
}

// remoteSnapshotShortcuts 读取手机端要用的快捷方式库。
//
// 与 listShortcuts 共用同一张表，但**不按项目过滤**：一次把 (local + 所有项目绑定) 全取回来，
// 由手机端按 projectIds 自行过滤。这样做的好处是负载只有一份、且不会出现"同一份数据在快照里
// 有两个版本"；代价是手机端多几行过滤代码，而那几行正好也能被单测固定住。
//
// 排序必须与 listShortcuts **逐字一致**（`order by s.sort_order,s.name`），否则同一条库在两端的
// 顺序会不同。曾经这里多写了一个 `s.pinned desc`，理由是"与桌面端 sortQueueTasks 的置顶语义对齐"
// —— 那是任务队列的函数，与快捷方式无关；桌面端并不提升 pinned。实际影响很小（编辑器新建时恒写
// pinned=1、种子也全是 1，所以 pinned desc 目前是个空操作），但它是一处任人误信的假注释，删掉。
func readRemoteSnapshotShortcuts(ctx context.Context, queryer remoteSnapshotQueryer) ([]remoteSnapshotShortcut, error) {
	rows, err := queryer.QueryContext(ctx, `
		select s.id,s.name,s.description,s.kind,s.template,s.scope,s.default_action,s.group_name,s.pinned,s.enabled,s.sort_order,s.created_at,s.updated_at
		from shortcuts s
		order by s.sort_order, s.name
		limit ?`, remoteSnapshotShortcuts)
	if err != nil {
		return nil, err
	}
	items := make([]remoteSnapshotShortcut, 0)
	for rows.Next() {
		shortcut, err := scanShortcut(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, remoteSnapshotShortcut{
			ID:            shortcut.ID,
			Name:          shortcut.Name,
			Description:   shortcut.Description,
			Kind:          shortcut.Kind,
			Template:      truncateUTF8(shortcut.Template, remoteSnapshotShortcutTemplateLimit),
			Scope:         shortcut.Scope,
			DefaultAction: shortcut.DefaultAction,
			GroupName:     shortcut.GroupName,
			Pinned:        shortcut.Pinned,
			Enabled:       shortcut.Enabled,
			SortOrder:     shortcut.SortOrder,
			ProjectIDs:    []string{},
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return items, nil
	}
	// 绑定关系一次查完再回填：逐条调 shortcutProjectIDs 会变成 N+1 次查询，而这个函数
	// 每 3 秒就可能被跑一次。
	bindings, err := queryer.QueryContext(ctx, `select shortcut_id, project_id from shortcut_projects`)
	if err != nil {
		return nil, err
	}
	byShortcut := make(map[string][]string, len(items))
	for bindings.Next() {
		var shortcutID, projectID string
		if err := bindings.Scan(&shortcutID, &projectID); err != nil {
			bindings.Close()
			return nil, err
		}
		byShortcut[shortcutID] = append(byShortcut[shortcutID], projectID)
	}
	if err := bindings.Err(); err != nil {
		bindings.Close()
		return nil, err
	}
	bindings.Close()
	for index := range items {
		if projectIDs, ok := byShortcut[items[index].ID]; ok {
			items[index].ProjectIDs = projectIDs
		}
	}
	return items, nil
}

// snapshotSkillsEntry 是快照路径的技能扫描缓存项。
type snapshotSkillsEntry struct {
	skills []Skill
	at     time.Time
	// complete 标记这次扫描是否完整成功。只有完整结果才值得在后续扫描
	// 只拿到部分结果时保留；部分结果本身也必须能被更新的部分结果替换，
	// 否则一次部分扫描会把手机端技能列表永久冻结在首次结果上。
	complete bool
}

// remoteSnapshotSkills 取某个项目的技能列表（按该项目当前会话的 CLI 过滤）。
//
// **绝不在请求路径上扫描**：本地插件树、WSL 的 wsl.exe、远端 SSH 的 find+cat 都可能耗时
// 几十秒。这段耗时曾让 /api/remote/snapshot 稳定跑到 35~67 秒，Agent 的 60 秒 HTTP 超时
// 随即丢掉整份快照 —— 手机端拿不到新快照，项目磁贴的 running 就长期停在旧值。
//
// 现在的分工：
//   - 有缓存（哪怕已过期）立即返回上一次完整结果；
//   - 过期/未命中时启动一次后台补扫（同一 key 同时只跑一个，失败后 30 秒内不重试）；
//   - 补扫成功后推进一次快照版本号，Agent 下一次心跳就会把带技能的快照重新上传。
//
// 扫描本身复用 discoverProjectSkills：项目级 SKILL.md 覆盖用户级同名技能这类规则只应
// 有一处实现，否则手机端和桌面端会列出不同的技能。
func (s *Server) remoteSnapshotSkills(_ context.Context, project Project, agentID string) []Skill {
	key := project.ID + "\x00" + project.Runner + "\x00" + project.Path + "\x00" + agentID
	now := time.Now()
	s.snapshotSkillsMu.Lock()
	entry, cached := s.snapshotSkillsCache[key]
	stale := !cached || now.Sub(entry.at) >= remoteSnapshotSkillsTTL
	if stale {
		// 失败退避：持续失败的项目（SSH 不可达 / WSL 未启动）不能被每个快照请求
		// 反复触发扫描。缓存本身仍然照常返回。
		if retryAt, ok := s.snapshotSkillsRetry[key]; ok && now.Before(retryAt) {
			stale = false
		}
	}
	loading := false
	if stale {
		if s.snapshotSkillsLoading == nil {
			s.snapshotSkillsLoading = make(map[string]struct{})
		}
		if _, ok := s.snapshotSkillsLoading[key]; !ok {
			s.snapshotSkillsLoading[key] = struct{}{}
			loading = true
		}
	}
	s.snapshotSkillsMu.Unlock()
	if loading {
		// 刻意不纳入 runWG：这里在 HTTP handler 内，Close() 可能已进入 runWG.Wait()，
		// 此时 Add 属于 WaitGroup misuse（既有请求路径同样避免这种时序）。补扫本身
		// 继承 runtimeCtx，关闭时会被取消；最坏只是 Close 后留下一条推进版本号的
		// 错误日志，不影响正确性。
		go s.refreshRemoteSnapshotSkills(key, Project{ID: project.ID, Runner: project.Runner, Path: project.Path}, agentID)
	}
	if cached {
		return entry.skills
	}
	return []Skill{}
}

// refreshRemoteSnapshotSkills 在后台补扫技能并更新缓存。
//
// 缓存策略（与桌面端 GET /skills 的 partial 语义保持一致）：
//   - 完整成功：写入结果，TTL 从此刻算起；
//   - **有部分结果但扫描报错**：照常写入并由快照带给手机（WSL 原生扫描失败但 UNC
//     回退扫到了技能、插件状态查询失败等都属于这一类），TTL 提前到退避窗口结束，
//     后续补扫按失败次数指数退避；已有旧完整结果时保留旧值。丢弃部分结果的实际表现
//     就是手机端“这个项目没有技能”，而桌面端却能看到技能 —— 这正是要避免的两端不一致；
//   - 完全没有结果且报错：不写缓存（不能把失败冒充成“没有技能”），按指数退避重试。
func (s *Server) refreshRemoteSnapshotSkills(key string, project Project, agentID string) {
	defer func() {
		// 补扫跑在裸 goroutine 里（net/http 的 panic 兜底覆盖不到），一次 panic 会
		// 带走整个控制服务。记录堆栈并按一次失败退避，绝不让进程退出；也不让确定性
		// 的 panic 随着每 750ms 的 Agent 心跳反复触发扫描。
		recovered := recover()
		s.snapshotSkillsMu.Lock()
		if recovered != nil {
			log.Printf("[remote snapshot] skill scan panic: %v\n%s", recovered, debug.Stack())
			if s.snapshotSkillsFailures == nil {
				s.snapshotSkillsFailures = make(map[string]int)
			}
			failures := s.snapshotSkillsFailures[key] + 1
			s.snapshotSkillsFailures[key] = failures
			if s.snapshotSkillsRetry == nil {
				s.snapshotSkillsRetry = make(map[string]time.Time)
			}
			s.snapshotSkillsRetry[key] = time.Now().Add(snapshotSkillsRetryDelay(failures))
		}
		delete(s.snapshotSkillsLoading, key)
		s.snapshotSkillsMu.Unlock()
	}()
	base := s.runtimeCtx
	if base == nil {
		// 手工构造的测试 Server 没有 runtimeCtx（New 一定会设）。
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, remoteSnapshotSkillsScanTimeout)
	defer cancel()
	// 全局并发上限：缓存集中过期时，一次快照可能触发多个项目的补扫。等待槽位
	// 也必须受同一个超时约束，否则项目一多就会堆起一串 goroutine。
	slots := s.snapshotSkillsSlots()
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return
	}
	scan := s.snapshotSkillsScan
	if scan == nil {
		scan = s.discoverProjectSkills
	}
	skills, err := scan(ctx, project, agentID, "")
	if skills == nil {
		skills = []Skill{}
	}

	s.snapshotSkillsMu.Lock()
	previous, cached := s.snapshotSkillsCache[key]
	entry, write, changed := nextSnapshotSkillsEntry(previous, cached, skills, err, time.Now())
	if write {
		if s.snapshotSkillsCache == nil {
			s.snapshotSkillsCache = make(map[string]snapshotSkillsEntry)
		}
		s.snapshotSkillsCache[key] = entry
		if entry.complete {
			delete(s.snapshotSkillsRetry, key)
			delete(s.snapshotSkillsFailures, key)
		} else {
			// 部分结果照常写入并立刻可供快照读取，但失败计数不能清零：环境持续
			// 部分失败时必须逐次拉长补扫间隔，否则每个退避窗口都会重扫一轮，
			// 长期占满扫描槽位、拖住其它项目的技能缓存。
			if s.snapshotSkillsFailures == nil {
				s.snapshotSkillsFailures = make(map[string]int)
			}
			failures := s.snapshotSkillsFailures[key] + 1
			s.snapshotSkillsFailures[key] = failures
			if s.snapshotSkillsRetry == nil {
				s.snapshotSkillsRetry = make(map[string]time.Time)
			}
			s.snapshotSkillsRetry[key] = time.Now().Add(snapshotSkillsRetryDelay(failures))
		}
	} else {
		if s.snapshotSkillsFailures == nil {
			s.snapshotSkillsFailures = make(map[string]int)
		}
		failures := s.snapshotSkillsFailures[key] + 1
		s.snapshotSkillsFailures[key] = failures
		if s.snapshotSkillsRetry == nil {
			s.snapshotSkillsRetry = make(map[string]time.Time)
		}
		s.snapshotSkillsRetry[key] = time.Now().Add(snapshotSkillsRetryDelay(failures))
	}
	s.snapshotSkillsMu.Unlock()
	if write && changed {
		// 技能变化不会产生事件流。推进一次快照版本号，Agent 下一次心跳（≤750ms）
		// 就会发现并重新上传快照，手机端不需要等到下一条业务事件。
		// 后台 goroutine 不能用一个无上限的上下文：数据库连接被长写事务占住时
		// 它会一直挂着，虽然不影响请求，但会积压 goroutine。
		updateCtx, cancelUpdate := context.WithTimeout(context.Background(), 5*time.Second)
		updateErr := s.advanceRemoteSnapshotRevision(updateCtx)
		cancelUpdate()
		if updateErr != nil {
			log.Printf("remote snapshot: advance revision after skill scan: %v", updateErr)
		}
	}
}

// nextSnapshotSkillsEntry 决定一次扫描结果如何写入缓存。
// 返回 (缓存项, 是否写入, 内容是否变化)。
func nextSnapshotSkillsEntry(previous snapshotSkillsEntry, cached bool, skills []Skill, scanErr error, now time.Time) (snapshotSkillsEntry, bool, bool) {
	if scanErr != nil {
		if cached && previous.complete {
			// 上一次的完整结果比这次的部分结果更完整：保留旧值，等退避窗口
			// 结束后再重试，避免手机端技能列表无谓缩水。
			return previous, false, false
		}
		if len(skills) == 0 {
			// 没有任何可用结果：不能把失败冒充成“这个项目没有技能”。
			return previous, false, false
		}
		// 首次扫描只有部分结果（例如 WSL 原生扫描失败但 UNC 回退扫到了技能）：
		// 写入并由快照带给手机，同时缩短缓存窗口，退避后重试完整扫描。
		// 已有旧部分结果时同样覆盖：扫描环境持续部分失败并不代表技能不会变化，
		// 保留旧值会让手机端与桌面端长期不一致。
		offset := remoteSnapshotSkillsTTL - remoteSnapshotSkillsRetryDelay
		if offset < 0 {
			offset = 0
		}
		changed := !cached || !slices.Equal(previous.skills, skills)
		return snapshotSkillsEntry{skills: skills, at: now.Add(-offset)}, true, changed
	}
	changed := !cached || !previous.complete || !slices.Equal(previous.skills, skills)
	return snapshotSkillsEntry{skills: skills, at: now, complete: true}, true, changed
}

// snapshotSkillsRetryDelay 是指数退避：30s、60s、2m……封顶 10 分钟。
// 持续失败的项目不能按固定节奏反复占用扫描槽位。
func snapshotSkillsRetryDelay(failures int) time.Duration {
	delay := remoteSnapshotSkillsRetryDelay
	for attempt := 1; attempt < failures && delay < remoteSnapshotSkillsRetryMax; attempt++ {
		delay *= 2
	}
	if delay > remoteSnapshotSkillsRetryMax {
		delay = remoteSnapshotSkillsRetryMax
	}
	return delay
}

func (s *Server) snapshotSkillsSlots() chan struct{} {
	s.snapshotSkillsMu.Lock()
	defer s.snapshotSkillsMu.Unlock()
	if s.snapshotSkillsScanSlots == nil {
		s.snapshotSkillsScanSlots = make(chan struct{}, remoteSnapshotSkillsScanConcurrency)
	}
	return s.snapshotSkillsScanSlots
}

func (s *Server) remoteSnapshot(w http.ResponseWriter, r *http.Request) {
	tx, err := s.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	var revision int64
	if err := tx.QueryRowContext(r.Context(), `select snapshot_revision from remote_instance limit 1`).Scan(&revision); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	snapshot := remoteSnapshot{SnapshotRevision: revision, ObservedAt: time.Now().UTC(), Projects: make([]remoteSnapshotProject, 0), Shortcuts: make([]remoteSnapshotShortcut, 0)}
	// 快捷方式库与项目/任务无关，先取一次填到顶层。取失败不让整个快照失败：
	// 手机端拿到一份"没有快捷方式"的快照，仍能看会话、发消息，比整页空白好得多。
	shortcuts, shortcutsErr := readRemoteSnapshotShortcuts(r.Context(), tx)
	if shortcutsErr == nil {
		snapshot.Shortcuts = shortcuts
	} else {
		log.Printf("remote snapshot: load shortcuts: %v", shortcutsErr)
	}
	rows, err := tx.QueryContext(r.Context(), `
		select
			p.id,
			p.name,
			coalesce(nullif(p.runner_id,''),p.runner),
			p.path,
			p.git_branch,
			p.created_at,
			case when exists(select 1 from conversations c where c.project_id=p.id and c.status='running') then 1 else 0 end
		from projects p
		order by p.created_at desc`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	projects := make([]remoteSnapshotProject, 0)
	paths := make([]string, 0)
	for rows.Next() {
		var project remoteSnapshotProject
		var path string
		if err := rows.Scan(&project.ID, &project.Name, &project.Runner, &path, &project.GitBranch, &project.CreatedAt, &project.Running); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		project.Environment = string(s.resolveAgentTargetEnv(project.Runner, path))
		projects = append(projects, project)
		paths = append(paths, path)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := rows.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	for index := range projects {
		project := &projects[index]
		project.Tasks = make([]remoteSnapshotTask, 0)
		taskRows, err := tx.QueryContext(r.Context(), `select id,title,description,priority,status,updated_at from tasks where project_id=? order by position,id`, project.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		for taskRows.Next() {
			var task remoteSnapshotTask
			if err := taskRows.Scan(&task.ID, &task.Title, &task.Description, &task.Priority, &task.Status, &task.UpdatedAt); err != nil {
				taskRows.Close()
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			project.Tasks = append(project.Tasks, task)
		}
		if err := taskRows.Err(); err != nil {
			taskRows.Close()
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		taskRows.Close()
		project.Conversations = make([]remoteSnapshotConversation, 0) // The active conversation is enough to make a project immediately usable
		// on mobile. Do not turn a recovery snapshot into a full history export.
		// 与桌面 /api/projects/{id}/conversations 同口径：托管内部角色会话不进入普通会话目录。
		conversationRows, err := tx.QueryContext(r.Context(), `select id,title,status,agent_id,permission_mode,model_override,last_activity_at,is_current from conversations where project_id=? and id not like 'insight-quota-%' and not exists(select 1 from supervision_conversation_links l where l.conversation_id=conversations.id) order by is_current desc,last_activity_at desc,id desc limit ?`, project.ID, remoteSnapshotConversationsPerProject)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		for conversationRows.Next() {
			var conversation remoteSnapshotConversation
			if err := conversationRows.Scan(&conversation.ID, &conversation.Title, &conversation.Status, &conversation.AgentID, &conversation.PermissionMode, &conversation.ModelOverride, &conversation.LastActivityAt, &conversation.IsCurrent); err != nil {
				conversationRows.Close()
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			conversation.Messages = make([]remoteSnapshotMessage, 0)
			// 每条会话都带上可见性边界：手机端可以切到其中任意一条，而它的消息是
			// "本地历史缓存 ∪ 快照"，客户端要拿这个值把缓存里被回退掉的条目也丢掉。
			if cutoff, rewoundAt, visibilityErr := checkpointVisibilityFor(r.Context(), tx, conversation.ID); visibilityErr != nil {
				conversationRows.Close()
				writeError(w, http.StatusInternalServerError, visibilityErr)
				return
			} else {
				conversation.MessagesCutoff = checkpointCutoffValue(cutoff)
				conversation.MessagesVisibleAfter = checkpointCutoffValue(rewoundAt)
			}
			project.Conversations = append(project.Conversations, conversation)
		}
		if err := conversationRows.Err(); err != nil {
			conversationRows.Close()
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		conversationRows.Close()
		if len(project.Conversations) > 0 {
			conversation := &project.Conversations[0]
			// 回退过的会话：快照要按节点时间过滤，否则手机端会把用户刚在电脑端丢掉的
			// 那些回合原样拿回来（会话详情已经过滤了，快照漏掉就是两端显示不一致）。
			// 同一个 cutoff 还要带给客户端：手机端的消息是本地缓存 ∪ 快照，光过滤快照挡不住
			// 已经在本地缓存里的那几轮。
			cutoff, rewoundAt, cutoffErr := checkpointVisibilityFor(r.Context(), tx, conversation.ID)
			if cutoffErr != nil {
				writeError(w, http.StatusInternalServerError, cutoffErr)
				return
			}
			conversation.MessagesCutoff = checkpointCutoffValue(cutoff)
			conversation.MessagesVisibleAfter = checkpointCutoffValue(rewoundAt)
			// 消息从最新往回装，装到预算用尽为止（详见 remoteSnapshotMessageBudget）。
			// 每条最多吃掉「预算 - reserve」，超出的部分截断并留下标记。
			messageQuery := `select id,run_id,role,content,created_at,attachments,client_request_id,parts,` + legacyMediaWorkspaceSQL + ` from messages where conversation_id=? and parent_tool_use_id=''`
			messageArgs := []any{conversation.ID}
			if clause, clauseArgs := checkpointVisibilityClause("created_at", cutoff, rewoundAt); clause != "" {
				messageQuery += " and " + clause
				messageArgs = append(messageArgs, clauseArgs...)
			}
			messageQuery += ` order by created_at desc,id desc limit ?`
			messageArgs = append(messageArgs, remoteSnapshotMessagesPerConversation)
			messageRows, err := tx.QueryContext(r.Context(), messageQuery, messageArgs...)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			remaining := remoteSnapshotMessageBudget
			messageIndex := 0
			for messageRows.Next() {
				var message remoteSnapshotMessage
				var rawAttachments, rawParts, legacyWorkspace string
				if err := messageRows.Scan(&message.ID, &message.RunID, &message.Role, &message.Content, &message.CreatedAt, &rawAttachments, &message.ClientRequestID, &rawParts, &legacyWorkspace); err != nil {
					messageRows.Close()
					writeError(w, http.StatusInternalServerError, err)
					return
				}
				message.Attachments = decodeAttachments(rawAttachments)
				attachmentBytes := 0
				if len(message.Attachments) > 0 {
					attachmentBytes = len(attachmentJSON(message.Attachments))
				}
				message.Parts = historyMediaParts(rawParts, legacyWorkspace, message.Content)
				mediaBytes := 0
				if len(message.Parts) > 0 {
					// Escaped paths can exceed the entire snapshot. Keep the newest
					// message and reserve space for text and preceding messages.
					partLimit := min(remaining, remoteSnapshotMessageBudget-remoteSnapshotMessageReserve) - attachmentBytes - min(len(message.Content), remoteSnapshotMessageMinBytes)
					for len(message.Parts) > 0 {
						if n := len(mustJSON(message.Parts)); n <= partLimit {
							mediaBytes = n
							break
						}
						message.Parts = message.Parts[:len(message.Parts)-1]
					}
					if len(message.Parts) == 0 && message.Content == "" {
						break
					}
				}
				if attachmentBytes+mediaBytes > remaining {
					break
				}
				remaining -= attachmentBytes + mediaBytes
				// 任何一条消息最多吃掉 预算 - reserve（见 remoteSnapshotMessageReserve）：
				// 既让最新那条能完整显示（只要它没超这个数），也保证无论**哪一条**特别长，
				// 窗口都不会被它挤空。其余按剩余预算裁到装不下为止。
				allowance := min(remaining, remoteSnapshotMessageBudget-remoteSnapshotMessageReserve-mediaBytes)
				if len(message.Content) > allowance {
					// 预算不够就到此为止：再往前的更旧，一条都不带了。
					// 手机端目前没有"翻更早的消息"这条路（它只看快照），所以这里的取舍是
					// "边界往前挪到哪"，而不是"少了能补回来"。
					if allowance < remoteSnapshotMessageMinBytes {
						break
					}
					cut := allowance - len(remoteSnapshotMessageTruncated)
					message.Content = truncateUTF8(message.Content, cut) + remoteSnapshotMessageTruncated
				}
				remaining -= len(message.Content)
				conversation.Messages = append(conversation.Messages, message)
				messageIndex++
			}
			if err := messageRows.Err(); err != nil {
				messageRows.Close()
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			if err := messageRows.Close(); err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			for left, right := 0, len(conversation.Messages)-1; left < right; left, right = left+1, right-1 {
				conversation.Messages[left], conversation.Messages[right] = conversation.Messages[right], conversation.Messages[left]
			}
			notices, err := remoteConversationNoticesTx(r.Context(), tx, conversation.ID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			conversation.Notices = notices
		}
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	snapshot.Projects = projects
	s.populateRemoteSnapshotAgents(projects)
	// 技能只读缓存、过期即触发后台补扫：这里不再有任何文件系统 / WSL / SSH 扫描，
	// 快照响应时间只取决于上面的 SQL（毫秒级）。原因见 remoteSnapshotSkills 的注释。
	for index := range projects {
		project := &projects[index]
		project.Skills = []Skill{}
		if len(project.Conversations) == 0 {
			continue
		}
		stored := Project{ID: project.ID, Runner: project.Runner, Path: paths[index]}
		project.Skills = s.remoteSnapshotSkills(r.Context(), stored, project.Conversations[0].AgentID)
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func (s *Server) populateRemoteSnapshotAgents(projects []remoteSnapshotProject) {
	firstByRunner := make(map[string]int)
	for index := range projects {
		project := &projects[index]
		if first, ok := firstByRunner[project.Runner]; ok {
			probed := &projects[first]
			project.AgentProbeOK = probed.AgentProbeOK
			project.AgentProbeError = probed.AgentProbeError
			project.AgentProbePending = probed.AgentProbePending
			project.AgentStatuses = probed.AgentStatuses
			continue
		}
		firstByRunner[project.Runner] = index
		// 未注册的 WSL runner 由后台保活流程恢复。
		meta, probeOK, probeError, err := s.registeredProbeTarget(project.Runner)
		if err != nil {
			project.AgentProbeError = err.Error()
		} else {
			project.AgentProbeError = probeError
		}
		project.AgentProbeOK = probeOK
		if !probeOK {
			continue
		}
		statuses, hasCache, fresh := s.cachedAgentStatusesForRemote(meta.ID)
		if hasCache {
			project.AgentStatuses = statuses
		}
		if !fresh {
			s.triggerAgentProbeForRemote(meta)
		}
		if !hasCache {
			project.AgentProbePending = s.remoteAgentProbePending(meta.ID)
		}
	}
}

const (
	// maxRemoteOutboxWaitSeconds bounds how long one long-poll may be held. It
	// stays well under the Agent's HTTP client timeout so a held request is
	// never the thing that trips it.
	maxRemoteOutboxWaitSeconds = 25
	// remoteOutboxWakeGrace covers the window between a writer inserting into
	// remote_outbox inside its transaction and that transaction committing. A
	// wake-up is sent from inside the transaction, so the first read after a
	// wake-up can legitimately see nothing yet; re-reading once after this
	// pause makes the fast path deterministic without polling in the steady
	// state.
	remoteOutboxWakeGrace = 15 * time.Millisecond
)

// remoteOutboxWaker broadcasts "the remote outbox changed" to every held
// long-poll request.
//
// A buffered channel (the shape used for remoteCommandWake, where exactly one
// worker consumes the signal) would be wrong here: it can only wake one waiter,
// and a signal sent while nobody is selecting is consumed by the next waiter
// even though it refers to an already-drained row. Closing and replacing the
// channel wakes all current waiters, and a waiter that captures the channel
// before its read can never miss a wake-up that lands mid-flight.
type remoteOutboxWaker struct {
	mu   sync.Mutex
	next chan struct{}
}

func newRemoteOutboxWaker() *remoteOutboxWaker {
	return &remoteOutboxWaker{next: make(chan struct{})}
}

func (w *remoteOutboxWaker) wait() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.next
}

func (w *remoteOutboxWaker) wake() {
	w.mu.Lock()
	defer w.mu.Unlock()
	close(w.next)
	w.next = make(chan struct{})
}

// outboxWaker lazily creates the waker so tests that build a Server literal
// still get a working long-poll instead of a nil dereference.
func (s *Server) outboxWaker() *remoteOutboxWaker {
	s.remoteOutboxWakeMu.Lock()
	defer s.remoteOutboxWakeMu.Unlock()
	if s.remoteOutboxWake == nil {
		s.remoteOutboxWake = newRemoteOutboxWaker()
	}
	return s.remoteOutboxWake
}

func (s *Server) wakeRemoteOutbox() {
	s.remoteOutboxWakeMu.Lock()
	waker := s.remoteOutboxWake
	s.remoteOutboxWakeMu.Unlock()
	if waker != nil {
		waker.wake()
	}
}

func (s *Server) readRemoteOutbox(ctx context.Context, limit int) ([]remoteOutboxItem, error) {
	// Events that exhausted their delivery budget stay in the table as a
	// durable record but leave the delivery window. Without this bound a
	// single undeliverable event (for example one the cloud permanently
	// rejects) would sit at the head of this ordered batch forever and starve
	// every event behind it.
	//
	// ⚠️ 这里**不要**再加 `created_at >= 窗口` 这样的过滤条件。加过一版，真机库上
	// （138 万行积压）实测：无过滤 0.8ms、加过滤 2659ms —— 因为符合条件的行都在
	// agent_sequence 的**末尾**，扫描要走过整张表才能凑够 limit 的条数，而每一次
	// 读取都持着那条唯一的 SQLite 连接，等于把整个服务按在地上。合成库上对照过
	// 多种写法（含建 (created_at, agent_sequence) 索引、子查询定下界），只要存在
	// 大量过期行，就都退化成全表扫描。
	//
	// 过期行由 remote_outbox_retention.go 的清理**删掉**（每 5 分钟一趟，启动后
	// 几秒就开始），所以"不投递过期事件"这件事由删除保证，不由读取时的谓词保证。
	rows, err := s.db.QueryContext(ctx, `select event_id,agent_sequence,type,task_id,task_run_id,payload,created_at from remote_outbox where (next_attempt_at is null or next_attempt_at<=?) and attempts < ? order by agent_sequence limit ?`, time.Now().UTC(), maxRemoteOutboxAttempts, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]remoteOutboxItem, 0)
	for rows.Next() {
		var item remoteOutboxItem
		var payload string
		if err := rows.Scan(&item.EventID, &item.AgentSequence, &item.Type, &item.TaskID, &item.TaskRunID, &payload, &item.CreatedAt); err != nil {
			return nil, err
		}
		item.Payload = json.RawMessage(payload)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Server) remoteOutbox(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed <= 500 {
			limit = parsed
		}
	}
	// wait seconds lets the Agent hold the request open instead of asking every
	// 200ms. Absent or invalid, this stays a plain read so older Agents are
	// unaffected.
	wait := time.Duration(0)
	if raw := r.URL.Query().Get("wait"); raw != "" {
		if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
			if seconds > maxRemoteOutboxWaitSeconds {
				seconds = maxRemoteOutboxWaitSeconds
			}
			wait = time.Duration(seconds) * time.Second
		}
	}
	if wait <= 0 {
		items, err := s.readRemoteOutbox(r.Context(), limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, items)
		return
	}

	deadline := time.Now().Add(wait)
	gracePending := false
	for {
		// Capture the wake channel before reading. A wake-up sent while this
		// read is in flight closes the channel we already hold, so the select
		// below returns immediately instead of waiting out the whole window.
		pending := s.outboxWaker().wait()
		items, err := s.readRemoteOutbox(r.Context(), limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if len(items) > 0 || !time.Now().Before(deadline) {
			writeJSON(w, http.StatusOK, items)
			return
		}
		if gracePending {
			// Woken but still empty: the writer had not committed yet. Pause
			// once so the next read observes the committed row.
			gracePending = false
			if !sleepWithContext(r.Context(), remoteOutboxWakeGrace) {
				return
			}
			continue
		}
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-pending:
			gracePending = true
		case <-timer.C:
		}
		timer.Stop()
	}
}

// sleepWithContext reports whether the full duration elapsed before the request
// was cancelled.
func sleepWithContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *Server) ackRemoteOutbox(w http.ResponseWriter, r *http.Request) {
	var input struct {
		AcceptedThrough int64    `json:"acceptedThrough"`
		EventIDs        []string `json:"eventIds"`
	}
	if !decode(w, r, &input) {
		return
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if input.AcceptedThrough > 0 {
		if _, err = tx.ExecContext(r.Context(), `delete from remote_outbox where agent_sequence<=?`, input.AcceptedThrough); err != nil {
			_ = tx.Rollback()
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	for _, id := range input.EventIDs {
		if strings.TrimSpace(id) == "" {
			continue
		}
		if _, err = tx.ExecContext(r.Context(), `delete from remote_outbox where event_id=?`, id); err != nil {
			_ = tx.Rollback()
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "acknowledged"})
}

// failRemoteOutbox schedules a retry for an event the cloud refused. With
// permanent=true the event can never succeed (the cloud reported a durable
// conflict), so it is dropped instead of being retried until it exhausts the
// attempt budget and blocks the queue head.
func (s *Server) failRemoteOutbox(w http.ResponseWriter, r *http.Request) {
	var input struct {
		EventIDs  []string `json:"eventIds"`
		Error     string   `json:"error"`
		Permanent bool     `json:"permanent"`
	}
	if !decode(w, r, &input) {
		return
	}
	if len(input.EventIDs) == 0 || len(input.EventIDs) > 500 {
		writeError(w, http.StatusBadRequest, errors.New("eventIds must contain between 1 and 500 items"))
		return
	}
	if len(input.Error) > 2000 {
		// last_error 会在手机端诊断里显示，按字节限额截断时要退到完整字符边界。
		input.Error = truncateUTF8(input.Error, 2000)
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	status := "scheduled"
	for _, id := range input.EventIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if input.Permanent {
			// Keep the rejection visible in the service log; the row itself is
			// removed so it cannot starve later events.
			log.Printf("drop undeliverable remote event %s: %s", id, input.Error)
			if _, err = tx.ExecContext(r.Context(), `delete from remote_outbox where event_id=?`, id); err != nil {
				_ = tx.Rollback()
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			status = "dropped"
			continue
		}
		_, err = tx.ExecContext(r.Context(), `update remote_outbox set attempts=attempts+1,next_attempt_at=datetime(?, '+' || min(3600, max(5, 5 * (1 << min(attempts, 8)))) || ' seconds'),last_error=? where event_id=?`, now, input.Error, id)
		if err != nil {
			_ = tx.Rollback()
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status})
}

func (s *Server) getRemoteCommand(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "commandID")
	var command remoteCommand
	var requestPayload, result string
	var status string
	if err := s.db.QueryRowContext(r.Context(), `select command_id,type,idempotency_key,status,result,expires_at,request_payload from processed_remote_commands where command_id=?`, id).Scan(&command.CommandID, &command.Type, &command.IdempotencyKey, &status, &result, &command.ExpiresAt, &requestPayload); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("remote command not found"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	command.Payload = json.RawMessage(requestPayload)
	writeJSON(w, http.StatusOK, map[string]any{"command": command, "status": status, "result": json.RawMessage(result)})
}

func (s *Server) updateRemoteCommand(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "commandID")
	var input struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if !decode(w, r, &input) {
		return
	}
	allowed := map[string]bool{"received": true, "executing": true, "completed": true, "failed": true, "expired": true, "indeterminate": true, "cancelled": true}
	if !allowed[input.Status] {
		writeError(w, http.StatusBadRequest, errors.New("invalid command status"))
		return
	}
	if len(input.Result) == 0 {
		input.Result = json.RawMessage(`{}`)
	}
	if !json.Valid(input.Result) || len(input.Result) > 256*1024 {
		writeError(w, http.StatusBadRequest, errors.New("result must be valid JSON and smaller than 256 KiB"))
		return
	}
	now := time.Now().UTC()
	result, err := s.db.ExecContext(r.Context(), `update processed_remote_commands set status=?,result=?,updated_at=? where command_id=? and status not in ('completed','failed','expired','cancelled','indeterminate')`, input.Status, string(input.Result), now, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	changed, _ := result.RowsAffected()
	if changed == 0 {
		var current string
		if err := s.db.QueryRowContext(r.Context(), `select status from processed_remote_commands where command_id=?`, id).Scan(&current); errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("remote command not found"))
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		} else if current != input.Status {
			writeError(w, http.StatusConflict, errors.New("remote command is already terminal or has changed"))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"commandId": id, "status": input.Status})
}

// startRemoteCommandWorker is the local consumer for commands submitted by a
// trusted Agent relay. Claiming and completing a command are both durable, so
// a process crash cannot silently turn a remote request into a successful task.
func (s *Server) startRemoteCommandWorker() {
	s.runWG.Add(1)
	go func() {
		defer s.runWG.Done()
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-s.runtimeCtx.Done():
				return
			case <-ticker.C:
				s.processOneRemoteCommand(s.runtimeCtx)
			case <-s.remoteCommandWake:
				s.processOneRemoteCommand(s.runtimeCtx)
			}
		}
	}()
}

func (s *Server) processOneRemoteCommand(ctx context.Context) {
	var command remoteCommand
	var status string
	var payload string
	err := func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var id, typ, idem string
		var expires time.Time
		if err := tx.QueryRowContext(ctx, `select command_id,type,request_payload,idempotency_key,expires_at,status from processed_remote_commands where status='queued' order by received_at limit 1`).Scan(&id, &typ, &payload, &idem, &expires, &status); err != nil {
			return err
		}
		if expires.Before(time.Now().UTC()) {
			_, err = tx.ExecContext(ctx, `update processed_remote_commands set status='expired',updated_at=? where command_id=? and status='queued'`, time.Now().UTC(), id)
			if err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			return errRemoteCommandExpired
		}
		// The request body remains opaque in storage so command schemas can evolve.
		command.CommandID, command.Type, command.IdempotencyKey, command.ExpiresAt = id, typ, idem, expires
		if err := json.Unmarshal([]byte(payload), &command); err != nil {
			command.Payload = json.RawMessage(payload)
		}
		result, err := tx.ExecContext(ctx, `update processed_remote_commands set status='executing',updated_at=? where command_id=? and status='queued'`, time.Now().UTC(), id)
		if err != nil {
			return err
		}
		changed, _ := result.RowsAffected()
		if changed != 1 {
			return sql.ErrNoRows
		}
		return tx.Commit()
	}()
	if errors.Is(err, errRemoteCommandExpired) || errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		return
	}
	// A single worker goroutine drains this queue, so one slow command would
	// otherwise hold up every command behind it. Bound each execution and let
	// the failure surface as a normal command failure.
	execCtx, cancel := context.WithTimeout(ctx, remoteCommandTimeout)
	result, execErr := s.executeRemoteCommand(execCtx, command)
	cancel()
	finalStatus := "completed"
	if execErr != nil {
		finalStatus = "failed"
		// 走本地化而不是裸 execErr.Error()：这条 result 会经云端回到手机，
		// 手机端的 commandFailureDetail 把它当文案直接显示（再拼在"快捷方式执行失败："后面）。
		// 兜底句也必须是**远程命令自己的**：errorText 的兜底是"任务执行失败，请查看任务日志
		// 后重试。"，而手机端那条链上没有"任务日志"可看，拼出来会是
		// "快捷方式执行失败：任务执行失败，请查看任务日志后重试。：taskId is required"
		// —— 两层前缀 + 一个指不到的地方。这里多为英文校验错误（taskId is required 之类），
		// 所以兜底句要能自然接住它们。
		result = map[string]string{"error": localizedErrorText(execErr, "这条远程命令没能完成，请稍后重试。")}
	}
	encoded := mustJSON(result)
	s.finalizeRemoteCommand(command.CommandID, finalStatus, encoded)
}

// finalizeRemoteCommand persists the terminal state independently of the
// command execution context. A transient SQLite error must not strand a
// command in "executing" forever, so retry a few times before surfacing a
// durable error in the service log for manual recovery.
func (s *Server) finalizeRemoteCommand(commandID, status string, result []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		_, err = s.db.ExecContext(ctx, `update processed_remote_commands set status=?,result=?,updated_at=? where command_id=? and status='executing'`, status, result, time.Now().UTC(), commandID)
		if err == nil {
			return
		}
		if attempt < 2 {
			timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				break
			case <-timer.C:
			}
			if ctx.Err() != nil {
				break
			}
		}
	}
	log.Printf("finalize remote command %s (%s): %v", commandID, status, err)
}

func (s *Server) executeRemoteCommand(ctx context.Context, command remoteCommand) (any, error) {
	if command.Type == "conversation.create" {
		if command.ProjectID == "" {
			return nil, errors.New("projectId is required")
		}
		return s.executeRemoteHTTPCommand(ctx, http.MethodPost, "/api/projects/"+command.ProjectID+"/conversations?new=true", command.ProjectID, "", "", s.createConversation, command.Payload)
	}
	if command.Type == "conversation.message" {
		var input struct {
			ConversationID  string              `json:"conversationId"`
			Content         string              `json:"content"`
			ClientRequestID string              `json:"clientRequestId,omitempty"`
			Attachments     []MessageAttachment `json:"attachments,omitempty"`
		}
		if err := json.Unmarshal(command.Payload, &input); err != nil {
			return nil, errors.New("conversation message payload is invalid")
		}
		input.ConversationID = strings.TrimSpace(input.ConversationID)
		input.Content = strings.TrimSpace(input.Content)
		if input.ConversationID == "" || (input.Content == "" && len(input.Attachments) == 0) {
			return nil, errors.New("conversationId and content are required")
		}
		return s.executeRemoteHTTPCommand(ctx, http.MethodPost, "/api/conversations/"+input.ConversationID+"/messages", "", "", input.ConversationID, s.sendMessage, mustJSON(input))
	}
	if command.Type == "conversation.shortcut" {
		var input struct {
			ConversationID string            `json:"conversationId"`
			ShortcutID     string            `json:"shortcutId"`
			Action         string            `json:"action"`
			Variables      map[string]string `json:"variables,omitempty"`
		}
		if err := json.Unmarshal(command.Payload, &input); err != nil {
			return nil, errors.New("conversation shortcut payload is invalid")
		}
		input.ConversationID = strings.TrimSpace(input.ConversationID)
		input.ShortcutID = strings.TrimSpace(input.ShortcutID)
		input.Action = strings.TrimSpace(input.Action)
		if input.ConversationID == "" || input.ShortcutID == "" {
			return nil, errors.New("conversationId and shortcutId are required")
		}
		// preview 与 run 走各自原本的 handler：渲染规则（含 ${project.path} 这类电脑端才有的
		// 变量）、命令类快捷方式的 shell 包装、confirm 的前置校验、shortcut_runs 审计记录，
		// 全部复用同一份实现，手机端不可能和桌面端跑出不同结果。
		//   fill  → 只渲染，内容回给手机端填进它自己的输入框（桌面端的 fill 是填桌面输入框，
		//           在手机上那个语义无意义，所以这里只取渲染结果）。
		//   run / confirm → 真的执行，与桌面端点击完全一致。
		if input.Action == "fill" {
			return s.executeRemoteHTTPCommand(ctx, http.MethodPost,
				"/api/conversations/"+input.ConversationID+"/shortcuts/"+input.ShortcutID+"/preview",
				"", "", input.ConversationID, s.previewShortcut,
				mustJSON(map[string]any{"variables": input.Variables}),
				"shortcutID", input.ShortcutID)
		}
		if input.Action != "run" && input.Action != "confirm" {
			return nil, errors.New("shortcut action must be fill, run or confirm")
		}
		return s.executeRemoteHTTPCommand(ctx, http.MethodPost,
			"/api/conversations/"+input.ConversationID+"/shortcuts/"+input.ShortcutID+"/run",
			"", "", input.ConversationID, s.runShortcut,
			mustJSON(map[string]any{"variables": input.Variables, "action": input.Action}),
			"shortcutID", input.ShortcutID)
	}
	if command.Type == "task.create" {
		if command.ProjectID == "" {
			return nil, errors.New("projectId is required")
		}
		return s.executeRemoteHTTPCommand(ctx, http.MethodPost, "/api/projects/"+command.ProjectID+"/tasks", command.ProjectID, "", "", s.createTask, command.Payload)
	}
	if command.TaskID == "" {
		return nil, errors.New("taskId is required")
	}
	if command.Type == "task.dispatch" {
		// 目标会话可以由手机端指定，与桌面端完全一致（桌面端 TaskQueue 下发时同样显式带上
		// 它正在看的那条会话：POST /api/tasks/{id}/dispatch {"conversationId": ...}）。
		//
		// 不带的话回落到"项目里最近活跃的空闲会话"——那条可能是编排用的后台会话
		// （旧记录可能 is_current=0），而手机端的快照每个项目只带一条会话
		// （remoteSnapshotConversationsPerProject），它渲染不出别的会话：症状就是
		// "点了下发、屏幕上什么都没发生，人还停在任务队列面板上"。
		var input taskDispatchInput
		if len(command.Payload) > 0 {
			if err := json.Unmarshal(command.Payload, &input); err != nil {
				return nil, errors.New("task dispatch payload is invalid")
			}
		}
		input.ConversationID = strings.TrimSpace(input.ConversationID)
		result, _, err := s.dispatchTaskWithInput(ctx, command.TaskID, input)
		if err != nil {
			return nil, err
		}
		return result, nil
	}
	path := "/api/tasks/" + command.TaskID
	var handler http.HandlerFunc
	method := http.MethodPost
	switch command.Type {
	case "task.update":
		handler = s.updateTask
		method = http.MethodPatch
	case "task.delete":
		handler = s.deleteTask
		method = http.MethodDelete
	case "task.stop":
		handler = s.stopTask
		path += "/stop"
	case "task.review":
		handler = s.reviewTask
		path += "/review"
	case "task.reopen":
		handler = s.reopenTask
		path += "/reopen"
	default:
		return nil, errors.New("remote command type is not implemented")
	}
	return s.executeRemoteHTTPCommand(ctx, method, path, "", command.TaskID, "", handler, command.Payload)
}

// invokeLocalHandler 合成一次对本进程既有 handler 的调用，返回原始状态码与响应体。
//
// 它把"httptest + 手工 chi 路由上下文"这套做法抽出来给两条路径共用：
//
//   - executeRemoteHTTPCommand（任务 / 会话命令）：只要成功值，错误压成一句话；
//   - relayRPCRequest（文件操作，见 remote_relay.go）：**要保留状态码**，手机端得据此
//     区分"版本冲突 / lease 占用 / 参数错误"，全压成文案就没法做重试与提示分支。
func invokeLocalHandler(ctx context.Context, method, path, projectID, taskID, conversationID string, handler http.HandlerFunc, payload json.RawMessage, extraParams ...string) (int, []byte) {
	req := httptest.NewRequest(method, path, strings.NewReader(string(payload))).WithContext(ctx)
	rctx := chi.NewRouteContext()
	if projectID != "" {
		rctx.URLParams.Add("projectID", projectID)
	}
	if taskID != "" {
		rctx.URLParams.Add("taskID", taskID)
	}
	if conversationID != "" {
		rctx.URLParams.Add("conversationID", conversationID)
	}
	// extraParams 是 "名,值,名,值" 形式的补充路由参数。handler 用 chi.URLParam 取参数，
	// 而这里合成的请求没有真的走路由匹配 —— 少放一个参数，handler 里读到的就是空字符串。
	// 用可变参数而不是再加形参：现有十几个调用点全都不用动。
	for index := 0; index+1 < len(extraParams); index += 2 {
		if extraParams[index] == "" {
			continue
		}
		rctx.URLParams.Add(extraParams[index], extraParams[index+1])
	}
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	// 真实路由（chi v5.2+）在匹配成功后会把 URLParams 桥接进 Request.SetPathValue
	// （chi 的 path_value.go），所以 handler 里 r.PathValue 与 chi.URLParam 都读得到。
	// 合成请求绕过了 Mux.routeHTTP，这个桥没人走 —— 必须在这里手工补上，否则用
	// r.PathValue 取参的 handler（insights 全族）经中继读到的全是空串，症状是
	// "电脑上一切正常、手机端整域 404"，而喂 chi.URLParam 的单测照样绿。
	for index := 0; index < len(rctx.URLParams.Keys); index++ {
		req.SetPathValue(rctx.URLParams.Keys[index], rctx.URLParams.Values[index])
	}
	response := httptest.NewRecorder()
	handler(response, req)
	return response.Code, response.Body.Bytes()
}

func (s *Server) executeRemoteHTTPCommand(ctx context.Context, method, path, projectID, taskID, conversationID string, handler http.HandlerFunc, payload json.RawMessage, extraParams ...string) (any, error) {
	status, body := invokeLocalHandler(ctx, method, path, projectID, taskID, conversationID, handler, payload, extraParams...)
	if status >= 400 {
		// 这条文案会原样出现在手机端（「快捷方式执行失败：…」），所以：
		//   · 不能写死 "task" —— 同一个 helper 也服务 conversation.* 命令；
		//   · 能取到 {"error": "..."} 就只取那一句，别把整个 JSON 与 HTTP 码糊给用户看。
		detail := strings.TrimSpace(string(body))
		var failure struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(body, &failure); err == nil && failure.Error != "" {
			detail = failure.Error
		}
		// 这句是我们自己的包装，必须是中文且带"失败"：它后面跟的 detail 往往本身已含中文
		// （handler 的 localize 结果）或英文（DB/外部），按 localizedErrorText 的直通判据，
		// 句子里有"失败"才不会被再套一层"任务执行失败，请查看任务日志后重试。"。
		// 不再把 HTTP 码写进文案：上面那句注释已经定过规矩（用户要看的是失败原因，
		// 不是状态码），状态码对排障有用，但它在该出现的地方（服务端日志）已经出现。
		return nil, fmt.Errorf("远程命令执行失败：%s", detail)
	}
	var value any
	if len(body) > 0 {
		_ = json.Unmarshal(body, &value)
	}
	return value, nil
}
