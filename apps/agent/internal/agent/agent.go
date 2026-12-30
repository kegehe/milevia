package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type Config struct {
	InstanceID      string
	CloudURL        string
	CloudToken      string
	EnrollmentToken string
	ForceEnroll     bool
	CredentialFile  string
	LocalURL        string
	LocalURLFile    string
	LocalToken      string
}

func ConfigFromEnv() Config {
	return Config{InstanceID: strings.TrimSpace(getenv("MILEVIA_INSTANCE_ID")), CloudURL: strings.TrimRight(strings.TrimSpace(getenv("MILEVIA_CLOUD_URL")), "/"), CloudToken: getenv("MILEVIA_CLOUD_AGENT_TOKEN"), EnrollmentToken: getenv("MILEVIA_AGENT_ENROLLMENT_TOKEN"), ForceEnroll: getenv("MILEVIA_AGENT_FORCE_ENROLL") == "1", CredentialFile: getenv("MILEVIA_AGENT_CREDENTIAL_FILE"), LocalURL: strings.TrimRight(strings.TrimSpace(getenvOr("MILEVIA_LOCAL_URL", "http://127.0.0.1:8080")), "/"), LocalURLFile: getenv("MILEVIA_LOCAL_URL_FILE"), LocalToken: getenv("AUTO_REMOTE_AGENT_TOKEN")}
}

func getenv(name string) string { return strings.TrimSpace(os.Getenv(name)) }
func getenvOr(name, fallback string) string {
	if value := getenv(name); value != "" {
		return value
	}
	return fallback
}

// New keeps construction testable while main injects environment through the
// standard lookup below.
func New(config Config) *Agent {
	// Snapshot uploads can contain the full project/task view and may cross a
	// busy reverse-proxy or database flush. Keep the request bounded, but allow
	// enough time for a transiently slow cloud response.
	return &Agent{config: config, client: &http.Client{Timeout: 60 * time.Second}}
}

type Agent struct {
	config                  Config
	client                  *http.Client
	mu                      sync.Mutex
	conn                    *websocket.Conn
	lastSnapshotFingerprint string
	lastSnapshotSequence    int64
	lastSnapshotRevision    int64
	lastSnapshotUploadAt    time.Time
	lastSnapshotInstanceID  string
	// credMu guards InstanceID/CloudToken: re-enrollment rewrites them while
	// the snapshot and outbox goroutines read them concurrently.
	credMu sync.RWMutex
	// reEnrollMu serializes re-enrollment attempts and enforces a cooldown so
	// a burst of rejections cannot trigger a registration storm.
	reEnrollMu     sync.Mutex
	lastReEnrollAt time.Time
	// rpcSlots 是中继请求（文件与 Git）的并发闸门（见 rpc_relay.go）。懒初始化，好让直接构造
	// Agent 的测试不必先跑一遍 New。
	rpcSlots     chan struct{}
	rpcSlotsOnce sync.Once
}

// reEnrollCooldown bounds how often a rejected credential may be replaced.
const reEnrollCooldown = 30 * time.Second

// Full snapshot uploads are throttled. One AI reply advances the event
// sequence many times, and each advance would otherwise push a complete
// project/history payload to the cloud — and from there to every phone. Live
// updates already travel over the event stream, so the snapshot only has to
// converge promptly, not instantly. A burst of events (>= the outstanding
// threshold) still uploads immediately, keeping large changes responsive.
const (
	snapshotMinUploadInterval    = 3 * time.Second
	snapshotMinOutstandingEvents = 5
)

// snapshotLocalReadTimeout 限定组装快照时的每次回环读取（overview + snapshot）。
// HTTP 客户端自带的 60 秒超时是最后一道防线，但在这里太长了：本地控制服务
// 组装快照超过几十秒就会触发它，导致云端副本停留在旧值、手机端也收不到结构性
// 状态更新。快速失败能让下一轮 tick 立即重试，而不是每次白等一分钟。
//
// 只约束本地读取：下面的云端上传仍沿用客户端的完整超时，慢速移动网络下的大
// 快照仍有足够时间传完。
const snapshotLocalReadTimeout = 10 * time.Second

// Outbox long polling. The local control server holds /api/remote/outbox open
// until the outbox gains a row, so a new event reaches the relay in one round
// trip rather than on a poll tick.
const (
	// outboxLongPollSeconds matches the server-side cap. Staying under the
	// Agent's own HTTP client timeout keeps the held request from being the
	// thing that trips it.
	outboxLongPollSeconds = 20
	// outboxIdleFallback paces the loop when the local server answers at once
	// instead of holding the request — either it predates long polling, or it
	// had nothing to wait for. Without this the loop would busy-poll the local
	// API, which is exactly what the old fixed ticker existed to prevent.
	outboxIdleFallback = 200 * time.Millisecond
	// outboxAckHold 是同一**条**事件在重发之前至少等待的时长。行只有在云端回执
	// 经 outboxAckFlushDelay 攒批提交后才会从 outbox 删掉，所以一次成功发送后，
	// 这些行在正常回执期间必然还会被读回来（这正是"重复"的常见来源，与故障无关）。
	// 先等过这个窗口再重发，一次正常收发就只上传一遍；等待并不取消重发，回执真的
	// 丢了照样在窗口结束时补发。
	//
	// 按 event_id 逐条计时，而不是按整批签名：批次会因新事件加入或部分确认而变化，
	// 按批次判断会把刚发过、还在等回执的旧事件随新批次再传一遍。
	outboxAckHold = outboxAckFlushDelay + 250*time.Millisecond // 攒批窗口 + 一次本地提交的余量
	// outboxAckStallThreshold 是一批事件"原样退回来"多久之后才算真的卡住。
	//
	// 它存在的唯一目的是把正常路径和故障路径分开：outboxAckHold 已经盖住了正常
	// 回执窗口，超过一秒钟还退回来才升级退避，正常收发的额外等待就只有等待本身。
	outboxAckStallThreshold = time.Second
	// outboxAckBackoffMaxShift 限定批次被判定卡住后的最大退避：500ms << 4 = 8 秒。
	// 比改造前的 6.4 秒更慢：云端长期不回执时重传的是同一批事件，间隔越长越省下行。
	//
	// 正常路径上云端确认一到，行就被删掉，下一轮读到的是新的一批。但真机上出现过
	// 队列里有一批**永远确认不掉**的行（云端既不发 ack 也不发 reject，见
	// cloud-control 对 storeEvent 错误的分类），这时固定节奏就变成"每秒把同一批
	// 事件重推好几次"：云端对每一条重发再回一次 ack，agent 再确认一次。实测一条
	// 连接 4.5 小时被灌了 792 MB 下行，绝大部分是这种对同一批老事件的重复回执，
	// 读循环也被它拖住。
	//
	// 退避不会拖慢正常投递：只要云端在确认，行就会被删掉，批次内容随之改变，
	// 计时随即归零。只有真的卡住的那批才会越等越久。
	outboxAckBackoffMaxShift = 4
	// outboxRetryDelay keeps a failing local read from spinning.
	outboxRetryDelay = 2 * time.Second
)

// 关连接与守活。老实现里这几个等待都没有上限，真机上出现过 agent 卡死在里面：
// 进程活着、零个 TCP 连接、CPU 0%、日志停在断线那一刻，`Run` 的重连循环再也
// 没有跑过一次（2026-09-17 07:35 之后一直如此）。
const (
	// agentShutdownGrace 是关连接时等每个后台 goroutine 收尾的上限。
	agentShutdownGrace = 15 * time.Second
	// agentWriteQueueStallTimeout 是心跳能容忍的写队列拥塞上限。超过它说明连接
	// 实际已经卡住（对端不读，或 writer 卡在一次写里），宁可断开重连。
	agentWriteQueueStallTimeout = 20 * time.Second
)

// credentials returns the current machine credential under the read lock.
func (a *Agent) credentials() (string, string) {
	a.credMu.RLock()
	defer a.credMu.RUnlock()
	return a.config.InstanceID, a.config.CloudToken
}

// setCredentials replaces the machine credential under the write lock.
func (a *Agent) setCredentials(instanceID, token string) {
	a.credMu.Lock()
	defer a.credMu.Unlock()
	a.config.InstanceID, a.config.CloudToken = instanceID, token
}

// reEnroll discards a credential the cloud has rejected and registers again.
// The WebSocket handshake is not the only place a credential is presented —
// snapshot uploads use plain HTTP — so both paths funnel through here.
func (a *Agent) reEnroll(ctx context.Context) error {
	if strings.TrimSpace(a.config.EnrollmentToken) == "" {
		return errors.New("no enrollment token is available to re-register this machine")
	}
	a.reEnrollMu.Lock()
	defer a.reEnrollMu.Unlock()
	if !a.lastReEnrollAt.IsZero() && time.Since(a.lastReEnrollAt) < reEnrollCooldown {
		return errors.New("re-enrollment is cooling down after a recent attempt")
	}
	a.lastReEnrollAt = time.Now()
	a.setCredentials("", "")
	if a.config.CredentialFile != "" {
		_ = os.Remove(a.config.CredentialFile)
	}
	// 新身份等 WebSocket 握手成功后再通知桌面。
	return a.register(ctx)
}

type outboxItem struct {
	EventID       string          `json:"eventId"`
	AgentSequence int64           `json:"agentSequence"`
	Type          string          `json:"type"`
	TaskID        string          `json:"taskId"`
	TaskRunID     string          `json:"taskRunId,omitempty"`
	Payload       json.RawMessage `json:"payload"`
	CreatedAt     time.Time       `json:"createdAt"`
}
type command struct {
	CommandID      string          `json:"commandId"`
	Type           string          `json:"type"`
	ProjectID      string          `json:"projectId,omitempty"`
	TaskID         string          `json:"taskId,omitempty"`
	IdempotencyKey string          `json:"idempotencyKey"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	ExpiresAt      time.Time       `json:"expiresAt"`
}
type commandStatus struct {
	Kind      string          `json:"kind"`
	CommandID string          `json:"commandId"`
	Status    string          `json:"status"`
	Result    json.RawMessage `json:"result,omitempty"`
}

func (a *Agent) Run(ctx context.Context) error {
	if a.config.CloudURL == "" {
		return errors.New("cloud URL is required")
	}
	a.loadStoredCredential()
	instanceID, cloudToken := a.credentials()
	hasCredential := instanceID != "" && cloudToken != ""
	if a.config.ForceEnroll || !hasCredential {
		if !hasCredential {
			if err := a.registerOnStartup(ctx); err != nil {
				return fmt.Errorf("agent registration failed: %w", err)
			}
			if ctx.Err() != nil {
				return nil
			}
		} else if err := a.register(ctx); err != nil {
			log.Printf("agent registration failed, reconnecting with previous credentials: %v", err)
		}
	} else if err := a.publishCredentials(ctx); err != nil {
		log.Printf("publish agent credentials to local control server: %v", err)
	}
	return a.runReconnectLoop(ctx, a.runConnection, defaultReconnectPolicy)
}

// reconnectPolicy 定义断线后的重连节奏。
type reconnectPolicy struct {
	// min 是首次重连前等待的时长，也是连接恢复后的复位值。
	min time.Duration
	// max 是连续失败时的等待上限。
	max time.Duration
	// stableAfter 是一次连接要存活多久才算链路真的恢复。刚连上就被断开
	// （例如云端把同一实例的旧连接踢掉）不应把退避打回最短，否则两个进程
	// 抢同一条连接时会变成每秒一次的互相踢。
	stableAfter time.Duration
}

var defaultReconnectPolicy = reconnectPolicy{
	min: time.Second,
	max: 30 * time.Second,
	// 5 秒足够区分"真的连上过"和"连上就断"：正常掉线前连接通常已维持几分钟，
	// 阈值越低，用户越不会在又一次短断网后重新落到 30 秒等待。
	stableAfter: 5 * time.Second,
}

// connectFunc 跑一次连接直到断开，返回这次连接**真正建立后**维持的时长和
// 断开原因。拨号失败时已建立时长为 0。
type connectFunc func(context.Context) (time.Duration, error)

// runReconnectLoop 用指数退避维持连接，直到 ctx 结束。
//
// connect 由调用方注入而不是直接调 a.runConnection，测试才能用可控的连接
// 序列（连续失败、稳定连接、再次断开）验证退避节奏。
//
// 退避的复位条件必须是"这条连接建立后活过 reconnectPolicy.stableAfter"，不能
// 只看 connect 是否返回 nil：真实断线（读错误、写错误、写队列卡死）一律返回
// 错误，所以老实现只有在 ctx 取消时才复位 —— 几次短断网之后每次掉线都要白等
// 30 秒。也不能按"尝试了多久"计：拨号自己就能挂上几十秒，那既不说明链路恢复，
// 也不该借机把退避清零。
func (a *Agent) runReconnectLoop(ctx context.Context, connect connectFunc, policy reconnectPolicy) error {
	backoff := policy.min
	for {
		established, err := connect(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			log.Printf("agent connection lost: %v", err)
		}
		// 这条连接稳定存活过，说明网络确实恢复过；下一次掉线按最短间隔重连。
		if err == nil || established >= policy.stableAfter {
			backoff = policy.min
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff = minDuration(backoff*2, policy.max)
	}
}

func (a *Agent) publishCredentials(ctx context.Context) error {
	cloudURL, err := cloudHTTPURL(a.config.CloudURL)
	if err != nil {
		return err
	}
	instanceID, cloudToken := a.credentials()
	if instanceID == "" || cloudToken == "" {
		return errors.New("agent credentials are not available yet")
	}
	return a.localPost(ctx, "/api/remote/credentials", map[string]string{
		"cloudUrl":   cloudURL,
		"instanceId": instanceID,
		"agentToken": cloudToken,
	}, nil)
}

func (a *Agent) loadStoredCredential() {
	if a.config.CredentialFile == "" {
		return
	}
	credential, err := loadCredentialFile(a.config.CredentialFile)
	if err != nil {
		return
	}
	instanceID, token := a.credentials()
	if instanceID == "" {
		instanceID = credential.InstanceID
	}
	if token == "" {
		token = credential.AgentToken
	}
	a.setCredentials(instanceID, token)
}

var errTemporaryRegistration = errors.New("temporary agent registration failure")

func (a *Agent) registerOnStartup(ctx context.Context) error {
	backoff := defaultReconnectPolicy.min
	for ctx.Err() == nil {
		err := a.register(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if !errors.Is(err, errTemporaryRegistration) {
			return err
		}
		log.Printf("agent registration will retry in %s: %v", backoff, err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff = minDuration(backoff*2, defaultReconnectPolicy.max)
	}
	return nil
}

func (a *Agent) register(ctx context.Context) error {
	if strings.TrimSpace(a.config.EnrollmentToken) == "" {
		return errors.New("instance ID and cloud token are required, or provide an enrollment token")
	}
	endpoint, err := cloudHTTPURL(a.config.CloudURL)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/v1/agent/register", strings.NewReader(`{"name":"Milevia computer"}`))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Milevia-Enrollment-Token", a.config.EnrollmentToken)
	response, err := a.client.Do(request)
	if err != nil {
		// 只有拨号错误能确认请求尚未送达。响应丢失时盲目重试可能多建一台实例。
		var dialErr *net.OpError
		if errors.As(err, &dialErr) && dialErr.Op == "dial" {
			return fmt.Errorf("%w: %w", errTemporaryRegistration, err)
		}
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		err := fmt.Errorf("cloud returned %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
		switch response.StatusCode {
		case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable:
			return fmt.Errorf("%w: %w", errTemporaryRegistration, err)
		default:
			return err
		}
	}
	var value struct {
		InstanceID string `json:"instanceId"`
		AgentToken string `json:"agentToken"`
	}
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		return err
	}
	if value.InstanceID == "" || value.AgentToken == "" {
		return errors.New("cloud returned incomplete agent credentials")
	}
	if a.config.CredentialFile != "" {
		if err := saveCredentialFile(a.config.CredentialFile, storedCredential{
			InstanceID: value.InstanceID,
			AgentToken: value.AgentToken,
		}); err != nil {
			return fmt.Errorf("store agent credentials: %w", err)
		}
	}
	a.setCredentials(value.InstanceID, value.AgentToken)
	return nil
}

// runConnection 跑一次连接直到断开，返回值见 connectFunc。
func (a *Agent) runConnection(ctx context.Context) (established time.Duration, err error) {
	instanceID, cloudToken := a.credentials()
	// 上次 401 已清空身份，但注册可能因断网失败。沿用退避和注册冷却，避免空 ID 拨号。
	if instanceID == "" || cloudToken == "" {
		if err := a.reEnroll(ctx); err != nil {
			return 0, err
		}
		instanceID, cloudToken = a.credentials()
	}
	endpoint, err := cloudWebSocketEndpoint(a.config.CloudURL, instanceID)
	if err != nil {
		return 0, err
	}
	header := http.Header{"X-Milevia-Agent-Token": []string{cloudToken}}
	conn, response, err := websocket.DefaultDialer.DialContext(ctx, endpoint, header)
	if err != nil {
		if response != nil && response.StatusCode == http.StatusUnauthorized {
			// The cloud may have revoked this machine's credential. Discard the
			// stale secret and enroll again so the next connection uses a fresh
			// instance-scoped token.
			if reErr := a.reEnroll(ctx); reErr != nil {
				return 0, fmt.Errorf("cloud rejected agent credentials (%w); re-enrollment failed: %v", err, reErr)
			}
			return 0, errors.New("re-enrolled after the cloud rejected the previous credential")
		}
		return 0, err
	}
	// 从拨号成功起计时。拨号本身可能挂上几十秒，那不算"连接存活"，否则一次
	// 卡住的拨号就会被重连循环误当成链路恢复。
	//
	// 下面的 defer 统一补这个返回值：拨号之后的每个 return 都自动带上已建立
	// 时长，新增返回分支也不会漏（漏掉会让退避永远无法复位）。
	establishedAt := time.Now()
	// 断连时刻单独记：shutdown() 里最多会等 15 秒让后台 goroutine 收尾，那段时间
	// 不算"连接稳定存活"。否则刚连上就被踢的连接会被误判成稳定连接、把退避打回最短，
	// 两个 agent 抢同一条连接时会退化成每秒互踢一次。
	var disconnectedAt time.Time
	defer func() {
		end := disconnectedAt
		if end.IsZero() {
			end = time.Now()
		}
		established = end.Sub(establishedAt)
	}()
	a.mu.Lock()
	a.conn = conn
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.conn = nil; a.mu.Unlock(); _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(45 * time.Second))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(45 * time.Second)) })
	connectionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	acks := newOutboxAckQueue()
	writeCh := make(chan any, 128)
	writeDone := make(chan struct{})
	writeErr := make(chan error, 1)
	go func() {
		defer close(writeDone)
		for {
			select {
			case <-connectionCtx.Done():
				return
			case message := <-writeCh:
				_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
				if err := conn.WriteJSON(message); err != nil {
					writeErr <- err
					_ = conn.Close()
					return
				}
			}
		}
	}()
	readErr := make(chan error, 1)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		readErr <- a.readCommands(connectionCtx, conn, writeCh, acks)
	}()
	// 云端回执的落地单独跑一个 goroutine 成批提交。放在读循环里同步发 HTTP 的话，
	// 事件洪峰期间读循环会把全部时间花在确认上，下行的命令挤不进来（见 outbox_ack.go）。
	ackDone := make(chan struct{})
	go func() {
		defer close(ackDone)
		a.runOutboxAckQueue(connectionCtx, acks)
	}()
	// Snapshots are recovery data, never part of the command/event hot path.
	// Coalesce tick requests so a slow local SQLite read cannot delay WSS
	// commands, command status, or outbox events.
	snapshotWake := make(chan struct{}, 1)
	snapshotDone := make(chan struct{})
	go func() {
		defer close(snapshotDone)
		for {
			select {
			case <-connectionCtx.Done():
				return
			case <-snapshotWake:
				if err := a.syncSnapshot(connectionCtx); err != nil && connectionCtx.Err() == nil {
					log.Printf("snapshot sync failed: %v", err)
					if currentID, _ := a.credentials(); currentID != instanceID {
						// 快照接口的 401 也会换身份。旧连接无法接收新实例的指令。
						_ = conn.Close()
						return
					}
				}
			}
		}
	}()
	wakeSnapshot := func() {
		select {
		case snapshotWake <- struct{}{}:
		default:
		}
	}
	// Outbox reads touch the local SQLite-backed HTTP API and can briefly wait
	// behind a writer. Keep that wait away from the WebSocket control loop so a
	// slow local read cannot delay pings, disconnect handling, or commands.
	//
	// The read is a long poll: the local server holds the request until the
	// outbox actually gains a row, so an event reaches the relay in one round
	// trip instead of waiting out a poll tick.
	outboxDone := make(chan struct{})
	go func() {
		defer close(outboxDone)
		a.runOutboxPump(connectionCtx, writeCh)
	}()
	// Re-publish on every (re)connect. The local control server keeps these
	// credentials in process memory only, so a publish that failed during the
	// first connection attempt (local server still starting, port file not yet
	// readable) would otherwise leave the desktop UI reporting "agent not
	// ready" until the whole desktop app restarts.
	if err := a.publishCredentials(connectionCtx); err != nil && connectionCtx.Err() == nil {
		log.Printf("publish agent credentials to local control server: %v", err)
	}
	if err := a.localPost(connectionCtx, "/api/remote/status", map[string]string{"status": "online"}, nil); err != nil {
		log.Printf("mark local remote status online: %v", err)
	}
	wakeSnapshot()
	// 关连接时每个后台 goroutine 都要被等到，否则 runConnection 永远返回不了，
	// Run 的重连循环也就再也不会跑一次 —— 真机上出现过这个状态（进程活着、零个
	// TCP 连接、CPU 0%、日志停在断线那一刻）。所以这些等待一律带超时：宁可丢掉
	// 一个卡住的 goroutine 重新连一次，也不能让整台电脑从此失联。
	//
	// 五个等待**共用一个期限**，不是各给一份：各给 15 秒的话最坏就是 75 秒，
	// 把重连拖到一分多钟 —— 那和"卡死"在用户眼里差不多。正常路径上五个 channel
	// 都是微秒级关闭，这个期限只在真出问题时才起作用。
	shutdown := func() {
		if disconnectedAt.IsZero() {
			disconnectedAt = time.Now()
		}
		cancel()
		_ = conn.Close()
		deadline := time.Now().Add(agentShutdownGrace)
		waitForBackground("websocket writer", writeDone, deadline)
		waitForBackground("command reader", readDone, deadline)
		waitForBackground("ack flusher", ackDone, deadline)
		waitForBackground("snapshot sync", snapshotDone, deadline)
		waitForBackground("outbox pump", outboxDone, deadline)
	}
	ticker := time.NewTicker(750 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			shutdown()
			return 0, nil
		case err := <-readErr:
			shutdown()
			return 0, err
		case err := <-writeErr:
			shutdown()
			return 0, err
		case <-ticker.C:
			// 写队列灌满说明连接实际已经卡住（对端不读，或者 writer 卡在一次
			// 写里）。老实现会一直阻塞在 sendMessage 上：既不报错也不重连，
			// 整个 agent 就此静默。宁可断开重连。
			if !sendMessageWithin(connectionCtx, writeCh, map[string]string{"kind": "ping"}, agentWriteQueueStallTimeout) {
				shutdown()
				return 0, agentWriteStallError(connectionCtx)
			}
			wakeSnapshot()
		}
	}
}

func cloudWebSocketEndpoint(rawURL, instanceID string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	switch parsed.Scheme {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported cloud URL scheme %q", parsed.Scheme)
	}
	endpoint, err := url.JoinPath(parsed.String(), "/v1/agent/connect")
	if err != nil {
		return "", err
	}
	return endpoint + "?instanceId=" + url.QueryEscape(instanceID), nil
}

func (a *Agent) syncSnapshot(ctx context.Context) error {
	instanceID, cloudToken := a.credentials()
	sameInstance := instanceID != "" && a.lastSnapshotInstanceID == instanceID
	// The overview endpoint exposes both event and snapshot versions. CLI probes
	// advance only the latter, so the Agent can publish their result without
	// rebuilding the complete snapshot on every heartbeat.
	var overview struct {
		LastAgentSequence int64 `json:"lastAgentSequence"`
		// nil means an older local control service that has not yet added this
		// field. Its event sequence remains a compatible snapshot version.
		SnapshotRevision *int64 `json:"snapshotRevision"`
	}
	overviewCtx, cancelOverview := context.WithTimeout(ctx, snapshotLocalReadTimeout)
	overviewOK := a.localGet(overviewCtx, "/api/remote/overview", &overview) == nil
	cancelOverview()
	if overviewOK {
		overviewRevision := overview.LastAgentSequence
		if overview.SnapshotRevision != nil {
			overviewRevision = *overview.SnapshotRevision
		}
		if sameInstance && overviewRevision == a.lastSnapshotRevision {
			return nil
		}
		// Throttle the steady drip of full snapshots during a long reply; a
		// larger backlog uploads right away.
		if sameInstance && overview.LastAgentSequence > a.lastSnapshotSequence &&
			overview.LastAgentSequence-a.lastSnapshotSequence < snapshotMinOutstandingEvents &&
			time.Since(a.lastSnapshotUploadAt) < snapshotMinUploadInterval {
			return nil
		}
	}
	var snapshot json.RawMessage
	snapshotCtx, cancelSnapshot := context.WithTimeout(ctx, snapshotLocalReadTimeout)
	err := a.localGet(snapshotCtx, "/api/remote/snapshot", &snapshot)
	cancelSnapshot()
	if err != nil {
		return err
	}
	sequence := overview.LastAgentSequence
	revision := overview.LastAgentSequence
	if overview.SnapshotRevision != nil {
		revision = *overview.SnapshotRevision
	}
	if !overviewOK {
		revision = snapshotRevision(snapshot)
	}
	// Overview and snapshot are read separately. If a local change lands in
	// between them, retain the payload's newer version so the next heartbeat
	// does not accidentally skip it.
	if payloadRevision := snapshotRevision(snapshot); payloadRevision > revision {
		revision = payloadRevision
	}
	fingerprint := snapshotFingerprint(snapshot)
	if sameInstance && fingerprint != "" && fingerprint == a.lastSnapshotFingerprint {
		a.lastSnapshotSequence = sequence
		a.lastSnapshotRevision = revision
		return nil
	}
	cloudHTTP, err := cloudHTTPURL(a.config.CloudURL)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, cloudHTTP+"/v1/agent/snapshot", bytes.NewReader(snapshot))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Milevia-Agent-Token", cloudToken)
	request.Header.Set("X-Milevia-Instance-ID", instanceID)
	response, err := a.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		// Snapshot uploads use plain HTTP, so they never pass through the
		// WebSocket handshake that normally detects a revoked credential.
		// Re-enroll here too; otherwise uploads would fail forever while the
		// relay connection appeared healthy.
		if reErr := a.reEnroll(ctx); reErr != nil {
			return fmt.Errorf("cloud rejected agent credentials (401); re-enrollment failed: %w", reErr)
		}
		return errors.New("snapshot upload skipped: credentials were re-enrolled")
	}
	if response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("cloud snapshot upload failed (%d): %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	a.lastSnapshotFingerprint = fingerprint
	a.lastSnapshotSequence = sequence
	a.lastSnapshotRevision = revision
	a.lastSnapshotUploadAt = time.Now()
	a.lastSnapshotInstanceID = instanceID
	return nil
}

func snapshotRevision(snapshot []byte) int64 {
	var value struct {
		SnapshotRevision int64 `json:"snapshotRevision"`
	}
	if err := json.Unmarshal(snapshot, &value); err != nil {
		return 0
	}
	return value.SnapshotRevision
}

// remote snapshots include an observation timestamp that changes on every
// read. Exclude that volatile field so idle desktops do not upload the same
// full project/history payload every heartbeat.
func snapshotFingerprint(snapshot []byte) string {
	var value map[string]json.RawMessage
	if err := json.Unmarshal(snapshot, &value); err != nil {
		return ""
	}
	delete(value, "observedAt")
	canonical, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(canonical)
	return fmt.Sprintf("%x", digest[:])
}

func cloudHTTPURL(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	switch parsed.Scheme {
	case "wss":
		parsed.Scheme = "https"
	case "ws":
		parsed.Scheme = "http"
	case "http", "https":
	default:
		return "", fmt.Errorf("unsupported cloud URL scheme %q", parsed.Scheme)
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

func (a *Agent) readCommands(ctx context.Context, conn *websocket.Conn, writeCh chan<- any, acks *outboxAckQueue) error {
	var rpcCancels sync.Map
	for {
		var raw json.RawMessage
		if err := conn.ReadJSON(&raw); err != nil {
			return err
		}
		var kind struct {
			Kind string `json:"kind"`
		}
		_ = json.Unmarshal(raw, &kind)
		if kind.Kind == "pong" {
			_ = conn.SetReadDeadline(time.Now().Add(45 * time.Second))
			continue
		}
		// 中继请求必须在 `var cmd command` 之前处理：下面那段会把"没有 commandId 的帧"
		// 当成事件回执解析，而 rpc.request 既没有 commandId 也没有 eventId —— 它会被
		// 静默丢弃，手机端只会看到超时。
		if kind.Kind == "rpc.request" {
			var request rpcRequest
			if json.Unmarshal(raw, &request) == nil && request.RequestID != "" {
				if err := conn.SetReadDeadline(time.Now().Add(45 * time.Second)); err != nil {
					return err
				}
				a.dispatchRPCRequest(ctx, request, writeCh, &rpcCancels)
			}
			continue
		}
		if kind.Kind == "rpc.cancel" {
			var request struct {
				RequestID string `json:"requestId"`
			}
			if json.Unmarshal(raw, &request) == nil {
				if cancel, ok := rpcCancels.Load(request.RequestID); ok {
					cancel.(context.CancelFunc)()
				}
			}
			continue
		}
		var cmd command
		if json.Unmarshal(raw, &cmd) != nil || cmd.CommandID == "" {
			var eventAck struct {
				Kind    string `json:"kind"`
				EventID string `json:"eventId"`
				Reason  string `json:"reason"`
			}
			if json.Unmarshal(raw, &eventAck) == nil && eventAck.EventID != "" {
				switch eventAck.Kind {
				case "event.ack":
					// 只入队，不在这里发 HTTP：本地确认一条一次请求会把读循环
					// 占死，下行的命令就挤不进来了（见 outbox_ack.go）。
					acks.enqueue(outboxAck{eventID: eventAck.EventID})
				case "event.reject":
					// The cloud reported a durable conflict, so resending this
					// event can never succeed. Drop it instead of leaving it at
					// the head of the outbox, where it would block every event
					// created after it.
					log.Printf("cloud permanently rejected remote event %s: %s", eventAck.EventID, eventAck.Reason)
					acks.enqueue(outboxAck{eventID: eventAck.EventID, reason: eventAck.Reason, drop: true})
				}
			}
			continue
		}
		if err := a.submitLocalCommand(ctx, cmd); err != nil {
			// 状态回执也带超时：写队列被事件灌满时，老实现会无限期阻塞在读循环里 ——
			// 读循环一停，新的命令就再也读不进来，整条下行链路静默。宁可断开重连。
			if !sendMessageWithin(ctx, writeCh, commandStatus{Kind: "command.status", CommandID: cmd.CommandID, Status: "failed", Result: json.RawMessage(fmt.Sprintf(`{"error":%q}`, err.Error()))}, agentWriteQueueStallTimeout) {
				return agentWriteStallError(ctx)
			}
			continue
		}
		if !sendMessageWithin(ctx, writeCh, commandStatus{Kind: "command.status", CommandID: cmd.CommandID, Status: "received"}, agentWriteQueueStallTimeout) {
			return agentWriteStallError(ctx)
		}
		go a.monitorCommand(ctx, cmd.CommandID, writeCh)
	}
}

func (a *Agent) submitLocalCommand(ctx context.Context, cmd command) error {
	body := mustJSON(cmd)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, a.localURL()+"/api/remote/commands", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Milevia-Agent-Token", a.config.LocalToken)
	response, err := a.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("local command rejected (%d): %s", response.StatusCode, strings.TrimSpace(string(data)))
	}
	return nil
}

func (a *Agent) monitorCommand(ctx context.Context, commandID string, writeCh chan<- any) {
	check := func() (bool, error) {
		var value struct {
			Status string          `json:"status"`
			Result json.RawMessage `json:"result"`
		}
		if err := a.localGet(ctx, "/api/remote/commands/"+url.PathEscape(commandID), &value); err != nil {
			return false, err
		}
		if value.Status == "queued" || value.Status == "received" || value.Status == "executing" {
			return false, nil
		}
		switch value.Status {
		case "completed", "failed", "expired", "cancelled", "indeterminate":
		default:
			return false, nil
		}
		return sendMessage(ctx, writeCh, commandStatus{Kind: "command.status", CommandID: commandID, Status: value.Status, Result: value.Result}), nil
	}
	// The local command worker is woken as soon as a command arrives. Query
	// immediately so the common fast path does not wait for the first ticker.
	if done, _ := check(); done {
		return
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			done, err := check()
			if err != nil {
				continue
			}
			if done {
				return
			}
		}
	}
}

// outboxPumpState 是发件泵在两次读之间保留的状态，只有 runOutboxPump 这个
// goroutine 访问。
type outboxPumpState struct {
	// signature 是上一次读到的行 id，只用来判断"这批行是否原样退回来"，进而
	// 决定要不要升级退避。
	signature string
	// sentAt 记录每条事件最近一次**真正发出去**的时刻（按 event_id）。同一行只要
	// 还在 outbox 里就会被反复读回来，这里的时刻保证它在一个回执窗口内不会重发；
	// 批次里新增或残留的其他行不影响这条判断。
	sentAt map[string]time.Time
	// stalledSince 是这批行第一次原样退回的时刻，用来驱动退避。
	stalledSince time.Time
}

// runOutboxPump forwards queued events to the relay for as long as the
// connection lives.
//
// The read is a long poll, so in the steady state this costs one open request
// and no traffic. The pacing lives in syncOutbox, which is what keeps the loop
// from becoming a busy poll against the local API.
func (a *Agent) runOutboxPump(ctx context.Context, writeCh chan<- any) {
	var state outboxPumpState
	for {
		err := a.syncOutbox(ctx, writeCh, &state)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			continue
		}
		log.Printf("event sync failed: %v", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(outboxRetryDelay):
		}
	}
}

// syncOutbox 把 outbox 中待发的事件转发给中继，然后返回。
//
// 三种节奏让调用方的循环不会空转本地 API：立即返回的空读取按 outboxIdleFallback
// 等待；仍在等待回执的事件先等 outboxAckHold 再补发（同一批行持续原样退回、
// 超过 outboxAckStallThreshold 后再叠加指数退避，上限见 outboxAckBackoffMaxShift）；
// 读取失败则由调用方决定等待。
func (a *Agent) syncOutbox(ctx context.Context, writeCh chan<- any, state *outboxPumpState) error {
	var items []outboxItem
	started := time.Now()
	// The wait parameter asks the local server to hold this request open until
	// the outbox changes. A local server too old to know the parameter simply
	// answers immediately, which the pacing below absorbs.
	if err := a.localGet(ctx, fmt.Sprintf("/api/remote/outbox?limit=100&wait=%d", outboxLongPollSeconds), &items); err != nil {
		return err
	}
	if len(items) == 0 {
		*state = outboxPumpState{}
		// An empty answer that came back instantly means the request was not
		// held. Pace the next attempt so this loop cannot become a busy poll.
		if time.Since(started) < time.Second {
			return sleepOrCancel(ctx, outboxIdleFallback)
		}
		return nil
	}
	signature := outboxBatchSignature(items)
	repeated := signature == state.signature
	state.signature = signature
	if !repeated {
		state.stalledSince = time.Time{}
	} else if state.stalledSince.IsZero() {
		state.stalledSince = time.Now()
	}
	// wait 是每条事件两次上传之间的最小间隔。正常路径上就是回执窗口
	// outboxAckHold；同一批行迟迟不确认时再按卡住时长放大。
	wait := outboxAckHold
	if repeated {
		// 这些行仍在队列里，说明云端还没有确认它们（或确认尚未在本地提交）。
		// 同一批行反复原样退回时继续放大等待：云端永远无法确认的行（既不被接受
		// 也不被拒绝，见 cloud-control 的错误分类）否则会让这个循环在连接存续
		// 期间不断重发同一批上百条事件。
		//
		// 退避的判据是"这批原样退回来**多久了**"，不是"重复了几轮"。回执是攒
		// outboxAckFlushDelay 成批提交的，所以正常收发时这批行必然会再被读到一次 ——
		// 按轮次算会误伤，按时间算则只在真的卡住（超过 outboxAckStallThreshold）
		// 之后才开始拉长。
		if stalled := time.Since(state.stalledSince); stalled > outboxAckStallThreshold {
			wait <<= min(int(stalled/outboxAckStallThreshold), outboxAckBackoffMaxShift)
		}
	}
	// 逐条判断，而不是整批判断：批次会因新事件加入或部分确认而变化，整批比较会
	// 把刚发过、还在等回执的旧事件随新批次再传一遍。只有"这一条自己"过了等待
	// 窗口才补发。
	now := time.Now()
	pending := make(map[string]struct{}, len(items))
	var nextRetry time.Duration
	sentAny := false
	for _, item := range items {
		pending[item.EventID] = struct{}{}
		if last, ok := state.sentAt[item.EventID]; ok {
			if remaining := wait - now.Sub(last); remaining > 0 {
				if nextRetry == 0 || remaining < nextRetry {
					nextRetry = remaining
				}
				continue
			}
		}
		instanceID, _ := a.credentials()
		if !sendMessage(ctx, writeCh, map[string]any{"kind": "event", "eventId": item.EventID, "agentSequence": item.AgentSequence, "instanceId": instanceID, "type": item.Type, "taskId": item.TaskID, "taskRunId": item.TaskRunID, "payload": item.Payload, "createdAt": item.CreatedAt}) {
			return ctx.Err()
		}
		if state.sentAt == nil {
			state.sentAt = make(map[string]time.Time, len(items))
		}
		state.sentAt[item.EventID] = time.Now()
		sentAny = true
	}
	// outbox 按 agent_sequence 升序返回；正常路径下已发送未确认的行一定还落在
	// 本次读到的前 limit 条里。不在本次结果中的旧记录说明对应行已被确认、被云端
	// 拒绝，或暂时移出了投递窗口（本地服务的 attempts/next_attempt_at 过滤），
	// 清理掉以免状态无限增长。最后一种情况下该行重新出现时会多传一次，不影响
	// 正确性。
	for eventID := range state.sentAt {
		if _, ok := pending[eventID]; !ok {
			delete(state.sentAt, eventID)
		}
	}
	if sentAny {
		// 这一轮有新事件（或到期需要补发的行），立刻回去读下一批：期间到达的新
		// 事件不应被等待窗口挡住。
		return nil
	}
	if nextRetry <= 0 {
		// 理论上到不了这里：只要还有行没被跳过，就一定发过；全部被跳过则每条都
		// 有正的剩余等待。兜底避免忙等。
		nextRetry = outboxIdleFallback
	}
	return sleepOrCancel(ctx, nextRetry)
}

// outboxBatchSignature identifies a read batch by the ids the server returned,
// which are ordered by agent_sequence.
func outboxBatchSignature(items []outboxItem) string {
	var builder strings.Builder
	for _, item := range items {
		builder.WriteString(item.EventID)
		builder.WriteByte('\n')
	}
	return builder.String()
}

// sleepOrCancel waits for d and reports the context error if it ended first.
func sleepOrCancel(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// waitForBackground 等到 done 关闭、或到期限为止，返回是否等到了。
//
// 期限是**绝对时刻**而不是时长：一次收尾要等五个后台 goroutine，共用一个期限
// 总等待才有上界；各给一份的话总时间随数量线性增长（五个各 15 秒 = 75 秒），
// 把重连拖到用户以为是卡死。正常路径上五个 channel 都是微秒级关闭，期限只在
// 真出问题时才起作用。
func waitForBackground(name string, done <-chan struct{}, deadline time.Time) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		log.Printf("agent connection shutdown: skipping %s, the shutdown grace is already spent", name)
		return false
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		log.Printf("agent connection shutdown: %s did not stop in time; abandoning it and reconnecting", name)
		return false
	}
}

func sendMessage(ctx context.Context, writeCh chan<- any, value any) bool {
	select {
	case writeCh <- value:
		return true
	case <-ctx.Done():
		return false
	}
}

// sendMessageWithin 是 sendMessage 的带超时版本：写队列一时排不下是正常的，
// 排不下超过 timeout 则说明连接已经卡死，调用方应当断开重连而不是继续等。
func sendMessageWithin(ctx context.Context, writeCh chan<- any, value any, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case writeCh <- value:
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
}

// agentWriteStallError 把"写队列排不下"翻译成读循环该返回的错误：
// 连接正常结束时返回 ctx 的错误（不触发重连日志噪声），否则报写队列卡死。
func agentWriteStallError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("agent relay write queue stalled")
}

func (a *Agent) localGet(ctx context.Context, path string, target any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, a.localURL()+path, nil)
	if err != nil {
		return err
	}
	request.Header.Set("X-Milevia-Agent-Token", a.config.LocalToken)
	response, err := a.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		return errors.New("local request failed")
	}
	return json.NewDecoder(response.Body).Decode(target)
}
func (a *Agent) localPost(ctx context.Context, path string, body any, target any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, a.localURL()+path, bytes.NewReader(mustJSON(body)))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Milevia-Agent-Token", a.config.LocalToken)
	response, err := a.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		return errors.New("local request failed")
	}
	if target != nil {
		return json.NewDecoder(response.Body).Decode(target)
	}
	return nil
}

// localURL follows the desktop control server's dynamically assigned loopback
// port. The fallback keeps standalone Agent usage compatible with older setups.
func (a *Agent) localURL() string {
	if path := strings.TrimSpace(a.config.LocalURLFile); path != "" {
		if value, err := os.ReadFile(path); err == nil {
			if endpoint := strings.TrimRight(strings.TrimSpace(string(value)), "/"); endpoint != "" {
				return endpoint
			}
		}
	}
	return a.config.LocalURL
}
func mustJSON(value any) []byte { data, _ := json.Marshal(value); return data }
func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
