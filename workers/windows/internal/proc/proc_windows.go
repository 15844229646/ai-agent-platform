//go:build windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cancelWaitTimeout = 10 * time.Second
)

// 测试可替换的注入点，用于模拟 Assign / Resume 失败。
var (
	assignProcessToJob = windows.AssignProcessToJobObject
	resumeThreadHandle = windows.ResumeThread
)

var processIsInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// Process 是加入 Job Object 的受管进程。
type Process struct {
	cmd *exec.Cmd
	job windows.Handle
	pid int

	mu        sync.Mutex
	state     State
	cancelled bool
	closed    bool
	jobHandle windows.Handle

	waitOnce    sync.Once
	waitStarted bool
	waitDone    chan struct{}
	result      Result
	waitErr     error

	closeOnce sync.Once
}

// Start 创建 Job Object，以挂起状态启动进程，加入 Job 并验证成功后才恢复执行。
func Start(command Command) (*Process, error) {
	if command.Path == "" {
		return nil, fmt.Errorf("%w: executable path is empty", ErrStartFailed)
	}
	job, err := createKillOnCloseJob()
	if err != nil {
		return nil, fmt.Errorf("%w: create job object: %v", ErrStartFailed, err)
	}

	cmd := exec.Command(command.Path, command.Args...)
	cmd.Dir = command.Dir
	if command.Env != nil {
		cmd.Env = command.Env
	}
	cmd.Stdin = command.Stdin
	cmd.Stdout = command.Stdout
	cmd.Stderr = command.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}

	process := &Process{
		cmd:       cmd,
		job:       job,
		jobHandle: job,
		state:     StateCreated,
		waitDone:  make(chan struct{}),
	}
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return nil, fmt.Errorf("%w: start process: %v", ErrStartFailed, err)
	}
	process.pid = cmd.Process.Pid

	processHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_INFORMATION,
		false, uint32(process.pid))
	if err != nil {
		return process.abortStart(fmt.Errorf("open process: %w", err))
	}
	if err := assignProcessToJob(job, processHandle); err != nil {
		windows.CloseHandle(processHandle)
		return process.abortStart(fmt.Errorf("assign process to job: %w", err))
	}
	assigned, err := processInJob(processHandle, job)
	windows.CloseHandle(processHandle)
	if err != nil {
		return process.abortStart(fmt.Errorf("verify job assignment: %w", err))
	}
	if !assigned {
		return process.abortStart(errors.New("process is not in job object"))
	}

	threadHandle, err := openPrimaryThread(uint32(process.pid))
	if err != nil {
		return process.abortStart(fmt.Errorf("open primary thread: %w", err))
	}
	if _, err := resumeThreadHandle(threadHandle); err != nil {
		windows.CloseHandle(threadHandle)
		return process.abortStart(fmt.Errorf("resume primary thread: %w", err))
	}
	windows.CloseHandle(threadHandle)

	process.mu.Lock()
	process.state = StateRunning
	process.mu.Unlock()
	return process, nil
}

// Wait 等待进程退出；ctx 取消时终止整个 Job 并等待退出。
func (process *Process) Wait(ctx context.Context) (Result, error) {
	process.mu.Lock()
	if process.closed {
		process.mu.Unlock()
		return Result{}, ErrClosed
	}
	process.mu.Unlock()

	process.startWait()
	select {
	case <-process.waitDone:
	case <-ctx.Done():
		_ = process.Cancel()
		timer := time.NewTimer(cancelWaitTimeout)
		defer timer.Stop()
		select {
		case <-process.waitDone:
		case <-timer.C:
			return Result{}, ErrWaitTimeout
		}
	}

	process.mu.Lock()
	defer process.mu.Unlock()
	if process.waitErr != nil {
		return Result{}, process.waitErr
	}
	return process.result, nil
}

// Cancel 终止整个 Job；可重复调用。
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
	job := process.job
	process.mu.Unlock()
	if job == 0 {
		return nil
	}
	return windows.TerminateJobObject(job, 1)
}

// Kill 是 Cancel 的别名。
func (process *Process) Kill() error { return process.Cancel() }

// Close 关闭 Job 与进程句柄；Job 的 KILL_ON_JOB_CLOSE 会终止残留子进程。
// Close 之后不应再调用 Wait。
func (process *Process) Close() error {
	process.closeOnce.Do(func() {
		process.mu.Lock()
		job := process.job
		process.job = 0
		process.closed = true
		waitStarted := process.waitStarted
		process.mu.Unlock()

		if job != 0 {
			windows.CloseHandle(job)
		}
		if !waitStarted && process.cmd.Process != nil {
			process.cmd.Process.Release()
		}
	})
	return nil
}

// PID 返回主进程 ID。
func (process *Process) PID() int { return process.pid }

// ExitCode 返回已退出进程的退出码；未退出返回 -1。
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

// State 返回当前生命周期状态。
func (process *Process) State() State {
	process.mu.Lock()
	defer process.mu.Unlock()
	return process.state
}

// ContainsProcess 判断指定 PID 是否仍在当前 Job 中（用于诊断与测试）。
func (process *Process) ContainsProcess(pid uint32) (bool, error) {
	process.mu.Lock()
	job := process.job
	closed := process.closed
	process.mu.Unlock()
	if closed || job == 0 {
		return false, nil
	}
	handle, err := windows.OpenProcess(
		windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return false, nil
	}
	defer windows.CloseHandle(handle)
	return processInJob(handle, job)
}

func (process *Process) startWait() {
	process.waitOnce.Do(func() {
		process.mu.Lock()
		process.waitStarted = true
		process.mu.Unlock()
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

func (process *Process) abortStart(cause error) (*Process, error) {
	if process.job != 0 {
		windows.TerminateJobObject(process.job, 1)
	}
	if process.cmd.Process != nil {
		process.cmd.Process.Kill()
		process.cmd.Wait()
	}
	if process.job != 0 {
		windows.CloseHandle(process.job)
		process.job = 0
	}
	return nil, fmt.Errorf("%w: %v", ErrStartFailed, cause)
}

func createKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	information := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	information.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&information)),
		uint32(unsafe.Sizeof(information)),
	); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func openPrimaryThread(pid uint32) (windows.Handle, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(snapshot)

	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	if err := windows.Thread32First(snapshot, &entry); err != nil {
		return 0, err
	}
	for {
		if entry.OwnerProcessID == pid {
			return windows.OpenThread(
				windows.THREAD_SUSPEND_RESUME|windows.THREAD_QUERY_INFORMATION, false, entry.ThreadID)
		}
		if err := windows.Thread32Next(snapshot, &entry); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				break
			}
			return 0, err
		}
	}
	return 0, fmt.Errorf("no thread found for process %d", pid)
}

func processInJob(process, job windows.Handle) (bool, error) {
	var inJob int32
	result, _, callErr := processIsInJob.Call(
		uintptr(process), uintptr(job), uintptr(unsafe.Pointer(&inJob)))
	if result == 0 {
		if callErr != nil {
			return false, callErr
		}
		return false, errors.New("IsProcessInJob returned false without error")
	}
	return inJob != 0, nil
}
