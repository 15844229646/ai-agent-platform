package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// 审批领域错误。HTTP 层按这些值映射 400/404/409。
var (
	// ErrApprovalNotFound 表示审批不存在，或不属于指定执行轮次。
	ErrApprovalNotFound = errors.New("approval not found")
	// ErrInvalidApprovalInput 表示审批参数不合法。
	ErrInvalidApprovalInput = errors.New("invalid approval input")
	// ErrApprovalAlreadyDecided 表示审批已进入终态，不能再决策。
	ErrApprovalAlreadyDecided = errors.New("approval already decided")
	// ErrApprovalExpired 表示审批已过期。
	ErrApprovalExpired = errors.New("approval expired")
	// ErrApprovalConflict 表示同一 external_request_id 对应了不同请求内容。
	ErrApprovalConflict = errors.New("approval external request conflicts with an existing approval")
	// ErrApprovalExecutionInactive 表示执行轮次已失效，不能发起或决策审批。
	ErrApprovalExecutionInactive = errors.New("execution is not active")
)

// 审批列表与长轮询的边界。
const (
	DefaultApprovalListLimit = 50
	MaxApprovalListLimit     = 200

	DefaultApprovalWaitSeconds = 25
	MaxApprovalWaitSeconds     = 60

	// U1: timeout <= lease. Default 300, max 1800; worker path converges to min(300, lease).
	defaultApprovalTimeoutSeconds = 300
	maxApprovalTimeoutSeconds     = 1800

	maxApprovalActionLength      = 500
	maxApprovalDescriptionLength = 4000
	maxApprovalActorLength       = 200
	maxApprovalNoteLength        = 2000

	// approvalWaitFallback 是长轮询的兜底复查间隔。
	// 决策/过期会主动唤醒；外部取消路径（回收、释放）目前不逐一通知，
	// 用 2 秒兜底复查保证最终能看到数据库状态，且不是高频轮询。
	approvalWaitFallback = 2 * time.Second
)

// approvalStatuses 是 task_approvals.status 的合法取值。
var approvalStatuses = []string{"pending", "approved", "rejected", "expired", "cancelled"}

func isValidApprovalStatus(status string) bool {
	for _, candidate := range approvalStatuses {
		if candidate == status {
			return true
		}
	}
	return false
}

func isValidApprovalRiskLevel(level string) bool {
	return level == "low" || level == "medium" || level == "high"
}

func isValidApprovalSource(source string) bool {
	return source == "opencode_permission" || source == "worker_scanner" || source == "hub"
}

// redactApprovalRecord 对响应内容做脱敏；数据库原文不变。
//
// Action / Description / DecisionNote 是自由文本，可能夹带 Token；
// 脱敏只影响返回给调用方的记录。审计 details 不记录这些文本。
func redactApprovalRecord(record *ApprovalRecord) {
	record.Action = security.Redact(record.Action)
	record.Description = security.Redact(record.Description)
	record.DecisionNote = security.Redact(record.DecisionNote)
}

// ApprovalRecord 是 task_approvals 的一行，供领域与 HTTP 层使用。
//
// 不含冗余 task_id；归属由 ExecutionScope 决定。
type ApprovalRecord struct {
	ID                string
	ExecutionID       string
	Action            string
	Description       string
	RiskLevel         string
	Status            string
	Source            string
	ExternalRequestID string
	RequestedBy       string
	DecidedBy         string
	DecisionNote      string
	DecidedAt         *time.Time
	DeliveredAt       *time.Time
	ReplyConfirmedAt  *time.Time
	ReplyStatus       string
	ExpiresAt         time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time

	// taskIDForInsert 只在创建时用于写库；不属于公开字段。
	taskIDForInsert string
}

// CreateApprovalInput 是创建审批请求的输入。
type CreateApprovalInput struct {
	Action            string
	Description       string
	RiskLevel         string
	Source            string
	ExternalRequestID string
	RequestedBy       string
	TimeoutSeconds    int
}

// ApprovalListResult 是审批列表与总数。
type ApprovalListResult struct {
	Items []ApprovalRecord
	Total int
}

// approvalStore 封装 task_approvals 的读写，绑定到 executor（读）或显式 tx（写）。
type approvalStore struct {
	executor taskQueryer
}

func newApprovalStore(executor taskQueryer) *approvalStore {
	return &approvalStore{executor: executor}
}

const approvalColumns = `
	id, execution_id, action, description, risk_level, status, source,
	external_request_id, requested_by, decided_by, decision_note,
	decided_at, delivered_at, reply_confirmed_at, reply_status,
	expires_at, created_at, updated_at`

func scanApprovalRecord(scanner interface {
	Scan(dest ...any) error
}) (ApprovalRecord, error) {
	var record ApprovalRecord
	var decidedAt, deliveredAt, replyConfirmedAt sql.NullString
	var expiresAt, createdAt, updatedAt string

	if err := scanner.Scan(
		&record.ID, &record.ExecutionID, &record.Action, &record.Description,
		&record.RiskLevel, &record.Status, &record.Source,
		&record.ExternalRequestID, &record.RequestedBy, &record.DecidedBy,
		&record.DecisionNote, &decidedAt, &deliveredAt, &replyConfirmedAt,
		&record.ReplyStatus, &expiresAt, &createdAt, &updatedAt,
	); err != nil {
		return ApprovalRecord{}, err
	}

	var err error
	if record.DecidedAt, err = nullableTimeFromNullString(decidedAt); err != nil {
		return ApprovalRecord{}, fmt.Errorf("parse approval decided_at: %w", err)
	}
	if record.DeliveredAt, err = nullableTimeFromNullString(deliveredAt); err != nil {
		return ApprovalRecord{}, fmt.Errorf("parse approval delivered_at: %w", err)
	}
	if record.ReplyConfirmedAt, err = nullableTimeFromNullString(replyConfirmedAt); err != nil {
		return ApprovalRecord{}, fmt.Errorf("parse approval reply_confirmed_at: %w", err)
	}
	if record.ExpiresAt, err = domain.ParseTime(expiresAt); err != nil {
		return ApprovalRecord{}, fmt.Errorf("parse approval expires_at: %w", err)
	}
	if record.CreatedAt, err = domain.ParseTime(createdAt); err != nil {
		return ApprovalRecord{}, fmt.Errorf("parse approval created_at: %w", err)
	}
	if record.UpdatedAt, err = domain.ParseTime(updatedAt); err != nil {
		return ApprovalRecord{}, fmt.Errorf("parse approval updated_at: %w", err)
	}
	return record, nil
}

// FindInExecution 按 (execution_id, id) 读取审批；不存在返回 ErrApprovalNotFound。
func (store *approvalStore) FindInExecution(
	ctx context.Context, executionID, approvalID string,
) (*ApprovalRecord, error) {
	row := store.executor.QueryRowContext(ctx, `
		SELECT `+approvalColumns+`
		  FROM task_approvals
		 WHERE id = ? AND execution_id = ?`, approvalID, executionID)

	record, err := scanApprovalRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: approval %s", ErrApprovalNotFound, approvalID)
	}
	if err != nil {
		return nil, fmt.Errorf("find approval %s: %w", approvalID, err)
	}
	return &record, nil
}

// FindByExternalRequest 按 (execution_id, external_request_id) 读取；不存在返回 (nil, nil)。
func (store *approvalStore) FindByExternalRequest(
	ctx context.Context, executionID, externalRequestID string,
) (*ApprovalRecord, error) {
	row := store.executor.QueryRowContext(ctx, `
		SELECT `+approvalColumns+`
		  FROM task_approvals
		 WHERE execution_id = ? AND external_request_id = ?`,
		executionID, externalRequestID)

	record, err := scanApprovalRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find approval by external request: %w", err)
	}
	return &record, nil
}

// FindByID 按主键读取审批；不存在返回 (nil, nil)。
func (store *approvalStore) FindByID(
	ctx context.Context, approvalID string,
) (*ApprovalRecord, error) {
	row := store.executor.QueryRowContext(ctx, `
		SELECT `+approvalColumns+`
		  FROM task_approvals
		 WHERE id = ?`, approvalID)

	record, err := scanApprovalRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find approval %s: %w", approvalID, err)
	}
	return &record, nil
}

// ExecutionState 返回审批归属校验所需的项目与执行轮次状态。
func (store *approvalStore) ExecutionState(
	ctx context.Context, executionID string,
) (projectStatus, executionStatus string, err error) {
	err = store.executor.QueryRowContext(ctx, `
		SELECT projects.status, task_executions.status
		  FROM task_executions
		  JOIN tasks ON tasks.id = task_executions.task_id
		  JOIN projects ON projects.id = tasks.project_id
		 WHERE task_executions.id = ?`, executionID).
		Scan(&projectStatus, &executionStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("%w: execution %s", domain.ErrNotFound, executionID)
	}
	if err != nil {
		return "", "", fmt.Errorf("load execution state %s: %w", executionID, err)
	}
	return projectStatus, executionStatus, nil
}

// Insert 在事务内创建审批记录。唯一约束冲突由调用方处理。
func (store *approvalStore) Insert(
	ctx context.Context, tx *sql.Tx, record ApprovalRecord,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_approvals
			(id, task_id, execution_id, action, description, risk_level,
			 status, source, external_request_id, requested_by, decided_by,
			 decision_note, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?, ?, ?)`,
		record.ID, record.taskIDForInsert, record.ExecutionID, record.Action,
		record.Description, record.RiskLevel, record.Status, record.Source,
		record.ExternalRequestID, record.RequestedBy,
		domain.FormatTime(record.ExpiresAt),
		domain.FormatTime(record.CreatedAt), domain.FormatTime(record.UpdatedAt))
	if err != nil {
		return fmt.Errorf("insert approval %s: %w", record.ID, err)
	}
	return nil
}

// Decide 执行带条件的决策 UPDATE。
//
// 必须同时满足：审批 pending、属于该 execution、execution 属于该 task/project、
// execution 仍 active。任意条件不满足时 RowsAffected 为 0，由调用方映射错误。
func (store *approvalStore) Decide(
	ctx context.Context, tx *sql.Tx,
	approvalID, executionID, taskID, projectID, decision, decidedBy, note string,
	now time.Time,
) (int64, error) {
	result, err := tx.ExecContext(ctx, `
		UPDATE task_approvals
		   SET status = ?, decided_by = ?, decided_at = ?, decision_note = ?, updated_at = ?
		 WHERE id = ? AND execution_id = ? AND status = 'pending'
		   AND EXISTS (
		       SELECT 1
		         FROM task_executions
		         JOIN tasks ON tasks.id = task_executions.task_id
		         JOIN projects ON projects.id = tasks.project_id
		        WHERE task_executions.id = task_approvals.execution_id
		          AND task_executions.task_id = ?
		          AND tasks.project_id = ?
		          AND task_executions.status = 'active'
		          AND tasks.cancel_requested = 0
		          AND projects.status = 'active'
		          AND (tasks.status = 'waiting_approval' OR task_approvals.source <> 'opencode_permission')
		   )`,
		decision, decidedBy, domain.FormatTime(now), note, domain.FormatTime(now),
		approvalID, executionID, taskID, projectID)
	if err != nil {
		return 0, fmt.Errorf("decide approval %s: %w", approvalID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("decide approval rows %s: %w", approvalID, err)
	}
	return affected, nil
}

// ExpireIfDue 只在 pending 且已到过期时间时转为 expired。
func (store *approvalStore) ExpireIfDue(
	ctx context.Context, tx *sql.Tx, approvalID, executionID, note string, now time.Time,
) (int64, error) {
	result, err := tx.ExecContext(ctx, `
		UPDATE task_approvals
		   SET status = 'expired', decided_at = ?, decision_note = ?, updated_at = ?
		 WHERE id = ? AND execution_id = ? AND status = 'pending'
		   AND expires_at <= ?`,
		domain.FormatTime(now), note, domain.FormatTime(now),
		approvalID, executionID, domain.FormatTime(now))
	if err != nil {
		return 0, fmt.Errorf("expire approval %s: %w", approvalID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("expire approval rows %s: %w", approvalID, err)
	}
	return affected, nil
}

// ListByExecution 按状态筛选并分页读取审批，排序 created_at DESC, id DESC。
func (store *approvalStore) ListByExecution(
	ctx context.Context, executionID, status string, limit, offset int,
) ([]ApprovalRecord, error) {
	if limit <= 0 {
		limit = DefaultApprovalListLimit
	}
	if limit > MaxApprovalListLimit {
		limit = MaxApprovalListLimit
	}
	if offset < 0 {
		offset = 0
	}

	query := `SELECT ` + approvalColumns + ` FROM task_approvals WHERE execution_id = ?`
	arguments := make([]any, 0, 4)
	arguments = append(arguments, executionID)
	if status != "" {
		query += ` AND status = ?`
		arguments = append(arguments, status)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	arguments = append(arguments, limit, offset)

	rows, err := store.executor.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, fmt.Errorf("list approvals for execution %s: %w", executionID, err)
	}
	defer rows.Close()

	records := make([]ApprovalRecord, 0, limit)
	for rows.Next() {
		record, scanErr := scanApprovalRecord(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan approval row: %w", scanErr)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate approvals: %w", err)
	}
	return records, nil
}

// CountByExecution 使用与 ListByExecution 相同的筛选条件。
func (store *approvalStore) CountByExecution(
	ctx context.Context, executionID, status string,
) (int, error) {
	query := `SELECT COUNT(*) FROM task_approvals WHERE execution_id = ?`
	arguments := make([]any, 0, 2)
	arguments = append(arguments, executionID)
	if status != "" {
		query += ` AND status = ?`
		arguments = append(arguments, status)
	}

	var total int
	if err := store.executor.QueryRowContext(ctx, query, arguments...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count approvals for execution %s: %w", executionID, err)
	}
	return total, nil
}

// revertTaskFromWaitingTx 在审批过期且无残余 pending 时把任务从 waiting_approval 回到 running（同一事务）。
// 只对真正处于 waiting_approval 的任务生效；不强行改动其他状态。
func revertTaskFromWaitingTx(
	ctx context.Context, tx *sql.Tx, taskID, executionID string, now time.Time,
) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		   SET status = 'running', updated_at = ?
		 WHERE id = ? AND status = 'waiting_approval'
		   AND NOT EXISTS (
		       SELECT 1 FROM task_approvals
		        WHERE execution_id = ? AND status = 'pending'
		   )`,
		domain.FormatTime(now), taskID, executionID); err != nil {
		return fmt.Errorf("revert task %s from waiting approval: %w", taskID, err)
	}
	return nil
}

// cancelPendingApprovalsTx 在一个写事务内取消该轮次的 pending 审批，并写审计。
//
// 返回前完成审计插入；任何一步失败都会让整个事务回滚。
func cancelPendingApprovalsTx(
	ctx context.Context, tx *sql.Tx, executionID, reason string, now time.Time,
) error {
	rows, err := tx.QueryContext(ctx, `
		UPDATE task_approvals
		   SET status = 'cancelled',
		       decided_at = ?,
		       decision_note = ?,
		       updated_at = ?
		 WHERE execution_id = ? AND status = 'pending'
		 RETURNING id, task_id`,
		domain.FormatTime(now), reason, domain.FormatTime(now), executionID)
	if err != nil {
		return fmt.Errorf("cancel pending approvals: %w", err)
	}

	type cancelledApproval struct {
		approvalID string
		taskID     string
	}
	cancelled := make([]cancelledApproval, 0, 4)
	for rows.Next() {
		var item cancelledApproval
		if err := rows.Scan(&item.approvalID, &item.taskID); err != nil {
			rows.Close()
			return fmt.Errorf("scan cancelled approval: %w", err)
		}
		cancelled = append(cancelled, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate cancelled approvals: %w", err)
	}
	rows.Close()

	for _, item := range cancelled {
		if err := insertAuditEvent(ctx, tx, auditEventInput{
			Action:      "approval.cancelled",
			Actor:       "system",
			TargetType:  "approval",
			TargetID:    item.approvalID,
			TaskID:      item.taskID,
			ExecutionID: executionID,
			Details:     map[string]any{"status": "cancelled", "reason": reason},
		}, now); err != nil {
			return err
		}
	}
	return nil
}

// 审批长轮询的订阅/唤醒实现。
//
// 与全局 event.Bus 解耦：Bus 在订阅者缓冲满时会丢弃事件，
// 而审批结论不能依赖「事件必达」；这里只做唤醒，最终状态始终读库确认。

func (service *Service) subscribeApproval(approvalID string) (<-chan struct{}, func()) {
	channel := make(chan struct{})

	service.approvalWaitersMu.Lock()
	waiters := service.approvalWaiters[approvalID]
	if waiters == nil {
		waiters = make(map[chan struct{}]struct{})
		service.approvalWaiters[approvalID] = waiters
	}
	waiters[channel] = struct{}{}
	service.approvalWaitersMu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			service.approvalWaitersMu.Lock()
			defer service.approvalWaitersMu.Unlock()
			current, ok := service.approvalWaiters[approvalID]
			if !ok {
				// 已被 notify 关闭并移出表
				return
			}
			if _, exists := current[channel]; !exists {
				return
			}
			delete(current, channel)
			if len(current) == 0 {
				delete(service.approvalWaiters, approvalID)
			}
			close(channel)
		})
	}
	return channel, unsubscribe
}

func (service *Service) notifyApprovalChanged(approvalID string) {
	service.approvalWaitersMu.Lock()
	waiters := service.approvalWaiters[approvalID]
	delete(service.approvalWaiters, approvalID)
	service.approvalWaitersMu.Unlock()

	for channel := range waiters {
		close(channel)
	}
}

// CreateApproval 在执行轮次下创建审批请求（控制台路径，不查租约到期；执行轮次 active 由内部校验）。
func (service *Service) CreateApproval(
	ctx context.Context, projectID, taskID, executionID string,
	input CreateApprovalInput,
) (*ApprovalRecord, bool, error) {
	return service.createApprovalInternal(ctx, projectID, taskID, executionID, input, false)
}

// createApprovalInternal 是创建唯一实现。requireLease 时在同一 WriteTx 内追加 lease_expires_at > now 谓词，
// 使 Worker 写权校验（A1）与插入同事务，不存在校验后租约过期的 TOCTOU 窗口。
//
// 事务内顺序：Scope 校验 → 项目/执行状态检查 → 幂等插入 → 审计。
// external_request_id 非空时，同一 execution 内的重复请求返回原记录；
// 内容不一致返回 ErrApprovalConflict。
func (service *Service) createApprovalInternal(
	ctx context.Context, projectID, taskID, executionID string,
	input CreateApprovalInput, requireLease bool,
) (*ApprovalRecord, bool, error) {
	return service.createApprovalInternalWorker(ctx, projectID, taskID, executionID, input, requireLease, nil)
}

// createApprovalInternalWorker 在同一 WriteTx 内先执行可选 Worker 校验
// （身份/Claim Token/active/lease/cancel），再做 Scope 与插入，消除校验后窗口。
func (service *Service) createApprovalInternalWorker(
	ctx context.Context, projectID, taskID, executionID string,
	input CreateApprovalInput, requireLease bool,
	workerVerify func(ctx context.Context, tx *sql.Tx, now time.Time) (string, string, time.Time, error),
) (*ApprovalRecord, bool, error) {
	action := strings.TrimSpace(input.Action)
	if action == "" {
		return nil, false, fmt.Errorf("%w: action must not be empty", ErrInvalidApprovalInput)
	}
	if len([]rune(action)) > maxApprovalActionLength {
		return nil, false, fmt.Errorf("%w: action exceeds %d characters",
			ErrInvalidApprovalInput, maxApprovalActionLength)
	}
	description := strings.TrimSpace(input.Description)
	if len([]rune(description)) > maxApprovalDescriptionLength {
		return nil, false, fmt.Errorf("%w: description exceeds %d characters",
			ErrInvalidApprovalInput, maxApprovalDescriptionLength)
	}
	requestedBy := strings.TrimSpace(input.RequestedBy)
	if requestedBy == "" {
		requestedBy = "unknown"
	}
	if len([]rune(requestedBy)) > maxApprovalActorLength {
		return nil, false, fmt.Errorf("%w: requested_by exceeds %d characters",
			ErrInvalidApprovalInput, maxApprovalActorLength)
	}
	externalRequestID := strings.TrimSpace(input.ExternalRequestID)
	if len([]rune(externalRequestID)) > maxApprovalActorLength {
		return nil, false, fmt.Errorf("%w: external_request_id exceeds %d characters",
			ErrInvalidApprovalInput, maxApprovalActorLength)
	}

	riskLevel := strings.TrimSpace(input.RiskLevel)
	if riskLevel == "" {
		riskLevel = "medium"
	}
	if !isValidApprovalRiskLevel(riskLevel) {
		return nil, false, fmt.Errorf("%w: risk_level must be low, medium or high",
			ErrInvalidApprovalInput)
	}
	source := strings.TrimSpace(input.Source)
	if source == "" {
		source = "opencode_permission"
	}
	if !isValidApprovalSource(source) {
		return nil, false, fmt.Errorf("%w: source must be opencode_permission, worker_scanner or hub",
			ErrInvalidApprovalInput)
	}

	timeoutSeconds := input.TimeoutSeconds
	if timeoutSeconds == 0 {
		timeoutSeconds = defaultApprovalTimeoutSeconds
	}
	if timeoutSeconds < 1 || timeoutSeconds > maxApprovalTimeoutSeconds {
		return nil, false, fmt.Errorf("%w: timeout_seconds must be between 1 and %d",
			ErrInvalidApprovalInput, maxApprovalTimeoutSeconds)
	}

	now := service.now().UTC()
	record := ApprovalRecord{
		ID:                domain.NewID(),
		ExecutionID:       executionID,
		Action:            action,
		Description:       description,
		RiskLevel:         riskLevel,
		Status:            "pending",
		Source:            source,
		ExternalRequestID: externalRequestID,
		RequestedBy:       requestedBy,
		ExpiresAt:         now.Add(time.Duration(timeoutSeconds) * time.Second),
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, false, fmt.Errorf("begin approval create transaction: %w", err)
	}
	defer tx.Rollback()

	if workerVerify != nil {
		derivedProjectID, derivedTaskID, derivedLease, verifyErr := workerVerify(ctx, tx, now)
		if verifyErr != nil {
			return nil, false, verifyErr
		}
		projectID = derivedProjectID
		taskID = derivedTaskID
		_ = derivedLease
	}

	if _, err := service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID); err != nil {
		return nil, false, err
	}

	approvals := newApprovalStore(tx)
	projectStatus, executionStatus, err := approvals.ExecutionState(ctx, executionID)
	if err != nil {
		return nil, false, err
	}
	if projectStatus != "active" {
		return nil, false, fmt.Errorf("%w: project %s is %s",
			ErrProjectNotActive, projectID, projectStatus)
	}
	if executionStatus != string(StatusActive) {
		return nil, false, fmt.Errorf("%w: execution %s is %s",
			ErrApprovalExecutionInactive, executionID, executionStatus)
	}

	if requireLease {
		var leaseExpiresAt string
		if err := tx.QueryRowContext(ctx,
			`SELECT lease_expires_at FROM task_executions WHERE id = ?`, executionID).Scan(&leaseExpiresAt); err != nil {
			return nil, false, fmt.Errorf("load execution lease %s: %w", executionID, err)
		}
		leaseExpiry, err := domain.ParseTime(leaseExpiresAt)
		if err != nil {
			return nil, false, fmt.Errorf("parse execution lease %s: %w", executionID, err)
		}
		if !leaseExpiry.After(now) {
			return nil, false, fmt.Errorf("%w: execution %s", domain.ErrLeaseExpired, executionID)
		}
		// U1 以剩余租约为准（不是配置总时长）：expires_at = now + effective 必须 <= lease_expires_at。
		// now 在本事务开头取一次，leaseExpiry 与 ExpiresAt 用同一时间基准；
		// 本检查在 WriteTx 内、Insert 前，续租/过期并发写被写事务串行化，不存在检查后窗口。
		remainingSeconds := int64(leaseExpiry.Sub(now) / time.Second)
		effectiveTimeoutSeconds := int64(timeoutSeconds)
		if input.TimeoutSeconds == 0 {
			effectiveTimeoutSeconds = int64(defaultApprovalTimeoutSeconds)
			if remainingSeconds < effectiveTimeoutSeconds {
				effectiveTimeoutSeconds = remainingSeconds
			}
		} else if int64(input.TimeoutSeconds) > remainingSeconds {
			return nil, false, fmt.Errorf("%w: timeout_seconds %d exceeds remaining lease %ds",
				ErrInvalidApprovalInput, input.TimeoutSeconds, remainingSeconds)
		}
		if effectiveTimeoutSeconds < 1 {
			return nil, false, fmt.Errorf("%w: execution %s", domain.ErrLeaseExpired, executionID)
		}
		record.ExpiresAt = now.Add(time.Duration(effectiveTimeoutSeconds) * time.Second)
	}

	// Single-pending guard for opencode_permission: a second pending in same execution is 409.
	// Recovery from race: fall through to INSERT to surface unique-violation idempotency/conflict semantics.
	if source == "opencode_permission" {
		var pendingCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM task_approvals WHERE execution_id = ? AND status = 'pending'`,
			executionID).Scan(&pendingCount); err != nil {
			return nil, false, fmt.Errorf("count pending approvals: %w", err)
		}
		if pendingCount > 0 {
			// Same external_request_id + same content is idempotent replay, not a conflict.
			if externalRequestID != "" {
				existing, findErr := approvals.FindByExternalRequest(ctx, executionID, externalRequestID)
				if findErr != nil {
					return nil, false, findErr
				}
				if existing != nil && sameApprovalContent(*existing, action, description, riskLevel, source) {
					redactApprovalRecord(existing)
					return existing, false, nil
				}
			}
			return nil, false, fmt.Errorf("%w: execution %s already has a pending approval",
				ErrApprovalConflict, executionID)
		}
	}
	if source == "opencode_permission" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			   SET status = 'waiting_approval', updated_at = ?
			 WHERE id = ? AND status = 'running'`,
			domain.FormatTime(now), taskID); err != nil {
			return nil, false, fmt.Errorf("move task to waiting approval: %w", err)
		}
	}

	record.taskIDForInsert = taskID
	err = approvals.Insert(ctx, tx, record)
	if err != nil {
		if isUniqueViolation(err) && externalRequestID != "" {
			existing, findErr := approvals.FindByExternalRequest(ctx, executionID, externalRequestID)
			if findErr != nil {
				return nil, false, findErr
			}
			if existing != nil && sameApprovalContent(*existing, action, description, riskLevel, source) {
				// 幂等命中：不写新记录、不写审计，直接返回原审批
				redactApprovalRecord(existing)
				return existing, false, nil
			}
			return nil, false, fmt.Errorf("%w: external_request_id %s",
				ErrApprovalConflict, externalRequestID)
		}
		return nil, false, err
	}

	if err := insertAuditEvent(ctx, tx, auditEventInput{
		Action:      "approval.created",
		Actor:       requestedBy,
		TargetType:  "approval",
		TargetID:    record.ID,
		TaskID:      taskID,
		ExecutionID: executionID,
		Details:     map[string]any{"status": "pending", "risk_level": riskLevel, "source": source},
	}, now); err != nil {
		return nil, false, err
	}

	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit approval create: %w", err)
	}
	redactApprovalRecord(&record)
	return &record, true, nil
}

func sameApprovalContent(
	existing ApprovalRecord, action, description, riskLevel, source string,
) bool {
	return existing.Action == action &&
		existing.Description == description &&
		existing.RiskLevel == riskLevel &&
		existing.Source == source
}

// ListApprovals 返回执行轮次下的审批列表。
func (service *Service) ListApprovals(
	ctx context.Context, projectID, taskID, executionID, status string, limit, offset int,
) (*ApprovalListResult, error) {
	if status != "" && !isValidApprovalStatus(status) {
		return nil, fmt.Errorf("%w: unknown approval status %q", ErrInvalidApprovalInput, status)
	}

	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin approval list transaction: %w", err)
	}
	defer tx.Rollback()

	scope, err := service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID)
	if err != nil {
		return nil, err
	}

	approvals := newApprovalStore(tx)
	items, err := approvals.ListByExecution(ctx, scope.ExecutionID, status, limit, offset)
	if err != nil {
		return nil, err
	}
	total, err := approvals.CountByExecution(ctx, scope.ExecutionID, status)
	if err != nil {
		return nil, err
	}
	for index := range items {
		redactApprovalRecord(&items[index])
	}
	return &ApprovalListResult{Items: items, Total: total}, nil
}

// GetApproval 返回指定执行轮次下的审批详情。
func (service *Service) GetApproval(
	ctx context.Context, projectID, taskID, executionID, approvalID string,
) (*ApprovalRecord, error) {
	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin approval detail transaction: %w", err)
	}
	defer tx.Rollback()

	scope, err := service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID)
	if err != nil {
		return nil, err
	}
	record, err := newApprovalStore(tx).FindInExecution(ctx, scope.ExecutionID, approvalID)
	if err != nil {
		return nil, err
	}
	redactApprovalRecord(record)
	return record, nil
}

// DecideApproval 批准或拒绝一个 pending 审批。
//
// 决策由条件 UPDATE 完成：审批 pending、属于该 execution、execution 属于
// 该 task/project 且仍 active。决策与审计在同一事务内提交。
func (service *Service) DecideApproval(
	ctx context.Context, projectID, taskID, executionID, approvalID, decision, decidedBy, note string,
) (*ApprovalRecord, error) {
	if decision != "approved" && decision != "rejected" {
		return nil, fmt.Errorf("%w: decision must be approved or rejected", ErrInvalidApprovalInput)
	}
	decidedBy = strings.TrimSpace(decidedBy)
	if decidedBy == "" {
		decidedBy = "user:local"
	}
	if len([]rune(decidedBy)) > maxApprovalActorLength {
		return nil, fmt.Errorf("%w: decided_by exceeds %d characters",
			ErrInvalidApprovalInput, maxApprovalActorLength)
	}
	note = strings.TrimSpace(note)
	if len([]rune(note)) > maxApprovalNoteLength {
		return nil, fmt.Errorf("%w: note exceeds %d characters",
			ErrInvalidApprovalInput, maxApprovalNoteLength)
	}

	now := service.now().UTC()

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin approval decision transaction: %w", err)
	}
	defer tx.Rollback()

	scope, err := service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID)
	if err != nil {
		return nil, err
	}

	approvals := newApprovalStore(tx)
	record, err := approvals.FindInExecution(ctx, scope.ExecutionID, approvalID)
	if err != nil {
		return nil, err
	}
	if record.Status != "pending" {
		return nil, fmt.Errorf("%w: approval status is %s", ErrApprovalAlreadyDecided, record.Status)
	}

	if !record.ExpiresAt.After(now) {
		affected, expireErr := approvals.ExpireIfDue(
			ctx, tx, approvalID, scope.ExecutionID, "approval expired", now)
		if expireErr != nil {
			return nil, expireErr
		}
		if affected == 0 {
			return nil, fmt.Errorf("%w: approval changed concurrently", ErrApprovalAlreadyDecided)
		}
		if err := insertAuditEvent(ctx, tx, auditEventInput{
			Action:      "approval.expired",
			Actor:       "system",
			TargetType:  "approval",
			TargetID:    approvalID,
			TaskID:      taskID,
			ExecutionID: executionID,
			Details:     map[string]any{"status": "expired"},
		}, now); err != nil {
			return nil, err
		}
		if err := revertTaskFromWaitingTx(ctx, tx, scope.TaskID, scope.ExecutionID, now); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit approval expiry: %w", err)
		}
		service.notifyApprovalChanged(approvalID)
		return nil, fmt.Errorf("%w: approval %s", ErrApprovalExpired, approvalID)
	}

	affected, err := approvals.Decide(
		ctx, tx, approvalID, scope.ExecutionID, taskID, projectID,
		decision, decidedBy, note, now)
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		currentRecord, findErr := approvals.FindInExecution(ctx, scope.ExecutionID, approvalID)
		if findErr == nil && currentRecord.Status != "pending" {
			return nil, fmt.Errorf("%w: approval status is %s", ErrApprovalAlreadyDecided, currentRecord.Status)
		}
		projectStatus, executionStatus, stateErr := approvals.ExecutionState(ctx, scope.ExecutionID)
		if stateErr == nil {
			if executionStatus != string(StatusActive) {
				return nil, fmt.Errorf("%w: execution %s is %s",
					ErrApprovalExecutionInactive, executionID, executionStatus)
			}
			if projectStatus != "active" {
				return nil, fmt.Errorf("%w: project %s is %s",
					ErrProjectNotActive, projectID, projectStatus)
			}
		}
		var cancelRequested int
		if loadErr := tx.QueryRowContext(ctx,
			`SELECT cancel_requested FROM tasks WHERE id = ?`, scope.TaskID).Scan(&cancelRequested); loadErr == nil && cancelRequested == 1 {
			return nil, fmt.Errorf("%w: task %s", domain.ErrCancelRequested, scope.TaskID)
		}
		return nil, fmt.Errorf("%w: approval changed concurrently", ErrApprovalAlreadyDecided)
	}

	// State-machine wiring in same tx: approved returns waiting task to running (when no pending left);
	// rejected ends execution and fails task from waiting_approval, never back to pending.
	var taskStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT status FROM tasks WHERE id = ?`, scope.TaskID).Scan(&taskStatus); err != nil {
		return nil, fmt.Errorf("load task status for approval decision: %w", err)
	}
	if decision == "rejected" && taskStatus == string(task.StatusWaitingApproval) {
		if err := service.store.End(ctx, tx, scope.ExecutionID, OutcomeFailed, "approval_rejected", now); err != nil {
			return nil, err
		}
		if err := cancelPendingApprovalsTx(ctx, tx, scope.ExecutionID, "approval rejected", now); err != nil {
			return nil, fmt.Errorf("cancel pending approvals on approval rejection: %w", err)
		}
		if err := markExecutionApprovalsUnknown(ctx, tx, scope.ExecutionID, now); err != nil {
			return nil, fmt.Errorf("mark unconfirmed approvals on approval rejection: %w", err)
		}
		// U2：同轮另有 approved 审批时拒绝不得绕过 Fail-Closed 命名与证据：
		// 任务落 failed(approval_delivery_unknown)，execution 以 approval_delivery_unknown 结束。
		hasApproved, probeErr := hasUnconfirmedApprovedApproval(ctx, tx, scope.ExecutionID)
		if probeErr != nil {
			return nil, fmt.Errorf("probe approved approvals on rejection: %w", probeErr)
		}
		taskErrorCode := "approval_rejected"
		taskErrorMessage := "approval was rejected"
		execEndReason := "approval_rejected"
		if hasApproved {
			taskErrorCode = "approval_delivery_unknown"
			taskErrorMessage = "approved approval was not confirmed before execution ended"
			execEndReason = "approval_delivery_unknown"
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_executions SET outcome = 'failed', end_reason = ?, updated_at = ?
				 WHERE id = ?`,
				execEndReason, domain.FormatTime(now), scope.ExecutionID); err != nil {
				return nil, fmt.Errorf("rewrite execution outcome on rejection fail-closed: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			   SET status = 'failed',
			       error_code = ?,
			       error_message = ?,
			       finished_at = ?,
			       agent_id = NULL,
			       current_execution_id = NULL,
			       updated_at = ?
			 WHERE id = ?`,
			taskErrorCode, taskErrorMessage, domain.FormatTime(now), domain.FormatTime(now), scope.TaskID); err != nil {
			return nil, fmt.Errorf("fail task on approval rejection: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE agents
			   SET status = 'online', current_task_id = NULL, current_execution_id = NULL, updated_at = ?
			 WHERE current_task_id = ?`, domain.FormatTime(now), scope.TaskID); err != nil {
			return nil, fmt.Errorf("reset agent pointer on approval rejection: %w", err)
		}
	}
	if decision == "approved" && taskStatus == string(task.StatusWaitingApproval) {
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			   SET status = 'running', updated_at = ?
			 WHERE id = ? AND status = 'waiting_approval'
			   AND NOT EXISTS (
			       SELECT 1 FROM task_approvals
			        WHERE execution_id = ? AND status = 'pending'
			   )`,
			domain.FormatTime(now), scope.TaskID, scope.ExecutionID); err != nil {
			return nil, fmt.Errorf("return task to running on approval: %w", err)
		}
	}

	auditAction := "approval.approved"
	if decision == "rejected" {
		auditAction = "approval.rejected"
	}
	if err := insertAuditEvent(ctx, tx, auditEventInput{
		Action:      auditAction,
		Actor:       decidedBy,
		TargetType:  "approval",
		TargetID:    approvalID,
		TaskID:      taskID,
		ExecutionID: executionID,
		Details:     map[string]any{"status": decision, "risk_level": record.RiskLevel},
	}, now); err != nil {
		return nil, err
	}

	updated, err := approvals.FindInExecution(ctx, scope.ExecutionID, approvalID)
	if err != nil {
		return nil, err
	}
	redactApprovalRecord(updated)
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit approval decision: %w", err)
	}
	service.notifyApprovalChanged(approvalID)
	return updated, nil
}

// WaitApproval 等待审批进入终态或超时。
//
// 每轮都重新打开短 ReadTx 读状态：订阅 → 读库 → 等待（事件或 2 秒兜底）→ 重读。
// 不存在长时间持有的 SQLite 事务，也不做高频空转。
func (service *Service) WaitApproval(
	ctx context.Context, projectID, taskID, executionID, approvalID string, timeoutSeconds int,
) (*ApprovalRecord, error) {
	if timeoutSeconds <= 0 {
		timeoutSeconds = DefaultApprovalWaitSeconds
	}
	if timeoutSeconds > MaxApprovalWaitSeconds {
		timeoutSeconds = MaxApprovalWaitSeconds
	}
	deadline := time.Now().Add(time.Duration(timeoutSeconds) * time.Second)

	for {
		channel, unsubscribe := service.subscribeApproval(approvalID)

		record, err := service.readApprovalForWait(ctx, projectID, taskID, executionID, approvalID)
		if err != nil {
			unsubscribe()
			return nil, err
		}
		if record.Status != "pending" {
			unsubscribe()
			return record, nil
		}
		if !record.ExpiresAt.After(time.Now()) {
			unsubscribe()
			return service.expireApprovalIfDue(ctx, projectID, taskID, executionID, approvalID)
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			unsubscribe()
			return record, nil
		}
		waitDuration := approvalWaitFallback
		if remaining < waitDuration {
			waitDuration = remaining
		}

		timer := time.NewTimer(waitDuration)
		select {
		case <-channel:
			timer.Stop()
			unsubscribe()
		case <-timer.C:
			unsubscribe()
		case <-ctx.Done():
			timer.Stop()
			unsubscribe()
			return nil, ctx.Err()
		}
	}
}

func (service *Service) readApprovalForWait(
	ctx context.Context, projectID, taskID, executionID, approvalID string,
) (*ApprovalRecord, error) {
	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin approval wait read: %w", err)
	}
	defer tx.Rollback()

	scope, err := service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID)
	if err != nil {
		return nil, err
	}
	record, err := newApprovalStore(tx).FindInExecution(ctx, scope.ExecutionID, approvalID)
	if err != nil {
		return nil, err
	}
	redactApprovalRecord(record)
	return record, nil
}

// expireApprovalIfDue 在写事务内把已到期的 pending 审批转为 expired 并写审计。
func (service *Service) expireApprovalIfDue(
	ctx context.Context, projectID, taskID, executionID, approvalID string,
) (*ApprovalRecord, error) {
	now := service.now().UTC()

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin approval expiry transaction: %w", err)
	}
	defer tx.Rollback()

	scope, err := service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID)
	if err != nil {
		return nil, err
	}

	approvals := newApprovalStore(tx)
	affected, err := approvals.ExpireIfDue(
		ctx, tx, approvalID, scope.ExecutionID, "approval expired", now)
	if err != nil {
		return nil, err
	}
	if affected > 0 {
		if err := insertAuditEvent(ctx, tx, auditEventInput{
			Action:      "approval.expired",
			Actor:       "system",
			TargetType:  "approval",
			TargetID:    approvalID,
			TaskID:      taskID,
			ExecutionID: executionID,
			Details:     map[string]any{"status": "expired"},
		}, now); err != nil {
			return nil, err
		}
	}

	record, err := approvals.FindInExecution(ctx, scope.ExecutionID, approvalID)
	if err != nil {
		return nil, err
	}
	if affected > 0 {
		if err := revertTaskFromWaitingTx(ctx, tx, scope.TaskID, scope.ExecutionID, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit approval expiry: %w", err)
	}
	if affected > 0 {
		service.notifyApprovalChanged(approvalID)
	}
	redactApprovalRecord(record)
	return record, nil
}
