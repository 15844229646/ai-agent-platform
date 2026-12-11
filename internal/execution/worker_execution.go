package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/security"
)

// executionVerifier 在事务内完成归属校验，并返回执行轮次所属的 task_id。
//
// 返回的 task_id 必须来自数据库（execution.task_id），不接受客户端自报。
type executionVerifier func(ctx context.Context, tx *sql.Tx, now time.Time) (string, error)

// verifyWorkerExecution 是 Worker 操作的统一授权检查：
//
//   - execution 必须存在；
//   - execution.agent_id 必须等于认证 Worker（不能操作其他 Worker 的轮次）；
//   - plainClaimToken 与存储哈希常量时间匹配；
//   - execution 必须仍 active；
//   - 租约不能过期（过期后不能靠续租复活）。
//
// 先校验 token 再暴露状态细节：token 不匹配时与 agent 不匹配统一返回
// ErrNotLeaseHolder，不泄漏执行轮次是否已结束。
func (service *Service) verifyWorkerExecution(
	ctx context.Context, tx *sql.Tx,
	agentID, executionID, plainClaimToken string, now time.Time,
) (*Record, error) {
	record, err := service.store.FindByIDTx(ctx, tx, executionID)
	if err != nil {
		return nil, err
	}
	if record.AgentID != agentID {
		// 跨 Worker 访问按「不存在」处理，避免泄露其他 Worker 的执行轮次是否存在。
		return nil, fmt.Errorf("%w: execution %s", domain.ErrNotFound, executionID)
	}
	if !security.VerifyToken(plainClaimToken, record.ClaimTokenHash) {
		return nil, fmt.Errorf("%w: execution %s", domain.ErrNotLeaseHolder, executionID)
	}
	if record.Status != StatusActive {
		return nil, fmt.Errorf("%w: execution %s", domain.ErrExecutionEnded, executionID)
	}
	if !record.LeaseExpiresAt.After(now) {
		return nil, fmt.Errorf("%w: execution %s", domain.ErrLeaseExpired, executionID)
	}
	return record, nil
}

// VerifyWorkerExecutionScopeTx 是 Worker 写入过程数据（logs/steps/commands）的
// 唯一授权入口，必须在调用方提供的 database.WriteTx 内执行。
//
// 与只读查询用的 VerifyExecutionScopeTx 的区别：后者只校验
// project → task → execution 的归属，不校验 Worker、Claim Token、租约与取消状态。
// 这里在完成 Worker 授权后，再用数据库推导出的 project/task 调用
// VerifyExecutionScopeTx，确保两套校验针对同一组 ID，且不接受客户端自报。
//
// 返回的 scope 是后续写入唯一允许使用的 task_id / execution_id 来源。
func (service *Service) VerifyWorkerExecutionScopeTx(
	ctx context.Context, tx *sql.Tx,
	agentID, executionID, plainClaimToken string,
) (*ExecutionScope, *Record, error) {
	if tx == nil {
		return nil, nil, errors.New("worker execution scope verification requires a transaction")
	}

	now := service.now().UTC()
	record, err := service.verifyWorkerExecution(ctx, tx, agentID, executionID, plainClaimToken, now)
	if err != nil {
		return nil, nil, err
	}

	var projectID string
	var cancelRequested int
	if err := tx.QueryRowContext(ctx,
		`SELECT project_id, cancel_requested FROM tasks WHERE id = ?`, record.TaskID).
		Scan(&projectID, &cancelRequested); err != nil {
		return nil, nil, fmt.Errorf("load task %s scope: %w", record.TaskID, err)
	}

	scope, err := service.VerifyExecutionScopeTx(
		ctx, tx, projectID, record.TaskID, record.ID)
	if err != nil {
		return nil, nil, err
	}
	if cancelRequested == 1 {
		return nil, nil, fmt.Errorf("%w: task %s", domain.ErrCancelRequested, record.TaskID)
	}
	return scope, record, nil
}

// WorkerMarkRunning 把该 Worker 持有的轮次从 claimed 推进到 running。
func (service *Service) WorkerMarkRunning(
	ctx context.Context, agentID, executionID, plainClaimToken string,
) error {
	return service.markRunningWith(ctx, executionID, func(
		ctx context.Context, tx *sql.Tx, now time.Time,
	) (string, error) {
		record, err := service.verifyWorkerExecution(ctx, tx, agentID, executionID, plainClaimToken, now)
		if err != nil {
			return "", err
		}
		return record.TaskID, nil
	})
}

// WorkerRenewLease 续租该 Worker 持有的轮次。
//
// 任务已请求取消时返回 ErrCancelRequested，让 Worker 停止执行；
// 不在这里实现完整的取消事件推送。
func (service *Service) WorkerRenewLease(
	ctx context.Context, agentID, executionID, plainClaimToken string,
) (time.Time, error) {
	return service.renewLeaseWith(ctx, executionID, func(
		ctx context.Context, tx *sql.Tx, now time.Time,
	) (string, error) {
		record, err := service.verifyWorkerExecution(ctx, tx, agentID, executionID, plainClaimToken, now)
		if err != nil {
			return "", err
		}

		var cancelRequested int
		if err := tx.QueryRowContext(ctx,
			`SELECT cancel_requested FROM tasks WHERE id = ?`, record.TaskID).
			Scan(&cancelRequested); err != nil {
			return "", fmt.Errorf("load task cancellation for %s: %w", record.TaskID, err)
		}
		if cancelRequested == 1 {
			return "", fmt.Errorf("%w: task %s", domain.ErrCancelRequested, record.TaskID)
		}
		return record.ClaimTokenHash, nil
	})
}

// WorkerCompleteExecution 正常结束该 Worker 持有的轮次（进入 review）。
func (service *Service) WorkerCompleteExecution(
	ctx context.Context, agentID, executionID, plainClaimToken, resultSummary string,
) error {
	return service.endExecutionWithVerifier(ctx, executionID, resultSummary, func(
		ctx context.Context, tx *sql.Tx, now time.Time,
	) (string, error) {
		record, err := service.verifyWorkerExecution(ctx, tx, agentID, executionID, plainClaimToken, now)
		if err != nil {
			return "", err
		}
		return record.TaskID, nil
	}, completeExecutionDecision)
}

// WorkerFailExecution 让该 Worker 持有的轮次失败。
func (service *Service) WorkerFailExecution(
	ctx context.Context, agentID, executionID, plainClaimToken, errorCode, errorMessage string,
) error {
	return service.endExecutionWithVerifier(ctx, executionID, "", func(
		ctx context.Context, tx *sql.Tx, now time.Time,
	) (string, error) {
		record, err := service.verifyWorkerExecution(ctx, tx, agentID, executionID, plainClaimToken, now)
		if err != nil {
			return "", err
		}
		return record.TaskID, nil
	}, failExecutionDecision(errorCode, errorMessage))
}

// WorkerReleaseExecution 主动释放该 Worker 持有的轮次。
func (service *Service) WorkerReleaseExecution(
	ctx context.Context, agentID, executionID, plainClaimToken, reason string,
) error {
	return service.endExecutionWithVerifier(ctx, executionID, "", func(
		ctx context.Context, tx *sql.Tx, now time.Time,
	) (string, error) {
		record, err := service.verifyWorkerExecution(ctx, tx, agentID, executionID, plainClaimToken, now)
		if err != nil {
			return "", err
		}
		return record.TaskID, nil
	}, releaseExecutionDecision(reason))
}

// ---------------------------------------------------------------------------
// Worker approval endpoints (P2)
// ---------------------------------------------------------------------------

// ErrApprovalReplyInconsistent 表示 reply_status 与审批 status 矛盾。
var ErrApprovalReplyInconsistent = errors.New("reply status inconsistent with approval status")

// replyConfirmWindow 是 reply-confirm 允许的时间窗（锚点 execution.ended_at + 3600s）。
const replyConfirmWindow = 3600 * time.Second

// verifyExecutionOwnership is History auth: agent match + token hash, no active/lease checks.
func (service *Service) verifyExecutionOwnership(
	ctx context.Context, tx *sql.Tx, agentID, executionID, plainClaimToken string,
) (*Record, error) {
	record, err := service.store.FindByIDTx(ctx, tx, executionID)
	if err != nil {
		return nil, err
	}
	if record.AgentID != agentID {
		return nil, fmt.Errorf("%w: execution %s", domain.ErrNotFound, executionID)
	}
	if !security.VerifyToken(plainClaimToken, record.ClaimTokenHash) {
		return nil, fmt.Errorf("%w: execution %s", domain.ErrNotLeaseHolder, executionID)
	}
	return record, nil
}

// WorkerCreateApproval 验证 Worker 写权后复用 CreateApproval 唯一事务；
// 必须在同一连接完成，内部再开事务会自等待，故不能在已开 WriteTx 内嵌套调用。
// 实现：先以短只读事务校验归属/租约/取消，取 DB 推导 project/task，再走 CreateApproval。
func (service *Service) WorkerCreateApproval(
	ctx context.Context, agentID, executionID, plainClaimToken string, input CreateApprovalInput,
) (*ApprovalRecord, bool, time.Time, error) {
	var leaseExpiresAt time.Time
	verifyWorker := func(ctx context.Context, tx *sql.Tx, now time.Time) (string, string, time.Time, error) {
		record, err := service.verifyWorkerExecution(ctx, tx, agentID, executionID, plainClaimToken, now)
		if err != nil {
			return "", "", time.Time{}, err
		}
		var projectID string
		var cancelRequested int
		if err := tx.QueryRowContext(ctx,
			`SELECT project_id, cancel_requested FROM tasks WHERE id = ?`, record.TaskID).
			Scan(&projectID, &cancelRequested); err != nil {
			return "", "", time.Time{}, fmt.Errorf("load task %s scope: %w", record.TaskID, err)
		}
		if cancelRequested == 1 {
			return "", "", time.Time{}, fmt.Errorf("%w: task %s", domain.ErrCancelRequested, record.TaskID)
		}
		leaseExpiresAt = record.LeaseExpiresAt
		return projectID, record.TaskID, record.LeaseExpiresAt, nil
	}
	// project/task 占位由 verifier 在同一 WriteTx 内从 DB 推导覆盖，不接受客户端自报。
	recordResult, created, err := service.createApprovalInternalWorker(ctx, "", "", executionID, input, true, verifyWorker)
	return recordResult, created, leaseExpiresAt, err
}

// WorkerWaitApproval is History read-only long poll; never writes delivered_at.
func (service *Service) WorkerWaitApproval(
	ctx context.Context, agentID, executionID, approvalID, plainClaimToken string, timeoutSeconds int,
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
		record, err := service.readWorkerApprovalForWait(ctx, agentID, executionID, approvalID, plainClaimToken)
		if err != nil {
			unsubscribe()
			return nil, err
		}
		if record.Status != "pending" {
			unsubscribe()
			return record, nil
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

func (service *Service) readWorkerApprovalForWait(
	ctx context.Context, agentID, executionID, approvalID, plainClaimToken string,
) (*ApprovalRecord, error) {
	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin worker approval wait read: %w", err)
	}
	defer tx.Rollback()
	if _, err := service.verifyExecutionOwnership(ctx, tx, agentID, executionID, plainClaimToken); err != nil {
		return nil, err
	}
	record, err := newApprovalStore(tx).FindInExecution(ctx, executionID, approvalID)
	if err != nil {
		return nil, err
	}
	redactApprovalRecord(record)
	return record, nil
}

// WorkerReplyConfirm writes reply evidence under History auth.
// First write wins; approved must be once/unknown, rejected reject/unknown, expired/cancelled reject/unknown, pending 409.
func (service *Service) WorkerReplyConfirm(
	ctx context.Context, agentID, executionID, approvalID, plainClaimToken, replyStatus, toolOutcome, errorMessage string, now time.Time,
) (*ApprovalRecord, error) {
	if replyStatus != "once" && replyStatus != "reject" && replyStatus != "unknown" {
		return nil, fmt.Errorf("%w: reply_status must be once, reject or unknown", ErrInvalidApprovalInput)
	}
	if toolOutcome != "completed" && toolOutcome != "failed" && toolOutcome != "not_executed" && toolOutcome != "unknown" {
		return nil, fmt.Errorf("%w: tool_outcome must be completed, failed, not_executed or unknown", ErrInvalidApprovalInput)
	}
	// Service clock is authoritative for the confirm window; caller-supplied now is ignored.
	now = service.now().UTC()

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin worker reply-confirm transaction: %w", err)
	}
	defer tx.Rollback()

	record, err := service.verifyExecutionOwnership(ctx, tx, agentID, executionID, plainClaimToken)
	if err != nil {
		return nil, err
	}
	if record.EndedAt != nil && record.Status == StatusEnded {
		if now.After(record.EndedAt.Add(replyConfirmWindow)) {
			return nil, fmt.Errorf("%w: execution %s", domain.ErrExecutionEnded, executionID)
		}
	}
	approval, err := newApprovalStore(tx).FindInExecution(ctx, executionID, approvalID)
	if err != nil {
		return nil, err
	}
	if approval.ReplyConfirmedAt != nil {
		redactApprovalRecord(approval)
		return approval, nil
	}
	allowed := false
	switch approval.Status {
	case "approved":
		allowed = replyStatus == "once" || replyStatus == "unknown"
	case "rejected":
		allowed = replyStatus == "reject" || replyStatus == "unknown"
	case "expired", "cancelled":
		allowed = replyStatus == "reject" || replyStatus == "unknown"
	case "pending":
		allowed = false
	}
	if !allowed {
		return nil, fmt.Errorf("%w: status %s with reply_status %s", ErrApprovalReplyInconsistent, approval.Status, replyStatus)
	}
	if approval.Status == "rejected" && replyStatus == "reject" && toolOutcome == "completed" {
		return nil, fmt.Errorf("%w: rejected approval reported tool completed", ErrApprovalReplyInconsistent)
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE task_approvals
		   SET reply_status = ?, reply_confirmed_at = ?, delivered_at = COALESCE(delivered_at, ?), updated_at = ?
		 WHERE id = ? AND execution_id = ? AND reply_confirmed_at IS NULL
		   AND reply_status IN ('', 'unknown')`,
		replyStatus, domain.FormatTime(now), domain.FormatTime(now), domain.FormatTime(now), approvalID, executionID)
	if err != nil {
		return nil, fmt.Errorf("confirm reply for approval %s: %w", approvalID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("confirm reply rows %s: %w", approvalID, err)
	}
	if affected == 0 {
		current, findErr := newApprovalStore(tx).FindInExecution(ctx, executionID, approvalID)
		if findErr == nil && current.ReplyConfirmedAt != nil {
			redactApprovalRecord(current)
			return current, nil
		}
		return nil, fmt.Errorf("%w: approval changed concurrently", ErrApprovalAlreadyDecided)
	}
	if err := insertAuditEvent(ctx, tx, auditEventInput{
		Action: "approval.reply_confirmed", Actor: agentID, TargetType: "approval",
		TargetID: approvalID, TaskID: record.TaskID, ExecutionID: executionID,
		Details: map[string]any{"reply_status": replyStatus, "tool_outcome": toolOutcome, "error_message": errorMessage, "approval_status": approval.Status},
	}, now); err != nil {
		return nil, err
	}
	updated, err := newApprovalStore(tx).FindInExecution(ctx, executionID, approvalID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit reply-confirm: %w", err)
	}
	redactApprovalRecord(updated)
	return updated, nil
}
