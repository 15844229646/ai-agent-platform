// 生成 ChatGPT 审查材料（docs/chatgpt-review/）
//
// 用法（项目根目录）：
//   node scripts/build-chatgpt-review.mjs
//
// 设计原则：
//   1. 只读原始文档，绝不修改
//   2. 按原始行号机械切片，保证原文逐字保留
//   3. 每个主题文件标注来源路径 + 行范围
//   4. 冲突只标记、不统一
//   5. 不存在的主题明确写「无对应文档」，不编造

import { readFileSync, writeFileSync, mkdirSync, existsSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const repoRoot = dirname(scriptDir)
const outDir = join(repoRoot, 'docs/chatgpt-review')

mkdirSync(outDir, { recursive: true })

// ---------------- 读取与切片工具 ----------------

const cache = new Map()

function load(relPath) {
  if (cache.has(relPath)) return cache.get(relPath)
  const text = readFileSync(join(repoRoot, relPath), 'utf8')
  const lines = text.split(/\r?\n/)
  const value = { text, lines, relPath }
  cache.set(relPath, value)
  return value
}

/** 找 '## ' 与 '### ' 标题位置。
 *  关键：跳过围栏代码块内部的行，否则 Prompt 模板里的 '## 运行环境' 会被误认成标题。 */
function headings(doc) {
  const marks = []
  let inFence = false
  let fenceMarker = ''

  doc.lines.forEach((line, idx) => {
    const fence = /^\s*(```+|~~~+)/.exec(line)
    if (fence) {
      if (!inFence) {
        inFence = true
        fenceMarker = fence[1][0]
      } else if (fence[1][0] === fenceMarker) {
        inFence = false
        fenceMarker = ''
      }
      return
    }
    if (inFence) return

    const m2 = /^## (.+)$/.exec(line)
    const m3 = /^### (.+)$/.exec(line)
    if (m2) marks.push({ level: 2, title: m2[1].trim(), start: idx + 1 })
    else if (m3) marks.push({ level: 3, title: m3[1].trim(), start: idx + 1 })
  })

  return marks.map((mark, idx) => ({
    ...mark,
    end: idx < marks.length - 1 ? marks[idx + 1].start - 1 : doc.lines.length,
  }))
}

function lines(doc, start, end) {
  const from = Math.max(1, start)
  const to = Math.min(doc.lines.length, end)
  return doc.lines.slice(from - 1, to).join('\n')
}

/** 取标题以某前缀开头的所有块（含其后所有子块） */
function sectionByPrefix(relPath, prefix) {
  const doc = load(relPath)
  const marks = headings(doc)
  const hit = marks.find((mark) => mark.level === 2 && mark.title.startsWith(prefix))
  if (!hit) return null
  // 结束于下一个 level-2
  const nextLevel2 = marks.find((mark) => mark.level === 2 && mark.start > hit.start)
  return {
    doc,
    title: hit.title,
    start: hit.start,
    end: nextLevel2 ? nextLevel2.start - 1 : doc.lines.length,
    body: lines(doc, hit.start, nextLevel2 ? nextLevel2.start - 1 : doc.lines.length),
  }
}

function allLevel2(relPath) {
  const doc = load(relPath)
  return headings(doc).filter((mark) => mark.level === 2)
}

/** 取「第一个 ## 之前」的前言（文件标题 + 导语 + 修订说明） */
function preamble(relPath) {
  const doc = load(relPath)
  const marks = headings(doc)
  if (marks.length === 0) return { body: doc.text, start: 1, end: doc.lines.length }
  const end = marks[0].start - 1
  return { body: lines(doc, 1, end), start: 1, end }
}

const written = []

function writeFile(name, content) {
  writeFileSync(join(outDir, name), content, 'utf8')
  written.push({ name, chars: content.length })
  console.log(`  ${name.padEnd(34)} ${String(content.length).padStart(6)} 字符`)
}

/** 引用块：来源标注 + 原文 */
function quote(relPath, label, body) {
  return [
    `<!-- SOURCE: ${relPath} | ${label} -->`,
    `> **原文来源**：\`${relPath}\` ｜ ${label}`,
    '',
    body,
    '',
  ].join('\n')
}

// ---------------- 文件头模板 ----------------

function header(title, purpose, statusTable, sourceTable, extraNotes = []) {
  const out = []
  out.push(`# ${title}`)
  out.push('')
  out.push('> 本文件是**审查材料汇编**，内容逐字来自原始设计文档，未做改写或摘要。')
  out.push('> 汇编目的是让审查者在一个文件内读完某个主题，避免跨文件跳转。')
  out.push('')
  out.push('## 本主题的用途')
  out.push('')
  out.push(purpose)
  out.push('')
  out.push('## 三种状态的区分（务必先读）')
  out.push('')
  out.push('本项目的进度分三层，**不要混淆**：')
  out.push('')
  out.push('| 状态 | 含义 | 判断依据 |')
  out.push('|---|---|---|')
  out.push('| **设计完成** | 文档已写明方案与取舍 | `docs/` 下有对应章节 |')
  out.push('| **代码实现** | 仓库里真的有对应代码 | `internal/`、`workers/` 下有包；`go.mod` 有依赖 |')
  out.push('| **实际验证** | 在本机跑过并记录结论 | 文档中有「实测」字样并附版本号/日期 |')
  out.push('')
  out.push('一个主题可能「设计完成但代码未写」或「代码写了但未实测」，这在下面逐项标注。')
  out.push('')
  if (statusTable) {
    out.push('## 本主题的三层状态')
    out.push('')
    out.push(statusTable)
    out.push('')
  }
  if (sourceTable) {
    out.push('## 内容来源')
    out.push('')
    out.push(sourceTable)
    out.push('')
  }
  if (extraNotes.length > 0) {
    out.push(...extraNotes)
    out.push('')
  }
  out.push('---')
  out.push('')
  return out.join('\n')
}

// ============================================================
// 01 项目概述
// ============================================================

console.log('\n生成审查材料：')

{
  const body = []
  body.push(header(
    '01 · 项目概述',
    '项目要解决什么问题、明确**不做什么**、核心概念定义、以及整个平台的验收判据。审查时应先确认「目标是否合理、非目标是否被遵守」。',
    [
      '| 维度 | 状态 |',
      '|---|---|',
      '| 设计完成 | 是。`docs/project-overview.md` 完整定义了目标、非目标、核心概念 |',
      '| 代码实现 | 部分。Hub 骨架、数据库迁移、控制台骨架已存在；业务逻辑未实现 |',
      '| 实际验证 | 部分。第一阶段验收脚本通过（见 10 号文件） |',
    ].join('\n'),
    [
      '| 原始文件 | 内容 |',
      '|---|---|',
      '| `docs/project-overview.md` | 全文 |',
      '| `README.md` | 全文 |',
    ].join('\n'),
    [
      '### 已知的重复',
      '',
      '- `README.md` 的「架构一眼图」与 `docs/architecture.md` §1 的进程图内容重叠，两处都保留。',
      '- `README.md` 的「当前状态」与 `docs/development-roadmap.md` 的阶段完成度重叠，两处都保留。',
    ],
  ))
  body.push(quote('docs/project-overview.md', '全文', load('docs/project-overview.md').text))
  body.push(quote('README.md', '全文', load('README.md').text))
  writeFile('01-project-overview.md', body.join('\n'))
}

// ============================================================
// 02 总体架构
// ============================================================

{
  const doc = load('docs/architecture.md')
  const marks = allLevel2('docs/architecture.md')

  const body = []
  body.push(header(
    '02 · 总体架构',
    '进程边界、Hub 内部分层、任务状态机、领取事务与并发、WebSocket 一致性、故障处理矩阵。这是**最需要审查**的文件，包含两段完整伪代码。',
    [
      '| 维度 | 状态 |',
      '|---|---|',
      '| 设计完成 | 是。含完整状态转换表、领取事务伪代码、WS 快照一致性与并发证明 |',
      '| 代码实现 | 部分。`internal/{config,database,event,httpapi,security,task}` 存在；`execution`/`approval`/`artifact`/`project`/`agent` 包**不存在** |',
      '| 实际验证 | 部分。状态机转换表、事件总线、迁移有单测；领取事务、租约清理、WS **未实现也未验证** |',
    ].join('\n'),
    [
      '| 原始文件 | 章节 |',
      '|---|---|',
      ...marks.map((mark) => `| \`docs/architecture.md\` | § ${mark.title} |`),
    ].join('\n'),
    [
      '### 审查重点提示',
      '',
      '1. **§5.1 领取事务**：全系统最复杂的事务，涉及「按模型能力预过滤」而非「先领再回滚」的取舍。重点看是否存在竞态。',
      '2. **§6.2 WebSocket 快照**：`seq` 必须在事务 Commit **之后**分配，否则「先取 watermark 再读库」的推理失效。这是最容易写错的地方。',
      '3. **§4.4 五条不变式**：特别是第 2 条「`claimed`/`running`/`waiting_approval` ⟺ 存在 active execution」。若实现时漏掉「进 review 前必须结束 execution」，任务会被重复派发。',
    ],
  ))

  // 原文前言（文件标题 + 导语 + 修订说明），属正式内容必须保留
  {
    const pre = preamble('docs/architecture.md')
    if (pre.body.trim() !== '') {
      body.push(quote('docs/architecture.md', `文件前言（原文 L${pre.start}–L${pre.end}）`, pre.body))
    }
  }

  // 逐个 level-2 章节引用，保持完整
  for (const mark of marks) {
    const next = marks.find((item) => item.start > mark.start)
    const end = next ? next.start - 1 : doc.lines.length
    body.push(quote('docs/architecture.md', `§ ${mark.title}（原文 L${mark.start}–L${end}）`,
      lines(doc, mark.start, end)))
  }

  writeFile('02-architecture.md', body.join('\n'))
}

// ============================================================
// 03 数据库
// ============================================================

{
  const doc = load('docs/database-design.md')
  const marks = allLevel2('docs/database-design.md')

  const body = []
  body.push(header(
    '03 · 数据库设计',
    '表结构、索引、外键级联规则、迁移策略、以及增量查询的一致性语义。核心是 `task_executions` 表——它把「一次执行」从「一个任务」中剥离出来。',
    [
      '| 维度 | 状态 |',
      '|---|---|',
      '| 设计完成 | 是。14 张表、索引、级联规则、迁移清单全部定义 |',
      '| 代码实现 | **否**。实际只有 `00001_init.sql` + `00002_settings_seed.sql`，**与本文件描述的结构不一致**（见下方冲突 1） |',
      '| 实际验证 | 部分。现有迁移的外键与 CHECK 约束有单测；`task_executions` 等表**完全未落地** |',
    ].join('\n'),
    [
      '| 原始文件 | 章节 |',
      '|---|---|',
      ...marks.map((mark) => `| \`docs/database-design.md\` | § ${mark.title} |`),
    ].join('\n'),
    [
      '### ⚠️ 已知冲突 1：设计与现有迁移不一致',
      '',
      '本文件描述的是**目标结构**（含 `task_executions`、`execution_id` 外键、删除 `tasks.claim_token`）。',
      '但仓库里实际的 `database/migrations/00001_init.sql` 仍是**旧结构**：',
      '',
      '```text',
      '实际迁移中存在（设计已要求删除）：',
      '  tasks.claim_token          (L61)',
      '  tasks.lease_expires_at     (L64)',
      '  ix_tasks_lease             (L74)',
      '',
      '实际迁移中不存在（设计已要求新增）：',
      '  task_executions 表',
      '  task_steps.execution_id / task_logs.execution_id / ...',
      '```',
      '',
      '**这不是笔误，而是刻意的**：本轮只改设计文档，代码与迁移等审查通过后再动。',
      '审查时请按「设计 vs 待实现」来理解，不要认为迁移已经正确。',
      '具体处理方式见本文件 §4.2「关于重写 `00001_init.sql`」的原文说明。',
    ],
  ))

  {
    const pre = preamble('docs/database-design.md')
    if (pre.body.trim() !== '') {
      body.push(quote('docs/database-design.md', `文件前言（原文 L${pre.start}–L${pre.end}）`, pre.body))
    }
  }

  for (const mark of marks) {
    const next = marks.find((item) => item.start > mark.start)
    const end = next ? next.start - 1 : doc.lines.length
    body.push(quote('docs/database-design.md', `§ ${mark.title}（原文 L${mark.start}–L${end}）`,
      lines(doc, mark.start, end)))
  }

  writeFile('03-database.md', body.join('\n'))
}

// ============================================================
// 04 Hub HTTP API
// ============================================================

{
  const doc = load('docs/api-design.md')
  const marks = allLevel2('docs/api-design.md')

  const body = []
  body.push(header(
    '04 · Hub HTTP API',
    '全部接口契约：鉴权分类、错误码、分页与增量游标、Worker 端点、Agent 管理、Dashboard、审计。',
    [
      '| 维度 | 状态 |',
      '|---|---|',
      '| 设计完成 | 是。9 章，覆盖全部端点、错误码、请求/响应样例 |',
      '| 代码实现 | **否**。`internal/httpapi` 仅实现 `/healthz`、`/readyz`、`/api/v1/system/info`；其余端点统一返回 501 |',
      '| 实际验证 | 部分。健康检查、Host/Origin 守卫、CORS 已实测；业务端点未实现 |',
    ].join('\n'),
    [
      '| 原始文件 | 章节 |',
      '|---|---|',
      ...marks.map((mark) => `| \`docs/api-design.md\` | § ${mark.title} |`),
    ].join('\n'),
    [
      '### ⚠️ 已知冲突 2：文档声称「已废弃」的路径与已实现代码的关系',
      '',
      '- 本文件**废弃**了 `POST /tasks/{id}/approve` 与 `/reject`，改为 `/review/approve`、`/review/reject`。',
      '- 但控制台代码（`apps/web/src/api/endpoints.ts`）仍调用旧路径。',
      '- 由于旧路径在 Hub 侧本就返回 501（未实现），当前不会产生运行时错误，但**接口约定已变更**。',
      '',
      '审查时请以本文件为权威，视控制台代码为「待同步」。',
    ],
  ))

  {
    const pre = preamble('docs/api-design.md')
    if (pre.body.trim() !== '') {
      body.push(quote('docs/api-design.md', `文件前言（原文 L${pre.start}–L${pre.end}）`, pre.body))
    }
  }

  for (const mark of marks) {
    const next = marks.find((item) => item.start > mark.start)
    const end = next ? next.start - 1 : doc.lines.length
    body.push(quote('docs/api-design.md', `§ ${mark.title}（原文 L${mark.start}–L${end}）`,
      lines(doc, mark.start, end)))
  }

  writeFile('04-hub-api.md', body.join('\n'))
}

// ============================================================
// 05 Windows Worker
// ============================================================

{
  const doc = load('docs/agent-design.md')
  const all = headings(doc)
  const prefixes = ['1.', '2.', '3.', '4.', '6.', '7.', '10.', '11.', '12.', '13.']

  const picked = []
  for (const prefix of prefixes) {
    const hit = all.find((mark) => mark.level === 2 && mark.title.startsWith(prefix))
    if (hit) {
      const next = all.find((mark) => mark.level === 2 && mark.start > hit.start)
      picked.push({ ...hit, end: next ? next.start - 1 : doc.lines.length })
    }
  }

  const body = []
  body.push(header(
    '05 · Windows Worker',
    'Worker 进程本身：职责边界、进程模型、配置、启动自检、执行流程、路径与 Git 验证、取消与进程树终止、迟到上报处置、失败重试。',
    [
      '| 维度 | 状态 |',
      '|---|---|',
      '| 设计完成 | 是 |',
      '| 代码实现 | **否**。`workers/windows/main.go` 只有启动自检骨架（`opencode --version` / `models`），无配对、无心跳、无领取、无执行 |',
      '| 实际验证 | 部分。`opencode models` 冷启动、`filepath.Rel`、worktree 判定已实测；进程树终止**未验证** |',
    ].join('\n'),
    [
      '| 原始文件 | 章节 |',
      '|---|---|',
      ...picked.map((mark) => `| \`docs/agent-design.md\` | § ${mark.title} |`),
    ].join('\n'),
    [
      '### 拆分说明',
      '',
      '- 本文件与 `06-opencode-agent.md` **来自同一份原始文档** `docs/agent-design.md`。',
      '- 本文件收录「Worker 进程自身」相关章节；OpenCode 集成部分见 06。',
      '- 原文档 §5（调用方式）与 §9（命令管控）虽与 Worker 行为相关，但主题属 OpenCode 集成，故放入 06。',
    ],
  ))

  // 前言同属正式内容，放入 05（Worker 是主部分）
  {
    const pre = preamble('docs/agent-design.md')
    if (pre.body.trim() !== '') {
      body.push(quote('docs/agent-design.md', `文件前言（原文 L${pre.start}–L${pre.end}）`, pre.body))
    }
  }

  for (const mark of picked) {
    body.push(quote('docs/agent-design.md', `§ ${mark.title}（原文 L${mark.start}–L${mark.end}）`,
      lines(doc, mark.start, mark.end)))
  }

  writeFile('05-windows-worker.md', body.join('\n'))
}

// ============================================================
// 06 OpenCode Agent
// ============================================================

{
  const doc = load('docs/agent-design.md')
  const all = headings(doc)
  const prefixes = ['5.', '8.', '9.', '14.']

  const picked = []
  for (const prefix of prefixes) {
    const hit = all.find((mark) => mark.level === 2 && mark.title.startsWith(prefix))
    if (hit) {
      const next = all.find((mark) => mark.level === 2 && mark.start > hit.start)
      picked.push({ ...hit, end: next ? next.start - 1 : doc.lines.length })
    }
  }

  const body = []
  body.push(header(
    '06 · OpenCode / Agent 集成',
    '与 OpenCode CLI 的集成：调用方式、事件流解析、Prompt 组装、两种执行模式、权限与审批、以及全部实测结论。**实测量很大，是本项目最可信的部分**。',
    [
      '| 维度 | 状态 |',
      '|---|---|',
      '| 设计完成 | 是 |',
      '| 代码实现 | **否**。无 `internal/opencode` 包；Worker 只调了 `opencode --version` / `models` |',
      '| 实际验证 | **是（部分）**。§14 记录了 5 项已实测结论（含版本号与日期）与 7 项待验证项 |',
    ].join('\n'),
    [
      '| 原始文件 | 章节 |',
      '|---|---|',
      ...picked.map((mark) => `| \`docs/agent-design.md\` | § ${mark.title} |`),
    ].join('\n'),
    [
      '### 这篇为什么重要',
      '',
      '文档中多处结论来自**真实执行**而非推断，例如：',
      '',
      '- 非交互 `opencode run` 下 `ask` 会被自动拒绝且会话继续（推翻了原设计的「审批」方案）',
      '- `opencode serve` 用 HTTP Basic（用户名固定 `opencode`），Bearer 无效',
      '- worktree 的 `.git` 是**文件**不是目录',
      '- `filepath.Rel` 能正确识别 `D:\\.AcmpJobX` 为逃逸',
      '',
      '审查时请重点核对 §14.6「仍需验证」的 7 项——它们是进入实现阶段前的阻塞条件。',
    ],
  ))

  for (const mark of picked) {
    body.push(quote('docs/agent-design.md', `§ ${mark.title}（原文 L${mark.start}–§ ${mark.end}）`,
      lines(doc, mark.start, mark.end)))
  }

  writeFile('06-opencode-agent.md', body.join('\n'))
}

// ============================================================
// 07 MCP 集成
// ============================================================

{
  const body = []
  body.push(header(
    '07 · MCP 集成',
    'MCP Server 的工具映射、认证预留、以及与 ChatGPT 人工桥接的关系。',
    [
      '| 维度 | 状态 |',
      '|---|---|',
      '| 设计完成 | 是（但仅到「预留」程度） |',
      '| 代码实现 | **否**。`go.mod` 中**没有** `modelcontextprotocol/go-sdk`（AGENTS.md 声称 v1.9.1） |',
      '| 实际验证 | **否**。完全没有验证过 |',
    ].join('\n'),
    [
      '| 原始文件 | 位置 |',
      '|---|---|',
      '| `docs/api-design.md` | §8 MCP（第五阶段） |',
      '| `docs/security-design.md` | §7.4 远程 MCP 的预留认证 |',
      '| `docs/adr/0008-manual-bridge-before-mcp.md` | 全文（为什么先人工桥接） |',
    ].join('\n'),
    [
      '### ⚠️ 已知冲突 3：AGENTS.md 声明的依赖未落地',
      '',
      '`AGENTS.md` 技术栈表写着 MCP Server 用 `github.com/modelcontextprotocol/go-sdk` v1.9.1，',
      '但 `go.mod` 的 require 里**没有这个依赖**。',
      '',
      '当前状态：设计已定、依赖未引入、代码未写。这属于第五阶段内容，不算遗漏，但审查时不要误以为已集成。',
      '',
      '### 一个必须澄清的事实',
      '',
      '- MCP 在 V0.1 **不实现**，只是预留接口与表结构（`service_tokens`）。',
      '- ChatGPT 网页端能否直连本地 MCP 取决于账号能力，**未定**（见 ADR-0008）。',
      '- 因此当前 ChatGPT 只能通过读取 Gitee 上的文档来了解项目，不能操作项目。',
    ],
  ))

  const apiDoc = load('docs/api-design.md')
  const apiMarks = headings(apiDoc)
  const mcpHit = apiMarks.find((mark) => mark.level === 2 && mark.title.startsWith('8.'))
  if (mcpHit) {
    const next = apiMarks.find((mark) => mark.level === 2 && mark.start > mcpHit.start)
    const end = next ? next.start - 1 : apiDoc.lines.length
    body.push(quote('docs/api-design.md', `§ ${mcpHit.title}（原文 L${mcpHit.start}–${end}）`,
      lines(apiDoc, mcpHit.start, end)))
  }

  const secDoc = load('docs/security-design.md')
  let s74 = null
  let e74 = null
  secDoc.lines.forEach((line, idx) => {
    if (/^### 7\.4/.test(line)) s74 = idx + 1
    else if (s74 !== null && e74 === null && /^## /.test(line)) e74 = idx
  })
  if (s74 !== null) {
    if (e74 === null) e74 = secDoc.lines.length
    body.push(quote('docs/security-design.md', `§ 7.4 远程 MCP 的预留认证（原文 L${s74}–${e74}）`,
      lines(secDoc, s74, e74)))
  }

  body.push(quote('docs/adr/0008-manual-bridge-before-mcp.md', '全文',
    load('docs/adr/0008-manual-bridge-before-mcp.md').text))

  writeFile('07-mcp-integration.md', body.join('\n'))
}

// ============================================================
// 08 安全
// ============================================================

{
  const doc = load('docs/security-design.md')
  const marks = allLevel2('docs/security-design.md')

  const body = []
  body.push(header(
    '08 · 安全设计',
    '威胁模型（含 T9/T10 两个新增威胁）、路径校验、Worker 认证、命令管控、审批送达、网络防护、审计。**审查重点**：审批是否真的能送达 OpenCode。',
    [
      '| 维度 | 状态 |',
      '|---|---|',
      '| 设计完成 | 是。12 章，含 10 类威胁、路径攻击面矩阵、审批状态机 |',
      '| 代码实现 | 部分。`internal/security` 已实现路径校验、Token 哈希、脱敏、Host/Origin 守卫；审批、审计**未实现** |',
      '| 实际验证 | 部分。路径白名单、Host/Origin、DNS rebinding 防护已实测；审批送达链**未验证** |',
    ].join('\n'),
    [
      '| 原始文件 | 章节 |',
      '|---|---|',
      ...marks.map((mark) => `| \`docs/security-design.md\` | § ${mark.title} |`),
    ].join('\n'),
    [
      '### ⚠️ 已知冲突 4：`opencode.jsonc` 由谁写入',
      '',
      '`docs/agent-design.md` §9.4 写「由 Hub 初始化项目时写入 `opencode.jsonc`」，',
      '但 `docs/security-design.md` §2.1 把这一点列为**待决策的越界矛盾**（Hub 承诺不碰项目目录）。',
      '',
      '两份文档**同时存在且不一致**，本项目未擅自统一。',
      '建议审查时明确：方案 A（Hub 返回模板，Worker 写）还是方案 B（Hub 直接写）。',
      '',
      '### 审查重点',
      '',
      '1. §3.5「TOCTOU 残余风险」——项目**主动接受**了这个风险，审查时请判断这个接受是否合理。',
      '2. §5.4「审批必须真正送达」——`decided_at` / `delivered_at` / `reply_confirmed_at` 三段证据链是否足够。',
      '3. §12「待决策项」——4 项已知矛盾，是审查的优先目标。',
    ],
  ))

  {
    const pre = preamble('docs/security-design.md')
    if (pre.body.trim() !== '') {
      body.push(quote('docs/security-design.md', `文件前言（原文 L${pre.start}–L${pre.end}）`, pre.body))
    }
  }

  for (const mark of marks) {
    const next = marks.find((item) => item.start > mark.start)
    const end = next ? next.start - 1 : doc.lines.length
    body.push(quote('docs/security-design.md', `§ ${mark.title}（原文 L${mark.start}–${end}）`,
      lines(doc, mark.start, end)))
  }

  writeFile('08-security.md', body.join('\n'))
}

// ============================================================
// 09 部署与运维
// ============================================================

{
  const body = []
  body.push(header(
    '09 · 部署与运维',
    '本项目的「部署」含义，以及现有的启动脚本、配置模板、资源限制。',
    [
      '| 维度 | 状态 |',
      '|---|---|',
      '| 设计完成 | 部分。没有独立的部署文档，相关内容分散在多处 |',
      '| 代码实现 | 是（最小可用）。`scripts/` 下有启动与验收脚本 |',
      '| 实际验证 | 是。Hub 可启动、健康检查通过、迁移可执行、前端可构建 |',
    ].join('\n'),
    [
      '| 原始文件 | 位置 |',
      '|---|---|',
      '| `README.md` | § 快速开始、§ 重要提示 |',
      '| `docs/architecture.md` | §9 配置与运行形态 |',
      '| `docs/security-design.md` | §8 资源与滥用、§10 事故应对 |',
      '| `docs/development-roadmap.md` | 第一阶段验收命令 |',
      '| `configs/hub.example.json` | 配置模板（原文） |',
      '| `workers/windows/worker.example.json` | 配置模板（原文） |',
    ].join('\n'),
    [
      '### 事实前提（请先确认）',
      '',
      '- 本项目为 **Local First**，只运行在本机 Windows，**不部署到服务器**。',
      '- 「部署」= 本机构建 + 本机启动两个进程（Hub + Worker）。',
      '- **没有** Dockerfile、systemd 单元、K8s 清单、CI/CD 流水线、反向代理、TLS（回环不需要）。',
      '- 这不是遗漏，是 ADR-0001 的明确取舍。',
    ],
  ))

  const readmeDoc = load('README.md')
  const readmeMarks = headings(readmeDoc).filter((mark) => mark.level === 2)
  for (const mark of readmeMarks) {
    if (mark.title.includes('快速开始') || mark.title.includes('重要提示') || mark.title.includes('文档公开镜像')) {
      const next = readmeMarks.find((item) => item.start > mark.start)
      const end = next ? next.start - 1 : readmeDoc.lines.length
      body.push(quote('README.md', `§ ${mark.title}（原文 L${mark.start}–${end}）`,
        lines(readmeDoc, mark.start, end)))
    }
  }

  const archDoc = load('docs/architecture.md')
  const archMarks = headings(archDoc).filter((mark) => mark.level === 2)
  const runtime = archMarks.find((mark) => mark.title.startsWith('9.'))
  if (runtime) {
    const next = archMarks.find((item) => item.start > runtime.start)
    body.push(quote('docs/architecture.md', `§ ${runtime.title}（原文 L${runtime.start}–${next ? next.start - 1 : archDoc.lines.length}）`,
      lines(archDoc, runtime.start, next ? next.start - 1 : archDoc.lines.length)))
  }

  const secDoc = load('docs/security-design.md')
  const secMarks = headings(secDoc).filter((mark) => mark.level === 2)
  for (const prefix of ['8.', '10.']) {
    const hit = secMarks.find((mark) => mark.title.startsWith(prefix))
    if (hit) {
      const next = secMarks.find((item) => item.start > hit.start)
      body.push(quote('docs/security-design.md', `§ ${hit.title}（原文 L${hit.start}–${next ? next.start - 1 : secDoc.lines.length}）`,
        lines(secDoc, hit.start, next ? next.start - 1 : secDoc.lines.length)))
    }
  }

  // 配置模板原文
  body.push('## 配置模板原文')
  body.push('')
  body.push('以下为仓库中的实际配置模板（`configs/hub.example.json` / `workers/windows/worker.example.json`）。')
  body.push('真实配置不入库，因此这里没有敏感信息。')
  body.push('')
  body.push('```json')
  body.push('# configs/hub.example.json')
  body.push(readFileSync(join(repoRoot, 'configs/hub.example.json'), 'utf8').trim())
  body.push('```')
  body.push('')
  body.push('```json')
  body.push('# workers/windows/worker.example.json')
  body.push(readFileSync(join(repoRoot, 'workers/windows/worker.example.json'), 'utf8').trim())
  body.push('```')
  body.push('')

  writeFile('09-deployment.md', body.join('\n'))
}

// ============================================================
// 10 路线图与测试
// ============================================================

{
  const doc = load('docs/development-roadmap.md')
  const marks = allLevel2('docs/development-roadmap.md')

  const body = []
  body.push(header(
    '10 · 路线图与测试',
    '六个阶段的划分与验收标准、当前实现进度、以及必须实测才能进入下一阶段的事项。审查时用它判断「现在的进度是否与文档一致」。',
    [
      '| 维度 | 状态 |',
      '|---|---|',
      '| 设计完成 | 是。六阶段 + 验收命令 + 遗留问题表 |',
      '| 代码实现 | 仅第一阶段完成。第二至第六阶段未开始 |',
      '| 实际验证 | 第一阶段验收脚本通过；其余阶段无验证 |',
    ].join('\n'),
    [
      '| 原始文件 | 章节 |',
      '|---|---|',
      ...marks.map((mark) => `| \`docs/development-roadmap.md\` | ${mark.title} |`),
    ].join('\n'),
    [
      '### 当前实际进度（按代码核对，不是照抄文档）',
      '',
      '| 阶段 | 文档状态 | 代码状态 | 差距 |',
      '|---|---|---|---|',
      '| 一、项目初始化 | 已完成 | 已完成 | 一致 |',
      '| 二、Hub 核心功能 | 未开始 | **未开始** | 迁移仍为旧结构，见 03 号文件冲突 1 |',
      '| 三、Windows Worker | 未开始 | 仅自检骨架 | 无配对、无领取、无执行 |',
      '| 四、Web 控制台 | 未开始 | 六页面骨架（全部 501 降级） | 接口未实现，页面显示「未实现」 |',
      '| 五、MCP | 未开始 | 无 | 依赖未引入 |',
      '| 六、整体联调 | 未开始 | 无 | — |',
      '',
      '### 进入实现前的阻塞项（来自文档，未验证）',
      '',
      '1. 进程树终止是否留孤儿（Job Object vs taskkill）',
      '2. `opencode serve` 全链路（含权限事件 → reply）',
      '3. 长任务 stdout 是否流式',
      '4. serve 的项目目录绑定方式',
      '5. permission 事件里如何取 `external_request_id`',
    ],
  ))

  {
    const pre = preamble('docs/development-roadmap.md')
    if (pre.body.trim() !== '') {
      body.push(quote('docs/development-roadmap.md', `文件前言（原文 L${pre.start}–L${pre.end}）`, pre.body))
    }
  }

  for (const mark of marks) {
    const next = marks.find((item) => item.start > mark.start)
    const end = next ? next.start - 1 : doc.lines.length
    body.push(quote('docs/development-roadmap.md', `§ ${mark.title}（原文 L${mark.start}–${end}）`,
      lines(doc, mark.start, end)))
  }

  writeFile('10-roadmap-and-testing.md', body.join('\n'))
}

// ============================================================
// 11 ADR 汇编
// ============================================================

{
  const adrFiles = [
    'docs/adr/README.md',
    'docs/adr/0001-local-first-single-machine.md',
    'docs/adr/0002-hub-worker-process-split.md',
    'docs/adr/0003-go-chi-sqlite.md',
    'docs/adr/0004-opencode-as-execution-engine.md',
    'docs/adr/0005-task-lease-and-atomic-claim.md',
    'docs/adr/0006-vue3-arco-admin-ui.md',
    'docs/adr/0007-polling-over-message-queue.md',
    'docs/adr/0008-manual-bridge-before-mcp.md',
    'docs/adr/0009-enrollment-and-dual-execution-mode.md',
    'docs/adr/0010-claim-token-plaintext.md',
    'docs/adr/0011-execution-scoped-lease.md',
  ]

  const statusRows = [
    '| ADR | 标题 | 状态 |',
    '|---|---|---|',
    '| 0001 | 本地单机优先，不做分布式 | 已接受 |',
    '| 0002 | Hub 与 Worker 进程分离 | 已接受 |',
    '| 0003 | 后端 Go + Chi + SQLite | 已接受 |',
    '| 0004 | OpenCode 作为唯一执行引擎 | 已接受 |',
    '| 0005 | 租约 + 原子领取 | 已接受（细节由 0011 更新） |',
    '| 0006 | 前端 Vue 3 + Arco | 已接受 |',
    '| 0007 | 轮询而非消息队列 | 已接受 |',
    '| 0008 | 人工桥接，MCP 后置 | 已接受 |',
    '| 0009 | 配对凭据 + 双执行模式 | 已接受 |',
    '| 0010 | claim_token 明文入库 | **已废弃**（由 0011 取代） |',
    '| 0011 | execution_id + 只存哈希 | 已接受 |',
  ].join('\n')

  const body = []
  body.push(header(
    '11 · 架构决策记录（ADR）',
    '每个关键技术决策的**原因、被否决的方案、后果**。审查时如果想问「为什么不用 X」，先看这里——大概率已经论证过。',
    statusRows,
    [
      '| 原始文件 | 说明 |',
      '|---|---|',
      '| `docs/adr/README.md` | ADR 索引与新增规则 |',
      '| `docs/adr/0001` ~ `0011` | 11 份决策记录，全文收录 |',
    ].join('\n'),
    [
      '### 关于被废弃的 ADR-0010',
      '',
      'ADR-0010 决定「`claim_token` 明文入库」，**已被 ADR-0011 废弃**。',
      '但它**刻意保留原文**：它的推理是正确的，错的是它默认的表结构。',
      '保留推理过程比保留结论更有价值，审查时请对照两份文档一起看。',
      '',
      '### ADR-0005 的特殊状态',
      '',
      'ADR-0005 的结论（租约 + 原子领取）仍有效，但「租约字段存在 tasks 表上」这个实现细节',
      '已被 ADR-0011 改为存在 `task_executions` 表上。阅读时以 0011 为准。',
    ],
  ))

  for (const rel of adrFiles) {
    body.push(quote(rel, '全文', load(rel).text))
  }

  writeFile('11-adr.md', body.join('\n'))
}

// ============================================================
// 12 开发规则
// ============================================================

{
  const body = []
  body.push(header(
    '12 · 开发规则（AGENTS.md）',
    '项目的执行纪律：编码约定、禁止事项、文档权威链、每阶段标准动作。',
    [
      '| 维度 | 状态 |',
      '|---|---|',
      '| 设计完成 | 是 |',
      '| 代码实现 | 不适用（这是规则文件） |',
      '| 实际验证 | 不适用 |',
    ].join('\n'),
    '| 原始文件 | 内容 |\n|---|---|\n| `AGENTS.md` | 全文 |',
    [
      '### 与审查相关的要点',
      '',
      '- AGENTS.md 自称「执行纪律」，`docs/` 是「设计权威」；两者冲突时以 docs 为准。',
      '- §6 列了 12 条禁止事项，其中第 9 条「禁止存任何凭据明文」是 ADR-0011 的落地约束。',
      '- §10 是文档公开同步规则（与本审查材料直接相关）。',
    ],
  ))
  body.push(quote('AGENTS.md', '全文', load('AGENTS.md').text))
  writeFile('12-development-rules.md', body.join('\n'))
}

// ============================================================
// 13 冲突与待决策汇总
// ============================================================

{
  const body = []
  body.push('# 13 · 冲突与待决策汇总')
  body.push('')
  body.push('> 本文件**不包含新的设计内容**，只把散落在各文档中的冲突与待决策项集中列出，便于审查。')
  body.push('> 原始冲突的详细说明仍在各自文档中，这里只做索引与标记。')
  body.push('')
  body.push('## A. 设计与代码实现不一致（4 处，均为刻意）')
  body.push('')
  body.push('本轮只改设计文档，代码与迁移等审查通过后再动。以下不一致是**预期状态**，不是疏漏。')
  body.push('')
  body.push('| # | 文档说 | 代码实际 | 位置 | 处理方式 |')
  body.push('|---|---|---|---|---|')
  body.push('| 1 | 表结构含 `task_executions`，删除 `tasks.claim_token` | 迁移仍是旧结构 | `database/migrations/00001_init.sql` L61/L64/L74 | 审查通过后重写迁移 |')
  body.push('| 2 | 验收用 `/review/approve`、`/review/reject` | 前端仍调 `/approve`、`/reject` | `apps/web/src/api/endpoints.ts` | 第四阶段同步 |')
  body.push('| 3 | MCP 用 `modelcontextprotocol/go-sdk` v1.9.1 | `go.mod` 无此依赖 | `go.mod` | 第五阶段引入 |')
  body.push('| 4 | Worker 有配对/心跳/领取/执行 | 仅有启动自检 | `workers/windows/main.go` | 第三阶段实现 |')
  body.push('')
  body.push('## B. 文档之间的冲突（1 处，未擅自统一）')
  body.push('')
  body.push('| # | 冲突内容 | 文档 A | 文档 B |')
  body.push('|---|---|---|---|')
  body.push('| 1 | `opencode.jsonc` 由谁写入项目目录 | `docs/agent-design.md` §9.4：由 Hub 初始化时写入 | `docs/security-design.md` §2.1：列为「Hub 不碰项目目录」的越界矛盾，待决策 |')
  body.push('')
  body.push('两份文档同时存在且不一致。审查建议：明确选 A（Hub 返回模板、Worker 写）还是 B（Hub 直接写）。')
  body.push('')
  body.push('## C. 文档内部的待决策项')
  body.push('')
  body.push('### C.1 `docs/security-design.md` §12 待决策项（4 项）')
  body.push('')
  body.push('1. `opencode.jsonc` 由 Hub 写还是 Worker 写')
  body.push('2. 「目录真实存在」检查在 Hub 侧保留到什么程度')
  body.push('3. 产物全局容量超限时如何处理已存在的产物')
  body.push('4. `interactive` 模式是否进 V0.1')
  body.push('')
  body.push('### C.2 `docs/agent-design.md` §14.6 待验证事项（7 项，阻塞实现）')
  body.push('')
  body.push('1. 进程树终止是否留孤儿（Job Object vs taskkill）')
  body.push('2. `opencode serve` 全链路（serve → session → prompt → 捕获 permission → reply `once`）')
  body.push('3. 长任务 stdout 是否流式')
  body.push('4. 是否需要 `--standalone`')
  body.push('5. `opencode serve` 的项目目录绑定方式')
  body.push('6. permission 事件里如何取 `external_request_id`')
  body.push('7. `opencode.jsonc` 的写入时机（与 B 项冲突相关）')
  body.push('')
  body.push('### C.3 `docs/development-roadmap.md` 遗留问题（14 项）')
  body.push('')
  body.push('详见该文档末尾「遗留问题与待决策」表。其中 1–5 项与 C.2 重叠。')
  body.push('')
  body.push('## D. 被主动接受的风险（不是缺陷）')
  body.push('')
  body.push('| 风险 | 位置 | 为什么接受 |')
  body.push('|---|---|---|')
  body.push('| junction / symlink TOCTOU 窗口 | `docs/security-design.md` §3.5 | 能利用该窗口的攻击者已拥有同权限，防护无意义 |')
  body.push('| 分页非一致性快照 | `docs/database-design.md` §7.3 | 靠 WS 事件与重连快照补齐 |')
  body.push('| 事件不持久化 | `docs/architecture.md` §6.5 | 事件是收敛手段，事实在数据库 |')
  body.push('| 无容器隔离 | `docs/security-design.md` §11 | 与「操作真实仓库」目标冲突 |')
  body.push('')
  body.push('## E. 已确认且无需审查的部分')
  body.push('')
  body.push('以下结论来自实测，有版本号与日期，可直接采信：')
  body.push('')
  body.push('| 结论 | 出处 |')
  body.push('|---|---|')
  body.push('| 非交互 `run` 下 `ask` 自动拒绝且会话继续 | `docs/agent-design.md` §14.2（v2.2.5, 2026-12-08） |')
  body.push('| `opencode serve` 用 Basic Auth，用户名固定 `opencode` | §14.3 |')
  body.push('| worktree 的 `.git` 是文件 | §14.4 |')
  body.push('| `filepath.Rel` 能识别相似前缀逃逸 | §14.5 |')
  body.push('| `opencode models` 冷启动返回不完整 | §14.1 |')
  body.push('')
  writeFile('13-conflicts-and-open-questions.md', body.join('\n'))
}

// ============================================================
// README（目录说明）
// ============================================================

{
  const body = []
  body.push('# ChatGPT 审查材料说明')
  body.push('')
  body.push('本目录是为 ChatGPT 架构审查准备的材料，内容**逐字来自**项目的原始设计文档，未做改写或摘要。')
  body.push('')
  body.push('## 文件说明')
  body.push('')
  body.push('| 文件 | 内容 | 对应原始文档 |')
  body.push('|---|---|---|')
  body.push('| `01-project-overview.md` | 项目定位、目标、非目标、核心概念 | `docs/project-overview.md`、`README.md` |')
  body.push('| `02-architecture.md` | 进程边界、状态机、事务并发、WS 一致性 | `docs/architecture.md` |')
  body.push('| `03-database.md` | 表结构、索引、迁移、一致性 | `docs/database-design.md` |')
  body.push('| `04-hub-api.md` | 全部接口契约与错误码 | `docs/api-design.md` |')
  body.push('| `05-windows-worker.md` | Worker 进程本身 | `docs/agent-design.md`（部分） |')
  body.push('| `06-opencode-agent.md` | OpenCode 集成与实测结论 | `docs/agent-design.md`（部分） |')
  body.push('| `07-mcp-integration.md` | MCP 预留设计 | `docs/api-design.md` §8、`docs/security-design.md` §7.4、ADR-0008 |')
  body.push('| `08-security.md` | 威胁模型与安全机制 | `docs/security-design.md` |')
  body.push('| `09-deployment.md` | 部署形态、配置模板 | `README.md`、`docs/architecture.md` §9 等 |')
  body.push('| `10-roadmap-and-testing.md` | 阶段划分与验收标准 | `docs/development-roadmap.md` |')
  body.push('| `11-adr.md` | 全部架构决策记录 | `docs/adr/0001` ~ `0011` |')
  body.push('| `12-development-rules.md` | 开发纪律 | `AGENTS.md` |')
  body.push('| `13-conflicts-and-open-questions.md` | 冲突与待决策汇总 | 汇编（无新内容） |')
  body.push('')
  body.push('## 阅读顺序建议')
  body.push('')
  body.push('1. 先读 `13-conflicts-and-open-questions.md` — 了解已知问题，避免把刻意的不一致当成 bug。')
  body.push('2. 再读 `01-project-overview.md` — 确认目标与非目标。')
  body.push('3. 重点读 `02-architecture.md` 与 `08-security.md` — 这两份含最多需要判断的取舍。')
  body.push('4. `03` / `04` 按需查阅细节。')
  body.push('5. `11-adr.md` 用于回答「为什么不用 X」。')
  body.push('')
  body.push('## 三种状态的区分')
  body.push('')
  body.push('每个文件开头都有状态表，区分：')
  body.push('')
  body.push('- **设计完成**：文档写了方案')
  body.push('- **代码实现**：仓库里真有代码')
  body.push('- **实际验证**：本机跑过并记录结论')
  body.push('')
  body.push('三者不等价。例如数据库设计「已完成设计」，但「代码实现」为否——迁移仍是旧结构。')
  body.push('')
  body.push('## 与原始文档的关系')
  body.push('')
  body.push('本目录是**汇编**，不是替代品。原始文档在 `docs/` 下，内容完全一致。')
  body.push('如果发现本目录与原始文档不一致，**以原始文档为准**，并视为汇编 bug。')
  body.push('')
  writeFile('README.md', body.join('\n'))
}

// ---------------- 汇总 ----------------
const total = written.reduce((sum, item) => sum + item.chars, 0)
console.log(`\n共生成 ${written.length} 份文件，合计 ${total} 字符`)
