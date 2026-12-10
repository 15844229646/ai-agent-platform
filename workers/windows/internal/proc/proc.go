// Package proc 提供受管理的子进程生命周期。
//
// Windows 使用 Job Object 保证父进程、子进程与孙进程一起终止；非 Windows
// 只提供基础进程能力，不宣称等价的进程树保证。
package proc

import (
	"context"
	"errors"
	"io"
)

// Command 是启动受管进程的参数。
type Command struct {
	Path   string
	Args   []string
	Dir    string
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// State 是进程生命周期状态。
type State string

const (
	StateCreated    State = "created"
	StateRunning    State = "running"
	StateCancelling State = "cancelling"
	StateExited     State = "exited"
	StateFailed     State = "failed"
)

// Result 是 Wait 的结果；ExitCode 与取消状态分别保留。
type Result struct {
	ExitCode  int
	Cancelled bool
}

var (
	// ErrStartFailed 表示进程无法启动或无法加入 Job Object。
	ErrStartFailed = errors.New("process failed to start safely")
	// ErrWaitTimeout 表示取消后等待进程退出超时。
	ErrWaitTimeout = errors.New("waiting for process exit timed out")
	// ErrClosed 表示进程管理器已关闭。
	ErrClosed = errors.New("process is closed")
)

// Wait 等待进程退出；ctx 取消时会终止受管进程并等待其退出。
type waiter interface {
	Wait(ctx context.Context) (Result, error)
	Cancel() error
	Kill() error
	Close() error
	PID() int
	ExitCode() int
	State() State
}
