//go:build windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// TestProcessHelper 是被受管进程使用的测试辅助入口。
func TestProcessHelper(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	mode := os.Getenv("HELPER_MODE")
	pidFile := os.Getenv("HELPER_PID_FILE")
	if pidFile != "" {
		file, err := os.OpenFile(pidFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintf(file, "%d\n", os.Getpid())
			file.Close()
		}
	}
	if mode == "quick" {
		os.Exit(0)
	}
	childMode := ""
	switch mode {
	case "parent":
		childMode = "child"
	case "child":
		childMode = "grandchild"
	}
	if childMode != "" {
		executable, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		command := exec.Command(executable, "-test.run=TestProcessHelper")
		command.Env = append(os.Environ(),
			"GO_WANT_HELPER_PROCESS=1",
			"HELPER_MODE="+childMode,
			"HELPER_PID_FILE="+pidFile,
		)
		if err := command.Start(); err != nil {
			os.Exit(3)
		}
	}
	time.Sleep(60 * time.Second)
	os.Exit(0)
}

func helperEnv(mode, pidFile string) []string {
	return append(os.Environ(),
		"GO_WANT_HELPER_PROCESS=1",
		"HELPER_MODE="+mode,
		"HELPER_PID_FILE="+pidFile,
	)
}

func startHelper(t *testing.T, mode, pidFile string) *Process {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	process, err := Start(Command{
		Path: executable,
		Args: []string{"-test.run=TestProcessHelper"},
		Env:  helperEnv(mode, pidFile),
	})
	if err != nil {
		t.Fatalf("Start helper: %v", err)
	}
	t.Cleanup(func() {
		process.Cancel()
		process.Close()
	})
	return process
}

func waitForPIDs(t *testing.T, path string, count int) []uint32 {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			lines := strings.Fields(string(raw))
			if len(lines) >= count {
				pids := make([]uint32, 0, len(lines))
				for _, line := range lines {
					value, parseErr := strconv.ParseUint(line, 10, 32)
					if parseErr == nil {
						pids = append(pids, uint32(value))
					}
				}
				if len(pids) >= count {
					return pids
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d helper PIDs", count)
	return nil
}

func processAlive(pid uint32) bool {
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	event, err := windows.WaitForSingleObject(handle, 0)
	if err != nil {
		return false
	}
	return event == uint32(windows.WAIT_TIMEOUT)
}

func waitForProcessesGone(t *testing.T, pids []uint32) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		alive := false
		for _, pid := range pids {
			if processAlive(pid) {
				alive = true
				break
			}
		}
		if !alive {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, pid := range pids {
		if processAlive(pid) {
			t.Errorf("process %d is still alive", pid)
		}
	}
}

func TestJobObjectContainsWholeTreeAndCancel(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids.txt")
	process := startHelper(t, "parent", pidFile)
	if process.State() != StateRunning {
		t.Fatalf("state = %s", process.State())
	}
	pids := waitForPIDs(t, pidFile, 3)

	for _, pid := range pids {
		contained, err := process.ContainsProcess(pid)
		if err != nil {
			t.Fatalf("ContainsProcess(%d): %v", pid, err)
		}
		if !contained {
			t.Errorf("pid %d is not in job", pid)
		}
	}

	if err := process.Cancel(); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := process.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if !result.Cancelled {
		t.Errorf("result = %+v, want cancelled", result)
	}
	waitForProcessesGone(t, pids)
}

func TestJobObjectCloseKillsTree(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids.txt")
	process := startHelper(t, "parent", pidFile)
	pids := waitForPIDs(t, pidFile, 3)
	for _, pid := range pids {
		contained, _ := process.ContainsProcess(pid)
		if !contained {
			t.Fatalf("pid %d is not in job", pid)
		}
	}

	// 关闭 Job 句柄但不显式 Terminate，验证 KILL_ON_JOB_CLOSE。
	if err := process.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitForProcessesGone(t, pids)
}

func TestJobObjectNormalExit(t *testing.T) {
	process := startHelper(t, "quick", "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := process.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.ExitCode != 0 || result.Cancelled {
		t.Errorf("result = %+v", result)
	}
	if process.ExitCode() != 0 {
		t.Errorf("ExitCode = %d", process.ExitCode())
	}
}

func TestStartFailure(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.exe")
	if _, err := Start(Command{Path: missing}); !errors.Is(err, ErrStartFailed) {
		t.Fatalf("Start missing = %v, want ErrStartFailed", err)
	}
}

func TestAssignFailureAbortsSuspendedProcess(t *testing.T) {
	original := assignProcessToJob
	t.Cleanup(func() { assignProcessToJob = original })
	assignProcessToJob = func(windows.Handle, windows.Handle) error {
		return errors.New("injected assign failure")
	}

	pidFile := filepath.Join(t.TempDir(), "pids.txt")
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if _, err := Start(Command{
		Path: executable,
		Args: []string{"-test.run=TestProcessHelper"},
		Env:  helperEnv("quick", pidFile),
	}); !errors.Is(err, ErrStartFailed) {
		t.Fatalf("Start with assign failure = %v", err)
	}
	if _, err := os.Stat(pidFile); err == nil {
		t.Error("suspended helper executed user code before assign")
	}
}

func TestResumeFailureAbortsProcess(t *testing.T) {
	original := resumeThreadHandle
	t.Cleanup(func() { resumeThreadHandle = original })
	resumeThreadHandle = func(windows.Handle) (uint32, error) {
		return 0, errors.New("injected resume failure")
	}

	pidFile := filepath.Join(t.TempDir(), "pids.txt")
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if _, err := Start(Command{
		Path: executable,
		Args: []string{"-test.run=TestProcessHelper"},
		Env:  helperEnv("quick", pidFile),
	}); !errors.Is(err, ErrStartFailed) {
		t.Fatalf("Start with resume failure = %v", err)
	}
	if _, err := os.Stat(pidFile); err == nil {
		t.Error("helper executed after failed resume")
	}
}

func TestConcurrentCancel(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids.txt")
	process := startHelper(t, "parent", pidFile)
	pids := waitForPIDs(t, pidFile, 3)

	var waitGroup sync.WaitGroup
	errs := make([]error, 8)
	for index := range errs {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			errs[slot] = process.Cancel()
		}(index)
	}
	waitGroup.Wait()
	for index, err := range errs {
		if err != nil {
			t.Errorf("cancel %d = %v", index, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := process.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if !result.Cancelled {
		t.Error("result not marked cancelled")
	}
	waitForProcessesGone(t, pids)
}

func TestCancelAndWaitConcurrent(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids.txt")
	process := startHelper(t, "parent", pidFile)
	pids := waitForPIDs(t, pidFile, 3)

	waitResult := make(chan Result, 1)
	waitError := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		result, err := process.Wait(ctx)
		waitResult <- result
		waitError <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if err := process.Cancel(); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	result := <-waitResult
	if err := <-waitError; err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if !result.Cancelled {
		t.Error("result not marked cancelled")
	}
	waitForProcessesGone(t, pids)
}

func TestProcessHandleCountIsStable(t *testing.T) {
	before := currentHandleCount(t)
	for index := 0; index < 10; index++ {
		process := startHelper(t, "quick", "")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if _, err := process.Wait(ctx); err != nil {
			cancel()
			t.Fatalf("Wait %d: %v", index, err)
		}
		cancel()
		process.Close()
	}
	after := currentHandleCount(t)
	if after > before+4 {
		t.Errorf("handle count grew from %d to %d", before, after)
	}
}

var getProcessHandleCount = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessHandleCount")

func currentHandleCount(t *testing.T) uint32 {
	t.Helper()
	var count uint32
	result, _, callErr := getProcessHandleCount.Call(
		uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&count)))
	if result == 0 {
		t.Fatalf("GetProcessHandleCount: %v", callErr)
	}
	return count
}
