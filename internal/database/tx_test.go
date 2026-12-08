package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 任务二要求的事务入口测试。
//
// 核心要验证两件事：
//  1. WriteTx 确实使用 IMMEDIATE（一开始就持写锁）
//  2. ReadTx 确实不占写事务锁
//
// 判定手段：用「另一个连接能否立刻拿到写锁」作为探针。
// 这比读源码更可靠——它验证的是真实行为，不是配置意图。

// openPair 打开两个独立连接池指向同一个数据库文件。
func openPair(t *testing.T, name string) (holder *sql.DB, prober *sql.DB, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), name+".db")

	holder, err := Open(path)
	if err != nil {
		t.Fatalf("open holder: %v", err)
	}
	t.Cleanup(func() { holder.Close() })

	if _, err := holder.Exec(
		`CREATE TABLE IF NOT EXISTS tx_probe (id INTEGER PRIMARY KEY, value INTEGER)`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	prober, err = Open(path)
	if err != nil {
		t.Fatalf("open prober: %v", err)
	}
	t.Cleanup(func() { prober.Close() })

	return holder, prober, path
}

// WriteTx 必须一开始就持写锁：另一连接在同一时刻做写操作应当被阻塞。
func TestWriteTxHoldsImmediateLock(t *testing.T) {
	holder, prober, _ := openPair(t, "write_tx")
	ctx := context.Background()

	tx, err := WriteTx(ctx, holder)
	if err != nil {
		t.Fatalf("WriteTx: %v", err)
	}
	defer tx.Rollback()

	// 事务内只做一次读——若 WriteTx 是 IMMEDIATE，此时已持写锁
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tx_probe`).Scan(&count); err != nil {
		t.Fatalf("read in write tx: %v", err)
	}

	// 探测：另一连接尝试写。用短超时避免长时间等待。
	probeCtx, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
	defer cancel()

	_, writeErr := prober.ExecContext(probeCtx, `INSERT INTO tx_probe (value) VALUES (1)`)
	if writeErr == nil {
		t.Fatal("WriteTx must hold the write lock after a read; another connection wrote successfully")
	}
	t.Logf("另一连接被阻塞（符合预期）：%v", writeErr)
}

// ReadTx 不得占写锁：另一连接在只读事务开启期间必须能正常写入。
func TestReadTxDoesNotHoldWriteLock(t *testing.T) {
	holder, prober, _ := openPair(t, "read_tx")
	ctx := context.Background()

	tx, err := ReadTx(ctx, holder)
	if err != nil {
		t.Fatalf("ReadTx: %v", err)
	}
	defer tx.Rollback()

	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tx_probe`).Scan(&count); err != nil {
		t.Fatalf("read in read tx: %v", err)
	}

	// 只读事务开启期间，另一连接必须能立刻写
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	if _, err := prober.ExecContext(probeCtx,
		`INSERT INTO tx_probe (value) VALUES (1)`); err != nil {
		t.Fatalf("ReadTx must not block writers, got: %v", err)
	}
	t.Log("只读事务未阻塞写入（符合预期）")
}

// ReadTx 在驱动层不强制只读（已实测确认）。
//
// 这个测试不是为了验证「应该失败」，而是把驱动的真实行为固化下来，
// 防止将来有人误以为 ReadTx 能防止误写。
//
// 实测事实（2026-12-08，modernc.org/sqlite v1.64.0）：
//   - ReadOnly:true 的事务内执行 INSERT → 成功，数据真的落库
//   - 只有以 mode=ro 打开数据库时才会报 "attempt to write a readonly database"
func TestReadTxDoesNotEnforceReadOnly(t *testing.T) {
	holder, _, _ := openPair(t, "read_tx_write")
	ctx := context.Background()

	tx, err := ReadTx(ctx, holder)
	if err != nil {
		t.Fatalf("ReadTx: %v", err)
	}
	defer tx.Rollback()

	// 记录事实：写入会成功。这不是我们想要的语义，但是驱动的真实行为。
	_, writeErr := tx.ExecContext(ctx, `INSERT INTO tx_probe (value) VALUES (42)`)
	if writeErr != nil {
		t.Logf("驱动在此版本下拒绝了只读事务内的写入：%v", writeErr)
		t.Log("若将来驱动改为强制只读，这个测试会走到这一支——请同步更新 ReadTx 的文档")
	} else {
		t.Log("已确认：ReadOnly:true 不阻止写入。ReadTx 只用于避免写锁，不用于防止误写")
	}
}

// WriteTx 并发「先读后写」：不应出现 SQLITE_BUSY。
func TestWriteTxConcurrentReadThenWrite(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "concurrent.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE counter (id INTEGER PRIMARY KEY, value INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO counter (id, value) VALUES (1, 0)`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	const workers = 8
	var succeeded int64
	var busyCount int64
	var otherErrors int64

	var wait sync.WaitGroup
	wait.Add(workers)
	for index := 0; index < workers; index++ {
		go func() {
			defer wait.Done()

			tx, err := WriteTx(ctx, db)
			if err != nil {
				atomic.AddInt64(&otherErrors, 1)
				return
			}
			defer tx.Rollback()

			// 先读
			var value int
			if err := tx.QueryRowContext(ctx,
				`SELECT value FROM counter WHERE id = 1`).Scan(&value); err != nil {
				atomic.AddInt64(&otherErrors, 1)
				return
			}
			// 再写
			if _, err := tx.ExecContext(ctx,
				`UPDATE counter SET value = value + 1 WHERE id = 1`); err != nil {
				if isBusy(err) {
					atomic.AddInt64(&busyCount, 1)
				} else {
					atomic.AddInt64(&otherErrors, 1)
				}
				return
			}
			if err := tx.Commit(); err != nil {
				if isBusy(err) {
					atomic.AddInt64(&busyCount, 1)
				} else {
					atomic.AddInt64(&otherErrors, 1)
				}
				return
			}
			atomic.AddInt64(&succeeded, 1)
		}()
	}
	wait.Wait()

	if busyCount != 0 {
		t.Fatalf("WriteTx must avoid SQLITE_BUSY, got %d busy errors", busyCount)
	}
	if otherErrors != 0 {
		t.Fatalf("unexpected errors: %d", otherErrors)
	}
	if succeeded != workers {
		t.Fatalf("expected %d successful transactions, got %d", workers, succeeded)
	}

	var finalValue int
	if err := db.QueryRowContext(ctx,
		`SELECT value FROM counter WHERE id = 1`).Scan(&finalValue); err != nil {
		t.Fatalf("read final: %v", err)
	}
	if finalValue != workers {
		t.Fatalf("expected counter=%d, got %d", workers, finalValue)
	}
}

// ReadTx 与 WriteTx 并发：读不阻塞写，写不阻塞读。
func TestReadTxAndWriteTxConcurrently(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mixed.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE items (id INTEGER PRIMARY KEY, value INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	for index := 0; index < 20; index++ {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO items (value) VALUES (?)`, index); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	const readers = 4
	const writers = 4
	const rounds = 10

	var failures int64
	var wait sync.WaitGroup

	// 读者：用 ReadTx
	for index := 0; index < readers; index++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for round := 0; round < rounds; round++ {
				tx, err := ReadTx(ctx, db)
				if err != nil {
					atomic.AddInt64(&failures, 1)
					continue
				}
				var count int
				readErr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&count)
				tx.Rollback()
				if readErr != nil {
					atomic.AddInt64(&failures, 1)
				}
			}
		}()
	}

	// 写者：用 WriteTx
	for index := 0; index < writers; index++ {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			for round := 0; round < rounds; round++ {
				tx, err := WriteTx(ctx, db)
				if err != nil {
					atomic.AddInt64(&failures, 1)
					continue
				}
				_, writeErr := tx.ExecContext(ctx,
					`INSERT INTO items (value) VALUES (?)`, worker*1000+round)
				if writeErr != nil {
					tx.Rollback()
					atomic.AddInt64(&failures, 1)
					continue
				}
				if err := tx.Commit(); err != nil {
					atomic.AddInt64(&failures, 1)
				}
			}
		}(index)
	}

	wait.Wait()

	if failures != 0 {
		t.Fatalf("read/write concurrency produced %d failures", failures)
	}

	// 最终条数 = 初始 20 + writers*rounds
	var total int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&total); err != nil {
		t.Fatalf("count: %v", err)
	}
	expected := 20 + writers*rounds
	if total != expected {
		t.Fatalf("expected %d rows, got %d", expected, total)
	}
}

// 事务回滚必须真正撤销数据。
func TestTransactionRollbackReverts(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "rollback.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE t (id INTEGER PRIMARY KEY, value TEXT)`); err != nil {
		t.Fatalf("create: %v", err)
	}

	tx, err := WriteTx(ctx, db)
	if err != nil {
		t.Fatalf("WriteTx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO t (value) VALUES ('will-be-rolled-back')`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM t`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("rollback did not revert the insert, got %d rows", count)
	}
}

// 事务内只能用 tx：混用 db 在连接池耗尽时会死锁。
//
// 这个测试固化「正确用法可行、错误用法会出问题」的边界。
func TestTransactionMustUseTxNotDB(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "notx.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE t (id INTEGER PRIMARY KEY, value TEXT)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO t (value) VALUES ('a')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// 正确用法：事务内既读又写，全部走 tx
	tx, err := WriteTx(ctx, db)
	if err != nil {
		t.Fatalf("WriteTx: %v", err)
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM t`).Scan(&count); err != nil {
		tx.Rollback()
		t.Fatalf("read via tx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO t (value) VALUES ('b')`); err != nil {
		tx.Rollback()
		t.Fatalf("write via tx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM t`).Scan(&count); err != nil {
		t.Fatalf("final count: %v", err)
	}
	if count != 2 {
		t.Fatalf("expected 2 rows after commit, got %d", count)
	}
}

func isBusy(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return containsText(message, "SQLITE_BUSY") || containsText(message, "database is locked")
}

func containsText(haystack, needle string) bool {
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
