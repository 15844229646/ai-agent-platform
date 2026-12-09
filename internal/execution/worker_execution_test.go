package execution_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// claimForWorker 领取任务并返回结果。
func claimForWorker(t *testing.T, env *testEnv, agentID string) *execution.ClaimResult {
	t.Helper()
	claim, err := env.service.Claim(context.Background(), agentID, nil)
	if err != nil {
		t.Fatalf("claim for %s: %v", agentID, err)
	}
	return claim
}

func expireLease(t *testing.T, env *testEnv, executionID string) {
	t.Helper()
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(
		`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`,
		past, executionID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
}

func TestWorkerExecutionOwnership(t *testing.T) {
	env := newTestEnv(t)
	env.createTask(t, "task-owner", 50, "")
	claim := claimForWorker(t, env, "agent-1")
	ctx := context.Background()

	if err := env.service.WorkerMarkRunning(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken); err != nil {
		t.Fatalf("owner mark running: %v", err)
	}

	// 其他 Worker 一律按不存在处理。
	if _, err := env.service.WorkerRenewLease(
		ctx, "agent-2", claim.ExecutionID, claim.ClaimToken); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other worker renew = %v, want ErrNotFound", err)
	}
	// 同一 Worker 的错误 Claim Token 不能续租。
	if _, err := env.service.WorkerRenewLease(
		ctx, "agent-1", claim.ExecutionID, "ct_wrong"); !errors.Is(err, domain.ErrNotLeaseHolder) {
		t.Errorf("wrong token renew = %v, want ErrNotLeaseHolder", err)
	}
	if err := env.service.WorkerCompleteExecution(
		ctx, "agent-2", claim.ExecutionID, claim.ClaimToken, "theirs"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other worker complete = %v, want ErrNotFound", err)
	}
}

func TestWorkerExpiredLeaseCannotRenew(t *testing.T) {
	env := newTestEnv(t)
	env.createTask(t, "task-expired", 50, "")
	claim := claimForWorker(t, env, "agent-1")
	expireLease(t, env, claim.ExecutionID)

	if _, err := env.service.WorkerRenewLease(
		context.Background(), "agent-1", claim.ExecutionID, claim.ClaimToken,
	); !errors.Is(err, domain.ErrLeaseExpired) {
		t.Fatalf("expired renew = %v, want ErrLeaseExpired", err)
	}
	if err := env.service.WorkerCompleteExecution(
		context.Background(), "agent-1", claim.ExecutionID, claim.ClaimToken, "late",
	); !errors.Is(err, domain.ErrLeaseExpired) {
		t.Fatalf("expired complete = %v, want ErrLeaseExpired", err)
	}
}

func TestWorkerOldExecutionCannotAffectNew(t *testing.T) {
	env := newTestEnv(t)
	env.createTask(t, "task-retry", 50, "")
	ctx := context.Background()

	first := claimForWorker(t, env, "agent-1")
	expireLease(t, env, first.ExecutionID)
	if _, err := env.service.ReclaimExpiredExecution(ctx, first.ExecutionID); err != nil {
		t.Fatalf("reclaim first: %v", err)
	}
	if status := env.taskStatus(t, "task-retry"); status != task.StatusPending {
		t.Fatalf("task after reclaim = %s, want pending", status)
	}

	second := claimForWorker(t, env, "agent-1")
	if second.ExecutionID == first.ExecutionID {
		t.Fatal("second claim reused execution id")
	}
	if err := env.service.WorkerMarkRunning(
		ctx, "agent-1", second.ExecutionID, second.ClaimToken); err != nil {
		t.Fatalf("mark second running: %v", err)
	}
	if err := env.service.WorkerCompleteExecution(
		ctx, "agent-1", second.ExecutionID, second.ClaimToken, "second done"); err != nil {
		t.Fatalf("complete second: %v", err)
	}
	if status := env.taskStatus(t, "task-retry"); status != task.StatusReview {
		t.Fatalf("task after second complete = %s", status)
	}

	// 旧轮次的 token 即使格式正确也不能影响新轮次。
	if err := env.service.WorkerCompleteExecution(
		ctx, "agent-1", first.ExecutionID, first.ClaimToken, "stale"); !errors.Is(
		err, domain.ErrExecutionEnded) {
		t.Fatalf("stale complete = %v, want ErrExecutionEnded", err)
	}
	if status := env.taskStatus(t, "task-retry"); status != task.StatusReview {
		t.Errorf("task after stale complete = %s, want review", status)
	}
}

func TestWorkerCancelRequestedBlocksRenew(t *testing.T) {
	env := newTestEnv(t)
	env.createTask(t, "task-cancel", 50, "")
	claim := claimForWorker(t, env, "agent-1")
	ctx := context.Background()

	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested = 1 WHERE id = ?`, claim.TaskID); err != nil {
		t.Fatalf("request cancel: %v", err)
	}
	if _, err := env.service.WorkerRenewLease(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
	); !errors.Is(err, domain.ErrCancelRequested) {
		t.Fatalf("cancelled renew = %v, want ErrCancelRequested", err)
	}
	if err := env.service.WorkerCompleteExecution(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, "done"); err != nil {
		t.Fatalf("complete after cancel: %v", err)
	}
	if status := env.taskStatus(t, "task-cancel"); status != task.StatusCancelled {
		t.Errorf("task after cancelled complete = %s, want cancelled", status)
	}
}

func TestWorkerCompleteAndFailConcurrent(t *testing.T) {
	env := newTestEnv(t)
	env.createTask(t, "task-complete-fail", 50, "")
	claim := claimForWorker(t, env, "agent-1")
	ctx := context.Background()
	if err := env.service.WorkerMarkRunning(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken); err != nil {
		t.Fatalf("mark running: %v", err)
	}

	var waitGroup sync.WaitGroup
	var completeErr, failErr error
	waitGroup.Add(2)
	go func() {
		defer waitGroup.Done()
		completeErr = env.service.WorkerCompleteExecution(
			ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, "done")
	}()
	go func() {
		defer waitGroup.Done()
		failErr = env.service.WorkerFailExecution(
			ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, "worker_error", "boom")
	}()
	waitGroup.Wait()

	successes := 0
	for _, err := range []error{completeErr, failErr} {
		if err == nil {
			successes++
		} else if !errors.Is(err, domain.ErrExecutionEnded) {
			t.Errorf("concurrent end = %v, want ErrExecutionEnded", err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful ends = %d, want 1", successes)
	}
	status := env.taskStatus(t, "task-complete-fail")
	if status != task.StatusReview && status != task.StatusFailed {
		t.Errorf("task status = %s", status)
	}
}

func TestWorkerReleaseAndReclaimConcurrent(t *testing.T) {
	env := newTestEnv(t)
	env.createTask(t, "task-release-reclaim", 50, "")
	claim := claimForWorker(t, env, "agent-1")
	expireLease(t, env, claim.ExecutionID)
	ctx := context.Background()

	var waitGroup sync.WaitGroup
	var releaseErr, reclaimErr error
	waitGroup.Add(2)
	go func() {
		defer waitGroup.Done()
		releaseErr = env.service.WorkerReleaseExecution(
			ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, "worker_release")
	}()
	go func() {
		defer waitGroup.Done()
		_, reclaimErr = env.service.ReclaimExpiredExecution(ctx, claim.ExecutionID)
	}()
	waitGroup.Wait()

	for _, err := range []error{releaseErr, reclaimErr} {
		if err != nil && !errors.Is(err, domain.ErrLeaseExpired) &&
			!errors.Is(err, domain.ErrExecutionEnded) {
			t.Errorf("release/reclaim = %v", err)
		}
	}

	var active int
	if err := env.db.QueryRow(`
		SELECT COUNT(*) FROM task_executions
		 WHERE task_id = ? AND status = 'active'`, claim.TaskID).Scan(&active); err != nil {
		t.Fatalf("count active: %v", err)
	}
	if active != 0 {
		t.Errorf("active executions = %d, want 0", active)
	}
	if status := env.taskStatus(t, "task-release-reclaim"); status != task.StatusPending {
		t.Errorf("task status = %s, want pending", status)
	}
}

func TestWorkerRenewAndReclaimConcurrent(t *testing.T) {
	env := newTestEnv(t)
	env.createTask(t, "task-renew-reclaim", 50, "")
	claim := claimForWorker(t, env, "agent-1")
	ctx := context.Background()

	// 让租约刚好处于过期边界：先过期，再并发续租与回收。
	expireLease(t, env, claim.ExecutionID)

	var waitGroup sync.WaitGroup
	var renewErr, reclaimErr error
	waitGroup.Add(2)
	go func() {
		defer waitGroup.Done()
		_, renewErr = env.service.WorkerRenewLease(
			ctx, "agent-1", claim.ExecutionID, claim.ClaimToken)
	}()
	go func() {
		defer waitGroup.Done()
		_, reclaimErr = env.service.ReclaimExpiredExecution(ctx, claim.ExecutionID)
	}()
	waitGroup.Wait()

	if renewErr != nil && !errors.Is(renewErr, domain.ErrLeaseExpired) &&
		!errors.Is(renewErr, domain.ErrExecutionEnded) {
		t.Errorf("renew = %v", renewErr)
	}
	if reclaimErr != nil {
		t.Errorf("reclaim = %v", reclaimErr)
	}
}
