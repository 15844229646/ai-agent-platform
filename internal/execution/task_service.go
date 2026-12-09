package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

// 创建任务相关的领域错误。
//
// 与任务状态机的 domain.ErrInvalidTransition 区分开：
//   - 参数不合法 → ErrInvalidTaskInput（HTTP 400）
//   - 项目存在但非 active → ErrProjectNotActive（HTTP 409）
//
// 项目状态不是任务状态机的一部分，混用 ErrInvalidTransition 会让调用方
// 无法区分「任务参数错」与「项目状态冲突」。
var (
	// ErrInvalidTaskInput 表示创建任务的参数不合法。
	ErrInvalidTaskInput = errors.New("invalid task input")
	// ErrProjectNotActive 表示项目存在，但不是 active（paused / archived）。
	ErrProjectNotActive = errors.New("project is not accepting new tasks")
	// ErrTaskNotFound 表示任务不存在，或不属于 URL 中指定的项目。
	ErrTaskNotFound = errors.New("task not found")
)

// CreateTaskInput 是创建任务的输入。
//
// 内部字段（id / status / attempt_count / current_execution_id / agent_id /
// claim_token）故意不在这里出现：状态与轮次只能由领域逻辑决定。
type CreateTaskInput struct {
	ProjectID   string
	Title       string
	Description string
	Priority    int
	// PriorityProvided 区分「没传 priority」与「显式传了 0」：
	// 未提供时默认 50，显式 0 则保留 0（priority 合法范围是 0–100）。
	PriorityProvided bool
	Model            string
	MaxAttempts      int
	// MaxAttemptsProvided 同理：未提供默认 3；显式 0 视为非法（范围 1–10）。
	MaxAttemptsProvided bool
	ApprovalMode        string
}

// CreateTaskResult 是创建结果，字段足够 HTTP 层直接组装公开响应。
type CreateTaskResult struct {
	TaskID       string
	ProjectID    string
	Title        string
	Description  string
	Priority     int
	Model        string
	MaxAttempts  int
	ApprovalMode string
	AttemptCount int
	Status       task.Status
	CreatedAt    string
	UpdatedAt    string
}

// 输入校验上限（与 docs/api-design.md 3.1 一致）。
const (
	maxTitleLength       = 200
	maxDescriptionLength = 32000
)

// CreateTask 创建一个处于 pending 状态的任务。
//
// 事务边界（本阶段的关键约束）：
//
//	BEGIN IMMEDIATE
//	  读取项目 status（同一事务内）
//	  确认存在且为 active
//	  INSERT tasks（status 由领域常量决定，客户端不可指定）
//	COMMIT
//
// 项目状态必须与插入处于同一个写事务：归档同样走 WriteTx(BEGIN IMMEDIATE)，
// 两者串行。归档先提交 → 本事务读到 archived 并拒绝；创建先提交 → 任务保留，
// 但后续不会再被领取（Claim 的候选查询与条件更新都要求 project active）。
//
// 纯参数校验放在事务之前：它不依赖任何数据库状态，提前失败可以少占写锁。
func (service *Service) CreateTask(ctx context.Context, input CreateTaskInput) (*CreateTaskResult, error) {
	title := strings.TrimSpace(input.Title)
	if title == "" {
		return nil, fmt.Errorf("%w: title must not be empty", ErrInvalidTaskInput)
	}
	if len([]rune(title)) > maxTitleLength {
		return nil, fmt.Errorf("%w: title exceeds %d characters", ErrInvalidTaskInput, maxTitleLength)
	}
	description := input.Description
	if strings.TrimSpace(description) == "" {
		return nil, fmt.Errorf("%w: description must not be empty", ErrInvalidTaskInput)
	}
	if len([]rune(description)) > maxDescriptionLength {
		return nil, fmt.Errorf("%w: description exceeds %d characters",
			ErrInvalidTaskInput, maxDescriptionLength)
	}
	if input.ProjectID == "" {
		return nil, fmt.Errorf("%w: project_id is required", ErrInvalidTaskInput)
	}

	priority := input.Priority
	if !input.PriorityProvided && priority == 0 {
		priority = 50
	}
	if priority < 0 || priority > 100 {
		return nil, fmt.Errorf("%w: priority must be between 0 and 100", ErrInvalidTaskInput)
	}

	maxAttempts := input.MaxAttempts
	if !input.MaxAttemptsProvided && maxAttempts == 0 {
		maxAttempts = 3
	}
	if maxAttempts < 1 || maxAttempts > 10 {
		return nil, fmt.Errorf("%w: max_attempts must be between 1 and 10", ErrInvalidTaskInput)
	}

	approvalMode := input.ApprovalMode
	if approvalMode == "" {
		approvalMode = "pre_authorize"
	}
	if approvalMode != "pre_authorize" && approvalMode != "interactive" {
		return nil, fmt.Errorf("%w: approval_mode must be pre_authorize or interactive",
			ErrInvalidTaskInput)
	}

	now := service.now().UTC()
	nowText := domain.FormatTime(now)
	taskID := domain.NewID()
	initialStatus := task.StatusPending

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin create-task transaction: %w", err)
	}
	defer tx.Rollback()

	// 项目存在性与状态必须在本事务内判定：事务外读取会留下
	// 「读完 active、归档提交、随后插入」的窗口。
	var projectStatus string
	err = tx.QueryRowContext(ctx,
		`SELECT status FROM projects WHERE id = ?`, input.ProjectID).Scan(&projectStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: project %s", domain.ErrNotFound, input.ProjectID)
	}
	if err != nil {
		return nil, fmt.Errorf("load project %s: %w", input.ProjectID, err)
	}
	if projectStatus != "active" {
		return nil, fmt.Errorf("%w: project %s is %s",
			ErrProjectNotActive, input.ProjectID, projectStatus)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tasks
			(id, project_id, title, description, priority, status,
			 approval_mode, model, attempt_count, max_attempts,
			 created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)`,
		taskID, input.ProjectID, title, description, priority, string(initialStatus),
		approvalMode, input.Model, maxAttempts, nowText, nowText); err != nil {
		return nil, fmt.Errorf("insert task: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create-task: %w", err)
	}

	// 事件在 Commit 之后发布（docs/architecture.md 5.1）。
	service.publisher.Publish("task.created", map[string]any{
		"task_id":    taskID,
		"project_id": input.ProjectID,
		"status":     string(initialStatus),
	})

	return &CreateTaskResult{
		TaskID:       taskID,
		ProjectID:    input.ProjectID,
		Title:        title,
		Description:  description,
		Priority:     priority,
		Model:        input.Model,
		MaxAttempts:  maxAttempts,
		ApprovalMode: approvalMode,
		AttemptCount: 0,
		Status:       initialStatus,
		CreatedAt:    nowText,
		UpdatedAt:    nowText,
	}, nil
}

// CreateProject 创建一个项目（供测试与后续 API 使用）。
//
// RootPathKey 由调用方归一（小写 + 正斜杠 + 去尾斜杠）；
// 归一逻辑属于 project 包，本方法只负责落库。
func (service *Service) CreateProject(
	ctx context.Context, projectID, name, rootPath, rootPathKey string,
) error {
	now := domain.FormatTime(service.now().UTC())
	_, err := service.db.ExecContext(ctx, `
		INSERT INTO projects (id, name, root_path, root_path_key, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		projectID, name, rootPath, rootPathKey, now, now)
	if err != nil {
		return fmt.Errorf("insert project %s: %w", projectID, err)
	}
	return nil
}

// CreateAgent 创建一个 Agent（供测试与配对流程使用）。
func (service *Service) CreateAgent(
	ctx context.Context, agentID, name, tokenHash string,
) error {
	now := domain.FormatTime(service.now().UTC())
	_, err := service.db.ExecContext(ctx, `
		INSERT INTO agents (id, name, status, token_hash, created_at, updated_at)
		VALUES (?, ?, 'online', ?, ?, ?)`,
		agentID, name, tokenHash, now, now)
	if err != nil {
		return fmt.Errorf("insert agent %s: %w", agentID, err)
	}
	return nil
}

// GetTaskStatus 读取任务当前状态（供测试与 HTTP 层使用）。
func (service *Service) GetTaskStatus(ctx context.Context, taskID string) (task.Status, error) {
	var status string
	err := service.db.QueryRowContext(ctx,
		`SELECT status FROM tasks WHERE id = ?`, taskID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: task %s", domain.ErrNotFound, taskID)
	}
	if err != nil {
		return "", fmt.Errorf("load task %s: %w", taskID, err)
	}
	return task.Status(status), nil
}
