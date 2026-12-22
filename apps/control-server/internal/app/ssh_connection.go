package app

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

// SSHConnection represents an SSH connection configuration stored in the database.
type SSHConnection struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	User           string `json:"user"`
	PrivateKeyPath string `json:"-"`
	// PrivateKeyPaths 按顺序记录所有可用候选私钥（SSH Profile 可能解析出多个
	// IdentityFile）。PrivateKeyPath 是其中的主键（第一个），用于旧数据与回显。
	PrivateKeyPaths []string   `json:"-"`
	Password        string     `json:"-"`
	KnownHosts      string     `json:"-"`
	RootPath        string     `json:"rootPath"`
	Status          string     `json:"status"` // unknown / connected / disconnected / error
	LastSeen        *time.Time `json:"lastSeen"`
	ErrorMsg        string     `json:"errorMsg"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

const sshPasswordCipherPrefix = "enc:v1:"

func (s *Server) encryptSSHPassword(password string) (string, error) {
	if password == "" {
		return "", nil
	}
	if s.profileSecrets == nil {
		return "", errors.New("SSH password encryption is unavailable")
	}
	ciphertext, err := s.profileSecrets.encrypt([]byte(password))
	if err != nil {
		return "", err
	}
	return sshPasswordCipherPrefix + ciphertext, nil
}

func (s *Server) decryptSSHPassword(password string) (string, error) {
	if password == "" {
		return "", nil
	}
	if !strings.HasPrefix(password, sshPasswordCipherPrefix) {
		// Existing installations stored this field as plaintext. It is migrated at
		// startup, but accepting it here keeps an interrupted upgrade recoverable.
		return password, nil
	}
	if s.profileSecrets == nil {
		return "", errors.New("SSH password decryption is unavailable")
	}
	plaintext, err := s.profileSecrets.decrypt(strings.TrimPrefix(password, sshPasswordCipherPrefix))
	if err != nil {
		return "", errors.New("SSH password could not be decrypted")
	}
	return plaintext, nil
}

// joinKeyPaths / splitKeyPaths 用换行分隔持久化候选私钥列表。文件系统路径在
// 各平台都不允许包含换行符，因此无需转义。
func joinKeyPaths(paths []string) string {
	return strings.Join(paths, "\n")
}

func splitKeyPaths(s string) []string {
	parts := strings.Split(s, "\n")
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// sanitizedSSHConnection returns a copy safe to expose via the API. The private
// key path (a filesystem location, not key material) is exposed so edits can
// re-preflight without re-entering it; the password and known_hosts remain
// redacted.
func sanitizedSSHConnection(c SSHConnection) map[string]any {
	authMethod := "key"
	if c.Password != "" {
		authMethod = "password"
	}
	return map[string]any{
		"id":             c.ID,
		"name":           c.Name,
		"host":           c.Host,
		"port":           c.Port,
		"user":           c.User,
		"authMethod":     authMethod,
		"privateKeyPath": c.PrivateKeyPath,
		"rootPath":       c.RootPath,
		"status":         c.Status,
		"lastSeen":       c.LastSeen,
		"errorMsg":       c.ErrorMsg,
		"createdAt":      c.CreatedAt,
	}
}

// registerSSHRoutes adds SSH connection management endpoints to the router.
func (s *Server) registerSSHRoutes(r chi.Router) {
	r.Get("/api/ssh-profiles", s.listSSHProfiles)
	r.Get("/api/ssh-profiles/{profileName}", s.getSSHProfile)
	r.Post("/api/ssh-connections/preflight", s.preflightSSHConnection)
	r.Get("/api/ssh-connections", s.listSSHConnections)
	r.Post("/api/ssh-connections", s.createSSHConnection)
	r.Get("/api/ssh-connections/{connectionID}", s.getSSHConnection)
	r.Put("/api/ssh-connections/{connectionID}", s.updateSSHConnection)
	r.Delete("/api/ssh-connections/{connectionID}", s.deleteSSHConnection)
	r.Post("/api/ssh-connections/{connectionID}/test", s.testSSHConnection)
	r.Post("/api/ssh-connections/{connectionID}/connect", s.connectSSHConnection)
	r.Post("/api/ssh-connections/{connectionID}/disconnect", s.disconnectSSHConnection)
}

// migrateSSHConnections creates the ssh_connections table.
func (s *Server) migrateSSHConnections(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `create table if not exists ssh_connections (
		id              text primary key,
		name            text not null,
		host            text not null,
		port            integer not null default 22,
		user            text not null,
		private_key_path text not null,
		private_key_paths text not null default '',
		known_hosts     text not null default '',
		root_path       text not null default '/',
		status          text not null default 'unknown',
		last_seen       datetime,
		error_msg       text not null default '',
		created_at      datetime not null,
		updated_at      datetime not null,
		password        text not null default ''
	)`)
	if err != nil {
		return fmt.Errorf("migrate ssh_connections: %w", err)
	}
	// Add password column for existing databases that don't have it yet.
	_, _ = s.db.ExecContext(ctx, `alter table ssh_connections add column password text not null default ''`)
	// Add candidate private key list column for existing databases.
	_, _ = s.db.ExecContext(ctx, `alter table ssh_connections add column private_key_paths text not null default ''`)
	return s.migrateSSHConnectionPasswords(ctx)
}

func (s *Server) migrateSSHConnectionPasswords(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `select id,password from ssh_connections where password<>''`)
	if err != nil {
		return fmt.Errorf("read SSH passwords for migration: %w", err)
	}
	type passwordRow struct{ id, password string }
	var passwords []passwordRow
	for rows.Next() {
		var row passwordRow
		if err := rows.Scan(&row.id, &row.password); err != nil {
			rows.Close()
			return fmt.Errorf("read SSH password for migration: %w", err)
		}
		if !strings.HasPrefix(row.password, sshPasswordCipherPrefix) {
			passwords = append(passwords, row)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate SSH passwords for migration: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close SSH password migration rows: %w", err)
	}
	for _, row := range passwords {
		ciphertext, err := s.encryptSSHPassword(row.password)
		if err != nil {
			return fmt.Errorf("encrypt SSH password for %s: %w", row.id, err)
		}
		if _, err := s.db.ExecContext(ctx, `update ssh_connections set password=? where id=? and password=?`, ciphertext, row.id, row.password); err != nil {
			return fmt.Errorf("migrate SSH password for %s: %w", row.id, err)
		}
	}
	return nil
}

func listSSHProfilesFromFile(configPath string) ([]string, error) {
	seen := map[string]bool{}
	if err := collectSSHProfiles(configPath, seen, map[string]bool{}); err != nil {
		return nil, err
	}
	profiles := make([]string, 0, len(seen))
	for name := range seen {
		profiles = append(profiles, name)
	}
	sort.Strings(profiles)
	return profiles, nil
}

func collectSSHProfiles(configPath string, seen, visited map[string]bool) error {
	if visited[configPath] {
		return nil
	}
	visited[configPath] = true
	file, err := os.Open(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(strings.SplitN(scanner.Text(), "#", 2)[0])
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if strings.EqualFold(fields[0], "Include") {
			for _, pattern := range fields[1:] {
				if strings.HasPrefix(pattern, "~/") {
					if home, err := os.UserHomeDir(); err == nil {
						pattern = filepath.Join(home, strings.TrimPrefix(pattern, "~/"))
					}
				}
				if !filepath.IsAbs(pattern) {
					pattern = filepath.Join(filepath.Dir(configPath), pattern)
				}
				matches, _ := filepath.Glob(pattern)
				for _, match := range matches {
					if err := collectSSHProfiles(match, seen, visited); err != nil {
						return err
					}
				}
			}
			continue
		}
		if !strings.EqualFold(fields[0], "Host") {
			continue
		}
		for _, name := range fields[1:] {
			if !strings.ContainsAny(name, "*!?") {
				seen[name] = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return scanner.Err()
}

type sshProfile struct {
	Host           string `json:"host"`
	Port           int    `json:"port"`
	User           string `json:"user"`
	PrivateKeyPath string `json:"privateKeyPath"`
	// IdentityFiles 记录所有实际存在的候选私钥，按 ssh -G 输出顺序排列，
	// 与 OpenSSH CLI 依次尝试每个 identity 的行为保持一致。
	IdentityFiles []string `json:"-"`
}

var getSSHConfigOutput = func(name string) ([]byte, error) {
	cmd := exec.Command("ssh", "-G", name)
	configureProcessGroup(cmd)
	return cmd.Output()
}

func resolveSSHProfile(name string) (sshProfile, error) {
	if name == "" || strings.ContainsAny(name, " \t\n\r;|&$`\\\"") {
		return sshProfile{}, errors.New("SSH Profile 名称无效")
	}
	output, err := getSSHConfigOutput(name)
	if err != nil {
		return sshProfile{}, fmt.Errorf("读取 SSH Profile %q 失败：%w", name, err)
	}
	profile := sshProfile{Port: 22}
	identityFiles := []string{}
	scanner := bufio.NewScanner(strings.NewReader(string(output)))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		value := strings.Join(fields[1:], " ")
		switch strings.ToLower(fields[0]) {
		case "hostname":
			profile.Host = value
		case "user":
			profile.User = value
		case "port":
			if port, err := strconv.Atoi(value); err == nil {
				profile.Port = port
			}
		case "identityfile":
			identityFiles = append(identityFiles, value)
		case "proxyjump":
			if value != "none" {
				return sshProfile{}, errors.New("该 SSH Profile 使用了 ProxyJump；当前直连模式暂不支持跳板机")
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return sshProfile{}, fmt.Errorf("读取 SSH Profile %q 失败：%w", name, err)
	}
	for _, keyPath := range identityFiles {
		if strings.HasPrefix(keyPath, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				keyPath = filepath.Join(home, strings.TrimPrefix(keyPath, "~/"))
			}
		}
		if info, err := os.Stat(keyPath); err == nil && !info.IsDir() {
			if profile.PrivateKeyPath == "" {
				profile.PrivateKeyPath = keyPath
			}
			profile.IdentityFiles = append(profile.IdentityFiles, keyPath)
		}
	}
	if profile.Host == "" || profile.User == "" {
		return sshProfile{}, fmt.Errorf("SSH Profile %q 未解析出可用的主机或用户名", name)
	}
	return profile, nil
}

func (s *Server) listSSHProfiles(w http.ResponseWriter, r *http.Request) {
	home, err := os.UserHomeDir()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	profiles, err := listSSHProfilesFromFile(filepath.Join(home, ".ssh", "config"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("读取 SSH 配置失败：%w", err))
		return
	}
	writeJSON(w, http.StatusOK, profiles)
}

func (s *Server) getSSHProfile(w http.ResponseWriter, r *http.Request) {
	profile, err := resolveSSHProfile(chi.URLParam(r, "profileName"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, profile)
}

// preflightSSHConnection verifies the selected profile or manual settings
// before they are persisted. The returned host key must be confirmed on save.
// When connectionId is supplied (edit mode), stored secrets are reused so the
// preflight can actually connect without re-entering the password or key path,
// and a stored host key is enforced as a strict pin while host/port stay the
// same — a changed key is reported separately (hostKeyChanged) so the user can
// re-verify both fingerprints before re-pinning on save.
func (s *Server) preflightSSHConnection(w http.ResponseWriter, r *http.Request) {
	var input sshConnectionInput
	if !decode(w, r, &input) {
		return
	}
	var existing *SSHConnection
	if strings.TrimSpace(input.ConnectionID) != "" {
		input.Update = true
		if current, err := s.loadSSHConnection(r.Context(), strings.TrimSpace(input.ConnectionID)); err == nil {
			existing = current
			// 凭据不回显到前端，编辑预检时沿用已保存的密码/私钥路径，使预检能真正连上远端。
			// 仅补全当前认证方式对应的凭据，切换认证方式时不携带旧凭据，避免 newSSHClient
			// 因残留密码而误用密码认证。
			if input.AuthMethod == "password" {
				if strings.TrimSpace(input.Password) == "" {
					input.Password = existing.Password
				}
				input.PrivateKeyPath = ""
				input.PrivateKeyPaths = nil
			} else {
				input.Password = ""
				if strings.TrimSpace(input.PrivateKeyPath) == "" {
					input.PrivateKeyPath = existing.PrivateKeyPath
				}
				// 主私钥未变（编辑表单总回填主钥匙路径）时，连同候选列表一起沿用，
				// 避免编辑一次就丢掉多钥匙候选、退回单钥匙。
				if strings.TrimSpace(input.PrivateKeyPath) == existing.PrivateKeyPath {
					input.PrivateKeyPaths = append([]string(nil), existing.PrivateKeyPaths...)
				}
			}
		}
	}
	if err := input.resolve(); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// 编辑时若目标没变（host/port 与已保存连接一致），把已保存的主机指纹当作严格
	// pin 校验：否则一次普通编辑会以 TOFU 接受任何主机键，并在保存时覆盖 known_hosts，
	// 用户即使勾了「已核对」也没有旧值可比对。目标变了就是另一台机器，旧 pin 不适用。
	// resolve 可能用 SSH Profile 覆盖 host/port，所以判断必须放在它之后。
	var pinnedHostKey, savedFingerprint string
	if existing != nil && existing.KnownHosts != "" && strings.EqualFold(strings.TrimSpace(existing.Host), strings.TrimSpace(input.Host)) && existing.Port == input.Port {
		if _, err := parsePinnedHostKey(existing.KnownHosts); err == nil {
			pinnedHostKey = existing.KnownHosts
			savedFingerprint = hostKeyFingerprint(pinnedHostKey)
			input.HostKey = pinnedHostKey
		}
	}
	connection := input.connection()
	client, err := newSSHClient(connection, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	defer client.close()
	checks := map[string]bool{"ssh": false, "sftp": false, "claude": false, "approvalTunnel": false}
	if _, err := client.execCommand(r.Context(), "echo ok"); err != nil {
		// 已 pin 的连接握手失败时，先看是不是主机指纹变了：这需要用户重新核对后
		// 显式确认，不能混在普通连接错误里（否则用户只知道连不上，不知道原因）。
		if pinnedHostKey != "" {
			if saved, changed := pinnedHostKeyMismatch(pinnedHostKey, client.lastHostKey); changed {
				writeJSON(w, http.StatusOK, map[string]any{
					"ok": false, "checks": checks,
					"hostKey": client.lastHostKey, "fingerprint": hostKeyFingerprint(client.lastHostKey),
					"savedFingerprint": saved, "hostKeyChanged": true,
					"error": "远端主机指纹与已保存的不一致，请先核对主机真实性再决定是否重新固定。",
				})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "checks": checks, "error": errorText(err)})
		return
	}
	checks["ssh"] = true
	if _, err := client.readDir(r.Context(), connection.RootPath); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "checks": checks, "hostKey": client.lastHostKey, "fingerprint": hostKeyFingerprint(client.lastHostKey), "error": "无法读取 SSH 根目录，请检查目录路径和访问权限后重试。"})
		return
	}
	checks["sftp"] = true
	// 前置平台托管的目录：平台在远端装的那份 Claude 不在非交互 shell 的 PATH 上，
	// 不前置就会把"装好了"说成"远端没有 claude"（与 sshRemoteCommand 同一条理由）。
	if output, err := client.execCommand(r.Context(), sshRemoteCommand("command -v claude && claude --version")); err == nil && strings.TrimSpace(string(output)) != "" {
		checks["claude"] = true
	}
	if _, err := client.startApprovalTunnel(r.Context(), s.config.ControlURL); err == nil {
		checks["approvalTunnel"] = true
	} else {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "checks": checks, "hostKey": client.lastHostKey, "fingerprint": hostKeyFingerprint(client.lastHostKey), "error": errorText(err)})
		return
	}
	errorText := ""
	if !checks["claude"] {
		errorText = "远端未检测到可用的 Claude Code"
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "claudeReady": checks["claude"], "checks": checks, "hostKey": client.lastHostKey, "fingerprint": hostKeyFingerprint(client.lastHostKey), "savedFingerprint": savedFingerprint, "resolved": map[string]any{"host": connection.Host, "port": connection.Port, "user": connection.User, "privateKeyPath": connection.PrivateKeyPath}, "error": errorText})
}

func hostKeyFingerprint(rawKey string) string {
	key, err := parsePinnedHostKey(rawKey)
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(key)
}

// pinnedHostKeyMismatch 判断本次握手呈现的主机公钥是否与已保存的 pin 不同。
// 返回已保存指纹（供界面并排展示）与比较结果；呈现的键为空或无法解析时视为
// "无法判断"，交给调用方按普通连接错误处理（例如握手前就被拒绝）。
func pinnedHostKeyMismatch(pinnedRaw, presentedRaw string) (string, bool) {
	pinned, err := parsePinnedHostKey(pinnedRaw)
	if err != nil {
		return "", false
	}
	saved := ssh.FingerprintSHA256(pinned)
	presented, err := parsePinnedHostKey(presentedRaw)
	if err != nil {
		return saved, false
	}
	return saved, !bytes.Equal(pinned.Marshal(), presented.Marshal())
}

func (s *Server) listSSHConnections(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.QueryContext(r.Context(), `select id,name,host,port,user,private_key_path,private_key_paths,known_hosts,root_path,status,last_seen,error_msg,created_at,updated_at,password from ssh_connections order by created_at desc`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var c SSHConnection
		var keyPaths string
		if err := rows.Scan(&c.ID, &c.Name, &c.Host, &c.Port, &c.User, &c.PrivateKeyPath, &keyPaths, &c.KnownHosts, &c.RootPath, &c.Status, &c.LastSeen, &c.ErrorMsg, &c.CreatedAt, &c.UpdatedAt, &c.Password); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		c.PrivateKeyPaths = splitKeyPaths(keyPaths)
		items = append(items, sanitizedSSHConnection(c))
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) getSSHConnection(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "connectionID")
	var c SSHConnection
	var keyPaths string
	err := s.db.QueryRowContext(r.Context(), `select id,name,host,port,user,private_key_path,private_key_paths,known_hosts,root_path,status,last_seen,error_msg,created_at,updated_at, password from ssh_connections where id=?`, id).
		Scan(&c.ID, &c.Name, &c.Host, &c.Port, &c.User, &c.PrivateKeyPath, &keyPaths, &c.KnownHosts, &c.RootPath, &c.Status, &c.LastSeen, &c.ErrorMsg, &c.CreatedAt, &c.UpdatedAt, &c.Password)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, errors.New("SSH connection not found"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	c.PrivateKeyPaths = splitKeyPaths(keyPaths)
	writeJSON(w, http.StatusOK, sanitizedSSHConnection(c))
}

type sshConnectionInput struct {
	Name            string   `json:"name"`
	Host            string   `json:"host"`
	Port            int      `json:"port"`
	User            string   `json:"user"`
	PrivateKeyPath  string   `json:"privateKeyPath"`
	PrivateKeyPaths []string `json:"-"`
	AuthMethod      string   `json:"authMethod"`
	Password        string   `json:"password"`
	RootPath        string   `json:"rootPath"`
	ProfileName     string   `json:"profileName"`
	HostKey         string   `json:"hostKey"`
	Connect         bool     `json:"connect"`
	ConnectionID    string   `json:"connectionId"`
	Update          bool     `json:"-"`
}

func (input *sshConnectionInput) resolve() error {
	if strings.TrimSpace(input.ProfileName) != "" {
		profile, err := resolveSSHProfile(strings.TrimSpace(input.ProfileName))
		if err != nil {
			return err
		}
		input.Host, input.Port, input.User, input.PrivateKeyPath = profile.Host, profile.Port, profile.User, profile.PrivateKeyPath
		input.PrivateKeyPaths = append([]string(nil), profile.IdentityFiles...)
	}
	if strings.TrimSpace(input.Name) == "" || strings.TrimSpace(input.Host) == "" || strings.TrimSpace(input.User) == "" {
		return errors.New("name, host, and user are required")
	}
	if input.AuthMethod == "password" {
		if strings.TrimSpace(input.Password) == "" {
			// During an edit the existing password is preserved when the user does
			// not supply a new one — see updateSSHConnection.
			if !input.Update {
				return errors.New("请输入密码")
			}
		}
	} else {
		if strings.TrimSpace(input.PrivateKeyPath) == "" && os.Getenv("SSH_AUTH_SOCK") == "" {
			if !input.Update {
				return errors.New("请指定私钥路径，或启动并配置 SSH Agent")
			}
		}
	}
	if input.Port <= 0 || input.Port > 65535 {
		input.Port = 22
	}
	if strings.TrimSpace(input.RootPath) == "" {
		return errors.New("请设置远端项目根路径")
	}
	return nil
}

func (input sshConnectionInput) connection() SSHConnection {
	return SSHConnection{
		ID:              uuid.NewString(),
		Name:            strings.TrimSpace(input.Name),
		Host:            strings.TrimSpace(input.Host),
		Port:            input.Port,
		User:            strings.TrimSpace(input.User),
		PrivateKeyPath:  strings.TrimSpace(input.PrivateKeyPath),
		PrivateKeyPaths: append([]string(nil), input.PrivateKeyPaths...),
		Password:        strings.TrimSpace(input.Password),
		KnownHosts:      strings.TrimSpace(input.HostKey),
		RootPath:        strings.TrimSpace(input.RootPath),
		Status:          "unknown",
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}
}

func (s *Server) createSSHConnection(w http.ResponseWriter, r *http.Request) {
	var input sshConnectionInput
	if !decode(w, r, &input) {
		return
	}
	if err := input.resolve(); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if _, err := parsePinnedHostKey(input.HostKey); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("请先完成预检并确认远端主机指纹"))
		return
	}
	c := input.connection()
	s.saveSSHConnection(w, r, &c, input.Connect)
}

// updateSSHConnection edits an existing SSH connection. Identity and creation
// time are preserved; a blank password/private key (kept secret from the API)
// is carried over from the stored row so editing other fields does not erase
// the saved credentials.
func (s *Server) updateSSHConnection(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "connectionID")
	// Replacing the underlying SSH client tears down remote sessions, so editing
	// a connected runner must be serialized against run admission and deletion.
	// The lock is held across load+save so a concurrent delete cannot revive the
	// row via the upsert below (TOCTOU).
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	existing, err := s.loadSSHConnection(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("SSH connection not found"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var input sshConnectionInput
	if !decode(w, r, &input) {
		return
	}
	input.Update = true
	if err := input.resolve(); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if _, err := parsePinnedHostKey(input.HostKey); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("请先完成预检并确认远端主机指纹"))
		return
	}
	c := input.connection()
	c.ID = existing.ID
	c.CreatedAt = existing.CreatedAt
	// 沿用原有凭据：预检/编辑表单不回显已保存的密码或私钥，留空即表示保持原值。
	// 切换认证方式时，清除不再使用的那一侧凭据，避免残留旧的密码或私钥。
	if input.AuthMethod == "password" {
		if strings.TrimSpace(input.Password) == "" {
			c.Password = existing.Password
		}
		c.PrivateKeyPath = ""
		c.PrivateKeyPaths = nil
	} else {
		c.Password = ""
		if c.PrivateKeyPath == "" {
			c.PrivateKeyPath = existing.PrivateKeyPath
		}
		// 主私钥未变时连同候选列表一起沿用（见 preflight 的同样处理）。
		if c.PrivateKeyPath == existing.PrivateKeyPath {
			c.PrivateKeyPaths = append([]string(nil), existing.PrivateKeyPaths...)
		}
	}
	knownHosts := strings.TrimSpace(input.HostKey)
	if knownHosts == "" {
		knownHosts = existing.KnownHosts
	}
	c.KnownHosts = knownHosts

	if err := s.ensureSSHRunnerInactive(r.Context(), "ssh-"+c.ID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	s.saveSSHConnection(w, r, &c, input.Connect)
}

// saveSSHConnection persists (inserts or updates) a connection and optionally
// connects it, writing the shared success/error handling. The connection struct
// must already carry its final ID and secrets.
func (s *Server) saveSSHConnection(w http.ResponseWriter, r *http.Request, c *SSHConnection, connect bool) {
	storedPassword, err := s.encryptSSHPassword(c.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("encrypt SSH password: %w", err))
		return
	}
	_, err = s.db.ExecContext(r.Context(), `
		insert into ssh_connections (id,name,host,port,user,private_key_path,private_key_paths,known_hosts,root_path,status,error_msg,created_at,updated_at,password)
		values (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		on conflict(id) do update set
			name=excluded.name, host=excluded.host, port=excluded.port, user=excluded.user,
			private_key_path=excluded.private_key_path, private_key_paths=excluded.private_key_paths,
			known_hosts=excluded.known_hosts,
			root_path=excluded.root_path, updated_at=excluded.updated_at, password=excluded.password`,
		c.ID, c.Name, c.Host, c.Port, c.User, c.PrivateKeyPath, joinKeyPaths(c.PrivateKeyPaths), c.KnownHosts, c.RootPath, c.Status, c.ErrorMsg, c.CreatedAt, c.UpdatedAt, storedPassword)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("save ssh connection: %w", err))
		return
	}

	if connect {
		if err := s.tryConnectAndRegister(r.Context(), c); err != nil {
			// tryConnectAndRegister already wrote the correct status: "error" when no
			// prior runner survived, or left "connected" untouched when the old runner
			// is still alive. Reload that authoritative status instead of overwriting
			// it here — clobbering would mislabel a still-connected runner as errored.
			var status, errorMsg string
			if rowErr := s.db.QueryRowContext(r.Context(), `select status,error_msg from ssh_connections where id=?`, c.ID).Scan(&status, &errorMsg); rowErr == nil {
				c.Status = status
				c.ErrorMsg = errorMsg
			}
		}
	}
	writeJSON(w, http.StatusOK, sanitizedSSHConnection(*c))
}

func (s *Server) deleteSSHConnection(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "connectionID")
	if id == "" {
		writeError(w, http.StatusBadRequest, errors.New("connection ID is required"))
		return
	}
	// Serialize deletion with remote project creation. projects.runner is not a
	// foreign key, so the count-and-delete check must share creation's lifecycle
	// lock to avoid persisting a project that points at an unregistered runner.
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	s.sshMu.Lock()
	defer s.sshMu.Unlock()
	runnerID := "ssh-" + id
	var projCount int
	if err := s.db.QueryRowContext(r.Context(), `select count(*) from projects where coalesce(nullif(runner_id,''),runner)=?`, runnerID).Scan(&projCount); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if projCount > 0 {
		writeError(w, http.StatusConflict, fmt.Errorf("此连接下有 %d 个项目，请先删除关联项目后再删除连接", projCount))
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `delete from ssh_connections where id=?`, id); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// The database row is gone, so no new Runner can be registered for it.
	// Only tear down terminals once deletion actually succeeded — a rejected
	// delete (associated projects, DB error) must leave open sessions untouched.
	if s.terminals != nil {
		s.terminals.closeRunner(runnerID)
	}
	if oldRunner, ok := s.runnerRegistry.get(runnerID); ok {
		if oldSSH, ok := oldRunner.(*sshRunner); ok {
			_ = oldSSH.client.close()
		}
	}
	s.runnerRegistry.unregister(runnerID)
	s.invalidateAgentReadings(runnerID)
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

func (s *Server) testSSHConnection(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "connectionID")
	c, err := s.loadSSHConnection(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("SSH connection not found"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	runner, _, err := s.prepareSSHRunner(r.Context(), *c)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": errorText(err)})
		return
	}
	_ = runner.client.close()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hostname": c.Host})
}

func (s *Server) connectSSHConnection(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "connectionID")
	c, err := s.loadSSHConnection(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("SSH connection not found"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// Keep runner replacement mutually exclusive with run admission. Replacing
	// an SSH client tears down its remote sessions, so it must never happen
	// while this runner owns a queued or running task.
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	if err := s.ensureSSHRunnerInactive(r.Context(), "ssh-"+c.ID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	if err := s.tryConnectAndRegister(r.Context(), c); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("连接失败：%w", err))
		return
	}
	writeJSON(w, http.StatusOK, sanitizedSSHConnection(*c))
}

func (s *Server) disconnectSSHConnection(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "connectionID")
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	c, err := s.loadSSHConnection(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, errors.New("SSH connection not found"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	runnerID := "ssh-" + c.ID
	if err := s.ensureSSHRunnerInactive(r.Context(), runnerID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	s.sshMu.Lock()
	defer s.sshMu.Unlock()
	c.Status = "disconnected"
	c.UpdatedAt = time.Now().UTC()
	if _, err := s.db.ExecContext(r.Context(), `update ssh_connections set status=?,error_msg='',updated_at=? where id=?`, c.Status, c.UpdatedAt, c.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// Only tear down live sessions once the disconnect is actually persisted; a
	// rejected disconnect must leave open sessions and the runner untouched.
	if oldRunner, ok := s.runnerRegistry.get(runnerID); ok {
		if oldSSH, ok := oldRunner.(*sshRunner); ok {
			_ = oldSSH.client.close()
		}
	}
	if s.terminals != nil {
		s.terminals.closeRunner(runnerID)
	}
	s.runnerRegistry.unregister(runnerID)
	// 连接断了，那台机器上的读数从这一刻起就是过期的（下次连上可能是另一台了）。
	s.invalidateAgentReadings(runnerID)
	writeJSON(w, http.StatusOK, sanitizedSSHConnection(*c))
}

func (s *Server) ensureSSHRunnerInactive(ctx context.Context, runnerID string) error {
	var active bool
	if err := s.db.QueryRowContext(ctx, `select exists(select 1 from runs where agent_runtime_id=? and status in ('queued','running'))`, runnerID).Scan(&active); err != nil {
		return err
	}
	if active {
		return errors.New("该 SSH Runner 存在活动任务；请先停止或等待任务完成")
	}
	return nil
}

// loadSSHConnection reads a single SSH connection from the database.
func (s *Server) loadSSHConnection(ctx context.Context, id string) (*SSHConnection, error) {
	var c SSHConnection
	var keyPaths string
	err := s.db.QueryRowContext(ctx, `select id,name,host,port,user,private_key_path,private_key_paths,known_hosts,root_path,status,last_seen,error_msg,created_at,updated_at, password from ssh_connections where id=?`, id).
		Scan(&c.ID, &c.Name, &c.Host, &c.Port, &c.User, &c.PrivateKeyPath, &keyPaths, &c.KnownHosts, &c.RootPath, &c.Status, &c.LastSeen, &c.ErrorMsg, &c.CreatedAt, &c.UpdatedAt, &c.Password)
	if err != nil {
		return nil, err
	}
	c.Password, err = s.decryptSSHPassword(c.Password)
	if err != nil {
		return nil, err
	}
	c.PrivateKeyPaths = splitKeyPaths(keyPaths)
	return &c, nil
}

// prepareSSHRunner fully validates a candidate connection without changing the
// registry or its persisted status. The caller owns the returned client.
func (s *Server) prepareSSHRunner(ctx context.Context, c SSHConnection) (_ *sshRunner, _ RunnerMeta, err error) {
	if s.sshPrepare != nil {
		return s.sshPrepare(ctx, c)
	}
	client, err := newSSHClient(c, false)
	if err != nil {
		return nil, RunnerMeta{}, err
	}
	defer func() {
		if err != nil {
			_ = client.close()
		}
	}()
	if _, err := client.execCommand(ctx, "echo ok"); err != nil {
		return nil, RunnerMeta{}, err
	}
	rootOutput, err := client.execCommand(ctx, "readlink -f -- "+shellQuote(c.RootPath))
	if err != nil {
		return nil, RunnerMeta{}, fmt.Errorf("无法解析远端根路径：%w", err)
	}
	rootPath := strings.TrimSpace(string(rootOutput))
	if rootPath == "" || !strings.HasPrefix(rootPath, "/") {
		return nil, RunnerMeta{}, errors.New("远端根路径不存在或不是绝对路径")
	}
	if _, err := client.readDir(ctx, rootPath); err != nil {
		return nil, RunnerMeta{}, fmt.Errorf("无法读取远端根路径：%w", err)
	}
	approvalURL, err := client.startApprovalTunnel(ctx, s.config.ControlURL)
	if err != nil {
		return nil, RunnerMeta{}, err
	}
	runnerID := "ssh-" + c.ID
	runner := &sshRunner{
		client:                 client,
		connID:                 c.ID,
		connName:               c.Name,
		controlURL:             s.config.ControlURL,
		approvalURL:            approvalURL,
		rootPath:               rootPath,
		turnIdleTimeout:        s.config.ClaudeTurnIdleTimeout,
		initialResponseTimeout: s.config.ClaudeInitialResponseTimeout,
		toolResultTimeout:      s.config.ClaudeToolResultTimeout,
	}
	return runner, RunnerMeta{
		ID:          runnerID,
		Name:        c.Name,
		Environment: "remote-linux",
		Host:        fmt.Sprintf("%s@%s:%d", c.User, c.Host, c.Port),
		Root:        rootPath,
		Roots:       []RootEntry{{Name: c.Name + " /home", Path: rootPath, Label: "remote-linux"}},
	}, nil
}

// tryConnectAndRegister validates a candidate before replacing an existing
// runner. A failed reconnect leaves an already-running connection untouched.
func (s *Server) tryConnectAndRegister(ctx context.Context, c *SSHConnection) (err error) {
	started := time.Now()
	log.Printf("[ssh] connect begin connection=%s host=%s", c.ID, c.Host)
	defer func() {
		if err != nil {
			log.Printf("[ssh] connect failed connection=%s host=%s elapsed_ms=%d error=%v", c.ID, c.Host, time.Since(started).Milliseconds(), err)
		} else {
			log.Printf("[ssh] connect succeeded connection=%s host=%s elapsed_ms=%d", c.ID, c.Host, time.Since(started).Milliseconds())
		}
	}()
	s.sshMu.Lock()
	defer s.sshMu.Unlock()
	runnerID := "ssh-" + c.ID
	var exists bool
	if err := s.db.QueryRowContext(ctx, `select exists(select 1 from ssh_connections where id=?)`, c.ID).Scan(&exists); err != nil {
		return fmt.Errorf("读取 SSH 连接配置失败：%w", err)
	}
	if !exists {
		return errors.New("SSH 连接配置已被删除")
	}
	oldRunner, hadOldRunner := s.runnerRegistry.get(runnerID)
	runner, meta, err := s.prepareSSHRunner(ctx, *c)
	if err != nil {
		if !hadOldRunner {
			s.markSSHStatus(ctx, c, "error", errorText(err))
		}
		return err
	}
	now := time.Now().UTC()
	knownHosts := c.KnownHosts
	if knownHosts == "" {
		knownHosts = runner.client.lastHostKey
	}
	if _, err := s.db.ExecContext(ctx, `update ssh_connections set known_hosts=?,root_path=?,status='connected',last_seen=?,error_msg='',updated_at=? where id=?`, knownHosts, runner.rootPath, now, now, c.ID); err != nil {
		_ = runner.client.close()
		return fmt.Errorf("保存 SSH 连接状态失败：%w", err)
	}
	c.KnownHosts = knownHosts
	c.RootPath = runner.rootPath
	c.Status, c.ErrorMsg, c.LastSeen, c.UpdatedAt = "connected", "", &now, now
	if hadOldRunner && s.terminals != nil {
		s.terminals.closeRunner(runnerID)
	}
	s.runnerRegistry.register(runnerID, runner, meta)
	// 换掉的可能是**另一台机器**（改了主机 / 账号 / root 之后重连），而读数缓存
	// 是按 runnerID 存的 —— 不作废的话，旧环境的读数会继续被回放，最多 5 分钟
	// （agent_readings.go 的 agentReadingsTTL）。手动「重新检查」能绕过，但不该
	// 让用户先看到一份旧读数再自己发现。
	s.invalidateAgentReadings(runnerID)
	if oldSSH, ok := oldRunner.(*sshRunner); ok {
		_ = oldSSH.client.close()
	}
	return nil
}

func (s *Server) markSSHStatus(ctx context.Context, c *SSHConnection, status, errMsg string) {
	now := time.Now().UTC()
	c.Status = status
	c.ErrorMsg = errMsg
	c.UpdatedAt = now
	if status == "connected" {
		c.LastSeen = &now
	}
	s.db.ExecContext(ctx, `update ssh_connections set status=?,last_seen=?,error_msg=?,updated_at=? where id=?`, c.Status, c.LastSeen, c.ErrorMsg, c.UpdatedAt, c.ID)
}

// recoverSSHConnections is called during startup to re-register SSH connections
// that were previously connected.
func (s *Server) recoverSSHConnections(ctx context.Context) error {
	// order by created_at **升序**：恢复顺序就是执行环境列表里各台 SSH 的先后
	// （见 runnerRegistry.list），必须是"添加的先后"而不是数据库的扫描顺序。
	// ⚠️ 用升序而不是 SSH 管理页那样的 desc：新加的连接是在**运行期**注册的，
	// 落在列表末尾；重启后要还是末尾，标签的顺序才不会变（管理页是另一个列表视图，
	// 那边"最新的在上"是它自己的选择，与此无关）。
	// 尾上再挂 id 只为消掉同一时刻创建时的并列（UUID 本身无意义，但它是确定的）。
	rows, err := s.db.QueryContext(ctx, `select id,name,host,port,user,private_key_path,private_key_paths,known_hosts,root_path,status,last_seen,error_msg,created_at,updated_at, password from ssh_connections where status='connected' order by created_at, id`)
	if err != nil {
		return fmt.Errorf("query ssh connections for recovery: %w", err)
	}
	connections := []SSHConnection{}
	for rows.Next() {
		var c SSHConnection
		var keyPaths string
		if err := rows.Scan(&c.ID, &c.Name, &c.Host, &c.Port, &c.User, &c.PrivateKeyPath, &keyPaths, &c.KnownHosts, &c.RootPath, &c.Status, &c.LastSeen, &c.ErrorMsg, &c.CreatedAt, &c.UpdatedAt, &c.Password); err != nil {
			rows.Close()
			return fmt.Errorf("scan ssh connection: %w", err)
		}
		c.PrivateKeyPaths = splitKeyPaths(keyPaths)
		connections = append(connections, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for index := range connections {
		c := &connections[index]
		password, err := s.decryptSSHPassword(c.Password)
		if err != nil {
			log.Printf("[ssh] skip recovery for %q: password cannot be decrypted: %v", c.Name, err)
			continue
		}
		c.Password = password
		log.Printf("[ssh] recovering connection %q (%s@%s:%d)", c.Name, c.User, c.Host, c.Port)
		if err := s.tryConnectAndRegister(ctx, c); err != nil {
			log.Printf("[ssh] recovery failed for %q: %v", c.Name, err)
			continue
		}
		log.Printf("[ssh] recovered connection %q", c.Name)
	}
	return nil
}
