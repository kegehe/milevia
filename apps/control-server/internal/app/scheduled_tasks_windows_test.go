package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestScheduledTaskValidatesRequestedSkillsInIncompleteScan(t *testing.T) {
	server := newTestServer(t)
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	project := Project{Path: t.TempDir(), Runner: server.localRunnerID()}
	makeSkillTree(t, project.Path, ".agents/skills", "requested-skill", "Readable skill", false)
	makeSkillTree(t, project.Path, ".codex/skills", "locked-skill", "Unreadable skill", false)
	name, err := windows.UTF16PtrFromString(filepath.Join(project.Path, ".codex", "skills", "locked-skill", skillFile))
	if err != nil {
		t.Fatal(err)
	}
	// 只请求 GENERIC_READ 时，Windows 仍允许后续只读打开（实测 os.Open 能成功），
	// 造不出「读不到」；带上 GENERIC_WRITE 且共享模式为 0，后续打开才会触发共享冲突。
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { windows.CloseHandle(handle) })

	ctx := context.Background()
	if err := server.validateScheduledTaskSkills(ctx, project, skillAgentCodex, []string{"requested-skill"}); err != nil {
		t.Fatalf("an unrelated unreadable file prevented validation: %v", err)
	}
	if err := server.validateScheduledTaskSkills(ctx, project, skillAgentCodex, []string{"requested-skill", "locked-skill"}); !errors.Is(err, errScheduledSkillScanUnavailable) {
		t.Fatalf("expected a retry when a requested skill cannot be confirmed: %v", err)
	}
}
