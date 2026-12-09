package project

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

// Store 是 projects 表的数据访问层。
//
// 约定与 execution.Store 一致：写操作必须由调用方传入 *sql.Tx（事务由 Service 开启），
// 只读查询直接用 *sql.DB。签名本身就能防止「事务内误用 db」。
//
// 本层不做路径授权判断，也不访问文件系统 —— 那是 Service 与 Worker 的职责。
type Store struct {
	db *sql.DB
}

// NewStore 创建存储。
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

const projectColumns = `
	id, name, description, root_path, root_path_key, status,
	test_command, default_branch, is_worktree, git_root, verified_at,
	policy_version, created_at, updated_at`

// scanProject 把一行扫进 Project。
func scanProject(scanner interface {
	Scan(dest ...any) error
}) (Project, error) {
	var projectRecord Project
	var status string
	var isWorktree int
	var verifiedAt sql.NullString
	var createdAt, updatedAt string

	err := scanner.Scan(
		&projectRecord.ID, &projectRecord.Name, &projectRecord.Description,
		&projectRecord.RootPath, &projectRecord.RootPathKey, &status,
		&projectRecord.TestCommand, &projectRecord.DefaultBranch, &isWorktree,
		&projectRecord.GitRoot, &verifiedAt, &projectRecord.PolicyVersion,
		&createdAt, &updatedAt,
	)
	if err != nil {
		return Project{}, err
	}

	projectRecord.Status = Status(status)
	projectRecord.IsWorktree = isWorktree != 0

	if projectRecord.CreatedAt, err = domain.ParseTime(createdAt); err != nil {
		return Project{}, fmt.Errorf("parse created_at: %w", err)
	}
	if projectRecord.UpdatedAt, err = domain.ParseTime(updatedAt); err != nil {
		return Project{}, fmt.Errorf("parse updated_at: %w", err)
	}
	if verifiedAt.Valid && verifiedAt.String != "" {
		parsed, parseErr := domain.ParseTime(verifiedAt.String)
		if parseErr != nil {
			return Project{}, fmt.Errorf("parse verified_at: %w", parseErr)
		}
		projectRecord.VerifiedAt = &parsed
	}

	return projectRecord, nil
}

// queryRower 抽象「能执行单行查询」的对象，让同一段查询逻辑
// 既能用 *sql.DB（普通读取），也能用 *sql.Tx（事务内读取）。
type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// FindByID 按主键读取项目。不存在时返回 ErrProjectNotFound。
func (store *Store) FindByID(ctx context.Context, projectID string) (*Project, error) {
	return store.findByID(ctx, store.db, projectID)
}

// FindByIDTx 在事务内按主键读取项目。
//
// Update / Delete 必须用这个版本：它们需要「读到的行」与「随后写入的行」
// 处于同一个 IMMEDIATE 事务里，否则并发补丁会互相覆盖。
func (store *Store) FindByIDTx(ctx context.Context, tx *sql.Tx, projectID string) (*Project, error) {
	return store.findByID(ctx, tx, projectID)
}

func (store *Store) findByID(
	ctx context.Context, queryer queryRower, projectID string,
) (*Project, error) {
	row := queryer.QueryRowContext(ctx, `
		SELECT `+projectColumns+`
		  FROM projects
		 WHERE id = ?`, projectID)

	projectRecord, err := scanProject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, NewNotFoundError(projectID)
	}
	if err != nil {
		return nil, fmt.Errorf("find project %s: %w", projectID, err)
	}
	return &projectRecord, nil
}

// FindByRootPathKey 按规范化键读取项目。
//
// 不存在返回 (nil, nil) —— 「没查到」是重复检查的正常分支，不是错误。
func (store *Store) FindByRootPathKey(ctx context.Context, rootPathKey string) (*Project, error) {
	row := store.db.QueryRowContext(ctx, `
		SELECT `+projectColumns+`
		  FROM projects
		 WHERE root_path_key = ?`, rootPathKey)

	projectRecord, err := scanProject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find project by root path key: %w", err)
	}
	return &projectRecord, nil
}

// Insert 在事务内创建一个项目。
//
// root_path_key 的唯一性由数据库索引 ux_projects_root_key 做最终保障：
// 并发创建时即使两条请求都通过了 Service 的预检查，也只有一个能插入成功。
// 唯一冲突映射成 ErrProjectAlreadyExists，SQLite 原始错误不外泄。
func (store *Store) Insert(ctx context.Context, tx *sql.Tx, projectRecord Project) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO projects
			(id, name, description, root_path, root_path_key, status,
			 test_command, default_branch, is_worktree, git_root, verified_at,
			 policy_version, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		projectRecord.ID, projectRecord.Name, projectRecord.Description,
		projectRecord.RootPath, projectRecord.RootPathKey, string(projectRecord.Status),
		projectRecord.TestCommand, projectRecord.DefaultBranch,
		boolToInteger(projectRecord.IsWorktree), projectRecord.GitRoot,
		nullableTimeValue(projectRecord.VerifiedAt), projectRecord.PolicyVersion,
		domain.FormatTime(projectRecord.CreatedAt), domain.FormatTime(projectRecord.UpdatedAt),
	)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: root path already registered", ErrProjectAlreadyExists)
		}
		return fmt.Errorf("insert project %s: %w", projectRecord.ID, err)
	}
	return nil
}

// Update 在事务内更新允许修改的字段。
//
// 只写 name / description / test_command / status / updated_at。
// root_path 与 root_path_key 不出现在 SET 子句里 —— 路径在 V0.1 不可修改
// （docs/api-design.md 2.3），这是「Update 无法绕过 PathChecker」的结构性保证，
// 而不是靠上层记得不去传。
//
// is_worktree / git_root / verified_at / policy_version 由 Worker 验证后回填，
// default_branch 在创建后不再修改，这里都不碰。
func (store *Store) Update(ctx context.Context, tx *sql.Tx, projectRecord Project) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE projects
		   SET name = ?, description = ?, test_command = ?, status = ?, updated_at = ?
		 WHERE id = ?`,
		projectRecord.Name, projectRecord.Description, projectRecord.TestCommand,
		string(projectRecord.Status), domain.FormatTime(projectRecord.UpdatedAt),
		projectRecord.ID,
	)
	if err != nil {
		return fmt.Errorf("update project %s: %w", projectRecord.ID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("update project rows %s: %w", projectRecord.ID, err)
	}
	if affected == 0 {
		return NewNotFoundError(projectRecord.ID)
	}
	return nil
}

// Archive 在事务内把项目标记为 archived（项目生命周期里的「删除」）。
//
// 不做物理删除：tasks.project_id 是 ON DELETE RESTRICT，且设计明确规定
// status=archived 代替物理删除，历史任务的 project_id 必须永远有效
// （docs/database-design.md 2.1）。
//
// 条件 status <> 'archived' 让重复归档成为幂等操作：已是 archived 时
// 不影响任何行，也不刷新 updated_at。项目是否存在由调用方先确认。
func (store *Store) Archive(ctx context.Context, tx *sql.Tx, projectID string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE projects
		   SET status = 'archived', updated_at = ?
		 WHERE id = ? AND status <> 'archived'`,
		domain.FormatTime(now), projectID,
	)
	if err != nil {
		return fmt.Errorf("archive project %s: %w", projectID, err)
	}
	return nil
}

// List 按状态筛选并分页返回项目，按 updated_at 倒序。
//
// 注意：这里只是仓储级分页（limit/offset）。API 层的复合游标
// (updated_at, id) 在接入 HTTP 时再加，避免现在造出与文档不一致的契约。
func (store *Store) List(ctx context.Context, status Status, limit, offset int) ([]Project, error) {
	if status != "" && !status.IsValid() {
		return nil, fmt.Errorf("%w: %s", ErrInvalidProjectStatus, status)
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}

	query := `SELECT ` + projectColumns + ` FROM projects`
	arguments := make([]any, 0, 3)
	if status != "" {
		query += ` WHERE status = ?`
		arguments = append(arguments, string(status))
	}
	query += ` ORDER BY updated_at DESC, id DESC LIMIT ? OFFSET ?`
	arguments = append(arguments, limit, offset)

	rows, err := store.db.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer rows.Close()

	records := make([]Project, 0, limit)
	for rows.Next() {
		projectRecord, scanErr := scanProject(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan project row: %w", scanErr)
		}
		records = append(records, projectRecord)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate projects: %w", err)
	}
	return records, nil
}

// Count 返回满足状态筛选的项目总数，供列表分页信息使用。
func (store *Store) Count(ctx context.Context, status Status) (int, error) {
	if status != "" && !status.IsValid() {
		return 0, fmt.Errorf("%w: %s", ErrInvalidProjectStatus, status)
	}

	query := `SELECT COUNT(*) FROM projects`
	arguments := make([]any, 0, 1)
	if status != "" {
		query += ` WHERE status = ?`
		arguments = append(arguments, string(status))
	}

	var total int
	if err := store.db.QueryRowContext(ctx, query, arguments...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count projects: %w", err)
	}
	return total, nil
}

func boolToInteger(value bool) int {
	if value {
		return 1
	}
	return 0
}

func nullableTimeValue(value *time.Time) any {
	if value == nil {
		return nil
	}
	return domain.FormatTime(*value)
}

// isUniqueViolation 判断是否是唯一约束冲突。
//
// modernc.org/sqlite 返回的错误文本包含 "UNIQUE constraint failed" 或
// "constraint failed: unique"，不同版本大小写不一，统一转小写后匹配。
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique constraint failed") ||
		strings.Contains(message, "constraint failed: unique")
}
