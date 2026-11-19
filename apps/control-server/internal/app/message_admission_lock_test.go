package app

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestConcurrentMessageAdmissionsDoNotInvertLifecycleAndMaintenanceLocks(t *testing.T) {
	server := newTestServer(t)
	seedCheckpointConversation(t, server)
	runner := &admissionBlockingRunner{readyStarted: make(chan struct{}), releaseReady: make(chan struct{})}
	server.runner = runner
	var once sync.Once
	release := func() { once.Do(func() { close(runner.releaseReady) }) }
	defer release()
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 2)
	send := func(content string) {
		_, _, _, code, err := server.startMessage(context.Background(), "checkpoint-conversation", content, "", nil)
		done <- result{code, err}
	}
	go send("first")
	select {
	case <-runner.readyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first sender did not reach readiness")
	}
	go send("second")
	// The first sender retains the maintenance gate across readiness, but has
	// released the lifecycle lock. Give the second sender a chance to contend
	// for that gate before letting the first reacquire the lifecycle lock.
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		if !server.projectLifecycleMu.TryLock() {
			break
		}
		server.projectLifecycleMu.Unlock()
		time.Sleep(time.Millisecond)
	}
	release()
	for range 2 {
		select {
		case got := <-done:
			if got.err != nil || got.code != http.StatusAccepted {
				t.Fatalf("message admission: code=%d err=%v", got.code, got.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent admission deadlocked between readiness and durable admission")
		}
	}
}
