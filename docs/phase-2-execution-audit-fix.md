# Execution 核心审查修复报告

> 日期：2026-12-08
> 范围：P1 跨任务授权缺陷修复 + 事务入口统一 + Race CI
> 未做：Worker、OpenCode 集成、MCP、HTTP 业务层
> 未推送 Gitee

---

## 一、P1 根因

### 1.1 缺陷描述

`VerifyClaimToken` 只校验 `execution_id` 与 `claim_token_hash`，**不校验该 execution 是否属于调用方传入的 `task_id`**。

而结束路径（Release / Complete / Fail）用**传入的 `taskID`** 去读任务状态、校验状态机、更新任务。两者之间没有绑定。

### 1.2 为什么能造成实际影响

```text
T1: Worker A 领到 task-1 → execution E1 + token TA
T2: Worker B 领到 task-2 → execution E2 + token TB
T3: 两者都推进到 running

T4: 用「task-2 + E1 + TA」调用 Complete
    · VerifyClaimToken 查到 E1（active，hash 匹配）→ 通过
    · 读 task-2 的状态 → running
    · 状态机 running → review 合法 → 通过
    · EndExecution(E1)  ← 结束了 task-1 的轮次
    · UPDATE tasks SET status='review' WHERE id='task-2'  ← 改的是 task-2
```

结果：

- `task-1` 的实际执行轮次被结束，但它的任务状态仍是 `running`（不一致）
- `task-2` 被推进到 `review`，而它真正的 Worker 还在跑（轮次却仍 active）
- 两个任务的状态都错了，且没有报错

### 1.3 为什么之前没被发现

已有测试里 `taskID` 与 `executionID` 都来自**同一次 Claim 的返回值**，天然匹配。只有刻意构造不匹配组合才暴露——这正是上一轮审计做的事。

---

## 二、修复前后对比

### 2.1 修复前

```go
// 只按 execution_id 查
row := tx.QueryRowContext(ctx, `
    SELECT ... FROM task_executions
     WHERE id = ? AND status = 'active' AND claim_token_hash = ?`,
    executionID, claimTokenHash)
```

调用方：
```go
service.store.VerifyClaimToken(ctx, tx, executionID, claimTokenHash, now)
```

审计结果（`TestAuditCrossTaskSameStatus`）：

```text
VULNERABILITY CONFIRMED: task-1's execution completed task-2
task-1 状态: running      ← 其 execution 已 ended
task-2 状态: review       ← 被别的任务的 execution 推进
```

### 2.2 修复后

```go
// 三元归属写进 SQL 条件
row := tx.QueryRowContext(ctx, `
    SELECT ... FROM task_executions
     WHERE id = ?
       AND task_id = ?              -- ← 新增
       AND status = 'active'
       AND claim_token_hash = ?`,
    executionID, taskID, claimTokenHash)
```

调用方：
```go
service.store.VerifyClaimToken(ctx, tx, taskID, executionID, claimTokenHash, now)
```

审计结果：

```text
被拒（正确）：execution does not belong to current attempt:
  execution 01a254b2-... does not belong to task task-1
task-1 状态: running
task-2 状态: running       ← 两个任务都不受污染
```

### 2.3 错误语义（按优先级）

| 优先级 | 情形 | 错误 | 理由 |
|---|---|---|---|
| 1 | execution 不存在 | `ErrNotFound` | 无从判断，直接说「没有」 |
| 2 | execution 存在但 task_id 不匹配 | **`ErrExecutionMismatch`** | 跨任务组合最可疑 |
| 3 | execution 已结束 | `ErrExecutionEnded` | 旧轮次的迟到上报 |
| 4 | claim token 不匹配 | `ErrNotLeaseHolder` | 凭据错误 |
| 5 | 租约已过期 | `ErrLeaseExpired` | 凭据正确但超时 |

**为什么 `ErrExecutionMismatch` 排在 `ErrExecutionEnded` 之前**：

若先检查状态，攻击者可以用「该 execution 已结束」这条错误去推断**其他任务**的执行进度。跨任务组合必须在任何状态信息泄露之前拦下。

### 2.4 归属校验放在 SQL 里而不是应用层

若写成「先读出来，再在 Go 里比较 task_id」，会留下两个问题：

1. **竞态窗口**：读与写之间任务可能被改。
2. **容易漏调用点**：将来新增一个上报接口，很容易忘记比较。

写进 `WHERE` 后：一致性由单条查询保证，且漏掉参数会导致编译失败（签名强制）。

---

## 三、事务入口设计

### 3.1 为什么需要封装

SQLite 的锁模式由两件事共同决定：

1. DSN 的 `_txlock=immediate`
2. `BeginTx` 的 `TxOptions.ReadOnly`

驱动实现（`modernc v1.64.0 tx.go:27`）：

```go
if !opts.ReadOnly && c.beginMode != "" {
    sql = "begin " + c.beginMode
}
```

**只有 `ReadOnly=false` 才用 IMMEDIATE。** 直接裸写 `db.BeginTx(ctx, nil)` 有两个问题：

- 读代码的人无法从调用点判断这是写事务还是只读事务
- 有人为了「只读」而传 `ReadOnly: true`，会静默失去 IMMEDIATE 保护

### 3.2 两个入口

```go
// WriteTx：可写事务，IMMEDIATE
func WriteTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
    return db.BeginTx(ctx, nil)
}

// ReadTx：只读事务，deferred，不占写锁
func ReadTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
    return db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}
```

### 3.3 一个必须记录的驱动行为（本轮实测发现）

**`ReadOnly: true` 在 modernc 驱动中不强制只读。**

实测（2026-12-08）：

| 场景 | 结果 |
|---|---|
| `ReadOnly:true` 事务内 `INSERT` | **成功**，数据真的落库（最终行数 1） |
| 以 `mode=ro` 打开数据库后 `INSERT` | 失败 `attempt to write a readonly database (8)` |

因此 `ReadTx` 的定位必须写清楚：

- ✅ 它保证**不占写锁**（deferred）
- ❌ 它**不能防止误写**

我在 `ReadTx` 的注释里记录了这一点，并留了一个测试 `TestReadTxDoesNotEnforceReadOnly` 固化该行为。若将来驱动改为强制只读，该测试会走另一分支并提示更新文档。

**这个发现修正了我上一轮的错误假设**（原注释写「ReadTx 内写会显式失败」）。

### 3.4 使用约定（已写入代码注释）

1. 所有写事务 → `WriteTx`
2. 真正只读且需要一致快照 → `ReadTx`
3. 单条 SELECT → 直接 `db.QueryRow`，**不要开事务**（制造不必要的事务会占连接）
4. 事务内一切操作只用 `tx`，绝不混用 `db`
5. **禁止在事务内再调用 `WriteTx`/`ReadTx`**（嵌套会申请新连接，并发高时死锁）

---

## 四、BeginTx 调用迁移清单

| 原调用位置 | 原写法 | 迁移后 | 性质 |
|---|---|---|---|
| `database.go:111`（`CheckWritable`） | `db.Begin()` | **`ReadTx`** | 只读探针 |
| `service.go:101`（`Claim`） | `service.db.BeginTx(ctx, nil)` | `database.WriteTx` | 写 |
| `service.go:267`（`MarkRunning`） | 同上 | `database.WriteTx` | 读后写 |
| `service.go:317`（`RenewLease`） | 同上 | `database.WriteTx` | 条件写 |
| `service.go:452`（`endExecutionWithSummary`） | 同上 | `database.WriteTx` | 读后写 |
| `reclaim.go:45`（`ReclaimExpiredExecution`） | 同上 | `database.WriteTx` | 读后写 |
| `reclaim.go:227`（`ForceCancelExpired`） | 同上 | `database.WriteTx` | 读后写 |
| `reclaim.go:312`（`LockTaskForCancel`） | 同上 | `database.WriteTx` | 读后写 |
| `task_service.go:112`（`CreateTask`） | 同上 | `database.WriteTx` | 读后写 |

**结果**：

- 8 处写事务 → `WriteTx`
- 1 处只读探针 → `ReadTx`
- 业务代码中**已无裸 `db.BeginTx`**（只剩 `tx.go` 内部的两次实现调用）

### 4.1 `CheckWritable` 的额外修正

原实现用 `CREATE TEMP TABLE` 做写探针。实测发现它**仍会占用主库写锁**：

```text
CREATE TEMP TABLE 仍占主库写锁（另一连接被阻塞 520ms，错误：SQLITE_BUSY）
```

在一个每几秒被调用的 `/readyz` 探针里占写锁，会干扰真实业务写入。

改为：用 `ReadTx` 读取 `goose_db_version` 表。

- 验证「库可访问」+「schema 已初始化」
- 完全不阻塞写
- 未迁移的库会被正确报告为未就绪（新增子测试覆盖）

**注**：不再验证「能写」是有意的。写能力由实际业务操作暴露；健康检查不该为了探测而制造写竞争。

### 4.2 `ReadTx` 的实际使用范围

全项目只有 1 处：`CheckWritable`。

**没有为了「用上接口」而制造额外事务。** 其余所有查询都是单条 `db.QueryRowContext` / `db.QueryContext`，不需要事务。

---

## 五、测试结果

### 5.1 总览

```text
通过: 156    失败: 0
```

`gofmt -l database internal services workers` 无输出；`go vet ./...` 连续 3 次通过。

### 5.2 任务一要求的 6 个授权场景

新增 `internal/execution/ownership_test.go`：

| # | 场景 | 测试 | 结果 |
|---|---|---|---|
| 1 | task-a + task-a execution + 正确 Token → 成功 | `TestOwnershipMatchedTripleSucceeds` | ✅ |
| 2 | task-a + task-b execution + task-b 正确 Token → `execution_mismatch` | `TestCrossTaskWithValidOtherTokenIsMismatch` | ✅ |
| 3 | task-a + task-b execution + task-a Token → 拒绝 | `TestCrossTaskExecutionWithOwnTokenIsRejected` | ✅ |
| 4 | task-a + task-a execution + 错误 Token → 拒绝 | `TestCorrectTripleWithWrongTokenIsRejected` | ✅ |
| 5 | 旧 execution 操作新 execution → 拒绝 | `TestOldExecutionCannotOperateNewExecution` | ✅ |
| 6 | 跨任务 Complete / Fail / Release 全部拒绝 | `TestCrossTaskCompleteFailReleaseAllRejected`（3 子测试） | ✅ |

补充：

| 场景 | 测试 | 结果 |
|---|---|---|
| execution 不存在 → `ErrNotFound`（不是 mismatch） | `TestUnknownExecutionReportsNotFound` | ✅ |
| 错误信息不泄漏 token（明文或哈希） | `TestOwnershipErrorDoesNotLeakToken` | ✅ |

### 5.3 保留的审计测试（全部转绿）

| 测试 | 修复前 | 修复后 |
|---|---|---|
| `TestAuditCrossTaskSameStatus` | ❌ FAIL（漏洞复现） | ✅ PASS |
| `TestAuditCrossTaskRelease` | ❌ FAIL（漏洞复现） | ✅ PASS |
| `TestAuditCrossTaskOperationIsRejected` | ✅（被状态机偶然挡住） | ✅ PASS（现在被归属校验拦住） |
| `TestAuditCompleteIdempotency` | ✅ | ✅ |
| `TestAuditLateRequestDoesNotAffectNewExecution` | ✅ | ✅ |
| `TestAuditCancelAndForceCancelNoDoubleEnd` | ✅ | ✅ |
| `TestAuditClaimTokenSecurity` | ✅ | ✅ |
| `TestAuditOldTokenCannotResurrectOldExecution` | ✅ | ✅ |

**一个测试都没删。** 两个原本记录漏洞的测试现在转为通过，证明修复有效。

### 5.4 任务二要求的事务测试

新增 `internal/database/tx_test.go`：

| 要求 | 测试 | 结果 |
|---|---|---|
| WriteTx 确实使用 IMMEDIATE | `TestWriteTxHoldsImmediateLock` | ✅ 另一连接写入被阻塞（符合预期） |
| ReadTx 不获取写事务锁 | `TestReadTxDoesNotHoldWriteLock` | ✅ 只读事务期间写入立刻成功 |
| ReadTx 不强制只读（事实记录） | `TestReadTxDoesNotEnforceReadOnly` | ✅ 记录驱动真实行为 |
| WriteTx 并发先读后写 | `TestWriteTxConcurrentReadThenWrite` | ✅ 8 并发，`SQLITE_BUSY` 为 0，计数精确 |
| ReadTx 与 WriteTx 并发 | `TestReadTxAndWriteTxConcurrently` | ✅ 4 读 4 写 × 10 轮，0 失败，行数精确 |
| 事务回滚正确 | `TestTransactionRollbackReverts` | ✅ |
| 不存在 db/tx 混用死锁 | `TestTransactionMustUseTxNotDB` | ✅ |
| CheckWritable 不占写锁 | `TestCheckWritableDoesNotTakeWriteLock` | ✅ |

### 5.5 现有并发测试未被破坏

| 测试 | 轮次 | 结果 |
|---|---|---|
| 并发领取（20 goroutine 抢 1 任务） | 20 | 20/20 通过，每次恰好 1 个成功 |
| 压力：8 任务 × 6 Worker × 6 轮 | 1 | `claimed=34 released=34 conflicts=0`，不变式成立 |
| 并发回收（5 × 5） | 1 | 每轮恰好回收 1 次 |
| 并发续租（8 并发） | 1 | 正确 token 全成功，错误 token 全失败 |

---

## 六、Race Detector 结果

### 6.1 本机仍未执行

```text
go: -race requires cgo; enable cgo by setting CGO_ENABLED=1
```

环境确认（同上一轮）：`CGO_ENABLED=0`、无 gcc/clang/cl、无 Docker、**WSL 未安装发行版**。

按任务要求**未安装 MinGW**，不改变项目的免 CGO 生产构建策略。

### 6.2 CI 配置检查结果

`.github/workflows/test.yml` 逐项核对：

| 要求 | 状态 |
|---|---|
| Linux Ubuntu Runner | ✅ `ubuntu-latest` |
| 安装 GCC | ✅ `build-essential` |
| 使用项目 Go 版本 | ✅ `go-version-file: go.mod` |
| 执行 `go test -race ./...` | ✅ |
| 继续使用 modernc.org/sqlite | ✅ 未改依赖 |
| 禁止引入 mattn/go-sqlite3 | ✅ CI 有断言 + 本地已核对 |
| 保留生产构建无 CGO 检查 | ✅ 独立 job，`CGO_ENABLED=0` |

**本地复核 `go.mod` / `go.sum`**：无 `mattn/go-sqlite3`。直接依赖为 chi / uuid / goose / modernc，全部纯 Go。

### 6.3 状态

**Race Detector：NEEDS TEST（需在 CI 跑）**

替代验证已执行（不能替代 race，但能发现逻辑级并发问题）：

- 并发领取连跑 20 次全过
- 全量 156 个测试通过
- 压力测试不变式成立

**这些验证的是「状态一致性」，不是「内存数据竞争」。** 如实标注为未完成项。

---

## 七、是否还有未解决问题

| # | 问题 | 严重性 | 状态 |
|---|---|---|---|
| 1 | Race Detector 未执行 | 中（验证缺口） | CI 已配好，待跑 |
| 2 | `ReadTx` 不强制只读（驱动行为） | 低 | 已在注释与测试中记录 |
| 3 | 业务代码无强制约束「禁止裸 BeginTx」 | 低 | 建议加 lint 规则或 review 约定 |
| 4 | `CheckWritable` 不再验证「可写」 | 极低 | 有意为之，见 §4.1 |

**没有阻塞性问题。**

第 1 项是环境限制；第 2、3、4 项都已记录并有明确取舍。

### 7.1 修复过程中发现并修掉的测试缺陷（`internal/event`）

全量跑测试时 `internal/event` 超时 **600 秒**，定位到 `TestConcurrentPublishAndSubscribe`。

**根因**：读者 goroutine 无条件 `<-channel` 等 10 条事件，但订阅发生在发布开始**之后**，可能完全错过所有事件 → 永久阻塞在 channel 上，直到 `-timeout` 触发。

**为什么是概率性的**：单独跑该测试 100% 通过（订阅赶上了），但在全量测试的并发压力下，调度顺序变化就会卡死。这是典型的「时序依赖测试」。

**修复**：

1. 先启动所有订阅者并等待就绪信号，再开始发布——消除「错过全部事件」。
2. 读者改为 `select` + 超时兜底，不假设一定能收满 N 条。
3. 发布完成后由主 goroutine 主动取消订阅，读者立即退出。

**效果**：耗时从 2.5 秒降到 0.00 秒，消费 932 条事件（4 订阅者 × ~233），语义正确。

**这不是业务代码的缺陷**，是测试自身的缺陷。但它的危害是真实的：一个会随机挂 600 秒的测试会让 CI 长期不可信。

---

## 八、是否建议验收 Execution 核心

### 结论：**建议验收，但 Race Detector 必须补跑**

### 理由

**已解决**：

1. P1 跨任务授权缺陷已修复，6 个授权场景 + 8 个审计测试全部覆盖并通过
2. 错误语义明确（5 级优先级），错误信息不泄漏 token
3. 事务入口统一，业务代码无裸 `BeginTx`
4. 一个额外的真实发现：`CREATE TEMP TABLE` 会占主库写锁（已改为只读探针）
5. 一个额外的真实发现：`ReadOnly: true` 不强制只读（已记录，避免误用）

**仍需完成**：

| # | 条件 | 说明 |
|---|---|---|
| 1 | 在 Linux CI 跑通 `go test -race ./...` | 唯一未完成的验证 |
| 2 | 确认 CI 的 race job 通过 | 若失败需分析真实数据竞争 |

### 建议顺序

```text
1. 推送代码触发 CI（需你操作，我未推送）
2. 确认 race job 通过
3. 验收 Execution 核心
4. 进入第二阶段剩余任务（项目 CRUD、配对、上报服务）
```

### 若 CI 上 race 失败

处理原则（已写入报告，供后续参考）：

- **不跳过、不 `-short`、不加 `t.Skip`**
- 定位真实竞争：常见来源是测试里的共享 `testEnv`、goroutine 直接读写未加锁的变量
- 确认是「测试代码的竞争」还是「业务代码的竞争」——两者都要修，但处理方式不同

---

## 九、本轮改动清单

### 修改

| 文件 | 改动 |
|---|---|
| `internal/execution/store.go` | `VerifyClaimToken` 增加 `taskID` 参数与 SQL 条件；新增 `explainVerifyFailure` 五级错误语义 |
| `internal/execution/service.go` | 2 处 `VerifyClaimToken` 传 `taskID`；4 处 `BeginTx` → `WriteTx` |
| `internal/execution/reclaim.go` | 3 处 `BeginTx` → `WriteTx` |
| `internal/execution/task_service.go` | 1 处 `BeginTx` → `WriteTx` |
| `internal/database/database.go` | `CheckWritable` 改为 `ReadTx` 只读探针 |
| `internal/database/database_test.go` | `TestCheckWritable` 拆成 migrated / unmigrated 两例；新增不占写锁测试 |
| `internal/event/bus_test.go` | 修复时序依赖导致的 600s 挂起（见 §7.1） |

### 新增

| 文件 | 用途 |
|---|---|
| `internal/database/tx.go` | `WriteTx` / `ReadTx` 统一入口 |
| `internal/database/tx_test.go` | 8 个事务入口测试 |
| `internal/execution/ownership_test.go` | 8 个归属校验测试（含任务书要求的 6 场景） |
| `.github/workflows/test.yml` | Linux CI：race + 无 CGO 构建 + lint |
| `docs/phase-2-execution-audit-fix.md` | 本报告 |

### 未改动

- 数据库迁移文件
- 业务逻辑的语义（除 P1 校验）
- 任何现有测试（一个都没删）
- 架构决策

---

## 十、附：本轮实测记录

| 探测 | 目的 | 结论 |
|---|---|---|
| `txprobe4` | `BeginTx(nil)` 的实际锁行为 | `ReadOnly=false` 时走 IMMEDIATE |
| `tempprobe` | `CREATE TEMP TABLE` 是否占主库写锁 | **占锁**（阻塞 520ms），故 `CheckWritable` 改为只读 |
| `readonlyprobe` | `ReadOnly:true` 是否强制只读 | **不强制**，写入成功；只有 `mode=ro` 才拒绝 |

三个探测都揭示了我原先假设与真实行为不符的地方，已全部修正文档与测试。
