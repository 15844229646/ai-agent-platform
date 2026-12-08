# ADR-0009：一次性配对凭据 + 双执行模式

- 状态：已接受
- 日期：2026-12-08
- 决策者：项目所有者
- 关联：ADR-0004（OpenCode 作为唯一执行引擎）

## 背景

两种设计缺陷在 API 审查中暴露：

### 缺陷一：注册闭环矛盾

原设计：`POST /worker/register` 要求 `Authorization: Bearer <agent_token>`，而 `agent_token` 只能从该接口拿到。

同时原设计写了「同 name 重复注册 = Agent 重启，保留 agent_id，签发新 Token」。这条规则的后果是：**任何本机进程只要知道 Agent 名字，就能顶掉合法 Worker**，拿到新 Token 并开始领取任务（任务里含项目绝对路径与完整任务说明）。

### 缺陷二：审批机制不存在

原设计声称「`ask` 在非交互下等价于拒绝，所以安全」，并计划「模型触发 `ask` 时创建审批记录，任务进 `waiting_approval`」。

2026-12-08 实测（opencode v2.2.5）推翻了这个假设：

```text
! permission requested: shell (echo hello-from-ask-test); auto-rejecting
tool shell state.status = error
error: "This non-interactive run cannot ask the user for permission,
        so the request was rejected. Continue without this action."
```

`opencode run --format json` 是非交互模式，`ask` **立即变成拒绝**，不存在「挂起等待批准」的时机。所以「执行中审批」在原架构下根本无法实现。更麻烦的是：模型被拒后会改用其他方式达成目的（实测它改为建议用户自己执行），所以「拒绝」不等于「意图消失」。

## 决策

### 1. 引入一次性配对凭据（Enrollment Token）

```text
Hub 首次启动 → 生成 enr_ 凭据（max_uses=1, ttl=24h）→ 明文只打印一次
Worker 首次启动 → 用该凭据 POST /worker/enroll → 拿到 agent_token
之后 → 只读本地凭据文件，不再配对
```

配套规则：

- Hub 只存 SHA-256，明文永不二次可得。
- **同名不重置 Token**：存在未吊销的同名 Agent → `409 agent_name_taken`。
- 唯一允许接管同名的情况：旧 Agent 已被停用（`disabled` 且 `token_hash=''`）。
- 停用 / 启用 / 轮换 / 撤销配对凭据都有独立端点并写审计。

### 2. 两种执行模式并存，由任务声明

| 模式 | 实现 | 审批能力 |
|---|---|---|
| `pre_authorize`（默认） | `opencode run --format json` | 无（`ask` 自动拒绝） |
| `interactive` | `opencode serve` + `/api/session` + `/api/permission` | 有（挂起等人工回复） |

`approval_mode` 是任务级字段。默认 `pre_authorize`，因为：

- 管理 `serve` 生命周期（启动、解析随机密码、订阅事件、退出清理）成本不低。
- 常规改代码任务用 `pre_authorize` + 严格 deny 规则已足够。

`interactive` 模式的鉴权是 HTTP Basic（用户名固定 `opencode`，密码来自 serve 的 stdout）——实测 Bearer 无效。

## 后果

好的方面：

- 注册闭环成立，且没有「知道名字就能冒充」的漏洞。
- 审批不再是一个「文档里写着但代码里做不到」的功能。
- 两种模式共存，简单任务不被复杂机制拖累。

代价：

- Worker 首次启动多一步（拿配对凭据）。用环境变量传，避免写进配置文件。
- `interactive` 模式让 Worker 复杂度显著上升（长驻 server、密码解析、事件订阅、权限转发）。这也是它不作为默认的原因。
- 两套执行路径要各自测试。缓解：共用一个 `Executor` 接口，共用日志/步骤/命令的上报逻辑，只有「启动方式的差异」和「审批转发」分开。

## 被否决的方案

- **注册接口完全不鉴权**：本机任意进程都能注册，等于没有身份概念。
- **固定内置 Token**：进 Git 历史即永久泄露，且无法轮换。
- **同名直接重置 Token**：本审查要修的核心漏洞。
- **只保留 `pre_authorize`，不做审批**：那 `waiting_approval` 状态和 `task_approvals` 表就该删掉。但「危险操作先批准」是本项目的核心诉求之一，删掉等于放弃目标。
- **只保留 `interactive`**：简单任务也要付长驻 server 的成本，且 serve 模式本身还有多个未验证项（见 `agent-design.md` 14.6）。
- **用 OpenCode 的 `always` 记住批准**：会把本次批准持久化到项目配置，脱离「每次审批」的初衷。
