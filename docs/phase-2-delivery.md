# 第二阶段交付报告：数据库迁移与 Execution 核心

> 日期：2026-12-08
> 范围：数据库迁移 + execution 领域服务 + 测试
> 明确未做：HTTP API 业务层、Worker、OpenCode 接入、MCP、WebSocket 推送
> 未推送 Gitee，未部署，未修改用户数据

---

## 一、开发前检查结果

| # | 检查项 | 结果 | 处理 |
|---|---|---|---|
| 1 | `google/uuid` 是否直接依赖 | ❌ 原为 `// indirect` | 已通过 `go mod tidy` 提升为直接依赖 |
| 2 | Go 版本与 UUIDv7 兼容性 | ✅ Go 1.27.4，`uuid.NewV7()` 可用 | 无需处理 |
| 3 | `MaxOpenConns` 是否为 8 | ❌ 原为 1 | 已改为 8（含 `MaxIdleConns=8`） |
| 4 | PRAGMA 是否对每个池连接生效 | ✅ 已核实源码 | modernc 的 `_pragma` 在 `newConn` 中执行；新增测试逐个连接校验 |
| 5 | 是否存在已应用旧迁移的数据库 | ✅ **不存在**（无 `data/` 目录、无 `*.db`） | 可安全重写 `00001` |
| 6 | 是否允许删除重建 | ✅ 允许（确认无用户数据） | 重写 `00001_init.sql` |

**第 5、6 项是本轮的前置条件**：因为没有任何真实数据库，`00001` 可以按设计文档的最终形态重写，而不是追加修正迁移。这是 `docs/database-design.md` §4.2 明确允许的唯一情形。

---

## 二、数据库迁移说明

### 2.1 迁移文件

| 文件 | 版本 | 内容 |
|---|---|---|
| `00001_init.sql` | 1 | 14 张表 + 全部索引 + 外键 + CHECK 约束（**重写**） |
| `00002_settings_seed.sql` | 2 | 7 项运行级设置初值（**更新**，补 2 项） |

### 2.2 表清单（14 张）

| 表 | 用途 | 关键约束 |
|---|---|---|
| `projects` | 授权的本地仓库 | `ux_projects_root_key` 唯一 |
| `agents` | Worker 身份 | `ux_agents_token` 部分唯一（非空时） |
| `enrollment_tokens` | 一次性配对凭据 | `ux_enrollment_token_hash` 唯一 |
| `enrollment_usages` | 配对使用记录 | 外键 ← `enrollment_tokens` |
| `tasks` | 任务 | 8 值状态 CHECK；无 `claim_token` / `lease_expires_at` |
| `task_executions` | **执行轮次（核心）** | `ux_task_executions_one_active` 部分唯一 |
| `task_steps` | 步骤 | `UNIQUE(execution_id, step_index)` |
| `task_logs` | 日志 | `UNIQUE(execution_id, seq)` |
| `task_commands` | 命令审计 | `UNIQUE(execution_id, command_seq)` |
| `task_artifacts` | 产物 | `status` 三态 CHECK |
| `task_approvals` | 危险操作审批 | `UNIQUE(execution_id, external_request_id)` 部分唯一 |
| `service_tokens` | 远程 MCP 预留 | `ux_service_tokens_hash` 唯一 |
| `audit_events` | 不可变审计 | append-only，无外键 |
| `hub_settings` | 运行级设置 | 不含 `allowed_roots` |

### 2.3 重点保证项

| 要求 | 实现 | 验证 |
|---|---|---|
| 所有执行数据关联 `execution_id` | 5 张子表均有 `execution_id TEXT NOT NULL REFERENCES task_executions(id)` | `TestMigrateCreatesAllTables` + 逐表检查 |
| `tasks.current_execution_id` 关联当前轮次 | 字段存在，无外键（避免写入顺序耦合） | 领取时写入，释放/回收时清空 |
| active execution 部分唯一索引生效 | `CREATE UNIQUE INDEX ... ON task_executions (task_id) WHERE status='active'` | 5 个专项测试 |
| 所有外键约束正确启用 | DSN `_pragma=foreign_keys(1)`，每连接生效 | `TestForeignKeysAreEnforced` + `TestPragmasApplyToEveryPooledConnection` |
| 索引与文档一致 | 18 个关键索引逐个断言 | `TestMigrateCreatesExpectedIndexes` |
| 时间戳格式一致 | 全局 `2006-01-02T15:04:05.000Z07:00` | `internal/domain` 统一提供 |
| 状态枚举一致 | `tasks` 8 值；`tasks_executions` 2 值 | `TestExecutionStatusIsTwoValued` |

### 2.4 一个必须记录的细节

`task_executions.status` 只有 `('active','ended')` 两个值，而 `tasks.status` 有 8 个值。

`waiting_approval` 属于 **tasks** 状态；此时 execution 仍是 `active`（Worker 仍在持有租约、子进程仍在运行）。因此它同样受 `ux_task_executions_one_active` 约束。

这条已用 `TestWaitingApprovalStillOccupiesExecution` 专门验证——这是最容易误判的一条。

---

## 三、核心领域服务实现说明

### 3.1 包结构

```text
internal/domain/       时间格式、UUIDv7、领域错误（无依赖）
internal/task/         纯状态机（只依赖 domain）
internal/execution/    execution 存储 + 服务（依赖 database/domain/task）
internal/database/     连接池、PRAGMA、迁移
```

依赖方向单向，无循环。

### 3.2 已实现的 7 个核心操作

| 操作 | 方法 | 事务 | 说明 |
|---|---|---|---|
| CreateTask | `CreateTask` | ✅ | 校验项目 active、标题/描述长度、优先级、attempts、approval_mode |
| ClaimTask | `Claim` | ✅ | 按模型能力预过滤 → 条件 UPDATE（`RETURNING`）→ 建 execution → 写 claimed step → 更新 agent 指针 |
| RenewLease | `RenewLease` | ✅ | 三个条件同时成立才续租（active + hash 匹配 + 未过期） |
| ReleaseExecution | `ReleaseExecution` | ✅ | 支持 claimed/running/waiting_approval；取消优先 |
| CompleteExecution | `CompleteExecution` | ✅ | → review，**结束 execution 并清租约**；`finished_at` 不写 |
| FailExecution | `FailExecution` | ✅ | → failed，写 `error_code` / `error_message` |
| ReclaimExpiredExecution | `ReclaimExpiredExecution` | ✅ | 取消 > 超上限 > 回队列，严格优先级 |

### 3.3 额外实现的操作

| 方法 | 用途 |
|---|---|
| `MarkRunning` | claimed → running |
| `ReclaimAllExpired` | 批量回收，逐条独立事务 |
| `LockTaskForCancel` | 标记取消；区分「需 Worker 配合」与「直接取消」 |
| `ForceCancelExpired` | 超过宽限期强制取消，记 `cancel_not_acknowledged` |
| `CreateProject` / `CreateAgent` / `GetTaskStatus` | 测试与后续 API 的基础设施 |

### 3.4 事务纪律的落实

**要求**：事务内只允许使用 `tx`，不允许混用 `db`。

落实方式：

1. **方法签名强制**：写操作的方法签名要求 `tx *sql.Tx`，只读查询才用 `db`。
   ```go
   func (store *Store) Insert(ctx context.Context, tx *sql.Tx, record Record) error
   func (store *Store) FindActiveByTask(ctx context.Context, taskID string) (*Record, error)
   ```
2. **事务内不调用任何只读 Store 方法**：需要读时用 `tx.QueryRowContext` 内联，避免误用 `db`。
3. **事件发布在 `Commit` 之后**：`TestNoEventPublishedOnFailedTransition` 断言回滚时不发事件。

这条纪律有实测依据：`MaxOpenConns=1` 时事务内用 `db` 会 1.5 秒死锁（`context deadline exceeded`）；8 连接时只是推迟到并发 ≥ 8。

### 3.5 claim_token 的存储

**要求**：明文只返回一次，数据库只存哈希。

实现：

- `generateClaimToken()` 生成 `ct_` + 32 字节随机（base64url）。
- `hashClaimToken()` 计算 SHA-256 十六进制（64 字符）。
- `Claim` 返回结构体含明文 `ClaimToken`；`INSERT` 只写 `claim_token_hash`。
- 校验时由 caller 传 `HashClaimToken(明文)`，与库内哈希比对。

测试 `assertTokenStoredAsHash` 断言：
- 库内值 ≠ 明文
- 库内值 == SHA-256(明文)
- 长度恰为 64

---

## 四、开发中发现的三个真实缺陷

这三个都不是文档层面的推断，而是**写代码与跑测试时暴露出来的**。

### 4.1 缺陷一：`attempt_no` 用旧值计算导致唯一约束冲突

**现象**：压力测试（8 任务 × 6 Worker × 6 轮）稳定复现：

```text
claim error: task already has an active execution: task task-1 attempt 1
```

**根因**：`attemptNo := candidate.AttemptCount + 1` 用的是**事务外**读到的旧 `attempt_count`。

```text
T1: 读到 attempt_count=0 → attemptNo=1 → UPDATE 成功（count=1）→ 插入 execution(attempt_no=1)
T1: 释放任务回 pending
T2: 读到 attempt_count=0（旧值）→ attemptNo=1 → UPDATE 成功（count=2）
    → 插入 execution(attempt_no=1) → 撞 ux_task_executions_attempt
```

注意 T2 的 `attempt_count` 已正确变成 2，但代码用的是旧值算出的 1。

**修复**：用 `RETURNING attempt_count` 取回本次递增后的真实值。

**影响范围**：`docs/architecture.md` §5.1 的伪代码有同样缺陷，已同步修正并补充说明。

### 4.2 缺陷二：`SQLITE_BUSY` 死锁，`busy_timeout` 无效

**现象**：压力测试出现 `database is locked (5) (SQLITE_BUSY)`，即使 `busy_timeout=5000`。

**根因实测**（8 并发，每个事务先 SELECT 再 UPDATE）：

| 配置 | 成功 | BUSY |
|---|---|---|
| 默认 deferred，`busy_timeout=5000` | 2 | **6** |
| 默认 deferred，`busy_timeout=20000` | 3 | 5 |
| `_txlock=immediate` | **8** | **0** |

SQLite 默认事务是 deferred：先读只拿读锁，写时才尝试升级。两个事务都持读锁又都想升级时互相等待，SQLite 直接返回 `SQLITE_BUSY`，**不进入 `busy_timeout` 的等待循环**。

**为什么难发现**：如果事务恰好先写后读，deferred 也能跑通（实测 8/8 成功）。只有「先校验、后更新」这个顺序才暴露——而这正是本项目**全部**状态变更的模式。

**修复**：DSN 加 `_txlock=immediate`。事务一开始就取写锁。

**效果**：
- 死锁消除（`busy=0`）
- 读性能不受影响（8 并发读零失败）
- 额外收益：`SELECT` 读到的数据在提交前不会被改，校验更可靠

**回归保护**：`TestTransactionsUseImmediateLocking` 断言 8 并发「先读后写」的 BUSY 为 0。

**影响范围**：`docs/database-design.md` §1.3.1 新增完整说明。原文只提到「领取任务需要 BEGIN IMMEDIATE」，现已改为「所有写事务都需要」。

### 4.3 缺陷三：旧 `SweepStaleLeases` 引用已删除字段

**现象**：`internal/database/database.go` 里的 `SweepStaleLeases` 引用了 `tasks.claim_token` 与 `tasks.lease_expires_at`，这两个字段在新设计中已移到 `task_executions`。

**处理**：删除该函数。它的职责已由 `execution.ReclaimExpiredExecution` 承担，且新实现严格遵循「取消 > 超上限 > 回队列」的优先级。

---

## 五、API 尚未实现的部分

**全部 HTTP 业务端点仍未实现，继续返回 501。**

已实现但未暴露 HTTP 的领域能力：

| 领域方法 | 对应的计划端点 |
|---|---|
| `CreateTask` | `POST /api/v1/tasks` |
| `Claim` | `POST /api/v1/worker/tasks/claim` |
| `MarkRunning` / `CompleteExecution` / `FailExecution` | `POST /api/v1/worker/tasks/{id}/status` |
| `RenewLease` | `POST /api/v1/worker/heartbeat` |
| `ReleaseExecution` | `POST /api/v1/worker/tasks/{id}/release` |
| `ReclaimAllExpired` | 后台定时任务（无端点） |
| `LockTaskForCancel` | `POST /api/v1/tasks/{id}/cancel` |

尚未实现（连领域服务都没有）：

| 功能 | 阻塞原因 |
|---|---|
| 配对注册（enroll） | 需先实现 enrollment 服务与 Token 签发 |
| 项目 CRUD | 需先实现 path 归一化与白名单接入 |
| 日志/步骤/命令/产物上报 | 表已建，写入服务未写 |
| 审批状态机 | 表已建，决策/长轮询/reply-confirm 未写 |
| WebSocket + seq/epoch | 事件总线已有，未接序号与连接管理 |
| 审计写入点 | 表已建，各处未接 |
| 产物上传（tmp + rename + 状态机） | 表已建，落盘逻辑未写 |
| MCP | 第五阶段 |

---

## 六、测试执行结果

```text
$ go test ./... -count=1
ok   github.com/acmpjob/ai-agent-platform/internal/config      1.052s
ok   github.com/acmpjob/ai-agent-platform/internal/database    2.063s
ok   github.com/acmpjob/ai-agent-platform/internal/event       0.562s
ok   github.com/acmpjob/ai-agent-platform/internal/execution   2.588s
ok   github.com/acmpjob/ai-agent-platform/internal/security    0.729s
ok   github.com/acmpjob/ai-agent-platform/internal/task        0.584s
```

`gofmt -l .` 无输出，`go vet ./...` 通过。

### 6.1 测试覆盖清单

| 要求的测试项 | 对应测试 | 结果 |
|---|---|---|
| 正常创建任务 | `TestCreateTaskSucceeds` / `TestCreateTaskDefaults` | ✅ |
| 正常领取任务 | `TestClaimCreatesExecutionAndReturnsTokenOnce` | ✅ |
| 并发领取同一任务 | `TestConcurrentClaimOnlyOneWins`（20 goroutine） | ✅ |
| active execution 唯一约束 | `TestOneActiveExecutionPerTask` | ✅ |
| waiting_approval 期间禁止第二个 active | `TestWaitingApprovalStillOccupiesExecution` | ✅ |
| 结束旧 execution 后允许新建 | `TestOneActiveExecutionPerTask` / `TestNewExecutionAfterPreviousEnded` | ✅ |
| 租约过期回收 | `TestReclaimExpiredGoesBackToPending` 等 5 个 | ✅ |
| 旧 execution 迟到请求 | `TestLateReportFromOldExecutionIsRejected` | ✅ |
| 重复请求幂等 | `TestReclaimIsIdempotent` | ✅ |
| 事务失败回滚 | `TestInvalidTransitionRollsBack` / `TestNoEventPublishedOnFailedTransition` | ✅ |
| SQLite 连接池并发读写 | `TestConnectionPoolAllowsMoreThanOneConnection` / `TestConcurrentReadsRemainFast` | ✅ |
| `go test -race` | **无法运行**（见下） | ⚠️ |

### 6.2 `go test -race` 结果

**无法执行**：

```text
$ go test -race ./internal/execution/...
go: -race requires cgo; enable cgo by setting CGO_ENABLED=1
```

原因：`-race` 需要 CGO；本项目刻意选择纯 Go SQLite（`modernc.org/sqlite`，免 CGO，ADR-0003）。本机也没有 gcc / clang / cl。

**替代验证**（全部已执行）：

| 手段 | 轮次 | 结果 |
|---|---|---|
| 并发领取测试（20 goroutine）单独连跑 | 20 | 20/20 通过 |
| `database` + `execution` 全量连跑 | 15 | 15/15 通过 |
| 压力：8 任务 × 6 Worker × 6 轮 | 1 | 不变式成立，0 冲突 |
| 并发回收（5 Worker × 5 轮次） | 1 | 每轮恰好回收 1 次 |

**这不是等价替代**：`-race` 能发现数据竞争（内存级），而上述手段只能验证逻辑一致性。已记入未解决问题。

---

## 七、未解决问题

| # | 问题 | 影响 | 建议 |
|---|---|---|---|
| 1 | `-race` 无法运行（无 CGO） | 数据竞争未静态验证 | 在有 CGO 的环境补跑；或接受「逻辑一致性验证」作为当前标准 |
| 2 | `task_commands.approval_id` 无外键 | 强外键会造成写入顺序耦合 | 应用层保证；已在设计文档说明 |
| 3 | 事件总线尚无 `seq` / `epoch` | WebSocket 一致性方案未落地 | 第二阶段后续实现 |
| 4 | 租约清理未接定时器 | `ReclaimAllExpired` 只能手动调用 | 接入 Hub 启动时的 goroutine |
| 5 | `CreateProject` 未做路径归一化 | `root_path_key` 由调用方负责 | 项目包实现时补齐 |
| 6 | 未做 `model_unavailable` 后台巡检 | 长期无人能跑的任务会一直 pending | 第二阶段后续实现 |

**没有阻塞性问题。** 第 1 项是验证工具的环境限制，不是代码缺陷。

---

## 八、第二阶段剩余任务

按依赖顺序：

| # | 任务 | 依赖 |
|---|---|---|
| 1 | 项目 CRUD 服务 + 路径归一化 | 无 |
| 2 | Agent 配对服务（enroll / Token 签发 / 轮换） | 无 |
| 3 | 日志 / 步骤 / 命令上报服务 | execution（已完成） |
| 4 | 产物上传服务（tmp + fsync + rename + 状态机） | execution（已完成） |
| 5 | 审批状态机服务（决策 / 长轮询 / reply-confirm） | execution（已完成） |
| 6 | 事件总线加 seq / epoch + WebSocket | 无 |
| 7 | HTTP API 层（把已有领域方法暴露出去） | 1–6 |
| 8 | 租约清理定时器 + 取消宽限期检查 | execution（已完成） |
| 9 | 审计写入点接入 | 1–7 |
| 10 | Dashboard 汇总查询 | tasks + executions |

---

## 九、结论

**本阶段目标达成**：数据库迁移与 Execution 核心已完成并通过测试。

三个真实缺陷（attempt_no 并发、SQLITE_BUSY 死锁、旧字段残留）都是在实现与压力测试中发现的，已修复并补充到设计文档。其中「所有写事务都必须 `BEGIN IMMEDIATE`」这条修正推翻了我上一轮的结论（当时认为只有领取需要），已明确记录原因与实测数据。

**建议下一步**：按上表第 1–2 项推进（项目 CRUD 与配对），再逐步接上报与审批服务，最后统一暴露 HTTP。
