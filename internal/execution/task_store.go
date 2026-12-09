package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// TaskRecord 是 tasks 表的一行，供只读查询使用。
//
// 不包含任何凭据：claim token 及其哈希保存在 task_executions，不在 tasks。
// AgentID / CurrentExecutionID 与各个时间戳允许为 NULL，用指针表达。
type TaskRecord struct {
	ID                 string
	ProjectID          string
	AgentID            *string
	CurrentExecutionID *string
	Title              string
	Description        string
	Priority           int
	Status             task.Status
	ApprovalMode       string
	Model              string
	AttemptCount       int
	MaxAttempts        int
	ResultSummary      string
	ErrorMessage       string
	ErrorCode          string
	ReviewNote         string
	CancelRequested    bool
	CancelRequestedAt  *time.Time
	CancelReason       string
	ClaimedAt          *time.Time
	StartedAt          *time.Time
	FinishedAt         *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// taskQueryer 让同一套查询既能跑在 *sql.DB 上，也能跑在 ReadTx 上。
// 列表需要「项目存在性 + items + total」一致快照时，Service 会传 tx。
type taskQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// taskStore 封装 tasks 的只读查询。
//
// 与 execution.Store（负责 task_executions）分开，避免把两类表的语义混在一起。
// 仓储在构造时绑定具体的 executor（*sql.DB 或 *sql.Tx）：绑定后不可能
// 「忘了把 tx 传进去」而读到另一条连接，只读快照的一致性由类型结构保证。
// 本类型只有 SELECT，没有任何写方法。
type taskStore struct {
	executor taskQueryer
}

func newTaskStore(executor taskQueryer) *taskStore {
	return &taskStore{executor: executor}
}

const taskColumns = `
	id, project_id, agent_id, current_execution_id, title, description,
	priority, status, approval_mode, model, attempt_count, max_attempts,
	result_summary, error_message, error_code, review_note,
	cancel_requested, cancel_requested_at, cancel_reason,
	claimed_at, started_at, finished_at, created_at, updated_at`

func scanTaskRecord(scanner interface {
	Scan(dest ...any) error
}) (TaskRecord, error) {
	var record TaskRecord
	var status string
	var agentID, currentExecutionID sql.NullString
	var cancelRequested int
	var cancelRequestedAt, claimedAt, startedAt, finishedAt sql.NullString
	var createdAt, updatedAt string

	err := scanner.Scan(
		&record.ID, &record.ProjectID, &agentID, &currentExecutionID,
		&record.Title, &record.Description, &record.Priority, &status,
		&record.ApprovalMode, &record.Model, &record.AttemptCount, &record.MaxAttempts,
		&record.ResultSummary, &record.ErrorMessage, &record.ErrorCode, &record.ReviewNote,
		&cancelRequested, &cancelRequestedAt, &record.CancelReason,
		&claimedAt, &startedAt, &finishedAt, &createdAt, &updatedAt,
	)
	if err != nil {
		return TaskRecord{}, err
	}

	record.Status = task.Status(status)
	record.CancelRequested = cancelRequested != 0
	record.AgentID = nullableStringPointer(agentID)
	record.CurrentExecutionID = nullableStringPointer(currentExecutionID)
	if record.CancelRequestedAt, err = nullableTimeFromNullString(cancelRequestedAt); err != nil {
		return TaskRecord{}, fmt.Errorf("parse cancel_requested_at: %w", err)
	}
	if record.ClaimedAt, err = nullableTimeFromNullString(claimedAt); err != nil {
		return TaskRecord{}, fmt.Errorf("parse claimed_at: %w", err)
	}
	if record.StartedAt, err = nullableTimeFromNullString(startedAt); err != nil {
		return TaskRecord{}, fmt.Errorf("parse started_at: %w", err)
	}
	if record.FinishedAt, err = nullableTimeFromNullString(finishedAt); err != nil {
		return TaskRecord{}, fmt.Errorf("parse finished_at: %w", err)
	}
	if record.CreatedAt, err = domain.ParseTime(createdAt); err != nil {
		return TaskRecord{}, fmt.Errorf("parse created_at: %w", err)
	}
	if record.UpdatedAt, err = domain.ParseTime(updatedAt); err != nil {
		return TaskRecord{}, fmt.Errorf("parse updated_at: %w", err)
	}

	return record, nil
}

func nullableStringPointer(value sql.NullString) *string {
	if !value.Valid || value.String == "" {
		return nil
	}
	copied := value.String
	return &copied
}

func nullableTimeFromNullString(value sql.NullString) (*time.Time, error) {
	if !value.Valid || value.String == "" {
		return nil, nil
	}
	parsed, err := domain.ParseTime(value.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// ProjectExists 判断项目是否存在（任何状态都算存在）。
func (store *taskStore) ProjectExists(ctx context.Context, projectID string) (bool, error) {
	var marker int
	err := store.executor.QueryRowContext(ctx,
		`SELECT 1 FROM projects WHERE id = ?`, projectID).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check project %s: %w", projectID, err)
	}
	return true, nil
}

// FindInProject 按 (project_id, task_id) 读取任务。
//
// 条件同时包含 project_id 与 id：跨项目访问在 SQL 层就查不到，
// 不依赖 Handler 的二次比较。
func (store *taskStore) FindInProject(
	ctx context.Context, projectID, taskID string,
) (*TaskRecord, error) {
	row := store.executor.QueryRowContext(ctx, `
		SELECT `+taskColumns+`
		  FROM tasks
		 WHERE id = ? AND project_id = ?`, taskID, projectID)

	record, err := scanTaskRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: task %s", ErrTaskNotFound, taskID)
	}
	if err != nil {
		return nil, fmt.Errorf("find task %s: %w", taskID, err)
	}
	return &record, nil
}

func taskFilter(projectID string, status task.Status) (string, []any) {
	where := ` WHERE project_id = ?`
	arguments := make([]any, 0, 2)
	arguments = append(arguments, projectID)
	if status != "" {
		where += ` AND status = ?`
		arguments = append(arguments, string(status))
	}
	return where, arguments
}

// ListInProject 按项目分页读取任务，排序固定为 created_at DESC, id DESC。
func (store *taskStore) ListInProject(
	ctx context.Context, projectID string, status task.Status, limit, offset int,
) ([]TaskRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}

	where, arguments := taskFilter(projectID, status)
	arguments = append(arguments, limit, offset)

	rows, err := store.executor.QueryContext(ctx, `
		SELECT `+taskColumns+`
		  FROM tasks`+where+`
		 ORDER BY created_at DESC, id DESC
		 LIMIT ? OFFSET ?`, arguments...)
	if err != nil {
		return nil, fmt.Errorf("list tasks for project %s: %w", projectID, err)
	}
	defer rows.Close()

	records := make([]TaskRecord, 0, limit)
	for rows.Next() {
		record, scanErr := scanTaskRecord(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan task row: %w", scanErr)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tasks: %w", err)
	}
	return records, nil
}

// CountInProject 返回与 ListInProject 相同筛选条件下的总数。
func (store *taskStore) CountInProject(
	ctx context.Context, projectID string, status task.Status,
) (int, error) {
	where, arguments := taskFilter(projectID, status)

	var total int
	if err := store.executor.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks`+where, arguments...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count tasks for project %s: %w", projectID, err)
	}
	return total, nil
}
