package main

// P3 W1 自动执行主循环：Claim → Start → Runner → Collector → Flush → Complete/Fail/Release。
//
// 设计要点（不要绕过）：
//   - capacity=1 由同步主循环 + execstate 占用 + Runner activeID 三重守卫保证，同一时刻最多一个执行；
//   - 不自创 task_timeout：执行截止 = min(剩余租约, RunTimeoutSeconds)，租约只由 Hub 返回值刷新；
//   - 续租是单一 goroutine，成功才用返回 lease_expires_at 调用 SetLeaseExpiresAt；
//     cancel_requested / lease lost 时取消 Runner 并安全收尾；
//   - 取消感知时限 = LeaseRenewSeconds（到期未收到取消确认也触发安全收尾），不得伪造已取消确认；
//   - Completed 推荐仅为建议，Hub 状态机与 U2 fail-closed 仍是决定方；
//   - LOST 后旧 execution 不再写有效上报，迟到 Complete/Fail 只记录不覆盖新状态。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/client"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/execstate"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/results"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/runtime/opencode"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/verify"
)

type hubExecutionClient interface {
	Claim(ctx context.Context, supportedModels []string) (*client.ClaimResult, error)
	Start(ctx context.Context, executionID, claimToken string) (*client.ExecutionStatus, error)
	Renew(ctx context.Context, executionID, claimToken string) (time.Time, error)
	Complete(ctx context.Context, executionID, claimToken, resultSummary string) (*client.ExecutionStatus, error)
	Fail(ctx context.Context, executionID, claimToken, errorCode, errorMessage string) (*client.ExecutionStatus, error)
	Release(ctx context.Context, executionID, claimToken, reason string) (*client.ExecutionStatus, error)
	Heartbeat(ctx context.Context, version, runtimeName, runtimeVersion string) (*client.HeartbeatResult, error)
}

type runnerController interface {
	Run(ctx context.Context, request opencode.Request) (<-chan opencode.Event, error)
	Cancel(executionID string) error
	Wait(ctx context.Context, executionID string) (opencode.Result, error)
}

// executionStateStore 是 run_loop 对本地执行状态的最小依赖；生产使用 *execstate.Manager，
// 测试用可编程 stub 注入指定方法的持久化错误（必须走真实 runOnce 调用链）。
type executionStateStore interface {
	Snapshot() execstate.Snapshot
	BeginExecution(workerID, executionID, taskID, projectRoot string) error
	SetLeaseExpiresAt(at time.Time) error
	UpdatePhase(phase string) error
	EndExecution() error
}

type workerRuntime struct {
	activeMu           sync.Mutex
	activeRun          *executionRun
	config             Config
	hub                hubExecutionClient
	runner             runnerController
	collector          *results.Collector
	uploader           *results.Uploader
	store              *results.Store
	state              executionStateStore
	workerID           string
	logger             *slog.Logger
	now                func() time.Time
	sleep              func(ctx context.Context, duration time.Duration) error
	flushLimit         time.Duration
	renewInterval      time.Duration // test injection; 0 = LeaseRenewSeconds
	leaseCheckInterval time.Duration // test injection; 0 = default check period

	statePersistMu  sync.Mutex
	statePersistErr error
	flushCalls      int
}

type executionOutcomeKind int

const (
	outcomePending executionOutcomeKind = iota
	outcomeComplete
	outcomeFail
	outcomeRelease
	outcomeLost
	outcomeQuarantined
)

type executionRun struct {
	claim       *client.ClaimResult
	executionID string
	taskID      string
	claimToken  string
	projectRoot string
	model       string
	prompt      string

	mu                     sync.Mutex
	leaseExpires           time.Time
	renewInFlight          bool
	renewPersistedLease    time.Time
	leaseRenewed           chan struct{} // Renew 成功信号（缓冲 1，可合并；丢失的中间状态由 Timer 触发时全量重读兜底）
	runDeadline            time.Time     // RunTimeout 绝对截止（不随 Renew 延长）
	cancelFlag             bool
	quarantinedFlag        bool
	lostFlag               bool
	renewErr               error
	shutdownFlag           bool
	transientRenewFailures int
	outcome                opencode.Result
	outcomeSet             bool
	consumeResult          *results.ConsumeResult
}

func (run *executionRun) markQuarantined() {
	run.mu.Lock()
	run.quarantinedFlag = true
	run.mu.Unlock()
}

func (run *executionRun) isQuarantined() bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.quarantinedFlag
}

func (run *executionRun) markCancel() {
	run.mu.Lock()
	run.cancelFlag = true
	run.mu.Unlock()
}

func (run *executionRun) markLost(reason error) {
	run.mu.Lock()
	run.lostFlag = true
	if reason != nil {
		run.renewErr = reason
	}
	run.mu.Unlock()
}

// tryMarkLostForExpiredLease 在锁内一次性完成「重读最新租约 → 判断是否越过租约截止 → 标记 LOST」。
// Timer 触发时必须调用本函数重新决策（不能用触发瞬间的旧租约值），从而消除「Renew 与 Timer 同时发生」
// 时把已成功续租的 execution 误标 LOST 的竞态；只有 min(abs, lease) 仍已到期且租约本身已到期才成立。
func (run *executionRun) tryMarkLostForExpiredLease(now time.Time) bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.lostFlag {
		return true
	}
	if run.renewInFlight {
		return false
	}
	deadline := run.runDeadline
	if !run.leaseExpires.IsZero() && (deadline.IsZero() || run.leaseExpires.Before(deadline)) {
		deadline = run.leaseExpires
	}
	if deadline.IsZero() || now.Before(deadline) {
		return false
	}
	if run.leaseExpires.IsZero() || deadline.Before(run.leaseExpires) {
		// 到期的是 RunDeadline 绝对截止而非租约：不标记 LOST，Runner 内部 deadline 负责终止。
		return false
	}
	run.lostFlag = true
	run.renewErr = errors.New("lease expired locally")
	return true
}

func (run *executionRun) markShutdown() {
	run.mu.Lock()
	run.shutdownFlag = true
	run.mu.Unlock()
}

// beginRenewTransition marks hub-renewed lease transition in flight; timer must not judge LOST by old lease.
func (run *executionRun) beginRenewTransition() bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.lostFlag {
		return false
	}
	run.renewInFlight = true
	return true
}

func (run *executionRun) commitRenewTransition(newExpiry time.Time) bool {
	run.mu.Lock()
	if run.lostFlag {
		run.renewInFlight = false
		run.mu.Unlock()
		return false
	}
	run.renewInFlight = false
	run.leaseExpires = newExpiry
	run.renewPersistedLease = newExpiry
	renewSignal := run.leaseRenewed
	run.mu.Unlock()
	if renewSignal != nil {
		select {
		case renewSignal <- struct{}{}:
		default:
		}
	}
	return true
}

func (run *executionRun) abortRenewTransition() {
	run.mu.Lock()
	run.renewInFlight = false
	run.mu.Unlock()
}

func (run *executionRun) setLease(expiresAt time.Time) (renewSignal chan struct{}) {
	run.mu.Lock()
	run.leaseExpires = expiresAt
	renewSignal = run.leaseRenewed
	run.mu.Unlock()
	if renewSignal != nil {
		select {
		case renewSignal <- struct{}{}:
		default:
		}
	}
	return renewSignal
}

func (run *executionRun) flags() (cancelRequested, lost, shutdown bool) {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.cancelFlag, run.lostFlag, run.shutdownFlag
}

func (run *executionRun) lease() time.Time {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.leaseExpires
}

func (run *executionRun) isLost() bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.lostFlag
}

func (run *executionRun) isCancelRequested() bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.cancelFlag
}

func (run *executionRun) isShutdown() bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.shutdownFlag
}

func (run *executionRun) effectiveDeadline(now time.Time) time.Time {
	run.mu.Lock()
	defer run.mu.Unlock()
	deadline := run.runDeadline
	if !run.leaseExpires.IsZero() && (deadline.IsZero() || run.leaseExpires.Before(deadline)) {
		deadline = run.leaseExpires
	}
	return deadline
}

// nextDeadlineWait 返回 Deadline Timer 下次应等待的时长；<=0 表示没有未来截止可等。
// 只按「仍有效」的截止武装 Timer：RunDeadline 到期后由 Runner 自身终止，此时只保留
// 租约到期监控（LOST 检测）；两者都已越过则交由 Renew 信号与低频 ticker 兜底，
// 避免对已过期截止 Reset(0) 形成忙循环。
func (run *executionRun) nextDeadlineWait(now time.Time) time.Duration {
	run.mu.Lock()
	candidates := [2]time.Time{run.runDeadline, run.leaseExpires}
	run.mu.Unlock()
	var wait time.Duration
	for _, candidate := range candidates {
		if candidate.IsZero() || !now.Before(candidate) {
			continue
		}
		if remaining := candidate.Sub(now); wait == 0 || remaining < wait {
			wait = remaining
		}
	}
	return wait
}

func chooseModel(taskModel, defaultModel string) (string, error) {
	if trimmed := strings.TrimSpace(taskModel); trimmed != "" {
		return trimmed, nil
	}
	if trimmed := strings.TrimSpace(defaultModel); trimmed != "" {
		return trimmed, nil
	}
	return "", errors.New("no model available: task.model is empty and default_model is not configured")
}

func choosePrompt(task client.TaskInfo) (string, error) {
	if description := strings.TrimSpace(task.Description); description != "" {
		return description, nil
	}
	if title := strings.TrimSpace(task.Title); title != "" {
		return title, nil
	}
	return "", errors.New("task has neither description nor title; refusing to fabricate a prompt")
}

func executionDeadline(now, leaseExpiresAt time.Time, runTimeout time.Duration) time.Time {
	candidate := now.Add(runTimeout)
	if leaseExpiresAt.Before(candidate) {
		candidate = leaseExpiresAt
	}
	return candidate
}

func pollSleep(claimPollAfterSeconds int, claimPollSeconds int) time.Duration {
	seconds := claimPollAfterSeconds
	if seconds <= 0 {
		seconds = claimPollSeconds
	}
	if seconds < 1 {
		seconds = 1
	}
	if claimPollSeconds > 0 && seconds > claimPollSeconds {
		seconds = claimPollSeconds
	}
	return time.Duration(seconds) * time.Second
}

func sleepWithContext(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (rt *workerRuntime) setActiveRun(run *executionRun) {
	rt.activeMu.Lock()
	rt.activeRun = run
	rt.activeMu.Unlock()
}

func (rt *workerRuntime) clearActiveRun(run *executionRun) {
	rt.activeMu.Lock()
	if rt.activeRun == run {
		rt.activeRun = nil
	}
	rt.activeMu.Unlock()
}

func (rt *workerRuntime) markActiveShutdown() {
	rt.activeMu.Lock()
	run := rt.activeRun
	rt.activeMu.Unlock()
	if run != nil {
		run.markShutdown()
	}
}

func (rt *workerRuntime) latchStatePersistError(err error) {
	if err == nil {
		return
	}
	rt.statePersistMu.Lock()
	if rt.statePersistErr == nil {
		rt.statePersistErr = err
	}
	rt.statePersistMu.Unlock()
	rt.logger.Error("worker local state persistence failed; blocking new claims", "error", err)
}

func (rt *workerRuntime) statePersistFailure() error {
	rt.statePersistMu.Lock()
	defer rt.statePersistMu.Unlock()
	return rt.statePersistErr
}

func (rt *workerRuntime) renewLoop(ctx context.Context, run *executionRun) {
	interval := time.Duration(rt.config.LeaseRenewSeconds) * time.Second
	if rt.renewInterval > 0 {
		interval = rt.renewInterval
	}
	if interval <= 0 {
		interval = 60 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		newExpiry, err := rt.hub.Renew(ctx, run.executionID, run.claimToken)
		if err == nil {
			// 同步边界：Hub 请求（无锁）→ beginRenewTransition（锁内标记在途，挡 Timer 按旧租约判 LOST）
			// → 本地落盘（无锁）→ commitRenewTransition（锁内原子写入新租约并清在途）。
			// 持久化失败：abort 后标记 LOST，不把未落盘新租约当作有效租约；LOST 后 commit 拒绝恢复。
			if !run.beginRenewTransition() {
				continue
			}
			if persistErr := rt.state.SetLeaseExpiresAt(newExpiry); persistErr != nil {
				run.abortRenewTransition()
				rt.latchStatePersistError(fmt.Errorf("persist renewed lease: %w", persistErr))
				run.markLost(fmt.Errorf("persist renewed lease: %w", persistErr))
				_ = rt.runner.Cancel(run.executionID)
				return
			}
			if !run.commitRenewTransition(newExpiry) {
				continue
			}
			continue
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		if client.IsCancelRequested(err) {
			run.markCancel()
			run.mu.Lock()
			run.renewErr = err
			run.mu.Unlock()
			_ = rt.runner.Cancel(run.executionID)
			return
		}
		if client.IsLeaseLost(err) {
			run.markLost(err)
			_ = rt.runner.Cancel(run.executionID)
			return
		}
		run.mu.Lock()
		run.renewErr = err
		run.transientRenewFailures++
		run.mu.Unlock()
		rt.logger.Warn("lease renew failed, will retry", "execution_id", run.executionID, "error", err)
	}
}

func (rt *workerRuntime) runOnce(ctx context.Context, claim *client.ClaimResult) (executionOutcomeKind, opencode.Result, error) {
	executionID := claim.ExecutionID
	taskID := claim.TaskID
	claimToken := claim.ClaimToken
	projectRoot := claim.Project.RootPath

	model, modelErr := chooseModel(claim.Task.Model, rt.config.DefaultModel)
	prompt, promptErr := choosePrompt(claim.Task)
	if modelErr != nil || promptErr != nil {
		if modelErr != nil {
			return rt.failBeforeRun(ctx, claim, "no_model", modelErr.Error())
		}
		return rt.failBeforeRun(ctx, claim, "no_prompt", promptErr.Error())
	}

	projectPath, pathErr := verify.ValidateProjectRoot(projectRoot, rt.config.AllowedRoots)
	if pathErr != nil {
		return rt.failBeforeRun(ctx, claim, "project_outside_allowed_roots", pathErr.Error())
	}
	validatedRoot := projectPath.Root

	run := &executionRun{
		claim:        claim,
		executionID:  executionID,
		taskID:       taskID,
		claimToken:   claimToken,
		projectRoot:  validatedRoot,
		model:        model,
		prompt:       prompt,
		leaseExpires: claim.LeaseExpiresAt,
		leaseRenewed: make(chan struct{}, 1),
	}

	if err := rt.state.BeginExecution(rt.workerID, executionID, taskID, validatedRoot); err != nil {
		if errors.Is(err, execstate.ErrPersistFailed) {
			// 持久化失败 ≠ 普通 busy：闩锁阻断后续 Claim，尝试安全 Release 当前 Claim，
			// 绝不静默当作 busy 继续轮询。
			rt.latchStatePersistError(fmt.Errorf("begin execution state: %w", err))
			if releaseErr := rt.releaseClaim(ctx, claim, "state_persist_failed"); releaseErr != nil {
				rt.logger.Warn("release after begin persist failure failed", "execution_id", executionID, "error", releaseErr)
			}
			return outcomeFail, opencode.Result{}, nil
		}
		rt.logger.Warn("local execution slot busy; releasing freshly claimed execution",
			"execution_id", executionID, "task_id", taskID, "error", err)
		if releaseErr := rt.releaseClaim(ctx, claim, "worker local slot busy"); releaseErr != nil {
			rt.logger.Warn("release after slot busy failed", "execution_id", executionID, "error", releaseErr)
		}
		return outcomeRelease, opencode.Result{}, nil
	}
	var quarantinedRun bool
	defer func() {
		if quarantinedRun || run.isQuarantined() {
			// quarantine 终局：本地 Active 保留，不得清除（旧进程可能仍在，沿用 P3-12 人工恢复）。
			rt.logger.Error("quarantined execution retained locally; manual recovery required before clearing state", "execution_id", executionID, "task_id", taskID, "worker_id", rt.workerID)
			return
		}
		if endErr := rt.state.EndExecution(); endErr != nil {
			rt.latchStatePersistError(fmt.Errorf("end execution state: %w", endErr))
			rt.logger.Error("failed to clear local execution state; slot remains occupied", "execution_id", executionID, "error", endErr)
		}
	}()
	if leaseErr := rt.state.SetLeaseExpiresAt(claim.LeaseExpiresAt); leaseErr != nil {
		// Claim 租约未落盘：闩锁 + 不启动 Runner + 安全 Release；不得经 Flush 把根因伪装成 upload_incomplete。
		rt.latchStatePersistError(fmt.Errorf("persist claim lease: %w", leaseErr))
		if releaseErr := rt.releaseClaim(ctx, claim, "state_persist_failed: "+leaseErr.Error()); releaseErr != nil {
			rt.logger.Warn("release after claim lease persist failure failed", "execution_id", executionID, "error", releaseErr)
		}
		return outcomeFail, opencode.Result{
			ExecutionID: executionID, TaskID: taskID,
			State: opencode.StateFailed, Outcome: opencode.OutcomeProcessError,
			ErrorCode: "state_persist_failed", ErrorMessage: leaseErr.Error(),
			StartedAt: rt.now(), EndedAt: rt.now(),
		}, nil
	}
	rt.setActiveRun(run)
	defer rt.clearActiveRun(run)
	// 关停信号传播：父 ctx 结束时标记本轮 shutdown，waitForRunner 据此取消 Runner 并走 Release 收尾。
	shutdownWatchDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			run.markShutdown()
		case <-shutdownWatchDone:
		}
	}()
	defer close(shutdownWatchDone)

	if err := rt.uploader.Register(executionID, claimToken); err != nil {
		rt.logger.Warn("register uploader failed", "execution_id", executionID, "error", err)
		return rt.finishExecution(ctx, run, opencode.Result{
			ExecutionID: executionID, TaskID: taskID,
			State: opencode.StateFailed, Outcome: opencode.OutcomeProcessError,
			ErrorCode: "uploader_register_failed", ErrorMessage: err.Error(),
			StartedAt: rt.now(), EndedAt: rt.now(),
		}, nil)
	}
	defer rt.uploader.Unregister(executionID)

	if err := rt.collector.StartExecution(results.ExecutionMeta{
		ExecutionID: executionID,
		TaskID:      taskID,
		WorkerID:    rt.workerID,
		ProjectRoot: validatedRoot,
		CreatedAt:   rt.now(),
		UpdatedAt:   rt.now(),
	}); err != nil {
		rt.logger.Warn("begin local result execution failed", "execution_id", executionID, "error", err)
		return rt.finishExecution(ctx, run, opencode.Result{
			ExecutionID: executionID, TaskID: taskID,
			State: opencode.StateFailed, Outcome: opencode.OutcomeProcessError,
			ErrorCode: "collector_start_failed", ErrorMessage: err.Error(),
			StartedAt: rt.now(), EndedAt: rt.now(),
		}, nil)
	}
	_ = rt.collector.RecordLog(executionID, "info", "execution claimed; starting runner")

	baseline, baselineErr := rt.collector.CaptureBaseline(ctx, validatedRoot)
	if baselineErr != nil {
		_ = rt.collector.RecordLog(executionID, "warn", "git baseline unavailable: "+baselineErr.Error())
		baseline = nil
	}

	if _, err := rt.hub.Start(ctx, executionID, claimToken); err != nil {
		rt.logger.Warn("hub start failed; releasing execution without starting runner",
			"execution_id", executionID, "error", err)
		if client.IsLeaseLost(err) {
			run.markLost(err)
		}
		_ = rt.collector.RecordLog(executionID, "error", "hub start failed: "+err.Error())
		if run.isLost() {
			// 租约已丢失：迟到的 Release 同样会被 Hub 拒，只清理本地不掩盖丢失事实。
			return outcomeLost, opencode.Result{}, nil
		}
		if releaseErr := rt.releaseClaim(ctx, claim, "hub start failed"); releaseErr != nil {
			rt.logger.Warn("release after start failure failed", "execution_id", executionID, "error", releaseErr)
		}
		return outcomeRelease, opencode.Result{}, nil
	}
	if phaseErr := rt.state.UpdatePhase("running"); phaseErr != nil {
		// UpdatePhase 落盘失败不得被忽略：闩锁 + 不启动 Runner + 安全 Release，错误码保留 state_persist_failed。
		rt.latchStatePersistError(fmt.Errorf("update phase running: %w", phaseErr))
		if releaseErr := rt.releaseClaim(ctx, claim, "state_persist_failed: "+phaseErr.Error()); releaseErr != nil {
			rt.logger.Warn("release after update phase failure failed", "execution_id", executionID, "error", releaseErr)
		}
		return outcomeFail, opencode.Result{
			ExecutionID: executionID, TaskID: taskID,
			State: opencode.StateFailed, Outcome: opencode.OutcomeProcessError,
			ErrorCode: "state_persist_failed", ErrorMessage: phaseErr.Error(),
			StartedAt: rt.now(), EndedAt: rt.now(),
		}, nil
	}
	_ = rt.collector.RecordRuntimeState(executionID, "running")

	now := rt.now()
	runTimeout := time.Duration(rt.config.RunTimeoutSeconds) * time.Second
	if runTimeout <= 0 {
		runTimeout = 30 * time.Minute
	}
	run.runDeadline = now.Add(runTimeout)
	deadline := executionDeadline(now, claim.LeaseExpiresAt, runTimeout)
	remain := deadline.Sub(now)
	if remain <= 0 {
		_ = rt.collector.RecordLog(executionID, "warn", "lease already expired before runner start")
		rt.uploader.Unregister(executionID)
		return rt.finishExecution(ctx, run, opencode.Result{
			ExecutionID: executionID, TaskID: taskID,
			State: opencode.StateFailed, Outcome: opencode.OutcomeProcessError,
			ErrorCode: "lease_expired", ErrorMessage: "lease expired before runner start",
			StartedAt: now, EndedAt: now,
		}, baseline)
	}

	absDeadline := run.runDeadline
	runCtx, cancelRun := context.WithTimeout(ctx, time.Until(absDeadline))
	if time.Until(absDeadline) <= 0 {
		cancelRun()
	}
	defer cancelRun()

	renewCtx, cancelRenew := context.WithCancel(ctx)
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		rt.renewLoop(renewCtx, run)
	}()
	var stopRenewOnce sync.Once
	stopRenew := func() {
		stopRenewOnce.Do(func() {
			cancelRenew()
			<-renewDone
		})
	}
	// quarantine 终局需要续租存活：该分支返回时跳过 stopRenew（goroutine 由 Worker 存活期持有，
	// 父 ctx 取消时随 renewCtx 结束）；其余路径由 stopRenew 收尾。
	defer func() {
		if !quarantinedRun {
			stopRenew()
		}
	}()

	effectiveRemain := time.Until(run.effectiveDeadline(rt.now()))
	if effectiveRemain <= 0 {
		_ = rt.collector.RecordLog(executionID, "warn", "lease already expired before runner start")
		stopRenew()
		return rt.finishExecution(ctx, run, opencode.Result{
			ExecutionID: executionID, TaskID: taskID,
			State: opencode.StateFailed, Outcome: opencode.OutcomeProcessError,
			ErrorCode: "lease_expired", ErrorMessage: "lease expired before runner start",
			StartedAt: now, EndedAt: now,
		}, baseline)
	}
	// Runner 只接收不可延长的绝对 Deadline；动态租约由 renewLoop + waitForRunner 精确监控，
	// 不再把启动瞬间的剩余租约作为固定 Timeout 下传（那会冻结在初始租约处）。
	events, runErr := rt.runner.Run(runCtx, opencode.Request{
		ExecutionID: executionID,
		TaskID:      taskID,
		ProjectRoot: validatedRoot,
		Prompt:      prompt,
		Model:       model,
		Deadline:    run.runDeadline,
	})
	if runErr != nil {
		_ = rt.collector.RecordLog(executionID, "error", "runner start failed: "+runErr.Error())
		stopRenew()
		return rt.finishExecution(ctx, run, opencode.Result{
			ExecutionID: executionID, TaskID: taskID,
			State: opencode.StateFailed, Outcome: opencode.OutcomeProcessError,
			ErrorCode: "start_failed", ErrorMessage: runErr.Error(),
			StartedAt: now, EndedAt: rt.now(),
		}, baseline)
	}

	consumeDone := make(chan *results.ConsumeResult, 1)
	go func() {
		consumeDone <- rt.collector.Consume(runCtx, executionID, events)
	}()

	result, waitErr := rt.waitForRunner(runCtx, run)
	if waitErr != nil && !errors.Is(waitErr, context.DeadlineExceeded) && !errors.Is(waitErr, context.Canceled) {
		rt.logger.Warn("wait runner failed", "execution_id", executionID, "error", waitErr)
	}

	if result.State == opencode.StateQuarantined {
		// 必须在等待 consumeDone 之前进入隔离终局：Reader 未退出时 events 保持打开，
		// Collector.Consume 的 range 永不结束，无条件等待会让终局永不执行（第四轮 P3-11）。
		// 此处不等待 consumeDone：该 goroutine 由 Runner 侧 Reader 退出后经 events 关闭自然结束；
		// 若 Reader 隔离未退出则为明示遗留，不关闭仍有发送者的 events，不假装正常退出。
		run.mu.Lock()
		run.consumeResult = nil
		run.mu.Unlock()
	} else {
		consumeResult := <-consumeDone
		run.mu.Lock()
		run.consumeResult = consumeResult
		run.mu.Unlock()
		if consumeResult != nil && consumeResult.Dropped > 0 {
			_ = rt.collector.RecordLog(executionID, "error",
				fmt.Sprintf("collector dropped %d events (storage failure); results are incomplete", consumeResult.Dropped))
		}
	}

	if result.State == opencode.StateQuarantined {
		// quarantine 独立终局：不结束 Hub execution、不 Flush、保留本地 Active 与 Runner 隔离状态；
		// Worker 存活时继续 Renew 保活（防任务重分配），Renew 失败走既有 LOST 语义由 renewLoop 标记。
		// 无 fencing token 时若续租失败且旧进程仍存活，仍存在任务被重新分配的窗口——明确记录，不伪造保证。
		run.markQuarantined()
		quarantinedRun = true
		_ = rt.collector.RecordRuntimeResult(executionID, result)
		_ = rt.collector.RecordLog(executionID, "error", "execution quarantined: process exit not confirmed; local active retained, hub lease kept by renew, manual recovery required")
		if _, finalizeErr := rt.collector.Finalize(ctx, executionID, run.projectRoot, result, baseline, nil); finalizeErr != nil {
			rt.logger.Warn("finalize quarantined execution failed", "execution_id", executionID, "error", finalizeErr)
		}
		rt.uploader.CancelExecution(executionID)
		rt.logger.Error("execution quarantined; retaining local active and hub lease via renew (no fencing token: realloc risk remains if renew fails while old process lives)",
			"execution_id", executionID, "task_id", taskID, "worker_id", rt.workerID)
		return outcomeQuarantined, result, nil
	}
	_ = rt.collector.RecordRuntimeResult(executionID, result)
	run.mu.Lock()
	run.outcome = result
	run.outcomeSet = true
	run.mu.Unlock()

	stopRenew()
	return rt.finishExecution(ctx, run, result, baseline)
}

func (rt *workerRuntime) failBeforeRun(ctx context.Context, claim *client.ClaimResult, errorCode, message string) (executionOutcomeKind, opencode.Result, error) {
	rt.logger.Warn("execution rejected before run", "execution_id", claim.ExecutionID, "error_code", errorCode, "message", message)
	failCtx, failCancel := rt.endCtxForFinish(ctx)
	defer failCancel()
	if _, err := rt.hub.Fail(failCtx, claim.ExecutionID, claim.ClaimToken, errorCode, message); err != nil {
		if client.IsLeaseLost(err) {
			return outcomeLost, opencode.Result{}, nil
		}
		rt.logger.Warn("hub fail before run failed", "execution_id", claim.ExecutionID, "error", err)
		if releaseErr := rt.releaseClaim(failCtx, claim, "fail rejected: "+errorCode); releaseErr == nil {
			return outcomeRelease, opencode.Result{}, nil
		}
		return outcomeFail, opencode.Result{}, nil
	}
	return outcomeFail, opencode.Result{}, nil
}

func (rt *workerRuntime) waitForRunner(ctx context.Context, run *executionRun) (opencode.Result, error) {
	resultCh := make(chan opencode.Result, 1)
	errCh := make(chan error, 1)
	go func() {
		// 用 Background 等待真实退出结果：runCtx 到期只代表截止到达，不代表进程已退出，
		// 若把 runCtx 传给 Wait，Runner.Wait 会因 ctx.Done 返回零值结果，丢失真实退出码。
		result, err := rt.runner.Wait(context.Background(), run.executionID)
		resultCh <- result
		errCh <- err
	}()

	// 精确截止监控：Timer 按当前 min(RunDeadline, Lease) 剩余时长等待；Renew 成功经信号通道通知重算。
	// Timer 触发时不直接判定 LOST，而是锁内重读最新 leaseExpires 再决策，消除 Renew 与 Timer 并发竞态；
	// 信号通道缓冲为 1 允许合并通知，合并窗口内 Timer 的全量重读兜底不丢失最新租约。
	// 低频 ticker 仅兜底 lost/cancel/shutdown 标志，不再承担主要截止检测。
	resetTimer := func(timer *time.Timer) {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		// 无未来截止时不重置，避免 Reset(0) 立即触发形成忙循环。
		if remaining := run.nextDeadlineWait(rt.now()); remaining > 0 {
			timer.Reset(remaining)
		}
	}
	deadlineTimer := time.NewTimer(0)
	resetTimer(deadlineTimer)
	defer deadlineTimer.Stop()
	checkEvery := 30 * time.Second
	if rt.leaseCheckInterval > 0 {
		checkEvery = rt.leaseCheckInterval
	}
	if checkEvery <= 0 {
		checkEvery = 30 * time.Second
	}
	ticker := time.NewTicker(checkEvery)
	defer ticker.Stop()

	for {
		select {
		case result := <-resultCh:
			return result, <-errCh
		case <-run.leaseRenewed:
			if run.isLost() {
				continue
			}
			resetTimer(deadlineTimer)
		case <-deadlineTimer.C:
			if run.tryMarkLostForExpiredLease(rt.now()) {
				_ = rt.runner.Cancel(run.executionID)
				continue
			}
			resetTimer(deadlineTimer)
		case <-ticker.C:
			if run.isLost() || run.isCancelRequested() {
				_ = rt.runner.Cancel(run.executionID)
				continue
			}
			if run.isShutdown() {
				// 关停不是_LOST：不标记 lost，finish 走 Release 分支
				_ = rt.runner.Cancel(run.executionID)
				continue
			}
			if run.tryMarkLostForExpiredLease(rt.now()) {
				_ = rt.runner.Cancel(run.executionID)
				continue
			}
			if ctx.Err() != nil {
				continue
			}
		case <-ctx.Done():
			// ctx 结束 ≠ 进程退出：先确保进程树被终止，再阻塞等待真实结果，避免忙等自旋。
			_ = rt.runner.Cancel(run.executionID)
			result := <-resultCh
			return result, <-errCh
		}
	}
}

func (rt *workerRuntime) endCtxForFinish(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.Background(), 15*time.Second)
}

func (rt *workerRuntime) finishExecution(
	ctx context.Context,
	run *executionRun,
	result opencode.Result,
	baseline *results.GitBaseline,
) (executionOutcomeKind, opencode.Result, error) {
	executionID := run.executionID
	taskID := run.taskID
	claimToken := run.claimToken
	endCtx, endCancel := rt.endCtxForFinish(ctx)
	defer endCancel()

	cancelRequested, lost, _ := run.flags()
	summary, finalizeErr := rt.collector.Finalize(endCtx, executionID, run.projectRoot, result, baseline, nil)
	if finalizeErr != nil {
		rt.logger.Warn("finalize execution results failed", "execution_id", executionID, "error", finalizeErr)
		_ = rt.collector.RecordLog(executionID, "error", "finalize failed: "+finalizeErr.Error())
	}

	if lost || run.isLost() {
		rt.uploader.CancelExecution(executionID)
		rt.logger.Warn("execution lease lost; records retained locally, no hub completion claimed",
			"execution_id", executionID, "task_id", taskID)
		return outcomeLost, result, nil
	}

	flushErr := rt.flushBounded(endCtx, executionID)
	if flushErr != nil {
		_ = rt.collector.RecordLog(executionID, "error", "result upload incomplete: "+flushErr.Error())
		// 取消优先于上传失败分类：用户取消时落 cancelled，不用 upload_incomplete 掩盖取消意图。
		failCode := "upload_incomplete"
		failMessage := flushErr.Error()
		if cancelRequested || run.isCancelRequested() {
			failCode = "cancelled"
			failMessage = "cancelled by user request (upload also incomplete: " + flushErr.Error() + ")"
		}
		if _, err := rt.hub.Fail(endCtx, executionID, claimToken, failCode, failMessage); err != nil {
			rt.logger.Warn("hub fail after upload incomplete failed", "execution_id", executionID, "error", err)
			if client.IsLeaseLost(err) {
				return outcomeLost, result, nil
			}
		}
		return outcomeFail, result, nil
	}

	if cancelRequested || run.isCancelRequested() {
		if _, err := rt.hub.Fail(endCtx, executionID, claimToken, "cancelled", "cancelled by user request"); err != nil {
			rt.logger.Warn("hub fail on cancel failed", "execution_id", executionID, "error", err)
			if client.IsLeaseLost(err) {
				return outcomeLost, result, nil
			}
		}
		return outcomeFail, result, nil
	}
	if run.isShutdown() {
		if _, err := rt.hub.Release(endCtx, executionID, claimToken, "worker shutting down"); err != nil {
			rt.logger.Warn("hub release on shutdown failed", "execution_id", executionID, "error", err)
			if client.IsLeaseLost(err) {
				return outcomeLost, result, nil
			}
		}
		return outcomeRelease, result, nil
	}

	switch result.Outcome {
	case opencode.OutcomeCompleted:
		if result.ProcessExitCode == 0 && result.ToolFailures == 0 && result.PermissionDenied == 0 &&
			result.RuntimeErrors == 0 && result.ParseErrors == 0 && !result.OutputLimit {
			summaryText := summarizeResult(result, summary)
			if _, err := rt.hub.Complete(endCtx, executionID, claimToken, summaryText); err != nil {
				rt.logger.Warn("hub complete failed", "execution_id", executionID, "error", err)
				if client.IsLeaseLost(err) {
					return outcomeLost, result, nil
				}
				return outcomeFail, result, nil
			}
			return outcomeComplete, result, nil
		}
		fallthrough
	default:
		errorCode := results.SummaryFailureCode(result.Outcome)
		if errorCode == "" {
			errorCode = "runtime_unknown"
		}
		errorMessage := result.ErrorMessage
		if errorMessage == "" && result.ErrorCode != "" {
			errorMessage = result.ErrorCode
		}
		if errorMessage == "" {
			errorMessage = fmt.Sprintf("runtime outcome=%s exit_code=%d", result.Outcome, result.ProcessExitCode)
		}
		if _, err := rt.hub.Fail(endCtx, executionID, claimToken, errorCode, errorMessage); err != nil {
			rt.logger.Warn("hub fail failed", "execution_id", executionID, "error", err)
			if client.IsLeaseLost(err) {
				return outcomeLost, result, nil
			}
			return outcomeFail, result, nil
		}
		return outcomeFail, result, nil
	}
}

const minFlushWindow = 500 * time.Millisecond

func (rt *workerRuntime) flushBounded(ctx context.Context, executionID string) error {
	rt.flushCalls++
	limit := rt.flushLimit
	if limit <= 0 {
		limit = 30 * time.Second
	}
	leaseExpires := rt.leaseOf(executionID)
	if leaseExpires.IsZero() {
		return fmt.Errorf("%w: local lease unknown, %s", results.ErrUploadIncomplete, "flush skipped")
	}
	remaining := time.Until(leaseExpires)
	if remaining < minFlushWindow {
		return fmt.Errorf("%w: lease remaining %s below minimum window %s", results.ErrUploadIncomplete, remaining, minFlushWindow)
	}
	if remaining < limit {
		limit = remaining
	}
	flushCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	rt.uploader.Notify(executionID)
	return rt.uploader.Flush(flushCtx)
}

func (rt *workerRuntime) leaseOf(executionID string) time.Time {
	snapshot := rt.state.Snapshot()
	if snapshot.ExecutionID != executionID || snapshot.LeaseExpiresAt == nil {
		return time.Time{}
	}
	return *snapshot.LeaseExpiresAt
}

func (rt *workerRuntime) releaseClaim(ctx context.Context, claim *client.ClaimResult, reason string) error {
	_, err := rt.hub.Release(ctx, claim.ExecutionID, claim.ClaimToken, reason)
	return err
}

func summarizeResult(result opencode.Result, summary *results.Summary) string {
	if summary != nil {
		return fmt.Sprintf("outcome=%s exit_code=%d tool_failures=%d permission_denied=%d runtime_errors=%d parse_errors=%d duration_ms=%d artifacts=%d",
			result.Outcome, result.ProcessExitCode, result.ToolFailures, result.PermissionDenied,
			result.RuntimeErrors, result.ParseErrors, summary.DurationMS, summary.ArtifactCount)
	}
	return fmt.Sprintf("outcome=%s exit_code=%d tool_failures=%d permission_denied=%d runtime_errors=%d parse_errors=%d",
		result.Outcome, result.ProcessExitCode, result.ToolFailures, result.PermissionDenied,
		result.RuntimeErrors, result.ParseErrors)
}

func (rt *workerRuntime) runLoop(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return nil
		}

		if persistErr := rt.statePersistFailure(); persistErr != nil {
			rt.logger.Error("local state persistence failure latched; refusing new claims", "error", persistErr)
			if sleepErr := rt.sleep(ctx, pollSleep(0, rt.config.ClaimPollSeconds)); sleepErr != nil {
				return nil
			}
			continue
		}
		// capacity=1 前置守卫：本地槽位忙时连 Claim 都不发，避免领到却无法执行的 execution 泄漏到租约耗尽被动回收。
		if rt.state.Snapshot().Active() {
			rt.logger.Warn("local execution slot still active; not claiming new work",
				"execution_id", rt.state.Snapshot().ExecutionID)
			if sleepErr := rt.sleep(ctx, pollSleep(0, rt.config.ClaimPollSeconds)); sleepErr != nil {
				return nil
			}
			continue
		}
		claim, err := rt.hub.Claim(ctx, rt.config.SupportedModels)
		if err != nil {
			if errors.Is(err, client.ErrUnauthorized) || errors.Is(err, client.ErrForbidden) {
				return fmt.Errorf("worker authorization failed; re-pair required: %w", err)
			}
			if errors.Is(err, client.ErrClaimOutcomeUnknown) {
				rt.logger.Warn("claim outcome unknown; backing off before next poll (execution may have been assigned)", "error", err)
				if sleepErr := rt.sleep(ctx, pollSleep(0, rt.config.ClaimPollSeconds)); sleepErr != nil {
					return nil
				}
				continue
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
			rt.logger.Warn("claim failed; backing off", "error", err)
			if sleepErr := rt.sleep(ctx, pollSleep(0, rt.config.ClaimPollSeconds)); sleepErr != nil {
				return nil
			}
			continue
		}
		if claim == nil || claim.Empty {
			pollAfter := 0
			if claim != nil {
				pollAfter = claim.PollAfterSeconds
			}
			if ctx.Err() != nil {
				return nil
			}
			if sleepErr := rt.sleep(ctx, pollSleep(pollAfter, rt.config.ClaimPollSeconds)); sleepErr != nil {
				return nil
			}
			continue
		}
		if _, _, runErr := rt.runOnce(ctx, claim); runErr != nil {
			rt.logger.Warn("execution round finished with error", "execution_id", claim.ExecutionID, "error", runErr)
		}
	}
}

func resultsRoot(dataDir string) string {
	return filepath.Join(dataDir, "results")
}

func buildRuntime(config Config, workerID string, hubClient hubExecutionClient, stateManager *execstate.Manager, logger *slog.Logger) (*workerRuntime, error) {
	return buildRuntimeWithRunner(config, workerID, hubClient, stateManager, logger, nil)
}

// buildRuntimeWithRunner 允许在构造阶段注入 Runner：注入非空时跳过 OpenCode 可执行文件解析，
// 让不依赖真实 CLI 的测试不必创建真实 Runner；生产路径固定传 nil，默认行为不变。
func buildRuntimeWithRunner(config Config, workerID string, hubClient hubExecutionClient, stateManager *execstate.Manager, logger *slog.Logger, injected runnerController) (*workerRuntime, error) {
	gitTimeout := time.Duration(config.GitTimeoutSeconds) * time.Second
	gitValidator, err := verify.NewGitValidator(config.GitPath, gitTimeout)
	if err != nil {
		return nil, fmt.Errorf("resolve git validator: %w", err)
	}
	gitRunner, err := results.NewGitRunner(gitValidator.Path(), gitTimeout)
	if err != nil {
		return nil, fmt.Errorf("create git runner: %w", err)
	}
	store, err := results.Open(results.StoreConfig{Root: resultsRoot(config.DataDir)})
	if err != nil {
		return nil, fmt.Errorf("open result store: %w", err)
	}
	collector, err := results.NewCollector(results.CollectorConfig{
		Store:   store,
		Git:     gitRunner,
		DataDir: config.DataDir,
	})
	if err != nil {
		store.Close()
		return nil, fmt.Errorf("create collector: %w", err)
	}
	uploader, err := results.NewUploader(results.UploaderConfig{
		Store:    store,
		Reporter: hubClient.(results.Reporter),
	})
	if err != nil {
		store.Close()
		return nil, fmt.Errorf("create uploader: %w", err)
	}
	runner := injected
	if runner == nil {
		realRunner, runnerErr := opencode.NewRunner(opencode.Config{
			OpenCodePath:    config.OpenCodePath,
			GitValidator:    gitValidator,
			AllowedRoots:    config.AllowedRoots,
			DefaultModel:    config.DefaultModel,
			Timeout:         time.Duration(config.RunTimeoutSeconds) * time.Second,
			ExpectedVersion: config.ExpectedOpenCodeVersion,
		})
		if runnerErr != nil {
			store.Close()
			return nil, fmt.Errorf("create opencode runner: %w", runnerErr)
		}
		runner = realRunner
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &workerRuntime{
		config:    config,
		hub:       hubClient,
		runner:    runner,
		collector: collector,
		uploader:  uploader,
		store:     store,
		state:     stateManager,
		workerID:  workerID,
		logger:    logger,
		now:       time.Now,
		sleep:     sleepWithContext,
	}, nil
}

var (
	_ executionStateStore = (*execstate.Manager)(nil)
	_ hubExecutionClient  = (*client.Client)(nil)
	_ results.Reporter    = (*client.Client)(nil)
	_ runnerController    = (*opencode.Runner)(nil)
	_                     = security.Redact
)
