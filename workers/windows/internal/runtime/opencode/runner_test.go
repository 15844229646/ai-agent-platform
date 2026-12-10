package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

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
	request.Timeout = 200 * time.Millisecond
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
