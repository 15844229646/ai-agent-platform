package execution_test

import (
	"context"
	"testing"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// 审查用：验证「taskID 与 executionID 不匹配」时的实际行为。
//
// 场景：Worker A 合法持有 task-1 的 execution/token。
// 但上报时把 taskID 换成 task-2（也在 pending），executionID/token 仍是 task-1 的。
//
// 预期（安全）：拒绝，因为 execution 不属于 task-2。
// 若通过，则是跨任务写入漏洞。
func TestAuditCrossTaskOperationIsRejected(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	env.createTask(t, "task-2", 40, "")

	// 领走 task-1
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if claim.TaskID != "task-1" {
		t.Fatalf("expected task-1, got %s", claim.TaskID)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)

	// 恶意/错误的组合：task-2 + task-1 的 execution/token
	err = env.service.MarkRunning(ctx, "task-2", claim.ExecutionID, tokenHash)

	if err == nil {
		t.Log("=== 跨任务写入【通过】——这是缺陷 ===")
	} else if err == domain.ErrNotFound {
		t.Log("=== 被拒，错误为 ErrNotFound ===")
	} else {
		t.Logf("=== 被拒，错误：%v ===", err)
	}

	t.Logf("task-1 状态: %s", env.taskStatus(t, "task-1"))
	t.Logf("task-2 状态: %s", env.taskStatus(t, "task-2"))

	// 检查 task-2 是否被污染
	if status := env.taskStatus(t, "task-2"); status != task.StatusPending {
		t.Errorf("VULNERABILITY: task-2 was modified to %s by another task's execution", status)
	}
	if status := env.taskStatus(t, "task-1"); status != task.StatusClaimed {
		t.Errorf("task-1 should still be claimed, got %s", status)
	}
}
