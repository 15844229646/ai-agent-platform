# 安全设计

本地运行不等于无攻击面。本项目会让 AI 改你的真实代码，最大风险不是外部入侵，而是**自己或模型误操作**。

> **第二轮修订（2026-12-08）核心变化**
> 1. `claim_token` 改为只存哈希（废弃 ADR-0010，见 ADR-0011）。
> 2. 路径职责明确：Hub 只管格式与白名单，Worker 管真实性与 Git 验证。
> 3. 审批新增「必须真正送达 OpenCode」的证据链。
> 4. 新增 `test_command` 不可被任务描述控制的约束。
> 5. 新增 Enrollment Token 的日志泄漏防护。
> 6. 承认 junction TOCTOU 为已知残余风险。

## 1. 威胁模型

| # | 威胁 | 场景 | 后果 |
|---|---|---|---|
| T1 | 路径逃逸 | `..`、junction、UNC、相似前缀 | 改到项目外文件 |
| T2 | 越权命令 | `git push`、删目录、改环境变量 | 代码泄露、不可逆损失 |
| T3 | 密钥泄露 | 读了 `.env` 并写进日志/报告 | 凭据外泄 |
| T4 | Worker 冒充 | 本机进程伪造上报 | 状态失真、审批被绕过 |
| T5 | 拖库 | 数据库文件被读 | Token（哈希）与任务内容泄露 |
| T6 | 端口暴露 | 误绑 `0.0.0.0` 或 DNS rebinding | 局域网/网页可提交任务 = 远程代码执行 |
| T7 | 无限执行 | 重试/超时未处理 | 资源与成本失控 |
| T8 | 审计缺失 | 无留痕 | 无法回溯 |
| **T9** | **陈旧执行污染** | **取消/回收后 Worker 仍上报** | **已结束的轮次被写入，状态失真** |
| **T10** | **审批假批准** | **Hub 记了 approved 但没送达 OpenCode** | **以为批准了，实际命令没跑或反之** |

T9 / T10 是本轮新增，都是「分布式状态机的经典漏洞」而非传统攻击。

## 2. 第一原则：谁能碰代码

**只有 Worker 进程能读写项目文件，且只限白名单目录。**

Hub 不执行 git、不执行 opencode、不打开项目目录。Hub 唯一允许执行的命令是 `opencode --version`（固定参数、只读、缓存 60 秒）。

### 2.1 `opencode.jsonc` 的写入边界（第三轮定案）

此前存在一处矛盾：`docs/agent-design.md` §9.4 写「由 Hub 初始化项目时写入 `opencode.jsonc`」，这与「Hub 不碰项目目录」冲突。

**现已定案：Hub 只提供模板内容，Worker 是唯一写入方。**

| 方案 | 决定 |
|---|---|
| A. Worker 写（Hub 返回模板） | ✅ **采用** |
| B. Hub 直接写项目目录 | ❌ 否决，违反本节第一原则 |

具体分工（完整契约见 `api-design.md` §2.1.1）：

| 环节 | 方 | 安全要求 |
|---|---|---|
| 生成模板文本 | Hub | 模板**不含任何密钥**，只有 allow/deny 规则 |
| 分发模板 | Hub | 返回 `content` + `content_sha256` + `template_version` |
| 校验路径 | Worker | `target_path` 必须是单层文件名，拒绝 `..`/分隔符/绝对路径 |
| 校验内容 | Worker | SHA-256 匹配、合法 JSON(C)、含 `permissions`、**无密钥特征** |
| 检查现有文件 | Worker | 已存在且内容不同 → **默认不覆盖**，上报 `conflict` |
| 备份 | Worker | 仅在明确授权时备份为 `opencode.jsonc.bak.<ts>` |
| 写入 | Worker | 临时文件 + fsync + `os.Rename` 原子替换 |
| 上报结果 | Worker | 上报 `status` / `content_sha256` / `backup_path` |
| 审计 | Hub | 只记 `content_sha256` 与 `status`，**不记配置内容** |

**为什么这条对安全重要**：

- 若允许 Hub 写项目目录，那么「Hub 能写一个文件」和「Hub 能写任意文件」只差一个路径校验的疏漏。而 Worker 侧的路径白名单已经过实战检验（`filepath.Rel` + junction 解析），不应在 Hub 再造一套更弱的校验。
- 「默认不覆盖」防止了静默削弱权限规则：用户手工加的 deny 规则不会被一次任务部署悄悄冲掉。
- 审计只记哈希不记内容，避免把项目内部的路径结构、内部域名等信息写进审计表。

## 3. 路径白名单

### 3.1 配置与优先级

```json
// configs/hub.json —— 唯一权威
"allowed_roots": ["D:\\.AcmpJob"]
```

| 位置 | 作用 | 可 API 修改 |
|---|---|---|
| `configs/hub.json` | 唯一权威 | ❌（改文件 + 重启） |
| `hub_settings` | **不存**该项（已移除，消除双源） | — |
| `worker.json` | Worker 本地策略 | ❌ |
| Hub 下发 `policy` | 心跳/策略接口下发 | 由 Hub 配置决定 |

**实际生效 = 本地 ∩ Hub**（取更窄）。

### 3.2 职责切分（第六项审查要求）

| 检查 | Hub | Worker |
|---|---|---|
| 绝对路径格式 | ✅ | ✅ |
| `..` 组件 | ✅ | ✅ |
| UNC / 设备前缀 | ✅ | ✅ |
| `allowed_roots` 白名单 | ✅ | ✅（交集） |
| 重复路径（唯一键） | ✅ | — |
| 目录真实存在 | 尽力而为（非安全边界） | ✅ 权威 |
| Git 工作区 | ❌ 不执行 git | ✅ 权威 |
| Git 顶层 == root_path | ❌ | ✅ 权威 |
| 符号链接 / junction | ❌ | ✅ 权威 |
| 实际文件读写 | ❌ 永不 | ✅ 独占 |
| `root_path` 修改 | 拒绝（V0.1 不可变） | — |

Hub 侧的「目录存在」检查**不是安全边界**，因为 Hub 可能运行在与项目不同的机器上（将来的多机场景），且它不打开文件。安全性由 Worker 负责。

### 3.3 判定规则

```text
1. 原始输入不得含 ".." 组件
2. 拒绝 UNC（\\server\share）与设备前缀（\\?\、\\.\）
3. 必须绝对路径
4. Clean → ToSlash → 去尾部分隔符
5. 目标与 root 分别 EvalSymlinks
6. filepath.Rel 判定包含；Rel 报错 → 拒绝
```

### 3.4 攻击面覆盖（含实测）

| 攻击 | 输入 | 结果 |
|---|---|---|
| `..` 穿越 | `D:\.AcmpJob\p\..\..\Windows` | 拒绝 |
| 大小写 | `d:\.acmpjob\p` | 允许（在根内） |
| 相似前缀 | `D:\.AcmpJobX\p` | **拒绝**（实测 `Rel`=`..\AcmpJobX\p`） |
| 父目录 | `D:\` | 拒绝 |
| 反斜杠混用 | `D:/.AcmpJob/p` | 允许 |
| Junction 逃逸 | 链接指向 `C:\Windows` | 拒绝（EvalSymlinks 后不在根内） |
| UNC | `\\server\share\p` | 拒绝 |
| 长路径前缀 | `\\?\D:\.AcmpJob\p` | 拒绝 |
| 末尾点/空格 | `D:\.AcmpJob\p.` | 拒绝 |
| 保留设备名 | `D:\.AcmpJob\CON` | 拒绝 |

### 3.5 已知残余风险：TOCTOU（必须承认）

`EvalSymlinks` 验证与 `cmd.Dir` 使用之间存在时间窗口。验证时路径指向 A，执行时可能已指向 B。

**为什么不修**：能在这个窗口内修改 junction 的攻击者，已经拥有与本机用户同等的文件系统权限——此时他可以绕过本项目的一切防护。引入句柄级校验（`CreateFile` + `GetFinalPathNameByHandle`）只能防御「同权限进程」之外的威胁，而那样的威胁在本模型中不存在。

**缓解措施**（已实现要求）：

1. 验证与启动子进程在同一段代码内，不跨任务缓存验证结果。
2. 项目目录不得是本平台自身的工作目录。
3. 验证失败一律 failed + 审计。

记录在案，避免将来重复讨论。

## 4. Worker 身份认证

### 4.1 三种凭据

| 凭据 | 前缀 | 用途 | 存储 |
|---|---|---|---|
| Enrollment Token | `enr_` | 首次注册入场券 | Hub 存哈希 + 状态 |
| Agent Token | `agent_` | 日常认证 | Worker 存明文，Hub 存哈希 |
| MCP Token | `mcp_` | 远程客户端 | Hub 存哈希 + scope |

三者互不替代。

### 4.2 配对流程

```text
Hub 启动，enrollment_tokens 为空
  → 生成 {label:"initial", max_uses:1, ttl:24h}
  → 明文只打印 stdout 一次，库里存 SHA-256

Worker 首次启动
  → 从 WORKER_ENROLLMENT_TOKEN 或交互输入取凭据
  → POST /worker/enroll
  → 原子写 data/worker-credentials.json
  → 之后只读文件
```

Hub 校验顺序：哈希存在 → `status=active` → 未过期 → `used_count < max_uses` → 名称冲突检查 → 事务内递增与签发。

### 4.3 名称冲突不重置 Token

| 情况 | 行为 |
|---|---|
| 名字不存在 | 创建，签发 |
| 名字存在且未停用 | `409 agent_name_taken`，**不发 Token** |
| 名字存在且已停用（`token_hash=''`） | 接管该行，保留 `agent_id`，签发新 Token |

「丢了凭据得先停用再配对」看似麻烦，但若允许直接重置，任何知道 Agent 名字的进程都能顶掉合法 Worker 并开始领取任务（含项目绝对路径与完整任务说明）。

### 4.4 enable 不恢复旧 Token

停用后 `token_hash=''`。`enable` 只把状态改回 `offline`，**Token 仍为空**，API 返回 `token_valid=false`、`requires_token_rotation=true`。

理由：旧 Token 可能已泄漏到日志、剪贴板或另一台机器。恢复它等于让一次泄漏永久有效。启用后必须显式轮换。

### 4.5 控制台端点无 Token 的前提

前提：只监听回环 + Host/Origin 校验。任一被打破就必须加 Token：

- 监听非回环
- 第二使用者
- 远程 MCP 启用
- 控制台可远端访问

## 5. 命令执行管控

### 5.1 四层

```text
第 1 层  Worker 只执行固定形态命令
         · opencode run <prompt> --format json --model X
         · opencode serve + HTTP API
         · projects.test_command（人工配置，见 5.6）
         · 只读 git 白名单命令

第 2 层  Worker 的 git 白名单（只读）
         rev-parse HEAD / --abbrev-ref / --is-inside-work-tree / --git-dir
         status --porcelain
         diff HEAD / --stat HEAD
         · Worker 自身永不执行 commit / push / reset / clean / checkout / restore

第 3 层  OpenCode permissions（真实的强制点）
         见 agent-design.md 9.4

第 4 层  人工审批（仅 interactive 模式）
         见 5.3
```

### 5.2 关键认知：`ask` 不等于审批

实测（2026-12-08）：非交互 `run` 下 `ask` 被**自动拒绝**且会话继续。所以：

- `pre_authorize` 模式下不存在执行中审批。
- 模型被拒后会找替代方案，「拒绝」≠「意图消除」。
- 真实审批只能用 `serve`。

### 5.3 审批（T10）与验收彻底分离

| | 危险操作审批 | 代码验收 |
|---|---|---|
| 表 / 状态 | `task_approvals` + `waiting_approval` | `tasks.status=review` |
| 问题 | 「这条命令能不能执行」 | 「这次改动能不能接受」 |
| 时机 | 执行**中** | 执行**后**（execution 已结束） |
| API | `/tasks/{id}/approvals/{id}/decide` | `/tasks/{id}/review/approve|reject` |
| 拒绝后果 | 该操作不执行，任务 failed | 回 `pending` 重做 |

### 5.4 审批必须真正送达（T10）

**决策只是写库，真正的批准发生在 OpenCode 收到 reply 之后。**

| 字段 | 含义 |
|---|---|
| `decided_at` | 人在控制台点了按钮 |
| `delivered_at` | Worker 取走结论（长轮询返回） |
| `reply_confirmed_at` | Worker 确认已调 OpenCode reply 接口 |
| `reply_status` | `once` / `reject` |

若 `decided_at` 后超过 `approval_timeout_seconds` 仍无 `reply_confirmed_at`：

1. 记审计 `approval.reply_unconfirmed`
2. 任务置 `failed`，`error_code="approval_not_delivered"`
3. **不能假设批准已生效**

这条防的是：人点了批准、Hub 记了 approved、但 Worker 崩溃/网络断，OpenCode 一直卡在等权限，最终超时自动拒绝，而 Hub 上显示「已批准」。

#### 决策生效的硬条件（第二轮修订）

决策是一条带条件的单条 UPDATE，必须同时满足：

1. 审批 `status='pending'`
2. **审批所属 execution 仍 `status='active'`**
3. 审批的 `execution_id` 属于请求的 `task_id`

第 2 条必须在 SQL 条件里，不能只在应用层判断。否则会出现这个窗口：

```text
T+0    execution 被租约回收（E1 → ended）
T+1    清理任务还没来得及取消该轮的 pending 审批
T+2    用户点「批准」→ 应用层看到审批仍 pending → 记成 approved
T+3    这个 approved 永远没有 Worker 来取（E1 已无持有者）
结果：  Hub 显示「已批准」，实际什么都没发生
```

把 `execution.status='active'` 写进 `WHERE` 后，T+2 的 UPDATE 命中 0 行，返回 409 `invalid_transition` + `reason="execution_ended"`，用户立刻知道这个审批已失效。

#### 审批状态机的完整规则

| 规则 | 实现 |
|---|---|
| 只能关联当前 execution | `task_approvals.execution_id` 外键 + 决策时校验 execution active |
| 同一 permission request 不重复建 | `UNIQUE(execution_id, external_request_id)` |
| 任务取消 → 取消 pending 审批 | 取消路径与「结束 execution」在同一事务内 `SET status='cancelled'` |
| 租约失效 → 审批失效 | 同上，结束 execution 的事务里一并处理 |
| release → 审批失效 | 同上 |
| wait 提前返回 | 决策 / 过期 / 任务取消 / execution 结束 |
| 决策幂等 | 相同决策 200（不改 `decided_at`）；不同决策 409 |
| 送达确认幂等 | `COALESCE` 首次写入胜出，重复上报不覆盖 |

#### 为什么「拒绝」可以上报到已结束的轮次，而「批准」不行

这是本轮审查明确的一条**不对称规则**：

| 动作 | 落在已结束轮次上的后果 | 允许上报 |
|---|---|---|
| `reject` | 命令不执行，无实际影响 | ✅ 允许（记录这次拒绝） |
| `approved`（once） | **命令会真的执行** | ❌ 拒绝（409 execution_ended） |

安全方向的幂等要求比危险方向宽松。让拒绝的结果被记录，有助于审计；让批准落到失效轮次上，等于制造一次不受管的执行。

### 5.5 生产环境操作：禁止而非审批

| 禁止 | 方式 |
|---|---|
| 连生产数据库 | deny 数据库客户端命令 |
| 部署 | deny `kubectl` / `docker push` / `ssh` / `scp` / `rsync` |
| 改系统配置 | deny `reg add` / `setx` / `netsh` / `sc` |
| 计划任务 | deny `schtasks` |

不进审批流程：审批是给「可能合理但风险高」留口子，不是给「本项目根本不该做」留口子。

### 5.6 test_command 不可被任务描述控制（审查检查点）

**这是本轮必须明确的约束。**

| 事实 | 要求 |
|---|---|
| `test_command` 来源 | 只能由人工通过 `POST/PATCH /projects` 设置 |
| 任务描述能否影响 | **绝对不能**。描述里的「请执行 xxx」只是给模型的自然语言 |
| Worker 执行什么 | 只执行 `projects.test_command` 的**原值** |
| 空值语义 | 空串 = 不允许跑测试（不是「随便跑」） |
| 变更审计 | 修改 `test_command` 记审计 `project.updated`，详情含新旧值 |

实现约束：

```text
1. Worker 从 claim 响应的 project.test_command 取值（Hub 从 projects 表读）
2. 绝不从 task.description 中提取任何命令
3. 执行时用固定 shell（cmd /c 或 pwsh -Command），命令作为单个字符串传入，
   不拼接任务内容
4. 审计记录实际执行的 test_command 原文
```

另外：`test_command` 本身仍受 OpenCode 的 shell 规则约束吗？**不受**——它由 Worker 直接执行，不经过 OpenCode。因此它更容易被滥用，必须：

- 只在项目创建/编辑时由人设置（UI 上明确提示「此命令会以你的用户权限执行」）。
- 审计记录每次变更。
- 不提供任何「从任务自动生成测试命令」的功能。

## 6. 敏感配置保护（T3）

| 数据 | 存储 | 入库 | 进日志 |
|---|---|---|---|
| CommandCode / OpenKodo Key | OpenCode 凭据存储 | 否 | 否 |
| Agent Token | Worker 凭据文件 | 只存哈希 | 否 |
| Enrollment Token | Hub 一次性打印 | 只存哈希 | 否（见 6.1） |
| **Claim Token** | **Worker 内存** | **只存哈希** | 否 |
| MCP Token | 控制台一次性显示 | 只存哈希 | 否 |
| 项目路径 | `projects.root_path` | 是 | 是（非敏感） |
| 任务描述 | `tasks.description` | 是 | 是 |

### 6.1 Enrollment Token 的日志泄漏防护（审查检查点）

Enrollment Token 有一个特殊风险：**它在 Hub 启动时被打印到 stdout**，而 stdout 通常被重定向到日志文件。

防护：

| 措施 | 说明 |
|---|---|
| 打印时机 | 仅当 `enrollment_tokens` 表为空（首次启动），且只打印一次 |
| 打印内容 | 完整明文（这是必须的，否则无法使用） |
| 打印位置 | stdout，且前后加醒目分隔符，明确「这行含凭据，勿提交日志」 |
| 与普通日志分离 | Hub 日志默认 `info` 级别，该行使用固定格式便于 `grep` 清理 |
| 脱敏规则覆盖 | 所有后续日志中出现 `enr_` 前缀一律脱敏为 `enr_***` |
| 不写入数据库日志表 | 绝不把该行写入 `task_logs` / `audit_events` |
| 审计条目 | 只记 `enrollment.created`，**不含明文** |
| 文档提示 | README 明确：首次启动日志含凭据，妥善处理 |

补充：如果用户把 Hub stdout 重定向到文件，该文件会含明文。这是 unavoidable 的使用风险，通过「只打印一次 + 提示清理」缓解，不假装可以完全避免。

### 6.2 日志脱敏规则（双端一致）

| 模式 | 替换 |
|---|---|
| `sk-[A-Za-z0-9_\-]{16,}` | `sk-***` |
| `Bearer\s+[A-Za-z0-9\-._~+/]+=*` | `Bearer ***` |
| `(api[_-]?key\|access[_-]?token\|secret[_-]?key)\s*[:=]\s*\S{8,}` | `$1=***` |
| `agent_[A-Za-z0-9_\-]{8,}` | `agent_***` |
| `ct_[A-Za-z0-9_\-]{8,}` | `ct_***` |
| `enr_[A-Za-z0-9_\-]{8,}` | `enr_***` |
| `mcp_[A-Za-z0-9_\-]{8,}` | `mcp_***` |
| 全大写 KEY=VALUE（`.env` 行） | `KEY=***` |

脱敏在**写入侧**执行（Worker 缓冲前 + Hub 落库前）。产物（diff）不脱敏——diff 就是代码。风险靠源头 deny 读 `.env` / `id_rsa*` / `.aws/**`。

### 6.3 关于 claim_token 改为只存哈希（ADR-0011）

第一轮之所以把 `claim_token` 明文入库，理由是「需要参与 SQL 条件比较，否则回到 check-then-act」。

引入 `execution_id` 后这个问题消失了：

```sql
-- 校验不再依赖 token 明文：
UPDATE task_executions
   SET lease_expires_at = ?
 WHERE id = ?                      -- execution_id 本身就是原子定位键
   AND claim_token_hash = ?        -- 哈希比较，传入 SHA256(明文)
   AND status = 'active'
   AND lease_expires_at > ?
```

`claim_token_hash` 作为普通列参与 `WHERE`，**哈希值本身就是一个可比较的凭据**（知道哈希也无法反推明文，而 Worker 持有明文）。因此原子性完全保留，且不必存明文。

## 7. 网络暴露面与 DNS Rebinding（T6）

### 7.1 三层

| 层 | 措施 | 防什么 |
|---|---|---|
| 1 | 只监听回环（非回环需 `allow_non_loopback: true`） | 局域网直连 |
| 2 | Host 校验（`127.0.0.1` / `localhost` / `::1`） | DNS rebinding |
| 3 | Origin 校验（白名单精确匹配） | 跨站写请求 |

只绑回环不够：任何网页都能向 `http://127.0.0.1:8765` 发写请求（跨域只阻止读响应，不阻止送达）。

### 7.2 CORS

```text
允许（精确匹配，不用通配符）：
  http://127.0.0.1:5173
  http://localhost:5173
  http://127.0.0.1:8765
  http://localhost:8765
响应头：回显命中来源 + Vary: Origin
不发 Access-Control-Allow-Credentials
```

### 7.3 WebSocket 的 Origin 校验

浏览器 WS 握手带 `Origin` 且**不受 CORS 限制**：恶意页面可直接连 `ws://127.0.0.1:8765/api/v1/ws` 读到全部任务日志与 diff。

必须：

1. 校验 `Origin` 白名单，否则 403 且**不升级**。
2. 校验 `Host`。
3. 显式配置 `OriginPatterns`，不依赖 `coder/websocket` 的默认行为。

### 7.4 远程 MCP 预留

| 项 | 设计 |
|---|---|
| 凭据 | `mcp_` Token，独立于 Agent Token |
| 存储 | `service_tokens`（含 `scopes`） |
| 传输 | HTTPS（必须 TLS） |
| scope | `project:read` / `task:read` / `task:write` / `task:approve` |
| 默认 | 只读 |

`task:approve` 独立成 scope：能提交不等于能批准。

## 8. 资源与滥用（T7）

| 限制 | 默认 | 超限 |
|---|---|---|
| 单任务执行上限 | 1800s | 杀进程 → failed/timeout |
| 租约 | 300s | 回收 |
| 租约清理间隔 | 30s | — |
| 取消宽限期 | 60s | 强制 cancelled + 提示未确认 |
| 心跳间隔 | 10s（≤ 租约/3） | — |
| 最大尝试 | 3（≤10） | failed |
| 审批超时 | 600s | expired → failed |
| 日志单条 | 8KB | 截断 |
| 产物 inline | 256KB | 413 |
| 产物单文件 | 16MB | 413 |
| 产物单轮累计 | 64MB | 413 |
| 产物全局 | 2GB | 503 |
| 日志上报 | 5000/分钟/execution | 429 |
| 日志保留 | 30 天 | 清理 |

**超时与租约是两件事**：租约防「Worker 死了任务卡住」，超时防「Worker 活着但跑不完」。

## 9. 审计（T8）

### 9.1 append-only 表

`audit_events` 无 UPDATE/DELETE 端点；`task_id` / `execution_id` 为裸字符串，不与任务级联删除——这是追溯的前提。

### 9.2 必记事件

| 类别 | action |
|---|---|
| 凭据 | `enrollment.created` / `enrollment.used` / `enrollment.revoked` / `agent.token.issued` / `agent.token.rotated` / `agent.disabled` / `agent.enabled` |
| 项目 | `project.created` / `project.updated` / `project.archived` / `project.verification_failed` / `project.root_change_rejected` |
| 任务 | `task.created` / `task.cancelled` / `task.approved` / `task.rejected` / `task.retried` |
| 轮次 | `execution.claimed` / `execution.started` / `execution.ended` / `execution.abandoned` / **`execution.late_report_rejected`** |
| 租约 | `lease.recovered` / `lease.force_cancelled` |
| 审批 | `approval.created` / `approval.decided` / `approval.expired` / `approval.cancelled` / **`approval.reply_unconfirmed`** |
| 安全 | `path.rejected` / `host.rejected` / `origin.rejected` / `command.denied` |

两条加粗的是本轮新增，分别对应 T9 与 T10。

## 10. 事故应对

```powershell
# 1. 控制台取消任务（最精确）
# 2. 停 Worker（先杀子进程树再释放）
Get-Process agent-worker | Stop-Process
# 3. 卡死则强杀，等租约过期回收
Stop-Process -Name agent-worker -Force
# 4. 查看改动
cd <project>; git status; git diff HEAD; git log --oneline -3
# 5. 回滚（先确认无自己的未提交改动）
git restore .; git clean -fd
# 6. 怀疑泄露：轮换 Key + 停用 Agent + 撤销未用配对凭据
```

**若取消后仍看到代码在被修改**：说明 Worker 未确认终止。查审计 `lease.force_cancelled` 与 `execution.late_report_rejected`，然后强杀 Worker 进程树。

处置优先级：取消任务 > 停 Worker > 停用 Agent > 撤销配对凭据。

## 11. 明确不做

| 不做 | 理由 | 何时需要 |
|---|---|---|
| 容器/沙箱隔离 | 与「操作真实仓库」冲突；成本高 | 跑不可信代码时 |
| 数据库加密 | 纯 Go SQLite 无成熟透明加密 | 有第二使用者时 |
| 细粒度 RBAC | 单用户 | 多人时 |
| 回环 TLS | 不需要 | 跨机/远程 MCP 时**必须** |
| 静态代码扫描 | 非本项目职责 | — |
| 逐参数命令白名单 | 维护成本 > 收益 | 出具体事故后 |
| junction TOCTOU 句柄级校验 | 见 3.5 | 多用户环境时 |

## 12. 待决策项

| # | 问题 | 影响 | 建议 |
|---|---|---|---|
| 1 | 「目录真实存在」检查在 Hub 侧保留到什么程度 | 未来多机部署时无意义 | 保留但标注为「尽力而为」 |
| 2 | 产物全局容量超限时如何处理已存在的产物 | 可能阻塞正常任务 | 告警 + 拒绝新上传，不自动删 |
| 3 | `interactive` 模式是否进 V0.1 | 未完成全链路验证 | 验证通过才进 |

**已解决（第三轮收尾）**：

| 原待决策项 | 结论 |
|---|---|
| `opencode.jsonc` 由 Hub 写还是 Worker 写 | **已定案**：Hub 提供模板内容，Worker 负责写入；Hub 不访问项目目录。见 §2.1 |
