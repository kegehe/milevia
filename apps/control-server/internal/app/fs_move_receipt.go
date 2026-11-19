package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const fileMoveReceiptRetention = 15 * time.Minute
const maxFileMoveReceipts = 256

var fileMoveRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,80}$`)

type fileMoveReceiptKey struct {
	projectID   string
	workspaceID string
	root        string
	runner      string
	ssh         fileMoveSSHLocation
	requestID   string
}

type fileMoveSSHLocation struct {
	host        string
	port        int
	user        string
	fingerprint string
}

type fileMoveReceipt struct {
	completed time.Time
	results   []fileMoveResult
}

type fileMoveReceipts struct {
	mu      sync.Mutex
	entries map[fileMoveReceiptKey]fileMoveReceipt
}

func newFileMoveReceiptKey(workspace resolvedConversationWorkspace, requestID string) (fileMoveReceiptKey, error) {
	if !fileMoveRequestIDPattern.MatchString(requestID) {
		return fileMoveReceiptKey{}, errors.New("移动请求编号无效")
	}
	return fileMoveReceiptKey{
		projectID: workspace.Project.ID, workspaceID: workspace.Workspace.ID, root: workspace.Workspace.Path,
		runner: workspace.Project.Runner, requestID: requestID,
	}, nil
}

func (c *sshClient) fileMoveLocation() fileMoveSSHLocation {
	return fileMoveSSHLocation{host: c.host, port: c.port, user: c.config.User, fingerprint: c.pinnedHostFingerprint}
}

func (s *Server) savedFileMoveSSHLocation(ctx context.Context, runner string) (fileMoveSSHLocation, error) {
	id, remote := strings.CutPrefix(runner, "ssh-")
	if !remote {
		return fileMoveSSHLocation{}, nil
	}
	var location fileMoveSSHLocation
	var knownHosts string
	err := s.db.QueryRowContext(ctx, `select host,port,user,known_hosts from ssh_connections where id=?`, id).
		Scan(&location.host, &location.port, &location.user, &knownHosts)
	if errors.Is(err, sql.ErrNoRows) {
		return fileMoveSSHLocation{}, nil
	}
	if err != nil {
		return fileMoveSSHLocation{}, err
	}
	location.fingerprint = hostKeyFingerprint(knownHosts)
	return location, nil
}

func (r *fileMoveReceipts) begin(key fileMoveReceiptKey) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = make(map[fileMoveReceiptKey]fileMoveReceipt)
	}
	var oldestKey fileMoveReceiptKey
	var oldest time.Time
	for existing, receipt := range r.entries {
		if receipt.completed.IsZero() {
			continue
		}
		if time.Since(receipt.completed) > fileMoveReceiptRetention {
			delete(r.entries, existing)
		} else if oldest.IsZero() || receipt.completed.Before(oldest) {
			oldestKey, oldest = existing, receipt.completed
		}
	}
	if _, exists := r.entries[key]; exists {
		return errors.New("此移动请求已受理，请核对结果")
	}
	if len(r.entries) >= maxFileMoveReceipts {
		if oldest.IsZero() {
			return errors.New("正在处理的移动请求过多，请稍后再试")
		}
		delete(r.entries, oldestKey)
	}
	r.entries[key] = fileMoveReceipt{}
	return nil
}

func (r *fileMoveReceipts) clearPending(key fileMoveReceiptKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries[key].completed.IsZero() {
		delete(r.entries, key)
	}
}

func (r *fileMoveReceipts) complete(key fileMoveReceiptKey, results []fileMoveResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[key] = fileMoveReceipt{completed: time.Now(), results: results}
}

func (s *Server) fsMoveResult(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if query.Get("workspaceId") == "" {
		writeError(w, http.StatusBadRequest, errors.New("核对移动结果必须指定 workspaceId"))
		return
	}
	workspace, err := s.resolveFSWorkspace(r)
	if err != nil {
		s.writeFSError(w, err)
		return
	}
	key, err := newFileMoveReceiptKey(workspace, query.Get("requestId"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	key.ssh, err = s.savedFileMoveSSHLocation(r.Context(), key.runner)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.fileMoveReceipts.mu.Lock()
	receipt, exists := s.fileMoveReceipts.entries[key]
	s.fileMoveReceipts.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case !exists, !receipt.completed.IsZero() && time.Since(receipt.completed) > fileMoveReceiptRetention:
		writeJSON(w, http.StatusOK, map[string]string{"status": "missing"})
	case receipt.completed.IsZero():
		writeJSON(w, http.StatusOK, map[string]string{"status": "pending"})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"status": "complete", "results": receipt.results})
	}
}
