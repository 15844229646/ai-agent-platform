// Package worker 实现 Worker 身份注册、配对、认证与生命周期。
//
// Worker 身份复用 agents 表：Claim 与 task_executions 已经以 agent_id
// 作为执行者身份，再建一张 workers 表会产生两套主键。这里只补齐
// platform / hostname / token_version 与一次性配对凭证。
package worker

import (
	"errors"
	"time"
)

// 列表分页与配对凭证生命周期。
const (
	DefaultListLimit = 50
	MaxListLimit     = 200

	// PairingTTL 是一次性配对凭证的有效期。
	PairingTTL = 5 * time.Minute

	// pairingTokenPrefix 便于在日志中识别配对凭证（日志中必须脱敏）。
	pairingTokenPrefix = "pair_"
)

// Status 是对外暴露的 Worker 生命周期状态。
//
// 数据库 agents.status 仍保留原有 online/busy/offline/disabled 语义；
// revoked 通过 token_revoked_at 是否为 NULL 派生。
type Status string

const (
	StatusActive   Status = "active"
	StatusDisabled Status = "disabled"
	StatusRevoked  Status = "revoked"
)

// Record 是 Worker 的公开信息（不含 token_hash）。
type Record struct {
	ID            string
	Name          string
	Platform      string
	Hostname      string
	DBStatus      string
	TokenVersion  int
	LastSeen      *time.Time
	TokenIssuedAt *time.Time
	RevokedAt     *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Status 返回派生后的生命周期状态。
func (record Record) Status() Status {
	if record.RevokedAt != nil {
		return StatusRevoked
	}
	if record.DBStatus == "disabled" {
		return StatusDisabled
	}
	return StatusActive
}

// AuthenticatedWorker 是认证中间件注入 context 的身份。
//
// ID 来自数据库按 Token 哈希查出的行，绝不是客户端自报。
type AuthenticatedWorker struct {
	ID           string
	Name         string
	Platform     string
	TokenVersion int
}

// 领域错误。HTTP 层按这些值映射 400/401/404/409/410。
var (
	// ErrWorkerNotFound 表示 Worker 不存在。
	ErrWorkerNotFound = errors.New("worker not found")
	// ErrWorkerNameTaken 表示 Worker 名称已被占用。
	ErrWorkerNameTaken = errors.New("worker name is already taken")
	// ErrWorkerRevoked 表示 Worker 已撤销（终态）。
	ErrWorkerRevoked = errors.New("worker is revoked")
	// ErrUnauthorized 表示缺失/错误/已失效的 Worker 凭据。
	ErrUnauthorized = errors.New("worker authentication failed")
	// ErrInvalidInput 表示请求字段不合法。
	ErrInvalidInput = errors.New("invalid worker input")
	// ErrPairingInvalid 表示配对凭证不存在。
	ErrPairingInvalid = errors.New("pairing code is invalid")
	// ErrPairingExpired 表示配对凭证已过期。
	ErrPairingExpired = errors.New("pairing code has expired")
	// ErrPairingConsumed 表示配对凭证已被使用。
	ErrPairingConsumed = errors.New("pairing code has already been used")
)
