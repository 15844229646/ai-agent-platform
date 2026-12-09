package execution_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

func sha256Hex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func uploadArtifact(
	t *testing.T, env *testEnv, claim *execution.ClaimResult,
	artifactID, artifactType, metadata string, content []byte,
) (*execution.ArtifactUploadResult, error) {
	t.Helper()
	return env.service.UploadArtifact(
		context.Background(), "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.ArtifactUpload{
			ID:             artifactID,
			Type:           artifactType,
			DeclaredSHA256: sha256Hex(content),
			DeclaredSize:   int64(len(content)),
			MetadataJSON:   metadata,
		},
		bytes.NewReader(content),
	)
}

func artifactPath(env *testEnv, executionID, artifactID string) string {
	return filepath.Join(env.artifactsDir, executionID, artifactID+".bin")
}

func insertReadyArtifact(
	t *testing.T, env *testEnv, taskID, executionID, artifactID string, sizeBytes int64,
) {
	t.Helper()
	now := domain.NowText()
	if _, err := env.db.Exec(`
		INSERT INTO task_artifacts
		    (id, task_id, execution_id, artifact_type, status, file_path, content,
		     size_bytes, sha256, stored_sha256, metadata_json, error_message,
		     upload_started_at, ready_at, created_at)
		VALUES (?, ?, ?, 'git_diff', 'ready', '', '', ?, '', 'stored', '{}', '', ?, ?, ?)`,
		artifactID, taskID, executionID, sizeBytes, now, now, now); err != nil {
		t.Fatalf("insert ready artifact %s: %v", artifactID, err)
	}
}

func TestUploadArtifactAndDownload(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact")
	content := []byte("diff --git a/main.go b/main.go\n")
	artifactID := domain.NewID()

	result, err := uploadArtifact(t, env, claim, artifactID, "git_diff", `{"files":1}`, content)
	if err != nil {
		t.Fatalf("upload artifact: %v", err)
	}
	if result.Status != "ready" || result.Duplicate {
		t.Fatalf("upload result = %+v", result)
	}
	if result.SizeBytes != int64(len(content)) || result.SHA256 != sha256Hex(content) {
		t.Errorf("upload result content = %+v", result)
	}

	var status, filePath, declaredHash, storedHash string
	var sizeBytes int64
	if err := env.db.QueryRow(`
		SELECT status, file_path, size_bytes, sha256, stored_sha256
		  FROM task_artifacts WHERE id = ?`, artifactID).
		Scan(&status, &filePath, &sizeBytes, &declaredHash, &storedHash); err != nil {
		t.Fatalf("read artifact row: %v", err)
	}
	if status != "ready" || storedHash != sha256Hex(content) || declaredHash != storedHash {
		t.Errorf("row = %q/%q/%q", status, declaredHash, storedHash)
	}
	if sizeBytes != int64(len(content)) {
		t.Errorf("size_bytes = %d", sizeBytes)
	}
	if strings.ContainsAny(filePath, ":\\") || filepath.IsAbs(filePath) {
		t.Errorf("file_path must be relative, got %q", filePath)
	}
	if filePath != claim.ExecutionID+"/"+artifactID+".bin" {
		t.Errorf("file_path = %q", filePath)
	}

	stored, err := os.ReadFile(artifactPath(env, claim.ExecutionID, artifactID))
	if err != nil {
		t.Fatalf("read stored file: %v", err)
	}
	if !bytes.Equal(stored, content) {
		t.Errorf("stored content mismatch")
	}

	download, err := env.service.OpenArtifactDownload(
		context.Background(), env.projectID, claim.TaskID, claim.ExecutionID, artifactID)
	if err != nil {
		t.Fatalf("open download: %v", err)
	}
	defer download.File.Close()
	downloaded, err := io.ReadAll(download.File)
	if err != nil {
		t.Fatalf("read download: %v", err)
	}
	if !bytes.Equal(downloaded, content) || download.ArtifactType != "git_diff" {
		t.Errorf("download = %q / %q", downloaded, download.ArtifactType)
	}

	list, err := env.service.ListExecutionArtifacts(
		context.Background(), env.projectID, claim.TaskID, claim.ExecutionID, 50, 0)
	if err != nil {
		t.Fatalf("list artifacts: %v", err)
	}
	if len(list.Items) != 1 || list.Items[0].StoredSHA256 != sha256Hex(content) {
		t.Errorf("list items = %+v", list.Items)
	}
}

func TestUploadArtifactEmptyFile(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-empty-artifact")
	id := domain.NewID()

	if _, err := uploadArtifact(t, env, claim, id, "final_report", "", nil); err != nil {
		t.Fatalf("upload empty artifact: %v", err)
	}
	stat, err := os.Stat(artifactPath(env, claim.ExecutionID, id))
	if err != nil || stat.Size() != 0 {
		t.Errorf("empty file stat = %+v / %v", stat, err)
	}
}

func TestUploadArtifactIntegrityMismatch(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-integrity")
	content := []byte("hello")
	ctx := context.Background()

	cases := []struct {
		name     string
		declared execution.ArtifactUpload
	}{
		{
			name: "size mismatch",
			declared: execution.ArtifactUpload{
				ID: domain.NewID(), Type: "git_diff",
				DeclaredSHA256: sha256Hex(content), DeclaredSize: int64(len(content) + 1),
			},
		},
		{
			name: "hash mismatch",
			declared: execution.ArtifactUpload{
				ID: domain.NewID(), Type: "git_diff",
				DeclaredSHA256: sha256Hex([]byte("other")), DeclaredSize: int64(len(content)),
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := env.service.UploadArtifact(
				ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
				testCase.declared, bytes.NewReader(content))
			if !errors.Is(err, execution.ErrArtifactChecksumMismatch) {
				t.Fatalf("upload = %v, want ErrArtifactChecksumMismatch", err)
			}
			var status, errorMessage string
			if err := env.db.QueryRow(`
				SELECT status, error_message FROM task_artifacts WHERE id = ?`,
				testCase.declared.ID).Scan(&status, &errorMessage); err != nil {
				t.Fatalf("read failed row: %v", err)
			}
			if status != "failed" || errorMessage == "" {
				t.Errorf("row = %q / %q", status, errorMessage)
			}
			if _, statErr := os.Stat(artifactPath(env, claim.ExecutionID, testCase.declared.ID)); !os.IsNotExist(statErr) {
				t.Errorf("final file should not exist: %v", statErr)
			}
		})
	}
}

func TestUploadArtifactValidation(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-validation")
	content := []byte("x")
	validID := domain.NewID()
	ctx := context.Background()

	cases := []struct {
		name   string
		upload execution.ArtifactUpload
	}{
		{name: "invalid id", upload: execution.ArtifactUpload{
			ID: "not-a-uuid", Type: "git_diff",
			DeclaredSHA256: sha256Hex(content), DeclaredSize: 1,
		}},
		{name: "non v7 id", upload: execution.ArtifactUpload{
			ID: "01890f47-6f5d-4c4d-9d3d-1b1f9c8a7b6c", Type: "git_diff",
			DeclaredSHA256: sha256Hex(content), DeclaredSize: 1,
		}},
		{name: "unknown type", upload: execution.ArtifactUpload{
			ID: validID, Type: "screenshot",
			DeclaredSHA256: sha256Hex(content), DeclaredSize: 1,
		}},
		{name: "bad hash", upload: execution.ArtifactUpload{
			ID: validID, Type: "git_diff", DeclaredSHA256: "xyz", DeclaredSize: 1,
		}},
		{name: "negative size", upload: execution.ArtifactUpload{
			ID: validID, Type: "git_diff", DeclaredSHA256: sha256Hex(content), DeclaredSize: -1,
		}},
		{name: "metadata array", upload: execution.ArtifactUpload{
			ID: validID, Type: "git_diff", DeclaredSHA256: sha256Hex(content),
			DeclaredSize: 1, MetadataJSON: `[1,2]`,
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := env.service.UploadArtifact(
				ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
				testCase.upload, bytes.NewReader(content))
			if !errors.Is(err, execution.ErrArtifactInvalid) &&
				!errors.Is(err, execution.ErrArtifactTooLarge) {
				t.Fatalf("upload = %v, want invalid/too large", err)
			}
		})
	}

	tooLarge := execution.ArtifactUpload{
		ID: validID, Type: "git_diff",
		DeclaredSHA256: sha256Hex(content), DeclaredSize: execution.MaxArtifactFileBytes + 1,
	}
	if _, err := env.service.UploadArtifact(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, tooLarge, bytes.NewReader(content),
	); !errors.Is(err, execution.ErrArtifactTooLarge) {
		t.Fatalf("declared too large = %v", err)
	}
}

func TestUploadArtifactIdempotencyAndRetry(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-idem")
	content := []byte("same content")
	id := domain.NewID()
	ctx := context.Background()

	first, err := uploadArtifact(t, env, claim, id, "git_diff", "", content)
	if err != nil {
		t.Fatalf("first upload: %v", err)
	}
	second, err := uploadArtifact(t, env, claim, id, "git_diff", "", content)
	if err != nil {
		t.Fatalf("duplicate upload: %v", err)
	}
	if !second.Duplicate || second.SHA256 != first.SHA256 {
		t.Errorf("duplicate = %+v", second)
	}

	if _, err := uploadArtifact(t, env, claim, id, "git_diff", "", []byte("different!")); !errors.Is(
		err, execution.ErrArtifactChecksumMismatch) {
		t.Fatalf("different content = %v, want ErrArtifactChecksumMismatch", err)
	}
	var count int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM task_artifacts WHERE id = ?`, id).Scan(&count); err != nil {
		t.Fatalf("count artifact: %v", err)
	}
	if count != 1 {
		t.Errorf("artifact rows = %d, want 1", count)
	}

	// failed 记录允许用同 id 重试。
	retryID := domain.NewID()
	if _, err := env.service.UploadArtifact(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.ArtifactUpload{
			ID: retryID, Type: "git_diff",
			DeclaredSHA256: sha256Hex(content), DeclaredSize: int64(len(content) + 1),
		}, bytes.NewReader(content)); !errors.Is(err, execution.ErrArtifactChecksumMismatch) {
		t.Fatalf("failing upload = %v", err)
	}
	retried, err := uploadArtifact(t, env, claim, retryID, "git_diff", "", content)
	if err != nil || retried.Status != "ready" {
		t.Fatalf("retry upload = %+v / %v", retried, err)
	}

	// 正在上传（未超时）的同 id 请求被拒绝。
	inProgressID := domain.NewID()
	now := domain.NowText()
	if _, err := env.db.Exec(`
		INSERT INTO task_artifacts
		    (id, task_id, execution_id, artifact_type, status, size_bytes, sha256,
		     upload_started_at, created_at)
		VALUES (?, ?, ?, 'git_diff', 'uploading', 1, '', ?, ?)`,
		inProgressID, claim.TaskID, claim.ExecutionID, now, now); err != nil {
		t.Fatalf("insert in-progress artifact: %v", err)
	}
	if _, err := uploadArtifact(t, env, claim, inProgressID, "git_diff", "", content); !errors.Is(
		err, execution.ErrArtifactUploadInProgress) {
		t.Fatalf("in progress = %v", err)
	}

	// 超时的 uploading 允许接管。
	staleID := domain.NewID()
	past := domain.FormatTime(time.Now().UTC().Add(-2 * execution.ArtifactUploadTimeout))
	if _, err := env.db.Exec(`
		INSERT INTO task_artifacts
		    (id, task_id, execution_id, artifact_type, status, size_bytes, sha256,
		     upload_started_at, created_at)
		VALUES (?, ?, ?, 'git_diff', 'uploading', 1, '', ?, ?)`,
		staleID, claim.TaskID, claim.ExecutionID, past, past); err != nil {
		t.Fatalf("insert stale artifact: %v", err)
	}
	taken, err := uploadArtifact(t, env, claim, staleID, "git_diff", "", content)
	if err != nil || taken.Status != "ready" {
		t.Fatalf("takeover upload = %+v / %v", taken, err)
	}

	// 同 id 属于其他 execution → 冲突。
	otherClaim := claimedForReport(t, env, "task-artifact-other")
	if _, err := uploadArtifact(t, env, otherClaim, id, "git_diff", "", content); !errors.Is(
		err, execution.ErrArtifactConflict) {
		t.Fatalf("cross execution id = %v, want ErrArtifactConflict", err)
	}
}

func TestUploadArtifactAuthorization(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-auth")
	content := []byte("x")
	upload := func(agentID, token string) error {
		_, err := env.service.UploadArtifact(
			context.Background(), agentID, claim.ExecutionID, token,
			execution.ArtifactUpload{
				ID: domain.NewID(), Type: "git_diff",
				DeclaredSHA256: sha256Hex(content), DeclaredSize: 1,
			}, bytes.NewReader(content))
		return err
	}

	if err := upload("agent-2", claim.ClaimToken); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other worker = %v", err)
	}
	if err := upload("agent-1", "ct_wrong"); !errors.Is(err, domain.ErrNotLeaseHolder) {
		t.Errorf("wrong token = %v", err)
	}
	expireLease(t, env, claim.ExecutionID)
	if err := upload("agent-1", claim.ClaimToken); !errors.Is(err, domain.ErrLeaseExpired) {
		t.Errorf("expired lease = %v", err)
	}

	second := claimedForReport(t, env, "task-artifact-auth-2")
	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested = 1 WHERE id = ?`, second.TaskID); err != nil {
		t.Fatalf("request cancel: %v", err)
	}
	if _, err := env.service.UploadArtifact(
		context.Background(), "agent-1", second.ExecutionID, second.ClaimToken,
		execution.ArtifactUpload{
			ID: domain.NewID(), Type: "git_diff",
			DeclaredSHA256: sha256Hex(content), DeclaredSize: 1,
		}, bytes.NewReader(content)); !errors.Is(err, domain.ErrCancelRequested) {
		t.Errorf("cancelled task = %v", err)
	}
}

func TestUploadArtifactLimits(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-limits")

	for index := 0; index < execution.MaxArtifactsPerExecution; index++ {
		insertReadyArtifact(t, env, claim.TaskID, claim.ExecutionID,
			"existing-"+itoaTest(index), 0)
	}
	content := []byte("x")
	if _, err := uploadArtifact(t, env, claim, domain.NewID(), "git_diff", "", content); !errors.Is(
		err, execution.ErrArtifactLimitExceeded) {
		t.Fatalf("count limit = %v", err)
	}

	// execution 容量上限：清掉数量限制的影响，单独验证 SUM。
	countEnv := newTestEnv(t)
	countClaim := claimedForReport(t, countEnv, "task-artifact-bytes")
	insertReadyArtifact(t, countEnv, countClaim.TaskID, countClaim.ExecutionID,
		"big-inline", execution.MaxExecutionArtifactBytes)
	if _, err := uploadArtifact(t, countEnv, countClaim, domain.NewID(), "git_diff", "", content); !errors.Is(
		err, execution.ErrArtifactLimitExceeded) {
		t.Fatalf("execution bytes limit = %v", err)
	}

	// 全局容量上限。
	globalEnv := newTestEnv(t)
	globalClaim := claimedForReport(t, globalEnv, "task-artifact-global")
	otherClaim := claimedForReport(t, globalEnv, "task-artifact-global-other")
	insertReadyArtifact(t, globalEnv, otherClaim.TaskID, otherClaim.ExecutionID,
		"global-big", execution.MaxTotalArtifactBytes)
	if _, err := uploadArtifact(t, globalEnv, globalClaim, domain.NewID(), "git_diff", "", content); !errors.Is(
		err, execution.ErrArtifactLimitExceeded) {
		t.Fatalf("global bytes limit = %v", err)
	}
}

func TestUploadArtifactPathSafety(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-paths")
	content := []byte("x")
	id := domain.NewID()
	if _, err := uploadArtifact(t, env, claim, id, "git_diff", "", content); err != nil {
		t.Fatalf("upload: %v", err)
	}
	ctx := context.Background()

	// 篡改 file_path 为路径穿越 / 绝对路径，下载必须拒绝。
	now := domain.NowText()
	for name, filePath := range map[string]string{
		"parent escape": "../outside.bin",
		"absolute":      filepath.ToSlash(filepath.Join(env.artifactsDir, "abs.bin")),
		"nested escape": claim.ExecutionID + "/../../outside.bin",
	} {
		tamperedID := domain.NewID()
		if _, err := env.db.Exec(`
			INSERT INTO task_artifacts
			    (id, task_id, execution_id, artifact_type, status, file_path,
			     size_bytes, sha256, stored_sha256, upload_started_at, ready_at, created_at)
			VALUES (?, ?, ?, 'git_diff', 'ready', ?, ?, ?, '', ?, ?, ?)`,
			tamperedID, claim.TaskID, claim.ExecutionID, filePath,
			len(content), sha256Hex(content), now, now, now); err != nil {
			t.Fatalf("%s insert: %v", name, err)
		}
		if _, err := env.service.OpenArtifactDownload(
			ctx, env.projectID, claim.TaskID, claim.ExecutionID, tamperedID); !errors.Is(
			err, execution.ErrArtifactNotFound) {
			t.Errorf("%s download = %v, want not found", name, err)
		}
	}

	// symlink / junction 逃逸：预期路径被替换成指向外部的链接。
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.bin")
	if err := os.WriteFile(outsideFile, content, 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	linkID := domain.NewID()
	linkPath := artifactPath(env, claim.ExecutionID, linkID)
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		t.Fatalf("mkdir link dir: %v", err)
	}
	linkCreated := false
	if runtime.GOOS == "windows" {
		// Windows 创建 symlink 可能需要管理员/开发者模式；失败则跳过。
		command := exec.Command("cmd", "/c", "mklink", linkPath, outsideFile)
		if err := command.Run(); err == nil {
			linkCreated = true
		}
	} else if err := os.Symlink(outsideFile, linkPath); err == nil {
		linkCreated = true
	}
	if !linkCreated {
		t.Log("symlink not available; skipping symlink escape case")
	} else {
		if _, err := env.db.Exec(`
			INSERT INTO task_artifacts
			    (id, task_id, execution_id, artifact_type, status, file_path,
			     size_bytes, sha256, stored_sha256, upload_started_at, ready_at, created_at)
			VALUES (?, ?, ?, 'git_diff', 'ready', ?, ?, ?, '', ?, ?, ?)`,
			linkID, claim.TaskID, claim.ExecutionID,
			claim.ExecutionID+"/"+linkID+".bin", len(content), sha256Hex(content),
			now, now, now); err != nil {
			t.Fatalf("insert symlink artifact: %v", err)
		}
		if _, err := env.service.OpenArtifactDownload(
			ctx, env.projectID, claim.TaskID, claim.ExecutionID, linkID); !errors.Is(
			err, execution.ErrArtifactNotFound) {
			t.Errorf("symlink escape download = %v, want not found", err)
		}
	}

	if runtime.GOOS == "windows" {
		junctionClaim := claimedForReport(t, env, "task-artifact-junction")
		outsideDir := t.TempDir()
		junctionID := domain.NewID()
		if err := os.WriteFile(filepath.Join(outsideDir, junctionID+".bin"), content, 0o600); err != nil {
			t.Fatalf("write junction target: %v", err)
		}
		junctionPath := filepath.Join(env.artifactsDir, junctionClaim.ExecutionID)
		command := exec.Command("cmd", "/c", "mklink", "/J", junctionPath, outsideDir)
		if err := command.Run(); err != nil {
			t.Log("junction creation not available; skipping junction escape case")
		} else {
			if _, err := env.db.Exec(`
				INSERT INTO task_artifacts
				    (id, task_id, execution_id, artifact_type, status, file_path,
				     size_bytes, sha256, stored_sha256, upload_started_at, ready_at, created_at)
				VALUES (?, ?, ?, 'git_diff', 'ready', ?, ?, ?, '', ?, ?, ?)`,
				junctionID, junctionClaim.TaskID, junctionClaim.ExecutionID,
				junctionClaim.ExecutionID+"/"+junctionID+".bin", len(content),
				sha256Hex(content), now, now, now); err != nil {
				t.Fatalf("insert junction artifact: %v", err)
			}
			if _, err := env.service.OpenArtifactDownload(
				ctx, env.projectID, junctionClaim.TaskID, junctionClaim.ExecutionID,
				junctionID); !errors.Is(err, execution.ErrArtifactNotFound) {
				t.Errorf("junction escape download = %v, want not found", err)
			}

			// 上传时目录被替换为 junction，也必须拒绝，且根外不落盘。
			uploadClaim := claimedForReport(t, env, "task-artifact-junction-upload")
			uploadOutside := t.TempDir()
			uploadJunction := filepath.Join(env.artifactsDir, uploadClaim.ExecutionID)
			command = exec.Command("cmd", "/c", "mklink", "/J", uploadJunction, uploadOutside)
			if err := command.Run(); err == nil {
				if _, err := uploadArtifact(t, env, uploadClaim, domain.NewID(),
					"git_diff", "", content); !errors.Is(err, execution.ErrArtifactConflict) {
					t.Errorf("junction upload = %v, want ErrArtifactConflict", err)
				}
				entries, _ := os.ReadDir(uploadOutside)
				if len(entries) != 0 {
					t.Errorf("junction upload wrote outside root: %d files", len(entries))
				}
			} else {
				t.Log("junction creation for upload not available; skipping")
			}
		}
	}
}

func TestUploadArtifactConcurrentSameID(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-race")
	id := domain.NewID()
	ctx := context.Background()
	contents := [][]byte{[]byte("first"), []byte("second")}

	var waitGroup sync.WaitGroup
	errs := make([]error, len(contents))
	for index, content := range contents {
		waitGroup.Add(1)
		go func(slot int, payload []byte) {
			defer waitGroup.Done()
			_, errs[slot] = env.service.UploadArtifact(
				ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
				execution.ArtifactUpload{
					ID: id, Type: "git_diff",
					DeclaredSHA256: sha256Hex(payload),
					DeclaredSize:   int64(len(payload)),
				}, bytes.NewReader(payload))
		}(index, content)
	}
	waitGroup.Wait()

	successes := 0
	for index, err := range errs {
		if err == nil {
			successes++
			continue
		}
		if !errors.Is(err, execution.ErrArtifactUploadInProgress) &&
			!errors.Is(err, execution.ErrArtifactChecksumMismatch) &&
			!errors.Is(err, execution.ErrArtifactConflict) {
			t.Errorf("concurrent upload %d = %v", index, err)
		}
	}
	if successes != 1 {
		t.Fatalf("successes = %d, want 1", successes)
	}
	var count int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM task_artifacts WHERE id = ?`, id).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Errorf("artifact rows = %d", count)
	}
}

// blockingReader 在第一次 Read 时通知测试，然后阻塞直到放行。
type blockingReader struct {
	data    []byte
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (reader *blockingReader) Read(target []byte) (int, error) {
	reader.once.Do(func() { close(reader.started) })
	<-reader.release
	if len(reader.data) == 0 {
		return 0, io.EOF
	}
	written := copy(target, reader.data)
	reader.data = reader.data[written:]
	return written, nil
}

func TestUploadArtifactCancelAndReclaimConcurrent(t *testing.T) {
	env := newTestEnv(t)
	content := []byte("slow upload")
	ctx := context.Background()

	// 取消与上传并发：上传进入文件 IO 后请求取消，最终不得 ready。
	cancelClaim := claimedForReport(t, env, "task-artifact-cancel")
	reader := &blockingReader{
		data: content, started: make(chan struct{}), release: make(chan struct{}),
	}
	cancelErr := make(chan error, 1)
	go func() {
		_, err := env.service.UploadArtifact(
			ctx, "agent-1", cancelClaim.ExecutionID, cancelClaim.ClaimToken,
			execution.ArtifactUpload{
				ID: domain.NewID(), Type: "git_diff",
				DeclaredSHA256: sha256Hex(content), DeclaredSize: int64(len(content)),
			}, reader)
		cancelErr <- err
	}()
	<-reader.started
	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested = 1 WHERE id = ?`, cancelClaim.TaskID); err != nil {
		t.Fatalf("request cancel: %v", err)
	}
	close(reader.release)
	if err := <-cancelErr; !errors.Is(err, domain.ErrCancelRequested) {
		t.Fatalf("cancel upload = %v, want ErrCancelRequested", err)
	}
	var ready int
	if err := env.db.QueryRow(`
		SELECT COUNT(*) FROM task_artifacts
		 WHERE execution_id = ? AND status = 'ready'`, cancelClaim.ExecutionID).Scan(&ready); err != nil {
		t.Fatalf("count ready: %v", err)
	}
	if ready != 0 {
		t.Errorf("ready artifacts after cancel = %d", ready)
	}

	// 租约回收与上传并发：回收后上传不得 ready。
	reclaimClaim := claimedForReport(t, env, "task-artifact-reclaim")
	reader = &blockingReader{
		data: content, started: make(chan struct{}), release: make(chan struct{}),
	}
	reclaimErr := make(chan error, 1)
	go func() {
		_, err := env.service.UploadArtifact(
			ctx, "agent-1", reclaimClaim.ExecutionID, reclaimClaim.ClaimToken,
			execution.ArtifactUpload{
				ID: domain.NewID(), Type: "git_diff",
				DeclaredSHA256: sha256Hex(content), DeclaredSize: int64(len(content)),
			}, reader)
		reclaimErr <- err
	}()
	<-reader.started
	expireLease(t, env, reclaimClaim.ExecutionID)
	if _, err := env.service.ReclaimExpiredExecution(ctx, reclaimClaim.ExecutionID); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	close(reader.release)
	if err := <-reclaimErr; !errors.Is(err, domain.ErrExecutionEnded) {
		t.Fatalf("reclaim upload = %v, want ErrExecutionEnded", err)
	}
	if err := env.db.QueryRow(`
		SELECT COUNT(*) FROM task_artifacts
		 WHERE execution_id = ? AND status = 'ready'`, reclaimClaim.ExecutionID).Scan(&ready); err != nil {
		t.Fatalf("count ready after reclaim: %v", err)
	}
	if ready != 0 {
		t.Errorf("ready artifacts after reclaim = %d", ready)
	}
}

func TestCleanupArtifacts(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-cleanup")
	content := []byte("artifact")
	id := domain.NewID()
	if _, err := uploadArtifact(t, env, claim, id, "git_diff", "", content); err != nil {
		t.Fatalf("upload: %v", err)
	}

	// 超时 uploading + 旧 tmp + 孤儿文件。
	staleID := domain.NewID()
	past := time.Now().UTC().Add(-2 * execution.ArtifactUploadTimeout)
	if _, err := env.db.Exec(`
		INSERT INTO task_artifacts
		    (id, task_id, execution_id, artifact_type, status, size_bytes, sha256,
		     upload_started_at, created_at)
		VALUES (?, ?, ?, 'git_diff', 'uploading', 1, '', ?, ?)`,
		staleID, claim.TaskID, claim.ExecutionID,
		domain.FormatTime(past), domain.FormatTime(past)); err != nil {
		t.Fatalf("insert stale: %v", err)
	}
	oldTemp := filepath.Join(env.artifactsDir, claim.ExecutionID, "stale.tmp")
	if err := os.WriteFile(oldTemp, []byte("tmp"), 0o600); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	if err := os.Chtimes(oldTemp, past, past); err != nil {
		t.Fatalf("chtimes temp: %v", err)
	}
	orphan := filepath.Join(env.artifactsDir, claim.ExecutionID, "orphan.bin")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatalf("write orphan: %v", err)
	}
	if err := os.Chtimes(orphan, past, past); err != nil {
		t.Fatalf("chtimes orphan: %v", err)
	}

	// ready 但文件缺失。
	missingID := domain.NewID()
	now := domain.NowText()
	if _, err := env.db.Exec(`
		INSERT INTO task_artifacts
		    (id, task_id, execution_id, artifact_type, status, file_path,
		     size_bytes, sha256, stored_sha256, upload_started_at, ready_at, created_at)
		VALUES (?, ?, ?, 'git_diff', 'ready', ?, 1, ?, 'stored', ?, ?, ?)`,
		missingID, claim.TaskID, claim.ExecutionID,
		claim.ExecutionID+"/"+missingID+".bin", sha256Hex(content), now, now, now); err != nil {
		t.Fatalf("insert missing: %v", err)
	}

	first, err := env.service.CleanupArtifacts(context.Background())
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if first.StaleUploads < 1 || first.RemovedTemps < 1 ||
		first.RemovedOrphans < 1 || first.MissingFiles < 1 {
		t.Errorf("cleanup result = %+v", first)
	}
	if _, err := os.Stat(oldTemp); !os.IsNotExist(err) {
		t.Errorf("stale temp still exists: %v", err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Errorf("orphan still exists: %v", err)
	}
	// 正常 ready 文件必须保留。
	if _, err := os.Stat(artifactPath(env, claim.ExecutionID, id)); err != nil {
		t.Errorf("ready file was removed: %v", err)
	}
	var staleStatus, missingStatus string
	if err := env.db.QueryRow(
		`SELECT status FROM task_artifacts WHERE id = ?`, staleID).Scan(&staleStatus); err != nil {
		t.Fatalf("read stale status: %v", err)
	}
	if err := env.db.QueryRow(
		`SELECT status FROM task_artifacts WHERE id = ?`, missingID).Scan(&missingStatus); err != nil {
		t.Fatalf("read missing status: %v", err)
	}
	if staleStatus != "failed" || missingStatus != "failed" {
		t.Errorf("cleanup statuses = %q / %q", staleStatus, missingStatus)
	}

	// 可重复执行。
	if _, err := env.service.CleanupArtifacts(context.Background()); err != nil {
		t.Fatalf("second cleanup: %v", err)
	}
}

func TestUploadArtifactStorageNotConfigured(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-nostorage")
	serviceWithoutStorage := execution.NewService(env.db, execution.Config{LeaseSeconds: 300}, nil)
	content := []byte("x")

	_, err := serviceWithoutStorage.UploadArtifact(
		context.Background(), "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.ArtifactUpload{
			ID: domain.NewID(), Type: "git_diff",
			DeclaredSHA256: sha256Hex(content), DeclaredSize: 1,
		}, bytes.NewReader(content))
	if !errors.Is(err, execution.ErrArtifactStorageNotConfigured) {
		t.Fatalf("upload without storage = %v", err)
	}
	if _, err := serviceWithoutStorage.OpenArtifactDownload(
		context.Background(), env.projectID, claim.TaskID, claim.ExecutionID,
		domain.NewID()); !errors.Is(err, execution.ErrArtifactStorageNotConfigured) {
		t.Fatalf("download without storage = %v", err)
	}
}

// itoaTest 仅在测试内使用，避免引入 strconv 与已有辅助函数冲突。
func itoaTest(value int) string {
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

func TestUploadArtifactCompletedExecution(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-ended")
	ctx := context.Background()
	if err := env.service.WorkerMarkRunning(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	if err := env.service.WorkerCompleteExecution(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	content := []byte("x")
	if _, err := uploadArtifact(t, env, claim, domain.NewID(), "git_diff", "", content); !errors.Is(
		err, domain.ErrExecutionEnded) {
		t.Fatalf("ended execution upload = %v, want ErrExecutionEnded", err)
	}
}

func TestUploadArtifactConcurrentDistinct(t *testing.T) {
	env := newTestEnv(t)
	first := claimedForReport(t, env, "task-artifact-multi")
	second := claimedForReport(t, env, "task-artifact-multi-2")
	ctx := context.Background()

	type job struct {
		claim   *execution.ClaimResult
		content []byte
	}
	jobs := []job{
		{first, []byte("one")},
		{first, []byte("two")},
		{first, []byte("three")},
		{second, []byte("four")},
		{second, []byte("five")},
	}
	var waitGroup sync.WaitGroup
	errs := make([]error, len(jobs))
	for index, item := range jobs {
		waitGroup.Add(1)
		go func(slot int, jobItem job) {
			defer waitGroup.Done()
			_, errs[slot] = env.service.UploadArtifact(
				ctx, "agent-1", jobItem.claim.ExecutionID, jobItem.claim.ClaimToken,
				execution.ArtifactUpload{
					ID: domain.NewID(), Type: "git_diff",
					DeclaredSHA256: sha256Hex(jobItem.content),
					DeclaredSize:   int64(len(jobItem.content)),
				}, bytes.NewReader(jobItem.content))
		}(index, item)
	}
	waitGroup.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatalf("concurrent distinct upload %d: %v", index, err)
		}
	}
	var count int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM task_artifacts WHERE status = 'ready'`).Scan(&count); err != nil {
		t.Fatalf("count ready: %v", err)
	}
	if count != len(jobs) {
		t.Errorf("ready artifacts = %d, want %d", count, len(jobs))
	}
}

func TestCleanupArtifactsConcurrentWithUpload(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-cleanup-race")
	content := []byte("still uploading")
	reader := &blockingReader{
		data: content, started: make(chan struct{}), release: make(chan struct{}),
	}
	uploadErr := make(chan error, 1)
	go func() {
		_, err := env.service.UploadArtifact(
			context.Background(), "agent-1", claim.ExecutionID, claim.ClaimToken,
			execution.ArtifactUpload{
				ID: domain.NewID(), Type: "git_diff",
				DeclaredSHA256: sha256Hex(content), DeclaredSize: int64(len(content)),
			}, reader)
		uploadErr <- err
	}()
	<-reader.started

	cleanup, err := env.service.CleanupArtifacts(context.Background())
	if err != nil {
		t.Fatalf("cleanup during upload: %v", err)
	}
	if cleanup.RemovedTemps != 0 || cleanup.StaleUploads != 0 {
		t.Errorf("cleanup touched active upload: %+v", cleanup)
	}

	close(reader.release)
	if err := <-uploadErr; err != nil {
		t.Fatalf("upload after cleanup: %v", err)
	}
}

func TestUploadArtifactMetadataTooLarge(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-metadata")
	content := []byte("x")
	upload := execution.ArtifactUpload{
		ID: domain.NewID(), Type: "git_diff",
		DeclaredSHA256: sha256Hex(content), DeclaredSize: 1,
		MetadataJSON: `{"padding":"` + strings.Repeat("a", execution.MaxArtifactMetadataBytes) + `"}`,
	}
	if _, err := env.service.UploadArtifact(
		context.Background(), "agent-1", claim.ExecutionID, claim.ClaimToken,
		upload, bytes.NewReader(content)); !errors.Is(err, execution.ErrArtifactInvalid) {
		t.Fatalf("oversized metadata = %v, want ErrArtifactInvalid", err)
	}
}

func TestUploadArtifactStorageFailureCleansUp(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-storage-fail")
	content := []byte("data")

	brokenRoot := filepath.Join(t.TempDir(), "broken-root")
	if err := os.WriteFile(brokenRoot, []byte("not a dir"), 0o600); err != nil {
		t.Fatalf("write broken root: %v", err)
	}
	brokenService := execution.NewService(env.db, execution.Config{
		LeaseSeconds: 300, ArtifactsDir: brokenRoot,
	}, nil)

	id := domain.NewID()
	_, err := brokenService.UploadArtifact(
		context.Background(), "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.ArtifactUpload{
			ID: id, Type: "git_diff",
			DeclaredSHA256: sha256Hex(content), DeclaredSize: int64(len(content)),
		}, bytes.NewReader(content))
	if err == nil {
		t.Fatal("upload with broken storage root should fail")
	}
	if strings.Contains(err.Error(), brokenRoot) {
		t.Errorf("error leaked storage path: %v", err)
	}
	var status string
	if err := env.db.QueryRow(
		`SELECT status FROM task_artifacts WHERE id = ?`, id).Scan(&status); err != nil {
		t.Fatalf("read artifact status: %v", err)
	}
	if status != "failed" {
		t.Errorf("status = %q, want failed", status)
	}
}

func TestUploadArtifactRenameFailureCleansUp(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-rename-fail")
	content := []byte("data")
	id := domain.NewID()

	// 预置同名的非空目录，让 os.Remove(final) / Rename 失败。
	finalPath := artifactPath(env, claim.ExecutionID, id)
	if err := os.MkdirAll(finalPath, 0o755); err != nil {
		t.Fatalf("mkdir final path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(finalPath, "blocker"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	if _, err := uploadArtifact(t, env, claim, id, "git_diff", "", content); err == nil {
		t.Fatal("upload should fail when final path cannot be replaced")
	}
	var status string
	if err := env.db.QueryRow(
		`SELECT status FROM task_artifacts WHERE id = ?`, id).Scan(&status); err != nil {
		t.Fatalf("read artifact status: %v", err)
	}
	if status != "failed" {
		t.Errorf("status = %q, want failed", status)
	}
	matches, err := filepath.Glob(filepath.Join(env.artifactsDir, claim.ExecutionID, "*.tmp"))
	if err != nil {
		t.Fatalf("glob temp files: %v", err)
	}
	if len(matches) != 0 {
		t.Errorf("temporary files left behind: %v", matches)
	}
}

func TestUploadArtifactReadyMissingFileIsRepaired(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-missing-repair")
	content := []byte("repair me")
	id := domain.NewID()
	if _, err := uploadArtifact(t, env, claim, id, "git_diff", "", content); err != nil {
		t.Fatalf("upload: %v", err)
	}
	if err := os.Remove(artifactPath(env, claim.ExecutionID, id)); err != nil {
		t.Fatalf("remove stored file: %v", err)
	}

	repaired, err := uploadArtifact(t, env, claim, id, "git_diff", "", content)
	if err != nil {
		t.Fatalf("repair upload: %v", err)
	}
	if repaired.Duplicate {
		t.Errorf("missing file upload reported as duplicate")
	}
	if _, err := os.Stat(artifactPath(env, claim.ExecutionID, id)); err != nil {
		t.Errorf("artifact file not restored: %v", err)
	}
}

func insertArtifactWithStatus(
	t *testing.T, env *testEnv, taskID, executionID, artifactID, status string, sizeBytes int64,
) {
	t.Helper()
	now := domain.NowText()
	if _, err := env.db.Exec(`
		INSERT INTO task_artifacts
		    (id, task_id, execution_id, artifact_type, status, file_path,
		     size_bytes, sha256, stored_sha256, upload_started_at, ready_at, created_at)
		VALUES (?, ?, ?, 'git_diff', ?, '', ?, '', '', ?, NULL, ?)`,
		artifactID, taskID, executionID, status, sizeBytes, now, now); err != nil {
		t.Fatalf("insert %s artifact %s: %v", status, artifactID, err)
	}
}

func TestUploadArtifactFailedRecordsDoNotConsumeQuota(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-failed-quota")
	for index := 0; index < execution.MaxArtifactsPerExecution+10; index++ {
		insertArtifactWithStatus(t, env, claim.TaskID, claim.ExecutionID,
			"failed-"+itoaTest(index), "failed", execution.MaxArtifactFileBytes)
	}
	content := []byte("x")
	if _, err := uploadArtifact(t, env, claim, domain.NewID(), "git_diff", "", content); err != nil {
		t.Fatalf("upload after failed records: %v", err)
	}
}

func TestUploadArtifactUploadingReservationCountsTowardLimits(t *testing.T) {
	// 全局：其他 execution 的 uploading 预留也必须计入。
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-artifact-reserve")
	otherClaim := claimedForReport(t, env, "task-artifact-reserve-other")
	insertArtifactWithStatus(t, env, otherClaim.TaskID, otherClaim.ExecutionID,
		"reserved-global", "uploading", execution.MaxTotalArtifactBytes)
	content := []byte("x")
	if _, err := uploadArtifact(t, env, claim, domain.NewID(), "git_diff", "", content); !errors.Is(
		err, execution.ErrArtifactLimitExceeded) {
		t.Fatalf("global uploading reservation = %v, want ErrArtifactLimitExceeded", err)
	}

	// 单 execution：20 个 uploading 预留同样占数量名额。
	countEnv := newTestEnv(t)
	countClaim := claimedForReport(t, countEnv, "task-artifact-reserve-count")
	for index := 0; index < execution.MaxArtifactsPerExecution; index++ {
		insertArtifactWithStatus(t, countEnv, countClaim.TaskID, countClaim.ExecutionID,
			"reserved-"+itoaTest(index), "uploading", 1)
	}
	if _, err := uploadArtifact(t, countEnv, countClaim, domain.NewID(), "git_diff", "", content); !errors.Is(
		err, execution.ErrArtifactLimitExceeded) {
		t.Fatalf("per-execution uploading count = %v, want ErrArtifactLimitExceeded", err)
	}
}
