// Package opencode 实现受管 OpenCode CLI Runner 与 JSONL 事件解析。
//
// 本包不负责 Hub 上报、Approval 桥接或 Git 操作；它只把一次 OpenCode 执行
// 转换为稳定的 Runtime 事件流与结果。
package opencode

import (
	"encoding/json"
	"time"
)

// EventType 是统一 Runtime 事件类型。
type EventType string

const (
	EventStepStart   EventType = "step_start"
	EventStepFinish  EventType = "step_finish"
	EventText        EventType = "text"
	EventToolUse     EventType = "tool_use"
	EventToolResult  EventType = "tool_result"
	EventSession     EventType = "session_id"
	EventError       EventType = "error"
	EventUnknown     EventType = "unknown"
	EventStderr      EventType = "stderr"
	EventParseError  EventType = "parse_error"
	EventOutputLimit EventType = "output_limit"
)

// Event 是统一 Runtime 事件；供后续 Hub 上报适配器消费。
type Event struct {
	EventID     string
	ExecutionID string
	TaskID      string
	Sequence    int64
	Type        EventType
	Timestamp   time.Time
	SessionID   string
	RawType     string
	Payload     json.RawMessage
	RawPayload  json.RawMessage
}

// Outcome 是 OpenCode 会话的业务结果，与进程退出码分开。
type Outcome string

const (
	OutcomeCompleted        Outcome = "completed"
	OutcomeToolFailed       Outcome = "tool_failed"
	OutcomePermissionDenied Outcome = "permission_denied"
	OutcomeRuntimeError     Outcome = "runtime_error"
	OutcomeProcessError     Outcome = "process_error"
	OutcomeCancelled        Outcome = "cancelled"
	OutcomeTimedOut         Outcome = "timed_out"
	OutcomeOutputLimit      Outcome = "output_limit"
)

// Request 是一次 OpenCode 执行请求。
type Request struct {
	ExecutionID string
	TaskID      string
	ProjectRoot string
	Prompt      string
	Model       string
	// Deadline 是本次执行的绝对截止时间（不可延长）；准备阶段耗时计入该预算。
	// 为零时回退到 Timeout 兼容语义：以 Run 调用时刻为起点计时。
	Deadline time.Time
	// Timeout 仅作 Deadline 为零时的兼容回退（相对时长，以 Run 调用时刻为起点）。
	// Worker 主路径必须使用 Deadline，不得把启动瞬间计算的剩余租约填入此字段。
	Timeout   time.Duration
	SessionID string
}

// Result 是 Runner 的最终结果；进程、会话、工具结果分别保留。
type Result struct {
	ExecutionID      string
	TaskID           string
	SessionID        string
	State            State
	Outcome          Outcome
	ProcessExitCode  int
	ToolFailures     int
	PermissionDenied int
	RuntimeErrors    int
	ParseErrors      int
	OutputLimit      bool
	OpenCodeVersion  string
	ErrorCode        string
	ErrorMessage     string
	StartedAt        time.Time
	EndedAt          time.Time
}

// ParserStats 是 JSONL 解析统计。
type ParserStats struct {
	SessionID        string
	Events           int
	ToolFailures     int
	PermissionDenied int
	RuntimeErrors    int
	ParseErrors      int
	StderrLines      int
}

// merge 合并另一路（stdout/stderr）的统计。
func (stats *ParserStats) merge(other ParserStats) {
	stats.Events += other.Events
	stats.ToolFailures += other.ToolFailures
	stats.PermissionDenied += other.PermissionDenied
	stats.RuntimeErrors += other.RuntimeErrors
	stats.ParseErrors += other.ParseErrors
	stats.StderrLines += other.StderrLines
	if other.SessionID != "" {
		stats.SessionID = other.SessionID
	}
}
