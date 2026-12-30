package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// Content stays intact for old clients, copying, search and context reconstruction.
// Only the server creates these references. Neither CLI-supplied IDs nor client
// paths are accepted by the read endpoints.
type ContentPart struct {
	Type      string      `json:"type"`
	Artifact  ArtifactRef `json:"artifact"`
	ToolUseID string      `json:"toolUseId,omitempty"`
}

type ArtifactRef struct {
	ID           string `json:"id"`
	Source       string `json:"source"`
	WorkspaceID  string `json:"workspaceId,omitempty"`
	RelativePath string `json:"relativePath,omitempty"`
	MimeType     string `json:"mimeType"`
	Size         int64  `json:"size,omitempty"`
	Filename     string `json:"filename"`
}

const (
	maxMediaParts  = 8
	maxMediaText   = 256 << 10
	maxInlineMedia = 8 << 20
	maxMediaHTML   = 2 << 20
	maxMediaImage  = 24 << 20
)

var mediaTypes = map[string]string{
	".svg": "image/svg+xml", ".bmp": "image/bmp", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime",
	".mp3": "audio/mpeg", ".wav": "audio/wav", ".m4a": "audio/mp4", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".flac": "audio/flac",
	".html": "text/html", ".htm": "text/html",
}

func mediaKind(mime string) string {
	if mime == "text/html" {
		return "html"
	}
	kind, _, _ := strings.Cut(mime, "/")
	return kind
}

func decodeMediaParts(s string) []ContentPart {
	var parts []ContentPart
	if s != "[]" {
		_ = json.Unmarshal([]byte(s), &parts)
	}
	return parts
}

// Pre-upgrade messages can still resolve links when we retained their run.
// Do not guess a root from the current conversation. Shared between snapshot,
// history and the authorization check for a concrete media read.
const legacyMediaWorkspaceSQL = `case when role='assistant' and parts='[]' and run_id<>'' and instr(content,'.')>0
    then coalesce((select json_array(workspace_id,workspace_path) from runs
        where id=messages.run_id and conversation_id=messages.conversation_id),'') else '' end`

func historyMediaParts(raw, legacy, content string) []ContentPart {
	if raw != "[]" {
		return decodeMediaParts(raw)
	}
	if legacy == "" {
		return nil
	}
	names := mediaPaths(content)
	var workspace [2]string
	if len(names) == 0 || json.Unmarshal([]byte(legacy), &workspace) != nil {
		return nil
	}
	return workspaceMediaParts(names, workspace[0], workspace[1], "")
}

// A fork has no runs of its own. Resolve old links while the copy still
// carries the original run IDs, then detach the whole copy in this transaction.
func detachForkMedia(ctx context.Context, tx *sql.Tx, sourceID, childID string) error {
	rows, err := tx.QueryContext(ctx, `select m.id,m.content,r.workspace_id,r.workspace_path
		from messages m join runs r on r.id=m.run_id and r.conversation_id=?
		where m.conversation_id=? and m.role='assistant' and m.parts='[]' and instr(m.content,'.')>0`, sourceID, childID)
	if err != nil {
		return err
	}
	defer rows.Close()
	resolved := map[string]string{}
	for rows.Next() {
		var id, content, workspace, root string
		if err := rows.Scan(&id, &content, &workspace, &root); err != nil {
			return err
		}
		if parts := workspaceMediaParts(mediaPaths(content), workspace, root, ""); len(parts) > 0 {
			resolved[id] = string(mustJSON(parts))
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, parts := range resolved {
		if _, err := tx.ExecContext(ctx, "update messages set parts=? where id=?", parts, id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "update messages set run_id='' where conversation_id=? and run_id<>''", childID)
	return err
}

// Recognize explicit Markdown destinations, quoted paths and standalone output
// names. Never infer a file from a URL suffix, a fenced sample or a program listing.
var mediaReference = regexp.MustCompile("!?\\[[^\\]\\n]*\\]\\((<[^>\\n]+>|(?:[^()\\n]|\\([^()\\n]*\\))+)\\)|`([^`\\n]+)`|(?:^|[\\s：，])([^\\s<>`\\[\\]()，。！？；：]+)")
var mediaExtension = regexp.MustCompile(`(?i)\.(?:png|jpe?g|svg|bmp|webp|gif|mp4|m4v|webm|mov|mp3|wav|m4a|ogg|oga|flac|html?)\b`)

func mediaPaths(text string) []string {
	if len(text) > maxMediaText || !mediaExtension.MatchString(text) {
		return nil
	}
	var paths []string
	fence := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(line, fence) && strings.Trim(line, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fence = line[:len(line)-len(strings.TrimLeft(line, line[:1]))]
			continue
		}
		if !mediaExtension.MatchString(line) {
			continue
		}
		for _, m := range mediaReference.FindAllStringSubmatch(line, 128) {
			name := strings.TrimSpace(firstNonEmpty(m[1], m[2], m[3]))
			if m[1] != "" {
				name, _, _ = strings.Cut(name, ` "`)
				name = strings.Trim(name, "<>")
			}
			name = strings.TrimRight(name, ",.;:!。")
			name, _, _ = strings.Cut(name, "?")
			name, _, _ = strings.Cut(name, "#")
			// File URIs also arrive directly in structured CLI output. Decode
			// them once at the common workspace boundary.
			if !strings.HasPrefix(name, "file:///") {
				if decoded, err := url.PathUnescape(name); err == nil {
					name = decoded
				}
			}
			if len(name) > 2048 || mediaTypes[strings.ToLower(path.Ext(name))] == "" {
				continue
			}
			paths = append(paths, name)
			if len(paths) >= maxMediaParts*4 {
				return paths
			}
		}
	}
	return paths
}

func mediaPathInWorkspace(name, root string) string {
	if strings.HasPrefix(name, "file:///") {
		u, err := url.Parse(name)
		if err != nil || u.Host != "" || strings.HasPrefix(u.Path, "//") {
			return ""
		}
		name = u.Path
	}
	name = strings.ReplaceAll(name, "\\", "/")
	if linux, ok := uncToWslPath(root, ""); ok && strings.HasPrefix(name, "/") && !strings.HasPrefix(name, "//") {
		root = linux
	}
	root = strings.TrimRight(strings.ReplaceAll(root, "\\", "/"), "/")
	if len(name) > 3 && name[0] == '/' && name[2] == ':' {
		name = name[1:]
	}
	if root != "" && len(name) > len(root) && name[len(root)] == '/' && (name[:len(root)] == root || len(root) > 1 && root[1] == ':' && strings.EqualFold(name[:len(root)], root)) {
		name = name[len(root)+1:]
	}
	relative, _ := validateAttachmentPath(name)
	return relative
}

func workspaceMediaParts(names []string, workspaceID, root, toolID string) []ContentPart {
	if workspaceID == "" || root == "" {
		return nil
	}
	var parts []ContentPart
	seen := map[string]bool{}
	for _, name := range names {
		relative := mediaPathInWorkspace(name, root)
		mime := mediaTypes[strings.ToLower(path.Ext(relative))]
		if mime == "" || seen[relative] {
			continue
		}
		seen[relative] = true
		// Include the original root in the ID without publishing its absolute path.
		id := fmt.Sprintf("%x", sha256.Sum256([]byte(root+"\x00"+relative)))
		parts = append(parts, ContentPart{Type: mediaKind(mime), ToolUseID: toolID, Artifact: ArtifactRef{ID: id, Source: "workspace", RelativePath: relative, WorkspaceID: workspaceID, MimeType: mime, Filename: path.Base(relative)}})
		if len(parts) >= maxMediaParts {
			break
		}
	}
	return parts
}

func (sink *agentRunSink) workspaceParts(names []string, toolID string) []ContentPart {
	if len(names) == 0 {
		return nil
	}
	var id, root string
	if err := sink.server.db.QueryRow("select workspace_id,workspace_path from runs where id=? and conversation_id=?", sink.runID, sink.conversationID).Scan(&id, &root); err != nil {
		return nil
	}
	return workspaceMediaParts(names, id, root, toolID)
}

func (s *Server) insertAssistantMessage(m Message, blobs map[string][]byte) error {
	parts := "[]"
	if len(m.Parts) > 0 {
		parts = string(mustJSON(m.Parts))
	}
	const insert = `insert into messages (id,conversation_id,run_id,role,content,parent_tool_use_id,created_at,parts) values (?,?,?,?,?,?,?,?)`
	args := []any{m.ID, m.ConversationID, m.RunID, m.Role, m.Content, m.ParentToolUseID, m.CreatedAt, parts}
	if len(blobs) == 0 {
		_, err := s.db.Exec(insert, args...)
		return err
	}
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(insert, args...); err != nil {
		return err
	}
	for id, data := range blobs {
		if _, err = tx.Exec("insert into media_blobs(id,data) values (?,?)", id, data); err != nil {
			return err
		}
		if _, err = tx.Exec("insert into message_media(message_id,artifact_id) values (?,?)", m.ID, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (sink *agentRunSink) saveMedia(output mediaOutput) {
	parts := sink.workspaceParts(output.paths, output.toolID)
	blobs := map[string][]byte{}
	for _, image := range output.images {
		if len(parts) >= maxMediaParts {
			break
		}
		id := uuid.NewString()
		blobs[id] = image.data
		parts = append(parts, ContentPart{Type: "image", ToolUseID: output.toolID, Artifact: ArtifactRef{ID: id, Source: "inline", MimeType: image.mime, Size: int64(len(image.data)), Filename: "image." + strings.TrimPrefix(image.mime, "image/")}})
	}
	if len(parts) > 0 {
		sink.persistAssistant("", output.parentID, "", parts, blobs)
	}
}
