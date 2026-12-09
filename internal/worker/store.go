package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

// queryer 让同一套读取逻辑既能跑在 *sql.DB 上，也能跑在 WriteTx 上。
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Store 封装 Worker（agents）与配对凭证的数据库访问。
type Store struct {
	executor queryer
}

// NewStore 把仓储绑定到具体连接或事务。
func NewStore(executor queryer) *Store {
	return &Store{executor: executor}
}

const workerColumns = `
	id, name, machine_id, status, platform, hostname, token_version,
	token_hash, token_issued_at, token_revoked_at, last_seen, created_at, updated_at`

// workerRow 是内部行，包含认证所需的 token_hash；永不直接对外返回。
type workerRow struct {
	Record
	TokenHash string
}

func scanWorkerRow(scanner interface {
	Scan(dest ...any) error
}) (workerRow, error) {
	var row workerRow
	var machineID string
	var issuedAt, revokedAt, lastSeen sql.NullString
	var createdAt, updatedAt string

	if err := scanner.Scan(
		&row.ID, &row.Name, &machineID, &row.DBStatus,
		&row.Platform, &row.Hostname, &row.TokenVersion,
		&row.TokenHash, &issuedAt, &revokedAt, &lastSeen,
		&createdAt, &updatedAt,
	); err != nil {
		return workerRow{}, err
	}

	var err error
	if row.TokenIssuedAt, err = nullableTime(issuedAt); err != nil {
		return workerRow{}, fmt.Errorf("parse token_issued_at: %w", err)
	}
	if row.RevokedAt, err = nullableTime(revokedAt); err != nil {
		return workerRow{}, fmt.Errorf("parse token_revoked_at: %w", err)
	}
	if row.LastSeen, err = nullableTime(lastSeen); err != nil {
		return workerRow{}, fmt.Errorf("parse last_seen: %w", err)
	}
	if row.CreatedAt, err = domain.ParseTime(createdAt); err != nil {
		return workerRow{}, fmt.Errorf("parse created_at: %w", err)
	}
	if row.UpdatedAt, err = domain.ParseTime(updatedAt); err != nil {
		return workerRow{}, fmt.Errorf("parse updated_at: %w", err)
	}
	return row, nil
}

func nullableTime(value sql.NullString) (*time.Time, error) {
	if !value.Valid || value.String == "" {
		return nil, nil
	}
	parsed, err := domain.ParseTime(value.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// FindByID 按 Worker ID 读取。
func (store *Store) FindByID(ctx context.Context, workerID string) (*workerRow, error) {
	row := store.executor.QueryRowContext(ctx, `
		SELECT `+workerColumns+`
		  FROM agents
		 WHERE id = ?`, workerID)

	record, err := scanWorkerRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrWorkerNotFound, workerID)
	}
	if err != nil {
		return nil, fmt.Errorf("find worker %s: %w", workerID, err)
	}
	return &record, nil
}

// FindByTokenHash 按 Token 哈希读取；不存在返回 (nil, nil)。
func (store *Store) FindByTokenHash(ctx context.Context, tokenHash string) (*workerRow, error) {
	row := store.executor.QueryRowContext(ctx, `
		SELECT `+workerColumns+`
		  FROM agents
		 WHERE token_hash = ? AND token_hash != ''`, tokenHash)

	record, err := scanWorkerRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find worker by token: %w", err)
	}
	return &record, nil
}

// NameExists 判断 Worker 名称是否已被占用。
func (store *Store) NameExists(ctx context.Context, name string) (bool, error) {
	var marker int
	err := store.executor.QueryRowContext(ctx,
		`SELECT 1 FROM agents WHERE name = ?`, name).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check worker name: %w", err)
	}
	return true, nil
}

// List 按创建时间倒序分页返回 Worker。
func (store *Store) List(
	ctx context.Context, limit, offset int,
) ([]Record, int, error) {
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	if offset < 0 {
		offset = 0
	}

	rows, err := store.executor.QueryContext(ctx, `
		SELECT `+workerColumns+`
		  FROM agents
		 ORDER BY created_at DESC, id DESC
		 LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("list workers: %w", err)
	}
	defer rows.Close()

	records := make([]Record, 0, limit)
	for rows.Next() {
		row, scanErr := scanWorkerRow(rows)
		if scanErr != nil {
			return nil, 0, fmt.Errorf("scan worker row: %w", scanErr)
		}
		records = append(records, row.Record)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate workers: %w", err)
	}

	var total int
	if err := store.executor.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM agents`).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count workers: %w", err)
	}
	return records, total, nil
}

// InsertWorker 在事务内创建 Worker（agents 行）。
func (store *Store) InsertWorker(
	ctx context.Context, tx *sql.Tx, record Record, tokenHash string,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO agents
			(id, name, agent_type, machine_id, status, token_hash, token_issued_at,
			 platform, hostname, token_version, capabilities_json, last_seen,
			 created_at, updated_at)
		VALUES (?, ?, 'opencode', ?, 'online', ?, ?, ?, ?, 1, '{}', NULL, ?, ?)`,
		record.ID, record.Name, record.Hostname, tokenHash,
		domain.FormatTime(record.TokenIssuedAtValue()), record.Platform, record.Hostname,
		domain.FormatTime(record.CreatedAt), domain.FormatTime(record.UpdatedAt))
	if err != nil {
		return fmt.Errorf("insert worker %s: %w", record.ID, err)
	}
	return nil
}

// TokenIssuedAtValue 返回 Token 签发时间；创建时尚未单独赋值，用创建时间。
func (record Record) TokenIssuedAtValue() time.Time {
	if record.TokenIssuedAt != nil {
		return *record.TokenIssuedAt
	}
	return record.CreatedAt
}

// PairingRecord 是一次性配对凭证。
type PairingRecord struct {
	ID         string
	Name       string
	Platform   string
	Hostname   string
	TokenHash  string
	ExpiresAt  time.Time
	ConsumedAt *time.Time
	CreatedAt  time.Time
}

// FindPairingByHash 按哈希读取配对凭证；不存在返回 (nil, nil)。
func (store *Store) FindPairingByHash(
	ctx context.Context, tokenHash string,
) (*PairingRecord, error) {
	row := store.executor.QueryRowContext(ctx, `
		SELECT id, name, platform, hostname, token_hash, expires_at,
		       consumed_at, created_at
		  FROM worker_pairing_tokens
		 WHERE token_hash = ?`, tokenHash)

	var record PairingRecord
	var expiresAt, createdAt string
	var consumedAt sql.NullString
	err := row.Scan(&record.ID, &record.Name, &record.Platform, &record.Hostname,
		&record.TokenHash, &expiresAt, &consumedAt, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find pairing token: %w", err)
	}
	if record.ExpiresAt, err = domain.ParseTime(expiresAt); err != nil {
		return nil, fmt.Errorf("parse pairing expires_at: %w", err)
	}
	if record.CreatedAt, err = domain.ParseTime(createdAt); err != nil {
		return nil, fmt.Errorf("parse pairing created_at: %w", err)
	}
	if record.ConsumedAt, err = nullableTime(consumedAt); err != nil {
		return nil, fmt.Errorf("parse pairing consumed_at: %w", err)
	}
	return &record, nil
}

// InsertPairing 在事务内写入一次性配对凭证（只存哈希）。
func (store *Store) InsertPairing(
	ctx context.Context, tx *sql.Tx, record PairingRecord,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO worker_pairing_tokens
			(id, name, platform, hostname, token_hash, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		record.ID, record.Name, record.Platform, record.Hostname,
		record.TokenHash, domain.FormatTime(record.ExpiresAt),
		domain.FormatTime(record.CreatedAt))
	if err != nil {
		return fmt.Errorf("insert pairing token: %w", err)
	}
	return nil
}

// ConsumePairing 条件消费配对凭证；返回是否由本次调用成功消费。
func (store *Store) ConsumePairing(
	ctx context.Context, tx *sql.Tx, pairingID, workerID string, now time.Time,
) (bool, error) {
	result, err := tx.ExecContext(ctx, `
		UPDATE worker_pairing_tokens
		   SET consumed_at = ?, consumed_worker_id = ?
		 WHERE id = ? AND consumed_at IS NULL AND expires_at > ?`,
		domain.FormatTime(now), workerID, pairingID, domain.FormatTime(now))
	if err != nil {
		return false, fmt.Errorf("consume pairing token: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("consume pairing rows: %w", err)
	}
	return affected == 1, nil
}

// SetDisabled 把 Worker 置为 disabled；已撤销或已是 disabled 时影响 0 行。
func (store *Store) SetDisabled(
	ctx context.Context, tx *sql.Tx, workerID string, now time.Time,
) (int64, error) {
	result, err := tx.ExecContext(ctx, `
		UPDATE agents
		   SET status = 'disabled', updated_at = ?
		 WHERE id = ? AND token_revoked_at IS NULL AND status != 'disabled'`,
		domain.FormatTime(now), workerID)
	if err != nil {
		return 0, fmt.Errorf("disable worker %s: %w", workerID, err)
	}
	return result.RowsAffected()
}

// SetEnabled 把 disabled Worker 恢复为 offline（下一次心跳转 online）。
func (store *Store) SetEnabled(
	ctx context.Context, tx *sql.Tx, workerID string, now time.Time,
) (int64, error) {
	result, err := tx.ExecContext(ctx, `
		UPDATE agents
		   SET status = 'offline', updated_at = ?
		 WHERE id = ? AND token_revoked_at IS NULL AND status = 'disabled'`,
		domain.FormatTime(now), workerID)
	if err != nil {
		return 0, fmt.Errorf("enable worker %s: %w", workerID, err)
	}
	return result.RowsAffected()
}

// Revoke 撤销 Worker：清空 token_hash 并写 revoked 时间，终态不可恢复。
func (store *Store) Revoke(
	ctx context.Context, tx *sql.Tx, workerID string, now time.Time,
) (int64, error) {
	result, err := tx.ExecContext(ctx, `
		UPDATE agents
		   SET status = 'disabled', token_hash = '', token_revoked_at = ?, updated_at = ?
		 WHERE id = ? AND token_revoked_at IS NULL`,
		domain.FormatTime(now), domain.FormatTime(now), workerID)
	if err != nil {
		return 0, fmt.Errorf("revoke worker %s: %w", workerID, err)
	}
	return result.RowsAffected()
}

// RotateToken 替换 Token 哈希并递增版本；已撤销时影响 0 行。
func (store *Store) RotateToken(
	ctx context.Context, tx *sql.Tx, workerID, tokenHash string, now time.Time,
) (int64, error) {
	result, err := tx.ExecContext(ctx, `
		UPDATE agents
		   SET token_hash = ?, token_issued_at = ?, token_version = token_version + 1,
		       updated_at = ?
		 WHERE id = ? AND token_revoked_at IS NULL`,
		tokenHash, domain.FormatTime(now), domain.FormatTime(now), workerID)
	if err != nil {
		return 0, fmt.Errorf("rotate worker token %s: %w", workerID, err)
	}
	return result.RowsAffected()
}

// Heartbeat 更新在线时间与运行信息；disabled/revoked 时影响 0 行。
func (store *Store) Heartbeat(
	ctx context.Context, tx *sql.Tx, workerID, capabilitiesJSON string, now time.Time,
) (int64, error) {
	result, err := tx.ExecContext(ctx, `
		UPDATE agents
		   SET status = 'online', last_seen = ?, capabilities_json = ?, updated_at = ?
		 WHERE id = ? AND token_revoked_at IS NULL AND status != 'disabled'`,
		domain.FormatTime(now), capabilitiesJSON, domain.FormatTime(now), workerID)
	if err != nil {
		return 0, fmt.Errorf("worker heartbeat %s: %w", workerID, err)
	}
	return result.RowsAffected()
}
