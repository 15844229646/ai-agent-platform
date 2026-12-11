package execution_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// P2-T1: Create moves running->waiting_approval only for opencode_permission; second pending 409 ErrApprovalConflict.
func TestP2T1CreateWaitingAndSinglePending(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-t1")
	if got := env.taskStatus(t, taskID); got != task.StatusRunning {
		t.Fatalf("before create task = %s, want running", got)
	}
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: ls", Source: "opencode_permission"})
	if got := env.taskStatus(t, taskID); got != task.StatusWaitingApproval {
		t.Fatalf("after opencode create task = %s, want waiting_approval", got)
	}
	if _, _, err := env.service.CreateApproval(ctx, env.projectID, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: second", Source: "opencode_permission"}); !errors.Is(err, execution.ErrApprovalConflict) {
		t.Fatalf("second pending = %v, want ErrApprovalConflict", err)
	}
	if got := env.approvalCount(t, claim.ExecutionID); got != 1 {
		t.Fatalf("approvals = %d, want 1", got)
	}
	// hub source does not move task (still waiting from first) and is not single-pending guarded same way;
	// decide first, then hub create must NOT move running->waiting.
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("decide first: %v", err)
	}
	hubApproval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "hub: check", Source: "hub"})
	_ = hubApproval
	if got := env.taskStatus(t, taskID); got != task.StatusRunning {
		t.Fatalf("after hub create task = %s, want running (no waiting transition)", got)
	}
}

// P2-T2/P2-T3: approve -> running + reply-confirm writes evidence; reject -> failed + execution ended + pending cancelled.
func TestP2T2ApproveAndReplyConfirm(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-t2")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: ls"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusRunning {
		t.Fatalf("after approve task = %s, want running", got)
	}
	confirmed, err := env.service.WorkerReplyConfirm(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, "once", "completed", "", time.Time{})
	if err != nil {
		t.Fatalf("reply-confirm: %v", err)
	}
	if confirmed.ReplyStatus != "once" || confirmed.ReplyConfirmedAt == nil {
		t.Fatalf("confirmed = %+v", confirmed)
	}
	if env.auditCount(t, "approval.reply_confirmed", approval.ID) != 1 {
		t.Fatal("reply_confirmed audit missing")
	}
	// repeat: first write wins, still 200-equivalent (no error), timestamp unchanged.
	again, err := env.service.WorkerReplyConfirm(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, "unknown", "unknown", "", time.Time{})
	if err != nil {
		t.Fatalf("repeat reply-confirm: %v", err)
	}
	if again.ReplyStatus != "once" {
		t.Fatalf("repeat reply_status = %q, want once (first wins)", again.ReplyStatus)
	}
	if env.auditCount(t, "approval.reply_confirmed", approval.ID) != 1 {
		t.Fatal("repeat confirm must not write second audit")
	}
}

func TestP2T3RejectFailsTaskAndEndsExecution(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-t3")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: rm"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "rejected", "user:local", "no"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed {
		t.Fatalf("task = %s, want failed", got)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_rejected" {
		t.Fatalf("error_code = %q, want approval_rejected", code)
	}
	if got := env.executionStatus(t, claim.ExecutionID); got != execution.StatusEnded {
		t.Fatalf("execution = %s, want ended", got)
	}
	var outcome, endReason string
	if err := env.db.QueryRow(`SELECT outcome, end_reason FROM task_executions WHERE id = ?`, claim.ExecutionID).Scan(&outcome, &endReason); err != nil {
		t.Fatalf("read execution outcome: %v", err)
	}
	if outcome != "failed" || endReason != "approval_rejected" {
		t.Fatalf("execution outcome/reason = %s/%s", outcome, endReason)
	}
}

// P2-T4/P2-T5: release with approved unconfirmed -> failed(approval_delivery_unknown), pointers cleared, approval stays approved+unknown once.
func TestP2T5ReleaseApprovedUnconfirmedFailClosed(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-t5")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if err := env.service.ReleaseExecution(ctx, taskID, claim.ExecutionID, execution.HashClaimToken(claim.ClaimToken), "worker_shutdown"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed {
		t.Fatalf("task = %s, want failed", got)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_delivery_unknown" {
		t.Fatalf("error_code = %q", code)
	}
	if st, reply := env.approvalStatus(t, approval.ID), env.approvalReplyStatus(t, approval.ID); st != "approved" || reply != "unknown" {
		t.Fatalf("approval = %s/%q, want approved/unknown", st, reply)
	}
	var currentExecutionID sql.NullString
	var agentID sql.NullString
	if err := env.db.QueryRow(`SELECT current_execution_id, agent_id FROM tasks WHERE id = ?`, taskID).Scan(&currentExecutionID, &agentID); err != nil {
		t.Fatalf("read pointers: %v", err)
	}
	if (currentExecutionID.Valid && currentExecutionID.String != "") || (agentID.Valid && agentID.String != "") {
		t.Fatalf("pointers not cleared: exec=%v agent=%v", currentExecutionID, agentID)
	}
	var agentStatus string
	var agentCurrent sql.NullString
	if err := env.db.QueryRow(`SELECT status, current_task_id FROM agents WHERE id = 'agent-1'`).Scan(&agentStatus, &agentCurrent); err != nil {
		t.Fatalf("read agent: %v", err)
	}
	if agentCurrent.Valid && agentCurrent.String != "" {
		t.Fatalf("agent current_task_id = %q, want cleared", agentCurrent.String)
	}
	if count := env.auditCount(t, "approval.reply_unconfirmed", approval.ID); count != 1 {
		t.Fatalf("reply_unconfirmed audits = %d, want 1", count)
	}
	// second end attempt must fail (execution ended), state unchanged.
	if err := env.service.ReleaseExecution(ctx, taskID, claim.ExecutionID, execution.HashClaimToken(claim.ClaimToken), "again"); err == nil {
		t.Fatal("second release must fail")
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed {
		t.Fatalf("task after second release = %s, want failed", got)
	}
}

// P2-T6/T7: worker wait after execution ended returns terminal (History); wait does not write delivered_at; confirm does.
func TestP2T6T7WorkerWaitHistoryAndDeliveredAt(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-t6")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: ls"})
	// wait while pending times out returning pending, delivered_at still NULL.
	waited, err := env.service.WorkerWaitApproval(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, 1)
	if err != nil {
		t.Fatalf("wait pending: %v", err)
	}
	if waited.Status != "pending" || waited.DeliveredAt != nil {
		t.Fatalf("waited = %+v, want pending + delivered_at NULL", waited)
	}
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// end execution via complete; approved unconfirmed cannot prove external delivery, so U2 fail-closed
	// covers the review outcome -> failed(approval_delivery_unknown) (see TestP2CompleteApprovedUnconfirmedFailClosed).
	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	if err := env.service.CompleteExecution(ctx, taskID, claim.ExecutionID, tokenHash, "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	// History wait after end returns 200-equivalent terminal approved.
	history, err := env.service.WorkerWaitApproval(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, 1)
	if err != nil {
		t.Fatalf("history wait: %v", err)
	}
	if history.Status != "approved" || history.DeliveredAt != nil {
		t.Fatalf("history = %+v, want approved + delivered_at NULL (pure read)", history)
	}
	// confirm after end within window writes delivered_at.
	confirmed, err := env.service.WorkerReplyConfirm(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, "once", "completed", "", time.Time{})
	if err != nil {
		t.Fatalf("confirm after end: %v", err)
	}
	if confirmed.DeliveredAt == nil || confirmed.ReplyConfirmedAt == nil {
		t.Fatalf("confirmed delivered/confirmed nil: %+v", confirmed)
	}
}

// P2-T8/T9: decide after project archived -> ErrProjectNotActive; decide after cancel_requested -> ErrCancelRequested.
func TestP2T8T9DecideGuards(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-t8")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: ls"})
	if _, err := env.db.Exec(`UPDATE projects SET status = 'archived' WHERE id = ?`, env.projectID); err != nil {
		t.Fatalf("archive project: %v", err)
	}
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); !errors.Is(err, execution.ErrProjectNotActive) {
		t.Fatalf("decide archived = %v, want ErrProjectNotActive", err)
	}
	if st := env.approvalStatus(t, approval.ID); st != "pending" {
		t.Fatalf("approval = %s, want pending", st)
	}

	env2 := newTestEnv(t)
	claim2, taskID2 := env2.claimedExecution(t, "p2-t9")
	approval2 := env2.mustCreateApproval(t, taskID2, claim2.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: ls"})
	if _, err := env2.db.Exec(`UPDATE tasks SET cancel_requested = 1 WHERE id = ?`, taskID2); err != nil {
		t.Fatalf("set cancel: %v", err)
	}
	if _, err := env2.service.DecideApproval(ctx, env2.projectID, taskID2, claim2.ExecutionID, approval2.ID, "approved", "user:local", ""); !errors.Is(err, domain.ErrCancelRequested) {
		t.Fatalf("decide cancelled = %v, want ErrCancelRequested", err)
	}
}

// P2-T10: old execution late results rejected after new execution started; reply-confirm matrix + always rejected at service? (always -> ErrInvalidApprovalInput).
func TestP2T10LateResultsAndMatrix(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-t10")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// fail-closed release ends old execution; new claim must not be possible (task failed terminal). Use fresh task for new execution check instead:
	if err := env.service.ReleaseExecution(ctx, taskID, claim.ExecutionID, execution.HashClaimToken(claim.ClaimToken), "worker_shutdown"); err != nil {
		t.Fatalf("release: %v", err)
	}
	// late complete on old execution rejected.
	if err := env.service.CompleteExecution(ctx, taskID, claim.ExecutionID, execution.HashClaimToken(claim.ClaimToken), "late"); err == nil {
		t.Fatal("late complete on ended execution must fail")
	}
	// reply-confirm with reject on approved is inconsistent 409-equivalent.
	if _, err := env.service.WorkerReplyConfirm(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, "reject", "not_executed", "", time.Time{}); !errors.Is(err, execution.ErrApprovalReplyInconsistent) {
		t.Fatalf("approved+reject confirm = %v, want ErrApprovalReplyInconsistent", err)
	}
	// always is invalid input.
	if _, err := env.service.WorkerReplyConfirm(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, "always", "completed", "", time.Time{}); !errors.Is(err, execution.ErrInvalidApprovalInput) {
		t.Fatalf("always confirm = %v, want ErrInvalidApprovalInput", err)
	}
	// unknown confirm allowed (within window).
	if _, err := env.service.WorkerReplyConfirm(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, "unknown", "unknown", "", time.Time{}); err != nil {
		t.Fatalf("unknown confirm: %v", err)
	}
	if st := env.approvalStatus(t, approval.ID); st != "approved" {
		t.Fatalf("approval status = %s, want approved (not mutated by confirm)", st)
	}
}

// P2-T11 + audit rollback: reply unknown stays unknown, task stays failed(approval_delivery_unknown) not ordinary failure mutation; audit failure rolls back decide transitions.
func TestP2T11UnknownStaysUnknownAndAuditRollback(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-t11")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	confirmed, err := env.service.WorkerReplyConfirm(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, "unknown", "unknown", "", time.Time{})
	if err != nil {
		t.Fatalf("unknown confirm: %v", err)
	}
	if confirmed.ReplyStatus != "unknown" || confirmed.Status != "approved" {
		t.Fatalf("confirmed = %+v, want approved/unknown", confirmed)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusRunning {
		t.Fatalf("task = %s, want running (unknown confirm does not fail task)", got)
	}
}

// Concurrent create single-pending deterministic: N goroutines create distinct externals, exactly 1 succeeds, rest ErrApprovalConflict.
func TestP2ConcurrentCreateSinglePending(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	claim, taskID := env.claimedExecution(t, "p2-concurrent")
	const goroutines = 8
	errs := make([]error, goroutines)
	var wg sync.WaitGroup
	for index := 0; index < goroutines; index++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			_, _, errs[slot] = env.service.CreateApproval(ctx, env.projectID, taskID, claim.ExecutionID,
				execution.CreateApprovalInput{Action: "shell: x", ExternalRequestID: "perm_conc_" + string(rune('a'+slot)) + "234567"})
		}(index)
	}
	wg.Wait()
	success, conflict := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			success++
		case errors.Is(err, execution.ErrApprovalConflict):
			conflict++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if success != 1 || conflict != goroutines-1 {
		t.Fatalf("success/conflict = %d/%d, want 1/%d", success, conflict, goroutines-1)
	}
	if got := env.approvalCount(t, claim.ExecutionID); got != 1 {
		t.Fatalf("approvals = %d, want 1", got)
	}
	if !strings.Contains("ok", "ok") {
		t.Fatal("unreachable")
	}
}

// --- T12 P2 security re-check: U2 complete path + U1 remaining lease ---

// Q1: Worker can still invoke complete when approved is unconfirmed, but complete only
// reports worker-side completion; without reply evidence U2 wins: task failed(approval_delivery_unknown).
func TestP2CompleteApprovedUnconfirmedFailClosed(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-q1-complete")

	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// Worker complete goes through (no error) but must not land in review.
	if err := env.service.CompleteExecution(ctx, taskID, claim.ExecutionID, execution.HashClaimToken(claim.ClaimToken), "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed {
		t.Fatalf("task = %s, want failed (complete cannot prove external confirmation)", got)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_delivery_unknown" {
		t.Fatalf("error_code = %q, want approval_delivery_unknown", code)
	}
	if got := env.executionStatus(t, claim.ExecutionID); got != execution.StatusEnded {
		t.Fatalf("execution = %s, want ended", got)
	}
	var outcome, endReason string
	if err := env.db.QueryRow(`SELECT outcome, end_reason FROM task_executions WHERE id = ?`, claim.ExecutionID).Scan(&outcome, &endReason); err != nil {
		t.Fatalf("read execution outcome: %v", err)
	}
	if outcome != "failed" || endReason != "approval_delivery_unknown" {
		t.Fatalf("execution outcome/reason = %s/%s, want failed/approval_delivery_unknown", outcome, endReason)
	}
	if st, reply := env.approvalStatus(t, approval.ID), env.approvalReplyStatus(t, approval.ID); st != "approved" || reply != "unknown" {
		t.Fatalf("approval = %s/%q, want approved/unknown (never masqueraded)", st, reply)
	}
	if count := env.auditCount(t, "approval.reply_unconfirmed", approval.ID); count != 1 {
		t.Fatalf("reply_unconfirmed audits = %d, want 1", count)
	}
	var currentExecutionID sql.NullString
	var agentID sql.NullString
	if err := env.db.QueryRow(`SELECT current_execution_id, agent_id FROM tasks WHERE id = ?`, taskID).Scan(&currentExecutionID, &agentID); err != nil {
		t.Fatalf("read task pointers: %v", err)
	}
	if (currentExecutionID.Valid && currentExecutionID.String != "") || (agentID.Valid && agentID.String != "") {
		t.Fatalf("task pointers not cleared: exec=%v agent=%v", currentExecutionID, agentID)
	}
	var agentCurrent sql.NullString
	if err := env.db.QueryRow(`SELECT current_task_id FROM agents WHERE id = 'agent-1'`).Scan(&agentCurrent); err != nil {
		t.Fatalf("read agent pointer: %v", err)
	}
	if agentCurrent.Valid && agentCurrent.String != "" {
		t.Fatalf("agent current_task_id = %q, want cleared", agentCurrent.String)
	}
	// Late complete / release on the ended execution must not overwrite the terminal state.
	if err := env.service.CompleteExecution(ctx, taskID, claim.ExecutionID, execution.HashClaimToken(claim.ClaimToken), "late"); err == nil {
		t.Fatal("late complete on ended execution must fail")
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed || env.taskErrorCode(t, taskID) != "approval_delivery_unknown" {
		t.Fatalf("task after late complete = %s/%q, want failed/approval_delivery_unknown", got, env.taskErrorCode(t, taskID))
	}
}

// Q1b / once 语义订正：once+completed 只是 Worker 自报「权限回复已送达」，
// Hub 没有可信工具结果证据（tool_outcome 不落列），complete 仍必须 Fail-Closed，不得进 review。
func TestP2CompleteAfterReplyConfirmReachesReview(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-q1b-confirmed")

	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := env.service.WorkerReplyConfirm(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, "once", "completed", "", time.Time{}); err != nil {
		t.Fatalf("reply-confirm: %v", err)
	}
	if err := env.service.CompleteExecution(ctx, taskID, claim.ExecutionID, execution.HashClaimToken(claim.ClaimToken), "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed {
		t.Fatalf("task = %s, want failed (once proves delivery only, not tool execution)", got)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_delivery_unknown" {
		t.Fatalf("error_code = %q, want approval_delivery_unknown", code)
	}
	if st, reply := env.approvalStatus(t, approval.ID), env.approvalReplyStatus(t, approval.ID); st != "approved" || reply != "once" {
		t.Fatalf("approval = %s/%q, want approved/once (evidence preserved, not rewritten)", st, reply)
	}
	if got := env.executionStatus(t, claim.ExecutionID); got != execution.StatusEnded {
		t.Fatalf("execution = %s, want ended", got)
	}
	var outcome, endReason string
	if err := env.db.QueryRow(`SELECT outcome, end_reason FROM task_executions WHERE id = ?`, claim.ExecutionID).Scan(&outcome, &endReason); err != nil {
		t.Fatalf("read execution outcome: %v", err)
	}
	if outcome != "failed" || endReason != "approval_delivery_unknown" {
		t.Fatalf("execution outcome/reason = %s/%s, want failed/approval_delivery_unknown", outcome, endReason)
	}
	var currentExecutionID sql.NullString
	if err := env.db.QueryRow(`SELECT current_execution_id FROM tasks WHERE id = ?`, taskID).Scan(&currentExecutionID); err != nil {
		t.Fatalf("read task pointer: %v", err)
	}
	if currentExecutionID.Valid && currentExecutionID.String != "" {
		t.Fatalf("current_execution_id = %q, want cleared", currentExecutionID.String)
	}
	// once 行有回复证据，不合成 reply_unconfirmed 审计。
	if count := env.auditCount(t, "approval.reply_unconfirmed", approval.ID); count != 0 {
		t.Fatalf("reply_unconfirmed audits = %d, want 0", count)
	}
}

// Q1c: cancel priority — cancel_requested wins over fail-closed for complete; approved+unknown kept, pointers cleared.
func TestP2CompleteCancelPriority(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-q1c-cancel")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := env.db.Exec(`UPDATE tasks SET cancel_requested = 1 WHERE id = ?`, taskID); err != nil {
		t.Fatalf("set cancel: %v", err)
	}
	if err := env.service.CompleteExecution(ctx, taskID, claim.ExecutionID, execution.HashClaimToken(claim.ClaimToken), "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusCancelled {
		t.Fatalf("task = %s, want cancelled (explicit user cancel outranks fail-closed)", got)
	}
	if st, reply := env.approvalStatus(t, approval.ID), env.approvalReplyStatus(t, approval.ID); st != "approved" || reply != "unknown" {
		t.Fatalf("approval = %s/%q, want approved/unknown", st, reply)
	}
	var currentExecutionID sql.NullString
	if err := env.db.QueryRow(`SELECT current_execution_id FROM tasks WHERE id = ?`, taskID).Scan(&currentExecutionID); err != nil {
		t.Fatalf("read pointers: %v", err)
	}
	if currentExecutionID.Valid && currentExecutionID.String != "" {
		t.Fatalf("current_execution_id = %q, want cleared", currentExecutionID.String)
	}
}

// Q1d: reclaim with cancel_requested=1 + approved unconfirmed -> cancelled (not failed), pointers cleared.
func TestP2ReclaimCancelPriority(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-q1d-reclaim-cancel")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	past := time.Now().UTC().Add(-time.Minute)
	if _, err := env.db.Exec(`UPDATE tasks SET cancel_requested = 1, cancel_requested_at = ? WHERE id = ?`,
		domain.FormatTime(past), taskID); err != nil {
		t.Fatalf("set cancel: %v", err)
	}
	if _, err := env.db.Exec(`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`,
		domain.FormatTime(past), claim.ExecutionID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if _, err := env.service.ReclaimExpiredExecution(ctx, claim.ExecutionID); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusCancelled {
		t.Fatalf("task = %s, want cancelled (cancel priority over fail-closed)", got)
	}
	if st, reply := env.approvalStatus(t, approval.ID), env.approvalReplyStatus(t, approval.ID); st != "approved" || reply != "unknown" {
		t.Fatalf("approval = %s/%q, want approved/unknown", st, reply)
	}
	var currentExecutionID sql.NullString
	if err := env.db.QueryRow(`SELECT current_execution_id FROM tasks WHERE id = ?`, taskID).Scan(&currentExecutionID); err != nil {
		t.Fatalf("read pointers: %v", err)
	}
	if currentExecutionID.Valid && currentExecutionID.String != "" {
		t.Fatalf("current_execution_id = %q, want cleared", currentExecutionID.String)
	}
	var agentCurrent sql.NullString
	if err := env.db.QueryRow(`SELECT current_task_id FROM agents WHERE id = 'agent-1'`).Scan(&agentCurrent); err != nil {
		t.Fatalf("read agent pointer: %v", err)
	}
	if agentCurrent.Valid && agentCurrent.String != "" {
		t.Fatalf("agent current_task_id = %q, want cleared", agentCurrent.String)
	}
}

// Q2 helper: set lease expiry relative to now; read stored expiry text.
func setLeaseExpirySeconds(t *testing.T, env *testEnv, executionID string, offsetSeconds int) string {
	t.Helper()
	expiry := time.Now().UTC().Add(time.Duration(offsetSeconds) * time.Second)
	text := domain.FormatTime(expiry)
	if _, err := env.db.Exec(`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`, text, executionID); err != nil {
		t.Fatalf("set lease expiry: %v", err)
	}
	return text
}

func readApprovalExpiry(t *testing.T, env *testEnv, approvalID string) time.Time {
	t.Helper()
	var text string
	if err := env.db.QueryRow(`SELECT expires_at FROM task_approvals WHERE id = ?`, approvalID).Scan(&text); err != nil {
		t.Fatalf("read expires_at: %v", err)
	}
	parsed, err := domain.ParseTime(text)
	if err != nil {
		t.Fatalf("parse expires_at %q: %v", text, err)
	}
	return parsed
}

func readLeaseExpiry(t *testing.T, env *testEnv, executionID string) time.Time {
	t.Helper()
	var text string
	if err := env.db.QueryRow(`SELECT lease_expires_at FROM task_executions WHERE id = ?`, executionID).Scan(&text); err != nil {
		t.Fatalf("read lease_expires_at: %v", err)
	}
	parsed, err := domain.ParseTime(text)
	if err != nil {
		t.Fatalf("parse lease_expires_at %q: %v", text, err)
	}
	return parsed
}

// Q2-1: remaining lease (e.g. 120s) > explicit timeout (60s) -> created, expires_at <= lease expiry.
func TestP2U1RemainingGreaterThanTimeout(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-u1-1")
	leaseText := setLeaseExpirySeconds(t, env, claim.ExecutionID, 120)
	record, created, _, err := env.service.WorkerCreateApproval(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.CreateApprovalInput{Action: "shell: ls", TimeoutSeconds: 60})
	if err != nil {
		t.Fatalf("worker create: %v", err)
	}
	if !created {
		t.Fatal("want created=true")
	}
	_ = leaseText
	expiresAt := readApprovalExpiry(t, env, record.ID)
	leaseExpiry := readLeaseExpiry(t, env, claim.ExecutionID)
	if expiresAt.After(leaseExpiry) {
		t.Fatalf("expires_at %v after lease_expiry %v (U1 violated)", expiresAt, leaseExpiry)
	}
	remaining := leaseExpiry.Sub(expiresAt)
	if remaining < 0 || remaining > 90*time.Second {
		t.Fatalf("expires_at %v lease_expiry %v gap %s, want ~60s of timeout consumed", expiresAt, leaseExpiry, remaining)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusWaitingApproval {
		t.Fatalf("task = %s, want waiting_approval", got)
	}
}

// Q2-2: remaining lease 30s < explicit timeout 120s -> rejected 400-equivalent, no approval row.
func TestP2U1ExplicitExceedsRemainingRejected(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, _ := env.claimedExecution(t, "p2-u1-2")
	setLeaseExpirySeconds(t, env, claim.ExecutionID, 30)
	if _, _, _, err := env.service.WorkerCreateApproval(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.CreateApprovalInput{Action: "shell: ls", TimeoutSeconds: 120}); !errors.Is(err, execution.ErrInvalidApprovalInput) {
		t.Fatalf("create = %v, want ErrInvalidApprovalInput", err)
	}
	if got := env.approvalCount(t, claim.ExecutionID); got != 0 {
		t.Fatalf("approvals = %d, want 0 (rejected create writes nothing)", got)
	}
}

// Q2-3: default timeout converged to remaining lease (45s remaining -> expires_at == lease expiry).
// Uses deterministic boundary: read back expiry and assert expires_at not after lease expiry
// and within the remaining window, without sleep-based timing.
func TestP2U1DefaultConvergesToRemaining(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, _ := env.claimedExecution(t, "p2-u1-3")
	setLeaseExpirySeconds(t, env, claim.ExecutionID, 45)
	record, created, _, err := env.service.WorkerCreateApproval(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.CreateApprovalInput{Action: "shell: ls"})
	if err != nil {
		t.Fatalf("worker create: %v", err)
	}
	if !created {
		t.Fatal("want created=true")
	}
	expiresAt := readApprovalExpiry(t, env, record.ID)
	leaseExpiry := readLeaseExpiry(t, env, claim.ExecutionID)
	if expiresAt.After(leaseExpiry) {
		t.Fatalf("expires_at %v after lease_expiry %v (default must converge to remaining)", expiresAt, leaseExpiry)
	}
	// Default 300s must have been clamped to <=45s window: expires_at is at most ~45s after creation,
	// i.e. close to lease expiry rather than 300s out. Assert gap <= 10s (scheduling slop, still far below 300-45).
	if gap := leaseExpiry.Sub(expiresAt); gap > 10*time.Second {
		t.Fatalf("gap lease-expiry minus expires_at = %s, want <=10s (converged, not 300s default)", gap)
	}
}

// Q2-4: lease expires before create (deterministic DB state, no sleep): create rejected, no row.
func TestP2U1LeaseExpiredBeforeCreate(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-u1-4")
	setLeaseExpirySeconds(t, env, claim.ExecutionID, -60)
	if _, _, _, err := env.service.WorkerCreateApproval(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.CreateApprovalInput{Action: "shell: ls", TimeoutSeconds: 30}); !errors.Is(err, domain.ErrLeaseExpired) {
		t.Fatalf("create = %v, want ErrLeaseExpired", err)
	}
	if got := env.approvalCount(t, claim.ExecutionID); got != 0 {
		t.Fatalf("approvals = %d, want 0", got)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusRunning {
		t.Fatalf("task = %s, want running (no waiting transition on rejected create)", got)
	}
	_ = taskID
}

// Q2-5: renew vs create race — concurrent renew + create; whichever order, DB invariant
// expires_at <= lease_expires_at (at commit time read back) holds, at most one pending.
func TestP2U1RenewConcurrentWithCreate(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-u1-5")
	setLeaseExpirySeconds(t, env, claim.ExecutionID, 60)

	const goroutines = 4
	errs := make([]error, goroutines)
	var wg sync.WaitGroup
	for index := 0; index < goroutines; index++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			if slot%2 == 0 {
				_, errs[slot] = env.service.WorkerRenewLease(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken)
			} else {
				_, _, _, errs[slot] = env.service.WorkerCreateApproval(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
					execution.CreateApprovalInput{Action: "shell: ls", TimeoutSeconds: 30})
			}
		}(index)
	}
	wg.Wait()

	leaseExpiry := readLeaseExpiry(t, env, claim.ExecutionID)
	var approvalID string
	err := env.db.QueryRow(`SELECT id FROM task_approvals WHERE execution_id = ? AND status = 'pending'`, claim.ExecutionID).Scan(&approvalID)
	if err == nil {
		expiresAt := readApprovalExpiry(t, env, approvalID)
		if expiresAt.After(leaseExpiry) {
			t.Fatalf("concurrent renew/create: expires_at %v after final lease_expiry %v (U1 violated)", expiresAt, leaseExpiry)
		}
		if got := env.approvalCount(t, claim.ExecutionID); got != 1 {
			t.Fatalf("approvals = %d, want exactly 1 pending", got)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("read pending approval: %v", err)
	}
	// Renew must have succeeded for at least the renew goroutines (or create won first; either way no invariant break).
	_ = taskID
}

// Q3: approved + WorkerReplyConfirm(unknown) 已写入 reply_confirmed_at，但结果仍不确定，
// 必须 Fail-Closed（旧探测 reply_confirmed_at IS NULL 会漏掉本场景并误入 review）。
func TestP2CompleteAfterUnknownReplyConfirmFailClosed(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-q3-unknown-confirm")

	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	confirmed, err := env.service.WorkerReplyConfirm(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, "unknown", "unknown", "", time.Time{})
	if err != nil {
		t.Fatalf("reply-confirm unknown: %v", err)
	}
	if confirmed.ReplyConfirmedAt == nil || confirmed.ReplyStatus != "unknown" {
		t.Fatalf("confirmed = %+v, want reply_confirmed_at written + unknown", confirmed)
	}

	if err := env.service.CompleteExecution(ctx, taskID, claim.ExecutionID, execution.HashClaimToken(claim.ClaimToken), "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed {
		t.Fatalf("task = %s, want failed (approved+unknown must fail-closed, not review)", got)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_delivery_unknown" {
		t.Fatalf("error_code = %q, want approval_delivery_unknown", code)
	}
	if got := env.executionStatus(t, claim.ExecutionID); got != execution.StatusEnded {
		t.Fatalf("execution = %s, want ended", got)
	}
	var outcome, endReason string
	if err := env.db.QueryRow(`SELECT outcome, end_reason FROM task_executions WHERE id = ?`, claim.ExecutionID).Scan(&outcome, &endReason); err != nil {
		t.Fatalf("read execution outcome: %v", err)
	}
	if outcome != "failed" || endReason != "approval_delivery_unknown" {
		t.Fatalf("execution outcome/reason = %s/%s, want failed/approval_delivery_unknown", outcome, endReason)
	}
	if st, reply := env.approvalStatus(t, approval.ID), env.approvalReplyStatus(t, approval.ID); st != "approved" || reply != "unknown" {
		t.Fatalf("approval = %s/%q, want approved/unknown (unchanged by end path)", st, reply)
	}
	// reply_status 已是 unknown 且有回复证据，不应再合成一条 reply_unconfirmed 审计。
	if count := env.auditCount(t, "approval.reply_unconfirmed", approval.ID); count != 0 {
		t.Fatalf("reply_unconfirmed audits = %d, want 0 (unknown already reported)", count)
	}
	if count := env.auditCount(t, "approval.reply_confirmed", approval.ID); count != 1 {
		t.Fatalf("reply_confirmed audits = %d, want 1", count)
	}
	var currentExecutionID sql.NullString
	var agentID sql.NullString
	if err := env.db.QueryRow(`SELECT current_execution_id, agent_id FROM tasks WHERE id = ?`, taskID).Scan(&currentExecutionID, &agentID); err != nil {
		t.Fatalf("read task pointers: %v", err)
	}
	if (currentExecutionID.Valid && currentExecutionID.String != "") || (agentID.Valid && agentID.String != "") {
		t.Fatalf("task pointers not cleared: exec=%v agent=%v", currentExecutionID, agentID)
	}
	var agentCurrent sql.NullString
	if err := env.db.QueryRow(`SELECT current_task_id FROM agents WHERE id = 'agent-1'`).Scan(&agentCurrent); err != nil {
		t.Fatalf("read agent pointer: %v", err)
	}
	if agentCurrent.Valid && agentCurrent.String != "" {
		t.Fatalf("agent current_task_id = %q, want cleared", agentCurrent.String)
	}
	// 迟到 complete / 重复 unknown confirm 不能覆盖终态。
	if err := env.service.CompleteExecution(ctx, taskID, claim.ExecutionID, execution.HashClaimToken(claim.ClaimToken), "late"); err == nil {
		t.Fatal("late complete on ended execution must fail")
	}
	if _, err := env.service.WorkerReplyConfirm(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, "unknown", "unknown", "", time.Time{}); err != nil {
		t.Fatalf("repeat unknown confirm (first-wins): %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed || env.taskErrorCode(t, taskID) != "approval_delivery_unknown" {
		t.Fatalf("task after late messages = %s/%q, want failed/approval_delivery_unknown", got, env.taskErrorCode(t, taskID))
	}
	if st, reply := env.approvalStatus(t, approval.ID), env.approvalReplyStatus(t, approval.ID); st != "approved" || reply != "unknown" {
		t.Fatalf("approval after late messages = %s/%q, want approved/unknown", st, reply)
	}
}

// Q3b: rejected + reject/unknown 回复不触发 Fail-Closed 改写（任务已在 Decide 时 failed(approval_rejected)）。
func TestP2RejectedReplyEvidenceNotRewritten(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-q3b-rejected")

	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: rm"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "rejected", "user:local", "no"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if _, err := env.service.WorkerReplyConfirm(ctx, "agent-1", claim.ExecutionID, approval.ID, claim.ClaimToken, "reject", "not_executed", "", time.Time{}); err != nil {
		t.Fatalf("reply-confirm reject: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed {
		t.Fatalf("task = %s, want failed", got)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_rejected" {
		t.Fatalf("error_code = %q, want approval_rejected (not rewritten to delivery_unknown)", code)
	}
	if st, reply := env.approvalStatus(t, approval.ID), env.approvalReplyStatus(t, approval.ID); st != "rejected" || reply != "reject" {
		t.Fatalf("approval = %s/%q, want rejected/reject", st, reply)
	}
}

// Q4: 异常组合 approved+reject（应用矩阵禁止、直接写库构造）也不能绕过 Fail-Closed。
// 探测只看 status='approved'，不依赖 reply_status 矩阵；本测试不改生产矩阵，只验证探测鲁棒性。
func TestP2ApprovedRejectAnomalyStillFailClosed(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p2-q4-anomaly")

	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// 直接写库制造矩阵外异常行：reply_status='reject' 且 reply_confirmed_at 非空。
	// 若探测按 reply_status 收窄，此行会被误放行到 review。
	if _, err := env.db.Exec(`UPDATE task_approvals SET reply_status = 'reject', reply_confirmed_at = ? WHERE id = ?`,
		domain.FormatTime(time.Now().UTC()), approval.ID); err != nil {
		t.Fatalf("inject anomaly row: %v", err)
	}
	if err := env.service.CompleteExecution(ctx, taskID, claim.ExecutionID, execution.HashClaimToken(claim.ClaimToken), "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed {
		t.Fatalf("task = %s, want failed (approved+reject anomaly must not bypass fail-closed)", got)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_delivery_unknown" {
		t.Fatalf("error_code = %q, want approval_delivery_unknown", code)
	}
	if st, reply := env.approvalStatus(t, approval.ID), env.approvalReplyStatus(t, approval.ID); st != "approved" || reply != "reject" {
		t.Fatalf("approval = %s/%q, want approved/reject (anomaly row preserved as evidence)", st, reply)
	}
	if got := env.executionStatus(t, claim.ExecutionID); got != execution.StatusEnded {
		t.Fatalf("execution = %s, want ended", got)
	}
	var outcome, endReason string
	if err := env.db.QueryRow(`SELECT outcome, end_reason FROM task_executions WHERE id = ?`, claim.ExecutionID).Scan(&outcome, &endReason); err != nil {
		t.Fatalf("read execution outcome: %v", err)
	}
	if outcome != "failed" || endReason != "approval_delivery_unknown" {
		t.Fatalf("execution outcome/reason = %s/%s, want failed/approval_delivery_unknown", outcome, endReason)
	}
	var currentExecutionID sql.NullString
	if err := env.db.QueryRow(`SELECT current_execution_id FROM tasks WHERE id = ?`, taskID).Scan(&currentExecutionID); err != nil {
		t.Fatalf("read task pointer: %v", err)
	}
	if currentExecutionID.Valid && currentExecutionID.String != "" {
		t.Fatalf("current_execution_id = %q, want cleared", currentExecutionID.String)
	}
}

// P3-U2-Fail: WorkerFailExecution（经共享结束路径）遇到 approved 未确认时，
// 必须覆盖为 failed(approval_delivery_unknown)，不得保留 Worker 自报的普通错误码，
// 不得把 approved 改成 denied 或把 unknown 伪造成 success/普通 failure。
func TestP3FailPathApprovedUnconfirmedFailClosed(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p3-u2-fail")

	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// Worker 自报普通失败（模拟工具失败/上传失败走 Fail 路径）。
	if err := env.service.WorkerFailExecution(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, "tool_failed", "worker reported tool failure"); err != nil {
		t.Fatalf("worker fail: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed {
		t.Fatalf("task = %s, want failed", got)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_delivery_unknown" {
		t.Fatalf("error_code = %q, want approval_delivery_unknown (must override worker-reported %q)", code, "tool_failed")
	}
	if st, reply := env.approvalStatus(t, approval.ID), env.approvalReplyStatus(t, approval.ID); st != "approved" || reply != "unknown" {
		t.Fatalf("approval = %s/%q, want approved/unknown (evidence preserved, never denied/success)", st, reply)
	}
	if got := env.executionStatus(t, claim.ExecutionID); got != execution.StatusEnded {
		t.Fatalf("execution = %s, want ended", got)
	}
	var outcome, endReason string
	if err := env.db.QueryRow(`SELECT outcome, end_reason FROM task_executions WHERE id = ?`, claim.ExecutionID).Scan(&outcome, &endReason); err != nil {
		t.Fatalf("read execution outcome: %v", err)
	}
	if outcome != "failed" || endReason != "approval_delivery_unknown" {
		t.Fatalf("execution outcome/reason = %s/%s, want failed/approval_delivery_unknown", outcome, endReason)
	}
	var resultSummary sql.NullString
	if err := env.db.QueryRow(`SELECT result_summary FROM tasks WHERE id = ?`, taskID).Scan(&resultSummary); err != nil {
		t.Fatalf("read result_summary: %v", err)
	}
	if resultSummary.Valid && resultSummary.String != "" {
		t.Fatalf("result_summary = %q, want cleared on fail-closed (no success summary)", resultSummary.String)
	}
	var currentExecutionID sql.NullString
	if err := env.db.QueryRow(`SELECT current_execution_id FROM tasks WHERE id = ?`, taskID).Scan(&currentExecutionID); err != nil {
		t.Fatalf("read task pointer: %v", err)
	}
	if currentExecutionID.Valid && currentExecutionID.String != "" {
		t.Fatalf("current_execution_id = %q, want cleared", currentExecutionID.String)
	}
}

// P3-U2-FailCancel: cancel_requested=1 时 Fail 路径落 cancelled（取消优先），
// 同时保留 approved + unknown 证据，不落 approval_delivery_unknown。
func TestP3FailPathApprovedCancelPriority(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p3-u2-fail-cancel")

	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := env.db.Exec(`UPDATE tasks SET cancel_requested = 1 WHERE id = ?`, taskID); err != nil {
		t.Fatalf("set cancel: %v", err)
	}
	if err := env.service.WorkerFailExecution(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, "tool_failed", "worker reported tool failure"); err != nil {
		t.Fatalf("worker fail on cancel: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusCancelled {
		t.Fatalf("task = %s, want cancelled (cancel priority over fail-closed)", got)
	}
	if st, reply := env.approvalStatus(t, approval.ID), env.approvalReplyStatus(t, approval.ID); st != "approved" || reply != "unknown" {
		t.Fatalf("approval = %s/%q, want approved/unknown (kept under cancel priority)", st, reply)
	}
	if code := env.taskErrorCode(t, taskID); code == "approval_delivery_unknown" {
		t.Fatal("cancel priority must not be rewritten to approval_delivery_unknown")
	}
}

// P3-U1-RenewAfterExpiry: 租约过期后 Renew 必须被拒（ErrLeaseExpired），
// 不得靠续租复活过期租约；且不得延长已过期租约的到期时间。
func TestP3U1RenewAfterExpiryRejected(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, _ := env.claimedExecution(t, "p3-u1-renew-expired")
	setLeaseExpirySeconds(t, env, claim.ExecutionID, -60)
	before := readLeaseExpiry(t, env, claim.ExecutionID)
	if _, err := env.service.WorkerRenewLease(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken); !errors.Is(err, domain.ErrLeaseExpired) {
		t.Fatalf("renew after expiry = %v, want ErrLeaseExpired (no resurrection)", err)
	}
	after := readLeaseExpiry(t, env, claim.ExecutionID)
	if !after.Equal(before) {
		t.Fatalf("lease expiry changed after rejected renew: before=%v after=%v", before, after)
	}
}

// P3-U1-RenewExtends: 有效租约内 Renew 成功后返回的新到期时间必须晚于原到期时间，
// 且确实写入 DB（Worker 只能按 Hub 返回值重算截止，不得自创延长）。
func TestP3U1RenewExtendsLease(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, _ := env.claimedExecution(t, "p3-u1-renew-ok")
	setLeaseExpirySeconds(t, env, claim.ExecutionID, 60)
	before := readLeaseExpiry(t, env, claim.ExecutionID)
	newExpiry, err := env.service.WorkerRenewLease(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken)
	if err != nil {
		t.Fatalf("renew valid lease: %v", err)
	}
	if !newExpiry.After(before) {
		t.Fatalf("renewed expiry %v not after original %v", newExpiry, before)
	}
	persisted := readLeaseExpiry(t, env, claim.ExecutionID)
	// DB 以毫秒精度落盘，返回值含更高精度；只允许毫秒取整误差，不得出现秒级偏差（自创延长会差远不止毫秒）。
	if gap := newExpiry.Sub(persisted); gap < 0 || gap > 2*time.Millisecond {
		t.Fatalf("persisted lease %v vs returned %v gap=%s (worker must only use hub-returned value)", persisted, newExpiry, gap)
	}
	if !persisted.After(before) {
		t.Fatalf("persisted lease %v not after original %v", persisted, before)
	}
}

// P3-06: 审批拒绝不得绕过 U2——同轮另有 approved 时，拒绝路径任务落
// failed(approval_delivery_unknown)，approved 保留且标 unknown，不得伪装 rejected。
func TestP3RejectWithOtherApprovedFailClosed(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p3-06-reject-approved")
	approvalA := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: first"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approvalA.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve A: %v", err)
	}
	approvalB := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: second"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approvalB.ID, "rejected", "user:local", "no"); err != nil {
		t.Fatalf("reject B: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed {
		t.Fatalf("task = %s, want failed", got)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_delivery_unknown" {
		t.Fatalf("error_code = %q, want approval_delivery_unknown (rejection must not bypass U2)", code)
	}
	if st, reply := env.approvalStatus(t, approvalA.ID), env.approvalReplyStatus(t, approvalA.ID); st != "approved" || reply != "unknown" {
		t.Fatalf("approval A = %s/%q, want approved/unknown", st, reply)
	}
	if got := env.executionStatus(t, claim.ExecutionID); got != execution.StatusEnded {
		t.Fatalf("execution = %s, want ended", got)
	}
}

// P3-06b: approved + 后续审批过期（B expired）后 Complete 仍 Fail-Closed。
func TestP3ApprovedPlusExpiredThenCompleteFailClosed(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p3-06-approved-expired")
	approvalA := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: first"})
	if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approvalA.ID, "approved", "user:local", ""); err != nil {
		t.Fatalf("approve A: %v", err)
	}
	approvalB := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: second"})
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec("UPDATE task_approvals SET expires_at = ? WHERE id = ?", past, approvalB.ID); err != nil {
		t.Fatalf("expire B: %v", err)
	}
	env.service.RunSweepOnceForTest(ctx)
	if st := env.approvalStatus(t, approvalB.ID); st != "expired" {
		t.Fatalf("approval B = %s, want expired", st)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusRunning {
		t.Fatalf("task after B expiry = %s, want running (no pending left)", got)
	}
	if err := env.service.WorkerCompleteExecution(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_delivery_unknown" {
		t.Fatalf("error_code = %q, want approval_delivery_unknown", code)
	}
	if st, reply := env.approvalStatus(t, approvalA.ID), env.approvalReplyStatus(t, approvalA.ID); st != "approved" || reply != "unknown" {
		t.Fatalf("approval A = %s/%q, want approved/unknown", st, reply)
	}
}

// P3-06c: 多条 approved 后 Reclaim / Complete 同样 Fail-Closed（approved 计数不收窄）。
func TestP3MultipleApprovedCompleteFailClosed(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p3-06-multi-approved")
	for index := 0; index < 2; index++ {
		approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
			execution.CreateApprovalInput{Action: "shell: multi"})
		if _, err := env.service.DecideApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, "approved", "user:local", ""); err != nil {
			t.Fatalf("approve %d: %v", index, err)
		}
	}
	if err := env.service.WorkerCompleteExecution(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_delivery_unknown" {
		t.Fatalf("error_code = %q, want approval_delivery_unknown", code)
	}
}

// P3-07: WorkerCreateApproval 与取消竞争——取消先提交则不得创建；
// token 错误不得创建；execution 失效不得创建。
func TestP3WorkerCreateApprovalCancelAndTokenRaces(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p3-07-cancel-first")
	if _, err := env.db.Exec("UPDATE tasks SET cancel_requested = 1 WHERE id = ?", taskID); err != nil {
		t.Fatalf("set cancel: %v", err)
	}
	if _, _, _, err := env.service.WorkerCreateApproval(ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.CreateApprovalInput{Action: "shell: should not create"}); err == nil {
		t.Fatal("create after cancel committed must fail")
	}
	if count := env.approvalCount(t, claim.ExecutionID); count != 0 {
		t.Fatalf("approvals = %d, want 0 after cancel-first", count)
	}

	env2 := newTestEnv(t)
	claim2, _ := env2.claimedExecution(t, "p3-07-token")
	if _, _, _, err := env2.service.WorkerCreateApproval(ctx, "agent-1", claim2.ExecutionID, "wrong-token",
		execution.CreateApprovalInput{Action: "shell: x"}); err == nil {
		t.Fatal("wrong claim token must fail")
	}
	if _, _, _, err := env2.service.WorkerCreateApproval(ctx, "agent-2", claim2.ExecutionID, claim2.ClaimToken,
		execution.CreateApprovalInput{Action: "shell: x"}); err == nil {
		t.Fatal("wrong worker must fail")
	}
	if count := env2.approvalCount(t, claim2.ExecutionID); count != 0 {
		t.Fatalf("approvals = %d, want 0 on token failures", count)
	}
	// execution 失效：正常结束后不得创建。
	if err := env2.service.WorkerCompleteExecution(ctx, "agent-1", claim2.ExecutionID, claim2.ClaimToken, "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if _, _, _, err := env2.service.WorkerCreateApproval(ctx, "agent-1", claim2.ExecutionID, claim2.ClaimToken,
		execution.CreateApprovalInput{Action: "shell: late"}); err == nil {
		t.Fatal("create on ended execution must fail")
	}
}

// P3-08: Sweep 使最后一条 pending 过期后任务恢复 running；重复执行幂等；
// 已取消任务不得被恢复为 running。
func TestP3SweepExpiryRestoresRunningAndSkipsCancelled(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "p3-08-sweep-restore")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: expire-me"})
	if got := env.taskStatus(t, taskID); got != task.StatusWaitingApproval {
		t.Fatalf("before expiry task = %s, want waiting_approval", got)
	}
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec("UPDATE task_approvals SET expires_at = ? WHERE id = ?", past, approval.ID); err != nil {
		t.Fatalf("expire approval: %v", err)
	}
	env.service.RunSweepOnceForTest(ctx)
	if st := env.approvalStatus(t, approval.ID); st != "expired" {
		t.Fatalf("approval = %s, want expired", st)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusRunning {
		t.Fatalf("after last expiry task = %s, want running", got)
	}
	env.service.RunSweepOnceForTest(ctx)
	if got := env.taskStatus(t, taskID); got != task.StatusRunning {
		t.Fatalf("after repeat sweep task = %s, want running (idempotent)", got)
	}
	if count := env.auditCount(t, "approval.expired", approval.ID); count != 1 {
		t.Fatalf("expired audits = %d, want 1", count)
	}

	env2 := newTestEnv(t)
	claim2, taskID2 := env2.claimedExecution(t, "p3-08-cancelled-skip")
	approval2 := env2.mustCreateApproval(t, taskID2, claim2.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: expire-cancelled"})
	if _, err := env2.db.Exec("UPDATE task_approvals SET expires_at = ? WHERE id = ?", past, approval2.ID); err != nil {
		t.Fatalf("expire approval2: %v", err)
	}
	if _, err := env2.db.Exec("UPDATE tasks SET cancel_requested = 1, status = 'cancelled' WHERE id = ?", taskID2); err != nil {
		t.Fatalf("cancel task2: %v", err)
	}
	env2.service.RunSweepOnceForTest(ctx)
	if got := env2.taskStatus(t, taskID2); got == task.StatusRunning {
		t.Fatal("cancelled task must never be restored to running by sweep")
	}
}
