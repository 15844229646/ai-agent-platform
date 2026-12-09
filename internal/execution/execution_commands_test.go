package execution_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

func (env *testEnv) insertCommand(
	t *testing.T, taskID, executionID string,
	commandSeq int, command, outputExcerpt string, approvalID *string,
) {
	t.Helper()
	stamp := domain.FormatTime(time.Now().UTC())
	var approvalValue any
	if approvalID != nil {
		approvalValue = *approvalID
	}
	_, err := env.db.Exec(`
		INSERT INTO task_commands
			(id, task_id, execution_id, command_seq, tool, command,
			 working_directory, exit_code, output_excerpt,
			 started_at, finished_at, approval_id, decision, created_at)
		VALUES (?, ?, ?, ?, 'shell', ?, 'C:/Users/secret-user/project', 0, ?, ?, ?, ?, 'approved', ?)`,
		fmt.Sprintf("cmd-%s-%d", executionID, commandSeq),
		taskID, executionID, commandSeq, command, outputExcerpt,
		stamp, stamp, approvalValue, stamp)
	if err != nil {
		t.Fatalf("insert command seq=%d: %v", commandSeq, err)
	}
}

func (env *testEnv) insertApproval(
	t *testing.T, taskID, executionID, approvalID string,
) {
	t.Helper()
	stamp := domain.FormatTime(time.Now().UTC())
	expiresAt := domain.FormatTime(time.Now().UTC().Add(time.Hour))
	_, err := env.db.Exec(`
		INSERT INTO task_approvals
			(id, task_id, execution_id, action, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, 'shell: git push', ?, ?, ?)`,
		approvalID, taskID, executionID, expiresAt, stamp, stamp)
	if err != nil {
		t.Fatalf("insert approval %s: %v", approvalID, err)
	}
}

func TestListExecutionCommands(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "commands-task")

	env.insertCommand(t, taskID, executionID, 2, "go test ./...", "ok", nil)
	env.insertCommand(t, taskID, executionID, 1, "git status", "clean", nil)
	env.insertCommand(t, taskID, executionID, 3, "git diff", "diff --git", nil)

	result, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("ListExecutionCommands: %v", err)
	}
	if result.Total != 3 || len(result.Items) != 3 {
		t.Fatalf("total = %d, items = %d, want 3", result.Total, len(result.Items))
	}
	for index, item := range result.Items {
		if item.CommandSeq != index+1 {
			t.Errorf("item[%d].command_seq = %d", index, item.CommandSeq)
		}
		if item.ExecutionID != executionID {
			t.Errorf("item[%d].execution_id = %q", index, item.ExecutionID)
		}
		if item.Tool != "shell" || item.Decision != "approved" {
			t.Errorf("item[%d] tool/decision = %q/%q", index, item.Tool, item.Decision)
		}
		if item.ExitCode == nil || *item.ExitCode != 0 {
			t.Errorf("item[%d].exit_code = %v, want 0", index, item.ExitCode)
		}
		if item.ApprovalID != nil {
			t.Errorf("item[%d].approval_id = %v, want nil", index, *item.ApprovalID)
		}
		if item.CreatedAt.IsZero() {
			t.Errorf("item[%d] created_at is zero", index)
		}
	}

	// command_seq 允许不连续
	env2 := newTestEnv(t)
	taskID2, executionID2 := env2.newClaimedExecution(t, env2.projectID, "agent-1", "commands-gap")
	env2.insertCommand(t, taskID2, executionID2, 1, "first", "", nil)
	env2.insertCommand(t, taskID2, executionID2, 5, "fifth", "", nil)
	env2.insertCommand(t, taskID2, executionID2, 9, "ninth", "", nil)
	gapped, err := env2.service.ListExecutionCommands(
		ctx, env2.projectID, taskID2, executionID2, 0, 0)
	if err != nil {
		t.Fatalf("gapped list: %v", err)
	}
	expectedSequences := []int{1, 5, 9}
	if len(gapped.Items) != 3 {
		t.Fatalf("gapped items = %d", len(gapped.Items))
	}
	for index, sequence := range expectedSequences {
		if gapped.Items[index].CommandSeq != sequence {
			t.Errorf("gapped[%d] = %d, want %d", index, gapped.Items[index].CommandSeq, sequence)
		}
	}
}

func TestListExecutionCommandsEmptyAndPagination(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "commands-page")

	empty, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("empty list: %v", err)
	}
	if empty.Total != 0 || len(empty.Items) != 0 {
		t.Fatalf("empty = %+v", empty)
	}

	for seq := 1; seq <= 5; seq++ {
		env.insertCommand(t, taskID, executionID, seq,
			fmt.Sprintf("command-%d", seq), "", nil)
	}

	page, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, executionID, 2, 1)
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if len(page.Items) != 2 || page.Total != 5 {
		t.Fatalf("page = %+v", page)
	}
	if page.Items[0].CommandSeq != 2 || page.Items[1].CommandSeq != 3 {
		t.Errorf("page order: %d, %d", page.Items[0].CommandSeq, page.Items[1].CommandSeq)
	}

	defaulted, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("limit=0: %v", err)
	}
	if len(defaulted.Items) != 5 {
		t.Errorf("limit=0 returned %d", len(defaulted.Items))
	}

	negativeLimit, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, executionID, -1, 0)
	if err != nil {
		t.Fatalf("limit=-1: %v", err)
	}
	if len(negativeLimit.Items) != 5 {
		t.Errorf("limit=-1 returned %d", len(negativeLimit.Items))
	}

	oversized, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, executionID, 9999, 0)
	if err != nil {
		t.Fatalf("limit=9999: %v", err)
	}
	if len(oversized.Items) != 5 {
		t.Errorf("limit=9999 returned %d", len(oversized.Items))
	}

	negativeOffset, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, executionID, 10, -5)
	if err != nil {
		t.Fatalf("offset=-5: %v", err)
	}
	if len(negativeOffset.Items) != 5 {
		t.Errorf("offset=-5 returned %d", len(negativeOffset.Items))
	}

	pastEnd, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, executionID, 10, 99)
	if err != nil {
		t.Fatalf("offset past end: %v", err)
	}
	if len(pastEnd.Items) != 0 || pastEnd.Total != 5 {
		t.Errorf("offset past end = %+v", pastEnd)
	}
}

func TestListExecutionCommandsOwnershipIsolation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "commands-first")
	env.insertCommand(t, taskID, executionID, 1, "first-execution-cmd", "", nil)

	if err := env.service.CreateProject(ctx, "other-project", "other",
		"F:/other", "f:/other"); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	otherTaskID, otherExecutionID := env.newClaimedExecution(
		t, "other-project", "agent-2", "commands-other")
	env.insertCommand(t, otherTaskID, otherExecutionID, 1, "other-execution-cmd", "", nil)

	if _, err := env.service.ListExecutionCommands(
		ctx, "missing-project", taskID, executionID, 0, 0); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing project = %v", err)
	}
	if _, err := env.service.ListExecutionCommands(
		ctx, env.projectID, "missing-task", executionID, 0, 0); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("missing task = %v", err)
	}
	if _, err := env.service.ListExecutionCommands(
		ctx, env.projectID, otherTaskID, executionID, 0, 0); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("cross-project task = %v", err)
	}
	if _, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, "missing-execution", 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("missing execution = %v", err)
	}
	if _, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, otherExecutionID, 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("cross-task execution = %v", err)
	}
	if _, err := env.service.ListExecutionCommands(
		ctx, "other-project", otherTaskID, executionID, 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("cross-project execution = %v", err)
	}

	first, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("first list: %v", err)
	}
	for _, item := range first.Items {
		if item.Command == "other-execution-cmd" {
			t.Fatalf("leaked command from another execution: %+v", item)
		}
	}
}

func TestListExecutionCommandsRedaction(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "commands-redact")

	secretKey := "sk-abcdefghijklmnopqrstuvwxyz123456"
	bearerToken := "eyJhbGciOiJIUzI1NiJ9.payload.signature"
	env.insertCommand(t, taskID, executionID, 1,
		"curl -H 'Authorization: Bearer "+bearerToken+"'", "request sent", nil)
	env.insertCommand(t, taskID, executionID, 2,
		"echo done", "exported "+secretKey, nil)
	env.insertCommand(t, taskID, executionID, 3, "", "", nil)

	// 原始值快照
	original := make(map[int]struct{ command, output string })
	rows, err := env.db.Query(
		`SELECT command_seq, command, output_excerpt FROM task_commands WHERE execution_id = ?`,
		executionID)
	if err != nil {
		t.Fatalf("read original commands: %v", err)
	}
	for rows.Next() {
		var seq int
		var command, output string
		if err := rows.Scan(&seq, &command, &output); err != nil {
			rows.Close()
			t.Fatalf("scan original command: %v", err)
		}
		original[seq] = struct{ command, output string }{command, output}
	}
	rows.Close()

	result, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("ListExecutionCommands: %v", err)
	}
	if len(result.Items) != 3 {
		t.Fatalf("items = %d, want 3", len(result.Items))
	}

	first := result.Items[0]
	if !strings.Contains(first.Command, "Bearer ***") || strings.Contains(first.Command, bearerToken) {
		t.Errorf("command not redacted: %q", first.Command)
	}
	second := result.Items[1]
	if !strings.Contains(second.OutputExcerpt, "sk-***") || strings.Contains(second.OutputExcerpt, secretKey) {
		t.Errorf("output not redacted: %q", second.OutputExcerpt)
	}
	// 两个字段分别脱敏：第 2 条命令本身不含密钥，输出含密钥
	if strings.Contains(second.Command, "***") {
		t.Errorf("command was wrongly altered: %q", second.Command)
	}
	if result.Items[2].Command != "" || result.Items[2].OutputExcerpt != "" {
		t.Errorf("empty fields altered: %+v", result.Items[2])
	}

	// 数据库原文不变：重新读取并逐条比对
	stored := make(map[int]struct{ command, output string })
	storedRows, err := env.db.Query(
		`SELECT command_seq, command, output_excerpt FROM task_commands WHERE execution_id = ?`,
		executionID)
	if err != nil {
		t.Fatalf("re-read stored commands: %v", err)
	}
	for storedRows.Next() {
		var seq int
		var command, output string
		if err := storedRows.Scan(&seq, &command, &output); err != nil {
			storedRows.Close()
			t.Fatalf("scan stored command: %v", err)
		}
		stored[seq] = struct{ command, output string }{command, output}
	}
	storedRows.Close()
	for seq, originalEntry := range original {
		if stored[seq] != originalEntry {
			t.Errorf("stored command changed at seq %d: %+v -> %+v",
				seq, originalEntry, stored[seq])
		}
	}
}

func TestListExecutionCommandsApprovalID(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "commands-approval")

	existingApprovalID := "approval-existing"
	env.insertApproval(t, taskID, executionID, existingApprovalID)
	env.insertCommand(t, taskID, executionID, 1, "cmd-with-approval", "", &existingApprovalID)

	danglingApprovalID := "approval-missing"
	env.insertCommand(t, taskID, executionID, 2, "cmd-with-dangling", "", &danglingApprovalID)

	env.insertCommand(t, taskID, executionID, 3, "cmd-without-approval", "", nil)

	result, err := env.service.ListExecutionCommands(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("ListExecutionCommands: %v", err)
	}
	if result.Total != 3 {
		t.Fatalf("total = %d, want 3", result.Total)
	}
	if result.Items[0].ApprovalID == nil || *result.Items[0].ApprovalID != existingApprovalID {
		t.Errorf("existing approval = %v", result.Items[0].ApprovalID)
	}
	if result.Items[1].ApprovalID == nil || *result.Items[1].ApprovalID != danglingApprovalID {
		t.Errorf("dangling approval must be returned as-is: %v", result.Items[1].ApprovalID)
	}
	if result.Items[2].ApprovalID != nil {
		t.Errorf("null approval = %v, want nil", *result.Items[2].ApprovalID)
	}
}

func TestListExecutionCommandsConcurrent(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "commands-concurrent")
	env.insertCommand(t, taskID, executionID, 1, "one", "", nil)

	const goroutines = 8
	var waitGroup sync.WaitGroup
	queryErrors := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			_, queryErrors[slot] = env.service.ListExecutionCommands(
				ctx, env.projectID, taskID, executionID, 50, 0)
		}(index)
	}
	waitGroup.Wait()

	for index, err := range queryErrors {
		if err != nil {
			t.Fatalf("concurrent commands query %d: %v", index, err)
		}
	}
}
