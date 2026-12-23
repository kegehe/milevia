package app

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type sshTurnSink struct {
	started  int
	finished int
	errs     []error
}

func (sink *sshTurnSink) Event(string, json.RawMessage) {}
func (sink *sshTurnSink) AssistantText(string, string)  {}
func (sink *sshTurnSink) SessionIdentified(string)      {}
func (sink *sshTurnSink) SessionInitialized()           {}
func (sink *sshTurnSink) TurnStarted()                  { sink.started++ }
func (sink *sshTurnSink) TurnFinished(err error)        { sink.finished++; sink.errs = append(sink.errs, err) }

type sshTestWriteCloser struct{ bytes.Buffer }

func (sshTestWriteCloser) Close() error { return nil }

type sshOutputTestSink struct {
	events []json.RawMessage
	texts  []string
}

func (sink *sshOutputTestSink) Event(_ string, payload json.RawMessage) {
	sink.events = append(sink.events, append(json.RawMessage(nil), payload...))
}
func (sink *sshOutputTestSink) AssistantText(text, _ string) { sink.texts = append(sink.texts, text) }
func (*sshOutputTestSink) SessionIdentified(string)          {}
func (*sshOutputTestSink) SessionInitialized()               {}

func TestSSHOutputRedactsCredentialsBeforeEmitting(t *testing.T) {
	const secret = "sk-ssh-test-secret-value-12345"
	sink := &sshOutputTestSink{}
	if err := readClaudeJSONLines(strings.NewReader(`{"type":"assistant","api_key":"`+secret+`","message":{"content":[{"type":"text","text":"Authorization: Bearer `+secret+`"}]}}`+"\n"), sink); err != nil {
		t.Fatalf("read Claude JSONL: %v", err)
	}
	// capture 与事件两条路都不许泄漏凭据：前者会进错误信息，后者会进事件流。
	capture := &stderrCapture{}
	readStderrLines(strings.NewReader("ANTHROPIC_API_KEY="+secret+"\n"), sink, capture)
	if tail := claudeStderrDetail(capture.tail()); strings.Contains(tail, secret) {
		t.Fatalf("credential leaked in stderr detail: %s", tail)
	}
	for _, payload := range sink.events {
		if strings.Contains(string(payload), secret) {
			t.Fatalf("credential leaked in event: %s", payload)
		}
	}
	for _, text := range sink.texts {
		if strings.Contains(text, secret) {
			t.Fatalf("credential leaked in assistant text: %s", text)
		}
	}
	if len(sink.texts) != 1 || !strings.Contains(sink.texts[0], "[REDACTED]") {
		t.Fatalf("assistant text was not redacted: %#v", sink.texts)
	}
}

func TestSSHClaudeOutputEmitsStructuredResult(t *testing.T) {
	sink := &sshOutputTestSink{}
	if err := readClaudeJSONLines(strings.NewReader(`{"type":"result","subtype":"success","is_error":false,"structured_output":{"findings":[]}}`+"\n"), sink); err != nil {
		t.Fatalf("read Claude JSONL: %v", err)
	}
	if len(sink.texts) != 1 || sink.texts[0] != `{"findings":[]}` {
		t.Fatalf("structured result was not forwarded as assistant text: %#v", sink.texts)
	}
}

func TestRemotePathWithinRoot(t *testing.T) {
	cases := []struct {
		root string
		path string
		want bool
	}{
		{"/srv/projects", "/srv/projects", true},
		{"/srv/projects", "/srv/projects/api", true},
		{"/srv/projects", "/srv/projects-other/api", false},
		{"/srv/projects", "/srv", false},
		{"/", "/", true},
		{"/", "/home/dev/project", true},
	}
	for _, test := range cases {
		if got := remotePathWithinRoot(test.root, test.path); got != test.want {
			t.Errorf("remotePathWithinRoot(%q, %q) = %v, want %v", test.root, test.path, got, test.want)
		}
	}
}

// fakeFileInfo implements os.FileInfo for buildRemoteDirItems tests.
type fakeFileInfo struct {
	name  string
	isDir bool
}

func (f fakeFileInfo) Name() string { return f.name }
func (f fakeFileInfo) Size() int64  { return 0 }
func (f fakeFileInfo) Mode() os.FileMode {
	if f.isDir {
		return os.ModeDir
	}
	return 0
}
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.isDir }
func (f fakeFileInfo) Sys() any           { return nil }

// TestBuildRemoteDirItemsUsesForwardSlashes 防止回归：远端目录浏览项路径必须
// 用 "/" 分隔。此前用 filepath.Join 在 Windows 上产出 "\home\..."，浏览器
// 回传后 readlink -f 把反斜杠当字面字符，解析结果越出 rootPath。
func TestBuildRemoteDirItemsUsesForwardSlashes(t *testing.T) {
	entries := []os.FileInfo{
		fakeFileInfo{name: "api", isDir: true},
		fakeFileInfo{name: "README.md", isDir: false},
		fakeFileInfo{name: ".git", isDir: true},
		fakeFileInfo{name: "z-app", isDir: true},
	}
	items := buildRemoteDirItems("/home/user/projects", entries)
	want := []string{"/home/user/projects/api", "/home/user/projects/z-app"}
	if len(items) != len(want) {
		t.Fatalf("buildRemoteDirItems returned %d items, want %d: %#v", len(items), len(want), items)
	}
	for i, item := range items {
		if item.Path != want[i] {
			t.Errorf("item %d path = %q, want %q", i, item.Path, want[i])
		}
		if strings.Contains(item.Path, `\`) {
			t.Errorf("item %d path %q contains backslash; remote paths must use \"/\"", i, item.Path)
		}
	}
}

func TestSSHConnectCancelsStalledHandshake(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	client := &sshClient{
		host: "127.0.0.1",
		port: port,
		config: ssh.ClientConfig{
			User:            "test",
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- client.connect(ctx) }()
	var conn net.Conn
	select {
	case conn = <-accepted:
		defer conn.Close()
	case <-time.After(time.Second):
		t.Fatal("SSH client never reached the handshake")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("connect error=%v, want context cancellation", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("cancelled SSH handshake waited for its deadline")
	}
}

func TestSSHAgentSessionCompletesAndQueuesTurns(t *testing.T) {
	writer := &sshTestWriteCloser{}
	first, second := &sshTurnSink{}, &sshTurnSink{}
	session := &sshAgentSession{
		stdin:  writer,
		stdout: strings.NewReader(`{"type":"result","subtype":"success"}` + "\n" + `{"type":"result","subtype":"success"}` + "\n"),
	}
	if err := session.Send(AgentRunRequest{Prompt: "first"}, first); err != nil {
		t.Fatalf("send first turn: %v", err)
	}
	if err := session.Send(AgentRunRequest{Prompt: "second"}, second); err != nil {
		t.Fatalf("queue second turn: %v", err)
	}
	if err := session.readOutputLoop(); err != nil {
		t.Fatalf("read output: %v", err)
	}
	if first.started != 1 || first.finished != 1 || second.started != 1 || second.finished != 1 {
		t.Fatalf("turn lifecycle: first=%+v second=%+v", first, second)
	}
	if strings.Count(writer.String(), `"type":"user"`) != 2 {
		t.Fatalf("queued turn was not sent after first result: %q", writer.String())
	}
}

func TestParsePinnedHostKeyRejectsMalformedValue(t *testing.T) {
	if _, err := parsePinnedHostKey("not a public key"); err == nil {
		t.Fatal("expected malformed host key to be rejected")
	}

	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate test key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatalf("create signer: %v", err)
	}
	if _, err := parsePinnedHostKey(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))); err != nil {
		t.Fatalf("parse valid host key: %v", err)
	}
}

func TestCreateSSHConnectionRequiresPreflightHostKey(t *testing.T) {
	server := newTestServer(t)
	request := httptest.NewRequest(http.MethodPost, "/api/ssh-connections", strings.NewReader(`{"name":"remote","host":"example.test","user":"dev","privateKeyPath":"/tmp/key","rootPath":"/srv/projects"}`))
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", response.Code, http.StatusBadRequest, response.Body.String())
	}
}

func TestSSHConnectionDeleteWaitsForProjectLifecycle(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	server.projectLifecycleMu.Lock()
	locked := true
	defer func() {
		if locked {
			server.projectLifecycleMu.Unlock()
		}
	}()
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/ssh-connections/"+connection.ID, nil))
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("SSH deletion bypassed the project lifecycle lock")
	case <-time.After(100 * time.Millisecond):
	}
	server.projectLifecycleMu.Unlock()
	locked = false
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SSH deletion did not resume after lifecycle lock release")
	}
	if response.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestRejectedSSHConnectionDeleteKeepsTerminalsOpen(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	runnerID := "ssh-" + connection.ID
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('p1','p1',?,?,'main',1,?)`, t.TempDir(), runnerID, time.Now().UTC()); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	session := &testTerminalSession{id: "terminal-1", ready: make(chan error, 1)}
	record := &terminalRecord{session: session, projectID: "p1", runnerID: runnerID, state: "running"}
	server.terminals.sessions[session.ID()] = record

	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/ssh-connections/"+connection.ID, nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("delete status=%d, want %d; body=%s", response.Code, http.StatusConflict, response.Body.String())
	}
	session.mu.Lock()
	closed := session.closeCount
	session.mu.Unlock()
	if closed != 0 {
		t.Fatalf("terminal session was closed %d time(s) despite rejected delete", closed)
	}
	if _, ok := server.terminals.get(session.ID()); !ok {
		t.Fatal("terminal was removed from the manager despite rejected delete")
	}
}

func TestRemoteProjectCreationWaitsForSSHConnectionLifecycle(t *testing.T) {
	server := newTestServer(t)
	runnerID := "ssh-test"
	server.runnerRegistry.register(runnerID, &sshRunner{client: &sshClient{closed: true}, rootPath: "/srv/projects"}, RunnerMeta{ID: runnerID})
	server.projectLifecycleMu.Lock()
	locked := true
	defer func() {
		if locked {
			server.projectLifecycleMu.Unlock()
		}
	}()
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects", strings.NewReader(`{"name":"remote","path":"/srv/projects/demo","runner":"ssh-test"}`)))
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("remote project creation bypassed the SSH lifecycle lock")
	case <-time.After(100 * time.Millisecond):
	}
	server.projectLifecycleMu.Unlock()
	locked = false
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("remote project creation did not resume after lifecycle lock release")
	}
	if response.Code != http.StatusBadRequest {
		t.Fatalf("creation status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestSSHConfigProfilesIgnoresWildcardEntries(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config")
	config := "Host dev-api staging\n  HostName 192.0.2.10\nHost *\n  ServerAliveInterval 60\nHost *.internal\n  User dev\n"
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	profiles, err := listSSHProfilesFromFile(configPath)
	if err != nil {
		t.Fatalf("list profiles: %v", err)
	}
	if len(profiles) != 2 || profiles[0] != "dev-api" || profiles[1] != "staging" {
		t.Fatalf("profiles = %#v, want dev-api and staging", profiles)
	}
}

func TestGetSSHProfileReturnsResolvedConnectionParameters(t *testing.T) {
	originalGetSSHConfigOutput := getSSHConfigOutput
	t.Cleanup(func() { getSSHConfigOutput = originalGetSSHConfigOutput })
	getSSHConfigOutput = func(name string) ([]byte, error) {
		if name != "Tencent" {
			t.Fatalf("profile name=%q, want Tencent", name)
		}
		return []byte("hostname 192.0.2.10\nuser deploy\nport 2202\nidentityfile none\nproxyjump none\n"), nil
	}

	server := newTestServer(t)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/ssh-profiles/Tencent", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var profile sshProfile
	if err := json.NewDecoder(response.Body).Decode(&profile); err != nil {
		t.Fatalf("decode profile: %v", err)
	}
	if profile.Host != "192.0.2.10" || profile.Port != 2202 || profile.User != "deploy" {
		t.Fatalf("profile=%+v", profile)
	}
}

func seedSSHConnectionForTest(t *testing.T, server *Server, status string) *SSHConnection {
	t.Helper()
	now := time.Now().UTC()
	connection := &SSHConnection{
		ID:             "ssh-test",
		Name:           "SSH test",
		Host:           "example.test",
		Port:           22,
		User:           "dev",
		PrivateKeyPath: "/tmp/test-key",
		KnownHosts:     "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEV4YW1wbGUgaG9zdCBrZXk=",
		RootPath:       "/srv/projects",
		Status:         status,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if _, err := server.db.Exec(`insert into ssh_connections (id,name,host,port,user,private_key_path,known_hosts,root_path,status,error_msg,created_at,updated_at,password) values (?,?,?,?,?,?,?,?,?,?,?,?,?)`, connection.ID, connection.Name, connection.Host, connection.Port, connection.User, connection.PrivateKeyPath, connection.KnownHosts, connection.RootPath, connection.Status, "", "", connection.CreatedAt, connection.UpdatedAt); err != nil {
		t.Fatalf("seed SSH connection: %v", err)
	}
	return connection
}

func TestFailedSSHReconnectKeepsExistingRunner(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "connected")
	oldClient := &sshClient{}
	oldRunner := &sshRunner{client: oldClient, rootPath: connection.RootPath}
	runnerID := "ssh-" + connection.ID
	server.runnerRegistry.register(runnerID, oldRunner, RunnerMeta{ID: runnerID})
	server.sshPrepare = func(context.Context, SSHConnection) (*sshRunner, RunnerMeta, error) {
		return nil, RunnerMeta{}, errors.New("remote host unavailable")
	}

	err := server.tryConnectAndRegister(context.Background(), connection)
	if err == nil {
		t.Fatal("expected reconnect failure")
	}
	runner, ok := server.runnerRegistry.get(runnerID)
	if !ok || runner != oldRunner {
		t.Fatal("failed reconnect replaced the existing runner")
	}
	oldClient.mu.Lock()
	closed := oldClient.closed
	oldClient.mu.Unlock()
	if closed {
		t.Fatal("failed reconnect closed the existing SSH client")
	}
	var status string
	if err := server.db.QueryRow(`select status from ssh_connections where id=?`, connection.ID).Scan(&status); err != nil {
		t.Fatalf("read SSH status: %v", err)
	}
	if status != "connected" {
		t.Fatalf("status=%q, want connected", status)
	}
}

func TestSSHConnectionTestDoesNotReplaceRunner(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "connected")
	oldRunner := &sshRunner{client: &sshClient{}, rootPath: connection.RootPath}
	runnerID := "ssh-" + connection.ID
	server.runnerRegistry.register(runnerID, oldRunner, RunnerMeta{ID: runnerID})
	candidateClient := &sshClient{}
	server.sshPrepare = func(_ context.Context, c SSHConnection) (*sshRunner, RunnerMeta, error) {
		return &sshRunner{client: candidateClient, rootPath: c.RootPath}, RunnerMeta{ID: runnerID}, nil
	}

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/ssh-connections/"+connection.ID+"/test", nil)
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("test status=%d body=%s", response.Code, response.Body.String())
	}
	runner, ok := server.runnerRegistry.get(runnerID)
	if !ok || runner != oldRunner {
		t.Fatal("connection test replaced the existing runner")
	}
	candidateClient.mu.Lock()
	closed := candidateClient.closed
	candidateClient.mu.Unlock()
	if !closed {
		t.Fatal("connection test did not close its temporary client")
	}
}

func TestSuccessfulSSHReconnectReplacesAndClosesOldRunner(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "connected")
	oldClient := &sshClient{}
	oldRunner := &sshRunner{client: oldClient, rootPath: connection.RootPath}
	runnerID := "ssh-" + connection.ID
	server.runnerRegistry.register(runnerID, oldRunner, RunnerMeta{ID: runnerID})
	newRunner := &sshRunner{client: &sshClient{}, rootPath: "/srv/projects-canonical"}
	server.sshPrepare = func(_ context.Context, c SSHConnection) (*sshRunner, RunnerMeta, error) {
		return newRunner, RunnerMeta{ID: runnerID, Root: newRunner.rootPath}, nil
	}

	if err := server.tryConnectAndRegister(context.Background(), connection); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	runner, ok := server.runnerRegistry.get(runnerID)
	if !ok || runner != newRunner {
		t.Fatal("successful reconnect did not install the candidate runner")
	}
	oldClient.mu.Lock()
	closed := oldClient.closed
	oldClient.mu.Unlock()
	if !closed {
		t.Fatal("successful reconnect did not close the replaced SSH client")
	}
	var rootPath, status string
	if err := server.db.QueryRow(`select root_path,status from ssh_connections where id=?`, connection.ID).Scan(&rootPath, &status); err != nil {
		t.Fatalf("read SSH connection: %v", err)
	}
	if rootPath != newRunner.rootPath || status != "connected" {
		t.Fatalf("root=%q status=%q", rootPath, status)
	}
}

func TestSSHReconnectAllowsLocalAdmissionAndRejectsStaleCandidate(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	server.runner = &stubRunner{ready: true}
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	client := &sshClient{}
	entered, resume := make(chan struct{}), make(chan struct{})
	server.sshPrepare = func(ctx context.Context, c SSHConnection) (*sshRunner, RunnerMeta, error) {
		close(entered)
		select {
		case <-ctx.Done():
			return nil, RunnerMeta{}, ctx.Err()
		case <-resume:
			return &sshRunner{client: client, rootPath: c.RootPath}, RunnerMeta{ID: "ssh-" + c.ID}, nil
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reconnect := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		server.routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/ssh-connections/"+connection.ID+"/connect", nil).WithContext(ctx))
		reconnect <- w
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("SSH preparation never started")
	}
	local := make(chan error, 1)
	go func() {
		_, _, _, status, err := server.startMessage(ctx, "checkpoint-conversation", "local message", "", nil)
		if status != http.StatusAccepted {
			local <- fmt.Errorf("local admission status=%d: %v", status, err)
			return
		}
		local <- nil
	}()
	select {
	case err := <-local:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("local message admission was blocked by SSH preparation")
	}

	disconnected := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		server.routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/ssh-connections/"+connection.ID+"/disconnect", nil).WithContext(ctx))
		disconnected <- w
	}()
	select {
	case w := <-disconnected:
		if w.Code != http.StatusOK {
			t.Fatalf("disconnect status=%d body=%s", w.Code, w.Body)
		}
	case <-ctx.Done():
		t.Fatal("disconnect was blocked by SSH preparation")
	}
	close(resume)
	select {
	case w := <-reconnect:
		if w.Code != http.StatusConflict || !client.closed {
			t.Fatalf("stale reconnect status=%d closed=%v body=%s", w.Code, client.closed, w.Body)
		}
	case <-ctx.Done():
		t.Fatal("reconnect did not finish")
	}
	if _, ok := server.runnerRegistry.get("ssh-" + connection.ID); ok {
		t.Fatal("stale SSH client was registered after disconnect")
	}
}

func TestSSHReconnectRechecksActivityAfterPreparation(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	connection := seedSSHConnectionForTest(t, server, "connected")
	runnerID := "ssh-" + connection.ID
	oldRunner := &sshRunner{client: &sshClient{}, rootPath: connection.RootPath}
	server.runnerRegistry.register(runnerID, oldRunner, RunnerMeta{ID: runnerID})
	candidate := &sshClient{}
	server.sshPrepare = func(ctx context.Context, c SSHConnection) (*sshRunner, RunnerMeta, error) {
		_, err := server.db.ExecContext(ctx, "insert into runs(id,conversation_id,agent_runtime_id,status,created_at) values ('new-ssh-run','checkpoint-conversation',?,'queued',?)", runnerID, time.Now().UTC())
		if err != nil {
			return nil, RunnerMeta{}, err
		}
		return &sshRunner{client: candidate, rootPath: c.RootPath}, RunnerMeta{ID: runnerID}, nil
	}
	err := server.tryConnectAndRegister(t.Context(), connection)
	runner, _ := server.runnerRegistry.get(runnerID)
	if !errors.Is(err, errSSHRunnerActive) || runner != oldRunner || oldRunner.client.closed || !candidate.closed {
		t.Fatalf("reconnect error=%v old retained=%v old closed=%v candidate closed=%v", err, runner == oldRunner, oldRunner.client.closed, candidate.closed)
	}
}

func TestActiveSSHRunnerCannotReconnectOrDisconnect(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "connected")
	now := time.Now().UTC()
	runnerID := "ssh-" + connection.ID
	if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values ('project','project',?,'main', 'main',1,?)`, t.TempDir(), now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := server.db.Exec(`update projects set runner=? where id='project'`, runnerID); err != nil {
		t.Fatalf("set SSH runner: %v", err)
	}
	if _, err := server.db.Exec(`insert into conversations (id,project_id,claude_session_id,agent_runtime_id,status,claude_initialized,is_current,created_at) values ('conversation','project','session',?,'running',0,1,?)`, runnerID, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := server.db.Exec(`insert into runs (id,conversation_id,agent_runtime_id,status,created_at) values ('run','conversation',?,'running',?)`, runnerID, now); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	prepareCalled := false
	server.sshPrepare = func(context.Context, SSHConnection) (*sshRunner, RunnerMeta, error) {
		prepareCalled = true
		return &sshRunner{client: &sshClient{}}, RunnerMeta{ID: runnerID}, nil
	}

	for _, path := range []string{"/api/ssh-connections/" + connection.ID + "/connect", "/api/ssh-connections/" + connection.ID + "/disconnect"} {
		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, nil))
		if response.Code != http.StatusConflict {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
	}
	if prepareCalled {
		t.Fatal("reconnect validation ran despite an active SSH task")
	}
	var status string
	if err := server.db.QueryRow(`select status from ssh_connections where id=?`, connection.ID).Scan(&status); err != nil {
		t.Fatalf("load connection status: %v", err)
	}
	if status != "connected" {
		t.Fatalf("connection status=%q, want connected", status)
	}
}

func TestRecoverSSHConnectionsReleasesRowsBeforeReconnecting(t *testing.T) {
	server := newTestServer(t)
	now := time.Now().UTC()
	if _, err := server.db.Exec(`insert into ssh_connections (id,name,host,port,user,private_key_path,known_hosts,root_path,status,error_msg,created_at,updated_at,password) values ('connection','connection','host',22,'user','key','ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest','/workspace','connected','','',?,?)`, now, now); err != nil {
		t.Fatalf("insert ssh connection: %v", err)
	}
	server.sshPrepare = func(_ context.Context, connection SSHConnection) (*sshRunner, RunnerMeta, error) {
		return &sshRunner{client: &sshClient{}, connID: connection.ID, rootPath: connection.RootPath}, RunnerMeta{ID: "ssh-" + connection.ID, Root: connection.RootPath}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := server.recoverSSHConnections(ctx); err != nil {
		t.Fatalf("recover ssh connections: %v", err)
	}
	if _, ok := server.runnerRegistry.get("ssh-connection"); !ok {
		t.Fatal("recovered SSH runner was not registered")
	}
}

func TestRecoverSSHConnectionWithRetainedRun(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	connection := seedSSHConnectionForTest(t, server, "connected")
	runnerID := "ssh-" + connection.ID
	// 恢复阶段可能仍有监管任务的待处理记录，且这时没有旧连接可替换。
	if _, err := server.db.Exec("insert into runs(id,conversation_id,agent_runtime_id,status,created_at) values ('retained-run','checkpoint-conversation',?,'queued',?)", runnerID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	server.sshPrepare = func(_ context.Context, c SSHConnection) (*sshRunner, RunnerMeta, error) {
		return &sshRunner{client: &sshClient{}, rootPath: c.RootPath}, RunnerMeta{ID: runnerID}, nil
	}
	if err := server.recoverSSHConnections(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := server.runnerRegistry.get(runnerID); !ok {
		t.Fatal("startup recovery did not restore the SSH runner")
	}
}

func TestUpdateSSHConnectionPreservesIdentityStatusAndSecrets(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	if _, err := server.db.Exec(`update ssh_connections set password=? where id=?`, "old-password", connection.ID); err != nil {
		t.Fatalf("seed password: %v", err)
	}
	before, err := server.loadSSHConnection(context.Background(), connection.ID)
	if err != nil {
		t.Fatalf("load original: %v", err)
	}
	body := `{"name":"renamed","host":"new.example.test","user":"dev","privateKeyPath":"","rootPath":"/new/path","authMethod":"password","password":"","hostKey":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBd875TBQVvl6l2xrvhta9tuJAvo0toGSWCQaQsBRzYd","connect":false}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/ssh-connections/"+connection.ID, strings.NewReader(body)))
	if response.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", response.Code, response.Body.String())
	}
	updated, err := server.loadSSHConnection(context.Background(), connection.ID)
	if err != nil {
		t.Fatalf("reload connection: %v", err)
	}
	if updated.ID != before.ID || updated.CreatedAt != before.CreatedAt {
		t.Fatalf("identity not preserved: id=%s", updated.ID)
	}
	if updated.Name != "renamed" || updated.Host != "new.example.test" {
		t.Fatalf("fields not updated: %+v", updated)
	}
	if updated.Status != "disconnected" {
		t.Fatalf("status overwritten on non-connect edit: %q", updated.Status)
	}
	if updated.Password != "old-password" {
		t.Fatalf("blank password did not preserve existing: %q", updated.Password)
	}
}

func TestUpdateSSHConnectionRequiresPreflightHostKey(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	body := `{"name":"renamed","host":"new.example.test","user":"dev","privateKeyPath":"","rootPath":"/new/path","authMethod":"password","password":"","hostKey":"","connect":false}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/ssh-connections/"+connection.ID, strings.NewReader(body)))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("update without host key status=%d want 400", response.Code)
	}
}

func TestUpdateSSHConnectionMissingReturnsNotFound(t *testing.T) {
	server := newTestServer(t)
	body := `{"name":"x","host":"h","user":"u","privateKeyPath":"/tmp/k","rootPath":"/","authMethod":"key","password":"","hostKey":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEV4YW1wbGUgaG9zdCBrZXk=","connect":false}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/ssh-connections/missing", strings.NewReader(body)))
	if response.Code != http.StatusNotFound {
		t.Fatalf("update missing status=%d want 404", response.Code)
	}
}

func TestPreflightEditReusesStoredPassword(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	if _, err := server.db.Exec(`update ssh_connections set password=? where id=?`, "stored-secret", connection.ID); err != nil {
		t.Fatalf("seed password: %v", err)
	}
	// 捕获预检实际使用的凭据：编辑模式密码为空时应沿用已保存的密码。
	var seen SSHConnection
	orig := newSSHClient
	newSSHClient = func(conn SSHConnection, trustOnFirstUse bool) (*sshClient, error) {
		seen = conn
		return nil, errors.New("stop after capture")
	}
	t.Cleanup(func() { newSSHClient = orig })
	// 编辑表单密码为空、认证方式为密码，附带 connectionId。
	body := `{"name":"renamed","host":"example.test","user":"dev","authMethod":"password","password":"","rootPath":"/srv/projects","connectionId":"` + connection.ID + `"}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/ssh-connections/preflight", strings.NewReader(body)))
	if seen.Password != "stored-secret" {
		t.Fatalf("preflight did not reuse stored password; got %q", seen.Password)
	}
	if seen.PrivateKeyPath != "" {
		t.Fatalf("password-auth edit carried over private key path: %q", seen.PrivateKeyPath)
	}
}

func TestPreflightEditReusesStoredPrivateKeyPath(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	var seen SSHConnection
	orig := newSSHClient
	newSSHClient = func(conn SSHConnection, trustOnFirstUse bool) (*sshClient, error) {
		seen = conn
		return nil, errors.New("stop after capture")
	}
	t.Cleanup(func() { newSSHClient = orig })
	body := `{"name":"renamed","host":"example.test","user":"dev","authMethod":"key","privateKeyPath":"","rootPath":"/srv/projects","connectionId":"` + connection.ID + `"}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/ssh-connections/preflight", strings.NewReader(body)))
	if seen.PrivateKeyPath != connection.PrivateKeyPath {
		t.Fatalf("preflight did not reuse stored private key path; got %q want %q", seen.PrivateKeyPath, connection.PrivateKeyPath)
	}
	if seen.Password != "" {
		t.Fatalf("key-auth edit carried over password: %q", seen.Password)
	}
}

// newTestHostKeyLine 生成一条真实可解析的 ed25519 主机公钥（authorized_keys 行）。
// 手工拼接的假 base64 常常长度不匹配，parsePinnedHostKey 会直接拒绝。
func newTestHostKeyLine(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("wrap host key: %v", err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

// 编辑既有连接时，只要目标（host/port）没变，就必须把已保存的指纹作为严格 pin
// 传给建连层：否则一次普通编辑会以 TOFU 接受任何主机键，并在保存时覆盖 known_hosts。
func TestPreflightEditPinsStoredHostKey(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	pinned := newTestHostKeyLine(t)
	if _, err := server.db.Exec(`update ssh_connections set known_hosts=? where id=?`, pinned, connection.ID); err != nil {
		t.Fatalf("seed host key: %v", err)
	}
	var seen SSHConnection
	orig := newSSHClient
	newSSHClient = func(conn SSHConnection, trustOnFirstUse bool) (*sshClient, error) {
		seen = conn
		return nil, errors.New("stop after capture")
	}
	t.Cleanup(func() { newSSHClient = orig })
	body := `{"name":"SSH test","host":"example.test","port":22,"user":"dev","authMethod":"key","privateKeyPath":"","rootPath":"/srv/projects","connectionId":"` + connection.ID + `"}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/ssh-connections/preflight", strings.NewReader(body)))
	if seen.KnownHosts != pinned {
		t.Fatalf("edit preflight did not pin the stored host key: got %q want %q", seen.KnownHosts, pinned)
	}
}

// 改了主机/端口就是另一台机器，旧 pin 不该套用（否则合法的迁移永远预检不过）。
func TestPreflightEditDropsPinWhenTargetChanges(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	pinned := newTestHostKeyLine(t)
	if _, err := server.db.Exec(`update ssh_connections set known_hosts=? where id=?`, pinned, connection.ID); err != nil {
		t.Fatalf("seed host key: %v", err)
	}
	var seen SSHConnection
	orig := newSSHClient
	newSSHClient = func(conn SSHConnection, trustOnFirstUse bool) (*sshClient, error) {
		seen = conn
		return nil, errors.New("stop after capture")
	}
	t.Cleanup(func() { newSSHClient = orig })
	body := `{"name":"SSH test","host":"moved.example.test","port":22,"user":"dev","authMethod":"key","privateKeyPath":"","rootPath":"/srv/projects","connectionId":"` + connection.ID + `"}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/ssh-connections/preflight", strings.NewReader(body)))
	if seen.KnownHosts != "" {
		t.Fatalf("changed target kept the old pin: %q", seen.KnownHosts)
	}
}

// 远端确实换了密钥时，预检要明确回报"指纹变了"并给出新旧两枚指纹，让界面能要求
// 用户重新核对后显式确认再固定；不能只报一句连不上。
func TestPreflightEditReportsChangedHostKeyForRepin(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	pinned := newTestHostKeyLine(t)
	presented := newTestHostKeyLine(t)
	if _, err := server.db.Exec(`update ssh_connections set known_hosts=? where id=?`, pinned, connection.ID); err != nil {
		t.Fatalf("seed host key: %v", err)
	}
	orig := newSSHClient
	// closed=true 让 execCommand 立刻失败（无需真实拨号），同时保留握手"看到"的键。
	newSSHClient = func(conn SSHConnection, trustOnFirstUse bool) (*sshClient, error) {
		return &sshClient{closed: true, lastHostKey: presented}, nil
	}
	t.Cleanup(func() { newSSHClient = orig })
	body := `{"name":"SSH test","host":"example.test","port":22,"user":"dev","authMethod":"key","privateKeyPath":"","rootPath":"/srv/projects","connectionId":"` + connection.ID + `"}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/ssh-connections/preflight", strings.NewReader(body)))
	if response.Code != http.StatusOK {
		t.Fatalf("preflight status=%d body=%s", response.Code, response.Body.String())
	}
	var result struct {
		OK               bool   `json:"ok"`
		HostKeyChanged   bool   `json:"hostKeyChanged"`
		HostKey          string `json:"hostKey"`
		Fingerprint      string `json:"fingerprint"`
		SavedFingerprint string `json:"savedFingerprint"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode preflight result: %v", err)
	}
	if result.OK {
		t.Fatal("preflight reported success although the pinned host key changed")
	}
	if !result.HostKeyChanged {
		t.Fatal("preflight did not flag the changed host key")
	}
	if result.HostKey != presented {
		t.Fatalf("hostKey = %q, want the newly presented key %q", result.HostKey, presented)
	}
	if result.SavedFingerprint != hostKeyFingerprint(pinned) {
		t.Fatalf("savedFingerprint = %q, want %q", result.SavedFingerprint, hostKeyFingerprint(pinned))
	}
	if result.Fingerprint != hostKeyFingerprint(presented) {
		t.Fatalf("fingerprint = %q, want %q", result.Fingerprint, hostKeyFingerprint(presented))
	}
}

func TestUpdateConnectedConnectionFailingReconnectKeepsConnectedStatus(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "connected")
	// 注册一个存活的旧 runner，模拟已连接状态。
	oldRunner := &sshRunner{client: &sshClient{}, rootPath: connection.RootPath}
	runnerID := "ssh-" + connection.ID
	server.runnerRegistry.register(runnerID, oldRunner, RunnerMeta{ID: runnerID})
	// 让重连失败：prepareSSHRunner 返回错误，但旧 runner 应保留、状态应保持 connected。
	server.sshPrepare = func(context.Context, SSHConnection) (*sshRunner, RunnerMeta, error) {
		return nil, RunnerMeta{}, errors.New("remote host unreachable")
	}
	body := `{"name":"renamed","host":"other.example.test","user":"dev","privateKeyPath":"/tmp/test-key","authMethod":"key","password":"","rootPath":"/srv/projects","hostKey":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBd875TBQVvl6l2xrvhta9tuJAvo0toGSWCQaQsBRzYd","connect":true}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/ssh-connections/"+connection.ID, strings.NewReader(body)))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("update status=%d body=%s", response.Code, response.Body.String())
	}
	updated, err := server.loadSSHConnection(context.Background(), connection.ID)
	if err != nil || updated.Host != connection.Host || updated.Name != connection.Name {
		t.Fatal("failed reconnect changed the saved target")
	}
	// 旧 runner 应仍存活。
	if runner, ok := server.runnerRegistry.get(runnerID); !ok || runner != oldRunner {
		t.Fatal("failed edit reconnect replaced the still-alive runner")
	}
	// DB 状态应保持 connected，而非被标为 error。
	var status string
	if err := server.db.QueryRow(`select status from ssh_connections where id=?`, connection.ID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "connected" {
		t.Fatalf("status = %q, want connected (old runner still alive)", status)
	}
}

func TestUpdateConnectionReconnectsAndRegistersNewRunner(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	newRunner := &sshRunner{client: &sshClient{}, rootPath: "/srv/projects"}
	server.sshPrepare = func(_ context.Context, c SSHConnection) (*sshRunner, RunnerMeta, error) {
		return newRunner, RunnerMeta{ID: "ssh-" + c.ID, Root: newRunner.rootPath}, nil
	}
	body := `{"name":"renamed","host":"example.test","user":"dev","privateKeyPath":"/tmp/test-key","authMethod":"key","password":"","rootPath":"/srv/projects","hostKey":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBd875TBQVvl6l2xrvhta9tuJAvo0toGSWCQaQsBRzYd","connect":true}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/ssh-connections/"+connection.ID, strings.NewReader(body)))
	if response.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", response.Code, response.Body.String())
	}
	runner, ok := server.runnerRegistry.get("ssh-" + connection.ID)
	if !ok || runner != newRunner {
		t.Fatal("edit+reconnect did not register the new runner")
	}
	var status string
	if err := server.db.QueryRow(`select status from ssh_connections where id=?`, connection.ID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "connected" {
		t.Fatalf("status=%q want connected", status)
	}
}

func TestUpdateSwitchingAuthMethodClearsOppositeCredential(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	// 原连接是密码认证，存有密码。
	if _, err := server.db.Exec(`update ssh_connections set password=? where id=?`, "old-password", connection.ID); err != nil {
		t.Fatalf("seed password: %v", err)
	}
	// 编辑切换到密钥认证，填入新私钥路径，不提供密码。
	body := `{"name":"renamed","host":"example.test","user":"dev","privateKeyPath":"/tmp/new-key","authMethod":"key","password":"","rootPath":"/srv/projects","hostKey":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBd875TBQVvl6l2xrvhta9tuJAvo0toGSWCQaQsBRzYd","connect":false}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/ssh-connections/"+connection.ID, strings.NewReader(body)))
	if response.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", response.Code, response.Body.String())
	}
	updated, err := server.loadSSHConnection(context.Background(), connection.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if updated.Password != "" {
		t.Fatalf("switching to key auth did not clear old password: %q", updated.Password)
	}
	if updated.PrivateKeyPath != "/tmp/new-key" {
		t.Fatalf("private key path not updated: %q", updated.PrivateKeyPath)
	}
}

func testEd25519PEM(t *testing.T) []byte {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// TestResolveSSHProfileCollectsAllExistingIdentityFiles 保证 profile 解析会
// 收集所有实际存在的候选私钥（而不仅是第一个），顺序与 ssh -G 输出一致，
// 与 OpenSSH CLI 依次尝试每个 identity 的行为保持一致。
func TestResolveSSHProfileCollectsAllExistingIdentityFiles(t *testing.T) {
	originalGetSSHConfigOutput := getSSHConfigOutput
	t.Cleanup(func() { getSSHConfigOutput = originalGetSSHConfigOutput })
	dir := t.TempDir()
	key1 := filepath.Join(dir, "id_rsa")
	key2 := filepath.Join(dir, "id_ed25519")
	missing := filepath.Join(dir, "does-not-exist")
	for _, p := range []string{key1, key2} {
		if err := os.WriteFile(p, []byte("unused"), 0o600); err != nil {
			t.Fatalf("write key: %v", err)
		}
	}
	getSSHConfigOutput = func(name string) ([]byte, error) {
		return []byte(fmt.Sprintf("hostname 192.0.2.10\nuser deploy\nport 22\nidentityfile %s\nidentityfile %s\nidentityfile %s\nproxyjump none\n", key1, key2, missing)), nil
	}
	profile, err := resolveSSHProfile("Multi")
	if err != nil {
		t.Fatalf("resolve profile: %v", err)
	}
	if profile.PrivateKeyPath != key1 {
		t.Fatalf("primary key = %q, want %q", profile.PrivateKeyPath, key1)
	}
	want := []string{key1, key2}
	if len(profile.IdentityFiles) != len(want) || profile.IdentityFiles[0] != key1 || profile.IdentityFiles[1] != key2 {
		t.Fatalf("IdentityFiles = %#v, want %#v (missing path excluded, order preserved)", profile.IdentityFiles, want)
	}
}

// TestCollectSSHKeySignersTriesAllCandidatesAndSkipsBrokenKeys 保证认证时按顺序
// 尝试所有候选私钥，读取/解析失败的私钥被跳过而不是整体失败。
func TestCollectSSHKeySignersTriesAllCandidatesAndSkipsBrokenKeys(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	dir := t.TempDir()
	goodPath := filepath.Join(dir, "id_good")
	brokenPath := filepath.Join(dir, "id_broken")
	if err := os.WriteFile(goodPath, testEd25519PEM(t), 0o600); err != nil {
		t.Fatalf("write good key: %v", err)
	}
	if err := os.WriteFile(brokenPath, []byte("not a private key"), 0o600); err != nil {
		t.Fatalf("write broken key: %v", err)
	}
	// 损坏的私钥排在最前：应被跳过，仍能收集到后面的可用私钥。
	signers, err := collectSSHKeySigners(&sshClient{}, SSHConnection{PrivateKeyPaths: []string{brokenPath, goodPath}})
	if err != nil {
		t.Fatalf("collect signers: %v", err)
	}
	if len(signers) != 1 {
		t.Fatalf("signers = %d, want 1 (broken key skipped, good key collected)", len(signers))
	}
}

func TestCollectSSHKeySignersErrorsWithoutAnyUsableKey(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	if _, err := collectSSHKeySigners(&sshClient{}, SSHConnection{PrivateKeyPath: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Fatal("expected an error when no candidate key is usable")
	}
}

// seedCandidateKeys 在已保存的连接上写入候选私钥列表，模拟多钥匙 profile 保存后的状态。
func seedCandidateKeys(t *testing.T, server *Server, id string, paths ...string) {
	t.Helper()
	joined := joinKeyPaths(paths)
	if _, err := server.db.Exec(`update ssh_connections set private_key_path=?, private_key_paths=? where id=?`, paths[0], joined, id); err != nil {
		t.Fatalf("seed candidate keys: %v", err)
	}
}

// TestUpdateSSHConnectionCandidateKeysCarriedOverWhenPrimaryUnchanged 保证编辑时
// 主私钥未变则候选列表一并沿用；换成新私钥则重置为单钥匙。
func TestUpdateSSHConnectionCandidateKeysCarriedOverWhenPrimaryUnchanged(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	seedCandidateKeys(t, server, connection.ID, "/tmp/key1", "/tmp/key2")

	// 主私钥未变（编辑表单回填 primary），候选列表应保留。
	body := `{"name":"renamed","host":"example.test","user":"dev","privateKeyPath":"/tmp/key1","authMethod":"key","password":"","rootPath":"/srv/projects","hostKey":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBd875TBQVvl6l2xrvhta9tuJAvo0toGSWCQaQsBRzYd","connect":false}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/ssh-connections/"+connection.ID, strings.NewReader(body)))
	if response.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", response.Code, response.Body.String())
	}
	updated, err := server.loadSSHConnection(context.Background(), connection.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(updated.PrivateKeyPaths) != 2 || updated.PrivateKeyPaths[0] != "/tmp/key1" || updated.PrivateKeyPaths[1] != "/tmp/key2" {
		t.Fatalf("unchanged primary dropped candidate list: %#v", updated.PrivateKeyPaths)
	}

	// 换成新私钥：应重置为单钥匙候选。
	body2 := `{"name":"renamed","host":"example.test","user":"dev","privateKeyPath":"/tmp/new-key","authMethod":"key","password":"","rootPath":"/srv/projects","hostKey":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBd875TBQVvl6l2xrvhta9tuJAvo0toGSWCQaQsBRzYd","connect":false}`
	response2 := httptest.NewRecorder()
	server.routes().ServeHTTP(response2, httptest.NewRequest(http.MethodPut, "/api/ssh-connections/"+connection.ID, strings.NewReader(body2)))
	if response2.Code != http.StatusOK {
		t.Fatalf("update2 status=%d body=%s", response2.Code, response2.Body.String())
	}
	updated2, err := server.loadSSHConnection(context.Background(), connection.ID)
	if err != nil {
		t.Fatalf("reload2: %v", err)
	}
	if len(updated2.PrivateKeyPaths) != 0 || updated2.PrivateKeyPath != "/tmp/new-key" {
		t.Fatalf("changed primary should reset candidate list; got path=%q list=%#v", updated2.PrivateKeyPath, updated2.PrivateKeyPaths)
	}
}

// TestPreflightEditCarriesOverCandidateKeysWhenPrimaryUnchanged 保证编辑预检时
// 主私钥未变，预检实际使用的连接也携带完整候选列表。
func TestPreflightEditCarriesOverCandidateKeysWhenPrimaryUnchanged(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	seedCandidateKeys(t, server, connection.ID, "/tmp/key1", "/tmp/key2")

	var seen SSHConnection
	orig := newSSHClient
	newSSHClient = func(conn SSHConnection, trustOnFirstUse bool) (*sshClient, error) {
		seen = conn
		return nil, errors.New("stop after capture")
	}
	t.Cleanup(func() { newSSHClient = orig })

	body := `{"name":"renamed","host":"example.test","user":"dev","authMethod":"key","privateKeyPath":"/tmp/key1","rootPath":"/srv/projects","connectionId":"` + connection.ID + `"}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/ssh-connections/preflight", strings.NewReader(body)))
	if len(seen.PrivateKeyPaths) != 2 || seen.PrivateKeyPaths[0] != "/tmp/key1" || seen.PrivateKeyPaths[1] != "/tmp/key2" {
		t.Fatalf("preflight dropped candidate list: %#v", seen.PrivateKeyPaths)
	}
}

// TestUpdateSSHConnectionEmptyKeyPathCarriesOverCandidateKeys 保证编辑表单 key
// 模式私钥路径留空时，既沿用已有主钥匙路径，也沿用完整候选列表。
func TestUpdateSSHConnectionEmptyKeyPathCarriesOverCandidateKeys(t *testing.T) {
	server := newTestServer(t)
	connection := seedSSHConnectionForTest(t, server, "disconnected")
	seedCandidateKeys(t, server, connection.ID, "/tmp/key1", "/tmp/key2")

	body := `{"name":"renamed","host":"example.test","user":"dev","privateKeyPath":"","authMethod":"key","password":"","rootPath":"/srv/projects","hostKey":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBd875TBQVvl6l2xrvhta9tuJAvo0toGSWCQaQsBRzYd","connect":false}`
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/ssh-connections/"+connection.ID, strings.NewReader(body)))
	if response.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", response.Code, response.Body.String())
	}
	updated, err := server.loadSSHConnection(context.Background(), connection.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if updated.PrivateKeyPath != "/tmp/key1" {
		t.Fatalf("empty path did not carry over existing primary: %q", updated.PrivateKeyPath)
	}
	if len(updated.PrivateKeyPaths) != 2 || updated.PrivateKeyPaths[0] != "/tmp/key1" || updated.PrivateKeyPaths[1] != "/tmp/key2" {
		t.Fatalf("empty path dropped candidate list: %#v", updated.PrivateKeyPaths)
	}
}

// TestPublicKeysAuthTriesAllSignersInOrder 用进程内 SSH 服务器证明
// ssh.PublicKeys(signers...) 会按顺序尝试每个 signer：服务器只接受第二把
// 钥匙（模拟 id_rsa 被拒、id_ed25519 被接受的真实场景），客户端仍能连上。
// 若只尝试第一把钥匙，Dial 就会以 publickey 认证失败告终。
func TestPublicKeysAuthTriesAllSignersInOrder(t *testing.T) {
	_, priv1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key1: %v", err)
	}
	_, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key2: %v", err)
	}
	signer1, err := ssh.NewSignerFromKey(priv1)
	if err != nil {
		t.Fatalf("signer1: %v", err)
	}
	signer2, err := ssh.NewSignerFromKey(priv2)
	if err != nil {
		t.Fatalf("signer2: %v", err)
	}

	serverConfig := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), signer2.PublicKey().Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("key not accepted")
		},
	}
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}
	serverConfig.AddHostKey(hostSigner)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	serverErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		if _, _, _, err := ssh.NewServerConn(conn, serverConfig); err != nil {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()

	client, err := ssh.Dial("tcp", listener.Addr().String(), &ssh.ClientConfig{
		User:            "test",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer1, signer2)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial with two signers (first rejected): %v", err)
	}
	_ = client.Close()
	if err := <-serverErr; err != nil {
		t.Fatalf("server handshake: %v", err)
	}
}

// TestMigrateSSHConnectionsAddsCandidateKeyPathColumn 模拟旧版本数据库
// （ssh_connections 表没有 private_key_paths 列）升级到新代码：迁移应自动加列，
// 且新列可正常读写。这正是已有连接升级到本次修复后的真实路径。
func TestMigrateSSHConnectionsAddsCandidateKeyPathColumn(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`create table ssh_connections (
		id text primary key, name text not null, host text not null,
		port integer not null default 22, user text not null,
		private_key_path text not null, known_hosts text not null default '',
		root_path text not null default '/', status text not null default 'unknown',
		last_seen datetime, error_msg text not null default '',
		created_at datetime not null, updated_at datetime not null,
		password text not null default '')`); err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	if err := (&Server{db: db}).migrateSSHConnections(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// 新列应已存在且可读写（用 joinKeyPaths 的换行分隔格式写入）。
	if _, err := db.Exec(`insert into ssh_connections (id,name,host,user,private_key_path,private_key_paths,created_at,updated_at) values ('c','n','h','u','/tmp/k','/tmp/k1
/tmp/k2','2020-01-01','2020-01-01')`); err != nil {
		t.Fatalf("insert with new column: %v", err)
	}
	var keyPaths string
	if err := db.QueryRow(`select private_key_paths from ssh_connections where id='c'`).Scan(&keyPaths); err != nil {
		t.Fatalf("read new column: %v", err)
	}
	if got := splitKeyPaths(keyPaths); len(got) != 2 || got[0] != "/tmp/k1" || got[1] != "/tmp/k2" {
		t.Fatalf("split after migration = %#v", got)
	}
}
