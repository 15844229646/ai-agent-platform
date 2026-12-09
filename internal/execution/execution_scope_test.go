package execution_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

// newClaimedExecution 创建任务并领取，返回任务与 execution ID。
func (env *testEnv) newClaimedExecution(
	t *testing.T, projectID, agentID, title string,
) (taskID, executionID string) {
	t.Helper()
	created := env.createTaskForProject(t, projectID, title)
	claim, err := env.service.Claim(context.Background(), agentID, nil)
	if err != nil {
		t.Fatalf("claim task %s: %v", title, err)
	}
	if claim.TaskID != created.TaskID {
		t.Fatalf("claimed %s, want %s", claim.TaskID, created.TaskID)
	}
	return created.TaskID, claim.ExecutionID
}

func TestVerifyExecutionScopeSucceeds(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "scope-task")

	scope, err := env.service.VerifyExecutionScope(ctx, env.projectID, taskID, executionID)
	if err != nil {
		t.Fatalf("VerifyExecutionScope: %v", err)
	}
	if scope.ProjectID != env.projectID || scope.TaskID != taskID ||
		scope.ExecutionID != executionID {
		t.Errorf("unexpected scope: %+v", scope)
	}
}

func TestVerifyExecutionScopeProjectAndTaskErrors(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "scope-task")

	// 项目不存在
	if _, err := env.service.VerifyExecutionScope(
		ctx, "missing-project", taskID, executionID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing project = %v, want domain.ErrNotFound", err)
	}

	// 任务不存在
	if _, err := env.service.VerifyExecutionScope(
		ctx, env.projectID, "missing-task", executionID); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("missing task = %v, want ErrTaskNotFound", err)
	}

	// 任务属于其他项目：第二层就应失败，且不进入 execution 检查
	if err := env.service.CreateProject(ctx, "other-project", "other",
		"F:/other", "f:/other"); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	otherTask := env.createTaskForProject(t, "other-project", "other-task")
	if _, err := env.service.VerifyExecutionScope(
		ctx, env.projectID, otherTask.TaskID, executionID); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("cross-project task = %v, want ErrTaskNotFound", err)
	}
}

func TestVerifyExecutionScopeExecutionErrors(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "first-task")

	if _, err := env.service.VerifyExecutionScope(
		ctx, env.projectID, taskID, "missing-execution"); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("missing execution = %v, want ErrExecutionNotFound", err)
	}

	// 另一个项目下的任务与 execution：project/task 校验通过，execution 不匹配
	if err := env.service.CreateProject(ctx, "other-project", "other",
		"F:/other", "f:/other"); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	otherTaskID, otherExecutionID := env.newClaimedExecution(
		t, "other-project", "agent-2", "other-task")

	if _, err := env.service.VerifyExecutionScope(
		ctx, "other-project", otherTaskID, executionID); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("foreign execution = %v, want ErrExecutionNotFound", err)
	}

	// 使用真实存在但归属错误的四元组
	if _, err := env.service.VerifyExecutionScope(
		ctx, env.projectID, taskID, otherExecutionID); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("cross-task execution = %v, want ErrExecutionNotFound", err)
	}
}

// Tx 级方法必须能在同一个只读事务里继续读取资源。
func TestVerifyExecutionScopeTxSharesTransaction(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "tx-task")

	tx, err := database.ReadTx(ctx, env.db)
	if err != nil {
		t.Fatalf("begin read transaction: %v", err)
	}
	defer tx.Rollback()

	scope, err := env.service.VerifyExecutionScopeTx(
		ctx, tx, env.projectID, taskID, executionID)
	if err != nil {
		t.Fatalf("VerifyExecutionScopeTx: %v", err)
	}
	if scope.ExecutionID != executionID {
		t.Errorf("scope = %+v", scope)
	}

	// 同一个 tx 内继续查询，证明校验与资源读取可以共享快照
	var status string
	if err := tx.QueryRowContext(ctx,
		`SELECT status FROM task_executions WHERE id = ?`, executionID).Scan(&status); err != nil {
		t.Fatalf("read execution in same tx: %v", err)
	}
	if status != "active" {
		t.Errorf("execution status = %q, want active", status)
	}

	// nil tx 必须显式报错，而不是偷偷退回连接池
	if _, err := env.service.VerifyExecutionScopeTx(
		ctx, nil, env.projectID, taskID, executionID); err == nil {
		t.Fatal("nil transaction must be rejected")
	}
}

// 归属校验是只读的：不改变任务/执行轮次的任何字段。
func TestVerifyExecutionScopeIsReadOnly(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "readonly-task")

	snapshot := func() string {
		var taskSnapshot, executionSnapshot string
		if err := env.db.QueryRow(
			`SELECT status || '|' || updated_at || '|' || attempt_count
			   FROM tasks WHERE id = ?`, taskID).Scan(&taskSnapshot); err != nil {
			t.Fatalf("read task snapshot: %v", err)
		}
		if err := env.db.QueryRow(
			`SELECT status || '|' || updated_at || '|' || lease_expires_at
			   FROM task_executions WHERE id = ?`, executionID).Scan(&executionSnapshot); err != nil {
			t.Fatalf("read execution snapshot: %v", err)
		}
		return taskSnapshot + "//" + executionSnapshot
	}

	before := snapshot()
	for index := 0; index < 3; index++ {
		if _, err := env.service.VerifyExecutionScope(
			ctx, env.projectID, taskID, executionID); err != nil {
			t.Fatalf("verify %d: %v", index, err)
		}
	}
	if after := snapshot(); after != before {
		t.Errorf("verification modified data:\n before=%q\n after =%q", before, after)
	}
}

func TestVerifyExecutionScopeConcurrent(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "concurrent-scope")

	const goroutines = 8
	var waitGroup sync.WaitGroup
	verificationErrors := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			_, verificationErrors[slot] = env.service.VerifyExecutionScope(
				ctx, env.projectID, taskID, executionID)
		}(index)
	}
	waitGroup.Wait()

	for index, err := range verificationErrors {
		if err != nil {
			t.Fatalf("concurrent verify %d: %v", index, err)
		}
	}
}
