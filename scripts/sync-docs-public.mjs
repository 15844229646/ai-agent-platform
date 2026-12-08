// 同步 docs 到公开镜像仓库
//
// 用法（在主仓库根目录）：
//   node scripts/sync-docs-public.mjs            # 同步并推送
//   node scripts/sync-docs-public.mjs --dry-run  # 只检查，不提交
//   node scripts/sync-docs-public.mjs --force    # 跳过敏感信息阻断
//
// 行为：
//   1. 敏感信息扫描 —— 发现疑似密钥/本机路径/邮箱就中止
//   2. 全量覆盖镜像仓库 docs/
//   3. 有变更才 commit + push
//
// 镜像仓库是公开的。提交会永久留在历史里，所以宁可误报中止。

import { readdirSync, readFileSync, statSync, existsSync, mkdirSync, rmSync, cpSync } from 'node:fs'
import { join, dirname, relative, sep } from 'node:path'
import { fileURLToPath } from 'node:url'
import { execFileSync } from 'node:child_process'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const mainRepo = dirname(scriptDir)
const sourceDocs = join(mainRepo, 'docs')
const mirrorRepo = join(dirname(mainRepo), 'ai-agent-platform-docs-public')
const targetDocs = join(mirrorRepo, 'docs')

const dryRun = process.argv.includes('--dry-run')
const force = process.argv.includes('--force')

const c = {
  reset: '\x1b[0m', red: '\x1b[31m', green: '\x1b[32m',
  yellow: '\x1b[33m', cyan: '\x1b[36m', gray: '\x1b[90m',
}
const log = (msg, color = '') => console.log(color + msg + (color ? c.reset : ''))

// ---------- 前置检查 ----------

if (!existsSync(sourceDocs)) {
  log(`源目录不存在：${sourceDocs}`, c.red)
  process.exit(1)
}
if (!existsSync(mirrorRepo)) {
  log(`镜像仓库不存在：${mirrorRepo}`, c.red)
  log('请先：git clone https://gitee.com/WangJingXuan/chatgpt-read-docs.git ' + mirrorRepo, c.yellow)
  process.exit(1)
}

log(`主仓库：${mainRepo}`, c.cyan)
log(`源目录：${sourceDocs}`, c.cyan)
log(`镜像库：${mirrorRepo}`, c.cyan)

// ---------- 1. 敏感信息扫描 ----------

log('\n[1/4] 敏感信息扫描', c.yellow)

function walk(dir) {
  const out = []
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name)
    if (entry.isDirectory()) out.push(...walk(full))
    else if (entry.name.endsWith('.md')) out.push(full)
  }
  return out
}

// 扫描范围：docs/ 全部 Markdown + 根目录需公开的文件
const scanTargets = [
  ...walk(sourceDocs),
  ...['CHATGPT_REVIEW_INDEX.md', 'AGENTS.md']
    .map((name) => join(mainRepo, name))
    .filter((path) => existsSync(path)),
]

const RULES = [
  {
    name: 'Windows 用户名路径',
    // 只在捕获到「看起来像真实用户名」时才报：排除 <用户名>、*、... 等占位符
    pattern: /C:\\Users\\([A-Za-z0-9_.-]{2,})/g,
    description: '含真实 Windows 用户名，应改为 <用户名>',
    allow: (value, captured) => {
      // 占位符形式直接放行
      if (/[<>*]/.test(captured) || captured === '...') return true
      // 已知的通用占位名也放行
      if (/^(username|user|example|test|me|you)$/i.test(captured)) return true
      return false
    },
  },
  {
    name: '邮箱地址',
    pattern: /[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}/g,
    description: '可能是个人邮箱',
    allow: (value) => /example\.com$/.test(value),
  },
  {
    name: 'API Key 样式',
    pattern: /\b(sk-[A-Za-z0-9_-]{16,}|ghp_[A-Za-z0-9]{20,}|glpat-[A-Za-z0-9_-]{16,})/g,
    description: '疑似真实密钥',
    allow: (value) => /\*\*\*/.test(value),
  },
  {
    name: '真实凭证样式',
    // 文档中出现的 agent_xxx / enr_xxx / ct_xxx 都是脱敏示例，长度很短
    pattern: /\b(agent_|enr_|ct_|mcp_)[A-Za-z0-9_-]{24,}/g,
    description: '疑似真实凭证（长度接近真实 Token）',
    allow: () => false,
  },
  {
    name: '内网 IP',
    pattern: /\b(192\.168\.\d{1,3}\.\d{1,3}|10\.\d{1,3}\.\d{1,3}\.\d{1,3}|172\.(1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3})\b/g,
    description: '内网地址',
    allow: (value) => /^(10\.[123]\.|192\.168\.)/.test(value) === false,
  },
  {
    name: '私钥块',
    pattern: /-----BEGIN [A-Z ]*PRIVATE KEY-----/g,
    description: '私钥原文',
    allow: () => false,
  },
]

const findings = []
for (const file of scanTargets) {
  const text = readFileSync(file, 'utf8')
  const lines = text.split(/\r?\n/)
  const relPath = relative(mainRepo, file).split(sep).join('/')

  lines.forEach((line, index) => {
    for (const rule of RULES) {
      rule.pattern.lastIndex = 0
      let match
      while ((match = rule.pattern.exec(line)) !== null) {
        const value = match[0]
        const captured = match[1] ?? ''
        if (rule.allow(value, captured)) continue
        findings.push({ file: relPath, line: index + 1, rule: rule.name, value, description: rule.description })
      }
    }
  })
}

if (findings.length > 0) {
  log(`\n发现 ${findings.length} 处疑似敏感信息：`, c.red)
  for (const item of findings) {
    log(`  ${item.file}:${item.line}  [${item.rule}]  ${item.value}`, c.red)
    log(`      -> ${item.description}`, c.gray)
  }
  if (!force) {
    log('\n已中止。请修正后重试，或确认无误后加 --force。', c.red)
    log('提醒：这是公开仓库，推送后内容会永久留在 Git 历史里。', c.red)
    process.exit(1)
  }
  log('\n--force 已指定，继续（请自行确认上述内容可公开）。', c.yellow)
} else {
  log('  未发现敏感信息。', c.green)
}

// ---------- 2. 覆盖 docs ----------

log('\n[2/4] 同步 docs 目录', c.yellow)

if (existsSync(targetDocs)) {
  rmSync(targetDocs, { recursive: true, force: true })
  log('  已清空旧 docs')
}
mkdirSync(targetDocs, { recursive: true })
cpSync(sourceDocs, targetDocs, { recursive: true })

// 根目录的审查入口也需要公开，否则 ChatGPT 找不到入口
const rootExtras = ['CHATGPT_REVIEW_INDEX.md', 'AGENTS.md']
for (const name of rootExtras) {
  const from = join(mainRepo, name)
  if (existsSync(from)) {
    const to = join(mirrorRepo, name)
    cpSync(from, to)
    log(`  已同步根目录文件：${name}`)
  }
}

const copied = walk(targetDocs)
const totalBytes = copied.reduce((sum, file) => sum + statSync(file).size, 0)
log(`  已复制 ${copied.length} 个文档，合计 ${totalBytes.toLocaleString()} 字节`, c.green)

// ---------- 3. 检查变更 ----------

log('\n[3/4] 检查变更', c.yellow)

const git = (args) =>
  execFileSync('git', args, { cwd: mirrorRepo, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] })

git(['add', '-A'])
const status = git(['status', '--porcelain']).trim()

if (status === '') {
  log('  没有变更，无需提交。', c.green)
  process.exit(0)
}

log('  变更内容：', c.cyan)
for (const line of status.split(/\r?\n/)) log(`  ${line}`)

if (dryRun) {
  log('\n--dry-run 已指定，不提交不推送。', c.yellow)
  git(['reset'])
  process.exit(0)
}

// ---------- 4. 提交并推送 ----------

log('\n[4/4] 提交并推送', c.yellow)

const now = new Date()
const pad = (value) => String(value).padStart(2, '0')
const timestamp = `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())} ${pad(now.getHours())}:${pad(now.getMinutes())}`
const message = `docs: 同步设计文档 ${timestamp}`

try {
  const commitOutput = git(['commit', '-m', message])
  log(commitOutput.trim(), c.gray)
} catch (error) {
  log(`git commit 失败：${error.message}`, c.red)
  process.exit(1)
}

// 判断远端默认分支
let branch = 'master'
try {
  const head = git(['rev-parse', '--abbrev-ref', 'HEAD']).trim()
  if (head && head !== 'HEAD') branch = head
} catch {
  // 空仓库尚未有 HEAD，保持 master
}

try {
  const pushOutput = git(['push', '-u', 'origin', branch])
  log(pushOutput.trim(), c.gray)
} catch (error) {
  log('\n推送失败。可能原因：', c.red)
  log('  1. 未配置 Gitee 凭据（需要用户名 + 私人令牌，而非登录密码）', c.red)
  log('  2. 分支名不是 master', c.red)
  log(`\n原始错误：${error.message}`, c.gray)
  process.exit(1)
}

log('\n推送成功。', c.green)
log('仓库地址：https://gitee.com/WangJingXuan/chatgpt-read-docs', c.cyan)
