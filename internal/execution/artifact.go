package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/security"
)

// Artifact 上传限制。所有上限都在服务端强制执行，不依赖 Worker 自报。
const (
	// MaxArtifactFileBytes 是单个 Artifact 文件的上限（16 MiB）。
	MaxArtifactFileBytes = 16 << 20
	// MaxArtifactRequestBytes 是 multipart 请求体上限（20 MiB）。
	MaxArtifactRequestBytes = 20 << 20
	// MaxArtifactMetadataBytes 是 metadata JSON 的上限（16 KiB）。
	MaxArtifactMetadataBytes = 16 << 10
	// MaxArtifactsPerExecution 是单个 Execution 的 Artifact 数量上限。
	MaxArtifactsPerExecution = 20
	// MaxExecutionArtifactBytes 是单个 Execution 的 Artifact 总容量上限（64 MiB）。
	MaxExecutionArtifactBytes = 64 << 20
	// MaxTotalArtifactBytes 是 Hub 管理下所有 Artifact 的总容量上限（2 GiB）。
	MaxTotalArtifactBytes = 2 << 30
	// ArtifactUploadTimeout 是 uploading 记录被判定为中断的阈值。
	ArtifactUploadTimeout = 5 * time.Minute
)

// artifactTypes 是 task_artifacts.artifact_type 的全部合法值。
var artifactTypes = map[string]struct{}{
	"git_diff":           {},
	"changed_files":      {},
	"test_result":        {},
	"final_report":       {},
	"git_status":         {},
	"head_commit":        {},
	"cancelled_snapshot": {},
}

// Artifact 相关错误。HTTP 层按语义映射，不向客户端暴露文件系统细节。
var (
	ErrArtifactStorageNotConfigured = errors.New("artifact storage is not configured")
	ErrArtifactInvalid              = errors.New("invalid artifact upload")
	ErrArtifactTooLarge             = errors.New("artifact file is too large")
	ErrArtifactLimitExceeded        = errors.New("artifact capacity limit exceeded")
	ErrArtifactChecksumMismatch     = errors.New("artifact checksum or size mismatch")
	ErrArtifactUploadInProgress     = errors.New("artifact upload is already in progress")
	ErrArtifactConflict             = errors.New("artifact id conflicts with existing artifact")
	ErrArtifactNotFound             = errors.New("artifact not found")
)

// 文件系统与提交钩子：生产环境使用默认实现，测试可替换以注入异常。
var (
	artifactSyncFile    = func(file *os.File) error { return file.Sync() }
	artifactCloseFile   = func(file *os.File) error { return file.Close() }
	artifactRenameFile  = func(oldPath, newPath string) error { return os.Rename(oldPath, newPath) }
	artifactCommitReady = func(tx *sql.Tx) error { return tx.Commit() }
)

// ArtifactUpload 是一次上传请求的服务端输入。
type ArtifactUpload struct {
	ID             string
	Type           string
	DeclaredSHA256 string
	DeclaredSize   int64
	MetadataJSON   string
}

// ArtifactUploadResult 是上传成功（含幂等重复）后的公开元数据。
type ArtifactUploadResult struct {
	ArtifactID   string
	ExecutionID  string
	ArtifactType string
	Status       string
	SizeBytes    int64
	SHA256       string
	Duplicate    bool
	ReadyAt      *time.Time
	CreatedAt    time.Time
}

// ArtifactDownload 是下载所需的文件句柄与元数据。
//
// File 由调用方负责关闭；Path 不对外暴露。
type ArtifactDownload struct {
	ArtifactID   string
	ArtifactType string
	SizeBytes    int64
	ModTime      time.Time
	File         *os.File
}

// ArtifactCleanupResult 是启动清理的统计结果（只含计数，不含路径）。
type ArtifactCleanupResult struct {
	StaleUploads   int
	RemovedTemps   int
	RemovedOrphans int
	MissingFiles   int
}

// artifactIOError 隐藏底层文件系统错误信息（其中通常含绝对路径）。
// 保留 Unwrap 便于测试与内部判断，但对外 Error() 只给出操作名。
type artifactIOError struct {
	operation string
	cause     error
}

func (err *artifactIOError) Error() string { return "artifact " + err.operation + " failed" }
func (err *artifactIOError) Unwrap() error { return err.cause }

func wrapArtifactIO(operation string, cause error) error {
	return &artifactIOError{operation: operation, cause: cause}
}

// artifactRow 是上传流程需要的数据库行。
type artifactRow struct {
	ID              string
	ExecutionID     string
	ArtifactType    string
	Status          string
	SizeBytes       int64
	SHA256          string
	StoredSHA256    string
	MetadataJSON    string
	FilePath        string
	UploadStartedAt string
	ReadyAt         sql.NullString
	CreatedAt       string
}

const artifactRowColumns = `
	id, execution_id, artifact_type, status, size_bytes, sha256, stored_sha256,
	metadata_json, file_path, upload_started_at, ready_at, created_at`

func scanArtifactRow(scanner interface {
	Scan(dest ...any) error
}) (artifactRow, error) {
	var row artifactRow
	err := scanner.Scan(
		&row.ID, &row.ExecutionID, &row.ArtifactType, &row.Status, &row.SizeBytes,
		&row.SHA256, &row.StoredSHA256, &row.MetadataJSON, &row.FilePath,
		&row.UploadStartedAt, &row.ReadyAt, &row.CreatedAt,
	)
	return row, err
}

// UploadArtifact 完成一次 Worker 产物上传。
//
// 数据库与文件系统的边界：
//   - 短写事务 #1：授权、限额、幂等状态检查、写入 uploading 预留记录；
//   - 文件 IO（事务外）：流式写临时文件、边写边算 SHA-256、校验大小与哈希；
//   - 短写事务 #2：再次授权并条件更新为 ready。
//
// 任何一步失败都不会把 uploading 自动变成 ready；失败记录由调用方返回错误，
// 临时文件立即清理，最终文件在 DB 更新失败时也会被删除。
func (service *Service) UploadArtifact(
	ctx context.Context,
	agentID, executionID, plainClaimToken string,
	upload ArtifactUpload,
	content io.Reader,
) (*ArtifactUploadResult, error) {
	if content == nil {
		return nil, fmt.Errorf("%w: file part is required", ErrArtifactInvalid)
	}
	if err := validateArtifactUpload(&upload); err != nil {
		return nil, err
	}
	if _, err := service.artifactsRoot(); err != nil {
		return nil, err
	}

	// ---------- 事务 #1：授权、限额、预留 ----------
	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin artifact upload transaction: %w", err)
	}
	defer tx.Rollback()

	scope, _, err := service.VerifyWorkerExecutionScopeTx(
		ctx, tx, agentID, executionID, plainClaimToken)
	if err != nil {
		return nil, err
	}

	now := service.now().UTC()
	existing, found, err := findArtifactTx(ctx, tx, upload.ID)
	if err != nil {
		return nil, err
	}
	if found && existing.ExecutionID != scope.ExecutionID {
		// 同 id 属于其他 execution：不下发任何归属细节。
		return nil, fmt.Errorf("%w: artifact id already used", ErrArtifactConflict)
	}
	if found && existing.Status == "ready" {
		if existing.ArtifactType != upload.Type {
			return nil, fmt.Errorf("%w: ready artifact has different type", ErrArtifactConflict)
		}
		if existing.StoredSHA256 != upload.DeclaredSHA256 || existing.SizeBytes != upload.DeclaredSize {
			return nil, fmt.Errorf("%w: ready artifact has different content", ErrArtifactChecksumMismatch)
		}
		if service.artifactFileMatches(existing.ExecutionID, upload.ID, existing.SizeBytes) {
			result := buildUploadResult(existing, true)
			if err := tx.Commit(); err != nil {
				return nil, fmt.Errorf("commit artifact duplicate: %w", err)
			}
			return result, nil
		}
		// ready 但文件缺失/大小不符：置 failed 后按重试重新落盘。
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_artifacts
			   SET status = 'failed', error_message = 'file_missing'
			 WHERE id = ? AND execution_id = ? AND status = 'ready'`,
			upload.ID, scope.ExecutionID); err != nil {
			return nil, fmt.Errorf("mark artifact %s file missing: %w", upload.ID, err)
		}
		existing.Status = "failed"
	}
	if found && existing.Status == "uploading" {
		startedAt, parseErr := domain.ParseTime(existing.UploadStartedAt)
		if parseErr == nil && now.Sub(startedAt) < ArtifactUploadTimeout {
			return nil, fmt.Errorf("%w: upload is still running", ErrArtifactUploadInProgress)
		}
		// 超时的 uploading 允许接管（先走下面的条件更新）。
	}

	if err := enforceArtifactLimitsTx(
		ctx, tx, scope.ExecutionID, upload.ID, upload.DeclaredSize); err != nil {
		return nil, err
	}

	if found {
		// failed 或超时 uploading：重置为 uploading，旧的 stored_sha256/file_path 作废。
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_artifacts
			   SET artifact_type = ?, status = 'uploading', file_path = '',
			       size_bytes = ?, sha256 = ?, stored_sha256 = '',
			       metadata_json = ?, error_message = '', upload_started_at = ?,
			       ready_at = NULL
			 WHERE id = ? AND execution_id = ?
			   AND status IN ('failed', 'uploading')`,
			upload.Type, upload.DeclaredSize, upload.DeclaredSHA256,
			upload.MetadataJSON, domain.FormatTime(now),
			upload.ID, scope.ExecutionID,
		); err != nil {
			return nil, fmt.Errorf("reset artifact %s for retry: %w", upload.ID, err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_artifacts
			    (id, task_id, execution_id, artifact_type, status, file_path, content,
			     size_bytes, sha256, stored_sha256, metadata_json, error_message,
			     upload_started_at, ready_at, created_at)
			VALUES (?, ?, ?, ?, 'uploading', '', '', ?, ?, '', ?, '', ?, NULL, ?)`,
			upload.ID, scope.TaskID, scope.ExecutionID, upload.Type,
			upload.DeclaredSize, upload.DeclaredSHA256, upload.MetadataJSON,
			domain.FormatTime(now), domain.FormatTime(now),
		); err != nil {
			return nil, fmt.Errorf("insert artifact %s: %w", upload.ID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit artifact reservation: %w", err)
	}

	// ---------- 文件 IO（事务外） ----------
	relativePath, actualSize, actualSHA256, ioErr := service.writeArtifactFile(
		scope.ExecutionID, upload.ID, upload.DeclaredSize, upload.DeclaredSHA256, content)
	if ioErr != nil {
		service.markArtifactFailed(executionID, upload.ID, failureReason(ioErr))
		return nil, ioErr
	}

	// ---------- 事务 #2：再次授权 + 条件置 ready ----------
	finalizeCtx := ctx
	tx2, err := database.WriteTx(finalizeCtx, service.db)
	if err != nil {
		service.removeArtifactFile(relativePath)
		return nil, fmt.Errorf("begin artifact finalize transaction: %w", err)
	}
	defer tx2.Rollback()

	scope2, _, err := service.VerifyWorkerExecutionScopeTx(
		finalizeCtx, tx2, agentID, executionID, plainClaimToken)
	if err != nil {
		service.removeArtifactFile(relativePath)
		service.markArtifactFailed(executionID, upload.ID, "authorization_lost")
		return nil, err
	}
	if scope2.ExecutionID != scope.ExecutionID {
		service.removeArtifactFile(relativePath)
		service.markArtifactFailed(executionID, upload.ID, "execution_changed")
		return nil, fmt.Errorf("%w: execution changed during upload", ErrArtifactConflict)
	}

	readyAt := service.now().UTC()
	updateResult, err := tx2.ExecContext(ctx, `
		UPDATE task_artifacts
		   SET status = 'ready', file_path = ?, size_bytes = ?, stored_sha256 = ?,
		       error_message = '', ready_at = ?
		 WHERE id = ? AND execution_id = ? AND status = 'uploading'`,
		relativePath, actualSize, actualSHA256,
		domain.FormatTime(readyAt), upload.ID, scope.ExecutionID,
	)
	if err != nil {
		service.removeArtifactFile(relativePath)
		return nil, fmt.Errorf("mark artifact %s ready: %w", upload.ID, err)
	}
	affected, err := updateResult.RowsAffected()
	if err != nil {
		service.removeArtifactFile(relativePath)
		return nil, fmt.Errorf("check artifact %s update: %w", upload.ID, err)
	}
	if affected != 1 {
		// 期间被取消/回收/清理改写：绝不把文件留在无主状态。
		service.removeArtifactFile(relativePath)
		return nil, fmt.Errorf("%w: artifact state changed during upload", ErrArtifactConflict)
	}
	if err := artifactCommitReady(tx2); err != nil {
		// Rename 已成功但 DB 提交失败：删除最终文件，记录会停在 uploading，
		// 由启动清理转为 failed，绝不会自动恢复为 ready。
		service.removeArtifactFile(relativePath)
		return nil, fmt.Errorf("commit artifact ready state: %w", err)
	}

	return &ArtifactUploadResult{
		ArtifactID:   upload.ID,
		ExecutionID:  scope.ExecutionID,
		ArtifactType: upload.Type,
		Status:       "ready",
		SizeBytes:    actualSize,
		SHA256:       actualSHA256,
		ReadyAt:      &readyAt,
		CreatedAt:    now,
	}, nil
}

// validateArtifactUpload 校验声明字段；失败的声明不会触碰文件系统。
func validateArtifactUpload(upload *ArtifactUpload) error {
	canonicalID, err := canonicalArtifactID(upload.ID)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrArtifactInvalid, err)
	}
	upload.ID = canonicalID

	if _, ok := artifactTypes[upload.Type]; !ok {
		return fmt.Errorf("%w: unknown artifact_type %q", ErrArtifactInvalid, upload.Type)
	}

	normalizedHash := strings.ToLower(strings.TrimSpace(upload.DeclaredSHA256))
	if len(normalizedHash) != 64 {
		return fmt.Errorf("%w: sha256 must be 64 hex characters", ErrArtifactInvalid)
	}
	if _, err := hex.DecodeString(normalizedHash); err != nil {
		return fmt.Errorf("%w: sha256 must be lowercase hex", ErrArtifactInvalid)
	}
	upload.DeclaredSHA256 = normalizedHash

	if upload.DeclaredSize < 0 {
		return fmt.Errorf("%w: size_bytes must not be negative", ErrArtifactInvalid)
	}
	if upload.DeclaredSize > MaxArtifactFileBytes {
		return fmt.Errorf("%w: file exceeds %d bytes", ErrArtifactTooLarge, MaxArtifactFileBytes)
	}

	if strings.TrimSpace(upload.MetadataJSON) == "" {
		upload.MetadataJSON = "{}"
	}
	if len(upload.MetadataJSON) > MaxArtifactMetadataBytes {
		return fmt.Errorf("%w: metadata exceeds %d bytes", ErrArtifactInvalid, MaxArtifactMetadataBytes)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(upload.MetadataJSON), &metadata); err != nil || metadata == nil {
		return fmt.Errorf("%w: metadata must be a JSON object", ErrArtifactInvalid)
	}
	return nil
}

// canonicalArtifactID 要求 Worker 提供标准小写 UUIDv7 字符串。
func canonicalArtifactID(rawID string) (string, error) {
	if !strings.EqualFold(rawID, strings.TrimSpace(rawID)) {
		return "", errors.New("artifact_id must not contain surrounding whitespace")
	}
	parsed, err := uuid.Parse(rawID)
	if err != nil {
		return "", errors.New("artifact_id must be a UUID")
	}
	if parsed.Version() != 7 {
		return "", errors.New("artifact_id must be UUIDv7")
	}
	canonical := parsed.String()
	if canonical != rawID {
		return "", errors.New("artifact_id must be canonical lowercase UUIDv7")
	}
	return canonical, nil
}

// enforceArtifactLimitsTx 在写事务内检查单 execution 与全局容量。
// 统计范围包含 uploading（预留容量）与 ready，排除 failed。
func enforceArtifactLimitsTx(
	ctx context.Context, tx *sql.Tx, executionID, artifactID string, declaredSize int64,
) error {
	var executionCount int
	var executionBytes int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(size_bytes), 0)
		  FROM task_artifacts
		 WHERE execution_id = ? AND status IN ('ready', 'uploading') AND id <> ?`,
		executionID, artifactID,
	).Scan(&executionCount, &executionBytes); err != nil {
		return fmt.Errorf("count execution artifacts: %w", err)
	}
	if executionCount+1 > MaxArtifactsPerExecution {
		return fmt.Errorf("%w: at most %d artifacts per execution",
			ErrArtifactLimitExceeded, MaxArtifactsPerExecution)
	}
	if executionBytes+declaredSize > MaxExecutionArtifactBytes {
		return fmt.Errorf("%w: execution artifacts exceed %d bytes",
			ErrArtifactLimitExceeded, MaxExecutionArtifactBytes)
	}

	var totalBytes int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(size_bytes), 0)
		  FROM task_artifacts
		 WHERE status IN ('ready', 'uploading') AND id <> ?`, artifactID).
		Scan(&totalBytes); err != nil {
		return fmt.Errorf("sum artifact storage: %w", err)
	}
	if totalBytes+declaredSize > MaxTotalArtifactBytes {
		return fmt.Errorf("%w: total artifact storage exceeds %d bytes",
			ErrArtifactLimitExceeded, MaxTotalArtifactBytes)
	}
	return nil
}

// writeArtifactFile 流式写临时文件并原子 Rename，返回相对路径与实算结果。
func (service *Service) writeArtifactFile(
	executionID, artifactID string, declaredSize int64, declaredSHA256 string,
	content io.Reader,
) (string, int64, string, error) {
	root, err := service.artifactsRoot()
	if err != nil {
		return "", 0, "", err
	}
	// execution ID 来自数据库，但仍校验为 UUID，避免任何路径分隔符进入存储布局。
	if _, err := uuid.Parse(executionID); err != nil {
		return "", 0, "", ErrArtifactConflict
	}
	executionDir := filepath.Join(root, executionID)
	if err := os.MkdirAll(executionDir, 0o755); err != nil {
		return "", 0, "", wrapArtifactIO("create storage directory", err)
	}
	resolvedRoot, err := resolveExistingPath(root)
	if err != nil {
		return "", 0, "", wrapArtifactIO("resolve storage root", err)
	}
	resolvedDir, err := resolveExistingPath(executionDir)
	if err != nil || !pathWithinRoot(resolvedRoot, resolvedDir) {
		// 目录被 symlink / junction 指向存储根之外。
		return "", 0, "", ErrArtifactConflict
	}

	relativePath := filepath.ToSlash(filepath.Join(executionID, artifactID+".bin"))
	finalPath := filepath.Join(root, filepath.FromSlash(relativePath))
	tempPath := filepath.Join(executionDir, artifactID+"."+domain.NewID()+".tmp")

	fileHandle, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, "", wrapArtifactIO("create temporary file", err)
	}
	resolvedTemp, resolveErr := security.ResolveRealFile(fileHandle)
	if resolveErr != nil || !pathWithinRoot(resolvedRoot, resolvedTemp) {
		fileHandle.Close()
		os.Remove(tempPath)
		return "", 0, "", ErrArtifactConflict
	}

	hasher := sha256.New()
	written, copyErr := io.Copy(
		io.MultiWriter(fileHandle, hasher),
		io.LimitReader(content, MaxArtifactFileBytes+1),
	)
	syncErr := artifactSyncFile(fileHandle)
	closeErr := artifactCloseFile(fileHandle)
	if copyErr != nil {
		os.Remove(tempPath)
		return "", 0, "", wrapArtifactIO("write temporary file", copyErr)
	}
	if syncErr != nil {
		os.Remove(tempPath)
		return "", 0, "", wrapArtifactIO("flush temporary file", syncErr)
	}
	if closeErr != nil {
		os.Remove(tempPath)
		return "", 0, "", wrapArtifactIO("close temporary file", closeErr)
	}
	if written > MaxArtifactFileBytes {
		os.Remove(tempPath)
		return "", 0, "", fmt.Errorf("%w: file exceeds %d bytes",
			ErrArtifactTooLarge, MaxArtifactFileBytes)
	}
	if written != declaredSize {
		os.Remove(tempPath)
		return "", 0, "", fmt.Errorf("%w: declared size does not match uploaded content",
			ErrArtifactChecksumMismatch)
	}
	actualSHA256 := hex.EncodeToString(hasher.Sum(nil))
	if actualSHA256 != declaredSHA256 {
		os.Remove(tempPath)
		return "", 0, "", fmt.Errorf("%w: declared sha256 does not match uploaded content",
			ErrArtifactChecksumMismatch)
	}

	// 失败重试时可能残留旧的最终文件；只会删除当前 artifact 自己的路径。
	if err := os.Remove(finalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		os.Remove(tempPath)
		return "", 0, "", wrapArtifactIO("replace previous artifact file", err)
	}
	// Rename 前再确认目录仍未被替换成指向根外的链接。
	currentDir, dirErr := resolveExistingPath(executionDir)
	if dirErr != nil || !pathWithinRoot(resolvedRoot, currentDir) {
		os.Remove(tempPath)
		return "", 0, "", ErrArtifactConflict
	}
	if err := artifactRenameFile(tempPath, finalPath); err != nil {
		os.Remove(tempPath)
		return "", 0, "", wrapArtifactIO("rename temporary file", err)
	}
	return relativePath, written, actualSHA256, nil
}

func failureReason(err error) string {
	switch {
	case errors.Is(err, ErrArtifactTooLarge):
		return "file_too_large"
	case errors.Is(err, ErrArtifactChecksumMismatch):
		return "checksum_mismatch"
	default:
		return "upload_failed"
	}
}

// markArtifactFailed 把仍处于 uploading 的记录置 failed；用独立 context，
// 避免客户端断开导致清理写库也被取消。
func (service *Service) markArtifactFailed(executionID, artifactID, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		UPDATE task_artifacts
		   SET status = 'failed', error_message = ?
		 WHERE id = ? AND execution_id = ? AND status = 'uploading'`,
		reason, artifactID, executionID); err != nil {
		return
	}
	tx.Commit()
}

// removeArtifactFile 尽力删除某个相对路径的最终文件；不返回路径信息。
func (service *Service) removeArtifactFile(relativePath string) {
	root, err := service.artifactsRoot()
	if err != nil {
		return
	}
	fullPath, err := artifactFullPath(root, relativePath)
	if err != nil {
		return
	}
	os.Remove(fullPath)
}

// artifactFileMatches 判断 ready 记录对应的文件是否存在、大小一致且仍在存储根内。
func (service *Service) artifactFileMatches(executionID, artifactID string, sizeBytes int64) bool {
	root, err := service.artifactsRoot()
	if err != nil {
		return false
	}
	fullPath, err := artifactFullPath(root,
		filepath.ToSlash(filepath.Join(executionID, artifactID+".bin")))
	if err != nil {
		return false
	}
	stat, err := os.Stat(fullPath)
	if err != nil || !stat.Mode().IsRegular() || stat.Size() != sizeBytes {
		return false
	}
	resolvedRoot, rootErr := resolveExistingPath(root)
	resolvedFile, fileErr := resolveExistingPath(fullPath)
	return rootErr == nil && fileErr == nil && pathWithinRoot(resolvedRoot, resolvedFile)
}

// OpenArtifactDownload 在同一个 ReadTx 内完成归属校验并打开 ready 文件。
func (service *Service) OpenArtifactDownload(
	ctx context.Context,
	projectID, taskID, executionID, artifactID string,
) (*ArtifactDownload, error) {
	root, err := service.artifactsRoot()
	if err != nil {
		return nil, err
	}
	canonicalID, err := canonicalArtifactID(artifactID)
	if err != nil {
		return nil, ErrArtifactNotFound
	}

	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin artifact download transaction: %w", err)
	}
	defer tx.Rollback()

	scope, err := service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID)
	if err != nil {
		return nil, err
	}

	var artifactType, filePath, storedSHA256 string
	var sizeBytes int64
	var readyAt sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT artifact_type, file_path, size_bytes, stored_sha256, ready_at
		  FROM task_artifacts
		 WHERE id = ? AND execution_id = ? AND status = 'ready'`,
		canonicalID, scope.ExecutionID,
	).Scan(&artifactType, &filePath, &sizeBytes, &storedSHA256, &readyAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrArtifactNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load artifact %s: %w", canonicalID, err)
	}

	expectedPath := filepath.ToSlash(filepath.Join(scope.ExecutionID, canonicalID+".bin"))
	if filePath != expectedPath {
		// 历史异常行或篡改行一律不可下载。
		return nil, ErrArtifactNotFound
	}
	fullPath, err := artifactFullPath(root, filePath)
	if err != nil {
		return nil, ErrArtifactNotFound
	}

	fileHandle, err := os.Open(fullPath)
	if err != nil {
		return nil, ErrArtifactNotFound
	}
	resolvedRoot, rootErr := resolveExistingPath(root)
	resolvedFile, fileErr := security.ResolveRealFile(fileHandle)
	if rootErr != nil || fileErr != nil || !pathWithinRoot(resolvedRoot, resolvedFile) {
		// symlink / junction 指向存储根之外：按不存在处理。
		fileHandle.Close()
		return nil, ErrArtifactNotFound
	}
	stat, err := fileHandle.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		fileHandle.Close()
		return nil, ErrArtifactNotFound
	}

	return &ArtifactDownload{
		ArtifactID:   canonicalID,
		ArtifactType: artifactType,
		SizeBytes:    sizeBytes,
		ModTime:      stat.ModTime(),
		File:         fileHandle,
	}, nil
}

// CleanupArtifacts 修复中断的上传并删除无主文件。
//
// 可重复执行；只处理超过 ArtifactUploadTimeout 的临时/孤儿文件，
// 不会删除任何 ready 记录的文件，也不会自动把 uploading 变成 ready。
func (service *Service) CleanupArtifacts(ctx context.Context) (*ArtifactCleanupResult, error) {
	result := &ArtifactCleanupResult{}
	root, err := service.artifactsRoot()
	if err != nil {
		return result, err
	}
	if _, statErr := os.Stat(root); statErr != nil {
		return result, nil
	}

	now := service.now().UTC()
	cutoff := now.Add(-ArtifactUploadTimeout)

	// 1) 超时 uploading → failed（不自动 ready）。
	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return result, fmt.Errorf("begin artifact cleanup transaction: %w", err)
	}
	defer tx.Rollback()

	staleResult, err := tx.ExecContext(ctx, `
		UPDATE task_artifacts
		   SET status = 'failed', error_message = 'upload_interrupted'
		 WHERE status = 'uploading' AND upload_started_at < ?`,
		domain.FormatTime(cutoff))
	if err != nil {
		return result, fmt.Errorf("mark stale artifact uploads: %w", err)
	}
	if affected, affectedErr := staleResult.RowsAffected(); affectedErr == nil {
		result.StaleUploads = int(affected)
	}

	// 2) ready 但文件缺失 → failed（保留记录，不删除历史）。
	rows, err := tx.QueryContext(ctx, `
		SELECT id, execution_id, file_path, size_bytes
		  FROM task_artifacts WHERE status = 'ready'`)
	if err != nil {
		return result, fmt.Errorf("list ready artifacts: %w", err)
	}
	type readyArtifact struct {
		id, executionID, filePath string
		sizeBytes                 int64
	}
	var readyArtifacts []readyArtifact
	for rows.Next() {
		var item readyArtifact
		if err := rows.Scan(&item.id, &item.executionID, &item.filePath, &item.sizeBytes); err != nil {
			rows.Close()
			return result, fmt.Errorf("scan ready artifact: %w", err)
		}
		readyArtifacts = append(readyArtifacts, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return result, fmt.Errorf("iterate ready artifacts: %w", err)
	}
	rows.Close()

	referenced := make(map[string]struct{}, len(readyArtifacts))
	for _, item := range readyArtifacts {
		fullPath, pathErr := artifactFullPath(root, item.filePath)
		if pathErr != nil {
			continue
		}
		stat, statErr := os.Stat(fullPath)
		if statErr != nil || !stat.Mode().IsRegular() || stat.Size() != item.sizeBytes {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_artifacts
				   SET status = 'failed', error_message = 'file_missing'
				 WHERE id = ? AND status = 'ready'`, item.id); err != nil {
				return result, fmt.Errorf("mark missing artifact %s: %w", item.id, err)
			}
			result.MissingFiles++
			continue
		}
		referenced[filepath.ToSlash(filepath.Clean(item.filePath))] = struct{}{}
	}

	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("commit artifact cleanup: %w", err)
	}

	// 3) 删除超时临时文件与无主最终文件；不递归、不跟随 symlink / junction。
	resolvedRoot, resolveErr := resolveExistingPath(root)
	if resolveErr != nil {
		return result, wrapArtifactIO("resolve storage root", resolveErr)
	}
	executionEntries, readErr := os.ReadDir(root)
	if readErr != nil {
		return result, wrapArtifactIO("read storage root", readErr)
	}
	for _, executionEntry := range executionEntries {
		if !executionEntry.IsDir() {
			continue
		}
		executionDir := filepath.Join(root, executionEntry.Name())
		resolvedDir, dirErr := resolveExistingPath(executionDir)
		if dirErr != nil || !pathWithinRoot(resolvedRoot, resolvedDir) {
			// 目录本身是逃逸链接：整棵目录都不处理。
			continue
		}
		files, fileErr := os.ReadDir(executionDir)
		if fileErr != nil {
			continue
		}
		for _, fileEntry := range files {
			if fileEntry.IsDir() {
				continue
			}
			info, infoErr := fileEntry.Info()
			if infoErr != nil || !info.ModTime().Before(cutoff) {
				continue
			}
			filePath := filepath.Join(executionDir, fileEntry.Name())
			if strings.HasSuffix(fileEntry.Name(), ".tmp") {
				if os.Remove(filePath) == nil {
					result.RemovedTemps++
				}
				continue
			}
			relativePath := filepath.ToSlash(filepath.Join(executionEntry.Name(), fileEntry.Name()))
			if _, ok := referenced[relativePath]; ok {
				continue
			}
			if os.Remove(filePath) == nil {
				result.RemovedOrphans++
			}
		}
	}
	return result, nil
}

// resolveExistingPath 返回已存在路径的真实物理路径（symlink / junction 解析）。
func resolveExistingPath(path string) (string, error) {
	return security.ResolveRealPath(path)
}

// pathWithinRoot 判断 target 是否等于 root 或位于其下。
// Windows 路径大小写不敏感，比较前统一小写。
func pathWithinRoot(root, target string) bool {
	left := filepath.Clean(root)
	right := filepath.Clean(target)
	if runtime.GOOS == "windows" {
		left = strings.ToLower(left)
		right = strings.ToLower(right)
	}
	relativePath, err := filepath.Rel(left, right)
	if err != nil || filepath.IsAbs(relativePath) {
		return false
	}
	if relativePath == "." {
		return true
	}
	return relativePath != ".." &&
		!strings.HasPrefix(relativePath, ".."+string(filepath.Separator))
}

// artifactsRoot 返回规范化后的绝对路径；未配置时拒绝所有文件操作。
func (service *Service) artifactsRoot() (string, error) {
	if strings.TrimSpace(service.config.ArtifactsDir) == "" {
		return "", ErrArtifactStorageNotConfigured
	}
	absolutePath, err := filepath.Abs(service.config.ArtifactsDir)
	if err != nil {
		return "", ErrArtifactStorageNotConfigured
	}
	return filepath.Clean(absolutePath), nil
}

// artifactFullPath 把数据库中的相对路径安全地拼到根目录下。
func artifactFullPath(root, relativePath string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(relativePath))
	if cleaned == "." || filepath.IsAbs(cleaned) {
		return "", ErrArtifactNotFound
	}
	for _, component := range strings.Split(filepath.ToSlash(cleaned), "/") {
		if component == ".." || component == "" {
			return "", ErrArtifactNotFound
		}
	}
	return filepath.Join(root, cleaned), nil
}

func findArtifactTx(
	ctx context.Context, tx *sql.Tx, artifactID string,
) (artifactRow, bool, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+artifactRowColumns+` FROM task_artifacts WHERE id = ?`, artifactID)
	record, err := scanArtifactRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return artifactRow{}, false, nil
	}
	if err != nil {
		return artifactRow{}, false, fmt.Errorf("load artifact %s: %w", artifactID, err)
	}
	return record, true, nil
}

func buildUploadResult(row artifactRow, duplicate bool) *ArtifactUploadResult {
	result := &ArtifactUploadResult{
		ArtifactID:   row.ID,
		ExecutionID:  row.ExecutionID,
		ArtifactType: row.ArtifactType,
		Status:       row.Status,
		SizeBytes:    row.SizeBytes,
		SHA256:       row.StoredSHA256,
		Duplicate:    duplicate,
	}
	if readyAt, err := nullableTimeFromNullString(row.ReadyAt); err == nil {
		result.ReadyAt = readyAt
	}
	if createdAt, err := domain.ParseTime(row.CreatedAt); err == nil {
		result.CreatedAt = createdAt
	}
	return result
}
