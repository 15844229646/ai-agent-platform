package mapping

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/runtime/opencode"
)

func event(eventType opencode.EventType, payload any) opencode.Event {
	encoded, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return opencode.Event{
		Type:      eventType,
		Timestamp: time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC),
		Payload:   encoded,
		RawType:   string(eventType),
	}
}

func TestMapStepLifecycle(t *testing.T) {
	mapper := NewMapper()

	started := mapper.Map(event(opencode.EventStepStart, map[string]any{"type": "step_start"}))
	if len(started) != 1 || started[0].Kind != KindStep {
		t.Fatalf("unexpected step_start records: %+v", started)
	}
	if started[0].Step.StepIndex != 1 || started[0].Step.Status != "running" {
		t.Fatalf("unexpected step_start payload: %+v", started[0].Step)
	}

	finished := mapper.Map(event(opencode.EventStepFinish,
		map[string]any{"type": "step_finish", "reason": "stop"}))
	if len(finished) != 1 || finished[0].Step.StepIndex != 1 {
		t.Fatalf("unexpected step_finish records: %+v", finished)
	}
	if finished[0].Step.Status != "completed" || finished[0].Step.Result != "reason=stop" {
		t.Fatalf("unexpected step_finish payload: %+v", finished[0].Step)
	}

	// 同一个 step 的第二次 step_finish 不能再产生新步骤。
	duplicate := mapper.Map(event(opencode.EventStepFinish,
		map[string]any{"type": "step_finish", "reason": "stop"}))
	if len(duplicate) != 1 || duplicate[0].Kind != KindLog {
		t.Fatalf("duplicate step_finish should only produce a log: %+v", duplicate)
	}
}

func TestMapMissingStepFinishIsMarkedFailed(t *testing.T) {
	mapper := NewMapper()
	mapper.Map(event(opencode.EventStepStart, map[string]any{"type": "step_start"}))
	records := mapper.Map(event(opencode.EventStepStart, map[string]any{"type": "step_start"}))
	if len(records) != 2 {
		t.Fatalf("expected failed record plus new step, got %+v", records)
	}
	if records[0].Step.StepIndex != 1 || records[0].Step.Status != "failed" {
		t.Fatalf("first step was not closed as failed: %+v", records[0].Step)
	}
	if records[1].Step.StepIndex != 2 || records[1].Step.Status != "running" {
		t.Fatalf("second step was not started: %+v", records[1].Step)
	}
}

func TestMapFailureReasonMarksStepFailed(t *testing.T) {
	mapper := NewMapper()
	mapper.Map(event(opencode.EventStepStart, map[string]any{"type": "step_start"}))
	records := mapper.Map(event(opencode.EventStepFinish,
		map[string]any{"type": "step_finish", "reason": "error"}))
	if len(records) != 1 || records[0].Step.Status != "failed" {
		t.Fatalf("error reason did not mark step failed: %+v", records)
	}
}

func TestMapTextRedactsAndTruncates(t *testing.T) {
	mapper := NewMapper()
	records := mapper.Map(event(opencode.EventText, map[string]any{
		"type": "text",
		"text": "token=sk-abcdefghijklmnopqrstuvwxyz " + strings.Repeat("x", maxLogRunes+64),
	}))
	if len(records) != 1 || records[0].Kind != KindLog {
		t.Fatalf("unexpected text records: %+v", records)
	}
	content := records[0].Log.Content
	if strings.Contains(content, "sk-abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("secret was not redacted: %s", content)
	}
	if len([]rune(content)) > maxLogRunes+3 {
		t.Fatalf("log content was not truncated: %d runes", len([]rune(content)))
	}
}

func TestMapToolUseRecordsOnlyRealCommandTool(t *testing.T) {
	mapper := NewMapper()
	records := mapper.Map(event(opencode.EventToolUse, map[string]any{
		"tool": "bash",
		"state": map[string]any{
			"status": "completed",
			"input":  map[string]any{"command": "go test ./..."},
			"output": "ok",
			"metadata": map[string]any{
				"metadata": map[string]any{"exit": 0},
			},
		},
	}))
	if len(records) != 1 || records[0].Kind != KindCommand {
		t.Fatalf("unexpected command records: %+v", records)
	}
	command := records[0].Command
	if command.Tool != "bash" || command.Command != "go test ./..." ||
		command.OutputExcerpt != "ok" {
		t.Fatalf("unexpected command payload: %+v", command)
	}
	if command.ExitCode == nil || *command.ExitCode != 0 {
		t.Fatalf("real exit code was not recorded: %+v", command.ExitCode)
	}
}

func TestMapToolUseIgnoresNonCommandTools(t *testing.T) {
	mapper := NewMapper()
	for _, toolName := range []string{"read", "write", "edit", "glob", "grep"} {
		records := mapper.Map(event(opencode.EventToolUse, map[string]any{
			"tool": toolName,
			"state": map[string]any{
				"status": "completed",
				"input":  map[string]any{"command": "should-not-be-a-command"},
			},
		}))
		for _, record := range records {
			if record.Kind == KindCommand {
				t.Fatalf("%s was mapped to a command", toolName)
			}
		}
	}
}

func TestMapToolUseWithoutRealExitIsNotACommand(t *testing.T) {
	mapper := NewMapper()
	records := mapper.Map(event(opencode.EventToolUse, map[string]any{
		"tool": "shell",
		"state": map[string]any{
			"status": "error",
			"error":  "permission denied",
			"input":  map[string]any{"command": "rm -rf build"},
		},
	}))
	if len(records) != 1 || records[0].Kind != KindLog || records[0].Log.Level != "warn" {
		t.Fatalf("denied shell tool should only produce a warning log: %+v", records)
	}
	if strings.Contains(records[0].Log.Content, "allowed") {
		t.Fatalf("denied tool must not be recorded as allowed: %s", records[0].Log.Content)
	}
}

func TestMapTruncatedToolUseIsNotACommand(t *testing.T) {
	mapper := NewMapper()
	records := mapper.Map(event(opencode.EventToolUse, map[string]any{
		"truncated": true,
	}))
	if len(records) != 1 || records[0].Kind != KindLog {
		t.Fatalf("truncated tool_use should only produce a log: %+v", records)
	}
}

func TestMapToolResultIsNotDuplicated(t *testing.T) {
	mapper := NewMapper()
	if records := mapper.Map(event(opencode.EventToolResult, map[string]any{"type": "tool_result"})); len(records) != 0 {
		t.Fatalf("tool_result should not be recorded separately: %+v", records)
	}
}

func TestMapParseErrorIsLoggedAsError(t *testing.T) {
	mapper := NewMapper()
	records := mapper.Map(event(opencode.EventParseError,
		map[string]any{"error": "invalid json", "preview": "{\"type\":"}))
	if len(records) != 1 || records[0].Log.Level != "error" {
		t.Fatalf("unexpected parse error record: %+v", records)
	}
	if !strings.Contains(records[0].Log.Content, "invalid json") {
		t.Fatalf("parse error details were lost: %s", records[0].Log.Content)
	}
}

func TestMapperKeepsStepIndexWithinHubLimit(t *testing.T) {
	mapper := NewMapper()
	for index := 0; index < maxStepIndex; index++ {
		mapper.Map(event(opencode.EventStepStart, map[string]any{"type": "step_start"}))
	}
	records := mapper.Map(event(opencode.EventStepStart, map[string]any{"type": "step_start"}))
	for _, record := range records {
		if record.Kind == KindStep && record.Step.StepIndex > maxStepIndex {
			t.Fatalf("step index exceeded Hub limit: %d", record.Step.StepIndex)
		}
	}
}
