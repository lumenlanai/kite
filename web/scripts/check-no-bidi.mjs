#!/usr/bin/env node
/**
 * 源码、测试 fixture 与文档里不许出现真实的双向控制符（[汇流 DC-5c]，设计 6.12 V2-4 第 6 条）。
 *
 * 示例一律写成 ASCII 的「U+202E」；测试需要真实字符时用 String.fromCodePoint(0x202e) 在运行时构造。
 * 真字符混进源码或文档，读的人看到的顺序就和实际不一样——这正是授权卡要防的那一类问题。
 *
 * 用法：node scripts/check-no-bidi.mjs   # 有命中就退出码 1
 */
import { readdirSync, readFileSync, statSync } from 'node:fs'
import { dirname, join, relative } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const webRoot = join(scriptDir, '..')
const repoRoot = join(webRoot, '..', '..')
const roots = [join(webRoot, 'src'), join(webRoot, 'scripts'), join(webRoot, 'e2e'), join(repoRoot, 'docs')]
const EXT = /\.(ts|tsx|vue|mjs|js|json|md)$/
const BIDI = /[\u{061C}\u{200E}\u{200F}\u{202A}-\u{202E}\u{2066}-\u{2069}]/u

function* walk(dir) {
  let names
  try {
    names = readdirSync(dir)
  } catch {
    return
  }
  for (const name of names) {
    if (name === 'node_modules' || name === 'dist' || name.startsWith('.')) continue
    const p = join(dir, name)
    const st = statSync(p)
    if (st.isDirectory()) yield* walk(p)
    else if (EXT.test(name)) yield p
  }
}

const hits = []
for (const root of roots) {
  for (const file of walk(root)) {
    const lines = readFileSync(file, 'utf8').split('\n')
    lines.forEach((line, i) => {
      const m = BIDI.exec(line)
      if (m) hits.push(`${relative(repoRoot, file)}:${i + 1}: U+${m[0].codePointAt(0).toString(16).toUpperCase().padStart(4, '0')}`)
    })
  }
}
if (hits.length) {
  console.error('发现真实的双向控制符（改写成 ASCII 的「U+XXXX」，测试里用 String.fromCodePoint 构造）：')
  for (const h of hits) console.error('  ' + h)
  process.exit(1)
}
console.log('没有真实的双向控制符。')
