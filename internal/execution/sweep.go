package execution

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

// SweepOptions 控制 Hub Sweep 的节拍与批大小。
type SweepOptions struct {
	// Interval 是扫描周期。<=0 时回落 30s（配置层已经拒绝非法值，这里只防直接构造 Options 的调用方误传）。
	Interval time.Duration
	// BatchLimit 是每个阶段单轮最多处理的行数。<=0 时回落 100。
	BatchLimit int
	// CancelGrace 是任务请求取消到强制结束的宽限期。
	CancelGrace time.Duration
}

// defaultSweepInterval 是 Interval 非法时的回落周期。
const defaultSweepInterval = 30 * time.Second

// approvalDeliveryGrace 是已决策审批被标为 unknown 的观察宽限：
// 审批自身 expires_at 过期后再等这段时间仍无确认，才判定送达结果未知。
const approvalDeliveryGrace = 60 * time.Second

// RunSweeper 在当前进程内串行执行清理周期，直到 ctx 取消。
//
// 启动后立即执行首轮，之后按 Interval 周期执行。单轮失败只记录日志、不退出，
// 下一周期自然重试；扫描本身不发 HTTP 请求、不重建执行轮次。
func (service *Service) RunSweeper(ctx context.Context, opts SweepOptions) {
	if opts.Interval <= 0 {
		opts.Interval = defaultSweepInterval
	}
	if opts.BatchLimit <= 0 {
		opts.BatchLimit = 100
	}

	var sweeping atomic.Bool
	runOnce := func() {
		if ctx.Err() != nil {
			return
		}
		if !sweeping.CompareAndSwap(false, true) {
			return
		}
		defer sweeping.Store(false)

		startedAt := time.Now()
		service.sweepOnce(ctx, opts)
		if elapsed := time.Since(startedAt); elapsed > opts.Interval {
			slog.Warn("lease sweep exceeded interval", "elapsed", elapsed, "interval", opts.Interval)
		}
	}

	runOnce()

	ticker := time.NewTicker(opts.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOnce()
		}
	}
}

// sweepOnce 依次执行四个阶段；任一阶段失败只记 Warn，不影响其余阶段与后续周期。
func (service *Service) sweepOnce(ctx context.Context, opts SweepOptions) {
	now := service.now().UTC()

	// Phase 1：回收租约过期的执行轮次（逐条独立事务，单条失败不阻塞整批）。
	reclaimed, err := service.ReclaimAllExpired(ctx, opts.BatchLimit)
	if err != nil {
		slog.Warn("lease sweep reclaim failed", "error", err)
	} else if reclaimed > 0 {
		slog.Info("lease sweep reclaimed expired executions", "count", reclaimed)
	}

	// Phase 2：强制取消取消宽限期已过的任务。
	if err := service.forceCancelExpiredBatch(ctx, opts); err != nil {
		slog.Warn("lease sweep force cancel failed", "error", err)
	}

	// Phase 3：逻辑过期仍 pending 的审批（无人 wait/decide 时的兜底）。
	expired, err := service.expirePendingApprovals(ctx, now, opts.BatchLimit)
	if err != nil {
		slog.Warn("lease sweep approval expiry failed", "error", err)
	} else if expired > 0 {
		slog.Info("lease sweep expired approvals", "count", expired)
	}

	// Phase 4：已决策但超过送达期限仍未确认的审批，只标证据为 unknown，不改任务去向。
	unknown, err := service.markUnconfirmedApprovalsUnknown(ctx, now, opts.BatchLimit)
	if err != nil {
		slog.Warn("lease sweep approval delivery deadline failed", "error", err)
	} else if unknown > 0 {
		slog.Info("lease sweep marked unconfirmed approvals unknown", "count", unknown)
	}
}

// forceCancelExpiredBatch 选取宽限期已满的占用态任务，逐条调用 ForceCancelExpired。
func (service *Service) forceCancelExpiredBatch(ctx context.Context, opts SweepOptions) error {
	cutoff := service.now().UTC().Add(-opts.CancelGrace)

	rows, err := service.db.QueryContext(ctx, `
		SELECT id FROM tasks
		 WHERE status IN ('claimed', 'running', 'waiting_approval')
		   AND cancel_requested = 1
		   AND cancel_requested_at IS NOT NULL
		   AND cancel_requested_at <= ?
		 ORDER BY cancel_requested_at ASC
		 LIMIT ?`, domain.FormatTime(cutoff), opts.BatchLimit)
	if err != nil {
		return fmt.Errorf("list tasks over cancel grace: %w", err)
	}

	taskIDs := make([]string, 0, opts.BatchLimit)
	for rows.Next() {
		var taskID string
		if err := rows.Scan(&taskID); err != nil {
			rows.Close()
			return fmt.Errorf("scan task over cancel grace: %w", err)
		}
		taskIDs = append(taskIDs, taskID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate tasks over cancel grace: %w", err)
	}
	rows.Close()

	graceSeconds := int(opts.CancelGrace / time.Second)
	var firstError error
	for _, taskID := range taskIDs {
		forced, err := service.ForceCancelExpired(ctx, taskID, graceSeconds)
		if err != nil {
			if firstError == nil {
				firstError = fmt.Errorf("force cancel task %s: %w", taskID, err)
			}
			continue
		}
		if forced {
			slog.Info("lease sweep force cancelled task", "task_id", taskID)
		}
	}
	return firstError
}

// expirePendingApprovals 将已过期的 pending 审批转为 expired 并逐行写审计。
// 条件 UPDATE 只命中真正被本次更新的行，重复执行或与 wait/decide 竞争时多余的一方得 0 行、不写重复审计。
func (service *Service) expirePendingApprovals(ctx context.Context, now time.Time, limit int) (int, error) {
	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return 0, fmt.Errorf("begin approval expiry sweep: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		UPDATE task_approvals
		   SET status = 'expired', decided_at = ?, decision_note = 'approval expired', updated_at = ?
		 WHERE id IN (
		       SELECT id FROM task_approvals
		        WHERE status = 'pending' AND expires_at <= ?
		        ORDER BY expires_at ASC
		        LIMIT ?
		 )
		RETURNING id, task_id, execution_id`,
		domain.FormatTime(now), domain.FormatTime(now), domain.FormatTime(now), limit)
	if err != nil {
		return 0, fmt.Errorf("expire pending approvals: %w", err)
	}

	type expiredApproval struct {
		approvalID  string
		taskID      string
		executionID string
	}
	expired := make([]expiredApproval, 0, limit)
	for rows.Next() {
		var item expiredApproval
		if err := rows.Scan(&item.approvalID, &item.taskID, &item.executionID); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan expired approval: %w", err)
		}
		expired = append(expired, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate expired approvals: %w", err)
	}
	rows.Close()

	for _, item := range expired {
		if err := insertAuditEvent(ctx, tx, auditEventInput{
			Action: "approval.expired", Actor: "system", TargetType: "approval",
			TargetID: item.approvalID, TaskID: item.taskID, ExecutionID: item.executionID,
			Details: map[string]any{"status": "expired", "reason": "sweep"},
		}, now); err != nil {
			return 0, err
		}
	}

	// 按 execution 去重：无残余 pending 且任务仍 waiting_approval 时恢复 running（同事务）。
	// 已 cancelled/终态任务不恢复（谓词限定 status='waiting_approval'）。
	seenExecution := make(map[string]bool)
	for _, item := range expired {
		if seenExecution[item.executionID] {
			continue
		}
		seenExecution[item.executionID] = true
		if err := revertTaskFromWaitingTx(ctx, tx, item.taskID, item.executionID, now); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit approval expiry sweep: %w", err)
	}
	for _, item := range expired {
		service.notifyApprovalChanged(item.approvalID)
	}
	return len(expired), nil
}

// markUnconfirmedApprovalsUnknown 将已决策但超送达期限仍未确认的审批标为 unknown（只改证据，不改任务去向）。
// 谓词带 reply_status=”，只对本次 RETURNING 的行写审计，重复执行 0 行 0 审计；迟到确认仍可按既有规则覆盖。
func (service *Service) markUnconfirmedApprovalsUnknown(ctx context.Context, now time.Time, limit int) (int, error) {
	cutoff := now.Add(-approvalDeliveryGrace)

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return 0, fmt.Errorf("begin unconfirmed approval sweep: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		UPDATE task_approvals
		   SET reply_status = 'unknown', updated_at = ?
		 WHERE id IN (
		       SELECT id FROM task_approvals
		        WHERE status IN ('approved', 'rejected')
		          AND reply_confirmed_at IS NULL
		          AND reply_status = ''
		          AND expires_at <= ?
		        ORDER BY expires_at ASC
		        LIMIT ?
		 )
		RETURNING id, task_id, execution_id, status`,
		domain.FormatTime(now), domain.FormatTime(cutoff), limit)
	if err != nil {
		return 0, fmt.Errorf("mark unconfirmed approvals unknown: %w", err)
	}

	type unconfirmedApproval struct {
		approvalID   string
		taskID       string
		executionID  string
		approvalStat string
	}
	marked := make([]unconfirmedApproval, 0, limit)
	for rows.Next() {
		var item unconfirmedApproval
		if err := rows.Scan(&item.approvalID, &item.taskID, &item.executionID, &item.approvalStat); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan unconfirmed approval: %w", err)
		}
		marked = append(marked, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate unconfirmed approvals: %w", err)
	}
	rows.Close()

	for _, item := range marked {
		if err := insertAuditEvent(ctx, tx, auditEventInput{
			Action: "approval.reply_unconfirmed", Actor: "system", TargetType: "approval",
			TargetID: item.approvalID, TaskID: item.taskID, ExecutionID: item.executionID,
			Details: map[string]any{"reason": "delivery_deadline", "previous_status": item.approvalStat},
		}, now); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit unconfirmed approval sweep: %w", err)
	}
	return len(marked), nil
}

// markExecutionApprovalsUnknown 在 execution 结束的同一事务内，把该轮已决策未确认的审批标为 unknown。
// 只改证据（reply_status/updated_at），不改审批 status、不改任务去向；带 reply_status=” 谓词，重复调用 0 行。
func markExecutionApprovalsUnknown(ctx context.Context, tx *sql.Tx, executionID string, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `
		UPDATE task_approvals
		   SET reply_status = 'unknown', updated_at = ?
		 WHERE execution_id = ?
		   AND status IN ('approved', 'rejected')
		   AND reply_confirmed_at IS NULL
		   AND reply_status = ''
		RETURNING id, task_id, status`,
		domain.FormatTime(now), executionID)
	if err != nil {
		return fmt.Errorf("mark unconfirmed approvals unknown for execution %s: %w", executionID, err)
	}

	type markedApproval struct {
		approvalID   string
		taskID       string
		approvalStat string
	}
	marked := make([]markedApproval, 0, 4)
	for rows.Next() {
		var item markedApproval
		if err := rows.Scan(&item.approvalID, &item.taskID, &item.approvalStat); err != nil {
			rows.Close()
			return fmt.Errorf("scan unconfirmed approval for execution %s: %w", executionID, err)
		}
		marked = append(marked, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate unconfirmed approvals for execution %s: %w", executionID, err)
	}
	rows.Close()

	for _, item := range marked {
		if err := insertAuditEvent(ctx, tx, auditEventInput{
			Action: "approval.reply_unconfirmed", Actor: "system", TargetType: "approval",
			TargetID: item.approvalID, TaskID: item.taskID, ExecutionID: executionID,
			Details: map[string]any{"reason": "execution_ended", "previous_status": item.approvalStat},
		}, now); err != nil {
			return err
		}
	}
	return nil
}

// hasUnconfirmedApprovedApproval 判断该轮是否存在「已批准但外部操作结果未得到可信确认」的审批。
// Hub 目前没有任何可信的工具执行结果证据：reply_status='once' 只证明 Worker 自报已把
// permission reply 发给 OpenCode（至多送达，不等于工具已执行）；tool_outcome 只存在于
// Worker 自报的审计 details 里，不落列、不可独立核验。因此只要存在 approved 审批
// 就算未确认、必须 Fail-Closed（U2），不按 reply_status 收窄——连库中异常组合
// approved+reject 也不放行（应用矩阵禁止该组合，探测不依赖矩阵正确性）。
func hasUnconfirmedApprovedApproval(ctx context.Context, tx *sql.Tx, executionID string) (bool, error) {
	var count int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM task_approvals
		 WHERE execution_id = ? AND status = 'approved'`,
		executionID).Scan(&count); err != nil {
		return false, fmt.Errorf("probe unconfirmed approved approvals for execution %s: %w", executionID, err)
	}
	return count > 0, nil
}
