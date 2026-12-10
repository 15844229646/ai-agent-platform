# A2-10-6-P0 技术可行性审计：OpenCode 交互式权限审批桥接

> 审计日期：2026-12-10
> 基线提交：`2d06c0f3f6226778751d42a389fc169cb9064910`（A2-10-5 文档提交，worktree clean）
> 审计性质：**只读**。本轮不新增业务代码、不改 SQL/API/Vue、不 commit。
> 结论：**CONDITIONAL PASS**（见第 12 节）

## 0. 审计方法与环境

| 项 | 值 |
|---|---|
| OpenCode 版本 | `opencode v2.2.5`（`C:\Users\<用户名>\node_modules\@opencode\cli\bin\opencode.exe`） |
| 取证方式 | 在隔离数据目录下启动 `opencode serve`，抓取 `/openapi.json` 并逐条实测端点；另对 `opencode run --help` 与二进制字符串取证 |
| 隔离手段 | `XDG_DATA_HOME` / `XDG_CONFIG_HOME` / `XDG_CACHE_HOME` / `XDG_STATE_HOME` 全部指向临时目录，未读写用户真实配置与凭据 |
| 服务认证 | `OPENCODE_SERVER_PASSWORD=<本地占位密码>`；无认证时 `/openapi.json` 返回 401 `UnauthorizedError` |
| Hub 侧取证 | 直接读仓库源码与 migration，不启动 Hub、不连数据库 |
| 证据文件 | `%TEMP%\a2-10-6-audit\openapi.json`（350,880 字节，138 条 path，96 种事件类型） |

标注约定：**【实测】**= 本轮真实调用过并记录了响应；**【源码】**= 读仓库代码确认；**【推断】**= 未验证的推理，不得当作事实使用。

---

## 1. 架构与调用链

### 1.1 现状（A2-10-5 结束时的链路）

```text
Hub                         Worker (Windows)                    OpenCode
 |                              |                                  |
 |-- claim ------------------>  |                                  |
 |<-- execution/claim_token -- |                                  |
 |                              |-- spawn: opencode run <prompt> -> |
 |                              |   --format json --model ...       |
 |                              |<-- stdout JSONL 事件 -------------|
 |<-- logs/steps/commands ----- |                                  |
 |<-- artifacts --------------- |                                  |
 |<-- complete/fail ----------- |                                  |
```

关键事实【源码】：

- `workers/windows/internal/runtime/opencode/runner.go:307` 固定使用 `opencode run <prompt> --format json --model <model>`，stdout 逐行 JSONL 由 `parser.go` 解析成 `Event`。
- 解析结果经 `results/mapping` 映射为 `log/step/command/artifact` 四类记录，再由 `results.Collector` 落盘并异步上报。
- 整条链路**没有任何"暂停执行、等待外部决定"的能力**：`run` 进程要么继续，要么结束。

### 1.2 目标链路（A2-10-6 要证明可行的那条）

```text
Hub                      Worker                              OpenCode serve (每执行一个进程)
 |                         |                                        |
 |-- claim ------------->  |                                        |
 |                         |-- spawn opencode serve（隔离端口）---->|
 |                         |-- POST /api/session (permissions 规则) ->|
 |                         |-- POST /api/session/{id}/prompt ------>|
 |                         |<== SSE /api/event: permission.asked ---|
 |<-- POST approvals ----- |  (external_request_id = per_xxx)      |
 |-- 人工决策 approve ----> |                                        |
 |<-- GET approvals/wait - |                                        |
 |                         |-- POST .../permission/{perID}/reply ->|  decision: once|reject
 |                         |-- POST approvals/{id}/reply-confirm ->| (Hub)
 |                         |<== permission.replied ----------------|
```

这条链路的三个新依赖，本轮全部拿到真实证据：SSE `permission.asked`、reply 端点、location 级待处理列表。**但没有任何一段在当前代码里存在**（Worker 不发 HTTP 到 OpenCode，Hub 没有 worker 审批端点）。

---

## 2. OpenCode 侧证据（v2.2.5 实测）

### 2.1 `opencode run`（当前模式）不具备审批通道

`opencode run --help`【实测】的完整 flag 列表里，与权限相关的只有：

```text
--format choice   Output format (choices: default, json)
--auto            Auto-approve permissions that are not explicitly denied
--server string   Connect to a server URL instead of the background service
--session, -s     Session ID to continue, or to create if it does not exist
```

- 没有 `--permission`、没有 stdin 应答协议、没有回调地址。
- `--auto` 的语义是"未被显式拒绝的一律自动批准"，**这是放大权限，不是审批桥接**，与 A2-10-6 的目标相反。
- 不给 `--auto` 时，非交互模式对 `ask` 的处理写死在程序里【实测，二进制字符串】：

```text
This non-interactive run cannot ask the user for permission, so the request was rejected. Continue without this action.
```

  同一条错误文本也被 `workers/windows/internal/runtime/opencode/parser_test.go` 作为真实样例断言（`wantPermission: 1`），说明这是 v2.2.5 的既成行为，不是偶发。

**结论**：现有 `run` 模式下不存在"把 ask 转给人、再把人意送回去"的通路。要桥接必须换传输方式。

### 2.2 `opencode serve` 提供完整的 permission 原语【实测】

隔离实例 `127.0.0.1:46003`，Basic 认证。OpenAPI 中 permission 相关 path：

```text
GET  /api/permission/request                        按 location 列全部待处理请求（跨 session）
GET  /api/permission/saved                          项目级"always"持久规则
POST /api/session/{sessionID}/permission            评估并登记一次权限请求
GET  /api/session/{sessionID}/permission            该 session 待处理列表
GET  /api/session/{sessionID}/permission/{requestID}
POST /api/session/{sessionID}/permission/{requestID}/reply   决策
GET  /api/event?types=...                           SSE 事件流（含 permission.asked / permission.replied）
```

数据模型（`components.schemas`）：

```text
Permission.ID       string, pattern ^per
Permission.Reply    "once" | "always" | "reject"     （注意：没有 deny，拒绝就是 reject）
Permission.Request  { id, sessionID, action, resources[], save[]?, metadata?, source?, message? }
Permission.Ruleset  Permission.Rule[]   （session 创建时可传入）
```

#### 2.2.1 建立"需要审批"的 session【实测】

```http
POST /api/session
{ "location": { "directory": "<临时工作目录>" }, "title": "sse probe",
  "permissions": [ { "action": "*", "resource": "*", "effect": "ask" } ] }
```

不传 `permissions` 时，同一批 action（`shell`/`write`/`edit`/`read`）全部返回 `effect:"allow"`；传入上述规则后返回 `effect:"ask"`【实测，两个实例、共 8 次探测】。**说明 ruleset 生效，按执行粒度配置审批策略是可行的。**

#### 2.2.2 登记请求【实测】

```http
POST /api/session/<sid>/permission
{ "action": "shell", "resources": ["echo audit-probe"], "metadata": { "audit": true } }
→ 200 { "data": { "id": "per_25e4...", "effect": "ask" } }
```

`effect:"ask"` 时该请求进入待处理列表，`GET /api/session/<sid>/permission` 返回：

```json
{ "data": [ { "id": "per_25e4...", "sessionID": "ses_...", "action": "shell",
              "resources": ["echo audit-probe"], "metadata": { "audit": true } } ] }
```

#### 2.2.3 决策与幂等【实测】

```http
POST /api/session/<sid>/permission/<perID>/reply
{ "decision": "once" }        → 204 No Content
```

| 第二次操作 | 结果 |
|---|---|
| 已回复后再回复任意 decision | `404 PermissionNotFoundError`（请求已从待处理集合移除，天然幂等） |
| 不存在的 requestID | `404 PermissionNotFoundError` |
| 非法 decision（`"maybe"`） | `400 InvalidRequestError`，`"Expected Permission.Reply at [\"decision\"]"` |
| `decision:"reject"` | 204，请求消失 |
| `decision:"always"` | 204；随后 `GET /api/permission/saved` 返回 `{"data":[]}`（本次 `save` 为空，未落持久规则） |

#### 2.2.4 SSE 事件（桥接的核心触发点）【实测】

`GET /api/event?types=permission.asked&types=permission.replied` 的真实帧：

```text
data: {"id":"evt_...","type":"server.connected","data":{}}
: heartbeat
data: {"id":"evt_25e49fb5f002...","created":1796878236511,"type":"permission.asked",
       "location":{"directory":"<临时工作目录>"},
       "data":{"id":"per_25e49fb5f001...","sessionID":"ses_...","action":"shell",
               "resources":["echo sse"],"metadata":{"audit":true}}}
data: {"id":"evt_25e4a0013001...","created":1796878237715,"type":"permission.replied",
       "location":{"directory":"<临时工作目录>"},
       "data":{"sessionID":"ses_...","requestID":"per_25e49fb5f001...","reply":"reject"}}
```

要点：

- `data.id` 就是 OpenCode 的 permission request id，可直接作为 Hub 的 `external_request_id`（长度 `per_` + 24 字符，远小于列宽限制）。
- 事件里带 `sessionID`，Worker 可以据此做"这条事件属于哪个 execution"的本地映射。
- `permission.replied` 的 `data.reply` 就是最终 decision，可用于核对"我发出去的和它收到的是否一致"。

**契约警告【实测，来自 OpenAPI 描述】**：

```text
Volatile by contract: a slow consumer overflows and fails the stream,
and events during disconnection are missed.
```

即：**SSE 是易失流，断线期间的事件永久丢失，消费慢会直接被断开**。审批桥接不能只靠 SSE——必须配合 `GET /api/permission/request?location[directory]=...` 做补偿对账【实测该端点返回 location 级全量待处理请求，含 sessionID/action/resources】。

### 2.3 生命周期与超时语义（对设计影响最大的两条）

1. **待处理请求只活在进程内存里**【实测】。`POST /api/location/reload` 之后，之前登记并仍在 pending 的请求从列表中消失，再 reply 返回 `404 PermissionNotFoundError`。OpenAPI 里也没有任何 permission 持久化表或恢复端点。→ **`opencode serve` 进程重启 = 所有未决策的 ask 丢失**，任务只能失败重试。
2. **没有超时字段**。`Permission.Request` 无 `expiresAt`/`timeout`，实测请求在多次调用、跨数分钟后仍是 pending。→ **超时必须由 Hub + Worker 自己实现**，OpenCode 不会替你收尾。

### 2.4 ACP（`opencode acp`）作为替代通道

`opencode acp` 存在（`Start an Agent Client Protocol server`）。实测 `initialize` 在 **Content-Length 分帧**下返回【实测】：

```json
{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,
 "agentCapabilities":{"loadSession":true,"mcpCapabilities":{"http":true,"sse":false},
 "promptCapabilities":{"embeddedContext":true,"image":true},
 "sessionCapabilities":{"additionalDirectories":{},"close":{},"delete":{},"fork":{},"list":{},"resume":{}},
 "_meta":{"opencode/child-session-updates":true}},
 "agentInfo":{"name":"OpenCode","version":"2.2.5"}}}
```

- 纯换行分帧（NDJSON）发 `initialize` **收不到任何响应**（4 次探测均超时）；LSP 风格 `Content-Length` 分帧才通。这是选型时必须知道的实现细节。
- 二进制中存在 `session/request_permission` 方法名（agent→client 请求），协议形态是 `{sessionId, toolCall, options[{optionId, name, kind}]}` 这一族【实测：字符串存在；**字段结构为推断，未做端到端验证**】。
- **未验证**：ACP 下真实触发一次"工具调用 → request_permission → 客户端应答 → 工具继续"的完整回合。需要真实模型凭据，本轮隔离实例无凭据，不做。

### 2.5 两条路线的取舍

| 维度 | `serve` + HTTP/SSE | `acp` + stdio JSON-RPC |
|---|---|---|
| 本轮验证深度 | 端点全通、事件实测到帧 | 仅握手成功，权限回合未验证 |
| 与现有 Runner 的关系 | 需要重写执行驱动（从 `run` 改为 session/prompt） | 需要重写传输层（NDJSON → LSP 分帧） |
| 断线补偿 | 有 `GET /api/permission/request` 可对账 | 无等价能力（流断了就得重启会话） |
| 观测/日志 | 事件流自带 `type`+`location`，可直接落 log | 需要自己把 JSON-RPC 转成事件 |
| 结论 | **推荐**（证据最完整） | 备选，需先做一次真实回合验证 |

---

## 3. Hub Approval 能力清单（现状盘点）

### 3.1 已实现（源码证据）

文件 `internal/execution/execution_approvals.go`：

| 能力 | 函数 | 说明 |
|---|---|---|
| 创建（幂等） | `CreateApproval` | 校验 action/description/risk_level/source/timeout；`(execution_id, external_request_id)` 唯一索引保证同一请求只建一条；重复提交返回已有记录 |
| 决策（条件单条 UPDATE） | `DecideApproval` | 仅 `pending` 且 execution 仍 `active` 才生效，终态不可逆 |
| 等待（长轮询） | `WaitApproval` | 进程内广播 `subscribeApproval` + 每轮重读 DB，默认/上限超时由常量控制 |
| 到期处理 | `ExpireIfDue` / `expireApprovalIfDue` | 读路径上惰性转 `expired` |
| 查询 | `ListApprovals` / `GetApproval` | 按 execution 限定 |
| 批量取消 | `cancelPendingApprovalsTx` | execution 结束/回收/取消/释放时同事务置 `cancelled`（`service.go:635`、`reclaim.go:99/277/350`） |
| 幂等查找 | `FindByExternalRequest` | 支持按外部请求 id 复用 |

状态集合：`pending | approved | rejected | expired | cancelled`；来源：`opencode_permission | worker_scanner | hub`。

### 3.2 缺口（这就是 A2-10-6 要补的东西）

1. **HTTP 面只对控制台开放**：审批路由全部挂在 `/api/v1/projects/{projectID}/tasks/{taskID}/executions/{executionID}/approvals...` 下，走 `/worker` 命名空间的路由表里**没有 approvals**（`internal/httpapi/server.go` 与 `workers.go` 逐条核对）。Worker 既不能创建审批，也不能拉取结论。
2. **送达证据链是空转字段**：`task_approvals` 已有 `delivered_at`、`reply_confirmed_at`、`reply_status('', 'once', 'reject', 'unknown')`，但**全仓库没有任何代码写它们**。
3. **`waiting_approval` 状态不可达**：`internal/task/state.go` 定义并通过校验，测试里手工 `UPDATE` 造数据，生产代码没有一处进入该状态。
4. **`approval_mode` 是死数据**：Hub 建任务时存库并随 claim 下发（`workerClaimTask.ApprovalMode`），Worker 解析进 `client.TaskInfo.ApprovalMode`（`client.go:215`）后**再无任何读取点**（全仓 `.ApprovalMode` 只有这一处赋值）。
5. **`external_request_id` 无人填**：唯一索引建好了，但唯一的写入方 `CreateApproval` 目前只被控制台路径调用，`source=opencode_permission` 的记录没有任何生产者。

### 3.3 设计文档已经写好了，只差实现

`docs/api-design.md` 4.8/4.9/4.9.1 已经完整定义：

- `POST /api/v1/worker/tasks/{id}/approvals`（`external_request_id` 幂等）
- `GET /api/v1/worker/tasks/{id}/approvals/{approvalId}/wait?timeout_seconds=25`（提前返回条件表）
- `POST /api/v1/worker/tasks/{id}/approvals/{approvalId}/reply-confirm`（幂等，首次写入胜出，`reply_status ∈ once|reject`）

因此 A2-10-6 不是"新设计"，是"把 4.8–4.9.1 落成代码"。

---

## 4. Worker 侧改动范围

### 4.1 必须改（阻塞项）

| # | 位置 | 改动 | 原因 |
|---|---|---|---|
| W1 | `runtime/opencode/runner.go` | 新增 `serve` 驱动：按 execution 启一个 `opencode serve`（独立端口、独立临时 `XDG_*`、独立密码），再 `POST /api/session`+`/prompt` | `run` 模式没有审批通道（2.1） |
| W2 | 新增 `runtime/opencode/client`（或 `gateway`） | 实现 session 创建/提示、SSE 订阅、permission 列表对账、reply | 三个原语必须落地 |
| W3 | `runtime/opencode/events.go` | 新增 `EventPermissionAsked` / `EventPermissionReplied` 事件类型 | 现在 permission 只体现为一个 `PermissionDenied` 计数 |
| W4 | `results/mapping/mapping.go` | 新事件类型的映射（建议落 `log` + 结构化字段，不新增 Hub 数据类型） | `default:` 分支会把它当普通日志，语义丢失 |
| W5 | 新增审批桥组件 | `permission.asked` → `CreateApproval` → `WaitApproval` → `reply` → `reply-confirm` 的完整回路，含超时与取消 | 核心业务 |
| W6 | `internal/client` | 新增三个 worker 审批端点的方法 | 现在只有 logs/steps/commands/artifacts |
| W7 | `client.TaskInfo.ApprovalMode` | 真正消费：`pre_authorize` 下把 ruleset 配成 `deny` 或直接不启动交互；`interactive` 下才走桥接 | 当前是死字段 |

### 4.2 可以不改

- `results.Collector` 的落盘/重试机制：审批走独立 HTTP，不复用事件上报队列，避免审批被日志积压阻塞。
- `parser.go`：`serve` 模式下不再解析 stdout JSONL，`run` 路径保留为降级模式。

### 4.3 建议的降级策略

`serve` 启动失败（端口占用、二进制缺失、认证异常）时，**回退到 `run` 且不传 `--auto`**，即保持今天的行为（`ask` 立即被拒、任务按 `permission_denied` 失败）。明确不做"回退到 `--auto`"——那是安全边界降级。

---

## 5. 端到端时序图

```text
Hub                Worker                      opencode serve           控制台
 |                    |                              |                    |
 | 1 claim(task,      |                              |                    |
 |   approval_mode)   |                              |                    |
 |------------------->|                              |                    |
 |                    | 2 spawn serve(port, pwd)     |                    |
 |                    |----------------------------->|                    |
 |                    | 3 POST /api/session          |                    |
 |                    |    permissions=[ask 规则]     |                    |
 |                    |----------------------------->|                    |
 |                    | 4 GET /api/event (SSE)       |                    |
 |                    |----------------------------->|                    |
 |                    | 5 POST /api/session/{id}/prompt                   |
 |                    |----------------------------->|                    |
 |                    |                              | 6 模型决定调用 shell |
 |                    |<== permission.asked(per_x) --|                    |
 |                    | 7 POST /worker/.../approvals |                    |
 |                    |    external_request_id=per_x |                    |
 |                    |----------------------------->|                    |
 | 8 落库 pending     |                              |                    |
 |    (execution 仍 active)                          |                    |
 |    task → waiting_approval                        |                    |
 |    WS 广播 approval.created                       |                    |
 |                    |                              |                    | 9 人工批准
 |                    |                              |                    |<--|
 | 10 DecideApproval（条件 UPDATE）                  |                    |
 |<--------------------------------------------------|                    |
 | 11 唤醒长轮询      |                              |                    |
 |------------------->|                              |                    |
 |                    | 12 POST .../permission/{per_x}/reply            |
 |                    |     decision=once            |                    |
 |                    |----------------------------->|                    |
 |                    |<-- 204 ----------------------|                    |
 |                    | 13 POST .../reply-confirm    |                    |
 |                    |     reply_status=once        |                    |
 |                    |----------------------------->|                    |
 | 14 写 reply_confirmed_at, task → running          |                    |
 |                    |<== permission.replied -------|                    |
 |                    | 15 工具继续执行，JSONL/事件照旧上报              |
```

确定性的边界：

- 第 8 步失败（Hub 不可达）→ 不向 OpenCode 回复，让它保持 pending，Worker 重试创建；**绝不能先回复再上报**。
- 第 12 步 404（进程重启/已被 location reload 清掉）→ 视为"该 ask 已失效"，直接 `reply-confirm(reply_status=unknown)`，任务按 `approval_not_delivered` 失败。
- 第 13 步失败 → 保留 `delivered_at` 无 `reply_confirmed_at`，控制台必须显示"已批准，等待 Worker 送达"（api-design.md 4.9.1 已规定）。

---

## 6. 状态机

### 6.1 审批记录（已有，不改）

```text
                 CreateApproval                DecideApproval(approved)
   (none) ─────────────────────> pending ─────────────────────────> approved
                                    │
                                    ├── DecideApproval(rejected) ──> rejected
                                    ├── ExpireIfDue ──────────────> expired
                                    └── cancelPendingApprovalsTx ─> cancelled
```

- 终态不可逆；重复决策同值返回 200（幂等），异值 409 `approval_already_decided`。
- 送达字段是**正交**的第三条链：`decided_at → delivered_at → reply_confirmed_at`，与 status 互不覆盖。

### 6.2 决策 → OpenCode reply 的映射（建议，需评审）

| Hub 状态 | OpenCode decision | 理由 |
|---|---|---|
| `approved` | `once` | 只批准这一次动作；`always` 会往 `/api/permission/saved` 写持久规则，等于扩大后续权限 |
| `rejected` | `reject` | 唯一拒绝值 |
| `expired` | `reject` | 失败关闭（fail-closed） |
| `cancelled`（execution 结束） | `reject`（尽力而为，可能 404） | 让 agent 立即收尾，而不是等进程被杀 |

**明确不做**：`approved → always`。理由：`always` 的作用域是项目级持久规则，而 Hub 的审批是"这一次、这个 execution"的语义；两者语义不一致，且会绕过后续审批。

### 6.3 任务状态（需要新增一条转换）

当前 `waiting_approval` 不可达。桥接落地后建议：发生 pending 审批时 `running → waiting_approval`；决策完成后 `waiting_approval → running`；`rejected/expired` 则 `waiting_approval → failed`（与 AGENTS.md 6.1 一致：审批被拒 = 该操作失败 = 任务 failed）。

注意 `ReclaimExpired` 已经支持 `waiting_approval`（`execution/reclaim.go:220`），租约回收不会漏掉这个状态。

---

## 7. 认证与跨执行隔离

### 7.1 OpenCode 侧【实测 + 源码】

- permission 相关端点在 OpenAPI 里标注 `"security": []`，即**不额外鉴权**，只受服务级 Basic/Bearer 密码保护。
- 后果：**任何持有该 serve 实例密码的客户端，都能列出并回复该实例上任意 session 的权限请求**。OpenCode 没有"这个 session 属于哪个 execution"的概念。
- 因此隔离必须由 Worker 自己做：
  1. **一 execution 一 serve 进程**（不同端口、不同 `XDG_*` 目录、随机密码），从进程边界上切断串台；
  2. Worker 内存维护 `sessionID ↔ executionID`，只接受来自自己 session 的 `permission.asked`；
  3. `/api/event` 是**全局**流（含 `location.directory`），必须按 sessionID 过滤，不能"来什么就报什么"。
- 密码只放在 Worker 进程环境变量里，不写日志、不进任务结果、不落库（与 AGENTS.md 禁止事项 7/9 一致）。

### 7.2 Hub 侧【源码】

Worker 写路径的唯一授权入口是 `VerifyWorkerExecutionScopeTx`：

```text
agent_id 匹配（不匹配按"不存在"处理，避免探测）
claim_token 哈希校验（security.VerifyToken）
execution.status == active
lease_expires_at > now
tasks.cancel_requested == 0
→ 再用 DB 推导的 project/task 调 VerifyExecutionScopeTx
```

新增的三个 worker 审批端点必须**全部**走这个入口，并且：

- `execution_id` / `task_id` / `project_id` 一律由 claim token 推导，不接受 body 自报（现有 DTO 已经这么做了：`workerClaimPayload` 不回显客户端字段）。
- `CreateApproval` 的 `external_request_id` 必须校验前缀 `per_` 与长度上限（现表列宽允许，但没校验格式）。
- `reply-confirm` 必须校验"这条审批属于该 execution"，否则 409 `execution_mismatch`（api-design.md 已规定）。

### 7.3 本轮发现的安全要点

1. **不要把 serve 端口暴露到 0.0.0.0**：默认应是 `127.0.0.1` + 随机端口 + 每次执行随机密码。
2. **SSE 断线必须能对账**，否则攻击者可以通过"制造慢消费"让审批请求丢失（拒绝服务式静默失败）。对账端点 `GET /api/permission/request` 是按 location 全量的，会返回同 location 下**所有** session 的待处理项——所以每个 execution 必须用独立工作目录，否则会对账到别的 execution 的请求。
3. **`always` 永不使用**（见 6.2），避免在项目里沉淀持久授权规则。

---

## 8. 超时/取消/重试/重复响应

| 场景 | OpenCode 行为【实测】 | Hub 现有行为【源码】 | 需要补的 |
|---|---|---|---|
| 超时 | **无任何超时**，pending 一直保留 | `expires_at` + `ExpireIfDue` 惰性过期 | Worker 长轮询超时后按策略重试；总时长受 `approval_timeout_seconds` 约束 |
| 执行取消 | 无感知 | `cancelPendingApprovalsTx` 置 `cancelled` | Worker 收到 `cancelled` 后向 OpenCode 发 `reject` |
| 进程重启 | pending 全丢（`location/reload` 实测等价） | 无感知 | Worker 启动时对账：本地有 pending 审批但 OpenCode 已无对应请求 → `reply_status=unknown` + 任务失败 |
| 重复创建 | — | `(execution_id, external_request_id)` 唯一 | 重复 `permission.asked`（SSE 重连重放）走 200 返回已有记录 |
| 重复回复 | 第二次 404（幂等） | — | 404 视为"已处理"，不重试 |
| 重复 reply-confirm | — | 未实现 | 首次写入胜出，重复不覆盖 `reply_confirmed_at` |
| 长轮询超时返回 | — | `WaitApproval` 超时返回当前记录（`pending`） | Worker 循环续等，直到总预算耗尽 |
| 决策后 Worker 掉线 | — | 有 `delivered_at`/`reply_confirmed_at` 空转 | 超时未确认 → 审计 `approval.reply_unconfirmed` + 任务 failed |

**关键风险**：OpenCode 不超时 + Hub 的 `expires_at` 只在读路径生效。如果 Worker 在"已决策但未送达"的窗口里崩溃，审批会停在 `approved` 且 `reply_confirmed_at` 为空——设计文档已要求这种情况按 `approval_not_delivered` 失败，本轮确认**该逻辑尚未实现**。

---

## 9. 需扩展的 Hub API / DB / Migration

### 9.1 API（都是 design 已定义、代码未实现）

| 端点 | 认证 | 状态 |
|---|---|---|
| `POST /api/v1/worker/tasks/{taskID}/approvals` | `workerAuth` + claim token | 未实现 |
| `GET /api/v1/worker/tasks/{taskID}/approvals/{approvalID}/wait` | 同上 | 未实现 |
| `POST /api/v1/worker/tasks/{taskID}/approvals/{approvalID}/reply-confirm` | 同上 | 未实现 |

字段级要求（来自 api-design.md 4.8/4.9.1 + 本轮实测）：

- `external_request_id` = OpenCode `Permission.ID`（`^per` + 24），必填；
- `action` 建议拼成 `"<tool>: <resource 摘要>"`（OpenCode 的 `action` 本身只是 `"shell"`，单靠它无法让人做判断）；
- `timeout_seconds` 缺省值与上限沿用 `CreateApproval` 现有常量；
- `wait` 的 `timeout_seconds` 上限必须小于 Hub 的 `approval_timeout_seconds`，避免"永远 pending"。

### 9.2 DB

**结论：P0 不需要新 migration。** `task_approvals` 现有列完全覆盖：

```text
external_request_id (默认 ''，唯一索引 ux_task_approvals_external WHERE external_request_id != '')
delivered_at / reply_confirmed_at / reply_status('', once, reject, unknown)
expires_at NOT NULL, decided_by, decision_note, risk_level, source
```

已存在的索引也够用：`ix_task_approvals_pending (status, created_at DESC) WHERE status='pending'`、`ix_task_approvals_execution`。

可选（非必需）：若控制台要按 execution 展示"送达延迟"统计，可加 `ix_task_approvals_delivery (status, delivered_at)`——**本轮不建议**，等有实际查询再建。

### 9.3 其他需要动的地方

- `internal/httpapi/server.go`：在 `/worker` 子路由注册三个端点（现在只有 heartbeat/claim/start/renew/complete/fail/release/logs/steps/commands/artifacts）。
- `internal/event`：新增 `approval.created` / `approval.decided` / `approval.delivered` 广播，前端才能实时弹出审批。
- `internal/audit`：现有 `approval.cancelled` 之外，补 `approval.reply_unconfirmed`、`approval.reply_rejected`。
- `apps/web`：`approval_mode` 选择项（interactive/pre_authorize）+ 审批面板（**不属于本轮**）。

---

## 10. 测试矩阵

| # | 类型 | 用例 | 期望 | 可否在 CI 跑 |
|---|---|---|---|---|
| T01 | 单测 | `CreateApproval` 幂等：同 external_request_id 两次 | 第二次返回同一条，不新增 | 可 |
| T02 | 单测 | 决策条件 UPDATE 与 execution 结束竞争 | 结束后的决策必须 409 | 可（已有类似） |
| T03 | 单测 | `reply-confirm` 幂等 | `reply_confirmed_at` 不变 | 可 |
| T04 | 单测 | `reply-confirm` 跨 execution | 409 `execution_mismatch` | 可 |
| T05 | 单测 | `WaitApproval` 超时返回 pending / 决策后立即返回 | 延迟 < 100ms | 可 |
| T06 | 单测 | 超时未确认 → `approval_not_delivered` | 任务 failed + 审计 | 可 |
| T07 | 单测 | Worker 鉴权：错误 claim token / 过期租约 / cancel_requested | 401/409，且不写审批 | 可 |
| T08 | 集成 | 假 OpenCode 服务器（httptest）：ask → 审批 → reply → 后续事件 | 收到 decision=once 且只发一次 | 可 |
| T09 | 集成 | 假服务器返回 404（进程重启） | `reply_status=unknown`，任务失败，不重试 | 可 |
| T10 | 集成 | SSE 断流 30s 后重连 | 通过对账找回 pending，不重复创建 | 可 |
| T11 | 实测 | 真实 `opencode serve`：session+prompt 触发 ask | 事件到达，reply 后工具继续 | **需模型凭据，CI 不可** |
| T12 | 实测 | 真实 ACP 回合 | 同上 | **需模型凭据，CI 不可** |
| T13 | 手工 | 控制台在"已批准未送达"时的文案 | 显示"等待 Worker 送达" | 不可 |

T11/T12 是唯一能证明"桥接真的让 agent 继续工作"的用例，必须由有凭据的环境手工跑一次并贴真实输出，不能用 T08 的假服务器替代。

---

## 11. 风险

| # | 风险 | 等级 | 依据 | 缓解 |
|---|---|---|---|---|
| R1 | `opencode run` 无法桥接，必须换执行驱动 | **高** | 2.1 实测 flag + 二进制字符串 | 本审计已确认可行替代（serve），需专门阶段实现 |
| R2 | SSE 契约明确"断线丢事件" | **高** | OpenAPI 描述原文 | 必须实现对账（`GET /api/permission/request`），不能只靠流 |
| R3 | serve 进程重启丢 pending | 中 | `location/reload` 实测 | 启动时对账 + 任务失败边界 |
| R4 | 一个 serve 实例可被同密码客户端操作任意 session | 中 | `security: []` | 一 execution 一进程 + 随机密码 + 独立目录 |
| R5 | `always` 会沉淀项目级持久规则 | 中 | `/api/permission/saved` 存在 | 只发 `once/reject`（6.2） |
| R6 | OpenCode 无超时，审批可能永久挂起 | 中 | `Permission.Request` 无超时字段 | Hub `expires_at` + Worker 总预算 |
| R7 | 每个 execution 多一个 serve 进程（内存/端口/启动延迟） | 中 | 架构决定 | 端口回收、健康检查、启动超时失败 |
| R8 | `approval_mode=pre_authorize` 的语义尚未落到 OpenCode 规则 | 中 | 死字段（3.2-4） | 明确 pre_authorize → 不启动交互通道 |
| R9 | ACP 的权限回合未验证，选错路线返工 | 低 | 2.4 未验证 | 选 serve；ACP 仅作备选 |
| R10 | 审计环境与生产环境的 OpenCode 构建不同（PATH 上 v2.2.5 / 桌面版 2.5.1 / Rune 0.0.0-dev） | 低 | 环境事实 | 结论只锚定 v2.2.5；升级需重新验证 |

---

## 12. 可行性结论

### CONDITIONAL PASS

**可以做成，但不能按"给现有 Runner 加一个回调"的方式做。** 必须换执行驱动（`run` → 每执行一个 `serve` 实例），并在 Hub 上补齐三个 worker 审批端点（设计已存在、代码未实现）。

**判定为 PASS 的部分（有实测/源码证据）**

1. OpenCode v2.2.5 提供完整的 permission 原语：登记、列表、决策、SSE 通知，全部实测通过；`external_request_id` 可直接用 `per_` id。
2. 决策语义可映射：`approved→once`、`rejected/expired/cancelled→reject`，不需要 `always`。
3. Hub 的审批状态机、幂等索引、条件 UPDATE、批量取消**已经就绪**，无需重建。
4. `task_approvals` 表结构已预留全部字段，**P0 不需要新 migration**。
5. Worker 侧授权入口 `VerifyWorkerExecutionScopeTx` 已能作为新端点的统一鉴权。

**判定为前置条件（不满足就不能开工）**

- **C1**：接受"每个 execution 一个 `opencode serve` 进程"这一架构变更（含端口/生命周期/清理）。
- **C2**：SSE 必须配 `GET /api/permission/request` 对账，且每个 execution 使用独立工作目录。
- **C3**：只发 `once`/`reject`，禁用 `always`；回退策略只能是 `run`（无 `--auto`），不能是 `--auto`。
- **C4**：实现 `reply-confirm` 与 `approval_not_delivered` 失败边界，否则"已批准"会变成假成功。

**明确未验证（不得在后续文档里写成已验证）**

- 真实模型驱动下的完整回合：`prompt → tool call → permission.asked → reply → tool 继续`。本轮隔离实例无模型凭据，只在 HTTP 层验证了 permission 原语。
- ACP `session/request_permission` 的字段结构与应答格式（仅确认方法名存在、握手成功）。
- `opencode run --server` 是否会把 ask 交给目标服务处理（未测；从二进制字符串看，非交互模式的 reject 是写死的，不建议赌这条）。
- `always` 决策对 `/api/permission/saved` 的实际写入行为（本次 `save` 为空，未产生持久规则）。

**建议的下一步（P1，需单独授权）**

在有模型凭据的隔离环境跑一次 T11：`serve` + `prompt` 触发一次真实 `ask`，记录"reply 后工具是否继续"的真实 JSONL/SSE 输出。这条证据拿到后，本结论可从 CONDITIONAL PASS 升为 PASS。
