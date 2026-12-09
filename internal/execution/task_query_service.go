package execution

import (
	"context"
	"fmt"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// TaskListResult 是任务列表的查询结果。
type TaskListResult struct {
	Items []TaskRecord
	Total int
}

// TaskDetail 是任务详情：任务本身 + 全部执行轮次。
type TaskDetail struct {
	Task       *TaskRecord
	Executions []Record
}

// ListTasks 返回指定项目下的任务，可按状态筛选并分页。
//
// 只读：
//   - 不修改任何行，不推进 updated_at，不发布事件
//   - 项目存在性、items、total 在同一个 ReadTx 内查询，保证分页信息一致
//   - 项目处于 paused / archived 时仍可读取历史任务，不隐藏数据
//
// 排序固定为 created_at DESC, id DESC（与 ix_tasks_project 索引一致）。
func (service *Service) ListTasks(
	ctx context.Context, projectID string, status task.Status, limit, offset int,
) (*TaskListResult, error) {
	if status != "" && !status.IsValid() {
		return nil, fmt.Errorf("%w: unknown task status %q", ErrInvalidTaskInput, status)
	}

	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin task list transaction: %w", err)
	}
	defer tx.Rollback()

	taskQueries := newTaskStore(tx)

	projectExists, err := taskQueries.ProjectExists(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if !projectExists {
		return nil, fmt.Errorf("%w: project %s", domain.ErrNotFound, projectID)
	}

	items, err := taskQueries.ListInProject(ctx, projectID, status, limit, offset)
	if err != nil {
		return nil, err
	}
	total, err := taskQueries.CountInProject(ctx, projectID, status)
	if err != nil {
		return nil, err
	}

	return &TaskListResult{Items: items, Total: total}, nil
}

// GetTaskDetail 返回任务详情与全部执行轮次。
//
// 任务查询条件同时包含 id 与 project_id：任务不属于该项目时返回
// ErrTaskNotFound，与「任务不存在」对外不可区分，避免泄漏其他项目的任务 ID。
// 三个查询在同一个 ReadTx 内完成。
func (service *Service) GetTaskDetail(
	ctx context.Context, projectID, taskID string,
) (*TaskDetail, error) {
	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin task detail transaction: %w", err)
	}
	defer tx.Rollback()

	taskQueries := newTaskStore(tx)

	projectExists, err := taskQueries.ProjectExists(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if !projectExists {
		return nil, fmt.Errorf("%w: project %s", domain.ErrNotFound, projectID)
	}

	record, err := taskQueries.FindInProject(ctx, projectID, taskID)
	if err != nil {
		return nil, err
	}
	executions, err := service.store.ListByTaskTx(ctx, tx, taskID)
	if err != nil {
		return nil, err
	}

	return &TaskDetail{Task: record, Executions: executions}, nil
}
