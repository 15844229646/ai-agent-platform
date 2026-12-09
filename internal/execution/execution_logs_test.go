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

func (env *testEnv) insertLog(
	t *testing.T, taskID, executionID string, seq int, content string,
) {
	t.Helper()
	stamp := domain.FormatTime(time.Now().UTC())
	_, err := env.db.Exec(`
		INSERT INTO task_logs
			(id, task_id, execution_id, seq, level, source, content, created_at)
		VALUES (?, ?, ?, ?, 'info', 'worker', ?, ?)`,
		fmt.Sprintf("log-%s-%d", executionID, seq),
		taskID, executionID, seq, content, stamp)
	if err != nil {
		t.Fatalf("insert log seq=%d: %v", seq, err)
	}
}

func TestListExecutionLogs(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "logs-task")

	env.insertLog(t, taskID, executionID, 3, "third")
	env.insertLog(t, taskID, executionID, 1, "first")
	env.insertLog(t, taskID, executionID, 2, "second")

	result, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("ListExecutionLogs: %v", err)
	}
	if len(result.Items) != 3 {
		t.Fatalf("items = %d, want 3", len(result.Items))
	}
	for index, item := range result.Items {
		if item.Seq != index+1 {
			t.Errorf("item[%d].seq = %d, want %d", index, item.Seq, index+1)
		}
		if item.ExecutionID != executionID {
			t.Errorf("item[%d].execution_id = %q", index, item.ExecutionID)
		}
	}
	if result.AfterSeq != 0 || result.NextAfterSeq != 3 || result.Limit != 500 {
		t.Errorf("cursor = after=%d next=%d limit=%d, want 0/3/500",
			result.AfterSeq, result.NextAfterSeq, result.Limit)
	}

	// after_seq 是排他游标：第二次请求不会重复上一批最后一条
	secondBatch, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, executionID, result.NextAfterSeq, 0)
	if err != nil {
		t.Fatalf("second batch: %v", err)
	}
	if len(secondBatch.Items) != 0 || secondBatch.NextAfterSeq != 3 {
		t.Errorf("second batch = %+v", secondBatch)
	}

	// limit 生效
	firstPage, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, executionID, 0, 2)
	if err != nil {
		t.Fatalf("limit=2: %v", err)
	}
	if len(firstPage.Items) != 2 || firstPage.NextAfterSeq != 2 {
		t.Fatalf("first page = %+v", firstPage)
	}
	nextPage, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, executionID, firstPage.NextAfterSeq, 2)
	if err != nil {
		t.Fatalf("next page: %v", err)
	}
	if len(nextPage.Items) != 1 || nextPage.Items[0].Seq != 3 {
		t.Errorf("next page = %+v", nextPage)
	}
}

func TestListExecutionLogsEmptyAndBounds(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "logs-empty")

	empty, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("empty logs: %v", err)
	}
	if len(empty.Items) != 0 || empty.NextAfterSeq != 0 || empty.Limit != 500 {
		t.Errorf("empty result = %+v", empty)
	}

	// 无记录时 next_after_seq 保持请求游标
	noRecords, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, executionID, 7, 0)
	if err != nil {
		t.Fatalf("after_seq=7: %v", err)
	}
	if noRecords.AfterSeq != 7 || noRecords.NextAfterSeq != 7 {
		t.Errorf("cursor = %+v", noRecords)
	}

	// 直接调用 Service 时边界归一
	normalized, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, executionID, -5, -1)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if normalized.AfterSeq != 0 || normalized.Limit != 500 {
		t.Errorf("normalized = %+v", normalized)
	}

	capped, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, executionID, 0, 9999)
	if err != nil {
		t.Fatalf("capped: %v", err)
	}
	if capped.Limit != execution.MaxLogListLimit {
		t.Errorf("limit = %d, want %d", capped.Limit, execution.MaxLogListLimit)
	}
}

func TestListExecutionLogsOwnershipIsolation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "logs-first")
	env.insertLog(t, taskID, executionID, 1, "first execution log")

	if err := env.service.CreateProject(ctx, "other-project", "other",
		"F:/other", "f:/other"); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	otherTaskID, otherExecutionID := env.newClaimedExecution(
		t, "other-project", "agent-2", "logs-other")
	env.insertLog(t, otherTaskID, otherExecutionID, 1, "other execution log")

	if _, err := env.service.ListExecutionLogs(
		ctx, "missing-project", taskID, executionID, 0, 0); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing project = %v", err)
	}
	if _, err := env.service.ListExecutionLogs(
		ctx, env.projectID, "missing-task", executionID, 0, 0); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("missing task = %v", err)
	}
	if _, err := env.service.ListExecutionLogs(
		ctx, env.projectID, otherTaskID, executionID, 0, 0); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("cross-project task = %v", err)
	}
	if _, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, "missing-execution", 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("missing execution = %v", err)
	}
	if _, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, otherExecutionID, 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("cross-task execution = %v", err)
	}
	if _, err := env.service.ListExecutionLogs(
		ctx, "other-project", otherTaskID, executionID, 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("cross-project execution = %v", err)
	}

	// 不同 execution 的日志严格隔离
	firstLogs, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("list first logs: %v", err)
	}
	for _, item := range firstLogs.Items {
		if item.Content == "other execution log" {
			t.Fatalf("leaked log from another execution: %+v", item)
		}
	}
}

func TestListExecutionLogsRedaction(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "logs-redact")

	secretKey := "sk-abcdefghijklmnopqrstuvwxyz123456"
	bearerToken := "eyJhbGciOiJIUzI1NiJ9.payload.signature"
	env.insertLog(t, taskID, executionID, 1, "auth with "+secretKey)
	env.insertLog(t, taskID, executionID, 2, "Authorization: Bearer "+bearerToken)
	env.insertLog(t, taskID, executionID, 3, `api_key="abcdef12345678"`)
	env.insertLog(t, taskID, executionID, 4, "agent_Xk9mN2pQ7rS4tU6v and ct_9f8e7d6c5b4a3210")
	env.insertLog(t, taskID, executionID, 5, "enr_AbCdEf1234567890 mcp_ZyXwVu9876543210")
	env.insertLog(t, taskID, executionID, 6, "plain progress: 3/10 files")
	env.insertLog(t, taskID, executionID, 7, "")

	// 保存原始内容，验证脱敏不写回数据库
	originalContents := make(map[int]string)
	rows, err := env.db.Query(
		`SELECT seq, content FROM task_logs WHERE execution_id = ?`, executionID)
	if err != nil {
		t.Fatalf("read original logs: %v", err)
	}
	for rows.Next() {
		var seq int
		var content string
		if err := rows.Scan(&seq, &content); err != nil {
			rows.Close()
			t.Fatalf("scan original log: %v", err)
		}
		originalContents[seq] = content
	}
	rows.Close()

	result, err := env.service.ListExecutionLogs(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("ListExecutionLogs: %v", err)
	}
	if len(result.Items) != 7 {
		t.Fatalf("items = %d, want 7", len(result.Items))
	}

	expected := map[int]struct {
		contains string
		excludes string
	}{
		1: {contains: "sk-***", excludes: secretKey},
		2: {contains: "Bearer ***", excludes: bearerToken},
		3: {contains: "api_key=***", excludes: "abcdef12345678"},
		4: {contains: "agent_***", excludes: "Xk9mN2pQ7rS4tU6v"},
		5: {contains: "enr_***", excludes: "AbCdEf1234567890"},
	}
	for _, item := range result.Items {
		caseInfo, ok := expected[item.Seq]
		if !ok {
			continue
		}
		if !strings.Contains(item.Content, caseInfo.contains) {
			t.Errorf("seq %d content = %q, want %q", item.Seq, item.Content, caseInfo.contains)
		}
		if strings.Contains(item.Content, caseInfo.excludes) {
			t.Errorf("seq %d content leaked %q: %q", item.Seq, caseInfo.excludes, item.Content)
		}
	}
	// 多条记录独立脱敏：第 2 条不应包含第 1 条的明文密钥，反之亦然
	if strings.Contains(result.Items[1].Content, secretKey) ||
		strings.Contains(result.Items[0].Content, bearerToken) {
		t.Error("redaction crossed record boundaries")
	}
	// 普通内容不被破坏，空内容保持为空
	if result.Items[5].Content != "plain progress: 3/10 files" {
		t.Errorf("normal content modified: %q", result.Items[5].Content)
	}
	if result.Items[6].Content != "" {
		t.Errorf("empty content = %q, want empty", result.Items[6].Content)
	}

	// 数据库原始内容未被修改：重新读取并与查询前的快照逐条比较
	storedContents := make(map[int]string)
	storedRows, err := env.db.Query(
		`SELECT seq, content FROM task_logs WHERE execution_id = ?`, executionID)
	if err != nil {
		t.Fatalf("re-read stored logs: %v", err)
	}
	for storedRows.Next() {
		var seq int
		var content string
		if err := storedRows.Scan(&seq, &content); err != nil {
			storedRows.Close()
			t.Fatalf("scan stored log: %v", err)
		}
		storedContents[seq] = content
	}
	storedRows.Close()
	for seq, original := range originalContents {
		if storedContents[seq] != original {
			t.Errorf("stored content changed for seq %d: %q -> %q",
				seq, original, storedContents[seq])
		}
	}
}

func TestListExecutionLogsConcurrent(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "logs-concurrent")
	env.insertLog(t, taskID, executionID, 1, "first")

	const goroutines = 8
	var waitGroup sync.WaitGroup
	queryErrors := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			_, queryErrors[slot] = env.service.ListExecutionLogs(
				ctx, env.projectID, taskID, executionID, 0, 50)
		}(index)
	}
	waitGroup.Wait()

	for index, err := range queryErrors {
		if err != nil {
			t.Fatalf("concurrent logs query %d: %v", index, err)
		}
	}
}
