//go:build windows

package instance

import (
	"errors"

	"golang.org/x/sys/windows"
)

// Acquire 使用命名 Mutex 锁定当前用户下的 Worker 实例。
//
// Global 命名空间在部分受限账户下不可用，失败时回退到 Local。
func Acquire(workerName string) (*Lock, error) {
	name, err := windows.UTF16PtrFromString(
		"Global\\ai-agent-platform-worker-" + lockName(workerName))
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateMutex(nil, false, name)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		localName, nameErr := windows.UTF16PtrFromString(
			"Local\\ai-agent-platform-worker-" + lockName(workerName))
		if nameErr != nil {
			return nil, nameErr
		}
		handle, err = windows.CreateMutex(nil, false, localName)
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		windows.CloseHandle(handle)
		return nil, ErrAlreadyRunning
	}
	if err != nil {
		if handle != 0 {
			windows.CloseHandle(handle)
		}
		return nil, err
	}
	return &Lock{release: func() error {
		return windows.CloseHandle(handle)
	}}, nil
}
