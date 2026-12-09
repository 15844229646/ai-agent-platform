package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

// writeTaskError 是任务与执行资源共用的错误映射；
// 这里直接验证映射表，不依赖具体端点（资源 API 尚未实现）。
func TestWriteTaskErrorMapping(t *testing.T) {
	server := &Server{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	request := httptest.NewRequest(http.MethodGet,
		"/api/v1/projects/p/tasks/t/executions/e/logs", nil)

	cases := []struct {
		name           string
		err            error
		expectedStatus int
		expectedCode   string
	}{
		{"project not found", domain.ErrNotFound, http.StatusNotFound, codeProjectNotFound},
		{"task not found", execution.ErrTaskNotFound, http.StatusNotFound, codeTaskNotFound},
		{"execution not found", execution.ErrExecutionNotFound, http.StatusNotFound, codeExecutionNotFound},
		{"invalid task input", execution.ErrInvalidTaskInput, http.StatusBadRequest, codeInvalidRequest},
		{"project not active", execution.ErrProjectNotActive, http.StatusConflict, codeProjectStatusConflict},
		{"request cancelled", context.Canceled, http.StatusServiceUnavailable, codeRequestCancelled},
		{"internal", errors.New("boom secret sql"), http.StatusInternalServerError, codeInternalError},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			server.writeTaskError(recorder, request, testCase.err)

			if recorder.Code != testCase.expectedStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, testCase.expectedStatus)
			}

			var payload struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode error body %q: %v", recorder.Body.String(), err)
			}
			if payload.Error.Code != testCase.expectedCode {
				t.Fatalf("error code = %q, want %q", payload.Error.Code, testCase.expectedCode)
			}
		})
	}

	// 内部错误不得把原始错误文本返回给客户端
	recorder := httptest.NewRecorder()
	server.writeTaskError(recorder, request, errors.New("boom secret sql"))
	if strings.Contains(recorder.Body.String(), "boom") ||
		strings.Contains(recorder.Body.String(), "secret") ||
		strings.Contains(recorder.Body.String(), "sql") {
		t.Errorf("internal error response leaked details: %s", recorder.Body.String())
	}
}
