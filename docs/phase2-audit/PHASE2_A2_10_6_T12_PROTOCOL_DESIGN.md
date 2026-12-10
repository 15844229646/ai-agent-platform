# A2-10-6 / T12：Hub + Worker 审批桥接协议设计

> 日期：2026-12-10
> 基线：`2d06c0f3f6226778751d42a389fc169cb9064910`
> 输入：`PHASE2_A2_10_6_FEASIBILITY_AUDIT.md`、`PHASE2_A2_10_6_T11_REPORT.md`、当前 Hub / Worker / Task / Execution / Approval 源码与 Schema
> 性质：**纯设计**。不修改任何生产代码、数据库迁移、配置文件或既有设计文档；不提交 Git。
> 本轮执行状态：**未执行任何命令、构建、测试或模型请求**（本机 shell 不可用）；源码结论全部来自逐文件静态阅读，H 段用例均为 `NOT EXECUTED`。
> 结论：**CONDITIONAL PASS**（6 项前置条件，见 I.10）

---

## 0. 事实基线与本文的引用方式

### 0.1 T11 已验证事实（引用，不重复举证）

| # | 事实 | 来源 |
|---|---|---|
| F1 | `opencode run` 没有可用的审批桥接通道，采用 per-execution `opencode serve` | T11 / 可行性审计 |
| F2 | `permission.asked` 可通过 SSE 获取，帧内带 `id` / `sessionID` / `action` / `resources` / `save` / `source` | T11 §6.1 |
| F3 | SSE 断线期间产生的 ask 可通过 `GET /api/permission/request?location[directory]=` 找回 | T11 §3.3 |
| F4 | `POST .../permission/{perID}/reply` 用 `decision:"once"` 可完成单次审批 | T11 §5.1 |
| F5 | `decision:"always"` 会静默作废同项目其他 Session 的 pending 审批 | T11 §6.5 |
| F6 | OpenCode 不做请求级去重，同一 action/resource 可产生多个 pending | T11 §5.4 |
| F7 | 真实工具调用产生的 ask 带 `source.toolCallID`，手工构造的请求不一定有 | T11 §4 |
| F8 | HTTP 204 只代表回复被接受，不代表工具执行成功，更不代表模型已恢复 | T11 §7、§8 |
| F9 | serve 重启后原 pending 失效（GET / list / reply 全 404），但 session 仍可读 | T11 §5.5 |
| F10 | Hub 的 `reply-confirm` / `delivered_at` / `waiting_approval` 仍为 DESIGN ONLY | 可行性审计 §3.2 + 本文 §0.2 复核 |

**未验证**（本文只在"未验证"与"测试计划"里出现，不作为设计前提）：多个 ask 并发或串行、`shell` / `write` / `edit` 的 ask 行为、ACP 通道、等待期间取消、`executed:false` 的确切语义、模型被拒后是否换工具重试。

### 0.2 源码事实速查（本次逐条核对，是本文所有实现判断的依据）

| # | 事实 | 证据位置 |
|---|---|---|
| S1 | Worker 路由前缀是 `/api/v1/worker/executions/{executionID}/…`；现有子路径只有 `start` / `renew` / `complete` / `fail` / `release` / `logs` / `steps` / `commands` / `artifacts`，**没有 approvals** | `internal/httpapi/server.go` `Route("/worker")` |
| S2 | Worker 名单里还有 `POST /worker/heartbeat`、`POST /worker/tasks/claim` | 同上 |
| S3 | Worker 写接口用 `X-Execution-Claim-Token` 头传 claim token；缺失时 400，错误码字符串是 `invalid_request`（常量名 `codeClaimTokenMissing`） | `internal/httpapi/worker_execution.go` `requireExecutionClaimToken` + 常量表 |
| S4 | Worker 过程上报的请求 DTO 是严格白名单：`worker_id` / `agent_id` / `task_id` / `project_id` / `approval_id` / `decision` 出现在 body 会被直接拒绝 | `internal/httpapi/worker_report.go` 注释 |
| S5 | Worker 身份来自 Bearer Token → `workerFromContext().ID`（即 agentID） | `internal/httpapi/workers.go` `workerAuth` |
| S6 | 审批常量：列表 50（上限 200）、长轮询 25s（上限 60s）、审批超时默认 600s（上限 3600s） | `internal/execution/execution_approvals.go` |
| S7 | 决策是条件单条 UPDATE：`status='pending'` + 属于该 execution + execution active + task/project 匹配；`RowsAffected=0` 由调用方映射错误 | `approvalStore.Decide` |
| S8 | 建审批在写事务内依次做：`VerifyExecutionScopeTx` → 项目 active → execution `active` → `INSERT` → 唯一冲突时 `FindByExternalRequest` 回查 | `Service.CreateApproval` |
| S9 | 唯一索引：`CREATE UNIQUE INDEX ux_task_approvals_external ON task_approvals (execution_id, external_request_id) WHERE external_request_id != ''` | `database/migrations/00001_init.sql` |
| S10 | `task_approvals` 已有 `delivered_at` / `reply_confirmed_at` / `reply_status ∈ ('','once','reject','unknown')`，**全仓库无写入者** | 同上 + 全仓 grep |
| S11 | `task_approvals` **没有** `tool_call_id` / `resources` / `session_id` 列；`expires_at` 是 `TEXT NOT NULL` | 同上 |
| S12 | 租约默认 300s（合法区间 60–1800），心跳间隔必须 < 租约/3 | `internal/config/config.go` |
| S13 | 任务状态机已定义 `running→waiting_approval(needs_approval)`、`waiting_approval→running(approval_granted)`、`waiting_approval→failed(approval_rejected)`，**无调用方** | `internal/task/state.go` `allowedTransitions` |
| S14 | `MustReleaseExecution(from,to)` 返回 `from.OccupiesExecution()`，全仓库**无调用点**；对 `waiting_approval→running` 语义是错的 | `internal/task/state.go` |
| S15 | 事件类型只有 `snapshot` / `task.created` / `task.updated` / `task.log` / `task.step` / `agent.updated` / `approval.created` / `system.notice`；**没有 `approval.updated`** | `internal/event/bus.go` |
| S16 | Worker 当前调用 `opencode run <prompt> --format json --model … [--session …]`，没有任何 HTTP 客户端、没有 serve 生命周期管理 | `workers/windows/internal/runtime/opencode/runner.go:307` |
| S17 | Worker 本地状态文件 `execstate.Snapshot` 只存 `worker_id` / `execution_id` / `task_id` / `project_root` / `phase` / 心跳与续租时间 / `runtime_pid`，**明确不落 claim token** | `workers/windows/internal/execstate/state.go` |
| S18 | `approval_mode` 从 claim 响应一路带到 `client.Claim`，全仓 grep 只有"赋值"两处，**没有任何消费方** | `workers/windows/internal/client/client.go:175,215` |

### 0.3 设计原则

1. **数据库是唯一权威**；OpenCode 的进程内状态只是线索，不能反推 Hub 状态。
2. **失败关闭**：任何不确定都不得放行危险操作。
3. **不依赖事件必达**：SSE 只做触发，恢复靠对账。
4. 每次写操作都带 `execution_id`，用 claim token + 租约 + SQL 条件在数据库层校验归属。
5. 不新增与已落地 Worker 路由风格冲突的端点。

---

## A. 完整时序

### A.0 参与者与缩写

- **Hub**：Go 服务 + SQLite。
- **Worker**：Windows 进程，持有 claim token，负责拉起并监管 `opencode serve` 子进程。
- **OC**：一个 execution 一个 `opencode serve`，独立端口 / 随机密码 / 独立 XDG 目录。
- **DB**：`task_approvals`、`task_executions`、`tasks`、`audit_events`。
- 路径缩写：`W = /api/v1/worker/executions/{executionID}`，`S = <OC base>/api/session/{sessionID}`。

### A.1 正常允许

```text
Worker                                    Hub                              DB                OC
  | claim 得到 executionID / claimToken / approval_mode                      |                 |
  | 起 serve（随机端口 + 随机密码 + 独立 XDG），POST /api/session ------------|---------------->|
  |   permissions 规则集由 approval_mode 生成（见 D.1）                        |                 |
  | GET /api/event（SSE，本地记录 lastEventID）-----------------------------|---------------->|
  | POST S/prompt ---------------------------------------------------------|---------------->|
  |                                                                        |                 |
  |<== permission.asked {id=per_x, source.toolCallID, action, resources} ---|-----------------|
  | 1) 本地绑定 (sessionID, perID) ↔ executionID，并校验 source（D.3）        |                 |
  | POST W/approvals {external_request_id, tool_call_id, tool_name, resources} ->|                 |
  |                                                                        |-> BEGIN IMMEDIATE
  |                                                                        |   VerifyWorkerExecutionScopeTx
  |                                                                        |   tasks: running→waiting_approval
  |                                                                        |   INSERT task_approvals(pending)
  |                                                                        |   audit approval.created
  |<-- 201 {id, status:pending, expires_at} -------------------------------|<-- COMMIT + 发布 WS approval.created / task.updated
  | 2) 收到 201 后进入等待                                                  |                 |
  | GET W/approvals/{id}/wait?timeout_seconds=25 ------------------------->|                 |
  |                                                                        | 长轮询，2s 兜底复查
  |     [用户点击"批准"]                                                    |                 |
  |                                                                        |-> Decide: 条件 UPDATE
  |                                                                        |   tasks: waiting_approval→running（仅当无其他 pending）
  |<-- 200 {status:approved, note} ----------------------------------------|                 |
  | 3) Hub 在 wait 返回终态时写 delivered_at（仅首次）                        |                 |
  | POST S/permission/{per_x}/reply {decision:"once"} ---------------------|---------------->|
  |<-- 204 -----------------------------------------------------------------|-----------------|
  | 4) 等 OC 事件：permission.replied{once} → session.tool.success/failed     |                 |
  | POST W/approvals/{id}/reply-confirm {reply_status:"once", tool_outcome}->|                 |
  |                                                                        |-> reply_confirmed_at + audit
  |<-- 200 -----------------------------------------------------------------|                 |
  | 5) 继续 SSE；模型恢复后走既有 logs / steps / commands 通道上报              |                 |
```

状态变化：`tasks: running → waiting_approval → running`；`task_executions: active` 全程不变；`task_approvals: (none) → pending → approved`；证据链 `decided_at → delivered_at → reply_confirmed_at`。

**强制顺序**：第 3、4、5 步必须在同一个 Worker 循环里顺序执行。`delivered_at` 写成功但 reply 失败 → 进 E9；reply 204 但 confirm 没写成功 → 进 E8。任何一步都不允许"跳过继续跑"。

### A.2 拒绝

```text
  |<== permission.asked per_y
  | POST W/approvals（同上）-------------------------------------------->| tasks: running→waiting_approval
  | GET W/approvals/{id}/wait ----------------------------------------->|
  |     用户点击"拒绝"                                                   |
  |<-- 200 {status:rejected, note} ------------------------------------|
  | POST S/permission/{per_y}/reply {decision:"reject"} --------------->| → 204
  |<== permission.replied{reject}
  |<== session.tool.failed {error.type:"aborted", message:"The user declined this tool call"}
  |<== session.execution.interrupted（模型不产出解释文本，T11-B 实测）
  | POST W/approvals/{id}/reply-confirm {reply_status:"reject", tool_outcome:"not_executed"}
  | POST W/executions/{executionID}/fail {error_code:"approval_rejected"}
```

状态：`task_approvals: 本条 pending → rejected，同一 execution 其余 pending → cancelled`；`tasks: waiting_approval → failed`；`task_executions: active → ended(outcome=failed)`。已 approved 但未确认的行保持 approved，等 reply-confirm 或 F.9 转 unknown。

**交互面**：Worker → OC（reply reject）+ Hub（reply-confirm / fail）；Hub → DB（approvals / tasks / executions / audit）；OC → Worker（`permission.replied`、`tool.failed`、`execution.interrupted`）。

**必须区分三个信号**：204（回复被接受）、`session.tool.failed(aborted)`（工具未执行）、`execution.interrupted`（模型未继续）。T11-B 中三者同时出现且顺序如上，但设计不得把"没有 `tool.success`"当作唯一证据——`tool_outcome` 必须显式上报（见 C.4）。

### A.3 SSE 断线与恢复

```text
[SSE 断开]（网络抖动 / serve 重启 / Worker 重连）
    ↓
Worker 同时做两件事（不互相等待）：
  1) 重连 GET /api/event，指数退避 200ms → 2s → 上限 10s
  2) 对账 GET /api/permission/request?location[directory]=<workdir>
    ↓
对每条 OC 侧 pending：
  已知 perID（本地记录）→ 只刷新时间戳
  未知 perID → 走 A.1 第 1-2 步上报 Hub（幂等，200 返回已有）
    ↓
反向检查：Hub 中本 execution 有 pending，但 OC 列表里没有
  → 该审批已失效 → reply-confirm{reply_status:"unknown", tool_outcome:"unknown"}
  → 任务 failed(error_code=approval_lost)
```

频率：断线期间 1s 一次；恢复后降为 10s 一次（仅当存在 pending）；`expires_at` 到点由 Hub 惰性置 `expired`。

补充：对账请求的 `location[directory]` 必须是该 execution 的工作目录绝对路径，且一个 execution 一个独立目录——否则会把别的 execution 的 pending 一起捞进来（见 D.4）。

**交互面**：Worker → OC（SSE 重连 + permission list）；Worker → Hub（create / reply-confirm / fail）；Hub → DB（approvals / tasks / audit）。

### A.4 Worker 重启

```text
Worker 崩溃 / 被重启
  ├─ serve 子进程随进程树退出（S16 新增的 serve 监管必须显式做 Job Object / 进程树 kill）
  │    → 所有 OC pending 失效（F9）
  ├─ claim token 只在 Worker 内存（S17：execstate 明确不落盘）
  │    → 重启后无法认证任何 execution 写请求：不能 fail、不能 reply-confirm、不能上报 unknown
  ├─ execstate 快照只有 execution_id / phase / runtime_pid，没有审批字段（S17）
  │    → 无法判断崩溃时是否有 pending、是否已经发出 reply
  └─ 恢复流程：
       1) 启动自检读到 Active 快照 → 清理本地上下文（EndExecution），不尝试复活
       2) 不向 Hub 发 execution 写请求（无 token，必然 401/409，且无法证明身份）
       3) 等待租约到期，由 Hub 的 ReclaimExpiredExecution 统一收尾
       4) Hub 收尾时执行安全判定（F.9）：
            存在 approved 且 reply_confirmed_at IS NULL → 任务 failed(approval_delivery_unknown)
            否则按既有规则回 pending / failed(max_attempts) / cancelled
```

**设计决定**：不做"Worker 原地复活继续同一 execution"。理由四条：claim token 不落盘（S17）、快照不含审批信息（S17）、serve 的 session 上下文已丢、恢复正确性成本远高于重跑。

**代价**：Worker 重启期间发生的一切只能由 Hub 依据数据库推断。尤其"reply 已收到 204、confirm 还没写"的窗口，必须由 F.9 的回收判定兜底；否则任务回 pending 重跑会把可能已经执行过的危险操作再执行一次。

**交互面**：Worker → 本地 execstate（读快照、清槽位）；Hub → DB（execution / approvals / tasks / audit）；OC 无存活实例，Worker 与 Hub 都不再调用 OC。

### A.5 OpenCode serve 重启（Worker 存活）

```text
serve 进程异常退出
  → Worker 检测子进程退出（stdout EOF / 进程句柄 / 端口探活失败）
  → 若存在 pending 审批：
       reply-confirm{reply_status:"unknown", tool_outcome:"unknown"}
       audit approval.reply_unconfirmed
       POST W/executions/{id}/fail {error_code:"opencode_serve_exited"}
  → 若无 pending：按既有 runtime_error 处理，任务 failed
  → 不重启 serve 续跑同一 session：session 可读（F9），但对话上下文与 pending 都不可靠
```

状态变化：`task_approvals` 该 execution 的 pending → cancelled（随 fail 事务）；已 approved 未确认的行先由 reply-confirm 置 `reply_status='unknown'`；`tasks: waiting_approval|running → failed`；`task_executions: active → ended(outcome=failed)`。

**交互面**：Worker → OC（检测进程退出，不重建 session）+ Hub（reply-confirm / fail）；Hub → DB（approvals / executions / tasks / audit）。

### A.6 多个 pending 并发

```text
一个 execution 内出现 N 个 permission.asked（并行工具调用）
  → 每个 perID 独立一条 task_approvals（唯一索引保证）
  → tasks 只迁移一次：条件 UPDATE `WHERE status='running'`，已是 waiting_approval 时 0 行，忽略
  → UI 显示 N 条，用户逐条决策
  → 任一条 rejected（Hub 事务内）：
       本条 pending → rejected；同一 execution 其余 pending → cancelled；tasks → failed
       （已 approved 未确认的行保持 approved，交由 reply-confirm / F.9 收尾）
       Worker 对 OC 逐条 reply reject（尽力而为，404 忽略）；execution ended(failed)
  → 全部 approved 且全部 reply-confirm 成功：
       tasks: waiting_approval → running
       判定用子查询 `NOT EXISTS(SELECT 1 FROM task_approvals WHERE execution_id=? AND status='pending')`
       禁止用内存计数器（Worker 重启会丢）
```

**交互面**：Worker → OC（逐条 reply）+ Hub（逐条 create / confirm）；Hub → DB（N 行 approvals、一次任务状态迁移、N 条 audit）。

T11 未验证多个 ask 是否真的会并发出现。本设计**不假设 OC 的串行/并发行为**：Worker 必须按列表驱动处理任意顺序、任意数量，不依赖"一次只有一条"。

### A.7 审批超时与租约过期

```text
现状冲突：租约 300s（S12） < 审批超时 600s（S6）
含义：Worker 若在等待期停止续租，300s 后 execution 被回收、pending 被置 cancelled，
      用户 600s 的等待窗口根本用不完，表现为"点了批准却提示执行已结束"。
设计要求：审批超时 = min(300, lease_seconds)，租约由 Worker 在等待期持续续期（F.4）。

case 1 用户不决策：
  expires_at 到点 → Hub 读路径 ExpireIfDue → status=expired
  Worker 的 wait 返回 expired → reply reject → reply-confirm{reject, not_executed}
  tasks: waiting_approval → failed；execution ended(failed)
  audit: approval.decided(actor=system, decision=expired)

case 2 Worker 死亡：
  租约到期 → ReclaimExpiredExecution（既有 reclaim 路径）
  → 同一事务：execution ended、pending approvals → cancelled、task → pending/failed；若存在 approved 未确认，task → failed(approval_delivery_unknown)（F.9）
  → 孤儿子进程由 Worker 侧进程树清理，或随端口/密码失效自然死亡

case 3 决策与回收竞争：
  两个事务都只 UPDATE `status='pending'` 且各自校验 execution active
  → 只有一个 RowsAffected=1
  → 决策方 0 行：409 `approval_execution_ended`；回收方 0 行：幂等退出
```

**交互面**：Hub → DB（approvals / executions / tasks / audit）；Worker → Hub（wait / reply-confirm / fail）；OC → Worker（permission 事件）。Hub 从不直接调用 OC。

---

## B. 数据模型与唯一性

### B.1 `task_approvals` 现状核对

| 列 | 类型 | 与桥接的关系 |
|---|---|---|
| `id` | TEXT PK | Hub 内部审批 ID（UUIDv7） |
| `task_id` / `execution_id` | TEXT FK CASCADE | 归属；一个审批只属于一个 execution |
| `action` | TEXT | 直接来自 OC 时只有 `read` / `shell` 这类粗粒度值，信息量不足 → 建议存 `"<tool>: <resources 摘要>"`，≤500 |
| `description` | TEXT DEFAULT '' | 人可读说明（脱敏后），≤4000 |
| `risk_level` | low / medium / high | 桥接路径由工具与资源映射（D.8），不采信 Worker 自报 |
| `status` | pending / approved / rejected / expired / cancelled | L1 决策状态 |
| `source` | opencode_permission / worker_scanner / hub | 桥接固定 `opencode_permission` |
| `external_request_id` | TEXT DEFAULT '' | **= OC `permission.id`（`per_…`）** |
| `requested_by` / `decided_by` / `decision_note` | TEXT | 审计标签，V0.1 无用户认证，**不是可信身份** |
| `decided_at` / `delivered_at` / `reply_confirmed_at` / `reply_status` | — | L2 送达证据链，当前无写入者 |
| `expires_at` | TEXT NOT NULL | 审批超时 |

**缺失字段**：`tool_call_id` 需新增列，列名建议 `external_tool_call_id`（与 `external_request_id` 命名对齐；请求字段仍叫 `tool_call_id`），见 B.3-C；`resources` / `session_id` 明确**不落库**（只进 action / description 与内存，见 D.7）。本任务不改 Schema。

### B.2 `external_request_id` 的唯一性范围

| 问题 | 结论 |
|---|---|
| 唯一范围 | **单个 execution 内**（S9 已如此）：`(execution_id, external_request_id) WHERE != ''` |
| 不同 execution 之间能否相同 | **允许**。不同 execution 是不同 serve 进程，`per_` id 理论上可碰撞；按 execution 隔离更安全，也避免历史数据互相阻塞 |
| 查询是否总带 execution | 必须。现有 `FindByExternalRequest(ctx, executionID, externalRequestID)` 已带 |
| 空串风险 | 部分索引 `WHERE external_request_id != ''` 让空串绕过唯一约束，`FindByExternalRequest` 也不排除空串。桥接入口必须校验非空，否则重复上报无法被数据库判重（只能靠内存 Map，B.4 明确禁止） |
| 格式 | 桥接路径专用校验：`^per_[A-Za-z0-9]{8,40}$`，长度 ≤ 64 |

### B.3 `source.toolCallID` 的保存与校验

现状无列可存（S11）。方案对比：

| 方案 | 优点 | 缺点 | 判定 |
|---|---|---|---|
| A. 塞进 `description` | 零迁移 | 污染人可读字段；不可索引；会被 4000 字符截断 | 否 |
| B. 塞进 `decision_note` | 零迁移 | 语义完全错位 | 否 |
| C. 新增 `external_tool_call_id TEXT NOT NULL DEFAULT ''` + `(execution_id, external_tool_call_id)` 部分索引 | 可校验、可对账、可去重（一次工具调用只应有一条审批） | 需一次迁移 | **推荐** |
| D. 只写审计 details | 零迁移 | 不能参与唯一性/校验，只能事后追溯 | 备选 |

推荐 C，迁移随 A2-10-6 实现单独提交（**本文不落库、不写迁移文件**）：

```sql
-- 建议：00005_approval_bridge.sql（非本次交付）
ALTER TABLE task_approvals ADD COLUMN external_tool_call_id TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX ux_task_approvals_tool_call
    ON task_approvals (execution_id, external_tool_call_id)
    WHERE external_tool_call_id != '';
```

校验规则（C 落地后）：

1. 桥接路径（`source=opencode_permission`）创建的审批必须收到非空 `tool_call_id`，否则 400 `invalid_request`（失败关闭）；控制台手工审批（`source=hub`）允许为空，空值不参与唯一性。
2. 同一 `(execution_id, external_tool_call_id)` 第二条 → 409 `approval_conflict`（重复 ask 不允许静默建两条）；幂等比较 `sameApprovalContent` 必须把 `external_tool_call_id` 纳入（当前只比较 action / description / risk / source），否则同 perID、不同 toolCallID 会被误判为幂等命中。
3. reply 前 Worker 比对 OC 事件里的 `source.toolCallID` 与审批记录一致；不一致 → **不发 reply**，任务 failed，审计 `approval.source_mismatch`。
4. C 落地前的过渡方案：仍要求非空 toolCallID，但只能落在 `description` 末尾的 `[tc=<id>]` 标记，唯一性退化为 `(execution_id, external_request_id)`。**这是临时状态，不得长期保留。**

### B.4 重复 SSE 事件

| 场景 | 处理 |
|---|---|
| 同一条 `permission.asked` 被投递两次 | 创建接口幂等：唯一索引命中 + 内容相同 → 200 返回已有；内容不同 → 409 |
| 重连后事件重放 | 同上 |
| 同一 perID 两次但内容不同（不应发生） | 409 `approval_conflict` + 审计 `approval.conflict`；Worker 对该 perID 立即 reply `reject`（不确定就不放行） |
| 事件流内重复 `permission.replied` | 忽略；Hub 侧 reply-confirm 幂等，OC 侧重复 reply 已 404（T11-D） |

**明确禁止**：只靠内存 Map 去重。内存只能用于"快速跳过"，最终判重必须落到数据库唯一索引。

### B.5 对账发现重复/不一致请求

| OC 列表 | Hub 记录 | 结论 |
|---|---|---|
| 有 per_1 | 有 pending per_1 | 正常，什么都不做 |
| 有 per_2 | 无 | 新发现 → 上报创建（幂等） |
| 无 | 有 pending per_2 | 已失效 → `reply-confirm{unknown, unknown}` + 任务 failed(`approval_lost`) |
| 无 | 有 approved 但无 `reply_confirmed_at` | 已决策未送达 → 重试 reply；仍 404 → `unknown` + failed(`approval_not_delivered`) |
| 有 per_3（内容与 Hub 不同） | 有 pending per_3 | `approval_conflict` + reject（不放行） |

### B.6 不同 execution 之间

- 所有审批查询第一条件都是 `execution_id`，不存在跨 execution 读取。
- 同一 Worker 可并行持有多 execution，每个 execution 一个 serve 进程，sessionID 不共享。
- 不允许"用 execution A 的 claim token 操作 execution B 的审批"：路径里的 executionID + token 哈希在 `VerifyWorkerExecutionScopeTx` 中一起校验。

---

## C. 审批状态机

### C.1 三层分离（本设计的核心）

单一 `status` 无法表达"批准了但没送到"，必须分三层：

```text
L1 决策状态（task_approvals.status）
    (none) ──create──> pending ──┬── decide(approved) ──> approved
                                 ├── decide(rejected) ──> rejected
                                 ├── ExpireIfDue ───────> expired
                                 └── cancelPending ─────> cancelled

L2 送达状态（delivered_at / reply_status / reply_confirmed_at）
    not_delivered ──wait 返回 approved|rejected──> delivered(reply_status='')
        ──reply-confirm{once|reject}──> confirmed
        ──404 / 超时 / 进程死亡──> unknown(reply_status='unknown')

L3 执行结果（不落 task_approvals，写 audit details + 既有日志通道）
    unknown ──tool.success──────────────> completed
            ──tool.failed(aborted)/中断──> not_executed
            ──tool.failed(其他)──────────> executed_failed
            ──无任何事件────────────────> tool_unknown
```

### C.2 十个协议状态

`task_approvals.status` 只有 5 个值，无法表达"已批准但没送到""回复被接受但工具没跑""工具跑了但模型没恢复"。协议状态因此是**派生视图**：由 `task_approvals` 的列 + `tool_outcome` 审计 + `task_executions.status` 共同推导，共 10 个，是代码与测试的统一口径。

| # | 协议状态 | 含义 | 存储 / 推导 | 写入方 |
|---|---|---|---|---|
| P1 | `pending` | 已建审批，等待人决策 | `status='pending'` | Hub create |
| P2 | `approved` | 人已批准，**送达未确认** | `status='approved'` 且 `reply_confirmed_at IS NULL` | Hub decide |
| P3 | `rejected` | 人已拒绝，**送达未确认** | `status='rejected'` 且 `reply_confirmed_at IS NULL` | Hub decide |
| P4 | `expired` | 超过 `expires_at` 仍未决策 | `status='expired'` | Hub expire |
| P5 | `cancelled` | execution 结束 / 任务取消导致失效 | `status='cancelled'` | Hub cancel |
| P6 | `reply_accepted` | OC 已接受 reply（HTTP 204），**不代表工具执行** | `reply_status IN ('once','reject')` 且 `reply_confirmed_at` 非空，`tool_outcome` 为空或 `unknown` | Worker reply-confirm |
| P7 | `tool_completed` | 观察到 `session.tool.success`，或 `tool.failed` 且非 aborted（已执行） | `tool_outcome='completed'` 或 `'failed'`（audit details；P2-5 前不落列） | Worker reply-confirm |
| P8 | `tool_not_executed` | 观察到 `tool.failed(aborted)` 或 `execution.interrupted` | `tool_outcome='not_executed'` | Worker reply-confirm |
| P9 | `tool_unknown` | 回复后既无 success 也无 failed，或 reply 结果不确定 | `tool_outcome='unknown'` 或 `reply_status='unknown'` | Worker；或 Hub 按 F.9 推断 |
| P10 | `model_resumed` | 模型回合继续并结束（`session.execution.succeeded/failed`） | `task_executions.status='ended'` + `outcome` | Worker complete/fail |

允许的转换（其余一律非法）：

```text
P1 pending ──decide(approved)──> P2 approved
           ├─decide(rejected)──> P3 rejected
           ├─ExpireIfDue───────> P4 expired
           └─cancelPending─────> P5 cancelled

P2/P3 ──reply-confirm{once|reject}──> P6 reply_accepted
P6    ──tool.success───────────────> P7 tool_completed
      ├─tool.failed(aborted)────────> P8 tool_not_executed
      └─无事件 / 结果不确定──────────> P9 tool_unknown

P2 + reply_confirmed_at IS NULL ──F.9 回收判定──> P9 tool_unknown（Hub 写入）
P7/P8/P9 ──session.execution.succeeded|failed──> P10 model_resumed（执行级，与审批行解耦）
```

四条硬约束：

1. P6 只证明"OC 收到了回复"（F8），**不得**直接映射为 P7 或 P10。
2. P7 / P8 必须由 OC 事件驱动；没有事件就是 P9，不得默认成功。
3. P10 独立于审批：P7 之后模型仍可能失败；P10 之后也不代表验收通过（验收与审批彻底分离）。
4. `tool_outcome='failed'`（工具确实运行但失败，非 aborted）归入 P7：它证明工具执行过；只有 aborted / interrupted 才是 P8。

### C.3 状态与触发者

| 阶段 | 触发者 | 写入 |
|---|---|---|
| permission 已发现 | Worker（SSE 或对账） | 无 DB 写入（仅内存记录 perID） |
| 已提交 Hub | Worker `POST approvals` | `INSERT` pending + `tasks: running→waiting_approval` + audit `approval.created`（同一事务） |
| 已等待用户决策 | —（pending 的自然状态） | 无 |
| 决策已保存 | 用户 `POST decide` | `UPDATE pending→approved/rejected` + `decided_at` + audit（同一事务）；`tasks: waiting_approval→running` 仅当 approved 且 `NOT EXISTS` 其他 pending |
| 已发送 OpenCode | Worker | 无 Hub 写入；Worker 本地记录 `reply_sent_at` |
| OpenCode 已确认接受 | OC → HTTP 204 | 无（204 本身不上报，也不证明任何执行结果） |
| 回复结果已确认 | Worker `POST reply-confirm` | `reply_confirmed_at` + `reply_status` + audit `approval.reply_confirmed` |
| 工具执行成功/失败 | Worker 观察事件 | audit `approval.tool_outcome`（details 只放枚举） |
| 模型是否恢复 | Worker 观察 `session.execution.succeeded/failed` | 走既有 execution complete/fail |
| 审批失效 | Worker 对账 | `reply-confirm{unknown}` + 任务 failed(`approval_lost`) |
| 审批超时 | Hub 读路径 | `status=expired` + audit |
| 审批结果未知 | Worker | `reply_status='unknown'` + audit `approval.reply_unconfirmed` |
| 已批准但回收时无确认 | Hub reclaim（F.9） | `reply_status='unknown'` + 任务 failed(`approval_delivery_unknown`) + audit |

### C.4 关键不等价关系（代码与 UI 都必须成立）

```text
HTTP 204                          ≠ 工具执行成功
permission.replied                ≠ 工具执行成功
session.tool.success              ≠ 模型已恢复
session.execution.succeeded       = 模型回合正常结束（最终判定）
approved + reply_confirmed_at 非空 = 审批真正送达
approved + reply_confirmed_at 为空 = "已批准，等待 Worker 送达"（UI 必须这样显示）
```

字段语义：

| 组合 | 含义 |
|---|---|
| `status=approved` + `reply_confirmed_at IS NULL` | 已批准、**未生效** |
| `status=approved` + `reply_status='once'` + `reply_confirmed_at NOT NULL` | 已送达 |
| `status=rejected` + `reply_status='reject'` | 已送达（拒绝） |
| `reply_status='unknown'` | 结果未知，按失败关闭处理（任务 failed 或待人工），**禁止重试同一审批** |

### C.5 禁止的转换

| 禁止 | 原因 |
|---|---|
| `approved → rejected/expired/cancelled` | 终态不可逆（`Decide` 已保证） |
| `pending → confirmed`（跳过决策直接确认） | 违反"人必须先决策" |
| `reply_status='once'` 但无 `decided_at` | 无决策的回复 = 绕过审批 |
| `tool_outcome=completed` 且 `reply_status='reject'` | 逻辑矛盾，按安全事件处理 |
| `tasks: waiting_approval → review` | 会跳过审批（状态机已禁止） |

---

## D. 安全约束

### D.1 生产禁用 `always`

依据 F5：`always` 会静默作废同项目其他 session 的 pending——一次批准可能顺手批掉另一条执行的危险操作。

三重强制：

1. Worker 只允许构造 `{decision:"once"}` 或 `{decision:"reject"}`；其他值在类型层面不可达。
2. Hub 的 decide 只接受 `approved|rejected`，`approved → once`、`rejected → reject` 的映射写死在服务端，不从前端透传。
3. OC 事件里的 `save` 字段一律丢弃：不展示、不写日志、不入库。

`approval_mode` 的消费（S18 当前是死字段）：

| approval_mode | 生成的 OC 权限规则 | 桥接行为 |
|---|---|---|
| `interactive` | 危险工具 `effect=ask`，其余 `allow` | 走 G.1–G.4 |
| `pre_authorize` | 危险工具 `effect=deny`（规则集待定，P1-5） | 不应产生 ask；一旦出现 ask 视为配置错误，直接 reject 并失败 |

若某次升级后 OC 只接受 `always`：视为该通道不可用，回退到不带 `--auto` 的 `run` 模式，不得妥协。

### D.2 只允许 `once`

映射表固定：

| Hub 决策 | OC reply |
|---|---|
| approved | `{decision:"once"}` |
| rejected / expired / cancelled | `{decision:"reject"}` |

不提供"记住我的选择""本会话总是允许"等任何入口。

### D.3 缺少 `source.toolCallID` 的处理

| 情形 | 处理 |
|---|---|
| `source.type != "tool"` | 不是工具触发的 ask → 立即 reply `reject` + 审计 `approval.unverified_source` + 任务 failed |
| `source.toolCallID == ""` | 同上（失败关闭）。理由：无法把审批绑定到具体工具调用，无法证明它就是 Worker 看到的那次调用；一旦放行等于给伪造开口子 |
| toolCallID 存在但与 Hub 记录不一致 | 不发 reply，任务 failed，审计 `approval.source_mismatch` |

### D.4 归属校验（execution ↔ permission）

三层，缺一不可：

1. **Hub 层**：`VerifyWorkerExecutionScopeTx(agentID, executionID, claimToken)` → agent 匹配、token 哈希匹配、execution active、租约未过期、`cancel_requested=0`；再按 DB 推导的 project/task 调 `VerifyExecutionScopeTx`（S8）。
2. **记录层**：所有审批读写 SQL 都带 `execution_id`；决策额外要求 `task_id` / `project_id` / `execution.status='active'`（S7 已实现）。
3. **Worker 层**：内存中 `sessionID ↔ executionID` 一对一绑定；一个 execution 一个 serve 进程，进程边界即隔离边界；SSE 事件按 sessionID 过滤，**不接受来自其他 session 的 ask**。

### D.5 跨 execution / 跨 project 防护

| 攻击 | 防护 |
|---|---|
| 用 A 的 claim token 给 B 建审批 | 路径 executionID + token 哈希不匹配 → 409 `not_lease_holder` |
| 给别的项目的 execution 建审批 | execution 从路径取，project/task 从 DB 推导；body 传 `project_id` / `task_id` 会被严格解码拒绝（S4） |
| 用同一 external_request_id 覆盖别人的审批 | 唯一索引限定在 `(execution_id, perID)`，不同 execution 互不可见 |
| 伪造 `per_` id 让 Hub 建审批 | 无实际危害（没有对应 OC 请求，Worker 不会 reply），但会污染审计 → 要求 toolCallID 校验（D.3）；记录超时后 expired |
| 直接改 status 绕过决策 | 只有 `decide`（条件 UPDATE）与系统路径（expire / cancel）能写 status |

### D.6 拒绝后如何保证工具没执行

- OC 侧：`reject` 让工具以 `aborted: "The user declined this tool call"` 结束（T11-B 实测，token 未出现在任何消息/事件中）。
- Hub 侧要求 Worker 上报 `tool_outcome`，并对每条 rejected 审批核对：
  1. 收到 `permission.replied{reply:"reject"}`；
  2. 该 toolCallID **没有** `session.tool.success`；
  3. 若出现 `session.tool.success` → **安全事件**：审计 `approval.reject_violated`、任务立即 failed、UI 红色告警。
- 不把"没有 success 事件"当充分证据：必须同时有 `tool.failed(aborted)` 或 `execution.interrupted`，否则 `tool_outcome=unknown`。

### D.7 敏感参数与资源保护

| 数据 | 处理 |
|---|---|
| `resources`（命令、文件路径） | 只取前 N 项、每项截断（建议 200 字符），密钥模式脱敏（`sk-`、`Bearer `、`ghp_`、`AKIA`、`-----BEGIN`） |
| `metadata`（OC 原始工具输入） | **不落库、不进日志**；只在内存用于风险判定，用完即弃 |
| `save` | 丢弃（D.1） |
| 环境变量 / 凭据 | 永不进入 action / description；serve 用随机密码且只在内存持有 |
| 审计 details | 只放 `tool_outcome` / `risk` / `source_type` 等枚举，不放原始命令 |

### D.8 `risk_level` 映射（桥接路径）

`risk_level` 由 Hub 按"工具名 + 资源范围"判定，**不采信 Worker 自报**（Worker 只报 `tool_name` / `resources`，Hub 做映射）。默认规则：

| 工具 | 条件 | risk_level |
|---|---|---|
| `read` / `list` / `glob` / `grep` | 资源在项目根内 | low |
| `read` | 资源在项目根外（绝对路径 / `..` / 符号链接逃逸） | medium |
| `write` / `edit` | 项目根内 | medium |
| `write` / `edit` | 项目根外 | high |
| `shell` | 只读白名单（`git status` / `git diff` / `ls` / `cat`） | medium |
| `shell` | 其他命令 | high |
| 未知工具 / 无法判定 | — | high |

规则表是 Hub 常量，修改需评审；未知一律 high（失败关闭）。该映射只影响展示与排序，**不改变审批门槛**——所有 ask 都必须由人决策（D.2）。

---

## E. 崩溃恢复与对账

### E.1 恢复矩阵

| # | 故障 | 检测 | 可自动恢复 | 终态 |
|---|---|---|---|---|
| E1 | SSE 断开（进程在） | 读流 EOF / 错误 | 是：退避重连 + location 对账 | 无（继续） |
| E2 | 漏事件（断线期间产生 ask） | 对账：OC 有、Hub 无 | 是：上报创建（幂等） | 无 |
| E3 | Hub 有 pending、OC 已无 | 对账 | 否（无法重建 OC 侧请求） | `unknown` + failed(`approval_lost`) |
| E4 | Hub 重启 | Worker wait 返回 5xx / 连接拒绝 | 是：退避重试 wait；状态全在 DB | 无 |
| E5 | Worker 重启 | 启动自检读 execstate | 否（token 不落盘、快照无审批信息、serve 已死） | 租约回收：无 approved-未确认 → pending / failed(max_attempts)；有 → failed(`approval_delivery_unknown`)（F.9） |
| E6 | OC serve 重启 | 子进程退出 | 否 | `unknown` + failed(`opencode_serve_exited`) |
| E7 | 重复 reply（同 perID） | OC 返回 404 | 是：视为"已处理" | 继续验证 |
| E8 | reply 成功但 confirm 未写成功 | Worker 本地状态 + Hub 无 `reply_confirmed_at` | 是：重试 confirm（首次写入胜出） | 到 `expires_at + 60s`（F.10）仍未确认 → `unknown` |
| E9 | 决策已存、reply 失败 | wait 返回 approved，reply 4xx/5xx | 部分：404 → unknown；5xx → 预算内重试 | `approved` + `unknown` + failed(`approval_not_delivered`) |
| E10 | 决策保存后 Hub 崩溃 | 重启读 DB | 是（决策已持久化） | 无 |
| E11 | SSE 事件重放 | 事件 id 重复 | 是（幂等） | 无 |
| E12 | 对账结果与 Hub 冲突 | 三向比对（B.5） | 视情况 | 可能 failed |

### E.2 必须进入 unknown 的情形

1. 已发送 reply，但既没拿到 204，也没拿到明确 4xx（超时 / 连接重置）；
2. OC 返回 204，但之后没有任何 `permission.replied` / `tool.*` 事件（可能是事件流断了）；
3. Hub 已 approved，但超过送达期限仍无 reply-confirm；
4. serve 非正常退出且存在 pending；
5. Worker 重启后，Hub 侧存在 `approved` 且 `reply_confirmed_at IS NULL`（F.9 推断，Worker 无法上报）。

unknown 的处理：**不放行、不重试同一审批、按失败关闭收尾**（Worker fail 或 reclaim / F.9；F.10 只标记 `reply_status`，不直接改任务），UI 标记"审批结果未知，需人工确认"。绝不假设"点了批准就等于批准生效"。

### E.3 Hub 与 OC 不一致时的判定顺序

```text
1. Hub 是权威：先读 task_approvals
2. OC 列表只用于"发现新"与"确认失效"
3. 冲突时按 OC 是否存在该 perID 判断送达可能性：
     不存在 → 按 E9 再 reply 一次（可能在断线窗口内刚被处理），仍 404 → 无法送达 → unknown
     存在   → 可以送达 → 重试 reply（幂等；OC 侧重复 reply 已 404）
```

### E.4 哪些必须人工介入

`reply_status='unknown'`、`approval_delivery_unknown`、`approval.reject_violated`、`approval.source_mismatch`、`approval.conflict` 五类状态不允许自动重跑，必须在 UI 上可见并要求人工确认后再由用户新建执行。

---

## F. 并发与租约

### F.1 原子性边界

| 操作 | 事务边界 | 锁 |
|---|---|---|
| 创建审批 | 单写事务：scope 校验 + `tasks` 状态迁移 + `INSERT` + audit | SQLite `BEGIN IMMEDIATE`（既有 `database.WriteTx`） |
| 决策 | 单条条件 UPDATE（含 EXISTS 子查询）+ `tasks` 状态迁移 + audit，同一事务 | 同上 |
| 取消 pending | 单条 UPDATE + audit，与"结束 execution"同一事务 | 同上 |
| 确认回复 | 单条 UPDATE `WHERE reply_confirmed_at IS NULL`（首次写入胜出）+ audit | 同上 |
| 长轮询等待 | 不加锁；每轮读事务 + 2s 兜底复查 | 无 |

### F.2 同一 execution 多个 pending

- 允许并存，每个 perID 一行。
- `tasks: running → waiting_approval` 用条件 UPDATE（`WHERE status='running'`），已处于 waiting_approval 时 0 行，忽略。
- 全部审批终结后才回 `running`，判定用 `NOT EXISTS(pending approvals for this execution)` 子查询，**禁止计数器**。

### F.3 多 execution 并行

- 审批按 execution 隔离，无共享写路径。
- 唯一全局争用是 SQLite 写锁；审批写入频率 = 每个 ask 一次，可忽略。
- Worker 侧：一 execution 一 serve（独立端口/密码/XDG）+ 一 SSE 连接，不共用。

### F.4 租约与审批超时的冲突（**当前常量必须改**）

现状（S6 + S12）：`lease_seconds` 默认 300（上限 1800），`defaultApprovalTimeoutSeconds` = 600（上限 3600）。审批超时比租约长一倍。

设计要求：

1. Worker 在等待审批期间**继续 renew**（心跳间隔 ≤ 租约/3），续租循环与审批循环解耦；
2. 审批 `timeout_seconds` 缺省改为 `min(300, lease_seconds)`，上限改为 `lease_seconds`；
3. 需要更长人工窗口时，正确做法是提高 `lease_seconds`，而不是让审批超时超过租约。

### F.5 决策与回收竞争

```text
T1: Decide  UPDATE … WHERE status='pending' AND execution active   → RowsAffected
T2: Reclaim execution ended + pending→cancelled                     → 互斥
```

只有两种结果，都正确：

- **Decide 先提交** → Reclaim 的取消匹配不到 pending（0 行）；审批保持 approved，但 execution 已结束 → reply 必然失败 → 进 E9（`approval_not_delivered`，任务 failed）。这就是"决策时执行已结束"的语义。
- **Reclaim 先提交** → Decide 的 EXISTS 不成立（0 行）→ 复查发现 execution 非 active → 409 `approval_execution_ended`（源码 `ErrApprovalExecutionInactive`）。

### F.6 Worker 断线期间的审批归属

- 心跳停但进程活着：租约到期前仍可续租，审批仍归属该 execution。
- 断线期间用户仍可决策：决策会成功（execution 仍 active），但 Worker 不在，`delivered_at` 不会写 → 最终由 F.9 / F.10 收尾（`approval_delivery_unknown` / `approval_not_delivered`）。
- **设计选择**：允许决策（不锁 UI），但 UI 必须显示"执行已断线，批准可能无法送达"，超时后自动转 unknown。

### F.7 过期 Worker 能否提交审批结果

| 动作 | execution 已结束 / 租约过期 | 结论 |
|---|---|---|
| `POST approvals`（新建） | 拒绝 | 409 `lease_expired` / `approval_execution_ended` / `not_lease_holder` |
| `GET approvals/{id}/wait` | 允许（只读） | 返回当前状态，便于收尾；需 token 哈希 + agent 归属，不查租约 |
| `POST decide`（控制台） | 拒绝（execution 非 active） | 409 `approval_execution_ended` |
| `POST reply-confirm` | **建议允许**（见 G.3 的 O-3） | 目的只是留证据；需 token 哈希 + agent 归属。Worker 重启后无 token，实际无法使用 → 只能由 F.9 兜底 |

### F.8 取消 execution 时的 pending

- 走既有 `cancelPendingApprovalsTx`：同一事务内 pending → cancelled + 审计。
- Worker 的 wait 在 2s 内看到 cancelled → 对 OC 逐条 reply **reject**（尽力而为，404 忽略）→ 结束。
- Worker 已死时：OC 子进程被进程树清理，pending 随进程消失。

### F.9 Worker 崩溃后的"已批准未确认"安全判定

问题：reply 已收到 204，但 reply-confirm 还没写，Worker 就崩溃。工具**可能已经执行**。如果 Hub 只按租约把任务回 pending，下一次执行会重复同一个危险操作。

规则（在 reclaim 的同一写事务内执行）：

```text
IF EXISTS (
  SELECT 1 FROM task_approvals
   WHERE execution_id = ? AND status = 'approved'
     AND reply_confirmed_at IS NULL
) THEN
  UPDATE task_approvals
     SET reply_status = 'unknown', updated_at = ?
   WHERE execution_id = ? AND status = 'approved' AND reply_confirmed_at IS NULL;
  tasks: -> failed, error_code = 'approval_delivery_unknown'
  audit: approval.delivery_unknown (actor=system)
ELSE
  按既有 reclaim 规则: cancelled / pending / failed(max_attempts_exceeded)
END
```

约束：

1. 判定必须与"结束 execution + 取消 pending + 更新任务"在同一写事务内，否则会留下"任务已回 pending、审批却是 approved"的窗口。
2. 进入 failed 后不自动重跑；人工确认后才能新建任务（E.4）。
3. 该规则不依赖 Worker 上报（Worker 已死），是无 Worker 时唯一能闭合证据链的手段。
4. 反向不成立：`status='rejected'` 且未确认不算危险——拒绝不会执行工具；回收按既有规则处理即可。

### F.10 回复送达期限（`reply_confirmed_at` 的兜底）

- 常量 `approval_delivery_grace = 60s`（建议值，需评审），送达期限 = `expires_at + grace`。
- Hub 在 wait / decide / reclaim 的写路径执行 `DeliveryIfDue`：`status IN ('approved','rejected') AND reply_confirmed_at IS NULL AND now > expires_at + grace` → `reply_status='unknown'` + 审计 `approval.delivery_overdue`。
- 不直接把任务置 failed：任务收尾仍由 Worker 的 fail 或 reclaim 负责，避免审批路径越权改任务；但 UI 必须立即显示"结果未知"。
- 分工：F.10 管"Worker 活着、确认迟迟不到"；F.9 管"Worker 已死、租约回收"。
- 该兜底只保证"不会永远显示已批准"，不保证工具没执行——所以仍按 unknown 失败关闭处理（E.4）。

---

## G. API 契约

### G.0 路径风格决策（与既有设计文档的差异，必须先确认）

`docs/api-design.md` 4.8 / 4.9 写的是 `/api/v1/worker/tasks/{id}/approvals`，claim_token 放 body。但 A2-10-5 已落地的约定是（S1–S4）：

- 路径 `/api/v1/worker/executions/{executionID}/…`
- 鉴权 `Authorization: Bearer <worker token>` + `X-Execution-Claim-Token: <claim token>`
- 请求体严格白名单，禁止 `claim_token` / `task_id` / `project_id`

本设计采用**已落地的约定**：task_id 可由 execution 推导（少一个可伪造输入）、claim token 走头不进日志、与 logs / steps / commands 一致。`api-design.md` 需在实现阶段同步修订（O-1）。

本节共 6 类接口：G.1 创建、G.2 等待、G.3 回复确认、G.4 列表、G.5 控制台决策、G.6 事件与审计。

### G.0.1 三类授权检查

| 级别 | 用于 | 校验内容 | 复用 / 新增 |
|---|---|---|---|
| A1 完整写权 | G.1 创建 | agent 归属 + token 哈希 + execution active + 租约未过期 + `cancel_requested=0` | 复用 `VerifyWorkerExecutionScopeTx`（`internal/execution/worker_execution.go`） |
| A2 归属读权 | G.2 等待 / G.3 确认 / G.4 列表 | agent 归属 + token 哈希；**不查 active / 租约** | 新增只读 `verifyExecutionOwnership`（无迁移） |
| A3 控制台 | G.5 决策与查询 | Host / Origin 校验 + project→task→execution 归属；V0.1 无用户认证，`decided_by` 只是审计标签 | 复用 `VerifyExecutionScopeTx` |

A2 是必要的：如果读端点也要求 active + 租约，execution 一结束 Worker 就永远读不到终态，E8 / E9 的证据链无法闭合。

### G.1 `POST /api/v1/worker/executions/{executionID}/approvals`

创建（幂等）。

**请求头**：`Authorization: Bearer <worker token>`、`X-Execution-Claim-Token: <claim token>`

**请求体**（严格白名单，S4）：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `external_request_id` | string | 是 | OC `permission.id`，`^per_[A-Za-z0-9]{8,40}$` |
| `tool_call_id` | string | 是 | OC `source.toolCallID`；为空即 400 |
| `tool_name` | string | 是 | `read` / `write` / `edit` / `shell` / …，≤64 |
| `resources` | string[] | 是（可为空数组） | 最多 10 项，每项 ≤200 字符；服务端再脱敏 |
| `description` | string | 否 | 脱敏后的人可读说明，≤4000 |
| `timeout_seconds` | int | 否 | 默认 `min(300, lease_seconds)`，1..`lease_seconds` |

**不接受**客户端传入 `source` / `risk_level` / `requested_by` / `task_id` / `project_id`：

- `source` 固定 `opencode_permission`；
- `risk_level` 由 Hub 按 D.8 从 `tool_name + resources` 推导；
- `requested_by` 取 `workerFromContext().ID`（S5）；
- `task_id` / `project_id` 从 execution 推导。

`action` 由 Hub 拼成 `"<tool_name>: <resources 首项>"`（≤500），与现有 `CreateApprovalInput.Action` 兼容。

**超时必须显式传值**：`CreateApproval` 在 `timeout_seconds=0` 时会回落默认 600s（S6），这会直接违反 F.4 的"审批超时 ≤ 租约"。桥接 handler 必须始终传 `min(300, lease_seconds)`，不依赖服务端默认值；服务层只校验 1..3600，上限收敛由 handler 完成。

**响应**：`201`（新建）/ `200`（幂等命中）→ 现有 `approvalResponse`（已含 `delivered_at` / `reply_confirmed_at` / `reply_status` / `expires_at`）。

**错误码**：

| code | HTTP | 条件 |
|---|---|---|
| `invalid_request` | 400 | 字段缺失/格式/长度；含 `tool_call_id` 为空、缺 `X-Execution-Claim-Token`（常量名 `codeClaimTokenMissing`，字符串值是 `invalid_request`） |
| `unauthorized` | 401 | worker token 无效 |
| `execution_not_found` | 404 | execution 不存在或不属于该 agent |
| `not_lease_holder` | 409 | claim token 哈希不匹配 |
| `lease_expired` | 409 | 租约过期 |
| `approval_execution_ended` | 409 | execution 非 active（`ErrApprovalExecutionInactive`） |
| `cancel_requested` | 409 | 任务已请求取消 |
| `project_status_conflict` | 409 | 项目非 active |
| `approval_conflict` | 409 | 同 external_request_id / tool_call_id 但内容不同 |

**实现方式**：复用既有 `Service.CreateApproval`（S8 的四步事务），Worker 端点只多做两件事——从路径取 executionID、校验 claim token；不另写一套 SQL。控制台侧的 `createApprovalRequest` 同步补 `tool_call_id` / `tool_name` / `resources` 字段。

**注意**：现有 `writeWorkerExecutionError`（`worker_execution.go`）**没有** `ErrApprovalConflict` / `ErrApprovalExecutionInactive` / `ErrProjectNotActive` 分支，直接复用会落到 500。实现时必须补映射，复用 `writeTaskError` 的既有错误码。

**幂等**：唯一索引 `(execution_id, external_request_id)` + 内容比对（`sameApprovalContent` 需纳入 `external_tool_call_id`，见 B.3）；B.3-C 落地后新增 `(execution_id, external_tool_call_id)` 唯一性。

**授权检查**：A1。

### G.2 `GET /api/v1/worker/executions/{executionID}/approvals/{approvalID}/wait?timeout_seconds=25`

**请求**：路径参数 `executionID`、`approvalID`；查询参数 `timeout_seconds`（默认 25，夹在 1..60，S6）。

**鉴权**：Bearer + `X-Execution-Claim-Token` + A2 归属检查；不要求 execution 仍 active、不要求租约未过期。

**响应 200**：沿用 `approvalResponse`；Worker 实际需要 `{ id, status, reply_status, decided_at, delivered_at, expires_at }`（`decision_note` 仅 approved / rejected 时有值）。

**提前返回条件**：

| 条件 | 返回 status |
|---|---|
| 已决策 | `approved` / `rejected` |
| 已过期 | `expired` |
| 已取消（任务取消 / execution 结束） | `cancelled` |
| `timeout_seconds` 到 | `pending`（Worker 继续等或按策略处理） |

**副作用**：首次返回终态（approved / rejected）时，用独立短写事务写 `delivered_at`（`WHERE delivered_at IS NULL`）；expired / cancelled 不写。该写与长轮询的读事务分开，避免读路径持锁。

**`delivered_at` 的语义边界**：它只表示"Hub 已把终态写进响应"，**不证明 Worker 收到**。唯一送达证据是 `reply_confirmed_at`（C.4）。因此不能把 `delivered_at` 展示成"已送达"。

**错误码**：

| code | HTTP | 条件 |
|---|---|---|
| `invalid_request` | 400 | `timeout_seconds` 非整数 / 越界；缺 claim token 头 |
| `unauthorized` | 401 | worker token 无效 |
| `execution_not_found` | 404 | execution 不存在或不属于该 agent |
| `approval_not_found` | 404 | 审批不存在或不属于该 execution |
| `not_lease_holder` | 409 | token 哈希不匹配 |

**幂等**：只读 + 一次条件更新；重复调用返回同一记录，不改变 `decided_at`。

**授权检查**：A2。

### G.3 `POST /api/v1/worker/executions/{executionID}/approvals/{approvalID}/reply-confirm`

**请求头**：同上。**鉴权** A2（证据优先，不因 execution 结束而拒绝——O-3）。

**请求体**：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `reply_status` | string | 是 | `once` / `reject` / `unknown`（**禁止 `always`**） |
| `tool_outcome` | string | 是 | `completed` / `failed` / `not_executed` / `unknown` |
| `error_message` | string | 否 | ≤1000，脱敏；只用于审计，不回显到 UI 列表 |

`tool_outcome` 语义：`completed` = 观察到 `tool.success`；`failed` = 工具确实运行但失败（非 aborted）；`not_executed` = `tool.failed(aborted)` 或 `execution.interrupted`；`unknown` = 无结论性事件。

**响应 200**：`{ id, status, reply_status, reply_confirmed_at, tool_outcome }`。`tool_outcome` 只写 audit details（S11 无列），响应里即时回显；列表 / 详情不返回该字段（P2-5 再评估加列）。

**一致性矩阵**（`status` × `reply_status`）：

| status \ reply_status | `once` | `reject` | `unknown` |
|---|---|---|---|
| `approved` | 允许 | 409 | 允许（送达不确定） |
| `rejected` | 409 | 允许 | 允许 |
| `expired` | 409 | 允许（Worker 曾发 reject） | 允许 |
| `cancelled` | 409 | 允许 | 允许 |
| `pending` | 409 | 409 | 409（尚未决策不能确认） |

附加规则：

- `reply_confirmed_at` 首次写入胜出（`WHERE reply_confirmed_at IS NULL`）；重复上报不改时间戳、不改 `tool_outcome`，返回 200。
- `tool_outcome='completed'` 且 `reply_status='reject'` → 409 + 审计 `approval.reject_violated`（安全事件，见 D.6）。
- 审批属于别的 execution → 409 `execution_mismatch`（常量已存在）。
- **O-3（待确认）**：execution 已 ended 时是否允许？本设计建议允许（证据优先），与 `api-design.md` 4.9.1 的 `409 execution_ended` 冲突，需评审确认。

**错误码**：`invalid_request` 400、`unauthorized` 401、`execution_not_found` 404、`approval_not_found` 404、`not_lease_holder` 409、`execution_mismatch` 409、`invalid_transition` 409。

**幂等**：首次写入胜出；重复上报 200。**授权检查**：A2。

### G.4 `GET /api/v1/worker/executions/{executionID}/approvals?status=pending&limit=50`

**建议新增**。用于 Worker 重启或长断线后的对账（B.5 / E8 / E9）。

**请求**：路径 `executionID`；查询 `status`（可选，`pending|approved|rejected|expired|cancelled`）、`limit`（默认 50，上限 200，S6）、`offset`（默认 0）。

**响应 200**：沿用 `approvalListResponse`（`items` / `total` / `limit` / `offset`）。

**错误码**：`invalid_request` 400（未知 status、limit 越界）、`unauthorized` 401、`execution_not_found` 404、`not_lease_holder` 409。

**幂等**：只读，天然幂等。**授权检查**：A2。

理由：没有它，Worker 无法回答"我本地记的审批 Hub 还在不在"，只能靠 wait 超时兜底。属于**审计必需**而非便利项。与 `api-design.md` 无冲突（worker 命名空间下新增子资源），但需要 O-2 批准。

### G.5 控制台侧（保持现状，不改契约）

| 端点 | 用途 | 请求关键字段 | 响应 | 幂等 / 错误码 |
|---|---|---|---|---|
| `POST /projects/{p}/tasks/{t}/executions/{e}/approvals` | 手工 / 系统创建 | `action` / `description` / `risk_level` / `source` / `external_request_id` / `tool_call_id`（`source=opencode_permission` 时必填）/ `requested_by` / `timeout_seconds` | `approvalResponse`（201 新建 / 200 幂等） | 唯一索引；400 `invalid_request`、409 `approval_conflict`、409 `project_status_conflict` |
| `GET  …/approvals` | 列表（可按 status） | `status` / `limit` / `offset` | `approvalListResponse`（`items` / `total` / `limit` / `offset`） | 只读；400 `invalid_request` |
| `GET  …/approvals/{id}` | 详情（已含送达字段） | — | `approvalResponse` | 只读；404 `approval_not_found` |
| `POST …/approvals/{id}/decision` | 决策 | `decision`（approved/rejected）、`note`、`decided_by` | `approvalResponse` | 条件 UPDATE；404 `approval_not_found`、409 `approval_already_decided`、409 `approval_expired`、409 `approval_execution_ended` |
| `GET  …/approvals/{id}/wait` | 页面长轮询 | `timeout_seconds`（默认 25，上限 60） | `approvalResponse` | 只读；**不写 `delivered_at`**（该字段只由 Worker 的 G.2 写）；404 `approval_not_found` |

共同契约：

- **授权 A3**：仅 Host / Origin 校验，无用户认证；`decided_by` 是审计标签，不可信（与现有 `approvalResponse` 注释一致）。
- 所有响应沿用 `approvalResponse` / `approvalListResponse`，不新增字段。
- UI 语义（不改 API）：`approved && reply_confirmed_at IS NULL` 显示"已批准，等待 Worker 送达"；`reply_status='unknown'` 或 `approval_delivery_unknown` 显示"结果未知，需人工确认"。

### G.6 事件与审计（第 6 类接口）

| 事件 | 状态 | 触发 / 字段 | 幂等与授权 |
|---|---|---|---|
| `approval.created` | 已有类型（S15） | 创建事务提交后；`{approval_id, execution_id, status, risk_level, source}` | 事务后发布；WS 只读，Host/Origin 校验 |
| `task.updated` | 已有 | 任务状态变化；`{task_id, status}` | 同上 |
| `approval.updated` | **建议新增** | 决策 / 送达 / 确认；`{approval_id, execution_id, status, reply_status, tool_outcome}` | 只在事务提交后发布；不携带 resources / 命令原文 |
| `approval.reply_unconfirmed` | 建议新增（审计事件，非 WS） | 写 `audit_events`；`{approval_id, reply_status, reason}` | 审计表按 ID 追加，不做去重 |
| `approval.delivery_unknown` | 建议新增（审计事件，非 WS） | F.9 回收判定；`{approval_id, execution_id}` | 同上 |
| `approval.tool_outcome` | 建议新增（审计事件） | reply-confirm 时；`{approval_id, tool_outcome}` | 同上 |

事件字段里**不得**出现 `resources`、命令原文、密钥；需要展示时由列表接口读取脱敏后的 `action`。

---

## H. 测试计划

> 全部为**计划**，本轮未执行。失败判定必须可自动断言，不依赖人工目测。

### H.1 必测矩阵（16 项）

| # | 用例 | 测试对象 | 操作步骤 | 预期状态 | 失败判定 |
|---|---|---|---|---|---|
| 1 | 正常允许 | Hub + Worker + 假 OC | ask → create → decide approved → reply once → confirm(once, completed) | `approved` + `reply_status=once` + `reply_confirmed_at` 非空；任务回 running | 任一字段缺失，或任务未回 running |
| 2 | 正常拒绝 | 同上 | decide rejected → reply reject → confirm(reject, not_executed) | `rejected` + `reject`；任务 failed；execution ended(failed) | 任务未 failed，或 reply_status 不是 reject |
| 3 | 同一 SSE 事件重复投递 | Hub | 同一 payload 连发 5 次 create | 1 行记录；1 次 201 + 4 次 200；无 5xx | 出现 2 行，或出现 5xx |
| 4 | 相同 permission 重复上报（内容不同） | Hub | 同 external_request_id，改 action 再报 | 409 `approval_conflict`；原记录不变 | 返回 200 且覆盖了内容 |
| 5 | 多 pending 并发 | Hub + Worker | 同 execution 3 条 pending，逐条决策 | 3 行独立；全部终结后任务才回 running | 提前回 running，或记录串行覆盖 |
| 6 | SSE 断线对账 | Worker + 真 OC | 断流 → 触发 ask → 重连 + 对账 | 找回 perID；只建 1 行；无重复 reply | 丢失（无记录）或重复（2 行 / 2 次 reply） |
| 7 | Worker 重启 | Worker + Hub | 有 pending 时 kill Worker 再启动，等租约到期 | 审批 cancelled；无 approved-未确认 → 任务 pending / failed(max_attempts)；有 → failed(`approval_delivery_unknown`) | 任务卡在 waiting_approval，或把"已批准未确认"直接回 pending 重跑 |
| 8 | Serve 重启 | Worker + 真 OC | 有 pending 时 kill serve | `reply_status=unknown`；任务 failed(`opencode_serve_exited`) | 假装成功，或把 204 当送达 |
| 9 | Hub 重启 | Hub | 决策后立即重启 Hub | 决策不丢；wait 重连后拿到同一结果 | 决策丢失或出现两条记录 |
| 10 | 租约过期与决策竞争 | Hub | 人工控制事务顺序：先 reclaim 后 decide | decide 返回 409 `approval_execution_ended`；审批 cancelled | 决策生效（出现无法送达的 approved） |
| 11 | 取消 execution | Hub | 有 pending 时取消任务 | pending → cancelled + 审计；Worker wait 收到 cancelled | 审批仍 pending |
| 12 | 跨 execution 伪造审批 | Hub | 用 A 的 claim token 打 B 的 executionID | 409 `not_lease_holder`；B 无新记录 | 写入成功 |
| 13 | 缺少 toolCallID | Worker + Hub | 构造无 `source` 的 ask（手工 POST OC permission） | Worker 不建审批，直接 reply reject，任务 failed | 建了审批 |
| 14 | 重复回复 | Worker + 真 OC | 同 perID reply 两次 | 第一次 204，第二次 404；工具只执行一次 | 出现两次 `tool.success` |
| 15 | 回复成功但 Worker 未确认 | Hub + Worker | 拦截 reply-confirm（断网/改 host） | 停在 approved；超过 `expires_at + 60s` 后 `unknown`（F.10）；任务 failed(`approval_not_delivered`) | 显示"已批准"且永远无告警 |
| 16 | `always` 被拒绝 | Worker | 尝试构造 `{decision:"always"}` | 类型层不可达 / 服务端拒绝；无持久规则产生（`/api/permission/saved` 为空） | 请求发出并生效 |

以上 16 项的当前状态均为 **`NOT EXECUTED`**（未执行、未授权执行）。

### H.2 实现前必须补测（T11 未覆盖）

| # | 用例 | 为什么必须 |
|---|---|---|
| 17 | `shell` 工具的 ask 全链路 | T11 只验证了 `read`；`shell` 才是有破坏力的路径 |
| 18 | 拒绝后模型是否换工具重试 | 若重试会再产生 ask，需确认不会绕过审批 |
| 19 | 断线超过审批超时 | 必须 `expired` 而不是永远 pending |
| 20 | 同 execution 内 approve 一条、reject 另一条 | 验证 F.2 / A.6 的"任一拒绝即整体失败" |
| 21 | 同项目两个 execution 并行审批 | 验证 F5 类干扰在桥接后不复现（不得产生项目级规则） |

以上 5 项的当前状态均为 **`NOT EXECUTED`**，且需要单独授权的真实模型请求。

### H.3 测试替身边界

- Hub 单测：真实 SQLite（沿用 `service_test.go` 的临时库风格）。
- Worker 集成：`httptest` 假 OC，验证时序、幂等、404 分支——**不能替代** T11 的真实 OC 用例。
- 真实 OC：沿用 T11 的隔离目录 + 独立 serve，只跑关键路径，每条路径最多 1 次模型请求。

---

## I. 最终报告

### I.1 T11 已验证 vs T12 依赖边界

| 能力 | T11 状态 | T12 是否依赖 |
|---|---|---|
| ask → reply once → 工具执行 → 模型继续 | 已验证（`read`） | 是（A.1） |
| reject → 工具未执行 → 执行中断 | 已验证 | 是（A.2、D.6） |
| SSE 断线 → 对账找回 | 已验证 | 是（A.3） |
| 重复 reply 404 | 已验证 | 是（E.7、H.14） |
| serve 重启后 pending 失效 | 已验证 | 是（A.5、E.6） |
| Worker 重启后的证据链 / 回收语义 | **未验证**（T11 未涉及） | 是（A.4、F.9、H.7） |
| `once` / `always` 语义 | 已验证 | 是（D.1、D.2） |
| `shell` / `write` / `edit` 的 ask | **未验证** | 设计假设一致，需 H.17 |
| 多 ask 并发 / 串行 | **未验证** | A.6 明确不假设顺序 |
| 等待期取消 / 租约竞争 | **未验证** | F.5 是推理，需 H.10 |
| 模型拒后重试 | **未验证** | 需 H.18 |
| Worker 侧审批端点（创建 / 确认 / 列表） | **未实现** | G.1、G.3、G.4 为设计；G.2 复用控制台 wait 的服务逻辑 |

### I.2 源码与设计的差距

| # | 差距 | 证据 | 工作量 |
|---|---|---|---|
| G1 | Worker 命名空间没有任何 approvals 端点 | S1 | 3 个 handler + service 方法 |
| G2 | `delivered_at` / `reply_confirmed_at` / `reply_status` 无写入者 | S10 | 2 处条件 UPDATE + 1 个 confirm 接口 |
| G3 | `waiting_approval` 状态无调用方 | S13 | 创建 / 决策事务内各一处调用 |
| G4 | 无 `tool_call_id` 列（resources / session_id 明确不落库） | S11 | 1 个迁移（建议 00005） |
| G5 | `FindByExternalRequest` 不排除空串 | S8 | 桥接入口非空校验（零迁移） |
| G6 | `approval_mode` 到 Worker 后成死字段 | S18 | Worker 消费它生成 OC 规则集 |
| G7 | 无 `approval.updated` 事件 | S15 | 新增类型 + 发布点（可选） |
| G8 | `MustReleaseExecution` 语义对 `waiting_approval→running` 是错的且无调用者 | S14 | 改名或补 `to.OccupiesExecution()` 判断 |
| G9 | 审批超时 600s > 租约 300s | S6 + S12 | 改默认值 + 强制续租（F.4） |
| G10 | Worker 没有任何 OC HTTP 客户端，只有 `opencode run` | S16 | 新增 serve 生命周期 + SSE 客户端 + 对账 |
| G11 | 回收路径只取消 pending，不区分「approved 但未确认」 | `reclaim.go` + S10 | 1 个 EXISTS 判定 + 条件 UPDATE + 审计（F.9） |
| G12 | 没有「已决策但迟迟未确认」的送达期限兜底 | `execution_approvals.go` | 1 个条件 UPDATE + 审计（F.10） |

### I.3 完整状态机（汇总）

10 个协议状态（P1–P10）的完整定义与转换见 C.2；下图是 L1 决策层与 L2 送达层的合并视图，P10（模型回合结束）不画在审批行内，由 `task_executions.status` 表达。

```text
                  create (Hub / Worker 触发)
    (none) ───────────────────────> pending ──── decide(approved) ──> approved
      ▲                                │                                │
      │                                ├──── decide(rejected) ──> rejected
      │                                ├──── ExpireIfDue ──────> expired
      │                                └──── cancelPending ────> cancelled
      │                                                                 │
      │        wait 返回终态 → delivered_at（仅 approved / rejected）    │
      │                                                                 ▼
      │                                    reply-confirm {once|reject|unknown}
      │                                              │
      │                                              ├─ confirmed（reply_status=once|reject）
      │                                              └─ unknown（超时 / 404 / 进程死亡）

 任务：running ──needs_approval──> waiting_approval ──approval_granted──> running
                                        └──────────approval_rejected────> failed

 执行：审批期间保持 active；rejected / 超时 / 取消 / 失败时 ended
```

### I.4 API 契约（汇总）

明细字段、错误码与幂等规则见 G.1–G.6。

| # | 方法 | 路径 | 授权 | 幂等 |
|---|---|---|---|---|
| 1 | POST | `/api/v1/worker/executions/{eid}/approvals` | A1 完整写权 | 唯一索引 + 内容比对（201/200） |
| 2 | GET | `…/approvals/{aid}/wait` | A2 归属读权 | 只读 + 一次 `delivered_at` 条件写 |
| 3 | POST | `…/approvals/{aid}/reply-confirm` | A2 归属读权 | 首次写入胜出（重复上报 200） |
| 4 | GET | `…/approvals?status=pending` | A2 归属读权 | 只读（建议新增，O-2） |
| 5 | POST | `/projects/{p}/tasks/{t}/executions/{e}/approvals`（+ list / detail / decision / wait） | A3 控制台 | 唯一索引 + 条件 UPDATE |
| 6 | WS / audit | `approval.created` / `approval.updated` / `approval.*` 审计 | A3 只读 | 事务提交后发布，审计表追加 |

三类授权：A1 = agent 归属 + token 哈希 + active + 租约 + 未取消；A2 = agent 归属 + token 哈希（不查 active / 租约，保证结束后仍能读终态）；A3 = Host / Origin + project→task→execution 归属，`decided_by` 仅为审计标签。
### I.5 并发 / 恢复 / 安全（汇总）

- **并发**：按 execution 隔离；任务状态用条件 UPDATE + `NOT EXISTS` 子查询；审批行靠唯一索引；SQLite 写事务串行。
- **恢复**：SSE 触发 + 列表对账双通道；数据库为权威；unknown 一律失败关闭；已决策未确认由 F.9 / F.10 兜底。
- **安全**：禁 `always`、只 `once`、必带 toolCallID、三层归属校验、拒绝后核对 `tool.failed` 且禁止 `tool.success`、参数脱敏且 metadata 不落库。

### I.6 测试矩阵（汇总）

明细见 H.1；本轮**全部为计划，NOT EXECUTED**。`真实模型请求` 一列是执行该用例所需的上限。

| # | 场景 | 层 | 真实模型请求 | 关键断言 |
|---|---|---|---|---|
| 1 | 正常允许 | Hub + Worker + 假 OC | 0 | `approved` + `reply_status=once` + `reply_confirmed_at` 非空；任务回 running |
| 2 | 正常拒绝 | 同上 | 0 | `rejected` + `reject`；任务 failed；工具未执行 |
| 3 | 同一 SSE 事件重复投递 | Hub | 0 | 1 行记录；1×201 + 4×200；无 5xx |
| 4 | 相同 perID、内容不同 | Hub | 0 | 409 `approval_conflict`；原记录不变 |
| 5 | 同 execution 多 pending | Hub + Worker | 0 | 3 行独立；全部终结后才回 running |
| 6 | SSE 断线后对账 | Worker + 真 OC | ≤1 | 找回 perID；只建 1 行；只 reply 1 次 |
| 7 | Worker 重启 | Worker + Hub | 0 | pending → cancelled；按 F.9 决定 pending / failed |
| 8 | Serve 重启 | Worker + 真 OC | ≤1 | `reply_status=unknown`；任务 failed(`opencode_serve_exited`) |
| 9 | Hub 重启 | Hub | 0 | 决策不丢；wait 重连拿到同一结果 |
| 10 | 租约回收 vs 决策竞争 | Hub | 0 | 决策方 409；不产生"approved 但 execution 已结束"的假成功 |
| 11 | 取消 execution | Hub | 0 | pending → cancelled + 审计 |
| 12 | 跨 execution 伪造 | Hub | 0 | 409 `not_lease_holder`；目标 execution 无新记录 |
| 13 | 缺 `source.toolCallID` | Worker + Hub | 0 | 不建审批；直接 reject；任务 failed |
| 14 | 重复 reply | Worker + 真 OC | ≤1 | 204 → 404；只执行一次 |
| 15 | reply 成功但 confirm 未写 | Hub + Worker | 0 | 停在 approved；超时后 unknown；任务 failed |
| 16 | `always` 被拒绝 | Worker | 0 | 类型层不可达 / 服务端拒绝；无持久规则 |

H.2 的 17–21 是**实现前补测**（`shell` 的 ask、拒后重试、断线超时、多 pending 交互、跨 execution 干扰），每条 ≤1 次模型请求，需单独授权；未完成前不得进入实现。

### I.7 风险清单

**P0（不解决不能实现）**

| # | 风险 | 影响 | 处置 |
|---|---|---|---|
| P0-1 | 无 toolCallID 存储列 | 无法证明审批对应真实工具调用，可被伪造 | 迁移 00005（B.3-C） |
| P0-2 | 审批超时 600s > 租约 300s | 用户还在看，审批已被回收成 cancelled | 改默认值 + 强制续租（F.4） |
| P0-3 | `waiting_approval` 无调用方 | 任务永远停在 running，UI 无法表达"等审批" | 创建 / 决策事务内接入（I.2 G3） |
| P0-4 | 无 worker approvals 端点 | 桥接根本不存在 | 实现 G.1–G.3 |
| P0-5 | 204 被当成功 | 假成功：UI 显示"已批准"但工具没跑 | C.4 三层状态 + `tool_outcome` 上报 |
| P0-6 | Worker 重启时 approved-未确认被回收成 pending | 可能重复执行已批准的危险操作 | F.9 回收判定 + `approval_delivery_unknown` |

**P1（先决策再实现）**

| # | 风险 | 说明 |
|---|---|---|
| P1-1 | api-design.md 4.8/4.9 的路径与 claim_token 位置和已落地约定冲突 | O-1 |
| P1-2 | reply-confirm 在 execution 已 ended 时是否允许 | O-3 |
| P1-3 | 缺 Worker 侧 list 端点导致恢复能力不足 | O-2 |
| P1-4 | `MustReleaseExecution` 语义陷阱 | 改名或补判断 |
| P1-5 | `approval_mode=pre_authorize` 的 OC 规则集尚未定义 | 无 ask 才可不桥接，规则集需安全确认 |
| P1-6 | 多 pending 的"任一拒绝即整体失败"未验证 | H.20 |

**P2（可延后）**

| # | 风险 |
|---|---|
| P2-1 | 缺 `approval.updated` WS 事件，前端靠轮询 |
| P2-2 | 资源 / 命令脱敏词表未定 |
| P2-3 | 审批三段延迟（decide→deliver→confirm）无指标 |
| P2-4 | 跨模型差异（不同模型 ask 频率）未知 |
| P2-5 | 审计 details 的 schema 未统一 |

### I.8 是否具备进入独立审查的条件

**具备，但需先关闭三条开放决策（O-1 / O-2 / O-3）并落实三项 P0 前置**。设计已覆盖七条流程、10 个协议状态、6 类接口、16 + 5 条测试、完整恢复矩阵与原子性边界；剩余争点都是"语义选择"或"需要一次迁移评审"，不是结构性缺陷。

### I.9 仍阻塞生产实现的问题

1. **O-1 Worker 端点路径与 claim token 位置**：以已落地的 `/worker/executions/{id}/…` + `X-Execution-Claim-Token` 为准（本文倾向），还是按 `api-design.md` 4.8 的 `/worker/tasks/{id}/approvals` + body？必须二选一，并同步文档。
2. **O-2 是否新增 Worker 侧 list 端点**：不加则 Worker 重启后无法核对 Hub 状态，只能靠 wait 超时（能力缺口）。
3. **O-3 `reply-confirm` 在 execution 已结束时的语义**：允许（留证据）还是 409（严格）？两者都会留下"已批准但无送达证据"的窗口，需产品确认 UI 语义。
4. **P0-1 迁移**：新增 `external_tool_call_id` 属于 Schema 变更，本任务无权批准，需单独走迁移评审。
5. **P0-2 常量调整**：改审批超时默认值与续租策略会影响既有行为，需确认无回归。
6. **H.17 / H.18 / H.20 未验证**：`shell` 的 ask、模型拒后重试、多 pending 交互，必须在实现前用真实 OC 补测（每条 ≤1 次模型请求，需单独授权）。
7. **P0-6 回收判定**：在 reclaim 事务里新增"approved 未确认 → 任务 failed"会改变既有租约回收行为，需迁移评审与 H.7 / H.15 回归。
8. **Worker 重启不可上报**：claim token 不落盘是既有安全设计，也意味着 Worker 重启后一切证据只能由 Hub 推断；若要求 Worker 上报 unknown，需另行决定是否持久化短期 token（本设计不建议）。

### I.10 结论

> **CONDITIONAL PASS**

判定理由分三类：

1. **三条开放决策（O-1 / O-2 / O-3）** 属架构与文档层面的选择，本任务无权自行决定；
2. **三项 P0 前置**（toolCallID 迁移、审批超时与租约的常量冲突、Worker 崩溃时 approved-未确认的回收判定）必须在动工前关闭，否则会出现"设计能跑通、生产中审批被静默作废"或"危险操作被重复执行"的缺陷；
3. **H.2 的未验证行为**（`shell` 的 ask、多 pending 交互、模型拒后重试等）必须在实现前用真实 OC 补测，不得当作设计前提。

前置条件清单（共 6 项）：

| # | 条件 | 关闭方式 |
|---|---|---|
| 1 | O-1 路径与 claim token 位置 | 以本文 G.0 为准，修订 `api-design.md` 4.8 / 4.9 |
| 2 | O-2 Worker 侧 list 端点 | 批准新增 G.4 |
| 3 | O-3 reply-confirm 在 execution 结束后的语义 | 产品确认；本文建议允许（证据优先） |
| 4 | P0-1 toolCallID 存储 | 单独迁移评审（建议 00005） |
| 5 | P0-2 审批超时 ≤ 租约 | 改默认值 + 等待期持续续租，回归 H.10 |
| 6 | P0-6 回收时 approved-未确认判定 | reclaim 事务新增判定，回归 H.7 / H.15 |

补齐上述 6 项并完成 H.2 补测后可升级为 PASS 并进入独立审查。

**本文件不构成生产实现授权；也不代表任何设计测试已执行。**