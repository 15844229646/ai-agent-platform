package verify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/security"
)

const maxGitOutputBytes = 64 << 10

var (
	// ErrGitUnavailable 表示找不到可信的 git 可执行文件。
	ErrGitUnavailable = errors.New("git executable is unavailable")
	// ErrGitTimeout 表示 git 命令超时。
	ErrGitTimeout = errors.New("git command timed out")
	// ErrNotGitWorktree 表示目录不是 Git 工作区。
	ErrNotGitWorktree = errors.New("directory is not a git worktree")
	// ErrGitRootMismatch 表示项目根不是 Git 工作区顶层。
	ErrGitRootMismatch = errors.New("project root is not the git worktree top level")
	// ErrGitCommandFailed 表示 git 命令失败（不包含命令输出）。
	ErrGitCommandFailed = errors.New("git command failed")
)

// Workspace 是 Git 工作区验证结果。
type Workspace struct {
	Root       string
	TopLevel   string
	GitDir     string
	CommonDir  string
	IsWorktree bool
}

// GitValidator 使用固定参数执行 git，不经过 shell。
type GitValidator struct {
	gitPath string
	timeout time.Duration
}

// NewGitValidator 解析并校验 git 可执行文件。
//
// 显式传入的路径必须是绝对路径；默认 `git` 通过 PATH 解析一次后固定下来。
// Windows 上拒绝 .bat/.cmd/.ps1 等脚本，避免 PATH 中的脚本冒充 Git。
func NewGitValidator(gitPath string, timeout time.Duration) (*GitValidator, error) {
	trimmed := strings.TrimSpace(gitPath)
	if trimmed == "" {
		trimmed = "git"
	}
	var resolved string
	if filepath.IsAbs(trimmed) {
		info, err := os.Stat(trimmed)
		if err != nil || info.IsDir() {
			return nil, fmt.Errorf("%w: %s", ErrGitUnavailable, trimmed)
		}
		resolved = trimmed
	} else {
		found, err := exec.LookPath(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", ErrGitUnavailable, trimmed)
		}
		resolved = found
	}
	if !trustedExecutable(resolved) {
		return nil, fmt.Errorf("%w: %s is not a trusted executable", ErrGitUnavailable, resolved)
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &GitValidator{gitPath: resolved, timeout: timeout}, nil
}

// Path 返回解析后的 git 路径（仅用于诊断）。
func (validator *GitValidator) Path() string { return validator.gitPath }

// ValidateWorkspace 依次验证 is-inside-work-tree / show-toplevel /
// git-dir / git-common-dir，并支持 worktree。
func (validator *GitValidator) ValidateWorkspace(
	ctx context.Context, rootPath string,
) (*Workspace, error) {
	realRoot, err := security.ResolveRealPath(rootPath)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve project root: %v", ErrNotGitWorktree, err)
	}

	insideWorkTree, err := validator.run(ctx, realRoot, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		if errors.Is(err, ErrGitTimeout) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", ErrNotGitWorktree, err)
	}
	if strings.TrimSpace(insideWorkTree) != "true" {
		return nil, ErrNotGitWorktree
	}

	topLevel, err := validator.run(ctx, realRoot, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	realTopLevel, err := security.ResolveRealPath(strings.TrimSpace(topLevel))
	if err != nil {
		return nil, fmt.Errorf("%w: resolve git top level: %v", ErrNotGitWorktree, err)
	}
	if !equalPaths(realTopLevel, realRoot) {
		return nil, fmt.Errorf("%w: %s != %s", ErrGitRootMismatch, realTopLevel, realRoot)
	}

	gitDirRaw, err := validator.run(ctx, realRoot, "rev-parse", "--git-dir")
	if err != nil {
		return nil, err
	}
	gitDir, err := resolveGitPath(realRoot, strings.TrimSpace(gitDirRaw))
	if err != nil {
		return nil, fmt.Errorf("%w: git dir: %v", ErrNotGitWorktree, err)
	}

	commonDirRaw, err := validator.run(ctx, realRoot, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	commonDir, err := resolveGitPath(realRoot, strings.TrimSpace(commonDirRaw))
	if err != nil {
		return nil, fmt.Errorf("%w: git common dir: %v", ErrNotGitWorktree, err)
	}

	return &Workspace{
		Root:       realRoot,
		TopLevel:   realTopLevel,
		GitDir:     gitDir,
		CommonDir:  commonDir,
		IsWorktree: !equalPaths(gitDir, commonDir),
	}, nil
}

// Status 读取 porcelain v1 状态；Dirty 仅表示存在未提交修改，不做任何清理。
func (validator *GitValidator) Status(
	ctx context.Context, rootPath string,
) (bool, error) {
	output, err := validator.run(ctx, rootPath, "status", "--porcelain=v1")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(output) != "", nil
}

func (validator *GitValidator) run(
	ctx context.Context, directory string, arguments ...string,
) (string, error) {
	commandContext, cancel := context.WithTimeout(ctx, validator.timeout)
	defer cancel()

	args := append([]string{"-C", directory}, arguments...)
	command := exec.CommandContext(commandContext, validator.gitPath, args...)
	command.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"GIT_OPTIONAL_LOCKS=0",
	)
	stdout := &limitedBuffer{limit: maxGitOutputBytes}
	stderr := &limitedBuffer{limit: maxGitOutputBytes}
	command.Stdout = stdout
	command.Stderr = stderr
	command.WaitDelay = 2 * time.Second

	err := command.Run()
	if commandContext.Err() != nil {
		return "", ErrGitTimeout
	}
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return "", fmt.Errorf("%w: %s exited with code %d",
				ErrGitCommandFailed, arguments[0], exitError.ExitCode())
		}
		return "", fmt.Errorf("%w: %s: %v", ErrGitCommandFailed, arguments[0], err)
	}
	return stdout.String(), nil
}

func resolveGitPath(rootPath, rawPath string) (string, error) {
	if rawPath == "" {
		return "", errors.New("empty git path")
	}
	candidate := rawPath
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(rootPath, candidate)
	}
	info, err := os.Stat(candidate)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", candidate)
	}
	return security.ResolveRealPath(candidate)
}

func equalPaths(left, right string) bool {
	left = filepath.Clean(left)
	right = filepath.Clean(right)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

func trustedExecutable(path string) bool {
	if runtime.GOOS != "windows" {
		return true
	}
	extension := strings.ToLower(filepath.Ext(path))
	return extension == ".exe" || extension == ".com"
}

type limitedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (writer *limitedBuffer) Write(chunk []byte) (int, error) {
	remaining := writer.limit - writer.buffer.Len()
	if remaining > 0 {
		if len(chunk) > remaining {
			writer.buffer.Write(chunk[:remaining])
		} else {
			writer.buffer.Write(chunk)
		}
	}
	return len(chunk), nil
}

func (writer *limitedBuffer) String() string { return writer.buffer.String() }
