// Package execstate 保存 Worker 的最小本地执行状态。
//
// 状态文件只包含 ID、路径、阶段与时间戳；Claim Token 永不落盘。
package execstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrActiveExecution 表示已有一个活动 Execution，不能开始第二个。
var ErrActiveExecution = errors.New("worker already has an active execution")

// Snapshot 是可持久化的执行状态，不包含任何凭据。
type Snapshot struct {
	WorkerID        string     `json:"worker_id"`
	ExecutionID     string     `json:"execution_id"`
	TaskID          string     `json:"task_id"`
	ProjectRoot     string     `json:"project_root"`
	Phase           string     `json:"phase"`
	LastHeartbeatAt *time.Time `json:"last_heartbeat_at"`
	LastRenewAt     *time.Time `json:"last_renew_at"`
	LeaseExpiresAt  *time.Time `json:"lease_expires_at"`
	RuntimePID      int        `json:"runtime_pid"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// Active 判断是否存在未结束的 Execution。
func (snapshot Snapshot) Active() bool { return snapshot.ExecutionID != "" }

// Manager 串行化状态变更并原子落盘。
type Manager struct {
	path string
	mu   sync.Mutex
	now  func() time.Time
	data Snapshot
}

// Open 读取已有状态；文件不存在时返回空状态。
func Open(path string) (*Manager, error) {
	manager := &Manager{path: path, now: time.Now}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return manager, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read worker state: %w", err)
	}
	if err := json.Unmarshal(raw, &manager.data); err != nil {
		return nil, fmt.Errorf("parse worker state: %w", err)
	}
	return manager, nil
}

// Snapshot 返回状态副本（时间指针深拷贝，外部修改不影响 Manager 内部状态）。
func (manager *Manager) Snapshot() Snapshot {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	return cloneSnapshot(manager.data)
}

func cloneSnapshot(snapshot Snapshot) Snapshot {
	snapshot.LastHeartbeatAt = cloneTimePointer(snapshot.LastHeartbeatAt)
	snapshot.LastRenewAt = cloneTimePointer(snapshot.LastRenewAt)
	snapshot.LeaseExpiresAt = cloneTimePointer(snapshot.LeaseExpiresAt)
	return snapshot
}

func cloneTimePointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// BeginExecution 在当前 Worker 上占用唯一执行槽位。
func (manager *Manager) BeginExecution(
	workerID, executionID, taskID, projectRoot string,
) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.data.Active() {
		return fmt.Errorf("%w: execution %s", ErrActiveExecution, manager.data.ExecutionID)
	}
	next := manager.data
	next.WorkerID = workerID
	next.ExecutionID = executionID
	next.TaskID = taskID
	next.ProjectRoot = projectRoot
	next.Phase = "claimed"
	next.LastRenewAt = nil
	next.LeaseExpiresAt = nil
	next.RuntimePID = 0
	next.UpdatedAt = manager.now().UTC()
	return manager.persistLocked(next)
}

// UpdatePhase 更新阶段，不改变归属。
func (manager *Manager) UpdatePhase(phase string) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if !manager.data.Active() {
		return errors.New("no active execution")
	}
	next := manager.data
	next.Phase = phase
	next.UpdatedAt = manager.now().UTC()
	return manager.persistLocked(next)
}

// MarkHeartbeat 记录最近成功心跳时间。
func (manager *Manager) MarkHeartbeat(at time.Time) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	next := manager.data
	next.LastHeartbeatAt = timePointer(at.UTC())
	next.UpdatedAt = manager.now().UTC()
	return manager.persistLocked(next)
}

// MarkRenew 记录最近成功续租时间。
func (manager *Manager) MarkRenew(at time.Time) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if !manager.data.Active() {
		return errors.New("no active execution")
	}
	next := manager.data
	next.LastRenewAt = timePointer(at.UTC())
	next.UpdatedAt = manager.now().UTC()
	return manager.persistLocked(next)
}

// SetLeaseExpiresAt 记录 Hub 返回的当前租约到期时间；调用方不得自行延长。
func (manager *Manager) SetLeaseExpiresAt(at time.Time) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if !manager.data.Active() {
		return errors.New("no active execution")
	}
	next := manager.data
	next.LeaseExpiresAt = timePointer(at.UTC())
	next.LastRenewAt = timePointer(manager.now().UTC())
	next.UpdatedAt = manager.now().UTC()
	return manager.persistLocked(next)
}

// SetRuntimePID 记录 Runtime 进程 ID（本阶段为预留字段）。
func (manager *Manager) SetRuntimePID(pid int) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	next := manager.data
	next.RuntimePID = pid
	next.UpdatedAt = manager.now().UTC()
	return manager.persistLocked(next)
}

// EndExecution 清理执行槽位，但保留 Worker 身份与最近心跳时间。
func (manager *Manager) EndExecution() error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	next := manager.data
	next.ExecutionID = ""
	next.TaskID = ""
	next.ProjectRoot = ""
	next.Phase = ""
	next.LastRenewAt = nil
	next.LeaseExpiresAt = nil
	next.RuntimePID = 0
	next.UpdatedAt = manager.now().UTC()
	return manager.persistLocked(next)
}

func (manager *Manager) persistLocked(next Snapshot) error {
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return fmt.Errorf("encode worker state: %w", err)
	}
	directory := filepath.Dir(manager.path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	tempPath := manager.path + ".tmp"
	file, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create worker state temp file: %w", err)
	}
	writeErr := writeAll(file, raw)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil {
		os.Remove(tempPath)
		return fmt.Errorf("write worker state: %w", writeErr)
	}
	if closeErr != nil {
		os.Remove(tempPath)
		return fmt.Errorf("close worker state: %w", closeErr)
	}
	if err := os.Rename(tempPath, manager.path); err != nil {
		os.Remove(tempPath)
		return fmt.Errorf("replace worker state: %w", err)
	}
	manager.data = next
	return nil
}

func writeAll(file *os.File, content []byte) error {
	for len(content) > 0 {
		written, err := file.Write(content)
		if err != nil {
			return err
		}
		content = content[written:]
	}
	return nil
}

func timePointer(value time.Time) *time.Time { return &value }
