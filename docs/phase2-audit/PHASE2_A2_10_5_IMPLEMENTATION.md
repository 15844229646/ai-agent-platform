# Phase 2-A2-10-5：Execution 结果管理与可靠上报实施报告

> 实施日期：2026-12-10
> 基线：`24b8172e1623a78c2135282db260d3624b806779`（A2-10-4 报告提交）
> 分支：`main`
> 本阶段不自动 Claim、不自动 Start/Complete/Fail Hub Execution、不实现 Approval、不修改 Hub API/DB/Migration。

---

## 1. 设计说明

新增包与职责：

```text
workers/windows/internal/results/
  model.go       事件、状态、Payload、统计、清理结果
  store.go       本地持久化、恢复、容量、状态日志压缩、清理
  collector.go   事件消费、日志/产物写入、Git 基线与结果汇总
  mapping/       Runtime Event → Logs / Steps / Commands（纯数据，无网络）
  git.go         只读 Git 命令、执行前基线、执行后分类
  artifacts.go   产物路径校验、SHA256、大小与元数据限制
  summary.go     本地结果汇总与 Hub 终态建议
  uploader.go    异步上报、批量日志、有界并发、指数退避、停止条件
  *_test.go      存储、映射、产物、Git、上传器、并发测试

workers/windows/internal/client/
  report.go      新增 Logs / Steps / Commands / Artifacts 上报方法
  client.go      抽出 newRequest / executeRequest，新增 multipart 复用路径
```

数据流（本阶段只提供组件，不接管 Runner 主循环）：

```text
opencode.Runner ──Event channel──▶ results.Collector ──▶ results.Store（先落盘）
                                                          │
                                                          ▼
                                                   results.Uploader（独立 goroutine）
                                                          │
                                                          ▼
                                            client.AppendLogs / UpsertStep /
                                            ReportCommand / UploadArtifact
```

边界约束：

- Collector 只写本地 Store，不做任何 Hub 网络请求。
- Runner 的 stdout/stderr 读取 goroutine 只把事件送入 channel；网络请求永远不在该 goroutine 内执行。
- Uploader 的 Claim Token 只保存在内存，不写 Store、不写 meta.json。
- 本地事件 `Sequence` 与 Hub `task_logs.seq` 是两套序号；上报时使用 `client_event_id` 而不是 seq。

---

## 2. 本地存储格式

每个 Execution 一个目录，目录名就是 Execution UUID：

```text
<result-root>/<execution-id>/
  meta.json         execution_id / task_id / worker_id / project_root / 时间戳（无凭据）
  events.jsonl      append-only 事件（含 Payload）
  status.jsonl      状态日志（uploaded / uploading / failed_permanent 等）
  artifacts/<id>.bin 产物本地副本
  summary.json      结果汇总（原子写入）
```

事件状态：

| 状态 | 含义 |
|---|---|
| `pending` | 尚未收到 Hub 成功响应 |
| `uploading` | 进程内上传租约，只在本进程有效 |
| `uploaded` | Hub 明确返回 2xx（含幂等 ignored / duplicate） |
| `failed_permanent` | Hub 明确拒绝（4xx 非冲突类），不再自动重试 |

`EventID = <execution-id>-<sequence>`，满足 Hub `client_event_id ≤100` 且同一 Execution 内唯一、重启稳定。

---

## 3. 恢复、容量与清理

恢复规则：

- 启动时重新读取 `events.jsonl`，坏行只记录警告并跳过，不中断启动。
- `status.jsonl` 只覆盖已知事件；未知 EventID 的状态行忽略。
- 任何 `uploading` 在 Open 时一律重置为 `pending`：进程崩溃时无法确认 Hub 是否已收到，重传依赖幂等键。
- 已 `uploaded` 与 `failed_permanent` 不会因重启回到待上传。

容量上限（单 Execution）：

| 项 | 默认值 |
|---|---|
| 事件条数 | 5000 |
| events.jsonl 字节 | 32 MiB |
| 产物本地副本 | 48 MiB |
| 本地保留 Execution 数 | 50 |

- 上限触发返回 `ErrStoreFull`，事件不落盘、不进内存，调用方可以看到失败。
- `status.jsonl` 在超过 `事件数×4+128` 行后压缩为只剩终态记录。
- 清理只删除同时满足以下条件的 Execution：
  1. 已写出 `summary.json`（说明执行已经结束）；
  2. 没有任何 `pending` / `uploading` 事件。
- `failed_permanent` 视为终态：Hub 已明确拒绝，重试不可能成功；删除时汇总里的失败计数仍然保留。这是“本地有界”和“未上报数据不删除”之间唯一可行的取舍，已在限制章节写明。
- `BeginExecution` 在达到执行数上限时会先尝试腾出一个位置；腾不出则返回 `ErrStoreFull`，不静默丢弃任何旧数据。

---

## 4. Runtime Event 映射

映射层只产生纯数据记录，不做网络 IO。

| Runtime Event | Hub 写入 | 说明 |
|---|---|---|
| `step_start` | `POST /steps`：`step_index++`、`opencode_step_<n>`、`running` | 未收到 `step_finish` 的下一个 step_start 会把上一步标记为 `failed/step_finish_missing` |
| `step_finish` | `POST /steps`：当前 step `completed` / `failed` | `reason=stop` 为 completed，其余按失败处理；重复 finish 只产生 warn 日志 |
| `text` | `POST /logs`：`info` | 脱敏 + 8192 runes 截断 |
| `stderr` | `POST /logs`：`warn` | 不进入 JSONL Parser |
| `error` | `POST /logs`：`error` | 保留错误文本或紧凑 Payload |
| `parse_error` | `POST /logs`：`error` | 带原始行预览（已脱敏） |
| `output_limit` | `POST /logs`：`error` | 明确记录输出上限 |
| `session_id` | `POST /logs`：`debug` | 只记录 session 标识 |
| `tool_use`（`shell` / `bash`） | `POST /commands` | 只在真实执行时记录；`exit_code` 取自 `state.metadata.metadata.exit` 或 `state.metadata.exit`；没有真实退出码时（例如权限拒绝）只记 warn 日志 |
| `tool_use`（其他工具） | `debug` 日志 | 不伪造 Command；只记录工具名与状态 |
| `tool_result` | 不重复记录 | 结果已包含在 tool_use 的 state 中 |
| `unknown` | `debug` 日志 | 未知类型安全降级 |

字段限制在 Worker 侧同样执行：日志 8192 runes、步骤名 200、步骤结果 8192、命令 4096、输出 8192、工具名 50、step_index 上限 10000。

不写 `decision` / `approval_id` / `working_directory` / `command_seq`；Hub 已把这些字段固定为“已记录”语义，Worker 不伪造审批结果。

---

## 5. Hub 客户端上报方法

`client/report.go` 新增：

```go
AppendLogs(ctx, executionID, claimToken, []LogEntry) (*LogsResult, error)
UpsertStep(ctx, executionID, claimToken, StepUpdate) (*StepResult, error)
ReportCommand(ctx, executionID, claimToken, CommandReport) (*CommandResult, error)
UploadArtifact(ctx, executionID, claimToken, ArtifactUpload, io.Reader) (*ArtifactResult, error)
```

- 全部路径使用现有 `executionPath`，带 `Authorization` 与 `X-Execution-Claim-Token`。
- 请求体只包含 Hub 允许的字段；空 `created_at` 直接省略。
- `UploadArtifact` 使用 multipart/form-data，字段顺序固定为 `artifact_id → artifact_type → sha256 → size_bytes → metadata → file`，满足 Hub“file 必须是最后一部分”的解析要求。
- 声明的 `size_bytes` 与实际写入字节数不一致时本地直接拒绝，不发请求。
- Hub 错误由 `executeRequest` 统一映射，新增 `APIError.Reason`（来自 `error.details.reason`），用于区分产物冲突的三种原因。

---

## 6. Uploader 策略

| 情况 | 处理 |
|---|---|
| 2xx | 标记 `uploaded` |
| 幂等重复（logs ignored、artifact duplicate） | 视为成功 |
| 401 / 403 | 停止该 Execution 的上报，返回 `ErrUploadAuth`；事件保持 pending |
| 409 `lease_expired` / `not_lease_holder` / `execution_ended` / `execution_not_found` | 停止上报，返回 `ErrUploadLeaseLost`；事件保留 |
| 409 `cancel_requested` | 停止上报 |
| 409 `invalid_transition`（Steps） | Hub 已处于终态，视为“已应用”，标记 uploaded |
| 409 `idempotency_conflict` | 永久失败：同一 client_event_id 内容不同，重试也不可能成功 |
| 409 `conflict` + artifact reason=`upload_in_progress` | 退避后整文件重传 |
| 409 `conflict` + artifact reason=`checksum_mismatch` / `artifact_conflict` | 永久失败 |
| 404 / 400 / 422 / 413 | 永久失败 |
| 5xx / 超时 / 连接中断 | 有上限指数退避（默认 5 次、500ms 起、30s 封顶） |
| 重试耗尽 | 事件回到 pending，返回 `ErrUploadRetryExhausted`，保留本地数据供下次再试 |

并发与顺序：

- 每个 Execution 一个上传循环，最多 `MaxConcurrentExecutions`（默认 2）个 Execution 同时上传。
- 同一 Execution 内严格串行：先处理最早 pending 事件的类别。
- Logs 可批量（默认 50 条/批，上限 100）；Steps / Commands / Artifacts 逐条上报。
- 只认领当前要处理的类别，避免一次失败把后续事件永久挂在 `uploading`（有回归测试）。

---

## 7. 产物安全策略

`ArtifactPolicy` 在读取文件前执行：

- 路径必须是项目内相对路径；拒绝绝对路径、`..`、空组件、`.git` 组件。
- 拒绝 symlink 指向项目外的文件；Windows junction / 目录链接通过 `ResolveRealPath` 解析真实路径后再次做 root containment 校验。
- 拒绝 Worker DataDir 内的文件。
- 拒绝凭据类文件名：`.env`、`.env.*`、`.npmrc`、`.netrc`、`credentials`、`id_rsa`、`id_ed25519`、`*.pem`、`*.key`、`*.pfx`、`*.p12`、`*.keystore`、`*.jks`、`*.kdbx`。
- 单文件上限 16 MiB；metadata 上限 16 KiB；单 Execution 最多 20 个产物、本地副本上限 48 MiB。
- 读取前后对比文件句柄与 `os.SameFile` / size / mtime；采集期间被替换返回 `ErrArtifactChanged`。
- SHA256 在本地计算并随请求发送；上传后与 Hub 返回值比对，不一致按永久失败处理，不猜测“可能已成功”。

产物类型限定为 Hub 支持的集合：`git_diff`、`changed_files`、`test_result`、`final_report`、`git_status`、`head_commit`、`cancelled_snapshot`。

不默认上传整个项目：只有 Git 元数据与调用方显式登记的文件会进入产物队列。

---

## 8. Git 基线与变化分类

`GitRunner` 固定 git 可执行文件，不经过 shell，只允许白名单子命令：

```text
status  diff  rev-parse  ls-files  log  show
```

- 禁止 `reset` / `clean` / `checkout` / `restore` / `stash` / `commit` / `push`，测试覆盖拒绝路径。
- 禁用终端交互（`GIT_TERMINAL_PROMPT=0`、`GCM_INTERACTIVE=never`），并设置 `GIT_OPTIONAL_LOCKS=0` 避免写锁。
- 状态读取使用 `status --porcelain=v1 -uall -z`：NUL 分隔避免非 ASCII 路径被转义，`-uall` 保证未跟踪目录展开到文件级；重命名的旧路径按协议跳过。
- 基线保存 HEAD、可读 status 文本、每个变化文件的 diff 哈希（未跟踪文件用内容哈希或 size 标记）。
- 执行后按文件分类：
  - `agent`：基线没有、现在有；
  - `preexisting`：基线有、现在哈希相同；
  - `mixed`：基线有、现在哈希不同（用户原有修改被 Agent 继续修改）；
  - `user_reverted`：基线有、现在消失。
- 没有基线时（例如恢复旧执行）所有变化标记 `mixed`，并明确声明“无法区分用户原有修改与 Agent 修改”。
- Git 只读操作，不自动提交、不推送、不回滚用户代码。

---

## 9. 结果汇总

`summary.json` 同时保存三个独立维度：

- `runtime_state`：Runner 生命周期（succeeded / failed / cancelled / timed_out）；
- `runtime_outcome`：OpenCode 业务结果（completed / tool_failed / permission_denied / runtime_error / process_error / cancelled / timed_out / output_limit）；
- `process_exit_code`：进程退出码。

其余字段：session、版本、开始/结束时间、耗时、工具失败数、权限拒绝数、运行时错误、解析错误、输出是否超限、产物数、已上传产物数、待上报事件数、上报失败数、Git 统计。

`hub_outcome_recommendation` 只是**建议**：

- `completed` → `review`；
- 其他结果 → `failed`；
- 本阶段不调用 Hub `complete` / `fail`，不写 `hub_outcome`。

Hub 没有结果汇总端点，因此 `summary.json` 同时作为 `final_report` 产物上传；上传失败不影响本地汇总。

---

## 10. 本地验证

在 Windows 开发机执行（CGO 关闭，与生产构建一致）：

```text
gofmt -l .                       → 无输出
go build ./...                   → 通过
go vet ./...                     → 通过
go test ./... -count=1           → 全部通过
git diff --check                 → 无输出
```

新增测试覆盖：

- Store：单调 Sequence、并发 Append、未知 Execution/Kind、坏行恢复、uploading→pending 恢复、uploaded/permanent 持久化、事件数/字节容量、写盘失败不保留内存事件、清理保留待上报执行、永久失败执行可清理。
- Mapping：步骤生命周期、缺失 step_finish、失败原因、脱敏与截断、bash/shell 真实命令、非 shell 工具不产生 Command、无真实退出码不产生 Command、截断 Payload、tool_result 不重复、step_index 上限。
- Artifacts：项目内文件采集与 SHA256、绝对路径/.. /.git/.env/密钥/DataDir 拒绝、symlink 逃逸拒绝、超限拒绝、metadata 超限拒绝。
- Git：只读白名单、基线记录用户修改、agent/mixed/preexisting 分类、无基线全 mixed、Unicode 路径、rename 解析。
- Uploader：日志批量上传、瞬时失败重试、401 停止、失租停止、404/422 永久失败、幂等冲突永久失败、终态步骤视为已应用、重试耗尽保留事件、产物上传与校验、Hub 校验和不一致、artifact upload_in_progress 重试、artifact checksum 冲突永久失败、并发多 Execution 收敛、后续事件不挂在 uploading。
- Client：日志批量字段、步骤、命令退出码、multipart 字段顺序、内容长度不符拒绝、401 分类、details.reason 解析。

`-race` 与 Stress 由 GitHub Actions 执行；本机没有 C 编译器，不能把本地普通测试写成 Race PASS。

---

## 11. 已知限制

| # | 项 | 说明 |
|---|---|---|
| 1 | Claim Token 不落盘 | Worker 崩溃后旧 Execution 的 pending 事件会保留在本地，但无法继续上传；重新取得租约后才可能处理 |
| 2 | 无分片上传 | 产物超过 16 MiB 直接拒绝；失败重试整文件重传 |
| 3 | 产物数量上限 | 单 Execution 最多 20 个；达到上限后 `final_report` 也会被跳过并记录 warn |
| 4 | 永久失败清理 | `failed_permanent` 视为终态；执行数达到上限时可能被清理，但汇总中的失败计数保留 |
| 5 | 无结果汇总端点 | 结构化结果只能保存在本地 `summary.json` 并作为 `final_report` 上传，Hub 列表页无法逐项查询 |
| 6 | Steps 无幂等键 | 依赖 Worker 侧 step_index 顺序；如果 Hub 已进入终态，重复上报按已应用处理 |
| 7 | 工具映射范围 | 只把 `shell` / `bash` 映射为 Commands；`edit` / `write` 等工具暂不作为命令上报，避免伪造命令语义 |
| 8 | 脱敏是尽力而为 | 与现有 `security.Redact` 相同的正则边界，不能保证覆盖所有密钥格式 |
| 9 | 未接入主循环 | 本阶段交付组件与接口，Runner 的编排接入由后续阶段完成 |
| 10 | 本地无 Race | Windows 无 gcc；`-race` 结论只能来自 GitHub Actions |

---

## 12. 文件清单

新增：

```text
workers/windows/internal/results/model.go
workers/windows/internal/results/store.go
workers/windows/internal/results/store_test.go
workers/windows/internal/results/collector.go
workers/windows/internal/results/collector_test.go
workers/windows/internal/results/git.go
workers/windows/internal/results/git_test.go
workers/windows/internal/results/artifacts.go
workers/windows/internal/results/artifacts_test.go
workers/windows/internal/results/summary.go
workers/windows/internal/results/uploader.go
workers/windows/internal/results/uploader_test.go
workers/windows/internal/results/mapping/mapping.go
workers/windows/internal/results/mapping/mapping_test.go
workers/windows/internal/client/report.go
workers/windows/internal/client/report_test.go
docs/phase2-audit/PHASE2_A2_10_5_AUDIT.md
docs/phase2-audit/PHASE2_A2_10_5_IMPLEMENTATION.md
```

修改：

```text
workers/windows/internal/client/client.go   do 拆分为 newRequest / executeRequest
workers/windows/internal/client/types.go    APIError.Reason、HasReason
```

未修改 Hub API、数据库结构、Migration。

---

## 13. 提交与 CI 结果

代码提交：

```text
12a4dbf3ad2529a5645c62a535d343ac9e78db18
feat(worker): add execution result store and reliable reporting
```

GitHub Actions（`Go Tests with Race Detector`）：

```text
run id   48461779134
commit   12a4dbf3ad2529a5645c62a535d343ac9e78db18
conclusion success
```

| Job | 结果 |
|---|---|
| Build (CGO disabled, production config) | success（build / vet / test 全通过） |
| Race Detector | success（`go test -race -count=1 ./...` + execution/database 各 `-count=5` 加压） |
| Format & Vet | success（gofmt 与 go vet） |

Race 日志检查（Job `148863654707`）：

```text
DATA RACE 出现次数：0
FAIL 行数：0
workers/windows/internal/results         ok（-race）
workers/windows/internal/results/mapping ok（-race）
internal/execution                       ok（-race，stress 258.5s）
internal/database                        ok（-race，stress 24.6s）
```

说明：本地 Windows 无 C 编译器，不能本地运行 `-race`；上述 Race / Stress 结论来自 GitHub Actions 真实执行，不是本地推断。
