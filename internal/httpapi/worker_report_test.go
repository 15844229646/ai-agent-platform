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
)

// doWorkerReport 发送带 Worker Token 与 Claim Token 的过程数据上报请求。
func (env *apiEnv) doWorkerReport(
	executionID, action, workerToken, claimToken string, body any,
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

func decodeReportError(t *testing.T, recorder *httptest.ResponseRecorder, wantCode string) {
	t.Helper()
	payload := decodeError(t, recorder)
	if payload.Error.Code != wantCode {
		t.Fatalf("error code = %q, want %q (body %s)",
			payload.Error.Code, wantCode, recorder.Body.String())
	}
}

func TestWorkerLogsReportHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "logs-exec", env.projectPath("logs-exec"))
	env.seedTask(t, project.ID, "task-logs", "")
	_, workerToken := env.pairWorker(t, "logs-worker")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}

	body := map[string]any{"logs": []map[string]any{{
		"client_event_id": "event-1",
		"level":           "info",
		"content":         "started with ct_abcdefghijklmnop",
		"created_at":      domain.FormatTime(time.Now().UTC()),
	}}}
	recorder := env.doWorkerReport(claim.ExecutionID, "logs", workerToken, claim.ClaimToken, body)
	if recorder.Code != http.StatusOK {
		t.Fatalf("logs status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var result struct {
		Accepted int `json:"accepted"`
		Ignored  int `json:"ignored"`
		FirstSeq int `json:"first_seq"`
		LastSeq  int `json:"last_seq"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode logs response: %v", err)
	}
	if result.Accepted != 1 || result.Ignored != 0 || result.FirstSeq != 1 || result.LastSeq != 1 {
		t.Fatalf("logs result = %+v", result)
	}
	if strings.Contains(recorder.Body.String(), "claim_token_hash") {
		t.Error("logs response leaked claim_token_hash")
	}

	// 查询 API 读取时仍然是脱敏后的内容，且写入侧已经脱敏。
	queryPath := "/api/v1/projects/" + project.ID + "/tasks/task-logs/executions/" +
		claim.ExecutionID + "/logs?after_seq=0"
	query := env.do(t, http.MethodGet, queryPath, nil)
	if query.Code != http.StatusOK {
		t.Fatalf("query logs status = %d, body = %s", query.Code, query.Body.String())
	}
	if strings.Contains(query.Body.String(), "ct_abcdefghijklmnop") {
		t.Errorf("log content leaked into query response: %s", query.Body.String())
	}
	if !strings.Contains(query.Body.String(), "ct_***") {
		t.Errorf("log content not redacted: %s", query.Body.String())
	}

	replay := env.doWorkerReport(claim.ExecutionID, "logs", workerToken, claim.ClaimToken, body)
	if replay.Code != http.StatusOK {
		t.Fatalf("replay status = %d", replay.Code)
	}
	if err := json.Unmarshal(replay.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode replay: %v", err)
	}
	if result.Accepted != 0 || result.Ignored != 1 {
		t.Errorf("replay result = %+v", result)
	}

	changed := map[string]any{"logs": []map[string]any{{
		"client_event_id": "event-1", "level": "info", "content": "different",
	}}}
	conflict := env.doWorkerReport(claim.ExecutionID, "logs", workerToken, claim.ClaimToken, changed)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, body = %s", conflict.Code, conflict.Body.String())
	}
	decodeReportError(t, conflict, "idempotency_conflict")
}

func TestWorkerLogsReportValidationHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "logs-errors", env.projectPath("logs-errors"))
	env.seedTask(t, project.ID, "task-logs-errors", "")
	_, workerToken := env.pairWorker(t, "logs-errors-worker")
	_, otherToken := env.pairWorker(t, "logs-errors-other")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}

	empty := env.doWorkerReport(claim.ExecutionID, "logs", workerToken, claim.ClaimToken,
		map[string]any{"logs": []any{}})
	if empty.Code != http.StatusBadRequest {
		t.Fatalf("empty logs status = %d", empty.Code)
	}
	decodeReportError(t, empty, "invalid_request")

	spoof := env.doWorkerReport(claim.ExecutionID, "logs", workerToken, claim.ClaimToken,
		map[string]any{"worker_id": "someone", "logs": []any{}})
	if spoof.Code != http.StatusBadRequest {
		t.Errorf("spoofed worker_id status = %d, want 400", spoof.Code)
	}

	missing := env.doWorkerReport(claim.ExecutionID, "logs", workerToken, "",
		map[string]any{"logs": []any{map[string]any{
			"client_event_id": "no-token", "level": "info", "content": "x",
		}}})
	if missing.Code != http.StatusBadRequest {
		t.Errorf("missing claim token status = %d", missing.Code)
	}

	badTime := env.doWorkerReport(claim.ExecutionID, "logs", workerToken, claim.ClaimToken,
		map[string]any{"logs": []any{map[string]any{
			"client_event_id": "bad-time", "level": "info", "content": "x",
			"created_at": "1700000000000",
		}}})
	if badTime.Code != http.StatusBadRequest {
		t.Errorf("epoch timestamp status = %d, want 400", badTime.Code)
	}

	wrongToken := env.doWorkerReport(claim.ExecutionID, "logs", workerToken, "ct_wrong",
		map[string]any{"logs": []any{map[string]any{
			"client_event_id": "wrong", "level": "info", "content": "x",
		}}})
	if wrongToken.Code != http.StatusConflict {
		t.Errorf("wrong token status = %d, want 409", wrongToken.Code)
	}
	decodeReportError(t, wrongToken, "not_lease_holder")

	crossWorker := env.doWorkerReport(claim.ExecutionID, "logs", otherToken, claim.ClaimToken,
		map[string]any{"logs": []any{map[string]any{
			"client_event_id": "cross", "level": "info", "content": "x",
		}}})
	if crossWorker.Code != http.StatusNotFound {
		t.Errorf("cross worker status = %d, want 404", crossWorker.Code)
	}

	batch := make([]map[string]any, 101)
	for index := range batch {
		batch[index] = map[string]any{
			"client_event_id": "batch-" + string(rune('a'+index%26)) + "-" + string(rune('a'+index/26)),
			"level":           "info",
			"content":         "x",
		}
	}
	tooMany := env.doWorkerReport(claim.ExecutionID, "logs", workerToken, claim.ClaimToken,
		map[string]any{"logs": batch})
	if tooMany.Code != http.StatusBadRequest {
		t.Errorf("too many logs status = %d, want 400", tooMany.Code)
	}
}

func TestWorkerLogsReportDisabledWorkerHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "logs-disabled", env.projectPath("logs-disabled"))
	env.seedTask(t, project.ID, "task-logs-disabled", "")
	workerID, workerToken := env.pairWorker(t, "logs-disabled-worker")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}

	if recorder := env.do(t, http.MethodPost, "/api/v1/workers/"+workerID+"/disable", nil); recorder.Code != http.StatusOK {
		t.Fatalf("disable status = %d", recorder.Code)
	}
	recorder := env.doWorkerReport(claim.ExecutionID, "logs", workerToken, claim.ClaimToken,
		map[string]any{"logs": []any{map[string]any{
			"client_event_id": "disabled", "level": "info", "content": "x",
		}}})
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("disabled worker logs status = %d, want 401", recorder.Code)
	}
}

func TestWorkerStepsReportHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "steps-exec", env.projectPath("steps-exec"))
	env.seedTask(t, project.ID, "task-steps", "")
	_, workerToken := env.pairWorker(t, "steps-worker")
	_, otherToken := env.pairWorker(t, "steps-other")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}

	created := env.doWorkerReport(claim.ExecutionID, "steps", workerToken, claim.ClaimToken,
		map[string]any{"step_index": 1, "step_name": "分析项目", "status": "running"})
	if created.Code != http.StatusOK {
		t.Fatalf("create step status = %d, body = %s", created.Code, created.Body.String())
	}
	var step struct {
		StepIndex  int     `json:"step_index"`
		Status     string  `json:"status"`
		Created    bool    `json:"created"`
		StartedAt  *string `json:"started_at"`
		FinishedAt *string `json:"finished_at"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &step); err != nil {
		t.Fatalf("decode step: %v", err)
	}
	if !step.Created || step.StartedAt == nil || step.FinishedAt != nil {
		t.Fatalf("created step = %+v", step)
	}

	completed := env.doWorkerReport(claim.ExecutionID, "steps", workerToken, claim.ClaimToken,
		map[string]any{"step_index": 1, "step_name": "分析项目", "status": "completed", "result": "ok"})
	if completed.Code != http.StatusOK {
		t.Fatalf("complete step status = %d", completed.Code)
	}
	if err := json.Unmarshal(completed.Body.Bytes(), &step); err != nil {
		t.Fatalf("decode completed: %v", err)
	}
	if step.Created || step.FinishedAt == nil {
		t.Errorf("completed step = %+v", step)
	}

	repeat := env.doWorkerReport(claim.ExecutionID, "steps", workerToken, claim.ClaimToken,
		map[string]any{"step_index": 1, "step_name": "分析项目", "status": "completed"})
	if repeat.Code != http.StatusConflict {
		t.Fatalf("terminal repeat status = %d", repeat.Code)
	}
	decodeReportError(t, repeat, "invalid_transition")

	invalid := env.doWorkerReport(claim.ExecutionID, "steps", workerToken, claim.ClaimToken,
		map[string]any{"step_index": 2, "step_name": "x", "status": "done"})
	if invalid.Code != http.StatusBadRequest {
		t.Errorf("invalid step status = %d, want 400", invalid.Code)
	}

	crossWorker := env.doWorkerReport(claim.ExecutionID, "steps", otherToken, claim.ClaimToken,
		map[string]any{"step_index": 2, "step_name": "x", "status": "running"})
	if crossWorker.Code != http.StatusNotFound {
		t.Errorf("cross worker step status = %d, want 404", crossWorker.Code)
	}

	queryPath := "/api/v1/projects/" + project.ID + "/tasks/task-steps/executions/" +
		claim.ExecutionID + "/steps"
	query := env.do(t, http.MethodGet, queryPath, nil)
	if query.Code != http.StatusOK || !strings.Contains(query.Body.String(), "分析项目") {
		t.Errorf("query steps status = %d, body = %s", query.Code, query.Body.String())
	}
}

func TestWorkerCommandsReportHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "commands-exec", env.projectPath("commands-exec"))
	env.seedTask(t, project.ID, "task-commands", "")
	_, workerToken := env.pairWorker(t, "commands-worker")
	_, otherToken := env.pairWorker(t, "commands-other")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}

	body := map[string]any{
		"client_event_id": "cmd-1",
		"tool":            "shell",
		"command":         "go test ./... sk-abcdefghijklmnop",
		"output_excerpt":  "ok",
		"exit_code":       0,
	}
	created := env.doWorkerReport(claim.ExecutionID, "commands", workerToken, claim.ClaimToken, body)
	if created.Code != http.StatusOK {
		t.Fatalf("command status = %d, body = %s", created.Code, created.Body.String())
	}
	var result struct {
		CommandSeq int  `json:"command_seq"`
		Created    bool `json:"created"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode command: %v", err)
	}
	if !result.Created || result.CommandSeq != 1 {
		t.Fatalf("command result = %+v", result)
	}

	replay := env.doWorkerReport(claim.ExecutionID, "commands", workerToken, claim.ClaimToken, body)
	if replay.Code != http.StatusOK {
		t.Fatalf("replay status = %d", replay.Code)
	}
	if err := json.Unmarshal(replay.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode replay: %v", err)
	}
	if result.Created || result.CommandSeq != 1 {
		t.Errorf("replay result = %+v", result)
	}

	changed := map[string]any{
		"client_event_id": "cmd-1", "tool": "shell", "command": "different",
	}
	conflict := env.doWorkerReport(claim.ExecutionID, "commands", workerToken, claim.ClaimToken, changed)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("command conflict status = %d", conflict.Code)
	}
	decodeReportError(t, conflict, "idempotency_conflict")

	approvalSpoof := env.doWorkerReport(claim.ExecutionID, "commands", workerToken, claim.ClaimToken,
		map[string]any{
			"client_event_id": "cmd-2", "tool": "shell", "command": "x",
			"approval_id": "fake-approval", "decision": "approved",
		})
	if approvalSpoof.Code != http.StatusBadRequest {
		t.Errorf("approval spoof status = %d, want 400", approvalSpoof.Code)
	}

	invalidExit := env.doWorkerReport(claim.ExecutionID, "commands", workerToken, claim.ClaimToken,
		map[string]any{
			"client_event_id": "cmd-3", "tool": "shell", "command": "x", "exit_code": 999,
		})
	if invalidExit.Code != http.StatusBadRequest {
		t.Errorf("invalid exit_code status = %d, want 400", invalidExit.Code)
	}

	crossWorker := env.doWorkerReport(claim.ExecutionID, "commands", otherToken, claim.ClaimToken,
		body)
	if crossWorker.Code != http.StatusNotFound {
		t.Errorf("cross worker command status = %d, want 404", crossWorker.Code)
	}

	queryPath := "/api/v1/projects/" + project.ID + "/tasks/task-commands/executions/" +
		claim.ExecutionID + "/commands"
	query := env.do(t, http.MethodGet, queryPath, nil)
	if query.Code != http.StatusOK {
		t.Fatalf("query commands status = %d", query.Code)
	}
	if strings.Contains(query.Body.String(), "working_directory") {
		t.Errorf("query command leaked working_directory: %s", query.Body.String())
	}
	if strings.Contains(query.Body.String(), "sk-abcdefghijklmnop") {
		t.Errorf("query command leaked secret: %s", query.Body.String())
	}
	if !strings.Contains(query.Body.String(), `"approval_id":null`) ||
		!strings.Contains(query.Body.String(), `"decision":"allowed"`) {
		t.Errorf("query command fields = %s", query.Body.String())
	}
}

func TestWorkerLogsReportConcurrentHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "logs-race", env.projectPath("logs-race"))
	env.seedTask(t, project.ID, "task-logs-race", "")
	_, workerToken := env.pairWorker(t, "logs-race-worker")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}

	const goroutines = 4
	const perGoroutine = 5
	var waitGroup sync.WaitGroup
	recorders := make([]*httptest.ResponseRecorder, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			logs := make([]map[string]any, perGoroutine)
			for offset := range logs {
				logs[offset] = map[string]any{
					"client_event_id": "race-" + string(rune('a'+slot)) + "-" + string(rune('a'+offset)),
					"level":           "info",
					"content":         "concurrent",
				}
			}
			recorders[slot] = env.doWorkerReport(
				claim.ExecutionID, "logs", workerToken, claim.ClaimToken,
				map[string]any{"logs": logs})
		}(index)
	}
	waitGroup.Wait()

	for index, recorder := range recorders {
		if recorder.Code != http.StatusOK {
			t.Fatalf("concurrent logs %d status = %d, body = %s",
				index, recorder.Code, recorder.Body.String())
		}
	}

	var count, distinct int
	if err := env.db.QueryRow(`
		SELECT COUNT(*), COUNT(DISTINCT seq) FROM task_logs WHERE execution_id = ?`,
		claim.ExecutionID).Scan(&count, &distinct); err != nil {
		t.Fatalf("count logs: %v", err)
	}
	if count != goroutines*perGoroutine || distinct != count {
		t.Errorf("count = %d, distinct seq = %d", count, distinct)
	}
}
