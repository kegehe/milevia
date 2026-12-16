package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/kegehe/milevia/apps/control-server/internal/targetexec"
)

// Network I/O stays outside controller transactions/admission mutexes. Every
// chunk is tied to the same target snapshot, and the final capture must still
// match; an interrupted or changed transfer cannot become a complete CAS input.
func collectSupervisionTargetWorkspace(ctx context.Context, link *supervisionTargetLink, control targetexec.Control, ignores, sticky []string, renew ...func(context.Context) error) (supervisionCollectedContext, error) {
	return collectSupervisionTargetWorkspaceMode(ctx, link, control, false, ignores, sticky, renew...)
}

func collectSupervisionTargetWorkspaceMode(ctx context.Context, link *supervisionTargetLink, control targetexec.Control, reconcile bool, ignores, sticky []string, renew ...func(context.Context) error) (supervisionCollectedContext, error) {
	return captureSupervisionTargetWorkspace(ctx, link, control, reconcile, false, ignores, sticky, renew...)
}

func captureSupervisionTargetWorkspace(ctx context.Context, link *supervisionTargetLink, control targetexec.Control, reconcile, manifestOnly bool, ignores, sticky []string, renew ...func(context.Context) error) (supervisionCollectedContext, error) {
	out := supervisionCollectedContext{Blobs: map[string][]byte{}}
	if link == nil || link.Client == nil || link.TargetID != control.TargetID || !reconcile && control.State != "running" || reconcile && (control.State != "paused" || control.DrainExecutionID != "") {
		return out, targetexec.ErrAuthority
	}
	expected, err := normalizeSupervisionIgnores(ignores)
	if err != nil {
		return out, err
	}
	// 粘性排除随请求下发：目标侧必须按与控制端相同的范围采集，否则目录在阈值
	// 附近波动时两边的清单会不一致。
	sticky = normalizeSupervisionSticky(sticky)
	nextRenewal := time.Now().Add(8 * time.Second)
	call := func(method string, parameters any) (targetexec.Response, error) {
		fullScan := method == "snapshot"
		if reconcile {
			method += ".reconcile"
		}
		if !reconcile && len(renew) == 1 && renew[0] != nil && (fullScan || !time.Now().Before(nextRenewal)) {
			// Only the domain owner can grant more time after rechecking the
			// current budget, lease and control version. Source transfer alone
			// must never mint another unconditional 30-second authorization.
			if err := renew[0](ctx); err != nil {
				return targetexec.Response{}, err
			}
			nextRenewal = time.Now().Add(8 * time.Second)
		}
		return link.Call(ctx, targetexec.Request{ID: uuid.NewString(), Method: method, SessionID: control.SessionID, WorkspaceID: control.WorkspaceID, OwnerEpoch: control.OwnerEpoch, AuthorizationVersion: control.Version, Parameters: mustJSON(parameters)})
	}
	// A manifest-only request uses the regular inline reply if it fits. A
	// large manifest needs a transfer ID for paging, but no file bodies.
	snapshot := supervisionTargetSnapshotRequest{Ignores: expected, OverBudget: sticky, TransferID: uuid.NewString(), RetainBlobs: true, Paged: true, ManifestOnly: manifestOnly}
	response, err := call("snapshot", snapshot)
	if err != nil {
		return out, err
	}
	var capture supervisionTargetCapture
	if json.Unmarshal(response.Data, &capture) != nil {
		return out, targetexec.ErrProtocol
	}
	pagedCapture := capture.CaptureSize != 0
	base := supervisionTargetBlobRequest{RevisionID: capture.RevisionID, RulesHash: capture.RulesHash, Ignores: expected, OverBudget: sticky, TransferID: snapshot.TransferID}
	if capture.CaptureSize != 0 {
		capture, err = fetchSupervisionTargetCapture(capture.CaptureSize, base, call)
		if err != nil {
			return out, err
		}
	}
	if capture.Manifest.Policy != supervisionSnapshotPolicy || capture.Manifest.TargetOS != link.Artifact.OS || capture.Manifest.DirectoryIdentity != control.WorkspaceID || capture.RevisionID != supervisionSHA256(mustJSON(capture.Manifest)) || capture.RulesHash != supervisionSHA256(mustJSON(capture.Rules)) || len(capture.Manifest.Entries) > supervisionSnapshotEntryLimit {
		return out, targetexec.ErrProtocol
	}
	// 旧 helper 会静默丢弃 ignores。清单里没有我们发出的范围时必须明确失败，
	// 否则远程项目会在“已配置忽略”的假象下继续全量采集、继续撞上限。
	if !slices.Equal(capture.Manifest.Ignored, expected) {
		return out, errors.New("目标环境版本过旧，不支持托管基线忽略目录，请升级或重新连接目标后重试")
	}
	out.RevisionID, out.RulesHash, out.Manifest, out.Rules = capture.RevisionID, capture.RulesHash, capture.Manifest, capture.Rules
	out.TargetTextReplacements = capture.TextReplacements
	if manifestOnly {
		if !pagedCapture {
			return out, nil
		}
	} else {
		if err := fetchSupervisionTargetBlobs(&out, capture.BlobBatch, base, call); err != nil {
			return supervisionCollectedContext{}, err
		}
	}
	snapshot.RetainBlobs = false
	snapshot.ManifestOnly = true
	response, err = call("snapshot", snapshot)
	if err != nil {
		return supervisionCollectedContext{}, err
	}
	var after supervisionTargetCapture
	if json.Unmarshal(response.Data, &after) != nil {
		return supervisionCollectedContext{}, targetexec.ErrProtocol
	}
	// The target rescans the tree for this reply. A paged confirmation
	// carries only the hashes of that fresh scan, so it does not send the
	// same manifest a second time.
	confirmed := after.RevisionID == capture.RevisionID && after.RulesHash == capture.RulesHash
	if after.CaptureSize == 0 {
		confirmed = confirmed && after.RevisionID == supervisionSHA256(mustJSON(after.Manifest)) && after.RulesHash == supervisionSHA256(mustJSON(after.Rules))
	} else {
		confirmed = confirmed && after.CaptureSize > supervisionTargetCaptureInlineLimit && after.CaptureSize <= supervisionTargetCaptureSizeLimit
	}
	if !confirmed {
		return supervisionCollectedContext{}, errors.Join(errSupervisionSnapshotChanged, targetexec.ErrConflict)
	}
	return out, nil
}

func fetchSupervisionTargetCapture(size int, base supervisionTargetBlobRequest, call func(string, any) (targetexec.Response, error)) (supervisionTargetCapture, error) {
	var capture supervisionTargetCapture
	if size <= supervisionTargetCaptureInlineLimit || size > supervisionTargetCaptureSizeLimit {
		return capture, targetexec.ErrProtocol
	}
	body := make([]byte, 0, size)
	for len(body) < size {
		offset := int64(len(body))
		base.CaptureOffset = &offset
		response, err := call("blob", base)
		if err != nil {
			return capture, err
		}
		var page supervisionTargetBlobPage
		if json.Unmarshal(response.Data, &page) != nil || page.RevisionID != base.RevisionID || page.RulesHash != base.RulesHash || page.Offset != offset || page.Total != int64(size) || len(page.Data) != min(256<<10, size-len(body)) {
			return capture, targetexec.ErrProtocol
		}
		body = append(body, page.Data...)
	}
	if json.Unmarshal(body, &capture) != nil || capture.CaptureSize != 0 || capture.RevisionID != base.RevisionID || capture.RulesHash != base.RulesHash {
		return supervisionTargetCapture{}, targetexec.ErrProtocol
	}
	return capture, nil
}

func fetchSupervisionTargetBlobs(out *supervisionCollectedContext, batchSupported bool, base supervisionTargetBlobRequest, call func(string, any) (targetexec.Response, error)) error {
	sizes := map[string]int64{}
	var total int64
	var pending []supervisionTargetBlobChunk
	var pendingBytes int
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		query := base
		if batchSupported {
			query.Chunks = pending
		} else {
			query.SHA256, query.Offset, query.Limit = pending[0].SHA256, pending[0].Offset, pending[0].Limit
		}
		response, err := call("blob", query)
		if err != nil {
			return err
		}
		var pages []supervisionTargetBlobPage
		if !batchSupported {
			pages = make([]supervisionTargetBlobPage, 1)
			if json.Unmarshal(response.Data, &pages[0]) != nil {
				return targetexec.ErrProtocol
			}
		} else if json.Unmarshal(response.Data, &pages) != nil || len(pages) != len(pending) {
			return targetexec.ErrProtocol
		}
		for i, page := range pages {
			chunk := pending[i]
			size := sizes[chunk.SHA256]
			body := out.Blobs[chunk.SHA256]
			if page.RevisionID != base.RevisionID || page.RulesHash != base.RulesHash || page.SHA256 != chunk.SHA256 || page.Offset != chunk.Offset || page.Offset != int64(len(body)) || page.Total != size || int64(len(page.Data)) != min(int64(chunk.Limit), size-chunk.Offset) {
				return targetexec.ErrProtocol
			}
			body = append(body, page.Data...)
			if int64(len(body)) == size && supervisionSHA256(body) != chunk.SHA256 {
				return targetexec.ErrProtocol
			}
			out.Blobs[chunk.SHA256] = body
		}
		pending, pendingBytes = pending[:0], 0
		return nil
	}
	for _, entry := range out.Manifest.Entries {
		if entry.Kind != "file" || entry.Gap != "" {
			continue
		}
		if size, exists := sizes[entry.SHA256]; exists {
			if entry.Size != size {
				return targetexec.ErrProtocol
			}
			continue
		}
		if entry.Size < 0 || entry.Size > supervisionSnapshotFileLimit || total+entry.Size > supervisionSnapshotTotalLimit {
			return targetexec.ErrLimit
		}
		sizes[entry.SHA256] = entry.Size
		out.Blobs[entry.SHA256] = make([]byte, 0, int(entry.Size))
		for offset := int64(0); offset < max(1, entry.Size); {
			limit := int(min(256<<10, max(1, entry.Size-offset)))
			if len(pending) == supervisionTargetBlobBatchItems || pendingBytes+limit > supervisionTargetBlobBatchBytes || (!batchSupported && len(pending) > 0) {
				if err := flush(); err != nil {
					return err
				}
			}
			pending = append(pending, supervisionTargetBlobChunk{SHA256: entry.SHA256, Offset: offset, Limit: limit})
			pendingBytes += limit
			offset += int64(limit)
		}
		total += entry.Size
	}
	return flush()
}
