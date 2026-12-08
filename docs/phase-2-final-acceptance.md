# Execution 核心最终验收报告

> 日期：2026-12-08
> 范围：P1 修复复核 + 信息泄漏审查 + 事务入口复核 + Race CI 状态
> 未做：Worker、OpenCode 集成、MCP、任何第二阶段新功能
> 未推送 Gitee

---

## 结论速览

| 审查项 | 结论 |
|---|---|
| P1 跨任务授权修复 | **PASS** |
| VerifyClaimToken 错误语义 | **PASS**（本轮修正了判定顺序） |
| 信息泄漏防护 | **PASS**（本轮修复了真实泄漏） |
| WriteTx / ReadTx | **PASS** |
| `/readyz` 不占写锁 | **PASS** |
| gofmt / vet / test | **PASS**（167 项） |
| **Race Detector** | **NEEDS TEST**（本机无 CGO，须 Linux CI 实测） |
| 密钥/敏感文件检查 | **PASS** |

**验收建议：有条件通过。** 唯一未完成项是 Race Detector 必须在 Linux CI 实跑。

---

## 一、P1 跨任务授权修复结果

### 1.1 修复内容

`VerifyClaimToken` 的 SQL 条件增加 `task_id`：

```go
// internal/execution/store.go
row := tx.QueryRowContext(ctx, `
    SELECT `+recordColumns+`
      FROM task_executions
     WHERE id = ?
       AND task_id = ?
       AND status = 'active'
       AND claim_token_hash = ?`,
    executionID, taskID, claimTokenHash)
```

签名同步改为接收 `taskID`，所有调用点（`MarkRunning`、`endExecutionWithSummary`）都已更新。

### 1.2 验证

| 场景 | 结果 |
|---|---|
| 跨任务 Complete / Fail / Release | 全部返回 `ErrExecutionMismatch` |
| 两任务状态均未被污染 | 均保持 `running` |
| 原审计测试 `TestAuditCrossTaskSameStatus` | 由 FAIL 转 **PASS** |
| 原审计测试 `TestAuditCrossTaskRelease` | 由 FAIL 转 **PASS** |

---

## 二、VerifyClaimToken 错误语义与信息泄漏审查

### 2.1 本轮发现并修复的真实泄漏

**修复前的判定顺序**（有缺陷）：

```text
1. execution 不存在        → ErrNotFound
2. task_id 不匹配          → ErrExecutionMismatch   ← 泄漏归属
3. execution 已结束        → ErrExecutionEnded      ← 泄漏状态
4. token 不匹配            → ErrNotLeaseHolder
5. 租约过期                → ErrLeaseExpired
```

**问题**：token 校验排在归属与状态之后。持有**任意错误 token** 的人可以拿它当探针：

```text
用错 token 试 execution E1
  → 返回 ErrExecutionMismatch ⇒ 得知 E1 存在，且属于别的任务
  → 返回 ErrExecutionEnded    ⇒ 得知 E1 存在，且已结束
```

这违反任务要求「错误 token 不得探测其他 task 的 execution 归属」与「只有 token 验证成功后才允许返回状态信息」。

**修复后的判定顺序**：

```text
1. execution 不存在        → ErrNotFound
2. token 不匹配            → ErrNotLeaseHolder     ← 提到最前
3. task_id 不匹配          → ErrExecutionMismatch
4. execution 已结束        → ErrExecutionEnded
5. 租约过期                → ErrLeaseExpired
```

**原理**：token 是唯一凭据。在它被证明正确之前，不透露任何关于该 execution 的信息。

### 2.2 附加加固：常量时间比较

```go
func secureCompare(left, right string) bool {
    leftBytes := []byte(left)
    rightBytes := []byte(right)
    if len(leftBytes) != len(rightBytes) {
        return false
    }
    return subtle.ConstantTimeCompare(leftBytes, rightBytes) == 1
}
```

避免通过响应时间推断匹配长度（哈希都是固定 64 字符，但长度不等时能立即判负）。

### 2.3 测试有效性验证

这是一次**反向验证**——我临时把 token 校验移回最后，确认测试确实能抓到问题：

```text
修复前（临时还原顺序）：
  TestLeak_WrongTokenAndWrongTaskRevealsNothing
  FAIL: wrong token must report ErrNotLeaseHolder,
        got execution does not belong to current attempt:
        execution 01a254d3-... does not belong to task task-a
```

失败信息直接指出了泄漏内容与任务归属——证明该测试有效，不是「怎么写都能过」。

恢复正确顺序后测试转 PASS。

### 2.4 全部执行入口复核

| 入口 | 是否经归属校验 | 说明 |
|---|---|---|
| `MarkRunning` | ✅ | 调用 `VerifyClaimToken(taskID, executionID, hash)` |
| `CompleteExecution` | ✅ | 经 `endExecutionWithSummary` → `VerifyClaimToken` |
| `FailExecution` | ✅ | 同上 |
| `ReleaseExecution` | ✅ | 同上 |
| `ReclaimExpiredExecution` | ⚠️ 不适用 | 系统回收，无调用方 token；按 `execution_id` 直接结束（见下方说明） |
| `LockTaskForCancel` | ⚠️ 不适用 | 控制台操作，不接收 token |
| `ForceCancelExpired` | ⚠️ 不适用 | 系统强制，不接收 token |

**关于三个「不适用」的说明**：

- `ReclaimExpiredExecution` 是**系统内部**行为，由 sweep goroutine 调用，没有外部调用方。它按 `execution_id` 结束轮次是设计意图（回收过期租约），不存在「跨任务授权」概念。
- `LockTaskForCancel` / `ForceCancelExpired` 是**控制台/系统**操作，不接收 claim token，因此不适用 token 归属校验。它们按 `task_id` 操作，天然无跨任务问题。

**结论：所有接收 claim token 的外部入口（4 个）都经过了归属校验，无绕过路径。**

### 2.5 新增安全测试（`internal/execution/infoleak_test.go`）

| # | 场景 | 测试 | 结果 |
|---|---|---|---|
| 1 | 正确 token + 正确 task_id → 通过 | `TestLeak_CorrectTokenAndTaskPasses` | PASS |
| 2 | 错误 token + 错误 task_id → 不泄漏归属/状态 | `TestLeak_WrongTokenAndWrongTaskRevealsNothing` | PASS |
| 3 | 正确 token + 错误 task_id → `ErrExecutionMismatch` | `TestLeak_CorrectTokenWrongTaskReportsMismatch` | PASS |
| 4 | 已结束 execution + 错误 token → 不泄漏结束状态 | `TestLeak_EndedExecutionWithWrongTokenHidesStatus` | PASS |
| 4b | 已结束 execution + 正确 token → 允许报 Ended | `TestLeak_EndedExecutionWithCorrectTokenReportsEnded` | PASS |
| 5 | 旧 execution token → 不能操作新 execution | `TestLeak_OldTokenCannotOperateNewExecution` | PASS |
| 6 | 跨任务 Complete / Fail / Release 全部拒绝 | `TestLeak_CrossTaskAllOperationsRejected` | PASS |
| 补充 | 错误 token 的错误码必须统一 | `TestLeak_WrongTokenErrorIsUniform` | PASS |

**测试 4 与 4b 是一对对照**：同样的「已结束」状态，错误 token 只能拿到 `ErrNotLeaseHolder`，正确 token 才能拿到 `ErrExecutionEnded`。这精确刻画了信息边界。

### 2.6 审计测试保留情况

| 文件 | 状态 |
|---|---|
| `audit_crosstask_test.go` | 保留 |
| `audit_crosstask2_test.go` | 保留 |
| `audit_idempotency_test.go` | 保留 |
| `audit_token_test.go` | 保留 |
| `ownership_test.go` | 保留 |
| `infoleak_test.go` | **本轮新增** |

**一个都没删除、跳过或弱化。**

---

## 三、WriteTx / ReadTx 审查结果

### 3.1 使用分布

| 入口 | 数量 | 位置 |
|---|---|---|
| `WriteTx` | **8** | 全部业务写事务 |
| `ReadTx` | **1** | `/readyz` 探针 |
| 裸 `db.BeginTx` | **0** | 业务代码中已无 |

`WriteTx` 的 8 处：`Claim`、`MarkRunning`、`RenewLease`、`endExecutionWithSummary`、`ReclaimExpiredExecution`、`ForceCancelExpired`、`LockTaskForCancel`、`CreateTask`。

### 3.2 逐项确认

| 检查项 | 结论 | 证据 |
|---|---|---|
| 所有业务写事务用 WriteTx | **PASS** | 8 处全迁移 |
| ReadTx 只用于真正读取 | **PASS** | 仅 `CheckWritable` 读 `goose_db_version` |
| ReadTx 不是强制只读 | **PASS**（已记录） | 见 §四.3 实测 |
| `/readyz` 不用 CREATE TEMP TABLE | **PASS** | 已改为只读查询 |
| 事务内只用 tx 不开嵌套 | **PASS** | 无嵌套调用；`TestTransactionMustUseTxNotDB` 覆盖 |
| 保留事务入口与并发测试 | **PASS** | 8 项 tx 测试全保留 |

### 3.3 ReadTx 的语义边界（重要）

代码注释已明确写清：

> `ReadOnly: true` 在 modernc 驱动中**只是选择 begin 语句的提示**，驱动不会在连接层强制只读。
> 因此 **ReadTx 不能用来防止误写**，它只用来避免不必要的写锁。

这条对使用者的约束是：`ReadTx` 只用于「开发者保证只读」的场景，且使用面应尽量小。全项目仅 1 处。

---

## 四、SQLite 锁行为实测结果

三个探测程序均在临时目录运行，不污染项目。

### 4.1 事务锁模式

| 配置 | 实测 | 结论 |
|---|---|---|
| `_txlock=immediate` + `BeginTx(nil)` | 另一连接被 BUSY | 确实 IMMEDIATE |
| `_txlock=immediate` + `BeginTx(ReadOnly:true)` | 另一连接可写 | deferred |
| 无 `_txlock` + `BeginTx(nil)` | 另一连接可写 | deferred |

### 4.2 并发写行为

| 场景 | 成功 / BUSY |
|---|---|
| 8 并发「先读后写」，deferred，timeout=5s | 2 / 6 |
| 同上，timeout=20s | 3 / 5（**加大超时无效**） |
| `_txlock=immediate` | **8 / 0** |
| 8 并发纯读 | 8 / 0（不受影响） |

### 4.3 `CREATE TEMP TABLE` 的代价

| 探测 | 结果 |
|---|---|
| 事务内 `CREATE TEMP TABLE` 后，另一连接写主库 | **被阻塞 520ms 后 SQLITE_BUSY** |

结论：`CREATE TEMP TABLE` **仍占主库写锁**，不适合放在高频健康检查里。已改为只读查询。

### 4.4 `ReadOnly: true` 是否强制只读

| 操作 | 结果 |
|---|---|
| `ReadOnly:true` 事务内 `INSERT` | **成功**，数据真的落库（最终行数 1） |
| 以 `mode=ro` 打开数据库后 `INSERT` | 失败 `attempt to write a readonly database (8)` |

结论：**驱动不强制只读**。这条已写入 `ReadTx` 的注释与测试。

---

## 五、全部测试结果

### 5.1 汇总

```text
PASS: 167    FAIL: 0
```

（上一轮 156 项 + 本轮新增 11 项安全测试）

### 5.2 各包

| 包 | 结果 |
|---|---|
| `internal/config` | ok |
| `internal/database` | ok |
| `internal/event` | ok |
| `internal/execution` | ok |
| `internal/security` | ok |
| `internal/task` | ok |

### 5.3 静态检查

| 检查 | 结果 |
|---|---|
| `gofmt -l database internal services workers` | 无输出（clean） |
| `go vet ./...` | PASS |

### 5.4 Hub 运行检查

```text
$ go build ./services/hub/cmd/hub   → exit 0

GET /healthz → 200 {"status":"ok","version":"0.1.0-dev","uptime_seconds":2}
GET /readyz  → 200 {"migration_version":2,"status":"ready"}
```

### 5.5 `go test -race`

**未执行**：

```text
go: -race requires cgo; enable cgo by setting CGO_ENABLED=1
```

环境确认：

| 项 | 值 |
|---|---|
| `CGO_ENABLED` | 0 |
| gcc / clang / cl | 全部未找到 |
| WSL 发行版 | 未安装（`wsl -l -q` 空） |

按任务要求**未安装 MinGW**，不改变免 CGO 的生产构建策略。

---

## 六、Race Detector CI 状态

**状态：NEEDS TEST**

`.github/workflows/test.yml` 逐项核对（静态检查，非执行结果）：

| 要求 | 配置 | 状态 |
|---|---|---|
| Linux Runner | `runs-on: ubuntu-latest` | ✅ 已配置 |
| 安装 GCC / build-essential | `sudo apt-get install -y build-essential` | ✅ 已配置 |
| `CGO_ENABLED=1` 跑 race | `race` job 内 `env: CGO_ENABLED: "1"` + `go test -race ./...` | ✅ 已配置 |
| `CGO_ENABLED=0` 生产构建 | `build-no-cgo` job | ✅ 已配置 |
| 禁止 mattn/go-sqlite3 | `grep -q "mattn/go-sqlite3" go.mod go.sum` 命中即 fail | ✅ 已配置 |
| Race Job 不允许跳过/忽略失败 | 无 `t.Skip`、无 `-short`、无 `|| true` | ✅ 已检查 |

**但这些只是配置存在，CI 尚未实际运行。**

按任务要求：**未执行 = NEEDS TEST，不得标记 PASS。**

本地已核对 `go.mod` / `go.sum`：**无 `mattn/go-sqlite3`**，直接依赖为 chi / uuid / goose / modernc，全部纯 Go。

---

## 七、未解决问题

| # | 问题 | 严重性 | 状态 |
|---|---|---|---|
| 1 | **Race Detector 未实跑** | 中（验证缺口） | **NEEDS TEST**，须 Linux CI |
| 2 | 主仓库未纳入 git | 低（工程实践） | 见 §八 |
| 3 | 无强制约束「禁止裸 BeginTx」 | 低 | 建议 lint 或 review 约定 |
| 4 | `ReadTx` 不强制只读（驱动行为） | 低 | 已记录并有测试固化 |

**没有阻塞性缺陷。** 第 1 项是唯一的验证缺口。

---

## 八、Git 检查结果

### 8.1 当前状态

```text
主仓库 D:\.AcmpJob\ai-agent-platform
  → 不是 git 仓库（无 .git）
  → 因此没有 git status / git diff 可查
```

**这是一个需要你确认的实际情况**：本项目的代码从未纳入版本控制，只有 `docs/` 被同步到公开镜像仓库。

### 8.2 敏感文件检查

| 检查项 | 结果 |
|---|---|
| `configs/hub.json`（真实配置） | 不存在 |
| `workers/windows/worker.json` | 不存在 |
| `data/` 目录 | 不存在 |
| `*.db` 数据库文件 | 不存在 |
| `*credentials*.json` | 不存在 |
| `*.log` | 不存在 |
| `.env` | 不存在 |

`.gitignore` 覆盖验证：`data/`、`*.db`、`configs/*.json`、`*credentials*`、`node_modules/`、`dist/`、`*.log` 全部命中。

### 8.3 代码内凭据泄漏检查

| 检查 | 结果 |
|---|---|
| `internal/execution` 是否有日志输出 token | 无 |
| 错误信息是否含 token 明文/哈希 | 无（只含 `executionID`） |
| `infoleak_test.go` 是否硬编码真实 token | 无（都用 `ct_attacker_guessed_token` 等明显假值） |

### 8.4 建议的提交信息

若决定把主仓库纳入 git，建议分两次提交：

**第一次：纳入版本控制（仅代码与配置模板）**

```text
chore: 初始化 Go 模块与项目骨架

- services/hub：Hub 入口与装配
- internal/{config,database,domain,event,execution,httpapi,security,task}
- workers/windows：Worker 启动自检骨架
- database/migrations：00001_init.sql + 00002_settings_seed.sql
- configs/hub.example.json、workers/windows/worker.example.json（仅模板）
- scripts/、.github/workflows/
- .gitignore（排除 data/、*.db、真实配置、凭据）
```

**第二次：本轮的 P1 修复与信息泄漏加固**

```text
fix(execution): 修复跨任务授权缺陷并加固信息泄漏防护

P1 跨任务授权
- VerifyClaimToken 增加 task_id 归属校验（写入 SQL 条件而非应用层）
- 签名增加 taskID 参数，所有调用点同步更新
- 新增 ErrExecutionMismatch 精确错误语义
- 修复：task-1 的合法 token 可以结束 task-2 的执行轮次

信息泄漏防护
- 调整 explainVerifyFailure 判定顺序：token 校验提到归属与状态之前
- 修复：错误 token 可探测其他任务的 execution 归属与结束状态
- 新增 secureCompare（crypto/subtle 常量时间比较）

事务入口
- 新增 database.WriteTx / ReadTx，把事务意图与 SQLite 锁模式绑定
- 8 处业务写事务迁移到 WriteTx
- /readyz 从 CREATE TEMP TABLE 改为只读查询
  （实测 CREATE TEMP TABLE 仍占主库写锁 520ms）

测试
- 新增 infoleak_test.go（8 项信息泄漏防护测试）
- 新增 ownership_test.go（8 项归属校验测试）
- 新增 tx_test.go（8 项事务入口测试）
- 修复 internal/event 的时序依赖测试（会随机挂 600s）
- 全部 167 项测试通过

未执行
- go test -race 需 CGO，本机无 gcc；已配置 Linux CI，待实跑
```

### 8.5 推送

**未推送 Gitee。** 等你确认。

---

## 九、最终验收建议

### 建议：**有条件通过**

**已满足的条件**：

1. P1 跨任务授权缺陷已修复，并有反向验证（临时还原顺序测试会失败）
2. 信息泄漏防护已加固，判定顺序正确，8 项测试覆盖
3. 事务入口统一，业务代码无裸 `BeginTx`
4. `/readyz` 不再占写锁
5. 167 项测试通过，gofmt / vet clean
6. Hub 可启动，健康检查正常
7. 无敏感文件、无凭据泄漏

**必须先完成的条件**：

| # | 条件 | 理由 |
|---|---|---|
| 1 | 在 Linux CI 跑通 `go test -race ./...` | 唯一未验证项。若无 CGO 环境就宣称并发安全，等于没验证 |

### 建议流程

```text
1. 你确认主仓库是否纳入 git（当前无版本控制）
2. 纳入后推送，触发 GitHub Actions
3. 确认 race job 通过（不能是 skip/忽略）
4. 验收 Execution 核心
5. 进入第二阶段剩余任务
```

### 若 CI 上 race 失败

处理原则：

- 不跳过、不加 `t.Skip`、不加 `-short`、不 `|| true`
- 定位真实竞争，区分「测试代码竞争」与「业务代码竞争」
- 两者都要修，但测试代码的竞争通常改测试结构，业务代码的竞争必须改实现

---

## 附录：关键代码位置

| 关注点 | 文件:行 |
|---|---|
| 归属校验 SQL | `internal/execution/store.go` `VerifyClaimToken` |
| 错误语义判定顺序 | `internal/execution/store.go` `explainVerifyFailure` |
| 常量时间比较 | `internal/execution/store.go` `secureCompare` |
| 事务入口 | `internal/database/tx.go` `WriteTx` / `ReadTx` |
| 只读健康探针 | `internal/database/database.go` `CheckWritable` |
| 信息泄漏测试 | `internal/execution/infoleak_test.go` |
| 归属校验测试 | `internal/execution/ownership_test.go` |
| 事务入口测试 | `internal/database/tx_test.go` |
| CI 配置 | `.github/workflows/test.yml` |
