package app

import (
	"path"
	"strings"
)

// Interpret a target path using the target platform, never the controller's
// filepath rules. Linux paths must remain valid when the controller is Windows.
func isAbsoluteTargetPath(targetOS, value string) bool {
	if value == "" || len(value) > 4096 || strings.ContainsAny(value, "\x00\r\n") {
		return false
	}
	switch targetOS {
	case "linux":
		return path.IsAbs(value)
	case "windows":
		p := strings.ReplaceAll(value, `/`, `\`)
		if len(p) >= 3 && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) && p[1:3] == `:\` {
			return true
		}
		if strings.HasPrefix(p, `\\`) && !strings.HasPrefix(p, `\\?\`) && !strings.HasPrefix(p, `\\.\`) {
			parts := strings.Split(strings.TrimPrefix(p, `\\`), `\`)
			return len(parts) >= 3 && parts[0] != "" && parts[1] != "" && parts[2] != ""
		}
	}
	return false
}
