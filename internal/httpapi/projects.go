package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/project"
)

// 项目接口的错误码。
//
// 命名沿用仓库现有约定（小写蛇形，见 docs/api-design.md 1.5）；
// 比通用码更具体的用 project_ 前缀，方便前端区分「项目不存在」与普通 404。
const (
	codeInvalidRequest         = "invalid_request"
	codeInvalidJSON            = "invalid_json"
	codeProjectNotFound        = "project_not_found"
	codeProjectAlreadyExists   = "project_already_exists"
	codeProjectPathForbidden   = "project_path_forbidden"
	codeProjectStatusConflict  = "project_status_conflict"
	codeTaskNotFound           = "task_not_found"
	codeExecutionNotFound      = "execution_not_found"
	codeApprovalNotFound       = "approval_not_found"
	codeApprovalAlreadyDecided = "approval_already_decided"
	codeApprovalExpired        = "approval_expired"
	codeApprovalConflict       = "approval_conflict"
	codeApprovalExecutionEnded = "approval_execution_ended"
	codeProjectUnavailable     = "service_unavailable"
	codeRequestCancelled       = "request_cancelled"
	codeInternalError          = "internal_error"
)

// 列表分页边界，与 docs/api-design.md 1.6 一致。项目与任务列表共用。
const (
	defaultListLimit = 50
	maxListLimit     = 200
)

// maxProjectRequestBytes 限制请求体大小，防止超大 JSON 占用内存。
const maxProjectRequestBytes = 1 << 20

// registerProjectRoutes 注册项目管理路由。
//
// 只做 HTTP 层的事：解析参数、调用 project.Service、映射错误。
// 不出现 SQL，也不出现状态机判断。
func (server *Server) registerProjectRoutes(router chi.Router) {
	router.Route("/projects", func(router chi.Router) {
		router.Get("/", server.handleListProjects)
		router.Post("/", server.handleCreateProject)
		router.Get("/{projectID}", server.handleGetProject)
		router.Patch("/{projectID}", server.handleUpdateProject)
		router.Delete("/{projectID}", server.handleDeleteProject)
		// 任务创建与查询挂在项目下：project_id 只从 URL 取，请求体不能覆盖。
		router.Post("/{projectID}/tasks", server.handleCreateTask)
		router.Get("/{projectID}/tasks", server.handleListTasks)
		router.Get("/{projectID}/tasks/{taskID}", server.handleGetTask)
		router.Get("/{projectID}/tasks/{taskID}/executions/{executionID}/steps",
			server.handleListExecutionSteps)
		router.Get("/{projectID}/tasks/{taskID}/executions/{executionID}/logs",
			server.handleListExecutionLogs)
		router.Get("/{projectID}/tasks/{taskID}/executions/{executionID}/commands",
			server.handleListExecutionCommands)
		router.Get("/{projectID}/tasks/{taskID}/executions/{executionID}/artifacts",
			server.handleListExecutionArtifacts)
		router.Get("/{projectID}/tasks/{taskID}/executions/{executionID}/artifacts/{artifactID}/download",
			server.handleDownloadExecutionArtifact)
		router.Post("/{projectID}/tasks/{taskID}/executions/{executionID}/approvals",
			server.handleCreateApproval)
		router.Get("/{projectID}/tasks/{taskID}/executions/{executionID}/approvals",
			server.handleListApprovals)
		router.Get("/{projectID}/tasks/{taskID}/executions/{executionID}/approvals/{approvalID}",
			server.handleGetApproval)
		router.Get("/{projectID}/tasks/{taskID}/executions/{executionID}/approvals/{approvalID}/wait",
			server.handleWaitApproval)
		router.Post("/{projectID}/tasks/{taskID}/executions/{executionID}/approvals/{approvalID}/decision",
			server.handleDecideApproval)
	})
}

// projectResponse 是返回给控制台的项目公开信息。
//
// 不含 root_path_key（内部派生键）与任何凭据字段。
// worker 验证字段只读返回，客户端无法通过任何接口修改。
type projectResponse struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Description   string  `json:"description"`
	RootPath      string  `json:"root_path"`
	Status        string  `json:"status"`
	TestCommand   string  `json:"test_command"`
	DefaultBranch string  `json:"default_branch"`
	IsWorktree    bool    `json:"is_worktree"`
	GitRoot       string  `json:"git_root"`
	VerifiedAt    *string `json:"verified_at"`
	PolicyVersion int     `json:"policy_version"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
}

func newProjectResponse(record project.Project) projectResponse {
	var verifiedAt *string
	if record.VerifiedAt != nil {
		formatted := domain.FormatTime(*record.VerifiedAt)
		verifiedAt = &formatted
	}
	return projectResponse{
		ID:            record.ID,
		Name:          record.Name,
		Description:   record.Description,
		RootPath:      record.RootPath,
		Status:        string(record.Status),
		TestCommand:   record.TestCommand,
		DefaultBranch: record.DefaultBranch,
		IsWorktree:    record.IsWorktree,
		GitRoot:       record.GitRoot,
		VerifiedAt:    verifiedAt,
		PolicyVersion: record.PolicyVersion,
		CreatedAt:     domain.FormatTime(record.CreatedAt),
		UpdatedAt:     domain.FormatTime(record.UpdatedAt),
	}
}

// projectListResponse 沿用前端 ListResponse 的 items/total，并补充分页参数。
// 暂不使用设计文档里的游标字段（本阶段明确用 limit + offset）。
type projectListResponse struct {
	Items  []projectResponse `json:"items"`
	Total  int               `json:"total"`
	Limit  int               `json:"limit"`
	Offset int               `json:"offset"`
}

// createProjectRequest 是 POST /projects 的请求体。
//
// default_branch 只在创建时可指定；PATCH 不允许修改（docs/api-design.md 2.2）。
type createProjectRequest struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	RootPath      string `json:"root_path"`
	TestCommand   string `json:"test_command"`
	DefaultBranch string `json:"default_branch"`
}

// updateProjectRequest 用指针区分「未提供」与「显式空值」。
//
// 故意不包含 root_path / root_path_key / default_branch / Worker 验证字段：
// 配合 DisallowUnknownFields，客户端尝试提交这些字段会直接得到 400。
type updateProjectRequest struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	TestCommand *string `json:"test_command"`
	Status      *string `json:"status"`
}

func (server *Server) handleCreateProject(responseWriter http.ResponseWriter, request *http.Request) {
	if !server.requireProjectService(responseWriter) {
		return
	}

	var payload createProjectRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}

	created, err := server.projects.Create(request.Context(), project.CreateInput{
		Name:          payload.Name,
		Description:   payload.Description,
		RootPath:      payload.RootPath,
		TestCommand:   payload.TestCommand,
		DefaultBranch: payload.DefaultBranch,
	})
	if err != nil {
		server.writeProjectError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusCreated, newProjectResponse(*created))
}

func (server *Server) handleListProjects(responseWriter http.ResponseWriter, request *http.Request) {
	if !server.requireProjectService(responseWriter) {
		return
	}

	limit, offset, status, err := parseProjectListQuery(request)
	if err != nil {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, err.Error(), nil)
		return
	}

	records, err := server.projects.List(request.Context(), status, limit, offset)
	if err != nil {
		server.writeProjectError(responseWriter, request, err)
		return
	}
	total, err := server.projects.Count(request.Context(), status)
	if err != nil {
		server.writeProjectError(responseWriter, request, err)
		return
	}

	items := make([]projectResponse, 0, len(records))
	for _, record := range records {
		items = append(items, newProjectResponse(record))
	}
	writeJSON(responseWriter, http.StatusOK, projectListResponse{
		Items:  items,
		Total:  total,
		Limit:  limit,
		Offset: offset,
	})
}

func (server *Server) handleGetProject(responseWriter http.ResponseWriter, request *http.Request) {
	if !server.requireProjectService(responseWriter) {
		return
	}

	record, err := server.projects.Get(request.Context(), chi.URLParam(request, "projectID"))
	if err != nil {
		server.writeProjectError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newProjectResponse(*record))
}

func (server *Server) handleUpdateProject(responseWriter http.ResponseWriter, request *http.Request) {
	if !server.requireProjectService(responseWriter) {
		return
	}

	var payload updateProjectRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}

	input := project.UpdateInput{
		Name:        payload.Name,
		Description: payload.Description,
		TestCommand: payload.TestCommand,
	}
	if payload.Status != nil {
		status := project.Status(*payload.Status)
		input.Status = &status
	}
	if input.IsEmpty() {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			"at least one updatable field is required", nil)
		return
	}

	updated, err := server.projects.Update(
		request.Context(), chi.URLParam(request, "projectID"), input)
	if err != nil {
		server.writeProjectError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newProjectResponse(*updated))
}

func (server *Server) handleDeleteProject(responseWriter http.ResponseWriter, request *http.Request) {
	if !server.requireProjectService(responseWriter) {
		return
	}

	projectID := chi.URLParam(request, "projectID")
	if err := server.projects.Delete(request.Context(), projectID); err != nil {
		server.writeProjectError(responseWriter, request, err)
		return
	}

	// 返回归档后的完整项目，便于控制台直接更新本地状态。
	archived, err := server.projects.Get(request.Context(), projectID)
	if err != nil {
		server.writeProjectError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newProjectResponse(*archived))
}

// requireProjectService 在未配置 allowed_roots（服务为 nil）时返回 503。
//
// 不能放行：没有 PathChecker 就无法执行路径授权，静默创建会击穿白名单。
func (server *Server) requireProjectService(responseWriter http.ResponseWriter) bool {
	if server.projects != nil {
		return true
	}
	writeError(responseWriter, http.StatusServiceUnavailable, codeProjectUnavailable,
		"project management is unavailable: allowed_roots is not configured", nil)
	return false
}

// parseProjectListQuery 解析分页与状态筛选。
func parseProjectListQuery(request *http.Request) (int, int, project.Status, error) {
	query := request.URL.Query()

	limit, offset, err := parseLimitOffset(query)
	if err != nil {
		return 0, 0, "", err
	}

	statusFilter := project.Status("")
	if rawStatus := strings.TrimSpace(query.Get("status")); rawStatus != "" {
		candidateStatus := project.Status(rawStatus)
		if !candidateStatus.IsValid() {
			return 0, 0, "", fmt.Errorf("status must be one of active, paused, archived")
		}
		statusFilter = candidateStatus
	}

	return limit, offset, statusFilter, nil
}

// parseLimitOffset 是项目与任务列表共用的分页参数解析。
//
// 规则：
//   - limit 缺省 50；必须是正整数；超过 200 按 200 处理（文档写「上限 200」）
//   - offset 缺省 0；必须是 >= 0 的整数
func parseLimitOffset(query url.Values) (int, int, error) {
	limit := defaultListLimit
	if rawLimit := strings.TrimSpace(query.Get("limit")); rawLimit != "" {
		parsedLimit, err := strconv.Atoi(rawLimit)
		if err != nil {
			return 0, 0, fmt.Errorf("limit must be an integer")
		}
		if parsedLimit < 1 {
			return 0, 0, fmt.Errorf("limit must be a positive integer")
		}
		limit = parsedLimit
		if limit > maxListLimit {
			limit = maxListLimit
		}
	}

	offset := 0
	if rawOffset := strings.TrimSpace(query.Get("offset")); rawOffset != "" {
		parsedOffset, err := strconv.Atoi(rawOffset)
		if err != nil {
			return 0, 0, fmt.Errorf("offset must be an integer")
		}
		if parsedOffset < 0 {
			return 0, 0, fmt.Errorf("offset must not be negative")
		}
		offset = parsedOffset
	}

	return limit, offset, nil
}

// writeProjectError 把领域错误映射成统一错误响应。
func (server *Server) writeProjectError(
	responseWriter http.ResponseWriter, request *http.Request, err error,
) {
	switch {
	case errors.Is(err, project.ErrProjectNotFound):
		writeError(responseWriter, http.StatusNotFound, codeProjectNotFound,
			"project not found", nil)
	case errors.Is(err, project.ErrProjectAlreadyExists):
		writeError(responseWriter, http.StatusConflict, codeProjectAlreadyExists,
			"a project with the same root path already exists", nil)
	case errors.Is(err, project.ErrProjectPathOutsideAllowedRoots):
		writeError(responseWriter, http.StatusForbidden, codeProjectPathForbidden,
			"root path is outside the allowed roots", nil)
	case errors.Is(err, project.ErrProjectArchived):
		writeError(responseWriter, http.StatusConflict, codeProjectStatusConflict,
			"project is archived and cannot be modified", nil)
	case errors.Is(err, project.ErrProjectStatusConflict):
		writeError(responseWriter, http.StatusConflict, codeProjectStatusConflict,
			"project status transition is not allowed", nil)
	case errors.Is(err, project.ErrInvalidProjectStatus):
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			"status must be one of active, paused, archived", nil)
	case errors.Is(err, project.ErrInvalidProjectName):
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			err.Error(), nil)
	case errors.Is(err, project.ErrInvalidProjectPath):
		// mapPathError 产生的消息只含静态说明，不含完整路径。
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			err.Error(), nil)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeError(responseWriter, http.StatusServiceUnavailable, codeRequestCancelled,
			"request was cancelled", nil)
	default:
		server.logger.Error("project request failed",
			"method", request.Method,
			"path", request.URL.Path,
			"error", err,
		)
		writeError(responseWriter, http.StatusInternalServerError, codeInternalError,
			"internal server error", nil)
	}
}

// decodeJSONBody 解码请求体：限制大小、拒绝未知字段、拒绝多余数据。
//
// 未知字段必须拒绝：PATCH 里出现 root_path 之类的字段不能静默忽略，
// 否则「尝试修改不可变字段」会表现为成功但实际没改。
func decodeJSONBody(
	responseWriter http.ResponseWriter, request *http.Request, destination any,
) bool {
	request.Body = http.MaxBytesReader(responseWriter, request.Body, maxProjectRequestBytes)

	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(destination); err != nil {
		code, message := classifyJSONError(err)
		writeError(responseWriter, http.StatusBadRequest, code, message, nil)
		return false
	}

	// 只允许一个 JSON 值：多余内容属于格式错误。
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidJSON,
			"request body must contain a single JSON object", nil)
		return false
	}
	return true
}

// classifyJSONError 区分「JSON 语法错误」与「字段不合法」。
func classifyJSONError(err error) (string, string) {
	var syntaxError *json.SyntaxError
	var typeError *json.UnmarshalTypeError
	var maxBytesError *http.MaxBytesError

	switch {
	case errors.As(err, &syntaxError),
		errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, io.EOF):
		return codeInvalidJSON, "request body is not valid JSON"
	case errors.As(err, &typeError):
		if typeError.Field != "" {
			return codeInvalidRequest, "field " + typeError.Field + " has the wrong type"
		}
		return codeInvalidRequest, "request body has a field with the wrong type"
	case errors.As(err, &maxBytesError):
		return codeInvalidRequest, "request body is too large"
	case strings.Contains(err.Error(), "unknown field"):
		return codeInvalidRequest, "request contains a field that is not allowed"
	default:
		return codeInvalidJSON, "request body could not be decoded"
	}
}
