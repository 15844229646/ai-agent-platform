// Package database 负责 SQLite 连接与迁移执行。
//
// 连接参数集中在此处，避免 PRAGMA 散落在业务代码里。
// 迁移只允许新增文件（database/migrations/NNNNN_*.sql），启动时自动执行。
package database

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// Open 打开 SQLite 连接池并设置必要的 PRAGMA。
//
// 关键点：
//   - WAL：读写并发。读不阻塞写、写不阻塞读
//   - foreign_keys：SQLite 默认关闭，必须显式打开（连接级）
//   - busy_timeout：写冲突等待（连接级）
//   - _txlock=immediate：事务一开始就取写锁，避免锁升级死锁（见下）
//   - 连接池 8：WAL 下读可并发
//
// PRAGMA 的生效范围（modernc 的 _pragma DSN 参数在 newConn 中对每个新连接执行）：
//   - journal_mode：数据库级持久设置，只需生效一次
//   - busy_timeout / foreign_keys / synchronous：连接级，每个连接都要设
//
// 为什么必须 _txlock=immediate（2026-12-08 实测，8 并发，modernc v1.64.0）：
//
//	写优先（UPDATE 先行）  : ok=8  busy=0   ← busy_timeout 生效
//	先读后写（锁升级）     : ok=2  busy=6   ← busy_timeout 提到 20s 也无效
//	先读后写 + immediate   : ok=8  busy=0   ← 死锁消除
//	并发只读 + immediate   : ok=8  busy=0   ← 读数不受影响
//
// 原因是 SQLite 的默认事务是 deferred：先读只拿读锁，写时才尝试升级。
// 两个事务都持读锁又都想升级时互相等待，SQLite 直接返回 SQLITE_BUSY，
// 不进入 busy_timeout 的等待循环。
//
// 本项目的状态变更全是「先校验（读）后更新（写）」——声明执行、续租、
// 结束轮次、回收——正好踩中这个模式。改为 immediate 后事务一开始就拿写锁，
// 读到的数据在提交前不会被动，既消除死锁，也顺带保证了校验的有效性。
//
// 代价：写事务完全串行（SQLite 本就如此）。读事务不受影响，
// WAL + 连接池 8 的收益仍然完整保留。
func Open(databasePath string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(databasePath), 0o755); err != nil {
		return nil, fmt.Errorf("create database dir: %w", err)
	}

	parameters := url.Values{}
	parameters.Add("_pragma", "journal_mode(WAL)")
	parameters.Add("_pragma", "busy_timeout(5000)")
	parameters.Add("_pragma", "foreign_keys(1)")
	parameters.Add("_pragma", "synchronous(NORMAL)")
	parameters.Add("_pragma", "wal_autocheckpoint(1000)")
	// 所有事务默认 BEGIN IMMEDIATE（开始时即取写锁）。
	// 见下方 BeginImmediate 的说明：本项目全是「先校验后更新」，
	// 用默认的 deferred 会踩锁升级死锁且 busy_timeout 无效。
	parameters.Add("_txlock", "immediate")

	dsn := "file:" + filepath.ToSlash(databasePath) + "?" + parameters.Encode()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", databasePath, err)
	}

	// WAL 下读可并发。SQLite 的写仍是全局串行，但 8 个连接足够本项目
	// （1 Worker + 数个控制台请求 + 1 个 sweep goroutine）。
	// 再多无收益（实测 16 连接与 8 连接吞吐相同）。
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite %s: %w", databasePath, err)
	}
	return db, nil
}

// VerifyPragmasOnConnection 在指定连接上校验 PRAGMA 是否真的生效。
//
// 这是对「连接级 PRAGMA」的回归保护：如果将来换驱动或改 DSN，
// 新连接可能静默变成「外键关闭、无 busy 等待」，那类问题很难在生产中发现。
func VerifyPragmasOnConnection(ctx context.Context, db *sql.DB) (map[string]string, error) {
	connection, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire connection: %w", err)
	}
	defer connection.Close()

	names := []string{"journal_mode", "foreign_keys", "busy_timeout", "synchronous"}
	values := make(map[string]string, len(names))
	for _, name := range names {
		var value string
		if err := connection.QueryRowContext(ctx, "PRAGMA "+name).Scan(&value); err != nil {
			return nil, fmt.Errorf("read pragma %s: %w", name, err)
		}
		values[name] = value
	}
	return values, nil
}

// CheckWritable 用于 /readyz：确认数据库可读且 schema 完好。
//
// 早先的实现用 `CREATE TEMP TABLE` 做写探针，但实测（2026-12-08）证明
// 它仍会占用主库写锁——另一个连接的写入被阻塞 520ms 后返回 SQLITE_BUSY。
// 在一个每几秒被调用的健康检查里占写锁，会干扰真实的业务写入。
//
// 改为只读探测：用 ReadTx（deferred 只读，不占写锁）读取迁移版本表。
// 这能同时验证「库可访问」「schema 已初始化」，且完全不阻塞写。
//
// 注：不验证「能写」是有意的。写能力由实际业务操作来暴露；
// 健康检查不该为了探测而制造写竞争。
func CheckWritable(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	tx, err := ReadTx(ctx, db)
	if err != nil {
		return fmt.Errorf("begin readiness transaction: %w", err)
	}
	defer tx.Rollback()

	// goose_db_version 由迁移创建；能读到它说明 schema 已就绪。
	var versionID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(id) FROM goose_db_version`).Scan(&versionID); err != nil {
		return fmt.Errorf("readiness probe failed (schema not initialized?): %w", err)
	}
	return nil
}

// InitializePRAGMAs 记录启动时的关键 PRAGMA 实际值，便于排查。
func InitializePRAGMAs(db *sql.DB) (map[string]string, error) {
	names := []string{"journal_mode", "foreign_keys", "busy_timeout", "synchronous"}
	values := make(map[string]string, len(names))

	for _, name := range names {
		var value string
		if err := db.QueryRow("PRAGMA " + name).Scan(&value); err != nil {
			return nil, fmt.Errorf("read pragma %s: %w", name, err)
		}
		values[name] = value
	}
	return values, nil
}
