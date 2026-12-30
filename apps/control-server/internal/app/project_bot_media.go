package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	projectBotMediaCount  = 8
	projectBotMediaBytes  = 32 << 20
	projectBotMediaBudget = 256 << 20
)

const projectBotMediaSchema = `
create table if not exists project_bot_media (
 id text primary key, project_id text not null references projects(id) on delete cascade,
 event_id integer references project_bot_events(id) on delete cascade, draft_assignment text not null default '',
 name text not null, mime text not null, size integer not null, data blob not null,
 created_at integer not null, state text not null default '', analysis text not null default '', error text not null default '',
 frames blob, attempt text not null default ''
);
create index if not exists project_bot_media_project on project_bot_media(project_id, created_at);
create index if not exists project_bot_media_event on project_bot_media(event_id);
create index if not exists project_bot_media_jobs on project_bot_media(state) where state in ('queued','processing');
create table if not exists project_bot_check_media (
 check_id text not null references project_bot_checks(id) on delete cascade,
 path text not null, media_id text not null references project_bot_media(id) on delete cascade,
 primary key(check_id,path)
);
create table if not exists project_bot_media_settings (
 project_id text primary key references projects(id) on delete cascade, secret_id text not null
);
create trigger if not exists project_bot_media_settings_remove_key after delete on project_bot_media_settings begin
 update profile_secrets set ciphertext='',revoked_at=CURRENT_TIMESTAMP where id=old.secret_id and revoked_at='';
end;
`

type projectBotMediaPart struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MIME     string `json:"mimeType"`
	Size     int64  `json:"size"`
	State    string `json:"state,omitempty"`
	Analysis string `json:"analysis,omitempty"`
	Error    string `json:"error,omitempty"`
}

func projectBotMediaType(name string, data []byte) string {
	extension := strings.ToLower(path.Ext(name))
	expected := mediaTypes[extension]
	if expected != "" && expected != "image/svg+xml" && expected != "text/html" && matchesMediaType(expected, data[:min(512, len(data))]) {
		return expected
	}
	switch extension {
	case ".txt", ".log", ".md", ".csv", ".json", ".xml", ".yaml", ".yml":
		if utf8.Valid(data) && !strings.ContainsRune(string(data), 0) {
			return "text/plain"
		}
	}
	return "application/octet-stream"
}

func (s *Server) stageProjectBotMediaHTTP(w http.ResponseWriter, r *http.Request) {
	project, ok := s.projectBotProject(w, r)
	if !ok {
		return
	}
	if !projectBotSupported(project) {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	if enabled, err := projectBotEnabled(ctx, s.db, project.ID); err != nil || !enabled {
		writeProjectBotError(w, errors.Join(errBotDisabled, err))
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if !botTextOK(name, 180) || strings.ContainsAny(name, "/\\\r\n\t") || name == "." || name == ".." {
		writeError(w, http.StatusBadRequest, errors.New("附件文件名无效"))
		return
	}
	draft := r.URL.Query().Get("assignment")
	if draft != "" {
		if _, err := loadProjectBotAssignment(ctx, s.db, project.ID, draft); err != nil {
			writeProjectBotError(w, err)
			return
		}
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, projectBotMediaBytes))
	if err != nil || len(data) == 0 {
		writeError(w, http.StatusBadRequest, errors.New("附件为空、读取失败或超过 32 MiB"))
		return
	}
	part := projectBotMediaPart{ID: uuid.NewString(), Name: name, MIME: projectBotMediaType(name, data), Size: int64(len(data))}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `delete from project_bot_media where project_id=? and event_id is null and created_at<?`, project.ID, time.Now().Add(-24*time.Hour).Unix()); err != nil {
		writeProjectBotError(w, err)
		return
	}
	if err := insertProjectBotMedia(ctx, tx, project.ID, draft, 0, part, data); err != nil {
		writeProjectBotError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeProjectBotError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, part)
}

func insertProjectBotMedia(ctx context.Context, tx *sql.Tx, project, draft string, event int64, part projectBotMediaPart, data []byte) error {
	res, err := tx.ExecContext(ctx, `insert into project_bot_media(id,project_id,event_id,draft_assignment,name,mime,size,data,created_at)
select ?,?,nullif(?,0),?,?,?,?,?,? where (select coalesce(sum(size+coalesce(length(frames),0)),0) from project_bot_media where project_id=?)+?<=?`,
		part.ID, project, event, draft, part.Name, part.MIME, part.Size, data, time.Now().Unix(), project, part.Size, projectBotMediaBudget)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(errBotConflict, errors.New("项目 Bot 的附件存储已满"), err)
	}
	return nil
}

func (s *Server) discardProjectBotMediaHTTP(w http.ResponseWriter, r *http.Request) {
	if _, err := s.db.ExecContext(r.Context(), `delete from project_bot_media where id=? and project_id=? and draft_assignment=? and event_id is null`,
		chi.URLParam(r, "mediaID"), chi.URLParam(r, "projectID"), r.URL.Query().Get("assignment")); err != nil {
		writeProjectBotError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func bindProjectBotMedia(ctx context.Context, tx *sql.Tx, project, draft string, event int64, ids []string) error {
	var total int64
	for _, id := range ids {
		var size int64
		err := tx.QueryRowContext(ctx, `update project_bot_media set event_id=?,draft_assignment='',state=case when mime like 'audio/%' or mime like 'video/%' then 'queued' else '' end
where id=? and project_id=? and draft_assignment=? and event_id is null and created_at>=? returning size`, event, id, project, draft, time.Now().Add(-24*time.Hour).Unix()).Scan(&size)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.Join(errBotConflict, errors.New("附件已失效，请重新添加"))
		}
		if err != nil {
			return err
		}
		total += size
		if total > projectBotMediaBytes {
			return errors.Join(errBotConflict, errors.New("每条消息的附件总计不能超过 32 MiB"))
		}
	}
	return nil
}

func attachProjectBotMedia(ctx context.Context, q projectBotQueryer, assignment string, events []projectBotEvent) error {
	if len(events) == 0 {
		return nil
	}
	byID := make(map[int64]*projectBotEvent, len(events))
	ids := make([]any, 0, len(events)+1)
	ids = append(ids, assignment)
	for i := range events {
		byID[events[i].ID] = &events[i]
		ids = append(ids, events[i].ID)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(events)), ",")
	rows, err := q.QueryContext(ctx, `select e.id,m.id,m.name,m.mime,m.size,m.state,m.analysis,m.error from project_bot_media m
join project_bot_events e on e.id=m.event_id where e.assignment_id=? and e.id in (`+placeholders+`) order by m.rowid`, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var part projectBotMediaPart
		if err := rows.Scan(&id, &part.ID, &part.Name, &part.MIME, &part.Size, &part.State, &part.Analysis, &part.Error); err != nil {
			return err
		}
		byID[id].Media = append(byID[id].Media, part)
	}
	return rows.Err()
}

const projectBotBoundMedia = `from project_bot_media m join project_bot_events e on e.id=m.event_id
 where m.project_id=? and e.assignment_id=? and m.id=?`

func (s *Server) readProjectBotMediaHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	project, assignment, id := chi.URLParam(r, "projectID"), chi.URLParam(r, "assignmentID"), chi.URLParam(r, "mediaID")
	var part projectBotMediaPart
	err := s.db.QueryRowContext(ctx, `select m.name,m.mime,m.size `+projectBotBoundMedia, project, assignment, id).Scan(&part.Name, &part.MIME, &part.Size)
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	if r.Method == http.MethodPost {
		expires := strconv.FormatInt(time.Now().Add(30*time.Minute).Unix(), 10)
		base := strings.TrimSuffix(r.URL.Path, "/ticket")
		q := url.Values{"expires": {expires}, "ticket": {s.projectBotMediaSignature(base, expires)}}
		writeJSON(w, http.StatusOK, map[string]string{"url": base + "?" + q.Encode()})
		return
	}
	contentType := part.MIME
	disposition := "inline"
	if contentType == "application/octet-stream" || r.URL.Query().Get("download") == "1" {
		disposition = "attachment"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": part.Name}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	reader := io.NewSectionReader(projectBotMediaReader{ctx: ctx, db: s.db, id: id, project: project, assignment: assignment}, 0, part.Size)
	http.ServeContent(w, r, part.Name, time.Time{}, reader)
}

type projectBotMediaReader struct {
	ctx                     context.Context
	db                      *sql.DB
	project, assignment, id string
}

func (r projectBotMediaReader) ReadAt(p []byte, offset int64) (int, error) {
	var data []byte
	if err := r.db.QueryRowContext(r.ctx, `select substr(m.data,?,?) `+projectBotBoundMedia, offset+1, len(p), r.project, r.assignment, r.id).Scan(&data); err != nil {
		return 0, err
	}
	n := copy(p, data)
	if n != len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (s *Server) projectBotMediaSignature(mediaPath, expiry string) string {
	mac := hmac.New(sha256.New, []byte(s.config.SessionToken))
	mac.Write(mustJSON([]string{"project_bot.media", mediaPath, expiry}))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) validProjectBotMediaTicket(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	segments := strings.Split(r.URL.Path, "/")
	if len(segments) != 9 || segments[1] != "api" || segments[2] != "projects" || segments[4] != "bots" || segments[5] != "assignments" || segments[7] != "media" {
		return false
	}
	expires := r.URL.Query().Get("expires")
	when, err := strconv.ParseInt(expires, 10, 64)
	if err != nil || when < time.Now().Unix() {
		return false
	}
	return hmac.Equal([]byte(r.URL.Query().Get("ticket")), []byte(s.projectBotMediaSignature(r.URL.Path, expires)))
}

func validProjectBotMediaIDs(ids []string) bool {
	if len(ids) > projectBotMediaCount {
		return false
	}
	for _, id := range ids {
		if _, err := uuid.Parse(id); err != nil || len(id) != 36 {
			return false
		}
	}
	return true
}

func projectBotMediaEvent(ctx context.Context, tx *sql.Tx, assignment, kind, text, task string, version int64) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `insert into project_bot_events(assignment_id,kind,text,task_id,at,result_version) values(?,?,?,?,?,?) returning id`, assignment, kind, text, task, time.Now().UTC(), version).Scan(&id)
	return id, err
}
