package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHeartbeatRunnerStartStop(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		atomic.AddInt32(&calls, 1)
		writeJSON(t, writer, http.StatusOK, map[string]any{
			"status": "ok", "server_time": "2026-12-10T01:02:03.000Z", "worker_id": "worker-1",
		})
	}))
	defer server.Close()

	client := newClientForServer(t, server.URL, "agent_token", time.Second)
	var successMu sync.Mutex
	successes := 0
	runner := NewHeartbeatRunner(client, HeartbeatOptions{
		Interval: 20 * time.Millisecond,
		OnSuccess: func(time.Time) {
			successMu.Lock()
			successes++
			successMu.Unlock()
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := runner.Start(ctx); !errors.Is(err, ErrHeartbeatRunning) {
		t.Fatalf("second Start = %v, want ErrHeartbeatRunning", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&calls) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	runner.Stop()
	if err := runner.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if atomic.LoadInt32(&calls) < 2 {
		t.Errorf("heartbeat calls = %d, want >= 2", calls)
	}
	successMu.Lock()
	defer successMu.Unlock()
	if successes == 0 {
		t.Error("OnSuccess was not called")
	}
	select {
	case <-runner.Done():
	default:
		t.Error("Done channel is not closed")
	}
}

func TestHeartbeatRunnerStopsOnUnauthorized(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		atomic.AddInt32(&calls, 1)
		writeJSON(t, writer, http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"code": "unauthorized", "message": "worker authentication required"},
		})
	}))
	defer server.Close()

	client := newClientForServer(t, server.URL, "agent_revoked", time.Second)
	runner := NewHeartbeatRunner(client, HeartbeatOptions{Interval: 10 * time.Millisecond})
	if err := runner.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&calls) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	runner.Stop()
	if err := runner.Wait(); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Wait = %v, want ErrUnauthorized", err)
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Errorf("unauthorized heartbeat calls = %d, want 1", calls)
	}
}

func TestHeartbeatRunnerStopFromConcurrentGoroutine(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writeJSON(t, writer, http.StatusOK, map[string]any{
			"status": "ok", "server_time": "2026-12-10T01:02:03.000Z", "worker_id": "worker-1",
		})
	}))
	defer server.Close()

	client := newClientForServer(t, server.URL, "agent_token", time.Second)
	runner := NewHeartbeatRunner(client, HeartbeatOptions{Interval: time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	var waitGroup sync.WaitGroup
	waitGroup.Add(2)
	go func() {
		defer waitGroup.Done()
		runner.Stop()
	}()
	go func() {
		defer waitGroup.Done()
		cancel()
	}()
	waitGroup.Wait()
	if err := runner.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}
