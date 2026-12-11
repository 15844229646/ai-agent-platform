package results

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/client"
)

type fakeReporter struct {
	mu sync.Mutex

	logEntries  []client.LogEntry
	logFailures int
	logError    error

	steps        []client.StepUpdate
	stepFailures int
	stepError    error

	commands []client.CommandReport

	artifactUploads  []client.ArtifactUpload
	artifactResult   *client.ArtifactResult
	artifactError    error
	artifactFailures int
}

func (reporter *fakeReporter) AppendLogs(
	ctx context.Context, executionID, claimToken string, entries []client.LogEntry,
) (*client.LogsResult, error) {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if reporter.logFailures > 0 {
		reporter.logFailures--
		return nil, reporter.logError
	}
	reporter.logEntries = append(reporter.logEntries, entries...)
	return &client.LogsResult{Accepted: len(entries), FirstSeq: 1, LastSeq: len(entries)}, nil
}

func (reporter *fakeReporter) UpsertStep(
	ctx context.Context, executionID, claimToken string, update client.StepUpdate,
) (*client.StepResult, error) {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if reporter.stepFailures > 0 {
		reporter.stepFailures--
		return nil, reporter.stepError
	}
	reporter.steps = append(reporter.steps, update)
	return &client.StepResult{StepIndex: update.StepIndex, Status: update.Status}, nil
}

func (reporter *fakeReporter) ReportCommand(
	ctx context.Context, executionID, claimToken string, report client.CommandReport,
) (*client.CommandResult, error) {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	reporter.commands = append(reporter.commands, report)
	return &client.CommandResult{CommandSeq: len(reporter.commands), Created: true}, nil
}

func (reporter *fakeReporter) UploadArtifact(
	ctx context.Context, executionID, claimToken string, upload client.ArtifactUpload,
	content io.Reader,
) (*client.ArtifactResult, error) {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if _, err := io.Copy(io.Discard, content); err != nil {
		return nil, err
	}
	if reporter.artifactFailures > 0 {
		reporter.artifactFailures--
		return nil, reporter.artifactError
	}
	reporter.artifactUploads = append(reporter.artifactUploads, upload)
	result := client.ArtifactResult{
		ArtifactID: upload.ArtifactID, ArtifactType: upload.ArtifactType,
		Status: "ready", SizeBytes: upload.SizeBytes, SHA256: upload.SHA256,
	}
	if reporter.artifactResult != nil {
		result = *reporter.artifactResult
	}
	return &result, nil
}

func newTestUploader(t *testing.T, store *Store, reporter Reporter) *Uploader {
	t.Helper()
	uploader, err := NewUploader(UploaderConfig{
		Store:       store,
		Reporter:    reporter,
		MaxAttempts: 3,
		BaseBackoff: time.Millisecond,
		MaxBackoff:  5 * time.Millisecond,
		Sleep:       func(ctx context.Context, duration time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("new uploader: %v", err)
	}
	return uploader
}

func TestUploaderUploadsLogsAndRefreshesSummary(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	appendTestLog(t, store, executionID, "first")
	appendTestLog(t, store, executionID, "second")
	if err := store.SaveSummary(executionID, Summary{ExecutionID: executionID}); err != nil {
		t.Fatalf("save summary: %v", err)
	}

	reporter := &fakeReporter{}
	uploader := newTestUploader(t, store, reporter)
	if err := uploader.ProcessOnce(context.Background(), executionID, "claim-token"); err != nil {
		t.Fatalf("process once: %v", err)
	}

	if len(reporter.logEntries) != 2 {
		t.Fatalf("expected two log entries, got %d", len(reporter.logEntries))
	}
	if reporter.logEntries[0].ClientEventID == reporter.logEntries[1].ClientEventID {
		t.Fatal("client event ids are not unique")
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Uploaded != 2 || stats.Pending != 0 {
		t.Fatalf("events were not marked uploaded: %+v", stats)
	}
	var summary Summary
	if err := store.LoadSummary(executionID, &summary); err != nil {
		t.Fatalf("load summary: %v", err)
	}
	if summary.PendingEventCount != 0 {
		t.Fatalf("summary was not refreshed: %+v", summary)
	}
}

func TestUploaderRetriesTransientFailure(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	appendTestLog(t, store, executionID, "retry me")

	reporter := &fakeReporter{logFailures: 2, logError: client.ErrServer}
	uploader := newTestUploader(t, store, reporter)
	if err := uploader.ProcessOnce(context.Background(), executionID, "claim-token"); err != nil {
		t.Fatalf("process once: %v", err)
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Uploaded != 1 || stats.Pending != 0 {
		t.Fatalf("transient failure was not retried: %+v", stats)
	}
}

func TestUploaderStopsOnAuthenticationFailure(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	appendTestLog(t, store, executionID, "unauthorized")

	reporter := &fakeReporter{logFailures: 1, logError: client.ErrUnauthorized}
	uploader := newTestUploader(t, store, reporter)
	err := uploader.ProcessOnce(context.Background(), executionID, "claim-token")
	if !errors.Is(err, ErrUploadAuth) {
		t.Fatalf("want ErrUploadAuth, got %v", err)
	}
	stats, statsErr := store.Stats(executionID)
	if statsErr != nil {
		t.Fatalf("stats: %v", statsErr)
	}
	if stats.Pending != 1 || stats.FailedPermanent != 0 {
		t.Fatalf("auth failure should keep the event pending: %+v", stats)
	}
}

func TestUploaderStopsWhenLeaseIsLost(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	appendTestLog(t, store, executionID, "lease lost")

	reporter := &fakeReporter{logFailures: 1, logError: &client.APIError{
		Operation: "append_logs", StatusCode: 409, Code: "lease_expired",
	}}
	uploader := newTestUploader(t, store, reporter)
	err := uploader.ProcessOnce(context.Background(), executionID, "claim-token")
	if !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("want ErrUploadLeaseLost, got %v", err)
	}
}

func TestUploaderMarksRejectedLogAsPermanent(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	appendTestLog(t, store, executionID, "too long")

	reporter := &fakeReporter{logFailures: 1, logError: &client.APIError{
		Operation: "append_logs", StatusCode: 422, Code: "invalid_request",
	}}
	uploader := newTestUploader(t, store, reporter)
	if err := uploader.ProcessOnce(context.Background(), executionID, "claim-token"); err != nil {
		t.Fatalf("permanent rejection should not fail the queue: %v", err)
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.FailedPermanent != 1 || stats.Pending != 0 {
		t.Fatalf("rejected event was not marked permanent: %+v", stats)
	}
}

func TestUploaderTreatsIdempotencyConflictAsPermanent(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	appendTestLog(t, store, executionID, "conflicting content")

	reporter := &fakeReporter{logFailures: 1, logError: &client.APIError{
		Operation: "append_logs", StatusCode: 409, Code: "idempotency_conflict",
	}}
	uploader := newTestUploader(t, store, reporter)
	if err := uploader.ProcessOnce(context.Background(), executionID, "claim-token"); err != nil {
		t.Fatalf("process once: %v", err)
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.FailedPermanent != 1 {
		t.Fatalf("idempotency conflict was not marked permanent: %+v", stats)
	}
}

func TestUploaderTreatsFinishedStepTransitionAsApplied(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	if _, err := store.Append(executionID, KindStep, StepPayload{
		StepIndex: 1, StepName: "opencode_step_1", Status: "completed",
	}); err != nil {
		t.Fatalf("append step: %v", err)
	}

	reporter := &fakeReporter{stepFailures: 1, stepError: &client.APIError{
		Operation: "upsert_step", StatusCode: 409, Code: "invalid_transition",
	}}
	uploader := newTestUploader(t, store, reporter)
	if err := uploader.ProcessOnce(context.Background(), executionID, "claim-token"); err != nil {
		t.Fatalf("process once: %v", err)
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Uploaded != 1 || stats.FailedPermanent != 0 {
		t.Fatalf("finished step was not treated as applied: %+v", stats)
	}
}

func TestUploaderKeepsEventsAfterRetryExhaustion(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	appendTestLog(t, store, executionID, "always failing")

	reporter := &fakeReporter{logFailures: 100, logError: client.ErrNetwork}
	uploader := newTestUploader(t, store, reporter)
	err := uploader.ProcessOnce(context.Background(), executionID, "claim-token")
	if !errors.Is(err, ErrUploadRetryExhausted) {
		t.Fatalf("want ErrUploadRetryExhausted, got %v", err)
	}
	stats, statsErr := store.Stats(executionID)
	if statsErr != nil {
		t.Fatalf("stats: %v", statsErr)
	}
	if stats.Pending != 1 || stats.Uploaded != 0 {
		t.Fatalf("unuploaded event was lost: %+v", stats)
	}
}

func TestUploaderUploadsArtifactAndVerifiesChecksum(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	content := []byte("artifact content")
	artifactID := testExecutionID(t)
	if err := store.SaveArtifact(executionID, artifactID, content); err != nil {
		t.Fatalf("save artifact: %v", err)
	}
	sum := sha256.Sum256(content)
	if _, err := store.Append(executionID, KindArtifact, ArtifactPayload{
		ArtifactID:   artifactID,
		ArtifactType: "final_report",
		SHA256:       hex.EncodeToString(sum[:]),
		SizeBytes:    int64(len(content)),
		MetadataJSON: "{}",
	}); err != nil {
		t.Fatalf("append artifact: %v", err)
	}

	reporter := &fakeReporter{}
	uploader := newTestUploader(t, store, reporter)
	if err := uploader.ProcessOnce(context.Background(), executionID, "claim-token"); err != nil {
		t.Fatalf("process once: %v", err)
	}
	if len(reporter.artifactUploads) != 1 {
		t.Fatalf("artifact was not uploaded: %+v", reporter.artifactUploads)
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Uploaded != 1 || stats.UploadedArtifacts != 1 {
		t.Fatalf("artifact was not marked uploaded: %+v", stats)
	}
}

func TestUploaderRejectsHubChecksumMismatch(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	content := []byte("artifact content")
	artifactID := testExecutionID(t)
	if err := store.SaveArtifact(executionID, artifactID, content); err != nil {
		t.Fatalf("save artifact: %v", err)
	}
	sum := sha256.Sum256(content)
	if _, err := store.Append(executionID, KindArtifact, ArtifactPayload{
		ArtifactID:   artifactID,
		ArtifactType: "final_report",
		SHA256:       hex.EncodeToString(sum[:]),
		SizeBytes:    int64(len(content)),
	}); err != nil {
		t.Fatalf("append artifact: %v", err)
	}

	reporter := &fakeReporter{artifactResult: &client.ArtifactResult{
		ArtifactID: artifactID, SizeBytes: int64(len(content)),
		SHA256: strings.Repeat("0", 64),
	}}
	uploader := newTestUploader(t, store, reporter)
	if err := uploader.ProcessOnce(context.Background(), executionID, "claim-token"); err != nil {
		t.Fatalf("process once: %v", err)
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.FailedPermanent != 1 {
		t.Fatalf("checksum mismatch was not permanent: %+v", stats)
	}
}

func TestUploaderBackoffIsBounded(t *testing.T) {
	uploader, err := NewUploader(UploaderConfig{
		Store:       testStore(t, StoreConfig{}),
		Reporter:    &fakeReporter{},
		BaseBackoff: time.Second,
		MaxBackoff:  4 * time.Second,
	})
	if err != nil {
		t.Fatalf("new uploader: %v", err)
	}
	if uploader.backoff(1) != time.Second {
		t.Fatalf("unexpected first backoff: %v", uploader.backoff(1))
	}
	if uploader.backoff(2) != 2*time.Second {
		t.Fatalf("unexpected second backoff: %v", uploader.backoff(2))
	}
	for attempt := 3; attempt < 10; attempt++ {
		if uploader.backoff(attempt) != 4*time.Second {
			t.Fatalf("backoff %d was not capped: %v", attempt, uploader.backoff(attempt))
		}
	}
}

func TestUploaderDoesNotLeaveLaterEventsUploading(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	appendTestLog(t, store, executionID, "before step")
	if _, err := store.Append(executionID, KindStep, StepPayload{
		StepIndex: 1, StepName: "opencode_step_1", Status: "running",
	}); err != nil {
		t.Fatalf("append step: %v", err)
	}
	appendTestLog(t, store, executionID, "after step")

	reporter := &fakeReporter{stepFailures: 1, stepError: &client.APIError{
		Operation: "upsert_step", StatusCode: 409, Code: "lease_expired",
	}}
	uploader := newTestUploader(t, store, reporter)
	err := uploader.ProcessOnce(context.Background(), executionID, "claim-token")
	if !errors.Is(err, ErrUploadLeaseLost) {
		t.Fatalf("want ErrUploadLeaseLost, got %v", err)
	}
	stats, statsErr := store.Stats(executionID)
	if statsErr != nil {
		t.Fatalf("stats: %v", statsErr)
	}
	if stats.Uploading != 0 {
		t.Fatalf("later events were left in uploading: %+v", stats)
	}
	if stats.Uploaded != 2 || stats.Pending != 1 {
		t.Fatalf("unexpected queue state: %+v", stats)
	}
}

type flakyReporter struct {
	mu       sync.Mutex
	attempts int
	logs     int
}

func (reporter *flakyReporter) AppendLogs(
	ctx context.Context, executionID, claimToken string, entries []client.LogEntry,
) (*client.LogsResult, error) {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	reporter.attempts++
	if reporter.attempts%3 == 0 {
		return nil, client.ErrServer
	}
	reporter.logs += len(entries)
	return &client.LogsResult{Accepted: len(entries)}, nil
}

func (reporter *flakyReporter) UpsertStep(
	ctx context.Context, executionID, claimToken string, update client.StepUpdate,
) (*client.StepResult, error) {
	return &client.StepResult{StepIndex: update.StepIndex, Status: update.Status}, nil
}

func (reporter *flakyReporter) ReportCommand(
	ctx context.Context, executionID, claimToken string, report client.CommandReport,
) (*client.CommandResult, error) {
	return &client.CommandResult{CommandSeq: 1, Created: true}, nil
}

func (reporter *flakyReporter) UploadArtifact(
	ctx context.Context, executionID, claimToken string, upload client.ArtifactUpload,
	content io.Reader,
) (*client.ArtifactResult, error) {
	io.Copy(io.Discard, content)
	return &client.ArtifactResult{ArtifactID: upload.ArtifactID,
		SizeBytes: upload.SizeBytes, SHA256: upload.SHA256}, nil
}

func TestUploaderConcurrentExecutionsReachUploadedState(t *testing.T) {
	store := testStore(t, StoreConfig{MaxEventsPerExecution: 500})
	reporter := &flakyReporter{}
	uploader, err := NewUploader(UploaderConfig{
		Store:       store,
		Reporter:    reporter,
		MaxAttempts: 6,
		BaseBackoff: time.Millisecond,
		MaxBackoff:  2 * time.Millisecond,
		BatchSize:   10,
		Sleep:       func(ctx context.Context, duration time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("new uploader: %v", err)
	}

	const executionCount = 4
	const eventsPerExecution = 12
	executionIDs := make([]string, 0, executionCount)
	for index := 0; index < executionCount; index++ {
		executionID := beginTestExecution(t, store)
		executionIDs = append(executionIDs, executionID)
		for number := 0; number < eventsPerExecution; number++ {
			appendTestLog(t, store, executionID, "concurrent event")
		}
	}

	var waitGroup sync.WaitGroup
	errorsByExecution := make(chan error, executionCount)
	for _, executionID := range executionIDs {
		waitGroup.Add(1)
		go func(id string) {
			defer waitGroup.Done()
			for attempt := 0; attempt < 3; attempt++ {
				if err := uploader.ProcessOnce(context.Background(), id, "claim-token"); err != nil {
					continue
				}
				stats, statsErr := store.Stats(id)
				if statsErr != nil {
					errorsByExecution <- statsErr
					return
				}
				if stats.Pending == 0 && stats.Uploading == 0 {
					return
				}
			}
			errorsByExecution <- errors.New("events were not uploaded")
		}(executionID)
	}
	waitGroup.Wait()
	close(errorsByExecution)
	for err := range errorsByExecution {
		t.Fatalf("concurrent upload failed: %v", err)
	}

	for _, executionID := range executionIDs {
		stats, statsErr := store.Stats(executionID)
		if statsErr != nil {
			t.Fatalf("stats: %v", statsErr)
		}
		if stats.Uploaded != eventsPerExecution || stats.Pending != 0 || stats.Uploading != 0 {
			t.Fatalf("execution %s ended with %+v", executionID, stats)
		}
	}
}

func TestUploaderRetriesArtifactUploadInProgress(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	artifactID, checksum := saveTestArtifact(t, store, executionID, "in progress")

	reporter := &fakeReporter{
		artifactFailures: 1,
		artifactError: &client.APIError{
			Operation: "upload_artifact", StatusCode: 409, Code: "conflict",
			Reason: "upload_in_progress",
		},
	}
	uploader := newTestUploader(t, store, reporter)
	if err := uploader.ProcessOnce(context.Background(), executionID, "claim-token"); err != nil {
		t.Fatalf("process once: %v", err)
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Uploaded != 1 || stats.UploadedArtifacts != 1 {
		t.Fatalf("artifact retry did not succeed: %+v", stats)
	}
	if len(reporter.artifactUploads) != 1 || reporter.artifactUploads[0].ArtifactID != artifactID ||
		reporter.artifactUploads[0].SHA256 != checksum {
		t.Fatalf("unexpected artifact upload: %+v", reporter.artifactUploads)
	}
}

func TestUploaderMarksArtifactChecksumConflictAsPermanent(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	saveTestArtifact(t, store, executionID, "checksum")

	reporter := &fakeReporter{
		artifactFailures: 10,
		artifactError: &client.APIError{
			Operation: "upload_artifact", StatusCode: 409, Code: "conflict",
			Reason: "checksum_mismatch",
		},
	}
	uploader := newTestUploader(t, store, reporter)
	if err := uploader.ProcessOnce(context.Background(), executionID, "claim-token"); err != nil {
		t.Fatalf("process once: %v", err)
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.FailedPermanent != 1 || stats.Pending != 0 {
		t.Fatalf("checksum conflict was not permanent: %+v", stats)
	}
}

func saveTestArtifact(
	t *testing.T, store *Store, executionID, content string,
) (string, string) {
	t.Helper()
	artifactID := testExecutionID(t)
	payload := []byte(content)
	if err := store.SaveArtifact(executionID, artifactID, payload); err != nil {
		t.Fatalf("save artifact: %v", err)
	}
	sum := sha256.Sum256(payload)
	checksum := hex.EncodeToString(sum[:])
	if _, err := store.Append(executionID, KindArtifact, ArtifactPayload{
		ArtifactID:   artifactID,
		ArtifactType: "final_report",
		SHA256:       checksum,
		SizeBytes:    int64(len(payload)),
		MetadataJSON: "{}",
	}); err != nil {
		t.Fatalf("append artifact: %v", err)
	}
	return artifactID, checksum
}

// P3-03: Unregister/CancelExecution 只取消本 execution 的上传 context，
// 不影响其他 execution；在途取消不误报成功，事件保留可重试。
func TestUploaderCancelExecutionIsolation(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionA := beginTestExecution(t, store)
	executionB := beginTestExecution(t, store)
	appendTestLog(t, store, executionA, "a-log")
	appendTestLog(t, store, executionB, "b-log")
	reporter := &fakeReporter{}
	uploader := newTestUploader(t, store, reporter)
	if err := uploader.Register(executionA, "token-a"); err != nil {
		t.Fatalf("register A: %v", err)
	}
	if err := uploader.Register(executionB, "token-b"); err != nil {
		t.Fatalf("register B: %v", err)
	}
	execCtxA, _ := uploader.execContextFor(executionA)
	if execCtxA == nil {
		t.Fatal("per-execution context must exist after Register")
	}
	uploader.CancelExecution(executionA)
	if execCtxA.Err() == nil {
		t.Fatal("CancelExecution must cancel this execution context")
	}
	if err := uploader.ProcessOnce(execCtxA, executionA, "token-a"); err == nil {
		t.Fatal("cancelled per-execution context must not report upload success")
	}
	statsA, err := store.Stats(executionA)
	if err != nil {
		t.Fatalf("stats A: %v", err)
	}
	if statsA.Uploaded != 0 {
		t.Fatalf("A uploaded=%d, want 0 after cancel (no false success)", statsA.Uploaded)
	}
	// B 不受影响：可正常上报。
	if err := uploader.ProcessOnce(context.Background(), executionB, "token-b"); err != nil {
		t.Fatalf("process B after A cancel: %v", err)
	}
	statsB, err := store.Stats(executionB)
	if err != nil {
		t.Fatalf("stats B: %v", err)
	}
	if statsB.Pending+statsB.Uploading != 0 {
		t.Fatalf("B pending=%d uploading=%d, want drained", statsB.Pending, statsB.Uploading)
	}
	uploader.Unregister(executionA)
	uploader.Unregister(executionB)
}
