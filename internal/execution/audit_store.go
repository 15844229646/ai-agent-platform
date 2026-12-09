package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
)

// auditEventInput 是一条写入 audit_events 的不可变事件。
//
// Details 必须是可安全落库的结构化数据：不得包含 Token、密码、
// 模型密钥或完整敏感命令内容。
type auditEventInput struct {
	Action      string
	Actor       string
	TargetType  string
	TargetID    string
	TaskID      string
	ExecutionID string
	Details     map[string]any
}

// insertAuditEvent 在调用方事务内写入一条审计事件。
//
// audit_events.seq 没有 AUTOINCREMENT，也没有唯一索引；这里用
// SELECT MAX(seq)+1 生成。调用方必须处于 WriteTx(BEGIN IMMEDIATE)，
// 写事务串行化保证了序号不重复。
//
// 审计写入失败会让整个事务回滚，业务状态不会单方面提交。
func insertAuditEvent(ctx context.Context, tx *sql.Tx, event auditEventInput, now time.Time) error {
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
