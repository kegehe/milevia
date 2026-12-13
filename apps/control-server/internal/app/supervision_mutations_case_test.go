package app

import "testing"

// 大小写不敏感的目标上，范围、原始版本查找和写入结果比对必须按同一语义折叠：
// Agent 写出的大小写与磁盘上的大小写只差大小写时不应被判成越界或未授权。
func TestSupervisionEditsFollowManifestCaseSemantics(t *testing.T) {
	content := "package main\n"
	hash := supervisionSHA256([]byte(content))
	manifest := supervisionWorkspaceManifest{Policy: supervisionSnapshotPolicy, TargetOS: "windows", Entries: []supervisionSnapshotEntry{{Path: "src/app.go", Kind: "file", SHA256: hash}}}
	pc := supervisionProjectContext{Manifest: manifest}
	plan := supervisionTaskPlan{Goal: "case", Scope: []string{"src/App.go"}, Acceptance: []supervisionAcceptancePoint{{ID: "check", Requirement: "expected", Kind: "command", Verification: "run", Critical: true}}, Environment: []string{"runtime"}, Review: []string{"inspect"}}
	edits := []supervisionEdit{{Path: "src/app.go", BaseSHA256: hash, Content: "package other\n"}}
	if err := validateSupervisionEdits(edits, plan, pc); err != nil {
		t.Fatalf("case-variant edit rejected on a case-insensitive target: %v", err)
	}
	strict := pc
	strict.Manifest.TargetOS = "linux"
	if err := validateSupervisionEdits(edits, plan, strict); err == nil {
		t.Fatal("case-sensitive target accepted a case-variant scope")
	}
	observed := supervisionCollectedContext{Manifest: manifest}
	after := supervisionCollectedContext{Manifest: supervisionWorkspaceManifest{Policy: supervisionSnapshotPolicy, TargetOS: "windows", Entries: []supervisionSnapshotEntry{{Path: "src/app.go", Kind: "file", SHA256: supervisionSHA256([]byte("package other\n"))}}}}
	if err := validateSupervisionMutationResult(observed, after, edits); err != nil {
		t.Fatalf("result comparison on a case-insensitive target: %v", err)
	}
}
