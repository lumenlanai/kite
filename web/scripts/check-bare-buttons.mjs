#!/usr/bin/env node
/**
 * 页面上没有未套样式的原生按钮（C29）：读取失败的提示曾经配一颗浏览器原生样式的「重试」。
 *
 * 规矩：模板里的 <button> 没有 class / :class，而且这个文件的 <style> 里也没有任何 button 选择器给它套样式，
 * 它就是浏览器默认的灰色原生按钮——命中退出码 1。
 * 修法：给它加 class（如公共的 wb-btn），或者用公共的失败态组件 components/ui/LoadFailed.vue（读取失败 + 重试）。
 * 确实要保留原生外观的登记在 bare-button-allow.json，写明理由。测试文件不扫。
 *
 * 用法：node scripts/check-bare-buttons.mjs [--json]
 */
import { readdirSync, readFileSync, statSync } from 'node:fs'
import { dirname, join, relative } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = dirname(fileURLToPath(import.meta.url))
// BARE_BUTTON_ROOT：只给守门自测用，把扫描根指到一个临时目录。
const srcRoot = process.env.BARE_BUTTON_ROOT || join(scriptDir, '..', 'src')
const srcRoots = [srcRoot, ...process.env.KITE_WEB_PRIVATE_ROOT ? [join(process.env.KITE_WEB_PRIVATE_ROOT, 'src')] : []]
const allow = JSON.parse(readFileSync(join(scriptDir, 'bare-button-allow.json'), 'utf8'))

function* walk(dir) {
  for (const name of readdirSync(dir)) {
    if (name === 'node_modules' || name.startsWith('.')) continue
    const p = join(dir, name)
    if (statSync(p).isDirectory()) yield* walk(p)
    else if (name.endsWith('.vue')) yield p
  }
}

/** 把匹配到的块换成同样行数的空白，行号不变。 */
const blank = (text, re) => text.replace(re, (m) => m.replace(/[^\n]/g, ' '))

const hits = []
for (const [source, file] of srcRoots.flatMap(source => [...walk(source)].map(file => [source, file]))) {
  const rel = relative(source, file)
  const raw = readFileSync(file, 'utf8')
  const styles = [...raw.matchAll(/<style[^>]*>([\s\S]*?)<\/style>/g)].map((m) => m[1]).join('\n')
  const template = blank(blank(blank(raw, /<style[^>]*>[\s\S]*?<\/style>/g), /<script[^>]*>[\s\S]*?<\/script>/g), /<!--[\s\S]*?-->/g)
  const stylesButtons = /(^|[\s,>+~}()])button\b/.test(styles)
  for (const m of template.matchAll(/<button\b((?:"[^"]*"|'[^']*'|[^>"'])*)>/g)) {
    if (/(^|\s)(?::class|v-bind:class|class)\s*=/.test(m[1]) || stylesButtons) continue
    const line = template.slice(0, m.index).split('\n').length
    if (allow[rel]) continue
    hits.push({ file: rel, line })
  }
}

if (process.argv.includes('--json')) console.log(JSON.stringify(hits, null, 2))
else if (!hits.length) console.log('无违规')
else {
  console.error('未套样式的原生按钮（加 class，或用 components/ui/LoadFailed.vue；确需保留登记 scripts/bare-button-allow.json）：')
  for (const h of hits) console.error(`  ${h.file}:${h.line}`)
}
process.exit(hits.length ? 1 : 0)
