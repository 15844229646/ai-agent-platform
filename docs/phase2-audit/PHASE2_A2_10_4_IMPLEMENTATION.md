# Phase 2-A2-10-4：OpenCode Runner 与 JSONL 事件映射实施报告

> 实施日期：2026-12-10
> 基线：`8846afb37d0df69d25fa1807c5ff16e61cf11581`
> 分支：`main`
> 本阶段不自动 Claim、不自动 Start/Complete Hub Execution、不修改 Hub API。

---

## 1. 设计说明

新增包：

```text
workers/windows/internal/runtime/opencode/
  runner.go    Runner、管道、状态协调、版本探测
  parser.go    JSONL / stderr 解析
  events.go    统一 Runtime Event 与 Result
  state.go     状态机
  *_test.go    单元与 Windows 真实进程测试
```

Runner 依赖 A2-10-3：

- `verify.ValidateProjectRoot` / `ProjectPath.Revalidate`
- `verify.GitValidator.ValidateWorkspace`
- `proc.Start`（Job Object + CREATE_SUSPENDED + Assign + Resume）

Runner 不导入 Hub client、不写数据库、不调用 Claim/Approval API。

---

## 2. 实际 OpenCode 版本与命令

本机真实探测：

```text
opencode v2.2.5
```

Runner 实际命令参数（参数数组，不经过 shell）：

```text
<opencode> run <prompt> --format json --model <provider/model> [--session <id>]
```

- 不添加 `--auto`。
- 不默认 `--continue`。
- Session ID 仅在 Request 显式提供时追加。
- 模型 API Key 不进入命令行、事件或日志。

版本探测通过受管 `proc.Start` 执行 `<opencode> --version`，解析首个非空行并缓存；配置 `ExpectedVersion` 不匹配时返回 `ErrVersionMismatch`。

---

## 3. 真实 JSONL 样例（脱敏）

真实 Runner 冒烟（本机 v2.2.5，实际模型调用）输出：

```json
{"type":"step_start","timestamp":179... ,"sessionID":"ses_***","part":{"type":"step-start"}}
{"type":"text","timestamp":179... ,"sessionID":"ses_***","part":{"type":"text","text":"OK"}}
{"type":"step_finish","timestamp":179... ,"sessionID":"ses_***","part":{"reason":"stop","cost":0.00...,"tokens":{...}}}
```

真实工具调用样本（A2-10-1 审计，v2.2.5）：

```json
{"type":"tool_use","part":{"type":"tool","tool":"shell","state":{
  "status":"completed","input":{"command":"echo hello"},
  "output":"hello\r\n",
  "metadata":{"metadata":{"status":"completed","truncated":false,"exit":0}}}}}
```

权限拒绝样本：

```json
{"type":"tool_use","part":{"type":"tool","tool":"shell","state":{
  "status":"error",
  "error":"This non-interactive run cannot ask the user for permission..."}}}
```

---

## 4. Parser 事件映射

| OpenCode 字段 | Runtime Event |
|---|---|
| `type=step_start` | `step_start` |
| `type=step_finish` | `step_finish` |
| `type=text` | `text` |
| `type=tool_use` | `tool_use` |
| `type=tool_result` | `tool_result` |
| `type=error` | `error`（RuntimeErrors++） |
| 无匹配 type | `unknown` |
| 首次出现 `sessionID` | 额外 `session_id` 事件 |
| stderr 每行 | `stderr` |
| 非法 JSON / 超长行 | `parse_error` |
| 总输出超限 | `output_limit` |

工具统计：

- `part.state.status=error/rejected` → ToolFailures；包含 permission/cannot ask/auto-reject → PermissionDenied。
- `part.state.metadata.metadata.exit != 0` → ToolFailures（即使 state.status=completed）。
- `type=error` → RuntimeErrors。

Parser 使用 `bufio.Reader.ReadSlice` 自定义行读取，支持分片、多条、空行、Unicode、超长行丢弃；单行上限与总输出上限可配置；解析失败只产生事件，不崩溃。

原始行在解析前应用 `security.Redact`；RawPayload 与 Payload 都有大小上限。事件内容永远不会被 Runner 当作指令执行。

---

## 5. 状态机

```text
Created → Starting → Running
Starting → Failed / Cancelled / TimedOut
Running → Cancelling → Cancelled / TimedOut / Failed
Running → Succeeded / Failed / Cancelled / TimedOut
```

`ValidateTransition` 拒绝非法转换；终态不可再转换。Runner 使用 `setStateLocked` 集中修改状态。

最终结果同时保留：

- `State`：生命周期（Succeeded/Failed/Cancelled/TimedOut）
- `Outcome`：Completed / ToolFailed / PermissionDenied / RuntimeError / ProcessError / Cancelled / TimedOut / OutputLimit
- `ProcessExitCode`
- `ToolFailures` / `PermissionDenied` / `RuntimeErrors` / `ParseErrors`
- `SessionID` / `OpenCodeVersion`

**退出码 0 不等于成功**：工具失败时 State 可以是 Succeeded，但 Outcome 为 ToolFailed；状态与工具结果分开。

---

## 6. stdout / stderr 管道

- Runner 自建 `os.Pipe()`，把写端作为 `*os.File` 交给 `proc.Start`。
- Start 后父进程立即关闭写端；子进程继承写端。
- stdout 与 stderr 各一个独立读取 goroutine，避免互相阻塞。
- 读取使用 `*os.File`，因此 `cmd.Wait` 不依赖管道 reader goroutine；子进程继承管道不会阻塞 Wait。
- 进程退出后先给 reader 2 秒自然排空；若子进程仍持有管道，关闭读端并取消 context，reader 退出，再关闭事件通道。
- 事件发送是有界 channel（默认 256）；满时阻塞 parser（背压），不无限增长，也不静默丢弃关键事件。
- Cancel/Timeout 会终止整个 Job，再等待 reader 结束。
- stderr 只作为 stderr 事件，不进入 JSONL Parser。

---

## 7. Job Object 集成

Runner 只通过 `proc.Start` 启动 OpenCode：

```text
CreateJobObject + KILL_ON_JOB_CLOSE
→ CREATE_SUSPENDED
→ AssignProcessToJobObject
→ IsProcessInJob 验证
→ ResumeThread
```

Runner 不直接使用 `exec.Command` 启动用户任务。Cancel 调用 `proc.Process.Cancel`（TerminateJobObject）；Worker 崩溃时 Job 句柄关闭会杀死进程树。

---

## 8. 测试结果（本地 Windows）

新增顶层测试 **26 个**：

| 文件 | 数量 |
|---|---|
| parser_test.go | 7 |
| runner_test.go | 17 |
| state_test.go | 1 |
| real_opencode_test.go（build tag，仅手动） | 1 |

覆盖：

- Parser：单条/多条/分片/Unicode/空行、非法 JSON、超长行、输出超限、stderr 脱敏、时间戳、unknown、工具 exit/权限。
- Runner：正常、工具失败但 exit 0、权限拒绝、Runtime error、进程非零退出、Timeout、Cancel 幂等、并发 Cancel、第二个 Execution 拒绝、Session ID、版本不匹配、非法请求、输出超限、stdout/stderr 大量并发、stderr 脱敏、子进程继承管道不阻塞 Wait。
- 状态机：合法/非法转换、终态。
- Windows 真实进程树：沿用 A2-10-3 的 Job Object 测试；Runner 测试使用同一 proc.Start。

本地全量：

```text
go test ./...      PASS  678 PASS / 0 FAIL / 0 SKIP
go vet ./...       PASS
go build ./...     PASS
gofmt -l           clean
git diff --check   PASS
```

本机无 gcc/CGO，未执行本地 -race；Race 以 GitHub Actions 为准。

---

## 9. Windows 真实测试

- Runner 测试在 Windows 上真实启动测试二进制 helper，通过 Job Object 启动；父/子/孙进程、Cancel、Close、管道继承由 A2-10-3/本阶段测试覆盖。
- 真实 OpenCode 冒烟（手动，非 CI）：

```text
版本：opencode v2.2.5
State：succeeded
Outcome：completed
ProcessExitCode：0
SessionID：ses_***
输出：OK
```

命令：

```powershell
$env:OPENCODE_REAL=1
$env:OPENCODE_REAL_PATH=<opencode.exe>
$env:OPENCODE_REAL_MODEL=<provider/model>
go test -tags opencode_real -run TestRealOpenCodeSmoke -v ./workers/windows/internal/runtime/opencode/
```

Linux CI 不执行 Windows Job Object / 真实 OpenCode 冒烟；这些不能算作 Linux 通过。

---

## 10. 已知风险

| # | 项 | 说明 |
|---|---|---|
| 1 | 事件背压 | 调用方不消费事件时，有界 channel 会阻塞 parser，最终阻塞子进程；这是明确背压策略，不丢关键事件 |
| 2 | 管道排空窗口 | 进程退出后等待 reader 2 秒；子进程长期持有管道时会关闭读端并可能丢失尾部输出 |
| 3 | 版本探测进程 | 首次 Run 前启动受管 `--version` 进程；版本缓存，失败拒绝执行 |
| 4 | Session 恢复 | 只透传 `--session`，未验证恢复后上下文行为 |
| 5 | 真实权限审批 | 本阶段未实现 Approval 桥；`--auto` 从不添加 |
| 6 | 工具失败分类 | 依赖 v2.2.5 的 JSON 字段；未知状态保守归入 ToolFailed/Unknown |
| 7 | 输出截断 | RawPayload 超限会截断，可能不是完整 JSON；Payload 超限会替换为截断标记 |
| 8 | TOCTOU | Revalidate 后到进程启动仍有窗口；未做句柄级全路径校验 |
| 9 | OS 沙箱 | Job Object 只管理进程生命周期，不是文件系统隔离 |
| 10 | 非 Windows | proc 普通进程实现无进程树等价保证 |

---

## 11. 文件清单

新增：

```text
workers/windows/internal/runtime/opencode/events.go
workers/windows/internal/runtime/opencode/parser.go
workers/windows/internal/runtime/opencode/runner.go
workers/windows/internal/runtime/opencode/state.go
workers/windows/internal/runtime/opencode/parser_test.go
workers/windows/internal/runtime/opencode/runner_test.go
workers/windows/internal/runtime/opencode/state_test.go
workers/windows/internal/runtime/opencode/real_opencode_test.go
```

修改：

```text
workers/windows/internal/verify/verify_test.go  新增 Revalidate 替换路径拒绝测试
```

未修改 Hub API、数据库结构、Migration。

---

## 12. 最终实现 Git SHA

```text
dafb94bf15310f2b7468053ea4c6b663ba136cec
```

该提交包含 Runner、Parser、事件、状态机、测试与实施报告。本报告作为紧随其后的文档提交；
最终工作区 HEAD 与 GitHub Actions 结果见交付说明。

