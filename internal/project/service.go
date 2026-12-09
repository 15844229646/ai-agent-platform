package project

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/security"
)

// CreateInput 是创建项目的输入。
//
// 与 POST /projects 的请求体对应；本阶段不暴露 HTTP，仅由后续 handler 组装。
type CreateInput struct {
	Name          string
	Description   string
	RootPath      string
	TestCommand   string
	DefaultBranch string
}

// Service 提供项目领域操作。
type Service struct {
	db      *sql.DB
	store   *Store
	checker *security.PathChecker
	now     func() time.Time
}

// NewService 创建服务。
//
// checker 必须非空：没有它就无法判断路径是否在 allowed_roots 内，
// 静默放行会直接击穿路径白名单。空 allowed_roots 在 NewPathChecker 阶段就已被拒绝。
//
// Hub 侧应使用 NewPathChecker(roots, false) 构造 —— 项目登记只做词法授权，
// 解析符号链接会引入不必要的文件系统访问；AuthorizeLexical 不做解析，
// 两边保持一致才能避免「校验用的路径」与「根目录的形态」不一致。
func NewService(db *sql.DB, checker *security.PathChecker) (*Service, error) {
	if db == nil {
		return nil, errors.New("project service requires a database")
	}
	if checker == nil {
		return nil, errors.New("project service requires a path checker")
	}
	return &Service{
		db:      db,
		store:   NewStore(db),
		checker: checker,
		now:     time.Now,
	}, nil
}

// Create 登记一个项目。
//
// 流程（docs/api-design.md 2.2）：
//  1. 校验名称
//  2. 词法路径授权：PathChecker.AuthorizeLexical（不接触文件系统）
//  3. 得到规范化路径，派生 root_path_key
//  4. 预查重（友好错误）；数据库唯一索引是最终保障
//  5. 单事务插入
//
// 不检查目录是否存在，也不执行 git —— Hub 不碰项目目录。
// 因此「创建成功」只表示路径格式合法且在白名单内，不表示 Worker 已确认可用。
func (service *Service) Create(ctx context.Context, input CreateInput) (*Project, error) {
	name, err := normalizeName(input.Name)
	if err != nil {
		return nil, err
	}

	rawRootPath := strings.TrimSpace(input.RootPath)
	if strings.ContainsRune(rawRootPath, 0) {
		return nil, fmt.Errorf("%w: path contains NUL", ErrInvalidProjectPath)
	}

	normalizedRootPath, err := service.checker.AuthorizeLexical(rawRootPath)
	if err != nil {
		return nil, mapPathError(err)
	}
	rootPathKey := RootPathKey(normalizedRootPath)

	existing, err := service.store.FindByRootPathKey(ctx, rootPathKey)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, fmt.Errorf("%w: root path already registered", ErrProjectAlreadyExists)
	}

	defaultBranch := strings.TrimSpace(input.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = defaultBranchName
	}

	now := service.now().UTC()
	projectRecord := Project{
		ID:            domain.NewID(),
		Name:          name,
		Description:   strings.TrimSpace(input.Description),
		RootPath:      normalizedRootPath,
		RootPathKey:   rootPathKey,
		Status:        StatusActive,
		TestCommand:   strings.TrimSpace(input.TestCommand),
		DefaultBranch: defaultBranch,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin project creation: %w", err)
	}
	defer tx.Rollback()

	if err := service.store.Insert(ctx, tx, projectRecord); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit project creation: %w", err)
	}

	return &projectRecord, nil
}

// Get 按 ID 返回项目。不存在时返回 ErrProjectNotFound。
func (service *Service) Get(ctx context.Context, projectID string) (*Project, error) {
	return service.store.FindByID(ctx, projectID)
}

// List 按状态筛选并分页返回项目，排序与边界规则见 Store.List。
func (service *Service) List(
	ctx context.Context, status Status, limit, offset int,
) ([]Project, error) {
	return service.store.List(ctx, status, limit, offset)
}

// Count 返回满足状态筛选的项目总数，用于列表分页信息。
//
// 与 List 分开查询：两次读之间可能有并发写入，total 与 items 不保证
// 同一快照。V0.1 的控制台列表可以接受这一点；需要严格一致时再用 ReadTx 包住两次查询。
func (service *Service) Count(ctx context.Context, status Status) (int, error) {
	return service.store.Count(ctx, status)
}

// UpdateInput 是 PATCH /projects/{id} 的业务输入。
//
// 用指针区分「未提供」与「提供空值」：nil 表示不修改。
// 故意没有 RootPath / RootPathKey / DefaultBranch：
//   - 路径在 V0.1 不可修改（docs/api-design.md 2.3）
//   - default_branch 不在 PATCH 允许字段列表里
//
// 这样「Update 绕过路径授权」在类型层面就不可能发生。
type UpdateInput struct {
	Name        *string
	Description *string
	TestCommand *string
	Status      *Status
}

// IsEmpty 判断本次更新是否没有任何字段。
func (input UpdateInput) IsEmpty() bool {
	return input.Name == nil && input.Description == nil &&
		input.TestCommand == nil && input.Status == nil
}

// Update 更新项目允许修改的字段。
//
// 状态生命周期（本阶段正式规则）：
//
//	active <-> paused
//	active  -> archived（只能由 Delete）
//	paused  -> archived（只能由 Delete）
//	archived 是终态：不能 PATCH，也不能恢复
//
// 校验放在这里而不是 Handler：并发更新同样受约束，HTTP 层无法绕过。
//
// 读取与写入在同一个 WriteTx 内完成（SQLite IMMEDIATE 锁）：
// 两个并发 PATCH 修改不同字段时，后一个会读到前一个已提交的结果，
// 不会出现「用旧值覆盖新值」的丢失更新。
//
// 空补丁不写库，也不推进 updated_at —— 避免无意义的时间戳抖动。
func (service *Service) Update(
	ctx context.Context, projectID string, input UpdateInput,
) (*Project, error) {
	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin project update: %w", err)
	}
	defer tx.Rollback()

	projectRecord, err := service.store.FindByIDTx(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}

	// archived 是终态：任何字段都不允许再改（包括把状态改回去）。
	if projectRecord.Status == StatusArchived {
		return nil, fmt.Errorf("%w: %s", ErrProjectArchived, projectID)
	}

	if input.IsEmpty() {
		return projectRecord, nil
	}

	if input.Name != nil {
		name, nameErr := normalizeName(*input.Name)
		if nameErr != nil {
			return nil, nameErr
		}
		projectRecord.Name = name
	}
	if input.Description != nil {
		projectRecord.Description = strings.TrimSpace(*input.Description)
	}
	if input.TestCommand != nil {
		projectRecord.TestCommand = strings.TrimSpace(*input.TestCommand)
	}
	if input.Status != nil {
		// 归档只能走 Delete；PATCH 直接写 archived 会被拒绝。
		if *input.Status == StatusArchived {
			return nil, fmt.Errorf("%w: archive a project with DELETE", ErrProjectStatusConflict)
		}
		if !input.Status.IsValid() {
			return nil, fmt.Errorf("%w: %s", ErrInvalidProjectStatus, *input.Status)
		}
		// 走到这里只剩 active / paused，二者可互相切换（含保持原值）。
		projectRecord.Status = *input.Status
	}

	projectRecord.UpdatedAt = service.now().UTC()

	if err := service.store.Update(ctx, tx, *projectRecord); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit project update: %w", err)
	}

	return projectRecord, nil
}

// Delete 归档项目（项目生命周期里的「删除」）。
//
// 不做物理删除：tasks.project_id 是 ON DELETE RESTRICT，设计也明确用
// status=archived 代替物理删除，保证历史任务仍能引用该项目。
// 关联的 tasks / executions / logs / artifacts 全部保留不动。
//
// 幂等：重复调用不报错，已是 archived 时不再刷新 updated_at。
func (service *Service) Delete(ctx context.Context, projectID string) error {
	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return fmt.Errorf("begin project archive: %w", err)
	}
	defer tx.Rollback()

	projectRecord, err := service.store.FindByIDTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if projectRecord.Status == StatusArchived {
		return nil
	}

	if err := service.store.Archive(ctx, tx, projectID, service.now().UTC()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit project archive: %w", err)
	}
	return nil
}

// RootPathKey 从 AuthorizeLexical 返回的规范化路径派生唯一键。
//
// 规则（docs/database-design.md 2.1）：小写 + 正斜杠 + 去尾斜杠。
// 入参必须已经是规范化形式 —— 规范化只做一次，避免两处算法分歧导致
// 「校验用的路径」与「唯一键的来源」不是同一个值。
//
// 统一转小写是 Windows 优先的取舍：Linux 上大小写不同的目录会被判为重复。
// 这是设计文档的明确选择（COLLATE NOCASE 不可靠），已在审计报告中记录。
func RootPathKey(normalizedPath string) string {
	return strings.ToLower(normalizedPath)
}

// normalizeName 去掉首尾空白并校验名称。
func normalizeName(rawName string) (string, error) {
	name := strings.TrimSpace(rawName)
	if name == "" {
		return "", fmt.Errorf("%w: name must not be empty", ErrInvalidProjectName)
	}
	if utf8.RuneCountInString(name) > maxProjectNameRunes {
		return "", fmt.Errorf("%w: name exceeds %d characters", ErrInvalidProjectName, maxProjectNameRunes)
	}
	for _, character := range name {
		if character < 0x20 || character == 0x7f {
			return "", fmt.Errorf("%w: name must not contain control characters", ErrInvalidProjectName)
		}
	}
	return name, nil
}

// mapPathError 把 security 包的路径错误映射成项目领域错误。
//
// 刻意不保留原始错误消息：security 的错误里带完整 target path，
// 而路径属于本地环境信息，不应出现在返回给调用方的错误里。
func mapPathError(err error) error {
	switch {
	case errors.Is(err, security.ErrPathOutsideRoots):
		// 授权失败必须与普通参数错误区分：前者 403，后者 422。
		return ErrProjectPathOutsideAllowedRoots
	case errors.Is(err, security.ErrPathEmpty):
		return fmt.Errorf("%w: path must not be empty", ErrInvalidProjectPath)
	case errors.Is(err, security.ErrPathNotAbsolute):
		return fmt.Errorf("%w: path must be absolute", ErrInvalidProjectPath)
	case errors.Is(err, security.ErrPathContainsParentRef):
		return fmt.Errorf("%w: parent directory reference is not allowed", ErrInvalidProjectPath)
	case errors.Is(err, security.ErrPathIsUNC):
		return fmt.Errorf("%w: UNC and device paths are not allowed", ErrInvalidProjectPath)
	default:
		return fmt.Errorf("%w: path normalization failed", ErrInvalidProjectPath)
	}
}
