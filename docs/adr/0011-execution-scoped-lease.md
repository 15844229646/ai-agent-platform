# ADR-0011：引入 execution_id，claim_token 改为只存哈希

- 状态：已接受（**废弃 ADR-0010**）
- 日期：2026-12-08
- 决策者：项目所有者
- 关联：ADR-0005（租约 + 原子领取）、ADR-0010（已被本 ADR 废弃）

## 背景

ADR-0010 决定「`claim_token` 明文入库」，理由是校验必须参与 SQL 条件比较；若存哈希，就只能「先读出来再在 Go 里比较」，回到 check-then-act，破坏原子性。

这个推理在当时是对的，但它建立在一个隐含前提上：**任务的当前凭据存在 `tasks` 表里**。在那种表结构下，唯一能定位并校验凭据的键是 `task_id`，而 `task_id` 不携带任何凭据信息，所以必须靠明文 token 做条件。

第二轮 API 审查暴露了这个前提本身有问题：`tasks` 上只有一组 `claim_token` / `lease_expires_at`，但一个任务会被执行多次（reject 重做、租约回收后重领、取消后重试）。**也就是「多次执行共享一组凭据字段」**，这是数据建模错误，不只是存储安全问题。

具体表现：

1. 第二轮执行时，`claim_token` 被覆盖，第一轮的凭据消失，无法回答「第一轮是谁跑的、用了什么 token」。
2. `UNIQUE(task_id, seq)` 让第二轮日志的 `seq=1` 与第一轮冲突（或被忽略），历史被静默丢弃。
3. `task_steps` 的 `step_index=0` 同样冲突。
4. 审计只能看到「当前 token」，追溯不了历史轮次。

## 决策

### 1. 引入 `task_executions` 表

每次成功领取创建一个 execution 行（UUIDv7），携带该轮的：

- `claim_token_hash`（**只存 SHA-256**）
- `lease_expires_at` / `heartbeat_at`
- `attempt_no`（与 `tasks.attempt_count` 一一对应）
- `status`（`active` / `ended`）+ `outcome`

### 2. 所有执行过程数据改为按 execution 隔离

| 表 | 唯一约束 |
|---|---|
| `task_steps` | `UNIQUE(execution_id, step_index)` |
| `task_logs` | `UNIQUE(execution_id, seq)` |
| `task_commands` | `UNIQUE(execution_id, command_seq)` |
| `task_artifacts` | 主键即 `artifact_id`（客户端生成，幂等） |
| `task_approvals` | `UNIQUE(execution_id, external_request_id)` |

### 3. `tasks` 表移除 `claim_token` 与 `lease_expires_at`

租约与凭据的唯一权威在 execution 行。

### 4. claim_token 只存哈希（废弃 ADR-0010）

```sql
UPDATE task_executions
   SET lease_expires_at = ?
 WHERE id = ?                    -- execution_id 是原子定位键
   AND claim_token_hash = ?      -- 哈希参与条件比较
   AND status = 'active'
   AND lease_expires_at > ?
```

因为 `execution_id` 本身就是唯一行定位键，凭据只需作为**附加条件**参与 `WHERE`。哈希值同样是可比较的字节串，原子性完全保留。

## 为什么这确实解决了原子性问题（消除 ADR-0010 的顾虑）

ADR-0010 担心的是「必须先读出来才能比哈希」。但在新结构下：

- 定位：`WHERE id = :execution_id`（唯一索引，直接命中）
- 校验凭据：`AND claim_token_hash = :hash`（同一个 `WHERE` 子句）
- 更新：同一条 `UPDATE`

**整个「校验 + 更新」是单条 SQL**，不存在 check-then-act。ADR-0010 的顾虑在新表结构下不成立。

补充：`claim_token_hash` 上还有唯一索引 `ux_task_executions_claim`，防止随机数碰撞产生两个可用凭据。

## 后果

好的方面：

- 明文凭据不再入库，符合「凭据只存哈希」的通用原则，ADR-0010 的破例被消除。
- 多轮执行的历史完整保留：每轮的日志、步骤、命令、产物、审批各自独立。
- 修掉三个真实 bug：`UNIQUE(task_id, seq)` 冲突、`step_index` 冲突、租约字段被覆盖。
- 迟到上报可以被精确拒绝（`execution_ended`），而不是靠「token 不匹配」这种间接判断。
- 审计可以按轮次追溯。

代价：

- 表结构变复杂，多一张表与三个 `execution_id` 外键。
- 所有执行类接口都要带 `execution_id`（这是必要的成本）。
- 查询「任务当前轮次」需要 join 或读冗余的 `tasks.current_execution_id`。
- 状态机更严格：进入 `review` / 终态时必须先结束 execution，否则不变式被破坏。

## 被否决的方案

- **保留 `tasks.claim_token` 明文（ADR-0010 原样）**：不解决多轮冲突，且明文入库。已被本轮推翻。
- **在 tasks 上存 `claim_token_hash` 但仍不建 execution 表**：
  - 日志/步骤/命令的唯一约束仍是 `(task_id, ...)`，第二轮照样冲突。
  - 租约仍只有一组，无法表达「这一轮在哪一轮结束」。
  - 只换了凭据存储方式，治标不治本。
- **用「任务状态 + token 前缀」做隔离**：需要人为构造唯一键，脆弱且难查。
- **每轮建一张日志表**：动态表名，迁移与查询都会失控。绝不这样做。
- **把 execution 信息塞进 JSON 字段**：无法建索引、无法加外键、无法用 SQL 校验，等于放弃数据库能力。

## 对既有 ADR 的影响

- **ADR-0010 标记为已废弃**，其「claim_token 明文入库」的结论不再适用。保留原文以便理解当时的推理过程。
- ADR-0005（租约 + 原子领取）的结论仍成立，但实现细节更新：租约与凭据移到 execution 行上。
- ADR-0009（配对 + 双执行模式）不受影响。

## 备注

这次修订的教训值得记录：ADR-0010 的推理没有错，但它分析的是「给定表结构下如何保证原子性」，而没有质疑表结构本身是否支持多轮执行。**当一条安全原则需要「破例」时，先回头检查数据模型是否错了，往往比在存储层做妥协更划算。**
