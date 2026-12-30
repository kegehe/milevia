package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var githubRepoPart = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

type githubRemote struct {
	Name string `json:"name"`
	Repo string `json:"repo"`
}

func githubRepository(raw string) string {
	if strings.HasPrefix(strings.ToLower(raw), "git@github.com:") {
		raw = "ssh://git@github.com/" + raw[len("git@github.com:"):]
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return ""
	}
	host, port := strings.ToLower(parsed.Hostname()), parsed.Port()
	switch parsed.Scheme {
	case "https":
		if host != "github.com" || (port != "" && port != "443") {
			return ""
		}
	case "ssh":
		typical := host == "github.com" && (port == "" || port == "22")
		sshOverHTTPS := host == "ssh.github.com" && port == "443"
		if !typical && !sshOverHTTPS {
			return ""
		}
	default:
		return ""
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(parsed.Path, "/"), "/"), "/")
	if len(parts) != 2 {
		return ""
	}
	parts[1] = strings.TrimSuffix(parts[1], ".git")
	if !githubRepoPart.MatchString(parts[0]) || !githubRepoPart.MatchString(parts[1]) {
		return ""
	}
	return strings.ToLower(strings.Join(parts, "/"))
}

func parseGitHubRemotes(output string) []githubRemote {
	remotes := []githubRemote{}
	seen := map[string]bool{}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[2] != "(fetch)" || seen[fields[0]] {
			continue
		}
		if repo := githubRepository(fields[1]); repo != "" {
			remotes = append(remotes, githubRemote{Name: fields[0], Repo: repo})
			seen[fields[0]] = true
		}
	}
	return remotes
}

type githubCIError struct {
	status int
	code   string
	text   string
}

func (err *githubCIError) Error() string { return err.text }

func githubError(status int, code, message string) error {
	return &githubCIError{status: status, code: code, text: message}
}

func writeGitHubError(w http.ResponseWriter, err error) {
	var failure *githubCIError
	if errors.As(err, &failure) {
		writeJSON(w, failure.status, map[string]string{"code": failure.code, "error": failure.text})
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]string{"code": "github_unavailable", "error": "暂时无法读取 GitHub，请稍后重试。"})
}

func (s *Server) githubCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "gh", args...)
	if runtime.GOOS == "windows" && errors.Is(cmd.Err, exec.ErrNotFound) {
		if programFiles := os.Getenv("ProgramFiles"); filepath.IsAbs(programFiles) {
			installed := filepath.Join(programFiles, "GitHub CLI", "gh.exe")
			if info, err := os.Stat(installed); err == nil && info.Mode().IsRegular() {
				cmd = exec.CommandContext(ctx, installed, args...)
			}
		}
	}
	if errors.Is(cmd.Err, exec.ErrNotFound) && s.managedGitHubCLIEnabled() {
		if path := s.managedGitHubCLIPath(); githubCLIFileExists(path) {
			cmd = exec.CommandContext(ctx, path, args...)
		}
	}
	configureGitHubCommand(cmd)
	return cmd
}

func configureGitHubCommand(cmd *exec.Cmd) {
	cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1")
	cmd.WaitDelay = time.Second
	configureProcessGroup(cmd)
}

func githubCommandError(ctx context.Context, err error, output string) error {
	if errors.Is(err, exec.ErrNotFound) {
		return githubError(http.StatusServiceUnavailable, "github_cli_missing", "需要安装 GitHub CLI。安装后刷新即可连接。")
	}
	if ctx.Err() != nil {
		return githubError(http.StatusGatewayTimeout, "github_timeout", "GitHub 请求超时，请重试。")
	}
	lower := strings.ToLower(output)
	switch {
	case strings.Contains(lower, "rate limit") || strings.Contains(lower, "http 429"):
		return githubError(http.StatusTooManyRequests, "github_rate_limited", "GitHub 请求过多，请稍后刷新。")
	case strings.Contains(lower, "gh auth login") || strings.Contains(lower, "http 401") || strings.Contains(lower, "bad credentials"):
		return githubError(http.StatusUnauthorized, "github_auth_required", "请连接 GitHub 后继续。")
	case strings.Contains(lower, "unknown flag: --allow-escape-sequences"):
		return githubError(http.StatusBadGateway, "github_cli_log_flag", "当前 GitHub CLI 版本不支持日志转义参数。")
	case strings.Contains(lower, "http 403") || strings.Contains(lower, "forbidden") || strings.Contains(lower, "saml") || strings.Contains(lower, "resource not accessible"):
		return githubError(http.StatusForbidden, "github_permission", "当前 GitHub 账号无法访问或操作该资源。请检查仓库权限、分支规则或组织 SSO 授权。")
	case strings.Contains(lower, "http 404") || strings.Contains(lower, "could not resolve to a repository"):
		return githubError(http.StatusNotFound, "github_not_found", "GitHub 资源不存在、已过期或当前账号没有访问权限。")
	case strings.Contains(lower, "http 409") || strings.Contains(lower, "http 405"):
		return githubError(http.StatusConflict, "github_stale", "GitHub 拒绝了操作。请刷新检查提交、运行状态或仓库规则。")
	case strings.Contains(lower, "http 422") || strings.Contains(lower, "http 400"):
		return githubError(http.StatusUnprocessableEntity, "github_invalid_input", "GitHub 拒绝了请求。请核对分支、字段和目标当前状态。")
	case strings.Contains(lower, "http 410"):
		return githubError(http.StatusGone, "github_not_found", "GitHub 日志已过期。")
	}
	return githubError(http.StatusBadGateway, "github_unavailable", "暂时无法读取 GitHub，请稍后重试。")
}

func (s *Server) githubCLI(ctx context.Context, input []byte, limit int, args ...string) ([]byte, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := s.githubCommand(ctx, args...)
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	output := newGitOutputCollector(limit)
	diagnostic := newGitOutputCollector(64 << 10)
	cmd.Stdout, cmd.Stderr = output.stdoutWriter(), diagnostic.stderrWriter()
	var oversized bool
	if err := cmd.Start(); err != nil {
		if ctx.Err() == nil && s.managedGitHubCLINeedsRepair(cmd.Path, err) {
			return nil, false, githubError(http.StatusServiceUnavailable, "github_cli_missing", "Milevia 的 GitHub CLI 无法运行，请重新连接以修复。")
		}
		return nil, false, githubCommandError(ctx, err, "")
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-output.Overflowed():
		oversized = true
		cancel()
		err = <-done
	}
	oversized = oversized || output.Exceeded()
	if oversized {
		return output.Stdout(), true, nil
	}
	if err != nil {
		return nil, false, githubCommandError(ctx, err, string(diagnostic.Stderr()))
	}
	return output.Stdout(), false, nil
}

func (s *Server) githubJSON(ctx context.Context, path string, input []byte, dest any, options ...string) error {
	args := []string{"api", "--hostname", "github.com", path}
	args = append(args, options...)
	if input != nil {
		args = append(args, "--input", "-")
	}
	data, oversized, err := s.githubCLI(ctx, input, 4<<20, args...)
	if err != nil {
		return err
	}
	if oversized || json.Unmarshal(data, dest) != nil {
		return githubError(http.StatusBadGateway, "github_bad_response", "GitHub 响应过大或格式异常，请刷新重试。")
	}
	return nil
}

type githubPull struct {
	Number   int     `json:"number"`
	Title    string  `json:"title"`
	Draft    bool    `json:"draft"`
	State    string  `json:"state"`
	MergedAt *string `json:"merged_at"`
	Head     struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			Name string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// Pull-request descriptions and repository metadata can fill the command's
// output budget even though the workbench only needs these fields.
const githubPullFields = `{number, title, draft, state, merged_at, head: {ref: .head.ref, sha: .head.sha, repo: (.head.repo | if . == null then null else {full_name} end)}, base: {ref: .base.ref}}`
const githubPullListFields = `map(` + githubPullFields + `)`

type githubCheck struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	App        string `json:"app,omitempty"`
	Required   bool   `json:"required,omitempty"`
	URL        string `json:"url,omitempty"`
	RunID      int64  `json:"runId,omitempty"`
	JobID      int64  `json:"jobId,omitempty"`
}

func (check githubCheck) failed() bool {
	return check.Status == "completed" && (check.Conclusion == "failure" || check.Conclusion == "timed_out" || check.Conclusion == "error")
}

type githubCheckPage struct {
	Pull struct {
		HeadSHA string `json:"headRefOid"`
		State   string
		Commits struct {
			Nodes []struct {
				Commit struct {
					OID               string
					StatusCheckRollup *struct {
						Contexts struct {
							PageInfo struct {
								HasNextPage bool
								EndCursor   string
							}
							Nodes []struct {
								ID         string
								Type       string `json:"__typename"`
								Name       string
								DatabaseID int64
								Required   bool
								DetailsURL string
								Status     string
								Conclusion string
								Context    string
								State      string
								TargetURL  string
								CheckSuite struct {
									App struct{ Slug string }
								}
							}
						}
					}
				}
			}
		}
	} `json:"pullRequest"`
}

const githubChecksQuery = `query($owner:String!,$name:String!,$number:Int!,$after:String) {
  repository(owner:$owner,name:$name) { pullRequest(number:$number) { headRefOid state
    commits(last:1) { nodes { commit { oid statusCheckRollup { contexts(first:100,after:$after) {
      pageInfo { hasNextPage endCursor }
      nodes { __typename
        ... on CheckRun { id name databaseId detailsUrl conclusion status required:isRequired(pullRequestNumber:$number) checkSuite { app { slug } } }
        ... on StatusContext { id context state targetUrl required:isRequired(pullRequestNumber:$number) }
      }
    } } } } }
  } }
}`

func (s *Server) readGitHubChecks(ctx context.Context, repo string, number int, expectedHead string) ([]githubCheck, error) {
	owner, name, _ := strings.Cut(repo, "/")
	checks := []githubCheck{}
	seen := map[string]bool{}
	var after *string
	for range 10 {
		payload, _ := json.Marshal(map[string]any{"query": githubChecksQuery, "variables": map[string]any{
			"owner": owner, "name": name, "number": number, "after": after,
		}})
		var response struct {
			Data   struct{ Repository *githubCheckPage }
			Errors []json.RawMessage
		}
		if err := s.githubJSON(ctx, "graphql", payload, &response); err != nil {
			return nil, err
		}
		if response.Data.Repository == nil || len(response.Errors) > 0 {
			return nil, githubError(http.StatusBadGateway, "github_bad_response", "GitHub 没有返回完整的 PR checks，请检查仓库权限。")
		}
		pull := response.Data.Repository.Pull
		if pull.HeadSHA != expectedHead || pull.State != "OPEN" {
			return nil, githubError(http.StatusConflict, "github_stale", "PR 的提交或状态已变化，请刷新。")
		}
		if len(pull.Commits.Nodes) != 1 || pull.Commits.Nodes[0].Commit.OID != expectedHead {
			return nil, githubError(http.StatusConflict, "github_stale", "GitHub 的 checks 尚未与 PR 提交对齐，请稍后刷新。")
		}
		rollup := pull.Commits.Nodes[0].Commit.StatusCheckRollup
		if rollup == nil {
			if after != nil {
				return nil, githubError(http.StatusConflict, "github_stale", "读取期间 checks 已变化，请刷新。")
			}
			return checks, nil
		}
		for _, node := range rollup.Contexts.Nodes {
			if node.ID == "" || seen[node.ID] {
				continue
			}
			seen[node.ID] = true
			var check githubCheck
			switch node.Type {
			case "CheckRun":
				check = githubCheck{ID: node.ID, Name: node.Name, Status: strings.ToLower(node.Status), Conclusion: strings.ToLower(node.Conclusion), App: node.CheckSuite.App.Slug, URL: node.DetailsURL}
				if check.App == "github-actions" {
					check.RunID, check.JobID = githubActionsURL(repo, check.URL)
					if check.JobID != node.DatabaseID {
						check.RunID, check.JobID = 0, 0
					}
				}
			case "StatusContext":
				check = githubCheck{ID: node.ID, Name: node.Context, Status: "completed", Conclusion: strings.ToLower(node.State), URL: node.TargetURL}
				if check.Conclusion == "pending" || check.Conclusion == "expected" {
					check.Status, check.Conclusion = "pending", ""
				}
			default:
				continue
			}
			check.Required = node.Required
			checks = append(checks, check)
		}
		page := rollup.Contexts.PageInfo
		if !page.HasNextPage {
			return checks, nil
		}
		if page.EndCursor == "" || (after != nil && *after == page.EndCursor) {
			break
		}
		after = &page.EndCursor
	}
	return nil, githubError(http.StatusBadGateway, "github_bad_response", "GitHub checks 超过查询范围或分页异常。")
}

func githubActionsURL(repo, raw string) (int64, int64) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || !strings.EqualFold(parsed.Host, "github.com") || parsed.User != nil {
		return 0, 0
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 7 || !strings.EqualFold(strings.Join(parts[:2], "/"), repo) || parts[2] != "actions" || parts[3] != "runs" || parts[5] != "job" {
		return 0, 0
	}
	runID, _ := strconv.ParseInt(parts[4], 10, 64)
	jobID, _ := strconv.ParseInt(parts[6], 10, 64)
	if runID <= 0 || jobID <= 0 {
		return 0, 0
	}
	return runID, jobID
}

type githubJob struct {
	Name        string `json:"name"`
	HTMLURL     string `json:"html_url"`
	ID          int64  `json:"id"`
	RunID       int64  `json:"run_id"`
	RunAttempt  int    `json:"run_attempt"`
	HeadSHA     string `json:"head_sha"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	CheckRunURL string `json:"check_run_url"`
	Workflow    string `json:"workflow_name"`
	Steps       []struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		StartedAt  string `json:"started_at"`
		EndedAt    string `json:"completed_at"`
	} `json:"steps"`
}

type githubWorkflowAttempt struct {
	Number int    `json:"run_attempt"`
	Status string `json:"status"`
}

type githubWorkflowRun struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	DisplayTitle string `json:"displayTitle"`
	Event        string `json:"event"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion,omitempty"`
	HeadBranch   string `json:"headBranch"`
	HeadSHA      string `json:"headSHA"`
	HTMLURL      string `json:"htmlURL"`
	CreatedAt    string `json:"createdAt"`
	UpdatedAt    string `json:"updatedAt"`
	RunNumber    int    `json:"runNumber"`
	RunAttempt   int    `json:"runAttempt"`
	PullRequests []struct {
		Number  int    `json:"number"`
		RepoURL string `json:"repoURL"`
	} `json:"pullRequests,omitempty"`
}

const githubWorkflowRunListFields = `.workflow_runs | map(` + githubRunFields + `)`

func (attempt githubWorkflowAttempt) check(expected int) error {
	if attempt.Number == expected && expected > 0 {
		return nil
	}
	if attempt.Number < expected || attempt.Number == 0 {
		return githubError(http.StatusConflict, "github_stale", "无法确认工作流的当前运行次数，请刷新 checks。")
	}
	if attempt.Status != "completed" {
		return githubError(http.StatusConflict, "github_stale", "工作流正在重跑，请等当前结果出来后刷新 checks。")
	}
	return githubError(http.StatusConflict, "github_stale", "日志属于较早的运行。请刷新 checks 查看当前结果，或复制这份历史日志。")
}

func (s *Server) checkGitHubJobAttempt(ctx context.Context, repo string, runID int64, attempt int) error {
	var current githubWorkflowAttempt
	if err := s.githubJSON(ctx, fmt.Sprintf("repos/%s/actions/runs/%d", repo, runID), nil, &current); err != nil {
		return err
	}
	return current.check(attempt)
}

func (s *Server) readGitHubJob(ctx context.Context, repo, head string, check githubCheck) (githubJob, error) {
	var job githubJob
	if check.JobID == 0 || !check.failed() {
		return job, githubError(http.StatusConflict, "github_no_job", "此 check 没有可以回灌的 GitHub Actions 失败日志。")
	}
	path := fmt.Sprintf("repos/%s/actions/jobs/%d", repo, check.JobID)
	if err := s.githubJSON(ctx, path, nil, &job); err != nil {
		return job, err
	}
	expected := fmt.Sprintf("https://api.github.com/repos/%s/check-runs/%d", repo, check.JobID)
	if job.ID != check.JobID || job.RunID != check.RunID || job.RunAttempt < 1 || job.HeadSHA != head || job.Status != "completed" || job.Conclusion != check.Conclusion || !strings.EqualFold(job.CheckRunURL, expected) {
		return job, githubError(http.StatusConflict, "github_stale", "无法把这个 Actions job 与 PR 的当前失败对应，请刷新 checks。")
	}
	return job, nil
}

func (s *Server) readGitHubJobLog(ctx context.Context, repo string, job githubJob) (string, bool, error) {
	const limit = 5 << 20
	path := fmt.Sprintf("repos/%s/actions/jobs/%d/logs", repo, job.ID)
	data, clipped, err := s.githubCLI(ctx, nil, limit, "api", "--hostname", "github.com", "--allow-escape-sequences", path)
	var failure *githubCIError
	if errors.As(err, &failure) && failure.code == "github_cli_log_flag" {
		data, clipped, err = s.githubCLI(ctx, nil, limit, "api", "--hostname", "github.com", path)
	}
	if err == nil && !clipped {
		excerpt, truncated := githubLogExcerpt(data, job, clipped)
		return excerpt, truncated, nil
	}
	if err != nil && (ctx.Err() != nil || !errors.As(err, &failure) || (failure.code != "github_timeout" && failure.code != "github_unavailable")) {
		return "", false, err
	}
	// Job downloads and the workflow archive can fail independently. Keep the
	// selected job and attempt fixed, including when the direct download was cut
	// off before the failed step in a large job log.
	logFlag := "--log"
	if job.Conclusion == "failure" || job.Conclusion == "timed_out" || job.Conclusion == "error" {
		logFlag = "--log-failed"
	}
	fallbackData, fallbackClipped, fallbackErr := s.githubCLI(ctx, nil, limit, "run", "view", strconv.FormatInt(job.RunID, 10),
		"--repo", "github.com/"+repo, "--attempt", strconv.Itoa(job.RunAttempt), "--job", strconv.FormatInt(job.ID, 10), logFlag)
	if fallbackErr == nil {
		excerpt, truncated := githubLogExcerpt(fallbackData, job, fallbackClipped)
		if excerpt != "" || err != nil {
			return excerpt, truncated, nil
		}
	}
	if err != nil {
		return "", false, err
	}
	excerpt, truncated := githubLogExcerpt(data, job, clipped)
	return excerpt, truncated, nil
}

var (
	githubANSIEscape    = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	githubTokenLog      = regexp.MustCompile(`(?i)\b(?:gh[pousr]_[a-z0-9_]{16,}|github_pat_[a-z0-9_]{16,}|(?:Bearer|Basic)[ \t]+[a-z0-9._~+/=-]{8,})\b`)
	githubSecretLog     = regexp.MustCompile(`(?i)\b([a-z0-9_]*(?:token|password|secret|api_key)[a-z0-9_]*["']?[ \t]*[:=][ \t]*)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^ \t\r\n,;]+)`)
	githubURLCredential = regexp.MustCompile(`(?i)\b(https?://)[^/@\s"'<>]+@`)
)

func redactGitHubEvidence(value string) string {
	value = githubURLCredential.ReplaceAllString(value, "${1}[已遮盖]@")
	value = githubTokenLog.ReplaceAllString(value, "[已遮盖]")
	return githubSecretLog.ReplaceAllString(value, "${1}[已遮盖]")
}

func githubLogExcerpt(raw []byte, job githubJob, downloadClipped bool) (string, bool) {
	const charLimit, lineLimit = 10000, 110
	clean := githubANSIEscape.ReplaceAll(raw, nil)
	tail, failures := []string{}, []string{}
	scanner := bufio.NewScanner(bytes.NewReader(clean))
	scanner.Buffer(make([]byte, 16<<10), 6<<20)
	type logWindow struct{ from, before time.Time }
	var windows []logWindow
	for _, step := range job.Steps {
		if step.Conclusion == "failure" || step.Conclusion == "timed_out" {
			from, errStart := time.Parse(time.RFC3339Nano, step.StartedAt)
			to, errEnd := time.Parse(time.RFC3339Nano, step.EndedAt)
			if errStart == nil && errEnd == nil && !to.Before(from) {
				// Job step metadata has second resolution, while log lines can
				// include fractional seconds in the last second of the step.
				windows = append(windows, logWindow{from: from, before: to.Truncate(time.Second).Add(time.Second)})
			}
		}
	}
	clipped := downloadClipped
	appendLine := func(lines []string, line string) []string {
		if len(lines) >= lineLimit {
			drop := lineLimit / 4
			copy(lines, lines[drop:])
			lines = lines[:len(lines)-drop]
			clipped = true
		}
		return append(lines, line)
	}
	for scanner.Scan() {
		line := scanner.Text()
		// gh run view prefixes each raw log line with a job name and a step name.
		if fields := strings.SplitN(line, "\t", 3); len(fields) == 3 {
			if possibleStamp, _, ok := strings.Cut(fields[2], " "); ok {
				if _, err := time.Parse(time.RFC3339Nano, possibleStamp); err == nil {
					line = fields[2]
				}
			}
		}
		stamp, rest, ok := strings.Cut(line, " ")
		var at time.Time
		if ok && strings.Contains(stamp, "T") {
			at, _ = time.Parse(time.RFC3339Nano, stamp)
			if !at.IsZero() {
				line = rest
			}
		}
		line = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) && r != '\t' {
				return -1
			}
			return r
		}, strings.ToValidUTF8(line, "�"))
		line = redactGitHubEvidence(line)
		if len(line) > 1500 {
			line = strings.ToValidUTF8(line[:1500], "") + "…"
			clipped = true
		}
		tail = appendLine(tail, line)
		isFailure := strings.Contains(line, "##[error]")
		for _, window := range windows {
			if !at.Before(window.from) && at.Before(window.before) {
				isFailure = true
				break
			}
		}
		if isFailure {
			failures = appendLine(failures, line)
		}
	}
	if len(failures) == 0 {
		failures = tail
	} else if len(failures) < len(tail) {
		clipped = true
	}
	text := strings.TrimSpace(strings.Join(failures, "\n"))
	if len(text) > charLimit {
		text = strings.ToValidUTF8(text[len(text)-charLimit:], "")
		clipped = true
	}
	return text, clipped
}
