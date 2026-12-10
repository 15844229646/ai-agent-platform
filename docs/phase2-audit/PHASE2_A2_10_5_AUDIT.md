# 第二阶段 A2-10-5 执行结果管理：开始前审计

> 审计日期：2026-12-10
> 审计基线：`24b8172e1623a78c2135282db260d3624b806779`（A2-10-4 报告提交）
> 审计方式：只读代码与迁移文件，未修改任何代码。
> 结论先行：Hub 现有上报契约足以承载 Logs / Steps / Commands / Artifacts，但存在四处必须由 Worker 侧补偿的能力缺口：步骤无幂等键、命令无审批语义、产物无分片、执行结果无汇总端点。

## 1. Hub API 真实契约

### 1.1 认证与作用域

所有 Worker 上报接口要求：

```text
Authorization: Bearer <worker_token>
X-Execution-Claim-Token: <claim_token>
```

路由注册见 `internal/httpapi/server.go`：

```text
POST /api/v1/worker/executions/{executionID}/logs
POST /api/v1/worker/executions/{executionID}/steps
POST /api/v1/worker/executions/{executionID}/commands
POST /api/v1/worker/executions/{executionID}/artifacts
```

每个请求在 `execution.VerifyWorkerExecutionScopeTx` 内校验 Agent 归属、Execution 归属、Claim Token 哈希、租约与 Execution 是否仍 active。Claim Token 只从请求头读取，不入 URL、不入库明文。

### 1.2 Logs

请求：

```json
{
  "logs": [
    {
      "client_event_id": "evt-0001",
      "level": "info",
      "content": "...",
      "created_at": "2026-12-09T04:00:00.000Z"
    }
  ]
}
```

响应：

```json
{ "accepted": 1, "ignored": 0, "first_seq": 12, "last_seq": 12 }
```

真实限制（`internal/execution/worker_report.go`）：

| 项 | 值 |
|---|---|
| 单批日志条数 | 1–100 |
| `client_event_id` | 必填，≤100 字符，同一 execution 内唯一 |
| `level` | `debug` / `info` / `warn` / `error` |
| `content` | 非空，≤8192 字符（runes） |
| `created_at` | 可选，RFC3339；缺省用服务端时间 |
| `seq` | 服务端 `MAX(seq)+1` 生成，Worker 不能指定 |
| `source` | 固定 `worker` |

幂等：同 `client_event_id` 且 level + Redact 后 content 相同 → `ignored+1`；内容不同 → `409 idempotency_conflict`。整个批次在一个写事务内完成，任一条失败整批回滚。

### 1.3 Steps

请求：

```json
{
  "step_index": 1,
  "step_name": "opencode_step_1",
  "status": "running",
  "result": ""
}
```

响应：

```json
{ "step_index": 1, "status": "running", "created": true,
  "started_at": "...", "finished_at": null }
```

真实限制：

| 项 | 值 |
|---|---|
| `step_index` | 1–10000；0 保留给 Hub 的 claimed 步骤 |
| `status` | `pending` / `running` / `completed` / `failed` / `skipped` |
| `step_name` | 非空，≤200 字符；创建后不可修改 |
| `result` | ≤8192 字符 |
| 状态推进 | pending → running → 终态，禁止回退 |
| 终态之后 | 任何更新返回 `409 invalid_transition` |

关键发现：**Steps 没有 client_event_id**。幂等键是 `(execution_id, step_index)`，同一索引重复上报是 upsert。重复的 `step_start` 若被映射成两个不同 `step_index`，Hub 会产生两条 Step；因此去重必须发生在 Worker 侧。

### 1.4 Commands

请求：

```json
{
  "client_event_id": "cmd-0001",
  "tool": "shell",
  "command": "go test ./...",
  "output_excerpt": "...",
  "exit_code": 0,
  "started_at": "...",
  "finished_at": "..."
}
```

响应：

```json
{ "command_seq": 1, "created": true }
```

真实限制：

| 项 | 值 |
|---|---|
| `client_event_id` | 必填，≤100 字符，同一 execution 内唯一 |
| `tool` | 非空，≤50 字符 |
| `command` | 非空，≤4096 字符 |
| `output_excerpt` | ≤8192 字符 |
| `exit_code` | 可空，-1–255 |
| `started_at` / `finished_at` | RFC3339，finish 不得早于 start |

服务端固定写入：`working_directory = ''`、`approval_id = NULL`、`decision = 'allowed'`。文档明确：`allowed` 只表示“已记录写入”，**不代表审批通过**。请求体出现 `decision` / `approval_id` / `working_directory` / `command_seq` 会被严格解码拒绝。

关键发现：Commands 表能表达真实退出码，但无法表达“等待审批 / 被拒绝”的语义；本阶段按既定约束不伪造审批状态，只上报真实执行的 shell 命令。

### 1.5 Artifacts

上传为 multipart/form-data，字段必须出现在 file part 之前：

```text
artifact_id    UUIDv7，规范小写
artifact_type  git_diff | changed_files | test_result | final_report |
               git_status | head_commit | cancelled_snapshot
sha256         64 位十六进制，小写
size_bytes     十进制整数
metadata       JSON 对象，≤16 KiB
file           最后一部分，二进制
```

响应：

```json
{
  "artifact_id": "...",
  "execution_id": "...",
  "artifact_type": "git_diff",
  "status": "ready",
  "size_bytes": 1234,
  "sha256": "...",
  "duplicate": false,
  "ready_at": "...",
  "created_at": "..."
}
```

真实限制（`internal/execution/artifact.go`）：

| 项 | 值 |
|---|---|
| 单文件 | 16 MiB |
| 单请求体 | 20 MiB |
| metadata | 16 KiB |
| 单 Execution 数量 | 20 |
| 单 Execution 总容量 | 64 MiB |
| Hub 全局容量 | 2 GiB |
| 上传中记录超时 | 5 分钟 |

流程：写事务 #1 授权/限额/占位 `uploading` → 事务外流式写临时文件并计算 SHA-256 → 写事务 #2 再次授权并置 `ready`。声明 size 或 sha256 与实际不符 → `409 conflict (checksum_mismatch)`。同 id、同类型、同 sha256、同 size 的重传 → `200 duplicate=true`。上传中断的记录由 Hub 启动清理转为 `failed`，不会自动变 `ready`。

关键发现：**没有分片上传，也没有断点续传**。重试必须整文件重传；失败后本地记录必须保留，不能删除用户文件。

### 1.6 Execution 终态与查询

- `POST /worker/executions/{id}/complete`：`result_summary` ≤8000 字符，服务端 Redact。
- `POST /worker/executions/{id}/fail`：`error_code` 非空 ≤100，`error_message` ≤4000，服务端 Redact。
- 查询侧已有 `GET /projects/{id}/tasks/{taskID}/executions/{executionID}/{steps|logs|commands|artifacts}` 与 `.../artifacts/{artifactID}/download`。
- **没有“结果汇总”写入端点**。可表达的字段只有 `result_summary`、`error_code`、`error_message`，无法逐项保存 RuntimeOutcome、ProcessExitCode、ToolFailures 等结构化字段。

## 2. Worker 现状审计

### 2.1 client_event_id

- `workers/windows/internal/client` 目前没有 logs / steps / commands / artifacts 方法，只有 Claim / Start / Renew / Complete / Fail / Release / Heartbeat。
- `client_event_id` 目前没有任何 Worker 侧生成器。
- Hub 只要求 ≤100 字符且同 execution 唯一；`<executionID>-<seq>` 为 36 + 1 + 数字，满足要求。

结论：需要新增上报方法与稳定生成器；生成器必须由本地单调 Sequence 驱动，不能每次随机生成（否则重试会变成新记录）。

### 2.2 网络失败与重试

- `client.do` 已把传输错误分类为 `ErrTimeout` / `ErrNetwork`，把 HTTP 状态映射为 `ErrUnauthorized` / `ErrForbidden` / `ErrNotFound` / `ErrConflict` / `ErrRequest` / `ErrServer`，并保留 `APIError.Code`。
- Claim 明确不自动重试（结果未知）；Start/Renew/Complete/Fail/Release 也没有重试包装。

结论：日志/步骤/命令上报可安全重试（都有幂等或 upsert 语义）；Complete/Fail 不在本阶段自动调用；Artifact 重传依赖 id + sha256 幂等。

### 2.3 重启恢复

- `execstate` 只保存 WorkerID / ExecutionID / TaskID / ProjectRoot / Phase / 时间戳 / RuntimePID，不保存事件。
- 没有任何待上报队列，Worker 崩溃即丢失尚未发送的过程数据。

结论：必须新增独立持久化 Result Store；不能依赖内存 channel。

### 2.4 Claim Token 持久化

- `execstate.Snapshot` 没有 ClaimToken 字段，注释明确“Claim Token 永不落盘”。
- 现有 UI/日志没有打印 Token。

结论：Result Store 同样禁止持久化 Claim Token 与 Worker Token。上传所需 Token 只能来自运行时注入，崩溃恢复后无法上传旧 Execution 的事件（这是安全约束的直接后果，本阶段明确记录为限制，不做绕过）。

### 2.5 Artifact 分片与大小

- Hub 无分片；单文件 16 MiB。
- Worker 目前没有任何 Artifact 采集逻辑。

结论：Worker 必须先本地计算 SHA256、检查大小、再上传；超过 16 MiB 的文件拒绝上传并保留本地错误记录。

### 2.6 批量上报

- Logs 支持 1–100 条/批。
- Steps 与 Commands 均为单条接口。
- Artifact 单文件单请求。

结论：Logs 做有界批处理；Steps/Commands 顺序单发；不并发打同一 Execution 的 Steps（避免乱序违反状态机）。

### 2.7 Runner 事件上下文

`opencode.Event` 已包含：EventID、ExecutionID、TaskID、Sequence（Runner 内单调）、Type、Timestamp、SessionID、RawType、Payload、RawPayload。

`opencode.Result` 已包含：State、Outcome、ProcessExitCode、ToolFailures、PermissionDenied、RuntimeErrors、ParseErrors、OutputLimit、OpenCodeVersion、ErrorCode、ErrorMessage、StartedAt、EndedAt。

结论：事件上下文足够映射；但 Runner 的 Sequence 与本地 Store 的 Sequence 是两套序号，必须分开保存，不能混用。

### 2.8 重复与乱序

- Runner 单次执行内 Sequence 单调，stdout/stderr 两个 reader 都会进入同一个 emitter，emitter 持锁分配序号，因此全局单调。
- `EventID = <executionID>-<sequence>`，单次执行内唯一。
- 但 EventID 不含执行轮次指纹以外的随机性；同一 Execution 重跑会复用相同 ID。Hub 的 Execution 本身不可重跑，因此可接受；本地 Store 仍需拒绝同一 Execution 内重复 EventID。

结论：Store 以 EventID 为主键做幂等；Steps 以 step_index 为幂等键；两者都要在写入侧去重。

## 3. 能力缺口与实现方案

| 缺口 | 影响 | 本阶段方案 |
|---|---|---|
| 无结果汇总端点 | 结构化结果无法完整上报 | 本地 `summary.json` 持久化，并把摘要作为 `final_report` Artifact 上传 |
| Steps 无幂等键 | 重复事件会造重复步骤 | Worker 侧按 step_index 去重，终态后的 409 `invalid_transition` 视为“已应用” |
| Commands 无审批语义 | 不能表达 denied / waiting | 只上报真实执行的 `shell` 工具；不写 decision / approval_id，不伪造状态 |
| Artifact 无分片 | 大文件不可续传 | 16 MiB 上限内整文件上传；失败保留本地记录；不自动删除用户文件 |
| Token 不落盘 | 崩溃后无法继续上报旧 Execution | 明确记录为限制：恢复后的事件保留在本地，需重新取得租约才能上传 |
| 无 Runtime 恢复 | Worker 崩溃后 OpenCode 进程可能已死 | 本阶段只恢复“待上报数据”，不重启 Runtime、不重跑任务 |
| 无 Git 基线 | 无法区分用户原有修改 | 执行前记录 status + 每文件 diff 哈希；执行后按文件分类 agent / preexisting / mixed |

## 4. 拟定模块边界

```text
opencode.Runner
    ↓ (Event channel，持续消费，不做网络 IO)
results.Collector          映射 + 本地持久化
    ↓
results.Store (JSONL + 状态日志，单写者/Execution)
    ↓
results.Uploader           异步、有界并发、指数退避
    ↓
client.Report* / client.UploadArtifact
    ↓
Hub API
```

- Runner 的 stdout/stderr 读取 goroutine 不执行任何 Hub 请求。
- Store 先落盘再返回，Uploader 只从 Store 取 pending。
- 上传成功必须收到 Hub 2xx 后才标记 `uploaded`；超时/5xx 保持 pending 并记录尝试次数。
- `uploading` 只是进程内租约；启动恢复时全部重置为 pending 并重新判定。
- 401/403 停止上传并报告认证错误；404/422/400 标记 `failed_permanent`；409 按错误码细分。

## 5. 审计结论

现有 Hub 契约不需要修改即可支撑本阶段全部目标。需要新增的只有 Worker 侧的采集、映射、持久化、重试与产物安全层；Hub API、数据库与迁移保持不动。
