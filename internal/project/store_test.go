package project

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

func TestStoreUpdatePersistsAllowedFields(t *testing.T) {
	db := openMigratedProjectDatabase(t)
	store := NewStore(db)
	ctx := context.Background()
	createdAt := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)

	projectRecord := newTestProject(
		"project-1", "original", "/srv/projects/demo", StatusActive, createdAt)
	insertProjectThroughStore(t, db, projectRecord)

	updatedAt := createdAt.Add(time.Minute)
	tx, err := database.WriteTx(ctx, db)
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	defer tx.Rollback()

	loaded, err := store.FindByIDTx(ctx, tx, projectRecord.ID)
	if err != nil {
		t.Fatalf("find in transaction: %v", err)
	}
	loaded.Name = "renamed"
	loaded.Description = "updated"
	loaded.TestCommand = "go test ./..."
	loaded.Status = StatusPaused
	loaded.UpdatedAt = updatedAt
	if err := store.Update(ctx, tx, *loaded); err != nil {
		t.Fatalf("update project: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit update: %v", err)
	}

	reloaded, err := store.FindByID(ctx, projectRecord.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if reloaded.Name != "renamed" || reloaded.Description != "updated" {
		t.Errorf("unexpected name/description: %+v", reloaded)
	}
	if reloaded.TestCommand != "go test ./..." || reloaded.Status != StatusPaused {
		t.Errorf("unexpected test_command/status: %+v", reloaded)
	}
	if reloaded.RootPath != projectRecord.RootPath ||
		reloaded.RootPathKey != projectRecord.RootPathKey {
		t.Errorf("update must not touch root path: %+v", reloaded)
	}
	if !reloaded.UpdatedAt.Equal(updatedAt) {
		t.Errorf("updated_at = %v, want %v", reloaded.UpdatedAt, updatedAt)
	}
}

func TestStoreUpdateMissingProject(t *testing.T) {
	db := openMigratedProjectDatabase(t)
	store := NewStore(db)
	ctx := context.Background()

	tx, err := database.WriteTx(ctx, db)
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	defer tx.Rollback()

	missing := newTestProject(
		"missing", "x", "/srv/projects/missing", StatusActive, time.Now().UTC())
	if err := store.Update(ctx, tx, missing); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("update missing project = %v, want ErrProjectNotFound", err)
	}
}

func TestStoreArchiveIsIdempotent(t *testing.T) {
	db := openMigratedProjectDatabase(t)
	store := NewStore(db)
	ctx := context.Background()
	createdAt := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)

	projectRecord := newTestProject(
		"project-1", "demo", "/srv/projects/demo", StatusActive, createdAt)
	insertProjectThroughStore(t, db, projectRecord)

	firstArchiveAt := createdAt.Add(time.Minute)
	tx, err := database.WriteTx(ctx, db)
	if err != nil {
		t.Fatalf("begin first archive: %v", err)
	}
	if err := store.Archive(ctx, tx, projectRecord.ID, firstArchiveAt); err != nil {
		t.Fatalf("archive project: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit first archive: %v", err)
	}

	secondArchiveAt := firstArchiveAt.Add(time.Minute)
	tx, err = database.WriteTx(ctx, db)
	if err != nil {
		t.Fatalf("begin second archive: %v", err)
	}
	if err := store.Archive(ctx, tx, projectRecord.ID, secondArchiveAt); err != nil {
		t.Fatalf("second archive: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit second archive: %v", err)
	}

	reloaded, err := store.FindByID(ctx, projectRecord.ID)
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

func TestStoreListEmpty(t *testing.T) {
	db := openMigratedProjectDatabase(t)

	projects, err := NewStore(db).List(context.Background(), "", 0, 0)
	if err != nil {
		t.Fatalf("list empty: %v", err)
	}
	if len(projects) != 0 {
		t.Fatalf("empty list returned %d projects", len(projects))
	}
}

func TestStoreListParameterBounds(t *testing.T) {
	db := openMigratedProjectDatabase(t)
	store := NewStore(db)
	ctx := context.Background()
	stamp := time.Date(2026, 12, 9, 5, 0, 0, 0, time.UTC)

	// 同一个事务批量插入，避免 201 次 fsync。
	tx, err := database.WriteTx(ctx, db)
	if err != nil {
		t.Fatalf("begin bulk insert: %v", err)
	}
	for index := 0; index < 201; index++ {
		projectRecord := newTestProject(
			fmt.Sprintf("bulk-%03d", index), "bulk",
			fmt.Sprintf("/srv/bulk/%03d", index), StatusActive, stamp)
		if err := store.Insert(ctx, tx, projectRecord); err != nil {
			tx.Rollback()
			t.Fatalf("insert bulk project %d: %v", index, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit bulk insert: %v", err)
	}

	defaultLimit, err := store.List(ctx, "", 0, 0)
	if err != nil {
		t.Fatalf("list with zero limit: %v", err)
	}
	if len(defaultLimit) != 50 {
		t.Errorf("limit=0 returned %d rows, want default 50", len(defaultLimit))
	}

	negativeLimit, err := store.List(ctx, "", -10, 0)
	if err != nil {
		t.Fatalf("list with negative limit: %v", err)
	}
	if len(negativeLimit) != 50 {
		t.Errorf("limit=-10 returned %d rows, want default 50", len(negativeLimit))
	}

	cappedLimit, err := store.List(ctx, "", 500, 0)
	if err != nil {
		t.Fatalf("list with oversized limit: %v", err)
	}
	if len(cappedLimit) != 200 {
		t.Errorf("limit=500 returned %d rows, want cap 200", len(cappedLimit))
	}

	zeroOffset, err := store.List(ctx, "", 10, 0)
	if err != nil {
		t.Fatalf("list with zero offset: %v", err)
	}
	negativeOffset, err := store.List(ctx, "", 10, -5)
	if err != nil {
		t.Fatalf("list with negative offset: %v", err)
	}
	if len(zeroOffset) != len(negativeOffset) || len(zeroOffset) != 10 {
		t.Fatalf("unexpected page sizes: zero=%d negative=%d",
			len(zeroOffset), len(negativeOffset))
	}
	for index := range zeroOffset {
		if zeroOffset[index].ID != negativeOffset[index].ID {
			t.Fatalf("negative offset must behave as 0 at row %d: %q vs %q",
				index, zeroOffset[index].ID, negativeOffset[index].ID)
		}
	}
}

// updated_at 相同时必须用 id 做第二排序键，保证分页稳定、不重不漏。
func TestStoreListStableOrderOnTie(t *testing.T) {
	db := openMigratedProjectDatabase(t)
	store := NewStore(db)
	ctx := context.Background()
	stamp := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)

	insertProjectThroughStore(t, db, newTestProject(
		"tie-a", "a", "/srv/tie/a", StatusActive, stamp))
	insertProjectThroughStore(t, db, newTestProject(
		"tie-b", "b", "/srv/tie/b", StatusActive, stamp))

	firstPage, err := store.List(ctx, "", 10, 0)
	if err != nil {
		t.Fatalf("first list: %v", err)
	}
	secondPage, err := store.List(ctx, "", 10, 0)
	if err != nil {
		t.Fatalf("second list: %v", err)
	}

	if len(firstPage) != 2 {
		t.Fatalf("list returned %d projects, want 2", len(firstPage))
	}
	// id DESC：tie-b 在前
	if firstPage[0].ID != "tie-b" || firstPage[1].ID != "tie-a" {
		t.Errorf("tie order = %q, %q; want tie-b, tie-a",
			firstPage[0].ID, firstPage[1].ID)
	}
	for index := range firstPage {
		if firstPage[index].ID != secondPage[index].ID {
			t.Errorf("pagination order is not stable at row %d", index)
		}
	}
}

func TestStoreCountByStatus(t *testing.T) {
	db := openMigratedProjectDatabase(t)
	store := NewStore(db)
	ctx := context.Background()
	stamp := time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)

	insertProjectThroughStore(t, db, newTestProject(
		"count-a", "a", "/srv/count/a", StatusActive, stamp))
	insertProjectThroughStore(t, db, newTestProject(
		"count-b", "b", "/srv/count/b", StatusActive, stamp))
	insertProjectThroughStore(t, db, newTestProject(
		"count-c", "c", "/srv/count/c", StatusArchived, stamp))

	total, err := store.Count(ctx, "")
	if err != nil {
		t.Fatalf("count all: %v", err)
	}
	if total != 3 {
		t.Errorf("count all = %d, want 3", total)
	}

	activeTotal, err := store.Count(ctx, StatusActive)
	if err != nil {
		t.Fatalf("count active: %v", err)
	}
	if activeTotal != 2 {
		t.Errorf("count active = %d, want 2", activeTotal)
	}

	archivedTotal, err := store.Count(ctx, StatusArchived)
	if err != nil {
		t.Fatalf("count archived: %v", err)
	}
	if archivedTotal != 1 {
		t.Errorf("count archived = %d, want 1", archivedTotal)
	}

	if _, err := store.Count(ctx, Status("deleted")); !errors.Is(err, ErrInvalidProjectStatus) {
		t.Fatalf("count invalid status = %v, want ErrInvalidProjectStatus", err)
	}
}
