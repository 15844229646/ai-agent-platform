package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/internal/worker"
)

// Worker 执行相关的错误码。
const (
	codeExecutionEnded      = "execution_ended"
	codeExecutionMismatch   = "execution_mismatch"
	codeNotLeaseHolder      = "not_lease_holder"
	codeLeaseExpired        = "lease_expired"
	codeInvalidTransition   = "invalid_transition"
	codeCancelRequested     = "cancel_requested"
	codeClaimTokenMissing   = "invalid_request"
	codeIdempotencyConflict = "idempotency_conflict"
)

const (
	maxResultSummaryLength = 8000
	maxErrorMessageLength  = 4000
	maxErrorCodeLength     = 100
	maxReleaseReasonLength = 200
)

// workerClaimTask 是 Claim 响应里的任务执行参数。
type workerClaimTask struct {
	Title        string `json:"title"`
	Description  string `json:"description"`
	Model        string `json:"model"`
	ApprovalMode string `json:"approval_mode"`
	ReviewNote   string `json:"review_note"`
}

// workerClaimProject 是 Claim 响应里的项目执行参数。
//
// root_path 只返回给实际领取到该任务的已认证 Worker。
type workerClaimProject struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	RootPath      string `json:"root_path"`
	TestCommand   string `json:"test_command"`
	DefaultBranch string `json:"default_branch"`
}

type workerClaimPayload struct {
	TaskID         string             `json:"task_id"`
	ExecutionID    string             `json:"execution_id"`
	ClaimToken     string             `json:"claim_token"`
	AttemptNo      int                `json:"attempt_no"`
	LeaseExpiresAt string             `json:"lease_expires_at"`
	Task           workerClaimTask    `json:"task"`
	Project        workerClaimProject `json:"project"`
}

type workerClaimResponse struct {
	Claim            *workerClaimPayload `json:"claim"`
	PollAfterSeconds int                 `json:"poll_after_seconds,omitempty"`
}

type workerClaimRequest struct {
	SupportedModels []string `json:"supported_models"`
}

type workerExecutionRenewResponse struct {
	ExecutionID    string `json:"execution_id"`
	LeaseExpiresAt string `json:"lease_expires_at"`
}

type workerExecutionCompleteRequest struct {
	ResultSummary string `json:"result_summary"`
}

type workerExecutionFailRequest struct {
	ErrorCode    string `json:"error_code"`
	ErrorMessage string `json:"error_message"`
}

type workerExecutionReleaseRequest struct {
	Reason string `json:"reason"`
}

type workerExecutionStatusResponse struct {
	Status      string `json:"status"`
	ExecutionID string `json:"execution_id"`
}

// handleWorkerClaimTask 为已认证 Worker 领取任务。
func (server *Server) handleWorkerClaimTask(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	authenticated, ok := workerFromContext(request.Context())
	if !ok {
		writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized,
			"worker authentication required", nil)
		return
	}

	var payload workerClaimRequest
	// 允许空请求体：不带 supported_models 等价于不限制模型。
	if request.ContentLength != 0 {
		if !decodeJSONBody(responseWriter, request, &payload) {
			return
		}
	}

	claim, err := server.tasks.Claim(
		request.Context(), authenticated.ID, payload.SupportedModels)
	if err != nil {
		if errors.Is(err, domain.ErrNoTaskAvailable) {
			writeJSON(responseWriter, http.StatusOK, workerClaimResponse{
				Claim:            nil,
				PollAfterSeconds: 5,
			})
			return
		}
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}

	writeJSON(responseWriter, http.StatusOK, workerClaimResponse{
		Claim: &workerClaimPayload{
			TaskID:         claim.TaskID,
			ExecutionID:    claim.ExecutionID,
			ClaimToken:     claim.ClaimToken,
			AttemptNo:      claim.AttemptNo,
			LeaseExpiresAt: domain.FormatTime(claim.LeaseExpiresAt),
			Task: workerClaimTask{
				Title:        claim.TaskTitle,
				Description:  claim.TaskDescription,
				Model:        claim.Model,
				ApprovalMode: claim.ApprovalMode,
				ReviewNote:   claim.ReviewNote,
			},
			Project: workerClaimProject{
				ID:            claim.ProjectID,
				Name:          claim.ProjectName,
				RootPath:      claim.RootPath,
				TestCommand:   claim.TestCommand,
				DefaultBranch: claim.DefaultBranch,
			},
		},
	})
}

// requireExecutionClaimToken 从请求头读取 Claim Token。
//
// Token 不放在 URL/Query；缺失时返回 400，格式由领域校验处理。
func requireExecutionClaimToken(
	responseWriter http.ResponseWriter, request *http.Request,
) (string, bool) {
	claimToken := strings.TrimSpace(request.Header.Get("X-Execution-Claim-Token"))
	if claimToken == "" {
		writeError(responseWriter, http.StatusBadRequest, codeClaimTokenMissing,
			"X-Execution-Claim-Token header is required", nil)
		return "", false
	}
	return claimToken, true
}

func (server *Server) handleWorkerStartExecution(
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

	executionID := chi.URLParam(request, "executionID")
	if err := server.tasks.WorkerMarkRunning(
		request.Context(), authenticated.ID, executionID, claimToken); err != nil {
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, workerExecutionStatusResponse{
		Status: "running", ExecutionID: executionID,
	})
}

func (server *Server) handleWorkerRenewExecution(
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

	executionID := chi.URLParam(request, "executionID")
	leaseExpiresAt, err := server.tasks.WorkerRenewLease(
		request.Context(), authenticated.ID, executionID, claimToken)
	if err != nil {
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, workerExecutionRenewResponse{
		ExecutionID:    executionID,
		LeaseExpiresAt: domain.FormatTime(leaseExpiresAt),
	})
}

func (server *Server) handleWorkerCompleteExecution(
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

	var payload workerExecutionCompleteRequest
	// result_summary 可选，空请求体合法。
	if request.ContentLength != 0 {
		if !decodeJSONBody(responseWriter, request, &payload) {
			return
		}
	}
	resultSummary := strings.TrimSpace(payload.ResultSummary)
	if len([]rune(resultSummary)) > maxResultSummaryLength {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			"result_summary is too long", nil)
		return
	}
	// 结果摘要可能夹带凭据，入库前脱敏（与日志/错误文本保持一致）。
	resultSummary = security.Redact(resultSummary)

	executionID := chi.URLParam(request, "executionID")
	if err := server.tasks.WorkerCompleteExecution(
		request.Context(), authenticated.ID, executionID, claimToken, resultSummary); err != nil {
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, workerExecutionStatusResponse{
		Status: "reported", ExecutionID: executionID,
	})
}

func (server *Server) handleWorkerFailExecution(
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

	var payload workerExecutionFailRequest
	// 空请求体会在下面按「缺少 error_code」拒绝。
	if request.ContentLength != 0 {
		if !decodeJSONBody(responseWriter, request, &payload) {
			return
		}
	}
	errorCode := strings.TrimSpace(payload.ErrorCode)
	errorMessage := strings.TrimSpace(payload.ErrorMessage)
	if errorCode == "" || len([]rune(errorCode)) > maxErrorCodeLength {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			"error_code must be a non-empty short string", nil)
		return
	}
	if len([]rune(errorMessage)) > maxErrorMessageLength {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			"error_message is too long", nil)
		return
	}
	errorMessage = security.Redact(errorMessage)

	executionID := chi.URLParam(request, "executionID")
	if err := server.tasks.WorkerFailExecution(
		request.Context(), authenticated.ID, executionID, claimToken,
		errorCode, errorMessage); err != nil {
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, workerExecutionStatusResponse{
		Status: "reported", ExecutionID: executionID,
	})
}

func (server *Server) handleWorkerReleaseExecution(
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

	var payload workerExecutionReleaseRequest
	// reason 可选，空请求体合法。
	if request.ContentLength != 0 {
		if !decodeJSONBody(responseWriter, request, &payload) {
			return
		}
	}
	reason := strings.TrimSpace(payload.Reason)
	if reason == "" {
		reason = "worker_release"
	}
	if len([]rune(reason)) > maxReleaseReasonLength {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			"reason is too long", nil)
		return
	}
	reason = security.Redact(reason)

	executionID := chi.URLParam(request, "executionID")
	if err := server.tasks.WorkerReleaseExecution(
		request.Context(), authenticated.ID, executionID, claimToken, reason); err != nil {
		server.writeWorkerExecutionError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, workerExecutionStatusResponse{
		Status: "reported", ExecutionID: executionID,
	})
}

// writeWorkerExecutionError 映射 Worker 执行生命周期错误。
func (server *Server) writeWorkerExecutionError(
	responseWriter http.ResponseWriter, request *http.Request, err error,
) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeError(responseWriter, http.StatusNotFound, codeExecutionNotFound,
			"execution not found", nil)
	case errors.Is(err, domain.ErrExecutionEnded):
		writeError(responseWriter, http.StatusConflict, codeExecutionEnded,
			"execution has already ended", nil)
	case errors.Is(err, domain.ErrExecutionMismatch):
		writeError(responseWriter, http.StatusConflict, codeExecutionMismatch,
			"execution does not belong to this task", nil)
	case errors.Is(err, domain.ErrNotLeaseHolder):
		writeError(responseWriter, http.StatusConflict, codeNotLeaseHolder,
			"claim token does not match execution", nil)
	case errors.Is(err, domain.ErrLeaseExpired):
		writeError(responseWriter, http.StatusConflict, codeLeaseExpired,
			"execution lease has expired", nil)
	case errors.Is(err, domain.ErrCancelRequested):
		writeError(responseWriter, http.StatusConflict, codeCancelRequested,
			"task cancellation was requested", nil)
	case errors.Is(err, domain.ErrInvalidTransition):
		writeError(responseWriter, http.StatusConflict, codeInvalidTransition,
			"task state transition is not allowed", nil)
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
			"approval conflicts with an existing approval", nil)
	case errors.Is(err, execution.ErrApprovalExecutionInactive):
		writeError(responseWriter, http.StatusConflict, codeApprovalExecutionEnded,
			"execution is no longer active", nil)
	case errors.Is(err, execution.ErrApprovalReplyInconsistent):
		writeError(responseWriter, http.StatusConflict, codeInvalidTransition,
			"reply status is inconsistent with approval status", nil)
	case errors.Is(err, execution.ErrInvalidApprovalInput):
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			err.Error(), nil)
	case errors.Is(err, execution.ErrProjectNotActive):
		writeError(responseWriter, http.StatusConflict, codeProjectStatusConflict,
			"project is not active", nil)
	case errors.Is(err, execution.ErrInvalidReport):
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			"worker report is invalid", nil)
	case errors.Is(err, execution.ErrIdempotencyConflict):
		writeError(responseWriter, http.StatusConflict, codeIdempotencyConflict,
			"client_event_id conflicts with an existing record", nil)
	case errors.Is(err, worker.ErrUnauthorized):
		writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized,
			"worker authentication required", nil)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeError(responseWriter, http.StatusServiceUnavailable, codeRequestCancelled,
			"request was cancelled", nil)
	default:
		server.logger.Error("worker execution request failed",
			"method", request.Method, "path", request.URL.Path, "error", err)
		writeError(responseWriter, http.StatusInternalServerError, codeInternalError,
			"internal server error", nil)
	}
}
