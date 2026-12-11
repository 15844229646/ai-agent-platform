# 开发路线图

阶段是**顺序执行**的，上一阶段验收不过不进下一阶段。每阶段结束必须更新本文档与受影响的设计文档。

> 2026-12-08 按 API 审查意见修订：第二阶段范围扩充（配对注册、租约续期、状态机修正、命令审计、租约清理后台任务）；第三阶段增加两种执行模式与取消机制；第四阶段同步 WebSocket 序号与重连语义。

## 第一阶段：项目初始化与技术文档（已完成）

### 交付物

- [x] 目录结构（`apps/` `services/` `workers/` `internal/` `database/` `configs/` `scripts/` `docs/`）
- [x] `AGENTS.md`、`README.md`
- [x] 设计文档七份 + ADR 十份
- [x] Go 模块与依赖锁定
- [x] Hub 骨架：配置加载、SQLite 连接（WAL/外键/busy_timeout）、Goose 迁移、`/healthz` `/readyz` `/api/v1/system/info`
- [x] **Host / Origin 守卫**：DNS rebinding 防护、CORS 精确回显（已实测：伪装 Host → 403）
- [x] **路径白名单用 `filepath.Rel`**：相似前缀目录拒绝、UNC 拒绝（已实测）
- [x] **时间格式统一**：UTC + RFC3339 三位毫秒
- [x] Vue 控制台骨架：Vite + TS + Arco Design Vue + Pinia + Router，六个页面壳 + 侧边布局
- [x] 开发脚本（`scripts/dev-hub.ps1`、`scripts/dev-web.ps1`、`scripts/verify-phase1.ps1`）
- [x] `.gitignore`
- [x] 核心算法带测试：状态机转换表、路径白名单、Host/Origin 守卫、Token 哈希与脱敏、事件总线、迁移与外键约束
- [x] **API 设计审查修订**（见 0.1.1-doc）：配对注册闭环、租约续期、状态机修正、命令审计、WS 序号、MCP 预留认证

### 验收命令（真实执行，不许跳过）

```powershell
cd D:\.AcmpJob\ai-agent-platform
.\scripts\verify-phase1.ps1     # go build / go vet / go test / gofmt / 前端 type-check / build
```

---

## 第二阶段：Hub 核心功能

### 进度（2026-12-08 更新）

**已完成**：

| 项 | 状态 | 说明 |
|---|---|---|
| 数据库迁移（14 张表） | ✅ 完成 | `00001` 按最终形态重写；全部索引、外键、CHECK 落地 |
| `internal/domain` | ✅ 完成 | 时间格式、UUIDv7、领域错误 |
| `internal/task`（状态机） | ✅ 完成 | 8 状态转换表 + `OccupiesExecution` |
| `internal/execution`（核心） | ✅ 完成 | CreateTask / Claim / MarkRunning / RenewLease / Release / Complete / Fail / Reclaim / Cancel / ForceCancel |
| 连接池与事务模式 | ✅ 完成 | 池 8 + `_txlock=immediate`（修掉锁升级死锁） |
| 单元 + 压力测试 | ✅ 完成 | 见下方验收结果 |

**未开始**：

| 项 | 说明 |
|---|---|
| HTTP API 层 | 全部端点仍返回 501 |
| 配对注册业务逻辑 | 表已建，服务未写 |
| 项目 CRUD 业务逻辑 | 表已建，服务未写 |
| 日志/步骤/命令/产物的上报服务 | 表已建，写入接口未写 |
| 审批状态机服务 | 表已建，决策/长轮询未写 |
| WebSocket 推送 | 事件总线已存在，但未接 seq/epoch 与 WS |
| 租约清理后台任务 | `ReclaimAllExpired` 已实现，未接定时器 |
| 审计写入 | 表已建，未接写入点 |

### 范围

1. **表结构重写**（配合 ADR-0011）
   - 新增 `task_executions`
   - steps / logs / commands / artifacts / approvals 增加 `execution_id`，唯一约束改为 `(execution_id, ...)`
   - 从 `tasks` 移除 `claim_token` / `lease_expires_at`
   - 新增 `enrollment_tokens` / `enrollment_usages` / `audit_events` / `service_tokens`
   - `projects` 增加 `root_path_key` / `git_root` / `verified_at`

2. **配对注册闭环**
   - 首次启动生成并打印配对凭据（仅一次）
   - `/worker/enroll`、Token 签发、名称冲突不重置
   - 停用 / 启用（不恢复 Token）/ 轮换 / 撤销配对凭据

3. **任务领取事务**
   - 按模型能力过滤候选（不是领到再回滚）
   - 原子占位 + 创建 execution + 生成 claim_token（只存哈希）+ 写首步 + COMMIT 后发事件
   - `model_unavailable` 由后台巡检用独立事务处理，不消耗尝试次数

4. **心跳与租约续期**
   - 校验 agent 归属 + `execution_id` + claim_token 哈希 + 未过期
   - 失败返回 `abandon_task_ids`

5. **状态机**
   - 完整转换表（含 `waiting_approval` 的 release 与回收）
   - `review` 时结束 execution 并清租约
   - `cancel_requested` 优先级高于一切重排路径
   - 所有终态与回 pending 路径都必须结束 execution

6. **租约清理后台任务**
   - 每 30s，逐条独立事务
   - 取消 > 超上限 > 回队列
   - 同时取消该轮 pending 审批

7. **日志 / 步骤 / 命令 / 产物**
   - 全部按 `execution_id` 隔离
   - 产物客户端生成 `artifact_id` 实现幂等
   - 上传 tmp 写入 + fsync + rename；容量限制（单文件/单轮/全局）
   - 下载支持 Range

8. **审批**
   - 状态机 `pending → approved/rejected/expired/cancelled`
   - `UNIQUE(execution_id, external_request_id)` 幂等
   - 长轮询支持取消/租约失效提前返回
   - 送达证据链（`delivered_at` / `reply_confirmed_at` / `reply_status`）
   - 未送达超时 → failed + 审计

9. **WebSocket**
   - 先 Subscribe → 取 seq → 读库 → 发 snapshot → 跳过 `seq <= watermark`
   - 客户端 seq 连续性校验 + gap 断开
   - epoch 变化处理
   - 心跳参数：服务端 ping 25s / 客户端超时 40s / 服务端读超时 70s

10. **增量查询**
    - `(updated_at, id)` 复合游标，不透明 `next_cursor`
    - `has_more` 用 `LIMIT n+1` 判断
    - 文档明确「分页非一致性快照」

11. **安全中间件**
    - Host 校验（DNS rebinding）、Origin 校验、精确 CORS
    - WS Origin 校验
    - 双端一致的脱敏（含 `enr_`）

12. **审计**
    - `audit_events` append-only，覆盖 api-design 第 9 节全部 action
    - 特别记录 `execution.late_report_rejected` / `approval.reply_unconfirmed`

13. **`opencode.jsonc` 模板接口**（第三轮新增）
    - `GET /projects/{id}/opencode-config` 返回模板内容 + `content_sha256` + `template_version`
    - `POST /worker/projects/{id}/opencode-config/report` 接收 Worker 写入结果
    - Hub **不写项目目录**，只生成文本
    - 审计只记 `content_sha256` 与 `status`，不记配置内容

### 验收（硬指标）

```powershell
go test ./internal/database/...   # 迁移、约束、连接池、事务锁模式
go test ./internal/task/...       # 状态机全部转换
go test ./internal/execution/...  # 领取、续租、释放、回收、取消
go test ./internal/security/...   # 路径、Token、Host/Origin
```

**`-race` 的现状（2026-12-08 实测）**：

本机**无法运行 `go test -race`**：

```text
go: -race requires cgo; enable cgo by setting CGO_ENABLED=1
```

原因：`-race` 需要 CGO，而本项目刻意选择纯 Go SQLite（`modernc.org/sqlite`，免 CGO，ADR-0003）。本机也没有 gcc/clang/cl。

替代验证手段（已执行）：

| 手段 | 结果 |
|---|---|
| 并发领取测试（20 goroutine 抢 1 任务）连跑 20 次 | 20/20 通过，每次恰好 1 个成功 |
| `database` + `execution` 全量测试连跑 15 轮 | 15/15 通过 |
| 压力测试：8 任务 × 6 Worker × 6 轮（含释放） | 不变式 `active ≤ 1` 成立，`attempt_count == execution 数` 成立 |
| 并发回收同一批过期轮次（5 Worker × 5 轮次） | 每轮恰好回收 1 次，无重复 |

**仍建议在有 CGO 环境时补跑 `-race`**。这是本阶段唯一的验证缺口，已记入未解决问题。

**必须单测的数据库约束**（已全部覆盖，见 `internal/database/database_test.go`）：

```text
ux_task_executions_one_active：
  · 插入第二个 active          → 必须失败      ✅ TestOneActiveExecutionPerTask
  · waiting_approval 期间插入  → 必须失败      ✅ TestWaitingApprovalStillOccupiesExecution
  · 结束旧轮次后插入           → 必须成功      ✅ TestOneActiveExecutionPerTask
  · 多轮 ended 共存            → 必须允许      ✅ TestOneActiveExecutionPerTask
  · 不同任务各自 active        → 必须允许      ✅ TestDifferentTasksCanEachHaveOneActiveExecution
```

**事务锁模式回归**（`internal/database/txlock_test.go`）：

```text
TestTransactionsUseImmediateLocking：
  · 8 并发「先读后写」事务     → SQLITE_BUSY 必须为 0
  · 若 DSN 丢了 _txlock=immediate → 测试失败
```

手工验收（curl）：

```text
1. 首次启动打印配对凭据 → enroll → 拿到 agent_token
2. 重放 enroll → 409（已用尽 / 名称冲突）
3. 建项目 → 建任务 → claim（拿到 execution_id + claim_token）
4. 上报 running → logs → artifacts → review
5. 检查：review 后该 execution status=ended，租约不可再用
6. 用 review/approve → completed
7. 另一任务：review/reject → pending → 重新 claim → 新 execution_id
8. 查第一轮的 logs：仍完整存在
9. 用第一轮的 claim_token 上报 → 409 execution_ended
10. 停心跳等租约过期 → 任务重排，attempt_count 未重复递增
11. 取消（执行中）→ 心跳拿 cancel_task_ids → cancelled
12. 带非白名单 Host → 403 origin_forbidden
13. 同一 artifact_id 二次上传 → 200 duplicate:true
14. 同一 artifact_id 不同内容 → 409
```

### 新增迁移

| 版本 | 文件 | 内容 |
|---|---|---|
| 1 | `00001_init.sql`（**重写**） | 第一阶段产物，从未在任何真实环境执行过，可直接改为含 `task_executions` 的最终形态 |
| 2 | `00002_settings_seed.sql` | 运行期设置初值（补 `approval_timeout_seconds`、`lease_sweep_interval_seconds`） |
| 3 | `00003_task_executions.sql` | 执行轮次表 + 索引 |
| 4 | `00004_execution_scoped_children.sql` | steps/logs/commands/artifacts 加 `execution_id`，唯一约束改为 `(execution_id, ...)` |
| 5 | `00005_approvals_execution.sql` | 审批状态机、`execution_id`、`external_request_id`、回复确认字段 |
| 6 | `00006_enrollment.sql` | `enrollment_tokens` + `enrollment_usages` |
| 7 | `00007_audit_events.sql` | 审计表 |
| 8 | `00008_service_tokens.sql` | 远程 MCP 凭据表 |
| 9 | `00009_projects_root_key.sql` | `root_path_key` / `git_root` / `verified_at` |
| 10 | `00010_index_tuning.sql` | 部分索引与复合游标索引 |

> `00001` 允许重写而非追加修正：它从未在任何真实环境执行过（只有临时测试库）。依靠后续迁移修补一个无人执行过的初版迁移，只会让历史变成没人读得懂的包袱。**已执行过的迁移永远只能追加。**

---

## 第三阶段：Windows Worker

### 范围

1. 配置加载 + 单实例锁 + 首次配对（凭据安全落盘、收紧紧缩 ACL）
2. Hub 客户端（心跳续租、claim、上报，**全部带 `execution_id`**）
3. 启动自检（`opencode --version` / `opencode models` 带重试）
4. **路径与 Git 验证（Worker 为权威）**
   - `filepath.Rel` 判定包含，拒绝 UNC / 设备前缀
   - `git rev-parse --is-inside-work-tree` + `--show-toplevel` 必须等于 root
   - worktree 识别（不靠 `.git` 是否目录）
5. **`opencode.jsonc` 写入（第三轮新增）**
   - 从 `GET /projects/{id}/opencode-config` 取模板
   - 校验 `content_sha256`、合法 JSON(C)、含 `permissions`、**无密钥特征**
   - 已存在且哈希不同 → **默认不覆盖**，上报 `conflict`
   - 覆盖时先备份 `opencode.jsonc.bak.<timestamp>`
   - 写入用 `.tmp` + fsync + `os.Rename`
   - 上报 `POST /worker/projects/{id}/opencode-config/report`
6. **两种执行模式**（`agent-design.md` 9.2）
   - `pre_authorize`：`opencode run --format json`
   - `interactive`：`opencode serve` + 权限请求转 Hub 审批
7. **取消与进程树终止**
   - Job Object 或 `taskkill /T /F`
   - **失租止血**：收到 `execution_ended` / `lease_expired` / `not_lease_holder` → 杀进程 + 清队列 + 不重试
8. JSONL / 事件解析 → logs / steps / commands 映射（带 `execution_id`）
9. Git 采集（status / diff / HEAD / is_worktree）
10. 测试命令执行（只执行 `projects.test_command` 原值，绝不从任务描述派生）
11. 脱敏 + 批量上报 + 待上报落盘（按 execution 分文件）
12. 产物上报（客户端生成 `artifact_id` 实现幂等）

### 验收

```powershell
go test ./workers/windows/...          # 解析器样本；路径校验；进程树终止；失租止血
go build -o agent-worker.exe .\workers\windows
```

端到端（用**一次性测试仓库**，不是本项目）：

```text
1. 首次配对 → 凭据落盘（ACL 收紧）
2. 二次启动 → 用已存 Token，不再 enroll
3. 提交只改一个文件的任务 → 日志实时、diff 与真实 git diff 一致
4. 执行中 Ctrl+C → 子进程树无孤儿 → 任务回 pending
5. 执行中控制台取消 → 子进程被杀 → cancelled
6. 强杀 Worker → 租约过期 → 可重新领取；旧 execution 上报被拒（409）
7. 同一任务第二轮 → 新 execution_id，第一轮日志/产物仍可查
8. worktree 作为项目 → 被识别为 Git 工作区
9. 非 Git 目录 → failed/not_git_worktree，不启动子进程
10. 取消宽限期超时后 Worker 恢复 → 上报被拒 → 自杀进程 + 清队列
```

### 必须实测的遗留项（阻塞点）

| # | 事项 | 影响 |
|---|---|---|
| 1 | 进程树终止是否留孤儿（Job Object vs taskkill） | 资源泄漏、双写仓库 |
| 2 | `opencode serve` 的 Basic Auth + 权限 reply 全链路 | `interactive` 模式可行性 |
| 3 | 长任务 stdout 是否流式 | 实时日志体验 |
| 4 | 是否需要 `--standalone` 避免连到桌面后台服务 | 并发污染 |

---

### P3 W1 进展（2026-12-11）

- **已实现**：`agent-worker run` 自动执行主循环（Claim→Start→Runner→Collector→Flush→Complete/Fail/Release），`capacity=1` 三重守卫、单一 goroutine 续租、LOST 安全收尾、关停 Release、路径交集与产物隔离；不自创 `task_timeout`（U3），退码 0 不解除 U2 fail-closed。
- **已测试**：真实 Hub（临时 DB + httptest）+ 本地 Runner 替身验 DB 终态——`review` / `failed(tool_failed)` / `cancelled` / 空队列不启 Runner / 上传失败不伪成功 / LOST 不 Complete / 槽位忙不双启 / 关停 Release（`workers/windows/run_loop_test.go`）。本机无 C 编译器，`-race` 标 NOT EXECUTED 待 CI 复验。
- **未实现（P4）**：Serve 启动管理、SSE 订阅、permission 处理/reconciliation、Hub–Serve 审批桥接、可信工具确认协议、`always`、远程 MCP 直控、P5 Hardening。Serve §14.6 M1–M6 仍未实测，仅阻塞 P4。
- 文档：`docs/agent-design.md` §3/§6/§13.1 已同步实现状态。

## 第四阶段：Web 控制台

### 范围

1. API 客户端层（统一错误 + `request_id` 展示 + 游标封装）
2. Dashboard（真实汇总 + 最近任务 + 待审批数 + 活跃轮次数）
3. 项目管理（新建/编辑/归档；`root_path` 只读并说明原因；验证状态展示）
4. Agent 管理（状态、心跳、当前轮次；停用/启用/轮换；`token_valid` 与 `requires_token_rotation` 显式提示）
5. 配对凭据管理（新建、查看状态、撤销；明文只显示一次并提示保存）
6. 任务管理（筛选、创建、取消并区分「等待 Worker 确认」与「未确认终止」）
7. **任务详情按执行轮次分组**
   - 轮次切换器：第 1 轮 / 第 2 轮……
   - 每轮独立的步骤、日志、命令、diff、测试结果、审批
   - 已结束轮次上**不出现任何可写按钮**
8. **验收与危险操作审批在 UI 上彻底分开**
   - `review` → 「验收通过 / 退回重做」
   - `waiting_approval` → 「批准本次操作 / 拒绝」
   - 两区域视觉与文案明确不同，不共用一个按钮
9. WebSocket（seq 连续性校验、epoch 处理、按统一参数重连）
10. 系统设置（运行级设置；`allowed_roots` 只读）

### 验收

- `npm run build` 与 `npm run type-check` 通过
- 每页无数据时空态；断 Hub 时明确报错不白屏
- 日志面板 5000 行不卡（增量渲染）
- WS 断线自动重连并收敛（可手工停 Hub 验证）
- 多轮任务能清晰区分「这一轮 vs 上一轮」
- 已结束轮次不可再操作（无按钮、无写入入口）

---

## 第五阶段：MCP

### 范围

1. `mcp.Server`（stdio 传输）实现 10 个工具
2. 工具内部复用领域方法，不绕过校验
3. 远程 MCP 预留：`service_tokens` 表 + scope 校验中间件 + `mcp_` 前缀 Token
4. `scripts/mcp-inspect.ps1`

### 验收

工具发现、项目查询、任务提交、状态查询、结果查询、Git Diff、审批、取消，全部在 OpenCode 里真实调用验证。

**ChatGPT 网页端直连留到第五阶段之后**，取决于账号是否支持自定义 MCP connector。不支持就保持人工桥接，不写浏览器插件。

---

## 第六阶段：整体联调

完整链路并留证据：

```text
控制台创建任务 → pending → claim → running → 日志实时 → diff/测试上传
→ review → approve → completed
```

异常路径同样必须验证：

| 场景 | 期望 |
|---|---|
| 执行中杀 Worker | 租约到期回收；结束该 execution；旧 token 上报被 409 `execution_ended` |
| `review` 退回 | 回 `pending`；下一轮新建 execution；第一轮数据完整保留 |
| 连续失败达上限 | 停在 failed，不再重排 |
| 取消（执行中） | 心跳下发 → 杀进程 → cancelled；超时则 Hub 强制 cancelled + 「未确认终止」提示 |
| 取消超时后 Worker 仍在上报 | 409 `execution_ended` → Worker 杀进程 + 清队列 + 审计 |
| 路径不在白名单 | 任务 failed，不启动子进程，写审计 |
| 非 Git 工作区 | failed/not_git_worktree，不启动子进程 |
| 模型不在 Worker 能力列表 | 领取时被过滤（不是 failed）；长时间无人能跑 → 后台判 model_unavailable，不消耗尝试次数 |
| 审批已决策但未送达 OpenCode | 超时 → failed/approval_not_delivered + 审计 |
| Hub 重启 | 未到期任务不受影响；WS epoch 变化后客户端全量刷新 |
| 远程 Host 访问 | 403 origin_forbidden |

---

## 遗留问题与待决策

| # | 问题 | 影响 | 什么时候定 |
|---|---|---|---|
| 1 | `interactive` 模式（serve）是否会拖慢简单任务 | 默认模式选择 | 第三阶段实测后 |
| 2 | 长任务 stdout 是否流式 | 实时日志体验 | 第三阶段实测 |
| 3 | `opencode serve` 的项目目录绑定方式 | 能否保证 cwd = 项目根 | 第三阶段实测（阻塞） |
| 4 | permission 事件里如何取 `external_request_id` | 审批幂等的前提 | 第三阶段实测（阻塞） |
| 5 | ~~`opencode.jsonc` 由 Hub 写还是 Worker 写~~ | **已定案（第三轮）**：Hub 提供模板，Worker 写入 | 已完成 |
| 6 | 是否需要任务依赖（A 完成才跑 B） | 复杂任务表达 | 第六阶段后 |
| 7 | 日志量大后是否分表/落盘 | 查询性能 | 超过 100 万行时 |
| 8 | 是否需要任务模板 | 使用效率 | 第四阶段后 |
| 9 | ChatGPT MCP connector 账号支持 | 能否去掉人工桥接 | 第五阶段 |
| 10 | 多 Worker 按项目亲和调度 | 并发与 Git 冲突 | 有需求时 |
| 11 | `task_commands.output_excerpt` 4KB 是否够 | 错误堆栈可能被截断 | 第三阶段实测 |
| 12 | 审计表增长策略（按月归档） | 库体积 | 超过 50 万行时 |
| 13 | 产物全局容量超限如何处理存量 | 可能阻塞正常任务 | 第二阶段 |
| 14 | 前端是否提供「两轮 diff 对比」 | 多轮任务的可读性 | 第四阶段评估 |

## 版本记录

| 日期 | 版本 | 内容 |
|---|---|---|
| 2026-12-08 | 0.1.0-dev | 第一阶段：目录、文档、ADR、Hub 骨架、控制台骨架 |
| 2026-12-08 | 0.1.1-doc | API 审查第一轮：配对注册、租约续期、状态机修正、命令审计、WS 序号、MCP 预留 |
| 2026-12-08 | 0.1.2-doc | API 审查第二轮：execution_id 执行轮次、claim_token 只存哈希（ADR-0011）、WS 快照一致性伪代码、复合游标、领取事务重写、审批状态机与送达证据、产物上传幂等、路径职责切分 |
