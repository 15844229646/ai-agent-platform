package httpapi_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

func sha256HexHTTP(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// uploadArtifactHTTP 发送 multipart 上传；字段顺序固定为元数据在前、file 最后。
func (env *apiEnv) uploadArtifactHTTP(
	executionID, workerToken, claimToken string,
	fields map[string]string, fileContent []byte,
) *httptest.ResponseRecorder {
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	orderedFields := []string{"artifact_id", "artifact_type", "sha256", "size_bytes", "metadata"}
	written := make(map[string]struct{}, len(fields))
	for _, name := range orderedFields {
		if value, ok := fields[name]; ok {
			writer.WriteField(name, value)
			written[name] = struct{}{}
		}
	}
	for name, value := range fields {
		if _, ok := written[name]; !ok {
			writer.WriteField(name, value)
		}
	}
	part, err := writer.CreateFormFile("file", "artifact.bin")
	if err != nil {
		panic(err)
	}
	part.Write(fileContent)
	writer.Close()

	request := httptest.NewRequest(http.MethodPost,
		"http://127.0.0.1:8765/api/v1/worker/executions/"+executionID+"/artifacts",
		&buffer)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+workerToken)
	if claimToken != "" {
		request.Header.Set("X-Execution-Claim-Token", claimToken)
	}
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	return recorder
}

func (env *apiEnv) artifactDownloadPath(
	projectID, taskID, executionID, artifactID string,
) string {
	return "/api/v1/projects/" + projectID + "/tasks/" + taskID +
		"/executions/" + executionID + "/artifacts/" + artifactID + "/download"
}

type artifactUploadPayload struct {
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

func TestWorkerArtifactUploadAndDownloadHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "artifact-exec", env.projectPath("artifact-exec"))
	env.seedTask(t, project.ID, "task-artifact", "")
	_, workerToken := env.pairWorker(t, "artifact-worker")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}

	content := []byte("diff --git a/main.go b/main.go\n")
	artifactID := domain.NewID()
	recorder := env.uploadArtifactHTTP(claim.ExecutionID, workerToken, claim.ClaimToken,
		map[string]string{
			"artifact_id":   artifactID,
			"artifact_type": "git_diff",
			"sha256":        sha256HexHTTP(content),
			"size_bytes":    itoaHTTP(len(content)),
			"metadata":      `{"files":1}`,
		}, content)
	if recorder.Code != http.StatusOK {
		t.Fatalf("upload status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var uploaded artifactUploadPayload
	if err := json.Unmarshal(recorder.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("decode upload: %v", err)
	}
	if uploaded.Status != "ready" || uploaded.Duplicate || uploaded.SHA256 != sha256HexHTTP(content) {
		t.Fatalf("upload payload = %+v", uploaded)
	}
	if strings.Contains(recorder.Body.String(), "file_path") ||
		strings.Contains(recorder.Body.String(), env.artifactsDir) {
		t.Errorf("upload response leaked storage path: %s", recorder.Body.String())
	}

	storedPath := filepath.Join(env.artifactsDir, claim.ExecutionID, artifactID+".bin")
	if _, err := os.Stat(storedPath); err != nil {
		t.Errorf("stored file missing: %v", err)
	}

	// 列表返回可信 Hash 与下载路径，不暴露磁盘路径。
	listRecorder := env.do(t, http.MethodGet,
		"/api/v1/projects/"+project.ID+"/tasks/"+claim.TaskID+
			"/executions/"+claim.ExecutionID+"/artifacts", nil)
	if listRecorder.Code != http.StatusOK {
		t.Fatalf("list status = %d", listRecorder.Code)
	}
	var list struct {
		Items []struct {
			ID          string `json:"id"`
			SHA256      string `json:"sha256"`
			DownloadURL string `json:"download_url"`
		} `json:"items"`
	}
	if err := json.Unmarshal(listRecorder.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 1 || list.Items[0].SHA256 != sha256HexHTTP(content) ||
		!strings.HasSuffix(list.Items[0].DownloadURL, "/download") {
		t.Fatalf("list items = %+v", list.Items)
	}
	if strings.Contains(listRecorder.Body.String(), env.artifactsDir) ||
		strings.Contains(listRecorder.Body.String(), "file_path") {
		t.Errorf("list leaked storage path: %s", listRecorder.Body.String())
	}

	downloadRecorder := env.do(t, http.MethodGet, list.Items[0].DownloadURL, nil)
	if downloadRecorder.Code != http.StatusOK {
		t.Fatalf("download status = %d, body = %s",
			downloadRecorder.Code, downloadRecorder.Body.String())
	}
	if !bytes.Equal(downloadRecorder.Body.Bytes(), content) {
		t.Errorf("downloaded content mismatch: %q", downloadRecorder.Body.String())
	}
	if contentType := downloadRecorder.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/plain") {
		t.Errorf("content-type = %q", contentType)
	}
	if disposition := downloadRecorder.Header().Get("Content-Disposition"); !strings.Contains(disposition, "attachment") ||
		!strings.Contains(disposition, artifactID) {
		t.Errorf("content-disposition = %q", disposition)
	}
	if downloadRecorder.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing nosniff header")
	}

	// Range 下载应返回 206 与部分内容。
	rangeRequest := httptest.NewRequest(http.MethodGet,
		"http://127.0.0.1:8765"+list.Items[0].DownloadURL, nil)
	rangeRequest.Header.Set("Range", "bytes=0-3")
	rangeRecorder := httptest.NewRecorder()
	env.handler.ServeHTTP(rangeRecorder, rangeRequest)
	if rangeRecorder.Code != http.StatusPartialContent {
		t.Errorf("range status = %d, want 206", rangeRecorder.Code)
	}
	if rangeRecorder.Body.String() != string(content[:4]) {
		t.Errorf("range body = %q", rangeRecorder.Body.String())
	}

	// 重复上传：不重复写盘。
	duplicate := env.uploadArtifactHTTP(claim.ExecutionID, workerToken, claim.ClaimToken,
		map[string]string{
			"artifact_id":   artifactID,
			"artifact_type": "git_diff",
			"sha256":        sha256HexHTTP(content),
			"size_bytes":    itoaHTTP(len(content)),
		}, content)
	if duplicate.Code != http.StatusOK {
		t.Fatalf("duplicate status = %d", duplicate.Code)
	}
	var duplicatePayload artifactUploadPayload
	if err := json.Unmarshal(duplicate.Body.Bytes(), &duplicatePayload); err != nil {
		t.Fatalf("decode duplicate: %v", err)
	}
	if !duplicatePayload.Duplicate {
		t.Errorf("duplicate flag = false")
	}
}

func TestWorkerArtifactUploadValidationHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "artifact-errors", env.projectPath("artifact-errors"))
	env.seedTask(t, project.ID, "task-artifact-errors", "")
	_, workerToken := env.pairWorker(t, "artifact-errors-worker")
	_, otherToken := env.pairWorker(t, "artifact-errors-other")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}
	content := []byte("hello")

	validFields := func() map[string]string {
		return map[string]string{
			"artifact_id":   domain.NewID(),
			"artifact_type": "git_diff",
			"sha256":        sha256HexHTTP(content),
			"size_bytes":    "5",
		}
	}

	cases := []struct {
		name       string
		token      string
		claimToken string
		fields     map[string]string
		content    []byte
		wantStatus int
		wantCode   string
	}{
		{
			name: "missing claim token", token: workerToken, claimToken: "",
			fields: validFields(), content: content,
			wantStatus: http.StatusBadRequest, wantCode: "invalid_request",
		},
		{
			name: "wrong claim token", token: workerToken, claimToken: "ct_wrong",
			fields: validFields(), content: content,
			wantStatus: http.StatusConflict, wantCode: "not_lease_holder",
		},
		{
			name: "cross worker", token: otherToken, claimToken: claim.ClaimToken,
			fields: validFields(), content: content,
			wantStatus: http.StatusNotFound, wantCode: "execution_not_found",
		},
		{
			name: "unknown field", token: workerToken, claimToken: claim.ClaimToken,
			fields: func() map[string]string {
				fields := validFields()
				fields["worker_id"] = "spoof"
				return fields
			}(),
			content: content, wantStatus: http.StatusBadRequest, wantCode: "invalid_request",
		},
		{
			name: "unknown type", token: workerToken, claimToken: claim.ClaimToken,
			fields: func() map[string]string {
				fields := validFields()
				fields["artifact_type"] = "screenshot"
				return fields
			}(),
			content: content, wantStatus: http.StatusBadRequest, wantCode: "invalid_request",
		},
		{
			name: "hash mismatch", token: workerToken, claimToken: claim.ClaimToken,
			fields: func() map[string]string {
				fields := validFields()
				fields["sha256"] = sha256HexHTTP([]byte("other"))
				return fields
			}(),
			content: content, wantStatus: http.StatusConflict, wantCode: "conflict",
		},
		{
			name: "size mismatch", token: workerToken, claimToken: claim.ClaimToken,
			fields: func() map[string]string {
				fields := validFields()
				fields["size_bytes"] = "99"
				return fields
			}(),
			content: content, wantStatus: http.StatusConflict, wantCode: "conflict",
		},
		{
			name: "declared too large", token: workerToken, claimToken: claim.ClaimToken,
			fields: func() map[string]string {
				fields := validFields()
				fields["size_bytes"] = "16777217"
				return fields
			}(),
			content: content, wantStatus: http.StatusRequestEntityTooLarge, wantCode: "payload_too_large",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := env.uploadArtifactHTTP(
				claim.ExecutionID, testCase.token, testCase.claimToken,
				testCase.fields, testCase.content)
			if recorder.Code != testCase.wantStatus {
				t.Fatalf("status = %d, want %d (body %s)",
					recorder.Code, testCase.wantStatus, recorder.Body.String())
			}
			payload := decodeError(t, recorder)
			if payload.Error.Code != testCase.wantCode {
				t.Errorf("code = %q, want %q", payload.Error.Code, testCase.wantCode)
			}
			if strings.Contains(recorder.Body.String(), env.artifactsDir) {
				t.Errorf("error leaked storage path: %s", recorder.Body.String())
			}
		})
	}

	// 没有 file part。
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	writer.WriteField("artifact_id", domain.NewID())
	writer.WriteField("artifact_type", "git_diff")
	writer.WriteField("sha256", sha256HexHTTP(content))
	writer.WriteField("size_bytes", "5")
	writer.Close()
	request := httptest.NewRequest(http.MethodPost,
		"http://127.0.0.1:8765/api/v1/worker/executions/"+claim.ExecutionID+"/artifacts", &buffer)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+workerToken)
	request.Header.Set("X-Execution-Claim-Token", claim.ClaimToken)
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Errorf("no file part status = %d, want 400", recorder.Code)
	}
}

func TestWorkerArtifactDownloadErrorsHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "artifact-download-errors", env.projectPath("artifact-download-errors"))
	env.seedTask(t, project.ID, "task-artifact-download", "")
	_, workerToken := env.pairWorker(t, "artifact-download-worker")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}
	now := domain.NowText()
	content := []byte("x")

	insertArtifact := func(id, status string) {
		t.Helper()
		if _, err := env.db.Exec(`
			INSERT INTO task_artifacts
			    (id, task_id, execution_id, artifact_type, status, file_path,
			     size_bytes, sha256, stored_sha256, upload_started_at, ready_at, created_at)
			VALUES (?, ?, ?, 'git_diff', ?, ?, ?, ?, '', ?, ?, ?)`,
			id, claim.TaskID, claim.ExecutionID, status,
			claim.ExecutionID+"/"+id+".bin", len(content), sha256HexHTTP(content),
			now, now, now); err != nil {
			t.Fatalf("insert artifact %s: %v", id, err)
		}
	}

	for _, status := range []string{"uploading", "failed"} {
		id := domain.NewID()
		insertArtifact(id, status)
		recorder := env.do(t, http.MethodGet,
			env.artifactDownloadPath(project.ID, claim.TaskID, claim.ExecutionID, id), nil)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("%s download status = %d, want 404", status, recorder.Code)
		}
		decodeReportError(t, recorder, "artifact_not_found")
	}

	// 不存在的 artifact。
	recorder := env.do(t, http.MethodGet,
		env.artifactDownloadPath(project.ID, claim.TaskID, claim.ExecutionID, domain.NewID()), nil)
	if recorder.Code != http.StatusNotFound {
		t.Errorf("missing download status = %d", recorder.Code)
	}

	// ready 但磁盘文件缺失。
	missingID := domain.NewID()
	insertArtifact(missingID, "ready")
	recorder = env.do(t, http.MethodGet,
		env.artifactDownloadPath(project.ID, claim.TaskID, claim.ExecutionID, missingID), nil)
	if recorder.Code != http.StatusNotFound {
		t.Errorf("missing file download status = %d", recorder.Code)
	}
	if strings.Contains(recorder.Body.String(), env.artifactsDir) {
		t.Errorf("missing file response leaked path: %s", recorder.Body.String())
	}

	// 跨 project / task / execution 必须 404。
	otherProject := env.createProject(t, "artifact-other", env.projectPath("artifact-other"))
	otherTask := "task-artifact-other"
	env.seedTask(t, otherProject.ID, otherTask, "")
	otherClaim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if otherClaim == nil {
		t.Fatal("other claim is nil")
	}
	for name, path := range map[string]string{
		"cross project":   env.artifactDownloadPath(otherProject.ID, claim.TaskID, claim.ExecutionID, missingID),
		"cross task":      env.artifactDownloadPath(project.ID, otherTask, claim.ExecutionID, missingID),
		"cross execution": env.artifactDownloadPath(project.ID, claim.TaskID, otherClaim.ExecutionID, missingID),
	} {
		recorder := env.do(t, http.MethodGet, path, nil)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("%s download status = %d, want 404", name, recorder.Code)
		}
	}
}

func TestWorkerArtifactUploadAndDownloadLargeFileHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "artifact-large", env.projectPath("artifact-large"))
	env.seedTask(t, project.ID, "task-artifact-large", "")
	_, workerToken := env.pairWorker(t, "artifact-large-worker")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}

	content := bytes.Repeat([]byte("0123456789abcdef"), 256*1024) // 4 MiB
	artifactID := domain.NewID()
	recorder := env.uploadArtifactHTTP(claim.ExecutionID, workerToken, claim.ClaimToken,
		map[string]string{
			"artifact_id":   artifactID,
			"artifact_type": "test_result",
			"sha256":        sha256HexHTTP(content),
			"size_bytes":    "4194304",
		}, content)
	if recorder.Code != http.StatusOK {
		t.Fatalf("large upload status = %d, body = %s", recorder.Code, recorder.Body.String())
	}

	download := env.do(t, http.MethodGet,
		env.artifactDownloadPath(project.ID, claim.TaskID, claim.ExecutionID, artifactID), nil)
	if download.Code != http.StatusOK {
		t.Fatalf("large download status = %d", download.Code)
	}
	if download.Body.Len() != len(content) {
		t.Errorf("downloaded bytes = %d, want %d", download.Body.Len(), len(content))
	}
}

func TestWorkerArtifactUploadConcurrentHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "artifact-race", env.projectPath("artifact-race"))
	env.seedTask(t, project.ID, "task-artifact-race", "")
	_, workerToken := env.pairWorker(t, "artifact-race-worker")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}
	artifactID := domain.NewID()
	contents := [][]byte{[]byte("first"), []byte("second")}

	var waitGroup sync.WaitGroup
	recorders := make([]*httptest.ResponseRecorder, len(contents))
	for index, content := range contents {
		waitGroup.Add(1)
		go func(slot int, payload []byte) {
			defer waitGroup.Done()
			recorders[slot] = env.uploadArtifactHTTP(
				claim.ExecutionID, workerToken, claim.ClaimToken,
				map[string]string{
					"artifact_id":   artifactID,
					"artifact_type": "git_diff",
					"sha256":        sha256HexHTTP(payload),
					"size_bytes":    itoaHTTP(len(payload)),
				}, payload)
		}(index, content)
	}
	waitGroup.Wait()

	successes := 0
	for index, recorder := range recorders {
		switch recorder.Code {
		case http.StatusOK:
			successes++
		case http.StatusConflict:
		default:
			t.Errorf("concurrent upload %d status = %d, body = %s",
				index, recorder.Code, recorder.Body.String())
		}
	}
	if successes != 1 {
		t.Fatalf("successes = %d, want 1", successes)
	}

	var count int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM task_artifacts WHERE id = ?`, artifactID).Scan(&count); err != nil {
		t.Fatalf("count artifact: %v", err)
	}
	if count != 1 {
		t.Errorf("artifact rows = %d", count)
	}
}

// itoaHTTP 避免在测试中为单个转换引入额外依赖。
func itoaHTTP(value int) string {
	if value == 0 {
		return "0"
	}
	digits := make([]byte, 0, 4)
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}

func TestWorkerArtifactUploadDisabledWorkerHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "artifact-disabled", env.projectPath("artifact-disabled"))
	env.seedTask(t, project.ID, "task-artifact-disabled", "")
	workerID, workerToken := env.pairWorker(t, "artifact-disabled-worker")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}
	if recorder := env.do(t, http.MethodPost, "/api/v1/workers/"+workerID+"/disable", nil); recorder.Code != http.StatusOK {
		t.Fatalf("disable status = %d", recorder.Code)
	}
	content := []byte("x")
	recorder := env.uploadArtifactHTTP(claim.ExecutionID, workerToken, claim.ClaimToken,
		map[string]string{
			"artifact_id":   domain.NewID(),
			"artifact_type": "git_diff",
			"sha256":        sha256HexHTTP(content),
			"size_bytes":    "1",
		}, content)
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("disabled worker upload status = %d, want 401", recorder.Code)
	}
}

func TestWorkerArtifactUploadIgnoresClientFileNameHTTP(t *testing.T) {
	env := newAPIEnv(t)
	project := env.createProject(t, "artifact-filename", env.projectPath("artifact-filename"))
	env.seedTask(t, project.ID, "task-artifact-filename", "")
	_, workerToken := env.pairWorker(t, "artifact-filename-worker")
	claim := decodeClaim(t, env.claimTask(workerToken, nil)).Claim
	if claim == nil {
		t.Fatal("claim is nil")
	}

	content := []byte("safe")
	artifactID := domain.NewID()
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	writer.WriteField("artifact_id", artifactID)
	writer.WriteField("artifact_type", "git_diff")
	writer.WriteField("sha256", sha256HexHTTP(content))
	writer.WriteField("size_bytes", "4")
	part, err := writer.CreateFormFile("file", `..\..\evil name.txt`)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	part.Write(content)
	writer.Close()

	request := httptest.NewRequest(http.MethodPost,
		"http://127.0.0.1:8765/api/v1/worker/executions/"+claim.ExecutionID+"/artifacts",
		&buffer)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+workerToken)
	request.Header.Set("X-Execution-Claim-Token", claim.ClaimToken)
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("upload status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "evil") {
		t.Errorf("response reflected client filename: %s", recorder.Body.String())
	}
	if _, err := os.Stat(filepath.Join(env.artifactsDir, claim.ExecutionID, artifactID+".bin")); err != nil {
		t.Errorf("artifact stored under unexpected path: %v", err)
	}
}
