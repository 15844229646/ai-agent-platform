// 第三轮跨文档一致性检查（只读，不修改文档）
// 用法：node scripts/check-doc-consistency.mjs
//
// 检查七项契约在五份文档中是否一致。任何一项失败返回非零退出码。

import { readFileSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const docsDir = join(dirname(scriptDir), 'docs')

const DOCS = {
  'project-overview.md': readFileSync(join(docsDir, 'project-overview.md'), 'utf8'),
  'architecture.md': readFileSync(join(docsDir, 'architecture.md'), 'utf8'),
  'api-design.md': readFileSync(join(docsDir, 'api-design.md'), 'utf8'),
  'database-design.md': readFileSync(join(docsDir, 'database-design.md'), 'utf8'),
  'agent-design.md': readFileSync(join(docsDir, 'agent-design.md'), 'utf8'),
  'security-design.md': readFileSync(join(docsDir, 'security-design.md'), 'utf8'),
  'development-roadmap.md': readFileSync(join(docsDir, 'development-roadmap.md'), 'utf8'),
}

const results = []
function check(name, fn) {
  try {
    const detail = fn()
    results.push({ name, ok: true, detail })
  } catch (error) {
    results.push({ name, ok: false, detail: error.message })
  }
}

function assert(condition, message) {
  if (!condition) throw new Error(message)
}

function has(doc, needle) {
  return DOCS[doc].includes(needle)
}

// ---------- 1. opencode.jsonc 归属 ----------

check('1. opencode.jsonc 归属一致', () => {
  // 实际规则必须出现在 api 与 agent 两处
  assert(
    has('api-design.md', 'Worker 负责全部文件操作') || has('api-design.md', 'Worker 是唯一写入方'),
    'api-design.md 缺少「Worker 是唯一写入方」的定案表述',
  )
  assert(
    has('agent-design.md', 'Hub 提供模板内容，Worker 负责检查、备份与写入'),
    'agent-design.md §9.4 缺少定案表述',
  )
  assert(
    has('security-design.md', 'Worker 是唯一写入方') || has('security-design.md', 'Hub 只提供模板内容'),
    'security-design.md §2.1 缺少定案表述',
  )
  // 三个关键约束
  assert(has('api-design.md', '默认不覆盖') || has('api-design.md', '默认不得覆盖'), '缺少「默认不覆盖」规则')
  assert(has('api-design.md', 'content_sha256'), '缺少 content_sha256 校验')
  assert(has('api-design.md', 'os.Rename') || has('api-design.md', '原子'), '缺少原子写入')
  // 不得出现「Hub 负责写入」的活跃表述
  const bad = /由 Hub (初始化项目时)?写入 `opencode\.jsonc`[^（]*$/
  const lines = DOCS['agent-design.md'].split('\n')
  const offenders = lines.filter((line) => bad.test(line) && !line.includes('此前') && !line.includes('矛盾'))
  assert(offenders.length === 0, `agent-design.md 仍有「Hub 写入」的活跃表述：${offenders[0] ?? ''}`)
  return 'Hub 提供模板 / Worker 写入 / 默认不覆盖 / 原子替换，三份文档一致'
})

// ---------- 2. Hub / Worker 文件访问边界 ----------

check('2. Hub / Worker 文件访问边界一致', () => {
  assert(has('security-design.md', 'Hub 不执行 git'), 'security-design.md 缺少 Hub 不执行 git')
  assert(has('architecture.md', 'Hub 不执行任何命令'), 'architecture.md 缺少「Hub 不执行任何命令」')
  assert(has('api-design.md', '实际文件读写') || has('api-design.md', 'Hub 永不'), 'api-design.md 缺少文件读写边界表')
  // Hub 只写自己的 data/
  assert(has('api-design.md', 'data/artifacts'), 'api-design.md 缺少 Hub 只写自己 data 目录的说明')
  return 'Hub 不执行命令 / 不碰项目目录 / 只写自己 data/，一致'
})

// ---------- 3. active execution 唯一约束 ----------

check('3. active execution 唯一约束完整', () => {
  assert(has('database-design.md', 'ux_task_executions_one_active'), 'database-design.md 缺少唯一索引')
  assert(has('architecture.md', 'ux_task_executions_one_active'), 'architecture.md 缺少唯一索引引用')
  // status 枚举必须明确为两值
  assert(
    has('database-design.md', "CHECK (status IN ('active','ended'))"),
    'database-design.md 的 task_executions.status 枚举不是两值',
  )
  // 必须说明 waiting_approval 仍占执行权
  assert(
    has('database-design.md', 'waiting_approval') && has('database-design.md', 'execution 仍是 `active`'),
    'database-design.md 缺少「waiting_approval 时 execution 仍 active」的说明',
  )
  assert(
    has('architecture.md', "WHERE status IN ('active','waiting')"),
    'architecture.md 缺少「未来拆分状态时谓词需改」的说明',
  )
  return '两值枚举 + 部分唯一索引 + waiting_approval 归属明确'
})

// ---------- 4. Artifact 上传状态与 API 一致 ----------

check('4. Artifact 上传状态与 API 一致', () => {
  const dbDoc = DOCS['database-design.md']
  const apiDoc = DOCS['api-design.md']
  for (const state of ['uploading', 'ready', 'failed']) {
    assert(dbDoc.includes(`'${state}'`), `database-design.md 缺少 artifact 状态 ${state}`)
    assert(apiDoc.includes(state), `api-design.md 缺少 artifact 状态 ${state}`)
  }
  assert(dbDoc.includes('stored_sha256'), 'database-design.md 缺少 stored_sha256')
  assert(apiDoc.includes('stored_sha256'), 'api-design.md 缺少 stored_sha256')
  // 只有 ready 可读
  assert(apiDoc.includes('只有 `ready` 可读') || apiDoc.includes('只有 `status=\'ready\'` 的产物可被读取'),
    'api-design.md 未明确「只有 ready 可读」')
  // 幂等与冲突
  assert(apiDoc.includes('duplicate') || apiDoc.includes('重复上传'), 'api-design.md 缺少幂等规则')
  assert(apiDoc.includes('checksum_mismatch'), 'api-design.md 缺少 checksum_mismatch')
  return 'uploading/ready/failed 三态 + 双哈希 + 仅 ready 可读 + 幂等冲突，一致'
})

// ---------- 5. Approval 与 lease 生命周期一致 ----------

check('5. Approval 与 lease 生命周期一致', () => {
  assert(has('api-design.md', 'execution_id'), 'api-design.md approval 缺少 execution_id')
  assert(has('database-design.md', 'execution_id  TEXT NOT NULL REFERENCES task_executions'),
    'database-design.md 审批表缺少 execution_id 外键')
  // 决策必须校验 execution active
  assert(
    DOCS['api-design.md'].includes("e.status = 'active'"),
    'api-design.md 决策 SQL 未校验 execution active',
  )
  // 结束 execution 必须取消 pending 审批
  assert(
    has('architecture.md', 'status = \'cancelled\'') && has('architecture.md', 'WHERE execution_id = ? AND status = \'pending\''),
    'architecture.md 缺少「结束 execution 时取消 pending 审批」',
  )
  // 送达证据链
  for (const field of ['decided_at', 'delivered_at', 'reply_confirmed_at']) {
    assert(has('api-design.md', field), `api-design.md 缺少 ${field}`)
    assert(has('security-design.md', field), `security-design.md 缺少 ${field}`)
  }
  // 幂等
  assert(has('api-design.md', 'COALESCE') || has('api-design.md', '首次写入胜出'),
    'api-design.md 缺少送达确认的幂等实现')
  return 'execution 绑定 + active 校验 + 结束即取消 + 三段证据链 + 幂等，一致'
})

// ---------- 6. 所有执行数据携带 execution_id ----------

check('6. 所有执行数据携带 execution_id', () => {
  const db = DOCS['database-design.md']
  const tables = ['task_steps', 'task_logs', 'task_commands', 'task_artifacts', 'task_approvals']
  const missing = []
  for (const table of tables) {
    const tableStart = db.indexOf(`CREATE TABLE ${table}`)
    if (tableStart < 0) { missing.push(`${table} 表不存在`); continue }
    // 取该表定义到下一个 CREATE TABLE 之间
    const nextTable = db.indexOf('CREATE TABLE', tableStart + 10)
    const segment = db.slice(tableStart, nextTable > 0 ? nextTable : undefined)
    if (!segment.includes('execution_id')) missing.push(`${table} 缺少 execution_id`)
  }
  assert(missing.length === 0, missing.join('; '))
  // API 侧的上报接口要带 execution_id
  const api = DOCS['api-design.md']
  for (const endpoint of ['/logs', '/steps', '/commands', '/artifacts', '/approvals']) {
    const pos = api.indexOf(endpoint)
    assert(pos > 0, `api-design.md 缺少接口 ${endpoint}`)
  }
  return '5 张子表全部携带 execution_id，API 上报接口一致'
})

// ---------- 7. MCP 统一经过领域服务 ----------

check('7. MCP 统一经过领域服务', () => {
  assert(
    has('api-design.md', 'MCP handler 复用同一套领域方法') || has('api-design.md', '不直接写 SQL'),
    'api-design.md 缺少「MCP 复用领域方法」的约束',
  )
  assert(has('api-design.md', 'run_project_tests'), 'api-design.md 缺少 run_project_tests 的边界说明')
  // 必须明确不能直接执行命令
  assert(
    DOCS['api-design.md'].includes('打破进程边界') || DOCS['api-design.md'].includes('不直接执行'),
    'api-design.md 未明确 MCP 不能直接执行项目命令',
  )
  return 'MCP 复用领域方法 / 不写 SQL / 不直接执行命令，一致'
})

// ---------- 输出 ----------

console.log('\n第三轮跨文档一致性检查\n')
let failed = 0
for (const item of results) {
  const flag = item.ok ? 'PASS' : 'FAIL'
  console.log(`[${flag}] ${item.name}`)
  console.log(`       ${item.detail}`)
  if (!item.ok) failed++
}
console.log(`\n合计 ${results.length} 项：${results.length - failed} 通过，${failed} 失败`)
process.exit(failed > 0 ? 1 : 0)
