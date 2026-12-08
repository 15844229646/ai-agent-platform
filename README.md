# AI Agent Platform

本地运行的 AI Agent 调度平台（V0.1，开发中）。

目标：在 ChatGPT 网页端描述需求 → 拆成开发任务 → 本地 Hub 排期 → Windows Worker 调用 OpenCode 在授权项目里改代码 → 结果、日志、Git Diff 回到控制台人工审查。

## 当前状态

**第一阶段（项目初始化）已完成骨架，业务功能未实现。设计文档已完成两轮 API 审查修订（2026-12-08）。**

已具备：目录结构、Go Hub 骨架（配置加载 / SQLite / Goose 迁移 / 健康检查 / Host-Origin 守卫）、Vue 控制台骨架（六个页面 + 布局）、7 份设计文档 + 11 份 ADR（其中 ADR-0010 已废弃）。

尚未实现：execution 轮次、配对注册、项目管理、任务调度、Worker 真实执行、WebSocket 推送、MCP Server。见 `docs/development-roadmap.md`。

## 架构一眼图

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
   · git diff / status / 测试采集
      │
      ▼
 OpenCode  →  CommandCode / OpenKodo 模型  →  本地项目代码
```

## 快速开始

前置：Go 1.27+、Node 20.19+ 或 22.12+、Git、已安装并可用的 `opencode`。

```powershell
# 1. 准备配置
Copy-Item configs\hub.example.json configs\hub.json
# 编辑 configs\hub.json：allowed_roots 填授权的项目根目录

# 2. 启动 Hub（首次会打印一次性配对凭据，请立刻保存）
.\scripts\dev-hub.ps1
# → 迁移自动执行，监听 http://127.0.0.1:8765

# 3. 启动控制台
.\scripts\dev-web.ps1
# → http://127.0.0.1:5173
```

Worker（第三阶段可用）：

```powershell
# 首次配对：把 Hub 打印的 enr_ 凭据通过环境变量传入，避免写进配置文件
$env:WORKER_ENROLLMENT_TOKEN = "enr_..."
go run .\workers\windows
# 配对成功后 Token 落到 workers\windows\data\worker-credentials.json，之后可省略该变量
```

## 目录说明

```text
apps/web/            Vue 3 控制台（Vite + TS + Arco Design Vue）
services/hub/        Hub 可执行入口
workers/windows/     Windows Worker 可执行入口
internal/            Hub 业务包（task / execution / project / agent / approval / artifact / security / event / audit / config / database / httpapi）
database/migrations/ Goose SQL 迁移
configs/             示例配置（真实配置与密钥不入库）
docs/                设计文档与 ADR
scripts/             开发脚本与文档同步脚本
```

## 文档公开镜像

设计文档同步到公开仓库，供 ChatGPT 等外部工具读取审查：

**https://gitee.com/WangJingXuan/chatgpt-read-docs**

同步方式（在主仓库根目录执行）：

```powershell
node scripts\sync-docs-public.mjs --dry-run   # 只检查（含敏感信息扫描），不推送
node scripts\sync-docs-public.mjs             # 同步并推送
```

脚本行为：

1. **敏感信息扫描**：检出本机用户名路径、邮箱、真实密钥样式、内网 IP、私钥块即**中止推送**（可用 `--force` 跳过，但请先确认）。
2. 全量覆盖镜像仓库的 `docs/`。
3. 有变更才 commit + push。

只同步 `docs/` 目录，**源码、配置、测试数据一律不公开**。镜像仓库的 README/LICENSE/.gitignore 独立维护，不会被覆盖。

## 文档入口

- 项目范围：`docs/project-overview.md`
- 架构：`docs/architecture.md`
- 数据库：`docs/database-design.md`
- 接口：`docs/api-design.md`
- Worker 与 OpenCode 适配：`docs/agent-design.md`
- 安全：`docs/security-design.md`
- 路线图与验收：`docs/development-roadmap.md`
- 技术决策记录：`docs/adr/`
- **审查报告**：`docs/review-round-3.md`（第三轮，含连接池、execution 唯一约束、产物状态机、审批竞态）
- **ChatGPT 审查入口**：`CHATGPT_REVIEW_INDEX.md`（含全部文档的 Gitee 直链与推荐阅读顺序）
- 开发规则：`AGENTS.md`

## 重要提示

- 本项目**只在本机运行**，Hub 默认只绑定 `127.0.0.1`。不要改成 `0.0.0.0` 暴露到局域网，除非同时完成 Token 鉴权与 TLS 方案（见 `docs/security-design.md`）。
- 只绑回环**不等于**安全：必须有 **Host 校验**（防 DNS rebinding）与 **Origin 校验**（防跨站写请求）。WebSocket 同样要校验 Origin，否则任意网页都能连上来读任务日志与 diff。
- Worker 只允许操作 `configs/hub.json` 中 `allowed_roots` 白名单内的项目目录，实际生效范围是 Worker 本地配置与 Hub 策略的**交集**。
- `allowed_roots` 不能通过 API 修改。它是安全边界，只能改配置文件 + 重启。
- 配对凭据（`enr_`）和 Agent Token（`agent_`）都只明文显示一次。丢了配对凭据就重新生成一条；丢了 Agent Token 要先在控制台停用旧 Agent 再重新配对。
- 不要用假数据验证功能：控制台只展示 Hub 真实返回的数据，没有数据显示空态。
