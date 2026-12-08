package execution_test

import (
	"context"
	"errors"
	"testing"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// 本文件验证 VerifyClaimToken 的「信息泄漏防护」。
//
// 核心安全要求：
//   **在 claim token 被证明正确之前，不得透露任何关于该 execution 的状态。**
//
// 若先返回 ErrExecutionMismatch 或 ErrExecutionEnded，持有任意错误 token 的人
// 就能用它当探针，逐个 execution_id 试探出：
//   · 哪些 execution 存在
//   · 它们属于哪个任务
//   · 它们是否已结束
//
// 因此判定顺序必须是：不存在 → **token** → 归属 → 状态 → 租约。

// setupInfoLeakEnv 准备一个已结束的 execution 和一个其他任务的 execution。
type leakEnv struct {
	env *testEnv

	// taskA 的当前活跃轮次
	activeTaskID      string
	activeExecutionID string
	activeTokenHash   string
	activePlainToken  string

	// taskB 的当前活跃轮次（用于跨任务探测）
	otherTaskID      string
	otherExecutionID string
	otherTokenHash   string

	// taskC 的一个已结束轮次
	endedTaskID      string
	endedExecutionID string
	endedTokenHash   string
}

func setupLeakEnv(t *testing.T) *leakEnv {
	t.Helper()
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-a", 90, "")
	env.createTask(t, "task-b", 80, "")
	env.createTask(t, "task-c", 70, "")

	claimA, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("claim A: %v", err)
	}
	claimB, err := env.service.Claim(ctx, "agent-2", nil)
	if err != nil {
		t.Fatalf("claim B: %v", err)
	}
	claimC, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("claim C: %v", err)
	}

	if claimA.TaskID != "task-a" || claimB.TaskID != "task-b" || claimC.TaskID != "task-c" {
		t.Fatalf("unexpected claim order: %s %s %s", claimA.TaskID, claimB.TaskID, claimC.TaskID)
	}

	hashA := execution.HashClaimToken(claimA.ClaimToken)
	hashB := execution.HashClaimToken(claimB.ClaimToken)
	hashC := execution.HashClaimToken(claimC.ClaimToken)

	// 把 task-c 的轮次正常结束，制造一个「已结束的 execution」
	if err := env.service.MarkRunning(ctx, "task-c", claimC.ExecutionID, hashC); err != nil {
		t.Fatalf("mark C running: %v", err)
	}
	if err := env.service.CompleteExecution(ctx, "task-c", claimC.ExecutionID, hashC, "done"); err != nil {
		t.Fatalf("complete C: %v", err)
	}

	return &leakEnv{
		env:               env,
		activeTaskID:      "task-a",
		activeExecutionID: claimA.ExecutionID,
		activeTokenHash:   hashA,
		activePlainToken:  claimA.ClaimToken,
		otherTaskID:       "task-b",
		otherExecutionID:  claimB.ExecutionID,
		otherTokenHash:    hashB,
		endedTaskID:       "task-c",
		endedExecutionID:  claimC.ExecutionID,
		endedTokenHash:    hashC,
	}
}

// 场景 1：正确 token + 正确 task_id → 通过。
func TestLeak_CorrectTokenAndTaskPasses(t *testing.T) {
	fixture := setupLeakEnv(t)
	ctx := context.Background()

	if err := fixture.env.service.MarkRunning(
		ctx, fixture.activeTaskID, fixture.activeExecutionID, fixture.activeTokenHash,
	); err != nil {
		t.Fatalf("correct triple must succeed, got %v", err)
	}
}

// 场景 2：错误 token + 错误 task_id → 不得返回可探测归属/状态的信息。
//
// 这是最关键的一条：攻击者既不知道 token 也不知道归属，
// 只能拿到「凭据不对」，不能区分「execution 存在」「属于谁」「是否已结束」。
func TestLeak_WrongTokenAndWrongTaskRevealsNothing(t *testing.T) {
	fixture := setupLeakEnv(t)
	ctx := context.Background()

	wrongHash := execution.HashClaimToken("ct_attacker_guessed_token")

	// 2a) 用一个「存在的、属于别人的、仍活跃的」execution
	err := fixture.env.service.MarkRunning(
		ctx, "task-a", fixture.otherExecutionID, wrongHash,
	)
	if err == nil {
		t.Fatal("wrong token must be rejected")
	}
	if !errors.Is(err, domain.ErrNotLeaseHolder) {
		t.Fatalf("wrong token must report ErrNotLeaseHolder, got %v", err)
	}
	if errors.Is(err, domain.ErrExecutionMismatch) {
		t.Fatal("LEAK: wrong token revealed that the execution belongs to another task")
	}
	if errors.Is(err, domain.ErrExecutionEnded) {
		t.Fatal("LEAK: wrong token revealed the execution status")
	}

	// 2b) 用一个「存在的、已结束的」execution + 错误 token
	err = fixture.env.service.MarkRunning(
		ctx, fixture.endedTaskID, fixture.endedExecutionID, wrongHash,
	)
	if err == nil {
		t.Fatal("wrong token must be rejected")
	}
	if !errors.Is(err, domain.ErrNotLeaseHolder) {
		t.Fatalf("wrong token on ended execution must also report ErrNotLeaseHolder, got %v", err)
	}
	if errors.Is(err, domain.ErrExecutionEnded) {
		t.Fatal("LEAK: wrong token revealed that the execution had ended")
	}
}

// 场景 3：正确 token + 错误 task_id → 返回 ErrExecutionMismatch。
//
// 此时凭据已被证明正确，告知「目标不对」是安全的。
func TestLeak_CorrectTokenWrongTaskReportsMismatch(t *testing.T) {
	fixture := setupLeakEnv(t)
	ctx := context.Background()

	err := fixture.env.service.MarkRunning(
		ctx, fixture.activeTaskID, fixture.otherExecutionID, fixture.otherTokenHash,
	)
	if err == nil {
		t.Fatal("cross-task combination must be rejected")
	}
	if !errors.Is(err, domain.ErrExecutionMismatch) {
		t.Fatalf("expected ErrExecutionMismatch, got %v", err)
	}
}

// 场景 4：已结束 execution + 错误 token → 不得泄漏结束状态。
func TestLeak_EndedExecutionWithWrongTokenHidesStatus(t *testing.T) {
	fixture := setupLeakEnv(t)
	ctx := context.Background()

	wrongHash := execution.HashClaimToken("ct_another_guess")

	// 用正确的 task_id，但错误 token
	err := fixture.env.service.MarkRunning(
		ctx, fixture.endedTaskID, fixture.endedExecutionID, wrongHash,
	)
	if err == nil {
		t.Fatal("wrong token must be rejected")
	}
	if !errors.Is(err, domain.ErrNotLeaseHolder) {
		t.Fatalf("expected ErrNotLeaseHolder, got %v", err)
	}
	if errors.Is(err, domain.ErrExecutionEnded) {
		t.Fatal("LEAK: wrong token learned that the execution ended")
	}
}

// 场景 4b：已结束 execution + **正确** token → 应当报 Ended。
//
// 与 4 对照：只有凭据正确时才透露状态，这才是正确的信息边界。
func TestLeak_EndedExecutionWithCorrectTokenReportsEnded(t *testing.T) {
	fixture := setupLeakEnv(t)
	ctx := context.Background()

	err := fixture.env.service.MarkRunning(
		ctx, fixture.endedTaskID, fixture.endedExecutionID, fixture.endedTokenHash,
	)
	if err == nil {
		t.Fatal("ended execution must be rejected")
	}
	if !errors.Is(err, domain.ErrExecutionEnded) {
		t.Fatalf("with a valid token the ended status may be revealed; expected ErrExecutionEnded, got %v", err)
	}
}

// 场景 5：旧 execution 的 token 不能操作新 execution。
func TestLeak_OldTokenCannotOperateNewExecution(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")

	first, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	firstHash := execution.HashClaimToken(first.ClaimToken)

	if err := env.service.MarkRunning(ctx, first.TaskID, first.ExecutionID, firstHash); err != nil {
		t.Fatalf("mark first: %v", err)
	}
	if err := env.service.CompleteExecution(
		ctx, first.TaskID, first.ExecutionID, firstHash, "v1"); err != nil {
		t.Fatalf("complete first: %v", err)
	}
	if _, err := env.db.Exec(
		`UPDATE tasks SET status='pending' WHERE id='task-1'`); err != nil {
		t.Fatalf("reset: %v", err)
	}

	second, err := env.service.Claim(ctx, "agent-2", nil)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}

	// 旧 token 配新 execution：凭据不对 → ErrNotLeaseHolder
	err = env.service.MarkRunning(ctx, second.TaskID, second.ExecutionID, firstHash)
	if err == nil {
		t.Fatal("old token must not drive the new execution")
	}
	if !errors.Is(err, domain.ErrNotLeaseHolder) {
		t.Fatalf("expected ErrNotLeaseHolder, got %v", err)
	}

	// 旧 execution（已结束）配旧 token：凭据对 → 允许报 Ended
	err = env.service.MarkRunning(ctx, second.TaskID, first.ExecutionID, firstHash)
	if err == nil {
		t.Fatal("old execution must not be operated")
	}
	if !errors.Is(err, domain.ErrExecutionEnded) {
		t.Fatalf("expected ErrExecutionEnded for old execution with valid token, got %v", err)
	}
}

// 场景 6：跨任务 Complete / Fail / Release 全部拒绝。
func TestLeak_CrossTaskAllOperationsRejected(t *testing.T) {
	fixture := setupLeakEnv(t)
	ctx := context.Background()

	// 前置：让 task-a 与 task-b 都进入 running，状态机不会挡住跨任务操作
	if err := fixture.env.service.MarkRunning(
		ctx, fixture.activeTaskID, fixture.activeExecutionID, fixture.activeTokenHash); err != nil {
		t.Fatalf("mark A: %v", err)
	}
	if err := fixture.env.service.MarkRunning(
		ctx, fixture.otherTaskID, fixture.otherExecutionID, fixture.otherTokenHash); err != nil {
		t.Fatalf("mark B: %v", err)
	}

	operations := []struct {
		name string
		run  func() error
	}{
		{"Complete", func() error {
			return fixture.env.service.CompleteExecution(
				ctx, fixture.activeTaskID, fixture.otherExecutionID, fixture.otherTokenHash, "x")
		}},
		{"Fail", func() error {
			return fixture.env.service.FailExecution(
				ctx, fixture.activeTaskID, fixture.otherExecutionID, fixture.otherTokenHash, "c", "m")
		}},
		{"Release", func() error {
			return fixture.env.service.ReleaseExecution(
				ctx, fixture.activeTaskID, fixture.otherExecutionID, fixture.otherTokenHash, "r")
		}},
	}

	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			err := operation.run()
			if err == nil {
				t.Fatalf("cross-task %s must be rejected", operation.name)
			}
			if !errors.Is(err, domain.ErrExecutionMismatch) {
				t.Fatalf("expected ErrExecutionMismatch, got %v", err)
			}
		})
	}

	// 两个任务都不能被改动
	for _, taskID := range []string{fixture.activeTaskID, fixture.otherTaskID} {
		status, err := fixture.env.service.GetTaskStatus(ctx, taskID)
		if err != nil {
			t.Fatalf("GetTaskStatus(%s): %v", taskID, err)
		}
		if status != task.StatusRunning {
			t.Errorf("task %s should stay running, got %s", taskID, status)
		}
	}
}

// 补充：错误 token 探测时必须始终得到同一个错误，不因 execution 状态而变。
//
// 这防止「通过比较不同错误来区分 execution 是否存在/已结束」。
func TestLeak_WrongTokenErrorIsUniform(t *testing.T) {
	fixture := setupLeakEnv(t)
	ctx := context.Background()

	wrongHash := execution.HashClaimToken("ct_uniform_probe")

	cases := []struct {
		name        string
		taskID      string
		executionID string
	}{
		{"active execution of another task", fixture.activeTaskID, fixture.otherExecutionID},
		{"ended execution", fixture.endedTaskID, fixture.endedExecutionID},
		{"nonexistent execution", fixture.activeTaskID, "no-such-execution-id"},
	}

	var notLeaseHolderCount int
	for _, testCase := range cases {
		err := fixture.env.service.MarkRunning(ctx, testCase.taskID, testCase.executionID, wrongHash)
		if err == nil {
			t.Fatalf("%s: expected rejection", testCase.name)
		}

		// 不存在的 execution 允许报 NotFound（这是必要的，否则无法区分
		// 「id 打错了」与「凭据错了」；但不泄漏任何状态）。
		// 存在但凭据错的情况必须统一为 ErrNotLeaseHolder。
		if errors.Is(err, domain.ErrNotFound) {
			if testCase.name != "nonexistent execution" {
				t.Errorf("%s: unexpected ErrNotFound", testCase.name)
			}
			continue
		}

		if !errors.Is(err, domain.ErrNotLeaseHolder) {
			t.Errorf("%s: expected uniform ErrNotLeaseHolder, got %v", testCase.name, err)
			continue
		}
		notLeaseHolderCount++

		// 任何情况下都不得泄漏状态或归属
		if errors.Is(err, domain.ErrExecutionEnded) {
			t.Errorf("%s: LEAK status via wrong token", testCase.name)
		}
		if errors.Is(err, domain.ErrExecutionMismatch) {
			t.Errorf("%s: LEAK ownership via wrong token", testCase.name)
		}
		if errors.Is(err, domain.ErrLeaseExpired) {
			t.Errorf("%s: LEAK lease expiry via wrong token", testCase.name)
		}
	}

	if notLeaseHolderCount != 2 {
		t.Fatalf("expected 2 uniform ErrNotLeaseHolder results, got %d", notLeaseHolderCount)
	}
}
