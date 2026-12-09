package execution_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

// setProjectStatus 直接改库模拟项目状态变化。
// 归档/暂停的业务入口在 project 包，这里只验证 execution 的领取隔离。
func (env *testEnv) setProjectStatus(t *testing.T, projectID, status string) {
	t.Helper()
	if _, err := env.db.Exec(
		`UPDATE projects SET status = ? WHERE id = ?`, status, projectID); err != nil {
		t.Fatalf("set project %s status %s: %v", projectID, status, err)
	}
}

func (env *testEnv) createProject(t *testing.T, projectID string) {
	t.Helper()
	now := domain.NowText()
	rootPath := "D:/" + projectID
	_, err := env.db.Exec(`
		INSERT INTO projects (id, name, root_path, root_path_key, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		projectID, projectID, rootPath, strings.ToLower(rootPath), now, now)
	if err != nil {
		t.Fatalf("create project %s: %v", projectID, err)
	}
}

func (env *testEnv) createTaskInProject(
	t *testing.T, taskID, projectID string, priority int, model string,
) {
	t.Helper()
	now := domain.NowText()
	_, err := env.db.Exec(`
		INSERT INTO tasks (id, project_id, title, description, priority, model,
		                   created_at, updated_at)
		VALUES (?, ?, 'task', 'desc', ?, ?, ?, ?)`,
		taskID, projectID, priority, model, now, now)
	if err != nil {
		t.Fatalf("create task %s in %s: %v", taskID, projectID, err)
	}
}

// assertTaskNeverClaimed 断言任务没有被领取过：状态、次数、指针、时间戳与轮次都不能有痕迹。
func (env *testEnv) assertTaskNeverClaimed(t *testing.T, taskID string) {
	t.Helper()

	var status string
	var attemptCount int
	var currentExecutionID, claimedAt sql.NullString
	err := env.db.QueryRow(`
		SELECT status, attempt_count, current_execution_id, claimed_at
		  FROM tasks
		 WHERE id = ?`, taskID).
		Scan(&status, &attemptCount, &currentExecutionID, &claimedAt)
	if err != nil {
		t.Fatalf("read task %s: %v", taskID, err)
	}

	if status != "pending" {
		t.Errorf("task %s status = %q, want pending", taskID, status)
	}
	if attemptCount != 0 {
		t.Errorf("task %s attempt_count = %d, want 0", taskID, attemptCount)
	}
	if currentExecutionID.Valid {
		t.Errorf("task %s current_execution_id = %q, want NULL",
			taskID, currentExecutionID.String)
	}
	if claimedAt.Valid {
		t.Errorf("task %s claimed_at = %q, want NULL", taskID, claimedAt.String)
	}
	if executions := env.executionCount(t, taskID); executions != 0 {
		t.Errorf("task %s has %d executions, want 0", taskID, executions)
	}
}

func TestClaimAllowsTaskOfActiveProject(t *testing.T) {
	env := newTestEnv(t)
	env.createTask(t, "task-active", 50, "")

	claim, err := env.service.Claim(context.Background(), "agent-1", nil)
	if err != nil {
		t.Fatalf("claim active project task: %v", err)
	}
	if claim.TaskID != "task-active" {
		t.Fatalf("claimed task = %q, want task-active", claim.TaskID)
	}
	if status := env.taskStatus(t, "task-active"); status != "claimed" {
		t.Errorf("task status = %q, want claimed", status)
	}
	if count := env.executionCount(t, "task-active"); count != 1 {
		t.Errorf("execution count = %d, want 1", count)
	}
}

func TestClaimRejectsTaskOfArchivedProject(t *testing.T) {
	env := newTestEnv(t)
	env.setProjectStatus(t, env.projectID, "archived")
	env.createTask(t, "task-1", 50, "")

	_, err := env.service.Claim(context.Background(), "agent-1", nil)
	if !errors.Is(err, domain.ErrNoTaskAvailable) {
		t.Fatalf("claim archived project task = %v, want ErrNoTaskAvailable", err)
	}
	env.assertTaskNeverClaimed(t, "task-1")
}

func TestClaimRejectsTaskOfPausedProject(t *testing.T) {
	env := newTestEnv(t)
	env.setProjectStatus(t, env.projectID, "paused")
	env.createTask(t, "task-1", 50, "")

	_, err := env.service.Claim(context.Background(), "agent-1", nil)
	if !errors.Is(err, domain.ErrNoTaskAvailable) {
		t.Fatalf("claim paused project task = %v, want ErrNoTaskAvailable", err)
	}
	env.assertTaskNeverClaimed(t, "task-1")
}

// 归档/暂停项目里的高优先级任务必须被跳过，而不是「选中后领取失败」。
func TestClaimSkipsInactiveProjectsAndPicksActive(t *testing.T) {
	env := newTestEnv(t)

	env.createProject(t, "project-archived")
	env.setProjectStatus(t, "project-archived", "archived")
	env.createTaskInProject(t, "task-archived", "project-archived", 90, "")

	env.createProject(t, "project-paused")
	env.setProjectStatus(t, "project-paused", "paused")
	env.createTaskInProject(t, "task-paused", "project-paused", 95, "")

	env.createTask(t, "task-active", 10, "")

	claim, err := env.service.Claim(context.Background(), "agent-1", nil)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim.TaskID != "task-active" {
		t.Fatalf("claimed task = %q, want task-active（应跳过归档/暂停项目）", claim.TaskID)
	}

	env.assertTaskNeverClaimed(t, "task-archived")
	env.assertTaskNeverClaimed(t, "task-paused")
}

// 并发领取归档项目的任务：所有调用都必须拿不到任务，且不能留下任何领取痕迹。
func TestClaimConcurrentOnArchivedProject(t *testing.T) {
	env := newTestEnv(t)
	env.setProjectStatus(t, env.projectID, "archived")
	env.createTask(t, "task-1", 50, "")
	env.createTask(t, "task-2", 40, "")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const goroutines = 8
	var waitGroup sync.WaitGroup
	claimErrors := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			_, claimErrors[slot] = env.service.Claim(ctx, "agent-1", nil)
		}(index)
	}
	waitGroup.Wait()

	for index, err := range claimErrors {
		if !errors.Is(err, domain.ErrNoTaskAvailable) {
			t.Fatalf("concurrent claim %d = %v, want ErrNoTaskAvailable", index, err)
		}
	}
	env.assertTaskNeverClaimed(t, "task-1")
	env.assertTaskNeverClaimed(t, "task-2")
}

// TOCTOU 回归：候选读取在事务外，归档在候选选出后提交。
//
// 用「先持写锁、不提交」的方式制造窗口：
//  1. 测试事务开始归档（持 IMMEDIATE 写锁，未提交）
//  2. Claim 的事务外候选查询仍读到 active（WAL 快照），选中任务
//  3. Claim 的 BEGIN IMMEDIATE 被阻塞
//  4. 测试提交归档
//  5. Claim 拿到写锁，事务内 EXISTS 看到 archived → 0 行 → 领取失败
//
// 若把项目状态判断只放在事务外，这一步会成功领取归档项目的任务。
func TestClaimSeesArchiveCommittedAfterCandidateRead(t *testing.T) {
	env := newTestEnv(t)
	env.createTask(t, "task-1", 50, "")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	archiveTx, err := database.WriteTx(ctx, env.db)
	if err != nil {
		t.Fatalf("begin archive transaction: %v", err)
	}
	if _, err := archiveTx.ExecContext(ctx,
		`UPDATE projects SET status = 'archived' WHERE id = ?`, env.projectID); err != nil {
		archiveTx.Rollback()
		t.Fatalf("archive project in transaction: %v", err)
	}

	claimResult := make(chan error, 1)
	go func() {
		_, claimErr := env.service.Claim(ctx, "agent-1", nil)
		claimResult <- claimErr
	}()

	// 给 Claim 留出「完成候选查询并阻塞在 BEGIN IMMEDIATE」的时间。
	time.Sleep(300 * time.Millisecond)

	if err := archiveTx.Commit(); err != nil {
		t.Fatalf("commit archive: %v", err)
	}

	claimErr := <-claimResult
	if !errors.Is(claimErr, domain.ErrNoTaskAvailable) {
		t.Fatalf("claim after archive commit = %v, want ErrNoTaskAvailable", claimErr)
	}
	env.assertTaskNeverClaimed(t, "task-1")
}
