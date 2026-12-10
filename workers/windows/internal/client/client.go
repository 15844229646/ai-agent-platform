package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxResponseBytes = 1 << 20

// Options 是 Client 构造参数。
type Options struct {
	BaseURL    string
	Token      string
	Timeout    time.Duration
	HTTPClient *http.Client
	UserAgent  string
}

// Client 是 Worker 侧的 Hub HTTP 客户端。
type Client struct {
	baseURL   *url.URL
	token     string
	http      *http.Client
	userAgent string
}

// New 创建 Client；不发起网络请求。
func New(options Options) (*Client, error) {
	parsed, err := url.Parse(strings.TrimSpace(options.BaseURL))
	if err != nil {
		return nil, fmt.Errorf("parse hub url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("hub url scheme must be http or https")
	}
	if parsed.Host == "" {
		return nil, errors.New("hub url must include a host")
	}
	if parsed.User != nil {
		return nil, errors.New("hub url must not contain user information")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("hub url must not contain query or fragment")
	}
	if parsed.User != nil {
		return nil, errors.New("hub url must not contain user information")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("hub url must not contain query or fragment")
	}
	if parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
		return nil, errors.New("insecure http is only allowed for loopback hub")
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""

	timeout := options.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	httpClient := options.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: timeout,
			// 禁止跨主机重定向，避免 Authorization 头被带到其他地址。
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	userAgent := options.UserAgent
	if userAgent == "" {
		userAgent = "ai-agent-platform-worker"
	}
	return &Client{
		baseURL:   parsed,
		token:     strings.TrimSpace(options.Token),
		http:      httpClient,
		userAgent: userAgent,
	}, nil
}

// Pair 使用一次性配对码换取 Worker 身份与 Token。
func (client *Client) Pair(ctx context.Context, pairingCode string) (*PairResult, error) {
	requestBody := map[string]string{"pairing_code": strings.TrimSpace(pairingCode)}
	var payload struct {
		Worker struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Platform     string `json:"platform"`
			Hostname     string `json:"hostname"`
			Status       string `json:"status"`
			TokenVersion int    `json:"token_version"`
		} `json:"worker"`
		Token string `json:"token"`
	}
	if err := client.do(ctx, "pair", http.MethodPost, "/api/v1/workers/pair",
		requestBody, "", &payload); err != nil {
		return nil, redactSecrets(err, pairingCode)
	}
	if payload.Token == "" || payload.Worker.ID == "" {
		return nil, errors.New("hub pair response is incomplete")
	}
	return &PairResult{
		Worker: Worker{
			ID:           payload.Worker.ID,
			Name:         payload.Worker.Name,
			Platform:     payload.Worker.Platform,
			Hostname:     payload.Worker.Hostname,
			Status:       payload.Worker.Status,
			TokenVersion: payload.Worker.TokenVersion,
		},
		Token: payload.Token,
	}, nil
}

// Heartbeat 上报版本信息；该接口不续租 Execution。
func (client *Client) Heartbeat(
	ctx context.Context, version, runtimeName, runtimeVersion string,
) (*HeartbeatResult, error) {
	var payload struct {
		Status     string `json:"status"`
		ServerTime string `json:"server_time"`
		WorkerID   string `json:"worker_id"`
	}
	if err := client.doAuthenticated(ctx, "heartbeat", http.MethodPost,
		"/api/v1/worker/heartbeat", map[string]string{
			"version":         version,
			"runtime":         runtimeName,
			"runtime_version": runtimeVersion,
		}, "", &payload); err != nil {
		return nil, err
	}
	serverTime, err := parseHubTime(payload.ServerTime)
	if err != nil {
		return nil, fmt.Errorf("parse heartbeat server_time: %w", err)
	}
	return &HeartbeatResult{
		Status:     payload.Status,
		ServerTime: serverTime,
		WorkerID:   payload.WorkerID,
	}, nil
}

// Claim 尝试领取一个任务；无任务时返回 Empty=true。
//
// 该方法不自动重试：超时或传输中断可能意味着 Hub 已经分配了 Execution。
func (client *Client) Claim(
	ctx context.Context, supportedModels []string,
) (*ClaimResult, error) {
	requestBody := map[string][]string{}
	if len(supportedModels) > 0 {
		requestBody["supported_models"] = supportedModels
	}
	var payload struct {
		Claim *struct {
			TaskID         string `json:"task_id"`
			ExecutionID    string `json:"execution_id"`
			ClaimToken     string `json:"claim_token"`
			AttemptNo      int    `json:"attempt_no"`
			LeaseExpiresAt string `json:"lease_expires_at"`
			Task           struct {
				Title        string `json:"title"`
				Description  string `json:"description"`
				Model        string `json:"model"`
				ApprovalMode string `json:"approval_mode"`
				ReviewNote   string `json:"review_note"`
			} `json:"task"`
			Project struct {
				ID            string `json:"id"`
				Name          string `json:"name"`
				RootPath      string `json:"root_path"`
				TestCommand   string `json:"test_command"`
				DefaultBranch string `json:"default_branch"`
			} `json:"project"`
		} `json:"claim"`
		PollAfterSeconds int `json:"poll_after_seconds"`
	}
	if err := client.doAuthenticated(ctx, "claim", http.MethodPost,
		"/api/v1/worker/tasks/claim", requestBody, "", &payload); err != nil {
		if errors.Is(err, ErrTimeout) || errors.Is(err, ErrNetwork) {
			return nil, fmt.Errorf("%w: %w", ErrClaimOutcomeUnknown, err)
		}
		return nil, err
	}
	if payload.Claim == nil {
		return &ClaimResult{
			Empty:            true,
			PollAfterSeconds: payload.PollAfterSeconds,
		}, nil
	}
	leaseExpiresAt, err := parseHubTime(payload.Claim.LeaseExpiresAt)
	if err != nil {
		return nil, fmt.Errorf("parse claim lease_expires_at: %w", err)
	}
	result := &ClaimResult{
		TaskID:         payload.Claim.TaskID,
		ExecutionID:    payload.Claim.ExecutionID,
		ClaimToken:     payload.Claim.ClaimToken,
		AttemptNo:      payload.Claim.AttemptNo,
		LeaseExpiresAt: leaseExpiresAt,
		Task: TaskInfo{
			Title:        payload.Claim.Task.Title,
			Description:  payload.Claim.Task.Description,
			Model:        payload.Claim.Task.Model,
			ApprovalMode: payload.Claim.Task.ApprovalMode,
			ReviewNote:   payload.Claim.Task.ReviewNote,
		},
		Project: ProjectInfo{
			ID:            payload.Claim.Project.ID,
			Name:          payload.Claim.Project.Name,
			RootPath:      payload.Claim.Project.RootPath,
			TestCommand:   payload.Claim.Project.TestCommand,
			DefaultBranch: payload.Claim.Project.DefaultBranch,
		},
	}
	if result.ClaimToken == "" || result.ExecutionID == "" || result.TaskID == "" {
		return nil, errors.New("hub claim response is incomplete")
	}
	return result, nil
}

// Start 把 Execution 标记为 running。
func (client *Client) Start(ctx context.Context, executionID, claimToken string) (*ExecutionStatus, error) {
	return client.executionAction(ctx, "start", executionID, claimToken, nil)
}

// Renew 续租 Execution，返回新的租约到期时间。
func (client *Client) Renew(
	ctx context.Context, executionID, claimToken string,
) (time.Time, error) {
	var payload struct {
		ExecutionID    string `json:"execution_id"`
		LeaseExpiresAt string `json:"lease_expires_at"`
	}
	if err := client.doAuthenticated(ctx, "renew", http.MethodPost,
		executionPath(executionID, "renew"), nil, claimToken, &payload); err != nil {
		return time.Time{}, redactSecrets(err, claimToken, client.token)
	}
	expiresAt, err := parseHubTime(payload.LeaseExpiresAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse renew lease_expires_at: %w", err)
	}
	return expiresAt, nil
}

// Complete 正常结束 Execution（任务进入 review）。
func (client *Client) Complete(
	ctx context.Context, executionID, claimToken, resultSummary string,
) (*ExecutionStatus, error) {
	return client.executionAction(ctx, "complete", executionID, claimToken,
		map[string]string{"result_summary": resultSummary})
}

// Fail 让 Execution 失败。
func (client *Client) Fail(
	ctx context.Context, executionID, claimToken, errorCode, errorMessage string,
) (*ExecutionStatus, error) {
	return client.executionAction(ctx, "fail", executionID, claimToken, map[string]string{
		"error_code":    errorCode,
		"error_message": errorMessage,
	})
}

// Release 主动释放 Execution。
func (client *Client) Release(
	ctx context.Context, executionID, claimToken, reason string,
) (*ExecutionStatus, error) {
	return client.executionAction(ctx, "release", executionID, claimToken,
		map[string]string{"reason": reason})
}

// CheckHealth 检查 Hub 进程可达性（不校验 Token）。
func (client *Client) CheckHealth(ctx context.Context) error {
	var ignored map[string]any
	return client.do(ctx, "health", http.MethodGet, "/healthz", nil, "", &ignored)
}

func (client *Client) executionAction(
	ctx context.Context, action, executionID, claimToken string, requestBody any,
) (*ExecutionStatus, error) {
	var payload struct {
		Status      string `json:"status"`
		ExecutionID string `json:"execution_id"`
	}
	if err := client.doAuthenticated(ctx, action, http.MethodPost,
		executionPath(executionID, action), requestBody, claimToken, &payload); err != nil {
		return nil, redactSecrets(err, claimToken, client.token)
	}
	return &ExecutionStatus{Status: payload.Status, ExecutionID: payload.ExecutionID}, nil
}

func executionPath(executionID, action string) string {
	return "/api/v1/worker/executions/" + url.PathEscape(executionID) + "/" + action
}

func (client *Client) doAuthenticated(
	ctx context.Context, operation, method, path string, requestBody any,
	claimToken string, destination any,
) error {
	if client.token == "" {
		return fmt.Errorf("%w: worker token is not configured", ErrUnauthorized)
	}
	return client.do(ctx, operation, method, path, requestBody, claimToken, destination)
}

func (client *Client) do(
	ctx context.Context, operation, method, path string, requestBody any,
	claimToken string, destination any,
) error {
	requestURL, err := url.JoinPath(client.baseURL.String(), path)
	if err != nil {
		return fmt.Errorf("build %s url: %w", operation, err)
	}

	var bodyReader io.Reader
	contentType := ""
	if requestBody != nil {
		encoded, err := json.Marshal(requestBody)
		if err != nil {
			return fmt.Errorf("encode %s request: %w", operation, err)
		}
		bodyReader = bytes.NewReader(encoded)
		contentType = "application/json"
	}
	request, err := client.newRequest(ctx, operation, method, requestURL,
		bodyReader, contentType, claimToken)
	if err != nil {
		return err
	}
	return client.executeRequest(operation, request, destination)
}

// newRequest 构造带认证头的请求；所有传输都会经过这里。
func (client *Client) newRequest(
	ctx context.Context, operation, method, requestURL string, body io.Reader,
	contentType, claimToken string,
) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, requestURL, body)
	if err != nil {
		return nil, fmt.Errorf("create %s request: %w", operation, err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", client.userAgent)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if client.token != "" {
		request.Header.Set("Authorization", "Bearer "+client.token)
	}
	if claimToken != "" {
		request.Header.Set("X-Execution-Claim-Token", claimToken)
	}
	return request, nil
}

// executeRequest 发送请求并映射响应；401/403/404/409/5xx 的分类由 APIError 完成。
func (client *Client) executeRequest(operation string, request *http.Request, destination any) error {
	claimToken := request.Header.Get("X-Execution-Claim-Token")
	response, err := client.http.Do(request)
	if err != nil {
		return redactSecrets(classifyTransportError(operation, err), client.token, claimToken)
	}
	defer response.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if readErr != nil {
		return redactSecrets(fmt.Errorf("%w: read %s response: %v",
			ErrNetwork, operation, readErr), client.token, claimToken)
	}

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		apiError := &APIError{
			Operation:  operation,
			StatusCode: response.StatusCode,
			Code:       fmt.Sprintf("http_%d", response.StatusCode),
			RequestID:  response.Header.Get("X-Request-Id"),
		}
		var payload struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
				Details struct {
					Reason string `json:"reason"`
				} `json:"details"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &payload) == nil && payload.Error.Code != "" {
			apiError.Code = payload.Error.Code
			apiError.Message = sanitizeText(payload.Error.Message, client.token, claimToken)
			apiError.Reason = payload.Error.Details.Reason
		}
		return redactSecrets(apiError, client.token, claimToken)
	}

	if destination != nil && len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, destination); err != nil {
			return fmt.Errorf("%w: decode %s response: %v", ErrNetwork, operation, err)
		}
	}
	return nil
}

func classifyTransportError(operation string, err error) error {
	var netError net.Error
	if errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &netError) && netError.Timeout()) {
		return fmt.Errorf("%w: %s: %v", ErrTimeout, operation, err)
	}
	return fmt.Errorf("%w: %s: %v", ErrNetwork, operation, err)
}

func parseHubTime(value string) (time.Time, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Time{}, errors.New("empty timestamp")
	}
	if parsed, err := time.Parse("2006-01-02T15:04:05.000Z07:00", trimmed); err == nil {
		return parsed, nil
	}
	return time.Parse(time.RFC3339Nano, trimmed)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	address := net.ParseIP(host)
	return address != nil && address.IsLoopback()
}
