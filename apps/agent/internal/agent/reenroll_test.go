package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestFirstEnrollmentRetriesTemporaryCloudFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var registrations, dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/register":
			if registrations.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, "{\"instanceId\":\"new\",\"agentToken\":\"fixture-token\"}")
		case "/v1/agent/connect":
			if r.URL.Query().Get("instanceId") != "new" {
				t.Error("did not use the registered instance ID")
			}
			dials.Add(1)
			cancel()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	agent := New(Config{CloudURL: server.URL, LocalURL: server.URL, EnrollmentToken: "fixture"})
	if err := agent.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if registrations.Load() != 2 || dials.Load() != 1 {
		t.Fatalf("registrations=%d connections=%d", registrations.Load(), dials.Load())
	}
}

func TestFirstEnrollmentReturnsPermanentCloudRejection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var registrations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		registrations.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	agent := New(Config{CloudURL: server.URL, EnrollmentToken: "fixture"})
	if err := agent.Run(ctx); err == nil || registrations.Load() != 1 {
		t.Fatalf("registrations=%d error=%v", registrations.Load(), err)
	}
}

func TestReEnrollAfterTemporaryFailure(t *testing.T) {
	var registrations, dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/connect":
			dials.Add(1)
			switch r.URL.Query().Get("instanceId") {
			case "old":
				w.WriteHeader(401)
			case "new":
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				conn.Close()
			default:
				t.Error("attempted handshake with an empty or unknown ID")
			}
		case "/v1/agent/register":
			if registrations.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			fmt.Fprint(w, `{"instanceId":"new","agentToken":"new-token"}`)
		default:
			fmt.Fprint(w, "{}")
		}
	}))
	defer server.Close()
	a := New(Config{CloudURL: server.URL, LocalURL: server.URL, CloudToken: "old-token", InstanceID: "old", EnrollmentToken: "test"})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	a.runConnection(ctx)
	a.runConnection(ctx)
	if registrations.Load() != 1 || dials.Load() != 1 {
		t.Fatal("retry ignored cooldown or dialed without credentials")
	}
	a.lastReEnrollAt = time.Now().Add(-reEnrollCooldown)
	connected, _ := a.runConnection(ctx)
	if connected <= 0 || registrations.Load() != 2 || dials.Load() != 2 || ctx.Err() != nil {
		t.Fatal("failed to reconnect after cooldown")
	}
}

func TestSnapshotReEnrollReconnectsAndUploadsUnchangedSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var reject, uploaded atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/connect":
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		case "/v1/agent/register":
			fmt.Fprint(w, `{"instanceId":"new","agentToken":"new-token"}`)
		case "/api/remote/overview", "/api/remote/snapshot":
			fmt.Fprint(w, `{"lastAgentSequence":4,"snapshotRevision":45,"projects":[]}`)
		case "/v1/agent/snapshot":
			if r.Header.Get("X-Milevia-Instance-ID") == "new" {
				uploaded.Store(true)
			} else if reject.Load() {
				w.WriteHeader(401)
			}
		default:
			fmt.Fprint(w, "{}")
		}
	}))
	defer server.Close()
	a := New(Config{CloudURL: server.URL, LocalURL: server.URL, CloudToken: "old-token", InstanceID: "old", EnrollmentToken: "test"})
	if err := a.syncSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.reEnroll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.syncSnapshot(ctx); err != nil || !uploaded.Load() {
		t.Fatalf("new instance missed first snapshot: %v", err)
	}
	reject.Store(true)
	a = New(Config{CloudURL: server.URL, LocalURL: server.URL, CloudToken: "old-token", InstanceID: "old", EnrollmentToken: "test"})
	a.runConnection(ctx)
	if id, _ := a.credentials(); id != "new" || ctx.Err() != nil {
		t.Fatal("snapshot rejection did not replace the identity and close the old socket")
	}
}

func TestExplicitEnrollmentWithExistingIdentity(t *testing.T) {
	for _, success := range []bool{false, true} {
		t.Run(fmt.Sprint(success), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var registered, dialed atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/agent/register":
					registered.Store(true)
					if !success {
						w.WriteHeader(401)
						return
					}
					fmt.Fprint(w, `{"instanceId":"new","agentToken":"new-token"}`)
				case "/v1/agent/connect":
					want := "old"
					if success {
						want = "new"
					}
					if r.URL.Query().Get("instanceId") != want {
						t.Errorf("expected handshake for %s", want)
					}
					dialed.Store(true)
					cancel()
				case "/api/remote/credentials":
					t.Error("published credentials before a successful handshake")
				}
			}))
			defer server.Close()
			a := New(Config{CloudURL: server.URL, LocalURL: server.URL, CloudToken: "old-token", InstanceID: "old", EnrollmentToken: "test", ForceEnroll: true})
			if err := a.Run(ctx); err != nil || !registered.Load() || !dialed.Load() {
				t.Fatalf("explicit registration skipped: %v", err)
			}
		})
	}
}
