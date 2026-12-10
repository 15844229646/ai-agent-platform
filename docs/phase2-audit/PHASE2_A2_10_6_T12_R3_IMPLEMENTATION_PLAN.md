# A2-10-6 / T12-R3：分阶段工程实施计划

> 日期：2026-12-10
> 源码基线：`2d06c0f3f6226778751d42a389fc169cb9064910`
> 输入：`PHASE2_A2_10_6_T12_R2_RESPONSE.md`、`PHASE2_A2_10_6_T12_R2_1_DESIGN_ADDENDUM.md`、`PHASE2_A2_10_6_T12_R1_INDEPENDENT_REVIEW.md`（Muse 独立审查）
> 性质：**只制定计划**。不修改生产代码、SQL、迁移、配置；不运行真实模型请求；不提交 Git。
> 标记：**SOURCE VERIFIED**（源码直读）/ **DESIGN VERIFIED**（推演）/ **NOT EXECUTED**（未运行）。文内 PR 估算为设计估算，非承诺工时，单位为工程师天（静态估算，未含等待评审时间）。
> 结论：**CONDITIONAL PASS**。阶段顺序与验收门可执行；C1、C3、`task_timeout` 处置仍为待用户确认（§1），确认前禁止进入对应阶段。

---

## 0. 结论先行

| 项 | 结论 |
|---|---|
| 第一道正式工程阶段门（P1） | **Hub Sweep**（先于一切正式阶段）。P0 仅为纯函数准备，不构成阶段门。无 sweep，则任何「租约/审批窗口」承诺都没有执行者，Worker 与审批的全部语义无法验收 |
| 续租 N0 | **无 fencing token 时双执行窗口无法清零**（设计层结论不可回避）。本计划只给出收敛手段（硬截止+谓词+审计），窗口下界 = Hub 回收延迟，不声称零窗口（§7） |
| Claim 恢复边界 | attempt 恰好烧 1 次；该轮次不可恢复；Worker 等 sweep 回收后任务回 pending 才可再领（§8） |
| Serve 实测门 | §14.6 六项未实测前，P4（W2）不开工（§6） |

---

## 1. 待用户确认事项（本计划不自行决定）

以下三项在任何对应阶段开工前必须由用户拍板，计划只给「选项 + 建议 + 影响」，不替用户决定。

### U1 = C1：`timeout ≤ lease` 不变式 + 三前提

| 选项 | 含义 | 影响面 |
|---|---|---|
| A 接受（建议） | 审批等待上限 1800s；默认超时 600→300；同时承诺 sweep 过期、Worker 时钟校准、窗口上限三项实现 | 需要 P1/P3 实现三前提；`defaultApprovalTimeoutSeconds` 与 `maxApprovalTimeoutSeconds` 常量调整（`execution_approvals.go:41-42`） |
| B 不接受 | 审批超时独立于租约，由产品重新定义 | R2 的整个超时证明链作废，需重走设计；不推荐 |

### U2 = C3：approved 未确认 → fail-closed

| 选项 | 含义 | 影响面 |
|---|---|---|
| A 接受（建议，安全） | 任务原本回 pending 但有 approved 未确认审批 → 改 failed（`approval_delivery_unknown`）；UI 显示「已批准待送达」改为「结果未知」 | C3 影响面：API 合同（新增错误码面）+ 任务统计口径；前端无 `reply_status` 消费方（S52），UI 改动可后置 |
| B 不接受 | 只标 `unknown`，任务按原去向 | 重放危险：同一危险操作可能被模型再次执行 |

> U2 是安全而非口径问题。若选 B，须由用户明确承担重放风险并在计划里留下记录，不可默认。

### U3 = `task_timeout` 处置

配置 `task_timeout_seconds`（默认 1800，60..7200 校验）生产零消费，T12「审批等待总时长受 task_timeout 约束」当前不成立。

| 选项 | 含义 | 影响面 |
|---|---|---|
| (b) 删除承诺（建议） | 文档删此表述；任务总时长只受租约与审批过期约束 | 零代码；T12/R2 相关段落更正 |
| (a) 实现管控 | sweep 增加「总时长超时 → failed(execution_timeout)」阶段 | 需要新 Outcome 或复用 failed+error_code；与 `cancel_grace` 同期做 |

**门槛**：U1 在 P2 前、U2 在 P2 前、U3 在 P1 开工前须确认。P0（状态机纯函数）不阻塞，可先行完成。

---

## 2. 阶段依赖图

```text
P0 MustRelease 修正（准备工作，不列正式阶段门，可先行）
  │
  │  （U3 确认后）
  ▼
P1 Hub Sweep ── 第一道正式工程阶段门 ──► P2 审批状态机+三端点
  │                                       │  （U1/U2 确认后开工）
  ├─(配置校验 I-2 = P1-T9/T10)            │
  ├─(坏行收尾 I-4 = P1-T8)                ▼
  └─(ForceCancel)              P3 Worker W1（续租+时钟校准；依赖 P1 sweep 兜底）
                                              │
                      serve 实测(§14.6) ──► P4 Worker W2 Serve 桥接（依赖 P2 端点 + P3 循环）
                                              │
                                              ▼
                                    P5 加固（claim 幂等/回填/agent offline/task_timeout(a)/fencing 议题）
```

硬门槛（任一未过不得进入下一阶段）：

| 门 | 条件 | 证据 |
|---|---|---|
| G-P1→P2 | P1 验收全过 + U1/U2 确认 | 测试输出 + 决策记录 |
| G-P3→P4 | §14.6 六项实测留档（§6）+ P2 端点就绪 | 实测报告（新文件，非修改 14.x 既有结论） |
| G-P4→P5 | interactive E2E 三路径（once/reject/取消）通过 | E2E 记录 |

---

## 3. 各阶段实施计划

### P0 — 状态机纯函数准备（不列为正式阶段，可先行完成）

| 项 | 内容 |
|---|---|
| 源码文件 | `internal/task/state.go`（`MustReleaseExecution:141-143` 当前只有 `return from.OccupiesExecution()`，**生产零调用**，已核对）、新增 `internal/task/state_test.go` |
| 接口 | `MustReleaseExecution(from, to Status) bool` 签名不变，语义改为「离开占用态才释放」。差异仍是 R2 §3 的 3 处：(i) `routeToCancelled` 误用；(ii) `OccupiesExecution` 对 pending 误判；(iii) review/终态误释放。终版须在评审时逐条列出 15 条输入→输出真值表 |
| 数据库事务 | 无（纯函数） |
| 状态转换 | 真值表覆盖 `occupied × not-occupied × to` 全部组合 |
| P0 风险 | 误用会违反「同任务最多一个 active execution」不变式 |
| P1 风险 | 旧定义被当兜底逻辑复用（查到零调用，故无存量风险） |
| 测试用例 | 15 条纯函数：from ∈ {pending,claimed,running,waiting_approval,review,completed,failed,cancelled} × to 关键目标，断言释放判定（§9 表 P0-T1..T15） |
| 验收门 | `go test ./internal/task` 全绿；真值表与 R2 §3 差异逐条对齐 |
| 回滚 | 单函数改动，`git revert` 即可；无数据迁移 |
| 工作量 | **0.5 天** |

### 3.1 P1 六项验收（任务书第 3 条，逐项映射）

| 验收项 | 映射用例 | 断言 |
|---|---|---|
| 正常过期租约回收 | P1-T1 | 过期 execution 被结束，pending 审批取消，任务按去向落定 |
| 非法状态转换隔离 | P1-T8 | 非法状态任务只失败 1 次（提交型收尾），同批其余 execution 正常回收 |
| 重复 Sweep 幂等 | P1-T2、P1-T7、P1-T14（新增） | 四不变量：不重复写回收审计 / 不重复结束 execution（status='active' 谓词二次 0 行）/ 不重复消耗 attempt（attempt_count 只在 Claim 递增，回收不碰）/ 不恢复已被安全策略阻止的任务（U2 fail-closed 落点后 sweep 重复扫 0 行，不回 pending） |
| approved 未确认安全收尾 | P1-T4、P1-T6 | approved 未确认行被标 unknown（只改证据列，状态机终态不变）；迟到 confirm 可覆盖为 once/reject。U2 确认前：该任务不得恢复为可执行状态——P1 验收要求 sweep 回收时该任务留在原状态位（不得落入 pending 或 review 的可再执行去向），由 P2 在 U2 确认后统一决定 fail-closed 落点（P2-T5）。rejected 未确认同理只标证据，不单独改任务去向 |
| Sweep 异常不崩溃 | P1-T11 | 注入单轮错误后服务继续存活，下一周期仍可正常回收 |
| 配置非法拒绝启动 | P1-T9、P1-T12 | lease_sweep_interval_seconds = 0/负数/超界（>300）时启动报错退出；省略合法走默认值；内部 Interval<=0 回落 30s 不 panic |

补充说明：

- P1/P2 职责边界（任务书第 1 条）：**P1 只负责证据收尾**——标 unknown、审计幂等、不动任务去向、不恢复可执行状态；**P2 负责安全收尾决策**——在 U2 确认后，把任务落到 fail-closed 终点（或用户认可的其他去向）并统一三条结束路径。两者不可互越：P1 不得以「先回 pending 再说」为由绕过 fail-closed；P2 不得重复写已由 P1 落定的 unknown（谓词 reply_status='' 保证）。
- 配置校验层（拒绝启动）与 RunSweeper 内部防御层（回落 30s）分工见 P1 段「配置」行；两个断言分别在 P1-T9（Load 失败）与 P1-T12（直接构造 Interval=0 不 panic）验收。
- **Sweep 重复执行幂等四不变量**（验收 P1-T14，注入同批重复扫）：① 不重复写回收审计——补写谓词含 `reply_status=''`，只对 RETURNING 行写审计，第二次 0 行 0 审计；② 不重复结束 execution——`store.End`/条件结束谓词带 `status='active'`，二次 0 行；③ 不重复消耗 attempt——`attempt_count` 仅在 Claim 事务递增（`service.go:153-`），sweep 全程不写该列；④ 不恢复被安全策略阻止的任务——U2 落 fail-closed 后，sweep 对该任务无谓词命中，不回 pending。双 Hub 场景同理由成立（P1-T7）。

### P1 — Hub Sweep 接线（第一道正式工程阶段门，必需最先）

| 项 | 内容 |
|---|---|
| 源码文件 | 新增 `internal/execution/sweep.go`（`RunSweeper`）；修改 `services/hub/cmd/hub/main.go`（启动/停止接线，现 `main.go:160-173` 仅 HTTP+信号）；修改 `internal/config/config.go`（`validate()` 增加 `lease_sweep_interval_seconds` 5..300 + `sweep < lease` 约束，`Load` 路径不改）；修改 `internal/execution/reclaim.go`（`ForceCancelExpired` 补 RowsAffected 日志；坏行收尾见下）；可选新增 `internal/execution/sweep_test.go` |
| 接口 | `RunSweeper(ctx context.Context, opts SweepOptions) error`：启动立即扫一次 + `time.NewTicker(opts.Interval)`；单 goroutine 串行（天然防重入）+ `atomic.Bool` CAS 双保险；错误只记 Warn 不退出；关停时 `stopSweep()` 等 `sweepDone` ≤5s，必须在 `db.Close()` 之前。构造参数含 `Interval`、`BatchLimit=100`、`CancelGrace` |
| 数据库事务 | 每条回收独立 `WriteTx`（IMMEDIATE）。五阶段，顺序固定：① `ReclaimAllExpired`（已有，`reclaim.go:194-216`，逐条隔离）② 新增「超宽限强制取消」查询 + `ForceCancelExpired`（`reclaim.go:300`）③ 审批逻辑过期（新增 SQL，`RETURNING id`，仅对返回行写审计）④ 已决策送达期限 → `unknown`（新增 SQL，谓词见 R2 §3.3）⑤ （可选，U3 选 (a) 时）总时长超时 |
| 状态转换 | 复用既有 `ValidateTransition`；坏行特殊处理见下 |
| 坏行隔离与审计幂等（任务书第 8 条） | ① 同批隔离：现状 `ReclaimAllExpired` 已逐条 `continue` + `firstError` 上报（已核对），保持；② 坏行收尾：`ValidateTransition` 失败不再回滚整单，改为提交「execution 结束（outcome=failed, end_reason=reclaim_invalid_transition）+ 审计 `reclaim.blocked_transition` + 任务状态不动」三件套同事务提交；execution 已 ended → 不再被 `ListExpired` 选中，永久卡死消除；③ 审计幂等：所有补写带 `reply_status=''` 谓词，只对 `RETURNING` 行写审计，重复执行 0 行 0 审计；④ 任务侧脏状态由审计+Error 日志人工处置，不自动改 |
| 配置 | `lease_sweep_interval_seconds`：省略→30s；显式 0/负数→**拒绝启动**（`validate()` 返回错误，`Load` 失败）；合法 5..300；`RunSweeper` 内 `<=0` 回落 30s 防御（I-2 双层） |
| P0 风险 | sweep 与 renew/Decide/取消并发的交错（R2 §3.4 矩阵 10 行须全覆盖）；关停顺序错误导致关库后写 |
| P1 风险 | 坏行每周期刷屏（由收尾消除）；ForceCancel 重复审计（IMMEDIATE 锁下不成立，加日志兜底） |
| 测试用例 | §9 表 P1-T1..T14（见 §3.1 六项验收映射） |
| 验收门 | 上述用例全绿；`git diff` 只含计划内 4 文件；启动时 `lease_sweep_interval_seconds=0` 明确报错退出（人工验一次） |
| 回滚 | 关闭 `RunSweeper` 接线（main.go 一处回退）即回旧行为；已落地的终态不回滚数据（回收本身是合法终态）；配置校验可单独 revert |
| 工作量 | **3 天**（sweep 1.5 + 测试 1 + 配置/接线 0.5） |

### 3.2 LOST 安全约束（P2/P3 必须落地，不得绕过）

原则：Worker 一旦判定 LOST，与该轮次的联系即告终止；Hub 侧所有写必须能独立拒绝。四个约束：

| # | 约束 | 落点（已核对现状） | 验收 |
|---|---|---|---|
| L1 | LOST 后禁止发起新的外部操作（complete/fail/release/reply/reply-confirm/日志等一切写） | Worker 本地：LeaseState.lost 置位即停续租与 bridge（P3 主循环结构按此定义）。例外：cancel_requested 场景的 Release 仅在收到信号的同一轮窗内允许（R2 §2.7），不属于 LOST 后恢复 | P3-T4、P2-T10 |
| L2 | 旧 execution 的迟到结果不得覆盖新 execution | Hub 谓词（已全部存在）：store.End 带 status='active'（internal/execution/store.go）；store.Renew 带 status='active' AND claim_token_hash=? AND lease_expires_at > now 三谓词；endExecutionWithVerifier 的 complete/fail/release 汇聚点：verify 与 End 同属同一 WriteTx（见 §3.2 事务边界注记，已核对源码） | P2-T10 |
| L3 | Hub 关键写校验归属+token+租约 | 同 L2。verifyWorkerExecution 四道：agent 匹配（跨 Worker 按 404）→ claim token 哈希 → status='active' → lease_expires_at > now。WorkerRenewLease/Complete/Fail/Release 均经此入口；续租另查任务级 cancel_requested=0（已核对） | P2-T10 |
| L4 | 外部操作结果不确定时保留不确定状态，不得误标普通失败 | 统一为 unknown 家族：审批侧 reply_status='unknown'（已决策未确认）、任务侧 failed(approval_delivery_unknown)（U2）。Bridge 的 reply 收到 2xx 但结果未知时，不发 reject、不标 failed，等待 sweep 收尾；续租收到网络超时但结果不明时不即时宣布 LOST，按 R2.1 §2.4 退避重试 | P2-T11、P3-T4 |

实现注记（P2 验收时复查）：

- **事务边界结论（已核对源码）**：`endExecutionWithVerifier`（`internal/execution/service.go:587-657`）的执行顺序是单 `database.WriteTx`（`:594`）→ `verify(ctx, tx, now)`（`:601`，四道校验同 tx 内读）→ 读任务 → `store.End(ctx, tx, ..., now)`（`:629`）→ `cancelPendingApprovalsTx(ctx, tx, ...)`（`:635`）→ `updateTaskAfterEnd(ctx, tx, ...)`（`:640`）→ `tx.Commit()`（`:644`）。**verifier 与 End 同事务**：`store.End` 的谓词虽只有 status='active'，但校验与写入共享同一事务与同一连接，验证后写入前不存在可插入其他写事务的窗口（WriteTx = `db.BeginTx`，DSN `_txlock=immediate`，BEGIN 即取写锁，见 `internal/database/tx.go` 与 `database.go` DSN 注释）。因此本路径**无需修正方案**，仅须把这条结构不变量写进代码注释与评审清单：禁止任何代码绕开 verifier 直接调 `store.End`（全仓当前仅 `service.go:629` 一处调用，已核对）；禁止在 tx 内混用 `db` 或嵌套 `BeginTx`（`tx.go` 已有此约定，违者死锁到 ctx 超时）。`renewLeaseWith`（`:414-437`）同构：`verify(:426)` 与 `store.Renew(:430)` 同事务，`Renew` 谓词带 token_hash+租约双保险。
- **NOT VERIFIED（本轮无法从源码确认，不得推测）**：① `_txlock=immediate` 在当前 modernc 驱动版本下「BEGIN 立即取写锁」的运行时行为——代码与 DSN 注释一致，但未实测（本轮禁止运行测试）；② 连接池 8 的上限下，verify→End 之间是否可能被其他 goroutine 的写事务以 busy_timeout 方式排队并拖长——不影响正确性，但影响尾延迟，未测。两点须由并发测试补证（NOT EXECUTED）：把 P1-T14 的重复扫用例扩展为「并发 renew 与 sweep 争抢同一 execution」100 次随机交错，断言无双结束、无复活——纳入 P1-T14 备注，不新增独立用例。P2 不改此结构，仅验收 P2-T10 与此并发断言。
- verifyWorkerExecution 是小写私有函数，跨文件调用需在同包内提供——P2 桥接端点复用同一包内入口，不复制第四套校验。

### P2 — 审批状态机接线 + Worker 三端点

| 项 | 内容 |
|---|---|
| 源码文件 | 修改 `internal/execution/execution_approvals.go`（`CreateApproval:492`、`DecideApproval:696`、`WaitApproval:812`）；修改 `internal/execution/service.go`（`endExecutionWithVerifier:587-657` 插入点、经 `store.End`）；修改 `internal/execution/reclaim.go`（两条回收路补 unknown）；新增 `internal/httpapi/worker_approvals.go`（三端点）；修改 `internal/httpapi/server.go`（路由注册，`server.go:103-124` 现有 `/worker` 块追加三条 `router.With(workerAuth).Post(...)`）；修改 `internal/httpapi/projects.go`（控制台三端点已有路由 `projects.go:77-86`，不动） |
| 接口 | ① `POST /api/v1/worker/executions/{executionID}/approvals`（WorkerScope 写权：查 active+租约+`cancel_requested=0`）；② `GET .../approvals/{approvalID}/wait`（History 授权：agent+token+存在，**不再写 `delivered_at`**，GET 纯读）；③ `POST .../approvals/{approvalID}/reply-confirm`（History 授权，允许 `reply_status IN ('','unknown')`，窗口锚点 `execution.ended_at + 3600s`）。统一错误码见 R2.1 §I-6 表 |
| 数据库事务 | ① Create：单 WriteTx：Scope→项目/执行状态→单 pending 守卫→插入→`running→waiting_approval`（仅 `source='opencode_permission'`）→审计；② Decide：单 WriteTx：读 pending→到期分支→条件 UPDATE（EXISTS 增 `tasks.status='waiting_approval' AND cancel_requested=0 AND projects.status='active'`）→approved:`waiting→running` / rejected:`waiting→failed`+同事务 End+cancelPending+unknown 补写；③ 三条结束路径（`endExecutionWithVerifier`、`ReclaimExpiredExecution`、`ForceCancelExpired`）统一补 unknown（谓词 `status IN ('approved','rejected') AND reply_confirmed_at IS NULL AND reply_status=''`，`RETURNING` 逐行审计），且仅当原去向为 pending 且存在 approved 未确认时改 `failed(approval_delivery_unknown)`（U2） |
| 状态转换 | `running→waiting_approval`（needs_approval）、`waiting_approval→running`（approval_granted）、`waiting_approval→failed`（approval_rejected）三条接线；其余沿用既有表 |
| 并发要点 | wait 长轮询沿用既有内存通知（`subscribeApproval/notifyApprovalChanged:441-485`，2s 兜底复查更新 DB 状态，最终一致） |
| P0 风险 | fail-closed 误改正常回 pending（探测须不带 `reply_status=''`，两路回收复查）；History 授权误复用 Scope（临界读终态失败） |
| P1 风险 | 双 pending 并发（守卫在 IMMEDIATE 事务内 SELECT，安全）；approve/cancel 残余窗口（W2 reply 前强制 renew 兜底） |
| 测试用例 | §9 表 P2-T1..T11 |
| 验收门 | U1/U2 已确认；用例全绿；`git diff` 不含迁移文件 |
| 回滚 | 三端点可整体注销（server.go 三行 + 删除新增文件）；状态机接线回退后审批行为与现状一致（仍无流转，但无新写） |
| 工作量 | **5 天**（状态机 2 + 三端点 1.5 + 测试 1.5） |

### P3 — Worker W1 执行循环（无审批）

| 项 | 内容 |
|---|---|
| 源码文件 | 新增 `workers/windows/internal/workerloop/loop.go`（主循环）+ `lease.go`（§2.4 新公式）+ `session.go`（`ExecutionSession` 接口）；修改 `workers/windows/main.go`（新增运行子命令接线，现仅 help/version/check-*/pair/heartbeat/status）；复用 `internal/client/client.go`（Claim:157/Renew/Start/Complete/Fail/Release 已实现）、`client/heartbeat.go`（`HeartbeatRunner` 已有，`HeartbeatResult.ServerTime` 已有，`client.go:127-152`）、`client/report.go`（AppendLogs/UpsertStep/ReportCommand/UploadArtifact 已有）、`execstate/state.go`（`BeginExecution:67`/`EndExecution:134`/`MarkRenew:111` 已有，`Snapshot` 不含 Claim Token 的限制见 §8）、`runtime/opencode/runner.go`（`NewRunner:95`/`Run:141`/`Wait:215`/`Cancel:233` 已有，仅 `opencode run`） |
| 接口 | `client.Renew`、`client.Heartbeat`（回调更新 `LeaseState.observeHeartbeat`）；`runner.Run/Wait/Cancel`；`proc` Job Object 杀进程树（Windows，`proc_windows.go`） |
| 数据库事务 | 无（纯客户端） |
| 状态转换（Hub 侧） | pending→claimed→running→review/failed/cancelled（沿用既有）；LOST 后该 execution 的迟到结果一律拒绝（§3.2） |
| W1 明确行为 | `approval_mode=interactive` 直接 fail-closed（提示「审批桥接未接入」），**不假装支持**；Claim 结果不明（`ErrClaimOutcomeUnknown:146`）标记存疑、不重试该轮、不误报（§8） |
| 续租实现 | R2.1 §2.4 新公式完整落地：margin/a/上界/最后机会/二次门禁；心跳校准用 `server_time`；runtime 独立硬截止 `expiry − margin` 定时器（§7） |
| P0 风险 | 续租公式实现与证明不一致（评审须逐行对照 §2.4）；shutdown 时序（停续租→杀进程→Release→清状态） |
| P1 风险 | 事件上报失败中断执行（须吞错继续，靠 `client_event_id` 幂等）；心跳失败影响续租（解耦，互不影响） |
| 测试用例 | §9 表 P3-T1..T7（含续租七点与调度暂停注入） |
| 验收门 | pre_authorize 单次 E2E（真 Hub + 真 Worker + `opencode run` 任务）通过；P3-T2..T5 通过 |
| 回滚 | 删除运行子命令接线即回旧 CLI；无服务端状态变化 |
| 工作量 | **4 天**（循环 1.5 + 续租 1 + 测试/E2E 1.5） |

### P4 — OpenCode Serve W2 桥接（前置：§14.6 实测）

| 项 | 内容 |
|---|---|
| 源码文件 | 新增 `workers/windows/internal/runtime/opencode/serve.go`（serve 生命周期+Basic 鉴权+session+SSE+reply）；新增 `workers/windows/internal/bridge/bridge.go`（permission→create→wait→reply→confirm 五步）；修改 W1 的 `session.go` 增加 `ServeSession` 实现（接口不变）；复用 `proc`（Job Object） |
| 接口 | Hub 三端点（P2）；OC 侧 `POST /api/session`、`GET /api/event`（SSE）、`POST /api/session/{id}/permission/{reqID}/reply`（仅 `once`/`reject`，绝不 `always`） |
| 数据库事务 | 无（纯客户端编排） |
| 状态转换 | Hub running⇄waiting_approval（§P2）；W2 只报告，不断言任务终态 |
| Serve 实测前置（任务书第 9 条） | §14.6 六项见 §6，**实测报告留档（新文件）后方可开工**；未实测不得跳过直接编码 |
| P0 风险 | SSE 事件形态与预期不符（§14.6-6 是最大不确定性）；并发 permission 串行失效（本地队列） |
| P1 风险 | serve 进程泄漏（每轮独立 serve，结束必杀）；密码出现在日志（stdout 解析后立即丢弃原文） |
| 测试用例 | §9 表 P4-T1..T5 |
| 验收门 | G-P3→P4 通过；interactive 三路径 E2E（批准放行 / 拒绝拦截 / 取消打断）通过 |
| 回滚 | `ServeSession` 不注册即回退 W1 行为（interactive 继续明确失败）；无服务端回滚 |
| 工作量 | **5 天**（实测 1 + serve 适配 2 + 桥接 1.5 + E2E 0.5）；实测含在内，超出需另估 |

### P5 — 加固（可选，按需排期）

claim 幂等键、存量回填命令、agent offline 阶段、`task_timeout` 实现版（U3 选 (a) 时）、`tool_outcome` 列迁移（单独授权）、fencing epoch 议题。工作量 **3–5 天**（视 U3/迁移选项而定）。

---

## 4. W1 与 W2 边界（任务书第 5 条）

| 能力 | W1 循环（`workerloop`） | W2 桥接（`bridge`） |
|---|---|---|
| Claim / Start / Renew / Complete / Fail / Release | ✅ | ❌（禁止调用 Hub 写接口结束任务） |
| execstate 与重启清算 | ✅ | ❌ |
| runtime 进程树管理（`proc`+硬截止） | ✅ | ❌（只通过 `ExecutionSession` 接口） |
| 事件→日志/步骤/命令 | ✅ | ❌ |
| permission 五步（create→wait→reply→confirm） | ❌ | ✅ |
| `waiting_approval` 期间持续续租 | ✅（与审批无关的常驻协程） | ❌ |
| 决定任务最终状态 | ✅ | ❌（只报告，不结束） |

接口（P3 定义，P4 实现第二种）：

```go
type ExecutionSession interface {
    Mode() ApprovalMode
    Events() <-chan RuntimeEvent
    ReplyPermission(ctx context.Context, requestID string, decision ReplyDecision) error
    Wait(ctx context.Context) (RuntimeResult, error)
    Kill(ctx context.Context) error
}
```

W1 提供 `CLISession`（`opencode run`），W2 提供 `ServeSession`。桥接只依赖 `Events` 与 `ReplyPermission`。W1 对 interactive 任务明确失败，不得假装支持。

---

## 5. 回滚总览

| 阶段 | 回滚动作 | 数据影响 |
|---|---|---|
| P0 准备 | revert 单函数 | 无 |
| P1 | 注销 `RunSweeper` 接线 | 已回收的终态不回滚（合法） |
| P2 | 注销三端点 + 回退状态机接线 | `unknown` 标记是证据，无需回滚 |
| P3 | 删除运行子命令 | 无服务端影响 |
| P4 | 不注册 `ServeSession` | 无 |
| P5 | 逐项 | 迁移类需另行回滚方案（不在本计划） |

---

## 6. Serve 实测前置条件（`docs/agent-design.md` §14.6 六项）

任一未完成，P4 不得开工。实测产物为**新文件**（建议 `docs/phase2-audit/PHASE2_A2_10_6_SERVE_MEASUREMENTS.md`），不改写 §14.x 既有结论。

| # | §14.6 项 | 通过标准 | 影响决策 |
|---|---|---|---|
| M1 | 进程树终止孤儿 | Job Object 与 taskkill 各杀一次，子进程全部退出 | P4 杀进程策略 |
| M2 | interactive 全链路 | serve→session→prompt→permission 事件→reply once→工具执行→会话继续，全程留档 | P4 是否可行 |
| M3 | stdout 是否流式 | 长任务日志实时到达（<2s 延迟样本） | 若被缓冲，改订阅 SSE |
| M4 | 是否需要 `--standalone` | 单 serve 无并发污染证据 | 启动参数 |
| M5 | 项目目录绑定 | session cwd 可控或 serve 启动 cwd 即项目根 | `RootPath` 如何传入 |
| M6 | permission 事件形态 | 真实抓取 1 样本：含 requestID/sessionID，可提取 `external_request_id` | 桥接 P4 的核心假设 |

已知可复用（§14.3 已测）：Basic 鉴权 `-u opencode:<password>`（Bearer 无效）、`GET /api/permission/request` 200、reply 路由存在。**这些仍是路由存在级证据，不等于全链路通过**，M2 是硬门。

---

## 7. N0 残余风险：无 fencing 时窗口不可清零

> 无 fencing token（每轮次单调递增的 epoch 写入仓库锁/远端）时，**无法证明零双执行窗口**，本计划不声称可以。

窗口构成：

```text
Worker 协程被长暂停/hibernate
  → 未在 expiry−margin 杀 runtime（硬截止定时器也依赖调度）
  → Hub sweep 在 expiry 后回收并重新分配
  → 新 Worker 在同一仓库启动
  → 旧 Worker 恢复运行（写被 Hub 谓词拒绝，但本地文件副作用已发生）
```

收敛上限（本计划可做到的全部）：

1. runtime 独立硬截止 `expiry − margin` 定时器杀进程树（与续租协程解耦，减少暂停共因）；
2. Hub 全部写带 `status='active'` + 租约谓词，旧 Worker 的 complete/fail/reply/reply-confirm 全拒；
3. LOST 后零写纪律（§2.4）；
4. sweep 回收 + attempt 串行，窗口 ≤ sweep 间隔 + claim 轮询。

**不可消除的部分**：旧 Worker 恢复后继续在仓库写文件直到硬截止定时器触发。彻底关闭需 fencing epoch（新轮次递增，仓库锁校验 epoch），列 P5 独立议题。风险等级与既有「多工具同改一仓」同级，不新开类别。

---

## 8. Claim 响应丢失恢复边界（任务书第 7 条）

| 情形 | attempt | execution | Worker 动作 | 恢复路径 |
|---|---|---|---|---|
| Claim 提交、响应丢失 | 消耗 1 | 已建，Worker 无 token | 标记存疑，不重试该轮，继续轮询 | 等 lease 到期 → sweep 回收 → 任务回 pending（或达上限 failed）→ Worker 正常再领 |
| Claim 未提交（断线在前） | 不消耗 | 无 | 按 ErrClaimOutcomeUnknown 处理同上 | 无需等待，下一轮 claim 即可 |
| Worker 崩溃带存疑标记 | 已消耗 | 同上 | 重启读 execstate：`Snapshot.Active()` 为真→phase=lost，清状态，不联系 Hub（无 token，S49） | 同第一行 |

恢复边界三条红线：① 不伪造 token、不猜 executionID；② 不因「存疑」重复 claim 同一任务（状态已非 pending，服务端拒绝，此为服务端保证非客户端纪律）；③ `attempt_count` 消耗 1 次不可申诉回滚，本期接受（中期幂等键在 P5）。

---

## 9. 测试用例全表（全部 NOT EXECUTED）

| 用例 | 阶段 | 对象 | 预期 |
|---|---|---|---|
| P0-T1..T15 | P0 准备 | `MustReleaseExecution` 真值表 | 15 组合释放判定正确 |
| P1-T1 | P1 | 正常回收 | 过期 execution 被结束，pending 审批取消，任务按去向落定 |
| P1-T2 | P1 | 续租先提交 | sweep 0 行，幂等 |
| P1-T3 | P1 | 回收先提交 | 后续续租 409 `lease_expired` |
| P1-T4 | P1 | 决策先于回收 | approved 记录已收尾（任务去向须经 U2 结论，由 P2-T5 断言） |
| P1-T5 | P1 | 审批过期 | pending→expired + 审计 1 条 |
| P1-T6 | P1 | 送达期限 | approved/rejected 未确认→unknown + 审计；迟到 confirm 覆盖 |
| P1-T7 | P1 | 双 Hub 双 sweep | 第二者 0 行，无重复审计 |
| P1-T8 | P1 | 坏行注入 | 非法状态任务只失败 1 次，审计 `reclaim.blocked_transition`，同批其余正常 |
| P1-T9 | P1 | 配置 `lease_sweep_interval_seconds=0/负数/超界` | 拒绝启动（报错） |
| P1-T10 | P1 | 关停顺序 | 停 sweep→停 HTTP→关库，无「关库后写」 |
| P1-T11 | P1 | 异常不崩溃 | 注入单轮错误，服务存活，下周期正常回收 |
| P1-T12 | P1 | 配置内部防御 | 直接构造 Interval=0 不 panic，回落 30s |
| P1-T13 | P1 | 超界配置拒绝启动 | lease_sweep_interval_seconds >300 启动报错 |
| P1-T14 | P1 | 同批重复扫幂等 | 四不变量（审计/execution/attempt/去向）二次 0 行 |
| P2-T1 | P2 | Create→waiting | 仅 opencode_permission 流转，同 execution 第二 pending 409 |
| P2-T2 | P2 | Approve | `waiting_approval→running`，reply-confirm 可写 evidence |
| P2-T3 | P2 | Reject | `waiting_approval→failed` + execution 结束 + 其余 pending 取消 |
| P2-T4 | P2 | 三条结束路径 unknown | 覆盖 confirmed 不动、reject 不改 status、二次结束 0 行 |
| P2-T5 | P2 | fail-closed（仅 U2 选 A 时断言 failed） | 回 pending 路径有 approved 未确认→failed(`approval_delivery_unknown`) |
| P2-T6 | P2 | wait 临界读 | execution 已结束时 wait 返回 200+终态（History） |
| P2-T7 | P2 | GET wait 纯读 | wait 后 `delivered_at` 仍 NULL，confirm 时写入 |
| P2-T8 | P2 | Decide 项目归档 | 409（`project_status_conflict`） |
| P2-T9 | P2 | approve 后取消 | Decide 拒绝（`cancel_requested=1` 谓词） |
| P2-T10 | P2 | LOST 后迟到结果拒绝 | 旧轮次迟到 complete/reply 在新轮次启动后被拒（409），不覆盖状态 |
| P2-T11 | P2 | 不确定不误标失败 | reply 结果未知时保持 unknown，不变 failed（U2 落定后断言） |
| P3-T1 | P3 | 正常领取执行 | claim→start→run→complete，日志落库 |
| P3-T2 | P3 | 续租七点 | R=10/5/2.6/2.5/1/0.25/0.1 与 R2.1 §2.1 表一致 |
| P3-T3 | P3 | 时钟偏差 ±20s | 只提前 LOST 或 409，不复活 |
| P3-T4 | P3 | 调度暂停注入（LOST 后零新请求，见 §3.2） | 唤醒后立即 LOST，零新请求 |
| P3-T5 | P3 | 单次挂起 | `remaining−margin` 内取消 |
| P3-T6 | P3 | Cancel | renew 409 `cancel_requested`→杀进程→Release |
| P3-T7 | P3 | Claim 存疑 | 标记存疑，不重该轮；任务回 pending 后再领 |
| P4-T1 | P4 | 批准路径 | reply once→工具执行→confirm{once} |
| P4-T2 | P4 | 拒绝路径 | reply reject→confirm{reject}→任务 failed |
| P4-T3 | P4 | 并发 permission | 串行排队，同 execution 始终 ≤1 pending |
| P4-T4 | P4 | SSE 断连重连 | 重连对账（`GET /api/permission/request`）无丢失 |
| P4-T5 | P4 | 失租不 reply | reply 前强制 renew 409→放弃 reply |

---

## 10. 工作量与实施顺序

| 阶段 | 内容 | 工作量（天） | 前置 | 独立验收门 |
|---|---|---|---|---|
| P0 准备 | 状态机纯函数 | 0.5 | 无（可先行，非阶段门） | 真值表绿 |
| **P1** | **Hub Sweep（第一道正式工程阶段门）** | 3 | U3 确认 | P1-T1..T14 绿 |
| P2 | 审批状态机+三端点 | 5 | U1/U2 确认 + P1 | P2-T1..T11 绿 |
| P3 | Worker W1 | 4 | P1 | pre_authorize E2E + P3-T2..T5 |
| P4 | Serve W2 | 5 | §14.6 实测 + P2 | G-P3→P4 + interactive E2E |
| P5 | 加固 | 3–5 | 逐项 | 逐项 |
| **合计** | | **17.5–22.5 天**（含 P0 准备 0.5 天） | | 不含等待评审/决策时间 |

固定顺序：`P0(准备，可先行) → P1(第一道正式门) → P2 → P3 → P4 → P5`。P3 可与 P2 并行（接口已定 P2 三端点契约先行冻结），联调须在 P1 后。合入顺序建议按单 PR/阶段提交，每阶段独立回滚（§5）。

---

## 11. 最终判定

| 项 | 结论 |
|---|---|
| 第一道正式工程阶段门 Hub Sweep（P1） | 已置首（无上游依赖，全部超时语义的执行者）；P0 仅纯函数准备，不计入阶段门 |
| W1/W2 边界 | §4 表 + 接口；W1 不碰审批、W2 不结束任务 |
| N0 | 无 fencing 时窗口不可清零，只可收敛（§7） |
| Claim 恢复边界 | §8：烧 1 次 attempt、等 sweep 回收、不猜 token |
| Sweep 坏行/审计 | §3.1 P1-T8/T11/T14：提交型收尾 + 谓词幂等 + 四不变量 |
| Serve 实测门 | §6 六项（M1–M6），未实测 P4 不开工 |
| 待确认 | U1=C1、U2=C3、U3=task_timeout（§1，不自行决定） |
| **是否可进入实现** | **CONDITIONAL PASS**：P0 准备可先行（非阶段门）；P1 第一道正式工程门须先定 U3；P2 须先定 U1/U2；P4 须先实测。**本计划不授权生产实现，\"做\"的授权须按阶段门另行确认** |

---

## 12. 未验证清单（全部 NOT EXECUTED）

1. 全部测试用例（P0-T1..P4-T5）均未执行（本轮未写代码、未跑构建）。
2. §14.6 六项实测（M1–M6）未执行（P4 硬门槛未过，禁止开工）。
3. 续租七点与调度暂停行为未实测（仅设计推演）。
4. 坏行收尾（I-4）、双 Hub 双 sweep 并发未运行验证。
5. `go test ./...` / `go vet ./...` 未运行。