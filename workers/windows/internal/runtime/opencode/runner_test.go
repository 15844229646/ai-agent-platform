package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/proc"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/verify"
)

func TestMain(m *testing.M) {
	if os.Getenv("OPENCODE_HELPER") == "1" {
		runOpenCodeHelper()
		return
	}
	os.Exit(m.Run())
}

func runOpenCodeHelper() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "--version" {
		fmt.Println("opencode v9.9.9")
		return
	}
	scenario := os.Getenv("OPENCODE_SCENARIO")
	session := `"sessionID":"ses_helper123"`
	switch scenario {
	case "normal":
		fmt.Println(`{"type":"step_start","timestamp":1796863377018,` + session + `,"part":{"type":"step-start"}}`)
		fmt.Println(`{"type":"text","timestamp":1796863380380,` + session + `,"part":{"type":"text","text":"OK"}}`)
		fmt.Println(`{"type":"tool_use","timestamp":1796863396386,` + session + `,"part":{"type":"tool","tool":"shell","state":{"status":"completed","metadata":{"metadata":{"exit":0}}}}}`)
		fmt.Println(`{"type":"step_finish","timestamp":1796863400000,` + session + `,"part":{"reason":"stop"}}`)
	case "tool_failure":
		fmt.Println(`{"type":"tool_use","timestamp":1796863396386,` + session + `,"part":{"type":"tool","tool":"shell","state":{"status":"completed","metadata":{"metadata":{"exit":1}}}}}`)
		fmt.Println(`{"type":"text","timestamp":1796863400000,` + session + `,"part":{"type":"text","text":"command failed"}}`)
	case "permission":
		fmt.Println(`{"type":"tool_use","timestamp":1796863396386,` + session + `,"part":{"type":"tool","tool":"shell","state":{"status":"error","error":"This non-interactive run cannot ask the user for permission"}}}`)
	case "runtime_error":
		fmt.Println(`{"type":"error","timestamp":1796863400000,` + session + `,"part":{"message":"model request failed"}}`)
	case "process_failure":
		fmt.Println(`{"type":"text","timestamp":1796863400000,` + session + `,"part":{"type":"text","text":"partial"}}`)
		os.Exit(3)
	case "sleep":
		fmt.Println(`{"type":"text","timestamp":1796863400000,` + session + `,"part":{"type":"text","text":"sleeping"}}`)
		time.Sleep(60 * time.Second)
	case "stderr":
		fmt.Fprintln(os.Stderr, "diagnostic ct_abcdefgh")
		fmt.Println(`{"type":"text","timestamp":1796863400000,` + session + `,"part":{"type":"text","text":"ok"}}`)
	case "large":
		for index := 0; index < 1000; index++ {
			fmt.Fprintln(os.Stdout, `{"type":"text","timestamp":1796863400000,`+session+`,"part":{"type":"text","text":"line"}}`)
		}
		for index := 0; index < 1000; index++ {
			fmt.Fprintln(os.Stderr, "stderr line")
		}
	case "output_limit":
		for index := 0; index < 2000; index++ {
			fmt.Fprintln(os.Stdout, `{"type":"text","timestamp":1796863400000,`+session+`,"part":{"type":"text","text":"0123456789"}}`)
		}
	case "orphan_child":
		executable, _ := os.Executable()
		child := exec.Command(executable, "-test.run=TestMain")
		child.Env = append(os.Environ(), "OPENCODE_HELPER=1", "OPENCODE_SCENARIO=hold")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		_ = child.Start()
		fmt.Println(`{"type":"text","timestamp":1796863400000,` + session + `,"part":{"type":"text","text":"parent done"}}`)
	case "hold":
		time.Sleep(60 * time.Second)
	}
	os.Exit(0)
}

func newTestRunner(t *testing.T, scenario string, overrides func(*Config)) (*Runner, Request) {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git not available: %v", err)
	}
	base := t.TempDir()
	allowedRoot := filepath.Join(base, "projects")
	repo := filepath.Join(allowedRoot, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit := func(arguments ...string) {
		command := exec.Command(gitPath, append([]string{"-C", repo}, arguments...)...)
		command.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", arguments, err, output)
		}
	}
	runGit("init", "-q")
	runGit("commit", "-q", "--allow-empty", "-m", "init")

	gitValidator, err := verify.NewGitValidator(gitPath, 5*time.Second)
	if err != nil {
		t.Fatalf("NewGitValidator: %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	config := Config{
		OpenCodePath:    executable,
		GitValidator:    gitValidator,
		AllowedRoots:    []string{allowedRoot},
		DefaultModel:    "test/model",
		Timeout:         10 * time.Second,
		ExpectedVersion: "opencode v9.9.9",
		Env: append(os.Environ(),
			"OPENCODE_HELPER=1", "OPENCODE_SCENARIO="+scenario),
	}
	if overrides != nil {
		overrides(&config)
	}
	runner, err := NewRunner(config)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	executionID := newTestUUID(t)
	taskID := newTestUUID(t)
	return runner, Request{
		ExecutionID: executionID,
		TaskID:      taskID,
		ProjectRoot: repo,
		Prompt:      "test prompt",
		Model:       "test/model",
	}
}

func newTestUUID(t *testing.T) string {
	t.Helper()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("uuid: %v", err)
	}
	return id.String()
}

func drainEvents(t *testing.T, events <-chan Event) []Event {
	t.Helper()
	var collected []Event
	for event := range events {
		collected = append(collected, event)
	}
	return collected
}

func TestRunnerNormalExecution(t *testing.T) {
	runner, request := newTestRunner(t, "normal", nil)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	collected := drainEvents(t, events)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := runner.Wait(ctx, request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateSucceeded || result.Outcome != OutcomeCompleted ||
		result.ProcessExitCode != 0 || result.SessionID != "ses_helper123" {
		t.Fatalf("result = %+v", result)
	}
	if result.OpenCodeVersion != "opencode v9.9.9" {
		t.Errorf("version = %s", result.OpenCodeVersion)
	}
	if len(collected) < 5 {
		t.Errorf("events = %d, want >= 5", len(collected))
	}
	for index, event := range collected {
		if event.Sequence != int64(index+1) {
			t.Errorf("event %d sequence = %d", index, event.Sequence)
		}
		if event.EventID == "" || event.ExecutionID != request.ExecutionID {
			t.Errorf("event %d identity = %+v", index, event)
		}
	}
}

func TestRunnerToolFailureWithZeroExit(t *testing.T) {
	runner, request := newTestRunner(t, "tool_failure", nil)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.ProcessExitCode != 0 || result.State != StateSucceeded {
		t.Fatalf("result = %+v", result)
	}
	if result.Outcome != OutcomeToolFailed || result.ToolFailures == 0 {
		t.Errorf("outcome = %s failures = %d", result.Outcome, result.ToolFailures)
	}
}

func TestRunnerPermissionDenied(t *testing.T) {
	runner, request := newTestRunner(t, "permission", nil)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Outcome != OutcomePermissionDenied || result.PermissionDenied == 0 {
		t.Errorf("result = %+v", result)
	}
}

func TestRunnerRuntimeError(t *testing.T) {
	runner, request := newTestRunner(t, "runtime_error", nil)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.Outcome != OutcomeRuntimeError || result.RuntimeErrors == 0 {
		t.Errorf("result = %+v", result)
	}
}

func TestRunnerProcessFailure(t *testing.T) {
	runner, request := newTestRunner(t, "process_failure", nil)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateFailed || result.Outcome != OutcomeProcessError ||
		result.ProcessExitCode != 3 {
		t.Errorf("result = %+v", result)
	}
}

func TestRunnerTimeout(t *testing.T) {
	runner, request := newTestRunner(t, "sleep", nil)
	request.Timeout = 1200 * time.Millisecond
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateTimedOut || result.Outcome != OutcomeTimedOut {
		t.Errorf("result = %+v", result)
	}
}

// P3-01（第二轮）：绝对 Deadline 到期以 timeout 终止；已过期的 Deadline 在启动进程前拒绝。
func TestRunnerAbsoluteDeadlineTimeout(t *testing.T) {
	runner, request := newTestRunner(t, "sleep", nil)
	request.Deadline = time.Now().UTC().Add(1200 * time.Millisecond)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateTimedOut || result.Outcome != OutcomeTimedOut {
		t.Errorf("result = %+v, want timed_out", result)
	}
}

func TestRunnerDeadlineIncludesPreparation(t *testing.T) {
	runner, request := newTestRunner(t, "normal", nil)
	request.Deadline = time.Now().UTC().Add(-time.Second)
	if _, err := runner.Run(context.Background(), request); err == nil {
		t.Fatal("Run with past deadline must fail before starting process")
	}
	if state := runner.GetState(request.ExecutionID); state != "" {
		t.Fatalf("state after deadline-expired Run = %q, want no run recorded", state)
	}
}

// P3-11 fake 进程：Wait 永不返回、WaitDone 永不关闭，确定性复现 Close 后仍无法确认退出。
type fakeManagedProcess struct {
	waitDoneChannel chan struct{}
	cancelCalls     atomic.Int32
	closeCalls      atomic.Int32
}

func (fake *fakeManagedProcess) Wait(ctx context.Context) (proc.Result, error) {
	<-fake.waitDoneChannel
	return proc.Result{ExitCode: 0}, nil
}
func (fake *fakeManagedProcess) Cancel() error { fake.cancelCalls.Add(1); return nil }
func (fake *fakeManagedProcess) Close() error  { fake.closeCalls.Add(1); return nil }
func (fake *fakeManagedProcess) WaitDone() <-chan struct{} {
	return fake.waitDoneChannel
}

func newQuarantineRunner(t *testing.T, fakeProcess *fakeManagedProcess) (*Runner, Request, *os.File, *os.File) {
	t.Helper()
	runner, request := newTestRunner(t, "normal", func(config *Config) { config.ExitWait = 50 * time.Millisecond })
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_, _ = fmt.Fprintln(stdoutWriter, `{"type":"text","timestamp":1796863400000,"sessionID":"ses_q","part":{"type":"text","text":"before quarantine"}}`)
	}()
	runner.startProcessHook = func(run *runState, req Request, projectRoot, version string) error {
		run.mu.Lock()
		run.process = fakeProcess
		if err := run.setStateLocked(StateRunning); err != nil {
			run.mu.Unlock()
			return err
		}
		run.stdoutReader = stdoutReader
		run.stderrReader = stderrReader
		run.result = Result{ExecutionID: req.ExecutionID, TaskID: req.TaskID, OpenCodeVersion: version, StartedAt: time.Now().UTC()}
		run.mu.Unlock()
		parser := NewParser(runner.config.MaxLineBytes, runner.config.MaxPayloadBytes, runner.config.MaxOutputBytes)
		run.readers.Add(2)
		go runner.consumeParse(run, parser, stdoutReader, true)
		go runner.consumeParse(run, parser, stderrReader, false)
		return nil
	}
	t.Cleanup(func() { _ = stderrWriter.Close(); _ = stdoutWriter.Close() })
	return runner, request, stdoutReader, stderrReader
}

func TestRunnerQuarantinedRetainsActiveID(t *testing.T) {
	fakeProcess := &fakeManagedProcess{waitDoneChannel: make(chan struct{})}
	runner, request, _, _ := newQuarantineRunner(t, fakeProcess)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// 消费初始事件后触发取消（reader 正在产生事件时进入 quarantine）。
	select {
	case <-events:
	case <-time.After(3 * time.Second):
		t.Fatal("expected initial event before cancel")
	}
	if err := runner.Cancel(request.ExecutionID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	// Collector 语义：events 在超时内被关闭，且无 send on closed channel panic（panic 即测试失败）。
	eventsClosed := make(chan struct{})
	go func() {
		for range events {
		}
		close(eventsClosed)
	}()
	select {
	case <-eventsClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("events must close after readers exit in quarantine")
	}
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateQuarantined {
		t.Fatalf("result state = %s, want quarantined", result.State)
	}
	runner.mu.Lock()
	activeID := runner.activeID
	quarantined := runner.quarantined
	runner.mu.Unlock()
	if activeID != request.ExecutionID {
		t.Fatalf("activeID = %q, want retained %q", activeID, request.ExecutionID)
	}
	if !quarantined {
		t.Fatal("runner.quarantined must be true")
	}
	if state := runner.GetState(request.ExecutionID); state != StateQuarantined {
		t.Fatalf("GetState = %s, want quarantined", state)
	}
	if _, err := runner.Run(context.Background(), request); !errors.Is(err, ErrQuarantined) {
		t.Fatalf("subsequent Run err = %v, want ErrQuarantined", err)
	}
	if fakeProcess.cancelCalls.Load() == 0 {
		t.Fatal("fake process Cancel must be called")
	}
	if fakeProcess.closeCalls.Load() == 0 {
		t.Fatal("fake process Close must be called")
	}
}

func TestRunnerQuarantineAfterCloseTimeoutIsLabeled(t *testing.T) {
	runner, request := newTestRunner(t, "sleep", func(config *Config) { config.ExitWait = 300 * time.Millisecond })
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	go func() {
		for range events {
		}
	}()
	_ = runner.Cancel(request.ExecutionID)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State == StateQuarantined {
		t.Skipf("real process did not exit after Close within window (StateQuarantined); label path covered by fake test instead")
	}
	if result.State != StateCancelled && result.State != StateTimedOut && result.State != StateFailed {
		t.Fatalf("confirmed-exit path must not be labeled quarantined, got %s (%+v)", result.State, result)
	}
}

// P3-01-A（第五轮）版本探测假进程：Wait 阻塞到 waitDoneChannel 关闭，再返回指定退出码。
type fakeProbeProcess struct {
	waitDoneChannel chan struct{}
	exitCode        int
	cancelCalls     atomic.Int32
	closeCalls      atomic.Int32
}

func (fake *fakeProbeProcess) Wait(ctx context.Context) (proc.Result, error) {
	<-fake.waitDoneChannel
	return proc.Result{ExitCode: fake.exitCode}, nil
}
func (fake *fakeProbeProcess) Cancel() error { fake.cancelCalls.Add(1); return nil }
func (fake *fakeProbeProcess) Close() error  { fake.closeCalls.Add(1); return nil }
func (fake *fakeProbeProcess) WaitDone() <-chan struct{} {
	return fake.waitDoneChannel
}

// probeReadPipe 在 Read 读到 EOF 时关闭 eofReady，作为“读取已成功返回”的确定信号。
type probeReadPipe struct {
	reader   *os.File
	eofOnce  sync.Once
	eofReady chan struct{}
}

func newProbeReadPipe(t *testing.T) (*probeReadPipe, *os.File) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = writer.Close()
		_ = reader.Close()
	})
	return &probeReadPipe{reader: reader, eofReady: make(chan struct{})}, writer
}

func (pipe *probeReadPipe) Read(buffer []byte) (int, error) {
	count, err := pipe.reader.Read(buffer)
	if errors.Is(err, io.EOF) {
		pipe.eofOnce.Do(func() { close(pipe.eofReady) })
	}
	return count, err
}

func (pipe *probeReadPipe) Close() error { return pipe.reader.Close() }

// installInstantProbe 让版本探测立即以给定版本成功返回（进程已退出、读端已到 EOF）。
func installInstantProbe(t *testing.T, runner *Runner, version string) {
	t.Helper()
	readPipe, writer := newProbeReadPipe(t)
	if _, err := fmt.Fprintln(writer, version); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	close(exited)
	runner.startProbeHook = func() (managedProcess, io.ReadCloser, error) {
		return &fakeProbeProcess{waitDoneChannel: exited}, readPipe, nil
	}
}

// A1（P3-01-A）：读已成功、Wait 在 deadline 之后才以 ExitCode=0 返回，探测不得返回成功版本。
func TestVersionProbeSuccessAfterDeadlineNeverReturnsVersion(t *testing.T) {
	runner, _ := newTestRunner(t, "normal", nil)
	fakeProcess := &fakeProbeProcess{waitDoneChannel: make(chan struct{})}
	readPipe, writer := newProbeReadPipe(t)
	runner.startProbeHook = func() (managedProcess, io.ReadCloser, error) {
		if _, err := fmt.Fprintln(writer, "opencode v9.9.9"); err != nil {
			return nil, nil, err
		}
		if err := writer.Close(); err != nil {
			return nil, nil, err
		}
		return fakeProcess, readPipe, nil
	}
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer probeCancel()

	type probeOutcome struct {
		version string
		err     error
	}
	outcomeChannel := make(chan probeOutcome, 1)
	go func() {
		version, err := runner.probeVersion(probeCtx)
		outcomeChannel <- probeOutcome{version: version, err: err}
	}()

	// 确定性屏障：先确认读协程拿到完整输出。
	select {
	case <-readPipe.eofReady:
	case <-time.After(5 * time.Second):
		t.Fatal("version reader did not finish before deadline")
	}
	// deadline 到达后再让进程以 ExitCode=0 退出：退出码不得覆盖已到期的事实。
	<-probeCtx.Done()
	close(fakeProcess.waitDoneChannel)

	var outcome probeOutcome
	select {
	case outcome = <-outcomeChannel:
	case <-time.After(10 * time.Second):
		t.Fatal("probeVersion did not return within bound")
	}
	if outcome.err == nil {
		t.Fatal("probe must fail once deadline reached, even if the process exits 0 afterwards")
	}
	if outcome.version != "" {
		t.Fatalf("probe version = %q, want empty after deadline", outcome.version)
	}
}

// A2（P3-01-B）：ensureVersion 成功后 deadline 到达，Run 必须拒绝启动真实执行进程。
func TestRunnerRejectsExecutionStartWhenDeadlinePassesAfterVersionProbe(t *testing.T) {
	runner, request := newTestRunner(t, "normal", nil)
	installInstantProbe(t, runner, "opencode v9.9.9")
	request.Deadline = time.Now().UTC().Add(1500 * time.Millisecond)

	boundaryReached := make(chan struct{})
	releaseBoundary := make(chan struct{})
	runner.startBoundaryHook = func() {
		close(boundaryReached)
		<-releaseBoundary
	}
	var startCalls atomic.Int32
	runner.startProcessHook = func(run *runState, req Request, projectRoot, version string) error {
		startCalls.Add(1)
		return nil
	}

	runErrors := make(chan error, 1)
	go func() {
		_, err := runner.Run(context.Background(), request)
		runErrors <- err
	}()

	select {
	case <-boundaryReached:
	case <-time.After(15 * time.Second):
		t.Fatal("version probe boundary not reached; deadline consumed by preparation")
	}
	deadlineCtx, deadlineCancel := context.WithDeadline(context.Background(), request.Deadline)
	defer deadlineCancel()
	<-deadlineCtx.Done()
	close(releaseBoundary)

	var runErr error
	select {
	case runErr = <-runErrors:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after deadline")
	}
	if runErr == nil {
		t.Fatal("Run must fail when deadline passes after version probe")
	}
	if startCalls.Load() != 0 {
		t.Fatalf("execution process started %d times, want 0", startCalls.Load())
	}
	if version := runner.Version(); version != "opencode v9.9.9" {
		t.Fatalf("version probe must succeed before deadline, got %q", version)
	}
}

// A3（P3-01-B）：deadline 到达后 Run 返回错误，且不留下 activeID/runs/任何执行占用。
func TestRunnerDeadlineAfterVersionProbeLeavesNoExecutionSlot(t *testing.T) {
	runner, request := newTestRunner(t, "normal", nil)
	installInstantProbe(t, runner, "opencode v9.9.9")
	request.Deadline = time.Now().UTC().Add(1500 * time.Millisecond)

	boundaryReached := make(chan struct{})
	releaseBoundary := make(chan struct{})
	runner.startBoundaryHook = func() {
		close(boundaryReached)
		<-releaseBoundary
	}
	var startCalls atomic.Int32
	runner.startProcessHook = func(run *runState, req Request, projectRoot, version string) error {
		startCalls.Add(1)
		return nil
	}

	runErrors := make(chan error, 1)
	go func() {
		_, err := runner.Run(context.Background(), request)
		runErrors <- err
	}()

	select {
	case <-boundaryReached:
	case <-time.After(15 * time.Second):
		t.Fatal("version probe boundary not reached; deadline consumed by preparation")
	}
	deadlineCtx, deadlineCancel := context.WithDeadline(context.Background(), request.Deadline)
	defer deadlineCancel()
	<-deadlineCtx.Done()
	close(releaseBoundary)

	select {
	case runErr := <-runErrors:
		if runErr == nil {
			t.Fatal("Run must fail when deadline passes after version probe")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after deadline")
	}
	runner.mu.Lock()
	activeID := runner.activeID
	runCount := len(runner.runs)
	quarantined := runner.quarantined
	runner.mu.Unlock()
	if activeID != "" {
		t.Fatalf("activeID = %q, want empty", activeID)
	}
	if runCount != 0 {
		t.Fatalf("runner.runs has %d entries, want 0", runCount)
	}
	if quarantined {
		t.Fatal("runner must not be quarantined by a rejected start")
	}
	if state := runner.GetState(request.ExecutionID); state != "" {
		t.Fatalf("GetState = %q, want no run recorded", state)
	}
	if _, err := runner.Wait(context.Background(), request.ExecutionID); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("Wait err = %v, want ErrRunNotFound", err)
	}
	if startCalls.Load() != 0 {
		t.Fatalf("execution process started %d times, want 0", startCalls.Load())
	}
}

// P3-01-B（第五次补充）：管道已建好但 proc.Start 之前 deadline 到达，不得拉起进程，且不遗留管道。
func TestRunnerRejectsProcessLaunchWhenDeadlinePassesDuringPipeSetup(t *testing.T) {
	runner, request := newTestRunner(t, "normal", nil)
	installInstantProbe(t, runner, "opencode v9.9.9")
	request.Deadline = time.Now().UTC().Add(1500 * time.Millisecond)

	pipeReady := make(chan struct{})
	releasePipeline := make(chan struct{})
	var pipes processPipes
	runner.beforeProcessStartHook = func(created processPipes) {
		pipes = created
		close(pipeReady)
		<-releasePipeline
	}
	var startCalls atomic.Int32
	runner.procStartHook = func(command proc.Command) (*proc.Process, error) {
		startCalls.Add(1)
		return nil, errors.New("proc.Start must not be called after deadline")
	}

	runErrors := make(chan error, 1)
	go func() {
		_, err := runner.Run(context.Background(), request)
		runErrors <- err
	}()

	select {
	case <-pipeReady:
	case <-time.After(15 * time.Second):
		t.Fatal("process start sync point not reached; deadline consumed by preparation")
	}
	deadlineCtx, deadlineCancel := context.WithDeadline(context.Background(), request.Deadline)
	defer deadlineCancel()
	<-deadlineCtx.Done()
	close(releasePipeline)

	var runErr error
	select {
	case runErr = <-runErrors:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after deadline during pipe setup")
	}
	if runErr == nil {
		t.Fatal("Run must fail when deadline passes before proc.Start")
	}
	if !strings.Contains(runErr.Error(), "before process launch") {
		t.Fatalf("run error = %v, want the pre-launch deadline rejection", runErr)
	}
	if startCalls.Load() != 0 {
		t.Fatalf("proc.Start called %d times, want 0", startCalls.Load())
	}
	for name, endpoint := range map[string]*os.File{
		"stdout reader": pipes.stdoutReader,
		"stdout writer": pipes.stdoutWriter,
		"stderr reader": pipes.stderrReader,
		"stderr writer": pipes.stderrWriter,
	} {
		if endpoint == nil {
			t.Fatalf("%s not captured by the sync point", name)
		}
		// Windows 上对已关闭管道取 Stat 会返回无效句柄错误，未关闭则成功。
		if _, statErr := endpoint.Stat(); statErr == nil {
			t.Fatalf("%s must be closed on the rejected launch", name)
		}
	}
	runner.mu.Lock()
	activeID := runner.activeID
	runCount := len(runner.runs)
	runner.mu.Unlock()
	if activeID != "" {
		t.Fatalf("activeID = %q, want empty", activeID)
	}
	if runCount != 0 {
		t.Fatalf("runner.runs has %d entries, want 0", runCount)
	}
	if state := runner.GetState(request.ExecutionID); state != "" {
		t.Fatalf("GetState = %q, want no run recorded", state)
	}
}

func TestVersionProbeHungProcessReturnsWithinDeadline(t *testing.T) {
	runner, request := newTestRunner(t, "normal", nil)
	fakeProcess := &fakeProbeProcess{waitDoneChannel: make(chan struct{})}
	readPipe, writer := newProbeReadPipe(t)
	runner.startProbeHook = func() (managedProcess, io.ReadCloser, error) {
		// 写端保持打开：模拟子进程持续运行且不关闭 stdout，ReadAll 无法自然结束。
		return fakeProcess, readPipe, nil
	}
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer probeCancel()
	startedAt := time.Now()
	_, err := runner.probeVersion(probeCtx)
	if err == nil {
		t.Fatal("hung version probe must fail within deadline")
	}
	elapsed := time.Since(startedAt)
	if elapsed > 8*time.Second {
		t.Fatalf("probe took %s, deadline not bounded", elapsed)
	}
	if fakeProcess.cancelCalls.Load() == 0 && fakeProcess.closeCalls.Load() == 0 {
		t.Fatal("probe process must receive Cancel or Close on deadline isolation")
	}
	if state := runner.GetState(request.ExecutionID); state != "" {
		t.Fatalf("formal process must not start, state=%q", state)
	}
	// 进程仍未退出：Wait 协程必须登记为隔离遗留，不得声称已回收。
	if count := runner.probeLeftoverCount(); count < 1 {
		t.Fatalf("probe leftovers = %d, want the blocked wait goroutine registered", count)
	}
	// 清理：关闭写端并释放退出信号，让隔离遗留的 Read/Wait 协程自然结束。
	_ = writer.Close()
	close(fakeProcess.waitDoneChannel)
}

func TestVersionProbeNormalExitStillWorks(t *testing.T) {
	runner, request := newTestRunner(t, "normal", nil)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("normal version probe must pass: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateSucceeded {
		t.Fatalf("result = %+v, want succeeded", result)
	}
}

func TestVersionProbeDeadlineDuringReadIsDeterministic(t *testing.T) {
	runner, request := newTestRunner(t, "normal", nil)
	fakeProcess := &fakeProbeProcess{waitDoneChannel: make(chan struct{})}
	readPipe, writer := newProbeReadPipe(t)
	runner.startProbeHook = func() (managedProcess, io.ReadCloser, error) {
		// 不写输出、不关写端：Read 只能被关闭读端打断。
		return fakeProcess, readPipe, nil
	}
	request.Deadline = time.Now().UTC().Add(300 * time.Millisecond)
	startedAt := time.Now()
	runErrors := make(chan error, 1)
	go func() {
		_, runErr := runner.Run(context.Background(), request)
		runErrors <- runErr
	}()
	select {
	case runErr := <-runErrors:
		if runErr == nil {
			t.Fatal("deadline during probe read must return error")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("Run must return within bound after deadline during read")
	}
	if time.Since(startedAt) > 8*time.Second {
		t.Fatalf("elapsed %s exceeds bound", time.Since(startedAt))
	}
	// 清理：释放隔离遗留的 Read/Wait 协程。
	_ = writer.Close()
	close(fakeProcess.waitDoneChannel)
}

// P3-11-C（第四轮）Reader 持续阻塞：events 不得被提前关闭，且无 send-on-closed panic。
func TestRunnerQuarantineReaderStuckKeepsEventsOpen(t *testing.T) {
	fakeProcess := &fakeManagedProcess{waitDoneChannel: make(chan struct{})}
	runner, request, stdoutReader, stderrReader := newQuarantineRunner(t, fakeProcess)
	defer func() {
		// 测试收尾：关闭读端与写端，释放阻塞的 Reader（隔离遗留的受控清理）。
		_ = stdoutReader.Close()
		_ = stderrReader.Close()
		close(fakeProcess.waitDoneChannel)
	}()
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	select {
	case <-events:
	case <-time.After(3 * time.Second):
		t.Fatal("expected initial event before cancel")
	}
	if err := runner.Cancel(request.ExecutionID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateQuarantined {
		t.Fatalf("state=%s, want quarantined", result.State)
	}
	// Reader 未在上限内退出时 events 应保持打开（不得强关）；短暂 drain 不应收到关闭。
	select {
	case _, open := <-events:
		if !open {
			t.Fatal("events closed while readers may still send (unsafe)")
		}
	case <-time.After(300 * time.Millisecond):
	}
	if state := runner.GetState(request.ExecutionID); state != StateQuarantined {
		t.Fatalf("GetState=%s", state)
	}
}

func TestRunnerCancelIdempotent(t *testing.T) {
	runner, request := newTestRunner(t, "sleep", nil)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// 等到至少一个事件，确保进程已开始输出。
	select {
	case <-events:
	case <-time.After(5 * time.Second):
		t.Fatal("no event received")
	}
	if err := runner.Cancel(request.ExecutionID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if err := runner.Cancel(request.ExecutionID); err != nil {
		t.Fatalf("second Cancel: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateCancelled || result.Outcome != OutcomeCancelled {
		t.Errorf("result = %+v", result)
	}
}

func TestRunnerRejectsSecondExecution(t *testing.T) {
	runner, first := newTestRunner(t, "sleep", nil)
	firstEvents, err := runner.Run(context.Background(), first)
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	second := first
	second.ExecutionID = newTestUUID(t)
	if _, err := runner.Run(context.Background(), second); !errors.Is(
		err, ErrExecutionActive) {
		t.Fatalf("second Run = %v", err)
	}
	_ = runner.Cancel(first.ExecutionID)
	drainEvents(t, firstEvents)
	runner.Wait(context.Background(), first.ExecutionID)
}

func TestRunnerInvalidRequest(t *testing.T) {
	runner, request := newTestRunner(t, "normal", nil)
	request.ExecutionID = "not-an-id"
	request.TaskID = "not-an-id"
	if _, err := runner.Run(context.Background(), request); !errors.Is(
		err, ErrInvalidRequest) {
		t.Fatalf("invalid request = %v", err)
	}
}

func TestRunnerVersionMismatch(t *testing.T) {
	runner, request := newTestRunner(t, "normal", func(config *Config) {
		config.ExpectedVersion = "opencode v0.0.0"
	})
	if _, err := runner.Run(context.Background(), request); !errors.Is(
		err, ErrVersionMismatch) {
		t.Fatalf("version mismatch = %v", err)
	}
}

func TestRunnerOutputLimit(t *testing.T) {
	runner, request := newTestRunner(t, "output_limit", func(config *Config) {
		config.MaxOutputBytes = 1024
	})
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if !result.OutputLimit || result.Outcome != OutcomeOutputLimit {
		t.Errorf("result = %+v", result)
	}
}

func TestRunnerLargeStdoutAndStderr(t *testing.T) {
	runner, request := newTestRunner(t, "large", nil)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var stdoutEvents, stderrEvents int
	for event := range events {
		switch event.Type {
		case EventText:
			stdoutEvents++
		case EventStderr:
			stderrEvents++
		}
	}
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateSucceeded {
		t.Errorf("result = %+v", result)
	}
	if stdoutEvents == 0 || stderrEvents == 0 {
		t.Errorf("stdout/stderr events = %d/%d", stdoutEvents, stderrEvents)
	}
}

func TestRunnerStderrRedaction(t *testing.T) {
	runner, request := newTestRunner(t, "stderr", nil)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var payloads []string
	for event := range events {
		if event.Type == EventStderr {
			payloads = append(payloads, string(event.Payload))
		}
	}
	runner.Wait(context.Background(), request.ExecutionID)
	if len(payloads) == 0 {
		t.Fatal("no stderr event")
	}
	for _, payload := range payloads {
		if strings.Contains(payload, "ct_abcdefgh") {
			t.Errorf("stderr leaked secret: %s", payload)
		}
	}
}

func TestRunnerOrphanChildDoesNotBlock(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("orphan child pipe test requires Windows Job Object")
	}
	runner, request := newTestRunner(t, "orphan_child", nil)
	started := time.Now()
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateSucceeded {
		t.Errorf("result = %+v", result)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Errorf("runner waited too long: %s", elapsed)
	}
}

func TestRunnerConcurrentCancel(t *testing.T) {
	runner, request := newTestRunner(t, "sleep", nil)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var waitGroup sync.WaitGroup
	for index := 0; index < 8; index++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			_ = runner.Cancel(request.ExecutionID)
		}()
	}
	waitGroup.Wait()
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateCancelled {
		t.Errorf("result = %+v", result)
	}
}

// P3-TIMEOUT：Worker waitForRunner 观察到 RunDeadline 到期后走通用 Cancel，
// 最终仍须分类为 timed_out，而不是被 Cancel 语义改写成 cancelled。
func TestRunnerCancelAfterRunDeadlineClassifiesTimedOut(t *testing.T) {
	runner, request := newTestRunner(t, "sleep", nil)
	// 版本探测用瞬时假进程，绝对截止只覆盖 git 校验与启动，测试不依赖探测耗时。
	installInstantProbe(t, runner, "opencode v9.9.9")
	request.Deadline = time.Now().UTC().Add(1200 * time.Millisecond)
	workerCtx, workerCancel := context.WithDeadline(context.Background(), request.Deadline)
	defer workerCancel()

	events, err := runner.Run(workerCtx, request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	select {
	case <-events:
	case <-time.After(10 * time.Second):
		t.Fatal("process did not emit before deadline")
	}
	// 与 Worker 相同：先等父 context 到期，再发起取消。
	<-workerCtx.Done()
	if err := runner.Cancel(request.ExecutionID); err != nil {
		t.Fatalf("Cancel after deadline: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateTimedOut || result.Outcome != OutcomeTimedOut || result.ErrorCode != "timeout" {
		t.Fatalf("result = %+v, want timed_out despite the late generic Cancel", result)
	}
}

// P3-TIMEOUT：deadline 之前用户主动取消，仍分类为 cancelled。
func TestRunnerCancelBeforeDeadlineClassifiesCancelled(t *testing.T) {
	runner, request := newTestRunner(t, "sleep", nil)
	request.Deadline = time.Now().UTC().Add(10 * time.Second)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	select {
	case <-events:
	case <-time.After(10 * time.Second):
		t.Fatal("process did not emit before cancel")
	}
	if err := runner.Cancel(request.ExecutionID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateCancelled || result.Outcome != OutcomeCancelled || result.ErrorCode != "cancelled" {
		t.Fatalf("result = %+v, want cancelled before deadline", result)
	}
}

// P3-TIMEOUT：Worker 父 context 与 Runner 自身 deadline 同时到期时，两者分类一致为 timed_out。
func TestRunnerDeadlineClassificationMatchesWorkerContext(t *testing.T) {
	runner, request := newTestRunner(t, "sleep", nil)
	installInstantProbe(t, runner, "opencode v9.9.9")
	request.Deadline = time.Now().UTC().Add(1200 * time.Millisecond)
	workerCtx, workerCancel := context.WithDeadline(context.Background(), request.Deadline)
	defer workerCancel()

	events, err := runner.Run(workerCtx, request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	select {
	case <-events:
	case <-time.After(10 * time.Second):
		t.Fatal("process did not emit before deadline")
	}
	<-workerCtx.Done()
	drainEvents(t, events)
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.State != StateTimedOut || result.Outcome != OutcomeTimedOut {
		t.Fatalf("result = %+v, want timed_out from both deadlines", result)
	}
}

// P3-TIMEOUT：优先级规则是确定性的——越过 deadline 的取消记为 timeout，否则保留请求方原因。
func TestCancelReasonPriorityIsDeterministic(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name      string
		deadline  time.Time
		requested string
		want      string
	}{
		{"deadline passed, generic cancel", now.Add(-time.Millisecond), "cancelled", "timeout"},
		{"deadline passed, timeout cancel", now.Add(-time.Millisecond), "timeout", "timeout"},
		{"before deadline, user cancel", now.Add(time.Hour), "cancelled", "cancelled"},
		{"before deadline, timeout reason", now.Add(time.Hour), "timeout", "timeout"},
		{"no deadline, user cancel", time.Time{}, "cancelled", "cancelled"},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			run := &runState{state: StateRunning, deadline: item.deadline, cancel: func() {}}
			if !run.requestCancel(item.requested) {
				t.Fatalf("requestCancel(%q) = false, want true", item.requested)
			}
			if run.cancelReason != item.want {
				t.Fatalf("cancelReason = %q, want %q", run.cancelReason, item.want)
			}
		})
	}
}

// P3-TIMEOUT：进入终态后的取消请求不能篡改状态与已定原因。
func TestTerminalCancelRequestKeepsReason(t *testing.T) {
	for _, terminal := range []State{StateTimedOut, StateCancelled, StateFailed, StateSucceeded} {
		run := &runState{state: terminal, cancelReason: "timeout", cancel: func() {}}
		if run.requestCancel("cancelled") {
			t.Fatalf("requestCancel on %s = true, want false", terminal)
		}
		if run.state != terminal {
			t.Fatalf("state = %s, want %s", run.state, terminal)
		}
		if run.cancelReason != "timeout" {
			t.Fatalf("cancelReason = %q, want unchanged timeout", run.cancelReason)
		}
	}
}

// P3-TIMEOUT：终态后迟到的 Cancel 不得改写已返回的 timed_out 结果。
func TestRunnerLateCancelKeepsTimedOutResult(t *testing.T) {
	runner, request := newTestRunner(t, "sleep", nil)
	installInstantProbe(t, runner, "opencode v9.9.9")
	request.Deadline = time.Now().UTC().Add(1200 * time.Millisecond)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	drainEvents(t, events)
	first, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if first.State != StateTimedOut {
		t.Fatalf("first result = %+v, want timed_out", first)
	}
	if err := runner.Cancel(request.ExecutionID); err != nil {
		t.Fatalf("late Cancel: %v", err)
	}
	if state := runner.GetState(request.ExecutionID); state != StateTimedOut {
		t.Fatalf("state after late cancel = %s, want timed_out", state)
	}
	second, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("second Wait: %v", err)
	}
	if second.State != StateTimedOut || second.ErrorCode != "timeout" {
		t.Fatalf("result after late cancel = %+v, want timed_out", second)
	}
}

func TestEventPayloadIsJSON(t *testing.T) {
	runner, request := newTestRunner(t, "normal", nil)
	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for event := range events {
		if len(event.Payload) == 0 {
			continue
		}
		var value any
		if err := json.Unmarshal(event.Payload, &value); err != nil {
			t.Errorf("event %s payload invalid JSON: %v", event.Type, err)
		}
	}
	runner.Wait(context.Background(), request.ExecutionID)
}
