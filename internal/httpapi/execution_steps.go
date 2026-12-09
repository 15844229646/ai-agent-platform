package httpapi

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

// stepResponse 是执行步骤的公开字段。
//
// 不返回冗余的 task_id：归属由 URL 中的 project/task/execution 链确定。
type stepResponse struct {
	ID          string  `json:"id"`
	ExecutionID string  `json:"execution_id"`
	StepIndex   int     `json:"step_index"`
	StepName    string  `json:"step_name"`
	Status      string  `json:"status"`
	Result      string  `json:"result"`
	StartedAt   *string `json:"started_at"`
	FinishedAt  *string `json:"finished_at"`
}

func newStepResponse(record execution.StepRecord) stepResponse {
	return stepResponse{
		ID:          record.ID,
		ExecutionID: record.ExecutionID,
		StepIndex:   record.StepIndex,
		StepName:    record.StepName,
		Status:      record.Status,
		Result:      record.Result,
		StartedAt:   formatNullableTime(record.StartedAt),
		FinishedAt:  formatNullableTime(record.FinishedAt),
	}
}

type stepListResponse struct {
	Items  []stepResponse `json:"items"`
	Total  int            `json:"total"`
	Limit  int            `json:"limit"`
	Offset int            `json:"offset"`
}

// parseStepListQuery 解析步骤列表参数。
//
// 规则与现有列表接口的差异：
//   - 默认 limit 200、上限 500
//   - limit <= 0 或非数字 → 400（与项目/任务列表一致）
//   - offset 负数归一为 0（任务书明确要求），非数字 → 400
func parseStepListQuery(request *http.Request) (int, int, error) {
	query := request.URL.Query()

	limit := execution.DefaultStepListLimit
	if rawLimit := strings.TrimSpace(query.Get("limit")); rawLimit != "" {
		parsedLimit, err := strconv.Atoi(rawLimit)
		if err != nil {
			return 0, 0, fmt.Errorf("limit must be an integer")
		}
		if parsedLimit < 1 {
			return 0, 0, fmt.Errorf("limit must be a positive integer")
		}
		limit = parsedLimit
		if limit > execution.MaxStepListLimit {
			limit = execution.MaxStepListLimit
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

// handleListExecutionSteps 返回某执行轮次的步骤列表。
//
// 归属校验与数据读取由 Service 在同一个 ReadTx 内完成；
// Handler 只负责解析参数、映射错误和组装响应。
func (server *Server) handleListExecutionSteps(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	limit, offset, err := parseStepListQuery(request)
	if err != nil {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, err.Error(), nil)
		return
	}

	result, err := server.tasks.ListExecutionSteps(
		request.Context(),
		chi.URLParam(request, "projectID"),
		chi.URLParam(request, "taskID"),
		chi.URLParam(request, "executionID"),
		limit, offset,
	)
	if err != nil {
		server.writeTaskError(responseWriter, request, err)
		return
	}

	items := make([]stepResponse, 0, len(result.Items))
	for _, record := range result.Items {
		items = append(items, newStepResponse(record))
	}
	writeJSON(responseWriter, http.StatusOK, stepListResponse{
		Items:  items,
		Total:  result.Total,
		Limit:  limit,
		Offset: offset,
	})
}
