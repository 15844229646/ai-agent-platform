package verify

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/security"
)

func makeJunction(t *testing.T, linkPath, targetPath string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("junction is Windows-only")
	}
	command := exec.Command("cmd", "/c", "mklink", "/J", linkPath, targetPath)
	if output, err := command.CombinedOutput(); err != nil {
		t.Skipf("cannot create junction: %v (%s)", err, strings.TrimSpace(string(output)))
	}
}

func makeSymlink(t *testing.T, linkPath, targetPath string) {
	t.Helper()
	if err := os.Symlink(targetPath, linkPath); err == nil {
		return
	} else if runtime.GOOS != "windows" {
		t.Skipf("cannot create symlink: %v", err)
	}
	command := exec.Command("cmd", "/c", "mklink", "/D", linkPath, targetPath)
	if output, err := command.CombinedOutput(); err != nil {
		t.Skipf("cannot create directory symlink: %v (%s)", err, strings.TrimSpace(string(output)))
	}
}

func TestValidateProjectRoot(t *testing.T) {
	base := t.TempDir()
	allowedRoot := filepath.Join(base, "projects")
	projectRoot := filepath.Join(allowedRoot, "demo")
	if err := os.MkdirAll(projectRoot, 0o755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}

	result, err := ValidateProjectRoot(projectRoot, []string{allowedRoot})
	if err != nil {
		t.Fatalf("ValidateProjectRoot: %v", err)
	}
	expectedRoot, err := security.ResolveRealPath(projectRoot)
	if err != nil {
		t.Fatalf("resolve expected root: %v", err)
	}
	expectedAllowed, err := security.ResolveRealPath(allowedRoot)
	if err != nil {
		t.Fatalf("resolve expected allowed: %v", err)
	}
	if result.Root != expectedRoot || result.MatchedRoot != expectedAllowed {
		t.Errorf("result = %+v", result)
	}

	// allowed_root 自身作为项目根也允许。
	if _, err := ValidateProjectRoot(allowedRoot, []string{allowedRoot}); err != nil {
		t.Errorf("allowed root as project root: %v", err)
	}

	if runtime.GOOS == "windows" {
		upperRoot := strings.ToUpper(projectRoot)
		upperAllowed := strings.ToUpper(allowedRoot)
		if _, err := ValidateProjectRoot(upperRoot, []string{upperAllowed}); err != nil {
			t.Errorf("case-insensitive project root: %v", err)
		}
	}
}

func TestValidateProjectRootRejects(t *testing.T) {
	base := t.TempDir()
	allowedRoot := filepath.Join(base, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatalf("mkdir allowed: %v", err)
	}
	outside := filepath.Join(base, "projects-backup", "demo")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	filePath := filepath.Join(allowedRoot, "file.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	missing := filepath.Join(base, "missing")

	cases := []struct {
		name string
		path string
	}{
		{"missing", missing},
		{"file", filePath},
		{"prefix similar", outside},
		{"parent traversal", filepath.Join(allowedRoot, "demo", "..", "..", "outside")},
		{"relative", "projects/demo"},
		{"unc", `\\server\share\demo`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := ValidateProjectRoot(testCase.path, []string{allowedRoot}); err == nil {
				t.Fatalf("%s should be rejected", testCase.path)
			}
		})
	}
}

func TestValidateProjectRootRejectsOutsideLink(t *testing.T) {
	base := t.TempDir()
	allowedRoot := filepath.Join(base, "projects")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatalf("mkdir allowed: %v", err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	symlinkPath := filepath.Join(allowedRoot, "symlink-outside")
	makeSymlink(t, symlinkPath, outside)
	if _, err := ValidateProjectRoot(symlinkPath, []string{allowedRoot}); !errors.Is(
		err, ErrProjectOutsideAllowedRoots) {
		t.Fatalf("symlink outside = %v, want outside error", err)
	}

	if runtime.GOOS == "windows" {
		junctionPath := filepath.Join(allowedRoot, "junction-outside")
		makeJunction(t, junctionPath, outside)
		if _, err := ValidateProjectRoot(junctionPath, []string{allowedRoot}); !errors.Is(
			err, ErrProjectOutsideAllowedRoots) {
			t.Fatalf("junction outside = %v, want outside error", err)
		}
	}
}

func TestValidateProjectRootAllowsInsideLink(t *testing.T) {
	base := t.TempDir()
	allowedRoot := filepath.Join(base, "projects")
	projectRoot := filepath.Join(allowedRoot, "demo")
	if err := os.MkdirAll(projectRoot, 0o755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}
	linkPath := filepath.Join(base, "project-link")
	makeSymlink(t, linkPath, projectRoot)
	if _, err := ValidateProjectRoot(linkPath, []string{allowedRoot}); err != nil {
		t.Fatalf("symlink inside allowed root: %v", err)
	}
}

func TestValidateProjectRootAllowedRootIsLink(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real-projects")
	projectRoot := filepath.Join(realRoot, "demo")
	if err := os.MkdirAll(projectRoot, 0o755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}
	linkRoot := filepath.Join(base, "projects-link")
	makeSymlink(t, linkRoot, realRoot)
	if _, err := ValidateProjectRoot(projectRoot, []string{linkRoot}); err != nil {
		t.Fatalf("allowed_root symlink: %v", err)
	}

	if runtime.GOOS == "windows" {
		junctionRoot := filepath.Join(base, "projects-junction")
		makeJunction(t, junctionRoot, realRoot)
		if _, err := ValidateProjectRoot(projectRoot, []string{junctionRoot}); err != nil {
			t.Fatalf("allowed_root junction: %v", err)
		}
	}
}

func TestValidateDataDirIsolation(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	allowedRoot := filepath.Join(base, "projects")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatalf("mkdir allowed: %v", err)
	}
	if err := ValidateDataDirIsolation(dataDir, []string{allowedRoot}); err != nil {
		t.Fatalf("separate dirs: %v", err)
	}

	insideRoot := filepath.Join(allowedRoot, "data")
	if err := os.MkdirAll(insideRoot, 0o755); err != nil {
		t.Fatalf("mkdir inside: %v", err)
	}
	if err := ValidateDataDirIsolation(insideRoot, []string{allowedRoot}); !errors.Is(
		err, ErrDataDirIsolation) {
		t.Fatalf("data inside root = %v", err)
	}

	rootInsideData := filepath.Join(dataDir, "project")
	if err := os.MkdirAll(rootInsideData, 0o755); err != nil {
		t.Fatalf("mkdir root inside data: %v", err)
	}
	if err := ValidateDataDirIsolation(dataDir, []string{rootInsideData}); !errors.Is(
		err, ErrDataDirIsolation) {
		t.Fatalf("root inside data = %v", err)
	}

	if err := ValidateDataDirIsolation(filepath.Join(base, "missing"), []string{allowedRoot}); !errors.Is(
		err, ErrDataDirIsolation) {
		t.Fatalf("missing data dir = %v", err)
	}
	if err := ValidateDataDirIsolation(dataDir, []string{filepath.Join(base, "missing-root")}); !errors.Is(
		err, ErrDataDirIsolation) {
		t.Fatalf("missing allowed root = %v", err)
	}
}

func TestValidateDataDirIsolationThroughLinks(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	allowedRoot := filepath.Join(base, "projects")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatalf("mkdir allowed: %v", err)
	}

	dataLink := filepath.Join(base, "data-link")
	makeSymlink(t, dataLink, allowedRoot)
	if err := ValidateDataDirIsolation(dataLink, []string{allowedRoot}); !errors.Is(
		err, ErrDataDirIsolation) {
		t.Fatalf("data symlink into root = %v", err)
	}

	rootLink := filepath.Join(base, "root-link")
	makeSymlink(t, rootLink, dataDir)
	if err := ValidateDataDirIsolation(dataDir, []string{rootLink}); !errors.Is(
		err, ErrDataDirIsolation) {
		t.Fatalf("root symlink into data = %v", err)
	}

	if runtime.GOOS == "windows" {
		junctionData := filepath.Join(base, "data-junction")
		makeJunction(t, junctionData, allowedRoot)
		if err := ValidateDataDirIsolation(junctionData, []string{allowedRoot}); !errors.Is(
			err, ErrDataDirIsolation) {
			t.Fatalf("data junction into root = %v", err)
		}

		junctionRoot := filepath.Join(base, "root-junction")
		makeJunction(t, junctionRoot, dataDir)
		if err := ValidateDataDirIsolation(dataDir, []string{junctionRoot}); !errors.Is(
			err, ErrDataDirIsolation) {
			t.Fatalf("root junction into data = %v", err)
		}
	}
}

func TestValidateDataDirCaseInsensitiveWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only case-insensitive path test")
	}
	base := t.TempDir()
	dataDir := filepath.Join(base, "Data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	upperVariant := filepath.Join(strings.ToUpper(base), "DATA")
	if err := ValidateDataDirIsolation(dataDir, []string{upperVariant}); !errors.Is(
		err, ErrDataDirIsolation) {
		t.Fatalf("case-insensitive overlap = %v", err)
	}
}

// --- Git 测试 ---

func gitAvailable(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git not available: %v", err)
	}
	return path
}

func runGitTestCommand(t *testing.T, directory string, arguments ...string) string {
	t.Helper()
	gitPath := gitAvailable(t)
	args := append([]string{"-C", directory}, arguments...)
	command := exec.Command(gitPath, args...)
	command.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v (%s)", arguments, err, strings.TrimSpace(string(output)))
	}
	return string(output)
}

func initGitRepo(t *testing.T, directory string) {
	t.Helper()
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGitTestCommand(t, directory, "init", "-q")
	runGitTestCommand(t, directory, "commit", "-q", "--allow-empty", "-m", "init")
}

func newGitValidator(t *testing.T) *GitValidator {
	t.Helper()
	gitPath := gitAvailable(t)
	validator, err := NewGitValidator(gitPath, 10*time.Second)
	if err != nil {
		t.Fatalf("NewGitValidator: %v", err)
	}
	return validator
}

func TestGitWorkspaceValidation(t *testing.T) {
	validator := newGitValidator(t)
	repo := filepath.Join(t.TempDir(), "project with space")
	initGitRepo(t, repo)

	workspace, err := validator.ValidateWorkspace(context.Background(), repo)
	if err != nil {
		t.Fatalf("ValidateWorkspace: %v", err)
	}
	realRepo, err := security.ResolveRealPath(repo)
	if err != nil {
		t.Fatalf("resolve repo: %v", err)
	}
	if !equalPaths(workspace.TopLevel, realRepo) || workspace.IsWorktree {
		t.Errorf("workspace = %+v", workspace)
	}
	if workspace.GitDir == "" || workspace.CommonDir == "" {
		t.Errorf("git dirs missing: %+v", workspace)
	}

	dirty, err := validator.Status(context.Background(), repo)
	if err != nil {
		t.Fatalf("Status clean: %v", err)
	}
	if dirty {
		t.Error("fresh repo should be clean")
	}
	if err := os.WriteFile(filepath.Join(repo, "new-file.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	dirty, err = validator.Status(context.Background(), repo)
	if err != nil {
		t.Fatalf("Status dirty: %v", err)
	}
	if !dirty {
		t.Error("untracked file should make repo dirty")
	}
}

func TestGitWorktreeValidation(t *testing.T) {
	validator := newGitValidator(t)
	base := t.TempDir()
	repo := filepath.Join(base, "main-repo")
	initGitRepo(t, repo)
	worktree := filepath.Join(base, "worktree branch")
	runGitTestCommand(t, repo, "worktree", "add", "-q", "-b", "feature", worktree)

	workspace, err := validator.ValidateWorkspace(context.Background(), worktree)
	if err != nil {
		t.Fatalf("ValidateWorkspace worktree: %v", err)
	}
	if !workspace.IsWorktree {
		t.Errorf("worktree not detected: %+v", workspace)
	}
	realWorktree, err := security.ResolveRealPath(worktree)
	if err != nil {
		t.Fatalf("resolve worktree: %v", err)
	}
	if !equalPaths(workspace.TopLevel, realWorktree) {
		t.Errorf("top level = %s", workspace.TopLevel)
	}
	if equalPaths(workspace.GitDir, workspace.CommonDir) {
		t.Errorf("worktree git dir equals common dir: %+v", workspace)
	}
}

func TestGitValidationRejectsNonRepoAndSubdirectory(t *testing.T) {
	validator := newGitValidator(t)
	nonRepo := t.TempDir()
	if _, err := validator.ValidateWorkspace(context.Background(), nonRepo); !errors.Is(
		err, ErrNotGitWorktree) {
		t.Fatalf("non repo = %v, want ErrNotGitWorktree", err)
	}

	repo := filepath.Join(t.TempDir(), "repo")
	initGitRepo(t, repo)
	subdirectory := filepath.Join(repo, "sub")
	if err := os.MkdirAll(subdirectory, 0o755); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}
	if _, err := validator.ValidateWorkspace(context.Background(), subdirectory); !errors.Is(
		err, ErrGitRootMismatch) {
		t.Fatalf("subdirectory = %v, want ErrGitRootMismatch", err)
	}
}

func TestProjectRevalidateRejectsReplacement(t *testing.T) {
	base := t.TempDir()
	allowedRoot := filepath.Join(base, "projects")
	projectRoot := filepath.Join(allowedRoot, "demo")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(projectRoot, 0o755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	project, err := ValidateProjectRoot(projectRoot, []string{allowedRoot})
	if err != nil {
		t.Fatalf("ValidateProjectRoot: %v", err)
	}
	if err := os.RemoveAll(projectRoot); err != nil {
		t.Fatalf("remove project: %v", err)
	}
	if runtime.GOOS == "windows" {
		makeJunction(t, projectRoot, outside)
	} else {
		makeSymlink(t, projectRoot, outside)
	}
	if err := project.Revalidate(); !errors.Is(err, ErrProjectOutsideAllowedRoots) {
		t.Fatalf("Revalidate after replacement = %v", err)
	}
}

func TestGitValidationTimeoutAndMissingGit(t *testing.T) {
	validator := newGitValidator(t)
	repo := filepath.Join(t.TempDir(), "repo")
	initGitRepo(t, repo)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := validator.ValidateWorkspace(ctx, repo); !errors.Is(err, ErrGitTimeout) {
		t.Fatalf("canceled context = %v, want ErrGitTimeout", err)
	}

	missingPath := filepath.Join(t.TempDir(), "missing-git.exe")
	if _, err := NewGitValidator(missingPath, time.Second); !errors.Is(
		err, ErrGitUnavailable) {
		t.Fatalf("missing git = %v, want ErrGitUnavailable", err)
	}

	// Windows 上拒绝 .bat/.cmd/.ps1 伪装。
	if runtime.GOOS == "windows" {
		script := filepath.Join(t.TempDir(), "git.cmd")
		if err := os.WriteFile(script, []byte("@echo off\n"), 0o600); err != nil {
			t.Fatalf("write script: %v", err)
		}
		if _, err := NewGitValidator(script, time.Second); !errors.Is(
			err, ErrGitUnavailable) {
			t.Fatalf("script git = %v, want ErrGitUnavailable", err)
		}
	}
}
