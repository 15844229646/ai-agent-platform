package httpapi_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

func (env *apiEnv) doWorkerApproval(method, path, workerToken, claimToken string, body any) *httptest.ResponseRecorder {
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	var request *http.Request
	if payload != nil {
		request = httptest.NewRequest(method, "http://127.0.0.1:8765"+path, bytes.NewReader(payload))
	} else {
		request = httptest.NewRequest(method, "http://127.0.0.1:8765"+path, nil)
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Authorization", "Bearer "+workerToken)
	if claimToken != "" {
		request.Header.Set("X-Execution-Claim-Token", claimToken)
	}
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	return recorder
}

func workerApprovalPath(executionID string) string {
	return "/api/v1/worker/executions/" + executionID + "/approvals"
}

func validWorkerApprovalBody() map[string]any {
	return map[string]any{
		"external_request_id": "per_12345678",
		"tool_call_id":        "toolcall-1",
		"tool_name":           "shell",
		"resources":           []string{"git status"},
		"description":         "check",
	}
}

func TestWorkerApprovalEndpointsHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "worker-approval", env.projectPath("worker-approval"))
	env.seedTask(t, project.ID, "task-wapproval", "")
	_, workerToken := env.pairWorker(t, "approval-worker")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim nil")
	}
	start := env.doWorkerExecution("start", claim.ExecutionID, workerToken, claim.ClaimToken, nil)
	if start.Code != http.StatusOK {
		t.Fatalf("start = %d body=%s", start.Code, start.Body.String())
	}
	created := env.doWorkerApproval(http.MethodPost, workerApprovalPath(claim.ExecutionID), workerToken, claim.ClaimToken, validWorkerApprovalBody())
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d body=%s", created.Code, created.Body.String())
	}
	approval := decodeApproval(t, created)
	if approval.Source != "opencode_permission" || approval.Status != "pending" {
		t.Fatalf("approval = %+v", approval)
	}
	if status := env.taskStatus(t, claim.TaskID); status != "waiting_approval" {
		t.Fatalf("task = %q, want waiting_approval", status)
	}
	// poller: wait returns pending on timeout, delivered_at still nil
	waited := env.doWorkerApproval(http.MethodGet, workerApprovalPath(claim.ExecutionID)+"/"+approval.ID+"/wait?timeout_seconds=1", workerToken, claim.ClaimToken, nil)
	if waited.Code != http.StatusOK {
		t.Fatalf("wait = %d body=%s", waited.Code, waited.Body.String())
	}
	if payload := decodeApproval(t, waited); payload.Status != "pending" || payload.DeliveredAt != nil {
		t.Fatalf("waited = %+v", payload)
	}
	// console decide approve
	decision := env.do(t, http.MethodPost, approvalPath(project.ID, claim.TaskID, claim.ExecutionID, approval.ID)+"/decision", map[string]any{"decision": "approved"})
	if decision.Code != http.StatusOK {
		t.Fatalf("decide = %d body=%s", decision.Code, decision.Body.String())
	}
	if status := env.taskStatus(t, claim.TaskID); status != "running" {
		t.Fatalf("task after approve = %q, want running", status)
	}
	// reply-confirm once
	confirmed := env.doWorkerApproval(http.MethodPost, workerApprovalPath(claim.ExecutionID)+"/"+approval.ID+"/reply-confirm", workerToken, claim.ClaimToken, map[string]any{"reply_status": "once", "tool_outcome": "completed"})
	if confirmed.Code != http.StatusOK {
		t.Fatalf("confirm = %d body=%s", confirmed.Code, confirmed.Body.String())
	}
	var confirmPayload struct {
		ReplyStatus string `json:"reply_status"`
		ToolOutcome string `json:"tool_outcome"`
	}
	if err := json.Unmarshal(confirmed.Body.Bytes(), &confirmPayload); err != nil {
		t.Fatalf("decode confirm: %v", err)
	}
	if confirmPayload.ReplyStatus != "once" || confirmPayload.ToolOutcome != "completed" {
		t.Fatalf("confirm payload = %+v", confirmPayload)
	}
	// always rejected 400
	always := env.doWorkerApproval(http.MethodPost, workerApprovalPath(claim.ExecutionID)+"/"+approval.ID+"/reply-confirm", workerToken, claim.ClaimToken, map[string]any{"reply_status": "always", "tool_outcome": "completed"})
	if always.Code != http.StatusBadRequest {
		t.Fatalf("always = %d, want 400 body=%s", always.Code, always.Body.String())
	}
	// bad external id 400
	badBody := validWorkerApprovalBody()
	badBody["external_request_id"] = "not-per"
	badBody["external_request_id"] = "bad"
	bad := env.doWorkerApproval(http.MethodPost, workerApprovalPath(claim.ExecutionID), workerToken, claim.ClaimToken, badBody)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("bad per = %d, want 400 body=%s", bad.Code, bad.Body.String())
	}
	// missing claim token 400
	missing := env.doWorkerApproval(http.MethodPost, workerApprovalPath(claim.ExecutionID), workerToken, "", validWorkerApprovalBody())
	if missing.Code != http.StatusBadRequest {
		t.Fatalf("missing token = %d, want 400", missing.Code)
	}
	// unknown field source rejected 400 by strict decode
	strictBody := validWorkerApprovalBody()
	strictBody["source"] = "hub"
	strictBody["external_request_id"] = "per_87654321"
	strict := env.doWorkerApproval(http.MethodPost, workerApprovalPath(claim.ExecutionID), workerToken, claim.ClaimToken, strictBody)
	if strict.Code != http.StatusBadRequest {
		t.Fatalf("strict source = %d, want 400 body=%s", strict.Code, strict.Body.String())
	}
	// expired lease: backdate then create -> 409 lease_expired (not 500)
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`, past, claim.ExecutionID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	body2 := validWorkerApprovalBody()
	body2["external_request_id"] = "per_11111111"
	expired := env.doWorkerApproval(http.MethodPost, workerApprovalPath(claim.ExecutionID), workerToken, claim.ClaimToken, body2)
	if expired.Code == http.StatusInternalServerError {
		t.Fatalf("expired lease create must not be 500: %s", expired.Body.String())
	}
	if expired.Code != http.StatusConflict {
		t.Fatalf("expired lease create = %d, want 409 body=%s", expired.Code, expired.Body.String())
	}
	if strings.Contains(expired.Body.String(), "approval_execution_ended") && decodeError(t, expired).Error.Code == "lease_expired" {
		// lease_expired preferred; approval_execution_ended also acceptable only if service maps that way - assert one of them via code check below
	}
	code := decodeError(t, expired).Error.Code
	if code != "lease_expired" && code != "approval_execution_ended" {
		t.Fatalf("expired code = %q", code)
	}
}
