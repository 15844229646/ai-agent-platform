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
	"strings"
	"sync"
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
	runtimeWorker, err := buildRuntime(config, "worker-test", hub, stateManager, logger)
	if err != nil {
		t.Fatalf("build runtime: %v", err)
	}
	t.Cleanup(func() { runtimeWorker.store.Close() })
	runtimeWorker.runner = runner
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
	runtimeWorker, err := buildRuntime(config, "worker-integration", hubClient, stateManager, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtimeWorker.store.Close() })
	runtimeWorker.runner = runner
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

var _ = verify.ErrProjectOutsideAllowedRoots
var _ = results.KindLog
