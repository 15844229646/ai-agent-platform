# 第三轮设计审查报告

> 审查轮次：第三轮
> 日期：2026-12-08
> 范围：设计文档（不含业务代码、Goose SQL、数据库迁移、部署）
> 依据：ChatGPT 对 Gitee 公开仓库第二轮文档的审查意见

---

## 一、本轮审查结论

**四个重点问题全部成立，其中两个是真实缺陷、两个是有效加固。**

| # | 问题 | 是否真实存在 | 严重程度 | 处理 |
|---|---|---|---|---|
| 1 | SQLite 连接池与 WAL 并发设计矛盾 | ✅ **真实缺陷** | **高**（性能损失 5.5 倍，且会导致死锁） | 已修正 |
| 2 | active execution 缺唯一约束 | ✅ **真实缺陷** | **高**（不变式无数据库保证） | 已修正 |
| 3 | Artifact 上传缺状态机 | ✅ 真实缺失 | 中（崩溃后无法恢复） | 已补全 |
| 4 | Approval 与 Worker 释放竞态 | ✅ **真实缺陷** | **高**（可能批准到失效轮次） | 已补全 |

**结论：第二轮文档存在 2 个会直接影响正确性的设计缺陷（1、2），1 个会导致状态污染的设计缺陷（4），以及 1 个可靠性缺口（3）。本轮全部修订。**

**建议：完成本轮修订后可以进入 V0.1 第二阶段开发**，但需先完成 5 项实测（见第六节）。

---

## 二、四个重点问题的分析

### 2.1 问题一：SQLite 连接池与 WAL 并发设计矛盾

#### 问题是否真实

**真实，而且是自相矛盾的表述。**

第二轮 `database-design.md` 同时写了：

> - WAL：读写并发，Worker 写日志不阻塞控制台读。
> - 连接池 `MaxOpenConns=1`：SQLite 单写者，多连接只会互相等锁。

这两句直接冲突：连接池只有 1 个连接时，**所有** SQL（包括只读）都必须串行等待，WAL 的多读者能力完全用不上。代码 `internal/database/database.go:43` 确实是 `SetMaxOpenConns(1)`。

#### 实测数据（2026-12-08，modernc.org/sqlite v1.64.0）

| 场景 | `MaxOpenConns=1` | `MaxOpenConns=8` | 提升 |
|---|---|---|---|
| 长写事务期间的读延迟 | **252 ms** | **13.8 ms** | 18 倍 |
| 4 读 + 1 写的读吞吐 | 40,791 次/秒 | **224,842 次/秒** | 5.5 倍 |
| 5 写者并发 100 次写入 | 100 成功 / 0 失败 | 100 成功 / 0 失败 | 无差异 |
| `MaxOpenConns=16` 相比 8 | — | 223,223 次/秒 | **无额外收益** |

**关键发现**：并发写没有出现 `SQLITE_BUSY`，说明 `busy_timeout(5000)` 足够；性能瓶颈完全来自连接池而非 SQLite 本身。

#### 更严重的隐藏问题：事务内嵌套查询会死锁

实测发现一个 `MaxOpenConns=1` 必然触发、`MaxOpenConns=8` 只是推迟触发的问题：

| 场景：事务持有连接时，用 `db`（而非 `tx`）再发一条查询 | `MaxOpenConns=1` | `MaxOpenConns=8` |
|---|---|---|
| 结果 | **1.5 秒后 `context deadline exceeded`** | 16 ms 正常 |

而 `architecture.md` §5.1 的领取事务伪代码里正好有「事务内校验模型能力」这种跨 repository 调用。若实现时传了 `db` 而非 `tx`，在 `MaxOpenConns=1` 下**必然死锁**，在 8 连接下并发上来后也会死锁。

#### 修订内容

1. **连接池改为 8**：`SetMaxOpenConns(8)` / `SetMaxIdleConns(8)` / `SetConnMaxLifetime(0)`。
2. **明确定义 `busy_timeout`、PRAGMA 的连接级语义**：`journal_mode` 是数据库级（只需设一次），`busy_timeout` / `foreign_keys` / `synchronous` 是**连接级**（每个新连接都要设）。
3. **新增「事务内必须只用 `tx`」的编码铁律**，并在 `architecture.md` 补了 repository 方法签名示例与 code review 检查点。
4. **补充 WAL 的运维副作用**：备份必须三个文件一起、禁止放网络盘/云同步目录、`wal_autocheckpoint(1000)`。
5. **明确 SQLite 单写者的准确表述**：不是「不支持并发」，而是「同一时刻只有一个写事务」。

修改位置：`database-design.md` §1.1–1.4（新增 4 个小节）、`architecture.md` §5.1。

---

### 2.2 问题二：active execution 唯一性约束

#### 问题是否真实

**真实。这是一个「不变式只写在文档里、没有数据库保证」的典型缺陷。**

第二轮 `architecture.md` §4.4 写了 5 条不变式，第 1 条是「同一任务同一时刻最多一个 active execution」。但 `database-design.md` 里 `task_executions` 只有：

```sql
CREATE INDEX ix_task_executions_active ON task_executions (lease_expires_at)
  WHERE status = 'active';
CREATE UNIQUE INDEX ux_task_executions_attempt ON task_executions (task_id, attempt_no);
```

- `ix_task_executions_active` 是**普通索引**，不防重复。
- `ux_task_executions_attempt` 约束的是 `(task_id, attempt_no)`，两次不同 attempt_no 的 active 完全合法。

所以「最多一个 active」完全靠代码自觉。而结束 execution 的动作分散在 **5 条路径**上（release、lease 回收、cancel、review、审批拒绝），任何一条漏掉就会静默产生两个 active 轮次 → 两个 Worker 同时改同一份代码。

#### 方案验证

实测 partial unique index 完全可行（2026-12-08）：

| 操作 | 结果 |
|---|---|
| 插入第二个 `active` | ❌ `UNIQUE constraint failed: task_executions.task_id` |
| 把旧轮次置 `ended` 后再插入 | ✅ 成功 |
| 同一任务多个 `ended` 轮次共存 | ✅ 允许（**不影响多轮历史**） |
| 不同任务各自 `active` | ✅ 允许 |
| 事务内先结束后插入（模拟领取） | ✅ 成功 |

#### 与各流程的兼容性

| 流程 | 是否兼容 | 说明 |
|---|---|---|
| 领取事务 | ✅ | 领取前任务必须是 `pending`，此时无 active execution，插入不会冲突 |
| release | ✅ | 先 `EndExecution`（置 ended）再回 pending，不冲突 |
| lease 回收 | ✅ | 同上 |
| cancel | ✅ | 同上 |
| review | ✅ | 进 review 时结束 execution，之后无人再插 active |
| **多轮历史** | ✅ | 部分唯一索引只约束 `status='active'`，`ended` 的行不受限 |
| 重试（retry） | ✅ | retry 复制成**新任务**，新 task_id，独立计数 |

**唯一需要特殊处理的是「违反约束时怎么办」**，已在 `architecture.md` §4.5 新增专门小节：

- 触发约束说明代码有 bug（某条路径漏了 EndExecution）。
- **不回滚重试，不自动关掉旧 active**——旧 active 可能真有 Worker 在跑，自动关掉会造成「看不见的并发执行」。
- 记 `ERROR` + 审计 `execution.duplicate_active`，让任务留在原状态等人工排查。

#### 修订内容

1. 新增 `ux_task_executions_one_active` 部分唯一索引。
2. `architecture.md` §4.4 重写为「不变式 + 强制方式」对照表，明确哪些靠数据库、哪些靠状态机。
3. 新增 §4.5「冲突处理：违反唯一约束时怎么办」。

修改位置：`database-design.md` §2.6、`architecture.md` §4.4–4.5。

---

### 2.3 问题三：Artifact 上传可靠性

#### 问题是否真实

**真实缺失。** 第二轮 `task_artifacts` 表没有任何状态字段，只有 `file_path` 与 `content`。这意味着：

- 无法区分「文件正在写」与「文件已就绪」。
- Hub 崩溃后，库里有一条记录但文件可能是半个 → 读取时会读到损坏内容。
- 无法判断「记录存在但文件不存在」的情况。

第二轮 `api-design.md` 虽然描述了「写 .tmp → fsync → rename」的步骤，但没有落库的状态，所以崩溃后无从判断。

#### 修订内容

**数据库侧**（`database-design.md` §2.10 重写）：

新增字段：

| 字段 | 用途 |
|---|---|
| `status` | `uploading` / `ready` / `failed` |
| `sha256` | 客户端声明的期望值（用于幂等判定） |
| `stored_sha256` | Hub 实算值（用于完整性校验） |
| `error_message` | failed 的原因 |
| `upload_started_at` / `ready_at` | 崩溃清理与审计的时间锚点 |

新增索引：

```sql
CREATE INDEX ix_task_artifacts_ready ON task_artifacts (execution_id, artifact_type)
  WHERE status = 'ready';
CREATE INDEX ix_task_artifacts_uploading ON task_artifacts (upload_started_at)
  WHERE status = 'uploading';
```

**状态机**：

```text
INSERT(status=uploading) → 写 .tmp → fsync → rename → UPDATE(status=ready)
                                              ↓ 失败
                                        UPDATE(status=failed)
```

三条硬规则：

1. **只有 `ready` 可读**，`uploading`/`failed` 一律 404（不暴露内部状态）。
2. **`ready` 不可回退**。
3. **`failed` 可被同 `artifact_id` 重试**（重置为 uploading）。

**API 侧**（`api-design.md` §4.12 重写）：

- 明确的幂等/冲突矩阵（含 `upload_in_progress`、`checksum_mismatch` 两种新情形）。
- **写盘步骤与数据库事务的严格分离**：文件 IO 必须在事务外，因为 SQLite 单写者 + `busy_timeout(5000)`，把 fsync 放进事务会让所有写排队。
- 崩溃恢复规则：超时 `uploading` → `failed` → 清残留文件；**不自动转 ready**。
- 为什么 `.tmp` 必须与目标同目录（`os.Rename` 只在同文件系统内原子）。

#### 一个额外发现

第二轮设计里 `sha256` 只有一列。这导致无法区分「客户端发错了」和「Hub 存错了」。现在拆成 `sha256`（声明）与 `stored_sha256`（实算），两者不等即报 `checksum_mismatch`。

---

### 2.4 问题四：Approval 与 Worker 释放竞态

#### 问题是否真实

**真实，而且是最危险的一个。**

第二轮设计的审批流程有一个未处理的窗口：

```text
T+0    execution 被租约回收（E1 → ended）
T+1    清理任务还没来得及取消该轮的 pending 审批
T+2    用户点「批准」
       → 应用层看到审批仍 pending → 记成 approved
T+3    这个 approved 永远没有 Worker 来取（E1 已无持有者）
结果：  Hub 显示「已批准」，实际什么都没发生
```

第二轮 `api-design.md` 只写了「只能决策 `status='pending'` 的审批」，没有校验 execution 是否仍 active。

#### 必须成立的 6 条性质（审查意见原文）与本轮实现

| # | 性质 | 实现方式 |
|---|---|---|
| P1 | 审批严格绑定 `execution_id` | 外键 + 决策条件里校验 execution active |
| P2 | 旧 execution 不能影响新 execution | 所有上报（含 reply-confirm）都校验 `execution_id` 匹配；新轮次是新行，天然隔离 |
| P3 | 租约失效后旧 Worker 必须终止进程树 | Worker 止血逻辑（收到 409 / `abandon_task_ids` → 杀进程树 → 清队列 → 停手） |
| P4 | 已批准 ≠ 已执行 | `decided_at` / `delivered_at` / `reply_confirmed_at` 三段证据链；只有第三段非空才算真正送达 |
| P5 | 送达与确认具备幂等语义 | reply-confirm 用 `COALESCE`，首次写入胜出 |
| P6 | 取消/release/回收/决策并发时结果唯一 | 全部使用「带条件的单条 UPDATE」，条件的核心是 `execution.status='active'` |

#### 核心方案：把 execution 是否 active 写进决策的 SQL 条件

```sql
UPDATE task_approvals
   SET status = :decision, decided_at = :now, ...
 WHERE id = :approval_id
   AND status = 'pending'
   AND EXISTS (
         SELECT 1 FROM task_executions e
          WHERE e.id = task_approvals.execution_id
            AND e.task_id = :task_id
            AND e.status = 'active'
       );
```

`RowsAffected=0` → 409 + `details.reason` 区分三种原因（`already_decided` / `execution_ended` / `approval_expired`）。

#### 所有结束 execution 的路径必须同时取消该轮的 pending 审批

```sql
-- 与 EndExecution 在同一事务内
UPDATE task_approvals
   SET status = 'cancelled', decided_at = :now, decision_note = 'execution ended'
 WHERE execution_id = :execution_id AND status = 'pending';
```

这样消除了「execution 已结束但审批还 pending」的中间态，不需要靠清理任务兜底。

#### 完整时序验证

**场景 A：审批期间租约过期**

```text
T+30    Worker 崩溃（心跳停止）
T+310   sweep：E1 租约过期
          → E1.status='ended', outcome='abandoned'
          → E1 的 pending 审批 → 'cancelled'
          → 任务 → pending
T+320   用户点「批准」
          → 条件 UPDATE 命中 0 行（审批已 cancelled + E1 已 ended）
          → 409, reason="execution_ended"
          → 前端提示「该审批所属执行已结束」
T+330   新 Worker 领取 → E2，与 E1 完全隔离
```

**场景 B：批准成功但 Worker 已死**

```text
T+20   决策成功（E1 active，pending → approved）
T+310  E1 被回收 → 结束 execution
       审批已是 approved，不再被置 cancelled（只取消 pending 的）
       sweep 检查：approved 但 delivered_at 为空且 decided_at 已超时
       → 审计 approval.reply_unconfirmed
       → 任务 failed, error_code="approval_not_delivered"
```

这保证了 P4：「已批准」不会变成「已执行成功」。

#### 一条新增的不对称规则

本轮明确了一条此前隐含的规则：

| 动作 | 落在已结束轮次上 | 允许上报 |
|---|---|---|
| `reject` | 命令不执行，无实际影响 | ✅ 允许（记录这次拒绝） |
| `approved`（once） | **命令会真的执行** | ❌ 拒绝（409 execution_ended） |

安全方向的幂等要求比危险方向宽松。让拒绝被记录有助于审计；让批准落到失效轮次上等于制造一次不受管的执行。

#### 修订内容

1. `architecture.md` 新增 §5.3.1「审批 × 释放/回收/取消的竞态」（含完整时序图、统一处理表、幂等 SQL）。
2. `api-design.md` §4.10 重写：决策生效条件、响应矩阵、送达证据链、Worker reply-confirm 接口。
3. `api-design.md` §4.11 明确「结束 execution 必须同时取消 pending 审批」。
4. `security-design.md` §5.4 补「决策生效的硬条件」与不对称规则。
5. `agent-design.md` §9.3 补 reply-confirm 上报要求与「失租后不再 reply 批准」的规则；§11 补止血与审批的交互。

---

## 三、跨文档问题

### 3.1 检查结果总表

| # | 检查项 | 结果 | 处理 |
|---|---|---|---|
| 1 | API 是否定义数据库实际使用的所有字段 | ⚠️ 发现 2 处缺口 | 已补（artifact 的 status/sha256/stored_sha256；approval 的 execution_id 校验） |
| 2 | 状态机是否覆盖所有异常路径 | ✅ 已覆盖 | 无需改动 |
| 3 | execution 生命周期是否与租约一致 | ✅ 一致 | 新增唯一约束强化 |
| 4 | 所有执行数据是否携带 execution_id | ✅ 5 张子表全部携带 | 无需改动 |
| 5 | Worker 是否拥有项目文件唯一访问权 | ✅ 是 | 无需改动 |
| 6 | Hub 是否存在越权执行命令/读写项目目录 | ⚠️ **1 处矛盾** | 标记为待决策（未擅自统一） |
| 7 | MCP 是否绕过领域服务与权限校验 | ⚠️ **缺明确声明** | 已补 §8.2 |
| 8 | ADR 是否与最新设计冲突 | ✅ 无冲突 | 无需改动 |
| 9 | V0.1 与后续阶段边界是否一致 | ✅ 一致 | 无需改动 |

### 3.2 逐项说明

**检查 1：API 与数据库字段对应**

发现两处缺口：

| 缺口 | 说明 | 处理 |
|---|---|---|
| `task_artifacts` 的 `status` / `sha256` / `stored_sha256` | 数据库侧要新增，但 API 契约未定义 | 已在 `api-design.md` §4.12 定义完整响应字段与行为 |
| `task_approvals` 的 `execution_id` 校验 | 数据库有该外键，但 API 决策接口未声明会校验 execution active | 已在 §4.10 写明为决策生效的硬条件 |

**检查 6：Hub 越权描述（唯一未统一的真冲突）**

| 文档 | 说法 |
|---|---|
| `agent-design.md` §9.4 | 「由 Hub 初始化项目时写入 `opencode.jsonc`」 |
| `security-design.md` §2.1 | 明确列为**待决策的越界矛盾**，与「Hub 不碰项目目录」冲突 |

**本轮不改动**，因为它需要产品决策而非文档修订。已在下方「未决策项目」中列出。

**检查 7：MCP 绕过风险**

第二轮 `api-design.md` §8 只有工具映射表，没有写明「不绕过领域服务」。虽然 `security-design.md` 有约束，但 API 文档是 MCP 实现的直接依据，必须有明确声明。

已补 §8.2「三条不可绕过的约束」，并给出「不允许的写法」反例（MCP handler 直接写 SQL、MCP 直接执行项目命令）。

---

## 四、已修复项目

### 4.1 修改文件清单

| 文件 | 修改性质 | 主要变更 |
|---|---|---|
| `docs/database-design.md` | 重写 2 节 + 新增 4 小节 | 连接池配置（1.1–1.4）；`task_executions` 唯一约束；`task_artifacts` 状态机 |
| `docs/architecture.md` | 新增 1 节 + 重写 1 节 | §4.4 不变式与强制方式；§4.5 冲突处理；§5.1 事务纪律；§5.3.1 审批竞态（新增） |
| `docs/api-design.md` | 重写 2 节 + 新增 1 节 | §4.10 审批决策与送达；§4.11 release；§4.12 产物上传状态机；§8.2 MCP 约束（新增） |
| `docs/agent-design.md` | 重写 2 处 | §9.3 reply-confirm 与失租不 reply；§11 止血与审批交互 |
| `docs/security-design.md` | 重写 1 节 | §5.4 决策硬条件、审批状态机规则、不对称规则 |
| `docs/review-round-3.md` | **新增** | 本文件 |

### 4.2 关键新增内容汇总

**新增数据库约束**：

```sql
CREATE UNIQUE INDEX ux_task_executions_one_active
  ON task_executions (task_id) WHERE status = 'active';
```

**新增数据库字段**（`task_artifacts`）：`status`、`stored_sha256`、`error_message`、`upload_started_at`、`ready_at`。

**新增 API 端点**：

```http
POST /api/v1/worker/tasks/{id}/approvals/{approvalId}/reply-confirm
```

**新增错误码语义**（复用已有码 + details.reason）：

| 场景 | 码 + reason |
|---|---|
| 决策时 execution 已结束 | 409 `invalid_transition` / `execution_ended` |
| 决策时审批已关闭 | 409 `invalid_transition` / `approval_closed` |
| 产物同 id 不同内容 | 409 `conflict` / `checksum_mismatch` |
| 产物正在上传 | 409 `conflict` / `upload_in_progress` |

**新增编码铁律**：

- 事务内只用 `tx`，不用 `db`。
- 事件发布必须在 `Commit` 之后。
- 文件 IO 必须在数据库事务之外。

---

## 五、未决策项目

以下问题**本轮未解决**，需要人工决策。按优先级排列。

### 5.1 高优先级（阻塞实现）

| # | 问题 | 影响 | 建议 |
|---|---|---|---|
| 1 | `opencode.jsonc` 由 Hub 写还是 Worker 写 | 违反「Hub 不碰项目目录」原则 | **推荐方案 A**：Hub 返回模板文本，Worker 首次任务前写入并校验 |
| 2 | `opencode serve` 的项目目录绑定方式 | 无法保证 cwd = 项目根 | 需实测，见 6.1 |
| 3 | permission 事件里如何取 `external_request_id` | 审批幂等的前提 | 需抓真实事件样本 |
| 4 | 进程树终止是否留孤儿 | 资源泄漏、双写仓库 | 需实测 Job Object vs taskkill |
| 5 | 长任务 stdout 是否流式 | 实时日志体验 | 需实测 |

### 5.2 中优先级

| # | 问题 | 影响 | 建议 |
|---|---|---|---|
| 6 | `interactive` 模式是否进 V0.1 | 影响第三阶段范围 | 依赖上面第 2、3 项结果 |
| 7 | 产物全局容量超限时如何处理存量 | 可能阻塞正常任务 | 告警 + 拒绝新上传，不自动删 |
| 8 | 「目录真实存在」检查在 Hub 侧保留到什么程度 | 多机部署时无意义 | 保留但标注「尽力而为」 |

### 5.3 低优先级（可延后）

| # | 问题 | 影响 |
|---|---|---|
| 9 | 是否需要两轮 diff 对比功能 | 多轮任务可读性 |
| 10 | 审计表按月归档策略 | 库体积 |
| 11 | `task_commands.output_excerpt` 4KB 是否够 | 错误堆栈可能被截断 |

---

## 六、是否建议进入开发阶段

### 6.1 结论

**建议进入 V0.1 第二阶段（Hub 核心功能）开发，但必须先完成 5 项实测。**

### 6.2 理由

**可以开始的依据**：

1. 四个高严重度问题已全部修订。
2. 跨文档 9 项检查中，7 项通过、2 项已处理。
3. 连接池与唯一约束两处修正已**实测验证**（不是纯理论推导）。
4. 审批竞态的处理方案基于「带条件的单条 UPDATE」，这是 SQLite 下唯一可靠的线性化手段。

**必须先实测的 5 项**（全部与第三阶段相关，不阻塞第二阶段的数据库与 API 实现）：

| # | 实测项 | 为什么必须在写 Worker 之前做 | 预计耗时 |
|---|---|---|---|
| 1 | 进程树终止是否留孤儿（Job Object vs `taskkill /T /F`） | 决定 Worker 进程管理模块的整体结构 | 1 小时 |
| 2 | `opencode serve` 的项目目录绑定（cwd 问题） | 若无法指定目录，`interactive` 模式不可用 | 30 分钟 |
| 3 | permission 事件里 `requestID` 的形态 | 决定 `external_request_id` 怎么取 | 30 分钟 |
| 4 | 长任务 stdout 是否流式 | 决定用 `run` 子进程还是 `serve` 事件流 | 30 分钟 |
| 5 | 是否需要 `--standalone` | 避免连到桌面版后台服务 | 15 分钟 |

**建议的执行顺序**：

```text
1. 完成上述 5 项实测（约 2.5 小时），结论回写 agent-design.md §14
2. 开始第二阶段：数据库迁移 + execution 包 + 任务领取
3. 第二阶段验收通过后再进入第三阶段（Worker）
```

### 6.3 明确不建议现在做的事

| 不做 | 原因 |
|---|---|
| 直接开始第三阶段（Worker） | 阻塞项 1–5 未验证，可能白写 |
| 同时开多个阶段 | 状态机改动会连锁影响 4 份文档 |
| 先写 MCP | 第五阶段，且 `interactive` 模式未定 |

---

## 七、文档间是否还存在冲突

### 7.1 已消除的冲突

| 冲突 | 状态 |
|---|---|
| WAL 并发 vs `MaxOpenConns=1` | ✅ 已消除（改为 8） |
| 「不变式只写文档」vs「需要数据库保证」 | ✅ 已消除（加唯一索引） |
| 产物「有记录即存在」vs「崩溃后可能损坏」 | ✅ 已消除（加状态机） |
| 审批「已批准」vs「已执行」语义混用 | ✅ 已消除（三段证据链 + 不对称规则） |
| MCP 是否绕过领域服务（未明说） | ✅ 已消除（§8.2 明文约束） |

### 7.2 仍然存在的冲突

**唯一一处，且是刻意的**：

| # | 冲突 | 文档 A | 文档 B | 状态 |
|---|---|---|---|---|
| 1 | `opencode.jsonc` 由谁写入 | `agent-design.md` §9.4：Hub 写 | `security-design.md` §2.1：列为越界矛盾，待决策 | **未统一**，等产品决策 |

**为什么不统一**：这是产品职责边界问题，不是文档笔误。两种方案各有代价（Hub 写违反原则，Worker 写需要额外的模板传递机制），需要人决定。

### 7.3 设计与代码的预期不一致（非冲突）

这些是**已知且刻意**的实现滞后，不是文档缺陷：

| # | 文档说 | 代码实际 | 计划 |
|---|---|---|---|
| 1 | 表结构含 `task_executions` | 迁移仍是旧结构 | 审查通过后重写 `00001` |
| 2 | 连接池 8 + 事务纪律 | 代码仍是 `MaxOpenConns(1)` | 第二阶段修正 |
| 3 | 验收用 `/review/approve` | 前端仍调 `/approve` | 第四阶段同步 |
| 4 | MCP 依赖 v1.9.1 | `go.mod` 无此依赖 | 第五阶段引入 |
| 5 | Worker 有配对/心跳/领取 | 仅启动自检 | 第三阶段实现 |

**本轮严格未改动任何业务代码、迁移文件或数据库**，符合任务约束。

---

## 八、本轮修订的自查

| 约束 | 是否遵守 |
|---|---|
| 只改文档，不改业务代码 | ✅ 未触碰 `internal/`、`services/`、`workers/`、`apps/` |
| 不生成 Goose SQL | ✅ 只在文档中写目标结构，未创建迁移文件 |
| 不修改数据库 | ✅ 未执行任何 DDL/DML |
| 不部署 | ✅ |
| 不修改已废弃的 ADR | ✅ ADR-0010 原封不动 |
| 不删除原有设计内容 | ✅ 全部为新增或重写，保留了原有的推理与反例 |
| 不确定的标为待决策 | ✅ 见第五节 |
| 需要新 ADR 时说明原因 | ✅ 本轮**无需新 ADR**（见下） |

### 为什么本轮不需要新 ADR

四个修订都属于「在既有决策框架内修正实现细节」，没有推翻任何已确认的技术选型：

| 修订 | 为什么不算新决策 |
|---|---|
| 连接池 1 → 8 | ADR-0003 已确认 SQLite + modernc；连接池大小是实现参数，不是架构选择 |
| 加唯一索引 | ADR-0011 已确认 execution 模型；约束只是把既有不变式落到数据库 |
| 产物状态机 | ADR-0002 已确认 Hub 只写自己的 `data/`；状态字段是实现细节 |
| 审批竞态 | ADR-0005/0011 已确认租约与 execution 模型；竞态处理是它们的直接推论 |

**若将来决定「Hub 写 `opencode.jsonc`」（违反 ADR-0002 的边界），则必须写新 ADR。** 这是唯一可能的触发器。

---

## 九、第三轮收尾（最终修订）

> 本节由 ChatGPT 对第三轮报告的复审意见驱动。
> 完成时间：2026-12-08
> 范围：仍只改文档；未动业务代码、迁移、数据库、部署。

### 9.1 问题一：`opencode.jsonc` 归属已定案

**已按审查意见采用「Hub 提供受控模板，Worker 负责写入」方案，Hub 永不访问项目工作目录。**

这消除了第二轮留下的唯一真冲突（`agent-design.md` §9.4 说 Hub 写 vs `security-design.md` §2.1 说这是越界）。

#### 六条特别规定与落地位置

| # | 规定 | 落地位置 |
|---|---|---|
| 1 | 默认不得覆盖已有 `opencode.jsonc` | `api-design.md` §2.1.1 写入流程第 3 条；`agent-design.md` §9.4 |
| 2 | 已存在时返回配置冲突或要求明确授权 | `status=conflict` + `error_code=config_conflict`；仅在显式授权时 `status=updated` |
| 3 | Worker 写入前校验路径与配置内容 | 路径：单层文件名、拒 `..`/分隔符/绝对路径；内容：SHA-256 + JSON(C) + `permissions` + **密钥扫描** |
| 4 | 写入采用临时文件 + 原子替换 | `.tmp` 同目录 → `fsync` → `os.Rename` |
| 5 | 写入结果由 Worker 上报 Hub | `POST /worker/projects/{id}/opencode-config/report` |
| 6 | 配置中的密钥不得写入任务日志或审计日志 | 模板本身不含密钥；审计只记 `content_sha256` + `status` |

#### 新增的两个 API

```http
GET  /api/v1/projects/{id}/opencode-config
     → {template_version, content, content_sha256, target_path, notes}

POST /api/v1/worker/projects/{id}/opencode-config/report
     ← {template_version, content_sha256, status, backup_path, error_code, error_message}
```

`status` 取值：`created` / `updated` / `unchanged` / `conflict` / `failed`
`error_code` 取值：`hash_mismatch` / `invalid_content` / `secret_detected` / `path_rejected` / `write_failed` / `config_conflict`

#### 设计理由（为什么不让 Hub 写）

| 原因 | 说明 |
|---|---|
| 违反 ADR-0002 | 「Hub 不碰项目目录」是第一原则，写配置会打破它 |
| 权限模型失效 | Hub 能写一个文件 ≈ 能写任意文件，只差一次路径校验疏漏 |
| Hub 看不到真实文件系统 | 只有 Worker 能做 junction 校验、能感知文件被占用 |
| 「默认不覆盖」防的是静默削弱规则 | 用户手工加的 deny 规则不会被一次部署悄悄冲掉 |

### 9.2 问题二：active execution 唯一索引复核

**审查要求核实 `status` 的实际枚举值，不假设所有活动状态都叫 `active`。核实结果如下。**

#### 枚举值确认

```sql
-- task_executions.status：只有两个值
status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','ended'))
```

必须与 `tasks.status` 区分：

| 表 | 取值 | 含义 |
|---|---|---|
| `task_executions.status` | `active` / `ended` | 这一轮是否还开着 |
| `tasks.status` | `pending` / `claimed` / `running` / `waiting_approval` / `review` / `completed` / `failed` / `cancelled` | 任务整体阶段 |

#### 「占用执行权」的状态清单

| `tasks.status` | 存在 `active` execution | 占用执行权 |
|---|---|---|
| `pending` | 否 | — |
| `claimed` | **是** | ✅ |
| `running` | **是** | ✅ |
| `waiting_approval` | **是**（execution 仍 active） | ✅ |
| `review` | 否（已结束） | — |
| `completed` / `failed` / `cancelled` | 否 | — |

**关键结论：`waiting_approval` 是 `tasks.status`，不是 `task_executions.status`。**

`claimed` / `running` / `waiting_approval` 三者**共用同一个 `active` execution**（不会为一个任务同时存在两个 execution 分别表示 running 和 waiting_approval）。因此谓词 `WHERE status = 'active'` **已经覆盖全部三种情形**。

#### 实测验证（2026-12-08）

| 场景 | 结果 |
|---|---|
| 任务 `claimed` 时插入第二个 execution | ❌ 被拒 |
| 任务 `waiting_approval` 时插入第二个 execution | ❌ **被拒（正确，此时仍占执行权）** |
| 任务 `running` 时插入第二个 execution | ❌ 被拒 |
| 结束旧轮次、任务回 `pending` 后插入 | ✅ 成功 |
| 同一任务多个 `ended` 轮次共存 | ✅ 允许 |

#### 索引谓词不需要调整，但增加了防御性说明

当前谓词**正确，无需修改**。但为避免将来拆分状态时出错，已在两处加了显式警告：

- `database-design.md` §2.6 的索引注释：若将来改为 `('active','waiting','ended')`，谓词**必须**同步改为 `WHERE status IN ('active','waiting')`。
- `architecture.md` §4.4：同样说明，并给出完整的状态归属表。

同步更新了 `database-design.md` §2.6 的说明，明确「`waiting_approval` 期间 execution 仍是 `active`」，因为这一点容易被误解为「挂起不占执行权」。

### 9.3 问题三：最终跨文档检查结果

新增 `scripts/check-doc-consistency.mjs`，自动化验证七项契约。**7 项全部通过。**

| # | 检查项 | 结果 |
|---|---|---|
| 1 | `opencode.jsonc` 归属完全一致 | ✅ PASS |
| 2 | Hub / Worker 文件访问边界一致 | ✅ PASS |
| 3 | active execution 唯一约束完整 | ✅ PASS |
| 4 | Artifact 上传状态与 API 一致 | ✅ PASS |
| 5 | Approval 与 lease 生命周期一致 | ✅ PASS |
| 6 | 所有执行数据携带 `execution_id` | ✅ PASS |
| 7 | MCP 统一经过领域服务 | ✅ PASS |

各检查的具体断言（脚本逐条验证，非人眼扫读）：

```text
1. api-design / agent-design / security-design 三处都有定案表述；
   不得存在「由 Hub 写入 opencode.jsonc」的活跃表述。
2. security 有「Hub 不执行 git」；architecture 有「Hub 不执行任何命令」；
   api 有文件读写边界表；api 有「Hub 只写自己 data/」。
3. database 与 architecture 都有 ux_task_executions_one_active；
   task_executions.status 的 CHECK 确实是两值；
   database 有「waiting_approval 时 execution 仍 active」；
   architecture 有「未来拆分状态时谓词需改」的说明。
4. 三态 uploading/ready/failed 在 database 与 api 都存在；
   双哈希 sha256 / stored_sha256 两处都有；
   api 明确「只有 ready 可读」；有 duplicate 与 checksum_mismatch。
5. approval 表有 execution_id 外键；决策 SQL 含 e.status='active'；
   architecture 有「结束 execution 时把 pending 审批置 cancelled」；
   三段证据链字段在两份文档都有；有 COALESCE 幂等实现。
6. 五张子表（steps/logs/commands/artifacts/approvals）都含 execution_id。
7. api 有「MCP handler 复用同一套领域方法」；有 run_project_tests 边界说明；
   明确「不直接执行命令」。
```

复核命令：`node scripts/check-doc-consistency.mjs`

### 9.4 本轮修改文件清单

| 文件 | 修改内容 |
|---|---|
| `docs/api-design.md` | 新增 §2.1.1（`opencode.jsonc` 归属 + 两个新接口 + 六条写入硬规则）；§2.1 职责表增加「配置写入」行 |
| `docs/agent-design.md` | §9.4 重写为 Hub 供模板 / Worker 写入的完整流程；§14.6 第 7 项由「待决策」改为「已决策」并新增 §14.7 |
| `docs/security-design.md` | §2.1 由「待决策」改为「已定案」；§12 待决策项移除该项并记录已解决 |
| `docs/architecture.md` | §4.4 新增「谓词为什么是 `status='active'`」小节（枚举核实 + 占用执行权状态清单 + 实测表） |
| `docs/database-design.md` | 索引注释增加「谓词与枚举绑定」的警告；§2.6 声明增加「`waiting_approval` 期间 execution 仍 active」 |
| `docs/development-roadmap.md` | 第二阶段新增第 13 项（模板接口）；第三阶段新增第 5 项（Worker 写入配置）并顺延编号；验收增加数据库约束单测；遗留问题表标记该项已完成 |
| `docs/review-round-3.md` | 追加本节（9.1–9.7） |
| `scripts/check-doc-consistency.mjs` | **新增**：七项跨文档一致性自动检查 |

### 9.5 仍未解决的事项

**待实测（5 项，阻塞第三阶段，不阻塞第二阶段）**：

| # | 事项 |
|---|---|
| 1 | 进程树终止是否留孤儿（Job Object vs `taskkill /T /F`） |
| 2 | `opencode serve` 的项目目录绑定方式 |
| 3 | permission 事件里如何取 `external_request_id` |
| 4 | 长任务 stdout 是否流式 |
| 5 | 是否需要 `--standalone` |

**待决策（2 项，可延后）**：

| # | 事项 | 建议 |
|---|---|---|
| 1 | 「目录真实存在」检查在 Hub 侧保留到什么程度 | 保留但标注「尽力而为」 |
| 2 | 产物全局容量超限时如何处理存量 | 告警 + 拒绝新上传，不自动删 |

**已彻底解决（本轮）**：

- `opencode.jsonc` 归属（此前的唯一真冲突）
- active execution 唯一约束的枚举归属问题

### 9.6 文档间是否还存在冲突

**不存在。**

| 冲突 | 状态 |
|---|---|
| `opencode.jsonc` 由 Hub 写 vs Worker 写 | ✅ **已定案**（Hub 供模板、Worker 写入） |
| WAL 并发 vs `MaxOpenConns=1` | ✅ 上一轮已消除 |
| 不变式只写文档 vs 需要数据库保证 | ✅ 上一轮已消除 |
| 产物「有记录即存在」vs 崩溃损坏 | ✅ 上一轮已消除 |
| 审批「已批准」vs「已执行」语义混用 | ✅ 上一轮已消除 |
| MCP 是否绕过领域服务（未明说） | ✅ 上一轮已消除 |

自动化检查 7/7 通过，可作为交叉印证。

**设计与代码的不一致仍是预期的 5 处**（本轮未动代码，符合约束）：

| # | 不一致 |
|---|---|
| 1 | 迁移仍是旧结构（无 `task_executions`） |
| 2 | 代码仍是 `MaxOpenConns(1)`，文档为 8 |
| 3 | 前端仍调 `/approve`，文档为 `/review/approve` |
| 4 | `go.mod` 无 MCP SDK |
| 5 | Worker 仅有启动自检 |

### 9.7 最终开发建议

**结论：可以开始 V0.1 第二阶段开发。**

#### 前置条件（必须满足）

1. 完成 9.5 中的 5 项实测（约 2.5 小时），结论回写 `agent-design.md` §14.6。
2. 人工确认本报告。

#### 建议顺序

```text
步骤 1（0.5 天）  5 项实测 → 回写文档
步骤 2（3–5 天）  第二阶段：迁移重写 + execution 包 + 领取事务
                  · 必须落地 ux_task_executions_one_active
                  · 必须写「事务内只用 tx」的代码
步骤 3（2–3 天）  第二阶段验收（含并发领取 -race 测试）
步骤 4            第三阶段（Worker）—— 依赖步骤 1 的结论
```

#### 进入第二阶段前必须确认的三件事

| # | 事项 | 不做的后果 |
|---|---|---|
| 1 | `go.mod` 引入 `github.com/google/uuid`（当前是间接依赖） | UUIDv7 生成不可控 |
| 2 | 连接池改为 8（代码层） | WAL 并发能力浪费，且事务嵌套会死锁 |
| 3 | 迁移 `00001` 重写为含 `task_executions` 的最终形态 | 后续迁移无法在旧结构上推进 |

#### 明确不建议现在做的

| 不做 | 原因 |
|---|---|
| 直接进第三阶段 | 5 项实测未完成 |
| 同时开多个阶段 | 状态机改动会连锁影响 5 份文档 |
| 先做 MCP | 第五阶段，且 `interactive` 模式未定 |
| 为 `opencode.jsonc` 归属写新 ADR | 本轮定案未违反任何既有 ADR，无需新 ADR |

#### 需要新 ADR 的唯一触发条件

若将来有人提议「让 Hub 直接写项目目录」（包括写 `opencode.jsonc`），**必须**先写新 ADR 说明为何放弃 ADR-0002 的边界。这是唯一的反向变更入口。
