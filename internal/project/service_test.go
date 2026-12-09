package project

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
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

func pointerTo(value string) *string { return &value }

func insertTaskForProject(t *testing.T, db *sql.DB, taskID, projectID string) {
	t.Helper()
	stamp := domain.FormatTime(time.Now().UTC())
	_, err := db.Exec(`
		INSERT INTO tasks (id, project_id, title, description, created_at, updated_at)
		VALUES (?, ?, 't', 'd', ?, ?)`, taskID, projectID, stamp, stamp)
	if err != nil {
		t.Fatalf("insert task %s: %v", taskID, err)
	}
}

func TestGetProject(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "demo",
		RootPath: filepath.Join(allowedRoot, "demo"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	got, err := service.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	if got.ID != created.ID || got.RootPath != created.RootPath || got.Name != "demo" {
		t.Errorf("unexpected project: %+v", got)
	}

	if _, err := service.Get(context.Background(), "missing-project"); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("get missing project = %v, want ErrProjectNotFound", err)
	}
}

func TestGetSurfacesDatabaseError(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, db := openTestService(t, allowedRoot)

	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	_, err := service.Get(context.Background(), "any-project")
	if err == nil {
		t.Fatal("expected error when database is closed")
	}
	if errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("database error must not be reported as not found: %v", err)
	}
}

func TestUpdateNameAndTimestamps(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)
	createdAt := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return createdAt }

	created, err := service.Create(context.Background(), CreateInput{
		Name:        "original",
		Description: "old description",
		RootPath:    filepath.Join(allowedRoot, "project"),
		TestCommand: "go build ./...",
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	updatedAt := createdAt.Add(time.Minute)
	service.now = func() time.Time { return updatedAt }

	updated, err := service.Update(context.Background(), created.ID, UpdateInput{
		Name: pointerTo("  renamed  "),
	})
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	if updated.Name != "renamed" {
		t.Errorf("name = %q, want %q", updated.Name, "renamed")
	}
	if updated.Description != "old description" {
		t.Errorf("description must stay unchanged, got %q", updated.Description)
	}
	if updated.TestCommand != "go build ./..." {
		t.Errorf("test_command must stay unchanged, got %q", updated.TestCommand)
	}
	if updated.RootPath != created.RootPath || updated.RootPathKey != created.RootPathKey {
		t.Errorf("root path must be immutable, got %q / %q",
			updated.RootPath, updated.RootPathKey)
	}
	if updated.DefaultBranch != created.DefaultBranch {
		t.Errorf("default_branch must stay unchanged, got %q", updated.DefaultBranch)
	}
	if !updated.CreatedAt.Equal(createdAt) {
		t.Errorf("created_at changed: %v", updated.CreatedAt)
	}
	if !updated.UpdatedAt.Equal(updatedAt) {
		t.Errorf("updated_at = %v, want %v", updated.UpdatedAt, updatedAt)
	}

	persisted, err := service.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if persisted.Name != "renamed" || !persisted.UpdatedAt.Equal(updatedAt) {
		t.Errorf("persisted project mismatch: %+v", persisted)
	}
}

func TestUpdateDescriptionAndTestCommand(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "demo",
		RootPath: filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	updated, err := service.Update(context.Background(), created.ID, UpdateInput{
		Description: pointerTo("  新描述  "),
		TestCommand: pointerTo("  go test ./...  "),
	})
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	if updated.Description != "新描述" {
		t.Errorf("description = %q, want %q", updated.Description, "新描述")
	}
	if updated.TestCommand != "go test ./..." {
		t.Errorf("test_command = %q, want %q", updated.TestCommand, "go test ./...")
	}

	// 允许把描述清空
	cleared, err := service.Update(context.Background(), created.ID, UpdateInput{
		Description: pointerTo(""),
	})
	if err != nil {
		t.Fatalf("clear description: %v", err)
	}
	if cleared.Description != "" {
		t.Errorf("description = %q, want empty", cleared.Description)
	}
}

func TestUpdateStatus(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "demo",
		RootPath: filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	paused := StatusPaused
	updated, err := service.Update(context.Background(), created.ID, UpdateInput{Status: &paused})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if updated.Status != StatusPaused {
		t.Errorf("status = %q, want %q", updated.Status, StatusPaused)
	}

	invalidStatus := Status("deleted")
	if _, err := service.Update(context.Background(), created.ID, UpdateInput{
		Status: &invalidStatus,
	}); !errors.Is(err, ErrInvalidProjectStatus) {
		t.Fatalf("invalid status = %v, want ErrInvalidProjectStatus", err)
	}

	reloaded, err := service.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if reloaded.Status != StatusPaused {
		t.Errorf("status after rejected update = %q, want %q", reloaded.Status, StatusPaused)
	}
}

func TestUpdateRejectsInvalidName(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "original",
		RootPath: filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	cases := map[string]string{
		"empty":      "",
		"whitespace": "   ",
		"too long":   strings.Repeat("a", maxProjectNameRunes+1),
		"newline":    "bad\nname",
	}
	for name, rawName := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := service.Update(context.Background(), created.ID, UpdateInput{
				Name: pointerTo(rawName),
			})
			if !errors.Is(err, ErrInvalidProjectName) {
				t.Fatalf("update name=%q = %v, want ErrInvalidProjectName", rawName, err)
			}
		})
	}

	// 校验失败必须回滚：名称与 updated_at 都不能变
	// 注意：Create 返回的是内存里的时间（纳秒），入库后按毫秒存储，比较前要截断。
	reloaded, err := service.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if reloaded.Name != "original" ||
		!reloaded.UpdatedAt.Equal(created.UpdatedAt.Truncate(time.Millisecond)) {
		t.Errorf("rejected update modified data: %+v", reloaded)
	}
}

func TestUpdateProjectNotFound(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	if _, err := service.Update(context.Background(), "missing-project", UpdateInput{
		Name: pointerTo("renamed"),
	}); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("update missing project = %v, want ErrProjectNotFound", err)
	}
}

func TestUpdateEmptyPatchIsNoop(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "demo",
		RootPath: filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	unchanged, err := service.Update(context.Background(), created.ID, UpdateInput{})
	if err != nil {
		t.Fatalf("empty update: %v", err)
	}
	if unchanged.Name != created.Name ||
		!unchanged.UpdatedAt.Equal(created.UpdatedAt.Truncate(time.Millisecond)) {
		t.Errorf("empty patch should not modify project: %+v", unchanged)
	}
}

// 两个并发 PATCH 改不同字段：读取与写入在同一个 IMMEDIATE 事务内，
// 后开始的事务能读到先提交的结果，因此两处改动都必须保留。
func TestUpdateConcurrentDifferentFields(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:        "original",
		Description: "original description",
		RootPath:    filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var waitGroup sync.WaitGroup
	updateErrors := make([]error, 2)
	waitGroup.Add(2)
	go func() {
		defer waitGroup.Done()
		_, updateErrors[0] = service.Update(ctx, created.ID, UpdateInput{
			Name: pointerTo("renamed"),
		})
	}()
	go func() {
		defer waitGroup.Done()
		_, updateErrors[1] = service.Update(ctx, created.ID, UpdateInput{
			Description: pointerTo("updated description"),
		})
	}()
	waitGroup.Wait()

	for index, err := range updateErrors {
		if err != nil {
			t.Fatalf("concurrent update %d failed: %v", index, err)
		}
	}

	reloaded, err := service.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if reloaded.Name != "renamed" {
		t.Errorf("name = %q, want renamed", reloaded.Name)
	}
	if reloaded.Description != "updated description" {
		t.Errorf("description = %q, want updated description（并发更新被覆盖）",
			reloaded.Description)
	}
}

func TestDeleteArchivesAndKeepsTasks(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, db := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "demo",
		RootPath: filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	insertTaskForProject(t, db, "task-1", created.ID)

	if err := service.Delete(context.Background(), created.ID); err != nil {
		t.Fatalf("delete project: %v", err)
	}

	reloaded, err := service.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if reloaded.Status != StatusArchived {
		t.Errorf("status = %q, want %q", reloaded.Status, StatusArchived)
	}
	if reloaded.RootPath != created.RootPath {
		t.Errorf("archive must not change root_path: %q", reloaded.RootPath)
	}

	var taskCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE project_id = ?`, created.ID).
		Scan(&taskCount); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	if taskCount != 1 {
		t.Errorf("tasks of archived project = %d, want 1（关联任务不得被删除）", taskCount)
	}
}

func TestDeleteNotFound(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	if err := service.Delete(context.Background(), "missing-project"); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("delete missing project = %v, want ErrProjectNotFound", err)
	}
}

func TestDeleteIsIdempotent(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "demo",
		RootPath: filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	firstArchiveAt := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return firstArchiveAt }
	if err := service.Delete(context.Background(), created.ID); err != nil {
		t.Fatalf("first delete: %v", err)
	}

	secondArchiveAt := firstArchiveAt.Add(time.Minute)
	service.now = func() time.Time { return secondArchiveAt }
	if err := service.Delete(context.Background(), created.ID); err != nil {
		t.Fatalf("second delete: %v", err)
	}

	reloaded, err := service.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if reloaded.Status != StatusArchived {
		t.Errorf("status = %q, want %q", reloaded.Status, StatusArchived)
	}
	if !reloaded.UpdatedAt.Equal(firstArchiveAt) {
		t.Errorf("repeated archive must not refresh updated_at: got %v, want %v",
			reloaded.UpdatedAt, firstArchiveAt)
	}
}

func TestDeleteConcurrent(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "demo",
		RootPath: filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const goroutines = 4
	var waitGroup sync.WaitGroup
	deleteErrors := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			deleteErrors[slot] = service.Delete(ctx, created.ID)
		}(index)
	}
	waitGroup.Wait()

	for index, err := range deleteErrors {
		if err != nil {
			t.Fatalf("concurrent delete %d failed: %v", index, err)
		}
	}

	reloaded, err := service.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if reloaded.Status != StatusArchived {
		t.Errorf("status = %q, want %q", reloaded.Status, StatusArchived)
	}
}

// 数据完整性兜底：即使直接执行 SQL，存在任务时物理删除也必须被外键拒绝。
// 这条用例保护的是「本阶段没有为了测试方便而削弱 FK」。
func TestPhysicalDeleteRejectedByForeignKey(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, db := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "demo",
		RootPath: filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	insertTaskForProject(t, db, "task-1", created.ID)

	if _, err := db.Exec(`DELETE FROM projects WHERE id = ?`, created.ID); err == nil {
		t.Fatal("physical delete must be rejected by tasks.project_id ON DELETE RESTRICT")
	}

	if _, err := service.Get(context.Background(), created.ID); err != nil {
		t.Fatalf("project must survive rejected delete: %v", err)
	}
}

func TestUpdateRejectsArchivedProject(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "original",
		RootPath: filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := service.Delete(context.Background(), created.ID); err != nil {
		t.Fatalf("archive project: %v", err)
	}

	active := StatusActive
	updateCases := map[string]UpdateInput{
		"rename":      {Name: pointerTo("renamed")},
		"restore":     {Status: &active},
		"description": {Description: pointerTo("changed")},
	}
	for name, input := range updateCases {
		t.Run(name, func(t *testing.T) {
			if _, err := service.Update(context.Background(), created.ID, input); !errors.Is(err, ErrProjectArchived) {
				t.Fatalf("update archived project = %v, want ErrProjectArchived", err)
			}
		})
	}

	reloaded, err := service.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if reloaded.Status != StatusArchived || reloaded.Name != "original" {
		t.Errorf("archived project must stay untouched: %+v", reloaded)
	}
}

func TestUpdateCannotSetArchivedStatus(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "demo",
		RootPath: filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	archived := StatusArchived
	if _, err := service.Update(context.Background(), created.ID, UpdateInput{
		Status: &archived,
	}); !errors.Is(err, ErrProjectStatusConflict) {
		t.Fatalf("patch status=archived = %v, want ErrProjectStatusConflict", err)
	}

	reloaded, err := service.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if reloaded.Status != StatusActive {
		t.Errorf("status = %q, want active（PATCH 不能归档）", reloaded.Status)
	}
}

func TestUpdateAllowsActivePausedCycle(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)

	created, err := service.Create(context.Background(), CreateInput{
		Name:     "demo",
		RootPath: filepath.Join(allowedRoot, "project"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	paused := StatusPaused
	updated, err := service.Update(context.Background(), created.ID, UpdateInput{Status: &paused})
	if err != nil {
		t.Fatalf("active -> paused: %v", err)
	}
	if updated.Status != StatusPaused {
		t.Fatalf("status = %q, want paused", updated.Status)
	}

	active := StatusActive
	restored, err := service.Update(context.Background(), created.ID, UpdateInput{Status: &active})
	if err != nil {
		t.Fatalf("paused -> active: %v", err)
	}
	if restored.Status != StatusActive {
		t.Fatalf("status = %q, want active", restored.Status)
	}
}

// 并发「更新 vs 归档」：无论谁先提交，结果都必须符合状态规则。
//
//   - 更新先提交：改名成功，随后归档 → 终态 archived + 新名字
//   - 归档先提交：更新读到 archived → ErrProjectArchived，名字保持原值
//
// 不允许出现「已归档但更新仍成功改字段」或「更新报错但字段被改」。
func TestUpdateConcurrentWithArchiveKeepsStatusRules(t *testing.T) {
	allowedRoot := filepath.Join(t.TempDir(), "allowed-root")
	service, _ := openTestService(t, allowedRoot)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for iteration := 0; iteration < 10; iteration++ {
		created, err := service.Create(ctx, CreateInput{
			Name:     "original",
			RootPath: filepath.Join(allowedRoot, fmt.Sprintf("project-%d", iteration)),
		})
		if err != nil {
			t.Fatalf("iteration %d create: %v", iteration, err)
		}

		var waitGroup sync.WaitGroup
		var updateErr, deleteErr error
		waitGroup.Add(2)
		go func() {
			defer waitGroup.Done()
			_, updateErr = service.Update(ctx, created.ID, UpdateInput{
				Name: pointerTo("renamed"),
			})
		}()
		go func() {
			defer waitGroup.Done()
			deleteErr = service.Delete(ctx, created.ID)
		}()
		waitGroup.Wait()

		if deleteErr != nil {
			t.Fatalf("iteration %d delete: %v", iteration, deleteErr)
		}

		reloaded, err := service.Get(ctx, created.ID)
		if err != nil {
			t.Fatalf("iteration %d reload: %v", iteration, err)
		}
		if reloaded.Status != StatusArchived {
			t.Fatalf("iteration %d status = %q, want archived", iteration, reloaded.Status)
		}

		switch {
		case updateErr == nil:
			if reloaded.Name != "renamed" {
				t.Fatalf("iteration %d: update succeeded but name = %q", iteration, reloaded.Name)
			}
		case errors.Is(updateErr, ErrProjectArchived):
			if reloaded.Name != "original" {
				t.Fatalf("iteration %d: update rejected but name = %q", iteration, reloaded.Name)
			}
		default:
			t.Fatalf("iteration %d update error = %v", iteration, updateErr)
		}
	}
}
