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
	// ErrQuarantined 表示上一轮资源退出未确认（进程退出无法确认，或 Reader 退出无法确认），Runner 拒绝启动新执行。
	ErrQuarantined = errors.New("runner quarantined: previous execution resource exit not confirmed")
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
	// startProbeHook 仅包内测试注入：替换版本探测进程启动，返回受管进程与读取端；生产为 nil。
	startProbeHook func() (managedProcess, io.ReadCloser, error)
	// startBoundaryHook 仅包内测试注入：版本探测成功后、执行启动边界检查前的同步点；生产为 nil。
	startBoundaryHook func()
	// beforeProcessStartHook 仅包内测试注入：管道与参数就绪、proc.Start 之前的同步点；生产为 nil。
	beforeProcessStartHook func(pipes processPipes)
	// procStartHook 仅包内测试注入：替换该次 proc.Start 调用，用于断言进程未被拉起；生产为 nil。
	procStartHook func(proc.Command) (*proc.Process, error)

	// probeLeftovers 登记版本探测到期后未在界限内退出的 Read/Wait 协程：
	// 只登记与观察，任务迟到完成时自减，绝不当作已回收。
	probeLeftoversMu sync.Mutex
	probeLeftovers   int
}

// processPipes 是 proc.Start 之前已建好的四端管道；仅测试用于核对失败路径是否全部关闭。
type processPipes struct {
	stdoutReader *os.File
	stdoutWriter *os.File
	stderrReader *os.File
	stderrWriter *os.File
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
	// deadline 是不可延长的绝对截止（request.Deadline 或入口固定的 Timeout），
	// 取消原因优先按它判定：已越过它的取消一律是 timeout，与谁先调用取消无关。
	deadline time.Time

	process managedProcess
	events  chan Event
	emitter *emitter
	done    chan struct{}

	stdoutReader    io.ReadCloser
	stderrReader    io.ReadCloser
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
	absoluteDeadline := request.Deadline
	if absoluteDeadline.IsZero() {
		timeout := request.Timeout
		if timeout <= 0 {
			timeout = runner.config.Timeout
		}
		absoluteDeadline = time.Now().Add(timeout)
	}
	runCtx, cancelRun := context.WithDeadline(ctx, absoluteDeadline)
	if err := deadlineReached(runCtx); err != nil {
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
	if err := deadlineReached(runCtx); err != nil {
		cancelRun()
		return nil, fmt.Errorf("execution deadline reached during preparation: %w", err)
	}
	version, err := runner.ensureVersion(runCtx)
	if err != nil {
		cancelRun()
		return nil, err
	}
	// 版本探测可能耗尽全部预算：探测一返回就复查截止，不把已过期的预算带进执行阶段。
	if err := deadlineReached(runCtx); err != nil {
		cancelRun()
		return nil, fmt.Errorf("execution deadline reached after version probe: %w", err)
	}
	if runner.config.ExpectedVersion != "" && version != strings.TrimSpace(runner.config.ExpectedVersion) {
		cancelRun()
		return nil, fmt.Errorf("%w: got %s, want %s",
			ErrVersionMismatch, version, runner.config.ExpectedVersion)
	}
	if runner.startBoundaryHook != nil {
		runner.startBoundaryHook()
	}
	// 启动边界：注册 activeID 与启动真实进程前的最后一道截止检查，
	// 不通过就不得占用 activeID/runs，也不得启动 OpenCode。
	if err := deadlineReached(runCtx); err != nil {
		cancelRun()
		return nil, fmt.Errorf("execution deadline reached before execution start: %w", err)
	}
	run := &runState{
		executionID: request.ExecutionID,
		taskID:      request.TaskID,
		ctx:         runCtx,
		deadline:    absoluteDeadline,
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
	// 锁内再确认一次：登记 activeID 与启动进程之间不允许越过过期截止。
	if err := deadlineReached(runCtx); err != nil {
		runner.mu.Unlock()
		cancelRun()
		return nil, fmt.Errorf("execution deadline reached before registering execution: %w", err)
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
	// 最后一道守卫：进程启动前截止已到，直接失败，不创建管道、不拉起 OpenCode。
	if err := deadlineReached(run.ctx); err != nil {
		return fmt.Errorf("execution deadline reached before process start: %w", err)
	}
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
	command := proc.Command{
		Path:   runner.openCodePath,
		Args:   args,
		Dir:    projectRoot,
		Env:    env,
		Stdin:  strings.NewReader(""),
		Stdout: stdoutWriter,
		Stderr: stderrWriter,
	}
	if runner.beforeProcessStartHook != nil {
		runner.beforeProcessStartHook(processPipes{
			stdoutReader: stdoutReader,
			stdoutWriter: stdoutWriter,
			stderrReader: stderrReader,
			stderrWriter: stderrWriter,
		})
	}
	// 管道创建与参数组装同样消耗预算：proc.Start 之前最后确认一次，
	// 过期就关闭全部端点，绝不拉起进程。
	if err := deadlineReached(run.ctx); err != nil {
		stdoutReader.Close()
		stderrReader.Close()
		stdoutWriter.Close()
		stderrWriter.Close()
		return fmt.Errorf("execution deadline reached before process launch: %w", err)
	}
	var process *proc.Process
	var startErr error
	if runner.procStartHook != nil {
		process, startErr = runner.procStartHook(command)
	} else {
		process, startErr = proc.Start(command)
	}
	stdoutWriter.Close()
	stderrWriter.Close()
	if startErr != nil {
		stdoutReader.Close()
		stderrReader.Close()
		return startErr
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
				runner.quarantineRun(run, waitErr, version, quarantineProcessExit, nil)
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
		// 自然排空超时：先记录 reader_stalled 标记再干预。已有 timeout/cancelled
		// 不覆盖（cancelReasonAt 在 deadline 已过时提升为 timeout），R2 内退出走
		// Failed(reader_stalled) 而非误报 Succeeded。
		run.mu.Lock()
		if run.cancelReason == "" {
			run.cancelReason = run.cancelReasonAt("reader_stalled", time.Now().UTC())
		}
		run.mu.Unlock()
		if stdoutReader != nil {
			_ = stdoutReader.Close()
		}
		if stderrReader != nil {
			_ = stderrReader.Close()
		}
		// 调用方不消费事件时，取消 ctx 让 emitter 退出。
		run.cancel()
		select {
		case <-readersDone:
		case <-time.After(2 * time.Second):
			// 干预后仍无 Reader 退出确认：事件生产者不可确认退出，
			// 转隔离终局而非无界等待；复用已创建的 readersDone，
			// quarantineRun 内只做非阻塞复核，不增加第三段等待。
			runner.quarantineRun(run, waitErr, version, quarantineReaderExit, readersDone)
			return
		}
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

// quarantineCause 区分隔离成因：两种原因同用 StateQuarantined 终局，
// 但在 ErrorMessage 与 Worker 日志中保留真实未确认对象。
type quarantineCause string

const (
	// quarantineProcessExit：Cancel+Close 后主进程 Wait 仍无法确认退出。
	quarantineProcessExit quarantineCause = "process_exit_unconfirmed"
	// quarantineReaderExit：进程退出已确认，但强制关读端+取消 ctx 后
	// Reader 在宽限窗内仍未退出，事件生产者不可确认退出，events 保持打开。
	quarantineReaderExit quarantineCause = "reader_exit_unconfirmed"
)

// quarantineRun 在资源退出无法确认时终结该轮为 quarantined 并锁定 Runner，
// 保留 activeID 直至人工/重启处理，绝不启动第二个 execution。
// 每轮只由 coordinate 调用一次且调用后立即 return，保证 run.done 单次关闭。
//
// 资源关闭顺序（强约束）：先标记隔离并阻止新事件生产（取消 run ctx + 关闭读端），
// 再等待所有 reader 协程退出，最后由本函数这一唯一关闭责任方关闭 events。
// 等待设上限：若 reader 无法退出则不强关 events（避免 send on closed channel panic），
// 并在错误信息中明示残留；Collector 侧由 Worker 的 quarantine 终局隔离，不误报已回收。
// 主进程 Wait goroutine 是隔离期遗留资源：进程管理器的 Close 触发 KILL_ON_JOB_CLOSE，
// 真正退出由 Job Object 与 Worker 进程退出兜底，本处仅登记等待，不假装回收。
func (runner *Runner) quarantineRun(run *runState, waitErr error, version string, cause quarantineCause, readersDone chan struct{}) {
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
	if cause == quarantineReaderExit {
		// coordinate 已完成「关读端+cancel 后再等 2s」：此处只对传入的
		// readersDone 做非阻塞复核，不另起等待协程，也不追加第三段等待。
		// 复核命中（R2 超时与复核间恰好退出）时 readersExited 保持 true，
		// events 仍由本函数同步关闭，不引入异步迟到关闭。
		select {
		case <-readersDone:
		default:
			readersExited = false
		}
	} else {
		if readersDone == nil {
			readersDone = make(chan struct{})
			go func() {
				run.readers.Wait()
				close(readersDone)
			}()
		}
		select {
		case <-readersDone:
		case <-time.After(2 * time.Second):
			readersExited = false
		}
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
		ErrorCode: "quarantined",
	}
	var baseMessage string
	switch cause {
	case quarantineReaderExit:
		baseMessage = "quarantined: reader_exit_unconfirmed: process exit confirmed; readers did not exit within bound after pipe close and ctx cancel"
		if wt := waitErrText(waitErr); wt != "" {
			baseMessage += ": " + wt
		}
	default:
		baseMessage = "quarantined: process_exit_unconfirmed: " + waitErrText(waitErr)
	}
	if !readersExited {
		baseMessage += "; quarantine readers did not exit within bound; events channel intentionally left open"
	}
	final.ErrorMessage = security.Redact(baseMessage)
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
	case "reader_stalled":
		// 进程已确认退出，但自然排空超时后 Runner 强制关闭了读端与 ctx；
		// Reader 随后在宽限窗内退出，输出可能不完整，终局必须为 Failed，
		// 不得在 ExitCode=0 时误报 Succeeded。
		result.State = StateFailed
		result.Outcome = OutcomeProcessError
		result.ErrorCode = "reader_stalled"
		message := "reader_stalled: natural drain timed out after process exit; runner force-closed reader pipes, readers exited within unblock bound, but output may be incomplete"
		if wt := waitErrText(waitErr); wt != "" {
			message += ": " + wt
		}
		result.ErrorMessage = security.Redact(message)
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

// cancelReasonAt 决定此刻请求取消应记录的原因：不可延长的 deadline 已越过时，
// 即使是通用 Cancel 路径也记为 timeout，避免 RunDeadline 到期被误分类成用户取消；
// deadline 之前的取消保持请求方原因（用户主动取消仍是 cancelled）。
// 调用方必须持有 run.mu，且 deadline 在运行期不可变。
func (run *runState) cancelReasonAt(requested string, now time.Time) string {
	if !run.deadline.IsZero() && !now.Before(run.deadline) {
		return "timeout"
	}
	return requested
}

// requestCancel 只在 Running/Starting 时生效一次：首个请求确定取消原因，
// 进入终态后的取消请求直接返回 false，不能篡改已定原因与最终状态。
func (run *runState) requestCancel(reason string) bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.state != StateRunning && run.state != StateStarting {
		return false
	}
	if err := run.setStateLocked(StateCancelling); err != nil {
		return false
	}
	run.cancelReason = run.cancelReasonAt(reason, time.Now().UTC())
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

// probeVersion 是版本探测的受管理生命周期：Read 与 Wait 两个协程各有完成信号，
// probeCtx 到期时先 Cancel 进程、关闭读端打断 Read，再对两个任务分别有界等待。
// 只要经过一次到期/取消，本次探测就不返回成功版本（即使进程最终以 ExitCode=0 退出）。
// 超界仍未退出的协程登记为隔离遗留（Close 触发 KILL_ON_JOB_CLOSE 兜底），不假装已回收。
func (runner *Runner) probeVersion(ctx context.Context) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, defaultVersionProbe)
	defer cancel()

	var process managedProcess
	var reader io.ReadCloser
	if runner.startProbeHook != nil {
		hookProcess, hookReader, hookErr := runner.startProbeHook()
		if hookErr != nil {
			return "", fmt.Errorf("%w: start version probe: %v", ErrOpenCodeUnavailable, hookErr)
		}
		if hookProcess == nil || hookReader == nil {
			return "", fmt.Errorf("%w: version probe hook returned incomplete resources", ErrOpenCodeUnavailable)
		}
		process, reader = hookProcess, hookReader
	} else {
		pipeReader, pipeWriter, err := os.Pipe()
		if err != nil {
			return "", fmt.Errorf("%w: create version pipe: %v", ErrOpenCodeUnavailable, err)
		}
		realProcess, startErr := proc.Start(proc.Command{
			Path:   runner.openCodePath,
			Args:   []string{"--version"},
			Dir:    os.TempDir(),
			Env:    append(os.Environ(), runner.config.Env...),
			Stdout: pipeWriter,
			Stderr: pipeWriter,
		})
		pipeWriter.Close()
		if startErr != nil {
			pipeReader.Close()
			return "", fmt.Errorf("%w: start version probe: %v", ErrOpenCodeUnavailable, startErr)
		}
		process, reader = realProcess, pipeReader
	}

	type readOutcome struct {
		output []byte
		err    error
	}
	var readResult readOutcome
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		outputBytes, readErr := io.ReadAll(io.LimitReader(reader, 4096))
		readResult = readOutcome{output: outputBytes, err: readErr}
	}()

	type waitOutcome struct {
		result proc.Result
		err    error
	}
	var waitResult waitOutcome
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		resultValue, waitErr := process.Wait(context.Background())
		waitResult = waitOutcome{result: resultValue, err: waitErr}
	}()

	// 读阶段：正常读完或 probeCtx 到期都必须给出结论；到期后先终止进程、关闭读端再有限等待。
	readFinished := false
	select {
	case <-readDone:
		readFinished = true
	case <-probeCtx.Done():
		_ = process.Cancel()
		_ = reader.Close()
		readFinished = waitTaskDone(readDone, probeReaderDrain)
	}

	// 退出阶段：进程自然退出或 probeCtx 到期；到期后终止进程并在确认窗口内等待。
	exitFinished := false
	select {
	case <-waitDone:
		exitFinished = true
	case <-probeCtx.Done():
		_ = process.Cancel()
		exitFinished = waitTaskDone(waitDone, ExitConfirmBound)
	}

	var isolateNotes []string
	if !readFinished {
		runner.registerProbeLeftover(readDone)
		isolateNotes = append(isolateNotes, "reader goroutine isolated")
	}
	if !exitFinished {
		_ = process.Close()
		runner.registerProbeLeftover(waitDone)
		isolateNotes = append(isolateNotes, "wait goroutine isolated")
	}
	_ = reader.Close()
	_ = process.Close()

	// 成功判定前先看截止：上下文已到期/取消时，退出码为 0 也不能覆盖该事实。
	if err := deadlineReached(probeCtx); err != nil {
		return "", fmt.Errorf("%w: version probe deadline reached (%v)", ErrOpenCodeUnavailable, err)
	}
	if !readFinished || !exitFinished {
		return "", fmt.Errorf("%w: version probe tasks did not exit within bound: %s",
			ErrOpenCodeUnavailable, strings.Join(isolateNotes, "; "))
	}
	if readResult.err != nil || waitResult.err != nil || waitResult.result.ExitCode != 0 {
		return "", fmt.Errorf("%w: version probe failed", ErrOpenCodeUnavailable)
	}
	version := firstNonEmptyLine(string(readResult.output))
	if version == "" {
		return "", fmt.Errorf("%w: version output is empty", ErrOpenCodeUnavailable)
	}
	return version, nil
}

// deadlineReached 返回截止错误：context 定时器的触发可能略晚于墙钟，
// 因此除 ctx.Err() 外还比较固定截止时间，过期即拒绝继续。
func deadlineReached(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// waitTaskDone 在有界时间内等待任务完成信号，返回是否按时完成。
func waitTaskDone(done <-chan struct{}, bound time.Duration) bool {
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// registerProbeLeftover 登记一个未在界限内退出的探测协程，迟到完成时自动注销。
// 登记只让遗留可见，不代表已回收，也不阻塞调用方。
func (runner *Runner) registerProbeLeftover(done <-chan struct{}) {
	runner.probeLeftoversMu.Lock()
	runner.probeLeftovers++
	runner.probeLeftoversMu.Unlock()
	go func() {
		<-done
		runner.probeLeftoversMu.Lock()
		runner.probeLeftovers--
		runner.probeLeftoversMu.Unlock()
	}()
}

// probeLeftoverCount 返回当前仍未完成的探测遗留协程数，供包内测试与诊断使用。
func (runner *Runner) probeLeftoverCount() int {
	runner.probeLeftoversMu.Lock()
	defer runner.probeLeftoversMu.Unlock()
	return runner.probeLeftovers
}

// ExitConfirmBound 是版本探测/隔离路径确认进程退出的上限（与 Reader 等待上限同级）。
const (
	ExitConfirmBound = 2 * time.Second
	// probeReaderDrain 是关闭读端后等待 Read 协程退出的上限。
	probeReaderDrain = 2 * time.Second
)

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
