package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInsightReverifyRequiresReasonToInvalidate(t *testing.T) {
	server := newTestServer(t)
	projectID := insightTestProject(t, server)
	finding := insightCompletionSeed(t, server, projectID, "finding", "仍需处理")
	const unjustified = `{"findings":[{"index":1,"status":"invalid","reason":"  "}]}`
	runner := &insightScriptRunner{outputs: []string{unjustified, unjustified}}
	server.runner = runner
	insightSafetyRequest(t, server, http.MethodPost, projectID, "/verify", `{"agent":"claude-code"}`, http.StatusAccepted)
	server.insightWG.Wait()

	resp := insightSafetyList(t, server, projectID)
	if runner.calls != 2 || len(resp.Invalidated) != 0 || len(resp.Findings) != 1 ||
		resp.Findings[0].ID != finding.ID || resp.Findings[0].VerificationResult != insightVerifyFailed {
		t.Fatalf("blank reason should be retried and keep the card open: calls=%d response=%+v", runner.calls, resp)
	}
}

func TestInsightReverifyWriteFailureRollsBackBatch(t *testing.T) {
	server := newTestServer(t)
	projectID := insightTestProject(t, server)
	insightCompletionSeed(t, server, projectID, "first", "第一条")
	insightCompletionSeed(t, server, projectID, "second", "第二条")
	if _, err := server.db.Exec(`create trigger fail_insight_verdict before update of verification_result on project_insights
		when new.id='second' and new.verification_result='valid' begin select raise(abort, 'injected verdict write failure'); end`); err != nil {
		t.Fatal(err)
	}
	server.runner = &insightScriptRunner{outputs: []string{
		`{"findings":[{"index":1,"status":"valid","reason":"仍成立"},{"index":2,"status":"valid","reason":"仍成立"}]}`,
	}}
	insightSafetyRequest(t, server, http.MethodPost, projectID, "/verify", `{"agent":"claude-code","findingIds":["first","second"]}`, http.StatusAccepted)
	server.insightWG.Wait()

	resp := insightSafetyList(t, server, projectID)
	if resp.Verification == nil || resp.Verification.Status != insightScanFailed || !strings.Contains(resp.Verification.Error, "写入") {
		t.Fatalf("write failure must be visible in the run result: %+v", resp.Verification)
	}
	if len(resp.Findings) != 2 {
		t.Fatalf("want both cards, got %d", len(resp.Findings))
	}
	for _, finding := range resp.Findings {
		if finding.VerificationResult != insightVerifyFailed || !strings.Contains(finding.VerificationNote, "写入") {
			t.Errorf("batch must roll back and leave cards retryable: %s: %s %s", finding.ID, finding.VerificationResult, finding.VerificationNote)
		}
	}
}

func TestInsightReverifyCanRetryWhenFailureCleanupAlsoFails(t *testing.T) {
	server := newTestServer(t)
	projectID := insightTestProject(t, server)
	finding := insightCompletionSeed(t, server, projectID, "finding", "复核结果待确认")
	if _, err := server.db.Exec(`create trigger fail_verdict_and_cleanup before update of verification_result on project_insights
		when new.verification_result in ('valid','failed') begin select raise(abort, 'injected write failure'); end`); err != nil {
		t.Fatal(err)
	}
	const valid = `{"findings":[{"index":1,"status":"valid","reason":"仍成立"}]}`
	server.runner = &insightScriptRunner{outputs: []string{valid, valid}}
	insightSafetyRequest(t, server, http.MethodPost, projectID, "/verify", `{"agent":"claude-code"}`, http.StatusAccepted)
	server.insightWG.Wait()
	resp := insightSafetyList(t, server, projectID)
	if resp.Verification == nil || resp.Verification.Status != insightScanFailed || len(resp.Findings) != 1 ||
		resp.Findings[0].VerificationResult != insightVerifyPending || !resp.Findings[0].VerificationInterrupted {
		t.Fatalf("pending card without a worker needs a retry state: %+v", resp)
	}
	insightSafetyRequest(t, server, http.MethodPost, projectID, "/"+finding.ID+"/to-task", "", http.StatusConflict)
	if _, err := server.db.Exec(`drop trigger fail_verdict_and_cleanup`); err != nil {
		t.Fatal(err)
	}
	insightSafetyRequest(t, server, http.MethodPost, projectID, "/verify", `{"agent":"claude-code","findingIds":["finding"]}`, http.StatusAccepted)
	server.insightWG.Wait()
	resp = insightSafetyList(t, server, projectID)
	if resp.Verification == nil || resp.Verification.Status != insightScanCompleted || len(resp.Findings) != 1 ||
		resp.Findings[0].VerificationResult != insightVerifyValid || resp.Findings[0].VerificationInterrupted {
		t.Fatalf("retry did not restore a normal result: %+v", resp)
	}
}

func TestInsightListUsesRunOrderWhenClockGoesBack(t *testing.T) {
	server := newTestServer(t)
	projectID := insightTestProject(t, server)
	finding := insightCompletionSeed(t, server, projectID, "finding", "正在复核的建议")
	now := time.Now().UTC()
	server.setInsightVerification(context.Background(), projectID, finding.ID, insightVerifyPending, "", now)
	// Wall-clock timestamps may run backwards across two successive runs.
	if _, err := server.db.Exec(`insert into project_insight_verification_runs
		(id,project_id,status,message,total_count,processed_count,created_at)
		values ('earlier-run',?,'failed','old failure',1,1,?), ('active-run',?,'running','checking',1,0,?)`,
		projectID, now.Add(time.Hour), projectID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.db.Exec(`insert into project_insight_scans (id,project_id,status,created_at)
		values ('earlier-scan',?,'completed',?), ('active-scan',?,'running',?)`, projectID, now.Add(time.Hour), projectID, now); err != nil {
		t.Fatal(err)
	}
	resp := insightSafetyList(t, server, projectID)
	if resp.Verification == nil || resp.Verification.ID != "active-run" || resp.Verification.Status != insightScanRunning {
		t.Fatalf("expected the active run and its controls, got %+v", resp.Verification)
	}
	if len(resp.Findings) != 1 || resp.Findings[0].VerificationInterrupted {
		t.Fatalf("active verification must not be shown as interrupted: %+v", resp.Findings)
	}
	if resp.Scan == nil || resp.Scan.ID != "active-scan" || resp.Scan.Status != insightScanRunning {
		t.Fatalf("expected the active scan and its controls, got %+v", resp.Scan)
	}
	server.finishInsightVerificationRun(context.Background(), "active-run", insightScanCompleted, "验证完成", 1)
	if _, err := server.db.Exec(`update project_insight_scans set status='completed' where id='active-scan'`); err != nil {
		t.Fatal(err)
	}
	resp = insightSafetyList(t, server, projectID)
	if resp.Verification == nil || resp.Verification.ID != "active-run" || resp.Verification.Status != insightScanCompleted {
		t.Fatalf("expected result from the run that just finished, got %+v", resp.Verification)
	}
	if resp.Scan == nil || resp.Scan.ID != "active-scan" || resp.Scan.Status != insightScanCompleted {
		t.Fatalf("expected result from the scan that just finished, got %+v", resp.Scan)
	}
}

func TestInsightAcceptsLongRelativeFileHint(t *testing.T) {
	projectPath := t.TempDir()
	relativePath := strings.Repeat("nested-directory/", 65) + "target.txt"
	absolutePath := filepath.Join(projectPath, filepath.FromSlash(relativePath))
	if err := os.MkdirAll(filepath.Dir(absolutePath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(absolutePath, []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"findings": []pendingInsight{{
		Type: "bug", Title: "候选问题", Summary: "影响", FileHint: relativePath,
		Evidence: "代码依据", AcceptanceCriteria: "检查步骤",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := parseInsightScanCandidates(string(raw), scanOpts{})
	if err != nil || len(candidates) != 1 || candidates[0].FileHint != relativePath {
		t.Fatalf("valid file hint was rejected: candidates=%d err=%v", len(candidates), err)
	}
}

func TestInsightWorkspaceRevisionTracksWorkBeforeFirstCommit(t *testing.T) {
	server := newTestServer(t)
	path := t.TempDir()
	project := Project{Path: path, Runner: server.localRunnerID()}
	ctx := context.Background()
	if snapshot, err := server.insightWorkspaceRevision(ctx, project); err != nil || snapshot.Available {
		t.Fatalf("ordinary directory: %+v, %v", snapshot, err)
	}
	runGitForTest(t, path, "init")
	file := filepath.Join(path, "sample.txt")
	write := func(value string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	revision := func() insightWorkspaceRevision {
		t.Helper()
		snapshot, err := server.insightWorkspaceRevision(ctx, project)
		if err != nil || !snapshot.Available || snapshot.RepoSHA != "" {
			t.Fatalf("new repository without a commit: %+v, %v", snapshot, err)
		}
		return snapshot
	}
	assertChanged := func(before insightWorkspaceRevision) {
		t.Helper()
		if unchanged, err := server.insightWorkspaceUnchanged(ctx, project, before); err != nil || unchanged {
			t.Fatalf("edit was missed: unchanged=%t err=%v", unchanged, err)
		}
	}
	write("untracked original\n")
	before := revision()
	if unchanged, err := server.insightWorkspaceUnchanged(ctx, project, before); err != nil || !unchanged {
		t.Fatalf("untouched new repository should match its snapshot: %t %v", unchanged, err)
	}
	write("untracked changed\n")
	assertChanged(before)
	runGitForTest(t, path, "update-index", "--add", "sample.txt")
	before = revision()
	write("staged replacement\n")
	runGitForTest(t, path, "update-index", "sample.txt")
	assertChanged(before)
	before = revision()
	write("unstaged edit\n")
	assertChanged(before)
	if err := os.WriteFile(filepath.Join(path, ".gitattributes"), []byte("sample.txt diff=insight-test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGitForTest(t, path, "config", "diff.insight-test.textconv", "printf identical")
	before = revision()
	write("second unstaged edit\n")
	assertChanged(before)
}

func TestInsightDeleteOpenRequiresSameConfirmedCards(t *testing.T) {
	server := newTestServer(t)
	projectID := insightTestProject(t, server)
	first := insightCompletionSeed(t, server, projectID, "first", "原建议")
	confirmed := insightSafetyList(t, server, projectID)
	if confirmed.OpenCount != 1 || confirmed.OpenRevision == "" {
		t.Fatalf("missing scope confirmation: %+v", confirmed)
	}
	insightSafetyRequest(t, server, http.MethodPost, projectID, "/"+first.ID+"/dismiss", "", http.StatusOK)
	insightCompletionSeed(t, server, projectID, "second", "新增建议")
	deleteBody := func(revision string) string {
		t.Helper()
		body, err := json.Marshal(insightDeleteRequest{Scope: insightDeleteScopeOpen, ExpectedOpenRevision: revision})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	insightSafetyRequest(t, server, http.MethodPost, projectID, "/delete", deleteBody(confirmed.OpenRevision), http.StatusConflict)
	current := insightSafetyList(t, server, projectID)
	if current.OpenCount != confirmed.OpenCount || len(current.Findings) != 1 || current.Findings[0].ID != "second" {
		t.Fatalf("new card must survive although the count is unchanged: %+v", current)
	}
	insightCompletionSeed(t, server, projectID, "third", "还有一条新增建议")
	insightSafetyRequest(t, server, http.MethodPost, projectID, "/delete", deleteBody(current.OpenRevision), http.StatusConflict)
	current = insightSafetyList(t, server, projectID)
	if current.OpenCount != 2 {
		t.Fatalf("unexpected target count before reconfirmation: %d", current.OpenCount)
	}
	insightSafetyRequest(t, server, http.MethodPost, projectID, "/delete", deleteBody(current.OpenRevision), http.StatusOK)
	remaining := insightSafetyList(t, server, projectID)
	if remaining.OpenCount != 0 || len(remaining.Dismissed) != 1 || remaining.Dismissed[0].ID != first.ID {
		t.Fatalf("only the reconfirmed scope should be deleted: %+v", remaining)
	}
}

func TestInsightLegacyLongSummaryRemainsEditableAndListsOtherCards(t *testing.T) {
	server := newTestServer(t)
	projectID := insightTestProject(t, server)
	legacy := insightCompletionSeed(t, server, projectID, "legacy", "旧长建议")
	insightCompletionSeed(t, server, projectID, "normal", "普通建议")
	original := strings.Repeat("a", 290<<10)
	if _, err := server.db.Exec(`update project_insights set summary=?, severity='high' where id=?`, original, legacy.ID); err != nil {
		t.Fatal(err)
	}
	resp := insightSafetyList(t, server, projectID)
	if resp.OpenCount != 2 || len(resp.Findings) != 2 || !resp.Findings[0].ContentTruncated || len(resp.Findings[0].Summary) != insightSummaryRunes {
		t.Fatalf("want a bounded preview plus the normal card: total=%d listed=%d", resp.OpenCount, len(resp.Findings))
	}

	patchPath := "/" + legacy.ID
	insightSafetyRequest(t, server, http.MethodPatch, projectID, patchPath, `{"severity":"normal"}`, http.StatusOK)
	insightSafetyRequest(t, server, http.MethodPatch, projectID, patchPath, `{"summary":"`+original+`"}`, http.StatusBadRequest)
	current, ok := server.loadInsightFinding(context.Background(), projectID, legacy.ID)
	if !ok || current.Summary != original || current.Severity != "normal" {
		t.Fatal("partial edit or oversized request changed the stored summary")
	}
	rec := insightSafetyRequest(t, server, http.MethodPatch, projectID, patchPath, `{"summary":"用户主动替换为短说明"}`, http.StatusOK)
	updated := insightDecode[InsightFinding](t, rec, http.StatusOK)
	if updated.ContentTruncated || updated.Summary != "用户主动替换为短说明" {
		t.Fatalf("shortening a legacy card should make the full card visible: %+v", updated)
	}
}

func insightSafetyList(t *testing.T, server *Server, projectID string) insightsResponse {
	t.Helper()
	return insightDecode[insightsResponse](t, insightSafetyRequest(t, server, http.MethodGet, projectID, "", "", http.StatusOK), http.StatusOK)
}

func insightSafetyRequest(t *testing.T, server *Server, method, projectID, suffix, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	server.routes().ServeHTTP(rec, httptest.NewRequest(method, "/api/projects/"+projectID+"/insights"+suffix, strings.NewReader(body)))
	if rec.Code != want {
		t.Fatalf("%s %s: status = %d, want %d, body=%s", method, suffix, rec.Code, want, truncateInsightLog(rec.Body.String(), 1000))
	}
	return rec
}
