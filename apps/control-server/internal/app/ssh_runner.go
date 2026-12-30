package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	pathpkg "path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// sshClient wraps an SSH connection to a remote server. It is safe for
// concurrent use.
type sshClient struct {
	workspaceUncertainty  atomic.Uint64
	workspaceFailures     workspaceFailureTracker
	mu                    sync.Mutex
	config                ssh.ClientConfig
	host                  string
	port                  int
	pinnedHostFingerprint string
	client                *ssh.Client
	lastHostKey           string // set after the first successful dial
	tunnel                net.Listener
	tunnelReady           chan struct{}
	tunnelWG              sync.WaitGroup
	agentConn             net.Conn
	closed                bool
	sftpClient            *sftp.Client // 持久化 SFTP 客户端（懒初始化）
	sftpMu                sync.Mutex   // 保护 sftpClient
}

func parsePinnedHostKey(value string) (ssh.PublicKey, error) {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(value)))
	if err != nil {
		return nil, fmt.Errorf("解析已确认的主机公钥失败：%w", err)
	}
	return key, nil
}

func remotePathWithinRoot(root, candidate string) bool {
	root = pathpkg.Clean(root)
	candidate = pathpkg.Clean(candidate)
	if root == "/" {
		return strings.HasPrefix(candidate, "/")
	}
	return candidate == root || strings.HasPrefix(candidate, root+"/")
}

// remoteDirItem 是 /api/directories 返回的远端目录项。
type remoteDirItem struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// buildRemoteDirItems 从远端目录项构造目录浏览项。path 是已规范化的远端绝对
// 路径，拼接必须用 "/"（path 包）。Windows 控制端若用 filepath.Join 会产出
// 反斜杠路径（"\home\..."），浏览器回传后 readlink -f 会把反斜杠当作字面
// 字符，解析结果越出 rootPath，报"远端路径超出此连接允许的根路径"。
func buildRemoteDirItems(path string, entries []os.FileInfo) []remoteDirItem {
	items := make([]remoteDirItem, 0)
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			items = append(items, remoteDirItem{Name: entry.Name(), Path: pathpkg.Join(path, entry.Name())})
		}
	}
	sort.Slice(items, func(i, j int) bool { return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name) })
	return items
}

var newSSHClient = func(conn SSHConnection, trustOnFirstUse bool) (*sshClient, error) {
	c := &sshClient{host: conn.Host, port: conn.Port}
	var auth ssh.AuthMethod
	if conn.Password != "" {
		auth = ssh.Password(conn.Password)
	} else {
		// 镜像 OpenSSH 行为：按顺序尝试所有候选私钥（SSH Profile 可能解析出多个
		// IdentityFile，CLI 会依次尝试而旧实现只挑第一个），解析失败的加密私钥
		// 跳过，最后回退到 SSH Agent 兜底。ssh.PublicKeys 会依次使用每个 signer。
		signers, err := collectSSHKeySigners(c, conn)
		if err != nil {
			return nil, err
		}
		auth = ssh.PublicKeys(signers...)
	}

	// A saved host key is a strict pin. New connections are allowed to capture a
	// key only during preflight; creation requires the user to submit that key.
	var storedCallback ssh.HostKeyCallback
	var hostKeyAlgorithms []string
	if conn.KnownHosts != "" {
		pubKey, err := parsePinnedHostKey(conn.KnownHosts)
		if err != nil {
			_ = c.close()
			return nil, err
		}
		storedCallback = ssh.FixedHostKey(pubKey)
		c.pinnedHostFingerprint = ssh.FingerprintSHA256(pubKey)
		// A host commonly offers RSA, ECDSA and Ed25519 together. Negotiate
		// the saved key's type rather than rejecting the same host just because
		// another client preferred a different algorithm during preflight.
		hostKeyAlgorithms = []string{pubKey.Type()}
		if pubKey.Type() == ssh.KeyAlgoRSA {
			hostKeyAlgorithms = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
		}
	} else if !trustOnFirstUse {
		_ = c.close()
		return nil, errors.New("未确认远端主机指纹，请先重新执行连接预检")
	}

	// Wrap in a unified callback that always captures lastHostKey, then
	// delegates to the stored verifier (if any).
	c.config = ssh.ClientConfig{
		User:              conn.User,
		Auth:              []ssh.AuthMethod{auth},
		HostKeyAlgorithms: hostKeyAlgorithms,
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			c.lastHostKey = string(ssh.MarshalAuthorizedKey(key))
			c.lastHostKey = strings.TrimSuffix(c.lastHostKey, "\n")
			if storedCallback != nil {
				return storedCallback(hostname, remote, key)
			}
			return nil // TOFU
		},
		Timeout: 10 * time.Second,
	}

	return c, nil
}

// collectSSHKeySigners 按顺序收集所有可用私钥的 signer（跳过读取/解析失败的
// 加密私钥），并追加 SSH Agent 中的身份作为兜底。返回空列表时给出最可能的
// 错误提示。ssh.PublicKeys 会依次使用返回的每个 signer 尝试认证。
func collectSSHKeySigners(c *sshClient, conn SSHConnection) ([]ssh.Signer, error) {
	keyPaths := conn.PrivateKeyPaths
	if len(keyPaths) == 0 && conn.PrivateKeyPath != "" {
		keyPaths = []string{conn.PrivateKeyPath}
	}
	var signers []ssh.Signer
	var keyErr error
	for _, keyPath := range keyPaths {
		keyBytes, err := os.ReadFile(keyPath)
		if err != nil {
			if keyErr == nil {
				keyErr = fmt.Errorf("读取私钥 %s 失败：%w", keyPath, err)
			}
			continue
		}
		signer, err := ssh.ParsePrivateKey(keyBytes)
		if err != nil {
			if keyErr == nil {
				keyErr = fmt.Errorf("解析私钥 %s 失败：%w；请将加密私钥加载到 SSH Agent 后留空私钥路径", keyPath, err)
			}
			continue
		}
		signers = append(signers, signer)
	}
	if socket := os.Getenv("SSH_AUTH_SOCK"); socket != "" {
		if agentConn, dialErr := net.Dial("unix", socket); dialErr == nil {
			if agentSigners, agentErr := agent.NewClient(agentConn).Signers(); agentErr == nil && len(agentSigners) > 0 {
				c.agentConn = agentConn
				signers = append(signers, agentSigners...)
			} else {
				_ = agentConn.Close()
			}
		}
	}
	if len(signers) == 0 {
		if keyErr != nil {
			return nil, keyErr
		}
		return nil, errors.New("未指定私钥且 SSH_AUTH_SOCK 不可用")
	}
	return signers, nil
}

func (c *sshClient) connect(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("SSH 连接已关闭")
	}
	client := c.client
	c.mu.Unlock()
	if client != nil {
		// Check if the existing connection is still alive using a lightweight
		// request. Keep the mutex free while waiting so cancellation and close
		// can always tear down a half-open transport.
		type keepaliveResult struct{ err error }
		result := make(chan keepaliveResult, 1)
		go func() {
			_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
			result <- keepaliveResult{err: err}
		}()
		select {
		case reply := <-result:
			if reply.err == nil {
				return nil
			}
		case <-ctx.Done():
			_ = client.Close()
			return ctx.Err()
		}
		c.mu.Lock()
		if c.client == client {
			c.client = nil
			if c.tunnel != nil {
				_ = c.tunnel.Close()
				c.tunnel = nil
			}
		}
		c.mu.Unlock()
		_ = client.Close()
	}
	newClient, _, err := c.dial(ctx, &c.config)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		_ = newClient.Close()
		return errors.New("SSH 连接已关闭")
	}
	if c.client == nil {
		c.client = newClient
		return nil
	}
	_ = newClient.Close()
	return nil
}

func (c *sshClient) dial(ctx context.Context, config *ssh.ClientConfig) (*ssh.Client, net.Conn, error) {
	addr := net.JoinHostPort(c.host, fmt.Sprintf("%d", c.port))
	raw, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("SSH 连接 %s 失败：%w", addr, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	if requestedDeadline, ok := ctx.Deadline(); ok && requestedDeadline.Before(deadline) {
		deadline = requestedDeadline
	}
	_ = raw.SetDeadline(deadline)
	// ssh.NewClientConn has no context-aware variant. Closing the raw socket is
	// the only reliable way to interrupt a server that accepts TCP but stalls
	// during the SSH handshake.
	handshakeDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = raw.Close()
		case <-handshakeDone:
		}
	}()
	conn, channels, requests, err := ssh.NewClientConn(raw, addr, config)
	close(handshakeDone)
	if err != nil {
		_ = raw.Close()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("SSH 连接 %s 失败：%w", addr, err)
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	_ = raw.SetDeadline(time.Time{})
	return ssh.NewClient(conn, channels, requests), raw, nil
}

// An optional read must not close the SSH transport that owns a running turn
// or change its workspace exit receipts. All calls use this probe serially.
func (c *sshClient) isolatedProbeCommand() (func(context.Context, string, int) ([]byte, error), func()) {
	var client *ssh.Client
	var transport net.Conn
	closeProbe := func() {
		if transport != nil {
			_ = transport.Close()
			transport = nil
			client = nil
		}
	}
	return func(ctx context.Context, command string, limit int) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if client == nil {
			pin := c.pinnedHostFingerprint
			if pin == "" {
				return nil, errors.New("SSH 探测需要已确认的主机指纹")
			}
			config := c.config
			config.HostKeyCallback = func(_ string, _ net.Addr, key ssh.PublicKey) error {
				if ssh.FingerprintSHA256(key) != pin {
					return errors.New("SSH 探测主机指纹不匹配")
				}
				return nil
			}
			var err error
			client, transport, err = c.dial(ctx, &config)
			if err != nil {
				return nil, err
			}
		}
		conn := transport
		interrupt := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer func() {
			if !interrupt() || ctx.Err() != nil {
				closeProbe()
			}
		}()
		session, err := client.NewSession()
		if err != nil {
			closeProbe()
			return nil, err
		}
		defer session.Close()
		var out bytes.Buffer
		session.Stdout = &cappedWriter{buf: &out, limit: limit + 1}
		if err := session.Run(command); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	}, closeProbe
}

func (c *sshClient) close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.workspaceUncertainty.Add(1)
	tunnelReady := c.tunnelReady
	tunnel := c.tunnel
	client := c.client
	agentConn := c.agentConn
	c.tunnelReady = nil
	c.tunnel = nil
	c.client = nil
	c.agentConn = nil
	c.mu.Unlock()

	if tunnelReady != nil {
		close(tunnelReady)
	}
	if tunnel != nil {
		_ = tunnel.Close()
	}
	var closeErr error
	if client != nil {
		// Close SSH before acquiring sftpMu. A blocked SFTP request uses this
		// transport, so this interrupts it instead of waiting behind its health
		// check or request bookkeeping.
		closeErr = client.Close()
	}
	if agentConn != nil {
		_ = agentConn.Close()
	}
	c.sftpMu.Lock()
	sftpClient := c.sftpClient
	c.sftpClient = nil
	c.sftpMu.Unlock()
	if sftpClient != nil {
		_ = sftpClient.Close()
	}
	return closeErr
}

// startApprovalTunnel opens a remote loopback listener and forwards it through
// the existing SSH connection to the control service. The remote Claude process
// therefore never needs direct network access to the control plane.
func (c *sshClient) startApprovalTunnel(ctx context.Context, controlURL string) (string, error) {
	if err := c.connect(ctx); err != nil {
		return "", err
	}
	u, err := url.Parse(controlURL)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return "", fmt.Errorf("AUTO_CONTROL_URL 必须是有效的 http 地址")
	}
	target := u.Host
	if _, _, err := net.SplitHostPort(target); err != nil {
		if u.Port() == "" {
			target = net.JoinHostPort(u.Hostname(), "80")
		}
	}
	c.mu.Lock()
	if c.tunnel != nil {
		addr := c.tunnel.Addr().String()
		c.mu.Unlock()
		return "http://" + addr, nil
	}
	if c.tunnelReady != nil {
		ready := c.tunnelReady
		c.mu.Unlock()
		select {
		case <-ready:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return c.startApprovalTunnel(ctx, controlURL)
	}
	c.tunnelReady = make(chan struct{})
	ready := c.tunnelReady
	client := c.client
	c.mu.Unlock()
	listener, err := client.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		c.mu.Lock()
		if c.tunnelReady == ready {
			close(ready)
			c.tunnelReady = nil
		}
		c.mu.Unlock()
		return "", fmt.Errorf("建立 SSH 审批隧道失败：%w", err)
	}
	c.mu.Lock()
	if c.closed || c.client != client {
		if c.tunnelReady == ready {
			close(ready)
			c.tunnelReady = nil
		}
		c.mu.Unlock()
		_ = listener.Close()
		return "", errors.New("SSH 连接已关闭")
	}
	c.tunnel = listener
	close(ready)
	c.tunnelReady = nil
	c.mu.Unlock()
	c.tunnelWG.Add(1)
	go func() {
		defer c.tunnelWG.Done()
		for {
			remoteConn, err := listener.Accept()
			if err != nil {
				return
			}
			c.tunnelWG.Add(1)
			go func() {
				defer c.tunnelWG.Done()
				defer remoteConn.Close()
				localConn, err := net.DialTimeout("tcp", target, 10*time.Second)
				if err != nil {
					return
				}
				defer localConn.Close()
				go io.Copy(localConn, remoteConn)
				_, _ = io.Copy(remoteConn, localConn)
			}()
		}
	}()
	return "http://" + listener.Addr().String(), nil
}

// execCommand runs a command on the remote server, respecting context
// cancellation.
func (c *sshClient) execCommand(ctx context.Context, cmd string) ([]byte, error) {
	if err := c.connect(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil {
		return nil, errors.New("SSH 连接已断开")
	}

	session, err := c.newWorkspaceSession(client, workspaceCommandPath(ctx))
	if err != nil {
		return nil, fmt.Errorf("创建 SSH session 失败：%w", err)
	}
	defer session.Close()

	type result struct {
		out []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		out, err := session.CombinedOutput(cmd)
		ch <- result{out, err}
	}()
	select {
	case <-ctx.Done():
		session.Signal(ssh.SIGKILL)
		return nil, ctx.Err()
	case r := <-ch:
		return r.out, r.err
	}
}

// cappedWriter 写入最多 limit 字节到 buf，超出部分继续读取但丢弃，
// 确保远端进程不会因 stdout 管道流控而阻塞（与本地 gitOutputCollector 行为一致）。
type cappedWriter struct {
	buf     *bytes.Buffer
	limit   int
	written int
}

func (cw *cappedWriter) Write(p []byte) (int, error) {
	remaining := cw.limit - cw.written
	if remaining > 0 {
		write := len(p)
		if write > remaining {
			write = remaining
		}
		cw.buf.Write(p[:write])
		cw.written += write
	}
	// 超出 limit 的数据被丢弃，但返回 len(p)（假装已消费），避免远端写阻塞。
	return len(p), nil
}

// execCommandSeparate runs a command on the remote server, returning stdout
// and stderr separately. stdout is capped at stdoutLimit+1 bytes to bound
// memory; callers check for overflow. stderr retains at most 64 KiB.
// Respects context cancellation. Used by the Git SSH backend so that git
// warnings on stderr do not pollute structured stdout.
func (c *sshClient) execCommandSeparate(ctx context.Context, cmd string, stdoutLimit int) (stdout, stderr []byte, err error) {
	return c.execCommandWithStdinSeparate(ctx, cmd, nil, stdoutLimit)
}

// execCommandWithStdin runs a command on the remote server, feeding stdin and
// returning combined output. Respects context cancellation.
func (c *sshClient) execCommandWithStdin(ctx context.Context, cmd string, stdin []byte) ([]byte, error) {
	if err := c.connect(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil {
		return nil, errors.New("SSH 连接已断开")
	}

	session, err := c.newWorkspaceSession(client, workspaceCommandPath(ctx))
	if err != nil {
		return nil, fmt.Errorf("创建 SSH session 失败：%w", err)
	}
	defer session.Close()
	w, err := session.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 SSH stdin 管道失败：%w", err)
	}

	type result struct {
		out []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		go func() {
			_, _ = w.Write(stdin)
			_ = w.Close()
		}()
		out, err := session.CombinedOutput(cmd)
		ch <- result{out, err}
	}()
	select {
	case <-ctx.Done():
		session.Signal(ssh.SIGKILL)
		return nil, ctx.Err()
	case r := <-ch:
		return r.out, r.err
	}
}

// execCommandWithStdinSeparate runs a command on the remote server, feeding
// stdin via pipe and returning stdout/stderr separately. stdout is capped at
// stdoutLimit+1 bytes and stderr at 64 KiB. Respects context cancellation.
// Used by the Git SSH backend for --pathspec-from-file=- and commit --file=-.
func (c *sshClient) execCommandWithStdinSeparate(ctx context.Context, cmd string, stdin []byte, stdoutLimit int) (stdout, stderr []byte, err error) {
	if err := c.connect(ctx); err != nil {
		return nil, nil, err
	}
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil {
		return nil, nil, errors.New("SSH 连接已断开")
	}

	session, err := c.newWorkspaceSession(client, workspaceCommandPath(ctx))
	if err != nil {
		return nil, nil, fmt.Errorf("创建 SSH session 失败：%w", err)
	}
	defer session.Close()
	session.Stdin = bytes.NewReader(stdin)

	type result struct {
		stdout []byte
		stderr []byte
		err    error
	}
	ch := make(chan result, 1)
	go func() {
		var stdoutBuf, stderrBuf bytes.Buffer
		// ssh.Session drains both writers concurrently and Wait joins the copies.
		// Sequential pipe reads can fill the shared SSH window and deadlock.
		session.Stdout = &cappedWriter{buf: &stdoutBuf, limit: stdoutLimit + 1}
		session.Stderr = &cappedWriter{buf: &stderrBuf, limit: 64 << 10}
		waitErr := session.Run(cmd)
		ch <- result{stdoutBuf.Bytes(), stderrBuf.Bytes(), waitErr}
	}()
	select {
	case <-ctx.Done():
		session.Signal(ssh.SIGKILL)
		return nil, nil, ctx.Err()
	case r := <-ch:
		return r.stdout, r.stderr, r.err
	}
}

// getSFTPClient 返回持久化的 SFTP 客户端。如果已有可用连接则复用，
// 否则创建新连接。SFTP client 本身是线程安全的，可安全并发复用。
func (c *sshClient) getSFTPClient(ctx context.Context) (*sftp.Client, error) {
	c.sftpMu.Lock()
	existing := c.sftpClient
	c.sftpMu.Unlock()
	if existing != nil {
		// Stat can block indefinitely on an unhealthy remote. Never hold
		// sftpMu during network I/O so close can first tear down SSH.
		if _, err := existing.Stat("."); err == nil {
			return existing, nil
		}
		c.sftpMu.Lock()
		if c.sftpClient == existing {
			c.sftpClient = nil
		}
		c.sftpMu.Unlock()
		_ = existing.Close()
	}

	// 确保 SSH 连接可用
	if err := c.connect(ctx); err != nil {
		return nil, err
	}

	c.mu.Lock()
	sshClient := c.client
	c.mu.Unlock()
	if sshClient == nil {
		return nil, errors.New("SSH 连接已断开")
	}

	client, err := sftp.NewClient(sshClient)
	if err != nil {
		return nil, fmt.Errorf("创建 SFTP 客户端失败：%w", err)
	}

	// Keep close and publication atomic: close marks the connection closed
	// before waiting for sftpMu, so it will either remove this client or this
	// branch will dispose of it without publishing a new stale client.
	c.mu.Lock()
	if c.closed || c.client != sshClient {
		c.mu.Unlock()
		_ = client.Close()
		return nil, errors.New("SSH 连接已关闭")
	}
	c.sftpMu.Lock()
	if c.sftpClient == nil {
		c.sftpClient = client
		c.sftpMu.Unlock()
		c.mu.Unlock()
		return client, nil
	}
	existing = c.sftpClient
	c.sftpMu.Unlock()
	c.mu.Unlock()
	_ = client.Close()
	return existing, nil
}

// readDir lists directory entries on the remote server via SFTP.
// 使用持久化 SFTP session 以避免每次新建 client 的握手开销。
func (c *sshClient) readDir(ctx context.Context, path string) ([]os.FileInfo, error) {
	sftpClient, err := c.getSFTPClient(ctx)
	if err != nil {
		return nil, err
	}
	return sftpClient.ReadDir(path)
}

// newSession creates a new SSH session. The caller must close it.
func (c *sshClient) newSession(ctx context.Context, paths ...string) (*workspaceSSHSession, error) {
	if err := c.connect(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if len(paths) > 0 {
		ctx = workspaceCommandContext(ctx, paths[0])
	}
	return c.newWorkspaceSession(client, workspaceCommandPath(ctx))
}

// sshRunner implements AgentRunner + StreamingAgentRunner for a remote server
// accessed via SSH.
type sshRunner struct {
	client                 *sshClient
	connID                 string
	connName               string
	controlURL             string
	approvalURL            string
	rootPath               string
	turnIdleTimeout        time.Duration
	initialResponseTimeout time.Duration
	toolResultTimeout      time.Duration

	// MCP 能力探测结果（按 runner 缓存；远端 claude 版本不可控）。
	//
	// mcpProbeMu 只包住「真正探测」这一段（可能长达 10s），不保护状态；mcpStateMu 只
	// 保护下面几个字段。分开是为了让注入前的 mcpCapabilityCached 不必等一次在途探测。
	mcpProbeMu    sync.Mutex
	mcpStateMu    sync.Mutex
	mcpChecked    bool
	mcpInjectable bool
	mcpStrictOK   bool
	mcpVersion    string
	// mcpFailureUntil 是探测失败后的短暂退避窗口：不永久缓存失败（一次 SSH 抖动会让
	// 整条连接再也用不上 MCP），也不让每个新会话都各付一次 10s 探测。
	mcpFailureUntil time.Time
	// mcpStaleChecked 保证每个 runner 只做一次远端残留清理。
	mcpStaleChecked bool
}

const mcpCapabilityRetryInterval = time.Minute

// mcpCapabilityState 在已缓存或退避窗口内时返回 done=true。调用方不得在持有
// mcpStateMu 时做网络请求。
func (r *sshRunner) mcpCapabilityState() (injectable, strictOK bool, version string, done bool) {
	r.mcpStateMu.Lock()
	defer r.mcpStateMu.Unlock()
	if r.mcpChecked {
		return r.mcpInjectable, r.mcpStrictOK, r.mcpVersion, true
	}
	if time.Now().Before(r.mcpFailureUntil) {
		return false, false, "", true
	}
	return false, false, "", false
}

// mcpCapabilityCached 只返回已探测结果，不发网络请求、也不等待在途探测。
// 失败退避窗口内的「未知」也按不可注入处理，保证状态不虚报。
func (r *sshRunner) mcpCapabilityCached() (checked bool, injectable bool, version string) {
	r.mcpStateMu.Lock()
	defer r.mcpStateMu.Unlock()
	checked = r.mcpChecked || time.Now().Before(r.mcpFailureUntil)
	return checked, r.mcpInjectable, r.mcpVersion
}

// mcpCapability 探测远端 Claude Code 是否支持 MCP 注入。
//
// 返回 injectable（是否可注入 --mcp-config）、strictOK（是否启用 --strict-mcp-config）与
// 探测到的版本。strictOK 与 injectable 同档：只要支持 --mcp-config 就启用 strict。
//
// 早期实现把 strict 的硬门槛设为 ≥ 2.1.246（担心旧版会为「不加载的项目级 server」等待
// 审批、在 -p 下挂起）。但实测 2.1.245 与 2.1.266 在 strict 下行为完全一致——都正确屏蔽
// 项目 .mcp.json 且都不挂起（见 docs/34 §0.4）。保留该门槛只会让旧版远端白白失去 strict
// 保护，把一个静默的安全缺口（擅自加载仓库根 .mcp.json）留给「避免一次可见的可用性
// 风险」。故改为：strict 照常启用，版本低于 2.1.246 时只打一条可见警告。
// 结果按 runner 缓存，避免每次 run 都拉起一次 claude --version。
func (r *sshRunner) mcpCapability(ctx context.Context) (injectable bool, strictOK bool, version string) {
	if injectable, strictOK, version, done := r.mcpCapabilityState(); done {
		return injectable, strictOK, version
	}
	// 同一时刻只允许一个探测；等待期间不持有 mcpStateMu，cached 读不会被阻塞。
	r.mcpProbeMu.Lock()
	defer r.mcpProbeMu.Unlock()
	if injectable, strictOK, version, done := r.mcpCapabilityState(); done {
		return injectable, strictOK, version
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := r.client.execCommand(probeCtx, sshRemoteCommand("claude --version"))
	r.mcpStateMu.Lock()
	if err != nil {
		// 调用方取消（用户停止/请求断开）不是「远端不可用」，不能污染退避窗口。
		if ctx.Err() != nil {
			r.mcpStateMu.Unlock()
			return false, false, ""
		}
		r.mcpFailureUntil = time.Now().Add(mcpCapabilityRetryInterval)
		r.mcpInjectable = false
		r.mcpStateMu.Unlock()
		return false, false, ""
	}
	r.mcpChecked = true
	r.mcpFailureUntil = time.Time{}
	version = agentVersionFromOutput(string(out))
	r.mcpVersion = version
	r.mcpInjectable = versionAtLeast(version, 2, 1, 0)
	r.mcpStrictOK = r.mcpInjectable
	staleCheck := !r.mcpStaleChecked
	if staleCheck {
		r.mcpStaleChecked = true
	}
	injectable, strictOK = r.mcpInjectable, r.mcpStrictOK
	r.mcpStateMu.Unlock()
	if staleCheck {
		// 控制服务崩溃/SSH 被硬杀时远端 trap 不会执行；每次重连清一次 24h 前的残留。
		// 24h 远长于任何正常会话，避免误删仍在使用的配置。
		go r.cleanupStaleRemoteMCPFiles()
	}
	return injectable, strictOK, version
}

// versionAtLeast 比较形如 "2.1.266" 的版本号是否 ≥ major.minor.patch。
// 解析失败返回 false（不确定一律按不支持处理，避免挂起）。
func versionAtLeast(version string, major, minor, patch int) bool {
	fields := strings.SplitN(strings.TrimSpace(version), ".", 3)
	if len(fields) < 2 {
		return false
	}
	nums := make([]int, 3)
	for i, field := range fields {
		if i >= 3 {
			break
		}
		digits := field
		for j, r := range field {
			if r < '0' || r > '9' {
				digits = field[:j]
				break
			}
		}
		if digits == "" {
			return false
		}
		value := 0
		for _, r := range digits {
			value = value*10 + int(r-'0')
		}
		nums[i] = value
	}
	if nums[0] != major {
		return nums[0] > major
	}
	if nums[1] != minor {
		return nums[1] > minor
	}
	return nums[2] >= patch
}

// uploadRemoteMCPConfig 把 MCP 配置写到远端 0600 临时文件。
//
// 走 SSH 会话的 stdin：内容既不进远端 shell 的 argv（ps 看不到），也不受单参数长度
// 限制，还不依赖 SFTP 子系统（SFTP 调用没有 ctx/超时，子系统卡住会把建会话挂死）。
// 脚本用 umask 077 创建，再用 chmod 加固。
func (r *sshRunner) uploadRemoteMCPConfig(ctx context.Context, content, mcpKey string) (string, string, error) {
	remote := "/tmp/milevia-mcp-" + sanitizeMCPRunKey(mcpKey) + ".json"
	writeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	script := "umask 077; cat > " + shellQuote(remote) + " && chmod 600 " + shellQuote(remote)
	if _, err := r.client.execCommandWithStdin(writeCtx, script, []byte(content)); err != nil {
		// 失败时可能已经创建了截断/半成品文件，尽力删掉再报错。
		r.removeRemoteMCPFile(remote)
		return "", "", fmt.Errorf("在远端写入 MCP 配置失败：%w", err)
	}
	return remote, "", nil
}

// removeRemoteMCPFile 在进程被 SIGKILL / 连接取消后兜底删除远端配置。
// `trap ... EXIT` 在 SIGKILL 下不会执行，长驻会话的 Stop() 正是 SIGKILL。
func (r *sshRunner) removeRemoteMCPFile(path string) {
	if path == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := r.client.execCommand(ctx, "rm -f "+shellQuote(path)); err != nil {
		log.Printf("[mcp] remove remote config %s: %v", path, err)
	}
}

// cleanupStaleRemoteMCPFiles 清理控制服务异常退出后残留在远端 /tmp 的 MCP 配置。
// 只删 24 小时前的文件，且只匹配本功能的文件名前缀。
func (r *sshRunner) cleanupStaleRemoteMCPFiles() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := r.client.execCommand(ctx,
		"find /tmp -maxdepth 1 -type f -name 'milevia-mcp-*.json' -mmin +1440 -delete 2>/dev/null || true"); err != nil {
		log.Printf("[mcp] cleanup stale remote configs: %v", err)
	}
}

// prepareRemoteMCPConfig 生成 SSH 远程命令的 MCP 前置脚本与参数片段，并返回远端
// 配置路径（供进程结束/SIGKILL 后兜底删除）。
func prepareRemoteMCPConfig(ctx context.Context, r *sshRunner, mcpJSON, mcpKey string, strictRequested bool, sink AgentRunSink) (setup string, arg string, remotePath string) {
	if mcpJSON == "" {
		return "", "", ""
	}
	injectable, strictOK, version := r.mcpCapability(ctx)
	if !injectable {
		notifyMCPMessage(sink, "远端 Claude Code 不支持 MCP 配置注入（版本探测失败或版本过低），本次已跳过 MCP。")
		return "", "", ""
	}
	path, note, err := r.uploadRemoteMCPConfig(ctx, mcpJSON, mcpKey)
	if err != nil {
		notifyMCPMessage(sink, "远端 MCP 配置写入失败，本次已跳过 MCP："+err.Error())
		return "", "", ""
	}
	if note != "" {
		notifyMCPMessage(sink, note)
	}
	setup = "trap " + shellQuote("rm -f "+path) + " EXIT; "
	arg = " --mcp-config " + shellQuote(path)
	if strictRequested && strictOK {
		arg += " --strict-mcp-config"
		if !versionAtLeast(version, 2, 1, 246) {
			// 软提示：实测该版本仍正确屏蔽项目 .mcp.json 且不挂起，故不关闭 strict；
			// 万一遇到启动卡住，这条日志能直接指向远端 CLI 版本。
			notifyMCPMessage(sink, "远端 Claude Code 版本 "+version+" 低于 2.1.246；已按实测结果照常启用严格模式，若任务启动卡住请升级远端 CLI。")
		}
	} else if strictRequested {
		notifyMCPMessage(sink, "远端 Claude Code 无法启用 MCP 严格模式，本次已关闭以免会话挂起；项目 .mcp.json 的 server 可能被加载。")
	}
	return setup, arg, path
}

func notifyMCPMessage(sink AgentRunSink, message string) {
	if sink == nil {
		log.Printf("mcp: %s", message)
		return
	}
	sink.Event("stderr", mustJSON(map[string]string{"message": message}))
}

func (r *sshRunner) canonicalProjectPath(ctx context.Context, requested string) (string, error) {
	const pathLimit = 16 << 10
	output, _, err := r.client.execCommandSeparate(ctx, "readlink -f -- "+shellQuote(requested), pathLimit)
	if err != nil {
		return "", fmt.Errorf("解析远端路径失败：%w", err)
	}
	// readlink appends one newline. Spaces and earlier newlines can be part
	// of the directory name, and SSH stderr must stay outside the path.
	resolved, complete := strings.CutSuffix(string(output), "\n")
	if len(output) > pathLimit || !complete || !strings.HasPrefix(resolved, "/") || strings.ContainsRune(resolved, 0) {
		return "", errors.New("远端路径不存在或不是绝对路径")
	}
	if !remotePathWithinRoot(r.rootPath, resolved) {
		return "", errors.New("远端路径超出此连接允许的根路径")
	}
	return resolved, nil
}

// sshRemoteCommand 是在远端跑一条命令时的统一形状：**前置平台托管的目录**。
//
// 为什么必须前置：平台在远端装的那份 CLI 落在托管 npm prefix 下
// （$HOME/.local/share/milevia/toolchain/npm-global），而 SSH 的非交互 shell
// 的 PATH 里没有它（见 crossManagedPathValue 的注释）。不前置的后果是
// "装完仍显示未安装"、升级报"未安装"、会话 command not found。
//
// 目录驱动的工具走 crossProbe（已带前缀），OpenCode 的探测与**会话命令**也带
// （buildSSHOpenCodeCommand）；Claude/Codex 这几条特化路径原先漏了它 ——
// 那不是"设计上不需要"，是漏了。
func sshRemoteCommand(command string) string {
	return crossManagedPathPrefix() + "; " + command
}

func (r *sshRunner) Ready(ctx context.Context) bool {
	out, err := r.client.execCommand(ctx, sshRemoteCommand("command -v claude && claude --version"))
	return err == nil && len(out) > 0
}

func (r *sshRunner) Version(ctx context.Context) string {
	out, err := r.client.execCommand(ctx, sshRemoteCommand("claude --version"))
	if err != nil {
		return ""
	}
	return agentVersionFromOutput(string(out))
}

func (r *sshRunner) CheckUpdate(ctx context.Context) (bool, string, error) {
	local := r.Version(ctx)
	if local == "" {
		return false, "", errors.New("远程服务器上未安装 Claude Code")
	}
	// 最新版次在**控制服务这一侧**查 registry（npm 的版本号跨平台唯一），
	// 与 WSL 侧（wsl_agent_update.go）、目录驱动的工具（agent_catalog_backend.go）
	// 同一口径。远端自己跑 `npm view` 的做法有两个问题：远端没有 npm 或不通
	// 外网时，那一档会变成"读不到最新版本"；而远端的 npm 可能配了私有镜像，
	// 版本号与公网 registry 不是一回事。
	//
	// ⚠️ 走 latestAgentVersion 而不是写死包名：包名由工具目录（agent_catalog.go）
	// 决定，那份清单只有一处 —— 写死一份就会在目录变更时漂移。
	latest, err := latestAgentVersion(ctx, "claude-code")
	if err != nil {
		return false, "", err
	}
	// 与 Codex 侧（以及本机）同一条判据：semver 比较，**不是**字符串不等。
	// 字符串不等会把"本地是比 registry 更新的预发布版"报成"有更新可用"，
	// 用户点下去就把自己降级了。
	available, err := updateAvailableFrom(local, latest)
	if err != nil {
		return false, latest, err
	}
	return available, latest, nil
}

// Update implements AgentRunner。
//
// 编排（确认来源 → 执行 → 健康检查 → 必要时回滚）与 WSL 侧共用一套实现，
// 差别只在"怎么在那边跑命令"（见 cross_npm_update.go）。
//
// ⚠️ 走 crossRun（前置平台托管的目录）而不是 execRemote：平台在远端装的那份
// CLI 不在非交互 shell 的 PATH 上，不前置就找不到它（与 WSL 侧的 wslRunScript
// 同一口径）。
//
// 一个取舍要说明白：确认来源那一步用 `npm prefix -g` 反推全局位置，而 PATH 上
// 的 npm 现在**托管那份优先**。这只影响"用户自己装的工具"（平台登记过的走
// performAgentUpdate → installAgentCLIFor，那里按登记的安装方式决定 npm 与
// prefix，不经这条路）；那一档若升级失败，自动回滚可能定位不到同一个 prefix，
// 于是如实报出错误、交给用户处理，而不是回滚到别的地方去。
func (r *sshRunner) Update(ctx context.Context) (string, string, error) {
	e, _ := agentByID("claude-code")
	return (&catalogAgentBackend{entry: e, shell: r}).Update(ctx)
}

// execRemote 在远端跑一条脚本。
//
// ⚠️ 它**不**前置平台托管的目录：跨端 CLI 那条路请走 crossRun（已前置，见
// crossManagedPathValue 的注释）—— 直接用它会让平台在远端装的那份 CLI 找不到自己。
func (r *sshRunner) execRemote(ctx context.Context, script string) (string, error) {
	out, err := r.client.execCommand(ctx, script)
	return string(out), err
}

// 安装就绪与账号认证分别查询，认证失败不应隐藏管理操作。
func (r *sshRunner) CodexReady(ctx context.Context) bool {
	return r.CodexVersion(ctx) != ""
}

// OpenCodeReady / OpenCodeVersion implement OpenCodeCapableRunner.
// 远端只测“能报版本”，不查 provider 凭据：凭据是否存在由登录状态接口回答，
// 运行失败时再由 CLI 自己给出认证错误。
func (r *sshRunner) OpenCodeReady(ctx context.Context) bool {
	return r.OpenCodeVersion(ctx) != ""
}

func (r *sshRunner) OpenCodeVersion(ctx context.Context) string {
	out, err := r.client.execCommand(ctx, crossManagedPathPrefix()+"; opencode --version")
	if err != nil {
		return ""
	}
	return agentVersionFromOutput(string(out))
}

func (r *sshRunner) CodexVersion(ctx context.Context) string {
	out, err := r.client.execCommand(ctx, sshRemoteCommand("codex --version"))
	if err != nil {
		return ""
	}
	return agentVersionFromOutput(string(out))
}

// codexDefaultModel 返回远端 cli_managed（无档案模型）Codex 将使用的默认模型。
// 远端 codex 默认读 $HOME/.codex/config.toml，经 SSH 原样 cat 后按顶层 model 键解析。
// 读取/解析失败返回空串，调用方回退到仅显示工具名。
func (r *sshRunner) codexDefaultModel(ctx context.Context) string {
	out, err := r.client.execCommand(ctx, `cat "$HOME/.codex/config.toml" 2>/dev/null`)
	if err != nil {
		return ""
	}
	return codexModelFromConfig(out)
}

func (r *sshRunner) codexCLIConfig(ctx context.Context) CLIConfigSnapshot {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := r.client.execCommand(probeCtx, `codex_home="${CODEX_HOME:-$HOME/.codex}"; cat "$codex_home/config.toml" 2>/dev/null`)
	if err != nil {
		return CLIConfigSnapshot{Source: "cli", SourceLabel: "远端 Codex CLI 配置", CredentialState: "unavailable", Error: "无法读取远端 Codex config.toml"}
	}
	view := parseCodexCLIConfig(out)
	view.SourceLabel = "远端 Codex CLI 配置"
	view.Readable = true
	view.CredentialState = "unknown"
	return view
}

func (r *sshRunner) claudeCLIConfig(ctx context.Context) CLIConfigSnapshot {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := r.client.execCommand(probeCtx, `claude_config_dir="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"; cat "$claude_config_dir/settings.json" 2>/dev/null`)
	if err != nil {
		return CLIConfigSnapshot{Source: "cli", SourceLabel: "远端 Claude Code CLI 配置", CredentialState: "unavailable", Error: "无法读取远端 Claude settings.json"}
	}
	view := parseClaudeCLIConfig(out)
	view.SourceLabel = "远端 Claude Code CLI 配置"
	view.Readable = true
	return view
}

// codexModelCatalog 列出远端 Codex 的模型目录（modelCatalogRunner 实现）。
func (r *sshRunner) codexModelCatalog(ctx context.Context) ([]AgentModelOption, error) {
	out, err := r.crossRunLimited(ctx, "codex debug models", codexModelCatalogOutputLimit)
	if err != nil {
		return nil, err
	}
	options := parseCodexModelCatalog([]byte(out))
	if len(options) == 0 {
		return nil, errors.New("codex debug models returned no usable model (ssh)")
	}
	return options, nil
}

func (r *sshRunner) CodexCheckUpdate(ctx context.Context) (bool, string, error) {
	local := r.CodexVersion(ctx)
	if local == "" {
		return false, "", errors.New("远程服务器上未安装 Codex CLI")
	}
	// 与 Claude 侧同一口径：最新版次在控制服务这一侧查 registry，
	// 包名同样取自工具目录（不写死）。
	latest, err := latestAgentVersion(ctx, "codex")
	if err != nil {
		return false, "", err
	}
	available, err := updateAvailableFrom(local, latest)
	if err != nil {
		return false, latest, err
	}
	return available, latest, nil
}

func (r *sshRunner) CodexUpdate(ctx context.Context) (string, string, error) {
	e, _ := agentByID("codex")
	return (&catalogAgentBackend{entry: e, shell: r}).Update(ctx)
}

// ── crossShellRunner：目录驱动的工具（catalogAgentBackend 用）────────────────
//
// 与 CodexCapableRunner 那类逐工具方法的分工：那些只为**真有额外语义**的工具保留
// （Codex 独立的执行适配）。目录里其余工具一律走这三个方法，因此远端新增一个工具
// 时这里不需要任何改动。

// crossProbe 在远端执行 `name args...` 并拿回 stdout。
//
// 逐段 shellQuote：命令名与参数都来自目录（常量），此刻本不存在注入面，但拼 shell
// 命令这一类代码的纪律是"不因为此刻的值可信就省掉转义"。
//
// SSH 侧不做缓存：与既有的 Version / CodexVersion 同一取舍（那两条本来也是每次会话
// 各跑一次远端命令）。超时由调用方的 ctx 兜住（探针走的是请求上下文）。
func (r *sshRunner) crossProbe(ctx context.Context, name string, args ...string) (string, bool) {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, shellQuote(name))
	for _, arg := range args {
		parts = append(parts, shellQuote(arg))
	}
	out, err := r.client.execCommand(ctx, crossManagedPathPrefix()+"; "+strings.Join(parts, " "))
	return strings.TrimSpace(string(out)), err == nil
}

// crossRun 在远端跑一段脚本（升级这类短命令）。
func (r *sshRunner) crossRun(ctx context.Context, script string) (string, error) {
	return r.execRemote(ctx, crossManagedPathPrefix()+"\n"+script)
}

// crossWhere 是"在哪台机器上"的说法，只用于报错文案。
func (r *sshRunner) crossWhere() string { return "远程服务器上" }

// sshChannelHealthTimeout 是"这条 SSH 通道现在通不通"的探测上限。
//
// 与连接握手本身的超时一致（sshClient.connect 的拨号超时）：连不上时早一点把
// "连不上"说出来，比让请求线程占着好。
const sshChannelHealthTimeout = 10 * time.Second

// ChannelHealth 报告这条 SSH 通道当前是否可用。
//
// 判据是"能不能在远端跑一条最便宜的命令"：它一次覆盖 TCP、SSH 握手、认证与
// exec 四层 —— 任何一层断了都表现为跑不起来。
//
// 为什么要单独问一次：工具探测失败有两种完全不同的原因 —— "那个工具没装"与
// "这台机器现在联系不上"。前者该说「未安装」，后者该说「无法检测」
// （docs/42 §5.2 的三档）。注册表只回答"这台机器在不在清单里"，
// 回答不了"现在还连得上吗" —— 于是连不上的 SSH 会被说成"工具没装"，
// 用户被支去装一个装不上的东西。
// sshChannelProbeCommand 是通道探针跑的那条命令。
//
// 用 printf 而不是 echo：它的行为不随 shell 的别名或实现变化，输出里带一个
// 可辨识的标记，日志里一眼能看出"这条命令跑过了"。
const sshChannelProbeCommand = "printf 'MILEVIA_CHANNEL_OK\\n'"

func (r *sshRunner) ChannelHealth(ctx context.Context) (bool, string) {
	probeCtx, cancel := context.WithTimeout(ctx, sshChannelHealthTimeout)
	defer cancel()
	// 判据**只看命令是否成功执行**，不看输出内容：
	// 一次成功的远端命令已经同时证明了 TCP、握手、认证与 exec 四层都通；
	// 而输出可能被远端 shell 掺进别的东西（/etc/profile 的提示、告警），
	// 拿它做判据只会把"通道是好的"误判成"连不上"。
	_, err := r.client.execCommand(probeCtx, sshChannelProbeCommand)
	if err != nil {
		return false, channelFailureLabel(r.channelLabel(), errorText(err))
	}
	return true, ""
}

// channelLabel 是这台机器在给用户看的名字。
func (r *sshRunner) channelLabel() string {
	if name := strings.TrimSpace(r.connName); name != "" {
		return name
	}
	return r.connID
}

// 编译期钉住能力面：签名写歪了只会表现为"这个 runner 突然不支持目录驱动"（断言失败
// 落到 agentBackend 的"尚未接通"分支），而那是一条**看起来像数据问题**的静默降级。
var _ crossShellRunner = (*sshRunner)(nil)
var _ OpenCodeCapableRunner = (*sshRunner)(nil)

// channelHealthRunner 同样钉住：签名写歪了只会表现为"这个 runner 不支持通道检查"
// （断言失败落到 probeChannelHealth 的"通道可用"分支），而那是一条**看起来像
// "工具没装"** 的静默降级 —— 正是这次修复要挡掉的误判。
var _ channelHealthRunner = (*sshRunner)(nil)

// remoteNpmCLIRecovery 是一条"升级失败时可以回滚到哪"的信息。
// SSH 与 WSL 共用（编排见 cross_npm_update.go）。
type remoteNpmCLIRecovery struct {
	prefix  string
	install npmCLIInstall
}

// remoteNpmRollbackCommand 生成"回滚到某个版本"的脚本（SSH 与 WSL 共用）。
func remoteNpmRollbackCommand(prefix, previous string, install npmCLIInstall) string {
	packageRoot := pathpkg.Join(prefix, "lib", "node_modules", install.scope)
	active := pathpkg.Join(packageRoot, install.packageName)
	binary := pathpkg.Join(install.binPath)
	command := pathpkg.Join(prefix, "bin", install.commandName)
	target := pathpkg.Join(active, binary)
	return fmt.Sprintf(`set -eu
root=%s
active=%s
previous=%s
backup=''
for candidate in "$root"/.%s-*; do
  [ -d "$candidate" ] || continue
  case "$(basename "$candidate")" in .%s-interrupted-*) continue ;; esac
  version=$(node -e 'process.stdout.write(require(process.argv[1]).version)' "$candidate/package.json" 2>/dev/null || true)
  if [ "$version" = "$previous" ] && [ -f "$candidate/%s" ] && [ -x "$candidate/%s" ]; then
    backup="$candidate"
    break
  fi
done
[ -n "$backup" ]
if [ -e "$active" ] || [ -L "$active" ]; then
  mv "$active" "$root/.%s-interrupted-$(date +%%s)-$$"
fi
mv "$backup" "$active"
mkdir -p %s
rm -f %s
ln -s %s %s`, shellQuote(packageRoot), shellQuote(active), shellQuote(previous), install.packageName, install.packageName, binary, binary, install.packageName, shellQuote(pathpkg.Join(prefix, "bin")), shellQuote(command), shellQuote(target), shellQuote(command))
}

// sshClaudeExitPrefix 是**一次性 SSH 运行**失败的前缀，是 claudeExitPrefix 的远程版本。
//
// 必须含"失败"：localizedErrorText 的直通判据是"含中文 且（含「失败」或没有残留英文）"，
// 而这条消息后面必然跟着一段英文（退出描述或 stderr），少了这两个字就会被套上
// "任务执行失败，请查看任务日志后重试。" —— 一句指不到原因、还让用户去翻并不存在的
// "任务日志"的误导文案（2026-09-29 实测：原来的"远程 Claude 退出："正是如此，
// 而同一次改动里 StartSession 那条已经改成了含"失败"的文案，一次性路径漏了）。
const sshClaudeExitPrefix = "远程 Claude 运行失败："

// sshExitSummary 把 SSH 的等待错误压成**有界**的短形态。
//
// 不能直接把 waitErr 交给 %w：ssh.ExitError 的文案是 Waitmsg.String()，里面除了
// "Process exited with status 137 from signal KILL"（47 字节）还会拼上
// ". Reason was: <远端给的字符串>" —— 那一段的长度**由远端 sshd 决定**，不受我们控制，
// 它会把详情段的字节预算整个挤掉。这里自己拼一个短且稳定的形态：状态码与信号名，
// 两者都还是远端给的，所以同样要限长。
func sshExitSummary(err error) string {
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		summary := fmt.Sprintf("exit %d", exitErr.ExitStatus())
		if signal := strings.TrimSpace(exitErr.Signal()); signal != "" {
			summary += "（" + truncateBytesHead(signal, 12) + "）"
		}
		return summary
	}
	return truncateBytesHead(err.Error(), 40)
}

// truncateBytesHead 按**字节**限长并保留开头（UTF-8 安全，不会切出半个字符）。
//
// 为什么不复用 truncateRunes：这里的预算是**字节**预算（insightRunErrorMessage 的 240
// 是 len()），而 runes 与 bytes 在中文上差三倍 —— 第一版就是这么写的，被
// TestSSHExitSummaryIsBounded 当场抓住（40 runes 的中文 = 120 字节）。
func truncateBytesHead(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

func (r *sshRunner) Run(ctx context.Context, request AgentRunRequest, sink AgentRunSink) error {
	if request.AgentID == "codex" {
		return r.runCodex(ctx, request, sink)
	}
	if request.AgentID == "opencode" {
		return r.runOpenCode(ctx, request, sink)
	}
	approvalURL := ""
	if needsClaudeApprovalHook(request.PermissionMode) {
		var err error
		approvalURL, err = r.client.startApprovalTunnel(ctx, r.controlURL)
		if err != nil {
			return err
		}
	}
	session, err := r.client.newSession(ctx, request.ProjectPath)
	if err != nil {
		return err
	}
	defer session.Close()

	// Build the remote claude command with approval environment variables.
	// Inject an inline approval hook script so the remote Claude Code can
	// call back to the control plane for user approval.  The whole settings
	// JSON is shell-quoted; the inner curl command uses single quotes which
	// cannot themselves contain single quotes.  runID / runToken / controlURL
	// are UUIDs or configured addresses which are single-quote-free by
	// construction so this is safe.
	approvalHookCmd := ""
	if needsClaudeApprovalHook(request.PermissionMode) {
		approvalHookCmd = fmt.Sprintf(
			`curl -fsS --max-time 305 -X POST %s/api/internal/approvals/wait -H 'Content-Type: application/json' -H 'X-Auto-Run-ID: %s' -H 'X-Auto-Approval-Token: %s' --data-binary @-`,
			approvalURL,
			request.RunID,
			request.RunToken,
		)
	}
	permissionArgs := sshClaudePermissionArgs(request.PermissionMode, approvalHookCmd, request.MCPAutoApproveTools)
	if request.PromptOptimization {
		permissionArgs = strings.TrimSpace(codexShellArgs(claudePromptOptimizationArgs))
	} else if len(request.ReadOnlyTools) > 0 {
		// 只读执行：default + 仅放行只读工具（与本地 claude runner 一致）。额外用
		// --settings permissions.deny 把可写/可执行工具从模型工具集里真正移除。
		settings, err := insightReadOnlySettingsJSON()
		if err != nil {
			return err
		}
		permissionArgs = "--permission-mode default --allowedTools " + shellQuote(strings.Join(request.ReadOnlyTools, " ")) +
			" --settings " + shellQuote(settings)
	}
	if len(request.OutputSchema) > 0 {
		if !json.Valid(request.OutputSchema) {
			return errors.New("invalid Claude output schema")
		}
		permissionArgs += " --json-schema " + shellQuote(string(request.OutputSchema))
	}
	// Explicitly resume the tracked session so one-shot SSH runs stay in the
	// same conversation context. Mirrors claudeCLIRunner.args. 会话无关的只读分析
	//（SkipSessionID）不带会话参数，避免 plan 模式一次性调用走"待命"分支。
	sessionArg := ""
	if request.PromptOptimization {
		sessionArg = "--no-session-persistence"
	} else if !request.SkipSessionID {
		if request.Resume && request.SessionID != "" {
			sessionArg = "--resume " + shellQuote(request.SessionID)
		} else if request.SessionID != "" {
			sessionArg = "--session-id " + shellQuote(request.SessionID)
		}
	}
	// 模型选择与本地 runner 对齐：会话/档案指定的模型经 shellQuote 拼进远端命令
	// （远端 claude 的 --model）。此前 SSH 路径完全没有模型参数，"项目 AI 配置里
	// 填的模型"在 SSH 项目上会静默失效。
	modelArg := sshClaudeModelArgs(request.Model, request.ReasoningEffort)
	// --allowedTools（只读执行）要求 prompt 经 stdin 提供（`claude ... -` 读 stdin）；
	// 否则按 argv 传 prompt。
	// MCP：优先 SFTP 写远端 0600 文件（不进 shell argv）；SFTP 不可用时才回退到
	// 同一 shell 命令内的 base64 写入，并由 trap + 控制侧兜底清理。
	mcpSetup, mcpArg, mcpPath := prepareRemoteMCPConfig(ctx, r, request.MCPConfigJSON, request.MCPKey, request.StrictMCP, sink)
	// 进程被 SIGKILL / ctx 取消时远端 trap 不会执行，函数返回时无条件兜底删除。
	defer r.removeRemoteMCPFile(mcpPath)
	cmd := buildSSHClaudeRunCommand(request, mcpSetup, mcpArg, permissionArgs, sessionArg, modelArg)
	if request.PromptOptimization {
		session.Stdin = strings.NewReader(request.Prompt)
	}

	stdout, err := session.StdoutPipe()
	if err != nil {
		return fmt.Errorf("SSH stdout pipe: %w", err)
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		return fmt.Errorf("SSH stderr pipe: %w", err)
	}
	cmd, stopCLI, err := ordinaryCLIRemoteScript(ctx, ordinaryCLIConfig(ctx), r, request.ProjectPath, cmd)
	defer func() {
		if stopCLI != nil {
			stopCLI()
		}
	}()
	if err != nil {
		session.Close()
		return err
	}
	if startErr := session.Start(cmd); startErr != nil {
		return fmt.Errorf("启动远程 Claude 失败：%w", startErr)
	}

	done := make(chan error, 1)
	// 与本地/WSL 的一次性运行一致：包一层 sink 记下 CLI 自报的失败原因，并缓存 stderr 尾部。
	// SSH 这条路径原来只报"远程 Claude 退出：<status>"，API 级失败（上游 4xx/限流/超限）与
	// 远端崩溃的真因分别在 stdout 的 result 事件和 stderr 里，取不到就永远是一句无信息量的
	// 退出状态——而远程项目恰恰是最难就地排查的。
	recorded := &claudeResultErrorSink{AgentRunSink: sink}
	// 终结事件转成收尾信号：与本地/WSL 一致，result 只是"这一轮答完了"，远端进程
	// 还要收尾；而远端后裔若握着 stdout，reader 等不到 EOF，done 永远不会返回。
	// 没有这个信号时，整条运行只能等用户取消（WSL/本地已有上界）。
	terminal := newTerminalSignalSink(recorded, "result")
	var stderrTail = &stderrCapture{}
	go func() {
		done <- readClaudeJSONLines(stdout, terminal)
	}()
	go func() {
		readStderrLines(stderr, recorded, stderrTail)
	}()

	// finish 处理"stdout reader 已结束"的收尾：成功 result 已完整到达时以结果为准
	// （见 claudeRunExitSucceeded）。
	finish := func(readErr error) error {
		waitErr := session.Wait()
		// 与本地/WSL 一致：成功的终结 result 已完整到达时，远端进程的非零退出码、
		// 以及收尾阶段才出现的流错误都不再把运行判成失败（取消仍走 ctx 分支）。
		// 必须放在 err / waitErr 之前：结果之后 SSH 通道重置并不代表这次运行没跑完。
		// SSH 的 waitErr 只来自远端退出/通道关闭，没有本地容器与租约错误混入；
		// 治理类排除仍由 claudeRunExitSucceeded 统一处理，避免三条路径判定漂移。
		if claudeRunExitSucceeded(recorded, ctx, waitErr) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		if waitErr != nil {
			return sshClaudeRunFailureError(waitErr, recorded.failureResult(), stderrTail.tail())
		}
		return nil
	}
	// killSession 是收尾超时/取消时的统一动作：结束远端进程并关闭通道。
	killSession := func() {
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
	}

	select {
	case <-ctx.Done():
		killSession()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		return ctx.Err()
	case err := <-done:
		return finish(err)
	case <-terminal.done:
		// result 已完整到达：先给远端进程自然退出的窗口（与本地/WSL 的收尾看护同口径）。
		select {
		case err := <-done:
			return finish(err)
		case <-ctx.Done():
			killSession()
			select {
			case <-done:
			case <-time.After(agentProcessTeardownGrace):
			}
			return ctx.Err()
		case <-time.After(agentProcessTeardownGrace):
			// 远端后裔握着 stdout：有界收尾，不让运行永久停在 running。
			killSession()
			select {
			case <-done:
			case <-time.After(agentProcessTeardownGrace):
			}
			waitErr := session.Wait()
			// 这里的非零退出是我们自己 SIGKILL 造成的，成功 result 已到就不该改判；
			// 治理类错误仍由统一判定拦下（SSH 的 waitErr 通常不含它们）。
			if claudeRunExitSucceeded(recorded, ctx, waitErr) {
				return nil
			}
			// 这里不走 finish：done 的读取错误多半只是我们关通道造成的 EOF，
			// 用它会把 CLI 自报的失败原因顶掉；有 waitErr 时以它为准。
			if waitErr != nil {
				return sshClaudeRunFailureError(waitErr, recorded.failureResult(), stderrTail.tail())
			}
			return errors.New("远程 Claude 收尾超时：结果流没有关闭")
		}
	}
}

// sshClaudeRunFailureError 组装"一次性 SSH 运行失败"的整条错误：
// `前缀 + 有界摘要 + 按剩余预算收窄的详情段`。
//
// ⚠️ 整条组装**只在这里**，是为了让它可被直接测试：算式曾经只存在于调用点，
// 而调用点要靠真实 SSH 失败才能驱动（`ssh.ExitError` 的字段私有、造不出来），
// 于是测试只能**自己重算一遍算式**——把调用点改坏它照样绿（2026-09-29 复查用变异
// 实测过：改成沿用本地的 180 后整条 257 字节、被 insightRunErrorMessage 截掉末尾，
// 而那条测试仍然 PASS）。抽成函数之后，测试驱动的是真正发出去的那条串。
func sshClaudeRunFailureError(waitErr error, failure json.RawMessage, stderrTail string) error {
	summary := sshExitSummary(waitErr)
	// 详情段的内容额度 = 240 - 前缀 - 摘要 - 括号。括号取较大的那个
	// （claudeDetailWrapperBytes = "（stderr：…）" 的 15 字节）：这一段是走 CLI 分支
	// 还是 stderr 分支由运行结果决定，事先不知道，按大的算才不会挤破外层截断。
	// 必须按实际长度反推：SSH 这三段加起来比本地那套长，沿用本地的 180 会超出
	// insightRunErrorMessage 的截断，而它保留开头、切掉末尾 —— 被切掉的恰好是
	// 最想保住的报错原文。
	detailBudget := insightRunMessageBytes - len(sshClaudeExitPrefix) - len(summary) - claudeDetailWrapperBytes
	detail := claudeRunFailureDetailWithin(detailBudget, failure, stderrTail)
	return fmt.Errorf("%s%s%s", sshClaudeExitPrefix, summary, detail)
}

// remoteCodexBaseURLProbe 读取远端 ~/.codex/config.toml 顶层的 openai_base_url，
// 无则退回 $OPENAI_BASE_URL；两者皆空时输出空串（由 runCodex 回退到远端默认配置）。
const remoteCodexBaseURLProbe = `url=; if command -v awk >/dev/null 2>&1; then url=$(awk -F'"' '/^openai_base_url[[:space:]]*=/{print $2; exit}' ~/.codex/config.toml 2>/dev/null); fi; [ -n "$url" ] || url="$OPENAI_BASE_URL"; printf '%s' "$url"`

// remoteCodexBaseURL returns the Codex endpoint the remote host points at for
// launching new HTTPS threads, or "" when the host has none configured.
func (r *sshRunner) remoteCodexBaseURL(ctx context.Context) string {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := r.client.execCommand(probeCtx, remoteCodexBaseURLProbe)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// sshSessionPrefix 是远端**会话**命令的前置：先导出托管目录的 PATH。
//
// 与 sshRemoteCommand 同一件事，但用**换行**分隔而不是 "; "：会话命令的前置片段
// 以什么结尾并不统一（远端 MCP 那段以 "; " 结尾，见 prepareRemoteMCPConfig），
// 换行是唯一一种与"前面是什么"无关的接法 —— 它不会把两条语句粘成一条。
func sshSessionPrefix() string {
	return crossManagedPathPrefix() + "\n"
}

// buildSSHClaudeRunCommand 拼装远端一次性 Claude 命令。抽成纯函数是为了能直接断言参数
// 装配（尤其是 --model 的引号与位置），Run 与测试共用同一份拼装逻辑。
func buildSSHClaudeRunCommand(request AgentRunRequest, mcpSetup, mcpArg, permissionArgs, sessionArg, modelArg string) string {
	// 会话命令同样要前置平台托管的目录：平台在远端装的那份 CLI 落在托管 npm
	// prefix 下，不在非交互 shell 的 PATH 上（见 sshRemoteCommand 的注释）。
	setup := sshSessionPrefix() + mcpSetup
	if request.PromptViaStdin && !request.PromptOptimization {
		// --allowedTools（只读执行）要求 prompt 经 stdin 提供（`claude ... -` 读 stdin）。
		return fmt.Sprintf(
			"%scd %s && printf '%%s' %s | claude -p --verbose --output-format stream-json --include-partial-messages%s %s %s%s -",
			setup,
			shellQuote(request.ProjectPath),
			shellQuote(request.Prompt),
			mcpArg,
			permissionArgs,
			sessionArg,
			modelArg,
		)
	}
	promptArg := ""
	if !request.PromptOptimization {
		promptArg = " " + shellQuote(request.Prompt)
	}
	return fmt.Sprintf(
		"%scd %s && claude -p --verbose --output-format stream-json --include-partial-messages%s %s %s%s%s",
		setup,
		shellQuote(request.ProjectPath),
		mcpArg,
		permissionArgs,
		sessionArg,
		modelArg,
		promptArg,
	)
}

// buildSSHCodexExecCommand 拼装远端一次性 Codex 命令（同上，纯函数以便断言）。
// 参数顺序刻意与本地 codexCLIRunner.Run 保持一致：模型覆盖紧跟在 exec（或 MCP 参数）之后、
// resume/sandbox 之前——这条顺序在生产里已被档案带模型的会话反复验证过，SSH 没有真机可测，
// 更不该自创一种新排布。
func buildSSHCodexExecCommand(request AgentRunRequest, transportArgs, configArg, schemaArg, policy string) string {
	setup, effortArg := codexShellEffort("codex", "exec", request.ReasoningEffort)
	promptInput, promptArgs := codexExecShellPrompt(request)
	if request.PromptOptimization {
		transportArgs += codexShellArgs(codexPromptOptimizationArgs) + codexShellArgs(request.CodexMCPArgs)
	}
	modelArg := ""
	if request.Model != "" {
		modelArg = fmt.Sprintf(" -c %s", shellQuote(fmt.Sprintf("model=%q", request.Model)))
	}
	modelArg += effortArg
	imageArgs := ""
	for _, attachment := range request.Attachments {
		if nativeImageMediaType(attachment.MediaType) {
			imageArgs += " --image " + shellQuote(attachment.Path)
		}
	}
	if request.Resume {
		// resume 同样要跳过 git 仓库检查：远端项目目录也可能还没有 .git，
		// 缺这个开关时 CLI 会在恢复会话前就退出（与本地/WSL 的 resume 分支一致）。
		return fmt.Sprintf("%s%scodex exec%s resume -c %s -c %s --json --skip-git-repo-check%s %s%s",
			setup, promptInput, modelArg, shellQuote(configArg), shellQuote(codexExecApprovalOverride), schemaArg+imageArgs, shellQuote(request.SessionID), promptArgs)
	}
	return fmt.Sprintf("%s%scodex exec %s%s -c %s -c %s --json --skip-git-repo-check --color never -C %s --sandbox %s%s%s",
		setup, promptInput, transportArgs, modelArg, shellQuote(configArg), shellQuote(codexExecApprovalOverride), shellQuote(request.ProjectPath), policy, schemaArg+imageArgs, promptArgs)
}

func buildSSHCodexReviewCommand(request AgentRunRequest, transportArgs string) string {
	setup, effortArg := codexShellEffort("codex", "review", request.ReasoningEffort)
	promptInput, promptArgs := codexShellPrompt(request.Prompt, codexReviewTargetArgs(request.Prompt, false))
	command := setup + promptInput + "codex"
	if transportArgs != "" {
		command += " " + transportArgs
	}
	return command + codexShellArgs(codexReviewArgs(request, nil, nil)) + effortArg + promptArgs
}

func (r *sshRunner) runCodexReview(ctx context.Context, request AgentRunRequest, sink AgentRunSink) error {
	transportArgs := ""
	if baseURL := r.remoteCodexBaseURL(ctx); baseURL != "" {
		transportArgs = "--disable responses_websockets -c model_provider=milevia -c model_providers.milevia.name=Milevia -c model_providers.milevia.base_url=" + shellQuote(baseURL) +
			" -c model_providers.milevia.wire_api=responses -c model_providers.milevia.requires_openai_auth=true -c model_providers.milevia.supports_websockets=false -c model_providers.milevia.request_max_retries=2 -c model_providers.milevia.stream_max_retries=2 -c model_auto_compact_token_limit=80000 -c model_context_window=100000"
	}
	command := buildSSHCodexReviewCommand(request, transportArgs)
	fullCommand := fmt.Sprintf("%scd %s || exit 1\n%s", sshSessionPrefix(), shellQuote(request.ProjectPath), command)
	fullCommand, stopCLI, err := ordinaryCLIRemoteScript(ctx, ordinaryCLIConfig(ctx), r, request.ProjectPath, fullCommand)
	if err != nil {
		return err
	}
	if stopCLI != nil {
		defer stopCLI()
	}

	session, err := r.client.newSession(ctx, request.ProjectPath)
	if err != nil {
		return err
	}
	defer session.Close()

	var output bytes.Buffer
	outputWriter := &cappedWriter{buf: &output, limit: maxCodexReviewOutputBytes + 1}
	var stderr bytes.Buffer
	stderrWriter := &cappedWriter{buf: &stderr, limit: 64 << 10}
	session.Stdout = outputWriter
	session.Stderr = stderrWriter
	finished := make(chan error, 1)
	go func() { finished <- session.Run(fullCommand) }()
	select {
	case <-ctx.Done():
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
		}
		return ctx.Err()
	case err := <-finished:
		if err != nil {
			if detail := strings.TrimSpace(redactCodexText(stderr.String())); detail != "" {
				sink.Event("stderr", mustJSON(map[string]string{"message": codexDiagnostic(detail)}))
			}
			return fmt.Errorf("远程 Codex 代码审查失败：%w", err)
		}
	}
	if outputWriter.written > maxCodexReviewOutputBytes {
		return errors.New("Codex review output exceeded the size limit")
	}
	review := strings.TrimSpace(output.String())
	if review == "" {
		return errors.New("Codex review completed without a report")
	}
	sink.AssistantText(redactCodexText(review), "")
	return nil
}

// runCodex executes one non-interactive Codex turn on the remote host over SSH.
// It mirrors the local codexCLIRunner.Run command line, streaming JSONL on
// stdout and diagnostic lines on stderr through the same sinks.
func (r *sshRunner) runCodex(ctx context.Context, request AgentRunRequest, sink AgentRunSink) error {
	if instructions, ok := codexReviewInstructions(request.AgentID, request.Prompt); ok {
		if len(request.Attachments) > 0 {
			return errors.New("Codex 原生代码审查当前不支持附件，请先移除附件")
		}
		request.Prompt = instructions
		return r.runCodexReview(ctx, request, sink)
	}
	policy, err := codexSandbox(request.PermissionMode)
	if err != nil {
		return err
	}
	configArg := fmt.Sprintf("sandbox_mode=%q", policy)
	// New threads that can resolve a Codex endpoint are told to use a temporary
	// HTTPS provider (that endpoint has no stable WebSocket path). Existing
	// resumed threads keep the original command path and are intentionally not
	// adapted here.
	//
	// The SSH runner has no profile-driven base URL like the local/WSL runners:
	// the remote Codex owns its config/auth. Resolve the endpoint the remote
	// already points at; when the remote has none configured, run Codex with its
	// own provider/auth (the pre-change behavior) instead of aborting the run.
	transportArgs := ""
	schemaSetup := ""
	schemaPath := ""
	schemaArg := ""
	if len(request.OutputSchema) > 0 {
		schema, schemaErr := codexOutputSchema(request.OutputSchema)
		if schemaErr != nil {
			return schemaErr
		}
		schemaPath = "/tmp/milevia-codex-schema-" + uuid.NewString() + ".json"
		if request.PromptOptimization {
			defer r.removeRemoteMCPFile(schemaPath)
		}
		encoded := base64.StdEncoding.EncodeToString(schema)
		schemaSetup = fmt.Sprintf("printf '%%s' %s | base64 -d > %s && trap 'rm -f %s' EXIT && ", shellQuote(encoded), shellQuote(schemaPath), shellQuote(schemaPath))
		schemaArg = " --output-schema " + shellQuote(schemaPath)
	}
	if !request.Resume {
		if baseURL := r.remoteCodexBaseURL(ctx); baseURL != "" {
			transportArgs = "--disable responses_websockets -c model_provider=milevia -c model_providers.milevia.name=Milevia -c model_providers.milevia.base_url=" + shellQuote(baseURL) +
				" -c model_providers.milevia.wire_api=responses -c model_providers.milevia.requires_openai_auth=true -c model_providers.milevia.supports_websockets=false -c model_providers.milevia.request_max_retries=2 -c model_providers.milevia.stream_max_retries=2 -c model_auto_compact_token_limit=80000 -c model_context_window=100000"
		}
	}
	// 模型与本地 Codex runner 对齐：-c model="..." 由 buildSSHCodexExecCommand 按与本地
	// 相同的参数顺序拼进远端命令。此前 SSH 路径完全没有模型参数，"项目 AI 配置里填的模型"
	// 在 SSH 项目上会静默失效。
	if request.PromptOptimization {
		probeCtx, cancel := context.WithTimeout(ctx, codexPromptOptimizationMCPBudget)
		probe := sshRemoteCommand("cd " + shellQuote(request.ProjectPath) + " && codex mcp list --json")
		output, _, probeErr := r.client.execCommandSeparate(probeCtx, probe, codexPromptOptimizationMCPLimit)
		cancel()
		request.CodexMCPArgs, err = codexPromptOptimizationMCPArgs(output, probeErr)
		if err != nil {
			return err
		}
	}
	cmd := buildSSHCodexExecCommand(request, transportArgs, configArg, schemaArg, policy)
	// Run from the project directory so Codex resolves relative paths correctly.
	clock := ""
	if _, ok := sink.(codexContextSink); ok {
		clock = codexContextClockCommand + "\n"
	}
	fullCmd := fmt.Sprintf("%s%scd %s || exit 1\n%s%s", sshSessionPrefix(), schemaSetup, shellQuote(request.ProjectPath), clock, cmd)

	session, err := r.client.newSession(ctx, request.ProjectPath)
	if err != nil {
		return err
	}
	defer session.Close()
	if request.PromptOptimization {
		session.Stdin = strings.NewReader(request.Prompt)
	}

	stdout, err := session.StdoutPipe()
	if err != nil {
		return fmt.Errorf("SSH stdout pipe: %w", err)
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		return fmt.Errorf("SSH stderr pipe: %w", err)
	}
	fullCmd, stopCLI, err := ordinaryCLIRemoteScript(ctx, ordinaryCLIConfig(ctx), r, request.ProjectPath, fullCmd)
	defer func() {
		if stopCLI != nil {
			stopCLI()
		}
	}()
	if err != nil {
		session.Close()
		return err
	}
	rollouts, closeRollouts := r.codexRollouts(request.ProjectPath)
	sink, finishContext := observeCodexContext(ctx, sink, rollouts, closeRollouts, true)
	defer finishContext()
	if err := session.Start(fullCmd); err != nil {
		return fmt.Errorf("启动远程 Codex 失败：%w", err)
	}

	completion := newCodexTurnCompletion()
	done := make(chan struct{})
	go func() { readCodexJSONL(ctx, stdout, sink, "", completion); close(done) }()
	go func() { readCodexStderr(stderr, sink) }()

	select {
	case <-ctx.Done():
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		return ctx.Err()
	case <-completion.done:
		// The remote Codex has emitted its terminal event. Its wrapper may still
		// retain stdout/stderr, so close the remote process instead of waiting
		// indefinitely for the stream to reach EOF.
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		return nil
	case <-done:
		if completion.finished() {
			_ = session.Signal(ssh.SIGKILL)
			_ = session.Close()
			return nil
		}
		waitErr := session.Wait()
		if waitErr != nil {
			return fmt.Errorf("远程 Codex 退出：%w", waitErr)
		}
		return nil
	}
}

// runOpenCode executes one OpenCode turn on the remote host over SSH.
// 配置（MCP）先落到 0600 临时文件，命令里只出现路径；权限与自动更新开关直接走环境。
func (r *sshRunner) runOpenCode(ctx context.Context, request AgentRunRequest, sink AgentRunSink) error {
	configPath := ""
	if strings.TrimSpace(request.OpenCodeConfig) != "" {
		path, warning, err := r.uploadOpenCodeConfig(ctx, request.OpenCodeConfig)
		if err != nil {
			return err
		}
		configPath = path
		if warning != "" {
			sink.Event("stderr", mustJSON(map[string]string{"message": warning}))
		}
	}
	if configPath != "" {
		// EXIT trap 是主清理路径；这里再兜一次，防止 SIGKILL / 连接中断跳过 trap。
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = r.client.execCommand(cleanupCtx, "rm -f "+shellQuote(configPath))
		}()
	}
	command, err := buildSSHOpenCodeCommand(request, configPath)
	if err != nil {
		return err
	}
	session, err := r.client.newSession(ctx, request.ProjectPath)
	if err != nil {
		return err
	}
	defer session.Close()

	stdin, err := session.StdinPipe()
	if err != nil {
		return fmt.Errorf("SSH OpenCode stdin pipe: %w", err)
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		return fmt.Errorf("SSH OpenCode stdout pipe: %w", err)
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		return fmt.Errorf("SSH OpenCode stderr pipe: %w", err)
	}
	command, stopCLI, err := ordinaryCLIRemoteScript(ctx, ordinaryCLIConfig(ctx), r, request.ProjectPath, command)
	defer func() {
		if stopCLI != nil {
			stopCLI()
		}
	}()
	if err != nil {
		session.Close()
		return err
	}
	if err := session.Start(command); err != nil {
		return fmt.Errorf("启动远程 OpenCode 失败：%w", err)
	}

	completion := newOpenCodeCompletion()
	promptErr := writeOpenCodePrompt(stdin, request.Prompt)
	done := make(chan struct{})
	go func() {
		readOpenCodeJSONL(stdout, sink, completion)
		close(done)
	}()
	go readOpenCodeStderr(stderr, sink, completion)

	select {
	case <-ctx.Done():
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		return ctx.Err()
	case <-completion.done:
		// 先等远端 shell 自己退出：它还要执行 EXIT trap 删除 0600 配置。
		// 只有在 CLI 退出后仍有子进程握着管道时才杀。
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = session.Signal(ssh.SIGKILL)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
		}
		_ = session.Close()
		return completion.failure()
	case <-done:
		if completion.finished() {
			_ = session.Signal(ssh.SIGKILL)
			_ = session.Close()
			return completion.failure()
		}
		waitCh := make(chan error, 1)
		go func() { waitCh <- session.Wait() }()
		var waitErr error
		select {
		case waitErr = <-waitCh:
		case <-ctx.Done():
			_ = session.Signal(ssh.SIGKILL)
			_ = session.Close()
			return ctx.Err()
		case <-time.After(5 * time.Second):
			_ = session.Signal(ssh.SIGKILL)
			_ = session.Close()
			return fmt.Errorf(opencodeExitPrefix + "远程会话退出超时")
		}
		if waitErr != nil {
			return fmt.Errorf(opencodeExitPrefix+"%w", waitErr)
		}
		if writeErr := waitOpenCodePrompt(promptErr); writeErr != nil {
			return fmt.Errorf("写入 OpenCode 提示词失败：%w", writeErr)
		}
		return nil
	}
}

// uploadOpenCodeConfig 把内联配置写到远端 /tmp 下的 0600 文件。
// SFTP 不可用时回退 base64；回退路径会在 stderr 留一条可见说明。
func (r *sshRunner) uploadOpenCodeConfig(ctx context.Context, content string) (string, string, error) {
	remote := pathpkg.Join("/tmp", "milevia-opencode-"+uuid.NewString()+".json")
	client, err := r.client.getSFTPClient(ctx)
	if err == nil {
		file, openErr := client.OpenFile(remote, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if openErr == nil {
			chmodErr := file.Chmod(0o600)
			written, writeErr := io.WriteString(file, content)
			closeErr := file.Close()
			if chmodErr == nil && writeErr == nil && closeErr == nil && written == len(content) {
				return remote, "", nil
			}
		}
		_ = client.Remove(remote)
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(content))
	script := fmt.Sprintf("printf '%%s' %s | base64 -d > %s && chmod 600 %s",
		shellQuote(encoded), shellQuote(remote), shellQuote(remote))
	if _, err := r.client.execCommand(ctx, script); err != nil {
		return "", "", fmt.Errorf("在远端写入 OpenCode 配置失败：%w", err)
	}
	return remote, "SFTP 不可用，OpenCode MCP 配置已通过 base64 命令行写入远端临时文件；同机用户可能在此刻看到配置内容", nil
}

// buildSSHOpenCodeCommand 是纯函数，便于断言引号与参数顺序。
// 注意不能用 `exec opencode`：exec 会跳过 EXIT trap，临时配置文件就删不掉。
func buildSSHOpenCodeCommand(request AgentRunRequest, configPath string) (string, error) {
	args, err := opencodeExecArgs(request)
	if err != nil {
		return "", err
	}
	permission, err := opencodePermissionJSON(request.PermissionMode)
	if err != nil {
		return "", err
	}
	var script strings.Builder
	script.WriteString(crossManagedPathPrefix())
	script.WriteString("\n")
	if configPath != "" {
		script.WriteString("trap 'rm -f " + configPath + "' EXIT\n")
		script.WriteString("export OPENCODE_CONFIG_CONTENT=\"$(cat " + shellQuote(configPath) + ")\"\n")
	}
	script.WriteString("export OPENCODE_PERMISSION=" + shellQuote(permission) + "\n")
	script.WriteString("export OPENCODE_DISABLE_AUTOUPDATE=true\n")
	// cd 失败必须中止：否则 OpenCode 会带着 workspace_write/full_control 在远端
	// 家目录里跑起来，把"项目目录已不存在"变成"在错误目录里改文件"。
	script.WriteString("cd " + shellQuote(request.ProjectPath) + " || exit 1\n")
	script.WriteString("opencode")
	for _, arg := range args {
		script.WriteString(" " + shellQuote(arg))
	}
	script.WriteString("\nstatus=$?\nexit $status\n")
	return script.String(), nil
}

func (r *sshRunner) StartSession(ctx context.Context, req AgentSessionRequest) (AgentSession, error) {
	approvalURL := ""
	if needsClaudeApprovalHook(req.PermissionMode) {
		var err error
		approvalURL, err = r.client.startApprovalTunnel(ctx, r.controlURL)
		if err != nil {
			return nil, err
		}
	}
	session, err := r.client.newSession(ctx, req.ProjectPath)
	if err != nil {
		return nil, err
	}

	// Build the persistent stream-json command with inline approval hook.
	approvalHookCmd := ""
	if needsClaudeApprovalHook(req.PermissionMode) {
		approvalHookCmd = fmt.Sprintf(
			`curl -fsS --max-time 305 -X POST %s/api/internal/approvals/wait -H 'Content-Type: application/json' -H 'X-Auto-Conversation-ID: %s' -H 'X-Auto-Approval-Token: %s' --data-binary @-`,
			approvalURL,
			req.ConversationID,
			req.ApprovalToken,
		)
	}
	permissionArgs := sshClaudePermissionArgs(req.PermissionMode, approvalHookCmd, req.MCPAutoApproveTools)
	// Pass the session ID explicitly so the remote CLI resumes the exact
	// conversation Milevia tracked, instead of relying on the CLI's implicit
	// "most recent session" behavior (which breaks after the session file ages
	// out or another conversation interleaves). Mirrors claudeCLIRunner.sessionArgs.
	sessionArg := ""
	if req.Resume && req.SessionID != "" {
		sessionArg = "--resume " + shellQuote(req.SessionID)
	} else if req.SessionID != "" {
		sessionArg = "--session-id " + shellQuote(req.SessionID)
	}
	mcpSetup, mcpArg, mcpPath := prepareRemoteMCPConfig(ctx, r, req.MCPConfigJSON, req.MCPKey, req.StrictMCP, nil)
	// 注意：这里**不能** defer 删除。StartSession 返回的是「会话已启动」，远端 Claude
	// 还没读到 --mcp-config 文件；清理由 mcpCleanup（Stop/进程退出）与远端 trap 负责，
	// 各错误分支在 return 前显式删除。
	// 长驻远端会话同样按会话/档案指定的模型启动；模型变化会经
	// conversationSessionManager 退役旧会话后带新 --model 重启。
	modelArg := sshClaudeModelArgs(req.Model, req.ReasoningEffort)
	// 与本地/WSL 同口径：把 MCP 启动等待压到用户配置的上限内。远端没有 env 通道，
	// 用 "VAR=VAL claude ..." 的进程级前缀设置，不污染远端 shell（也不会进 ps 的
	// 环境列表，值本身不是密钥）。
	timeoutPrefix := ""
	if env := mcpTimeoutEnv(req.MCPStartupTimeout); len(env) > 0 {
		timeoutPrefix = env[0] + " "
	}
	cmd := fmt.Sprintf(
		"%scd %s && %sclaude -p --verbose --input-format stream-json --output-format stream-json --include-partial-messages --replay-user-messages%s %s %s%s",
		sshSessionPrefix()+mcpSetup,
		shellQuote(req.ProjectPath),
		timeoutPrefix,
		mcpArg,
		permissionArgs,
		sessionArg,
		modelArg,
	)

	stdin, err := session.StdinPipe()
	if err != nil {
		session.Close()
		r.removeRemoteMCPFile(mcpPath)
		return nil, fmt.Errorf("SSH stdin pipe: %w", err)
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		session.Close()
		r.removeRemoteMCPFile(mcpPath)
		return nil, fmt.Errorf("SSH stdout pipe: %w", err)
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		session.Close()
		r.removeRemoteMCPFile(mcpPath)
		return nil, fmt.Errorf("SSH stderr pipe: %w", err)
	}
	cmd, stopCLI, err := ordinaryCLIRemoteScript(ctx, ordinaryCLIConfig(ctx), r, req.ProjectPath, cmd)
	if stopCLI != nil {
		session.setOrdinaryCLIStop(stopCLI)
	}
	if err != nil {
		session.Close()
		r.removeRemoteMCPFile(mcpPath)
		return nil, err
	}
	if err := session.Start(cmd); err != nil {
		session.Close()
		r.removeRemoteMCPFile(mcpPath)
		return nil, fmt.Errorf("启动远程 Claude 会话失败：%w", err)
	}

	sshSess := &sshAgentSession{
		session:                session,
		stdin:                  stdin,
		stdout:                 stdout,
		stderr:                 stderr,
		done:                   make(chan error, 1),
		processDone:            make(chan struct{}),
		turnIdleTimeout:        r.turnIdleTimeout,
		initialResponseTimeout: r.initialResponseTimeout,
		toolResultTimeout:      r.toolResultTimeout,
		mcpCleanup:             func() { r.removeRemoteMCPFile(mcpPath) },
	}

	go func() {
		// Read stdout in a loop, dispatching events to the current turn's sink.
		err := sshSess.readOutputLoop()
		waitErr := session.Wait()
		// 远端进程已结束：trap EXIT 正常时已删配置，SIGKILL 时靠这里兜底。
		// 异步执行：SSH 连接已断时 rm 最多等 5s，不能拖住会话完成事件。
		go sshSess.cleanupMCP()
		if err == nil && waitErr != nil {
			// 两件事一起管：
			//  · "失败"两字是承重的：waitErr 是 Go 的进程状态描述（英文，如
			//    "Process exited with status 137 from signal KILL"），句子里有残留英文
			//    就过不了 localizedErrorText 的直通判据，用户会看到一句"请查看任务日志后重试。
			//    ：远程 Claude 会话退出：Process exited…"——既指不到原因又建议重试。
			//  · 走**有界摘要**（与一次性路径同一条理由）：Waitmsg.String() 除了进程状态
			//    还会拼上远端 sshd 给的 ". Reason was: <任意文本>"，长度与内容都由远端决定。
			//    这里不再包 %w：这条链上没有消费 *ssh.ExitError 身份的地方（断言它的两处
			//    —— ssh_project_runner 与 terminal —— 断的都是它们自己 session.Wait() 的
			//    返回值），而用户可见的那半句换成摘要后与一次性路径同形。
			err = fmt.Errorf("远程 Claude 会话运行失败：%s", sshExitSummary(waitErr))
		}
		sshSess.finish(err)
		close(sshSess.processDone)
		sshSess.done <- err
		close(sshSess.done)
	}()
	go func() {
		sshSess.readStderrLoop()
	}()

	return sshSess, nil
}

func sshClaudeModelArgs(model, effort string) string {
	args := ""
	if model != "" {
		args = " --model " + shellQuote(model)
	}
	if effort != "" {
		args += " --effort " + shellQuote(effort)
	}
	return args
}

func sshClaudePermissionArgs(permissionMode, approvalHookCmd string, autoApproveTools []string) string {
	if permissionMode == "full_control" {
		return "--dangerously-skip-permissions --permission-mode bypassPermissions"
	}
	if isReadOnlyClaudeRequest(permissionMode) {
		return "--permission-mode plan"
	}
	return fmt.Sprintf("--permission-mode acceptEdits --settings %s",
		shellQuote(mcpApprovalHooksSettingsJSON(approvalHookCmd, autoApproveTools)))
}

// sshAgentSession implements AgentSession for a remote SSH Claude process.
type sshAgentSession struct {
	session                *workspaceSSHSession
	stdin                  io.WriteCloser
	stdout                 io.Reader
	stderr                 io.Reader
	mu                     sync.Mutex
	current                *claudeSessionTurn
	queued                 []*claudeSessionTurn
	pending                []claudeSessionEvent
	initSeen               bool
	stopped                bool
	done                   chan error
	processDone            chan struct{}
	turnIdleTimeout        time.Duration
	initialResponseTimeout time.Duration
	toolResultTimeout      time.Duration
	// mcpCleanup 删除远端 MCP 临时配置；Stop 的 SIGKILL 与正常退出都可能触发，
	// 由 cleanupMCP 保证只执行一次。
	mcpCleanup           func()
	lastTurnSink         AgentRunSink
	backgroundTasks      claudeBackgroundTaskMap
	pendingResult        *claudePendingResult
	backgroundGeneration uint64
	backgroundTimer      *time.Timer
	finishingTurn        bool // TurnFinished may still be saving the previous workspace snapshot.
}

func (s *sshAgentSession) Send(request AgentRunRequest, sink AgentRunSink) error {
	turn := &claudeSessionTurn{request: request, sink: sink}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errors.New("session is stopped")
	}
	if s.current != nil || s.finishingTurn {
		s.queued = append(s.queued, turn)
		s.mu.Unlock()
		return nil
	}
	s.current = turn
	err := s.startCurrentLocked(turn)
	s.mu.Unlock()
	if err != nil {
		s.abortFailedStart(turn, err)
		return err
	}
	return nil
}

func (s *sshAgentSession) Stop() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	s.clearBackgroundWaitLocked()
	s.stopTurnTimerLocked(s.current)
	session := s.session
	s.mu.Unlock()
	if session != nil {
		_ = session.Signal(ssh.SIGKILL)
	}
	// SIGKILL 不会执行远端 trap：这里主动删一次临时配置（cleanupMCP 保证幂等）。
	// 异步执行，避免 Stop 因一次失败的 SSH 往返阻塞最长 5 秒。
	go s.cleanupMCP()
}

// cleanupMCP 删除远端 MCP 临时配置；正常退出与 Stop 可能并发调用，只执行一次。
func (s *sshAgentSession) cleanupMCP() {
	s.mu.Lock()
	cleanup := s.mcpCleanup
	s.mcpCleanup = nil
	s.mu.Unlock()
	if cleanup != nil {
		cleanup()
	}
}

func (s *sshAgentSession) Done() <-chan error {
	return s.done
}

// readOutputLoop reads stream-json lines from stdout and dispatches events to
// the current turn's sink. It runs until the stdout pipe is closed.
func (s *sshAgentSession) readOutputLoop() error {
	scanner := bufio.NewScanner(s.stdout)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		line, media, err := sanitizeAgentOutput(scanner.Bytes())
		if err != nil {
			s.emit("stream.error", mustJSON(map[string]string{"error": errorText(err)}), false)
			continue
		}
		var envelope struct {
			Type            string `json:"type"`
			Subtype         string `json:"subtype"`
			ParentToolUseID string `json:"parent_tool_use_id"`
			Message         struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			s.emit("stream.error", mustJSON(map[string]string{"error": errorText(err)}), false)
			continue
		}
		s.noteStreamEvent(envelope.Type, envelope.Message.Content)
		if envelope.Type == "assistant" || envelope.Type == "user" || envelope.Type == "stream_event" {
			s.renewBackgroundWait()
		}
		// Partial-message envelopes arrive once per token. Consume them into
		// coalesced deltas rather than emitting one relay event per token.
		if envelope.Type == "stream_event" {
			handleClaudePartialMessage(line, s.turnSink())
			continue
		}
		backgroundTurn := s.prepareBackgroundTaskEvent(envelope.Type, envelope.Subtype, line)
		s.emit(envelope.Type, line, envelope.Type == "system" && envelope.Subtype == "init", media...)
		if backgroundTurn != nil {
			s.releaseTurnIfBackgroundTasksSettled(backgroundTurn)
		}
		if envelope.Type == "result" {
			s.finishTurnOrWaitForBackground(resultError(line))
			continue
		}
		if envelope.Type != "assistant" {
			continue
		}
		if len(envelope.Message.Content) == 0 {
			continue
		}
		parts := parseContentParts(envelope.Message.Content)
		for _, part := range parts {
			s.assistantText(part, envelope.ParentToolUseID)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read SSH stdout: %w", err)
	}
	return nil
}

func (s *sshAgentSession) readStderrLoop() {
	scanner := bufio.NewScanner(s.stderr)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		if text := strings.TrimSpace(scanner.Text()); text != "" {
			s.emit("stderr", mustJSON(map[string]string{"message": redactAgentOutputText(text)}), false)
		}
	}
}

func (s *sshAgentSession) startCurrentLocked(turn *claudeSessionTurn) error {
	pending := s.pending
	s.pending = nil
	s.lastTurnSink = turn.sink
	startTurn(turn, s.initSeen)
	for _, event := range pending {
		turn.sink.Event(event.typ, event.payload)
		// Replay the init handling that emit() defers when no turn is bound:
		// extract the CLI-assigned session_id so it persists even when the init
		// event arrived before Send() set the current turn.
		if event.typ == "system" {
			var env struct {
				Subtype   string `json:"subtype"`
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal(event.payload, &env) == nil && env.Subtype == "init" {
				if env.SessionID != "" {
					turn.sink.SessionIdentified(env.SessionID)
				}
				turn.sink.SessionInitialized()
			}
		}
	}
	payload, err := json.Marshal(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": agentContent(turn.request.Prompt, turn.request.Attachments)},
	})
	if err != nil {
		return fmt.Errorf("encode stream-json request: %w", err)
	}
	if _, err := s.stdin.Write(append(payload, '\n')); err != nil {
		return fmt.Errorf("write to SSH stdin: %w", err)
	}
	turn.waitPhase = claudeTurnWaitingInitialResponse
	turn.lastEvent = "user_prompt"
	turn.lastToolName = ""
	s.startTurnTimerLocked(turn)
	return nil
}

func (s *sshAgentSession) startTurnTimerLocked(turn *claudeSessionTurn) {
	s.stopTurnTimerLocked(turn)
	timeout := claudeTimeoutForPhase(turn.waitPhase, s.initialResponseTimeout, s.toolResultTimeout, s.turnIdleTimeout)
	turn.idleGeneration++
	generation := turn.idleGeneration
	turn.idleTimer = time.AfterFunc(timeout, func() {
		s.failStalledTurn(turn, generation)
	})
}

func (s *sshAgentSession) stopTurnTimerLocked(turn *claudeSessionTurn) {
	if turn == nil {
		return
	}
	turn.idleGeneration++
	if turn.idleTimer != nil {
		turn.idleTimer.Stop()
	}
	turn.idleTimer = nil
}

func (s *sshAgentSession) noteStreamEvent(eventType string, content json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil {
		return
	}
	turn := s.current
	switch eventType {
	case "assistant":
		turn.lastEvent = "assistant"
		if toolName := claudeToolUseName(content); toolName != "" {
			turn.waitPhase = claudeTurnWaitingForToolResult
			turn.lastEvent = "assistant.tool_use"
			turn.lastToolName = toolName
		} else {
			turn.waitPhase = claudeTurnWaitingForActivity
		}
	case "user":
		if claudeToolResult(content) {
			turn.waitPhase = claudeTurnWaitingAfterToolResult
			turn.lastEvent = "user.tool_result"
		}
	case "result":
		turn.lastEvent = "result"
		s.stopTurnTimerLocked(turn)
		return
	default:
		return
	}
	if s.pendingResult != nil {
		return
	}
	s.startTurnTimerLocked(turn)
}

func (s *sshAgentSession) emit(eventType string, payload json.RawMessage, initialized bool, media ...mediaOutput) {
	s.mu.Lock()
	if initialized {
		s.initSeen = true
	}
	sink := s.lastTurnSink
	if s.current != nil {
		sink = s.current.sink
	}
	if sink == nil {
		s.pending = append(s.pending, claudeSessionEvent{typ: eventType, payload: payload})
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	sink.Event(eventType, payload)
	mediaOutputs(media).emit(sink)
	if initialized {
		// The init event carries the CLI-assigned session_id. Persist it so a
		// later process restart resumes the exact session instead of falling
		// back to the CLI's implicit "most recent" heuristic.
		var init struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal(payload, &init) == nil && init.SessionID != "" {
			sink.SessionIdentified(init.SessionID)
		}
		sink.SessionInitialized()
	}
}

func (s *sshAgentSession) assistantText(content, parentToolUseID string) {
	s.mu.Lock()
	sink := s.lastTurnSink
	if s.current != nil {
		sink = s.current.sink
	}
	s.mu.Unlock()
	if sink != nil {
		sink.AssistantText(content, parentToolUseID)
	}
}

// turnSink returns the sink of the in-flight turn, or nil when no turn is
// active. A stream line can legitimately arrive between turns, so callers must
// tolerate nil; handleClaudePartialMessage treats it as "no sink" because the
// optional interfaces it looks for are simply not satisfied.
func (s *sshAgentSession) turnSink() AgentRunSink {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil {
		return nil
	}
	return s.current.sink
}

// prepareBackgroundTaskEvent 在可能阻塞的落库/广播之前采纳任务信息并续期，
// 但不收尾；调用方下发通知后，须按返回的回合检查是否可以释放。
func (session *sshAgentSession) prepareBackgroundTaskEvent(eventType, subtype string, payload json.RawMessage) *claudeSessionTurn {
	if eventType != "system" {
		return nil
	}
	session.mu.Lock()
	if session.current == nil || session.stopped {
		session.mu.Unlock()
		return nil
	}
	next, changed := updateClaudeBackgroundTasks(session.backgroundTasks, subtype, payload)
	if !changed {
		session.mu.Unlock()
		return nil
	}
	session.backgroundTasks = next
	current := session.current
	generation := session.renewBackgroundWaitLocked()
	session.mu.Unlock()
	if generation != 0 {
		session.armBackgroundWaitTimer(generation)
	}
	return current
}

// renewBackgroundWait 按空闲时限续期；任务持续报告进度时不能宣告完成。
func (session *sshAgentSession) renewBackgroundWait() {
	session.mu.Lock()
	generation := session.renewBackgroundWaitLocked()
	session.mu.Unlock()
	if generation != 0 {
		session.armBackgroundWaitTimer(generation)
	}
}

// 调用方须持锁；先使旧定时器失效，再解锁创建替代定时器。0 表示无需续期。
func (session *sshAgentSession) renewBackgroundWaitLocked() uint64 {
	if session.stopped || session.current == nil || session.pendingResult == nil {
		return 0
	}
	if session.backgroundTimer != nil {
		session.backgroundTimer.Stop()
	}
	session.backgroundGeneration++
	return session.backgroundGeneration
}

// finishTurnOrWaitForBackground 处理 result：还有后台任务在跑就先记下结果，
// 等它们收敛后再收尾（Claude Code 在 run_in_background 下正是这个顺序）。
func (session *sshAgentSession) finishTurnOrWaitForBackground(err error) {
	session.mu.Lock()
	if session.stopped {
		session.mu.Unlock()
		return
	}
	current := session.current
	if current == nil {
		session.mu.Unlock()
		return
	}
	if !session.backgroundTasks.hasActive() {
		session.mu.Unlock()
		session.finishTurnIfCurrent(current, err)
		return
	}
	session.pendingResult = &claudePendingResult{err: err}
	if session.backgroundTimer != nil {
		session.backgroundTimer.Stop()
	}
	session.backgroundGeneration++
	generation := session.backgroundGeneration
	session.stopTurnTimerLocked(session.current)
	session.mu.Unlock()
	session.armBackgroundWaitTimer(generation)
}

// releaseTurnIfBackgroundTasksSettled 在后台任务收敛后补上被推迟的回合终点。
func (session *sshAgentSession) releaseTurnIfBackgroundTasksSettled(expected *claudeSessionTurn) {
	session.mu.Lock()
	if session.pendingResult == nil || session.backgroundTasks.hasActive() || session.current == nil || session.current != expected {
		session.mu.Unlock()
		return
	}
	pending := session.pendingResult
	current := session.current
	session.clearBackgroundWaitLocked()
	session.mu.Unlock()
	session.finishTurnIfCurrent(current, pending.err)
}

// armBackgroundWaitTimer 给"等后台任务回报"上兜底：后台任务可能永远不回报
// （上游记录的完成记录丢失场景），到点就放弃等待、按主回合的结果正常收尾。
// 放弃之后迟到的事件仍会沿 lastTurnSink 落库，所以这里只失去"状态还亮着"，不丢内容。
//
// 空闲时限复用 AUTO_CLAUDE_TURN_IDLE_TIMEOUT，持续活动时由 renewBackgroundWait 续期。
func (session *sshAgentSession) armBackgroundWaitTimer(generation uint64) {
	timeout := session.turnIdleTimeout
	if timeout <= 0 {
		timeout = defaultClaudeTurnIdleTimeout
	}
	timer := time.AfterFunc(timeout, func() {
		session.mu.Lock()
		if session.stopped || session.backgroundGeneration != generation || session.pendingResult == nil {
			session.mu.Unlock()
			return
		}
		pending := session.pendingResult
		current := session.current
		session.clearBackgroundWaitLocked()
		session.mu.Unlock()
		session.finishTurnIfCurrent(current, pending.err)
	})
	// 挂上去必须在锁内：clearBackgroundWaitLocked 与 releaseTurnIfBackgroundTasksSettled
	// 都在锁内读写这个字段，锁外赋值构成数据竞争（`go test -race` 会当场报）。
	session.mu.Lock()
	if session.stopped || session.backgroundGeneration != generation {
		// 建计时器与挂上去之间会话已收尾或被重新武装：这一个立刻作废。
		session.mu.Unlock()
		timer.Stop()
		return
	}
	session.backgroundTimer = timer
	session.mu.Unlock()
}

// clearBackgroundWaitLocked 放弃等待后台任务，并让已挂起的等待定时器失效。
// 调用方须持有 session.mu。
func (session *sshAgentSession) clearBackgroundWaitLocked() {
	session.backgroundGeneration++
	session.pendingResult = nil
	// 跟踪表一并清掉：残留的任务会让**下一个回合**的 result 被幽灵任务再次推迟。
	session.backgroundTasks = nil
	if session.backgroundTimer != nil {
		session.backgroundTimer.Stop()
		session.backgroundTimer = nil
	}
}

func (s *sshAgentSession) finishCurrent(err error) {
	s.mu.Lock()
	current := s.current
	s.mu.Unlock()
	s.finishTurnIfCurrent(current, err)
}

func (s *sshAgentSession) finishTurnIfCurrent(expected *claudeSessionTurn, err error) {
	s.mu.Lock()
	current := s.current
	if current == nil || current != expected {
		s.mu.Unlock()
		return
	}
	s.clearBackgroundWaitLocked()
	s.stopTurnTimerLocked(current)
	s.current = nil
	s.finishingTurn = true
	s.mu.Unlock()
	finishTurn(current, err)
	s.mu.Lock()
	s.finishingTurn = false
	if s.stopped || len(s.queued) == 0 {
		s.mu.Unlock()
		return
	}
	next := s.queued[0]
	s.queued = s.queued[1:]
	s.current = next
	writeErr := s.startCurrentLocked(next)
	s.mu.Unlock()
	if writeErr != nil {
		s.finish(writeErr)
	}
}

func (s *sshAgentSession) finish(err error) {
	s.mu.Lock()
	s.stopped = true
	s.clearBackgroundWaitLocked()
	turns := make([]*claudeSessionTurn, 0, 1+len(s.queued))
	if s.current != nil {
		s.stopTurnTimerLocked(s.current)
		turns = append(turns, s.current)
	}
	turns = append(turns, s.queued...)
	s.current, s.queued = nil, nil
	s.mu.Unlock()
	for _, turn := range turns {
		finishTurn(turn, err)
	}
}

func (s *sshAgentSession) abortFailedStart(current *claudeSessionTurn, err error) {
	s.mu.Lock()
	if s.current == current {
		s.stopTurnTimerLocked(current)
		s.current = nil
	}
	s.stopped = true
	s.clearBackgroundWaitLocked()
	queued := s.queued
	s.queued = nil
	s.mu.Unlock()
	for _, turn := range queued {
		finishTurn(turn, err)
	}
	if s.session != nil {
		_ = s.session.Signal(ssh.SIGKILL)
	}
}

func (s *sshAgentSession) failStalledTurn(current *claudeSessionTurn, generation uint64) {
	s.mu.Lock()
	if s.stopped || s.current != current || current.idleGeneration != generation {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	s.clearBackgroundWaitLocked()
	current.idleGeneration++
	current.idleTimer = nil
	timeout := claudeTimeoutForPhase(current.waitPhase, s.initialResponseTimeout, s.toolResultTimeout, s.turnIdleTimeout)
	stallErr := &claudeTurnStallError{phase: current.waitPhase, lastEvent: current.lastEvent, toolName: current.lastToolName, timeout: timeout}
	queued := s.queued
	s.current = nil
	s.queued = nil
	session := s.session
	s.mu.Unlock()

	finishTurn(current, stallErr)
	for _, turn := range queued {
		finishTurn(turn, &claudeQueuedTurnCancelledError{cause: stallErr})
	}
	if session != nil {
		_ = session.Signal(ssh.SIGKILL)
	}
}

// readClaudeJSONLines reads stream-json lines from an io.Reader and dispatches
// them through an AgentRunSink. Used for one-shot (non-persistent) SSH runs.
func readClaudeJSONLines(reader io.Reader, sink AgentRunSink) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		line, media, err := sanitizeAgentOutput(scanner.Bytes())
		if err != nil {
			sink.Event("stream.error", mustJSON(map[string]string{"error": errorText(err)}))
			continue
		}
		var envelope struct {
			Type            string `json:"type"`
			Subtype         string `json:"subtype"`
			ParentToolUseID string `json:"parent_tool_use_id"`
			Message         struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			sink.Event("stream.error", mustJSON(map[string]string{"error": errorText(err)}))
			continue
		}
		// Partial-message envelopes arrive once per token. Consume them into
		// coalesced deltas instead of persisting and relaying one relay event
		// per token.
		if envelope.Type == "stream_event" {
			handleClaudePartialMessage(line, sink)
			continue
		}
		sink.Event(envelope.Type, line)
		media.emit(sink)
		if envelope.Type == "result" {
			if text := claudeStructuredOutputText(line); text != "" {
				sink.AssistantText(text, envelope.ParentToolUseID)
			}
		}
		if envelope.Type == "system" && envelope.Subtype == "init" {
			var init struct {
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal(line, &init) == nil && init.SessionID != "" {
				sink.SessionIdentified(init.SessionID)
			}
			sink.SessionInitialized()
		}
		if envelope.Type != "assistant" {
			continue
		}
		if len(envelope.Message.Content) == 0 {
			continue
		}
		parts := parseContentParts(envelope.Message.Content)
		for _, part := range parts {
			sink.AssistantText(part, envelope.ParentToolUseID)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read SSH stdout: %w", err)
	}
	return nil
}

// readStderrLines reads lines from stderr, emits them as stream.error events, and
// accumulates a bounded tail into capture so a failed one-shot run can report why
// (capture 为 nil 时只发事件，行为与改动前一致)。
func readStderrLines(reader io.Reader, sink AgentRunSink, capture *stderrCapture) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		text := strings.TrimSpace(scanner.Text())
		if text == "" {
			continue
		}
		if capture != nil {
			capture.append(text)
		}
		if sink != nil {
			sink.Event("stderr", mustJSON(map[string]string{"message": redactAgentOutputText(text)}))
		}
	}
}
