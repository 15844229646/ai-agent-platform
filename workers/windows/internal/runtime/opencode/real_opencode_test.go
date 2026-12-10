//go:build opencode_real

package opencode

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/verify"
)

// TestRealOpenCodeSmoke 需要真实 OpenCode 与本地模型凭据，默认不参与 CI。
//
// 运行：
//
//	OPENCODE_REAL=1 OPENCODE_REAL_PATH=<opencode> OPENCODE_REAL_MODEL=<provider/model> //	  go test -tags opencode_real -run TestRealOpenCodeSmoke -v ./workers/windows/internal/runtime/opencode/
func TestRealOpenCodeSmoke(t *testing.T) {
	if os.Getenv("OPENCODE_REAL") != "1" {
		t.Skip("set OPENCODE_REAL=1 to run against the real OpenCode CLI")
	}
	openCodePath := os.Getenv("OPENCODE_REAL_PATH")
	if openCodePath == "" {
		t.Skip("OPENCODE_REAL_PATH is required")
	}
	model := os.Getenv("OPENCODE_REAL_MODEL")
	if model == "" {
		t.Skip("OPENCODE_REAL_MODEL is required")
	}
	base := t.TempDir()
	allowedRoot := filepath.Join(base, "projects")
	repo := filepath.Join(allowedRoot, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git not available: %v", err)
	}
	for _, arguments := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "init"}} {
		command := exec.Command(gitPath, append([]string{"-C", repo}, arguments...)...)
		command.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", arguments, err, output)
		}
	}
	gitValidator, err := verify.NewGitValidator(gitPath, 10*time.Second)
	if err != nil {
		t.Fatalf("NewGitValidator: %v", err)
	}
	runner, err := NewRunner(Config{
		OpenCodePath: openCodePath,
		GitValidator: gitValidator,
		AllowedRoots: []string{allowedRoot},
		DefaultModel: model,
		Timeout:      2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	request := Request{
		ExecutionID: uuid.NewString(),
		TaskID:      uuid.NewString(),
		ProjectRoot: repo,
		Prompt:      "Reply with the single word OK. Do not use any tools.",
		Model:       model,
	}
	// IDs 必须是 UUIDv7；uuid.NewString 是 v4，显式替换。
	executionID, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("uuid: %v", err)
	}
	taskID, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("uuid: %v", err)
	}
	request.ExecutionID = executionID.String()
	request.TaskID = taskID.String()

	events, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var lastText string
	for event := range events {
		if event.Type == EventText {
			lastText = string(event.Payload)
		}
	}
	result, err := runner.Wait(context.Background(), request.ExecutionID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if result.OpenCodeVersion == "" {
		t.Error("OpenCode version not detected")
	}
	if !strings.Contains(strings.ToLower(result.OpenCodeVersion), "opencode") {
		t.Errorf("version = %q", result.OpenCodeVersion)
	}
	t.Logf("version=%s state=%s outcome=%s exit=%d session=%s text=%s",
		result.OpenCodeVersion, result.State, result.Outcome,
		result.ProcessExitCode, result.SessionID, lastText)
}
