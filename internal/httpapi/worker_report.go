package httpapi

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

// Worker 过程数据上报的请求 DTO。
//
// 全部字段使用白名单：请求体里出现 worker_id / agent_id / task_id /
// project_id / approval_id / decision 时，严格 JSON 解码会直接拒绝。
type workerLogEntryRequest struct {
	ClientEventID string `json:"client_event_id"`
	Level         string `json:"level"`
	Content       string `json:"content"`
	CreatedAt     string `json:"created_at"`
}

type workerLogsRequest struct {
	Logs []workerLogEntryRequest `json:"logs"`
}

type workerLogsResponse struct {
	Accepted int `json:"accepted"`
	Ignored  int `json:"ignored"`
	FirstSeq int `json:"first_seq"`
	LastSeq  int `json:"last_seq"`
}

type workerStepRequest struct {
	StepIndex int    `json:"step_index"`
	StepName  string `json:"step_name"`
	Status    string `json:"status"`
	Result    string `json:"result"`
}

type workerStepResponse struct {
	StepIndex  int     `json:"step_index"`
	Status     string  `json:"status"`
	Created    bool    `json:"created"`
	StartedAt  *string `json:"started_at"`
	FinishedAt *string `json:"finished_at"`
}

type workerCommandRequest struct {
	ClientEventID string `json:"client_event_id"`
	Tool          string `json:"tool"`
	Command       string `json:"command"`
	OutputExcerpt string `json:"output_excerpt"`
	ExitCode      *int   `json:"exit_code"`
	StartedAt     string `json:"started_at"`
	FinishedAt    string `json:"finished_at"`
}

type workerCommandResponse struct {
	CommandSeq int  `json:"command_seq"`
	Created    bool `json:"created"`
}

// handleWorkerAppendLogs 批量写入执行日志。
func (server *Server) handleWorkerAppendLogs(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	authenticated, ok := workerFromContext(request.Context())
	if !ok {
		writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized,
			"worker authentication required", nil)
		return
	}
	claimToken, ok := requireExecutionClaimToken(responseWriter, request)
	if !ok {
		return
	}

	var payload workerLogsRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}
	if len(payload.Logs) == 0 {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			"logs must not be empty", nil)
		return
	}

	entries := make([]execution.WorkerLogEntry, 0, len(payload.Logs))
	for index, item := range payload.Logs {
		var createdAt *time.Time
		if strings.TrimSpace(item.CreatedAt) != "" {
			parsed, err := domain.ParseTime(item.CreatedAt)
			if err != nil {
				writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
					"logs["+strconv.Itoa(index)+"].created_at is not a valid RFC3339 timestamp", nil)
				return
			}
			createdAt = &parsed
		}
		entries = append(entries, execution.WorkerLogEntry{
			ClientEventID: item.ClientEventID,
			Level:         item.Level,
			Content:       item.Content,
			CreatedAt:     createdAt,
		})
	}

	executionID := chi.URLParam(request, "executionID")
	result, err := server.tasks.AppendWorkerLogs(
		request.Context(), authenticated.ID, executionID, claimToken, entries)
	if err != nil {
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, workerLogsResponse{
		Accepted: result.Accepted,
		Ignored:  result.Ignored,
		FirstSeq: result.FirstSeq,
		LastSeq:  result.LastSeq,
	})
}

// handleWorkerUpsertStep 创建或推进一个执行步骤。
func (server *Server) handleWorkerUpsertStep(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	authenticated, ok := workerFromContext(request.Context())
	if !ok {
		writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized,
			"worker authentication required", nil)
		return
	}
	claimToken, ok := requireExecutionClaimToken(responseWriter, request)
	if !ok {
		return
	}

	var payload workerStepRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}

	executionID := chi.URLParam(request, "executionID")
	result, err := server.tasks.UpsertWorkerStep(
		request.Context(), authenticated.ID, executionID, claimToken,
		execution.WorkerStepUpdate{
			StepIndex: payload.StepIndex,
			StepName:  payload.StepName,
			Status:    payload.Status,
			Result:    payload.Result,
		})
	if err != nil {
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}

	response := workerStepResponse{
		StepIndex: result.StepIndex,
		Status:    result.Status,
		Created:   result.Created,
	}
	if result.StartedAt != nil {
		formatted := domain.FormatTime(*result.StartedAt)
		response.StartedAt = &formatted
	}
	if result.FinishedAt != nil {
		formatted := domain.FormatTime(*result.FinishedAt)
		response.FinishedAt = &formatted
	}
	writeJSON(responseWriter, http.StatusOK, response)
}

// handleWorkerReportCommand 写入一条命令执行记录。
func (server *Server) handleWorkerReportCommand(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	authenticated, ok := workerFromContext(request.Context())
	if !ok {
		writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized,
			"worker authentication required", nil)
		return
	}
	claimToken, ok := requireExecutionClaimToken(responseWriter, request)
	if !ok {
		return
	}

	var payload workerCommandRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}

	var startedAt, finishedAt *time.Time
	if strings.TrimSpace(payload.StartedAt) != "" {
		parsed, err := domain.ParseTime(payload.StartedAt)
		if err != nil {
			writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
				"started_at is not a valid RFC3339 timestamp", nil)
			return
		}
		startedAt = &parsed
	}
	if strings.TrimSpace(payload.FinishedAt) != "" {
		parsed, err := domain.ParseTime(payload.FinishedAt)
		if err != nil {
			writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
				"finished_at is not a valid RFC3339 timestamp", nil)
			return
		}
		finishedAt = &parsed
	}

	executionID := chi.URLParam(request, "executionID")
	result, err := server.tasks.RecordWorkerCommand(
		request.Context(), authenticated.ID, executionID, claimToken,
		execution.WorkerCommandReport{
			ClientEventID: payload.ClientEventID,
			Tool:          payload.Tool,
			Command:       payload.Command,
			OutputExcerpt: payload.OutputExcerpt,
			ExitCode:      payload.ExitCode,
			StartedAt:     startedAt,
			FinishedAt:    finishedAt,
		})
	if err != nil {
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, workerCommandResponse{
		CommandSeq: result.CommandSeq,
		Created:    result.Created,
	})
}
