package security

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// newLexicalChecker 构造不做符号链接解析的检查器。
//
// 项目登记场景必须用这种检查器：Hub 不允许为了校验路径去碰文件系统，
// 所以测试里的根目录也不创建（存在与否不应影响结果）。
func newLexicalChecker(t *testing.T, roots ...string) *PathChecker {
	t.Helper()
	checker, err := NewPathChecker(roots, false)
	if err != nil {
		t.Fatalf("NewPathChecker: %v", err)
	}
	return checker
}

func TestAuthorizeLexicalAllowsDescendants(t *testing.T) {
	basePath := t.TempDir()
	rootPath := filepath.Join(basePath, "allowed-root")
	checker := newLexicalChecker(t, rootPath)

	insidePaths := []string{
		rootPath,
		filepath.Join(rootPath, "project-a"),
		filepath.Join(rootPath, "a", "b", "c"),
	}
	for _, targetPath := range insidePaths {
		normalized, err := checker.AuthorizeLexical(targetPath)
		if err != nil {
			t.Errorf("expected %q to be authorized, got %v", targetPath, err)
			continue
		}
		if normalized != filepath.ToSlash(filepath.Clean(targetPath)) {
			t.Errorf("normalized(%q) = %q, want %q",
				targetPath, normalized, filepath.ToSlash(filepath.Clean(targetPath)))
		}
	}
}

// 授权不依赖目录存在：根与目标都没有创建，仍应通过。
// 这条用例明确区分「词法授权」与「真实文件系统检查」。
func TestAuthorizeLexicalDoesNotRequireExistingDirectory(t *testing.T) {
	basePath := t.TempDir()
	rootPath := filepath.Join(basePath, "not-created-root")
	targetPath := filepath.Join(rootPath, "not-created-project")
	checker := newLexicalChecker(t, rootPath)

	if _, err := checker.AuthorizeLexical(targetPath); err != nil {
		t.Fatalf("lexical check must not require an existing directory, got %v", err)
	}
}

func TestAuthorizeLexicalRejectsEscapes(t *testing.T) {
	basePath := t.TempDir()
	rootPath := filepath.Join(basePath, "allowed-root")
	siblingPath := filepath.Join(basePath, "allowed-root-other")
	checker := newLexicalChecker(t, rootPath)

	cases := []struct {
		name       string
		targetPath string
		expected   error
	}{
		{
			name:       "parent reference",
			targetPath: rootPath + string(filepath.Separator) + ".." + string(filepath.Separator) + "outside",
			expected:   ErrPathContainsParentRef,
		},
		{
			name:       "relative path",
			targetPath: "project-a",
			expected:   ErrPathNotAbsolute,
		},
		{
			name:       "empty path",
			targetPath: "",
			expected:   ErrPathEmpty,
		},
		{
			name:       "whitespace path",
			targetPath: "   ",
			expected:   ErrPathEmpty,
		},
		{
			name:       "UNC path",
			targetPath: `\\server\share\project`,
			expected:   ErrPathIsUNC,
		},
		{
			name:       "device path",
			targetPath: `\\?\D:\project`,
			expected:   ErrPathIsUNC,
		},
		{
			name:       "sibling with shared prefix",
			targetPath: siblingPath,
			expected:   ErrPathOutsideRoots,
		},
		{
			name:       "parent directory",
			targetPath: basePath,
			expected:   ErrPathOutsideRoots,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := checker.AuthorizeLexical(testCase.targetPath)
			if !errors.Is(err, testCase.expected) {
				t.Fatalf("AuthorizeLexical(%q) = %v, want %v",
					testCase.targetPath, err, testCase.expected)
			}
		})
	}
}

// 大小写语义按平台断言，而不是跳过：
//   - Windows：filepath.Rel 大小写不敏感 → 允许
//   - POSIX  ：大小写不同就是不同目录 → 拒绝
func TestAuthorizeLexicalCaseSensitivityFollowsPlatform(t *testing.T) {
	rootPath := t.TempDir()
	checker := newLexicalChecker(t, rootPath)
	targetPath := strings.ToUpper(rootPath)

	_, err := checker.AuthorizeLexical(targetPath)
	if runtime.GOOS == "windows" {
		if err != nil {
			t.Fatalf("Windows should treat %q as inside %q, got %v", targetPath, rootPath, err)
		}
		return
	}
	if !errors.Is(err, ErrPathOutsideRoots) {
		t.Fatalf("POSIX should treat %q as outside %q, got %v", targetPath, rootPath, err)
	}
}

// 盘符根不能在规范化时退化成 "D:"（那是「当前盘上的相对路径」）。
func TestAuthorizeLexicalKeepsVolumeRootSeparator(t *testing.T) {
	if runtime.GOOS == "windows" {
		checker := newLexicalChecker(t, `D:\`)

		normalizedRoot, err := checker.AuthorizeLexical(`D:\`)
		if err != nil {
			t.Fatalf("authorize volume root: %v", err)
		}
		if normalizedRoot != "D:/" {
			t.Fatalf("volume root normalized to %q, want %q", normalizedRoot, "D:/")
		}

		// 盘上的任意子路径都必须被同一根包含
		if _, err := checker.AuthorizeLexical(`D:\work\proj`); err != nil {
			t.Fatalf("expected path on D: to be authorized, got %v", err)
		}

		// 跨盘符必须拒绝
		if _, err := checker.AuthorizeLexical(`C:\Windows`); !errors.Is(err, ErrPathOutsideRoots) {
			t.Fatalf("expected cross-volume path to be rejected, got %v", err)
		}
		return
	}

	// POSIX：单一根，根本身规范化为 "/"
	checker := newLexicalChecker(t, "/")
	normalizedRoot, err := checker.AuthorizeLexical("/")
	if err != nil {
		t.Fatalf("authorize POSIX root: %v", err)
	}
	if normalizedRoot != "/" {
		t.Fatalf("POSIX root normalized to %q, want %q", normalizedRoot, "/")
	}
}

// 回归：Check 以前会把空串经 filepath.Abs 变成当前工作目录，
// 若白名单恰好包含 cwd 就会误放行。现在必须明确拒绝。
func TestCheckRejectsEmptyPath(t *testing.T) {
	checker := newLexicalChecker(t, t.TempDir())

	for _, emptyValue := range []string{"", " ", "\t"} {
		if err := checker.Check(emptyValue); !errors.Is(err, ErrPathEmpty) {
			t.Errorf("Check(%q) = %v, want ErrPathEmpty", emptyValue, err)
		}
		if _, err := checker.AuthorizeLexical(emptyValue); !errors.Is(err, ErrPathEmpty) {
			t.Errorf("AuthorizeLexical(%q) = %v, want ErrPathEmpty", emptyValue, err)
		}
	}
}
