package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestDesktopHandoffTargetBusyAndIdempotency(t *testing.T) {
	s := newTestServer(t)
	seedHandoffProject(t, s, "project")
	seedHandoffConversation(t, s, "conversation", "project", "idle", true)
	if _, err := s.db.Exec(`update projects set runner='wsl-local' where id='project';
		update conversations set agent_runtime_id='wsl-local' where id='conversation'`); err != nil {
		t.Fatal(err)
	}
	dispatched := make(chan AgentRunRequest, 2)
	s.codexRunner = runnerFunc(func(_ context.Context, request AgentRunRequest, _ AgentRunSink) error {
		dispatched <- request
		return nil
	})
	s.wslRunner = s.codexRunner
	handler := s.routes()
	const path = "/api/conversations/conversation/desktop-handoff"
	callPath := func(method, endpoint string, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, endpoint, jsonBody(t, body))
		request.Header.Set("X-Milevia-Session", "desktop-test")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	call := func(method string, body map[string]any) *httptest.ResponseRecorder {
		return callPath(method, path, body)
	}
	if response := call(http.MethodGet, nil); response.Code != http.StatusForbidden {
		t.Fatalf("unconfigured API accepted a desktop request: %d", response.Code)
	}
	s.config.SessionToken = "desktop-test"
	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, path, nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("accepted a request without the desktop session: %d", unauthorized.Code)
	}
	var target desktopHandoffTarget
	response := call(http.MethodGet, nil)
	if err := json.Unmarshal(response.Body.Bytes(), &target); err != nil || response.Code != http.StatusOK || target.ProjectID != "project" {
		t.Fatalf("target status=%d body=%s err=%v", response.Code, response.Body, err)
	}
	input := map[string]any{"clientRequestId": uuid.NewString(), "content": "排查预览报错", "target": target}
	changed := target
	changed.Path += ".other"
	input["target"] = changed
	if response := call(http.MethodPost, input); response.Code != http.StatusConflict {
		t.Fatalf("accepted a changed target: %d %s", response.Code, response.Body)
	}
	input["target"] = target
	if _, err := s.db.Exec(`update conversations set status='running' where id='conversation'`); err != nil {
		t.Fatal(err)
	}
	if response := call(http.MethodPost, input); response.Code != http.StatusConflict {
		t.Fatalf("accepted busy conversation: %d %s", response.Code, response.Body)
	}
	if _, err := s.db.Exec(`update conversations set status='idle' where id='conversation'`); err != nil {
		t.Fatal(err)
	}
	// The legacy conversation has no workspace row. Its confirmed path is the
	// project root, which the filesystem exposes as the project-shared workspace.
	if target.WorkspaceID != "" {
		t.Fatalf("expected a legacy workspace target: %+v", target)
	}
	const folder = ".milevia-attachments"
	const picture = folder + "/desktop-test.jpg"
	const filesystem = "/api/projects/project/fs"
	const workspaceID = "project-shared:project"
	scope := url.Values{
		"workspaceId":           {workspaceID},
		"expectedRunner":        {target.Runner},
		"expectedWorkspacePath": {target.Path},
	}
	scope.Set("expectedWorkspacePath", target.Path+"-moved")
	if response := callPath(http.MethodPost, filesystem+"/mkdir?"+scope.Encode(), map[string]any{"path": folder}); response.Code != http.StatusConflict {
		t.Fatalf("screenshot saved against a changed workspace path: %d %s", response.Code, response.Body)
	}
	scope.Set("expectedWorkspacePath", target.Path)
	if response := callPath(http.MethodPost, filesystem+"/mkdir?"+scope.Encode(), map[string]any{"path": folder}); response.Code != http.StatusOK {
		t.Fatalf("screenshot folder: %d %s", response.Code, response.Body)
	}
	var screenshot bytes.Buffer
	if err := jpeg.Encode(&screenshot, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	if response := callPath(http.MethodPut, filesystem+"/write?"+scope.Encode(), map[string]any{
		"path": picture, "workspaceId": workspaceID, "content": base64.StdEncoding.EncodeToString(screenshot.Bytes()),
		"encoding": "base64", "createOnly": true,
	}); response.Code != http.StatusOK {
		t.Fatalf("screenshot write: %d %s", response.Code, response.Body)
	}
	input["attachments"] = []MessageAttachment{{Path: picture, MediaType: "image/jpeg"}}
	var runIDs []string
	for range 2 {
		response := call(http.MethodPost, input)
		var receipt struct {
			RunID string `json:"runId"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &receipt); err != nil || response.Code != http.StatusAccepted || receipt.RunID == "" {
			t.Fatalf("status=%d body=%s err=%v", response.Code, response.Body, err)
		}
		runIDs = append(runIDs, receipt.RunID)
	}
	if runIDs[0] != runIDs[1] {
		t.Fatalf("retry started another run: %v", runIDs)
	}
	select {
	case request := <-dispatched:
		if len(request.Attachments) != 1 || request.Attachments[0].Path != picture || request.Attachments[0].MediaType != "image/jpeg" {
			t.Fatalf("screenshot missing from Agent request: %+v", request.Attachments)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("desktop handoff was not dispatched")
	}
	waitForConversationIdle(t, s, "conversation")
	if err := os.Remove(filepath.Join(target.Path, filepath.FromSlash(picture))); err != nil {
		t.Fatal(err)
	}
	receiptPath := path + "?clientRequestId=" + input["clientRequestId"].(string)
	receipt := callPath(http.MethodGet, receiptPath, nil)
	var result struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal(receipt.Body.Bytes(), &result); err != nil || receipt.Code != http.StatusOK || result.RunID != runIDs[0] {
		t.Fatalf("receipt without attachment: status=%d body=%s err=%v", receipt.Code, receipt.Body, err)
	}
	if response := callPath(http.MethodGet, path+"?clientRequestId="+uuid.NewString(), nil); response.Code != http.StatusNotFound || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unknown receipt status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body)
	}
	unauthorized = httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, receiptPath, nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("receipt accessible without a desktop session: %d", unauthorized.Code)
	}
	var runCount int
	if err := s.db.QueryRow(`select count(*) from runs where conversation_id='conversation'`).Scan(&runCount); err != nil || runCount != 1 {
		t.Fatalf("receipt lookup changed the run count to %d: %v", runCount, err)
	}
}
