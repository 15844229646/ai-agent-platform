package execution_test

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

// claimedForReport 创建一个任务并领取，返回 Claim 结果。
func claimedForReport(t *testing.T, env *testEnv, taskID string) *execution.ClaimResult {
	t.Helper()
	env.createTask(t, taskID, 50, "")
	return claimForWorker(t, env, "agent-1")
}

func TestAppendWorkerLogs(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-logs")
	ctx := context.Background()

	result, err := env.service.AppendWorkerLogs(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		[]execution.WorkerLogEntry{
			{ClientEventID: "log-1", Level: "info", Content: "开始分析项目结构"},
			{ClientEventID: "log-2", Level: "error", Content: "测试失败"},
		})
	if err != nil {
		t.Fatalf("append logs: %v", err)
	}
	if result.Accepted != 2 || result.Ignored != 0 || result.FirstSeq != 1 || result.LastSeq != 2 {
		t.Fatalf("append result = %+v", result)
	}

	rows, err := env.db.Query(`
		SELECT task_id, seq, level, source, content
		  FROM task_logs WHERE execution_id = ? ORDER BY seq`, claim.ExecutionID)
	if err != nil {
		t.Fatalf("query logs: %v", err)
	}
	defer rows.Close()

	count := 0
	for rows.Next() {
		var taskID, level, source, content string
		var seq int
		if err := rows.Scan(&taskID, &seq, &level, &source, &content); err != nil {
			t.Fatalf("scan log: %v", err)
		}
		count++
		if taskID != claim.TaskID {
			t.Errorf("log task_id = %q, want %q", taskID, claim.TaskID)
		}
		if source != "worker" {
			t.Errorf("source = %q, want worker", source)
		}
		if seq != count {
			t.Errorf("seq = %d, want %d", seq, count)
		}
	}
	if count != 2 {
		t.Errorf("log count = %d, want 2", count)
	}
}

func TestAppendWorkerLogsRedactsContent(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-redact")
	ctx := context.Background()

	secret := "ct_abcdefghijklmnop sk-abcdefghijklmnop agent_abcdefghijklmnop"
	if _, err := env.service.AppendWorkerLogs(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		[]execution.WorkerLogEntry{
			{ClientEventID: "secret-1", Level: "info", Content: secret},
		}); err != nil {
		t.Fatalf("append redacted log: %v", err)
	}

	var content string
	if err := env.db.QueryRow(
		`SELECT content FROM task_logs WHERE execution_id = ?`, claim.ExecutionID).
		Scan(&content); err != nil {
		t.Fatalf("read log content: %v", err)
	}
	for _, raw := range []string{
		"ct_abcdefghijklmnop", "sk-abcdefghijklmnop", "agent_abcdefghijklmnop",
	} {
		if strings.Contains(content, raw) {
			t.Errorf("stored content contains raw secret %q: %s", raw, content)
		}
	}
}

func TestAppendWorkerLogsIdempotency(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-log-idem")
	ctx := context.Background()

	entry := execution.WorkerLogEntry{
		ClientEventID: "event-1", Level: "info", Content: "first",
	}
	if _, err := env.service.AppendWorkerLogs(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		[]execution.WorkerLogEntry{entry}); err != nil {
		t.Fatalf("first append: %v", err)
	}

	duplicate, err := env.service.AppendWorkerLogs(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		[]execution.WorkerLogEntry{entry})
	if err != nil {
		t.Fatalf("duplicate append: %v", err)
	}
	if duplicate.Accepted != 0 || duplicate.Ignored != 1 {
		t.Errorf("duplicate result = %+v", duplicate)
	}

	// 同 ID、不同内容 → 冲突；整批回滚（前一条新事件也不应写入）。
	conflicting := []execution.WorkerLogEntry{
		{ClientEventID: "event-2", Level: "info", Content: "should roll back"},
		{ClientEventID: "event-1", Level: "info", Content: "changed"},
	}
	if _, err := env.service.AppendWorkerLogs(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		conflicting); !errors.Is(err, execution.ErrIdempotencyConflict) {
		t.Fatalf("conflicting append = %v, want ErrIdempotencyConflict", err)
	}
	var count int
	if err := env.db.QueryRow(
		`SELECT COUNT(*) FROM task_logs WHERE execution_id = ?`, claim.ExecutionID).
		Scan(&count); err != nil {
		t.Fatalf("count logs: %v", err)
	}
	if count != 1 {
		t.Errorf("log count after conflict = %d, want 1", count)
	}

	// 另一个 execution 可以复用同一个 client_event_id。
	second := claimedForReport(t, env, "task-log-idem-2")
	other, err := env.service.AppendWorkerLogs(
		ctx, "agent-1", second.ExecutionID, second.ClaimToken,
		[]execution.WorkerLogEntry{entry})
	if err != nil {
		t.Fatalf("append same id in other execution: %v", err)
	}
	if other.Accepted != 1 {
		t.Errorf("other execution accepted = %d, want 1", other.Accepted)
	}
}

func TestAppendWorkerLogsValidation(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-log-validate")
	ctx := context.Background()

	cases := []struct {
		name    string
		entries []execution.WorkerLogEntry
	}{
		{name: "empty", entries: nil},
		{
			name: "too many",
			entries: func() []execution.WorkerLogEntry {
				entries := make([]execution.WorkerLogEntry, execution.MaxWorkerLogBatch+1)
				for index := range entries {
					entries[index] = execution.WorkerLogEntry{
						ClientEventID: "id-" + strings.Repeat("x", index%3+1),
						Level:         "info",
						Content:       "content",
					}
				}
				return entries
			}(),
		},
		{name: "bad level", entries: []execution.WorkerLogEntry{
			{ClientEventID: "bad-level", Level: "trace", Content: "x"},
		}},
		{name: "empty content", entries: []execution.WorkerLogEntry{
			{ClientEventID: "empty-content", Level: "info", Content: "   "},
		}},
		{name: "missing event id", entries: []execution.WorkerLogEntry{
			{Level: "info", Content: "x"},
		}},
		{name: "too long", entries: []execution.WorkerLogEntry{{
			ClientEventID: "long-content",
			Level:         "info",
			Content:       strings.Repeat("中", execution.MaxLogContentRunes+1),
		}}},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := env.service.AppendWorkerLogs(
				ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, testCase.entries)
			if !errors.Is(err, execution.ErrInvalidReport) {
				t.Fatalf("%s append = %v, want ErrInvalidReport", testCase.name, err)
			}
		})
	}
}

func TestAppendWorkerLogsAuthorization(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-log-auth")
	ctx := context.Background()
	entry := []execution.WorkerLogEntry{
		{ClientEventID: "auth-1", Level: "info", Content: "x"},
	}

	if _, err := env.service.AppendWorkerLogs(
		ctx, "agent-2", claim.ExecutionID, claim.ClaimToken, entry); !errors.Is(
		err, domain.ErrNotFound) {
		t.Errorf("other worker = %v, want ErrNotFound", err)
	}
	if _, err := env.service.AppendWorkerLogs(
		ctx, "agent-1", claim.ExecutionID, "ct_wrong", entry); !errors.Is(
		err, domain.ErrNotLeaseHolder) {
		t.Errorf("wrong token = %v, want ErrNotLeaseHolder", err)
	}

	expireLease(t, env, claim.ExecutionID)
	if _, err := env.service.AppendWorkerLogs(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, entry); !errors.Is(
		err, domain.ErrLeaseExpired) {
		t.Errorf("expired lease = %v, want ErrLeaseExpired", err)
	}

	second := claimedForReport(t, env, "task-log-auth-2")
	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested = 1 WHERE id = ?`, second.TaskID); err != nil {
		t.Fatalf("request cancel: %v", err)
	}
	if _, err := env.service.AppendWorkerLogs(
		ctx, "agent-1", second.ExecutionID, second.ClaimToken, entry); !errors.Is(
		err, domain.ErrCancelRequested) {
		t.Errorf("cancelled task = %v, want ErrCancelRequested", err)
	}

	third := claimedForReport(t, env, "task-log-auth-3")
	if err := env.service.WorkerMarkRunning(
		ctx, "agent-1", third.ExecutionID, third.ClaimToken); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	if err := env.service.WorkerCompleteExecution(
		ctx, "agent-1", third.ExecutionID, third.ClaimToken, "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if _, err := env.service.AppendWorkerLogs(
		ctx, "agent-1", third.ExecutionID, third.ClaimToken, entry); !errors.Is(
		err, domain.ErrExecutionEnded) {
		t.Errorf("ended execution = %v, want ErrExecutionEnded", err)
	}
}

func TestAppendWorkerLogsConcurrent(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-log-concurrent")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const goroutines = 4
	const perGoroutine = 10
	var waitGroup sync.WaitGroup
	errs := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			entries := make([]execution.WorkerLogEntry, perGoroutine)
			for offset := range entries {
				entries[offset] = execution.WorkerLogEntry{
					ClientEventID: "concurrent-" + strconv.Itoa(slot) + "-" + strconv.Itoa(offset),
					Level:         "info",
					Content:       "line",
				}
			}
			_, errs[slot] = env.service.AppendWorkerLogs(
				ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, entries)
		}(index)
	}
	waitGroup.Wait()

	for index, err := range errs {
		if err != nil {
			t.Fatalf("concurrent append %d: %v", index, err)
		}
	}

	var count, distinct, minSeq, maxSeq int
	if err := env.db.QueryRow(`
		SELECT COUNT(*), COUNT(DISTINCT seq), COALESCE(MIN(seq), 0), COALESCE(MAX(seq), 0)
		  FROM task_logs WHERE execution_id = ?`,
		claim.ExecutionID).Scan(&count, &distinct, &minSeq, &maxSeq); err != nil {
		t.Fatalf("count concurrent logs: %v", err)
	}
	if count != goroutines*perGoroutine || distinct != count {
		t.Errorf("count = %d, distinct seq = %d", count, distinct)
	}
	if minSeq != 1 || maxSeq != count {
		t.Errorf("seq range = %d..%d, want 1..%d", minSeq, maxSeq, count)
	}
}

func TestUpsertWorkerStepLifecycle(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-steps")
	ctx := context.Background()

	created, err := env.service.UpsertWorkerStep(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.WorkerStepUpdate{StepIndex: 1, StepName: "分析项目", Status: "running"})
	if err != nil {
		t.Fatalf("create step: %v", err)
	}
	if !created.Created || created.StartedAt == nil || created.FinishedAt != nil {
		t.Fatalf("created step = %+v", created)
	}
	startedAt := created.StartedAt

	completed, err := env.service.UpsertWorkerStep(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.WorkerStepUpdate{
			StepIndex: 1, StepName: "分析项目", Status: "completed", Result: "done",
		})
	if err != nil {
		t.Fatalf("complete step: %v", err)
	}
	if completed.Created || completed.FinishedAt == nil {
		t.Fatalf("completed step = %+v", completed)
	}
	if completed.StartedAt == nil || !completed.StartedAt.Equal(*startedAt) {
		t.Errorf("started_at changed: %v -> %v", startedAt, completed.StartedAt)
	}

	if _, err := env.service.UpsertWorkerStep(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.WorkerStepUpdate{
			StepIndex: 1, StepName: "分析项目", Status: "completed", Result: "again",
		}); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("terminal update = %v, want ErrInvalidTransition", err)
	}

	second, err := env.service.UpsertWorkerStep(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.WorkerStepUpdate{StepIndex: 2, StepName: "测试", Status: "running"})
	if err != nil {
		t.Fatalf("create second step: %v", err)
	}
	if second.StartedAt == nil {
		t.Fatal("running step has no started_at")
	}
	if _, err := env.service.UpsertWorkerStep(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.WorkerStepUpdate{StepIndex: 2, StepName: "测试", Status: "pending"}); !errors.Is(
		err, domain.ErrInvalidTransition) {
		t.Fatalf("status regression = %v, want ErrInvalidTransition", err)
	}
	if _, err := env.service.UpsertWorkerStep(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.WorkerStepUpdate{StepIndex: 2, StepName: "改名", Status: "running"}); !errors.Is(
		err, domain.ErrInvalidTransition) {
		t.Fatalf("rename = %v, want ErrInvalidTransition", err)
	}

	terminal, err := env.service.UpsertWorkerStep(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.WorkerStepUpdate{
			StepIndex: 3, StepName: "一步完成", Status: "completed", Result: "ok",
		})
	if err != nil {
		t.Fatalf("create terminal step: %v", err)
	}
	if !terminal.Created || terminal.FinishedAt == nil {
		t.Errorf("terminal creation = %+v", terminal)
	}

	pending, err := env.service.UpsertWorkerStep(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.WorkerStepUpdate{StepIndex: 4, StepName: "待开始", Status: "pending"})
	if err != nil {
		t.Fatalf("create pending step: %v", err)
	}
	if pending.StartedAt != nil || pending.FinishedAt != nil {
		t.Errorf("pending step timestamps = %+v", pending)
	}
}

func TestUpsertWorkerStepValidationAndAuthorization(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-step-errors")
	ctx := context.Background()

	invalid := []execution.WorkerStepUpdate{
		{StepIndex: 0, StepName: "hub", Status: "running"},
		{StepIndex: 1, StepName: "x", Status: "done"},
		{StepIndex: 1, StepName: "", Status: "running"},
		{StepIndex: 1, StepName: strings.Repeat("n", execution.MaxStepNameRunes+1), Status: "running"},
		{StepIndex: 1, StepName: "x", Status: "running",
			Result: strings.Repeat("r", execution.MaxStepResultRunes+1)},
	}
	for index, update := range invalid {
		if _, err := env.service.UpsertWorkerStep(
			ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, update); !errors.Is(
			err, execution.ErrInvalidReport) {
			t.Errorf("invalid step %d = %v, want ErrInvalidReport", index, err)
		}
	}

	valid := execution.WorkerStepUpdate{StepIndex: 1, StepName: "步骤", Status: "running"}
	if _, err := env.service.UpsertWorkerStep(
		ctx, "agent-2", claim.ExecutionID, claim.ClaimToken, valid); !errors.Is(
		err, domain.ErrNotFound) {
		t.Errorf("other worker step = %v, want ErrNotFound", err)
	}
	if _, err := env.service.UpsertWorkerStep(
		ctx, "agent-1", claim.ExecutionID, "ct_wrong", valid); !errors.Is(
		err, domain.ErrNotLeaseHolder) {
		t.Errorf("wrong token step = %v, want ErrNotLeaseHolder", err)
	}

	expireLease(t, env, claim.ExecutionID)
	if _, err := env.service.UpsertWorkerStep(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, valid); !errors.Is(
		err, domain.ErrLeaseExpired) {
		t.Errorf("expired step = %v, want ErrLeaseExpired", err)
	}
}

func TestRecordWorkerCommand(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-commands")
	ctx := context.Background()
	startedAt := time.Now().UTC().Add(-2 * time.Second)
	finishedAt := startedAt.Add(time.Second)
	exitCode := 0

	report := execution.WorkerCommandReport{
		ClientEventID: "cmd-1",
		Tool:          "shell",
		Command:       "go test ./... ct_abcdefghijklmnop",
		OutputExcerpt: "ok sk-abcdefghijklmnop",
		ExitCode:      &exitCode,
		StartedAt:     &startedAt,
		FinishedAt:    &finishedAt,
	}
	first, err := env.service.RecordWorkerCommand(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, report)
	if err != nil {
		t.Fatalf("record command: %v", err)
	}
	if !first.Created || first.CommandSeq != 1 {
		t.Fatalf("first command = %+v", first)
	}

	var taskID, command, output, workingDirectory, decision string
	var approvalID sql.NullString
	var storedExit sql.NullInt64
	if err := env.db.QueryRow(`
		SELECT task_id, command, output_excerpt, working_directory, decision,
		       approval_id, exit_code
		  FROM task_commands WHERE execution_id = ?`, claim.ExecutionID).
		Scan(&taskID, &command, &output, &workingDirectory, &decision, &approvalID, &storedExit); err != nil {
		t.Fatalf("read command: %v", err)
	}
	if taskID != claim.TaskID {
		t.Errorf("task_id = %q", taskID)
	}
	if workingDirectory != "" {
		t.Errorf("working_directory = %q, want empty", workingDirectory)
	}
	if approvalID.Valid {
		t.Errorf("approval_id = %q, want NULL", approvalID.String)
	}
	if decision != "allowed" {
		t.Errorf("decision = %q, want allowed", decision)
	}
	if !storedExit.Valid || storedExit.Int64 != 0 {
		t.Errorf("exit_code = %+v, want 0", storedExit)
	}
	for _, raw := range []string{"ct_abcdefghijklmnop", "sk-abcdefghijklmnop"} {
		if strings.Contains(command, raw) || strings.Contains(output, raw) {
			t.Errorf("command/output not redacted: %q / %q", command, output)
		}
	}

	duplicate, err := env.service.RecordWorkerCommand(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, report)
	if err != nil {
		t.Fatalf("duplicate command: %v", err)
	}
	if duplicate.Created || duplicate.CommandSeq != first.CommandSeq {
		t.Errorf("duplicate command = %+v", duplicate)
	}

	changed := report
	changed.OutputExcerpt = "different"
	if _, err := env.service.RecordWorkerCommand(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, changed); !errors.Is(
		err, execution.ErrIdempotencyConflict) {
		t.Fatalf("changed command = %v, want ErrIdempotencyConflict", err)
	}

	second := report
	second.ClientEventID = "cmd-2"
	second.ExitCode = nil
	secondResult, err := env.service.RecordWorkerCommand(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, second)
	if err != nil {
		t.Fatalf("second command: %v", err)
	}
	if secondResult.CommandSeq != 2 || !secondResult.Created {
		t.Errorf("second command = %+v", secondResult)
	}

	// 另一个 execution 可以复用同一个 client_event_id。
	otherClaim := claimedForReport(t, env, "task-commands-2")
	otherResult, err := env.service.RecordWorkerCommand(
		ctx, "agent-1", otherClaim.ExecutionID, otherClaim.ClaimToken, report)
	if err != nil {
		t.Fatalf("same id in other execution: %v", err)
	}
	if !otherResult.Created || otherResult.CommandSeq != 1 {
		t.Errorf("other execution command = %+v", otherResult)
	}
}

func TestRecordWorkerCommandValidation(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-command-errors")
	ctx := context.Background()

	tooLongCommand := strings.Repeat("c", execution.MaxCommandRunes+1)
	tooLongOutput := strings.Repeat("o", execution.MaxCommandOutputRunes+1)
	invalids := []execution.WorkerCommandReport{
		{ClientEventID: "", Tool: "shell", Command: "x"},
		{ClientEventID: "id-1", Tool: "", Command: "x"},
		{ClientEventID: "id-2", Tool: "shell", Command: "  "},
		{ClientEventID: "id-3", Tool: "shell", Command: tooLongCommand},
		{ClientEventID: "id-4", Tool: "shell", Command: "x", OutputExcerpt: tooLongOutput},
		{ClientEventID: "id-5", Tool: "shell", Command: "x", ExitCode: intPointer(999)},
	}
	for index, report := range invalids {
		if _, err := env.service.RecordWorkerCommand(
			ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, report); !errors.Is(
			err, execution.ErrInvalidReport) {
			t.Errorf("invalid command %d = %v, want ErrInvalidReport", index, err)
		}
	}

	startedAt := time.Now().UTC()
	finishedAt := startedAt.Add(-time.Minute)
	if _, err := env.service.RecordWorkerCommand(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
		execution.WorkerCommandReport{
			ClientEventID: "time-order", Tool: "shell", Command: "x",
			StartedAt: &startedAt, FinishedAt: &finishedAt,
		}); !errors.Is(err, execution.ErrInvalidReport) {
		t.Errorf("reversed timestamps = %v, want ErrInvalidReport", err)
	}
}

func TestRecordWorkerCommandAuthorization(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-command-auth")
	ctx := context.Background()
	report := execution.WorkerCommandReport{
		ClientEventID: "auth-cmd", Tool: "shell", Command: "go build ./...",
	}

	if _, err := env.service.RecordWorkerCommand(
		ctx, "agent-2", claim.ExecutionID, claim.ClaimToken, report); !errors.Is(
		err, domain.ErrNotFound) {
		t.Errorf("other worker = %v, want ErrNotFound", err)
	}
	if _, err := env.service.RecordWorkerCommand(
		ctx, "agent-1", claim.ExecutionID, "ct_wrong", report); !errors.Is(
		err, domain.ErrNotLeaseHolder) {
		t.Errorf("wrong token = %v, want ErrNotLeaseHolder", err)
	}

	expireLease(t, env, claim.ExecutionID)
	if _, err := env.service.RecordWorkerCommand(
		ctx, "agent-1", claim.ExecutionID, claim.ClaimToken, report); !errors.Is(
		err, domain.ErrLeaseExpired) {
		t.Errorf("expired lease = %v, want ErrLeaseExpired", err)
	}

	second := claimedForReport(t, env, "task-command-auth-2")
	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested = 1 WHERE id = ?`, second.TaskID); err != nil {
		t.Fatalf("request cancel: %v", err)
	}
	if _, err := env.service.RecordWorkerCommand(
		ctx, "agent-1", second.ExecutionID, second.ClaimToken, report); !errors.Is(
		err, domain.ErrCancelRequested) {
		t.Errorf("cancelled task = %v, want ErrCancelRequested", err)
	}
}

func TestRecordWorkerCommandConcurrent(t *testing.T) {
	env := newTestEnv(t)
	claim := claimedForReport(t, env, "task-command-concurrent")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const goroutines = 8
	var waitGroup sync.WaitGroup
	errs := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			_, errs[slot] = env.service.RecordWorkerCommand(
				ctx, "agent-1", claim.ExecutionID, claim.ClaimToken,
				execution.WorkerCommandReport{
					ClientEventID: "concurrent-cmd-" + strconv.Itoa(slot),
					Tool:          "shell",
					Command:       "echo " + strconv.Itoa(slot),
				})
		}(index)
	}
	waitGroup.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatalf("concurrent command %d: %v", index, err)
		}
	}

	var count, distinct int
	if err := env.db.QueryRow(`
		SELECT COUNT(*), COUNT(DISTINCT command_seq) FROM task_commands
		 WHERE execution_id = ?`, claim.ExecutionID).Scan(&count, &distinct); err != nil {
		t.Fatalf("count commands: %v", err)
	}
	if count != goroutines || distinct != count {
		t.Errorf("count = %d, distinct command_seq = %d", count, distinct)
	}
}

func intPointer(value int) *int {
	return &value
}
