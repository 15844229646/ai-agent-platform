# Phase 2-A2-10-1：Worker Runtime 只读审计与架构设计

> 审计日期：2026-12-10
> 审计基线：`c23abb058911d6727cb45b635642755e6dfef0b7`
> 分支：`main`
> 审计方式：源码阅读 + 本机 OpenCode CLI 实测 + 临时目录验证
> **本阶段只读：未修改代码 / SQL / Migration / 配置 / 已有文档，未提交、未推送。**
> 唯一新增文件：本报告。

---

## 1. 基线与 Git 状态

| 项 | 值 |
|---|---|
| 分支 | `main` |
| HEAD | `c23abb058911d6727cb45b635642755e6dfef0b7` |
| origin/main | `c23abb058911d6727cb45b635642755e6dfef0b7` |
| 审计前工作区 | CLEAN |
| 审计新增 | `docs/phase2-audit/PHASE2_A2_10_RUNTIME_AUDIT.md`（本文件，未提交） |

本机 OpenCode：

```text
opencode v2.2.5
可执行文件：C:\Users\<用户名>\.bun\bin\opencode.exe（不写入公开文档的真实路径）
```

---

## 2. Worker 当前真实架构

### 2.1 结论先行

**当前 Worker 只有启动自检骨架，不具备连接 Hub、领取任务或执行任务的能力。**

`workers/windows/` 全部内容：

| 文件 | 真实内容 |
|---|---|
| `workers/windows/main.go` | 124 行。`main()` 打印版本，调用 `selfCheck()`；自检只执行 `opencode --version` 与 `opencode models`（带重试），随后打印「注册、心跳、任务领取与执行将在第三阶段实现」 |
| `workers/windows/worker.example.json` | 示例配置，但没有任何代码读取它 |

`main.go` 中的真实函数：

| 函数 | 行为 |
|---|---|
| `main()` | 版本输出 → `selfCheck()` → 打印「未实现」→ 正常退出 |
| `selfCheck()` | 调 `opencode --version`、`opencode models`（最多 4 次，间隔 700ms，行数 >10 视为就绪） |
| `listModelsWithRetry()` | 模型列表重试 |
| `runCommand()` | `exec.Command` + 空 stdin，stdout/stderr 合并 |
| `nonEmptyLines()` / `firstNonEmptyLine()` | 文本辅助 |

依赖仅有：`bytes`、`fmt`、`os`、`os/exec`、`strings`、`time`。

**不存在**：

- Hub HTTP 客户端；
- 配对 / 凭据文件读写；
- 心跳、租约续期；
- Claim 循环、执行循环；
- OpenCode 进程启动（除自检的 `--version` / `models`）；
- JSONL 解析、日志/步骤/命令/产物上报；
- 本地路径 / Git 验证；
- 进程管理、取消、超时、Job Object；
- 单实例锁、本地状态文件、待上报队列；
- 任何 Worker 端测试（`go test ./workers/...` 无测试文件）。

### 2.2 Hub 侧已实现、Worker 可直接使用的 API

路由定义在 `internal/httpapi/server.go:103-125`：

```text
POST /api/v1/worker/heartbeat
POST /api/v1/worker/tasks/claim
POST /api/v1/worker/executions/{executionID}/start
POST /api/v1/worker/executions/{executionID}/renew
POST /api/v1/worker/executions/{executionID}/complete
POST /api/v1/worker/executions/{executionID}/fail
POST /api/v1/worker/executions/{executionID}/release
POST /api/v1/worker/executions/{executionID}/logs
POST /api/v1/worker/executions/{executionID}/steps
POST /api/v1/worker/executions/{executionID}/commands
POST /api/v1/worker/executions/{executionID}/artifacts
```

除 heartbeat / claim 外，其余都要求：

```http
Authorization: Bearer agent_...
X-Execution-Claim-Token: ct_...
```

管理面（`internal/httpapi/workers.go:116-124`）：

```text
GET  /api/v1/workers
POST /api/v1/workers/pairing
POST /api/v1/workers/pair
GET  /api/v1/workers/{workerID}
POST /api/v1/workers/{workerID}/disable
POST /api/v1/workers/{workerID}/enable
POST /api/v1/workers/{workerID}/revoke
POST /api/v1/workers/{workerID}/rotate-token
```

### 2.3 认证、Claim 与生命周期（Hub 实现事实）

| 能力 | 实现位置 | 事实 |
|---|---|---|
| Worker Token 认证 | `internal/httpapi/workers.go` `workerAuth`；`internal/worker/service.go` `Authenticate` | 身份只来自 Bearer Token；disabled/revoked 统一 401 |
| 配对 | `internal/worker/service.go` `CreatePairing` / `Pair` | 一次性配对码，5 分钟，DB 只存 SHA-256；返回 `agent_` Token 明文一次 |
| Claim | `internal/execution/service.go` `Claim` | 请求体 `supported_models` 可选；用认证 Worker ID 写入 `tasks.agent_id` 和 `task_executions.agent_id` |
| Claim 返回 | `ClaimResult`（`internal/execution/service.go`） | `TaskID`、`ExecutionID`、`ClaimToken`、`LeaseExpiresAt`、`Model`、`TaskTitle/Description/ApprovalMode/ReviewNote`、`ProjectID/Name/RootPath/TestCommand/DefaultBranch` |
| Claim Token | 同上；`security.GenerateToken` / `HashToken` / `VerifyToken` | 明文只随 Claim 响应返回一次；DB 只存哈希；后续用 `X-Execution-Claim-Token` |
| 归属校验 | `internal/execution/worker_execution.go` `VerifyWorkerExecutionScopeTx` | Worker + Claim Token + execution active + lease + 三层 scope + `cancel_requested` |
| 续租 | `internal/execution/service.go` `renewLeaseWith`；`worker_execution.go` `WorkerRenewLease` | 任务已请求取消时返回 `ErrCancelRequested` |
| 完成/失败/释放 | `WorkerCompleteExecution` / `WorkerFailExecution` / `WorkerReleaseExecution` | 复用既有状态机与审批取消 |
| 上报 | `internal/execution/worker_report.go` | logs 批量 ≤100、steps 单条、commands 单条 |
| Artifact | `internal/execution/artifact.go` | multipart 流式上传，单文件 16 MiB，Hub 实算 SHA-256 |

### 2.4 Heartbeat 的真实能力（与设计文档不一致）

`internal/httpapi/workers.go` 的 `workerHeartbeatRequest` 只有：

```go
Version        string `json:"version"`
Runtime        string `json:"runtime"`
RuntimeVersion string `json:"runtime_version"`
```

`internal/worker/service.go` `Heartbeat` 只更新：

```sql
UPDATE agents
   SET status = 'online', last_seen = ?, capabilities_json = ?, updated_at = ?
 WHERE id = ? AND token_revoked_at IS NULL AND status != 'disabled'
```

**没有**：

- 续租（Lease 只能调 `/renew`）；
- `current_task_id` / `current_execution_id` 上报；
- `cancel_task_ids` / `abandon_task_ids` 下发；
- `policy` 下发；
- `disabled` / `revoked` 之外的控制字段。

`docs/agent-design.md` 中「心跳带 execution + claim_token、返回 cancel_task_ids / abandon_task_ids / policy」属于设计稿，**当前 Hub 未实现**。Worker 不能依赖这些字段。

另一个副作用：Worker 执行期间仍会发心跳，而心跳把 `agents.status` 写回 `online`，会覆盖 Claim 写入的 `busy`。当前不影响任务归属（归属以 `task_executions.agent_id` 为准），但状态展示会抖动，A2-10 需要决定是否改 Hub 或由 Worker 停止心跳中的状态覆盖。

### 2.5 Hub 未实现、但设计文档引用的能力

| 设计文档引用 | 当前状态 |
|---|---|
| `GET /api/v1/worker/policy` | 不存在（`/worker/*` 落到 501） |
| `GET /projects/{id}/opencode-config` | 未注册（404） |
| `POST /worker/projects/{id}/opencode-config/report` | 未注册（501） |
| Worker 创建/等待/确认 Approval | 不存在；Approval 只有控制台路径 |
| Heartbeat 返回 cancel/abandon/policy | 不存在 |

A2-10 若按旧设计实施，必须把这些 Hub 缺口一起纳入子阶段，不能假设 Worker 可直接调用。

---

## 3. OpenCode CLI 当前真实能力（2026-12-10，v2.2.5 本机实测）

### 3.1 基本命令

```powershell
opencode --version        # v2.2.5
opencode models           # 本机首次即 142 行
opencode run --help
opencode serve --help
```

`run` 真实 flags（本机输出）：

```text
--continue, -c
--session, -s <id>         # 继续或创建指定 session
--fork
--model, -m <provider/model#variant>
--agent <name>
--format <default|json>
--file, -f
--title
--thinking
--auto                     # 自动批准未显式拒绝的权限
```

全局还有 `--standalone`、`--server`、`--prompt`、`--print-logs`。

### 3.2 真实 JSONL 样本（`--format json`）

**纯文本调用**（临时目录，模型 `commandcode/deepseek/deepseek-v4.1-flash`，`--standalone`）：

```json
{"type":"step_start","timestamp":1796863377018,"sessionID":"ses_...","part":{"type":"step-start",...}}
{"type":"text","timestamp":1796863380380,"sessionID":"ses_...","part":{"type":"text","text":"OK",...}}
{"type":"step_finish","timestamp":1796863380380,"sessionID":"ses_...","part":{"type":"step-finish","reason":"stop","cost":0.00118,"tokens":{...}}}
```

**工具调用**（要求执行 `echo hello-from-a2-10`，加 `--auto`）：

```json
{"type":"tool_use","timestamp":1796863396386,"sessionID":"ses_...","part":{
  "partID":"prt_...","sessionID":"ses_...","messageID":"msg_...","type":"tool",
  "id":"call_...","tool":"shell",
  "state":{
    "status":"completed",
    "input":{"command":"echo hello-from-a2-10"},
    "output":"hello-from-a2-10\r\n",
    "title":"shell",
    "metadata":{"metadata":{"status":"completed","truncated":false,"exit":0},...},
    "time":{"start":1796863394917,"end":1796863396386}
  }}}
```

**write 工具**：

```json
{"type":"tool_use","part":{"tool":"write","state":{"status":"completed","input":{
  "content":"hi","path":"<TEMP>\\a2-10-opencode-cwd\\probe.txt"}}}}
```

实际文件确实创建在 `cmd.Dir` 指定的临时目录，**`cmd.Dir` 绑定项目目录有效**。

**权限拒绝**（临时目录放 `opencode.jsonc`，`permissions: shell=ask`，不加 `--auto`）：

```json
{"type":"tool_use","part":{"tool":"shell","state":{
  "status":"error",
  "input":{"command":"echo ask-probe"},
  "error":"This non-interactive run cannot ask the user for permission, so the request was rejected. Continue without this action."}}}
```

stderr 同时出现：

```text
! permission requested: shell (echo ask-probe); auto-rejecting
```

**加 `--auto` 后同一 ask 配置被执行**：`state.status=completed`、`exit=0`，无 stderr 提示。

### 3.3 关键实测结论

| 问题 | 结论 | 证据 |
|---|---|---|
| JSONL 输出 | 是，逐行 JSON，`type` + `part.type` | 上述样本 |
| stdout / stderr | 事件走 stdout；权限拒绝提示走 stderr；普通运行 stderr 为空 | 实测 |
| 退出码 | 进程退出码只看 OpenCode 自身；**工具失败/权限拒绝时仍可为 0** | `ping` 工具 exit=1、模型明确说失败，但进程 exit=0 |
| 工具失败表达 | `tool_use.part.state.metadata.metadata.exit != 0`；`state.status` 仍可能为 `completed` | 实测 |
| 权限拒绝表达 | `state.status=error` + `state.error`；无独立 permission 事件 | 实测 |
| 流式 | 是。长任务轮询 stdout 文件行数在 3s/4s/6s 增长，不是结束后一次性输出 | 8 秒 ping 探针（实际命令因 PowerShell `nul` 失败，但流式行为成立） |
| 取消 | `run` 无公开取消 flag；只能杀进程。`serve` 有 `POST /api/session/{id}/interrupt`（设计文档记录，本轮未重测） | `run --help` / `serve --help` |
| 超时 | CLI 无内置超时 flag，需 Worker 自己控制 | `run --help` |
| 非交互 | `run` 天然非交互；`ask` 自动拒绝 | 实测 |
| 实际使用模型 | JSONL 事件中**没有** model 字段；只有 step_finish 的 cost/tokens | 样本 |
| 会话恢复 | 支持 `--session <id>` / `--continue` / `--fork` | `run --help` |
| `--standalone` | `run` 接受；**`serve` 不接受**（实测 `Unrecognized flag: --standalone in command opencode serve`） | 实测 |

### 3.4 OpenCode Serve 实测（v2.2.5）

启动：

```powershell
opencode serve --hostname 127.0.0.1 --port 0
# stdout:
# server listening on http://127.0.0.1:<port>
# server password <43 字符随机串>
```

验证：

| 请求 | 结果 |
|---|---|
| `GET /api/info` + `Authorization: Basic base64("opencode:<password>")` | `200` |
| `GET /api/permission/request` + Basic | `200`，返回 `{"location":{"directory":"<serve cwd>"},"data":[]}` |
| `POST /api/session` + `{}` + Basic | `200`，返回 `{"data":{"id":"ses_...","location":{"directory":"<serve cwd>"},...}}` |

- 鉴权为 HTTP Basic，用户名固定 `opencode`，密码每次启动随机、必须从 stdout 解析。
- `/api/info` 与新建 session 的 `location.directory` 都是 serve 进程的 cwd，说明**启动 serve 时设置 `cmd.Dir` 能把会话绑定到项目目录**。
- 是否支持「创建 session 时单独指定 directory」未验证。
- `GET /api/event` 的事件结构、权限请求事件形态、reply 之后的恢复行为**本轮未抓取真实样本，标记未验证**。

### 3.5 未验证项

1. `POST /api/session/{id}/permission/{reqID}/reply` 的真实请求/响应体与 `once`/`reject` 后会话行为。
2. `GET /api/event` 的事件类型与 permission 事件字段。
3. `POST /api/session/{id}/interrupt` 是否立即停止工具子进程（还是只停止模型循环）。
4. 模型请求失败（无凭据、限流、网络错误）时的 JSONL 与退出码。
5. `--session` 恢复后的上下文行为。
6. 多会话并发、serve 单实例是否支持多项目目录。

---

## 4. Runtime 集成缺口

### 4.1 Worker 侧缺口（全部）

| 能力 | 现状 |
|---|---|
| 配置加载 | 无；只有示例 JSON |
| 凭据落盘 / ACL | 无 |
| 单实例锁 | 无 |
| Hub 客户端 | 无 |
| 配对 | 无 |
| 心跳 / 续租 | 无 |
| Claim 循环 | 无 |
| 执行循环 | 无 |
| 路径 / Git 验证 | 无 |
| OpenCode 进程启动 | 无（仅自检 version/models） |
| JSONL 解析 | 无 |
| 上报 | 无 |
| 产物采集 | 无 |
| 取消 / 超时 | 无 |
| 进程树 | 无 |
| 崩溃恢复 | 无 |

### 4.2 Hub 侧缺口（Runtime 相关）

1. **Worker 无法创建 Approval**：`CreateApproval` 只在控制台路由 `/projects/{p}/tasks/{t}/executions/{e}/approvals` 暴露，无 Worker Bearer + Claim Token 版本。
2. **没有 reply-confirm 写入**：`task_approvals.delivered_at` / `reply_confirmed_at` / `reply_status` 只在读取 DTO 出现，代码没有写这些列的接口（A2-5-6 未实现确认链路）。
3. **Heartbeat 不续租、不下发取消**：Worker 只能靠 `/renew` 轮询发现取消/失租。
4. **没有 `opencode-config` 端点**：`docs/agent-design.md` 9.4 设计的模板获取/上报未实现。
5. **Commands API 固定 `approval_id=NULL`、`decision='allowed'`**：无法记录「被拒绝/未执行」或关联真实审批（详见第 6 节）。
6. **没有项目级执行互斥**：同一项目可被多个任务同时 Claim（不同 execution），Hub 不阻止同一 Git 工作区并发写。

---

## 5. Logs / Steps / Commands / Artifact 映射方案

### 5.1 事件映射（建议）

| OpenCode 事件 | Hub 上报 | 说明 |
|---|---|---|
| `step_start` | `POST /steps`：`step_index++`、`step_name="agent-step-<n>"`、`status=running` | 每次 step_start 建/推进一个 step |
| `text` | `POST /logs`：`level=info`、`content=part.text` | 逐条，>8192 字符截断并标记 |
| `tool_use`（`tool=shell`/`bash`） | `POST /commands`：`tool=shell`、`command=input.command`、`output_excerpt=output/error`、`exit_code=metadata.exit` | 仅当工具实际被允许执行时记录 |
| `tool_use`（`tool=edit`/`write`） | `POST /commands`：`tool=edit/write`、`command` 用**项目相对路径** | 不能上报绝对路径 |
| `tool_use` 权限拒绝 | 不记录为 `allowed`；应记录 `decision=not_executed`（当前 API 不支持） | 需要 API 扩展 |
| `step_finish` | `POST /steps`：当前 step `completed`（`reason=stop`）或 `failed`（其他 reason） | 累计 cost/tokens 写日志/结果摘要 |
| 未知 type | `POST /logs`：`level=debug`，保留原文截断 | 不 panic |
| stderr 行 | `POST /logs`：`level=error` | 单独 goroutine |
| 进程退出 | `execution/complete` 或 `fail` | 退出码 0 不等于任务成功（见 3.3） |

### 5.2 必须区分的四类信息

1. **模型文本**：`text` 事件，只作为日志；不能当作命令执行证据。
2. **工具请求**：`tool_use.state.input`；记录命令参数，但要注意 `write/edit` 的绝对路径。
3. **工具实际结果**：`state.status` / `state.metadata.metadata.exit` / `state.output` / `state.error`；只有这里能证明命令是否执行、退出码多少。
4. **权限拒绝 / Runtime 错误**：`state.status=error`、stderr、进程启动失败；不能写成 `allowed`。

### 5.3 与现有 API 的限制

A2-8 `RecordWorkerCommand`（`internal/execution/worker_report.go`）固定：

```sql
working_directory = ''
approval_id = NULL
decision = 'allowed'
```

- `tool` 长度 ≤50；`command` 非空 ≤4096；`output_excerpt` ≤8192；`exit_code` 空或 -1..255。
- 同 `client_event_id` 幂等；不允许 Worker 指定 `approval_id/decision/working_directory`（严格 JSON 会 400）。
- **因此当前 Worker 无法如实上报「权限被拒绝、命令未执行」**，也无法把命令与 Approval 关联。

A2-9 Artifact 上传：multipart，单文件 16 MiB，声明 sha256/size，Hub 实算校验；适合 `git_diff`、`test_result`、`final_report`、`cancelled_snapshot`。

### 5.4 建议的 API 扩展（未来阶段，不在本阶段实施）

1. 扩展 Worker Commands 上报：新增可选 `decision`（只允许 `approved|denied|not_executed|auto_rejected`）与 `approval_id`；服务端校验 approval 属于同一 execution 且状态匹配，拒绝自报 `allowed` 绕过审批。
2. 或新增独立 `POST /worker/executions/{id}/tool-events`，保留旧 commands 接口不变。
3. Worker 侧必须把 `input.path` 转为项目相对路径；无法转换时只上报 basename 或 `<outside-root>`，绝不带盘符/用户名。

---

## 6. Approval 与权限控制方案

### 6.1 现有 Approval 能力（真实）

| 能力 | 位置 | 事实 |
|---|---|---|
| 创建 | `internal/execution/execution_approvals.go` `CreateApproval` | 需要 project/task/execution scope；项目必须 active、execution 必须 active；`source=opencode_permission` 可用；`external_request_id` 唯一幂等 |
| 查询 | `ListApprovals` / `GetApproval` | 控制台路由 |
| 长轮询 | `WaitApproval` | 默认 25s，最大 60s；需循环等待 |
| 决策 | `DecideApproval` | 只接受 approved/rejected；幂等首写胜出 |
| 结束取消 | `endExecutionWithVerifier` | 结束 execution 时同事务取消 pending 审批 |
| 交付确认 | Schema 有 `delivered_at` / `reply_confirmed_at` / `reply_status` | **无写入代码** |
| Worker 认证 | 无 | 所有 Approval 路由是控制台路径，无 Bearer/Claim Token 校验 |

### 6.2 `run` 模式无法做审批

实测（3.2）：非交互 `run` 遇到 `ask` 直接拒绝，会话继续。**不存在「暂停等待人工批准」的通道**。因此：

- `pre_authorize` 模式只能依赖 `opencode.jsonc` 的 allow/deny；
- `--auto` 会把 `ask` 自动批准（实测），**不能作为默认策略**；`workers/windows/worker.example.json` 当前含 `"opencode_flags": ["--auto"]`，应删除/改写；
- 真实审批必须走 `opencode serve`。

### 6.3 interactive 审批闭环（设计，未实施）

```text
1. Worker 启动 opencode serve（cmd.Dir = 项目根），解析 stdout password
2. POST /api/session 创建会话
3. 订阅 GET /api/event（或轮询 session 权限接口）
4. POST /api/session/{id}/prompt 发任务
5. 收到 permission 请求（requestID）
6. Worker → Hub：创建 Approval（source=opencode_permission, external_request_id=requestID）
7. Hub 等待人工决策；Worker 长轮询 /wait（≤60s 一轮）
8. approved → reply "once"；rejected/expired/cancelled → reply "reject"
9. Worker → Hub：reply-confirm（once/reject）
10. 会话继续或拒绝；任务结束按步骤上报
```

必要前置（当前缺失）：

1. Worker 可用的 Approval 创建接口（Bearer + Claim Token，execution scope 从认证上下文推导）。
2. Worker 可用的 wait 接口（或允许现有控制台接口，但必须加 Worker 认证）。
3. reply-confirm 写入接口，写 `delivered_at` / `reply_confirmed_at` / `reply_status`。
4. `task_commands.approval_id` 与 `decision` 的上报能力。
5. `GET /api/event` 的 permission 事件形态与 `requestID` 抽取（未验证）。

**结论**：当前 Approval API **不能**支持真实 OpenCode 权限审批闭环；只能支持 `pre_authorize`。如果坚持 V1 只做 `pre_authorize`，必须显式拒绝 `interactive` 任务，而不是假装支持。

---

## 7. Windows 进程管理方案

### 7.1 现状

仓库内没有任何 Job Object、`taskkill`、进程组或子进程管理代码（仅 `workers/windows/main.go` 的 `exec.Command` 自检）。

### 7.2 建议

**首选：Job Object + `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`**

- 模块位置建议：`workers/windows/internal/proc`（Windows 专用，build tag）。
- 关键点：
  1. `CreateJobObject` + `SetInformationJobObject(KILL_ON_JOB_CLOSE)`；
  2. 子进程必须**在恢复运行前**加入 Job，否则可能先派生子进程；
  3. Go `os/exec` 不暴露主线程句柄，`CREATE_SUSPENDED` 后无法直接 `ResumeThread`。两种可行实现：
     - 用 `x/sys/windows.CreateProcess` 直接创建挂起进程 + 手工管道，Assign 后 `ResumeThread`；
     - 或 `exec.Cmd` 启动后立即 `AssignProcessToJobObject`，接受极短窗口（需实测是否会漏掉早期子进程）。
  4. 取消/超时：`TerminateJobObject` 或关闭 Job 句柄；Worker 崩溃时 OS 关闭句柄，`KILL_ON_JOB_CLOSE` 连带杀全部成员。
- 需要处理「Worker 本身已在 Job 中」的情况：Windows 8+ 支持嵌套 Job；若失败，使用 `CREATE_BREAKAWAY_FROM_JOB` 并回退到 `taskkill /T /F`。
- 落地前必须实测：OpenCode → shell → powershell/cmd/node 的孙进程全部消失。

**回退：`taskkill /T /F /PID`**

- 实现简单，但存在「枚举瞬间新进程」竞态；只能作为 A 失败时的临时方案，必须以「取消后无残留」实测为门槛。

### 7.3 取消后保留现场

- 先杀进程树，再采集 `git status --porcelain`、`git diff` 作为 `cancelled_snapshot` 产物；
- 不做 `git reset` / `checkout` / `clean`；用户文件保持取消瞬间状态；
- 已有日志、步骤、命令、产物保留；租约丢失时不上报（避免污染新轮次）。

---

## 8. 取消、超时、Lease 处理方案

### 8.1 Hub 事实

- `cancel_requested` 只能在 `/renew` 时发现（`WorkerRenewLease` 返回 409 `cancel_requested`）。
- Heartbeat **不续租、不下发取消列表**。
- 租约过期后 Hub 可回收 execution；旧 Worker 的后续上报返回 409。
- `Release` / `Complete` / `Fail` 会结束 execution 并取消 pending 审批。

### 8.2 Worker 设计建议

```text
主循环（capacity=1）：
  claim →
  verify path/git →
  start →
  启动 renew goroutine（建议 10–30s 一次，远小于 lease 300s）：
    200 → 继续
    409 cancel_requested → 杀 Job → 采现场 → complete(cancelled)
    409 lease_expired / execution_ended / not_lease_holder → 杀 Job → 清队列 → 不上报
  启动 OpenCode（Job Object）→ 流式解析 → 上报
  超时（task_timeout）→ 杀 Job → fail(timeout)
  Ctrl+C → 杀 Job → release → 退出
  正常退出 → 采 git/test → 上传 artifacts → complete/fail
每次上报 409 execution 类 → 止血：杀进程、清该 execution 队列、丢弃 claim_token
```

- 续租 goroutine 与执行 goroutine 共享取消信号；取消时先 `TerminateJobObject`，再 `Wait`。
- Worker 崩溃：Job handle 关闭 → 子进程死亡；Hub 租约到期回收。
- 本地待上报队列按 `execution_id` 分文件；启动补发时遇到 409 直接丢弃。
- 绝不把 `claim_token` 写入本地日志/队列文件（只在内存与请求头）。

---

## 9. 项目文件安全方案

### 9.1 现状

- Hub 侧 `internal/security/path.go` 有 `PathChecker`、`Rel` 包含判定、UNC/设备前缀拒绝、symlink 解析。
- A2-9 新增 `internal/security/realpath_{windows,other}.go`，Windows 用 `GetFinalPathNameByHandle` 解析 junction/symlink；artifacts 根启动校验使用它。
- Hub 项目登记只做**词法白名单**（`project.Service` 明确不访问文件系统、不执行 git）。
- **Worker 侧没有路径/Git 验证代码**，目前无法阻止项目目录逃逸或非 Git 目录执行。

### 9.2 建议（A2-10 必须实现）

按 `docs/agent-design.md` 7.1：

1. 拒绝 `..`、UNC、`\\?\`/`\\.\`；
2. 必须绝对路径；
3. 目标与本地允许根分别用真实路径解析（可复用 `security.ResolveRealPath`）；
4. `filepath.Rel` 双向包含判定；跨卷/UNC 报错即拒绝；
5. 目录必须存在且是目录；
6. `git rev-parse --is-inside-work-tree` 必须 `true`；
7. `git rev-parse --show-toplevel` 必须等于根目录；
8. worktree 用 `--git-dir` 含 `/worktrees/` 识别，不靠 `.git` 是否目录；
9. 项目根不得是本平台仓库/工作目录（防止 Agent 改自己）。

### 9.3 安全边界声明

`allowed_roots` 是**应用层路径授权**，不是 Windows OS 沙箱。OpenCode 的 `permissions`、Worker 的路径校验、Hub 的白名单都只能降低风险：

- 拥有同权限的本机进程仍可修改 junction/项目文件；
- OpenCode 可执行 shell，shell 是否能访问根外取决于 OpenCode 权限规则与用户权限，**不是 OS 级隔离**；
- 不得在文档或 UI 宣称「已实现操作系统级文件隔离」。

---

## 10. Worker 并发策略

### 10.1 现状

- Hub 不限制同一 Worker 同时持有多条 active execution：`Claim` 只按任务状态占位，不检查 `agents.current_task_id` 是否已有值。
- 同一任务不会重复 Claim（条件 UPDATE + 唯一索引）。
- 同一 Git 工作区可被多个任务（不同 task/execution）同时修改，Hub 不阻止。

### 10.2 建议

1. **V1 capacity = 1**：单 Worker 进程顺序执行，执行期间不再 Claim。
2. 单实例锁：命名 Mutex（`Global\ai-agent-platform-worker-<agent_name>`），防止同一 `agent_name` 启动两个进程抢任务。
3. 每项目单 Worker：一个 Worker 同一时刻只绑定一个项目根；要并行就多开 Worker（不同 allowed_roots/项目）。
4. 本地 `state.json` 记录 `execution_id` / `project_root` / PID / 开始时间；启动时若发现遗留状态，先清理/补报再 Claim。
5. 不建议在 A2-10 引入多任务并发；正确性优先于吞吐。
6. 若未来要并发，Hub 必须先加「同一 agent 的 active execution 上限」与「同一项目互斥」约束，否则 Worker 侧锁无法覆盖多机/多进程。

---

## 11. 模型凭据管理方案

- OpenCode 自己管理模型凭据（`opencode auth` / 本地配置）；Worker **不读取、不复制、不上传** API Key。
- `worker.example.json` 不含 Key；`default_model` 只是名称。
- Hub 的 Task / Project / Logs / Commands / Artifacts / Approval 字段不得出现 Key；Prompt 中不得要求模型输出 Key。
- Worker 日志与上报前必须脱敏：`sk-`、Bearer、API Key 赋值、`agent_`/`ct_`/`enr_`/`mcp_`、`.env` 行；现有 `security.Redact` 可复用，但 Worker 侧仍需在**入库前**执行。
- 子进程环境变量：默认继承会带入用户环境；A2-10 应最小化注入，不主动传递任何平台密钥；不打印 env。
- 实际使用模型：JSONL 不返回 model；Hub 的 `task_executions.model` 是领取时的任务配置快照，不是 OpenCode 实际模型。若必须记录实际模型，需要 OpenCode 提供字段（当前未验证），不要伪造。

---

## 12. A2-10 子阶段划分（建议）

| 子阶段 | 内容 | 独立验收 |
|---|---|---|
| **A2-10-2 Hub Client 基础** | 配置、凭据（ACL）、单实例锁、配对、Token 加载、心跳、Claim/Start/Renew/Complete/Fail/Release、409 处理、本地状态/待上报骨架 | 对本地 Hub 完成 pairing → claim → renew → release；错误 Token/禁用/失租返回 401/409；无 OpenCode |
| **A2-10-3 路径/Git 验证 + 进程树** | Worker 侧 allowed_roots 求交、真实路径解析、Rel 判定、Git worktree 验证；Job Object 进程树、超时、取消、cancelled_snapshot；tree-kill 实测 | 非 Git/越界/junction 拒绝；取消后无孙进程；Ctrl+C 清理 |
| **A2-10-4 pre_authorize Runner** | `opencode run --format json`（cmd.Dir、model），JSONL 解析、logs/steps/commands 映射、stderr、cost/tokens、结果摘要；权限配置模板获取/写入（若 Hub 端点补齐） | 用一次性 Git 仓库跑单文件任务；日志实时、命令与真实退出码一致；工具失败不被当成成功 |
| **A2-10-5 产物与终态** | git status/diff/HEAD、is_worktree、test_command 原值执行、artifact 上传（幂等）、complete/fail/release、脱敏与待上报补发 | diff 与 `git diff` 一致；终态正确；重复上报幂等；取消快照保留 |
| **A2-10-6 interactive + 审批桥（条件）** | serve 启动/密码解析、session、事件订阅、permission → Hub Approval → wait → reply → reply-confirm；Worker 审批 API 与 commands 审批关联 | serve 权限请求闭环；拒绝不执行；失租后不再 reply |
| **A2-10-7 加固与恢复** | 崩溃/重启恢复、残留进程、网络中断、租约回收、并发限制、E2E、文档 | 强杀 Worker 后租约回收；旧轮次上报 409 止血；全量 Race/Stress |

> A2-10-6 依赖 Hub Approval API 扩展；如果暂不扩展，A2-10 V1 应只声明 `pre_authorize`，并对 `approval_mode=interactive` 的任务明确返回不支持，而不是静默降级为 `--auto`。

---

## 13. 未来实施文件清单（建议）

**Worker 新增**

```text
workers/windows/main.go                     # 装配：配置/锁/凭据/循环
workers/windows/config.go                   # 配置加载与校验
workers/windows/internal/credentials/       # 凭据 ACL、原子读写
workers/windows/internal/client/            # Hub HTTP：auth/claim/heartbeat/renew/reports/approvals
workers/windows/internal/verify/            # 路径 + Git 工作区验证
workers/windows/internal/opencode/run.go     # pre_authorize
workers/windows/internal/opencode/serve.go   # interactive（条件）
workers/windows/internal/opencode/parse.go   # JSONL 事件
workers/windows/internal/opencode/permissions.go
workers/windows/internal/proc/               # Job Object / 进程树（Windows）
workers/windows/internal/collect/            # git status/diff/HEAD/test
workers/windows/internal/redact/             # 上报前脱敏
workers/windows/internal/report/             # 批量队列、待上报落盘、失租清理
workers/windows/internal/state/              # 单实例与执行状态
workers/windows/*_test.go
```

**Hub 未来可能需要（A2-10-6 前）**

```text
internal/httpapi/worker_approvals.go         # Worker Bearer + Claim Token 的 create/wait/reply-confirm
internal/execution/execution_approvals.go    # reply-confirm 写入、worker 作用域方法
internal/httpapi/server.go                   # 注册新路由
```

**本阶段不修改任何上述文件。**

---

## 14. 测试计划（未来）

### 14.1 单元测试

- JSONL 解析：真实样本（text/tool_use completed/tool_use error/step_start/step_finish/unknown/malformed/超长行）。
- 命令映射：shell/edit/write、exit code、错误输出、绝对路径转相对、截断。
- 路径验证：`..`、UNC、设备前缀、junction、worktree、非 Git、根目录替换。
- 凭据：损坏/权限/原子替换；401 不自动重配对。
- 409 止血：execution_ended/lease_expired/not_lease_holder → 清队列、不再 reply。
- 进程树：Helper 进程派生孙进程，取消后 PID 全部消失。

### 14.2 集成测试（本地）

- 用 `httptest`/本地 Hub 模拟配对、claim、renew、上报、409。
- 一次性 Git 仓库 + 真实 `opencode run`：单文件任务 → logs/steps/commands/artifacts、diff 一致、review。
- 非 Git 目录 → failed，不启动子进程。
- Ctrl+C → 子进程树无残留 → release；控制台取消 → cancelled + snapshot。
- 强杀 Worker → 租约回收 → 重新领取；旧 execution 上报 409。
- serve 模式（如实施）：权限请求 → Hub 审批 → reply once/reject → 会话继续/拒绝；失租后不 reply。

### 14.3 回归/CI

- `go test ./...`、`go vet ./...`、`go build ./...`、gofmt、`git diff --check`。
- GitHub Actions Race Detector + execution/database `-race -count=5`。
- Worker 端新增包必须有测试；不允许只靠人工 smoke 作为验收。

---

## 15. 已知风险与未解决问题

| # | 问题 | 影响 | 状态 |
|---|---|---|---|
| 1 | Worker 端完全未实现 | A2-10 工作量主要在这里 | 事实 |
| 2 | `run` 退出码 0 不代表任务成功 | 若只看 exit code 会把失败当成功 | 实测 |
| 3 | `ask` 在 run 下自动拒绝 | 无法做执行中审批 | 实测 |
| 4 | `--auto` 会批准 `ask` | 示例配置含 `--auto`，等于绕过审批 | 实测，需改配置 |
| 5 | serve `--standalone` 被拒绝 | 旧文档/配置写法不可用 | 实测 |
| 6 | serve permission/event 全链路未抓真实样本 | interactive 可行性未最终确认 | 未验证 |
| 7 | Hub 无 Worker Approval API、无 reply-confirm 写入 | 真实审批闭环无法实现 | 代码事实 |
| 8 | Heartbeat 不续租、不下发 cancel | 必须靠 `/renew` 轮询 | 代码事实 |
| 9 | Hub 无项目/Worker 并发互斥 | 同一 Git 工作区可能被并发修改 | 代码事实 |
| 10 | Worker 无路径/Git 验证 | 项目目录逃逸、非 Git 执行 | 待实现 |
| 11 | Job Object 与 Go `exec` 主线程句柄 | 实现需直接 CreateProcess 或接受窗口 | 待实测 |
| 12 | allowed_roots 不是 OS 沙箱 | 不能宣称系统级隔离 | 设计事实 |
| 13 | `edit/write` 的 `input.path` 是绝对路径 | 直接上报会泄露用户名/目录 | 实测 |
| 14 | Commands API 固定 allowed/NULL approval | 无法记录拒绝/审批关联 | 代码事实 |
| 15 | 实际使用模型不在 JSONL | 只能记录请求模型快照 | 实测 |
| 16 | 模型错误/限流时的 JSONL 未验证 | 错误分类可能不准 | 未验证 |
| 17 | 旧设计文档的 `/worker/policy`、`opencode-config` 未实现 | Worker 不能按旧文档直接开发 | 代码事实 |

---

## 16. 重点架构问题逐项回答

1. **当前 Worker 是否具备接入 Runtime 的基础？**
   **不具备。** 只有 `selfCheck()`；无 Hub 客户端、无 Claim、无进程管理、无解析器。

2. **是否建议 `opencode run` 作为第一版执行引擎？**
   **建议。** JSONL 可用、`cmd.Dir` 已验证、流式已验证、`--session` 可恢复；但必须解析工具事件判断成功，不能看退出码；权限只支持 `pre_authorize` allow/deny。

3. **是否需要 OpenCode Server？**
   **V1 不需要；interactive 审批必须需要。** `run` 无法暂停等待审批（实测 ask 自动拒绝）。serve 的 Basic Auth、`/api/info`、`/api/permission/request`、`/api/session` 已实测可用；事件与 reply 全链路未抓样本。

4. **JSONL 能否可靠映射 Logs/Steps/Commands？**
   **可以**，事件类型稳定（step_start/text/tool_use/step_finish）。但 tool 的 `state.status` 对 exit≠0 仍可能是 completed，必须读 `metadata.metadata.exit`；权限拒绝是 `status=error` + `state.error`，不能写成 `allowed`。

5. **当前 Approval API 能否支持真实 OpenCode 审批？**
   **不能。** 只有控制台创建/查询/等待/决策；无 Worker Bearer + Claim Token 创建、无 reply-confirm 写入、Commands 固定 allowed/NULL。

6. **CLI 无法暂停权限请求时怎么办？**
   V1 只做 `pre_authorize`：用 `opencode.jsonc` 显式 allow/deny，`ask` 视为拒绝；禁止把 `--auto` 作为默认；`interactive` 任务明确返回不支持。要做真实审批则必须引入 serve + Hub Approval API 扩展。

7. **Job Object 放在哪个模块？**
   `workers/windows/internal/proc`（Windows build tag），封装 Job 创建、挂起启动、Assign、Resume、Terminate、Wait；Opencode runner 只依赖该接口。

8. **如何防止一个 Worker 同时修改同一 Git 工作区？**
   V1 capacity=1 + 单实例锁 + 执行期间不 Claim + 本地记录 project root；同一项目只允许一个 Worker 实例。跨 Worker 的项目互斥需要 Hub 侧约束（当前没有）。

9. **取消时如何保证不留子进程？**
   Job Object + `KILL_ON_JOB_CLOSE` + `TerminateJobObject`；Worker 崩溃时句柄关闭也会连带杀；回退 `taskkill /T /F` 必须实测无残留。

10. **如何确保模型凭据只在 Worker 本地？**
    OpenCode 自己管理凭据；Worker 不读取/复制/上传；Hub 模型字段只有名称；Prompt/日志/命令/产物禁止 Key；上报前脱敏。

11. **Worker 崩溃、Hub 断开、Lease 失效时如何保持一致？**
    Worker 崩溃：Job 杀子进程，Hub 租约到期回收；Hub 断开：Worker 重试续租/上报，超时后停止并止血；Lease 失效：409 → 杀进程、清队列、丢弃 claim_token、不上报。所有请求带 `execution_id`，旧轮次不会污染新轮次。

12. **A2-10 应拆成哪些子阶段？**
    见第 12 节：Hub Client 基础 → 路径/Git + 进程树 → pre_authorize Runner → 产物/终态 → interactive 审批（条件）→ 加固恢复。

---

## 17. 审计结论

1. **基线正确**：`main` / `c23abb0` / 工作区 CLEAN。
2. **Worker 只有自检骨架**，A2-6/A2-7/A2-8/A2-9 的 Hub API 已就绪，但 Worker 端没有客户端。
3. **OpenCode CLI v2.2.5 可用**：run JSONL、流式、cmd.Dir、--session、serve Basic Auth 均本机实测；权限暂停只能靠 serve，run 下 `ask` 自动拒绝，`--auto` 会绕过审批。
4. **Approval 闭环当前不具备**：Hub 缺 Worker 审批接口与 reply-confirm 写入，Commands API 无法表达拒绝/审批关联。
5. **建议 A2-10 V1 只做 pre_authorize**，先完成 Hub Client、路径/Git 验证、Job Object、JSONL 映射、产物与终态；interactive 审批作为独立子阶段，先补 Hub API。
6. **本阶段未修改任何代码/SQL/Migration/配置/已有文档，未提交、未推送。** 新增文件仅本报告。
