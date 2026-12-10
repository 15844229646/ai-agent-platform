# Phase 2-A2-10-3：项目安全验证与 Windows Job Object 实施报告

> 实施日期：2026-12-10
> 基线：`604288f43c910d7a976785f738d3365ea724830c`
> 分支：`main`
> 本阶段不启动 OpenCode、不自动 Claim、不执行真实用户任务。

---

## 1. 实施概览

新增两个 Worker 基础设施包：

```text
workers/windows/internal/verify   项目路径、Git 工作区、data_dir 物理隔离
workers/windows/internal/proc     受管进程与 Windows Job Object
```

并复用了 A2-9 已有真实路径解析：

```text
internal/security.ResolveRealPath      Windows GetFinalPathNameByHandle / POSIX EvalSymlinks
internal/security.PathWithinRoot       新增共享包含判定（Windows 大小写不敏感）
```

没有实现第二套 RealPath 算法。`internal/config`、`internal/execution` 与 Worker 配置中的路径包含判定统一改为调用 `security.PathWithinRoot`（行为等价的去重）。

---

## 2. 项目路径验证

### 2.1 验证流程

`verify.ValidateProjectRoot(rootPath, allowedRoots)`：

1. 拒绝空路径、相对路径、UNC/设备前缀、含 `..` 的原始路径。
2. `os.Stat` 要求项目根存在且是目录。
3. `security.ResolveRealPath` 解析项目根真实物理路径。
4. 对**每一个** allowed_root：
   - `os.Stat` 要求存在且是目录；
   - `security.ResolveRealPath` 解析真实物理路径；
   - 解析失败立即拒绝。
5. 使用 `security.PathWithinRoot(realAllowedRoot, realRoot)` 判断包含（`filepath.Rel`，Windows 大小写不敏感）。
6. 必须匹配至少一个 allowed_root，否则 `ErrProjectOutsideAllowedRoots`。

返回 `ProjectPath{Root, MatchedRoot, AllowedRoots}`，后续只能使用真实路径。

### 2.2 data_dir 物理隔离

`verify.ValidateDataDirIsolation(dataDir, allowedRoots)`：

- data_dir 与每个 allowed_root 都必须存在、是目录、可解析真实路径。
- 双向检查：
  - data_dir 位于 allowed_root 内；
  - allowed_root 位于 data_dir 内；
  - symlink / junction 指向对方。
- 任一路径无法解析即拒绝。

Worker CLI 的 `loadConfigForRun` 在创建 data_dir 后调用该方法；`check-config` / `pair` / `check-hub` / `heartbeat` / `status` 都先通过物理隔离检查。

### 2.3 TOCTOU 与边界

- `ValidateProjectRoot` 在返回前解析真实路径；提供 `ProjectPath.Revalidate()` 供启动子进程前再次验证。
- **不能消除 TOCTOU**：验证与子进程实际打开文件之间仍有窗口；本机同权限攻击者可替换 junction。
- 当前没有实现「对子进程打开的每个文件句柄做路径校验」；OpenCode 仍以当前 Windows 用户权限运行。
- allowed_roots 只是应用层授权，不是 OS 沙箱；本阶段没有 AppContainer、Restricted Token、文件系统过滤驱动。

---

## 3. Git 工作区验证

`verify.NewGitValidator(gitPath, timeout)`：

- 显式路径必须是绝对路径；默认 `git` 通过 PATH 解析一次后固定。
- Windows 只接受 `.exe` / `.com`，拒绝 `.bat` / `.cmd` / `.ps1` 伪装。
- 所有命令固定参数、`exec.CommandContext`、**不经过 shell**。
- 环境附加 `GIT_TERMINAL_PROMPT=0`、`GCM_INTERACTIVE=never`、`GIT_OPTIONAL_LOCKS=0`；不打印环境。
- stdout/stderr 各自上限 64 KiB，避免无限输出。
- 超时统一映射 `ErrGitTimeout`；不返回 stderr 原文。

验证命令与判定：

| 命令 | 判定 |
|---|---|
| `git -C root rev-parse --is-inside-work-tree` | 必须为 `true`；命令失败/非仓库 → `ErrNotGitWorktree` |
| `git -C root rev-parse --show-toplevel` | 真实路径必须等于项目真实根；否则 `ErrGitRootMismatch` |
| `git -C root rev-parse --git-dir` | 相对路径按项目根解析，必须存在且是目录 |
| `git -C root rev-parse --git-common-dir` | 同上 |
| `git-dir` vs `common-dir` | 不同即识别为 worktree |

`Status(ctx, root)` 只执行：

```text
git -C <root> status --porcelain=v1
```

不执行 reset / clean / checkout / restore / stash / commit / push；dirty 只作为状态返回，不做清理。

---

## 4. Windows Job Object

### 4.1 启动顺序

`proc.Start` 实现顺序：

```text
CreateJobObject
  → SetInformationJobObject(JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)
  → exec.Cmd with CREATE_SUSPENDED
  → cmd.Start()（进程已创建但未执行用户代码）
  → OpenProcess(SET_QUOTA|TERMINATE|QUERY_INFORMATION)
  → AssignProcessToJobObject
  → IsProcessInJob 验证（必须为 true）
  → 枚举该 PID 的主线程
  → OpenThread(THREAD_SUSPEND_RESUME)
  → ResumeThread
  → 状态 Running
```

任一步失败：

- 终止 Job（若已创建）；
- 杀掉并 `Wait` 挂起进程；
- 关闭进程/线程/Job 句柄；
- 返回 `ErrStartFailed`；
- **不降级为只杀主进程**。

### 4.2 进程接口

```go
Start(Command) (*Process, error)
(*Process) Wait(ctx) (Result, error)
(*Process) Cancel() error
(*Process) Kill() error
(*Process) Close() error
(*Process) PID() int
(*Process) ExitCode() int
(*Process) State() State
(*Process) ContainsProcess(pid) (bool, error)   // 诊断/测试
```

状态：Created / Running / Cancelling / Exited / Failed。

- `Cancel` 幂等；并发调用只调用 `TerminateJobObject`，不会数据竞争。
- `Wait(ctx)` 在 ctx 取消时调用 Cancel，并有 10 秒等待上限（`ErrWaitTimeout`）。
- `Result{ExitCode, Cancelled, CancelReason}` 分别保留退出码、取消标记与原因；被取消不会被报告成正常完成。
- `Close` 关闭 Job 句柄，`KILL_ON_JOB_CLOSE` 终止残留子进程；Worker 进程异常退出时由 OS 关闭句柄触发同样的终止。
- 正常流程应先 `Wait` 再 `Close`；`Close` 之后调用 `Wait` 返回 `ErrClosed`。

### 4.3 非 Windows

`proc_other.go` 使用普通 `exec.Cmd`：

- `Cancel` 只杀主进程；
- 没有 Job Object、没有进程树保证；
- `ContainsProcess` 明确返回错误；
- 仅用于编译兼容与 Linux/macOS 测试，不代表与 Windows 等价。

---

## 5. 测试结果（本地 Windows）

新增测试：

```text
workers/windows/internal/verify/verify_test.go        12 个测试函数
workers/windows/internal/proc/proc_windows_test.go    12 个测试函数（Windows 真实执行）
workers/windows/internal/proc/proc_other_test.go      1 个非 Windows 基础测试
```

覆盖：

- 路径：正常、缺失、文件、前缀相似、`..`、相对/UNC、大小写、symlink/junction 外部逃逸、链接内部的允许路径、allowed_root 自身为 symlink/junction、data_dir 双向隔离、data_dir 链接指向 allowed_root、allowed_root 链接指向 data_dir、无法解析。
- Git：普通仓库、worktree、非 Git、子目录（TopLevel 不匹配）、超时/取消、Git 缺失、脚本伪装 Git（Windows）、带空格目录、dirty 状态、git-dir/common-dir。
- Job Object（Windows 真实）：
  - 普通进程；
  - 父→子→孙三层进程；
  - `ContainsProcess` 确认三层都在同一 Job；
  - Cancel 后三层全部退出；
  - Close Job Handle 后 `KILL_ON_JOB_CLOSE` 杀死整棵树；
  - 启动失败；
  - 注入 Assign 失败（在恢复执行前中止）；
  - 注入 Resume 失败（不执行用户代码）；
  - 8 goroutine 并发 Cancel；
  - Cancel 与 Wait 并发；
  - 10 次 Start/Wait/Close 后句柄数量稳定。

补充修复：A2-10-2 的 Heartbeat 循环首次请求失败时没有检查返回值，可能在 401 后
再发一次；本次改为首次失败也立即停止，并补充 30 次重复运行验证。

本地全量：

```text
go test ./...      PASS  649 PASS / 0 FAIL / 0 SKIP
go vet ./...       PASS
go build ./...     PASS
gofmt -l           clean
git diff --check   PASS
```

本地 `CGO_ENABLED=0` 且无 gcc，未执行本地 Race；Race 以 GitHub Actions 为准。

---

## 6. 文件清单

新增：

```text
workers/windows/internal/verify/path.go
workers/windows/internal/verify/git.go
workers/windows/internal/verify/verify_test.go
workers/windows/internal/proc/proc.go
workers/windows/internal/proc/proc_windows.go
workers/windows/internal/proc/proc_other.go
workers/windows/internal/proc/proc_windows_test.go
workers/windows/internal/proc/proc_other_test.go
docs/phase2-audit/PHASE2_A2_10_3_IMPLEMENTATION.md
```

修改：

```text
internal/security/path.go          新增 PathWithinRoot；Windows 大小写不敏感包含判定
internal/config/config.go          复用 PathWithinRoot
internal/execution/artifact.go     复用 PathWithinRoot（去重）
workers/windows/config.go          新增 git_path / git_timeout_seconds；物理 data_dir 隔离入口
workers/windows/main.go            启动时创建 data_dir 并做物理隔离；check-config 解析 Git
workers/windows/internal/client/heartbeat.go 修复首次心跳失败未停止
workers/windows/internal/client/heartbeat_test.go 覆盖首次 401 停止
workers/windows/worker.example.json 增加 Git 配置
```

未新增 Migration，未修改 Hub API 契约。

---

## 7. 安全边界与已知风险

1. **allowed_roots 不是 OS 沙箱**；本阶段没有 AppContainer、Restricted Token、文件系统隔离。
2. **Job Object 只管进程生命周期**，不限制文件访问，也不阻止进程读取授权目录之外的文件（取决于 Windows 用户权限与 OpenCode 权限配置）。
3. **TOCTOU 仍存在**：验证后到进程打开文件之间，本机同权限攻击者可替换 junction/symlink；已提供 Revalidate，但未做到句柄级全路径校验。
4. **Git 可执行文件信任边界**：默认通过 PATH 解析一次并固定；若启动前 PATH 已被恶意替换，仍可能选到恶意二进制（Windows 已拒绝脚本扩展名）。显式 `git_path` 使用绝对路径可收紧。
5. **主线程枚举假设**：挂起进程只有一个线程，按 PID 枚举后 Resume；若未来系统行为改变，需要改用原生 `CreateProcess` + 手工管道。
6. **嵌套 Job 限制**：若 Worker 本身处于不允许子进程加入的 Job，Assign 会失败并按安全策略中止，不会 breakaway。
7. **Close 语义**：`Close` 会直接关闭 Job 并触发 KILL_ON_JOB_CLOSE；调用方应先 `Wait`。这是有意设计，用于崩溃/退出时清理。
8. **非 Windows 差异**：没有进程树保证，不可把该实现当作 Windows Job Object 等价物。
9. **data_dir 创建顺序**：CLI 先创建 data_dir 再做物理隔离检查；若父路径本身被替换为指向 allowed_root 的链接，可能在拒绝前创建一个空目录。未造成凭据泄露，后续可在创建前增加父路径物理校验。

---

## 8. 未实现内容

- OpenCode CLI / Server Runner。
- 自动 Claim 循环。
- JSONL 解析、Logs/Steps/Commands 上报。
- Approval 桥接。
- Artifact 自动采集。
- Git commit/push/reset。
- 多 Execution 并发。
- OS 级文件系统沙箱。
