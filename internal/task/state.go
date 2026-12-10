// Package task 实现任务状态机。
//
// 本包只负责「状态是否允许这样流转」，不碰数据库、不碰租约。
// 状态转换的唯一权威是 docs/architecture.md 4.3 的转换表。
package task

import (
	"fmt"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

// Status 是任务状态。
type Status string

const (
	StatusPending         Status = "pending"
	StatusClaimed         Status = "claimed"
	StatusRunning         Status = "running"
	StatusWaitingApproval Status = "waiting_approval"
	StatusReview          Status = "review"
	StatusCompleted       Status = "completed"
	StatusFailed          Status = "failed"
	StatusCancelled       Status = "cancelled"
)

// AllStatuses 按文档顺序列出全部状态。
var AllStatuses = []Status{
	StatusPending, StatusClaimed, StatusRunning, StatusWaitingApproval,
	StatusReview, StatusCompleted, StatusFailed, StatusCancelled,
}

// IsValid 判断是否为已定义的状态值。
func (status Status) IsValid() bool {
	for _, candidate := range AllStatuses {
		if candidate == status {
			return true
		}
	}
	return false
}

// IsTerminal 判断是否为终态。终态不可再流转。
func (status Status) IsTerminal() bool {
	return status == StatusCompleted || status == StatusFailed || status == StatusCancelled
}

// OccupiesExecution 判断该任务状态是否「占用执行权」。
//
// 这三种状态下必须存在一个 active 的 execution：
//   - claimed：已领取未开工
//   - running：正在执行
//   - waiting_approval：执行中等待危险操作审批（execution 仍是 active）
//
// 这是 task_executions 部分唯一索引的依据，见 docs/architecture.md 4.4。
func (status Status) OccupiesExecution() bool {
	return status == StatusClaimed || status == StatusRunning || status == StatusWaitingApproval
}

func (status Status) String() string { return string(status) }

// transition 描述一次允许的状态流转。
type transition struct {
	from    Status
	to      Status
	trigger string
}

// allowedTransitions 是状态转换表的代码化版本，必须与 docs/architecture.md 4.3 一致。
var allowedTransitions = []transition{
	{StatusPending, StatusClaimed, "worker_claim"},

	{StatusClaimed, StatusRunning, "worker_start"},
	{StatusClaimed, StatusPending, "released"},
	{StatusClaimed, StatusFailed, "lease_expired_max_attempts"},

	{StatusRunning, StatusReview, "worker_finish"},
	{StatusRunning, StatusFailed, "worker_error"},
	{StatusRunning, StatusWaitingApproval, "needs_approval"},
	{StatusRunning, StatusPending, "released"},

	{StatusWaitingApproval, StatusRunning, "approval_granted"},
	{StatusWaitingApproval, StatusFailed, "approval_rejected"},
	{StatusWaitingApproval, StatusPending, "released"},

	{StatusReview, StatusCompleted, "user_approve"},
	{StatusReview, StatusPending, "user_reject"},
	{StatusReview, StatusFailed, "user_reject_max_attempts"},
}

// CanTransition 判断 from -> to 是否允许。
//
// 取消是特例：任意非终态都可以被取消，单独处理而不列进表里。
func CanTransition(from, to Status) bool {
	if !from.IsValid() || !to.IsValid() {
		return false
	}
	if from.IsTerminal() {
		return false
	}
	if to == StatusCancelled {
		return from != StatusCancelled
	}
	for _, item := range allowedTransitions {
		if item.from == from && item.to == to {
			return true
		}
	}
	return false
}

// ValidateTransition 在 CanTransition 基础上返回可读错误。
func ValidateTransition(from, to Status) error {
	if !from.IsValid() {
		return fmt.Errorf("%w: unknown source status %q", domain.ErrInvalidTransition, from)
	}
	if !to.IsValid() {
		return fmt.Errorf("%w: unknown target status %q", domain.ErrInvalidTransition, to)
	}
	if !CanTransition(from, to) {
		return fmt.Errorf("%w: %s -> %s", domain.ErrInvalidTransition, from, to)
	}
	return nil
}

// NextStatuses 返回当前状态可流转到的目标状态。
func NextStatuses(from Status) []Status {
	next := make([]Status, 0, 4)
	for _, candidate := range AllStatuses {
		if CanTransition(from, candidate) {
			next = append(next, candidate)
		}
	}
	return next
}

// MustReleaseExecution 判断从 from 转到 to 时是否必须结束当前 execution。
//
// 只有「离开占用执行权」时才必须结束 execution：
// claimed、running、waiting_approval 之间仍是同一轮次，不释放；
// 从上述三态转到任何非占用态（pending、review 或终态）必须释放，
// 否则会违反「同一任务最多一个活跃轮次」的不变式。
// 来源非占用态本身没有活跃轮次，转到任何状态都不释放。
func MustReleaseExecution(from, to Status) bool {
	return from.OccupiesExecution() && !to.OccupiesExecution()
}
