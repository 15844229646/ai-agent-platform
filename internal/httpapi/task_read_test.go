package httpapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

type taskExecutionPayload struct {
	ID             string  `json:"id"`
	AttemptNo      int     `json:"attempt_no"`
	AgentID        string  `json:"agent_id"`
	Status         string  `json:"status"`
	Outcome        string  `json:"outcome"`
	Model          string  `json:"model"`
	LeaseExpiresAt string  `json:"lease_expires_at"`
	StartedAt      *string `json:"started_at"`
	HeartbeatAt    *string `json:"heartbeat_at"`
	EndedAt        *string `json:"ended_at"`
	EndReason      string  `json:"end_reason"`
	CreatedAt      string  `json:"created_at"`
	UpdatedAt      string  `json:"updated_at"`
}

type taskReadPayload struct {
	ID                 string                 `json:"id"`
	ProjectID          string                 `json:"project_id"`
	AgentID            *string                `json:"agent_id"`
	CurrentExecutionID *string                `json:"current_execution_id"`
	Title              string                 `json:"title"`
	Description        string                 `json:"description"`
	Priority           int                    `json:"priority"`
	Status             string                 `json:"status"`
	ApprovalMode       string                 `json:"approval_mode"`
	Model              string                 `json:"model"`
	AttemptCount       int                    `json:"attempt_count"`
	MaxAttempts        int                    `json:"max_attempts"`
	ResultSummary      string                 `json:"result_summary"`
	ErrorMessage       string                 `json:"error_message"`
	ErrorCode          string                 `json:"error_code"`
	ReviewNote         string                 `json:"review_note"`
	CancelRequested    bool                   `json:"cancel_requested"`
	CancelRequestedAt  *string                `json:"cancel_requested_at"`
	CancelReason       string                 `json:"cancel_reason"`
	ClaimedAt          *string                `json:"claimed_at"`
	StartedAt          *string                `json:"started_at"`
	FinishedAt         *string                `json:"finished_at"`
	CreatedAt          string                 `json:"created_at"`
	UpdatedAt          string                 `json:"updated_at"`
	Executions         []taskExecutionPayload `json:"executions"`
}

type taskReadListPayload struct {
	Items  []taskReadPayload `json:"items"`
	Total  int               `json:"total"`
	Limit  int               `json:"limit"`
	Offset int               `json:"offset"`
}

func decodeTaskRead(t *testing.T, recorder *httptest.ResponseRecorder) taskReadPayload {
	t.Helper()
	var payload taskReadPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode task detail %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func decodeTaskReadList(t *testing.T, recorder *httptest.ResponseRecorder) taskReadListPayload {
	t.Helper()
	var payload taskReadListPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode task list %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func TestListTasksEmpty(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "empty-tasks", env.projectPath("empty-tasks"))

	recorder := env.do(t, http.MethodGet, "/api/v1/projects/"+project.ID+"/tasks", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	payload := decodeTaskReadList(t, recorder)
	if payload.Total != 0 || len(payload.Items) != 0 {
		t.Errorf("empty list = %+v", payload)
	}
	if payload.Limit != 50 || payload.Offset != 0 {
		t.Errorf("limit/offset = %d/%d, want 50/0", payload.Limit, payload.Offset)
	}
	if !strings.Contains(recorder.Body.String(), `"items":[]`) {
		t.Errorf("items must be an empty array: %s", recorder.Body.String())
	}
}

func TestListTasksSuccessAndOrdering(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "list-tasks", env.projectPath("list-tasks"))

	first := decodeTask(t, env.createTaskForProject(t, project.ID, validTaskBody(map[string]any{
		"title": "first", "priority": 0,
	})))
	second := decodeTask(t, env.createTaskForProject(t, project.ID, validTaskBody(map[string]any{
		"title": "second",
	})))
	third := decodeTask(t, env.createTaskForProject(t, project.ID, validTaskBody(map[string]any{
		"title": "third",
	})))

	stamps := map[string]string{
		first.ID:  domain.FormatTime(time.Now().UTC()),
		second.ID: domain.FormatTime(time.Now().UTC().Add(2 * time.Hour)),
		third.ID:  domain.FormatTime(time.Now().UTC().Add(time.Hour)),
	}
	for taskID, stamp := range stamps {
		if _, err := env.db.Exec(
			`UPDATE tasks SET created_at = ? WHERE id = ?`, stamp, taskID); err != nil {
			t.Fatalf("set created_at: %v", err)
		}
	}

	before := taskRowSnapshot(t, env, first.ID)

	recorder := env.do(t, http.MethodGet, "/api/v1/projects/"+project.ID+"/tasks", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	payload := decodeTaskReadList(t, recorder)
	if payload.Total != 3 || len(payload.Items) != 3 {
		t.Fatalf("total = %d, items = %d", payload.Total, len(payload.Items))
	}
	if payload.Items[0].ID != second.ID || payload.Items[1].ID != third.ID ||
		payload.Items[2].ID != first.ID {
		t.Errorf("unexpected order: %q, %q, %q",
			payload.Items[0].ID, payload.Items[1].ID, payload.Items[2].ID)
	}
	item := payload.Items[0]
	if item.ProjectID != project.ID || item.Title != "second" {
		t.Errorf("unexpected item: %+v", item)
	}
	if item.Status != "pending" || item.AttemptCount != 0 || item.MaxAttempts != 3 {
		t.Errorf("unexpected status/attempts: %+v", item)
	}
	if strings.Contains(recorder.Body.String(), "claim_token") ||
		strings.Contains(recorder.Body.String(), "token_hash") {
		t.Errorf("response must not expose credentials: %s", recorder.Body.String())
	}

	if after := taskRowSnapshot(t, env, first.ID); after != before {
		t.Errorf("list modified task data: before=%q after=%q", before, after)
	}
}

func taskRowSnapshot(t *testing.T, env *apiEnv, taskID string) string {
	t.Helper()
	var snapshot string
	if err := env.db.QueryRow(`
		SELECT status || '|' || updated_at || '|' || attempt_count
		  FROM tasks WHERE id = ?`, taskID).Scan(&snapshot); err != nil {
		t.Fatalf("read task snapshot: %v", err)
	}
	return snapshot
}

func TestListTasksFiltersAndBounds(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "filter-tasks", env.projectPath("filter-tasks"))

	pending := decodeTask(t, env.createTaskForProject(t, project.ID, validTaskBody(map[string]any{
		"title": "pending-task",
	})))
	completed := decodeTask(t, env.createTaskForProject(t, project.ID, validTaskBody(map[string]any{
		"title": "completed-task",
	})))
	if _, err := env.db.Exec(
		`UPDATE tasks SET status = 'completed' WHERE id = ?`, completed.ID); err != nil {
		t.Fatalf("mark completed: %v", err)
	}

	basePath := "/api/v1/projects/" + project.ID + "/tasks"

	pendingList := decodeTaskReadList(t, env.do(t, http.MethodGet, basePath+"?status=pending", nil))
	if pendingList.Total != 1 || pendingList.Items[0].ID != pending.ID {
		t.Errorf("pending filter = %+v", pendingList)
	}

	completedList := decodeTaskReadList(t, env.do(t, http.MethodGet, basePath+"?status=completed", nil))
	if completedList.Total != 1 || completedList.Items[0].ID != completed.ID {
		t.Errorf("completed filter = %+v", completedList)
	}

	firstPage := decodeTaskReadList(t, env.do(t, http.MethodGet, basePath+"?limit=1", nil))
	if len(firstPage.Items) != 1 || firstPage.Limit != 1 || firstPage.Total != 2 {
		t.Errorf("limit=1 page = %+v", firstPage)
	}
	secondPage := decodeTaskReadList(t, env.do(t, http.MethodGet, basePath+"?limit=1&offset=1", nil))
	if len(secondPage.Items) != 1 || secondPage.Items[0].ID == firstPage.Items[0].ID {
		t.Errorf("offset page = %+v", secondPage)
	}

	capped := decodeTaskReadList(t, env.do(t, http.MethodGet, basePath+"?limit=999", nil))
	if capped.Limit != 200 {
		t.Errorf("limit=999 should be capped to 200, got %d", capped.Limit)
	}

	pastEnd := decodeTaskReadList(t, env.do(t, http.MethodGet, basePath+"?offset=999", nil))
	if len(pastEnd.Items) != 0 || pastEnd.Total != 2 {
		t.Errorf("offset past end = %+v", pastEnd)
	}

	invalidQueries := []string{
		"?status=deleted",
		"?limit=0",
		"?limit=-1",
		"?limit=abc",
		"?offset=-1",
		"?offset=abc",
	}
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

func TestListTasksProjectNotFound(t *testing.T) {
	env := newAPIEnv(t)

	recorder := env.do(t, http.MethodGet, "/api/v1/projects/no-such-project/tasks", nil)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
	if payload := decodeError(t, recorder); payload.Error.Code != "project_not_found" {
		t.Fatalf("error code = %q", payload.Error.Code)
	}
}

func TestReadTasksOfInactiveProjects(t *testing.T) {
	t.Run("archived", func(t *testing.T) {
		env := newAPIEnv(t)
		project := env.createProject(t, "archived-read", env.projectPath("archived-read"))
		created := decodeTask(t, env.createTaskForProject(t, project.ID, validTaskBody(nil)))

		if recorder := env.do(t, http.MethodDelete, "/api/v1/projects/"+project.ID, nil); recorder.Code != http.StatusOK {
			t.Fatalf("archive status = %d", recorder.Code)
		}

		list := decodeTaskReadList(t, env.do(t, http.MethodGet,
			"/api/v1/projects/"+project.ID+"/tasks", nil))
		if list.Total != 1 || list.Items[0].ID != created.ID {
			t.Errorf("archived project list = %+v", list)
		}
		detail := decodeTaskRead(t, env.do(t, http.MethodGet,
			"/api/v1/projects/"+project.ID+"/tasks/"+created.ID, nil))
		if detail.ID != created.ID {
			t.Errorf("archived project detail = %+v", detail)
		}
	})

	t.Run("paused", func(t *testing.T) {
		env := newAPIEnv(t)
		project := env.createProject(t, "paused-read", env.projectPath("paused-read"))
		created := decodeTask(t, env.createTaskForProject(t, project.ID, validTaskBody(nil)))

		if recorder := env.do(t, http.MethodPatch, "/api/v1/projects/"+project.ID,
			map[string]any{"status": "paused"}); recorder.Code != http.StatusOK {
			t.Fatalf("pause status = %d", recorder.Code)
		}

		list := decodeTaskReadList(t, env.do(t, http.MethodGet,
			"/api/v1/projects/"+project.ID+"/tasks", nil))
		if list.Total != 1 || list.Items[0].ID != created.ID {
			t.Errorf("paused project list = %+v", list)
		}
	})
}

func TestGetTaskDetail(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "task-detail", env.projectPath("task-detail"))
	created := decodeTask(t, env.createTaskForProject(t, project.ID, validTaskBody(map[string]any{
		"title": "detail-title", "priority": 0, "model": "provider/model",
	})))

	recorder := env.do(t, http.MethodGet,
		"/api/v1/projects/"+project.ID+"/tasks/"+created.ID, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	detail := decodeTaskRead(t, recorder)
	if detail.ID != created.ID || detail.ProjectID != project.ID {
		t.Errorf("identity mismatch: %+v", detail)
	}
	if detail.Title != "detail-title" || detail.Priority != 0 || detail.Model != "provider/model" {
		t.Errorf("field mismatch: %+v", detail)
	}
	if detail.Status != "pending" || detail.AttemptCount != 0 {
		t.Errorf("status/attempt mismatch: %+v", detail)
	}
	if detail.AgentID != nil || detail.CurrentExecutionID != nil {
		t.Errorf("unclaimed task must have null agent/execution: %+v", detail)
	}
	if detail.Executions == nil || len(detail.Executions) != 0 {
		t.Errorf("executions should be an empty array: %+v", detail.Executions)
	}
	if !strings.Contains(recorder.Body.String(), `"executions":[]`) {
		t.Errorf("executions must be an empty array: %s", recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "claim_token") ||
		strings.Contains(recorder.Body.String(), "token_hash") {
		t.Errorf("response must not expose credentials: %s", recorder.Body.String())
	}
}

func TestGetTaskNotFound(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "notfound-project", env.projectPath("notfound-project"))
	otherProject := env.createProject(t, "other-notfound", env.projectPath("other-notfound"))
	created := decodeTask(t, env.createTaskForProject(t, project.ID, validTaskBody(map[string]any{
		"title": "cross-project-secret-title",
	})))

	missingProject := env.do(t, http.MethodGet,
		"/api/v1/projects/no-such-project/tasks/"+created.ID, nil)
	if missingProject.Code != http.StatusNotFound {
		t.Fatalf("missing project status = %d", missingProject.Code)
	}
	if payload := decodeError(t, missingProject); payload.Error.Code != "project_not_found" {
		t.Fatalf("error code = %q", payload.Error.Code)
	}

	missingTask := env.do(t, http.MethodGet,
		"/api/v1/projects/"+project.ID+"/tasks/no-such-task", nil)
	if missingTask.Code != http.StatusNotFound {
		t.Fatalf("missing task status = %d", missingTask.Code)
	}
	if payload := decodeError(t, missingTask); payload.Error.Code != "task_not_found" {
		t.Fatalf("error code = %q", payload.Error.Code)
	}

	crossProject := env.do(t, http.MethodGet,
		"/api/v1/projects/"+otherProject.ID+"/tasks/"+created.ID, nil)
	if crossProject.Code != http.StatusNotFound {
		t.Fatalf("cross-project status = %d, want 404", crossProject.Code)
	}
	if payload := decodeError(t, crossProject); payload.Error.Code != "task_not_found" {
		t.Fatalf("cross-project error code = %q", payload.Error.Code)
	}
	if strings.Contains(crossProject.Body.String(), "cross-project-secret-title") {
		t.Errorf("cross-project response leaked task data: %s", crossProject.Body.String())
	}
}

func TestGetTaskDetailWithExecutionsHidesToken(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "execution-detail", env.projectPath("execution-detail"))
	created := decodeTask(t, env.createTaskForProject(t, project.ID, validTaskBody(nil)))

	stamp := domain.NowText()
	if _, err := env.db.Exec(`
		INSERT INTO agents (id, name, status, token_hash, created_at, updated_at)
		VALUES ('agent-1', 'worker-1', 'online', 'hash-1', ?, ?)`, stamp, stamp); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	claim, err := env.execution.Claim(t.Context(), "agent-1", nil)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}

	recorder := env.do(t, http.MethodGet,
		"/api/v1/projects/"+project.ID+"/tasks/"+created.ID, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	detail := decodeTaskRead(t, recorder)
	if len(detail.Executions) != 1 {
		t.Fatalf("executions = %d, want 1", len(detail.Executions))
	}
	if detail.Executions[0].ID != claim.ExecutionID || detail.Executions[0].AttemptNo != 1 {
		t.Errorf("execution = %+v", detail.Executions[0])
	}
	if detail.Executions[0].Status != "active" {
		t.Errorf("execution status = %q, want active", detail.Executions[0].Status)
	}

	body := recorder.Body.String()
	if strings.Contains(body, claim.ClaimToken) {
		t.Error("response leaked plaintext claim token")
	}
	if strings.Contains(body, execution.HashClaimToken(claim.ClaimToken)) {
		t.Error("response leaked claim token hash")
	}
	if strings.Contains(body, "claim_token") {
		t.Error("response contains claim_token field")
	}
}

// Host/Origin guard 对新增的只读接口同样生效。
func TestTaskReadRejectsForeignHost(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "guard-project", env.projectPath("guard-project"))

	request := httptest.NewRequest(http.MethodGet,
		"http://evil.example/api/v1/projects/"+project.ID+"/tasks", nil)
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", recorder.Code)
	}
	if payload := decodeError(t, recorder); payload.Error.Code != "origin_forbidden" {
		t.Fatalf("error code = %q, want origin_forbidden", payload.Error.Code)
	}
}
