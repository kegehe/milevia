package targetexec

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestTransportRejectsMalformedFrame(t *testing.T) {
	a, b := net.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- (&Transport{EndpointIdentity: "guard-fixture", Extension: func(context.Context, Request) (json.RawMessage, error) { return nil, ErrProtocol }}).Serve(context.Background(), a)
	}()
	if _, err := b.Write([]byte("{\"protocol\":1,\"id\":\"frame\",\"method\":\"hello\",\"unknown\":true}\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrProtocol) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("invalid protocol remained connected")
	}
	b.Close()
}

func TestClientCancellationInterruptsBlockedResponseAndCannotReuseStream(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	client := NewClient(a)
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := client.Call(ctx, Request{ID: "hello", Method: "hello"}); done <- err }()
	buffer := make([]byte, 4096)
	if _, err := b.Read(buffer); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("call leaked after cancellation")
	}
	if _, err := client.Call(context.Background(), Request{ID: "late", Method: "hello"}); !errors.Is(err, ErrClosed) {
		t.Fatal("canceled channel reused", err)
	}
}

func TestClientQueuedCancellationReturnsWithoutRevokingActiveCall(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	client := NewClient(a)
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	firstRead, release := make(chan struct{}), make(chan struct{})
	serverDone := make(chan error, 1)
	go func() {
		decoder, encoder := json.NewDecoder(b), json.NewEncoder(b)
		for i := 0; i < 2; i++ {
			var request Request
			if err := decoder.Decode(&request); err != nil {
				serverDone <- err
				return
			}
			if i == 0 {
				close(firstRead)
				select {
				case <-release:
				case <-ctx.Done():
					serverDone <- ctx.Err()
					return
				}
			}
			if err := encoder.Encode(Response{Protocol: ProtocolVersion, ID: request.ID, TargetID: "queued-cancellation-target", TargetTime: time.Now().UTC()}); err != nil {
				serverDone <- err
				return
			}
		}
		serverDone <- nil
	}()
	first := make(chan error, 1)
	go func() { _, err := client.Call(ctx, Request{ID: "first", Method: "hello"}); first <- err }()
	select {
	case <-firstRead:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	queued, cancelQueued := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelQueued()
	result := make(chan error, 1)
	go func() { _, err := client.Call(queued, Request{ID: "cancelled", Method: "hello"}); result <- err }()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) || client.IsClosed() {
			t.Fatal("queued cancellation revoked owner", err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued call ignored cancellation while waiting for active response")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal("queued cancellation broke active RPC", err)
	}
	if _, err := client.Call(ctx, Request{ID: "next", Method: "hello"}); err != nil {
		t.Fatal("owner stream unusable after queued cancellation", err)
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
}

func TestTargetDeadlineUsesTargetClockAndConservativelyAccountsForTransit(t *testing.T) {
	// A remote clock may differ by hours; the controller must not stamp grants
	// from its own wall clock, or grant a full new TTL after a slow response.
	target := time.Now().UTC().Add(-8 * time.Hour)
	client := &Client{clockSample: target, clockSent: time.Now().Add(-2 * time.Second)}
	deadline, err := client.TargetDeadline(25 * time.Second)
	if err != nil || deadline.After(target.Add(23*time.Second)) || deadline.Before(target.Add(22*time.Second)) {
		t.Fatal("unsafe remote clock deadline", deadline, err)
	}
	client.clockSent = time.Now().Add(-31 * time.Second)
	if _, err := client.TargetDeadline(30 * time.Second); !errors.Is(err, ErrAuthority) {
		t.Fatal("stale clock sample renewed a grant", err)
	}
	client.clockSent = time.Now()
	if _, err := client.TargetDeadline(31 * time.Second); !errors.Is(err, ErrAuthority) {
		t.Fatal("oversized grant accepted", err)
	}
}

func TestTransportOversizedObservationKeepsOwnerControlChannelUsable(t *testing.T) {
	a, b := net.Pipe()
	done := make(chan error, 1)
	transport := &Transport{EndpointIdentity: "guard-fixture", Extension: func(context.Context, Request) (json.RawMessage, error) {
		return json.Marshal(strings.Repeat("<", maxPacketBytes/3))
	}}
	go func() { done <- transport.Serve(context.Background(), a) }()
	client := NewClient(b)
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.Call(ctx, Request{ID: "hello", Method: "hello"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Call(ctx, Request{ID: "large", Method: "snapshot"}); !errors.Is(err, ErrLimit) {
		t.Fatal("large valid observation closed the connection or masqueraded as success", err)
	}
	if _, err := client.Call(ctx, Request{ID: "after-capacity-error", Method: "hello"}); err != nil {
		t.Fatal("capacity error closed the channel", err)
	}
	client.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
