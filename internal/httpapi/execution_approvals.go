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

// approvalResponse 是审批记录的公开字段。
//
// 不返回冗余 task_id；主体字段（requested_by / decided_by）只是审计标签，
// 当前 V0.1 没有用户认证，不能当成可信身份。
type approvalResponse struct {
	ID                string  `json:"id"`
	ExecutionID       string  `json:"execution_id"`
	Action            string  `json:"action"`
	Description       string  `json:"description"`
	RiskLevel         string  `json:"risk_level"`
	Status            string  `json:"status"`
	Source            string  `json:"source"`
	ExternalRequestID string  `json:"external_request_id"`
	RequestedBy       string  `json:"requested_by"`
	DecidedBy         string  `json:"decided_by"`
	DecisionNote      string  `json:"decision_note"`
	DecidedAt         *string `json:"decided_at"`
	DeliveredAt       *string `json:"delivered_at"`
	ReplyConfirmedAt  *string `json:"reply_confirmed_at"`
	ReplyStatus       string  `json:"reply_status"`
	ExpiresAt         string  `json:"expires_at"`
	CreatedAt         string  `json:"created_at"`
	UpdatedAt         string  `json:"updated_at"`
}

func newApprovalResponse(record execution.ApprovalRecord) approvalResponse {
	return approvalResponse{
		ID:                record.ID,
		ExecutionID:       record.ExecutionID,
		Action:            record.Action,
		Description:       record.Description,
		RiskLevel:         record.RiskLevel,
		Status:            record.Status,
		Source:            record.Source,
		ExternalRequestID: record.ExternalRequestID,
		RequestedBy:       record.RequestedBy,
		DecidedBy:         record.DecidedBy,
		DecisionNote:      record.DecisionNote,
		DecidedAt:         formatNullableTime(record.DecidedAt),
		DeliveredAt:       formatNullableTime(record.DeliveredAt),
		ReplyConfirmedAt:  formatNullableTime(record.ReplyConfirmedAt),
		ReplyStatus:       record.ReplyStatus,
		ExpiresAt:         domain.FormatTime(record.ExpiresAt),
		CreatedAt:         domain.FormatTime(record.CreatedAt),
		UpdatedAt:         domain.FormatTime(record.UpdatedAt),
	}
}

type approvalListResponse struct {
	Items  []approvalResponse `json:"items"`
	Total  int                `json:"total"`
	Limit  int                `json:"limit"`
	Offset int                `json:"offset"`
}

// createApprovalRequest 是创建审批的请求体。
type createApprovalRequest struct {
	Action            string `json:"action"`
	Description       string `json:"description"`
	RiskLevel         string `json:"risk_level"`
	Source            string `json:"source"`
	ExternalRequestID string `json:"external_request_id"`
	RequestedBy       string `json:"requested_by"`
	TimeoutSeconds    int    `json:"timeout_seconds"`
}

type decideApprovalRequest struct {
	Decision  string `json:"decision"`
	Note      string `json:"note"`
	DecidedBy string `json:"decided_by"`
}

// parseApprovalListQuery 解析审批列表参数，规则与 Steps/Commands 一致。
func parseApprovalListQuery(request *http.Request) (string, int, int, error) {
	query := request.URL.Query()

	statusFilter := ""
	if rawStatus := strings.TrimSpace(query.Get("status")); rawStatus != "" {
		switch rawStatus {
		case "pending", "approved", "rejected", "expired", "cancelled":
			statusFilter = rawStatus
		default:
			return "", 0, 0, fmt.Errorf(
				"status must be one of pending, approved, rejected, expired, cancelled")
		}
	}

	limit := execution.DefaultApprovalListLimit
	if rawLimit := strings.TrimSpace(query.Get("limit")); rawLimit != "" {
		parsedLimit, err := strconv.Atoi(rawLimit)
		if err != nil {
			return "", 0, 0, fmt.Errorf("limit must be an integer")
		}
		if parsedLimit < 1 {
			return "", 0, 0, fmt.Errorf("limit must be a positive integer")
		}
		limit = parsedLimit
		if limit > execution.MaxApprovalListLimit {
			limit = execution.MaxApprovalListLimit
		}
	}

	offset := 0
	if rawOffset := strings.TrimSpace(query.Get("offset")); rawOffset != "" {
		parsedOffset, err := strconv.Atoi(rawOffset)
		if err != nil {
			return "", 0, 0, fmt.Errorf("offset must be an integer")
		}
		if parsedOffset > 0 {
			offset = parsedOffset
		}
	}

	return statusFilter, limit, offset, nil
}

// parseApprovalWaitTimeout 解析长轮询超时（秒），默认 25、上限 60。
func parseApprovalWaitTimeout(request *http.Request) (int, error) {
	rawTimeout := strings.TrimSpace(request.URL.Query().Get("timeout"))
	if rawTimeout == "" {
		return execution.DefaultApprovalWaitSeconds, nil
	}
	timeoutSeconds, err := strconv.Atoi(rawTimeout)
	if err != nil {
		return 0, fmt.Errorf("timeout must be an integer")
	}
	if timeoutSeconds < 1 {
		return 0, fmt.Errorf("timeout must be a positive integer")
	}
	if timeoutSeconds > execution.MaxApprovalWaitSeconds {
		timeoutSeconds = execution.MaxApprovalWaitSeconds
	}
	return timeoutSeconds, nil
}

func (server *Server) handleCreateApproval(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	var payload createApprovalRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}

	record, created, err := server.tasks.CreateApproval(
		request.Context(),
		chi.URLParam(request, "projectID"),
		chi.URLParam(request, "taskID"),
		chi.URLParam(request, "executionID"),
		execution.CreateApprovalInput{
			Action:            payload.Action,
			Description:       payload.Description,
			RiskLevel:         payload.RiskLevel,
			Source:            payload.Source,
			ExternalRequestID: payload.ExternalRequestID,
			RequestedBy:       payload.RequestedBy,
			TimeoutSeconds:    payload.TimeoutSeconds,
		},
	)
	if err != nil {
		server.writeTaskError(responseWriter, request, err)
		return
	}

	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(responseWriter, status, newApprovalResponse(*record))
}

func (server *Server) handleListApprovals(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	statusFilter, limit, offset, err := parseApprovalListQuery(request)
	if err != nil {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, err.Error(), nil)
		return
	}

	result, err := server.tasks.ListApprovals(
		request.Context(),
		chi.URLParam(request, "projectID"),
		chi.URLParam(request, "taskID"),
		chi.URLParam(request, "executionID"),
		statusFilter,
		limit,
		offset,
	)
	if err != nil {
		server.writeTaskError(responseWriter, request, err)
		return
	}

	items := make([]approvalResponse, 0, len(result.Items))
	for _, record := range result.Items {
		items = append(items, newApprovalResponse(record))
	}
	writeJSON(responseWriter, http.StatusOK, approvalListResponse{
		Items:  items,
		Total:  result.Total,
		Limit:  limit,
		Offset: offset,
	})
}

func (server *Server) handleGetApproval(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	record, err := server.tasks.GetApproval(
		request.Context(),
		chi.URLParam(request, "projectID"),
		chi.URLParam(request, "taskID"),
		chi.URLParam(request, "executionID"),
		chi.URLParam(request, "approvalID"),
	)
	if err != nil {
		server.writeTaskError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newApprovalResponse(*record))
}

func (server *Server) handleDecideApproval(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	var payload decideApprovalRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}

	record, err := server.tasks.DecideApproval(
		request.Context(),
		chi.URLParam(request, "projectID"),
		chi.URLParam(request, "taskID"),
		chi.URLParam(request, "executionID"),
		chi.URLParam(request, "approvalID"),
		payload.Decision,
		payload.DecidedBy,
		payload.Note,
	)
	if err != nil {
		server.writeTaskError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newApprovalResponse(*record))
}

func (server *Server) handleWaitApproval(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	timeoutSeconds, err := parseApprovalWaitTimeout(request)
	if err != nil {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, err.Error(), nil)
		return
	}

	record, err := server.tasks.WaitApproval(
		request.Context(),
		chi.URLParam(request, "projectID"),
		chi.URLParam(request, "taskID"),
		chi.URLParam(request, "executionID"),
		chi.URLParam(request, "approvalID"),
		timeoutSeconds,
	)
	if err != nil {
		server.writeTaskError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newApprovalResponse(*record))
}
