// Package execution 实现执行轮次的存储与状态流转。
//
// 职责：
//   - 创建/结束 execution
//   - 租约续期与过期回收
//   - claim_token 语义（只存哈希）
//
// 不负责：
//   - 判断任务业务成败（由调用方根据 Worker 上报决定）
//   - 启动进程、读写项目文件（那是 Worker 的事）
//
// 事务纪律（docs/database-design.md 1.1）：
//   - 所有跨多表的写操作都在一个事务内完成
//   - 事务内只使用 tx，绝不混用 db（否则连接池耗尽会死锁）
//   - 事件发布必须在 Commit 之后
package execution

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

// Status 是 execution 状态。只有两个值。
//
// 注意：tasks.status 才有 8 个值（含 waiting_approval）。
// execution 只回答「这一轮是否还开着」。
type Status string

const (
	StatusActive Status = "active"
	StatusEnded  Status = "ended"
)

// Outcome 是该轮结束时记录的结果，空串表示尚未结束。
type Outcome string

const (
	OutcomeNone      Outcome = ""
	OutcomeReview    Outcome = "review"
	OutcomeFailed    Outcome = "failed"
	OutcomeCancelled Outcome = "cancelled"
	OutcomeAbandoned Outcome = "abandoned"
)

// Record 是 task_executions 的一行。
type Record struct {
	ID             string
	TaskID         string
	AttemptNo      int
	AgentID        string
	Status         Status
	Outcome        Outcome
	ClaimTokenHash string
	Model          string
	LeaseExpiresAt time.Time
	StartedAt      *time.Time
	HeartbeatAt    *time.Time
	EndedAt        *time.Time
	EndReason      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// IsActive 判断该轮是否仍开着。
func (record Record) IsActive() bool { return record.Status == StatusActive }

// Store 封装 task_executions 的读写。
//
// 所有方法都要求调用方明确传入 *sql.Tx 或 *sql.DB：
// 写操作传 tx，只读查询传 db。这样签名本身就防止了「事务内误用 db」。
type Store struct {
	db *sql.DB
}

// NewStore 创建存储。
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

const recordColumns = `
	id, task_id, attempt_no, agent_id, status, outcome,
	claim_token_hash, model, lease_expires_at,
	started_at, heartbeat_at, ended_at, end_reason,
	created_at, updated_at`

// scanRecord 把一行扫进 Record。
func scanRecord(scanner interface {
	Scan(dest ...any) error
}) (Record, error) {
	var record Record
	var status, outcome string
	var leaseExpiresAt, createdAt, updatedAt string
	var startedAt, heartbeatAt, endedAt sql.NullString

	err := scanner.Scan(
		&record.ID, &record.TaskID, &record.AttemptNo, &record.AgentID,
		&status, &outcome, &record.ClaimTokenHash, &record.Model, &leaseExpiresAt,
		&startedAt, &heartbeatAt, &endedAt, &record.EndReason,
		&createdAt, &updatedAt,
	)
	if err != nil {
		return Record{}, err
	}

	record.Status = Status(status)
	record.Outcome = Outcome(outcome)

	if record.LeaseExpiresAt, err = domain.ParseTime(leaseExpiresAt); err != nil {
		return Record{}, fmt.Errorf("parse lease_expires_at: %w", err)
	}
	if record.CreatedAt, err = domain.ParseTime(createdAt); err != nil {
		return Record{}, fmt.Errorf("parse created_at: %w", err)
	}
	if record.UpdatedAt, err = domain.ParseTime(updatedAt); err != nil {
		return Record{}, fmt.Errorf("parse updated_at: %w", err)
	}

	if record.StartedAt, err = nullableTime(startedAt); err != nil {
		return Record{}, fmt.Errorf("parse started_at: %w", err)
	}
	if record.HeartbeatAt, err = nullableTime(heartbeatAt); err != nil {
		return Record{}, fmt.Errorf("parse heartbeat_at: %w", err)
	}
	if record.EndedAt, err = nullableTime(endedAt); err != nil {
		return Record{}, fmt.Errorf("parse ended_at: %w", err)
	}

	return record, nil
}

func nullableTime(value sql.NullString) (*time.Time, error) {
	if !value.Valid || value.String == "" {
		return nil, nil
	}
	parsed, err := domain.ParseTime(value.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// FindActiveByTask 返回该任务当前活跃的 execution。
//
// 用 db（只读）；如果需要与其他写操作放在同一事务，调用方应改用
// 事务内联查询而不是此方法。
func (store *Store) FindActiveByTask(ctx context.Context, taskID string) (*Record, error) {
	row := store.db.QueryRowContext(ctx, `
		SELECT `+recordColumns+`
		  FROM task_executions
		 WHERE task_id = ? AND status = 'active'`, taskID)

	record, err := scanRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find active execution for task %s: %w", taskID, err)
	}
	return &record, nil
}

// FindByID 按主键读取。
func (store *Store) FindByID(ctx context.Context, executionID string) (*Record, error) {
	return store.findByID(ctx, store.db, executionID)
}

// FindByIDTx 在事务内按主键读取。
func (store *Store) FindByIDTx(
	ctx context.Context, tx *sql.Tx, executionID string,
) (*Record, error) {
	return store.findByID(ctx, tx, executionID)
}

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (store *Store) findByID(
	ctx context.Context, queryer rowQueryer, executionID string,
) (*Record, error) {
	row := queryer.QueryRowContext(ctx, `
		SELECT `+recordColumns+` FROM task_executions WHERE id = ?`, executionID)

	record, err := scanRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: execution %s", domain.ErrNotFound, executionID)
	}
	if err != nil {
		return nil, fmt.Errorf("find execution %s: %w", executionID, err)
	}
	return &record, nil
}

// rowsQueryer 抽象「多行查询」的执行者，让同一段查询可用于 *sql.DB 与 ReadTx。
type rowsQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// ListByTask 返回该任务的全部轮次，按 attempt_no 升序（历史顺序）。
func (store *Store) ListByTask(ctx context.Context, taskID string) ([]Record, error) {
	return listExecutionsByTask(ctx, store.db, taskID)
}

// ListByTaskTx 在只读事务内返回该任务的全部轮次。
//
// 任务详情需要「任务 + 执行记录」一致快照时使用，避免两次查询之间
// 出现新的执行轮次导致响应自相矛盾。
func (store *Store) ListByTaskTx(
	ctx context.Context, tx *sql.Tx, taskID string,
) ([]Record, error) {
	return listExecutionsByTask(ctx, tx, taskID)
}

func listExecutionsByTask(
	ctx context.Context, queryer rowsQueryer, taskID string,
) ([]Record, error) {
	rows, err := queryer.QueryContext(ctx, `
		SELECT `+recordColumns+`
		  FROM task_executions
		 WHERE task_id = ?
		 ORDER BY attempt_no ASC`, taskID)
	if err != nil {
		return nil, fmt.Errorf("list executions for task %s: %w", taskID, err)
	}
	defer rows.Close()

	records := make([]Record, 0, 4)
	for rows.Next() {
		record, err := scanRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("scan execution row: %w", err)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate executions: %w", err)
	}
	return records, nil
}

// ListExpired 返回租约已过期且仍 active 的 execution，供回收任务使用。
//
// 只读，用 db。回收时的实际状态变更由 caller 开事务完成。
func (store *Store) ListExpired(ctx context.Context, now time.Time, limit int) ([]Record, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := store.db.QueryContext(ctx, `
		SELECT `+recordColumns+`
		  FROM task_executions
		 WHERE status = 'active' AND lease_expires_at <= ?
		 ORDER BY lease_expires_at ASC
		 LIMIT ?`, domain.FormatTime(now), limit)
	if err != nil {
		return nil, fmt.Errorf("list expired executions: %w", err)
	}
	defer rows.Close()

	records := make([]Record, 0, limit)
	for rows.Next() {
		record, err := scanRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("scan expired execution: %w", err)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expired executions: %w", err)
	}
	return records, nil
}

// ---------------------------------------------------------------------------
// 事务内使用的操作：全部接收 tx
// ---------------------------------------------------------------------------

// Insert 在事务内创建一条 execution。
//
// claimTokenHash 是 SHA-256(明文 claim token)，明文永不入库。
func (store *Store) Insert(ctx context.Context, tx *sql.Tx, record Record) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_executions
			(id, task_id, attempt_no, agent_id, status, outcome,
			 claim_token_hash, model, lease_expires_at,
			 created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		record.ID, record.TaskID, record.AttemptNo, record.AgentID,
		string(record.Status), string(record.Outcome),
		record.ClaimTokenHash, record.Model,
		domain.FormatTime(record.LeaseExpiresAt),
		domain.FormatTime(record.CreatedAt), domain.FormatTime(record.UpdatedAt),
	)
	if err != nil {
		// 部分唯一索引触发说明有代码路径漏了 EndExecution，属于 bug
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: task %s attempt %d",
				domain.ErrDuplicateActiveExecution, record.TaskID, record.AttemptNo)
		}
		return fmt.Errorf("insert execution for task %s: %w", record.TaskID, err)
	}
	return nil
}

// End 在事务内结束一个轮次。
//
// 条件 status='active'：已结束的轮次不会被二次结束（幂等，返回 ErrExecutionEnded）。
// 所有离开「占用执行权」状态的路径都必须调用它。
func (store *Store) End(
	ctx context.Context, tx *sql.Tx,
	executionID string, outcome Outcome, reason string, now time.Time,
) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE task_executions
		   SET status = 'ended', outcome = ?, ended_at = ?,
		       end_reason = ?, updated_at = ?
		 WHERE id = ? AND status = 'active'`,
		string(outcome), domain.FormatTime(now), reason, domain.FormatTime(now), executionID)
	if err != nil {
		return fmt.Errorf("end execution %s: %w", executionID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("end execution rows: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s", domain.ErrExecutionEnded, executionID)
	}
	return nil
}

// MarkStarted 在事务内记录该轮首次进入 running 的时刻。
func (store *Store) MarkStarted(ctx context.Context, tx *sql.Tx, executionID string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE task_executions
		   SET started_at = COALESCE(started_at, ?),
		       heartbeat_at = ?,
		       updated_at = ?
		 WHERE id = ? AND status = 'active'`,
		domain.FormatTime(now), domain.FormatTime(now), domain.FormatTime(now), executionID)
	if err != nil {
		return fmt.Errorf("mark execution %s started: %w", executionID, err)
	}
	return nil
}

// Renew 在事务内续租。
//
// 三项校验必须同时成立，任一不满足即拒绝：
//   - status='active'（已结束的轮次不能被复活）
//   - claim_token_hash 匹配（防止旧持有者续租）
//   - lease_expires_at > now（已过期就是过期，不能靠续租抢回）
func (store *Store) Renew(
	ctx context.Context, tx *sql.Tx,
	executionID, claimTokenHash string, newLeaseExpiry, now time.Time,
) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE task_executions
		   SET lease_expires_at = ?, heartbeat_at = ?, updated_at = ?
		 WHERE id = ?
		   AND status = 'active'
		   AND claim_token_hash = ?
		   AND lease_expires_at > ?`,
		domain.FormatTime(newLeaseExpiry), domain.FormatTime(now), domain.FormatTime(now),
		executionID, claimTokenHash, domain.FormatTime(now))
	if err != nil {
		return fmt.Errorf("renew lease for execution %s: %w", executionID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("renew lease rows: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s", domain.ErrLeaseExpired, executionID)
	}
	return nil
}

// VerifyClaimToken 在事务内校验「task_id + execution_id + claim token」三者归属一致。
//
// 三个参数缺一不可：
//   - taskID      ：调用方声称要操作的任务（来自请求路径）
//   - executionID ：调用方声称持有的执行轮次（来自请求体）
//   - claimTokenHash：本次领取时签发的凭据哈希
//
// 为什么必须校验 taskID（安全审查 P1）：
//
// 若只按 execution_id 查，则「task-1 的合法 token」可以结束 task-2 的轮次——
// 因为 task-2 也是 running，状态机（running → review）不会拦。
// 审计已实证此漏洞：`TestAuditCrossTaskSameStatus`。
//
// 归属校验必须是 SQL 条件的一部分，不能只在应用层比较：
// 否则「读出来再判断」会留下竞态窗口，且容易漏掉某个调用点。
//
// 错误语义（严格按此优先级，确保不泄漏信息）：
//
//  1. execution 不存在                     → ErrNotFound
//  2. claim token 不匹配                    → ErrNotLeaseHolder   ← 必须最先
//  3. execution 不属于该 task               → ErrExecutionMismatch
//  4. execution 已结束                      → ErrExecutionEnded
//  5. 租约已过期                            → ErrLeaseExpired
//
// 为什么 token 校验必须排在归属与状态之前（安全审查要求）：
//
// 若先查归属或状态，持有「任意一个错误 token」的攻击者就能做探测：
//
//	用错 token 试 execution E1
//	  → 返回 ErrExecutionMismatch ⇒ 得知 E1 存在且属于别的任务
//	  → 返回 ErrExecutionEnded    ⇒ 得知 E1 存在且已结束
//
// 这两种信息都不该给出去。token 是唯一的凭据，**在它被证明正确之前，
// 不能透露任何关于该 execution 的状态**。
//
// 因此顺序必须是：先证明「你知道这个 execution 的凭据」，
// 再告诉 ta「凭据对但目标不对」或「凭据对但已过期」。
//
// 注意：错误信息里只带 id，绝不带 token 或其哈希。
func (store *Store) VerifyClaimToken(
	ctx context.Context, tx *sql.Tx,
	taskID, executionID, claimTokenHash string, now time.Time,
) (*Record, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT `+recordColumns+`
		  FROM task_executions
		 WHERE id = ?
		   AND task_id = ?
		   AND status = 'active'
		   AND claim_token_hash = ?`,
		executionID, taskID, claimTokenHash)

	record, err := scanRecord(row)
	if err == nil {
		if !record.LeaseExpiresAt.After(now) {
			return nil, fmt.Errorf("%w: execution %s", domain.ErrLeaseExpired, executionID)
		}
		return &record, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("verify claim token for execution %s: %w", executionID, err)
	}

	// 未命中：探明原因。探明过程本身遵守「token 优先」的判定顺序。
	return nil, store.explainVerifyFailure(ctx, tx, taskID, executionID, claimTokenHash, now)
}

// explainVerifyFailure 在 VerifyClaimToken 未命中时判定具体原因。
//
// 判定顺序是本函数的安全核心：**token 未通过前不泄漏任何归属/状态信息**。
//
// 这个函数本身也是只读的，且始终在调用方的事务内执行，
// 因此它看到的状态与主查询一致（无 TOCTOU 窗口）。
func (store *Store) explainVerifyFailure(
	ctx context.Context, tx *sql.Tx,
	taskID, executionID, claimTokenHash string, now time.Time,
) error {
	var actualTaskID, status, storedHash, leaseExpiresAt string
	probeErr := tx.QueryRowContext(ctx, `
		SELECT task_id, status, claim_token_hash, lease_expires_at
		  FROM task_executions
		 WHERE id = ?`, executionID,
	).Scan(&actualTaskID, &status, &storedHash, &leaseExpiresAt)
	if errors.Is(probeErr, sql.ErrNoRows) {
		return fmt.Errorf("%w: execution %s", domain.ErrNotFound, executionID)
	}
	if probeErr != nil {
		return fmt.Errorf("probe execution %s: %w", executionID, probeErr)
	}

	// ── 第一步：凭据。必须最先，且用常量时间比较。
	//
	// 在此之前绝不返回 Mismatch / Ended / Expired 中的任何一个，
	// 否则错误 token 就成了一把「探针」。
	if !secureCompare(storedHash, claimTokenHash) {
		return fmt.Errorf("%w: execution %s", domain.ErrNotLeaseHolder, executionID)
	}

	// ── 第二步：归属。只有 token 已证明正确，才告知「目标不对」。
	if actualTaskID != taskID {
		return fmt.Errorf("%w: execution %s does not belong to task %s",
			domain.ErrExecutionMismatch, executionID, taskID)
	}

	if status != string(StatusActive) {
		return fmt.Errorf("%w: execution %s", domain.ErrExecutionEnded, executionID)
	}

	// ── 第四步：到这里说明凭据与归属都正确，只剩租约过期。
	expiry, parseErr := domain.ParseTime(leaseExpiresAt)
	if parseErr != nil {
		return fmt.Errorf("parse lease_expires_at for %s: %w", executionID, parseErr)
	}
	if !expiry.After(now) {
		return fmt.Errorf("%w: execution %s", domain.ErrLeaseExpired, executionID)
	}

	// 理论上不可达：主查询与上述条件完全相同。
	return fmt.Errorf("%w: execution %s", domain.ErrNotFound, executionID)
}

// secureCompare 常量时间比较两个凭据哈希，避免通过响应时间推断匹配长度。
//
// 两个哈希都是 SHA-256 的十六进制串（固定 64 字符），长度不等说明
// 调用方传入的不是合法哈希，直接判不匹配。
func secureCompare(left, right string) bool {
	leftBytes := []byte(left)
	rightBytes := []byte(right)
	if len(leftBytes) != len(rightBytes) {
		return false
	}
	return subtle.ConstantTimeCompare(leftBytes, rightBytes) == 1
}
