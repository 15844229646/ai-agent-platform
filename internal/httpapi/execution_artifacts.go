package httpapi

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

// artifactResponse 是产物元数据的公开白名单字段。
//
// 不返回 file_path / content / error_message / upload_started_at /
// task_id / sha256 / stored_sha256 / metadata_json：
// 这些字段要么是内部存储实现，要么可信性尚未被写入侧证明。
type artifactResponse struct {
	ID           string  `json:"id"`
	ExecutionID  string  `json:"execution_id"`
	ArtifactType string  `json:"artifact_type"`
	Status       string  `json:"status"`
	SizeBytes    int64   `json:"size_bytes"`
	SHA256       string  `json:"sha256"`
	DownloadURL  string  `json:"download_url"`
	ReadyAt      *string `json:"ready_at"`
	CreatedAt    string  `json:"created_at"`
}

func newArtifactResponse(record execution.ArtifactRecord, downloadURL string) artifactResponse {
	return artifactResponse{
		ID:           record.ID,
		ExecutionID:  record.ExecutionID,
		ArtifactType: record.ArtifactType,
		Status:       record.Status,
		SizeBytes:    record.SizeBytes,
		SHA256:       record.StoredSHA256,
		DownloadURL:  downloadURL,
		ReadyAt:      formatNullableTime(record.ReadyAt),
		CreatedAt:    domain.FormatTime(record.CreatedAt),
	}
}

type artifactListResponse struct {
	Items  []artifactResponse `json:"items"`
	Total  int                `json:"total"`
	Limit  int                `json:"limit"`
	Offset int                `json:"offset"`
}

// parseArtifactListQuery 解析产物列表分页参数。
//
// limit 缺省 50、上限 200；limit <= 0 或非整数 → 400；
// offset 缺省 0、负数归一为 0、非整数 → 400。
func parseArtifactListQuery(request *http.Request) (int, int, error) {
	query := request.URL.Query()

	limit := execution.DefaultArtifactListLimit
	if rawLimit := strings.TrimSpace(query.Get("limit")); rawLimit != "" {
		parsedLimit, err := strconv.Atoi(rawLimit)
		if err != nil {
			return 0, 0, fmt.Errorf("limit must be an integer")
		}
		if parsedLimit < 1 {
			return 0, 0, fmt.Errorf("limit must be a positive integer")
		}
		limit = parsedLimit
		if limit > execution.MaxArtifactListLimit {
			limit = execution.MaxArtifactListLimit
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

// handleListExecutionArtifacts 返回某执行轮次的 ready 产物元数据。
//
// 本接口不提供文件下载；下载与路径校验属于后续阶段。
func (server *Server) handleListExecutionArtifacts(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	limit, offset, err := parseArtifactListQuery(request)
	if err != nil {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, err.Error(), nil)
		return
	}

	result, err := server.tasks.ListExecutionArtifacts(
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

	items := make([]artifactResponse, 0, len(result.Items))
	projectID := chi.URLParam(request, "projectID")
	taskID := chi.URLParam(request, "taskID")
	executionID := chi.URLParam(request, "executionID")
	for _, record := range result.Items {
		downloadURL := fmt.Sprintf(
			"/api/v1/projects/%s/tasks/%s/executions/%s/artifacts/%s/download",
			url.PathEscape(projectID), url.PathEscape(taskID),
			url.PathEscape(executionID), url.PathEscape(record.ID))
		items = append(items, newArtifactResponse(record, downloadURL))
	}
	writeJSON(responseWriter, http.StatusOK, artifactListResponse{
		Items:  items,
		Total:  result.Total,
		Limit:  limit,
		Offset: offset,
	})
}
