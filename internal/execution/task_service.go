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

// CreateTaskInput 是创建任务的输入。
type CreateTaskInput struct {
	ProjectID    string
	Title        string
	Description  string
	Priority     int
	Model        string
	MaxAttempts  int
	ApprovalMode string
}

// CreateTaskResult 是创建结果。
type CreateTaskResult struct {
	TaskID    string
	Status    task.Status
	CreatedAt string
}

// 输入校验上限（与 docs/api-design.md 3.1 一致）。
const (
	maxTitleLength       = 200
	maxDescriptionLength = 32000
)

// CreateTask 创建一个处于 pending 状态的任务。
//
// 校验顺序（先失败先返回）：
//  1. 标题与描述长度
//  2. 项目存在且状态为 active
//  3. 优先级、最大尝试次数范围
//  4. approval_mode 取值
//
// 注意：创建时不写 attempt_count（默认为 0），也不创建 execution。
// 「第几次尝试」只在领取时递增，见 Claim。
func (service *Service) CreateTask(ctx context.Context, input CreateTaskInput) (*CreateTaskResult, error) {
	title := strings.TrimSpace(input.Title)
	if title == "" {
		return nil, fmt.Errorf("%w: title must not be empty", domain.ErrInvalidTransition)
	}
	if len([]rune(title)) > maxTitleLength {
		return nil, fmt.Errorf("%w: title exceeds %d characters", domain.ErrInvalidTransition, maxTitleLength)
	}
	description := input.Description
	if strings.TrimSpace(description) == "" {
		return nil, fmt.Errorf("%w: description must not be empty", domain.ErrInvalidTransition)
	}
	if len([]rune(description)) > maxDescriptionLength {
		return nil, fmt.Errorf("%w: description exceeds %d characters",
			domain.ErrInvalidTransition, maxDescriptionLength)
	}
	if input.ProjectID == "" {
		return nil, fmt.Errorf("%w: project_id is required", domain.ErrInvalidTransition)
	}

	priority := input.Priority
	if priority == 0 {
		priority = 50
	}
	if priority < 0 || priority > 100 {
		return nil, fmt.Errorf("%w: priority must be between 0 and 100", domain.ErrInvalidTransition)
	}

	maxAttempts := input.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = 3
	}
	if maxAttempts < 1 || maxAttempts > 10 {
		return nil, fmt.Errorf("%w: max_attempts must be between 1 and 10", domain.ErrInvalidTransition)
	}

	approvalMode := input.ApprovalMode
	if approvalMode == "" {
		approvalMode = "pre_authorize"
	}
	if approvalMode != "pre_authorize" && approvalMode != "interactive" {
		return nil, fmt.Errorf("%w: approval_mode must be pre_authorize or interactive",
			domain.ErrInvalidTransition)
	}

	// 项目必须存在且可用。用只读查询（无需事务）。
	var projectStatus string
	err := service.db.QueryRowContext(ctx,
		`SELECT status FROM projects WHERE id = ?`, input.ProjectID).Scan(&projectStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: project %s", domain.ErrNotFound, input.ProjectID)
	}
	if err != nil {
		return nil, fmt.Errorf("load project %s: %w", input.ProjectID, err)
	}
	if projectStatus != "active" {
		return nil, fmt.Errorf("%w: project %s is %s, cannot accept new tasks",
			domain.ErrInvalidTransition, input.ProjectID, projectStatus)
	}

	now := service.now().UTC()
	nowText := domain.FormatTime(now)
	taskID := domain.NewID()

	tx, err := database.WriteTx(ctx, service.db)
	if err != nil {
		return nil, fmt.Errorf("begin create-task transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tasks
			(id, project_id, title, description, priority, status,
			 approval_mode, model, attempt_count, max_attempts,
			 created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'pending', ?, ?, 0, ?, ?, ?)`,
		taskID, input.ProjectID, title, description, priority,
		approvalMode, input.Model, maxAttempts, nowText, nowText); err != nil {
		return nil, fmt.Errorf("insert task: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create-task: %w", err)
	}

	// 事件在 Commit 之后
	service.publisher.Publish("task.created", map[string]any{
		"task_id":    taskID,
		"project_id": input.ProjectID,
		"status":     string(task.StatusPending),
	})

	return &CreateTaskResult{
		TaskID:    taskID,
		Status:    task.StatusPending,
		CreatedAt: nowText,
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
