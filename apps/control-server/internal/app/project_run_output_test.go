package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

func TestProjectRunOutputLineBoundaries(t *testing.T) {
	check := func(t *testing.T, input io.Reader, encoding projectRunOutputEncoding, want ...string) {
		t.Helper()
		var got []string
		if err := readProjectRunOutput(input, encoding, func(text string, _ bool) {
			got = append(got, truncateRunLogText(text))
		}); err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("got %d lines, want %d", len(got), len(want))
		}
		for i, line := range got {
			if line != want[i] {
				t.Fatalf("line %d differs (got %d bytes, want %d)", i, len(line), len(want[i]))
			}
		}
	}
	t.Run("Windows UTF-8 prefix ends mid-rune", func(t *testing.T) {
		long := "xx" + strings.Repeat("好", projectRunOutputPrefixBytes)
		check(t, strings.NewReader(long+"\r\n\r\nlast\r"), projectRunOutputWindows, truncateRunLogText(long), "", "last")
	})

	t.Run("Windows GBK detected in discarded tail", func(t *testing.T) {
		// GBK encodes 漏 as c2 a9, which is also a valid UTF-8 character.
		long := strings.Repeat("漏", projectRunOutputPrefixBytes/2) + "中"
		input := bytes.NewReader(encodeGBK(t, long+"\nnext\n"))
		check(t, input, projectRunOutputWindows, truncateRunLogText(long), "next")
	})

	t.Run("WSL stderr with NUL byte", func(t *testing.T) {
		long := "a\x00b\x00" + strings.Repeat("x", 2<<20)
		input := long + "\nok\r\x00\nx\x00y\nnext\nlast\n"
		check(t, strings.NewReader(input), projectRunOutputWSLStderr, truncateRunLogText(long), "ok\r\x00", "x\x00y", "next", "last")
	})

	t.Run("WSL mixed stderr", func(t *testing.T) {
		// The host diagnostic contains U+4E0A and U+0A41. Their LF bytes
		// occupy opposite halves of the UTF-16 code unit.
		long := "wsl: " + strings.Repeat("x上\u0a41", 1<<18)
		var input bytes.Buffer
		input.WriteString("before\n")
		input.Write(utf16LE("diagnostic\n"))
		input.Write(utf16LE("未找到指定的文件。\r\n"))
		input.Write(utf16LE(long + "\r\n"))
		input.WriteString("after\n")
		check(t, &input, projectRunOutputWSLStderr, "before", "diagnostic", "未找到指定的文件。", truncateRunLogText(long), "after")
	})

	t.Run("WSL UTF-16 CRLF across read boundary", func(t *testing.T) {
		// The encoded CR ends at the 2 MiB offset, a reader buffer boundary.
		// LF arrives in the next fragment, after the retained prefix is full.
		long := strings.Repeat("错", (1<<20)-1)
		input := append(utf16LE(long+"\r\n"), "after\n"...)
		check(t, bytes.NewReader(input), projectRunOutputWSLStderr, truncateRunLogText(long), "after")
	})

	t.Run("WSL unmarked UTF-16 at EOF", func(t *testing.T) {
		check(t, bytes.NewReader(utf16LE("diagnostic")), projectRunOutputWSLStderr, "diagnostic")
		check(t, bytes.NewReader(utf16LE("错误\r")), projectRunOutputWSLStderr, "错误")
		check(t, strings.NewReader("a\x00b\x00plain"), projectRunOutputWSLStderr, "a\x00b\x00plain")
		long := strings.Repeat("diagnostic", 1<<15)
		check(t, bytes.NewReader(utf16LE(long)), projectRunOutputWSLStderr, truncateRunLogText(long))
	})

	t.Run("WSL blank host line before UTF-8", func(t *testing.T) {
		input := append(utf16LE("wsl: diagnostic\r\n\n"), "next\n"...)
		check(t, &chunkReader{data: input, chunk: 1}, projectRunOutputWSLStderr, "wsl: diagnostic", "", "next")
		input = append(utf16LE("wsl: diagnostic\n"), '\n')
		check(t, bytes.NewReader(input), projectRunOutputWSLStderr, "wsl: diagnostic", "")
		check(t, strings.NewReader("before\n\n\x00next\n"), projectRunOutputWSLStderr, "before", "", "\x00next")
	})
}

func TestProjectRunOutputMatchesReferenceLines(t *testing.T) {
	var input bytes.Buffer
	random := rand.New(rand.NewPCG(31, 71))
	for _, size := range []int{0, 1, 4095, 4096, 4097,
		projectRunLogMaxTextBytes - 1, projectRunLogMaxTextBytes, projectRunLogMaxTextBytes + 1,
		projectRunOutputPrefixBytes - 1, projectRunOutputPrefixBytes, projectRunOutputPrefixBytes + 1, 1 << 20} {
		for range size {
			input.WriteByte(byte('a' + random.IntN(26)))
		}
		input.WriteString([]string{"\n", "\r\n"}[random.IntN(2)])
	}
	input.WriteString("last\r")
	want := bufio.NewScanner(bytes.NewReader(input.Bytes()))
	want.Buffer(make([]byte, 4096), 2<<20)
	var expected []string
	for want.Scan() {
		expected = append(expected, truncateRunLogText(want.Text()))
	}
	if err := want.Err(); err != nil {
		t.Fatal(err)
	}
	for _, encoding := range []projectRunOutputEncoding{projectRunOutputUTF8, projectRunOutputWindows, projectRunOutputWSLStderr} {
		for _, size := range []int{13, 4095, 4096, 4097, 8192} {
			var got []string
			reader := &chunkReader{data: input.Bytes(), chunk: size}
			if err := readProjectRunOutput(reader, encoding, func(text string, _ bool) {
				got = append(got, truncateRunLogText(text))
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, expected) {
				t.Fatalf("line mismatch with encoding %d and chunks of %d bytes", encoding, size)
			}
		}
	}
}

func TestProjectRunOutputReportsUTF16LookaheadError(t *testing.T) {
	input := utf16LE("wsl: diagnostic\n")
	wantErr := errors.New("read error after first UTF-16LE newline byte")
	reads := 0
	reader := projectRunTestReader(func(p []byte) (int, error) {
		reads++
		switch reads {
		case 1:
			return copy(p, input[:len(input)-1]), nil
		case 2:
			return 0, wantErr
		default:
			return 0, io.EOF
		}
	})
	var got []string
	err := readProjectRunOutput(reader, projectRunOutputWSLStderr, func(text string, _ bool) {
		got = append(got, text)
	})
	if !errors.Is(err, wantErr) || !slices.Equal(got, []string{"wsl: diagnostic"}) {
		t.Fatalf("got lines %q and error %v, want diagnostic and %v", got, err, wantErr)
	}
}

type projectRunTestReader func([]byte) (int, error)

func (r projectRunTestReader) Read(p []byte) (int, error) {
	return r(p)
}

func TestLocalProjectRunClosesOriginalExitChannel(t *testing.T) {
	target := RunExecutionTargetWSL
	if runtime.GOOS == "windows" {
		target = RunExecutionTargetWindows
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd, _, err := newProjectRunCommand(ctx, target, t.TempDir(), "exit 0")
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	runner := newProjectRunner("local-exit-test", "", "", nil, func(LogEntry) {})
	originalExit, nextExit := make(chan struct{}), make(chan struct{})
	runner.exitChan = originalExit
	runner.setStatusListener(func(RunStatusEvent) {
		// Starting a new run can replace this field as soon as the old
		// run's terminal status is visible.
		runner.mu.Lock()
		runner.exitChan = nextExit
		runner.mu.Unlock()
	})
	readersDone := make(chan struct{})
	close(readersDone)
	runner.wait(readersDone, func() {}, target, ctx, cmd)
	select {
	case <-originalExit:
	default:
		t.Fatal("original exit notification was missed")
	}
	select {
	case <-nextExit:
		t.Fatal("original run closed the next run's exit channel")
	default:
	}
}

func TestProjectRunnersDrainLongOutput(t *testing.T) {
	const markerCount = 40
	const posixCommand = "cat stdout.log && cat stderr.log >&2 && exit %d"
	const windowsCommand = "type stdout.log && type stderr.log 1>&2 && exit /b %d"
	marker := func(stream string, i int) string {
		return fmt.Sprintf("%s-after-%02d ", stream, i) + strings.Repeat("m", 2048)
	}
	dir := t.TempDir()
	long := strings.Repeat("x", 4<<20)
	longTail := "unterminated-" + long
	streams := []string{"stdout", "stderr"}
	for _, stream := range streams {
		var output strings.Builder
		output.WriteString(long)
		for i := range markerCount {
			output.WriteByte('\n')
			output.WriteString(marker(stream, i))
		}
		if stream == "stderr" {
			output.WriteByte('\n')
			output.WriteString(longTail)
		}
		if err := os.WriteFile(filepath.Join(dir, stream+".log"), []byte(output.String()), 0600); err != nil {
			t.Fatal(err)
		}
	}
	localTarget, localCommandTemplate := RunExecutionTargetWSL, posixCommand
	if runtime.GOOS == "windows" {
		localTarget, localCommandTemplate = RunExecutionTargetWindows, windowsCommand
	}

	check := func(t *testing.T, projectID string, runner projectRunnerInterface, workspace, command string, exitCode int) {
		t.Helper()
		server := newTestServer(t)
		if _, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at) values (?,?,?,'wsl-local','main',1,?)`, projectID, "long-output", workspace, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		server.runManagersMu.Lock()
		server.runManagers[projectID] = runner
		server.runManagersMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := runner.StartWithConfig(ctx, workspace, "", command, nil, RunExecutionTargetAuto); err != nil {
			t.Fatal(err)
		}
		defer runner.Stop()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for runner.LightStatusSnapshot().ExitCode == nil {
			select {
			case <-ctx.Done():
				t.Fatal("process did not exit after writing long logs")
			case <-ticker.C:
			}
		}

		response := httptest.NewRecorder()
		server.routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/run/status", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("run status request failed: %d %s", response.Code, response.Body.String())
		}
		var status RunStatusResponse
		if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
			t.Fatal(err)
		}
		wantStatus := RunStatusStopped
		if exitCode != 0 {
			wantStatus = RunStatusFailed
		}
		if status.ExitCode == nil {
			t.Fatalf("expected exit code %d, got no exit code (status=%s)", exitCode, status.Status)
		}
		if *status.ExitCode != exitCode || status.Status != wantStatus {
			t.Fatalf("got status=%s exit=%d, want status=%s exit=%d", status.Status, *status.ExitCode, wantStatus, exitCode)
		}
		for _, stream := range streams {
			var logs []string
			for _, entry := range status.RecentLogs {
				if entry.Stream == stream {
					logs = append(logs, entry.Text)
				}
			}
			wantCount := 1 + markerCount
			if stream == "stderr" {
				wantCount++
			}
			if len(logs) != wantCount {
				t.Fatalf("%s: got %d entries, want %d", stream, len(logs), wantCount)
			}
			if logs[0] != truncateRunLogText(long) || !strings.HasSuffix(logs[0], "... [truncated]") {
				t.Fatalf("%s: initial long line was not truncated as expected", stream)
			}
			for i := range markerCount {
				if logs[i+1] != marker(stream, i) {
					t.Fatalf("%s: missing or changed marker %d", stream, i)
				}
			}
			if stream == "stderr" && (logs[wantCount-1] != truncateRunLogText(longTail) || !strings.HasSuffix(logs[wantCount-1], "... [truncated]")) {
				t.Fatal("stderr: missing or incorrectly truncated final line without a newline")
			}
		}
	}
	broadcast := func(LogEntry) {}
	t.Run("local", func(t *testing.T) {
		for _, exitCode := range []int{0, 7} {
			t.Run(fmt.Sprint(exitCode), func(t *testing.T) {
				id := uuid.NewString()
				check(t, id, newProjectRunner(id, "", "", nil, broadcast), dir, fmt.Sprintf(localCommandTemplate, exitCode), exitCode)
			})
		}
	})
	t.Run("WSL", func(t *testing.T) {
		if runtime.GOOS != "windows" || os.Getenv("MILEVIA_WSL_E2E") == "" {
			t.Skip("set MILEVIA_WSL_E2E=1 on Windows to run against a real WSL distro")
		}
		distro := os.Getenv("MILEVIA_WSL_TEST_DISTRO")
		if distro == "" {
			distro = "Ubuntu"
		}
		linuxDir := strings.TrimSpace(runInWSL(t, distro, "wslpath -u "+shellQuote(dir)))
		for _, exitCode := range []int{0, 7} {
			t.Run(fmt.Sprint(exitCode), func(t *testing.T) {
				id := uuid.NewString()
				check(t, id, newWSLProjectRunner(id, distro, broadcast), wslToUncPath(linuxDir, distro), fmt.Sprintf(posixCommand, exitCode), exitCode)
			})
		}
	})
	t.Run("SSH", func(t *testing.T) {
		for _, exitCode := range []int{0, 7} {
			t.Run(fmt.Sprint(exitCode), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				command := fmt.Sprintf(posixCommand, exitCode)
				client := workspaceSSHClientForTest(t, func(channel ssh.Channel, req *ssh.Request) {
					_ = req.Reply(true, nil)
					var request struct{ Command string }
					_ = ssh.Unmarshal(req.Payload, &request)
					code := uint32(0)
					if strings.HasSuffix(request.Command, command) {
						cmd, _, err := newProjectRunCommand(ctx, localTarget, dir, fmt.Sprintf(localCommandTemplate, exitCode))
						if err == nil {
							cmd.Stdout, cmd.Stderr = channel, channel.Stderr()
							err = cmd.Run()
						}
						var exitErr *exec.ExitError
						switch {
						case errors.As(err, &exitErr) && exitErr.ExitCode() >= 0:
							code = uint32(exitErr.ExitCode())
						case err != nil:
							code = 1
						}
					}
					_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{code}))
				})
				id := uuid.NewString()
				const workspace = "/tmp/milevia-long-output"
				check(t, id, newSSHProjectRunner(id, client, workspace, broadcast), workspace, command, exitCode)
			})
		}
	})
}
