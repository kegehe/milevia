package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// wslGitBackend executes both Git and repository file operations inside WSL.
// Accessing a Linux repository through \\wsl$ from Windows Git is an order of
// magnitude slower because every filesystem lookup crosses the 9P boundary.
type wslGitBackend struct {
	distro  string
	timeout time.Duration
}

func newWSLGitBackend(distro string) *wslGitBackend {
	return &wslGitBackend{distro: distro, timeout: gitCommandTimeout}
}

func newWSLGitRunner(distro string) GitRunner {
	return &gitCLIRunner{timeout: gitCommandTimeout, backend: newWSLGitBackend(distro)}
}

func (b *wslGitBackend) linuxRepo(repo string) (string, error) {
	path, ok := uncToWslPath(repo, b.distro)
	if !ok || path == "" {
		return "", fmt.Errorf("WSL repository path does not belong to distro %q", b.distro)
	}
	return path, nil
}

func (b *wslGitBackend) command(ctx context.Context, repo, program string, args ...string) (*exec.Cmd, error) {
	linuxRepo, err := b.linuxRepo(repo)
	if err != nil {
		return nil, err
	}
	tokens := make([]string, 0, len(args))
	for _, arg := range args {
		tokens = append(tokens, wslInnerToken(arg))
	}
	script := "export LC_ALL=C && cd " + wslInnerToken(linuxRepo) + " && exec " + program
	if len(tokens) > 0 {
		script += " " + strings.Join(tokens, " ")
	}
	return b.scriptCommand(ctx, script), nil
}

func (b *wslGitBackend) scriptCommand(ctx context.Context, script string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "wsl.exe", "-d", b.distro, "--", "sh", "-c", wslEncodeArg(script))
	cmd.Env = gitCommandEnvironment(os.Environ())
	configureProcessGroup(cmd)
	return cmd
}

func (b *wslGitBackend) run(ctx context.Context, cmd *exec.Cmd, stdin []byte, label string, scope ...string) ([]byte, error) {
	return b.runWithOutputLimit(ctx, cmd, stdin, gitOutputLimit, label, scope...)
}

func (b *wslGitBackend) runWithOutputLimit(ctx context.Context, cmd *exec.Cmd, stdin []byte, outputLimit int, label string, scope ...string) ([]byte, error) {
	timeout := b.timeout
	if timeout <= 0 {
		timeout = gitCommandTimeout
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output := newGitOutputCollector(outputLimit)
	cmd.Stdout = output.stdoutWriter()
	cmd.Stderr = output.stderrWriter()
	if stdin != nil {
		pipe, err := cmd.StdinPipe()
		if err != nil {
			return nil, fmt.Errorf("create WSL Git stdin pipe: %w", err)
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start WSL Git: %w", err)
		}
		go func() {
			_, _ = pipe.Write(stdin)
			_ = pipe.Close()
		}()
	} else if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start WSL Git: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		noteWorkspaceWSLExit(b.distro, commandCtx, err, false, scope...)
		if commandCtx.Err() != nil {
			return output.Stdout(), commandCtx.Err()
		}
		if output.Exceeded() {
			return output.Stdout(), errGitOutputTooLarge
		}
		if err != nil {
			return output.Stdout(), &gitCommandError{command: label, cause: err, stderr: string(output.Stderr())}
		}
		return output.Stdout(), nil
	case <-commandCtx.Done():
		noteWorkspaceWSLExit(b.distro, commandCtx, context.Canceled, true, scope...)
		terminateProcessGroup(cmd)
		if !waitForGitCommand(cmd, done, gitTerminateWait, gitForceWait) {
			return output.Stdout(), fmt.Errorf("%w: %v", errGitTerminationTimedOut, commandCtx.Err())
		}
		return output.Stdout(), commandCtx.Err()
	case <-output.Overflowed():
		noteWorkspaceWSLExit(b.distro, commandCtx, context.Canceled, true, scope...)
		terminateProcessGroup(cmd)
		if !waitForGitCommand(cmd, done, gitTerminateWait, gitForceWait) {
			return output.Stdout(), errGitTerminationTimedOut
		}
		return output.Stdout(), errGitOutputTooLarge
	}
}

func (b *wslGitBackend) runGit(ctx context.Context, repo string, args ...string) ([]byte, error) {
	cmd, err := b.command(ctx, repo, "git", args...)
	if err != nil {
		return nil, err
	}
	return b.run(ctx, cmd, nil, gitFirstArg(args), repo)
}

func (b *wslGitBackend) runGitPaths(ctx context.Context, repo string, args, paths []string) ([]byte, error) {
	if len(paths) <= 100 {
		all := append(append([]string{}, args...), "--")
		all = append(all, paths...)
		return b.runGit(ctx, repo, all...)
	}
	args = append(append([]string{}, args...), "--pathspec-from-file=-", "--pathspec-file-nul")
	cmd, err := b.command(ctx, repo, "git", args...)
	if err != nil {
		return nil, err
	}
	return b.run(ctx, cmd, []byte(strings.Join(paths, "\x00")+"\x00"), gitFirstArg(args), repo)
}

func (b *wslGitBackend) runGitStdin(ctx context.Context, repo string, args []string, stdin []byte) ([]byte, error) {
	cmd, err := b.command(ctx, repo, "git", args...)
	if err != nil {
		return nil, err
	}
	return b.run(ctx, cmd, stdin, gitFirstArg(args), repo)
}

func (b *wslGitBackend) writeTempFile(content []byte) (string, func(), error) {
	return "", nil, errors.New("WSL Git backend does not use host temporary files")
}

const wslGitStat = "LC_ALL=C TZ=UTC0 stat -c '%f %s %y' -- "

func (b *wslGitBackend) lstat(repo, rel string) (os.FileMode, int64, int64, int64, error) {
	if err := validateGitPath(rel); err != nil {
		return 0, 0, 0, 0, err
	}
	linuxRepo, err := b.linuxRepo(repo)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	path := wslInnerToken(linuxRepo + "/" + rel)
	out, err := b.runScript(context.Background(), wslGitStat+path, "stat", repo)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return parseWSLStatFields(strings.Fields(string(out)))
}

func parseWSLStatFields(fields []string) (os.FileMode, int64, int64, int64, error) {
	if len(fields) != 5 {
		return 0, 0, 0, 0, errors.New("invalid WSL stat output")
	}
	rawMode, err := strconv.ParseUint(fields[0], 16, 32)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	size, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	mtime, err := time.Parse("2006-01-02 15:04:05.999999999 -0700", strings.Join(fields[2:], " "))
	if err != nil {
		return 0, 0, 0, 0, err
	}
	mode := os.FileMode(rawMode & 0777)
	switch rawMode & 0170000 {
	case 0040000:
		mode |= os.ModeDir
	case 0120000:
		mode |= os.ModeSymlink
	}
	return mode, size, mtime.UnixNano(), mtime.Unix(), nil
}

// GitChangeFingerprints batches all metadata reads into one WSL process. A
// separate wsl.exe per changed file would merely replace UNC overhead with
// process startup overhead on large worktrees.
func (b *wslGitBackend) GitChangeFingerprints(ctx context.Context, repo string, changes []GitChange) (map[string]string, error) {
	result := make(map[string]string, len(changes))
	if len(changes) == 0 {
		return result, nil
	}
	linuxRepo, err := b.linuxRepo(repo)
	if err != nil {
		return nil, err
	}
	var script strings.Builder
	for index, change := range changes {
		if err := validateGitPath(change.Path); err != nil {
			// 与无法检查路径时的逐文件 lstat 回退保持一致。
			fmt.Fprintf(&script, "printf '%d:missing\\n'\n", index)
			continue
		}
		path := shellQuote(linuxRepo + "/" + change.Path)
		fmt.Fprintf(&script, "if fields=$(%s%s 2>/dev/null); then printf '%d:%%s\\n' \"$fields\"; else printf '%d:missing\\n'; fi\n", wslGitStat, path, index, index)
	}
	// 通过 stdin 传路径，避免大型工作区超出 Windows 命令行长度上限。
	// 每条输出记录都有长度上限，并包含完整时间戳。
	outputLimit := max(gitOutputLimit, len(changes)*96)
	out, err := b.runWithOutputLimit(ctx, b.scriptCommand(ctx, "exec sh -s"), []byte(script.String()), outputLimit, "stat", repo)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != len(changes) {
		return nil, errors.New("incomplete WSL Git stat output")
	}
	for index, line := range lines {
		indexText, fieldsText, ok := strings.Cut(line, ":")
		if !ok || indexText != strconv.Itoa(index) {
			return nil, errors.New("invalid WSL Git stat output")
		}
		if fieldsText == "missing" {
			result[changes[index].Path] = "missing"
			continue
		}
		mode, size, mtimeNano, mtimeUnix, parseErr := parseWSLStatFields(strings.Fields(fieldsText))
		if parseErr != nil {
			return nil, parseErr
		}
		result[changes[index].Path] = fmt.Sprintf("%d:%d:%d:%d", mode, size, mtimeNano, mtimeUnix)
	}
	return result, nil
}

func (b *wslGitBackend) readFile(repo, rel string) ([]byte, error) {
	if err := validateGitPath(rel); err != nil {
		return nil, err
	}
	linuxRepo, err := b.linuxRepo(repo)
	if err != nil {
		return nil, err
	}
	return b.runScript(context.Background(), "cat -- "+wslInnerToken(linuxRepo+"/"+rel), "cat", repo)
}

func (b *wslGitBackend) writeFile(repo, rel string, content []byte) error {
	if err := validateGitPath(rel); err != nil {
		return err
	}
	linuxRepo, err := b.linuxRepo(repo)
	if err != nil {
		return err
	}
	path := wslInnerToken(linuxRepo + "/" + rel)
	_, err = b.runScriptWithStdin(context.Background(), "test ! -L "+path+" && cat > "+path, content, "write", repo)
	return err
}

func (b *wslGitBackend) validateUntrackedRemoval(repo string, paths []string) error {
	script, err := b.pathChecks(repo, paths, "test -e")
	if err != nil {
		return err
	}
	_, err = b.runScript(context.Background(), script, "validate removal", repo)
	return err
}

func (b *wslGitBackend) removeUntracked(repo string, paths []string) error {
	if err := b.validateUntrackedRemoval(repo, paths); err != nil {
		return err
	}
	linuxRepo, err := b.linuxRepo(repo)
	if err != nil {
		return err
	}
	parts := make([]string, 0, len(paths)*2)
	for _, rel := range paths {
		if err := validateGitPath(rel); err != nil {
			return err
		}
		path := wslInnerToken(linuxRepo + "/" + rel)
		parts = append(parts, "test ! -L "+path+" && rm -rf -- "+path+" && test ! -e "+path)
	}
	_, err = b.runScript(context.Background(), strings.Join(parts, " && "), "remove", repo)
	if err != nil {
		return fmt.Errorf("%w: %v", errGitPartiallyApplied, err)
	}
	return nil
}

func (b *wslGitBackend) pathChecks(repo string, paths []string, check string) (string, error) {
	linuxRepo, err := b.linuxRepo(repo)
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, len(paths))
	for _, rel := range paths {
		if err := validateGitPath(rel); err != nil {
			return "", err
		}
		path := wslInnerToken(linuxRepo + "/" + rel)
		parts = append(parts, check+" "+path+" && test ! -L "+path)
	}
	return strings.Join(parts, " && "), nil
}

func (b *wslGitBackend) runScript(ctx context.Context, script, label string, scope ...string) ([]byte, error) {
	return b.run(ctx, b.scriptCommand(ctx, script), nil, label, scope...)
}

func (b *wslGitBackend) runScriptWithStdin(ctx context.Context, script string, stdin []byte, label string, scope ...string) ([]byte, error) {
	return b.run(ctx, b.scriptCommand(ctx, script), stdin, label, scope...)
}

var _ gitBackend = (*wslGitBackend)(nil)
