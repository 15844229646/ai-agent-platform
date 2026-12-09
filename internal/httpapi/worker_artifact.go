package httpapi

import (
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

const (
	codeArtifactConflict   = "conflict"
	codeArtifactNotFound   = "artifact_not_found"
	codePayloadTooLarge    = "payload_too_large"
	codeServiceUnavailable = "service_unavailable"
)

// artifactUploadResponse 是上传成功的公开字段；不包含任何存储路径。
type artifactUploadResponse struct {
	ArtifactID   string  `json:"artifact_id"`
	ExecutionID  string  `json:"execution_id"`
	ArtifactType string  `json:"artifact_type"`
	Status       string  `json:"status"`
	SizeBytes    int64   `json:"size_bytes"`
	SHA256       string  `json:"sha256"`
	Duplicate    bool    `json:"duplicate"`
	ReadyAt      *string `json:"ready_at"`
	CreatedAt    string  `json:"created_at"`
}

// handleWorkerUploadArtifact 处理 multipart 产物上传。
//
// 字段必须出现在 file part 之前；file 必须是最后一个 part。
// 所有业务校验在 execution.Service 内完成，Handler 只做协议解析与错误映射。
func (server *Server) handleWorkerUploadArtifact(
	responseWriter http.ResponseWriter, request *http.Request,
) {
	authenticated, ok := workerFromContext(request.Context())
	if !ok {
		writeError(responseWriter, http.StatusUnauthorized, codeUnauthorized,
			"worker authentication required", nil)
		return
	}
	claimToken, ok := requireExecutionClaimToken(responseWriter, request)
	if !ok {
		return
	}
	if !server.requireTaskService(responseWriter) {
		return
	}

	request.Body = http.MaxBytesReader(responseWriter, request.Body, execution.MaxArtifactRequestBytes)
	multipartReader, err := request.MultipartReader()
	if err != nil {
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			"request must be multipart/form-data", nil)
		return
	}

	upload := execution.ArtifactUpload{}
	for {
		part, err := multipartReader.NextPart()
		if errors.Is(err, io.EOF) {
			writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
				"file part is required", nil)
			return
		}
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				writeError(responseWriter, http.StatusRequestEntityTooLarge, codePayloadTooLarge,
					"request body exceeds limit",
					map[string]any{"limit_bytes": execution.MaxArtifactRequestBytes})
				return
			}
			writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
				"multipart body is invalid or too large", nil)
			return
		}

		if part.FormName() == "file" {
			result, uploadErr := server.tasks.UploadArtifact(
				request.Context(), authenticated.ID,
				chi.URLParam(request, "executionID"), claimToken, upload, part)
			part.Close()
			if uploadErr != nil {
				server.writeWorkerArtifactError(responseWriter, request, uploadErr)
				return
			}
			response := artifactUploadResponse{
				ArtifactID:   result.ArtifactID,
				ExecutionID:  result.ExecutionID,
				ArtifactType: result.ArtifactType,
				Status:       result.Status,
				SizeBytes:    result.SizeBytes,
				SHA256:       result.SHA256,
				Duplicate:    result.Duplicate,
				CreatedAt:    domain.FormatTime(result.CreatedAt),
			}
			if result.ReadyAt != nil {
				formatted := domain.FormatTime(*result.ReadyAt)
				response.ReadyAt = &formatted
			}
			writeJSON(responseWriter, http.StatusOK, response)
			return
		}

		value, fieldErr := readArtifactField(part, artifactFieldLimit(part.FormName()))
		fieldName := part.FormName()
		part.Close()
		if fieldErr != nil {
			writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
				"artifact field is invalid or too large", nil)
			return
		}
		switch fieldName {
		case "artifact_id":
			upload.ID = value
		case "artifact_type":
			upload.Type = value
		case "sha256":
			upload.DeclaredSHA256 = value
		case "metadata":
			upload.MetadataJSON = value
		case "size_bytes":
			parsedSize, parseErr := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if parseErr != nil {
				writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
					"size_bytes must be an integer", nil)
				return
			}
			upload.DeclaredSize = parsedSize
		default:
			writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
				"unknown multipart field", nil)
			return
		}
	}
}

// artifactFieldLimit 给文本字段设置独立上限，避免 metadata 之外的字段被放大。
func artifactFieldLimit(fieldName string) int64 {
	if fieldName == "metadata" {
		return execution.MaxArtifactMetadataBytes
	}
	return 256
}

func readArtifactField(part *multipart.Part, limit int64) (string, error) {
	content, err := io.ReadAll(io.LimitReader(part, limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(content)) > limit {
		return "", errors.New("field exceeds limit")
	}
	return string(content), nil
}

// writeWorkerArtifactError 映射 Artifact 上传错误；默认回落到 Worker 执行错误。
func (server *Server) writeWorkerArtifactError(
	responseWriter http.ResponseWriter, request *http.Request, err error,
) {
	switch {
	case errors.Is(err, execution.ErrArtifactInvalid):
		writeError(responseWriter, http.StatusBadRequest, codeInvalidRequest,
			"artifact upload is invalid", nil)
	case errors.Is(err, execution.ErrArtifactTooLarge):
		writeError(responseWriter, http.StatusRequestEntityTooLarge, codePayloadTooLarge,
			"artifact file is too large",
			map[string]any{"limit_bytes": execution.MaxArtifactFileBytes})
	case errors.Is(err, execution.ErrArtifactLimitExceeded):
		writeError(responseWriter, http.StatusRequestEntityTooLarge, codePayloadTooLarge,
			"artifact storage limit exceeded", nil)
	case errors.Is(err, execution.ErrArtifactChecksumMismatch):
		writeError(responseWriter, http.StatusConflict, codeArtifactConflict,
			"artifact checksum or size does not match",
			map[string]any{"reason": "checksum_mismatch"})
	case errors.Is(err, execution.ErrArtifactUploadInProgress):
		writeError(responseWriter, http.StatusConflict, codeArtifactConflict,
			"artifact upload is already in progress",
			map[string]any{"reason": "upload_in_progress"})
	case errors.Is(err, execution.ErrArtifactConflict):
		writeError(responseWriter, http.StatusConflict, codeArtifactConflict,
			"artifact id conflicts with an existing artifact",
			map[string]any{"reason": "artifact_conflict"})
	case errors.Is(err, execution.ErrArtifactStorageNotConfigured):
		writeError(responseWriter, http.StatusServiceUnavailable, codeServiceUnavailable,
			"artifact storage is not configured", nil)
	default:
		server.writeWorkerExecutionError(responseWriter, request, err)
	}
}
