package execution_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/task"
)

func (env *testEnv) auditCount(t *testing.T, action, targetID string) int {
	t.Helper()
	var total int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM audit_events WHERE action = ? AND target_id = ?`,
		action, targetID).Scan(&total); err != nil {
		t.Fatalf("count audit events: %v", err)
	}
	return total
}

func (env *testEnv) approvalCount(t *testing.T, executionID string) int {
	t.Helper()
	var total int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM task_approvals WHERE execution_id = ?`, executionID).Scan(&total); err != nil {
		t.Fatalf("count approvals: %v", err)
	}
	return total
}

// claimedExecution 创建并领取任务，返回领取结果（含明文 claim token）。
func (env *testEnv) claimedExecution(
	t *testing.T, title string,
) (*execution.ClaimResult, string) {
	t.Helper()
	created := env.createTaskForProject(t, env.projectID, title)
	claim, err := env.service.Claim(context.Background(), "agent-1", nil)
	if err != nil {
		t.Fatalf("claim %s: %v", title, err)
	}
	if claim.TaskID != created.TaskID {
		t.Fatalf("claimed %s, want %s", claim.TaskID, created.TaskID)
	}
	// P2: approvals require running; advance claimed -> running so create/decide wiring can flow.
	if err := env.service.MarkRunning(context.Background(), claim.TaskID, claim.ExecutionID,
		execution.HashClaimToken(claim.ClaimToken)); err != nil {
		t.Fatalf("mark running %s: %v", title, err)
	}
	return claim, created.TaskID
}

func (env *testEnv) mustCreateApproval(
	t *testing.T, taskID, executionID string, input execution.CreateApprovalInput,
) *execution.ApprovalRecord {
	t.Helper()
	record, _, err := env.service.CreateApproval(
		context.Background(), env.projectID, taskID, executionID, input)
	if err != nil {
		t.Fatalf("create approval: %v", err)
	}
	return record
}

func TestCreateApprovalAndIdempotency(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "approval-create")

	input := execution.CreateApprovalInput{
		Action:            "shell: git push origin main",
		Description:       "Agent 请求推送到远端",
		RiskLevel:         "high",
		Source:            "opencode_permission",
		ExternalRequestID: "perm_req_1",
		RequestedBy:       "worker:test",
		TimeoutSeconds:    60,
	}

	record, created, err := env.service.CreateApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, input)
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	if !created {
		t.Fatal("expected first create to insert a new approval")
	}
	if record.Status != "pending" || record.RiskLevel != "high" ||
		record.Source != "opencode_permission" || record.ExternalRequestID != "perm_req_1" {
		t.Errorf("unexpected approval: %+v", record)
	}
	if record.ExecutionID != claim.ExecutionID {
		t.Errorf("execution_id = %q", record.ExecutionID)
	}
	if !record.ExpiresAt.After(record.CreatedAt) {
		t.Errorf("expires_at must be after created_at: %+v", record)
	}
	if env.auditCount(t, "approval.created", record.ID) != 1 {
		t.Error("approval.created audit event missing")
	}

	// 相同 external_request_id + 相同内容：幂等复用
	reused, createdAgain, err := env.service.CreateApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, input)
	if err != nil {
		t.Fatalf("idempotent create: %v", err)
	}
	if createdAgain || reused.ID != record.ID {
		t.Errorf("idempotent create = created=%v id=%s, want existing %s",
			createdAgain, reused.ID, record.ID)
	}
	if env.approvalCount(t, claim.ExecutionID) != 1 {
		t.Errorf("approvals = %d, want 1", env.approvalCount(t, claim.ExecutionID))
	}
	if env.auditCount(t, "approval.created", record.ID) != 1 {
		t.Error("idempotent create must not write a second audit event")
	}

	// 相同 external ID + 不同内容：冲突
	conflictInput := input
	conflictInput.Action = "shell: rm -rf /"
	if _, _, err := env.service.CreateApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, conflictInput); !errors.Is(err, execution.ErrApprovalConflict) {
		t.Fatalf("conflicting external request = %v, want ErrApprovalConflict", err)
	}

	// 不同 Execution 使用相同 external ID：允许，且互不影响
	if err := env.service.ReleaseExecution(
		ctx, taskID, claim.ExecutionID,
		execution.HashClaimToken(claim.ClaimToken), "worker_shutdown"); err != nil {
		t.Fatalf("release execution: %v", err)
	}
	secondClaim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	secondRecord, secondCreated, err := env.service.CreateApproval(
		ctx, env.projectID, taskID, secondClaim.ExecutionID, input)
	if err != nil {
		t.Fatalf("create on second execution: %v", err)
	}
	if !secondCreated || secondRecord.ID == record.ID {
		t.Errorf("same external id across executions must create a new approval")
	}
}

func TestCreateApprovalConcurrentIdempotency(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	claim, taskID := env.claimedExecution(t, "approval-concurrent-create")

	input := execution.CreateApprovalInput{
		Action:            "shell: deploy",
		ExternalRequestID: "perm_req_concurrent",
	}

	const goroutines = 8
	var waitGroup sync.WaitGroup
	createdFlags := make([]bool, goroutines)
	ids := make([]string, goroutines)
	createErrors := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			record, created, err := env.service.CreateApproval(
				ctx, env.projectID, taskID, claim.ExecutionID, input)
			createdFlags[slot] = created
			if record != nil {
				ids[slot] = record.ID
			}
			createErrors[slot] = err
		}(index)
	}
	waitGroup.Wait()

	createdCount := 0
	for index, err := range createErrors {
		if err != nil {
			t.Fatalf("concurrent create %d: %v", index, err)
		}
		if createdFlags[index] {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("created count = %d, want 1", createdCount)
	}
	for index := 1; index < goroutines; index++ {
		if ids[index] != ids[0] {
			t.Fatalf("different ids for the same external request: %q vs %q",
				ids[0], ids[index])
		}
	}
	if env.approvalCount(t, claim.ExecutionID) != 1 {
		t.Fatalf("approvals = %d, want 1", env.approvalCount(t, claim.ExecutionID))
	}
}

func TestCreateApprovalRejectsInvalidStateAndInput(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "approval-invalid")

	// 执行已结束
	if err := env.service.ReleaseExecution(
		ctx, taskID, claim.ExecutionID,
		execution.HashClaimToken(claim.ClaimToken), "worker_shutdown"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, _, err := env.service.CreateApproval(
		ctx, env.projectID, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: ls"}); !errors.Is(err, execution.ErrApprovalExecutionInactive) {
		t.Fatalf("create on ended execution = %v, want ErrApprovalExecutionInactive", err)
	}

	// 项目 paused / archived
	for _, status := range []string{"paused", "archived"} {
		env2 := newTestEnv(t)
		claim2, taskID2 := env2.claimedExecution(t, "approval-project-"+status)
		if _, err := env2.db.Exec(
			`UPDATE projects SET status = ? WHERE id = ?`, status, env2.projectID); err != nil {
			t.Fatalf("set project status: %v", err)
		}
		if _, _, err := env2.service.CreateApproval(
			ctx, env2.projectID, taskID2, claim2.ExecutionID,
			execution.CreateApprovalInput{Action: "shell: ls"}); !errors.Is(err, execution.ErrProjectNotActive) {
			t.Fatalf("create on %s project = %v, want ErrProjectNotActive", status, err)
		}
	}

	// 参数错误
	env3 := newTestEnv(t)
	claim3, taskID3 := env3.claimedExecution(t, "approval-invalid-input")
	cases := []execution.CreateApprovalInput{
		{Action: ""},
		{Action: "   "},
		{Action: "shell: ls", RiskLevel: "critical"},
		{Action: "shell: ls", Source: "unknown"},
		{Action: "shell: ls", TimeoutSeconds: -1},
		{Action: "shell: ls", TimeoutSeconds: 9999},
	}
	for _, input := range cases {
		if _, _, err := env3.service.CreateApproval(
			ctx, env3.projectID, taskID3, claim3.ExecutionID, input); !errors.Is(err, execution.ErrInvalidApprovalInput) {
			t.Errorf("input %+v = %v, want ErrInvalidApprovalInput", input, err)
		}
	}
	if env3.approvalCount(t, claim3.ExecutionID) != 0 {
		t.Errorf("invalid inputs created approvals")
	}
}

func TestDecideApproval(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "approval-decide")

	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: git push"})

	decided, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
		"approved", "user:alice", "允许本次推送")
	if err != nil {
		t.Fatalf("DecideApproval: %v", err)
	}
	if decided.Status != "approved" || decided.DecidedBy != "user:alice" ||
		decided.DecisionNote != "允许本次推送" || decided.DecidedAt == nil {
		t.Errorf("unexpected approved record: %+v", decided)
	}
	if env.auditCount(t, "approval.approved", approval.ID) != 1 {
		t.Error("approval.approved audit event missing")
	}

	// 终态不可再次决策
	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
		"rejected", "user:bob", "改主意"); !errors.Is(err, execution.ErrApprovalAlreadyDecided) {
		t.Fatalf("decide approved approval again = %v, want ErrApprovalAlreadyDecided", err)
	}
	if env.auditCount(t, "approval.approved", approval.ID) != 1 {
		t.Error("repeat decision must not write another audit event")
	}

	// rejected 路径
	second := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: rm -rf build"})
	rejected, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, second.ID,
		"rejected", "user:alice", "")
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if rejected.Status != "rejected" {
		t.Errorf("status = %q", rejected.Status)
	}
	if env.auditCount(t, "approval.rejected", second.ID) != 1 {
		t.Error("approval.rejected audit event missing")
	}

	// 非法 decision 值
	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, second.ID,
		"maybe", "", ""); !errors.Is(err, execution.ErrInvalidApprovalInput) {
		t.Fatalf("invalid decision = %v", err)
	}
}

func TestDecideApprovalRedactsNote(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "approval-redact")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: deploy"})

	secret := "sk-abcdefghijklmnopqrstuvwxyz123456"
	decided, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
		"approved", "user:local", "note "+secret)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if strings.Contains(decided.DecisionNote, secret) {
		t.Errorf("response note leaked secret: %q", decided.DecisionNote)
	}

	var stored string
	if err := env.db.QueryRow(
		`SELECT decision_note FROM task_approvals WHERE id = ?`, approval.ID).Scan(&stored); err != nil {
		t.Fatalf("read stored note: %v", err)
	}
	if !strings.Contains(stored, secret) {
		t.Errorf("stored note should keep original text, got %q", stored)
	}
}

func TestDecideApprovalConcurrentOnlyOneWins(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	claim, taskID := env.claimedExecution(t, "approval-race")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: git push"})

	var waitGroup sync.WaitGroup
	decisions := []string{"approved", "rejected"}
	decisionErrors := make([]error, len(decisions))
	for index, decision := range decisions {
		waitGroup.Add(1)
		go func(slot int, value string) {
			defer waitGroup.Done()
			_, decisionErrors[slot] = env.service.DecideApproval(
				ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
				value, "user:racer", "")
		}(index, decision)
	}
	waitGroup.Wait()

	successCount := 0
	conflictCount := 0
	for index, err := range decisionErrors {
		switch {
		case err == nil:
			successCount++
		case errors.Is(err, execution.ErrApprovalAlreadyDecided):
			conflictCount++
		default:
			t.Fatalf("decision %d error = %v", index, err)
		}
	}
	if successCount != 1 || conflictCount != 1 {
		t.Fatalf("success/conflict = %d/%d, want 1/1", successCount, conflictCount)
	}

	reloaded, err := env.service.GetApproval(ctx, env.projectID, taskID, claim.ExecutionID, approval.ID)
	if err != nil {
		t.Fatalf("reload approval: %v", err)
	}
	if reloaded.Status != "approved" && reloaded.Status != "rejected" {
		t.Errorf("final status = %q", reloaded.Status)
	}
	decisionAudits := env.auditCount(t, "approval.approved", approval.ID) +
		env.auditCount(t, "approval.rejected", approval.ID)
	if decisionAudits != 1 {
		t.Errorf("decision audit events = %d, want 1", decisionAudits)
	}
}

func TestApprovalExpiry(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "approval-expire")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: sleep", TimeoutSeconds: 60})

	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(
		`UPDATE task_approvals SET expires_at = ? WHERE id = ?`, past, approval.ID); err != nil {
		t.Fatalf("set expiry: %v", err)
	}

	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
		"approved", "user:local", ""); !errors.Is(err, execution.ErrApprovalExpired) {
		t.Fatalf("decide expired approval = %v, want ErrApprovalExpired", err)
	}

	var status string
	if err := env.db.QueryRow(
		`SELECT status FROM task_approvals WHERE id = ?`, approval.ID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "expired" {
		t.Errorf("status = %q, want expired", status)
	}
	if env.auditCount(t, "approval.expired", approval.ID) != 1 {
		t.Error("approval.expired audit event missing")
	}

	// 长轮询遇到已过期审批：标记 expired 并返回终态
	second := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: another", TimeoutSeconds: 60})
	if _, err := env.db.Exec(
		`UPDATE task_approvals SET expires_at = ? WHERE id = ?`, past, second.ID); err != nil {
		t.Fatalf("set second expiry: %v", err)
	}
	waited, err := env.service.WaitApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, second.ID, 2)
	if err != nil {
		t.Fatalf("wait expired: %v", err)
	}
	if waited.Status != "expired" {
		t.Errorf("wait status = %q, want expired", waited.Status)
	}
}

func TestExecutionEndCancelsPendingApprovals(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "approval-end")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: git push"})

	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	// P2: approval moved task to waiting_approval; Release is the allowed end path from there.
	if err := env.service.ReleaseExecution(
		ctx, taskID, claim.ExecutionID, tokenHash, "worker_shutdown"); err != nil {
		t.Fatalf("release execution: %v", err)
	}

	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
		"approved", "user:local", ""); !errors.Is(err, execution.ErrApprovalAlreadyDecided) {
		t.Fatalf("decide after execution end = %v, want ErrApprovalAlreadyDecided", err)
	}

	var status string
	if err := env.db.QueryRow(
		`SELECT status FROM task_approvals WHERE id = ?`, approval.ID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "cancelled" {
		t.Errorf("status = %q, want cancelled", status)
	}
	if env.auditCount(t, "approval.cancelled", approval.ID) != 1 {
		t.Error("approval.cancelled audit event missing")
	}
}

func TestLeaseExpiryCancelsPendingApprovals(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "approval-lease")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: git push"})

	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(
		`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`,
		past, claim.ExecutionID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if _, err := env.service.ReclaimExpiredExecution(ctx, claim.ExecutionID); err != nil {
		t.Fatalf("reclaim expired execution: %v", err)
	}

	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
		"approved", "user:local", ""); err == nil {
		t.Fatal("expected decision on reclaimed execution to fail")
	}
	var status string
	if err := env.db.QueryRow(
		`SELECT status FROM task_approvals WHERE id = ?`, approval.ID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "cancelled" {
		t.Errorf("status = %q, want cancelled", status)
	}
}

func TestAuditFailureRollsBackDecision(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "approval-audit-fail")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: git push"})

	if _, err := env.db.Exec(`DROP TABLE audit_events`); err != nil {
		t.Fatalf("drop audit table: %v", err)
	}

	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
		"approved", "user:local", ""); err == nil {
		t.Fatal("decision must fail when audit insert fails")
	}

	var status string
	if err := env.db.QueryRow(
		`SELECT status FROM task_approvals WHERE id = ?`, approval.ID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "pending" {
		t.Errorf("status = %q, want pending（审计失败必须回滚）", status)
	}
}

func TestListAndGetApprovals(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "approval-list")

	baseTime := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)
	// P2 single-pending guard: decide each before creating next so list holds three rows.
	first := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "first"})
	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, first.ID,
		"approved", "user:local", ""); err != nil {
		t.Fatalf("decide first: %v", err)
	}
	second := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "second"})
	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, second.ID,
		"approved", "user:local", ""); err != nil {
		t.Fatalf("decide second: %v", err)
	}
	third := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "third"})

	// 显式拉开 created_at，验证排序
	for approvalID, stamp := range map[string]time.Time{
		first.ID:  baseTime,
		second.ID: baseTime.Add(2 * time.Hour),
		third.ID:  baseTime.Add(time.Hour),
	} {
		if _, err := env.db.Exec(
			`UPDATE task_approvals SET created_at = ? WHERE id = ?`,
			domain.FormatTime(stamp), approvalID); err != nil {
			t.Fatalf("set created_at: %v", err)
		}
	}

	list, err := env.service.ListApprovals(
		ctx, env.projectID, taskID, claim.ExecutionID, "", 50, 0)
	if err != nil {
		t.Fatalf("ListApprovals: %v", err)
	}
	if list.Total != 3 || len(list.Items) != 3 {
		t.Fatalf("list = %+v", list)
	}
	if list.Items[0].ID != second.ID || list.Items[1].ID != third.ID ||
		list.Items[2].ID != first.ID {
		t.Errorf("order = %q, %q, %q",
			list.Items[0].ID, list.Items[1].ID, list.Items[2].ID)
	}

	page, err := env.service.ListApprovals(
		ctx, env.projectID, taskID, claim.ExecutionID, "", 2, 1)
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if len(page.Items) != 2 || page.Total != 3 {
		t.Errorf("page = %+v", page)
	}

	// 状态过滤
	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, third.ID,
		"approved", "user:local", ""); err != nil {
		t.Fatalf("decide third: %v", err)
	}
	approvedList, err := env.service.ListApprovals(
		ctx, env.projectID, taskID, claim.ExecutionID, "approved", 50, 0)
	if err != nil {
		t.Fatalf("approved list: %v", err)
	}
	if approvedList.Total != 3 {
		t.Errorf("approved list total = %d, want 3 (first/second approved to satisfy single-pending guard)", approvedList.Total)
	}
	if _, err := env.service.ListApprovals(
		ctx, env.projectID, taskID, claim.ExecutionID, "deleted", 50, 0); !errors.Is(err, execution.ErrInvalidApprovalInput) {
		t.Fatalf("invalid status = %v", err)
	}

	// 详情与 Scope 隔离
	detail, err := env.service.GetApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, first.ID)
	if err != nil {
		t.Fatalf("GetApproval: %v", err)
	}
	if detail.ID != first.ID {
		t.Errorf("detail = %+v", detail)
	}

	if _, err := env.service.GetApproval(
		ctx, "missing-project", taskID, claim.ExecutionID, first.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing project = %v", err)
	}
	if _, err := env.service.GetApproval(
		ctx, env.projectID, "missing-task", claim.ExecutionID, first.ID); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("missing task = %v", err)
	}
	if _, err := env.service.GetApproval(
		ctx, env.projectID, taskID, "missing-execution", first.ID); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("missing execution = %v", err)
	}

	// 另一个 execution 的审批不能通过本 execution 读取。
	// U2: first/second 是 approved，reply once 只证明送达自报、不是工具结果确认，
	// release 在本轮次有 approved 时必然 Fail-Closed 落 failed，任务不能再被重新领取。
	// 故跨轮次隔离改用同任务新行：直接向库插入另一 execution 的已有轮次不可行（需真实 claim），
	// 改建第二个任务走完整 claim 流程验证隔离，不复用已终态任务。
	if err := env.service.ReleaseExecution(
		ctx, taskID, claim.ExecutionID,
		execution.HashClaimToken(claim.ClaimToken), "worker_shutdown"); err != nil {
		t.Fatalf("release execution: %v", err)
	}
	if got := env.taskStatus(t, taskID); got != task.StatusFailed {
		t.Fatalf("task after release with approved = %s, want failed (U2 fail-closed)", got)
	}
	firstClaim := claim
	firstTaskID := taskID
	secondClaim, secondTaskID := env.claimedExecution(t, "approval-list-other")
	otherExecutionApproval := env.mustCreateApproval(t, secondTaskID, secondClaim.ExecutionID,
		execution.CreateApprovalInput{Action: "other execution"})

	// execution 与 task 不匹配时 Scope 在审批查找前拒绝，错误为 ErrExecutionNotFound；
	// 同 task 同 execution 查不到该审批才是 ErrApprovalNotFound。两层都不泄漏跨轮次数据。
	if _, err := env.service.GetApproval(
		ctx, env.projectID, secondTaskID, firstClaim.ExecutionID, otherExecutionApproval.ID); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("cross-task execution approval = %v, want ErrExecutionNotFound", err)
	}
	if _, err := env.service.GetApproval(
		ctx, env.projectID, secondTaskID, secondClaim.ExecutionID, otherExecutionApproval.ID); err != nil {
		t.Fatalf("own approval must be readable: %v", err)
	}
	_ = firstTaskID
	secondList, err := env.service.ListApprovals(
		ctx, env.projectID, secondTaskID, secondClaim.ExecutionID, "", 50, 0)
	if err != nil {
		t.Fatalf("list second execution: %v", err)
	}
	if secondList.Total != 1 || secondList.Items[0].ID != otherExecutionApproval.ID {
		t.Errorf("second execution approvals = %+v", secondList)
	}
}

func TestReleaseExecutionCancelsPendingApprovals(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "approval-release")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: git push"})

	if err := env.service.ReleaseExecution(
		ctx, taskID, claim.ExecutionID,
		execution.HashClaimToken(claim.ClaimToken), "worker_shutdown"); err != nil {
		t.Fatalf("release: %v", err)
	}

	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
		"approved", "user:local", ""); err == nil {
		t.Fatal("decision after release must fail")
	}
	var status string
	if err := env.db.QueryRow(
		`SELECT status FROM task_approvals WHERE id = ?`, approval.ID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "cancelled" {
		t.Errorf("status = %q, want cancelled", status)
	}
	if env.auditCount(t, "approval.cancelled", approval.ID) != 1 {
		t.Error("approval.cancelled audit event missing on release")
	}
}

func TestForceCancelCancelsPendingApprovals(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	claim, taskID := env.claimedExecution(t, "approval-force-cancel")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: git push"})

	if _, err := env.service.LockTaskForCancel(ctx, taskID, "user cancelled"); err != nil {
		t.Fatalf("lock task for cancel: %v", err)
	}
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested_at = ? WHERE id = ?`, past, taskID); err != nil {
		t.Fatalf("backdate cancel request: %v", err)
	}
	forced, err := env.service.ForceCancelExpired(ctx, taskID, 1)
	if err != nil {
		t.Fatalf("force cancel: %v", err)
	}
	if !forced {
		t.Fatal("expected force cancel to take effect")
	}

	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
		"approved", "user:local", ""); err == nil {
		t.Fatal("decision after force cancel must fail")
	}
	var status string
	if err := env.db.QueryRow(
		`SELECT status FROM task_approvals WHERE id = ?`, approval.ID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "cancelled" {
		t.Errorf("status = %q, want cancelled", status)
	}
	if env.auditCount(t, "approval.cancelled", approval.ID) != 1 {
		t.Error("approval.cancelled audit event missing on force cancel")
	}
}

func TestWaitApproval(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	claim, taskID := env.claimedExecution(t, "approval-wait")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: git push"})

	type waitResult struct {
		record *execution.ApprovalRecord
		err    error
	}
	resultChannel := make(chan waitResult, 1)
	go func() {
		record, err := env.service.WaitApproval(
			ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, 5)
		resultChannel <- waitResult{record: record, err: err}
	}()

	time.Sleep(150 * time.Millisecond)
	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
		"approved", "user:local", "ok"); err != nil {
		t.Fatalf("decide while waiting: %v", err)
	}

	result := <-resultChannel
	if result.err != nil {
		t.Fatalf("wait: %v", result.err)
	}
	if result.record.Status != "approved" {
		t.Errorf("wait status = %q, want approved", result.record.Status)
	}

	// 已经决策：立即返回终态
	immediate, err := env.service.WaitApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, 5)
	if err != nil {
		t.Fatalf("wait decided: %v", err)
	}
	if immediate.Status != "approved" {
		t.Errorf("immediate status = %q", immediate.Status)
	}

	// 超时：返回 pending，不伪造结果
	pending := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: sleep"})
	start := time.Now()
	timedOut, err := env.service.WaitApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, pending.ID, 1)
	if err != nil {
		t.Fatalf("wait timeout: %v", err)
	}
	if timedOut.Status != "pending" {
		t.Errorf("timeout status = %q, want pending", timedOut.Status)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("timeout took %v, want about 1s", elapsed)
	}

	// 客户端断开：返回 context.Canceled
	cancelContext, stopWait := context.WithCancel(context.Background())
	waitErrorChannel := make(chan error, 1)
	go func() {
		_, err := env.service.WaitApproval(
			cancelContext, env.projectID, taskID, claim.ExecutionID, pending.ID, 10)
		waitErrorChannel <- err
	}()
	time.Sleep(100 * time.Millisecond)
	stopWait()
	if err := <-waitErrorChannel; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait = %v, want context.Canceled", err)
	}
}

func TestWaitApprovalConcurrentWaiters(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	claim, taskID := env.claimedExecution(t, "approval-waiters")
	approval := env.mustCreateApproval(t, taskID, claim.ExecutionID,
		execution.CreateApprovalInput{Action: "shell: git push"})

	const waiters = 3
	results := make(chan *execution.ApprovalRecord, waiters)
	waitErrors := make(chan error, waiters)
	for index := 0; index < waiters; index++ {
		go func() {
			record, err := env.service.WaitApproval(
				ctx, env.projectID, taskID, claim.ExecutionID, approval.ID, 5)
			results <- record
			waitErrors <- err
		}()
	}

	time.Sleep(150 * time.Millisecond)
	if _, err := env.service.DecideApproval(
		ctx, env.projectID, taskID, claim.ExecutionID, approval.ID,
		"rejected", "user:local", ""); err != nil {
		t.Fatalf("decide: %v", err)
	}

	for index := 0; index < waiters; index++ {
		record := <-results
		err := <-waitErrors
		if err != nil {
			t.Fatalf("waiter %d error: %v", index, err)
		}
		if record.Status != "rejected" {
			t.Errorf("waiter %d status = %q", index, record.Status)
		}
	}
}
