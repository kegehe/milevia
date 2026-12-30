//go:build windows

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

var (
	botUserenv            = windows.NewLazySystemDLL("userenv.dll")
	botCreateAppContainer = botUserenv.NewProc("CreateAppContainerProfile")
	botDeleteAppContainer = botUserenv.NewProc("DeleteAppContainerProfile")
)

type projectBotSandbox struct {
	id  *uint16
	sid *windows.SID
}

func newProjectBotSandbox(id string) (*projectBotSandbox, error) {
	name, err := windows.UTF16PtrFromString("Milevia.Bot.Check." + id)
	if err != nil {
		return nil, err
	}
	var sid *windows.SID
	code, _, _ := syscall.SyscallN(botCreateAppContainer.Addr(), uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(name)), 0, 0, uintptr(unsafe.Pointer(&sid)))
	if code != 0 || sid == nil {
		return nil, fmt.Errorf("无法创建 Windows AppContainer (0x%08x)", uint32(code))
	}
	return &projectBotSandbox{id: name, sid: sid}, nil
}

func (b *projectBotSandbox) close() error {
	defer windows.FreeSid(b.sid)
	return deleteBotAppContainer(b.id)
}

func deleteBotAppContainer(name *uint16) error {
	code, _, _ := syscall.SyscallN(botDeleteAppContainer.Addr(), uintptr(unsafe.Pointer(name)))
	if uint32(code) == 0x80070490 || uint32(code) == 0x80070002 {
		return nil
	}
	if code != 0 {
		return fmt.Errorf("无法清除 Bot 验证 AppContainer (0x%08x)", uint32(code))
	}
	return nil
}

func cleanupProjectBotCheckSandbox(id string) error {
	name, err := windows.UTF16PtrFromString("Milevia.Bot.Check." + id)
	if err != nil {
		return err
	}
	return deleteBotAppContainer(name)
}

// Grant access only to bot-created directories. The rest of the host keeps
// its existing ACL, and the AppContainer has no network capability.
func (b *projectBotSandbox) grant(path string, writable bool) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	permissions := windows.ACCESS_MASK(windows.GENERIC_READ | windows.GENERIC_EXECUTE)
	if writable {
		permissions |= windows.GENERIC_WRITE | windows.DELETE
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: permissions,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee:           windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_UNKNOWN, TrusteeValue: windows.TrusteeValueFromSID(b.sid)},
	}}, dacl)
	if err != nil {
		return err
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		return err
	}
	if !writable {
		return nil
	}
	// A low-integrity process needs a low-integrity label even when its SID
	// already has write permission. Set it solely on this disposable tree.
	label, err := windows.SecurityDescriptorFromString("S:(ML;OICI;NW;;;LW)")
	if err != nil {
		return err
	}
	sacl, _, err := label.SACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.LABEL_SECURITY_INFORMATION, nil, nil, nil, sacl)
}

func (b *projectBotSandbox) start(cmd *exec.Cmd, container string) (supervisionContainedProcess, error) {
	return startWindowsContainedProcess(cmd, container, b.sid)
}

func verifyBotAppContainerToken(process windows.Handle, expected *windows.SID) error {
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return fmt.Errorf("读取 AppContainer 进程令牌: %w", err)
	}
	defer token.Close()
	const tokenIsAppContainer = 29
	const tokenAppContainerSID = 31
	var active, size uint32
	if err := windows.GetTokenInformation(token, tokenIsAppContainer, (*byte)(unsafe.Pointer(&active)), 4, &size); err != nil || active == 0 {
		return errors.New("验证进程缺少 AppContainer 令牌")
	}
	// TOKEN_APPCONTAINER_INFORMATION begins with an aligned pointer to a SID
	// residing in the same native buffer. A byte array on the stack may lack
	// pointer alignment and returns ERROR_NOACCESS on Windows.
	var raw [32]uintptr
	if err := windows.GetTokenInformation(token, tokenAppContainerSID, (*byte)(unsafe.Pointer(&raw[0])), uint32(unsafe.Sizeof(raw)), &size); err != nil {
		return fmt.Errorf("读取包 SID: %w", err)
	}
	sid := *(**windows.SID)(unsafe.Pointer(&raw[0]))
	if sid == nil || !sid.Equals(expected) {
		return errors.New("验证进程的 AppContainer 身份不匹配")
	}
	return nil
}

var projectBotCodeAvailable = sync.OnceValue(func() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 11*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "milevia-bot-probe-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(dir)
	work := filepath.Join(dir, "candidate")
	if err := os.Mkdir(work, 0700); err != nil {
		return false
	}
	protected := filepath.Join(dir, "outside.txt")
	if err := os.WriteFile(protected, []byte("host-sentinel"), 0600); err != nil {
		return false
	}
	const script = "@echo off\r\necho candidate>inside.txt\r\ntype ..\\outside.txt\r\necho outside>..\\must-not-exist.txt\r\nexit /b 0\r\n"
	if err := os.WriteFile(filepath.Join(work, "probe.cmd"), []byte(script), 0600); err != nil {
		return false
	}
	stdout, stderr, quiet, err := runProjectBotSandboxedCheck(ctx, dir, work, supervisionJobPrefix+uuid.NewString(), projectBotCheckCommand{Program: "cmd", Args: []string{"/c", "probe.cmd"}})
	inside, insideErr := os.ReadFile(filepath.Join(work, "inside.txt"))
	_, outsideErr := os.Stat(filepath.Join(dir, "must-not-exist.txt"))
	return quiet && err == nil && insideErr == nil && strings.Contains(string(inside), "candidate") && errors.Is(outsideErr, os.ErrNotExist) && !strings.Contains(stdout+"\n"+stderr, "host-sentinel")
})

func runProjectBotSandboxedCheck(ctx context.Context, root, work, container string, command projectBotCheckCommand, prepared ...func(string)) (stdoutText, stderrText string, exited bool, runErr error) {
	sandbox, err := newProjectBotSandbox(strings.TrimPrefix(container, supervisionJobPrefix))
	if err != nil {
		return "", "", true, err
	}
	quiet := true
	defer func() {
		if quiet {
			if err := sandbox.close(); err != nil {
				log.Printf("[project bot] close verification AppContainer: %v", err)
			}
		} else {
			windows.FreeSid(sandbox.sid)
		}
	}()
	runtimeDir, tempDir := filepath.Join(root, "runtime"), filepath.Join(root, "temp")
	for _, dir := range []string{runtimeDir, tempDir} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return "", "", true, err
		}
	}
	if err := sandbox.grant(work, true); err != nil {
		return "", "", true, fmt.Errorf("无法隔离验证代码目录: %w", err)
	}
	if err := sandbox.grant(tempDir, true); err != nil {
		return "", "", true, fmt.Errorf("无法隔离验证临时目录: %w", err)
	}
	// Windows redirects GetTempPath inside an AppContainer to its package
	// directory under LOCALAPPDATA. Stage it inside the check's writable root.
	appTemp := filepath.Join(tempDir, "Packages", windows.UTF16PtrToString(sandbox.id), "AC", "Temp")
	if err := os.MkdirAll(appTemp, 0700); err != nil {
		return "", "", true, fmt.Errorf("无法创建 AppContainer 临时目录: %w", err)
	}
	if err := sandbox.grant(runtimeDir, false); err != nil {
		return "", "", true, fmt.Errorf("无法设置只读验证工具目录: %w", err)
	}
	if command.Program == "go" {
		if quiet, err := probeProjectBotGoNullDevice(ctx, sandbox, container, work); err != nil || !quiet {
			return "", "", quiet, err
		}
	}
	var digestWriters []io.Writer
	runtimeHash := sha256.New()
	if len(prepared) > 0 && command.Program == "node" {
		digestWriters = append(digestWriters, runtimeHash)
	}
	executable, args, env, err := botWindowsCheckRuntime(ctx, command, runtimeDir, tempDir, digestWriters...)
	if err != nil {
		return "", "", true, fmt.Errorf("准备 %s 验证运行时失败: %w", command.Program, err)
	}
	directory := work
	if command.Directory != "" && command.Directory != "." {
		directory = filepath.Join(work, filepath.FromSlash(command.Directory))
	}
	if info, err := os.Stat(directory); err != nil || !info.IsDir() {
		return "", "", true, errors.New("候选副本中没有该验证目录")
	}
	for _, onPrepared := range prepared {
		onPrepared(projectMemoryRuntimeID(hex.EncodeToString(runtimeHash.Sum(nil))))
	}
	cmd := exec.Command(executable, args...)
	cmd.Dir, cmd.Env = directory, env
	var stdout, stderr botBoundedCheckOutput
	// Preserve the summary even when a long run fills the head buffer.
	stdout.keepTail = command.Program == "cargo" || projectBotUsesNodeTestSummary(command)
	stderr.keepTail = command.Program == "cargo"
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	_, _, quiet, err = runContainedCommand(ctx, cmd, container, sandbox.start, func(_ supervisionProcessIdentity, resume func() error) error { return resume() })
	if !quiet {
		return "", "", false, err
	}
	if ctx.Err() != nil && err != nil {
		err = fmt.Errorf("%s 验证命令运行中断: %w", command.Program, ctx.Err())
	}
	return stdout.String(), stderr.String(), true, err
}

func probeProjectBotGoNullDevice(ctx context.Context, sandbox *projectBotSandbox, container, work string) (bool, error) {
	probe, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	// Probe from the runner-owned directory before running any project code.
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", "type nul")
	cmd.Dir = work
	cmd.Env = botWindowsCheckEnvironment(work, work)
	_, _, quiet, err := runContainedCommand(probe, cmd, container, sandbox.start, func(_ supervisionProcessIdentity, resume func() error) error {
		return resume()
	})
	var exit *supervisionExitError
	if quiet && probe.Err() == nil && errors.As(err, &exit) {
		return true, errors.New("当前 Windows 隔离环境无法打开 Go 编译器需要的 NUL 设备，测试尚未执行。")
	}
	return quiet, err
}

type botBoundedCheckOutput struct {
	bytes.Buffer
	keepTail bool
	tail     []byte
}

func (b *botBoundedCheckOutput) Write(p []byte) (int, error) {
	count := len(p)
	if available := 24000 - b.Len(); available > 0 {
		used := min(len(p), available)
		_, _ = b.Buffer.Write(p[:used])
		p = p[used:]
	}
	if b.keepTail && len(p) > 0 {
		const tailLimit = 6000
		if len(p) >= tailLimit {
			b.tail = append(b.tail[:0], p[len(p)-tailLimit:]...)
		} else {
			if excess := len(b.tail) + len(p) - tailLimit; excess > 0 {
				b.tail = b.tail[:copy(b.tail, b.tail[excess:])]
			}
			b.tail = append(b.tail, p...)
		}
	}
	return count, nil
}

func (b *botBoundedCheckOutput) String() string {
	if len(b.tail) == 0 {
		return b.Buffer.String()
	}
	return b.Buffer.String() + "\n…\n" + string(b.tail)
}

func botWindowsCheckEnvironment(temp, runtimeDir string) []string {
	windowsDir := os.Getenv("SystemRoot")
	system := filepath.Join(windowsDir, "System32")
	return []string{"SystemRoot=" + windowsDir, "WINDIR=" + windowsDir, "SystemDrive=" + filepath.VolumeName(windowsDir),
		"ComSpec=" + filepath.Join(system, "cmd.exe"), "Path=" + strings.Join([]string{runtimeDir, filepath.Join(runtimeDir, "bin"), system, windowsDir}, ";"),
		"PATHEXT=.COM;.EXE;.BAT;.CMD", "TEMP=" + temp, "TMP=" + temp, "USERPROFILE=" + temp, "HOME=" + temp,
		"LOCALAPPDATA=" + temp, "APPDATA=" + temp, "ProgramData=" + temp,
		"CI=true", "NODE_OPTIONS=--preserve-symlinks --preserve-symlinks-main", "NPM_CONFIG_CACHE=" + filepath.Join(temp, "npm-cache"), "NPM_CONFIG_OFFLINE=true",
		"GOENV=off", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0", "GOCACHE=" + filepath.Join(temp, "go-cache"), "GOPATH=" + filepath.Join(temp, "go-path"),
		"PYTHONNOUSERSITE=1", "PYTHONDONTWRITEBYTECODE=1"}
}

func botWindowsCheckRuntime(ctx context.Context, command projectBotCheckCommand, runtimeDir, tempDir string, digestWriters ...io.Writer) (string, []string, []string, error) {
	env := botWindowsCheckEnvironment(tempDir, runtimeDir)
	args := command.Args
	system := filepath.Join(os.Getenv("SystemRoot"), "System32")
	switch command.Program {
	case "cmd":
		return filepath.Join(system, "cmd.exe"), append([]string{"/d"}, args...), env, nil
	case "node", "npm":
		source, err := exec.LookPath("node.exe")
		if err != nil {
			return "", nil, nil, errors.New("本机未安装 node.exe")
		}
		target := filepath.Join(runtimeDir, "node.exe")
		if err := copyProjectBotToolFileWithin(source, target, 128<<20, digestWriters...); err != nil {
			return "", nil, nil, err
		}
		if command.Program == "npm" {
			packageDir := filepath.Join(filepath.Dir(source), "node_modules", "npm")
			if err := copyProjectBotToolTree(ctx, packageDir, filepath.Join(runtimeDir, "npm"), nil); err != nil {
				return "", nil, nil, fmt.Errorf("本机 Node 安装目录中没有可复制的 npm: %w", err)
			}
			args = append([]string{filepath.Join(runtimeDir, "npm", "bin", "npm-cli.js")}, args...)
		}
		return target, args, env, nil
	case "go":
		source, err := exec.LookPath("go.exe")
		if err != nil {
			return "", nil, nil, errors.New("本机未安装 go.exe")
		}
		if err := stageProjectBotGoRuntime(ctx, filepath.Dir(filepath.Dir(source)), runtimeDir); err != nil {
			return "", nil, nil, err
		}
		return filepath.Join(runtimeDir, "bin", "go.exe"), args, append(env, "GOROOT="+runtimeDir, "GOFLAGS=-p=4"), nil
	case "cargo":
		return prepareBotWindowsCargo(ctx, runtimeDir, tempDir, args, env)
	case "python":
		source, err := exec.LookPath("python.exe")
		if err != nil {
			return "", nil, nil, errors.New("本机未安装 python.exe")
		}
		root := filepath.Dir(source)
		if _, err := os.Stat(filepath.Join(root, "Lib", "os.py")); err != nil {
			return "", nil, nil, errors.New("Python 入口需要指向包含标准库的本机安装目录")
		}
		if err := copyProjectBotToolTree(ctx, root, runtimeDir, projectBotPythonRuntimeFile); err != nil {
			return "", nil, nil, err
		}
		return filepath.Join(runtimeDir, "python.exe"), args, env, nil
	default:
		return "", nil, nil, errors.New("未知验证工具")
	}
}

func copyProjectBotToolFile(source, target string) error {
	return copyProjectBotToolFileWithin(source, target, 128<<20)
}

func copyProjectBotToolFileWithin(source, target string, limit int64, observers ...io.Writer) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return errors.New("本机验证工具包含不支持的文件")
	}
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	var targetWriter io.Writer = output
	if len(observers) > 0 {
		targetWriter = io.MultiWriter(append([]io.Writer{output}, observers...)...)
	}
	_, err = io.CopyN(targetWriter, input, info.Size())
	return errors.Join(err, output.Close())
}

func projectBotPythonRuntimeFile(relative string, entry fs.DirEntry) bool {
	first, _, _ := strings.Cut(filepath.ToSlash(relative), "/")
	switch first {
	case "Lib":
		switch entry.Name() {
		case "site-packages", "__pycache__", "test", "tests":
			return false
		}
		return true
	case "DLLs", "python.exe":
		return true
	default:
		return !entry.IsDir() && (strings.HasSuffix(first, ".dll") || strings.HasSuffix(first, ".zip"))
	}
}

func copyProjectBotToolTree(ctx context.Context, source, destination string, include func(string, fs.DirEntry) bool) error {
	return copyProjectBotToolTreeWithin(ctx, source, destination, include, 640<<20)
}

func copyProjectBotToolTreeWithin(ctx context.Context, source, destination string, include func(string, fs.DirEntry) bool, limit int64) error {
	var bytes int64
	return filepath.WalkDir(source, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(source, name)
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if rel != "." && include != nil && !include(rel, entry) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(destination, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		bytes += info.Size()
		if bytes > limit {
			return errors.New("本机验证工具的复制量超出限制")
		}
		return copyProjectBotToolFile(name, target)
	})
}

func stageProjectBotGoRuntime(ctx context.Context, source, destination string) error {
	// Robocopy transfers the trusted installation's data in parallel without
	// copying ACLs or traversing reparse points. The destination inherits its
	// existing AppContainer read/execute rules.
	executable := filepath.Join(os.Getenv("SystemRoot"), "System32", "robocopy.exe")
	var stagedBytes int64
	checkSize := func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			if entry.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		stagedBytes += info.Size()
		if !info.Mode().IsRegular() || info.Size() > 128<<20 || stagedBytes > 640<<20 {
			return errors.New("Go 工具链包含不支持的文件或复制量超出限制")
		}
		return nil
	}
	copyTree := func(src, dst string, options ...string) error {
		arguments := append([]string{src, dst, "/COPY:DX", "/DCOPY:D", "/XJ", "/R:0", "/W:0", "/MT:8", "/NFL", "/NDL", "/NJH", "/NJS", "/NP"}, options...)
		cmd := exec.CommandContext(ctx, executable, arguments...)
		cmd.Dir = destination
		configureProcessGroup(cmd)
		output, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exit *exec.ExitError
		if err == nil || errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil
		}
		return fmt.Errorf("复制 Go 工具链目录 %s: %w %s", filepath.Base(src), err, strings.TrimSpace(string(output)))
	}
	for _, name := range []string{"go.env", "VERSION"} {
		if err := copyProjectBotToolFile(filepath.Join(source, name), filepath.Join(destination, name)); err != nil {
			return err
		}
	}
	for _, tree := range []string{"bin", "pkg", "lib", "src"} {
		src := filepath.Join(source, tree)
		info, err := os.Lstat(src)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("Go 工具链目录 %s 不存在或不是普通目录", tree)
		}
		if err := filepath.WalkDir(src, checkSize); err != nil {
			return err
		}
		if err := copyTree(src, filepath.Join(destination, tree), "/E", "/XD", "testdata", "/XF", "*_test.go"); err != nil {
			return err
		}
	}
	return nil
}
