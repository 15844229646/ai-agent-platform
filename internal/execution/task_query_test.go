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
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

func (env *testEnv) createTaskForProject(
	t *testing.T, projectID, title string,
) *execution.CreateTaskResult {
	t.Helper()
	created, err := env.service.CreateTask(context.Background(), execution.CreateTaskInput{
		ProjectID:   projectID,
		Title:       title,
		Description: "desc",
	})
	if err != nil {
		t.Fatalf("create task %s: %v", title, err)
	}
	return created
}

func TestListTasksByProject(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	first := env.createTaskForProject(t, env.projectID, "first")
	second := env.createTaskForProject(t, env.projectID, "second")
	third := env.createTaskForProject(t, env.projectID, "third")

	// 另一个项目的任务不能出现在列表里
	if err := env.service.CreateProject(ctx, "other-project", "other",
		"F:/other", "f:/other"); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	env.createTaskForProject(t, "other-project", "foreign")

	// 显式拉开 created_at，验证排序而不是依赖同一毫秒内的 id 次序
	firstStamp := domain.FormatTime(time.Now().UTC())
	thirdStamp := domain.FormatTime(time.Now().UTC().Add(time.Hour))
	secondStamp := domain.FormatTime(time.Now().UTC().Add(2 * time.Hour))
	for taskID, stamp := range map[string]string{
		first.TaskID:  firstStamp,
		second.TaskID: secondStamp,
		third.TaskID:  thirdStamp,
	} {
		if _, err := env.db.Exec(
			`UPDATE tasks SET created_at = ? WHERE id = ?`, stamp, taskID); err != nil {
			t.Fatalf("set created_at: %v", err)
		}
	}

	result, err := env.service.ListTasks(ctx, env.projectID, "", 0, 0)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if result.Total != 3 || len(result.Items) != 3 {
		t.Fatalf("total = %d, items = %d, want 3", result.Total, len(result.Items))
	}
	if result.Items[0].ID != second.TaskID {
		t.Errorf("first item = %q, want %q (created_at DESC)", result.Items[0].ID, second.TaskID)
	}
	for _, item := range result.Items {
		if item.ProjectID != env.projectID {
			t.Errorf("cross-project leak: %q", item.ID)
		}
	}
	// id DESC 作为第二排序键：third 比 first 晚创建
	if result.Items[1].ID != third.TaskID || result.Items[2].ID != first.TaskID {
		t.Errorf("unexpected order: %q, %q", result.Items[1].ID, result.Items[2].ID)
	}

	// 查询必须不改数据
	before := env.taskSnapshot(t, first.TaskID)
	if _, err := env.service.ListTasks(ctx, env.projectID, "", 50, 0); err != nil {
		t.Fatalf("second list: %v", err)
	}
	if after := env.taskSnapshot(t, first.TaskID); after != before {
		t.Errorf("list modified task data: before=%q after=%q", before, after)
	}
}

func (env *testEnv) taskSnapshot(t *testing.T, taskID string) string {
	t.Helper()
	var snapshot string
	if err := env.db.QueryRow(`
		SELECT status || '|' || updated_at || '|' || attempt_count
		  FROM tasks WHERE id = ?`, taskID).Scan(&snapshot); err != nil {
		t.Fatalf("read task snapshot: %v", err)
	}
	return snapshot
}

func TestListTasksStatusFilterAndEmptyProject(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	pending := env.createTaskForProject(t, env.projectID, "pending-task")
	completed := env.createTaskForProject(t, env.projectID, "completed-task")
	if _, err := env.db.Exec(
		`UPDATE tasks SET status = 'completed' WHERE id = ?`, completed.TaskID); err != nil {
		t.Fatalf("mark completed: %v", err)
	}

	pendingList, err := env.service.ListTasks(ctx, env.projectID, task.StatusPending, 50, 0)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if pendingList.Total != 1 || len(pendingList.Items) != 1 ||
		pendingList.Items[0].ID != pending.TaskID {
		t.Errorf("pending filter = %+v", pendingList)
	}

	completedList, err := env.service.ListTasks(ctx, env.projectID, task.StatusCompleted, 50, 0)
	if err != nil {
		t.Fatalf("list completed: %v", err)
	}
	if completedList.Total != 1 || completedList.Items[0].ID != completed.TaskID {
		t.Errorf("completed filter = %+v", completedList)
	}

	all, err := env.service.ListTasks(ctx, env.projectID, "", 50, 0)
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if all.Total != 2 {
		t.Errorf("all total = %d, want 2", all.Total)
	}

	if _, err := env.service.ListTasks(ctx, env.projectID, task.Status("deleted"), 50, 0); !errors.Is(err, execution.ErrInvalidTaskInput) {
		t.Fatalf("invalid status = %v, want ErrInvalidTaskInput", err)
	}

	// 空项目
	if err := env.service.CreateProject(ctx, "empty-project", "empty",
		"F:/empty", "f:/empty"); err != nil {
		t.Fatalf("create empty project: %v", err)
	}
	empty, err := env.service.ListTasks(ctx, "empty-project", "", 50, 0)
	if err != nil {
		t.Fatalf("list empty project: %v", err)
	}
	if empty.Total != 0 || len(empty.Items) != 0 {
		t.Errorf("empty project list = %+v", empty)
	}

	// 不存在的项目
	if _, err := env.service.ListTasks(ctx, "missing-project", "", 50, 0); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing project = %v, want ErrNotFound", err)
	}
}

func TestListTasksPaginationBounds(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	for index := 0; index < 5; index++ {
		env.createTaskForProject(t, env.projectID, fmt.Sprintf("task-%d", index))
	}

	firstPage, err := env.service.ListTasks(ctx, env.projectID, "", 2, 0)
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(firstPage.Items) != 2 || firstPage.Total != 5 {
		t.Errorf("first page = %+v", firstPage)
	}

	secondPage, err := env.service.ListTasks(ctx, env.projectID, "", 2, 2)
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if len(secondPage.Items) != 2 || secondPage.Items[0].ID == firstPage.Items[0].ID {
		t.Errorf("second page = %+v", secondPage)
	}

	// limit 非法值在仓储层归一到默认/上限，offset 负数归零
	negativeLimit, err := env.service.ListTasks(ctx, env.projectID, "", -1, -5)
	if err != nil {
		t.Fatalf("negative bounds: %v", err)
	}
	if len(negativeLimit.Items) != 5 {
		t.Errorf("negative bounds returned %d items, want 5", len(negativeLimit.Items))
	}

	capped, err := env.service.ListTasks(ctx, env.projectID, "", 999, 0)
	if err != nil {
		t.Fatalf("oversized limit: %v", err)
	}
	if len(capped.Items) != 5 {
		t.Errorf("oversized limit returned %d items", len(capped.Items))
	}
}

func TestTaskQueriesWorkForPausedAndArchivedProjects(t *testing.T) {
	for _, projectStatus := range []string{"paused", "archived"} {
		t.Run(projectStatus, func(t *testing.T) {
			env := newTestEnv(t)
			ctx := context.Background()
			created := env.createTaskForProject(t, env.projectID, "history-task")

			if projectStatus == "archived" {
				env.archiveProjectInTransaction(t, env.projectID)
			} else if _, err := env.db.Exec(
				`UPDATE projects SET status = 'paused' WHERE id = ?`, env.projectID); err != nil {
				t.Fatalf("pause project: %v", err)
			}

			list, err := env.service.ListTasks(ctx, env.projectID, "", 50, 0)
			if err != nil {
				t.Fatalf("list %s project: %v", projectStatus, err)
			}
			if list.Total != 1 || list.Items[0].ID != created.TaskID {
				t.Errorf("%s project list = %+v", projectStatus, list)
			}

			detail, err := env.service.GetTaskDetail(ctx, env.projectID, created.TaskID)
			if err != nil {
				t.Fatalf("detail %s project: %v", projectStatus, err)
			}
			if detail.Task.ID != created.TaskID {
				t.Errorf("%s project detail = %+v", projectStatus, detail.Task)
			}
		})
	}
}

func TestGetTaskDetail(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	created := env.createTaskForProject(t, env.projectID, "detail-task")

	detail, err := env.service.GetTaskDetail(ctx, env.projectID, created.TaskID)
	if err != nil {
		t.Fatalf("GetTaskDetail: %v", err)
	}
	if detail.Task.ID != created.TaskID || detail.Task.Title != "detail-task" {
		t.Errorf("unexpected detail: %+v", detail.Task)
	}
	if detail.Task.Status != task.StatusPending {
		t.Errorf("status = %q, want pending", detail.Task.Status)
	}
	if detail.Task.AgentID != nil || detail.Task.CurrentExecutionID != nil {
		t.Errorf("unclaimed task must have nil agent/execution: %+v", detail.Task)
	}
	if len(detail.Executions) != 0 {
		t.Errorf("executions = %d, want 0", len(detail.Executions))
	}

	if _, err := env.service.GetTaskDetail(ctx, "missing-project", created.TaskID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing project = %v, want ErrNotFound", err)
	}
	if _, err := env.service.GetTaskDetail(ctx, env.projectID, "missing-task"); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("missing task = %v, want ErrTaskNotFound", err)
	}

	// 跨项目：项目存在，但任务不属于它
	if err := env.service.CreateProject(ctx, "other-project", "other",
		"F:/other", "f:/other"); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	if _, err := env.service.GetTaskDetail(ctx, "other-project", created.TaskID); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("cross-project task = %v, want ErrTaskNotFound", err)
	}
}

func TestGetTaskDetailIncludesExecutions(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	created := env.createTaskForProject(t, env.projectID, "claimed-task")

	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	detail, err := env.service.GetTaskDetail(ctx, env.projectID, created.TaskID)
	if err != nil {
		t.Fatalf("GetTaskDetail: %v", err)
	}
	if len(detail.Executions) != 1 {
		t.Fatalf("executions = %d, want 1", len(detail.Executions))
	}
	record := detail.Executions[0]
	if record.ID != claim.ExecutionID || record.AttemptNo != 1 {
		t.Errorf("execution = %+v", record)
	}
	if record.Status != execution.StatusActive {
		t.Errorf("execution status = %q, want active", record.Status)
	}
	// 服务层记录里有哈希（HTTP 层负责剔除）；这里确认字段确实存在，防止映射遗漏后误以为安全
	if record.ClaimTokenHash == "" {
		t.Error("expected stored claim token hash in execution record")
	}
	if detail.Task.Status != task.StatusClaimed {
		t.Errorf("task status = %q, want claimed", detail.Task.Status)
	}
}

// 查询与领取并发：读取应始终成功，且不改变任务状态。
func TestTaskQueriesConcurrentWithClaim(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	created := env.createTaskForProject(t, env.projectID, "concurrent-read")

	var waitGroup sync.WaitGroup
	waitGroup.Add(1)
	var claimErr error
	go func() {
		defer waitGroup.Done()
		_, claimErr = env.service.Claim(ctx, "agent-1", nil)
	}()

	for index := 0; index < 5; index++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			if _, err := env.service.ListTasks(ctx, env.projectID, "", 50, 0); err != nil {
				t.Errorf("concurrent list: %v", err)
			}
			if _, err := env.service.GetTaskDetail(ctx, env.projectID, created.TaskID); err != nil {
				t.Errorf("concurrent detail: %v", err)
			}
		}()
	}
	waitGroup.Wait()

	if claimErr != nil {
		t.Fatalf("claim failed: %v", claimErr)
	}
}
