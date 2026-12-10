# A2-10-6 / T12-R1：审批桥接协议定向修订

> 日期：2026-12-10
> 基线：`2d06c0f3f6226778751d42a389fc169cb9064910`
> 输入：`PHASE2_A2_10_6_T12_PROTOCOL_DESIGN.md`（保留原样）、`PHASE2_A2_10_6_T11_REPORT.md`、`PHASE2_A2_10_6_FEASIBILITY_AUDIT.md`
> 性质：**纯设计修订**。不修改生产代码、SQL、迁移、配置、测试代码；不提交 Git。
> 结论：**CONDITIONAL PASS**（5 项待确认，见第 10 节）

---

## 0. 本文件定位与修订映射

T12 的结论是 CONDITIONAL PASS，条件是 2 个 P0 + 3 个开放决策 + 1 个 Schema 评审。本文件逐项关闭它们，并在核对源码时发现 3 个**既有实现缺口**——它们不改变设计结论，但会让 P0-1 的恢复路径在当前代码上不可运行（见 §1.3 与 §5.3）。

| 原章节（T12） | 内容 | 修订章节（R1） | 处置 |
|---|---|---|---|
| §0.2 S8 / §F.4 | 审批超时 600s > 租约 300s | §2 | 关闭：续租保证 + `timeout ≤ lease` 不变式 |
| §A.7 / §F.5 | 超时、回收与决策竞争 | §2.5–§2.8 | 关闭：给出条件 SQL 与 12 条时序 |
| §0.2 S14 / §I.2 G8 / §P1-4 | `MustReleaseExecution` 语义错误 | §3 | 关闭：重新定义 + 15 条转换对比 |
| §G.0 / §G.1–§G.4 | Worker 端点路径选择（O-1） | §4 | 关闭：采用 `/worker/executions/{id}/…` |
| §A.4 / §E.1 E5 / §G.4（O-2） | Worker 重启与 list 端点 | §5 | 关闭为"不新增 + 5 条前提 + 3 个缺口" |
| §F.7 / §G.3（O-3） | ended 后 reply-confirm | §6 | 关闭：允许带窗口的迟到确认 |
| §B.3 / §P0-1 | `external_tool_call_id` 迁移 | §7 | 关闭为"可进入独立迁移评审" |
| §F.4 / §H | 租约策略测试 | §8 | 关闭为 6 项 NOT EXECUTED 测试计划 |
| §I.6 P0-1…P0-5 | 风险清单 | §9、§10 | 更新状态 |

**保留承诺**：原 T12 文档一字未改；本文件所有测试均标 NOT EXECUTED；所有未验证行为集中在 §9。

---

## 1. 事实基线

### 1.1 T12 已引用且本轮复核一致的事实

F1–F10（T11 实测）与 S1–S18（T12 源码核对）继续有效。本轮抽查了 S3、S6、S7、S8、S9、S10、S12、S13、S14、S15、S16、S17、S18，结论未变。

### 1.2 本轮新增核对（S19–S34）

| # | 事实 | 证据 |
|---|---|---|
| S19 | Worker 路由只有 9 个 execution 子路径：`start` / `renew` / `complete` / `fail` / `release` / `logs` / `steps` / `commands` / `artifacts`，外加 `heartbeat`、`tasks/claim`；末尾有 `notImplemented("worker endpoints")` 兜底 | `internal/httpapi/server.go` `Route("/worker")` |
| S20 | `renew` 的处理链是 `handleWorkerRenewExecution` → `WorkerRenewLease` → `renewLeaseWith`，请求无 body，响应 `{execution_id, lease_expires_at}` | `internal/httpapi/worker_execution.go:190-220` |
| S21 | `verifyWorkerExecution` 的四道拒绝条件顺序固定：agent 不匹配 → `ErrNotFound`；token 不匹配 → `ErrNotLeaseHolder`；`status != active` → `ErrExecutionEnded`；`lease_expires_at <= now` → `ErrLeaseExpired` | `internal/execution/worker_execution.go:29-52` |
| S22 | `store.Renew` 的条件 UPDATE 是 `WHERE id=? AND status='active' AND claim_token_hash=? AND lease_expires_at > now`，0 行 → `ErrLeaseExpired` | `internal/execution/store.go:356` |
| S23 | `WorkerRenewLease` 在事务内额外查 `tasks.cancel_requested`，为 1 时返回 `ErrCancelRequested`，**不续租** | `internal/execution/worker_execution.go:114-140` |
| S24 | `ReclaimExpiredExecution` 已完整实现：条件结束 execution → `cancelPendingApprovalsTx` → `ValidateTransition` → 写 outcome → 更新任务/Agent → 发布事件，全过程一个事务 | `internal/execution/reclaim.go:44-190` |
| S25 | **`ReclaimAllExpired` 全仓库零调用方**；Hub `main.go` 没有起任何调度 ticker；`LeaseSweepIntervalSecs` 只作为配置字段存在（有默认值 30），生产代码零消费者 | 全仓 grep + `services/hub/cmd/hub/main.go` |
| S26 | `ForceCancelExpired` 只在测试里被调用，生产代码零调用 | 全仓 grep |
| S27 | `workerHeartbeatResponse` 只有 `status` / `server_time` / `worker_id`；`reclaim.go` 注释里承诺的 `abandon_task_ids` **在代码中不存在** | `internal/httpapi/workers.go` |
| S28 | Worker CLI 只有 `version` / `check-config` / `check-hub` / `pair` / `heartbeat` / `status` 六个命令，**没有执行循环**（无 claim → start → renew → run 的主流程） | `workers/windows/main.go:31-95` |
| S29 | `Client.Claim` / `Client.Renew` 已实现，但生产代码无调用方（仅集成测试 `hub_integration_test.go` 调用）；`opencode.NewRunner` 同样只在测试外无引用 | 全仓 grep |
| S30 | `Decide` 的条件 UPDATE 带 `EXISTS (… task_executions.status='active' …)`，因此 execution 结束后决策必然 0 行 | `internal/execution/execution_approvals.go:696+` |
| S31 | `cancelPendingApprovalsTx` **只处理 `status='pending'`**，对 `approved` 且 `reply_confirmed_at IS NULL` 的记录不做任何处理 | 同上 `cancelPendingApprovalsTx` |
| S32 | 配置默认：`lease_seconds=300`（60–1800）、`heartbeat_interval_seconds=10`（5–60，且 `×3 ≤ lease`）、`lease_sweep_interval_seconds=30`、`cancel_grace_seconds=60`、`task_timeout_seconds=1800` | `internal/config/config.go:46-52,126-143` |
| S33 | Worker 侧配置：`lease_renew_seconds=60`（5–600）、`claim_poll_seconds=5`、`max_concurrency=1` | `workers/windows/config.go:47` |
| S34 | `ux_task_executions_one_active` 是 `(task_id) WHERE status='active'` 的部分唯一索引；`ux_task_executions_claim` 是 `claim_token_hash` 全局唯一 | `database/migrations/00001_init.sql` |

### 1.3 三个既有实现缺口（本轮发现，直接决定 P0-1 能否运行）

| 缺口 | 事实 | 后果 | 归属 |
|---|---|---|---|
| GAP-1 | 没有任何调度器调用 `ReclaimAllExpired` / `ForceCancelExpired`（S25、S26） | 租约过期后 execution **永远保持 active**；审批永远 pending；任务卡在 `waiting_approval` | O-2 前提"Hub 负责回收"不成立 |
| GAP-2 | 心跳响应没有 `abandon_task_ids`（S27） | Worker 不会被告知"你那轮已被回收"，只能自己靠 renew 失败发现 | 恢复链路缺一条腿 |
| GAP-3 | Worker 没有执行循环（S28、S29） | "Worker 在 waiting_approval 期间续租"当前是**对不存在的代码提要求** | P0-1 的 Worker 侧实现前提 |

**这三条不是本设计引入的，但必须在实现阶段一并接线，否则 §2 的所有恢复时序都只是纸面。** 处理方式见 §5.3 与 §10 的 P0-R1-1/2。

---

## 2. P0-1：审批等待与租约（原 §F.4、§A.7、§F.5）

### 2.1 结论摘要

1. **审批等待不是"挂起"**：Worker 在整个 execution 生命周期（含 `waiting_approval`、SSE 重连、模型推理、工具执行）都必须持续续租。
2. **续租循环与审批循环解耦**：两个独立协程，审批等待阻塞不得影响续租；反之续租失败必须立刻中断审批等待。
3. **不变式**：`approval_timeout_seconds ≤ lease_seconds`（创建时校验，违反即 400）。默认审批超时从 600 改为 300（= 默认租约），既消除"窗口比租约长"的直觉冲突，也让 UI 能承诺一个不会被租约截断的窗口。
4. **租约一旦过期，Worker 失去全部写权限**（S21 的四道检查），恢复只能由 Hub 的回收路径完成；因此"回收必须被触发"是 P0-1 的必要条件（GAP-1）。
5. **决策与回收的互斥靠 SQL 谓词，不靠应用层锁**：两边都只对"仍然合法"的行生效，天然只有一个能成功。

### 2.2 续租循环

| 项 | 设计 |
|---|---|
| 触发时机 | execution start 成功那一刻启动，直到 complete / fail / release / 本地放弃 才停止；**与任务状态无关**（`running`、`waiting_approval` 一视同仁） |
| 周期 | `renew_interval = clamp(min(config.lease_renew_seconds, remaining / 3), 5s, 60s)`，`remaining = lease_expires_at - now`（取自最近一次 start/renew 响应，不取本地静态配置） |
| 为什么自适应 | Worker 不知道 Hub 的 `lease_seconds`（start 响应只给绝对到期时间），只能由 `remaining` 反推；这样 Hub 调大/调小租约都不需要改 Worker 配置 |
| 并发 | 单协程串行发请求，不允许并发续租（并发虽安全但会浪费），也避免乱序响应覆盖较新的到期时间 |
| 与审批的关系 | 续租协程只读一个 `atomic` 的 `leaseExpiresAt`，不持审批锁；审批协程只读 `leaseExpiresAt` 判断是否还有继续等待的资格 |
| 停止条件 | 收到 `409 lease_expired` / `409 execution_ended` / `409 cancel_requested` → 立即停止并进入 §2.5 的 LOST 分支 |
| 抖动容忍 | 单次 5xx / 超时不算失败，按 1s→2s→4s→…→10s 退避重试；`remaining ≤ 5s` 时判定为 LOST |

**必须做对的一点**：`waiting_approval` 期间模型的 SSE 流是空闲的，但续租不能空闲。T12 原设计把"等待用户"当作静态状态，这是 P0 的根源。

### 2.3 续租请求的认证、幂等与并发

沿用既有端点（S19、S20），不新增：

```text
POST /api/v1/worker/executions/{executionID}/renew
Authorization: Bearer <worker token>
X-Execution-Claim-Token: <claim token>
（无请求体）
→ 200 { execution_id, lease_expires_at }
```

| 维度 | 规则 |
|---|---|
| 认证 | Bearer 证明 Worker 身份（S5）；claim token 证明它是该轮持有者（S21）；两者缺一不可 |
| 作用域 | execution 从路径取；task/project 由 DB 推导，不接受客户端自报 |
| 幂等 | 语义是"把到期时间设为 now + lease"，不是增量。重复调用结果一致（时间戳略前移），无副作用，安全重试 |
| 并发 | 两个并发续租都能成功，后提交者的时间戳胜出；不轮换 token、不改状态，无竞态损害 |
| 与回收竞争 | 回收的谓词是 `status='active' AND lease_expires_at <= now`；续租的谓词是 `status='active' AND claim_token_hash=? AND lease_expires_at > now`。两者互斥：续租先提交 → 回收匹配 0 行；回收先提交 → 续租匹配 0 行并返回 409 |
| 取消 | `cancel_requested=1` 时续租返回 409（S23），Worker 必须停止一切动作（含审批回复） |
| 错误映射 | `ErrNotFound`（agent 不匹配）→ 404；`ErrNotLeaseHolder` → 409 `not_lease_holder`；`ErrExecutionEnded` → 409 `execution_ended`；`ErrLeaseExpired` → 409 `lease_expired`；`ErrCancelRequested` → 409 `cancel_requested` |

### 2.4 审批窗口与租约期限的关系

定义三个时间：

- `lease_expires_at`：Hub 侧权威，Worker 每次续租把它推到 `now + lease_seconds`。
- `approval.expires_at`：创建时 `now + timeout_seconds`，此后不再变化。
- `approval_deadline`（派生）：`min(approval.expires_at, lease_expires_at)`，只用于 Worker 决定"还要不要继续等"，**不落库**。

不变式与校验：

| 规则 | 内容 |
|---|---|
| R1 | 创建审批时校验 `1 ≤ timeout_seconds ≤ lease_seconds`，否则 400 `invalid_request` |
| R2 | 默认 `timeout_seconds = 300`（与默认 `lease_seconds` 相等），上限等于租约 |
| R3 | Worker 判断能否继续等待用 `approval_deadline`；到 `approval.expires_at` 仍未决策 → 按 expired 处理；到 `lease_expires_at` 仍未续租成功 → 按 LOST 处理 |
| R4 | 用户需要更长窗口时，正确做法是同时提高 `lease_seconds`（并保持 `renew_interval ≤ lease/3`），而不是让审批超时越过租约 |

**为什么 R1 能关掉原 P0**：原设计里 600 > 300 的后果是"用户还在看，审批已被回收成 cancelled"。R1 之后，任何审批的承诺窗口都不会超过租约；只要 Worker 还活着并续租，窗口就是完整的；Worker 死了，回收发生时审批窗口也已到点或同时到点，不会出现"UI 说还有 5 分钟、后台已经判死"的错位。

**代价（必须写进产品说明）**：窗口上限 = 租约上限 1800s；若产品需要更长的"人工审批可能隔夜"场景，本设计**不支持**，只能另做异步审批（例如先 fail 任务、审批后重跑），这属于产品决策，不在本协议内。

### 2.5 续租失败后的状态转换

Worker 侧本地状态机（不进 Hub）：

```text
RUNNING ──renew 2xx──> RUNNING（更新 leaseExpiresAt）
   │
   ├──renew 5xx/timeout──> RETRYING ──成功──> RUNNING
   │                           └──remaining ≤ 5s──> LOST
   ├──renew 409 lease_expired / execution_ended──> LOST
   ├──renew 409 cancel_requested──> CANCELLING ──> LOST（不再写 Hub）
   └──renew 409 not_lease_holder / 404──> LOST（安全事件，审计本地日志）
```

LOST 分支的强制动作（顺序固定）：

1. 停止续租协程与审批等待协程；
2. **不发送任何 reply**（此时 OC 侧 pending 要么随 serve 进程消失，要么回复也无意义）；
3. 杀掉 `opencode serve` 子进程树；
4. 本地把该 execution 标记 `phase=lost`，记录 `lease_lost_at`；
5. **不调用** complete / fail / release——这些接口在租约过期后同样返回 409（S21），调用只会产生噪音日志；
6. 等待 Hub 回收（依赖 GAP-1 修复）。若 Worker 之后拿到同一任务的新 execution，按新轮次重新开始。

Hub 侧的对应状态由回收路径给出：`task_approvals: pending → cancelled`、`task_executions: active → ended(lease_expired)`、`tasks: waiting_approval → pending|failed|cancelled`（S24 已有实现）。**Worker 的 LOST 不改变 Hub 任何状态**——这是有意的单向权威设计。

### 2.6 决策与回收的数据库原子条件

三条 SQL 是全部竞争的核心，均已在代码中存在（S22、S24、S30）：

```sql
-- A. 用户决策（控制台，事务内）
UPDATE task_approvals
   SET status = ?, decided_by = ?, decided_at = ?, decision_note = ?, updated_at = ?
 WHERE id = ? AND execution_id = ? AND status = 'pending'
   AND EXISTS (SELECT 1 FROM task_executions
                JOIN tasks    ON tasks.id = task_executions.task_id
                JOIN projects ON projects.id = tasks.project_id
               WHERE task_executions.id = task_approvals.execution_id
                 AND task_executions.task_id = ?
                 AND tasks.project_id = ?
                 AND task_executions.status = 'active');

-- B. 回收（Hub 后台，事务内；先结束 execution，再取消 pending）
UPDATE task_executions
   SET status='ended', ended_at=?, updated_at=?, end_reason='lease_expired'
 WHERE id=? AND status='active' AND lease_expires_at <= ?;
UPDATE task_approvals SET status='cancelled', decided_at=?, decision_note=?, updated_at=?
 WHERE execution_id=? AND status='pending';

-- C. 续租（Worker，事务内）
UPDATE task_executions SET lease_expires_at=?, heartbeat_at=?, updated_at=?
 WHERE id=? AND status='active' AND claim_token_hash=? AND lease_expires_at > ?;
```

三种交错，结果穷尽且都正确：

| 交错 | 结果 | 语义 |
|---|---|---|
| A 先提交，B 后执行 | A 命中 1 行（approved）；B 的 execution 结束成功，但取消 pending 匹配 0 行；该审批留在 `approved` 且无 `reply_confirmed_at` | "批准时执行还活着，但 Worker 已无法送达" → 必须由 §2.9 的新规则补写 `unknown` |
| B 先提交，A 后执行 | B 结束 execution 并取消 pending；A 的 EXISTS 不成立，0 行 → 409 `execution_ended` | "审批在回收后到达" → 用户看到执行已结束 |
| A 与 B 同毫秒 | SQLite `BEGIN IMMEDIATE` 串行化两个写事务，必有一个先提交，落回上面两种之一 | 不存在"两个都成功"或"两个都失败" |

**这是唯一允许的互斥实现方式**：不加应用层锁、不加内存标记，因为 Hub 可能多实例重启，谓词是唯一可靠的共识。

### 2.7 恢复行为

| 故障 | 检测 | 恢复动作 | 终态 |
|---|---|---|---|
| Hub 重启（< 租约剩余） | renew 返回 5xx / 连接拒绝 | Worker 退避重试；Hub 起来后租约仍在 DB，renew 继续成功 | 无（继续等审批） |
| Hub 重启（> 租约剩余） | renew 恢复后返回 409 `lease_expired` | Worker 进入 LOST；Hub 启动后 sweep 回收 | 任务 failed/pending，审批 cancelled |
| Worker 断线（进程活、网络断） | renew 超时 | 同上退避；租约窗口内恢复即可继续，超过即 LOST | 同上 |
| Worker 进程死 | Hub 侧无心跳、租约不续 | sweep 回收（需 GAP-1 修复） | 同上 + 审计 `approval.cancelled` |
| 租约已过期，Worker 才重连 | 409 `lease_expired`（S21 先于任何写操作） | Worker 不尝试 resume，直接丢弃本轮 | 同上 |
| 审批已 expired 但 Worker 还在等 | wait 返回 `expired` | reply `reject`（合同允许）→ reply-confirm | 任务 failed(`approval_rejected`? 见 §2.9 说明) |
| 回收后 Worker 才发 reply-confirm | 允许（O-3，§6） | 只写证据，不改状态 | 保持回收终态 |

**"审批 expired 后 reply reject" 的语义要写清**：这不是"用户拒绝"，而是"审批失效导致该操作不可执行"。任务去向建议为 `failed`，`error_code=approval_expired`，与 `approval_rejected` 区分开，否则统计会把"用户拒绝"和"没人处理"混在一起。

### 2.8 12 条并发与故障时序

| # | 场景 | 时序 | 期望结果 | 断言 |
|---|---|---|---|---|
| 1 | 正常续租 | start 成功 → 每 ≤60s renew → 200 → complete | 租约始终有 ≥2/3 余量 | 任意时刻 `lease_expires_at - now ≥ lease*2/3` |
| 2 | **审批等待中续租（核心）** | ask → 用户 90s 不点 → 期间 renew 至少 1 次 → 用户批准 → reply | 审批不因租约被取消；reply 返回 204 | `task_approvals.status` 从未变 cancelled；`lease_expires_at` 后被推后 |
| 3 | 单次续租 5xx | renew 500 → 1s 后重试成功 | 无状态变化 | 只多一次请求，无 409 |
| 4 | 连续失败到临界 | renew 连续 5xx，`remaining` 从 100s 降到 5s | Worker 进入 LOST，不发 reply | 无新的 reply 请求；serve 子进程已退出 |
| 5 | 租约过期后才重连 | 断网 400s（租约 300）→ 恢复 → renew | 409 `lease_expired` | Hub 中 execution 已 ended（若 sweep 已跑）或即将被回收 |
| 6 | 决策先于回收 | 租约剩余 1s，用户点批准，决策事务先提交 | 审批 approved；回收随后结束 execution；审批被补写 `unknown` | `status=approved` + `reply_status=unknown` + 审计 `approval.reply_unconfirmed` |
| 7 | 回收先于决策 | sweep 结束 execution 并取消 pending 后，用户点批准 | 409 `execution_ended`；审批 cancelled | 审批状态不变；无 approved |
| 8 | 审批过期与决策同时 | `expires_at` 到点瞬间用户点批准 | 一方成功：过期 → 409 `approval_expired`；决策 → approved | 不存在"既有 approved 又有 expired" |
| 9 | 取消与决策竞争 | 用户 A 点取消任务，用户 B 点批准 | 取消先 → pending 变 cancelled，决策 409；决策先 → approved，随后 endExecution 取消不了它 | 二者只有一个改变审批状态 |
| 10 | Hub 重启 | 审批 pending，Hub 重启 3s | Worker renew 退避后成功；审批仍 pending | 无 409，无重复审批 |
| 11 | Worker 重启（有 pending） | kill Worker → 重启 | Worker 不复用旧 token；Hub 在租约到期后回收并写 cancelled 审计 | 无重复 reply；任务最终离开 waiting_approval |
| 12 | **sweep 未接线（当前现实）** | 同上，但不修 GAP-1 | execution 永远 active，审批永远 pending，任务永远 waiting_approval | 这是当前代码的真实行为，必须作为 P0-R1-1 修复 |

### 2.9 新发现：approved 但未确认必须在结束路径补写 unknown

**问题**：S31 显示 `cancelPendingApprovalsTx` 只处理 `pending`。如果一个审批在 execution 结束前被批准、但 Worker 没来得及 reply-confirm（Worker 死了/网络断/serve 崩），该行会永远停在 `status=approved` + `reply_confirmed_at=NULL`。按 T12 §C.3 的语义这正是"已批准未生效"，但**没有任何记录说明它永远生效不了**，UI 与审计都会把它当成"等送达"。

**设计**：在三个结束路径里，紧接 `cancelPendingApprovalsTx` 之后追加同一事务内的补写：

```sql
-- 与结束 execution 同事务
UPDATE task_approvals
   SET reply_status = 'unknown', updated_at = ?
 WHERE execution_id = ? AND status = 'approved' AND reply_confirmed_at IS NULL;
-- 逐行写审计：action=approval.reply_unconfirmed, actor=system,
--            details={reason:"execution_ended", previous_status:"approved"}
```

适用路径（三处，缺一不可）：

1. `ReclaimExpiredExecution`（`internal/execution/reclaim.go`）；
2. `endExecutionWithVerifier`（complete / fail / release，`internal/execution/service.go:624` 附近）；
3. `ForceCancelExpired`（强制取消）。

不做这一步的后果：任务失败后审批仍显示"已批准、等待送达"，与 §C.3 的 UI 规则冲突，且审计缺失。**本项为设计新增要求，代码未实现，标 NOT EXECUTED。**

---

## 3. P0-2：`MustReleaseExecution` 语义修正（原 §0.2 S14、§I.2 G8）

### 3.1 三个问题分别回答

| 问题 | 定义 |
|---|---|
| 是否占用 Execution | `OccupiesExecution()` 的现定义是正确的：`claimed` / `running` / `waiting_approval` 为 true，其余为 false。它回答的是"这个状态下磁盘上必须存在一个 active execution"，也是 `ux_task_executions_one_active` 的依据 |
| 是否允许恢复运行 | `waiting_approval → running` 是**恢复**，不是新轮次：execution 不结束、不重建、claim token 不变、租约继续 |
| 是否需要释放 Execution | 仅当**离开占用集合**时释放。在同一集合内部流转（claimed→running、running→waiting_approval、waiting_approval→running）一律不释放 |

### 3.2 新规则

```go
// MustReleaseExecution 判断 from → to 是否必须结束当前 execution。
//
// 判据是"离开占用执行权的集合"：只有从 claimed/running/waiting_approval
// 走到集合外（pending/review/completed/failed/cancelled）才释放。
// 集合内部流转（如 waiting_approval → running）不得释放，否则会在
// 任务恢复时把仍在使用的 execution 结束掉，违反 ux_task_executions_one_active。
func MustReleaseExecution(from, to Status) bool {
	return from.OccupiesExecution() && !to.OccupiesExecution()
}
```

命名建议：改为 `RequiresExecutionRelease(from, to)`。理由是原名的"Must"暗示"必须调用某个释放函数"，而实际返回的是"是否需要释放"的事实判断；改名能减少误用（G8 的根源就是名字与语义错位）。

### 3.3 15 条转换的前后行为对比

`Occupy` 列：`from` / `to` 是否 `OccupiesExecution()`。

| # | from → to | trigger | from | to | 旧规则 | 新规则 | 差异 |
|---|---|---|---|---|---|---|---|
| 1 | pending → claimed | worker_claim | false | true | false | false | — |
| 2 | **claimed → running** | worker_start | true | true | **true** | **false** | **修正** |
| 3 | claimed → pending | released | true | false | true | true | — |
| 4 | claimed → failed | lease_expired_max_attempts | true | false | true | true | — |
| 5 | running → review | worker_finish | true | false | true | true | — |
| 6 | running → failed | worker_error | true | false | true | true | — |
| 7 | **running → waiting_approval** | needs_approval | true | true | **true** | **false** | **修正** |
| 8 | running → pending | released | true | false | true | true | — |
| 9 | **waiting_approval → running** | approval_granted | true | true | **true** | **false** | **修正** |
| 10 | waiting_approval → failed | approval_rejected | true | false | true | true | — |
| 11 | waiting_approval → pending | released | true | false | true | true | — |
| 12 | review → completed | user_approve | false | false | false | false | — |
| 13 | review → pending | user_reject | false | false | false | false | — |
| 14 | review → failed | user_reject_max_attempts | false | false | false | false | — |
| 15 | 任意非终态 → cancelled | 取消特例 | 视 from | false | = from 占用 | 同左 | — |

**恰好 3 处差异，全部是"集合内部流转被误判为释放"**。这 3 条恰好是审批桥接必经的路径（start、进入等待、审批后恢复），所以这个 bug 一旦接线就是必现的，不是边角情况。

### 3.4 与 `endExecution` 的关系

现有 `endExecutionWithVerifier`（`service.go:589`）并不调用 `MustReleaseExecution`，它直接校验状态机（`ValidateTransition(current, outcome.TaskStatus)`）再无条件 `store.End`。因此：

- 当前无运行时影响：函数零调用（S14），且真正的结束路径自带自己的判断。
- 风险在于**它看起来像可复用的守卫**：后续实现审批恢复（`waiting_approval → running`）时，很容易顺手写 `if task.MustReleaseExecution(from,to) { release() }`，然后在审批通过时把 execution 结束掉。这正是 P1-4 的实质。

处置（三选一，推荐第三个）：

1. 修正公式并保留原名；
2. 修正公式 + 改名 `RequiresExecutionRelease`；
3. 修正公式 + 改名 + **在函数注释里写明它只回答事实，不执行动作**，并在 `endExecutionWithVerifier` 里不引入该判断（结束路径本就不该走通用守卫，因为它还要处理 complete/release/cancel 的差异化 outcome）。

### 3.5 状态转换测试矩阵（NOT EXECUTED）

纯函数测试，15 条一行一条，**不需要数据库**：

| # | from | to | 期望 `RequiresExecutionRelease` | 备注 |
|---|---|---|---|---|
| 1 | pending | claimed | false | 尚未占用 |
| 2 | claimed | running | false | **回归点**：旧实现返回 true |
| 3 | claimed | pending | true | 释放 |
| 4 | claimed | failed | true | 释放 |
| 5 | running | review | true | 释放 |
| 6 | running | failed | true | 释放 |
| 7 | running | waiting_approval | false | **回归点** |
| 8 | running | pending | true | 释放 |
| 9 | waiting_approval | running | false | **回归点**（P0 本体） |
| 10 | waiting_approval | failed | true | 释放 |
| 11 | waiting_approval | pending | true | 释放 |
| 12 | review | completed | false | 已不占用 |
| 13 | review | pending | false | 已不占用 |
| 14 | review | failed | false | 已不占用 |
| 15 | running / waiting_approval / claimed | cancelled | true | 取消必须释放 |

配套集成测试（需要 DB）：

| # | 用例 | 步骤 | 期望 |
|---|---|---|---|
| I-1 | 审批进出不影响 execution | start → ask（running→waiting_approval）→ 批准（→running）→ complete | 全程 `task_executions.status='active'`；只有 1 条 execution 记录；`ended_at` 仅在最后写入 |
| I-2 | 拒绝必须结束 | start → ask → 拒绝 | execution ended(failed)，任务 failed，pending 审批被取消 |
| I-3 | 恢复后 token 不变 | 同上，批准后继续 renew | renew 仍 200，token 未轮换 |

全部 NOT EXECUTED。

---

## 4. O-1：API 路径与认证（原 §G.0、§G.1–§G.4）

### 4.1 决策

采用已落地约定，**不采用** `api-design.md` 4.8/4.9 的 `/worker/tasks/{id}/approvals` + body 里的 claim_token。

理由（逐条可核）：

1. Worker 全部写接口已是 `/worker/executions/{executionID}/…`（S19），单独为审批开 `/worker/tasks/…` 会出现两套作用域推导。
2. claim token 走 header 不进 URL、不进 body、不进日志（S3），比 body 更安全。
3. task_id / project_id 由 execution 推导，少两个可伪造输入；body 白名单严格解码会直接拒绝这些字段（S4）。

### 4.2 现有 Worker 路由与认证逐一核对

| 方法 | 路径 | 认证 | claim token | 说明 |
|---|---|---|---|---|
| POST | `/api/v1/worker/heartbeat` | Bearer | 不需要 | Worker 级心跳，无 execution |
| POST | `/api/v1/worker/tasks/claim` | Bearer | 不需要 | 领取任务，返回 claim token 明文（仅此一次） |
| POST | `/api/v1/worker/executions/{id}/start` | Bearer | 必需 | claimed → running |
| POST | `/api/v1/worker/executions/{id}/renew` | Bearer | 必需 | 续租（§2.3） |
| POST | `/api/v1/worker/executions/{id}/complete` | Bearer | 必需 | running → review |
| POST | `/api/v1/worker/executions/{id}/fail` | Bearer | 必需 | → failed |
| POST | `/api/v1/worker/executions/{id}/release` | Bearer | 必需 | → pending / cancelled |
| POST | `/api/v1/worker/executions/{id}/logs` | Bearer | 必需 | 追加日志 |
| POST | `/api/v1/worker/executions/{id}/steps` | Bearer | 必需 | upsert 步骤 |
| POST | `/api/v1/worker/executions/{id}/commands` | Bearer | 必需 | 上报命令 |
| POST | `/api/v1/worker/executions/{id}/artifacts` | Bearer | 必需 | 上传产物 |

### 4.3 新增接口（3 个）

| 方法 | 路径 | 认证 | 校验入口 | 幂等 |
|---|---|---|---|---|
| POST | `/api/v1/worker/executions/{id}/approvals` | Bearer + claim | `VerifyWorkerExecutionScopeTx`（要求 active + 租约有效） | `(execution_id, external_request_id)` 唯一 + 内容比对 |
| GET | `/api/v1/worker/executions/{id}/approvals/{aid}/wait` | Bearer + claim | 同上（只读，允许短租约临界） | 只读 + 一次 `delivered_at` 写 |
| POST | `/api/v1/worker/executions/{id}/approvals/{aid}/reply-confirm` | Bearer + claim | `VerifyWorkerExecutionHistoryTx`（**不要求 active / 租约**，见 §6） | `reply_confirmed_at` 首次写入胜出 |

不新增（按 O-2）：`GET …/approvals` 列表。

### 4.4 与既有控制台路由的边界

控制台审批路由挂在 `/api/v1/projects/{p}/tasks/{t}/executions/{e}/approvals…`（`projects.go:77-86`）。两套路由**共用 service 方法但不共用 handler**：Worker 侧从路径取 execution 并做 claim 校验，控制台侧按 project → task → execution 逐层校验归属。不允许 Worker 调控制台路由（那会绕过 claim token 校验）。

### 4.5 文档同步

`docs/api-design.md` 4.8 / 4.9 的路径与 claim_token 位置需要在实现阶段按本节修订。本任务不改该文件，只在此登记为待办（原 O-1 → 关闭为"已决策，文档待同步"）。

---

## 5. O-2：不新增 Worker list 端点（原 §A.4、§E.1 E5）

### 5.1 决策

本轮不新增 Worker list 端点。Worker 的恢复能力由三样东西保证：`wait` 端点、`reply-confirm` 端点、Hub 的回收路径。代价是 Worker 无法主动枚举 Hub 侧审批，**这在 Worker 重启场景下是可接受的，因为该场景本来就不恢复旧 execution**。

### 5.2 五条前提逐条核对

| # | 前提 | 现状 | 结论 |
|---|---|---|---|
| P1 | Worker 重启后不恢复旧 Execution | claim token 不落盘（S17/execstate），Worker CLI 无执行循环（S28），重启后无法重建 session | **满足（设计层面）；实现层面等 GAP-3 落地后才真正生效** |
| P2 | Hub 负责旧 Execution 的回收 | `ReclaimExpiredExecution` 已实现且逻辑完整（S24），但**没有任何触发者**（S25） | **不满足（GAP-1）** |
| P3 | 新 Worker 不得接管旧 Claim Token | token 明文只在 claim 响应里出现过一次，DB 只存哈希；`ux_task_executions_claim` 全局唯一；renew/complete 都校验 agent + hash（S21、S34） | **满足** |
| P4 | 审批状态由 Hub 统一管理 | `task_approvals` 是唯一权威，Worker 只上报与确认；决策只走控制台 | **满足** |
| P5 | 不因 Worker 重启遗失未完成审批的审计记录 | 行不会丢（DB 持久）；但只有在回收被触发时才写 `approval.cancelled` 审计；且 `approved` 未确认的行不会被标记（S31） | **不满足（GAP-1 + §2.9）** |

### 5.3 缺口与处置建议

| 缺口 | 具体表现 | 建议归属 |
|---|---|---|
| GAP-1 | `ReclaimAllExpired` 零调用；Hub main 无 ticker | 在 Hub 增加后台 sweep（周期取 `lease_sweep_interval_seconds=30`），并补一条"启动后立即扫一次"；否则所有超时语义不成立 |
| GAP-2 | 心跳响应无 `abandon_task_ids`；注释承诺的机制不存在 | 二选一：(a) 心跳响应加 `abandon_task_ids`，Worker 收到即杀进程树；(b) 不实现，Worker 只靠 renew 409 发现。推荐 (b) 起步（少一条协议），因为 renew 失败已足够让 Worker 停止 |
| GAP-3 | Worker 无执行循环（无 claim/start/renew 调用） | 属于 A2-10-6 实现范围，不在本设计内解决 |
| GAP-4 | `approved` 未确认的行不会在结束时被标记 | §2.9 的三处补写 |

**明确不假设"已经解决"**：P2 与 P5 当前不成立。在没有 GAP-1 修复前，本文所有"租约到期后回收"的时序都只是目标行为，不是现状。这也是 §10 结论只能是 CONDITIONAL PASS 的原因之一。

### 5.4 Worker 重启的具体流程（设计，落地依赖 GAP-1/3）

```text
Worker 启动
  → 读 execstate 快照
      phase ∈ {lost, finished, ""}      → 正常启动，等待 claim
      phase ∈ {running, waiting_approval}
          → 不尝试恢复；标记 phase=abandoned；不向 Hub 发任何请求（无 token）
          → 若新任务被 claim 到，旧轮次已由 Hub 回收（依赖 GAP-1）
  → 起心跳循环
  → 起 claim 循环（poll ≤5s）
```

为什么"不向 Hub 发任何请求"是对的：Worker 重启后手上没有 token，任何 `fail` / `release` 调用都会 404/409（S21），只会制造错误日志；而 Hub 的 sweep 会在租约到期后给出正确终态。

---

## 6. O-3：execution 结束后的 reply-confirm（原 §F.7、§G.3）

### 6.1 决策

**允许**符合授权条件的迟到确认，仅作审计证据写入。

### 6.2 授权（新增校验入口）

```text
VerifyWorkerExecutionHistoryTx(agentID, executionID, claimToken) (*Record, error)
```

与 `VerifyWorkerExecutionScopeTx` 的区别：

| 校验 | Scope（写入用） | History（迟到确认用） |
|---|---|---|
| agent 匹配 | 必需 | 必需 |
| claim token 哈希匹配 | 必需 | 必需 |
| execution 存在 | 必需 | 必需 |
| `status = active` | 必需 | **不要求** |
| 租约未过期 | 必需 | **不要求** |
| `cancel_requested = 0` | 必需 | **不要求** |

理由：确认只写两个字段（`reply_confirmed_at`、`reply_status`）与一条审计，不产生任何执行副作用；要求 active 会让"执行已结束"这一最常见场景永远无法留证。

### 6.3 写入约束

| 约束 | 实现 |
|---|---|
| 不恢复 execution | 只 UPDATE `task_approvals`，不触碰 `task_executions`；不新增 execution |
| 不改任务终态 | 不触碰 `tasks.status`；`finished_at` 不变 |
| 不覆盖决策 | `status` 列不改；只允许在 `status IN ('approved','rejected','expired','cancelled')` 时写入，`pending` → 409 `invalid_transition` |
| 幂等 | `WHERE reply_confirmed_at IS NULL`；重复提交返回 200 且不改时间戳 |
| 一致性 | `approved → once`、`rejected|expired|cancelled → reject`；`reply_status` 与 `status` 不匹配 → 409 `reply_status_mismatch` |
| 矛盾数据 | `tool_outcome=completed` 且 `reply_status=reject` → 409 + 审计 `approval.reject_violated` |
| 归属不明 | 无 token / token 不匹配 agent / execution 不属于该 agent → 404（不泄露存在性）；不得写成 unknown |
| 窗口 | `reply_confirm_deadline = task.finished_at + confirm_window`（建议 3600s，上限 86400s）；超过 → 409 `confirmation_window_closed`，记录保持原样 |

### 6.4 Claim Token 过期后的处理

| 情形 | 处理 |
|---|---|
| execution 已 ended，token 哈希仍在 DB | History 校验通过，允许确认（本设计要支持的主场景） |
| token 已丢失（Worker 重启） | 无法确认 → 该行应由 Hub 在回收时写 `unknown`（§2.9），Worker 侧不尝试 |
| token 被撤销/轮换（当前无此机制） | 视为无法确认 → 404，由 Hub 侧 unknown 兜底 |
| 同一 execution 被回收后又出现确认 | 允许（窗口内），但只写证据；`tool_outcome` 与决策矛盾时按 6.3 拒绝 |

### 6.5 与 T12 §F.7 / §G.3 的关系

T12 把这一项列为 `O-3 待确认` 且提示与 `api-design.md` 4.9.1 的 `409 execution_ended` 冲突。R1 明确选择"允许"，并把冲突点收敛为：**只在 `reply-confirm` 上放宽，`start/renew/complete/fail/release/logs/steps/commands/artifacts` 仍然严格拒绝**。

---

## 7. Schema 评审：`external_tool_call_id`（原 §B.3、§P0-1）

> 本节只评审，**不改 SQL、不写迁移文件**。目标是让它可以单独走迁移评审。

### 7.1 字段定义

| 项 | 设计 | 理由 |
|---|---|---|
| 列名 | `external_tool_call_id` | 与 `external_request_id` 同前缀，表明都是外部系统标识 |
| 类型 | `TEXT` | OC 的 toolCallID 是字符串（形如 `call-<uuid>-<n>-<n>`） |
| 长度 | `CHECK (length(external_tool_call_id) <= 200)` | 实测样本约 50 字符；200 给变体留余量，同时防止超长值塞爆索引 |
| 默认值 | `NOT NULL DEFAULT ''` | 与 `external_request_id` 的哨兵约定一致；SQLite 增加带默认值的列不需要重写表 |
| NULL | 永不为 NULL | 三值逻辑会让唯一索引与查询都变复杂；用 `''` 表示"老记录/非桥接来源" |
| 格式 | 桥接写入前校验 `^[A-Za-z0-9._:-]{8,200}$` | 拒绝空串、控制字符、路径分隔符；不合规 → 400 |

### 7.2 唯一性与索引

```sql
-- 建议：00005_approval_bridge.sql（非本次交付）
ALTER TABLE task_approvals
    ADD COLUMN external_tool_call_id TEXT NOT NULL DEFAULT '';

CREATE INDEX ix_task_approvals_tool_call
    ON task_approvals (execution_id, external_tool_call_id)
    WHERE external_tool_call_id != '';
```

| 决策点 | 结论 |
|---|---|
| 是否 UNIQUE | **是**。同一次工具调用在同一 execution 内只应有一条审批；重复说明事件重放或上游 bug |
| 但为何写成普通 INDEX | 取决于对"重复上报"的语义选择：若希望重复上报返回 200（幂等命中），唯一索引会让 `INSERT` 抛冲突再由应用回查（与现有 `external_request_id` 的处理完全一致），**推荐直接用 `UNIQUE INDEX`**，与 S9 保持一致 |
| 唯一范围 | `(execution_id, external_tool_call_id)`，**不含 project / task**。不同 execution 之间允许相同（不同 serve 进程的 callID 空间独立） |
| 是否替换现有唯一索引 | **否**。`(execution_id, external_request_id)` 继续保留，两者互为兜底：perID 是主键式的自然键，toolCallID 是"同一次调用"的去重键 |
| 索引成本 | 每个 execution 的审批数是个位数，索引开销可忽略；部分索引避免老记录（`''`）占位 |

### 7.3 迁移兼容性

| 场景 | 影响 |
|---|---|
| 旧库升级 | `ADD COLUMN … NOT NULL DEFAULT ''` 在 SQLite 是 O(1) 元数据变更（无表重写），老行自动得 `''` |
| 旧记录 | `''` 被部分索引排除，不参与唯一性；`FindByExternalRequest` 行为不变 |
| 新代码读旧记录 | `external_tool_call_id=''` 视为"非桥接审批"；桥接路径若读到空值 → 按 §D.3 拒绝 reply（fail-closed） |
| 混合阶段（新代码 + 旧迁移） | 代码必须先探测列存在性，或在迁移完成后再开启桥接功能开关；**不允许**代码先上线后迁移 |
| 迁移顺序 | 00005 必须早于桥接功能开关；单向前进，不做数据回填 |

### 7.4 回滚策略

| 层 | 策略 |
|---|---|
| SQLite | 3.35+ 支持 `DROP COLUMN`，但**不建议**写在 down 迁移里：删列会丢审计证据 |
| 推荐回滚 | 只 `DROP INDEX ix_task_approvals_tool_call`（如为 UNIQUE 则先删索引），保留列；代码回退到不读写该列 |
| 数据 | 不回填、不删除；空列对旧代码完全透明 |
| 判定 | 回滚后必须验证：桥接功能关闭、旧审批读写正常、无 500 |

### 7.5 跨 Execution 伪造防护

| 攻击 | 防护 |
|---|---|
| 用 A execution 的 toolCallID 在 B execution 建审批 | 唯一性与查询都带 `execution_id`；B 里出现 A 的 callID 是合法的独立记录，但 Worker 侧 reply 前会比对 OC 事件里的 `source.toolCallID`（D.3），不匹配就不发 reply |
| 伪造一个不存在的 toolCallID | 建得进去，但没有对应 OC 请求，Worker 不会 reply，到 `expires_at` 变 expired；同时审计留下记录 |
| 用同一 callID 覆盖已有审批 | UNIQUE 冲突 → 内容相同返 200（幂等），内容不同返 409 `approval_conflict` |
| 绕过 application 直接写库 | 不在威胁模型内（本地 SQLite），但审计表会记录来源 |

### 7.6 结论

具备独立迁移评审条件。待确认项：长度上限 200、是否同批给 `resources` 也加列（当前 `resources` 只能塞进 `description`，属于显示层妥协，不影响安全判定）。

---

## 8. 租约策略测试计划（NOT EXECUTED）

> 全部为设计，本轮未执行。Hub 侧可用真实 SQLite + 假 OC；Worker 侧需要执行循环存在（GAP-3）。

| # | 用例 | 对象 | 步骤 | 预期 | 失败判定 |
|---|---|---|---|---|---|
| L1 | 正常续租 | Hub | start → 等 2 个周期 → renew ×3 → 检查 `lease_expires_at` 单调递增 | 每次 +lease，无 409 | 出现 409 或时间不前进 |
| L2 | 审批等待中持续续租 | Hub + Worker | ask 后 5 个周期不决策，期间 renew 正常 | 审批仍 pending；`lease_expires_at` 一直领先 now | 审批被 cancelled；或 renew 因 task 状态被拒 |
| L3 | 续租失败（租约已过） | Hub | 手工把 `lease_expires_at` 改到过去 → renew | 409 `lease_expired`；不修改任何行 | 返回 200 |
| L4 | 决策 vs 回收（决策先） | Hub | 开启 tx A 决策但不提交 → tx B 回收 → 提交 A | 审批 approved；execution ended；审批补写 `unknown` | approved 且无 `reply_status` |
| L5 | 决策 vs 回收（回收先） | Hub | 先回收 → 再决策 | 决策 409 `execution_ended`；审批 cancelled | 决策成功 |
| L6 | Worker 重启 | Worker + Hub | 有 pending 时 kill Worker → 等租约过期 → 重启 | 任务离开 waiting_approval；审批 cancelled + 审计；无重复 reply | 卡在 waiting_approval |
| L7 | Hub 重启 | Hub | pending 时重启 Hub → Worker 重试 renew | 决策不丢、租约继续、无重复审批 | 审批丢失或出现两条 |
| L8 | 超时与取消竞争 | Hub | `expires_at` 到点前 100ms 取消任务 | 只有一个动作生效：cancelled 或 expired，二者不并存 | 两个状态同时出现 |
| L9 | 取消优先于续租 | Hub | cancel_requested=1 后 renew | 409 `cancel_requested`；租约不再延长 | 续租成功 |
| L10 | sweep 未运行（现状回归） | Hub | 不启动 scheduler，制造过期 execution | **当前**：永远 active（用于确认 GAP-1）；**修复后**：被回收 | 若修复后仍 active 则失败 |

L4/L5 需要在测试里直接持有事务（现有 `service_test.go` 风格可行）；L10 是一条"负向基线"，明确记录现状。

---

## 9. 未验证清单

以下行为**均未执行验证**，本轮只做设计与静态核对：

1. 续租循环在 `waiting_approval` 期间的真实行为（Worker 无执行循环，GAP-3）。
2. 决策与回收的两种交错在真实 SQLite 上的表现（只做了 SQL 谓词推理）。
3. `ReclaimAllExpired` 被接线后的实际效果（当前零调用，GAP-1）。
4. 心跳 `abandon_task_ids` 机制（不存在，GAP-2）。
5. `§2.9` 的三处 `unknown` 补写对 UI 与统计的影响。
6. `reply-confirm` 在 execution ended 后的实际写入（History 校验尚未实现）。
7. `external_tool_call_id` 的真实分布与长度（只有 1 个样本 `call-…-0-0`）。
8. 多 pending 并发、`shell` 工具、模型拒后重试（延续 T11 的未验证项）。
9. 租约上限 1800s 下的长时间人工等待体验。
10. 迁移在已有数据上的实际耗时（预判 O(1)，未测）。

---

## 10. 最终自检

### 10.1 两个 P0 是否关闭

| P0 | 状态 | 依据 |
|---|---|---|
| 审批等待与租约冲突 | **设计关闭** | 续租保证（§2.2）+ `timeout ≤ lease` 不变式（§2.4）+ 条件 SQL 互斥（§2.6）+ 12 条时序（§2.8） |
| `MustReleaseExecution` 语义错误 | **设计关闭** | 新公式（§3.2）+ 15 条转换对比（§3.3）+ 测试矩阵（§3.5），差异恰好 3 处 |

"设计关闭"不等于"实现完成"：两项目前都 NOT EXECUTED，且 P0-1 的运行还依赖 GAP-1 修复。

### 10.2 O-1 / O-2 / O-3 是否解决

| 项 | 状态 | 说明 |
|---|---|---|
| O-1 | **解决** | 采用 `/worker/executions/{id}/…` + `X-Execution-Claim-Token`；11 条现有路由逐一核对；新增 3 个端点；`api-design.md` 待同步 |
| O-2 | **以缺口清单形式解决** | 不新增 list 端点；5 条前提中 P1/P3/P4 满足，P2/P5 不满足（GAP-1、GAP-4），已明确列出并给出处置，未假设已解决 |
| O-3 | **解决** | 允许带窗口的迟到确认；新增 History 校验；6 条约束；token 过期四种情形已定义 |

### 10.3 Schema 是否具备独立迁移评审条件

**具备。** 字段类型、长度、NULL、默认值、唯一范围、索引、兼容性、回滚、伪造防护均已给出（§7）。待评审确认两点：长度上限 200 是否足够、是否同批为 `resources` 加列。

### 10.4 租约与审批状态机是否闭合

**设计闭合，运行依赖未接线。** 状态集合与转换在"续租成功 / 续租失败 / 决策 / 过期 / 取消 / 回收"六类事件下都有唯一去向（§2.5、§2.6、§2.8）。但"租约过期 → 回收 → cancelled"这一跳目前没有触发者（GAP-1），所以在当前代码上状态机会停在 `waiting_approval`。这不是设计缺陷，是接线缺口。

### 10.5 是否引入新的 P0 / P1

| 类型 | 判定 |
|---|---|
| 新 P0（设计缺陷） | **没有**。三个 P0 中两个被修复，另一个（Hub 端点缺失）本来就存在 |
| 新 P0（实现缺口，非本设计引入） | **2 个**：P0-R1-1 Hub 回收未接线（GAP-1）；P0-R1-2 Worker 无执行循环（GAP-3）。它们使 P0-1 无法在真实系统上验证 |
| 新 P1 | **3 个**：P1-R1-1 approved-未确认的 `unknown` 补写未实现（§2.9）；P1-R1-2 `abandon_task_ids` 缺失（GAP-2）；P1-R1-3 `reply-confirm` 窗口长度需产品确认 |

### 10.6 是否可进入 Muse 独立审查

**可以。** 设计文档自洽、每个论断都能对照到源码位置或 T11 证据、所有未验证项已显式标注、测试全部 NOT EXECUTED。审查应重点看三处：§2.4 的 `timeout ≤ lease` 是否接受、§2.9 的 `unknown` 补写落在哪几个事务、§3.2 的公式与命名。

### 10.7 结论

> **CONDITIONAL PASS**

理由：两个 P0 在设计层面已关闭，O-1/O-2/O-3 已解决或以缺口清单形式收敛，Schema 可进入独立迁移评审。降级为 CONDITIONAL PASS 的原因是 5 项仍需确认，而非设计自相矛盾：

1. **C1** 接受 `approval_timeout_seconds ≤ lease_seconds` 与默认 300（影响产品可承诺的等待窗口）。
2. **C2** 确认 Hub 后台 sweep 的接线方式与周期（GAP-1 修复方案）。
3. **C3** 确认 `approved → unknown` 补写归属三个结束路径（§2.9），并接受它改变现有统计口径。
4. **C4** 确认 `reply-confirm` 窗口长度（建议 3600s，上限 86400s）。
5. **C5** 确认 `external_tool_call_id` 长度上限与是否同批为 `resources` 加列。

补齐 5 项后可升级为 PASS；生产实现仍需 P0-R1-1 / P0-R1-2 落地，本文件不构成生产实现授权，也不代表任何测试已执行。