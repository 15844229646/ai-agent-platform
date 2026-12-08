package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// ReclaimResult 描述一次回收的后果。
type ReclaimResult struct {
	// Reclaimed 为 false 表示该轮已被别的路径处理，本次无需动作（幂等）。
	Reclaimed bool
	// TaskID 是受影响的任务。
	TaskID string
	// ExecutionID 是被回收的轮次。
	ExecutionID string
	// TaskStatus 是任务被置成的新状态。
	TaskStatus task.Status
	// ExecutionOutcome 是该轮的结果。
	ExecutionOutcome Outcome
}

// ReclaimExpiredExecution 回收一个租约过期的执行轮次。
//
// 决策优先级（严格）：
//  1. cancel_requested = 1        → cancelled
//  2. attempt_no >= max_attempts  → failed / max_attempts_exceeded
//  3. 其他                        → pending
//
// 整个过程在一个事务内，且先结束 execution 再改任务状态，
// 保证「任何时刻都不存在两个活跃轮次」。
//
// 注意：回收不杀进程。它不知道 Worker 在哪；杀进程的责任在 Worker 侧
// （下次心跳收到 abandon_task_ids 时自杀子进程树）。
func (service *Service) ReclaimExpiredExecution(
	ctx context.Context, executionID string,
) (*ReclaimResult, error) {
	now := service.now().UTC()

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin reclaim transaction: %w", err)
	}
	defer tx.Rollback()

	// 1) 读出该轮信息（事务内）
	var taskID, status string
	var attemptNo int
	if err := tx.QueryRowContext(ctx, `
		SELECT task_id, status, attempt_no FROM task_executions WHERE id = ?`,
		executionID).Scan(&taskID, &status, &attemptNo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: execution %s", domain.ErrNotFound, executionID)
		}
		return nil, fmt.Errorf("load execution %s: %w", executionID, err)
	}
	if status != string(StatusActive) {
		// 已被别的路径处理过，幂等退出
		return &ReclaimResult{Reclaimed: false, ExecutionID: executionID, TaskID: taskID}, nil
	}

	// 2) 条件结束：只有仍 active 且确实过期的才处理。
	//    WHERE 里带 lease_expires_at <= now，防止「刚好在扫描与更新之间被续租」。
	result, err := tx.ExecContext(ctx, `
		UPDATE task_executions
		   SET status = 'ended', ended_at = ?, updated_at = ?,
		       end_reason = 'lease_expired'
		 WHERE id = ? AND status = 'active' AND lease_expires_at <= ?`,
		domain.FormatTime(now), domain.FormatTime(now), executionID, domain.FormatTime(now))
	if err != nil {
		return nil, fmt.Errorf("end expired execution %s: %w", executionID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("end expired rows: %w", err)
	}
	if affected == 0 {
		// 竞态：在扫描与更新之间被续租了，或被别的路径结束。
		return &ReclaimResult{Reclaimed: false, ExecutionID: executionID, TaskID: taskID}, nil
	}

	// 3) 读任务信息以决定去向
	var currentStatus string
	var cancelRequested int
	var maxAttempts int
	if err := tx.QueryRowContext(ctx, `
		SELECT status, cancel_requested, max_attempts FROM tasks WHERE id = ?`,
		taskID).Scan(&currentStatus, &cancelRequested, &maxAttempts); err != nil {
		return nil, fmt.Errorf("load task %s for reclaim: %w", taskID, err)
	}

	// 4) 取消该轮所有 pending 审批（与结束 execution 同事务）
	if _, err := tx.ExecContext(ctx, `
		UPDATE task_approvals
		   SET status = 'cancelled', decided_at = ?, decision_note = 'execution ended', updated_at = ?
		 WHERE execution_id = ? AND status = 'pending'`,
		domain.FormatTime(now), domain.FormatTime(now), executionID); err != nil {
		return nil, fmt.Errorf("cancel approvals on reclaim: %w", err)
	}

	// 5) 按优先级决定任务去向
	var nextStatus task.Status
	var outcome Outcome
	var errorCode, errorMessage, reason string

	switch {
	case cancelRequested == 1:
		nextStatus = task.StatusCancelled
		outcome = OutcomeCancelled
		reason = "cancelled_on_reclaim"
	case attemptNo >= maxAttempts:
		nextStatus = task.StatusFailed
		outcome = OutcomeFailed
		errorCode = "max_attempts_exceeded"
		errorMessage = fmt.Sprintf("reached max attempts (%d) after lease expiry", maxAttempts)
		reason = "lease_expired_max_attempts"
	default:
		nextStatus = task.StatusPending
		outcome = OutcomeAbandoned
		reason = "lease_expired"
	}

	// 6) 校验状态机允许该流转（防止脏数据被静默推进）
	if err := task.ValidateTransition(task.Status(currentStatus), nextStatus); err != nil {
		return nil, err
	}

	// 7) 写 outcome（End 已写过 status/ended_at，这里补 outcome）
	if _, err := tx.ExecContext(ctx, `
		UPDATE task_executions SET outcome = ?, end_reason = ?, updated_at = ? WHERE id = ?`,
		string(outcome), reason, domain.FormatTime(now), executionID); err != nil {
		return nil, fmt.Errorf("set execution outcome: %w", err)
	}

	// 8) 更新任务
	backToPending := nextStatus == task.StatusPending
	var finishedAt any
	if !backToPending {
		finishedAt = domain.FormatTime(now)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		   SET status = ?,
		       error_code = ?,
		       error_message = CASE WHEN ? = '' THEN error_message ELSE ? END,
		       finished_at = COALESCE(?, finished_at),
		       agent_id = CASE WHEN ? = 1 THEN NULL ELSE agent_id END,
		       current_execution_id = CASE WHEN ? = 1 THEN NULL ELSE current_execution_id END,
		       updated_at = ?
		 WHERE id = ?`,
		string(nextStatus), errorCode,
		errorMessage, errorMessage,
		finishedAt,
		boolToInt(backToPending), boolToInt(backToPending),
		domain.FormatTime(now), taskID); err != nil {
		return nil, fmt.Errorf("update task %s after reclaim: %w", taskID, err)
	}

	// 9) 重置 Agent 指针（仅在回 pending 时）
	if backToPending {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agents
			   SET status = 'online', current_task_id = NULL, current_execution_id = NULL, updated_at = ?
			 WHERE current_task_id = ?`, domain.FormatTime(now), taskID); err != nil {
			return nil, fmt.Errorf("reset agent pointer after reclaim: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit reclaim: %w", err)
	}

	service.publisher.Publish("task.execution.ended", map[string]any{
		"task_id": taskID, "execution_id": executionID, "outcome": string(outcome),
	})
	service.publisher.Publish("task.updated", map[string]any{
		"task_id": taskID, "status": string(nextStatus),
	})

	return &ReclaimResult{
		Reclaimed:        true,
		TaskID:           taskID,
		ExecutionID:      executionID,
		TaskStatus:       nextStatus,
		ExecutionOutcome: outcome,
	}, nil
}

// ReclaimAllExpired 扫描并回收所有过期轮次，返回成功回收的数量。
//
// 逐条独立事务，单条失败不阻塞整批。
func (service *Service) ReclaimAllExpired(ctx context.Context, limit int) (int, error) {
	expired, err := service.store.ListExpired(ctx, service.now().UTC(), limit)
	if err != nil {
		return 0, err
	}

	reclaimed := 0
	var firstError error
	for _, item := range expired {
		result, err := service.ReclaimExpiredExecution(ctx, item.ID)
		if err != nil {
			// 记录并继续：一条失败不能拖住整批
			if firstError == nil {
				firstError = fmt.Errorf("reclaim execution %s: %w", item.ID, err)
			}
			continue
		}
		if result.Reclaimed {
			reclaimed++
		}
	}
	return reclaimed, firstError
}

// LockTaskForCancel 标记任务请求取消，并取消该轮 pending 审批。
//
// 返回是否真的需要通知 Worker（claimed/running/waiting_approval 才需要）。
func (service *Service) LockTaskForCancel(ctx context.Context, taskID, reason string) (bool, error) {
	now := service.now().UTC()

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return false, fmt.Errorf("begin cancel transaction: %w", err)
	}
	defer tx.Rollback()

	var currentStatusStr string
	var currentExecutionID sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT status, current_execution_id FROM tasks WHERE id = ?`, taskID,
	).Scan(&currentStatusStr, &currentExecutionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("%w: task %s", domain.ErrNotFound, taskID)
		}
		return false, fmt.Errorf("load task %s: %w", taskID, err)
	}

	current := task.Status(currentStatusStr)

	// 终态不可取消
	if !task.CanTransition(current, task.StatusCancelled) {
		return false, fmt.Errorf("%w: cannot cancel task in status %s", domain.ErrInvalidTransition, current)
	}

	needsWorker := current.OccupiesExecution()

	// pending / review：直接置 cancelled，无需 Worker 配合
	if !needsWorker {
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			   SET status = 'cancelled',
			       cancel_requested = 1,
			       cancel_requested_at = ?,
			       cancel_reason = ?,
			       finished_at = ?,
			       updated_at = ?
			 WHERE id = ?`,
			domain.FormatTime(now), reason, domain.FormatTime(now), domain.FormatTime(now),
			taskID); err != nil {
			return false, fmt.Errorf("cancel task directly: %w", err)
		}
	} else {
		// 执行中：只置标记，等 Worker 响应
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			   SET cancel_requested = 1, cancel_requested_at = ?, cancel_reason = ?, updated_at = ?
			 WHERE id = ?`,
			domain.FormatTime(now), reason, domain.FormatTime(now), taskID); err != nil {
			return false, fmt.Errorf("mark cancel requested: %w", err)
		}

		// 取消该轮 pending 审批：用户已取消，不需要再等他批准
		if currentExecutionID.Valid && currentExecutionID.String != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_approvals
				   SET status = 'cancelled', decided_at = ?, decision_note = 'task cancelled', updated_at = ?
				 WHERE execution_id = ? AND status = 'pending'`,
				domain.FormatTime(now), domain.FormatTime(now), currentExecutionID.String); err != nil {
				return false, fmt.Errorf("cancel approvals on task cancel: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit cancel: %w", err)
	}

	if !needsWorker {
		service.publisher.Publish("task.updated", map[string]any{
			"task_id": taskID, "status": "cancelled",
		})
	}
	return needsWorker, nil
}

// ForceCancelExpired 强制取消超过宽限期仍未确认终止的任务。
//
// 场景：Hub 已置 cancel_requested，但 Worker 一直没响应（网络断/进程卡死）。
// 超过 cancel_grace_seconds 后由后台强制收尾，并把 execution 结束掉。
func (service *Service) ForceCancelExpired(
	ctx context.Context, taskID string, graceSeconds int,
) (bool, error) {
	now := service.now().UTC()
	cutoff := now.Add(-time.Duration(graceSeconds) * time.Second)

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return false, fmt.Errorf("begin force-cancel transaction: %w", err)
	}
	defer tx.Rollback()

	var currentStatus string
	var cancelRequestedAt sql.NullString
	var executionID sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT status, cancel_requested_at, current_execution_id
		  FROM tasks WHERE id = ?`, taskID,
	).Scan(&currentStatus, &cancelRequestedAt, &executionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("%w: task %s", domain.ErrNotFound, taskID)
		}
		return false, fmt.Errorf("load task %s: %w", taskID, err)
	}

	current := task.Status(currentStatus)
	if !current.OccupiesExecution() {
		return false, nil // 已经不在执行中，无需强制
	}
	if !cancelRequestedAt.Valid {
		return false, nil // 没请求取消
	}
	requestedAt, err := domain.ParseTime(cancelRequestedAt.String)
	if err != nil {
		return false, fmt.Errorf("parse cancel_requested_at: %w", err)
	}
	if requestedAt.After(cutoff) {
		return false, nil // 还没到宽限期
	}

	// 结束 execution（若存在）
	if executionID.Valid && executionID.String != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_executions
			   SET status = 'ended', outcome = 'cancelled', ended_at = ?,
			       end_reason = 'cancel_not_acknowledged', updated_at = ?
			 WHERE id = ? AND status = 'active'`,
			domain.FormatTime(now), domain.FormatTime(now), executionID.String); err != nil {
			return false, fmt.Errorf("end execution on force cancel: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_approvals
			   SET status = 'cancelled', decided_at = ?, decision_note = 'execution ended', updated_at = ?
			 WHERE execution_id = ? AND status = 'pending'`,
			domain.FormatTime(now), domain.FormatTime(now), executionID.String); err != nil {
			return false, fmt.Errorf("cancel approvals on force cancel: %w", err)
		}
	}

	// 任务强制置 cancelled，并记录「未确认终止」
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		   SET status = 'cancelled',
		       error_code = 'cancel_not_acknowledged',
		       error_message = 'worker did not acknowledge cancellation within grace period',
		       finished_at = ?,
		       agent_id = NULL,
		       current_execution_id = NULL,
		       updated_at = ?
		 WHERE id = ?`,
		domain.FormatTime(now), domain.FormatTime(now), taskID); err != nil {
		return false, fmt.Errorf("force cancel task: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE agents
		   SET status = 'offline', current_task_id = NULL, current_execution_id = NULL, updated_at = ?
		 WHERE current_task_id = ?`, domain.FormatTime(now), taskID); err != nil {
		return false, fmt.Errorf("reset agent on force cancel: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit force cancel: %w", err)
	}

	service.publisher.Publish("task.updated", map[string]any{
		"task_id": taskID, "status": "cancelled", "error_code": "cancel_not_acknowledged",
	})
	return true, nil
}
