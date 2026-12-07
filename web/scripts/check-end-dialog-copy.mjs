#!/usr/bin/env node
/**
 * 结束行动弹框的文案门。
 *
 * 结束被拒时界面只说具体原因，按码查文案（src/i18n/endRefusal.ts 是唯一来源）；
 * 不再有「一个笼统的失败提示」盖住所有情形。命中任何一条退出码 1：
 *   1. EndActionDialog.vue / EndBlockers.vue 里不得引用笼统失败键 tasks.end.error、common.error；
 *   2. src/i18n 的中英文文案里不得再定义 tasks.end.error；
 *   3. 码表里每个码在中、英文里都有标题（声明了说明的，说明也要有）。
 * 码集合与 relay 的对账由 Go 测试 TestEndRefusalCodesMatchWeb 负责。
 *
 * 用法：node scripts/check-end-dialog-copy.mjs [--root <含 src/ 的目录>]
 *   --root 只给自测用：放一份临时源码进去，验证脚本确实会失败。
 */
import { readdirSync, readFileSync, existsSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const rootArg = process.argv.indexOf('--root')
const webRoot = rootArg > 0 ? resolve(process.argv[rootArg + 1]) : join(scriptDir, '..')
const src = join(webRoot, 'src')
const srcRoots = [src, ...(rootArg < 0 && process.env.KITE_WEB_PRIVATE_ROOT ? [join(process.env.KITE_WEB_PRIVATE_ROOT, 'src')] : [])]
const read = (rel) => (existsSync(join(src, rel)) ? readFileSync(join(src, rel), 'utf8') : '')
const stripComments = (s) => s.replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '').replace(/<!--[\s\S]*?-->/g, '')

const hits = []
const CATCH_ALL = /['"`](tasks\.end\.error|common\.error)['"`]/

// 1. 弹框与它的子组件不得引用笼统失败键
for (const rel of ['components/agentloop/EndActionDialog.vue', 'components/agentloop/EndBlockers.vue']) {
  const text = stripComments(read(rel))
  text.split('\n').forEach((line, i) => { if (CATCH_ALL.test(line)) hits.push(`${rel}:${i + 1} 引用了笼统失败键：${line.trim()}`) })
}

// 2. 文案里不得再有 tasks.end.error
for (const root of srcRoots) {
  const i18nDir = join(root, 'i18n')
  if (existsSync(i18nDir)) {
    for (const f of readdirSync(i18nDir).filter((n) => n.endsWith('.ts') && !n.endsWith('.test.ts'))) {
      stripComments(readFileSync(join(i18nDir, f), 'utf8')).split('\n').forEach((line, i) => {
        if (/['"]tasks\.end\.error['"]\s*:/.test(line)) hits.push(`i18n/${f}:${i + 1} 仍定义了 tasks.end.error`)
      })
    }
  }
}

// 3. 码表：每个码中英文都有标题（声明了说明的也要有）
const table = read('i18n/endRefusal.ts')
if (table) {
  const body = stripComments(table)
  const declared = [...body.matchAll(/^\s{2}(\w+): copy\('(\w+)'(?:,\s*(false))?\),?$/gm)].map((m) => ({ code: m[2], withBody: m[3] !== 'false' }))
  const zhAt = body.indexOf('export const endRefusalZh')
  const enAt = body.indexOf('export const endRefusalEn')
  const zh = zhAt >= 0 && enAt > zhAt ? body.slice(zhAt, enAt) : ''
  const en = enAt >= 0 ? body.slice(enAt) : ''
  if (!declared.length) hits.push('i18n/endRefusal.ts 里没有读到码表（END_REFUSAL_COPY）')
  for (const { code, withBody } of declared) {
    for (const [lang, block] of [['zh', zh], ['en', en]]) {
      if (!block.includes(`'tasks.end.refusal.${code}.title'`)) hits.push(`码 ${code} 缺${lang === 'zh' ? '中文' : '英文'}标题`)
      if (withBody && !block.includes(`'tasks.end.refusal.${code}.body'`)) hits.push(`码 ${code} 缺${lang === 'zh' ? '中文' : '英文'}说明`)
    }
  }
}

if (hits.length) {
  console.error(`结束行动文案门：${hits.length} 处不合规\n` + hits.map((h) => `  - ${h}`).join('\n'))
  process.exit(1)
}
console.log('结束行动文案门：弹框没有笼统失败键，每个码中英文俱全')
