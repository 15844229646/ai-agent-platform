package opencode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/security"
)

const (
	defaultMaxLineBytes    = 1 << 20
	defaultMaxPayloadBytes = 64 << 10
	defaultMaxOutputBytes  = 64 << 20
)

var (
	// ErrOutputLimit 表示单次执行的总输出超过限制。
	ErrOutputLimit = errors.New("opencode output limit exceeded")
)

// ParsedEvent 是 Parser 输出给 Runner 的中间事件。
type ParsedEvent struct {
	Type      EventType
	Timestamp time.Time
	SessionID string
	RawType   string
	Payload   json.RawMessage
	Raw       []byte
}

// Parser 解析 OpenCode JSONL；不执行任何事件内容。
type Parser struct {
	MaxLineBytes    int
	MaxPayloadBytes int
	MaxOutputBytes  int

	budget *outputBudget
}

// NewParser 创建解析器并应用默认上限。
func NewParser(maxLineBytes, maxPayloadBytes, maxOutputBytes int) *Parser {
	if maxLineBytes <= 0 {
		maxLineBytes = defaultMaxLineBytes
	}
	if maxPayloadBytes <= 0 {
		maxPayloadBytes = defaultMaxPayloadBytes
	}
	if maxOutputBytes <= 0 {
		maxOutputBytes = defaultMaxOutputBytes
	}
	return &Parser{
		MaxLineBytes:    maxLineBytes,
		MaxPayloadBytes: maxPayloadBytes,
		MaxOutputBytes:  maxOutputBytes,
		budget:          &outputBudget{limit: int64(maxOutputBytes)},
	}
}

// Parse 读取 JSONL 并逐条回调。解析错误不会中止流，除非输出量超限。
func (parser *Parser) Parse(
	ctx context.Context, source io.Reader, emit func(ParsedEvent) error,
) (ParserStats, error) {
	stats := ParserStats{}
	firstSession := ""
	err := parser.readLines(ctx, source, func(line []byte, tooLong bool) error {
		if tooLong {
			stats.ParseErrors++
			return emit(ParsedEvent{
				Type:    EventParseError,
				Payload: mustJSON(map[string]any{"error": "line_too_long", "limit": parser.MaxLineBytes}),
				Raw:     trimLine(line),
			})
		}
		trimmed := trimLine(line)
		if len(trimmed) == 0 {
			return nil
		}
		if !parser.budget.add(int64(len(trimmed))) {
			if err := emit(ParsedEvent{
				Type:    EventOutputLimit,
				Payload: mustJSON(map[string]any{"limit": parser.MaxOutputBytes}),
			}); err != nil {
				return err
			}
			return ErrOutputLimit
		}
		sanitized := security.Redact(string(trimmed))
		parsed, parseErr := parser.parseLine([]byte(sanitized), &stats)
		if parseErr != nil {
			stats.ParseErrors++
			return emit(ParsedEvent{
				Type:    EventParseError,
				Payload: mustJSON(map[string]any{"error": "invalid_json", "preview": truncateText(sanitized, 512)}),
				Raw:     []byte(sanitized),
			})
		}
		stats.Events++
		if parsed.SessionID != "" && firstSession == "" {
			firstSession = parsed.SessionID
			stats.SessionID = parsed.SessionID
			if err := emit(ParsedEvent{
				Type:      EventSession,
				Timestamp: parsed.Timestamp,
				SessionID: parsed.SessionID,
				RawType:   "session_id",
				Payload:   mustJSON(map[string]string{"session_id": parsed.SessionID}),
			}); err != nil {
				return err
			}
		}
		if parsed.SessionID != "" {
			stats.SessionID = parsed.SessionID
		}
		return emit(parsed)
	})
	if errors.Is(err, ErrOutputLimit) {
		return stats, err
	}
	return stats, err
}

// ParseStderr 按行读取 stderr，只生成诊断事件，不当作 JSONL。
func (parser *Parser) ParseStderr(
	ctx context.Context, source io.Reader, emit func(ParsedEvent) error,
) (ParserStats, error) {
	stats := ParserStats{}
	err := parser.readLines(ctx, source, func(line []byte, tooLong bool) error {
		content := truncateText(security.Redact(string(trimLine(line))), parser.MaxPayloadBytes)
		if tooLong {
			content = truncateText(content, 512) + " [truncated]"
		}
		if !parser.budget.add(int64(len(content))) {
			if err := emit(ParsedEvent{
				Type:    EventOutputLimit,
				Payload: mustJSON(map[string]any{"limit": parser.MaxOutputBytes}),
			}); err != nil {
				return err
			}
			return ErrOutputLimit
		}
		if strings.TrimSpace(content) == "" {
			return nil
		}
		stats.StderrLines++
		return emit(ParsedEvent{
			Type:    EventStderr,
			Payload: mustJSON(map[string]string{"line": content}),
			Raw:     []byte(content),
		})
	})
	return stats, err
}

func (parser *Parser) readLines(
	ctx context.Context, source io.Reader, handle func([]byte, bool) error,
) error {
	reader := bufio.NewReaderSize(source, 32*1024)
	buffer := make([]byte, 0, 1024)
	tooLong := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		fragment, err := reader.ReadSlice('\n')
		if len(fragment) > 0 {
			if tooLong {
				// 已超限，继续丢弃直到换行。
			} else if len(buffer)+len(fragment) > parser.MaxLineBytes {
				remaining := parser.MaxLineBytes - len(buffer)
				if remaining > 0 {
					buffer = append(buffer, fragment[:remaining]...)
				}
				tooLong = true
			} else {
				buffer = append(buffer, fragment...)
			}
		}
		switch {
		case err == bufio.ErrBufferFull:
			continue
		case err == nil:
			if handleErr := handle(buffer, tooLong); handleErr != nil {
				return handleErr
			}
			buffer = buffer[:0]
			tooLong = false
		case errors.Is(err, io.EOF):
			if len(buffer) > 0 || tooLong {
				if handleErr := handle(buffer, tooLong); handleErr != nil {
					return handleErr
				}
			}
			return nil
		default:
			return err
		}
	}
}

func (parser *Parser) parseLine(line []byte, stats *ParserStats) (ParsedEvent, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(line, &envelope); err != nil {
		return ParsedEvent{}, err
	}
	rawType := jsonString(envelope["type"])
	sessionID := jsonString(envelope["sessionID"])
	timestamp := jsonTimestamp(envelope["timestamp"])

	eventType := EventUnknown
	switch rawType {
	case "step_start":
		eventType = EventStepStart
	case "step_finish":
		eventType = EventStepFinish
	case "text":
		eventType = EventText
	case "tool_use":
		eventType = EventToolUse
	case "tool_result":
		eventType = EventToolResult
	case "error":
		eventType = EventError
		stats.RuntimeErrors++
	}

	payload := envelope["part"]
	if len(payload) == 0 {
		payload = line
	}
	if len(payload) > parser.MaxPayloadBytes {
		payload = mustJSON(map[string]any{"truncated": true, "bytes": len(payload)})
	}
	if eventType == EventToolUse {
		classifyToolState(envelope["part"], stats)
	}

	return ParsedEvent{
		Type:      eventType,
		Timestamp: timestamp,
		SessionID: sessionID,
		RawType:   rawType,
		Payload:   payload,
		Raw:       line,
	}, nil
}

func classifyToolState(partRaw json.RawMessage, stats *ParserStats) {
	if len(partRaw) == 0 {
		return
	}
	var part map[string]json.RawMessage
	if err := json.Unmarshal(partRaw, &part); err != nil {
		return
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(part["state"], &state); err != nil {
		return
	}
	status := strings.ToLower(jsonString(state["status"]))
	errorText := strings.ToLower(jsonString(state["error"]))
	if status == "error" || status == "rejected" {
		stats.ToolFailures++
		if strings.Contains(errorText, "permission") ||
			strings.Contains(errorText, "cannot ask") ||
			strings.Contains(errorText, "auto-reject") ||
			status == "rejected" {
			stats.PermissionDenied++
		}
	}
	// metadata.metadata.exit 是工具实际退出码；state.status 可能仍是 completed。
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(state["metadata"], &metadata); err == nil {
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(metadata["metadata"], &nested); err == nil {
			if exitCode, ok := jsonInt(nested["exit"]); ok && exitCode != 0 {
				stats.ToolFailures++
			}
		}
	}
}

func jsonString(raw json.RawMessage) string {
	var value string
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

func jsonInt(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err != nil {
		return 0, false
	}
	value, err := number.Int64()
	return value, err == nil
}

func jsonTimestamp(raw json.RawMessage) time.Time {
	value, ok := jsonInt(raw)
	if !ok || value <= 0 {
		return time.Now().UTC()
	}
	return time.UnixMilli(value).UTC()
}

func mustJSON(value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return encoded
}

func trimLine(line []byte) []byte {
	return []byte(strings.TrimRight(string(line), "\r\n"))
}

func truncateText(input string, limit int) string {
	if limit <= 0 || len(input) <= limit {
		return input
	}
	return input[:limit]
}

type outputBudget struct {
	mu    sync.Mutex
	limit int64
	used  int64
}

func (budget *outputBudget) add(size int64) bool {
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if budget.used+size > budget.limit {
		return false
	}
	budget.used += size
	return true
}
