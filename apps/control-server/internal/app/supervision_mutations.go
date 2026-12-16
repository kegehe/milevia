package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// supervisionPathKey 按清单记录的大小写语义折叠路径：大小写不敏感的文件系统上
// src/App.go 与 src/app.go 是同一个文件，范围包含、原始版本查找和结果比对都必须
// 按同一事实比较，否则 Agent 只能改写路径大小写才能恢复。
func supervisionPathKey(manifest supervisionWorkspaceManifest, name string) string {
	if supervisionManifestWindows(manifest) {
		return strings.ToLower(name)
	}
	return name
}

func supervisionScopeContains(manifest supervisionWorkspaceManifest, scopes []string, name string) bool {
	key := supervisionPathKey(manifest, name)
	for _, scope := range scopes {
		scopeKey := supervisionPathKey(manifest, scope)
		if key == scopeKey || strings.HasPrefix(key, scopeKey+"/") {
			return true
		}
	}
	return false
}

func validateSupervisionEdits(edits []supervisionEdit, plan supervisionTaskPlan, pc supervisionProjectContext) error {
	if len(edits) > 100 {
		return errors.New("单轮文件变更超过100项")
	}
	seen := map[string]bool{}
	entries := map[string]supervisionSnapshotEntry{}
	for _, entry := range pc.Manifest.Entries {
		entries[supervisionPathKey(pc.Manifest, entry.Path)] = entry
	}
	for _, e := range edits {
		key := supervisionPathKey(pc.Manifest, e.Path)
		if !supervisionScopeContains(pc.Manifest, plan.Scope, e.Path) || seen[key] || supervisionIsRule(e.Path) {
			return errors.New("文件变更越出范围、重复或尝试修改项目规则")
		}
		seen[key] = true
		probe := plan
		probe.Scope = []string{e.Path}
		if err := validateSupervisionPlan(&probe, pc.Manifest); err != nil {
			return err
		}
		previous, exists := entries[key]
		if exists && (previous.Kind != "file" || previous.Gap != "" || previous.SHA256 != e.BaseSHA256) {
			return errors.New("文件原始版本不匹配或不可安全修改")
		}
		if !exists && (e.BaseSHA256 != "" || e.Delete) {
			return errors.New("新文件不能带已有版本或删除指令")
		}
		if e.Replacements != nil {
			if e.Content != "" || e.Delete || !exists || len(*e.Replacements) == 0 || len(*e.Replacements) > 100 {
				return errors.New("局部替换只允许用于已有文件，且不能与完整内容或删除指令同时提供")
			}
			for _, replacement := range *e.Replacements {
				if replacement.Find == "" || len(replacement.Find) > supervisionSnapshotFileLimit || len(replacement.Replace) > supervisionSnapshotFileLimit || strings.IndexByte(replacement.Find, 0) >= 0 || strings.IndexByte(replacement.Replace, 0) >= 0 || redactAgentText(replacement.Find) != replacement.Find || redactAgentText(replacement.Replace) != replacement.Replace {
					return errors.New("局部替换包含空锚点、超限内容、二进制或敏感内容")
				}
			}
			continue
		}
		if len(e.Content) > supervisionSnapshotFileLimit || strings.IndexByte(e.Content, 0) >= 0 || redactAgentText(e.Content) != e.Content {
			return errors.New("文件内容超限、为二进制或包含敏感内容")
		}
		if e.Delete && e.Content != "" {
			return errors.New("删除文件不能同时写入内容")
		}
	}
	return nil
}

func applySupervisionTextReplacements(content string, replacements []supervisionTextReplacement) (string, error) {
	for _, replacement := range replacements {
		first := strings.Index(content, replacement.Find)
		if first < 0 || strings.Index(content[first+1:], replacement.Find) >= 0 {
			return "", errors.New("局部替换锚点必须恰好匹配一次")
		}
		content = strings.Replace(content, replacement.Find, replacement.Replace, 1)
		if len(content) > supervisionSnapshotFileLimit {
			return "", errors.New("局部替换后的文件超过大小上限")
		}
	}
	return content, nil
}

func expandSupervisionTextReplacements(edits []supervisionEdit, readOriginal func(supervisionEdit) ([]byte, error)) ([]supervisionEdit, error) {
	for index := range edits {
		if edits[index].Replacements == nil {
			continue
		}
		original, err := readOriginal(edits[index])
		if err != nil {
			return nil, fmt.Errorf("无法读取局部替换文件 %q 的基线：%w", edits[index].Path, err)
		}
		if supervisionSHA256(original) != edits[index].BaseSHA256 {
			return nil, errSupervisionSnapshotChanged
		}
		content, err := applySupervisionTextReplacements(string(original), *edits[index].Replacements)
		if err != nil {
			return nil, fmt.Errorf("文件 %q 的局部替换无效：%w", edits[index].Path, err)
		}
		edits[index].Content = content
		edits[index].Replacements = nil
	}
	return edits, nil
}

func supervisionRootPathSafe(root *os.Root, name string) error {
	for prefix := path.Dir(name); prefix != "."; prefix = path.Dir(prefix) {
		info, err := root.Lstat(filepath.FromSlash(prefix))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("文件变更祖先不是普通目录")
		}
	}
	return nil
}

func (s *Server) applySupervisionEdits(ctx context.Context, permit supervisionExecutionPermit, j supervisionRoleJob, edits []supervisionEdit) (revision string, resultErr error) {
	ss, err := loadSupervisionSession(ctx, s.db, permit.Decision.SessionID)
	if err != nil {
		return "", err
	}
	pc, err := loadSupervisionProjectContext(ctx, s.db, ss.ID, "current")
	if err != nil {
		return "", err
	}
	if pc.RevisionID != j.InputRevision {
		return "", errSupervisionSnapshotChanged
	}
	var plan supervisionPlanVersion
	var admission WorkspaceAdmission
	var source supervisionWorkspaceSource
	err = s.withSupervisionTx(ctx, ss.ID, time.Now().UTC(), func(tx *sql.Tx, next map[string]WorkspaceAdmission, current *supervisionSession) error {
		if current.Control != "" || current.StateVersion != permit.Decision.ExpectedStateVersion {
			return errSupervisionState
		}
		if _, err := checkSupervisionExecutionTx(ctx, tx, current, permit); err != nil {
			return err
		}
		var ok bool
		admission, ok = next[current.AdmissionID]
		if !ok || admission.State != "owned" || admission.Epoch != current.AdmissionEpoch || s.admissionHasOperationsLocked(admission) {
			return errWorkspaceNotQuiescent
		}
		var err error
		plan, err = supervisionTaskPlanTx(ctx, tx, current.ID, j.TaskID)
		if err != nil {
			return err
		}
		source, err = s.supervisionWorkspaceSourceTx(ctx, tx, current, admission)
		if err != nil {
			return err
		}
		return validateSupervisionEdits(edits, plan.Plan, pc)
	})
	if err != nil {
		return "", err
	}
	// 编辑与前后对比都绑定在已接受的基线上：忽略配置在之后变化时，本次
	// 变更仍按原范围应用与核对，漂移由下一次采集显式要求接受。
	requested := edits
	edits, err = expandSupervisionTextReplacements(append([]supervisionEdit(nil), requested...), func(edit supervisionEdit) ([]byte, error) {
		return s.supervisionRevisionContent(ctx, ss.ID, j.InputRevision, edit.Path)
	})
	if err != nil {
		return "", err
	}
	if err := validateSupervisionEdits(edits, plan.Plan, pc); err != nil {
		return "", err
	}
	source.Ignores = supervisionBaselineIgnores(pc.Manifest.Ignored)
	source.Sticky = normalizeSupervisionSticky(supervisionOverBudgetPaths(pc.Manifest))
	observed, err := source.collectMode(ctx, s, true)
	if err != nil {
		return "", err
	}
	if observed.RevisionID != pc.RevisionID || observed.RulesHash != pc.RulesHash {
		return "", errSupervisionSnapshotChanged
	}
	if len(edits) == 0 {
		return pc.RevisionID, nil
	}
	if source.Control != nil {
		return s.applySupervisionTargetEdits(ctx, source, permit, j, plan.Plan, pc, observed, edits, requested)
	}
	raw, _ := json.Marshal(edits)
	err = s.withSupervisionTx(ctx, ss.ID, time.Now().UTC(), func(tx *sql.Tx, _ map[string]WorkspaceAdmission, current *supervisionSession) error {
		if current.Control != "" || current.StateVersion != permit.Decision.ExpectedStateVersion {
			return errSupervisionState
		}
		if _, err := checkSupervisionExecutionTx(ctx, tx, current, permit); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `insert into supervision_mutations(execution_id,session_id,state,edits,created_at) values (?,?,'applying',?,?)`, j.ExecutionID, ss.ID, string(raw), time.Now().UTC())
		return err
	})
	if err != nil {
		return "", err
	}
	defer func() {
		settleCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := s.finishSupervisionMutation(settleCtx, ss.ID, j.ExecutionID, revision, edits, resultErr)
		resultErr = errors.Join(resultErr, err)
	}()
	root, err := os.OpenRoot(admission.OriginalPath)
	if err != nil {
		return "", err
	}
	defer root.Close()
	for _, e := range edits {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := verifyWorkspaceAdmissionPath(admission); err != nil {
			return "", err
		}
		if err := supervisionRootPathSafe(root, e.Path); err != nil {
			return "", err
		}
		name := filepath.FromSlash(e.Path)
		info, statErr := root.Lstat(name)
		mode := os.FileMode(0644)
		if statErr == nil {
			if !info.Mode().IsRegular() {
				return "", errors.New("写入目标被替换为链接或特殊文件")
			}
			data, err := root.ReadFile(name)
			if err != nil {
				return "", err
			}
			if supervisionSHA256(data) != e.BaseSHA256 {
				return "", errSupervisionSnapshotChanged
			}
			mode = info.Mode().Perm()
		} else if !errors.Is(statErr, os.ErrNotExist) || e.BaseSHA256 != "" {
			return "", errSupervisionSnapshotChanged
		}
		if e.Delete {
			if err := root.Remove(name); err != nil {
				return "", err
			}
			continue
		}
		if err := root.MkdirAll(filepath.Dir(name), 0755); err != nil {
			return "", err
		}
		temp := filepath.Join(filepath.Dir(name), ".milevia-write-"+uuid.NewString())
		file, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return "", err
		}
		_, writeErr := file.Write([]byte(e.Content))
		syncErr := file.Sync()
		closeErr := file.Close()
		if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
			_ = root.Remove(temp)
			return "", err
		}
		if err := root.Rename(temp, name); err != nil {
			_ = root.Remove(temp)
			return "", err
		}
	}
	after, err := collectSupervisionWorkspaceSticky(ctx, admission, s.checkpointStorageRoot(), source.Ignores, source.Sticky)
	if err != nil {
		return "", err
	}
	if err := validateSupervisionMutationResult(observed, after, edits); err != nil {
		return "", err
	}
	return after.RevisionID, nil
}

func validateSupervisionMutationResult(observed, after supervisionCollectedContext, edits []supervisionEdit) error {
	if after.RulesHash != observed.RulesHash {
		return errSupervisionSnapshotChanged
	}
	// 大小写不敏感的文件系统上，写入后的清单保留磁盘上的大小写，可能与编辑路径
	// 只差大小写；按清单语义折叠后比对。
	manifest := after.Manifest
	allowed := map[string]supervisionEdit{}
	for _, e := range edits {
		allowed[supervisionPathKey(manifest, e.Path)] = e
	}
	beforeEntries := map[string]supervisionSnapshotEntry{}
	for _, e := range observed.Manifest.Entries {
		beforeEntries[supervisionPathKey(manifest, e.Path)] = e
	}
	for _, entry := range after.Manifest.Entries {
		entryKey := supervisionPathKey(manifest, entry.Path)
		previous, existed := beforeEntries[entryKey]
		delete(beforeEntries, entryKey)
		if previous == entry {
			continue
		}
		if edit, ok := allowed[entryKey]; ok {
			if edit.Delete || entry.Kind != "file" || entry.Gap != "" || entry.SHA256 != supervisionSHA256([]byte(edit.Content)) {
				return errSupervisionSnapshotChanged
			}
			continue
		}
		if !existed && entry.Kind == "directory" {
			parentOfEdit := false
			entryKey := supervisionPathKey(manifest, entry.Path)
			for _, edit := range edits {
				if strings.HasPrefix(supervisionPathKey(manifest, edit.Path), entryKey+"/") {
					parentOfEdit = true
				}
			}
			if parentOfEdit {
				continue
			}
		}
		return errSupervisionSnapshotChanged
	}
	for name := range beforeEntries {
		edit, ok := allowed[name]
		if !ok || !edit.Delete {
			return errSupervisionSnapshotChanged
		}
	}
	return nil
}

// Called only after local file handles have closed and the writer has ended.
func (s *Server) finishSupervisionMutation(ctx context.Context, sessionID, executionID, revision string, edits []supervisionEdit, resultErr error) error {
	return s.withSupervisionTx(ctx, sessionID, time.Now().UTC(), func(tx *sql.Tx, _ map[string]WorkspaceAdmission, current *supervisionSession) error {
		state := "completed"
		if resultErr != nil {
			state = "unknown"
			if current.Control != "stop" {
				current.State, current.Reason, current.ClockAt = "needs_input", "file_application_incomplete", nil
			}
			current.StateVersion++
		}
		if _, err := tx.ExecContext(ctx, `update supervision_mutations set state=? where execution_id=?`, state, executionID); err != nil {
			return err
		}
		return appendSupervisionEventTx(ctx, tx, current, "files."+state, map[string]any{"executionId": executionID, "paths": editsPaths(edits), "revisionId": revision}, time.Now().UTC())
	})
}

func editsPaths(edits []supervisionEdit) []string {
	out := make([]string, 0, len(edits))
	for _, e := range edits {
		out = append(out, e.Path)
	}
	return out
}
