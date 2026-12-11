package httpapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

type approvalPayload struct {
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

type approvalListPayload struct {
	Items  []approvalPayload `json:"items"`
	Total  int               `json:"total"`
	Limit  int               `json:"limit"`
	Offset int               `json:"offset"`
}

func decodeApproval(t *testing.T, recorder *httptest.ResponseRecorder) approvalPayload {
	t.Helper()
	var payload approvalPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode approval %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func decodeApprovalList(t *testing.T, recorder *httptest.ResponseRecorder) approvalListPayload {
	t.Helper()
	var payload approvalListPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode approval list %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func approvalsPath(projectID, taskID, executionID string) string {
	return "/api/v1/projects/" + projectID + "/tasks/" + taskID +
		"/executions/" + executionID + "/approvals"
}

func approvalPath(projectID, taskID, executionID, approvalID string) string {
	return approvalsPath(projectID, taskID, executionID) + "/" + approvalID
}

func validApprovalBody(overrides map[string]any) map[string]any {
	body := map[string]any{
		"action":       "shell: git push origin main",
		"description":  "Agent 请求推送到远端",
		"risk_level":   "high",
		"source":       "opencode_permission",
		"requested_by": "worker:test",
	}
	for key, value := range overrides {
		body[key] = value
	}
	return body
}

func (env *apiEnv) createApprovalHTTP(
	t *testing.T, projectID, taskID, executionID string, body any,
) *httptest.ResponseRecorder {
	t.Helper()
	return env.do(t, http.MethodPost, approvalsPath(projectID, taskID, executionID), body)
}

func TestCreateApprovalHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "approval-create")

	recorder := env.createApprovalHTTP(t, projectID, taskID, executionID,
		validApprovalBody(map[string]any{"external_request_id": "perm_http_1"}))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	payload := decodeApproval(t, recorder)
	if payload.Status != "pending" || payload.RiskLevel != "high" ||
		payload.ExecutionID != executionID {
		t.Errorf("unexpected approval: %+v", payload)
	}
	if payload.ExternalRequestID != "perm_http_1" {
		t.Errorf("external_request_id = %q", payload.ExternalRequestID)
	}
	if strings.Contains(recorder.Body.String(), `"task_id"`) {
		t.Errorf("response must not include task_id: %s", recorder.Body.String())
	}

	// 幂等：相同 external_request_id 返回 200 与原记录
	repeat := env.createApprovalHTTP(t, projectID, taskID, executionID,
		validApprovalBody(map[string]any{"external_request_id": "perm_http_1"}))
	if repeat.Code != http.StatusOK {
		t.Fatalf("idempotent create status = %d", repeat.Code)
	}
	if repeated := decodeApproval(t, repeat); repeated.ID != payload.ID {
		t.Errorf("idempotent id = %q, want %q", repeated.ID, payload.ID)
	}

	// 冲突内容
	conflict := env.createApprovalHTTP(t, projectID, taskID, executionID,
		validApprovalBody(map[string]any{
			"external_request_id": "perm_http_1",
			"action":              "shell: rm -rf /",
		}))
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409", conflict.Code)
	}
	if decoded := decodeError(t, conflict); decoded.Error.Code != "approval_conflict" {
		t.Fatalf("conflict code = %q", decoded.Error.Code)
	}
}

func TestCreateApprovalRejectsInvalidRequests(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "approval-invalid")

	cases := []struct {
		name      string
		body      any
		errorCode string
	}{
		{"malformed json", `{"action":`, "invalid_json"},
		{"empty body", "", "invalid_json"},
		{"unknown field", validApprovalBody(map[string]any{"task_id": "x"}), "invalid_request"},
		{"missing action", map[string]any{"description": "d"}, "invalid_request"},
		{"bad risk", validApprovalBody(map[string]any{"risk_level": "critical"}), "invalid_request"},
		{"bad source", validApprovalBody(map[string]any{"source": "unknown"}), "invalid_request"},
		{"negative timeout", validApprovalBody(map[string]any{"timeout_seconds": -1}), "invalid_request"},
		{"huge timeout", validApprovalBody(map[string]any{"timeout_seconds": 99999}), "invalid_request"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := env.createApprovalHTTP(t, projectID, taskID, executionID, testCase.body)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
			}
			if payload := decodeError(t, recorder); payload.Error.Code != testCase.errorCode {
				t.Fatalf("error code = %q, want %q", payload.Error.Code, testCase.errorCode)
			}
		})
	}

	// 归档项目不能创建审批
	if recorder := env.do(t, http.MethodDelete, "/api/v1/projects/"+projectID, nil); recorder.Code != http.StatusOK {
		t.Fatalf("archive project status = %d", recorder.Code)
	}
	archived := env.createApprovalHTTP(t, projectID, taskID, executionID, validApprovalBody(nil))
	if archived.Code != http.StatusConflict {
		t.Fatalf("archived project create status = %d, want 409", archived.Code)
	}
	if payload := decodeError(t, archived); payload.Error.Code != "project_status_conflict" {
		t.Fatalf("error code = %q", payload.Error.Code)
	}

	// 已结束 execution 不能创建审批
	env2 := newAPIEnv(t)
	projectID2, taskID2, executionID2 := env2.setupClaimedExecution(t, "approval-invalid-exec")
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env2.db.Exec(
		`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`, past, executionID2); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if _, err := env2.execution.ReclaimExpiredExecution(t.Context(), executionID2); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	ended := env2.createApprovalHTTP(t, projectID2, taskID2, executionID2, validApprovalBody(nil))
	if ended.Code != http.StatusConflict {
		t.Fatalf("ended execution create status = %d, want 409, body = %s",
			ended.Code, ended.Body.String())
	}
	if payload := decodeError(t, ended); payload.Error.Code != "approval_execution_ended" {
		t.Fatalf("error code = %q", payload.Error.Code)
	}
}

func TestApprovalLifecycleHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "approval-lifecycle")

	created := decodeApproval(t, env.createApprovalHTTP(t, projectID, taskID, executionID,
		validApprovalBody(nil)))

	// 列表
	list := decodeApprovalList(t, env.do(t, http.MethodGet,
		approvalsPath(projectID, taskID, executionID), nil))
	if list.Total != 1 || len(list.Items) != 1 || list.Items[0].ID != created.ID {
		t.Fatalf("list = %+v", list)
	}
	if list.Limit != 50 || list.Offset != 0 {
		t.Errorf("limit/offset = %d/%d", list.Limit, list.Offset)
	}

	// 详情
	detail := decodeApproval(t, env.do(t, http.MethodGet,
		approvalPath(projectID, taskID, executionID, created.ID), nil))
	if detail.ID != created.ID || detail.Status != "pending" {
		t.Errorf("detail = %+v", detail)
	}

	// 决策
	decisionRecorder := env.do(t, http.MethodPost,
		approvalPath(projectID, taskID, executionID, created.ID)+"/decision",
		map[string]any{"decision": "approved", "decided_by": "user:alice", "note": "ok"})
	if decisionRecorder.Code != http.StatusOK {
		t.Fatalf("decision status = %d, body = %s",
			decisionRecorder.Code, decisionRecorder.Body.String())
	}
	approved := decodeApproval(t, decisionRecorder)
	if approved.Status != "approved" || approved.DecidedBy != "user:alice" ||
		approved.DecidedAt == nil {
		t.Errorf("approved = %+v", approved)
	}

	// 终态不能再次决策
	repeat := env.do(t, http.MethodPost,
		approvalPath(projectID, taskID, executionID, created.ID)+"/decision",
		map[string]any{"decision": "rejected"})
	if repeat.Code != http.StatusConflict {
		t.Fatalf("repeat decision status = %d, want 409", repeat.Code)
	}
	if payload := decodeError(t, repeat); payload.Error.Code != "approval_already_decided" {
		t.Fatalf("repeat decision code = %q", payload.Error.Code)
	}

	// 非法 decision
	invalid := env.do(t, http.MethodPost,
		approvalPath(projectID, taskID, executionID, created.ID)+"/decision",
		map[string]any{"decision": "maybe"})
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid decision status = %d, want 400", invalid.Code)
	}

	// 404
	missing := env.do(t, http.MethodGet,
		approvalPath(projectID, taskID, executionID, "missing-approval"), nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing approval status = %d", missing.Code)
	}
	if payload := decodeError(t, missing); payload.Error.Code != "approval_not_found" {
		t.Fatalf("missing approval code = %q", payload.Error.Code)
	}
}

func TestApprovalListPaginationAndFiltersHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "approval-list")
	for index := 0; index < 4; index++ {
		created := decodeApproval(t, env.createApprovalHTTP(t, projectID, taskID, executionID,
			validApprovalBody(map[string]any{"action": fmt.Sprintf("action-%d", index)})))
		// P2 single-pending guard: decide before next create; keep all as approved rows for pagination/filter checks below adjusted.
		decision := env.do(t, http.MethodPost,
			approvalPath(projectID, taskID, executionID, created.ID)+"/decision",
			map[string]any{"decision": "approved"})
		if decision.Code != http.StatusOK {
			t.Fatalf("decide %d status = %d, body = %s", index, decision.Code, decision.Body.String())
		}
	}
	basePath := approvalsPath(projectID, taskID, executionID)

	page := decodeApprovalList(t, env.do(t, http.MethodGet, basePath+"?limit=2&offset=1", nil))
	if len(page.Items) != 2 || page.Total != 4 || page.Limit != 2 || page.Offset != 1 {
		t.Fatalf("page = %+v", page)
	}

	capped := decodeApprovalList(t, env.do(t, http.MethodGet, basePath+"?limit=9999", nil))
	if capped.Limit != 200 {
		t.Errorf("limit=9999 should be capped to 200, got %d", capped.Limit)
	}

	negativeOffset := decodeApprovalList(t, env.do(t, http.MethodGet, basePath+"?offset=-5", nil))
	if negativeOffset.Offset != 0 || len(negativeOffset.Items) != 4 {
		t.Errorf("offset=-5 = %+v", negativeOffset)
	}

	statusList := decodeApprovalList(t, env.do(t, http.MethodGet, basePath+"?status=pending", nil))
	if statusList.Total != 0 {
		t.Errorf("pending total = %d, want 0 (all decided approved)", statusList.Total)
	}

	invalidQueries := []string{"?status=deleted", "?limit=0", "?limit=-1", "?limit=abc", "?offset=abc"}
	for _, query := range invalidQueries {
		recorder := env.do(t, http.MethodGet, basePath+query, nil)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400", query, recorder.Code)
		}
	}
}

func TestDecideExpiredApprovalHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "approval-expired")
	created := decodeApproval(t, env.createApprovalHTTP(t, projectID, taskID, executionID,
		validApprovalBody(nil)))

	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(
		`UPDATE task_approvals SET expires_at = ? WHERE id = ?`, past, created.ID); err != nil {
		t.Fatalf("set expiry: %v", err)
	}

	recorder := env.do(t, http.MethodPost,
		approvalPath(projectID, taskID, executionID, created.ID)+"/decision",
		map[string]any{"decision": "approved"})
	if recorder.Code != http.StatusConflict {
		t.Fatalf("expired decision status = %d, want 409", recorder.Code)
	}
	if payload := decodeError(t, recorder); payload.Error.Code != "approval_expired" {
		t.Fatalf("expired error code = %q", payload.Error.Code)
	}
}

func TestWaitApprovalHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "approval-wait")
	created := decodeApproval(t, env.createApprovalHTTP(t, projectID, taskID, executionID,
		validApprovalBody(nil)))

	waitURL := approvalPath(projectID, taskID, executionID, created.ID) + "/wait?timeout=5"
	resultChannel := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		resultChannel <- env.doRaw(http.MethodGet, waitURL, nil)
	}()

	time.Sleep(150 * time.Millisecond)
	decision := env.do(t, http.MethodPost,
		approvalPath(projectID, taskID, executionID, created.ID)+"/decision",
		map[string]any{"decision": "approved"})
	if decision.Code != http.StatusOK {
		t.Fatalf("decision status = %d", decision.Code)
	}

	waited := <-resultChannel
	if waited.Code != http.StatusOK {
		t.Fatalf("wait status = %d, body = %s", waited.Code, waited.Body.String())
	}
	if payload := decodeApproval(t, waited); payload.Status != "approved" {
		t.Errorf("waited status = %q", payload.Status)
	}

	// 超时返回 pending
	pending := decodeApproval(t, env.createApprovalHTTP(t, projectID, taskID, executionID,
		validApprovalBody(map[string]any{"action": "shell: slow"})))
	start := time.Now()
	timedOut := env.do(t, http.MethodGet,
		approvalPath(projectID, taskID, executionID, pending.ID)+"/wait?timeout=1", nil)
	if timedOut.Code != http.StatusOK {
		t.Fatalf("timeout wait status = %d", timedOut.Code)
	}
	if payload := decodeApproval(t, timedOut); payload.Status != "pending" {
		t.Errorf("timeout status = %q, want pending", payload.Status)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("wait timeout took %v", elapsed)
	}

	for _, query := range []string{"?timeout=0", "?timeout=-1", "?timeout=abc"} {
		recorder := env.do(t, http.MethodGet,
			approvalPath(projectID, taskID, executionID, pending.ID)+"/wait"+query, nil)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400", query, recorder.Code)
		}
	}
}

func TestApprovalScopeIsolationHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "approval-scope")
	created := decodeApproval(t, env.createApprovalHTTP(t, projectID, taskID, executionID,
		validApprovalBody(map[string]any{"action": "secret-approval-action"})))

	paths := []struct {
		name      string
		path      string
		errorCode string
	}{
		{"project missing", approvalPath("missing-project", taskID, executionID, created.ID), "project_not_found"},
		{"task missing", approvalPath(projectID, "missing-task", executionID, created.ID), "task_not_found"},
		{"execution missing", approvalPath(projectID, taskID, "missing-execution", created.ID), "execution_not_found"},
	}
	for _, testCase := range paths {
		recorder := env.do(t, http.MethodGet, testCase.path, nil)
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d", testCase.name, recorder.Code)
		}
		if payload := decodeError(t, recorder); payload.Error.Code != testCase.errorCode {
			t.Fatalf("%s code = %q, want %q", testCase.name, payload.Error.Code, testCase.errorCode)
		}
		if strings.Contains(recorder.Body.String(), "secret-approval-action") {
			t.Errorf("%s leaked approval action", testCase.name)
		}
	}

	// 跨 execution：另一个 execution 的审批不能通过本 execution 读取
	otherProjectID, otherTaskID, otherExecutionID := env.setupClaimedExecution(t, "approval-other")
	other := decodeApproval(t, env.createApprovalHTTP(t, otherProjectID, otherTaskID, otherExecutionID,
		validApprovalBody(map[string]any{"action": "other-approval-action"})))

	cross := env.do(t, http.MethodGet,
		approvalPath(projectID, taskID, executionID, other.ID), nil)
	if cross.Code != http.StatusNotFound {
		t.Fatalf("cross approval status = %d, want 404", cross.Code)
	}
	if payload := decodeError(t, cross); payload.Error.Code != "approval_not_found" {
		t.Fatalf("cross approval code = %q", payload.Error.Code)
	}
	if strings.Contains(cross.Body.String(), "other-approval-action") {
		t.Errorf("cross approval leaked action")
	}
}

func TestCreateApprovalRedactsResponse(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "approval-redact")
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456"

	recorder := env.createApprovalHTTP(t, projectID, taskID, executionID,
		validApprovalBody(map[string]any{"action": "shell: curl -H 'Authorization: Bearer " + secret + "'"}))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d", recorder.Code)
	}
	body := recorder.Body.String()
	if strings.Contains(body, secret) {
		t.Errorf("response leaked secret: %s", body)
	}

	var storedAction string
	if err := env.db.QueryRow(
		`SELECT action FROM task_approvals WHERE execution_id = ?`, executionID).Scan(&storedAction); err != nil {
		t.Fatalf("read stored action: %v", err)
	}
	if !strings.Contains(storedAction, secret) {
		t.Errorf("database action should keep original text: %q", storedAction)
	}
}
