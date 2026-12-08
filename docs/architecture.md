# 系统架构

> **第二轮修订（2026-12-08）核心变化**
> 1. 状态机与执行轮次（execution）关系明确化：`review` 时 execution 已结束。
> 2. 领取流程重写为完整事务伪代码，并解决 `model_unavailable` 的逻辑矛盾。
> 3. WebSocket 一致性给出可实现的伪代码与并发证明。
> 4. 增量查询改为复合游标，承认最终一致性。

## 1. 进程与边界

```text
┌──────────────────────────────────────────────────────────────────┐
│  ChatGPT 网页端（外部，浏览器）                                     │
│  · 第一阶段：人工复制任务说明                                       │
│  · 第五阶段：通过 MCP 调用 Hub                                     │
└─────────────────────────┬────────────────────────────────────────┘
                          │ 人工 / MCP
┌─────────────────────────▼────────────────────────────────────────┐
│  Go Hub  (services/hub)                      127.0.0.1:8765      │
│                                                                  │
│  httpapi ── task ── execution ── project ── agent ── approval     │
│     │                    │         │        │          │         │
│     └────────────────────┴────┬────┴────────┴──────────┘         │
│                               │                                  │
│                     database (SQLite, WAL)                       │
│                               │                                  │
│                    event (内存总线, seq/epoch) ──► WebSocket      │
└──────────┬───────────────────────────────────┬───────────────────┘
           │ HTTP (轮询领取 / 心跳续租 / 上报)     │ WS (只读推送)
┌──────────▼───────────────────┐   ┌───────────▼───────────────────┐
│ Windows Worker (独立进程)      │   │ Vue 控制台 (apps/web)          │
│  · 配对 → Token               │   │  · 只调 Hub HTTP/WS            │
│  · 路径与 Git 工作区验证        │   │  · 不直连数据库、不碰项目文件     │
│  · opencode run / serve       │   └───────────────────────────────┘
│  · 进程树终止 / 取消响应        │
│  · git diff / status / 测试   │
└──────────┬───────────────────┘
           │ 子进程
┌──────────▼───────────────────┐
│ OpenCode CLI                  │
│  → CommandCode / OpenKodo     │
│  → 被授权的本地项目目录         │
└──────────────────────────────┘
```

**Hub 不执行任何命令**（唯一例外：`opencode --version` 探测，固定参数、只读、缓存 60 秒）。

## 2. Hub 内部分层

```text
services/hub/cmd/hub/main.go     只做装配
        │
internal/httpapi                 路由 + handler + 校验 + 错误映射（薄）
        │
internal/{task,execution,project,agent,approval,artifact}
                                 领域逻辑 + 状态机 + repository
        │
internal/{database,config,security,event,audit}
                                 基础设施
```

`execution` 独立成包：它是本轮修订的核心概念，被 `task` / `approval` / `artifact` 共同依赖，塞进 `task` 会造成循环引用风险。

| 包 | 职责 | 明确不做 |
|---|---|---|
| `httpapi` | 路由、解析、错误映射 | 不写 SQL、不写状态机 |
| `task` | 任务 CRUD、状态机、验收、取消 | 不管租约与执行细节 |
| `execution` | 创建轮次、租约续期、结束轮次、租约清理、claim_token 校验 | 不判断业务成败 |
| `project` | 项目 CRUD、路径格式校验、Git 缓存 | 不执行 git |
| `agent` | 配对、Token、心跳、在线判定 | 不派发任务 |
| `approval` | 审批状态机、幂等、过期、送达确认 | 不判断 OpenCode 内部行为 |
| `artifact` | 写入、大小限制、落盘、读取 | 不生成 diff |
| `security` | 路径校验、Token 哈希、Host/Origin、脱敏 | 不做进程隔离 |
| `event` | 带 seq/epoch 的发布订阅 | 不持久化 |
| `audit` | append-only 写入 | 不提供删除 |
| `config` | 配置加载 | 不写配置 |
| `database` | 连接池、PRAGMA、迁移 | 不放业务逻辑 |

## 3. 数据流：创建到验收

```text
1. 控制台 POST /api/v1/tasks
2. task.Create → INSERT tasks(status=pending, attempt_count=0)
     event.Publish(task.created)
3. Worker POST /worker/tasks/claim
4. execution.Claim ← 单事务，见 5.1
     选候选（模型能力过滤）→ UPDATE 任务 → INSERT execution
     → 生成 claim_token（明文返回，哈希入库）→ attempt_count+1
     → 写 claimed step → 更新 agent 当前指针
     COMMIT 后 publish(task.claimed / task.execution.started)
5. Worker: 路径与 Git 验证（Worker 为权威）→ POST /status {running}
6. Worker 启动 opencode（两种模式见 agent-design.md 9.2）
7. 边读边上报：/logs /steps /commands，全部带 execution_id
   心跳每 10s 带 execution_id + claim_token 续租
8. 结束：采集 diff / changed_files / test_result → POST /artifacts
   POST /status {review}
     → execution 结束（status=ended, outcome=review）
     → 任务 status=review，租约清除
9. 人工 POST /tasks/{id}/review/approve → completed
   或 POST /tasks/{id}/review/reject → pending（下一轮新 execution）
```

## 4. 任务状态机与执行轮次

### 4.1 两个概念的分工

| | 任务（tasks.status） | 执行轮次（task_executions.status） |
|---|---|---|
| 生命周期 | 从创建到终态，跨越多次执行 | 一次领取到结束 |
| 取值 | pending / claimed / running / waiting_approval / review / completed / failed / cancelled | active / ended |
| 谁改 | 状态机 | execution 包（领取、结束、回收） |
| 关系 | 一个任务有 0..n 个轮次，同一时刻最多 1 个 `active` | 每个轮次必须属于一个任务 |

**为什么不在 execution 上复制任务状态**：两份状态必然不同步。execution 只回答「这一轮还开着吗」，其余全在 tasks 上。两者的同步由状态机在同一个事务里保证。

### 4.2 状态图

```text
                   ┌────────── cancel ──────────┐
                   │                            ▼
pending ─claim─► claimed ─start─► running ─► review ─approve─► completed
   ▲                │                │          │
   │                │                │          └─reject─► pending（新 execution）
   │                │                │
   │                │                └─fail─► failed
   │                └─fail──────────────────► failed
   │
   └──── lease 回收 / release ──── (claimed/running/waiting_approval → pending)

running ─needs approval─► waiting_approval ─approved─► running
                                           └rejected/expired─► failed

 任意非终态 ─cancel─► cancelled
 终态：completed / failed / cancelled（不可再转，只能 retry 复制新任务）
```

### 4.3 转换表（唯一权威）

| from | to | 触发者 | 条件与副作用 |
|---|---|---|---|
| `pending` | `claimed` | Worker 领取 | 新建 execution（active）；生成 claim_token；`attempt_count+1`；租约写入；写 claimed step |
| `claimed` | `running` | Worker | 同一 execution + claim_token；写 `execution.started_at` |
| `claimed` | `pending` | release | 结束 execution（`outcome='abandoned'`） |
| `claimed` | `pending` | 系统（lease） | 结束 execution（`outcome='abandoned'`），`attempt_count < max` |
| `claimed` | `failed` | 系统（lease） | 结束 execution，`attempt_count >= max`，`error_code=max_attempts_exceeded` |
| `running` | `review` | Worker | **结束 execution**（`outcome='review'`）；**清除租约**；`tasks.finished_at` 不写 |
| `running` | `failed` | Worker/系统 | 结束 execution（`outcome='failed'`）；写 `finished_at` |
| `running` | `waiting_approval` | Worker | execution 仍 active，租约继续 |
| `running` | `pending` | release | 结束 execution（`outcome='abandoned'`） |
| `running` | `pending` | 系统（lease） | 结束 execution（`outcome='abandoned'`） |
| `waiting_approval` | `running` | Hub | 审批 approved；execution 仍 active |
| `waiting_approval` | `failed` | Hub | 审批 rejected / expired；结束 execution |
| `waiting_approval` | `pending` | **release** | 结束 execution（`outcome='abandoned'`）——**必须支持** |
| `waiting_approval` | `pending` | 系统（lease） | 结束 execution |
| `review` | `completed` | 人工 | 写 `finished_at`（execution 早已结束） |
| `review` | `pending` | 人工 | `attempt_count < max`；下一轮新建 execution |
| `review` | `failed` | 人工 | `attempt_count >= max` |
| 非终态 | `cancelled` | 人工/系统 | **结束当前 execution**（`outcome='cancelled'`）；取消 pending 审批 |

### 4.4 不变式与它们的强制方式

| # | 不变式 | 由谁强制 |
|---|---|---|
| 1 | 同一任务同一时刻**最多一个 `active` execution** | **数据库**：`ux_task_executions_one_active` 部分唯一索引 + `ux_task_executions_attempt` |
| 2 | 任务处于 `claimed`/`running`/`waiting_approval` ⟺ 存在一个 `active` execution | 状态机（同一事务内转换） |
| 3 | 任务处于 `review`/`completed`/`failed`/`cancelled`/`pending` ⟹ **没有** `active` execution | 状态机（同一事务内转换） |
| 4 | `attempt_count` == 该任务的 execution 总数 | 领取事务（同时 `+1` 并 `INSERT`） |
| 5 | 任何进入终态或回 `pending` 的路径，都必须先结束 execution | `EndExecution` 被所有路径调用（见 §5.3） |

**不变式 1 从「文字约定」升级为「数据库保证」的原因**：

上一版只把这条写在文档里。但结束 execution 的动作分散在 5 条路径上（release、lease 回收、cancel、review、审批拒绝），任何一条漏掉都会静默产生两个 `active` 轮次——然后两个 Worker 同时改同一份代码。

部分唯一索引让这类 bug 在**写入时**立即失败：

```sql
CREATE UNIQUE INDEX ux_task_executions_one_active
  ON task_executions (task_id) WHERE status = 'active';
```

#### 谓词为什么是 `status = 'active'`（枚举值核实）

`task_executions.status` 的 CHECK 约束只有**两个**取值：

```sql
status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','ended'))
```

这一点必须与 `tasks.status` 区分开——后者才有 8 个取值：

| 表 | 状态取值 | 含义 |
|---|---|---|
| `task_executions.status` | `active` / `ended` | 这一轮是否还开着 |
| `tasks.status` | `pending` / `claimed` / `running` / `waiting_approval` / `review` / `completed` / `failed` / `cancelled` | 任务整体处于哪个阶段 |

**关键点：`waiting_approval` 是 `tasks.status`，不是 `task_executions.status`。**

所以「哪些任务状态占用执行权」与「索引谓词」是两个层次的问题：

| `tasks.status` | 是否存在 `active` execution | 占用执行权 |
|---|---|---|
| `pending` | 否 | — |
| `claimed` | **是** | ✅ |
| `running` | **是** | ✅ |
| `waiting_approval` | **是**（execution 仍 active，只是任务在等审批） | ✅ |
| `review` | 否（已结束） | — |
| `completed` / `failed` / `cancelled` | 否 | — |

因为 `claimed` / `running` / `waiting_approval` 三者**共用同一个 `active` execution**（不会为一个任务同时存在两个 execution 分别表示 running 和 waiting_approval），所以谓词只需要 `status='active'` 就覆盖了全部三种情况。

**如果将来拆分 execution 状态**（例如引入 `active` / `waiting` / `ended` 三值），索引谓词必须改为：

```sql
WHERE status IN ('active','waiting')
```

否则 `waiting` 状态下会允许插入第二个 execution，产生并发执行。这条约束已写入 `database-design.md` §2.6 的注释。

实测确认（2026-12-08）：

| 操作 | 结果 |
|---|---|
| 插入第二个 `active` | ❌ `UNIQUE constraint failed: task_executions.task_id` |
| 把旧轮次置 `ended` 后再插入 | ✅ 成功 |
| 同一任务多个 `ended` 轮次共存 | ✅ 允许（历史保留，不受约束） |
| 不同任务各自 `active` | ✅ 允许 |
| `waiting_approval` 期间（execution 仍 active）插入第二个 execution | ❌ 被拒（符合预期） |

**不变式 2 是最容易被破坏的一条**：`review` 状态若忘了结束 execution，租约清理会把一个正在等人验收的任务重新派发出去。所以「结束 execution」是状态机转换的一部分，写在同一个事务里，不是单独的后续动作。

### 4.5 冲突处理：违反唯一约束时怎么办

`ux_task_executions_one_active` 被触发说明**代码有 bug**（某条路径漏了 `EndExecution`）。此时不能静默吞掉，也不能盲目重试。

| 场景 | 处理 |
|---|---|
| 领取事务插入 execution 时报 `UNIQUE constraint failed` | 回滚整个领取。记 `ERROR` 日志 + 审计 `execution.duplicate_active`。**不重试**（重试也会失败），把任务留在原状态等人工排查 |
| 上述情况同时导致任务停留在 `claimed` 但无 active execution | sweep 在下个周期会因为「任务状态与 execution 不一致」把它重置为 `pending` 并 `attempt_count+1` |
| 迁移或手工数据修复时撞约束 | 说明库里有历史脏数据，必须人工核对，不写自动修复脚本 |

**为什么不自动「关掉旧的那个」**：旧 active 可能真的有一个 Worker 在执行。自动关掉它会让那个 Worker 的后续上报静默失败，而它仍在改代码——这正是最危险的情况。宁可让领取失败（有明确错误），也不要制造一个「看不见的并发执行」。

### 4.6 cancel 的优先级

`cancel_requested=1` 在任何路径下都优先：

| 路径 | 若无 cancel | 若有 cancel |
|---|---|---|
| lease 回收（未超上限） | → pending | → **cancelled** |
| lease 回收（超上限） | → failed | → **cancelled** |
| release | → pending | → **cancelled** |
| 审批 rejected | → failed | → **cancelled** |
| 取消宽限期超时 | — | → **cancelled**（强制） |

这个优先级写在状态机里，不写在调用方。否则每个调用点都要记得判断一次，迟早漏掉一个。

### 4.6 reject 与 retry 的语义差异

| | reject | retry |
|---|---|---|
| 输入 | `review` 状态的任务 | 终态任务 |
| 结果 | 同一任务回 `pending` | **复制**为新任务（新 `id`） |
| `attempt_count` | 保留 | 从 0 开始 |
| 历史 execution | 保留在同一任务下 | 原任务保留全部，新任务是空白 |
| 用途 | 「重做一遍」 | 「这个任务不要了，重开一份」 |

实现成复制而非重置，因为重置会销毁 origin 任务的执行历史，而「失败几次、每次怎么失败」正是复盘需要的东西。

## 5. 事务与并发

### 5.1 任务领取（完整伪代码）

这是全系统最复杂的事务，必须精确。

```go
// Claim 领取一个任务。返回 nil 表示当前无可领取任务（不是错误）。
func (service *Service) Claim(ctx context.Context, agentID string) (*Claim, error) {
    // 事务外先取 Agent 能力：读操作没必要占用写锁。
    agentInfo, err := service.agents.Get(ctx, agentID)
    if err != nil {
        return nil, fmt.Errorf("load agent %s: %w", agentID, err)
    }
    if !agentInfo.TokenValid() {
        return nil, ErrTokenRevoked
    }
    supportedModels := agentInfo.CapabilityModels()   // 可能是空集：表示"未上报"

    // 在一些候选里挑一个能跑的模型，而不是先领再回滚。
    candidate, err := service.tasks.FindClaimCandidate(ctx, supportedModels)
    if err != nil {
        return nil, fmt.Errorf("find claim candidate: %w", err)
    }
    if candidate == nil {
        return nil, nil
    }

    // --- 事务开始 ---
    tx, err := service.db.BeginTx(ctx, nil)   // SQLite: 第一条写语句即升级为写锁
    if err != nil {
        return nil, fmt.Errorf("begin claim tx: %w", err)
    }
    defer tx.Rollback()   // 已 Commit 后为 no-op

    now := time.Now().UTC()
    leaseUntil := now.Add(time.Duration(service.cfg.LeaseSeconds) * time.Second)
    executionID := uuid.NewV7String()
    claimToken, err := security.GenerateToken(security.ClaimTokenPrefix)
    if err != nil {
        return nil, fmt.Errorf("generate claim token: %w", err)
    }

    // 1) 原子占位：只有仍处于 pending 且未被取消的才能领。
    //    WHERE 里带 status + cancel_requested，避免"子查询与更新之间状态漂移"。
    //    用 RETURNING 取回本次递增后的 attempt_count（见下方说明）。
    var incrementedAttempt int
    var assignedStatus string
    err = tx.QueryRowContext(ctx, `
        UPDATE tasks
           SET status = 'claimed',
               agent_id = ?,
               current_execution_id = ?,
               attempt_count = attempt_count + 1,
               claimed_at = ?,
               updated_at = ?
         WHERE id = ?
           AND status = 'pending'
           AND cancel_requested = 0
        RETURNING attempt_count, status`,
        agentID, executionID, text(now), text(now), candidate.ID)

    var incrementedAttempt int
    var assignedStatus string
    if err := row.Scan(&incrementedAttempt, &assignedStatus); err != nil {
        if errors.Is(err, sql.ErrNoRows) {
            // 竞争失败（别的 Worker 抢先）或任务刚被取消。
            // 不回滚出错误，交给循环重试下一轮。
            return nil, nil
        }
        return nil, fmt.Errorf("claim task %s: %w", candidate.ID, err)
    }

    // 关键：用 RETURNING 拿到的「本次递增后」的真实值，
    // 不能用事务外 findClaimCandidate 读到的旧 attempt_count。
    attemptNo := incrementedAttempt

    // 2) 创建执行轮次。claim_token 只存哈希。
    _, err = tx.ExecContext(ctx, `
        INSERT INTO task_executions
            (id, task_id, attempt_no, agent_id, status, outcome,
             claim_token_hash, model, lease_expires_at, created_at, updated_at)
        VALUES (?, ?, ?, ?, 'active', '', ?, ?, ?, ?, ?)`,
        executionID, candidate.ID, attemptNo, agentID,
        security.HashToken(claimToken), candidate.Model,
        text(leaseUntil), text(now), text(now))
    if err != nil {
        return nil, fmt.Errorf("insert execution for task %s: %w", candidate.ID, err)
    }

    // 3) 第 0 步固定为 claimed，由 Hub 写，Worker 从 1 开始。
    _, err = tx.ExecContext(ctx, `
        INSERT INTO task_steps
            (id, task_id, execution_id, step_index, step_name, status, started_at)
        VALUES (?, ?, ?, 0, 'claimed', 'completed', ?)`,
        uuid.NewV7String(), candidate.ID, executionID, text(now))
    if err != nil {
        return nil, fmt.Errorf("insert claimed step: %w", err)
    }

    // 4) 更新 Agent 展示用指针（无外键，孤儿可容忍）。
    if _, err = tx.ExecContext(ctx, `
        UPDATE agents
           SET status = 'busy', current_task_id = ?, current_execution_id = ?,
               last_seen = ?, updated_at = ?
         WHERE id = ?`,
        candidate.ID, executionID, text(now), text(now), agentID); err != nil {
        return nil, fmt.Errorf("update agent pointer: %w", err)
    }

    if err = tx.Commit(); err != nil {
        return nil, fmt.Errorf("commit claim: %w", err)
    }
    // --- 事务结束 ---

    // 事件必须在 Commit 之后发布：回滚时订阅者不能已经收到不存在的事件。
    service.events.Publish(event.TypeTaskClaimed, ...)
    service.events.Publish(event.TypeExecutionStarted, ...)

    return &Claim{
        TaskID: candidate.ID, ExecutionID: executionID,
        ClaimToken: claimToken, AttemptNo: attemptNo, LeaseExpiresAt: leaseUntil,
    }, nil
}
```

#### 为什么这样能保证不重复领取

- `UPDATE ... WHERE id=? AND status='pending'` 是条件更新：影响 0 行即表示没抢到，不需要 `SELECT` 再判断。
- SQLite 写事务串行，两个并发 Claim 中后一个的 `UPDATE` 会看到 `status='claimed'`，`RETURNING` 无行。
- **不需要**在 Go 里加锁。正确性来自条件更新本身（连接池大小与正确性无关，只影响吞吐）。
- 数据库层还有第二道保险：`ux_task_executions_one_active` 部分唯一索引。若代码某处漏了「先结束旧轮次」，插入新 active 会立刻 `UNIQUE constraint failed`，而不是静默产生两个 active。

#### 为什么必须用 `RETURNING` 取 `attempt_count`（第二阶段实测修正）

上一版伪代码用 `attemptNo := candidate.AttemptCount + 1`——`candidate` 来自**事务外**的查询。这是并发 bug：

```text
T1: findClaimCandidate 读到 attempt_count=0  → 算出 attemptNo=1
T2: findClaimCandidate 读到 attempt_count=0  → 算出 attemptNo=1
T1: UPDATE 成功（attempt_count 变成 1），插入 execution attempt_no=1
T1: 释放任务，回 pending
T2: UPDATE 成功（attempt_count 变成 2），试图插入 execution attempt_no=1
    → 撞上 ux_task_executions_attempt 唯一索引，报
      "task already has an active execution: task-1 attempt 1"
```

注意第 T2 步 `attempt_count` 已经正确变成 2，但代码用的是**旧值算出的 1**——两者不一致。

压力测试（8 任务 × 6 Worker × 6 轮，含反复领取/释放）在加上 `RETURNING` 之前稳定复现此错误（每次 1–3 次冲突）。

修复：用 `RETURNING attempt_count` 取回**本次递增后**的真实值。

```sql
UPDATE tasks
   SET status = 'claimed', attempt_count = attempt_count + 1, ...
 WHERE id = ? AND status = 'pending' AND cancel_requested = 0
RETURNING attempt_count, status
```

这样 `attemptNo` 与数据库里的 `attempt_count` 永远一致，`ux_task_executions_attempt` 不会因并发读取旧值而被误撞。

代价：不能再用 `RowsAffected` 判断「是否抢到」，改为判断 `Scan` 是否返回 `sql.ErrNoRows`（语义等价）。

#### 事务内必须只用 `tx`，不能混用 `db`

上一版伪代码里有「事务内校验模型能力」这类跨 repository 调用。这类调用**必须**把 `tx` 传下去。

若在事务内用 `db` 再次取连接，会申请第二个连接。连接池有限（`MaxOpenConns=8`），并发事务数接近池大小时会**死锁**到 `context` 超时。

实测（2026-12-08）：`MaxOpenConns=1` 时该场景 1.5 秒后 `context deadline exceeded`；`MaxOpenConns=8` 时正常 16ms 返回（但并发上来后同样会死锁）。

因此 repository 方法签名必须显式区分：

```go
// 正确：事务内的一切读写都走 tx
func (repo *ExecutionRepository) Insert(ctx context.Context, tx *sql.Tx, record ExecutionRecord) error

// 正确：只读查询可以用 db
func (repo *ExecutionRepository) FindActive(ctx context.Context, taskID string) (*ExecutionRecord, error)
```

code review 检查点：`BeginTx` 与 `Commit` 之间出现 `db.` 调用，一律视为 bug。

#### 为什么"先过滤模型能力"而不是"先领再回滚"

第一版设计是「领到任务后校验模型，不支持就回滚并置 failed」。这有两个问题：

1. **回滚后又改同一行**：如果回滚事务再开新事务把任务置 failed，中间存在一个窗口，任务已回到 pending 且可能被别的 Worker 领走，此时再置 failed 会覆盖别人的领取。
2. **不消耗尝试次数与消耗判断混在一起**：回滚意味着 `attempt_count` 的自增也回滚了，但任务已经被标记 failed，逻辑上矛盾。

改为**在候选查询里过滤**：

```sql
-- FindClaimCandidate：只挑"我确实能跑"的任务
SELECT id, model, attempt_count, max_attempts
  FROM tasks
 WHERE status = 'pending'
   AND cancel_requested = 0
   AND (:models_unrestricted = 1 OR model = '' OR model IN (:supported_models))
 ORDER BY priority DESC, created_at ASC, id ASC
 LIMIT 1;
```

`models_unrestricted` 用于「Agent 未上报能力」的情况。

**模型不可用时的处理**（不在领取事务内）：

```go
// MarkModelUnavailable 由后台巡检调用，不在 Claim 事务里。
// 条件：pending + 有指定 model + 没有任何在线 Agent 支持该 model 且已持续 N 分钟。
UPDATE tasks
   SET status = 'failed',
       error_code = 'model_unavailable',
       error_message = '...',
       finished_at = ?,
       updated_at = ?
 WHERE id = ? AND status = 'pending' AND attempt_count = 0;
```

三个要点：

- **独立事务**，不与领取事务混在一起，不存在「回滚后再改同一行」。
- **不消耗尝试次数**：`attempt_count` 保持 0（该任务从未被真正执行过）。这条 `WHERE attempt_count = 0` 也保证只处理从未领过的任务。
- **不是领取路径的同步失败**，而是「等了一会儿也没人能干」的异步判定。这样不会因为「此刻没有支持该模型的 Worker 在线」就把任务判死。

### 5.2 租约续期

```sql
UPDATE task_executions
   SET lease_expires_at = ?, heartbeat_at = ?, updated_at = ?
 WHERE id = ?
   AND status = 'active'
   AND claim_token_hash = ?
   AND lease_expires_at > ?          -- 已过期的不能被"复活"
```

影响 0 行 → 该 Worker 已失去租约（可能被回收、可能 token 变了）→ 返回 `abandon_task_ids`。

**为什么续期也要校验 `lease_expires_at > now`**：如果允许「过期后依然能续」，那么一个卡了很久的 Worker 醒过来就能把一个可能已被重新派发的任务抢回去。过期就是过期，只能重领。

### 5.3 结束 execution（所有路径共用）

```go
// EndExecution 结束一个轮次。所有进入终态或回 pending 的路径都必须调用它。
func (service *Service) EndExecution(
    ctx context.Context, tx *sql.Tx,
    executionID string, outcome Outcome, reason string, now time.Time,
) error {
    result, err := tx.ExecContext(ctx, `
        UPDATE task_executions
           SET status = 'ended', outcome = ?, ended_at = ?,
               end_reason = ?, updated_at = ?
         WHERE id = ? AND status = 'active'`,
        string(outcome), text(now), reason, text(now), executionID)
    if err != nil {
        return fmt.Errorf("end execution %s: %w", executionID, err)
    }
    affected, _ := result.RowsAffected()
    if affected == 0 {
        return ErrExecutionAlreadyEnded   // 幂等：已结束不算错误，但要告知调用方
    }
    return nil
}
```

配套的「结束未完结的审批」也在同一事务里：

```sql
UPDATE task_approvals
   SET status = 'cancelled', decided_at = ?, decision_note = 'execution ended'
 WHERE execution_id = ? AND status = 'pending';
```

否则会出现「execution 已结束，但审批还挂着等人点」的僵尸状态。

### 5.3.1 审批 × 释放/回收/取消的竞态（本轮新增）

这是全系统**最危险的竞态**：人工批准的操作可能落到一个已经失效的执行轮次上，而旧 Worker 可能仍在跑那条命令。

#### 竞争的五方

| 参与方 | 动作 |
|---|---|
| A. 人工 | `POST /tasks/{id}/approvals/{aid}/decide` {decision: approved} |
| B. Worker 心跳 | 租约续期成功 / 失败 |
| C. release | Worker 优雅退出：`POST /tasks/{id}/release` |
| D. lease 回收 | sweep：租约过期，结束 execution |
| E. cancel | 人工取消：`cancel_requested=1` |
| F. 新 Worker | 领取同一任务 → 新建 execution |

#### 必须成立的性质

| # | 性质 |
|---|---|
| P1 | 审批严格绑定 `execution_id`，决策只影响该轮次 |
| P2 | 旧 execution 的任何状态都不能影响新 execution |
| P3 | 租约失效后旧 Worker 必须终止进程树 |
| P4 | 「已批准」≠「已执行」。未送达 OpenCode 的批准不能当作成功 |
| P5 | 审批的送达与确认具备幂等语义 |
| P6 | 取消/release/回收/决策并发时，结果**唯一且可判定** |

#### 实现方式：用 `execution_id` + 状态条件更新做线性化点

审批的每个状态变更都是**带条件的单条 UPDATE**，条件是「该 execution 仍 active 且审批仍 pending」。谁先成功，谁的结果生效；后来的看到 0 行，按失败处理。

```sql
-- 决策：只有当审批仍 pending 且其所属 execution 仍 active 时才生效
UPDATE task_approvals
   SET status = :decision,            -- 'approved' | 'rejected'
       decided_by = 'user:local',
       decided_at = :now,
       decision_note = :note,
       updated_at = :now
 WHERE id = :approval_id
   AND status = 'pending'
   AND EXISTS (
         SELECT 1 FROM task_executions e
          WHERE e.id = task_approvals.execution_id
            AND e.status = 'active'
       );
```

- `RowsAffected = 1` → 决策生效。
- `RowsAffected = 0` → 原因可能是「已被决策」「审批已 expired/cancelled」「execution 已 ended」。**统一返回 409 `invalid_transition` + 带 `details.reason`**（`already_decided` / `execution_ended` / `approval_expired`）。

**为什么把 `execution.status='active'` 写进条件**：这是 P1/P2 的实现。若只校验 `approval.status='pending'`，会出现「execution 已被回收，但审批仍 pending（因为清理任务还没跑），用户点了批准，批准被记录成 approved」——而这个 approved 永远不会被任何 Worker 取走（旧 Worker 已失租，新 Worker 拿不到旧 execution 的审批）。

#### 各条路径的统一处理表

| 触发 | 事务内动作 | 结果 |
|---|---|---|
| **D. lease 回收** | 结束 execution（条件 `status='active' AND lease_expires_at<=now`）→ 该 execution 的 `pending` 审批置 `cancelled` → 任务按取消/超限/重排定 | 审批变 `cancelled`，之后任何决策都得 409 |
| **C. release** | 同上：结束 execution → `pending` 审批置 `cancelled` → 任务回 `pending` 或 `cancelled` | 同上 |
| **E. cancel（执行中）** | `cancel_requested=1` + 该 execution 的 `pending` 审批置 `cancelled` → 通知 Worker | 审批立即失效，Worker 杀进程 |
| **E. cancel（宽限期超时）** | Hub 强制结束 execution + 审批置 `cancelled` + `error_code=cancel_not_acknowledged` | 同上，且标记「未确认终止」 |
| **A. 决策** | 条件 UPDATE（见上）；成功则留在 `approved`/`rejected` 等 Worker 取 | 只有 execution 仍 active 时才能成功 |
| **B. 心跳续期** | 校验 execution 仍 active + claim_token 匹配；失败返回 `abandon_task_ids` | Worker 收到后杀进程、丢弃结果 |

**关键点：所有「结束 execution」的路径都在同一个事务里把该轮 `pending` 审批一并置 `cancelled`**。这样不存在「execution 已结束但审批还 pending」的中间态，也就不需要靠清理任务兜底。

#### 送达与确认的幂等（P4/P5）

审批有三个时间戳，代表三个不同事实：

| 字段 | 含义 | 谁写 |
|---|---|---|
| `decided_at` | 人点了按钮，决定已记录 | Hub（决策事务） |
| `delivered_at` | Worker 取走了这个决定（长轮询返回） | Hub（首次返回时） |
| `reply_confirmed_at` + `reply_status` | Worker 确认已调用 OpenCode 的 permission reply 接口 | Worker 上报 |

```sql
-- Worker 上报回复确认：必须幂等，重复上报不改变首次记录
UPDATE task_approvals
   SET reply_confirmed_at = COALESCE(reply_confirmed_at, :now),
       reply_status = CASE WHEN reply_status = '' THEN :status ELSE reply_status END,
       updated_at = :now
 WHERE id = :approval_id
   AND execution_id = :execution_id     -- 防串轮次
   AND status IN ('approved','rejected');
```

- `COALESCE` / `CASE` 保证**首次写入胜出**，重复上报不会改写时间戳。
- 若 Worker 上报的 `execution_id` 与审批记录不符 → `409 execution_mismatch`，审计 `approval.reply_rejected`。
- **只有 `reply_confirmed_at` 非空，才算「已真正回复 OpenCode」**。`status=approved` 但 `reply_confirmed_at` 为空，前端必须显示「已批准，等待 Worker 送达」而不是「已批准」。

超时处理：

```text
decided_at 之后超过 approval_timeout_seconds 仍无 reply_confirmed_at
  → 审计 approval.reply_unconfirmed
  → 任务置 failed，error_code="approval_not_delivered"
```

**为什么不重试送达**：超过审批超时说明 Worker 已经不在了（被回收、崩溃、或网络长期断开）。此时旧 execution 也早已结束，重试送达只会把批准投递给一个不该拿到它的人。正确做法是让本轮失败，下一轮重新决策。

#### 完整时序：审批期间租约过期

```text
T+0     running，Worker 发起 shell 命令，OpenCode 请求权限
T+1     Worker 创建审批（execution_id=E1），任务 → waiting_approval
T+2     Worker 开始长轮询 wait

T+30    Worker 崩溃（心跳停止）
T+310   sweep：E1 租约过期
          → 事务：E1.status='ended', outcome='abandoned'
                  E1 的 pending 审批 → 'cancelled'
                  任务 → pending
T+320   用户点「批准」
          → 条件 UPDATE 命中 0 行（审批已 cancelled + E1 已 ended）
          → 409 invalid_transition, details.reason="execution_ended"
          → 前端提示「该审批所属执行已结束，请等待重试后的新一轮」

T+330   新 Worker 领取 → 新 execution E2，attempt_no=2
          E2 与 E1 的审批完全隔离（无任何关联）
```

**若用户在 T+20（E1 仍 active）就批准**：

```text
T+20   决策成功（E1 active，审批 pending → approved）
       delivered_at 未写（Worker 已死，没人来取）
T+310  E1 被回收 → 结束 execution
       但审批已是 approved，不再被置 cancelled（只取消 pending 的）
T+310  sweep 同时检查：approved 但 delivered_at 为空且 decided_at 已超时
       → 审计 approval.reply_unconfirmed
       → 任务 failed, error_code="approval_not_delivered"
```

这保证了 P4：「已批准」不会变成「已执行成功」。

#### 旧 Worker 的最后一道约束与止血管线

旧 Worker 失租后，可能仍持有子进程并在跑。两道约束：

1. **Hub 侧**：该 execution 已 `ended`，任何上报（status/logs/steps/commands/artifacts/approval-reply）都会因 `execution.status != 'active'` 返回 409。
2. **Worker 侧**：心跳收到 `abandon_task_ids` 含当前任务 → **立即杀进程树 → 清空待上报队列 → 不再上报**（见 `agent-design.md` §11）。

第 2 条是必须的：只靠 Hub 拒绝，旧 Worker 仍会继续改代码（只是结果被丢弃），风险窗口是整个剩余执行时间。

#### §5.3 结尾补充：为什么不在审批里存 `attempt_no`

审批通过 `execution_id` 外键已经唯一确定了轮次，再存 `attempt_no` 是冗余且会引入不一致。需要显示「第几轮」时 join 一次即可。

### 5.4 日志幂等

`UNIQUE(execution_id, seq)` + `INSERT OR IGNORE`。跨轮次互不干扰。

### 5.5 租约清理后台任务

每 `lease_sweep_interval_seconds`（默认 30）跑一次。**逐条处理**，每条一个独立事务，避免一条失败拖住全批：

```go
func (service *Service) SweepLeases(ctx context.Context) error {
    expired, err := service.executions.ListExpired(ctx, time.Now(), 100)
    if err != nil {
        return fmt.Errorf("list expired executions: %w", err)
    }
    for _, item := range expired {
        if err := service.recoverOne(ctx, item); err != nil {
            service.logger.Error("recover execution failed",
                "execution_id", item.ExecutionID, "error", err)
            // 继续处理下一个：单条失败不能阻塞整批
        }
    }
    return nil
}

func (service *Service) recoverOne(ctx context.Context, item ExpiredExecution) error {
    tx, err := service.db.BeginTx(ctx, nil)
    if err != nil {
        return err
    }
    defer tx.Rollback()

    now := time.Now().UTC()

    // 1) 条件结束 execution：只有仍 active 且确实过期的才处理。
    result, err := tx.ExecContext(ctx, `
        UPDATE task_executions
           SET status='ended', ended_at=?, end_reason='lease_expired', updated_at=?,
               outcome = CASE
                 WHEN (SELECT cancel_requested FROM tasks WHERE id = task_id) = 1
                   THEN 'cancelled'
                 WHEN attempt_no >= (SELECT max_attempts FROM tasks WHERE id = task_id)
                   THEN 'failed'
                 ELSE 'abandoned' END
         WHERE id = ? AND status = 'active' AND lease_expires_at <= ?`,
        text(now), text(now), item.ExecutionID, text(now))
    if err != nil {
        return fmt.Errorf("end expired execution: %w", err)
    }
    if affected, _ := result.RowsAffected(); affected == 0 {
        return nil   // 已被别的路径处理，幂等退出
    }

    // 2) 取消该轮未完结的审批。
    if _, err = tx.ExecContext(ctx, `
        UPDATE task_approvals
           SET status='cancelled', decided_at=?, decision_note='execution ended'
         WHERE execution_id=? AND status='pending'`, text(now), item.ExecutionID); err != nil {
        return fmt.Errorf("cancel approvals: %w", err)
    }

    // 3) 任务状态：取消 > 超上限 > 回队列（严格优先级）。
    var nextStatus, errorCode string
    switch {
    case item.CancelRequested:
        nextStatus, errorCode = "cancelled", ""
    case item.AttemptNo >= item.MaxAttempts:
        nextStatus, errorCode = "failed", "max_attempts_exceeded"
    default:
        nextStatus, errorCode = "pending", ""
    }

    if _, err = tx.ExecContext(ctx, `
        UPDATE tasks
           SET status = ?,
               error_code = ?,
               finished_at = CASE WHEN ? = 'pending' THEN finished_at ELSE ? END,
               agent_id = CASE WHEN ? = 'pending' THEN NULL ELSE agent_id END,
               current_execution_id = CASE WHEN ? = 'pending' THEN NULL
                                           ELSE current_execution_id END,
               updated_at = ?
         WHERE id = ?`,
        nextStatus, errorCode, nextStatus, text(now), nextStatus, nextStatus,
        text(now), item.TaskID); err != nil {
        return fmt.Errorf("update task after recovery: %w", err)
    }

    if _, err = tx.ExecContext(ctx, `
        UPDATE agents SET status='offline', current_task_id=NULL,
               current_execution_id=NULL, updated_at=?
         WHERE id=? AND current_task_id=?`, text(now), item.AgentID, item.TaskID); err != nil {
        return fmt.Errorf("reset agent pointer: %w", err)
    }

    if err = tx.Commit(); err != nil {
        return err
    }

    service.events.Publish(event.TypeExecutionEnded, ...)
    service.events.Publish(event.TypeTaskUpdated, ...)
    service.audit.Write(ctx, audit.ExecutionAbandoned, item)
    return nil
}
```

**注意**：清理任务不杀进程（它不知道 Worker 在哪）。Worker 下次心跳会收到 `abandon_task_ids`，由它杀子进程。

### 5.6 取消的执行

```text
pending      → 直接 cancelled（无 execution 可结束）
review       → 直接 cancelled（execution 已 ended）
claimed/running/waiting_approval
             → cancel_requested=1 + 取消 pending 审批 + 202
             → Worker 心跳拿到 cancel_task_ids → 杀进程 → 上报 cancelled
             → 超 cancel_grace_seconds 未确认 → Hub 强制结束 execution + cancelled
```

强制取消的 `error_code = "cancel_not_acknowledged"`。这条很重要：它记录了「任务被取消了，但 Worker 从未确认」，意味着**Worker 可能仍在执行**。控制台必须把这个状态显式展示出来（红色提示「Worker 未确认终止，请检查进程」），而不是假装一切正常。

## 6. 事件总线与 WebSocket

### 6.1 事件总线

```go
type Event struct {
    Type  string          `json:"type"`
    Seq   uint64          `json:"seq"`   // 全局单调递增
    Epoch string          `json:"epoch"` // 进程实例 UUIDv7
    Time  string          `json:"ts"`
    Data  any             `json:"data"`
}

type Bus struct {
    mutex       sync.Mutex      // 保护 seq 分配与订阅者集合
    seq         uint64
    epoch       string
    subscribers map[uint64]*subscriber
    nextID      uint64
    dropped     atomic.Int64
}

type subscriber struct {
    channel chan Event  // 带缓冲
    slow    bool        // 超阈值后标记，由写协程断开
}

// Publish 是并发安全的：调用者可能来自多个 goroutine
// （HTTP handler、sweep goroutine、审批决策）。
func (bus *Bus) Publish(eventType string, data any) {
    bus.mutex.Lock()
    bus.seq++
    currentSeq := bus.seq
    message := Event{Type: eventType, Seq: currentSeq, Epoch: bus.epoch, ...}
    targets := make([]*subscriber, 0, len(bus.subscribers))
    for _, sub := range bus.subscribers {
        targets = append(targets, sub)
    }
    bus.mutex.Unlock()          // 不要在持有锁时做 channel 发送

    for _, sub := range targets {
        select {
        case sub.channel <- message:
        default:
            // 缓冲满：丢弃并计数。绝不阻塞发布方（发布方可能在事务提交路径上）。
            bus.dropped.Add(1)
            sub.markSlow()      // 由连接写协程择机断开
        }
    }
}
```

**并发乱序的保证**：

- `seq` 在 `mutex` 内分配，所以「编号顺序」与「分配顺序」严格一致。
- 但 `Publish` 在锁外发送，**两个并发 Publish 的投递顺序可能与编号顺序不同**。
- 因此客户端**不能**假设「收到的顺序 == seq 顺序」。正确做法是客户端用 `lastSeen` 推进，遇到 `seq > lastSeen+1` 视为断号并重连，遇到 `seq <= lastSeen` 视为重复丢弃。
- 这比「在锁内发送」更好：锁内发送会让一个慢订阅者阻塞所有发布者，包括事务提交路径。

### 6.2 连接建立（完整伪代码，解决 snapshot 竞态）

```go
func (handler *WSHandler) ServeWS(w http.ResponseWriter, r *http.Request) {
    if err := handler.guard.Check(r); err != nil {   // Host + Origin
        http.Error(w, "forbidden", http.StatusForbidden); return
    }
    connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{
        OriginPatterns: handler.guard.AllowedOriginPatterns(),  // 显式白名单，不依赖默认
    })
    if err != nil { return }
    defer connection.CloseNow()

    ctx, cancel := context.WithCancel(r.Context())
    defer cancel()

    // ── 步骤 1：先订阅。此刻起事件开始进入我们的缓冲，一条都不会漏。
    channel, unsubscribe := handler.bus.Subscribe(512)
    defer unsubscribe()

    // ── 步骤 2：订阅之后才读库生成快照。
    //     快照里的数据必然"不早于"订阅时刻，因此不会漏掉订阅后发生的事件。
    snapshot, err := handler.snapshot.Build(ctx)
    if err != nil {
        handler.logger.Error("build snapshot", "error", err)
        return
    }

    // ── 步骤 3：取水位线。
    //     关键点：watermark 必须 ≤ 快照里数据的最新版本。
    //     做法：Build 内部【先】记录 bus.CurrentSeq()，【再】读库。
    //     这样 watermark 一定 ≤ 数据库状态，凡是 seq > watermark 的事件
    //     都可能包含快照未体现的变更；seq <= watermark 的已在（或早于）快照中。
    watermark := snapshot.Seq

    // ── 步骤 4：发送快照。
    if err := writeJSON(ctx, connection, Event{
        Type: "snapshot", Seq: watermark, Epoch: handler.bus.Epoch(),
        Data: snapshot.Payload,
    }); err != nil {
        return
    }

    // ── 步骤 5：转发缓冲事件，跳过已包含在快照里的。
    lastSent := watermark
    for {
        select {
        case <-ctx.Done():
            return
        case message := <-channel:
            if message.Epoch != handler.bus.Epoch() {
                // 理论上单进程内 epoch 不会变；防御性处理。
                return
            }
            if message.Seq <= lastSent {
                continue          // 重复：快照已覆盖
            }
            if message.Seq > lastSent+1 {
                // 断号：说明中间有事件被丢弃（缓冲溢出）。
                // 直接断开，让客户端重连拿新快照——比发一条"缺了 N 条"更安全。
                handler.logger.Warn("event gap detected, closing",
                    "last_sent", lastSent, "received", message.Seq)
                connection.Close(websocket.StatusTryAgainLater, "event gap")
                return
            }
            if err := writeJSON(ctx, connection, message); err != nil {
                return
            }
            lastSent = message.Seq
        }
    }
}
```

#### `snapshot.Seq` 的取值必须严格这样

```go
func (builder *SnapshotBuilder) Build(ctx context.Context) (*Snapshot, error) {
    // 顺序不可交换！
    // 先取 seq，再读库：
    //   若先读库再取 seq，那么"读库完成 ~ 取 seq"之间发生的事件，
    //   其 seq ≤ 我们记录的 seq，会被错误地当成"已包含在快照里"而跳过。
    seq := builder.bus.CurrentSeq()

    tasks, err := builder.tasks.ListForSnapshot(ctx)      // 读 tasks
    agents, err := builder.agents.ListForSnapshot(ctx)    // 读 agents
    summary, err := builder.summary.Build(ctx)

    return &Snapshot{Seq: seq, Payload: ...}, nil
}
```

**为什么「先取 seq 再读库」是正确的**：

设订阅时刻为 `T0`，取 seq 时刻为 `T1`（`T1 >= T0`），读库完成时刻为 `T2`（`T2 >= T1`）。

- 任何在 `T1` 之前完成的事件，序号 `<= watermark`。它们的**效果**是否体现在快照里？不一定（可能在 `T1` 之后才提交事务）。但这不是问题：`T1` 之前的事件若尚未反映到数据库，说明其事务未提交，而快照读的是已提交状态，所以客户端看到的是「更新前的状态」，随后不会收到这条事件——**这是唯一的漏洞点**。
- 消除这个漏洞：把 watermark 取在**订阅之后**（`T1 > T0`），则 `T1` 之前的所有事件都已进入我们的缓冲；凡 `seq > watermark` 的事件都会转发。若某个事件 `seq <= watermark` 但事务在 `T2` 之后才提交，那它发生时序号必然 `> watermark`（因为 seq 在事务提交**后**才分配——见下条约束），所以仍会被转发。
- **关键约束：`seq` 必须在事务提交之后分配**。这就是 `Publish` 永远在 `Commit` 之后调用的原因（见 5.1）。如果先 publish 再 commit，就会出现「序号已分配但数据未落库」的窗口，上述推理失效。

因此组合是安全的：

1. `Publish` 只在事务提交后调用 → `seq` 分配 ⟹ 数据已可见。
2. 先订阅再取 watermark → 缓冲覆盖了 watermark 之前的所有事件。
3. 先取 watermark 再读库 → 快照不早于 watermark。

### 6.3 并发假设与保证汇总

| 关注点 | 保证方式 |
|---|---|
| 不会漏事件 | 先订阅后取水位；水位之前的都在缓冲里 |
| 不重复 | 先订阅后取水位 + 跳过 `seq <= watermark` |
| 顺序 | 客户端按 `seq` 判连续性，不信任到达顺序 |
| 断号 | 检测到 gap 直接断开，让客户端重连拿快照 |
| 并发发布 | `seq` 在锁内分配，投递在锁外（允许乱序投递，由客户端 seq 校验吸收） |
| 缓冲溢出 | 丢弃最旧、计数、达阈值断开连接 |
| Hub 重启 | `epoch` 变化，客户端丢弃本地状态重新拉快照 |
| 慢订阅者 | 不阻塞发布方；记 `dropped`；超阈值断开 |

### 6.4 `epoch` 与重连

```text
重连：GET /api/v1/ws?since_seq=<lastSeen>&epoch=<knownEpoch>
  · epoch 相同  → 服务端仍发新 snapshot（简化），客户端按 last_seq 跳过已见事件
  · epoch 不同  → 客户端清空本地状态，只用新 snapshot
```

**为什么重连也发完整 snapshot**：V0.1 不持久化事件，服务端无法「补发」历史。发快照是唯一可靠方式，代价是重连时要传一次全量（任务数在万级以内，可接受）。

### 6.5 不持久化事件的理由

事件是 UI 收敛手段，不是事实来源。事实在 `tasks` / `task_executions` / `task_logs` 表里。只要能在任何时候重建快照，就不需要事件日志。

这条决定的代价：重连必须传全量快照。在 V0.1 的数据量下（任务 < 1 万），快照大约几十 KB，可接受。若将来任务量级增长，再考虑「快照分页 + 增量订阅」而非引入事件表。

## 7. 增量查询的一致性

详见 `database-design.md` 第 7 节。架构层面的结论：

- 分页游标 `(updated_at, id)`，**不是一致性快照**。
- 记录可能在分页期间被更新而移动到游标之前 → 本轮扫不到 → **靠 WS 事件补齐**。
- WS 也断的情况下，下次重连的 snapshot 会纠正。
- 因此 UI 规则：**永远以最新到达的信息为准，按 `id` 幂等覆盖**，不做「增量合并」式的复杂逻辑。

## 8. 故障处理矩阵

| 故障 | 检测 | 处理 |
|---|---|---|
| Worker 正常退出 | 信号 | 杀进程树 → `release` → pending（或 cancelled） |
| Worker 被强杀 | 租约到期 | sweep → 结束 execution → pending/failed/cancelled |
| Worker 卡死 | 租约到期 | 同上；Worker 恢复后心跳收到 `abandon_task_ids` → 自杀子进程 |
| Worker 假活（心跳正常但任务不动） | `task_timeout_seconds` | 强制 failed/timeout |
| OpenCode 失败 | 非 0 退出 | failed，stderr 入日志 |
| 执行超时 | Worker 计时器 | 杀进程树 → failed/timeout |
| Hub 重启 | 启动 sweep | 未到期保留；到期回收；WS epoch 变化 |
| 取消（pending/review） | — | 直接 cancelled |
| 取消（执行中） | 心跳下发 | 杀进程 → cancelled；宽限期超时 → 强制 cancelled + 提示未确认 |
| 取消超时后 Worker 仍在上报 | `execution_ended` 409 | 上报被拒，写审计 `execution.late_report_rejected` |
| 尝试次数超限 | `attempt_no >= max_attempts` | 回队列时判 failed |
| 模型不可用 | 后台巡检 | 独立事务置 failed/model_unavailable，不消耗尝试次数 |
| 审批无结论 | `expires_at` | expired → 结束 execution → failed |
| 审批已决策但未送达 OpenCode | `reply_confirmed_at` 为空超时 | 审计 `approval.reply_unconfirmed` → failed |
| 数据库被锁 | busy_timeout | 503，Worker 退避 |

## 9. 配置与运行形态

- 单 Hub 进程，`go run ./cmd/hub`。
- 单 Worker 进程可开多个实例（不同 `agent_name`），各自独立领取。
- 控制台静态产物，开发期用 Vite 代理；生产形态可由 Hub 托管 `apps/web/dist`（可选）。
- 数据目录默认 `./data`：`hub.db`（+`-wal`/`-shm`）、`artifacts/`、日志。

## 10. 关键取舍

- **不用消息队列**：单机单进程，SQLite 条件更新足够（ADR-0007）。
- **不让 Hub 直接跑 OpenCode**：否则调度权与代码写权限合一，一个未鉴权端点等于任意代码执行（ADR-0002）。
- **不用 WebSocket 下发任务**：Worker 拉取天然处理离线（ADR-0007）。
- **不持久化事件**：事件是收敛手段而非事实来源（6.5）。
- **execution 独立成表**：把「某次执行」的租约与凭据从任务上剥离，避免多轮历史被覆盖（ADR-0011）。
- **不引入 gRPC**：本地 HTTP + JSON 调试成本最低。
