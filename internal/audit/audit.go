// Package audit 提供不可变审计事件的写入。
//
// 设计约束（docs/security-design.md 第 9 节）：
//   - append-only：只有 INSERT，没有 UPDATE/DELETE
//   - 必须与业务状态变更处于同一个写事务，审计失败则业务回滚
//   - details 只放结构化、非敏感数据；Token / 密码 / 完整命令不得写入
//
// audit_events.seq 没有 AUTOINCREMENT，也没有唯一索引。这里用
// SELECT MAX(seq)+1 生成；调用方必须处于 WriteTx(BEGIN IMMEDIATE)，
// 写事务串行化保证序号不重复。
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

// Event 是一条待写入的审计事件。
type Event struct {
	Action      string
	Actor       string
	TargetType  string
	TargetID    string
	TaskID      string
	ExecutionID string
	Details     map[string]any
}

// InsertTx 在调用方事务内写入一条审计事件。
func InsertTx(ctx context.Context, tx *sql.Tx, event Event, now time.Time) error {
	var nextSeq int
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) + 1 FROM audit_events`).Scan(&nextSeq); err != nil {
		return fmt.Errorf("allocate audit seq for %s: %w", event.Action, err)
	}

	detailsJSON := "{}"
	if len(event.Details) > 0 {
		encoded, err := json.Marshal(event.Details)
		if err != nil {
			return fmt.Errorf("encode audit details for %s: %w", event.Action, err)
		}
		detailsJSON = string(encoded)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO audit_events
			(id, seq, action, actor, target_type, target_id,
			 task_id, execution_id, details_json, request_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?)`,
		domain.NewID(), nextSeq, event.Action, event.Actor,
		event.TargetType, event.TargetID,
		event.TaskID, event.ExecutionID, detailsJSON,
		domain.FormatTime(now)); err != nil {
		return fmt.Errorf("insert audit event %s: %w", event.Action, err)
	}
	return nil
}
