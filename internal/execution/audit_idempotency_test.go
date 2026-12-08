package execution_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// 审查项：CompleteExecution / FailExecution 的幂等性。
//
// 同一 execution 重复上报同一终态，第二次应被拒（execution 已 ended），
// 且不能让任务状态发生二次变化。
func TestAuditCompleteIdempotency(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	if err := env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, tokenHash); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}

	// 第一次 complete 成功
	if err := env.service.CompleteExecution(
		ctx, claim.TaskID, claim.ExecutionID, tokenHash, "done",
	); err != nil {
		t.Fatalf("first complete: %v", err)
	}
	firstStatus := env.taskStatus(t, "task-1")
	t.Logf("首次 complete 后状态: %s", firstStatus)

	// 第二次重复上报
	err = env.service.CompleteExecution(ctx, claim.TaskID, claim.ExecutionID, tokenHash, "done again")
	if err == nil {
		t.Error("重复 complete 应当被拒绝（非幂等）")
	} else {
		t.Logf("重复 complete 被拒（正确）：%v", err)
		if !errors.Is(err, domain.ErrExecutionEnded) && !errors.Is(err, domain.ErrLeaseExpired) {
			t.Logf("  错误类型不是预期（ExecutionEnded/LeaseExpired）：%v", err)
		}
	}

	// 状态不能被二次改变
	if got := env.taskStatus(t, "task-1"); got != firstStatus {
		t.Errorf("重复上报改变了任务状态: %s -> %s", firstStatus, got)
	}

	// review 之后尝试 fail 也必须被拒
	err = env.service.FailExecution(ctx, claim.TaskID, claim.ExecutionID, tokenHash, "x", "y")
	if err == nil {
		t.Error("review 之后的 fail 应当被拒绝")
	} else {
		t.Logf("review 后 fail 被拒（正确）：%v", err)
	}
	if got := env.taskStatus(t, "task-1"); got != task.StatusReview {
		t.Errorf("task 状态被意外改动: %s", got)
	}
}

// 审查项：旧 execution 的迟到请求不能影响新 execution。
func TestAuditLateRequestDoesNotAffectNewExecution(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	first, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	firstHash := execution.HashClaimToken(first.ClaimToken)

	// 第一轮被回收（模拟 Worker 失联）
	if _, err := env.db.Exec(
		`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`,
		domain.FormatTime(time.Now().UTC().Add(-time.Minute)), first.ExecutionID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := env.service.ReclaimExpiredExecution(ctx, first.ExecutionID); err != nil {
		t.Fatalf("reclaim: %v", err)
	}

	// 新一轮
	second, err := env.service.Claim(ctx, "agent-2", nil)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	secondHash := execution.HashClaimToken(second.ClaimToken)
	if err := env.service.MarkRunning(ctx, second.TaskID, second.ExecutionID, secondHash); err != nil {
		t.Fatalf("mark second running: %v", err)
	}

	beforeStatus := env.taskStatus(t, "task-1")
	beforeExecStatus := env.executionStatus(t, second.ExecutionID)
	t.Logf("新一轮 running，execution 状态: %s", beforeExecStatus)

	// 旧 Worker 用旧 execution+token 尝试各种上报
	attempts := []struct {
		name string
		run  func() error
	}{
		{"MarkRunning", func() error {
			return env.service.MarkRunning(ctx, first.TaskID, first.ExecutionID, firstHash)
		}},
		{"CompleteExecution", func() error {
			return env.service.CompleteExecution(ctx, first.TaskID, first.ExecutionID, firstHash, "late")
		}},
		{"FailExecution", func() error {
			return env.service.FailExecution(ctx, first.TaskID, first.ExecutionID, firstHash, "late", "late")
		}},
		{"ReleaseExecution", func() error {
			return env.service.ReleaseExecution(ctx, first.TaskID, first.ExecutionID, firstHash, "late")
		}},
	}

	for _, attempt := range attempts {
		err := attempt.run()
		if err == nil {
			t.Errorf("旧 execution 的 %s 竟然成功，迟到请求未被拦截", attempt.name)
		} else {
			t.Logf("旧 execution %s 被拒（正确）", attempt.name)
		}
	}

	// 新轮次不受影响
	if got := env.taskStatus(t, "task-1"); got != beforeStatus {
		t.Errorf("迟到请求改变了任务状态: %s -> %s", beforeStatus, got)
	}
	if got := env.executionStatus(t, second.ExecutionID); got != beforeExecStatus {
		t.Errorf("迟到请求改变了新 execution 状态: %s -> %s", beforeExecStatus, got)
	}
}

// 审查项：Cancel 与 ForceCancel 是否可能重复结束同一个 execution。
func TestAuditCancelAndForceCancelNoDoubleEnd(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	if err := env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, tokenHash); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}

	// 1) 请求取消
	needsWorker, err := env.service.LockTaskForCancel(ctx, "task-1", "audit")
	if err != nil {
		t.Fatalf("LockTaskForCancel: %v", err)
	}
	if !needsWorker {
		t.Fatal("running 任务应当需要 worker 配合")
	}

	// 2) Worker 响应取消：ReleaseExecution（这是正常路径）
	if err := env.service.ReleaseExecution(
		ctx, claim.TaskID, claim.ExecutionID, tokenHash, "cancelled by worker",
	); err != nil {
		t.Fatalf("ReleaseExecution: %v", err)
	}
	statusAfterRelease := env.taskStatus(t, "task-1")
	t.Logf("Worker 释放后状态: %s", statusAfterRelease)
	if statusAfterRelease != task.StatusCancelled {
		t.Errorf("取消优先，应直接 cancelled，实际 %s", statusAfterRelease)
	}

	// 3) 此时再 ForceCancelExpired：execution 已结束，应无动作
	forced, err := env.service.ForceCancelExpired(ctx, "task-1", 1)
	if err != nil {
		t.Fatalf("ForceCancelExpired: %v", err)
	}
	if forced {
		t.Error("execution 已结束后，ForceCancelExpired 不应再次生效")
	} else {
		t.Log("ForceCancelExpired 无动作（正确）")
	}

	// execution 只能有一条 ended 记录，且不能被二次改写
	var endedCount int
	if err := env.db.QueryRow(`
		SELECT COUNT(*) FROM task_executions
		 WHERE task_id='task-1' AND status='ended'`).Scan(&endedCount); err != nil {
		t.Fatalf("count ended: %v", err)
	}
	if endedCount != 1 {
		t.Errorf("expected exactly 1 ended execution, got %d", endedCount)
	}
}
