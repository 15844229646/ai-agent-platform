package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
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
		server.logger.Error("create task failed",
			"method", request.Method,
			"path", request.URL.Path,
			"error", err,
		)
		writeError(responseWriter, http.StatusInternalServerError, codeInternalError,
			"internal server error", nil)
	}
}
