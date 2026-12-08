package database

import (
	"context"
	"database/sql"
	"fmt"
)

// 本文件提供两个明确的事务入口，把「事务意图」与「SQLite 锁模式」绑死。
//
// 为什么需要这层封装：
//
// SQLite 的锁模式由两件事共同决定：
//  1. DSN 里的 `_txlock=immediate`（本项目已配置）
//  2. `BeginTx` 的 `TxOptions.ReadOnly`
//
// modernc 驱动的实现（v1.64.0 tx.go:27）是：
//
//	if !opts.ReadOnly && c.beginMode != "" {
//	    sql = "begin " + c.beginMode
//	}
//
// 也就是说：**只有 ReadOnly=false 时才会用 IMMEDIATE**。
// 如果某处为了「我要只读」而传 `&sql.TxOptions{ReadOnly: true}`，
// 它会静默变成 deferred——失去 IMMEDIATE 保护，
// 一旦该事务后续写了数据库，就会踩锁升级死锁（实测 6/8 BUSY，busy_timeout 无效）。
//
// 直接裸写 `db.BeginTx(ctx, nil)` 也有风险：读代码的人无法从调用点
// 判断这是写事务还是只读事务，也没法 review「是否该用 IMMEDIATE」。
//
// 因此约定：
//   · 所有写事务 → WriteTx
//   · 真正只读且需要一致快照的长事务 → ReadTx
//   · 业务代码里不出现裸的 db.BeginTx
//
// 注意：ReadTx 只应用于「确实需要多语句一致快照」的场景。
// 单条 SELECT 直接 db.QueryRow 即可，不必开事务——
// 制造不必要的事务反而会占用连接。

// WriteTx 开启一个可写事务，使用 SQLite 的 IMMEDIATE 锁模式。
//
// IMMEDIATE 的作用：事务一开始就获取写锁，而不是等到第一次写时才升级。
// 这消除了「先读后写」的锁升级死锁，也让事务内读到的数据在提交前
// 不会被其他写事务改动（校验结果天然可信）。
//
// 本项目所有状态变更都是「先校验（读）后更新（写）」，因此必须用这个入口。
//
// 使用约定：
//
//	· 必须 defer tx.Rollback()——Commit 之后调用是无害的 no-op
//	· 事务内的一切读写都必须走这个 tx，绝不能混用 db
//	  （混用会申请第二个连接；并发接近连接池上限时会死锁到 context 超时）
//	· 不允许在事务内再调用 WriteTx 或 ReadTx（嵌套事务会开新连接，直接死锁）
func WriteTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin write transaction: %w", err)
	}
	return tx, nil
}

// ReadTx 开启一个显式声明为只读的事务。
//
// 它绕过 `_txlock=immediate`（因为 ReadOnly=true 时驱动不加 IMMEDIATE），
// 因此走 deferred 模式：不占写锁，不阻塞写事务，也不被写事务阻塞。
//
// # 重要：驱动不强制只读语义（已实测 2026-12-08）
//
// `TxOptions{ReadOnly: true}` 在 modernc.org/sqlite 中**只是选择 begin 语句的提示**，
// 驱动并不会在连接层强制只读。实测结果：
//
//	ReadOnly:true 事务内执行 INSERT → 【成功】，数据真的写入了
//	vs. 以 mode=ro 打开数据库 → 写入失败 "attempt to write a readonly database"
//
// 也就是说：**ReadTx 不能用来防止误写**，它只用来避免不必要的写锁。
// 真正要禁止写，必须用 `mode=ro` 打开连接，或在 code review 中约束。
//
// 因此使用约定是：
//
//	· ReadTx 只用于「确实只读」的场景（由开发者保证，不由驱动保证）
//	· 一旦在 ReadTx 内误写，会静默成功并升级为写事务——
//	  这比报错更危险，所以 ReadTx 的使用面要尽量小
//	· 需要「多语句一致快照」时用它；单条 SELECT 直接 db.QueryRow 即可
func ReadTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin read transaction: %w", err)
	}
	return tx, nil
}
