package project

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
)

func insertProjectThroughStore(t *testing.T, db *sql.DB, projectRecord Project) {
	t.Helper()
	ctx := context.Background()

	tx, err := database.WriteTx(ctx, db)
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	defer tx.Rollback()

	if err := NewStore(db).Insert(ctx, tx, projectRecord); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit insert: %v", err)
	}
}

func newTestProject(
	projectID, name, rootPath string, status Status, updatedAt time.Time,
) Project {
	return Project{
		ID:            projectID,
		Name:          name,
		RootPath:      rootPath,
		RootPathKey:   RootPathKey(rootPath),
		Status:        status,
		DefaultBranch: defaultBranchName,
		CreatedAt:     updatedAt,
		UpdatedAt:     updatedAt,
	}
}

func TestStoreInsertAndFindRoundTrip(t *testing.T) {
	db := openMigratedProjectDatabase(t)
	store := NewStore(db)
	now := time.Now().UTC().Truncate(time.Millisecond)

	projectRecord := newTestProject(
		"project-1", "demo", "/srv/projects/demo", StatusActive, now)
	insertProjectThroughStore(t, db, projectRecord)

	byID, err := store.FindByID(context.Background(), "project-1")
	if err != nil {
		t.Fatalf("find by id: %v", err)
	}
	if byID.Name != "demo" || byID.Status != StatusActive {
		t.Errorf("unexpected project: %+v", byID)
	}
	if byID.VerifiedAt != nil {
		t.Errorf("verified_at should be nil before Worker verification, got %v", byID.VerifiedAt)
	}
	if byID.IsWorktree {
		t.Error("is_worktree should default to false")
	}

	byKey, err := store.FindByRootPathKey(context.Background(), RootPathKey("/srv/projects/demo"))
	if err != nil {
		t.Fatalf("find by root path key: %v", err)
	}
	if byKey == nil || byKey.ID != "project-1" {
		t.Fatalf("find by root path key returned %+v", byKey)
	}
}

func TestStoreInsertMapsUniqueViolation(t *testing.T) {
	db := openMigratedProjectDatabase(t)
	now := time.Now().UTC().Truncate(time.Millisecond)

	insertProjectThroughStore(t, db, newTestProject(
		"project-1", "first", "/srv/projects/demo", StatusActive, now))

	ctx := context.Background()
	tx, err := database.WriteTx(ctx, db)
	if err != nil {
		t.Fatalf("begin second transaction: %v", err)
	}
	defer tx.Rollback()

	insertErr := NewStore(db).Insert(ctx, tx, newTestProject(
		"project-2", "second", "/srv/projects/demo", StatusActive, now))
	if !errors.Is(insertErr, ErrProjectAlreadyExists) {
		t.Fatalf("duplicate insert = %v, want ErrProjectAlreadyExists", insertErr)
	}
}

func TestStoreFindMissing(t *testing.T) {
	db := openMigratedProjectDatabase(t)
	store := NewStore(db)

	if _, err := store.FindByID(context.Background(), "missing"); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("FindByID(missing) = %v, want ErrProjectNotFound", err)
	}

	missing, err := store.FindByRootPathKey(context.Background(), "missing-key")
	if err != nil {
		t.Fatalf("FindByRootPathKey(missing) returned error: %v", err)
	}
	if missing != nil {
		t.Fatalf("FindByRootPathKey(missing) = %+v, want nil", missing)
	}
}

func TestStoreListFiltersByStatusAndPaginates(t *testing.T) {
	db := openMigratedProjectDatabase(t)
	store := NewStore(db)
	baseTime := time.Now().UTC().Truncate(time.Millisecond)

	insertProjectThroughStore(t, db, newTestProject(
		"project-a", "a", "/srv/projects/a", StatusActive, baseTime))
	insertProjectThroughStore(t, db, newTestProject(
		"project-b", "b", "/srv/projects/b", StatusActive, baseTime.Add(time.Minute)))
	insertProjectThroughStore(t, db, newTestProject(
		"project-c", "c", "/srv/projects/c", StatusArchived, baseTime.Add(2*time.Minute)))

	ctx := context.Background()

	allProjects, err := store.List(ctx, "", 0, 0)
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(allProjects) != 3 {
		t.Fatalf("list all returned %d projects, want 3", len(allProjects))
	}
	// updated_at 倒序：c 最新
	if allProjects[0].ID != "project-c" {
		t.Errorf("first project = %q, want project-c", allProjects[0].ID)
	}

	activeProjects, err := store.List(ctx, StatusActive, 0, 0)
	if err != nil {
		t.Fatalf("list active: %v", err)
	}
	if len(activeProjects) != 2 {
		t.Fatalf("list active returned %d projects, want 2", len(activeProjects))
	}

	archivedProjects, err := store.List(ctx, StatusArchived, 0, 0)
	if err != nil {
		t.Fatalf("list archived: %v", err)
	}
	if len(archivedProjects) != 1 {
		t.Fatalf("list archived returned %d projects, want 1", len(archivedProjects))
	}

	page, err := store.List(ctx, "", 1, 1)
	if err != nil {
		t.Fatalf("list page: %v", err)
	}
	if len(page) != 1 || page[0].ID != "project-b" {
		t.Fatalf("paged list = %+v, want only project-b", page)
	}

	if _, err := store.List(ctx, Status("deleted"), 0, 0); !errors.Is(err, ErrInvalidProjectStatus) {
		t.Fatalf("invalid status = %v, want ErrInvalidProjectStatus", err)
	}
}
