# A2-10-6 / T12-R2.1：续租安全边界与新增风险收敛（设计补充）

> 日期：2026-12-10
> 源码基线：`2d06c0f3f6226778751d42a389fc169cb9064910`
> 输入：`PHASE2_A2_10_6_T12_R2_RESPONSE.md`、`PHASE2_A2_10_6_T12_R1_PROTOCOL_DESIGN.md`、`PHASE2_A2_10_6_T12_R1_INDEPENDENT_REVIEW.md`
> 性质：**设计补充**。不修改生产代码、SQL、迁移、配置；不运行真实模型请求；不提交 Git。所有结论基于源码直读或纯计算推演，未执行代码验证的均标 **NOT EXECUTED**。
> 结论：**CONDITIONAL PASS**。P0-1 的旧公式结论是「不安全，须修改后方可证明」，新公式在设计层可证明；实现状态 NOT EXECUTED。

---

## 1. 结论先行（P0-1）

| # | 问题 | 结论 |
|---|---|---|
| 1 | 250ms 固定下限是否突破安全边界 | **单看 250ms 本身不会**（因为 margin ≥ 2s 且发送前有二次门禁），**但公式整体不可证明安全，须改**。反例在 §2.1：`remaining=2.6s` 时旧公式的 interval=867ms，大于 `remaining - margin = 600ms`，违反「interval 不得超过剩余安全预算」要求 |
| 2 | 关键缺陷 | 旧公式用「间隔 → 等待 → 再判门禁」的两段式，`interval` 本身无上界。安全依赖门禁兜底，而不是公式本身；这不是可评审的不变量 |
| 3 | 最终方案 | 新增 `a = clamp(margin/4, 250ms, 1s)`（最小一次尝试预算）与硬上界 `interval ≤ slack - 250ms`，定型见 §2.4；250ms 仅保留为防忙轮询的最小间距，不再承担安全语义 |
| 4 | 极短剩余时是否允许续租 | 只允许「最后一次立即发送」，且必须同时满足 `remaining > margin + a`、`距上次尝试 ≥ 250ms`、请求超时 `≤ remaining - margin`；`remaining ≤ margin + a` 直接 LOST。`remaining ∈ {1s, 500ms, 250ms, 200ms, 100ms}` 全部 LOST（margin 最小 2s 时） |
| 5 | 能否进入实现计划评审 | **可以（设计评审）**，前提：接受 §5 的 4 项未关闭阻塞（C1/C3、Hub sweep 接线、W1、serve 实测）。本文件不授权生产实现 |

---

## 2. P0-1：续租公式重新验证

### 2.1 必查七点推演（margin 取最小值 2s，旧公式 vs 新公式）

以下按 R2 旧公式（`interval = max(min(config, R/3), min(5s, R/4), 250ms)`，发送门禁 `R' - margin ≥ 500ms`）与本文件新公式对照。数值由纯计算得出，**NOT EXECUTED**。

| remaining | margin | 旧公式 interval | interval 是否 > remaining−margin | 旧公式行为 | 新公式行为 | 新公式单次超时 |
|---|---|---|---|---|---|---|
| 10s | 2s | 3.33s | 否 | 等 3.33s 后发 | 同左 | min(5s, 6.67−2)=4.67s |
| 5s | 2s | 1.67s | 否（1.67<3） | 等 1.67s 后发 | 同左 | min(5s, 3.33−2)=1.33s |
| 1s | 2s | 250ms 下限生效区 | 是（且门禁关闭） | 门禁判 LOST，不发 | LOST | — |
| 500ms | 2s | 250ms | 是 | LOST | LOST | — |
| 250ms | 2s | 250ms | 是 | LOST | LOST | — |
| 200ms | 2s | 250ms | 是 | LOST | LOST | — |
| 100ms | 2s | 250ms | 是 | LOST | LOST | — |

**反例（关键）**：`remaining = 2.6s`，margin=2s：

- 旧公式 `interval = max(min(60, 0.867), min(5, 0.65), 0.25) = 0.867s`，而 `remaining − margin = 0.6s`；
- interval **大于** remaining−margin，违反任务书第 3 项「interval 是否可能超过 remaining − margin」→ 回答是：**可能，且无上界**（当 `remaining ∈ (margin, margin+0.5s+250ms)` 时 interval 可达约 1.07s，约为预算的 1.8 倍）；
- 这种情况下旧公式不会真的把请求发到到期之后，因为等待后门禁 `remaining' − margin ≥ 500ms` 会拦住——`remaining'=1.73s` 时直接 LOST。所以旧公式的错误是「浪费最后一次合法尝试机会 + 不变量不可证明」，不是「发出过期请求」。按任务书要求（**无法证明必须修改**），判定旧公式不合格，改为 §2.4。

### 2.2 六问答

| # | 问题 | 回答 |
|---|---|---|
| 1 | margin 如何计算 | `margin = clamp(3*rtt, 2s, 5s) + driftAllowance`，`driftAllowance = 0`（offset 样本 ≤30s）否则 `min(5s, offsetAge/30)`。`rtt` 取最近 60s 内最小样本的 RTT（`LeaseState.observeHeartbeat`，R2 §2.4）。本地回环下 margin≈2s；跨机时随 RTT 放大，上限 10s |
| 2 | 是否覆盖时钟偏差、调度延迟、网络延迟 | **覆盖时钟偏差与网络延迟的部分可证，调度延迟靠二次门禁+硬截止线兜底**：时钟偏差由最小 RTT 样本估 offset，残余误差计入 driftAllowance；网络延迟由 `3*rtt` 覆盖发送与响应；调度延迟（协程暂停）不可证上界，故用三个机制封顶：等待后强制重算门禁、context 绝对截止时间、runtime 独立硬截止定时器（§2.5）。诚实结论：暂停超过 margin+lease 的极端情形仍可能产生短暂双执行窗口（见 §2.5 残余风险），这是任何无 fencing token 租约系统的固有限制，不能在设计上宣称「零窗口」 |
| 3 | interval 是否可能超过 remaining−margin | 旧公式 **是**（反例 §2.1）；新公式 **不可能**：interval 被钳制在 `[250ms, slack−250ms]`，其中 `slack = remaining − margin − a`，故 `interval ≤ remaining − margin − a − 250ms < remaining − margin` |
| 4 | 请求超时是否可能跨越过期时间 | **不可能（客户端侧）**：单次请求超时 = `min(5s, remainingAtSend − margin)`，且门禁保证 `remainingAtSend > margin + a`，所以客户端截止时刻 ≤ `expiry − margin`。字节可能因重传在截止后才到 Hub，但 Hub 的 `lease_expires_at > now` 谓词会拒绝 → 409 → LOST，不会复活 |
| 5 | 极短剩余时是否允许继续续租 | 只允许一次「立即发送」，须同时满足：`slack > 0`（即 `remaining > margin + a`）、距上次尝试 ≥250ms、超时 ≤ `remaining − margin`。否则 LOST。七点中只有 10s、5s 走正常调度；1s 以下（含 100ms）一律 LOST |
| 6 | 如何保证过期后不把 execution 视为有效 | 四层（任一层失效仍有其余层）：① Hub 侧所有写均带 `status='active'` 谓词，续租再加 `lease_expires_at > now`；② Worker 本地 LOST 后零写（不发 complete/fail/reply/reply-confirm）；③ runtime 独立硬截止 `expiry − margin` 到点杀进程树（与续租协程无关）；④ sweep 在到期后结束 execution，迟到写全部 409 |

### 2.3 margin 分量说明

| 分量 | 覆盖什么 | 为什么取这个值 | 失效方向 |
|---|---|---|---|
| `clamp(3*rtt, 2s, 5s)` | 一次请求的发送到达（≤RTT/2）+ Hub 处理 + 响应回程；下限 2s 防 RTT 样本失真 | 3 倍冗余；下限 2s 是工程保守值，不是安全值——安全值由门禁不等式 `remaining > margin + a` 给出 | RTT 高估 → margin 大 → 提前 LOST（安全方向） |
| `driftAllowance` | offset 样本过期后的时钟漂移 | `offsetAge/30`（约当前漂移率上限的 1000 倍）；空闲机器时钟漂移典型 <100ppm=0.1ms/s | 样本越旧，margin 越大 → 越早 LOST（安全方向） |
| `a = clamp(margin/4, 250ms, 1s)` | 一次最小合法请求的预算 | margin=2s 时 a=500ms；margin≥4s 时 a=1s | **新引入**，替代 R2 里孤立的 500ms 常数，使门禁与 margin 自洽 |
| 250ms（抗忙轮询） | 两次尝试的最小间距 | 纯防忙轮询，与安全无关；不再出现在安全公式里 | 无 |

### 2.4 最终公式与伪代码

```go
// 续租调度只依赖四类输入：本地估算 remaining、margin、配置间隔、
// 上次尝试时刻。所有常量从 margin 派生，不再有孤立魔法数。

const antiBusyInterval = 250 * time.Millisecond // 仅防忙轮询，无安全语义
const renewHardCap = 5 * time.Second           // 单次请求超时硬上限

func minAttemptBudget(margin time.Duration) time.Duration {
    return clampDuration(margin/4, 250*time.Millisecond, time.Second)
}

// planNext 给出本轮等待时长（0 = 立即发）与 ok；!ok 表示必须 LOST。
// lastAttemptAt 为零值表示从未尝试。
func planNext(remaining, margin, configInterval time.Duration,
    lastAttemptAt time.Time) (time.Duration, bool) {

    minAttempt := minAttemptBudget(margin)
    slack := remaining - margin - minAttempt
    if slack <= 0 {
        return 0, false // 连一次最小请求都放不下：立即 LOST
    }

    if slack < 2*antiBusyInterval {
        // 最后机会窗口（<500ms）：只能立即发一次，且不能违反最小间距。
        if !lastAttemptAt.IsZero() &&
            time.Since(lastAttemptAt) < antiBusyInterval {
            return 0, false // 等满 250ms 会越过安全窗口
        }
        return 0, true
    }

    interval := minDuration(configInterval, remaining/3)
    floor := minDuration(5*time.Second, remaining/4)
    if interval < floor {
        interval = floor
    }
    if interval < antiBusyInterval {
        interval = antiBusyInterval
    }
    // 硬上界：等完之后剩余必须仍大于 margin + a + antiBusy，
    // 保证下一次发送落在门禁内（证明见 §2.5）。
    if upperBound := slack - antiBusyInterval; interval > upperBound {
        interval = upperBound
    }
    // 只向下抖动 0~10%，防多 Worker 同步（单 Worker 无叠加问题）。
    return interval - time.Duration(rand.Int63n(int64(interval/10)+1)), true
}
```

循环体（与 R2 §2.4 续租协程合一处，仅列新增差异）：

```go
wait, ok := planNext(state.remaining(now), state.margin(now),
    maxInterval, state.lastAttemptAt)
if !ok {
    state.lost.Store(true)
    return
}
timer.Reset(wait)
select {
case <-ctx.Done():
    return
case <-timer.C:
}

now = time.Now()
remaining = state.remaining(now)
margin = state.margin(now)
minAttempt := minAttemptBudget(margin)
// 发送前二次门禁：与 planNext 同一不等式，防调度暂停后旧计算失效。
if remaining <= margin+minAttempt {
    state.lost.Store(true)
    return
}
attemptTimeout := minDuration(renewHardCap, remaining-margin)
attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
state.lastAttemptAt = time.Now()
expiresAt, err := hub.Renew(attemptCtx, executionID, token)
cancel()
```

错误分类与 LOST 动作沿用 R2 §2.7（`RenewRetry/RenewLost/RenewCancelling/RenewAuthLost`），不改。

### 2.5 边界证明

设第 `k` 轮调度开始时估算剩余为 `R_k`，margin 为 `m_k ≥ 2s`，`a_k = clamp(m_k/4, 250ms, 1s)`，`slack_k = R_k − m_k − a_k`，调度等待时长为 `w_k`，发送时刻剩余为 `R'_k`，单次超时为 `t_k`。命题：**任意一次发送都满足 `R'_k > m_k + a_k` 且 `t_k ≤ R'_k − m_k`**，且 LOST 在 `slack ≤ 0` 时必然发生（不再发请求）。

1. **门禁**：`slack_k ≤ 0 ⇒ LOST`，直接由代码返回，不发请求。∎
2. **最后机会分支**（`0 < slack_k < 2b`）：`w_k = 0`，故 `R'_k = R_k > m_k + a_k`（由 `slack_k > 0`）。∎
3. **正常分支**（`slack_k ≥ 2b`）：钳制后 `w_k ≤ slack_k − b`，故 `R'_k = R_k − w_k ≥ R_k − slack_k + b = m_k + a_k + b > m_k + a_k`。∎
4. **超时不越线**：`t_k = min(5s, R'_k − m_k) ≤ R'_k − m_k`，且 `R'_k − m_k > a_k ≥ 250ms > 0`，故 `t_k > 0` 且客户端截止时刻 `= 发送时刻 + t_k ≤ expiry − m_k < expiry`。∎
5. **interval 不过界**（任务书第 3 问）：`w_k ≤ slack_k − b = R_k − m_k − a_k − b < R_k − m_k`。∎
6. **调度暂停**：协程暂停跨越等待后，代码用新 `now` 重算并复查步骤 1–3 的不等式；若已越界则 LOST 不发。由于 `context.WithTimeout` 是绝对截止时间，暂停发生在门禁与发送之间时，`Renew` 以已过期 context 快速失败 → 走 `RenewRetry` → 下一轮重算 → LOST。不需要假设协程不暂停。∎
7. **时钟估算误差**：估算误差 `|e| ≤ margin/3` 时（由最小 RTT 样本 + driftAllowance 保证量级），真实剩余 `R_true ≥ R' − |e| > m + a − m/3 > 0`，请求在真实到期前发出；若误差更大，失败方向仍是提前 LOST 或 Hub 409（Hub 谓词独立于本地时钟）。∎

**残余风险（如实保留）**：Worker 协程被长时间暂停（如休眠 60s）时，renew 协程来不及在 `expiry − m` 杀 runtime，进程树会继续跑过到期线；Hub 回收并重新分配任务后，可能短暂双执行。缓解只能是：runtime 硬截止定时器（独立 timer，到点杀进程树）、LOST 后零写、Hub 写谓词、attempt 串行。这三者之外的「零窗口」保证需要 fencing token（每轮次单调递增的 epoch 写到仓库锁或 Hub），**不在本轮范围**，列为已知残余风险 N0（§4）。

---

## 3. 六个新问题逐项处理

### I-1 配置项零消费

已核对（S43）：`task_timeout_seconds`、`cancel_grace_seconds`、`agent_offline_after_seconds`、`lease_sweep_interval_seconds` 在生产代码零消费。

| 配置 | 本阶段是否必需 | 处置 |
|---|---|---|
| `lease_sweep_interval_seconds` | **是（P2 必需）** | sweep 接线时消费：启动立即扫一次 + `time.NewTicker(该值)` 周期执行。校验见 I-2 |
| `cancel_grace_seconds` | **是（P2 Phase 2 必需）**，但只在决定接线 `ForceCancelExpired` 后 | sweep Phase 2 以它为宽限期参数；若 P2 决定暂不接线强制取消，则文档明确删除「取消宽限期生效」承诺 |
| `task_timeout_seconds` | 否（延后） | 现状 T12「审批等待总时长受 task_timeout 约束」**不成立**。处置二选一，须在 P2 前选定并写入文档：(a) sweep 增加「总时长超时 → failed(execution_timeout)」阶段；(b) 删除该承诺，只保留 `approval.expires_at` 与租约两个时间边界。本补充建议选 (b)，(a) 列 GAP-5 |
| `agent_offline_after_seconds` | 否（延后） | Worker 死亡后 agent 停留在 online/busy，UI 误判。建议 sweep 第五阶段按 `last_seen` 判 offline，列 GAP-6，不阻塞 P2 |

### I-2 Sweep 配置校验（消除启动 panic）

现状（直读 `internal/config/config.go`）：`Load` 以 `Default()`（`LeaseSweepIntervalSecs=30`）为底再 `json.Unmarshal` 覆盖，最后 `validate()`。文件里显式写 `0` 或负数会覆盖默认值且无任何校验；若接线时直接 `time.NewTicker(0)` 则 panic。

| 情形 | 处理 | 理由 |
|---|---|---|
| 未配置（省略字段） | 默认 30s（现状已是由 `Default()` 保证） | 向后兼容 |
| 显式 0 或负数 | **拒绝启动**：`validate()` 返回错误，`config.Load` 失败，Hub 启动以错误信息退出（`main.go:54-59` 已有错误返回路径） | 静默回落会让运维误以为已生效；配置错误应在启动期暴露，与现有 `lease_seconds` 等校验同一模式 |
| 合法区间 | **5..300 秒** | 下限 5s：避免忙扫打爆 SQLite 写锁；上限 300s：默认 lease 也是 300s，超过它 sweep 慢于租约即失去意义 |
| 额外防线 | `RunSweeper` 内部对 `interval <= 0` 回落 30s 并打 Warn | 即使将来有代码绕过 `validate()`（如测试、嵌入式用法），也不 panic。两层防御，一层报错一层兜底 |

同步建议：`validate` 里顺带加一条相对约束 `lease_sweep_interval_seconds < lease_seconds`（与已有 heartbeat 3 倍约束同风格），防止「回收周期比租约还长」。

### I-3 Claim 响应丢失

结论：**attempt 会被消耗（恰好 1 次），token 不可恢复，但不会产生第二个 execution**。

| 问题 | 回答 | 证据/理由 |
|---|---|---|
| attempt 是否被消耗 | **是，恰好 1 次** | Claim 在单事务里 `UPDATE tasks SET status='claimed', attempt_count = attempt_count + 1 ... WHERE status='pending' ... RETURNING attempt_count`（`service.go:153-204`）。响应丢失发生在提交之后，DB 已落地，无法回滚 |
| Worker 如何恢复 | **不能恢复该轮次**：无 token，不能续租/启动/结束 | `Client.Claim` 对 `ErrTimeout`/`ErrNetwork` 返回 `ErrClaimOutcomeUnknown`（`client.go:190-191`，即设计已知此情形）。Worker 处置：标记 claim 存疑 → 不重试同一轮 → 继续轮询 claim（任务此时状态是 claimed，不可被自己或他人再次领取）；execution 等 lease 到期后由 sweep 回收 |
| 重复 Claim 是否产生第二个 execution | **不会** | 两重门：候选查询 `WHERE status='pending'`（`service.go:299`）；事务内 UPDATE 同谓词 + `RETURNING`。已 claimed 的任务不在候选里；即使 Worker 再发 Claim，也只会领到其他 pending 任务或返回空。且 `ux_task_executions_attempt` 唯一索引阻止同 attempt 号插两次 |
| 如何保证幂等 | 当前**协议层无幂等键** | 处置：(1) W1 文档明确「claim 结果不明时本次 attempt 作废，等待 sweep」；(2) 中期加客户端 `claim_request_id` + Hub `(agent_id, claim_request_id)` 唯一索引允许响应重放（需迁移 00005，单独授权，列 P6）；(3) 不新增 `GET /worker/executions/current`（O-2 决策不新增端点面） |

附带说明：重复 Claim 不会再烧 attempt（任务不是 pending），所以 Worker 的本地退避只是为了避免无意义请求，不是为了省 attempt。

### I-4 Sweep 非法状态（一坏行不拖整批、不永久卡死）

现状（直读）：

- `ReclaimAllExpired`（`reclaim.go:194-216`）逐条独立事务，单条失败 `continue` 并记 `firstError`，**不影响同批其他 execution**。这一点已满足批次隔离。
- 但 `ReclaimExpiredExecution` 在 `ValidateTransition` 失败时（`reclaim.go:126-128`）直接返回 error，**外层单条事务回滚，execution 仍是 active+已过期** → 下个周期被 `ListExpired` 再次选中 → 再次失败 → 每周期重复写错误日志并占住该行。合法任务状态下不会触发（pending/claimed/running/waiting_approval → cancelled/failed/pending 都有合法流转，见 I-4 转移表下注），只在脏数据（无法解释的任务状态）下出现，但会永久卡住。

转移表（`internal/task/state.go:70-89`，取消是特例，任意非终态可 cancel）：`pending→{claimed}`、`claimed→{running,pending,failed}`、`running→{review,failed,waiting_approval,pending}`、`waiting_approval→{running,failed,pending}`、`review→{completed,pending,failed}`。回收的三种目标（cancelled/failed/pending）里，只有「claimed→failed」「running/waiting_approval→failed」合法，`review→failed` 合法（`user_reject_max_attempts`），`pending→pending` **不合法**（回 pending 只从 claimed/running/waiting_approval 出发）。脏数据下 current 可为任意值。

| 项 | 设计 |
|---|---|
| 是否影响同批其他 execution | **不影响**（既有隔离保持），并新增：坏行连续失败计入本轮 `blocked` 计数，Warn 日志带 executionID |
| 是否记录审计 | **是**，提交型审计（与 execution 结束同事务）：`action=reclaim.blocked_transition`，`details={current_status, target_status}` |
| 是否有限重试 | **不需要有限重试**：改为「流转校验失败时，仍提交 execution 结束（outcome=failed, end_reason='reclaim_invalid_transition'），任务保持原状态不动」。execution 已 ended → 不再被 `ListExpired` 选中 → 循环自然终止。任务侧脏状态留下错误日志+审计供人工处理 |
| 如何避免永久卡死 | 如上：execution 必达终态，坏行只处理一次。坏任务可能留一个 `current_execution_id` 指向已结束 execution 的残留，靠人工修正后由 impact 审计定位 |
| 是否需要人工介入 | **需要**，但已从「每周期刷屏」降为「一次性日志+审计」。UI 应在任务详情显示 `reclaim_blocked` 标记（后续） |
| ForceCancel 同理 | `ForceCancelExpired` 无 `ValidateTransition`，直接置 cancelled（`reclaim.go:357-369`），脏数据下更鲁棒，无此问题 |

### I-5 tool_outcome Schema（缺列是否必需）

核对（直读，结论与 R2 §5.6 一致并补强）：

| 来源 | 结果 |
|---|---|
| 迁移 00001–00004 全部 SQL | **无 `tool_outcome` 列**（全 DDL 已直读：`task_approvals` 列为 id/task_id/execution_id/action/description/risk_level/status/source/external_request_id/requested_by/decided_by/decision_note/decided_at/delivered_at/reply_confirmed_at/reply_status/expires_at/created_at/updated_at） |
| `docs/database-design.md` | 无该字段 |
| 生产代码 | 无引用（`parser_test.go` 的 `TestParserToolOutcomes` 是事件解析测试，无关） |
| 设计文档 | T12 39 处命中（全部在 phase2-audit 设计文本） |

判定：**`tool_outcome` 不是当前必需数据**。

- 它承载的是 reply-confirm 时「工具执行结果」的证据。现阶段同一证据可完整存放在 `approval.reply_confirmed` 审计的 `details` JSON 里，包含 `tool_outcome` 原样。Hermes 侧重放校验（T12 P6–P9）可在审计层完成。
- 只有当产品需要「按工具结果筛选/聚合审批」时才需要列。那是独立迁移（00005: `tool_outcome TEXT NOT NULL DEFAULT ''` + CHECK `('','executed','not_executed','failed','unknown')`），须单独授权，**本轮不做**。
- 明确边界：审计-only 方案下，事后无法对历史行做结构化校验（对比已存 `reply_status` 与本次请求体是唯一可行的矛盾检测，见 R2 §5.6）。这条限制写入实现计划，不得假装列存在。

### I-6 409 错误语义（现状直读 + 客户端处置）

现状已有区分，**不需要新增码**，但处置表必须固定：

| HTTP | code | 触发 | Worker 处置 |
|---|---|---|---|
| 404 | `execution_not_found` | execution 不存在或不属于给定任务（防泄漏，与父级不存在同码） | LOST，杀 runtime，不重试 |
| 409 | `execution_ended` | execution 已结束 | LOST |
| 409 | `execution_mismatch` | execution 不属于该任务 | LOST（协议错误，fail-closed） |
| 409 | `not_lease_holder` | claim token 不匹配 | LOST |
| 409 | `lease_expired` | 续租到达时租约已过期 | LOST，不再发任何写 |
| 409 | `cancel_requested` | 用户请求取消 | 杀 runtime，尝试 `Release(reason=cancel_requested)`；失败交给 sweep |
| 409 | `approval_already_decided` | 审批已被他人处理 | **只读查询审批当前状态**（再等或走拒绝路径），不重复决策 |
| 409 | `approval_expired` | 审批过期（含点击瞬间到期） | 向 OC reply `reject`，reply-confirm `{reject, not_executed}` |
| 409 | `approval_execution_ended` | execution 不再 active | 停止一切，不 reply |
| 409 | `approval_conflict` | `external_request_id` 内容不一致 | 协议错误，记录并 LOST（本地生成的请求 ID 理应一致，不一致说明桥接 bug） |
| 409 | `idempotency_conflict` | `client_event_id` 内容不一致 | LOST（与 `approval_conflict` 同理） |
| 400 | `invalid_request` | 参数非法 | 不重试（fail-closed），修正请求体或停机 |
| 401 | `unauthorized` / `worker_revoked` | 凭据失效/被撤销 | 停机提示重新配对 |
| 5xx | `internal_error` / 连接拒绝 / 超时 | Hub 故障 | 按 §2 续租节奏退避重试；成功后自动恢复 |

源码依据：`internal/httpapi/worker_execution.go:355-398`（execution 类）、`internal/httpapi/tasks.go:132-158`（approval 类）、`internal/httpapi/projects.go:25-40` 码表、`workers/windows/internal/client/types.go:141-172`（`IsLeaseLost` 覆盖 execution_ended/lease_expired/not_lease_holder，`IsCancelRequested`，`ErrClaimOutcomeUnknown`）。

**两个缺口（纳入 P3，非新增码）**：

1. `DecideApproval` 的 EXISTS 不查 `projects.status='active'`（`execution_approvals.go:276-285`），与 `CreateApproval`（`:580-583`）不一致。项目被归档后仍可决策。修复：EXISTS 加 `projects.status='active'`，返回码仍用已有的 `approval_execution_ended` 或 `project_status_conflict`（409），不新增。
2. 审批「点晚了」与「被人抢先」已经能区分（`approval_expired` vs `approval_already_decided`），满足 R2 §7 N6 的需求，不需要再加 `details.reason`。UI 需建立映射：前者显示「审批已过期」，后者显示「已被他人处理」。

---

## 4. 实施顺序（更新：前置依赖与验收）

| 阶段 | 内容 | 前置依赖 | 验收（全部 NOT EXECUTED） |
|---|---|---|---|
| P0 | C1/C3/C4/C5/C6 决策 + fail-closed 确认 | — | 决策记录；C1 含「窗口上限 1800s」确认 |
| P1 | `MustReleaseExecution` 修正 + 纯函数测试（15 条） | P0 不阻塞，可先行 | `go test ./internal/task` 通过 |
| P2 | **Hub Sweep 四阶段** + 配置校验（I-2）+ `_txlock` 启动检查 + ForceCancel RowsAffected 日志 + I-4 坏行提交型收尾 | P0（选 `task_timeout` 处置 (a)/(b)） | L1、L3、L5、L7、L8、L9、L10、L17；坏行测试：伪造非法任务状态的过期 execution 只阻塞一次且审计落库 |
| P3 | 审批状态机接线 + 三端点 + unknown/fail-closed + 窗口锚点（`execution.ended_at`）+ 单 pending 守卫 + I-6 两个缺口 | P2 | L4、L5（审批侧）、L14、L16、L17；Decide 项目归档用例 |
| P4 | **Worker W1**（claim/start/续租 §2.4/runtime/完成）+ I-3 claim 存疑处置 + runtime 硬截止 | P2（sweep 兜底回收），可与 P3 并行开发 | pre_authorize E2E；续租近到期 L11/L12/L13；调度暂停注入测试 A-6 |
| P5 | **Serve W2 适配器**（serve/SSE/permission/reply/confirm/对账） | P3 端点 + `docs/agent-design.md` §14.6 serve 全链路实测（前置门槛，未实测不得开工） | interactive E2E；L15（approve 后取消） |
| P6 | 加固：claim 幂等键、存量回填、agent offline、task timeout（选 (a) 时）、`tool_outcome` 列（选需要时） | P2 | 回填核对（行数=审计数） |

顺序不变（Sweep → W1 → 续租 → 状态机端点 → Serve → GAP-2），理由同 R2 §9.1：没有 sweep 任何超时语义不可验证；没有 W1 续租循环，审批期间租约必过期；serve 全链路实测是 P5 硬门槛。

---

## 5. 更新后风险清单

### P0（设计或实现必关，关前不可上线）

| # | 项 | 状态 |
|---|---|---|
| P0-1 | 续租 interval 上界证明 | **设计关闭**（新 §2.4 公式 + §2.5 证明），实现 NOT EXECUTED |
| P0-2 | Hub 无执行者（sweep 未接线） | 规格就绪（R2 §3），接线在 P2 |
| P0-3 | Worker 无执行循环（GAP-3） | 规格就绪（R2 §4），实现分 W1/W2；W2 依赖 serve 实测 |
| P0-4 | `waiting_approval` 无生产流转（P1-7） | 规格就绪，接线在 P3 |

### P1（阻塞桥接实现）

| # | 项 | 处置阶段 |
|---|---|---|
| P1-1 | `timeout ≤ lease` 三前提（sweep/时钟校准/窗口上限） | P0 决策 + P2 + P4 |
| P1-2 | unknown 补写谓词 + fail-closed + 存量回填 | P3（回填 P6） |
| P1-3 | wait GET 写库 + 租约临界读不到终态 | P3 端点设计内关闭 |
| P1-4 | reply-confirm 窗口锚点（`finished_at` 为 NULL） | P3（改 `execution.ended_at`） |
| P1-5 | 双 pending 无约束 | P3 应用级守卫 + W2 本地串行 |
| P1-6 | approve/cancel 定序 | P3 EXISTS 谓词 + W2 reply 前强制 renew |
| P1-7 | `approval_granted` 无执行点 | P3 |
| P1-8 | **`lease_sweep_interval_seconds` 无校验，接线即 panic**（新） | P2（I-2） |
| P1-9 | 回收坏行永久卡死（新） | P2（I-4 提交型收尾） |

### P2（不阻塞，登记在案）

- renew 谓词时钟回拨残余（R2 §6.3）；I-6 的「点晚 vs 被抢先」UI 映射；默认超时 600→300 的改动点明确化（`defaultApprovalTimeoutSeconds` / `maxApprovalTimeoutSeconds`）；双唯一索引幂等双路回查；`resources` 显示债；四死配置中 time_out 与 agent_offline 延后（GAP-5/6）；`tool_outcome` 列（C5）。

### N0 残余风险（新增，如实）

无 fencing token 时，Worker 协程长暂停可造成短暂双执行窗口。窗口 = Hub 回收到新 Worker 接管之间；期间旧 Worker 的写被谓词拒绝，仓库副作用是唯一暴露面（与既有多 LLM 编辑器可同时改同一仓库的风险同级，不新开类别）。彻底关闭需 fencing epoch，列独立议题，不阻塞本期。

---

## 6. 最终报告

| 任务书要求 | 结论 |
|---|---|
| 续租公式最终安全性结论 | **旧公式不安全，须改；新公式（§2.4）在设计层可证明**：发送门禁 `remaining > margin + a`、interval 上界 `slack − 250ms`、请求超时 `≤ remaining − margin` 三者同时成立；七点中 10s/5s 正常调度、2.6s 最后机会立即发、≤2.5s（margin=2s 时）LOST。实现 NOT EXECUTED |
| 六个新问题的处理结论 | I-1 延后两项（task_timeout、agent_offline）；I-2 拒绝启动 + 内部兜底双层；I-3 attempt 恰好烧 1 次、不产生第二执行；I-4 坏行提交型收尾、一次性处理；I-5 非必需，先审计后加列；I-6 码表不新增，修两个谓词缺口 |
| 更新后 P0/P1/P2 清单 | §5 |
| 分阶段实施路线 | §4（P0–P6，含每阶段前置依赖与验收用例） |
| 尚未关闭的阻塞项 | (1) C1/C3 产品决策未确认（fail-closed 接受否）；(2) `task_timeout` 走 (a) 还是 (b) 未定；(3) serve 全链路实测未做（P5 硬门槛）；(4) 原始 T12 文档不可恢复（核验报告已记） |
| 是否具备进入实现计划评审的条件 | **是（设计评审）**：公式已可证明、六问题已收敛、阶段依赖与验收门明确。评审前须补的只有 P0 两项决策确认。**本结论不授权生产实现** |

---

## 7. 未验证清单（全部 NOT EXECUTED）

1. 新续租公式在真实网络/时钟漂移/调度暂停下的行为（仅推演）。
2. `RunSweeper` 接线与 `time.NewTicker(5s)` 启动行为（配置校验代码未实现）。
3. I-4 坏行提交型收尾的事务正确性（未写代码）。
4. Claim 存疑后 Worker 不重提的行为（W1 未实现）。
5. `approval.reply_confirmed` 审计-only 存 `tool_outcome` 的可查询性（未实现）。
6. `opencode serve` 全链路（`docs/agent-design.md` §14.6 第 2、6 项仍未验证）：session 创建、SSE 事件形态、permission reply 204、会话空闲判定、`--port 0` 可用性。
7. `go test ./...` / `go vet ./...` / Race Detector（本轮未运行任何构建或测试）。