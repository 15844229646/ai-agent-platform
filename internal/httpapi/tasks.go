package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// createTaskRequest 是 POST /projects/{id}/tasks 的请求体。
//
// 只包含客户端可以决定的字段。task_id / project_id / agent_id /
// execution_id / status / attempt_count / claim_token 等内部字段不在结构体里，
// 配合 DisallowUnknownFields：请求体出现它们会直接 400，而不是被静默忽略。
type createTaskRequest struct {
	Title        string `json:"title"`
	Description  string `json:"description"`
	Priority     *int   `json:"priority"`
	Model        string `json:"model"`
	MaxAttempts  *int   `json:"max_attempts"`
	ApprovalMode string `json:"approval_mode"`
}

// taskResponse 是创建任务后返回的公开信息。
//
// 不含 agent / execution / claim token 等运行期字段：任务刚创建时这些都还不存在。
type taskResponse struct {
	ID           string `json:"id"`
	ProjectID    string `json:"project_id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	Priority     int    `json:"priority"`
	Status       string `json:"status"`
	ApprovalMode string `json:"approval_mode"`
	Model        string `json:"model"`
	AttemptCount int    `json:"attempt_count"`
	MaxAttempts  int    `json:"max_attempts"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
}

func newTaskResponse(created execution.CreateTaskResult) taskResponse {
	return taskResponse{
		ID:           created.TaskID,
		ProjectID:    created.ProjectID,
		Title:        created.Title,
		Description:  created.Description,
		Priority:     created.Priority,
		Status:       string(created.Status),
		ApprovalMode: created.ApprovalMode,
		Model:        created.Model,
		AttemptCount: created.AttemptCount,
		MaxAttempts:  created.MaxAttempts,
		CreatedAt:    created.CreatedAt,
		UpdatedAt:    created.UpdatedAt,
	}
}

// handleCreateTask 在指定项目下创建任务。
//
// project_id 只从 URL 取；请求体里的同名字段会因未知字段被拒绝。
func (server *Server) handleCreateTask(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	var payload createTaskRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}

	input := execution.CreateTaskInput{
		ProjectID:    chi.URLParam(request, "projectID"),
		Title:        payload.Title,
		Description:  payload.Description,
		Model:        payload.Model,
		ApprovalMode: payload.ApprovalMode,
	}
	if payload.Priority != nil {
		input.Priority = *payload.Priority
		input.PriorityProvided = true
	}
	if payload.MaxAttempts != nil {
		input.MaxAttempts = *payload.MaxAttempts
		input.MaxAttemptsProvided = true
	}

	created, err := server.tasks.CreateTask(request.Context(), input)
	if err != nil {
		server.writeTaskError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusCreated, newTaskResponse(*created))
}

func (server *Server) requireTaskService(responseWriter http.ResponseWriter) bool {
	if server.tasks != nil {
		return true
	}
	writeError(responseWriter, http.StatusServiceUnavailable, codeProjectUnavailable,
		"task service is unavailable", nil)
	return false
}

// writeTaskError 把创建任务的领域错误映射成统一错误响应。
//
// ErrProjectNotActive 与 ErrInvalidTaskInput 是并列的独立错误：
// 前者对应 409（项目状态冲突），后者对应 400（参数非法）。
func (server *Server) writeTaskError(
	responseWriter http.ResponseWriter, request *http.Request, err error,
) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeError(responseWriter, http.StatusNotFound, codeProjectNotFound,
			"project not found", nil)
	case errors.Is(err, execution.ErrTaskNotFound):
		writeError(responseWriter, http.StatusNotFound, codeTaskNotFound,
			"task not found", nil)
	case errors.Is(err, execution.ErrExecutionNotFound):
		writeError(responseWriter, http.StatusNotFound, codeExecutionNotFound,
			"execution not found", nil)
	case errors.Is(err, execution.ErrApprovalNotFound):
		writeError(responseWriter, http.StatusNotFound, codeApprovalNotFound,
			"approval not found", nil)
	case errors.Is(err, execution.ErrApprovalAlreadyDecided):
		writeError(responseWriter, http.StatusConflict, codeApprovalAlreadyDecided,
			"approval has already been decided", nil)
	case errors.Is(err, execution.ErrApprovalExpired):
		writeError(responseWriter, http.StatusConflict, codeApprovalExpired,
			"approval has expired", nil)
	case errors.Is(err, execution.ErrApprovalConflict):
		writeError(responseWriter, http.StatusConflict, codeApprovalConflict,
			"external_request_id conflicts with an existing approval", nil)
	case errors.Is(err, execution.ErrApprovalExecutionInactive):
		writeError(responseWriter, http.StatusConflict, codeApprovalExecutionEnded,
			"execution is no longer active", nil)
	case errors.Is(err, execution.ErrInvalidApprovalInput):
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			err.Error(), nil)
	case errors.Is(err, execution.ErrProjectNotActive):
		writeError(responseWriter, http.StatusConflict, codeProjectStatusConflict,
			"project is not active; cannot create tasks", nil)
	case errors.Is(err, execution.ErrInvalidTaskInput):
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			err.Error(), nil)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeError(responseWriter, http.StatusServiceUnavailable, codeRequestCancelled,
			"request was cancelled", nil)
	default:
		server.logger.Error("task request failed",
			"method", request.Method,
			"path", request.URL.Path,
			"error", err,
		)
		writeError(responseWriter, http.StatusInternalServerError, codeInternalError,
			"internal server error", nil)
	}
}

// taskItemResponse 是任务列表与详情共用的公开字段。
//
// 不含 claim_token / claim_token_hash / agent token 等凭据；
// 这些字段本来也不在 tasks 表中，保留注释是为了防止将来误加。
type taskItemResponse struct {
	ID                 string  `json:"id"`
	ProjectID          string  `json:"project_id"`
	AgentID            *string `json:"agent_id"`
	CurrentExecutionID *string `json:"current_execution_id"`
	Title              string  `json:"title"`
	Description        string  `json:"description"`
	Priority           int     `json:"priority"`
	Status             string  `json:"status"`
	ApprovalMode       string  `json:"approval_mode"`
	Model              string  `json:"model"`
	AttemptCount       int     `json:"attempt_count"`
	MaxAttempts        int     `json:"max_attempts"`
	ResultSummary      string  `json:"result_summary"`
	ErrorMessage       string  `json:"error_message"`
	ErrorCode          string  `json:"error_code"`
	ReviewNote         string  `json:"review_note"`
	CancelRequested    bool    `json:"cancel_requested"`
	CancelRequestedAt  *string `json:"cancel_requested_at"`
	CancelReason       string  `json:"cancel_reason"`
	ClaimedAt          *string `json:"claimed_at"`
	StartedAt          *string `json:"started_at"`
	FinishedAt         *string `json:"finished_at"`
	CreatedAt          string  `json:"created_at"`
	UpdatedAt          string  `json:"updated_at"`
}

func formatNullableTime(value *time.Time) *string {
	if value == nil {
		return nil
	}
	formatted := domain.FormatTime(*value)
	return &formatted
}

func newTaskItemResponse(record execution.TaskRecord) taskItemResponse {
	return taskItemResponse{
		ID:                 record.ID,
		ProjectID:          record.ProjectID,
		AgentID:            record.AgentID,
		CurrentExecutionID: record.CurrentExecutionID,
		Title:              record.Title,
		Description:        record.Description,
		Priority:           record.Priority,
		Status:             string(record.Status),
		ApprovalMode:       record.ApprovalMode,
		Model:              record.Model,
		AttemptCount:       record.AttemptCount,
		MaxAttempts:        record.MaxAttempts,
		ResultSummary:      record.ResultSummary,
		ErrorMessage:       record.ErrorMessage,
		ErrorCode:          record.ErrorCode,
		ReviewNote:         record.ReviewNote,
		CancelRequested:    record.CancelRequested,
		CancelRequestedAt:  formatNullableTime(record.CancelRequestedAt),
		CancelReason:       record.CancelReason,
		ClaimedAt:          formatNullableTime(record.ClaimedAt),
		StartedAt:          formatNullableTime(record.StartedAt),
		FinishedAt:         formatNullableTime(record.FinishedAt),
		CreatedAt:          domain.FormatTime(record.CreatedAt),
		UpdatedAt:          domain.FormatTime(record.UpdatedAt),
	}
}

// taskExecutionResponse 是执行轮次的公开字段。
//
// 明确排除 ClaimTokenHash：凭据哈希不进入任何 HTTP 响应。
// Model 是领取时从任务配置复制到该轮次的快照（task_executions.model），
// 不是 OpenCode 回报的「实际使用模型」；后者尚未实现，不在此处伪造。
type taskExecutionResponse struct {
	ID             string  `json:"id"`
	AttemptNo      int     `json:"attempt_no"`
	AgentID        string  `json:"agent_id"`
	Status         string  `json:"status"`
	Outcome        string  `json:"outcome"`
	Model          string  `json:"model"`
	LeaseExpiresAt string  `json:"lease_expires_at"`
	StartedAt      *string `json:"started_at"`
	HeartbeatAt    *string `json:"heartbeat_at"`
	EndedAt        *string `json:"ended_at"`
	EndReason      string  `json:"end_reason"`
	CreatedAt      string  `json:"created_at"`
	UpdatedAt      string  `json:"updated_at"`
}

func newTaskExecutionResponse(record execution.Record) taskExecutionResponse {
	return taskExecutionResponse{
		ID:             record.ID,
		AttemptNo:      record.AttemptNo,
		AgentID:        record.AgentID,
		Status:         string(record.Status),
		Outcome:        string(record.Outcome),
		Model:          record.Model,
		LeaseExpiresAt: domain.FormatTime(record.LeaseExpiresAt),
		StartedAt:      formatNullableTime(record.StartedAt),
		HeartbeatAt:    formatNullableTime(record.HeartbeatAt),
		EndedAt:        formatNullableTime(record.EndedAt),
		EndReason:      record.EndReason,
		CreatedAt:      domain.FormatTime(record.CreatedAt),
		UpdatedAt:      domain.FormatTime(record.UpdatedAt),
	}
}

type taskDetailResponse struct {
	taskItemResponse
	Executions []taskExecutionResponse `json:"executions"`
}

type taskListResponse struct {
	Items  []taskItemResponse `json:"items"`
	Total  int                `json:"total"`
	Limit  int                `json:"limit"`
	Offset int                `json:"offset"`
}

// parseTaskListQuery 解析任务列表的状态筛选与分页参数。
func parseTaskListQuery(request *http.Request) (int, int, task.Status, error) {
	query := request.URL.Query()

	limit, offset, err := parseLimitOffset(query)
	if err != nil {
		return 0, 0, "", err
	}

	statusFilter := task.Status("")
	if rawStatus := strings.TrimSpace(query.Get("status")); rawStatus != "" {
		candidateStatus := task.Status(rawStatus)
		if !candidateStatus.IsValid() {
			return 0, 0, "", fmt.Errorf("status must be a valid task status")
		}
		statusFilter = candidateStatus
	}

	return limit, offset, statusFilter, nil
}

// handleListTasks 返回指定项目下的任务列表。
//
// 项目不存在 → 404；paused / archived 项目仍可读取历史任务。
func (server *Server) handleListTasks(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	limit, offset, status, err := parseTaskListQuery(request)
	if err != nil {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, err.Error(), nil)
		return
	}

	result, err := server.tasks.ListTasks(
		request.Context(), chi.URLParam(request, "projectID"), status, limit, offset)
	if err != nil {
		server.writeTaskError(responseWriter, request, err)
		return
	}

	items := make([]taskItemResponse, 0, len(result.Items))
	for _, record := range result.Items {
		items = append(items, newTaskItemResponse(record))
	}
	writeJSON(responseWriter, http.StatusOK, taskListResponse{
		Items:  items,
		Total:  result.Total,
		Limit:  limit,
		Offset: offset,
	})
}

// handleGetTask 返回任务详情与执行轮次。
func (server *Server) handleGetTask(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	detail, err := server.tasks.GetTaskDetail(
		request.Context(),
		chi.URLParam(request, "projectID"),
		chi.URLParam(request, "taskID"),
	)
	if err != nil {
		server.writeTaskError(responseWriter, request, err)
		return
	}

	response := taskDetailResponse{taskItemResponse: newTaskItemResponse(*detail.Task)}
	response.Executions = make([]taskExecutionResponse, 0, len(detail.Executions))
	for _, record := range detail.Executions {
		response.Executions = append(response.Executions, newTaskExecutionResponse(record))
	}
	writeJSON(responseWriter, http.StatusOK, response)
}
