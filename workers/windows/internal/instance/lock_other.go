//go:build !windows

package instance

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Acquire 在非 Windows 平台上使用进程级文件锁。
//
// Worker 的生产目标是 Windows；此实现用于 Linux/macOS 编译与测试兼容。
func Acquire(workerName string) (*Lock, error) {
	path := filepath.Join(os.TempDir(), "ai-agent-platform-worker-"+lockName(workerName)+".lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("lock worker instance: %w", err)
	}
	return &Lock{release: func() error {
		unlockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		closeErr := file.Close()
		if unlockErr != nil {
			return unlockErr
		}
		return closeErr
	}}, nil
}
