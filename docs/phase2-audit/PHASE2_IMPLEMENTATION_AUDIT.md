# 第二阶段功能实现审计报告

> 审计日期：2026-12-09
> 审计对象：`afda23b42dbc229949850a50792660552bf515ba`
> 审计方式：源码阅读 + 测试执行 + 文档对照
> **本次未修改任何业务代码、未提交、未推送**

---

## 一、项目当前状态

### 1.1 Git

| 项 | 值 |
|---|---|
| 分支 | `main` |
| HEAD | `afda23b42dbc229949850a50792660552bf515ba` |
| 工作区 | **CLEAN**（除本次新增的审计报告外无改动） |
| 提交历史 | 2 个提交（基线 + 平台依赖修复） |

### 1.2 本地验证结果（本次实测）

| 检查 | 结果 | 证据 |
|---|---|---|
| `go build ./...` | **PASS** | exit=0 |
| `go vet ./...` | **PASS** | exit=0 |
| `go test ./...` | **PASS** | **167 项通过，0 失败** |
| `npm run type-check` | **PASS** | exit=0 |
| `npm run build` | **PASS** | 上一轮已验证，本轮未重复 |

### 1.3 Race Detector

**PASS**（GitHub Actions 实测，非本地推断）

```
run#48204297062  sha=afda23b  conclusion=success
  Race Detector: CGO_ENABLED=1, go1.27.4 linux/amd64, gcc 15.2.0
                 go test -race -count=1 ./...  → 全部 ok，无 DATA RACE
```

### 1.4 代码体量实况

| 包 | 源码行 | 测试行 | 测试函数 |
|---|---|---|---|
| `internal/execution` | **1743** | 2818 | 62 |
| `internal/security` | 475 | 583 | 27 |
| `internal/database` | 319 | 1234 | 32 |
| `internal/httpapi` | **285** | 0 | 0 |
| `internal/config` | 176 | 110 | 6 |
| `internal/task` | 143 | 195 | 7 |
| `internal/event` | 108 | 166 | 4 |
| `internal/domain` | 88 | 0 | 0 |
| `workers/windows` | **124** | 0 | 0 |
| `services/hub` | 151 | 0 | 0 |

**关键观察**：业务逻辑高度集中在 `execution`，而 `httpapi` 与 `workers` 极薄。

---

## 二、功能完成度总表

| 模块 | 完成度 | 代码位置 | 测试情况 | 主要缺口 |
|---|---|---|---|---|
| 项目 CRUD | **NOT_IMPLEMENTED** | `internal/project/`（**空目录**） | 无 | 无包、无服务、无 API；仅有测试用的裸 INSERT 辅助函数 |
| Worker 配对 | **NOT_IMPLEMENTED** | `internal/agent/`（**空目录**） | 无 | 无 enroll、无 Token 签发、无 revoke；`enrollment_tokens` 表零代码引用 |
| Worker 心跳 | **NOT_IMPLEMENTED** | 无 | 无 | 无 heartbeat handler；`abandon_task_ids` 只存在于注释 |
| 租约与任务生命周期 | **COMPLETE** | `internal/execution/{service,reclaim,store}.go` | 62 个测试函数 | 覆盖领取/续租/释放/完成/失败/回收/取消，含并发与竞态测试 |
| 任务状态机 | **COMPLETE** | `internal/task/state.go` | 7 个测试函数 | 8 状态、转换表、`OccupiesExecution` 完整 |
| 任务上报（日志/步骤/命令/产物） | **SCAFFOLD** | 仅数据库表 | 表结构测试 | `task_logs`/`task_commands`/`task_artifacts` **零业务代码** |
| 审批状态机 | **NOT_IMPLEMENTED** | `internal/approval/`（**空目录**） | 无 | 仅 4 处「取消 pending 审批」UPDATE；无创建/决策/长轮询 |
| WebSocket | **SCAFFOLD** | `internal/httpapi/server.go` `/ws` | 无 | 返回 501；`event` 包**无 seq/epoch** |
| HTTP API | **SCAFFOLD** | `internal/httpapi/server.go` | 0 | 4 个路由，其中 3 个真实（health/ready/system-info） |
| OpenCode Runtime | **NOT_IMPLEMENTED** | 无 `internal/opencode` | 无 | Worker 不调用 `opencode run` |
| Windows Worker | **SCAFFOLD** | `workers/windows/main.go`（124 行） | 0 | 仅启动自检（version/models），无 Hub 连接、无领取、无执行 |
| 前端 | **PARTIAL** | `apps/web/src/` | type-check 通过 | 代码已接 21 个 API 调用点，但后端全 501；无 WebSocket |
| 审计事件 | **NOT_IMPLEMENTED** | `internal/audit/`（**目录不存在**） | 无 | `audit_events` 表零代码引用；`seq` 无自增机制 |

**完成度定义**：COMPLETE（实现完整+关键路径有测试）/ PARTIAL（有实现但缺关键流程）/ SCAFFOLD（只有结构或占位）/ NOT_IMPLEMENTED（无实现）/ BLOCKED（依赖外部条件）

---

## 三、API 接口清单

### 3.1 实际实现的端点（4 个）

| 方法 | 路径 | 处理函数 | 认证 | 状态 |
|---|---|---|---|---|
| GET | `/healthz` | `handleHealth` | 无 | **COMPLETE** |
| GET | `/readyz` | `handleReady` | 无 | **COMPLETE**（只读探针） |
| GET | `/api/v1/system/info` | `handleSystemInfo` | 无 | **COMPLETE** |
| GET | `/api/v1/ws` | `handleWebSocket` | 无 | **SCAFFOLD**（返回 501） |

**中间件（真实生效）**：
- `hostAndOriginGuard` — Host + Origin 校验（DNS rebinding 防护）
- `corsForLocalConsole` — 精确来源回显
- `requestLogger`、`RequestID`、`Recoverer`

### 3.2 占位端点（全部返回 501）

| 前缀 | 文档定义接口数 | 代码状态 |
|---|---|---|
| `/api/v1/projects/*` | 9 | 501 |
| `/api/v1/tasks/*` | 17 | 501 |
| `/api/v1/agents/*` | 7 | 501 |
| `/api/v1/worker/*` | 15 | 501 |
| `/api/v1/dashboard/*` | 1 | 501 |
| `/api/v1/settings/*` | 2 | 501 |

**文档定义 58 个接口，实际实现 4 个（3 个真实 + 1 个占位）。**

### 3.3 请求/响应结构

**无法审计**——没有业务 handler，没有参数解析与响应序列化代码。

### 3.4 关键接口存在性核对（本次实测）

| 文档声明 | 代码实际 | 结论 |
|---|---|---|
| `POST /worker/enroll` | **不存在** | 缺失 |
| `POST /worker/register` | **不存在** | 缺失 |
| `GET /worker/policy` | **不存在** | 缺失 |
| `POST /worker/heartbeat` | **不存在** | 缺失 |
| `POST /worker/tasks/claim` | **不存在** | 缺失 |
| `GET /tasks?updated_since=` | **不存在** | 缺失 |
| `POST /tasks/{id}/review/approve` | **不存在** | 缺失 |
| `POST /tasks/{id}/approvals/{aid}/decide` | **不存在** | 缺失 |
| `abandon_task_ids` 响应字段 | 只在注释中出现 | 未实现 |

---

## 四、数据库完成度

### 4.1 迁移实况

| 文件 | 行数 | 内容 |
|---|---|---|
| `00001_init.sql` | 442 | 14 张表 + 41 个索引/唯一约束 |
| `00002_settings_seed.sql` | 21 | 7 项运行级设置 |

**结构质量：高。** 分区唯一索引 `ux_task_executions_one_active`、artifact 三态 CHECK、外键级联规则均与设计文档一致，且有测试覆盖（`database_test.go` 32 个测试函数）。

### 4.2 表使用情况

| 表 | 非测试代码引用 | 状态 | 说明 |
|---|---|---|---|
| `projects` | 6 | **部分使用** | 仅测试辅助 INSERT；无 CRUD、无路径校验 |
| `agents` | 14 | **部分使用** | 领取时更新指针/状态；无配对、无 Token 签发 |
| `enrollment_tokens` | **0** | **未使用** | 表存在，无任何代码 |
| `enrollment_usages` | **0** | **未使用** | 同上 |
| `tasks` | 42 | **已使用** | 创建、状态流转、取消标记 |
| `task_executions` | 36 | **已使用** | 完整生命周期 |
| `task_steps` | 2 | **部分使用** | 仅 Hub 写入 claimed 首步 |
| `task_logs` | **0** | **未使用** | 无写入、无读取 |
| `task_commands` | **0** | **未使用** | 无写入、无读取 |
| `task_artifacts` | **0** | **未使用** | 状态机字段齐备，无上传逻辑 |
| `task_approvals` | 8（4 处 UPDATE） | **部分使用** | 仅「结束 execution 时取消 pending 审批」 |
| `service_tokens` | **0** | **未使用** | V0.1 预留，符合设计 |
| `audit_events` | **0** | **未使用** | 表存在，无写入 |
| `hub_settings` | 4 | **部分使用** | 仅种子数据，无读写 API |

### 4.3 约束与风险

| 项 | 状态 | 说明 |
|---|---|---|
| `ux_task_executions_one_active`（分区唯一） | **已使用** | 5 个测试覆盖，含 `waiting_approval` 场景 |
| `ux_task_executions_attempt` | **已使用** | 防止重复 attempt_no |
| `ux_task_executions_claim` | **已使用** | 防随机碰撞 |
| 外键 `ON DELETE CASCADE/RESTRICT/SET NULL` | **已使用** | 有测试验证 |
| `audit_events.seq` | **存在风险** | `INTEGER NOT NULL` 但**无 AUTOINCREMENT、无触发器**；`audit` 包不存在 → 无人维护序号 |
| `task_artifacts.status` 状态机 | **仅结构** | CHECK 约束正确，但无业务代码，`ready` 语义无法验证 |

---

## 五、安全问题清单

### P0（重大安全风险）

**无。** 未发现可导致系统或数据重大损害的问题。

理由：HTTP 业务层未实现，所有写操作只能通过内部领域方法调用，无外部攻击面。

### P1（高风险授权/隔离/一致性）

#### P1-1：`CreateProject` 无任何路径校验，直接落库

| 项 | 内容 |
|---|---|
| 位置 | `internal/execution/task_service.go:152` `CreateProject` |
| 触发条件 | 任何调用方传入任意 `rootPath` 与 `rootPathKey` |
| 实际影响 | 可注册任意路径为「授权项目」，包括 `C:\Windows`、UNC 路径、含 `..` 的路径 |
| 现状 | **仅测试辅助函数**（注释已写明「供测试与后续 API 使用」），当前无外部入口 |
| 测试覆盖 | 无 |
| 建议 | 接入 API 前必须补：`security.PathChecker` 白名单校验 + 路径规范化 + Git 工作区验证 + 重复检测 |

**验证证据**：
```go
func (service *Service) CreateProject(
	ctx context.Context, projectID, name, rootPath, rootPathKey string,
) error {
	// 直接 INSERT，无校验
	_, err := service.db.ExecContext(ctx, `INSERT INTO projects ...`)
}
```

#### P1-2：`CreateAgent` 不签发 Token，且接受任意 tokenHash

| 项 | 内容 |
|---|---|
| 位置 | `internal/execution/task_service.go:167` `CreateAgent` |
| 触发条件 | 调用方传入任意 `tokenHash`（含空串或明文） |
| 实际影响 | 可创建无凭据或凭据可控的 Agent；若将来直接暴露，等价于绕过身份体系 |
| 现状 | 仅测试辅助函数 |
| 测试覆盖 | 无 |
| 建议 | 实现配对服务时：`security.GenerateToken` → 存哈希 → 明文仅返回一次 |

#### P1-3：Token 逻辑重复实现，存在不一致风险

| 项 | 内容 |
|---|---|
| 位置 | `internal/execution/token.go`（`generateClaimToken`/`hashClaimToken`）与 `internal/security/token.go`（`GenerateToken`/`HashToken`） |
| 触发条件 | 两处实现若将来分别修改（如前缀、编码、哈希算法） |
| 实际影响 | 凭据生成与校验不一致 → 合法 Worker 被拒或伪造通过 |
| 现状 | 两处当前算法一致（SHA-256 + base64url + 32 字节），但**security 包的函数未被业务代码调用** |
| 测试覆盖 | 两处各自有测试，但无「交叉一致性」测试 |
| 建议 | 统一到 `security` 包，`execution` 只引用；或添加交叉测试断言两者输出相同 |

**验证证据**：`security.HashToken`/`VerifyToken`/`GenerateToken`/`Redact`/`ExtractBearerToken` 在 `httpapi` 与 `execution` 中**零调用**。

#### P1-4：`security` 包的脱敏能力未接入任何写入路径

| 项 | 内容 |
|---|---|
| 位置 | `internal/security/redact.go` `Redact()` |
| 触发条件 | 日志/审计/任务结果写入时 |
| 实际影响 | 当前无写入路径，故无实际泄露；但一旦实现上报，若不接脱敏会泄露 Token |
| 现状 | `Redact` 零业务调用 |
| 测试覆盖 | 有（6 个脱敏规则测试） |
| 建议 | Phase 2-C（任务上报）必须强制走 `Redact`，并加「写入前必经脱敏」的构造约束 |

### P2（中风险边界/可靠性）

#### P2-1：`event` 包无 `seq`/`epoch`，WebSocket 一致性方案未落地

| 项 | 内容 |
|---|---|
| 位置 | `internal/event/bus.go` |
| 实际影响 | 无法实现文档 §6.2 的「先订阅→取 watermark→读库→发快照」防漏事件方案 |
| 现状 | `Bus` 只有简单 pub/sub + 丢弃计数 |
| 建议 | Phase 2-E 实现时补 `seq`（原子递增）+ `epoch`（启动 UUID） |

#### P2-2：`audit_events.seq` 无自动生成机制

| 项 | 内容 |
|---|---|
| 位置 | `database/migrations/00001_init.sql:398` |
| 实际影响 | 若应用层忘记赋值或并发写入，`seq` 可能重复/跳号，破坏审计顺序 |
| 现状 | `audit` 包不存在，无代码维护 |
| 建议 | 用 `AUTOINCREMENT` 或在写入事务内 `SELECT MAX(seq)+1`，并加唯一索引 |

#### P2-3：`CheckWritable` 语义已变更但命名未改

| 项 | 内容 |
|---|---|
| 位置 | `internal/database/database.go:110` |
| 实际影响 | 函数名暗示「验证可写」，实际已改为只读探测（读 `goose_db_version`） |
| 现状 | 有注释说明，但名字会误导后续调用方 |
| 建议 | 重命名为 `CheckSchemaReady` 或类似 |

### P3（优化建议）

| # | 项 | 建议 |
|---|---|---|
| P3-1 | `go.mod` module 路径为 `github.com/acmpjob/ai-agent-platform`，与仓库 `github.com/15844229646/ai-agent-platform` 不一致 | 对外发布前统一 |
| P3-2 | 前端 chunk 1,206 KB（Arco 全量引入） | 按需引入组件 |
| P3-3 | `execution` 包承担了 `CreateProject`/`CreateAgent` 等非 execution 职责 | 拆分到 `project`/`agent` 包 |

### 关于 P1 跨任务授权缺陷的复查结论

**已修复且覆盖完整。**

| 检查 | 结果 |
|---|---|
| `VerifyClaimToken` 签名含 `taskID` | ✅ |
| SQL 条件含 `AND task_id = ?` | ✅ |
| 调用点数量 | 2 处（`MarkRunning`、`endExecutionWithSummary`），**均传 taskID** |
| 是否有绕过归属校验的入口 | **无**（`reclaim`/`LockTaskForCancel`/`ForceCancelExpired` 不接收外部 token，属系统操作） |
| 测试覆盖 | `infoleak_test.go` 8 项 + `ownership_test.go` 8 项 + 4 个 `audit_*_test.go` |

**结论：所有接收 claim token 的外部入口都经过归属校验。**

---

## 六、文档与实现差异

| # | 文档声明 | 代码实际 | 差异类型 |
|---|---|---|---|
| 1 | 58 个 HTTP 接口（`api-design.md`） | 4 个路由，3 个真实 | **代码缺失** |
| 2 | Worker 有配对/心跳/领取/执行（`agent-design.md`） | 仅启动自检 124 行 | **代码缺失** |
| 3 | WebSocket 有 seq/epoch/快照一致性（`architecture.md` §6） | 返回 501，`event` 无 seq | **代码缺失** |
| 4 | 审批状态机 5 态（`api-design.md` §4.8-4.10） | 仅「取消 pending」；无创建/决策/长轮询 | **代码缺失** |
| 5 | 产物上传状态机 uploading→ready→failed（`database-design.md` §2.10） | 表结构正确，**零业务代码** | **部分一致**（结构对，逻辑缺） |
| 6 | `abandon_task_ids` 是心跳响应字段（`api-design.md` §4.2） | 只在注释出现 | **代码缺失** |
| 7 | `updated_since` 复合游标（`api-design.md` §1.6） | `server.go` 中提到但无实现 | **代码缺失** |
| 8 | `opencode.jsonc` 由 Worker 写入（`agent-design.md` §9.4） | 无相关代码 | **代码缺失** |
| 9 | `audit_events` append-only 且可靠序号（`security-design.md` §9） | 表存在，无代码，`seq` 无自增 | **部分一致** |
| 10 | 任务状态机 8 状态转换表（`architecture.md` §4.3） | **完全一致**，有 7 个测试函数覆盖 | **一致** |
| 11 | execution 部分唯一索引（`database-design.md` §2.6） | **完全一致**，5 个测试覆盖 | **一致** |
| 12 | 连接池 8 + `_txlock=immediate`（`database-design.md` §1.1） | **一致**，有回归测试 | **一致** |
| 13 | `WriteTx`/`ReadTx` 统一入口（`database-design.md` §1.1） | **一致**，8 处写事务全走 `WriteTx`，无裸 `BeginTx` | **一致** |

**整体判断**：**数据库与 execution 核心的设计-实现一致性高**；**HTTP/Worker/审批/WebSocket 四层基本是设计文档先行、代码未跟上**。

文档本身**未过期**（描述的是目标设计），但需要注意：阅读 `docs/` 会得到「功能已设计完成」的印象，而实际实现度约 **Phase 2 的 25%**（按模块计：execution 完整，其余多为空或占位）。

---

## 七、第二阶段剩余开发任务

### Phase 2-A：项目 CRUD 与路径白名单

**开发目标**：让「登记一个本地仓库」这件事真正可用且安全。

**涉及文件**：
- 新建 `internal/project/{service,store,path}.go`
- `internal/httpapi/projects.go`
- 复用 `internal/security/path.go`

**前置依赖**：无（可立即开始）

**具体任务**：
1. `project.Service.Create/Get/List/Update/Archive`
2. 路径校验：绝对路径、拒 `..`、拒 UNC、`PathChecker` 白名单、`EvalSymlinks`
3. Git 工作区验证：`git rev-parse --is-inside-work-tree` + `--show-toplevel`
4. `root_path_key` 规范化（小写 + 正斜杠 + 去尾斜杠）
5. 重复路径检测（409）
6. 归档而非物理删除（`RESTRICT` 保护）
7. 6 个 HTTP 端点 + DTO + 错误映射

**验收标准**：
- 路径穿越、UNC、junction 逃逸全部被拒
- 非 Git 目录被拒
- 重复注册返回 409
- 归档后新任务无法创建

**测试要求**：
- 每个拒绝场景一个用例（含 Windows/Linux 双平台）
- 白名单边界（相似前缀、跨卷）
- 归档后行为

**安全要求**：
- Hub 只做格式与白名单校验（不执行 git）
- 「目录存在」检查标注为「尽力而为」，不作为安全边界

### Phase 2-B：Worker 配对、认证与心跳

**开发目标**：Worker 能安全地证明身份并保持在线。

**涉及文件**：
- 新建 `internal/agent/{service,store,enrollment}.go`
- `internal/httpapi/worker_auth.go`、`worker_enroll.go`、`worker_heartbeat.go`
- 复用 `internal/security/token.go`

**前置依赖**：Phase 2-A（Agent 需要关联项目能力）

**具体任务**：
1. `enrollment_tokens` 服务：生成 / 校验 / 撤销 / 用量计数
2. `POST /worker/enroll`：配对 → 签发 Agent Token（明文一次）→ 存哈希
3. 同名冲突处理：未停用 → 409；已停用 → 接管
4. Token 认证中间件（`Authorization: Bearer`）
5. `POST /worker/heartbeat`：更新 `last_seen`、续租当前 execution、返回 `abandon_task_ids`/`cancel_task_ids`
6. `GET /worker/policy`：下发 `allowed_roots` 等策略
7. Agent 管理端点：disable / enable / token rotate / revoke

**验收标准**：
- 无配对凭据无法注册
- 同名未停用无法抢占
- 停用后 Token 立即失效
- 心跳续租使租约延长
- 心跳返回正确的 abandon/cancel 列表

**测试要求**：
- 配对凭据单次性、过期、撤销
- 同名冲突三条分支
- Token 轮换后旧 Token 失效
- 心跳续租与执行 ID 绑定

**安全要求**：
- Token 只存 SHA-256，明文仅返回一次
- enable 不恢复旧 Token（`requires_token_rotation`）
- 不信任请求体 `agent_id`，身份只从 Token 解析

### Phase 2-C：任务上报与执行轮次

**开发目标**：Worker 能把执行过程真实回传，且不污染历史轮次。

**涉及文件**：
- 新建 `internal/artifact/{service,store,upload}.go`
- `internal/httpapi/worker_report.go`（status/logs/steps/commands/artifacts）
- 复用 `execution` 的 `VerifyClaimToken`

**前置依赖**：Phase 2-B（需要认证的 Worker 身份）

**具体任务**：
1. `POST /worker/tasks/claim`（接 `execution.Claim`）
2. `POST /worker/tasks/{id}/status`（接 MarkRunning/Complete/Fail）
3. `POST /worker/tasks/{id}/logs`（批量 + `INSERT OR IGNORE` + `Redact`）
4. `POST /worker/tasks/{id}/steps`（upsert）
5. `POST /worker/tasks/{id}/commands`（含 decision 字段）
6. `POST /worker/tasks/{id}/artifacts`（inline + multipart + 状态机 + 临时文件 + hash + rename）
7. `GET /tasks/{id}/logs|steps|commands|artifacts`（读取，按 execution 隔离）

**验收标准**：
- 所有上报必须带 `task_id`+`execution_id`+`claim_token`
- 旧 execution 上报被拒（409）
- 重复日志不重复入库
- 产物只有 `ready` 可读
- 日志写入前经过脱敏

**测试要求**：
- 跨任务上报全部拒绝
- 迟到上报拒绝
- 幂等（重复 seq）
- 产物状态机三分支
- 脱敏规则命中

**安全要求**：
- 强制归属校验（复用已验证的 `VerifyClaimToken`）
- 脱敏为写入路径的强制步骤
- 产物路径由服务端生成，不信任客户端文件名

### Phase 2-D：审批状态机

**开发目标**：危险操作能真正被人工拦截。

**涉及文件**：
- 新建 `internal/approval/{service,store}.go`
- `internal/httpapi/worker_approval.go`、`approval_decide.go`

**前置依赖**：Phase 2-C（审批挂在 execution 上）

**具体任务**：
1. `POST /worker/tasks/{id}/approvals`（创建，`external_request_id` 幂等）
2. `GET /worker/tasks/{id}/approvals/{aid}/wait`（长轮询，提前返回 5 种条件）
3. `POST /tasks/{id}/approvals/{aid}/decide`（条件 UPDATE，校验 execution active）
4. `POST /worker/tasks/{id}/approvals/{aid}/reply-confirm`（送达确认，幂等）
5. 超时清理：`decided_at` 超时无 `reply_confirmed_at` → failed

**验收标准**：
- execution 已结束时决策返回 409
- 决策幂等（相同 200 / 不同 409）
- 长轮询在取消/结束时提前返回
- 已批准但未送达超时后任务 failed

**测试要求**：
- 审批 × 租约过期的完整时序
- 同一 external_request_id 不重复创建
- reply-confirm 幂等
- 信息泄漏（错误 token 不能探测审批状态）

**安全要求**：
- **必须说明**：审批只记录「是否批准」，**不构成命令执行的实际拦截**。真正的拦截依赖 OpenCode permissions（deny 规则）+ Worker 进程边界。审批不能替代 OS 沙箱。

### Phase 2-E：WebSocket 实时通信

**开发目标**：控制台能实时看到日志与状态变化。

**涉及文件**：
- `internal/event/bus.go`（加 seq/epoch）
- `internal/httpapi/ws.go`
- 前端 `apps/web/src/api/ws.ts` + 各视图接入

**前置依赖**：Phase 2-C（有真实事件可推）

**具体任务**：
1. `Bus` 增加 `seq`（原子递增）+ `epoch`（启动 UUID）
2. 连接：先 Subscribe → 取 watermark → 读库快照 → 发 snapshot → 转发缓冲（跳过 `seq<=watermark`）
3. Host/Origin 校验（升级前）
4. 单写协程（避免并发写同一连接）
5. 心跳：服务端 ping 25s / 客户端超时 40s / 服务端读超时 70s
6. 客户端断线重连 + `updated_since` 补齐

**验收标准**：
- 无事件丢失（gap 检测触发重连）
- 无并发写 panic
- epoch 变化后客户端重新拉快照

**测试要求**：
- seq 单调性（并发发布）
- 快照与缓冲不重复
- 慢订阅者不阻塞发布

**安全要求**：
- WS Origin 必须在白名单
- 不通过 WS 下发任务（只读推送）

### Phase 2-F：完整 HTTP API 与前端接入

**开发目标**：控制台从「骨架」变成「可用」。

**前置依赖**：Phase 2-A ~ 2-E

**具体任务**：
1. 补齐 Dashboard 汇总接口
2. 补齐 System settings 读写
3. 前端：接真实数据、错误态、空态、加载态
4. 前端：任务详情多轮次切换（execution 历史）
5. 前端：审批与验收分离的 UI

**验收标准**：
- 无数据时显示空态（不显示假数据）
- Hub 断开时明确报错
- 多轮任务可区分轮次

### Phase 2-G：OpenCode Runtime 与 Windows Worker 端到端

**开发目标**：真正能改代码。

**前置依赖**：Phase 2-B ~ 2-F

**涉及文件**：
- 新建 `workers/windows/internal/{client,opencode,collect,sandbox,redact,report}/`

**具体任务**：
1. Hub HTTP 客户端（重试、退避）
2. 配对 → 凭据落盘（收紧 ACL）
3. 心跳循环（带 execution_id + claim_token）
4. `opencode.jsonc` 写入（模板校验 + 冲突不覆盖 + 原子替换）
5. `opencode run --format json` 子进程（cwd=项目根）
6. JSONL 解析 → logs/steps/commands
7. 进程树终止（Job Object 或 taskkill）
8. Git 采集（status/diff/HEAD/is_worktree）
9. 产物上报（客户端生成 artifact_id）
10. 失租止血（收到 409 → 杀进程 + 清队列）

**验收标准**（必须真实执行，不允许推断）：
- 一次性测试仓库里完成一次真实改动
- diff 与真实 `git diff` 一致
- 取消后子进程树无残留
- Worker 强杀后租约回收、任务可重领

**测试要求**：
- JSONL 解析用固化样本
- 路径校验全用例
- 进程树终止验证（检查孤儿进程）

**安全要求**：
- 路径白名单 = 本地 ∩ Hub 策略
- `test_command` 只取项目记录原值
- 不将 API Key 传给 Hub

### 任务顺序说明

**实际执行顺序建议**：2-A → 2-B → 2-C →（2-D 与 2-E 可并行）→ 2-F → 2-G

**理由**：
- 2-A、2-B 是纯 Hub 侧，无外部依赖，可立即开工
- 2-C 依赖 2-B 的认证身份（否则上报无法验权）
- 2-D、2-E 都依赖 2-C 的 execution 与事件，彼此独立可并行
- 2-F 需要后端接口齐备
- 2-G 是最大块，且依赖前面所有层；同时它包含最多未验证项（进程树、serve 模式）

---

## 八、下一步建议

### 唯一推荐：**立即开始 Phase 2-A（项目 CRUD 与路径白名单）**

**原因（按重要性排序）**：

1. **零外部依赖**，可立即开工，不需要等任何前置。
2. **安全风险最集中**：当前 `CreateProject` 无校验（P1-1），是整个系统权限模型的入口。路径白名单一旦有漏洞，后续所有隔离都失去意义。
3. **是其他所有层的前置**：没有项目，就无法创建任务、无法领取、无法上报。它是数据流的最上游。
4. **`security` 包已就绪**：`PathChecker`、`NormalizePath` 等已实现并有 27 个测试，Phase 2-A 主要是「接线」而非「造轮子」。
5. **可验证性高**：路径校验有明确的对抗性用例（穿越、UNC、junction、相似前缀），能用测试证明有效，不依赖外部环境。
6. **体量可控**：预计 300-400 行源码 + 测试，一次可完成，不会拖成长周期。

**不建议先做的**：
- Phase 2-G（OpenCode）：包含过多未验证项，过早开始会返工
- Phase 2-E（WebSocket）：没有真实事件源，做了也无法验证

**Phase 2-A 的第一个具体任务**：
> 在 `internal/project` 下实现 `Service.Create`，把现有的 `security.PathChecker`、路径规范化、Git 工作区验证串起来，并用表驱动测试覆盖全部拒绝场景。

---

## 附录：本次审计使用的验证命令

```powershell
git branch --show-current          # main
git rev-parse HEAD                 # afda23b42dbc229949850a50792660552bf515ba
git status --short                 # CLEAN
go build ./...                     # exit 0
go vet ./...                       # exit 0
go test ./... -count=1             # 167 PASS / 0 FAIL
cd apps/web && npm run type-check  # exit 0
```

**未执行**（本次不需要）：
- `go test -race ./...`：已在 GitHub Actions 验证通过（run#48204297062）
- 模型 API 调用：按要求避免产生费用
- OpenCode interactive 链路：无实现，无法验证

**工作区状态**：除本报告外无任何改动，可 `git status` 确认。
