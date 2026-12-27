package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const projectBotFolderUnchanged = "原目录与固定快照中的文件和目录一致。"
const projectBotApplyOwner = "project-bot-apply"

type projectBotApplyOperation struct {
	AssignmentID string
	MessageID    int64
	Result       int64
	Revision     string
	Source       string
	Identity     string
	Container    string
	Files        []byte
	ProjectID    string
	Response     string
	State        string
}

func projectBotGitApplyCommand(ctx context.Context, root, source, patch string, args ...string) *exec.Cmd {
	flags := []string{"-c", "apply.ignoreWhitespace=no", "-c", "core.fsmonitor=false"}
	if source == "folder" {
		flags = append(flags, "-c", "core.autocrlf=false", "-c", "core.eol=lf")
	}
	cmd := exec.CommandContext(ctx, "git", append(append(flags, "apply", "--whitespace=nowarn"), args...)...)
	cmd.Dir, cmd.Env, cmd.Stdin = root, projectBotGitEnv(), strings.NewReader(patch)
	return cmd
}

func projectBotRunGitApply(ctx context.Context, root, source, patch string, args ...string) error {
	cmd := projectBotGitApplyCommand(ctx, root, source, patch, args...)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("Git 无法处理此成果补丁：%w %s", err, truncateBotRunes(redactAgentText(string(output)), 1000))
	}
	return nil
}

func (s *Server) loadProjectBotApplyOperation(ctx context.Context, messageID int64) (projectBotApplyOperation, error) {
	var op projectBotApplyOperation
	err := s.db.QueryRowContext(ctx, `select o.assignment_id,o.message_id,o.result_version,o.revision,o.source,o.directory_identity,o.container,o.files,o.response,o.state,a.project_id
from project_bot_apply_operations o join project_bot_assignments a on a.id=o.assignment_id where o.message_id=?`, messageID).
		Scan(&op.AssignmentID, &op.MessageID, &op.Result, &op.Revision, &op.Source, &op.Identity, &op.Container, &op.Files, &op.Response, &op.State, &op.ProjectID)
	return op, err
}

func (s *Server) recoverProjectBotApplyOperations(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `select message_id from project_bot_apply_operations where state='pending' order by message_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var messageID int64
		if err := rows.Scan(&messageID); err != nil {
			return err
		}
		ids = append(ids, messageID)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, messageID := range ids {
		recoverCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		s.projectLifecycleMu.Lock()
		_, err := s.recoverProjectBotApplyOperation(recoverCtx, messageID)
		s.projectLifecycleMu.Unlock()
		cancel()
		if err != nil {
			log.Printf("[project bot] recover apply operation for message %d: %v", messageID, err)
		}
	}
	return nil
}

// The caller holds projectLifecycleMu. Recovery only reads the project.
func (s *Server) recoverProjectBotApplyOperation(ctx context.Context, messageID int64) (string, error) {
	op, err := s.loadProjectBotApplyOperation(ctx, messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if op.State != "pending" {
		return op.Response, nil
	}
	if quiet, err := supervisionContainerQuiescent(op.Container); err != nil || !quiet {
		return "", errors.Join(err, errors.New("尚未确认成果写入进程退出，请稍后重试"))
	}
	project, err := s.getProjectByID(ctx, op.ProjectID)
	if err != nil {
		return "", err
	}
	release, err := s.beginWorkspaceOperationAtPath(project, project.Path, projectBotApplyOwner)
	if err != nil {
		return "", err
	}
	defer release()
	root, source, err := projectBotSource(project.Path)
	if err != nil {
		return "", err
	}
	identity, err := workspaceDirectoryIdentity(root)
	if err != nil {
		return "", err
	}
	sameBaseline := source == op.Source && identity == op.Identity
	if sameBaseline && source == "git" {
		head, err := projectBotGit(ctx, root, 1024, "rev-parse", "HEAD")
		if err != nil {
			return "", err
		}
		sameBaseline = strings.TrimSpace(string(head)) == op.Revision
	}
	state := "conflict"
	reply := fmt.Sprintf("无法确认第 %d 版成果的文件全部写入，请核对项目目录。", op.Result)
	if sameBaseline {
		var files []projectBotApplyFile
		if err := json.Unmarshal(op.Files, &files); err != nil {
			return "", err
		}
		if len(files) == 0 {
			return "", errors.New("成果应用记录缺少文件指纹")
		}
		before, after, err := projectBotApplyMatches(ctx, root, files)
		if err != nil {
			return "", err
		}
		if before {
			state, reply = "interrupted", fmt.Sprintf("第 %d 版成果的应用已中断，相关文件与应用前一致。仍需应用时，请重新发送确认消息。", op.Result)
		} else if after {
			state, reply = "applied", fmt.Sprintf("第 %d 版成果已应用到项目原目录，已核对文件并补录回执。", op.Result)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := recordProjectBotApplyReceipt(ctx, tx, op.AssignmentID, op.MessageID, reply); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `update project_bot_apply_operations set state=?,response=?,updated_at=? where message_id=? and state='pending'`, state, reply, time.Now().UTC(), op.MessageID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	s.broadcastStateEvent(stEvProjectBot, op.ProjectID)
	return reply, nil
}

func (b *projectBotBridge) applyProjectBotResult(ctx context.Context, messageID int64) (string, error) {
	s := b.server
	s.projectLifecycleMu.Lock()
	defer s.projectLifecycleMu.Unlock()
	project, err := s.getProjectByID(ctx, b.turn.Assignment.ProjectID)
	if err != nil || !projectBotSupported(project) {
		return "", errors.Join(err, errBotConflict)
	}
	a, err := loadProjectBotAssignment(ctx, s.db, project.ID, b.turn.Assignment.ID)
	if err != nil {
		return "", err
	}
	if a.chatActive != b.turn.ID || messageID <= a.chatCursor || messageID > b.turn.ChatThrough || a.active != "" || a.Result == 0 {
		return "", errors.New("请等正在执行的工作收尾，并先取得已验收成果")
	}
	var userText, previous string
	err = s.db.QueryRowContext(ctx, `select e.text,coalesce((select response from project_bot_chat_actions where message_id=e.id and action_key='apply_results:workspace'),'')
from project_bot_events e where e.id=? and e.assignment_id=? and e.kind='chat'`, messageID, a.ID).Scan(&userText, &previous)
	if err != nil || previous != "" {
		return previous, err
	}
	if reply, err := s.recoverProjectBotApplyOperation(ctx, messageID); err != nil || reply != "" {
		return reply, err
	}
	// A later confirmation can arrive after the chat cursor passed the old one.
	var pendingMessage int64
	err = s.db.QueryRowContext(ctx, `select o.message_id from project_bot_apply_operations o
join project_bot_assignments a on a.id=o.assignment_id where a.project_id=? and o.state='pending' order by o.message_id limit 1`, project.ID).Scan(&pendingMessage)
	if err == nil {
		if _, err := s.recoverProjectBotApplyOperation(ctx, pendingMessage); err != nil {
			return "", err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	release, err := s.beginWorkspaceOperationAtPath(project, project.Path, projectBotApplyOwner)
	if err != nil {
		return "", err
	}
	defer release()
	command := fmt.Sprintf("确认应用第 %d 版成果", a.Result)
	confirm := strings.TrimSpace(userText) == command
	if strings.HasPrefix(strings.TrimSpace(userText), "确认应用第") && !confirm {
		return "", errors.New("待应用成果的版本已变化，请重新预览")
	}
	baseline := projectBotBaseline{db: s.db, path: project.Path, revision: a.Revision}
	root, source, err := projectBotSource(project.Path)
	if err != nil {
		return "", err
	}
	if (source == "folder") != (baseline.folderID() != "") {
		return "", errors.New("项目目录类型已变化")
	}
	if source == "folder" {
		drift, err := baseline.folderDrift(ctx)
		if err != nil || drift != projectBotFolderUnchanged {
			return "", errors.Join(err, errors.New("原目录与固定快照不一致或无法核对，请检查当前目录"))
		}
	} else {
		head, err := projectBotGit(ctx, root, 1024, "rev-parse", "HEAD")
		if err != nil || strings.TrimSpace(string(head)) != a.Revision {
			return "", errors.Join(err, errors.New("当前 Git 提交与成果基线不一致"))
		}
		status, err := projectBotGit(ctx, root, 1<<20, "status", "--porcelain", "--untracked-files=all")
		if err != nil || len(status) != 0 {
			return "", errors.Join(err, errors.New("项目目录存在未提交改动，请先处理后再应用"))
		}
	}
	files, err := projectBotOverlay(ctx, s.db, a.ID, a.Result, "")
	if err != nil {
		return "", err
	}
	patch, err := baseline.diff(ctx, nil, files)
	if err != nil {
		return "", err
	}
	if patch == "" {
		return "该版本没有需要写入的文件变更", nil
	}
	if source == "git" {
		if err := baseline.checkGitApplyPaths(ctx, root, files); err != nil {
			return "", err
		}
	}
	if err := projectBotRunGitApply(ctx, root, source, patch, "--check"); err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := b.validateProjectBotApplication(ctx, tx, a, messageID, confirm); err != nil {
		return "", err
	}
	reply := fmt.Sprintf("第 %d 版成果的补丁预检通过。请查看补丁，确认后单独发送「%s」。", a.Result, command)
	if confirm {
		var preview bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_events where assignment_id=? and kind='apply_preview' and result_version=? and id<?)`, a.ID, a.Result, messageID).Scan(&preview); err != nil {
			return "", err
		}
		if !preview {
			return "", errors.New("请先让 Bot 预检并展示此版本的交付补丁")
		}
		reply = fmt.Sprintf("第 %d 版成果已应用到项目原目录。", a.Result)
		// Folder baseline reads use the database, so release this transaction first.
		tx.Rollback()
		return b.writeProjectBotResult(ctx, a, messageID, root, source, patch, reply, baseline, files)
	}
	ready, err := projectBotDeliveryReady(ctx, tx, a)
	if err != nil {
		return "", err
	}
	if !ready {
		reply = fmt.Sprintf("第 %d 版候选的补丁预检通过。组合验收通过后可确认应用。", a.Result)
	}
	if _, err := tx.ExecContext(ctx, `insert into project_bot_events(assignment_id,kind,text,at,result_version) values(?,'apply_preview',?,CURRENT_TIMESTAMP,?)`, a.ID, reply, a.Result); err != nil {
		return "", err
	}
	if _, err := shareProjectBotResults(ctx, tx, a); err != nil {
		return "", err
	}
	if err := recordProjectBotApplyReceipt(ctx, tx, a.ID, messageID, reply); err != nil {
		return "", err
	}

	if err := tx.Commit(); err != nil {
		return "", err
	}
	s.broadcastStateEvent(stEvProjectBot, a.ProjectID)
	return reply, nil
}

func (b *projectBotBridge) validateProjectBotApplication(ctx context.Context, tx *sql.Tx, a projectBotAssignment, messageID int64, confirm bool) error {
	current, err := loadProjectBotAssignment(ctx, tx, a.ProjectID, a.ID)
	if err != nil || current.Result != a.Result || current.chatActive != b.turn.ID || current.chatCursor >= messageID || current.active != "" || current.State == "stopping" || current.State == "stop_uncertain" {
		return errors.Join(err, errBotConflict)
	}
	if pending, err := projectBotHasChatAfter(ctx, tx, a.ID, messageID); err != nil || pending {
		return errors.Join(err, errors.New("请先处理后发的消息，再应用成果"))
	}
	if enabled, err := projectBotEnabled(ctx, tx, a.ProjectID); err != nil || !enabled {
		return errors.Join(err, errBotDisabled)
	}
	if pending, err := projectBotHasUnconfirmedChecks(ctx, tx, a.ID); err != nil || pending {
		return errors.Join(err, errors.New("请等待验证进程全部退出后再应用成果"))
	}
	if confirm {
		if ready, err := projectBotDeliveryReady(ctx, tx, current); err != nil || !ready {
			return errors.Join(err, errors.New("当前组合版本尚未完成验收，请在验收通过后应用到原目录"))
		}
	}
	return nil
}

func recordProjectBotApplyReceipt(ctx context.Context, tx *sql.Tx, assignment string, messageID int64, reply string) error {
	if err := appendProjectBotEvent(ctx, tx, assignment, "status", reply, ""); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `insert into project_bot_chat_actions(message_id,action_key,response) values(?,'apply_results:workspace',?)`, messageID, reply); err != nil {
		return err
	}
	return touchProjectBot(ctx, tx, assignment)
}

func (b *projectBotBridge) writeProjectBotResult(ctx context.Context, a projectBotAssignment, messageID int64, root, source, patch, reply string, baseline projectBotBaseline, overlay map[string]projectBotFile) (string, error) {
	s := b.server
	identity, err := workspaceDirectoryIdentity(root)
	if err != nil {
		return "", err
	}
	files, err := baseline.captureProjectBotApplyFiles(ctx, root, overlay, source == "git")
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", errors.New("成果没有可核对的文件变更")
	}
	raw, err := json.Marshal(files)
	if err != nil {
		return "", err
	}
	container := supervisionJobPrefix + uuid.NewString()
	if _, err := s.db.ExecContext(ctx, `insert into project_bot_apply_operations(assignment_id,message_id,result_version,revision,source,directory_identity,container,files,response,created_at,updated_at)
values(?,?,?,?,?,?,?,?,'',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, a.ID, messageID, a.Result, a.Revision, source, identity, container, raw); err != nil {
		return "", err
	}
	writeAttempted := false
	defer func() {
		if !writeAttempted {
			// The SQL transaction has rolled back first. Let the same confirmation retry.
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			if _, err := s.db.ExecContext(cleanupCtx, `delete from project_bot_apply_operations where message_id=? and state='pending'`, messageID); err != nil {
				log.Printf("[project bot] clear unstarted apply operation: %v", err)
			}
		}
	}()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := b.validateProjectBotApplication(ctx, tx, a, messageID, true); err != nil {
		return "", err
	}
	if err := recordProjectBotApplyReceipt(ctx, tx, a.ID, messageID, reply); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `update project_bot_apply_operations set state='applied',response=?,updated_at=? where message_id=? and state='pending'`, reply, time.Now().UTC(), messageID); err != nil {
		return "", err
	}
	currentIdentity, err := workspaceDirectoryIdentity(root)
	if err != nil || currentIdentity != identity {
		return "", errors.Join(err, errors.New("项目目录已变化，请重新预检"))
	}
	before, _, err := projectBotApplyMatches(ctx, root, files)
	if err != nil || !before {
		return "", errors.Join(err, errors.New("确认后项目文件已变化，请重新预检"))
	}
	cmd := projectBotGitApplyCommand(ctx, root, source, patch)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	_, _, quiet, err := runSupervisionContainedCommand(ctx, cmd, container, func(_ supervisionProcessIdentity, resume func() error) error {
		writeAttempted = true
		return resume()
	})
	if err != nil || !quiet {
		writeAttempted = writeAttempted || !quiet
		return "", errors.Join(err, errors.New("成果写入未确认："+truncateBotRunes(redactAgentText(stderr.String()), 1000)))
	}
	_, after, err := projectBotApplyMatches(ctx, root, files)
	if err != nil || !after {
		return "", errors.Join(err, errors.New("无法核对成果写入后的文件，请检查项目目录"))
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	s.broadcastStateEvent(stEvProjectBot, a.ProjectID)
	return reply, nil
}

type projectBotApplyFile struct {
	Path      string
	Before    string
	After     string
	AfterCRLF string `json:",omitempty"`
}

func projectBotApplyFileHash(root *os.Root, name string) (string, error) {
	if !projectBotEditablePath(name) {
		return "", errors.New("成果路径无效")
	}
	local, err := filepath.Localize(name)
	if err != nil {
		return "", err
	}
	for parent := filepath.Dir(local); parent != "."; parent = filepath.Dir(parent) {
		info, err := root.Lstat(parent)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() || projectBotSnapshotReparsePoint(info) {
			return "", fmt.Errorf("无法核对成果文件的父目录：%s", name)
		}
	}
	info, err := root.Lstat(local)
	if errors.Is(err, os.ErrNotExist) {
		return "missing", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || projectBotSnapshotReparsePoint(info) || info.Size() > 2*projectBotFileLimit {
		return "", fmt.Errorf("无法核对成果文件：%s", name)
	}
	entry, err := projectBotCaptureSnapshotFile(root, nil, name, info)
	return entry.hash, err
}

func projectBotApplyMatches(ctx context.Context, path string, files []projectBotApplyFile) (before, after bool, err error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return false, false, err
	}
	defer root.Close()
	before, after = true, true
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return false, false, err
		}
		hash, err := projectBotApplyFileHash(root, file.Path)
		if err != nil {
			return false, false, err
		}
		before = before && hash == file.Before
		after = after && (hash == file.After || hash == file.AfterCRLF)
	}
	return before, after, nil
}

func (b projectBotBaseline) captureProjectBotApplyFiles(ctx context.Context, path string, files map[string]projectBotFile, git bool) ([]projectBotApplyFile, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	result := make([]projectBotApplyFile, 0, len(files))
	for _, file := range files {
		old, err := b.file(ctx, file.Path)
		if err != nil {
			return nil, err
		}
		if old.hash() == file.hash() {
			continue
		}
		before, err := projectBotApplyFileHash(root, file.Path)
		if err != nil {
			return nil, err
		}
		fingerprint := projectBotApplyFile{Path: file.Path, Before: before, After: file.hash()}
		// Git can check out LF blobs as CRLF. Accept the whole-file equivalent,
		// except when it would match the unchanged working copy.
		if git && !file.Deleted && utf8.Valid(file.Data) && !strings.ContainsAny(string(file.Data), "\r\x00") && strings.Contains(string(file.Data), "\n") {
			file.Data = []byte(strings.ReplaceAll(string(file.Data), "\n", "\r\n"))
			if hash := file.hash(); hash != before {
				fingerprint.AfterCRLF = hash
			}
		}
		result = append(result, fingerprint)
	}
	return result, nil
}

func (b projectBotBaseline) checkGitApplyPaths(ctx context.Context, root string, files map[string]projectBotFile) error {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, file.Path)
	}
	slices.Sort(paths)
	// Query literal paths in batches to stay within the Windows command line limit.
	for chunk := range slices.Chunk(paths, 32) {
		out, err := projectBotGit(ctx, root, 1<<20, append([]string{"ls-files", "-v", "-z", "--"}, chunk...)...)
		if err != nil {
			return err
		}
		for record := range strings.SplitSeq(string(out), "\x00") {
			// Lowercase denotes assume-unchanged. S denotes skip-worktree.
			if len(record) < 3 || record[1] != ' ' || (record[0] != 'S' && (record[0] < 'a' || record[0] > 'z')) {
				continue
			}
			path := record[2:]
			file, ok := files[strings.ToLower(path)]
			if !ok {
				continue
			}
			old, err := b.file(ctx, file.Path)
			if err != nil {
				return err
			}
			if old.hash() != file.hash() {
				return fmt.Errorf("成果涉及 Git 跳过检查的文件 %s，请先核对该文件的工作区状态", redactAgentText(path))
			}
		}
	}
	return nil
}
