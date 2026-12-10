package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// LogEntry 是一条 Worker 日志。
type LogEntry struct {
	ClientEventID string
	Level         string
	Content       string
	CreatedAt     string
}

// LogsResult 是批量日志写入结果。
type LogsResult struct {
	Accepted int
	Ignored  int
	FirstSeq int
	LastSeq  int
}

// StepUpdate 是一次步骤上报。
type StepUpdate struct {
	StepIndex int
	StepName  string
	Status    string
	Result    string
}

// StepResult 是步骤写入结果。
type StepResult struct {
	StepIndex  int
	Status     string
	Created    bool
	StartedAt  *string
	FinishedAt *string
}

// CommandReport 是一条命令执行记录。
type CommandReport struct {
	ClientEventID string
	Tool          string
	Command       string
	OutputExcerpt string
	ExitCode      *int
	StartedAt     string
	FinishedAt    string
}

// CommandResult 是命令写入结果。
type CommandResult struct {
	CommandSeq int
	Created    bool
}

// ArtifactUpload 是上传前的元数据；内容单独以 Reader 传入。
type ArtifactUpload struct {
	ArtifactID   string
	ArtifactType string
	SHA256       string
	SizeBytes    int64
	MetadataJSON string
}

// ArtifactResult 是 Hub 确认后的产物元数据。
type ArtifactResult struct {
	ArtifactID   string
	ExecutionID  string
	ArtifactType string
	Status       string
	SizeBytes    int64
	SHA256       string
	Duplicate    bool
	ReadyAt      *string
	CreatedAt    string
}

// AppendLogs 批量上报日志（1–100 条）。
func (client *Client) AppendLogs(
	ctx context.Context, executionID, claimToken string, entries []LogEntry,
) (*LogsResult, error) {
	if len(entries) == 0 {
		return &LogsResult{}, nil
	}
	payloadLogs := make([]map[string]string, 0, len(entries))
	for _, entry := range entries {
		item := map[string]string{
			"client_event_id": entry.ClientEventID,
			"level":           entry.Level,
			"content":         entry.Content,
		}
		if strings.TrimSpace(entry.CreatedAt) != "" {
			item["created_at"] = entry.CreatedAt
		}
		payloadLogs = append(payloadLogs, item)
	}
	var payload struct {
		Accepted int `json:"accepted"`
		Ignored  int `json:"ignored"`
		FirstSeq int `json:"first_seq"`
		LastSeq  int `json:"last_seq"`
	}
	if err := client.doAuthenticated(ctx, "append_logs", http.MethodPost,
		executionPath(executionID, "logs"), map[string]any{"logs": payloadLogs},
		claimToken, &payload); err != nil {
		return nil, redactSecrets(err, claimToken, client.token)
	}
	return &LogsResult{
		Accepted: payload.Accepted,
		Ignored:  payload.Ignored,
		FirstSeq: payload.FirstSeq,
		LastSeq:  payload.LastSeq,
	}, nil
}

// UpsertStep 创建或推进一个步骤。
func (client *Client) UpsertStep(
	ctx context.Context, executionID, claimToken string, update StepUpdate,
) (*StepResult, error) {
	var payload struct {
		StepIndex  int     `json:"step_index"`
		Status     string  `json:"status"`
		Created    bool    `json:"created"`
		StartedAt  *string `json:"started_at"`
		FinishedAt *string `json:"finished_at"`
	}
	if err := client.doAuthenticated(ctx, "upsert_step", http.MethodPost,
		executionPath(executionID, "steps"), map[string]any{
			"step_index": update.StepIndex,
			"step_name":  update.StepName,
			"status":     update.Status,
			"result":     update.Result,
		}, claimToken, &payload); err != nil {
		return nil, redactSecrets(err, claimToken, client.token)
	}
	return &StepResult{
		StepIndex:  payload.StepIndex,
		Status:     payload.Status,
		Created:    payload.Created,
		StartedAt:  payload.StartedAt,
		FinishedAt: payload.FinishedAt,
	}, nil
}

// ReportCommand 写入一条真实执行的命令。
func (client *Client) ReportCommand(
	ctx context.Context, executionID, claimToken string, report CommandReport,
) (*CommandResult, error) {
	body := map[string]any{
		"client_event_id": report.ClientEventID,
		"tool":            report.Tool,
		"command":         report.Command,
		"output_excerpt":  report.OutputExcerpt,
	}
	if report.ExitCode != nil {
		body["exit_code"] = *report.ExitCode
	}
	if strings.TrimSpace(report.StartedAt) != "" {
		body["started_at"] = report.StartedAt
	}
	if strings.TrimSpace(report.FinishedAt) != "" {
		body["finished_at"] = report.FinishedAt
	}
	var payload struct {
		CommandSeq int  `json:"command_seq"`
		Created    bool `json:"created"`
	}
	if err := client.doAuthenticated(ctx, "report_command", http.MethodPost,
		executionPath(executionID, "commands"), body, claimToken, &payload); err != nil {
		return nil, redactSecrets(err, claimToken, client.token)
	}
	return &CommandResult{CommandSeq: payload.CommandSeq, Created: payload.Created}, nil
}

// UploadArtifact 以 multipart/form-data 上传一个产物。
//
// 字段必须出现在 file part 之前：Hub 的解析器在遇到 file 时立即处理上传。
func (client *Client) UploadArtifact(
	ctx context.Context, executionID, claimToken string,
	upload ArtifactUpload, content io.Reader,
) (*ArtifactResult, error) {
	if content == nil {
		return nil, fmt.Errorf("artifact content is required")
	}
	if client.token == "" {
		return nil, fmt.Errorf("%w: worker token is not configured", ErrUnauthorized)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	fields := []struct {
		name  string
		value string
	}{
		{"artifact_id", upload.ArtifactID},
		{"artifact_type", upload.ArtifactType},
		{"sha256", upload.SHA256},
		{"size_bytes", strconv.FormatInt(upload.SizeBytes, 10)},
		{"metadata", defaultMetadata(upload.MetadataJSON)},
	}
	for _, field := range fields {
		if err := writer.WriteField(field.name, field.value); err != nil {
			return nil, fmt.Errorf("write artifact field %s: %w", field.name, err)
		}
	}
	filePart, err := writer.CreateFormFile("file", "artifact.bin")
	if err != nil {
		return nil, fmt.Errorf("create artifact file part: %w", err)
	}
	written, err := io.Copy(filePart, content)
	if err != nil {
		return nil, fmt.Errorf("write artifact content: %w", err)
	}
	if written != upload.SizeBytes {
		return nil, fmt.Errorf("artifact content size %d does not match declared %d",
			written, upload.SizeBytes)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close artifact multipart body: %w", err)
	}

	requestURL, err := url.JoinPath(client.baseURL.String(), executionPath(executionID, "artifacts"))
	if err != nil {
		return nil, fmt.Errorf("build artifact url: %w", err)
	}
	request, err := client.newRequest(ctx, "upload_artifact", http.MethodPost, requestURL,
		&body, writer.FormDataContentType(), claimToken)
	if err != nil {
		return nil, err
	}
	var payload struct {
		ArtifactID   string  `json:"artifact_id"`
		ExecutionID  string  `json:"execution_id"`
		ArtifactType string  `json:"artifact_type"`
		Status       string  `json:"status"`
		SizeBytes    int64   `json:"size_bytes"`
		SHA256       string  `json:"sha256"`
		Duplicate    bool    `json:"duplicate"`
		ReadyAt      *string `json:"ready_at"`
		CreatedAt    string  `json:"created_at"`
	}
	if err := client.executeRequest("upload_artifact", request, &payload); err != nil {
		return nil, redactSecrets(err, claimToken, client.token)
	}
	return &ArtifactResult{
		ArtifactID:   payload.ArtifactID,
		ExecutionID:  payload.ExecutionID,
		ArtifactType: payload.ArtifactType,
		Status:       payload.Status,
		SizeBytes:    payload.SizeBytes,
		SHA256:       payload.SHA256,
		Duplicate:    payload.Duplicate,
		ReadyAt:      payload.ReadyAt,
		CreatedAt:    payload.CreatedAt,
	}, nil
}

func defaultMetadata(metadata string) string {
	if strings.TrimSpace(metadata) == "" {
		return "{}"
	}
	return metadata
}
