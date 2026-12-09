package httpapi_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

type taskPayload struct {
	ID           string `json:"id"`
	ProjectID    string `json:"project_id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	Priority     int    `json:"priority"`
	Status       string `json:"status"`
	ApprovalMode string `json:"approval_mode"`
	Model        string `json:"model"`
	AttemptCount int    `json:"attempt_count"`
	MaxAttempts  int    `json:"max_attempts"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
}

func decodeTask(t *testing.T, recorder *httptest.ResponseRecorder) taskPayload {
	t.Helper()
	var payload taskPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode task response %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func (env *apiEnv) createTaskForProject(
	t *testing.T, projectID string, body any,
) *httptest.ResponseRecorder {
	t.Helper()
	return env.do(t, http.MethodPost, "/api/v1/projects/"+projectID+"/tasks", body)
}

func (env *apiEnv) countTasksForProject(t *testing.T, projectID string) int {
	t.Helper()
	var total int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM tasks WHERE project_id = ?`, projectID).Scan(&total); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	return total
}

func validTaskBody(overrides map[string]any) map[string]any {
	body := map[string]any{
		"title":       "实现用户登录功能",
		"description": "完成登录页面、接口和相关测试",
	}
	for key, value := range overrides {
		body[key] = value
	}
	return body
}

func TestCreateTaskSuccess(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "task-project", env.projectPath("task-project"))

	recorder := env.createTaskForProject(t, project.ID, validTaskBody(map[string]any{
		"priority":      0,
		"model":         "provider/model",
		"max_attempts":  2,
		"approval_mode": "interactive",
	}))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}

	payload := decodeTask(t, recorder)
	if payload.ID == "" || len(payload.ID) != 36 {
		t.Errorf("id = %q, want UUIDv7", payload.ID)
	}
	if payload.ProjectID != project.ID {
		t.Errorf("project_id = %q, want %q", payload.ProjectID, project.ID)
	}
	if payload.Title != "实现用户登录功能" {
		t.Errorf("title = %q", payload.Title)
	}
	if payload.Status != "pending" {
		t.Errorf("status = %q, want pending", payload.Status)
	}
	// 显式 priority=0 必须保留为 0，不能被默认值 50 覆盖
	if payload.Priority != 0 {
		t.Errorf("priority = %d, want 0", payload.Priority)
	}
	if payload.MaxAttempts != 2 || payload.AttemptCount != 0 {
		t.Errorf("max_attempts/attempt_count = %d/%d", payload.MaxAttempts, payload.AttemptCount)
	}
	if payload.ApprovalMode != "interactive" || payload.Model != "provider/model" {
		t.Errorf("approval_mode/model = %q/%q", payload.ApprovalMode, payload.Model)
	}
	if payload.CreatedAt == "" || payload.UpdatedAt == "" {
		t.Error("timestamps must be present")
	}
	if strings.Contains(recorder.Body.String(), "claim_token") ||
		strings.Contains(recorder.Body.String(), "token") ||
		strings.Contains(recorder.Body.String(), "agent_id") {
		t.Errorf("response must not contain internal credentials: %s", recorder.Body.String())
	}

	var status string
	var priority, attemptCount int
	if err := env.db.QueryRow(`
		SELECT status, priority, attempt_count FROM tasks WHERE id = ?`, payload.ID).
		Scan(&status, &priority, &attemptCount); err != nil {
		t.Fatalf("read created task: %v", err)
	}
	if status != "pending" || priority != 0 || attemptCount != 0 {
		t.Errorf("stored task = %s/%d/%d, want pending/0/0", status, priority, attemptCount)
	}

	var executionTotal int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM task_executions WHERE task_id = ?`, payload.ID).
		Scan(&executionTotal); err != nil {
		t.Fatalf("count executions: %v", err)
	}
	if executionTotal != 0 {
		t.Errorf("executions = %d, want 0", executionTotal)
	}
}

func TestCreateTaskUnknownProject(t *testing.T) {
	env := newAPIEnv(t)

	recorder := env.createTaskForProject(t, "no-such-project", validTaskBody(nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
	if payload := decodeError(t, recorder); payload.Error.Code != "project_not_found" {
		t.Fatalf("error code = %q, want project_not_found", payload.Error.Code)
	}
}

func TestCreateTaskInactiveProject(t *testing.T) {
	env := newAPIEnv(t)

	pausedProject := env.createProject(t, "paused-project", env.projectPath("paused-project"))
	if recorder := env.do(t, http.MethodPatch, "/api/v1/projects/"+pausedProject.ID,
		map[string]any{"status": "paused"}); recorder.Code != http.StatusOK {
		t.Fatalf("pause project status = %d", recorder.Code)
	}

	archivedProject := env.createProject(t, "archived-project", env.projectPath("archived-project"))
	if recorder := env.do(t, http.MethodDelete, "/api/v1/projects/"+archivedProject.ID,
		nil); recorder.Code != http.StatusOK {
		t.Fatalf("archive project status = %d", recorder.Code)
	}

	for name, projectID := range map[string]string{
		"paused":   pausedProject.ID,
		"archived": archivedProject.ID,
	} {
		t.Run(name, func(t *testing.T) {
			recorder := env.createTaskForProject(t, projectID, validTaskBody(nil))
			if recorder.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409, body = %s", recorder.Code, recorder.Body.String())
			}
			if payload := decodeError(t, recorder); payload.Error.Code != "project_status_conflict" {
				t.Fatalf("error code = %q, want project_status_conflict", payload.Error.Code)
			}
			if total := env.countTasksForProject(t, projectID); total != 0 {
				t.Fatalf("tasks = %d, want 0", total)
			}
		})
	}
}

func TestCreateTaskRejectsInvalidRequests(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "invalid-task-project", env.projectPath("invalid-task-project"))

	cases := []struct {
		name         string
		body         any
		expectedCode int
		expectedErr  string
	}{
		{"malformed json", `{"title":`, http.StatusBadRequest, "invalid_json"},
		{"empty body", "", http.StatusBadRequest, "invalid_json"},
		{"unknown field project_id", validTaskBody(map[string]any{"project_id": "other"}), http.StatusBadRequest, "invalid_request"},
		{"unknown field task_id", validTaskBody(map[string]any{"task_id": "x"}), http.StatusBadRequest, "invalid_request"},
		{"unknown field status", validTaskBody(map[string]any{"status": "completed"}), http.StatusBadRequest, "invalid_request"},
		{"unknown field attempt_count", validTaskBody(map[string]any{"attempt_count": 5}), http.StatusBadRequest, "invalid_request"},
		{"unknown field agent_id", validTaskBody(map[string]any{"agent_id": "a"}), http.StatusBadRequest, "invalid_request"},
		{"unknown field current_execution_id", validTaskBody(map[string]any{"current_execution_id": "e"}), http.StatusBadRequest, "invalid_request"},
		{"unknown field claim_token", validTaskBody(map[string]any{"claim_token": "ct_x"}), http.StatusBadRequest, "invalid_request"},
		{"unknown field execution_id", validTaskBody(map[string]any{"execution_id": "e"}), http.StatusBadRequest, "invalid_request"},
		{"wrong title type", validTaskBody(map[string]any{"title": 123}), http.StatusBadRequest, "invalid_request"},
		{"empty title", validTaskBody(map[string]any{"title": "   "}), http.StatusBadRequest, "invalid_request"},
		{"empty description", validTaskBody(map[string]any{"description": "  "}), http.StatusBadRequest, "invalid_request"},
		{"priority too high", validTaskBody(map[string]any{"priority": 200}), http.StatusBadRequest, "invalid_request"},
		{"priority negative", validTaskBody(map[string]any{"priority": -1}), http.StatusBadRequest, "invalid_request"},
		{"max attempts zero", validTaskBody(map[string]any{"max_attempts": 0}), http.StatusBadRequest, "invalid_request"},
		{"bad approval mode", validTaskBody(map[string]any{"approval_mode": "whatever"}), http.StatusBadRequest, "invalid_request"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := env.createTaskForProject(t, project.ID, testCase.body)
			if recorder.Code != testCase.expectedCode {
				t.Fatalf("status = %d, want %d, body = %s",
					recorder.Code, testCase.expectedCode, recorder.Body.String())
			}
			if payload := decodeError(t, recorder); payload.Error.Code != testCase.expectedErr {
				t.Fatalf("error code = %q, want %q", payload.Error.Code, testCase.expectedErr)
			}
		})
	}

	if total := env.countTasksForProject(t, project.ID); total != 0 {
		t.Fatalf("invalid requests created %d tasks", total)
	}
}

// 请求体里的 project_id 不能覆盖 URL：未知字段直接 400，两个项目都不能多出任务。
func TestCreateTaskProjectIDCannotOverrideURL(t *testing.T) {
	env := newAPIEnv(t)
	urlProject := env.createProject(t, "url-project", env.projectPath("url-project"))
	bodyProject := env.createProject(t, "body-project", env.projectPath("body-project"))

	recorder := env.createTaskForProject(t, urlProject.ID, validTaskBody(map[string]any{
		"project_id": bodyProject.ID,
	}))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body = %s", recorder.Code, recorder.Body.String())
	}

	if total := env.countTasksForProject(t, urlProject.ID); total != 0 {
		t.Errorf("tasks under url project = %d, want 0", total)
	}
	if total := env.countTasksForProject(t, bodyProject.ID); total != 0 {
		t.Errorf("tasks under body project = %d, want 0", total)
	}
}

func TestCreatedTaskCannotBeClaimedAfterArchive(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "archive-task-project", env.projectPath("archive-task-project"))

	recorder := env.createTaskForProject(t, project.ID, validTaskBody(nil))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create task status = %d", recorder.Code)
	}
	created := decodeTask(t, recorder)

	if recorder := env.do(t, http.MethodDelete, "/api/v1/projects/"+project.ID,
		nil); recorder.Code != http.StatusOK {
		t.Fatalf("archive project status = %d", recorder.Code)
	}

	if _, err := env.execution.Claim(t.Context(), "agent-1", nil); !errors.Is(err, domain.ErrNoTaskAvailable) {
		t.Fatalf("claim after archive = %v, want ErrNoTaskAvailable", err)
	}

	var status string
	if err := env.db.QueryRow(
		`SELECT status FROM tasks WHERE id = ?`, created.ID).Scan(&status); err != nil {
		t.Fatalf("read task: %v", err)
	}
	if status != "pending" {
		t.Errorf("task status = %q, want pending（归档不改任务状态）", status)
	}
}

func TestConcurrentCreateTasksOverHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "concurrent-tasks", env.projectPath("concurrent-tasks"))

	const goroutines = 5
	var waitGroup sync.WaitGroup
	codes := make([]int, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			body, err := json.Marshal(validTaskBody(map[string]any{
				"title": "task-" + string(rune('a'+slot)),
			}))
			if err != nil {
				codes[slot] = -1
				return
			}
			codes[slot] = env.doRaw(http.MethodPost,
				"/api/v1/projects/"+project.ID+"/tasks", body).Code
		}(index)
	}
	waitGroup.Wait()

	for index, code := range codes {
		if code != http.StatusCreated {
			t.Fatalf("concurrent create %d status = %d, want 201", index, code)
		}
	}
	if total := env.countTasksForProject(t, project.ID); total != goroutines {
		t.Fatalf("tasks = %d, want %d", total, goroutines)
	}
}
