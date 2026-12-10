// Package instance 提供单 Worker 单实例锁。
package instance

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// ErrAlreadyRunning 表示同一 Worker 名称已有实例在运行。
var ErrAlreadyRunning = errors.New("worker instance is already running")

// Lock 是已持有的实例锁；Release 可重复调用。
type Lock struct {
	release func() error
}

// Release 释放锁。
func (lock *Lock) Release() error {
	if lock == nil || lock.release == nil {
		return nil
	}
	release := lock.release
	lock.release = nil
	return release()
}

// lockName 生成稳定、无路径字符的锁名。
func lockName(workerName string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(workerName))))
	return hex.EncodeToString(sum[:])
}
