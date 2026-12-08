package execution_test

import (
	"context"
	"testing"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// 审查用：绕过状态机，验证「execution 归属」是否有独立校验。
//
// 关键场景：两个任务都处于 running（都占执行权），
// 此时状态机允许 running -> review，不会拦。
// 若 VerifyClaimToken 不校验 task_id，就会出现「task-1 的 token 结束 task-2 的轮次」。
func TestAuditCrossTaskSameStatus(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	env.createTask(t, "task-2", 40, "")

	// 让 task-2 先被领走（priority 40 低于 50，所以先改 priority 再领）
	if _, err := env.db.Exec(
		`UPDATE tasks SET priority = 100 WHERE id = 'task-2'`); err != nil {
		t.Fatalf("bump priority: %v", err)
	}

	first, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	t.Logf("第一个领到: %s", first.TaskID)

	second, err := env.service.Claim(ctx, "agent-2", nil)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	t.Logf("第二个领到: %s", second.TaskID)

	// 两个都推进到 running
	firstHash := execution.HashClaimToken(first.ClaimToken)
	secondHash := execution.HashClaimToken(second.ClaimToken)
	if err := env.service.MarkRunning(ctx, first.TaskID, first.ExecutionID, firstHash); err != nil {
		t.Fatalf("mark first running: %v", err)
	}
	if err := env.service.MarkRunning(ctx, second.TaskID, second.ExecutionID, secondHash); err != nil {
		t.Fatalf("mark second running: %v", err)
	}

	// 现在两个任务都是 running。
	// 用 first 的 execution+token，但声称操作 second 的 taskID。
	// 状态机允许 running -> review，所以必须靠归属校验拦住。
	err = env.service.CompleteExecution(
		ctx, second.TaskID, first.ExecutionID, firstHash, "cross-task probe",
	)

	if err == nil {
		t.Error("VULNERABILITY CONFIRMED: task-1's execution completed task-2")
		t.Logf("  second task 状态: %s", env.taskStatus(t, second.TaskID))
		t.Logf("  first execution 状态: %s",
			env.executionStatus(t, first.ExecutionID))
	} else {
		t.Logf("被拒（正确）：%v", err)
	}

	// 无论结果如何，两个任务都不应被错误地改动
	t.Logf("task-1 状态: %s", env.taskStatus(t, first.TaskID))
	t.Logf("task-2 状态: %s", env.taskStatus(t, second.TaskID))
}

// 反向验证：execution 不存在于该 task 时，ReleaseExecution 的行为。
func TestAuditCrossTaskRelease(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	env.createTask(t, "task-2", 40, "")

	claim1, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("claim1: %v", err)
	}
	if _, err := env.db.Exec(
		`UPDATE tasks SET priority = 100 WHERE id = 'task-2'`); err != nil {
		t.Fatalf("bump priority: %v", err)
	}
	claim2, err := env.service.Claim(ctx, "agent-2", nil)
	if err != nil {
		t.Fatalf("claim2: %v", err)
	}

	token1Hash := execution.HashClaimToken(claim1.ClaimToken)

	// task-2 处于 claimed，状态机允许 claimed -> pending（release）。
	// 用 task-1 的 execution+token 去释放 task-2。
	err = env.service.ReleaseExecution(
		ctx, claim2.TaskID, claim1.ExecutionID, token1Hash, "cross release",
	)
	if err == nil {
		t.Errorf("VULNERABILITY: released task %s using execution of task %s",
			claim2.TaskID, claim1.TaskID)
	} else {
		t.Logf("被拒（正确）：%v", err)
	}

	if status := env.taskStatus(t, claim2.TaskID); status != task.StatusClaimed {
		t.Errorf("task-2 should stay claimed, got %s", status)
	}
	_ = domain.ErrNotFound
}
