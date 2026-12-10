package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeJSON(t *testing.T, writer http.ResponseWriter, status int, payload any) {
	t.Helper()
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	if payload != nil {
		if err := json.NewEncoder(writer).Encode(payload); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}
}

func newClientForServer(t *testing.T, serverURL, token string, timeout time.Duration) *Client {
	t.Helper()
	client, err := New(Options{BaseURL: serverURL, Token: token, Timeout: timeout})
	if err != nil {
		t.Fatalf("New client: %v", err)
	}
	return client
}

func TestPairSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/api/v1/workers/pair" {
			t.Errorf("request = %s %s", request.Method, request.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Errorf("decode pair body: %v", err)
		}
		if body["pairing_code"] != "pair_test" {
			t.Errorf("pairing code = %q", body["pairing_code"])
		}
		writeJSON(t, writer, http.StatusCreated, map[string]any{
			"worker": map[string]any{
				"id": "worker-1", "name": "worker-test", "platform": "windows",
				"hostname": "host", "status": "active", "token_version": 1,
			},
			"token": "agent_secret-token",
		})
	}))
	defer server.Close()

	client := newClientForServer(t, server.URL, "", time.Second)
	result, err := client.Pair(context.Background(), "pair_test")
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if result.Worker.ID != "worker-1" || result.Token != "agent_secret-token" {
		t.Fatalf("pair result = %+v", result)
	}
}

func TestPairErrorDoesNotLeakPairingCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writeJSON(t, writer, http.StatusConflict, map[string]any{
			"error": map[string]any{
				"code":    "pairing_consumed",
				"message": "pairing code pair_super-secret already used",
			},
		})
	}))
	defer server.Close()

	client := newClientForServer(t, server.URL, "", time.Second)
	_, err := client.Pair(context.Background(), "pair_super-secret")
	if !errors.Is(err, ErrConflict) || !IsCode(err, "pairing_consumed") {
		t.Fatalf("Pair error = %v", err)
	}
	if strings.Contains(err.Error(), "pair_super-secret") {
		t.Errorf("error leaked pairing code: %v", err)
	}
}

func TestHeartbeatSuccessAndUnauthorized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer agent_token" {
			t.Errorf("authorization = %q", request.Header.Get("Authorization"))
		}
		if request.URL.Path != "/api/v1/worker/heartbeat" {
			t.Errorf("path = %s", request.URL.Path)
		}
		writeJSON(t, writer, http.StatusOK, map[string]any{
			"status": "ok", "server_time": "2026-12-10T01:02:03.000Z", "worker_id": "worker-1",
		})
	}))
	defer server.Close()

	client := newClientForServer(t, server.URL, "agent_token", time.Second)
	result, err := client.Heartbeat(context.Background(), "1.0", "worker", "1.0")
	if err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if result.WorkerID != "worker-1" || result.Status != "ok" {
		t.Errorf("heartbeat = %+v", result)
	}
	if result.ServerTime.UTC().Format(time.RFC3339) != "2026-12-10T01:02:03Z" {
		t.Errorf("server time = %s", result.ServerTime)
	}

	unauthorized := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writeJSON(t, writer, http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"code": "unauthorized", "message": "worker authentication required"},
		})
	}))
	defer unauthorized.Close()
	client = newClientForServer(t, unauthorized.URL, "agent_bad", time.Second)
	if _, err := client.Heartbeat(context.Background(), "1.0", "worker", "1.0"); !errors.Is(
		err, ErrUnauthorized) {
		t.Fatalf("heartbeat unauthorized = %v", err)
	}
}

func TestClaimSuccessAndEmpty(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body map[string][]string
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Errorf("decode claim body: %v", err)
		}
		if len(body["supported_models"]) != 1 || body["supported_models"][0] != "model-a" {
			t.Errorf("supported models = %+v", body)
		}
		writeJSON(t, writer, http.StatusOK, map[string]any{
			"claim": map[string]any{
				"task_id": "task-1", "execution_id": "exec-1", "claim_token": "ct_secret",
				"attempt_no": 1, "lease_expires_at": "2026-12-10T01:05:00.000Z",
				"task": map[string]any{
					"title": "task title", "description": "desc", "model": "model-a",
					"approval_mode": "pre_authorize", "review_note": "note",
				},
				"project": map[string]any{
					"id": "project-1", "name": "project", "root_path": "D:/project",
					"test_command": "go test ./...", "default_branch": "main",
				},
			},
		})
	}))
	defer server.Close()

	client := newClientForServer(t, server.URL, "agent_token", time.Second)
	result, err := client.Claim(context.Background(), []string{"model-a"})
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if result.Empty || result.TaskID != "task-1" || result.ExecutionID != "exec-1" ||
		result.ClaimToken != "ct_secret" || result.Task.Title != "task title" ||
		result.Project.RootPath != "D:/project" {
		t.Fatalf("claim = %+v", result)
	}

	empty := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writeJSON(t, writer, http.StatusOK, map[string]any{
			"claim": nil, "poll_after_seconds": 5,
		})
	}))
	defer empty.Close()
	client = newClientForServer(t, empty.URL, "agent_token", time.Second)
	result, err = client.Claim(context.Background(), nil)
	if err != nil {
		t.Fatalf("empty claim: %v", err)
	}
	if !result.Empty || result.PollAfterSeconds != 5 {
		t.Errorf("empty claim = %+v", result)
	}
}

func TestClaimTimeoutIsAmbiguousAndDoesNotRetry(t *testing.T) {
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		atomic.AddInt32(&requests, 1)
		time.Sleep(200 * time.Millisecond)
		writeJSON(t, writer, http.StatusOK, map[string]any{"claim": nil})
	}))
	defer server.Close()

	client := newClientForServer(t, server.URL, "agent_token", 40*time.Millisecond)
	_, err := client.Claim(context.Background(), nil)
	if !errors.Is(err, ErrClaimOutcomeUnknown) || !errors.Is(err, ErrTimeout) {
		t.Fatalf("claim timeout = %v", err)
	}
	if strings.Contains(err.Error(), "agent_token") {
		t.Errorf("error leaked worker token: %v", err)
	}
	if atomic.LoadInt32(&requests) != 1 {
		t.Errorf("requests = %d, want 1 (no retry)", requests)
	}
}

func TestClaimNetworkFailureIsAmbiguous(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {}))
	server.Close()
	client := newClientForServer(t, server.URL, "agent_token", time.Second)
	_, err := client.Claim(context.Background(), nil)
	if !errors.Is(err, ErrClaimOutcomeUnknown) || !errors.Is(err, ErrNetwork) {
		t.Fatalf("claim network = %v", err)
	}
}

func TestExecutionMethods(t *testing.T) {
	type requestRecord struct {
		method     string
		path       string
		claimToken string
		body       map[string]string
	}
	records := make(chan requestRecord, 8)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		record := requestRecord{
			method: request.Method, path: request.URL.Path,
			claimToken: request.Header.Get("X-Execution-Claim-Token"),
		}
		raw, _ := io.ReadAll(request.Body)
		if len(raw) > 0 {
			json.Unmarshal(raw, &record.body)
		}
		records <- record
		switch {
		case strings.HasSuffix(request.URL.Path, "/renew"):
			writeJSON(t, writer, http.StatusOK, map[string]any{
				"execution_id": "exec-1", "lease_expires_at": "2026-12-10T01:06:00.000Z",
			})
		default:
			writeJSON(t, writer, http.StatusOK, map[string]any{
				"status": "reported", "execution_id": "exec-1",
			})
		}
	}))
	defer server.Close()

	client := newClientForServer(t, server.URL, "agent_token", time.Second)
	ctx := context.Background()
	if _, err := client.Start(ctx, "exec-1", "ct_claim"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if expiresAt, err := client.Renew(ctx, "exec-1", "ct_claim"); err != nil ||
		expiresAt.UTC().Format(time.RFC3339) != "2026-12-10T01:06:00Z" {
		t.Fatalf("Renew = %v / %v", expiresAt, err)
	}
	if _, err := client.Complete(ctx, "exec-1", "ct_claim", "summary"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if _, err := client.Fail(ctx, "exec-1", "ct_claim", "code", "message"); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	if _, err := client.Release(ctx, "exec-1", "ct_claim", "reason"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	expected := []struct {
		path string
		body string
	}{
		{"/api/v1/worker/executions/exec-1/start", ""},
		{"/api/v1/worker/executions/exec-1/renew", ""},
		{"/api/v1/worker/executions/exec-1/complete", "summary"},
		{"/api/v1/worker/executions/exec-1/fail", "code"},
		{"/api/v1/worker/executions/exec-1/release", "reason"},
	}
	for index, want := range expected {
		record := <-records
		if record.method != http.MethodPost || record.path != want.path {
			t.Errorf("record %d = %s %s", index, record.method, record.path)
		}
		if record.claimToken != "ct_claim" {
			t.Errorf("record %d claim token = %q", index, record.claimToken)
		}
		if want.body != "" {
			found := false
			for _, value := range record.body {
				if value == want.body {
					found = true
				}
			}
			if !found {
				t.Errorf("record %d body = %+v", index, record.body)
			}
		}
	}
}

func TestExecutionErrorClassification(t *testing.T) {
	cases := []struct {
		code   string
		status int
		check  func(error) bool
	}{
		{"execution_ended", http.StatusConflict, IsLeaseLost},
		{"lease_expired", http.StatusConflict, IsLeaseLost},
		{"not_lease_holder", http.StatusConflict, IsLeaseLost},
		{"cancel_requested", http.StatusConflict, IsCancelRequested},
	}
	for _, testCase := range cases {
		t.Run(testCase.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writeJSON(t, writer, testCase.status, map[string]any{
					"error": map[string]any{"code": testCase.code, "message": "state error"},
				})
			}))
			defer server.Close()
			client := newClientForServer(t, server.URL, "agent_token", time.Second)
			_, err := client.Renew(context.Background(), "exec-1", "ct")
			if !testCase.check(err) {
				t.Errorf("%s error = %v", testCase.code, err)
			}
		})
	}
}

func TestHTTPErrorClassification(t *testing.T) {
	cases := []struct {
		status int
		code   string
		target error
	}{
		{http.StatusBadRequest, "invalid_request", ErrRequest},
		{http.StatusUnauthorized, "unauthorized", ErrUnauthorized},
		{http.StatusForbidden, "forbidden", ErrForbidden},
		{http.StatusNotFound, "execution_not_found", ErrNotFound},
		{http.StatusConflict, "conflict", ErrConflict},
		{http.StatusInternalServerError, "internal_error", ErrServer},
		{http.StatusServiceUnavailable, "service_unavailable", ErrServer},
	}
	for _, testCase := range cases {
		t.Run(testCase.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writeJSON(t, writer, testCase.status, map[string]any{
					"error": map[string]any{"code": testCase.code, "message": "error"},
				})
			}))
			defer server.Close()
			client := newClientForServer(t, server.URL, "agent_token", time.Second)
			_, err := client.Start(context.Background(), "exec-1", "ct_token")
			if !errors.Is(err, testCase.target) {
				t.Fatalf("status %d error = %v, want %v", testCase.status, err, testCase.target)
			}
		})
	}
}

func TestErrorsNeverContainTokens(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writeJSON(t, writer, http.StatusInternalServerError, map[string]any{
			"error": map[string]any{
				"code":    "internal_error",
				"message": "failed with token agent_worker-secret and claim ct_claim-secret",
			},
		})
	}))
	defer server.Close()

	client := newClientForServer(t, server.URL, "agent_worker-secret", time.Second)
	_, err := client.Start(context.Background(), "exec-1", "ct_claim-secret")
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "agent_worker-secret") ||
		strings.Contains(err.Error(), "ct_claim-secret") {
		t.Errorf("error leaked token: %v", err)
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var secondServerHits int32
	second := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		atomic.AddInt32(&secondServerHits, 1)
		writeJSON(t, writer, http.StatusOK, map[string]any{"status": "ok"})
	}))
	defer second.Close()
	first := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, second.URL+"/api/v1/worker/heartbeat", http.StatusTemporaryRedirect)
	}))
	defer first.Close()

	client := newClientForServer(t, first.URL, "agent_token", time.Second)
	if _, err := client.Heartbeat(context.Background(), "1.0", "worker", "1.0"); err == nil {
		t.Fatal("redirect must not be treated as success")
	}
	if atomic.LoadInt32(&secondServerHits) != 0 {
		t.Error("client followed redirect to another host")
	}
}

func TestNewRejectsUnsafeURLs(t *testing.T) {
	cases := []string{
		"ftp://127.0.0.1",
		"http://example.com",
		"https://user:pass@example.com",
	}
	for _, baseURL := range cases {
		if _, err := New(Options{BaseURL: baseURL}); err == nil {
			t.Errorf("New(%q) should fail", baseURL)
		}
	}
	if _, err := New(Options{BaseURL: "https://example.com"}); err != nil {
		t.Errorf("https remote rejected: %v", err)
	}
}

func TestAuthenticatedMethodRequiresToken(t *testing.T) {
	client := newClientForServer(t, "http://127.0.0.1:1", "", time.Second)
	if _, err := client.Heartbeat(context.Background(), "1", "worker", "1"); !errors.Is(
		err, ErrUnauthorized) {
		t.Fatalf("heartbeat without token = %v", err)
	}
}

func TestResultStringMasksTokens(t *testing.T) {
	pair := PairResult{Worker: Worker{ID: "worker-1", Name: "worker"}, Token: "agent_secret-token"}
	if rendered := fmt.Sprintf("%v", pair); strings.Contains(rendered, pair.Token) {
		t.Errorf("PairResult String leaked token: %s", rendered)
	}
	claim := ClaimResult{TaskID: "task-1", ExecutionID: "exec-1", ClaimToken: "ct_secret-token"}
	if rendered := fmt.Sprintf("%v", claim); strings.Contains(rendered, claim.ClaimToken) {
		t.Errorf("ClaimResult String leaked token: %s", rendered)
	}
}

func TestAPIErrorMessageIsSanitized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writeJSON(t, writer, http.StatusInternalServerError, map[string]any{
			"error": map[string]any{
				"code": "internal_error", "message": "token agent_worker-secret and ct_claim-secret",
			},
		})
	}))
	defer server.Close()
	client := newClientForServer(t, server.URL, "agent_worker-secret", time.Second)
	_, err := client.Start(context.Background(), "exec-1", "ct_claim-secret")
	var apiError *APIError
	if !errors.As(err, &apiError) {
		t.Fatalf("error is not APIError: %v", err)
	}
	if strings.Contains(apiError.Message, "agent_worker-secret") ||
		strings.Contains(apiError.Message, "ct_claim-secret") {
		t.Errorf("APIError.Message leaked token: %s", apiError.Message)
	}
}
