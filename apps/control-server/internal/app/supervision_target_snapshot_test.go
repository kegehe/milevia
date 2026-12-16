package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kegehe/milevia/apps/control-server/internal/targetexec"
)

func TestSupervisionTargetSnapshotPagesManifestBeyondPacketLimit(t *testing.T) {
	root := t.TempDir()
	name := strings.Repeat("directory", 18)
	for i := range 60 {
		dir := filepath.Join(root, fmt.Sprintf("%02d_%s", i, name))
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for j := range 122 {
			path := filepath.Join(dir, fmt.Sprintf("source-%03d.txt", j))
			if err := os.WriteFile(path, []byte("shared body"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Prepare the fixture before acquiring the bounded grant, as a user
	// would start supervision on a directory that already exists.
	r, control, _ := targetRuntimeFixtureForRoot(t, root)
	supervisor, err := targetexec.NewSupervisor(context.Background(), r.store, r)
	if err != nil {
		t.Fatal(err)
	}
	serverPipe, clientPipe := net.Pipe()
	done := make(chan error, 1)
	var pages atomic.Int32
	transport := &targetexec.Transport{Store: r.store, Supervisor: supervisor, Extension: func(ctx context.Context, request targetexec.Request) (json.RawMessage, error) {
		if request.Method == "blob" {
			var query supervisionTargetBlobRequest
			if err := json.Unmarshal(request.Parameters, &query); err != nil {
				return nil, err
			}
			if query.CaptureOffset != nil {
				pages.Add(1)
			}
		}
		return r.handle(ctx, request)
	}}
	go func() { done <- transport.Serve(context.Background(), serverPipe) }()
	client := targetexec.NewClient(clientPipe)
	t.Cleanup(func() {
		client.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := client.Call(ctx, targetexec.Request{ID: "hello", Method: "hello"}); err != nil {
		t.Fatal(err)
	}
	link := &supervisionTargetLink{Client: client, TargetID: control.TargetID, Artifact: targetexec.HelperArtifact{OS: runtime.GOOS}}
	renewals := 0
	collected, err := collectSupervisionTargetWorkspace(ctx, link, control, nil, nil, func(ctx context.Context) error {
		until, err := client.TargetDeadline(30 * time.Second)
		if err != nil {
			return err
		}
		renewals++
		_, err = link.Call(ctx, targetexec.Request{ID: fmt.Sprintf("snapshot-renew-%d", renewals), Method: "renew", SessionID: control.SessionID,
			OwnerEpoch: control.OwnerEpoch, AuthorizationVersion: control.Version, Until: until})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mustJSON(collected.Manifest)) <= 2<<20 || pages.Load() < 2 || len(collected.Manifest.Entries) != 60*123+2 || len(collected.Blobs) != 2 {
		t.Fatalf("large capture was not paged intact: %d bytes, %d pages, %d entries, %d blobs", len(mustJSON(collected.Manifest)), pages.Load(), len(collected.Manifest.Entries), len(collected.Blobs))
	}
	if renewals < 2 {
		t.Fatalf("expected authorization renewal before both scans, got %d", renewals)
	}
}

func TestSupervisionTargetSnapshotTransfersRetainIndependentCaptures(t *testing.T) {
	r := &supervisionTargetRuntime{}
	first := &supervisionTargetSnapshotTransfer{key: supervisionTargetTransferKey{id: "first", sessionID: "a"}, captureBody: []byte("first capture")}
	second := &supervisionTargetSnapshotTransfer{key: supervisionTargetTransferKey{id: "second", sessionID: "b"}, captureBody: []byte("second capture")}
	if !r.retainSnapshotTransfer(first) || !r.retainSnapshotTransfer(second) {
		t.Fatal("did not retain two in-flight transfers")
	}
	t.Cleanup(func() { r.clearSnapshotTransfer(first.key); r.clearSnapshotTransfer(second.key) })
	for _, transfer := range []*supervisionTargetSnapshotTransfer{first, second} {
		if got, ok := r.snapshotForTransfer(transfer.key, nil, nil); !ok || got != transfer {
			t.Fatal("another snapshot displaced the in-flight transfer")
		}
	}
	r.clearSnapshotTransfer(first.key)
	if _, ok := r.snapshotForTransfer(second.key, nil, nil); !ok {
		t.Fatal("finishing one snapshot discarded another transfer")
	}
}

func TestSupervisionTargetSnapshotTransfersLargeBlobAndRejectsCorruptionOrDrift(t *testing.T) {
	for _, mode := range []string{"complete", "legacy-helper", "corrupt-chunk", "changed-after-chunk"} {
		t.Run(mode, func(t *testing.T) {
			r, control, root := targetRuntimeFixture(t)
			content := strings.Repeat("large source line\n", 65000)
			if err := os.WriteFile(filepath.Join(root, "large.txt"), []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			supervisor, err := targetexec.NewSupervisor(context.Background(), r.store, r)
			if err != nil {
				t.Fatal(err)
			}
			serverPipe, clientPipe := net.Pipe()
			done := make(chan error, 1)
			largeBlobTransferred := make(chan struct{}, 1)
			var blobCalls atomic.Int32
			transport := &targetexec.Transport{Store: r.store, Supervisor: supervisor, Extension: func(ctx context.Context, request targetexec.Request) (json.RawMessage, error) {
				data, err := r.handle(ctx, request)
				if err == nil && request.Method == "snapshot" && mode == "legacy-helper" {
					var capture supervisionTargetCapture
					if json.Unmarshal(data, &capture) != nil {
						return nil, targetexec.ErrProtocol
					}
					capture.BlobBatch = false
					capture.TextReplacements = false
					return mustJSON(capture), nil
				}
				if err != nil || request.Method != "blob" {
					return data, err
				}
				blobCalls.Add(1)
				if mode == "legacy-helper" {
					var page supervisionTargetBlobPage
					return data, json.Unmarshal(data, &page)
				}
				var pages []supervisionTargetBlobPage
				if json.Unmarshal(data, &pages) != nil {
					return nil, targetexec.ErrProtocol
				}
				for _, page := range pages {
					if mode == "corrupt-chunk" && len(page.Data) > 0 {
						page.Data[0] ^= 1
						return mustJSON(pages), nil
					}
					if mode == "changed-after-chunk" && page.Total > 512<<10 {
						if page.Offset == 0 {
							if err := os.WriteFile(filepath.Join(root, "entry.js"), []byte("externally changed"), 0600); err != nil {
								return nil, err
							}
						}
						if page.Offset+int64(len(page.Data)) == page.Total {
							largeBlobTransferred <- struct{}{}
						}
					}
				}
				return data, nil
			}}
			go func() { done <- transport.Serve(context.Background(), serverPipe) }()
			client := targetexec.NewClient(clientPipe)
			defer func() {
				client.Close()
				select {
				case err := <-done:
					if err != nil {
						t.Error(err)
					}
				case <-time.After(3 * time.Second):
					t.Error("snapshot transport did not settle")
				}
			}()
			// The entire transfer performs several double scans under -race;
			// production per-request and finite grant limits remain unchanged.
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if _, err := client.Call(ctx, targetexec.Request{ID: "hello", Method: "hello"}); err != nil {
				t.Fatal(err)
			}
			link := &supervisionTargetLink{Client: client, TargetID: control.TargetID, Artifact: targetexec.HelperArtifact{OS: runtime.GOOS}}
			collected, err := collectSupervisionTargetWorkspace(ctx, link, control, nil, nil)
			if mode == "corrupt-chunk" || mode == "changed-after-chunk" {
				if err == nil || len(collected.Blobs) != 0 {
					t.Fatal("incomplete remote capture entered CAS", mode, err)
				}
				if mode == "changed-after-chunk" {
					select {
					case <-largeBlobTransferred:
					default:
						t.Fatal("the helper rescanned the live workspace before sending the remaining chunks")
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(collected.Blobs[supervisionSHA256([]byte(content))]) != content || string(collected.Blobs[supervisionSHA256([]byte("before"))]) != "before" {
				t.Fatal("remote source truncated or lost")
			}
			if calls := blobCalls.Load(); (mode == "complete" && calls != 2) || (mode == "legacy-helper" && calls < 5) {
				t.Fatalf("unexpected %s transfer request count: %d", mode, calls)
			}
		})
	}
}

func TestSupervisionTargetBlobRequiresSnapshotGrantAndBoundedOffset(t *testing.T) {
	r, control, _ := targetRuntimeFixture(t)
	snapshot := targetRequest(control, "snapshot")
	snapshot.Parameters = mustJSON(supervisionTargetSnapshotRequest{TransferID: "transfer", RetainBlobs: true})
	raw, err := r.handle(context.Background(), snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var capture supervisionTargetCapture
	if json.Unmarshal(raw, &capture) != nil {
		t.Fatal("invalid snapshot fixture")
	}
	valid := supervisionTargetBlobRequest{RevisionID: capture.RevisionID, RulesHash: capture.RulesHash, SHA256: supervisionSHA256([]byte("before")), Limit: 2, TransferID: "transfer"}
	for _, mode := range []string{"valid", "negative", "oversize", "beyond-end", "unknown-blob", "wrong-snapshot", "wrong-scope", "revoked"} {
		query := valid
		request := targetRequest(control, "blob")
		switch mode {
		case "negative":
			query.Offset = -1
		case "oversize":
			query.Limit = 257 << 10
		case "beyond-end":
			query.Offset = 7
		case "unknown-blob":
			query.SHA256 = strings.Repeat("a", 64)
		case "wrong-snapshot":
			query.RevisionID = strings.Repeat("b", 64)
		case "wrong-scope":
			query.Ignores = []string{"entry.js"}
		case "revoked":
			request.AuthorizationVersion++
		}
		request.Parameters = mustJSON(query)
		data, err := r.handle(context.Background(), request)
		if mode != "valid" {
			if err == nil {
				t.Fatal("invalid source chunk authorized", mode)
			}
			continue
		}
		var page supervisionTargetBlobPage
		if err != nil || json.Unmarshal(data, &page) != nil || string(page.Data) != "be" || page.Total != 6 {
			t.Fatal("bounded chunk invalid", string(data), err)
		}
	}
	snapshot.Parameters = mustJSON(supervisionTargetSnapshotRequest{TransferID: "transfer"})
	if _, err := r.handle(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	if _, cached := r.snapshotForTransfer(supervisionTargetSnapshotKey(snapshot, "transfer"), nil, nil); cached {
		t.Fatal("finished transfer retained file bodies")
	}
}
