package execution

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/security"
)

// Commands 列表的分页边界（与 docs/api-design.md 执行命令章节一致）。
const (
	// DefaultCommandListLimit 是未指定 limit 时的条数。
	DefaultCommandListLimit = 200
	// MaxCommandListLimit 是单次请求允许返回的最大条数。
	MaxCommandListLimit = 500
)

// CommandRecord 是 task_commands 的一行，供只读查询使用。
//
// 刻意不包含 working_directory：Worker 的本地绝对路径会暴露
// 用户名、盘符与项目目录，本阶段不对外返回。
// Command / OutputExcerpt 在 Service 返回前会经过 security.Redact。
type CommandRecord struct {
	ID            string
	ExecutionID   string
	CommandSeq    int
	Tool          string
	Command       string
	ExitCode      *int
	OutputExcerpt string
	StartedAt     *time.Time
	FinishedAt    *time.Time
	ApprovalID    *string
	Decision      string
	CreatedAt     time.Time
}

// CommandListResult 是命令记录列表与总数。
type CommandListResult struct {
	Items []CommandRecord
	Total int
}

// commandStore 封装 task_commands 的只读查询，绑定到具体的 executor（只读事务）。
type commandStore struct {
	executor taskQueryer
}

func newCommandStore(executor taskQueryer) *commandStore {
	return &commandStore{executor: executor}
}

const commandColumns = `
	id, execution_id, command_seq, tool, command, exit_code, output_excerpt,
	started_at, finished_at, approval_id, decision, created_at`

func scanCommandRecord(scanner interface {
	Scan(dest ...any) error
}) (CommandRecord, error) {
	var record CommandRecord
	var exitCode sql.NullInt64
	var startedAt, finishedAt, approvalID sql.NullString
	var createdAt string

	if err := scanner.Scan(
		&record.ID, &record.ExecutionID, &record.CommandSeq, &record.Tool,
		&record.Command, &exitCode, &record.OutputExcerpt,
		&startedAt, &finishedAt, &approvalID, &record.Decision, &createdAt,
	); err != nil {
		return CommandRecord{}, err
	}

	if exitCode.Valid {
		converted := int(exitCode.Int64)
		record.ExitCode = &converted
	}
	record.ApprovalID = nullableStringPointer(approvalID)

	var err error
	if record.StartedAt, err = nullableTimeFromNullString(startedAt); err != nil {
		return CommandRecord{}, fmt.Errorf("parse started_at: %w", err)
	}
	if record.FinishedAt, err = nullableTimeFromNullString(finishedAt); err != nil {
		return CommandRecord{}, fmt.Errorf("parse finished_at: %w", err)
	}
	if record.CreatedAt, err = domain.ParseTime(createdAt); err != nil {
		return CommandRecord{}, fmt.Errorf("parse created_at: %w", err)
	}
	return record, nil
}

// ListByExecution 按 command_seq 升序返回某轮次的命令记录。
//
// 过滤条件只有 execution_id：不信任 task_id 冗余列。
func (store *commandStore) ListByExecution(
	ctx context.Context, executionID string, limit, offset int,
) ([]CommandRecord, error) {
	if limit <= 0 {
		limit = DefaultCommandListLimit
	}
	if limit > MaxCommandListLimit {
		limit = MaxCommandListLimit
	}
	if offset < 0 {
		offset = 0
	}

	rows, err := store.executor.QueryContext(ctx, `
		SELECT `+commandColumns+`
		  FROM task_commands
		 WHERE execution_id = ?
		 ORDER BY command_seq ASC
		 LIMIT ? OFFSET ?`, executionID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list commands for execution %s: %w", executionID, err)
	}
	defer rows.Close()

	records := make([]CommandRecord, 0, limit)
	for rows.Next() {
		record, scanErr := scanCommandRecord(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan command row: %w", scanErr)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate commands: %w", err)
	}
	return records, nil
}

// CountByExecution 返回该轮次的命令总数。
func (store *commandStore) CountByExecution(
	ctx context.Context, executionID string,
) (int, error) {
	var total int
	if err := store.executor.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM task_commands WHERE execution_id = ?`, executionID).
		Scan(&total); err != nil {
		return 0, fmt.Errorf("count commands for execution %s: %w", executionID, err)
	}
	return total, nil
}

// ListExecutionCommands 返回某执行轮次的命令记录。
//
// 归属校验、列表与总数在同一个 database.ReadTx 内完成：
// VerifyExecutionScopeTx 与 commandStore 共享同一个 *sql.Tx。
//
// 返回前对 Command 与 OutputExcerpt 分别应用 security.Redact；
// 只影响响应，不写回数据库。approval_id 原样返回：它没有外键，
// 允许指向已不存在的审批记录，查询不会因此失败。
func (service *Service) ListExecutionCommands(
	ctx context.Context, projectID, taskID, executionID string, limit, offset int,
) (*CommandListResult, error) {
	// 开事务前归一，保证 LIMIT/OFFSET 合法；响应参数由 Handler 回显。
	if limit <= 0 {
		limit = DefaultCommandListLimit
	}
	if limit > MaxCommandListLimit {
		limit = MaxCommandListLimit
	}
	if offset < 0 {
		offset = 0
	}

	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin commands query transaction: %w", err)
	}
	defer tx.Rollback()

	scope, err := service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID)
	if err != nil {
		return nil, err
	}

	commands := newCommandStore(tx)
	items, err := commands.ListByExecution(ctx, scope.ExecutionID, limit, offset)
	if err != nil {
		return nil, err
	}
	total, err := commands.CountByExecution(ctx, scope.ExecutionID)
	if err != nil {
		return nil, err
	}

	for index := range items {
		items[index].Command = security.Redact(items[index].Command)
		items[index].OutputExcerpt = security.Redact(items[index].OutputExcerpt)
	}

	return &CommandListResult{Items: items, Total: total}, nil
}
