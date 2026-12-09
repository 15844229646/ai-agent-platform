package execution_test

import (
	"context"
	"errors"
	"testing"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

func TestCreateTaskSucceeds(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	result, err := env.service.CreateTask(ctx, execution.CreateTaskInput{
		ProjectID:   env.projectID,
		Title:       "实现项目 CRUD",
		Description: "## 目标\n实现基本增删改查",
		Priority:    60,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if result.TaskID == "" {
		t.Fatal("expected a task id")
	}
	if result.Status != task.StatusPending {
		t.Fatalf("expected pending, got %s", result.Status)
	}

	status, err := env.service.GetTaskStatus(ctx, result.TaskID)
	if err != nil {
		t.Fatalf("GetTaskStatus: %v", err)
	}
	if status != task.StatusPending {
		t.Fatalf("expected pending, got %s", status)
	}

	// 创建时 attempt_count 必须为 0，且不产生 execution
	if count := env.attemptCount(t, result.TaskID); count != 0 {
		t.Fatalf("expected attempt_count 0 on create, got %d", count)
	}
	if count := env.executionCount(t, result.TaskID); count != 0 {
		t.Fatalf("expected no execution on create, got %d", count)
	}
}

func TestCreateTaskDefaults(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	result, err := env.service.CreateTask(ctx, execution.CreateTaskInput{
		ProjectID:   env.projectID,
		Title:       "默认值测试",
		Description: "desc",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	var priority, maxAttempts int
	var approvalMode, model string
	if err := env.db.QueryRow(`
		SELECT priority, max_attempts, approval_mode, model
		  FROM tasks WHERE id = ?`, result.TaskID,
	).Scan(&priority, &maxAttempts, &approvalMode, &model); err != nil {
		t.Fatalf("read task defaults: %v", err)
	}

	if priority != 50 {
		t.Errorf("expected default priority 50, got %d", priority)
	}
	if maxAttempts != 3 {
		t.Errorf("expected default max_attempts 3, got %d", maxAttempts)
	}
	if approvalMode != "pre_authorize" {
		t.Errorf("expected default approval_mode pre_authorize, got %q", approvalMode)
	}
	if model != "" {
		t.Errorf("expected empty model, got %q", model)
	}
}

func TestCreateTaskValidation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	cases := []struct {
		name  string
		input execution.CreateTaskInput
	}{
		{"empty title", execution.CreateTaskInput{
			ProjectID: env.projectID, Title: "  ", Description: "d"}},
		{"empty description", execution.CreateTaskInput{
			ProjectID: env.projectID, Title: "t", Description: "  "}},
		{"missing project", execution.CreateTaskInput{
			ProjectID: "", Title: "t", Description: "d"}},
		{"priority too high", execution.CreateTaskInput{
			ProjectID: env.projectID, Title: "t", Description: "d", Priority: 200}},
		{"priority negative", execution.CreateTaskInput{
			ProjectID: env.projectID, Title: "t", Description: "d", Priority: -1}},
		{"max attempts zero", execution.CreateTaskInput{
			ProjectID: env.projectID, Title: "t", Description: "d", MaxAttempts: -5}},
		{"max attempts too high", execution.CreateTaskInput{
			ProjectID: env.projectID, Title: "t", Description: "d", MaxAttempts: 99}},
		{"bad approval mode", execution.CreateTaskInput{
			ProjectID: env.projectID, Title: "t", Description: "d", ApprovalMode: "whatever"}},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := env.service.CreateTask(ctx, testCase.input)
			if err == nil {
				t.Fatalf("expected validation error for %s", testCase.name)
			}
		})
	}
}

func TestCreateTaskRejectsUnknownProject(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	_, err := env.service.CreateTask(ctx, execution.CreateTaskInput{
		ProjectID:   "no-such-project",
		Title:       "t",
		Description: "d",
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestCreateTaskRejectsArchivedProject(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	if _, err := env.db.Exec(
		`UPDATE projects SET status='archived' WHERE id = ?`, env.projectID); err != nil {
		t.Fatalf("archive project: %v", err)
	}

	_, err := env.service.CreateTask(ctx, execution.CreateTaskInput{
		ProjectID:   env.projectID,
		Title:       "t",
		Description: "d",
	})
	if !errors.Is(err, execution.ErrProjectNotActive) {
		t.Fatalf("expected ErrProjectNotActive for archived project, got %v", err)
	}
}

// 端到端：CreateTask → Claim → MarkRunning → Complete → Review
func TestCreateThenClaimFullFlow(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	created, err := env.service.CreateTask(ctx, execution.CreateTaskInput{
		ProjectID:   env.projectID,
		Title:       "端到端",
		Description: "完整流程",
		Priority:    70,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if claim.TaskID != created.TaskID {
		t.Fatalf("expected claimed task %s, got %s", created.TaskID, claim.TaskID)
	}

	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	if err := env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, tokenHash); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}
	if err := env.service.CompleteExecution(
		ctx, claim.TaskID, claim.ExecutionID, tokenHash, "已完成",
	); err != nil {
		t.Fatalf("CompleteExecution: %v", err)
	}

	status, err := env.service.GetTaskStatus(ctx, created.TaskID)
	if err != nil {
		t.Fatalf("GetTaskStatus: %v", err)
	}
	if status != task.StatusReview {
		t.Fatalf("expected review, got %s", status)
	}
}
