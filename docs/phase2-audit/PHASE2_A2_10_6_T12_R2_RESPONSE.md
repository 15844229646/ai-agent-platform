# A2-10-6 / T12-R2：对 Muse 独立审查的逐项回应与设计修订

> 日期：2026-12-10
> 源码基线：`2d06c0f3f6226778751d42a389fc169cb9064910`
> 输入：`PHASE2_A2_10_6_T12_R1_PROTOCOL_DESIGN.md`、`PHASE2_A2_10_6_T12_R1_INDEPENDENT_REVIEW.md`、`PHASE2_A2_10_6_T12_PROTOCOL_DESIGN.md`
> 性质：**纯回应与设计修订**。不修改生产代码、SQL、迁移、配置、测试代码；不运行真实模型请求；不提交 Git；不修改 Muse 报告。
> 标记约定：**SOURCE VERIFIED**（源码直读）/ **DESIGN VERIFIED**（协议推演）/ **NOT EXECUTED**（未运行）。
> 结论：**CONDITIONAL PASS**（理由见 §10）。

---

## 0. 结论先行

### 0.1 任务书八问的答案

| # | 问题 | 答案 |
|---|---|---|
| 1 | 哪些 Muse 发现完全正确 | 新 P0 续租公式下限、GAP-1/2/3、`reply_status=''` 谓词缺失、ForceCancel 未查 RowsAffected、History 覆盖优先级未定义、`finished_at` 锚点错误、GET wait 写库、双 pending、approve/cancel 定序、`approval_granted` 无生产执行点，共 14 项（§1.3） |
| 2 | 哪些需要修正或补充 | 6 项：A-7「wait 不返回 expired」不成立；ForceCancel 重复审计风险被高估；C3「改变统计口径」当前无消费方；仅标 `unknown` 不足以阻止危险操作重放；Muse 的候选方案 (a) 单用仍不安全；(b) 会忙轮询（§1.4） |
| 3 | Muse 未发现的新问题 | 6 项：四个配置项完全无人消费；`LeaseSweepIntervalSecs` 无校验，接线即 panic 风险；Claim 响应丢失会烧掉一次 attempt；回收遇非法状态流转会永久卡死；`tool_outcome` 无列；409 无法区分「点晚了」与「并发决策」，共 6 项（§7） |
| 4 | 新 P0 的最终方案 | 自适应下限 `min(5s, remaining/4)` + 硬停止线 `remaining <= margin` + 单次请求超时 `min(5s, remaining-margin)` + `server_time` 时钟校准；安全边界是「宁可误判 LOST，不可误判存活」（§2） |
| 5 | GAP-1/2/3 实施依赖顺序 | GAP-1（sweep）→ 续租公式与 W1 执行循环（GAP-3 第一层）→ 审批状态机与三端点 → GAP-3 第二层（serve 适配器）→ GAP-2（可延后）（§9.1） |
| 6 | 执行循环与审批桥接的边界 | 循环拥有 claim/lease/runtime/结束上报；桥接只拥有 permission→create→wait→reply→confirm；两者通过 `ExecutionSession` 接口隔离，互不调用对方的 Hub 写接口（§4.4） |
| 7 | 完整分阶段实现计划 | Phase 0 决策 → P1 Hub 正确性 → P2 Sweep → P3 审批状态机 → P4 Worker W1 → P5 W2 桥接 → P6 加固（§9.2） |
| 8 | 能否进入下一轮 Muse 审查 | 可以。结论 CONDITIONAL PASS；下一轮重点复核 §2.3、§3.3、§5.5、§7（§10.8） |

### 0.2 R1 → R2 修订对照

| R1 章节 | R1 结论 | R2 处置 | 原因 |
|---|---|---|---|
| §2.2 续租公式 | `clamp(min(config, remaining/3), 5s, 60s)` | **推翻**，改为 §2.3 方案 | 下限在近到期区把重试推过到期线（Muse Q1 正确） |
| §2.3 认证/幂等 | 不变 | 保留 | 源码复核一致 |
| §2.4 `timeout ≤ lease` | 称可关闭原 P0 | **降级为必要不充分**，补三前提 | 依赖 sweep、时钟校准、过期传播（§2.8） |
| §2.5 LOST 分支 | `remaining ≤ 5s` | 改为 `remaining ≤ margin`，margin 动态 | 与公式同批改，避免阈值与公式打架 |
| §2.6 三谓词 | 不变 | 保留，补 `tasks.status`/`cancel_requested` 谓词 | 关闭 approve/cancel 窗口（§5.4、§6.2 P1-6） |
| §2.9 `approved → unknown` | 只标 `approved`，只改 `reply_status` | **扩展**：含 rejected；加 `reply_status=''`；加 fail-closed 任务结果；补 F.10 期限 | 仅标记不能阻止重放（§5） |
| §3 `MustReleaseExecution` | 修正公式 | 保留 | 复核一致，差异 3 处 |
| §4 O-1 | 采用 `/worker/executions/{id}/…` | 保留；wait 改用 History 授权 | R1 的 Scope 授权与「临界可读」自相矛盾（§6.2 P1-3） |
| §5 O-2 | 不新增 list；5 条前提 | 保留；P2/P5 仍不满足，且新增 4 个死配置 | §3.6、§7 |
| §6 O-3 | 窗口用 `task.finished_at` | **改为 `execution.ended_at`** | 回 pending 时 `finished_at` 为 NULL（Muse 正确） |
| §7 Schema | 可独立评审 | 保留；补 `tool_outcome` 无列的事实 | §5.6、§7 |
| §10 结论 | CONDITIONAL PASS，无新 P0 | **承认新 P0**，设计关闭后仍 CONDITIONAL PASS | 新增 4 项前置决策 |

### 0.2.1 输入文件状态（必须知道）

| 文件 | 状态 | 说明 |
|---|---|---|
| `PHASE2_A2_10_6_T12_PROTOCOL_DESIGN.md` | **就地修订版，非原件** | mtime 05:51:06，含本轮才加入的 F.9 / F.10 / G.0.1 / G.6 / I.6；原件未被 Git 跟踪，本地无法精确恢复（见 `PHASE2_A2_10_6_T12_R2_FILE_VERIFICATION.md`） |
| `PHASE2_A2_10_6_T12_R1_PROTOCOL_DESIGN.md` | 完整 | R1 定向修订 |
| `PHASE2_A2_10_6_T12_R1_INDEPENDENT_REVIEW.md` | 完整，未修改 | Muse 审查报告，本轮只读 |

因此本文引用「T12 §F.9 / §F.10」时，指的是**当前修订版**中的同名小节，不是已不存在的原件。R1 与 Muse 报告的小节号不受影响。若后续需要「原始 T12」作为基线，必须先按核验报告 §四 重建并标注 RECONSTRUCTED，不能把当前文件当原件引用。

### 0.3 本轮判定

- 新 P0（续租公式）：**设计关闭**，实现 NOT EXECUTED。
- GAP-1 / GAP-3：**仍是实现级 P0**，本轮给出可运行规格，但未接线。
- GAP-2：维持 P1，可延后；但必须删除误导性注释。
- 7 项 P1：全部给出处置；其中 P1-1/2/5/6/7 阻塞桥接实现，P1-3/4 在端点设计内关闭。
- Muse 报告：主体正确，6 处需修正（§1.4）；不接受其「R1 无新 P0」的自评，也不接受其「ForceCancel 重复审计是真实 P1 风险」的定级。

---

## 1. 复核基线与新增事实

### 1.1 复核方法

- 对 Muse 每个结论做两件事：回到源码确认「事实是否存在」，再判断「后果是否成立」。
- 只使用当前工作树（HEAD `2d06c0f3…`），未切换分支、未改文件。
- 行号以本轮直读为准；Muse 报告的行号为近似值，个别偏移不影响结论。

### 1.2 新增源码事实（S35–S52）

| # | 事实 | 证据 | 对设计的影响 |
|---|---|---|---|
| S35 | `endExecutionWithVerifier` 在单事务内依次：校验归属 → 读任务 → `ValidateTransition` → `store.End` → `cancelPendingApprovalsTx` → `updateTaskAfterEnd` | `internal/execution/service.go:587-657`（End 629、cancel 635） | `unknown` 补写只能插在 635 之后、640 之前 |
| S36 | `ForceCancelExpired` 结束 execution 的 UPDATE 带 `WHERE id=? AND status='active'`，但**不读 RowsAffected**；随后无条件把任务置 cancelled | `internal/execution/reclaim.go:300-380` | 防御性缺口成立，但重复审计风险需重新评估（§5.7） |
| S37 | `DecideApproval` 用 `VerifyExecutionScopeTx`（只查三级归属，**不查 active/租约**），再读记录判 pending，到期分支写 expired，最后条件 UPDATE（含 `EXISTS … status='active'`）；**全程不迁移 `tasks.status`** | `internal/execution/execution_approvals.go:696-806`（UPDATE 765、EXISTS 284） | P1-7 成立；批准/拒绝必须补任务流转 |
| S38 | `CreateApproval` 校验项目 active + execution active，插入记录与审计；**不迁移 `tasks.status`，也不阻止同一 execution 出现第二个 pending** | 同上 `492-625` | 双 pending 与 `waiting_approval` 从未被写入的根因 |
| S39 | `WaitApproval` 每轮重读，若 `expires_at` 已到则调用 `expireApprovalIfDue` 写 expired 并返回；其 `readApprovalForWait` 用 `VerifyExecutionScopeTx`（不查 active/租约） | 同上 `812-884`、`886-935` | **直接推翻 Muse A-7 的「wait 不返回 expired」**；但无人 wait 时仍不会过期 |
| S40 | 长轮询兜底 2s；等待期间不持有长事务 | 同上 `49-52` | 设计可沿用 |
| S41 | `reply_status` 默认 `''`，CHECK 含 `'unknown'`；生产代码**没有任何写入 `'unknown'` 的语句** | `database/migrations/00001_init.sql:357-358`；全仓 grep | `unknown` 是纯设计态 |
| S42 | `ReclaimExpiredExecution` 用 `ValidateTransition(current,next)` 守卫；失败即返回 error，execution 已在本事务内被结束 → 事务回滚，行仍是 active+过期 | `internal/execution/reclaim.go:44-190`（校验 128） | 非法状态会让该行每个周期都失败，永久卡死（§7 N4） |
| S43 | `TaskTimeoutSeconds`、`CancelGraceSeconds`、`AgentOfflineAfterSecs`、`LeaseSweepIntervalSecs` 在 `internal/`、`services/`、`workers/` 的生产代码中**只有定义、默认值和校验，零消费点** | 全仓 grep（四个名字的命中全部在 `config.go`） | 超时语义整体未接线，范围比 R1 说的 GAP-1 更大（§3.6） |
| S44 | `LeaseSweepIntervalSecs` 没有任何区间校验 | `internal/config/config.go:125-158` | 若直接 `time.NewTicker(0)` 会 panic（§3.6） |
| S45 | `WriteTx` = `db.BeginTx(ctx,nil)`；DSN 带 `_txlock=immediate`，写事务在 BEGIN 时即持写锁 | `internal/database/tx.go:54-55`、`database.go` DSN | 两个写事务不可能交错读改写；Muse 的 ForceCancel 竞争场景不成立（§5.7） |
| S46 | Worker 唯一已实现的运行时是 `opencode run <prompt> --format json` 单次进程；**没有 serve、没有 SSE、没有 permission reply** | `workers/windows/internal/runtime/opencode/runner.go:294-352`；`docs/agent-design.md` 9.1/9.2/14.2/14.6 | GAP-3 不是「缺一个 while 循环」，而是「缺一层运行时」（§4.1） |
| S47 | Worker CLI 仅 help/version/check-config/check-hub/pair/heartbeat/status；`Client.Renew`、`opencode.NewRunner` 生产调用点为 0 | `workers/windows/main.go:31-95`；全仓 grep | 与 R1 一致 |
| S48 | Windows `proc` 用 Job Object + `KILL_ON_JOB_CLOSE`；Worker 进程死亡时句柄关闭，子进程树随之终止 | `workers/windows/internal/proc/proc_windows.go:52-117,172-191` | Worker 重启无需按 PID 杀旧 serve；只需清本地状态（§4.5） |
| S49 | Claim 在同一个 UPDATE 里 `attempt_count = attempt_count + 1`，响应丢失后 token 不可恢复 | `internal/execution/service.go:153-204` | 丢响应会烧掉一次 attempt（§7 N3） |
| S50 | Worker 客户端已有 `IsLeaseLost`（execution_ended/lease_expired/not_lease_holder/execution_not_found）与 `IsCancelRequested` | `workers/windows/internal/client/types.go` | 续租错误分类可直接复用（§2.7） |
| S51 | `Outcome` 只有 review/failed/cancelled/abandoned，没有 `timed_out`；`TaskTimeoutSeconds` 无人消费 | `internal/execution/store.go:40-49` | T12 里「总时长受 task_timeout 约束」当前不成立（§3.6） |
| S52 | 前端 `apps/web/src` 对 `reply_status` / `reply_confirmed_at` 的引用为 0 | 全目录 grep | C3 的「统计口径变更」当前只影响 API 消费方，不影响现有 UI（§8） |

### 1.3 Muse 完全正确的发现（逐项确认）

| # | Muse 发现 | 复核结论 | 证据 |
|---|---|---|---|
| 1 | 新 P0：公式下限在 `remaining < 15s` 时把重试推过到期线 | **正确** | `remaining=10s` 时 `remaining/3=3.33s`，被 5s 下限拉到 5s；一次 5s 的 Hub 停顿即踩线 |
| 2 | GAP-1：`ReclaimAllExpired` 零调用、Hub 无 ticker | **正确** | `reclaim.go:194`；`main.go:160-173` |
| 3 | GAP-1 补充：`ForceCancelExpired` 同样零生产调用 | **正确** | 仅测试调用 |
| 4 | GAP-2：心跳响应无 `abandon_task_ids`，注释承诺不存在 | **正确** | `internal/httpapi/workers.go:100-104`；`reclaim.go:39-40` |
| 5 | GAP-3：Worker 无执行循环 | **正确** | §1.2 S47 |
| 6 | §2.9 谓词缺 `reply_status=''` | **正确** | R1 SQL 只带 `reply_confirmed_at IS NULL` |
| 7 | ForceCancel 结束 UPDATE 未查 RowsAffected | **事实正确**，风险定级见 §5.7 | S36 |
| 8 | History 覆盖 `unknown` 的优先级未定义 | **正确** | R1 §6.3 未写 |
| 9 | reply-confirm 窗口锚点不能用 `task.finished_at` | **正确** | 回 pending 时 `finished_at` 为 NULL（`reclaim.go:140-142`） |
| 10 | wait 用 GET 却写 `delivered_at`，语义不纯 | **正确** | R1 §4.3 表注 |
| 11 | 双 pending 无 DB 约束、状态机禁止 waiting→waiting | **正确** | `00001_init.sql:368` 是普通索引；`state.go:70-89` |
| 12 | approve 先于 cancel 后 Worker 处置未定序 | **正确** | R1 §2.8 时序 9 只承认窗口，未给动作 |
| 13 | `approval_granted` 转换无生产执行点 | **正确** | 全仓 grep 仅状态表引用 |
| 14 | Decide 不查 `projects.status`，Create 查 | **正确** | `execution_approvals.go:580` vs `765` |

### 1.4 Muse 需要修正或补充的 6 处

| # | Muse 的说法 | 实际 | 为什么重要 |
|---|---|---|---|
| 1 | A-7：「R1 §2.7 的 wait 返回 expired 在当前代码下不成立」 | **不成立**。`WaitApproval` 在 `expires_at` 到点时会写 expired 并返回（S39）。真正不成立的是「无人 wait/decide 时也会自动过期」 | 不能据此否定整个超时传播机制，只需补 sweep 兜底 |
| 2 | 「ForceCancel 的重复审计风险真实存在（P1）」 | **定级过高**。`WriteTx` 是 IMMEDIATE，ForceCancel 从 BEGIN 就持写锁；endExecution 不可能在它读完之后插入提交（S45）。RowsAffected 缺失应在意的是「已结束但任务仍占用」的脏状态，不是重复审计 | 避免把 P2 卫生问题升成 P1 阻塞项 |
| 3 | C3「改变历史统计口径」 | 当前前端零引用 `reply_status`（S52）；变更只影响 API 合同与未来的报表 | C3 可从「产品阻塞」降为「合同确认」 |
| 4 | 「§2.9 只影响 UI 显示『已批准待送达』」 | **不足**。若只标记 unknown 而任务按原逻辑回 pending，下一次执行会重放同一个危险操作。必须 fail-closed（§5.5） | 这是安全问题，不是显示问题 |
| 5 | 候选方案 (a) `min(5s, remaining/4)` 即可修复 | 单用仍会在 `remaining=6s` 时安排 1.5s 间隔、在最后 1s 内发请求；必须同时有硬停止线与单次请求超时（§2.3） | 否则只是把矛盾从 5s 挪到 1.5s |
| 6 | 候选方案 (b)「取消下限、按比例调度」 | 会产生 `remaining=0.3s → 100ms` 的忙轮询，且在到期瞬间制造请求风暴；必须有 250ms 硬底与停止线 | 方案 (b) 不能单独采用 |

---

## 2. A. 续租公式（Muse 新 P0）

### 2.1 问题重述与量化

R1 的公式是：

```text
interval = clamp(min(worker_config, remaining / 3), 5s, 60s)
remaining <= 5s  -> LOST
```

两个独立缺陷：

1. **下限覆盖了比例**：`remaining < 15s` 时 `remaining/3 < 5s`，5s 下限使间隔大于剩余时间的三分之一；`remaining < 5s` 时下一次请求必然安排在到期之后。
2. **LOST 阈值与下限同为 5s**：进入 `remaining ∈ (5s,15s)` 后，公式已经无法保证一次重试能在到期前完成，但协议仍允许继续；进入 `≤5s` 时又直接判死，等于「给了一次不可能成功的重试，然后立刻放弃」。

量化（Hub 停顿 = 6s，与 Muse A-2 同构）：

| remaining | R1 间隔 | 第一次重试后剩余 | 结果 |
|---|---|---|---|
| 15s | 5s | 10s | 若 Hub 停顿 6s，请求在 T+11s 到达，仍在期内；勉强 |
| 10s | 5s | 5s | 若停顿 6s，到达时已过期 |
| 6s | 5s | 1s | 第二次必然过期 |
| 3s | 5s | -2s | 请求直接落在到期后 |

### 2.2 两种候选方案的独立验证

| 方案 | 行为 | 连续失败 | 网络延迟 | Hub 超时 | 调度暂停 | 时钟偏差 | remaining<15s | 到达即过期 | 结论 |
|---|---|---|---|---|---|---|---|---|---|
| Muse (a) `min(5s, remaining/4)` | 间隔随剩余缩小，但无停止线 | 会一直重试到 0，最后一次必失败 | 未预留 RTT，仍可能踩线 | 超时请求占满剩余窗口 | 唤醒后按旧间隔发请求 | 无校准，正偏差会提前判死、负偏差会踩线 | 间隔 1.5–3.75s，比 R1 好 | 会发生，且无明确放弃点 | **不充分** |
| Muse (b) 无下限、纯比例 | `remaining/3` | 间隔趋近 0，忙轮询 | 同上 | 同上 | 同上 | 同上 | 0.3–5s，抖动大 | 会发生 | **不可接受** |
| R2 方案：自适应下限 + 硬停止线 + 请求超时 + 时钟校准 | 见 §2.3 | 在停止线前停止，不再发 | `margin` 覆盖 3×RTT | 单次请求超时 ≤ `remaining-margin` | 唤醒后立即重算，过期即 LOST | 用心跳 `server_time` 校准；偏差只会导致误判 LOST | 停止线优先，不会盲目重试 | 设计上不发生；即使发生也被 Hub 谓词拒绝 | **采用** |

结论：Muse 的 (a) 是正确方向但不完整；(b) 不能采用。R2 采用 **(a) + 停止线 + 单次请求超时 + 时钟校准**，并把「安全边界」从「间隔多大」改为「什么时候必须停」。

### 2.3 选定方案：四条规则

| 规则 | 定义 | 作用 |
|---|---|---|
| R-A1 时钟校准 | `offset = server_time - (sendAt + rtt/2)`，取最近 60s 内 RTT 最小的样本；`remaining = lease_expires_at - (localNow + offset)` | 消除 Worker/Hub 时钟偏差；偏差只会让估算更保守或更激进，见 §2.6 |
| R-A2 自适间隔 | `interval = min(config, remaining/3)`；`floor = min(5s, remaining/4)`；`interval = max(interval, floor, 250ms)`；抖动只向下 0–10% | 正常期 60s；近到期自动缩短；250ms 防忙轮询 |
| R-A3 硬停止线 | `margin = clamp(3*rtt, 2s, 5s) + driftAllowance`；`remaining <= margin` → **立即 LOST，不再发请求** | 保证最后一次请求一定在到期前留出往返余量 |
| R-A4 单次请求超时 | `attemptTimeout = min(5s, remaining - margin)`；`< 500ms` 则不发，直接 LOST | 防止一个挂起的请求悄悄吃掉最后的租约 |

`driftAllowance`：`offsetAge <= 30s` 时为 0；否则 `min(5s, offsetAge/30)`。本地部署（127.0.0.1）下 `margin≈2s`；跨机部署下随 RTT 放大。

**为什么不再用固定 5s 下限**：5s 是「防忙轮询」的工程值，不是安全边界。安全边界必须是「剩余时间是否还容得下一次请求」，这只能由 `margin` 与 `attemptTimeout` 表达。

### 2.4 完整伪代码

```go
// LeaseState 只由续租协程与心跳回调读写；lost/cancelling 用 atomic。
type LeaseState struct {
    mu        sync.Mutex
    expiresAt time.Time      // Hub 返回的绝对到期时间（Hub 时钟）
    offset    time.Duration  // Hub 时钟 - 本地时钟
    rtt       time.Duration  // 最近一次校准样本的 RTT
    offsetAt  time.Time      // 校准样本的接收时间
    lost      atomic.Bool
    cancelling atomic.Bool
}

func (state *LeaseState) remaining(now time.Time) time.Duration {
    return state.expiresAt.Sub(now.Add(state.offset))
}

func (state *LeaseState) margin(now time.Time) time.Duration {
    base := clampDuration(3*state.rtt, 2*time.Second, 5*time.Second)
    age := now.Sub(state.offsetAt)
    drift := time.Duration(0)
    if age > 30*time.Second {
        drift = minDuration(5*time.Second, age/30)
    }
    return base + drift
}

// observeHeartbeat 由 HeartbeatRunner 的样本回调驱动。
func (state *LeaseState) observeHeartbeat(sentAt, serverTime, receivedAt time.Time) {
    rtt := receivedAt.Sub(sentAt)
    candidate := serverTime.Sub(sentAt.Add(rtt / 2))
    state.mu.Lock()
    defer state.mu.Unlock()
    // 只接受更小的 RTT，或旧样本超过 60s 已不可用。
    if rtt <= state.rtt || receivedAt.Sub(state.offsetAt) > 60*time.Second {
        state.offset = candidate
        state.rtt = rtt
        state.offsetAt = receivedAt
    }
}

func renewLoop(ctx context.Context, hub HubClient, executionID, token string,
    state *LeaseState, maxInterval time.Duration) {

    timer := time.NewTimer(0)
    defer timer.Stop()

    for {
        now := time.Now()
        remaining := state.remaining(now)
        margin := state.margin(now)

        // 规则 R-A3：停止线优先于任何间隔。
        if remaining <= margin {
            state.lost.Store(true)
            return
        }

        // 规则 R-A2：比例间隔 + 自适应下限 + 250ms 硬底。
        interval := minDuration(maxInterval, remaining/3)
        floor := minDuration(5*time.Second, remaining/4)
        if interval < floor {
            interval = floor
        }
        if interval < 250*time.Millisecond {
            interval = 250 * time.Millisecond
        }
        interval -= time.Duration(rand.Int63n(int64(interval/10) + 1)) // 只向下抖动

        if !timer.Stop() {
            select { case <-timer.C: default: }
        }
        timer.Reset(interval)

        select {
        case <-ctx.Done():
            return
        case <-timer.C:
        }

        if state.lost.Load() {
            return
        }

        now = time.Now()
        remaining = state.remaining(now)
        margin = state.margin(now)
        attemptTimeout := minDuration(5*time.Second, remaining-margin)
        if attemptTimeout < 500*time.Millisecond {
            state.lost.Store(true)
            return
        }

        attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
        expiresAt, err := hub.Renew(attemptCtx, executionID, token)
        cancel()

        if err == nil {
            state.mu.Lock()
            state.expiresAt = expiresAt
            state.mu.Unlock()
            continue
        }

        switch classifyRenewError(err) {
        case RenewRetry: // 5xx / 超时 / 连接拒绝：下一轮按更小的 remaining 自动加速
            continue
        case RenewLost: // lease_expired / execution_ended / not_lease_holder / 404
            state.lost.Store(true)
            return
        case RenewCancelling: // cancel_requested
            state.cancelling.Store(true)
            return
        case RenewAuthLost: // 401/403：Token 失效，停止一切并提示重新配对
            state.lost.Store(true)
            return
        default: // 400 等协议错误：fail-closed
            state.lost.Store(true)
            return
        }
    }
}
```

### 2.5 九个场景逐一推演

| # | 场景 | 推演 | 结果 |
|---|---|---|---|
| A-1 | 正常续租 | remaining 300s，间隔 60s；每次成功后 remaining 回到 300s | 余量恒 ≥ 80%，无额外请求 |
| A-2 | 断网 285s 后恢复 | 恢复时 remaining≈15s；间隔 `min(60,5)=5s`，floor `3.75s` → 5s；发送前 attemptTimeout=`min(5,13)=5s`；若 Hub 停顿 6s，请求超时，剩余 10s；下一轮间隔 3.33s，再试；剩余 6.7s 时仍 > margin，再试；剩余 3.6s 时停止 | 最多 3 次尝试，**不会把请求安排在到期后** |
| A-3 | Worker 时钟慢 20s | 估算 remaining 比真实多 20s → 可能在真实到期后才发请求 → Hub 409 → LOST | 失败模式是「晚发现」，不会复活 |
| A-3b | Worker 时钟快 20s | 估算 remaining 比真实少 20s → 提前 LOST | 失败模式是「早放弃」，安全 |
| A-4 | 单次续租 5xx | 下一轮 remaining 更小 → 间隔更短，自动加速；不重置失败计数也不需要 | 不会因指数退避错过窗口 |
| A-5 | 单次请求挂起 | `attemptTimeout ≤ remaining-margin`，到点取消；若服务端其实已提交，租约被延长但 Worker 已 LOST 并杀进程 | 安全；多余租约由 sweep 回收 |
| A-6 | Worker 调度暂停 2 分钟 | 唤醒后 `time.Now()` 已推进，remaining 可能为负 → 立即 LOST，不发请求 | 不会「醒来后继续跑」 |
| A-7 | 剩余 < 15s | 停止线优先；若 remaining > margin，间隔按 `remaining/3` 与 `remaining/4` 取大，最小 250ms；每次发送前重算 | 不会出现 R1 的 5s 固定间隔 |
| A-8 | 请求到达 Hub 时已过期 | `Renew` 的 `lease_expires_at > now` 谓词不成立 → 0 行 → 409 `lease_expired` → LOST | 不可能复活（S22） |
| A-9 | 心跳也失败、offset 变旧 | `driftAllowance` 随 offsetAge 增长（上限 5s），margin 变大 → 更早 LOST | 失败方向安全 |

### 2.6 安全边界证明

设真实剩余为 `R`，估算剩余为 `R' = R + e`，其中 `e` 是时钟偏差与 RTT 估计误差之和。

1. **发送条件**：只有 `R' > margin` 才发送。
2. **停止条件**：一旦 `R' <= margin` 就 LOST。
3. **请求超时**：`attemptTimeout <= R' - margin`。

若 `|e| <= margin/3`（由「最小 RTT 样本 + driftAllowance」保证其量级），则：

- 最后一次发送时 `R >= R' - |e| > margin - margin/3 = 2margin/3 > 0`，请求在真实到期前发出。
- 请求最多占用 `R' - margin`，到达 Hub 时真实剩余至少 `R - (R' - margin) = margin - e > 0`。
- 若仍因极端延迟过期，Hub 的 `lease_expires_at > now` 谓词拒绝，结果为 409，不会复活。

因此，**任何单点误差只会导致「误判 LOST」，不会导致「过期后仍被视为存活」**。这就是本方案的安全边界，也是它优于 Muse 两个候选的地方：候选 (a)/(b) 都没有把「停止」写成协议的一部分。

> 说明：`|e| <= margin/3` 不是可测量的硬保证，而是设计目标；实现期必须用「最小 RTT 样本 + driftAllowance」把它压到 margin 的量级。若部署环境时钟漂移超过该量级，结果仍是 fail-closed（提前 LOST 或 409），不会产生双执行。

### 2.7 错误分类与 LOST 动作

| Hub 结果 | 分类 | 动作 |
|---|---|---|
| 200 | 成功 | 更新 `expiresAt`，继续 |
| 5xx / 连接拒绝 / 超时 | `RenewRetry` | 下一轮按更小 remaining 重算；不改变本地阶段 |
| 409 `lease_expired` / `execution_ended` / `not_lease_holder`；404 | `RenewLost` | LOST：停续租、停审批等待、**不发任何 reply**、杀 runtime 进程树、`execstate` 标 `lost`、不调用 complete/fail/release |
| 409 `cancel_requested` | `RenewCancelling` | 杀 runtime 进程树；尝试 `Release(reason="cancel_requested")`（租约仍有效时服务端会置 cancelled）；失败则交给 sweep |
| 401/403 | `RenewAuthLost` | 停止一切；提示重新配对；不重试 |
| 400 / 其他 4xx | 协议错误 | LOST（fail-closed），记录审计日志 |

分类直接复用 `client.IsLeaseLost` / `client.IsCancelRequested`（S50），不新造错误码。

### 2.8 与原 P0-1 的关系

`timeout ≤ lease` 仍然保留，但它只是**必要条件**。完整的安全性由四项共同保证：

1. Sweep 必须运行（否则窗口承诺没有执行者）；
2. Worker 必须持续续租（W1）；
3. `remaining` 必须经过时钟校准（§2.3 R-A1）；
4. 审批过期必须有传播路径（Worker wait 已具备，sweep 兜底）。

缺任何一项，`timeout ≤ lease` 都只是纸面不变式。这也是 R2 把 R1 §2.4 从「可以关闭原 P0」降级为「必要不充分」的原因。

---

## 3. B. Hub Sweep

### 3.1 现状（SOURCE VERIFIED）

| 项 | 事实 |
|---|---|
| 调度器 | Hub `main.go` 只有 HTTP goroutine 与信号等待，没有 ticker |
| `ReclaimAllExpired` | 定义在 `reclaim.go:194`，全仓零调用 |
| `ForceCancelExpired` | 定义在 `reclaim.go:300`，仅测试调用 |
| `LeaseSweepIntervalSecs` | 只出现在 `config.go:34,52`，无读取点、无校验 |
| 关闭路径 | `signal` → `httpServer.Shutdown(10s)` → `defer db.Close()` |
| 事务 | 每次回收独立 `WriteTx`（IMMEDIATE） |

### 3.2 调度规格（可直接实现）

| 项 | 规格 |
|---|---|
| 位置 | 领域包 `internal/execution/sweep.go`；`main.go` 只负责启动/停止 |
| 并发模型 | **进程内单 goroutine**；`RunSweeper` 内部顺序执行，天然不重入 |
| 启动首扫 | goroutine 启动后**立即执行一次**，然后再进入 ticker；不阻塞 HTTP 启动 |
| 周期 | `LeaseSweepIntervalSecs`，默认 30s，实现前补校验 `5..300` |
| 重入防护 | `atomic.Bool` CAS；即使未来被 HTTP 管理端点调用，也只会跳过而非并行 |
| 单轮超时 | 不额外包 `context.WithTimeout`；所有 SQL 走传入的 ctx，关停时整体取消 |
| 错误处理 | 每个阶段独立执行；失败只记 `Warn`（含阶段名与计数），不退出、不清空其他阶段 |
| 重试 | 失败阶段下一周期自然重试；单条回收失败不阻塞同批其他条（`ReclaimAllExpired` 已具备） |
| 超时告警 | 记录本轮耗时；`> interval` 时 `Warn`，并说明 tick 会被丢弃（Go ticker 通道容量 1） |
| 停机 | `stopSweep()` → 等 `sweepDone`，最多 5s；必须在 `db.Close()` 之前 |
| 多实例 | 两个 Hub 各跑一个 ticker 也安全：所有写都有条件谓词，重复执行幂等 |

### 3.3 四个阶段与 SQL

阶段顺序固定：先结束执行，再清理审批，最后做纯证据修正。

#### Phase 1：回收过期租约

直接调用现有 `ReclaimAllExpired(ctx, batchLimit)`，batch 默认 100。它已经做到：

- 条件结束 `status='active' AND lease_expires_at <= now`；
- 取消 pending 审批；
- 按 cancel / max_attempts / 其他决定任务去向；
- 单事务、逐条独立。

#### Phase 2：强制取消超宽限期

新增查询（当前不存在）：

```sql
SELECT id FROM tasks
 WHERE status IN ('claimed','running','waiting_approval')
   AND cancel_requested = 1
   AND cancel_requested_at IS NOT NULL
   AND cancel_requested_at <= ?
 ORDER BY cancel_requested_at ASC
 LIMIT ?;
```

逐条调用 `ForceCancelExpired(ctx, taskID, graceSeconds)`，并把 `RowsAffected` 检查补进该函数（§5.7）。

#### Phase 3：逻辑过期审批

```sql
UPDATE task_approvals
   SET status = 'expired',
       decided_at = ?,
       decision_note = 'approval expired',
       updated_at = ?
 WHERE id IN (
       SELECT id FROM task_approvals
        WHERE status = 'pending'
          AND expires_at <= ?
        ORDER BY expires_at ASC
        LIMIT ?
 )
RETURNING id, task_id;
```

对每个返回行写 `approval.expired` 审计。0 行则不写审计（与 `cancelPendingApprovalsTx` 同一模式）。

#### Phase 4：已决策但超过送达期限

```sql
UPDATE task_approvals
   SET reply_status = 'unknown',
       updated_at = ?
 WHERE id IN (
       SELECT id FROM task_approvals
        WHERE status IN ('approved','rejected')
          AND reply_confirmed_at IS NULL
          AND reply_status = ''
          AND expires_at <= ?
        ORDER BY expires_at ASC
        LIMIT ?
 )
RETURNING id, task_id, status;
```

`cutoff = now - approvalDeliveryGrace`，`approvalDeliveryGrace = 60s`（沿用 T12 F.10；先做常量，后续可配置）。
对每个返回行写 `approval.reply_unconfirmed` 审计，`details.reason='delivery_deadline'`。

**与 §5.4 的确认窗口不是同一件事**：本节是「审批自身 deadline 已过 + 60s 仍无确认」的观察点；§5.4 是「execution 已结束后，Worker 还能补发确认」的授权窗口（3600s）。前者先触发不会封死后路，因为 confirm 谓词允许覆盖 `unknown`（§5.4）。若产品要求两者一致，应把本阶段 cutoff 改为 `execution.ended_at + confirm_window`；本轮保留 approval deadline 口径，理由是它不依赖 execution 何时结束。

> 注意：Phase 4 只改证据，不改任务。若任务仍 `waiting_approval`，Worker 的 wait 会读到 approved（或 rejected），继续 reply/confirm；confirm 可以覆盖 unknown（§5.4）。若 Worker 已死，租约到期后 Phase 1 收尾。

### 3.4 与续租、决策、取消的并发矩阵

| 竞争对 | 谓词 | 谁先提交 | 结果 |
|---|---|---|---|
| Sweep 回收 vs 续租 | 回收 `lease_expires_at <= now`；续租 `lease_expires_at > now` | 续租先 | 回收 0 行，幂等退出 |
| 同上 | 同上 | 回收先 | 续租 0 行 → 409 `lease_expired` |
| Sweep 回收 vs 决策 | 回收结束 execution；决策 EXISTS `status='active'` | 决策先 | 审批 approved；回收照常结束；随后 Phase 1 的 unknown 补写把 approved 未确认置 unknown，并按 fail-closed 改任务 |
| 同上 | 同上 | 回收先 | 决策 409 `execution_ended`；pending 已被取消 |
| Sweep 取消 vs 决策 | `LockTaskForCancel` 会取消 pending | 取消先 | 决策 409（pending 已 cancelled） |
| 同上 | 同上 | 决策先 | approved；取消置 `cancel_requested=1`；Worker 在下一次强制续租时看到 409，不 reply |
| Sweep 过期 vs Worker wait 过期 | 两者都 `status='pending' AND expires_at<=now` | 任一方先 | 另一方 0 行；审计只对实际更新行写一次 |
| Sweep 送达期限 vs 迟到 confirm | 期限写 `reply_status=''`；confirm 允许 `''|unknown` | confirm 先 | 期限更新 0 行 |
| 同上 | 同上 | 期限先 | confirm 覆盖 unknown，审计记录纠正链 |
| 双 Hub 双 sweep | 全部条件更新 | 任意 | 第二者 0 行；无重复审计 |

### 3.5 接线位置（Hub 生命周期）

```go
// services/hub/cmd/hub/main.go（示意，不落代码）

taskService := execution.NewService(...)

sweepCtx, stopSweep := context.WithCancel(context.Background())
sweepDone := make(chan struct{})
go func() {
    defer close(sweepDone)
    taskService.RunSweeper(sweepCtx, execution.SweepOptions{
        Interval:     time.Duration(appConfig.LeaseSweepIntervalSecs) * time.Second,
        BatchLimit:   100,
        CancelGrace:  time.Duration(appConfig.CancelGraceSeconds) * time.Second,
    })
}()

// ... HTTP 启动 ...

case <-shutdownSignals:
    stopSweep()
    select {
    case <-sweepDone:
    case <-time.After(5 * time.Second):
        logger.Warn("lease sweep did not stop within 5s")
    }
// 然后 httpServer.Shutdown；defer db.Close() 最后执行
```

顺序理由：

1. 先停 sweep，避免关停期间继续写库；
2. 再停 HTTP，让在途请求正常结束；
3. `db.Close()` 是更早注册的 defer，LIFO 保证最后执行。

### 3.6 新发现：四个死配置与一个未校验配置

| 配置 | 现状 | 后果 | 处置 |
|---|---|---|---|
| `lease_sweep_interval_seconds` | 无调度、无校验 | 接线时若为 0 会 `time.NewTicker(0)` panic | Phase 2 补校验 5–300，并在 `RunSweeper` 里对 `<=0` 回落 30s |
| `cancel_grace_seconds` | 只被校验，无消费者 | 取消宽限期不生效 | Phase 2 的 Phase 2 阶段使用 |
| `task_timeout_seconds` | 只被校验，无消费者；`Outcome` 无 `timed_out` | T12 的「总时长受 task_timeout 约束」不成立 | 新增 GAP-5；要么在 sweep 增加「超时任务 → failed(execution_timeout)」，要么从文档删除该承诺。**本任务不擅自实现** |
| `agent_offline_after_seconds` | 只被校验，无消费者 | Worker 死后 agent 永远 online/busy，UI 误判 | 新增 GAP-6；建议 sweep 第五阶段，但属独立范围 |

这四个不是本设计引入的，但会直接影响「超时语义是否成立」。T12/R1 只点了 GAP-1，范围偏窄。

### 3.7 不做什么

- 不引入外部调度框架、不引入分布式锁；
- 不做「精确一次」；所有阶段都是「至少一次 + 条件幂等」；
- 不在 sweep 里发 HTTP 请求（Hub 从不主动调 Worker/OC）；
- 不在 sweep 里重建审批或执行。

---

## 4. C. Worker 执行循环

### 4.1 现状：三层缺口，不是一层

| 层 | 现状 | 证据 |
|---|---|---|
| L1 循环 | CLI 只有 6 个命令，claim/start/renew/complete 无主流程 | S47 |
| L2 续租 | `Client.Renew` 已实现，生产零调用 | S47 |
| L3 运行时 | 唯一实现是 `opencode run --format json` 单次进程；**没有 serve / SSE / permission reply** | S46；`docs/agent-design.md` 9.1、9.2、14.2、14.6 |

因此「补一个 while 循环就能审批」是错误判断。`opencode run` 在非交互模式下会把 `ask` 立即拒绝（实测，v2.2.5），根本不会产生可审批的挂起。审批桥接必须建立在 `opencode serve` 之上，而 serve 全链路（14.6 第 2 项）仍未验证。

### 4.2 最小可执行路线 W1（不含审批）

目标：让 Worker 能领任务、跑 `pre_authorize` 任务、续租、上报、结束。审批模式任务在 W1 阶段直接拒绝（fail-closed），不假装支持。

流程：

```text
启动
  ├─ 读凭据 + execstate
  ├─ 若 snapshot.Active()：phase=lost，清状态，绝不联系 Hub（无 token）
  ├─ 启动心跳；OnSuccess 更新 LeaseState 的 offset
  └─ claim 循环（间隔 claim_poll_seconds）
        ├─ Empty → 继续
        ├─ ErrClaimOutcomeUnknown → 记录；继续 claim（任务已被占，重复 claim 不会双领）
        └─ 成功：
             1. execstate.BeginExecution(...)
             2. Client.Start
             3. 启动 renewLoop（§2.4）
             4. 启动 runtime（pre_authorize：opencode run）
             5. 消费事件 → AppendLogs / UpsertStep / ReportCommand
             6. Wait 结果：
                  succeeded → Complete(result_summary)
                  failed    → Fail(error_code, error_message)
                  cancelled → Release("cancel_requested")（若 renew 已 409）
                  lost      → 不调用任何 Hub 写接口
             7. 停 renewLoop；杀 runtime 进程树；execstate.EndExecution
```

关键约束：

| 约束 | 说明 |
|---|---|
| 单并发 | `max_concurrency=1`；claim 循环在上一个 execution 完全收尾前不领新任务 |
| 取消 | 只由续租 409 `cancel_requested` 触发；收到后不再 reply、不再上报，杀进程树，尝试 Release |
| LOST | 续租 409 `lease_expired` / `execution_ended` / `not_lease_holder` / 404；杀进程树，清状态，等 Hub 回收 |
| 重启 | 不做恢复；`execstate` 有 active 就标 lost；Job Object 已随父进程死亡杀掉子进程（S48） |
| 心跳失败 | 心跳失败不影响续租；续租单独判定 |
| 事件上报失败 | 记录并继续；日志有 `client_event_id` 幂等；不得因为日志失败而中断执行 |

### 4.3 审批桥接 W2（仅 interactive）

前置条件：

1. Hub 三个 Worker 端点已实现（§6.2 P1-3、P1-7）；
2. `waiting_approval` 状态机接线完成；
3. `opencode serve` 全链路完成一次真实测量（`docs/agent-design.md` 14.6 第 2、6 项）。

流程：

```text
serve 启动（cwd=项目根，stdout 解析 password）
  → Basic auth（opencode:<password>）
  → POST /api/session
  → GET /api/event（SSE）
  → POST /api/session/{id}/prompt
  → 收到 permission 事件：
        requestID → external_request_id
        POST /worker/executions/{id}/approvals
        GET  /worker/executions/{id}/approvals/{aid}/wait
          approved            → POST OC reply "once"  → reply-confirm{once}
          rejected/expired/cancelled → reply "reject" → reply-confirm{reject}
          pending             → 继续 wait（总时长 ≤ approval.expires_at）
  → 工具结果事件 → reply-confirm 的 tool_outcome
  → 会话空闲 → Complete
```

必须做对的点：

| 点 | 规则 |
|---|---|
| 串行审批 | 同一 execution 同时只允许一个 pending；后续 permission 在 Worker 本地排队（§6.2 P1-5） |
| reply 前复查 | 发 reply 前强制一次同步 `Renew`；409 则放弃 reply（§6.2 P1-6） |
| 失租 | 任何 409 lease/ended → 停止一切，不 reply |
| SSE 重连 | 重连后先 `GET /api/permission/request` 对账，再继续事件流 |
| 幂等 | approval 创建用 `external_request_id`；confirm 首次写入胜出 |
| 不支持的 reply | 只用 `once` / `reject`；`always` 禁止 |
| serve 生命周期 | 每个 execution 独立 serve；结束/取消/LOST 都杀进程树 |

### 4.4 执行循环与审批桥接的边界

| 能力 | W1 循环 | W2 桥接 |
|---|---|---|
| Claim / Start / Renew / Complete / Fail / Release | ✅ | ❌ |
| execstate / 重启清算 | ✅ | ❌ |
| runtime 进程树管理 | ✅ | ❌（只通过接口调用） |
| 事件 → 日志/步骤/命令 | ✅ | ❌ |
| permission → create/wait/reply/confirm | ❌ | ✅ |
| `waiting_approval` 期间继续续租 | ✅（与审批无关） | ❌ |
| 决定任务最终状态 | ✅ | ❌（只报告，不结束） |

接口建议：

```go
type ExecutionSession interface {
    Mode() ApprovalMode              // pre_authorize | interactive
    Events() <-chan RuntimeEvent
    ReplyPermission(ctx context.Context, requestID string, decision ReplyDecision) error
    Wait(ctx context.Context) (RuntimeResult, error)
    Kill(ctx context.Context) error
}
```

循环只依赖这个接口；W1 提供 `CLISession`（opencode run），W2 提供 `ServeSession`。桥接只依赖 `Events` 与 `ReplyPermission`，不直接调用 Hub 的 complete/fail。

### 4.5 恢复与止血

| 场景 | 动作 |
|---|---|
| Worker 正常退出 | 停 renew → 杀 runtime → Release（若租约有效）→ 清状态 |
| Worker 崩溃 | Job Object 关闭 → 子进程树被杀（S48）；Hub sweep 回收 |
| Worker 重启 | 读 execstate；有 active 就标 lost，不联系 Hub；清状态后继续 claim |
| Hub 重启 | renew 退避重试；租约在 DB，恢复后继续；超过租约则 LOST |
| 网络断 | 同 Hub 重启；由 §2 的停止线决定是否 LOST |
| 取消 | renew 409 cancel_requested → 杀 runtime → Release |
| 审批期间取消 | 强制续租 409 → 不 reply；杀 runtime；Release |

### 4.6 明确不做

- 不创建 worktree（当前 claim 返回项目根，Hub 不做 worktree）；
- 不做多并发（`max_concurrency` 仍固定 1）；
- 不做 serve 复用（密码随机、cwd 绑定、污染风险）；
- 不在 W1 假装支持 interactive（approval_mode=interactive 时直接 fail，提示「审批桥接未接入」）；
- 不做 `always` 权限。

---

## 5. D. 已批准未确认的审批

### 5.1 三条结束路径的事务重排

三条路径都已核对为单 `WriteTx`，可在同一事务内追加（S35、S36、S24）：

| 路径 | 现有顺序 | 插入点 |
|---|---|---|
| `ReclaimExpiredExecution` | 结束 execution → 读任务 → cancelPending → 决定任务 → 写 outcome → 更新任务 | 在读任务之后、决定任务之前做「approved 未确认」探测；在 cancelPending 之后做 unknown 补写 |
| `endExecutionWithVerifier` | 校验 → 读任务 → 决定 outcome → Validate → End → cancelPending → updateTask | 在 cancelPending 之后、updateTask 之前补写；若 outcome 是 pending 且有 approved 未确认，改成 failed |
| `ForceCancelExpired` | 读任务 → 结束 execution → cancelPending → 更新任务 | 同位置补写；任务本来就是 cancelled，不改去向 |

### 5.2 谓词与 SQL

**探测（决定任务是否 fail-closed）**：

```sql
SELECT COUNT(*) FROM task_approvals
 WHERE execution_id = ?
   AND status = 'approved'
   AND reply_confirmed_at IS NULL;
```

注意：这里**不能**带 `reply_status=''`。原因：如果 Phase 4 已经把该行标成 `unknown`，它仍然「从未确认」，仍然有重放危险；只看 `reply_status=''` 会漏掉二次回收。

**补写（只改证据）**：

```sql
UPDATE task_approvals
   SET reply_status = 'unknown',
       updated_at = ?
 WHERE execution_id = ?
   AND status IN ('approved','rejected')
   AND reply_confirmed_at IS NULL
   AND reply_status = ''
RETURNING id, task_id, status;
```

对每个返回行写审计：

```text
action   = approval.reply_unconfirmed
actor    = system
details  = {reason: "execution_ended", previous_status: "approved"|"rejected"}
```

**任务结果覆盖规则**：

| 路径原本去向 | 存在 approved 未确认 | 最终去向 |
|---|---|---|
| cancelled（取消优先） | 是/否 | cancelled（不覆盖用户取消） |
| failed（max_attempts 或 Worker fail） | 是/否 | failed（保持） |
| review（Worker complete） | 是 | review（人工验收；UI 显示 unknown） |
| review | 否 | review |
| pending（reclaim 重试 / Worker release） | 是 | **failed(`approval_delivery_unknown`)** |
| pending | 否 | pending |

**fail-closed 在三条路径上的落地细节**：

| 路径 | 需要改的变量 | 具体 |
|---|---|---|
| `ReclaimExpiredExecution` | `nextStatus`、`outcome`、`errorCode`、`reason` | 默认分支为 `pending/abandoned` 时，若探测命中则改为 `failed/OutcomeFailed` + `error_code='approval_delivery_unknown'` + `reason='approval_delivery_unknown'`；cancel 分支与 max_attempts 分支保持不变 |
| `endExecutionWithVerifier` | `endExecutionOutcome` 的决定函数 | 该函数已按 `(currentStatus, cancelRequested, attemptCount, maxAttempts)` 计算去向（`service.go:471-545`）；新增一个入参 `unconfirmedApproval bool`，在「原本回 pending」的分支里改为 failed |
| `ForceCancelExpired` | 无 | 任务已是 cancelled，用户意图优先，不覆盖 |

`outcome` 必须跟着 `nextStatus` 一起改，否则会出现「任务 failed 但 execution outcome=abandoned」的矛盾证据；这一点在实现时必须与 `errorCode` 同批修改。

**为什么 rejected 不强制 failed**：拒绝意味着危险操作未被授权；即使 reply 没送达，OC 侧进程也随 serve 死亡，工具不会执行。重跑任务只是重新征求授权，不会重放已批准的危险操作。`rejected` 仍然要在补写里标 unknown（F.10），只是不改变任务去向。

**为什么 approved 必须 fail-closed**：approved 表示「已授权」，但 confirm 缺失意味着「可能已执行、也可能没执行」。若任务回 pending 重跑，模型可能再次提出同一个操作，而系统无法知道第一次是否已执行——这正是 T12 §F.9 要避免的重复危险操作。统计口径可以争论，重放风险不能。

### 5.3 五个证明

| # | 要求 | 证明 |
|---|---|---|
| 1 | 只处理尚未确认 | 谓词 `reply_confirmed_at IS NULL`；已确认行不可能被选中 |
| 2 | 不覆盖 confirmed | 同上 + `reply_status=''`；已确认行即使 status=approved 也不满足 |
| 3 | 不覆盖拒绝 | SET 只改 `reply_status`/`updated_at`；`status`、`decided_at`、`decided_by`、`decision_note` 均不在 SET 中 |
| 4 | 审计幂等 | 只对 `RETURNING` 返回的行写审计；第二次执行 0 行 → 不写；已标 unknown 的行被 `reply_status=''` 排除 |
| 5 | 重复结束不重复计入 | `store.End` 已检查 RowsAffected，二次结束返回 `ErrExecutionEnded` 并回滚；ForceCancel 补 RowsAffected 检查（§5.7） |
| 6 | 迟到 confirm 明确 | 见 §5.4 |

### 5.4 迟到 reply-confirm 的优先级

| 先后 | 结果 |
|---|---|
| confirm 先，Phase 4 后 | Phase 4 的 `reply_status=''` 不命中 → 保持 `once/reject` |
| Phase 4 先，confirm 后 | confirm 的谓词允许 `reply_status IN ('','unknown')` → **覆盖为 once/reject**，审计记录 `unknown → once` 纠正链 |
| confirm 两次 | 第二次 `reply_confirmed_at IS NULL` 不命中 → 0 行，返回 200 且不改时间戳（幂等） |
| unknown 后任务已 failed | confirm 仍可写证据，但**不改变任务终态**；UI 可显示「事后确认已送达」 |

History 授权（`VerifyWorkerExecutionHistoryTx`）只查 agent + token 哈希 + execution 存在，**不查 active / 租约 / cancel**；否则「执行已结束」这个最常见场景永远无法留证。它与 Scope 授权的区别必须在实现里写死，禁止复用 Scope。

### 5.5 存量回填

现状：生产代码从未写过 `unknown`，因此可能已有「execution 已结束、审批 approved、无 confirm」的行。

处置：

1. 提供一次性命令（不在 sweep 里）：按 `execution.status='ended' AND approval.status='approved' AND reply_confirmed_at IS NULL` 分批标 unknown + 审计；
2. 幂等：`reply_status=''` 谓词；
3. **不改历史任务状态**：回填只修证据，不追溯把已完成/已失败的任务改成 failed；否则会改写业务结果；
4. 回填前先跑只读统计，确认行数；回填后核对审计条数 = 更新行数。

### 5.6 `tool_outcome` 没有列（新发现）

`task_approvals` 没有 `tool_outcome` 列。T12 的 P6–P9 依赖它，但当前只能写审计 details。

处置（本轮建议）：

- Phase 3 先**只写审计**，不落列；reply-confirm 请求体里的 `tool_outcome` 进入 `approval.reply_confirmed` 的 details；
- 若后续要按工具结果查询/统计，再在 00005 或 00006 增加 `tool_outcome TEXT NOT NULL DEFAULT ''` + CHECK；
- 在文档中明确：当前「矛盾数据」检查只能基于本次请求体 + 已存 `reply_status`，不能事后重放校验。

### 5.7 ForceCancel RowsAffected 的正确结论

Muse 要求给 ForceCancel 的结束 UPDATE 加 RowsAffected 检查，**事实正确**（S36），但「重复审计风险真实存在」的推论不成立：

- `WriteTx` 是 IMMEDIATE（S45），ForceCancel 从 BEGIN 就持写锁；
- 若 endExecution 先提交，ForceCancel 的 BEGIN 会等它提交后才开始，随后读到任务已不占用，直接返回；
- 若 ForceCancel 先开始，它持锁到提交，endExecution 的 `store.End` 只能看到已结束，返回 `ErrExecutionEnded` 并回滚。

两者不可能在「ForceCancel 读到占用」与「它写 execution」之间插入另一个写事务。因此 RowsAffected=0 只可能来自预先存在的脏状态（例如手工改库），不是正常竞争。

仍然建议加检查，理由不是防重复审计，而是：

1. 脏状态下不要假装结束成功；
2. 为未来 DSN 变更（去掉 `_txlock`）留防线；
3. 让日志能区分「已结束」与「刚结束」。

推荐实现：

```go
result, err := tx.ExecContext(ctx, `UPDATE task_executions ... WHERE id=? AND status='active'`, ...)
affected, _ := result.RowsAffected()
if affected == 0 {
    // 不阻断任务取消：用户意图明确；但记录不一致，供人工排查
    logger.Warn("force cancel found execution already ended", "task_id", taskID, "execution_id", executionID)
}
// unknown 补写照常执行；它自己的谓词保证幂等
```

---

## 6. E. GAP-2 与 7 项 P1

### 6.1 GAP-2：Worker 回收通知

| 项 | 结论 |
|---|---|
| 是否认可 | **认可**。心跳响应只有 `status/server_time/worker_id`；`abandon_task_ids` 不存在 |
| 源码证据 | `internal/httpapi/workers.go:100-104`；`reclaim.go:39-40` 的注释承诺 |
| 技术原因 | 回收是 Hub 侧事务，Hub 不知道 Worker 进程；通知需要额外的「至少一次 + 确认」协议 |
| 修订方案 | 采用方案 (b)：**不新增 abandon 通知**，Worker 只靠 renew 409 发现。窗口 ≤ 一个续租周期（≤60s，W1 后成立）。同时删除 `reclaim.go` 与 `service.go` 中承诺 `abandon_task_ids` 的注释，改为「Worker 通过续租失败发现」 |
| 是否阻塞实现 | **不阻塞**。但必须接受：Worker 死亡/断网时，旧进程最多多跑一个续租周期；W1 的「LOST 立即杀进程树」是唯一止血手段 |
| 未来选项 | 若产品要求更快止损，再引入心跳 `abandon_task_ids` + Worker 确认回执；本轮不做 |

### 6.2 七项 P1 逐项

#### P1-1 `timeout ≤ lease` 的三个前提

| 项 | 内容 |
|---|---|
| 是否认可 | **部分认可**。不变式必要但不充分；Muse 列的三个前提中，(i)(ii) 成立，(iii) 的表述需要修正 |
| 源码证据 | (i) `ReclaimAllExpired` 零调用；(ii) 心跳响应有 `server_time`，但 Worker 未用它校准；(iii) `WaitApproval` **会**在到期时写 expired（S39），所以「wait 永远读 pending」不成立；真正缺的是「无人 wait/decide 时也过期」 |
| 技术原因 | 审批窗口的承诺依赖执行者；没有 sweep，窗口到期不会产生任何状态变化 |
| 修订方案 | ① Sweep Phase 3 兜底过期；② 续租用 `server_time` 校准（§2.3）；③ 保留 wait 的过期路径，并在文档中明确「无读者时由 sweep 兜底」；④ C1 决策包含「窗口上限 = 租约上限 1800s」的产品确认 |
| 是否阻塞实现 | **是**（C1 + W1 时钟校准 + Sweep Phase 3） |

#### P1-2 unknown 补写的四个缺口

| 项 | 内容 |
|---|---|
| 是否认可 | **认可**，且比 Muse 更进一步：仅补 unknown 不足以阻止重放，必须 fail-closed |
| 源码证据 | `cancelPendingApprovalsTx` 只处理 pending（S31/R1）；ForceCancel 无 RowsAffected（S36）；History 覆盖规则未定义（S39 附近无实现） |
| 技术原因 | 二次结束、二次回收、迟到确认三者会在同一行上竞争 |
| 修订方案 | ① 补写加 `reply_status=''`；② 探测用 `reply_confirmed_at IS NULL`（不带 reply_status）；③ 任务回 pending 且有 approved 未确认 → failed(`approval_delivery_unknown`)；④ History 允许覆盖 unknown；⑤ 存量回填单独命令；⑥ ForceCancel 加 RowsAffected 日志 |
| 是否阻塞实现 | **是**（C3，Phase 3） |

#### P1-3 wait 的 GET 写库与租约临界

| 项 | 内容 |
|---|---|
| 是否认可 | **认可**。R1 的 wait 授权用 Scope（要求 active+租约），却又说「允许短租约临界」，自相矛盾 |
| 源码证据 | `VerifyWorkerExecutionScopeTx` 调用 `verifyWorkerExecution`，后者检查 active 与租约（`worker_execution.go:44-49`）；控制台 `VerifyExecutionScopeTx` 不查这些（`execution_scope.go:122`） |
| 技术原因 | 租约临界时 Worker 最需要读到终态；若 wait 返回 409，Worker 只能盲目 LOST |
| 修订方案 | ① wait 改用 `VerifyWorkerExecutionHistoryTx`（agent+token+存在，不查 active/lease/cancel）；② **wait 不再写 `delivered_at`**，GET 保持纯读；③ `delivered_at` 在 reply-confirm 事务内 `COALESCE` 写入；④ 执行已结束时 wait 返回 200 + 终态，不返回 409 |
| 是否阻塞实现 | **否**（端点设计内关闭） |

#### P1-4 reply-confirm 窗口锚点

| 项 | 内容 |
|---|---|
| 是否认可 | **认可** |
| 源码证据 | 回 pending 的 reclaim 不写 `finished_at`（`reclaim.go:140-142`，`finishedAt=nil` + `COALESCE`）；`execution.ended_at` 在所有结束路径都写 |
| 技术原因 | `task.finished_at` 在 review/pending 场景为 NULL，窗口无锚点 |
| 修订方案 | `reply_confirm_deadline = execution.ended_at + confirm_window`（建议 3600s，上限 86400s）；execution 仍 active 时不设窗口 |
| 是否阻塞实现 | **是**（O-3 端点，Phase 3） |

#### P1-5 双 pending

| 项 | 内容 |
|---|---|
| 是否认可 | **认可** |
| 源码证据 | `ix_task_approvals_pending` 是普通索引；状态机没有 `waiting_approval → waiting_approval` |
| 技术原因 | OC 可能在同一轮并发发起多个 permission；任务状态只有单值 |
| 修订方案 | ① Worker 本地串行队列：同一 execution 同时只提交一个 approval，收到终态并 reply 后再提交下一个；② Hub 侧 `CreateApproval` 增加「已有 pending → 409 `approval_pending_exists`」的应用级守卫（IMMEDIATE 事务内 SELECT，安全）；③ 不加 DB 唯一索引（避免迁移；等产品确认是否允许并发再审） |
| 是否阻塞实现 | **是**（W2 桥接） |

#### P1-6 approve/cancel 定序

| 项 | 内容 |
|---|---|
| 是否认可 | **认可** |
| 源码证据 | `LockTaskForCancel` 只置 `cancel_requested=1` 并取消 pending；`Decide` 的 EXISTS 不含 `tasks.status` 与 `cancel_requested` |
| 技术原因 | approve 先提交后，用户取消无法追回已经可能执行的 reply |
| 修订方案 | ① `Decide` 的 EXISTS 增加 `tasks.status='waiting_approval' AND tasks.cancel_requested=0`；② Worker 在 reply 前强制同步 `Renew`，409 则放弃 reply；③ 残余窗口（renew 成功到 reply 之间）承认并记录；④ UI 在 cancel 后禁用决策按钮（前端后续） |
| 是否阻塞实现 | **是**（W2） |

#### P1-7 `approval_granted` 无生产执行点

| 项 | 内容 |
|---|---|
| 是否认可 | **认可** |
| 源码证据 | `CreateApproval`/`DecideApproval` 均不改 `tasks.status`（S37/S38）；`approval_granted` 仅状态表一处 |
| 技术原因 | 没有状态流转，`waiting_approval` 永远不会出现，`MustReleaseExecution` 的 3 处修正也无法被验证 |
| 修订方案 | ① `CreateApproval`（仅 `source='opencode_permission'`）在同一事务：`running → waiting_approval`；② approved：`waiting_approval → running`；③ rejected：`waiting_approval → failed`，同事务 `store.End(outcome=failed)` + `cancelPending` + `updateTaskAfterEnd` + unknown 补写；④ 所有事件在 Commit 后发布 |
| 是否阻塞实现 | **是**（Phase 3） |

### 6.3 P2 简表

| Muse P2 | 处置 |
|---|---|
| renew 谓词时钟回拨（A-5） | 不加 `heartbeat_at` 单调检查；由 `server_time` 校准 + sweep 兜底。列为已知残余 |
| Decide 不查 `projects.status` | 补 `AND projects.status='active'` 到 EXISTS，与 Create 对齐（Phase 3） |
| 默认超时 600→300 的改动点未点明 | Phase 3 明确改 `defaultApprovalTimeoutSeconds` 与校验上限（改为 `lease_seconds`） |
| `_txlock` 启动校验缺失 | 加启动期检查：DSN 不含 `_txlock=immediate` 则拒绝启动（Phase 2） |
| 双唯一索引幂等双路回查 | Phase 3 的 `CreateApproval` 同时查 `external_request_id` 与 `external_tool_call_id`；冲突 409 |
| tool_call_id 长度 200 经验值 | C5 实现期以 OC 源码/多样本定；200 为上限候选 |
| resources 显示债 | 不同批加列；继续放 description |
| 误导注释 `abandon_task_ids` | Phase 1 删除/改写 |
| 存量回填 | §5.5 |

---

## 7. F. Muse 未发现的新问题

### N1 四个配置项完全无人消费（P1，范围）

`TaskTimeoutSeconds`、`CancelGraceSeconds`、`AgentOfflineAfterSecs`、`LeaseSweepIntervalSecs` 在生产代码中零消费（S43）。其中：

- `task_timeout` 让 T12 的「审批等待总时长受 task_timeout 约束」不成立；当前唯一的时间边界是 `approval.expires_at` 与租约。
- `cancel_grace` 让 ForceCancel 即使接线也没有调用参数来源（目前只有测试传值）。
- `agent_offline_after` 让 Worker 死亡后 agent 永远 online/busy。

处置：Sweep Phase 2 使用 `cancel_grace`；`task_timeout` 与 `agent_offline` 列为 GAP-5/GAP-6，另行决定是否在 sweep 增加阶段。**本任务不擅自扩大实现范围**。

### N2 `LeaseSweepIntervalSecs` 无校验（P1，接线即故障）

`config.validate` 没有对该字段做区间检查（S44）。若配置文件写 `0` 或负数，`time.NewTicker` 会 panic，Hub 启动即崩。

处置：Phase 2 加 `5..300` 校验；`RunSweeper` 对 `<=0` 回落 30s。

### N3 Claim 响应丢失会烧掉一次 attempt（P1，可用性）

Claim 在同一个 UPDATE 里递增 `attempt_count`（S49）。若响应在网络上丢失，Worker 拿不到 token，execution 会在租约到期后被回收；但 `attempt_count` 已经 +1。当 `max_attempts` 较小时，一次网络抖动就可能让任务直接 failed。

处置（不在本轮实现）：

- 短期：Worker 在 `ErrClaimOutcomeUnknown` 后不立即重复 claim（任务已被占，重复 claim 返回 empty），等 sweep 回收；文档说明会消耗一次 attempt；
- 中期：给 claim 增加客户端生成的 `claim_request_id` 幂等键，Hub 用 `(agent_id, claim_request_id)` 去重并允许重放响应；
- 备选：新增 `GET /worker/executions/current`（不属于 list，但仍是新协议面，O-2 暂不允许）。

### N4 回收遇非法状态流转会永久卡死（P1，可靠性）

`ReclaimExpiredExecution` 在结束 execution 后调用 `ValidateTransition(current,next)`；若当前任务状态与目标不兼容（例如脏数据导致 `pending → pending`），返回 error，整个事务回滚，execution 保持 active+过期。下一周期 sweep 再次选中它，再次失败，无限循环，且每个周期写一条错误日志。

处置：在 `ValidateTransition` 失败时，改为「强制 failed + 审计 `reclaim.invalid_transition`」，不再重试；或至少把该 execution 标记为 `ended(outcome=failed)` 并记录人工处理。推荐前者（fail-closed）。

### N5 `tool_outcome` 无列（P1，Schema）

见 §5.6。T12 的 P6–P9 依赖 tool_outcome，但表里没有列。必须先决定「审计-only」还是「加列」，否则 reply-confirm 的接口合同无法闭合。

### N6 审批判定在过期边缘的语义（P2）

`DecideApproval` 先读记录判 pending，再判断 `expires_at`；到期分支写 expired 并返回 409。若用户在到期瞬间点击，结果取决于事务开始时间：过期先 → 409 expired；决策先 → approved。两者互斥，符合预期。但 UI 需要能区分「你点晚了」与「并发决策」；建议 409 响应带 `details.reason`（`approval_expired` / `already_decided`）。本轮记为 P2。

---

## 8. G. C1–C5 更新

| # | R1 定义 | R2 结论 | 是否阻塞 | 变更 |
|---|---|---|---|---|
| C1 | `timeout ≤ lease` + 默认 300 | **接受不变式**；但必须同时接受三前提：Sweep 过期、时钟校准、窗口上限 1800s | **是** | 从「一个常量决策」变为「一个不变式 + 三项实现承诺」 |
| C2 | Sweep 接线方式与周期 | **不再是开放决策**；§3.2 给出可运行规格，作为实现承诺 | 是（实现） | 升级为 P0 实现项 |
| C3 | unknown 补写 + 统计口径 | **接受**；补 fail-closed 任务结果、F.10 期限、存量回填；当前前端无消费方（S52），影响限于 API 合同 | **是** | 从「显示口径」升级为「防重放规则」 |
| C4 | reply-confirm 窗口 3600s / 上限 86400s | **接受**；锚点改为 `execution.ended_at` | 否（实现期定） | 锚点修正 |
| C5 | tool_call_id 长度 200 / resources 加列 | **接受 200 为候选**；resources 不同批；新增 `tool_outcome` 列决策 | 否（实现期定） | 增加 tool_outcome |

新增 **C6**（产品决策，不阻塞 W1）：

> `source='worker_scanner'` / `'hub'` 的审批是否也触发 `waiting_approval`？本轮只对 `opencode_permission` 接线；其余来源在协议上保留，但在产品定义前不得创建。

---

## 9. H. 分阶段实现计划

### 9.1 依赖顺序（回答任务书第 5 问）

```text
Phase 1  MustReleaseExecution 修正 + 纯函数测试
   │
Phase 2  Hub Sweep（GAP-1）+ 配置校验 + 死配置清理
   │        └── 没有它，任何「租约到期 → 回收」都不可验证
Phase 3  审批状态机 + 三条结束路径 + 三端点
   │        ├── CreateApproval: running → waiting_approval
   │        ├── DecideApproval: approved → running / rejected → failed+end
   │        ├── unknown + fail-closed
   │        └── Worker 三端点（create / wait / reply-confirm）
Phase 4  Worker W1：claim / start / renew / runtime / complete（GAP-3 第一层）
   │        └── 可与 Phase 3 并行，但联调必须在 Phase 2 之后
Phase 5  Worker W2：serve 适配器 + 审批桥接（GAP-3 第二层）
   │        └── 前置：serve 全链路实测 + Phase 3 端点
Phase 6  加固：存量回填、agent offline、task timeout、claim 幂等
```

理由：

- **GAP-1 必须最先**：所有租约/审批超时语义都依赖它；没有 sweep，Phase 3 的 fail-closed 也无法在 Worker 死亡时生效。
- **W1 先于 W2**：没有续租循环，审批期间的租约必然过期；桥接会一直收到 409。
- **Hub 端点先于 W2**：Worker 侧无法对不存在的端点编程。
- **GAP-2 可最后**：renew 409 已经足够让 W1 止血；abandon 通知只是把窗口从 60s 缩到 10s。

### 9.2 阶段表

| 阶段 | 内容 | 产物 | 验收 | 状态 |
|---|---|---|---|---|
| P0 | C1/C3/C4/C5/C6 决策；接受 fail-closed | 决策记录 | 产品/架构确认 | 未完成 |
| P1 | `MustReleaseExecution` 修正 + 改名 + 15 条纯函数测试 | 1 个函数 + 1 个测试文件 | `go test ./internal/task` | NOT EXECUTED |
| P2 | Sweep 四阶段 + main 接线 + 配置校验 + `_txlock` 启动检查 + ForceCancel RowsAffected | `sweep.go`、`main.go`、`config.go`、`reclaim.go` | L1、L3、L5、L7、L8、L9、L10、L17（L2/L6 需 W1，放到 P4 复跑） | NOT EXECUTED |
| P3 | 审批状态机接线 + 三端点 + unknown/fail-closed + 窗口锚点 + 单 pending 守卫 | `execution_approvals.go`、`worker_approvals.go`、`service.go` | 审批状态矩阵 | NOT EXECUTED |
| P4 | W1 循环 + 续租 + execstate + LOST + 启动清算 | `workerloop`、`main.go`、`heartbeat.go` | pre_authorize E2E | NOT EXECUTED |
| P5 | W2 serve 适配器 + SSE + permission + reply/confirm + 对账 | `runtime/opencode/serve.go`、`bridge.go` | interactive E2E | NOT EXECUTED |
| P6 | 回填命令、agent offline、task timeout、claim 幂等 | 运维命令/迁移 | 回填核对 | NOT EXECUTED |

### 9.3 测试计划（全部 NOT EXECUTED）

| # | 用例 | 对象 | 预期 |
|---|---|---|---|
| L1 | 正常续租 | Hub | `lease_expires_at` 单调递增，无 409 |
| L2 | 审批等待中续租 | Hub + W1 | 审批不因租约被取消；租约持续领先 |
| L3 | 租约已过再续租 | Hub | 409 `lease_expired`，不修改任何行 |
| L4 | 决策先于回收 | Hub | approved；回收后 unknown；任务 failed(`approval_delivery_unknown`) |
| L5 | 回收先于决策 | Hub | 决策 409；审批 cancelled |
| L6 | Worker 重启（有 pending） | Hub + W1 | 任务离开 waiting_approval；审批 cancelled + 审计 |
| L7 | Hub 重启 | Hub | 决策不丢；租约继续；无重复审批 |
| L8 | 过期与取消竞争 | Hub | 只有一个状态生效 |
| L9 | 取消优先于续租 | Hub | 409 `cancel_requested`；不再延长 |
| L10 | Sweep 未运行（负向基线） | Hub | 记录当前「永远 active」；接线后必须被回收 |
| L11 | 续租近到期（公式） | W1 | `remaining=10s` 时不发送落在到期后的请求；`remaining<=margin` 立即 LOST |
| L12 | 时钟偏差 ±20s | W1 | 只出现提前 LOST 或 409，不出现复活 |
| L13 | 单次请求挂起 | W1 | 在 `remaining-margin` 内取消；不延长错误状态 |
| L14 | 双 pending 拒绝 | Hub | 第二个 create 409 `approval_pending_exists` |
| L15 | approve 后取消 | Hub + W1 | 强制续租 409 → 不 reply；任务 cancelled |
| L16 | 迟到 confirm 覆盖 unknown | Hub | 200；reply_status 纠正；审计记录 |
| L17 | 二次结束不重复审计 | Hub | 第二次 0 行；审计只有一条 |

---

## 10. I. 最终自检

### 10.1 哪些 Muse 发现完全正确

见 §1.3 的 14 项。核心三项：新 P0 公式下限、GAP-1/3、`unknown` 谓词与窗口锚点。

### 10.2 哪些需要修正或补充

见 §1.4 的 6 项。最重要的两项：

1. `WaitApproval` 确实会在到期时写 expired（Muse A-7 说反了）；
2. 仅标 `unknown` 不够，必须 fail-closed 才能防重放（Muse 把它当显示/统计问题）。

### 10.3 是否存在 Muse 未发现的新问题

有 6 项（§7）：四个死配置、sweep 间隔无校验、claim 丢响应烧 attempt、回收非法流转卡死、`tool_outcome` 无列、409 原因不可区分。其中前四项会影响实现可靠性，必须在 Phase 2/4 处理。

### 10.4 新 P0 的最终解决方案

见 §2.3–§2.6。一句话：**把「间隔下限」换成「停止线 + 请求超时 + 时钟校准」**，让任何误差都只能导致提前 LOST，不能导致过期后仍存活。方案完整伪代码在 §2.4，九个场景在 §2.5，边界证明在 §2.6。

### 10.5 GAP-1/2/3 的实施依赖顺序

`GAP-1（Sweep） → 续租公式 + W1（GAP-3 第一层） → 审批状态机/端点 → W2（GAP-3 第二层） → GAP-2（可延后）`。理由见 §9.1。

### 10.6 执行循环与审批桥接的实施边界

见 §4.4。循环拥有生命周期与 Hub 写接口；桥接只拥有 permission 五步；两者通过 `ExecutionSession` 隔离。W1 不支持 interactive 时必须明确失败，不得假装支持。

### 10.7 完整分阶段实现计划

见 §9.2 的 P0–P6。最小可交付顺序是 P1 → P2 → P3 → P4；P5 必须等 serve 全链路实测；P6 是加固。

### 10.8 是否可以进入下一轮 Muse 独立审查

**可以。** 本文档自洽、每个论断有源码位置或明确标注 DESIGN VERIFIED、所有测试 NOT EXECUTED。下一轮建议重点复核：

1. §2.3–§2.6：停止线、margin、请求超时是否足以覆盖时钟偏差与调度暂停；
2. §3.3：Sweep 四阶段的谓词与审计幂等；
3. §5.5：approved 未确认 → failed 的 fail-closed 规则是否接受；
4. §7：四个死配置与新发现是否应升为阻塞项；
5. §9.1：依赖顺序是否同意「GAP-1 必须最先」。

### 10.9 结论

> **CONDITIONAL PASS**

理由：

- Muse 的新 P0 在**设计层面已关闭**（§2），两个原始 P0 仍关闭；
- 7 项 P1 全部有明确处置，其中 5 项阻塞桥接、2 项在端点设计内关闭；
- 三项既有实现缺口（GAP-1/2/3）仍未落地，属于实现级 P0/P1，不是设计缺陷；
- 仍有 5 项前置决策（C1–C5）与 1 项新增产品决策（C6），其中 C1/C3 必须在 Phase 3 前确认。

本文件不构成生产实现授权，也不代表任何测试已执行。

---

## 11. 未验证清单（全部 NOT EXECUTED）

1. 续租停止线在真实网络/时钟偏差下的行为（只有推演）。
2. `ReclaimAllExpired` 接线后的实际回收效果。
3. Sweep 四阶段在真实 SQLite 上的并发表现。
4. `unknown` 补写与迟到 confirm 的真实交错。
5. `CreateApproval` / `DecideApproval` 的任务状态流转（代码未实现）。
6. `VerifyWorkerExecutionHistoryTx`（不存在）。
7. `opencode serve` 全链路：session 创建、SSE、permission 事件形态、reply 204、会话空闲判定（`docs/agent-design.md` 14.6 第 2、6 项仍未完成）。
8. `opencode serve --port 0` 是否可用；stdout 解析端口的稳定性。
9. `tool_outcome` 无列时，审计-only 是否满足 UI 需求。
10. 存量 approved 未确认行数（未查询真实库）。
11. 迁移 00005 的耗时与回滚（未执行）。
12. Race Detector、`go test ./...`、`go vet ./...`（本轮未运行任何代码）。