package execution_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// sweepTestEnv 是 P1 测试专用环境：用固定时钟控制到期与否，不靠真实等待。
// Service.now 通过 NewService 内部 time.Now 注入，这里改用独立 env 字段在建库时对齐：
// 测试里通过直接写 lease_expires_at / expires_at 的过去时间制造到期，比改时钟更稳。
// 说明：execution.Service 的 now 是私有字段，测试无法改；本文件统一用 DB 时间戳制造过期。
func newSweepTestEnv(t *testing.T) (*testEnv, context.Context) {
	t.Helper()
	return newTestEnv(t), context.Background()
}

func (env *testEnv) expireLease(t *testing.T, executionID string) {
	t.Helper()
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`, past, executionID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
}

func (env *testEnv) insertApprovalRow(t *testing.T, taskID, executionID, approvalID, approvalStatus, replyStatus string, expiresAt time.Time) {
	t.Helper()
	now := domain.FormatTime(time.Now().UTC())
	decidedAt := interface{}(nil)
	if approvalStatus != "pending" {
		decidedAt = now
	}
	_, err := env.db.Exec(`
		INSERT INTO task_approvals
			(id, task_id, execution_id, action, status, source, reply_status, decided_at, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, 'shell: git push', ?, 'opencode_permission', ?, ?, ?, ?, ?)`,
		approvalID, taskID, executionID, approvalStatus, replyStatus, decidedAt, domain.FormatTime(expiresAt), now, now)
	if err != nil {
		t.Fatalf("insert approval %s: %v", approvalID, err)
	}
}

func (env *testEnv) approvalStatus(t *testing.T, approvalID string) string {
	t.Helper()
	var st string
	if err := env.db.QueryRow(`SELECT status FROM task_approvals WHERE id = ?`, approvalID).Scan(&st); err != nil {
		t.Fatalf("read approval status: %v", err)
	}
	return st
}

func (env *testEnv) approvalReplyStatus(t *testing.T, approvalID string) string {
	t.Helper()
	var st string
	if err := env.db.QueryRow(`SELECT reply_status FROM task_approvals WHERE id = ?`, approvalID).Scan(&st); err != nil {
		t.Fatalf("read approval reply_status: %v", err)
	}
	return st
}

// P1-T1 正常回收：过期轮次被结束、pending 审批取消、任务按去向落定（默认回 pending）。
func TestSweepP1T01NormalReclaim(t *testing.T) {
	env, ctx := newSweepTestEnv(t)
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t01")
	env.insertApprovalRow(t, taskID, executionID, "approval-t01", "pending", "", time.Now().UTC().Add(time.Hour))
	// 标记为 running 以走正常流转
	if _, err := env.db.Exec(`UPDATE tasks SET status = 'running' WHERE id = ?`, taskID); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	env.expireLease(t, executionID)

	result, err := env.service.ReclaimExpiredExecution(ctx, executionID)
	if err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if !result.Reclaimed {
		t.Fatal("expected reclaimed")
	}
	if status := env.executionStatus(t, executionID); status != execution.StatusEnded {
		t.Fatalf("execution = %s, want ended", status)
	}
	if st := env.approvalStatus(t, "approval-t01"); st != "cancelled" {
		t.Fatalf("pending approval = %s, want cancelled", st)
	}
	if status := env.taskStatus(t, taskID); status != task.StatusPending {
		t.Fatalf("task = %s, want pending", status)
	}
}

// P1-T2 续租先提交：sweep 0 行，幂等（续租把到期时间推后，回收谓词命中 0 行）。
func TestSweepP1T02RenewWinsReclaimNoops(t *testing.T) {
	env, ctx := newSweepTestEnv(t)
	env.createTask(t, "task-t02", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	// 先续租（lease 还在有效期内），再扫：应 0 行。
	if _, err := env.service.RenewLease(ctx, claim.ExecutionID, tokenHash); err != nil {
		t.Fatalf("renew: %v", err)
	}
	reclaimed, err := env.service.ReclaimAllExpired(ctx, 100)
	if err != nil {
		t.Fatalf("reclaim all: %v", err)
	}
	if reclaimed != 0 {
		t.Fatalf("reclaimed = %d, want 0", reclaimed)
	}
	if status := env.executionStatus(t, claim.ExecutionID); status != execution.StatusActive {
		t.Fatalf("execution = %s, want active", status)
	}
}

// P1-T3 回收先提交：后续续租被拒（ErrLeaseExpired）。
func TestSweepP1T03ReclaimWinsRenewRejected(t *testing.T) {
	env, ctx := newSweepTestEnv(t)
	env.createTask(t, "task-t03", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	env.expireLease(t, claim.ExecutionID)

	if _, err := env.service.ReclaimExpiredExecution(ctx, claim.ExecutionID); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	if _, err := env.service.RenewLease(ctx, claim.ExecutionID, tokenHash); !errors.Is(err, domain.ErrLeaseExpired) {
		t.Fatalf("renew after reclaim = %v, want ErrLeaseExpired", err)
	}
}

// P1-T4 决策先于回收：approved 证据被收尾（标 unknown）；P2 起任务 fail-closed 落 failed(approval_delivery_unknown)。
func TestSweepP1T04ApprovedUnconfirmedEvidenceOnly(t *testing.T) {
	env, ctx := newSweepTestEnv(t)
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t04")
	// 决策先落地：approved 且未确认
	env.insertApprovalRow(t, taskID, executionID, "approval-t04", "approved", "", time.Now().UTC().Add(-2*time.Minute))
	if _, err := env.db.Exec(`UPDATE tasks SET status = 'running' WHERE id = ?`, taskID); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	env.expireLease(t, executionID)

	if _, err := env.service.ReclaimExpiredExecution(ctx, executionID); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	// P2 U2 fail-closed：reply_status=unknown、status 仍 approved、审计 1 条；
	// 任务落 failed(approval_delivery_unknown) 且清占用指针，不得回 pending。
	if st := env.approvalReplyStatus(t, "approval-t04"); st != "unknown" {
		t.Fatalf("reply_status = %q, want unknown", st)
	}
	if st := env.approvalStatus(t, "approval-t04"); st != "approved" {
		t.Fatalf("approval status = %s, want approved (evidence-only)", st)
	}
	if count := env.auditCount(t, "approval.reply_unconfirmed", "approval-t04"); count != 1 {
		t.Fatalf("reply_unconfirmed audits = %d, want 1", count)
	}
	if status := env.taskStatus(t, taskID); status != task.StatusFailed {
		t.Fatalf("task = %s, want failed (approval_delivery_unknown, fail-closed)", status)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_delivery_unknown" {
		t.Fatalf("task error_code = %q, want approval_delivery_unknown", code)
	}
	var currentExecutionID sql.NullString
	if err := env.db.QueryRow(
		`SELECT current_execution_id FROM tasks WHERE id = ?`, taskID).Scan(&currentExecutionID); err != nil {
		t.Fatalf("read current_execution_id: %v", err)
	}
	if currentExecutionID.Valid && currentExecutionID.String != "" {
		t.Fatalf("current_execution_id = %q, want cleared", currentExecutionID.String)
	}
	if status := env.executionStatus(t, executionID); status != execution.StatusEnded {
		t.Fatalf("execution = %s, want ended", status)
	}
}

// P1-T5 Sweep 审批逻辑过期：pending→expired + 审计 1 条；重复扫不重复审计。
func TestSweepP1T05PendingApprovalExpiry(t *testing.T) {
	env, ctx := newSweepTestEnv(t)
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t05")
	env.insertApprovalRow(t, taskID, executionID, "approval-t05", "pending", "", time.Now().UTC().Add(-time.Minute))

	// 直接跑一轮 sweep（四阶段）。
	env.service.RunSweepOnceForTest(ctx)

	if st := env.approvalStatus(t, "approval-t05"); st != "expired" {
		t.Fatalf("approval = %s, want expired", st)
	}
	if count := env.auditCount(t, "approval.expired", "approval-t05"); count != 1 {
		t.Fatalf("expired audits = %d, want 1", count)
	}
	// 重复跑：仍 1 条。
	env.service.RunSweepOnceForTest(ctx)
	if count := env.auditCount(t, "approval.expired", "approval-t05"); count != 1 {
		t.Fatalf("after re-sweep expired audits = %d, want 1", count)
	}
}

// P1-T6 送达期限：approved/rejected 未确认→unknown + 审计；已确认行不动；重复扫幂等。
func TestSweepP1T06DeliveryDeadline(t *testing.T) {
	env, _ := newSweepTestEnv(t)
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t06")
	past := time.Now().UTC().Add(-2 * time.Minute)
	env.insertApprovalRow(t, taskID, executionID, "approval-t06a", "approved", "", past)
	env.insertApprovalRow(t, taskID, executionID, "approval-t06r", "rejected", "", past)
	env.insertApprovalRow(t, taskID, executionID, "approval-t06c", "approved", "once", past)
	// 已确认行需回填 reply_confirmed_at，否则谓词（IS NULL）仍命中——手动设上。
	if _, err := env.db.Exec(`UPDATE task_approvals SET reply_confirmed_at = ? WHERE id = 'approval-t06c'`, domain.NowText()); err != nil {
		t.Fatalf("confirm t06c: %v", err)
	}

	env.service.RunSweepOnceForTest(context.Background())

	if st := env.approvalReplyStatus(t, "approval-t06a"); st != "unknown" {
		t.Fatalf("t06a reply_status = %q, want unknown", st)
	}
	if st := env.approvalReplyStatus(t, "approval-t06r"); st != "unknown" {
		t.Fatalf("t06r reply_status = %q, want unknown", st)
	}
	if st := env.approvalReplyStatus(t, "approval-t06c"); st != "once" {
		t.Fatalf("t06c reply_status = %q, want once (confirmed untouched)", st)
	}
	if count := env.auditCount(t, "approval.reply_unconfirmed", "approval-t06a"); count != 1 {
		t.Fatalf("t06a audits = %d, want 1", count)
	}
	if count := env.auditCount(t, "approval.reply_unconfirmed", "approval-t06c"); count != 0 {
		t.Fatalf("t06c audits = %d, want 0", count)
	}
}

// P1-T7 双 Hub 双 sweep：两个 Service 实例同库并发扫，第二者 0 行、无重复审计。
func TestSweepP1T07DoubleHubIdempotent(t *testing.T) {
	env, ctx := newSweepTestEnv(t)
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t07")
	env.insertApprovalRow(t, taskID, executionID, "approval-t07", "pending", "", time.Now().UTC().Add(-time.Minute))

	other := execution.NewService(env.db, execution.Config{LeaseSeconds: 300, ArtifactsDir: env.artifactsDir}, env.publisher)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); env.service.RunSweepOnceForTest(ctx) }()
	go func() { defer wg.Done(); other.RunSweepOnceForTest(ctx) }()
	wg.Wait()

	if st := env.approvalStatus(t, "approval-t07"); st != "expired" {
		t.Fatalf("approval = %s, want expired", st)
	}
	if count := env.auditCount(t, "approval.expired", "approval-t07"); count != 1 {
		t.Fatalf("expired audits = %d, want 1 (no double audit)", count)
	}
}

// P1-T8 坏行注入：非法任务状态只失败 1 次（提交型收尾），同批其余正常。
func TestSweepP1T08BlockedTransitionFinalizedOnce(t *testing.T) {
	env, ctx := newSweepTestEnv(t)
	// 坏行：任务 status='review'（回收目标 pending 合法？review→pending 是 user_reject，合法）。
	// 制造真正非法：任务已是终态 completed，execution 却还 active 且过期。
	// ValidateTransition(completed→pending) 必失败，走坏行收尾。
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t08")
	if _, err := env.db.Exec(`UPDATE tasks SET status = 'completed' WHERE id = ?`, taskID); err != nil {
		t.Fatalf("dirty task: %v", err)
	}
	env.expireLease(t, executionID)

	// 好行：另一个正常任务一并过期，应在同批正常回收。
	goodTaskID, goodExecutionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t08-good")
	if _, err := env.db.Exec(`UPDATE tasks SET status = 'running' WHERE id = ?`, goodTaskID); err != nil {
		t.Fatalf("mark good running: %v", err)
	}
	env.expireLease(t, goodExecutionID)

	reclaimed, err := env.service.ReclaimAllExpired(ctx, 100)
	if err != nil {
		t.Logf("reclaim all firstError (expected for dirty row path check): %v", err)
	}
	_ = reclaimed

	// 坏行 execution 已结束（收尾提交），任务状态不动（仍 completed）。
	if status := env.executionStatus(t, executionID); status != execution.StatusEnded {
		t.Fatalf("blocked execution = %s, want ended", status)
	}
	if status := env.taskStatus(t, taskID); status != task.StatusCompleted {
		t.Fatalf("blocked task = %s, want completed (untouched)", status)
	}
	if count := env.auditCount(t, "reclaim.blocked_transition", executionID); count != 1 {
		t.Fatalf("blocked_transition audits = %d, want 1", count)
	}
	// 好行正常回收到 pending。
	if status := env.taskStatus(t, goodTaskID); status != task.StatusPending {
		t.Fatalf("good task = %s, want pending", status)
	}
	// 再扫一次：坏行 execution 已 ended 不再入选，审计仍 1 条。
	_, _ = env.service.ReclaimAllExpired(ctx, 100)
	if count := env.auditCount(t, "reclaim.blocked_transition", executionID); count != 1 {
		t.Fatalf("blocked_transition audits after re-sweep = %d, want 1", count)
	}
}

// P1-T10 关停顺序：RunSweeper 在 ctx 取消后退出，且取消后不再写库。
// 真正的关停顺序（先停 sweep 再停 HTTP 再关库）由 main.go 代码结构保证，
// 本用例只验证 RunSweeper 的可取消性与停后静默。
func TestSweepP1T10RunSweeperStopsOnContextCancel(t *testing.T) {
	env, _ := newSweepTestEnv(t)
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t10")
	env.insertApprovalRow(t, taskID, executionID, "approval-t10", "pending", "", time.Now().UTC().Add(-time.Minute))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.service.RunSweeper(ctx, execution.SweepOptions{Interval: 20 * time.Millisecond, BatchLimit: 100, CancelGrace: time.Minute})
	}()

	// 等首轮扫完（approval 变 expired）。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if env.approvalStatus(t, "approval-t10") == "expired" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if env.approvalStatus(t, "approval-t10") != "expired" {
		t.Fatal("sweeper did not expire approval within deadline")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("sweeper did not stop after cancel")
	}

	// 停后插入新的过期审批，等待数个周期，确认不再被处理（停写）。
	env.insertApprovalRow(t, taskID, executionID, "approval-t10b", "pending", "", time.Now().UTC().Add(-time.Minute))
	time.Sleep(100 * time.Millisecond)
	if st := env.approvalStatus(t, "approval-t10b"); st != "pending" {
		t.Fatalf("approval after stop = %s, want pending (no writes after stop)", st)
	}
}

// P1-T11 异常不崩溃：RunSweeper 首轮扫到坏数据后仍继续，下一周期正常回收。
// 以坏行（completed 任务 + 过期 execution）验证：sweep 不退出、好行照常回收。
func TestSweepP1T11SweeperSurvivesBadRow(t *testing.T) {
	env, _ := newSweepTestEnv(t)
	badTaskID, badExecutionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t11-bad")
	if _, err := env.db.Exec(`UPDATE tasks SET status = 'completed' WHERE id = ?`, badTaskID); err != nil {
		t.Fatalf("dirty: %v", err)
	}
	env.expireLease(t, badExecutionID)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.service.RunSweeper(ctx, execution.SweepOptions{Interval: 20 * time.Millisecond, BatchLimit: 100, CancelGrace: time.Minute})
	}()
	defer func() { cancel(); <-done }()

	// 坏行被收尾后，插入一个好行过期审批，验证后续周期仍在工作。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if env.executionStatus(t, badExecutionID) == execution.StatusEnded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if env.executionStatus(t, badExecutionID) != execution.StatusEnded {
		t.Fatal("bad row not finalized by sweeper")
	}

	goodTaskID, goodExecutionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t11-good")
	env.insertApprovalRow(t, goodTaskID, goodExecutionID, "approval-t11", "pending", "", time.Now().UTC().Add(-time.Minute))
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if env.approvalStatus(t, "approval-t11") == "expired" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if env.approvalStatus(t, "approval-t11") != "expired" {
		t.Fatal("sweeper stopped working after bad row")
	}
}

// P1-T14 同批重复扫幂等四不变量（审计/execution/attempt/去向）二次 0 行；含并发续租争抢。
func TestSweepP1T14RepeatSweepIdempotentAndConcurrentRenew(t *testing.T) {
	env, ctx := newSweepTestEnv(t)
	env.createTask(t, "task-t14", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	taskID, executionID := claim.TaskID, claim.ExecutionID
	if _, err := env.db.Exec(`UPDATE tasks SET status = 'running' WHERE id = ?`, taskID); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	env.insertApprovalRow(t, taskID, executionID, "approval-t14", "approved", "", time.Now().UTC().Add(-2*time.Minute))
	beforeAttempts := env.attemptCount(t, taskID)
	env.expireLease(t, executionID)

	// 并发：100 次随机交错续租与回收，断言不变式恒成立。
	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = env.service.RenewLease(ctx, executionID, tokenHash) }()
		go func() { defer wg.Done(); _, _ = env.service.ReclaimExpiredExecution(ctx, executionID) }()
	}
	wg.Wait()

	// 不变量：execution 已结束（回收必达终态，续租在过期后必失败）。
	if status := env.executionStatus(t, executionID); status != execution.StatusEnded {
		t.Fatalf("execution = %s, want ended after concurrent race", status)
	}
	// attempt 不被回收消耗。
	if got := env.attemptCount(t, taskID); got != beforeAttempts {
		t.Fatalf("attempt_count = %d, want %d (sweep must not consume)", got, beforeAttempts)
	}
	// approved 未确认已标 unknown，审计恰 1 条。
	if st := env.approvalReplyStatus(t, "approval-t14"); st != "unknown" {
		t.Fatalf("reply_status = %q, want unknown", st)
	}
	if count := env.auditCount(t, "approval.reply_unconfirmed", "approval-t14"); count != 1 {
		t.Fatalf("reply_unconfirmed audits = %d, want 1", count)
	}

	// 重复扫：四不变量二次成立。
	endedBefore := env.executionEndedAt(t, executionID)
	_, _ = env.service.ReclaimAllExpired(ctx, 100)
	env.service.RunSweepOnceForTest(ctx)
	if count := env.auditCount(t, "approval.reply_unconfirmed", "approval-t14"); count != 1 {
		t.Fatalf("audits after re-sweep = %d, want 1", count)
	}
	if got := env.attemptCount(t, taskID); got != beforeAttempts {
		t.Fatalf("attempt_count after re-sweep = %d, want %d", got, beforeAttempts)
	}
	if env.executionEndedAt(t, executionID) != endedBefore {
		t.Fatal("execution ended_at changed on re-sweep")
	}
	// 任务去向：approved 未确认时 P2 fail-closed 落 failed；重复扫 0 行，终态稳定不变。
	if status := env.taskStatus(t, taskID); status != task.StatusFailed {
		t.Fatalf("task = %s, want failed (stable fail-closed)", status)
	}
	if code := env.taskErrorCode(t, taskID); code != "approval_delivery_unknown" {
		t.Fatalf("task error_code = %q, want approval_delivery_unknown", code)
	}
}

func (env *testEnv) executionEndedAt(t *testing.T, executionID string) string {
	t.Helper()
	var endedAt sql.NullString
	if err := env.db.QueryRow(`SELECT ended_at FROM task_executions WHERE id = ?`, executionID).Scan(&endedAt); err != nil {
		t.Fatalf("read ended_at: %v", err)
	}
	if !endedAt.Valid {
		return ""
	}
	return endedAt.String
}

// P1-T12 zero interval fallback: Interval=0 must not panic, first sweep still runs
func TestSweepP1T12ZeroIntervalFallsBackNoPanic(t *testing.T) {
	env, _ := newSweepTestEnv(t)
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t12")
	env.insertApprovalRow(t, taskID, executionID, "approval-t12", "pending", "", time.Now().UTC().Add(-time.Minute))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.service.RunSweeper(ctx, execution.SweepOptions{Interval: 0, BatchLimit: 0, CancelGrace: time.Minute})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if env.approvalStatus(t, "approval-t12") == "expired" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if env.approvalStatus(t, "approval-t12") != "expired" {
		t.Fatal("first sweep with Interval=0 fallback did not run")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("sweeper with Interval=0 fallback did not stop")
	}
}

// P1-T10b lifecycle: cancelling during a sweep stops new phases and RunSweeper exits;
// after exit no further writes happen (rows inserted after exit stay untouched).
func TestSweepP1T10bCancelDuringSweepStopsAndExits(t *testing.T) {
	env, _ := newSweepTestEnv(t)
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "p1-t10b")
	env.insertApprovalRow(t, taskID, executionID, "approval-t10b", "pending", "", time.Now().UTC().Add(-time.Minute))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.service.RunSweeper(ctx, execution.SweepOptions{Interval: 20 * time.Millisecond, BatchLimit: 100, CancelGrace: time.Minute})
	}()
	// wait for first sweep to expire the approval, then cancel
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if env.approvalStatus(t, "approval-t10b") == "expired" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if env.approvalStatus(t, "approval-t10b") != "expired" {
		t.Fatal("first sweep did not expire approval")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("RunSweeper did not exit after cancel")
	}
	// after exit, a new overdue approval must stay untouched across several would-be ticks
	env.insertApprovalRow(t, taskID, executionID, "approval-t10c", "pending", "", time.Now().UTC().Add(-time.Minute))
	time.Sleep(120 * time.Millisecond)
	if st := env.approvalStatus(t, "approval-t10c"); st != "pending" {
		t.Fatalf("approval after exit = %s, want pending (no writes after exit)", st)
	}
}
