package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

type chunkReader struct {
	chunks [][]byte
	index  int
	offset int
}

func (reader *chunkReader) Read(target []byte) (int, error) {
	for reader.index < len(reader.chunks) {
		chunk := reader.chunks[reader.index]
		if reader.offset >= len(chunk) {
			reader.index++
			reader.offset = 0
			continue
		}
		n := copy(target, chunk[reader.offset:])
		reader.offset += n
		return n, nil
	}
	return 0, io.EOF
}

func collectEvents(t *testing.T, parser *Parser, source string) ([]ParsedEvent, ParserStats, error) {
	t.Helper()
	var events []ParsedEvent
	stats, err := parser.Parse(context.Background(), strings.NewReader(source), func(event ParsedEvent) error {
		events = append(events, event)
		return nil
	})
	return events, stats, err
}

func TestParserSingleAndMultipleEvents(t *testing.T) {
	line1 := `{"type":"step_start","timestamp":1796863377018,"sessionID":"ses_abc","part":{"type":"step-start"}}`
	line2 := `{"type":"text","timestamp":1796863380380,"sessionID":"ses_abc","part":{"type":"text","text":"OK"}}`
	parser := NewParser(1<<20, 64<<10, 1<<20)
	events, stats, err := collectEvents(t, parser, line1+"\n"+line2+"\n")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if stats.SessionID != "ses_abc" || stats.Events != 2 {
		t.Errorf("stats = %+v", stats)
	}
	if len(events) != 3 {
		t.Fatalf("events = %d, want 3 (session + 2)", len(events))
	}
	if events[0].Type != EventSession || events[0].SessionID != "ses_abc" {
		t.Errorf("session event = %+v", events[0])
	}
	if events[1].Type != EventStepStart || events[2].Type != EventText {
		t.Errorf("event types = %v / %v", events[1].Type, events[2].Type)
	}
}

func TestParserFragmentedAndUnicode(t *testing.T) {
	line := `{"type":"text","timestamp":1796863380380,"sessionID":"ses_abc","part":{"type":"text","text":"你好，世界"}}`
	reader := &chunkReader{chunks: [][]byte{
		[]byte(line[:10]), []byte(line[10:35]), []byte(line[35:] + "\n"),
	}}
	parser := NewParser(1<<20, 64<<10, 1<<20)
	var events []ParsedEvent
	stats, err := parser.Parse(context.Background(), reader, func(event ParsedEvent) error {
		events = append(events, event)
		return nil
	})
	if err != nil {
		t.Fatalf("Parse fragmented: %v", err)
	}
	if stats.SessionID != "ses_abc" || len(events) != 2 {
		t.Fatalf("events = %d stats = %+v", len(events), stats)
	}
	if !strings.Contains(string(events[len(events)-1].Payload), "你好，世界") {
		t.Errorf("payload = %s", events[len(events)-1].Payload)
	}
}

func TestParserInvalidAndOversizedLines(t *testing.T) {
	invalid := "{not-json}\n"
	oversized := strings.Repeat("x", 200) + "\n"
	parser := NewParser(64, 32, 1<<20)
	events, stats, err := collectEvents(t, parser, invalid+oversized+`{"type":"text","part":{"text":"ok"}}`+"\n")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	parseErrors := 0
	for _, event := range events {
		if event.Type == EventParseError {
			parseErrors++
		}
	}
	if parseErrors != 2 || stats.ParseErrors != 2 {
		t.Errorf("parse errors = %d stats=%d", parseErrors, stats.ParseErrors)
	}
}

func TestParserToolOutcomes(t *testing.T) {
	cases := []struct {
		name            string
		line            string
		wantToolFailure int
		wantPermission  int
	}{
		{
			name: "completed exit zero",
			line: `{"type":"tool_use","sessionID":"s","part":{"type":"tool","tool":"shell","state":{"status":"completed","metadata":{"metadata":{"exit":0}}}}}`,
		},
		{
			name:            "completed exit one",
			line:            `{"type":"tool_use","sessionID":"s","part":{"type":"tool","tool":"shell","state":{"status":"completed","metadata":{"metadata":{"exit":1}}}}}`,
			wantToolFailure: 1,
		},
		{
			name:            "permission rejected",
			line:            `{"type":"tool_use","sessionID":"s","part":{"type":"tool","tool":"shell","state":{"status":"error","error":"This non-interactive run cannot ask the user for permission"}}}`,
			wantToolFailure: 1,
			wantPermission:  1,
		},
		{
			name:            "explicit rejected",
			line:            `{"type":"tool_use","sessionID":"s","part":{"type":"tool","tool":"shell","state":{"status":"rejected"}}}`,
			wantToolFailure: 1,
			wantPermission:  1,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			parser := NewParser(1<<20, 64<<10, 1<<20)
			_, stats, err := collectEvents(t, parser, testCase.line+"\n")
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if stats.ToolFailures != testCase.wantToolFailure {
				t.Errorf("tool failures = %d, want %d", stats.ToolFailures, testCase.wantToolFailure)
			}
			if stats.PermissionDenied != testCase.wantPermission {
				t.Errorf("permission denied = %d, want %d",
					stats.PermissionDenied, testCase.wantPermission)
			}
		})
	}
}

func TestParserOutputLimit(t *testing.T) {
	parser := NewParser(1<<20, 64<<10, 64)
	_, _, err := collectEvents(t, parser,
		`{"type":"text","part":{"text":"`+strings.Repeat("a", 200)+`"}}`+"\n")
	if !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("output limit = %v", err)
	}
}

func TestParserStderrNotJSON(t *testing.T) {
	parser := NewParser(1<<20, 64<<10, 1<<20)
	var events []ParsedEvent
	stats, err := parser.ParseStderr(context.Background(),
		strings.NewReader("not json ct_abcdefgh\n"), func(event ParsedEvent) error {
			events = append(events, event)
			return nil
		})
	if err != nil {
		t.Fatalf("ParseStderr: %v", err)
	}
	if stats.StderrLines != 1 || len(events) != 1 || events[0].Type != EventStderr {
		t.Fatalf("stats/events = %+v / %+v", stats, events)
	}
	if strings.Contains(string(events[0].Payload), "ct_abcdefgh") {
		t.Errorf("stderr payload leaked secret: %s", events[0].Payload)
	}
}

func TestParserTimestampAndUnknown(t *testing.T) {
	parser := NewParser(1<<20, 64<<10, 1<<20)
	events, _, err := collectEvents(t, parser,
		`{"type":"future_event","timestamp":1796863380380,"sessionID":"s","part":{"x":1}}`+"\n")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(events) != 2 || events[1].Type != EventUnknown || events[1].RawType != "future_event" {
		t.Fatalf("events = %+v", events)
	}
	want := time.UnixMilli(1796863380380).UTC()
	if !events[1].Timestamp.Equal(want) {
		t.Errorf("timestamp = %s, want %s", events[1].Timestamp, want)
	}
	var payload map[string]any
	if err := json.Unmarshal(events[1].Payload, &payload); err != nil {
		t.Errorf("payload is not JSON: %v", err)
	}
}
