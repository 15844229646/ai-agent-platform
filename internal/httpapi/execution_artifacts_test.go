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

type artifactPayload struct {
	ID           string  `json:"id"`
	ExecutionID  string  `json:"execution_id"`
	ArtifactType string  `json:"artifact_type"`
	Status       string  `json:"status"`
	SizeBytes    int     `json:"size_bytes"`
	ReadyAt      *string `json:"ready_at"`
	CreatedAt    string  `json:"created_at"`
}

type artifactListPayload struct {
	Items  []artifactPayload `json:"items"`
	Total  int               `json:"total"`
	Limit  int               `json:"limit"`
	Offset int               `json:"offset"`
}

func decodeArtifactList(t *testing.T, recorder *httptest.ResponseRecorder) artifactListPayload {
	t.Helper()
	var payload artifactListPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode artifacts list %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func (env *apiEnv) insertArtifact(
	t *testing.T, taskID, executionID, artifactID, artifactType, status string,
	createdAt time.Time, sizeBytes int,
) {
	t.Helper()
	stamp := domain.FormatTime(createdAt)
	var readyAt any
	if status == "ready" {
		readyAt = stamp
	}
	_, err := env.db.Exec(`
		INSERT INTO task_artifacts
			(id, task_id, execution_id, artifact_type, status, file_path, content,
			 size_bytes, sha256, stored_sha256, metadata_json, error_message,
			 upload_started_at, ready_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		artifactID, taskID, executionID, artifactType, status,
		"D:/secret-root/artifacts/"+artifactID+".txt",
		"secret content sk-abcdefghijklmnopqrstuvwxyz123456",
		sizeBytes, "client-declared-sha", "hub-stored-sha",
		`{"path":"C:/secret-root","token":"sk-abcdefghijklmnopqrstuvwxyz123456"}`,
		"D:/secret-root/internal error",
		stamp, readyAt, stamp)
	if err != nil {
		t.Fatalf("insert artifact %s: %v", artifactID, err)
	}
}

func artifactsPath(projectID, taskID, executionID string) string {
	return "/api/v1/projects/" + projectID + "/tasks/" + taskID +
		"/executions/" + executionID + "/artifacts"
}

func TestListExecutionArtifactsHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "artifacts-http")
	baseTime := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)
	env.insertArtifact(t, taskID, executionID, "artifact-old", "git_diff", "ready", baseTime, 100)
	env.insertArtifact(t, taskID, executionID, "artifact-new", "test_result", "ready",
		baseTime.Add(2*time.Hour), 200)
	env.insertArtifact(t, taskID, executionID, "artifact-uploading", "changed_files", "uploading",
		baseTime.Add(3*time.Hour), 0)
	env.insertArtifact(t, taskID, executionID, "artifact-failed", "git_status", "failed",
		baseTime.Add(4*time.Hour), 0)

	recorder := env.do(t, http.MethodGet, artifactsPath(projectID, taskID, executionID), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	payload := decodeArtifactList(t, recorder)
	if payload.Total != 2 || len(payload.Items) != 2 {
		t.Fatalf("total = %d, items = %d, want 2（只算 ready）",
			payload.Total, len(payload.Items))
	}
	if payload.Items[0].ID != "artifact-new" || payload.Items[1].ID != "artifact-old" {
		t.Errorf("order = %q, %q", payload.Items[0].ID, payload.Items[1].ID)
	}
	if payload.Limit != 50 || payload.Offset != 0 {
		t.Errorf("limit/offset = %d/%d", payload.Limit, payload.Offset)
	}
	item := payload.Items[0]
	if item.ExecutionID != executionID || item.Status != "ready" {
		t.Errorf("item = %+v", item)
	}
	if item.SizeBytes != 200 || item.ArtifactType != "test_result" {
		t.Errorf("item fields = %+v", item)
	}
	if item.ReadyAt == nil {
		t.Error("ready_at is nil")
	} else if _, err := domain.ParseTime(*item.ReadyAt); err != nil {
		t.Errorf("ready_at not in project format: %v", err)
	}
	if _, err := domain.ParseTime(item.CreatedAt); err != nil {
		t.Errorf("created_at not in project format: %v", err)
	}

	body := recorder.Body.String()
	forbiddenKeys := []string{
		`"task_id"`, `"file_path"`, `"content"`, `"error_message"`,
		`"upload_started_at"`, `"stored_sha256"`,
		`"metadata"`, `"metadata_json"`,
	}
	for _, key := range forbiddenKeys {
		if strings.Contains(body, key) {
			t.Errorf("response must not include %s: %s", key, body)
		}
	}
	forbiddenValues := []string{
		"D:/secret-root",
		"secret content",
		"internal error",
		"client-declared-sha",
		"sk-abcdefghijklmnopqrstuvwxyz123456",
		"artifact-uploading",
		"artifact-failed",
	}
	for _, value := range forbiddenValues {
		if strings.Contains(body, value) {
			t.Errorf("response leaked %q: %s", value, body)
		}
	}
	// 阶段 2-A9 起列表返回可信的 Hub 实算 Hash 与稳定下载路径。
	if !strings.Contains(body, `"sha256":"hub-stored-sha"`) {
		t.Errorf("response missing trusted sha256: %s", body)
	}
	if !strings.Contains(body, `"download_url":"/api/v1/projects/`) {
		t.Errorf("response missing download_url: %s", body)
	}
}

func TestListExecutionArtifactsPaginationHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "artifacts-page")
	baseTime := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	for index := 0; index < 5; index++ {
		env.insertArtifact(t, taskID, executionID,
			fmt.Sprintf("artifact-%d", index), "git_diff", "ready",
			baseTime.Add(time.Duration(index)*time.Minute), index)
	}
	basePath := artifactsPath(projectID, taskID, executionID)

	page := decodeArtifactList(t, env.do(t, http.MethodGet, basePath+"?limit=2&offset=1", nil))
	if len(page.Items) != 2 || page.Total != 5 || page.Limit != 2 || page.Offset != 1 {
		t.Fatalf("page = %+v", page)
	}

	capped := decodeArtifactList(t, env.do(t, http.MethodGet, basePath+"?limit=9999", nil))
	if capped.Limit != 200 {
		t.Errorf("limit=9999 should be capped to 200, got %d", capped.Limit)
	}

	negativeOffset := decodeArtifactList(t, env.do(t, http.MethodGet, basePath+"?offset=-5", nil))
	if negativeOffset.Offset != 0 || len(negativeOffset.Items) != 5 {
		t.Errorf("offset=-5 should normalize to 0: %+v", negativeOffset)
	}

	pastEnd := decodeArtifactList(t, env.do(t, http.MethodGet, basePath+"?offset=99", nil))
	if len(pastEnd.Items) != 0 || pastEnd.Total != 5 {
		t.Errorf("offset past end = %+v", pastEnd)
	}

	unknown := decodeArtifactList(t, env.do(t, http.MethodGet, basePath+"?foo=bar", nil))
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

func TestListExecutionArtifactsNotFoundLevels(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "artifacts-404")
	env.insertArtifact(t, taskID, executionID, "secret-artifact", "git_diff", "ready",
		time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC), 1)

	cases := []struct {
		name      string
		path      string
		errorCode string
	}{
		{"project missing", artifactsPath("missing-project", taskID, executionID), "project_not_found"},
		{"task missing", artifactsPath(projectID, "missing-task", executionID), "task_not_found"},
		{"execution missing", artifactsPath(projectID, taskID, "missing-execution"), "execution_not_found"},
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
			if strings.Contains(recorder.Body.String(), "secret-artifact") {
				t.Errorf("error response leaked artifact data: %s", recorder.Body.String())
			}
		})
	}

	otherProjectID, otherTaskID, otherExecutionID := env.setupClaimedExecution(t, "artifacts-other")
	env.insertArtifact(t, otherTaskID, otherExecutionID, "other-artifact", "git_diff", "ready",
		time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC), 2)

	crossPaths := []string{
		artifactsPath(projectID, taskID, otherExecutionID),
		artifactsPath(projectID, otherTaskID, executionID),
		artifactsPath(otherProjectID, taskID, executionID),
	}
	for _, path := range crossPaths {
		recorder := env.do(t, http.MethodGet, path, nil)
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", path, recorder.Code)
		}
		body := recorder.Body.String()
		if strings.Contains(body, "secret-artifact") || strings.Contains(body, "other-artifact") {
			t.Errorf("%s leaked artifact data: %s", path, body)
		}
	}
}

func TestListExecutionArtifactsEmptyHTTP(t *testing.T) {
	env := newAPIEnv(t)
	projectID, taskID, executionID := env.setupClaimedExecution(t, "artifacts-empty")

	recorder := env.do(t, http.MethodGet, artifactsPath(projectID, taskID, executionID), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	payload := decodeArtifactList(t, recorder)
	if len(payload.Items) != 0 || payload.Total != 0 {
		t.Fatalf("empty payload = %+v", payload)
	}
	if !strings.Contains(recorder.Body.String(), `"items":[]`) {
		t.Errorf("empty items must be []: %s", recorder.Body.String())
	}
}
