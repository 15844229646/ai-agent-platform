package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

// ErrExecutionNotFound 表示执行轮次不存在，或不属于给定任务。
//
// 与「任务不存在」分开，便于调用方给出准确的 404 码；对外两种
// 「不属于父级」与「不存在」使用同一个码，避免泄漏资源是否存在。
var ErrExecutionNotFound = errors.New("execution not found")

// ExecutionScope 是三级归属校验通过后的结果。
//
// 三个 ID 都是经过数据库条件验证的（不是原样回显 URL），
// 后续资源查询必须用 ExecutionID 作为唯一过滤条件。
type ExecutionScope struct {
	ProjectID   string
	TaskID      string
	ExecutionID string
}

// executionScopeStore 把三级校验绑定到具体的 executor（只读事务）。
//
// 绑定后所有检查必然走同一连接/快照，不存在「校验用一个连接、读数据用另一个」。
type executionScopeStore struct {
	executor taskQueryer
}

func newExecutionScopeStore(executor taskQueryer) *executionScopeStore {
	return &executionScopeStore{executor: executor}
}

// Verify 依次校验 project → task → execution 的归属关系。
//
// 顺序固定，先失败先返回：
//  1. 项目不存在 → domain.ErrNotFound（HTTP: project_not_found）
//  2. 任务不存在或不属于该项目 → ErrTaskNotFound（HTTP: task_not_found）
//  3. execution 不存在或不属于该任务 → ErrExecutionNotFound（HTTP: execution_not_found）
//
// 任务检查同时带 project_id，execution 检查同时带 task_id：
// 归属约束在 SQL 层，不依赖调用方在内存里比较。
func (store *executionScopeStore) Verify(
	ctx context.Context, projectID, taskID, executionID string,
) (*ExecutionScope, error) {
	projectExists, err := store.rowExists(ctx,
		`SELECT 1 FROM projects WHERE id = ?`, projectID)
	if err != nil {
		return nil, fmt.Errorf("check project %s: %w", projectID, err)
	}
	if !projectExists {
		return nil, fmt.Errorf("%w: project %s", domain.ErrNotFound, projectID)
	}

	taskExists, err := store.rowExists(ctx,
		`SELECT 1 FROM tasks WHERE id = ? AND project_id = ?`, taskID, projectID)
	if err != nil {
		return nil, fmt.Errorf("check task %s: %w", taskID, err)
	}
	if !taskExists {
		return nil, fmt.Errorf("%w: task %s", ErrTaskNotFound, taskID)
	}

	executionExists, err := store.rowExists(ctx,
		`SELECT 1 FROM task_executions WHERE id = ? AND task_id = ?`, executionID, taskID)
	if err != nil {
		return nil, fmt.Errorf("check execution %s: %w", executionID, err)
	}
	if !executionExists {
		return nil, fmt.Errorf("%w: execution %s", ErrExecutionNotFound, executionID)
	}

	return &ExecutionScope{
		ProjectID:   projectID,
		TaskID:      taskID,
		ExecutionID: executionID,
	}, nil
}

func (store *executionScopeStore) rowExists(
	ctx context.Context, query string, arguments ...any,
) (bool, error) {
	var marker int
	err := store.executor.QueryRowContext(ctx, query, arguments...).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// VerifyExecutionScope 在独立的只读事务内校验三级归属。
//
// 适合只需要「确认这组 ID 合法」的调用方。若调用方还需要读取资源
// （logs/commands/...），必须改用 VerifyExecutionScopeTx，把资源查询
// 放进同一个事务，否则归属校验与数据读取不在同一快照。
func (service *Service) VerifyExecutionScope(
	ctx context.Context, projectID, taskID, executionID string,
) (*ExecutionScope, error) {
	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin execution scope transaction: %w", err)
	}
	defer tx.Rollback()

	return service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID)
}

// VerifyExecutionScopeTx 在调用方提供的只读事务内校验三级归属。
//
// 约定：tx 必须由 database.ReadTx 打开，且调用方随后的资源查询必须使用
// 同一个 tx；本方法不接受 *sql.DB，结构上禁止绕过事务拿连接池查询。
// tx 的提交/回滚由调用方负责（只读场景回滚即可）。
func (service *Service) VerifyExecutionScopeTx(
	ctx context.Context, tx *sql.Tx, projectID, taskID, executionID string,
) (*ExecutionScope, error) {
	if tx == nil {
		return nil, errors.New("execution scope verification requires a transaction")
	}
	return newExecutionScopeStore(tx).Verify(ctx, projectID, taskID, executionID)
}
