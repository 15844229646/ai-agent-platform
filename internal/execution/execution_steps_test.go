package execution_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

func (env *testEnv) insertStep(
	t *testing.T, taskID, executionID string,
	stepIndex int, stepName, status, result string,
) {
	t.Helper()
	stamp := domain.FormatTime(time.Now().UTC())
	_, err := env.db.Exec(`
		INSERT INTO task_steps
			(id, task_id, execution_id, step_index, step_name, status, result,
			 started_at, finished_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		fmt.Sprintf("step-%s-%d", executionID, stepIndex),
		taskID, executionID, stepIndex, stepName, status, result, stamp, stamp)
	if err != nil {
		t.Fatalf("insert step %d: %v", stepIndex, err)
	}
}

func TestListExecutionSteps(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "steps-task")

	// 故意乱序插入，验证按 step_index ASC 排序
	env.insertStep(t, taskID, executionID, 2, "run tests", "failed", "1 failing")
	env.insertStep(t, taskID, executionID, 1, "read files", "completed", "12 files")

	result, err := env.service.ListExecutionSteps(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("ListExecutionSteps: %v", err)
	}
	if result.Total != 3 || len(result.Items) != 3 {
		t.Fatalf("total = %d, items = %d, want 3", result.Total, len(result.Items))
	}
	for index, item := range result.Items {
		if item.StepIndex != index {
			t.Errorf("item[%d].step_index = %d", index, item.StepIndex)
		}
		if item.ExecutionID != executionID {
			t.Errorf("item[%d].execution_id = %q", index, item.ExecutionID)
		}
	}
	// Claim 写入的第 0 步
	if result.Items[0].StepName != "claimed" || result.Items[0].Status != "completed" {
		t.Errorf("step 0 = %+v, want claimed/completed", result.Items[0])
	}
	if result.Items[1].StepName != "read files" || result.Items[2].Result != "1 failing" {
		t.Errorf("unexpected steps: %+v", result.Items)
	}

	// 分页：total 不随 limit/offset 变化
	page, err := env.service.ListExecutionSteps(
		ctx, env.projectID, taskID, executionID, 2, 1)
	if err != nil {
		t.Fatalf("paged list: %v", err)
	}
	if len(page.Items) != 2 || page.Total != 3 {
		t.Fatalf("page = %+v", page)
	}
	if page.Items[0].StepIndex != 1 || page.Items[1].StepIndex != 2 {
		t.Errorf("paged order: %d, %d", page.Items[0].StepIndex, page.Items[1].StepIndex)
	}
}

func TestListExecutionStepsEmpty(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "empty-steps")

	// Claim 会写第 0 步；删掉以构造空集合
	if _, err := env.db.Exec(
		`DELETE FROM task_steps WHERE execution_id = ?`, executionID); err != nil {
		t.Fatalf("clear steps: %v", err)
	}

	result, err := env.service.ListExecutionSteps(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("ListExecutionSteps: %v", err)
	}
	if result.Total != 0 || len(result.Items) != 0 {
		t.Fatalf("empty result = %+v", result)
	}
}

func TestListExecutionStepsOwnershipIsolation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "first-task")
	env.insertStep(t, taskID, executionID, 1, "first-execution-step", "completed", "")

	if err := env.service.CreateProject(ctx, "other-project", "other",
		"F:/other", "f:/other"); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	otherTaskID, otherExecutionID := env.newClaimedExecution(
		t, "other-project", "agent-2", "other-task")
	env.insertStep(t, otherTaskID, otherExecutionID, 1, "other-execution-step", "completed", "")

	// 项目不存在
	if _, err := env.service.ListExecutionSteps(
		ctx, "missing-project", taskID, executionID, 0, 0); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing project = %v, want domain.ErrNotFound", err)
	}

	// 任务不存在
	if _, err := env.service.ListExecutionSteps(
		ctx, env.projectID, "missing-task", executionID, 0, 0); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("missing task = %v, want ErrTaskNotFound", err)
	}

	// 任务属于其他项目
	if _, err := env.service.ListExecutionSteps(
		ctx, env.projectID, otherTaskID, executionID, 0, 0); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("cross-project task = %v, want ErrTaskNotFound", err)
	}

	// execution 不存在
	if _, err := env.service.ListExecutionSteps(
		ctx, env.projectID, taskID, "missing-execution", 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("missing execution = %v, want ErrExecutionNotFound", err)
	}

	// execution 属于其他任务
	if _, err := env.service.ListExecutionSteps(
		ctx, env.projectID, taskID, otherExecutionID, 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("cross-task execution = %v, want ErrExecutionNotFound", err)
	}

	// 完全跨项目组合：project2 + task2 + execution1
	if _, err := env.service.ListExecutionSteps(
		ctx, "other-project", otherTaskID, executionID, 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("cross-project execution = %v, want ErrExecutionNotFound", err)
	}

	// 不同 execution 之间隔离
	first, err := env.service.ListExecutionSteps(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("list first execution: %v", err)
	}
	for _, item := range first.Items {
		if item.StepName == "other-execution-step" {
			t.Fatalf("leaked step from another execution: %+v", item)
		}
	}
}

func TestListExecutionStepsPaginationBounds(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "page-task")
	for index := 1; index <= 4; index++ {
		env.insertStep(t, taskID, executionID, index, fmt.Sprintf("step-%d", index), "completed", "")
	}

	// limit <= 0 由仓储归一为默认值
	defaulted, err := env.service.ListExecutionSteps(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("limit=0: %v", err)
	}
	if len(defaulted.Items) != 5 {
		t.Errorf("limit=0 returned %d items, want 5", len(defaulted.Items))
	}

	negativeLimit, err := env.service.ListExecutionSteps(
		ctx, env.projectID, taskID, executionID, -1, 0)
	if err != nil {
		t.Fatalf("limit=-1: %v", err)
	}
	if len(negativeLimit.Items) != 5 {
		t.Errorf("limit=-1 returned %d items", len(negativeLimit.Items))
	}

	// 超过上限按 500 处理（数据不足 500，只验证不报错）
	oversized, err := env.service.ListExecutionSteps(
		ctx, env.projectID, taskID, executionID, 9999, 0)
	if err != nil {
		t.Fatalf("limit=9999: %v", err)
	}
	if len(oversized.Items) != 5 {
		t.Errorf("limit=9999 returned %d items", len(oversized.Items))
	}

	// offset 负数归一为 0
	negativeOffset, err := env.service.ListExecutionSteps(
		ctx, env.projectID, taskID, executionID, 10, -5)
	if err != nil {
		t.Fatalf("offset=-5: %v", err)
	}
	if len(negativeOffset.Items) != 5 {
		t.Errorf("offset=-5 returned %d items", len(negativeOffset.Items))
	}

	pastEnd, err := env.service.ListExecutionSteps(
		ctx, env.projectID, taskID, executionID, 10, 99)
	if err != nil {
		t.Fatalf("offset past end: %v", err)
	}
	if len(pastEnd.Items) != 0 || pastEnd.Total != 5 {
		t.Errorf("offset past end = %+v", pastEnd)
	}
}

// 只读：查询不改变 steps 行数或内容。
func TestListExecutionStepsIsReadOnly(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "readonly-steps")

	snapshot := func() string {
		var value string
		if err := env.db.QueryRow(`
			SELECT COUNT(*) || '|' || COALESCE(MAX(step_index), -1) || '|' || COALESCE(MAX(result), '')
			  FROM task_steps WHERE execution_id = ?`, executionID).Scan(&value); err != nil {
			t.Fatalf("read steps snapshot: %v", err)
		}
		return value
	}

	before := snapshot()
	for index := 0; index < 3; index++ {
		if _, err := env.service.ListExecutionSteps(
			ctx, env.projectID, taskID, executionID, 10, 0); err != nil {
			t.Fatalf("list %d: %v", index, err)
		}
	}
	if after := snapshot(); after != before {
		t.Errorf("steps changed: before=%q after=%q", before, after)
	}
}

func TestListExecutionStepsConcurrent(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "concurrent-steps")

	const goroutines = 8
	var waitGroup sync.WaitGroup
	queryErrors := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			_, queryErrors[slot] = env.service.ListExecutionSteps(
				ctx, env.projectID, taskID, executionID, 50, 0)
		}(index)
	}
	waitGroup.Wait()

	for index, err := range queryErrors {
		if err != nil {
			t.Fatalf("concurrent list %d: %v", index, err)
		}
	}
}
