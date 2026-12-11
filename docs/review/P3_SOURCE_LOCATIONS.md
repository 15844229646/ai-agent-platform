# P3 源码审查定位报告（只读收集）

> 本报告仅记录源码路径、函数位置与关键函数体摘录，供 ChatGPT 独立审查。未修改任何现有源码、配置、数据库结构或测试；未运行 gofmt/自动修复；未 commit/push；未进入 P4。
> 行号以本报告生成时工作区（HEAD 见文末）为准；完整函数体请按行范围直接阅读对应文件。

## 索引表

| 模块 | 文件路径 | 函数/类型 | 代码行范围 | 是否实际实现 |
|---|---|---|---|---|
| 1 Hub Claim | internal/execution/service.go | (*Service).Claim | 113-264 | 是 |
| 1 Hub Claim 候选 | internal/execution/service.go | (*Service).findClaimCandidate | 290-335 | 是 |
| 1 Hub Claim Token 生成/哈希 | internal/execution/token.go | generateClaimToken / hashClaimToken / HashClaimToken | 17-37 | 是 |
| 1 Hub Renew（token哈希版） | internal/execution/service.go | (*Service).RenewLease / renewLeaseWith | 402-443 | 是 |
| 1 Hub Renew（Worker版） | internal/execution/worker_execution.go | (*Service).WorkerRenewLease | 115-139 | 是 |
| 1 Hub Renew SQL | internal/execution/store.go | (*Store).Renew | 356-420 | 是 |
| 1 Hub Complete/Fail/Release 入口 | internal/execution/worker_execution.go | WorkerCompleteExecution / WorkerFailExecution / WorkerReleaseExecution | 140-194 | 是 |
| 1 Hub Complete/Fail/Release 决策 | internal/execution/service.go | CompleteExecution/completeExecutionDecision, FailExecution/failExecutionDecision, ReleaseExecution/releaseExecutionDecision | 462-557 | 是 |
| 1 Hub 结束公共路径 | internal/execution/service.go | endExecution / endExecutionWithSummary / endExecutionWithVerifier / updateTaskAfterEnd | 558-760 | 是 |
| 1 Claim Token 校验（Worker） | internal/execution/worker_execution.go | (*Service).verifyWorkerExecution | 30-62 | 是 |
| 1 Claim Token 校验（哈希三元组） | internal/execution/store.go | (*Store).VerifyClaimToken / explainVerifyFailure / secureCompare | 421-末尾(507起) | 是 |
| 1 Execution/Task 归属 | internal/execution/execution_scope.go | executionScopeStore.Verify / VerifyExecutionScope / VerifyExecutionScopeTx | 49-末尾(122起) | 是 |
| 1 Worker 过程数据授权 | internal/execution/worker_execution.go | (*Service).VerifyWorkerExecutionScopeTx | 63-96 | 是 |
| 1 Lease 过期判断 | internal/execution/worker_execution.go + store.go | verifyWorkerExecution 内 LeaseExpiresAt.After(now); VerifyClaimToken; Renew 的 lease_expires_at > now 谓词 | 见各函数 | 是 |
| 1 Hub 回收过期执行 | internal/execution/reclaim.go | ReclaimExpiredExecution / ReclaimAllExpired | 42-256 | 是 |
| 2 Approval 创建 | internal/execution/execution_approvals.go | CreateApproval / createApprovalInternal | 531-746 | 是 |
| 2 Approval 创建（Worker） | internal/execution/worker_execution.go | WorkerCreateApproval | 214-243 | 是 |
| 2 Approval 状态更新 | internal/execution/execution_approvals.go | approvalStore.Decide / ExpireIfDue / Insert | 264-343 | 是 |
| 2 Approval 决策（人工） | internal/execution/execution_approvals.go | (*Service).DecideApproval（含 rejected 结束轮次、approved 回 running） | 816-1000 | 是 |
| 2 approved 读取/判断 | internal/execution/sweep.go | hasUnconfirmedApprovedApproval | 340-末尾 | 是（见模块2说明） |
| 2 unknown 标记 | internal/execution/sweep.go | markExecutionApprovalsUnknown | 288-339 | 是 |
| 2 结束时 U2 Fail-Closed | internal/execution/service.go | endExecutionWithVerifier 内 5b 段 | 587-694 内 5b（约标记后至 rewrite 处） | 是 |
| 2 回收时 U2 Fail-Closed | internal/execution/reclaim.go | ReclaimExpiredExecution 内 4b/4c + finishUnconfirmedReclaim | 42-229, 492-末尾 | 是 |
| 2 强制取消时 approved 处理 | internal/execution/reclaim.go | ForceCancelExpired | 336-453 | 是（任务 cancelled + 审计，见说明） |
| 2 cancelled 优先 | internal/execution/service.go / reclaim.go | complete/fail/releaseDecision 的 cancelRequested 分支；U2 覆盖条件 outcome.TaskStatus != cancelled；reclaim 的 cancelRequested==0 条件 | decision 470-557; reclaim 4c | 是 |
| 2 重试新 execution | internal/execution/service.go | Claim 条件 UPDATE pending->claimed + Insert 新 Record（attempt_no 自增） | 113-264 | 是（Claim 新建轮次）；未发现独立 RetryTask 函数 |
| 2 ReplyConfirm 证据 | internal/execution/worker_execution.go | WorkerReplyConfirm | 311-末尾 | 是 |
| 3 Process 类型/启动 | workers/windows/internal/proc/proc_windows.go | type Process / Start | 31-119 | 是（Windows） |
| 3 Process.Wait | workers/windows/internal/proc/proc_windows.go | (*Process).Wait / startWait | 120-150 / 231-258 | 是 |
| 3 Process.Cancel | workers/windows/internal/proc/proc_windows.go | (*Process).Cancel / Kill | 151-173 | 是 |
| 3 Process.Close | workers/windows/internal/proc/proc_windows.go | (*Process).Close | 174-193 | 是 |
| 3 Job Object 创建 | workers/windows/internal/proc/proc_windows.go | createKillOnCloseJob / processInJob | 274-292 / 319-末尾 | 是 |
| 3 进程启动与加入 Job | workers/windows/internal/proc/proc_windows.go | Start（CREATE_SUSPENDED->Assign->Resume） / abortStart | 52-119 / 259-273 | 是 |
| 3 Runner 生命周期 | workers/windows/internal/runtime/opencode/runner.go | Run / Wait / Cancel / startProcess / coordinate | 141-214 / 215-232 / 233-252 / 294-353 / 384-467 | 是 |
| 3 ExitWait 后 Close 与 activeID | workers/windows/internal/runtime/opencode/runner.go | coordinate 内 ExitWait 分支、尾部第二次 Close、activeID 清零 | 384-467（Close 约413-414行；activeID 清零约462-463行，见正文核心摘录） | 是（但无等待子进程确认死亡的步骤，见模块3结论） |
| 4 Worker 入口 | workers/windows/main.go | main / run | 49-96 | 是 |
| 4 execstate.Open 调用 | workers/windows/main.go | commandHeartbeat / commandStatus / commandRun 内 | 232, 284, 326 | 是 |
| 4 残留 Active 处理（run） | workers/windows/main.go | commandRun 启动前 Snapshot().Active() 拒绝启动 | 330-332 | 是（拒绝启动，无自动清理） |
| 4 残留 Active 处理（heartbeat） | workers/windows/main.go | commandHeartbeat 仅 warning 后继续 | 236-240 | 是（仅告警） |
| 4 状态恢复/Hub 核验/stale 清理 | workers/windows/main.go + run_loop.go | 未发现启动恢复续跑、向 Hub 核验残留或自动清理 stale 的实现 | — | 未发现实现 |
| 4 退出清理 | workers/windows/main.go | commandRun / commandHeartbeat 的 defer lock.Release、runner.Stop/Wait、信号 ctx | heartbeat 217-278; run 311-401 | 部分实现（无对残留 Active 的清理） |

测试文件索引（非业务实现，仅供对照）：internal/execution/approvals_p2_test.go、internal/execution/worker_execution_test.go、internal/execution/execution_approvals_test.go、workers/windows/internal/proc/proc_windows_test.go、workers/windows/internal/runtime/opencode/runner_test.go、workers/windows/internal/execstate/state_test.go、workers/windows/run_loop_test.go。

---

## 模块 1：Hub Execution 生命周期与 Claim Token 校验

### 1.1 Claim — internal/execution/service.go:113-264 `(*Service).Claim`
- 事务外 `findClaimCandidate`（290-335，按 priority DESC, created_at ASC, id ASC + 模型过滤 + project active + pending + cancel_requested=0 选 1 条）；无候选返回 `domain.ErrNoTaskAvailable`。
- 生成 `executionID=domain.NewID()`、`claimToken=generateClaimToken()`、哈希入库、`leaseExpiresAt=now+LeaseSeconds`。
- 写事务内单条条件 UPDATE 占位：`status='pending' AND cancel_requested=0 AND EXISTS(project active)`，`RETURNING attempt_count` 取递增后真值，防并发同 attempt_no；0 行回滚返回 ErrNoTaskAvailable。
- 同事务 Insert 新 execution（StatusActive，直接 active）、插入 step0 claimed、更新 agent 指针为 busy；Commit 后才 Publish。
- 返回 ClaimResult 含明文 ClaimToken（仅此一次）、LeaseExpiresAt、模型/任务/项目上下文。Hub Claim 不检查 Agent 是否已忙（capacity=1 由 Worker 本地守卫，见 run_loop）。

### 1.2 Renew — service.go:402-443 + worker_execution.go:115-139 + store.go:356-420
- `RenewLease(claimTokenHash)` 与 `WorkerRenewLease(agentID, plainToken)` 均委托 `renewLeaseWith`；Worker 版先 `verifyWorkerExecution`，再查 `cancel_requested=1` 返回 `ErrCancelRequested`，返回存储哈希供 SQL 比对。
- `store.Renew` 单条 SQL：`WHERE id=? AND status='active' AND claim_token_hash=? AND lease_expires_at > now`；0 行返回 `ErrLeaseExpired`（过期不能复活）。新到期 = now+LeaseSeconds，Commit 后返回。

### 1.3 Complete/Fail/Release — worker_execution.go:140-194 入口 + service.go:462-694 公共路径
- 三入口均经 `endExecutionWithVerifier` + `verifyWorkerExecution`（execution 存在、agent 匹配、token 常量时间匹配、status active、租约未过期；task_id 来自 DB 不接受自报）。
- 决策函数：Complete 非取消->review/review；Fail 非取消->failed(自报 errorCode)；Release 非取消->pending/abandoned。任一路径 `cancelRequested=1` 优先 -> cancelled/cancelled。
- `endExecutionWithVerifier` 同事务：校验->读任务状态->ValidateTransition->End execution->cancelPendingApprovalsTx->U2 段（模块2）->updateTaskAfterEnd->Commit->Publish。

### 1.4 Claim Token 校验（两套，不可混）
- Worker 版 `verifyWorkerExecution`（worker_execution.go:30-62）：agent 不匹配按 NotFound（不泄漏），token 不匹配 ErrNotLeaseHolder，-status 非 active ErrExecutionEnded，`!LeaseExpiresAt.After(now)` ErrLeaseExpired。用 `security.VerifyToken` 常量时间比对明文与存储哈希。
- 哈希三元组版 `store.VerifyClaimToken/explainVerifyFailure`（store.go:421-末尾）：主查询 `id+task_id+status=active+claim_token_hash`，未命中按 token->归属->状态->租约顺序探明，token 未过前不泄漏归属/状态。供 MarkRunning/Complete/Fail/Release 的非 Worker 入口使用。
- Token 本体 internal/execution/token.go:17-37：32 字节随机 base64url（`ct_` 前缀），SHA-256 十六进制入库，明文不落库。

### 1.5 Execution 与 Task 归属
- `execution_scope.go:49-85 Verify`：project 存在->task 属于 project->execution 属于 task，SQL 条件校验，非内存比较。`VerifyWorkerExecutionScopeTx`（worker_execution.go:63-96）在 Worker 授权后用 DB 推导的 project/task 再走三级校验，并拒绝 cancel_requested=1 的过程数据写入。

### 1.6 Lease 过期判断
- 三处一致：`LeaseExpiresAt.After(now)` 为有效（verifyWorkerExecution、VerifyClaimToken）；Renew SQL `lease_expires_at > now`；Reclaim `lease_expires_at <= now` 条件结束（reclaim.go:42-229）。

---

## 模块 2：Hub Approval 与 U2 Fail-Closed 处理

### 2.1 创建与状态更新
- `CreateApproval/createApprovalInternal`（execution_approvals.go:531-746）：校验 action/description/risk/source；`timeout_seconds` 缺省 300、显式上限 1800；Worker 路径（requireLease）按剩余租约收敛（缺省 min(300,remaining)，显式超剩余拒绝）；同 execution 单 pending（opencode_permission 第 2 条 409，同 external_request_id+同内容幂等重放）；Insert 后视 source 推进 task 到 waiting_approval。
- `approvalStore.Decide`（288-322）单条条件 UPDATE pending->approved/rejected；`DecideApproval`（816-1000）同事务：rejected 且 task=waiting_approval 时 End execution(failed)+cancelPending+markUnknown+任务 failed(approval_rejected)+清指针；approved 时无 pending 剩余则 waiting_approval->running。
- `ExpireIfDue`（323-343）+ `expirePendingApprovals`（sweep.go:159-221）处理 pending 过期。

### 2.2 approved 读取/判断（U2 核心）— sweep.go:340-末尾 `hasUnconfirmedApprovedApproval`
```text
SELECT COUNT(*) FROM task_approvals WHERE execution_id = ? AND status = 'approved'
```
函数注释明确：不按 reply_status 收窄；`reply_status='once'` 只是 Worker 自报送达，不等于工具已执行；`tool_outcome` 只在 Worker 自报 details、不落列不可核验；连库内异常组合 approved+reject 也不放行。函数名带 Unconfirmed，但实际谓词仅 `status='approved'`。

### 2.3 unknown 状态转换 — sweep.go:288-339 `markExecutionApprovalsUnknown`
- 同事务 UPDATE 已决策且 `reply_confirmed_at IS NULL AND reply_status=''` 的行 -> `reply_status='unknown'`，并写审计 `approval.reply_unconfirmed`（reason=execution_ended）。只改证据列，不改审批 status、不改任务去向。重复调用 0 行。

### 2.4 execution 结束时 U2 Fail-Closed — service.go endExecutionWithVerifier 5b 段
顺序：End execution -> cancelPending -> markExecutionApprovalsUnknown -> hasUnconfirmedApprovedApproval 探测 -> 若命中且 `outcome.TaskStatus != cancelled`，覆盖去向为 `failed`、execution outcome `failed`、error_code/message=`approval_delivery_unknown`、FinalizeTask=true、Reason=`approval_delivery_unknown`、清空 resultSummary，并在同事务内 UPDATE 已结束 execution 的 outcome/end_reason（不二次 End）。
覆盖对象：Complete 的 review、Fail 的自报 failed(errorCode)、Release 的 pending —— 三条路径均被覆盖（Release 不回 pending）。

### 2.5 cancelled 优先
- 决策层：Complete/Fail/Release 的 decide 在 cancelRequested=1 时先返回 cancelled。再于 5b 以 `outcome.TaskStatus != StatusCancelled` 跳过 fail-closed 覆盖。结果：approved 证据保留（status 仍 approved、reply_status 已被 5b 前段标 unknown）、不清 resultSummary 之外的证据，清任务/agent 指针（FinalizeTask 由 cancelled 决策给出）。
- 回收路径 Reclaim：`hasUnconfirmedApproved && cancelRequested==0` 才走 finishUnconfirmedReclaim；取消时走 cancelled 分支（保留 approved+unknown）。
- ForceCancelExpired（reclaim.go:336-453）：任务强制 cancelled(error_code=cancel_not_acknowledged)、清指针，并对 approved 未确认补审计 `approval.delivery_unknown`（cancel_not_acknowledged=true）；不落 failed(approval_delivery_unknown)。

### 2.6 回收终点 — reclaim.go:492-末尾 `finishUnconfirmedReclaim`
- ValidateTransition 到 failed 后：execution outcome=failed/reason=reclaim_approved_unconfirmed；任务 failed(approval_delivery_unknown)、finished_at、清 task+agent 指针；审计 reclaim.approved_unconfirmed。不回 pending。

### 2.7 重试创建新 execution
- 未发现独立的 RetryTask/Retry 函数（rg `Retry` 仅命中 artifact 重传与测试）。新 execution 的唯一入口是 Claim（service.go:113-260）：任务须先回到 pending 才可被领，Claim 以条件 UPDATE 自增 attempt_count 并 Insert 新 Record、签发新 claim token。failed 任务不能直接回 pending（见 internal/task/state.go 状态机：Failed/Cancelled 为终态，无到 Pending 的边），故 failed(approval_delivery_unknown) 后的人工重试须走任务层另行新建/重置流程——该层实现未在本模块定位范围内，未发现轮次复用逻辑，代码注释亦明示“人工重试必须新建 execution，旧轮次迟到消息不得覆盖新轮次”。

### 2.8 相关测试路径（业务实现见上）
- internal/execution/approvals_p2_test.go（U2 全路径 + 本轮新增 Fail 路径两例、取消优先、U1 Renew 两例）
- internal/execution/execution_approvals_test.go、internal/execution/worker_execution_test.go、internal/execution/sweep_test.go、internal/execution/reclaim 相关测试（同包）

**U2 结论句（供审查核对）**：凡当前 execution 存在 status='approved' 记录，endExecutionWithVerifier 的 5b 段一律覆盖为 failed(approval_delivery_unknown)（cancelled 除外），不区分 reply_status=''/'once'/'unknown'/'reject'。reclaim 侧 approved 未确认且非取消时走 finishUnconfirmedReclaim 落同一终点。

---

## 模块 3：Windows Process 与 Job Object

路径：workers/windows/internal/proc/proc_windows.go（Windows 实现）、workers/windows/internal/runtime/opencode/runner.go（Runner 调用方）。非 Windows 实现在 proc_other.go，不提供等价进程树保证。

### 3.1 进程启动 — proc_windows.go:52-119 `Start`
- `createKillOnCloseJob`（274-292）：CreateJobObject + JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE。
- 以 CREATE_SUSPENDED 启动 -> OpenProcess -> AssignProcessToJobObject -> IsProcessInJob 验证 -> OpenPrimaryThread -> ResumeThread。任一步失败 abortStart（TerminateJobObject + Kill + Wait + CloseHandle job）。参数为数组，无 shell。

### 3.2 Wait — proc_windows.go:120-150 + startWait 231-258
- `startWait` sync.Once 起 goroutine 做 cmd.Wait，写 result/state/cancelled，close(waitDone)。
- `Wait(ctx)`：waitDone 或 ctx.Done；ctx 取消时 Cancel() 后再限时 cancelWaitTimeout(10s) 等 waitDone，超时返回 ErrWaitTimeout。已 Close 返回 ErrClosed。

### 3.3 Cancel — proc_windows.go:151-173
- 状态 running->cancelling、cancelled=true，`TerminateJobObject(job,1)` 终止整棵 Job 树；重复调用幂等。`Kill()` 为别名。

### 3.4 Close — proc_windows.go:174-193
- closeOnce：取 job 句柄、置 closed=true、CloseHandle(job)。KILL_ON_JOB_CLOSE 使 Job 内残留进程被系统请求终止；未 startWait 时 Release 进程句柄。函数注释：`Close 之后不应再调用 Wait`。
- **关键事实**：Close 仅关闭句柄，函数体内没有等待子进程真正退出（无 waitDone 等待、无进程存活轮询、不验 Job 内进程数）。CloseHandle 的返回不保证所有成员进程已退出。

### 3.5 Runner 协调与 ExitWait — runner.go:384-467 `coordinate`
```text
case <-run.ctx.Done(): ... process.Cancel()
  select { case <-waitDone: ; case <-time.After(runner.config.ExitWait): _ = run.process.Close(); waitErr = proc.ErrWaitTimeout }
// 之后：排空 readers（2s 后关读端），run.cancel()
_ = run.process.Close()  // 尾部第二次，closeOnce 下为空操作
close(run.events); buildResult(...); close(run.done)
runner.mu: if activeID == run.executionID { activeID = '' }
```
- ExitWait 默认 15s（runner.go:24 defaultExitWait）。超时分支调用 `process.Close()` 后仅置 waitErr，**不等待 waitDone**，直接进入排空与结果收尾，最终在约 462-463 行清零 activeID。

### 3.6 模块 3 核心问题结论
**不能确保**。ExitWait 超时后 Close() 关闭 Job 句柄依赖 KILL_ON_JOB_CLOSE 向系统发出终止请求，但代码未等待主进程/子进程确认退出（waitDone 未被等待、Job 计数未查、无存活探测），随即释放 activeID。activeID 释放后新一轮 Run 可被接受，旧进程树若仍在退出途中则与“已终止”语义不一致；这是审查应重点确认的缺口（现有测试 TestJobObjectCloseKillsTree/TestJobObjectContainsWholeTreeAndCancel 覆盖 Close/Cancel 杀树，但未覆盖 ExitWait 超时后 activeID 释放前确认死亡）。

### 3.7 相关测试路径
- workers/windows/internal/proc/proc_windows_test.go（TestJobObjectContainsWholeTreeAndCancel:156、TestJobObjectCloseKillsTree:189、TestConcurrentCancel:278 等）
- workers/windows/internal/runtime/opencode/runner_test.go（TestRunnerCancelIdempotent 等）

---

## 模块 4：Windows Worker 启动与状态恢复

路径：workers/windows/main.go、workers/windows/internal/execstate/state.go、workers/windows/run_loop.go（调用 Begin/End）。

### 4.1 入口与初始化 — main.go:49-96, 311-401
- `main()->run()` 按子命令分发；`commandRun`（311-401）为 P3 自动循环入口：loadConfigForRun（建 data_dir + 路径隔离）-> loadCredential -> instance.Acquire 单实例锁（defer Release）-> execstate.Open（326）-> 残留检查 -> newHubClient -> 身份确认（凭据 WorkerID 为空时心跳确认一次）-> buildRuntime 装配 Runner/Collector/Uploader -> signal ctx -> uploader.Start（defer Close）-> HeartbeatRunner.Start（defer Stop+Wait）-> runLoop。
- `execstate.Open(state.go:45-60)`：读状态 JSON，不存在返回空状态，解析错误报错。不做恢复动作。

### 4.2 启动时残留 ExecutionID 处理
- **run 命令（330-332）**：`if snapshot.Active() { return fmt.Errorf("active execution %s recorded from previous process; claim token is not persisted and cannot be resumed, refusing to start new claims until state is inspected (phase=%s will be reclaimed by hub lease sweep)", ...) }`。即：明确拒绝启动，不自动清理、不自动续跑。
- **heartbeat 命令（232-240）**：仅 `fmt.Fprintf(os.Stderr, warning...)` 后继续心跳（不 Claim，故不阻塞心跳命令本身）。
- **status 命令（279-310）**：只读打印 Active 的 execution/task/phase。
- 注释（main.go:308-310）明示策略：残留 Active 且 Claim Token 不落盘（state.go 包注释：Claim Token 永不落盘）时该轮无法续跑；旧 execution 等 Hub 租约过期 Sweep 回收。

### 4.3 未发现实现（明确声明）
- **未发现**启动恢复逻辑：无凭残留 ExecutionID 向 Hub 核验该轮状态（active/ended/lease）的调用。
- **未发现** stale execution 自动清理：无启动时清零残留槽位、无按 LastRenewAt/LeaseExpiresAt 判 stale 后 EndExecution 的代码。`Snapshot.LeaseExpiresAt` 仅由运行中续租写入（state.go:126 SetLeaseExpiresAt）。
- **未发现**崩溃后自动重连旧 execution 的路径；`EndExecution`（state.go:150-164）只在正常收尾调用（run_loop.go finish 路径）。

### 4.4 核心问题结论
**会**。Worker 异常退出后若状态文件残留 Active（ExecutionID 非空），再次以 `run` 启动会在 Claim 前被 330-332 拒绝，无法继续领新任务，直到人工检查并清理状态文件（或改用 heartbeat/status 命令处理）。对自动循环而言这是启动期硬阻塞：无自动恢复、无自动过期清理，靠 Hub Sweep 只回收 Hub 侧旧 execution，不清除本地残留。

### 4.5 退出清理
- commandRun：信号 ctx 取消 -> runLoop 内对运行中任务走 Release 分支；defer 依次 HeartbeatRunner Stop/Wait、uploader.Close、store.Close、lock.Release。正常收尾路径调 EndExecution 清槽；`defer lock.Release()` 保证单实例锁释放。
- commandHeartbeat：`< -ctx.Done()` 后 runner.Stop()/Wait()，defer lock.Release。
- 异常退出（崩溃/杀进程）无 defer 执行机会，残留状态即 4.2 情形。

---

## 使用方式
- 本报告按模块给出文件、函数、行范围与关键摘录；完整函数体请按行范围逐文件阅读（本文不复刻全部约 3000 行源码，以免转录失真）。审查如需任一函数全文，以对应行范围为准。
- 需单独提供完整内容的重点文件：internal/execution/service.go、internal/execution/worker_execution.go、internal/execution/store.go、internal/execution/sweep.go、internal/execution/reclaim.go、internal/execution/execution_approvals.go、workers/windows/internal/proc/proc_windows.go、workers/windows/internal/runtime/opencode/runner.go、workers/windows/main.go、workers/windows/internal/execstate/state.go。
