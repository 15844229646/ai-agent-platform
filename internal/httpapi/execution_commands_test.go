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

type commandPayload struct {
	ID            string  `json:"id"`
	ExecutionID   string  `json:"execution_id"`
	CommandSeq    int     `json:"command_seq"`
	Tool          string  `json:"tool"`
	Command       string  `json:"command"`
	ExitCode      *int    `json:"exit_code"`
	OutputExcerpt string  `json:"output_excerpt"`
	StartedAt     *string `json:"started_at"`
	FinishedAt    *string `json:"finished_at"`
	ApprovalID    *string `json:"approval_id"`
	Decision      string  `json:"decision"`
	CreatedAt     string  `json:"created_at"`
}

type commandListPayload struct {
	Items  []commandPayload `json:"items"`
	Total  int              `json:"total"`
	Limit  int              `json:"limit"`
	Offset int              `json:"offset"`
}

func decodeCommandList(t *testing.T, recorder *httptest.ResponseRecorder) commandListPayload {
	t.Helper()
	var payload commandListPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode commands list %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func (env *apiEnv) insertCommand(
	t *testing.T, taskID, executionID string,
	commandSeq int, command, outputExcerpt string, approvalID *string,
) {
	t.Helper()
	stamp := domain.FormatTime(time.Now().UTC())
	var approvalValue any
	if approvalID != nil {
		approvalValue = *approvalID
	}
	_, err := env.db.Exec(`
		INSERT INTO task_commands
			(id, task_id, execution_id, command_seq, tool, command,
			 working_directory, exit_code, output_excerpt,
			 started_at, finished_at, approval_id, decision, created_at)
		VALUES (?, ?, ?, ?, 'shell', ?, 'C:/Users/secret-user/project', 0, ?, ?, ?, ?, 'approved', ?)`,
		fmt.Sprintf("cmd-%s-%d", executionID, commandSeq),
		taskID, executionID, commandSeq, command, outputExcerpt,
		stamp, stamp, approvalValue, stamp)
	if err != nil {
		t.Fatalf("insert command seq=%d: %v", commandSeq, err)
	}
}

func commandsPath(projectID, taskID, executionID string) string {
	return "/api/v1/projects/" + projectID + "/tasks/" + taskID +
		"/executions/" + executionID + "/commands"
}

func TestListExecutionCommandsHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "commands-http")
	env.insertCommand(t, taskID, executionID, 2, "go test ./...", "ok", nil)
	env.insertCommand(t, taskID, executionID, 1, "git status", "clean", nil)
	env.insertCommand(t, taskID, executionID, 3, "git diff", "diff --git", nil)

	recorder := env.do(t, http.MethodGet, commandsPath(projectID, taskID, executionID), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	payload := decodeCommandList(t, recorder)
	if payload.Total != 3 || len(payload.Items) != 3 {
		t.Fatalf("total = %d, items = %d", payload.Total, len(payload.Items))
	}
	if payload.Limit != 200 || payload.Offset != 0 {
		t.Errorf("limit/offset = %d/%d, want 200/0", payload.Limit, payload.Offset)
	}
	for index, item := range payload.Items {
		if item.CommandSeq != index+1 {
			t.Errorf("item[%d].command_seq = %d", index, item.CommandSeq)
		}
		if item.ExecutionID != executionID {
			t.Errorf("item[%d].execution_id = %q", index, item.ExecutionID)
		}
		if item.Tool != "shell" || item.Decision != "approved" {
			t.Errorf("item[%d] tool/decision = %q/%q", index, item.Tool, item.Decision)
		}
		if item.ExitCode == nil || *item.ExitCode != 0 {
			t.Errorf("item[%d].exit_code = %v", index, item.ExitCode)
		}
		if item.ApprovalID != nil {
			t.Errorf("item[%d].approval_id = %v, want null", index, *item.ApprovalID)
		}
		if _, err := domain.ParseTime(item.CreatedAt); err != nil {
			t.Errorf("created_at not in project format: %v", err)
		}
	}

	body := recorder.Body.String()
	if strings.Contains(body, `"task_id"`) {
		t.Errorf("response must not include task_id: %s", body)
	}
	if strings.Contains(body, "working_directory") || strings.Contains(body, "secret-user") {
		t.Errorf("response must not expose working directory: %s", body)
	}
}

func TestListExecutionCommandsPaginationHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "commands-page")
	for seq := 1; seq <= 5; seq++ {
		env.insertCommand(t, taskID, executionID, seq, fmt.Sprintf("command-%d", seq), "", nil)
	}
	basePath := commandsPath(projectID, taskID, executionID)

	page := decodeCommandList(t, env.do(t, http.MethodGet, basePath+"?limit=2&offset=1", nil))
	if len(page.Items) != 2 || page.Total != 5 || page.Limit != 2 || page.Offset != 1 {
		t.Fatalf("page = %+v", page)
	}
	if page.Items[0].CommandSeq != 2 || page.Items[1].CommandSeq != 3 {
		t.Errorf("page order: %d, %d", page.Items[0].CommandSeq, page.Items[1].CommandSeq)
	}

	capped := decodeCommandList(t, env.do(t, http.MethodGet, basePath+"?limit=9999", nil))
	if capped.Limit != 500 {
		t.Errorf("limit=9999 should be capped to 500, got %d", capped.Limit)
	}

	negativeOffset := decodeCommandList(t, env.do(t, http.MethodGet, basePath+"?offset=-5", nil))
	if negativeOffset.Offset != 0 || len(negativeOffset.Items) != 5 {
		t.Errorf("offset=-5 should normalize to 0: %+v", negativeOffset)
	}

	pastEnd := decodeCommandList(t, env.do(t, http.MethodGet, basePath+"?offset=99", nil))
	if len(pastEnd.Items) != 0 || pastEnd.Total != 5 {
		t.Errorf("offset past end = %+v", pastEnd)
	}

	unknown := decodeCommandList(t, env.do(t, http.MethodGet, basePath+"?foo=bar", nil))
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

func TestListExecutionCommandsNotFoundLevels(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "commands-404")
	env.insertCommand(t, taskID, executionID, 1, "secret-command", "secret-output", nil)

	cases := []struct {
		name      string
		path      string
		errorCode string
	}{
		{"project missing", commandsPath("missing-project", taskID, executionID), "project_not_found"},
		{"task missing", commandsPath(projectID, "missing-task", executionID), "task_not_found"},
		{"execution missing", commandsPath(projectID, taskID, "missing-execution"), "execution_not_found"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := env.do(t, http.MethodGet, testCase.path, nil)
			if recorder.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", recorder.Code)
			}
			if payload := decodeError(t, recorder); payload.Error.Code != testCase.errorCode {
				t.Fatalf("error code = %q, want %q", payload.Error.Code, testCase.errorCode)
			}
			if strings.Contains(recorder.Body.String(), "secret-command") ||
				strings.Contains(recorder.Body.String(), "secret-output") {
				t.Errorf("error response leaked command data: %s", recorder.Body.String())
			}
		})
	}

	otherProjectID, otherTaskID, otherExecutionID := env.setupClaimedExecution(t, "commands-other")
	env.insertCommand(t, otherTaskID, otherExecutionID, 1, "other-command", "other-output", nil)

	crossPaths := []string{
		commandsPath(projectID, taskID, otherExecutionID),
		commandsPath(projectID, otherTaskID, executionID),
		commandsPath(otherProjectID, taskID, executionID),
	}
	for _, path := range crossPaths {
		recorder := env.do(t, http.MethodGet, path, nil)
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", path, recorder.Code)
		}
		body := recorder.Body.String()
		if strings.Contains(body, "secret-command") || strings.Contains(body, "other-command") {
			t.Errorf("%s leaked command data: %s", path, body)
		}
	}
}

func TestListExecutionCommandsRedactionHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "commands-redact")
	secretKey := "sk-abcdefghijklmnopqrstuvwxyz123456"
	bearerToken := "eyJhbGciOiJIUzI1NiJ9.payload.signature"
	env.insertCommand(t, taskID, executionID, 1,
		"curl -H 'Authorization: Bearer "+bearerToken+"'", "ok", nil)
	env.insertCommand(t, taskID, executionID, 2, "export KEY", "leaked "+secretKey, nil)

	recorder := env.do(t, http.MethodGet, commandsPath(projectID, taskID, executionID), nil)
	body := recorder.Body.String()
	if strings.Contains(body, bearerToken) || strings.Contains(body, secretKey) {
		t.Errorf("response leaked credentials: %s", body)
	}
	if !strings.Contains(body, "Bearer ***") || !strings.Contains(body, "sk-***") {
		t.Errorf("response missing redaction markers: %s", body)
	}

	var storedCommand, storedOutput string
	if err := env.db.QueryRow(`
		SELECT command, output_excerpt FROM task_commands
		 WHERE execution_id = ? AND command_seq = 1`, executionID).
		Scan(&storedCommand, &storedOutput); err != nil {
		t.Fatalf("read stored command: %v", err)
	}
	if !strings.Contains(storedCommand, bearerToken) {
		t.Errorf("database command was modified: %q", storedCommand)
	}
}

func TestListExecutionCommandsApprovalIDHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "commands-approval")

	existingApprovalID := "approval-existing"
	stamp := domain.NowText()
	expiresAt := domain.FormatTime(time.Now().UTC().Add(time.Hour))
	if _, err := env.db.Exec(`
		INSERT INTO task_approvals
			(id, task_id, execution_id, action, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, 'shell: git push', ?, ?, ?)`,
		existingApprovalID, taskID, executionID, expiresAt, stamp, stamp); err != nil {
		t.Fatalf("insert approval: %v", err)
	}

	danglingApprovalID := "approval-missing"
	env.insertCommand(t, taskID, executionID, 1, "with-approval", "", &existingApprovalID)
	env.insertCommand(t, taskID, executionID, 2, "with-dangling", "", &danglingApprovalID)
	env.insertCommand(t, taskID, executionID, 3, "without-approval", "", nil)

	payload := decodeCommandList(t, env.do(t, http.MethodGet,
		commandsPath(projectID, taskID, executionID), nil))
	if len(payload.Items) != 3 {
		t.Fatalf("items = %d", len(payload.Items))
	}
	if payload.Items[0].ApprovalID == nil || *payload.Items[0].ApprovalID != existingApprovalID {
		t.Errorf("existing approval = %v", payload.Items[0].ApprovalID)
	}
	if payload.Items[1].ApprovalID == nil || *payload.Items[1].ApprovalID != danglingApprovalID {
		t.Errorf("dangling approval = %v, want %q", payload.Items[1].ApprovalID, danglingApprovalID)
	}
	if payload.Items[2].ApprovalID != nil {
		t.Errorf("null approval = %v", *payload.Items[2].ApprovalID)
	}
}

func TestListExecutionCommandsEmptyHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "commands-empty")

	recorder := env.do(t, http.MethodGet, commandsPath(projectID, taskID, executionID), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	payload := decodeCommandList(t, recorder)
	if len(payload.Items) != 0 || payload.Total != 0 {
		t.Fatalf("empty payload = %+v", payload)
	}
	if !strings.Contains(recorder.Body.String(), `"items":[]`) {
		t.Errorf("empty items must be []: %s", recorder.Body.String())
	}
}
