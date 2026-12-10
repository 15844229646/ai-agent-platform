# T12-R1 Muse 独立审查报告

- 审查对象：`docs/phase2-audit/PHASE2_A2_10_6_T12_R1_PROTOCOL_DESIGN.md`（31017 字符，Model B = Muse Ember 1.1 独立审查；R1 作者 DeepSeek V4.1 Flash）
- 对照：`docs/phase2-audit/PHASE2_A2_10_6_T12_PROTOCOL_DESIGN.md`、`PHASE2_A2_10_6_T11_REPORT.md`、`PHASE2_A2_10_6_FEASIBILITY_AUDIT.md`
- 源码基线：主仓库 `D:\.AcmpJob\ai-agent-platform`，Git main = `2d06c0f3f6226778751d42a389fc169cb9064910`
- 方法：R1 全文精读（§0–§10）+ 真实源码逐函数核对。每个结论标注 **SOURCE VERIFIED**（源码直读）/ **DESIGN VERIFIED**（协议推演）/ **NOT EXECUTED**（未运行）。不接受 R1 §10 的 CONDITIONAL PASS 自评。
- 约束遵守：未修改任何生产代码/SQL/迁移/配置/原始设计文档；未运行真实模型请求；未提交 Git。本报告是唯一新增文件。输出路径：`docs/phase2-audit/PHASE2_A2_10_6_T12_R1_INDEPENDENT_REVIEW.md`。

## 1. 总体判定：CONDITIONAL PASS

**判定：CONDITIONAL PASS（补齐限定条件后重新审查）——两个原始设计 P0 在纸面上确已关闭，但存在 1 项设计级新 P0 级缺陷（近租约边界的误判续租）、3 项 P1 与 3 个既有实现缺口（GAP-1/2/3）。在限定条件全部满足且 GAP-1 接线 landing 之前，不得进入审批桥接实现阶段。本审查无权批准生产代码修改。**

R1 的核心判断经源码复核成立：续租三谓词（`internal/execution/store.go:356-366`）、决策 EXISTS 谓词（`internal/execution/execution_approvals.go:267-286`）、回收三步序谓词（`internal/execution/reclaim.go:63-86`）与设计 §2.6 三条 SQL 逐字一致；事务隔离由 `_txlock=immediate`（`internal/database/database.go:63`）+ `busy_timeout(5000)`（同 56 行）支撑写事务串行化；`MustReleaseExecution` 新公式 `from.OccupiesExecution() && !to.OccupiesExecution()`（设计 §3.2）与真实状态机（`internal/task/state.go:56-58` 占用集、70-89 转换表）逐项吻合，15 条转换差异恰好 3 处（claimed→running、running→waiting_approval、waiting_approval→running）经独立复算确认。但 R1 有一处公式级隐患与三处论断失真，本报告逐项给出。

| 对象 | 结论 |
|---|---|
| 原 P0-1（租约与审批等待冲突） | **设计关闭，附 1 项新 P0 级隐患**：续租公式 `clamp(min(worker_config, remaining/3), 5s, 60s)` 在 Worker 时钟偏差/请求滞后下，`remaining` 小于约 15s 时下限 5s 会把续租推过租约到期线（Q1，附时序 A-2）。修复（下限改自适应或取消下限）前不算完全关闭 |
| 原 P0-2（`MustReleaseExecution` 语义错误） | **设计关闭**：新公式与占用集分离语义正确；函数当前零生产调用（`internal/task/state.go:141` 定义仅被测试引用），真正的结束路径 `endExecutionWithVerifier`（`internal/execution/service.go:587`）走 `ValidateTransition` + 无条件 `store.End`，不依赖该守卫 |
| GAP-1（Hub sweep 未接线） | **属实，处置方向正确但未落地**：`ReclaimAllExpired` 全仓零调用（仅定义 `internal/execution/reclaim.go:194`）；`lease_sweep_interval_seconds` 仅出现在配置定义/默认值（`internal/config/config.go:34,52`），无任何读取点；Hub `main.go` 仅 HTTP 服务 goroutine（160-173 行），无 ticker。判定为**最严重残留风险**（见 Q3） |
| GAP-2（`abandon_task_ids` 缺失） | **属实**：心跳响应仅 `status/server_time/worker_id` 三字段（`internal/httpapi/workers.go:100-104`）；全仓 `abandon` 命中仅注释承诺（`reclaim.go:40`、`service.go:401`）与常量 `OutcomeAbandoned`（`store.go:48`）。R1 推荐方案 (b)（只靠 renew 409）可接受，但须接受其代价（见 E 节） |
| GAP-3（Worker 无执行循环） | **属实**：`workers/windows/main.go` 命令集仅 help/version/check-config/check-hub/pair/heartbeat/status（3-44 行）；`Client.Renew` 生产调用点为 0（仅测试 `hub_integration_test.go:181`、`client_test.go:250,316` 调用），`NewRunner` 生产调用点为 0（仅测试）。设计能力与已实现能力必须严格区分（见 F 节） |
| §2.9 `approved→unknown` 补写 | **设计正确，现实现缺失**：`cancelPendingApprovalsTx`（`execution_approvals.go:385-434`）只 UPDATE `status='pending'`，approved 行永不置 `unknown`。影响见 Q4/F 节（P1） |
| 五项待确认 C1–C5 | 逐项判定见 H 节：C1 须在实现前定（P1）；C2 是 GAP-1 本体（P0 级实现缺口）；C3 须在实现前定（P1）；C4 可实现期定（P2）；C5 实现期定（P2） |
| 新 P0（设计缺陷，本审查新增） | **1 项**：续租公式下限 5s 与短剩余时间的交互（见 A 节 Q1/A-2），定级 P0 的依据见该节 |

## 2. 六问回答（任务书 §六）

1. **两个原始 P0 是否关闭？** P0-2（`MustReleaseExecution`）**设计关闭**（新公式正确、差异 3 处经复算、占用/释放/恢复三语义已分离）。P0-1（租约与审批等待）**设计基本关闭，但公式下限引入新隐患**：`timeout ≤ lease` 不变式 + 续租循环 + 三谓词互斥在协议层成立；然而 `clamp(..., 5s, 60s)` 的 5s 下限在 `remaining < 15s` 时会系统性地把重试点推过到期线（A-2），且 `timeout ≤ lease` 本身不足以保证安全（见 A 节 Q2：安全还依赖 sweep 按时运行、Worker 时钟、超时传播三项 R1 未提的前提）。在修正公式下限、并把 GAP-1 接线作为实现第一步之前，P0-1 不能判"完全关闭"。
2. **是否新增 P0？** 是，1 项设计级：续租公式下限误判（A-2）。另有 2 项既有实现缺口被 R1 正确识别为 P0-R1-1/P0-R1-2（GAP-1/GAP-3），本审查同意其定级，并补 GAP-2 为 P1（非 P0，理由见 E 节）。
3. **GAP-1/2/3 是否得到正确处理？** 处理方向正确，均未落地。GAP-1：处置建议（后台 sweep + 启动即扫 + 周期 30s）正确，但 R1 未给出并发/重试/停止语义的完整规格（本报告 C 节补齐）；GAP-2：推荐方案 (b) 可接受，但 R1 低估了代价（Worker 僵尸进程窗口）与通知丢失后的最终一致性路径；GAP-3：R1 明确标注"不在本设计内解决"，诚实；但因此当前系统上 P0-1 的所有时序均为目标行为，**NOT EXECUTED**。
4. **是否可以进入实现阶段？** **分阶段有条件允许**：(a) `MustReleaseExecution` 公式修正 + 15 条纯函数测试可立即进入实现计划评审；(b) 续租公式修正（下限）+ `timeout≤lease` 校验 + §2.9 三处补写 + GAP-1 sweep 接线，四项须在同一实现批次内完成，顺序为 GAP-1 → 公式 → 校验 → 补写；(c) 审批桥接三端点（O-1/O-3）须在 GAP-3 执行循环落地后才有意义，不得先行上线。进入 (b) 前须先关闭 C1/C3 决策（H 节）。
5. **还需要哪些前置决策？** C1（`timeout≤lease` 与默认 300，含产品窗口上限 1800s 的接受）、C3（`unknown` 补写的统计口径变更接受）；C2 不是决策而是实现承诺（sweep 接线规格）；C4/C5 可延至实现评审。

## 3. A. P0-1 租约与审批等待（逐项）

**九项核对结论**【SOURCE VERIFIED + DESIGN VERIFIED】：(1) `timeout ≤ lease` 不足以单独保证安全（见 Q2）；(2) waiting_approval 可持续续租——现 `WorkerRenewLease`（`internal/execution/worker_execution.go:114-136`）只校验 active+token+租约+`cancel_requested`，不检查任务状态，故 waiting_approval 期间续租在接口层已通，缺的只是调用方协程（GAP-3）；(3) 三谓词互斥成立（§2.6 三条 SQL 与源码逐字一致，见核对表）；(4) 隔离由 `_txlock=immediate` + `busy_timeout(5000)` 支撑，但 `WriteTx` 调用 `db.BeginTx(ctx, nil)`（`internal/database/tx.go:54-55`），隔离级别靠 DSN `_txlock` 而非 `TxOptions.Isolation`——结论成立，但依赖 DSN 不被改坏，`VerifyPragmasOnConnection` 只查四个 PRAGMA 不查 `_txlock`，建议实现期补一条启动期校验（P2）；(5) 租约已过期时 `verifyWorkerExecution` 第 47-49 行先于任何写操作按 `LeaseExpiresAt.After(now)` 拒绝，返回 `ErrLeaseExpired`，正确且不泄漏状态细节；(6) 续租超时/失败/重试：设计 §2.5 给出退避状态机，但 `remaining ≤ 5s → LOST` 的阈值与公式下限冲突（见 A-2）；(7) Hub 重启：租约在 DB（`lease_expires_at` 绝对时间），重启后仍有效，`renewLeaseWith`（`internal/execution/service.go:414-437`）每次以 `now+LeaseSeconds` 计算新到期，无内存状态依赖，成立；Worker 重启：token 不落盘（execstate 不存 ClaimToken，上轮已核），旧轮次只能被回收，成立（依赖 GAP-1）；(8) 已回收被续租：三重拦截——`status='active'`（store.go:364）、`claim_token_hash`（365）、`lease_expires_at > now`（366），加前置 `verifyWorkerExecution` 的 active/过期检查（worker_execution.go:44-49），不可能复活【SOURCE VERIFIED】；(9) 特别检查公式：下限 5s 在短剩余时行为有害（A-2）。事务隔离对原子性的支撑：SQLite 写事务全局串行 + IMMEDIATE 锁，谓词在同一语句内求值，不存在读-改竞态；但注意 `DecideApproval` 先 `VerifyExecutionScopeTx` 再读记录判 pending（724-736 行）最后才执行条件 UPDATE（765 行）——前两步的结果不作决策依据也可，真正的原子闸是第 765 行的 UPDATE 谓词，前置读只是错误信息优化；`ExpiresAt` 到期分支（738-763 行）在 UPDATE 前把 pending 置 expired 并写审计同事务提交，与决策互斥成立。

| 设计断言（R1 §2.6） | 源码位置 | 核对 |
|---|---|---|
| 决策 SQL（A） | `execution_approvals.go:272-286` | 逐字一致；另有前置 `FindInExecution` 判 pending（730-736）与到期分支（738-763），谓词包含 `projects.status`？注意 EXISTS 只连 projects 不查 `projects.status='active'`——Decide 路径允许在已停用项目下决策？`CreateApproval` 查 `projectStatus`（580-583），Decide 不查。记 P2（行为不一致，非本设计引入） |
| 回收 SQL（B） | `reclaim.go:70-75`（结束）+ `cancelPendingApprovalsTx:388-395` | 一致；回收第二段 UPDATE 先写审计逐行（420-432），与 §2.9 的 unknown 补写须同事务追加 |
| 续租 SQL（C） | `store.go:360-368` | 一致；`RowsAffected==0 → ErrLeaseExpired`（376-378） |
| `_txlock=immediate` 串行化 | `database.go:63` + `tx.go:54-55` | 成立（DSN 层）；`busy_timeout(5000)`（56 行）覆盖写冲突等待 |
| 续租不查任务状态故 waiting 期可续 | `worker_execution.go:114-136` | 成立；仅查 `cancel_requested`（131-133） |
| 默认超时 600/上限 3600 | `execution_approvals.go:41-42`（`defaultApprovalTimeoutSeconds=600`、`max=3600`）；校验在 CreateApproval 544-547 行 | 与 R1 §2.4 对比：现默认 600 > 默认租约 300，R1 不变式须改默认值与校验上限（两项代码改动，R1 §2.4 已含但未点明改动点，记 P2） |
| 9 任务决策与回收互斥 | Decide 的 EXISTS（status='active'）vs 回收先置 ended（reclaim.go:71） | 成立；同毫秒由写锁串行，穷尽两种交错【DESIGN VERIFIED】 |

### Q1 续租公式 `clamp(min(worker_config, remaining/3), 5s, 60s)` 在 remaining < 15s 时的行为【DESIGN VERIFIED，新 P0】

`remaining = lease_expires_at - now`（Worker 本地时钟）。公式下限 5s 意味着：当 `remaining ∈ (0, 15s)` 时，`remaining/3 < 5s`，`min` 取 `remaining/3` 后被 clamp 到 5s，**重试间隔大于 remaining/3**；当 `remaining < 5s` 时，下一次续租被安排在租约到期**之后**——Worker 必然收到 409 `lease_expired` 而非在到期前续上。设计 §2.2 的本意是「下限防忙轮询」，但在下限区间的行为与「保证续租成功」目标直接冲突：

| remaining | remaining/3 | clamp 后间隔 | 后果 |
|---|---|---|---|
| 100s | 33.3s | 33.3s（config 上限内） | 正常，余量 ≥2/3 |
| 15s | 5s | 5s | 边界：一次请求滞后（网络/Hub 忙 5s+）即到期 |
| 10s | 3.3s | **5s** | 实际间隔被拉长 50%；两次失败后 remaining≈0，第三次必 409 |
| 6s | 2s | **5s** | 1s 后就到期，下一次续租必失败（设计却称 `remaining ≤ 5s → LOST`，6s 时尚未 LOST 但已无机会） |
| 3s | 1s | **5s** | 设计 LOST 阈值已触发（≤5s），但若 Worker 在 4s 时刚成功过一次续租（remaining 被推满），不会到此区；此区只在连续失败时进入——进入即注定 LOST，与「给最后一次机会」的退避预期矛盾 |

**关键**：该区间只在续租已连续失败（5xx/超时）时可达。正常路径 remaining 恒 ≥ lease*2/3（≥40s，租约下限 60s 时），公式无害。一旦进入连续失败，5s 下限恰好杀掉本可成功的第 2–3 次重试。修复建议（二选一，须在实现前定）：(a) 下限改为 `min(5s, remaining/4)`（自适应下限）；(b) 取消下限、改为 `interval = min(config, remaining/3)` 且 `remaining ≤ 2s → LOST（在到期前放弃并杀进程）`。R1 §2.2 表述「`remaining ≤ 5s` 时判定为 LOST」与公式下限 5s 同为 5，组合后 LOST 判定点落在公式已无法挽救的区域内——**协议自相矛盾，定级 P0（设计缺陷，非实现缺口）**，因为实现者按字面编码必然在临界区误判 LOST。

### Q2 `timeout ≤ lease` 是否足以保证安全【DESIGN VERIFIED，否】

不变式只保证「审批窗口不越过单次租约」。安全还依赖三项 R1 未列的前提：(i) **sweep 按时回收**——若 GAP-1 未修，租约过期后 execution 永远 active，审批窗口「不越过租约」毫无意义（窗口本身不会被强制执行，任务永久卡 waiting_approval，见时序 A-5）；(ii) **Worker 时钟与 Hub 时钟偏差**——`remaining` 由 Worker 本地时钟算，`lease_expires_at > now` 由 Hub 时钟判；偏差 > remaining/3 时公式提前/滞后，A-3 给出时序；(iii) **超时传播**——审批到期（`expires_at ≤ now`）在代码中没有后台任务主动执行：只有 `DecideApproval` 在用户点时顺带 `ExpireIfDue`（738-763 行），`WaitApproval` 只读状态不写。Worker 侧 wait 看到 `expired` 靠的是 Hub 某次决策尝试触发 UPDATE——若无人点，`pending` 行在 `expires_at` 之后仍显示 pending，直到回收/取消才变 cancelled。R1 §2.7 表「审批已 expired 但 Worker 还在等 → wait 返回 expired」在当前代码下不成立（wait 轮询 DB，DB 里仍是 pending）。**不变式必要但不充分，R1 §2.4 的「为什么 R1 能关掉原 P0」论证过强。**

**至少 10 个时序反例**（标 ★ 为本审查新增，R1 §2.8 12 条之外）【DESIGN VERIFIED】：

- **A-1（正常，R1-2 同构验证）**：start(剩余 300) → ask → T+60s `remaining=240`，间隔 `min(60,80)=60s` renew 成功 → 用户 T+200s 批准，Decide EXISTS 命中 active → approved → Worker reply 204。审批未被 cancelled ✓（依赖 GAP-1 不触发即可，因租约始终被推后）。
- **A-2（新 P0 本体，★公式下限）**：Worker 断网 285s 后恢复，`remaining=15s`；公式间隔 5s；Hub 侧一次 GC 停顿 6s → renew 到达时 Hub `now` 已过到期线 → 409 `lease_expired`。而公式若为 `remaining/3=5s` 同理……需对比：`remaining=10s` 时设计间隔 5s vs 无下限 3.3s：断网恢复瞬间连发两次（间隔 3.3s）可在到期内续上，设计间隔 5s 只发出一次且踩线失败。失败概率差异即 P0 证据。
- **A-3（★时钟偏差）**：Worker 时钟慢 20s。Hub 判 `remaining_hub=20s` 时 Worker 自报 `remaining_w=40s`，间隔按 13.3s 安排；Hub 在 20s 时到期可回收，Worker 还剩 6.7s「自认为的续租窗口」→ renew 必 409。反向（Worker 快 20s）：提前 20s 续租，无害（多一次请求）。设计无时钟同步前提声明（NTP/Hub 返回 server_time 校准：心跳响应有 `server_time` 字段 `workers.go:102`，但设计未要求 Worker 用它校准 `remaining`）。
- **A-4（回收与续租真竞态）**：T0 Hub sweep 读到过期行；T+10ms Worker renew 写事务先提交（谓词 `lease_expires_at > now` 在 sweep 的 `<= now` 之前被满足——续租的 `now` 更早）；sweep 的条件 UPDATE（reclaim.go:74）`RowsAffected=0` → 幂等返回 `Reclaimed=false`（83-86 行）。**已回收又被续租不可能** ✓（正面证据，到期线谓词双向）。
- **A-5（★GAP-1 现实：无 sweep 时的时钟回拨攻击面）**：租约到期后无人回收，execution 永远 active；Worker 进程被挂起 1 小时（虚拟机快照恢复）后醒来——其本地 `now` 未跳 1 小时（挂起不计墙钟跳变场景下），Hub `now` 已过到期 +1h → renew 409 ✓（Hub 时钟权威，安全）；但若快照恢复使 Hub 时钟回拨（容器环境），`lease_expires_at > now` 可能重新成立 → **已过期轮次被续租复活**。利用条件苛刻（双时钟回拨），定 P2，建议 renew 谓词加 `heartbeat_at` 单调检查。
- **A-6（续租成功但任务已取消）**：用户点取消（`LockTaskForCancel` 置 `cancel_requested=1`，reclaim.go:269）与 Worker renew 并发：renew 事务内先 `verifyWorkerExecution`（不查取消）再查 `cancel_requested`（worker_execution.go:126-133）——两步在同一 WriteTx 内，取消写事务与续租写事务串行：若取消先提交，续租读到 1 → 409 `cancel_requested` ✓；若续租先提交，取消后提交置标记，下一次 renew 必 409。**不存在「续租成功且取消已生效」** ✓。但注意 ERROR 映射细节：续租在取消后返回 `ErrCancelRequested`，Worker 设计须停一切动作——R1 §2.5 CANCELLING 分支已含 ✓。
- **A-7（审批过期无人触发，★Q2-iii 的时序）**：T0 创建审批（timeout 300）；T+301s 无人点、无 Worker wait 轮询写；`task_approvals` 仍 pending（`ExpireIfDue` 只在 Decide 时调用）；UI 显示「待审批」而非「已过期」；Worker 若在等，`WaitApproval` 每 2s 兜底重读 DB（approvalWaitFallback）永远读到 pending → **Worker 永久等待直到租约被 sweep 回收**。R1 §2.7「wait 返回 expired」在 sweep 未接线+GAP-3 现实下不发生。影响：超时语义半失效——窗口到了没人执行。定 P1（与 GAP-1 同批修：sweep 里顺带过期到期审批，或 wait 侧读到 `expires_at ≤ now` 自行判过期）。
- **A-8（决策成功但 Worker 已失租约，R1-6 验证+补强）**：T0 剩余 1s，用户批准先提交 → approved；T+0.5s sweep 结束 execution 并 `cancelPending`（pending 已 0 行）；审批 approved + `reply_confirmed_at=NULL` 永久停留（现代码无补写）→ UI「已批准待送达」。**R1 §2.9 的 unknown 补写正治此态；现实现缺失（P1，见 F 节）**。
- **A-9（★双 pending）**：Worker 断线期间 OC 侧多个工具调用各自进 `waiting_approval`——状态机只有单值 `waiting_approval`（task.status 单列），第二个 ask 的 `running→waiting_approval` 流转在 `CanTransition` 下非法（waiting→waiting 不在表内，state.go:79-87）。设计未定义「已在 waiting 时的第二个 ask」行为：是排队、拒绝还是合并？GAP-3 落地时须定，定 P1（见 F 节任务 9）。
- **A-10（★取消与批准同毫秒）**：A 批准（Decide 写事务）vs B 取消（LockTaskForCancel 写事务）串行二选一先提交。若 B 先：pending→cancelled（277-281 行），A 的 Decide 前置读 pending 失败或 UPDATE 0 行 → 409 ✓；若 A 先：approved，随后 B 的 `cancelPending` 0 行，任务置 cancel_requested=1，Worker 收 renew 409 后停——但 OC 侧可能已按 approved 执行了危险操作。**这是真实的「批准已生效、取消随后」窗口**，设计 §2.8 时序 9 已承认（「决策先 → approved，随后 endExecution 取消不了它」）但未给出处置：Worker 在 CANCELLING 分支必须丢弃刚收到的 approved 回复不执行？R1 §2.5 只说停续租。定 P1（实现期须在 worker 侧定序：reply 前再查一次 renew 状态）。
- **A-11（★Hub 重启期间审批被批）**：pending 时 Hub 重启 10s；用户点批准得连接拒绝；Worker renew 退避重试（1→2→4→10s）；Hub 起来，租约尚有剩余（租约是 DB 绝对时间），renew 成功；用户重点批准成功。**成立** ✓（无内存状态丢失；`approvalWaiters` 内存订阅表随 Hub 重启清零，WaitApproval 靠 2s 兜底重读，恢复）。
- **A-12（Worker 重启后新旧双执行）**：旧 Worker 断网未死（租约未过期），新 Worker 身份启动 claim 到**新任务**（不同 task）——无冲突。危险支：同一任务被回收回 pending 后被另一 Worker claim（attempt 2），旧 Worker 网络恢复续租旧轮次：`verifyWorkerExecution` 查 `record.AgentID != agentID`（37-39 行）→ 404；同 agent 换进程（同 Worker ID 重启，token 丢失）：无 token 无法续租 ✓。**双执行不可能**（除非旧进程还持有 token 且 Hub 时钟回拨= A-5）。

**A 项小结**：P0-1 设计骨架成立（续租在 waiting 可用、三谓词互斥、回收不可被续租复活），但公式下限（A-2）为新 P0、时钟偏差与超时传播（A-3/A-7）为 P1 级前提缺失。修复公式并把三项前提写入实现规格后，P0-1 才算设计关闭。

## 4. B. P0-2 `MustReleaseExecution`【SOURCE VERIFIED，结论：设计关闭】

- 现实现 `return from.OccupiesExecution()`（`internal/task/state.go:141-143`）确按 R1 所述返回「from 是否占用」，与函数名语义不符【SOURCE VERIFIED】。
- 占用集三状态 `claimed/running/waiting_approval`（56-58 行）为 `ux_task_executions_one_active` 的依据（注释 55 行），语义=「必须存在 active execution」。
- 新公式 `from.Occupies && !to.Occupies` 与 14 条表内转换 + 取消特例（102-103 行）逐项复算：差异恰 3 处（表 #2/#7/#9），与 R1 §3.3 一致【DESIGN VERIFIED】。
- **调用点全查**【SOURCE VERIFIED】：生产调用 **0 处**（grep `MustReleaseExecution(` 仅定义行与 `state_test.go` 测试引用）。因此 P0-2 当前无运行时影响，定级为「设计陷阱」而非现行 bug——R1 §3.4 的判断准确。`endExecutionWithVerifier`（service.go:587-657）走 `ValidateTransition`（624 行）+ `store.End`（629 行）无条件结束，与守卫无关，**引用守卫改结束路径是错误方向**，R1 建议「不引入该判断」正确。
- 语义三分离验证：占用（`OccupiesExecution` 回答存在性）/ 释放（新公式回答离开集合）/ 恢复运行（`waiting→running` 集合内流转、token 不变、租约不断）三者独立且完备；`approval_granted` 转换（82 行）存在但**当前无任何生产代码执行该流转**（grep `approval_granted` 仅状态表一处）——恢复路径须在 GAP-3 实现时新建，并须在同一事务内完成 reply-confirm 与状态流转（见 F 节），否则恢复语义只是纸面。记 P1（实现期定序）。

## 5. C. GAP-1 Hub Sweep【SOURCE VERIFIED，结论：属实，P0 级实现缺口，处置规格不完整】

- `ReclaimAllExpired` 全仓零调用（仅定义，`reclaim.go:194`）；`ForceCancelExpired` 同样仅测试调用（`execution_approvals_test.go:701`、`service_test.go:1008` 等），生产零调用——**强制取消路径同样无人触发**，R1 未点明（补：P0-R1-1 应含 ForceCancelExpired 接线，否则 `cancel_grace_seconds` 超时同样半失效）。
- 定时机制：Hub `main.go` 仅 `ListenAndServe` goroutine（168-173 行）与信号等待，**无 ticker、无 sweep**；`LeaseSweepIntervalSecs` 配置项（config.go:34 定义、52 默认 30）**零读取点**（grep 仅 2 处定义）。「存在定时调度」= 否；「配置实际生效」= 否【SOURCE VERIFIED】。
- 重复回收安全：`ReclaimExpiredExecution` 先判 `status != active` 幂等返回（63-66 行），再条件 UPDATE（74 行）`RowsAffected=0` 幂等（83-86 行）；`ReclaimAllExpired` 逐条独立事务（194-215 行），单条失败不阻塞。双 sweep 并发（若将来双实例）：同一 execution 两事务串行，第二者 0 行退出 ✓。**重复回收不可能造成双写**【DESIGN VERIFIED】。
- Sweep 与续租并发安全：谓词互斥（见 A-4）✓。Sweep 与决策并发：Decide EXISTS（status='active'）vs 回收先 ended，串行穷尽 ✓。**但 sweep 的前提是 Worker 已停续**——若 Worker 活着但网络慢，续租请求在途、sweep 先到：renew 谓词 `lease_expires_at > now` 若 renew 的 `now` 取事务内时间可能使 renew 成功而 sweep 的 `now` 已过期——两事务串行、谁先谁得，A-4 已证。安全。
- Hub 重启恢复：sweep 为无状态周期任务，重启后下个周期恢复；R1 建议「启动后立即扫一次」正确且必要（否则重启后最长等一个周期 30s+租约剩余）。**实现须补规格**（R1 未写，本审查补定）：启动 goroutine 名 `leaseSweep`，`time.NewTicker(LeaseSweepIntervalSecs)`，首扫在 ticker 第一次 tick 前立即执行一次，错误只记日志不退出（已有 `ReclaimAllExpired` 单条容错），ctx 取消于关停信号，`limit` 取固定批大小（如 100）防长事务。停止：随 Hub shutdown 取消 ctx、等在途批次结束（上限等 5s）。并发约束：进程内单 goroutine（`sync.Mutex` 防重入或 ticker 自然串行——ticker 慢消费会丢 tick，天然不重叠）。**这些规格须写入实现评审，否则 C2 无法关闭。**
- 结论：GAP-1 是当前系统最严重的残留（所有超时/回收语义的触发者缺失），定 **P0（实现缺口）**；R1 的处置方向正确，但「接线方式与周期」尚停留在建议级，C2 须以本节规格前置到实现计划评审。

## 6. D. GAP-2 Worker 回收通知【SOURCE VERIFIED，结论：属实，定 P1（R1 列 P1 正确）】

- 心跳响应 `workerHeartbeatResponse` 仅三字段（`workers.go:100-104`），无 `abandon_task_ids`；全仓生产代码无该字段（仅两处注释 + `OutcomeAbandoned` 常量）。Worker 发现被回收的现行唯一路径：下一次 renew/complete/fail/release 时 409（`verifyWorkerExecution` 的 active 检查）。心跳周期默认 10s（`workers/windows/config.go` HeartbeatIntervalSeconds 默认与 Hub 校验 5-60 同源）。
- Worker 继续执行旧任务的窗口：回收后到下一次 renew 失败之间，旧进程仍存活执行——最长一个续租周期（≤60s 设计值，现 Worker 无循环故为 ∞，GAP-3）。窗口内旧进程可能已对 OC 发出批准后的危险操作（A-10 支）。方案 (b)（只靠 renew 409）把窗口压到 ≤1 周期；方案 (a)（心跳 abandon）压到 ≤1 心跳周期（5-10s）但新增协议面。**R1 推荐 (b) 可接受，前提是续租周期 ≤60s 且 LOST 后立即杀进程树**（§2.5 第 3 步）——两前提均属 GAP-3 实现规格，现为 NOT EXECUTED。
- 通知丢失恢复：renew 409 无状态（谓词每次现算），心跳 abandon 若实现则为「至少一次」轮询语义（Hub 端需在 Worker 确认后才清名单，否则单次丢失即永久僵尸）——R1 选 (b) 避开此坑，正确。若将来选 (a)，必须定义确认回执。
- 额外发现：`reclaim.go:39-40` 注释「杀进程的责任在 Worker 侧（下次心跳收到 abandon_task_ids 时自杀）」——现行注释已向实现者承诺不存在的机制，属误导性注释，实现期须同步删除（P2）。

## 7. E. GAP-3 Worker 执行循环【SOURCE VERIFIED，结论：属实；设计能力 ≠ 已实现能力】

| 能力 | 设计（R1/T12） | 现实（源码） |
|---|---|---|
| CLI 执行循环 | claim→start→run→renew→complete/fail | `main.go` 仅 6 命令（help/version/check-config/check-hub/pair/heartbeat/status），注释明言「不自动领取任务，也不启动 OpenCode」（3-4 行） |
| `Client.Renew` 调用 | 续租协程 | 生产调用 0；仅测试 3 处（`client.go:238` 定义，`hub_integration_test.go:181` 等测试调用） |
| `NewRunner` | OpenCode serve 桥接 | 生产调用 0；仅测试（`runner.go:95` 定义） |
| 持续续租 | waiting 期不空闲 | 无循环 → 无续租；现系统不会产生 waiting_approval（无人执行 `needs_approval` 流转） |
| 重启处理未完成 | §5.4 流程 | execstate 快照存在但无消费逻辑；token 不落盘属实 |
| 双 Worker 双执行 | 不可能（token 唯一+agent 校验） | 机制成立（A-12），但无循环时无实际执行者，属纸面保证 |

**明确区分**：当前可运行能力 = 配对/心跳/查状态；审批桥接（ask/wait/reply/recover）全部为设计，**NOT EXECUTED**。R1 将此列为 GAP-3「不在本设计内解决」诚实，但意味着 P0-1 的 12 条时序在当前代码上**一条都不能真跑**（L2/L6 的 Worker 侧步骤）。实现顺序必须是 GAP-3 骨架（claim 循环+续租协程）→ Hub 三端点 → OC 桥接，不可倒序。

## 8. F. 已批准但未确认的审批（`approved → unknown`）

**结论：设计正确，现实现缺失，定 P1（R1 P1-R1-1 同意）；三处落点须同事务，R1 §2.9 的 SQL 与落点描述有一处偏差须修正。**

现实现核对【SOURCE VERIFIED】：`cancelPendingApprovalsTx`（execution_approvals.go:385-434）执行 `UPDATE ... WHERE status='pending'` 后逐行写 `approval.cancelled` 审计——approved/rejected 行在 execution 结束时不被触碰。`task_approvals.reply_status` 列存在（`00001_init.sql:357-358`，CHECK 含 `'unknown'`），但生产代码从不写入 `'unknown'`（grep 命中 0 个写入点——需实现期复查 `reply_status` 全部写入）。后果链：批准 → Worker 死 → 回收/cancel → 行停在 `approved` + `reply_status=''`（非 unknown，UI 显示「待送达」）。

逐问核对【DESIGN VERIFIED】：
1. **同事务？** R1 要求三处结束路径（Reclaim / endExecution / ForceCancel）紧接 `cancelPendingApprovalsTx` 后同事务追加补写 UPDATE+逐行审计。核对三处现行事务：Reclaim（reclaim.go:46-173 单 WriteTx）✓ 可加；endExecution（service.go:594-646 单 WriteTx，含 `cancelPending` 于 635 行）✓ 可加；ForceCancelExpired（reclaim.go:300-380+ 单 WriteTx，含 cancelPending 于 350 行）✓ 可加。三处均可在同事务内追加，**R1 的事务归属成立**。
2. **是否覆盖已 confirmed？** 补写谓词含 `reply_confirmed_at IS NULL`（R1 §2.9 SQL）→ 已确认行不受影响 ✓。但须注意 §2.9 SQL 未带 `reply_status=''` 条件：若某行已是 `unknown`（二次结束路径重复执行），重复置 unknown 幂等（值相同），审计却会重复写（见下）。建议谓词加 `AND reply_status = ''`。
3. **是否覆盖拒绝？** 谓词 `status='approved'` → rejected 行不受影响 ✓。
4. **审计重复？** 若补写无条件逐行写审计，重复执行结束路径（如 endExecution 与 Reclaim 先后触碰同一轮次——实际被 active 谓词互斥，第二者根本进不来）——三路径互斥（终态行只被写一次）故审计至多写一次。**但 ForceCancelExpired 的 UPDATE execution 不检查 RowsAffected**（reclaim.go:342-347 只 Exec 不查 affected）——若 execution 已 ended，ForceCancel 仍继续走 cancelPending + （新增）unknown 补写 → **重复审计风险真实存在**（窗口：endExecution 先提交 → ForceCancel 后提交，execution 行已 ended）。须给 ForceCancel 的结束 UPDATE 加 RowsAffected 检查、且 unknown 补写带 `reply_status=''` 谓词后审计只对实际更新行写。定 P1 并入 C3 实现规格。
5. **幂等性**：带 `reply_confirmed_at IS NULL AND reply_status=''` 的补写天然幂等；现 §2.9 SQL 只带前者、半幂等。修正后成立。
6. **审批与审计不一致**：补写与结束 execution 同事务，提交后一致 ✓。反面：§6 reply-confirm 迟到写入（History）与 unknown 补写并发——两者同为 WriteTx 串行，后写者覆盖？History 写入置 `reply_confirmed_at` + `reply_status='once'`；若 unknown 先写、History 后写：History 谓词须允许覆盖 unknown（设计 §6.3 未写此点）；若 History 先写、unknown 后写：unknown 谓词 `reply_confirmed_at IS NULL` 不命中。**迟到确认覆盖 unknown 的优先级未定义**——定 P1（实现期须在 History UPDATE 谓词中明确 `AND (reply_status='' OR reply_status='unknown')` 且审计记 `unknown→once` 纠正链）。
7. **改变历史统计口径**：是。现「approved 未确认」行在统计中计入 approved；补 unknown 后分类变化（C3）。R1 已要求产品接受，本审查同意列为前置决策；补充：回填策略须定——存量停留行是否一次性批量置 unknown（建议：迁移脚本外由一次性任务按 `execution 已 ended` 条件回填并写审计，否则历史报表永久含假「待送达」）。
8. **§2.9 落点偏差（★）**：R1 写「适用于 `ForceCancelExpired`」——核对源码 ForceCancelExpired 确实调用 `cancelPendingApprovalsTx`（350-353 行），补写可同位追加 ✓；但 R1 未指出 ForceCancel 的 RowsAffected 缺失（上文第 4 点），按 R1 字面实现会引入重复审计。另 R1 §2.9 代码块注释「与结束 execution 同事务」对 endExecution 路径：`endExecutionWithVerifier` 是**全部结束路径的汇聚点**（complete/fail/release/cancel 四 outcome 共用 635 行），一处落点覆盖全部——R1 表述「三处」准确，但实现只需改汇聚点 + Reclaim + ForceCancel 三处函数体，勿在四个调用方重复加。

**额外问题（任务书 §四第 7/9 项）**：审计重复除第 4 点外，`DecideApproval` 的到期分支（747-755 行）与正常决策分支（784-793 行）审计同事务单写 ✓；`cancelPendingApprovalsTx` 逐行审计依赖 `RETURNING` 结果集——pending 为 0 时不写审计（正确）。**多 pending**（A-9）：`task_approvals` 表无「同 execution 至多一个 pending」约束（`ix_task_approvals_pending` 是普通索引非部分唯一，00001:368 行），双 pending 可在 DB 层共存；回收时两者同被 cancelled 并逐行审计——审计正确，但业务语义（单任务双审批并行）未定义。定 P1（见 A-9）。

## 9. G. API 与 Schema

**三个新增 Worker API**【SOURCE VERIFIED 路由现状 + DESIGN VERIFIED 设计】：现有 11 条 Worker 路由（`server.go:104-123`）与 R1 §4.2 表一致，路径 `/worker/executions/{id}/…` 约定已落地，`X-Execution-Claim-Token` 经 `requireExecutionClaimToken`（`worker_execution.go:159-169`）读取、缺失 400。新增三端点（approvals POST / wait GET / reply-confirm POST）路径选择与约定一致，**O-1 采纳正确**。注意 `VerifyWorkerExecutionScopeTx`（worker_execution.go:62-93）现要求 active+租约+未取消——R1 对 reply-confirm 另设 `VerifyWorkerExecutionHistoryTx`（仅 agent+token+existence）的分工正确；但须指出：History 入口**不得**放宽到「token 不匹配也放行」——R1 §6.3「归属不明 → 404」已含，成立。wait 端点「只读，允许短租约临界」与 ScopeTx 的租约检查冲突：wait 是 GET 只读却要一次 `delivered_at` 写（§4.3 表注）——GET 写库是语义瑕疵（缓存/重试安全），建议 wait 用 POST long-poll 或把 delivered_at 写入改独立确认动作；并且 wait 的租约临界放宽须写明：临界时返回当前状态快照（200）而非 409，否则 LOST 前的最后一次 wait 读不到终态。定 P1（wait 设计细节）。

**迟到 reply-confirm 授权边界**（R1 §6）：窗口 `finished_at + confirm_window`（建议 3600s）——`finished_at` 对回 pending 的轮次为 NULL（reclaim 回 pending 不写 finished_at，140-142 行 `finishedAt=nil` + `COALESCE`）：**以 finished_at 计窗口在「任务回 pending」场景下无锚点**。须改用 `execution.ended_at`（总有值）或 `task.updated_at`。这是 R1 §6.3 的具体缺陷，定 P1。另 §6.3「pending → 409」与「矛盾数据 tool_outcome=completed 且 reply_status=reject → 409+审计」成立；「不恢复 execution」成立（只 UPDATE approvals）【DESIGN VERIFIED】。

**`VerifyWorkerExecutionHistoryTx`**：现不存在（需新增），设计签名与分工正确。实现要点：新函数必须在同一 WriteTx 内读取 execution 后**不查 active/lease/cancel**，但仍查 agent+token 哈希（常量时间比对现成 `security.VerifyToken`，worker_execution.go:41）。不得为省事复用 ScopeTx（会误拒 ended 轮次）。

**`external_tool_call_id` 部分唯一索引**【SOURCE VERIFIED 迁移现状】：现迁移共 4 个（00001~00004 含 `00004_worker_report_idempotency.sql`），`task_approvals` 现有唯一索引 `ux_task_approvals_external (execution_id, external_request_id) WHERE != ''`（00001:365-367）。R1 §7 设计（`TEXT NOT NULL DEFAULT ''` + `UNIQUE INDEX ... WHERE != ''` + CHECK ≤200 + 格式正则）与现有哨兵约定同构，成立。逐项：

| 核对项 | 结论 |
|---|---|
| NULL/空串 | `NOT NULL DEFAULT ''` + 部分索引排除 `''`，老行 O(1) 元数据变更 ✓；新桥接写入须校验非空正则（R1 §7.1）✓ |
| 唯一性范围 | `(execution_id, external_tool_call_id)`——同 execution 内唯一；跨 execution 允许相同 ✓（不同 serve 进程 ID 空间独立） |
| 与现有索引并存 | 双兜底（perID + toolCallID），互不替代 ✓；但双唯一索引下同一请求可被两个键各命中一行——`CreateApproval` 幂等回查只查 external_request_id（593 行起），实现期须双路回查并处理「perID 命中 A、toolCallID 命中 B」的冲突 409（R1 未写此分支，P2） |
| 长度 200 | 样本 `call-<uuid>-<n>-<n>` ≈ 43 字符；200 余量足够但**无来源证据**（只有 1 样本，R1 §9-7 自认）——C5 定长度上限须以 OC 源码或多部样本为据，200 为经验值可接受（P2） |
| 迁移回滚 | 「只删索引保留列」策略正确（SQLite DROP COLUMN 丢证据）；回滚验证清单 R1 已给 ✓。注意迁移编号：现最新 00004，R1 建议 00005 正确（勿用 00003 旧名空间） |
| resources 字段 | 现表无 resources 列（description 承载 00001:339）；是否同批加列属产品决策（C5），不影响安全判定；R1 §7.6 定性准确——**但须指出**：把结构化 resources 塞进自由文本 description 会使审批 UI 无法结构化渲染且审计不可检索，属体验债非安全债，定 P2 |

**Schema 结论**：`external_tool_call_id` 具备独立迁移评审条件（同意 R1 §7.6），但本审查无权批准迁移本身；迁移须与桥接功能开关同批、且在 GAP-1/公式修正之后。

## 10. H. 五项待确认条件 C1–C5（逐项）

| # | 技术上是否成立 | 替代方案 | 对当前系统影响 | 必须实现前定？ | 定级 |
|---|---|---|---|---|---|
| **C1** `timeout ≤ lease` + 默认 300 | 成立（不变式本身），但**不充分**（Q2 三前提）。默认 600→300 与校验上限 3600→lease 两项代码改动须点明 | (a) 接受不变式 + sweep 补过期执行（A-7）+ server_time 校准（A-3）；(b) 异步审批（先 fail 重跑）——R1 §2.4 已提，产品代价大 | 改默认超时影响现有审批窗口（600→300 变短一半）；窗口上限 1800s 成为产品硬顶（隔夜审批不支持，须产品书面接受） | **是**（含「1800s 硬顶」产品确认） | **P1**（决策项；实现成分含入 P0 修复批） |
| **C2** sweep 接线 | 完全成立；本报告 C 节已补全规格（单 goroutine/Ticker/启动首扫/错误容错/停机） | 无替代（手动回收命令不构成自动语义） | 无现行行为变化（现行=什么都不发生）；接线是恢复全部超时语义的前提 | **是**（规格须进实现计划评审） | **P0（实现缺口）** |
| **C3** `unknown` 补写 + 统计口径 | 成立；落点三处已核（F 节），须修正谓词（加 `reply_status=''`）与 ForceCancel RowsAffected、History 覆盖优先级、存量回填 | (a) 只补写未来行不回填存量（报表长期含假数据）；(b) 回填 + 一次性审计 | 现「approved 待送达」统计失真，补写纠正口径；回填改变历史报表数值，须财务/产品确认口径变更 | **是** | **P1** |
| **C4** reply-confirm 窗口 3600s | 成立但锚点错误：不能用 `task.finished_at`（回 pending 时 NULL），须用 `execution.ended_at` | 窗口实现期定 3600/上限 86400 皆可 | 过大窗口 → 迟到确认可长期改写历史证据（审计链单向追加，但 UI 终态可能被翻转显示）；过小 → 真实迟到确认丢失留证 | 否（实现期定，但锚点须在规格中改为 ended_at） | **P2**（锚点缺陷本身 P1，已计入 G 节） |
| **C5** tool_call_id 长度 200 / resources 加列 | 长度 200 为经验值（1 样本），技术上可接受；resources 加列与否不影响安全 | 长度实现期以 OC 源码 ID 生成规则定上限；resources 可延后（塞 description） | 加列与否不影响迁移本身；长度过严会在迁移后拒绝真实长 ID（fail-closed 到 400，非静默损坏） | 否 | **P2** |

## 11. 额外问题清单（任务书 §四，逐项）

1. **续租成功但已终态**：不可能（三谓词 + 前置 verify，A 操作 8）【SOURCE VERIFIED】。唯一例外是时钟回拨组合条件（A-5，P2）。
2. **Sweep 重复回收**：幂等成立（C 节）；但注意 `ReclaimAllExpired` 的 limit 截断——过期行超过 limit 时本批不扫完，下周期继续（最终一致，非精确一次）✓ 可接受。
3. **决策成功但失租约**：A-8，真实窗口 → §2.9 补写治（P1）。
4. **继续执行已回收任务**：窗口 ≤1 续租周期（方案 b）或 ≤1 心跳周期（方案 a）；现 GAP-3 下窗口 = ∞（无循环故无实际执行，纸面风险随 GAP-3 落地出现）；A-10 的危险操作窗口须由 Worker 在 reply 前复查 renew 状态关闭（P1）。
5. **双 Worker 同任务**：token 全局唯一 + agent 校验，不可能（A-12）；同 agent 双进程（锁文件未启）场景下同 agent 不同进程仍须 token——token 仅内存，重启即失，安全。
6. **approved 永久无 reply-confirm**：F 节全节（P1）。
7. **审计重复**：ForceCancel RowsAffected 缺失为真实风险（F 节第 4 点）；其余路径同事务单写 ✓。
8. **Hub 与 OC pending 不一致**：OC 侧 pending（serve 进程内）与 Hub `task_approvals` 无强一致——Worker 死则 OC pending 随 serve 进程死（R1 §2.5 第 2 点），Hub 侧靠回收 cancelled；不一致窗口 = 租约剩余 + sweep 周期。不可消除，只能缩短（GAP-1+GAP-2）。定性确认，无额外缺陷。
9. **断线多 pending**：A-9（P1）。
10. **取消与批准同时**：A-10（P1）；Decide 与 LockTaskForCancel 的串行性本身成立，问题在 approve 先行后的 Worker 处置定序。

## 12. 发现汇总（按定级）

### P0（阻塞桥接实现）
- **P0-R1a（新，设计）**：续租公式 `clamp(...,5s,60s)` 下限与 `remaining≤5s→LOST` 组合矛盾；`remaining<15s` 区间重试点被推过到期线（A-2 时序）。修复：自适应下限或取消下限，LOST 阈值与公式同批改。
- **P0-R1-1（既有缺口，同意 R1）**：Hub 无 sweep——`ReclaimAllExpired` 零调用、`ForceCancelExpired` 仅测试调用、`LeaseSweepIntervalSecs` 零读取。无触发者则全部超时语义不成立（A-7 并发症）。须按 C 节规格接线。
- **P0-R1-2（既有缺口，同意 R1）**：Worker 无执行循环——`Client.Renew`/`NewRunner` 生产调用 0。P0-1 时序在当前代码上不可验证。

### P1（桥接实现前须修）
- **P1-1**：`timeout≤lease` 三前提未写入规格——sweep 顺带执行审批过期（A-7，现仅 Decide 顺带触发）/`server_time` 时钟校准（A-3）/超时传播。C1 决策须含三前提。
- **P1-2**：§2.9 unknown 补写谓词不全（缺 `reply_status=''`）+ ForceCancel RowsAffected 缺失致重复审计 + History 覆盖 unknown 优先级未定 + 存量回填策略（F 节 2/4/6/7 点，C3）。
- **P1-3**：wait 端点 GET 写 `delivered_at` + 租约临界放宽未定义返回语义（G 节）。
- **P1-4**：reply-confirm 窗口锚点错误（`finished_at` 回 pending 时 NULL → 改 `execution.ended_at`）（G 节）。
- **P1-5**：双 pending 语义未定义（无 DB 约束、状态机禁 waiting→waiting）（A-9）。
- **P1-6**：approve/cancel 先后窗口内 Worker 处置未定序（reply 前复查）（A-10）。
- **P1-7**：恢复流转（`approval_granted`）无生产执行点与同事务定序（B 节末）。

### P2（建议）
- renew 谓词时钟回拨组合（A-5）；Decide 不查 projects.status 与 Create 不一致（G 核对照表）；`defaultApprovalTimeoutSeconds` 改动点未点明；`_txlock` 启动校验缺失；双唯一索引幂等双路回查分支缺失（G）；tool_call_id 长度 200 经验值（C5）；resources 显示债（C5）；误导注释 `abandon_task_ids`（D 节）；存量 approved 未确认行回填若不做则报表长期失真（并入 C3 时一并决定）。

## 13. 最终判定

**结论：CONDITIONAL PASS。** 两个原始设计 P0 在协议层确已关闭（P0-2 完全关闭；P0-1 骨架关闭、公式下限除外），O-1 采纳正确、O-2 以缺口清单收敛合理、O-3 窗口策略正确（锚点须修），Schema `external_tool_call_id` 具备独立迁移评审条件。但设计补丁引入 1 项新 P0（公式下限），且三项既有实现缺口（GAP-1/2/3）未落地，P1 共 7 项须在桥接实现计划评审前关闭。**可进入实现计划评审的前提**：(i) C1/C3 决策落定（含 A-7/A-3 前提与回填策略）；(ii) 续租公式修正方案落定（自适应下限或取消下限）；(iii) GAP-1 按 C 节规格列为实现第一批。满足后可升 PASS 进入实现计划评审；**本审查不批准任何生产代码修改**。

## 附录：证据状态汇总

- **SOURCE VERIFIED**：续租三谓词（store.go:356-366）与前置 verify（worker_execution.go:37-49）；决策 EXISTS（execution_approvals.go:272-286）+ 前置判 pending（730-736）+ 到期分支（738-763）；回收三步（reclaim.go:63-86）+ cancelPending（execution_approvals.go:385-434，仅 pending）；`unknown` 补写不存在（生产写入 0 命中）；`MustReleaseExecution` 实现与零生产调用（state.go:141-143）；占用集（56-58）与转换表（70-89）；`ReclaimAllExpired`/`ForceCancelExpired` 零生产调用；`LeaseSweepIntervalSecs` 仅定义（config.go:34,52）；Hub main 无 ticker（160-173）；心跳响应三字段（workers.go:100-104）；Worker CLI 六命令（main.go:3-44）；`Client.Renew`/`NewRunner` 生产调用 0；`_txlock=immediate`（database.go:63）+ `busy_timeout(5000)`（56）+ WAL；默认超时 600/上限 3600（execution_approvals.go:41-42）；迁移共 4 个（00001~00004）；`reply_status` CHECK 含 unknown（00001:357-358）；双 pending 无 DB 约束（368 普通索引）。
- **DESIGN VERIFIED**：A-1…A-12 全部时序推演（含三谓词互斥穷尽、双执行不可能、取消/批准定序）；15 条转换复算；GAP-1 并发安全与规格补齐；三端点分工；§2.9 三处同事务可行性。
- **NOT EXECUTED**：全部 L1–L10 测试计划、§2.8 12 条时序在真实 SQLite/Hub 上的运行、迁移实测、Race Detector；本审查未运行任何代码、未改任何文件（本报告除外）。
- **与 R1 自评的差异**：R1 称「无新 P0（设计缺陷）」——本审查认定公式下限为新 P0（A-2）；R1 §2.4「R1 能关掉原 P0」——本审查认定必要不充分（Q2）；R1 §2.7「wait 返回 expired」——现代码下不成立（A-7）；R1 §10.5 新 P1 清单（3 项）——本审查扩为 7 项（P1-1…P1-7），其 P1-R1-1≈本 P1-2、P1-R1-2≈GAP-2（本报告定级一致）、P1-R1-3≈C4（本报告拆为锚点 P1-4 + 窗口 P2）。
