// Package domain 提供各领域包共用的基础类型：时间格式、ID 生成、错误定义。
//
// 单独成包而不是散在各处，是为了保证「时间格式只此一处」——
// RFC3339Nano 会裁掉末尾的 0，导致 ...15.9Z 与 ...15.900Z 混存，
// 破坏 updated_since 游标的字符串比较。
package domain

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// TimeLayout 是全局唯一的时间格式：UTC + RFC3339 + 固定三位毫秒 + Z 结尾。
//
// 不要用 time.RFC3339Nano。
const TimeLayout = "2006-01-02T15:04:05.000Z07:00"

// FormatTime 把时间转成统一存储格式。
func FormatTime(value time.Time) string {
	return value.UTC().Format(TimeLayout)
}

// NowText 返回当前时刻的存储格式。
func NowText() string {
	return FormatTime(time.Now())
}

// ParseTime 解析存储格式的时间。同时接受无毫秒的写法（兼容读到的旧值）。
func ParseTime(value string) (time.Time, error) {
	parsed, err := time.Parse(TimeLayout, value)
	if err == nil {
		return parsed.UTC(), nil
	}
	fallback, fallbackErr := time.Parse(time.RFC3339, value)
	if fallbackErr != nil {
		return time.Time{}, err
	}
	return fallback.UTC(), nil
}

// NewID 生成 UUIDv7（时间有序）字符串。
//
// UUIDv7 前 48 位是毫秒时间戳，因此按 id 排序近似按创建时间排序，
// 作为 (updated_at, id) 游标的次序键时有实际意义。
func NewID() string {
	id, err := uuid.NewV7()
	if err != nil {
		// NewV7 只在 crypto/rand 完全不可用时失败，那属于环境级故障。
		panic("generate uuidv7: " + err.Error())
	}
	return id.String()
}

// 领域错误。handler 层按这些值映射 HTTP 状态码，不解析错误字符串。
var (
	// ErrNotFound 表示资源不存在。
	ErrNotFound = errors.New("resource not found")

	// ErrInvalidTransition 表示状态机不允许该流转。
	ErrInvalidTransition = errors.New("invalid state transition")

	// ErrLeaseExpired 表示 execution 的租约已过期。
	ErrLeaseExpired = errors.New("execution lease expired")

	// ErrExecutionEnded 表示该执行轮次已结束（旧轮次的迟到上报）。
	ErrExecutionEnded = errors.New("execution already ended")

	// ErrExecutionMismatch 表示上报的 execution 不是任务当前轮次。
	ErrExecutionMismatch = errors.New("execution does not belong to current attempt")

	// ErrNotLeaseHolder 表示 claim token 与 execution 记录不匹配。
	ErrNotLeaseHolder = errors.New("claim token does not match execution")

	// ErrTokenRevoked 表示 Agent 已停用或 Token 已失效。
	ErrTokenRevoked = errors.New("agent token revoked")

	// ErrNoTaskAvailable 表示当前没有可领取的任务（不是错误，用于流程控制）。
	ErrNoTaskAvailable = errors.New("no task available to claim")

	// ErrDuplicateActiveExecution 表示违反「同一任务最多一个活跃轮次」。
	// 出现它说明代码某条路径漏了 EndExecution，属于 bug，需要人工排查。
	ErrDuplicateActiveExecution = errors.New("task already has an active execution")

	// ErrCancelRequested 表示任务已请求取消，不能再继续正常流转。
	ErrCancelRequested = errors.New("task cancellation requested")
)
