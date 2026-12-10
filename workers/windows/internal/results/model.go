// Package results 负责把一次执行的过程数据可靠地本地持久化并异步上报到 Hub。
//
// 设计约束：
//   - 事件先落盘再进入上报队列，Worker 崩溃后可以恢复；
//   - 同一 Execution 只有一个本地写者和一个上传者；
//   - 不保存 Worker Token、Claim Token 或模型 API Key；
//   - 本地事件顺序（Sequence）与 Hub 的 task_logs.seq 是两套序号，互不混用。
package results

import (
	"encoding/json"
	"time"
)

// EventKind 是本地事件对应的 Hub 数据类别。
type EventKind string

const (
	KindLog      EventKind = "log"
	KindStep     EventKind = "step"
	KindCommand  EventKind = "command"
	KindArtifact EventKind = "artifact"
)

// EventStatus 是本地事件的持久化状态。
type EventStatus string

const (
	// StatusPending 表示尚未收到 Hub 的成功响应。
	StatusPending EventStatus = "pending"
	// StatusUploading 是进程内上传租约；重启后一律重新判定为 pending。
	StatusUploading EventStatus = "uploading"
	// StatusUploaded 只在 Hub 明确返回成功（含幂等 ignored/duplicate）后写入。
	StatusUploaded EventStatus = "uploaded"
	// StatusFailedPermanent 表示 Hub 明确拒绝（4xx 非冲突类），不再自动重试。
	StatusFailedPermanent EventStatus = "failed_permanent"
)

// Event 是一条持久化的待上报记录。
type Event struct {
	EventID     string          `json:"event_id"`
	ExecutionID string          `json:"execution_id"`
	Sequence    int64           `json:"sequence"`
	Kind        EventKind       `json:"kind"`
	Status      EventStatus     `json:"status"`
	Attempts    int             `json:"attempts"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	LastError   string          `json:"last_error,omitempty"`
	Payload     json.RawMessage `json:"payload"`
}

// LogPayload 对应 POST /worker/executions/{id}/logs 的单条日志。
type LogPayload struct {
	Level     string    `json:"level"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

// StepPayload 对应 POST /worker/executions/{id}/steps。
type StepPayload struct {
	StepIndex int    `json:"step_index"`
	StepName  string `json:"step_name"`
	Status    string `json:"status"`
	Result    string `json:"result"`
}

// CommandPayload 对应 POST /worker/executions/{id}/commands。
type CommandPayload struct {
	Tool          string    `json:"tool"`
	Command       string    `json:"command"`
	OutputExcerpt string    `json:"output_excerpt"`
	ExitCode      *int      `json:"exit_code,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
}

// ArtifactPayload 对应 POST /worker/executions/{id}/artifacts。
//
// Content 不入 JSONL：二进制内容单独存放在 Execution 目录的 artifacts 子目录，
// 由 Store 负责容量限制与清理。
type ArtifactPayload struct {
	ArtifactID   string `json:"artifact_id"`
	ArtifactType string `json:"artifact_type"`
	SHA256       string `json:"sha256"`
	SizeBytes    int64  `json:"size_bytes"`
	MetadataJSON string `json:"metadata_json"`
}

// ExecutionMeta 是本地执行记录的元数据，不含任何凭据。
type ExecutionMeta struct {
	ExecutionID string    `json:"execution_id"`
	TaskID      string    `json:"task_id"`
	WorkerID    string    `json:"worker_id"`
	ProjectRoot string    `json:"project_root"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// ExecutionStats 是某个 Execution 的本地队列统计。
type ExecutionStats struct {
	Pending           int
	Uploading         int
	Uploaded          int
	FailedPermanent   int
	UploadedArtifacts int
	Total             int
	EventBytes        int64
	ArtifactBytes     int64
	NextSequence      int64
}

// CleanupResult 是本地清理结果；只含计数与可观察的失败原因。
type CleanupResult struct {
	RemovedExecutions int
	KeptPending       int
	OverLimit         bool
	Failures          []string
}
