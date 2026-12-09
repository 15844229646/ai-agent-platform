package execution_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// recordingPublisher 记录发布的事件，便于断言「Commit 后才发事件」。
type recordingPublisher struct {
	mutex  sync.Mutex
	events []string
}

func (publisher *recordingPublisher) Publish(eventType string, _ any) {
	publisher.mutex.Lock()
	defer publisher.mutex.Unlock()
	publisher.events = append(publisher.events, eventType)
}

func (publisher *recordingPublisher) reset() {
	publisher.mutex.Lock()
	defer publisher.mutex.Unlock()
	publisher.events = nil
}

func (publisher *recordingPublisher) snapshot() []string {
	publisher.mutex.Lock()
	defer publisher.mutex.Unlock()
	copied := make([]string, len(publisher.events))
	copy(copied, publisher.events)
	return copied
}

// testEnv 是一套完整的测试环境。
type testEnv struct {
	db           *sql.DB
	service      *execution.Service
	publisher    *recordingPublisher
	projectID    string
	artifactsDir string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if _, err := database.Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	publisher := &recordingPublisher{}
	artifactsDir := filepath.Join(t.TempDir(), "artifacts")
	service := execution.NewService(db, execution.Config{
		LeaseSeconds: 300,
		ArtifactsDir: artifactsDir,
	}, publisher)

	env := &testEnv{
		db: db, service: service, publisher: publisher, artifactsDir: artifactsDir,
	}

	// 建一个项目与一个 Agent，供领取使用
	env.projectID = "project-1"
	now := domain.NowText()
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, root_path, root_path_key, created_at, updated_at)
		VALUES (?, 'demo', 'D:/demo', 'd:/demo', ?, ?)`, env.projectID, now, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO agents (id, name, status, token_hash, created_at, updated_at)
		VALUES ('agent-1', 'worker-1', 'online', 'hash-1', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO agents (id, name, status, token_hash, created_at, updated_at)
		VALUES ('agent-2', 'worker-2', 'online', 'hash-2', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert agent: %v", err)
	}

	return env
}

// createTask 直接写库创建任务（CreateTask 属 task 包，本包测试不依赖它）。
func (env *testEnv) createTask(t *testing.T, taskID string, priority int, model string) {
	t.Helper()
	now := domain.NowText()
	_, err := env.db.Exec(`
		INSERT INTO tasks (id, project_id, title, description, priority, model,
		                   created_at, updated_at)
		VALUES (?, ?, 'task', 'desc', ?, ?, ?, ?)`,
		taskID, env.projectID, priority, model, now, now)
	if err != nil {
		t.Fatalf("create task %s: %v", taskID, err)
	}
}

func (env *testEnv) taskStatus(t *testing.T, taskID string) task.Status {
	t.Helper()
	var status string
	if err := env.db.QueryRow(
		`SELECT status FROM tasks WHERE id = ?`, taskID).Scan(&status); err != nil {
		t.Fatalf("read task status: %v", err)
	}
	return task.Status(status)
}

func (env *testEnv) taskErrorCode(t *testing.T, taskID string) string {
	t.Helper()
	var code string
	if err := env.db.QueryRow(
		`SELECT error_code FROM tasks WHERE id = ?`, taskID).Scan(&code); err != nil {
		t.Fatalf("read task error_code: %v", err)
	}
	return code
}

func (env *testEnv) attemptCount(t *testing.T, taskID string) int {
	t.Helper()
	var count int
	if err := env.db.QueryRow(
		`SELECT attempt_count FROM tasks WHERE id = ?`, taskID).Scan(&count); err != nil {
		t.Fatalf("read attempt_count: %v", err)
	}
	return count
}

func (env *testEnv) executionStatus(t *testing.T, executionID string) execution.Status {
	t.Helper()
	var status string
	if err := env.db.QueryRow(
		`SELECT status FROM task_executions WHERE id = ?`, executionID).Scan(&status); err != nil {
		t.Fatalf("read execution status: %v", err)
	}
	return execution.Status(status)
}

func (env *testEnv) activeExecutionCount(t *testing.T, taskID string) int {
	t.Helper()
	var count int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM task_executions WHERE task_id = ? AND status = 'active'`,
		taskID).Scan(&count); err != nil {
		t.Fatalf("count active executions: %v", err)
	}
	return count
}

func (env *testEnv) executionCount(t *testing.T, taskID string) int {
	t.Helper()
	var count int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM task_executions WHERE task_id = ?`, taskID).Scan(&count); err != nil {
		t.Fatalf("count executions: %v", err)
	}
	return count
}

// claimTokenPersistedAsHashOnly 断言数据库里存的是哈希而非明文。
func (env *testEnv) assertTokenStoredAsHash(t *testing.T, executionID, plainToken string) {
	t.Helper()
	var storedHash string
	if err := env.db.QueryRow(
		`SELECT claim_token_hash FROM task_executions WHERE id = ?`, executionID,
	).Scan(&storedHash); err != nil {
		t.Fatalf("read claim_token_hash: %v", err)
	}
	if storedHash == plainToken {
		t.Fatal("claim token must not be stored in plaintext")
	}
	if storedHash != execution.HashClaimToken(plainToken) {
		t.Fatalf("stored hash does not match SHA-256 of plain token")
	}
	if len(storedHash) != 64 {
		t.Fatalf("expected 64-char sha256 hex, got %d chars", len(storedHash))
	}
}

// ---------------------------------------------------------------------------
// 领取
// ---------------------------------------------------------------------------

func TestClaimCreatesExecutionAndReturnsTokenOnce(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")

	result, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if result.TaskID != "task-1" {
		t.Fatalf("expected task-1, got %s", result.TaskID)
	}
	if result.ExecutionID == "" {
		t.Fatal("expected a non-empty execution id")
	}
	if result.ClaimToken == "" {
		t.Fatal("expected a non-empty claim token")
	}
	if result.AttemptNo != 1 {
		t.Fatalf("expected attempt 1, got %d", result.AttemptNo)
	}

	// 任务状态与计数
	if status := env.taskStatus(t, "task-1"); status != task.StatusClaimed {
		t.Fatalf("expected claimed, got %s", status)
	}
	if count := env.attemptCount(t, "task-1"); count != 1 {
		t.Fatalf("expected attempt_count 1, got %d", count)
	}
	if count := env.activeExecutionCount(t, "task-1"); count != 1 {
		t.Fatalf("expected 1 active execution, got %d", count)
	}

	// claim token 只存哈希
	env.assertTokenStoredAsHash(t, result.ExecutionID, result.ClaimToken)

	// 第 0 步由 Hub 写入
	var stepName string
	if err := env.db.QueryRow(`
		SELECT step_name FROM task_steps WHERE execution_id = ? AND step_index = 0`,
		result.ExecutionID).Scan(&stepName); err != nil {
		t.Fatalf("read claimed step: %v", err)
	}
	if stepName != "claimed" {
		t.Fatalf("expected step_name 'claimed', got %q", stepName)
	}

	// 事件在 Commit 之后发布
	events := env.publisher.snapshot()
	if len(events) == 0 {
		t.Fatal("expected events to be published after commit")
	}
}

func TestClaimReturnsNoTaskAvailableWhenQueueEmpty(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	_, err := env.service.Claim(ctx, "agent-1", nil)
	if !errors.Is(err, domain.ErrNoTaskAvailable) {
		t.Fatalf("expected ErrNoTaskAvailable, got %v", err)
	}
}

func TestClaimRespectsPriority(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "low", 10, "")
	env.createTask(t, "high", 90, "")
	env.createTask(t, "mid", 50, "")

	result, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if result.TaskID != "high" {
		t.Fatalf("expected highest priority task, got %s", result.TaskID)
	}
}

func TestClaimSkipsTasksWithUnsupportedModel(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// 只支持 model-a，但高优先级任务要求 model-b
	env.createTask(t, "needs-b", 90, "provider/model-b")
	env.createTask(t, "needs-a", 10, "provider/model-a")

	result, err := env.service.Claim(ctx, "agent-1", []string{"provider/model-a"})
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if result.TaskID != "needs-a" {
		t.Fatalf("expected the task this agent can run, got %s", result.TaskID)
	}

	// 不支持的任务仍留在队列里（不是 failed）
	if status := env.taskStatus(t, "needs-b"); status != task.StatusPending {
		t.Fatalf("unsupported-model task should stay pending, got %s", status)
	}
}

func TestClaimAllowsTasksWithoutSpecifiedModel(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// 未指定模型的任务可以用 Worker 默认模型执行
	env.createTask(t, "no-model", 50, "")

	result, err := env.service.Claim(ctx, "agent-1", []string{"provider/only-this"})
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if result.TaskID != "no-model" {
		t.Fatalf("expected no-model task, got %s", result.TaskID)
	}
}

func TestClaimSkipsCancelledTask(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested = 1 WHERE id = 'task-1'`); err != nil {
		t.Fatalf("set cancel_requested: %v", err)
	}

	_, err := env.service.Claim(ctx, "agent-1", nil)
	if !errors.Is(err, domain.ErrNoTaskAvailable) {
		t.Fatalf("cancelled task must not be claimable, got %v", err)
	}
}

// 核心并发测试：20 个 goroutine 抢同一任务，只能有 1 个成功。
func TestConcurrentClaimOnlyOneWins(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")

	const contenders = 20
	var successes int64
	var noTask int64
	var otherErrors int64

	start := make(chan struct{})
	var wait sync.WaitGroup
	wait.Add(contenders)

	for index := 0; index < contenders; index++ {
		go func() {
			defer wait.Done()
			<-start // 尽量同时起跑

			_, err := env.service.Claim(ctx, "agent-1", nil)
			switch {
			case err == nil:
				atomic.AddInt64(&successes, 1)
			case errors.Is(err, domain.ErrNoTaskAvailable):
				atomic.AddInt64(&noTask, 1)
			default:
				atomic.AddInt64(&otherErrors, 1)
				t.Logf("unexpected claim error: %v", err)
			}
		}()
	}
	close(start)
	wait.Wait()

	if successes != 1 {
		t.Fatalf("expected exactly 1 successful claim, got %d", successes)
	}
	if noTask != contenders-1 {
		t.Fatalf("expected %d no-task results, got %d", contenders-1, noTask)
	}
	if otherErrors != 0 {
		t.Fatalf("expected no unexpected errors, got %d", otherErrors)
	}

	// 数据库层的复核：只有一条 execution
	if count := env.executionCount(t, "task-1"); count != 1 {
		t.Fatalf("expected exactly 1 execution row, got %d", count)
	}
	if count := env.attemptCount(t, "task-1"); count != 1 {
		t.Fatalf("expected attempt_count to be 1 (not 20), got %d", count)
	}
}

// ---------------------------------------------------------------------------
// 生命周期：running / review / 新一轮
// ---------------------------------------------------------------------------

func TestMarkRunningAndCompleteToReview(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)

	if err := env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, tokenHash); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}
	if status := env.taskStatus(t, "task-1"); status != task.StatusRunning {
		t.Fatalf("expected running, got %s", status)
	}

	if err := env.service.CompleteExecution(
		ctx, claim.TaskID, claim.ExecutionID, tokenHash, "done",
	); err != nil {
		t.Fatalf("CompleteExecution: %v", err)
	}

	// 进 review 时 execution 必须结束（否则租约清理会重新派发）
	if status := env.taskStatus(t, "task-1"); status != task.StatusReview {
		t.Fatalf("expected review, got %s", status)
	}
	if status := env.executionStatus(t, claim.ExecutionID); status != execution.StatusEnded {
		t.Fatalf("expected execution ended at review, got %s", status)
	}
	if count := env.activeExecutionCount(t, "task-1"); count != 0 {
		t.Fatalf("review must have no active execution, got %d", count)
	}

	// review 状态下旧 token 不能再上报
	if _, err := env.service.RenewLease(ctx, claim.ExecutionID, tokenHash); !errors.Is(err, domain.ErrLeaseExpired) {
		t.Fatalf("expected renewal to fail after review, got %v", err)
	}
}

// 结束旧轮次后可以创建新轮次（多轮历史保留）。
func TestNewExecutionAfterPreviousEnded(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")

	first, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("first Claim: %v", err)
	}
	firstHash := execution.HashClaimToken(first.ClaimToken)
	if err := env.service.MarkRunning(ctx, first.TaskID, first.ExecutionID, firstHash); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}
	if err := env.service.CompleteExecution(ctx, first.TaskID, first.ExecutionID, firstHash, "v1"); err != nil {
		t.Fatalf("CompleteExecution: %v", err)
	}

	// 模拟验收退回：review -> pending
	if _, err := env.db.Exec(`
		UPDATE tasks SET status='pending', review_note='缺少测试' WHERE id='task-1'`); err != nil {
		t.Fatalf("reject task: %v", err)
	}

	second, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("second Claim: %v", err)
	}
	if second.ExecutionID == first.ExecutionID {
		t.Fatal("second attempt must create a new execution id")
	}
	if second.AttemptNo != 2 {
		t.Fatalf("expected attempt 2, got %d", second.AttemptNo)
	}

	// 两轮历史都保留
	if count := env.executionCount(t, "task-1"); count != 2 {
		t.Fatalf("expected 2 executions preserved, got %d", count)
	}
	if count := env.activeExecutionCount(t, "task-1"); count != 1 {
		t.Fatalf("expected exactly 1 active execution, got %d", count)
	}
}

// ---------------------------------------------------------------------------
// 旧轮次迟到上报
// ---------------------------------------------------------------------------

func TestLateReportFromOldExecutionIsRejected(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")

	first, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("first Claim: %v", err)
	}
	firstHash := execution.HashClaimToken(first.ClaimToken)

	// 直接把第一轮结束（模拟被回收）
	if err := env.service.ReleaseExecution(
		ctx, first.TaskID, first.ExecutionID, firstHash, "worker_shutdown",
	); err != nil {
		t.Fatalf("ReleaseExecution: %v", err)
	}

	// 新 Worker 领到新一轮
	second, err := env.service.Claim(ctx, "agent-2", nil)
	if err != nil {
		t.Fatalf("second Claim: %v", err)
	}

	// 旧 Worker 用旧 token 上报，必须被拒
	if err := env.service.MarkRunning(
		ctx, first.TaskID, first.ExecutionID, firstHash,
	); !errors.Is(err, domain.ErrExecutionEnded) {
		t.Fatalf("expected ErrExecutionEnded for old execution, got %v", err)
	}

	if _, err := env.service.RenewLease(
		ctx, first.ExecutionID, firstHash,
	); err == nil {
		t.Fatal("old execution must not be able to renew its lease")
	}

	// 新轮次不受影响
	secondHash := execution.HashClaimToken(second.ClaimToken)
	if err := env.service.MarkRunning(
		ctx, second.TaskID, second.ExecutionID, secondHash,
	); err != nil {
		t.Fatalf("new execution should work fine: %v", err)
	}
}

func TestWrongClaimTokenIsRejected(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	// 用错误的 token
	wrongHash := execution.HashClaimToken("ct_wrong_token_value")
	err = env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, wrongHash)
	if !errors.Is(err, domain.ErrNotLeaseHolder) {
		t.Fatalf("expected ErrNotLeaseHolder, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// 租约续期
// ---------------------------------------------------------------------------

func TestRenewLeaseExtendsExpiry(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)

	// 把租约改成即将过期
	soon := domain.FormatTime(time.Now().UTC().Add(2 * time.Second))
	if _, err := env.db.Exec(
		`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`,
		soon, claim.ExecutionID); err != nil {
		t.Fatalf("shorten lease: %v", err)
	}

	newExpiry, err := env.service.RenewLease(ctx, claim.ExecutionID, tokenHash)
	if err != nil {
		t.Fatalf("RenewLease: %v", err)
	}
	if !newExpiry.After(time.Now().Add(200 * time.Second)) {
		t.Fatalf("expected lease to be extended substantially, got %v", newExpiry)
	}
}

func TestRenewLeaseFailsAfterExpiry(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)

	// 让租约过期
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(
		`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`,
		past, claim.ExecutionID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	// 过期的租约不能被「续活」——否则卡死的 Worker 能抢回任务
	if _, err := env.service.RenewLease(ctx, claim.ExecutionID, tokenHash); !errors.Is(err, domain.ErrLeaseExpired) {
		t.Fatalf("expected ErrLeaseExpired, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// 回收：三种去向
// ---------------------------------------------------------------------------

// reclaimWithExpiredLease 制造一个租约已过期的轮次并执行回收。
func (env *testEnv) reclaimWithExpiredLease(
	t *testing.T, executionID string,
) *execution.ReclaimResult {
	t.Helper()
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(
		`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`,
		past, executionID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	result, err := env.service.ReclaimExpiredExecution(context.Background(), executionID)
	if err != nil {
		t.Fatalf("ReclaimExpiredExecution: %v", err)
	}
	return result
}

func TestReclaimExpiredGoesBackToPending(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	result := env.reclaimWithExpiredLease(t, claim.ExecutionID)

	if !result.Reclaimed {
		t.Fatal("expected the execution to be reclaimed")
	}
	if result.TaskStatus != task.StatusPending {
		t.Fatalf("expected pending, got %s", result.TaskStatus)
	}
	if status := env.taskStatus(t, "task-1"); status != task.StatusPending {
		t.Fatalf("expected task back to pending, got %s", status)
	}
	if status := env.executionStatus(t, claim.ExecutionID); status != execution.StatusEnded {
		t.Fatalf("expected execution ended, got %s", status)
	}
	if count := env.activeExecutionCount(t, "task-1"); count != 0 {
		t.Fatalf("expected no active execution after reclaim, got %d", count)
	}
	// attempt_count 不因回收而减少
	if count := env.attemptCount(t, "task-1"); count != 1 {
		t.Fatalf("expected attempt_count to stay 1, got %d", count)
	}
}

func TestReclaimPrefersCancelledOverRequeue(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	// 标记取消请求
	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested = 1, cancel_requested_at = ? WHERE id = 'task-1'`,
		domain.NowText()); err != nil {
		t.Fatalf("set cancel_requested: %v", err)
	}

	result := env.reclaimWithExpiredLease(t, claim.ExecutionID)

	// 取消优先于重排：这是防「取消被回收逻辑复活」的关键
	if result.TaskStatus != task.StatusCancelled {
		t.Fatalf("expected cancelled to win over requeue, got %s", result.TaskStatus)
	}
	if status := env.taskStatus(t, "task-1"); status != task.StatusCancelled {
		t.Fatalf("expected task cancelled, got %s", status)
	}
}

func TestReclaimFailsWhenMaxAttemptsReached(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	if _, err := env.db.Exec(
		`UPDATE tasks SET max_attempts = 1 WHERE id = 'task-1'`); err != nil {
		t.Fatalf("set max_attempts: %v", err)
	}

	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	result := env.reclaimWithExpiredLease(t, claim.ExecutionID)

	if result.TaskStatus != task.StatusFailed {
		t.Fatalf("expected failed after reaching max attempts, got %s", result.TaskStatus)
	}
	if code := env.taskErrorCode(t, "task-1"); code != "max_attempts_exceeded" {
		t.Fatalf("expected error_code max_attempts_exceeded, got %q", code)
	}
}

func TestReclaimIsIdempotent(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	first := env.reclaimWithExpiredLease(t, claim.ExecutionID)
	if !first.Reclaimed {
		t.Fatal("first reclaim should succeed")
	}

	// 第二次回收同一轮次：应识别为「已处理」而不是报错
	second, err := env.service.ReclaimExpiredExecution(ctx, claim.ExecutionID)
	if err != nil {
		t.Fatalf("second reclaim should not error: %v", err)
	}
	if second.Reclaimed {
		t.Fatal("second reclaim should be a no-op")
	}

	// 任务状态没被二次改动
	if status := env.taskStatus(t, "task-1"); status != task.StatusPending {
		t.Fatalf("expected pending, got %s", status)
	}
}

func TestReclaimSkipsTaskThatWasRenewed(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	// 先让它过期，再续租回来（模拟「扫描到了但 Worker 及时续租」）
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(
		`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`,
		past, claim.ExecutionID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	// 注意：Renew 会因租约已过期而失败，所以这里直接把租约改回未来，
	// 模拟「续租成功」之后的数据库状态。
	future := domain.FormatTime(time.Now().UTC().Add(5 * time.Minute))
	if _, err := env.db.Exec(
		`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`,
		future, claim.ExecutionID); err != nil {
		t.Fatalf("restore lease: %v", err)
	}

	result, err := env.service.ReclaimExpiredExecution(ctx, claim.ExecutionID)
	if err != nil {
		t.Fatalf("ReclaimExpiredExecution: %v", err)
	}
	if result.Reclaimed {
		t.Fatal("a renewed execution must not be reclaimed")
	}
	if status := env.taskStatus(t, "task-1"); status != task.StatusClaimed {
		t.Fatalf("task should stay claimed, got %s", status)
	}
}

// ---------------------------------------------------------------------------
// 释放（含 waiting_approval）
// ---------------------------------------------------------------------------

func TestReleaseExecutionFromWaitingApproval(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)

	if err := env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, tokenHash); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}
	// 进入 waiting_approval
	if _, err := env.db.Exec(
		`UPDATE tasks SET status='waiting_approval' WHERE id='task-1'`); err != nil {
		t.Fatalf("set waiting_approval: %v", err)
	}
	// 造一条 pending 审批
	now := domain.NowText()
	if _, err := env.db.Exec(`
		INSERT INTO task_approvals
			(id, task_id, execution_id, action, external_request_id, expires_at, created_at, updated_at)
		VALUES ('ap-1', 'task-1', ?, 'shell: git push', 'perm-1', ?, ?, ?)`,
		claim.ExecutionID, domain.FormatTime(time.Now().UTC().Add(time.Hour)), now, now); err != nil {
		t.Fatalf("insert approval: %v", err)
	}

	// waiting_approval 必须支持释放
	if err := env.service.ReleaseExecution(
		ctx, claim.TaskID, claim.ExecutionID, tokenHash, "worker_shutdown",
	); err != nil {
		t.Fatalf("ReleaseExecution from waiting_approval: %v", err)
	}

	if status := env.taskStatus(t, "task-1"); status != task.StatusPending {
		t.Fatalf("expected pending, got %s", status)
	}
	if count := env.activeExecutionCount(t, "task-1"); count != 0 {
		t.Fatalf("expected no active execution, got %d", count)
	}

	// pending 审批必须被一并取消（不能留下僵尸审批）
	var approvalStatus string
	if err := env.db.QueryRow(
		`SELECT status FROM task_approvals WHERE id = 'ap-1'`).Scan(&approvalStatus); err != nil {
		t.Fatalf("read approval: %v", err)
	}
	if approvalStatus != "cancelled" {
		t.Fatalf("expected approval cancelled on release, got %s", approvalStatus)
	}
}

func TestReleaseWithCancelRequestGoesToCancelled(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)

	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested = 1 WHERE id = 'task-1'`); err != nil {
		t.Fatalf("set cancel_requested: %v", err)
	}

	if err := env.service.ReleaseExecution(
		ctx, claim.TaskID, claim.ExecutionID, tokenHash, "worker_shutdown",
	); err != nil {
		t.Fatalf("ReleaseExecution: %v", err)
	}

	// 取消优先：不能回到 pending
	if status := env.taskStatus(t, "task-1"); status != task.StatusCancelled {
		t.Fatalf("expected cancelled, got %s", status)
	}
}

// ---------------------------------------------------------------------------
// 失败路径
// ---------------------------------------------------------------------------

func TestFailExecution(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)

	if err := env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, tokenHash); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}
	if err := env.service.FailExecution(
		ctx, claim.TaskID, claim.ExecutionID, tokenHash, "timeout", "execution timed out",
	); err != nil {
		t.Fatalf("FailExecution: %v", err)
	}

	if status := env.taskStatus(t, "task-1"); status != task.StatusFailed {
		t.Fatalf("expected failed, got %s", status)
	}
	if code := env.taskErrorCode(t, "task-1"); code != "timeout" {
		t.Fatalf("expected error_code timeout, got %q", code)
	}
	if count := env.activeExecutionCount(t, "task-1"); count != 0 {
		t.Fatalf("expected no active execution, got %d", count)
	}
}

// 无效转换必须被状态机拒绝，且不产生副作用。
func TestInvalidTransitionRollsBack(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)

	// claimed -> review 是非法转换（必须先 running）
	err = env.service.CompleteExecution(
		ctx, claim.TaskID, claim.ExecutionID, tokenHash, "skip running",
	)
	if !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition, got %v", err)
	}

	// 事务必须回滚：任务仍是 claimed，execution 仍 active
	if status := env.taskStatus(t, "task-1"); status != task.StatusClaimed {
		t.Fatalf("expected claimed after rollback, got %s", status)
	}
	if status := env.executionStatus(t, claim.ExecutionID); status != execution.StatusActive {
		t.Fatalf("expected execution still active after rollback, got %s", status)
	}
}

// ---------------------------------------------------------------------------
// 取消
// ---------------------------------------------------------------------------

func TestCancelPendingTaskIsImmediate(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")

	needsWorker, err := env.service.LockTaskForCancel(ctx, "task-1", "需求变更")
	if err != nil {
		t.Fatalf("LockTaskForCancel: %v", err)
	}
	if needsWorker {
		t.Fatal("pending task cancellation should not need worker cooperation")
	}
	if status := env.taskStatus(t, "task-1"); status != task.StatusCancelled {
		t.Fatalf("expected cancelled, got %s", status)
	}
}

func TestCancelRunningTaskNeedsWorker(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	if err := env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, tokenHash); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}

	needsWorker, err := env.service.LockTaskForCancel(ctx, "task-1", "需求变更")
	if err != nil {
		t.Fatalf("LockTaskForCancel: %v", err)
	}
	if !needsWorker {
		t.Fatal("running task cancellation must ask the worker to stop")
	}

	// 只置标记，状态不变（等 Worker 响应）
	var cancelRequested int
	if err := env.db.QueryRow(
		`SELECT cancel_requested FROM tasks WHERE id='task-1'`).Scan(&cancelRequested); err != nil {
		t.Fatalf("read cancel_requested: %v", err)
	}
	if cancelRequested != 1 {
		t.Fatal("expected cancel_requested=1")
	}
	if status := env.taskStatus(t, "task-1"); status != task.StatusRunning {
		t.Fatalf("expected status still running, got %s", status)
	}
}

func TestCancelTerminalTaskIsRejected(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	if _, err := env.db.Exec(
		`UPDATE tasks SET status='completed' WHERE id='task-1'`); err != nil {
		t.Fatalf("set completed: %v", err)
	}

	_, err := env.service.LockTaskForCancel(ctx, "task-1", "太迟了")
	if !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition, got %v", err)
	}
}

// 强制取消：超过宽限期仍无 Worker 确认。
func TestForceCancelExpired(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	if err := env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, tokenHash); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}

	// 标记取消，但把时间设成很久以前（已超宽限期）
	longAgo := domain.FormatTime(time.Now().UTC().Add(-10 * time.Minute))
	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested=1, cancel_requested_at=? WHERE id='task-1'`,
		longAgo); err != nil {
		t.Fatalf("set cancel_requested_at: %v", err)
	}

	forced, err := env.service.ForceCancelExpired(ctx, "task-1", 60)
	if err != nil {
		t.Fatalf("ForceCancelExpired: %v", err)
	}
	if !forced {
		t.Fatal("expected force cancel to take effect")
	}

	if status := env.taskStatus(t, "task-1"); status != task.StatusCancelled {
		t.Fatalf("expected cancelled, got %s", status)
	}
	// 必须标记「未确认终止」，让运维知道 Worker 可能还在跑
	if code := env.taskErrorCode(t, "task-1"); code != "cancel_not_acknowledged" {
		t.Fatalf("expected cancel_not_acknowledged, got %q", code)
	}
	if count := env.activeExecutionCount(t, "task-1"); count != 0 {
		t.Fatalf("expected no active execution, got %d", count)
	}
}

func TestForceCancelRespectsGracePeriod(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	if err := env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, tokenHash); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}

	// 刚请求取消，还没到宽限期
	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested=1, cancel_requested_at=? WHERE id='task-1'`,
		domain.NowText()); err != nil {
		t.Fatalf("set cancel_requested_at: %v", err)
	}

	forced, err := env.service.ForceCancelExpired(ctx, "task-1", 600)
	if err != nil {
		t.Fatalf("ForceCancelExpired: %v", err)
	}
	if forced {
		t.Fatal("must not force-cancel before the grace period elapses")
	}
	if status := env.taskStatus(t, "task-1"); status != task.StatusRunning {
		t.Fatalf("expected still running, got %s", status)
	}
}

// ---------------------------------------------------------------------------
// 数据库不变式复核
// ---------------------------------------------------------------------------

// 尝试走非正常路径制造两个 active execution，数据库必须挡住。
func TestDatabaseBlocksSecondActiveExecution(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	// 绕过领域服务，直接插第二个 active
	now := domain.NowText()
	_, err = env.db.Exec(`
		INSERT INTO task_executions
			(id, task_id, attempt_no, agent_id, status, claim_token_hash,
			 lease_expires_at, created_at, updated_at)
		VALUES ('exec-rogue', 'task-1', 99, 'agent-2', 'active', 'rogue-hash', ?, ?, ?)`,
		domain.FormatTime(time.Now().UTC().Add(time.Hour)), now, now)
	if err == nil {
		t.Fatal("database must block a second active execution")
	}

	// 仍然只有一个 active
	if count := env.activeExecutionCount(t, "task-1"); count != 1 {
		t.Fatalf("expected 1 active execution, got %d", count)
	}
	_ = claim
}

// ---------------------------------------------------------------------------
// 事件时序
// ---------------------------------------------------------------------------

// 事务回滚时不能发布事件。
func TestNoEventPublishedOnFailedTransition(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	tokenHash := execution.HashClaimToken(claim.ClaimToken)

	env.publisher.reset()

	// 非法转换
	err = env.service.CompleteExecution(ctx, claim.TaskID, claim.ExecutionID, tokenHash, "")
	if !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition, got %v", err)
	}

	if events := env.publisher.snapshot(); len(events) != 0 {
		t.Fatalf("no events should be published when the transaction rolls back, got %v", events)
	}
}
