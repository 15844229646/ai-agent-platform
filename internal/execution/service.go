// Package execution 的服务层：领取、续租、释放、完成、失败、回收。
//
// 所有跨表的状态变更都在单事务内完成，事务内只使用 tx。
package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// Publisher 是事件发布的窄接口。
//
// 定义成接口而不是直接依赖 event 包，是为了让本包可单测
// （测试里传一个记录调用的假实现）。
type Publisher interface {
	Publish(eventType string, data any)
}

// Config 是服务运行参数。
type Config struct {
	// LeaseSeconds 是租约时长。心跳间隔必须显著小于它。
	LeaseSeconds int
	// ArtifactsDir 是 Hub 管理 Artifact 文件的根目录，必须由配置决定。
	// 为空时 Artifact 上传/下载接口返回 service_unavailable。
	ArtifactsDir string
}

// Service 提供 execution 的领域操作。
type Service struct {
	db        *sql.DB
	store     *Store
	config    Config
	publisher Publisher
	now       func() time.Time

	// 审批长轮询的进程内唤醒机制。按 approval_id 分组，
	// 与全局 event.Bus 解耦：Bus 在缓冲满时会丢事件，不能作为
	// 「审批结论不丢」的唯一依赖；这里只负责唤醒，最终还是读库确认。
	approvalWaitersMu sync.Mutex
	approvalWaiters   map[string]map[chan struct{}]struct{}
}

// NewService 创建服务。
func NewService(db *sql.DB, config Config, publisher Publisher) *Service {
	if config.LeaseSeconds <= 0 {
		config.LeaseSeconds = 300
	}
	if config.ArtifactsDir != "" {
		// 启动时固化绝对路径，避免运行中 CWD 变化导致同一配置指向不同目录。
		if absolutePath, err := filepath.Abs(config.ArtifactsDir); err == nil {
			config.ArtifactsDir = filepath.Clean(absolutePath)
		}
	}
	if publisher == nil {
		publisher = noopPublisher{}
	}
	return &Service{
		db:        db,
		store:     NewStore(db),
		config:    config,
		publisher: publisher,
		now:       time.Now,

		approvalWaiters: make(map[string]map[chan struct{}]struct{}),
	}
}

// noopPublisher 允许不关心中间事件的调用方（如测试）省略 publisher。
type noopPublisher struct{}

func (noopPublisher) Publish(string, any) {}

// ClaimResult 是领取成功的结果。
type ClaimResult struct {
	TaskID      string
	ExecutionID string
	AttemptNo   int
	// ClaimToken 是明文，只在此处返回一次；数据库只存哈希
	ClaimToken     string
	LeaseExpiresAt time.Time
	Model          string

	// 执行所需的项目/任务信息，只返回给实际领取到该任务的 Worker。
	TaskTitle       string
	TaskDescription string
	ApprovalMode    string
	ReviewNote      string
	ProjectID       string
	ProjectName     string
	RootPath        string
	TestCommand     string
	DefaultBranch   string
}

// Claim 领取一个任务并创建执行轮次。
//
// 流程（单事务，见 docs/architecture.md 5.1）：
//  1. 事务外读 Agent 能力（读操作不必占用写锁）
//  2. 按模型能力筛选候选任务
//  3. 事务内：条件 UPDATE 占位 → INSERT execution → 写 claimed 步骤 → 更新 agent 指针
//  4. Commit 后发布事件
//
// 返回 ErrNoTaskAvailable 表示当前无可领取任务（不是错误）。
func (service *Service) Claim(ctx context.Context, agentID string, supportedModels []string) (*ClaimResult, error) {
	now := service.now().UTC()

	candidate, err := service.findClaimCandidate(ctx, supportedModels)
	if err != nil {
		return nil, err
	}
	if candidate == nil {
		return nil, domain.ErrNoTaskAvailable
	}

	executionID := domain.NewID()
	claimToken, err := generateClaimToken()
	if err != nil {
		return nil, err
	}
	claimTokenHash := hashClaimToken(claimToken)
	leaseExpiresAt := now.Add(time.Duration(service.config.LeaseSeconds) * time.Second)

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin claim transaction: %w", err)
	}
	defer tx.Rollback()

	// 1) 条件占位。
	//
	// 关键：必须用 RETURNING 取回「本次递增后」的真实 attempt_count，
	// 不能用事务外 findClaimCandidate 读到的旧值。
	//
	// 原因：两个 Worker 可能都读到 attempt_count=0，各自算出的 attemptNo 都是 1；
	// 若前一个领完又释放、后一个再领，就会用同一个 attempt_no 插入两次，
	// 撞上 ux_task_executions_attempt 唯一索引。
	//
	// project 状态的 EXISTS 是「领取授权」的最终判定：
	// findClaimCandidate 是事务外读取，候选选出后项目可能被归档（TOCTOU）。
	// 这里与状态占位在同一条 UPDATE 里检查，归档事务一旦提交，
	// 本事务必然看到 archived 并返回 0 行——不会出现「先读 active 再领取」的窗口。
	var incrementedAttempt int
	var assignedStatus string
	err = tx.QueryRowContext(ctx, `
		UPDATE tasks
		   SET status = 'claimed',
		       agent_id = ?,
		       current_execution_id = ?,
		       attempt_count = attempt_count + 1,
		       claimed_at = ?,
		       updated_at = ?
		 WHERE id = ?
		   AND status = 'pending'
		   AND cancel_requested = 0
		   AND EXISTS (
		       SELECT 1
		         FROM projects
		        WHERE projects.id = tasks.project_id
		          AND projects.status = 'active'
		   )
		RETURNING attempt_count, status`,
		agentID, executionID,
		domain.FormatTime(now), domain.FormatTime(now), candidate.TaskID,
	).Scan(&incrementedAttempt, &assignedStatus)
	if errors.Is(err, sql.ErrNoRows) {
		// 竞争失败（别的 Worker 抢先）或任务刚被取消。
		// 回滚并告诉调用方「这轮没领到」，由它决定是否重试。
		return nil, domain.ErrNoTaskAvailable
	}
	if err != nil {
		return nil, fmt.Errorf("claim task %s: %w", candidate.TaskID, err)
	}
	if assignedStatus != string(task.StatusClaimed) {
		return nil, fmt.Errorf("claim task %s: expected claimed status, got %s",
			candidate.TaskID, assignedStatus)
	}

	attemptNo := incrementedAttempt

	// 2) 创建执行轮次。明文 token 不落库。
	if err := service.store.Insert(ctx, tx, Record{
		ID:             executionID,
		TaskID:         candidate.TaskID,
		AttemptNo:      attemptNo,
		AgentID:        agentID,
		Status:         StatusActive,
		Outcome:        OutcomeNone,
		ClaimTokenHash: claimTokenHash,
		Model:          candidate.Model,
		LeaseExpiresAt: leaseExpiresAt,
		CreatedAt:      now,
		UpdatedAt:      now,
	}); err != nil {
		return nil, err
	}

	// 3) 第 0 步固定为 claimed，由 Hub 写；Worker 从 1 开始
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO task_steps (id, task_id, execution_id, step_index, step_name, status, started_at)
		VALUES (?, ?, ?, 0, 'claimed', 'completed', ?)`,
		domain.NewID(), candidate.TaskID, executionID, domain.FormatTime(now)); err != nil {
		return nil, fmt.Errorf("insert claimed step: %w", err)
	}

	// 4) 更新 Agent 的展示用指针
	if _, err := tx.ExecContext(ctx, `
		UPDATE agents
		   SET status = 'busy',
		       current_task_id = ?,
		       current_execution_id = ?,
		       last_seen = ?,
		       updated_at = ?
		 WHERE id = ?`,
		candidate.TaskID, executionID,
		domain.FormatTime(now), domain.FormatTime(now), agentID); err != nil {
		return nil, fmt.Errorf("update agent pointer: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim: %w", err)
	}

	// 事件必须在 Commit 之后发布：
	// 若在事务内发布，回滚时订阅者已收到不存在的事件；
	// 且 WebSocket 快照一致性依赖「seq 分配 ⟹ 数据已可见」。
	service.publisher.Publish("task.claimed", map[string]any{
		"task_id":      candidate.TaskID,
		"execution_id": executionID,
		"attempt_no":   attemptNo,
	})
	service.publisher.Publish("task.execution.started", map[string]any{
		"task_id":      candidate.TaskID,
		"execution_id": executionID,
	})

	return &ClaimResult{
		TaskID:          candidate.TaskID,
		ExecutionID:     executionID,
		AttemptNo:       attemptNo,
		ClaimToken:      claimToken,
		LeaseExpiresAt:  leaseExpiresAt,
		Model:           candidate.Model,
		TaskTitle:       candidate.TaskTitle,
		TaskDescription: candidate.TaskDescription,
		ApprovalMode:    candidate.ApprovalMode,
		ReviewNote:      candidate.ReviewNote,
		ProjectID:       candidate.ProjectID,
		ProjectName:     candidate.ProjectName,
		RootPath:        candidate.RootPath,
		TestCommand:     candidate.TestCommand,
		DefaultBranch:   candidate.DefaultBranch,
	}, nil
}

// claimCandidate 是领取候选。
type claimCandidate struct {
	TaskID          string
	Model           string
	AttemptCount    int
	MaxAttempts     int
	TaskTitle       string
	TaskDescription string
	ApprovalMode    string
	ReviewNote      string
	ProjectID       string
	ProjectName     string
	RootPath        string
	TestCommand     string
	DefaultBranch   string
}

// findClaimCandidate 按优先级与模型能力选出可领取的任务。
//
// 关键设计：先按模型能力与项目状态过滤，而不是「先领再回滚」。
// 后者会导致「回滚后又改同一行」的矛盾（见 docs/architecture.md 5.1）。
//
// 项目状态在这里过滤是为了「选对候选」；真正的授权判定在 Claim 的事务内
// 用同一条 EXISTS 再查一次。两层缺一不可：
//   - 只查这里：候选人选出来后、事务开始前项目可能被归档（TOCTOU）
//   - 只查事务内：会让已归档项目的高优先级任务反复被选中、每次领取失败
func (service *Service) findClaimCandidate(ctx context.Context, supportedModels []string) (*claimCandidate, error) {
	unrestricted := len(supportedModels) == 0

	query := `
		SELECT t.id, t.model, t.attempt_count, t.max_attempts,
		       t.title, t.description, t.approval_mode, t.review_note,
		       t.project_id, p.name, p.root_path, p.test_command, p.default_branch
		  FROM tasks AS t
		  JOIN projects AS p ON p.id = t.project_id
		 WHERE t.status = 'pending'
		   AND t.cancel_requested = 0
		   AND p.status = 'active'`
	args := make([]any, 0, len(supportedModels)+1)

	if !unrestricted {
		// 允许「未指定模型」的任务（用 Worker 默认）
		placeholders := make([]string, 0, len(supportedModels))
		for _, model := range supportedModels {
			placeholders = append(placeholders, "?")
			args = append(args, model)
		}
		query += fmt.Sprintf(` AND (t.model = '' OR t.model IN (%s))`,
			joinStrings(placeholders, ", "))
	}

	query += ` ORDER BY t.priority DESC, t.created_at ASC, t.id ASC LIMIT 1`

	row := service.db.QueryRowContext(ctx, query, args...)

	var candidate claimCandidate
	err := row.Scan(
		&candidate.TaskID, &candidate.Model, &candidate.AttemptCount, &candidate.MaxAttempts,
		&candidate.TaskTitle, &candidate.TaskDescription, &candidate.ApprovalMode,
		&candidate.ReviewNote, &candidate.ProjectID, &candidate.ProjectName,
		&candidate.RootPath, &candidate.TestCommand, &candidate.DefaultBranch,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find claim candidate: %w", err)
	}
	return &candidate, nil
}

// MarkRunning 把任务从 claimed 推进到 running。
func (service *Service) MarkRunning(
	ctx context.Context, taskID, executionID, claimTokenHash string,
) error {
	return service.markRunningWith(ctx, executionID, func(
		ctx context.Context, tx *sql.Tx, now time.Time,
	) (string, error) {
		if _, err := service.store.VerifyClaimToken(
			ctx, tx, taskID, executionID, claimTokenHash, now); err != nil {
			return "", err
		}
		return taskID, nil
	})
}

// markRunningWith 在单事务内完成归属校验与 claimed → running。
// verify 返回执行轮次所属的 task_id，调用方不能自报。
func (service *Service) markRunningWith(
	ctx context.Context, executionID string, verify executionVerifier,
) error {
	now := service.now().UTC()

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return fmt.Errorf("begin mark-running transaction: %w", err)
	}
	defer tx.Rollback()

	taskID, err := verify(ctx, tx, now)
	if err != nil {
		return err
	}

	from, err := currentTaskStatus(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if err := task.ValidateTransition(from, task.StatusRunning); err != nil {
		return err
	}

	if err := service.store.MarkStarted(ctx, tx, executionID, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		   SET status = 'running',
		       started_at = COALESCE(started_at, ?),
		       updated_at = ?
		 WHERE id = ?`, domain.FormatTime(now), domain.FormatTime(now), taskID); err != nil {
		return fmt.Errorf("mark task running: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit mark-running: %w", err)
	}

	service.publisher.Publish("task.updated", map[string]any{
		"task_id": taskID, "execution_id": executionID, "status": "running",
	})
	return nil
}

// RenewLease 续租。
//
// 校验：execution 仍 active + claim token 匹配 + 租约未过期。
// 任一失败返回对应领域错误，caller（Worker）据此判定 LOST 并杀子进程树，不再联系 Hub。
func (service *Service) RenewLease(
	ctx context.Context, executionID, claimTokenHash string,
) (time.Time, error) {
	return service.renewLeaseWith(ctx, executionID, func(
		ctx context.Context, tx *sql.Tx, now time.Time,
	) (string, error) {
		return claimTokenHash, nil
	})
}

// renewLeaseWith 在单事务内完成归属校验与续租。
// verify 返回存储的 claim token 哈希，调用方不能自行指定比对对象。
func (service *Service) renewLeaseWith(
	ctx context.Context, executionID string, verify executionVerifier,
) (time.Time, error) {
	now := service.now().UTC()
	newExpiry := now.Add(time.Duration(service.config.LeaseSeconds) * time.Second)

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return time.Time{}, fmt.Errorf("begin renew transaction: %w", err)
	}
	defer tx.Rollback()

	claimTokenHash, err := verify(ctx, tx, now)
	if err != nil {
		return time.Time{}, err
	}
	if err := service.store.Renew(ctx, tx, executionID, claimTokenHash, newExpiry, now); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, fmt.Errorf("commit renew: %w", err)
	}
	return newExpiry, nil
}

// ---------------------------------------------------------------------------
// 结束路径：全部走 endExecution，保证不变式
// ---------------------------------------------------------------------------

// endExecutionOutcome 描述一次结束动作的完整后果。
type endExecutionOutcome struct {
	// TaskStatus 是任务的目标状态
	TaskStatus task.Status
	// ExecutionOutcome 是该轮的结果
	ExecutionOutcome Outcome
	// ErrorCode 写入 tasks.error_code
	ErrorCode string
	// ErrorMessage 写入 tasks.error_message
	ErrorMessage string
	// FinalizeTask 为 true 时写 finished_at 并清除 agent 指针
	FinalizeTask bool
	// Reason 写入 execution.end_reason
	Reason string
}

// ReleaseExecution 结束当前轮次并让任务回到 pending。
//
// 支持 claimed / running / waiting_approval。取消优先。
func (service *Service) ReleaseExecution(
	ctx context.Context, taskID, executionID, claimTokenHash, reason string,
) error {
	return service.endExecution(ctx, taskID, executionID, claimTokenHash,
		releaseExecutionDecision(reason))
}

// releaseExecutionDecision 是 Release 的领域决策：取消优先，否则回 pending。
func releaseExecutionDecision(reason string) func(
	current task.Status, cancelRequested bool, attemptCount, maxAttempts int,
) endExecutionOutcome {
	return func(current task.Status, cancelRequested bool, attemptCount, maxAttempts int) endExecutionOutcome {
		if cancelRequested {
			return endExecutionOutcome{
				TaskStatus:       task.StatusCancelled,
				ExecutionOutcome: OutcomeCancelled,
				ErrorCode:        "",
				FinalizeTask:     true,
				Reason:           "cancelled_on_release",
			}
		}
		return endExecutionOutcome{
			TaskStatus:       task.StatusPending,
			ExecutionOutcome: OutcomeAbandoned,
			FinalizeTask:     false,
			Reason:           reason,
		}
	}
}

// CompleteExecution 把执行轮次正常结束并让任务进入 review。
//
// 注意：进 review 时 execution 结束、租约失效，但 tasks.finished_at 不写
// （验收前不算完成）。
func (service *Service) CompleteExecution(
	ctx context.Context, taskID, executionID, claimTokenHash, resultSummary string,
) error {
	return service.endExecutionWithSummary(
		ctx, taskID, executionID, claimTokenHash, resultSummary,
		completeExecutionDecision)
}

// completeExecutionDecision 是 Complete 的领域决策：取消优先，否则进 review。
func completeExecutionDecision(
	current task.Status, cancelRequested bool, attemptCount, maxAttempts int,
) endExecutionOutcome {
	if cancelRequested {
		return endExecutionOutcome{
			TaskStatus:       task.StatusCancelled,
			ExecutionOutcome: OutcomeCancelled,
			FinalizeTask:     true,
			Reason:           "cancelled_before_complete",
		}
	}
	return endExecutionOutcome{
		TaskStatus:       task.StatusReview,
		ExecutionOutcome: OutcomeReview,
		FinalizeTask:     false,
		Reason:           "completed",
	}
}

// FailExecution 结束轮次并让任务失败。
func (service *Service) FailExecution(
	ctx context.Context, taskID, executionID, claimTokenHash, errorCode, errorMessage string,
) error {
	return service.endExecutionWithSummary(
		ctx, taskID, executionID, claimTokenHash, "",
		failExecutionDecision(errorCode, errorMessage))
}

// failExecutionDecision 是 Fail 的领域决策：取消优先，否则任务失败。
func failExecutionDecision(errorCode, errorMessage string) func(
	current task.Status, cancelRequested bool, attemptCount, maxAttempts int,
) endExecutionOutcome {
	return func(current task.Status, cancelRequested bool, attemptCount, maxAttempts int) endExecutionOutcome {
		if cancelRequested {
			return endExecutionOutcome{
				TaskStatus:       task.StatusCancelled,
				ExecutionOutcome: OutcomeCancelled,
				FinalizeTask:     true,
				Reason:           "cancelled_before_fail",
			}
		}
		return endExecutionOutcome{
			TaskStatus:       task.StatusFailed,
			ExecutionOutcome: OutcomeFailed,
			ErrorCode:        errorCode,
			ErrorMessage:     errorMessage,
			FinalizeTask:     true,
			Reason:           "failed",
		}
	}
}

// endExecution 是结束路径的公共实现（不含 result_summary 变更）。
func (service *Service) endExecution(
	ctx context.Context, taskID, executionID, claimTokenHash string,
	decide func(current task.Status, cancelRequested bool, attemptCount, maxAttempts int) endExecutionOutcome,
) error {
	return service.endExecutionWithSummary(ctx, taskID, executionID, claimTokenHash, "", decide)
}

// endExecutionWithSummary 在单事务内完成：
//
//	校验 claim token → 校验状态机 → 结束 execution → 更新任务 → 取消 pending 审批
//
// 这四步必须原子，否则会留下「execution 已结束但审批还挂着」的僵尸状态。
func (service *Service) endExecutionWithSummary(
	ctx context.Context, taskID, executionID, claimTokenHash, resultSummary string,
	decide func(current task.Status, cancelRequested bool, attemptCount, maxAttempts int) endExecutionOutcome,
) error {
	return service.endExecutionWithVerifier(ctx, executionID, resultSummary, func(
		ctx context.Context, tx *sql.Tx, now time.Time,
	) (string, error) {
		if _, err := service.store.VerifyClaimToken(
			ctx, tx, taskID, executionID, claimTokenHash, now); err != nil {
			return "", err
		}
		return taskID, nil
	}, decide)
}

// endExecutionWithVerifier 与 endExecutionWithSummary 相同，但归属校验由调用方提供。
// verify 必须返回执行轮次所属的 task_id（来自数据库，不接受客户端自报）。
func (service *Service) endExecutionWithVerifier(
	ctx context.Context, executionID, resultSummary string,
	verify executionVerifier,
	decide func(current task.Status, cancelRequested bool, attemptCount, maxAttempts int) endExecutionOutcome,
) error {
	now := service.now().UTC()

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return fmt.Errorf("begin end-execution transaction: %w", err)
	}
	defer tx.Rollback()

	// 1) 归属校验（含 worker / tell / 租约，由 verify 决定）。
	taskID, err := verify(ctx, tx, now)
	if err != nil {
		return err
	}

	// 2) 读当前任务状态
	var currentStatus string
	var cancelRequested int
	var attemptCount, maxAttempts int
	if err := tx.QueryRowContext(ctx, `
		SELECT status, cancel_requested, attempt_count, max_attempts
		  FROM tasks WHERE id = ?`, taskID,
	).Scan(&currentStatus, &cancelRequested, &attemptCount, &maxAttempts); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", domain.ErrNotFound, taskID)
		}
		return fmt.Errorf("load task %s: %w", taskID, err)
	}

	current := task.Status(currentStatus)
	outcome := decide(current, cancelRequested == 1, attemptCount, maxAttempts)

	// 3) 校验状态机
	if err := task.ValidateTransition(current, outcome.TaskStatus); err != nil {
		return err
	}

	// 4) 结束 execution
	if err := service.store.End(ctx, tx, executionID, outcome.ExecutionOutcome, outcome.Reason, now); err != nil {
		return err
	}

	// 5) 取消该轮所有 pending 审批，并写审计（与结束 execution 同事务）。
	//    必须与结束 execution 同事务，否则会留下僵尸审批。
	if err := cancelPendingApprovalsTx(ctx, tx, executionID, "execution ended", now); err != nil {
		return fmt.Errorf("cancel pending approvals: %w", err)
	}

	// 5b) 已决策未确认标 unknown；U2 fail-closed：approved 未确认（无回复证据）时，
	//     Worker 自报 complete/release/fail 都不能证明外部操作已确认，必须覆盖原去向
	//     （review/pending/failed）落 failed(approval_delivery_unknown)。
	//     取消优先：decide 已因 cancel_requested 给出 cancelled 时不覆盖——明确的用户取消是
	//     更高优先级的终止意图，仍保留 approved + unknown 证据并清指针（见 ForceCancel 同规则）。
	//     探测不带 reply_status=''，unknown 后重扫仍命中，避免二次结束时漏检；
	//     reply_status='once' 只是送达自报、不解除本分支；只有将来 Hub 落列可信工具结果证据后才能收窄探测。
	if err := markExecutionApprovalsUnknown(ctx, tx, executionID, now); err != nil {
		return fmt.Errorf("mark unconfirmed approvals on execution end: %w", err)
	}
	hasUnconfirmedApproved, err := hasUnconfirmedApprovedApproval(ctx, tx, executionID)
	if err != nil {
		return fmt.Errorf("probe unconfirmed approved approvals on execution end: %w", err)
	}
	if hasUnconfirmedApproved && outcome.TaskStatus != task.StatusCancelled {
		if err := task.ValidateTransition(current, task.StatusFailed); err != nil {
			return err
		}
		outcome.TaskStatus = task.StatusFailed
		outcome.ExecutionOutcome = OutcomeFailed
		outcome.ErrorCode = "approval_delivery_unknown"
		outcome.ErrorMessage = "approved approval was not confirmed before execution ended"
		outcome.FinalizeTask = true
		outcome.Reason = "approval_delivery_unknown"
		resultSummary = ""
		// Execution already ended above in this tx; rewrite outcome/reason in place (no second End).
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_executions
			   SET outcome = ?, end_reason = ?, updated_at = ?
			 WHERE id = ?`,
			string(outcome.ExecutionOutcome), outcome.Reason, domain.FormatTime(now), executionID); err != nil {
			return fmt.Errorf("rewrite execution outcome on approval fail-closed: %w", err)
		}
	}

	// 6) 更新任务
	if err := updateTaskAfterEnd(ctx, tx, taskID, outcome, resultSummary, now); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit end-execution: %w", err)
	}

	service.publisher.Publish("task.execution.ended", map[string]any{
		"task_id":      taskID,
		"execution_id": executionID,
		"outcome":      string(outcome.ExecutionOutcome),
	})
	service.publisher.Publish("task.updated", map[string]any{
		"task_id": taskID, "status": string(outcome.TaskStatus),
	})
	return nil
}

// updateTaskAfterEnd 在事务内写入任务的新状态与相关字段。
func updateTaskAfterEnd(
	ctx context.Context, tx *sql.Tx,
	taskID string, outcome endExecutionOutcome, resultSummary string, now time.Time,
) error {
	// 回 pending 时保留 agent 归属历史，但清空当前指针
	// 回 pending 或落终态失败时都清当前指针：终态任务不得继续占用 Agent/execution 指针。
	clearAgentPointer := outcome.TaskStatus == task.StatusPending || outcome.FinalizeTask

	var finishedAt any
	if outcome.FinalizeTask {
		finishedAt = domain.FormatTime(now)
	}

	var agentID any
	var currentExecutionID any
	if clearAgentPointer {
		agentID = nil
		currentExecutionID = nil
	}

	result, err := tx.ExecContext(ctx, `
		UPDATE tasks
		   SET status = ?,
		       result_summary = CASE WHEN ? = '' THEN result_summary ELSE ? END,
		       error_code = ?,
		       error_message = ?,
		       finished_at = COALESCE(?, finished_at),
		       agent_id = CASE WHEN ? = 1 THEN NULL ELSE agent_id END,
		       current_execution_id = CASE WHEN ? = 1 THEN NULL ELSE current_execution_id END,
		       updated_at = ?
		 WHERE id = ?`,
		string(outcome.TaskStatus),
		resultSummary, resultSummary,
		outcome.ErrorCode, outcome.ErrorMessage,
		finishedAt,
		boolToInt(clearAgentPointer), boolToInt(clearAgentPointer),
		domain.FormatTime(now), taskID)
	if err != nil {
		return fmt.Errorf("update task %s after end: %w", taskID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("update task rows: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: task %s", domain.ErrNotFound, taskID)
	}

	// 释放 Agent 指针（仅在任务回到 pending 时）
	if clearAgentPointer {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agents
			   SET status = 'online',
			       current_task_id = NULL,
			       current_execution_id = NULL,
			       updated_at = ?
			 WHERE current_task_id = ?`, domain.FormatTime(now), taskID); err != nil {
			return fmt.Errorf("reset agent pointer: %w", err)
		}
	}
	_ = agentID
	_ = currentExecutionID
	return nil
}

// currentTaskStatus 读取任务当前状态（事务内）。
func currentTaskStatus(ctx context.Context, tx *sql.Tx, taskID string) (task.Status, error) {
	var status string
	if err := tx.QueryRowContext(ctx,
		`SELECT status FROM tasks WHERE id = ?`, taskID).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("%w: task %s", domain.ErrNotFound, taskID)
		}
		return "", fmt.Errorf("load task status %s: %w", taskID, err)
	}
	return task.Status(status), nil
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func joinStrings(items []string, separator string) string {
	result := ""
	for index, item := range items {
		if index > 0 {
			result += separator
		}
		result += item
	}
	return result
}
