package client

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Worker 是 Hub 返回的 Worker 身份元数据。
type Worker struct {
	ID           string
	Name         string
	Platform     string
	Hostname     string
	Status       string
	TokenVersion int
}

// PairResult 是配对成功结果；Token 只在此结构体中返回一次。
type PairResult struct {
	Worker Worker
	Token  string
}

// HeartbeatResult 是心跳响应。
type HeartbeatResult struct {
	Status     string
	ServerTime time.Time
	WorkerID   string
}

// TaskInfo 是 Claim 响应中的任务执行参数。
type TaskInfo struct {
	Title        string
	Description  string
	Model        string
	ApprovalMode string
	ReviewNote   string
}

// ProjectInfo 是 Claim 响应中的项目执行参数。
type ProjectInfo struct {
	ID            string
	Name          string
	RootPath      string
	TestCommand   string
	DefaultBranch string
}

// ClaimResult 是 Claim 结果；Empty 表示当前无任务。
type ClaimResult struct {
	Empty            bool
	PollAfterSeconds int
	TaskID           string
	ExecutionID      string
	ClaimToken       string
	AttemptNo        int
	LeaseExpiresAt   time.Time
	Task             TaskInfo
	Project          ProjectInfo
}

// ExecutionStatus 是 start/complete/fail/release 的 Hub 响应。
type ExecutionStatus struct {
	Status      string
	ExecutionID string
}

// String 避免 %+v 意外打印 Token。
func (result PairResult) String() string {
	return fmt.Sprintf("PairResult{WorkerID:%s Name:%s Token:***}", result.Worker.ID, result.Worker.Name)
}

// String 避免 %+v 意外打印 Claim Token。
func (result ClaimResult) String() string {
	return fmt.Sprintf("ClaimResult{TaskID:%s ExecutionID:%s ClaimToken:*** Empty:%t}",
		result.TaskID, result.ExecutionID, result.Empty)
}

// APIError 是 Hub 返回的结构化错误。Error() 不包含 Token 或请求头。
type APIError struct {
	Operation  string
	StatusCode int
	Code       string
	Message    string
	// Reason 是 error.details.reason，用于区分同一状态码下的不同原因（例如产物冲突）。
	Reason    string
	RequestID string
}

func (apiError *APIError) Error() string {
	if apiError.Message != "" {
		return fmt.Sprintf("hub %s failed: http %d (%s): %s", apiError.Operation,
			apiError.StatusCode, apiError.Code, apiError.Message)
	}
	if apiError.Code != "" {
		return fmt.Sprintf("hub %s failed: http %d (%s)", apiError.Operation,
			apiError.StatusCode, apiError.Code)
	}
	return fmt.Sprintf("hub %s failed: http %d", apiError.Operation, apiError.StatusCode)
}

// Is 把 HTTP 状态映射到稳定的错误分类。
func (apiError *APIError) Is(target error) bool {
	switch target {
	case ErrUnauthorized, ErrForbidden:
		return apiError.StatusCode == http.StatusUnauthorized ||
			apiError.StatusCode == http.StatusForbidden
	case ErrNotFound:
		return apiError.StatusCode == http.StatusNotFound
	case ErrConflict:
		return apiError.StatusCode == http.StatusConflict
	case ErrRequest:
		switch apiError.StatusCode {
		case http.StatusBadRequest, http.StatusGone, http.StatusRequestEntityTooLarge,
			http.StatusUnprocessableEntity:
			return true
		}
		return false
	case ErrServer:
		return apiError.StatusCode >= 500
	}
	return false
}

var (
	// ErrUnauthorized 表示 Token 缺失/无效/被禁用/已撤销。
	ErrUnauthorized = errors.New("worker is not authorized")
	// ErrForbidden 保留给未来的权限错误。
	ErrForbidden = errors.New("worker request is forbidden")
	// ErrNotFound 表示资源不存在或不属于当前 Worker。
	ErrNotFound = errors.New("hub resource not found")
	// ErrConflict 表示状态冲突（含租约、Execution 终态等）。
	ErrConflict = errors.New("hub state conflict")
	// ErrRequest 表示请求内容不合法。
	ErrRequest = errors.New("hub request is invalid")
	// ErrServer 表示 Hub 内部错误。
	ErrServer = errors.New("hub server error")
	// ErrTimeout 表示请求超时。
	ErrTimeout = errors.New("hub request timed out")
	// ErrNetwork 表示连接失败或传输中断。
	ErrNetwork = errors.New("hub network error")
	// ErrClaimOutcomeUnknown 表示 Claim 请求可能已被 Hub 处理。
	ErrClaimOutcomeUnknown = errors.New("claim outcome is unknown; do not blindly retry")
	// ErrHeartbeatRunning 表示 Heartbeat 循环已启动。
	ErrHeartbeatRunning = errors.New("heartbeat loop is already running")
)

// IsCode 判断 Hub 错误码是否等于 code。
func IsCode(err error, code string) bool {
	var apiError *APIError
	return errors.As(err, &apiError) && apiError.Code == code
}

// HasReason 判断 Hub 是否返回了指定的 details.reason。
func HasReason(err error, reason string) bool {
	var apiError *APIError
	return errors.As(err, &apiError) && apiError.Reason == reason
}

// IsLeaseLost 判断错误是否表示当前 Execution 已不再属于本 Worker。
func IsLeaseLost(err error) bool {
	return IsCode(err, "execution_ended") ||
		IsCode(err, "lease_expired") ||
		IsCode(err, "not_lease_holder") ||
		IsCode(err, "execution_not_found")
}

// IsCancelRequested 判断 Hub 是否已请求取消当前任务。
func IsCancelRequested(err error) bool { return IsCode(err, "cancel_requested") }

// redactedError 在保留错误分类的同时替换敏感子串。
type redactedError struct {
	err     error
	secrets []string
}

func (redacted *redactedError) Error() string {
	message := redacted.err.Error()
	for _, secret := range redacted.secrets {
		if secret == "" {
			continue
		}
		message = strings.ReplaceAll(message, secret, "***")
	}
	return message
}

func (redacted *redactedError) Unwrap() error { return redacted.err }

func sanitizeText(input string, secrets ...string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		input = strings.ReplaceAll(input, secret, "***")
	}
	return input
}

func redactSecrets(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	return &redactedError{err: err, secrets: secrets}
}
