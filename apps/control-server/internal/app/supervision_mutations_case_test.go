package app

import (
	"context"
	"runtime"
	"testing"
)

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
	replacements := []supervisionTextReplacement{{Find: "package main", Replace: "package changed"}}
	partial := []supervisionEdit{{Path: "src/app.go", BaseSHA256: hash, Replacements: &replacements}}
	if err := validateSupervisionEdits(partial, plan, pc); err != nil {
		t.Fatalf("validated replacement edit rejected: %v", err)
	}
	emptyReplacements := []supervisionTextReplacement{}
	if err := validateSupervisionEdits([]supervisionEdit{{Path: "src/app.go", BaseSHA256: hash, Replacements: &emptyReplacements}}, plan, pc); err == nil {
		t.Fatal("empty replacement list was accepted as an empty full-file write")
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

func TestSupervisionTextReplacementsRequireUniqueAnchors(t *testing.T) {
	content := "before\nvalue := 1\nafter\n"
	updated, err := applySupervisionTextReplacements(content, []supervisionTextReplacement{{Find: "value := 1", Replace: "value := 2"}})
	if err != nil || updated != "before\nvalue := 2\nafter\n" {
		t.Fatalf("replacement failed: %q %v", updated, err)
	}
	if _, err := applySupervisionTextReplacements(content+content, []supervisionTextReplacement{{Find: "value := 1", Replace: "value := 2"}}); err == nil {
		t.Fatal("ambiguous replacement anchor was accepted")
	}
	if _, err := applySupervisionTextReplacements("aaa", []supervisionTextReplacement{{Find: "aa", Replace: "b"}}); err == nil {
		t.Fatal("overlapping replacement anchors were treated as unique")
	}
}

func TestSupervisionTextReplacementResolvesCaseVariantPath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("case-insensitive path semantics are exercised on Windows targets")
	}
	s, _, _, ss, pc := supervisionPlanFixture(t)
	replacements := []supervisionTextReplacement{{Find: "baseline", Replace: "changed"}}
	edits := []supervisionEdit{{Path: "SRC/MAIN.GO", BaseSHA256: supervisionSHA256([]byte("package baseline\n")), Replacements: &replacements}}
	expanded, err := expandSupervisionTextReplacements(edits, func(edit supervisionEdit) ([]byte, error) {
		return s.supervisionRevisionContent(context.Background(), ss.ID, pc.RevisionID, edit.Path)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(expanded) != 1 || expanded[0].Content != "package changed\n" || expanded[0].Replacements != nil {
		t.Fatalf("expanded replacement = %+v", expanded)
	}
}
