// Package verify 提供 Worker 端的项目路径、Git 工作区与数据目录安全验证。
//
// allowed_roots 只是应用层授权，不是操作系统沙箱。
package verify

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/acmpjob/ai-agent-platform/internal/security"
)

var (
	// ErrProjectRootInvalid 表示项目路径不满足存在性、目录或格式要求。
	ErrProjectRootInvalid = errors.New("project root is invalid")
	// ErrProjectOutsideAllowedRoots 表示项目真实路径不在任何 allowed_root 下。
	ErrProjectOutsideAllowedRoots = errors.New("project root is outside allowed roots")
	// ErrDataDirIsolation 表示 data_dir 与 allowed_roots 在物理路径上重叠。
	ErrDataDirIsolation = errors.New("data_dir overlaps allowed roots")
)

// ProjectPath 是路径验证通过后的真实路径信息。
type ProjectPath struct {
	Root         string
	MatchedRoot  string
	AllowedRoots []string
}

// ValidateProjectRoot 解析项目根与所有 allowed_roots 的真实物理路径，
// 并要求项目根位于至少一个 allowed_root 之下。
func ValidateProjectRoot(rootPath string, allowedRoots []string) (*ProjectPath, error) {
	if err := validateRawPath(rootPath, "project root"); err != nil {
		return nil, err
	}
	if len(allowedRoots) == 0 {
		return nil, fmt.Errorf("%w: allowed_roots must not be empty", ErrProjectRootInvalid)
	}

	info, err := os.Stat(rootPath)
	if err != nil {
		return nil, fmt.Errorf("%w: stat %s: %v", ErrProjectRootInvalid, rootPath, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a directory", ErrProjectRootInvalid, rootPath)
	}
	realRoot, err := security.ResolveRealPath(rootPath)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve %s: %v", ErrProjectRootInvalid, rootPath, err)
	}

	resolvedRoots := make([]string, 0, len(allowedRoots))
	matched := ""
	for _, allowedRoot := range allowedRoots {
		if err := validateRawPath(allowedRoot, "allowed_root"); err != nil {
			return nil, err
		}
		rootInfo, err := os.Stat(allowedRoot)
		if err != nil {
			return nil, fmt.Errorf("%w: stat allowed_root %s: %v",
				ErrProjectRootInvalid, allowedRoot, err)
		}
		if !rootInfo.IsDir() {
			return nil, fmt.Errorf("%w: allowed_root %s is not a directory",
				ErrProjectRootInvalid, allowedRoot)
		}
		realAllowedRoot, err := security.ResolveRealPath(allowedRoot)
		if err != nil {
			return nil, fmt.Errorf("%w: resolve allowed_root %s: %v",
				ErrProjectRootInvalid, allowedRoot, err)
		}
		resolvedRoots = append(resolvedRoots, realAllowedRoot)
		if matched == "" && security.PathWithinRoot(realAllowedRoot, realRoot) {
			matched = realAllowedRoot
		}
	}
	if matched == "" {
		return nil, fmt.Errorf("%w: %s", ErrProjectOutsideAllowedRoots, realRoot)
	}
	return &ProjectPath{
		Root:         realRoot,
		MatchedRoot:  matched,
		AllowedRoots: resolvedRoots,
	}, nil
}

// Revalidate 在启动子进程前重新解析并验证一次；不能消除所有 TOCTOU，
// 但可缩小验证与使用之间的窗口。
func (project *ProjectPath) Revalidate() error {
	if project == nil {
		return fmt.Errorf("%w: project path is nil", ErrProjectRootInvalid)
	}
	_, err := ValidateProjectRoot(project.Root, project.AllowedRoots)
	return err
}

// ValidateDataDirIsolation 要求 data_dir 与 allowed_roots 都真实存在、可解析，
// 且物理路径互不包含。双向检查，避免凭据目录落入 Agent 可写范围。
func ValidateDataDirIsolation(dataDir string, allowedRoots []string) error {
	if err := validateRawPath(dataDir, "data_dir"); err != nil {
		return fmt.Errorf("%w: %v", ErrDataDirIsolation, err)
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		return fmt.Errorf("%w: stat data_dir: %v", ErrDataDirIsolation, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: data_dir is not a directory", ErrDataDirIsolation)
	}
	realDataDir, err := security.ResolveRealPath(dataDir)
	if err != nil {
		return fmt.Errorf("%w: resolve data_dir: %v", ErrDataDirIsolation, err)
	}

	for _, allowedRoot := range allowedRoots {
		if err := validateRawPath(allowedRoot, "allowed_root"); err != nil {
			return fmt.Errorf("%w: %v", ErrDataDirIsolation, err)
		}
		rootInfo, err := os.Stat(allowedRoot)
		if err != nil {
			return fmt.Errorf("%w: stat allowed_root %s: %v",
				ErrDataDirIsolation, allowedRoot, err)
		}
		if !rootInfo.IsDir() {
			return fmt.Errorf("%w: allowed_root %s is not a directory",
				ErrDataDirIsolation, allowedRoot)
		}
		realAllowedRoot, err := security.ResolveRealPath(allowedRoot)
		if err != nil {
			return fmt.Errorf("%w: resolve allowed_root %s: %v",
				ErrDataDirIsolation, allowedRoot, err)
		}
		if security.PathWithinRoot(realDataDir, realAllowedRoot) ||
			security.PathWithinRoot(realAllowedRoot, realDataDir) {
			return fmt.Errorf("%w: data_dir %s and allowed_root %s overlap",
				ErrDataDirIsolation, realDataDir, realAllowedRoot)
		}
	}
	return nil
}

func validateRawPath(rawPath, label string) error {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return fmt.Errorf("%w: %s must not be empty", ErrProjectRootInvalid, label)
	}
	if strings.HasPrefix(trimmed, `\\`) || strings.HasPrefix(trimmed, `//`) {
		return fmt.Errorf("%w: %s must not be a UNC or device path",
			ErrProjectRootInvalid, label)
	}
	if !filepath.IsAbs(trimmed) {
		return fmt.Errorf("%w: %s must be absolute", ErrProjectRootInvalid, label)
	}
	for _, component := range strings.Split(strings.ReplaceAll(trimmed, "\\", "/"), "/") {
		if component == ".." {
			return fmt.Errorf("%w: %s must not contain '..'", ErrProjectRootInvalid, label)
		}
	}
	return nil
}
