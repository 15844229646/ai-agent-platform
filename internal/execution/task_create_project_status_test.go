package execution_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

func (env *testEnv) countTasks(t *testing.T, projectID string) int {
	t.Helper()
	var total int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM tasks WHERE project_id = ?`, projectID).Scan(&total); err != nil {
		t.Fatalf("count tasks for %s: %v", projectID, err)
	}
	return total
}

// archiveProjectInTransaction 用与 project.Service.Delete 相同的写入方式归档，
// 保证测试验证的是真实的 BEGIN IMMEDIATE 序列化行为。
func (env *testEnv) archiveProjectInTransaction(t *testing.T, projectID string) {
	t.Helper()
	ctx := context.Background()
	tx, err := database.WriteTx(ctx, env.db)
	if err != nil {
		t.Fatalf("begin archive transaction: %v", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`UPDATE projects SET status = 'archived' WHERE id = ?`, projectID); err != nil {
		t.Fatalf("archive project %s: %v", projectID, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit archive: %v", err)
	}
}

func TestCreateTaskRejectsInactiveProjects(t *testing.T) {
	cases := []string{"paused", "archived"}
	for _, status := range cases {
		t.Run(status, func(t *testing.T) {
			env := newTestEnv(t)
			if _, err := env.db.Exec(
				`UPDATE projects SET status = ? WHERE id = ?`, status, env.projectID); err != nil {
				t.Fatalf("set project status: %v", err)
			}

			_, err := env.service.CreateTask(context.Background(), execution.CreateTaskInput{
				ProjectID:   env.projectID,
				Title:       "t",
				Description: "d",
			})
			if !errors.Is(err, execution.ErrProjectNotActive) {
				t.Fatalf("CreateTask on %s project = %v, want ErrProjectNotActive", status, err)
			}
			if total := env.countTasks(t, env.projectID); total != 0 {
				t.Fatalf("tasks = %d, want 0（状态检查失败不得插入半截记录）", total)
			}
		})
	}
}

func TestCreateTaskResultAndInitialState(t *testing.T) {
	env := newTestEnv(t)

	created, err := env.service.CreateTask(context.Background(), execution.CreateTaskInput{
		ProjectID:   env.projectID,
		Title:       "  实现登录  ",
		Description: "登录页面与接口",
		Priority:    0,
		// 显式传 0：不能被当成「未提供」而改成默认 50
		PriorityProvided:    true,
		Model:               "provider/model",
		MaxAttempts:         2,
		MaxAttemptsProvided: true,
		ApprovalMode:        "interactive",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	if created.TaskID == "" || len(created.TaskID) != 36 {
		t.Errorf("task id = %q, want UUIDv7", created.TaskID)
	}
	if created.ProjectID != env.projectID {
		t.Errorf("project id = %q", created.ProjectID)
	}
	if created.Title != "实现登录" {
		t.Errorf("title = %q, want trimmed", created.Title)
	}
	if created.Status != task.StatusPending {
		t.Errorf("status = %q, want pending", created.Status)
	}
	if created.Priority != 0 || created.MaxAttempts != 2 {
		t.Errorf("priority/max_attempts = %d/%d, want 0/2",
			created.Priority, created.MaxAttempts)
	}
	if created.AttemptCount != 0 {
		t.Errorf("attempt_count = %d, want 0", created.AttemptCount)
	}
	if created.ApprovalMode != "interactive" || created.Model != "provider/model" {
		t.Errorf("approval/model = %q/%q", created.ApprovalMode, created.Model)
	}
	if created.CreatedAt == "" || created.UpdatedAt == "" {
		t.Error("timestamps must be present")
	}

	var status, approvalMode, model string
	var priority, attemptCount, maxAttempts int
	if err := env.db.QueryRow(`
		SELECT status, priority, attempt_count, max_attempts, approval_mode, model
		  FROM tasks WHERE id = ?`, created.TaskID).
		Scan(&status, &priority, &attemptCount, &maxAttempts, &approvalMode, &model); err != nil {
		t.Fatalf("read created task: %v", err)
	}
	if status != "pending" || priority != 0 || attemptCount != 0 || maxAttempts != 2 {
		t.Errorf("stored task = status=%s priority=%d attempts=%d/%d",
			status, priority, attemptCount, maxAttempts)
	}
	if env.executionCount(t, created.TaskID) != 0 {
		t.Error("creating a task must not create an execution")
	}
}

func TestCreateTaskRejectsExplicitInvalidMaxAttempts(t *testing.T) {
	env := newTestEnv(t)

	_, err := env.service.CreateTask(context.Background(), execution.CreateTaskInput{
		ProjectID:           env.projectID,
		Title:               "t",
		Description:         "d",
		MaxAttempts:         0,
		MaxAttemptsProvided: true,
	})
	if !errors.Is(err, execution.ErrInvalidTaskInput) {
		t.Fatalf("explicit max_attempts=0 = %v, want ErrInvalidTaskInput", err)
	}
	if total := env.countTasks(t, env.projectID); total != 0 {
		t.Errorf("tasks = %d, want 0", total)
	}
}

// 归档先提交：后续创建必须失败，且不留下任务。
func TestCreateTaskAfterArchiveCommitFails(t *testing.T) {
	env := newTestEnv(t)
	env.archiveProjectInTransaction(t, env.projectID)

	_, err := env.service.CreateTask(context.Background(), execution.CreateTaskInput{
		ProjectID:   env.projectID,
		Title:       "t",
		Description: "d",
	})
	if !errors.Is(err, execution.ErrProjectNotActive) {
		t.Fatalf("CreateTask after archive = %v, want ErrProjectNotActive", err)
	}
	if total := env.countTasks(t, env.projectID); total != 0 {
		t.Fatalf("tasks = %d, want 0", total)
	}
}

// TOCTOU 回归：归档事务已开始但尚未提交时，CreateTask 不能先读到 active 再插入。
//
// 做法：测试持有 IMMEDIATE 写锁并写入 archived（未提交），CreateTask 的
// 项目状态查询与插入都必须等待该锁。归档提交后 CreateTask 才能进入事务，
// 此时它必须看到 archived 并失败。
//
// 如果状态检查被放回事务外，这个窗口内会读到 active 并成功插入。
func TestCreateTaskSeesArchiveCommittedBeforeInsert(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	archiveTx, err := database.WriteTx(ctx, env.db)
	if err != nil {
		t.Fatalf("begin archive transaction: %v", err)
	}
	if _, err := archiveTx.ExecContext(ctx,
		`UPDATE projects SET status = 'archived' WHERE id = ?`, env.projectID); err != nil {
		archiveTx.Rollback()
		t.Fatalf("archive project in transaction: %v", err)
	}

	createResult := make(chan error, 1)
	go func() {
		_, createErr := env.service.CreateTask(ctx, execution.CreateTaskInput{
			ProjectID:   env.projectID,
			Title:       "t",
			Description: "d",
		})
		createResult <- createErr
	}()

	// 让 CreateTask 完成参数校验并阻塞在 BEGIN IMMEDIATE。
	time.Sleep(300 * time.Millisecond)

	if err := archiveTx.Commit(); err != nil {
		t.Fatalf("commit archive: %v", err)
	}

	createErr := <-createResult
	if !errors.Is(createErr, execution.ErrProjectNotActive) {
		t.Fatalf("CreateTask in archive window = %v, want ErrProjectNotActive", createErr)
	}
	if total := env.countTasks(t, env.projectID); total != 0 {
		t.Fatalf("tasks = %d, want 0（归档窗口内不得插入任务）", total)
	}
}

// 创建先提交：任务保留，但归档后不能再被领取。
func TestCreateTaskThenArchiveKeepsTaskButBlocksClaim(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	created, err := env.service.CreateTask(ctx, execution.CreateTaskInput{
		ProjectID:   env.projectID,
		Title:       "t",
		Description: "d",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	env.archiveProjectInTransaction(t, env.projectID)

	if total := env.countTasks(t, env.projectID); total != 1 {
		t.Fatalf("tasks = %d, want 1（创建先提交的任务必须保留）", total)
	}
	if status, err := env.service.GetTaskStatus(ctx, created.TaskID); err != nil ||
		status != task.StatusPending {
		t.Fatalf("task status = %v, err = %v; want pending", status, err)
	}
	if _, err := env.service.Claim(ctx, "agent-1", nil); !errors.Is(err, domain.ErrNoTaskAvailable) {
		t.Fatalf("Claim after archive = %v, want ErrNoTaskAvailable", err)
	}
}

func TestConcurrentCreateTasksAllSucceed(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const goroutines = 8
	var waitGroup sync.WaitGroup
	createErrors := make([]error, goroutines)
	taskIDs := make([]string, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			created, err := env.service.CreateTask(ctx, execution.CreateTaskInput{
				ProjectID:   env.projectID,
				Title:       fmt.Sprintf("task-%d", slot),
				Description: "d",
			})
			if err == nil {
				taskIDs[slot] = created.TaskID
			}
			createErrors[slot] = err
		}(index)
	}
	waitGroup.Wait()

	seen := make(map[string]bool, goroutines)
	for index, err := range createErrors {
		if err != nil {
			t.Fatalf("concurrent create %d failed: %v", index, err)
		}
		if seen[taskIDs[index]] {
			t.Fatalf("duplicate task id %q", taskIDs[index])
		}
		seen[taskIDs[index]] = true
	}
	if total := env.countTasks(t, env.projectID); total != goroutines {
		t.Fatalf("tasks = %d, want %d", total, goroutines)
	}
}

// 并发「创建 vs 归档」：每个项目最多保留一个任务，终态必须是 archived；
// 创建成功则任务保留，创建失败则不得有任务。
func TestConcurrentCreateAndArchiveConverges(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for iteration := 0; iteration < 10; iteration++ {
		projectID := fmt.Sprintf("project-concurrent-%d", iteration)
		if err := env.service.CreateProject(ctx, projectID, projectID,
			"F:/"+projectID, "f:/"+projectID); err != nil {
			t.Fatalf("create project %s: %v", projectID, err)
		}

		var waitGroup sync.WaitGroup
		var createErr, archiveErr error
		waitGroup.Add(2)
		go func() {
			defer waitGroup.Done()
			_, createErr = env.service.CreateTask(ctx, execution.CreateTaskInput{
				ProjectID:   projectID,
				Title:       "t",
				Description: "d",
			})
		}()
		go func() {
			defer waitGroup.Done()
			archiveErr = env.archiveProject(ctx, projectID)
		}()
		waitGroup.Wait()

		if archiveErr != nil {
			t.Fatalf("iteration %d archive: %v", iteration, archiveErr)
		}

		var status string
		if err := env.db.QueryRow(
			`SELECT status FROM projects WHERE id = ?`, projectID).Scan(&status); err != nil {
			t.Fatalf("iteration %d reload project: %v", iteration, err)
		}
		if status != "archived" {
			t.Fatalf("iteration %d project status = %q, want archived", iteration, status)
		}

		taskTotal := env.countTasks(t, projectID)
		switch {
		case createErr == nil:
			if taskTotal != 1 {
				t.Fatalf("iteration %d create succeeded but tasks = %d", iteration, taskTotal)
			}
		case errors.Is(createErr, execution.ErrProjectNotActive):
			if taskTotal != 0 {
				t.Fatalf("iteration %d create rejected but tasks = %d", iteration, taskTotal)
			}
		default:
			t.Fatalf("iteration %d create error = %v", iteration, createErr)
		}
	}
}

// archiveProject 在一个 IMMEDIATE 事务内归档，模拟 project.Service.Delete 的锁语义。
func (env *testEnv) archiveProject(ctx context.Context, projectID string) error {
	tx, err := database.WriteTx(ctx, env.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`UPDATE projects SET status = 'archived' WHERE id = ? AND status <> 'archived'`, projectID); err != nil {
		return err
	}
	return tx.Commit()
}
