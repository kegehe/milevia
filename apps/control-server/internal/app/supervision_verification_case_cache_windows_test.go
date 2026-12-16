//go:build windows

package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSupervisionNativeVerificationCommandResolvesPnpmEntry(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	for _, script := range []string{"bin/pnpm.cjs", "bin/pnpm.mjs"} {
		t.Run(filepath.Base(script), func(t *testing.T) {
			dir := t.TempDir()
			binDir := filepath.Join(dir, "npm-global")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(binDir, "pnpm.cmd"), []byte("@echo off"), 0o644); err != nil {
				t.Fatal(err)
			}
			entry := filepath.Join(binDir, "node_modules", "pnpm", filepath.FromSlash(script))
			if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(entry, []byte("// entry"), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+filepath.Dir(node))
			binary, args, err := supervisionNativeVerificationCommand("pnpm", []string{"test"})
			if err != nil || binary != node || len(args) != 2 || args[0] != entry || args[1] != "test" {
				t.Fatalf("pnpm entry not resolved: binary=%q args=%q err=%v", binary, args, err)
			}
		})
	}
}

// 用真实 Node 验证跑一遍检查：验证 cwd 保留磁盘大小写（pnpm 等符号链接按原始大小写
// 解析，小写 cwd 会让 Node/Vite 加载两份依赖），且测试运行写入 node_modules/.vite
// 缓存不会把刚得到的证据判成“环境变化”。
func TestSupervisionVerificationPreservesWorkspaceCaseAndIgnoresViteCache(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	s, p, taskID, ss, now := supervisionFixture(t, defaultSupervisionBudget())
	ctx := context.Background()
	if err := os.MkdirAll(filepath.Join(p.Path, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeSupervisionSourceForTest(t, p.Path, "MixedCaseDir/src/check.cjs", `const fs = require('node:fs');
const path = require('node:path');
if (path.basename(process.cwd()) !== 'MixedCaseDir') {
  console.error('unexpected cwd=' + process.cwd());
  process.exit(2);
}
const cacheDir = path.join(process.cwd(), '..', 'node_modules', '.vite', 'vitest', 'hash');
fs.mkdirSync(cacheDir, { recursive: true });
fs.writeFileSync(path.join(cacheDir, 'results.json'), JSON.stringify({ duration: Date.now() }));
const output = Buffer.from('cwd-ok\n\n检查完成\n');
const cut = output.indexOf(Buffer.from('检')) + 1;
process.stdout.write(output.subarray(0, cut), () => {
  setTimeout(() => process.stdout.write(output.subarray(cut)), 30);
});
`)
	if _, err := s.db.Exec(`update supervision_sessions set scheduler_agent_id='claude-code' where id=?`, ss.ID); err != nil {
		t.Fatal(err)
	}
	ss = startSupervisionForTest(t, s, ss.ID, now)
	pc, err := s.captureSupervisionProjectContext(ctx, ss.ID, ss.StateVersion)
	if err != nil {
		t.Fatal(err)
	}
	plan := validSupervisionPlanActionForTest(ss, taskID, pc)
	plan.Plan.Scope = []string{"MixedCaseDir/src"}
	applyWorkflowActionForTest(t, s, ss.ID, plan)
	check := supervisionCheck{ID: "mixed-case-cache", AcceptanceIDs: []string{"behavior"}, Program: "node", Args: []string{"src/check.cjs"}, Directory: "MixedCaseDir", TimeoutMillis: 30000}
	action := supervisionWorkflowAction{Type: "request_verification", SessionID: ss.ID, TaskID: taskID, RequirementsRevision: 1, PlanRevision: 1, ContextID: pc.ID, Checks: []supervisionCheck{check}}
	applyWorkflowActionForTest(t, s, ss.ID, action)
	permit, deadline := workflowPermitForTest(t, s, ss.ID)
	if err := s.executeSupervisionVerification(ctx, permit, deadline); err != nil {
		t.Fatal(err)
	}
	var passed bool
	var raw string
	if err := s.db.QueryRow(`select passed,details from supervision_evidence where execution_id=?`, permit.Decision.ExecutionID).Scan(&passed, &raw); err != nil {
		t.Fatal(err)
	}
	var result supervisionCheckResult
	const wantOutput = "cwd-ok\n\n检查完成\n"
	if err := json.Unmarshal([]byte(raw), &result); err != nil || !passed || result.ExitCode != 0 || result.NotExecuted || result.Interrupted || result.Environment == "" || result.Stdout != wantOutput {
		t.Fatalf("verification should pass with preserved cwd and ignored vite cache: passed=%v result=%+v err=%v", passed, result, err)
	}
	var streamed string
	if err := s.db.QueryRow(`select coalesce(group_concat(text,''),'') from (
		select json_extract(payload,'$.text') as text from events where run_id=? and type='verification.output' and json_extract(payload,'$.stream')='stdout' order by rowid
	)`, permit.RunID).Scan(&streamed); err != nil || streamed != wantOutput {
		t.Fatalf("verification stream=%q want=%q err=%v", streamed, wantOutput, err)
	}
	before := supervisionSessionForTest(t, s, ss.ID)
	if err := s.refreshSupervisionEvidenceEnvironments(ctx, ss.ID); err != nil {
		t.Fatal(err)
	}
	if after := supervisionSessionForTest(t, s, ss.ID); after.StateVersion != before.StateVersion {
		t.Fatalf("vite cache write invalidated fresh verification evidence: before=%d after=%d", before.StateVersion, after.StateVersion)
	}
}
