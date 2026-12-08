# ADR-0004：OpenCode 作为唯一执行引擎

- 状态：已接受
- 日期：2026-12-08
- 决策者：项目所有者

## 背景

「让 AI 改代码」需要一个 Agent Runtime：工具循环、文件读写、shell 执行、上下文管理、权限系统、模型调用。手写一遍是数千行代码加长期维护。

已有的选择：CommandCode API、OpenKodo API、OpenCode CLI（已经装好并能调用这两个供应商的模型）。

## 决策

**V0.1 只有一个执行引擎：OpenCode CLI。** 通过两种已实测的接入方式调用，不实现第二套引擎：

```powershell
# 默认：非交互执行，输出 JSONL 事件流
opencode run "<prompt>" --format json --model <provider/model>

# 需要执行中人工审批时：常驻服务 + HTTP API
opencode serve --hostname 127.0.0.1 --port <port>
```

两种模式的取舍见 ADR-0009。共同点：

- 不直接调 CommandCode / OpenKodo 的 HTTP API。
- 凭据由 OpenCode 自己管理，Worker 不接触 API Key。
- Worker 只消费事件流/API，不实现工具循环与上下文管理。

## 后果

好的方面：

- 零模型调用代码。新增供应商只需在 OpenCode 里 `opencode auth login`。
- 工具循环、上下文压缩、权限系统都是 OpenCode 的事。
- 升级 OpenCode 就能拿到能力提升。

代价：

- **依赖外部 CLI 的行为稳定性**。它改了参数或事件格式，Worker 就得改。缓解：解析器对未知事件容错，用固化样本做回归测试。
- 无法精细控制 Agent 内部行为。需要时用 OpenCode 的配置文件与 agent 定义，而不是绕过它。
- `serve` 模式还带来进程管理与 Basic Auth 的复杂度（这是它不作默认的原因）。

## 已实测确认的事实（2026-12-08，v2.2.5）

| 事实 | 结论 |
|---|---|
| `opencode run --format json` | 输出 JSONL，逐行事件 |
| 非交互模式下 `ask` | **自动拒绝**，会话继续（不等人批准） |
| `opencode serve` 鉴权 | HTTP Basic，用户名固定 `opencode` |
| 权限 API | `GET /api/permission/request`、`POST /api/session/{id}/permission/{reqID}/reply` |
| `opencode models` 冷启动 | 首次可能返回 0 行，必须重试并显式给空 stdin |

这些实测结果直接决定了「双执行模式」的设计（ADR-0009）。详见 `docs/agent-design.md` 第 14 节。

## 被否决的方案

- **自建 Agent Runtime + OpenAI 兼容 API**：重复实现工具循环、diff 应用、权限、上下文管理。这是本项目最大的范围陷阱。
- **同时支持两套引擎（V0.1）**：双份适配、双份测试、双份权限语义。真要加，等 OpenCode 出现硬限制再加，并且通过 `Executor` 接口抽象而非复制代码。
- **只用 `run`，不做审批**：会放弃「危险操作先批准」这个核心诉求。
