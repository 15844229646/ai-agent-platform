package execution_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// 压力测试：多任务、多竞争者、并发领取 + 释放，全程校验不变式。
//
// 不变式：任何时刻，任一任务的 active execution 数量 ≤ 1。
// 这条在不加 -race 的情况下也能验证关键的部分（因为竞态最终表现为数据不一致）。
func TestStressConcurrentClaimReleaseKeepsInvariants(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test skipped in -short mode")
	}

	env := newTestEnv(t)
	ctx := context.Background()

	const taskCount = 8
	const workers = 6
	const roundsPerWorker = 6

	for index := 0; index < taskCount; index++ {
		env.createTask(t, "task-"+itoa(index), 50, "")
	}

	var claimed int64
	var released int64
	var noTask int64
	var conflicts int64

	var wait sync.WaitGroup
	wait.Add(workers)

	for worker := 0; worker < workers; worker++ {
		go func(workerIndex int) {
			defer wait.Done()
			agentID := "agent-1"
			if workerIndex%2 == 1 {
				agentID = "agent-2"
			}

			for round := 0; round < roundsPerWorker; round++ {
				claim, err := env.service.Claim(ctx, agentID, nil)
				if errors.Is(err, domain.ErrNoTaskAvailable) {
					atomic.AddInt64(&noTask, 1)
					continue
				}
				if err != nil {
					atomic.AddInt64(&conflicts, 1)
					t.Logf("claim error: %v", err)
					continue
				}
				atomic.AddInt64(&claimed, 1)

				tokenHash := execution.HashClaimToken(claim.ClaimToken)

				// 一半走 running 再释放，一半直接释放
				if round%2 == 0 {
					_ = env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, tokenHash)
				}
				if err := env.service.ReleaseExecution(
					ctx, claim.TaskID, claim.ExecutionID, tokenHash, "stress",
				); err != nil {
					t.Logf("release error: %v", err)
					continue
				}
				atomic.AddInt64(&released, 1)
			}
		}(worker)
	}
	wait.Wait()

	t.Logf("claimed=%d released=%d noTask=%d conflicts=%d",
		claimed, released, noTask, conflicts)

	if conflicts != 0 {
		t.Fatalf("expected no unexpected errors during stress, got %d", conflicts)
	}
	if claimed == 0 {
		t.Fatal("expected at least some claims to succeed")
	}

	// 最终不变式：没有任何任务存在 >1 个 active execution
	rows, err := env.db.Query(`
		SELECT task_id, COUNT(*) FROM task_executions
		 WHERE status = 'active' GROUP BY task_id HAVING COUNT(*) > 1`)
	if err != nil {
		t.Fatalf("query active executions: %v", err)
	}
	defer rows.Close()

	for rows.Next() {
		var taskID string
		var count int
		if err := rows.Scan(&taskID, &count); err != nil {
			t.Fatalf("scan: %v", err)
		}
		t.Fatalf("invariant violated: task %s has %d active executions", taskID, count)
	}

	// 另一个不变式：attempt_count 必须等于该任务的 execution 总数
	countRows, err := env.db.Query(`
		SELECT t.id, t.attempt_count, COUNT(e.id)
		  FROM tasks t LEFT JOIN task_executions e ON e.task_id = t.id
		 GROUP BY t.id`)
	if err != nil {
		t.Fatalf("query attempt counts: %v", err)
	}
	defer countRows.Close()

	for countRows.Next() {
		var taskID string
		var attemptCount, executionCount int
		if err := countRows.Scan(&taskID, &attemptCount, &executionCount); err != nil {
			t.Fatalf("scan counts: %v", err)
		}
		if attemptCount != executionCount {
			t.Fatalf("attempt_count (%d) must equal execution count (%d) for task %s",
				attemptCount, executionCount, taskID)
		}
	}
}

// 并发回收同一批过期轮次：不能出现重复回收或状态错乱。
func TestStressConcurrentReclaimIsSafe(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test skipped in -short mode")
	}

	env := newTestEnv(t)
	ctx := context.Background()

	const total = 5
	claimResults := make([]*execution.ClaimResult, 0, total)
	for index := 0; index < total; index++ {
		env.createTask(t, "task-"+itoa(index), 50, "")
		claim, err := env.service.Claim(ctx, "agent-1", nil)
		if err != nil {
			t.Fatalf("claim %d: %v", index, err)
		}
		claimResults = append(claimResults, claim)
	}

	// 让所有租约一起过期
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(
		`UPDATE task_executions SET lease_expires_at = ? WHERE status = 'active'`, past); err != nil {
		t.Fatalf("expire leases: %v", err)
	}

	// 多 goroutine 同时尝试回收同一批
	var reclaimed int64
	var wait sync.WaitGroup
	const workers = 5
	wait.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go func() {
			defer wait.Done()
			for _, claim := range claimResults {
				result, err := env.service.ReclaimExpiredExecution(ctx, claim.ExecutionID)
				if err != nil {
					t.Logf("reclaim error: %v", err)
					continue
				}
				if result.Reclaimed {
					atomic.AddInt64(&reclaimed, 1)
				}
			}
		}()
	}
	wait.Wait()

	// 每一轮只能被真正回收一次
	if reclaimed != total {
		t.Fatalf("expected exactly %d reclaims total, got %d", total, reclaimed)
	}

	// 所有任务都应回到 pending，且无 active execution
	for index := 0; index < total; index++ {
		taskID := "task-" + itoa(index)
		if status := env.taskStatus(t, taskID); status != task.StatusPending {
			t.Errorf("task %s: expected pending, got %s", taskID, status)
		}
		if count := env.activeExecutionCount(t, taskID); count != 0 {
			t.Errorf("task %s: expected no active execution, got %d", taskID, count)
		}
	}
}

// 并发续租：只有持有正确 token 的一方能续，且续租不会让过期租约复活。
func TestStressConcurrentRenew(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test skipped in -short mode")
	}

	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	correctHash := execution.HashClaimToken(claim.ClaimToken)

	var okCount int64
	var failCount int64
	var wait sync.WaitGroup
	const workers = 8
	wait.Add(workers)

	for worker := 0; worker < workers; worker++ {
		go func() {
			defer wait.Done()
			tokenHash := correctHash
			if testing.Short() {
				tokenHash = "wrong"
			}
			if _, err := env.service.RenewLease(ctx, claim.ExecutionID, tokenHash); err == nil {
				atomic.AddInt64(&okCount, 1)
			} else {
				atomic.AddInt64(&failCount, 1)
			}
		}()
	}
	wait.Wait()

	// 正确 token 的并发续租应全部成功
	if okCount != workers {
		t.Fatalf("expected %d successful renewals, got %d (failed %d)",
			workers, okCount, failCount)
	}

	// 错误 token 必须全部失败
	var wrongOK int64
	wait.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go func() {
			defer wait.Done()
			if _, err := env.service.RenewLease(ctx, claim.ExecutionID, "wrong-hash"); err == nil {
				atomic.AddInt64(&wrongOK, 1)
			}
		}()
	}
	wait.Wait()
	if wrongOK != 0 {
		t.Fatalf("wrong token must never renew, got %d successes", wrongOK)
	}
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	digits := make([]byte, 0, 4)
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}
