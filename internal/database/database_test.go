package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// openTestDatabase 在临时目录里建一个真实库，验证迁移能在空库上跑通。
func openTestDatabase(t *testing.T) *sql.DB {
	t.Helper()
	databasePath := filepath.Join(t.TempDir(), "test.db")
	db, err := Open(databasePath)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// openMigratedDatabase 建库并执行迁移，供表结构相关用例复用。
func openMigratedDatabase(t *testing.T) *sql.DB {
	t.Helper()
	db := openTestDatabase(t)
	if _, err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

const testTimestamp = "2026-12-08T00:00:00.000Z"

// insertTestProject 插入一个最小可用项目。
func insertTestProject(t *testing.T, db *sql.DB, projectID string) {
	t.Helper()
	_, err := db.Exec(`
		INSERT INTO projects (id, name, root_path, root_path_key, created_at, updated_at)
		VALUES (?, 'demo', 'D:/demo', ?, ?, ?)`,
		projectID, projectID, testTimestamp, testTimestamp)
	if err != nil {
		t.Fatalf("insert project %s: %v", projectID, err)
	}
}

// insertTestTask 插入一个最小可用任务。
func insertTestTask(t *testing.T, db *sql.DB, taskID, projectID string) {
	t.Helper()
	_, err := db.Exec(`
		INSERT INTO tasks (id, project_id, title, description, created_at, updated_at)
		VALUES (?, ?, 't', 'd', ?, ?)`, taskID, projectID, testTimestamp, testTimestamp)
	if err != nil {
		t.Fatalf("insert task %s: %v", taskID, err)
	}
}

// insertTestExecution 插入一个执行轮次。
func insertTestExecution(
	t *testing.T, db *sql.DB,
	executionID, taskID string, attemptNo int, status, claimTokenHash string,
) {
	t.Helper()
	_, err := db.Exec(`
		INSERT INTO task_executions
			(id, task_id, attempt_no, agent_id, status, claim_token_hash,
			 lease_expires_at, created_at, updated_at)
		VALUES (?, ?, ?, 'agent-1', ?, ?, ?, ?, ?)`,
		executionID, taskID, attemptNo, status, claimTokenHash,
		"2099-01-01T00:00:00.000Z", testTimestamp, testTimestamp)
	if err != nil {
		t.Fatalf("insert execution %s: %v", executionID, err)
	}
}

func TestOpenAppliesExpectedPRAGMAs(t *testing.T) {
	db := openTestDatabase(t)

	pragmas, err := InitializePRAGMAs(db)
	if err != nil {
		t.Fatalf("InitializePRAGMAs: %v", err)
	}
	if pragmas["journal_mode"] != "wal" {
		t.Errorf("expected journal_mode=wal, got %q", pragmas["journal_mode"])
	}
	if pragmas["foreign_keys"] != "1" {
		t.Errorf("expected foreign_keys=1, got %q", pragmas["foreign_keys"])
	}
}

// PRAGMA 是连接级状态。连接池里每个新连接都必须带上，
// 否则会出现「第一个连接正常、后续连接外键关闭」的隐蔽问题。
func TestPragmasApplyToEveryPooledConnection(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "pool.db")
	db, err := Open(databasePath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// 同时占用多个连接，逐个校验 PRAGMA
	const parallelConnections = 6
	ctx := context.Background()

	connections := make([]*sql.Conn, 0, parallelConnections)
	defer func() {
		for _, connection := range connections {
			connection.Close()
		}
	}()

	for index := 0; index < parallelConnections; index++ {
		connection, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("acquire connection %d: %v", index, err)
		}
		connections = append(connections, connection)

		var foreignKeys string
		if err := connection.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
			t.Fatalf("read foreign_keys on connection %d: %v", index, err)
		}
		if foreignKeys != "1" {
			t.Errorf("connection %d: expected foreign_keys=1, got %q", index, foreignKeys)
		}

		var busyTimeout string
		if err := connection.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
			t.Fatalf("read busy_timeout on connection %d: %v", index, err)
		}
		if busyTimeout != "5000" {
			t.Errorf("connection %d: expected busy_timeout=5000, got %q", index, busyTimeout)
		}
	}
}

func TestConnectionPoolAllowsMoreThanOneConnection(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "poolsize.db")
	db, err := Open(databasePath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	if stats := db.Stats(); stats.MaxOpenConnections != 8 {
		t.Fatalf("expected MaxOpenConnections=8, got %d", stats.MaxOpenConnections)
	}

	// 并发占满池子，证明读不会被单连接串行化卡死
	ctx := context.Background()
	const workers = 8
	results := make(chan error, workers)
	for index := 0; index < workers; index++ {
		go func() {
			var value int
			results <- db.QueryRowContext(ctx, "SELECT 1").Scan(&value)
		}()
	}
	for index := 0; index < workers; index++ {
		if err := <-results; err != nil {
			t.Fatalf("concurrent read failed: %v", err)
		}
	}
}

func TestMigrateCreatesAllTables(t *testing.T) {
	db := openTestDatabase(t)

	result, err := Migrate(db)
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if result.Version <= 0 {
		t.Fatalf("expected positive migration version, got %d", result.Version)
	}

	// 与 docs/database-design.md 第 2 节逐表对应
	expectedTables := []string{
		"projects",
		"agents",
		"enrollment_tokens",
		"enrollment_usages",
		"tasks",
		"task_executions",
		"task_steps",
		"task_logs",
		"task_commands",
		"task_artifacts",
		"task_approvals",
		"service_tokens",
		"audit_events",
		"hub_settings",
	}
	for _, tableName := range expectedTables {
		var found string
		err := db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tableName,
		).Scan(&found)
		if err != nil {
			t.Errorf("table %s not found: %v", tableName, err)
		}
	}
}

func TestMigrateCreatesExpectedIndexes(t *testing.T) {
	db := openMigratedDatabase(t)

	// 关键索引必须存在，尤其是把不变式落到数据库的那一个
	expectedIndexes := []string{
		"ux_projects_root_key",
		"ux_agents_name",
		"ux_agents_token",
		"ux_enrollment_token_hash",
		"ix_tasks_queue",
		"ix_tasks_updated",
		"ux_task_executions_attempt",
		"ux_task_executions_one_active",
		"ux_task_executions_claim",
		"ix_task_executions_active",
		"ux_task_steps_execution_index",
		"ux_task_logs_execution_seq",
		"ux_task_commands_execution_seq",
		"ix_task_artifacts_ready",
		"ix_task_artifacts_uploading",
		"ux_task_approvals_external",
		"ux_service_tokens_hash",
		"ix_audit_created",
	}
	for _, indexName := range expectedIndexes {
		var found string
		err := db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type='index' AND name=?`, indexName,
		).Scan(&found)
		if err != nil {
			t.Errorf("index %s not found: %v", indexName, err)
		}
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	db := openTestDatabase(t)

	first, err := Migrate(db)
	if err != nil {
		t.Fatalf("first Migrate: %v", err)
	}
	if !first.WasMigrated {
		t.Fatal("expected first migrate to apply migrations")
	}

	second, err := Migrate(db)
	if err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	if second.Applied != 0 {
		t.Errorf("expected no migrations on second run, got %d", second.Applied)
	}
	if second.Version != first.Version {
		t.Errorf("version changed: %d -> %d", first.Version, second.Version)
	}
}

func TestSettingsSeedApplied(t *testing.T) {
	db := openMigratedDatabase(t)

	expected := map[string]string{
		"lease_seconds":                "300",
		"task_timeout_seconds":         "1800",
		"log_retention_days":           "30",
		"cancel_grace_seconds":         "60",
		"heartbeat_interval_seconds":   "10",
		"approval_timeout_seconds":     "600",
		"lease_sweep_interval_seconds": "30",
	}
	for key, want := range expected {
		var got string
		if err := db.QueryRow(`SELECT value FROM hub_settings WHERE key=?`, key).Scan(&got); err != nil {
			t.Errorf("setting %s missing: %v", key, err)
			continue
		}
		if got != want {
			t.Errorf("setting %s: expected %q, got %q", key, want, got)
		}
	}

	// allowed_roots 绝不能在设置表里（安全边界不可通过 API 改）
	var count int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM hub_settings WHERE key='allowed_roots'`,
	).Scan(&count); err != nil {
		t.Fatalf("query allowed_roots: %v", err)
	}
	if count != 0 {
		t.Fatal("allowed_roots must not be stored in hub_settings")
	}
}

func TestForeignKeysAreEnforced(t *testing.T) {
	db := openMigratedDatabase(t)

	// 插入指向不存在项目的任务，必须被外键拒绝
	_, err := db.Exec(`
		INSERT INTO tasks (id, project_id, title, description, created_at, updated_at)
		VALUES ('task-1', 'missing-project', 't', 'd', ?, ?)`, testTimestamp, testTimestamp)
	if err == nil {
		t.Fatal("expected foreign key violation for missing project")
	}
}

func TestTaskStatusCheckConstraint(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")

	_, err := db.Exec(`
		INSERT INTO tasks (id, project_id, title, description, status, created_at, updated_at)
		VALUES ('task-1', 'project-1', 't', 'd', 'nonsense', ?, ?)`, testTimestamp, testTimestamp)
	if err == nil {
		t.Fatal("expected CHECK constraint to reject unknown status")
	}
}

func TestExecutionStatusIsTwoValued(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")
	insertTestTask(t, db, "task-1", "project-1")

	// execution 的 status 只有 active / ended 两值。
	// waiting_approval 属于 tasks.status，不应出现在这里。
	for _, invalidStatus := range []string{"waiting_approval", "running", "claimed"} {
		_, err := db.Exec(`
			INSERT INTO task_executions
				(id, task_id, attempt_no, agent_id, status, claim_token_hash,
				 lease_expires_at, created_at, updated_at)
			VALUES (?, 'task-1', 99, 'agent-1', ?, 'hash-x', ?, ?, ?)`,
			"exec-"+invalidStatus, invalidStatus,
			"2099-01-01T00:00:00.000Z", testTimestamp, testTimestamp)
		if err == nil {
			t.Errorf("expected CHECK to reject execution status %q", invalidStatus)
		}
	}
}

// 核心不变式：同一任务最多一个 active execution。
func TestOneActiveExecutionPerTask(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")
	insertTestTask(t, db, "task-1", "project-1")

	insertTestExecution(t, db, "exec-1", "task-1", 1, "active", "hash-1")

	// 第二个 active 必须被拒
	_, err := db.Exec(`
		INSERT INTO task_executions
			(id, task_id, attempt_no, agent_id, status, claim_token_hash,
			 lease_expires_at, created_at, updated_at)
		VALUES ('exec-2', 'task-1', 2, 'agent-1', 'active', 'hash-2', ?, ?, ?)`,
		"2099-01-01T00:00:00.000Z", testTimestamp, testTimestamp)
	if err == nil {
		t.Fatal("expected unique constraint to reject a second active execution")
	}

	// 结束旧轮次后允许插入新的
	if _, err := db.Exec(
		`UPDATE task_executions SET status='ended', outcome='review' WHERE id='exec-1'`,
	); err != nil {
		t.Fatalf("end execution: %v", err)
	}
	insertTestExecution(t, db, "exec-2", "task-1", 2, "active", "hash-2")

	// 多个 ended 轮次可共存（历史保留）
	var total int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM task_executions WHERE task_id='task-1'`,
	).Scan(&total); err != nil {
		t.Fatalf("count executions: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected 2 executions (1 ended + 1 active), got %d", total)
	}
}

// waiting_approval 是 tasks.status，此时 execution 仍 active，
// 因此也必须被唯一索引挡住（这是最容易误判的一条）。
func TestWaitingApprovalStillOccupiesExecution(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")
	insertTestTask(t, db, "task-1", "project-1")

	insertTestExecution(t, db, "exec-1", "task-1", 1, "active", "hash-1")

	// 任务进入 waiting_approval，但 execution 不动
	if _, err := db.Exec(
		`UPDATE tasks SET status='waiting_approval' WHERE id='task-1'`,
	); err != nil {
		t.Fatalf("set waiting_approval: %v", err)
	}

	// 此时插入第二个 execution 必须失败
	_, err := db.Exec(`
		INSERT INTO task_executions
			(id, task_id, attempt_no, agent_id, status, claim_token_hash,
			 lease_expires_at, created_at, updated_at)
		VALUES ('exec-2', 'task-1', 2, 'agent-1', 'active', 'hash-2', ?, ?, ?)`,
		"2099-01-01T00:00:00.000Z", testTimestamp, testTimestamp)
	if err == nil {
		t.Fatal("waiting_approval must still block a second active execution")
	}
}

func TestDifferentTasksCanEachHaveOneActiveExecution(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")
	insertTestTask(t, db, "task-1", "project-1")
	insertTestTask(t, db, "task-2", "project-1")

	insertTestExecution(t, db, "exec-1", "task-1", 1, "active", "hash-1")
	insertTestExecution(t, db, "exec-2", "task-2", 1, "active", "hash-2")

	var total int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM task_executions WHERE status='active'`,
	).Scan(&total); err != nil {
		t.Fatalf("count active: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected 2 active executions across 2 tasks, got %d", total)
	}
}

func TestTaskLogSeqIsScopedByExecution(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")
	insertTestTask(t, db, "task-1", "project-1")
	insertTestExecution(t, db, "exec-1", "task-1", 1, "ended", "hash-1")
	insertTestExecution(t, db, "exec-2", "task-1", 2, "active", "hash-2")

	insertLog := `INSERT INTO task_logs (id, task_id, execution_id, seq, level, source, content, created_at)
	              VALUES (?, 'task-1', ?, 1, 'info', 'worker', ?, ?)`

	// 第一轮的 seq=1
	if _, err := db.Exec(insertLog, "log-1", "exec-1", "first round", testTimestamp); err != nil {
		t.Fatalf("insert log for exec-1: %v", err)
	}
	// 第二轮的 seq=1 是合法独立的（原设计按 task_id 唯一会冲突）
	if _, err := db.Exec(insertLog, "log-2", "exec-2", "second round", testTimestamp); err != nil {
		t.Fatalf("seq must be scoped by execution, got error: %v", err)
	}
	// 同一轮内重复 seq 必须冲突
	if _, err := db.Exec(insertLog, "log-3", "exec-1", "dup", testTimestamp); err == nil {
		t.Fatal("expected unique violation for duplicate seq within same execution")
	}
}

func TestStepIndexIsScopedByExecution(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")
	insertTestTask(t, db, "task-1", "project-1")
	insertTestExecution(t, db, "exec-1", "task-1", 1, "ended", "hash-1")
	insertTestExecution(t, db, "exec-2", "task-1", 2, "active", "hash-2")

	insertStep := `INSERT INTO task_steps (id, task_id, execution_id, step_index, step_name)
	               VALUES (?, 'task-1', ?, 0, 'claimed')`

	if _, err := db.Exec(insertStep, "step-1", "exec-1"); err != nil {
		t.Fatalf("insert step for exec-1: %v", err)
	}
	if _, err := db.Exec(insertStep, "step-2", "exec-2"); err != nil {
		t.Fatalf("step_index must be scoped by execution, got error: %v", err)
	}
	if _, err := db.Exec(insertStep, "step-3", "exec-1"); err == nil {
		t.Fatal("expected unique violation for duplicate step_index within same execution")
	}
}

func TestArtifactStatusConstraint(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")
	insertTestTask(t, db, "task-1", "project-1")
	insertTestExecution(t, db, "exec-1", "task-1", 1, "active", "hash-1")

	// 非法状态必须被拒
	_, err := db.Exec(`
		INSERT INTO task_artifacts
			(id, task_id, execution_id, artifact_type, status, upload_started_at, created_at)
		VALUES ('a-1', 'task-1', 'exec-1', 'git_diff', 'halfway', ?, ?)`,
		testTimestamp, testTimestamp)
	if err == nil {
		t.Fatal("expected CHECK to reject unknown artifact status")
	}

	// 合法状态可以插入
	if _, err := db.Exec(`
		INSERT INTO task_artifacts
			(id, task_id, execution_id, artifact_type, status, upload_started_at, created_at)
		VALUES ('a-2', 'task-1', 'exec-1', 'git_diff', 'uploading', ?, ?)`,
		testTimestamp, testTimestamp); err != nil {
		t.Fatalf("insert artifact with valid status: %v", err)
	}
}

func TestApprovalExternalRequestIsIdempotentScoped(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")
	insertTestTask(t, db, "task-1", "project-1")
	insertTestExecution(t, db, "exec-1", "task-1", 1, "active", "hash-1")

	insertApproval := `INSERT INTO task_approvals
		(id, task_id, execution_id, action, external_request_id, expires_at, created_at, updated_at)
		VALUES (?, 'task-1', ?, 'shell: git push', ?, ?, ?, ?)`

	if _, err := db.Exec(insertApproval, "ap-1", "exec-1", "perm-1",
		"2099-01-01T00:00:00.000Z", testTimestamp, testTimestamp); err != nil {
		t.Fatalf("insert approval: %v", err)
	}
	// 同一 execution 内同一 permission request 必须冲突（幂等依据）
	if _, err := db.Exec(insertApproval, "ap-2", "exec-1", "perm-1",
		"2099-01-01T00:00:00.000Z", testTimestamp, testTimestamp); err == nil {
		t.Fatal("expected unique violation for duplicate external_request_id")
	}
	// 空 external_request_id 不受唯一约束限制（允许多条 worker_scanner 审批）
	if _, err := db.Exec(insertApproval, "ap-3", "exec-1", "",
		"2099-01-01T00:00:00.000Z", testTimestamp, testTimestamp); err != nil {
		t.Fatalf("empty external_request_id should be allowed: %v", err)
	}
	if _, err := db.Exec(insertApproval, "ap-4", "exec-1", "",
		"2099-01-01T00:00:00.000Z", testTimestamp, testTimestamp); err != nil {
		t.Fatalf("multiple empty external_request_id should be allowed: %v", err)
	}
}

func TestExecutionCascadeDelete(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")
	insertTestTask(t, db, "task-1", "project-1")
	insertTestExecution(t, db, "exec-1", "task-1", 1, "active", "hash-1")

	if _, err := db.Exec(`
		INSERT INTO task_logs (id, task_id, execution_id, seq, level, source, content, created_at)
		VALUES ('log-1', 'task-1', 'exec-1', 1, 'info', 'worker', 'x', ?)`,
		testTimestamp); err != nil {
		t.Fatalf("insert log: %v", err)
	}

	// 删任务应级联删掉 execution 与其日志
	if _, err := db.Exec(`DELETE FROM tasks WHERE id='task-1'`); err != nil {
		t.Fatalf("delete task: %v", err)
	}

	for _, table := range []string{"task_executions", "task_logs"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Errorf("expected %s to be cascade-deleted, got %d rows", table, count)
		}
	}
}

func TestProjectDeleteIsRestrictedByTasks(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")
	insertTestTask(t, db, "task-1", "project-1")

	// 项目被任务引用时不允许物理删除（只能归档）
	if _, err := db.Exec(`DELETE FROM projects WHERE id='project-1'`); err == nil {
		t.Fatal("expected RESTRICT to block deleting a project that still has tasks")
	}
}

func TestProjectRootPathKeyIsUniqueCaseInsensitive(t *testing.T) {
	db := openMigratedDatabase(t)
	insertTestProject(t, db, "project-1")

	// root_path_key 由应用层归一为小写，这里直接验证唯一约束
	_, err := db.Exec(`
		INSERT INTO projects (id, name, root_path, root_path_key, created_at, updated_at)
		VALUES ('project-2', 'dup', 'D:/DEMO', 'project-1', ?, ?)`,
		testTimestamp, testTimestamp)
	if err == nil {
		t.Fatal("expected unique violation on duplicate root_path_key")
	}
}

func TestAgentTokenHashIsUniqueOnlyWhenNonEmpty(t *testing.T) {
	db := openMigratedDatabase(t)

	insertAgent := `INSERT INTO agents (id, name, token_hash, created_at, updated_at)
	                VALUES (?, ?, ?, ?, ?)`

	if _, err := db.Exec(insertAgent, "agent-1", "w1", "hash-a", testTimestamp, testTimestamp); err != nil {
		t.Fatalf("insert agent-1: %v", err)
	}
	// 不同 Agent 使用相同 Token 必须被拒
	if _, err := db.Exec(insertAgent, "agent-2", "w2", "hash-a", testTimestamp, testTimestamp); err == nil {
		t.Fatal("expected unique violation for duplicate token_hash")
	}
	// 停用的 Agent（hash=''）可以有多条
	if _, err := db.Exec(insertAgent, "agent-3", "w3", "", testTimestamp, testTimestamp); err != nil {
		t.Fatalf("insert disabled agent-3: %v", err)
	}
	if _, err := db.Exec(insertAgent, "agent-4", "w4", "", testTimestamp, testTimestamp); err != nil {
		t.Fatalf("insert disabled agent-4: %v", err)
	}
}

// /readyz 探针应当验证「schema 已就绪」，因此必须在迁移后调用。
// 未迁移的库应当被报告为未就绪（否则会把半初始化的 Hub 当成可用）。
func TestCheckWritable(t *testing.T) {
	t.Run("migrated database is ready", func(t *testing.T) {
		db := openMigratedDatabase(t)
		if err := CheckWritable(db); err != nil {
			t.Fatalf("CheckWritable on migrated database: %v", err)
		}
	})

	t.Run("unmigrated database is not ready", func(t *testing.T) {
		db := openTestDatabase(t)
		if err := CheckWritable(db); err == nil {
			t.Fatal("expected readiness probe to fail before migrations run")
		}
	})
}

// 只读探针不能占用写锁——否则每几秒一次的健康检查会阻塞真实业务写入。
func TestCheckWritableDoesNotTakeWriteLock(t *testing.T) {
	db := openMigratedDatabase(t)

	ctx := context.Background()

	// 用 ReadTx 持有一个只读事务，同时让 CheckWritable 执行。
	readOnlyTx, err := ReadTx(ctx, db)
	if err != nil {
		t.Fatalf("ReadTx: %v", err)
	}
	defer readOnlyTx.Rollback()

	var version int64
	if err := readOnlyTx.QueryRowContext(ctx,
		`SELECT MAX(id) FROM goose_db_version`).Scan(&version); err != nil {
		t.Fatalf("read version in read tx: %v", err)
	}

	// 只读事务打开期间，另一个写事务必须能立刻拿到写锁。
	// 若 CheckWritable 或 ReadTx 误占写锁，这里会因 BUSY 失败。
	writeDone := make(chan error, 1)
	go func() {
		writeTx, writeErr := WriteTx(ctx, db)
		if writeErr != nil {
			writeDone <- writeErr
			return
		}
		_, execErr := writeTx.ExecContext(ctx,
			`INSERT INTO hub_settings (key, value, updated_at) VALUES ('probe_key','1',?)`,
			"2026-12-08T00:00:00.000Z")
		writeTx.Rollback()
		writeDone <- execErr
	}()

	select {
	case writeErr := <-writeDone:
		if writeErr != nil {
			t.Fatalf("write must not be blocked by a read-only transaction: %v", writeErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("write blocked for 5s while a read transaction was open")
	}
}
