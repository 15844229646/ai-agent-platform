package execution_test

import (
	"context"
	"errors"
	"testing"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// P1 修复后的专项测试：验证「task_id + execution_id + claim token」三元归属。
//
// 任务书要求覆盖的 6 个场景，每个都用独立的子测试固化。

// pairEnv 准备两个都处于 claimed 的任务，返回各自的 claim 结果。
type claimedPair struct {
	env    *testEnv
	claimA *execution.ClaimResult // 属于 task-a
	claimB *execution.ClaimResult // 属于 task-b
	hashA  string
	hashB  string
}

func setupClaimedPair(t *testing.T) *claimedPair {
	t.Helper()
	env := newTestEnv(t)
	ctx := context.Background()

	// task-a 优先级高，先被领走
	env.createTask(t, "task-a", 90, "")
	env.createTask(t, "task-b", 10, "")

	claimA, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("claim A: %v", err)
	}
	claimB, err := env.service.Claim(ctx, "agent-2", nil)
	if err != nil {
		t.Fatalf("claim B: %v", err)
	}

	if claimA.TaskID != "task-a" {
		t.Fatalf("expected claimA to be task-a, got %s", claimA.TaskID)
	}
	if claimB.TaskID != "task-b" {
		t.Fatalf("expected claimB to be task-b, got %s", claimB.TaskID)
	}

	return &claimedPair{
		env:    env,
		claimA: claimA,
		claimB: claimB,
		hashA:  execution.HashClaimToken(claimA.ClaimToken),
		hashB:  execution.HashClaimToken(claimB.ClaimToken),
	}
}

// 场景 1：task-a + task-a execution + 正确 Token → 成功。
func TestOwnershipMatchedTripleSucceeds(t *testing.T) {
	pair := setupClaimedPair(t)
	ctx := context.Background()

	if err := pair.env.service.MarkRunning(
		ctx, pair.claimA.TaskID, pair.claimA.ExecutionID, pair.hashA,
	); err != nil {
		t.Fatalf("matched triple must succeed, got %v", err)
	}

	status, err := pair.env.service.GetTaskStatus(ctx, pair.claimA.TaskID)
	if err != nil {
		t.Fatalf("GetTaskStatus: %v", err)
	}
	if status != task.StatusRunning {
		t.Fatalf("expected running, got %s", status)
	}

	// 全程完成也应成功
	if err := pair.env.service.CompleteExecution(
		ctx, pair.claimA.TaskID, pair.claimA.ExecutionID, pair.hashA, "ok",
	); err != nil {
		t.Fatalf("complete with matched triple: %v", err)
	}
}

// 场景 2：task-a + task-b execution + task-b 正确 Token → execution_mismatch。
//
// 这是「跨任务组合」的核心用例：token 本身是有效的（属于 task-b），
// 但 task_id 与 execution 不属于同一任务，必须拒绝。
func TestCrossTaskWithValidOtherTokenIsMismatch(t *testing.T) {
	pair := setupClaimedPair(t)
	ctx := context.Background()

	err := pair.env.service.MarkRunning(
		ctx, pair.claimA.TaskID, pair.claimB.ExecutionID, pair.hashB,
	)
	if err == nil {
		t.Fatal("cross-task combination with a valid other-task token must be rejected")
	}
	if !errors.Is(err, domain.ErrExecutionMismatch) {
		t.Fatalf("expected ErrExecutionMismatch, got %v", err)
	}

	// 两个任务都不能被改动
	assertTaskStatus(t, pair.env, "task-a", task.StatusClaimed)
	assertTaskStatus(t, pair.env, "task-b", task.StatusClaimed)
}

// 场景 3：task-a + task-b execution + task-a Token → 拒绝。
func TestCrossTaskExecutionWithOwnTokenIsRejected(t *testing.T) {
	pair := setupClaimedPair(t)
	ctx := context.Background()

	// task-a 的 token，指向 task-b 的 execution，声称操作 task-a
	err := pair.env.service.MarkRunning(
		ctx, pair.claimA.TaskID, pair.claimB.ExecutionID, pair.hashA,
	)
	if err == nil {
		t.Fatal("task-a token must not operate task-b execution")
	}
	t.Logf("被拒：%v", err)

	assertTaskStatus(t, pair.env, "task-a", task.StatusClaimed)
	assertTaskStatus(t, pair.env, "task-b", task.StatusClaimed)
}

// 场景 4：task-a + task-a execution + 错误 Token → 拒绝（ErrNotLeaseHolder）。
func TestCorrectTripleWithWrongTokenIsRejected(t *testing.T) {
	pair := setupClaimedPair(t)
	ctx := context.Background()

	wrongHash := execution.HashClaimToken("ct_this_is_not_the_real_token")

	err := pair.env.service.MarkRunning(
		ctx, pair.claimA.TaskID, pair.claimA.ExecutionID, wrongHash,
	)
	if err == nil {
		t.Fatal("wrong token must be rejected")
	}
	if !errors.Is(err, domain.ErrNotLeaseHolder) {
		t.Fatalf("expected ErrNotLeaseHolder, got %v", err)
	}

	assertTaskStatus(t, pair.env, "task-a", task.StatusClaimed)
}

// 场景 5：旧 execution 操作新 execution → 拒绝。
func TestOldExecutionCannotOperateNewExecution(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")

	first, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	firstHash := execution.HashClaimToken(first.ClaimToken)

	// 第一轮正常结束后，新一轮被领取
	if err := env.service.MarkRunning(ctx, first.TaskID, first.ExecutionID, firstHash); err != nil {
		t.Fatalf("mark first running: %v", err)
	}
	if err := env.service.CompleteExecution(
		ctx, first.TaskID, first.ExecutionID, firstHash, "v1"); err != nil {
		t.Fatalf("complete first: %v", err)
	}

	// review -> pending
	if _, err := env.db.Exec(
		`UPDATE tasks SET status='pending' WHERE id='task-1'`); err != nil {
		t.Fatalf("reset to pending: %v", err)
	}

	second, err := env.service.Claim(ctx, "agent-2", nil)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	secondHash := execution.HashClaimToken(second.ClaimToken)

	// 旧 execution + 旧 token，声称操作同一任务的当前执行
	err = env.service.MarkRunning(ctx, second.TaskID, first.ExecutionID, firstHash)
	if err == nil {
		t.Fatal("old execution must not drive the new attempt")
	}
	t.Logf("旧 execution 被拒：%v", err)

	// 旧 token 配新 execution 也必须被拒
	err = env.service.MarkRunning(ctx, second.TaskID, second.ExecutionID, firstHash)
	if err == nil {
		t.Fatal("old token must not drive the new execution")
	}
	t.Logf("旧 token 被拒：%v", err)

	// 新 execution 状态未变
	if got := env.executionStatus(t, second.ExecutionID); got != execution.StatusActive {
		t.Fatalf("new execution status changed: %s", got)
	}
	// 新轮次仍可正常工作
	if err := env.service.MarkRunning(
		ctx, second.TaskID, second.ExecutionID, secondHash,
	); err != nil {
		t.Fatalf("new execution should still work: %v", err)
	}
}

// 场景 6：跨任务的 Complete / Fail / Release 全部拒绝。
func TestCrossTaskCompleteFailReleaseAllRejected(t *testing.T) {
	pair := setupClaimedPair(t)
	ctx := context.Background()

	// 先让两个任务都进入 running，这样状态机不会成为唯一防线
	if err := pair.env.service.MarkRunning(
		ctx, pair.claimA.TaskID, pair.claimA.ExecutionID, pair.hashA); err != nil {
		t.Fatalf("mark A running: %v", err)
	}
	if err := pair.env.service.MarkRunning(
		ctx, pair.claimB.TaskID, pair.claimB.ExecutionID, pair.hashB); err != nil {
		t.Fatalf("mark B running: %v", err)
	}

	// 每个操作都用「task-a + task-b 的 execution + task-b 的 token」这一跨任务组合
	cases := []struct {
		name string
		run  func() error
	}{
		{
			name: "CompleteExecution",
			run: func() error {
				return pair.env.service.CompleteExecution(
					ctx, pair.claimA.TaskID, pair.claimB.ExecutionID, pair.hashB, "cross")
			},
		},
		{
			name: "FailExecution",
			run: func() error {
				return pair.env.service.FailExecution(
					ctx, pair.claimA.TaskID, pair.claimB.ExecutionID, pair.hashB, "x", "y")
			},
		},
		{
			name: "ReleaseExecution",
			run: func() error {
				return pair.env.service.ReleaseExecution(
					ctx, pair.claimA.TaskID, pair.claimB.ExecutionID, pair.hashB, "cross")
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := testCase.run()
			if err == nil {
				t.Fatalf("cross-task %s must be rejected", testCase.name)
			}
			if !errors.Is(err, domain.ErrExecutionMismatch) {
				t.Fatalf("expected ErrExecutionMismatch, got %v", err)
			}
		})
	}

	// 两个任务都必须保持 running，execution 都保持 active
	assertTaskStatus(t, pair.env, "task-a", task.StatusRunning)
	assertTaskStatus(t, pair.env, "task-b", task.StatusRunning)
	if got := pair.env.executionStatus(t, pair.claimA.ExecutionID); got != execution.StatusActive {
		t.Errorf("task-a execution changed: %s", got)
	}
	if got := pair.env.executionStatus(t, pair.claimB.ExecutionID); got != execution.StatusActive {
		t.Errorf("task-b execution changed: %s", got)
	}
}

// 补充：execution 不存在时的错误语义必须是 ErrNotFound（不是 mismatch）。
func TestUnknownExecutionReportsNotFound(t *testing.T) {
	pair := setupClaimedPair(t)
	ctx := context.Background()

	err := pair.env.service.MarkRunning(
		ctx, pair.claimA.TaskID, "no-such-execution-id", pair.hashA,
	)
	if err == nil {
		t.Fatal("unknown execution must be rejected")
	}
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

// 补充：错误信息不得泄漏 claim token（明文或哈希）。
func TestOwnershipErrorDoesNotLeakToken(t *testing.T) {
	pair := setupClaimedPair(t)
	ctx := context.Background()

	err := pair.env.service.MarkRunning(
		ctx, pair.claimA.TaskID, pair.claimB.ExecutionID, pair.hashB,
	)
	if err == nil {
		t.Fatal("expected rejection")
	}

	message := err.Error()
	if containsSubstring(message, pair.claimA.ClaimToken) {
		t.Errorf("error message leaks task-a plain token: %s", message)
	}
	if containsSubstring(message, pair.claimB.ClaimToken) {
		t.Errorf("error message leaks task-b plain token: %s", message)
	}
	if containsSubstring(message, pair.hashA) || containsSubstring(message, pair.hashB) {
		t.Errorf("error message leaks token hash: %s", message)
	}
}

func assertTaskStatus(t *testing.T, env *testEnv, taskID string, want task.Status) {
	t.Helper()
	got, err := env.service.GetTaskStatus(context.Background(), taskID)
	if err != nil {
		t.Fatalf("GetTaskStatus(%s): %v", taskID, err)
	}
	if got != want {
		t.Errorf("task %s: expected %s, got %s", taskID, want, got)
	}
}

func containsSubstring(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	if len(needle) > len(haystack) {
		return false
	}
	for index := 0; index+len(needle) <= len(haystack); index++ {
		if haystack[index:index+len(needle)] == needle {
			return true
		}
	}
	return false
}
