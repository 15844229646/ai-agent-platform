package httpapi_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/event"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/httpapi"
	"github.com/acmpjob/ai-agent-platform/internal/project"
	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/internal/worker"
)

// apiEnv 是一套完整的 HTTP 测试环境：真实 SQLite + 真实迁移 + 真实路由。
type apiEnv struct {
	handler      http.Handler
	db           *sql.DB
	projects     *project.Service
	execution    *execution.Service
	allowedRoot  string
	artifactsDir string
}

func newAPIEnv(t *testing.T) *apiEnv {
	t.Helper()

	db, err := database.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := database.Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	pathChecker, err := security.NewPathChecker([]string{allowedRoot}, false)
	if err != nil {
		t.Fatalf("new path checker: %v", err)
	}
	projectService, err := project.NewService(db, pathChecker)
	if err != nil {
		t.Fatalf("new project service: %v", err)
	}
	hostGuard, err := security.NewHostGuard("127.0.0.1:8765", nil)
	if err != nil {
		t.Fatalf("new host guard: %v", err)
	}

	bus := event.NewBus(32)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	artifactsDir := filepath.Join(t.TempDir(), "artifacts")
	executionService := execution.NewService(db, execution.Config{
		LeaseSeconds: 300,
		ArtifactsDir: artifactsDir,
	}, nil)
	workerService := worker.NewService(db)
	handler := httpapi.New(db, bus, logger, httpapi.ServerInfo{
		Version:      "test",
		StartTime:    time.Now(),
		AllowedRoots: []string{allowedRoot},
		EventBus:     bus,
	}, pathChecker, hostGuard, projectService, executionService, workerService)

	return &apiEnv{
		handler:      handler,
		db:           db,
		projects:     projectService,
		execution:    executionService,
		allowedRoot:  allowedRoot,
		artifactsDir: artifactsDir,
	}
}

func marshalBody(body any) ([]byte, error) {
	switch typed := body.(type) {
	case nil:
		return nil, nil
	case string:
		return []byte(typed), nil
	case []byte:
		return typed, nil
	default:
		return json.Marshal(typed)
	}
}

// doRaw 不依赖 *testing.T，便于并发用例在 goroutine 里调用。
func (env *apiEnv) doRaw(method, path string, body []byte) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request := httptest.NewRequest(method, "http://127.0.0.1:8765"+path, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	return recorder
}

func (env *apiEnv) do(
	t *testing.T, method, path string, body any,
) *httptest.ResponseRecorder {
	t.Helper()
	encoded, err := marshalBody(body)
	if err != nil {
		t.Fatalf("marshal request body: %v", err)
	}
	return env.doRaw(method, path, encoded)
}

type projectPayload struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Description   string  `json:"description"`
	RootPath      string  `json:"root_path"`
	Status        string  `json:"status"`
	TestCommand   string  `json:"test_command"`
	DefaultBranch string  `json:"default_branch"`
	IsWorktree    bool    `json:"is_worktree"`
	GitRoot       string  `json:"git_root"`
	VerifiedAt    *string `json:"verified_at"`
	PolicyVersion int     `json:"policy_version"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
}

type listPayload struct {
	Items  []projectPayload `json:"items"`
	Total  int              `json:"total"`
	Limit  int              `json:"limit"`
	Offset int              `json:"offset"`
}

type errorPayload struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeProject(t *testing.T, recorder *httptest.ResponseRecorder) projectPayload {
	t.Helper()
	var payload projectPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode project response %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func decodeList(t *testing.T, recorder *httptest.ResponseRecorder) listPayload {
	t.Helper()
	var payload listPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode list response %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func decodeError(t *testing.T, recorder *httptest.ResponseRecorder) errorPayload {
	t.Helper()
	var payload errorPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode error response %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func (env *apiEnv) createProject(t *testing.T, name, rootPath string) projectPayload {
	t.Helper()
	recorder := env.do(t, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":      name,
		"root_path": rootPath,
	})
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create project status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	return decodeProject(t, recorder)
}

func (env *apiEnv) projectPath(name string) string {
	return filepath.Join(env.allowedRoot, name)
}

// --- 创建 ---

func TestCreateProjectSuccess(t *testing.T) {
	env := newAPIEnv(t)
	rootPath := env.projectPath("rice-field")

	recorder := env.do(t, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "吉林水稻试验田",
		"description":    "北方粳稻科研试验项目",
		"root_path":      rootPath,
		"test_command":   "go test ./...",
		"default_branch": "develop",
	})
	if recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}

	payload := decodeProject(t, recorder)
	if payload.ID == "" || len(payload.ID) != 36 {
		t.Errorf("id = %q, want UUIDv7", payload.ID)
	}
	if payload.Name != "吉林水稻试验田" {
		t.Errorf("name = %q", payload.Name)
	}
	if payload.Description != "北方粳稻科研试验项目" {
		t.Errorf("description = %q", payload.Description)
	}
	if payload.RootPath != filepath.ToSlash(rootPath) {
		t.Errorf("root_path = %q, want slash-normalized %q", payload.RootPath, filepath.ToSlash(rootPath))
	}
	if payload.Status != "active" {
		t.Errorf("status = %q, want active", payload.Status)
	}
	if payload.DefaultBranch != "develop" {
		t.Errorf("default_branch = %q, want develop", payload.DefaultBranch)
	}
	if payload.TestCommand != "go test ./..." {
		t.Errorf("test_command = %q", payload.TestCommand)
	}
	if payload.IsWorktree || payload.GitRoot != "" || payload.VerifiedAt != nil {
		t.Errorf("worker verification fields must stay empty: %+v", payload)
	}
	if payload.CreatedAt == "" || payload.UpdatedAt == "" {
		t.Error("timestamps must be present")
	}
	if _, err := domain.ParseTime(payload.CreatedAt); err != nil {
		t.Errorf("created_at is not in project time format: %v", err)
	}

	if _, err := env.projects.Get(t.Context(), payload.ID); err != nil {
		t.Errorf("created project should be retrievable: %v", err)
	}
}

func TestCreateProjectRejectsInvalidRequests(t *testing.T) {
	env := newAPIEnv(t)
	validRoot := env.projectPath("valid")

	cases := []struct {
		name         string
		body         any
		expectedCode int
		expectedErr  string
	}{
		{
			name:         "missing name",
			body:         map[string]any{"root_path": validRoot},
			expectedCode: http.StatusBadRequest,
			expectedErr:  "invalid_request",
		},
		{
			name:         "missing root_path",
			body:         map[string]any{"name": "demo"},
			expectedCode: http.StatusBadRequest,
			expectedErr:  "invalid_request",
		},
		{
			name:         "malformed json",
			body:         `{"name":`,
			expectedCode: http.StatusBadRequest,
			expectedErr:  "invalid_json",
		},
		{
			name:         "empty body",
			body:         "",
			expectedCode: http.StatusBadRequest,
			expectedErr:  "invalid_json",
		},
		{
			name:         "wrong field type",
			body:         map[string]any{"name": 123, "root_path": validRoot},
			expectedCode: http.StatusBadRequest,
			expectedErr:  "invalid_request",
		},
		{
			name:         "unknown field",
			body:         map[string]any{"name": "demo", "root_path": validRoot, "root_path_key": "x"},
			expectedCode: http.StatusBadRequest,
			expectedErr:  "invalid_request",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := env.do(t, http.MethodPost, "/api/v1/projects", testCase.body)
			if recorder.Code != testCase.expectedCode {
				t.Fatalf("status = %d, want %d, body = %s",
					recorder.Code, testCase.expectedCode, recorder.Body.String())
			}
			if payload := decodeError(t, recorder); payload.Error.Code != testCase.expectedErr {
				t.Fatalf("error code = %q, want %q", payload.Error.Code, testCase.expectedErr)
			}
		})
	}
}

func TestCreateProjectRejectsPathOutsideAllowedRoots(t *testing.T) {
	env := newAPIEnv(t)
	outsidePath := filepath.Join(filepath.Dir(env.allowedRoot), "outside")

	recorder := env.do(t, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":      "outside",
		"root_path": outsidePath,
	})
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403, body = %s", recorder.Code, recorder.Body.String())
	}
	if payload := decodeError(t, recorder); payload.Error.Code != "project_path_forbidden" {
		t.Fatalf("error code = %q, want project_path_forbidden", payload.Error.Code)
	}

	recorder = env.do(t, http.MethodGet, "/api/v1/projects", nil)
	if payload := decodeList(t, recorder); payload.Total != 0 {
		t.Errorf("project must not be created, total = %d", payload.Total)
	}
}

func TestCreateProjectRejectsDuplicateRootPath(t *testing.T) {
	env := newAPIEnv(t)
	rootPath := env.projectPath("duplicate")
	env.createProject(t, "first", rootPath)

	recorder := env.do(t, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":      "second",
		"root_path": rootPath,
	})
	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409, body = %s", recorder.Code, recorder.Body.String())
	}
	if payload := decodeError(t, recorder); payload.Error.Code != "project_already_exists" {
		t.Fatalf("error code = %q, want project_already_exists", payload.Error.Code)
	}
}

// --- 列表 ---

func TestListProjectsEmpty(t *testing.T) {
	env := newAPIEnv(t)

	recorder := env.do(t, http.MethodGet, "/api/v1/projects", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	payload := decodeList(t, recorder)
	if payload.Total != 0 || len(payload.Items) != 0 {
		t.Errorf("total = %d, items = %d, want 0", payload.Total, len(payload.Items))
	}
	if payload.Limit != 50 || payload.Offset != 0 {
		t.Errorf("limit/offset = %d/%d, want 50/0", payload.Limit, payload.Offset)
	}
	if !strings.Contains(recorder.Body.String(), `"items":[]`) {
		t.Errorf("items must be an empty array, body = %s", recorder.Body.String())
	}
}

func TestListProjectsOrderingAndFiltering(t *testing.T) {
	env := newAPIEnv(t)
	first := env.createProject(t, "first", env.projectPath("first"))
	second := env.createProject(t, "second", env.projectPath("second"))
	third := env.createProject(t, "third", env.projectPath("third"))

	// 明确拉开 updated_at，验证排序而不是依赖同一毫秒内的 id 次序。
	newestTime := domain.FormatTime(time.Now().UTC().Add(time.Hour))
	if _, err := env.db.Exec(
		`UPDATE projects SET updated_at = ? WHERE id = ?`, newestTime, second.ID); err != nil {
		t.Fatalf("bump updated_at: %v", err)
	}

	recorder := env.do(t, http.MethodGet, "/api/v1/projects", nil)
	payload := decodeList(t, recorder)
	if payload.Total != 3 || len(payload.Items) != 3 {
		t.Fatalf("total = %d, items = %d, want 3", payload.Total, len(payload.Items))
	}
	if payload.Items[0].ID != second.ID {
		t.Errorf("first item = %q, want %q (updated_at DESC)", payload.Items[0].ID, second.ID)
	}
	if payload.Items[1].ID != third.ID || payload.Items[2].ID != first.ID {
		t.Errorf("unexpected order: %q, %q", payload.Items[1].ID, payload.Items[2].ID)
	}

	secondCall := decodeList(t, env.do(t, http.MethodGet, "/api/v1/projects", nil))
	for index := range payload.Items {
		if payload.Items[index].ID != secondCall.Items[index].ID {
			t.Fatalf("order is not stable at row %d", index)
		}
	}

	activeList := decodeList(t, env.do(t, http.MethodGet, "/api/v1/projects?status=active", nil))
	if activeList.Total != 3 {
		t.Errorf("active total = %d, want 3", activeList.Total)
	}
	pausedList := decodeList(t, env.do(t, http.MethodGet, "/api/v1/projects?status=paused", nil))
	if pausedList.Total != 0 || len(pausedList.Items) != 0 {
		t.Errorf("paused total = %d, want 0", pausedList.Total)
	}
}

func TestListProjectsPaginationBounds(t *testing.T) {
	env := newAPIEnv(t)
	for _, name := range []string{"one", "two", "three"} {
		env.createProject(t, name, env.projectPath(name))
	}

	firstPage := decodeList(t, env.do(t, http.MethodGet, "/api/v1/projects?limit=1", nil))
	if len(firstPage.Items) != 1 || firstPage.Limit != 1 || firstPage.Total != 3 {
		t.Errorf("limit=1 page = %+v", firstPage)
	}

	capped := decodeList(t, env.do(t, http.MethodGet, "/api/v1/projects?limit=999", nil))
	if capped.Limit != 200 {
		t.Errorf("limit=999 should be capped to 200, got %d", capped.Limit)
	}

	secondPage := decodeList(t, env.do(t, http.MethodGet, "/api/v1/projects?limit=1&offset=1", nil))
	if len(secondPage.Items) != 1 || secondPage.Offset != 1 {
		t.Errorf("offset=1 page = %+v", secondPage)
	}
	if secondPage.Items[0].ID == firstPage.Items[0].ID {
		t.Error("offset must skip the first row")
	}

	pastEnd := decodeList(t, env.do(t, http.MethodGet, "/api/v1/projects?offset=999", nil))
	if len(pastEnd.Items) != 0 || pastEnd.Total != 3 {
		t.Errorf("offset past end = %+v", pastEnd)
	}

	invalidQueries := []string{
		"/api/v1/projects?limit=0",
		"/api/v1/projects?limit=-1",
		"/api/v1/projects?limit=abc",
		"/api/v1/projects?offset=-1",
		"/api/v1/projects?offset=abc",
		"/api/v1/projects?status=deleted",
	}
	for _, path := range invalidQueries {
		recorder := env.do(t, http.MethodGet, path, nil)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400", path, recorder.Code)
			continue
		}
		if payload := decodeError(t, recorder); payload.Error.Code != "invalid_request" {
			t.Errorf("%s error code = %q, want invalid_request", path, payload.Error.Code)
		}
	}
}

// --- 详情 ---

func TestGetProject(t *testing.T) {
	env := newAPIEnv(t)
	created := env.createProject(t, "demo", env.projectPath("demo"))

	recorder := env.do(t, http.MethodGet, "/api/v1/projects/"+created.ID, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	payload := decodeProject(t, recorder)
	if payload.ID != created.ID || payload.RootPath != created.RootPath {
		t.Errorf("unexpected project: %+v", payload)
	}

	missing := env.do(t, http.MethodGet, "/api/v1/projects/not-a-uuid", nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing project status = %d, want 404", missing.Code)
	}
	if payload := decodeError(t, missing); payload.Error.Code != "project_not_found" {
		t.Fatalf("error code = %q, want project_not_found", payload.Error.Code)
	}
}

// --- 更新 ---

func TestUpdateProjectMutableFields(t *testing.T) {
	env := newAPIEnv(t)
	created := env.createProject(t, "original", env.projectPath("update"))

	recorder := env.do(t, http.MethodPatch, "/api/v1/projects/"+created.ID, map[string]any{
		"name": "  renamed  ",
	})
	if recorder.Code != http.StatusOK {
		t.Fatalf("rename status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	updated := decodeProject(t, recorder)
	if updated.Name != "renamed" {
		t.Errorf("name = %q, want renamed", updated.Name)
	}
	if updated.RootPath != created.RootPath {
		t.Errorf("root_path changed: %q -> %q", created.RootPath, updated.RootPath)
	}

	recorder = env.do(t, http.MethodPatch, "/api/v1/projects/"+created.ID, map[string]any{
		"description":  "新描述",
		"test_command": "go test -race ./...",
	})
	if recorder.Code != http.StatusOK {
		t.Fatalf("description status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	updated = decodeProject(t, recorder)
	if updated.Description != "新描述" || updated.TestCommand != "go test -race ./..." {
		t.Errorf("unexpected description/test_command: %+v", updated)
	}

	recorder = env.do(t, http.MethodPatch, "/api/v1/projects/"+created.ID, map[string]any{
		"description": "",
	})
	if recorder.Code != http.StatusOK {
		t.Fatalf("clear description status = %d", recorder.Code)
	}
	if updated = decodeProject(t, recorder); updated.Description != "" {
		t.Errorf("description = %q, want empty", updated.Description)
	}

	for _, status := range []string{"paused", "active"} {
		recorder = env.do(t, http.MethodPatch, "/api/v1/projects/"+created.ID, map[string]any{
			"status": status,
		})
		if recorder.Code != http.StatusOK {
			t.Fatalf("status=%s code = %d, body = %s", status, recorder.Code, recorder.Body.String())
		}
		if updated = decodeProject(t, recorder); updated.Status != status {
			t.Errorf("status = %q, want %q", updated.Status, status)
		}
	}
}

func TestUpdateProjectRejectsForbiddenFields(t *testing.T) {
	env := newAPIEnv(t)
	created := env.createProject(t, "demo", env.projectPath("forbidden"))

	forbiddenPayloads := []map[string]any{
		{"root_path": env.projectPath("other")},
		{"root_path_key": "x"},
		{"default_branch": "develop"},
		{"is_worktree": true},
		{"git_root": "/tmp"},
		{"verified_at": "2026-12-09T00:00:00.000Z"},
		{"policy_version": 2},
	}
	for _, payload := range forbiddenPayloads {
		recorder := env.do(t, http.MethodPatch, "/api/v1/projects/"+created.ID, payload)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("payload %v status = %d, want 400", payload, recorder.Code)
			continue
		}
		if decoded := decodeError(t, recorder); decoded.Error.Code != "invalid_request" {
			t.Errorf("payload %v error code = %q", payload, decoded.Error.Code)
		}
	}

	reloaded := decodeProject(t, env.do(t, http.MethodGet, "/api/v1/projects/"+created.ID, nil))
	if reloaded.RootPath != created.RootPath {
		t.Errorf("root_path changed by forbidden update: %q", reloaded.RootPath)
	}
	if reloaded.DefaultBranch != created.DefaultBranch {
		t.Errorf("default_branch changed: %q", reloaded.DefaultBranch)
	}
}

func TestUpdateProjectRejectsInvalidPayload(t *testing.T) {
	env := newAPIEnv(t)
	created := env.createProject(t, "demo", env.projectPath("invalid-update"))

	cases := []struct {
		name         string
		body         any
		expectedCode int
		expectedErr  string
	}{
		{"empty patch", map[string]any{}, http.StatusBadRequest, "invalid_request"},
		{"malformed json", `{"name":`, http.StatusBadRequest, "invalid_json"},
		{"empty name", map[string]any{"name": ""}, http.StatusBadRequest, "invalid_request"},
		{"invalid status", map[string]any{"status": "deleted"}, http.StatusBadRequest, "invalid_request"},
		{"status archived", map[string]any{"status": "archived"}, http.StatusConflict, "project_status_conflict"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := env.do(t, http.MethodPatch, "/api/v1/projects/"+created.ID, testCase.body)
			if recorder.Code != testCase.expectedCode {
				t.Fatalf("status = %d, want %d, body = %s",
					recorder.Code, testCase.expectedCode, recorder.Body.String())
			}
			if payload := decodeError(t, recorder); payload.Error.Code != testCase.expectedErr {
				t.Fatalf("error code = %q, want %q", payload.Error.Code, testCase.expectedErr)
			}
		})
	}

	missing := env.do(t, http.MethodPatch, "/api/v1/projects/not-a-uuid", map[string]any{
		"name": "x",
	})
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing project update = %d, want 404", missing.Code)
	}
}

func TestUpdateArchivedProjectRejected(t *testing.T) {
	env := newAPIEnv(t)
	created := env.createProject(t, "demo", env.projectPath("archived-update"))

	if recorder := env.do(t, http.MethodDelete, "/api/v1/projects/"+created.ID, nil); recorder.Code != http.StatusOK {
		t.Fatalf("archive status = %d", recorder.Code)
	}

	for _, payload := range []map[string]any{
		{"name": "renamed"},
		{"status": "active"},
	} {
		recorder := env.do(t, http.MethodPatch, "/api/v1/projects/"+created.ID, payload)
		if recorder.Code != http.StatusConflict {
			t.Fatalf("payload %v status = %d, want 409", payload, recorder.Code)
		}
		if decoded := decodeError(t, recorder); decoded.Error.Code != "project_status_conflict" {
			t.Errorf("payload %v error code = %q", payload, decoded.Error.Code)
		}
	}

	reloaded := decodeProject(t, env.do(t, http.MethodGet, "/api/v1/projects/"+created.ID, nil))
	if reloaded.Status != "archived" || reloaded.Name != "demo" {
		t.Errorf("archived project must stay untouched: %+v", reloaded)
	}
}

// 并发「更新 vs 归档」：HTTP 层不能绕过状态规则。
func TestConcurrentUpdateAndArchiveOverHTTP(t *testing.T) {
	env := newAPIEnv(t)
	updateBody, err := json.Marshal(map[string]any{"name": "renamed"})
	if err != nil {
		t.Fatalf("marshal update body: %v", err)
	}

	for iteration := 0; iteration < 5; iteration++ {
		created := env.createProject(t, "original",
			env.projectPath("concurrent-"+string(rune('a'+iteration))))

		var waitGroup sync.WaitGroup
		var updateCode, deleteCode int
		waitGroup.Add(2)
		go func() {
			defer waitGroup.Done()
			updateCode = env.doRaw(http.MethodPatch,
				"/api/v1/projects/"+created.ID, updateBody).Code
		}()
		go func() {
			defer waitGroup.Done()
			deleteCode = env.doRaw(http.MethodDelete,
				"/api/v1/projects/"+created.ID, nil).Code
		}()
		waitGroup.Wait()

		if deleteCode != http.StatusOK {
			t.Fatalf("iteration %d delete status = %d", iteration, deleteCode)
		}
		reloaded := decodeProject(t, env.do(t, http.MethodGet, "/api/v1/projects/"+created.ID, nil))
		if reloaded.Status != "archived" {
			t.Fatalf("iteration %d status = %q, want archived", iteration, reloaded.Status)
		}
		switch updateCode {
		case http.StatusOK:
			if reloaded.Name != "renamed" {
				t.Fatalf("iteration %d update succeeded but name = %q", iteration, reloaded.Name)
			}
		case http.StatusConflict:
			if reloaded.Name != "original" {
				t.Fatalf("iteration %d update rejected but name = %q", iteration, reloaded.Name)
			}
		default:
			t.Fatalf("iteration %d update status = %d", iteration, updateCode)
		}
	}
}

// --- 归档 ---

func TestDeleteProjectArchives(t *testing.T) {
	env := newAPIEnv(t)
	created := env.createProject(t, "demo", env.projectPath("archive"))

	recorder := env.do(t, http.MethodDelete, "/api/v1/projects/"+created.ID, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("archive status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	archived := decodeProject(t, recorder)
	if archived.Status != "archived" {
		t.Errorf("status = %q, want archived", archived.Status)
	}
	if archived.RootPath != created.RootPath {
		t.Errorf("root_path changed on archive: %q", archived.RootPath)
	}

	// 幂等：再次归档仍成功，状态保持 archived。
	second := env.do(t, http.MethodDelete, "/api/v1/projects/"+created.ID, nil)
	if second.Code != http.StatusOK {
		t.Fatalf("repeated archive status = %d", second.Code)
	}
	if decoded := decodeProject(t, second); decoded.Status != "archived" {
		t.Errorf("repeated archive status = %q", decoded.Status)
	}

	detail := env.do(t, http.MethodGet, "/api/v1/projects/"+created.ID, nil)
	if detail.Code != http.StatusOK {
		t.Fatalf("archived detail status = %d", detail.Code)
	}
	if decoded := decodeProject(t, detail); decoded.Status != "archived" {
		t.Errorf("detail status = %q, want archived", decoded.Status)
	}

	listed := decodeList(t, env.do(t, http.MethodGet, "/api/v1/projects?status=archived", nil))
	if listed.Total != 1 || len(listed.Items) != 1 || listed.Items[0].ID != created.ID {
		t.Errorf("archived list = %+v", listed)
	}

	missing := env.do(t, http.MethodDelete, "/api/v1/projects/not-a-uuid", nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("delete missing status = %d, want 404", missing.Code)
	}
}

func TestDeleteProjectKeepsTasksAndBlocksClaim(t *testing.T) {
	env := newAPIEnv(t)
	created := env.createProject(t, "demo", env.projectPath("archive-tasks"))

	stamp := domain.NowText()
	if _, err := env.db.Exec(`
		INSERT INTO agents (id, name, status, token_hash, created_at, updated_at)
		VALUES ('agent-1', 'worker-1', 'online', 'hash-1', ?, ?)`, stamp, stamp); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	if _, err := env.db.Exec(`
		INSERT INTO tasks (id, project_id, title, description, created_at, updated_at)
		VALUES ('task-1', ?, 't', 'd', ?, ?)`, created.ID, stamp, stamp); err != nil {
		t.Fatalf("insert task: %v", err)
	}

	if recorder := env.do(t, http.MethodDelete, "/api/v1/projects/"+created.ID, nil); recorder.Code != http.StatusOK {
		t.Fatalf("archive status = %d", recorder.Code)
	}

	var taskCount int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM tasks WHERE project_id = ?`, created.ID).Scan(&taskCount); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	if taskCount != 1 {
		t.Errorf("tasks = %d, want 1（归档不得删除历史任务）", taskCount)
	}

	if _, err := env.execution.Claim(t.Context(), "agent-1", nil); !errors.Is(err, domain.ErrNoTaskAvailable) {
		t.Fatalf("claim after archive = %v, want ErrNoTaskAvailable", err)
	}
}
