package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCodexEffortHelpMatchesOptionLines(t *testing.T) {
	for _, help := range []string{
		"Options:\r\n      \x1b[1m--effort\x1b[0m <LEVEL>\r\n",
		"Options:\n    --effort <EFFORT>\n",
	} {
		if !codexEffortHelpFlag.MatchString(stripAnsi(help)) {
			t.Fatalf("effort flag missed in %q", help)
		}
	}
	if codexEffortHelpFlag.MatchString("Options:\n          Newer versions support --effort <LEVEL>.\n") {
		t.Fatal("mention in help text matched an option")
	}
}

func TestSSHCodexChoosesEffortInsideSingleShellLaunch(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX shell")
	}
	if err := exec.Command(sh, "-c", "command -v timeout >/dev/null").Run(); err != nil {
		t.Skip("requires Linux-compatible timeout")
	}
	dir := t.TempDir()
	fixture := `#!/bin/sh
if [ "$2" = --help ]; then
  [ "$MILEVIA_TEST_EFFORT" = old ] && exit 0
  printf '  --effort <LEVEL>\n'
  [ "$MILEVIA_TEST_EFFORT" = new ]
  exit $?
fi
printf '%s\000' "$@"
for arg do last=$arg; done
if [ "$last" = - ]; then
  printf 'stdin=%s\000' "$(cat)"
fi
`
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(fixture), 0o755); err != nil {
		t.Fatal(err)
	}
	prompt := "--help 'quoted' $HOME"
	for _, command := range []struct {
		name   string
		script string
		tail   []string
	}{
		{"exec", buildSSHCodexExecCommand(AgentRunRequest{ProjectPath: "/repo path", Prompt: prompt, ReasoningEffort: "high"}, "", `sandbox_mode="read-only"`, "", "read-only"), []string{"--", prompt}},
		{"resume", buildSSHCodexExecCommand(AgentRunRequest{Resume: true, SessionID: "session", Prompt: prompt, ReasoningEffort: "high"}, "", `sandbox_mode="read-only"`, "", "read-only"), []string{"session", "--", prompt}},
		{"review", buildSSHCodexReviewCommand(AgentRunRequest{Prompt: prompt, ReasoningEffort: "high"}, ""), []string{"--", prompt}},
		{"default review", buildSSHCodexReviewCommand(AgentRunRequest{ReasoningEffort: "high"}, ""), []string{"--uncommitted"}},
		{"exec literal dash", buildSSHCodexExecCommand(AgentRunRequest{Prompt: "-", ReasoningEffort: "high"}, "", `sandbox_mode="read-only"`, "", "read-only"), []string{"-", "stdin=-"}},
		{"review literal dash", buildSSHCodexReviewCommand(AgentRunRequest{Prompt: "-", ReasoningEffort: "high"}, ""), []string{"-", "stdin=-"}},
	} {
		for _, mode := range []string{"new", "old", "failed"} {
			t.Run(command.name+"/"+mode, func(t *testing.T) {
				cmd := exec.Command(sh, "-c", "PATH=.:$PATH; export PATH\n"+command.script)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "MILEVIA_TEST_EFFORT="+mode)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("run shell: %v (%s)", err, out)
				}
				args := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
				flag, value := "--effort", "high"
				if mode != "new" {
					flag, value = "-c", `model_reasoning_effort="high"`
				}
				i := indexOfArgument(args, value)
				if i < 1 || args[i-1] != flag || !slices.Equal(args[len(args)-len(command.tail):], command.tail) {
					t.Fatalf("unexpected args %q, want %q and target %q", args, []string{flag, value}, command.tail)
				}
			})
		}
	}
}
