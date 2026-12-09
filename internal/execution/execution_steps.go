package execution

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
)

// Steps 列表的分页边界（与 docs/api-design.md 执行步骤章节一致）。
const (
	// DefaultStepListLimit 是未指定 limit 时的条数。
	DefaultStepListLimit = 200
	// MaxStepListLimit 是单次请求允许返回的最大条数。
	MaxStepListLimit = 500
)

// StepRecord 是 task_steps 的一行，供只读查询使用。
//
// 不包含冗余的 task_id：归属由 execution scope 决定，
// 对外也不需要暴露这个可被写错的双重列。
type StepRecord struct {
	ID          string
	ExecutionID string
	StepIndex   int
	StepName    string
	Status      string
	Result      string
	StartedAt   *time.Time
	FinishedAt  *time.Time
}

// StepListResult 是步骤列表与总数。
type StepListResult struct {
	Items []StepRecord
	Total int
}

// stepStore 封装 task_steps 的只读查询，绑定到具体的 executor（只读事务）。
type stepStore struct {
	executor taskQueryer
}

func newStepStore(executor taskQueryer) *stepStore {
	return &stepStore{executor: executor}
}

const stepColumns = `
	id, execution_id, step_index, step_name, status, result,
	started_at, finished_at`

func scanStepRecord(scanner interface {
	Scan(dest ...any) error
}) (StepRecord, error) {
	var record StepRecord
	var startedAt, finishedAt sql.NullString

	if err := scanner.Scan(
		&record.ID, &record.ExecutionID, &record.StepIndex,
		&record.StepName, &record.Status, &record.Result,
		&startedAt, &finishedAt,
	); err != nil {
		return StepRecord{}, err
	}

	var err error
	if record.StartedAt, err = nullableTimeFromNullString(startedAt); err != nil {
		return StepRecord{}, fmt.Errorf("parse started_at: %w", err)
	}
	if record.FinishedAt, err = nullableTimeFromNullString(finishedAt); err != nil {
		return StepRecord{}, fmt.Errorf("parse finished_at: %w", err)
	}
	return record, nil
}

// ListByExecution 按 step_index 升序返回某轮次的步骤。
//
// 过滤条件只有 execution_id：不信任 task_id 冗余列，
// 归属已经由执行 scope 校验确定。
func (store *stepStore) ListByExecution(
	ctx context.Context, executionID string, limit, offset int,
) ([]StepRecord, error) {
	if limit <= 0 {
		limit = DefaultStepListLimit
	}
	if limit > MaxStepListLimit {
		limit = MaxStepListLimit
	}
	if offset < 0 {
		offset = 0
	}

	rows, err := store.executor.QueryContext(ctx, `
		SELECT `+stepColumns+`
		  FROM task_steps
		 WHERE execution_id = ?
		 ORDER BY step_index ASC
		 LIMIT ? OFFSET ?`, executionID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list steps for execution %s: %w", executionID, err)
	}
	defer rows.Close()

	records := make([]StepRecord, 0, limit)
	for rows.Next() {
		record, scanErr := scanStepRecord(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan step row: %w", scanErr)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate steps: %w", err)
	}
	return records, nil
}

// CountByExecution 返回该轮次的步骤总数。
func (store *stepStore) CountByExecution(
	ctx context.Context, executionID string,
) (int, error) {
	var total int
	if err := store.executor.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM task_steps WHERE execution_id = ?`, executionID).
		Scan(&total); err != nil {
		return 0, fmt.Errorf("count steps for execution %s: %w", executionID, err)
	}
	return total, nil
}

// ListExecutionSteps 返回某执行轮次的步骤列表。
//
// 归属校验与 steps/total 查询在同一个 database.ReadTx 内完成：
// VerifyExecutionScopeTx 与 stepStore 共享同一个 *sql.Tx，不存在
// 「先校验、再开另一个事务读数据」的窗口。
//
// 历史 execution 只要归属真实存在就可读，不要求项目当前是 active。
func (service *Service) ListExecutionSteps(
	ctx context.Context, projectID, taskID, executionID string, limit, offset int,
) (*StepListResult, error) {
	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin steps query transaction: %w", err)
	}
	defer tx.Rollback()

	scope, err := service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID)
	if err != nil {
		return nil, err
	}

	steps := newStepStore(tx)
	items, err := steps.ListByExecution(ctx, scope.ExecutionID, limit, offset)
	if err != nil {
		return nil, err
	}
	total, err := steps.CountByExecution(ctx, scope.ExecutionID)
	if err != nil {
		return nil, err
	}

	return &StepListResult{Items: items, Total: total}, nil
}
