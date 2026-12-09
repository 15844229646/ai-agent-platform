package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/security"
)

// Worker 过程数据上报的校验错误。
var (
	// ErrInvalidReport 表示请求字段不合法（长度、枚举、范围等）。
	// HTTP 层映射为 400 invalid_request。
	ErrInvalidReport = errors.New("invalid worker report")
	// ErrIdempotencyConflict 表示同一 execution 下 client_event_id 已存在但内容不同。
	// HTTP 层映射为 409 idempotency_conflict。
	ErrIdempotencyConflict = errors.New("client event id conflicts with existing record")
)

// 上报限制。数值与 docs/api-design.md 的 Worker 上报章节一致。
const (
	// MaxWorkerLogBatch 是单次日志上报的最大条数。
	MaxWorkerLogBatch = 100
	// MaxLogContentRunes 是单条日志内容的最大字符数。
	MaxLogContentRunes = 8192
	// MaxClientEventIDRunes 是幂等键的最大字符数。
	MaxClientEventIDRunes = 100
	// MaxStepIndex 是 Worker 步骤序号上限（0 保留给 Hub 的 claimed）。
	MaxStepIndex = 10000
	// MaxStepNameRunes 是步骤名称的最大字符数。
	MaxStepNameRunes = 200
	// MaxStepResultRunes 是步骤结果的最大字符数。
	MaxStepResultRunes = 8192
	// MaxCommandToolRunes 是命令工具名的最大字符数。
	MaxCommandToolRunes = 50
	// MaxCommandRunes 是命令文本的最大字符数。
	MaxCommandRunes = 4096
	// MaxCommandOutputRunes 是命令输出摘要的最大字符数。
	MaxCommandOutputRunes = 8192
	// MaxCommandExitCode / MinCommandExitCode 是 exit_code 的允许范围。
	MaxCommandExitCode = 255
	MinCommandExitCode = -1
)

// workerLogLevels 是 task_logs.level 的全部合法值。
var workerLogLevels = map[string]struct{}{
	"debug": {},
	"info":  {},
	"warn":  {},
	"error": {},
}

// workerStepStatusRank 定义步骤状态的前进顺序；同 rank 视为重复上报。
// 终态（rank 2）之后不允许任何更新。
var workerStepStatusRank = map[string]int{
	"pending":   0,
	"running":   1,
	"completed": 2,
	"failed":    2,
	"skipped":   2,
}

// WorkerLogEntry 是一条待写入的 Worker 日志。
type WorkerLogEntry struct {
	ClientEventID string
	Level         string
	Content       string
	CreatedAt     *time.Time
}

// WorkerLogAppendResult 是日志批量写入结果。
type WorkerLogAppendResult struct {
	Accepted int
	Ignored  int
	FirstSeq int
	LastSeq  int
}

// WorkerStepUpdate 是 Worker 对某个步骤的上报。
type WorkerStepUpdate struct {
	StepIndex int
	StepName  string
	Status    string
	Result    string
}

// WorkerStepResult 是步骤写入结果。
type WorkerStepResult struct {
	StepIndex  int
	Status     string
	Created    bool
	StartedAt  *time.Time
	FinishedAt *time.Time
}

// WorkerCommandReport 是一条待写入的命令记录。
//
// WorkingDirectory / ApprovalID / Decision 不在此结构内：
// 前者固定为空，后两者由服务端固定，Worker 无权声明。
type WorkerCommandReport struct {
	ClientEventID string
	Tool          string
	Command       string
	OutputExcerpt string
	ExitCode      *int
	StartedAt     *time.Time
	FinishedAt    *time.Time
}

// WorkerCommandResult 是命令写入结果。
type WorkerCommandResult struct {
	CommandSeq int
	Created    bool
}

// AppendWorkerLogs 批量写入某执行轮次的日志。
//
// 整个批次在一个 database.WriteTx 内完成：授权校验、幂等检查、seq 分配与写入
// 同事务，任一条失败则整批回滚。seq 由数据库内 MAX(seq)+1 生成，Worker 无法指定。
func (service *Service) AppendWorkerLogs(
	ctx context.Context, agentID, executionID, plainClaimToken string,
	entries []WorkerLogEntry,
) (*WorkerLogAppendResult, error) {
	if err := validateWorkerLogEntries(entries); err != nil {
		return nil, err
	}

	now := service.now().UTC()

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin worker logs transaction: %w", err)
	}
	defer tx.Rollback()

	scope, _, err := service.VerifyWorkerExecutionScopeTx(
		ctx, tx, agentID, executionID, plainClaimToken)
	if err != nil {
		return nil, err
	}

	result := &WorkerLogAppendResult{}
	for _, entry := range entries {
		redactedContent := security.Redact(entry.Content)

		existingLevel, existingContent, exists, err := findLogEventTx(
			ctx, tx, scope.ExecutionID, entry.ClientEventID)
		if err != nil {
			return nil, err
		}
		if exists {
			if existingLevel != entry.Level || existingContent != redactedContent {
				return nil, fmt.Errorf("%w: log %s", ErrIdempotencyConflict, entry.ClientEventID)
			}
			result.Ignored++
			continue
		}

		createdAt := now
		if entry.CreatedAt != nil {
			createdAt = entry.CreatedAt.UTC()
		}

		var seq int
		err = tx.QueryRowContext(ctx, `
			INSERT INTO task_logs
			    (id, task_id, execution_id, seq, level, source, content, created_at, client_event_id)
			VALUES (?, ?, ?,
			        (SELECT COALESCE(MAX(seq), 0) + 1 FROM task_logs WHERE execution_id = ?),
			        ?, 'worker', ?, ?, ?)
			RETURNING seq`,
			domain.NewID(), scope.TaskID, scope.ExecutionID, scope.ExecutionID,
			entry.Level, redactedContent, domain.FormatTime(createdAt), entry.ClientEventID,
		).Scan(&seq)
		if err != nil {
			return nil, fmt.Errorf("insert log for execution %s: %w", scope.ExecutionID, err)
		}

		if result.Accepted == 0 {
			result.FirstSeq = seq
		}
		result.LastSeq = seq
		result.Accepted++
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit worker logs: %w", err)
	}
	return result, nil
}

// findLogEventTx 按幂等键读取已存在的日志。
func findLogEventTx(
	ctx context.Context, tx *sql.Tx, executionID, clientEventID string,
) (level, content string, found bool, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT level, content FROM task_logs
		 WHERE execution_id = ? AND client_event_id = ?`,
		executionID, clientEventID).Scan(&level, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("find log event %s: %w", clientEventID, err)
	}
	return level, content, true, nil
}

// UpsertWorkerStep 创建或推进一个步骤。
//
// 规则（全部在事务内判定）：
//   - step_index 从 1 开始，0 属于 Hub 的 claimed 步骤；
//   - 首次创建允许五种状态；创建后名称不可修改；
//   - 状态只能沿 pending → running → 终态前进，禁止回退；
//   - 终态（completed/failed/skipped）之后拒绝任何更新。
func (service *Service) UpsertWorkerStep(
	ctx context.Context, agentID, executionID, plainClaimToken string,
	update WorkerStepUpdate,
) (*WorkerStepResult, error) {
	if err := validateWorkerStepUpdate(update); err != nil {
		return nil, err
	}

	now := service.now().UTC().Truncate(time.Millisecond)
	redactedResult := security.Redact(update.Result)

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin worker step transaction: %w", err)
	}
	defer tx.Rollback()

	scope, _, err := service.VerifyWorkerExecutionScopeTx(
		ctx, tx, agentID, executionID, plainClaimToken)
	if err != nil {
		return nil, err
	}

	var existingName, existingStatus string
	var existingStarted, existingFinished sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT step_name, status, started_at, finished_at
		  FROM task_steps
		 WHERE execution_id = ? AND step_index = ?`,
		scope.ExecutionID, update.StepIndex).
		Scan(&existingName, &existingStatus, &existingStarted, &existingFinished)
	if errors.Is(err, sql.ErrNoRows) {
		startedAt := any(nil)
		finishedAt := any(nil)
		if update.Status != "pending" {
			startedAt = domain.FormatTime(now)
		}
		if isTerminalStepStatus(update.Status) {
			finishedAt = domain.FormatTime(now)
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_steps
			    (id, task_id, execution_id, step_index, step_name, status, result, started_at, finished_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			domain.NewID(), scope.TaskID, scope.ExecutionID, update.StepIndex,
			update.StepName, update.Status, redactedResult, startedAt, finishedAt,
		); err != nil {
			return nil, fmt.Errorf("insert step %d for execution %s: %w",
				update.StepIndex, scope.ExecutionID, err)
		}

		result := &WorkerStepResult{
			StepIndex: update.StepIndex,
			Status:    update.Status,
			Created:   true,
		}
		if update.Status != "pending" {
			started := now
			result.StartedAt = &started
		}
		if isTerminalStepStatus(update.Status) {
			finished := now
			result.FinishedAt = &finished
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit worker step: %w", err)
		}
		return result, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load step %d for execution %s: %w",
			update.StepIndex, scope.ExecutionID, err)
	}

	if existingName != update.StepName {
		return nil, fmt.Errorf("%w: step %d name is immutable",
			domain.ErrInvalidTransition, update.StepIndex)
	}
	if isTerminalStepStatus(existingStatus) {
		return nil, fmt.Errorf("%w: step %d is already %s",
			domain.ErrInvalidTransition, update.StepIndex, existingStatus)
	}
	if workerStepStatusRank[update.Status] < workerStepStatusRank[existingStatus] {
		return nil, fmt.Errorf("%w: step %d cannot go %s -> %s",
			domain.ErrInvalidTransition, update.StepIndex, existingStatus, update.Status)
	}

	startedAt := existingStarted
	if !startedAt.Valid && update.Status != "pending" {
		startedAt = sql.NullString{String: domain.FormatTime(now), Valid: true}
	}
	finishedAt := existingFinished
	if isTerminalStepStatus(update.Status) {
		finishedAt = sql.NullString{String: domain.FormatTime(now), Valid: true}
	}

	updateResult, err := tx.ExecContext(ctx, `
		UPDATE task_steps
		   SET status = ?, result = ?, started_at = ?, finished_at = ?
		 WHERE execution_id = ? AND step_index = ?
		   AND status IN ('pending', 'running')`,
		update.Status, redactedResult, nullableStringArgument(startedAt),
		nullableStringArgument(finishedAt), scope.ExecutionID, update.StepIndex)
	if err != nil {
		return nil, fmt.Errorf("update step %d for execution %s: %w",
			update.StepIndex, scope.ExecutionID, err)
	}
	affected, err := updateResult.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("check step %d update: %w", update.StepIndex, err)
	}
	if affected != 1 {
		return nil, fmt.Errorf("%w: step %d changed concurrently",
			domain.ErrInvalidTransition, update.StepIndex)
	}

	startedParsed, err := nullableTimeFromNullString(startedAt)
	if err != nil {
		return nil, fmt.Errorf("parse step started_at: %w", err)
	}
	finishedParsed, err := nullableTimeFromNullString(finishedAt)
	if err != nil {
		return nil, fmt.Errorf("parse step finished_at: %w", err)
	}

	result := &WorkerStepResult{
		StepIndex:  update.StepIndex,
		Status:     update.Status,
		StartedAt:  startedParsed,
		FinishedAt: finishedParsed,
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit worker step: %w", err)
	}
	return result, nil
}

// RecordWorkerCommand 写入一条命令记录。
//
// command_seq 由数据库生成；working_directory 固定为空、approval_id 固定为 NULL、
// decision 固定为 allowed（表示「已记录」，不代表审批通过）。
//
// 幂等键命中且内容一致时返回已有 command_seq（Created=false）；
// 内容不一致返回 ErrIdempotencyConflict。
func (service *Service) RecordWorkerCommand(
	ctx context.Context, agentID, executionID, plainClaimToken string,
	report WorkerCommandReport,
) (*WorkerCommandResult, error) {
	if err := validateWorkerCommandReport(report); err != nil {
		return nil, err
	}

	now := service.now().UTC()
	redactedCommand := security.Redact(report.Command)
	redactedOutput := security.Redact(report.OutputExcerpt)

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin worker command transaction: %w", err)
	}
	defer tx.Rollback()

	scope, _, err := service.VerifyWorkerExecutionScopeTx(
		ctx, tx, agentID, executionID, plainClaimToken)
	if err != nil {
		return nil, err
	}

	var existingSeq int
	var existingTool, existingCommand, existingOutput string
	var existingExit sql.NullInt64
	err = tx.QueryRowContext(ctx, `
		SELECT command_seq, tool, command, output_excerpt, exit_code
		  FROM task_commands
		 WHERE execution_id = ? AND client_event_id = ?`,
		scope.ExecutionID, report.ClientEventID).
		Scan(&existingSeq, &existingTool, &existingCommand, &existingOutput, &existingExit)
	if err == nil {
		if existingTool != report.Tool ||
			existingCommand != redactedCommand ||
			existingOutput != redactedOutput ||
			!sameExitCode(existingExit, report.ExitCode) {
			return nil, fmt.Errorf("%w: command %s", ErrIdempotencyConflict, report.ClientEventID)
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit worker command duplicate: %w", err)
		}
		return &WorkerCommandResult{CommandSeq: existingSeq, Created: false}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("find command event %s: %w", report.ClientEventID, err)
	}

	var startedAt, finishedAt any
	if report.StartedAt != nil {
		startedAt = domain.FormatTime(report.StartedAt.UTC())
	}
	if report.FinishedAt != nil {
		finishedAt = domain.FormatTime(report.FinishedAt.UTC())
	}

	var commandSeq int
	err = tx.QueryRowContext(ctx, `
		INSERT INTO task_commands
		    (id, task_id, execution_id, command_seq, tool, command, working_directory,
		     exit_code, output_excerpt, started_at, finished_at, approval_id, decision,
		     created_at, client_event_id)
		VALUES (?, ?, ?,
		        (SELECT COALESCE(MAX(command_seq), 0) + 1 FROM task_commands WHERE execution_id = ?),
		        ?, ?, '', ?, ?, ?, ?, NULL, 'allowed', ?, ?)
		RETURNING command_seq`,
		domain.NewID(), scope.TaskID, scope.ExecutionID, scope.ExecutionID,
		report.Tool, redactedCommand, report.ExitCode, redactedOutput,
		startedAt, finishedAt, domain.FormatTime(now), report.ClientEventID,
	).Scan(&commandSeq)
	if err != nil {
		return nil, fmt.Errorf("insert command for execution %s: %w", scope.ExecutionID, err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit worker command: %w", err)
	}
	return &WorkerCommandResult{CommandSeq: commandSeq, Created: true}, nil
}

// validateWorkerLogEntries 校验整批日志。
func validateWorkerLogEntries(entries []WorkerLogEntry) error {
	if len(entries) == 0 {
		return fmt.Errorf("%w: logs must not be empty", ErrInvalidReport)
	}
	if len(entries) > MaxWorkerLogBatch {
		return fmt.Errorf("%w: at most %d logs per batch", ErrInvalidReport, MaxWorkerLogBatch)
	}
	for index, entry := range entries {
		if err := validateClientEventID(entry.ClientEventID); err != nil {
			return fmt.Errorf("%w: logs[%d].%v", ErrInvalidReport, index, err)
		}
		if _, ok := workerLogLevels[entry.Level]; !ok {
			return fmt.Errorf("%w: logs[%d].level %q is not allowed",
				ErrInvalidReport, index, entry.Level)
		}
		if strings.TrimSpace(entry.Content) == "" {
			return fmt.Errorf("%w: logs[%d].content must not be empty", ErrInvalidReport, index)
		}
		if utf8.RuneCountInString(entry.Content) > MaxLogContentRunes {
			return fmt.Errorf("%w: logs[%d].content exceeds %d characters",
				ErrInvalidReport, index, MaxLogContentRunes)
		}
	}
	return nil
}

// validateWorkerStepUpdate 校验一次步骤上报。
func validateWorkerStepUpdate(update WorkerStepUpdate) error {
	if update.StepIndex < 1 || update.StepIndex > MaxStepIndex {
		return fmt.Errorf("%w: step_index must be between 1 and %d",
			ErrInvalidReport, MaxStepIndex)
	}
	if _, ok := workerStepStatusRank[update.Status]; !ok {
		return fmt.Errorf("%w: step status %q is not allowed", ErrInvalidReport, update.Status)
	}
	if strings.TrimSpace(update.StepName) == "" {
		return fmt.Errorf("%w: step_name must not be empty", ErrInvalidReport)
	}
	if utf8.RuneCountInString(update.StepName) > MaxStepNameRunes {
		return fmt.Errorf("%w: step_name exceeds %d characters",
			ErrInvalidReport, MaxStepNameRunes)
	}
	if utf8.RuneCountInString(update.Result) > MaxStepResultRunes {
		return fmt.Errorf("%w: result exceeds %d characters",
			ErrInvalidReport, MaxStepResultRunes)
	}
	return nil
}

// validateWorkerCommandReport 校验一条命令记录。
func validateWorkerCommandReport(report WorkerCommandReport) error {
	if err := validateClientEventID(report.ClientEventID); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidReport, err)
	}
	if strings.TrimSpace(report.Tool) == "" {
		return fmt.Errorf("%w: tool must not be empty", ErrInvalidReport)
	}
	if utf8.RuneCountInString(report.Tool) > MaxCommandToolRunes {
		return fmt.Errorf("%w: tool exceeds %d characters", ErrInvalidReport, MaxCommandToolRunes)
	}
	if strings.TrimSpace(report.Command) == "" {
		return fmt.Errorf("%w: command must not be empty", ErrInvalidReport)
	}
	if utf8.RuneCountInString(report.Command) > MaxCommandRunes {
		return fmt.Errorf("%w: command exceeds %d characters", ErrInvalidReport, MaxCommandRunes)
	}
	if utf8.RuneCountInString(report.OutputExcerpt) > MaxCommandOutputRunes {
		return fmt.Errorf("%w: output_excerpt exceeds %d characters",
			ErrInvalidReport, MaxCommandOutputRunes)
	}
	if report.ExitCode != nil &&
		(*report.ExitCode < MinCommandExitCode || *report.ExitCode > MaxCommandExitCode) {
		return fmt.Errorf("%w: exit_code must be between %d and %d",
			ErrInvalidReport, MinCommandExitCode, MaxCommandExitCode)
	}
	if report.StartedAt != nil && report.FinishedAt != nil &&
		report.FinishedAt.Before(*report.StartedAt) {
		return fmt.Errorf("%w: finished_at must not be before started_at", ErrInvalidReport)
	}
	return nil
}

// validateClientEventID 校验幂等键：必填、去空白后非空、长度受限。
func validateClientEventID(clientEventID string) error {
	if clientEventID == "" || strings.TrimSpace(clientEventID) == "" {
		return errors.New("client_event_id is required")
	}
	if clientEventID != strings.TrimSpace(clientEventID) {
		return errors.New("client_event_id must not contain surrounding whitespace")
	}
	if utf8.RuneCountInString(clientEventID) > MaxClientEventIDRunes {
		return fmt.Errorf("client_event_id exceeds %d characters", MaxClientEventIDRunes)
	}
	return nil
}

func isTerminalStepStatus(status string) bool {
	return workerStepStatusRank[status] >= 2
}

func sameExitCode(existing sql.NullInt64, reported *int) bool {
	if reported == nil {
		return !existing.Valid
	}
	return existing.Valid && int(existing.Int64) == *reported
}

// nullableStringArgument 把 sql.NullString 转成数据库参数（NULL 或字符串）。
func nullableStringArgument(value sql.NullString) any {
	if !value.Valid {
		return nil
	}
	return value.String
}
