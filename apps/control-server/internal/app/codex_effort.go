package app

import (
	"context"
	"fmt"
	"regexp"
	"time"
)

const codexHelpOutputLimit = 64 << 10
const codexEffortHelpOption = `^[[:blank:]]+--effort[[:blank:]]+<[^>[:space:]]+>[[:space:]]*$`

var codexEffortHelpFlag = regexp.MustCompile("(?m)" + codexEffortHelpOption)

func probeCodexEffortArgs(ctx context.Context, binary, subcommand, effort string) []string {
	if effort == "" {
		return nil
	}
	// A CLI can be replaced in place, including behind an unchanged npm shim.
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := codexCommandContext(probeCtx, binary, subcommand, "--help")
	out, _, err := runProbeCommandStreamsLimit(probeCtx, cmd, codexHelpOutputLimit)
	if err == nil && codexEffortHelpFlag.MatchString(stripAnsi(string(out))) {
		return []string{"--effort", effort}
	}
	return []string{"-c", codexLegacyEffortOverride(effort)}
}

func codexLegacyEffortOverride(effort string) string {
	return fmt.Sprintf("model_reasoning_effort=%q", effort)
}

// Run the help probe inside the same remote launch as the turn. A separate
// SSH or WSL process can lose its exit receipt and affect workspace recovery.
func codexShellEffort(binary, subcommand, effort string) (setup, args string) {
	if effort == "" {
		return "", ""
	}
	setup = fmt.Sprintf(`set -- -c %s
if milevia_help=$(NO_COLOR=1 timeout -k 1s 5s %s %s --help </dev/null 2>/dev/null) &&
   printf '%%s\n' "$milevia_help" | grep -Eq %s; then
  set -- --effort %s
fi
`, shellQuote(codexLegacyEffortOverride(effort)), shellQuote(binary), shellQuote(subcommand), shellQuote(codexEffortHelpOption), shellQuote(effort))
	return setup, ` "$@"`
}

func codexShellArgs(args []string) string {
	var command string
	for _, arg := range args {
		command += " " + shellQuote(arg)
	}
	return command
}

func codexShellPrompt(prompt string, args []string) (stdin, arguments string) {
	// Codex interprets "-" as stdin even after the option separator.
	if prompt == "-" {
		return "printf '%s' '-' | ", " -"
	}
	return "", codexShellArgs(args)
}

