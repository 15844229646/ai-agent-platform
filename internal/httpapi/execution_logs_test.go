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

type logPayload struct {
	ID          string `json:"id"`
	ExecutionID string `json:"execution_id"`
	Seq         int    `json:"seq"`
	Level       string `json:"level"`
	Source      string `json:"source"`
	Content     string `json:"content"`
	CreatedAt   string `json:"created_at"`
}

type logListPayload struct {
	Items        []logPayload `json:"items"`
	AfterSeq     int          `json:"after_seq"`
	NextAfterSeq int          `json:"next_after_seq"`
	Limit        int          `json:"limit"`
}

func decodeLogList(t *testing.T, recorder *httptest.ResponseRecorder) logListPayload {
	t.Helper()
	var payload logListPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode logs list %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func (env *apiEnv) insertLog(
	t *testing.T, taskID, executionID string, seq int, content string,
) {
	t.Helper()
	stamp := domain.FormatTime(time.Now().UTC())
	_, err := env.db.Exec(`
		INSERT INTO task_logs
			(id, task_id, execution_id, seq, level, source, content, created_at)
		VALUES (?, ?, ?, ?, 'info', 'worker', ?, ?)`,
		fmt.Sprintf("log-%s-%d", executionID, seq),
		taskID, executionID, seq, content, stamp)
	if err != nil {
		t.Fatalf("insert log seq=%d: %v", seq, err)
	}
}

func logsPath(projectID, taskID, executionID string) string {
	return "/api/v1/projects/" + projectID + "/tasks/" + taskID +
		"/executions/" + executionID + "/logs"
}

func TestListExecutionLogsHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "logs-http")
	env.insertLog(t, taskID, executionID, 3, "third")
	env.insertLog(t, taskID, executionID, 1, "first")
	env.insertLog(t, taskID, executionID, 2, "second")

	recorder := env.do(t, http.MethodGet, logsPath(projectID, taskID, executionID), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	payload := decodeLogList(t, recorder)
	if len(payload.Items) != 3 {
		t.Fatalf("items = %d, want 3", len(payload.Items))
	}
	if payload.AfterSeq != 0 || payload.NextAfterSeq != 3 || payload.Limit != 500 {
		t.Errorf("cursor = after=%d next=%d limit=%d, want 0/3/500",
			payload.AfterSeq, payload.NextAfterSeq, payload.Limit)
	}
	for index, item := range payload.Items {
		if item.Seq != index+1 {
			t.Errorf("item[%d].seq = %d", index, item.Seq)
		}
		if item.ExecutionID != executionID {
			t.Errorf("item[%d].execution_id = %q", index, item.ExecutionID)
		}
		if item.Level != "info" || item.Source != "worker" {
			t.Errorf("item[%d] level/source = %q/%q", index, item.Level, item.Source)
		}
		if _, err := domain.ParseTime(item.CreatedAt); err != nil {
			t.Errorf("created_at not in project format: %v", err)
		}
	}
	if strings.Contains(recorder.Body.String(), `"total"`) {
		t.Errorf("logs response must not include total: %s", recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), `"task_id"`) {
		t.Errorf("logs response must not include task_id: %s", recorder.Body.String())
	}
}

func TestListExecutionLogsCursorHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "logs-cursor")
	for seq := 1; seq <= 5; seq++ {
		env.insertLog(t, taskID, executionID, seq, fmt.Sprintf("line-%d", seq))
	}
	basePath := logsPath(projectID, taskID, executionID)

	first := decodeLogList(t, env.do(t, http.MethodGet, basePath+"?limit=2", nil))
	if len(first.Items) != 2 || first.NextAfterSeq != 2 {
		t.Fatalf("first page = %+v", first)
	}

	second := decodeLogList(t, env.do(t, http.MethodGet,
		basePath+"?after_seq="+fmt.Sprint(first.NextAfterSeq)+"&limit=2", nil))
	if len(second.Items) != 2 || second.Items[0].Seq != 3 || second.NextAfterSeq != 4 {
		t.Fatalf("second page = %+v", second)
	}
	for _, secondItem := range second.Items {
		for _, firstItem := range first.Items {
			if secondItem.Seq == firstItem.Seq {
				t.Errorf("cursor returned duplicate seq %d", secondItem.Seq)
			}
		}
	}

	last := decodeLogList(t, env.do(t, http.MethodGet,
		basePath+"?after_seq="+fmt.Sprint(second.NextAfterSeq)+"&limit=2", nil))
	if len(last.Items) != 1 || last.Items[0].Seq != 5 || last.NextAfterSeq != 5 {
		t.Fatalf("last page = %+v", last)
	}

	end := decodeLogList(t, env.do(t, http.MethodGet,
		basePath+"?after_seq="+fmt.Sprint(last.NextAfterSeq), nil))
	if len(end.Items) != 0 || end.NextAfterSeq != 5 {
		t.Fatalf("end page = %+v", end)
	}
}

func TestListExecutionLogsNotFoundLevels(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "logs-404")
	env.insertLog(t, taskID, executionID, 1, "secret-log-content")

	cases := []struct {
		name      string
		path      string
		errorCode string
	}{
		{"project missing", logsPath("missing-project", taskID, executionID), "project_not_found"},
		{"task missing", logsPath(projectID, "missing-task", executionID), "task_not_found"},
		{"execution missing", logsPath(projectID, taskID, "missing-execution"), "execution_not_found"},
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
			if strings.Contains(recorder.Body.String(), "secret-log-content") {
				t.Errorf("error response leaked log content: %s", recorder.Body.String())
			}
		})
	}

	otherProjectID, otherTaskID, otherExecutionID := env.setupClaimedExecution(t, "logs-other")
	env.insertLog(t, otherTaskID, otherExecutionID, 1, "other-secret-log")

	crossPaths := []string{
		logsPath(projectID, taskID, otherExecutionID),
		logsPath(projectID, otherTaskID, executionID),
		logsPath(otherProjectID, taskID, executionID),
	}
	for _, path := range crossPaths {
		recorder := env.do(t, http.MethodGet, path, nil)
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", path, recorder.Code)
		}
		if strings.Contains(recorder.Body.String(), "secret-log-content") ||
			strings.Contains(recorder.Body.String(), "other-secret-log") {
			t.Errorf("%s leaked log content: %s", path, recorder.Body.String())
		}
	}
}

func TestListExecutionLogsParametersHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "logs-params")
	env.insertLog(t, taskID, executionID, 1, "line-1")
	basePath := logsPath(projectID, taskID, executionID)

	capped := decodeLogList(t, env.do(t, http.MethodGet, basePath+"?limit=9999", nil))
	if capped.Limit != 1000 {
		t.Errorf("limit=9999 should be capped to 1000, got %d", capped.Limit)
	}

	// 未知参数忽略
	unknown := decodeLogList(t, env.do(t, http.MethodGet, basePath+"?foo=bar", nil))
	if len(unknown.Items) != 1 {
		t.Errorf("unknown query param changed result: %+v", unknown)
	}

	invalidQueries := []string{
		"?after_seq=-1",
		"?after_seq=abc",
		"?after_seq=99999999999999999999",
		"?limit=0",
		"?limit=-1",
		"?limit=abc",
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

func TestListExecutionLogsRedactionHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "logs-redact")
	secretKey := "sk-abcdefghijklmnopqrstuvwxyz123456"
	bearerToken := "eyJhbGciOiJIUzI1NiJ9.payload.signature"
	env.insertLog(t, taskID, executionID, 1, "auth "+secretKey)
	env.insertLog(t, taskID, executionID, 2, "Authorization: Bearer "+bearerToken)

	recorder := env.do(t, http.MethodGet, logsPath(projectID, taskID, executionID), nil)
	body := recorder.Body.String()
	if strings.Contains(body, secretKey) {
		t.Errorf("response leaked API key: %s", body)
	}
	if strings.Contains(body, bearerToken) {
		t.Errorf("response leaked bearer token: %s", body)
	}
	if !strings.Contains(body, "sk-***") || !strings.Contains(body, "Bearer ***") {
		t.Errorf("response missing redacted markers: %s", body)
	}

	// 数据库中的原始内容必须保持不变
	var stored string
	if err := env.db.QueryRow(
		`SELECT content FROM task_logs WHERE execution_id = ? AND seq = 1`, executionID).
		Scan(&stored); err != nil {
		t.Fatalf("read stored log: %v", err)
	}
	if stored != "auth "+secretKey {
		t.Errorf("stored content was modified: %q", stored)
	}
}

func TestListExecutionLogsEmptyHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "logs-empty")

	recorder := env.do(t, http.MethodGet, logsPath(projectID, taskID, executionID), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	payload := decodeLogList(t, recorder)
	if len(payload.Items) != 0 || payload.AfterSeq != 0 ||
		payload.NextAfterSeq != 0 || payload.Limit != 500 {
		t.Fatalf("empty payload = %+v", payload)
	}
	if !strings.Contains(recorder.Body.String(), `"items":[]`) {
		t.Errorf("empty items must be []: %s", recorder.Body.String())
	}
}
