package execution

import (
	"context"
	"fmt"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/security"
)

// 日志查询的分页边界（与 docs/api-design.md 执行日志章节一致）。
const (
	// DefaultLogListLimit 是未指定 limit 时的条数。
	DefaultLogListLimit = 500
	// MaxLogListLimit 是单次请求允许返回的最大条数。
	MaxLogListLimit = 1000
)

// LogRecord 是 task_logs 的一行，供只读查询使用。
//
// Content 在 Service 层返回前会经过 security.Redact；
// 数据库中的原始内容不变。
type LogRecord struct {
	ID          string
	ExecutionID string
	Seq         int
	Level       string
	Source      string
	Content     string
	CreatedAt   time.Time
}

// LogListResult 是日志游标查询结果。
type LogListResult struct {
	Items []LogRecord
	// AfterSeq 是本次请求实际使用的排他游标（负数归一到 0）。
	AfterSeq int
	// NextAfterSeq 是下一次请求应传入的 after_seq：
	// 有记录时为本页最后一条的 seq，否则与 AfterSeq 相同。
	NextAfterSeq int
	// Limit 是本次实际生效的条数上限（已归一）。
	Limit int
}

// logStore 封装 task_logs 的只读查询，绑定到具体的 executor（只读事务）。
type logStore struct {
	executor taskQueryer
}

func newLogStore(executor taskQueryer) *logStore {
	return &logStore{executor: executor}
}

// ListByExecution 读取 seq > afterSeq 的日志，按 seq 升序。
//
// 先归一边界：afterSeq < 0 → 0；limit <= 0 → 默认值；limit > 上限 → 上限。
// 这样直接调用 Service/Store 也不会生成非法 LIMIT。
func (store *logStore) ListByExecution(
	ctx context.Context, executionID string, afterSeq, limit int,
) ([]LogRecord, error) {
	if afterSeq < 0 {
		afterSeq = 0
	}
	if limit <= 0 {
		limit = DefaultLogListLimit
	}
	if limit > MaxLogListLimit {
		limit = MaxLogListLimit
	}

	rows, err := store.executor.QueryContext(ctx, `
		SELECT id, execution_id, seq, level, source, content, created_at
		  FROM task_logs
		 WHERE execution_id = ? AND seq > ?
		 ORDER BY seq ASC
		 LIMIT ?`, executionID, afterSeq, limit)
	if err != nil {
		return nil, fmt.Errorf("list logs for execution %s: %w", executionID, err)
	}
	defer rows.Close()

	records := make([]LogRecord, 0, limit)
	for rows.Next() {
		var record LogRecord
		var createdAt string
		if err := rows.Scan(
			&record.ID, &record.ExecutionID, &record.Seq,
			&record.Level, &record.Source, &record.Content, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("scan log row: %w", err)
		}
		parsedAt, parseErr := domain.ParseTime(createdAt)
		if parseErr != nil {
			return nil, fmt.Errorf("parse log created_at: %w", parseErr)
		}
		record.CreatedAt = parsedAt
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate logs: %w", err)
	}
	return records, nil
}

// ListExecutionLogs 以 seq 游标读取某执行轮次的日志。
//
// 归属校验与日志查询在同一个 database.ReadTx 内完成：
// VerifyExecutionScopeTx 与 logStore 共享同一个 *sql.Tx。
//
// 返回前对 Content 应用 security.Redact；只影响内存中的响应数据，
// 不写回数据库。脱敏不能替代写入侧脱敏，Worker 上报实现时必须再次处理。
func (service *Service) ListExecutionLogs(
	ctx context.Context, projectID, taskID, executionID string, afterSeq, limit int,
) (*LogListResult, error) {
	// 在开事务前归一，保证响应里的 after_seq/limit 与实际查询一致。
	if afterSeq < 0 {
		afterSeq = 0
	}
	if limit <= 0 {
		limit = DefaultLogListLimit
	}
	if limit > MaxLogListLimit {
		limit = MaxLogListLimit
	}

	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin logs query transaction: %w", err)
	}
	defer tx.Rollback()

	scope, err := service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID)
	if err != nil {
		return nil, err
	}

	logs := newLogStore(tx)
	items, err := logs.ListByExecution(ctx, scope.ExecutionID, afterSeq, limit)
	if err != nil {
		return nil, err
	}

	nextAfterSeq := afterSeq
	for index := range items {
		items[index].Content = security.Redact(items[index].Content)
	}
	if len(items) > 0 {
		nextAfterSeq = items[len(items)-1].Seq
	}

	return &LogListResult{
		Items:        items,
		AfterSeq:     afterSeq,
		NextAfterSeq: nextAfterSeq,
		Limit:        limit,
	}, nil
}
