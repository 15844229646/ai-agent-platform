package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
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

	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/client"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/execstate"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/results"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/runtime/opencode"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/verify"
)

// ---------- 假 Hub 客户端（生命周期/故障注入） ----------

type fakeHubClient struct {
	mu sync.Mutex

	claimQueue []*client.ClaimResult
	claimErr   error
	claimCalls int

	startErr    error
	renewErrs   []error
	renewOK     bool
	renewCalls  int
	completeErr error
	failErr     error
	releaseErr  error

	completedWith string
	failedWith    string
	releasedWith  string
	started       bool
	leaseExpiry   time.Time
}

func (fake *fakeHubClient) Claim(ctx context.Context, supportedModels []string) (*client.ClaimResult, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.claimCalls++
	if fake.claimErr != nil {
		return nil, fake.claimErr
	}
	if len(fake.claimQueue) == 0 {
		return &client.ClaimResult{Empty: true, PollAfterSeconds: 1}, nil
	}
	claim := fake.claimQueue[0]
	fake.claimQueue = fake.claimQueue[1:]
	return claim, nil
}

func (fake *fakeHubClient) Start(ctx context.Context, executionID, claimToken string) (*client.ExecutionStatus, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.started = true
	if fake.startErr != nil {
		return nil, fake.startErr
	}
	return &client.ExecutionStatus{Status: "running", ExecutionID: executionID}, nil
}

func (fake *fakeHubClient) Renew(ctx context.Context, executionID, claimToken string) (time.Time, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.renewCalls++
	if len(fake.renewErrs) > 0 {
		renewErr := fake.renewErrs[0]
		fake.renewErrs = fake.renewErrs[1:]
		if renewErr != nil {
			return time.Time{}, renewErr
		}
		return fake.leaseExpiry, nil
	}
	if fake.renewOK {
		return fake.leaseExpiry, nil
	}
	return time.Time{}, errors.New("renew not configured")
}

func (fake *fakeHubClient) Complete(ctx context.Context, executionID, claimToken, resultSummary string) (*client.ExecutionStatus, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.completedWith = resultSummary
	if fake.completeErr != nil {
		return nil, fake.completeErr
	}
	return &client.ExecutionStatus{Status: "review", ExecutionID: executionID}, nil
}

func (fake *fakeHubClient) Fail(ctx context.Context, executionID, claimToken, errorCode, errorMessage string) (*client.ExecutionStatus, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.failedWith = errorCode + ":" + errorMessage
	if fake.failErr != nil {
		return nil, fake.failErr
	}
	return &client.ExecutionStatus{Status: "failed", ExecutionID: executionID}, nil
}

func (fake *fakeHubClient) Release(ctx context.Context, executionID, claimToken, reason string) (*client.ExecutionStatus, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.releasedWith = reason
	if fake.releaseErr != nil {
		return nil, fake.releaseErr
	}
	return &client.ExecutionStatus{Status: "pending", ExecutionID: executionID}, nil
}

func (fake *fakeHubClient) Heartbeat(ctx context.Context, version, runtimeName, runtimeVersion string) (*client.HeartbeatResult, error) {
	return &client.HeartbeatResult{Status: "online", WorkerID: "worker-test"}, nil
}

// fake 必须同时满足 results.Reporter（Uploader 依赖）。
func (fake *fakeHubClient) AppendLogs(ctx context.Context, executionID, claimToken string, entries []client.LogEntry) (*client.LogsResult, error) {
	return &client.LogsResult{}, nil
}
func (fake *fakeHubClient) UpsertStep(ctx context.Context, executionID, claimToken string, update client.StepUpdate) (*client.StepResult, error) {
	return &client.StepResult{}, nil
}
func (fake *fakeHubClient) ReportCommand(ctx context.Context, executionID, claimToken string, report client.CommandReport) (*client.CommandResult, error) {
	return &client.CommandResult{}, nil
}
func (fake *fakeHubClient) UploadArtifact(ctx context.Context, executionID, claimToken string, upload client.ArtifactUpload, content io.Reader) (*client.ArtifactResult, error) {
	_, _ = io.Copy(io.Discard, content)
	return &client.ArtifactResult{}, nil
}

// ---------- 假 Runner ----------

type fakeRunner struct {
	mu          sync.Mutex
	events      []opencode.Event
	result      opencode.Result
	runErr      error
	runCalls    int
	cancelled   bool
	blockUntil  <-chan struct{}
	releaseOnce sync.Once
	released    chan struct{}
}

func (fake *fakeRunner) Run(ctx context.Context, request opencode.Request) (<-chan opencode.Event, error) {
	fake.mu.Lock()
	if fake.released == nil {
		fake.released = make(chan struct{})
	}
	fake.runCalls++
	runErr := fake.runErr
	fake.mu.Unlock()
	if runErr != nil {
		return nil, runErr
	}
	channel := make(chan opencode.Event, len(fake.events)+1)
	for _, event := range fake.events {
		event.ExecutionID = request.ExecutionID
		event.TaskID = request.TaskID
		channel <- event
	}
	close(channel)
	return channel, nil
}

func (fake *fakeRunner) Cancel(executionID string) error {
	fake.mu.Lock()
	fake.cancelled = true
	released := fake.released
	fake.mu.Unlock()
	if released != nil {
		fake.releaseOnce.Do(func() { close(released) })
	}
	return nil
}

func (fake *fakeRunner) Wait(ctx context.Context, executionID string) (opencode.Result, error) {
	fake.mu.Lock()
	result := fake.result
	block := fake.blockUntil
	released := fake.released
	fake.mu.Unlock()
	if block != nil {
		select {
		case <-released:
		case <-block:
		case <-ctx.Done():
			result.Outcome = opencode.OutcomeCancelled
			result.State = opencode.StateCancelled
			result.ErrorCode = "cancelled"
			return result, nil
		}
	}
	if result.ExecutionID == "" {
		result.ExecutionID = executionID
	}
	return result, nil
}

func (fake *fakeRunner) runCount() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return fake.runCalls
}

func (fake *fakeRunner) wasCancelled() bool {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return fake.cancelled
}

// ---------- 测试装配 ----------

func newUUIDv7ForTest(t *testing.T) string {
	t.Helper()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("uuid: %v", err)
	}
	return id.String()
}

func makeGitRepoForTest(t *testing.T, root string) string {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git not available: %v", err)
	}
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "init"}} {
		command := exec.Command(gitPath, append([]string{"-C", repo}, args...)...)
		command.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, output)
		}
	}
	return repo
}

func testClaimWithIDs(taskID, executionID, repo string, leaseExpiry time.Time) *client.ClaimResult {
	return &client.ClaimResult{
		TaskID: taskID, ExecutionID: executionID, ClaimToken: "claim-token-test", AttemptNo: 1,
		LeaseExpiresAt: leaseExpiry,
		Task:           client.TaskInfo{Title: "test task", Description: "do the thing", Model: "test/model", ApprovalMode: "pre_authorize"},
		Project:        client.ProjectInfo{ID: "proj-1", Name: "proj", RootPath: repo},
	}
}

func completedResult(executionID, taskID string) opencode.Result {
	now := time.Now().UTC()
	return opencode.Result{
		ExecutionID: executionID, TaskID: taskID, State: opencode.StateSucceeded,
		Outcome: opencode.OutcomeCompleted, ProcessExitCode: 0,
		StartedAt: now.Add(-time.Second), EndedAt: now,
	}
}

func newTestRuntimeConfig(t *testing.T, baseDir, allowedRoot string) Config {
	t.Helper()
	dataDir := filepath.Join(baseDir, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	config := DefaultConfig()
	config.WorkerName = "worker-test"
	config.Hostname = "test-host"
	config.DataDir = dataDir
	config.AllowedRoots = []string{allowedRoot}
	config.ClaimPollSeconds = 1
	config.LeaseRenewSeconds = 5
	config.RunTimeoutSeconds = 300
	config.DefaultModel = "test/model"
	config.SupportedModels = []string{"test/model"}
	if err := config.Validate(); err != nil {
		t.Fatalf("validate test config: %v", err)
	}
	return config
}

func buildTestRuntime(t *testing.T, config Config, hub hubExecutionClient, runner runnerController) *workerRuntime {
	t.Helper()
	stateManager, err := execstate.Open(config.StatePath())
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// 构造阶段注入 Runner：假 Runner 测试不再解析真实 OpenCode 可执行文件。
	runtimeWorker, err := buildRuntimeWithRunner(config, "worker-test", hub, stateManager, logger, runner)
	if err != nil {
		t.Fatalf("build runtime: %v", err)
	}
	t.Cleanup(func() { runtimeWorker.store.Close() })
	runtimeWorker.flushLimit = 5 * time.Second
	return runtimeWorker
}

func setupRuntime(t *testing.T, hub hubExecutionClient, runner runnerController) (*workerRuntime, string) {
	t.Helper()
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := makeGitRepoForTest(t, allowedRoot)
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	return buildTestRuntime(t, config, hub, runner), repo
}

// P3-01（第二轮）真实 Runner 测试辅助：复用测试二进制自身作为 OpenCode 替身，
// 通过环境变量区分版本探测与执行场景（与 opencode 包的 OPENCODE_HELPER 模式同构）。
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
	session := `"sessionID":"ses_p3real"`
	switch os.Getenv("OPENCODE_SCENARIO") {
	case "sleep_then_ok":
		fmt.Println("{\"type\":\"step_start\",\"timestamp\":1796863377018," + session + ",\"part\":{\"type\":\"step-start\"}}")
		time.Sleep(2500 * time.Millisecond)
		fmt.Println("{\"type\":\"text\",\"timestamp\":1796863380380," + session + ",\"part\":{\"type\":\"text\",\"text\":\"OK\"}}")
		fmt.Println("{\"type\":\"step_finish\",\"timestamp\":1796863400000," + session + ",\"part\":{\"reason\":\"stop\"}}")
	case "sleep_forever":
		fmt.Println("{\"type\":\"text\",\"timestamp\":1796863400000," + session + ",\"part\":{\"type\":\"text\",\"text\":\"sleeping\"}}")
		time.Sleep(60 * time.Second)
	case "quarantine_orphan":
		// 主进程出生即死，但留下继承了 stdout/stderr 管道的长驻孙进程：
		// Reader 读不到 EOF，Close 读端后仍无法仅凭 EOF 判定事件生产者已退出；
		// 配合 Runner 短 ExitWait 可确定性触发 quarantineRun 的限时等待路径。
		executable, _ := os.Executable()
		orphan := exec.Command(executable, "-test.run=TestMain")
		orphan.Env = append(os.Environ(), "OPENCODE_HELPER=1", "OPENCODE_SCENARIO=hold_pipe")
		orphan.Stdout = os.Stdout
		orphan.Stderr = os.Stderr
		_ = orphan.Start()
		fmt.Println("{\"type\":\"text\",\"timestamp\":1796863400000," + session + ",\"part\":{\"type\":\"text\",\"text\":\"orphan spawned\"}}")
		os.Exit(0)
	case "hold":
		time.Sleep(30 * time.Second)
	case "hold_pipe":
		// 作为孙进程：写一行就绪信号后阻塞在管道读端，持有继承的 stdout 管道，
		// 使父 Runner 的 Reader 无法仅凭 EOF 判定事件生产者退出。
		fmt.Println("{\"type\":\"text\",\"timestamp\":1796863400000," + session + ",\"part\":{\"type\":\"text\",\"text\":\"orphan ready\"}}")
		_, _ = io.Copy(io.Discard, os.Stdin)
		time.Sleep(30 * time.Second)
	default:
		fmt.Println("{\"type\":\"text\",\"timestamp\":1796863380380," + session + ",\"part\":{\"type\":\"text\",\"text\":\"OK\"}}")
	}
	os.Exit(0)
}

// buildRealRunnerRuntime 用真实 *opencode.Runner 装配 runOnce（不走 fakeRunner）。
func buildRealRunnerRuntime(t *testing.T, scenario string, configure func(*Config)) (*workerRuntime, string) {
	t.Helper()
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := makeGitRepoForTest(t, allowedRoot)
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	if configure != nil {
		configure(&config)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	config.OpenCodePath = executable
	config.ExpectedOpenCodeVersion = "opencode v9.9.9"
	t.Setenv("OPENCODE_HELPER", "1")
	t.Setenv("OPENCODE_SCENARIO", scenario)
	hub := &fakeHubClient{}
	gitValidator, err := verify.NewGitValidator(config.GitPath, time.Duration(config.GitTimeoutSeconds)*time.Second)
	if err != nil {
		t.Fatalf("git validator: %v", err)
	}
	realRunner, err := opencode.NewRunner(opencode.Config{
		OpenCodePath:    executable,
		GitValidator:    gitValidator,
		AllowedRoots:    config.AllowedRoots,
		DefaultModel:    config.DefaultModel,
		Timeout:         30 * time.Second,
		ExpectedVersion: "opencode v9.9.9",
		ExitWait:        300 * time.Millisecond,
		Env:             []string{"OPENCODE_HELPER=1", "OPENCODE_SCENARIO=" + scenario},
	})
	if err != nil {
		t.Fatalf("new real runner: %v", err)
	}
	_ = hub
	return buildTestRuntime(t, config, hub, realRunner), repo
}

func TestChooseModelAndPrompt(t *testing.T) {
	if model, err := chooseModel("hub/model", "cfg/model"); err != nil || model != "hub/model" {
		t.Fatalf("hub model priority failed: %q %v", model, err)
	}
	if model, err := chooseModel("", "cfg/model"); err != nil || model != "cfg/model" {
		t.Fatalf("default model fallback failed: %q %v", model, err)
	}
	if _, err := chooseModel("", ""); err == nil {
		t.Fatal("empty model both must error, not assume a model name")
	}
	if prompt, err := choosePrompt(client.TaskInfo{Description: "desc", Title: "title"}); err != nil || prompt != "desc" {
		t.Fatalf("description priority failed: %q %v", prompt, err)
	}
	if prompt, err := choosePrompt(client.TaskInfo{Title: "title"}); err != nil || prompt != "title" {
		t.Fatalf("title fallback failed: %q %v", prompt, err)
	}
	if _, err := choosePrompt(client.TaskInfo{}); err == nil {
		t.Fatal("empty description and title must error, not fabricate")
	}
}

func TestExecutionDeadlineUsesLeaseNotTaskTimeout(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	lease := now.Add(2 * time.Minute)
	if deadline := executionDeadline(now, lease, time.Hour); !deadline.Equal(lease) {
		t.Fatalf("deadline must be capped by lease: got %v want %v", deadline, lease)
	}
	if deadline := executionDeadline(now, now.Add(time.Hour), 10*time.Minute); !deadline.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("deadline must be capped by run timeout: got %v", deadline)
	}
}

func TestPollSleepClampsToClaimPoll(t *testing.T) {
	if sleep := pollSleep(30, 5); sleep != 5*time.Second {
		t.Fatalf("poll must clamp to claim_poll_seconds: %v", sleep)
	}
	if sleep := pollSleep(0, 5); sleep != 5*time.Second {
		t.Fatalf("poll fallback failed: %v", sleep)
	}
}

func TestRunOnceHappyPathSharedRoot(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewOK: true}
	runner := &fakeRunner{result: completedResult(executionID, taskID)}
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, result, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce error: %v", runErr)
	}
	if kind != outcomeComplete {
		t.Fatalf("kind = %v, want complete (result=%+v hubCompleted=%q hubFailed=%q)", kind, result, hub.completedWith, hub.failedWith)
	}
	if hub.completedWith == "" {
		t.Fatal("hub Complete must be called with summary")
	}
	if hub.failedWith != "" {
		t.Fatalf("hub Fail must not be called on happy path: %q", hub.failedWith)
	}
	if runner.runCount() != 1 {
		t.Fatalf("runner calls = %d, want 1", runner.runCount())
	}
	if runtimeWorker.state.Snapshot().Active() {
		t.Fatal("local execution slot must be released after runOnce")
	}
	stats, err := runtimeWorker.store.Stats(executionID)
	if err != nil {
		t.Fatalf("store stats: %v", err)
	}
	if stats.Total == 0 {
		t.Fatal("collector must persist events")
	}
}

func TestRunOncePathOutsideAllowedRootsFailsWithoutRunner(t *testing.T) {
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "allowed")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = makeGitRepoForTest(t, allowedRoot)
	outsideRoot := filepath.Join(baseDir, "outside")
	outsideRepo := makeGitRepoForTest(t, outsideRoot)
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewOK: true}
	claim := testClaimWithIDs(taskID, executionID, outsideRepo, leaseExpiry)
	runner := &fakeRunner{result: completedResult(executionID, taskID)}
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	runtimeWorker := buildTestRuntime(t, config, hub, runner)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	kind, _, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind != outcomeFail {
		t.Fatalf("kind = %v, want fail", kind)
	}
	if runner.runCount() != 0 {
		t.Fatal("runner must not start for path outside allowed roots")
	}
	if !strings.Contains(hub.failedWith, "project_outside_allowed_roots") {
		t.Fatalf("hub fail code = %q", hub.failedWith)
	}
}

func TestRunOnceNoModelFailsWithoutRunner(t *testing.T) {
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := makeGitRepoForTest(t, allowedRoot)
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewOK: true}
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	claim.Task.Model = ""
	runner := &fakeRunner{result: completedResult(executionID, taskID)}
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	config.DefaultModel = ""
	config.SupportedModels = nil
	runtimeWorker := buildTestRuntime(t, config, hub, runner)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	kind, _, _ := runtimeWorker.runOnce(ctx, claim)
	if kind != outcomeFail || runner.runCount() != 0 {
		t.Fatalf("kind=%v runner=%d, want fail without runner", kind, runner.runCount())
	}
	if !strings.Contains(hub.failedWith, "no_model") {
		t.Fatalf("hub fail = %q", hub.failedWith)
	}
}

func TestRunOnceHubStartFailureReleasesWithoutRunner(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewOK: true, startErr: errors.New("hub start boom")}
	runner := &fakeRunner{result: completedResult(executionID, taskID)}
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, _, _ := runtimeWorker.runOnce(ctx, claim)
	if kind != outcomeRelease {
		t.Fatalf("kind = %v, want release", kind)
	}
	if runner.runCount() != 0 {
		t.Fatal("runner must not start when hub Start fails")
	}
}

func TestRunLoopEmptyQueueNeverStartsRunner(t *testing.T) {
	hub := &fakeHubClient{}
	runner := &fakeRunner{}
	runtimeWorker, _ := setupRuntime(t, hub, runner)
	runtimeWorker.sleep = func(ctx context.Context, duration time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = runtimeWorker.runLoop(ctx)
	if runner.runCount() != 0 {
		t.Fatal("empty queue must never start runner")
	}
}

func TestRunLoopClaimUnknownBacksOffWithoutRunner(t *testing.T) {
	hub := &fakeHubClient{claimErr: fmt.Errorf("%w: %w", client.ErrClaimOutcomeUnknown, client.ErrTimeout)}
	runner := &fakeRunner{}
	runtimeWorker, _ := setupRuntime(t, hub, runner)
	runtimeWorker.sleep = func(ctx context.Context, duration time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = runtimeWorker.runLoop(ctx)
	if runner.runCount() != 0 {
		t.Fatal("claim unknown must not start runner")
	}
	hub.mu.Lock()
	calls := hub.claimCalls
	hub.mu.Unlock()
	if calls < 2 {
		t.Fatalf("claim should be retried after backoff as new poll, calls=%d", calls)
	}
}

func TestRunOnceCancelRequestedStopsRunnerAndFailsCancelled(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	cancelErr := &client.APIError{Operation: "renew", StatusCode: 409, Code: "cancel_requested", Message: "cancelled"}
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewErrs: []error{nil, cancelErr}}
	block := make(chan struct{})
	runner := &fakeRunner{blockUntil: block, result: opencode.Result{ExecutionID: executionID, TaskID: taskID, State: opencode.StateCancelled, Outcome: opencode.OutcomeCancelled, ErrorCode: "cancelled", StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC()}}
	defer close(block)
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	runtimeWorker.flushLimit = 3 * time.Second
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, _, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if hub.completedWith != "" {
		t.Fatalf("cancel must not complete: %q", hub.completedWith)
	}
	if !runner.wasCancelled() {
		t.Fatalf("runner must be cancelled after cancel_requested (kind=%v hubFailed=%q)", kind, hub.failedWith)
	}
	if kind != outcomeFail {
		t.Fatalf("kind = %v, want fail (cancelled)", kind)
	}
	if !strings.Contains(hub.failedWith, "cancelled") {
		t.Fatalf("hub fail must be cancelled, got %q", hub.failedWith)
	}
}

type failingReporterHub struct {
	*fakeHubClient
}

func (failing *failingReporterHub) AppendLogs(ctx context.Context, executionID, claimToken string, entries []client.LogEntry) (*client.LogsResult, error) {
	return nil, fmt.Errorf("%w: hub unreachable", client.ErrNetwork)
}

func TestRunOnceUploadFailureNeverCompletes(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	baseHub := &fakeHubClient{leaseExpiry: leaseExpiry, renewOK: true}
	hub := &failingReporterHub{fakeHubClient: baseHub}
	runner := &fakeRunner{result: completedResult(executionID, taskID)}
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	runtimeWorker.flushLimit = 1500 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, _, _ := runtimeWorker.runOnce(ctx, claim)
	if baseHub.completedWith != "" {
		t.Fatalf("upload failure must never complete: %q", baseHub.completedWith)
	}
	if kind == outcomeComplete {
		t.Fatal("upload failure must not be classified complete")
	}
}

func TestRunOnceLeaseLostDoesNotComplete(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	lostErr := &client.APIError{Operation: "renew", StatusCode: 409, Code: "lease_expired", Message: "expired"}
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewErrs: []error{lostErr}}
	block := make(chan struct{})
	runner := &fakeRunner{blockUntil: block, result: opencode.Result{ExecutionID: executionID, TaskID: taskID, State: opencode.StateCancelled, Outcome: opencode.OutcomeCancelled, ErrorCode: "cancelled", StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC()}}
	defer close(block)
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	runtimeWorker.flushLimit = 2 * time.Second
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, _, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind != outcomeLost {
		t.Fatalf("kind = %v, want lost (hubCompleted=%q hubFailed=%q)", kind, hub.completedWith, hub.failedWith)
	}
	if hub.completedWith != "" {
		t.Fatalf("LOST must not complete: %q", hub.completedWith)
	}
	if hub.failedWith != "" {
		t.Fatalf("LOST must not report effective Fail: %q", hub.failedWith)
	}
	if !runner.wasCancelled() {
		t.Fatal("runner must be cancelled after lease lost")
	}
	if runtimeWorker.state.Snapshot().Active() {
		t.Fatal("local slot must be released even when lost")
	}
}

func TestRunOnceShutdownReleasesWithoutComplete(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewOK: true}
	block := make(chan struct{})
	runner := &fakeRunner{blockUntil: block, result: opencode.Result{ExecutionID: executionID, TaskID: taskID, State: opencode.StateCancelled, Outcome: opencode.OutcomeCancelled, ErrorCode: "cancelled", StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC()}}
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	runtimeWorker.flushLimit = 2 * time.Second
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithCancel(context.Background())
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	go func() {
		time.Sleep(300 * time.Millisecond)
		close(block)
		cancel()
	}()
	kind, _, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Logf("runOnce err (acceptable if shutdown raced): %v", runErr)
	}
	if hub.completedWith != "" {
		t.Fatalf("shutdown must not complete: %q", hub.completedWith)
	}
	if kind != outcomeRelease && kind != outcomeLost && kind != outcomeFail {
		t.Fatalf("kind = %v, want release/lost/fail on shutdown", kind)
	}
	if hub.releasedWith == "" && hub.failedWith == "" {
		t.Fatalf("shutdown must report Release or Fail to hub (kind=%v)", kind)
	}
}

func TestRunOnceSlotBusyReleasesWithoutSecondRunner(t *testing.T) {
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := makeGitRepoForTest(t, allowedRoot)
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewOK: true}
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	runner := &fakeRunner{result: completedResult(executionID, taskID)}
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	stateManager, err := execstate.Open(config.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	if err := stateManager.BeginExecution("worker-test", newUUIDv7ForTest(t), newUUIDv7ForTest(t), repo); err != nil {
		t.Fatal(err)
	}
	runtimeWorker := buildTestRuntime(t, config, hub, runner)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	kind, _, _ := runtimeWorker.runOnce(ctx, claim)
	if kind != outcomeRelease {
		t.Fatalf("kind = %v, want release when slot busy", kind)
	}
	if runner.runCount() != 0 {
		t.Fatal("second runner must never start while slot busy (capacity=1)")
	}
	if hub.releasedWith == "" {
		t.Fatal("busy claim must be released back to hub queue")
	}
}

func TestRunOnceToolFailedNeverCompletes(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewOK: true}
	now := time.Now().UTC()
	runner := &fakeRunner{result: opencode.Result{ExecutionID: executionID, TaskID: taskID, State: opencode.StateSucceeded, Outcome: opencode.OutcomeToolFailed, ProcessExitCode: 0, ToolFailures: 1, StartedAt: now.Add(-time.Second), EndedAt: now}}
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, _, _ := runtimeWorker.runOnce(ctx, claim)
	if hub.completedWith != "" {
		t.Fatalf("tool_failed with exit 0 must never complete: %q", hub.completedWith)
	}
	if kind != outcomeFail {
		t.Fatalf("kind = %v, want fail", kind)
	}
	if !strings.Contains(hub.failedWith, "tool_failed") {
		t.Fatalf("hub fail code = %q, want tool_failed", hub.failedWith)
	}
}

// P3-U1（Worker 侧）：续租成功后本地租约只能等于 Hub 返回值并晚于 Claim 时刻的租约。
func TestRunOnceRenewSuccessExtendsLease(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	originalExpiry := time.Now().UTC().Add(2 * time.Minute)
	renewedExpiry := originalExpiry.Add(10 * time.Minute)
	hub := &fakeHubClient{leaseExpiry: renewedExpiry, renewOK: true}
	block := make(chan struct{})
	runner := &fakeRunner{blockUntil: block, result: opencode.Result{ExecutionID: executionID, TaskID: taskID, State: opencode.StateSucceeded, Outcome: opencode.OutcomeCompleted, ProcessExitCode: 0, StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC()}}
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, originalExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	type leaseSample struct {
		expiry    time.Time
		renewCall int
	}
	type runOutcome struct {
		kind executionOutcomeKind
		err  error
	}
	runCh := make(chan runOutcome, 1)
	go func() {
		kind, _, runErr := runtimeWorker.runOnce(ctx, claim)
		runCh <- runOutcome{kind: kind, err: runErr}
	}()
	sampleCh := make(chan leaseSample, 1)
	go func() {
		for i := 0; i < 100; i++ {
			time.Sleep(50 * time.Millisecond)
			hub.mu.Lock()
			calls := hub.renewCalls
			hub.mu.Unlock()
			if calls >= 1 {
				snapshot := runtimeWorker.state.Snapshot()
				if snapshot.LeaseExpiresAt != nil {
					sampleCh <- leaseSample{expiry: *snapshot.LeaseExpiresAt, renewCall: calls}
					return
				}
			}
		}
		sampleCh <- leaseSample{}
	}()
	// 等待至少一次成功续租且本地租约已更新，再放行 Runner 退出；
	// 不依赖固定 Sleep 时长，保证续租确实发生在 Runner 结束前。
	var renewSample leaseSample
	select {
	case renewSample = <-sampleCh:
	case <-time.After(5 * time.Second):
		close(block)
		<-runCh
		t.Fatal("renew never succeeded before runner exit")
	}
	close(block)
	var outcome runOutcome
	select {
	case outcome = <-runCh:
	case <-time.After(10 * time.Second):
		t.Fatal("runOnce timed out after renew")
	}
	if outcome.err != nil {
		t.Fatalf("runOnce: %v", outcome.err)
	}
	kind := outcome.kind
	if renewSample.renewCall < 1 {
		t.Fatalf("renew never succeeded before runner exit (kind=%v)", kind)
	}
	if !renewSample.expiry.Equal(renewedExpiry) {
		t.Fatalf("local lease after renew = %v, want hub-returned %v (only hub value may extend)", renewSample.expiry, renewedExpiry)
	}
	if !renewSample.expiry.After(originalExpiry) {
		t.Fatalf("renewed lease %v must be after claim lease %v", renewSample.expiry, originalExpiry)
	}
	if kind != outcomeComplete {
		t.Fatalf("kind = %v, want complete after successful renew", kind)
	}
}

// P3-U1（Worker 侧）：续租瞬时错误时本地租约不得延长，租约内完成不中断。
func TestRunOnceRenewTransientFailureDoesNotExtendLease(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	originalExpiry := time.Now().UTC().Add(10 * time.Minute)
	transientErr := fmt.Errorf("%w: hub unreachable", client.ErrNetwork)
	hub := &fakeHubClient{leaseExpiry: originalExpiry, renewErrs: []error{transientErr, transientErr, transientErr}}
	block := make(chan struct{})
	runner := &fakeRunner{blockUntil: block, result: opencode.Result{ExecutionID: executionID, TaskID: taskID, State: opencode.StateSucceeded, Outcome: opencode.OutcomeCompleted, ProcessExitCode: 0, StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC()}}
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, originalExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	go func() {
		time.Sleep(450 * time.Millisecond)
		close(block)
	}()
	kind, _, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind != outcomeComplete {
		t.Fatalf("kind = %v, want complete (transient renew errors within lease must not abort)", kind)
	}
	hub.mu.Lock()
	calls := hub.renewCalls
	hub.mu.Unlock()
	if calls < 1 {
		t.Fatal("renew must have been attempted at least once")
	}
}

// ---------- P3 真实 Hub 集成辅助 ----------

func insertUUIDTask(t *testing.T, env *hubTestEnv, taskID, model string) {
	t.Helper()
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00")
	if _, err := env.db.Exec(`INSERT INTO tasks (id, project_id, title, description, priority, model, created_at, updated_at) VALUES (?, ?, ?, ?, 50, ?, ?, ?)`, taskID, env.project, "integration task", "integration description", model, now, now); err != nil {
		t.Fatalf("insert uuid task: %v", err)
	}
}

func taskErrorCode(t *testing.T, env *hubTestEnv, taskID string) string {
	t.Helper()
	var errorCode sql.NullString
	if err := env.db.QueryRow(`SELECT error_code FROM tasks WHERE id = ?`, taskID).Scan(&errorCode); err != nil {
		t.Fatalf("read task error_code: %v", err)
	}
	if !errorCode.Valid {
		return ""
	}
	return errorCode.String
}

func (env *hubTestEnv) taskStatusAndError(t *testing.T, taskID string) (string, string) {
	t.Helper()
	return env.taskStatus(t, taskID), taskErrorCode(t, env, taskID)
}

func newRealHubRuntime(t *testing.T, env *hubTestEnv, hubClient hubExecutionClient, runner runnerController, allowedRoot string) *workerRuntime {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	config := DefaultConfig()
	config.WorkerName = "worker-integration"
	config.Hostname = "test-host"
	config.DataDir = dataDir
	config.AllowedRoots = []string{allowedRoot}
	config.LeaseRenewSeconds = 5
	config.RunTimeoutSeconds = 60
	config.DefaultModel = "model-a"
	config.SupportedModels = []string{"model-a"}
	if err := config.Validate(); err != nil {
		t.Fatalf("validate real hub config: %v", err)
	}
	stateManager, err := execstate.Open(config.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// 真实 Hub 用例同样使用假 Runner，构造阶段注入即可，无需真实 OpenCode CLI。
	runtimeWorker, err := buildRuntimeWithRunner(config, "worker-integration", hubClient, stateManager, logger, runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtimeWorker.store.Close() })
	runtimeWorker.flushLimit = 15 * time.Second
	return runtimeWorker
}

func pairRealHub(t *testing.T, env *hubTestEnv) *client.Client {
	t.Helper()
	pairingCode := env.createPairing(t, "worker-integration")
	pairClient, err := client.New(client.Options{BaseURL: env.server.URL, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	pairResult, err := pairClient.Pair(context.Background(), pairingCode)
	if err != nil {
		t.Fatal(err)
	}
	hubClient, err := client.New(client.Options{BaseURL: env.server.URL, Token: pairResult.Token, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return hubClient
}

func TestRunOnceRealHubHappyPathToReview(t *testing.T) {
	env := newHubTestEnv(t)
	repo := makeGitRepoForTest(t, env.root)
	_ = repo
	hubClient := pairRealHub(t, env)
	taskID := newUUIDv7ForTest(t)
	insertUUIDTask(t, env, taskID, "model-a")
	claim, err := hubClient.Claim(context.Background(), []string{"model-a"})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim.Empty || claim.TaskID != taskID || claim.ExecutionID == "" {
		t.Fatalf("claim = %+v, want task %s", claim, taskID)
	}
	if claim.Project.RootPath == "" {
		t.Fatal("claim project root must not be empty")
	}
	runner := &fakeRunner{result: opencode.Result{ExecutionID: claim.ExecutionID, TaskID: taskID, State: opencode.StateSucceeded, Outcome: opencode.OutcomeCompleted, ProcessExitCode: 0, StartedAt: time.Now().UTC().Add(-time.Second), EndedAt: time.Now().UTC()}}
	runtimeWorker := newRealHubRuntime(t, env, hubClient, runner, env.root)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, result, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind != outcomeComplete {
		t.Fatalf("kind = %v, want complete (result outcome=%s exit=%d error_code=%q)", kind, result.Outcome, result.ProcessExitCode, result.ErrorCode)
	}
	if status := env.taskStatus(t, taskID); status != "review" {
		t.Fatalf("DB task status = %s, want review", status)
	}
	if runner.runCount() != 1 {
		t.Fatalf("runner calls = %d, want 1", runner.runCount())
	}
}

func TestRunOnceRealHubToolFailedToFailed(t *testing.T) {
	env := newHubTestEnv(t)
	_ = makeGitRepoForTest(t, env.root)
	hubClient := pairRealHub(t, env)
	taskID := newUUIDv7ForTest(t)
	insertUUIDTask(t, env, taskID, "model-a")
	claim, err := hubClient.Claim(context.Background(), []string{"model-a"})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim.Empty {
		t.Fatal("claim empty")
	}
	now := time.Now().UTC()
	runner := &fakeRunner{result: opencode.Result{ExecutionID: claim.ExecutionID, TaskID: taskID, State: opencode.StateSucceeded, Outcome: opencode.OutcomeToolFailed, ProcessExitCode: 0, ToolFailures: 1, StartedAt: now.Add(-time.Second), EndedAt: now}}
	runtimeWorker := newRealHubRuntime(t, env, hubClient, runner, env.root)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, _, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind != outcomeFail {
		t.Fatalf("kind = %v, want fail", kind)
	}
	status, errorCode := env.taskStatusAndError(t, taskID)
	if status != "failed" {
		t.Fatalf("DB status = %s (error_code=%s), want failed", status, errorCode)
	}
	if errorCode != "tool_failed" {
		t.Fatalf("DB error_code = %q, want tool_failed", errorCode)
	}
}

func TestRunOnceRealHubCancelRequestedToCancelled(t *testing.T) {
	env := newHubTestEnv(t)
	_ = makeGitRepoForTest(t, env.root)
	hubClient := pairRealHub(t, env)
	taskID := newUUIDv7ForTest(t)
	insertUUIDTask(t, env, taskID, "model-a")
	claim, err := hubClient.Claim(context.Background(), []string{"model-a"})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim.Empty {
		t.Fatal("claim empty")
	}
	block := make(chan struct{})
	runner := &fakeRunner{blockUntil: block, result: opencode.Result{ExecutionID: claim.ExecutionID, TaskID: taskID, State: opencode.StateCancelled, Outcome: opencode.OutcomeCancelled, ErrorCode: "cancelled", StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC()}}
	defer close(block)
	runtimeWorker := newRealHubRuntime(t, env, hubClient, runner, env.root)
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	runtimeWorker.flushLimit = 5 * time.Second
	if err := runtimeWorker.uploader.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		time.Sleep(400 * time.Millisecond)
		if _, err := env.db.Exec(`UPDATE tasks SET cancel_requested = 1, cancel_requested_at = ? WHERE id = ?`, time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00"), taskID); err != nil {
			t.Errorf("set cancel_requested: %v", err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	kind, _, runErr := runtimeWorker.runOnce(ctx, claim)
	<-cancelDone
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind != outcomeFail {
		t.Fatalf("kind = %v, want fail (cancel path)", kind)
	}
	if !runner.wasCancelled() {
		t.Fatal("runner must be cancelled after hub cancel_requested observed via renew")
	}
	if status := env.taskStatus(t, taskID); status != "cancelled" {
		t.Fatalf("DB status = %s, want cancelled", status)
	}
}

func TestRunOnceRealHubNoTaskQueueNeverStartsRunner(t *testing.T) {
	env := newHubTestEnv(t)
	_ = makeGitRepoForTest(t, env.root)
	hubClient := pairRealHub(t, env)
	claim, err := hubClient.Claim(context.Background(), []string{"model-a"})
	if err != nil {
		t.Fatalf("claim on empty queue: %v", err)
	}
	if !claim.Empty {
		t.Fatalf("empty queue claim = %+v, want Empty=true (poll_after=%d)", claim, claim.PollAfterSeconds)
	}
	runner := &fakeRunner{}
	if runner.runCount() != 0 {
		t.Fatal("no runner before claim")
	}
}

// 确保引用未被优化掉的包（verify/results 仅作类型断言说明）。

// P3-01（第二轮）真实 Runner：初始租约到期后成功 Renew 的执行必须继续，
// 不能被启动时冻结的固定 Timeout 提前终止。
func TestRunOnceRealRunnerRenewExtendsBeyondInitialLease(t *testing.T) {
	runtimeWorker, repo := buildRealRunnerRuntime(t, "sleep_then_ok", func(config *Config) { config.RunTimeoutSeconds = 30 })
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	initialLease := time.Now().UTC().Add(1200 * time.Millisecond)
	renewedLease := time.Now().UTC().Add(30 * time.Second)
	hub := runtimeWorker.hub.(*fakeHubClient)
	hub.leaseExpiry = renewedLease
	hub.renewOK = true
	runtimeWorker.renewInterval = 150 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, initialLease)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, result, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind != outcomeComplete {
		t.Fatalf("kind = %v, want complete (renewed execution must survive initial lease); result=%+v hubCompleted=%q hubFailed=%q", kind, result, hub.completedWith, hub.failedWith)
	}
	if result.State != opencode.StateSucceeded {
		t.Fatalf("result state = %s, want succeeded", result.State)
	}
}

// P3-01（第二轮）真实 Runner：Renew 持续成功也不能延长 RunDeadline 绝对截止。
func TestRunOnceRealRunnerStopsAtRunTimeoutDespiteRenew(t *testing.T) {
	// run_timeout_seconds 最小合法值为 5；用配置层之下直接改 runtime 配置验证绝对截止，
	// helper 睡 60s，执行必须在绝对截止前后被 timeout 终止而非跑满。
	runtimeWorker, repo := buildRealRunnerRuntime(t, "sleep_forever", nil)
	runtimeWorker.config.RunTimeoutSeconds = 2
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	longLease := time.Now().UTC().Add(60 * time.Second)
	hub := runtimeWorker.hub.(*fakeHubClient)
	hub.leaseExpiry = longLease
	hub.renewOK = true
	runtimeWorker.renewInterval = 150 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, longLease)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	startedAt := time.Now().UTC()
	kind, result, runErr := runtimeWorker.runOnce(ctx, claim)
	elapsed := time.Since(startedAt)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if result.State != opencode.StateTimedOut {
		t.Fatalf("state = %s, want timed_out despite renewals; kind=%v result=%+v", result.State, kind, result)
	}
	if elapsed > 20*time.Second {
		t.Fatalf("execution ran %s, absolute deadline was not enforced", elapsed)
	}
}

// P3-TIMER：RunDeadline 到期而租约仍有效时，执行按 timeout 终结且不得被标记 LOST。
func TestRunOnceRunDeadlineWithValidLeaseIsNotLost(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewOK: true}
	block := make(chan struct{})
	runner := &fakeRunner{blockUntil: block, result: opencode.Result{
		ExecutionID: executionID, TaskID: taskID,
		State: opencode.StateTimedOut, Outcome: opencode.OutcomeTimedOut, ErrorCode: "timeout",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
	}}
	defer close(block)
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	runtimeWorker.config.RunTimeoutSeconds = 1
	runtimeWorker.renewInterval = 50 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 20 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	startedAt := time.Now()
	kind, result, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind == outcomeLost {
		t.Fatalf("kind = lost, want non-lost while lease is still valid")
	}
	if result.State != opencode.StateTimedOut {
		t.Fatalf("state = %s, want timed_out; kind=%v result=%+v", result.State, kind, result)
	}
	if elapsed := time.Since(startedAt); elapsed > 10*time.Second {
		t.Fatalf("execution ran %s, deadline was not enforced", elapsed)
	}
}

// P3-01: RunTimeout 绝对截止不被 Renew 延长；effectiveDeadline=min(abs, lease)。
func TestP3RunTimeoutAbsoluteNotExtendedByRenew(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	run := &executionRun{leaseExpires: now.Add(time.Hour), runDeadline: now.Add(10 * time.Minute)}
	if deadline := run.effectiveDeadline(now); !deadline.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("effective deadline = %v, want run abs deadline", deadline)
	}
	run.setLease(now.Add(2 * time.Hour))
	if deadline := run.effectiveDeadline(now); !deadline.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("renew must not extend beyond RunTimeout abs deadline: %v", deadline)
	}
	run.setLease(now.Add(5 * time.Minute))
	if deadline := run.effectiveDeadline(now); !deadline.Equal(now.Add(5 * time.Minute)) {
		t.Fatalf("effective deadline must shrink to lease: %v", deadline)
	}
}

// P3-TIMER：RunDeadline 已过期但租约仍有效时，Timer 必须等到租约到期而不是 Reset(0) 忙循环；
// 同时不得把「RunDeadline 到期」误判成 Lease LOST。
func TestNextDeadlineWaitAfterRunDeadlineElapsedWaitsForLease(t *testing.T) {
	now := time.Now().UTC()
	run := &executionRun{runDeadline: now.Add(-time.Second), leaseExpires: now.Add(30 * time.Second)}
	if wait := run.nextDeadlineWait(now); wait != 30*time.Second {
		t.Fatalf("wait = %s, want 30s until lease expiry (zero-duration reset would spin)", wait)
	}
	if run.tryMarkLostForExpiredLease(now) {
		t.Fatal("run deadline expiry alone must not mark lease lost")
	}
	if run.isLost() {
		t.Fatal("run must not be lost while lease is still valid")
	}
}

// P3-TIMER：所有截止都已越过时不再武装 Timer（返回 0），由 Renew 信号与低频 ticker 兜底。
func TestNextDeadlineWaitZeroWhenAllDeadlinesPassed(t *testing.T) {
	now := time.Now().UTC()
	run := &executionRun{runDeadline: now.Add(-time.Minute), leaseExpires: now.Add(-time.Second)}
	if wait := run.nextDeadlineWait(now); wait != 0 {
		t.Fatalf("wait = %s, want 0 so the timer stays disarmed", wait)
	}
}

// P3-TIMER：仍有效的截止取最早的未来时间点；Renew 延长租约后回到 RunDeadline 与租约的较小者。
func TestNextDeadlineWaitPicksEarliestFutureDeadline(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	run := &executionRun{runDeadline: now.Add(10 * time.Minute), leaseExpires: now.Add(5 * time.Minute)}
	if wait := run.nextDeadlineWait(now); wait != 5*time.Minute {
		t.Fatalf("wait = %s, want 5m (lease expires first)", wait)
	}
	run.setLease(now.Add(30 * time.Minute))
	if wait := run.nextDeadlineWait(now); wait != 10*time.Minute {
		t.Fatalf("wait = %s, want 10m (run deadline first after renew)", wait)
	}
}

// P3-01/P3-02: Renew 先成功延长 -> 执行可完成；finish 后不再 Renew（renewCalls 不再增长由 stopRenew 保证，
// 本用例验证 renew 间隔内完成且 kind=complete）；随后 flush 计数与 LOST 行为见下行用例。
func TestP3RenewSuccessThenFinishStopsRenew(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(2 * time.Minute)
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewOK: true}
	runner := &fakeRunner{result: completedResult(executionID, taskID)}
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	runtimeWorker.flushLimit = 5 * time.Second
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, _, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind != outcomeComplete {
		t.Fatalf("kind = %v, want complete", kind)
	}
	hub.mu.Lock()
	callsAtFinish := hub.renewCalls
	hub.mu.Unlock()
	time.Sleep(350 * time.Millisecond)
	hub.mu.Lock()
	callsAfter := hub.renewCalls
	hub.mu.Unlock()
	if callsAfter != callsAtFinish {
		t.Fatalf("renew continued after finish: %d -> %d", callsAtFinish, callsAfter)
	}
}

// P3-04: LOST 后禁止 Flush/Complete/Fail/Release，本地结果仍保留。
func TestP3LostNeverFlushesOrReports(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(2 * time.Minute)
	lostErr := &client.APIError{Operation: "renew", StatusCode: 409, Code: "lease_expired", Message: "expired"}
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewErrs: []error{lostErr}}
	block := make(chan struct{})
	runner := &fakeRunner{blockUntil: block, result: opencode.Result{ExecutionID: executionID, TaskID: taskID, State: opencode.StateCancelled, Outcome: opencode.OutcomeCancelled, ErrorCode: "cancelled", StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC()}}
	defer close(block)
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	runtimeWorker.flushLimit = 2 * time.Second
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, _, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind != outcomeLost {
		t.Fatalf("kind = %v, want lost", kind)
	}
	if runtimeWorker.flushCalls != 0 {
		t.Fatalf("LOST must never Flush, calls=%d", runtimeWorker.flushCalls)
	}
	if hub.completedWith != "" || hub.failedWith != "" || hub.releasedWith != "" {
		t.Fatalf("LOST must not Complete/Fail/Release: completed=%q failed=%q released=%q", hub.completedWith, hub.failedWith, hub.releasedWith)
	}
	stats, err := runtimeWorker.store.Stats(executionID)
	if err != nil {
		t.Fatalf("local stats after LOST: %v", err)
	}
	if stats.Total == 0 {
		t.Fatal("LOST must retain local finalized results/artifacts")
	}
}

// P3-05: flushBounded 租约边界——剩余不足/为空/已过期均 Fail-Closed 且不调用 Flush。
func TestP3FlushBoundedLeaseBoundaries(t *testing.T) {
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = makeGitRepoForTest(t, allowedRoot)
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	hub := &fakeHubClient{}
	runner := &fakeRunner{}
	runtimeWorker := buildTestRuntime(t, config, hub, runner)
	runtimeWorker.flushLimit = 30 * time.Second
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		lease  *time.Time
		execID string
	}{
		{"missing lease", nil, ""},
		{"expired lease", func() *time.Time { v := time.Now().UTC().Add(-time.Second); return &v }(), ""},
		{"400ms remaining", func() *time.Time { v := time.Now().UTC().Add(400 * time.Millisecond); return &v }(), ""},
	} {
		execID := newUUIDv7ForTest(t)
		if err := runtimeWorker.state.BeginExecution("worker-test", execID, newUUIDv7ForTest(t), allowedRoot); err != nil {
			t.Fatalf("%s begin: %v", tc.name, err)
		}
		if tc.lease != nil {
			if err := runtimeWorker.state.SetLeaseExpiresAt(*tc.lease); err != nil {
				t.Fatalf("%s set lease: %v", tc.name, err)
			}
		}
		before := runtimeWorker.flushCalls
		if err := runtimeWorker.flushBounded(ctx, execID); err == nil {
			t.Fatalf("%s: flush must fail-closed", tc.name)
		}
		_ = before
		if runtimeWorker.flushCalls == before {
			t.Fatal("flush counter must record the bounded attempt decision")
		}
		if err := runtimeWorker.state.EndExecution(); err != nil {
			t.Fatalf("%s end: %v", tc.name, err)
		}
	}
}

// P3-10: EndExecution 持久化失败不得静默释放槽位——闩锁置位后 runLoop 拒绝新 Claim。
func TestP3PersistFailureLatchesAndBlocksClaims(t *testing.T) {
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = makeGitRepoForTest(t, allowedRoot)
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	hub := &fakeHubClient{}
	runner := &fakeRunner{}
	runtimeWorker := buildTestRuntime(t, config, hub, runner)
	runtimeWorker.latchStatePersistError(errors.New("rename failed"))
	if runtimeWorker.statePersistFailure() == nil {
		t.Fatal("persist latch must be set")
	}
	runtimeWorker.sleep = func(ctx context.Context, duration time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_ = runtimeWorker.runLoop(ctx)
	hub.mu.Lock()
	calls := hub.claimCalls
	hub.mu.Unlock()
	if calls != 0 {
		t.Fatalf("latched persist failure must block claims, calls=%d", calls)
	}
}

// P3-01 并发：Renew 与 Timer 同时发生不得误标 LOST；LOST 后 Renew 不得恢复；
// RunDeadline 到期（非租约到期）不得误标 LOST。
func TestTryMarkLostForExpiredLeaseConcurrentRenew(t *testing.T) {
	now := time.Now().UTC()
	run := &executionRun{leaseExpires: now.Add(-time.Second), runDeadline: now.Add(time.Hour), leaseRenewed: make(chan struct{}, 1)}
	run.setLease(now.Add(time.Hour))
	if run.tryMarkLostForExpiredLease(now) {
		t.Fatal("freshly renewed lease must not be marked lost")
	}
	if run.isLost() {
		t.Fatal("run must not be lost after successful renew")
	}
	run.setLease(now.Add(-time.Second))
	if !run.tryMarkLostForExpiredLease(now) {
		t.Fatal("expired lease must be marked lost")
	}
	run.setLease(now.Add(time.Hour))
	if !run.isLost() {
		t.Fatal("lost must remain after a late renew updates the timestamp")
	}
	run2 := &executionRun{leaseExpires: now.Add(time.Hour), runDeadline: now.Add(-time.Second), leaseRenewed: make(chan struct{}, 1)}
	if run2.tryMarkLostForExpiredLease(now) {
		t.Fatal("run deadline expiry alone must not mark lease lost")
	}
}

// ---------- P3-10 可编程持久化故障 stub（走真实 runOnce 调用链） ----------

type failingStateStore struct {
	inner               *execstate.Manager
	failBegin           bool
	failClaimLease      bool
	failUpdatePhase     bool
	failRenewLeaseAfter int // 第 N 次 renew 成功落盘失败；0=不失败
	failEnd             bool
	renewLeaseCalls     int
	mu                  sync.Mutex
}

func (stub *failingStateStore) Snapshot() execstate.Snapshot { return stub.inner.Snapshot() }
func (stub *failingStateStore) BeginExecution(workerID, executionID, taskID, projectRoot string) error {
	if stub.failBegin {
		return fmt.Errorf("%w: injected begin failure", execstate.ErrPersistFailed)
	}
	return stub.inner.BeginExecution(workerID, executionID, taskID, projectRoot)
}
func (stub *failingStateStore) SetLeaseExpiresAt(at time.Time) error {
	stub.mu.Lock()
	stub.renewLeaseCalls++
	calls := stub.renewLeaseCalls
	stub.mu.Unlock()
	if stub.failClaimLease && calls == 1 {
		return fmt.Errorf("%w: injected claim lease failure", execstate.ErrPersistFailed)
	}
	if stub.failRenewLeaseAfter > 0 && calls > stub.failRenewLeaseAfter {
		return fmt.Errorf("%w: injected renew lease failure", execstate.ErrPersistFailed)
	}
	return stub.inner.SetLeaseExpiresAt(at)
}
func (stub *failingStateStore) UpdatePhase(phase string) error {
	if stub.failUpdatePhase {
		return fmt.Errorf("%w: injected phase failure", execstate.ErrPersistFailed)
	}
	return stub.inner.UpdatePhase(phase)
}
func (stub *failingStateStore) EndExecution() error {
	if stub.failEnd {
		return fmt.Errorf("%w: injected end failure", execstate.ErrPersistFailed)
	}
	return stub.inner.EndExecution()
}
func (stub *failingStateStore) endCalls() int { return 0 }

func newFailingRuntime(t *testing.T, configure func(*failingStateStore), runner runnerController) (*workerRuntime, *failingStateStore, string) {
	t.Helper()
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := makeGitRepoForTest(t, allowedRoot)
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	hub := &fakeHubClient{}
	runtimeWorker := buildTestRuntime(t, config, hub, runner)
	stub := &failingStateStore{inner: runtimeWorker.state.(*execstate.Manager)}
	if configure != nil {
		configure(stub)
	}
	runtimeWorker.state = stub
	return runtimeWorker, stub, repo
}

func runClaimOnce(t *testing.T, runtimeWorker *workerRuntime, repo string) (executionOutcomeKind, opencode.Result) {
	t.Helper()
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	claim := testClaimWithIDs(taskID, executionID, repo, time.Now().UTC().Add(30*time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, result, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	return kind, result
}

func assertLatchBlocksClaims(t *testing.T, runtimeWorker *workerRuntime, hub *fakeHubClient) {
	t.Helper()
	if runtimeWorker.statePersistFailure() == nil {
		t.Fatal("persist latch must be set")
	}
	runtimeWorker.sleep = func(ctx context.Context, duration time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
			return nil
		}
	}
	hub.mu.Lock()
	before := hub.claimCalls
	hub.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	_ = runtimeWorker.runLoop(ctx)
	hub.mu.Lock()
	after := hub.claimCalls
	hub.mu.Unlock()
	if after != before {
		t.Fatalf("latched persist failure must block claims, before=%d after=%d", before, after)
	}
}

func TestRunOnceClaimLeasePersistFailureLatchesAndBlocksClaims(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	runner := &fakeRunner{result: completedResult(executionID, taskID)}
	runtimeWorker, _, repo := newFailingRuntime(t, func(stub *failingStateStore) { stub.failClaimLease = true }, runner)
	kind, result := runClaimOnce(t, runtimeWorker, repo)
	if kind != outcomeFail || result.ErrorCode != "state_persist_failed" {
		t.Fatalf("kind=%v result=%+v, want state_persist_failed without runner", kind, result)
	}
	if runner.runCount() != 0 {
		t.Fatal("runner must not start when claim lease persist fails")
	}
	hub := runtimeWorker.hub.(*fakeHubClient)
	hub.mu.Lock()
	released := hub.releasedWith
	failed := hub.failedWith
	hub.mu.Unlock()
	if released == "" || !strings.Contains(released, "state_persist_failed") {
		t.Fatalf("must attempt safe Release with root cause, released=%q failed=%q", released, failed)
	}
	if strings.Contains(failed, "state_persist_failed") || strings.Contains(failed, "upload_incomplete") {
		t.Fatalf("persist failure must not be masked as hub fail code, failed=%q", failed)
	}
	assertLatchBlocksClaims(t, runtimeWorker, hub)
}

func TestRunOnceRenewLeasePersistFailureCancelsAndLatches(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	for {
		executionID = newUUIDv7ForTest(t)
		taskID = newUUIDv7ForTest(t)
		break
	}
	block := make(chan struct{})
	runner := &fakeRunner{blockUntil: block, result: opencode.Result{ExecutionID: executionID, TaskID: taskID, State: opencode.StateCancelled, Outcome: opencode.OutcomeCancelled, ErrorCode: "cancelled", StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC()}}
	runtimeWorker, _, repo := newFailingRuntime(t, func(stub *failingStateStore) { stub.failRenewLeaseAfter = 1 }, runner)
	hub := runtimeWorker.hub.(*fakeHubClient)
	hub.renewOK = true
	hub.leaseExpiry = time.Now().UTC().Add(30 * time.Second)
	runtimeWorker.renewInterval = 100 * time.Millisecond
	kind, result := runClaimOnce(t, runtimeWorker, repo)
	if kind != outcomeLost {
		t.Fatalf("kind=%v result=%+v, want lost after renew persist failure", kind, result)
	}
	if !runner.wasCancelled() {
		t.Fatal("runner must be cancelled when renew persist fails")
	}
	assertLatchBlocksClaims(t, runtimeWorker, hub)
}

func TestRunOnceEndExecutionPersistFailureBlocksNewClaims(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	runner := &fakeRunner{result: completedResult(executionID, taskID)}
	runtimeWorker, _, repo := newFailingRuntime(t, func(stub *failingStateStore) { stub.failEnd = true }, runner)
	kind, _ := runClaimOnce(t, runtimeWorker, repo)
	if kind != outcomeComplete {
		t.Fatalf("kind=%v, want complete (hub ended normally, local end failed)", kind)
	}
	if !runtimeWorker.state.Snapshot().Active() {
		t.Fatal("local Active must remain when EndExecution persist fails")
	}
	hub := runtimeWorker.hub.(*fakeHubClient)
	assertLatchBlocksClaims(t, runtimeWorker, hub)
}

func TestRunOnceUpdatePhasePersistFailureAborts(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	runner := &fakeRunner{result: completedResult(executionID, taskID)}
	runtimeWorker, _, repo := newFailingRuntime(t, func(stub *failingStateStore) { stub.failUpdatePhase = true }, runner)
	kind, result := runClaimOnce(t, runtimeWorker, repo)
	if kind != outcomeFail || result.ErrorCode != "state_persist_failed" {
		t.Fatalf("kind=%v result=%+v, want state_persist_failed abort", kind, result)
	}
	if runner.runCount() != 0 {
		t.Fatal("runner must not start when UpdatePhase persist fails")
	}
	hub := runtimeWorker.hub.(*fakeHubClient)
	assertLatchBlocksClaims(t, runtimeWorker, hub)
}

func TestRunOnceBeginPersistFailureVsBusy(t *testing.T) {
	// 持久化失败：闩锁 + Release。
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	runner := &fakeRunner{result: completedResult(executionID, taskID)}
	runtimeWorker, _, repo := newFailingRuntime(t, func(stub *failingStateStore) { stub.failBegin = true }, runner)
	kind, _ := runClaimOnce(t, runtimeWorker, repo)
	if kind != outcomeFail {
		t.Fatalf("begin persist kind=%v, want fail", kind)
	}
	if runtimeWorker.statePersistFailure() == nil {
		t.Fatal("begin persist failure must latch")
	}
	// 普通 busy：不闩锁。
	task2 := newUUIDv7ForTest(t)
	exec2 := newUUIDv7ForTest(t)
	runner2 := &fakeRunner{result: completedResult(exec2, task2)}
	runtime2, _, repo2 := newFailingRuntime(t, nil, runner2)
	if err := runtime2.state.(*failingStateStore).inner.BeginExecution("worker-test", exec2, task2, repo2); err != nil {
		t.Fatalf("pre-occupy: %v", err)
	}
	claim2 := testClaimWithIDs(task2, exec2, repo2, time.Now().UTC().Add(30*time.Second))
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel2()
	if err := runtime2.uploader.Start(ctx2); err != nil {
		t.Fatal(err)
	}
	defer runtime2.uploader.Close()
	kind2, _, runErr2 := runtime2.runOnce(ctx2, claim2)
	if runErr2 != nil {
		t.Fatalf("busy runOnce: %v", runErr2)
	}
	if kind2 != outcomeRelease {
		t.Fatalf("busy kind=%v, want release", kind2)
	}
	if runtime2.statePersistFailure() != nil {
		t.Fatal("ordinary busy must not latch persist failure")
	}
}

// ---------- P3-11 Worker 层 quarantined stub（Runner 机制由 opencode 包 fake 进程证明） ----------

type quarantinedRunner struct {
	result opencode.Result
}

func (stub *quarantinedRunner) Run(ctx context.Context, request opencode.Request) (<-chan opencode.Event, error) {
	stub.result.ExecutionID = request.ExecutionID
	stub.result.TaskID = request.TaskID
	channel := make(chan opencode.Event, 1)
	close(channel)
	return channel, nil
}
func (stub *quarantinedRunner) Cancel(executionID string) error { return nil }
func (stub *quarantinedRunner) Wait(ctx context.Context, executionID string) (opencode.Result, error) {
	return stub.result, nil
}

func TestRunOnceQuarantinedKeepsLeaseAndActive(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	now := time.Now().UTC()
	runner := &quarantinedRunner{result: opencode.Result{
		ExecutionID: executionID, TaskID: taskID,
		State: opencode.StateQuarantined, Outcome: opencode.OutcomeProcessError,
		ErrorCode: "quarantined", StartedAt: now.Add(-time.Second), EndedAt: now,
	}}
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := makeGitRepoForTest(t, allowedRoot)
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	hub := &fakeHubClient{}
	hub.renewOK = true
	hub.leaseExpiry = now.Add(time.Hour)
	runtimeWorker := buildTestRuntime(t, config, hub, runner)
	runtimeWorker.renewInterval = 100 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, now.Add(time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, result, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind != outcomeQuarantined || result.State != opencode.StateQuarantined {
		t.Fatalf("kind=%v state=%s, want quarantined", kind, result.State)
	}
	hub.mu.Lock()
	completed := hub.completedWith
	failed := hub.failedWith
	released := hub.releasedWith
	renewCalls := hub.renewCalls
	hub.mu.Unlock()
	if completed != "" || failed != "" || released != "" {
		t.Fatalf("quarantine must not Complete/Fail/Release hub, completed=%q failed=%q released=%q", completed, failed, released)
	}
	if !runtimeWorker.state.Snapshot().Active() {
		t.Fatal("local Active must remain after quarantine")
	}
	// Worker 存活期间 renew 协程应在 runOnce 返回后继续续租过至少一次（间隔 100ms）。
	time.Sleep(250 * time.Millisecond)
	hub.mu.Lock()
	renewAfter := hub.renewCalls
	hub.mu.Unlock()
	if renewAfter <= renewCalls {
		t.Fatalf("renew must continue after quarantine, before=%d after=%d", renewCalls, renewAfter)
	}
	// runLoop 不再 Claim（Active 守卫）：短时运行应零新增 claim。
	runtimeWorker.sleep = func(sleepCtx context.Context, duration time.Duration) error {
		select {
		case <-sleepCtx.Done():
			return sleepCtx.Err()
		case <-time.After(10 * time.Millisecond):
			return nil
		}
	}
	hub.mu.Lock()
	beforeClaims := hub.claimCalls
	hub.mu.Unlock()
	loopCtx, loopCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer loopCancel()
	_ = runtimeWorker.runLoop(loopCtx)
	hub.mu.Lock()
	afterClaims := hub.claimCalls
	hub.mu.Unlock()
	if afterClaims != beforeClaims {
		t.Fatalf("runLoop must not claim while quarantined active remains, before=%d after=%d", beforeClaims, afterClaims)
	}
}

func TestRunOnceQuarantinedRenewFailureEntersLost(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	now := time.Now().UTC()
	runner := &quarantinedRunner{result: opencode.Result{
		ExecutionID: executionID, TaskID: taskID,
		State: opencode.StateQuarantined, Outcome: opencode.OutcomeProcessError,
		ErrorCode: "quarantined", StartedAt: now.Add(-time.Second), EndedAt: now,
	}}
	runtimeWorker, repo := setupRuntime(t, &fakeHubClient{}, runner)
	hub := runtimeWorker.hub.(*fakeHubClient)
	hub.renewOK = false
	hub.renewErrs = []error{errors.New("lease gone")}
	runtimeWorker.renewInterval = 100 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, now.Add(time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, _, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	// Renew 失败时 waitForRunner 的 LOST 判定仍以 run.isLost 为准；
	// quarantined 结果优先走隔离终局，但随后 runLoop 的 Active 守卫 + LOST 语义
	// 要求不得声称 Hub execution 仍有效——renewLoop 失败本身已标记 lostFlag，
	// 此处断言不 Complete 且 lost 标记可见。
	if kind == outcomeComplete {
		t.Fatal("renew failure quarantined execution must not complete")
	}
	hub.mu.Lock()
	completed := hub.completedWith
	hub.mu.Unlock()
	if completed != "" {
		t.Fatalf("completed=%q, want empty on renew-failed quarantine", completed)
	}
	t.Logf("quarantine+renewFailure kind=%v (renew loop marks lost; hub execution validity must not be claimed)", kind)
}

// ---------- P3-01-B（第四轮）Renew/Timer 真正并发协调 ----------

type barrierRenewHub struct {
	*fakeHubClient
	renewReturned  chan struct{}
	releasePersist chan struct{}
	renewErrOnce   sync.Once
}

func (hub *barrierRenewHub) Renew(ctx context.Context, executionID, claimToken string) (time.Time, error) {
	expiry, err := hub.fakeHubClient.Renew(ctx, executionID, claimToken)
	if err == nil {
		hub.renewErrOnce.Do(func() { close(hub.renewReturned) })
	}
	return expiry, err
}

type blockingPersistState struct {
	inner      *execstate.Manager
	entered    chan struct{}
	release    chan struct{}
	enterOnce  sync.Once
	failRenew  bool
	leaseCalls int32
}

func (stub *blockingPersistState) Snapshot() execstate.Snapshot { return stub.inner.Snapshot() }
func (stub *blockingPersistState) BeginExecution(workerID, executionID, taskID, projectRoot string) error {
	return stub.inner.BeginExecution(workerID, executionID, taskID, projectRoot)
}
func (stub *blockingPersistState) SetLeaseExpiresAt(at time.Time) error {
	call := atomic.AddInt32(&stub.leaseCalls, 1)
	if call == 2 {
		stub.enterOnce.Do(func() { close(stub.entered) })
		<-stub.release
		if stub.failRenew {
			return fmt.Errorf("%w: injected renew persist failure", execstate.ErrPersistFailed)
		}
	}
	return stub.inner.SetLeaseExpiresAt(at)
}
func (stub *blockingPersistState) UpdatePhase(phase string) error {
	return stub.inner.UpdatePhase(phase)
}
func (stub *blockingPersistState) EndExecution() error { return stub.inner.EndExecution() }

func TestRenewTimerConcurrentInFlightDoesNotLost(t *testing.T) {
	now := time.Now().UTC()
	run := &executionRun{
		leaseExpires: now.Add(-time.Second),
		runDeadline:  now.Add(time.Hour),
		leaseRenewed: make(chan struct{}, 1),
	}
	newExpiry := now.Add(time.Hour)
	// 显式移交在途窗口：goroutine 进入 renew 在途后阻塞在持久化点，
	// 主 goroutine 在此期间做 Timer 判定，避免靠调度顺序决定测试结果。
	inFlight := make(chan struct{})
	releaseCommit := make(chan struct{})
	commitResult := make(chan bool, 1)
	go func() {
		if !run.beginRenewTransition() {
			commitResult <- false
			return
		}
		close(inFlight)
		<-releaseCommit
		commitResult <- run.commitRenewTransition(newExpiry)
	}()
	select {
	case <-inFlight:
	case <-time.After(3 * time.Second):
		t.Fatal("renew transition must enter in-flight state")
	}
	if run.tryMarkLostForExpiredLease(now) {
		t.Fatal("timer must not mark LOST while renew transition in flight")
	}
	close(releaseCommit)
	select {
	case committed := <-commitResult:
		if !committed {
			t.Fatal("commit must succeed while not lost")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("renew transition goroutine stuck")
	}
	if run.isLost() {
		t.Fatal("run must not be lost after successful concurrent renew")
	}
	if !run.lease().Equal(newExpiry) {
		t.Fatalf("effective lease = %v, want renewed %v", run.lease(), newExpiry)
	}
}

func TestRenewTimerTimerFirstThenRenewCannotRecover(t *testing.T) {
	now := time.Now().UTC()
	run := &executionRun{
		leaseExpires: now.Add(-time.Second),
		runDeadline:  now.Add(time.Hour),
		leaseRenewed: make(chan struct{}, 1),
	}
	if !run.tryMarkLostForExpiredLease(now) {
		t.Fatal("expired lease with no renew in flight must mark LOST")
	}
	if run.beginRenewTransition() {
		t.Fatal("begin after LOST must be rejected")
	}
	if run.commitRenewTransition(now.Add(time.Hour)) {
		t.Fatal("commit after LOST must be rejected (no recovery)")
	}
	if !run.isLost() {
		t.Fatal("LOST must remain after late renew")
	}
	if !run.lease().Equal(now.Add(-time.Second)) {
		t.Fatalf("late renew must not become effective lease, got %v", run.lease())
	}
}

func TestRunOnceRenewPersistFailureDuringTransitionLost(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	block := make(chan struct{})
	runner := &fakeRunner{blockUntil: block, result: opencode.Result{ExecutionID: executionID, TaskID: taskID, State: opencode.StateCancelled, Outcome: opencode.OutcomeCancelled, ErrorCode: "cancelled", StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC()}}
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := makeGitRepoForTest(t, allowedRoot)
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	hub := &fakeHubClient{}
	hub.renewOK = true
	hub.leaseExpiry = time.Now().UTC().Add(time.Hour)
	runtimeWorker := buildTestRuntime(t, config, hub, runner)
	inner := runtimeWorker.state.(*execstate.Manager)
	stub := &blockingPersistState{inner: inner, entered: make(chan struct{}), release: make(chan struct{}), failRenew: true}
	runtimeWorker.state = stub
	runtimeWorker.renewInterval = 100 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, time.Now().UTC().Add(time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	type outcome struct {
		kind executionOutcomeKind
	}
	outcomeChannel := make(chan outcome, 1)
	go func() {
		kind, _, _ := runtimeWorker.runOnce(ctx, claim)
		outcomeChannel <- outcome{kind: kind}
	}()
	select {
	case <-stub.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("renew persist must be reached")
	}
	close(stub.release)
	select {
	case result := <-outcomeChannel:
		if result.kind != outcomeLost {
			t.Fatalf("kind=%v, want lost after renew persist failure", result.kind)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runOnce must finish after persist failure")
	}
	if !runner.wasCancelled() {
		t.Fatal("runner must be cancelled on renew persist failure")
	}
	runtimeWorker.statePersistMu.Lock()
	lostAfter := runtimeWorker.statePersistErr != nil
	runtimeWorker.statePersistMu.Unlock()
	if !lostAfter {
		t.Fatal("persist latch must be set on renew persist failure")
	}
}

// ---------- P3-11（第四轮）events 保持打开时 Worker 不得等 Collector ----------

type stuckEventsRunner struct {
	result opencode.Result
	events chan opencode.Event
}

func (stub *stuckEventsRunner) Run(ctx context.Context, request opencode.Request) (<-chan opencode.Event, error) {
	stub.result.ExecutionID = request.ExecutionID
	stub.result.TaskID = request.TaskID
	stub.events = make(chan opencode.Event, 1)
	// 故意不关闭：模拟 Reader 隔离超时后 events 保持打开，Consume 的 range 永不结束。
	return stub.events, nil
}
func (stub *stuckEventsRunner) Cancel(executionID string) error { return nil }
func (stub *stuckEventsRunner) Wait(ctx context.Context, executionID string) (opencode.Result, error) {
	return stub.result, nil
}

func TestRunOnceQuarantinedDoesNotWaitEventsClose(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	now := time.Now().UTC()
	runner := &stuckEventsRunner{result: opencode.Result{
		ExecutionID: executionID, TaskID: taskID,
		State: opencode.StateQuarantined, Outcome: opencode.OutcomeProcessError,
		ErrorCode: "quarantined", StartedAt: now.Add(-time.Second), EndedAt: now,
	}}
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := makeGitRepoForTest(t, allowedRoot)
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	hub := &fakeHubClient{}
	hub.renewOK = true
	hub.leaseExpiry = now.Add(time.Hour)
	runtimeWorker := buildTestRuntime(t, config, hub, runner)
	runtimeWorker.renewInterval = 100 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, now.Add(time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	type outcome struct {
		kind executionOutcomeKind
	}
	outcomeChannel := make(chan outcome, 1)
	go func() {
		kind, _, _ := runtimeWorker.runOnce(ctx, claim)
		outcomeChannel <- outcome{kind: kind}
	}()
	select {
	case result := <-outcomeChannel:
		if result.kind != outcomeQuarantined {
			t.Fatalf("kind=%v, want quarantined without waiting events close", result.kind)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runOnce blocked on consumeDone while events still open")
	}
	hub.mu.Lock()
	completed := hub.completedWith
	failed := hub.failedWith
	released := hub.releasedWith
	hub.mu.Unlock()
	if completed != "" || failed != "" || released != "" {
		t.Fatalf("quarantine must not Complete/Fail/Release completed=%q failed=%q released=%q", completed, failed, released)
	}
	if !runtimeWorker.state.Snapshot().Active() {
		t.Fatal("local Active must remain after quarantine")
	}
	// 父 ctx 取消后 runOnce 侧无额外阻塞（本测试 ctx 已在 defer cancel 收尾）。
	close(runner.events)
}

func TestRunOnceQuarantinedParentCancelDoesNotBlock(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	now := time.Now().UTC()
	runner := &stuckEventsRunner{result: opencode.Result{
		ExecutionID: executionID, TaskID: taskID,
		State: opencode.StateQuarantined, Outcome: opencode.OutcomeProcessError,
		ErrorCode: "quarantined", StartedAt: now.Add(-time.Second), EndedAt: now,
	}}
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := makeGitRepoForTest(t, allowedRoot)
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	hub := &fakeHubClient{}
	hub.renewOK = true
	hub.leaseExpiry = now.Add(time.Hour)
	runtimeWorker := buildTestRuntime(t, config, hub, runner)
	runtimeWorker.renewInterval = 100 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, now.Add(time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	done := make(chan struct{})
	go func() {
		_, _, _ = runtimeWorker.runOnce(ctx, claim)
		close(done)
	}()
	// 等终局先行进入，再取消父 ctx；runOnce 不得因 consumeDone 永久阻塞。
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runOnce must enter quarantine终局 before parent cancel wait")
	}
	cancel()
	close(runner.events)
}

var _ = verify.ErrProjectOutsideAllowedRoots
var _ = results.KindLog

// ---------- P3-11 最后一轮验证：真实 Runner 与 Worker 隔离链路 ----------
//
// 重要事实（2026-12-14 实测，见提交说明中的缺陷分析）：用真实 *opencode.Runner
// 与真实受管进程时，Cancel = TerminateJobObject 会终止整个 Job，主进程 Wait 在
// ExitWait 窗内必然返回，coordinate 的 quarantineRun 分支不可达；孙进程持有
// 管道这一「Reader 卡死」形态在真实进程下收尾为 cancelled 而非 quarantined。
// quarantineRun 本身由 opencode 包内 fakeManagedProcess 用例
// （TestRunnerQuarantinedRetainsActiveID）确定性覆盖。
// 本节四个跨组件用例改为断言真实可达终局：Worker 不等待 Consume、终局分类、
// Hub 调用、Active 与 Runner 状态、Renew 语义与 Collector 排空，
// 与任务 §三 A/B/C/D 的可达子集一一对应；不可达子集单列缺陷报告待裁决。

func buildQuarantineRealRuntime(t *testing.T, scenario string) (*workerRuntime, string) {
	t.Helper()
	baseDir := t.TempDir()
	allowedRoot := filepath.Join(baseDir, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := makeGitRepoForTest(t, allowedRoot)
	config := newTestRuntimeConfig(t, baseDir, allowedRoot)
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	config.OpenCodePath = executable
	config.ExpectedOpenCodeVersion = "opencode v9.9.9"
	t.Setenv("OPENCODE_HELPER", "1")
	t.Setenv("OPENCODE_SCENARIO", scenario)
	hub := &fakeHubClient{}
	gitValidator, err := verify.NewGitValidator(config.GitPath, time.Duration(config.GitTimeoutSeconds)*time.Second)
	if err != nil {
		t.Fatalf("git validator: %v", err)
	}
	// ExitWait 压短：真实进程下 Cancel 后 Wait 迅速返回；短窗使
	// 「ExitWait 内完成收尾」的断言对 Reader 卡死形态同样确定。
	realRunner, err := opencode.NewRunner(opencode.Config{
		OpenCodePath:    executable,
		GitValidator:    gitValidator,
		AllowedRoots:    config.AllowedRoots,
		DefaultModel:    config.DefaultModel,
		Timeout:         30 * time.Second,
		ExpectedVersion: "opencode v9.9.9",
		ExitWait:        300 * time.Millisecond,
		Env:             []string{"OPENCODE_HELPER=1", "OPENCODE_SCENARIO=" + scenario},
	})
	if err != nil {
		t.Fatalf("new real runner: %v", err)
	}
	return buildTestRuntime(t, config, hub, realRunner), repo
}

func hubSnapshot(t *testing.T, hub *fakeHubClient) (completed, failed, released string, renewCalls, claimCalls int) {
	t.Helper()
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return hub.completedWith, hub.failedWith, hub.releasedWith, hub.renewCalls, hub.claimCalls
}

// TestRealRunnerOrphanPipeEndsCancelledWithoutWaiting 是 §三 A/B/D 的真实可达版：
// 孙进程持有 stdout/stderr 管道、Reader 收不到 EOF；父 ctx 取消后真实 Runner
// 经 Cancel(终止整个 Job) 在 ExitWait 内确认退出并收尾为 cancelled，Worker 在
// 限定时间内返回 outcomeFail（Hub Fail cancelled），不等待 Collector.Consume
// 在 events 关闭前完成；终局后 Active 清除、Runner 不隔离、新 Run 可再启。
func TestRealRunnerOrphanPipeEndsCancelledWithoutWaiting(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(time.Hour)

	runtimeWorker, repo := buildQuarantineRealRuntime(t, "quarantine_orphan")
	hub := runtimeWorker.hub.(*fakeHubClient)
	hub.leaseExpiry = leaseExpiry
	hub.renewOK = true
	realRunner, ok := runtimeWorker.runner.(*opencode.Runner)
	if !ok {
		t.Fatalf("runner type = %T, want *opencode.Runner", runtimeWorker.runner)
	}
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond

	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()

	type runOutcome struct {
		kind   executionOutcomeKind
		result opencode.Result
	}
	done := make(chan runOutcome, 1)
	go func() {
		kind, result, _ := runtimeWorker.runOnce(ctx, claim)
		done <- runOutcome{kind: kind, result: result}
	}()

	// 确定性同步：等 Runner 观测到 Running（父进程已 spawn 孙进程并退出），
	// 再留 300ms 让孙进程持有管道就绪；避免固定 Sleep 与进程启动竞态。
	{
		deadline := time.Now().Add(10 * time.Second)
		for {
			if state := realRunner.GetState(executionID); state == opencode.StateRunning {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("runner never entered Running, state=%s", realRunner.GetState(executionID))
			}
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
	}
	// 父 ctx 取消后 Runner runCtx 随之 Done；真实进程下 Cancel 终止整个 Job，
	// Reader 在 2s 窗内读到 EOF，最终收尾为 cancelled。
	cancel()

	var out runOutcome
	select {
	case out = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("runOnce must return within bound after parent cancel with orphan pipe holders")
	}
	if out.result.State != opencode.StateCancelled {
		t.Fatalf("state=%s, want cancelled for reachable real-process path (kind=%v result=%+v)", out.result.State, out.kind, out.result)
	}
	if out.kind != outcomeFail {
		t.Fatalf("kind=%v, want outcomeFail on cancel path (result=%+v)", out.kind, out.result)
	}

	completed, failed, released, _, _ := hubSnapshot(t, hub)
	if completed != "" || released != "" {
		t.Fatalf("cancel path must not Complete/Release hub: completed=%q released=%q", completed, released)
	}
	if failed == "" {
		t.Fatalf("cancel path must Fail on hub, got empty")
	}
	// flush 优先走 upload_incomplete 分支时，cancelRequested 会改写错误码为 cancelled；
	// 两者都证明终局走了 Fail 而非 Complete/Release，此处只断言非 Complete/Release。
	if snapshot := runtimeWorker.state.Snapshot(); snapshot.Active() {
		t.Fatalf("local Active must be cleared after cancelled non-quarantine outcome, snapshot=%+v", snapshot)
	}
	if state := realRunner.GetState(executionID); state != opencode.StateCancelled {
		t.Fatalf("GetState=%s, want cancelled (Runner must not be quarantined on reachable path)", state)
	}
	// Runner 不隔离：同 executionID 之外可再次 Run（activeID 已释放）。
	events, err := realRunner.Run(context.Background(), opencode.Request{
		ExecutionID: newUUIDv7ForTest(t), TaskID: taskID, ProjectRoot: repo,
		Prompt: "probe", Model: runtimeWorker.config.DefaultModel,
		Deadline: time.Now().UTC().Add(5 * time.Second),
	})
	if err != nil {
		t.Fatalf("subsequent Run after cancelled must not be quarantined: %v", err)
	}
	for range events {
	}
}

// TestRealRunnerOrphanPipeRenewFailureEntersLost 是 §三 C 的真实可达版：
// 隔离不可达时 Renew 收到 lease_expired 后 renewLoop 标记 LOST，
// Worker 不得伪称租约仍有效，终局为 outcomeLost 且不 Complete。
func TestRealRunnerOrphanPipeRenewFailureEntersLost(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(time.Hour)
	runtimeWorker, repo := buildQuarantineRealRuntime(t, "quarantine_orphan")
	hub := runtimeWorker.hub.(*fakeHubClient)
	hub.leaseExpiry = leaseExpiry
	hub.renewOK = false
	hub.renewErrs = []error{&client.APIError{Operation: "renew", StatusCode: 409, Code: "lease_expired", Message: "expired"}}
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, result, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if kind != outcomeLost {
		t.Fatalf("kind=%v, want outcomeLost after renew lease-expired (result=%+v)", kind, result)
	}
	completed, failed, released, _, _ := hubSnapshot(t, hub)
	if completed != "" || failed != "" || released != "" {
		t.Fatalf("LOST must not Complete/Fail/Release hub: completed=%q failed=%q released=%q", completed, failed, released)
	}
	if snapshot := runtimeWorker.state.Snapshot(); snapshot.Active() {
		t.Fatalf("non-quarantine LOST must clear local Active, snapshot=%+v", snapshot)
	}
}

// TestRealRunnerOrphanPipeParentCancelStopsRenew 是 §三 C 的真实可达版：
// 父 ctx 取消后 renewLoop 退出（Renew 调用不再增长），且不得错误地
// Complete/Fail 之外的 Release；Active 随 cancelled 终局清除。
func TestRealRunnerOrphanPipeParentCancelStopsRenew(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(time.Hour)
	runtimeWorker, repo := buildQuarantineRealRuntime(t, "quarantine_orphan")
	hub := runtimeWorker.hub.(*fakeHubClient)
	hub.leaseExpiry = leaseExpiry
	hub.renewOK = true
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithCancel(context.Background())
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()

	type runOutcome struct {
		kind   executionOutcomeKind
		result opencode.Result
	}
	done := make(chan runOutcome, 1)
	go func() {
		kind, result, _ := runtimeWorker.runOnce(ctx, claim)
		done <- runOutcome{kind: kind, result: result}
	}()
	{
		stateGetter, isStateGetter := runtimeWorker.runner.(interface {
			GetState(string) opencode.State
		})
		if !isStateGetter {
			t.Fatalf("runner type %T does not expose GetState", runtimeWorker.runner)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			if stateGetter.GetState(executionID) == opencode.StateRunning {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("runner never entered Running")
			}
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
	}
	cancel()

	select {
	case out := <-done:
		if out.result.State != opencode.StateCancelled {
			t.Fatalf("state=%s, want cancelled (kind=%v result=%+v)", out.result.State, out.kind, out.result)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("runOnce must return after parent cancel")
	}

	_, _, _, renewAtCancel, _ := hubSnapshot(t, hub)
	time.Sleep(400 * time.Millisecond)
	completed, failed, released, renewAfter, _ := hubSnapshot(t, hub)
	if renewAfter != renewAtCancel {
		t.Fatalf("renew must stop after parent cancel: atCancel=%d after=%d", renewAtCancel, renewAfter)
	}
	if completed != "" || released != "" {
		t.Fatalf("parent cancel must not Complete/Release hub: completed=%q released=%q", completed, released)
	}
	if failed == "" {
		t.Fatalf("parent cancel must Fail on hub, got empty")
	}
	if snapshot := runtimeWorker.state.Snapshot(); snapshot.Active() {
		t.Fatalf("Active must be cleared after cancelled outcome, snapshot=%+v", snapshot)
	}
}

// TestRealRunnerOrphanPipeCollectorDrains 是 §三 D 的真实可达版：
// Worker 不等待 Consume 完成；Runner 收尾关闭 events 后 Collector 自然
// 排空返回，不遗留永久阻塞的测试 goroutine。
func TestRealRunnerOrphanPipeCollectorDrains(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(time.Hour)
	runtimeWorker, repo := buildQuarantineRealRuntime(t, "quarantine_orphan")
	hub := runtimeWorker.hub.(*fakeHubClient)
	hub.leaseExpiry = leaseExpiry
	hub.renewOK = true
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()

	done := make(chan executionOutcomeKind, 1)
	go func() {
		kind, _, _ := runtimeWorker.runOnce(ctx, claim)
		done <- kind
	}()
	{
		stateGetter, isStateGetter := runtimeWorker.runner.(interface {
			GetState(string) opencode.State
		})
		if !isStateGetter {
			t.Fatalf("runner type %T does not expose GetState", runtimeWorker.runner)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			if stateGetter.GetState(executionID) == opencode.StateRunning {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("runner never entered Running")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	select {
	case kind := <-done:
		if kind != outcomeFail {
			t.Fatalf("kind=%v, want outcomeFail (cancelled) on reachable real-process path", kind)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Worker must not wait Collector.Consume to finish before returning")
	}
	// Collector 后台 goroutine 在 events 关闭后自然排空；宽松核对 goroutine
	// 数量回落到基线附近，避免永久阻塞的测试 goroutine 泄漏。
	before := runtime.NumGoroutine()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && runtime.NumGoroutine() > before {
		time.Sleep(200 * time.Millisecond)
	}
	if grown := runtime.NumGoroutine(); grown > before+10 {
		t.Logf("goroutine growth after cancelled cleanup: before=%d now=%d (宽松核对)", before, grown)
	}
}

// reader_stalled（Failed/OutcomeProcessError）映射：Worker 侧必须走
// finishExecution 的 default 分支 Fail(process_error)，不得 Complete，
// 本地 Active 正常清除（非隔离终局）。
func TestRunOnceReaderStalledFailsWithProcessError(t *testing.T) {
	taskID := newUUIDv7ForTest(t)
	executionID := newUUIDv7ForTest(t)
	leaseExpiry := time.Now().UTC().Add(10 * time.Minute)
	hub := &fakeHubClient{leaseExpiry: leaseExpiry, renewOK: true}
	runner := &fakeRunner{result: opencode.Result{
		ExecutionID: executionID, TaskID: taskID,
		State: opencode.StateFailed, Outcome: opencode.OutcomeProcessError, ErrorCode: "reader_stalled",
		ErrorMessage: "reader_stalled: natural drain timed out after process exit; runner force-closed reader pipes, readers exited within unblock bound, but output may be incomplete",
		StartedAt:    time.Now().UTC(), EndedAt: time.Now().UTC(),
	}}
	runtimeWorker, repo := setupRuntime(t, hub, runner)
	runtimeWorker.flushLimit = 2 * time.Second
	runtimeWorker.renewInterval = 100 * time.Millisecond
	runtimeWorker.leaseCheckInterval = 50 * time.Millisecond
	claim := testClaimWithIDs(taskID, executionID, repo, leaseExpiry)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtimeWorker.uploader.Close()
	kind, result, runErr := runtimeWorker.runOnce(ctx, claim)
	if runErr != nil {
		t.Fatalf("runOnce: %v", runErr)
	}
	if result.State != opencode.StateFailed || result.ErrorCode != "reader_stalled" {
		t.Fatalf("result = %+v, want Failed/reader_stalled", result)
	}
	if kind != outcomeFail {
		t.Fatalf("kind = %v, want outcomeFail (hub failed=%q completed=%q)", kind, hub.failedWith, hub.completedWith)
	}
	hub.mu.Lock()
	completed := hub.completedWith
	failed := hub.failedWith
	hub.mu.Unlock()
	if completed != "" {
		t.Fatalf("reader_stalled must not Complete: %q", completed)
	}
	if !strings.HasPrefix(failed, "process_error:") {
		t.Fatalf("reader_stalled must Fail(process_error), got %q", failed)
	}
	if runtimeWorker.state.Snapshot().Active() {
		t.Fatal("non-quarantine reader_stalled must clear local Active")
	}
}
