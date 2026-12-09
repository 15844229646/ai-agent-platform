# 数据库设计

数据库：SQLite 3（`modernc.org/sqlite`，纯 Go，无 CGO，Windows 免编译）。
文件：`data/hub.db`。迁移工具：Goose。

> **第二轮修订（2026-12-08）核心变化**
> 1. 引入 `task_executions` 表：每次成功领取 = 一个执行轮次，所有执行过程数据（logs / steps / commands / artifacts / approvals）都挂在 `execution_id` 上。
> 2. `claim_token` 改为只存 SHA-256（`task_executions.claim_token_hash`），明文只在领取响应里出现一次。**废弃 ADR-0010**，见 ADR-0011。
> 3. 删除 `tasks.claim_token` 与 `tasks.lease_expires_at`：租约的唯一权威在 execution 行，避免两处状态不同步。
> 4. 删除「`updated_at` 同毫秒 +1ms」的补丁：增量查询改用 `(updated_at, id)` 复合游标，并明确接受最终一致性。
> 5. `projects.root_path` 在 V0.1 **不可修改**。

## 1. 全局约定

| 项 | 约定 |
|---|---|
| 主键 | `TEXT`，**UUIDv7**（36 字符，小写带连字符），时间有序 |
| 时间 | `TEXT`，UTC，RFC3339 **固定三位毫秒**：`2026-12-08T03:14:15.926Z` |
| 布尔 | `INTEGER` 0/1 |
| 枚举 | `TEXT` + `CHECK` 约束，不用 lookup 表 |
| JSON 字段 | `TEXT`，列名后缀 `_json`，写入前校验可解析 |
| 命名 | 表名复数蛇形，列名蛇形 |
| 凭据 | 只存 SHA-256 十六进制；明文永不入库、永不二次返回 |

时间格式（Go 侧唯一常量）：

```go
const TimeLayout = "2006-01-02T15:04:05.000Z07:00"
func NowText() string { return time.Now().UTC().Format(TimeLayout) }
```

不用 `time.RFC3339Nano`：它裁掉末尾的 0，`...15.9Z` 与 `...15.900Z` 混存会破坏字符串比较。

**关于 `updated_at` 的单调性**：只保证「同一行不会倒退」（写入时取 `max(now, 现有值)`），**不**做跨行的人为 +1ms 补丁。跨行同毫秒由复合游标 `(updated_at, id)` 消歧，见第 7 节。

连接参数（`internal/database`）：

```text
file:data/hub.db?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)
  &_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=wal_autocheckpoint(1000)
```

### 1.1 连接池配置（第二轮修订的错误已纠正）

**旧设计错误**：同时声明「WAL 支持读写并发」和 `MaxOpenConns=1`。这两者直接矛盾——连接池只有一个连接时，所有 SQL（包括只读查询）都必须排队，WAL 的多读者能力完全用不上。

实测数据（2026-12-08，modernc.org/sqlite v1.64.0，本机）：| 场景 | `MaxOpenConns=1` | `MaxOpenConns=8` |
|---|---|---|
| 长写事务期间的读延迟 | **252 ms**（被完全阻塞） | **13.8 ms** |
| 4 读 + 1 写的读吞吐 | 40,791 次/秒 | **224,842 次/秒**（5.5 倍） |
| 5 写者并发 100 次写入 | 100 成功 / 0 失败 | 100 成功 / 0 失败 |
| `MaxOpenConns=16` 相比 8 | — | 无额外收益（223,223 次/秒） |

**最终配置**：

```go
db.SetMaxOpenConns(8)                      // 见下方推导
db.SetMaxIdleConns(8)                      // 与 MaxOpen 一致，避免频繁建连
db.SetConnMaxLifetime(0)                   // 不过期：SQLite 是本地文件，无连接漂移问题
db.SetConnMaxIdleTime(0)                   // 不主动回收空闲连接
```

**为什么是 8**：

- SQLite 的**写**是全局串行的（同一时刻只有一个写事务），这一点无法通过连接池改变。
- 但**读**在 WAL 下可以并发，且读不会阻塞写、写不会阻塞读。
- 实测 8 连接已接近吞吐上限，16 连接无提升。再多只会增加文件句柄与 `-shm` 内存映射的争用。
- 本项目实际并发压力：1 个 Worker（串行）+ 1~3 个控制台标签页 + 1 个 sweep goroutine ≈ 最坏 5~6 个并发请求。8 留有余量。

**必须记住的一条铁律**：

```text
一个事务的所有 SQL 必须走 tx，不能混用 db。
```

因为连接池里连接有限（8 个），若在事务内用 `db.Query`（而非 `tx.Query`），会申请第二个连接。当并发事务数接近池大小时，会**死锁**直到超时。

实测验证（2026-12-08）：

| 场景 | `MaxOpenConns=1` | `MaxOpenConns=8` |
|---|---|---|
| 事务内用 `db.Query` 再查询 | **1.5 秒后 `context deadline exceeded`** | 16 ms 正常返回 |

`MaxOpenConns=1` 时这个问题**必然发生**，8 连接时只是把触发条件推后（并发事务数 ≥ 8 时仍会死锁）。所以这不只是调大池子，而是**编码纪律**：

- repository 层的方法签名必须明确接收 `*sql.Tx` 或 `*sql.DB`，不允许在事务内隐式用 `db`。
- `execution.Claim` 这类事务内的一切读取（包括读 Agent 能力）都必须通过 `tx`。
- code review 检查点：出现在 `BeginTx` 与 `Commit` 之间的 `db.` 调用一律视为 bug。

### 1.2 每个连接都必须设置 PRAGMA

PRAGMA 是**连接级**（不是数据库级）的状态。`busy_timeout`、`foreign_keys` 都必须对**每个**新连接生效。

modernc 的 `_pragma=` DSN 参数会在每个新连接建立时执行，因此上面的 DSN 写法是安全的。但要注意：

- `journal_mode=WAL` 是**数据库级**的持久设置，只需成功设置一次（写在库文件头里）。
- `busy_timeout`、`foreign_keys`、`synchronous` 是**连接级**，每个连接都要设。
- 若将来换成不带 `_pragma` 支持的驱动，必须在连接初始化钩子里设置，否则新连接会静默变成「外键关闭、无 busy 等待」。

启动时用 `InitializePRAGMAs` 打印实际生效值，便于确认配置真的落地了。

### 1.3 SQLite 单写者的真实含义

| 说法 | 准确表述 |
|---|---|
| 「SQLite 不支持并发」 | ❌ 错。WAL 下读可并发，读与写不互斥 |
| 「SQLite 只能有一个连接」 | ❌ 错。可以多连接，写操作会串行 |
| 「SQLite 同一时刻只有一个写事务」 | ✅ 对。这是必须接受的事实 |

**对本项目的影响**：

- 写入是瓶颈：日志批量上报、任务状态变更都走写。但单 Worker 串行执行，写压力本身很低（日志每批 50 条，约每 500ms 一次）。
- 事务必须短：不要在事务里做网络调用、文件 IO 或 sleep。
- 产物写盘（fsync + rename）必须在事务**之前**完成，事务内只写元数据。详见 §2.10。

### 1.3.1 所有写事务都必须 `BEGIN IMMEDIATE`（第二阶段实测修正）

**旧设计只在「领取任务」时提到 `BEGIN IMMEDIATE`，这是不够的。实测证明所有写事务都需要。**

问题根因：SQLite 默认事务是 `deferred`——先读只拿读锁，写时才尝试升级为写锁。当两个事务都是「先读后写」时：

```text
T1: SELECT（持读锁） → 想 UPDATE，等 T2 释放读锁
T2: SELECT（持读锁） → 想 UPDATE，等 T1 释放读锁
→ 双方都无法升级，SQLite 直接返回 SQLITE_BUSY
→ busy_timeout 不生效（它不会介入锁升级死锁）
```

实测数据（2026-12-08，modernc v1.64.0，8 并发事务，每个先 SELECT 再 UPDATE）：

| 配置 | 成功 | SQLITE_BUSY | 结论 |
|---|---|---|---|
| 默认 deferred，`busy_timeout=5000` | 2 | **6** | 死锁 |
| 默认 deferred，`busy_timeout=20000` | 3 | 5 | **加大超时也无效** |
| `_txlock=immediate`，`busy_timeout=5000` | **8** | **0** | 死锁消除 |
| 写优先（UPDATE 先行），deferred | 8 | 0 | 侥幸可用，但顺序敏感 |

最后一行说明了为什么这个 bug 容易被漏掉：如果事务恰好先写后读，deferred 也能跑通。只有「先校验、后更新」的顺序才暴露问题——而这正是本项目的全部状态变更模式：

| 操作 | 模式 |
|---|---|
| `Claim` | 读候选任务 → 更新任务 → 插入 execution |
| `MarkRunning` | 校验 token → 更新状态 |
| `CompleteExecution` / `FailExecution` / `ReleaseExecution` | 校验 token → 校验状态机 → 结束 execution → 更新任务 |
| `RenewLease` | 条件更新（也需 immediate，否则与上面的写事务竞争） |
| `ReclaimExpiredExecution` | 读 execution → 更新 → 读任务 → 更新任务 |
| `CreateTask` | 读项目状态 → 插入任务 |

**解决方案**：DSN 加 `_txlock=immediate`。

```text
file:data/hub.db?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)
  &_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)
  &_pragma=wal_autocheckpoint(1000)&_txlock=immediate
```

效果：

- 事务一开始就取写锁，`SELECT` 读到的数据在提交前不会被其他事务改动。
- 消除了锁升级死锁，`busy_timeout` 才真正能起到等待作用。
- 顺带保证了「校验之后数据没被改」——这对状态机是额外的正确性收益。

代价与边界：

- **写事务完全串行**。SQLite 本就如此，`immediate` 只是把「竞争发生在锁升级时」提前为「竞争发生在事务开始时」，不增加串行度。
- **读事务不受影响**。只读查询不用事务，仍然可以并发（实测 8 并发读零失败）。
- 因此 §1.1 估算的「读吞吐 22 万次/秒」不受影响；受影响的只有写吞吐，而写本就是串行的。

**回归保护**：`internal/database/txlock_test.go` 的 `TestTransactionsUseImmediateLocking` 用 8 并发「先读后写」事务断言 `SQLITE_BUSY` 为 0。如果将来 DSN 丢了 `_txlock=immediate`，这个测试会立刻失败。

### 1.4 WAL 的副作用与运维

| 项 | 说明 |
|---|---|
| `-wal` / `-shm` 文件 | 与 `hub.db` 同目录，备份**必须三个一起**（见 `security-design.md`） |
| WAL 增长 | `wal_autocheckpoint(1000)` 页（约 4MB）自动 checkpoint，正常不会无限增长 |
| 只读连接 | 只读打开也要求 `-shm` 可写；不要把数据目录设成只读 |
| 网络盘 | **禁止**把数据库放在网络共享或云同步目录（Dropbox/OneDrive），WAL 的共享内存机制在那种文件系统上不可靠 |
| 关闭 | 进程退出前 `db.Close()`，让 WAL 正常 checkpoint 回主库 |

## 2. 表结构

### 2.1 projects

```sql
CREATE TABLE projects (
  id             TEXT PRIMARY KEY,
  name           TEXT NOT NULL,
  description    TEXT NOT NULL DEFAULT '',
  root_path      TEXT NOT NULL,
  root_path_key  TEXT NOT NULL,               -- 小写+正斜杠+去尾斜杠，用于唯一约束
  status         TEXT NOT NULL DEFAULT 'active'
                 CHECK (status IN ('active','paused','archived')),
  test_command   TEXT NOT NULL DEFAULT '',
  default_branch TEXT NOT NULL DEFAULT 'main',
  is_worktree    INTEGER NOT NULL DEFAULT 0 CHECK (is_worktree IN (0,1)),
  git_root       TEXT NOT NULL DEFAULT '',     -- Worker 回填的实际 Git 顶层目录
  verified_at    TEXT,                         -- Worker 最近一次验证通过的时间
  policy_version INTEGER NOT NULL DEFAULT 0,
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_projects_root_key ON projects (root_path_key);
CREATE INDEX ix_projects_status ON projects (status, updated_at DESC, id);
CREATE INDEX ix_projects_updated ON projects (updated_at ASC, id ASC);
```

设计说明：

- `root_path_key` 单独存规范化键：`COLLATE NOCASE` 只处理 ASCII 大小写，且无法同时把 `/` 与 `\` 归一。显式存一个派生键更可靠，且让唯一约束与业务规范化逻辑保持一致。
- **`root_path` 在 V0.1 不可修改**（API 层拒绝，见 `api-design.md` 2.3）。理由：路径变更会把后续所有任务静默指向另一份代码，而历史 execution 记录里保存的是旧路径，审计会错乱。需要换路径时的正确做法是归档旧项目 + 新建项目。
- `test_command` 只能由人工通过项目 API 设置，**永不从任务描述派生**（见 `security-design.md` 5.6）。
- `git_root` / `is_worktree` / `verified_at` 由 Worker 验证后回填。Hub 不执行 git，所以这些字段是「Worker 声称的事实」，带时间戳便于判断是否过期。
- `status=archived` 代替物理删除，历史任务的 `project_id` 外键必须永远有效。

### 2.2 agents

```sql
CREATE TABLE agents (
  id                TEXT PRIMARY KEY,
  name              TEXT NOT NULL,
  agent_type        TEXT NOT NULL DEFAULT 'opencode'
                    CHECK (agent_type IN ('opencode')),
  machine_id        TEXT NOT NULL DEFAULT '',
  status            TEXT NOT NULL DEFAULT 'offline'
                    CHECK (status IN ('online','busy','offline','disabled')),
  token_hash        TEXT NOT NULL DEFAULT '',   -- SHA-256(agent_token)；停用时置空
  token_issued_at   TEXT,
  token_revoked_at  TEXT,
  current_task_id   TEXT,                       -- 仅用于展示，无外键（避免写入顺序耦合）
  current_execution_id TEXT,
  capabilities_json TEXT NOT NULL DEFAULT '{}',
  last_seen         TEXT,
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_agents_name ON agents (name);
CREATE INDEX ix_agents_status ON agents (status, last_seen DESC);
CREATE UNIQUE INDEX ux_agents_token ON agents (token_hash) WHERE token_hash != '';
CREATE INDEX ix_agents_updated ON agents (updated_at ASC, id ASC);
```

设计说明：

- `token_hash` 默认空串而非 NULL：停用/吊销时置空串，配合部分唯一索引让「按 Token 查 Agent」只扫有效行。
- `ux_agents_token` 是**唯一**索引（不只是普通索引）：同一 Token 绝不能对应两个 Agent，唯一约束把这条从「约定」变成「数据库保证」。
- `token_issued_at` / `token_revoked_at`：用于判断 Token 年龄与轮换必要性（API 返回 `token_age_seconds`、`requires_token_rotation`）。
- `current_execution_id` 与 `current_task_id` 都是展示用冗余，无外键。权威关系在 `task_executions` 表。

### 2.3 enrollment_tokens

```sql
CREATE TABLE enrollment_tokens (
  id               TEXT PRIMARY KEY,
  label            TEXT NOT NULL DEFAULT '',
  token_hash       TEXT NOT NULL,
  status           TEXT NOT NULL DEFAULT 'active'
                   CHECK (status IN ('active','used','expired','revoked')),
  max_uses         INTEGER NOT NULL DEFAULT 1 CHECK (max_uses BETWEEN 1 AND 10),
  used_count       INTEGER NOT NULL DEFAULT 0 CHECK (used_count >= 0),
  expires_at       TEXT NOT NULL,
  last_used_at     TEXT,
  created_by       TEXT NOT NULL DEFAULT 'user:local',
  created_at       TEXT NOT NULL,
  updated_at       TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_enrollment_token_hash ON enrollment_tokens (token_hash);
CREATE INDEX ix_enrollment_status ON enrollment_tokens (status, expires_at);
```

- 明文只在生成时打印/返回一次，库里只有哈希。
- `used_count` 与 `max_uses` 在同一事务内递增/校验，防止并发配对超过配额。
- 记录谁用了哪条凭据见 `enrollment_usages`（2.4），把「凭据」与「使用记录」分开，避免一条凭据被多次使用时丢失历史。

### 2.4 enrollment_usages

```sql
CREATE TABLE enrollment_usages (
  id            TEXT PRIMARY KEY,
  enrollment_id TEXT NOT NULL REFERENCES enrollment_tokens(id) ON DELETE CASCADE,
  agent_id      TEXT NOT NULL,
  machine_id    TEXT NOT NULL DEFAULT '',
  client_ip     TEXT NOT NULL DEFAULT '',
  created_at    TEXT NOT NULL
);

CREATE INDEX ix_enrollment_usages_enrollment ON enrollment_usages (enrollment_id, created_at DESC);
```

### 2.5 tasks

```sql
CREATE TABLE tasks (
  id                   TEXT PRIMARY KEY,
  project_id           TEXT NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
  agent_id             TEXT REFERENCES agents(id) ON DELETE SET NULL,
  current_execution_id TEXT,                    -- 当前/最近一次执行轮次，无外键
  title                TEXT NOT NULL,
  description          TEXT NOT NULL,
  priority             INTEGER NOT NULL DEFAULT 50 CHECK (priority BETWEEN 0 AND 100),
  status               TEXT NOT NULL DEFAULT 'pending'
                       CHECK (status IN ('pending','claimed','running','waiting_approval',
                                         'review','completed','failed','cancelled')),
  approval_mode        TEXT NOT NULL DEFAULT 'pre_authorize'
                       CHECK (approval_mode IN ('pre_authorize','interactive')),
  result_summary       TEXT NOT NULL DEFAULT '',
  error_message        TEXT NOT NULL DEFAULT '',
  error_code           TEXT NOT NULL DEFAULT '',
  review_note          TEXT NOT NULL DEFAULT '',
  model                TEXT NOT NULL DEFAULT '',
  attempt_count        INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
  max_attempts         INTEGER NOT NULL DEFAULT 3 CHECK (max_attempts BETWEEN 1 AND 10),
  cancel_requested     INTEGER NOT NULL DEFAULT 0 CHECK (cancel_requested IN (0,1)),
  cancel_requested_at  TEXT,
  cancel_reason        TEXT NOT NULL DEFAULT '',
  claimed_at           TEXT,
  started_at           TEXT,
  finished_at          TEXT,
  created_at           TEXT NOT NULL,
  updated_at           TEXT NOT NULL
);

-- 领取队列：只包含 pending，索引体积与任务总数解耦
CREATE INDEX ix_tasks_queue ON tasks (status, priority DESC, created_at ASC, id ASC)
  WHERE status = 'pending';

CREATE INDEX ix_tasks_review ON tasks (status, updated_at DESC) WHERE status = 'review';
CREATE INDEX ix_tasks_agent ON tasks (agent_id, status);
CREATE INDEX ix_tasks_project ON tasks (project_id, created_at DESC, id DESC);
CREATE INDEX ix_tasks_updated ON tasks (updated_at ASC, id ASC);
```

设计说明：

- **没有 `claim_token`，没有 `lease_expires_at`**。这两个概念属于「某一次执行」，不属于「任务」。放在 tasks 上会出现「任务只有一个 token，但历史上执行过多轮」的语义错误，也会导致两处状态不同步。权威在 `task_executions`。
- 任务上的 `status` 仍是队列与展示的唯一权威（`task_executions.status` 是执行层面的状态，两者由状态机约束同步）。
- `current_execution_id` 是展示用冗余，用于「一次查询拿到当前轮次」；权威关系用 `task_executions.task_id`。
- `ix_tasks_updated` 的列顺序 `(updated_at ASC, id ASC)` 与游标查询的 `ORDER BY` 完全一致，避免索引排序失效。
- `ix_tasks_queue` 用部分索引：只有 pending 的行进索引，任务累积到几万条也不会让领取变慢。

### 2.6 task_executions（新增，核心）

一次成功领取 = 一条 execution。这是本轮修订的中心概念。

```sql
CREATE TABLE task_executions (
  id               TEXT PRIMARY KEY,              -- UUIDv7，即 execution_id
  task_id          TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  attempt_no       INTEGER NOT NULL CHECK (attempt_no > 0),  -- 等于领取时的 attempt_count
  agent_id         TEXT NOT NULL,
  status           TEXT NOT NULL DEFAULT 'active'
                   CHECK (status IN ('active','ended')),
  outcome          TEXT NOT NULL DEFAULT ''
                   CHECK (outcome IN ('','review','failed','cancelled','abandoned')),
  claim_token_hash TEXT NOT NULL,                 -- SHA-256(claim_token)，明文不落库
  model            TEXT NOT NULL DEFAULT '',
  lease_expires_at TEXT NOT NULL,
  started_at       TEXT,                          -- Worker 上报 running 的时刻
  heartbeat_at     TEXT,                          -- 最近一次有效续租
  ended_at         TEXT,
  end_reason       TEXT NOT NULL DEFAULT '',
  created_at       TEXT NOT NULL,
  updated_at       TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_task_executions_attempt ON task_executions (task_id, attempt_no);

-- 核心不变式「同一任务同一时刻最多一个活跃 execution」的数据库级保证。
-- 部分唯一索引：只约束活跃行，多轮历史（ended）不受影响。
-- 实测（2026-12-08）：插入第二个 active 会被拒绝，结束旧轮次后可插入新 active，
-- 且同一任务的多个 ended 轮次可共存。
--
-- ⚠️ 谓词与枚举绑定：当前 status 只有 ('active','ended') 两值，
--    而 tasks 处于 claimed / running / waiting_approval 时 execution 都是 'active'，
--    因此 WHERE status='active' 已覆盖全部「占用执行权」的情形。
--    若将来把 status 拆成 ('active','waiting','ended')，本谓词必须同步改为
--    WHERE status IN ('active','waiting')，否则 waiting 期间会允许第二个 execution。
CREATE UNIQUE INDEX ux_task_executions_one_active
  ON task_executions (task_id) WHERE status = 'active';

CREATE INDEX ix_task_executions_active ON task_executions (lease_expires_at)
  WHERE status = 'active';
CREATE INDEX ix_task_executions_task ON task_executions (task_id, created_at DESC);
CREATE INDEX ix_task_executions_agent ON task_executions (agent_id, status);
CREATE UNIQUE INDEX ux_task_executions_claim ON task_executions (claim_token_hash);
```

设计说明：

- `ux_task_executions_attempt`：`(task_id, attempt_no)` 唯一，物理上禁止同一任务出现两个「第 1 次尝试」。这是 `attempt_count` 与 execution 一一对应的强制保证。
- `ux_task_executions_claim`：`claim_token_hash` 唯一。领取时万一随机数碰撞（概率极低但非零），唯一约束会让事务失败而不是产生两个可用凭据。
- **`ux_task_executions_one_active`：本轮新增，把「同一任务最多一个 active execution」从「代码约定」提升为「数据库保证」。**
  之前只有 `architecture.md` §4.4 的文字不变式，任何一条漏掉「先结束旧轮次」的代码路径（release、lease 回收、cancel、review）都会静默产生两个 active 轮次，导致任务被两个 Worker 同时执行。部分唯一索引让这类 bug 在写入时立即暴露为 `UNIQUE constraint failed`。
- `status` 只有 `active` / `ended` 两个值，**不**把任务状态复制进来。执行层面的细分状态（`running` / `waiting_approval`）在 tasks 上表达；execution 只回答一个问题：「这一轮是否还开着」。
- **`waiting_approval` 期间 execution 仍是 `active`**：任务在等人工批准一条命令，Worker 仍在持有租约、子进程仍在运行。因此它属于「占用执行权」的状态，受 `ux_task_executions_one_active` 约束。这一点容易误解（以为 `waiting_approval` 是某种「挂起」而不占执行权），故在此明示。
- `outcome` 只在该轮**结束**时写入，取值与任务流转方向对应：
  - `review`：正常执行完毕，待人工验收
  - `failed`：执行失败
  - `cancelled`：被取消
  - `abandoned`：租约过期被回收，不知道 Worker 是否还活着
- `ix_task_executions_active` 是租约清理的唯一扫描入口：`WHERE status='active' AND lease_expires_at < now`。
- `heartbeat_at` 与 `lease_expires_at` 都要留：前者用于诊断「心跳是否正常但续租失败」，后者是判定依据。

### 2.7 task_steps

```sql
CREATE TABLE task_steps (
  id           TEXT PRIMARY KEY,
  task_id      TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  execution_id TEXT NOT NULL REFERENCES task_executions(id) ON DELETE CASCADE,
  step_index   INTEGER NOT NULL CHECK (step_index >= 0),
  step_name    TEXT NOT NULL,
  status       TEXT NOT NULL DEFAULT 'running'
               CHECK (status IN ('pending','running','completed','failed','skipped')),
  result       TEXT NOT NULL DEFAULT '',
  started_at   TEXT,
  finished_at  TEXT
);

CREATE UNIQUE INDEX ux_task_steps_execution_index ON task_steps (execution_id, step_index);
CREATE INDEX ix_task_steps_execution ON task_steps (execution_id, step_index);
```

- 唯一约束从 `(task_id, step_index)` 改为 `(execution_id, step_index)`。原设计下第二轮执行的 `step_index=0` 会与第一轮冲突或覆盖——这是本轮必须修的 bug。
- `step_index` 从 0 开始，由 Worker 在本轮内单调递增。
- 每轮的第 0 步固定为 `claimed`（由 Hub 在领取事务内写入），Worker 从 1 开始写。

### 2.8 task_logs

```sql
CREATE TABLE task_logs (
  id           TEXT PRIMARY KEY,
  task_id      TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  execution_id TEXT NOT NULL REFERENCES task_executions(id) ON DELETE CASCADE,
  seq          INTEGER NOT NULL CHECK (seq > 0),
  level        TEXT NOT NULL DEFAULT 'info'
               CHECK (level IN ('debug','info','warn','error')),
  source       TEXT NOT NULL DEFAULT 'worker'
               CHECK (source IN ('hub','worker','opencode','git','test')),
  content      TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  -- Worker 幂等键，同一 execution 内唯一；'' 表示历史/非 Worker 写入
  client_event_id TEXT NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX ux_task_logs_execution_seq ON task_logs (execution_id, seq);
CREATE INDEX ix_task_logs_execution ON task_logs (execution_id, seq);
CREATE UNIQUE INDEX ux_task_logs_execution_event
  ON task_logs (execution_id, client_event_id)
  WHERE client_event_id <> '';
```

- 唯一约束 `(execution_id, seq)`：`seq` 由服务端在写事务内 `MAX(seq)+1` 生成，**不同轮次的 seq 互不干扰**。
- `(execution_id, client_event_id)` 部分唯一索引用于重试幂等：同 ID 同内容视为重复（不插入），同 ID 不同内容返回 `409 idempotency_conflict`。
- `task_id` 冗余保留：跨轮次查询（「这个任务的所有日志」）不需要 join。
- 单条 `content` 上限 8192 字符，入库前 `security.Redact`。

### 2.9 task_commands

```sql
CREATE TABLE task_commands (
  id                TEXT PRIMARY KEY,
  task_id           TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  execution_id      TEXT NOT NULL REFERENCES task_executions(id) ON DELETE CASCADE,
  command_seq       INTEGER NOT NULL CHECK (command_seq > 0),
  tool              TEXT NOT NULL,               -- shell / bash / edit / write / worker
  command           TEXT NOT NULL DEFAULT '',
  working_directory TEXT NOT NULL DEFAULT '',
  exit_code         INTEGER,
  output_excerpt    TEXT NOT NULL DEFAULT '',
  started_at        TEXT,
  finished_at       TEXT,
  approval_id       TEXT,                        -- 关联审批，无审批为 NULL
  decision          TEXT NOT NULL DEFAULT 'allowed'
                    CHECK (decision IN ('allowed','approved','denied','auto_rejected','not_executed')),
  created_at        TEXT NOT NULL,
  -- Worker 幂等键，同一 execution 内唯一；'' 表示历史/非 Worker 写入
  client_event_id   TEXT NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX ux_task_commands_execution_seq ON task_commands (execution_id, command_seq);
CREATE INDEX ix_task_commands_execution ON task_commands (execution_id, command_seq);
CREATE INDEX ix_task_commands_denied ON task_commands (execution_id, decision)
  WHERE decision IN ('denied','auto_rejected');
CREATE UNIQUE INDEX ux_task_commands_execution_event
  ON task_commands (execution_id, client_event_id)
  WHERE client_event_id <> '';
```

- `decision` 新增 `not_executed`：OpenCode 收到 `reject` 后命令没有真正运行，与「跑了但失败」必须区分。
- 阶段 2-A2-8 的 Worker 上报固定 `working_directory=''`、`approval_id=NULL`、`decision='allowed'`；`command_seq` 由服务端事务内 `MAX(command_seq)+1` 生成。
- `(execution_id, client_event_id)` 部分唯一索引用于幂等：同 ID 同内容返回已有 `command_seq`，同 ID 不同内容返回 `409 idempotency_conflict`。

### 2.10 task_artifacts

产物上传是一个**跨「文件系统」与「数据库」的两阶段操作**，必须显式建模状态，否则 Hub 崩溃会留下「库里有记录但文件不存在」或「文件存在但无人引用」的垃圾。

```sql
CREATE TABLE task_artifacts (
  id            TEXT PRIMARY KEY,                -- 由 Worker 生成（UUIDv7），上传幂等键
  task_id       TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  execution_id  TEXT NOT NULL REFERENCES task_executions(id) ON DELETE CASCADE,
  artifact_type TEXT NOT NULL
                CHECK (artifact_type IN ('git_diff','changed_files','test_result',
                                         'final_report','git_status','head_commit',
                                         'cancelled_snapshot')),
  -- 上传状态机：见下方说明
  status        TEXT NOT NULL DEFAULT 'uploading'
                CHECK (status IN ('uploading','ready','failed')),
  file_path     TEXT NOT NULL DEFAULT '',        -- 相对 data/artifacts 的路径；ready 后才非空
  content       TEXT NOT NULL DEFAULT '',        -- 小产物直接入库（≤256KB）
  size_bytes    INTEGER NOT NULL DEFAULT 0,
  sha256        TEXT NOT NULL DEFAULT '',        -- 客户端声明的期望值
  stored_sha256 TEXT NOT NULL DEFAULT '',        -- Hub 实际算出并校验通过的值
  metadata_json TEXT NOT NULL DEFAULT '{}',
  error_message TEXT NOT NULL DEFAULT '',        -- status='failed' 时的原因
  upload_started_at  TEXT NOT NULL,
  ready_at      TEXT,                            -- status 变为 ready 的时刻
  created_at    TEXT NOT NULL
);

CREATE INDEX ix_task_artifacts_execution
  ON task_artifacts (execution_id, artifact_type, created_at DESC);
CREATE INDEX ix_task_artifacts_task ON task_artifacts (task_id, created_at DESC);
-- 读取路径只走 ready，用部分索引缩小扫描范围
CREATE INDEX ix_task_artifacts_ready ON task_artifacts (execution_id, artifact_type)
  WHERE status = 'ready';
-- 崩溃清理扫描：超时仍停留在 uploading 的行
CREATE INDEX ix_task_artifacts_uploading ON task_artifacts (upload_started_at)
  WHERE status = 'uploading';
```

#### 上传状态机

```text
                    ┌──────────────┐
   POST /artifacts  │  uploading   │  已插入记录，临时文件可能正在写
        ──────────► │              │
                    └──────┬───────┘
                           │
          ┌────────────────┼────────────────┐
          │                │                │
   校验+rename成功    校验失败/超时     进程崩溃
          │                │                │
          ▼                ▼                ▼
     ┌─────────┐     ┌──────────┐    （仍是 uploading）
     │  ready  │     │  failed  │
     └─────────┘     └──────────┘
     唯一可读状态    记录原因，不可读
```

**三条硬规则**：

1. **只有 `status='ready'` 的产物可被读取**。`uploading` 与 `failed` 一律 404（不暴露半成品）。
2. **`ready` 不可回退**。已是 `ready` 的记录不会被同一 `artifact_id` 的重复上传改回 `uploading`。
3. **`failed` 可被同一 `artifact_id` 重试**：重试时把 `status` 改回 `uploading`，重写临时文件。这允许网络抖动后的重试，又不会让失败记录永久占位。

#### 为什么需要 `sha256` 与 `stored_sha256` 两列

- `sha256`：客户端声明「我发的就是这份内容」。用于**幂等判定**（同 id 同内容 = 重复上传）。
- `stored_sha256`：Hub 实际收到并计算的值。用于**完整性校验**（两者必须相等，否则客户端在传输中损坏，返回 409）。

分开存才能回答「是客户端发错了，还是我们存错了」。

#### Worker 侧与 Hub 侧的落盘约定

```text
Hub（只操作自己的 data/artifacts/，永不碰项目目录）：
  data/artifacts/<execution_id>/<artifact_id>.<随机>.<tmp>   ← 写入中
  data/artifacts/<execution_id>/<artifact_id>.bin            ← rename 后

步骤（顺序不可变）：
  1. INSERT ... status='uploading', size_bytes=声明值（事务 1，短事务，只写元数据）
  2. 流式写 .tmp 文件 + 边写边算 SHA-256 与实际字节数
  3. 校验实际大小/哈希与声明值一致
  4. fsync 文件
  5. os.Rename(.tmp → 最终路径)          ← 同目录原子
  6. 再次授权后 UPDATE ... status='ready', stored_sha256=..., size_bytes=实际值,
     ready_at=...（事务 2）
  失败时：DELETE .tmp → UPDATE status='failed', error_message=...
          若事务 2 失败，删除已 Rename 的最终文件，记录停在 uploading
```

**关键点**：

- 启动时把 `<data_dir>/artifacts` 与所有 `allowed_roots` 解析成真实物理路径（Windows 使用句柄路径，识别 junction/symlink），双向检查包含关系；任一路径无法解析即拒绝启动。

- 文件写入在事务**之外**。SQLite 单写者 + `busy_timeout(5000)` 要求事务必须短，把 fsync 放进事务会让所有其他写操作排队。
- `os.Rename` 在同一目录内是原子的（Windows 的 `MoveFileEx` 在目标不存在时也是原子替换）。因此 `.tmp` 必须与目标同目录，不能放临时目录再跨盘移动。
- 若第 5 步失败（进程崩溃），会留下「文件已就位但库里仍是 uploading」的记录。这由下面的清理任务处理。

#### 崩溃恢复与清理

阶段 2-A2-9 的实现：Hub **启动时执行一次**，不引入常驻后台 goroutine；上传失败路径即时清理自己的临时文件。

```sql
-- 1) 超过 5 分钟仍是 uploading 的记录 → 标记 failed（不自动 ready，不清空 size_bytes）
UPDATE task_artifacts
   SET status = 'failed',
       error_message = 'upload_interrupted'
 WHERE status = 'uploading'
   AND upload_started_at < :now_minus_5m;

-- 2) ready 但磁盘文件缺失 → failed，保留记录
UPDATE task_artifacts
   SET status = 'failed',
       error_message = 'file_missing'
 WHERE id = :id AND status = 'ready';
```

文件侧：删除超过 5 分钟的 `*.tmp`；删除超过 5 分钟、且没有被任何 `ready` 行引用的最终文件。清理不跟随 symlink，可重复执行。


清理规则：

| 情形 | 处理 |
|---|---|
| 记录 `uploading` 超过 5 分钟 | 转 `failed`（`upload_interrupted`） |
| 记录 `ready` 但文件缺失 | 转 `failed`（`file_missing`），保留记录 |
| 超过 5 分钟的 `*.tmp` | 删除 |
| 超过 5 分钟且无 ready 行引用的最终文件 | 删除 |
| 文件存在但库里完全没有记录 | 启动清理时删除，不写审计（本阶段过程数据不写审计） |

**不做「自动把 uploading 改成 ready」**：那等于在不知道内容是否完整的情况下宣布成功。宁可让用户重传。

#### 阶段 2-A2-9 的容量限制

| 限制 | 值 | 超限 |
|---|---|---|
| 单文件 | 16 MiB | 413 `payload_too_large` |
| 单 execution 数量 | 20 | 413 `payload_too_large` |
| 单 execution 总容量 | 64 MiB | 413 `payload_too_large` |
| 全库 Artifact 总容量 | 2 GiB | 413 `payload_too_large` |
| multipart 请求体 | 20 MiB | 400/413 |
| metadata JSON | 16 KiB | 400 `invalid_request` |

数量与容量统计包含 `uploading` 预留（`size_bytes` 在事务 #1 写入声明值），因此并发上传无法绕过限额。

#### 与 API 契约的对应

| 数据库状态 | API 行为 |
|---|---|
| 首次上传 → `uploading` → `ready` | `200 {artifact_id, status:"ready", duplicate:false}` |
| 同 id 同 sha256/大小，已 `ready` | `200 {..., duplicate:true}`，不写盘 |
| 同 id 不同 sha256/大小，已 `ready` | `409 conflict`（`reason=checksum_mismatch`） |
| 同 id 正在 `uploading` 且未超时 | `409 conflict`（`reason=upload_in_progress`） |
| 同 id，之前 `failed` 或超时 `uploading` | 允许重试：重置为 `uploading` 重新走流程 |
| `GET .../download` 遇到 `uploading`/`failed` | `404 artifact_not_found`（不区分，避免暴露内部状态） |
| `GET .../download` 遇到 `ready` | `200`，支持 `Range` |

字段级契约见 `api-design.md` 4.12。

- 主键由 Worker 生成并随上传提交：这是上传幂等的天然实现（重复上传同一 `id` 直接返回已有记录）。
- 同一 `artifact_type` 在一轮内允许多条（例如多次测试），取最新一条用 `created_at DESC`。
- 本阶段表结构未变，**没有新增 Migration**。
### 2.11 task_approvals

```sql
CREATE TABLE task_approvals (
  id            TEXT PRIMARY KEY,
  task_id       TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  execution_id  TEXT NOT NULL REFERENCES task_executions(id) ON DELETE CASCADE,
  action        TEXT NOT NULL,
  description   TEXT NOT NULL DEFAULT '',
  risk_level    TEXT NOT NULL DEFAULT 'medium'
                CHECK (risk_level IN ('low','medium','high')),
  status        TEXT NOT NULL DEFAULT 'pending'
                CHECK (status IN ('pending','approved','rejected','expired','cancelled')),
  source        TEXT NOT NULL DEFAULT 'opencode_permission'
                CHECK (source IN ('opencode_permission','worker_scanner','hub')),
  -- 幂等：同一 execution 内，同一个 OpenCode permission request 只能有一条审批
  external_request_id TEXT NOT NULL DEFAULT '',
  requested_by  TEXT NOT NULL DEFAULT '',
  decided_by    TEXT NOT NULL DEFAULT '',
  decision_note TEXT NOT NULL DEFAULT '',
  decided_at    TEXT,
  delivered_at  TEXT,                            -- Worker 取走结论的时刻
  reply_confirmed_at TEXT,                       -- Worker 确认已回复 OpenCode 的时刻
  reply_status  TEXT NOT NULL DEFAULT ''
                CHECK (reply_status IN ('','once','reject','unknown')),
  expires_at    TEXT NOT NULL,
  created_at    TEXT NOT NULL,
  updated_at    TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_task_approvals_external
  ON task_approvals (execution_id, external_request_id)
  WHERE external_request_id != '';
CREATE INDEX ix_task_approvals_pending ON task_approvals (status, created_at DESC)
  WHERE status = 'pending';
CREATE INDEX ix_task_approvals_execution ON task_approvals (execution_id, created_at DESC);
```

设计说明：

- **审批状态机**：`pending → approved / rejected / expired / cancelled`，四个终态都不可再转。
- `ux_task_approvals_external` 解决「同一个 OpenCode permission request 重复创建审批」：Worker 重试上报时命中唯一约束，返回已有记录而不是新建第二条。
- `delivered_at` / `reply_confirmed_at` / `reply_status` 是「决策必须真正送达 OpenCode」的证据链。只有 `reply_confirmed_at` 非空，才算真正回复过。
- 审批必须挂 `execution_id`：上一轮的审批结论不能用于本轮。
- `expires_at` NOT NULL：审批必须有超时，否则 Worker 会永远等。

### 2.12 service_tokens（远程 MCP 预留）

```sql
CREATE TABLE service_tokens (
  id           TEXT PRIMARY KEY,
  name         TEXT NOT NULL,
  token_hash   TEXT NOT NULL,
  scopes_json  TEXT NOT NULL DEFAULT '[]',
  status       TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','revoked')),
  last_used_at TEXT,
  expires_at   TEXT,
  created_at   TEXT NOT NULL,
  updated_at   TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_service_tokens_hash ON service_tokens (token_hash);
CREATE UNIQUE INDEX ux_service_tokens_name ON service_tokens (name);
```

### 2.13 audit_events

```sql
CREATE TABLE audit_events (
  id           TEXT PRIMARY KEY,
  seq          INTEGER NOT NULL,
  action       TEXT NOT NULL,
  actor        TEXT NOT NULL,                    -- user:local / agent:<id> / service:<id> / system
  target_type  TEXT NOT NULL,
  target_id    TEXT NOT NULL DEFAULT '',
  task_id      TEXT NOT NULL DEFAULT '',         -- 便于按任务回溯，无外键
  execution_id TEXT NOT NULL DEFAULT '',
  details_json TEXT NOT NULL DEFAULT '{}',
  request_id   TEXT NOT NULL DEFAULT '',
  created_at   TEXT NOT NULL
);

CREATE INDEX ix_audit_created ON audit_events (created_at DESC, seq DESC);
CREATE INDEX ix_audit_task ON audit_events (task_id, created_at DESC);
CREATE INDEX ix_audit_execution ON audit_events (execution_id, created_at DESC);
CREATE INDEX ix_audit_action ON audit_events (action, created_at DESC);
```

- **append-only**：不提供 UPDATE / DELETE。
- **不与任务级联删除**：`task_id` / `execution_id` 是裸字符串，任务删除后审计仍在。这是审计可用于事故追溯的前提。

### 2.14 hub_settings

```sql
CREATE TABLE hub_settings (
  key        TEXT PRIMARY KEY,
  value      TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
```

| key | 默认 | 范围 |
|---|---|---|
| `lease_seconds` | 300 | 60–1800 |
| `task_timeout_seconds` | 1800 | 60–7200 |
| `log_retention_days` | 30 | 1–365 |
| `cancel_grace_seconds` | 60 | 10–600 |
| `heartbeat_interval_seconds` | 10 | 5–60 |
| `approval_timeout_seconds` | 600 | 60–3600 |
| `lease_sweep_interval_seconds` | 30 | 5–300 |

`allowed_roots` **不在**本表：启动级安全边界，唯一权威是 `configs/hub.json`。

## 3. 关系图

```text
projects 1 ──── n tasks 1 ──── n task_executions 1 ──── n task_steps
                    │                    │        ├──── n task_logs
                    │                    │        ├──── n task_commands
                    │                    │        ├──── n task_artifacts
                    │                    │        └──── n task_approvals
                    │                    │
                    └── current_execution_id ──► task_executions.id（展示用，无外键）

agents 1 ──── n task_executions (agent_id)
agents 1 ──── n tasks (agent_id, 可空)
enrollment_tokens 1 ──── n enrollment_usages n ──── 1 agents
audit_events ──► 独立，task_id / execution_id 为裸字符串
service_tokens ──► 独立
```

级联规则逐项说明（不统一，各有理由）：

| 关系 | 规则 | 理由 |
|---|---|---|
| tasks → task_executions | `CASCADE` | 轮次是任务的一部分 |
| task_executions → steps/logs/commands/artifacts/approvals | `CASCADE` | 过程数据属于某一轮 |
| projects → tasks | `RESTRICT` | 项目只归档不删，历史必须保住 |
| agents → tasks | `SET NULL` | Agent 可删，任务历史保留 |
| audit_events | 无外键 | 目标删除后审计仍须可查 |
| tasks.current_execution_id | 无外键 | 避免写入顺序耦合；孤儿值可接受（展示用） |
| agents.current_task_id / current_execution_id | 无外键 | 同上 |

## 4. 迁移

`database/migrations/` 下 Goose 格式，嵌入二进制后在启动时执行。

```sql
-- +goose Up
CREATE TABLE task_executions (...);
-- +goose Down
DROP TABLE task_executions;
```

- 每个迁移必须能 Down，Down 后与执行前状态一致。
- 迁移在事务内执行（Goose 默认），失败整体回滚。
- 只新增文件，不改已提交的迁移。

### 4.1 第二阶段目标迁移清单

| 版本 | 文件 | 内容 |
|---|---|---|
| 1 | `00001_init.sql`（**需重写**） | 见 4.2 |
| 2 | `00002_settings_seed.sql`（**需更新**） | 补 `approval_timeout_seconds`、`lease_sweep_interval_seconds` |
| 3 | `00003_task_executions.sql` | `task_executions` 表与索引 |
| 4 | `00004_execution_scoped_children.sql` | steps/logs/commands/artifacts 增加 `execution_id`，唯一约束改为 `(execution_id, seq)` |
| 5 | `00005_approvals_execution.sql` | 审批状态机、`execution_id`、`external_request_id`、回复确认字段 |
| 6 | `00006_enrollment.sql` | `enrollment_tokens`、`enrollment_usages` |
| 7 | `00007_audit_events.sql` | 审计表 |
| 8 | `00008_service_tokens.sql` | 远程 MCP 凭据表 |
| 9 | `00009_projects_root_key.sql` | `root_path_key`、`git_root`、`verified_at` |
| 10 | `00010_index_tuning.sql` | 部分索引与复合游标索引 |

> 上表是早期规划版本，实际序号以 `database/migrations/` 为准。当前已应用：`00001_init.sql`、`00002_settings_seed.sql`、`00003_worker_identity.sql`、`00004_worker_report_idempotency.sql`。

### 4.2 关于 `00001_init.sql`

当前仓库里的 `00001_init.sql` 是第一阶段产物，**尚未在任何环境执行过**（只有临时测试库用过）。它包含本轮要删除的东西：

- `tasks.claim_token`
- `tasks.lease_expires_at`
- `agents.current_task_id` 上的外键

正确处理：**在第二阶段开始前直接重写 `00001_init.sql`**，而不是追加「修正迁移」。理由：一个从未在任何真实环境跑过的迁移，追加修正只会让第一个迁移变成没人读得懂的历史包袱。这条例外只适用于「从未执行过」的迁移，已执行的迁移永远只能追加。

> 本轮（第二轮设计修订）**不改迁移文件**，等待人工审查通过后与代码一起改。

## 5. 数据量与保留策略

| 表 | 日增（估） | 年增 | 保留 |
|---|---|---|---|
| tasks | 10–50 | ~1 万 | 永久 |
| task_executions | 15–80 | ~2 万 | 永久（重要审计线索） |
| task_logs | 2k–2万 | 数百万行 | 30 天（可配） |
| task_commands | 200–2k | 数十万 | 与任务同寿命 |
| task_artifacts | 50–200 | 数万 | 大文件随任务清理 |
| audit_events | 100–500 | 十万级 | 不删（按月归档，见路线图） |

日志清理只删 `task_logs`，不删 `task_executions`：轮次本身是「这个任务被尝试过几次、每次结果如何」的核心事实，比日志更重要。

## 6. 查询模式与索引对应

| 查询 | 索引 |
|---|---|
| 领取：`status='pending' ORDER BY priority DESC, created_at ASC, id ASC` | `ix_tasks_queue`（部分） |
| 租约清理：`status='active' AND lease_expires_at < ?` | `ix_task_executions_active`（部分） |
| 待验收：`status='review' ORDER BY updated_at DESC` | `ix_tasks_review`（部分） |
| 增量同步：`(updated_at, id) > (?, ?) ORDER BY updated_at, id` | `ix_tasks_updated` |
| 项目下任务：`project_id=? ORDER BY created_at DESC, id DESC` | `ix_tasks_project` |
| Agent 当前轮次：`agent_id=? AND status='active'` | `ix_task_executions_agent` |
| 某任务所有轮次：`task_id=? ORDER BY created_at DESC` | `ix_task_executions_task` |
| 某轮日志：`execution_id=? AND seq > ? ORDER BY seq` | `ux_task_logs_execution_seq` |
| 某轮命令：`execution_id=? ORDER BY command_seq` | `ux_task_commands_execution_seq` |
| 被拒命令：`execution_id=? AND decision IN (...)` | `ix_task_commands_denied`（部分） |
| 待审批：`status='pending'` | `ix_task_approvals_pending`（部分） |
| Token 认证：`token_hash=?` | `ux_agents_token`（部分唯一） |
| 配对校验：`token_hash=?` | `ux_enrollment_token_hash` |
| Dashboard 计数 | 全表扫（1 万行无压力） |

## 7. 一致性语义（增量查询）

`(updated_at, id)` 复合游标，明确接受**最终一致性**，不做人工时间补丁。

### 7.1 游标定义

```text
cursor = base64url( updated_at + "|" + id )
```

查询：

```sql
SELECT * FROM tasks
 WHERE (:has_cursor = 0)
    OR (updated_at > :t)
    OR (updated_at = :t AND id > :i)
 ORDER BY updated_at ASC, id ASC
 LIMIT :limit + 1;
```

### 7.2 为什么不用单一 `updated_at`

单一时间戳有三类问题：

1. **同毫秒多条**：`updated_at > ?` 会漏掉与游标同毫秒的其余记录。
2. **补丁治标**：给 `updated_at` 人为 +1ms 只是把冲突推到下一个批次，并且在批量更新时会放大成「时间戳越走越远」，与真实时间脱钩。
3. **不可预测的重复**：即使补丁，并发写入仍可能让一条记录同时出现在两页。

复合游标把「同一时刻的多条记录」用 `id` 排序消歧，不需要篡改时间。

### 7.3 并发更新导致的记录移动（必须承认）

| 情形 | 结果 | 处理 |
|---|---|---|
| 记录在游标**之后**被更新 | 游标推进后仍会遇到它（可能重复出现） | 客户端按 `id` 覆盖写，幂等 |
| 记录在游标**之前**被更新 | 本轮扫描不会再见到它 | **靠 WS 事件补齐**；若 WS 也断，则下次全量重扫 |
| 记录被删除 | 不会再出现 | 客户端按 `has_more` 正常结束，删除由 WS 通知 |

结论：**分页不是一致性快照**，它只是「按时间渐进拉取」。真正的实时性由 WebSocket 提供，最终一致性由「重连时重新 snapshot」保证。

UI 侧要求：不要用分页结果做「唯一的真相」，任何时刻以最新一条全量快照为准。

### 7.4 `has_more` 与 `next_cursor`

- 多取一条（`LIMIT :limit+1`）判断 `has_more`，避免额外 `COUNT`。
- `next_cursor` 取本页最后一条的 `(updated_at, id)`；`has_more=false` 时为 `null`。
- 不再默认返回 `total`：复合游标下精确 `total` 需要额外全表扫描。需要时显式传 `count=true`（仅用于筛选项计数）。
