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
	Status     string `json:"status"`
	AttemptID  string `json:"attemptId,omitempty"`
	Code       string `json:"code,omitempty"`
	URL        string `json:"url,omitempty"`
	Message    string `json:"message,omitempty"`
	CanInstall bool   `json:"canInstall,omitempty"`
	Phase      string `json:"phase,omitempty"`
	Downloaded int64  `json:"downloaded,omitempty"`
	Total      int64  `json:"total,omitempty"`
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
	cmd := s.githubCommand(ctx, "auth", "login", "--hostname", "github.com", "--web", "--skip-ssh-key")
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
	install := r.URL.Query().Get("install") == "1"
	canInstall := s.canInstallGitHubCLI(r)
	if install && !canInstall {
		writeGitHubError(w, githubError(http.StatusForbidden, "github_install_unsupported", "当前环境请手动安装 GitHub CLI。"))
		return
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		writeError(w, http.StatusServiceUnavailable, errors.New("本地控制服务正在退出。"))
		return
	}
	if s.githubLogin != nil && s.githubLogin.state.active() {
		state := s.githubLogin.state
		s.mu.Unlock()
		state.CanInstall = canInstall
		writeJSON(w, http.StatusAccepted, state)
		return
	}
	parent := s.runtimeCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Minute)
	state := githubLoginState{Status: "waiting", AttemptID: uuid.NewString(), CanInstall: canInstall}
	if install {
		state.Status, state.Phase = "preparing", "checking"
	} else if err := s.githubCommand(ctx).Err; err != nil {
		cancel()
		s.mu.Unlock()
		writeGitHubError(w, githubCommandError(ctx, err, ""))
		return
	}
	attempt := &githubLoginAttempt{state: state, cancel: cancel}
	s.githubLogin = attempt
	s.mu.Unlock()
	go s.runGitHubLogin(ctx, attempt, install)
	writeJSON(w, http.StatusAccepted, state)
}

func (state githubLoginState) active() bool {
	return state.Status == "preparing" || state.Status == "waiting" || state.Status == "cancelling"
}

func (s *Server) runGitHubLogin(ctx context.Context, attempt *githubLoginAttempt, install bool) {
	defer attempt.cancel()
	if install {
		if err := s.prepareGitHubLogin(ctx, attempt); err == nil {
			s.finishGitHubLogin(ctx, attempt, "")
			return
		} else if !hasGitHubErrorCode(err, "github_auth_required") {
			s.finishGitHubLogin(ctx, attempt, err.Error())
			return
		}
		s.mu.Lock()
		if ctx.Err() == nil {
			attempt.state.Status, attempt.state.Phase = "waiting", ""
		}
		s.mu.Unlock()
	}
	if ctx.Err() != nil {
		s.finishGitHubLogin(ctx, attempt, "")
		return
	}
	cmd, out := s.githubLoginCommand(ctx, attempt)
	err := cmd.Run()
	s.mu.Lock()
	retry := err != nil && ctx.Err() == nil && attempt.state.Status == "waiting" && attempt.state.Code == "" && githubLoginRetryable(out.buffer)
	s.mu.Unlock()
	if retry {
		// Retry only before a device code has been shown to the user.
		cmd, out = s.githubLoginCommand(ctx, attempt)
		err = cmd.Run()
	}
	message := ""
	if err != nil {
		message = "GitHub 授权未完成，请重试。"
		if githubLoginRetryable(out.buffer) {
			message = "暂时无法连接 GitHub 授权服务，请检查网络后重试。"
		} else if strings.Contains(out.buffer, "environment variable") {
			message = "GitHub CLI 正在使用环境里的令牌。请在本机更新该令牌后刷新。"
		}
	}
	s.finishGitHubLogin(ctx, attempt, message)
}

func hasGitHubErrorCode(err error, code string) bool {
	var failure *githubCIError
	return errors.As(err, &failure) && failure.code == code
}

func (s *Server) prepareGitHubLogin(ctx context.Context, attempt *githubLoginAttempt) error {
	progress := func(phase string, downloaded, total int64) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if attempt.state.Status == "preparing" {
			attempt.state.Phase, attempt.state.Downloaded, attempt.state.Total = phase, downloaded, total
		}
	}
	err := s.checkGitHubCLIAuth(ctx)
	if !hasGitHubErrorCode(err, "github_cli_missing") || ctx.Err() != nil {
		return err
	}
	if err := s.installGitHubCLI(ctx, progress); err != nil {
		if errors.Is(err, errGitHubCLIIntegrity) {
			return errors.New("GitHub CLI 下载包校验失败，请重试或手动安装。")
		}
		return errors.New("GitHub CLI 安装未完成，请检查网络或本机权限后重试，也可以手动安装。")
	}
	progress("checking", 0, 0)
	return s.checkGitHubCLIAuth(ctx)
}

func (s *Server) checkGitHubCLIAuth(ctx context.Context) error {
	_, _, err := s.githubCLI(ctx, nil, 4<<10, "api", "--hostname", "github.com", "user", "--silent")
	return err
}

func (s *Server) finishGitHubLogin(ctx context.Context, attempt *githubLoginAttempt, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := githubLoginState{AttemptID: attempt.state.AttemptID}
	switch {
	case ctx.Err() == context.Canceled:
		state.Status = "idle"
	case ctx.Err() == context.DeadlineExceeded:
		state.Status, state.Message = "failed", "连接 GitHub 超时，请重试。"
	case message != "":
		state.Status, state.Message = "failed", message
	default:
		state.Status = "connected"
	}
	attempt.state = state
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
	state.CanInstall = s.canInstallGitHubCLI(r)
	writeJSON(w, http.StatusOK, state)
}

func (s *Server) githubCancelLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := r.URL.Query().Get("attemptId")
	s.mu.Lock()
	state := githubLoginState{Status: "idle"}
	if id != "" && s.githubLogin != nil && id == s.githubLogin.state.AttemptID {
		attempt := s.githubLogin
		if attempt.state.Status == "waiting" || attempt.state.Status == "preparing" {
			attempt.state = githubLoginState{Status: "cancelling", AttemptID: id}
			attempt.cancel()
		}
		state = attempt.state
	}
	s.mu.Unlock()
	state.CanInstall = s.canInstallGitHubCLI(r)
	writeJSON(w, http.StatusOK, state)
}
