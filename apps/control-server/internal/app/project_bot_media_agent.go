package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	_ "golang.org/x/image/webp"
)

type projectBotMediaContext struct {
	SourceEvent int64    `json:"sourceEvent"`
	Name        string   `json:"name"`
	Text        string   `json:"text,omitempty"`
	Images      []string `json:"images,omitempty"`
}

func loadProjectBotTurnMedia(ctx context.Context, q projectBotQueryer, turn projectBotTurn, cursor int64, dir string) ([]projectBotMediaContext, []AgentAttachment, error) {
	through := max(cursor, turn.ChatThrough)
	rows, err := q.QueryContext(ctx, `select e.id,m.name,m.mime,m.state,m.analysis,m.error,
 case when m.mime in ('image/png','image/jpeg','image/gif','image/webp','text/plain') and m.size<=5242880 then m.data end,m.frames
from project_bot_media m join project_bot_events e on e.id=m.event_id where e.assignment_id=?
and (e.kind<>'chat' or e.id<=?) and e.kind in ('chat','ask','work','code','answer','media')
and (?='' or (e.task_id=? and e.kind='answer') or (e.task_id='' and e.kind in ('work','code')) or exists(
 select 1 from project_bot_chat_actions r where r.message_id=e.id and
 (r.response=? or r.action_key=? or r.action_key=? or exists(select 1 from project_bot_questions x
 where x.assignment_id=e.assignment_id and x.task_id=? and r.action_key='answer_question:'||x.id))))
order by e.id desc,m.rowid limit 12`, turn.Assignment.ID, through, turn.TaskID, turn.TaskID, projectBotTaskCreated+turn.TaskID,
		projectBotChatRequirementsKey+turn.TaskID, "update_task:"+turn.TaskID, turn.TaskID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var contextParts []projectBotMediaContext
	var images []AgentAttachment
	imageBytes := 0
	addImage := func(data []byte, mime string) (string, error) {
		if len(images) >= 10 || imageBytes+len(data) > 15<<20 {
			return "", nil
		}
		config, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || config.Width <= 0 || config.Height <= 0 || int64(config.Width)*int64(config.Height) > 40_000_000 {
			return "", nil
		}
		index := len(images) + 1
		asset := AgentAttachment{MediaType: mime}
		if turn.Assignment.AgentID == projectBotCodexAgent {
			extension := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}[mime]
			asset.Path = filepath.Join(dir, fmt.Sprintf("attachment-%02d%s", index, extension))
			if err := os.WriteFile(asset.Path, data, 0600); err != nil {
				return "", err
			}
		} else {
			asset.Data = base64.StdEncoding.EncodeToString(data)
		}
		images = append(images, asset)
		imageBytes += len(data)
		return fmt.Sprintf("图片 %d", index), nil
	}
	for rows.Next() {
		var item projectBotMediaContext
		var kind, state, detail string
		var data, frames []byte
		if err := rows.Scan(&item.SourceEvent, &item.Name, &kind, &state, &item.Text, &detail, &data, &frames); err != nil {
			return nil, nil, err
		}
		if kind == "text/plain" && len(data) != 0 && utf8.Valid(data) {
			item.Text = truncateBotRunes(redactAgentText(string(data)), 6000)
		}
		if state == "failed" || state == "cancelled" {
			item.Text = "媒体分析不可用。" + detail
		}
		if state == "partial" {
			item.Text += "\n" + detail
		}
		if strings.HasPrefix(kind, "image/") {
			if label, err := addImage(data, kind); err != nil {
				return nil, nil, err
			} else if label != "" {
				item.Images = append(item.Images, label)
			} else {
				item.Text = "这张图片未进入当前模型输入，请使用大小合规的 PNG 或 JPEG，或单独发送此图。"
			}
		}
		if len(frames) > 0 {
			var recording []projectBotFrame
			if err := json.Unmarshal(frames, &recording); err != nil {
				return nil, nil, err
			}
			step := max(1, (len(recording)+5)/6)
			for i := 0; i < len(recording); i += step {
				frame := recording[i]
				label, err := addImage(frame.JPEG, "image/jpeg")
				if err != nil {
					return nil, nil, err
				}
				if label != "" {
					item.Images = append(item.Images, fmt.Sprintf("%s，约 %02d:%02d", label, frame.Seconds/60, frame.Seconds%60))
				}
			}
		}
		contextParts = append(contextParts, item)
	}
	return contextParts, images, rows.Err()
}

func projectBotImageArgs(args []string, images []AgentAttachment) []string {
	if len(images) == 0 {
		return args
	}
	withImages := slices.Clone(args[:len(args)-1])
	for _, image := range images {
		withImages = append(withImages, "--image", image.Path)
	}
	return append(withImages, args[len(args)-1])
}

type projectBotCheckMediaSource struct{ checkID, path string }

func (b *projectBotBridge) publishProjectBotMedia(ctx context.Context, name, note, filename string, data []byte, version int64, check *projectBotCheckMediaSource) (string, error) {
	if len(data) == 0 || len(data) > projectBotMediaBytes {
		return "", errors.New("媒体为空或超过 32 MiB")
	}
	mediaType := projectBotMediaType(filename, data)
	if mediaType == "application/octet-stream" || mediaType == "text/plain" {
		return "", errors.New("此文件不是支持预览的媒体格式")
	}
	part := projectBotMediaPart{ID: uuid.NewString(), Name: filename, MIME: mediaType, Size: int64(len(data))}
	a := b.turn.Assignment
	tx, err := b.server.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	current, err := loadProjectBotAssignment(ctx, tx, a.ProjectID, a.ID)
	if err != nil {
		return "", err
	}
	if b.turn.activeID(current) != b.turn.ID || current.State == "stopping" || current.State == "stop_uncertain" || (version > 0 && current.Result != version) {
		return "", errBotConflict
	}
	if name != "" {
		var existing string
		err = tx.QueryRowContext(ctx, `select r.response from project_bot_chat_actions r join project_bot_events e on e.id=r.message_id
 where e.assignment_id=? and r.action_key=?`, a.ID, name).Scan(&existing)
		if err == nil {
			return existing, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	event, err := projectBotMediaEvent(ctx, tx, a.ID, "media", note, b.turn.TaskID, version)
	if err != nil {
		return "", err
	}
	if err := insertProjectBotMedia(ctx, tx, a.ProjectID, "", event, part, data); err != nil {
		return "", err
	}
	if check != nil {
		if _, err := tx.ExecContext(ctx, `insert into project_bot_check_media(check_id,path,media_id) values(?,?,?)`, check.checkID, check.path, part.ID); err != nil {
			return "", err
		}
	}
	response := "已在对话中发布 " + filename
	if name != "" {
		var source int64
		if _, err := fmt.Sscanf(name, "generate_image:%d", &source); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `insert into project_bot_chat_actions(message_id,action_key,response) values(?,?,?)`, source, name, response); err != nil {
			return "", err
		}
	}
	if err := touchProjectBot(ctx, tx, a.ID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	b.server.broadcastStateEvent(stEvProjectBot, a.ProjectID)
	return response, nil
}

func (b *projectBotBridge) shareProjectBotMedia(ctx context.Context, filename string) (string, error) {
	b.codeMu.Lock()
	defer b.codeMu.Unlock()
	if !botReadablePath(filename) {
		return "", errors.New("请提供当前工作视图中的相对文件路径")
	}
	a := b.turn.Assignment
	var file projectBotFile
	var err error
	if a.Code {
		file, err = b.codeFile(ctx, projectBotCandidate{Parent: a.Result}, filename, false)
	} else {
		file, err = b.baseline().file(ctx, filename)
	}
	if err != nil {
		return "", err
	}
	if file.Deleted {
		return "", errors.New("当前结果版本没有此文件")
	}
	note := "来自当前固定项目快照"
	if a.Result > 0 {
		note = fmt.Sprintf("来自第 %d 版成果", a.Result)
	}
	return b.publishProjectBotMedia(ctx, "", note, path.Base(filename), file.Data, a.Result, nil)
}

func (b *projectBotBridge) publishProjectBotCheckMedia(ctx context.Context, checkID, name, state, task string) (string, error) {
	root, err := os.OpenRoot(filepath.Join(projectBotVerificationDirectory(checkID), "candidate"))
	if err != nil {
		return "", errors.New("验证工作副本已不可读")
	}
	defer root.Close()
	data, err := readProjectBotMediaFile(root, name, projectBotMediaBytes)
	if err != nil {
		return "", errors.New("无法读取验证媒体")
	}
	label := "候选验证产物"
	var version sql.NullInt64
	if err := b.server.db.QueryRowContext(ctx, `select result_version from project_bot_checks where id=? and state=?`, checkID, state).Scan(&version); err != nil {
		return "", err
	}
	if version.Valid {
		label = fmt.Sprintf("第 %d 版组合验证产物", version.Int64)
	}
	if state == "passed" {
		label += " · 检查通过"
	} else {
		label += " · 检查未通过"
	}
	if task != "" {
		label += " · 验证编号 " + checkID[:8]
	}
	return b.publishProjectBotMedia(ctx, "", label, path.Base(name), data, version.Int64, &projectBotCheckMediaSource{checkID: checkID, path: name})
}

func (b *projectBotBridge) generateProjectBotMedia(ctx context.Context, messageID int64, prompt string) (string, error) {
	b.codeMu.Lock()
	defer b.codeMu.Unlock()
	if !b.turn.chat() || messageID <= 0 || messageID > b.turn.ChatThrough || !botTextOK(strings.TrimSpace(prompt), projectBotMessageLimit) {
		return "", errBotConflict
	}
	a := b.turn.Assignment
	var accepted bool
	if err := b.server.db.QueryRowContext(ctx, `select exists(select 1 from project_bot_events e join project_bot_assignments a on a.id=e.assignment_id
 where e.id=? and e.assignment_id=? and e.kind='chat' and e.id>a.chat_cursor and a.chat_active=?)`, messageID, a.ID, b.turn.ID).Scan(&accepted); err != nil || !accepted {
		return "", errors.Join(errBotConflict, err)
	}
	operation := fmt.Sprintf("generate_image:%d", messageID)
	var receipt string
	if err := b.server.db.QueryRowContext(ctx, `select response from project_bot_chat_actions where message_id=? and action_key=?`, messageID, operation).Scan(&receipt); err == nil {
		return receipt, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	key, err := b.server.projectBotMediaSecret(ctx, a.ProjectID)
	if err != nil {
		return "", errors.New("无法读取媒体服务配置")
	}
	if key == "" {
		return "", errors.New("请在 Bot 设置中配置图片生成密钥")
	}
	data, err := generateProjectBotImage(ctx, key, prompt)
	if err != nil {
		return "", err
	}
	return b.publishProjectBotMedia(ctx, operation, "AI 生成图片", "生成图片.png", data, 0, nil)
}
