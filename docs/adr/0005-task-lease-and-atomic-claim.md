# ADR-0005：租约 + 原子领取保证幂等

- 状态：已接受
- 日期：2026-12-08
- 决策者：项目所有者

## 背景

任务只能被一个 Worker 执行。但 Worker 会崩、会卡死、会被强杀，Hub 无法可靠感知「它到底还在不在干活」。

常见的错误做法是先查再改：

```text
rows := SELECT * FROM tasks WHERE status='pending' LIMIT 1
if len(rows) > 0 { UPDATE tasks SET status='claimed' WHERE id=? }
```

两个 Worker 同时执行，都查到了同一行，都以为自己领到了。这是经典的 check-then-act 竞态。

## 决策

三件事一起做：

### 1. 单条 SQL 完成「选 + 改」，且整体在一个事务内

```sql
BEGIN IMMEDIATE
  UPDATE tasks
     SET status='claimed', agent_id=?, claim_token=?,
         claimed_at=?, lease_expires_at=?,
         attempt_count=attempt_count+1, updated_at=?
   WHERE id = (
     SELECT id FROM tasks
      WHERE status='pending' AND cancel_requested=0
      ORDER BY priority DESC, created_at ASC LIMIT 1
   )
   AND status='pending'
   RETURNING ...;
  -- 同一事务内：写首步、校验模型能力、更新 agent.current_task_id
COMMIT
```

SQLite 的单条 UPDATE 是原子的。两个并发请求只有一个能改到目标行，另一个拿到 0 行 → 返回「无任务」。

`BEGIN IMMEDIATE` 与「校验后写」放在同一事务里的必要性：领取不只是改一个字段，还要写 `task_steps` 首步、校验模型能力。只用一条 UPDATE 会留下「状态改了但步骤没写」的半成品。

### 2. 租约（lease）

领取时写入 `lease_expires_at = now + lease_seconds`（默认 300s）。

- Worker 通过**心跳续租**：心跳携带 `current_task_id` **与 `claim_token`**，Hub 校验归属与凭据后刷新租约。
- 心跳停止超过租约时长 → sweep 把任务放回队列。
- 旧 Worker 如果之后醒过来上报结果，`claim_token` 不匹配 → 409，结果被丢弃并记审计。

**心跳必须带 claim_token**（原设计只带 `current_task_id`）：续期是写操作，只凭任务 ID 无法区分「同一个 Worker 的旧进程」与「已被回收后重新领取的新持有者」。不带凭据的续期等于允许任意进程无限延长一个它已无权执行的任务。

### 3. claim_token

每次领取生成新 token（`ct_` + 随机）。所有状态/日志/步骤/产物/命令上报都必须带。Hub 校验「任务的当前 claim_token == 请求里的」才处理。

作用：**区分「当前合法执行者」与「上一个已被回收的执行者」**。

### 4. 取消优先于重排

租约清理遇到 `cancel_requested=1` 时必须置 `cancelled`，不能回 `pending`。

原设计的清理逻辑只有「过期 → 回 pending」一条路径，会让「用户已取消」的任务被回收逻辑复活并重新执行。这是必须显式处理的优先级问题。

### 5. attempt_count 只在领取时递增

不在失败时加、不在 release 时减。

理由：失败原因可能来自租约清理、取消、模型不可用等多种情况，混在一起计数会导致重试额度被非执行类原因消耗。「取消」不应该算作一次尝试。

## 后果

好的方面：

- 不需要分布式锁、不需要 Leader 选举。
- 强杀 Worker 后任务自动恢复，无需人工干预。
- 重复上报日志靠 `UNIQUE(task_id, seq)` + `INSERT OR IGNORE` 幂等。
- 取消语义明确，不会被回收逻辑架空。

代价：

- 任务最长会「卡」一个租约周期（默认 5 分钟）才恢复。可接受，租约时长可配。
- 清理任务**不能杀进程**（它不知道 Worker 在哪）。杀进程的责任在 Worker 侧：下次心跳收到 `abandon_task_ids` 时自杀子进程。这意味着「Worker 完全死掉」与「Worker 假活」需要不同的兜底——后者靠 `task_timeout_seconds`。
- 心跳与续租合并到同一个请求，避免多一次往返。

## 被否决的方案

- **数据库行锁 + 事务保持**：Worker 执行几分钟，事务不能开那么久（会阻塞所有写）。
- **Redis 分布式锁**：单机不需要，且引入外部依赖。
- **乐观锁版本号 + 重试**：能防并发但不能解决「Worker 死后任务永久卡住」，仍需租约。既然要租约，就一起做。
- **心跳只带 current_task_id**：无法区分旧进程与新持有者，旧进程可以无限续租。
- **失败时递加 attempt_count**：取消、模型不可用等非执行失败会消耗重试额度，语义混乱。
