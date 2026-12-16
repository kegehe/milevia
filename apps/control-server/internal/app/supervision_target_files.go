package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kegehe/milevia/apps/control-server/internal/targetexec"
)

type supervisionTargetCapture struct {
	RevisionID       string                       `json:"revisionId"`
	RulesHash        string                       `json:"rulesHash"`
	Manifest         supervisionWorkspaceManifest `json:"manifest"`
	Rules            []supervisionSourceRule      `json:"rules"`
	BlobBatch        bool                         `json:"blobBatch,omitempty"`
	CaptureSize      int                          `json:"captureSize,omitempty"`
	TextReplacements bool                         `json:"textReplacements,omitempty"`
}

type supervisionTargetSnapshotRequest struct {
	Ignores      []string `json:"ignores"`
	OverBudget   []string `json:"overBudget"`
	TransferID   string   `json:"transferId,omitempty"`
	RetainBlobs  bool     `json:"retainBlobs,omitempty"`
	Paged        bool     `json:"paged,omitempty"`
	ManifestOnly bool     `json:"manifestOnly,omitempty"`
}

type supervisionTargetTransferKey struct {
	id, sessionID, workspaceID       string
	ownerEpoch, authorizationVersion int64
	reconcile                        bool
}

func supervisionTargetSnapshotKey(request targetexec.Request, transferID string) supervisionTargetTransferKey {
	return supervisionTargetTransferKey{
		id: transferID, sessionID: request.SessionID, workspaceID: request.WorkspaceID,
		ownerEpoch: request.OwnerEpoch, authorizationVersion: request.AuthorizationVersion,
		reconcile: strings.HasSuffix(request.Method, ".reconcile"),
	}
}

const (
	supervisionTargetSnapshotIdle      = time.Minute
	supervisionTargetSnapshotTransfers = 8
	supervisionTargetSnapshotBytes     = 320 << 20
)

type supervisionTargetSnapshotTransfer struct {
	key             supervisionTargetTransferKey
	ignores, sticky []string
	collected       supervisionCollectedContext
	captureBody     []byte
	size            int
	expiresAt       time.Time
	timer           *time.Timer
}

func (r *supervisionTargetRuntime) retainSnapshotTransfer(transfer *supervisionTargetSnapshotTransfer) bool {
	transfer.size = len(transfer.captureBody)
	for _, body := range transfer.collected.Blobs {
		transfer.size += len(body)
	}
	r.snapshotTransferMu.Lock()
	defer r.snapshotTransferMu.Unlock()
	if r.snapshotTransfers == nil {
		r.snapshotTransfers = make(map[supervisionTargetTransferKey]*supervisionTargetSnapshotTransfer)
	}
	r.removeSnapshotTransferLocked(transfer.key)
	if len(r.snapshotTransfers) >= supervisionTargetSnapshotTransfers || r.snapshotBytes+transfer.size > supervisionTargetSnapshotBytes {
		return false
	}
	transfer.expiresAt = time.Now().Add(supervisionTargetSnapshotIdle)
	transfer.timer = time.AfterFunc(supervisionTargetSnapshotIdle, func() {
		r.snapshotTransferMu.Lock()
		defer r.snapshotTransferMu.Unlock()
		if r.snapshotTransfers[transfer.key] != transfer {
			return
		}
		if remaining := time.Until(transfer.expiresAt); remaining > 0 {
			transfer.timer.Reset(remaining)
			return
		}
		r.removeSnapshotTransferLocked(transfer.key)
	})
	r.snapshotTransfers[transfer.key] = transfer
	r.snapshotBytes += transfer.size
	return true
}

func (r *supervisionTargetRuntime) clearSnapshotTransfer(key supervisionTargetTransferKey) {
	r.snapshotTransferMu.Lock()
	defer r.snapshotTransferMu.Unlock()
	r.removeSnapshotTransferLocked(key)
}

func (r *supervisionTargetRuntime) removeSnapshotTransferLocked(key supervisionTargetTransferKey) {
	if transfer := r.snapshotTransfers[key]; transfer != nil {
		transfer.timer.Stop()
		r.snapshotBytes -= transfer.size
		delete(r.snapshotTransfers, key)
	}
}

func (r *supervisionTargetRuntime) snapshotForTransfer(key supervisionTargetTransferKey, ignores, sticky []string) (*supervisionTargetSnapshotTransfer, bool) {
	r.snapshotTransferMu.Lock()
	defer r.snapshotTransferMu.Unlock()
	if transfer := r.snapshotTransfers[key]; transfer != nil && slices.Equal(transfer.ignores, ignores) && slices.Equal(transfer.sticky, sticky) {
		transfer.expiresAt = time.Now().Add(supervisionTargetSnapshotIdle)
		return transfer, true
	}
	return nil, false
}

type supervisionTargetRead struct {
	RevisionID string   `json:"revisionId"`
	RulesHash  string   `json:"rulesHash"`
	Paths      []string `json:"paths"`
	// 与 snapshot 同一范围；目标侧按请求参数统一解析，这里只是让结构体自描述。
	Ignores []string `json:"ignores,omitempty"`
	// 与 snapshot 同一范围；目标侧按请求参数统一解析。
	OverBudget []string `json:"overBudget,omitempty"`
}

type supervisionTargetBlobRequest struct {
	RevisionID    string                       `json:"revisionId"`
	RulesHash     string                       `json:"rulesHash"`
	SHA256        string                       `json:"sha256"`
	Offset        int64                        `json:"offset"`
	Limit         int                          `json:"limit"`
	Ignores       []string                     `json:"ignores,omitempty"`
	OverBudget    []string                     `json:"overBudget,omitempty"`
	TransferID    string                       `json:"transferId,omitempty"`
	Chunks        []supervisionTargetBlobChunk `json:"chunks,omitempty"`
	CaptureOffset *int64                       `json:"captureOffset,omitempty"`
}

const supervisionTargetBlobBatchBytes = 768 << 10
const supervisionTargetBlobBatchItems = 128
const supervisionTargetCaptureInlineLimit = 1_500 << 10
const supervisionTargetCaptureSizeLimit = 16 << 20

type supervisionTargetBlobChunk struct {
	SHA256 string `json:"sha256"`
	Offset int64  `json:"offset"`
	Limit  int    `json:"limit"`
}

type supervisionTargetBlobPage struct {
	RevisionID string `json:"revisionId"`
	RulesHash  string `json:"rulesHash"`
	SHA256     string `json:"sha256"`
	Offset     int64  `json:"offset"`
	Total      int64  `json:"total"`
	Data       []byte `json:"data"`
}
type supervisionTargetMutation struct {
	Spec    targetexec.MutationSpec `json:"spec"`
	Plan    supervisionTaskPlan     `json:"plan"`
	Edits   []supervisionEdit       `json:"edits"`
	Ignores []string                `json:"ignores,omitempty"`
	// 粘性排除范围：与 Ignores 一样随请求携带，变更后的采集必须沿用同一范围。
	OverBudget []string `json:"overBudget,omitempty"`
}

// 目标侧不读取控制端数据库：忽略目录随每次请求携带，并在目标侧重新校验。
// 旧辅助程序忽略该字段，仍按空列表采集；新控制端对旧目标的语义保持不变。
func supervisionTargetRequestIgnores(request targetexec.Request) (ignores, overBudget []string, err error) {
	if len(request.Parameters) == 0 {
		return []string{}, []string{}, nil
	}
	var scope struct {
		Ignores    []string `json:"ignores"`
		OverBudget []string `json:"overBudget"`
	}
	if json.Unmarshal(request.Parameters, &scope) != nil {
		return nil, nil, targetexec.ErrConflict
	}
	ignores, err = normalizeSupervisionIgnores(scope.Ignores)
	if err != nil {
		return nil, nil, targetexec.ErrConflict
	}
	return ignores, normalizeSupervisionSticky(scope.OverBudget), nil
}

func (r *supervisionTargetRuntime) authorizedWorkspace(request targetexec.Request) (WorkspaceAdmission, error) {
	var err error
	if request.Method == "snapshot.reconcile" || request.Method == "blob.reconcile" {
		err = r.store.CheckReconciliationRead(request.SessionID, request.WorkspaceID, request.OwnerEpoch, request.AuthorizationVersion)
	} else {
		err = r.store.CheckGrant(request.SessionID, request.WorkspaceID, request.OwnerEpoch, request.AuthorizationVersion, time.Now().UTC())
	}
	if err != nil {
		return WorkspaceAdmission{}, err
	}
	return r.workspace(request.WorkspaceID)
}

func (r *supervisionTargetRuntime) handleFiles(ctx context.Context, request targetexec.Request) (json.RawMessage, error) {
	timeout := 15 * time.Second
	if request.Method == "snapshot" || request.Method == "snapshot.reconcile" {
		// One snapshot runs two directory passes. Keep the running request
		// inside the existing 30-second grant and check authority again after it.
		timeout = 25 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if request.Method == "mutation.query" {
		mutation, err := r.store.Mutation(request.MutationID)
		if err != nil || mutation.Spec.SessionID != request.SessionID || mutation.Spec.WorkspaceID != request.WorkspaceID {
			return nil, targetexec.ErrConflict
		}
		return json.Marshal(mutation)
	}
	if request.Method == "mutate" {
		var payload supervisionTargetMutation
		if json.Unmarshal(request.Parameters, &payload) != nil || payload.Spec.SessionID != request.SessionID || payload.Spec.ExecutionID != request.ExecutionID || payload.Spec.WorkspaceID != request.WorkspaceID || payload.Spec.OwnerEpoch != request.OwnerEpoch || payload.Spec.AuthorizationVersion != request.AuthorizationVersion {
			return nil, targetexec.ErrConflict
		}
		if prior, err := r.store.Mutation(payload.Spec.ID); err == nil {
			raw, _ := json.Marshal(prior.Spec)
			expected, _ := json.Marshal(payload.Spec)
			if string(raw) != string(expected) {
				return nil, targetexec.ErrConflict
			}
			return json.Marshal(prior)
		}
	}
	admission, err := r.authorizedWorkspace(request)
	if err != nil {
		return nil, err
	}
	ignores, sticky, err := supervisionTargetRequestIgnores(request)
	if err != nil {
		return nil, err
	}
	if request.Method == "blob" || request.Method == "blob.reconcile" {
		return r.handleSnapshotBlob(ctx, request, admission, ignores, sticky)
	}
	var snapshot supervisionTargetSnapshotRequest
	if request.Method == "snapshot" || request.Method == "snapshot.reconcile" {
		if len(request.Parameters) > 0 && json.Unmarshal(request.Parameters, &snapshot) != nil {
			return nil, targetexec.ErrConflict
		}
		if snapshot.TransferID != "" && !snapshot.RetainBlobs {
			r.clearSnapshotTransfer(supervisionTargetSnapshotKey(request, snapshot.TransferID))
		}
	}
	collected, err := collectSupervisionWorkspaceMode(ctx, admission, r.storage, ignores, sticky, !snapshot.ManifestOnly)
	if err != nil {
		return nil, err
	}
	switch request.Method {
	case "environment":
		var payload struct {
			Plan   supervisionTaskPlan `json:"plan"`
			Checks []supervisionCheck  `json:"checks"`
		}
		if json.Unmarshal(request.Parameters, &payload) != nil {
			return nil, targetexec.ErrConflict
		}
		if err := validateSupervisionPlan(&payload.Plan, collected.Manifest); err != nil {
			return nil, err
		}
		for _, check := range payload.Checks {
			if err := validateSupervisionCheck(check, payload.Plan, collected.Manifest); err != nil {
				return nil, err
			}
		}
		environments, err := collectSupervisionTargetEnvironments(ctx, admission.OriginalPath, payload.Checks, ignores, supervisionOverBudgetPaths(collected.Manifest))
		if err != nil {
			return nil, err
		}
		if _, err := r.authorizedWorkspace(request); err != nil {
			return nil, err
		}
		return json.Marshal(environments)
	case "snapshot", "snapshot.reconcile":
		capture := supervisionTargetCapture{RevisionID: collected.RevisionID, RulesHash: collected.RulesHash, Manifest: collected.Manifest, Rules: collected.Rules, BlobBatch: true, TextReplacements: true}
		body, err := json.Marshal(capture)
		if err != nil {
			return nil, err
		}
		var captureBody []byte
		if snapshot.Paged && snapshot.TransferID != "" && len(body) > supervisionTargetCaptureInlineLimit {
			if len(body) > supervisionTargetCaptureSizeLimit {
				return nil, targetexec.ErrLimit
			}
			captureBody = body
			body, err = json.Marshal(supervisionTargetCapture{RevisionID: capture.RevisionID, RulesHash: capture.RulesHash, CaptureSize: len(captureBody)})
			if err != nil {
				return nil, err
			}
		}
		if _, err := r.authorizedWorkspace(request); err != nil {
			return nil, err
		}
		if snapshot.TransferID != "" && snapshot.RetainBlobs && (!snapshot.ManifestOnly || len(captureBody) > 0) {
			key := supervisionTargetSnapshotKey(request, snapshot.TransferID)
			if snapshot.ManifestOnly {
				collected.Blobs = nil
			}
			if retained := r.retainSnapshotTransfer(&supervisionTargetSnapshotTransfer{key: key, ignores: ignores, sticky: sticky, collected: collected, captureBody: captureBody}); !retained && len(captureBody) != 0 {
				return nil, targetexec.ErrLimit
			}
		}
		return body, nil
	case "read":
		var read supervisionTargetRead
		if json.Unmarshal(request.Parameters, &read) != nil || read.RevisionID != collected.RevisionID || read.RulesHash != collected.RulesHash || len(read.Paths) == 0 || len(read.Paths) > 100 {
			return nil, errSupervisionSnapshotChanged
		}
		sources := []map[string]string{}
		size := 0
		for _, name := range read.Paths {
			found := false
			for _, entry := range collected.Manifest.Entries {
				if entry.Path != name {
					continue
				}
				content, ok := collected.Blobs[entry.SHA256]
				if !ok || entry.Kind != "file" || entry.Gap != "" {
					return nil, errors.New("目标源码未覆盖或不可读取")
				}
				size += len(content)
				if size > 512<<10 {
					return nil, errors.New("目标源码正文超限，请分批读取")
				}
				sources = append(sources, map[string]string{"path": name, "sha256": entry.SHA256, "content": string(content)})
				found = true
				break
			}
			if !found {
				return nil, errors.New("目标源码不存在")
			}
		}
		if _, err := r.authorizedWorkspace(request); err != nil {
			return nil, err
		}
		return json.Marshal(sources)
	case "mutate":
		var mutation supervisionTargetMutation
		if json.Unmarshal(request.Parameters, &mutation) != nil || mutation.Spec.SessionID != request.SessionID || mutation.Spec.ExecutionID != request.ExecutionID || mutation.Spec.WorkspaceID != request.WorkspaceID || mutation.Spec.OwnerEpoch != request.OwnerEpoch || mutation.Spec.AuthorizationVersion != request.AuthorizationVersion {
			return nil, targetexec.ErrConflict
		}
		if mutation.Spec.InputRevision != collected.RevisionID || mutation.Spec.RulesHash != collected.RulesHash || len(mutation.Edits) != len(mutation.Spec.Files) {
			return nil, errSupervisionSnapshotChanged
		}
		pc := supervisionProjectContext{RevisionID: collected.RevisionID, RulesHash: collected.RulesHash, Manifest: collected.Manifest, Rules: collected.Rules}
		if err := validateSupervisionPlan(&mutation.Plan, collected.Manifest); err != nil {
			return nil, err
		}
		if err := validateSupervisionEdits(mutation.Edits, mutation.Plan, pc); err != nil {
			return nil, err
		}
		mutation.Edits, err = expandSupervisionTextReplacements(mutation.Edits, func(edit supervisionEdit) ([]byte, error) {
			body, ok := collected.Blobs[edit.BaseSHA256]
			if !ok {
				return nil, errSupervisionSnapshotChanged
			}
			return body, nil
		})
		if err != nil {
			return nil, err
		}
		if err := validateSupervisionEdits(mutation.Edits, mutation.Plan, pc); err != nil {
			return nil, err
		}
		for i, edit := range mutation.Edits {
			file := mutation.Spec.Files[i]
			hash := ""
			if !edit.Delete {
				hash = supervisionSHA256([]byte(edit.Content))
			}
			if file.Path != edit.Path || file.BeforeSHA256 != edit.BaseSHA256 || file.AfterSHA256 != hash || file.Delete != edit.Delete {
				return nil, targetexec.ErrConflict
			}
		}
		_, fresh, err := r.store.BeginMutation(mutation.Spec, time.Now().UTC())
		if err != nil {
			return nil, err
		}
		if !fresh {
			return nil, targetexec.ErrConflict
		}
		defer r.store.AbandonMutation(mutation.Spec.ID)
		root, err := os.OpenRoot(admission.OriginalPath)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		for i, edit := range mutation.Edits {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			err := r.store.ApplyMutationFile(mutation.Spec.ID, i, time.Now().UTC(), func(targetexec.FileChange) error { return applySupervisionTargetFile(root, admission, edit) })
			if err != nil {
				return nil, err
			}
		}
		after, err := collectSupervisionWorkspaceSticky(ctx, admission, r.storage, ignores, sticky)
		if err != nil {
			return nil, err
		}
		if err := validateSupervisionMutationResult(collected, after, mutation.Edits); err != nil {
			return nil, err
		}
		if err := r.store.FinishMutation(mutation.Spec.ID, after.RevisionID, time.Now().UTC()); err != nil {
			return nil, err
		}
		result, err := r.store.Mutation(mutation.Spec.ID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	default:
		return nil, targetexec.ErrProtocol
	}
}

func (r *supervisionTargetRuntime) handleSnapshotBlob(ctx context.Context, request targetexec.Request, admission WorkspaceAdmission, ignores, sticky []string) (json.RawMessage, error) {
	var query supervisionTargetBlobRequest
	if json.Unmarshal(request.Parameters, &query) != nil || len(query.Chunks) > supervisionTargetBlobBatchItems {
		return nil, targetexec.ErrConflict
	}
	transfer, cached := r.snapshotForTransfer(supervisionTargetSnapshotKey(request, query.TransferID), ignores, sticky)
	if query.CaptureOffset != nil {
		offset := *query.CaptureOffset
		if !cached || len(query.Chunks) != 0 || offset < 0 || offset >= int64(len(transfer.captureBody)) || query.RevisionID != transfer.collected.RevisionID || query.RulesHash != transfer.collected.RulesHash {
			return nil, targetexec.ErrConflict
		}
		end := min(offset+(256<<10), int64(len(transfer.captureBody)))
		if _, err := r.authorizedWorkspace(request); err != nil {
			return nil, err
		}
		return json.Marshal(supervisionTargetBlobPage{RevisionID: query.RevisionID, RulesHash: query.RulesHash, Offset: offset, Total: int64(len(transfer.captureBody)), Data: transfer.captureBody[offset:end]})
	}
	chunks := query.Chunks
	if len(chunks) == 0 {
		chunks = []supervisionTargetBlobChunk{{SHA256: query.SHA256, Offset: query.Offset, Limit: query.Limit}}
	}
	var bytes int
	for _, chunk := range chunks {
		if chunk.Offset < 0 || chunk.Limit < 1 || chunk.Limit > 256<<10 || bytes+chunk.Limit > supervisionTargetBlobBatchBytes {
			return nil, targetexec.ErrConflict
		}
		bytes += chunk.Limit
	}
	var collected supervisionCollectedContext
	if cached {
		collected = transfer.collected
	} else {
		var err error
		collected, err = collectSupervisionWorkspaceSticky(ctx, admission, r.storage, ignores, sticky)
		if err != nil {
			return nil, err
		}
	}
	if query.RevisionID != collected.RevisionID || query.RulesHash != collected.RulesHash {
		return nil, targetexec.ErrConflict
	}
	pages := make([]supervisionTargetBlobPage, 0, len(chunks))
	for _, chunk := range chunks {
		body, ok := collected.Blobs[chunk.SHA256]
		if !ok || chunk.Offset > int64(len(body)) {
			return nil, targetexec.ErrConflict
		}
		end := min(int64(len(body)), chunk.Offset+int64(chunk.Limit))
		pages = append(pages, supervisionTargetBlobPage{RevisionID: collected.RevisionID, RulesHash: collected.RulesHash, SHA256: chunk.SHA256, Offset: chunk.Offset, Total: int64(len(body)), Data: body[chunk.Offset:end]})
	}
	if _, err := r.authorizedWorkspace(request); err != nil {
		return nil, err
	}
	if len(query.Chunks) > 0 {
		return json.Marshal(pages)
	}
	return json.Marshal(pages[0])
}

func applySupervisionTargetFile(root *os.Root, admission WorkspaceAdmission, edit supervisionEdit) error {
	if err := verifyWorkspaceAdmissionPath(admission); err != nil {
		return err
	}
	if err := supervisionRootPathSafe(root, edit.Path); err != nil {
		return err
	}
	name := filepath.FromSlash(edit.Path)
	mode := os.FileMode(0644)
	info, err := root.Lstat(name)
	if err == nil {
		if !info.Mode().IsRegular() {
			return errSupervisionSnapshotChanged
		}
		raw, err := root.ReadFile(name)
		if err != nil || supervisionSHA256(raw) != edit.BaseSHA256 {
			return errSupervisionSnapshotChanged
		}
		mode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) || edit.BaseSHA256 != "" {
		return errSupervisionSnapshotChanged
	}
	if edit.Delete {
		return root.Remove(name)
	}
	if err := root.MkdirAll(filepath.Dir(name), 0755); err != nil {
		return err
	}
	temp := filepath.Join(filepath.Dir(name), ".milevia-write-"+uuid.NewString())
	f, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, writeErr := f.Write([]byte(edit.Content))
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		root.Remove(temp)
		return err
	}
	if err := root.Rename(temp, name); err != nil {
		root.Remove(temp)
		return err
	}
	return nil
}
