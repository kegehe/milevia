package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestWSLGitBatchesFingerprintsViaRunner(t *testing.T) {
	distro := os.Getenv("MILEVIA_TEST_WSL_DISTRO")
	if runtime.GOOS != "windows" || distro == "" {
		t.Skip("requires Windows and MILEVIA_TEST_WSL_DISTRO")
	}
	local := t.TempDir()
	name := "文件 with 'quotes' and $dollar.txt"
	writeGitTestFile(t, local, name, "content\n")
	repo := wslToUncPath(windowsToWSLMntPath(local), distro)
	runner := newWSLGitRunner(distro)
	changes := []GitChange{{Path: name}}
	// 这么多长路径即使不编码也会超过 Windows 的 argv 上限。
	for index := range 200 {
		changes = append(changes, GitChange{Path: fmt.Sprintf("%03d-%s", index, strings.Repeat("x", 190))})
	}
	ctx := context.Background()
	want, err := gitChangeFingerprints(ctx, runner, repo, changes[:1])
	if err != nil || want[name] == "missing" {
		t.Fatalf("individual stat = %v, err = %v", want, err)
	}
	got, err := gitChangeFingerprintsWithContext(ctx, runner, repo, changes)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(changes) || got[name] != want[name] {
		t.Fatalf("batch length = %d, fingerprint = %q, want %d and %q", len(got), got[name], len(changes), want[name])
	}
	for _, change := range changes[1:] {
		if got[change.Path] != "missing" {
			t.Fatalf("fingerprint for nonexistent file = %q", got[change.Path])
		}
	}
}

func TestWSLGitStateRejectsSubsecondEdit(t *testing.T) {
	distro := os.Getenv("MILEVIA_TEST_WSL_DISTRO")
	if runtime.GOOS != "windows" || distro == "" {
		t.Skip("requires Windows and MILEVIA_TEST_WSL_DISTRO")
	}
	local := newTempGitRepository(t)
	repo := wslToUncPath(windowsToWSLMntPath(local), distro)
	runner := newWSLGitRunner(distro)
	ctx := context.Background()
	const name = "changed.txt"
	file := filepath.Join(local, name)
	second := time.Unix(1_700_000_000, 0)
	writeAt := func(content string, when time.Time) {
		t.Helper()
		writeGitTestFile(t, local, name, content)
		if err := os.Chtimes(file, when, when); err != nil {
			t.Fatal(err)
		}
	}
	writeAt("first", second.Add(100*time.Millisecond))
	snapshot, changes, before, err := readGitState(ctx, runner, repo)
	if err != nil || len(changes) != 1 || changes[0].Path != name {
		t.Fatalf("initial Git state: changes=%v err=%v", changes, err)
	}
	server := &Server{gitStateTokens: make(map[string]gitStateToken)}
	token := server.issueGitStateToken("project", "workspace", repo, snapshot, changes, before, time.Now())
	if _, err := server.validateGitStateToken(ctx, runner, "project", "workspace", repo, token); err != nil {
		t.Fatalf("unchanged state rejected: %v", err)
	}

	writeAt("other", second.Add(800*time.Millisecond))
	_, current, after, err := readGitState(ctx, runner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if gitChangesRevision(changes, before) == gitChangesRevision(current, after) {
		t.Fatal("an equal-size edit in the same second did not change the revision")
	}
	if _, err := server.validateGitStateToken(ctx, runner, "project", "workspace", repo, token); !errors.Is(err, errGitStateChanged) {
		t.Fatalf("old token after subsecond edit: %v", err)
	}
}

// 设 MILEVIA_TEST_WSL_DISTRO 后才连接本机发行版；普通单测不依赖已安装 WSL。
func TestWSLGitRebaseStateIntegration(t *testing.T) {
	distro := os.Getenv("MILEVIA_TEST_WSL_DISTRO")
	if runtime.GOOS != "windows" || distro == "" {
		t.Skip("requires Windows and MILEVIA_TEST_WSL_DISTRO")
	}
	repo := newTempGitRepository(t)
	writeGitTestFile(t, repo, "initial.txt", "initial\n")
	runGitForTest(t, repo, "add", ".")
	runGitForTest(t, repo, "commit", "-m", "initial")
	backend := newWSLGitBackend(distro)
	ctx := context.Background()
	uncRepo := wslToUncPath(windowsToWSLMntPath(repo), distro)
	if state, err := backend.hasRebaseState(ctx, uncRepo); err != nil || state {
		t.Fatalf("clean WSL repository: state=%v err=%v", state, err)
	}
	worktree := filepath.Join(t.TempDir(), "linked worktree")
	linuxWorktree := windowsToWSLMntPath(worktree)
	if _, err := backend.runGit(ctx, uncRepo, "worktree", "add", "--detach", linuxWorktree); err != nil {
		t.Fatal(err)
	}
	uncWorktree := wslToUncPath(linuxWorktree, distro)
	gitDir, err := backend.runGit(ctx, uncWorktree, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	windowsGitDir, ok := wslPathToWindowsPath(strings.TrimSpace(string(gitDir)))
	if !ok {
		t.Fatalf("Git directory is not on test temp drive: %s", gitDir)
	}
	marker := filepath.Join(windowsGitDir, "rebase-merge")
	if err := os.Mkdir(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	if state, err := backend.hasRebaseState(ctx, uncWorktree); err != nil || !state {
		t.Fatalf("linked WSL worktree without REBASE_HEAD: state=%v err=%v", state, err)
	}
	if state, err := backend.hasRebaseState(ctx, uncRepo); err != nil || state {
		t.Fatalf("linked rebase leaked to main WSL worktree: state=%v err=%v", state, err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if state, err := backend.hasRebaseState(ctx, uncWorktree); err != nil || state {
		t.Fatalf("finished WSL rebase: state=%v err=%v", state, err)
	}
}

func TestWSLGitBackendConvertsOnlyMatchingDistroPaths(t *testing.T) {
	backend := newWSLGitBackend("Ubuntu")
	for _, test := range []struct {
		name string
		path string
		want string
		ok   bool
	}{
		{name: "dollar unc", path: `\\wsl$\Ubuntu\home\dev\repo`, want: "/home/dev/repo", ok: true},
		{name: "localhost unc", path: `\\wsl.localhost\Ubuntu\home\dev\repo`, want: "/home/dev/repo", ok: true},
		{name: "other distro", path: `\\wsl.localhost\Debian\home\dev\repo`, ok: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := backend.linuxRepo(test.path)
			if test.ok {
				if err != nil || got != test.want {
					t.Fatalf("linuxRepo() = %q, %v; want %q", got, err, test.want)
				}
			} else if err == nil {
				t.Fatalf("linuxRepo() unexpectedly accepted %q", test.path)
			}
		})
	}
}

func TestWSLGitBackendCommandUsesLinuxWorkingDirectoryAndLiteralArgs(t *testing.T) {
	backend := newWSLGitBackend("Ubuntu")
	cmd, err := backend.command(context.Background(), `\\wsl.localhost\Ubuntu\home\dev\repo`, "git", "status", "--porcelain=v2", "path with spaces")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(cmd.Args, " ")
	if !strings.Contains(joined, "-d Ubuntu") || !strings.Contains(joined, "-- sh -c") {
		t.Fatalf("unexpected WSL command: %q", cmd.Args)
	}
	// The script is encoded before crossing the Windows argv and shell layers;
	// the raw path and pathspec must not appear as unescaped shell arguments.
	if strings.Contains(joined, "path with spaces") || strings.Contains(joined, "/home/dev/repo") {
		t.Fatalf("WSL command leaked literal shell arguments: %q", cmd.Args)
	}
}

// TestWSLProjectGitWithoutWSLRunner 钉住"WSL runner 只对 UNC 路径是硬依赖"：
// 关闭探测的夹具里 s.wslRunner 为 nil，wsl-local 项目指向本机路径时仍走本机 git；
// 换成 \\wsl$ UNC 才必须报 WSL runner 不可用（不能拿本机 git 硬跑）。
func TestWSLProjectGitWithoutWSLRunner(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("wsl-local 在非 Windows 服务端就是本机 runner")
	}
	server, projectID := seedServerWithProject(t)
	if server.wslAgentRunner() != nil {
		t.Fatal("fixture should not probe WSL")
	}
	if _, err := server.db.Exec(`update projects set runner='wsl-local', runner_id='' where id=?`, projectID); err != nil {
		t.Fatalf("mark project as wsl-local: %v", err)
	}

	runner, repo, err := server.gitRunnerForProject(context.Background(), projectID)
	if err != nil {
		t.Fatalf("local-path wsl-local project must fall back to local git: %v", err)
	}
	if _, ok := runner.(*gitCLIRunner); !ok {
		t.Fatalf("runner=%T want *gitCLIRunner", runner)
	}
	if repo == "" {
		t.Fatal("local-path wsl-local project returned an empty repo path")
	}

	// 真正的 WSL 工作区没有 runner 就做不了：路径换成 UNC 后必须明确失败。
	if _, err := server.db.Exec(`update projects set path=? where id=?`, `\\wsl$\Ubuntu\home\dev\project`, projectID); err != nil {
		t.Fatalf("switch project path to UNC: %v", err)
	}
	if _, _, err := server.gitRunnerForProject(context.Background(), projectID); err == nil || !strings.Contains(err.Error(), "WSL runner is unavailable") {
		t.Fatalf("UNC path without WSL runner: err=%v want WSL runner is unavailable", err)
	}
}

func TestWSLGitDoesNotFallBackToWindowsForAnotherDistro(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires the Windows Git runner selection path")
	}
	server := &Server{wslRunner: &wslAgentRunner{distro: "Ubuntu"}}
	if _, _, err := server.gitRunnerForWorkspacePath(context.Background(), "wsl-local", `\\wsl.localhost\Debian\home\dev\repo`); !errors.Is(err, errGitWSLDistroMismatch) {
		t.Fatalf("cross-distro path acquired a Git runner: %v", err)
	}
	repo := `\\wsl.localhost\Ubuntu\home\dev\repo`
	if runner, path, err := server.gitRunnerForWorkspacePath(context.Background(), "wsl-local", repo); err != nil || path != repo {
		t.Fatalf("matching distro rejected: runner=%T path=%q err=%v", runner, path, err)
	} else if _, ok := runner.(*gitCLIRunner).backend.(*wslGitBackend); !ok {
		t.Fatalf("matching distro did not use WSL Git: %T", runner)
	}
}
