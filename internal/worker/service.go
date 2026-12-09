package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/audit"
	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/security"
)

// 展示字段的长度上限（防御性，不影响身份安全）。
const (
	maxNameLength     = 100
	maxPlatformLength = 50
	maxHostnameLength = 200
	maxRuntimeLength  = 50
	maxVersionLength  = 100
)

// Service 提供 Worker 配对、认证与生命周期操作。
type Service struct {
	db  *sql.DB
	now func() time.Time
}

// NewService 创建 Worker 服务。
func NewService(db *sql.DB) *Service {
	return &Service{db: db, now: time.Now}
}

// CreatePairing 生成本地一次性配对凭证。
//
// 明文凭证只在此处返回一次；数据库只存 SHA-256，有效期 5 分钟。
func (service *Service) CreatePairing(
	ctx context.Context, name, platform, hostname string,
) (pairingID, pairingCode string, expiresAt time.Time, err error) {
	normalizedName, err := normalizeDisplayName(name)
	if err != nil {
		return "", "", time.Time{}, err
	}
	normalizedPlatform := strings.TrimSpace(platform)
	if len([]rune(normalizedPlatform)) > maxPlatformLength {
		return "", "", time.Time{}, fmt.Errorf("%w: platform exceeds %d characters",
			ErrInvalidInput, maxPlatformLength)
	}
	normalizedHostname := strings.TrimSpace(hostname)
	if len([]rune(normalizedHostname)) > maxHostnameLength {
		return "", "", time.Time{}, fmt.Errorf("%w: hostname exceeds %d characters",
			ErrInvalidInput, maxHostnameLength)
	}

	lookupStore := NewStore(service.db)
	nameTaken, err := lookupStore.NameExists(ctx, normalizedName)
	if err != nil {
		return "", "", time.Time{}, err
	}
	if nameTaken {
		return "", "", time.Time{}, fmt.Errorf("%w: %s", ErrWorkerNameTaken, normalizedName)
	}

	pairingCode, err = security.GenerateToken(pairingTokenPrefix)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("generate pairing token: %w", err)
	}

	now := service.now().UTC()
	expiresAt = now.Add(PairingTTL)
	record := PairingRecord{
		ID:        domain.NewID(),
		Name:      normalizedName,
		Platform:  normalizedPlatform,
		Hostname:  normalizedHostname,
		TokenHash: security.HashToken(pairingCode),
		ExpiresAt: expiresAt,
		CreatedAt: now,
	}

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("begin pairing transaction: %w", err)
	}
	defer tx.Rollback()

	if err := NewStore(tx).InsertPairing(ctx, tx, record); err != nil {
		return "", "", time.Time{}, err
	}
	if err := audit.InsertTx(ctx, tx, audit.Event{
		Action:     "worker.pairing_created",
		Actor:      "user:local",
		TargetType: "worker_pairing",
		TargetID:   record.ID,
		Details:    map[string]any{"name": record.Name, "platform": record.Platform},
	}, now); err != nil {
		return "", "", time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return "", "", time.Time{}, fmt.Errorf("commit pairing creation: %w", err)
	}
	return record.ID, pairingCode, expiresAt, nil
}

// Pair 使用一次性配对凭证创建 Worker，并返回仅此一次的明文 Token。
//
// 消费凭证、创建 Worker、写审计在同一个 WriteTx 内；并发使用同一凭证
// 由条件 UPDATE 保证只有一个成功。
func (service *Service) Pair(
	ctx context.Context, pairingCode string,
) (*Record, string, error) {
	pairingCode = strings.TrimSpace(pairingCode)
	if pairingCode == "" {
		return nil, "", ErrPairingInvalid
	}

	now := service.now().UTC()
	tokenHash := security.HashToken(pairingCode)

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, "", fmt.Errorf("begin pair transaction: %w", err)
	}
	defer tx.Rollback()

	store := NewStore(tx)
	pairing, err := store.FindPairingByHash(ctx, tokenHash)
	if err != nil {
		return nil, "", err
	}
	if pairing == nil {
		return nil, "", ErrPairingInvalid
	}
	if pairing.ConsumedAt != nil {
		return nil, "", ErrPairingConsumed
	}
	if !pairing.ExpiresAt.After(now) {
		return nil, "", ErrPairingExpired
	}

	workerID := domain.NewID()
	consumed, err := store.ConsumePairing(ctx, tx, pairing.ID, workerID, now)
	if err != nil {
		return nil, "", err
	}
	if !consumed {
		return nil, "", ErrPairingConsumed
	}

	workerToken, err := security.GenerateToken(security.AgentTokenPrefix)
	if err != nil {
		return nil, "", fmt.Errorf("generate worker token: %w", err)
	}
	workerTokenHash := security.HashToken(workerToken)

	record := Record{
		ID:            workerID,
		Name:          pairing.Name,
		Platform:      pairing.Platform,
		Hostname:      pairing.Hostname,
		DBStatus:      "online",
		TokenVersion:  1,
		TokenIssuedAt: &now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := store.InsertWorker(ctx, tx, record, workerTokenHash); err != nil {
		if isUniqueViolation(err) {
			nameTaken, nameErr := store.NameExists(ctx, record.Name)
			if nameErr != nil {
				return nil, "", nameErr
			}
			if nameTaken {
				return nil, "", fmt.Errorf("%w: %s", ErrWorkerNameTaken, record.Name)
			}
		}
		return nil, "", err
	}

	if err := audit.InsertTx(ctx, tx, audit.Event{
		Action:     "worker.paired",
		Actor:      "worker",
		TargetType: "worker",
		TargetID:   record.ID,
		Details:    map[string]any{"name": record.Name, "platform": record.Platform},
	}, now); err != nil {
		return nil, "", err
	}
	if err := tx.Commit(); err != nil {
		return nil, "", fmt.Errorf("commit pairing: %w", err)
	}
	return &record, workerToken, nil
}

// Authenticate 按 Bearer Token 认证 Worker。
//
// 身份完全由数据库按哈希查出的行决定；调用方不能自报 ID。
// 缺失/错误/disabled/revoked 统一返回 ErrUnauthorized。
func (service *Service) Authenticate(
	ctx context.Context, plainToken string,
) (*AuthenticatedWorker, error) {
	plainToken = strings.TrimSpace(plainToken)
	if plainToken == "" {
		return nil, ErrUnauthorized
	}

	row, err := NewStore(service.db).FindByTokenHash(ctx, security.HashToken(plainToken))
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, ErrUnauthorized
	}
	// 数据库已按哈希命中；这里再做一次常量时间比较，避免把比较语义交给 SQL。
	if !security.VerifyToken(plainToken, row.TokenHash) {
		return nil, ErrUnauthorized
	}
	if row.RevokedAt != nil || row.DBStatus == "disabled" {
		return nil, ErrUnauthorized
	}
	return &AuthenticatedWorker{
		ID:           row.ID,
		Name:         row.Name,
		Platform:     row.Platform,
		TokenVersion: row.TokenVersion,
	}, nil
}

// Heartbeat 更新 Worker 在线时间与运行信息；不修改安全状态、不写审计。
func (service *Service) Heartbeat(
	ctx context.Context, workerID, version, runtimeName, runtimeVersion string,
) (time.Time, error) {
	version = strings.TrimSpace(version)
	runtimeName = strings.TrimSpace(runtimeName)
	runtimeVersion = strings.TrimSpace(runtimeVersion)
	if len([]rune(version)) > maxVersionLength ||
		len([]rune(runtimeName)) > maxRuntimeLength ||
		len([]rune(runtimeVersion)) > maxVersionLength {
		return time.Time{}, fmt.Errorf("%w: heartbeat fields are too long", ErrInvalidInput)
	}

	now := service.now().UTC()
	capabilities, err := json.Marshal(map[string]string{
		"version":         version,
		"runtime":         runtimeName,
		"runtime_version": runtimeVersion,
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("encode heartbeat: %w", err)
	}

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return time.Time{}, fmt.Errorf("begin heartbeat transaction: %w", err)
	}
	defer tx.Rollback()

	affected, err := NewStore(tx).Heartbeat(ctx, tx, workerID, string(capabilities), now)
	if err != nil {
		return time.Time{}, err
	}
	if affected == 0 {
		return time.Time{}, ErrUnauthorized
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, fmt.Errorf("commit heartbeat: %w", err)
	}
	return now, nil
}

// List 返回 Worker 分页列表与总数。
func (service *Service) List(
	ctx context.Context, limit, offset int,
) ([]Record, int, error) {
	return NewStore(service.db).List(ctx, limit, offset)
}

// Get 返回单个 Worker。
func (service *Service) Get(ctx context.Context, workerID string) (*Record, error) {
	row, err := NewStore(service.db).FindByID(ctx, workerID)
	if err != nil {
		return nil, err
	}
	return &row.Record, nil
}

// Disable 禁用 Worker。已禁用时幂等返回；已撤销返回 ErrWorkerRevoked。
func (service *Service) Disable(ctx context.Context, workerID string) (*Record, error) {
	return service.changeStatus(ctx, workerID, "worker.disabled",
		func(store *Store, tx *sql.Tx, row *workerRow, now time.Time) (bool, error) {
			if row.DBStatus == "disabled" {
				return false, nil
			}
			affected, err := store.SetDisabled(ctx, tx, workerID, now)
			return affected == 1, err
		})
}

// Enable 重新启用 Worker。已 active 时幂等返回；已撤销返回 ErrWorkerRevoked。
func (service *Service) Enable(ctx context.Context, workerID string) (*Record, error) {
	return service.changeStatus(ctx, workerID, "worker.enabled",
		func(store *Store, tx *sql.Tx, row *workerRow, now time.Time) (bool, error) {
			if row.DBStatus != "disabled" {
				return false, nil
			}
			affected, err := store.SetEnabled(ctx, tx, workerID, now)
			return affected == 1, err
		})
}

// Revoke 撤销 Worker（终态）：清空 Token 哈希并记录撤销时间。
func (service *Service) Revoke(ctx context.Context, workerID string) (*Record, error) {
	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin revoke transaction: %w", err)
	}
	defer tx.Rollback()

	store := NewStore(tx)
	row, err := store.FindByID(ctx, workerID)
	if err != nil {
		return nil, err
	}
	if row.RevokedAt != nil {
		return &row.Record, nil
	}

	now := service.now().UTC()
	affected, err := store.Revoke(ctx, tx, workerID, now)
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, ErrWorkerRevoked
	}
	if err := audit.InsertTx(ctx, tx, audit.Event{
		Action:     "worker.revoked",
		Actor:      "user:local",
		TargetType: "worker",
		TargetID:   workerID,
		Details:    map[string]any{"name": row.Name},
	}, now); err != nil {
		return nil, err
	}

	updated, err := store.FindByID(ctx, workerID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit revoke: %w", err)
	}
	return &updated.Record, nil
}

// RotateToken 轮换 Token；旧 Token 立即失效，新明文只返回一次。
func (service *Service) RotateToken(
	ctx context.Context, workerID string,
) (*Record, string, error) {
	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, "", fmt.Errorf("begin rotate transaction: %w", err)
	}
	defer tx.Rollback()

	store := NewStore(tx)
	row, err := store.FindByID(ctx, workerID)
	if err != nil {
		return nil, "", err
	}
	if row.RevokedAt != nil {
		return nil, "", ErrWorkerRevoked
	}

	newToken, err := security.GenerateToken(security.AgentTokenPrefix)
	if err != nil {
		return nil, "", fmt.Errorf("generate rotated token: %w", err)
	}
	now := service.now().UTC()
	affected, err := store.RotateToken(ctx, tx, workerID, security.HashToken(newToken), now)
	if err != nil {
		return nil, "", err
	}
	if affected == 0 {
		return nil, "", ErrWorkerRevoked
	}
	if err := audit.InsertTx(ctx, tx, audit.Event{
		Action:     "worker.token_rotated",
		Actor:      "user:local",
		TargetType: "worker",
		TargetID:   workerID,
		Details:    map[string]any{"name": row.Name},
	}, now); err != nil {
		return nil, "", err
	}

	updated, err := store.FindByID(ctx, workerID)
	if err != nil {
		return nil, "", err
	}
	if err := tx.Commit(); err != nil {
		return nil, "", fmt.Errorf("commit rotate: %w", err)
	}
	return &updated.Record, newToken, nil
}

// changeStatus 是 disable/enable 的公共实现：撤销检查 + 条件更新 + 审计。
func (service *Service) changeStatus(
	ctx context.Context, workerID, auditAction string,
	apply func(store *Store, tx *sql.Tx, row *workerRow, now time.Time) (bool, error),
) (*Record, error) {
	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin worker status transaction: %w", err)
	}
	defer tx.Rollback()

	store := NewStore(tx)
	row, err := store.FindByID(ctx, workerID)
	if err != nil {
		return nil, err
	}
	if row.RevokedAt != nil {
		return nil, ErrWorkerRevoked
	}

	now := service.now().UTC()
	changed, err := apply(store, tx, row, now)
	if err != nil {
		return nil, err
	}
	if changed {
		if err := audit.InsertTx(ctx, tx, audit.Event{
			Action:     auditAction,
			Actor:      "user:local",
			TargetType: "worker",
			TargetID:   workerID,
			Details:    map[string]any{"name": row.Name},
		}, now); err != nil {
			return nil, err
		}
	}

	updated, err := store.FindByID(ctx, workerID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit worker status: %w", err)
	}
	return &updated.Record, nil
}

func normalizeDisplayName(name string) (string, error) {
	normalized := strings.TrimSpace(name)
	if normalized == "" {
		return "", fmt.Errorf("%w: name must not be empty", ErrInvalidInput)
	}
	if len([]rune(normalized)) > maxNameLength {
		return "", fmt.Errorf("%w: name exceeds %d characters", ErrInvalidInput, maxNameLength)
	}
	for _, character := range normalized {
		if character < 0x20 || character == 0x7f {
			return "", fmt.Errorf("%w: name must not contain control characters", ErrInvalidInput)
		}
	}
	return normalized, nil
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique constraint failed") ||
		strings.Contains(message, "constraint failed: unique")
}
