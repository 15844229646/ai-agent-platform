package execution

import (
	"strings"
)

// isUniqueViolation 判断错误是否为 SQLite 唯一约束冲突。
//
// modernc 的错误信息形如：
//
//	constraint failed: UNIQUE constraint failed: task_executions.task_id (2067)
//
// 用字符串匹配而不是错误码，是因为 modernc 目前没有导出结构化的错误类型。
// 这里的判断只用于把「可预期的不变式冲突」翻译成领域错误，不用于控制业务逻辑。
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique constraint failed") ||
		strings.Contains(message, "constraint failed: unique")
}
