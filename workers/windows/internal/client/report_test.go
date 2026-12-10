package client

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	testClient, err := New(Options{
		BaseURL: server.URL,
		Token:   "worker-token",
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return testClient, server
}

func TestAppendLogsSendsBatchWithClaimToken(t *testing.T) {
	type requestLog struct {
		ClientEventID string `json:"client_event_id"`
		Level         string `json:"level"`
		Content       string `json:"content"`
		CreatedAt     string `json:"created_at"`
	}
	var received struct {
		Logs []requestLog `json:"logs"`
	}
	testClient, _ := newTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost {
			t.Errorf("unexpected method: %s", request.Method)
		}
		if request.URL.Path != "/api/v1/worker/executions/exec-1/logs" {
			t.Errorf("unexpected path: %s", request.URL.Path)
		}
		if request.Header.Get("X-Execution-Claim-Token") != "claim-token" {
			t.Errorf("claim token header is missing")
		}
		if request.Header.Get("Authorization") != "Bearer worker-token" {
			t.Errorf("worker token header is missing")
		}
		if err := json.NewDecoder(request.Body).Decode(&received); err != nil {
			t.Errorf("decode request: %v", err)
		}
		writer.Header().Set("Content-Type", "application/json")
		io.WriteString(writer, `{"accepted":2,"ignored":0,"first_seq":7,"last_seq":8}`)
	})

	result, err := testClient.AppendLogs(context.Background(), "exec-1", "claim-token", []LogEntry{
		{ClientEventID: "evt-1", Level: "info", Content: "one", CreatedAt: "2026-12-10T09:00:00.000Z"},
		{ClientEventID: "evt-2", Level: "warn", Content: "two"},
	})
	if err != nil {
		t.Fatalf("append logs: %v", err)
	}
	if result.Accepted != 2 || result.FirstSeq != 7 || result.LastSeq != 8 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(received.Logs) != 2 {
		t.Fatalf("unexpected request body: %+v", received)
	}
	if received.Logs[0].ClientEventID != "evt-1" || received.Logs[1].Level != "warn" {
		t.Fatalf("request entries were not preserved: %+v", received.Logs)
	}
	if received.Logs[1].CreatedAt != "" {
		t.Fatalf("empty created_at should be omitted: %+v", received.Logs[1])
	}
}

func TestUpsertStepSendsSingleUpdate(t *testing.T) {
	var received map[string]any
	testClient, _ := newTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v1/worker/executions/exec-2/steps" {
			t.Errorf("unexpected path: %s", request.URL.Path)
		}
		if err := json.NewDecoder(request.Body).Decode(&received); err != nil {
			t.Errorf("decode request: %v", err)
		}
		io.WriteString(writer, `{"step_index":3,"status":"running","created":true,"started_at":"2026-12-10T09:00:00Z"}`)
	})

	result, err := testClient.UpsertStep(context.Background(), "exec-2", "claim-token", StepUpdate{
		StepIndex: 3, StepName: "opencode_step_3", Status: "running",
	})
	if err != nil {
		t.Fatalf("upsert step: %v", err)
	}
	if result.StepIndex != 3 || !result.Created || result.StartedAt == nil {
		t.Fatalf("unexpected result: %+v", result)
	}
	if received["step_index"].(float64) != 3 || received["status"] != "running" {
		t.Fatalf("unexpected request body: %+v", received)
	}
}

func TestReportCommandIncludesRealExitCode(t *testing.T) {
	var received map[string]any
	testClient, _ := newTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v1/worker/executions/exec-3/commands" {
			t.Errorf("unexpected path: %s", request.URL.Path)
		}
		if err := json.NewDecoder(request.Body).Decode(&received); err != nil {
			t.Errorf("decode request: %v", err)
		}
		io.WriteString(writer, `{"command_seq":4,"created":true}`)
	})

	exitCode := 2
	result, err := testClient.ReportCommand(context.Background(), "exec-3", "claim-token", CommandReport{
		ClientEventID: "exec-3-5",
		Tool:          "bash",
		Command:       "go test ./...",
		OutputExcerpt: "FAIL",
		ExitCode:      &exitCode,
		StartedAt:     "2026-12-10T09:00:00.000Z",
		FinishedAt:    "2026-12-10T09:00:03.000Z",
	})
	if err != nil {
		t.Fatalf("report command: %v", err)
	}
	if result.CommandSeq != 4 || !result.Created {
		t.Fatalf("unexpected result: %+v", result)
	}
	if received["exit_code"].(float64) != 2 || received["tool"] != "bash" {
		t.Fatalf("unexpected request body: %+v", received)
	}
}

func TestReportCommandOmitsUnknownExitCode(t *testing.T) {
	var received map[string]any
	testClient, _ := newTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		json.NewDecoder(request.Body).Decode(&received)
		io.WriteString(writer, `{"command_seq":1,"created":true}`)
	})
	if _, err := testClient.ReportCommand(context.Background(), "exec-4", "claim-token",
		CommandReport{ClientEventID: "exec-4-1", Tool: "shell", Command: "pwd"}); err != nil {
		t.Fatalf("report command: %v", err)
	}
	if _, exists := received["exit_code"]; exists {
		t.Fatalf("unknown exit code must be omitted: %+v", received)
	}
}

func TestUploadArtifactSendsFieldsBeforeFile(t *testing.T) {
	testClient, _ := newTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v1/worker/executions/exec-5/artifacts" {
			t.Errorf("unexpected path: %s", request.URL.Path)
		}
		mediaType, parameters, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/form-data" {
			t.Errorf("unexpected content type: %s", request.Header.Get("Content-Type"))
			return
		}
		reader := multipart.NewReader(request.Body, parameters["boundary"])
		names := make([]string, 0, 6)
		var fileContent strings.Builder
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Errorf("read multipart: %v", err)
				return
			}
			names = append(names, part.FormName())
			if part.FormName() == "file" {
				io.Copy(&fileContent, part)
			}
			part.Close()
		}
		expected := []string{"artifact_id", "artifact_type", "sha256", "size_bytes", "metadata", "file"}
		if len(names) != len(expected) {
			t.Errorf("unexpected parts: %v", names)
			return
		}
		for index, name := range expected {
			if names[index] != name {
				t.Errorf("part %d is %s, want %s", index, names[index], name)
				return
			}
		}
		if fileContent.String() != "artifact-body" {
			t.Errorf("unexpected file content: %q", fileContent.String())
		}
		io.WriteString(writer, `{"artifact_id":"01234567-89ab-7cde-8f01-23456789abcd","execution_id":"exec-5","artifact_type":"final_report","status":"ready","size_bytes":13,"sha256":"`+strings.Repeat("a", 64)+`","duplicate":false,"created_at":"2026-12-10T09:00:00Z"}`)
	})

	result, err := testClient.UploadArtifact(context.Background(), "exec-5", "claim-token",
		ArtifactUpload{
			ArtifactID:   "01234567-89ab-7cde-8f01-23456789abcd",
			ArtifactType: "final_report",
			SHA256:       strings.Repeat("a", 64),
			SizeBytes:    13,
			MetadataJSON: "{\"k\":\"v\"}",
		}, strings.NewReader("artifact-body"))
	if err != nil {
		t.Fatalf("upload artifact: %v", err)
	}
	if result.Status != "ready" || result.SizeBytes != 13 {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestUploadArtifactRejectsShortContent(t *testing.T) {
	testClient, _ := newTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		t.Error("server must not be called for invalid content length")
	})
	_, err := testClient.UploadArtifact(context.Background(), "exec-6", "claim-token",
		ArtifactUpload{ArtifactID: "01234567-89ab-7cde-8f01-23456789abcd",
			ArtifactType: "final_report", SizeBytes: 100},
		strings.NewReader("short"))
	if err == nil {
		t.Fatal("short content was accepted")
	}
}

func TestReportMethodsClassifyHubErrors(t *testing.T) {
	testClient, _ := newTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusUnauthorized)
		io.WriteString(writer, `{"error":{"code":"unauthorized","message":"invalid worker token"}}`)
	})
	_, err := testClient.AppendLogs(context.Background(), "exec-7", "claim-token",
		[]LogEntry{{ClientEventID: "evt-1", Level: "info", Content: "one"}})
	if err == nil || !isUnauthorized(err) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
	if IsCode(err, "unauthorized") != true {
		t.Fatalf("error code was lost: %v", err)
	}
}

func isUnauthorized(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "http 401") || IsCode(err, "unauthorized"))
}

func TestConflictReasonIsParsed(t *testing.T) {
	testClient, _ := newTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusConflict)
		io.WriteString(writer, `{"error":{"code":"conflict","message":"artifact upload is already in progress","details":{"reason":"upload_in_progress"}}}`)
	})
	_, err := testClient.UploadArtifact(context.Background(), "exec-8", "claim-token",
		ArtifactUpload{ArtifactID: "01234567-89ab-7cde-8f01-23456789abcd",
			ArtifactType: "final_report", SHA256: strings.Repeat("a", 64),
			SizeBytes: 1},
		strings.NewReader("x"))
	if err == nil {
		t.Fatal("expected conflict error")
	}
	if !HasReason(err, "upload_in_progress") {
		t.Fatalf("conflict reason was not parsed: %v", err)
	}
}
