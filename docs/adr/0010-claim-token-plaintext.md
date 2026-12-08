# ADR-0010：claim_token 明文入库，其余凭据只存哈希

- 状态：**已废弃（2026-12-08，由 [ADR-0011](0011-execution-scoped-lease.md) 取代）**
- 日期：2026-12-08
- 决策者：项目所有者
- 关联：ADR-0005（租约 + 原子领取）

> **废弃说明**
> 本 ADR 的推理过程是正确的，但它默认了一个错误前提：租约与凭据存放在 `tasks` 表上。
> 那个表结构无法表达「同一任务被执行多轮」，导致日志/步骤的唯一约束冲突、租约字段被覆盖。
> ADR-0011 引入 `task_executions` 表后，「定位行」的键变成 `execution_id`，
> 凭据哈希可以作为附加条件参与同一条 `UPDATE`，原子性完全保留，明文入库的破例不再需要。
> 保留原文以便理解当时的权衡。

## 背景

一般原则是「凭据只存哈希」。但任务租约的 `claim_token` 如果也存哈希，会产生一个具体问题：

```sql
-- 存哈希时，校验必须这样写：
SELECT id FROM tasks WHERE id = ? AND claim_token_hash = sha256(?)
-- SQLite 没有内置 SHA-256，无法在 SQL 里比较
-- 只能先把行读出来，在 Go 里比对哈希
```

于是「校验 claim_token」不再是数据库层的一个条件，而是「读出来 + 内存比较 + 再写」三步。这直接破坏了原子性：

```text
T1: SELECT ... WHERE id=?
T2: (另一个 Worker 在同一时刻领取了该任务，写了新 claim_token)
T1: 内存比对通过（用的是旧值）→ UPDATE 任务状态
结果：旧 Worker 成功写入了不属于它的状态
```

这正是 ADR-0005 想要避免的竞态，回到了 check-then-act。

## 决策

**`claim_token` 以明文存 `tasks.claim_token`**，其余凭据（Agent Token、Enrollment Token、MCP Token）一律只存 SHA-256。

配套约束：

1. `claim_token` 的生命周期与租约绑定（默认 5 分钟），任务进入终态时置 NULL。
2. 它不能单独构成认证：完成任何状态转换还需要有效的 Agent Token（`Authorization: Bearer`）。两者是 AND 关系。
3. 日志与 API 响应中对 `ct_` 前缀做脱敏（`ct_***`）。
4. 每次领取生成全新的随机 Token，不复用。
5. 校验通过 `WHERE claim_token = ?` 参与 SQL 条件，保证「校验 + 更新」是同一语句的原子操作。

## 后果

好的方面：

- 租约校验保持原子性：
  ```sql
  UPDATE tasks SET status=?, ...
   WHERE id=? AND claim_token=? AND lease_expires_at > ? AND status=?
  ```
  一行 SQL 完成「验凭据 + 验租约 + 验状态机 + 更新」，没有 check-then-act 窗口。
- 泄漏影响有限：单靠 `claim_token` 无法认证（仍需 Agent Token），且 5 分钟后自动失效。

代价：

- 数据库文件被读到时（T5），攻击者能看到某个任务的 `claim_token`。但要用它，还需要一个有效的 `agent_id + agent_token`，而后者只存哈希。所以这条泄漏路径的实际价值很低。
- 违反「凭据只存哈希」的一般原则。这条破例必须显式记录，否则将来的审查会反复提出同样的问题。

## 被否决的方案

- **claim_token 存哈希**：破坏原子性，回到 check-then-act。见上。
- **claim_token 不入库，只放内存**：Hub 重启后所有租约失去凭据，进行中的任务全部无法上报结果，等于每次重启都丢弃正在进行的工作。
- **用 JWT 代替随机 Token**：需要密钥管理、过期校验、时钟依赖，而收益只是「不用查库」——而这里本来就要查库（要更新任务状态）。为一个本来就要访问数据库的操作引入签名机制，是纯粹的复杂度增加。
- **把租约逻辑搬到内存（如 map）**：Hub 重启即丢，且无法与数据库事务一致。

## 备注

如果将来引入多 Hub 实例（V0.1 明确不做），这个决策需要重新审视：明文 Token 在多实例间传递会扩大泄漏面，届时可能需要改为「哈希 + 乐观锁版本号」的组合来同时满足原子性与不可逆存储。
