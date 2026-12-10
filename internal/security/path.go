// Package security 提供路径白名单校验、Token 生成与日志脱敏。
//
// 路径白名单是本项目的第一道安全边界：Worker 只能操作配置里明确列出的目录。
// 规则见 docs/security-design.md 第 3 节，Hub 与 Worker 使用同一套语义。
//
// 设计要点（均由实测确认，见 docs/agent-design.md 14.5）：
//   - 用 filepath.Rel 判断包含关系，不用字符串前缀比较
//   - Rel 报错（跨卷 / UNC / 不同根）一律拒绝，不 fallback
//   - UNC 路径与设备前缀（\\?\、\\.\）直接拒绝
package security

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	// ErrPathOutsideRoots 表示目标路径不在任何授权根目录内。
	ErrPathOutsideRoots = errors.New("path is outside allowed roots")
	// ErrPathContainsParentRef 表示原始输入含 ".."，直接拒绝而不是清洗后放行。
	ErrPathContainsParentRef = errors.New("path contains parent directory reference")
	// ErrPathNotAbsolute 表示目标路径不是绝对路径。
	ErrPathNotAbsolute = errors.New("path is not absolute")
	// ErrPathIsUNC 表示目标路径是 UNC 或设备路径。
	ErrPathIsUNC = errors.New("UNC and device paths are not allowed")
	// ErrPathEmpty 表示输入为空或只有空白字符。
	//
	// 必须显式拒绝：filepath.Abs("") 会返回当前工作目录，
	// 空输入因此可能被误判成「合法绝对路径」。
	ErrPathEmpty = errors.New("path is empty")
)

// PathChecker 判断路径是否落在授权根目录内。
type PathChecker struct {
	// roots 是规范化后的根目录（正斜杠、无尾部分隔符、已解析符号链接）。
	roots []string
}

// NewPathChecker 创建检查器。根目录不存在时返回错误——配置写错不应该静默通过。
//
// resolveSymlinks 为 false 时跳过 EvalSymlinks（仅用于根目录尚不存在的场景，如首次建项目前）。
func NewPathChecker(roots []string, resolveSymlinks bool) (*PathChecker, error) {
	if len(roots) == 0 {
		return nil, errors.New("allowed roots is empty")
	}

	normalizedRoots := make([]string, 0, len(roots))
	for _, rootPath := range roots {
		normalized, err := normalizePath(rootPath, resolveSymlinks)
		if err != nil {
			return nil, fmt.Errorf("normalize allowed root %q: %w", rootPath, err)
		}
		normalizedRoots = append(normalizedRoots, normalized)
	}
	return &PathChecker{roots: normalizedRoots}, nil
}

// Roots 返回规范化后的根目录，便于日志与 /system/info 展示。
func (checker *PathChecker) Roots() []string {
	copied := make([]string, len(checker.roots))
	copy(copied, checker.roots)
	return copied
}

// Check 判断 targetPath 是否可操作。
//
// 判定顺序（任一失败即拒绝）：
//  1. 原始输入不得为空
//  2. 原始输入不得含 ".."
//  3. 不得是 UNC 或设备路径
//  4. 必须是绝对路径
//  5. 规范化（含符号链接解析）
//  6. 对每个根目录用 filepath.Rel 判断是否被包含；Rel 报错即拒绝
func (checker *PathChecker) Check(targetPath string) error {
	_, err := checker.check(targetPath, true)
	return err
}

// AuthorizeLexical 做纯词法校验并返回规范化路径，全程不接触文件系统。
//
// 用于 Hub 侧的项目登记：Hub 只回答「这个路径字符串是否落在 allowed_roots 内」，
// 不解析符号链接、不检查目录是否存在、不执行 git。
// 真实目录、symlink / junction 逃逸、Git 工作区由 Worker 在领取任务时验证
// （职责切分见 docs/security-design.md 3.2）。
//
// 返回的规范化形式（绝对、正斜杠、无尾部分隔符）同时是 root_path_key 的输入，
// 因此「校验的路径」与「入库的路径」保证是同一个值。
func (checker *PathChecker) AuthorizeLexical(targetPath string) (string, error) {
	return checker.check(targetPath, false)
}

// check 是 Check 与 AuthorizeLexical 的共同实现。
// resolveSymlinks 决定是否解析符号链接：Hub 项目登记传 false，Worker 侧校验传 true。
func (checker *PathChecker) check(targetPath string, resolveSymlinks bool) (string, error) {
	if strings.TrimSpace(targetPath) == "" {
		return "", ErrPathEmpty
	}
	if containsParentReference(targetPath) {
		return "", fmt.Errorf("%w: %s", ErrPathContainsParentRef, targetPath)
	}
	if isUNCPath(targetPath) {
		return "", fmt.Errorf("%w: %s", ErrPathIsUNC, targetPath)
	}
	if !filepath.IsAbs(targetPath) {
		return "", fmt.Errorf("%w: %s", ErrPathNotAbsolute, targetPath)
	}

	normalized, err := normalizePath(targetPath, resolveSymlinks)
	if err != nil {
		return "", fmt.Errorf("normalize target path %q: %w", targetPath, err)
	}

	for _, rootPath := range checker.roots {
		if isContained(rootPath, normalized) {
			return normalized, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrPathOutsideRoots, targetPath)
}

// IsAllowed 是 Check 的布尔形式，方便在 handler 里用。
func (checker *PathChecker) IsAllowed(targetPath string) bool {
	return checker.Check(targetPath) == nil
}

// isContained 判断 target 是否等于 root 或位于 root 之下。
//
// 用 filepath.Rel 而不是字符串前缀：实测 `D:\.AcmpJobX\proj` 与根 `D:\.AcmpJob`
// 前缀相同但完全不是子目录，前缀比较会误判为允许。
func isContained(rootPath, targetPath string) bool {
	left := filepath.Clean(rootPath)
	right := filepath.Clean(targetPath)
	if runtime.GOOS == "windows" {
		// Windows 路径大小写不敏感；Rel 按元素比较，先统一大小写。
		left = strings.ToLower(left)
		right = strings.ToLower(right)
	}
	relativePath, err := filepath.Rel(left, right)
	if err != nil {
		// 跨卷、UNC、不同根：无法建立相对关系，一律拒绝，不做任何 fallback。
		return false
	}
	if relativePath == "." {
		return true // target 就是 root 本身
	}
	if relativePath == ".." {
		return false
	}
	if strings.HasPrefix(relativePath, ".."+string(filepath.Separator)) {
		return false
	}
	// Rel 在 Windows 上不会返回绝对路径，但跨盘符以外的异常情况仍做保护
	return !filepath.IsAbs(relativePath)
}

// containsParentReference 只检查原始输入的路径组件里是否有 ".."。
// 不清洗后再判断：a/../../b 清洗后可能落在合法位置，但意图可疑，直接拒绝更可靠。
func containsParentReference(targetPath string) bool {
	slashed := strings.ReplaceAll(targetPath, "\\", "/")
	for _, component := range strings.Split(slashed, "/") {
		if component == ".." {
			return true
		}
	}
	return false
}

// isUNCPath 判断是否为 UNC（\\server\share）或设备路径（\\?\、\\.\）。
//
// 网络共享不在授权范围：它的内容不由本机 ACL 保护，且 EvalSymlinks 在 UNC 上的
// 行为不可靠，无法保证白名单判定的准确性。
func isUNCPath(targetPath string) bool {
	return strings.HasPrefix(targetPath, `\\`) || strings.HasPrefix(targetPath, `//`)
}

// normalizePath 把路径统一成「绝对、正斜杠、无尾部分隔符、解析符号链接」的形式。
func normalizePath(targetPath string, resolveSymlinks bool) (string, error) {
	absolutePath, err := filepath.Abs(targetPath)
	if err != nil {
		return "", fmt.Errorf("make absolute: %w", err)
	}

	if resolveSymlinks {
		resolvedPath, resolveErr := filepath.EvalSymlinks(absolutePath)
		if resolveErr != nil {
			// 路径尚不存在时退化为按字面值规范化：创建项目前目录可能还没建，
			// 校验不应因此失败到无法给出明确原因。
			if !errors.Is(resolveErr, os.ErrNotExist) {
				return "", fmt.Errorf("resolve symlinks: %w", resolveErr)
			}
		} else {
			absolutePath = resolvedPath
		}
	}

	cleaned := filepath.ToSlash(filepath.Clean(absolutePath))
	if len(cleaned) > 1 && strings.HasSuffix(cleaned, "/") {
		trimmed := strings.TrimSuffix(cleaned, "/")
		// 盘符根（C:/、D:/）去掉尾斜杠会退化成 "C:"，那是「当前盘上的相对路径」，
		// 语义完全不同。允许根目录是整块盘时必须保留斜杠。
		if !isVolumeRootPrefix(trimmed) {
			cleaned = trimmed
		}
	}
	return cleaned, nil
}

// isVolumeRootPrefix 判断去掉尾斜杠后是否只剩盘符（"C:"）。
func isVolumeRootPrefix(pathValue string) bool {
	if len(pathValue) != 2 || pathValue[1] != ':' {
		return false
	}
	driveLetter := pathValue[0]
	return (driveLetter >= 'a' && driveLetter <= 'z') || (driveLetter >= 'A' && driveLetter <= 'Z')
}

// EqualPathFold 按 Windows 语义比较两个已规范化路径（大小写不敏感）。
func EqualPathFold(left, right string) bool {
	return strings.EqualFold(strings.ReplaceAll(left, "\\", "/"), strings.ReplaceAll(right, "\\", "/"))
}

// PathWithinRoot 判断 target 是否等于 root 或位于 root 之下。
//
// 两个路径都应来自真实物理路径解析（security.ResolveRealPath）或同一个
// 可信来源；函数只做包含判定，不解析符号链接。
func PathWithinRoot(rootPath, targetPath string) bool {
	if strings.TrimSpace(rootPath) == "" || strings.TrimSpace(targetPath) == "" {
		return false
	}
	return isContained(filepath.Clean(rootPath), filepath.Clean(targetPath))
}
