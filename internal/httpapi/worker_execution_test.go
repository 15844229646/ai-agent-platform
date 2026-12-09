package httpapi_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/security"
)

type claimTaskPayload struct {
	Title        string `json:"title"`
	Description  string `json:"description"`
	Model        string `json:"model"`
	ApprovalMode string `json:"approval_mode"`
	ReviewNote   string `json:"review_note"`
}

type claimProjectPayload struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	RootPath      string `json:"root_path"`
	TestCommand   string `json:"test_command"`
	DefaultBranch string `json:"default_branch"`
}

type claimPayload struct {
	TaskID         string              `json:"task_id"`
	ExecutionID    string              `json:"execution_id"`
	ClaimToken     string              `json:"claim_token"`
	AttemptNo      int                 `json:"attempt_no"`
	LeaseExpiresAt string              `json:"lease_expires_at"`
	Task           claimTaskPayload    `json:"task"`
	Project        claimProjectPayload `json:"project"`
}

type claimEnvelope struct {
	Claim            *claimPayload `json:"claim"`
	PollAfterSeconds int           `json:"poll_after_seconds"`
}

type leasePayload struct {
	ExecutionID    string `json:"execution_id"`
	LeaseExpiresAt string `json:"lease_expires_at"`
}

func (env *apiEnv) seedTask(t *testing.T, projectID, taskID, model string) {
	t.Helper()
	now := domain.NowText()
	if _, err := env.db.Exec(`
		INSERT INTO tasks (id, project_id, title, description, priority, model,
		                   created_at, updated_at)
		VALUES (?, ?, 'worker task', 'task description', 50, ?, ?, ?)`,
		taskID, projectID, model, now, now); err != nil {
		t.Fatalf("seed task %s: %v", taskID, err)
	}
}

func (env *apiEnv) claimTask(token string, models []string) *httptest.ResponseRecorder {
	var body []byte
	if models != nil {
		body, _ = json.Marshal(map[string]any{"supported_models": models})
	}
	return env.doWorker(http.MethodPost, "/api/v1/worker/tasks/claim", token, body)
}

// doWorkerExecution 发送带 Worker Token 与 Claim Token 的执行生命周期请求。
func (env *apiEnv) doWorkerExecution(
	action, executionID, workerToken, claimToken string, body any,
) *httptest.ResponseRecorder {
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	var reader *bytes.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	path := "/api/v1/worker/executions/" + executionID + "/" + action
	var request *http.Request
	if reader != nil {
		request = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+path, reader)
		request.Header.Set("Content-Type", "application/json")
	} else {
		request = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+path, nil)
	}
	request.Header.Set("Authorization", "Bearer "+workerToken)
	if claimToken != "" {
		request.Header.Set("X-Execution-Claim-Token", claimToken)
	}
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	return recorder
}

func (env *apiEnv) pairWorker(t *testing.T, name string) (workerID, token string) {
	t.Helper()
	pairing := env.createPairingHTTP(t, name, "windows", "HOST-"+name)
	paired := env.pairWorkerHTTP(t, pairing.PairingCode)
	return paired.Worker.ID, paired.Token
}

func decodeClaim(t *testing.T, recorder *httptest.ResponseRecorder) claimEnvelope {
	t.Helper()
	if recorder.Code != http.StatusOK {
		t.Fatalf("claim status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var envelope claimEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode claim: %v", err)
	}
	return envelope
}

func TestWorkerClaimAndLifecycleHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "worker-exec", env.projectPath("worker-exec"))
	env.seedTask(t, project.ID, "task-worker-1", "model-a")
	workerID, workerToken := env.pairWorker(t, "claim-worker")

	claimRecorder := env.claimTask(workerToken, []string{"model-a"})
	envelope := decodeClaim(t, claimRecorder)
	if envelope.Claim == nil {
		t.Fatalf("claim is nil, poll = %d", envelope.PollAfterSeconds)
	}
	claim := envelope.Claim
	if claim.TaskID != "task-worker-1" || claim.ExecutionID == "" {
		t.Fatalf("claim = %+v", claim)
	}
	if !strings.HasPrefix(claim.ClaimToken, execution.ClaimTokenPrefix) {
		t.Errorf("claim token = %q", claim.ClaimToken)
	}
	if _, err := domain.ParseTime(claim.LeaseExpiresAt); err != nil {
		t.Errorf("lease_expires_at: %v", err)
	}
	if claim.Project.ID != project.ID || claim.Project.RootPath != project.RootPath {
		t.Errorf("project = %+v, want id %s root %s",
			claim.Project, project.ID, project.RootPath)
	}
	if claim.Task.Title != "worker task" || claim.Task.Model != "model-a" {
		t.Errorf("task = %+v", claim.Task)
	}
	if strings.Contains(claimRecorder.Body.String(), "claim_token_hash") {
		t.Error("claim response leaked claim_token_hash")
	}

	var storedHash, storedAgentID string
	if err := env.db.QueryRow(`
		SELECT claim_token_hash, agent_id FROM task_executions WHERE id = ?`,
		claim.ExecutionID).Scan(&storedHash, &storedAgentID); err != nil {
		t.Fatalf("read execution: %v", err)
	}
	if storedHash == claim.ClaimToken {
		t.Error("claim token stored in plaintext")
	}
	if storedHash != execution.HashClaimToken(claim.ClaimToken) ||
		storedHash != security.HashToken(claim.ClaimToken) {
		t.Errorf("claim token hash mismatch: %q", storedHash)
	}
	if storedAgentID != workerID {
		t.Errorf("execution agent_id = %q, want %q", storedAgentID, workerID)
	}
	if status := env.taskStatus(t, "task-worker-1"); status != "claimed" {
		t.Errorf("task status after claim = %q", status)
	}

	start := env.doWorkerExecution("start", claim.ExecutionID, workerToken, claim.ClaimToken, nil)
	if start.Code != http.StatusOK {
		t.Fatalf("start status = %d, body = %s", start.Code, start.Body.String())
	}
	if status := env.taskStatus(t, "task-worker-1"); status != "running" {
		t.Errorf("task status after start = %q", status)
	}

	renew := env.doWorkerExecution("renew", claim.ExecutionID, workerToken, claim.ClaimToken, nil)
	if renew.Code != http.StatusOK {
		t.Fatalf("renew status = %d, body = %s", renew.Code, renew.Body.String())
	}
	var lease leasePayload
	if err := json.Unmarshal(renew.Body.Bytes(), &lease); err != nil {
		t.Fatalf("decode renew: %v", err)
	}
	if lease.ExecutionID != claim.ExecutionID {
		t.Errorf("renew execution_id = %q", lease.ExecutionID)
	}
	if _, err := domain.ParseTime(lease.LeaseExpiresAt); err != nil {
		t.Errorf("renew lease time: %v", err)
	}

	complete := env.doWorkerExecution("complete", claim.ExecutionID, workerToken, claim.ClaimToken,
		map[string]any{"result_summary": "done, key sk-abcdefghijklmnop"})
	if complete.Code != http.StatusOK {
		t.Fatalf("complete status = %d, body = %s", complete.Code, complete.Body.String())
	}
	if status := env.taskStatus(t, "task-worker-1"); status != "review" {
		t.Errorf("task status after complete = %q", status)
	}
	var summary string
	if err := env.db.QueryRow(
		`SELECT result_summary FROM tasks WHERE id = ?`, "task-worker-1").Scan(&summary); err != nil {
		t.Fatalf("read result summary: %v", err)
	}
	if strings.Contains(summary, "sk-abcdefghijklmnop") {
		t.Errorf("result summary not redacted: %q", summary)
	}

	again := env.doWorkerExecution("complete", claim.ExecutionID, workerToken, claim.ClaimToken,
		map[string]any{"result_summary": "second"})
	if again.Code != http.StatusConflict {
		t.Fatalf("second complete status = %d, want 409", again.Code)
	}
	if payload := decodeError(t, again); payload.Error.Code != "execution_ended" {
		t.Errorf("second complete code = %q", payload.Error.Code)
	}
}

func (env *apiEnv) taskStatus(t *testing.T, taskID string) string {
	t.Helper()
	var status string
	if err := env.db.QueryRow(`SELECT status FROM tasks WHERE id = ?`, taskID).Scan(&status); err != nil {
		t.Fatalf("read task status: %v", err)
	}
	return status
}

func TestWorkerClaimEmptyAndPausedProjectHTTP(t *testing.T) {
	env := newAPIEnv(t)
	_, workerToken := env.pairWorker(t, "empty-worker")

	envelope := decodeClaim(t, env.claimTask(workerToken, nil))
	if envelope.Claim != nil {
		t.Fatalf("claim = %+v, want nil", envelope.Claim)
	}
	if envelope.PollAfterSeconds != 5 {
		t.Errorf("poll_after_seconds = %d, want 5", envelope.PollAfterSeconds)
	}

	project := env.createProject(t, "paused-exec", env.projectPath("paused-exec"))
	env.seedTask(t, project.ID, "task-paused", "")
	if _, err := env.db.Exec(`UPDATE projects SET status = 'paused' WHERE id = ?`, project.ID); err != nil {
		t.Fatalf("pause project: %v", err)
	}
	if envelope := decodeClaim(t, env.claimTask(workerToken, nil)); envelope.Claim != nil {
		t.Fatalf("paused project claim = %+v, want nil", envelope.Claim)
	}
	if status := env.taskStatus(t, "task-paused"); status != "pending" {
		t.Errorf("paused task status = %q", status)
	}
}

func TestWorkerExecutionAuthAndSpoofingHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "auth-exec", env.projectPath("auth-exec"))
	env.seedTask(t, project.ID, "task-auth", "")
	_, workerToken := env.pairWorker(t, "auth-exec-worker")

	if recorder := env.claimTask("", nil); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("no token claim status = %d", recorder.Code)
	}
	if recorder := env.claimTask("agent_bogus", nil); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("bad token claim status = %d", recorder.Code)
	}

	// 请求体伪造 worker_id / agent_id 必须被严格 JSON 拒绝
	for _, field := range []string{"worker_id", "agent_id"} {
		body, err := json.Marshal(map[string]any{field: "someone-else"})
		if err != nil {
			t.Fatalf("marshal spoof: %v", err)
		}
		recorder := env.doWorker(http.MethodPost, "/api/v1/worker/tasks/claim", workerToken, body)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("spoofed %s claim status = %d, want 400", field, recorder.Code)
		}
	}

	envelope := decodeClaim(t, env.claimTask(workerToken, nil))
	if envelope.Claim == nil {
		t.Fatal("claim is nil")
	}
	var agentID string
	if err := env.db.QueryRow(`SELECT agent_id FROM task_executions WHERE id = ?`,
		envelope.Claim.ExecutionID).Scan(&agentID); err != nil {
		t.Fatalf("read execution agent: %v", err)
	}
	if agentID == "someone-else" {
		t.Fatal("execution agent came from request body")
	}

	// 自定义 Header 不能改变身份
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/api/v1/worker/executions/"+
		envelope.Claim.ExecutionID+"/renew", nil)
	request.Header.Set("Authorization", "Bearer "+workerToken)
	request.Header.Set("X-Execution-Claim-Token", envelope.Claim.ClaimToken)
	request.Header.Set("X-Worker-Id", "someone-else")
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("custom header renew status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestWorkerDisabledAndRevokedCannotClaimHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "state-exec", env.projectPath("state-exec"))
	env.seedTask(t, project.ID, "task-state-1", "")
	workerID, workerToken := env.pairWorker(t, "state-worker")

	if recorder := env.do(t, http.MethodPost, "/api/v1/workers/"+workerID+"/disable", nil); recorder.Code != http.StatusOK {
		t.Fatalf("disable status = %d", recorder.Code)
	}
	if recorder := env.claimTask(workerToken, nil); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("disabled claim status = %d, want 401", recorder.Code)
	}

	env.do(t, http.MethodPost, "/api/v1/workers/"+workerID+"/enable", nil)
	envelope := decodeClaim(t, env.claimTask(workerToken, nil))
	if envelope.Claim == nil {
		t.Fatal("claim after enable is nil")
	}

	secondProject := env.createProject(t, "state-exec-2", env.projectPath("state-exec-2"))
	env.seedTask(t, secondProject.ID, "task-state-2", "")
	env.do(t, http.MethodPost, "/api/v1/workers/"+workerID+"/revoke", nil)
	if recorder := env.claimTask(workerToken, nil); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("revoked claim status = %d, want 401", recorder.Code)
	}
}

func TestWorkerCrossWorkerExecutionHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "cross-exec", env.projectPath("cross-exec"))
	env.seedTask(t, project.ID, "task-cross", "")
	_, ownerToken := env.pairWorker(t, "owner-worker")
	_, otherToken := env.pairWorker(t, "other-worker")

	envelope := decodeClaim(t, env.claimTask(ownerToken, nil))
	if envelope.Claim == nil {
		t.Fatal("owner claim is nil")
	}
	claim := envelope.Claim

	for _, action := range []string{"start", "renew", "complete", "fail", "release"} {
		var body any
		switch action {
		case "complete":
			body = map[string]any{"result_summary": "theirs"}
		case "fail":
			body = map[string]any{"error_code": "theirs"}
		}
		recorder := env.doWorkerExecution(action, claim.ExecutionID, otherToken, claim.ClaimToken, body)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("other worker %s status = %d, want 404", action, recorder.Code)
		}
	}

	if recorder := env.doWorkerExecution("renew", claim.ExecutionID, ownerToken, "", nil); recorder.Code != http.StatusBadRequest {
		t.Errorf("missing claim token status = %d, want 400", recorder.Code)
	}
	wrongToken := env.doWorkerExecution("renew", claim.ExecutionID, ownerToken, "ct_wrong", nil)
	if wrongToken.Code != http.StatusConflict {
		t.Errorf("wrong claim token status = %d, want 409", wrongToken.Code)
	}
	if payload := decodeError(t, wrongToken); payload.Error.Code != "not_lease_holder" {
		t.Errorf("wrong claim token code = %q", payload.Error.Code)
	}
	if recorder := env.doWorkerExecution("renew", "missing-execution", ownerToken,
		claim.ClaimToken, nil); recorder.Code != http.StatusNotFound {
		t.Errorf("missing execution status = %d, want 404", recorder.Code)
	}
}

func TestWorkerExecutionLeaseAndCancelHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "lease-exec", env.projectPath("lease-exec"))
	env.seedTask(t, project.ID, "task-lease", "")
	_, workerToken := env.pairWorker(t, "lease-worker")

	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}

	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`,
		past, claim.ExecutionID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	expired := env.doWorkerExecution("renew", claim.ExecutionID, workerToken, claim.ClaimToken, nil)
	if expired.Code != http.StatusConflict {
		t.Fatalf("expired renew status = %d", expired.Code)
	}
	if payload := decodeError(t, expired); payload.Error.Code != "lease_expired" {
		t.Errorf("expired renew code = %q", payload.Error.Code)
	}
	if complete := env.doWorkerExecution("complete", claim.ExecutionID, workerToken,
		claim.ClaimToken, map[string]any{"result_summary": "late"}); complete.Code != http.StatusConflict {
		t.Errorf("expired complete status = %d, want 409", complete.Code)
	}

	// 新任务：取消请求后不能续租，Complete 按取消语义结束。
	env.seedTask(t, project.ID, "task-cancel", "")
	cancelClaim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if cancelClaim == nil || cancelClaim.TaskID != "task-cancel" {
		t.Fatalf("cancel claim = %+v", cancelClaim)
	}
	if _, err := env.db.Exec(`UPDATE tasks SET cancel_requested = 1 WHERE id = ?`,
		cancelClaim.TaskID); err != nil {
		t.Fatalf("request cancel: %v", err)
	}
	renew := env.doWorkerExecution("renew", cancelClaim.ExecutionID, workerToken,
		cancelClaim.ClaimToken, nil)
	if renew.Code != http.StatusConflict {
		t.Fatalf("cancelled renew status = %d", renew.Code)
	}
	if payload := decodeError(t, renew); payload.Error.Code != "cancel_requested" {
		t.Errorf("cancelled renew code = %q", payload.Error.Code)
	}
	complete := env.doWorkerExecution("complete", cancelClaim.ExecutionID, workerToken,
		cancelClaim.ClaimToken, map[string]any{"result_summary": "done anyway"})
	if complete.Code != http.StatusOK {
		t.Fatalf("cancelled complete status = %d, body = %s", complete.Code, complete.Body.String())
	}
	if status := env.taskStatus(t, cancelClaim.TaskID); status != "cancelled" {
		t.Errorf("task after cancelled complete = %q", status)
	}
}

func TestWorkerClaimRespectsModelFilterHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "model-exec", env.projectPath("model-exec"))
	env.seedTask(t, project.ID, "task-model-b", "model-b")
	_, workerToken := env.pairWorker(t, "model-worker")

	if envelope := decodeClaim(t, env.claimTask(workerToken, []string{"model-a"})); envelope.Claim != nil {
		t.Fatalf("unsupported model claim = %+v, want nil", envelope.Claim)
	}
	if status := env.taskStatus(t, "task-model-b"); status != "pending" {
		t.Errorf("task status = %q", status)
	}
	envelope := decodeClaim(t, env.claimTask(workerToken, []string{"model-b"}))
	if envelope.Claim == nil || envelope.Claim.TaskID != "task-model-b" {
		t.Fatalf("supported model claim = %+v", envelope.Claim)
	}
}

func TestWorkerDisableAndClaimConcurrentHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "disable-race", env.projectPath("disable-race"))
	env.seedTask(t, project.ID, "task-disable-race", "")
	workerID, workerToken := env.pairWorker(t, "disable-race-worker")

	var waitGroup sync.WaitGroup
	var claimRecorder *httptest.ResponseRecorder
	var disableRecorder *httptest.ResponseRecorder
	waitGroup.Add(2)
	go func() {
		defer waitGroup.Done()
		claimRecorder = env.claimTask(workerToken, nil)
	}()
	go func() {
		defer waitGroup.Done()
		disableRecorder = env.doRaw(http.MethodPost, "/api/v1/workers/"+workerID+"/disable", nil)
	}()
	waitGroup.Wait()

	if disableRecorder.Code != http.StatusOK {
		t.Fatalf("disable status = %d", disableRecorder.Code)
	}
	if claimRecorder.Code != http.StatusOK && claimRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("concurrent claim status = %d, want 200 or 401", claimRecorder.Code)
	}
	if recorder := env.claimTask(workerToken, nil); recorder.Code != http.StatusUnauthorized {
		t.Errorf("claim after disable status = %d, want 401", recorder.Code)
	}
}

func TestWorkerFailAndReleaseHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "fail-exec", env.projectPath("fail-exec"))
	env.seedTask(t, project.ID, "task-fail", "")
	env.seedTask(t, project.ID, "task-release", "")
	_, workerToken := env.pairWorker(t, "fail-worker")

	failClaim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if failClaim == nil {
		t.Fatal("fail claim is nil")
	}
	if recorder := env.doWorkerExecution("fail", failClaim.ExecutionID, workerToken,
		failClaim.ClaimToken, map[string]any{"error_code": ""}); recorder.Code != http.StatusBadRequest {
		t.Errorf("empty error_code status = %d, want 400", recorder.Code)
	}
	failed := env.doWorkerExecution("fail", failClaim.ExecutionID, workerToken,
		failClaim.ClaimToken, map[string]any{
			"error_code":    "build_failed",
			"error_message": "compile error with token agent_abcdefgh12345678 and sk-abcdefghijklmnop",
		})
	if failed.Code != http.StatusOK {
		t.Fatalf("fail status = %d, body = %s", failed.Code, failed.Body.String())
	}
	var taskStatus, errorMessage, errorCode string
	if err := env.db.QueryRow(
		`SELECT status, error_code, error_message FROM tasks WHERE id = ?`,
		failClaim.TaskID).Scan(&taskStatus, &errorCode, &errorMessage); err != nil {
		t.Fatalf("read failed task: %v", err)
	}
	if taskStatus != "failed" || errorCode != "build_failed" {
		t.Errorf("failed task = %q / %q", taskStatus, errorCode)
	}
	if strings.Contains(errorMessage, "agent_abcdefgh12345678") ||
		strings.Contains(errorMessage, "sk-abcdefghijklmnop") {
		t.Errorf("error message not redacted: %q", errorMessage)
	}

	releaseClaim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if releaseClaim == nil || releaseClaim.TaskID != "task-release" {
		t.Fatalf("release claim = %+v", releaseClaim)
	}
	released := env.doWorkerExecution("release", releaseClaim.ExecutionID, workerToken,
		releaseClaim.ClaimToken, map[string]any{"reason": "need to stop"})
	if released.Code != http.StatusOK {
		t.Fatalf("release status = %d, body = %s", released.Code, released.Body.String())
	}
	if status := env.taskStatus(t, "task-release"); status != "pending" {
		t.Errorf("task after release = %q, want pending", status)
	}

	again := env.doWorkerExecution("release", releaseClaim.ExecutionID, workerToken,
		releaseClaim.ClaimToken, nil)
	if again.Code != http.StatusConflict {
		t.Errorf("second release status = %d, want 409", again.Code)
	}
}

func TestWorkerConcurrentClaimHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "race-exec", env.projectPath("race-exec"))
	env.seedTask(t, project.ID, "task-race", "")
	_, firstToken := env.pairWorker(t, "race-worker-1")
	_, secondToken := env.pairWorker(t, "race-worker-2")

	tokens := []string{firstToken, secondToken}
	results := make([]*httptest.ResponseRecorder, len(tokens))
	var waitGroup sync.WaitGroup
	for index, token := range tokens {
		waitGroup.Add(1)
		go func(slot int, workerToken string) {
			defer waitGroup.Done()
			results[slot] = env.claimTask(workerToken, nil)
		}(index, token)
	}
	waitGroup.Wait()

	claimed := 0
	for index, recorder := range results {
		if recorder.Code != http.StatusOK {
			t.Fatalf("concurrent claim %d status = %d, body = %s",
				index, recorder.Code, recorder.Body.String())
		}
		var envelope claimEnvelope
		if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode concurrent claim: %v", err)
		}
		if envelope.Claim != nil {
			claimed++
		}
	}
	if claimed != 1 {
		t.Fatalf("claimed tasks = %d, want 1", claimed)
	}
	if status := env.taskStatus(t, "task-race"); status != "claimed" {
		t.Errorf("task status = %q", status)
	}
}
