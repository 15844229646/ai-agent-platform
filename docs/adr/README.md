# 架构决策记录（ADR）

记录「为什么这样做」，避免以后有人（包括未来的 AI）用「看起来更现代」的方案推翻已确认的取舍。

格式：背景 → 决策 → 后果。状态：`已接受` / `已废弃` / `待定`。

| 编号 | 标题 | 状态 |
|---|---|---|
| [0001](0001-local-first-single-machine.md) | 本地单机优先，不做分布式 | 已接受 |
| [0002](0002-hub-worker-process-split.md) | Hub 与 Worker 进程分离 | 已接受 |
| [0003](0003-go-chi-sqlite.md) | 后端用 Go + Chi + SQLite | 已接受 |
| [0004](0004-opencode-as-execution-engine.md) | OpenCode 作为唯一执行引擎 | 已接受 |
| [0005](0005-task-lease-and-atomic-claim.md) | 租约 + 原子领取保证幂等 | 已接受（实现细节由 0011 更新） |
| [0006](0006-vue3-arco-admin-ui.md) | 前端 Vue 3 + Arco Design Vue | 已接受 |
| [0007](0007-polling-over-message-queue.md) | 轮询而非消息队列 | 已接受 |
| [0008](0008-manual-bridge-before-mcp.md) | 第一阶段人工桥接，MCP 后置 | 已接受 |
| [0009](0009-enrollment-and-dual-execution-mode.md) | 一次性配对凭据 + 双执行模式 | 已接受 |
| [0010](0010-claim-token-plaintext.md) | claim_token 明文入库 | **已废弃**（由 0011 取代） |
| [0011](0011-execution-scoped-lease.md) | 引入 execution_id，claim_token 只存哈希 | 已接受 |

## 新增 ADR 的规则

- 触及以下任一项就必须写 ADR：技术栈替换、进程边界变化、数据库结构策略、鉴权模型、状态机语义、**任何与「凭据只存哈希」原则的偏离**、**唯一约束的语义变化**。
- 文件名：`NNNN-短横线标题.md`，编号连续不复用。
- 必须写清「被否决的方案」和「否决理由」，否则一年后还会有人提同样的方案。
- 若决策基于实测（而非推断），必须在 ADR 里附上实测结果与版本号。
- **废弃旧 ADR 时不要删除原文**，改为标记状态并写新 ADR 说明为什么推翻。保留推理过程比保留结论更有价值——ADR-0010 的推理是正确的，错的是它默认的表结构。
