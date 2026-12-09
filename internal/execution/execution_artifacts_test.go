package execution_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

// insertArtifact 写入一条带敏感字段的产物记录，用于验证查询只暴露白名单字段。
func (env *testEnv) insertArtifact(
	t *testing.T, taskID, executionID, artifactID, artifactType, status string,
	createdAt time.Time, sizeBytes int,
) {
	t.Helper()
	stamp := domain.FormatTime(createdAt)
	var readyAt any
	if status == "ready" {
		readyAt = stamp
	}
	_, err := env.db.Exec(`
		INSERT INTO task_artifacts
			(id, task_id, execution_id, artifact_type, status, file_path, content,
			 size_bytes, sha256, stored_sha256, metadata_json, error_message,
			 upload_started_at, ready_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		artifactID, taskID, executionID, artifactType, status,
		"D:/secret-root/artifacts/"+artifactID+".txt",
		"secret content sk-abcdefghijklmnopqrstuvwxyz123456",
		sizeBytes, "client-declared-sha", "hub-stored-sha",
		`{"path":"C:/secret-root","token":"sk-abcdefghijklmnopqrstuvwxyz123456"}`,
		"D:/secret-root/internal error",
		stamp, readyAt, stamp)
	if err != nil {
		t.Fatalf("insert artifact %s: %v", artifactID, err)
	}
}

func TestListExecutionArtifacts(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "artifacts-task")
	baseTime := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)

	env.insertArtifact(t, taskID, executionID, "artifact-old", "git_diff", "ready",
		baseTime, 100)
	env.insertArtifact(t, taskID, executionID, "artifact-new", "test_result", "ready",
		baseTime.Add(2*time.Hour), 200)
	env.insertArtifact(t, taskID, executionID, "artifact-mid", "final_report", "ready",
		baseTime.Add(time.Hour), 300)
	env.insertArtifact(t, taskID, executionID, "artifact-uploading", "changed_files", "uploading",
		baseTime.Add(3*time.Hour), 0)
	env.insertArtifact(t, taskID, executionID, "artifact-failed", "git_status", "failed",
		baseTime.Add(4*time.Hour), 0)

	result, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("ListExecutionArtifacts: %v", err)
	}
	if result.Total != 3 || len(result.Items) != 3 {
		t.Fatalf("total = %d, items = %d, want 3（只统计 ready）",
			result.Total, len(result.Items))
	}
	expectedOrder := []string{"artifact-new", "artifact-mid", "artifact-old"}
	for index, expectedID := range expectedOrder {
		if result.Items[index].ID != expectedID {
			t.Errorf("item[%d] = %q, want %q", index, result.Items[index].ID, expectedID)
		}
		if result.Items[index].Status != "ready" {
			t.Errorf("item[%d].status = %q", index, result.Items[index].Status)
		}
		if result.Items[index].ExecutionID != executionID {
			t.Errorf("item[%d].execution_id = %q", index, result.Items[index].ExecutionID)
		}
		if result.Items[index].ReadyAt == nil {
			t.Errorf("item[%d].ready_at is nil", index)
		}
	}
	if result.Items[0].SizeBytes != 200 || result.Items[0].ArtifactType != "test_result" {
		t.Errorf("item[0] = %+v", result.Items[0])
	}

	// 同一 created_at 按 id DESC 稳定排序
	env2 := newTestEnv(t)
	taskID2, executionID2 := env2.newClaimedExecution(t, env2.projectID, "agent-1", "artifacts-tie")
	sameTime := time.Date(2026, 12, 9, 5, 0, 0, 0, time.UTC)
	env2.insertArtifact(t, taskID2, executionID2, "artifact-a", "git_diff", "ready", sameTime, 1)
	env2.insertArtifact(t, taskID2, executionID2, "artifact-b", "git_diff", "ready", sameTime, 2)
	tied, err := env2.service.ListExecutionArtifacts(
		ctx, env2.projectID, taskID2, executionID2, 0, 0)
	if err != nil {
		t.Fatalf("tied list: %v", err)
	}
	if len(tied.Items) != 2 || tied.Items[0].ID != "artifact-b" || tied.Items[1].ID != "artifact-a" {
		t.Errorf("tie order = %+v", tied.Items)
	}
}

func TestListExecutionArtifactsEmptyAndPagination(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "artifacts-page")

	empty, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("empty list: %v", err)
	}
	if empty.Total != 0 || len(empty.Items) != 0 {
		t.Fatalf("empty = %+v", empty)
	}

	baseTime := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	for index := 0; index < 5; index++ {
		env.insertArtifact(t, taskID, executionID,
			fmt.Sprintf("artifact-%d", index), "git_diff", "ready",
			baseTime.Add(time.Duration(index)*time.Minute), index)
	}
	// 非 ready 记录不应影响 total 或分页
	env.insertArtifact(t, taskID, executionID, "artifact-uploading", "git_diff", "uploading",
		baseTime.Add(time.Hour), 0)
	env.insertArtifact(t, taskID, executionID, "artifact-failed", "git_diff", "failed",
		baseTime.Add(2*time.Hour), 0)

	page, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, taskID, executionID, 2, 1)
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if len(page.Items) != 2 || page.Total != 5 {
		t.Fatalf("page = %+v", page)
	}
	for _, item := range page.Items {
		if item.ID == "artifact-uploading" || item.ID == "artifact-failed" {
			t.Errorf("non-ready artifact leaked: %+v", item)
		}
	}

	defaulted, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("limit=0: %v", err)
	}
	if len(defaulted.Items) != 5 {
		t.Errorf("limit=0 returned %d", len(defaulted.Items))
	}

	negativeLimit, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, taskID, executionID, -1, 0)
	if err != nil {
		t.Fatalf("limit=-1: %v", err)
	}
	if len(negativeLimit.Items) != 5 {
		t.Errorf("limit=-1 returned %d", len(negativeLimit.Items))
	}

	oversized, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, taskID, executionID, 9999, 0)
	if err != nil {
		t.Fatalf("limit=9999: %v", err)
	}
	if len(oversized.Items) != 5 {
		t.Errorf("limit=9999 returned %d", len(oversized.Items))
	}

	negativeOffset, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, taskID, executionID, 10, -5)
	if err != nil {
		t.Fatalf("offset=-5: %v", err)
	}
	if len(negativeOffset.Items) != 5 {
		t.Errorf("offset=-5 returned %d", len(negativeOffset.Items))
	}

	pastEnd, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, taskID, executionID, 10, 99)
	if err != nil {
		t.Fatalf("offset past end: %v", err)
	}
	if len(pastEnd.Items) != 0 || pastEnd.Total != 5 {
		t.Errorf("offset past end = %+v", pastEnd)
	}
}

func TestListExecutionArtifactsOwnershipIsolation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)

	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "artifacts-first")
	env.insertArtifact(t, taskID, executionID, "first-execution-artifact",
		"git_diff", "ready", baseTime, 1)

	if err := env.service.CreateProject(ctx, "other-project", "other",
		"F:/other", "f:/other"); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	otherTaskID, otherExecutionID := env.newClaimedExecution(
		t, "other-project", "agent-2", "artifacts-other")
	env.insertArtifact(t, otherTaskID, otherExecutionID, "other-execution-artifact",
		"git_diff", "ready", baseTime, 2)

	if _, err := env.service.ListExecutionArtifacts(
		ctx, "missing-project", taskID, executionID, 0, 0); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing project = %v", err)
	}
	if _, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, "missing-task", executionID, 0, 0); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("missing task = %v", err)
	}
	if _, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, otherTaskID, executionID, 0, 0); !errors.Is(err, execution.ErrTaskNotFound) {
		t.Fatalf("cross-project task = %v", err)
	}
	if _, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, taskID, "missing-execution", 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("missing execution = %v", err)
	}
	if _, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, taskID, otherExecutionID, 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("cross-task execution = %v", err)
	}
	if _, err := env.service.ListExecutionArtifacts(
		ctx, "other-project", otherTaskID, executionID, 0, 0); !errors.Is(err, execution.ErrExecutionNotFound) {
		t.Fatalf("cross-project execution = %v", err)
	}

	first, err := env.service.ListExecutionArtifacts(
		ctx, env.projectID, taskID, executionID, 0, 0)
	if err != nil {
		t.Fatalf("first list: %v", err)
	}
	for _, item := range first.Items {
		if item.ID == "other-execution-artifact" {
			t.Fatalf("leaked artifact from another execution: %+v", item)
		}
	}
}

func TestListExecutionArtifactsConcurrent(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	taskID, executionID := env.newClaimedExecution(t, env.projectID, "agent-1", "artifacts-concurrent")
	env.insertArtifact(t, taskID, executionID, "artifact-1", "git_diff", "ready",
		time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC), 10)

	const goroutines = 8
	var waitGroup sync.WaitGroup
	queryErrors := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			_, queryErrors[slot] = env.service.ListExecutionArtifacts(
				ctx, env.projectID, taskID, executionID, 50, 0)
		}(index)
	}
	waitGroup.Wait()

	for index, err := range queryErrors {
		if err != nil {
			t.Fatalf("concurrent artifacts query %d: %v", index, err)
		}
	}
}
