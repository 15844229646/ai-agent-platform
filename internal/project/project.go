// Package project 实现项目登记：领域模型、持久化与创建时的路径授权。
//
// 职责边界（docs/security-design.md 3.2）：
//   - Hub 记录项目元数据，并做「路径字符串是否在 allowed_roots 内」的授权判断
//   - Hub 不检查目录是否存在、不解析符号链接、不执行任何 git 命令
//   - 真实目录、symlink / junction 逃逸、Git 工作区由 Worker 在领取任务时验证
//
// 所以本包的任何函数都不允许访问文件系统。路径校验一律走
// security.PathChecker.AuthorizeLexical（纯词法），不使用 os.Stat / EvalSymlinks。
package project

import (
	"errors"
	"fmt"
	"time"
)

// Status 是项目状态。取值与数据库 CHECK 约束一致。
type Status string

const (
	StatusActive   Status = "active"
	StatusPaused   Status = "paused"
	StatusArchived Status = "archived"
)

// IsValid 判断状态是否是已知取值。
func (status Status) IsValid() bool {
	switch status {
	case StatusActive, StatusPaused, StatusArchived:
		return true
	}
	return false
}

// Project 是 projects 表的一行，也是 project 包的领域对象。
//
// 字段与数据库列一一对应，不额外发明字段。RootPath 在 V0.1 不可修改
// （docs/api-design.md 2.3）：换路径的正确做法是归档旧项目再新建。
type Project struct {
	ID            string
	Name          string
	Description   string
	RootPath      string
	RootPathKey   string
	Status        Status
	TestCommand   string
	DefaultBranch string
	// IsWorktree / GitRoot / VerifiedAt 由 Worker 验证后回填，Hub 不自行推断。
	IsWorktree    bool
	GitRoot       string
	VerifiedAt    *time.Time
	PolicyVersion int
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// 领域错误。handler 层按这些值映射 HTTP 状态码，不解析错误字符串。
var (
	// ErrInvalidProjectName 表示名称不合法（空、过长或含控制字符）。
	ErrInvalidProjectName = errors.New("invalid project name")

	// ErrInvalidProjectPath 表示路径格式不合法（空、相对路径、含 ".."、UNC）。
	ErrInvalidProjectPath = errors.New("invalid project path")

	// ErrProjectPathOutsideAllowedRoots 表示路径格式正确但不在授权根目录内。
	// 与 ErrInvalidProjectPath 分开，是因为前者对应 403，后者对应 422。
	ErrProjectPathOutsideAllowedRoots = errors.New("project path is outside allowed roots")

	// ErrProjectAlreadyExists 表示 root_path_key 已被其他项目占用。
	ErrProjectAlreadyExists = errors.New("project already exists")

	// ErrProjectNotFound 表示项目不存在。
	ErrProjectNotFound = errors.New("project not found")

	// ErrInvalidProjectStatus 表示传入了未知的项目状态。
	ErrInvalidProjectStatus = errors.New("invalid project status")

	// ErrProjectArchived 表示项目已归档。archived 是终态：不能 PATCH，
	// 也不能通过任何更新接口恢复（docs/development-roadmap.md 的项目生命周期）。
	ErrProjectArchived = errors.New("project is archived")

	// ErrProjectStatusConflict 表示状态变更不符合生命周期规则
	// （例如试图通过 PATCH 把项目改成 archived，归档只能走 Delete）。
	ErrProjectStatusConflict = errors.New("project status transition is not allowed")
)

// NewNotFoundError 构造带项目 ID 的未找到错误。
//
// 只带 ID（调用方已知），不带 root_path —— 路径属于本地环境信息，不进错误消息。
func NewNotFoundError(projectID string) error {
	return fmt.Errorf("%w: %s", ErrProjectNotFound, projectID)
}

// defaultBranchName 是创建项目时未指定分支的默认值，与数据库默认值一致。
const defaultBranchName = "main"

// maxProjectNameRunes 是名称的防御性上限。
//
// 设计文档未规定长度，这里给一个足够宽的值，避免异常长名称污染列表与日志。
const maxProjectNameRunes = 100
