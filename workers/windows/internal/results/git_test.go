package results

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestGitRunner(t *testing.T) *GitRunner {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git is not available: %v", err)
	}
	runner, err := NewGitRunner(gitPath, 30*time.Second)
	if err != nil {
		t.Fatalf("new git runner: %v", err)
	}
	return runner
}

func runGit(t *testing.T, directory string, arguments ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, arguments...)...)
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", arguments, err, output)
	}
	return string(output)
}

func newTestRepository(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	runGit(t, directory, "init", "-q")
	runGit(t, directory, "config", "user.email", "worker@example.test")
	runGit(t, directory, "config", "user.name", "Worker Test")
	runGit(t, directory, "config", "commit.gpgsign", "false")
	writeTestFile(t, directory, "README.md", "base\n")
	writeTestFile(t, directory, "app.txt", "app base\n")
	runGit(t, directory, "add", ".")
	runGit(t, directory, "commit", "-q", "-m", "initial")
	return directory
}

func TestGitRunnerRejectsNonReadOnlyCommands(t *testing.T) {
	runner := newTestGitRunner(t)
	repository := newTestRepository(t)
	for _, command := range []string{"reset", "clean", "checkout", "restore", "stash", "commit", "push"} {
		if _, err := runner.readOnly(context.Background(), repository, command); !errors.Is(err, ErrGitReadOnlyViolation) {
			t.Fatalf("%s was not rejected: %v", command, err)
		}
	}
}

func TestCaptureGitBaselineRecordsRealChanges(t *testing.T) {
	runner := newTestGitRunner(t)
	repository := newTestRepository(t)

	baseline, err := CaptureGitBaseline(context.Background(), runner, repository)
	if err != nil {
		t.Fatalf("capture baseline: %v", err)
	}
	if len(baseline.Changes) != 0 {
		t.Fatalf("clean repository produced changes: %+v", baseline.Changes)
	}
	if len(baseline.HeadCommit) != 40 {
		t.Fatalf("unexpected head commit: %q", baseline.HeadCommit)
	}

	// 用户在执行前已有的修改。
	writeTestFile(t, repository, "app.txt", "app user edit\n")
	baseline, err = CaptureGitBaseline(context.Background(), runner, repository)
	if err != nil {
		t.Fatalf("capture baseline after user edit: %v", err)
	}
	if _, ok := baseline.Changes["app.txt"]; !ok {
		t.Fatalf("baseline missed the user edit: %+v", baseline.Changes)
	}

	// Agent 新增的文件与对用户文件的继续修改。
	writeTestFile(t, repository, "agent.txt", "agent output\n")
	writeTestFile(t, repository, "app.txt", "app user edit\nagent appended\n")
	changes, err := CollectGitChanges(context.Background(), runner, baseline, repository)
	if err != nil {
		t.Fatalf("collect changes: %v", err)
	}
	classifications := make(map[string]string, len(changes.Files))
	for _, file := range changes.Files {
		classifications[file.Path] = file.Classification
	}
	if classifications["agent.txt"] != ChangeAgent {
		t.Fatalf("agent file was not classified as agent: %+v", classifications)
	}
	if classifications["app.txt"] != ChangeMixed {
		t.Fatalf("user+agent file was not classified as mixed: %+v", classifications)
	}
	if !changes.Mixed {
		t.Fatal("mixed flag was not set")
	}
	if !strings.Contains(changes.Diff, "agent appended") {
		t.Fatalf("diff is missing agent changes: %s", changes.Diff)
	}
}

func TestCollectGitChangesKeepsPreexistingChangesSeparate(t *testing.T) {
	runner := newTestGitRunner(t)
	repository := newTestRepository(t)
	writeTestFile(t, repository, "app.txt", "app user edit\n")

	baseline, err := CaptureGitBaseline(context.Background(), runner, repository)
	if err != nil {
		t.Fatalf("capture baseline: %v", err)
	}
	writeTestFile(t, repository, "agent.txt", "agent output\n")
	changes, err := CollectGitChanges(context.Background(), runner, baseline, repository)
	if err != nil {
		t.Fatalf("collect changes: %v", err)
	}
	classifications := make(map[string]string, len(changes.Files))
	for _, file := range changes.Files {
		classifications[file.Path] = file.Classification
	}
	if classifications["app.txt"] != ChangePreexisting {
		t.Fatalf("preexisting change was not preserved: %+v", classifications)
	}
	if changes.Mixed {
		t.Fatal("non-overlapping changes were marked mixed")
	}
}

func TestCollectUnclassifiedGitChangesMarksMixed(t *testing.T) {
	runner := newTestGitRunner(t)
	repository := newTestRepository(t)
	writeTestFile(t, repository, "app.txt", "app edit\n")

	changes, err := CollectUnclassifiedGitChanges(context.Background(), runner, repository)
	if err != nil {
		t.Fatalf("collect unclassified changes: %v", err)
	}
	if !changes.Mixed {
		t.Fatal("unclassified changes must be marked mixed")
	}
	if len(changes.Files) != 1 || changes.Files[0].Classification != ChangeMixed {
		t.Fatalf("unexpected classification: %+v", changes.Files)
	}
}

func TestNewGitRunnerRequiresExistingPath(t *testing.T) {
	if _, err := NewGitRunner(filepath.Join(t.TempDir(), "missing-git"), 0); err == nil {
		t.Fatal("missing git path was accepted")
	}
	if _, err := NewGitRunner("", 0); err == nil {
		t.Fatal("empty git path was accepted")
	}
}

func TestCaptureGitBaselineHandlesUnicodePaths(t *testing.T) {
	runner := newTestGitRunner(t)
	repository := newTestRepository(t)
	const unicodePath = "文档/说明.txt"
	writeTestFile(t, repository, unicodePath, "unicode content\n")

	baseline, err := CaptureGitBaseline(context.Background(), runner, repository)
	if err != nil {
		t.Fatalf("capture baseline: %v", err)
	}
	if _, ok := baseline.Changes[unicodePath]; !ok {
		t.Fatalf("unicode path was not recorded: %+v", baseline.Changes)
	}
	if !strings.Contains(baseline.Status, unicodePath) {
		t.Fatalf("readable status is missing the unicode path: %q", baseline.Status)
	}
}

func TestCaptureGitBaselineParsesRenameEntries(t *testing.T) {
	runner := newTestGitRunner(t)
	repository := newTestRepository(t)
	runGit(t, repository, "mv", "app.txt", "renamed.txt")

	baseline, err := CaptureGitBaseline(context.Background(), runner, repository)
	if err != nil {
		t.Fatalf("capture baseline: %v", err)
	}
	if _, ok := baseline.Changes["renamed.txt"]; !ok {
		t.Fatalf("renamed target was not recorded: %+v", baseline.Changes)
	}
	if _, ok := baseline.Changes["app.txt"]; ok {
		t.Fatalf("old rename path was recorded as a change: %+v", baseline.Changes)
	}
	if strings.Contains(baseline.Status, "\x00") {
		t.Fatalf("readable status still contains NUL bytes: %q", baseline.Status)
	}
}
