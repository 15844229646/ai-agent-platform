package opencode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/proc"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/verify"
)

const (
	defaultRunTimeout   = 30 * time.Minute
	defaultExitWait     = 15 * time.Second
	defaultEventBuffer  = 256
	defaultVersionProbe = 10 * time.Second
)

var (
	// ErrExecutionActive 表示 Worker 已有活动 Execution。
	ErrExecutionActive = errors.New("worker already has an active runtime execution")
	// ErrRunNotFound 表示 execution 没有对应的 Runner 记录。
	ErrRunNotFound = errors.New("runtime execution not found")
	// ErrInvalidRequest 表示 Run 请求字段不合法。
	ErrInvalidRequest = errors.New("invalid runtime request")
	// ErrOpenCodeUnavailable 表示 OpenCode 可执行文件无法使用。
	ErrOpenCodeUnavailable = errors.New("opencode executable is unavailable")
	// ErrVersionMismatch 表示实际 OpenCode 版本与期望不符。
	ErrVersionMismatch = errors.New("opencode version does not match expected version")
	// ErrQuarantined 表示上一轮进程退出未确认，Runner 拒绝启动新执行。
	ErrQuarantined = errors.New("runner quarantined: previous process exit not confirmed")
)

// Config 是 Runner 配置。
type Config struct {
	OpenCodePath    string
	GitValidator    *verify.GitValidator
	AllowedRoots    []string
	DefaultModel    string
	Timeout         time.Duration
	MaxLineBytes    int
	MaxOutputBytes  int
	MaxPayloadBytes int
	EventBuffer     int
	ExitWait        time.Duration
	ExpectedVersion string
	Env             []string
}

// Runner 管理单 Worker 的 OpenCode 执行。
type Runner struct {
	config       Config
	openCodePath string

	mu          sync.Mutex
	activeID    string
	quarantined bool
	runs        map[string]*runState
	version     string

	versionMu sync.Mutex

	// startProcessHook 仅包内测试注入：替换真实进程启动；生产为 nil。
	startProcessHook func(run *runState, request Request, projectRoot, version string) error
	// startProbeHook 仅包内测试注入：替换版本探测进程启动；生产为 nil。
	startProbeHook func() (managedProcess, *os.File, *os.File, error)
}

// managedProcess 是 Runner 需要的最小进程能力（内部接口，测试可注入 fake）。
type managedProcess interface {
	Wait(ctx context.Context) (proc.Result, error)
	Cancel() error
	Close() error
	WaitDone() <-chan struct{}
}

type runState struct {
	executionID string
	taskID      string
	ctx         context.Context
	cancel      context.CancelFunc

	process managedProcess
	events  chan Event
	emitter *emitter
	done    chan struct{}

	stdoutReader    *os.File
	stderrReader    *os.File
	readers         sync.WaitGroup
	stats           ParserStats
	outputLimit     bool
	closeEventsOnce sync.Once

	mu           sync.Mutex
	state        State
	cancelReason string
	result       Result
}

// NewRunner 创建 Runner；OpenCode 路径与 Git 验证器必须有效。
func NewRunner(config Config) (*Runner, error) {
	if config.GitValidator == nil {
		return nil, errors.New("git validator is required")
	}
	if len(config.AllowedRoots) == 0 {
		return nil, errors.New("allowed roots must not be empty")
	}
	resolvedPath, err := resolveOpenCodePath(config.OpenCodePath)
	if err != nil {
		return nil, err
	}
	if config.Timeout <= 0 {
		config.Timeout = defaultRunTimeout
	}
	if config.MaxLineBytes <= 0 {
		config.MaxLineBytes = defaultMaxLineBytes
	}
	if config.MaxOutputBytes <= 0 {
		config.MaxOutputBytes = defaultMaxOutputBytes
	}
	if config.MaxPayloadBytes <= 0 {
		config.MaxPayloadBytes = defaultMaxPayloadBytes
	}
	if config.EventBuffer <= 0 {
		config.EventBuffer = defaultEventBuffer
	}
	if config.ExitWait <= 0 {
		config.ExitWait = defaultExitWait
	}
	return &Runner{
		config:       config,
		openCodePath: resolvedPath,
		runs:         make(map[string]*runState),
	}, nil
}

// Version 返回已探测到的 OpenCode 版本；未探测为空。
func (runner *Runner) Version() string {
	runner.versionMu.Lock()
	defer runner.versionMu.Unlock()
	return runner.version
}

// Run 启动一次受管 OpenCode 执行并返回事件流。
//
// 调用方必须持续读取事件通道；通道满时 Runner 会施加背压，直到消费或 ctx 取消。
func (runner *Runner) Run(ctx context.Context, request Request) (<-chan Event, error) {
	// 绝对截止在入口一次性固定：准备阶段（路径/Git/版本探测）与执行共用同一预算，
	// 准备耗时不再被双算；Deadline 非零时 Timeout 仅为兼容回退，不得叠加延长。
	var runCtx context.Context
	var cancelRun context.CancelFunc
	if !request.Deadline.IsZero() {
		runCtx, cancelRun = context.WithDeadline(ctx, request.Deadline)
	} else {
		timeout := request.Timeout
		if timeout <= 0 {
			timeout = runner.config.Timeout
		}
		runCtx, cancelRun = context.WithTimeout(ctx, timeout)
	}
	if err := runCtx.Err(); err != nil {
		cancelRun()
		return nil, fmt.Errorf("execution deadline already reached before start: %w", err)
	}
	if err := validateRequest(&request, runner.config.DefaultModel); err != nil {
		cancelRun()
		return nil, err
	}
	projectPath, err := verify.ValidateProjectRoot(request.ProjectRoot, runner.config.AllowedRoots)
	if err != nil {
		cancelRun()
		return nil, err
	}
	if _, err := runner.config.GitValidator.ValidateWorkspace(runCtx, projectPath.Root); err != nil {
		cancelRun()
		return nil, err
	}
	if err := projectPath.Revalidate(); err != nil {
		cancelRun()
		return nil, err
	}
	if err := runCtx.Err(); err != nil {
		cancelRun()
		return nil, fmt.Errorf("execution deadline reached during preparation: %w", err)
	}
	version, err := runner.ensureVersion(runCtx)
	if err != nil {
		cancelRun()
		return nil, err
	}
	if runner.config.ExpectedVersion != "" && version != strings.TrimSpace(runner.config.ExpectedVersion) {
		cancelRun()
		return nil, fmt.Errorf("%w: got %s, want %s",
			ErrVersionMismatch, version, runner.config.ExpectedVersion)
	}
	run := &runState{
		executionID: request.ExecutionID,
		taskID:      request.TaskID,
		ctx:         runCtx,
		cancel:      cancelRun,
		done:        make(chan struct{}),
		state:       StateStarting,
	}
	run.events = make(chan Event, runner.config.EventBuffer)
	run.closeEventsOnce = sync.Once{}
	run.emitter = &emitter{
		ctx:         runCtx,
		events:      run.events,
		executionID: request.ExecutionID,
		taskID:      request.TaskID,
		maxPayload:  runner.config.MaxPayloadBytes,
	}

	runner.mu.Lock()
	if runner.quarantined {
		runner.mu.Unlock()
		cancelRun()
		return nil, ErrQuarantined
	}
	if runner.activeID != "" {
		runner.mu.Unlock()
		cancelRun()
		return nil, fmt.Errorf("%w: %s", ErrExecutionActive, runner.activeID)
	}
	runner.activeID = request.ExecutionID
	runner.runs[request.ExecutionID] = run
	runner.mu.Unlock()

	if err := runner.startProcess(run, request, projectPath.Root, version); err != nil {
		runner.mu.Lock()
		runner.activeID = ""
		delete(runner.runs, request.ExecutionID)
		runner.mu.Unlock()
		run.mu.Lock()
		_ = run.setStateLocked(StateFailed)
		run.result = Result{ExecutionID: request.ExecutionID, TaskID: request.TaskID,
			State: StateFailed, ErrorCode: "start_failed", ErrorMessage: security.Redact(err.Error())}
		run.mu.Unlock()
		close(run.done)
		cancelRun()
		return nil, err
	}
	go runner.coordinate(run, version)
	return run.events, nil
}

// Wait 等待指定 Execution 完成；ctx 只控制等待，不会取消执行。
func (runner *Runner) Wait(ctx context.Context, executionID string) (Result, error) {
	runner.mu.Lock()
	run := runner.runs[executionID]
	runner.mu.Unlock()
	if run == nil {
		return Result{}, ErrRunNotFound
	}
	select {
	case <-run.done:
		run.mu.Lock()
		defer run.mu.Unlock()
		return run.result, nil
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

// Cancel 终止指定 Execution；重复调用幂等，未知 ID 也返回 nil。
func (runner *Runner) Cancel(executionID string) error {
	runner.mu.Lock()
	run := runner.runs[executionID]
	runner.mu.Unlock()
	if run == nil {
		return nil
	}
	if !run.requestCancel("cancelled") {
		return nil
	}
	run.mu.Lock()
	process := run.process
	run.mu.Unlock()
	if process == nil {
		return nil
	}
	return process.Cancel()
}

// GetState 返回指定 Execution 的当前状态。
func (runner *Runner) GetState(executionID string) State {
	runner.mu.Lock()
	run := runner.runs[executionID]
	runner.mu.Unlock()
	if run == nil {
		return ""
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.state
}

func validateRequest(request *Request, defaultModel string) error {
	for label, value := range map[string]string{
		"execution_id": request.ExecutionID,
		"task_id":      request.TaskID,
	} {
		parsed, err := uuid.Parse(strings.TrimSpace(value))
		if err != nil || parsed.Version() != 7 {
			return fmt.Errorf("%w: %s must be UUIDv7", ErrInvalidRequest, label)
		}
	}
	request.ExecutionID = strings.ToLower(strings.TrimSpace(request.ExecutionID))
	request.TaskID = strings.ToLower(strings.TrimSpace(request.TaskID))
	request.ProjectRoot = strings.TrimSpace(request.ProjectRoot)
	if request.ProjectRoot == "" {
		return fmt.Errorf("%w: project_root must not be empty", ErrInvalidRequest)
	}
	request.Prompt = strings.TrimSpace(request.Prompt)
	if request.Prompt == "" {
		return fmt.Errorf("%w: prompt must not be empty", ErrInvalidRequest)
	}
	if strings.TrimSpace(request.Model) == "" {
		request.Model = defaultModel
	}
	if strings.TrimSpace(request.Model) == "" {
		return fmt.Errorf("%w: model must not be empty", ErrInvalidRequest)
	}
	return nil
}

func (runner *Runner) startProcess(
	run *runState, request Request, projectRoot, version string,
) error {
	if runner.startProcessHook != nil {
		return runner.startProcessHook(run, request, projectRoot, version)
	}
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create stdout pipe: %w", err)
	}
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		stdoutReader.Close()
		stdoutWriter.Close()
		return fmt.Errorf("create stderr pipe: %w", err)
	}
	args := []string{"run", request.Prompt, "--format", "json", "--model", request.Model}
	if strings.TrimSpace(request.SessionID) != "" {
		args = append(args, "--session", strings.TrimSpace(request.SessionID))
	}
	env := append(os.Environ(), runner.config.Env...)
	process, err := proc.Start(proc.Command{
		Path:   runner.openCodePath,
		Args:   args,
		Dir:    projectRoot,
		Env:    env,
		Stdin:  strings.NewReader(""),
		Stdout: stdoutWriter,
		Stderr: stderrWriter,
	})
	stdoutWriter.Close()
	stderrWriter.Close()
	if err != nil {
		stdoutReader.Close()
		stderrReader.Close()
		return err
	}
	run.mu.Lock()
	run.process = process
	if err := run.setStateLocked(StateRunning); err != nil {
		run.mu.Unlock()
		_ = process.Cancel()
		_, _ = process.Wait(context.Background())
		process.Close()
		return err
	}
	run.stdoutReader = stdoutReader
	run.stderrReader = stderrReader
	run.result = Result{
		ExecutionID:     request.ExecutionID,
		TaskID:          request.TaskID,
		OpenCodeVersion: version,
		StartedAt:       time.Now().UTC(),
	}
	run.mu.Unlock()

	parser := NewParser(runner.config.MaxLineBytes, runner.config.MaxPayloadBytes, runner.config.MaxOutputBytes)
	run.readers.Add(2)
	go runner.consumeParse(run, parser, stdoutReader, true)
	go runner.consumeParse(run, parser, stderrReader, false)
	return nil
}

func (runner *Runner) consumeParse(run *runState, parser *Parser, source io.Reader, stdout bool) {
	defer run.readers.Done()
	if closer, ok := source.(io.Closer); ok {
		defer closer.Close()
	}
	var stats ParserStats
	var err error
	if stdout {
		stats, err = parser.Parse(run.ctx, source, run.emitter.emit)
	} else {
		stats, err = parser.ParseStderr(run.ctx, source, run.emitter.emit)
	}
	run.mu.Lock()
	run.stats.merge(stats)
	if errors.Is(err, ErrOutputLimit) {
		run.outputLimit = true
	}
	run.mu.Unlock()
	if errors.Is(err, ErrOutputLimit) {
		if run.requestCancel("output_limit") {
			run.mu.Lock()
			process := run.process
			run.mu.Unlock()
			if process != nil {
				_ = process.Cancel()
			}
		}
	}
}

func (runner *Runner) coordinate(run *runState, version string) {
	waitDone := make(chan struct{})
	var processResult proc.Result
	var waitErr error
	go func() {
		processResult, waitErr = run.process.Wait(context.Background())
		close(waitDone)
	}()

	select {
	case <-waitDone:
		// 自然退出；若 ctx 已同时取消，按取消原因优先。
		if run.ctx.Err() != nil {
			reason := "cancelled"
			if errors.Is(run.ctx.Err(), context.DeadlineExceeded) {
				reason = "timeout"
			}
			_ = run.requestCancel(reason)
		}
	case <-run.ctx.Done():
		reason := "cancelled"
		if errors.Is(run.ctx.Err(), context.DeadlineExceeded) {
			reason = "timeout"
		}
		if run.requestCancel(reason) {
			_ = run.process.Cancel()
		}
		exited := false
		select {
		case <-waitDone:
			exited = true
		case <-time.After(runner.config.ExitWait):
			_ = run.process.Close()
			waitErr = proc.ErrWaitTimeout
			// Close 触发 KILL_ON_JOB_CLOSE 后仍须确认主进程 Wait 完成；
			// 超时未确认 -> quarantined，绝不提前释放 activeID。
			select {
			case <-waitDone:
				exited = true
			case <-time.After(runner.config.ExitWait):
				run.mu.Lock()
				run.cancelReason = "quarantined"
				run.mu.Unlock()
				runner.quarantineRun(run, waitErr, version)
				return
			}
		}
		_ = exited
	}

	// 先让读取协程自然排空；若子进程继承管道导致不结束，关闭读端。
	run.mu.Lock()
	stdoutReader := run.stdoutReader
	stderrReader := run.stderrReader
	run.mu.Unlock()
	readersDone := make(chan struct{})
	go func() {
		run.readers.Wait()
		close(readersDone)
	}()
	select {
	case <-readersDone:
	case <-time.After(2 * time.Second):
		if stdoutReader != nil {
			stdoutReader.Close()
		}
		if stderrReader != nil {
			stderrReader.Close()
		}
		// 调用方不消费事件时，取消 ctx 让 emitter 退出。
		run.cancel()
		<-readersDone
	}
	run.cancel()

	_ = run.process.Close()
	run.closeEventsOnce.Do(func() { close(run.events) })

	run.mu.Lock()
	cancelReason := run.cancelReason
	outputLimit := run.outputLimit
	stats := run.stats
	startedAt := run.result.StartedAt
	run.mu.Unlock()

	final := buildResult(run, processResult, waitErr, cancelReason, outputLimit, stats, version, startedAt)
	run.mu.Lock()
	run.result = final
	_ = run.setStateLocked(final.State)
	close(run.done)
	run.mu.Unlock()

	runner.mu.Lock()
	if runner.activeID == run.executionID {
		runner.activeID = ""
	}
	runner.mu.Unlock()
}

// quarantineRun 在进程退出无法确认时终结该轮为 quarantined 并锁定 Runner，
// 保留 activeID 直至人工/重启处理，绝不启动第二个 execution。
//
// 资源关闭顺序（强约束）：先标记隔离并阻止新事件生产（取消 run ctx + 关闭读端），
// 再等待所有 reader 协程退出，最后由本函数这一唯一关闭责任方关闭 events。
// 等待设上限：若 reader 无法退出则不强关 events（避免 send on closed channel panic），
// 并在错误信息中明示残留；Collector 侧由 Worker 的 quarantine 终局隔离，不误报已回收。
// 主进程 Wait goroutine 是隔离期遗留资源：进程管理器的 Close 触发 KILL_ON_JOB_CLOSE，
// 真正退出由 Job Object 与 Worker 进程退出兜底，本处仅登记等待，不假装回收。
func (runner *Runner) quarantineRun(run *runState, waitErr error, version string) {
	run.mu.Lock()
	cancelReason := "quarantined"
	run.cancelReason = cancelReason
	if run.state == StateRunning || run.state == StateStarting {
		_ = run.setStateLocked(StateCancelling)
	}
	run.mu.Unlock()

	// 1) 阻止新的事件生产：取消上下文使 emitter.emit 在发送前走 ctx.Done 分支；
	//    关闭读端使 parser 的 Read 尽快返回，reader 协程随之退出。
	run.cancel()
	_ = run.process.Close()
	run.mu.Lock()
	stdoutReader := run.stdoutReader
	stderrReader := run.stderrReader
	run.mu.Unlock()
	if stdoutReader != nil {
		_ = stdoutReader.Close()
	}
	if stderrReader != nil {
		_ = stderrReader.Close()
	}

	// 2) 等待全部事件生产者退出（有上限），3) 唯一责任方关闭 events（exactly-once）。
	readersExited := true
	readersDone := make(chan struct{})
	go func() {
		run.readers.Wait()
		close(readersDone)
	}()
	select {
	case <-readersDone:
	case <-time.After(2 * time.Second):
		readersExited = false
	}
	if readersExited {
		// 所有发送者已退出，关闭安全且由本函数负责。
		run.closeEventsOnce.Do(func() { close(run.events) })
	}

	// 4) 隔离期遗留 VM 协程登记：不阻塞、不假装回收；WaitDone 迟到关闭时自然结束。
	waitDoneChannel := run.process.WaitDone()
	go func() {
		if waitDoneChannel != nil {
			<-waitDoneChannel
		}
	}()

	run.mu.Lock()
	final := Result{
		ExecutionID: run.executionID, TaskID: run.taskID,
		OpenCodeVersion: version, StartedAt: run.result.StartedAt, EndedAt: time.Now().UTC(),
		State: StateQuarantined, Outcome: OutcomeProcessError,
		ErrorCode: "quarantined", ErrorMessage: security.Redact(waitErrText(waitErr)),
	}
	if !readersExited {
		final.ErrorMessage = security.Redact(final.ErrorMessage + "; quarantine readers did not exit within bound; events channel intentionally left open")
	}
	run.result = final
	_ = run.setStateLocked(StateQuarantined)
	close(run.done)
	run.mu.Unlock()
	runner.mu.Lock()
	runner.quarantined = true
	// 保留 activeID：旧进程可能仍在，禁止新执行与之并存。
	runner.mu.Unlock()
}

func buildResult(
	run *runState, processResult proc.Result, waitErr error,
	cancelReason string, outputLimit bool, stats ParserStats,
	version string, startedAt time.Time,
) Result {
	result := Result{
		ExecutionID:      run.executionID,
		TaskID:           run.taskID,
		SessionID:        stats.SessionID,
		ProcessExitCode:  processResult.ExitCode,
		ToolFailures:     stats.ToolFailures,
		PermissionDenied: stats.PermissionDenied,
		RuntimeErrors:    stats.RuntimeErrors,
		ParseErrors:      stats.ParseErrors,
		OutputLimit:      outputLimit,
		OpenCodeVersion:  version,
		StartedAt:        startedAt,
		EndedAt:          time.Now().UTC(),
	}
	switch cancelReason {
	case "timeout":
		result.State = StateTimedOut
		result.Outcome = OutcomeTimedOut
		result.ErrorCode = "timeout"
		return result
	case "cancelled":
		result.State = StateCancelled
		result.Outcome = OutcomeCancelled
		result.ErrorCode = "cancelled"
		return result
	}
	if outputLimit {
		result.State = StateFailed
		result.Outcome = OutcomeOutputLimit
		result.ErrorCode = "output_limit"
		return result
	}
	if waitErr != nil || processResult.Cancelled {
		result.State = StateFailed
		result.Outcome = OutcomeProcessError
		result.ErrorCode = "process_error"
		result.ErrorMessage = security.Redact(waitErrText(waitErr))
		return result
	}
	if processResult.ExitCode != 0 {
		result.State = StateFailed
		result.Outcome = OutcomeProcessError
		result.ErrorCode = "process_exit"
		result.ErrorMessage = fmt.Sprintf("opencode exited with code %d", processResult.ExitCode)
		return result
	}
	result.State = StateSucceeded
	switch {
	case stats.PermissionDenied > 0:
		result.Outcome = OutcomePermissionDenied
	case stats.ToolFailures > 0:
		result.Outcome = OutcomeToolFailed
	case stats.RuntimeErrors > 0:
		result.Outcome = OutcomeRuntimeError
	default:
		result.Outcome = OutcomeCompleted
	}
	return result
}

func waitErrText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (run *runState) setStateLocked(next State) error {
	if err := ValidateTransition(run.state, next); err != nil {
		return err
	}
	run.state = next
	return nil
}

func (run *runState) setState(next State) error {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.setStateLocked(next)
}

func (run *runState) requestCancel(reason string) bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.state != StateRunning && run.state != StateStarting {
		return false
	}
	if err := run.setStateLocked(StateCancelling); err != nil {
		return false
	}
	run.cancelReason = reason
	run.cancel()
	return true
}

func (runner *Runner) ensureVersion(ctx context.Context) (string, error) {
	runner.versionMu.Lock()
	defer runner.versionMu.Unlock()
	if runner.version != "" {
		return runner.version, nil
	}
	version, err := runner.probeVersion(ctx)
	if err != nil {
		return "", err
	}
	runner.version = version
	return version, nil
}

// probeVersionBounded 是版本探测的受管理生命周期：读 goroutine 与 Wait goroutine
// 并发运行，probeCtx 到期时先 Cancel 进程、关闭读端打断 Read，再有界等待两者退出；
// 不在不可取消的 io.ReadAll 上无限阻塞，也不遗留无人管理的 goroutine。
// 若进程在界内仍未退出，只登记 WaitDone 隔离等待并返回错误，不假装已回收（Close 触发 KILL_ON_JOB_CLOSE 兜底）。
func (runner *Runner) probeVersion(ctx context.Context) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, defaultVersionProbe)
	defer cancel()
	reader, writer, err := os.Pipe()
	if err != nil {
		return "", fmt.Errorf("%w: create version pipe: %v", ErrOpenCodeUnavailable, err)
	}
	var process managedProcess
	if runner.startProbeHook != nil {
		hookProcess, hookReader, hookWriter, hookErr := runner.startProbeHook()
		if hookErr != nil {
			writer.Close()
			reader.Close()
			return "", fmt.Errorf("%w: start version probe: %v", ErrOpenCodeUnavailable, hookErr)
		}
		process = hookProcess
		if hookReader != nil {
			reader = hookReader
		}
		if hookWriter != nil {
			hookWriter.Close()
		}
		writer.Close()
	} else {
		realProcess, startErr := proc.Start(proc.Command{
			Path:   runner.openCodePath,
			Args:   []string{"--version"},
			Dir:    os.TempDir(),
			Env:    append(os.Environ(), runner.config.Env...),
			Stdout: writer,
			Stderr: writer,
		})
		writer.Close()
		if startErr != nil {
			reader.Close()
			return "", fmt.Errorf("%w: start version probe: %v", ErrOpenCodeUnavailable, startErr)
		}
		process = realProcess
	}

	type readOutcome struct {
		output []byte
		err    error
	}
	readDone := make(chan readOutcome, 1)
	go func() {
		outputBytes, readErr := io.ReadAll(io.LimitReader(reader, 4096))
		readDone <- readOutcome{output: outputBytes, err: readErr}
	}()
	type waitOutcome struct {
		result proc.Result
		err    error
	}
	waitDone := make(chan waitOutcome, 1)
	go func() {
		resultValue, waitErr := process.Wait(context.Background())
		waitDone <- waitOutcome{result: resultValue, err: waitErr}
	}()

	var output []byte
	var readErr error
	var result proc.Result
	var waitErr error
	select {
	case readResult := <-readDone:
		output = readResult.output
		readErr = readResult.err
	case <-probeCtx.Done():
		_ = process.Cancel()
		_ = reader.Close()
		select {
		case readResult := <-readDone:
			output = readResult.output
			readErr = readResult.err
			if readErr == nil {
				readErr = probeCtx.Err()
			}
		case <-time.After(2 * time.Second):
			// 读端已被关闭仍无法返回：不无限等，返回错误；读 goroutine 为隔离遗留（见上方说明）。
			_ = process.Close()
			return "", fmt.Errorf("%w: version probe read exceeded deadline bound", ErrOpenCodeUnavailable)
		}
	}
	// 等待进程退出（有界）：ctx 已到期则先请求终止。
	if probeCtx.Err() != nil {
		_ = process.Cancel()
	}
	exitConfirmed := true
	select {
	case waitResult := <-waitDone:
		result = waitResult.result
		waitErr = waitResult.err
	case <-time.After(2 * time.Second):
		exitConfirmed = false
		_ = process.Cancel()
		select {
		case waitResult := <-waitDone:
			result = waitResult.result
			waitErr = waitResult.err
			exitConfirmed = true
		case <-time.After(ExitConfirmBound):
			// 隔离：进程可能仍在存活，Close 触发 KILL_ON_JOB_CLOSE 由系统兜底；登记迟到等待后退出。
			_ = process.Close()
			waitChan := process.WaitDone()
			go func() {
				if waitChan != nil {
					<-waitChan
				}
			}()
			return "", fmt.Errorf("%w: version probe process exit not confirmed within bound; isolated", ErrOpenCodeUnavailable)
		}
	}
	_ = reader.Close()
	_ = process.Close()
	if !exitConfirmed {
		return "", fmt.Errorf("%w: version probe failed", ErrOpenCodeUnavailable)
	}
	if readErr != nil || waitErr != nil || result.ExitCode != 0 {
		return "", fmt.Errorf("%w: version probe failed", ErrOpenCodeUnavailable)
	}
	version := firstNonEmptyLine(string(output))
	if version == "" {
		return "", fmt.Errorf("%w: version output is empty", ErrOpenCodeUnavailable)
	}
	return version, nil
}

// ExitConfirmBound 是版本探测/隔离路径确认进程退出的上限（与 Reader 等待上限同级）。
const ExitConfirmBound = 2 * time.Second

func resolveOpenCodePath(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		trimmed = "opencode"
	}
	var resolved string
	if filepath.IsAbs(trimmed) {
		info, err := os.Stat(trimmed)
		if err != nil || info.IsDir() {
			return "", fmt.Errorf("%w: %s", ErrOpenCodeUnavailable, trimmed)
		}
		resolved = trimmed
	} else {
		found, err := exec.LookPath(trimmed)
		if err != nil {
			return "", fmt.Errorf("%w: %s", ErrOpenCodeUnavailable, trimmed)
		}
		resolved = found
	}
	if filepath.Ext(resolved) != "" {
		extension := strings.ToLower(filepath.Ext(resolved))
		if extension == ".bat" || extension == ".cmd" || extension == ".ps1" {
			return "", fmt.Errorf("%w: script launchers are not accepted", ErrOpenCodeUnavailable)
		}
	}
	return resolved, nil
}

func firstNonEmptyLine(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

type emitter struct {
	ctx         context.Context
	events      chan Event
	executionID string
	taskID      string
	maxPayload  int

	mu        sync.Mutex
	sequence  int64
	sessionID string
}

func (emitter *emitter) emit(parsed ParsedEvent) error {
	emitter.mu.Lock()
	defer emitter.mu.Unlock()
	emitter.sequence++
	payload := parsed.Payload
	if len(payload) > emitter.maxPayload {
		payload = mustJSON(map[string]any{"truncated": true, "bytes": len(payload)})
	}
	raw := parsed.Raw
	if len(raw) > emitter.maxPayload {
		raw = append([]byte(nil), raw[:emitter.maxPayload]...)
	}
	if parsed.SessionID != "" {
		emitter.sessionID = parsed.SessionID
	}
	timestamp := parsed.Timestamp
	if timestamp.IsZero() {
		timestamp = time.Now().UTC()
	}
	event := Event{
		EventID:     fmt.Sprintf("%s-%d", emitter.executionID, emitter.sequence),
		ExecutionID: emitter.executionID,
		TaskID:      emitter.taskID,
		Sequence:    emitter.sequence,
		Type:        parsed.Type,
		Timestamp:   timestamp,
		SessionID:   emitter.sessionID,
		RawType:     parsed.RawType,
		Payload:     payload,
		RawPayload:  raw,
	}
	select {
	case emitter.events <- event:
		return nil
	case <-emitter.ctx.Done():
		return emitter.ctx.Err()
	}
}
