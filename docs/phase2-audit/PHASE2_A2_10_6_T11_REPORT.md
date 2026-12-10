# A2-10-6 / T11 报告：真实模型驱动的权限审批闭环验证

> 日期：2026-12-10
> 基线：`2d06c0f3f6226778751d42a389fc169cb9064910`
> 前置审计：`docs/phase2-audit/PHASE2_A2_10_6_FEASIBILITY_AUDIT.md`（CONDITIONAL PASS）
> 性质：隔离环境可行性验证，**不是功能开发**。未改动任何业务代码，未接入真实 Hub/Worker。
> 总结论：**PASS**（T11-A / B / C / D / E 全部 PASS；Hub 侧仍为 DESIGN ONLY）

---

## 1. 环境隔离证明

| 项 | 值 |
|---|---|
| 审计根目录 | `%TEMP%\opencode\a2-10-6-t11`（下文以 `<T11>` 表示） |
| `XDG_CONFIG_HOME` | `<T11>\config` |
| `XDG_DATA_HOME` | `<T11>\data` |
| `XDG_CACHE_HOME` | `<T11>\cache` |
| `XDG_STATE_HOME` | `<T11>\state` |
| 服务 | `opencode serve --hostname 127.0.0.1 --port 46111` |
| 认证 | `OPENCODE_SERVER_PASSWORD` = 32 位随机十六进制，只写入 `<T11>\server.env`（验证后删除） |
| 模型凭据 | 从用户 `opencode.json` 的 `provider.openkodo.options.apiKey` **只读复制**到隔离配置 `<T11>\config\opencode\opencode.json`，全程未打印、未写日志、未进本报告；验证后删除该文件 |
| 未启动 | 真实 Hub、真实 Worker、生产数据库 |
| 工作目录 | 全部在 `<T11>\work-*` 下的临时目录，未触碰真实项目 |
| 工具面 | 只有 `read` 一个工具被审批（读临时目录内的固定文件） |

说明与自证：

1. 用户真实 `opencode.json` 仅被读取一次用于复制 provider 段，**未写入、未修改**；写入目标始终是隔离目录。
2. 用户真实 `opencode.db` 曾被**只读**打开一次，仅用于确认表结构与凭据存放位置（未复制任何行数据；仅输出过表名、列名与条数）。
3. 隔离实例启动后，`GET /api/model` 只返回隔离配置里的 `openkodo` provider 模型 + 内置模型，证明读的是隔离配置而不是用户配置。
4. 每个测试路径使用独立工作目录（`work`、`work-b`、`work-c`、`work-d`、`work-e`、`work-f`、`work-g`），互不共享 pending 审批。
5. 验证结束后：进程停止、`server.env` 与含凭据的隔离配置已删除（见第 11 节）。

## 2. OpenCode 版本与模型标识

| 项 | 值 |
|---|---|
| OpenCode | `2.2.5`（`agentInfo.version`，同为 `opencode --version`） |
| 协议 | HTTP + SSE（`serve` 模式），未使用 ACP |
| Provider | `openkodo`（`@ai-sdk/openai-compatible`） |
| 模型 | `openkodo/deepseek-v4.1-flash-1017`（variant `default`） |
| Agent | `build`（默认） |
| OpenAPI | 138 条 path / 96 种事件类型 |

模型选择说明：三条路径共用一个模型，避免跨模型差异干扰结论。本轮**只验证了这一个模型**。

## 3. 各路径执行顺序与时间线

时间戳取自 SSE 事件 `created` 与我方本地记录（毫秒）。同一条路径内以相对时间更易读。

### 3.1 T11-A（允许路径）— session `ses_da1a9b164ffeHyy0FJZo5uOhDx`

| 相对时刻 | 事件 |
|---|---|
| +0 ms | `session.execution.started`（prompt 已投递） |
| +4325 ms | `session.tool.called`（read，input.path = 临时目录 probe.txt） |
| +4331 ms | **`permission.asked`**（per_25e5661f3001N55eA11AWCIt7y） |
| +4333 ms | Worker 模拟器发出 reply（`once`）→ HTTP 204 |
| +4331 ms | `permission.replied`（reply:"once"） |
| +4336 ms | `session.tool.success`（read 返回文件内容） |
| +8661 ms | `session.text.ended`（最终回答） |
| +8669 ms | `session.execution.succeeded` / `session.idle(outcome=succeeded)` |

### 3.2 T11-B（拒绝路径）— session `ses_da1a925f1ffeIV8YIhLFcSXGFx`

| 相对时刻 | 事件 |
|---|---|
| +0 ms | `session.execution.started` |
| +2813 ms | `session.tool.called`（read，probe-b.txt） |
| +2819 ms | **`permission.asked`**（per_25e56e638001SBV6Iqv97xDsUM） |
| +2821 ms | reply（`reject`）→ 204 |
| +2822 ms | `permission.replied`（reply:"reject"） |
| +2823 ms | `session.tool.failed`（aborted："The user declined this tool call"） |
| +2827 ms | `session.execution.interrupted` |
| — | 无 `session.text.*`，无 assistant 文本，无 `session.idle` |

### 3.3 T11-C（SSE 断开 + 对账）— session `ses_da1a8fb0dffePsw9UE5m2UrCtG`

| 相对时刻 | 事件 |
|---|---|
| +0 ms | prompt 投递（**SSE 未连接**） |
| +3574 ms | 对账请求 `GET /api/permission/request?location[directory]=…` 命中 1 条待处理（per_25e571383001nHEKi4sUYdn26q） |
| +3580 ms | 建立 SSE，随后 reply（`once`）→ 204 |
| +3583 ms | `permission.replied` |
| +3585 ms | `session.tool.success`（读到 probe-c.txt） |
| +6534 ms | `session.text.ended`（最终回答） |
| +6540 ms | `session.execution.succeeded` |

## 4. permission ID / session ID / 工具调用信息

| 路径 | session ID | permission ID | action | resources | save | source（tool / messageID / toolCallID） |
|---|---|---|---|---|---|---|
| A | `ses_da1a9b164ffeHyy0FJZo5uOhDx` | `per_25e5661f3001N55eA11AWCIt7y` | `read` | `["probe.txt"]` | `["*"]` | `tool` / `msg_25e565130001vE5AEm2UByvBP8` / `call-2037b74d-…-0-0` |
| B | `ses_da1a925f1ffeIV8YIhLFcSXGFx` | `per_25e56e638001SBV6Iqv97xDsUM` | `read` | `["probe-b.txt"]` | `["*"]` | `tool` / `msg_25e56db51001xRg4jPHes30OHS` / `call-34347e40-…-0-0` |
| C | `ses_da1a8fb0dffePsw9UE5m2UrCtG` | `per_25e571383001nHEKi4sUYdn26q` | `read` | `["probe-c.txt"]` | `["*"]` | `tool` / `msg_25e570608001qmKsIBOlh2f1iA` / `call-3ab71f06-…-0-0` |

关键观察：

- **真实工具调用产生的 ask 一定带 `source`（含 toolCallID）**，与手工 `POST /api/session/{id}/permission` 产生的请求（无 `source`）可区分。这是 Worker 判断"这条审批是否对应真实工具调用"的可靠依据。
- `save` 在真实 ask 中被填充为 `["*"]`，意味着如果回 `always`，会把 `read/*` 写成项目级持久规则（见 6.5 的实测后果）。
- permission ID 形态 `per_` + 24 字符，可直接作为 Hub 的 `external_request_id`。

## 5. HTTP 请求与响应摘要

### 5.1 T11-A

```text
POST /api/session
  { location.directory=<T11>/work, model={providerID:openkodo,id:deepseek-v4.1-flash-1017},
    permissions=[{action:"*",resource:"*",effect:"allow"},{action:"read",resource:"*",effect:"ask"}] }
  → 200 data.id=ses_da1a9b164ffeHyy0FJZo5uOhDx

POST /api/session/{sid}/prompt
  { text: "Use the read tool to read the file probe.txt ... reply with exactly the file content" }
  → 200 data.id=msg_25e5651020016GSv3Dqj7xIiW2 (type=user)
  → 200 ... 无阻塞，异步投递（inbox.enqueued → inbox.delivered）

POST /api/session/{sid}/permission/per_25e5661f3001N55eA11AWCIt7y/reply
  { decision: "once" }        → 204 No Content

GET /api/session/{sid}/message                              → 200（4 条 message）
```

### 5.2 T11-B

```text
POST /api/session/{sid}/permission/per_25e56e638001SBV6Iqv97xDsUM/reply
  { decision: "reject" }      → 204 No Content
```

（规则集为 `[{action:"*",resource:"*",effect:"ask"}]`，即所有工具都需审批；整个执行只产生 1 次 ask，模型没有换工具重试。）

### 5.3 T11-C

```text
GET /api/permission/request?location[directory]=<T11>/work-c
  → 200 { location:{directory:...},
          data:[{ id:"per_25e571383001nHEKi4sUYdn26q", sessionID:"ses_da1a8fb0...",
                  action:"read", resources:["probe-c.txt"], save:["*"], source:{...} }] }

POST /api/session/{sid}/permission/per_25e571383001nHEKi4sUYdn26q/reply { decision:"once" } → 204
```

### 5.4 T11-D（重复 Reply）

```text
同一 perID（per_25e57658c001wMhUl7EOFTWx0o）：
  第 1 次 reply once  → 204
  第 2 次 reply once  → 404 {"_tag":"PermissionNotFoundError", ...}
  第 3 次 reply reject→ 404（按已终态处理，不改变任何状态）
  GET list → {"data":[]}；GET 单条 → 404
```

补充（干净项目、无持久规则时）：同一 `(action, resource)` 连续两次 `POST permission` 会得到**两条互不相同的 pending**（`per_…393` 与 `per_…39a`），列表同时存在，各自 reply 都 204。**OpenCode 不做请求级去重**，去重必须由 Hub 的 `(execution_id, external_request_id)` 唯一索引负责。

### 5.5 T11-D（重启失效）

```text
重启前：per_25e576642001vTZye5xArgPdx0  state=pending（GET 列表可见）
重启 serve（同一隔离目录、同一端口）
重启后：
  GET /api/session/{sid}/permission/{permid}         → 404 PermissionNotFoundError
  GET /api/session/{sid}/permission                  → 200 {"data":[]}
  GET /api/permission/request?location[directory]=…  → 200 {"data":[]}
  POST .../reply {decision:"once"}                   → 404
  GET /api/session/{sid}                             → 200（session 本体仍可读，规则集仍在）
```

结论：**permission 请求是纯进程内状态，session/规则集是持久化的**。Worker 重启后无法通过 OpenCode 判断"这条审批是否还有效"，只能靠对账（列表为空 = 失效）。

### 5.6 T11-E（once / always）

```text
once：  effect ask → reply once (204) → 再次同类请求 effect=ask；/api/permission/saved → {"data":[]}
always：effect ask → reply always (204) → 再次同类请求 effect=allow
        /api/permission/saved → [{"id":"psv_…","projectID":"…","action":"read","resource":"*", …}]
        同项目新 session 的同类请求 → effect=allow（规则跨 session 生效）
```

## 6. SSE 事件摘要

### 6.1 permission.asked（真实帧，A 路径）

```json
{"id":"evt_…","created":1796879049203,"type":"permission.asked",
 "location":{"directory":"<T11>/work"},
 "data":{"id":"per_25e5661f3001N55eA11AWCIt7y",
         "sessionID":"ses_da1a9b164ffeHyy0FJZo5uOhDx",
         "action":"read","resources":["probe.txt"],"save":["*"],
         "source":{"type":"tool","messageID":"msg_25e565130001vE5AEm2UByvBP8",
                   "id":"call-2037b74d-f457-11f1-888f-30280d4a3917-0-0"}}}
```

### 6.2 permission.replied

```json
{"type":"permission.replied","data":{"sessionID":"ses_da1a9b16…",
  "requestID":"per_25e5661f3001N55eA11AWCIt7y","reply":"once"}}
````

拒绝路径同结构，`reply:"reject"`。

### 6.3 工具事件序列（A 路径）

`session.tool.input.started → session.tool.input.ended（完整 JSON 入参）→ session.tool.called（input, executed:false）→ permission.asked → permission.replied → session.tool.success（content）`

### 6.4 T11-C 的"断线期间事件丢失"实证

T11-C 的流在 ask 之后才建立，因此**没有收到** `session.execution.started`、`session.inbox.enqueued`、`session.inbox.delivered`、`session.tool.called` —— 与 OpenAPI 描述的 "events during disconnection are missed" 完全一致。

同时：

- 对账结果 `count=1`，只命中本 session 的请求，**没有重复条目**；
- 恢复监听后只收到 1 次 `permission.replied`、1 次 `session.tool.success`，**没有重复事件、没有重复工具执行**。

### 6.5 意外发现：`always` 会静默终结同项目其他 session 的 pending 请求

实测（同一项目、两个 session，同一 `read/*`）：

```text
session S1：pending per_25e58809200150jU95mWh5GH2h（列表可见）
session S2：pending per_25e588098001nwiMQmKUT9Je6o → reply "always" → 204
随后 S1 的列表 → {"data":[]}；对 S1 的 perID reply → 404
```

即：一次 `always` 会按项目级规则把**其他 session 的同类待处理请求一并作废**。对 Hub 的直接含义——**绝不能把 approved 映射成 always**，否则一个审批可能静默关掉另一条执行的危险操作审批。

## 7. 工具实际执行证据

### 7.1 A 路径（执行了）

工具部件（`GET /api/session/{sid}/message`）：

```json
{"type":"tool","name":"read","id":"call-2037b74d-…-0-0",
 "state":{"status":"completed",
   "input":{"path":"<T11>\\work\\probe.txt"},
   "content":[{"type":"text","text":"Read file <T11>\\work\\probe.txt, lines 1-1\n1: T11-9121a8dfd7cd5ab8"}],
   "metadata":{"truncated":false}}}
```

- `probe.txt` 的内容是脚本随机生成的 `T11-9121a8dfd7cd5ab8`，模型无法预先知道。
- `content` 中出现该串 = **磁盘文件确实被读取**。
- 同内容也出现在 `session.tool.success` 事件里。

### 7.2 B 路径（未执行）

```json
{"name":"read","state":{"status":"error",
  "error":{"type":"aborted","message":"The user declined this tool call"},
  "content":null}}
```

- 整个 `t11reject-messages.json` 与 `t11reject-events.json` 中**都搜不到** `T11-REJECT-1a25e56da04` 这个 token（`includes() === false`）。
- 结论：拒绝路径下工具**完全没有执行**，而不是"执行了但结果被隐藏"。

### 7.3 C 路径（执行了）

`state.status=completed`，`content` 含 `T11-RECON-1a25e5704e7`（该文件为 C 路径独立生成）。

## 8. 模型恢复执行证据

| 路径 | 工具后是否继续 | 证据 |
|---|---|---|
| A | 是 | 第二条 assistant message：`content:[{type:"text",text:"T11-9121a8dfd7cd5ab8"}]`，`finish:"stop"`；随后 `session.execution.succeeded`，`session.idle(outcome=succeeded)` |
| B | 否（终止） | 只有 1 条 assistant message（`finish:tool_calls`）；无 `session.text.*`、无 `session.idle`，直接 `session.execution.interrupted` |
| C | 是 | 最终文本 `T11-RECON-1a25e5704e7`，`finish:"stop"`，`execution.succeeded` |

A 路径的最终回答与文件内容**逐字节一致**（token 完全匹配），说明模型拿到的是真实工具结果，而不是自己编的。

B 路径的模型行为：**没有解释、没有换工具重试、没有输出任何文本**，执行以 `interrupted` 结束。这一点与"模型会解释拒绝原因"的直觉不同，写进报告以免后续按错误预期设计 UI。

## 9. 失败路径与边界结果

| 场景 | 结果 | 判定 |
|---|---|---|
| 重复 reply（同 decision） | 204 → 404；请求一次性移除 | PASS（天然幂等，不可能重复执行） |
| 重复 reply（不同 decision） | 404，状态不变 | PASS |
| 同 (action,resource) 两次 POST 产生 pending | 两条独立 ID，都可 reply | PASS（去重必须由 Hub 做） |
| serve 重启后的旧 perID | GET 404 / list 空 / reply 404；session 仍在 | PASS（请求失效可被识别） |
| SSE 断线期间的 ask | 对账可找回，无丢失、无重复 | PASS |
| `once` 后同类请求 | 仍需审批 | PASS |
| `always` 后同类请求 | 直接 allow，且写入项目级规则 | PASS（但语义不可用，见 6.5） |
| `always` 对其他 session 的影响 | 静默作废对方 pending | **风险实证** |
| Hub 侧送达证据链 | 未涉及（无 Hub） | DESIGN ONLY |

## 10. 模型额度使用情况

| 路径 | 模型请求数 | input tokens | output tokens | reasoning | 备注 |
|---|---|---|---|---|---|
| A | 1（两轮 assistant 消息） | 615 | 82 | 2 | 含 cache read 8k+7.7k |
| B | 1 | 427 | 40 | 1 | — |
| C | 1 | 1149 | 84 | 2 | — |
| D（重复/重启） | 0 | — | — | — | 纯 HTTP 原语 |
| E（once/always） | 0 | — | — | — | 纯 HTTP 原语 |
| **合计** | **3** | **2191** | **206** | **5** | 无重试、无循环 |

- 没有因为失败而重跑；三条路径都是首次即得到结论。
- API 返回的 `cost` 字段为 `0`（该 provider 未配置计价），因此只能给出 token 数，无法给出货币金额。

## 11. 结论

### T11-A 允许路径：**PASS**

五项核心验收同时具备可核验证据：

1. 真实模型收到 prompt（`msg_25e56510…`，`inbox.delivered`）；
2. OpenCode 发出 `permission.asked`（`per_25e5661f3001N55eA11AWCIt7y`）；
3. Worker 回复审批（HTTP 204 + `permission.replied{reply:"once"}`）；
4. 工具实际执行（read 返回磁盘上的随机 token）；
5. 模型在工具后继续，最终回答与文件内容完全一致。

同时明确区分了三件事：**HTTP Reply 成功**（204）、**工具执行成功**（`session.tool.success` + 真实 token）、**模型恢复执行成功**（第二条 assistant 文本 + `execution.succeeded`）——三者都有独立证据，不是同一个信号。

### T11-B 拒绝路径：**PASS**

工具未执行（`aborted: The user declined this tool call`，token 在全部消息/事件中不存在）；模型没有继续解释，执行以 `interrupted` 结束。

### T11-C SSR 断线对账：**PASS**

断线期间 ask 未丢失，`GET /api/permission/request` 在 3.6 秒时找回原始 perID；恢复监听后完成审批，工具执行、模型继续，全程无重复事件、无重复审批。

### T11-D 重复 Reply 与失效请求：**PASS（OpenCode 原语）/ DESIGN ONLY（Hub 侧）**

重复 reply 被 404 拒绝且不改变状态；重启后旧 perID 全链路失效且可被对账识别。Hub 的 `reply-confirm`、`approval_not_delivered`、`execution_mismatch` 等行为本轮无实现，未验证。

### T11-E once / always：**PASS（原语）**

`once` 不持久化；`always` 持久化为项目级规则并影响新 session；并且 `always` 会静默作废同项目其他 session 的同类 pending（新发现，支持"禁用 always"的结论）。

### 总体：**PASS**

前置审计的 CONDITIONAL PASS 中的 C1（serve 架构可行）与本轮的核心风险已用真实模型闭环证实。剩余条件（C2 对账、C3 禁用 always、C4 送达确认）全部得到证据支持：C2 被 T11-C 证实必要且可用，C3 被 6.5 强化为强制项，C4 仍需在 Hub 实现阶段验证。

## 12. 尚未验证的事项

1. **只有一个模型**（`deepseek-v4.1-flash-1017`）。其他模型的工具调用风格（是否会并行发多个工具调用、拒绝后是否换工具重试）未验证。
2. **只有 `read` 一个工具**。`shell` / `write` / `edit` 走同一套 permission 原语属于**推断**，未逐个实测。
3. **没有真实 Hub / Worker**。"Worker" 由本地脚本扮演，审批决策由脚本直接给出；Hub 的 `approvals` 端点、长轮询、`reply-confirm`、`waiting_approval` 状态迁移全部未参与。
4. **多 ask 串行**（一次执行里连续两次危险操作）未验证，尤其"前一次审批后模型是否会被 `always` 规则影响"只做了跨 session 的旁证。
5. **等待期间的取消**（execution 被取消、租约过期、Worker 崩溃）未验证；本轮只验证了"重启导致请求消失"。
6. **并发**：仅验证了同项目两个 session 的 `always` 干扰；多个 execution 并行、端口/进程隔离未压测。
7. **ACP 路径**未验证（本轮全部走 HTTP/SSE）。
8. **`executed:false` 字段语义**未确认（工具明明执行成功，该字段仍为 false），可能表示"由客户端执行"，未查证。
9. **`always` 的持久化落点**未深究（隔离实例的 DB，还是工作目录下的配置文件），只确认了 `/api/permission/saved` 的项目级可见性。

## 13. 清理记录

| 项 | 处理 |
|---|---|
| `opencode serve`（端口 46111） | 已停止，端口无监听 |
| `<T11>\server.env`（含服务密码） | 已删除 |
| `<T11>\config\**`（含 provider apiKey 副本） | 已删除 |
| 证据文件 | 保留（`t11*-messages.json`、`t11*-events.json`、工作目录），不含凭据 |
| 用户真实配置 / 数据库 | 未修改 |
