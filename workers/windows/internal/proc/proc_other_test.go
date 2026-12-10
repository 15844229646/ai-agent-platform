//go:build !windows

package proc

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestOtherHelper(t *testing.T) {
	if os.Getenv("PROC_OTHER_HELPER") != "1" {
		return
	}
	os.Exit(0)
}

func TestStartWaitAndClose(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	process, err := Start(Command{
		Path: executable,
		Args: []string{"-test.run=TestOtherHelper"},
		Env:  append(os.Environ(), "PROC_OTHER_HELPER=1"),
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := process.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.ExitCode != 0 || result.Cancelled {
		t.Errorf("result = %+v", result)
	}
	process.Close()
}
