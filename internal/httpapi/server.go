// Package httpapi 是 Hub 的 HTTP 层。
//
// 职责：路由注册、参数解析、调用领域方法、把错误映射成统一响应。
// 禁止在此包写 SQL 或状态机逻辑（见 AGENTS.md 第 3 节）。
package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/event"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/project"
	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/internal/worker"
)

// ServerInfo 描述 /system/info 与 /healthz 返回的运行信息。
type ServerInfo struct {
	Version      string
	StartTime    time.Time
	DatabasePath string
	ListenAddr   string
	MigrationVer int64
	AllowedRoots []string
	EventBus     *event.Bus
}

// Server 聚合 handler 所需的依赖。
type Server struct {
	db          *sql.DB
	bus         *event.Bus
	logger      *slog.Logger
	info        ServerInfo
	pathChecker *security.PathChecker
	hostGuard   *security.HostGuard
	// projects 为 nil 表示没有配置 allowed_roots，项目接口返回 503。
	projects *project.Service
	// tasks 为 nil 表示任务服务未装配，任务接口返回 503。
	tasks *execution.Service
	// workers 为 nil 表示 Worker 服务未装配，Worker 接口返回 503。
	workers *worker.Service
}

// New 创建 HTTP handler。pathChecker 为 nil 表示尚未配置授权目录（第一阶段允许）。
// projectService / taskService / workerService 为 nil 时对应接口不可用（返回 503），
// 不会静默放行。
func New(
	db *sql.DB,
	bus *event.Bus,
	logger *slog.Logger,
	info ServerInfo,
	pathChecker *security.PathChecker,
	hostGuard *security.HostGuard,
	projectService *project.Service,
	taskService *execution.Service,
	workerService *worker.Service,
) http.Handler {
	server := &Server{
		db:          db,
		bus:         bus,
		logger:      logger,
		info:        info,
		pathChecker: pathChecker,
		hostGuard:   hostGuard,
		projects:    projectService,
		tasks:       taskService,
		workers:     workerService,
	}

	router := chi.NewRouter()
	router.Use(middleware.RequestID)
	router.Use(middleware.RealIP)
	router.Use(middleware.Recoverer)
	router.Use(server.hostAndOriginGuard)
	router.Use(server.requestLogger)
	router.Use(server.corsForLocalConsole)

	router.Get("/healthz", server.handleHealth)
	router.Get("/readyz", server.handleReady)

	router.Route("/api/v1", func(router chi.Router) {
		router.Get("/system/info", server.handleSystemInfo)
		router.Get("/ws", server.handleWebSocket)

		// 项目管理已实现（第二阶段）；其余路由仍是 501 占位。
		server.registerProjectRoutes(router)
		server.registerWorkerRoutes(router)
		router.Route("/tasks", func(router chi.Router) {
			router.HandleFunc("/*", notImplemented("task management"))
		})
		router.Route("/agents", func(router chi.Router) {
			router.HandleFunc("/*", notImplemented("agent management"))
		})
		router.Route("/worker", func(router chi.Router) {
			router.With(server.workerAuth).Post("/heartbeat", server.handleWorkerHeartbeat)
			router.With(server.workerAuth).Post("/tasks/claim", server.handleWorkerClaimTask)
			router.With(server.workerAuth).Post("/executions/{executionID}/start",
				server.handleWorkerStartExecution)
			router.With(server.workerAuth).Post("/executions/{executionID}/renew",
				server.handleWorkerRenewExecution)
			router.With(server.workerAuth).Post("/executions/{executionID}/complete",
				server.handleWorkerCompleteExecution)
			router.With(server.workerAuth).Post("/executions/{executionID}/fail",
				server.handleWorkerFailExecution)
			router.With(server.workerAuth).Post("/executions/{executionID}/release",
				server.handleWorkerReleaseExecution)
			router.With(server.workerAuth).Post("/executions/{executionID}/logs",
				server.handleWorkerAppendLogs)
			router.With(server.workerAuth).Post("/executions/{executionID}/steps",
				server.handleWorkerUpsertStep)
			router.With(server.workerAuth).Post("/executions/{executionID}/commands",
				server.handleWorkerReportCommand)
			router.With(server.workerAuth).Post("/executions/{executionID}/artifacts",
				server.handleWorkerUploadArtifact)
			router.With(server.workerAuth).Post("/executions/{executionID}/approvals",
				server.handleWorkerCreateApproval)
			router.With(server.workerAuth).Get("/executions/{executionID}/approvals/{approvalID}/wait",
				server.handleWorkerWaitApproval)
			router.With(server.workerAuth).Post("/executions/{executionID}/approvals/{approvalID}/reply-confirm",
				server.handleWorkerReplyConfirm)
			router.HandleFunc("/*", notImplemented("worker endpoints"))
		})
		router.Route("/dashboard", func(router chi.Router) {
			router.HandleFunc("/*", notImplemented("dashboard summary"))
		})
		router.Route("/settings", func(router chi.Router) {
			router.HandleFunc("/*", notImplemented("settings"))
		})
	})

	return router
}

// requestLogger 记录每个请求的耗时，级别 debug 避免刷屏（第一阶段日志只用于排查）。
func (server *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		startTime := time.Now()
		wrappedWriter := middleware.NewWrapResponseWriter(responseWriter, request.ProtoMajor)
		next.ServeHTTP(wrappedWriter, request)
		server.logger.Debug("http request",
			"method", request.Method,
			"path", request.URL.Path,
			"status", wrappedWriter.Status(),
			"bytes", wrappedWriter.BytesWritten(),
			"duration_ms", time.Since(startTime).Milliseconds(),
		)
	})
}

// hostAndOriginGuard 校验 Host 与 Origin。
// 这是 DNS rebinding 与跨站写请求的第一道防线，必须早于任何路由处理。
func (server *Server) hostAndOriginGuard(next http.Handler) http.Handler {
	if server.hostGuard == nil {
		// 未配置守卫时不应放行：安全组件缺失属于配置错误，直接拒绝。
		return http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
			server.logger.Error("host guard is not configured",
				"path", request.URL.Path, "host", request.Host)
			writeError(responseWriter, http.StatusInternalServerError, "internal_error",
				"request guard is not configured", nil)
		})
	}

	return http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		if err := server.hostGuard.Check(request); err != nil {
			// 不提示正确的主机名，避免给探测脚本额外信息。
			server.logger.Warn("request rejected by host/origin guard",
				"path", request.URL.Path,
				"host", request.Host,
				"origin", request.Header.Get("Origin"),
				"error", err,
			)
			responseWriter.Header().Set("Content-Type", "application/json; charset=utf-8")
			writeError(responseWriter, http.StatusForbidden, "origin_forbidden",
				"request host or origin is not allowed", nil)
			return
		}
		next.ServeHTTP(responseWriter, request)
	})
}

// corsForLocalConsole 只回显白名单来源，不使用通配符。
//
// 不用 "*"：即使当前没有凭据，将来一旦引入 Cookie 或 Token，
// 通配来源就会变成漏洞。
func (server *Server) corsForLocalConsole(next http.Handler) http.Handler {
	return http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		origin := request.Header.Get("Origin")
		if matched := server.hostGuard.MatchOrigin(origin); matched != "" {
			responseWriter.Header().Set("Access-Control-Allow-Origin", matched)
			responseWriter.Header().Set("Vary", "Origin")
			responseWriter.Header().Set("Access-Control-Allow-Methods", "GET,POST,PATCH,PUT,DELETE,OPTIONS")
			responseWriter.Header().Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
			// 不设置 Access-Control-Allow-Credentials：V0.1 不使用 Cookie。
		}
		if request.Method == http.MethodOptions {
			responseWriter.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(responseWriter, request)
	})
}

// notImplemented 统一返回 501，明确告诉调用方「接口还没做」，而不是伪造成功。
func notImplemented(feature string) http.HandlerFunc {
	return func(responseWriter http.ResponseWriter, request *http.Request) {
		writeError(responseWriter, http.StatusNotImplemented, "not_implemented",
			feature+" is not implemented yet",
			map[string]any{"path": request.URL.Path})
	}
}

type healthResponse struct {
	Status        string `json:"status"`
	Version       string `json:"version"`
	UptimeSeconds int64  `json:"uptime_seconds"`
}

func (server *Server) handleHealth(responseWriter http.ResponseWriter, request *http.Request) {
	writeJSON(responseWriter, http.StatusOK, healthResponse{
		Status:        "ok",
		Version:       server.info.Version,
		UptimeSeconds: int64(time.Since(server.info.StartTime).Seconds()),
	})
}

func (server *Server) handleReady(responseWriter http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), 3*time.Second)
	defer cancel()

	if err := server.db.PingContext(ctx); err != nil {
		server.logger.Error("readiness check failed", "error", err)
		writeError(responseWriter, http.StatusServiceUnavailable, "database_unavailable",
			"database ping failed", nil)
		return
	}
	if err := database.CheckWritable(server.db); err != nil {
		server.logger.Error("readiness write probe failed", "error", err)
		writeError(responseWriter, http.StatusServiceUnavailable, "database_not_writable",
			"database write probe failed", nil)
		return
	}
	writeJSON(responseWriter, http.StatusOK, map[string]any{
		"status":            "ready",
		"migration_version": server.info.MigrationVer,
	})
}

func (server *Server) handleSystemInfo(responseWriter http.ResponseWriter, request *http.Request) {
	allowedRoots := server.info.AllowedRoots
	if allowedRoots == nil {
		allowedRoots = []string{}
	}
	allowedOrigins := []string{}
	if server.hostGuard != nil {
		allowedOrigins = server.hostGuard.AllowedOrigins()
	}
	writeJSON(responseWriter, http.StatusOK, map[string]any{
		"version":            server.info.Version,
		"start_time":         server.info.StartTime.UTC().Format(securityTimeLayout),
		"listen_addr":        server.info.ListenAddr,
		"database_path":      server.info.DatabasePath,
		"migration_version":  server.info.MigrationVer,
		"allowed_roots":      allowedRoots,
		"allowed_origins":    allowedOrigins,
		"path_checker_ready": server.pathChecker != nil,
		"event_subscribers":  server.info.EventBus.SubscriberCount(),
		"event_dropped":      server.info.EventBus.DroppedCount(),
		"opencode": map[string]any{
			// 第一阶段未实现探测：明确返回 false，不编造版本号。
			"available":  false,
			"checked_at": nil,
			"note":       "opencode probe is implemented in phase 2",
		},
	})
}

// handleWebSocket 在第二阶段实现。当前返回 501 明确指出未接入。
func (server *Server) handleWebSocket(responseWriter http.ResponseWriter, request *http.Request) {
	writeError(responseWriter, http.StatusNotImplemented, "not_implemented",
		"websocket streaming is implemented in phase 2",
		map[string]any{"planned": "GET /api/v1/ws"})
}

// securityTimeLayout 是全局唯一的时间格式：UTC + RFC3339 固定三位毫秒。
// 不要用 time.RFC3339Nano：它裁掉末尾 0，破坏字符串比较（updated_since 依赖它）。
const securityTimeLayout = "2006-01-02T15:04:05.000Z07:00"

// writeJSON 统一成功响应写法。
func writeJSON(responseWriter http.ResponseWriter, status int, payload any) {
	responseWriter.Header().Set("Content-Type", "application/json; charset=utf-8")
	responseWriter.WriteHeader(status)
	if payload == nil {
		return
	}
	if err := json.NewEncoder(responseWriter).Encode(payload); err != nil {
		// 响应已开始写出，只能记录，无法改状态码。
		_ = err
	}
}

// errorBody 是统一错误结构（docs/api-design.md 1.2）。
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func writeError(responseWriter http.ResponseWriter, status int, code, message string, details map[string]any) {
	writeJSON(responseWriter, status, errorBody{Error: errorDetail{
		Code:    code,
		Message: message,
		Details: details,
	}})
}
