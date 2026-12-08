// 校验 CHATGPT_REVIEW_INDEX.md 中的所有 Gitee 链接是否真实可访问
// 用法：node scripts/verify-review-links.mjs
//
// 逐个请求（串行 + 重试），避免并发触发 Gitee 限流。

import { readFileSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const repoRoot = dirname(scriptDir)
const indexPath = join(repoRoot, 'CHATGPT_REVIEW_INDEX.md')

const text = readFileSync(indexPath, 'utf8')

// 提取所有 gitee raw 链接
const pattern = /https:\/\/gitee\.com\/WangJingXuan\/chatgpt-read-docs\/raw\/master\/([^\s)`]+)/g
const paths = new Set()
let match
while ((match = pattern.exec(text)) !== null) {
  paths.add(match[1])
}

console.log(`索引中发现 ${paths.size} 个唯一链接，开始校验（串行避免限流）...\n`)

const results = []

async function checkOnce(path) {
  const url = `https://gitee.com/WangJingXuan/chatgpt-read-docs/raw/master/${path}`
  try {
    const res = await fetch(url, { redirect: 'follow' })
    if (res.status !== 200) return { ok: false, status: res.status, bytes: 0 }
    const body = await res.text()
    // 451/非 markdown 内容检测
    const looksLikeHtml = body.trimStart().startsWith('<!doctype') || body.trimStart().startsWith('<html')
    return { ok: !looksLikeHtml && body.length > 50, status: res.status, bytes: body.length }
  } catch (err) {
    return { ok: false, status: 0, bytes: 0, error: err.message }
  }
}

async function check(path) {
  // 最多重试 3 次，应对偶发 451 限流
  for (let attempt = 1; attempt <= 3; attempt++) {
    const result = await checkOnce(path)
    if (result.ok) return { ...result, attempts: attempt }
    if (attempt < 3) {
      // 线性退避
      await new Promise((resolve) => setTimeout(resolve, 800 * attempt))
    } else {
      return { ...result, attempts: attempt }
    }
  }
}

for (const path of paths) {
  const result = await check(path)
  results.push({ path, ...result })
  const flag = result.ok ? 'ok ' : 'FAIL'
  const extra = result.attempts > 1 ? ` (retry x${result.attempts})` : ''
  console.log(`${flag} ${String(result.status).padStart(3)} ${String(result.bytes).padStart(7)}b  ${path}${extra}`)
}

const failed = results.filter((item) => !item.ok)
console.log(`\n合计 ${results.length} 个链接：${results.length - failed.length} 可访问，${failed.length} 失败`)

if (failed.length > 0) {
  console.log('\n失败清单：')
  for (const item of failed) {
    console.log(`  ${item.path}  status=${item.status} ${item.error ?? ''}`)
  }
  process.exit(1)
}
