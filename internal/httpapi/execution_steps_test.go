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
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

type stepPayload struct {
	ID          string  `json:"id"`
	ExecutionID string  `json:"execution_id"`
	StepIndex   int     `json:"step_index"`
	StepName    string  `json:"step_name"`
	Status      string  `json:"status"`
	Result      string  `json:"result"`
	StartedAt   *string `json:"started_at"`
	FinishedAt  *string `json:"finished_at"`
}

type stepListPayload struct {
	Items  []stepPayload `json:"items"`
	Total  int           `json:"total"`
	Limit  int           `json:"limit"`
	Offset int           `json:"offset"`
}

func decodeStepList(t *testing.T, recorder *httptest.ResponseRecorder) stepListPayload {
	t.Helper()
	var payload stepListPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode steps list %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func (env *apiEnv) ensureClaimAgent(t *testing.T) {
	t.Helper()
	stamp := domain.NowText()
	if _, err := env.db.Exec(`
		INSERT OR IGNORE INTO agents (id, name, status, token_hash, created_at, updated_at)
		VALUES ('agent-1', 'worker-1', 'online', 'hash-1', ?, ?)`, stamp, stamp); err != nil {
		t.Fatalf("ensure agent: %v", err)
	}
}

// setupClaimedExecution 通过 API 建项目/任务，再用执行服务领取，返回三级 ID。
func (env *apiEnv) setupClaimedExecution(
	t *testing.T, name string,
) (projectID, taskID, executionID string) {
	t.Helper()
	project := env.createProject(t, name, env.projectPath(name))
	created := decodeTask(t, env.createTaskForProject(t, project.ID, validTaskBody(map[string]any{
		"title": name + "-task",
	})))

	env.ensureClaimAgent(t)
	claim, err := env.execution.Claim(t.Context(), "agent-1", nil)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim.TaskID != created.ID {
		t.Fatalf("claimed %s, want %s", claim.TaskID, created.ID)
	}
	// P2: approvals require running; advance claimed -> running.
	if err := env.execution.MarkRunning(t.Context(), claim.TaskID, claim.ExecutionID,
		execution.HashClaimToken(claim.ClaimToken)); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	return project.ID, created.ID, claim.ExecutionID
}

func (env *apiEnv) insertStep(
	t *testing.T, taskID, executionID string,
	stepIndex int, stepName, status, result string,
) {
	t.Helper()
	stamp := domain.FormatTime(time.Now().UTC())
	_, err := env.db.Exec(`
		INSERT INTO task_steps
			(id, task_id, execution_id, step_index, step_name, status, result,
			 started_at, finished_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		fmt.Sprintf("step-%s-%d", executionID, stepIndex),
		taskID, executionID, stepIndex, stepName, status, result, stamp, stamp)
	if err != nil {
		t.Fatalf("insert step %d: %v", stepIndex, err)
	}
}

func stepsPath(projectID, taskID, executionID string) string {
	return "/api/v1/projects/" + projectID + "/tasks/" + taskID +
		"/executions/" + executionID + "/steps"
}

func TestListExecutionStepsHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "steps-http")
	env.insertStep(t, taskID, executionID, 1, "read files", "completed", "12 files")

	recorder := env.do(t, http.MethodGet, stepsPath(projectID, taskID, executionID), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	payload := decodeStepList(t, recorder)
	if payload.Total != 2 || len(payload.Items) != 2 {
		t.Fatalf("total = %d, items = %d, want 2", payload.Total, len(payload.Items))
	}
	if payload.Limit != 200 || payload.Offset != 0 {
		t.Errorf("limit/offset = %d/%d, want 200/0", payload.Limit, payload.Offset)
	}
	if payload.Items[0].StepIndex != 0 || payload.Items[0].StepName != "claimed" {
		t.Errorf("step 0 = %+v", payload.Items[0])
	}
	if payload.Items[1].StepIndex != 1 || payload.Items[1].Result != "12 files" {
		t.Errorf("step 1 = %+v", payload.Items[1])
	}
	for _, item := range payload.Items {
		if item.ExecutionID != executionID {
			t.Errorf("execution_id = %q, want %q", item.ExecutionID, executionID)
		}
		if item.StartedAt != nil {
			if _, err := domain.ParseTime(*item.StartedAt); err != nil {
				t.Errorf("started_at not in project format: %v", err)
			}
		}
	}
	if strings.Contains(recorder.Body.String(), `"task_id"`) {
		t.Errorf("response must not include redundant task_id: %s", recorder.Body.String())
	}
}

func TestListExecutionStepsNotFoundLevels(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "steps-404")
	env.insertStep(t, taskID, executionID, 1, "secret-step", "completed", "")

	cases := []struct {
		name      string
		path      string
		errorCode string
	}{
		{
			name:      "project missing",
			path:      stepsPath("missing-project", taskID, executionID),
			errorCode: "project_not_found",
		},
		{
			name:      "task missing",
			path:      stepsPath(projectID, "missing-task", executionID),
			errorCode: "task_not_found",
		},
		{
			name:      "execution missing",
			path:      stepsPath(projectID, taskID, "missing-execution"),
			errorCode: "execution_not_found",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := env.do(t, http.MethodGet, testCase.path, nil)
			if recorder.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404, body = %s", recorder.Code, recorder.Body.String())
			}
			if payload := decodeError(t, recorder); payload.Error.Code != testCase.errorCode {
				t.Fatalf("error code = %q, want %q", payload.Error.Code, testCase.errorCode)
			}
			if strings.Contains(recorder.Body.String(), "secret-step") {
				t.Errorf("error response leaked step data: %s", recorder.Body.String())
			}
		})
	}

	// 另一个任务/执行轮次：不能通过改动 URL 读取
	otherProjectID, otherTaskID, otherExecutionID := env.setupClaimedExecution(t, "steps-other")
	env.insertStep(t, otherTaskID, otherExecutionID, 1, "other-step", "completed", "")

	crossCases := []string{
		stepsPath(projectID, taskID, otherExecutionID),
		stepsPath(projectID, otherTaskID, executionID),
		stepsPath(otherProjectID, taskID, executionID),
	}
	for _, path := range crossCases {
		recorder := env.do(t, http.MethodGet, path, nil)
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", path, recorder.Code)
		}
		payload := decodeError(t, recorder)
		if payload.Error.Code != "task_not_found" && payload.Error.Code != "execution_not_found" {
			t.Fatalf("%s error code = %q", path, payload.Error.Code)
		}
		if strings.Contains(recorder.Body.String(), "other-step") ||
			strings.Contains(recorder.Body.String(), "secret-step") {
			t.Errorf("%s leaked step data: %s", path, recorder.Body.String())
		}
	}
}

func TestListExecutionStepsPaginationHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "steps-page")
	for index := 1; index <= 4; index++ {
		env.insertStep(t, taskID, executionID, index, fmt.Sprintf("step-%d", index), "completed", "")
	}
	basePath := stepsPath(projectID, taskID, executionID)

	page := decodeStepList(t, env.do(t, http.MethodGet, basePath+"?limit=2&offset=1", nil))
	if len(page.Items) != 2 || page.Limit != 2 || page.Offset != 1 || page.Total != 5 {
		t.Fatalf("page = %+v", page)
	}
	if page.Items[0].StepIndex != 1 || page.Items[1].StepIndex != 2 {
		t.Errorf("paged steps = %d, %d", page.Items[0].StepIndex, page.Items[1].StepIndex)
	}

	capped := decodeStepList(t, env.do(t, http.MethodGet, basePath+"?limit=9999", nil))
	if capped.Limit != 500 {
		t.Errorf("limit=9999 should be capped to 500, got %d", capped.Limit)
	}

	negativeOffset := decodeStepList(t, env.do(t, http.MethodGet, basePath+"?offset=-5", nil))
	if negativeOffset.Offset != 0 || len(negativeOffset.Items) != 5 {
		t.Errorf("offset=-5 should normalize to 0, got %+v", negativeOffset)
	}

	pastEnd := decodeStepList(t, env.do(t, http.MethodGet, basePath+"?offset=99", nil))
	if len(pastEnd.Items) != 0 || pastEnd.Total != 5 {
		t.Errorf("offset past end = %+v", pastEnd)
	}
	if !strings.Contains(
		env.do(t, http.MethodGet, basePath+"?offset=99", nil).Body.String(), `"items":[]`) {
		t.Error("empty page items must be an empty array")
	}

	// 未知查询参数遵循现有规范：忽略，不影响结果
	unknown := decodeStepList(t, env.do(t, http.MethodGet, basePath+"?foo=bar", nil))
	if unknown.Total != 5 {
		t.Errorf("unknown query param changed result: %+v", unknown)
	}

	invalidQueries := []string{"?limit=0", "?limit=-1", "?limit=abc", "?offset=abc"}
	for _, query := range invalidQueries {
		recorder := env.do(t, http.MethodGet, basePath+query, nil)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400", query, recorder.Code)
			continue
		}
		if payload := decodeError(t, recorder); payload.Error.Code != "invalid_request" {
			t.Errorf("%s error code = %q", query, payload.Error.Code)
		}
	}
}

func TestListExecutionStepsEmptyHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "steps-empty")
	if _, err := env.db.Exec(
		`DELETE FROM task_steps WHERE execution_id = ?`, executionID); err != nil {
		t.Fatalf("clear steps: %v", err)
	}

	recorder := env.do(t, http.MethodGet, stepsPath(projectID, taskID, executionID), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	payload := decodeStepList(t, recorder)
	if payload.Total != 0 || len(payload.Items) != 0 {
		t.Fatalf("empty payload = %+v", payload)
	}
	if !strings.Contains(recorder.Body.String(), `"items":[]`) {
		t.Errorf("empty items must be []: %s", recorder.Body.String())
	}
}
