# ChatGPT 架构审查入口

> **给 ChatGPT 的说明**：本文件是审查入口。先读完本页，再按「推荐审查顺序」阅读。
> 仓库地址：https://gitee.com/WangJingXuan/chatgpt-read-docs
> 所有链接均为 `raw` 直链，返回纯 Markdown，可直接抓取。

---

## 一、项目名称与目标

**项目名称**：AI Agent Platform（AI Agent 调度平台）

**一句话目标**：在 ChatGPT 里描述需求 → 本地 Hub 排期 → Windows Worker 调用 OpenCode 在授权仓库中改代码 → 结果与 diff 回到控制台人工审查。

**要解决的三个现实断裂点**（原文引自 `docs/project-overview.md`）：

1. **任务没有载体**——ChatGPT 给出的任务是一段文字，执行没执行、结果是什么，全靠人记。
2. **执行过程不可见**——本地 Agent 改了什么文件、跑了什么命令、测试过没过，没有结构化留痕。
3. **反馈回路是手工的**——改完要把 diff、报错、测试结果手动贴回 ChatGPT。

**明确不做的事**（这些是刻意的范围限制，不是遗漏）：

| 不做 | 原因 |
|---|---|
| 自己实现模型调用 / Agent Runtime | OpenCode 已经做了 |
| 多机分布式调度 | 单机单 Worker 足够 |
| 容器隔离 / 沙箱执行 | V0.1 靠路径白名单 + 人工审批 |
| 用户体系 / 多租户 | 本机单用户 |
| 自动部署 / 自动改生产库 | 明确列为禁止操作 |
| 自动合并代码 / 推送远端 | 高风险，必须人工 |

---

## 二、当前整体架构

```text
ChatGPT 网页端
      │  (第一阶段:人工复制任务说明;后续: MCP)
      ▼
 Go Hub  127.0.0.1:8765  ──────────────────────────────┐
   · Chi HTTP API          · SQLite (WAL)               │
   · 任务状态机 + 执行轮次   · 事件总线(seq/epoch) → WS    │  Vue 控制台
   · 配对凭据 / Agent Token · 审计事件（append-only）      │  127.0.0.1:5173
   · 全部凭据只存 SHA-256   · MCP Server (第五阶段)        │
      │ 长轮询领取 / 心跳续租 / 上报日志·命令·产物(带 execution_id)
      ▼                                                  │
 Windows Worker (独立进程)  ──────────────────────────────┘
   · 配对注册（一次性凭据，之后用本地 Token）
   · 路径与 Git 工作区验证（Worker 为权威）
   · opencode run（默认）或 opencode serve（需执行中审批时）
   · 进程树终止 / 取消响应 / 失租止血
      │
      ▼
 OpenCode  →  CommandCode / OpenKodo 模型  →  本地项目代码
```

**最核心的一条架构边界**：

> **Hub 不执行任何命令。** 所有对项目目录的读写只发生在 Worker。
> 唯一例外：Hub 执行 `opencode --version` 做能力探测（固定参数、只读、缓存 60 秒）。

**引入 execution 的原因**（ADR-0011）：

一个任务会被执行多次（验收不通过重做、Worker 崩溃重领）。如果把日志/步骤的唯一约束建在 `task_id` 上，第二轮会与第一轮冲突，历史被静默丢弃。因此每次领取生成一个 `task_executions` 行，所有过程数据挂在 `execution_id` 上。

---

## 三、技术栈与模块划分

### 3.1 技术栈（已定，改动需写 ADR）

| 用途 | 选型 | 版本基线 | 状态 |
|---|---|---|---|
| 后端语言 | Go | 1.27.4 | 已用 |
| HTTP 路由 | `github.com/go-chi/chi/v5` | v5.5.0 | 已用 |
| 数据库 | SQLite（`modernc.org/sqlite`，纯 Go 免 CGO） | v1.64.0 | 已用 |
| 迁移 | `github.com/pressly/goose/v3` | v3.30.2 | 已用 |
| ID 生成 | `github.com/google/uuid` | v1.6.0 | 已用（间接依赖） |
| MCP Server | `github.com/modelcontextprotocol/go-sdk` | v1.9.1 | **未引入** |
| WebSocket | `github.com/coder/websocket` | v1.8.16 | **未引入** |
| 前端 | Vue 3 + TypeScript + Vite | 3.5.47 / 5.9.3 / 8.4.1 | 已用 |
| UI | `@arco-design/web-vue` | 2.59.0 | 已用 |
| 状态管理 | Pinia | 4.1.0 | 已用 |
| 路由 | Vue Router | 5.6.1 | 已用 |
| Agent Runtime | OpenCode CLI | v2.2.5（本机实测版本） | 已用 |
| 模型 Provider | CommandCode / OpenKodo | — | 通过 OpenCode |

### 3.2 模块划分与实现状态

| 模块 | 目录 | 设计 | 代码 | 验证 |
|---|---|---|---|---|
| Hub 入口 | `services/hub/cmd/hub` | ✅ | ✅ 装配完整 | ✅ 可启动 |
| HTTP 层 | `internal/httpapi` | ✅ | ⚠️ 仅健康检查 + system/info | ✅ 实测 |
| 配置 | `internal/config` | ✅ | ✅ | ✅ 4 项单测 |
| 数据库/迁移 | `internal/database` | ✅ | ⚠️ 旧结构 | ✅ 7 项单测 |
| 事件总线 | `internal/event` | ✅ | ✅ 无 seq/epoch | ✅ 4 项单测 |
| 安全 | `internal/security` | ✅ | ✅ 路径/Token/脱敏/Host | ✅ 12 + 8 项单测 |
| 任务状态机 | `internal/task` | ✅ | ✅ 仅状态机 | ✅ 6 项单测 |
| 执行轮次 | `internal/execution` | ✅ | ❌ 包不存在 | ❌ |
| 审批 | `internal/approval` | ✅ | ❌ 空目录 | ❌ |
| 产物 | `internal/artifact` | ✅ | ❌ 空目录 | ❌ |
| 项目管理 | `internal/project` | ✅ | ❌ 空目录 | ❌ |
| Agent 管理 | `internal/agent` | ✅ | ❌ 空目录 | ❌ |
| 审计 | `internal/audit` | ✅ | ❌ 包不存在 | ❌ |
| Worker | `workers/windows` | ✅ | ⚠️ 仅启动自检 | ⚠️ 自检可跑 |
| 控制台 | `apps/web` | ✅ | ✅ 六页面骨架 | ✅ 构建通过 |

**图例**：✅ 完成 / ⚠️ 部分 / ❌ 未开始

---

## 四、完整文档清单

### 4.1 正式设计文档（7 份 + ADR）

| # | 文档 | 行数 | 字符 | raw 链接 |
|---|---|---|---|---|
| 1 | `docs/project-overview.md` | 124 | 3,369 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/project-overview.md) |
| 2 | `docs/architecture.md` | 771 | 26,796 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/architecture.md) |
| 3 | `docs/api-design.md` | 1,072 | 29,583 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/api-design.md) |
| 4 | `docs/database-design.md` | 625 | 24,013 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/database-design.md) |
| 5 | `docs/agent-design.md` | 580 | 17,557 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/agent-design.md) |
| 6 | `docs/security-design.md` | 478 | 12,820 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/security-design.md) |
| 7 | `docs/development-roadmap.md` | 307 | 9,497 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/development-roadmap.md) |

### 4.2 架构决策记录（11 份 ADR + 索引）

| # | 文档 | 状态 | raw 链接 |
|---|---|---|---|
| 0 | `docs/adr/README.md` | 索引 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/README.md) |
| 1 | `0001-local-first-single-machine.md` | 已接受 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/0001-local-first-single-machine.md) |
| 2 | `0002-hub-worker-process-split.md` | 已接受 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/0002-hub-worker-process-split.md) |
| 3 | `0003-go-chi-sqlite.md` | 已接受 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/0003-go-chi-sqlite.md) |
| 4 | `0004-opencode-as-execution-engine.md` | 已接受 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/0004-opencode-as-execution-engine.md) |
| 5 | `0005-task-lease-and-atomic-claim.md` | 已接受（细节由 0011 更新） | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/0005-task-lease-and-atomic-claim.md) |
| 6 | `0006-vue3-arco-admin-ui.md` | 已接受 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/0006-vue3-arco-admin-ui.md) |
| 7 | `0007-polling-over-message-queue.md` | 已接受 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/0007-polling-over-message-queue.md) |
| 8 | `0008-manual-bridge-before-mcp.md` | 已接受 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/0008-manual-bridge-before-mcp.md) |
| 9 | `0009-enrollment-and-dual-execution-mode.md` | 已接受 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/0009-enrollment-and-dual-execution-mode.md) |
| 10 | `0010-claim-token-plaintext.md` | **已废弃**（由 0011 取代） | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/0010-claim-token-plaintext.md) |
| 11 | `0011-execution-scoped-lease.md` | 已接受 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/adr/0011-execution-scoped-lease.md) |

### 4.3 审查材料汇编（`docs/chatgpt-review/`）

> 这些文件**逐字收录**原始设计内容，不是摘要。每个文件开头标注来源路径与原文行范围。

| # | 文件 | 行数 | 字符 | raw 链接 | 对应原始文档 |
|---|---|---|---|---|---|
| 0 | `README.md` | 44 | 1,496 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/README.md) | 目录说明 |
| 1 | `01-project-overview.md` | 295 | 7,876 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/01-project-overview.md) | project-overview + README |
| 2 | `02-architecture.md` | 867 | 29,710 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/02-architecture.md) | architecture |
| 3 | `03-database.md` | 720 | 26,608 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/03-database.md) | database-design |
| 4 | `04-hub-api.md` | 1,165 | 32,160 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/04-hub-api.md) | api-design |
| 5 | `05-windows-worker.md` | 432 | 12,466 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/05-windows-worker.md) | agent-design（Worker 部分） |
| 6 | `06-opencode-agent.md` | 310 | 9,651 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/06-opencode-agent.md) | agent-design（OpenCode 部分） |
| 7 | `07-mcp-integration.md` | 148 | 3,794 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/07-mcp-integration.md) | api-design §8 + security §7.4 + ADR-0008 |
| 8 | `08-security.md` | 592 | 16,314 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/08-security.md) | security-design |
| 9 | `09-deployment.md` | 219 | 5,552 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/09-deployment.md) | README + architecture §9 + security §8/§10 |
| 10 | `10-roadmap-and-testing.md` | 406 | 12,274 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/10-roadmap-and-testing.md) | development-roadmap |
| 11 | `11-adr.md` | 820 | 21,644 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/11-adr.md) | adr/0001~0011 |
| 12 | `12-development-rules.md` | 218 | 6,430 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/12-development-rules.md) | AGENTS.md |
| 13 | `13-conflicts-and-open-questions.md` | 67 | 2,136 | [打开](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/13-conflicts-and-open-questions.md) | 汇编（无新内容） |

### 4.4 根目录文件

| 文件 | 说明 | 是否在公开仓库 |
|---|---|---|
| `README.md` | 项目说明、快速开始、文档镜像说明 | ✅ 已公开 |
| `AGENTS.md` | 开发纪律（编码约定、禁止事项） | ⚠️ **未公开**（在 12 号材料中有全文） |
| `CHATGPT_REVIEW_INDEX.md` | 本文件 | ✅ 已公开 |

---

## 五、每份文档的核心内容

| 文档 | 核心内容 | 审查价值 |
|---|---|---|
| `project-overview.md` | 目标、7 项非目标、10 个核心概念、7 条关键约束、验收判据 | 判断「范围是否合理」 |
| `architecture.md` | 进程边界、Hub 分层、**8 状态转换表**、**5 条不变式**、**领取事务伪代码**、**WS 快照伪代码**、故障矩阵 | **最需要审查**：并发正确性 |
| `api-design.md` | 鉴权分类、错误码总表、复合游标、15 个 Worker 端点、审批状态机、产物上传幂等 | 接口契约完整性 |
| `database-design.md` | 14 张表、索引、级联规则、迁移清单、**增量查询最终一致性** | 数据模型正确性 |
| `agent-design.md` | Worker 职责、**5 项实测结论**、**7 项待验证**、双执行模式、路径校验、进程树终止 | 可靠性与可行性 |
| `security-design.md` | 10 类威胁（含 T9 陈旧执行、T10 审批假批准）、路径攻击矩阵、审批送达证据链、**4 项待决策** | 安全边界是否够了 |
| `development-roadmap.md` | 六阶段、验收命令、**14 项遗留问题** | 进度与风险 |
| `adr/0001~0011` | 11 项决策的原因、被否决方案、后果 | 「为什么不用 X」 |

---

## 六、文档之间的依赖关系

```text
project-overview.md  ← 定义目标与非目标，其余文档不得违背
        │
        ├──> architecture.md  ← 进程边界、状态机、并发（核心）
        │         │
        │         ├──> database-design.md   （表结构服务于状态机与并发）
        │         │
        │         ├──> api-design.md        （接口暴露状态机的转换）
        │         │         │
        │         │         ├──> MCP 部分（api §8）
        │         │         └──> 产物上传（api §4.12）
        │         │
        │         └──> security-design.md   （约束架构的实现方式）
        │                   │
        │                   └──> 远程 MCP 认证（security §7.4）
        │
        ├──> agent-design.md  ← Worker 与 OpenCode 的适配
        │         │
        │         └──> 引用 architecture 的 execution/租约概念
        │
        └──> development-roadmap.md  ← 阶段划分（引用上述所有）

adr/  ← 横向支撑：解释每个文档中「为什么」这样设计
```

**关键依赖**：

- `architecture.md` 是**中心节点**。状态机变更会连带影响 `database-design.md`、`api-design.md`、`agent-design.md` 三份。
- `security-design.md` 与 `architecture.md` 在「路径校验职责」上有明确分工（见 08 号材料 §3.2）。
- `development-roadmap.md` 的阶段划分依赖前面所有文档的完成度。

**已知的交叉引用失效风险**：

文档间用「见 X 文档第 N 节」互相引用。若某文档章节号变化，引用会失效。本次汇编已核对主要引用（`architecture` §4、`api-design` §9、`agent-design` §13）。

---

## 七、已完成的设计

| 设计项 | 文档位置 | 完成度 |
|---|---|---|
| 进程边界与职责划分 | architecture §1、§2 | 完整 |
| 任务状态机（8 状态 + 完整转换表） | architecture §4.3 | 完整 |
| 执行轮次模型（execution_id） | architecture §4、database §2.6 | 完整 |
| 领取事务（含伪代码与竞态分析） | architecture §5.1 | 完整 |
| 租约续期与清理 | architecture §5.2、§5.5 | 完整 |
| WebSocket 一致性（含并发证明） | architecture §6 | 完整 |
| 数据库表结构（14 张） | database-design §2 | 完整 |
| 增量查询一致性语义 | database-design §7 | 完整 |
| 鉴权模型（三套凭据分离） | api-design §1、security §4 | 完整 |
| 配对注册闭环 | api-design §4.1、security §4.2 | 完整 |
| 危险操作审批（含送达证据） | api-design §4.8~4.10、security §5.4 | 完整 |
| 产物上传幂等 | api-design §4.12 | 完整 |
| 路径校验（含攻击面矩阵） | security §3、agent-design §7 | 完整 |
| OpenCode 双执行模式 | agent-design §9.2 | 完整 |
| 取消与进程树终止 | agent-design §10 | 完整 |
| 11 项架构决策 | adr/ | 完整 |

---

## 八、尚未完成 / 待验证

### 8.1 待验证（阻塞实现，来自 `agent-design.md` §14.6）

| # | 事项 | 影响 |
|---|---|---|
| 1 | 进程树终止是否留孤儿（Job Object vs `taskkill /T /F`） | 资源泄漏、双写仓库 |
| 2 | `opencode serve` 全链路（serve → session → prompt → 捕获 permission → reply `once`） | `interactive` 模式可行性 |
| 3 | 长任务 stdout 是否流式 | 实时日志体验 |
| 4 | 是否需要 `--standalone` | 并发污染 |
| 5 | `opencode serve` 的项目目录绑定方式 | 能否保证 cwd = 项目根 |
| 6 | permission 事件里如何取 `external_request_id` | 审批幂等的前提 |
| 7 | `opencode.jsonc` 写入时机（与冲突 B 相关） | 职责边界 |

### 8.2 待决策（来自 `security-design.md` §12）

| # | 问题 | 建议 |
|---|---|---|
| 1 | `opencode.jsonc` 由 Hub 写还是 Worker 写 | 推荐 Worker 写（Hub 返回模板） |
| 2 | 「目录真实存在」检查在 Hub 侧保留到什么程度 | 保留但标注「尽力而为」 |
| 3 | 产物全局容量超限时如何处理存量 | 告警 + 拒绝新上传，不自动删 |
| 4 | `interactive` 模式是否进 V0.1 | 依赖 8.1 第 2 项结果 |

### 8.3 未实现的功能（按阶段）

| 阶段 | 功能 | 状态 |
|---|---|---|
| 二 | 配对注册、项目管理、任务领取、租约清理、日志/步骤/命令/产物、审批、WS、审计 | 全部未开始 |
| 三 | Worker 配对 / 心跳 / 领取 / 执行 / 取消 / 收集 | 仅启动自检 |
| 四 | 控制台真实数据接入 | 六页面骨架（全部 501 降级） |
| 五 | MCP Server | 未开始，依赖未引入 |
| 六 | 整体联调 | 未开始 |

---

## 九、已知的设计冲突

> **重要**：以下冲突**刻意保留**，未擅自统一。审查时请分别判断，不要假设某一方是「对的」。

### 冲突 A：`opencode.jsonc` 由谁写入项目目录

| 文档 | 说法 |
|---|---|
| `agent-design.md` §9.4 | 「由 Hub 初始化项目时写入 `opencode.jsonc`，Worker 只读」 |
| `security-design.md` §2.1 | 明确列为**待决策的越界矛盾**，因为「Hub 承诺不碰项目目录」 |

**性质**：两份文档同时存在且相互矛盾。这是**真实的未解决冲突**。

### 冲突 B：设计与代码迁移不一致（4 处）

| # | 文档说 | 代码实际 | 位置 |
|---|---|---|---|
| 1 | 表结构含 `task_executions`，删除 `tasks.claim_token` | 迁移仍是旧结构 | `database/migrations/00001_init.sql` |
| 2 | 验收用 `/review/approve`、`/review/reject` | 前端仍调 `/approve`、`/reject` | `apps/web/src/api/endpoints.ts` |
| 3 | MCP 用 `modelcontextprotocol/go-sdk` v1.9.1 | `go.mod` 无此依赖 | `go.mod` |
| 4 | Worker 有配对/心跳/领取/执行 | 仅有启动自检 | `workers/windows/main.go` |

**性质**：这是**预期的实现滞后**，不是 bug。本轮只改设计，代码与迁移等审查通过后再动。

### 冲突 C：被主动接受的风险（不是缺陷）

| 风险 | 位置 | 接受理由 |
|---|---|---|
| junction / symlink TOCTOU 窗口 | security §3.5 | 能利用该窗口的攻击者已拥有同权限，防护无意义 |
| 分页非一致性快照 | database-design §7.3 | 靠 WS 事件与重连快照补齐 |
| 事件不持久化 | architecture §6.5 | 事件是收敛手段，事实在数据库 |
| 无容器隔离 | security §11 | 与「操作真实仓库」目标冲突 |

### 冲突 D：仅标记、内容重复的部分

| 重复内容 | 位置 |
|---|---|
| 架构图 | `README.md` 与 `architecture.md` §1 |
| 阶段完成度 | `README.md`「当前状态」与 `development-roadmap.md` |
| 状态机 | `architecture.md` §4 与 `api-design.md` §3（api 侧重接口视角） |
| 错误码 | `api-design.md` §1.5 与 `security-design.md`（security 侧重安全场景） |

这些重复是**有意为之**，让每份文档能独立阅读。汇编材料中两处都保留。

---

## 十、推荐审查顺序

### 第一轮：理解目标与边界（约 15 分钟）

| 顺序 | 阅读 | 关注点 |
|---|---|---|
| 1 | 本文件 §1、§2 | 目标是否合理？非目标是否守住了？ |
| 2 | [`13-conflicts-and-open-questions.md`](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/13-conflicts-and-open-questions.md) | 先知道哪些是刻意的不一致 |
| 3 | [`01-project-overview.md`](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/01-project-overview.md) | 核心概念、关键约束 |

### 第二轮：核心设计审查（重点，约 40 分钟）

| 顺序 | 阅读 | 关注点 |
|---|---|---|
| 4 | [`02-architecture.md`](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/02-architecture.md) §4 | **8 状态转换表 + 5 条不变式**。有没有遗漏的转换？不变式是否自洽？ |
| 5 | 同上 §5.1 | **领取事务伪代码**。是否存在竞态？`model_unavailable` 的处理是否解决了「回滚后改同一行」的矛盾？ |
| 6 | 同上 §6.2 | **WS 快照伪代码**。`seq` 在 Commit 后分配这个前提是否足够？ |
| 7 | [`03-database.md`](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/03-database.md) §2.6、§7 | `task_executions` 建模是否合理？复合游标的最终一致性是否可接受？ |

### 第三轮：安全与可靠性（约 30 分钟）

| 顺序 | 阅读 | 关注点 |
|---|---|---|
| 8 | [`08-security.md`](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/08-security.md) §1、§3 | 10 类威胁是否覆盖到位？路径攻击矩阵有没有漏的攻击面？ |
| 9 | 同上 §5.4 | **审批送达证据链**。`reply_confirmed_at` 为空时判 failed 是否合理？ |
| 10 | 同上 §12 | **4 项待决策**，这是审查的优先目标 |
| 11 | [`06-opencode-agent.md`](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/06-opencode-agent.md) §14 | **5 项已实测结论 + 7 项待验证**。待验证项是否真的阻塞？ |

### 第四轮：接口与实现可行性（约 25 分钟）

| 顺序 | 阅读 | 关注点 |
|---|---|---|
| 12 | [`04-hub-api.md`](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/04-hub-api.md) §1、§4 | 错误码是否够用？`execution_id` 校验链是否完整？ |
| 13 | 同上 §4.12 | 产物上传幂等与写盘规则 |
| 14 | [`05-windows-worker.md`](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/05-windows-worker.md) §11 | **迟到上报止血逻辑**——取消超时后 Worker 仍可能执行，这个处理是否够？ |

### 第五轮：决策与计划（约 15 分钟）

| 顺序 | 阅读 | 关注点 |
|---|---|---|
| 15 | [`11-adr.md`](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/11-adr.md) | 想看「为什么不用 X」先查这里。**ADR-0010 已废弃**，注意状态 |
| 16 | [`10-roadmap-and-testing.md`](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/10-roadmap-and-testing.md) | 进度是否与文档一致？14 项遗留问题 |
| 17 | [`09-deployment.md`](https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/docs/chatgpt-review/09-deployment.md) | 确认「无部署」是取舍不是遗漏 |

### 建议重点提问的方向

1. **领取事务**：先按模型能力过滤 vs 先领再回滚，当前方案是否真的消除了竞态？
2. **WS 快照**：`Publish` 必须在 Commit 之后——这个约束是否够强？如果实现者疏忽了会怎样？
3. **审批送达**：`reply_confirmed_at` 超时判 failed，会不会误杀正常但慢的审批？
4. **execution 模型**：`attempt_count` 与 `task_executions` 一一对应，如果清理逻辑出错会怎样？
5. **TOCTOU**：主动接受这个风险的理由（「攻击者已同权限」）是否成立？
6. **路径职责**：Hub 只做格式校验、Worker 做真实性校验——如果 Worker 的校验被绕过，Hub 有没有兜底？

---

## 附：材料与原始文档的对应关系

| 审查材料 | 收录的原始文档 | 是否逐字完整 |
|---|---|---|
| `01-project-overview.md` | `docs/project-overview.md` + `README.md` | ✅ 完整 |
| `02-architecture.md` | `docs/architecture.md` | ✅ 完整（644 非空行全收录） |
| `03-database.md` | `docs/database-design.md` | ✅ 完整（515 非空行全收录） |
| `04-hub-api.md` | `docs/api-design.md` | ✅ 完整（855 非空行全收录） |
| `05` + `06` | `docs/agent-design.md` | ✅ 完整（445 非空行全收录） |
| `07-mcp-integration.md` | `api-design` §8 + `security` §7.4 + ADR-0008 | ✅ 完整 |
| `08-security.md` | `docs/security-design.md` | ✅ 完整（356 非空行全收录） |
| `09-deployment.md` | README + `architecture` §9 + `security` §8/§10 + 配置模板 | ✅ 完整 |
| `10-roadmap-and-testing.md` | `docs/development-roadmap.md` | ✅ 完整（244 非空行全收录） |
| `11-adr.md` | `docs/adr/0001~0011` | ✅ 完整（12 份全部收录） |
| `12-development-rules.md` | `AGENTS.md` | ✅ 完整 |

汇编材料已通过「逐行比对」验证：原文每个非空行都能在汇编中找到。
