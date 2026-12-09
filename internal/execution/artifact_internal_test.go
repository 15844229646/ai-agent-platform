package execution

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

func newArtifactInternalEnv(t *testing.T) (*Service, *sql.DB, *ClaimResult) {
	t.Helper()

	db, err := database.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := database.Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	now := domain.NowText()
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, root_path, root_path_key, created_at, updated_at)
		VALUES ('project-1', 'demo', 'D:/demo', 'd:/demo', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO agents (id, name, status, token_hash, created_at, updated_at)
		VALUES ('agent-1', 'worker-1', 'online', 'hash-1', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO tasks (id, project_id, title, description, created_at, updated_at)
		VALUES ('task-1', 'project-1', 'task', 'desc', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert task: %v", err)
	}

	service := NewService(db, Config{
		LeaseSeconds: 300,
		ArtifactsDir: filepath.Join(t.TempDir(), "artifacts"),
	}, nil)
	claim, err := service.Claim(context.Background(), "agent-1", nil)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return service, db, claim
}

func internalSHA256(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func internalUpload(
	t *testing.T, service *Service, claim *ClaimResult, artifactID string, content []byte,
) error {
	t.Helper()
	_, err := service.UploadArtifact(
		context.Background(), "agent-1", claim.ExecutionID, claim.ClaimToken,
		ArtifactUpload{
			ID:             artifactID,
			Type:           "git_diff",
			DeclaredSHA256: internalSHA256(content),
			DeclaredSize:   int64(len(content)),
		}, bytes.NewReader(content))
	return err
}

func internalArtifactStatus(t *testing.T, db *sql.DB, artifactID string) string {
	t.Helper()
	var status string
	if err := db.QueryRow(
		`SELECT status FROM task_artifacts WHERE id = ?`, artifactID).Scan(&status); err != nil {
		t.Fatalf("read artifact status: %v", err)
	}
	return status
}

func TestArtifactSyncFailureMarksFailed(t *testing.T) {
	service, db, claim := newArtifactInternalEnv(t)
	originalSync := artifactSyncFile
	t.Cleanup(func() { artifactSyncFile = originalSync })
	artifactSyncFile = func(*os.File) error { return errors.New("injected sync failure") }

	artifactID := domain.NewID()
	if err := internalUpload(t, service, claim, artifactID, []byte("data")); err == nil {
		t.Fatal("upload should fail when fsync fails")
	}
	if status := internalArtifactStatus(t, db, artifactID); status != "failed" {
		t.Errorf("status = %q, want failed", status)
	}
	if matches, _ := filepath.Glob(filepath.Join(
		service.config.ArtifactsDir, claim.ExecutionID, "*.tmp")); len(matches) != 0 {
		t.Errorf("temporary files left behind: %v", matches)
	}
}

func TestArtifactCloseFailureMarksFailed(t *testing.T) {
	service, db, claim := newArtifactInternalEnv(t)
	originalClose := artifactCloseFile
	t.Cleanup(func() { artifactCloseFile = originalClose })
	artifactCloseFile = func(file *os.File) error {
		file.Close()
		return errors.New("injected close failure")
	}

	artifactID := domain.NewID()
	if err := internalUpload(t, service, claim, artifactID, []byte("data")); err == nil {
		t.Fatal("upload should fail when close fails")
	}
	if status := internalArtifactStatus(t, db, artifactID); status != "failed" {
		t.Errorf("status = %q, want failed", status)
	}
}

func TestArtifactCommitFailureAfterRename(t *testing.T) {
	service, db, claim := newArtifactInternalEnv(t)
	originalCommit := artifactCommitReady
	t.Cleanup(func() { artifactCommitReady = originalCommit })
	artifactCommitReady = func(*sql.Tx) error { return errors.New("injected commit failure") }

	artifactID := domain.NewID()
	content := []byte("data")
	if err := internalUpload(t, service, claim, artifactID, content); err == nil {
		t.Fatal("upload should fail when final commit fails")
	}

	// 文件已 Rename 但 DB 未提交：最终文件必须被删除，记录停在 uploading。
	finalPath := filepath.Join(
		service.config.ArtifactsDir, claim.ExecutionID, artifactID+".bin")
	if _, err := os.Stat(finalPath); !os.IsNotExist(err) {
		t.Errorf("final file should be removed after commit failure: %v", err)
	}
	if status := internalArtifactStatus(t, db, artifactID); status != "uploading" {
		t.Fatalf("status = %q, want uploading", status)
	}

	// 启动清理把超时 uploading 转 failed，绝不自动恢复 ready。
	if _, err := db.Exec(`
		UPDATE task_artifacts SET upload_started_at = ?
		 WHERE id = ?`,
		domain.FormatTime(time.Now().UTC().Add(-2*ArtifactUploadTimeout)), artifactID); err != nil {
		t.Fatalf("age uploading artifact: %v", err)
	}
	result, err := service.CleanupArtifacts(context.Background())
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if result.StaleUploads < 1 {
		t.Errorf("stale uploads = %d, want >= 1", result.StaleUploads)
	}
	if status := internalArtifactStatus(t, db, artifactID); status != "failed" {
		t.Errorf("status after cleanup = %q, want failed", status)
	}
}
