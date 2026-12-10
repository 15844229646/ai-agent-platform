# Phase 2-A2-10-2：Windows Worker Hub Client 基础实施报告

> 实施日期：2026-12-10
> 基线：`c23abb058911d6727cb45b635642755e6dfef0b7`
> 分支：`main`
> 本阶段不启动 OpenCode，不自动 Claim 生产任务。

---

## 1. 实现范围

本轮实现 Windows Worker 与 Hub 的基础通信能力：

1. 配置加载与校验（`workers/windows/config.go`）。
2. 配对客户端（`POST /api/v1/workers/pair`）。
3. DPAPI 加密的 Worker 凭据保存（当前用户范围）。
4. Hub HTTP Client（Pair / Heartbeat / Claim / Start / Renew / Complete / Fail / Release）。
5. Heartbeat 循环（可启动、可优雅停止、单实例）。
6. 本地 Execution 状态（不含 Claim Token）。
7. 单 Worker 单实例锁。
8. CLI 诊断命令（check-config / check-hub / pair / heartbeat / status）。
9. 单元测试、并发测试、真实 Hub 集成测试。

明确未实现：自动 Claim 循环、OpenCode 启动、JSONL 解析、Job Object、路径/Git 验证、Approval 桥、日志/步骤/命令/产物上报。

---

## 2. Worker 配置结构

```go
type Config struct {
    HubURL                   string
    WorkerName               string
    Platform                 string
    Hostname                 string
    DataDir                  string
    AllowedRoots             []string
    HeartbeatIntervalSeconds int
    ClaimPollSeconds         int
    HTTPTimeoutSeconds       int
    LeaseRenewSeconds        int
    MaxConcurrency           int
}
```

默认值：

| 字段 | 默认 |
|---|---|
| `hub_url` | `http://127.0.0.1:8765` |
| `platform` | 当前 GOOS |
| `hostname` | `os.Hostname()` |
| `data_dir` | `./data`（相对配置文件所在目录解析为绝对路径） |
| `heartbeat_interval_seconds` | 10 |
| `claim_poll_seconds` | 5 |
| `http_timeout_seconds` | 30 |
| `lease_renew_seconds` | 60 |
| `max_concurrency` | 1（当前版本只允许 1） |

校验规则：

- `hub_url` 只允许 `https`，或 `127.0.0.1` / `::1` / `localhost` 的 `http`；拒绝 userinfo、query、fragment。
- `worker_name` 1–100 字符，不含控制字符。
- `allowed_roots` 非空、绝对路径、去重、拒绝 `..` 与 UNC。
- **`data_dir` 不得与任何 `allowed_roots` 重叠**（防止 Agent 可写目录覆盖凭据文件）。
- 禁止未知 JSON 字段（`DisallowUnknownFields`），因此不能偷偷加入 Token 字段。
- 配置文件中没有任何 Token/API Key 字段；示例文件已移除旧的 `--auto` 与 `enrollment_token`。

---

## 3. 凭据保护

文件路径：`<data_dir>/worker-credentials.bin`。

明文结构（只在加密前存在于内存）：

```json
{
  "hub_url": "http://127.0.0.1:8765",
  "worker_id": "...",
  "worker_name": "...",
  "token": "agent_..."
}
```

文件格式：`A2W1` 魔数 + DPAPI 密文。

- Windows：`CryptProtectData` / `CryptUnprotectData`，当前用户范围，附加应用 entropy；不引入自创加密算法。
- 保存：同目录临时文件 → 写 → fsync → 关闭 → 收紧 DACL（仅当前用户、移除继承）→ `MoveFileEx(REPLACE_EXISTING)` 原子替换。
- 非 Windows：`systemProtector` 明确返回 `ErrProtectionUnsupported`，保存失败，**不退化为明文**。
- 损坏/截断/错误魔数/解密失败统一返回 `ErrCorrupt`，错误信息不含 Token。
- `Data.String()` 与 `PairResult.String()` / `ClaimResult.String()` 对 Token 打码，避免 `%+v` 误打印。
- 测试验证：文件字节不含明文 Token、DPAPI 往返、篡改失败、DACL 仅当前用户且受保护、损坏文件报错、Protect 失败不留下临时文件。

---

## 4. Hub Client API

包：`workers/windows/internal/client`。

| 方法 | Hub 路径 | 认证 |
|---|---|---|
| `Pair(ctx, code)` | `POST /api/v1/workers/pair` | 无（配对码在 body） |
| `Heartbeat(...)` | `POST /api/v1/worker/heartbeat` | Bearer |
| `CheckHealth(ctx)` | `GET /healthz` | 无 |
| `Claim(ctx, models)` | `POST /api/v1/worker/tasks/claim` | Bearer |
| `Start(ctx, executionID, claimToken)` | `POST /api/v1/worker/executions/{id}/start` | Bearer + `X-Execution-Claim-Token` |
| `Renew(ctx, id, token)` | `.../renew` | 同上 |
| `Complete(ctx, id, token, summary)` | `.../complete` | 同上 |
| `Fail(ctx, id, token, code, message)` | `.../fail` | 同上 |
| `Release(ctx, id, token, reason)` | `.../release` | 同上 |

安全与行为：

- Worker ID 不进入请求参数；身份完全由 Bearer Token 决定。
- Claim Token 只作为方法参数与当前 Execution 上下文使用，不写入 Client 字段以外的持久化状态。
- 禁止跨主机重定向（`CheckRedirect` 返回 `ErrUseLastResponse`）。
- 响应体读取上限 1 MiB。
- 无自动重试。`Claim` 超时/网络中断返回 `ErrClaimOutcomeUnknown`（同时保留 `ErrTimeout`/`ErrNetwork`），调用方不得盲目重复 Claim。
- 错误分类：`ErrUnauthorized` / `ErrForbidden` / `ErrNotFound` / `ErrConflict` / `ErrRequest` / `ErrServer` / `ErrTimeout` / `ErrNetwork`；`IsLeaseLost`、`IsCancelRequested` 辅助判断 409 语义。
- 所有 API 错误与 Pair/ClaimToken 错误在返回前替换 Token 明文；`APIError.Message` 也做脱敏。
- 测试覆盖：成功、空 Claim、401、409 各类、400/404/500/503、超时不重试、网络断开、重定向不跟随、Token 不进入错误字符串。

---

## 5. Heartbeat 工作机制

`HeartbeatRunner`：

- `Start(ctx)` 只允许一个循环；重复启动返回 `ErrHeartbeatRunning`。
- 立即执行一次，然后按 `heartbeat_interval_seconds` 定时执行；每个周期一个同步请求，不创建无限重试 goroutine。
- 成功后调用 `OnSuccess` 回调，CLI 用其更新本地 `last_heartbeat_at`。
- 401/403 视为 Token 失效/Worker 禁用，停止循环并返回 `ErrUnauthorized`；网络错误记录警告并等待下一个周期。
- `Stop()` 取消并等待 goroutine 退出；`Done()` 提供结束信号。
- 注释与文档明确：Heartbeat **不续租 Execution**，Renew 必须独立调用；Hub 当前也没有 cancel/abandon 下发。

---

## 6. 本地 Execution 状态与并发保护

### 6.1 状态

`workers/windows/internal/execstate`：

```json
{
  "worker_id": "...",
  "execution_id": "...",
  "task_id": "...",
  "project_root": "...",
  "phase": "claimed",
  "last_heartbeat_at": "...",
  "last_renew_at": "...",
  "runtime_pid": 0,
  "updated_at": "..."
}
```

- **没有 Claim Token 字段**；Claim Token 只存在进程内存。
- `BeginExecution` 在已有活动 Execution 时返回 `ErrActiveExecution`。
- `MarkHeartbeat` / `MarkRenew` / `UpdatePhase` / `SetRuntimePID` / `EndExecution` 全部串行化并原子写盘。
- 启动时 `Open` 会保留遗留活动 Execution 的记录，交给 A2-10-7 恢复机制；不会自行猜测它已结束。

### 6.2 单实例锁

`workers/windows/internal/instance`：

- Windows：命名 Mutex（`Global\ai-agent-platform-worker-<hash>`，受限账户回退 `Local\`）；同机同名 Worker 第二次启动返回 `ErrAlreadyRunning`。
- 非 Windows：临时目录文件锁（`syscall.Flock`），用于 Linux/macOS 编译与测试兼容。
- 锁由 `pair` / `heartbeat` 命令持有；未来执行循环复用同一锁。
- 测试覆盖重复获取、不同名称、并发获取只有一个成功、重复 Release。

---

## 7. CLI 命令

```text
agent-worker [--config <path>] <command>

version        显示版本
check-config   加载并校验配置
check-hub      /healthz + 一次 Heartbeat，验证 Hub 与 Worker Token
pair           使用 WORKER_PAIRING_CODE 或 stdin 配对
heartbeat      启动心跳循环，Ctrl+C 优雅退出
status         显示本地状态（不含 Token）
```

- Pairing Code 不通过命令行参数传递。
- `pair` 成功后只打印 Worker ID/Name，不打印 Token。
- 已有凭据时拒绝再次配对，必须人工删除凭据文件（避免静默覆盖/丢失身份）。
- 配置默认路径可用 `AGENT_WORKER_CONFIG` 覆盖，否则为 `worker.json`。
- 示例配置：`workers/windows/worker.example.json`（无 Token、无 `--auto`）。

---

## 8. 测试结果（本地）

新增测试文件：

```text
workers/windows/config_test.go
workers/windows/hub_integration_test.go
workers/windows/internal/client/client_test.go
workers/windows/internal/client/heartbeat_test.go
workers/windows/internal/credentials/credentials_test.go
workers/windows/internal/credentials/protect_windows_test.go
workers/windows/internal/credentials/protect_other_test.go
workers/windows/internal/execstate/state_test.go
workers/windows/internal/instance/instance_test.go
```

新增顶层测试函数：**47 个**（config 9、client 18、credentials 11、state 5、instance 3、真实 Hub 集成 1）。

本地 Windows 全量：

```text
go test ./...         PASS
PASS 619  FAIL 0  SKIP 0
go vet ./...          PASS
go build ./...        PASS
gofmt -l              clean
git diff --check      PASS
```

真实 Hub 集成测试（`TestWorkerClientAgainstRealHub`）：

- 启动真实 `httpapi.New`（临时 SQLite + HostGuard + Worker/Execution 服务）。
- 配对 → Heartbeat → Claim → Start → Renew → Complete。
- Claim → Release。
- Claim → Start → Fail。
- 错误 Token → 认证失败。
- 全程使用专用测试数据库与任务，不污染正式数据。

并发测试：

- 8 goroutine 同时 `BeginExecution`，恰好 1 个成功。
- 8 goroutine 同时获取实例锁，恰好 1 个成功。
- Heartbeat 重复 Start 被拒绝；Stop 与循环并发无数据竞争。
- 状态更新与 Snapshot 并发由 mutex 串行化。

本地环境限制：

```text
CGO_ENABLED=0；本机无 gcc，无法本地执行 -race。
```

Race Detector 以 GitHub Actions 的真实结果为准（见最终交付说明）。

---

## 9. 已知问题与遗留风险

| # | 项 | 说明 |
|---|---|---|
| 1 | 未实现自动 Claim 循环 | 本阶段只提供客户端方法；不会领取生产任务 |
| 2 | Claim 超时结果不确定 | `ErrClaimOutcomeUnknown` 明确要求调用方不得盲目重试；恢复策略留给 A2-10-7 |
| 3 | Claim Token 不持久化 | 进程崩溃后无法续租；本地状态保留 Execution ID，供后续恢复流程处理 |
| 4 | 非 Windows 不能保存凭据 | 明确失败，不降级明文；生产目标仍是 Windows |
| 5 | DPAPI 绑定当前用户 | 不同用户上下文解密失败会映射为 `ErrCorrupt`；需要重新配对 |
| 6 | 配置 `data_dir` 与 allowed_roots 只做词法重叠检查 | 未解析 symlink/junction；Worker 路径物理校验属于 A2-10-3 |
| 7 | `platform` / `hostname` 配置未参与 Pair 请求 | Hub 配对记录由管理端创建，Worker 只提交配对码；配置值用于本地诊断 |
| 8 | 真实 Hub 集成测试依赖临时 SQLite 与本地监听 | CI 可运行；不使用正式任务 |
| 9 | Heartbeat 不续租、不接收取消 | 与当前 Hub 实现一致；后续 Runtime 必须独立 Renew/处理 409 |
| 10 | 无 Worker 端日志文件 | 本阶段只输出 stderr/诊断文本；后续需要统一日志与脱敏组件 |
| 11 | 本报告生成时 GitHub Actions 可能尚未运行完成 | CI 结果以最终交付说明为准 |

---

## 10. 文件清单

新增：

```text
workers/windows/config.go
workers/windows/config_test.go
workers/windows/hub_integration_test.go
workers/windows/internal/client/client.go
workers/windows/internal/client/types.go
workers/windows/internal/client/heartbeat.go
workers/windows/internal/client/client_test.go
workers/windows/internal/client/heartbeat_test.go
workers/windows/internal/credentials/credentials.go
workers/windows/internal/credentials/protect_windows.go
workers/windows/internal/credentials/protect_other.go
workers/windows/internal/credentials/credentials_test.go
workers/windows/internal/credentials/protect_windows_test.go
workers/windows/internal/credentials/protect_other_test.go
workers/windows/internal/execstate/state.go
workers/windows/internal/execstate/state_test.go
workers/windows/internal/instance/instance.go
workers/windows/internal/instance/lock_windows.go
workers/windows/internal/instance/lock_other.go
workers/windows/internal/instance/instance_test.go
```

修改：

```text
workers/windows/main.go
workers/windows/worker.example.json
```

未修改 Hub 业务代码、SQL、Migration。
