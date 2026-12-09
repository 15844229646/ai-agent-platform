package execution

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

// Artifacts 列表的分页边界（与 docs/api-design.md 产物元数据章节一致）。
const (
	// DefaultArtifactListLimit 是未指定 limit 时的条数。
	DefaultArtifactListLimit = 50
	// MaxArtifactListLimit 是单次请求允许返回的最大条数。
	MaxArtifactListLimit = 200
)

// ArtifactRecord 是 task_artifacts 中可公开的元数据子集。
//
// 刻意不包含 file_path / content / error_message / upload_started_at /
// task_id / sha256 / metadata_json：
//   - file_path 是内部存储布局，即使相对路径也不对外；
//   - content 是文件内容，不属于元数据；
//   - error_message / upload_started_at 是上传过程的内部信息；
//   - sha256 是客户端声明值，不能冒充服务端校验结果；
//   - metadata_json 尚无受约束的 Schema，不能直接透传。
//
// StoredSHA256 是 Hub 实测值，只有 ready 记录才有；对外可作为可信 Hash。
type ArtifactRecord struct {
	ID           string
	ExecutionID  string
	ArtifactType string
	Status       string
	SizeBytes    int64
	StoredSHA256 string
	ReadyAt      *time.Time
	CreatedAt    time.Time
}

// ArtifactListResult 是 ready 产物列表与总数。
type ArtifactListResult struct {
	Items []ArtifactRecord
	Total int
}

// artifactStore 封装 task_artifacts 的只读查询，绑定到具体的 executor（只读事务）。
type artifactStore struct {
	executor taskQueryer
}

func newArtifactStore(executor taskQueryer) *artifactStore {
	return &artifactStore{executor: executor}
}

// ListReadyByExecution 只返回 status='ready' 的产物元数据。
//
// 显式列字段，不使用 SELECT *；过滤条件只有 execution_id + ready。
func (store *artifactStore) ListReadyByExecution(
	ctx context.Context, executionID string, limit, offset int,
) ([]ArtifactRecord, error) {
	if limit <= 0 {
		limit = DefaultArtifactListLimit
	}
	if limit > MaxArtifactListLimit {
		limit = MaxArtifactListLimit
	}
	if offset < 0 {
		offset = 0
	}

	rows, err := store.executor.QueryContext(ctx, `
		SELECT id, execution_id, artifact_type, status, size_bytes, stored_sha256,
		       ready_at, created_at
		  FROM task_artifacts
		 WHERE execution_id = ? AND status = 'ready'
		 ORDER BY created_at DESC, id DESC
		 LIMIT ? OFFSET ?`, executionID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list artifacts for execution %s: %w", executionID, err)
	}
	defer rows.Close()

	records := make([]ArtifactRecord, 0, limit)
	for rows.Next() {
		var record ArtifactRecord
		var readyAt sql.NullString
		var createdAt string
		if err := rows.Scan(
			&record.ID, &record.ExecutionID, &record.ArtifactType,
			&record.Status, &record.SizeBytes, &record.StoredSHA256,
			&readyAt, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("scan artifact row: %w", err)
		}
		var parseErr error
		if record.ReadyAt, parseErr = nullableTimeFromNullString(readyAt); parseErr != nil {
			return nil, fmt.Errorf("parse ready_at: %w", parseErr)
		}
		if record.CreatedAt, parseErr = domain.ParseTime(createdAt); parseErr != nil {
			return nil, fmt.Errorf("parse created_at: %w", parseErr)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate artifacts: %w", err)
	}
	return records, nil
}

// CountReadyByExecution 使用与 ListReadyByExecution 完全相同的过滤条件。
func (store *artifactStore) CountReadyByExecution(
	ctx context.Context, executionID string,
) (int, error) {
	var total int
	if err := store.executor.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM task_artifacts
		 WHERE execution_id = ? AND status = 'ready'`, executionID).
		Scan(&total); err != nil {
		return 0, fmt.Errorf("count artifacts for execution %s: %w", executionID, err)
	}
	return total, nil
}

// ListExecutionArtifacts 返回某执行轮次的 ready 产物元数据。
//
// 归属校验、列表与总数在同一个 database.ReadTx 内完成：
// VerifyExecutionScopeTx 与 artifactStore 共享同一个 *sql.Tx。
// 历史 execution 只要归属真实存在即可读取。
func (service *Service) ListExecutionArtifacts(
	ctx context.Context, projectID, taskID, executionID string, limit, offset int,
) (*ArtifactListResult, error) {
	if limit <= 0 {
		limit = DefaultArtifactListLimit
	}
	if limit > MaxArtifactListLimit {
		limit = MaxArtifactListLimit
	}
	if offset < 0 {
		offset = 0
	}

	tx, err := database.ReadTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin artifacts query transaction: %w", err)
	}
	defer tx.Rollback()

	scope, err := service.VerifyExecutionScopeTx(ctx, tx, projectID, taskID, executionID)
	if err != nil {
		return nil, err
	}

	artifacts := newArtifactStore(tx)
	items, err := artifacts.ListReadyByExecution(ctx, scope.ExecutionID, limit, offset)
	if err != nil {
		return nil, err
	}
	total, err := artifacts.CountReadyByExecution(ctx, scope.ExecutionID)
	if err != nil {
		return nil, err
	}

	return &ArtifactListResult{Items: items, Total: total}, nil
}
