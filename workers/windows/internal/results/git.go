package results

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/security"
)

const (
	defaultGitTimeout    = 20 * time.Second
	maxGitReadBytes      = 4 << 20
	maxUntrackedHashSize = 2 << 20
)

var (
	// ErrGitReadOnlyViolation 表示试图通过本模块执行非只读 Git 命令。
	ErrGitReadOnlyViolation = errors.New("git command is not read-only")
	// ErrGitBaselineUnavailable 表示执行前无法建立 Git 基线。
	ErrGitBaselineUnavailable = errors.New("git baseline is unavailable")
)

// GitRunner 用固定可执行文件执行只读 Git 命令，不经过 shell。
type GitRunner struct {
	path    string
	timeout time.Duration
}

// NewGitRunner 校验并固定 git 路径。
func NewGitRunner(gitPath string, timeout time.Duration) (*GitRunner, error) {
	trimmed := strings.TrimSpace(gitPath)
	if trimmed == "" {
		return nil, errors.New("git path must not be empty")
	}
	info, err := os.Stat(trimmed)
	if err != nil || info.IsDir() {
		return nil, fmt.Errorf("git path is unavailable: %s", trimmed)
	}
	if timeout <= 0 {
		timeout = defaultGitTimeout
	}
	return &GitRunner{path: trimmed, timeout: timeout}, nil
}

// readOnlyCommands 是允许执行的 Git 子命令白名单。
var readOnlyCommands = map[string]struct{}{
	"status":    {},
	"diff":      {},
	"rev-parse": {},
	"ls-files":  {},
	"log":       {},
	"show":      {},
}

func (runner *GitRunner) readOnly(ctx context.Context, directory string, arguments ...string) (string, error) {
	if len(arguments) == 0 {
		return "", errors.New("git arguments must not be empty")
	}
	if _, allowed := readOnlyCommands[arguments[0]]; !allowed {
		return "", fmt.Errorf("%w: %s", ErrGitReadOnlyViolation, arguments[0])
	}
	commandContext, cancel := context.WithTimeout(ctx, runner.timeout)
	defer cancel()

	args := append([]string{"-C", directory}, arguments...)
	command := exec.CommandContext(commandContext, runner.path, args...)
	command.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"GIT_OPTIONAL_LOCKS=0",
	)
	command.WaitDelay = 2 * time.Second
	stdout := &boundedBuffer{limit: maxGitReadBytes}
	stderr := &boundedBuffer{limit: 64 << 10}
	command.Stdout = stdout
	command.Stderr = stderr
	err := command.Run()
	if commandContext.Err() != nil {
		return "", fmt.Errorf("git %s timed out", arguments[0])
	}
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return "", fmt.Errorf("git %s exited with code %d", arguments[0], exitError.ExitCode())
		}
		return "", fmt.Errorf("git %s failed: %v", arguments[0], err)
	}
	return stdout.String(), nil
}

// GitBaseline 是执行前的工作区快照，用于区分用户原有修改与 Agent 新产生的修改。
type GitBaseline struct {
	Root       string
	HeadCommit string
	Status     string
	Changes    map[string]string
	CapturedAt time.Time
}

// GitChanges 是执行后的差异与逐文件分类。
type GitChanges struct {
	Diff       string
	Status     string
	HeadCommit string
	Files      []ChangedFile
	Mixed      bool
}

// ChangedFile 描述一个变化文件及其来源分类。
type ChangedFile struct {
	Path           string
	StatusCode     string
	Classification string
}

// 文件来源分类。
const (
	ChangeAgent       = "agent"
	ChangePreexisting = "preexisting"
	ChangeMixed       = "mixed"
	ChangeUserRemoved = "user_reverted"
)

// CaptureGitBaseline 记录执行前的 status、HEAD 与逐文件内容哈希。
//
// 只执行 status / diff / rev-parse；不修改工作区。
func CaptureGitBaseline(ctx context.Context, runner *GitRunner, root string) (*GitBaseline, error) {
	if runner == nil {
		return nil, ErrGitBaselineUnavailable
	}
	status, _, changes, err := readGitState(ctx, runner, root)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGitBaselineUnavailable, err)
	}
	headCommit, err := runner.readOnly(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGitBaselineUnavailable, err)
	}
	return &GitBaseline{
		Root:       root,
		HeadCommit: strings.TrimSpace(headCommit),
		Status:     status,
		Changes:    changes,
		CapturedAt: time.Now().UTC(),
	}, nil
}

// CollectGitChanges 计算执行后的差异，并按文件标注来源。
func CollectGitChanges(
	ctx context.Context, runner *GitRunner, baseline *GitBaseline, root string,
) (*GitChanges, error) {
	status, entries, current, err := readGitState(ctx, runner, root)
	if err != nil {
		return nil, err
	}
	headCommit, err := runner.readOnly(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	diff, err := runner.readOnly(ctx, root, "diff", "HEAD")
	if err != nil {
		return nil, err
	}

	changes := &GitChanges{
		Diff:       security.Redact(diff),
		Status:     security.Redact(status),
		HeadCommit: strings.TrimSpace(headCommit),
	}
	paths := make([]string, 0, len(current)+len(baseline.Changes))
	seen := make(map[string]struct{})
	for path := range current {
		paths = append(paths, path)
		seen[path] = struct{}{}
	}
	for path := range baseline.Changes {
		if _, ok := seen[path]; !ok {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)

	for _, path := range paths {
		currentHash, inCurrent := current[path]
		baselineHash, inBaseline := baseline.Changes[path]
		file := ChangedFile{Path: path, StatusCode: statusCodeFor(entries, path)}
		switch {
		case inCurrent && !inBaseline:
			file.Classification = ChangeAgent
		case !inCurrent && inBaseline:
			file.Classification = ChangeUserRemoved
		case currentHash == baselineHash:
			file.Classification = ChangePreexisting
		default:
			file.Classification = ChangeMixed
			changes.Mixed = true
		}
		changes.Files = append(changes.Files, file)
	}
	return changes, nil
}

// gitStatusEntry 是一条 porcelain 状态；Code 是两字符状态码。
type gitStatusEntry struct {
	Code string
	Path string
}

// readGitState 读取 -z 格式状态，避免非 ASCII 路径被 Git 转义后无法定位文件。
func readGitState(
	ctx context.Context, runner *GitRunner, root string,
) (string, []gitStatusEntry, map[string]string, error) {
	rawStatus, err := runner.readOnly(ctx, root, "status", "--porcelain=v1", "-uall", "-z")
	if err != nil {
		return "", nil, nil, err
	}
	entries := parsePorcelainStatus(rawStatus)
	changes := make(map[string]string, len(entries))
	readableStatus := &strings.Builder{}
	for _, entry := range entries {
		hash, hashErr := hashChangedPath(ctx, runner, root, entry.Path)
		if hashErr != nil {
			return "", nil, nil, hashErr
		}
		changes[entry.Path] = hash
		readableStatus.WriteString(entry.Code)
		readableStatus.WriteString(" ")
		readableStatus.WriteString(entry.Path)
		readableStatus.WriteString("\n")
	}
	return readableStatus.String(), entries, changes, nil
}

func parsePorcelainStatus(raw string) []gitStatusEntry {
	fields := strings.Split(raw, "\x00")
	entries := make([]gitStatusEntry, 0, len(fields))
	for index := 0; index < len(fields); index++ {
		field := fields[index]
		if len(field) < 4 {
			continue
		}
		code := field[:2]
		path := field[3:]
		if path == "" {
			continue
		}
		entries = append(entries, gitStatusEntry{Code: code, Path: path})
		if strings.HasPrefix(code, "R") || strings.HasPrefix(code, "C") {
			// -z 格式里重命名的旧路径是紧随其后的独立字段。
			index++
		}
	}
	return entries
}

func statusCodeFor(entries []gitStatusEntry, path string) string {
	for _, entry := range entries {
		if entry.Path == path {
			return entry.Code
		}
	}
	return ""
}

func hashChangedPath(
	ctx context.Context, runner *GitRunner, root, path string,
) (string, error) {
	diff, err := runner.readOnly(ctx, root, "diff", "HEAD", "--", path)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(diff) != "" {
		sum := sha256.Sum256([]byte(diff))
		return hex.EncodeToString(sum[:]), nil
	}
	// 未跟踪文件不会出现在 git diff 中，用文件内容哈希代替。
	fullPath := filepath.Join(root, filepath.FromSlash(path))
	info, statErr := os.Lstat(fullPath)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return "", nil
		}
		return "", statErr
	}
	if !info.Mode().IsRegular() || info.Size() > maxUntrackedHashSize {
		return "size:" + strconv.FormatInt(info.Size(), 10), nil
	}
	file, openErr := os.Open(fullPath)
	if openErr != nil {
		return "", openErr
	}
	defer file.Close()
	hasher := sha256.New()
	if _, copyErr := io.Copy(hasher, io.LimitReader(file, maxUntrackedHashSize)); copyErr != nil {
		return "", copyErr
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

type boundedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (writer *boundedBuffer) Write(chunk []byte) (int, error) {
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

func (writer *boundedBuffer) String() string { return writer.buffer.String() }

// CollectUnclassifiedGitChanges 在没有基线时读取当前差异，并把所有变化标记为 mixed。
//
// 这是诚实降级：无法区分用户原有修改与 Agent 新产生的修改时，不能声称全部是 Agent 产物。
func CollectUnclassifiedGitChanges(
	ctx context.Context, runner *GitRunner, root string,
) (*GitChanges, error) {
	status, entries, current, err := readGitState(ctx, runner, root)
	if err != nil {
		return nil, err
	}
	headCommit, err := runner.readOnly(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	diff, err := runner.readOnly(ctx, root, "diff", "HEAD")
	if err != nil {
		return nil, err
	}
	changes := &GitChanges{
		Diff:       security.Redact(diff),
		Status:     security.Redact(status),
		HeadCommit: strings.TrimSpace(headCommit),
		Mixed:      len(current) > 0,
	}
	paths := make([]string, 0, len(current))
	for path := range current {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		changes.Files = append(changes.Files, ChangedFile{
			Path:           path,
			StatusCode:     statusCodeFor(entries, path),
			Classification: ChangeMixed,
		})
	}
	return changes, nil
}
