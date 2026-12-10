package results

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/acmpjob/ai-agent-platform/internal/security"
)

// 本地存储上限。数值按单 Execution 的典型事件量估算，避免无限磁盘占用。
const (
	defaultMaxEventsPerExecution  = 5000
	defaultMaxBytesPerExecution   = 32 << 20
	defaultMaxExecutions          = 50
	defaultMaxArtifactBytes       = 48 << 20
	statusCompactionFactor        = 4
	statusCompactionMinimumExcess = 128
	maxStoredErrorLength          = 500
)

var (
	// ErrStoreFull 表示本地结果存储达到容量上限。
	ErrStoreFull = errors.New("result store capacity exceeded")
	// ErrExecutionNotFound 表示本地没有该 Execution 的记录。
	ErrExecutionNotFound = errors.New("result execution not found")
	// ErrInvalidEvent 表示事件字段不合法。
	ErrInvalidEvent = errors.New("invalid result event")
)

// 文件写入钩子，测试可注入失败；生产使用默认实现。
var (
	storeWriteFile = func(file *os.File, content []byte) error {
		for len(content) > 0 {
			written, err := file.Write(content)
			if err != nil {
				return err
			}
			content = content[written:]
		}
		return nil
	}
	storeSyncFile = func(file *os.File) error { return file.Sync() }
)

// StoreConfig 是本地结果存储配置。
type StoreConfig struct {
	Root                         string
	MaxEventsPerExecution        int
	MaxBytesPerExecution         int64
	MaxExecutions                int
	MaxArtifactBytesPerExecution int64
	Now                          func() time.Time
}

// Store 管理所有 Execution 的本地事件与产物副本。
type Store struct {
	config StoreConfig

	mu         sync.Mutex
	warningsMu sync.Mutex
	executions map[string]*executionStore
	warnings   []string
}

type executionStore struct {
	meta ExecutionMeta
	dir  string

	mu            sync.Mutex
	events        []*Event
	byID          map[string]*Event
	nextSequence  int64
	eventBytes    int64
	artifactBytes int64
	statusLines   int

	eventsFile *os.File
	statusFile *os.File
	closed     bool
}

type statusRecord struct {
	EventID   string      `json:"event_id"`
	Status    EventStatus `json:"status"`
	Attempts  int         `json:"attempts"`
	UpdatedAt time.Time   `json:"updated_at"`
	LastError string      `json:"last_error,omitempty"`
}

// Open 读取并恢复已有记录；不存在的目录会被创建。
//
// 恢复规则：status=uploading 一律改回 pending，因为进程崩溃时无法确认 Hub 是否已收到。
func Open(config StoreConfig) (*Store, error) {
	root := strings.TrimSpace(config.Root)
	if root == "" {
		return nil, errors.New("result store root must not be empty")
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve result store root: %w", err)
	}
	if err := os.MkdirAll(absoluteRoot, 0o700); err != nil {
		return nil, fmt.Errorf("create result store root: %w", err)
	}
	config.Root = absoluteRoot
	if config.MaxEventsPerExecution <= 0 {
		config.MaxEventsPerExecution = defaultMaxEventsPerExecution
	}
	if config.MaxBytesPerExecution <= 0 {
		config.MaxBytesPerExecution = defaultMaxBytesPerExecution
	}
	if config.MaxExecutions <= 0 {
		config.MaxExecutions = defaultMaxExecutions
	}
	if config.MaxArtifactBytesPerExecution <= 0 {
		config.MaxArtifactBytesPerExecution = defaultMaxArtifactBytes
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	store := &Store{config: config, executions: make(map[string]*executionStore)}

	entries, err := os.ReadDir(absoluteRoot)
	if err != nil {
		return nil, fmt.Errorf("read result store root: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		executionDir := filepath.Join(absoluteRoot, entry.Name())
		execution, loadErr := store.loadExecution(executionDir)
		if loadErr != nil {
			store.appendWarning(fmt.Sprintf("skip result directory %s: %v", entry.Name(), loadErr))
			continue
		}
		if execution == nil {
			continue
		}
		if _, exists := store.executions[execution.meta.ExecutionID]; exists {
			execution.close()
			store.appendWarning(fmt.Sprintf("duplicate result execution %s in %s", execution.meta.ExecutionID, entry.Name()))
			continue
		}
		store.executions[execution.meta.ExecutionID] = execution
	}
	return store, nil
}

// Warnings 返回恢复阶段发现但未中断启动的问题。
func (store *Store) Warnings() []string {
	store.warningsMu.Lock()
	defer store.warningsMu.Unlock()
	return append([]string(nil), store.warnings...)
}

func (store *Store) appendWarning(message string) {
	store.warningsMu.Lock()
	defer store.warningsMu.Unlock()
	store.warnings = append(store.warnings, message)
}

func (store *Store) loadExecution(directory string) (*executionStore, error) {
	metaRaw, err := os.ReadFile(filepath.Join(directory, "meta.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read meta.json: %w", err)
	}
	var meta ExecutionMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return nil, fmt.Errorf("parse meta.json: %w", err)
	}
	if _, err := uuid.Parse(meta.ExecutionID); err != nil {
		return nil, fmt.Errorf("invalid execution_id in meta.json")
	}
	if filepath.Base(directory) != meta.ExecutionID {
		return nil, fmt.Errorf("execution directory does not match meta.json")
	}

	execution := &executionStore{
		meta: meta,
		dir:  directory,
		byID: make(map[string]*Event),
	}

	eventsPath := filepath.Join(directory, "events.jsonl")
	eventsFile, err := os.Open(eventsPath)
	if errors.Is(err, os.ErrNotExist) {
		eventsFile = nil
	} else if err != nil {
		return nil, fmt.Errorf("open events.jsonl: %w", err)
	}
	if eventsFile != nil {
		scanner := bufio.NewScanner(eventsFile)
		scanner.Buffer(make([]byte, 64*1024), 8<<20)
		lineNumber := 0
		for scanner.Scan() {
			lineNumber++
			line := scanner.Bytes()
			if len(strings.TrimSpace(string(line))) == 0 {
				continue
			}
			var event Event
			if err := json.Unmarshal(line, &event); err != nil {
				store.appendWarning(fmt.Sprintf("events.jsonl line %d is invalid: %v", lineNumber, err))
				continue
			}
			if event.EventID == "" || event.ExecutionID != meta.ExecutionID || event.Sequence <= 0 {
				store.appendWarning(fmt.Sprintf("events.jsonl line %d has invalid identity", lineNumber))
				continue
			}
			if _, exists := execution.byID[event.EventID]; exists {
				store.appendWarning(fmt.Sprintf("events.jsonl line %d duplicates %s", lineNumber, event.EventID))
				continue
			}
			event.Status = StatusPending
			event.LastError = ""
			eventCopy := event
			execution.events = append(execution.events, &eventCopy)
			execution.byID[event.EventID] = &eventCopy
			if event.Sequence >= execution.nextSequence {
				execution.nextSequence = event.Sequence + 1
			}
		}
		if err := scanner.Err(); err != nil {
			eventsFile.Close()
			return nil, fmt.Errorf("scan events.jsonl: %w", err)
		}
		eventsFile.Close()
	}

	statusPath := filepath.Join(directory, "status.jsonl")
	statusFile, err := os.Open(statusPath)
	if errors.Is(err, os.ErrNotExist) {
		statusFile = nil
	} else if err != nil {
		return nil, fmt.Errorf("open status.jsonl: %w", err)
	}
	if statusFile != nil {
		scanner := bufio.NewScanner(statusFile)
		scanner.Buffer(make([]byte, 32*1024), 1<<20)
		for scanner.Scan() {
			var record statusRecord
			if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
				store.appendWarning(fmt.Sprintf("status.jsonl contains invalid line for %s: %v", meta.ExecutionID, err))
				continue
			}
			event := execution.byID[record.EventID]
			if event == nil {
				continue
			}
			event.Status = record.Status
			event.Attempts = record.Attempts
			event.LastError = record.LastError
			if !record.UpdatedAt.IsZero() {
				event.UpdatedAt = record.UpdatedAt
			}
			execution.statusLines++
		}
		if err := scanner.Err(); err != nil {
			statusFile.Close()
			return nil, fmt.Errorf("scan status.jsonl: %w", err)
		}
		statusFile.Close()
	}

	for _, event := range execution.events {
		if event.Status == StatusUploading {
			event.Status = StatusPending
		}
	}

	if stat, err := os.Stat(eventsPath); err == nil {
		execution.eventBytes = stat.Size()
	}
	artifactBytes, err := directorySize(filepath.Join(directory, "artifacts"))
	if err != nil {
		return nil, fmt.Errorf("measure artifacts: %w", err)
	}
	execution.artifactBytes = artifactBytes

	execution.eventsFile, err = os.OpenFile(eventsPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open events.jsonl for append: %w", err)
	}
	execution.statusFile, err = os.OpenFile(statusPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		execution.eventsFile.Close()
		return nil, fmt.Errorf("open status.jsonl for append: %w", err)
	}
	return execution, nil
}

// BeginExecution 创建（或确认）一个本地执行记录。
//
// 已有同名记录时是幂等操作，不覆盖原元数据。
func (store *Store) BeginExecution(meta ExecutionMeta) error {
	if _, err := uuid.Parse(meta.ExecutionID); err != nil {
		return fmt.Errorf("%w: execution_id must be a UUID", ErrInvalidEvent)
	}
	meta.ProjectRoot = strings.TrimSpace(meta.ProjectRoot)

	store.mu.Lock()
	if _, exists := store.executions[meta.ExecutionID]; exists {
		store.mu.Unlock()
		return nil
	}
	count := len(store.executions)
	store.mu.Unlock()

	if count >= store.config.MaxExecutions {
		// 先腾出一个位置：只删除已经完成且全部上报的旧执行。
		if _, err := store.cleanup(context.Background(), store.config.MaxExecutions-1); err != nil {
			return err
		}
		store.mu.Lock()
		count = len(store.executions)
		store.mu.Unlock()
		if count >= store.config.MaxExecutions {
			return fmt.Errorf("%w: %d executions retained", ErrStoreFull, count)
		}
	}

	directory := filepath.Join(store.config.Root, meta.ExecutionID)
	if err := os.MkdirAll(filepath.Join(directory, "artifacts"), 0o700); err != nil {
		return fmt.Errorf("create result execution directory: %w", err)
	}
	now := store.config.Now().UTC()
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = now
	}
	meta.UpdatedAt = now
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("encode result meta: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(directory, "meta.json"), raw, 0o600); err != nil {
		return fmt.Errorf("write result meta: %w", err)
	}

	eventsFile, err := os.OpenFile(filepath.Join(directory, "events.jsonl"),
		os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("create events.jsonl: %w", err)
	}
	statusFile, err := os.OpenFile(filepath.Join(directory, "status.jsonl"),
		os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		eventsFile.Close()
		return fmt.Errorf("create status.jsonl: %w", err)
	}

	execution := &executionStore{
		meta:         meta,
		dir:          directory,
		byID:         make(map[string]*Event),
		nextSequence: 1,
		eventsFile:   eventsFile,
		statusFile:   statusFile,
	}

	store.mu.Lock()
	if _, exists := store.executions[meta.ExecutionID]; exists {
		store.mu.Unlock()
		execution.close()
		return nil
	}
	store.executions[meta.ExecutionID] = execution
	store.mu.Unlock()
	return nil
}

// Append 分配本地单调 Sequence 并持久化一条事件。
func (store *Store) Append(executionID string, kind EventKind, payload any) (*Event, error) {
	if !validKind(kind) {
		return nil, fmt.Errorf("%w: unknown kind %q", ErrInvalidEvent, kind)
	}
	if payload == nil {
		return nil, fmt.Errorf("%w: payload is required", ErrInvalidEvent)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode %s payload: %w", kind, err)
	}

	execution, err := store.execution(executionID)
	if err != nil {
		return nil, err
	}
	execution.mu.Lock()
	defer execution.mu.Unlock()
	if execution.closed {
		return nil, errors.New("result store execution is closed")
	}
	if len(execution.events) >= store.config.MaxEventsPerExecution {
		return nil, fmt.Errorf("%w: at most %d events per execution",
			ErrStoreFull, store.config.MaxEventsPerExecution)
	}

	now := store.config.Now().UTC()
	event := &Event{
		ExecutionID: executionID,
		Sequence:    execution.nextSequence,
		Kind:        kind,
		Status:      StatusPending,
		CreatedAt:   now,
		UpdatedAt:   now,
		Payload:     encoded,
	}
	event.EventID = formatEventID(executionID, event.Sequence)
	line, err := json.Marshal(event)
	if err != nil {
		return nil, fmt.Errorf("encode result event: %w", err)
	}
	line = append(line, '\n')
	if execution.eventBytes+int64(len(line)) > store.config.MaxBytesPerExecution {
		return nil, fmt.Errorf("%w: execution events exceed %d bytes",
			ErrStoreFull, store.config.MaxBytesPerExecution)
	}
	if err := storeWriteFile(execution.eventsFile, line); err != nil {
		return nil, fmt.Errorf("append result event: %w", err)
	}
	if err := storeSyncFile(execution.eventsFile); err != nil {
		return nil, fmt.Errorf("flush result event: %w", err)
	}

	execution.events = append(execution.events, event)
	execution.byID[event.EventID] = event
	execution.nextSequence++
	execution.eventBytes += int64(len(line))
	copy := *event
	return &copy, nil
}

// ClaimPending 把最多 limit 条 pending 事件标记为 uploading 并返回副本。
//
// uploading 只在本进程内有效；进程崩溃后 Open 会把它们恢复为 pending。
func (store *Store) ClaimPending(executionID string, limit int) ([]Event, error) {
	if limit <= 0 {
		return nil, nil
	}
	execution, err := store.execution(executionID)
	if err != nil {
		return nil, err
	}
	execution.mu.Lock()
	defer execution.mu.Unlock()

	claimed := make([]Event, 0, limit)
	for _, event := range execution.events {
		if len(claimed) >= limit {
			break
		}
		if event.Status != StatusPending {
			continue
		}
		if err := store.persistStatusLocked(execution, event, StatusUploading,
			event.Attempts, event.LastError); err != nil {
			return claimed, err
		}
		claimed = append(claimed, *event)
	}
	return claimed, nil
}

// NextPendingKind 返回按 Sequence 排序的第一条 pending 事件的类别。
//
// 没有待上报事件时返回空字符串。
func (store *Store) NextPendingKind(executionID string) (EventKind, error) {
	execution, err := store.execution(executionID)
	if err != nil {
		return "", err
	}
	execution.mu.Lock()
	defer execution.mu.Unlock()
	for _, event := range execution.events {
		if event.Status == StatusPending {
			return event.Kind, nil
		}
	}
	return "", nil
}

// ClaimPendingKind 只认领指定类别的事件，避免把暂时无法上传的其他事件挂在 uploading。
func (store *Store) ClaimPendingKind(
	executionID string, kind EventKind, limit int,
) ([]Event, error) {
	if limit <= 0 {
		return nil, nil
	}
	execution, err := store.execution(executionID)
	if err != nil {
		return nil, err
	}
	execution.mu.Lock()
	defer execution.mu.Unlock()

	claimed := make([]Event, 0, limit)
	for _, event := range execution.events {
		if len(claimed) >= limit {
			break
		}
		if event.Status != StatusPending || event.Kind != kind {
			continue
		}
		if err := store.persistStatusLocked(execution, event, StatusUploading,
			event.Attempts, event.LastError); err != nil {
			return claimed, err
		}
		claimed = append(claimed, *event)
	}
	return claimed, nil
}

// MarkUploaded 记录 Hub 已确认接收。
func (store *Store) MarkUploaded(executionID, eventID string) error {
	return store.updateEvent(executionID, eventID, func(event *Event) (EventStatus, int, string) {
		if event.Status == StatusUploaded {
			return StatusUploaded, event.Attempts, ""
		}
		return StatusUploaded, event.Attempts, ""
	})
}

// MarkRetry 记录一次可重试失败，事件回到 pending。
func (store *Store) MarkRetry(executionID, eventID string, cause error) error {
	message := storedErrorText(cause)
	return store.updateEvent(executionID, eventID, func(event *Event) (EventStatus, int, string) {
		return StatusPending, event.Attempts + 1, message
	})
}

// MarkPermanent 记录 Hub 明确拒绝，之后不再自动重试。
func (store *Store) MarkPermanent(executionID, eventID string, cause error) error {
	message := storedErrorText(cause)
	return store.updateEvent(executionID, eventID, func(event *Event) (EventStatus, int, string) {
		return StatusFailedPermanent, event.Attempts + 1, message
	})
}

func (store *Store) updateEvent(
	executionID, eventID string,
	decide func(*Event) (EventStatus, int, string),
) error {
	execution, err := store.execution(executionID)
	if err != nil {
		return err
	}
	execution.mu.Lock()
	defer execution.mu.Unlock()
	event := execution.byID[eventID]
	if event == nil {
		return fmt.Errorf("%w: %s", ErrInvalidEvent, eventID)
	}
	if event.Status == StatusUploaded {
		return nil
	}
	status, attempts, lastError := decide(event)
	return store.persistStatusLocked(execution, event, status, attempts, lastError)
}

func (store *Store) persistStatusLocked(
	execution *executionStore, event *Event, status EventStatus,
	attempts int, lastError string,
) error {
	record := statusRecord{
		EventID:   event.EventID,
		Status:    status,
		Attempts:  attempts,
		UpdatedAt: store.config.Now().UTC(),
		LastError: lastError,
	}
	line, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode status record: %w", err)
	}
	line = append(line, '\n')
	if err := storeWriteFile(execution.statusFile, line); err != nil {
		return fmt.Errorf("append status record: %w", err)
	}
	if err := storeSyncFile(execution.statusFile); err != nil {
		return fmt.Errorf("flush status record: %w", err)
	}
	event.Status = status
	event.Attempts = attempts
	event.LastError = lastError
	event.UpdatedAt = record.UpdatedAt
	execution.statusLines++
	if execution.statusLines > len(execution.events)*statusCompactionFactor+statusCompactionMinimumExcess {
		if err := store.compactStatusLocked(execution); err != nil {
			// 压缩失败不影响已经落盘的状态，只记录可观察的警告。
			store.appendWarning(fmt.Sprintf("compact status for %s: %v",
				execution.meta.ExecutionID, err))
		}
	}
	return nil
}

func (store *Store) compactStatusLocked(execution *executionStore) error {
	tempPath := filepath.Join(execution.dir, "status.jsonl.tmp")
	tempFile, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	writer := bufio.NewWriter(tempFile)
	for _, event := range execution.events {
		if event.Status == StatusPending {
			continue
		}
		record := statusRecord{
			EventID:   event.EventID,
			Status:    event.Status,
			Attempts:  event.Attempts,
			UpdatedAt: event.UpdatedAt,
			LastError: event.LastError,
		}
		line, err := json.Marshal(record)
		if err != nil {
			tempFile.Close()
			os.Remove(tempPath)
			return err
		}
		if _, err := writer.Write(append(line, '\n')); err != nil {
			tempFile.Close()
			os.Remove(tempPath)
			return err
		}
	}
	if err := writer.Flush(); err != nil {
		tempFile.Close()
		os.Remove(tempPath)
		return err
	}
	if err := tempFile.Sync(); err != nil {
		tempFile.Close()
		os.Remove(tempPath)
		return err
	}
	if err := tempFile.Close(); err != nil {
		os.Remove(tempPath)
		return err
	}

	execution.statusFile.Close()
	targetPath := filepath.Join(execution.dir, "status.jsonl")
	if err := os.Remove(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		os.Remove(tempPath)
		reopened, openErr := os.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if openErr == nil {
			execution.statusFile = reopened
		}
		return err
	}
	if err := os.Rename(tempPath, targetPath); err != nil {
		os.Remove(tempPath)
		reopened, openErr := os.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if openErr == nil {
			execution.statusFile = reopened
		}
		return err
	}
	reopened, err := os.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	execution.statusFile = reopened
	execution.statusLines = 0
	for _, event := range execution.events {
		if event.Status != StatusPending {
			execution.statusLines++
		}
	}
	return nil
}

// SaveArtifact 把产物副本写入 Execution 目录；容量超限时拒绝。
func (store *Store) SaveArtifact(executionID, artifactID string, content []byte) error {
	if _, err := uuid.Parse(artifactID); err != nil {
		return fmt.Errorf("%w: artifact_id must be a UUID", ErrInvalidEvent)
	}
	execution, err := store.execution(executionID)
	if err != nil {
		return err
	}
	execution.mu.Lock()
	defer execution.mu.Unlock()
	if execution.artifactBytes+int64(len(content)) > store.config.MaxArtifactBytesPerExecution {
		return fmt.Errorf("%w: execution artifacts exceed %d bytes",
			ErrStoreFull, store.config.MaxArtifactBytesPerExecution)
	}
	directory := filepath.Join(execution.dir, "artifacts")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create artifact directory: %w", err)
	}
	targetPath := filepath.Join(directory, artifactID+".bin")
	if err := writeFileAtomic(targetPath, content, 0o600); err != nil {
		return fmt.Errorf("write artifact copy: %w", err)
	}
	execution.artifactBytes += int64(len(content))
	return nil
}

// OpenArtifact 打开本地产物副本。
func (store *Store) OpenArtifact(executionID, artifactID string) (*os.File, error) {
	if _, err := uuid.Parse(artifactID); err != nil {
		return nil, fmt.Errorf("%w: artifact_id must be a UUID", ErrInvalidEvent)
	}
	execution, err := store.execution(executionID)
	if err != nil {
		return nil, err
	}
	return os.Open(filepath.Join(execution.dir, "artifacts", artifactID+".bin"))
}

// ArtifactSize 返回本地产物副本大小。
func (store *Store) ArtifactSize(executionID, artifactID string) (int64, error) {
	file, err := store.OpenArtifact(executionID, artifactID)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		return 0, err
	}
	return stat.Size(), nil
}

// SaveSummary 原子写入本地结果汇总。
func (store *Store) SaveSummary(executionID string, summary any) error {
	execution, err := store.execution(executionID)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return fmt.Errorf("encode result summary: %w", err)
	}
	return writeFileAtomic(filepath.Join(execution.dir, "summary.json"), raw, 0o600)
}

// LoadSummary 读取本地结果汇总。
func (store *Store) LoadSummary(executionID string, destination any) error {
	execution, err := store.execution(executionID)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(execution.dir, "summary.json"))
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, destination)
}

// Stats 返回某个 Execution 的队列统计。
func (store *Store) Stats(executionID string) (ExecutionStats, error) {
	execution, err := store.execution(executionID)
	if err != nil {
		return ExecutionStats{}, err
	}
	execution.mu.Lock()
	defer execution.mu.Unlock()
	stats := ExecutionStats{
		Total:         len(execution.events),
		EventBytes:    execution.eventBytes,
		ArtifactBytes: execution.artifactBytes,
		NextSequence:  execution.nextSequence,
	}
	for _, event := range execution.events {
		switch event.Status {
		case StatusPending:
			stats.Pending++
		case StatusUploading:
			stats.Uploading++
		case StatusUploaded:
			stats.Uploaded++
			if event.Kind == KindArtifact {
				stats.UploadedArtifacts++
			}
		case StatusFailedPermanent:
			stats.FailedPermanent++
		}
	}
	return stats, nil
}

// Executions 返回本地保留的 Execution ID（按创建时间升序）。
func (store *Store) Executions() []string {
	store.mu.Lock()
	defer store.mu.Unlock()
	type item struct {
		id        string
		createdAt time.Time
	}
	items := make([]item, 0, len(store.executions))
	for id, execution := range store.executions {
		items = append(items, item{id: id, createdAt: execution.meta.CreatedAt})
	}
	sort.Slice(items, func(left, right int) bool {
		return items[left].createdAt.Before(items[right].createdAt)
	})
	ids := make([]string, len(items))
	for index, item := range items {
		ids[index] = item.id
	}
	return ids
}

// Cleanup 把本地执行数压到 MaxExecutions 以内，删除已经全部上报的旧 Execution。
func (store *Store) Cleanup(ctx context.Context) (*CleanupResult, error) {
	return store.cleanup(ctx, store.config.MaxExecutions)
}

// cleanup 删除可移除的旧 Execution，直到剩余数量不超过 target。
func (store *Store) cleanup(ctx context.Context, target int) (*CleanupResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if target < 0 {
		target = 0
	}
	result := &CleanupResult{}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.executions) <= target {
		return result, nil
	}

	type candidate struct {
		id        string
		createdAt time.Time
	}
	candidates := make([]candidate, 0, len(store.executions))
	for executionID, execution := range store.executions {
		candidates = append(candidates, candidate{id: executionID, createdAt: execution.meta.CreatedAt})
	}
	sort.Slice(candidates, func(left, right int) bool {
		return candidates[left].createdAt.Before(candidates[right].createdAt)
	})

	for _, item := range candidates {
		if len(store.executions) <= target {
			break
		}
		execution := store.executions[item.id]
		if execution == nil {
			continue
		}
		if !store.removableLocked(execution) {
			result.KeptPending++
			continue
		}
		execution.mu.Lock()
		execution.closed = true
		execution.closeFiles()
		execution.mu.Unlock()
		if err := os.RemoveAll(execution.dir); err != nil {
			result.Failures = append(result.Failures, fmt.Sprintf("remove %s: %v", item.id, err))
			execution.mu.Lock()
			execution.closed = false
			execution.mu.Unlock()
			continue
		}
		delete(store.executions, item.id)
		result.RemovedExecutions++
	}
	if len(store.executions) > target {
		result.OverLimit = true
	}
	return result, nil
}

func (store *Store) removableLocked(execution *executionStore) bool {
	execution.mu.Lock()
	defer execution.mu.Unlock()
	summaryPath := filepath.Join(execution.dir, "summary.json")
	if _, err := os.Stat(summaryPath); err != nil {
		// 尚未写出结果汇总，说明执行可能仍在进行。
		return false
	}
	for _, event := range execution.events {
		// pending / uploading 说明 Hub 还没收到，必须保留；
		// uploaded 与 failed_permanent 都是终态（后者已被 Hub 明确拒绝，重试不可能成功）。
		if event.Status == StatusPending || event.Status == StatusUploading {
			return false
		}
	}
	return true
}

// Close 关闭所有文件句柄；未上报事件保留在磁盘。
func (store *Store) Close() error {
	store.mu.Lock()
	defer store.mu.Unlock()
	var firstErr error
	for _, execution := range store.executions {
		execution.mu.Lock()
		execution.closed = true
		if err := execution.closeFiles(); err != nil && firstErr == nil {
			firstErr = err
		}
		execution.mu.Unlock()
	}
	return firstErr
}

func (store *Store) execution(executionID string) (*executionStore, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	execution := store.executions[executionID]
	if execution == nil {
		return nil, fmt.Errorf("%w: %s", ErrExecutionNotFound, executionID)
	}
	return execution, nil
}

func (execution *executionStore) close() {
	execution.mu.Lock()
	defer execution.mu.Unlock()
	execution.closed = true
	execution.closeFiles()
}

func (execution *executionStore) closeFiles() error {
	var firstErr error
	if execution.eventsFile != nil {
		if err := execution.eventsFile.Close(); err != nil {
			firstErr = err
		}
		execution.eventsFile = nil
	}
	if execution.statusFile != nil {
		if err := execution.statusFile.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		execution.statusFile = nil
	}
	return firstErr
}

func validKind(kind EventKind) bool {
	switch kind {
	case KindLog, KindStep, KindCommand, KindArtifact:
		return true
	}
	return false
}

func formatEventID(executionID string, sequence int64) string {
	return executionID + "-" + strconv.FormatInt(sequence, 10)
}

func storedErrorText(err error) string {
	if err == nil {
		return ""
	}
	text := security.Redact(err.Error())
	runes := []rune(text)
	if len(runes) > maxStoredErrorLength {
		text = string(runes[:maxStoredErrorLength]) + "..."
	}
	return text
}

func writeFileAtomic(path string, content []byte, permission os.FileMode) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	tempPath := path + ".tmp"
	file, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, permission)
	if err != nil {
		return err
	}
	writeErr := storeWriteFile(file, content)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil {
		os.Remove(tempPath)
		return writeErr
	}
	if closeErr != nil {
		os.Remove(tempPath)
		return closeErr
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		os.Remove(tempPath)
		return err
	}
	return nil
}

func directorySize(directory string) (int64, error) {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var total int64
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return 0, err
		}
		total += info.Size()
	}
	return total, nil
}
