package execution

import (
	"context"
	"database/sql"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/audit"
)

// auditEventInput 与共享审计包的事件结构保持同一形状。
// 类型别名让现有调用点无需改动。
type auditEventInput = audit.Event

// insertAuditEvent 在调用方事务内写入审计事件（复用 internal/audit）。
func insertAuditEvent(ctx context.Context, tx *sql.Tx, event auditEventInput, now time.Time) error {
	return audit.InsertTx(ctx, tx, event, now)
}
