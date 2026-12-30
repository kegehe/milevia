package app

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// This side channel exists only between the parser and the local message sink.
// No binary data is put into Event, including pending events between turns.
type inlineImage struct {
	mime string
	data []byte
}
type mediaOutput struct {
	parentID, toolID string
	images           []inlineImage
	paths            []string
}
type mediaOutputs []mediaOutput

type mediaSink interface{ saveMedia(mediaOutput) }

func (outputs mediaOutputs) emit(sink AgentRunSink) {
	target, ok := sink.(mediaSink)
	if !ok {
		return
	}
	for _, output := range outputs {
		target.saveMedia(output)
	}
}

// A CLI can resend a part as a complete snapshot. Keep only digests for
// this reader and part ID, so a different capture with the same text survives.
type mediaSnapshots map[string]map[[32]byte]bool

func (seen mediaSnapshots) emit(sink AgentRunSink, id string, outputs mediaOutputs) {
	if id == "" || len(outputs) == 0 {
		outputs.emit(sink)
		return
	}
	if seen[id] == nil {
		seen[id] = make(map[[32]byte]bool)
	}
	first := func(data []byte) bool {
		key := sha256.Sum256(data)
		if seen[id][key] {
			return false
		}
		seen[id][key] = true
		return true
	}
	for _, output := range outputs {
		fresh := mediaOutput{toolID: output.toolID, parentID: output.parentID}
		for _, image := range output.images {
			if first(image.data) {
				fresh.images = append(fresh.images, image)
			}
		}
		for _, path := range output.paths {
			if first([]byte(path)) {
				fresh.paths = append(fresh.paths, path)
			}
		}
		if len(fresh.images)+len(fresh.paths) > 0 {
			mediaOutputs{fresh}.emit(sink)
		}
	}
}

func (s *terminalSignalSink) saveMedia(m mediaOutput)    { mediaOutputs{m}.emit(s.AgentRunSink) }
func (s *claudeResultErrorSink) saveMedia(m mediaOutput) { mediaOutputs{m}.emit(s.AgentRunSink) }
func (s *codexContextObserver) saveMedia(m mediaOutput)  { mediaOutputs{m}.emit(s.AgentRunSink) }

func mediaString(v any) string         { s, _ := v.(string); return s }
func mediaObject(v any) map[string]any { m, _ := v.(map[string]any); return m }

const mediaURIPrefix = `(?i)data:(?:(?:image|audio|video)/[a-z0-9.+-]+|text/html)(?:;[a-z0-9.+_-]+=[a-z0-9.+_-]+)*;base64,`

var inlineImageURI = regexp.MustCompile(`(?i)data:image/[a-z0-9.+-]+;base64,[a-z0-9+/=_-]+`)
var inlineMediaURI = regexp.MustCompile(mediaURIPrefix + `[a-z0-9+/=_-]+`)
var wrappedMediaURI = regexp.MustCompile(`[(<"']` + mediaURIPrefix + `[a-z0-9+/_-]+(?:\r?\n[a-z0-9+/_-]+)+={0,2}[)>"']`)
var stripMediaBreaks = strings.NewReplacer("\r", "", "\n", "")
var mediaDeltaMarker = regexp.MustCompile(`(?i)data:(?:image/|audio/|video/|text/html)|\[REDACTED_IMAGE\]`)

// Only join folded base64 inside a delimited Markdown/HTML destination.
// A word on the next line of ordinary text can also be valid base64.
func unfoldMediaURIs(text string) string {
	if !strings.Contains(text, "\n") || !strings.Contains(text, ";") {
		return text
	}
	return wrappedMediaURI.ReplaceAllStringFunc(text, stripMediaBreaks.Replace)
}

// A data URI can span multiple text deltas. Once a marker is seen, wait for
// the sanitized canonical message. Never relay the remaining bare base64.
type mediaDeltaGuard struct {
	tail    string
	blocked bool
}

func (guard *mediaDeltaGuard) allow(delta string) bool {
	if guard.blocked {
		return false
	}
	text := guard.tail + delta
	if mediaDeltaMarker.MatchString(text) {
		guard.blocked = true
		guard.tail = ""
		return false
	}
	guard.tail = strings.Clone(text[max(0, len(text)-len("[REDACTED_IMAGE]")+1):])
	return true
}

func redactAgentOutputText(text string) string {
	if strings.Contains(text, ":") && strings.Contains(text, ",") {
		text = inlineMediaURI.ReplaceAllString(unfoldMediaURIs(text), "[REDACTED_IMAGE]")
	}
	return redactAgentText(text)
}

func emitTextImages(sink AgentRunSink, text, parent string) {
	out := mediaOutput{parentID: parent}
	out.collect(text, 0)
	if len(out.images) > 0 {
		mediaOutputs{out}.emit(sink)
	}
}

// Some CLI versions emit only a final result. Read just that field when the
// runner has determined there was no earlier assistant text to duplicate.
func emitResultImages(sink AgentRunSink, line []byte, safeText, parent string) {
	if !strings.Contains(safeText, "[REDACTED_IMAGE]") {
		return
	}
	var result struct {
		Text string `json:"result"`
	}
	if json.Unmarshal(line, &result) == nil {
		emitTextImages(sink, result.Text, parent)
	}
}

func (out *mediaOutput) addImage(raw, mime string) {
	if strings.HasPrefix(raw, "data:") {
		prefix, encoded, ok := strings.Cut(raw, ",")
		if !ok || !strings.HasSuffix(prefix, ";base64") {
			return
		}
		declared := strings.TrimSuffix(strings.TrimPrefix(prefix, "data:"), ";base64")
		if mime != "" && mime != declared {
			return
		}
		mime = declared
		raw = encoded
	}
	if raw == "" || len(raw) > base64.StdEncoding.EncodedLen(maxInlineMedia) || mime != "" && !nativeImageMediaType(mime) {
		return
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(data) > maxInlineMedia {
		return
	}
	detected := http.DetectContentType(data)
	if !nativeImageMediaType(detected) || mime != "" && detected != mime {
		return
	}
	out.images = append(out.images, inlineImage{detected, data})
}

// Visit output fields only. In particular, do not recurse through input, args,
// tool_use, user attachments or arbitrary metadata in search of base64 strings.
func (out *mediaOutput) collect(v any, depth int) {
	if depth > 6 || len(out.images)+len(out.paths) >= maxMediaParts {
		return
	}
	switch b := v.(type) {
	case []any:
		for _, item := range b {
			out.collect(item, depth+1)
		}
	case string:
		if strings.Contains(b, ":") && strings.Contains(b, ",") {
			for _, uri := range inlineImageURI.FindAllString(unfoldMediaURIs(b), maxMediaParts-len(out.images)) {
				out.addImage(uri, "")
			}
		}
		if out.toolID != "" && len(b) <= 16<<10 {
			out.paths = append(out.paths, mediaPaths(redactAgentOutputText(b))...)
		}
	case map[string]any:
		switch mediaString(b["type"]) {
		case "image", "image_url", "output_image", "file", "audio", "video", "html":
			src := mediaObject(b["source"])
			raw := firstNonEmpty(mediaString(src["data"]), mediaString(b["data"]), mediaString(b["base64"]))
			mime := firstNonEmpty(mediaString(src["media_type"]), mediaString(b["mimeType"]), mediaString(b["mime"]), mediaString(b["media_type"]))
			link := firstNonEmpty(mediaString(b["url"]), mediaString(src["url"]), mediaString(b["image_url"]), mediaString(mediaObject(b["image_url"])["url"]))
			if raw == "" && strings.HasPrefix(link, "data:") {
				raw = link
			}
			out.addImage(raw, mime)
			name := firstNonEmpty(mediaString(b["path"]), mediaString(src["path"]), link)
			if name != "" && len(name) <= 2048 && !strings.HasPrefix(name, "data:") {
				out.paths = append(out.paths, redactAgentOutputText(name))
			}
		case "text", "output_text":
			out.collect(b["text"], depth+1)
		case "resource":
			resource := mediaObject(b["resource"])
			if mime := mediaString(resource["mimeType"]); nativeImageMediaType(mime) {
				out.addImage(mediaString(resource["blob"]), mime)
			}
			out.collect(resource, depth+1)
		case "", "tool_result", "success":
			for _, key := range []string{"content", "attachments", "output", "images", "value", "stdout"} {
				out.collect(b[key], depth+1)
			}
		}
	}
}

func extractAgentMedia(payload any) mediaOutputs {
	event := mediaObject(payload)
	part := mediaObject(event["part"])
	if event["type"] != "user" && (event["role"] == "user" || part["role"] == "user" || mediaObject(event["item"])["role"] == "user") {
		return nil
	}
	parent := redactAgentOutputText(mediaString(event["parent_tool_use_id"]))
	var outputs mediaOutputs
	collect := func(toolID string, content any) {
		if len(outputs) >= maxMediaParts {
			return
		}
		out := mediaOutput{parentID: parent, toolID: redactAgentOutputText(toolID)}
		out.collect(content, 0)
		if len(out.images) > 0 || len(out.paths) > 0 {
			outputs = append(outputs, out)
		}
	}
	switch event["type"] {
	case "assistant":
		msg := mediaObject(event["message"])
		if msg["role"] != "user" {
			if str, ok := event["message"].(string); ok {
				collect("", str)
			} else {
				collect("", msg["content"])
			}
		}
	case "user":
		blocks, _ := mediaObject(event["message"])["content"].([]any)
		for _, v := range blocks {
			b := mediaObject(v)
			if id := mediaString(b["tool_use_id"]); b["type"] == "tool_result" && id != "" && b["is_error"] != true {
				collect(id, b["content"])
			}
		}
	case "item.completed":
		item := mediaObject(event["item"])
		id := mediaString(item["id"])
		if item["status"] == "failed" || item["status"] == "error" {
			break
		}
		switch item["type"] {
		case "agent_message":
			collect("", []any{item["content"], item["text"]})
		case "mcp_tool_call":
			result := mediaObject(item["result"])
			if item["error"] == nil && result["isError"] != true && result["is_error"] != true {
				collect(id, item["result"])
			}
		case "image_generation", "image_generation_call":
			collect("", map[string]any{"type": "image", "data": item["result"], "path": firstNonEmpty(mediaString(item["saved_path"]), mediaString(item["path"]))})
		case "command_execution":
			for _, key := range []string{"exit_code", "exitCode"} {
				if code := item[key]; code != nil && code != "" && fmt.Sprint(code) != "0" {
					return nil
				}
			}
			collect(id, item["aggregated_output"])
		case "file_change":
			changes, _ := item["changes"].([]any)
			var files []any
			for _, v := range changes {
				change := mediaObject(v)
				if change["kind"] != "delete" && mediaExtension.MatchString(mediaString(change["path"])) {
					files = append(files, map[string]any{"type": "file", "path": change["path"]})
					if len(files) == maxMediaParts {
						break
					}
				}
			}
			collect(id, files)
		}
	case "file": // OpenCode file events may also be user attachments.
		if event["role"] == "assistant" || part["role"] == "assistant" {
			collect("", part)
		}
	case "text": // OpenCode
		collect("", part["text"])
	case "tool_use": // OpenCode
		state := mediaObject(part["state"])
		status := mediaString(state["status"])
		if opencodeToolCompleted(status) && !opencodeToolFailed(status, mustJSON(state["metadata"])) {
			collect(firstNonEmpty(mediaString(part["callID"]), mediaString(part["id"]), "opencode-tool"), state)
		}
	case "tool_call": // Cursor
		if event["subtype"] == "completed" {
			tool := mediaObject(mediaObject(event["tool_call"])["tool"])
			result := mediaObject(mediaObject(mediaObject(tool["value"])["result"])["result"])
			if result["case"] == "success" {
				collect(strings.TrimSpace(mediaString(event["call_id"])), result["value"])
			}
		}
	}
	return outputs
}

func mediaBlock(kind any) bool {
	switch kind {
	case "image", "input_image", "output_image", "image_url", "file", "audio", "video", "html":
		return true
	}
	return false
}

func redactBinaryField(obj map[string]any, key string, value any) bool {
	if str, ok := value.(string); ok && key != "text" && key != "content" && key != "message" && strings.HasPrefix(strings.ToLower(str[:min(12, len(str))]), "data:image/") {
		return true
	}
	if key == "blob" && (obj["mimeType"] != nil || obj["uri"] != nil) {
		return true
	}
	if mediaBlock(obj["type"]) {
		return key == "data" || key == "base64" || key == "bytes"
	}
	switch obj["type"] {
	case "image_generation", "image_generation_call":
		return key == "result"
	case "base64":
		return key == "data"
	}
	return false
}
