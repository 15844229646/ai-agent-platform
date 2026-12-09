package project

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/security"
)

// openMigratedProjectDatabase 用真实 SQLite 文件 + 真实迁移建库。
//
// 不用内存库，因为要验证唯一索引与并发写锁的真实行为。
func openMigratedProjectDatabase(t *testing.T) *sql.DB {
	t.Helper()

	db, err := database.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if _, err := database.Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func openTestService(t *testing.T, allowedRoots ...string) (*Service, *sql.DB) {
	t.Helper()

	db := openMigratedProjectDatabase(t)
	checker, err := security.NewPathChecker(allowedRoots, false)
	if err != nil {
		t.Fatalf("new path checker: %v", err)
	}
	service, err := NewService(db, checker)
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return service, db
}

func countProjectRows(t *testing.T, db *sql.DB) int {
	t.Helper()
	var total int
	if err := db.QueryRow(`SELECT COUNT(*) FROM projects`).Scan(&total); err != nil {
		t.Fatalf("count projects: %v", err)
	}
	return total
}

func TestCreateStoresNormalizedProject(t *testing.T) {
	basePath := t.TempDir()
	allowedRoot := filepath.Join(basePath, "allowed-root")
	service, db := openTestService(t, allowedRoot)

	rawRootPath := filepath.Join(allowedRoot, "demo-project")
	created, err := service.Create(context.Background(), CreateInput{
		Name:          "  演示项目  ",
		Description:   "  由测试创建  ",
		RootPath:      rawRootPath,
		TestCommand:   "  go test ./...  ",
		DefaultBranch: "",
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	if created.Name != "演示项目" {
		t.Errorf("name = %q, want %q", created.Name, "演示项目")
	}
	if created.Description != "由测试创建" {
		t.Errorf("description = %q, want %q", created.Description, "由测试创建")
	}
	if created.RootPath != filepath.ToSlash(filepath.Clean(rawRootPath)) {
		t.Errorf("root_path = %q, want %q", created.RootPath, filepath.ToSlash(filepath.Clean(rawRootPath)))
	}
	if strings.Contains(created.RootPath, `\`) {
		t.Errorf("root_path must be slash-normalized, got %q", created.RootPath)
	}
	if created.RootPathKey != strings.ToLower(created.RootPath) {
		t.Errorf("root_path_key = %q, want lowercase of %q", created.RootPathKey, created.RootPath)
	}
	if created.Status != StatusActive {
		t.Errorf("status = %q, want %q", created.Status, StatusActive)
	}
	if created.TestCommand != "go test ./..." {
		t.Errorf("test_command = %q, want %q", created.TestCommand, "go test ./...")
	}
	if created.DefaultBranch != defaultBranchName {
		t.Errorf("default_branch = %q, want %q", created.DefaultBranch, defaultBranchName)
	}
	if len(created.ID) != 36 {
		t.Errorf("id = %q, want UUIDv7 string", created.ID)
	}
	if created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
		t.Error("timestamps must be set")
	}

	// Hub 不创建目录：登记成功后路径依然可以不存在。
	if _, statErr := os.Stat(rawRootPath); !os.IsNotExist(statErr) {
		t.Errorf("Hub must not create the project directory, os.Stat returned %v", statErr)
	}

	persisted, err := service.store.FindByID(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if persisted.RootPath != created.RootPath || persisted.RootPathKey != created.RootPathKey {
		t.Errorf("persisted path mismatch: %+v", persisted)
	}
	if persisted.Description != "由测试创建" || persisted.TestCommand != "go test ./..." {
		t.Errorf("persisted metadata mismatch: %+v", persisted)
	}

	if total := countProjectRows(t, db); total != 1 {
		t.Errorf("project rows = %d, want 1", total)
	}
}

func TestCreateAllowsRootAndDescendants(t *testing.T) {
	basePath := t.TempDir()
	allowedRoot := filepath.Join(basePath, "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	rootPaths := []string{
		allowedRoot,
		filepath.Join(allowedRoot, "one"),
		filepath.Join(allowedRoot, "one", "two", "three"),
	}
	for index, rootPath := range rootPaths {
		name := "project-" + string(rune('a'+index))
		if _, err := service.Create(context.Background(), CreateInput{
			Name:     name,
			RootPath: rootPath,
		}); err != nil {
			t.Fatalf("create %q: %v", rootPath, err)
		}
	}
}

func TestCreateRejectsInvalidName(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)
	rootPath := filepath.Join(allowedRoot, "project")

	cases := map[string]string{
		"empty":            "",
		"whitespace":       "   ",
		"too long":         strings.Repeat("a", maxProjectNameRunes+1),
		"contains newline": "bad\nname",
	}
	for name, rawName := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := service.Create(context.Background(), CreateInput{
				Name:     rawName,
				RootPath: rootPath,
			})
			if !errors.Is(err, ErrInvalidProjectName) {
				t.Fatalf("Create(name=%q) = %v, want ErrInvalidProjectName", rawName, err)
			}
		})
	}
}

func TestCreateRejectsInvalidPath(t *testing.T) {
	basePath := t.TempDir()
	allowedRoot := filepath.Join(basePath, "allowed-root")
	siblingRoot := filepath.Join(basePath, "allowed-root-other")
	service, _ := openTestService(t, allowedRoot)

	cases := []struct {
		name     string
		rootPath string
		expected error
	}{
		{"empty", "", ErrInvalidProjectPath},
		{"whitespace", "   ", ErrInvalidProjectPath},
		{"relative", "relative/project", ErrInvalidProjectPath},
		{
			"parent reference",
			allowedRoot + string(filepath.Separator) + ".." + string(filepath.Separator) + "outside",
			ErrInvalidProjectPath,
		},
		{"UNC", `\\server\share\project`, ErrInvalidProjectPath},
		{"device", `\\?\D:\project`, ErrInvalidProjectPath},
		{"outside sibling", siblingRoot, ErrProjectPathOutsideAllowedRoots},
		{"outside parent", basePath, ErrProjectPathOutsideAllowedRoots},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := service.Create(context.Background(), CreateInput{
				Name:     "demo",
				RootPath: testCase.rootPath,
			})
			if !errors.Is(err, testCase.expected) {
				t.Fatalf("Create(root_path=%q) = %v, want %v",
					testCase.rootPath, err, testCase.expected)
			}
		})
	}
}

func TestCreateRejectsDuplicateRootPath(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, db := openTestService(t, allowedRoot)
	rootPath := filepath.Join(allowedRoot, "project")

	if _, err := service.Create(context.Background(), CreateInput{
		Name:     "first",
		RootPath: rootPath,
	}); err != nil {
		t.Fatalf("create first project: %v", err)
	}

	// Windows 上大小写与斜杠都不应绕过唯一约束；POSIX 上用完全相同的路径验证。
	duplicatePath := rootPath
	if runtime.GOOS == "windows" {
		duplicatePath = strings.ToUpper(strings.ReplaceAll(rootPath, `\`, `/`))
	}

	_, err := service.Create(context.Background(), CreateInput{
		Name:     "second",
		RootPath: duplicatePath,
	})
	if !errors.Is(err, ErrProjectAlreadyExists) {
		t.Fatalf("duplicate create = %v, want ErrProjectAlreadyExists", err)
	}
	if total := countProjectRows(t, db); total != 1 {
		t.Fatalf("project rows = %d, want 1", total)
	}
}

// 并发创建同一个路径：只允许一个成功，其余全部是「已存在」，数据库只有一条记录。
func TestCreateConcurrentDuplicateOnlyOneSucceeds(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, db := openTestService(t, allowedRoot)
	rootPath := filepath.Join(allowedRoot, "contended-project")

	const goroutines = 8
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var waitGroup sync.WaitGroup
	results := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			_, err := service.Create(ctx, CreateInput{
				Name:     "contended",
				RootPath: rootPath,
			})
			results[slot] = err
		}(index)
	}
	waitGroup.Wait()

	successCount := 0
	duplicateCount := 0
	for index, err := range results {
		switch {
		case err == nil:
			successCount++
		case errors.Is(err, ErrProjectAlreadyExists):
			duplicateCount++
		default:
			t.Errorf("goroutine %d returned unexpected error: %v", index, err)
		}
	}

	if successCount != 1 {
		t.Errorf("success count = %d, want 1", successCount)
	}
	if duplicateCount != goroutines-1 {
		t.Errorf("duplicate count = %d, want %d", duplicateCount, goroutines-1)
	}
	if total := countProjectRows(t, db); total != 1 {
		t.Errorf("project rows = %d, want 1", total)
	}
}

func TestNewServiceRequiresDependencies(t *testing.T) {
	db := openMigratedProjectDatabase(t)

	if _, err := NewService(nil, nil); err == nil {
		t.Error("expected error when db is nil")
	}
	if _, err := NewService(db, nil); err == nil {
		t.Error("expected error when path checker is nil")
	}
}
