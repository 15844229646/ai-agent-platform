// Package mapping 把 OpenCode Runtime Event 映射为 Hub 可接受的过程数据。
//
// 映射层不调用 Hub API，也不做网络 IO；它只产生纯数据记录。
package mapping

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/runtime/opencode"
)

const (
	// 只有真实执行命令的工具名会被映射为 Command。
	// 其他工具（read/write/glob/grep 等）不是命令执行，不能伪造 Command。
	shellToolName = "shell"
	bashToolName  = "bash"

	maxLogRunes        = 8192
	maxStepNameRunes   = 200
	maxStepResultRunes = 8192
	maxCommandRunes    = 4096
	maxCommandOutput   = 8192
	maxToolNameRunes   = 50
	maxStepIndex       = 10000
)

// 事件类别；与 results 包的 EventKind 取值一致，但本包不反向依赖 results。
const (
	KindLog     = "log"
	KindStep    = "step"
	KindCommand = "command"
)

// Record 是一条待写入 Result Store 的映射结果。
type Record struct {
	Kind    string
	Log     *LogPayload
	Step    *StepPayload
	Command *CommandPayload
}

// LogPayload 对应 Hub 日志字段。
type LogPayload struct {
	Level     string
	Content   string
	CreatedAt time.Time
}

// StepPayload 对应 Hub 步骤字段。
type StepPayload struct {
	StepIndex int
	StepName  string
	Status    string
	Result    string
}

// CommandPayload 对应 Hub 命令字段。
type CommandPayload struct {
	Tool          string
	Command       string
	OutputExcerpt string
	ExitCode      *int
	StartedAt     time.Time
	FinishedAt    time.Time
}

// Mapper 保持单次执行内的步骤状态。
type Mapper struct {
	stepCount int
	openStep  int
	openName  string
}

// NewMapper 创建某个 Execution 的映射器。
func NewMapper() *Mapper { return &Mapper{} }

// Map 把一个 Runtime Event 转换成 0..N 条记录。
//
// 未知或无法解析的事件会安全降级为日志，不会编造步骤或命令。
func (mapper *Mapper) Map(event opencode.Event) []Record {
	switch event.Type {
	case opencode.EventStepStart:
		return mapper.mapStepStart()
	case opencode.EventStepFinish:
		return mapper.mapStepFinish(event)
	case opencode.EventText:
		return mapper.mapText(event)
	case opencode.EventStderr:
		return mapper.mapStderr(event)
	case opencode.EventError:
		return mapper.mapError(event)
	case opencode.EventParseError:
		return mapper.mapParseError(event)
	case opencode.EventOutputLimit:
		return []Record{logRecord("error", "opencode output limit exceeded")}
	case opencode.EventSession:
		sessionID := firstNonEmpty(extractString(event.Payload, "session_id"), event.SessionID)
		if sessionID == "" {
			return nil
		}
		return []Record{logRecord("debug", "session="+sessionID)}
	case opencode.EventToolUse:
		return mapper.mapToolUse(event)
	case opencode.EventToolResult:
		// 工具结果已经由 tool_use 的 state 完整表达，避免重复 Command。
		return nil
	default:
		rawType := strings.TrimSpace(event.RawType)
		if rawType == "" {
			rawType = string(event.Type)
		}
		return []Record{logRecord("debug", "unsupported runtime event: "+rawType)}
	}
}

func (mapper *Mapper) mapStepStart() []Record {
	records := make([]Record, 0, 2)
	if mapper.openStep > 0 {
		// 上一个步骤没有收到 step_finish：按异常结束处理，保持状态机前进。
		records = append(records, stepRecord(mapper.openStep, mapper.openName,
			"failed", "step_finish_missing"))
		mapper.openStep = 0
		mapper.openName = ""
	}
	if mapper.stepCount >= maxStepIndex {
		records = append(records, logRecord("warn",
			"step limit reached; additional steps are not recorded"))
		return records
	}
	mapper.stepCount++
	mapper.openStep = mapper.stepCount
	mapper.openName = fmt.Sprintf("opencode_step_%d", mapper.stepCount)
	records = append(records, stepRecord(mapper.openStep, mapper.openName, "running", ""))
	return records
}

func (mapper *Mapper) mapStepFinish(event opencode.Event) []Record {
	if mapper.openStep == 0 {
		return []Record{logRecord("warn", "step_finish received without step_start")}
	}
	reason := firstNonEmpty(extractString(event.Payload, "reason"), "stop")
	status := "completed"
	if isFailureReason(reason) {
		status = "failed"
	}
	records := []Record{stepRecord(mapper.openStep, mapper.openName, status,
		truncateRunes("reason="+reason, maxStepResultRunes))}
	mapper.openStep = 0
	mapper.openName = ""
	return records
}

func (mapper *Mapper) mapText(event opencode.Event) []Record {
	content := firstNonEmpty(extractString(event.Payload, "text"),
		extractString(event.Payload, "content"))
	if strings.TrimSpace(content) == "" {
		return nil
	}
	return []Record{logRecord("info", content)}
}

func (mapper *Mapper) mapStderr(event opencode.Event) []Record {
	line := firstNonEmpty(extractString(event.Payload, "line"),
		extractString(event.Payload, "text"))
	if strings.TrimSpace(line) == "" {
		return nil
	}
	return []Record{logRecord("warn", line)}
}

func (mapper *Mapper) mapError(event opencode.Event) []Record {
	message := firstNonEmpty(
		extractString(event.Payload, "error"),
		extractString(event.Payload, "message"),
		extractNestedString(event.Payload, "error", "message"),
	)
	if strings.TrimSpace(message) == "" {
		message = compactPayload(event.Payload)
	}
	if strings.TrimSpace(message) == "" {
		message = "opencode reported an error without details"
	}
	return []Record{logRecord("error", message)}
}

func (mapper *Mapper) mapParseError(event opencode.Event) []Record {
	reason := firstNonEmpty(extractString(event.Payload, "error"), "parse_error")
	preview := extractString(event.Payload, "preview")
	content := "parse_error: " + reason
	if preview != "" {
		content += ": " + preview
	}
	return []Record{logRecord("error", content)}
}

func (mapper *Mapper) mapToolUse(event opencode.Event) []Record {
	var part toolPart
	if err := json.Unmarshal(event.Payload, &part); err != nil {
		return []Record{logRecord("warn", "tool_use payload is not a JSON object")}
	}
	if part.Truncated {
		return []Record{logRecord("warn", "tool_use payload was truncated before mapping")}
	}
	toolName := truncateRunes(strings.TrimSpace(part.Tool), maxToolNameRunes)
	if toolName == "" {
		return []Record{logRecord("warn", "tool_use without tool name")}
	}
	status := strings.ToLower(strings.TrimSpace(part.State.Status))
	errorText := strings.TrimSpace(part.State.Error)

	if !isCommandTool(toolName) {
		// 非 shell 工具不是命令执行。保留一条 debug 日志作为审计线索。
		return []Record{logRecord("debug",
			fmt.Sprintf("tool_use tool=%s status=%s", toolName, defaultText(status, "unknown")))}
	}

	command := strings.TrimSpace(part.State.Input.Command)
	exitCode, hasExit := toolExitCode(part.State)
	if (status == "error" || status == "rejected") && !hasExit {
		// 没有真实退出码说明命令没有被执行（例如权限拒绝）。
		content := "shell tool failed before execution"
		if errorText != "" {
			content += ": " + errorText
		}
		return []Record{logRecord("warn", content)}
	}
	if command == "" {
		return []Record{logRecord("warn", "shell tool_use without command")}
	}

	finishedAt := event.Timestamp
	if finishedAt.IsZero() {
		finishedAt = time.Now().UTC()
	}
	payload := &CommandPayload{
		Tool:          toolName,
		Command:       truncateRunes(command, maxCommandRunes),
		OutputExcerpt: truncateRunes(part.State.Output, maxCommandOutput),
		StartedAt:     finishedAt,
		FinishedAt:    finishedAt,
	}
	if hasExit {
		payload.ExitCode = &exitCode
	}
	records := []Record{{Kind: KindCommand, Command: payload}}
	if errorText != "" && hasExit {
		records = append(records, logRecord("warn",
			fmt.Sprintf("shell command exited with code %d: %s", exitCode, errorText)))
	}
	return records
}

// toolPart 是 OpenCode tool_use 事件 part 的最小结构。
type toolPart struct {
	Truncated bool      `json:"truncated"`
	Tool      string    `json:"tool"`
	State     toolState `json:"state"`
}

type toolState struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Output string `json:"output"`
	Input  struct {
		Command string `json:"command"`
	} `json:"input"`
	Metadata struct {
		Exit     *int `json:"exit"`
		Metadata struct {
			Exit *int `json:"exit"`
		} `json:"metadata"`
	} `json:"metadata"`
}

func toolExitCode(state toolState) (int, bool) {
	if state.Metadata.Metadata.Exit != nil {
		return *state.Metadata.Metadata.Exit, true
	}
	if state.Metadata.Exit != nil {
		return *state.Metadata.Exit, true
	}
	return 0, false
}

func stepRecord(index int, name, status, result string) Record {
	return Record{Kind: KindStep, Step: &StepPayload{
		StepIndex: index,
		StepName:  truncateRunes(name, maxStepNameRunes),
		Status:    status,
		Result:    truncateRunes(result, maxStepResultRunes),
	}}
}

func logRecord(level, content string) Record {
	redacted := security.Redact(content)
	return Record{Kind: KindLog, Log: &LogPayload{
		Level:     level,
		Content:   truncateRunes(redacted, maxLogRunes),
		CreatedAt: time.Now().UTC(),
	}}
}

func isCommandTool(toolName string) bool {
	return strings.EqualFold(toolName, shellToolName) || strings.EqualFold(toolName, bashToolName)
}

func isFailureReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "error", "failed", "failure", "cancelled", "canceled":
		return true
	}
	return false
}

func extractString(raw json.RawMessage, key string) string {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return ""
	}
	var value string
	if err := json.Unmarshal(object[key], &value); err != nil {
		return ""
	}
	return value
}

func extractNestedString(raw json.RawMessage, outer, inner string) string {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return ""
	}
	return extractString(object[outer], inner)
}

func compactPayload(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err == nil {
		if encoded, marshalErr := json.Marshal(decoded); marshalErr == nil {
			return string(encoded)
		}
	}
	return string(raw)
}

func truncateRunes(input string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(input)
	if len(runes) <= limit {
		return input
	}
	return string(runes[:limit]) + "..."
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func defaultText(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}
