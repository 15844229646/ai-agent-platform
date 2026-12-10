package results

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testStore(t *testing.T, config StoreConfig) *Store {
	t.Helper()
	if config.Root == "" {
		config.Root = t.TempDir()
	}
	store, err := Open(config)
	if err != nil {
		t.Fatalf("open result store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close result store: %v", err)
		}
	})
	return store
}

func testExecutionID(t *testing.T) string {
	t.Helper()
	generated, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("generate uuid: %v", err)
	}
	return generated.String()
}

func beginTestExecution(t *testing.T, store *Store) string {
	t.Helper()
	executionID := testExecutionID(t)
	err := store.BeginExecution(ExecutionMeta{
		ExecutionID: executionID,
		TaskID:      testExecutionID(t),
		WorkerID:    testExecutionID(t),
		ProjectRoot: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("begin execution: %v", err)
	}
	return executionID
}

func appendTestLog(t *testing.T, store *Store, executionID, content string) *Event {
	t.Helper()
	event, err := store.Append(executionID, KindLog, LogPayload{
		Level:     "info",
		Content:   content,
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("append log: %v", err)
	}
	return event
}

func TestStoreAppendAssignsMonotonicSequence(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)

	first := appendTestLog(t, store, executionID, "one")
	second := appendTestLog(t, store, executionID, "two")
	third := appendTestLog(t, store, executionID, "three")

	if first.Sequence != 1 || second.Sequence != 2 || third.Sequence != 3 {
		t.Fatalf("unexpected sequences: %d %d %d",
			first.Sequence, second.Sequence, third.Sequence)
	}
	if first.EventID == second.EventID || second.EventID == third.EventID {
		t.Fatalf("event ids are not unique: %s %s %s",
			first.EventID, second.EventID, third.EventID)
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Pending != 3 || stats.Total != 3 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestStoreRejectsUnknownExecution(t *testing.T) {
	store := testStore(t, StoreConfig{})
	_, err := store.Append(testExecutionID(t), KindLog, LogPayload{Level: "info", Content: "x"})
	if !errors.Is(err, ErrExecutionNotFound) {
		t.Fatalf("want ErrExecutionNotFound, got %v", err)
	}
}

func TestStoreRejectsUnknownKind(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	_, err := store.Append(executionID, EventKind("bogus"), map[string]string{"x": "y"})
	if !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("want ErrInvalidEvent, got %v", err)
	}
}

func TestStoreRecoveryResetsUploadingAndKeepsUploaded(t *testing.T) {
	root := t.TempDir()
	store, err := Open(StoreConfig{Root: root})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	executionID := beginTestExecution(t, store)
	uploaded := appendTestLog(t, store, executionID, "uploaded")
	uploading := appendTestLog(t, store, executionID, "uploading")
	if err := store.MarkUploaded(executionID, uploaded.EventID); err != nil {
		t.Fatalf("mark uploaded: %v", err)
	}
	claimed, err := store.ClaimPending(executionID, 10)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(claimed) != 1 || claimed[0].EventID != uploading.EventID {
		t.Fatalf("unexpected claimed events: %+v", claimed)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(StoreConfig{Root: root})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	stats, err := reopened.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Uploaded != 1 || stats.Pending != 1 || stats.Uploading != 0 {
		t.Fatalf("uploading was not recovered to pending: %+v", stats)
	}
	reclaimed, err := reopened.ClaimPending(executionID, 10)
	if err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if len(reclaimed) != 1 || reclaimed[0].EventID != uploading.EventID {
		t.Fatalf("unexpected reclaimed events: %+v", reclaimed)
	}
}

func TestStoreUploadedStatusPersistsAcrossReopen(t *testing.T) {
	root := t.TempDir()
	store, err := Open(StoreConfig{Root: root})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	executionID := beginTestExecution(t, store)
	event := appendTestLog(t, store, executionID, "done")
	if err := store.MarkUploaded(executionID, event.EventID); err != nil {
		t.Fatalf("mark uploaded: %v", err)
	}
	store.Close()

	reopened, err := Open(StoreConfig{Root: root})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	stats, err := reopened.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Uploaded != 1 || stats.Pending != 0 {
		t.Fatalf("uploaded status did not persist: %+v", stats)
	}
}

func TestStorePermanentFailureIsRetained(t *testing.T) {
	root := t.TempDir()
	store, err := Open(StoreConfig{Root: root})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	executionID := beginTestExecution(t, store)
	event := appendTestLog(t, store, executionID, "rejected")
	if _, err := store.ClaimPending(executionID, 1); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := store.MarkPermanent(executionID, event.EventID,
		errors.New("invalid request")); err != nil {
		t.Fatalf("mark permanent: %v", err)
	}
	store.Close()

	reopened, err := Open(StoreConfig{Root: root})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	stats, err := reopened.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.FailedPermanent != 1 || stats.Pending != 0 {
		t.Fatalf("permanent failure was not retained: %+v", stats)
	}
}

func TestStoreCapacityLimitsEvents(t *testing.T) {
	store := testStore(t, StoreConfig{MaxEventsPerExecution: 2})
	executionID := beginTestExecution(t, store)
	appendTestLog(t, store, executionID, "one")
	appendTestLog(t, store, executionID, "two")
	_, err := store.Append(executionID, KindLog, LogPayload{Level: "info", Content: "three"})
	if !errors.Is(err, ErrStoreFull) {
		t.Fatalf("want ErrStoreFull, got %v", err)
	}
}

func TestStoreCapacityLimitsBytes(t *testing.T) {
	store := testStore(t, StoreConfig{MaxBytesPerExecution: 256})
	executionID := beginTestExecution(t, store)
	_, err := store.Append(executionID, KindLog, LogPayload{
		Level: "info", Content: string(make([]byte, 512)),
	})
	if !errors.Is(err, ErrStoreFull) {
		t.Fatalf("want ErrStoreFull, got %v", err)
	}
}

func TestStoreWriteFailureDoesNotKeepMemoryEvent(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)

	originalWrite := storeWriteFile
	storeWriteFile = func(file *os.File, content []byte) error {
		return errors.New("injected write failure")
	}
	defer func() { storeWriteFile = originalWrite }()
	_, err := store.Append(executionID, KindLog, LogPayload{Level: "info", Content: "boom"})
	if err == nil {
		t.Fatal("expected append failure")
	}
	stats, statsErr := store.Stats(executionID)
	if statsErr != nil {
		t.Fatalf("stats: %v", statsErr)
	}
	if stats.Total != 0 {
		t.Fatalf("failed append left an in-memory event: %+v", stats)
	}
}

func TestStoreConcurrentAppendProducesUniqueSequence(t *testing.T) {
	store := testStore(t, StoreConfig{MaxEventsPerExecution: 200})
	executionID := beginTestExecution(t, store)

	const workers = 40
	var waitGroup sync.WaitGroup
	waitGroup.Add(workers)
	sequences := make(chan int64, workers)
	for index := 0; index < workers; index++ {
		go func(number int) {
			defer waitGroup.Done()
			event, err := store.Append(executionID, KindLog, LogPayload{
				Level: "info", Content: fmt.Sprintf("worker-%d", number),
			})
			if err != nil {
				t.Errorf("append: %v", err)
				return
			}
			sequences <- event.Sequence
		}(index)
	}
	waitGroup.Wait()
	close(sequences)

	seen := make(map[int64]struct{}, workers)
	for sequence := range sequences {
		if _, exists := seen[sequence]; exists {
			t.Fatalf("duplicate sequence %d", sequence)
		}
		seen[sequence] = struct{}{}
	}
	if len(seen) != workers {
		t.Fatalf("expected %d sequences, got %d", workers, len(seen))
	}
	stats, err := store.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Total != workers {
		t.Fatalf("expected %d events, got %d", workers, stats.Total)
	}
}

func TestStoreRecoversFromCorruptEventLine(t *testing.T) {
	root := t.TempDir()
	store, err := Open(StoreConfig{Root: root})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	executionID := beginTestExecution(t, store)
	appendTestLog(t, store, executionID, "valid")
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	eventsPath := filepath.Join(root, executionID, "events.jsonl")
	file, err := os.OpenFile(eventsPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open events: %v", err)
	}
	if _, err := file.WriteString("{not-json}\n"); err != nil {
		t.Fatalf("write corrupt line: %v", err)
	}
	file.Close()

	reopened, err := Open(StoreConfig{Root: root})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	stats, err := reopened.Stats(executionID)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.Total != 1 {
		t.Fatalf("valid event was not preserved: %+v", stats)
	}
	if len(reopened.Warnings()) == 0 {
		t.Fatal("corrupt line did not produce a recovery warning")
	}
}

func TestStoreArtifactAndSummaryRoundTrip(t *testing.T) {
	store := testStore(t, StoreConfig{})
	executionID := beginTestExecution(t, store)
	artifactID := testExecutionID(t)
	content := []byte("artifact-content")
	if err := store.SaveArtifact(executionID, artifactID, content); err != nil {
		t.Fatalf("save artifact: %v", err)
	}
	size, err := store.ArtifactSize(executionID, artifactID)
	if err != nil || size != int64(len(content)) {
		t.Fatalf("artifact size = %d, err = %v", size, err)
	}
	file, err := store.OpenArtifact(executionID, artifactID)
	if err != nil {
		t.Fatalf("open artifact: %v", err)
	}
	read, err := os.ReadFile(file.Name())
	file.Close()
	if err != nil || string(read) != string(content) {
		t.Fatalf("artifact content mismatch: %q, err = %v", string(read), err)
	}

	summary := Summary{ExecutionID: executionID, TaskID: "task", RuntimeOutcome: "completed"}
	if err := store.SaveSummary(executionID, summary); err != nil {
		t.Fatalf("save summary: %v", err)
	}
	var loaded Summary
	if err := store.LoadSummary(executionID, &loaded); err != nil {
		t.Fatalf("load summary: %v", err)
	}
	if loaded.RuntimeOutcome != "completed" {
		t.Fatalf("summary round trip failed: %+v", loaded)
	}
}

func TestStoreCleanupKeepsExecutionWithPendingEvents(t *testing.T) {
	root := t.TempDir()
	store, err := Open(StoreConfig{Root: root, MaxExecutions: 1})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer store.Close()

	first := beginTestExecution(t, store)
	appendTestLog(t, store, first, "pending")
	if err := store.SaveSummary(first, Summary{ExecutionID: first}); err != nil {
		t.Fatalf("save summary: %v", err)
	}

	second := testExecutionID(t)
	err = store.BeginExecution(ExecutionMeta{ExecutionID: second, TaskID: testExecutionID(t)})
	if !errors.Is(err, ErrStoreFull) {
		t.Fatalf("want ErrStoreFull while first execution is pending, got %v", err)
	}

	events, err := store.ClaimPending(first, 10)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	for _, event := range events {
		if err := store.MarkUploaded(first, event.EventID); err != nil {
			t.Fatalf("mark uploaded: %v", err)
		}
	}
	err = store.BeginExecution(ExecutionMeta{ExecutionID: second, TaskID: testExecutionID(t)})
	if err != nil {
		t.Fatalf("begin second execution after cleanup: %v", err)
	}
	executions := store.Executions()
	if len(executions) != 1 || executions[0] != second {
		t.Fatalf("first execution was not cleaned up: %+v", executions)
	}
}

func TestStoreCleanupRemovesOnlyFinishedExecutions(t *testing.T) {
	root := t.TempDir()
	store, err := Open(StoreConfig{Root: root, MaxExecutions: 2})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer store.Close()

	first := beginTestExecution(t, store)
	event := appendTestLog(t, store, first, "done")
	if _, err := store.ClaimPending(first, 1); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := store.MarkUploaded(first, event.EventID); err != nil {
		t.Fatalf("mark uploaded: %v", err)
	}
	if err := store.SaveSummary(first, Summary{ExecutionID: first}); err != nil {
		t.Fatalf("save summary: %v", err)
	}

	second := beginTestExecution(t, store)
	third := beginTestExecution(t, store)

	// 超出上限时由 BeginExecution 自动腾位，只删除已完成且全部上报的记录。
	executions := store.Executions()
	if len(executions) != 2 || executions[0] != second || executions[1] != third {
		t.Fatalf("unexpected retained executions: %+v", executions)
	}
	if _, err := os.Stat(filepath.Join(root, first)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("finished execution directory was not removed: %v", err)
	}

	cleanup, err := store.Cleanup(context.Background())
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if cleanup.RemovedExecutions != 0 {
		t.Fatalf("cleanup removed an unfinished execution: %+v", cleanup)
	}
}

func TestStoreCleanupRemovesPermanentlyRejectedExecution(t *testing.T) {
	root := t.TempDir()
	store, err := Open(StoreConfig{Root: root, MaxExecutions: 1})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer store.Close()

	first := beginTestExecution(t, store)
	event := appendTestLog(t, store, first, "rejected")
	if _, err := store.ClaimPending(first, 1); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := store.MarkPermanent(first, event.EventID, errors.New("invalid request")); err != nil {
		t.Fatalf("mark permanent: %v", err)
	}
	if err := store.SaveSummary(first, Summary{ExecutionID: first}); err != nil {
		t.Fatalf("save summary: %v", err)
	}

	second := testExecutionID(t)
	if err := store.BeginExecution(ExecutionMeta{ExecutionID: second, TaskID: testExecutionID(t)}); err != nil {
		t.Fatalf("begin execution after permanent failure: %v", err)
	}
	executions := store.Executions()
	if len(executions) != 1 || executions[0] != second {
		t.Fatalf("permanently rejected execution was not removed: %+v", executions)
	}
}
