package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestProjectBotMediaRoundTrip(t *testing.T) {
	ctx := context.Background()
	root, _ := projectBotGitFixture(t)
	s := projectBotTestServer(t, root)
	s.config.SessionToken = "bot-media-session"
	routes := s.routes()
	call := func(method, path string, body []byte, authorize bool, contentRange string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, bytes.NewReader(body))
		if authorize {
			request.Header.Set("X-Milevia-Session", s.config.SessionToken)
		}
		if contentRange != "" {
			request.Header.Set("Range", contentRange)
		}
		response := httptest.NewRecorder()
		routes.ServeHTTP(response, request)
		return response
	}
	const base = "/api/projects/bot-project/bots"
	var pngData bytes.Buffer
	pixels := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	pixels.SetNRGBA(0, 0, color.NRGBA{B: 212, A: 255})
	if err := png.Encode(&pngData, pixels); err != nil {
		t.Fatal(err)
	}
	upload := call(http.MethodPost, base+"/media?name=receipt.png", pngData.Bytes(), true, "")
	if upload.Code != http.StatusCreated {
		t.Fatalf("upload %d: %s", upload.Code, upload.Body)
	}
	var part projectBotMediaPart
	if err := json.Unmarshal(upload.Body.Bytes(), &part); err != nil || part.MIME != "image/png" {
		t.Fatalf("part %+v %v", part, err)
	}
	message := mustJSON(map[string]any{"clientRequestId": "user-pasted-image", "mediaIds": []string{part.ID}})
	var assignment projectBotAssignment
	for run := 0; run < 2; run++ {
		response := call(http.MethodPost, base+"/assignments", message, true, "")
		var got projectBotAssignment
		if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &got) != nil || got.ID == "" || (run == 1 && got.ID != assignment.ID) {
			t.Fatalf("message %d: %d %s", run, response.Code, response.Body)
		}
		assignment = got
	}
	location := base + "/assignments/" + assignment.ID
	response := call(http.MethodGet, location, nil, true, "")
	var detail projectBotDetail
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &detail) != nil {
		t.Fatalf("detail %d %s", response.Code, response.Body)
	}
	var matched int
	for _, event := range detail.Events {
		for _, attached := range event.Media {
			if attached.ID == part.ID {
				matched++
			}
		}
	}
	if matched != 1 {
		t.Fatalf("got %d instances of pasted attachment", matched)
	}
	mediaPath := location + "/media/" + part.ID
	if got := call(http.MethodGet, mediaPath, nil, false, ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned read: %d", got.Code)
	}
	ticket := call(http.MethodPost, mediaPath+"/ticket", nil, true, "")
	var ticketBody struct {
		URL string `json:"url"`
	}
	if ticket.Code != http.StatusOK || json.Unmarshal(ticket.Body.Bytes(), &ticketBody) != nil {
		t.Fatalf("ticket %d %s", ticket.Code, ticket.Body)
	}
	if got := call(http.MethodGet, ticketBody.URL, nil, false, "bytes=0-7"); got.Code != http.StatusPartialContent || !bytes.Equal(got.Body.Bytes(), pngData.Bytes()[:8]) {
		t.Fatalf("range %d %x", got.Code, got.Body.Bytes())
	}
	if got := call(http.MethodGet, strings.Replace(ticketBody.URL, assignment.ID, uuid.NewString(), 1), nil, false, ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("cross-assignment ticket: %d", got.Code)
	}
	if got := call(http.MethodGet, strings.Replace(mediaPath, "bot-project", "other", 1), nil, true, ""); got.Code != http.StatusNotFound {
		t.Fatalf("cross-project read: %d", got.Code)
	}
	turn := projectBotTurn{Assignment: assignment, ChatThrough: detail.Events[len(detail.Events)-1].ID}
	turn.Assignment.AgentID = projectBotCodexAgent
	input, images, err := loadProjectBotTurnMedia(ctx, s.db, turn, 0, t.TempDir())
	if err != nil || len(images) != 1 || len(input) != 1 || filepath.Base(images[0].Path) != "attachment-01.png" {
		t.Fatalf("Codex media input: %+v %d %v", input, len(images), err)
	}
	turn.Assignment.AgentID = projectBotDefaultAgent
	_, images, err = loadProjectBotTurnMedia(ctx, s.db, turn, 0, t.TempDir())
	if err != nil || len(images) != 1 || images[0].Data == "" {
		t.Fatalf("Claude image input: %d %v", len(images), err)
	}
	frame, err := encodeClaudeUserFrame("describe the blue square", images...)
	if err != nil || !bytes.Contains(frame, []byte(`"media_type":"image/png"`)) {
		t.Fatalf("Claude frame %v %s", err, frame)
	}
}

func TestProjectBotMediaDraftAndJobOwnership(t *testing.T) {
	ctx := context.Background()
	root, _ := projectBotGitFixture(t)
	s := projectBotTestServer(t, root)
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "先建一条对话", RequestID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	if _, err = s.db.ExecContext(ctx, `insert into project_bot_media(id,project_id,draft_assignment,name,mime,size,data,created_at) values(?,'bot-project',?,'demo.mp4','video/mp4',3,x'313233',unixepoch())`, id, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", RequestID: "wrong-draft", MediaIDs: []string{id}}); err == nil {
		t.Fatal("accepted attachment from a different draft")
	}
	if _, err = s.acceptProjectBotMessage(ctx, "bot-project", a.ID, "", projectBotInput{Mode: "chat", RequestID: "video", MediaIDs: []string{id}}); err != nil {
		t.Fatal(err)
	}
	var state string
	if err = s.db.QueryRowContext(ctx, `select state from project_bot_media where id=? and event_id is not null`, id).Scan(&state); err != nil || state != "queued" {
		t.Fatalf("attached media job: %q %v", state, err)
	}
	mediaCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.projectBot = &projectBotRuntime{mediaID: id, mediaAssignment: a.ID, mediaCancel: cancel}
	t.Cleanup(func() { s.projectBot = nil })
	if _, err = s.acceptProjectBotMessage(ctx, "bot-project", a.ID, "", projectBotInput{Mode: "chat", Text: "立即停止", RequestID: "stop"}); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRowContext(ctx, `select state from project_bot_media where id=?`, id).Scan(&state); err != nil || state != "cancelled" || mediaCtx.Err() == nil {
		t.Fatalf("stop did not cancel the media job: %q %v %v", state, err, mediaCtx.Err())
	}
}

func TestProjectBotMediaWorkerGetsOnlyItsSource(t *testing.T) {
	ctx := context.Background()
	root, _ := projectBotGitFixture(t)
	s := projectBotTestServer(t, root)
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "开始对话", RequestID: "start"})
	if err != nil {
		t.Fatal(err)
	}
	var cursor int64
	for _, task := range []string{"login", "export"} {
		id := uuid.NewString()
		if _, err := s.db.ExecContext(ctx, `insert into project_bot_media(id,project_id,draft_assignment,name,mime,size,data,created_at)
values(?,'bot-project',?,?,'text/plain',?,cast(? as blob),unixepoch())`, id, a.ID, task+".txt", len(task), task); err != nil {
			t.Fatal(err)
		}
		if _, err := s.acceptProjectBotMessage(ctx, "bot-project", a.ID, "", projectBotInput{Mode: "chat", Text: task, RequestID: task, MediaIDs: []string{id}}); err != nil {
			t.Fatal(err)
		}
		if err := s.db.QueryRowContext(ctx, `select max(id) from project_bot_events where assignment_id=?`, a.ID).Scan(&cursor); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `insert into project_bot_chat_actions(message_id,action_key,response) values(?,'create_task:fixture',?)`, cursor, projectBotTaskCreated+task); err != nil {
			t.Fatal(err)
		}
	}
	turn := projectBotTurn{Assignment: a, TaskID: "login"}
	parts, _, err := loadProjectBotTurnMedia(ctx, s.db, turn, cursor, t.TempDir())
	if err != nil || len(parts) != 1 || parts[0].Name != "login.txt" || parts[0].Text != "login" {
		t.Fatalf("worker media: %+v %v", parts, err)
	}
}

func TestProjectBotMediaWebPReachesAgent(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	// 4×4 solid-color WebP produced with the bundled FFmpeg build.
	data, err := base64.StdEncoding.DecodeString("UklGRjgAAABXRUJQVlA4ICwAAACQAQCdASoEAAQAAgA0JaACdLoAA5gA/vmTb/+QH/+QH/+QH/8gP+IXeyAwAA==")
	if err != nil {
		t.Fatal(err)
	}
	const name = "screenshot.webp"
	mime := projectBotMediaType(name, data)
	if mime != "image/webp" {
		t.Fatalf("WebP was tagged %q", mime)
	}
	id := uuid.NewString()
	if _, err := s.db.ExecContext(ctx, `insert into project_bot_media(id,project_id,name,mime,size,data,created_at) values(?,'bot-project',?,?,?,?,unixepoch())`, id, name, mime, len(data), data); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", RequestID: "image", MediaIDs: []string{id}})
	if err != nil {
		t.Fatal(err)
	}
	turn := projectBotTurn{Assignment: a, ChatThrough: 100}
	for _, agent := range []string{projectBotCodexAgent, projectBotDefaultAgent} {
		turn.Assignment.AgentID = agent
		_, images, err := loadProjectBotTurnMedia(ctx, s.db, turn, 0, t.TempDir())
		if err != nil || len(images) != 1 || images[0].MediaType != "image/webp" {
			t.Fatalf("%s dropped the WebP attachment: %d images, %v", agent, len(images), err)
		}
	}
}

func TestProjectBotMediaRecording(t *testing.T) {
	for _, audio := range []bool{false, true} {
		label := "silent"
		if audio {
			label = "audio track"
		}
		t.Run(label, func(t *testing.T) { testProjectBotMediaRecording(t, audio) })
	}
}

func testProjectBotMediaRecording(t *testing.T, audio bool) {
	binary := projectBotFFmpeg()
	if binary == "" {
		t.Skip("FFmpeg is not available")
	}
	file := filepath.Join(t.TempDir(), "recording.mp4")
	args := []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=blue:size=96x64:rate=10"}
	if audio {
		args = append(args, "-f", "lavfi", "-i", "anullsrc=channel_layout=mono:sample_rate=16000", "-c:a", "aac")
	}
	cmd := exec.Command(binary, append(args, "-t", "1", "-c:v", "mpeg4", file)...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v %s", err, output)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got := projectBotMediaType("recording.mp4", data); got != "video/mp4" {
		t.Fatalf("sniffed %s", got)
	}
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	id := uuid.NewString()
	if _, err = s.db.ExecContext(ctx, `insert into project_bot_media(id,project_id,name,mime,size,data,created_at) values(?,'bot-project','recording.mp4','video/mp4',?,?,unixepoch())`, id, len(data), data); err != nil {
		t.Fatal(err)
	}
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "chat", Text: "检查录屏", RequestID: "video-queue", MediaIDs: []string{id}})
	if err != nil {
		t.Fatal(err)
	}
	if !s.runNextProjectBotMedia(&projectBotRuntime{}) {
		t.Fatal("queued recording was not claimed")
	}
	var analysis, state, detail string
	var raw []byte
	err = s.db.QueryRowContext(ctx, `select analysis,frames,state,error from project_bot_media where id=?`, id).Scan(&analysis, &raw, &state, &detail)
	var frames []projectBotFrame
	wantState := "ready"
	if audio {
		wantState = "partial"
	}
	if err != nil || state != wantState || analysis == "" || json.Unmarshal(raw, &frames) != nil || len(frames) == 0 || frames[0].Seconds != 0 {
		t.Fatalf("recording: %q %q %q %v bytes=%d", state, detail, analysis, err, len(raw))
	}
	if !audio && (strings.Contains(analysis, "转写") || detail != "") {
		t.Fatalf("silent recording reported missing transcription: %q %q", analysis, detail)
	}
	if audio {
		endpoint := "/api/projects/bot-project/bots/assignments/" + a.ID + "/media/" + id + "/analysis"
		routes := s.routes()
		res := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"action":"retry"}`))
		routes.ServeHTTP(res, req)
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "queued") {
			t.Fatalf("retry partial analysis: %d %s", res.Code, res.Body.String())
		}
		res = httptest.NewRecorder()
		routes.ServeHTTP(res, httptest.NewRequest(http.MethodGet, endpoint, nil))
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"state":"queued"`) {
			t.Fatalf("read retry status: %d %s", res.Code, res.Body.String())
		}
		res = httptest.NewRecorder()
		routes.ServeHTTP(res, httptest.NewRequest(http.MethodGet, strings.Replace(endpoint, a.ID, uuid.NewString(), 1), nil))
		if res.Code != http.StatusNotFound {
			t.Fatalf("read analysis through a different assignment: %d", res.Code)
		}
	}
}

func TestProjectBotMediaCombinedCheckRecapturesMissingArtifact(t *testing.T) {
	if _, err := exec.LookPath("node.exe"); err != nil {
		t.Skip("requires local Node")
	}
	ctx := context.Background()
	s, a := projectBotPendingResult(t, `{"program":"cmd","args":["/c","exit 0"]}`)
	final := claimProjectBotRegressionTurn(t, s)
	project, err := s.getProjectByID(ctx, a.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project.Path, "README.md"), []byte("baseline\n"), 0600); err != nil {
		t.Fatal(err)
	}
	revision, err := s.prepareProjectBotBaseline(ctx, project, final.Assignment, final)
	if err != nil {
		t.Fatal(err)
	}
	b := projectBotBridge{server: s, turn: final, project: project, revision: revision, ctx: ctx}
	var pixels bytes.Buffer
	if err := png.Encode(&pixels, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	const output = "verification.png"
	script := `const fs=require('node:fs');require('node:assert/strict').equal(fs.readFileSync('component.txt','utf8').trim(),'updated component');fs.writeFileSync('` + output + `',Buffer.from('` + base64.StdEncoding.EncodeToString(pixels.Bytes()) + `','base64'));`
	command := projectBotCheckCommand{Program: "node", Args: []string{"-e", script}}
	if reply, err := b.verifyProjectBotResult(ctx, "goal-task", command); err != nil || !strings.Contains(reply, "passed") {
		t.Fatalf("first verify: %q %v", reply, err)
	}
	command.MediaPath = output
	if reply, err := b.verifyProjectBotResult(ctx, "goal-task", command); err != nil || !strings.Contains(reply, "已在对话中发布") {
		t.Fatalf("capture after cached check: %q %v", reply, err)
	}
	if reply, err := b.verifyProjectBotResult(ctx, "goal-task", command); err != nil || !strings.Contains(reply, "已有检查回执") {
		t.Fatalf("reuse captured check: %q %v", reply, err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `select count(*) from project_bot_media m join project_bot_events e on e.id=m.event_id where e.assignment_id=? and e.result_version=? and m.name=?`, a.ID, final.Assignment.Result, output).Scan(&count); err != nil || count != 1 {
		t.Fatalf("captured %d artifacts (%v)", count, err)
	}
}

func TestProjectBotMediaCredential(t *testing.T) {
	ctx := context.Background()
	s := projectBotTestServer(t, t.TempDir())
	if err := s.saveProjectBotMediaSecret(ctx, "bot-project", "fixture-media-key"); err != nil {
		t.Fatal(err)
	}
	key, err := s.projectBotMediaSecret(ctx, "bot-project")
	if err != nil || key != "fixture-media-key" {
		t.Fatal("media credential failed round trip")
	}
	var matches int
	if err := s.db.QueryRowContext(ctx, `select count(*) from profile_secrets where ciphertext like '%fixture-media-key%'`).Scan(&matches); err != nil || matches != 0 {
		t.Fatal("media credential was not encrypted")
	}
	if err = s.saveProjectBotMediaSecret(ctx, "bot-project", ""); err != nil {
		t.Fatal(err)
	}
	if key, err = s.projectBotMediaSecret(ctx, "bot-project"); err != nil || key != "" {
		t.Fatal("removed credential is still active")
	}
}

func TestProjectBotMediaVerificationArtifact(t *testing.T) {
	if _, err := exec.LookPath("node.exe"); err != nil {
		t.Skip("Node is required for the isolated verification fixture")
	}
	root, revision := projectBotGitFixture(t)
	s := projectBotTestServer(t, root)
	ctx := context.Background()
	a, err := s.acceptProjectBotMessage(ctx, "bot-project", "", "", projectBotInput{Mode: "code", Text: "生成测试截图", RequestID: "artifact"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, `update project_bot_assignments set revision=? where id=?`, revision, a.ID); err != nil {
		t.Fatal(err)
	}
	project, err := s.getProjectByID(ctx, a.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *projectBotBridge {
		t.Helper()
		turn, err := s.claimProjectBotTurn(ctx)
		if err != nil || turn.ID == "" {
			t.Fatalf("claim: %+v %v", turn, err)
		}
		return &projectBotBridge{server: s, turn: turn, project: project, revision: revision, ctx: ctx}
	}
	planner := claim()
	if _, err = planner.applyTool(ctx, "create_task", "截图验收", "运行生成截图的验证", "", 1, "code", nil); err != nil {
		t.Fatal(err)
	}
	if err = s.finishProjectBotTurn(ctx, planner.turn, "", true, nil); err != nil {
		t.Fatal(err)
	}
	worker := claim()
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	source := `require('node:fs').writeFileSync('verification.png',Buffer.from('` + base64.StdEncoding.EncodeToString(pngData.Bytes()) + `','base64'));console.log('verification passed');`
	if _, err = worker.saveCodeFile(ctx, "verify-media.cjs", "missing", source, false); err != nil {
		t.Fatal(err)
	}
	output, err := worker.verifyCandidate(ctx, worker.turn.TaskID, projectBotCheckCommand{Program: "node", Args: []string{"verify-media.cjs"}, MediaPath: "verification.png"})
	if err != nil || !strings.Contains(output, "已在对话中发布") {
		t.Fatalf("verification: %v %s", err, output)
	}
	var count int
	if err = s.db.QueryRowContext(ctx, `select count(*) from project_bot_media m join project_bot_events e on e.id=m.event_id and e.assignment_id=?
where m.name='verification.png' and m.mime='image/png' and e.kind='media' and e.task_id=?`, a.ID, worker.turn.TaskID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("verification media: %d %v", count, err)
	}
	if _, err = os.Stat(filepath.Join(root, "verification.png")); !os.IsNotExist(err) {
		t.Fatalf("verification touched the project directory: %v", err)
	}
}
