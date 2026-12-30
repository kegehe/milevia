//go:build !windows

package app

import (
	"context"
	"errors"
)

func projectBotCodeAvailable() bool              { return false }
func cleanupProjectBotCheckSandbox(string) error { return nil }

func projectBotCargoPreflight(context.Context) error {
	return errProjectBotPreflight
}

func runProjectBotSandboxedCheck(context.Context, string, string, string, projectBotCheckCommand, ...func(string)) (string, string, bool, error) {
	return "", "", true, errors.New("代码验证沙箱目前只支持 Windows")
}
