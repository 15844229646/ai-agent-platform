package httpapi

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

// artifactContentType 按 artifact_type 决定响应类型。
// 不读取客户端提供的 MIME，也不根据文件名猜测。
func artifactContentType(artifactType string) string {
	switch artifactType {
	case "git_diff", "changed_files", "test_result", "final_report", "git_status":
		return "text/plain; charset=utf-8"
	case "head_commit":
		return "application/json; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

// handleDownloadExecutionArtifact 流式下载 ready 产物。
//
// 归属校验与元数据读取在 execution.Service 的同一个 ReadTx 内完成；
// Handler 只使用服务端返回的文件句柄，不接受任何路径参数。
func (server *Server) handleDownloadExecutionArtifact(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	if !server.requireTaskService(responseWriter) {
		return
	}

	download, err := server.tasks.OpenArtifactDownload(
		request.Context(),
		chi.URLParam(request, "projectID"),
		chi.URLParam(request, "taskID"),
		chi.URLParam(request, "executionID"),
		chi.URLParam(request, "artifactID"),
	)
	if err != nil {
		switch {
		case errors.Is(err, execution.ErrArtifactNotFound):
			writeError(responseWriter, http.StatusNotFound, codeArtifactNotFound,
				"artifact not found", nil)
		case errors.Is(err, execution.ErrArtifactStorageNotConfigured):
			writeError(responseWriter, http.StatusServiceUnavailable, codeServiceUnavailable,
				"artifact storage is not configured", nil)
		default:
			server.writeTaskError(responseWriter, request, err)
		}
		return
	}
	defer download.File.Close()

	// 文件名完全由服务端生成；artifact_id 已校验为 UUIDv7，不含路径字符。
	fileName := "artifact-" + download.ArtifactID + ".bin"
	responseWriter.Header().Set("Content-Type", artifactContentType(download.ArtifactType))
	responseWriter.Header().Set("Content-Disposition", `attachment; filename="`+fileName+`"`)
	responseWriter.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(responseWriter, request, fileName, download.ModTime, download.File)
}
