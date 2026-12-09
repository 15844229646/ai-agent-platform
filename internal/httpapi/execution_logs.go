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

// logResponse 是执行日志的公开字段。
//
// 不返回冗余 task_id；Content 已在 Service 层脱敏。
type logResponse struct {
	ID          string `json:"id"`
	ExecutionID string `json:"execution_id"`
	Seq         int    `json:"seq"`
	Level       string `json:"level"`
	Source      string `json:"source"`
	Content     string `json:"content"`
	CreatedAt   string `json:"created_at"`
}

func newLogResponse(record execution.LogRecord) logResponse {
	return logResponse{
		ID:          record.ID,
		ExecutionID: record.ExecutionID,
		Seq:         record.Seq,
		Level:       record.Level,
		Source:      record.Source,
		Content:     record.Content,
		CreatedAt:   domain.FormatTime(record.CreatedAt),
	}
}

type logListResponse struct {
	Items        []logResponse `json:"items"`
	AfterSeq     int           `json:"after_seq"`
	NextAfterSeq int           `json:"next_after_seq"`
	Limit        int           `json:"limit"`
}

// parseLogListQuery 解析日志游标与条数。
//
// 规则：
//   - after_seq 缺省 0；必须是 >= 0 的整数（负数/非数字 → 400）
//   - limit 缺省 500、上限 1000；<= 0 或非数字 → 400
//   - 超大整数会让 Atoi 失败，按参数错误处理
func parseLogListQuery(request *http.Request) (int, int, error) {
	query := request.URL.Query()

	afterSeq := 0
	if rawAfterSeq := strings.TrimSpace(query.Get("after_seq")); rawAfterSeq != "" {
		parsedAfterSeq, err := strconv.Atoi(rawAfterSeq)
		if err != nil {
			return 0, 0, fmt.Errorf("after_seq must be an integer")
		}
		if parsedAfterSeq < 0 {
			return 0, 0, fmt.Errorf("after_seq must not be negative")
		}
		afterSeq = parsedAfterSeq
	}

	limit := execution.DefaultLogListLimit
	if rawLimit := strings.TrimSpace(query.Get("limit")); rawLimit != "" {
		parsedLimit, err := strconv.Atoi(rawLimit)
		if err != nil {
			return 0, 0, fmt.Errorf("limit must be an integer")
		}
		if parsedLimit < 1 {
			return 0, 0, fmt.Errorf("limit must be a positive integer")
		}
		limit = parsedLimit
		if limit > execution.MaxLogListLimit {
			limit = execution.MaxLogListLimit
		}
	}

	return afterSeq, limit, nil
}

// handleListExecutionLogs 以 seq 游标返回某执行轮次的日志。
//
// 归属校验与查询由 Service 在同一个 ReadTx 内完成。
func (server *Server) handleListExecutionLogs(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	afterSeq, limit, err := parseLogListQuery(request)
	if err != nil {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, err.Error(), nil)
		return
	}

	result, err := server.tasks.ListExecutionLogs(
		request.Context(),
		chi.URLParam(request, "projectID"),
		chi.URLParam(request, "taskID"),
		chi.URLParam(request, "executionID"),
		afterSeq,
		limit,
	)
	if err != nil {
		server.writeTaskError(responseWriter, request, err)
		return
	}

	items := make([]logResponse, 0, len(result.Items))
	for _, record := range result.Items {
		items = append(items, newLogResponse(record))
	}
	writeJSON(responseWriter, http.StatusOK, logListResponse{
		Items:        items,
		AfterSeq:     result.AfterSeq,
		NextAfterSeq: result.NextAfterSeq,
		Limit:        result.Limit,
	})
}
