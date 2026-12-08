# 第二阶段 Execution 核心专项审查报告

> 日期：2026-12-08
> 审查对象：第二阶段已完成的 Go 代码（`internal/domain`、`internal/task`、`internal/execution`、`internal/database`）
> 审查方式：源码阅读 + 驱动源码核实 + 实验验证 + 测试执行
> 本轮未修改任何业务代码

---

## 一、检查范围

| 范围 | 文件 |
|---|---|
| 事务与连接 | `internal/database/database.go`、`internal/database/txlock_test.go` |
| Execution 核心 | `internal/execution/service.go`、`store.go`、`reclaim.go`、`task_service.go`、`token.go`、`errors.go` |
| 状态机 | `internal/task/state.go` |
| 领域基础 | `internal/domain/domain.go` |
| 数据库迁移 | `database/migrations/00001_init.sql`、`00002_settings_seed.sql` |
| CI 配置 | `.github/workflows/test.yml`（本轮新增） |

---

## 二、检查方法

任务明确要求「不能仅凭 SQLite 通用行为推断 modernc 驱动行为」。因此本轮所有关键结论都通过以下三种手段之一获得：

| 手段 | 用在哪 |
|---|---|
| **读驱动源码** | `_txlock` 的实现路径、`opts.ReadOnly` 的分支判断 |
| **读 Go 标准库源码** | `database/sql` 如何传递 `TxOptions.ReadOnly` |
| **写独立探测程序实测** | 事务实际持锁行为、并发写入的 BUSY 行为、锁升级死锁 |
| **写审计测试** | 跨任务操作、幂等性、迟到请求、token 绑定 |

所有实测都在 `C:\Users\86158\AppData\Local\Temp\opencode\` 下的独立程序中完成，不污染项目。

---

## 三、SQLite 事务锁专项审查

### 3.1 驱动源码核实

**文件**：`modernc.org/sqlite@v1.64.0/tx.go`

```go
func newTx(ctx context.Context, c *conn, opts driver.TxOptions) (*tx, error) {
	r := &tx{c: c, ctx: ctx}

	sql := "begin"
	if !opts.ReadOnly && c.beginMode != "" {
		sql = "begin " + c.beginMode
	}

	if err := r.exec(ctx, sql); err != nil {
		return nil, err
	}
	return r, nil
}
```

**关键发现**：`_txlock` **只在 `!opts.ReadOnly` 时生效**。

驱动源码第 431 行：`c.beginMode = v`（来自 DSN 的 `_txlock` 参数）。

### 3.2 `ReadOnly` 由谁决定

**文件**：Go 标准库 `database/sql/ctxutil.go` 第 97–105 行

```go
func ctxDriverBegin(ctx context.Context, opts *TxOptions, ci driver.Conn) (driver.Tx, error) {
	if ciCtx, is := ci.(driver.ConnBeginTx); is {
		dopts := driver.TxOptions{}
		if opts != nil {
			dopts.Isolation = driver.IsolationLevel(opts.Isolation)
			dopts.ReadOnly = opts.ReadOnly
		}
		return ciCtx.BeginTx(ctx, dopts)
	}
	...
```

**结论**：

- `db.BeginTx(ctx, nil)` → `opts == nil` → `dopts.ReadOnly = false`
- `db.Begin(ctx, &sql.TxOptions{ReadOnly: true})` → 才会是 `true`
- 本项目的 9 处 `BeginTx` 调用**全部传 `nil`**

### 3.3 实测验证（不靠推断）

**探测方法**：用两个独立的 `*sql.DB` 连接同一文件。事务 T 开启后做一次读，然后让另一个连接尝试 `BEGIN IMMEDIATE` + 写入。若被 BUSY 阻塞，说明 T 已持写锁。

**实测结果**（`txprobe4`，2026-12-08）：

| 配置 | 实测结论 |
|---|---|
| `_txlock=immediate` + `BeginTx(nil)` | **已持写锁（BEGIN IMMEDIATE）** |
| `_txlock=immediate` + `BeginTx(ReadOnly:true)` | 未持写锁（deferred 只读） |
| 无 `_txlock` + `BeginTx(nil)` | 未持写锁（deferred 只读） |
| 无 `_txlock` + `BeginTx(ReadOnly:true)` | 未持写锁（deferred 只读） |

**这证实了三件事**：

1. `_txlock=immediate` 确实生效。
2. 本项目所有 `BeginTx(ctx, nil)` 都会执行 `BEGIN IMMEDIATE`。
3. 驱动确实会区分只读事务——但我们从没传过 `ReadOnly: true`。

### 3.4 逐项结论

| # | 检查项 | 结论 | 依据 |
|---|---|---|---|
| 1 | `_txlock=immediate` 的实际实现 | **PASS** | 源码 + 实测双重确认 |
| 2 | 是否作用于所有 `BeginTx` | **PASS**（当前代码） | 9 处调用全传 `nil`，全部 IMMEDIATE |
| 3 | 只读事务是否也执行 IMMEDIATE | **PASS（无此情况）** | 代码中没有纯只读事务 |
| 4 | 是否存在只读事务误占写锁 | **PASS（当前无风险）** | 见下方风险分析 |
| 5 | 所有写事务是否确实需要 IMMEDIATE | **PASS** | 见下方事务清单 |
| 6 | 能否统一写事务入口 | **NEEDS IMPROVEMENT** | 见问题 P3 |
| 7 | `busy_timeout` 是否对每连接生效 | **PASS** | `TestPragmasApplyToEveryPooledConnection` 逐连接校验 |
| 8 | WAL + 池 8 + busy_timeout 的实际效果 | **PASS（有前提）** | 见 3.6 |

### 3.5 事务清单（读/写性质）

| 方法 | 位置 | 性质 | 需要 IMMEDIATE |
|---|---|---|---|
| `CheckWritable` | `database.go:111` | 只读探针（`CREATE TEMP TABLE`） | ❌ 不需要 |
| `Claim` | `service.go:101` | 写 | ✅ |
| `MarkRunning` | `service.go:267` | 读后写 | ✅ |
| `RenewLease` | `service.go:317` | 条件写 | ✅ |
| `endExecutionWithSummary`（被 Release/Complete/Fail 调用） | `service.go:452` | 读后写 | ✅ |
| `ReclaimExpiredExecution` | `reclaim.go:45` | 读后写 | ✅ |
| `ForcingCancelExpired` | `reclaim.go:227` | 读后写 | ✅ |
| `LockTaskForCancel` | `reclaim.go:312` | 读后写 | ✅ |
| `CreateTask` | `task_service.go:112` | 读后写 | ✅ |

**唯一可能不需要 IMMEDIATE 的是 `CheckWritable`**，它只执行 `CREATE TEMP TABLE`（不写主库）。但它是 `/readyz` 探针，调用频率极低，占用一瞬间写锁无实际影响。

**结论：当前 8 个业务写事务全部需要 IMMEDIATE，没有多余的。**

### 3.6 并发效果实测

| 场景 | 结果 |
|---|---|
| 8 并发「先读后写」，deferred | 2 成功 / 6 BUSY |
| 8 并发「先读后写」，`busy_timeout=20000` | 3 成功 / 5 BUSY（**加大超时无效**） |
| 8 并发「先读后写」，`_txlock=immediate` | **8 成功 / 0 BUSY** |
| 8 并发纯读 | 8 成功 / 0 失败（不受影响） |

**重要说明**：`busy_timeout` 对「锁升级死锁」无效，只对「等待已被其他连接持有的锁」有效。这正是必须用 `_txlock=immediate` 的原因。

---

## 四、Execution 状态与并发专项审查

### 4.1 逐项结论

| # | 检查项 | 结论 | 证据 |
|---|---|---|---|
| 1 | ClaimTask 是否在单事务完成领取 | **PASS** | 事务内完成：条件 UPDATE + `INSERT execution` + `INSERT step` + `UPDATE agent`，Commit 后才发事件 |
| 2 | attempt_no 是否用事务内真实值 | **PASS** | 用 `RETURNING attempt_count`；压力测试 8×6×6 无冲突 |
| 3 | 部分唯一索引是否真正兜底 | **PASS** | `TestDatabaseBlocksSecondActiveExecution` 绕过服务直接插入被拒 |
| 4 | RenewLease 是否校验 execution_id + token | **PASS** | `WHERE id=? AND status='active' AND claim_token_hash=? AND lease_expires_at>?` |
| 5 | ReleaseExecution 是否防止旧 execution 释放新 execution | **⚠️ FAIL** | 见问题 **P1** |
| 6 | CompleteExecution / FailExecution 幂等性 | **PASS** | `TestAuditCompleteIdempotency`：重复上报被拒，状态不变 |
| 7 | Reclaim 与 Renew 是否可能竞争 | **PASS** | 条件互斥（`<= now` vs `> now`），且都在单语句内完成 |
| 8 | Cancel 与 ForceCancel 是否重复结束 execution | **PASS** | `TestAuditCancelAndForceCancelNoDoubleEnd` |
| 9 | 旧 Worker 迟到请求是否无法影响新 execution | **PASS** | `TestAuditLateRequestDoesNotAffectNewExecution` 四种上报全部被拒 |
| 10 | 所有状态变更是否使用事务内 tx | **PASS** | `service.db.` 无任何直接写调用 |

**9 PASS / 1 FAIL**

### 4.2 唯一失败项：问题 P1（跨任务操作未校验归属）

#### 现象

`VerifyClaimToken` 只按 `execution_id` 校验，**不校验该 execution 是否属于传入的 `task_id`**：

```go
// store.go VerifyClaimToken
row := tx.QueryRowContext(ctx, `
    SELECT ... FROM task_executions
     WHERE id = ? AND status = 'active' AND claim_token_hash = ?`,
    executionID, claimTokenHash)
```

而 `endExecutionWithSummary`（Release/Complete/Fail 共用）用传入的 `taskID` 去：

1. 读任务状态
2. 校验状态机
3. 更新任务

两者的 `executionID` 与 `taskID` 之间**没有绑定校验**。

#### 实测确认可利用

`audit_crosstask2_test.go` 的两个用例**确认了漏洞**：

```text
TestAuditCrossTaskSameStatus:
  第一个领到: task-2
  第二个领到: task-1
  VULNERABILITY CONFIRMED: task-1's execution completed task-2
  task-1 状态: running      ← 仍是 running，其 execution 却已 ended
  task-2 状态: review       ← 被别的任务的 execution 推进到 review
```

```text
TestAuditCrossTaskRelease:
  VULNERABILITY: released task task-2 using execution of task task-1
  task-2 should stay claimed, got pending
```

#### 严重性评估

| 维度 | 评估 |
|---|---|
| 是否真实可利用 | **当前不可**。HTTP 层尚未实现，没有把 `task_id` 与 `execution_id` 分开暴露的入口 |
| 一旦实现 HTTP 会怎样 | **可利用**。若按设计文档 `POST /tasks/{id}/status` 的形态实现，攻击者持有任意合法 token 就能操作任意任务 |
| 影响 | 任务状态被错误推进；一个任务的 execution 被另一个任务结束；实际执行中的 Worker 失租却不知情 |

#### 为什么这是缺陷而非设计选择

`docs/api-design.md` 第 654 行明确规定：

```text
| 2 | execution 存在且 `task_id` 匹配 | 409 `execution_mismatch` |
```

第 84 行也定义了错误码 `execution_mismatch`。**代码没有实现这条校验，属于实现与设计不符。**

#### 当前为何「侥幸」没被早期测试发现

已有测试的 `taskID` 与 `executionID` 都来自**同一次 Claim 的返回值**，天然匹配。只有刻意构造不匹配组合才暴露——这正是本轮审计测试做的。

### 4.3 建议修复方案（待确认后执行）

**方案**：让 `VerifyClaimToken` 接收 `taskID` 并在 SQL 里校验归属。

```go
func (store *Store) VerifyClaimToken(
    ctx context.Context, tx *sql.Tx,
    taskID, executionID, claimTokenHash string, now time.Time,
) (*Record, error) {
    row := tx.QueryRowContext(ctx, `
        SELECT `+recordColumns+`
          FROM task_executions
         WHERE id = ? AND task_id = ?           -- ← 新增
           AND status = 'active' AND claim_token_hash = ?`,
        executionID, taskID, claimTokenHash)
    ...
}
```

同时把 `endExecutionWithSummary`、`MarkRunning` 的调用改为传入 `taskID`。

**不匹配时的错误码**：应返回 `domain.ErrExecutionMismatch`（新增），映射到 HTTP `409 execution_mismatch`，与设计文档一致。

**影响面**：

| 文件 | 改动 |
|---|---|
| `internal/execution/store.go` | `VerifyClaimToken` 签名 + SQL |
| `internal/execution/service.go` | 3 处调用传 `taskID` |
| `internal/domain/domain.go` | 新增 `ErrExecutionMismatch` |
| 现有测试 | 无破坏（都是匹配组合） |

**预计改动量**：约 20 行。

---

## 五、Claim Token 安全检查

| # | 检查项 | 结论 | 证据 |
|---|---|---|---|
| 1 | 随机数是否足够安全 | **PASS** | `crypto/rand` 32 字节（256 位）；`base64url` 后 46 字符 |
| 2 | 数据库是否只存 SHA-256 | **PASS** | `TestAuditClaimTokenSecurity` 断言库内值 ≠ 明文且 == SHA-256(明文)，长度 64 |
| 3 | 比较是否避免明文暴露 | **PASS** | 全程只比较哈希；明文仅在 `ClaimResult` 里出现一次 |
| 4 | 日志是否泄漏 token | **PASS** | `internal/execution` 无任何日志调用；`ClaimResult` 未被 `%+v` 打印 |
| 5 | token 是否绑定 execution | **PASS** | 哈希存于 `task_executions` 行；`TestAuditClaimTokenSecurity` 验证跨 execution 使用被拒 |
| 6 | 轮换/失效后旧 token 是否不可用 | **PASS** | `TestAuditOldTokenCannotResurrectOldExecution`：结束后续租被拒、不能驱动新 execution |

**6/6 PASS**

### 一个补充观察（非缺陷）

`domain.ErrNotLeaseHolder` 与 `ErrLeaseExpired` 的错误信息里都带 `execution_id`，但不带 token。这是合理的——`execution_id` 不是凭据。

---

## 六、Race Detector

### 6.1 本机无法运行的原因（已核实，非配置问题）

```text
$ go test -race ./internal/execution/...
go: -race requires cgo; enable cgo by setting CGO_ENABLED=1
```

| 检查 | 结果 |
|---|---|
| `CGO_ENABLED` | `0` |
| gcc / clang / cl | 全部未找到 |
| Docker | 不可用 |
| WSL 发行版 | **未安装**（`wsl -l -v` 报「没有已安装的分发版」） |

**这是环境限制，不是代码或配置缺陷。** 按任务要求，不安装 MinGW（会引入 CGO 构建依赖）。

### 6.2 已准备的 Linux CI 配置

新增 `.github/workflows/test.yml`，包含三个 job：

| job | 用途 | CGO |
|---|---|---|
| `build-no-cgo` | **守住生产构建策略** | `CGO_ENABLED=0` |
| `race` | Race Detector | `CGO_ENABLED=1` |
| `lint` | gofmt + vet | 默认 |

关键设计：

**1. 明确隔离「生产构建」与「测试工具链」**

```yaml
build-no-cgo:
  env:
    CGO_ENABLED: "0"     # 生产配置
  run: |
    go build ./...
    go test ./... -count=1

race:
  env:
    CGO_ENABLED: "1"     # 仅测试
  run: |
    go test -race -count=1 ./...
    go test -race -count=5 ./internal/execution/...
    go test -race -count=5 ./internal/database/...
```

**2. 主动防止 CGO 依赖混入生产**

```yaml
- name: Verify go.mod has no CGO-only dependency
  run: |
    if grep -q "mattn/go-sqlite3" go.mod go.sum 2>/dev/null; then
      echo "::error::mattn/go-sqlite3 (CGO-only) found; this breaks the no-CGO production build"
      exit 1
    fi
```

这条断言的意义：任何人为了「让 race 跑得更顺」而换成 `mattn/go-sqlite3`，CI 会立刻失败。**CGO 只能用于测试工具链，不能进入生产依赖。**

**3. 对并发敏感包加压**

`-count=5` 重复跑 `internal/execution` 与 `internal/database`，放大竞争窗口。单次执行很容易「运气好」通过。

### 6.3 当前状态

**Race Detector 未执行（NEEDS TEST）。**

必须在 Linux CI 或任何有 GCC 的环境跑一次 `go test -race ./...`。

我已做的替代验证（不能替代 race，但能发现逻辑级并发问题）：

| 手段 | 轮次 | 结果 |
|---|---|---|
| 并发领取（20 goroutine 抢 1 任务） | 20 | 20/20 通过，每次恰好 1 个成功 |
| `database` + `execution` 全量 | 15 | 15/15 通过 |
| 压力：8 任务 × 6 Worker × 6 轮 | 1 | 不变式成立，0 冲突 |
| 并发回收（5 × 5） | 1 | 每轮恰好回收 1 次 |

**这些验证的是「状态一致性」，不是「内存数据竞争」。** 报告中如实标注为 NEEDS TEST。

---

## 七、发现的问题汇总

| # | 问题 | 严重性 | 状态 |
|---|---|---|---|
| **P1** | `VerifyClaimToken` 未校验 execution 归属该 task | **高**（实现 HTTP 后可利用） | **已确认，待修复** |
| **P2** | 无纯只读事务，但将来如果加会误占写锁 | 中（潜在） | 建议加统一入口 |
| **P3** | `BeginTx(ctx, nil)` 分散在 9 处，无统一封装 | 低（可维护性） | 建议 |
| **P4** | `CheckWritable` 用 IMMEDIATE 做只读探针 | 极低 | 可接受 |
| **P5** | Race Detector 未执行 | 中（验证缺口） | CI 已配置，待跑 |

### 7.1 P2 / P3 详细说明

**P2**：当前代码没有纯只读事务，所以 `_txlock=immediate` 不产生浪费。但若将来有人写：

```go
tx, _ := db.BeginTx(ctx, nil)   // 意图只读
defer tx.Rollback()
tx.QueryRow(`SELECT ...`)       // 实际持写锁
```

就会无谓阻塞其他写事务。**这是个陷阱**。

**P3**：9 处 `service.db.BeginTx(ctx, nil)` 都是手写的。如果将来有人改成 `db.BeginTx(ctx, &sql.TxOptions{ReadOnly:true})`，就会静默失去 `IMMEDIATE` 保护（实测已确认这种组合是 deferred），引发 `SQLITE_BUSY`。

**建议**：提供两个明确的入口，让「意图」与「锁模式」绑定：

```go
// WriteTx 用于所有写事务，强制 IMMEDIATE
func WriteTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
    return db.BeginTx(ctx, nil)
}

// ReadTx 用于纯只读事务，显式标记 ReadOnly（走 deferred，不占写锁）
func ReadTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
    return db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}
```

配合 lint 规则或 code review 约定：业务代码里禁止直接出现 `db.BeginTx`。

---

## 八、测试执行结果

### 8.1 当前代码（含审计测试）

```text
internal/execution:  PASS=43  FAIL=2
```

**两个失败都是审计测试，记录的是问题 P1：**

```text
--- FAIL: TestAuditCrossTaskSameStatus
    VULNERABILITY CONFIRMED: task-1's execution completed task-2

--- FAIL: TestAuditCrossTaskRelease
    VULNERABILITY: released task task-2 using execution of task task-1
```

**这两个测试是为了暴露缺陷而写的，失败是预期结果。** 修复 P1 后它们应转为 PASS。

### 8.2 其余包

```text
internal/config    ok
internal/database  ok
internal/event     ok
internal/security  ok
internal/task      ok
```

`gofmt -l .` 无输出，`go vet ./...` 通过。

---

## 九、是否建议验收 Execution 核心

### 结论：**有条件建议验收**

#### 条件

| # | 条件 | 阻塞程度 |
|---|---|---|
| 1 | **修复问题 P1**（execution 归属校验） | **必须**，否则 HTTP 层一上线就是漏洞 |
| 2 | 在 Linux CI 跑通 `go test -race ./...` | **必须**，这是唯一的并发验证缺口 |

#### 理由

**P1 是必须修的**，原因不是「理论上可能有问题」，而是：

1. 已用测试**实证**了跨任务操作成功。
2. 设计文档明确要求这条校验（`api-design.md` 654 行），代码没实现。
3. 修复成本约 20 行，且不破坏任何现有测试。
4. 一旦 HTTP 层实现，这就是一个「持有任一合法 token 即可操作任意任务」的漏洞。

**但 P1 不影响当前验收的完整性**：因为 HTTP 层尚未实现，漏洞**当前不可触发**。Execution 核心的其他 9 项并发检查全部 PASS。

#### 建议的验收顺序

```text
1. 修复 P1（约 20 行）→ 审计测试转 PASS
2. 推送 CI 配置，在 GitHub Actions 跑 race
3. race 通过后，验收 Execution 核心
4. 再进入第二阶段的剩余任务（项目 CRUD、配对、上报服务）
```

#### 不建议现在做的事

| 不做 | 原因 |
|---|---|
| 在 Windows 上装 MinGW 跑 race | 会引入 CGO 构建依赖，破坏「免 CGO」策略 |
| 因为审计测试失败就删掉它们 | 它们记录的是真实缺陷，应保留并在修复后转绿 |
| 跳过 P1 直接做 HTTP 层 | 会把漏洞从「不可触发」变成「可触发」 |

---

## 十、本轮新增文件

| 文件 | 用途 |
|---|---|
| `.github/workflows/test.yml` | Linux CI：race + 无 CGO 构建验证 + lint |
| `internal/execution/audit_crosstask_test.go` | 跨任务操作审计（记录 P1） |
| `internal/execution/audit_crosstask2_test.go` | 跨任务操作审计（同状态下的利用） |
| `internal/execution/audit_idempotency_test.go` | 幂等性、迟到请求、重复结束 |
| `internal/execution/audit_token_test.go` | Token 生成、存储、绑定、失效 |
| `docs/phase-2-execution-audit.md` | 本报告 |

**未修改任何业务代码。** 审计测试若在修复后仍失败，说明修复不完整。

---

## 附录：实测程序清单

以下程序在临时目录运行，不在项目内：

| 程序 | 目的 | 关键结论 |
|---|---|---|
| `walprobe` | 连接池 1 vs 8 的读延迟 | 252ms vs 13.8ms |
| `walprobe2` | 并发写 BUSY 与读吞吐 | 并发写无 BUSY；读吞吐 5.5 倍 |
| `walprobe3` | 事务内用 db 的死锁 | 1.5s context deadline exceeded |
| `uniqprobe` | partial unique index 可行性 | 拒绝第二个 active，多轮历史共存 |
| `busyprobe` | 锁升级死锁 | deferred 6/8 BUSY，加超时无效 |
| `txlockprobe` | `_txlock=immediate` 效果 | immediate 8/8 成功，读不受影响 |
| `txprobe4` | `BeginTx` 实际锁行为 | 确认 `ReadOnly:false` 时走 IMMEDIATE |
