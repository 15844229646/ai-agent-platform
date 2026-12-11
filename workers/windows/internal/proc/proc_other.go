//go:build !windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
)

// Process 是普通子进程；非 Windows 不提供 Job Object 进程树保证。
type Process struct {
	cmd *exec.Cmd

	mu        sync.Mutex
	state     State
	cancelled bool
	closed    bool

	waitOnce sync.Once
	waitDone chan struct{}
	result   Result
	waitErr  error
}

// Start 启动普通子进程。
func Start(command Command) (*Process, error) {
	if command.Path == "" {
		return nil, fmt.Errorf("%w: executable path is empty", ErrStartFailed)
	}
	cmd := exec.Command(command.Path, command.Args...)
	cmd.Dir = command.Dir
	if command.Env != nil {
		cmd.Env = command.Env
	}
	cmd.Stdin = command.Stdin
	cmd.Stdout = command.Stdout
	cmd.Stderr = command.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStartFailed, err)
	}
	return &Process{
		cmd: cmd, state: StateRunning, waitDone: make(chan struct{}),
	}, nil
}

// Wait 等待进程退出；ctx 取消时杀掉主进程。
func (process *Process) Wait(ctx context.Context) (Result, error) {
	process.startWait()
	select {
	case <-process.waitDone:
	case <-ctx.Done():
		_ = process.Cancel()
		<-process.waitDone
	}
	process.mu.Lock()
	defer process.mu.Unlock()
	if process.waitErr != nil {
		return Result{}, process.waitErr
	}
	return process.result, nil
}

// Cancel 杀掉主进程；不保证处理孙进程。
func (process *Process) Cancel() error {
	process.mu.Lock()
	if process.closed {
		process.mu.Unlock()
		return ErrClosed
	}
	if process.state == StateRunning {
		process.state = StateCancelling
		process.cancelled = true
	}
	process.mu.Unlock()
	if process.cmd.Process == nil {
		return nil
	}
	return process.cmd.Process.Kill()
}

// Kill 是 Cancel 的别名。
func (process *Process) Kill() error { return process.Cancel() }

// Close 释放进程资源。
func (process *Process) Close() error {
	process.mu.Lock()
	process.closed = true
	process.mu.Unlock()
	if process.cmd.Process != nil {
		process.cmd.Process.Release()
	}
	return nil
}

// PID 返回进程 ID。
func (process *Process) PID() int {
	if process.cmd.Process == nil {
		return -1
	}
	return process.cmd.Process.Pid
}

// ExitCode 返回退出码；未退出返回 -1。
func (process *Process) ExitCode() int {
	process.mu.Lock()
	defer process.mu.Unlock()
	if process.state != StateExited && process.state != StateFailed {
		return -1
	}
	return process.result.ExitCode
}

// WaitDone 返回进程已退出的信号通道（cmd.Wait 完成时关闭）。
func (process *Process) WaitDone() <-chan struct{} { return process.waitDone }

// State 返回状态。
func (process *Process) State() State {
	process.mu.Lock()
	defer process.mu.Unlock()
	return process.state
}

// ContainsProcess 在非 Windows 上始终返回 false；没有 Job Object 等价能力。
func (process *Process) ContainsProcess(uint32) (bool, error) {
	return false, errors.New("process containment is only available on Windows")
}

func (process *Process) startWait() {
	process.waitOnce.Do(func() {
		go func() {
			err := process.cmd.Wait()
			process.mu.Lock()
			if err == nil {
				process.result.ExitCode = 0
				process.state = StateExited
			} else {
				var exitError *exec.ExitError
				if errors.As(err, &exitError) {
					process.result.ExitCode = exitError.ExitCode()
					process.state = StateExited
				} else {
					process.state = StateFailed
					process.waitErr = err
				}
			}
			process.result.Cancelled = process.cancelled
			process.mu.Unlock()
			close(process.waitDone)
		}()
	})
}
