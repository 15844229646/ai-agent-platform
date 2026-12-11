package execstate

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBeginAndEndExecution(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker-state.json")
	manager, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if manager.Snapshot().Active() {
		t.Fatal("new state should be empty")
	}
	if err := manager.BeginExecution("worker-1", "exec-1", "task-1", "D:/project"); err != nil {
		t.Fatalf("BeginExecution: %v", err)
	}
	if err := manager.BeginExecution("worker-1", "exec-2", "task-2", "D:/project2"); !errors.Is(
		err, ErrActiveExecution) {
		t.Fatalf("second BeginExecution = %v, want ErrActiveExecution", err)
	}
	now := time.Date(2026, 12, 10, 1, 2, 3, 0, time.UTC)
	if err := manager.MarkHeartbeat(now); err != nil {
		t.Fatalf("MarkHeartbeat: %v", err)
	}
	if err := manager.MarkRenew(now.Add(time.Minute)); err != nil {
		t.Fatalf("MarkRenew: %v", err)
	}
	if err := manager.UpdatePhase("running"); err != nil {
		t.Fatalf("UpdatePhase: %v", err)
	}
	if err := manager.SetRuntimePID(1234); err != nil {
		t.Fatalf("SetRuntimePID: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	snapshot := reopened.Snapshot()
	if !snapshot.Active() || snapshot.ExecutionID != "exec-1" ||
		snapshot.TaskID != "task-1" || snapshot.Phase != "running" ||
		snapshot.RuntimePID != 1234 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if snapshot.LastHeartbeatAt == nil || snapshot.LastRenewAt == nil {
		t.Errorf("timestamps missing: %+v", snapshot)
	}

	if err := manager.EndExecution(); err != nil {
		t.Fatalf("EndExecution: %v", err)
	}
	if manager.Snapshot().Active() {
		t.Fatal("execution still active after EndExecution")
	}
	if manager.Snapshot().LastHeartbeatAt == nil {
		t.Error("heartbeat time should survive EndExecution")
	}
}

func TestStateFileContainsNoClaimToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker-state.json")
	manager, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := manager.BeginExecution("worker-1", "exec-1", "task-1", "D:/project"); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	content := strings.ToLower(string(raw))
	for _, forbidden := range []string{"claim_token", "claimtoken", "agent_", "pairing"} {
		if strings.Contains(content, forbidden) {
			t.Errorf("state file contains %q: %s", forbidden, content)
		}
	}
}

func TestConcurrentBeginOnlyOneWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker-state.json")
	manager, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const goroutines = 8
	var waitGroup sync.WaitGroup
	results := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			results[slot] = manager.BeginExecution(
				"worker-1", "exec-"+string(rune('a'+slot)), "task", "D:/project")
		}(index)
	}
	waitGroup.Wait()

	successes := 0
	for index, err := range results {
		if err == nil {
			successes++
		} else if !errors.Is(err, ErrActiveExecution) {
			t.Errorf("begin %d = %v", index, err)
		}
	}
	if successes != 1 {
		t.Fatalf("successes = %d, want 1", successes)
	}
	if !manager.Snapshot().Active() {
		t.Fatal("state should be active")
	}
}

func TestConcurrentHeartbeatAndSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker-state.json")
	manager, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := manager.BeginExecution("worker-1", "exec-1", "task", "D:/project"); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	var waitGroup sync.WaitGroup
	for index := 0; index < 4; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			if err := manager.MarkHeartbeat(time.Now()); err != nil {
				t.Errorf("heartbeat %d: %v", slot, err)
			}
		}(index)
	}
	for index := 0; index < 4; index++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			_ = manager.Snapshot()
		}()
	}
	waitGroup.Wait()
}

// P3-09: Snapshot 时间指针深拷贝——外部修改不得污染 Manager 内部状态。
func TestSnapshotDeepCopiesTimePointers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker-state.json")
	manager, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := manager.BeginExecution("worker-1", "exec-1", "task-1", "D:/project"); err != nil {
		t.Fatalf("BeginExecution: %v", err)
	}
	baseTime := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	if err := manager.MarkHeartbeat(baseTime); err != nil {
		t.Fatalf("MarkHeartbeat: %v", err)
	}
	if err := manager.SetLeaseExpiresAt(baseTime.Add(5 * time.Minute)); err != nil {
		t.Fatalf("SetLeaseExpiresAt: %v", err)
	}
	if err := manager.MarkRenew(baseTime); err != nil {
		t.Fatalf("MarkRenew: %v", err)
	}
	snapshot := manager.Snapshot()
	mutated := baseTime.Add(24 * time.Hour)
	*snapshot.LastHeartbeatAt = mutated
	*snapshot.LastRenewAt = mutated
	*snapshot.LeaseExpiresAt = mutated
	fresh := manager.Snapshot()
	if !fresh.LastHeartbeatAt.Equal(baseTime) {
		t.Fatalf("LastHeartbeatAt polluted: %v", fresh.LastHeartbeatAt)
	}
	if !fresh.LastRenewAt.Equal(baseTime) {
		t.Fatalf("LastRenewAt polluted: %v", fresh.LastRenewAt)
	}
	if !fresh.LeaseExpiresAt.Equal(baseTime.Add(5 * time.Minute)) {
		t.Fatalf("LeaseExpiresAt polluted: %v", fresh.LeaseExpiresAt)
	}
}

// P3-10：落盘失败时内存快照不得被更新为未持久化状态。
func TestExecstatePersistFailureLeavesMemoryUnchanged(t *testing.T) {
	manager, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := manager.BeginExecution("worker-1", "exec-1", "task-1", "D:/project"); err != nil {
		t.Fatalf("BeginExecution: %v", err)
	}
	manager.persistHook = func() error { return errors.New("injected disk full") }
	leaseExpiry := time.Now().UTC().Add(5 * time.Minute)
	if err := manager.SetLeaseExpiresAt(leaseExpiry); !errors.Is(err, ErrPersistFailed) {
		t.Fatalf("SetLeaseExpiresAt err = %v, want ErrPersistFailed", err)
	}
	if snapshot := manager.Snapshot(); snapshot.LeaseExpiresAt != nil {
		t.Fatalf("memory must stay unchanged on persist failure, got lease %v", snapshot.LeaseExpiresAt)
	}
	if err := manager.EndExecution(); !errors.Is(err, ErrPersistFailed) {
		t.Fatalf("EndExecution err = %v, want ErrPersistFailed", err)
	}
	if snapshot := manager.Snapshot(); !snapshot.Active() || snapshot.ExecutionID != "exec-1" {
		t.Fatalf("active must remain after failed EndExecution, got %+v", snapshot)
	}
}

func TestMarkRenewWithoutExecution(t *testing.T) {
	manager, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := manager.MarkRenew(time.Now()); err == nil {
		t.Fatal("MarkRenew without execution must fail")
	}
}
