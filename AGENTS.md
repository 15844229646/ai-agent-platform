# AI Agent Platform — 项目开发规则

> 本文件是**本项目**的开发规则权威文件。与工作区 `../AGENTS.md` 冲突时，工作区的通用偏好（语言、代码风格、禁止假数据）仍然有效，本文件的流程规则优先。
> 修改本文件必须与 `docs/` 同步；`docs/` 是设计权威，本文件是执行纪律。

## 1. 项目性质

本地运行的 AI Agent 调度平台。ChatGPT 网页端做架构与任务拆解，Go Hub 做调度，Windows Worker 调 OpenCode 干活，Vue 控制台做人工监督。

**不是**：模型调用框架、Agent Runtime、SaaS、微服务集群。不要在项目里重复实现 OpenCode 已有的能力。

## 2. 权威文档链

| 问题 | 看哪份 |
|---|---|
| 产品目标、范围、非目标 | `docs/project-overview.md` |
| 系统分层、进程边界、数据流 | `docs/architecture.md` |
| 表结构、索引、状态字段 | `docs/database-design.md` |
| HTTP / WebSocket / MCP 接口 | `docs/api-design.md` |
| Worker 与 OpenCode 的适配细节 | `docs/agent-design.md` |
| 权限模型、白名单、审批 | `docs/security-design.md` |
| 阶段划分与验收标准 | `docs/development-roadmap.md` |
| 技术决策的原因 | `docs/adr/` |

**冲突处理**：文档之间出现矛盾时，先记录到 `docs/adr/` 的待定项，不要直接改代码绕过。已确认的架构不许擅自推翻。

## 3. 目录职责

```text
apps/web/           Vue 3 控制台（只消费 Hub API，不直连数据库）
services/hub/       Hub 可执行入口（cmd/hub/main.go 只做装配）
internal/           Hub 的业务包，按领域切分，禁止互相循环引用
  task/             任务状态机、验收、取消、重试
  execution/        执行轮次：创建、租约续期、结束、租约清理、claim_token 校验
  project/          项目管理、路径格式校验、Git 缓存
  agent/            Agent 配对、Token、心跳、在线判定
  approval/         危险操作审批流（含送达确认）
  artifact/         产物（diff、日志文件、测试结果）与大文件落盘
  security/         路径白名单、Token 哈希、Host/Origin 校验、脱敏
  event/            进程内事件总线（带 seq/epoch）→ WebSocket 广播
  audit/            不可变审计事件写入
  config/           配置加载
  database/         连接池、Migration 执行
  httpapi/          Chi 路由与 handler（薄层，不放业务逻辑）
workers/windows/    Worker 可执行入口
database/migrations/  Goose SQL 迁移（只增不改）
configs/            示例配置（真实配置不入库）
scripts/            开发脚本（PowerShell）
```

约束：

- `internal/*` 之间只允许「下层被上层依赖」，`httpapi` 可以依赖任意领域包，领域包不许依赖 `httpapi`。
- `services/`、`workers/` 只做 `main` 装配，不允许写业务逻辑。
- 数据库访问只能在 `internal/*` 的 repository 里，`httpapi` 不许出现 SQL。

## 4. 技术栈（已定，不要替换）

| 用途 | 选型 | 版本基线 |
|---|---|---|
| 语言（后端） | Go | 1.27.4 |
| HTTP 路由 | `github.com/go-chi/chi/v5` | v5.5.0 |
| MCP Server | `github.com/modelcontextprotocol/go-sdk` | v1.9.1 |
| 数据库 | SQLite（`modernc.org/sqlite`，纯 Go 免 CGO） | v1.64.0 |
| 迁移 | `github.com/pressly/goose/v3` | v3.30.2 |
| WebSocket | `github.com/coder/websocket` | v1.8.16 |
| 前端 | Vue 3 + TypeScript + Vite | 3.5.x / 5.9.x / 8.x |
| UI | `@arco-design/web-vue` | 2.59.0 |
| 状态 | Pinia | 4.1.0 |
| 路由 | Vue Router | 5.6.1 |

换版本可以，换技术不行。要换必须写 ADR 并说明理由。

## 5. 编码约定

- Go 变量名写全：`taskInfo`、`projectRecord`、`err`。不用单字母。
- 错误必须带上下文：`fmt.Errorf("claim task %s: %w", taskID, err)`。
- 返回给前端的错误统一结构（含 `request_id`），不把 SQL 错误原文抛出去。
- **时间统一 UTC + RFC3339 固定三位毫秒**：`2006-01-02T15:04:05.000Z07:00`。不要用 `RFC3339Nano`（会裁掉末尾 0，破坏字符串比较）。
- **ID 统一 UUIDv7**（`github.com/google/uuid` 的 `NewV7`），不接受客户端生成的 ID。
- 前端：`<script setup lang="ts">`，类型定义放 `apps/web/src/types/`，不写 `any`。
- 标签属性写一行，不逐属性换行。

## 5.1 数据库写操作的约定

- 涉及「校验 + 更新」的操作必须用**单条 SQL**（`WHERE` 里带全部校验条件），不要先读再写。
- 任务状态变更必须同时校验 `execution_id`、`claim_token` 哈希、`lease_expires_at`、当前状态，任一不满足就拒绝。
- **所有执行过程数据（日志/步骤/命令/产物/审批）必须带 `execution_id`**：唯一约束建在 `(execution_id, seq)` 上，不是 `task_id`。
- 事件发布一律在事务 `Commit` 之后：先 publish 再 commit 会产生「序号已分配但数据不可见」的窗口，破坏 WebSocket 快照一致性。

## 6. 禁止事项（最重要）

1. **禁止假数据**：不要 mock 接口、不要写死统计数字、不要 `setTimeout` 假装请求成功。没数据就显示空态，接口没做好就显示「功能未接入」。
2. **禁止虚构测试结果**：没跑过的测试不许写「已通过」。命令跑不了就说明原因。
3. **禁止虚构 OpenCode 参数与行为**：改调用方式前先 `opencode --help` 或实际跑一次。已知事实（含实测日期与版本）见 `docs/agent-design.md` 第 14 节。**不要把推断写成事实**——例如「`ask` 会等人工批准」已被实测推翻（非交互模式下 `ask` 立即被拒）。
4. **禁止直接改数据库表**：所有结构变更走 `database/migrations/` 新增文件，不改已有迁移（例外：从未在任何环境运行过的迁移，可在文档中记录后修正）。
5. **禁止删除已有功能来换取编译通过**。
6. **禁止扩大范围**：一次只做一个阶段的任务清单内容。发现别的问题先记录（`docs/development-roadmap.md` 的待办），不要顺手改。
7. **禁止把 API Key 写进日志、任务结果、Git 提交**。模型密钥只在 OpenCode 自己的凭据存储里。
8. **禁止把 `allowed_roots` 做成可通过 API 修改**：它是安全边界，只能改配置文件 + 重启。
9. **禁止存任何凭据明文**：Agent Token、Enrollment Token、Claim Token、MCP Token 一律只存 SHA-256（ADR-0011 已废弃 ADR-0010 的破例）。
10. **禁止用 `.git` 是目录还是文件判断 Git 仓库**：worktree 的 `.git` 是文件，必须用 `git rev-parse --is-inside-work-tree`。
11. **禁止用字符串前缀比较判断路径包含**：必须用 `filepath.Rel`，`Rel` 报错即拒绝。
12. **禁止让 `test_command` 被任务描述影响**：它只能由人工通过项目 API 设置，Worker 只执行原值。

## 6.1 状态机与审批的语义不能混

| 状态 | 含义 | 拒绝后果 |
|---|---|---|
| `review` | 代码做完了，等人工验收质量（**execution 已结束**） | 回到 `pending` 重新排队，下一轮新建 execution |
| `waiting_approval` | 执行期间想做危险操作，等授权（**execution 仍 active**） | 该操作被拒，任务 `failed` |

不要把 `review` 退回写成回到 `running`（会跳过领取环节，导致 execution 归属混乱），也不要为了批准一条命令就把任务标记成 `completed`。

`review` 与 `waiting_approval` 对应两套 API：

- 验收：`POST /tasks/{id}/review/approve`、`POST /tasks/{id}/review/reject`
- 危险操作：`POST /tasks/{id}/approvals/{approvalId}/decide`

不要共用一个端点，也不要在同一个 UI 区域里放这两个操作。

## 7. 每阶段完成的标准动作

1. 跑通本阶段验收命令（`docs/development-roadmap.md` 里逐项列出）。
2. 更新 `docs/` 中受影响的文档。
3. 在 `docs/development-roadmap.md` 勾掉完成项，记录遗留问题。
4. 执行报告写清楚：改了什么文件、跑了什么命令、真实输出是什么、没解决什么。

## 8. 常用命令

```powershell
# Hub 构建与运行
cd services/hub
go build ./...
go run ./cmd/hub

# 全仓构建/测试
go build ./...
go vet ./...
go test ./...

# 前端
cd apps/web
npm install
npm run dev
npm run build
npm run type-check
```

## 9. 数据库迁移规则

- 文件名：`00001_init.sql`、`00002_add_task_retry.sql`，序号递增不复用。
- 必须写 `-- +goose Up` 与 `-- +goose Down` 两段，Down 要真的能回滚。
- 迁移在 Hub 启动时自动执行（`internal/database/migrate.go`），但仍要求 SQL 可在命令行单独重放验证。
- 索引与外键在建表语句里一起声明，不散落在后续迁移里。

## 10. 文档公开同步规则

`docs/` 会同步到**公开仓库**（https://gitee.com/WangJingXuan/chatgpt-read-docs），因此：

1. **文档里不许出现真实的个人或环境信息**：Windows 用户名路径写 `C:\Users\<用户名>`，不要写真实用户名。
2. 不许出现真实邮箱、内网 IP、任何形式的真实密钥或 Token。
3. 文档中的凭据示例一律用明显的占位形式（`agent_***`、`sk-***`），且长度不要接近真实 Token。
4. 改完文档后执行同步：

```powershell
node scripts\sync-docs-public.mjs
```

5. 同步脚本内置敏感信息扫描，命中会**中止推送**。不要习惯性加 `--force` —— 公开仓库的提交会永久留在 Git 历史里，推错了改回来也没用。
6. 同步脚本会全量覆盖镜像仓库的 `docs/`，**不要直接在镜像仓库改文档**（下次同步会冲掉）。
