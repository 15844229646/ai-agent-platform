package results

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/runtime/opencode"
)

func testCollector(t *testing.T, store *Store, git *GitRunner, dataDir string) *Collector {
	t.Helper()
	collector, err := NewCollector(CollectorConfig{
		Store:   store,
		Git:     git,
		DataDir: dataDir,
	})
	if err != nil {
		t.Fatalf("new collector: %v", err)
	}
	return collector
}

func runtimeEvent(eventType opencode.EventType, payload any) opencode.Event {
	encoded, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return opencode.Event{
		Type:      eventType,
		Timestamp: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC),
		Payload:   encoded,
		RawType:   string(eventType),
	}
}

func TestCollectorConsumesRuntimeEventsIntoStore(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	collector := testCollector(t, store, nil, "")

	events := make(chan opencode.Event, 8)
	events <- runtimeEvent(opencode.EventStepStart, map[string]any{"type": "step_start"})
	events <- runtimeEvent(opencode.EventText, map[string]any{"type": "text", "text": "working"})
	events <- runtimeEvent(opencode.EventToolUse, map[string]any{
		"tool": "bash",
		"state": map[string]any{
			"status": "completed",
			"input":  map[string]any{"command": "go build ./..."},
			"output": "ok",
			"metadata": map[string]any{
				"metadata": map[string]any{"exit": 0},
			},
		},
	})
	events <- runtimeEvent(opencode.EventStepFinish, map[string]any{"type": "step_finish", "reason": "stop"})
	close(events)

	result := collector.Consume(context.Background(), executionID, events)
	if result.Err != nil || result.Dropped != 0 {
		t.Fatalf("consume failed: %+v", result)
	}
	if result.Appended != 4 {
		t.Fatalf("expected four records, got %d", result.Appended)
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Total != 4 {
		t.Fatalf("unexpected stored events: %+v", stats)
	}
}

func TestCollectorConsumeDrainsAfterCancellation(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	collector := testCollector(t, store, nil, "")

	events := make(chan opencode.Event)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan *ConsumeResult, 1)
	go func() { done <- collector.Consume(ctx, executionID, events) }()
	for index := 0; index < 5; index++ {
		events <- runtimeEvent(opencode.EventText, map[string]any{"type": "text", "text": "late"})
	}
	close(events)
	result := <-done
	if result.Appended != 0 {
		t.Fatalf("cancelled consume still wrote events: %+v", result)
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Total != 0 {
		t.Fatalf("unexpected events after cancellation: %+v", stats)
	}
}

func TestCollectorRedactsWorkerLogs(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	collector := testCollector(t, store, nil, "")

	if err := collector.RecordLog(executionID, "info",
		"using key sk-abcdefghijklmnopqrstuvwxyz now"); err != nil {
		t.Fatalf("record log: %v", err)
	}
	file, err := store.OpenArtifact(executionID, testExecutionID(t))
	if err == nil {
		file.Close()
	}
	events, err := store.ClaimPending(executionID, 10)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected one log event, got %d", len(events))
	}
	var payload LogPayload
	if err := json.Unmarshal(events[0].Payload, &payload); err != nil {
		t.Fatalf("decode log payload: %v", err)
	}
	if strings.Contains(payload.Content, "sk-abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("secret was not redacted: %s", payload.Content)
	}
}

func TestCollectorFinalizeWritesSummaryAndGitArtifacts(t *testing.T) {
	runner := newTestGitRunner(t)
	repository := newTestRepository(t)
	ctx := context.Background()
	baseline, err := CaptureGitBaseline(ctx, runner, repository)
	if err != nil {
		t.Fatalf("capture baseline: %v", err)
	}
	writeTestFile(t, repository, "feature.txt", "agent feature\n")

	store := testStore(t, StoreConfig{})
	executionID := testExecutionID(t)
	if err := store.BeginExecution(ExecutionMeta{
		ExecutionID: executionID,
		TaskID:      testExecutionID(t),
		ProjectRoot: repository,
	}); err != nil {
		t.Fatalf("begin execution: %v", err)
	}
	collector := testCollector(t, store, runner, "")

	result := opencode.Result{
		ExecutionID:     executionID,
		TaskID:          testExecutionID(t),
		SessionID:       "ses_test",
		State:           opencode.StateSucceeded,
		Outcome:         opencode.OutcomeCompleted,
		ProcessExitCode: 0,
		OpenCodeVersion: "1.0.0",
		StartedAt:       time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC),
		EndedAt:         time.Date(2026, 12, 10, 9, 0, 5, 0, time.UTC),
	}
	summary, err := collector.Finalize(ctx, executionID, repository, result, baseline, nil)
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if summary.DurationMS != 5000 {
		t.Fatalf("unexpected duration: %d", summary.DurationMS)
	}
	if summary.Git == nil || summary.Git.AgentFiles != 1 {
		t.Fatalf("git summary is wrong: %+v", summary.Git)
	}
	if summary.ArtifactCount < 5 {
		t.Fatalf("expected git artifacts plus final report, got %d", summary.ArtifactCount)
	}

	summaryPath := filepath.Join(store.config.Root, executionID, "summary.json")
	if _, err := os.Stat(summaryPath); err != nil {
		t.Fatalf("summary.json is missing: %v", err)
	}
	var loaded Summary
	if err := store.LoadSummary(executionID, &loaded); err != nil {
		t.Fatalf("load summary: %v", err)
	}
	if loaded.RuntimeOutcome != "completed" || loaded.ProcessExitCode != 0 {
		t.Fatalf("runtime outcome was not preserved: %+v", loaded)
	}

	artifacts := 0
	execution, err := store.execution(executionID)
	if err != nil {
		t.Fatalf("execution: %v", err)
	}
	execution.mu.Lock()
	for _, event := range execution.events {
		if event.Kind == KindArtifact {
			artifacts++
		}
	}
	execution.mu.Unlock()
	if artifacts != summary.ArtifactCount {
		t.Fatalf("artifact count mismatch: summary=%d events=%d", summary.ArtifactCount, artifacts)
	}
}

func TestCollectorFinalizeWithoutGitStillWritesSummary(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	collector := testCollector(t, store, nil, "")

	result := opencode.Result{
		ExecutionID: executionID,
		State:       opencode.StateFailed,
		Outcome:     opencode.OutcomeRuntimeError,
	}
	summary, err := collector.Finalize(context.Background(), executionID,
		t.TempDir(), result, nil, nil)
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if summary.Git != nil {
		t.Fatalf("git summary should be absent without a baseline: %+v", summary.Git)
	}
	if summary.HubOutcomeRecommendation != "failed" {
		t.Fatalf("unexpected recommendation: %s", summary.HubOutcomeRecommendation)
	}
	if summary.ArtifactCount != 1 {
		t.Fatalf("expected only the final report artifact, got %d", summary.ArtifactCount)
	}
}

func TestCollectorRejectsRegisteredArtifactOutsideProject(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	collector := testCollector(t, store, nil, "")
	projectRoot := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, outside, "secret.txt", "outside")

	artifact, err := collector.CollectRegisteredArtifact(projectRoot, RegisteredArtifact{
		Path: filepath.Join(outside, "secret.txt"),
		Type: "test_result",
	})
	if err == nil || artifact != nil {
		t.Fatalf("outside file was accepted: %+v", artifact)
	}

	writeTestFile(t, projectRoot, "report.txt", "report")
	artifact, err = collector.CollectRegisteredArtifact(projectRoot, RegisteredArtifact{
		Path: "report.txt",
		Type: "test_result",
	})
	if err != nil || artifact == nil {
		t.Fatalf("project file was rejected: %v", err)
	}
	if err := collector.AddArtifact(executionID, artifact); err != nil {
		t.Fatalf("add artifact: %v", err)
	}
	saved, err := store.ArtifactSize(executionID, artifact.ArtifactID)
	if err != nil || saved != int64(len("report")) {
		t.Fatalf("artifact was not saved locally: size=%d err=%v", saved, err)
	}
}

func TestCollectorArtifactLimitKeepsSummaryCountHonest(t *testing.T) {
	runner := newTestGitRunner(t)
	repository := newTestRepository(t)
	ctx := context.Background()
	baseline, err := CaptureGitBaseline(ctx, runner, repository)
	if err != nil {
		t.Fatalf("capture baseline: %v", err)
	}
	writeTestFile(t, repository, "feature.txt", "agent feature\n")

	store := testStore(t, StoreConfig{})
	executionID := testExecutionID(t)
	if err := store.BeginExecution(ExecutionMeta{
		ExecutionID: executionID,
		TaskID:      testExecutionID(t),
		ProjectRoot: repository,
	}); err != nil {
		t.Fatalf("begin execution: %v", err)
	}
	collector, err := NewCollector(CollectorConfig{Store: store, Git: runner, MaxArtifacts: 1})
	if err != nil {
		t.Fatalf("new collector: %v", err)
	}

	summary, err := collector.Finalize(ctx, executionID, repository, opencode.Result{
		ExecutionID: executionID,
		State:       opencode.StateSucceeded,
		Outcome:     opencode.OutcomeCompleted,
	}, baseline, nil)
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}

	execution, statsErr := store.execution(executionID)
	if statsErr != nil {
		t.Fatalf("execution: %v", statsErr)
	}
	execution.mu.Lock()
	storedArtifacts := 0
	for _, event := range execution.events {
		if event.Kind == KindArtifact {
			storedArtifacts++
		}
	}
	execution.mu.Unlock()
	if storedArtifacts != 1 {
		t.Fatalf("artifact limit was not enforced: %d stored", storedArtifacts)
	}
	if summary.ArtifactCount != storedArtifacts {
		t.Fatalf("summary count %d does not match stored artifacts %d",
			summary.ArtifactCount, storedArtifacts)
	}
}
