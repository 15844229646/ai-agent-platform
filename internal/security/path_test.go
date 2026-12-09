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

// TestIsContainedDirectly 验证「包含关系」判定逻辑。
//
// 重要：这个测试必须使用**平台无关**的路径构造。
//
// 早先的实现直接硬编码 Windows 路径字面量（`D:\.AcmpJob`），
// 在 Windows 上通过，但在 Linux 上失败——因为 Linux 的 filepath.Rel
// 不认识 `D:` 这个卷前缀，会把 `D:/.AcmpJob` 当成相对路径，
// `Rel` 返回错误，isContained 于是返回 false（这本身是正确行为：
// 无法建立相对关系就拒绝）。
//
// 用 t.TempDir() 拿到真实存在的绝对路径，再在其下构造子路径与兄弟路径，
// 这样在 Windows / Linux / macOS 上语义一致。
func TestIsContainedDirectly(t *testing.T) {
	basePath := t.TempDir()
	rootPath := filepath.Join(basePath, "root")
	siblingPath := filepath.Join(basePath, "root-sibling")

	for _, dirPath := range []string{rootPath, siblingPath} {
		if err := os.MkdirAll(dirPath, 0o755); err != nil {
			t.Fatalf("create dir %s: %v", dirPath, err)
		}
	}

	cases := []struct {
		name     string
		root     string
		target   string
		expected bool
	}{
		{
			name:     "same",
			root:     rootPath,
			target:   rootPath,
			expected: true,
		},
		{
			name:     "child",
			root:     rootPath,
			target:   filepath.Join(rootPath, "proj"),
			expected: true,
		},
		{
			name:     "deep child",
			root:     rootPath,
			target:   filepath.Join(rootPath, "a", "b", "c"),
			expected: true,
		},
		{
			// 最关键的一条：前缀相同但不是子目录
			name:     "shared prefix sibling",
			root:     rootPath,
			target:   siblingPath,
			expected: false,
		},
		{
			name:     "parent",
			root:     rootPath,
			target:   basePath,
			expected: false,
		},
		{
			name:     "sibling",
			root:     filepath.Join(basePath, "root", "a"),
			target:   filepath.Join(basePath, "root", "b"),
			expected: false,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			// isContained 接收的是规范化后的路径（正斜杠形式，
			// 与 PathChecker.normalizePath 的输出一致）。
			rootSlash := filepath.ToSlash(testCase.root)
			targetSlash := filepath.ToSlash(testCase.target)

			if actual := isContained(rootSlash, targetSlash); actual != testCase.expected {
				t.Errorf("isContained(%q, %q) = %v, want %v",
					rootSlash, targetSlash, actual, testCase.expected)
			}
		})
	}
}

// 无法建立相对关系的路径必须被拒绝（Rel 报错即拒绝，不做 fallback）。
//
// 这条规则在两个平台上的表现不同，但验证的是同一条业务规则：
//   - Windows：跨盘符（C:\ 与 D:\）无法建立相对关系
//   - POSIX  ：绝对路径与相对路径混用无法建立相对关系
//
// 两处都要求 isContained 返回 false，且不依赖任何平台专有的路径字面量。
func TestIsContainedRejectsUnresolvablePaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		crossVolumeCases := [][2]string{
			{`D:\.AcmpJob`, `C:\Windows`},
			{`C:\Projects`, `D:\Projects`},
		}
		for _, testCase := range crossVolumeCases {
			rootSlash := filepath.ToSlash(testCase[0])
			targetSlash := filepath.ToSlash(testCase[1])
			if isContained(rootSlash, targetSlash) {
				t.Errorf("isContained(%q, %q) must be false for cross-volume paths",
					rootSlash, targetSlash)
			}
		}
		return
	}

	// POSIX：绝对路径 vs 相对路径 → filepath.Rel 报错 → 必须拒绝
	rootPath := filepath.Join(t.TempDir(), "root")
	if err := os.MkdirAll(rootPath, 0o755); err != nil {
		t.Fatalf("create root: %v", err)
	}

	rootSlash := filepath.ToSlash(rootPath)
	if isContained(rootSlash, "relative/path") {
		t.Errorf("isContained(%q, %q) must be false when Rel cannot resolve",
			rootSlash, "relative/path")
	}
}
