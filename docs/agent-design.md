# Agent Worker 设计

Worker 是把「Hub 的任务记录」翻译成「OpenCode 的一次真实执行」的适配层。它是唯一接触项目文件与模型凭据的进程。

> **第二轮修订（2026-12-08）核心变化**
> 1. 所有上报必须带 `execution_id`；旧轮次的迟到上报一律被拒。
> 2. `claim_token` 明文只在 Worker 内存持有，Hub 只存哈希。
> 3. 取消与进程树终止补齐为完整规范，含「取消超时后 Worker 仍可能执行」的现实处理。
> 4. 路径与 Git 验证的职责明确归 Worker（Hub 只做格式与白名单）。

## 1. 职责边界

| 做 | 不做 |
|---|---|
| 配对、心跳续租、领取任务 | 不实现模型调用（交给 OpenCode） |
| **路径真实性验证、Git 工作区验证（权威）** | 不修改 Hub 数据库 |
| 启动/监控/终止 opencode 子进程 | 不上传模型 API Key |
| 解析 JSONL / 事件流 | 不自己写 Agent 工具循环 |
| 采集 git status / diff / HEAD / is_worktree | 不自动 commit、不 push |
| 执行项目 `test_command` | 不执行任务描述里的任意 shell |
| 批量上报日志、步骤、命令、产物、状态 | 不渲染 UI |

## 2. 进程模型

单个可执行文件 `agent-worker.exe`，无守护进程。

```text
main
 ├─ 读配置（worker.json + 环境变量）
 ├─ 单实例锁（命名 Mutex：Global\ai-agent-platform-worker-<agent_name>）
 ├─ 凭据加载：
 │    有 data/worker-credentials.json → 直接用
 │    没有 → 从 WORKER_ENROLLMENT_TOKEN 或交互输入取配对凭据
 │           → POST /worker/enroll → 原子写入凭据文件（仅当前用户可读）
 ├─ 启动自检（第 4 节）
 ├─ GET /worker/policy → 计算本地 ∩ Hub 的有效根目录
 ├─ 心跳 goroutine（每 10s，带 execution_id + claim_token）
 ├─ 主循环：claim → verify → execute → report
 └─ 信号处理（Ctrl+C / SIGTERM）：杀子进程树 → release → 退出
```

`capacity` 固定 1。多并发会让日志交织、Git 状态互相污染（同时改同一仓库会互相破坏 diff）。要并发就多开实例绑不同项目。

### 2.1 凭据文件

`workers/windows/data/worker-credentials.json`：

```json
{
  "hub_url": "http://127.0.0.1:8765",
  "agent_id": "01937...",
  "agent_name": "worker-desktop-01",
  "agent_token": "agent_Xk9mN2pQ...",
  "issued_at": "2026-12-08T03:14:15.926Z"
}
```

要求：

1. 创建时收紧 ACL（移除继承，只保留当前用户）。
2. 不入 Git（`.gitignore` 已含 `workers/windows/data/`）。
3. 不打印到日志；出现时脱敏为 `agent_***`。
4. 读取失败/损坏 → **不自动覆盖**，报错要求人工删除后重新配对。自动重建会掩盖「凭据被替换」。
5. 轮换后原子替换（写 `.tmp` 再 rename）。
6. 收到 401 `token_revoked` → 停止领取，提示「Token 已失效，请重新配对」，**不自动重新 enroll**（那等于绕过吊销）。

## 3. Worker 配置

```json
{
  "hub_url": "http://127.0.0.1:8765",
  "agent_name": "worker-desktop-01",
  "enrollment_token": "",
  "opencode_path": "opencode",
  "opencode_serve_port": 0,
  "default_model": "commandcode/deepseek/deepseek-v4.1-flash",
  "allowed_roots": ["D:\\.AcmpJob"],
  "heartbeat_interval_seconds": 10,
  "claim_poll_seconds": 5,
  "lease_renew_seconds": 60,
  "run_timeout_seconds": 1800,
  "opencode_flags": ["--auto"],
  "log_batch_size": 50,
  "log_batch_interval_ms": 500
}
```

- `enrollment_token` 只在首次配对用；建议用 `$env:WORKER_ENROLLMENT_TOKEN` 传，避免写进文件。
- `allowed_roots`：实际生效 = **本地 ∩ Hub**（取更窄）。
- `opencode_serve_port`：0 = 由系统分配空闲端口（`interactive` 模式）。
- 模型密钥不在这里，OpenCode 自己管理。
- **没有 `task_timeout_seconds`**（P2 U3 已删除该虚假承诺）：执行截止 = `min(剩余租约, run_timeout_seconds)`，租约只由 Hub 返回值刷新，Worker 不自创任务超时。
- `supported_models` 为空表示不限模型（Hub 不按模型过滤）；非空时 Hub 按模型过滤候选，`default_model` 非空时必须在 `supported_models` 内。

## 4. 启动自检

1. `opencode --version` → 记版本，写 capabilities。
2. `opencode models` → 必须有输出；**必须重试**（见 14.1）。
3. `default_model` 在列表里 → 不在则警告，不阻断（Hub 领取时会按能力过滤）。
4. 每个 `allowed_roots` 存在且是目录。
5. `hub_url/healthz` 可达（重试 3 次）。
6. 已有凭据 → `GET /worker/policy` 验证 Token；401 → 提示重新配对并退出。

### 4.1 模型能力上报的分工

| 侧 | 职责 |
|---|---|
| Worker | 上报**确实能用**的模型（`opencode models` 真实输出） |
| Hub | 领取时按能力**过滤候选**（不是领到再回滚，见 `architecture.md` 5.1） |
| Hub 后台 | 长时间无人能跑 → 独立事务置 failed/model_unavailable，不消耗尝试次数 |

## 5. OpenCode 调用方式（已实测，勿凭记忆修改）

```powershell
opencode run "<prompt>" --format json --model <provider/model>
```

实测确认（v2.2.5）：

| 事实 | 证据 |
|---|---|
| 子命令 `run`，消息为位置参数 | `opencode run --help` |
| `--format json` 输出**逐行 JSON**（JSONL） | 实测 4 行，每行一个事件 |
| `--model` 格式 `provider/model`，可带 `#variant` | `opencode run --help` |
| `--auto` 自动批准未被拒绝的操作 | `opencode run --help` |
| 无 `--cwd`，工作目录由进程 cwd 决定 | 顶层 usage |
| 非交互下 `ask` **自动拒绝**且会话继续 | 实测，见 14.2 |

Worker 必须 `cmd.Dir = projectRootPath`。

### 5.1 事件流解析

实测事件类型：

```json
{"type":"step_start","timestamp":...,"sessionID":"ses_...","part":{...}}
{"type":"text","timestamp":...,"part":{"type":"text","text":"OK"}}
{"type":"tool_use","timestamp":...,"part":{"tool":"write","state":{"status":"completed","input":{...}}}}
{"type":"step_finish","timestamp":...,"part":{"reason":"stop","cost":0.0014,"tokens":{...}}}
```

映射：

| 事件 | 转为 |
|---|---|
| `step_start` | 新建 step（`step_index` 递增，从 1 开始） |
| `tool_use`（shell/bash） | `task_commands` 一条 + 日志行 |
| `tool_use`（edit/write） | `task_commands` 一条（`tool=edit`，`command=path`） |
| `text` | 日志行（截断 8KB） |
| `step_finish` | 结束当前 step；累计 cost/tokens |
| 未知 `type` | 记 `debug` 日志，不丢弃、不 panic |

要求：

- `bufio.Scanner` + 1MB buffer，超长行截断并标 `[truncated]`。
- 单行 JSON 解析失败 → 记 `warn` 原文，继续读。
- stderr 单独 goroutine，按行记 `level=error`。
- 累计 cost 写进 `result_summary` 的元信息。

## 6. 执行流程（含 execution 生命周期）

```text
1. claim → 拿到 task_id / execution_id / claim_token / lease_expires_at
2. 路径与 Git 验证（第 7 节）。失败 → 上报 failed + 审计，不启动子进程
3. POST /status {execution_id, claim_token, status: running}
4. 采集起始：git rev-parse HEAD、status --porcelain、当前分支
5. 组装 prompt（第 8 节）
6. 按 approval_mode 启动（9.2）：
     pre_authorize → opencode run
     interactive   → opencode serve + session prompt
7. 边读边上报 logs / steps / commands（全部带 execution_id）
   心跳每 10s 带 execution_id + claim_token 续租
8. 超时看守（`min(剩余租约, run_timeout_seconds)`，不自创 `task_timeout`）→ 杀进程树
9. 进程退出，记录 exit code
10. 采集结束：status --porcelain、diff HEAD
11. test_command 非空 → 执行并采集
12. 上报 artifacts（带客户端生成的 artifact_id）
13. 上报 status：
      exit=0 且产物采集成功 → review
      否则 → failed（带 error_code）
14. 清理本地状态（claim_token 从内存清除），处理下一条
```

**第 13 步是核心设计**：OpenCode 退出码 0 只说明 Agent 跑完了，代码对不对要人看。所以进 `review` 而不是 `completed`。

**每一轮结束后必须丢弃 claim_token**：它对应的 execution 已 `ended`，留着只会让后续日志里出现无效凭据。

## 7. 路径与 Git 验证（Worker 是权威）

### 7.1 判定顺序

```text
输入：project_root_path（来自 Hub，不可信）、有效根目录（本地 ∩ Hub）

1. 拒绝原始输入含 ".." 路径组件
2. 拒绝 UNC（\\server\share）与设备前缀（\\?\、\\.\）
3. filepath.IsAbs 必须为 true
4. Clean → ToSlash → 去尾部分隔符
5. 目标与每个 root 分别 EvalSymlinks（解析 junction / symlink）
6. 用 filepath.Rel 判定包含；Rel 报错 → 拒绝
7. 目录必须真实存在且是目录
8. git rev-parse --is-inside-work-tree 必须为 "true"
9. git rev-parse --show-toplevel 必须等于 root_path
```

### 7.2 为什么用 `filepath.Rel` 而不是前缀比较

实测（2026-12-08）：

| root | target | 前缀比较 | `Rel` | 正确结论 |
|---|---|---|---|---|
| `D:\.AcmpJob` | `D:\.AcmpJobX\proj` | 误判通过 | `..\AcmpJobX\proj` | 拒绝 |
| `D:\.AcmpJob` | `D:\.AcmpJob\proj` | 通过 | `proj` | 允许 |
| `D:\.AcmpJob` | `D:\` | — | `..` | 拒绝 |
| `D:\.AcmpJob` | `\\server\share\x` | — | 报错 | 拒绝 |

```go
relativePath, err := filepath.Rel(rootPath, targetPath)
if err != nil {
    return errDeny   // 跨卷 / UNC / 不同根 → 拒绝，不 fallback
}
if relativePath == ".." ||
   strings.HasPrefix(relativePath, ".."+string(filepath.Separator)) ||
   filepath.IsAbs(relativePath) {
    return errDeny
}
```

### 7.3 Worktree 判定

**不要用「`.git` 是否目录」判断仓库**。实测：

```text
主仓库  main-repo\.git  → 目录
worktree wt-branch\.git → 文件，内容 "gitdir: C:/.../.git/worktrees/wt-branch"
```

必须用 git 自己回答：

```text
git rev-parse --is-inside-work-tree   → 必须 "true"
git rev-parse --show-toplevel         → 必须等于 root_path
git rev-parse --git-dir               → 含 /worktrees/ 则为 worktree
```

`--show-toplevel` 必须等于 `root_path`：传入子目录时 `git diff` 会覆盖整个仓库，与预期不符。

### 7.4 junction / 符号链接的风险窗口（必须承认）

`EvalSymlinks` 与后续的 `cmd.Dir` 之间存在 TOCTOU 窗口：验证时路径指向 A，执行时可能已被改为指向 B。

- 窗口期内的攻击者需要能**在本机修改该 junction**，即已拥有与本机用户同等的权限。在这种情况下，本项目的一切防护都无意义（本机同权限进程本来就能直接改文件）。
- 因此**不为此引入复杂的句柄级校验**。但必须：
  1. 验证发生在**启动子进程之前的同一段代码里**，不缓存验证结果跨任务使用。
  2. 项目目录**不允许**是本平台自身的工作目录（防止 Agent 改自己）。
  3. 验证失败一律任务 failed + 审计，不降级为警告。
- 记录在案：这是一条**已知的、被接受的**残余风险，写在 `security-design.md` 3.5。

## 8. Prompt 组装

```text
你是本项目唯一的执行 Agent。严格按任务说明工作。

## 运行环境
- 项目根目录：<root>
- 平台：Windows
- 禁止：git push / git commit / 删除项目目录 / 修改系统环境变量 / 读取系统凭据
- 项目规则文件：项目根目录的 AGENTS.md（必须先读）

## 任务
<title>

## 任务说明
<description>

## 上一轮验收意见（若有）
<review_note>

## 交付要求
1. 只修改与任务相关的文件。
2. 每完成一步在本机执行必要的构建/测试命令验证。
3. 结束前用 3–5 行总结：改了哪些文件、为什么、验证结果。
```

三个要点：

- **禁止项写进 prompt 只是让模型配合，不是安全边界**。真正的边界是 OpenCode 的 permissions 规则与 Worker 的路径校验。
- **要求先读 AGENTS.md**：项目规则由项目自己定义。
- **`review_note` 单独成段**：这是 reject 后重做的关键输入，混在任务说明里容易被忽略。

## 9. 命令执行管控

### 9.1 `--auto` 下 `ask` 会被自动拒绝（已实测）

v2.2.5 实测：配置 `{"permissions":[{"action":"shell","resource":"*","effect":"ask"}]}` 后执行 `opencode run`，输出：

```text
! permission requested: shell (echo hello); auto-rejecting
tool shell state.status = error
error: "This non-interactive run cannot ask the user for permission,
        so the request was rejected. Continue without this action."
```

结论：

1. 非交互 `run` 模式下**不存在「等待人工批准」**。`ask` 立即变拒绝，会话继续。
2. 模型被拒后可能**换一条路绕过去**（实测改为建议用户自己执行）。「拒绝」≠「意图消失」。
3. 想要真实审批只能用 `opencode serve`。

### 9.2 两种执行模式

| | `pre_authorize`（默认） | `interactive` |
|---|---|---|
| 启动 | `opencode run "<prompt>" --format json` | `opencode serve` + `POST /api/session/{id}/prompt` |
| 权限 | `opencode.jsonc` 的 allow/deny | 同左，`ask` 会挂起等回复 |
| 执行中审批 | **不可能** | 可能（经 Hub 转人工） |
| 复杂度 | 低 | 高（长驻进程、随机密码、事件订阅、退出清理） |

任务创建时用 `approval_mode` 选择，默认 `pre_authorize`。

### 9.3 `opencode serve` 的真实接口（已实测）

```powershell
opencode serve --hostname 127.0.0.1 --port <port>
# stdout: server listening on http://127.0.0.1:<port>
#         server password <43 字符随机串>
```

| 用途 | 方法与路径 | 鉴权 |
|---|---|---|
| 创建会话 | `POST /api/session` | Basic |
| 发消息 | `POST /api/session/{id}/prompt` | Basic |
| 待批准列表 | `GET /api/permission/request` | Basic |
| 会话内权限 | `GET /api/session/{id}/permission` | Basic |
| 回复权限 | `POST /api/session/{id}/permission/{reqID}/reply` | Basic |
| 事件流 | `GET /api/event` | Basic |
| 打断 | `POST /api/session/{id}/interrupt` | Basic |

**鉴权是 HTTP Basic，用户名固定 `opencode`，密码来自 serve 的 stdout。** 实测 Bearer 无效。密码每次启动随机，必须解析 stdout。

`reply` 取值只有 `once` / `always` / `reject`。**本项目只用 `once` 与 `reject`**：`always` 会把规则持久化到项目配置，等于这次批准永久生效。

完整链路：

```text
1. 启动 serve（cwd = 项目根目录），解析 stdout 拿 password
2. POST /api/session 创建会话
3. 后台订阅 GET /api/event
4. POST /api/session/{id}/prompt 发任务
5. 收到 permission 请求 →
     取 external_request_id（来自事件里的 requestID）
     POST /worker/tasks/{id}/approvals {execution_id, claim_token, external_request_id, action, risk_level}
     长轮询 GET /worker/tasks/{id}/approvals/{approvalId}/wait
       approved          → reply "once"   → POST /worker/tasks/{id}/approvals/{aid}/reply-confirm {reply_status:"once"}
       rejected/expired/cancelled → reply "reject" → reply-confirm {reply_status:"reject"}
       pending（超时）    → 继续长轮询，但总时长受租约与 run_timeout 约束（不自创 task_timeout）
6. 会话空闲 → 采集产物 → 上报 review
7. 关闭 serve（仅当本任务自己启动的）
```

#### 审批链路的三个必须遵守的点

1. **`reply "once"` 之后必须上报 reply-confirm**。
   Hub 靠 `reply_confirmed_at` 判断「批准是否真的到位」。只 reply 不上报，Hub 会在超时后判本轮失败（`approval_not_delivered`），即使命令其实已经跑过了。

2. **reply-confirm 失败要重试，但不能改变内容**。
   接口是幂等的（首次写入胜出），所以安全重试。但如果重试时 `reply_status` 与首发不同，说明本地状态错乱了——记 `ERROR` 并停止上报，等人工排查。

3. **失租后不再回复权限请求**。
   若长轮询返回 `execution_ended`，或心跳收到 `abandon_task_ids` 含本任务，立即进入第 11 节的止血流程：杀进程树 → 清队列 → 退出。此时**不要**再对 OpenCode 的 permission 请求做任何 reply——那个 exec 已经不属于你了。

#### 一个容易忽略的窗口

```text
T+0   长轮询返回 approved
T+1   Worker 正在执行 POST /api/session/{id}/permission/{reqID}/reply
T+1   （同时）Hub 侧该 execution 因租约过期被回收
T+2   Worker 发现 reply-confirm 返回 409 execution_ended
```

此时命令**可能已经被批准执行**（reply 成功了），但 Hub 认为该轮已结束。这是可以接受的：

- 该轮的所有上报都会被拒，结果不会污染任务。
- 旧 Worker 收到 409 后杀进程树，命令即使开始执行也会被中断。
- 审计记录 `execution.late_report_rejected`，可追溯。

不能接受的是「旧 Worker 不杀进程继续跑」——那由第 11 节的止血逻辑保证。

**必须先确认「cwd = 项目根」**：实测不带目录创建 session 时，服务端用了自己的 cwd（本机测试环境为当前用户主目录）。Worker 必须在启动 serve 时设置进程 cwd，或确认有支持指定目录的参数（见 14.6 未决项）。

### 9.4 `pre_authorize` 的权限规则

**归属（第三轮定案）：Hub 提供模板内容，Worker 负责检查、备份与写入。Hub 不访问项目目录。**

Worker 在启动任务前执行「配置就绪」步骤：

```text
1. GET /api/v1/projects/{id}/opencode-config
   → 拿到 {template_version, content, content_sha256, target_path}

2. 校验（任一失败即中止，任务 failed）：
   · target_path 是单层文件名，不含分隔符/`..`/绝对路径
   · SHA256(content) == content_sha256
   · content 是合法 JSON(C) 且含 permissions 数组
   · content 不含疑似密钥（sk- / agent_ / enr_ / mcp_ / ghp_）

3. 检查项目目录：
   · 不存在         → 写入，status=created
   · 已存在且哈希相同 → 不写，status=unchanged
   · 已存在且哈希不同 → **默认不覆盖**，status=conflict，上报后任务 failed
                        除非任务/项目上显式授权覆盖 → 备份后写入，status=updated

4. 写入方式：opencode.jsonc.tmp → fsync → os.Rename（原子）

5. POST /api/v1/worker/projects/{id}/opencode-config/report
```

**为什么 Worker 是唯一写入方**：只有 Worker 能做 junction 校验、能感知文件被占用、能看到真实文件系统状态。Hub 一旦能写项目文件，白名单校验就失去意义（见 `security-design.md` §2）。

**默认不覆盖的意义**：用户可能手工调过权限规则。静默覆盖会破坏改动且无人知晓，所以冲突时必须由人明确授权。

模板内容如下（由 Hub 生成，Worker 原样写入）：

```jsonc
{
  "$schema": "https://opencode.ai/config.json",
  "permissions": [
    { "action": "external_directory", "resource": "*", "effect": "deny" },
    { "action": "external_directory", "resource": "<allowed_root>/*", "effect": "allow" },

    { "action": "shell", "resource": "*", "effect": "allow" },
    { "action": "shell", "resource": "git push *", "effect": "deny" },
    { "action": "shell", "resource": "git commit *", "effect": "deny" },
    { "action": "shell", "resource": "git reset --hard *", "effect": "deny" },
    { "action": "shell", "resource": "git clean *", "effect": "deny" },
    { "action": "shell", "resource": "rm -rf *", "effect": "deny" },
    { "action": "shell", "resource": "del /s *", "effect": "deny" },
    { "action": "shell", "resource": "format *", "effect": "deny" },
    { "action": "shell", "resource": "shutdown *", "effect": "deny" },
    { "action": "shell", "resource": "reg add *", "effect": "deny" },
    { "action": "shell", "resource": "setx *", "effect": "deny" },
    { "action": "shell", "resource": "schtasks *", "effect": "deny" },

    { "action": "read", "resource": "*.env", "effect": "deny" },
    { "action": "read", "resource": "*.env.*", "effect": "deny" },
    { "action": "read", "resource": "**/id_rsa*", "effect": "deny" },
    { "action": "read", "resource": "**/.aws/**", "effect": "deny" }
  ]
}
```

规则要点：

- **后者覆盖前者**（last match wins）。
- 先 deny `external_directory` 再放行根目录；顺序反了会把整个根都拒掉。
- `git commit` 也 deny：本项目不自动提交。
- **模板中不含任何密钥**：OpenCode 的模型凭据由它自己的存储管理，不需要也不应该写进项目配置。
- 若项目已有自定义的 `opencode.jsonc`，Worker 不覆盖，改为上报 `conflict` 等人工授权。

### 9.5 命令审计

| 来源 | 提取 | 落库 |
|---|---|---|
| `tool_use.tool == "shell"/"bash"` | `state.input.command`、`state.output`、`state.error`、`state.status` | `task_commands` |
| `tool_use.tool == "edit"/"write"` | `state.input.path` | `task_commands`（`tool=edit`） |
| 权限事件（interactive） | `external_request_id`、决策 | `task_approvals` + `task_commands.approval_id` |
| Worker 自身 git/test | 固定命令与退出码 | `task_commands`（`tool=worker`） |

Hub 只存储与展示，不解析命令做安全决策。理由：判断放在有执行上下文的一侧（Worker + OpenCode 权限层），Hub 只负责留痕。

## 10. 取消与进程树终止

### 10.1 取消来源与行为

| 来源 | 触发点 | 行为 |
|---|---|---|
| 人工取消 | 心跳 `cancel_task_ids` | 杀进程树 → 采现场 → 上报 `cancelled` |
| 租约丢失 | 心跳 `abandon_task_ids` | 杀进程树 → **不上报**（已无权） |
| 本地超时 | `min(剩余租约, run_timeout_seconds)` | 杀进程树 → 上报 `failed`/timeout |
| Ctrl+C | 信号 | 杀进程树 → `release` → 退出 |
| Hub 强制取消 | 宽限期超时后已改状态 | 下次上报得 409 → 丢弃本地结果 |

### 10.2 进程树终止（Windows）

只 `cmd.Process.Kill()` 会留孤儿：OpenCode 的 shell 工具会再拉 `powershell.exe` / `cmd.exe` / `node.exe`，这些孤儿继续跑测试、继续写文件。

**方案 A：Job Object（推荐）**

```text
CreateJobObject
SetInformationJobObject(JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)
子进程以 CREATE_SUSPENDED 创建 → AssignProcessToJobObject → ResumeThread
终止：TerminateJobObject，或关句柄（KILL_ON_JOB_CLOSE 连带杀全部成员）
```

优点：内核级，子进程默认无法逃逸。缺点：需要 `golang.org/x/sys/windows`，并正确处理 CREATE_SUSPENDED 时序。

**方案 B：`taskkill /T /F /PID <pid>`**

简单，但靠遍历进程树，存在「遍历瞬间创建新进程」的竞态。

V0.1 允许先用 B 跑通，但**必须实测无残留**，否则升级到 A：

```powershell
# 取消后检查：必须为空
Get-CimInstance Win32_Process | Where-Object { $_.ParentProcessId -eq $killedPid }
```

### 10.3 取消后的上报约定

```text
1. 先杀进程树，再上报（顺序不可反）
2. 杀完采集一次 git status 作为「取消现场」→ artifact cancelled_snapshot
3. 上报 status=cancelled，error_code="cancelled_by_user" 或 "lease_lost"
4. 租约丢失的情况什么都不报
```

取消**不回滚代码**。理由：回滚需要判断哪些改动是本次引入的，而任务可能中途被打断、文件可能被人同时编辑——自动回滚的风险高于收益。取消只负责停手。

## 11. 迟到上报（关键契约）

Hub 对每个上报都校验 `execution_id`。三种失败：

| 错误码 | 含义 | Worker 行为 |
|---|---|---|
| 409 `execution_ended` | 该轮已结束（被取消/回收/已 review） | **停止上报**，丢弃本地待上报队列中该 execution 的所有条目，记本地 warn |
| 409 `execution_mismatch` | 不是任务当前轮次 | 同上 |
| 409 `lease_expired` / `not_lease_holder` | 租约已易主 | 同上 |

**Worker 必须实现的「止血」逻辑**：

```text
收到上述任一 409 →
  1. 立即杀进程树（若还在跑）
  2. 清空该 execution 的待上报队列（logs/steps/commands/artifacts/approval-reply）
  3. 清除内存中的 claim_token 与 execution_id
  4. 记一条本地 warn：execution <id> lost lease, discarding N pending items
  5. **停止对该 execution 的一切后续动作**：
     · 不再对 OpenCode 的 permission 请求做 reply
     · 不再上报任何状态
     · 不再复用该 serve 会话
  6. 回到主循环继续 claim
```

这条逻辑的意义：**取消超时后 Worker 可能仍在执行**。Hub 已经强制取消并清理了 execution，如果 Worker 继续上报，会污染一个已经结束的轮次。所以不是「Hub 拒绝就够了」，Worker 必须主动停手。

**特别注意第 5 条**：止血之后如果还去 reply OpenCode 的 permission 请求，等于在为一个已经不属于自己的 execution 授权执行命令。这是最坏的情况——Hub 认为该轮已结束，而实际命令被执行了。

对应的 Hub 侧审计事件：`execution.late_report_rejected`。

#### 止血与审批的交互（第二轮新增，见 `architecture.md` §5.3.1）

失租时若该轮还有 `pending` 审批，Hub 会在结束 execution 的同一事务里把它置 `cancelled`。
Worker 侧的表现是：下一次长轮询立刻返回 `status="cancelled"`。

此时 Worker **必须**：

1. 对 OpenCode 回复 `reject`（让挂起的命令不要执行）——这是一次例外，因为「拒绝」是安全方向。
2. 仍然上报 reply-confirm（`reply_status: "reject"`），让 Hub 记录这次拒绝。
3. 然后执行止血：杀进程树、清队列。

**为什么拒绝可以上报而批准不行**：拒绝的结果是「不执行」，即使它落在已结束的轮次上，也不会造成任何实际影响；而批准会让命令真的跑起来。安全方向与危险方向的幂等要求是不对称的。

### 11.1 实例：「取消超时后 Worker 仍可能执行」的完整链条

```text
T+0    人工取消 → Hub 置 cancel_requested=1，返回 202
T+5    Worker 心跳（假设网络正常）→ 收到 cancel_task_ids → 杀进程 → 上报 cancelled
        （正常路径，一般 10 秒内完成）

异常路径：
T+0    人工取消
T+0~60 Worker 网络断开，心跳失败 → 收不到 cancel
T+60   Hub 超过 cancel_grace_seconds → 强制结束 execution，任务 cancelled
T+90   Worker 网络恢复，子进程还在跑，继续 POST /logs
       → 409 execution_ended
       → Worker 按 11 节逻辑：杀子进程、清队列、记 warn
```

若 Worker 从未实现 11 节逻辑，则会出现「任务已 cancelled，但 Agent 仍在改代码」——这是必须防的真实场景。风险窗口上限 = `cancel_grace_seconds` + `lease_seconds`。所以 `cancel_grace_seconds` 不应设得过大。

## 12. 失败与重试

| 情况 | Worker 行为 | 任务状态 |
|---|---|---|
| 路径/Git 验证失败 | 上报 + 审计，不启子进程 | failed（`error_code` 明确） |
| OpenCode 启动失败 | 上报 stderr | failed |
| 退出码非 0 | 上报 stderr + diff（若有） | failed |
| 执行超时 | 杀进程树 → 上报 | failed/timeout |
| 上报失败（网络） | 本地重试 5 次指数退避，仍失败写 `pending-reports/` | Hub 侧由租约回收 |
| 心跳 `disabled` | 完成当前任务后不再领取 | — |
| 心跳 `cancel_task_ids` | 杀进程树 → 上报 cancelled | cancelled |
| 心跳 `abandon_task_ids` | 杀进程树 → 不上报 | Hub 已处理 |
| 收到 409（execution 类） | 见第 11 节 | — |

`pending-reports/<execution_id>.json` 在启动时补发；若 Hub 返回 409 则丢弃（说明该轮已结束，重放无意义）。

## 13. 目录结构

```text
workers/windows/
├── main.go                     装配：配置、锁、配对、循环（含 run 自动执行入口）
├── run_loop.go                 P3 W1 主循环：Claim→Runner→回传
├── config.go                   配置加载
├── internal/
│   ├── client/                 Hub HTTP 客户端（重试、Token、心跳续租）
│   ├── credentials/            凭据读写（收紧 ACL、原子替换）
│   ├── verify/                 路径 + Git 工作区验证（权威实现）
│   ├── opencode/
│   │   ├── run.go              pre_authorize 模式
│   │   ├── serve.go            interactive 模式 + Basic Auth
│   │   ├── permissions.go      权限请求 → Hub 审批 → reply
│   │   ├── proc_windows.go     Job Object / taskkill 进程树终止
│   │   └── parse.go            JSONL / 事件解析
│   ├── collect/                git status / diff / HEAD / is_worktree
│   ├── redact/                 日志脱敏
│   └── report/                 批量上报队列 + 待上报落盘 + 失租清理
└── worker.example.json
```

## 13.1 实现状态（P3 W1，2026-12-11）

> 与代码 `workers/windows/run_loop.go` / `main.go` 的 `run` 命令对齐；只记已落地能力，不把设计目标写成已完成。

**已实现（`agent-worker run`）**：

- 自动轮询：`Claim → Start → Runner(opencode run) → Collector(JSONL 落盘) → Flush → Complete/Fail/Release`，`capacity=1` 由同步主循环 + `execstate` 占用 + Runner 单活动三重守卫；本地槽位忙时在 Claim **之前**拦截（不发 Claim），防泄漏 execution。
- 续租：单一 goroutine 按 `lease_renew_seconds` 串行调 `Renew`，成功才用 Hub 返回的 `lease_expires_at` 刷新本地截止并落盘；`cancel_requested` / 租约丢失（`execution_ended`/`lease_expired`/`not_lease_holder`/`execution_not_found`）时取消 Runner 并安全收尾；LOST 后不作有效 Complete/Fail 上报，迟到结果只记录不覆盖新状态。无 fencing token 的双执行窗口不可消除（U1），Worker 不声称已消除。
- 回传顺序：`Finalize → Flush(有界) → 结束报告` 不可颠倒；Flush 未达 Hub 确认不宣称成功，降级 `Fail(upload_incomplete)`（取消优先于上传失败分类）；退码 0 / `OutcomeCompleted` 不能解除 U2 的 `approved` fail-closed（`failed(approval_delivery_unknown)`，取消优先落 `cancelled`），Hub 状态机仍是决定方。
- 路径交集：Hub 返回 `root_path` 经 `verify.ValidateProjectRoot`（真实路径 + `filepath.Rel`）通过才执行；越界直接 `Fail(project_outside_allowed_roots)` 不启动子进程。产物策略拒绝越界/`DataDir` 内/敏感文件（Collector 内置）。
- 关停：父信号取消标记本轮 shutdown，取消 Runner 后走 `Release`（不伪造完成）；进程中途重启后旧轮次 Claim Token 不落盘不可恢复，启动 `run` 时明确拒绝并提示由 Hub 租约 Sweep 回收，不伪装续跑。
- Prompt/模型映射：Prompt = 任务 `description`（空用 `title`，两者皆空明确失败不编造）；模型 = Hub `task.model`（空用配置 `default_model`，仍空明确失败不假定模型名）。

**已测试（真实 Hub + 本地 Runner 替身，验 DB 终态）**：happy path → `review`；工具失败（exit 0）→ `failed(tool_failed)`；取消（Renew 观察 `cancel_requested`）→ `cancelled`；空队列/Claim 未知不启 Runner；上传失败不伪造成成功；LOST 不 Complete；槽位忙不双启；关停 Release。Windows Job Object 进程树终止、JSONL 解析与上传重试等组件另有单元测试（见 `run_loop_test.go` 与各 `internal/*_test.go`）。

**仅有接口 / 尚未实现（P4 及以后，W1 不做）**：OpenCode Serve 启动管理、Serve SSE 订阅、`permission.asked`/`permission.replied` 处理、permission reconciliation、Hub–Serve 完整审批桥接、把 `tool.success`/`tool.failed` 变可信确认协议、`always` 自动审批、ChatGPT 网页直控本地 Worker 的远程 MCP、P5 Hardening。文档的 `interactive` 流程、§9/§14.6 Serve 实测项仍待 P4 以真实样本验收，不得当作已实现。

## 14. 实测结论与待验证事项

### 14.1 `opencode models` 冷启动返回不完整（2026-12-08，v2.2.5）

从 Go 调 `opencode models`，首次常返回 **0 行**，第二次 102 行，第三次起 141 行。PowerShell 手动执行不复现（缓存已预热）。

两个必须做的：

1. **显式给空 stdin**：`command.Stdin = strings.NewReader("")`。stdin 为 nil 时子进程拿到无效句柄，opencode 提前退出并返回 0 字节（退出码仍 0）。
2. **重试达阈值**：行数 > 10，最多 4 次、间隔 700ms。

### 14.2 非交互 `run` 下 `ask` 自动拒绝（2026-12-08，v2.2.5）

见 9.1。结论：执行中审批必须用 `serve`。

### 14.3 `opencode serve` 鉴权与权限 API（2026-12-08，v2.2.5）

| 探测 | 结果 |
|---|---|
| `GET /api/info` 无凭据 | 401 |
| `Authorization: Bearer <password>` | **401**（无效） |
| `-u opencode:<password>` | **200** |
| `GET /api/permission/request` | 200，返回待批准列表 |
| `POST /api/session/{id}/permission/{reqID}/reply` | 路由存在 |

### 14.4 Git worktree 的 `.git` 是文件（2026-12-08）

主仓库 `.git` 是目录；worktree `.git` 是文件，内容 `gitdir: ...`。必须用 `git rev-parse --is-inside-work-tree`。

### 14.5 `filepath.Rel` 的包含判定（2026-12-08）

见 7.2。`Rel` 报错即拒绝，不 fallback。

### 14.6 仍需验证（阻塞第三阶段）

1. **进程树终止是否留孤儿**：Job Object 与 taskkill 各实测一次。
2. **`interactive` 全链路**：serve → session → prompt → 捕获 permission 事件 → reply `once` → 会话继续。
3. **长任务 stdout 是否流式**：若被缓冲到结束才输出，实时日志失效，需改订阅 `GET /api/event`。
4. **是否需要 `--standalone`**：避免连到桌面版后台服务导致并发污染。
5. **`opencode serve` 的项目目录绑定**：实测不带目录创建 session 时用了服务进程 cwd。需要确认：能否在创建 session 时指定目录，还是只能靠启动 serve 时的 cwd。
6. **权限事件在 `GET /api/event` 里的形态**：需抓一次真实样本，确认 `requestID` 与 `sessionID` 的对应，以及如何从中提取 `external_request_id`。

### 14.7 已决策（第三轮收尾）

**`opencode.jsonc` 的写入方已定案：Hub 提供模板内容，Worker 负责写入。Hub 不访问项目目录。**

| 项 | 结论 |
|---|---|
| 模板生成 | Hub（`GET /projects/{id}/opencode-config` 返回文本 + 哈希 + 版本） |
| 文件检查与写入 | Worker（含路径校验、内容校验、备份、原子替换） |
| 默认行为 | **不覆盖**已有配置；冲突时上报 `status=conflict` 等人工授权 |
| 结果上报 | Worker → `POST /worker/projects/{id}/opencode-config/report` |
| 密钥 | 模板不含任何密钥；审计只记 `content_sha256`，不记内容 |

详见 `api-design.md` §2.1.1 与本文件 §9.4。
