package app

import (
	"fmt"
	"strings"
)

const maxCodexReviewOutputBytes = 4 << 20

// codexReviewInstructions recognizes the two review names that can be entered
// in a Codex conversation. Codex handles them through its native review
// subcommand because ordinary conversation turns use `codex exec`.
func codexReviewInstructions(agentID, content string) (string, bool) {
	if agentID != "codex" {
		return "", false
	}
	trimmed := strings.TrimSpace(content)
	fields := strings.Fields(trimmed)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return "", false
	}
	command := strings.TrimPrefix(fields[0], "/")
	if !strings.EqualFold(command, "review") && !strings.EqualFold(command, "code-review") {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0])), true
}

func codexReviewArgs(request AgentRunRequest, profileArgs, effortArgs []string) []string {
	args := append([]string(nil), profileArgs...)
	args = append(args,
		"-c", `sandbox_mode="read-only"`,
		"-c", codexExecApprovalOverride,
	)
	if request.Model != "" {
		args = append(args, "-c", fmt.Sprintf("model=%q", request.Model))
	}
	args = append(args, "review")
	return append(args, effortArgs...)
}

func codexReviewTargetArgs(prompt string, stdin bool) []string {
	if prompt == "" {
		return []string{"--uncommitted"}
	}
	// Codex review uses mutually exclusive targets for uncommitted changes
	// and custom instructions.
	if stdin {
		return []string{"-"}
	}
	return []string{"--", prompt}
}
