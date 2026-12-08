package security

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Windows 上创建 junction 需要额外权限，这里只测纯路径逻辑；
// junction / symlink 的逃逸用例在第三阶段用真实目录补（见 docs/security-design.md 3.3）。
func testRoot(t *testing.T) string {
	t.Helper()
	rootPath := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rootPath, "project-a"), 0o755); err != nil {
		t.Fatalf("create project dir: %v", err)
	}
	return rootPath
}

func newChecker(t *testing.T, roots ...string) *PathChecker {
	t.Helper()
	checker, err := NewPathChecker(roots, true)
	if err != nil {
		t.Fatalf("NewPathChecker: %v", err)
	}
	return checker
}

func TestCheckAllowsChildPath(t *testing.T) {
	rootPath := testRoot(t)
	checker := newChecker(t, rootPath)

	if err := checker.Check(filepath.Join(rootPath, "project-a")); err != nil {
		t.Fatalf("expected child path to be allowed, got %v", err)
	}
}

func TestCheckAllowsRootItself(t *testing.T) {
	rootPath := testRoot(t)
	checker := newChecker(t, rootPath)

	if err := checker.Check(rootPath); err != nil {
		t.Fatalf("expected root itself to be allowed, got %v", err)
	}
}

func TestCheckRejectsParentReference(t *testing.T) {
	rootPath := testRoot(t)
	checker := newChecker(t, rootPath)

	// 不能用 filepath.Join 构造：它会 Clean 掉 ".."，测不到目标分支。
	escapingPath := rootPath + string(filepath.Separator) + "project-a" +
		string(filepath.Separator) + ".." + string(filepath.Separator) + "etc"

	if err := checker.Check(escapingPath); !errors.Is(err, ErrPathContainsParentRef) {
		t.Fatalf("expected ErrPathContainsParentRef, got %v", err)
	}
}

// 这是本次审查的核心用例：相似前缀目录必须被拒绝。
// 实测 `Rel(D:\.AcmpJob, D:\.AcmpJobX\proj)` = `..\AcmpJobX\proj`。
func TestCheckRejectsSiblingWithSharedPrefix(t *testing.T) {
	basePath := t.TempDir()
	rootPath := filepath.Join(basePath, "acmp")
	siblingPath := filepath.Join(basePath, "acmp-other")
	for _, dirPath := range []string{rootPath, siblingPath} {
		if err := os.MkdirAll(dirPath, 0o755); err != nil {
			t.Fatalf("create dir %s: %v", dirPath, err)
		}
	}

	checker := newChecker(t, rootPath)

	if err := checker.Check(siblingPath); !errors.Is(err, ErrPathOutsideRoots) {
		t.Fatalf("expected sibling with shared prefix to be rejected, got %v", err)
	}
}

func TestCheckRejectsParentAsTarget(t *testing.T) {
	rootPath := testRoot(t)
	checker := newChecker(t, rootPath)

	if err := checker.Check(filepath.Dir(rootPath)); !errors.Is(err, ErrPathOutsideRoots) {
		t.Fatalf("expected parent dir to be rejected, got %v", err)
	}
}

func TestCheckRejectsRelativePath(t *testing.T) {
	rootPath := testRoot(t)
	checker := newChecker(t, rootPath)

	if err := checker.Check("project-a"); !errors.Is(err, ErrPathNotAbsolute) {
		t.Fatalf("expected ErrPathNotAbsolute, got %v", err)
	}
}

func TestCheckRejectsUNCAndDevicePaths(t *testing.T) {
	rootPath := testRoot(t)
	checker := newChecker(t, rootPath)

	uncPaths := []string{
		`\\server\share\project`,
		`//server/share/project`,
		`\\?\D:\.AcmpJob\project`,
		`\\.\PhysicalDrive0`,
	}
	for _, uncPath := range uncPaths {
		if err := checker.Check(uncPath); !errors.Is(err, ErrPathIsUNC) {
			t.Errorf("expected ErrPathIsUNC for %q, got %v", uncPath, err)
		}
	}
}

func TestCheckIsCaseInsensitive(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("case-insensitive comparison is Windows-specific")
	}
	rootPath := testRoot(t)
	childPath := filepath.Join(rootPath, "project-a")
	checker := newChecker(t, rootPath)

	for _, variant := range []string{childPath, toUpper(childPath), toLower(childPath)} {
		if err := checker.Check(variant); err != nil {
			t.Errorf("expected %q to be allowed, got %v", variant, err)
		}
	}
}

func toUpper(value string) string {
	result := make([]rune, 0, len(value))
	for _, character := range value {
		if character >= 'a' && character <= 'z' {
			character = character - 'a' + 'A'
		}
		result = append(result, character)
	}
	return string(result)
}

func toLower(value string) string {
	result := make([]rune, 0, len(value))
	for _, character := range value {
		if character >= 'A' && character <= 'Z' {
			character = character - 'A' + 'a'
		}
		result = append(result, character)
	}
	return string(result)
}

func TestNewPathCheckerRequiresRoots(t *testing.T) {
	if _, err := NewPathChecker(nil, true); err == nil {
		t.Fatal("expected error for empty roots")
	}
}

func TestMultipleRoots(t *testing.T) {
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	checker := newChecker(t, firstRoot, secondRoot)

	for _, rootPath := range []string{firstRoot, secondRoot} {
		childPath := filepath.Join(rootPath, "nested")
		if err := os.MkdirAll(childPath, 0o755); err != nil {
			t.Fatalf("create nested: %v", err)
		}
		if err := checker.Check(childPath); err != nil {
			t.Fatalf("expected %s to be allowed, got %v", childPath, err)
		}
	}
}

func TestContainsParentReference(t *testing.T) {
	cases := map[string]bool{
		`D:\acmp\proj`:          false,
		`D:\acmp\proj\..\other`: true,
		`../escape`:             true,
		`a/../b`:                true,
		`a/b/../c`:              true,
		`a/..hidden/b`:          false,
		`a/dots../b`:            false,
		`..`:                    true,
	}
	for input, expected := range cases {
		if actual := containsParentReference(input); actual != expected {
			t.Errorf("containsParentReference(%q) = %v, want %v", input, actual, expected)
		}
	}
}

func TestIsContainedDirectly(t *testing.T) {
	cases := []struct {
		name     string
		root     string
		target   string
		expected bool
	}{
		{"same", `D:\.AcmpJob`, `D:\.AcmpJob`, true},
		{"child", `D:\.AcmpJob`, `D:\.AcmpJob\proj`, true},
		{"deep child", `D:\.AcmpJob`, `D:\.AcmpJob\a\b\c`, true},
		{"shared prefix", `D:\.AcmpJob`, `D:\.AcmpJobX\proj`, false},
		{"parent", `D:\.AcmpJob`, `D:\`, false},
		{"sibling", `D:\.AcmpJob\a`, `D:\.AcmpJob\b`, false},
		{"different volume", `D:\.AcmpJob`, `C:\Windows`, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			// 这些用例只验证 Rel 语义，不依赖真实目录，所以直接用较宽容的规范化。
			rootPath := filepath.ToSlash(testCase.root)
			targetPath := filepath.ToSlash(testCase.target)
			if actual := isContained(rootPath, targetPath); actual != testCase.expected {
				t.Errorf("isContained(%q, %q) = %v, want %v",
					rootPath, targetPath, actual, testCase.expected)
			}
		})
	}
}
