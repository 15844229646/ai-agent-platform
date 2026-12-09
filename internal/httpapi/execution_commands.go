package httpapi

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

// commandResponse 是执行命令的公开字段。
//
// 不返回 task_id（冗余）与 working_directory（Worker 本地绝对路径）。
// Command / OutputExcerpt 已在 Service 层脱敏。
type commandResponse struct {
	ID            string  `json:"id"`
	ExecutionID   string  `json:"execution_id"`
	CommandSeq    int     `json:"command_seq"`
	Tool          string  `json:"tool"`
	Command       string  `json:"command"`
	ExitCode      *int    `json:"exit_code"`
	OutputExcerpt string  `json:"output_excerpt"`
	StartedAt     *string `json:"started_at"`
	FinishedAt    *string `json:"finished_at"`
	ApprovalID    *string `json:"approval_id"`
	Decision      string  `json:"decision"`
	CreatedAt     string  `json:"created_at"`
}

func newCommandResponse(record execution.CommandRecord) commandResponse {
	return commandResponse{
		ID:            record.ID,
		ExecutionID:   record.ExecutionID,
		CommandSeq:    record.CommandSeq,
		Tool:          record.Tool,
		Command:       record.Command,
		ExitCode:      record.ExitCode,
		OutputExcerpt: record.OutputExcerpt,
		StartedAt:     formatNullableTime(record.StartedAt),
		FinishedAt:    formatNullableTime(record.FinishedAt),
		ApprovalID:    record.ApprovalID,
		Decision:      record.Decision,
		CreatedAt:     domain.FormatTime(record.CreatedAt),
	}
}

type commandListResponse struct {
	Items  []commandResponse `json:"items"`
	Total  int               `json:"total"`
	Limit  int               `json:"limit"`
	Offset int               `json:"offset"`
}

// parseCommandListQuery 解析命令列表分页参数，规则与 Steps 一致。
func parseCommandListQuery(request *http.Request) (int, int, error) {
	query := request.URL.Query()

	limit := execution.DefaultCommandListLimit
	if rawLimit := strings.TrimSpace(query.Get("limit")); rawLimit != "" {
		parsedLimit, err := strconv.Atoi(rawLimit)
		if err != nil {
			return 0, 0, fmt.Errorf("limit must be an integer")
		}
		if parsedLimit < 1 {
			return 0, 0, fmt.Errorf("limit must be a positive integer")
		}
		limit = parsedLimit
		if limit > execution.MaxCommandListLimit {
			limit = execution.MaxCommandListLimit
		}
	}

	offset := 0
	if rawOffset := strings.TrimSpace(query.Get("offset")); rawOffset != "" {
		parsedOffset, err := strconv.Atoi(rawOffset)
		if err != nil {
			return 0, 0, fmt.Errorf("offset must be an integer")
		}
		if parsedOffset > 0 {
			offset = parsedOffset
		}
	}

	return limit, offset, nil
}

// handleListExecutionCommands 返回某执行轮次的命令记录。
func (server *Server) handleListExecutionCommands(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	limit, offset, err := parseCommandListQuery(request)
	if err != nil {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, err.Error(), nil)
		return
	}

	result, err := server.tasks.ListExecutionCommands(
		request.Context(),
		chi.URLParam(request, "projectID"),
		chi.URLParam(request, "taskID"),
		chi.URLParam(request, "executionID"),
		limit,
		offset,
	)
	if err != nil {
		server.writeTaskError(responseWriter, request, err)
		return
	}

	items := make([]commandResponse, 0, len(result.Items))
	for _, record := range result.Items {
		items = append(items, newCommandResponse(record))
	}
	writeJSON(responseWriter, http.StatusOK, commandListResponse{
		Items:  items,
		Total:  result.Total,
		Limit:  limit,
		Offset: offset,
	})
}
