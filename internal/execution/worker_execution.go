package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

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
