package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const projectBotMediaAPI = "https://api.openai.com/v1"

func projectBotFFmpeg() string {
	if binary, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(binary), "media-runtime", "ffmpeg.exe")
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	binary, err := exec.LookPath("ffmpeg")
	if err != nil {
		return ""
	}
	return binary
}

func (s *Server) projectBotMediaSecret(ctx context.Context, project string) (string, error) {
	var secret string
	err := s.db.QueryRowContext(ctx, `select secret_id from project_bot_media_settings where project_id=?`, project).Scan(&secret)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return s.profileSecrets.Load(s.db, ctx, secret)
}

func (s *Server) projectBotMediaSettingsHTTP(w http.ResponseWriter, r *http.Request) {
	project, ok := s.projectBotProject(w, r)
	if !ok {
		return
	}
	if !projectBotSupported(project) {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodPut {
		var input struct {
			APIKey *string `json:"apiKey"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if !decodeLimited(w, r, &input, "媒体服务设置无效") {
			return
		}
		if input.APIKey == nil || len(*input.APIKey) > 512 || strings.ContainsAny(*input.APIKey, "\r\n\x00") {
			writeError(w, http.StatusBadRequest, errors.New("请提供有效的媒体服务密钥"))
			return
		}
		if err := s.saveProjectBotMediaSecret(ctx, project.ID, strings.TrimSpace(*input.APIKey)); err != nil {
			writeProjectBotError(w, err)
			return
		}
	}
	key, err := s.projectBotMediaSecret(ctx, project.ID)
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"configured": key != "", "videoProcessing": projectBotFFmpeg() != ""})
}

func (s *Server) saveProjectBotMediaSecret(ctx context.Context, project, key string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var oldID string
	if err = tx.QueryRowContext(ctx, `select secret_id from project_bot_media_settings where project_id=?`, project).Scan(&oldID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if key == "" {
		_, err = tx.ExecContext(ctx, `delete from project_bot_media_settings where project_id=?`, project)
	} else {
		id, saveErr := s.profileSecrets.Store(tx, ctx, key)
		if saveErr != nil {
			return saveErr
		}
		_, err = tx.ExecContext(ctx, `insert into project_bot_media_settings(project_id,secret_id) values(?,?) on conflict(project_id) do update set secret_id=excluded.secret_id`, project, id)
	}
	if err != nil {
		return err
	}
	if err = s.profileSecrets.Revoke(tx, ctx, oldID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) readProjectBotMediaAnalysisHTTP(w http.ResponseWriter, r *http.Request) {
	var state, analysis, detail string
	err := s.db.QueryRowContext(r.Context(), `select m.state,m.analysis,m.error `+projectBotBoundMedia,
		chi.URLParam(r, "projectID"), chi.URLParam(r, "assignmentID"), chi.URLParam(r, "mediaID")).Scan(&state, &analysis, &detail)
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": state, "analysis": analysis, "error": detail})
}

func (s *Server) controlProjectBotMediaHTTP(w http.ResponseWriter, r *http.Request) {
	project, assignment, id := chi.URLParam(r, "projectID"), chi.URLParam(r, "assignmentID"), chi.URLParam(r, "mediaID")
	var input struct {
		Action string `json:"action"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	if !decodeLimited(w, r, &input, "媒体处理操作无效") {
		return
	}
	var previous, next string
	switch input.Action {
	case "retry":
		previous, next = "failed", "queued"
	case "cancel":
		previous, next = "processing", "cancelled"
	default:
		writeError(w, http.StatusBadRequest, errors.New("未知的媒体处理操作"))
		return
	}
	ctx := r.Context()
	result, err := s.db.ExecContext(ctx, `update project_bot_media set state=?,attempt='',error='' where project_id=? and id=?
and event_id in (select id from project_bot_events where assignment_id=?)
and (state=? or (?='queued' and state in ('cancelled','partial')) or (?='cancelled' and state='queued'))`, next, project, id, assignment, previous, next, next)
	if err != nil {
		writeProjectBotError(w, err)
		return
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		writeProjectBotError(w, errBotConflict)
		return
	}
	if input.Action == "cancel" && s.projectBot != nil {
		b := s.projectBot
		b.mediaMu.Lock()
		if b.mediaID == id && b.mediaCancel != nil {
			b.mediaCancel()
		}
		b.mediaMu.Unlock()
	}
	s.notifyProjectBotMedia(project)
	writeJSON(w, http.StatusOK, map[string]string{"state": next})
}

func (s *Server) notifyProjectBotMedia(project string) {
	s.wakeProjectBot()
	s.broadcastStateEvent(stEvProjectBot, project)
}

func (s *Server) runProjectBotMedia(b *projectBotRuntime) {
	if _, err := s.db.ExecContext(s.runtimeCtx, `update project_bot_media set state='queued',attempt='' where state='processing'`); err != nil {
		return
	}
	for s.runtimeCtx.Err() == nil {
		for s.runNextProjectBotMedia(b) {
		}
		select {
		case <-s.runtimeCtx.Done():
			return
		case <-b.mediaWake:
		}
	}
}

func (s *Server) runNextProjectBotMedia(b *projectBotRuntime) bool {
	ctx, cancel := context.WithTimeout(s.runtimeCtx, 8*time.Minute)
	defer cancel()
	var id, project, name, kind, assignment string
	var sourceEvent int64
	var data []byte
	attempt := uuid.NewString()
	// Cover the gap between claiming the row and installing its cancellation handle.
	b.mediaMu.Lock()
	err := s.db.QueryRowContext(ctx, `update project_bot_media set state='processing',attempt=? where id=(
select m.id from project_bot_media m join project_bot_settings p on p.project_id=m.project_id and p.enabled=1
where m.state='queued' order by m.created_at,m.rowid limit 1) returning id,project_id,name,mime,data,event_id,
(select assignment_id from project_bot_events where id=event_id)`, attempt).Scan(&id, &project, &name, &kind, &data, &sourceEvent, &assignment)
	if err == nil {
		b.mediaID, b.mediaCancel = id, cancel
		b.mediaEvent, b.mediaAssignment = sourceEvent, assignment
	}
	b.mediaMu.Unlock()
	if err != nil {
		return false
	}
	s.broadcastStateEvent(stEvProjectBot, project)
	analysis, frames, err := s.analyzeProjectBotMedia(ctx, project, name, kind, data)
	state, detail := "ready", ""
	if err != nil {
		state, detail = "failed", err.Error()
		if len(frames) != 0 {
			state = "partial"
		}
	}
	if s.runtimeCtx.Err() == nil {
		finish, end := context.WithTimeout(s.runtimeCtx, 5*time.Second)
		defer end()
		if err := s.finishProjectBotMedia(finish, project, id, attempt, state, analysis, detail, frames); err != nil {
			log.Printf("[project bot] persist media outcome: %v", err)
		}
		s.notifyProjectBotMedia(project)
	}
	b.mediaMu.Lock()
	b.mediaID, b.mediaCancel = "", nil
	b.mediaEvent, b.mediaAssignment = 0, ""
	b.mediaMu.Unlock()
	return s.runtimeCtx.Err() == nil
}

func (s *Server) finishProjectBotMedia(ctx context.Context, project, id, attempt, state, analysis, detail string, frames []byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if len(frames) > 0 {
		var used int64
		if err := tx.QueryRowContext(ctx, `select coalesce(sum(size+case when id=? then 0 else coalesce(length(frames),0) end),0)
from project_bot_media where project_id=?`, id, project).Scan(&used); err != nil {
			return err
		}
		if used+int64(len(frames)) > projectBotMediaBudget {
			state, detail, frames = "failed", "附件存储已满，无法保存录屏画面", nil
		}
	}
	if _, err := tx.ExecContext(ctx, `update project_bot_media set state=?,analysis=?,frames=?,error=?,attempt='' where id=? and attempt=?`, state, truncateBotRunes(analysis, 18000), frames, detail, id, attempt); err != nil {
		return err
	}
	return tx.Commit()
}

type projectBotFrame struct {
	Seconds int    `json:"seconds"`
	JPEG    []byte `json:"jpeg"`
}

var projectBotFrameTime = regexp.MustCompile(`\bpts_time:([0-9]+(?:\.[0-9]+)?)\s`)
var projectBotInputAudio = regexp.MustCompile(`(?m)^[\t ]*Stream #0:[0-9]+[^:\r\n]*:[\t ]+Audio:`)

func (s *Server) analyzeProjectBotMedia(ctx context.Context, project, name, kind string, data []byte) (string, []byte, error) {
	key, err := s.projectBotMediaSecret(ctx, project)
	if err != nil {
		return "", nil, errors.New("无法读取媒体服务配置")
	}
	if strings.HasPrefix(kind, "video/") {
		return analyzeProjectBotRecording(ctx, key, name, data)
	}
	if key == "" {
		return "", nil, errors.New("请在 Bot 设置中配置语音转写密钥")
	}
	text, err := transcribeProjectBotAudio(ctx, key, name, data)
	return text, nil, err
}

func analyzeProjectBotRecording(ctx context.Context, key, name string, data []byte) (string, []byte, error) {
	binary := projectBotFFmpeg()
	if binary == "" {
		return "", nil, errors.New("当前设备没有 FFmpeg，无法提取录屏画面")
	}
	dir, err := os.MkdirTemp("", "milevia-bot-recording-")
	if err != nil {
		return "", nil, errors.New("无法准备录屏处理目录")
	}
	defer os.RemoveAll(dir)
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0700); err != nil {
		return "", nil, errors.New("无法准备录屏处理目录")
	}
	outputRoot, err := os.OpenRoot(work)
	if err != nil {
		return "", nil, errors.New("无法打开录屏处理目录")
	}
	defer outputRoot.Close()
	input := filepath.Join(work, "source"+filepath.Ext(name))
	if err := os.WriteFile(input, data, 0600); err != nil {
		return "", nil, errors.New("无法准备录屏副本")
	}
	// Parse only direct media containers. All options and output paths are owned by the server.
	decode, closeDecoder, err := projectBotRecordingDecoder(binary, dir, work)
	if err != nil {
		return "", nil, errors.New("无法初始化隔离的录屏解码器")
	}
	defer closeDecoder()
	base := []string{"-nostdin", "-hide_banner", "-loglevel", "info", "-protocol_whitelist", "file", "-format_whitelist", "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm", "-threads", "1", "-t", "300", "-i", input}
	run := func(args ...string) ([]byte, error) {
		return decode(ctx, append(append([]string(nil), base...), args...)...)
	}
	log, err := run("-an", "-vf", "select=isnan(prev_selected_t)+gte(t-prev_selected_t\\,10)+gt(scene\\,0.24)*gte(t-prev_selected_t\\,2),showinfo,scale=960:540:force_original_aspect_ratio=decrease", "-fps_mode", "vfr", "-frames:v", "30", "-threads", "1", "-q:v", "4", filepath.Join(work, "frame-%02d.jpg"))
	if err != nil {
		return "", nil, errors.New("录屏解码失败，请检查视频格式或重新上传")
	}
	timestamps := projectBotFrameTime.FindAllSubmatch(log, 30)
	var frames []projectBotFrame
	for i, timestamp := range timestamps {
		jpg, err := readProjectBotMediaFile(outputRoot, fmt.Sprintf("frame-%02d.jpg", i+1), 350<<10)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil || http.DetectContentType(jpg) != "image/jpeg" {
			return "", nil, errors.New("无法读取录屏关键帧")
		}
		seconds, err := strconv.ParseFloat(string(timestamp[1]), 64)
		if err != nil {
			return "", nil, errors.New("无法读取录屏画面时间")
		}
		frames = append(frames, projectBotFrame{Seconds: int(seconds), JPEG: jpg})
	}
	if len(frames) == 0 {
		return "", nil, errors.New("录屏没有可读取的画面")
	}
	text := "已提取录屏开头最多 5 分钟的画面"
	encoded, err := json.Marshal(frames)
	if err != nil || !projectBotInputAudio.Match(log) {
		return text, encoded, err
	}
	if key == "" {
		return text, encoded, errors.New("录屏画面可用。请配置媒体服务密钥后重试语音转写")
	}
	if _, err := run("-map", "0:a:0", "-vn", "-ac", "1", "-ar", "16000", "-f", "segment", "-segment_time", "30", "-reset_timestamps", "1", filepath.Join(work, "audio-%02d.wav")); err != nil {
		return text, encoded, errors.New("录屏画面可用，无法提取音轨")
	}
	var audioErr error
	for i := 0; i < 10; i++ {
		audio, err := readProjectBotMediaFile(outputRoot, fmt.Sprintf("audio-%02d.wav", i), 2<<20)
		if errors.Is(err, os.ErrNotExist) && i > 0 {
			break
		}
		if err != nil {
			audioErr = errors.New("录屏画面可用，部分音轨无法读取")
			break
		}
		transcript, err := transcribeProjectBotAudio(ctx, key, "recording.wav", audio)
		if err != nil {
			if audioErr == nil {
				audioErr = fmt.Errorf("录屏画面可用，部分音轨未转写：%w", err)
			}
			if ctx.Err() != nil {
				break
			}
			continue
		}
		text += fmt.Sprintf("\n约 %02d:%02d 起：%s", i/2, (i%2)*30, transcript)
	}
	return text, encoded, audioErr
}

func readProjectBotMediaFile(root *os.Root, name string, limit int64) ([]byte, error) {
	file, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("媒体文件类型或大小超出限制")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("媒体文件超出大小限制")
	}
	return data, err
}

func transcribeProjectBotAudio(ctx context.Context, key, name string, data []byte) (string, error) {
	if len(data) > 25_000_000 {
		return "", errors.New("语音转写需要小于 25 MB 的音频文件")
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("model", "gpt-transcribe"); err != nil {
		return "", err
	}
	file, err := form.CreateFormFile("file", name)
	if err != nil {
		return "", err
	}
	if _, err = file.Write(data); err != nil {
		return "", err
	}
	if err = form.Close(); err != nil {
		return "", err
	}
	var result struct {
		Text string `json:"text"`
	}
	if err = callProjectBotMediaAPI(ctx, key, "/audio/transcriptions", form.FormDataContentType(), &body, &result); err != nil {
		return "", err
	}
	if strings.TrimSpace(result.Text) == "" {
		return "", errors.New("未识别到可转写的语音")
	}
	return truncateBotRunes(redactAgentText(result.Text), 16000), nil
}

func callProjectBotMediaAPI(ctx context.Context, key, endpoint, contentType string, body io.Reader, result any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, projectBotMediaAPI+endpoint, body)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", contentType)
	client := &http.Client{Timeout: 3 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return errors.New("无法连接媒体服务，请检查网络后重试")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("媒体服务请求失败（HTTP " + strconv.Itoa(response.StatusCode) + "）")
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(result); err != nil {
		return errors.New("媒体服务返回了无法读取的结果")
	}
	return nil
}

func generateProjectBotImage(ctx context.Context, key, prompt string) ([]byte, error) {
	var result struct {
		Data []struct {
			Image string `json:"b64_json"`
		} `json:"data"`
	}
	body, err := json.Marshal(map[string]any{"model": "gpt-image-2.5-flare", "prompt": prompt, "n": 1, "output_format": "png"})
	if err != nil {
		return nil, err
	}
	if err := callProjectBotMediaAPI(ctx, key, "/images/generations", "application/json", bytes.NewReader(body), &result); err != nil {
		return nil, err
	}
	if len(result.Data) != 1 {
		return nil, errors.New("媒体服务没有返回图片")
	}
	data, err := base64.StdEncoding.DecodeString(result.Data[0].Image)
	if err != nil || len(data) == 0 || len(data) > 8<<20 || http.DetectContentType(data) != "image/png" {
		return nil, errors.New("媒体服务返回的图片格式或大小不受支持")
	}
	return data, nil
}
