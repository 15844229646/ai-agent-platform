package httpapi

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/security"
)

const (
	maxWorkerApprovalToolCallLength = 200
	maxWorkerApprovalToolNameLength = 64
	maxWorkerApprovalResourceCount  = 10
	maxWorkerApprovalResourceLength = 200
	maxWorkerReplyErrorLength       = 1000
	maxWorkerApprovalDescLength     = 4000
	maxWorkerApprovalActionLength   = 500
)

// workerCreateApprovalRequest is G.1 whitelist; unknown fields (source/risk_level/requested_by/task_id/project_id) rejected by strict decode.
type workerCreateApprovalRequest struct {
	ExternalRequestID string   `json:"external_request_id"`
	ToolCallID        string   `json:"tool_call_id"`
	ToolName          string   `json:"tool_name"`
	Resources         []string `json:"resources"`
	Description       string   `json:"description"`
	TimeoutSeconds    int      `json:"timeout_seconds"`
}

type workerReplyConfirmRequest struct {
	ReplyStatus  string `json:"reply_status"`
	ToolOutcome  string `json:"tool_outcome"`
	ErrorMessage string `json:"error_message"`
}

type workerApprovalCreateResponse struct {
	approvalResponse
}

type workerReplyConfirmResponse struct {
	approvalResponse
	ToolOutcome string `json:"tool_outcome"`
}

func newWorkerReplyConfirmResponse(record execution.ApprovalRecord, toolOutcome string) workerReplyConfirmResponse {
	return workerReplyConfirmResponse{approvalResponse: newApprovalResponse(record), ToolOutcome: toolOutcome}
}

func validExternalRequestID(value string) bool {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "per_") {
		return false
	}
	rest := strings.TrimPrefix(value, "per_")
	if len(rest) < 8 || len(rest) > 40 {
		return false
	}
	for _, ch := range rest {
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			continue
		}
		return false
	}
	return true
}

func workerRiskLevel(toolName string) string {
	// D.8 simplified hub-side mapping; unknown tools fail closed to high.
	switch strings.TrimSpace(toolName) {
	case "read", "list", "glob", "grep":
		return "low"
	case "write", "edit":
		return "medium"
	case "shell":
		return "high"
	default:
		return "high"
	}
}

func (server *Server) handleWorkerCreateApproval(responseWriter http.ResponseWriter, request *http.Request) {
	if !server.requireTaskService(responseWriter) {
		return
	}
	authenticated, ok := workerFromContext(request.Context())
	if !ok {
		writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized, "worker authentication required", nil)
		return
	}
	claimToken, ok := requireExecutionClaimToken(responseWriter, request)
	if !ok {
		return
	}
	var payload workerCreateApprovalRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}
	externalRequestID := strings.TrimSpace(payload.ExternalRequestID)
	if !validExternalRequestID(externalRequestID) {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "external_request_id must match per_[A-Za-z0-9]{8,40}", nil)
		return
	}
	toolCallID := strings.TrimSpace(payload.ToolCallID)
	if toolCallID == "" || len([]rune(toolCallID)) > maxWorkerApprovalToolCallLength {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "tool_call_id must be non-empty and at most 200 characters", nil)
		return
	}
	toolName := strings.TrimSpace(payload.ToolName)
	if toolName == "" || len([]rune(toolName)) > maxWorkerApprovalToolNameLength {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "tool_name must be non-empty and at most 64 characters", nil)
		return
	}
	if len(payload.Resources) > maxWorkerApprovalResourceCount {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "resources must contain at most 10 items", nil)
		return
	}
	resources := make([]string, 0, len(payload.Resources))
	for _, item := range payload.Resources {
		trimmed := strings.TrimSpace(item)
		if len([]rune(trimmed)) > maxWorkerApprovalResourceLength {
			writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "resources items must be at most 200 characters", nil)
			return
		}
		trimmed = security.Redact(trimmed)
		resources = append(resources, trimmed)
	}
	description := strings.TrimSpace(payload.Description)
	if len([]rune(description)) > maxWorkerApprovalDescLength {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "description is too long", nil)
		return
	}
	description = security.Redact(description)
	// U1: timeout 不得超过当前剩余租约。收敛在 service 写事务内按 lease_expires_at-now 做
	// （handler 只能看到配置总时长，证明不了剩余租约）；这里只做负值拦截，0 表示缺省由 service 收敛。
	if payload.TimeoutSeconds < 0 {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "timeout_seconds must not be negative", nil)
		return
	}
	timeoutSeconds := payload.TimeoutSeconds
	firstResource := ""
	if len(resources) > 0 {
		firstResource = resources[0]
	}
	action := strings.TrimSpace(toolName + ": " + firstResource)
	if action == ":" || action == "" {
		action = toolName
	}
	if len([]rune(action)) > maxWorkerApprovalActionLength {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "action is too long", nil)
		return
	}
	executionID := chi.URLParam(request, "executionID")
	record, created, _, err := server.tasks.WorkerCreateApproval(request.Context(), authenticated.ID, executionID, claimToken, execution.CreateApprovalInput{
		Action: action, Description: description, RiskLevel: workerRiskLevel(toolName), Source: "opencode_permission",
		ExternalRequestID: externalRequestID, RequestedBy: authenticated.ID, TimeoutSeconds: timeoutSeconds,
	})
	if err != nil {
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(responseWriter, status, newApprovalResponse(*record))
}

func (server *Server) handleWorkerWaitApproval(responseWriter http.ResponseWriter, request *http.Request) {
	if !server.requireTaskService(responseWriter) {
		return
	}
	authenticated, ok := workerFromContext(request.Context())
	if !ok {
		writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized, "worker authentication required", nil)
		return
	}
	claimToken, ok := requireExecutionClaimToken(responseWriter, request)
	if !ok {
		return
	}
	timeoutSeconds := execution.DefaultApprovalWaitSeconds
	if raw := strings.TrimSpace(request.URL.Query().Get("timeout_seconds")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "timeout_seconds must be a positive integer", nil)
			return
		}
		timeoutSeconds = parsed
		if timeoutSeconds > execution.MaxApprovalWaitSeconds {
			timeoutSeconds = execution.MaxApprovalWaitSeconds
		}
	}
	executionID := chi.URLParam(request, "executionID")
	approvalID := chi.URLParam(request, "approvalID")
	record, err := server.tasks.WorkerWaitApproval(request.Context(), authenticated.ID, executionID, approvalID, claimToken, timeoutSeconds)
	if err != nil {
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newApprovalResponse(*record))
}

func (server *Server) handleWorkerReplyConfirm(responseWriter http.ResponseWriter, request *http.Request) {
	if !server.requireTaskService(responseWriter) {
		return
	}
	authenticated, ok := workerFromContext(request.Context())
	if !ok {
		writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized, "worker authentication required", nil)
		return
	}
	claimToken, ok := requireExecutionClaimToken(responseWriter, request)
	if !ok {
		return
	}
	var payload workerReplyConfirmRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}
	replyStatus := strings.TrimSpace(payload.ReplyStatus)
	if replyStatus != "once" && replyStatus != "reject" && replyStatus != "unknown" {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "reply_status must be once, reject or unknown", nil)
		return
	}
	toolOutcome := strings.TrimSpace(payload.ToolOutcome)
	if toolOutcome != "completed" && toolOutcome != "failed" && toolOutcome != "not_executed" && toolOutcome != "unknown" {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "tool_outcome must be completed, failed, not_executed or unknown", nil)
		return
	}
	errorMessage := strings.TrimSpace(payload.ErrorMessage)
	if len([]rune(errorMessage)) > maxWorkerReplyErrorLength {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, "error_message is too long", nil)
		return
	}
	errorMessage = security.Redact(errorMessage)
	executionID := chi.URLParam(request, "executionID")
	approvalID := chi.URLParam(request, "approvalID")
	record, err := server.tasks.WorkerReplyConfirm(request.Context(), authenticated.ID, executionID, approvalID, claimToken, replyStatus, toolOutcome, errorMessage, time.Time{})
	if err != nil {
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newWorkerReplyConfirmResponse(*record, toolOutcome))
}
