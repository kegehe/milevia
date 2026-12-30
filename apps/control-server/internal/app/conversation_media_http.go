package app

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

var errMediaUnavailable = errors.New("媒体文件不存在、格式不符或工作区已不可用")

// Resolve a visible message on every read, including subsequent Range requests.
// A ticket never authorizes a raw filesystem path or a different conversation.
func (s *Server) mediaReferenceFor(r *http.Request) (ArtifactRef, string, error) {
	ctx := r.Context()
	cid := chi.URLParam(r, "conversationID")
	q := r.URL.Query()
	cutoff, rewound, err := checkpointVisibilityFor(ctx, s.db, cid)
	if err != nil {
		return ArtifactRef{}, "", err
	}
	query := `select parts,(select project_id from conversations where id=messages.conversation_id),
        case when parts='[]' then content else '' end,` + legacyMediaWorkspaceSQL + ` from messages
        where conversation_id=? and id=? and role='assistant' and checkpoint_hidden=0`
	args := []any{cid, q.Get("messageId")}
	if clause, values := checkpointVisibilityClause("created_at", cutoff, rewound); clause != "" {
		query += " and " + clause
		args = append(args, values...)
	}
	var raw, project, content, legacyWorkspace string
	if err = s.db.QueryRowContext(ctx, query, args...).Scan(&raw, &project, &content, &legacyWorkspace); err != nil {
		return ArtifactRef{}, "", err
	}
	if expected := chi.URLParam(r, "projectID"); expected != "" && project != expected {
		return ArtifactRef{}, "", errMediaUnavailable
	}
	for _, part := range historyMediaParts(raw, legacyWorkspace, content) {
		if part.Artifact.ID != "" && part.Artifact.ID == q.Get("artifactId") {
			return part.Artifact, project, nil
		}
	}
	return ArtifactRef{}, "", errMediaUnavailable
}

type mediaStream struct {
	io.ReadSeeker
	close   func() error
	ref     ArtifactRef
	version string
}

// Slice inline images in SQLite so a remote transfer never reads the whole
// image into Go once for each 192 KiB chunk.
func (s *Server) inlineMediaBytes(r *http.Request, ref ArtifactRef, offset, count int64) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(r.Context(), `select substr(b.data,?,?) from media_blobs b join message_media m on b.id=m.artifact_id
        where b.id=? and m.message_id=?`, offset+1, count, ref.ID, r.URL.Query().Get("messageId")).Scan(&data)
	if err != nil || int64(len(data)) != count {
		return nil, errMediaUnavailable
	}
	return data, nil
}

func (s *Server) openWorkspaceMedia(r *http.Request, ref ArtifactRef, projectID string) (mediaStream, error) {
	ctx := r.Context()
	if ref.Source != "workspace" {
		return mediaStream{}, errMediaUnavailable
	}
	project, err := s.getProjectByID(ctx, projectID)
	if err != nil {
		return mediaStream{}, err
	}
	var ws ConversationWorkspace
	// Older runs inherited from another worktree may name a source workspace.
	// Require the same project and exact root, even after selecting a new one.
	err = s.db.QueryRowContext(ctx, `select w.id,w.path,w.mode,w.state from conversation_workspaces w
        join conversations c on c.id=w.conversation_id where w.id=? and c.project_id=? and w.state='ready'`, ref.WorkspaceID, projectID).Scan(&ws.ID, &ws.Path, &ws.Mode, &ws.State)
	if err != nil {
		return mediaStream{}, err
	}
	expected := workspaceMediaParts([]string{ref.RelativePath}, ws.ID, ws.Path, "")
	if len(expected) != 1 || expected[0].Artifact != ref {
		return mediaStream{}, errMediaUnavailable
	}
	fs, err := s.filesystemForWorkspace(ctx, resolvedConversationWorkspace{Project: project, Workspace: ws, ConversationID: chi.URLParam(r, "conversationID")})
	if err != nil {
		return mediaStream{}, err
	}
	file, _, err := fs.OpenRead(ctx, ref.RelativePath)
	if err != nil {
		return mediaStream{}, err
	}
	stream, ok := file.(interface {
		io.ReadSeeker
		Stat() (os.FileInfo, error)
	})
	if !ok {
		file.Close()
		return mediaStream{}, errMediaUnavailable
	}
	// Use the open handle, not the file browser's second-resolution timestamp.
	info, err := stream.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return mediaStream{}, errMediaUnavailable
	}
	ref.Size = info.Size()
	isMarkup := ref.MimeType == "text/html" || ref.MimeType == "image/svg+xml"
	if ref.Size <= 0 || (isMarkup && ref.Size > maxMediaHTML) || (mediaKind(ref.MimeType) == "image" && ref.Size > maxMediaImage) {
		file.Close()
		return mediaStream{}, errMediaUnavailable
	}
	sample := make([]byte, min(ref.Size, 512))
	if _, err = io.ReadFull(stream, sample); err != nil {
		file.Close()
		return mediaStream{}, errMediaUnavailable
	}
	// Generated SVGs can have long comments and root attributes. Let the
	// XML parser read through the first tag, bounded by the markup size cap.
	var valid bool
	if ref.MimeType == "image/svg+xml" {
		valid = startsWithSVG(io.MultiReader(bytes.NewReader(sample), io.LimitReader(stream, ref.Size-int64(len(sample)))))
	} else {
		valid = matchesMediaType(ref.MimeType, sample)
	}
	if !valid {
		file.Close()
		return mediaStream{}, errMediaUnavailable
	}
	if _, err = stream.Seek(0, io.SeekStart); err != nil {
		file.Close()
		return mediaStream{}, err
	}
	version := fmt.Sprintf("%d:%d:%x", ref.Size, info.ModTime().UnixNano(), sha256.Sum256(sample))
	return mediaStream{stream, file.Close, ref, version}, nil
}

func startsWithSVG(r io.Reader) bool {
	decoder := xml.NewDecoder(r)
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if element, ok := token.(xml.StartElement); ok {
			return element.Name.Local == "svg"
		}
	}
}

func matchesMediaType(mime string, sample []byte) bool {
	detected := http.DetectContentType(sample)
	switch mime {
	case "text/html":
		return strings.HasPrefix(detected, "text/html") || strings.HasPrefix(detected, "text/plain") || strings.HasPrefix(detected, "text/xml")
	case "image/svg+xml":
		return startsWithSVG(bytes.NewReader(sample))
	case "audio/wav":
		return detected == "audio/wave"
	case "audio/ogg":
		return detected == "application/ogg"
	case "audio/flac":
		return bytes.HasPrefix(sample, []byte("fLaC"))
	case "audio/mpeg":
		return detected == mime || len(sample) > 2 && sample[0] == 0xff && sample[1]&0xe0 == 0xe0
	case "audio/mp4", "video/quicktime", "video/mp4":
		return len(sample) >= 12 && string(sample[4:8]) == "ftyp"
	}
	return detected == mime
}

// Browsers cannot attach the desktop session header to <video> or <audio>.
func (s *Server) mediaSignature(cid, mid, id, expires string) string {
	mac := hmac.New(sha256.New, []byte(s.config.SessionToken))
	mac.Write(mustJSON([]string{"conversation.media", cid, mid, id, expires}))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) conversationMediaTicket(w http.ResponseWriter, r *http.Request) {
	ref, _, err := s.mediaReferenceFor(r)
	if err != nil || (mediaKind(ref.MimeType) != "video" && mediaKind(ref.MimeType) != "audio") {
		writeError(w, 404, errMediaUnavailable)
		return
	}
	expires := strconv.FormatInt(time.Now().Add(15*time.Minute).Unix(), 10)
	signature := s.mediaSignature(chi.URLParam(r, "conversationID"), r.URL.Query().Get("messageId"), ref.ID, expires)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]string{"expires": expires, "ticket": signature})
}

func (s *Server) validMediaTicket(r *http.Request) bool {
	if r.Method != http.MethodGet || s.config.SessionToken == "" {
		return false
	}
	cid, ok := strings.CutPrefix(r.URL.Path, "/api/conversations/")
	if !ok {
		return false
	}
	cid, ok = strings.CutSuffix(cid, "/media")
	if !ok || cid == "" || strings.Contains(cid, "/") {
		return false
	}
	q := r.URL.Query()
	expires, err := strconv.ParseInt(q.Get("expires"), 10, 64)
	if err != nil || expires < time.Now().Unix() {
		return false
	}
	expected := s.mediaSignature(cid, q.Get("messageId"), q.Get("artifactId"), q.Get("expires"))
	return hmac.Equal([]byte(q.Get("ticket")), []byte(expected))
}

func (s *Server) conversationMedia(w http.ResponseWriter, r *http.Request) {
	ref, project, err := s.mediaReferenceFor(r)
	if err != nil {
		writeError(w, 404, errMediaUnavailable)
		return
	}
	var stream mediaStream
	if ref.Source == "inline" {
		data, err := s.inlineMediaBytes(r, ref, 0, ref.Size)
		if err != nil {
			writeError(w, 404, errMediaUnavailable)
			return
		}
		stream = mediaStream{ReadSeeker: bytes.NewReader(data), ref: ref}
	} else {
		stream, err = s.openWorkspaceMedia(r, ref, project)
		if err != nil {
			writeError(w, 404, errMediaUnavailable)
			return
		}
		defer stream.close()
	}
	header := w.Header()
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "private, no-store")
	header.Set("Content-Security-Policy", "default-src 'none'; sandbox; frame-ancestors 'none'")
	header.Set("Content-Type", stream.ref.MimeType)
	// Never serve untrusted markup as an active document under the API origin.
	if stream.ref.MimeType == "text/html" || stream.ref.MimeType == "image/svg+xml" {
		header.Set("Content-Type", "text/plain; charset=utf-8")
	}
	http.ServeContent(w, r, stream.ref.Filename, time.Time{}, stream)
}

const mediaChunkSize = 192 << 10

func (s *Server) remoteMediaChunk(w http.ResponseWriter, r *http.Request) {
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		writeError(w, 400, errors.New("无效的媒体偏移量"))
		return
	}
	ref, project, err := s.mediaReferenceFor(r)
	if err != nil {
		writeError(w, 404, errMediaUnavailable)
		return
	}
	version := ref.ID
	var stream mediaStream
	if ref.Source != "inline" {
		stream, err = s.openWorkspaceMedia(r, ref, project)
		if err != nil {
			writeError(w, 404, errMediaUnavailable)
			return
		}
		defer stream.close()
		version = stream.version
		ref = stream.ref
	}
	if ref.Size > 32<<20 {
		writeError(w, 413, errors.New("手机预览仅支持 32 MiB 以内的文件，请在电脑上查看"))
		return
	}
	if offset >= ref.Size || offset > 0 && r.URL.Query().Get("version") != version {
		writeError(w, 409, errors.New("媒体文件已更改，请重新加载"))
		return
	}
	var data []byte
	count := min(mediaChunkSize, ref.Size-offset)
	if ref.Source == "inline" {
		data, err = s.inlineMediaBytes(r, ref, offset, count)
	} else if _, err = stream.Seek(offset, io.SeekStart); err == nil {
		data = make([]byte, count)
		_, err = io.ReadFull(stream, data)
	}
	if err != nil {
		writeError(w, 409, errMediaUnavailable)
		return
	}
	writeJSON(w, 200, map[string]any{"data": data, "size": ref.Size, "version": version, "offset": offset, "mimeType": ref.MimeType})
}
