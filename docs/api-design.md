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
| `/api/v1/workers/pairing`、`/api/v1/workers/pair` | 配对凭证（`pair_` 前缀，一次性） | 管理员 / 新 Worker |
| `/api/v1/worker/heartbeat`、`/api/v1/worker/tasks/claim`、`/api/v1/worker/executions/{id}/*` | `Authorization: Bearer <worker_token>` | 已配对 Worker |
| `/api/v1/workers*`（其余管理接口） | 无 Token（本机回环 + Host/Origin） | 控制台 |
| `/api/v1/worker/enroll` 等目标路径 | 计划中，尚未注册 | — |
| `/api/v1/*`（控制台） | 无 Token，强制 Host + Origin 校验 | 控制台 |
| `/api/v1/mcp/*` | `Authorization: Bearer <mcp_token>` + scope | 远程 MCP（V0.1 未启用） |
| `/mcp`（stdio） | 无（进程内管道） | 本机 MCP 客户端（第五阶段） |

**Worker 端点从不信任请求体里的 `agent_id` / `worker_id`**：身份一律从 Token 解析并注入 context。阶段 2-A2-6 的 heartbeat 采用严格 JSON，请求体出现 `worker_id` 会直接 400，不会被忽略或采用。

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

**当前实现差异（阶段 2-A2-2）**：单资源响应直接返回对象本身（不额外包 `data`）；错误为 `{"error": {...}}`；项目列表暂用 `limit/offset` 并返回 `items/total/limit/offset`（见 2.2.3），上面的复合游标用于任务增量查询（规划）。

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

> **当前实现**：响应体只有 `error.code` / `error.message` / `error.details`，`request_id` 尚未写入（`RequestID` 中间件已生成，仅用于日志；见 2.2.8 已知缺口）。

### 1.5 错误码总表

| HTTP | code | 场景 |
|---|---|---|
| 400 | `invalid_request` | JSON 解析失败、字段类型错、缺必填、`root_path` 修改尝试 |
| 401 | `unauthorized` | Token 缺失/格式错/哈希不匹配 |
| 401 | `token_revoked` | Token 正确但 Agent 已停用或已轮换（**Worker 端点不区分原因，统一返回 `unauthorized`**） |
| 403 | `forbidden` | 路径不在白名单、Agent 无权操作该任务 |
| 403 | `origin_forbidden` | Host / Origin 不在允许集合（含 DNS rebinding） |
| 404 | `not_found` | 资源不存在 |
| 409 | `invalid_transition` | 状态机不允许该流转 |
| 409 | `already_claimed` | 任务已被其他 Agent 领取且租约有效 |
| 409 | `lease_expired` | 该 execution 的租约已过期（任务已被回收） |
| 409 | `execution_ended` | 该 execution 已结束（**旧轮次的迟到上报**） |
| 409 | `execution_mismatch` | 上报的 `execution_id` 不是任务当前轮次 |
| 409 | `not_lease_holder` | claim_token 与 execution 记录不匹配 |
| 409 | `cancel_requested` | **Worker 生命周期**：任务已请求取消，续租被拒 |
| 409 | `duplicate_decided` | 审批已被决策（幂等返回时用 200，见 4.10） |
| 409 | `agent_name_taken` | Agent 名称已存在且未停用 |
| 409 | `enrollment_used` | 配对凭据已用尽 |
| 409 | `conflict` | 唯一约束冲突（如项目路径重复、artifact_id 冲突且内容不同） |
| 400 | `invalid_json` | **项目接口**：JSON 语法错误、空 body、多个 JSON 值（见 2.2.8） |
| 403 | `project_path_forbidden` | **项目接口**：`root_path` 不在 `allowed_roots` 内 |
| 404 | `project_not_found` | **项目接口**：项目不存在（含非法 ID） |
| 404 | `task_not_found` | **任务接口**：任务不存在，或不属于 URL 中指定的项目 |
| 404 | `execution_not_found` | **执行资源接口（A2-5-2 起）**：执行轮次不存在，或不属于 URL 中指定的任务 |
| 404 | `approval_not_found` | **审批接口**：审批不存在，或不属于指定执行轮次 |
| 409 | `approval_already_decided` | 审批已进入终态，不能再次决策 |
| 409 | `approval_expired` | 审批已过期 |
| 409 | `approval_conflict` | `external_request_id` 对应了不同请求内容 |
| 409 | `approval_execution_ended` | 执行轮次已失效，不能发起或决策审批 |
| 404 | `worker_not_found` | Worker 不存在 |
| 409 | `worker_name_taken` | Worker 名称已存在 |
| 409 | `worker_revoked` | Worker 已撤销（终态），不能启用/禁用/轮换 |
| 400 | `invalid_pairing_code` | 配对码不存在或错误 |
| 410 | `pairing_expired` | 配对码已过期 |
| 409 | `pairing_consumed` | 配对码已被使用 |
| 409 | `idempotency_conflict` | **Worker 过程数据上报**：同一 execution 的 `client_event_id` 已存在且内容不同 |
| 409 | `project_already_exists` | **项目接口**：`root_path_key` 重复 |
| 409 | `project_status_conflict` | **项目接口**：归档是终态；PATCH 试图设置 `archived` |
| 503 | `service_unavailable` | **项目接口**：未配置 `allowed_roots`，项目服务不可用 |
| 410 | `enrollment_expired` | 配对凭据过期或已撤销 |
| 413 | `payload_too_large` | 单请求/单条/总容量超限 |
| 422 | `validation_failed` | 业务校验失败（路径格式、模型不在能力列表） |
| 429 | `rate_limited` | 上报过频，带 `Retry-After` |
| 500 | `internal_error` | 未预期错误（不暴露 SQL） |
| 501 | `not_implemented` | **当前开发阶段尚未实现的端点**，见 1.9 |
| 503 | `db_busy` | 数据库锁等待超时 |

### 1.6 分页与增量查询

**普通分页**（列表页）：`?limit=50&offset=0`，`limit` 默认 50、上限 200。

> 项目列表（2.2.3）当前使用这一规则，并额外返回 `total`（列表与计数是两次查询，非一致性快照）。下面的复合游标用于任务增量同步，尚未用于项目列表。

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

**这不是身份认证。** V0.1 没有用户账号、登录、Token 或 RBAC：能直接访问 Hub 的本机进程不受 Host/Origin 限制（curl 与本地程序不带 `Origin`，会被放行）。Host/Origin 只能挡住浏览器跨站请求与 DNS rebinding，不能替代鉴权。

因此网络暴露面必须靠监听地址控制：默认 `127.0.0.1:8765`；`config.validate` 拒绝非回环地址，除非显式设置 `allow_non_loopback=true`；当前 `main` 在非回环监听时还会因缺少显式 allowed origins 而拒绝启动。项目接口与其他控制台接口具有同样的边界，没有额外认证。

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

> 阶段 2-A2-2 已实现项目管理的五个端点（见 2.2），不再返回 501。其余项目子资源（`git` / `verify` / `opencode-config`）尚未注册路由，当前返回 404；接入时应直接实现，不要退回 501。

## 2. 项目

```http
GET    /api/v1/projects                     列表（?status=&limit=&offset=）      ✅ 已实现（2-A2-2）
POST   /api/v1/projects                     创建                                ✅ 已实现（2-A2-2）
GET    /api/v1/projects/{id}                详情                                ✅ 已实现（2-A2-2）
PATCH  /api/v1/projects/{id}                更新（name/description/test_command/status） ✅ 已实现（2-A2-2）
DELETE /api/v1/projects/{id}                归档（archived，不物理删除）        ✅ 已实现（2-A2-2）
GET    /api/v1/projects/{id}/git            Worker 回填的 Git 概览              ⏳ 未实现（当前 404）
POST   /api/v1/projects/{id}/verify         请求 Worker 重新验证路径（第二阶段） ⏳ 未实现（当前 404）
GET    /api/v1/projects/{id}/opencode-config        获取受控配置模板            ⏳ 未实现（当前 404）
POST   /api/v1/worker/projects/{id}/opencode-config/report   Worker 上报写入结果   ⏳ 未实现（当前 501）
```

### 2.1 职责划分（关键契约）

路径相关的校验被**明确切成两半**，两边都不重复对方的检查：

| 检查 | Hub | Worker |
|---|---|---|
| 路径格式（绝对路径、无 `..`、无 UNC） | ✅ | ✅（再验一次，双保险） |
| `allowed_roots` 白名单 | ✅ | ✅（本地 ∩ Hub 策略） |
| 重复路径（`root_path_key` 唯一） | ✅ | — |
| 目录真实存在 | ❌ 不检查（只做词法授权，不 `os.Stat`、不 `EvalSymlinks`） | ✅ **权威** |
| 是 Git 工作区 | ❌ 不执行 git | ✅ 权威 |
| Git 顶层目录 == root_path | ❌ | ✅ 权威 |
| 符号链接 / junction 风险 | ❌ | ✅ 权威 |
| 实际文件读写 | ❌ 永不 | ✅ 独占 |
| **`opencode.jsonc` 写入** | ❌ 只提供模板内容 | ✅ **唯一写入方** |

Hub 侧**不做目录存在性检查**：阶段 2-A2-2 的实现只用 `PathChecker.AuthorizeLexical` 做纯词法判断，不访问文件系统、不解析符号链接、不执行 git。创建成功只表示「路径格式合法且在白名单内」，不表示 Worker 已确认目录可用。**安全性由 Worker 的校验负责**，因为只有 Worker 真正打开文件。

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

### 2.2 项目管理接口（阶段 2-A2-2 已实现）

五个项目管理端点已实现并通过 HTTP 集成测试。HTTP 层只负责解析参数与映射错误，所有落库操作都经过 `project.Service`（Handler 不写 SQL、不直接调用 Repository）。

共同约定见 2.2.1，各端点细节见 2.2.2–2.2.6，状态规则与安全边界见 2.2.7–2.2.8。

以下为创建请求示例。

```json
{
  "name": "ai-agent-platform",
  "description": "调度平台自身",
  "root_path": "D:\\.AcmpJob\\ai-agent-platform",
  "test_command": "go build ./... && go test ./...",
  "default_branch": "main"
}
```

#### 2.2.1 通用约定

- 单资源响应直接返回项目对象（不额外包 `data`）；错误统一为 `{"error":{"code","message","details"}}`。
- 时间一律 `YYYY-MM-DDTHH:mm:ss.sssZ`；ID 由服务端生成（UUIDv7），不接受客户端指定。
- `root_path` 以正斜杠形式存储；`root_path_key`（小写 + 正斜杠）只用于唯一约束，不出现在响应中。
- 请求体上限 1 MiB；必须是单个 JSON 对象；未知字段一律拒绝（`400 invalid_request`），JSON 语法错误或空 body 返回 `400 invalid_json`。
- 当前错误响应尚未写入 `request_id`（`RequestID` 中间件已生成，仅用于日志，见 2.2.8 已知缺口）。

#### 2.2.2 创建

请求体字段：`name`（必填）、`root_path`（必填）、`description`（可选）、`test_command`（可选）、`default_branch`（可选，缺省 `main`）。

Hub 校验顺序（全部是纯词法判断，不访问文件系统）：

1. `name` 去空白后非空、不超过 100 个字符、不含控制字符 → 否则 `400 invalid_request`。
2. `root_path` 非空、绝对路径；原始输入不含 `..` 组件、不是 UNC / 设备路径 → 否则 `400 invalid_request`。
3. 规范化后必须在 `allowed_roots` 内 → 否则 `403 project_path_forbidden`。
4. `root_path_key` 不得重复 → 否则 `409 project_already_exists`。数据库唯一索引是最终保障：并发创建同一路径只会成功一个。
5. **不**校验目录是否存在、**不**执行 git：Hub 不接触项目目录。

成功返回 `201` 与完整项目对象：

```json
{
  "id": "0193...",
  "name": "ai-agent-platform",
  "description": "",
  "root_path": "D:/.AcmpJob/ai-agent-platform",
  "status": "active",
  "test_command": "go build ./... && go test ./...",
  "default_branch": "main",
  "is_worktree": false,
  "git_root": "",
  "verified_at": null,
  "policy_version": 0,
  "created_at": "2026-12-09T03:14:15.926Z",
  "updated_at": "2026-12-09T03:14:15.926Z"
}
```

`is_worktree` / `git_root` / `verified_at` / `policy_version` 是 Worker 后续回填的只读字段；创建后为空值表示「尚未由 Worker 验证」，**不代表目录不存在或不是 Git 仓库**。

#### 2.2.3 列表

```http
GET /api/v1/projects?status=active&limit=20&offset=0
```

| 参数 | 规则 |
|---|---|
| `limit` | 缺省 50；必须是正整数；上限 200（超过按 200 处理） |
| `offset` | 缺省 0；必须是 `>= 0` 的整数 |
| `status` | 缺省返回全部；否则只能是 `active` / `paused` / `archived` |

响应：

```json
{ "items": [ ... ], "total": 3, "limit": 20, "offset": 0 }
```

- 排序固定为 `updated_at DESC, id DESC`，第二排序键保证分页稳定。
- 参数不合法返回 `400 invalid_request`。
- `total` 与 `items` 是两次查询，**不是一致性快照**；并发写入时可能略有偏差。
- 本阶段使用 limit/offset；复合游标留给任务增量查询（见 1.6）。

#### 2.2.4 详情

```http
GET /api/v1/projects/{id}
```

返回完整项目对象。不存在或 ID 格式无效均返回 `404 project_not_found`（不暴露 ID 格式规则）。

#### 2.2.5 更新

```http
PATCH /api/v1/projects/{id}
{ "name": "二期", "description": "", "test_command": "go test -race ./...", "status": "paused" }
```

| 字段 | 规则 |
|---|---|
| `name` | 与创建相同：去空白非空、不超过 100 个字符、无控制字符 |
| `description` | 可选；显式传空串表示清空 |
| `test_command` | 可选；去首尾空白 |
| `status` | 只能是 `active` / `paused`；`archived` 只能通过 `DELETE` |

- 未提供的字段不修改；`{}` 空补丁返回 `400 invalid_request`。
- `root_path` / `root_path_key` / `default_branch` 与 Worker 验证字段**不接受**：请求体一旦出现即按未知字段返回 `400 invalid_request`。
- 读取、校验、写入在同一个 `BEGIN IMMEDIATE` 事务内完成，并发补丁不会互相覆盖。
- 项目不存在 → `404 project_not_found`；项目已归档 → `409 project_status_conflict`。

#### 2.2.6 归档

```http
DELETE /api/v1/projects/{id}
```

- 语义是**归档**（`status=archived`），不物理删除。`tasks.project_id` 外键为 `ON DELETE RESTRICT`，历史任务永远保留。
- 成功返回 `200` 与归档后的项目对象。
- 重复归档幂等：仍返回 `200`，且不刷新 `updated_at`。
- 项目不存在 → `404 project_not_found`。
- 归档后详情与 `?status=archived` 列表仍可查；该项目的 `pending` 任务不会再被 Worker 领取（候选查询与领取事务都校验 `projects.status='active'`）。

#### 2.2.7 项目状态与不可变字段

```text
active <-> paused
active  -> archived   （只能通过 DELETE）
paused  -> archived   （只能通过 DELETE）
archived 是终态：不能 PATCH，也不能恢复为 active / paused
```

| 字段 | 可变性 |
|---|---|
| `name` / `description` / `test_command` | 可 PATCH |
| `status` | 仅 `active` ↔ `paused`；归档走 `DELETE` |
| `root_path` / `root_path_key` | **不可变**（V0.1，见 2.3） |
| `default_branch` | 创建后不可变 |
| `is_worktree` / `git_root` / `verified_at` / `policy_version` | 仅 Worker 验证流程可写，控制台接口不可改 |

规则实现在 `internal/project` 领域层（`Service.Update` / `Service.Delete`），不在 HTTP Handler，因此并发更新同样受约束。

#### 2.2.8 错误码与安全边界

| HTTP | code | 场景 |
|---|---|---|
| 400 | `invalid_request` | 缺必填、名称/路径格式不合法、空补丁、字段类型错、未知或不可变字段、body 超过 1 MiB |
| 400 | `invalid_json` | JSON 语法错误、空 body、包含多个 JSON 值 |
| 403 | `project_path_forbidden` | `root_path` 不在 `allowed_roots` 内 |
| 404 | `project_not_found` | 项目不存在（含非法 ID） |
| 409 | `project_already_exists` | `root_path_key` 重复 |
| 409 | `project_status_conflict` | 归档项目被更新；PATCH 试图设置 `archived` |
| 500 | `internal_error` | 未预期错误（细节只进日志，不回传 SQL 或路径） |
| 503 | `service_unavailable` | 未配置 `allowed_roots`，项目服务不可用（不会静默放行） |
| 503 | `request_cancelled` | 请求 context 被取消或超时（不吞掉取消信号） |

**认证边界（重要）**：V0.1 **没有用户账号、登录、Token 或 RBAC**。控制台接口只依赖 1.7 的 Host + Origin 校验，它**不是身份认证**：能直接访问回环地址的本机进程不受其限制（curl 或其他本地程序不带 Origin 会被放行）。因此 Hub 必须只监听 `127.0.0.1`（默认值）；`allow_non_loopback` 只是显式开关，当前入口在非回环监听时还会因缺少显式 origins 而拒绝启动。

已知缺口：错误响应尚未写入 `request_id`（中间件已生成，仅用于日志）；目录存在性、符号链接与 Git 工作区验证由 Worker 阶段补齐。

### 2.3 root_path 不可修改（V0.1）

```http
PATCH /api/v1/projects/{id}
{ "root_path": "D:\\other" }
→ 400 invalid_request
  {"code":"invalid_request",
   "message":"request contains a field that is not allowed"}
```

实现方式：`project.UpdateInput` 中**没有** `root_path` 字段，HTTP 层启用了 `DisallowUnknownFields`。因此请求体出现 `root_path` / `root_path_key` / `default_branch` / `is_worktree` / `git_root` / `verified_at` / `policy_version` 都会直接返回 400，不会「静默忽略后当作更新成功」。

理由：

- 修改路径会让后续任务静默指向另一份代码，而历史 execution 里保存的是旧路径，审计与 diff 全部对不上。
- 若允许修改，`allowed_roots` 校验必须重跑，且 Worker 的缓存（`git_root`、`verified_at`）全部失效，容易漏掉一个环节。

`default_branch` 同样在创建后不可修改：它会影响 Worker 的分支采集语义，变更需要与 Git 缓存一起失效，V0.1 不提供。

正确做法：归档旧项目（`DELETE`）→ 创建新项目。历史任务仍指向旧项目，语义清晰。

### 2.4 Git 概览（规划，尚未实现）

> 当前路由未注册，`GET /api/v1/projects/{id}/git` 返回 404。以下为目标设计，待 Worker 阶段实现。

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
POST  /api/v1/projects/{id}/tasks                         ✅ 已实现（2-A2-3，project_id 从 URL 取）
GET   /api/v1/projects/{id}/tasks?status=&limit=&offset=  ✅ 已实现（2-A2-4）
GET   /api/v1/projects/{id}/tasks/{taskID}                ✅ 已实现（2-A2-4，含 executions）
GET   /api/v1/projects/{id}/tasks/{taskID}/executions/{executionID}/steps  ✅ 已实现（2-A2-5-2）
GET   /api/v1/projects/{id}/tasks/{taskID}/executions/{executionID}/logs   ✅ 已实现（2-A2-5-3）
GET   /api/v1/projects/{id}/tasks/{taskID}/executions/{executionID}/commands ✅ 已实现（2-A2-5-4）
GET   /api/v1/projects/{id}/tasks/{taskID}/executions/{executionID}/artifacts ✅ 已实现（2-A2-5-5，仅元数据）
POST  /api/v1/projects/{id}/tasks/{taskID}/executions/{executionID}/approvals ✅ 已实现（2-A2-5-6）
GET   /api/v1/projects/{id}/tasks/{taskID}/executions/{executionID}/approvals ✅ 已实现（2-A2-5-6）
GET   /api/v1/projects/{id}/tasks/{taskID}/executions/{executionID}/approvals/{approvalID} ✅ 已实现（2-A2-5-6）
GET   /api/v1/projects/{id}/tasks/{taskID}/executions/{executionID}/approvals/{approvalID}/wait ✅ 已实现（2-A2-5-6）
POST  /api/v1/projects/{id}/tasks/{taskID}/executions/{executionID}/approvals/{approvalID}/decision ✅ 已实现（2-A2-5-6）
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

> 除项目下的创建 / 列表 / 详情与执行步骤、日志、命令、产物元数据、审批查询外，本节其余端点尚未实现：`/api/v1/tasks/*` 当前仍返回 501 占位。

### 3.1 创建（已实现，阶段 2-A2-3）

```http
POST /api/v1/projects/{id}/tasks
```

`project_id` 只从 URL 取。请求体：

```json
{
  "title": "实现项目 CRUD API",
  "description": "## 目标\n...（Markdown）",
  "priority": 0,
  "model": "commandcode/deepseek/deepseek-v4.1-flash",
  "max_attempts": 3,
  "approval_mode": "pre_authorize"
}
```

| 字段 | 规则 |
|---|---|
| `title` | 必填，去空白后 1–200 字符 |
| `description` | 必填，1–32000 字符（Markdown） |
| `priority` | 0–100；**未提供**默认 50，显式 `0` 保留为 0 |
| `max_attempts` | 1–10；未提供默认 3 |
| `model` | 可空（用 Worker 默认）；非空须 `<provider>/<model>[#variant]`（当前不做格式校验） |
| `approval_mode` | `pre_authorize`（默认）/ `interactive` |

行为约束：

- 项目必须存在且 `status=active`。存在性与状态检查与任务插入在**同一个 `BEGIN IMMEDIATE` 事务**内完成；归档同样走写事务，二者串行。归档先提交 → 409；创建先提交 → 任务保留，但归档后不会被领取。
- 初始状态由领域层固定为 `pending`，`attempt_count=0`，不创建 execution、不绑定 Agent。
- 请求体出现 `project_id`、`task_id`、`execution_id`、`agent_id`、`current_execution_id`、`claim_token`、`status`、`attempt_count` 等内部字段会因未知字段返回 `400 invalid_request`，不会被静默忽略。

成功返回 `201`：

```json
{
  "id": "0193...",
  "project_id": "0193...",
  "title": "实现项目 CRUD API",
  "description": "## 目标\n...",
  "priority": 0,
  "status": "pending",
  "approval_mode": "pre_authorize",
  "model": "commandcode/deepseek/deepseek-v4.1-flash",
  "attempt_count": 0,
  "max_attempts": 3,
  "created_at": "2026-12-09T04:00:00.000Z",
  "updated_at": "2026-12-09T04:00:00.000Z"
}
```

错误：`400 invalid_json` / `400 invalid_request`、`404 project_not_found`、`409 project_status_conflict`、`500 internal_error`。

**幂等性（V0.1 结论）**：当前没有 idempotency key。重复 POST（包括客户端重试）会创建多个任务，HTTP 层不承诺重试安全。任务标题/描述完全相同的两次请求可能是两个真实任务，不能据此去重。若将来需要，应新增独立迁移与 `Idempotency-Key` 契约，而不是复用现有字段。

### 3.1.1 列表（已实现，阶段 2-A2-4）

```http
GET /api/v1/projects/{projectID}/tasks?status=pending&limit=20&offset=0
```

| 参数 | 规则 |
|---|---|
| `status` | 可选；必须是合法任务状态，缺省返回全部 |
| `limit` | 缺省 50；正整数；上限 200（超过按 200 处理） |
| `offset` | 缺省 0；必须 `>= 0` |

响应：

```json
{ "items": [ { ...同详情字段... } ], "total": 1, "limit": 20, "offset": 0 }
```

- 排序固定为 `created_at DESC, id DESC`（与 `ix_tasks_project` 索引一致）。
- 项目不存在 → `404 project_not_found`；paused / archived 项目仍返回历史任务，不隐藏数据。
- 只读：不修改任务、不推进 `updated_at`、不发布事件。
- `items` 使用与详情相同的任务字段（但**不含** `executions` 数组），也不含任何凭据字段。

### 3.2 详情（已实现，阶段 2-A2-4）

```http
GET /api/v1/projects/{projectID}/tasks/{taskID}
```

返回任务完整业务字段与执行轮次：

```json
{
  "id": "01937...",
  "project_id": "01937...",
  "agent_id": null,
  "current_execution_id": null,
  "title": "实现项目 CRUD API",
  "description": "## 目标\n...",
  "priority": 60,
  "status": "running",
  "approval_mode": "pre_authorize",
  "model": "",
  "attempt_count": 1,
  "max_attempts": 3,
  "result_summary": "",
  "error_message": "",
  "error_code": "",
  "review_note": "",
  "cancel_requested": false,
  "cancel_requested_at": null,
  "cancel_reason": "",
  "claimed_at": "2026-12-08T03:10:00.000Z",
  "started_at": "2026-12-08T03:10:05.000Z",
  "finished_at": null,
  "created_at": "2026-12-08T03:09:00.000Z",
  "updated_at": "2026-12-08T03:10:05.000Z",
  "executions": [
    {
      "id": "01937...",
      "attempt_no": 1,
      "agent_id": "01937...",
      "status": "active",
      "outcome": "",
      "model": "",
      "lease_expires_at": "2026-12-08T03:15:00.000Z",
      "started_at": "2026-12-08T03:10:05.000Z",
      "heartbeat_at": "2026-12-08T03:10:15.000Z",
      "ended_at": null,
      "end_reason": "",
      "created_at": "2026-12-08T03:10:00.000Z",
      "updated_at": "2026-12-08T03:10:15.000Z"
    }
  ]
}
```

- 查询条件同时约束 `project_id` 与 `task_id`：任务属于其他项目时返回 `404 task_not_found`，与「任务不存在」对外不可区分，避免泄漏其他项目的任务 ID。
- 项目不存在 → `404 project_not_found`；任务不存在 → `404 task_not_found`。
- `executions` 按 `attempt_no` 升序；没有执行记录时为 `[]`。
- **模型字段的语义**：任务上的 `model` 是创建时的配置模型（空串表示用 Worker 默认）；`executions[].model` 来自 `task_executions.model`，是**该轮领取时从任务配置复制到执行轮次的快照**。两者都不是 OpenCode 回报的「实际使用模型」——实际模型上报属于后续阶段，当前不伪造。
- **不返回** `claim_token`、`claim_token_hash`、Agent Token 或任何认证信息。
- 只读：任务与执行轮次在同一个 `ReadTx` 内读取，不产生写操作与事件。

### 3.2.1 执行步骤（已实现，阶段 2-A2-5-2）

```http
GET /api/v1/projects/{projectID}/tasks/{taskID}/executions/{executionID}/steps?limit=200&offset=0
```

| 参数 | 规则 |
|---|---|
| `limit` | 缺省 200；正整数；上限 500（超过按 500 处理） |
| `offset` | 缺省 0；负数归一为 0；非整数 → 400 |

响应：

```json
{
  "items": [
    {
      "id": "0193...",
      "execution_id": "0193...",
      "step_index": 0,
      "step_name": "claimed",
      "status": "completed",
      "result": "",
      "started_at": "2026-12-09T04:00:00.000Z",
      "finished_at": null
    }
  ],
  "total": 1,
  "limit": 200,
  "offset": 0
}
```

- 排序固定为 `step_index ASC`。
- 归属链 `project → task → execution` 的三级校验与 `items / total` 查询在**同一个 `database.ReadTx`** 内完成；Steps 查询只按 `execution_id` 过滤，不信任表中冗余的 `task_id`。
- 任一层不存在或不属于父级：`404 project_not_found / task_not_found / execution_not_found`，不泄漏其他资源的详情。
- 历史 execution 只要归属真实存在即可读取；项目处于 paused / archived 不影响读取。
- 只读：不写入、不更新状态、不发布事件；`items` 不含冗余 `task_id`。

### 3.2.2 执行日志（已实现，阶段 2-A2-5-3）

```http
GET /api/v1/projects/{projectID}/tasks/{taskID}/executions/{executionID}/logs?after_seq=0&limit=500
```

| 参数 | 规则 |
|---|---|
| `after_seq` | 排他游标，只返回 `seq > after_seq` 的日志；缺省 0；必须是非负整数（负数/非整数 → 400） |
| `limit` | 缺省 500；上限 1000（超过按 1000）；`<=0` 或非整数 → 400 |

响应：

```json
{
  "items": [
    {
      "id": "0193...",
      "execution_id": "0193...",
      "seq": 1,
      "level": "info",
      "source": "worker",
      "content": "claim acquired",
      "created_at": "2026-12-09T04:00:00.000Z"
    }
  ],
  "after_seq": 0,
  "next_after_seq": 1,
  "limit": 500
}
```

- 排序固定为 `seq ASC`；SQL 条件固定为 `execution_id = ? AND seq > ?`。
- 不使用 offset，**不返回 `total`**；`next_after_seq` 为本页最后一条的 `seq`，无记录时等于请求的 `after_seq`。客户端下次把 `next_after_seq` 作为新的 `after_seq`。
- 归属链 `project → task → execution` 的三级校验与日志查询在**同一个 `database.ReadTx`** 内完成；查询使用校验过的 `execution_id`，不信任日志表冗余的 `task_id`。
- 任一层不存在或不属于父级：`404 project_not_found / task_not_found / execution_not_found`，错误响应不含日志内容。
- **响应脱敏**：返回前对 `content` 应用 `security.Redact`（`sk-`、`Bearer`、`api_key`/`access_token`/`secret_key` 赋值、`agent_`、`ct_`、`enr_`、`mcp_`、`.env` 行）。脱敏只影响响应，不修改数据库原文；写入侧脱敏仍由后续 Worker 上报阶段负责。
- 只读：不写入、不更新状态、不发布事件；历史 execution 在项目 paused / archived 时仍可读。

### 3.2.3 执行命令（已实现，阶段 2-A2-5-4）

```http
GET /api/v1/projects/{projectID}/tasks/{taskID}/executions/{executionID}/commands?limit=200&offset=0
```

| 参数 | 规则 |
|---|---|
| `limit` | 缺省 200；正整数；上限 500（超过按 500） |
| `offset` | 缺省 0；负数归一为 0；非整数 → 400 |

响应：

```json
{
  "items": [
    {
      "id": "0193...",
      "execution_id": "0193...",
      "command_seq": 1,
      "tool": "shell",
      "command": "go test ./...",
      "exit_code": 0,
      "output_excerpt": "ok",
      "started_at": "2026-12-09T04:00:00.000Z",
      "finished_at": "2026-12-09T04:00:05.000Z",
      "approval_id": null,
      "decision": "approved",
      "created_at": "2026-12-09T04:00:00.000Z"
    }
  ],
  "total": 1,
  "limit": 200,
  "offset": 0
}
```

- 排序固定 `command_seq ASC`；`total` 为同一 `execution_id` 下的总数，不受分页影响。
- **不返回 `working_directory`**：它可能包含 Worker 本地用户名、盘符与项目绝对路径；本阶段直接不向外暴露，也不做 basename/截断式「伪脱敏」。将来如需展示，另行设计基于 Project 授权的相对路径 DTO。
- **不返回 `task_id`**（冗余归属列）。
- `command` 与 `output_excerpt` 在响应前分别应用 `security.Redact`（`sk-`、`Bearer`、API Key 赋值、`agent_`/`ct_`/`enr_`/`mcp_`、`.env` 行）。正则脱敏有覆盖范围限制，不承诺 100% 安全；数据库原文不变，写入侧仍需在 Worker 上报前脱敏。
- `approval_id` 原样返回：可为 `null`，也可指向已不存在的审批（字段无外键）。本接口不 join 审批表，悬空 ID 不会导致查询失败。
- 归属链 `project → task → execution` 的三级校验、列表与 `total` 查询在**同一个 `database.ReadTx`** 内完成；查询只按 `execution_id` 过滤。
- 任一层不存在或不属于父级：`404 project_not_found / task_not_found / execution_not_found`，错误响应不含命令或输出内容。
- 只读：不写入、不更新状态、不发布事件；历史 execution 在项目 paused / archived 时仍可读。

### 3.2.4 执行产物元数据（已实现，阶段 2-A2-5-5）

```http
GET /api/v1/projects/{projectID}/tasks/{taskID}/executions/{executionID}/artifacts?limit=50&offset=0
```

| 参数 | 规则 |
|---|---|
| `limit` | 缺省 50；正整数；上限 200（超过按 200） |
| `offset` | 缺省 0；负数归一为 0；非整数 → 400 |

响应：

```json
{
  "items": [
    {
      "id": "0193...",
      "execution_id": "0193...",
      "artifact_type": "git_diff",
      "status": "ready",
      "size_bytes": 1024,
      "ready_at": "2026-12-09T04:00:05.000Z",
      "created_at": "2026-12-09T04:00:00.000Z"
    }
  ],
  "total": 1,
  "limit": 50,
  "offset": 0
}
```

- 排序固定 `created_at DESC, id DESC`；`total` 与列表使用完全相同的过滤条件。
- **只查询 `status='ready'`**：`uploading` / `failed` 既不返回，也不计入 total；过滤在 SQL 中完成，不依赖 Handler 二次筛选。
- **不返回**：`task_id`（冗余）、`file_path`（内部存储布局）、`content`（文件内容）、`error_message`、`upload_started_at`（上传内部信息）、`sha256`（客户端声明值，不能冒充服务端校验结果）。
- **`stored_sha256` 暂不返回**：当前仓库尚无 Artifact 写入路径，无法证明该列由 Hub 对最终存储内容计算；在写入逻辑落地并验证前，不对外宣称「已验证哈希」。
- **`metadata_json` 暂不返回**：尚无受约束的写入 Schema，不能把任意 JSON 直接透传；后续定义白名单字段后再开放。
- 本接口**不提供文件下载**；下载、路径包含校验与内容读取属于后续阶段。
- 归属链 `project → task → execution` 的三级校验、列表与 `total` 查询在**同一个 `database.ReadTx`** 内完成；查询只按 `execution_id` 过滤并使用校验后的 ID。
- 任一层不存在或不属于父级：`404 project_not_found / task_not_found / execution_not_found`，错误响应不含产物信息。
- 只读：不写入、不修改上传状态、不发布事件；历史 execution 在项目 paused / archived 时仍可读。

### 3.2.5 危险操作审批（已实现，阶段 2-A2-5-6）

```http
POST /api/v1/projects/{projectID}/tasks/{taskID}/executions/{executionID}/approvals
GET  /api/v1/projects/{projectID}/tasks/{taskID}/executions/{executionID}/approvals?status=&limit=&offset=
GET  /api/v1/projects/{projectID}/tasks/{taskID}/executions/{executionID}/approvals/{approvalID}
GET  /api/v1/projects/{projectID}/tasks/{taskID}/executions/{executionID}/approvals/{approvalID}/wait?timeout=25
POST /api/v1/projects/{projectID}/tasks/{taskID}/executions/{executionID}/approvals/{approvalID}/decision
```

#### 创建

```json
{
  "action": "shell: git push origin main",
  "description": "Agent 请求推送到远端仓库",
  "risk_level": "high",
  "source": "opencode_permission",
  "external_request_id": "perm_req_abc123",
  "requested_by": "worker:desktop-01",
  "timeout_seconds": 600
}
```

- `action` 必填，≤500 字符；`description` ≤4000；`risk_level` ∈ low/medium/high（默认 medium）；`source` ∈ opencode_permission/worker_scanner/hub（默认 opencode_permission）；`timeout_seconds` 1–3600，默认 600。
- 只在**项目 active 且 execution active** 时允许创建；`paused/archived` → `409 project_status_conflict`，execution 已结束 → `409 approval_execution_ended`。
- **幂等**：`external_request_id` 非空时，同一 `execution_id` 内由数据库部分唯一索引保证只有一条；内容（action/description/risk/source）一致返回原记录（HTTP 200），不一致返回 `409 approval_conflict`。空串表示不使用幂等，每次创建新记录。
- 创建成功返回 `201`（幂等命中 `200`），并写审计 `approval.created`。

#### 查询

- 列表参数：`status`（pending/approved/rejected/expired/cancelled，缺省全部）、`limit` 默认 50/上限 200、`offset` 负数归一为 0。
- 排序固定 `created_at DESC, id DESC`；`total` 使用相同筛选条件。
- 详情/列表按 `execution_id` 限定；审批不属于该执行轮次 → `404 approval_not_found`。
- 历史 execution 的审批始终可查；项目 paused/archived 不影响读取。

#### 决策

```json
{ "decision": "approved", "decided_by": "user:local", "note": "允许本次推送" }
```

- `decision` 只能是 `approved` / `rejected`。
- 决策通过**带条件的单条 UPDATE** 完成：审批 `pending`、属于该 execution、execution 属于该 task/project 且仍 `active`；任一不满足都不生效。
- 终态不可逆：任何已决策/已过期/已取消的审批再次决策 → `409 approval_already_decided`；审批已到期 → 先转 `expired` 并返回 `409 approval_expired`。
- 决策与审计 `approval.approved` / `approval.rejected` 在**同一事务**内提交；审计写入失败则决策回滚。
- 并发批准/拒绝只有一个成功，另一个返回冲突。

#### 长轮询

```http
GET .../approvals/{approvalID}/wait?timeout=25
```

- `timeout` 默认 25 秒、上限 60 秒；非整数或 ≤0 → 400。
- 等待期间**不持有 SQLite 事务**：订阅进程内唤醒 → 短 `ReadTx` 读库 → 等待；决策/过期会主动唤醒，另有 2 秒兜底复查（外部取消路径不逐一通知）。
- 订阅发生在读库之前，避免「决策早于订阅」的竞态；每次唤醒后都重新读库确认最终状态。
- 超时返回当前 `pending` 记录（不伪造结论）；客户端断开时返回 `503 request_cancelled`（context 取消）。
- 同一审批可被多个等待者同时等待，均能读到最终数据库状态。

#### 执行失效

- execution 结束（review/failed/cancelled）、租约过期回收、任务取消、强制取消、Worker 释放时，其 pending 审批统一置 `cancelled` 并写审计 `approval.cancelled`，与结束 execution 在同一事务内完成。
- 旧 execution 的审批不会影响新 execution；历史审批保留，不删除。

#### 安全与信任边界

- `requested_by` / `decided_by` 是**客户端提供的展示/审计标签**，V0.1 没有用户身份认证，不能当作可信身份或授权依据；当前仍只允许本机回环访问（Host/Origin 不是认证）。
- `action` / `description` / `decision_note` 响应前会经过 `security.Redact`（数据库原文不变）；审计只记录状态、风险级别等结构化字段，不记录这些自由文本。
- 不返回 `task_id`、Token、claim token 或内部路径。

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

> 危险操作审批已在 3.2.5 以项目嵌套路径实现；旧的任务级 `/tasks/{id}/approvals/{id}/decide` 当前未注册，实现时以 3.2.5 为准。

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

阶段 2-A2-6 / 2-A2-7 已实现 4.1 ~ 4.4。4.5 之后仍是设计稿，尚未注册（当前返回 501）。

### 4.1 首次配对

配对接口位于管理面（`/api/v1/workers/pairing`、`/api/v1/workers/pair`），完整字段、有效期与错误码见 **§5 Worker 身份与配对**。配对成功后返回 `agent_` 前缀的 Worker Token，明文只出现一次。

### 4.2 心跳

```http
POST /api/v1/worker/heartbeat
Authorization: Bearer agent_...
{ "version": "0.1.0", "runtime": "opencode", "runtime_version": "2.2.5" }
```

响应：

```json
{ "status": "ok", "server_time": "2026-12-09T04:00:10.000Z", "worker_id": "01937..." }
```

- 身份只来自 Bearer Token，请求体出现 `worker_id` / `agent_id` 会被严格 JSON 拒绝（400）。
- 只更新 `last_seen`、`status='online'` 与 `capabilities_json`；**不续租、不写审计**。
- 设备在线（心跳）与任务租约（Lease）是两件独立的事，前者不能替代后者。
- disabled / revoked / 错误 Token 一律 401。

### 4.3 领取任务

```http
POST /api/v1/worker/tasks/claim
Authorization: Bearer agent_...
{ "supported_models": ["commandcode/deepseek/deepseek-v4.1-flash"] }
```

请求体可省略；`supported_models` 为空表示不限制模型。Worker 身份只取认证上下文，请求体没有 `agent_id` / `worker_id` 字段。

无任务：`200 {"claim": null, "poll_after_seconds": 5}`。

有任务：

```json
{
  "claim": {
    "task_id": "01937...",
    "execution_id": "01937...",
    "claim_token": "ct_9f8e...",
    "attempt_no": 1,
    "lease_expires_at": "2026-12-09T04:05:00.000Z",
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
      "root_path": "示例根路径",
      "test_command": "go build ./...",
      "default_branch": "main"
    }
  }
}
```

- `claim_token` 明文只在此响应出现一次，Hub 只存 `SHA256(claim_token)`。
- `project.root_path` 属于本地执行信息，只返回给实际领取到该任务的已认证 Worker；任务列表等接口不返回。
- 候选任务只取 `status='pending'`、`cancel_requested=0`、项目 `status='active'`；模型过滤与所有权占位在现有 Claim 事务内完成。
- 并发领取同一任务只有一个成功；竞争失败方得到 `claim: null`。

### 4.4 执行生命周期

```http
POST /api/v1/worker/executions/{executionID}/start
POST /api/v1/worker/executions/{executionID}/renew
POST /api/v1/worker/executions/{executionID}/complete
POST /api/v1/worker/executions/{executionID}/fail
POST /api/v1/worker/executions/{executionID}/release
Authorization: Bearer agent_...
X-Execution-Claim-Token: ct_...
```

请求体：

- `complete`：`{ "result_summary": "..." }`（可选，≤ 8000 字符，入库前 `security.Redact`）
- `fail`：`{ "error_code": "build_failed", "error_message": "..." }`（`error_code` 必填 ≤ 100；`error_message` ≤ 4000 且脱敏）
- `release`：`{ "reason": "..." }`（可选，默认 `worker_release`，≤ 200 且脱敏）
- `start` / `renew`：空请求体

| 操作 | 前置 | 效果 |
|---|---|---|
| start | execution 属于该 Worker、token 匹配、`active`、未过期；任务 `claimed` | 任务 → `running`，写 `started_at` |
| renew | 同上，且任务未请求取消 | 只更新 `lease_expires_at`，不写审计 |
| complete | 同上 | 复用 Complete 决策：取消优先，否则任务 → `review` 并结束 execution |
| fail | 同上 | 复用 Fail 决策：取消优先，否则任务 → `failed` |
| release | 同上 | 复用 Release 决策：取消优先，否则任务 → `pending`，execution `abandoned` |

授权判定顺序（`verifyWorkerExecution`）：

1. execution 存在；
2. `execution.agent_id` == 认证 Worker，否则按 404 处理（不泄露其他 Worker 的轮次）；
3. `security.VerifyToken(claim_token, claim_token_hash)` 常量时间比较；
4. execution 仍 `active`；
5. 租约未过期。

Token 与归属通过后，`task_id` 一律取自 `execution.task_id`，客户端无法指定或替换 Task ID。所有状态变更与审批取消在同一 `WriteTx` 内完成；事件在 Commit 后发布。

| HTTP | 错误码 | 含义 |
|---|---|---|
| 401 | `unauthorized` | Worker Token 缺失/无效/被禁用/已撤销 |
| 404 | `execution_not_found` | execution 不存在或不属于该 Worker |
| 400 | `invalid_request` | 缺少 `X-Execution-Claim-Token`，或请求体不合法/超长 |
| 409 | `not_lease_holder` | Claim Token 不匹配 |
| 409 | `execution_ended` | execution 已结束（重复提交/旧轮次） |
| 409 | `lease_expired` | 租约已过期，不能续租或结束 |
| 409 | `cancel_requested` | 任务已请求取消，续租被拒 |
| 409 | `invalid_transition` | 任务状态机不允许本次转换 |

**任务已取消**：Worker 续租会收到 `409 cancel_requested`，应停止执行；随后 `complete` / `fail` / `release` 按「取消优先」结束，任务保持 `cancelled`。本阶段不实现主动推送取消事件，长轮询留待后续阶段。


### 4.5 日志上报（阶段 2-A2-8 已实现）

```http
POST /api/v1/worker/executions/{executionID}/logs
Authorization: Bearer agent_...
X-Execution-Claim-Token: ct_...

{
  "logs": [
    {
      "client_event_id": "evt-0001",
      "level": "info",
      "content": "开始分析项目结构",
      "created_at": "2026-12-09T04:00:00.000Z"
    }
  ]
}
```

- 单批 1–100 条；`logs: []` → `400 invalid_request`。
- `client_event_id` 必填、≤ 100 字符，在同一 execution 内唯一；`level ∈ debug/info/warn/error`；`content` 非空、≤ 8192 字符。
- `created_at` 可选，RFC3339 三位毫秒；省略时用服务端时间。
- `seq` 由服务端在写事务内 `MAX(seq)+1` 生成，Worker 不能指定；`source` 固定 `worker`。
- 入库前对 `content` 应用 `security.Redact`（Claim Token、Agent Token、API Key 等）。
- 响应：

```json
{ "accepted": 2, "ignored": 0, "first_seq": 7, "last_seq": 8 }
```

- 幂等：同一 execution 下相同 `client_event_id` 且内容（level + 脱敏后 content）一致 → `200`，`ignored+1`，不重复插入；内容不同 → `409 idempotency_conflict`，整批回滚。
- 不同 execution 可使用相同 `client_event_id`。

### 4.6 步骤上报（阶段 2-A2-8 已实现）

```http
POST /api/v1/worker/executions/{executionID}/steps
Authorization: Bearer agent_...
X-Execution-Claim-Token: ct_...

{ "step_index": 1, "step_name": "读取项目结构", "status": "running", "result": "" }
```

- `step_index` 取 1–10000；0 保留给 Hub 写入的 `claimed` 步骤。
- `status` 只允许既有五种：`pending` / `running` / `completed` / `failed` / `skipped`，不新增状态。
- 首次创建允许任意上述状态；创建后 `step_name` 不可修改。
- 状态只允许前进：`pending → running → completed/failed/skipped`；同状态重复上报允许（更新 `result`），回退与终态修改 → `409 invalid_transition`。
- `started_at` 首次进入非 `pending` 时由服务端写入；`finished_at` 进入终态时写入；之后不再覆盖。
- `result` ≤ 8192 字符，入库前 Redact。
- 响应：

```json
{
  "step_index": 1,
  "status": "completed",
  "created": false,
  "started_at": "2026-12-09T04:00:00.000Z",
  "finished_at": "2026-12-09T04:00:05.000Z"
}
```

### 4.7 命令上报（阶段 2-A2-8 已实现）

```http
POST /api/v1/worker/executions/{executionID}/commands
Authorization: Bearer agent_...
X-Execution-Claim-Token: ct_...

{
  "client_event_id": "cmd-0001",
  "tool": "shell",
  "command": "go test ./...",
  "output_excerpt": "ok ... 0.32s",
  "exit_code": 0,
  "started_at": "2026-12-09T04:00:20.000Z",
  "finished_at": "2026-12-09T04:00:21.834Z"
}
```

- 每次请求写入一条命令记录。
- `client_event_id` 必填、≤ 100，同一 execution 内唯一；`tool` ≤ 50；`command` 非空、≤ 4096；`output_excerpt` ≤ 8192；`exit_code` 可空，范围 -1～255；时间字段为 RFC3339，`finished_at` 不得早于 `started_at`。
- `command` / `output_excerpt` 入库前 Redact。
- 服务端固定：`command_seq = MAX(command_seq)+1`、`working_directory = ''`、`approval_id = NULL`、`decision = 'allowed'`。`decision='allowed'` 只表示「记录已写入」，**不代表审批通过**。
- 请求体不接受 `approval_id` / `decision` / `working_directory` / `command_seq`（严格 JSON，出现即 `400`）。
- 响应：

```json
{ "command_seq": 1, "created": true }
```

- 幂等：同一 execution 下相同 `client_event_id` 且内容（tool + command + output_excerpt + exit_code）一致 → `200`，`created=false`，返回已有 `command_seq`；内容不同 → `409 idempotency_conflict`。

### 4.5–4.7 共同的授权与事务约束

三个写入接口一律在**单个 `database.WriteTx`（BEGIN IMMEDIATE）**内完成：

1. Worker Bearer 认证（身份只来自 Token）；
2. `execution.agent_id` 等于认证 Worker，否则按 404 处理；
3. Claim Token 常量时间比对；
4. `execution.status = 'active'` 且租约未过期；
5. 用数据库推导的 `project_id` / `task_id` / `execution_id` 调用 `VerifyExecutionScopeTx`；
6. `tasks.cancel_requested = 0`；
7. 执行写入。

任一失败即回滚，不产生部分数据。`project_id` / `task_id` 不接受客户端传入。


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

## 5. Worker 身份与配对（阶段 2-A2-6 已实现）

Worker 身份复用 `agents` 表（Claim 与 execution 已经以 `agent_id` 作为执行者身份），避免出现第二套 Worker 主键。`agents` 新增 `platform` / `hostname` / `token_version` 三列；一次性配对凭证独立存于 `worker_pairing_tokens`。

```http
POST /api/v1/workers/pairing                创建一次性配对凭证（本地管理面）
POST /api/v1/workers/pair                   用配对凭证换取 Worker Token
GET  /api/v1/workers?limit=&offset=         列表
GET  /api/v1/workers/{workerID}             详情
POST /api/v1/workers/{workerID}/disable     禁用
POST /api/v1/workers/{workerID}/enable      启用
POST /api/v1/workers/{workerID}/revoke      撤销（终态）
POST /api/v1/workers/{workerID}/rotate-token 轮换 Token
POST /api/v1/worker/heartbeat               心跳（Bearer）
```

> 旧 `/api/v1/agents*`、`/api/v1/enrollments*` 目标路径尚未注册（501）；本版本以本节为准。

### 5.1 配对流程

创建配对凭证：

```json
{ "name": "desktop-worker-01", "platform": "windows", "hostname": "DESKTOP-01" }
```

响应（配对码明文仅返回一次）：

```json
{
  "pairing_id": "0193...",
  "pairing_code": "pair_...",
  "expires_at": "2026-12-09T04:05:00.000Z"
}
```

- 配对码由 `crypto/rand` 生成（32 字节熵），有效期 **5 分钟**，数据库只存 SHA-256。
- 名称必须唯一（复用 `agents.name` 唯一索引）；重名 → `409 worker_name_taken`。
- 明文配对码不写日志、不写审计、不落库。

提交配对码：

```json
{ "pairing_code": "pair_..." }
```

成功返回 `201`：

```json
{
  "worker": {
    "id": "0193...",
    "name": "desktop-worker-01",
    "platform": "windows",
    "hostname": "DESKTOP-01",
    "status": "active",
    "token_version": 1,
    "last_seen_at": null,
    "revoked_at": null,
    "created_at": "2026-12-09T04:00:00.000Z",
    "updated_at": "2026-12-09T04:00:00.000Z"
  },
  "token": "agent_...（仅此一次）"
}
```

配对码消费为单条条件 UPDATE（`consumed_at IS NULL AND expires_at > now`），消费、创建 Worker、写 `worker.paired` 审计在同一 `WriteTx` 内；并发使用同一配对码只有一个成功，其余 `409 pairing_consumed`。过期 `410 pairing_expired`，不存在/错误 `400 invalid_pairing_code`。

### 5.2 Token 安全

- `security.GenerateToken("agent_")`：32 字节随机熵（256 bit），base64url。
- 数据库只存 SHA-256；认证时按哈希查行后再做常量时间比较。
- Token 明文只在 `pair` 与 `rotate-token` 响应中出现一次；列表/详情/审计/日志永不返回。
- 轮换后 `token_version+1`，旧 Token 立即 401。

### 5.3 生命周期

| 操作 | 前置 | 效果 |
|---|---|---|
| disable | 未撤销 | `agents.status='disabled'`；Token 哈希保留，但认证立即 401 |
| enable | 未撤销 | `status='offline'`（下一次心跳转 online）；原 Token 恢复可用 |
| revoke | 未撤销 | `status='disabled'`、`token_hash=''`、写 `token_revoked_at`；终态 |
| rotate-token | 未撤销 | 新 Token（明文一次），旧 Token 立即失效 |

- `revoked` 是终态：`enable` / `disable` / `rotate-token` 一律 `409 worker_revoked`。
- 所有状态变更都是条件 UPDATE；并发操作由 `BEGIN IMMEDIATE` 串行化。
- 每次管理操作与对应审计（`worker.disabled` / `worker.enabled` / `worker.revoked` / `worker.token_rotated`）同事务，审计失败则状态回滚。

### 5.4 心跳

```http
POST /api/v1/worker/heartbeat
Authorization: Bearer agent_...
{ "version": "0.1.0", "runtime": "opencode", "runtime_version": "2.2.5" }
```

响应：

```json
{ "status": "ok", "server_time": "2026-12-09T04:00:10.000Z", "worker_id": "0193..." }
```

- Worker 身份只来自 Bearer 认证结果；请求体中的 `worker_id` 会被严格 JSON 拒绝（400）。
- 更新 `last_seen`、`status='online'` 与 `capabilities_json`；不修改安全状态，不写审计。
- disabled / revoked / 错误 Token 一律 401，文案不区分内部原因。

### 5.5 信任边界

- 管理接口没有用户身份认证，依赖「只监听回环 + Host/Origin」的本地边界；不能称为多用户管理员权限。
- 配对码与 Worker Token 不属于身份认证体系之外的可信声明：Worker 身份只由 Hub 的 Token 校验结果确定。
- 任何情况下不得把 Token、配对码或它们的哈希写入日志、审计或普通查询响应。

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
