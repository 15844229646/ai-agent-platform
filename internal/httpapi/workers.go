package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/internal/worker"
)

// Worker 接口错误码。
const (
	codeUnauthorized      = "unauthorized"
	codeWorkerNotFound    = "worker_not_found"
	codeWorkerNameTaken   = "worker_name_taken"
	codeWorkerRevoked     = "worker_revoked"
	codeInvalidPairing    = "invalid_pairing_code"
	codePairingExpired    = "pairing_expired"
	codePairingConsumed   = "pairing_consumed"
	codeWorkerUnavailable = "service_unavailable"
)

// workerResponse 是 Worker 的公开字段。
//
// 不返回 token_hash、配对凭证、machine_id 或任何认证材料。
type workerResponse struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Platform     string  `json:"platform"`
	Hostname     string  `json:"hostname"`
	Status       string  `json:"status"`
	TokenVersion int     `json:"token_version"`
	LastSeenAt   *string `json:"last_seen_at"`
	RevokedAt    *string `json:"revoked_at"`
	CreatedAt    string  `json:"created_at"`
	UpdatedAt    string  `json:"updated_at"`
}

func newWorkerResponse(record worker.Record) workerResponse {
	return workerResponse{
		ID:           record.ID,
		Name:         record.Name,
		Platform:     record.Platform,
		Hostname:     record.Hostname,
		Status:       string(record.Status()),
		TokenVersion: record.TokenVersion,
		LastSeenAt:   formatNullableTime(record.LastSeen),
		RevokedAt:    formatNullableTime(record.RevokedAt),
		CreatedAt:    domain.FormatTime(record.CreatedAt),
		UpdatedAt:    domain.FormatTime(record.UpdatedAt),
	}
}

type workerListResponse struct {
	Items  []workerResponse `json:"items"`
	Total  int              `json:"total"`
	Limit  int              `json:"limit"`
	Offset int              `json:"offset"`
}

type createPairingRequest struct {
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Hostname string `json:"hostname"`
}

type createPairingResponse struct {
	PairingID   string `json:"pairing_id"`
	PairingCode string `json:"pairing_code"`
	ExpiresAt   string `json:"expires_at"`
}

type pairWorkerRequest struct {
	PairingCode string `json:"pairing_code"`
}

type pairWorkerResponse struct {
	Worker workerResponse `json:"worker"`
	Token  string         `json:"token"`
}

type rotateTokenResponse struct {
	Worker workerResponse `json:"worker"`
	Token  string         `json:"token"`
}

type workerHeartbeatRequest struct {
	Version        string `json:"version"`
	Runtime        string `json:"runtime"`
	RuntimeVersion string `json:"runtime_version"`
}

type workerHeartbeatResponse struct {
	Status     string `json:"status"`
	ServerTime string `json:"server_time"`
	WorkerID   string `json:"worker_id"`
}

// 认证身份在 context 中的键。
type workerContextKey struct{}

func workerFromContext(ctx context.Context) (*worker.AuthenticatedWorker, bool) {
	authenticated, ok := ctx.Value(workerContextKey{}).(*worker.AuthenticatedWorker)
	return authenticated, ok
}

// registerWorkerRoutes 注册 Worker 管理与配对路由（本地管理面）。
func (server *Server) registerWorkerRoutes(router chi.Router) {
	router.Route("/workers", func(router chi.Router) {
		router.Get("/", server.handleListWorkers)
		router.Post("/pairing", server.handleCreatePairing)
		router.Post("/pair", server.handlePairWorker)
		router.Get("/{workerID}", server.handleGetWorker)
		router.Post("/{workerID}/disable", server.handleDisableWorker)
		router.Post("/{workerID}/enable", server.handleEnableWorker)
		router.Post("/{workerID}/revoke", server.handleRevokeWorker)
		router.Post("/{workerID}/rotate-token", server.handleRotateWorkerToken)
	})
}

// workerAuth 是 Worker 专用 Bearer 认证中间件。
//
// 身份只来自数据库按 Token 哈希查出的行；请求体或自定义 Header 无法伪造。
// 401 统一文案，不区分 Token 不存在、错误、disabled 或 revoked。
func (server *Server) workerAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		if server.workers == nil {
			writeError(responseWriter, http.StatusServiceUnavailable, codeWorkerUnavailable,
				"worker service is unavailable", nil)
			return
		}

		token, err := security.ExtractBearerToken(request.Header.Get("Authorization"))
		if err != nil {
			writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized,
				"worker authentication required", nil)
			return
		}

		authenticated, err := server.workers.Authenticate(request.Context(), token)
		if err != nil {
			if errors.Is(err, worker.ErrUnauthorized) {
				writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized,
					"worker authentication required", nil)
				return
			}
			server.logger.Error("worker authentication failed",
				"path", request.URL.Path, "error", err)
			writeError(responseWriter, http.StatusInternalServerError, codeInternalError,
				"internal server error", nil)
			return
		}

		contextWithWorker := context.WithValue(
			request.Context(), workerContextKey{}, authenticated)
		next.ServeHTTP(responseWriter, request.WithContext(contextWithWorker))
	})
}

func (server *Server) requireWorkerService(responseWriter http.ResponseWriter) bool {
	if server.workers != nil {
		return true
	}
	writeError(responseWriter, http.StatusServiceUnavailable, codeWorkerUnavailable,
		"worker service is unavailable", nil)
	return false
}

// writeWorkerError 把 Worker 领域错误映射为统一错误响应。
func (server *Server) writeWorkerError(
	responseWriter http.ResponseWriter, request *http.Request, err error,
) {
	switch {
	case errors.Is(err, worker.ErrUnauthorized):
		writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized,
			"worker authentication required", nil)
	case errors.Is(err, worker.ErrWorkerNotFound):
		writeError(responseWriter, http.StatusNotFound, codeWorkerNotFound,
			"worker not found", nil)
	case errors.Is(err, worker.ErrWorkerNameTaken):
		writeError(responseWriter, http.StatusConflict, codeWorkerNameTaken,
			"worker name is already taken", nil)
	case errors.Is(err, worker.ErrWorkerRevoked):
		writeError(responseWriter, http.StatusConflict, codeWorkerRevoked,
			"worker is revoked and cannot be re-enabled or rotated", nil)
	case errors.Is(err, worker.ErrPairingInvalid):
		writeError(responseWriter, http.StatusBadRequest, codeInvalidPairing,
			"pairing code is invalid", nil)
	case errors.Is(err, worker.ErrPairingExpired):
		writeError(responseWriter, http.StatusGone, codePairingExpired,
			"pairing code has expired", nil)
	case errors.Is(err, worker.ErrPairingConsumed):
		writeError(responseWriter, http.StatusConflict, codePairingConsumed,
			"pairing code has already been used", nil)
	case errors.Is(err, worker.ErrInvalidInput):
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, err.Error(), nil)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeError(responseWriter, http.StatusServiceUnavailable, codeRequestCancelled,
			"request was cancelled", nil)
	default:
		server.logger.Error("worker request failed",
			"method", request.Method, "path", request.URL.Path, "error", err)
		writeError(responseWriter, http.StatusInternalServerError, codeInternalError,
			"internal server error", nil)
	}
}

func parseWorkerListQuery(request *http.Request) (int, int, error) {
	query := request.URL.Query()

	limit := worker.DefaultListLimit
	if rawLimit := strings.TrimSpace(query.Get("limit")); rawLimit != "" {
		parsedLimit, err := strconv.Atoi(rawLimit)
		if err != nil {
			return 0, 0, fmt.Errorf("limit must be an integer")
		}
		if parsedLimit < 1 {
			return 0, 0, fmt.Errorf("limit must be a positive integer")
		}
		limit = parsedLimit
		if limit > worker.MaxListLimit {
			limit = worker.MaxListLimit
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

func (server *Server) handleListWorkers(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireWorkerService(responseWriter) {
		return
	}
	limit, offset, err := parseWorkerListQuery(request)
	if err != nil {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest, err.Error(), nil)
		return
	}

	records, total, err := server.workers.List(request.Context(), limit, offset)
	if err != nil {
		server.writeWorkerError(responseWriter, request, err)
		return
	}
	items := make([]workerResponse, 0, len(records))
	for _, record := range records {
		items = append(items, newWorkerResponse(record))
	}
	writeJSON(responseWriter, http.StatusOK, workerListResponse{
		Items: items, Total: total, Limit: limit, Offset: offset,
	})
}

func (server *Server) handleCreatePairing(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireWorkerService(responseWriter) {
		return
	}
	var payload createPairingRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}

	pairingID, pairingCode, expiresAt, err := server.workers.CreatePairing(
		request.Context(), payload.Name, payload.Platform, payload.Hostname)
	if err != nil {
		server.writeWorkerError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusCreated, createPairingResponse{
		PairingID:   pairingID,
		PairingCode: pairingCode,
		ExpiresAt:   domain.FormatTime(expiresAt),
	})
}

func (server *Server) handlePairWorker(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireWorkerService(responseWriter) {
		return
	}
	var payload pairWorkerRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}

	record, plainToken, err := server.workers.Pair(request.Context(), payload.PairingCode)
	if err != nil {
		server.writeWorkerError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusCreated, pairWorkerResponse{
		Worker: newWorkerResponse(*record),
		Token:  plainToken,
	})
}

func (server *Server) handleGetWorker(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireWorkerService(responseWriter) {
		return
	}
	record, err := server.workers.Get(request.Context(), chi.URLParam(request, "workerID"))
	if err != nil {
		server.writeWorkerError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newWorkerResponse(*record))
}

func (server *Server) handleDisableWorker(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireWorkerService(responseWriter) {
		return
	}
	record, err := server.workers.Disable(request.Context(), chi.URLParam(request, "workerID"))
	if err != nil {
		server.writeWorkerError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newWorkerResponse(*record))
}

func (server *Server) handleEnableWorker(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireWorkerService(responseWriter) {
		return
	}
	record, err := server.workers.Enable(request.Context(), chi.URLParam(request, "workerID"))
	if err != nil {
		server.writeWorkerError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newWorkerResponse(*record))
}

func (server *Server) handleRevokeWorker(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireWorkerService(responseWriter) {
		return
	}
	record, err := server.workers.Revoke(request.Context(), chi.URLParam(request, "workerID"))
	if err != nil {
		server.writeWorkerError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, newWorkerResponse(*record))
}

func (server *Server) handleRotateWorkerToken(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireWorkerService(responseWriter) {
		return
	}
	record, plainToken, err := server.workers.RotateToken(
		request.Context(), chi.URLParam(request, "workerID"))
	if err != nil {
		server.writeWorkerError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, rotateTokenResponse{
		Worker: newWorkerResponse(*record),
		Token:  plainToken,
	})
}

// handleWorkerHeartbeat 更新 Worker 在线状态；身份只来自认证上下文。
func (server *Server) handleWorkerHeartbeat(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	authenticated, ok := workerFromContext(request.Context())
	if !ok {
		writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized,
			"worker authentication required", nil)
		return
	}

	var payload workerHeartbeatRequest
	if !decodeJSONBody(responseWriter, request, &payload) {
		return
	}

	serverTime, err := server.workers.Heartbeat(
		request.Context(), authenticated.ID,
		payload.Version, payload.Runtime, payload.RuntimeVersion)
	if err != nil {
		server.writeWorkerError(responseWriter, request, err)
		return
	}
	writeJSON(responseWriter, http.StatusOK, workerHeartbeatResponse{
		Status:     "ok",
		ServerTime: domain.FormatTime(serverTime),
		WorkerID:   authenticated.ID,
	})
}
