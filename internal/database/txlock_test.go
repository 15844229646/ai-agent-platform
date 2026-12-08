package database

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// 回归测试：事务必须是 BEGIN IMMEDIATE。
//
// 背景（2026-12-08 实测）：SQLite 默认事务是 deferred，多个「先读后写」
// 的事务会互相持读锁等待升级，SQLite 直接返回 SQLITE_BUSY，
// busy_timeout 不生效。本项目所有状态变更都是这个模式，必须用 immediate。
//
// 这个测试模拟真实场景：8 个并发事务，每个先 SELECT 再 UPDATE。
// 若 DSN 里丢了 _txlock=immediate，这里会大量出现 busy 错误。
func TestTransactionsUseImmediateLocking(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "txlock.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE counter (id INTEGER PRIMARY KEY, value INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO counter (id, value) VALUES (1, 0)`); err != nil {
		t.Fatalf("seed counter: %v", err)
	}

	const workers = 8
	var succeeded int64
	var busyErrors int64
	var otherErrors int64

	var wait sync.WaitGroup
	wait.Add(workers)
	for index := 0; index < workers; index++ {
		go func() {
			defer wait.Done()

			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				atomic.AddInt64(&busyErrors, 1)
				return
			}

			// 先读（deferred 模式下会先拿读锁）
			var value int
			if err := tx.QueryRowContext(ctx,
				`SELECT value FROM counter WHERE id = 1`).Scan(&value); err != nil {
				tx.Rollback()
				atomic.AddInt64(&otherErrors, 1)
				return
			}

			// 再写（deferred 模式下这里会尝试升级为写锁而失败）
			if _, err := tx.ExecContext(ctx,
				`UPDATE counter SET value = value + 1 WHERE id = 1`); err != nil {
				tx.Rollback()
				if isBusyError(err) {
					atomic.AddInt64(&busyErrors, 1)
				} else {
					atomic.AddInt64(&otherErrors, 1)
				}
				return
			}

			if err := tx.Commit(); err != nil {
				if isBusyError(err) {
					atomic.AddInt64(&busyErrors, 1)
				} else {
					atomic.AddInt64(&otherErrors, 1)
				}
				return
			}
			atomic.AddInt64(&succeeded, 1)
		}()
	}
	wait.Wait()

	if busyErrors != 0 {
		t.Fatalf("got %d SQLITE_BUSY errors; DSN likely lost _txlock=immediate", busyErrors)
	}
	if otherErrors != 0 {
		t.Fatalf("got %d unexpected errors", otherErrors)
	}
	if succeeded != workers {
		t.Fatalf("expected %d successful transactions, got %d", workers, succeeded)
	}

	// 计数器最终值必须等于成功次数（每次 +1）
	var finalValue int
	if err := db.QueryRowContext(ctx,
		`SELECT value FROM counter WHERE id = 1`).Scan(&finalValue); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	if finalValue != workers {
		t.Fatalf("expected counter=%d, got %d", workers, finalValue)
	}
}

// 并发只读不受 immediate 影响（读不需要事务）。
func TestConcurrentReadsRemainFast(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "reads.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE items (id INTEGER PRIMARY KEY, value TEXT)`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	const readers = 8
	const iterations = 50
	var failures int64

	var wait sync.WaitGroup
	wait.Add(readers)
	for index := 0; index < readers; index++ {
		go func() {
			defer wait.Done()
			for loop := 0; loop < iterations; loop++ {
				var count int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&count); err != nil {
					atomic.AddInt64(&failures, 1)
				}
			}
		}()
	}
	wait.Wait()

	if failures != 0 {
		t.Fatalf("concurrent reads should never fail, got %d failures", failures)
	}
}

func isBusyError(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return contains(message, "SQLITE_BUSY") || contains(message, "database is locked")
}

func contains(haystack, needle string) bool {
	if len(needle) > len(haystack) {
		return false
	}
	for index := 0; index+len(needle) <= len(haystack); index++ {
		if haystack[index:index+len(needle)] == needle {
			return true
		}
	}
	return false
}
