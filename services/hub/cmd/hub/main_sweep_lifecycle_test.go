package main

import (
	"log/slog"
	"testing"
	"time"
)

// TestWaitSweepDoneWaitsForClose 验证：sweepDone 未关闭时 waitSweepDone 不返回，
// 关闭后才返回。5 秒只是告警阈值，放行条件仍是通道关闭本身。
func TestWaitSweepDoneWaitsForClose(t *testing.T) {
	sweepDone := make(chan struct{})
	released := make(chan struct{})
	go func() {
		waitSweepDone(sweepDone, slog.Default())
		close(released)
	}()

	select {
	case <-released:
		t.Fatal("waitSweepDone returned before sweepDone closed")
	case <-time.After(300 * time.Millisecond):
	}

	close(sweepDone)
	select {
	case <-released:
	case <-time.After(3 * time.Second):
		t.Fatal("waitSweepDone did not return after sweepDone closed")
	}
}

// TestWaitSweepDoneReturnsImmediatelyWhenClosed 验证：通道已关闭时立即返回。
func TestWaitSweepDoneReturnsImmediatelyWhenClosed(t *testing.T) {
	sweepDone := make(chan struct{})
	close(sweepDone)
	waitSweepDone(sweepDone, slog.Default())
}
