# API 设计

Base URL：`http://127.0.0.1:8765/api/v1`
所有请求/响应 `application/json; charset=utf-8`（文件上传除外，见 4.12）。

> **第二轮修订（2026-12-08）核心变化**
> 1. 引入 `execution_id`：所有执行过程写入都必须携带。旧 `execution` 的上报一律 409。
> 2. **`claim_token` 只存哈希**，明文仅在领取响应出现一次（废弃 ADR-0010，见 ADR-0011）。
> 3. 任务验收改用 `POST /tasks/{id}/review/approve|reject`，与危险操作审批（`/approvals/{id}/decide`）彻底分路径。
> 4. 增量查询改为 `(updated_at, id)` 复合游标 + `next_cursor` / `has_more`。
> 5. 产物上传引入客户端生成 `artifact_id` 实现幂等。
> 6. `projects.root_path` 在 V0.1 不可修改。

## 1. 通用约定

### 1.1 端点分类与鉴权

| 前缀 | 鉴权 | 使用者 |
|---|---|---|
| `/api/v1/worker/enroll` | 配对凭据（`enr_`） | 新 Worker |
| `/api/v1/worker/*`（其余） | `Authorization: Bearer <agent_token>` | 已配对 Worker |
| `/api/v1/*`（控制台） | 无 Token，强制 Host + Origin 校验 | 控制台 |
| `/api/v1/mcp/*` | `Authorization: Bearer <mcp_token>` + scope | 远程 MCP（V0.1 未启用） |
| `/mcp`（stdio） | 无（进程内管道） | 本机 MCP 客户端（第五阶段） |

**Worker 端点从不信任请求体里的 `agent_id`**：身份一律从 Token 解析并注入 context。请求体里出现 `agent_id` 时忽略（不报错，避免旧客户端失败），但绝不采用其值。

### 1.2 时间格式

唯一格式：UTC，RFC3339，固定三位毫秒，`Z` 结尾。

```text
2026-12-08T03:14:15.926Z
```

Go 常量 `2006-01-02T15:04:05.000Z07:00`。接收方兼容无毫秒形式，输出一律三位毫秒。

### 1.3 ID 与凭据格式

| 类型 | 格式 | 前缀 |
|---|---|---|
| 实体主键（project/agent/task/step/log/artifact/approval/enrollment） | UUIDv7，小写带连字符 | 无 |
| **执行轮次 `execution_id`** | UUIDv7 | 无 |
| Agent Token | base64url(32B) | `agent_` |
| Claim Token | base64url(32B) | `ct_` |
| Enrollment Token | base64url(32B) | `enr_` |
| MCP Token | base64url(32B) | `mcp_` |

不接受客户端生成的 ID，**唯一例外是 `artifact_id`**：上传接口要求客户端生成，用于上传幂等（见 4.12）。

### 1.4 响应结构

```json
{ "items": [ ... ], "has_more": true, "next_cursor": "MjAyNi0xMi0wOC4uLnwwMTkz..." }
```

错误统一，必带 `request_id`：

```json
{
  "error": {
    "code": "lease_expired",
    "message": "claim token is no longer valid for this task",
    "details": { "task_id": "01937...", "execution_id": "01937..." },
    "request_id": "019372a1-..."
  }
}
```

### 1.5 错误码总表

| HTTP | code | 场景 |
|---|---|---|
| 400 | `invalid_request` | JSON 解析失败、字段类型错、缺必填、`root_path` 修改尝试 |
| 401 | `unauthorized` | Token 缺失/格式错/哈希不匹配 |
| 401 | `token_revoked` | Token 正确但 Agent 已停用或已轮换 |
| 403 | `forbidden` | 路径不在白名单、Agent 无权操作该任务 |
| 403 | `origin_forbidden` | Host / Origin 不在允许集合（含 DNS rebinding） |
| 404 | `not_found` | 资源不存在 |
| 409 | `invalid_transition` | 状态机不允许该流转 |
| 409 | `already_claimed` | 任务已被其他 Agent 领取且租约有效 |
| 409 | `lease_expired` | 该 execution 的租约已过期（任务已被回收） |
| 409 | `execution_ended` | 该 execution 已结束（**旧轮次的迟到上报**） |
| 409 | `execution_mismatch` | 上报的 `execution_id` 不是任务当前轮次 |
| 409 | `not_lease_holder` | claim_token 与 execution 记录不匹配 |
| 409 | `duplicate_decided` | 审批已被决策（幂等返回时用 200，见 4.10） |
| 409 | `agent_name_taken` | Agent 名称已存在且未停用 |
| 409 | `enrollment_used` | 配对凭据已用尽 |
| 409 | `conflict` | 唯一约束冲突（如项目路径重复、artifact_id 冲突且内容不同） |
| 410 | `enrollment_expired` | 配对凭据过期或已撤销 |
| 413 | `payload_too_large` | 单请求/单条/总容量超限 |
| 422 | `validation_failed` | 业务校验失败（路径格式、模型不在能力列表） |
| 429 | `rate_limited` | 上报过频，带 `Retry-After` |
| 500 | `internal_error` | 未预期错误（不暴露 SQL） |
| 501 | `not_implemented` | **当前开发阶段尚未实现的端点**，见 1.9 |
| 503 | `db_busy` | 数据库锁等待超时 |

### 1.6 分页与增量查询

**普通分页**（列表页）：`?limit=50&offset=0`，`limit` 默认 50、上限 200。

**增量同步**（断线补齐、轮询）用复合游标：

```http
GET /api/v1/tasks?cursor=<next_cursor>&limit=200
```

响应：

```json
{
  "items": [ ... ],
  "has_more": true,
  "next_cursor": "MjAyNi0xMi0wOFQwMzoxMDowNS45MjZafDAxOTM3..."
}
```

规则：

- 首次请求不传 `cursor`，从最早开始按 `(updated_at, id)` 升序返回。
- `next_cursor` 不透明，客户端不得解析或构造，只能原样回传。
- `has_more=false` 时 `next_cursor` 为 `null`，客户端停止并记下最后时间用于下次启动。
- **分页不是一致性快照**：并发更新可能导致记录被跳过（在游标之前更新）或重复出现（在游标之后更新）。客户端必须按 `id` 幂等覆盖。落库细节见 `database-design.md` 第 7 节。

**不再默认返回 `total`**：复合游标下精确总数代价高。需要计数的筛选项用 `?count=true`（只返回 `total`，不带 `items`）。

### 1.7 Host 与 Origin 校验（DNS rebinding 防护）

中间件顺序：`RequestID → Host/Origin 守卫 → 日志 → CORS → 路由`。

1. **Host 校验**：`Host` 的主机名部分必须是 `127.0.0.1` / `localhost` / `::1`。否则 `403 origin_forbidden`，且**不提示**正确主机名。
2. **Origin 校验**：有 `Origin` 头时必须在白名单内（`http://127.0.0.1:5173`、`http://localhost:5173`、`http://127.0.0.1:8765`、`http://localhost:8765`）。无 `Origin`（curl / Worker / 服务端）放行。
3. **CORS**：只精确回显命中来源，`Vary: Origin`，不发 `Access-Control-Allow-Credentials`，**永不用 `*`**。
4. **WebSocket**：同样校验 Host + Origin，在 `Upgrade` 之前拒绝（返回 403 而非 101）。

### 1.8 健康检查（路径与 Base URL 一致性的说明）

```http
GET /healthz  → 200 {"status":"ok","version":"0.1.0","uptime_seconds":123}
GET /readyz   → 200 {"status":"ready","migration_version":3}；503 不可用
```

这两个路径**故意不在 `/api/v1` 下**，理由：

- 运维探针（脚本、将来可能的容器 healthcheck）需要稳定、不随 API 版本变化的路径。
- 它们不返回任何业务数据，不涉及鉴权与版本兼容。

其余所有接口都在 `/api/v1` 下。`/api/v1/system/info` 是**业务视角**的运行状态（含允许目录、来源白名单、事件计数），与 `/healthz`（探针视角）职责不同，两者都要保留。

### 1.9 关于 501 与当前开发阶段

第一阶段代码里所有业务端点返回 `501 not_implemented`，响应体带 `notes` 说明归属阶段：

```json
{
  "error": {
    "code": "not_implemented",
    "message": "task management is not implemented yet",
    "details": { "planned_phase": 2, "path": "/api/v1/tasks" },
    "request_id": "..."
  }
}
```

约定：**501 只在第二阶段进行中短暂存在**。某个端点一旦实现，就不允许再返回 501。控制台对 501 的展示统一为「该功能将在第 N 阶段实现」，与文档路线图一致，不写成「出错了」。

## 2. 项目

```http
GET    /api/v1/projects                     列表（?status=&cursor=）
POST   /api/v1/projects                     创建
GET    /api/v1/projects/{id}                详情
PATCH  /api/v1/projects/{id}                更新（name/description/test_command/status）
DELETE /api/v1/projects/{id}                归档
GET    /api/v1/projects/{id}/git            Worker 回填的 Git 概览
POST   /api/v1/projects/{id}/verify         请求 Worker 重新验证路径（第二阶段）
GET    /api/v1/projects/{id}/opencode-config        获取受控配置模板（Hub 返回内容，不碰项目目录）
POST   /api/v1/worker/projects/{id}/opencode-config/report   Worker 上报写入结果
```

### 2.1 职责划分（关键契约）

路径相关的校验被**明确切成两半**，两边都不重复对方的检查：

| 检查 | Hub | Worker |
|---|---|---|
| 路径格式（绝对路径、无 `..`、无 UNC） | ✅ | ✅（再验一次，双保险） |
| `allowed_roots` 白名单 | ✅ | ✅（本地 ∩ Hub 策略） |
| 重复路径（`root_path_key` 唯一） | ✅ | — |
| 目录真实存在 | ⚠️ 仅尽力而为（Hub 与项目同机时可查） | ✅ **权威** |
| 是 Git 工作区 | ❌ 不执行 git | ✅ 权威 |
| Git 顶层目录 == root_path | ❌ | ✅ 权威 |
| 符号链接 / junction 风险 | ❌ | ✅ 权威 |
| 实际文件读写 | ❌ 永不 | ✅ 独占 |
| **`opencode.jsonc` 写入** | ❌ 只提供模板内容 | ✅ **唯一写入方** |

Hub 侧的「目录存在性」检查是**尽力而为**：Hub 与 Worker 在同一台机器时它有意义（能提前给出友好错误），但不作为安全边界。**安全性由 Worker 的校验负责**，因为只有 Worker 真正打开文件。

### 2.1.1 `opencode.jsonc` 的归属（第三轮定案）

**结论：Hub 提供受控配置模板，Worker 负责全部文件操作。Hub 永不访问项目工作目录。**

这消除了此前「Hub 初始化项目时写入」与「Hub 不碰项目目录」的矛盾。

| 环节 | 负责方 | 具体行为 |
|---|---|---|
| 模板内容定义 | **Hub** | 按项目与策略生成权限规则文本（纯字符串，不落盘到项目） |
| 模板分发 | **Hub** | 通过 API 返回模板内容 + 模板版本号 + 期望的 SHA-256 |
| 项目目录检查 | **Worker** | 检查 `opencode.jsonc` 是否存在、内容是否与模板一致 |
| 创建 / 备份 / 写入 | **Worker** | 临时文件 + 原子替换 |
| 写入结果上报 | **Worker** | 上报实际写入的 SHA-256 与备份路径 |
| 密钥处理 | **双方** | 模板中**不含任何密钥**；密钥由 OpenCode 自主管理 |

#### 获取模板

```http
GET /api/v1/projects/{id}/opencode-config
```

响应：

```json
{
  "template_version": 3,
  "content": "{\n  \"$schema\": \"https://opencode.ai/config.json\",\n  \"permissions\": [ ... ]\n}\n",
  "content_sha256": "a1b2c3d4...",
  "target_path": "opencode.jsonc",
  "notes": "此配置由 Hub 生成。Worker 写入前必须校验 content_sha256。"
}
```

- `target_path` 是**相对路径**（项目根目录下的文件名），Hub 不返回绝对路径。
- `content_sha256` 让 Worker 校验传输过程中内容未被篡改。
- **Hub 不返回密钥**。模板里只有 permissions 规则（allow/deny），是非敏感的策略声明。

#### Worker 的写入流程（六条硬规则）

```text
1. 路径校验：target_path 必须是项目根下的单层文件名
   · 拒绝含路径分隔符、`..`、绝对路径的值
   · 解析符号链接后必须仍等于 <root>/opencode.jsonc
2. 内容校验：
   · SHA256(content) == content_sha256，否则中止并上报失败
   · 必须是合法 JSON(C)，且含 permissions 数组
   · 不得包含疑似密钥（正则扫描 sk- / agent_ / enr_ / mcp_ 等）
3. 默认不覆盖：
   · 文件不存在       → 正常写入
   · 文件存在且哈希相同 → 视为已就绪，不写（status=unchanged）
   · 文件存在且哈希不同 → 中止，上报 status=conflict，要求明确授权
4. 备份：
   · 仅在明确授权覆盖时，把原文件复制为 opencode.jsonc.bak.<timestamp>
   · 备份文件不得进 Git（Worker 在报告中提示 .gitignore 状态）
5. 原子写入：
   · 写 <root>/opencode.jsonc.tmp（同目录，保证 rename 原子）
   · fsync
   · os.Rename(.tmp → opencode.jsonc)
6. 上报结果：
   · POST /api/v1/worker/projects/{id}/opencode-config/report
   · 上报 status / content_sha256 / backup_path / error_code
```

**第 3 条是核心**：默认不覆盖。用户可能手工调整过权限规则（比如临时允许某个命令），静默覆盖会破坏他的改动且无人知晓。必须显式授权才覆盖。

#### 写入结果上报

```http
POST /api/v1/worker/projects/{id}/opencode-config/report
{
  "template_version": 3,
  "content_sha256": "a1b2c3d4...",
  "status": "created",
  "backup_path": "",
  "error_code": "",
  "error_message": ""
}
```

| 字段 | 取值 |
|---|---|
| `status` | `created` / `updated` / `unchanged` / `conflict` / `failed` |
| `backup_path` | 覆盖前的备份相对路径；未覆盖时为空 |
| `error_code` | `hash_mismatch` / `invalid_content` / `secret_detected` / `path_rejected` / `write_failed` / `config_conflict` |

Hub 收到后：

- 写 `projects.policy_version`（仅在 `created` / `updated` / `unchanged` 时）
- 写审计 `project.opencode_config_applied` 或 `project.opencode_config_conflict`
- **审计里只记 `content_sha256` 与 `status`，不记配置内容**

#### 为什么 Hub 不直接写

| 原因 | 说明 |
|---|---|
| 违反核心边界 | 「Hub 不碰项目目录」是 ADR-0002 的第一原则，写配置会打破它 |
| 权限模型失效 | 一旦 Hub 能写项目里的任一文件，白名单校验就形同虚设 |
| Hub 不知道真实文件系统状态 | 只有 Worker 能做 junction 校验、能感知文件被占用 |

### 2.2 创建

```json
{
  "name": "ai-agent-platform",
  "description": "调度平台自身",
  "root_path": "D:\\.AcmpJob\\ai-agent-platform",
  "test_command": "go build ./... && go test ./...",
  "default_branch": "main"
}
```

Hub 校验顺序：

1. `root_path` 非空、绝对路径。
2. 原始输入不含 `..` 组件、不是 UNC / 设备路径 → 否则 422。
3. 规范化后必须在 `allowed_roots` 内 → 否则 403 `forbidden`。
4. `root_path_key`（小写、正斜杠、去尾斜杠）不得重复 → 否则 409 `conflict`。
5. **不**校验 `git`：Hub 不执行 git 命令。

响应中 `verification` 字段说明验证状态：

```json
{
  "id": "01937...",
  "name": "ai-agent-platform",
  "root_path": "D:\\.AcmpJob\\ai-agent-platform",
  "status": "active",
  "verification": {
    "hub_path_exists": true,
    "worker_verified": false,
    "verified_at": null,
    "git_root": "",
    "is_worktree": null,
    "blocking": true
  }
}
```

`blocking=true` 表示「尚未被 Worker 验证，任务可创建但不会被派发」（见 4.4 领取时的 `path_unverified` 处理）。这样避免了「Hub 假装知道是 Git 仓库」的假数据，也避免了「必须等 Worker 在跑才能建项目」的不可用。

### 2.3 root_path 不可修改（V0.1）

```http
PATCH /api/v1/projects/{id}
{ "root_path": "D:\\other" }
→ 400 invalid_request
  {"code":"invalid_request",
   "message":"root_path is immutable in V0.1; archive this project and create a new one"}
```

理由：

- 修改路径会让后续任务静默指向另一份代码，而历史 execution 里保存的是旧路径，审计与 diff 全部对不上。
- 若允许修改，`allowed_roots` 校验必须重跑，且 Worker 的缓存（`git_root`、`verified_at`）全部失效，容易漏掉一个环节。

正确做法：归档旧项目（`DELETE`）→ 创建新项目。历史任务仍指向旧项目，语义清晰。

### 2.4 Git 概览

```http
GET /api/v1/projects/{id}/git
```

```json
{
  "branch": "main",
  "head_commit": "a1b2c3d",
  "is_worktree": false,
  "git_root": "D:\\.AcmpJob\\ai-agent-platform",
  "dirty": true,
  "changed_files": 3,
  "collected_at": "2026-12-08T03:14:15.926Z",
  "stale": false
}
```

缓存超过 5 分钟或 Worker 离线时 `stale=true`，前端显示灰色「数据可能过期」，**不回退到假数据**。

## 3. 任务

```http
GET   /api/v1/tasks?status=&project_id=&agent_id=&cursor=&limit=
POST  /api/v1/tasks
GET   /api/v1/tasks/{id}
GET   /api/v1/tasks/{id}/executions                     所有执行轮次
GET   /api/v1/tasks/{id}/executions/{executionId}       单个轮次详情
POST  /api/v1/tasks/{id}/cancel
POST  /api/v1/tasks/{id}/review/approve                 验收通过 → completed
POST  /api/v1/tasks/{id}/review/reject                  验收不通过 → pending
POST  /api/v1/tasks/{id}/retry                          终态任务复制为新任务
GET   /api/v1/tasks/{id}/logs?execution_id=&after_seq=&limit=
GET   /api/v1/tasks/{id}/steps?execution_id=
GET   /api/v1/tasks/{id}/commands?execution_id=
GET   /api/v1/tasks/{id}/artifacts?execution_id=
GET   /api/v1/tasks/{id}/approvals?execution_id=
POST  /api/v1/tasks/{id}/approvals/{approvalId}/decide
```

### 3.1 创建

```json
{
  "project_id": "01937...",
  "title": "实现项目 CRUD API",
  "description": "## 目标\n...（Markdown）",
  "priority": 60,
  "model": "commandcode/deepseek/deepseek-v4.1-flash",
  "max_attempts": 3,
  "approval_mode": "pre_authorize"
}
```

| 字段 | 规则 |
|---|---|
| `title` | 1–200，去空白后非空 |
| `description` | 1–32000 |
| `priority` | 0–100，默认 50 |
| `max_attempts` | 1–10，默认 3 |
| `project_id` | 存在且 `status=active` |
| `model` | 可空（用 Worker 默认）；非空须 `<provider>/<model>[#variant]` |
| `approval_mode` | `pre_authorize`（默认）/ `interactive` |

### 3.2 状态响应

```json
{
  "id": "01937...",
  "project_id": "01937...",
  "project_name": "ai-agent-platform",
  "agent_id": "01937...",
  "current_execution_id": "01937...",
  "title": "实现项目 CRUD API",
  "priority": 60,
  "status": "running",
  "approval_mode": "pre_authorize",
  "attempt_count": 1,
  "max_attempts": 3,
  "cancel_requested": false,
  "lease_expires_at": "2026-12-08T03:15:00.000Z",
  "claimed_at": "2026-12-08T03:10:00.000Z",
  "started_at": "2026-12-08T03:10:05.000Z",
  "finished_at": null,
  "created_at": "2026-12-08T03:09:00.000Z",
  "updated_at": "2026-12-08T03:10:05.000Z",
  "step_count": 4,
  "pending_approval_count": 0,
  "error_message": "",
  "error_code": ""
}
```

- `lease_expires_at` 现在来自当前 execution（无 active execution 时为 `null`）。
- 列表不含 `description`、`result_summary`。
- `current_execution_id` 是展示用冗余；权威在 `/executions`。

### 3.3 取消（幂等）

```http
POST /api/v1/tasks/{id}/cancel
{ "reason": "需求变更" }
```

| 当前状态 | 行为 | 响应 |
|---|---|---|
| `pending` | 直接 `cancelled`，写 `finished_at` | 200 |
| `claimed` / `running` / `waiting_approval` | 置 `cancel_requested=1`，同时取消该 execution 的 pending 审批 | 202 |
| `review` | 直接 `cancelled`（该轮已结束，无 Worker 可通知） | 200 |
| `cancelled` | 幂等返回 | 200 |
| `completed` / `failed` | 拒绝 | 409 `invalid_transition` |

- **取消优先于释放与回收**：租约清理与 `release` 遇到 `cancel_requested=1` 都以 `cancelled` 收尾，不得回 `pending`。
- Worker 超过 `cancel_grace_seconds` 未确认 → Hub 强制置 `cancelled`，`error_code="cancel_not_acknowledged"`，结束该 execution，写审计。
- `review` 状态取消不需要等 Worker：此时 execution 已 `ended`。

### 3.4 验收（与危险操作审批彻底分离）

```http
POST /api/v1/tasks/{id}/review/approve
{ "note": "改动符合预期" }
```

```http
POST /api/v1/tasks/{id}/review/reject
{ "note": "缺少单元测试，请补上" }
```

| 端点 | 前置 | 结果 |
|---|---|---|
| `/review/approve` | `status=review` | → `completed`，写 `finished_at` |
| `/review/reject` | `status=review` | → `pending`（若 `attempt_count >= max_attempts` 则 → `failed`） |

- `review` 阶段 execution 已 `ended`，`claim_token` 已失效，租约已清除（见 `architecture.md` 4.2）。
- `reject` 的 `note` 写入 `task_logs`（`source=hub`）并保存到 `tasks.review_note`，拼进下一轮 prompt。
- 不提供 `/tasks/{id}/approve`、`/tasks/{id}/reject`（第一轮的旧路径已废弃）。保留 `/tasks/{id}/approvals/{id}/decide` 专用于危险操作。

**为什么必须分开**：两者回答的问题不同（代码质量 vs 单条操作授权），时机不同（执行后 vs 执行中），拒绝后果不同（回队列 vs 任务失败）。同一路径会导致「批准一条命令」被误实现为「任务完成」。

### 3.5 重试与退回是不同语义

| 操作 | 端点 | 允许的前置状态 | 结果 |
|---|---|---|---|
| 退回重做 | `/review/reject` | **仅 `review`** | 同一任务回 `pending`，`attempt_count` 保留，下次领取新建 execution |
| 重试 | `/retry` | **仅终态**（`failed` / `cancelled`） | **复制成新任务**（新 `id`，`attempt_count=0`），原任务不动 |

- `reject` 是「这一轮做错了，同一个人重做」，历史 execution 全部保留。
- `retry` 是「这个任务作废了，重新来一份」，两份任务各自独立。原任务保留全部执行历史，便于对比。

`/retry` 实现为复制而非重置，理由：重置会覆盖原任务的 execution 历史，而「失败过几次、每次怎么失败的」正是复盘材料。

## 4. Worker 端点

### 4.1 首次配对

```http
POST /api/v1/worker/enroll
{
  "enrollment_token": "enr_...",
  "name": "worker-desktop-01",
  "machine_id": "9f2c...",
  "agent_type": "opencode",
  "capabilities": {
    "opencode_version": "2.2.5",
    "models": ["commandcode/deepseek/deepseek-v4.1-flash"],
    "max_concurrency": 1,
    "local_allowed_roots": ["D:\\.AcmpJob"]
  }
}
```

响应（明文 Token 仅此一次）：

```json
{
  "agent_id": "01937...",
  "agent_token": "agent_Xk9mN2pQ...",
  "token_issued_at": "2026-12-08T03:14:15.926Z",
  "policy": {
    "allowed_roots": ["D:/.AcmpJob"],
    "policy_version": 3,
    "lease_seconds": 300,
    "heartbeat_interval_seconds": 10,
    "poll_interval_seconds": 5
  }
}
```

- 同 `name` 且该 Agent 未停用 → `409 agent_name_taken`（**不重置 Token**）。
- 同 `name` 且已停用（`token_hash=''`）→ 接管该行，保留 `agent_id` 与历史归属。
- 每次成功配对写一条 `enrollment_usages`。

### 4.2 心跳与续租

```http
POST /api/v1/worker/heartbeat
{
  "status": "idle|busy",
  "current_task_id": "01937...",
  "current_execution_id": "01937...",
  "claim_token": "ct_..."
}
```

**没有 `agent_id` 字段**——身份来自 Token。

响应：

```json
{
  "server_time": "2026-12-08T03:14:15.926Z",
  "disabled": false,
  "lease_renewed": true,
  "lease_expires_at": "2026-12-08T03:19:15.926Z",
  "abandon_task_ids": [],
  "cancel_task_ids": ["01937..."],
  "pending_approval_ids": ["01937..."],
  "policy": { "allowed_roots": ["D:/.AcmpJob"], "policy_version": 3 },
  "poll_after_seconds": 5
}
```

续租校验顺序（任一失败即不续租，并把任务放进 `abandon_task_ids`）：

1. 无 `current_task_id` → 纯心跳，只更新 `last_seen`。
2. 任务存在。
3. `tasks.agent_id` == Token 对应的 agent_id。
4. `tasks.current_execution_id` == 请求的 `current_execution_id`。
5. 该 execution `status='active'` 且 `claim_token_hash == SHA256(claim_token)`。
6. `tasks.status ∈ (claimed, running, waiting_approval)`（`review` 已结束，不再续租）。
7. 全部通过 → `lease_expires_at = now + lease_seconds`，`heartbeat_at = now`。

Worker 收到 `abandon_task_ids` 含当前任务：杀子进程树，丢弃结果，**不再上报**。

### 4.3 领取任务

```http
POST /api/v1/worker/tasks/claim
{ "capacity": 1 }
```

无任务：`200 {"claim": null, "poll_after_seconds": 5}`。

有任务：

```json
{
  "claim": {
    "task_id": "01937...",
    "execution_id": "01937...",
    "claim_token": "ct_9f8e...",
    "attempt_no": 1,
    "lease_expires_at": "2026-12-08T03:19:15.926Z",
    "task": {
      "title": "...",
      "description": "...",
      "model": "commandcode/deepseek/deepseek-v4.1-flash",
      "approval_mode": "pre_authorize",
      "review_note": "上一轮验收意见"
    },
    "project": {
      "id": "01937...",
      "name": "ai-agent-platform",
      "root_path": "D:\\.AcmpJob\\ai-agent-platform",
      "test_command": "go build ./...",
      "default_branch": "main"
    }
  }
}
```

`claim_token` 明文只在此响应出现一次，Hub 只存 `SHA256(claim_token)`。

领取的服务端顺序与 `model_unavailable` 处理见 `architecture.md` 5.1（含完整伪代码）。关键点：

- **先按模型能力过滤候选任务**，而不是先领再回滚。
- 模型不支持的任务走「标记失败」路径，**不消耗 `attempt_count`**，也不会出现「回滚后又改同一行」的矛盾。

### 4.4 状态上报

```http
POST /api/v1/worker/tasks/{id}/status
{
  "execution_id": "01937...",
  "claim_token": "ct_...",
  "status": "running",
  "result_summary": "",
  "error_message": "",
  "error_code": ""
}
```

校验顺序（每条对应一个错误码）：

| # | 校验 | 失败码 |
|---|---|---|
| 1 | 任务存在 | 404 `not_found` |
| 2 | execution 存在且 `task_id` 匹配 | 409 `execution_mismatch` |
| 3 | execution `status='active'` | 409 `execution_ended` |
| 4 | `SHA256(claim_token)` 匹配 | 409 `not_lease_holder` |
| 5 | 租约未过期 | 409 `lease_expired` |
| 6 | 状态机允许 `current → target` | 409 `invalid_transition` |

副作用：

- 进 `running`：写 `execution.started_at`（首次）、`tasks.started_at`。
- 进 `review`：**结束该 execution**（`status='ended'`, `outcome='review'`, `ended_at`）。租约随 execution 结束而失效——判定依据统一为 `execution.status='ended'`，不依赖租约时间戳比较，避免「时间刚好卡在边界」的歧义。`tasks.finished_at` **不写**（验收前不算完成）。
- 进 `failed` / `cancelled`：结束 execution，并写 `tasks.finished_at`。

> 为什么不用「把 `lease_expires_at` 设成过去时间」来表达结束：那会让「已结束」和「刚好过期」两种状态无法区分。`status='ended'` 是明确的、可索引的、无歧义的判定条件。

### 4.5 日志上报

```http
POST /api/v1/worker/tasks/{id}/logs
{
  "execution_id": "01937...",
  "claim_token": "ct_...",
  "logs": [
    { "seq": 1, "level": "info", "source": "worker", "content": "claim acquired", "created_at": "2026-12-08T03:14:15.926Z" }
  ]
}
```

- `seq` 在本 execution 内从 1 单调递增，`UNIQUE(execution_id, seq)` + `INSERT OR IGNORE`。
- 单次 ≤ 500 条，单条 `content` ≤ 8KB（按 UTF-8 边界截断并加 `…[truncated]`）。
- 响应 `{"accepted": 12, "ignored": 2}`。
- 限流：每 execution 每分钟 5000 条。

### 4.6 步骤上报

```http
POST /api/v1/worker/tasks/{id}/steps
{
  "execution_id": "...",
  "claim_token": "...",
  "steps": [ { "step_index": 1, "step_name": "读取项目结构", "status": "completed", "result": "12 files" } ]
}
```

- `step_index` 在本 execution 内从 1 递增（0 是 Hub 写的 `claimed`）。
- `UNIQUE(execution_id, step_index)`，重复上报 upsert。

### 4.7 命令上报

```http
POST /api/v1/worker/tasks/{id}/commands
{
  "execution_id": "...",
  "claim_token": "...",
  "commands": [
    {
      "command_seq": 1,
      "tool": "shell",
      "command": "go test ./...",
      "working_directory": "D:\\.AcmpJob\\ai-agent-platform",
      "exit_code": 0,
      "output_excerpt": "ok ... 0.32s",
      "started_at": "2026-12-08T03:14:20.000Z",
      "finished_at": "2026-12-08T03:14:21.834Z",
      "approval_id": null,
      "decision": "allowed"
    }
  ]
}
```

`decision`：`allowed` / `approved` / `denied` / `auto_rejected` / `not_executed`。

### 4.8 审批请求

```http
POST /api/v1/worker/tasks/{id}/approvals
{
  "execution_id": "...",
  "claim_token": "...",
  "external_request_id": "perm_req_abc123",
  "action": "shell: git push origin main",
  "description": "Agent 请求推送到远端仓库",
  "risk_level": "high",
  "source": "opencode_permission",
  "timeout_seconds": 600
}
```

- `external_request_id` 是 OpenCode 的 permission request 标识，用于幂等：同一 `(execution_id, external_request_id)` 只创建一条。
- 重复提交 → `200` 返回已有审批（不新建）。
- 只有 `approval_mode=interactive` 的任务才会走到这里（`pre_authorize` 下 OpenCode 的 `ask` 会被自动拒绝，见 `agent-design.md` 14.2）。

### 4.9 等待审批结论（长轮询）

```http
GET /api/v1/worker/tasks/{id}/approvals/{approvalId}/wait?timeout_seconds=25
```

响应：

```json
{
  "approval_id": "01937...",
  "status": "approved",
  "note": "允许本次推送",
  "decided_at": "2026-12-08T03:15:00.000Z"
}
```

**提前返回条件**（任一满足即立即返回，不等到超时）：

| 条件 | 返回 status |
|---|---|
| 已被决策 | `approved` / `rejected` |
| 审批过期 | `expired` |
| 任务被取消（`cancel_requested=1` 或已 `cancelled`） | `cancelled` |
| execution 已结束（租约失效 / 被回收） | `expired`（附 `reason="execution_ended"`） |
| 长轮询超时 | `pending`（客户端继续等或按策略处理） |

Worker 对 `approved` 回复 OpenCode `once`；对 `rejected` / `expired` / `cancelled` 回复 `reject`。

### 4.10 审批决策（控制台）

```http
POST /api/v1/tasks/{id}/approvals/{approvalId}/decide
{ "decision": "approved", "note": "允许本次推送" }
```

#### 生效条件（缺一不可）

决策是一条**带条件的单条 UPDATE**，必须同时满足：

1. 审批 `status='pending'`
2. 审批所属 `execution_id` 对应的 execution **仍为 `status='active'`**
3. 审批的 `execution_id` 属于请求路径中的 `task_id`

```sql
UPDATE task_approvals
   SET status = :decision, decided_by = 'user:local',
       decided_at = :now, decision_note = :note, updated_at = :now
 WHERE id = :approval_id
   AND status = 'pending'
   AND EXISTS (
         SELECT 1 FROM task_executions e
          WHERE e.id = task_approvals.execution_id
            AND e.task_id = :task_id
            AND e.status = 'active'
       );
```

**为什么第 2 条必须在 SQL 里**：如果只校验「审批 pending」，会出现「execution 已被租约回收但审批尚未被清理」的窗口——此时点批准会记录成一个永远无法送达的 `approved`。

#### 响应矩阵

| 情形 | 状态码 | 说明 |
|---|---|---|
| 首次决策成功 | `200` | 记 `decided_at` |
| 重复提交**相同**决策（已 approved 再 approved） | `200` | 幂等，返回当前记录，不改 `decided_at` |
| 提交**不同**决策（已 approved 再 rejected） | `409 duplicate_decided` | |
| 审批已 `expired` / `cancelled` | `409 invalid_transition`，`details.reason="approval_closed"` | |
| execution 已 `ended`（被回收/release/cancel） | `409 invalid_transition`，`details.reason="execution_ended"` | 前端提示「该审批所属执行已结束」 |
| 审批不存在或不属于该 task | `404 not_found` | |

#### 送达证据链

**Hub 必须真正把结论送达 OpenCode**。决策只是写库，真正的「批准」发生在 Worker 调 OpenCode 的 `POST /api/session/{id}/permission/{reqID}/reply` 之后。

```json
{
  "id": "01937...",
  "execution_id": "01937...",
  "status": "approved",
  "decided_at": "2026-12-08T03:15:00.000Z",
  "delivered_at": "2026-12-08T03:15:01.200Z",
  "reply_confirmed_at": "2026-12-08T03:15:01.450Z",
  "reply_status": "once"
}
```

| 字段 | 含义 | 谁写 |
|---|---|---|
| `decided_at` | 人点了按钮，决定已记录 | Hub |
| `delivered_at` | Worker 取走结论（长轮询返回） | Hub（首次返回时） |
| `reply_confirmed_at` / `reply_status` | Worker 确认已回复 OpenCode | Worker 上报 |

- 三个时间戳依次递增；只有 `reply_confirmed_at` 非空才算「已真正送达」。
- **`status=approved` 但 `reply_confirmed_at` 为空时，UI 必须显示「已批准，等待 Worker 送达」**，不能显示「已批准」。
- 若 `decided_at` 后超过 `approval_timeout_seconds` 仍无 `reply_confirmed_at`：
  - 记审计 `approval.reply_unconfirmed`
  - 任务置 `failed`，`error_code="approval_not_delivered"`
  - **不能假设批准已生效**

#### Worker 上报回复确认（幂等）

```http
POST /api/v1/worker/tasks/{id}/approvals/{approvalId}/reply-confirm
{
  "execution_id": "...",
  "claim_token": "...",
  "reply_status": "once",
  "error_message": ""
}
```

- `reply_status` ∈ `once` / `reject`。
- 幂等：首次写入胜出，重复上报不覆盖 `reply_confirmed_at`。
- `execution_id` 不匹配 → `409 execution_mismatch`，审计 `approval.reply_rejected`。
- 若 execution 已 `ended` → `409 execution_ended`（旧 Worker 的迟到确认被拒）。

### 4.11 释放任务

```http
POST /api/v1/worker/tasks/{id}/release
{ "execution_id": "...", "claim_token": "...", "reason": "worker_shutdown" }
```

| 任务状态 | 行为 |
|---|---|
| `claimed` / `running` / **`waiting_approval`** | 结束当前 execution，其 **pending 审批一并置 `cancelled`**，任务回 `pending` |
| 且 `cancel_requested=1` | 任务 → `cancelled`（取消优先） |
| `review` | 409 `execution_ended`（该轮已结束，无需释放） |

**`waiting_approval` 必须支持释放**：Worker 在等待审批时收到关闭信号，若不支持释放，任务会一直卡到租约过期。

**结束 execution 必须同时取消该轮的 pending 审批**：否则会留下「execution 已结束但审批还等人点」的僵尸记录，用户点了批准还得不到任何效果。

### 4.12 产物上报

**小产物（inline）**

```http
POST /api/v1/worker/tasks/{id}/artifacts
{
  "execution_id": "...",
  "claim_token": "...",
  "artifacts": [
    {
      "artifact_id": "01937...",          // 客户端生成 UUIDv7，幂等键
      "artifact_type": "changed_files",
      "content": "src/main.ts\nREADME.md",
      "metadata": { "count": 2 }
    }
  ]
}
```

**大产物（multipart）**

```http
POST /api/v1/worker/tasks/{id}/artifacts/upload
Content-Type: multipart/form-data

execution_id   text
claim_token    text
artifact_id    text        # 客户端生成 UUIDv7
artifact_type  text
metadata       text        # JSON 字符串
file           binary
```

响应（两种方式相同）：

```json
{
  "artifact_id": "01937...",
  "artifact_type": "git_diff",
  "status": "ready",
  "size_bytes": 10485760,
  "sha256": "...",
  "stored_sha256": "...",
  "file_path": "019372a1.../git_diff.bin",
  "duplicate": false
}
```

#### 上传状态机

产物是**跨文件系统与数据库**的两阶段操作，必须有显式状态。数据库侧见 `database-design.md` 2.10。

| 状态 | 含义 | 可读 |
|---|---|---|
| `uploading` | 记录已建，临时文件可能正在写 | ❌ |
| `ready` | 文件已原子落位，SHA-256 校验通过 | ✅ |
| `failed` | 校验失败 / 超时中断，`error_message` 有原因 | ❌ |

**只有 `ready` 可读**。`GET .../content` 遇到 `uploading`/`failed` 一律返回 `404 not_found`（不区分，防止探测内部状态）。

#### 幂等与冲突

| 情形 | 响应 |
|---|---|
| `artifact_id` 不存在 | 走完整上传流程 → `200 {status:"ready", duplicate:false}` |
| 已存在且 `status='ready'`，`sha256` 相同 | `200 {status:"ready", duplicate:true}`，**不写盘** |
| 已存在且 `status='ready'`，`sha256` 不同 | `409 conflict`（同 id 不同内容是客户端 bug，必须暴露） |
| 已存在且 `status='failed'` | **允许重试**：重置为 `uploading`，重写文件 → 成功则 `ready` |
| 已存在且 `status='uploading'`（另一请求正在传） | `409 conflict` + `details.reason="upload_in_progress"`（避免两个请求写同一路径） |
| `stored_sha256 != sha256`（Hub 实算与客户端声明不符） | `409 conflict` + `details.reason="checksum_mismatch"`，记录转 `failed` |

#### 服务端写盘规则（Hub 只操作自己的 `data/artifacts/`）

顺序**不可交换**，且文件 IO 必须在数据库事务**之外**：

```text
1. 校验租约（同 4.4 的 1–5 步：execution 存在、匹配、active、token、未过期）
2. 校验 metadata 是合法 JSON 且 ≤ 16KB → 否则 422
3. 事务 1（短）：INSERT ... status='uploading'，写 upload_started_at
   · 若已存在同 id：按上面的幂等表分支处理，必要时 UPDATE 回 'uploading'
4. 生成服务端文件名：<execution_id>/<artifact_id>.<ext>
   · execution_id 与 artifact_id 都是服务端校验过格式的 UUIDv7，不含路径分隔符
   · 扩展名由服务端按 artifact_type 决定（git_diff → .diff，test_result → .log）
     **绝不采用客户端提供的文件名或扩展名**
5. 流式写入 <最终路径>.tmp（同目录），边写边累加 SHA-256
6. fsync 文件句柄
7. os.Rename(.tmp → 最终路径)          ← 原子
8. 事务 2（短）：UPDATE ... status='ready', stored_sha256=..., size_bytes=..., ready_at=...
```

失败处理：

```text
任一步失败 →
  删除 .tmp（若存在）
  事务 3（短）：UPDATE ... status='failed', error_message=<原因>
  返回对应错误码
```

**为什么 IO 在事务外**：SQLite 单写者 + `busy_timeout(5000)`，把 fsync（可能几十毫秒到数秒）放进事务会让所有其他写操作排队等锁，超过 5 秒就 `SQLITE_BUSY`。

**为什么 `.tmp` 必须与目标同目录**：`os.Rename` 只在同一文件系统内原子。跨盘移动是「复制 + 删除」，中途崩溃会留下半个文件。

#### 崩溃恢复

Hub 启动时与每次 sweep 顺带执行：

```text
1. 超过 upload_timeout_seconds（默认 300s）仍是 uploading 的记录 → status='failed', error_message='upload_interrupted'
2. 清理这些记录的 .tmp 与孤儿最终文件
3. 扫描 data/artifacts/** 与数据库比对，删除无主文件并记审计
```

**不会**把 `uploading` 自动转成 `ready`——在不知道内容是否完整时宣称成功是更坏的选择。

**容量限制**（防止单个 Worker 打爆磁盘）：

| 限制 | 值 | 超限 |
|---|---|---|
| 单条 inline `content` | 256KB | 413 |
| 单文件上传 | 16MB | 413 |
| 单 execution 累计 | 64MB | 413 |
| 全局 `data/artifacts` 总量 | 2GB（可配） | 503 + 提示清理 |

累计计数在事务内递增（只更新数字，不涉及 IO），防止并发上传绕过限制。

**下载**

```http
GET /api/v1/tasks/{id}/artifacts/{artifactId}/content
```

- 校验：调用方为控制台（Host/Origin 已过）或持有该任务的有效 Worker Token。
- 响应：`Content-Type` 按类型（`text/plain; charset=utf-8` 或 `application/octet-stream`），`Content-Disposition: attachment; filename="<artifact_type>.txt"`。
- 支持 `Range`（`Accept-Ranges: bytes`），实现用 `http.ServeContent`。
- **不提供**「按客户端任意路径读取」的能力：路径由服务端从数据库取出，永不来自请求参数。

### 4.13 Git 概览上报

```http
POST /api/v1/worker/projects/{id}/git
{
  "branch": "main",
  "head_commit": "a1b2c3d",
  "is_worktree": false,
  "git_root": "D:\\.AcmpJob\\ai-agent-platform",
  "dirty": true,
  "changed_files": 3
}
```

Hub 缓存到内存（带 `collected_at`），并回填 `projects.git_root` / `verified_at`。

### 4.14 路径验证上报

```http
POST /api/v1/worker/projects/{id}/verification
{
  "verified": true,
  "git_root": "D:\\.AcmpJob\\ai-agent-platform",
  "is_worktree": false,
  "error_code": "",
  "error_message": ""
}
```

失败时 `verified=false`，`error_code` ∈ `path_missing` / `not_git_worktree` / `git_root_mismatch` / `symlink_escape` / `outside_allowed_roots`。Hub 记审计并把项目标记为未验证（`blocking=true`）。

### 4.15 策略同步

```http
GET /api/v1/worker/policy
```

返回 `allowed_roots`、`lease_seconds`、`heartbeat_interval_seconds`、`poll_interval_seconds`、`approval_timeout_seconds`、`policy_version`。

Worker 实际生效的根目录 = **本地配置 ∩ Hub 策略**（取更窄者）。

## 5. Agent 管理（控制台）

```http
GET  /api/v1/agents
GET  /api/v1/agents/{id}
POST /api/v1/agents/{id}/disable
POST /api/v1/agents/{id}/enable
POST /api/v1/agents/{id}/token/rotate
DELETE /api/v1/agents/{id}
GET  /api/v1/enrollments
POST /api/v1/enrollments
DELETE /api/v1/enrollments/{id}
```

### 5.1 enable 不恢复旧 Token

| 操作 | 前置 | 效果 |
|---|---|---|
| `disable` | 任意 | `status=disabled`，`token_hash=''`, `token_revoked_at=now` → 该 Token 立刻 401 |
| `enable` | `status=disabled` | `status=offline`，**`token_hash` 保持空**，`token_valid=false` |
| `token/rotate` | 任意（含 disabled） | 签发新 Token（明文一次），旧 Token 失效 |

Agent 详情与列表都返回：

```json
{
  "id": "01937...",
  "name": "worker-desktop-01",
  "status": "offline",
  "token_valid": false,
  "requires_token_rotation": true,
  "token_issued_at": null,
  "token_revoked_at": "2026-12-08T03:00:00.000Z",
  "token_age_seconds": null,
  "last_seen": "2026-12-08T02:59:00.000Z",
  "current_task_id": null,
  "current_execution_id": null,
  "capabilities": { "opencode_version": "2.2.5", "models": [] }
}
```

- `token_valid`：`token_hash != ''`。
- `requires_token_rotation`：`token_valid == false`（停用后、或从未签发）。控制台据此显示「需轮换 Token」按钮而不是「启用」就完事。

**为什么 enable 不恢复旧 Token**：旧 Token 可能已经泄露到日志、剪贴板或另一台机器。恢复它等于让一次泄露永久有效。启用后必须显式轮换，人有机会重新分发。

### 5.2 配对凭据

```json
POST /api/v1/enrollments
{ "label": "worker-desktop-01", "ttl_hours": 24, "max_uses": 1 }
```

响应（明文仅一次）：

```json
{ "id": "01937...", "enrollment_token": "enr_...", "expires_at": "...", "max_uses": 1 }
```

列表永不返回明文。

## 6. Dashboard 与系统

```http
GET /api/v1/dashboard/summary
```

```json
{
  "projects": { "total": 3, "active": 2 },
  "agents":   { "total": 1, "online": 1, "busy": 0 },
  "tasks":    { "total": 128, "pending": 2, "claimed": 0, "running": 1,
                "waiting_approval": 0, "review": 3, "completed": 110,
                "failed": 10, "cancelled": 2 },
  "executions": { "active": 1 },
  "pending_approvals": 0,
  "recent_tasks": []
}
```

```http
GET  /api/v1/settings
PUT  /api/v1/settings
GET  /api/v1/system/info
GET  /api/v1/system/opencode
GET  /api/v1/system/audit?action=&task_id=&execution_id=&before=&limit=
```

### 6.1 settings 的白名单

| key | 范围 |
|---|---|
| `lease_seconds` | 60–1800 |
| `task_timeout_seconds` | 60–7200 |
| `log_retention_days` | 1–365 |
| `cancel_grace_seconds` | 10–600 |
| `heartbeat_interval_seconds` | 5–60（且 ≤ `lease_seconds/3`） |
| `approval_timeout_seconds` | 60–3600 |
| `lease_sweep_interval_seconds` | 5–300 |

`allowed_roots` 不可通过 API 修改（400，提示改 `configs/hub.json` 并重启）。

### 6.2 /system/info

```json
{
  "version": "0.1.0",
  "start_time": "2026-12-08T03:14:15.926Z",
  "listen_addr": "127.0.0.1:8765",
  "database_path": "D:\\...\\data\\hub.db",
  "migration_version": 3,
  "allowed_roots": ["D:/.AcmpJob"],
  "allowed_origins": ["http://127.0.0.1:5173"],
  "path_checker_ready": true,
  "event": { "subscribers": 1, "dropped": 0, "epoch": "01937...", "seq": 417 },
  "opencode": { "available": true, "version": "2.2.5", "checked_at": "..." }
}
```

**不返回任何凭据**；脱敏在序列化前完成。

## 7. WebSocket

```http
GET /api/v1/ws?since_seq=1234&epoch=01937...
```

校验 Host + Origin（升级前），否则 403 不升级。

### 7.1 事件结构

```json
{
  "type": "task.log",
  "seq": 417,
  "epoch": "01937a2b-...",
  "ts": "2026-12-08T03:14:15.926Z",
  "data": { "task_id": "...", "execution_id": "...", "seq": 12, "level": "info", "content": "..." }
}
```

- `epoch`：Hub 进程实例 ID（启动时生成 UUIDv7）。变化说明重启过，客户端必须丢弃增量并重新同步。
- `seq`：Hub 内单调递增（从 1 开始，重启归零但 `epoch` 会变）。
- 注意区分两个 `seq`：外层 `seq` 是**事件序号**，`data.seq` 是**日志行序号**。

### 7.2 事件类型

| type | data |
|---|---|
| `snapshot` | `{tasks, agents, summary, opencode, execution_active}` |
| `task.created` / `task.updated` | 任务列表结构 |
| `task.log` | `{task_id, execution_id, seq, level, source, content, created_at}` |
| `task.step` | `{task_id, execution_id, step_index, step_name, status}` |
| `task.command` | 命令记录结构 |
| `task.execution.started` | `{task_id, execution_id, attempt_no}` |
| `task.execution.ended` | `{task_id, execution_id, outcome}` |
| `agent.updated` | Agent 结构 |
| `approval.created` / `approval.decided` | 审批结构 / `{approval_id, status}` |
| `system.notice` | `{level, message, code}` |

### 7.3 一致性保证（摘要）

完整伪代码与并发证明见 `architecture.md` 6.2。要点：

- 先 `Subscribe`（缓冲住），再读库生成 snapshot 并取 `last_seq`。
- 发 snapshot（带 `last_seq`）。
- 转发缓冲事件，跳过 `seq <= last_seq`。
- 客户端校验 `seq` 连续；断号即重连并带 `since_seq`。
- `epoch` 变化 → 丢弃本地状态，重新拉 snapshot。

### 7.4 心跳与超时（统一参数）

| 项 | 值 | 说明 |
|---|---|---|
| 服务端 ping 间隔 | 25 秒 | 发 `{"type":"ping"}`，不带 `seq` |
| 客户端 pong 超时 | 40 秒 | 收到 ping 后 40 秒内无任何消息则重连 |
| 服务端读超时 | 70 秒 | 无 pong / 无消息则关闭连接 |
| 客户端重连退避 | 1→2→4→8→10 秒（上限 10） | 指数退避，上限 10 秒 |
| 服务端丢弃阈值 | 500 条 | 单订阅者缓冲满触发主动断开 |

参数关系必须满足：`客户端 pong 超时(40) > 服务端 ping 间隔(25)`，`服务端读超时(70) > 客户端 pong 超时(40)`。第一轮写的是「ping 30 秒 + 客户端 10 秒超时」，这两个数字互相冲突（客户端会在收到下一次 ping 之前就判定超时而重连，造成无限重连循环）。

## 8. MCP（第五阶段）

| 形态 | 传输 | 认证 |
|---|---|---|
| 本机 MCP（首选） | stdio | 无网络 |
| 远程 MCP | HTTPS + SSE | `mcp_` Token + scope |

### 8.1 工具映射

| tool | HTTP | scope |
|---|---|---|
| `list_projects` | `GET /projects` | `project:read` |
| `get_project_status` | `GET /projects/{id}` + `/git` | `project:read` |
| `submit_task` | `POST /tasks` | `task:write` |
| `get_task_status` | `GET /tasks/{id}` | `task:read` |
| `get_task_result` | `GET /tasks/{id}/artifacts?execution_id=` | `task:read` |
| `get_task_logs` | `GET /tasks/{id}/logs` | `task:read` |
| `get_git_diff` | `GET /tasks/{id}/artifacts`（筛 `git_diff`） | `task:read` |
| `run_project_tests` | `POST /tasks` | `task:write` |
| `approve_task` | `POST /tasks/{id}/review/approve` | `task:approve` |
| `cancel_task` | `POST /tasks/{id}/cancel` | `task:write` |

`task:approve` 独立成 scope：能提交任务不等于能批准验收。

### 8.2 三条不可绕过的约束

MCP 是**对外接口**，不是特权通道。以下三条必须成立：

| # | 约束 | 违反后果 |
|---|---|---|
| 1 | MCP handler 复用同一套领域方法，不直接写 SQL | 绕过状态机，产生非法状态 |
| 2 | MCP 的鉴权与 scope 校验在领域方法**之前** | 只读 Token 能提交任务 |
| 3 | `run_project_tests` 生成任务让 Worker 去跑，不直接执行命令 | 打破「只有 Worker 碰项目」的边界 |

具体到实现：

```text
MCP tool 调用
  → 校验 scope（service_tokens.scopes 含所需权限）
  → 调用与 HTTP handler 相同的领域方法（如 task.Create）
  → 领域方法内部照常做状态机校验、租约校验、路径校验
  → 返回结果
```

**不允许**的写法：

```go
// 错：MCP handler 直接操作数据库
func handleSubmitTask(args Args) {
    db.Exec("INSERT INTO tasks ...")   // 跳过状态机与校验
}

// 错：MCP 直接执行项目命令
func handleRunTests(args Args) {
    exec.Command("go", "test", "./...").Run()   // 打破进程边界
}
```

`run_project_tests` 为什么必须走任务链路：Hub 不执行命令是核心架构边界（ADR-0002）。若 MCP 直接跑测试，等于给 Hub 开了一个「执行任意项目命令」的入口，而这条路径完全没有 Worker 侧的白名单与路径校验。

### 8.3 远程 MCP 的启用前提

V0.1 **不启用**远程 MCP。将来启用时必须同时满足：

1. TLS（不能明文）
2. `mcp_` Token + scope
3. `allowed_origins` 显式加入远程域名
4. 审计记录 `service_token_id`

四条缺一不可，写进启用前的检查清单。见 `security-design.md` 7.4。

## 9. 审计

```http
GET /api/v1/system/audit?action=&task_id=&execution_id=&before=&limit=
```

必记 action（写入 `audit_events`，append-only）：

| 类别 | action |
|---|---|
| 凭据 | `enrollment.created` / `enrollment.used` / `enrollment.revoked` / `agent.token.issued` / `agent.token.rotated` / `agent.disabled` / `agent.enabled` |
| 项目 | `project.created` / `project.updated` / `project.archived` / `project.verification_failed` / `project.root_change_rejected` |
| 任务 | `task.created` / `task.cancelled` / `task.approved` / `task.rejected` / `task.retried` |
| 执行轮次 | `execution.claimed` / `execution.started` / `execution.ended` / `execution.abandoned` / `execution.late_report_rejected` |
| 租约 | `lease.recovered` / `lease.force_cancelled` |
| 审批 | `approval.created` / `approval.decided` / `approval.expired` / `approval.cancelled` / `approval.reply_unconfirmed` |
| 安全 | `path.rejected` / `host.rejected` / `origin.rejected` / `command.denied` / `secret_log_scan_hit` |
| 配置 | `settings.updated` |

`execution.late_report_rejected` 必记：它说明有进程在试图写一个已不属于它的轮次，属于安全信号而非普通错误。
