package task

import (
	"errors"
	"testing"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

// 转换表测试固化 docs/architecture.md 4.3 的语义。文档与代码不一致时以文档为准。
func TestCanTransitionMatchesDocumentedTable(t *testing.T) {
	allowed := []struct{ from, to Status }{
		{StatusPending, StatusClaimed},

		{StatusClaimed, StatusRunning},
		{StatusClaimed, StatusPending},
		{StatusClaimed, StatusFailed},

		{StatusRunning, StatusReview},
		{StatusRunning, StatusFailed},
		{StatusRunning, StatusWaitingApproval},
		{StatusRunning, StatusPending},

		{StatusWaitingApproval, StatusRunning},
		{StatusWaitingApproval, StatusFailed},
		{StatusWaitingApproval, StatusPending},

		{StatusReview, StatusCompleted},
		{StatusReview, StatusPending},
		{StatusReview, StatusFailed},
	}
	for _, item := range allowed {
		if !CanTransition(item.from, item.to) {
			t.Errorf("expected %s -> %s to be allowed", item.from, item.to)
		}
	}

	denied := []struct{ from, to Status }{
		{StatusPending, StatusRunning},         // 必须先 claim
		{StatusPending, StatusReview},          // 不能跳过执行
		{StatusPending, StatusCompleted},       // 不能跳过执行与验收
		{StatusClaimed, StatusReview},          // 没跑就 review
		{StatusClaimed, StatusWaitingApproval}, // 审批发生在 running
		{StatusRunning, StatusCompleted},       // 必须经过人工验收
		{StatusRunning, StatusClaimed},         // 不能回到 claimed
		{StatusReview, StatusRunning},          // 退回应走 pending
		{StatusCompleted, StatusRunning},       // 终态不可回退
		{StatusFailed, StatusPending},          // 终态不可回退
		{StatusCancelled, StatusPending},       // 终态不可回退
		{StatusCancelled, StatusCancelled},     // 重复取消
	}
	for _, item := range denied {
		if CanTransition(item.from, item.to) {
			t.Errorf("expected %s -> %s to be denied", item.from, item.to)
		}
	}
}

func TestCancelAllowedFromAnyNonTerminal(t *testing.T) {
	for _, from := range []Status{
		StatusPending, StatusClaimed, StatusRunning, StatusWaitingApproval, StatusReview,
	} {
		if !CanTransition(from, StatusCancelled) {
			t.Errorf("expected %s -> cancelled to be allowed", from)
		}
	}
	for _, from := range []Status{StatusCompleted, StatusFailed, StatusCancelled} {
		if CanTransition(from, StatusCancelled) {
			t.Errorf("expected %s -> cancelled to be denied", from)
		}
	}
}

func TestValidateTransitionReturnsDomainError(t *testing.T) {
	err := ValidateTransition(StatusPending, StatusRunning)
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition, got %v", err)
	}

	if err := ValidateTransition("bogus", StatusRunning); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition for unknown source, got %v", err)
	}
	if err := ValidateTransition(StatusPending, "bogus"); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition for unknown target, got %v", err)
	}
	if err := ValidateTransition(StatusPending, StatusClaimed); err != nil {
		t.Fatalf("expected valid transition to pass, got %v", err)
	}
}

// 这条是 task_executions 部分唯一索引的依据。
func TestOccupiesExecutionCoversThreeStates(t *testing.T) {
	occupying := []Status{StatusClaimed, StatusRunning, StatusWaitingApproval}
	for _, status := range occupying {
		if !status.OccupiesExecution() {
			t.Errorf("expected %s to occupy an execution", status)
		}
	}
	notOccupying := []Status{
		StatusPending, StatusReview, StatusCompleted, StatusFailed, StatusCancelled,
	}
	for _, status := range notOccupying {
		if status.OccupiesExecution() {
			t.Errorf("expected %s to not occupy an execution", status)
		}
	}
}

// 所有离开「占用执行权」状态的转换都必须结束 execution，
// 否则会违反「同一任务最多一个活跃轮次」。
func TestMustReleaseExecutionOnEveryExitPath(t *testing.T) {
	cases := []struct {
		from    Status
		to      Status
		release bool
	}{
		// 占用态之间仍是同一轮次，不释放。
		{StatusClaimed, StatusRunning, false},
		{StatusRunning, StatusWaitingApproval, false},
		{StatusWaitingApproval, StatusRunning, false},
		// 从占用态离开到非占用态，必须释放。
		{StatusClaimed, StatusPending, true},
		{StatusClaimed, StatusFailed, true},
		{StatusClaimed, StatusCancelled, true},
		{StatusRunning, StatusReview, true},
		{StatusRunning, StatusFailed, true},
		{StatusRunning, StatusPending, true},
		{StatusRunning, StatusCancelled, true},
		{StatusWaitingApproval, StatusFailed, true},
		{StatusWaitingApproval, StatusPending, true},
		{StatusWaitingApproval, StatusCancelled, true},
		// 来源非占用态没有活跃轮次，不释放。
		{StatusPending, StatusClaimed, false},
		{StatusReview, StatusCompleted, false},
	}
	if len(cases) != 15 {
		t.Fatalf("expected 15 truth-table cases, got %d", len(cases))
	}
	for _, item := range cases {
		if actual := MustReleaseExecution(item.from, item.to); actual != item.release {
			t.Errorf("%s -> %s: expected release=%v, got %v", item.from, item.to, item.release, actual)
		}
	}
}

func TestNextStatuses(t *testing.T) {
	cases := map[Status][]Status{
		StatusPending:         {StatusClaimed, StatusCancelled},
		StatusClaimed:         {StatusPending, StatusRunning, StatusFailed, StatusCancelled},
		StatusRunning:         {StatusPending, StatusReview, StatusFailed, StatusWaitingApproval, StatusCancelled},
		StatusWaitingApproval: {StatusPending, StatusRunning, StatusFailed, StatusCancelled},
		StatusReview:          {StatusPending, StatusCompleted, StatusFailed, StatusCancelled},
		StatusCompleted:       {},
		StatusFailed:          {},
		StatusCancelled:       {},
	}
	for from, expected := range cases {
		actual := NextStatuses(from)
		if len(actual) != len(expected) {
			t.Errorf("%s: expected %v, got %v", from, expected, actual)
			continue
		}
		set := make(map[Status]bool, len(actual))
		for _, item := range actual {
			set[item] = true
		}
		for _, want := range expected {
			if !set[want] {
				t.Errorf("%s: expected next statuses to include %s, got %v", from, want, actual)
			}
		}
	}
}

func TestIsValidAndTerminal(t *testing.T) {
	for _, status := range AllStatuses {
		if !status.IsValid() {
			t.Errorf("expected %s to be valid", status)
		}
	}
	if Status("nope").IsValid() {
		t.Error("expected unknown status to be invalid")
	}

	for _, status := range []Status{StatusCompleted, StatusFailed, StatusCancelled} {
		if !status.IsTerminal() {
			t.Errorf("expected %s to be terminal", status)
		}
	}
	for _, status := range []Status{
		StatusPending, StatusClaimed, StatusRunning, StatusWaitingApproval, StatusReview,
	} {
		if status.IsTerminal() {
			t.Errorf("expected %s to not be terminal", status)
		}
	}
}
