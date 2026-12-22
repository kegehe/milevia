package app

import (
	"context"
	"errors"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const githubDeviceURL = "https://github.com/login/device"

type githubLoginState struct {
	Status    string `json:"status"`
	AttemptID string `json:"attemptId,omitempty"`
	Code      string `json:"code,omitempty"`
	URL       string `json:"url,omitempty"`
	Message   string `json:"message,omitempty"`
}

type githubLoginAttempt struct {
	state  githubLoginState
	cancel context.CancelFunc
}

var githubDeviceCode = regexp.MustCompile(`(?:First copy your one-time code:|One-time code \()[ \t]*([A-Z0-9]{4}-[A-Z0-9]{4})\b`)

type githubLoginOutput struct {
	server  *Server
	attempt *githubLoginAttempt
	buffer  string
}

func (out *githubLoginOutput) Write(raw []byte) (int, error) {
	out.server.mu.Lock()
	defer out.server.mu.Unlock()
	if out.attempt.state.Status != "waiting" || out.attempt.state.Code != "" {
		return len(raw), nil
	}
	out.buffer += string(raw)
	if len(out.buffer) > 4096 {
		out.buffer = out.buffer[len(out.buffer)-4096:]
	}
	if match := githubDeviceCode.FindStringSubmatch(string(githubANSIEscape.ReplaceAll([]byte(out.buffer), nil))); match != nil {
		out.attempt.state.Code = match[1]
		out.attempt.state.URL = githubDeviceURL
		out.buffer = ""
	}
	return len(raw), nil
}

func (s *Server) githubLoginCommand(ctx context.Context, attempt *githubLoginAttempt) (*exec.Cmd, *githubLoginOutput) {
	cmd := githubCommand(ctx, "auth", "login", "--hostname", "github.com", "--web", "--skip-ssh-key")
	out := &githubLoginOutput{server: s, attempt: attempt}
	cmd.Stdout, cmd.Stderr = out, out
	return cmd, out
}

func githubLoginRetryable(output string) bool {
	output = strings.ToLower(output)
	for _, reason := range []string{"tls handshake timeout", "i/o timeout", "connection reset", "no such host", "unexpected eof", "http 502", "http 503", "http 504"} {
		if strings.Contains(output, reason) {
			return true
		}
	}
	return false
}

func (s *Server) githubStartLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		writeError(w, http.StatusServiceUnavailable, errors.New("本地控制服务正在退出。"))
		return
	}
	if s.githubLogin != nil && (s.githubLogin.state.Status == "waiting" || s.githubLogin.state.Status == "cancelling") {
		state := s.githubLogin.state
		s.mu.Unlock()
		writeJSON(w, http.StatusAccepted, state)
		return
	}
	parent := s.runtimeCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Minute)
	attempt := &githubLoginAttempt{state: githubLoginState{Status: "waiting", AttemptID: uuid.NewString()}, cancel: cancel}
	cmd, out := s.githubLoginCommand(ctx, attempt)
	if err := cmd.Start(); err != nil {
		failure := githubCommandError(ctx, err, "")
		cancel()
		s.mu.Unlock()
		writeGitHubError(w, failure)
		return
	}
	s.githubLogin = attempt
	state := attempt.state
	s.mu.Unlock()
	go func() {
		defer cancel()
		err := cmd.Wait()
		s.mu.Lock()
		retry := err != nil && ctx.Err() == nil && attempt.state.Status == "waiting" && attempt.state.Code == "" && githubLoginRetryable(out.buffer)
		s.mu.Unlock()
		if retry {
			// A failed device request has not shown a code yet. One retry keeps
			// a transient network error on the same user-initiated connection.
			cmd, out = s.githubLoginCommand(ctx, attempt)
			err = cmd.Run()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		state := githubLoginState{AttemptID: attempt.state.AttemptID}
		switch {
		case err == nil:
			state.Status = "connected"
		case ctx.Err() == context.Canceled:
			state.Status = "idle"
		case ctx.Err() == context.DeadlineExceeded:
			state.Status, state.Message = "failed", "GitHub 授权已超时，请重新连接。"
		default:
			message := "GitHub 授权未完成，请重试。也可以在终端用 gh auth login 登录后刷新。"
			if githubLoginRetryable(out.buffer) {
				message = "暂时无法连接 GitHub 授权服务，请检查网络后重试。"
			} else if strings.Contains(out.buffer, "environment variable") {
				message = "GitHub CLI 正在使用环境里的令牌。请在本机更新该令牌后刷新。"
			}
			state.Status, state.Message = "failed", message
		}
		attempt.state = state
	}()
	writeJSON(w, http.StatusAccepted, state)
}

func (s *Server) githubLoginStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := r.URL.Query().Get("attemptId")
	s.mu.Lock()
	state := githubLoginState{Status: "idle"}
	if s.githubLogin != nil && (id == "" || id == s.githubLogin.state.AttemptID) {
		state = s.githubLogin.state
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, state)
}

func (s *Server) githubCancelLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := r.URL.Query().Get("attemptId")
	s.mu.Lock()
	state := githubLoginState{Status: "idle"}
	if id != "" && s.githubLogin != nil && id == s.githubLogin.state.AttemptID {
		attempt := s.githubLogin
		if attempt.state.Status == "waiting" {
			attempt.state = githubLoginState{Status: "cancelling", AttemptID: id}
			attempt.cancel()
		}
		state = attempt.state
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, state)
}
