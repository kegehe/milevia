package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const mediaPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+X2Z0AAAAASUVORK5CYII="

func mediaFixture(t *testing.T) (*agentRunSink, string) {
	t.Helper()
	s := newTestServer(t)
	run := seedConversation(t, s, "p", "c")
	var root string
	if err := s.db.QueryRow("select path from projects where id='p'").Scan(&root); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`insert into conversation_workspaces(id,conversation_id,generation,mode,path,state,created_at) values ('w','c',1,'project_shared',?,'ready',?)`, root, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`update runs set workspace_id='w',workspace_path=? where id=?`, root, run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("update conversations set active_workspace_id='w' where id='c'"); err != nil {
		t.Fatal(err)
	}
	return &agentRunSink{server: s, runID: run, conversationID: "c", projectID: "p"}, root
}

func TestConversationMediaPaths(t *testing.T) {
	text := "![图](out/%E5%9B%BE.png) [演示](<out/my clip.mp4>) `out/wave.wav`\nC:\\repo\\site.html\n![x](https://example.test/private.png) `../secret.png` /other/out.png\n```sh\nignored.png\n```\n![图](out/图.png)"
	parts := workspaceMediaParts(mediaPaths(text), "w", "C:\\repo", "")
	var names []string
	for _, part := range parts {
		names = append(names, part.Artifact.RelativePath)
	}
	if strings.Join(names, "|") != "out/图.png|out/my clip.mp4|out/wave.wav|site.html" {
		t.Fatalf("paths: %v", names)
	}
	if got := mediaPathInWorkspace("/home/me/project/report.html", `\\wsl$\Ubuntu\home\me\project`); got != "report.html" {
		t.Fatal(got)
	}
	for _, unsafe := range []string{"../leak.png", "..\\leak.png", "/repo2/file.jpg", "data:image/png;base64,a.png", "file://host/x.png", "//host/f.png", "file.svg.js", "a.mp4.exe"} {
		if len(workspaceMediaParts([]string{unsafe}, "w", "/repo", "")) > 0 {
			t.Errorf("unsafe: %q", unsafe)
		}
	}
}

func TestConversationMediaTypes(t *testing.T) {
	if !matchesMediaType("image/svg+xml", []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"></svg>`)) ||
		matchesMediaType("image/svg+xml", []byte("<html><svg/></html>")) {
		t.Fatal("invalid SVG detection")
	}
	if !matchesMediaType("audio/wav", []byte("RIFF0000WAVEfmt ")) {
		t.Fatal("WAV not detected")
	}
	if !matchesMediaType("audio/ogg", []byte("OggS\x00\x02")) || matchesMediaType("audio/ogg", []byte("OggS invalid")) {
		t.Error("incorrect Ogg detection")
	}
}

func TestConversationMediaMarkdown(t *testing.T) {
	text := "````markdown\n```html\nexample.png\n```\n````\n[图](out/shot(1).png)\n[演示](<out/demo (2).mp4>)"
	parts := workspaceMediaParts(mediaPaths(text), "w", "/repo", "")
	if len(parts) != 2 || parts[0].Artifact.RelativePath != "out/shot(1).png" || parts[1].Artifact.RelativePath != "out/demo (2).mp4" {
		t.Fatalf("unexpected paths: %+v", parts)
	}
}

func TestConversationMediaSanitization(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		want       int
	}{
		{"source", `{"type":"assistant","message":{"content":[{"type":"file","source":{"media_type":"image/png","data":"` + mediaPNG + `"}}]}}`, 1},
		{"resource", `{"type":"item.completed","item":{"type":"mcp_tool_call","id":"s","result":{"content":[{"type":"resource","resource":{"uri":"data.png","mimeType":"image/png","blob":"` + mediaPNG + `"}}]}}}`, 1},
		{"user", `{"type":"text","part":{"role":"user","text":"data:image/png;base64,` + mediaPNG + `"}}`, 0},
		{"tool input", `{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"type":"output_image","source":{"data":"` + mediaPNG + `"}}}]}}`, 0},
		{"failure", `{"type":"tool_use","part":{"callID":"s","state":{"status":"failed","attachments":[{"type":"file","data":"` + mediaPNG + `"}]}}}`, 0},
		{"conflicting types", `{"type":"file","role":"assistant","part":{"type":"file","mime":"image/jpeg","url":"data:image/png;base64,` + mediaPNG + `"}}`, 0},
		{"audio", `{"type":"assistant","message":{"content":[{"type":"audio","url":"data:audio/ogg;base64,` + mediaPNG + `"}]}}`, 0},
		{"failed command", `{"type":"item.completed","item":{"type":"command_execution","id":"cmd","exit_code":1,"aggregated_output":"missing.png"}}`, 0},
		{"failed MCP", `{"type":"item.completed","item":{"type":"mcp_tool_call","id":"m","result":{"isError":true,"content":[{"type":"image","data":"` + mediaPNG + `"}]}}}`, 0},
		{"tool result metadata", `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"read","content":[{"type":"image","data":"` + mediaPNG + `"}]}]},"tool_use_result":{"type":"image","file":{"base64":"` + mediaPNG + `","type":"image/png","originalSize":68}}}`, 1},
		{"wrapped data URI", `{"type":"assistant","message":{"content":[{"type":"text","text":"![图](data:image/png;base64,` + mediaPNG[:44] + `\r\n` + mediaPNG[44:] + `)"}]}}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clean, outputs, err := sanitizeAgentOutput([]byte(tc.line))
			leaked := bytes.Contains(clean, []byte(mediaPNG[44:]))
			if err != nil || leaked || len(outputs) != tc.want || tc.want > 0 && (len(outputs[0].images) != 1 || base64.StdEncoding.EncodeToString(outputs[0].images[0].data) != mediaPNG) {
				t.Fatalf("err=%v, binary in event=%v, media outputs=%d, want %d", err, leaked, len(outputs), tc.want)
			}
		})
	}
	if strings.Contains(opencodeDiagnostic("error data:image/png;base64,"+mediaPNG), mediaPNG) {
		t.Error("binary in diagnostic")
	}
	if got := redactAgentOutputText("![plot](data:image/png;base64," + mediaPNG + ")\nSummary"); got != "![plot]([REDACTED_IMAGE])\nSummary" {
		t.Error("normal text after media was lost")
	}
}

func TestConversationMediaCursorToolStatus(t *testing.T) {
	sink, _ := mediaFixture(t)
	frame := `{"type":"tool_call","subtype":"completed","call_id":"shot","tool_call":{"tool":{"case":"shellToolCall","value":{"args":{"command":"render"},"result":{"result":{"case":"success","value":{"exitCode":1,"stdout":"missing.png","stderr":"failed"}}}}}}}`
	success := strings.NewReplacer("missing.png", "plot.png", "shot", "plot", `"exitCode":1`, `"exitCode":0`).Replace(frame)
	readCursorJSONL(strings.NewReader(frame+"\n"+success+"\n"+success), sink, newOpenCodeCompletion())
	for id, want := range map[string]int{"shot": 0, "plot": 1} {
		var n int
		if err := sink.server.db.QueryRow(`select count(*) from messages where json_extract(parts,'$[0].toolUseId')=?`, id).Scan(&n); err != nil || n != want {
			t.Errorf("cursor %s: got %d, want %d: %v", id, n, want, err)
		}
	}
}

func TestConversationMediaFileURL(t *testing.T) {
	parts := workspaceMediaParts(mediaPaths("[plot](file:///repo/out/plot%2520v1.png)"), "w", "/repo", "")
	if len(parts) != 1 || parts[0].Artifact.RelativePath != "out/plot%20v1.png" {
		t.Fatalf("file URI decoded more than once: %v", parts)
	}
	for _, tc := range []struct{ name, root, want string }{
		{"file:///C:/repo/out/My%20plot.png", "C:/repo", "out/My plot.png"},
		{"file:///home/me/repo/plot%23v2.svg", `\\wsl$\Ubuntu\home\me\repo`, "plot#v2.svg"},
		{"file:///repo/out/%E5%9B%BE.png?download=1", "/repo", "out/图.png"},
		{"file:///repo/%2e%2e/out.png", "/repo", ""},
		{"file://server/share/out.png", "/repo", ""},
		{"out/plot%20v1.png", "/repo", "out/plot%20v1.png"},
	} {
		if got := mediaPathInWorkspace(tc.name, tc.root); got != tc.want {
			t.Errorf("file %q resolved to %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestConversationMediaLongSVG(t *testing.T) {
	sink, root := mediaFixture(t)
	data := []byte(`<?xml version="1.0"?><!--` + strings.Repeat("generated by plotter ", 32) + `--><svg xmlns="http://www.w3.org/2000/svg"><text>plot</text></svg>`)
	if err := os.WriteFile(filepath.Join(root, "chart.svg"), data, 0600); err != nil {
		t.Fatal(err)
	}
	sink.AssistantText("chart.svg", "")
	var id, raw string
	if err := sink.server.db.QueryRow("select id,parts from messages").Scan(&id, &raw); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	sink.server.routes().ServeHTTP(w, httptest.NewRequest("GET", "/api/conversations/c/media?messageId="+id+"&artifactId="+decodeMediaParts(raw)[0].Artifact.ID, nil))
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), data) || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("long SVG preview: status %d, content type %s", w.Code, w.Header().Get("Content-Type"))
	}
}

func TestConversationMediaSplitDelta(t *testing.T) {
	server, sink := newAssistantDeltaTestSink(t)
	lines := []string{`{"type":"stream_event","event":{"type":"message_start","message":{"id":"reply"}}}`}
	for _, text := range []string{"See ![plot](data:im", "age/png;base64,", mediaPNG, ")"} {
		lines = append(lines, `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"`+text+`"}}}`)
	}
	lines = append(lines, `{"type":"assistant","message":{"content":[{"type":"text","text":"See ![plot](data:image/png;base64,`+mediaPNG+`)"}]}}`)
	for _, line := range lines {
		(&claudeCLIRunner{}).readOutput(strings.NewReader(line), sink)
		sink.flushAssistantDelta()
	}
	sink.SetAssistantMessageID("next")
	sink.AssistantDelta("normal reply")
	var leaked, next, images int
	if err := server.db.QueryRow(`select count(*) from remote_outbox where instr(cast(payload as text),?)>0`, mediaPNG).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if err := server.db.QueryRow(`select count(*) from remote_outbox where type='assistant.delta' and instr(cast(payload as text),'normal reply')>0`).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if err := server.db.QueryRow(`select count(*) from media_blobs`).Scan(&images); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 || next != 1 || images != 1 {
		t.Fatalf("binary in outbox=%d, next delta=%d, saved images=%d", leaked, next, images)
	}
}

func TestConversationMediaSnapshotBudget(t *testing.T) {
	sink, _ := mediaFixture(t)
	var names []string
	for i := 0; i < maxMediaParts; i++ {
		names = append(names, strings.Repeat(strings.Repeat("&", 165)+"/", 4)+fmt.Sprint(i)+".png")
	}
	sink.AssistantText("Earlier message", "")
	sink.AssistantText("Files: "+strings.Join(names, " "), "")
	response := httptest.NewRecorder()
	sink.server.remoteSnapshot(response, httptest.NewRequest("GET", "/api/remote/snapshot", nil))
	var snapshot remoteSnapshot
	if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, project := range snapshot.Projects {
		if project.ID != "p" || len(project.Conversations) == 0 {
			continue
		}
		messages := project.Conversations[0].Messages
		if len(messages) != 2 || !strings.HasPrefix(messages[1].Content, "Files: ") || len(messages[1].Parts) == 0 {
			t.Fatalf("newest media crowded out snapshot: %d messages", len(messages))
		}
		return
	}
	t.Fatal("project missing from snapshot")
}

func TestConversationMediaOpenCodeSnapshots(t *testing.T) {
	sink, _ := mediaFixture(t)
	frame := `{"type":"tool_use","part":{"callID":"shot","tool":"screenshot","state":{"status":"completed","attachments":[{"type":"file","mime":"image/png","url":"data:image/png;base64,` + mediaPNG + `"}]}}}`
	second := strings.Replace(strings.Replace(frame, "completed", "done", 1), "shot", "second", 1)
	changed := strings.Replace(frame, mediaPNG, base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nchanged")), 1)
	readOpenCodeJSONL(strings.NewReader(strings.Join([]string{frame, frame, changed, second}, "\n")), sink, newOpenCodeCompletion())
	for id, want := range map[string]int{"shot": 2, "second": 1} {
		var count int
		if err := sink.server.db.QueryRow(`select count(*) from messages where json_extract(parts,'$[0].toolUseId')=?`, id).Scan(&count); err != nil || count != want {
			t.Errorf("%s got %d, want %d: %v", id, count, want, err)
		}
	}
	readOpenCodeJSONL(strings.NewReader(`{"type":"text","part":{"role":"user","text":"user-file.png"}}`), sink, newOpenCodeCompletion())
	var echoed int
	if err := sink.server.db.QueryRow(`select count(*) from messages where role='assistant' and content='user-file.png'`).Scan(&echoed); err != nil || echoed != 0 {
		t.Errorf("user text became assistant media: %v %d", err, echoed)
	}
}

func TestConversationMediaTextAssembly(t *testing.T) {
	sink, _ := mediaFixture(t)
	check := func(want int) {
		t.Helper()
		var images, leaked int
		if err := sink.server.db.QueryRow(`select (select count(*) from media_blobs),
			(select count(*) from messages where instr(content,?)>0)+(select count(*) from events where instr(cast(payload as text),?)>0)`, mediaPNG[12:], mediaPNG[12:]).Scan(&images, &leaked); err != nil || images != want || leaked != 0 {
			t.Fatalf("saved images=%d, want=%d, binary in text/events=%d, err=%v", images, want, leaked, err)
		}
	}
	var lines []string
	for _, piece := range []string{"![x](data:image/png;base64," + mediaPNG[:12], mediaPNG[12:] + ")"} {
		lines = append(lines, `{"type":"text","part":{"id":"p","text":"`+piece+`"}}`)
	}
	readOpenCodeJSONL(strings.NewReader(strings.Join(lines, "\n")), sink, newOpenCodeCompletion())
	check(1)
	result := `{"type":"result","subtype":"success","result":"![x](data:image/png;base64,` + mediaPNG + `)"}`
	readCursorJSONL(strings.NewReader(result), sink, newOpenCodeCompletion())
	check(2)
	for i, agent := range []string{"qoder", "codebuddy"} {
		session := newStreamJSONSession(streamJSONSessionConfig{agentID: agent}, nil, &captureWriteCloser{}, nil, nil)
		if err := session.Send(AgentRunRequest{Prompt: "chart"}, sink); err != nil {
			t.Fatal(err)
		}
		session.readOutput(strings.NewReader(result))
		check(3 + i)
	}
}

func TestConversationMediaSingleBlock(t *testing.T) {
	sink, _ := mediaFixture(t)
	session := newStreamJSONSession(streamJSONSessionConfig{agentID: "codebuddy"}, nil, &captureWriteCloser{}, nil, nil)
	if err := session.Send(AgentRunRequest{Prompt: "show"}, sink); err != nil {
		t.Fatal(err)
	}
	session.readOutput(strings.NewReader(strings.Join([]string{
		`{"type":"assistant","message":{"content":{"type":"image","mimeType":"image/png","data":"` + mediaPNG + `"}}}`,
		`{"type":"assistant","message":{"content":{"type":"text","text":"chart.html"}}}`,
		`{"type":"assistant","message":{"content":"plot.png"}}`,
	}, "\n")))
	var n int
	if err := sink.server.db.QueryRow(`select count(*) from messages where parts<>'[]'`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("single content: got %d media messages, want 3: %v", n, err)
	}
}

func TestConversationMediaReply(t *testing.T) {
	sink, _ := mediaFixture(t)
	image, _ := base64.StdEncoding.DecodeString(mediaPNG)
	output := mediaOutput{images: []inlineImage{{mime: "image/png", data: image}}, toolID: "shot"}
	check := func(want bool) {
		t.Helper()
		tab, err := sink.server.conversationTabSummary(context.Background(), conversationActivityCursor{ConversationID: "c"})
		if err != nil || tab.HasUnreadReply != want || (tab.LatestReply != nil) != want {
			t.Fatalf("reply=%+v, want %v, err=%v", tab, want, err)
		}
	}
	sink.saveMedia(output)
	check(false)
	output.toolID, output.parentID = "", "sub"
	sink.saveMedia(output)
	check(false)
	output.parentID = ""
	sink.saveMedia(output)
	check(true)
}

func TestConversationMediaLegacyHistory(t *testing.T) {
	sink, root := mediaFixture(t)
	s := sink.server
	if _, err := s.db.Exec(`insert into messages(id,conversation_id,run_id,role,content,created_at)
        values ('old','c',?,'assistant','![图](test.png)',?)`, sink.runID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	image, _ := base64.StdEncoding.DecodeString(mediaPNG)
	if err := os.WriteFile(filepath.Join(root, "test.png"), image, 0600); err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}
	resp := get("/api/conversations/c?messagesOnly=true")
	var body struct{ Messages []Message }
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil || len(body.Messages) != 1 || len(body.Messages[0].Parts) != 1 {
		t.Fatalf("legacy: %d %s", resp.Code, resp.Body.String())
	}
	uri := "/api/conversations/c/media?messageId=old&artifactId=" + body.Messages[0].Parts[0].Artifact.ID
	if got := get(uri); got.Code != 200 || !bytes.Equal(got.Body.Bytes(), image) {
		t.Fatalf("legacy read: %d %s", got.Code, got.Body.String())
	}
	child, err := s.forkConversationAtCheckpoint(context.Background(), "c", conversationCheckpoint{ID: "node", RunID: sink.runID, CreatedAt: time.Now().UTC().Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	fork := get("/api/conversations/" + child.ID + "?messagesOnly=true")
	if fork.Code != 200 || !strings.Contains(fork.Body.String(), body.Messages[0].Parts[0].Artifact.ID) {
		t.Errorf("fork lost legacy media: %d %s", fork.Code, fork.Body.String())
	}
	if _, err := s.db.Exec("update messages set checkpoint_hidden=1 where id='old'"); err != nil {
		t.Fatal(err)
	}
	if get(uri).Code != 404 {
		t.Fatal("rewound message still authorized")
	}
}

func TestConversationMediaCodexContextObserver(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(fmt.Sprintf("remoteClock=%v", remote), func(t *testing.T) {
			sink, _ := mediaFixture(t)
			ctx := t.Context()
			observed, finish := observeCodexContext(ctx, sink, localCodexRollouts(t.TempDir()), nil, remote)
			defer finish()
			if observed == sink {
				t.Fatal("expected Codex context observer")
			}
			frames := []string{
				`{"type":"item.completed","item":{"type":"mcp_tool_call","id":"shot","result":{"content":[{"type":"image","mimeType":"image/png","data":"` + mediaPNG + `"}]}}}`,
				`{"type":"item.completed","item":{"type":"image_generation","result":"` + mediaPNG + `"}}`,
				`{"type":"item.completed","item":{"type":"file_change","id":"edit","changes":[{"kind":"add","path":"demo.html"}]}}`,
				`{"type":"item.completed","item":{"type":"agent_message","text":"[report](report.html)"}}`,
			}
			readCodexJSONL(ctx, strings.NewReader(strings.Join(frames, "\n")), observed, "")
			var messages, images, tools int
			if err := sink.server.db.QueryRow(`select count(*),(select count(*) from media_blobs),count(json_extract(parts,'$[0].toolUseId')) from messages where parts<>'[]'`).Scan(&messages, &images, &tools); err != nil || messages != 4 || images != 2 || tools != 2 {
				t.Fatalf("Codex media messages=%d images=%d tool outputs=%d, want 4/2/2: %v", messages, images, tools, err)
			}
		})
	}
}

func TestConversationMediaCodexGeneratedImage(t *testing.T) {
	sink, project := mediaFixture(t)
	home, rollout, thread := newCodexRolloutFixture(t)
	launch := time.Now()
	imageDir := filepath.Join(home, "generated_images", thread.String())
	if err := os.MkdirAll(imageDir, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := base64.StdEncoding.DecodeString(mediaPNG)
	if err != nil {
		t.Fatal(err)
	}
	writeImageEvent := func(timestamp time.Time, threadID, status, filename string, content []byte) {
		t.Helper()
		if err := os.WriteFile(filename, content, 0600); err != nil {
			t.Fatal(err)
		}
		appendCodexRollout(t, rollout, string(mustJSON(map[string]any{
			"type": "event_msg", "timestamp": timestamp,
			"payload": map[string]any{
				"type": "item_completed", "thread_id": threadID,
				"item": map[string]string{
					"type": "Extension", "kind": "image_gen.generation", "status": status,
					"id": strings.TrimSuffix(filepath.Base(filename), ".png"), "savedPath": filename, "result": mediaPNG,
				},
			},
		}))+"\n")
	}
	writeImageEvent(launch.Add(-time.Second), thread.String(), "completed", filepath.Join(imageDir, "old.png"), data)
	writeImageEvent(launch, "other-thread", "completed", filepath.Join(imageDir, "other.png"), data)
	writeImageEvent(launch, thread.String(), "completed", filepath.Join(home, "outside.png"), data)
	writeImageEvent(launch, thread.String(), "failed", filepath.Join(imageDir, "failed.png"), data)
	writeImageEvent(launch, thread.String(), "completed", filepath.Join(imageDir, "invalid.png"), []byte("invalid image"))
	writeImageEvent(launch, thread.String(), "completed", filepath.Join(imageDir, "exec-generated.png"), data)

	observed, finish := observeCodexContext(t.Context(), sink, localCodexRollouts(home), nil, false)
	defer finish()
	started := fmt.Sprintf(`{"type":"thread.started","thread_id":%q}`, thread)
	imageEvent := `{"type":"item.completed","item":{"id":"item_6","type":"tool_call","tool":"image_generation"}}`
	message := `{"type":"item.completed","item":{"id":"item_7","type":"agent_message","text":"Image generated."}}`
	stream := strings.Join([]string{started, imageEvent, imageEvent, message, `{"type":"turn.completed"}`}, "\n")
	readCodexStream(t.Context(), strings.NewReader(stream), observed, project, newCodexTurnCompletion(), &codexGeneratedImages{home: home, launched: launch})

	var count int
	if err := sink.server.db.QueryRow(`select count(*) from media_blobs`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("media blobs=%d, want 1: %v", count, err)
	}
	var messageID, artifactID string
	if err := sink.server.db.QueryRow(`select message_id, artifact_id from message_media`).Scan(&messageID, &artifactID); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	uri := "/api/conversations/c/media?messageId=" + messageID + "&artifactId=" + artifactID
	sink.server.routes().ServeHTTP(response, httptest.NewRequest("GET", uri, nil))
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "image/png" || !bytes.Equal(response.Body.Bytes(), data) {
		t.Fatalf("generated image response: status=%d type=%q", response.Code, response.Header().Get("Content-Type"))
	}
	var leaked int
	if err := sink.server.db.QueryRow(`select count(*) from events where instr(cast(payload as text),?) > 0`, mediaPNG).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("events containing image data=%d: %v", leaked, err)
	}
}

func TestConversationMediaAdapters(t *testing.T) {
	sink, root := mediaFixture(t)
	s := sink.server
	block := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + mediaPNG + `"}}`
	assistant := `{"type":"assistant","message":{"role":"assistant","content":[` + block + `]}}`
	echo := `{"type":"user","message":{"role":"user","content":[` + block + `]}}`
	tool := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":[` + block + `]}]}}`
	for _, input := range []string{echo, strings.Replace(assistant, "image/png", "image/jpeg", 1), strings.Replace(assistant, mediaPNG, "invalid", 1), `{"type":"user","message":{"content":[{"type":"image","data":"` + mediaPNG + `"}]}}`} {
		safe, media, err := sanitizeAgentOutput([]byte(input))
		if err != nil || len(media) != 0 || bytes.Contains(safe, []byte(mediaPNG)) {
			t.Fatalf("unsafe image echo or invalid data %s %v", safe, err)
		}
	}
	dataURL := `{"type":"item.completed","item":{"type":"agent_message","text":"image ![x](data:image/png;base64,` + mediaPNG + `)"}}`
	clean, outputs, err := sanitizeAgentOutput([]byte(dataURL))
	if err != nil || len(outputs) != 1 || len(outputs[0].images) != 1 || bytes.Contains(clean, []byte(mediaPNG)) {
		t.Fatalf("data uri leak %s", clean)
	}
	var count int
	check := func(name string, want int) {
		t.Helper()
		if err := s.db.QueryRow("select count(*) from media_blobs").Scan(&count); err != nil || count != want {
			t.Fatalf("%s: blobs=%d, want %d: %v", name, count, want, err)
		}
	}
	wrapped := newTerminalSignalSink(&claudeResultErrorSink{AgentRunSink: sink}, "result")
	(&claudeCLIRunner{}).readOutput(strings.NewReader(echo+"\n"+assistant+"\n"+tool), wrapped)
	check("claude", 2)
	if err := readClaudeJSONLines(strings.NewReader(assistant), wrapped); err != nil {
		t.Fatal(err)
	}
	check("ssh-claude", 3)
	for i, agent := range []string{"codebuddy", "qoder"} {
		session := newStreamJSONSession(streamJSONSessionConfig{agentID: agent}, nil, &captureWriteCloser{}, nil, nil)
		if err := session.Send(AgentRunRequest{Prompt: "inspect"}, sink); err != nil {
			t.Fatal(err)
		}
		session.readOutput(strings.NewReader(echo + "\n" + assistant))
		check(agent, 4+i)
	}
	mcp := `{"type":"image","mimeType":"image/png","data":"` + mediaPNG + `"}`
	readCodexJSONL(context.Background(), strings.NewReader(`{"type":"item.completed","item":{"id":"i","type":"mcp_tool_call","result":{"content":[`+mcp+`]}}}`+"\n"+`{"type":"item.completed","item":{"type":"image_generation","result":"`+mediaPNG+`"}}`), sink, "")
	check("codex", 7)
	readOpenCodeJSONL(strings.NewReader(`{"type":"tool_use","part":{"callID":"tool2","tool":"screenshot","state":{"status":"completed","attachments":[{"type":"file","mime":"image/png","url":"data:image/png;base64,`+mediaPNG+`"}]}}}`), sink, newOpenCodeCompletion())
	check("opencode", 8)
	readCursorJSONL(strings.NewReader(`{"type":"tool_call","subtype":"completed","call_id":"tool3","tool_call":{"tool":{"case":"mcp","value":{"result":{"result":{"case":"success","value":{"content":[`+mcp+`]}}}}}}}`), sink, newOpenCodeCompletion())
	check("cursor", 9)
	readOpenCodeJSONL(strings.NewReader(`{"type":"file","role":"user","part":{"type":"file","mime":"image/png","url":"data:image/png;base64,`+mediaPNG+`"}}`), sink, newOpenCodeCompletion())
	check("opencode user echo", 9)
	var leaked int
	if err := s.db.QueryRow("select count(*) from events where instr(cast(payload as text),?)>0", mediaPNG).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("event leaked: %v %d", err, leaked)
	}
	var id, raw string
	if err := s.db.QueryRow("select id,parts from messages where parts like '%tool-1%'").Scan(&id, &raw); err != nil {
		t.Fatal(err)
	}
	ref := decodeMediaParts(raw)[0].Artifact
	target := "/api/conversations/c/media?messageId=" + id + "&artifactId=" + ref.ID
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}
	_, chunk := relayConversation(t, s, map[string]any{"op": "conversation.media", "projectId": "p", "conversationId": "c", "params": map[string]string{"messageId": id, "artifactId": ref.ID, "offset": "0"}})
	if mediaObject(chunk["data"])["data"] != mediaPNG {
		t.Fatalf("inline chunk mismatch: %v", chunk)
	}
	_, wrongProject := relayConversation(t, s, map[string]any{"op": "conversation.media", "projectId": "other", "conversationId": "c", "params": map[string]string{"messageId": id, "artifactId": ref.ID, "offset": "0"}})
	if wrongProject["ok"] == true {
		t.Fatal("media accepted a different project")
	}
	response := get(target)
	if response.Code != 200 || base64.StdEncoding.EncodeToString(response.Body.Bytes()) != mediaPNG {
		t.Fatalf("inline: %d %s", response.Code, response.Body.String())
	}
	if response = get("/api/conversations/c?messagesOnly=true"); response.Code != 200 || !strings.Contains(response.Body.String(), ref.ID) || strings.Contains(response.Body.String(), mediaPNG) {
		t.Fatalf("history %d %s", response.Code, response.Body.String())
	}
	snapshot := httptest.NewRecorder()
	s.remoteSnapshot(snapshot, httptest.NewRequest("GET", "/api/remote/snapshot", nil))
	if snapshot.Code != 200 || !strings.Contains(snapshot.Body.String(), ref.ID) || strings.Contains(snapshot.Body.String(), mediaPNG) {
		t.Fatalf("snapshot %d %s", snapshot.Code, snapshot.Body.String())
	}
	if err := os.WriteFile(filepath.Join(root, "site.html"), []byte("<h1>Report</h1>"), 0600); err != nil {
		t.Fatal(err)
	}
	sink.AssistantText("site.html", "")
	child, err := s.forkConversationAtCheckpoint(context.Background(), "c", conversationCheckpoint{ID: "node", RunID: sink.runID, CreatedAt: time.Now().UTC().Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	var forkID string
	if err := s.db.QueryRow("select id from messages where conversation_id=? and parts like '%tool-1%'", child.ID).Scan(&forkID); err != nil {
		t.Fatal(err)
	}
	if get(strings.Replace(target, "/c/", "/"+child.ID+"/", 1)).Code != 404 {
		t.Fatal("accepted source message in fork")
	}
	if _, err := s.db.Exec("delete from messages where conversation_id='c'"); err != nil {
		t.Fatal(err)
	}
	var fileMessage, rawParts string
	if err := s.db.QueryRow("select id,parts from messages where conversation_id=? and content='site.html'", child.ID).Scan(&fileMessage, &rawParts); err != nil {
		t.Fatal(err)
	}
	fileParts := decodeMediaParts(rawParts)
	if len(fileParts) != 1 || fileParts[0].Artifact.WorkspaceID == "w" {
		t.Fatalf("fork workspace not rebound: %s", rawParts)
	}
	if _, err := s.db.Exec("delete from conversation_workspaces where id='w'"); err != nil {
		t.Fatal(err)
	}
	if got := get("/api/conversations/" + child.ID + "/media?messageId=" + fileMessage + "&artifactId=" + fileParts[0].Artifact.ID); got.Code != 200 {
		t.Fatalf("fork lost workspace media: %s", got.Body.String())
	}
	check("fork keeps shared blobs", 9)
	if get("/api/conversations/"+child.ID+"/media?messageId="+forkID+"&artifactId="+ref.ID).Code != 200 {
		t.Fatal("fork lost image")
	}
	if _, err := s.db.Exec("delete from messages"); err != nil {
		t.Fatal(err)
	}
	check("last owner deleted", 0)
}

func TestConversationMediaAccess(t *testing.T) {
	sink, root := mediaFixture(t)
	s := sink.server
	s.config.SessionToken = "test-session"
	content := append([]byte("\x00\x00\x00\x18ftypmp42"), bytes.Repeat([]byte("v"), mediaChunkSize)...)
	for name, data := range map[string][]byte{"clip.mp4": content, "bad.png": []byte("<html>"), "demo.html": []byte("<script>oops()</script>")} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	sink.AssistantText("[clip](clip.mp4) ![fake](bad.png) `demo.html`", "")
	var id, raw string
	if err := s.db.QueryRow("select id,parts from messages").Scan(&id, &raw); err != nil {
		t.Fatal(err)
	}
	parts := decodeMediaParts(raw)
	if len(parts) != 3 {
		t.Fatalf("parts=%s", raw)
	}
	request := func(method, path, session, byteRange string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("X-Milevia-Session", session)
		if byteRange != "" {
			r.Header.Set("Range", byteRange)
		}
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, r)
		return w
	}
	base := "/api/conversations/c/media"
	query := func(index int) string { return "?messageId=" + id + "&artifactId=" + parts[index].Artifact.ID }
	token := s.config.SessionToken
	if request("GET", base+query(0), "", "").Code != 401 {
		t.Fatal("session bypass")
	}
	if request("GET", base+query(1), token, "").Code != 404 {
		t.Fatal("accepted fake PNG")
	}
	html := request("GET", base+query(2), token, "")
	if html.Code != 200 || !strings.HasPrefix(html.Header().Get("Content-Type"), "text/plain") || !strings.Contains(html.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("unsafe HTML: %d %v %s", html.Code, html.Header(), html.Body.String())
	}
	ticket := request("POST", base+"-ticket"+query(0), token, "")
	var fields map[string]string
	if err := json.Unmarshal(ticket.Body.Bytes(), &fields); err != nil || fields["ticket"] == "" {
		t.Fatalf("ticket: %d %s", ticket.Code, ticket.Body.String())
	}
	suffix := "&ticket=" + url.QueryEscape(fields["ticket"]) + "&expires=" + fields["expires"]
	if request("GET", base+query(2)+suffix, "", "").Code != 401 {
		t.Fatal("ticket changed target")
	}
	if request("GET", base+query(0)+suffix+"0", "", "").Code != 401 {
		t.Fatal("ticket expiry changed")
	}
	w := request("GET", base+query(0)+suffix, "", "bytes=4-7")
	if w.Code != http.StatusPartialContent || w.Body.String() != "ftyp" {
		t.Fatalf("range=%d %.120s", w.Code, w.Body.String())
	}
	remote := func(offset int, version string) map[string]any {
		_, resp := relayConversation(t, s, map[string]any{"op": "conversation.media", "projectId": "p", "conversationId": "c", "params": map[string]string{"messageId": id, "artifactId": parts[0].Artifact.ID, "offset": fmt.Sprint(offset), "version": version}})
		if len(mustJSON(resp)) > relayFrameBudget {
			t.Fatal("chunk exceeds relay budget")
		}
		return resp
	}
	clip := filepath.Join(root, "clip.mp4")
	stamp := time.Unix(1700000000, 100000000)
	if err := os.Chtimes(clip, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	first := remote(0, "")
	if first["ok"] != true {
		t.Fatalf("chunk: %v", first)
	}
	data := first["data"].(map[string]any)
	if len(data["data"].(string)) != 256<<10 {
		t.Fatal("unexpected chunk size")
	}
	if remote(mediaChunkSize, "stale")["ok"] == true || remote(mediaChunkSize, data["version"].(string))["ok"] != true {
		t.Fatal("mobile version check failed")
	}
	content[len(content)-1] = 'x'
	if err := os.WriteFile(clip, content, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(clip, stamp, stamp.Add(400*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if remote(mediaChunkSize, data["version"].(string))["ok"] == true {
		t.Error("mixed chunks of two same-sized files updated within one second")
	}
	if _, err := s.db.Exec("update conversation_workspaces set path=? where id='w'", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if request("GET", base+query(0)+suffix, "", "").Code != 404 {
		t.Fatal("rebound a file to another root")
	}
}
