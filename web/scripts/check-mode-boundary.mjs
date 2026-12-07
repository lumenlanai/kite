#!/usr/bin/env node
/**
 * 创作 / 控制台两种模式的边界门：两个界面只共用数据与账号，不共用界面代码，改一边不会动到另一边。
 *
 * 四条规矩，命中任何一条退出码 1：
 *   1. 控制台代码不许 import 创作台代码（创作台 = components/create/、composables/create/、views/CreateView.vue、layouts/CreatorShell.vue）；
 *   2. 创作台代码不许 import views/（自己那一页除外）、layouts/ConsoleShell、components/Topbar；
 *   3. 创作台文件每个不超过 400 行；
 *   4. 创作台的全局样式（非 scoped 的 <style>、.css）每条选择器都在 .cr-mode 之下；控制台代码里不许出现 .cr-mode 与 --cr- 。
 *
 * 切换那一小撮文件（SWITCH_FILES）两边都要用到，不算创作台代码，但它们自己也不许 import 创作台代码。
 * 入口文件（ENTRY_FILES）负责把两个界面挂起来，允许 import 创作台代码（创作台这一页由公网插件的路由表登记、创作台外壳由公网插件的长尾挂点给，它们也是入口）。
 * 个别确有理由的写进 mode-boundary-allow.json（{ "<规则名>": { "<相对 src 的路径>": "理由" } }），默认为空。
 *
 * 用法：node scripts/check-mode-boundary.mjs [--json]
 */
import { readdirSync, readFileSync, statSync } from 'node:fs'
import { dirname, join, relative, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const srcRoot = join(scriptDir, '..', 'src')
const srcRoots = [srcRoot, ...process.env.KITE_WEB_PRIVATE_ROOT ? [join(process.env.KITE_WEB_PRIVATE_ROOT, 'src')] : []]
const allow = JSON.parse(readFileSync(join(scriptDir, 'mode-boundary-allow.json'), 'utf8'))

const SWITCH_FILES = new Set([
  'components/create/ModeSwitch.vue',
  'util/modeSwitch.ts',
  'util/modeTransition.ts',
  'util/modeTransition.worker.ts',
  'util/modeTransitionPaint.ts',
  'styles/modeTransition.css',
])
const ENTRY_FILES = new Set(['App.vue', 'router/index.ts', 'editions/cloud/routes.ts', 'editions/cloud/longTail.ts'])
const MAX_LINES = 400

const isCreator = (rel) =>
  !SWITCH_FILES.has(rel) && (rel.startsWith('components/create/') || rel.startsWith('composables/create/') || rel === 'views/CreateView.vue' || rel === 'layouts/CreatorShell.vue')

function* walk(dir) {
  for (const name of readdirSync(dir)) {
    if (name === 'node_modules' || name.startsWith('.')) continue
    const p = join(dir, name)
    if (statSync(p).isDirectory()) yield* walk(p)
    else if (/\.(vue|ts|css)$/.test(name) && !/\.(test|spec)\.ts$/.test(name) && !/(^|\/)__tests__\//.test(p)) yield p
  }
}

const IMPORT = /(?:import|export)\s[^'"`;]*?from\s*['"]([^'"]+)['"]|import\s*['"]([^'"]+)['"]|import\(\s*['"]([^'"]+)['"]\s*\)/g
/** 把 import 的路径解析成相对 src 的文件路径（补扩展名不做，按前缀比对即可）。 */
function resolveSpec(fromRel, spec) {
  if (spec.startsWith('@/')) return spec.slice(2)
  if (spec.startsWith('.')) return relative(srcRoot, resolve(srcRoot, dirname(fromRel), spec)).replaceAll('\\', '/')
  return null
}
const stripComments = (t) => t.replace(/<!--[\s\S]*?-->/g, (m) => m.replace(/[^\n]/g, ' ')).replace(/\/\*[\s\S]*?\*\//g, (m) => m.replace(/[^\n]/g, ' ')).replace(/(^|[^:'"`])\/\/.*$/gm, '$1')
const withExt = (p) => p.replace(/\.(vue|ts|css)$/, '')
const targetIsCreator = (target) => {
  const t = withExt(target)
  return [...['components/create/', 'composables/create/']].some((d) => t.startsWith(d)) || t === 'views/CreateView' || t === 'layouts/CreatorShell' ? !SWITCH_FILES.has(target) && ![...SWITCH_FILES].some((s) => withExt(s) === t) : false
}

/** 取出要查「是否都在 .cr-mode 之下」的样式文本：.css 整个文件，.vue 里非 scoped 的 <style>。 */
function globalStyles(rel, text) {
  if (rel.endsWith('.css')) return [text]
  const out = []
  for (const m of text.matchAll(/<style\b([^>]*)>([\s\S]*?)<\/style>/g)) if (!/\bscoped\b/.test(m[1])) out.push(m[2])
  return out
}
/** 逐条选择器（跳过 @keyframes / @font-face 内部与各种 @ 规则的头）。 */
function selectorsOf(css) {
  const sels = []
  const stack = []
  let buf = ''
  for (const ch of stripComments(css)) {
    if (ch === '{') {
      const head = buf.trim()
      buf = ''
      const skip = stack.some((s) => s.skip)
      if (head.startsWith('@')) stack.push({ skip: skip || /^@(?:-\w+-)?(?:keyframes|font-face|property)/.test(head) })
      else {
        if (!skip) for (const s of head.split(',')) sels.push(s.trim())
        stack.push({ skip: true })
      }
    } else if (ch === '}') {
      stack.pop()
      buf = ''
    } else if (ch === ';') buf = ''
    else buf += ch
  }
  return sels
}

const hits = []
const push = (rule, rel, msg) => {
  if (allow[rule]?.[rel]) return
  hits.push({ rule, file: rel, msg })
}

for (const [source, file] of srcRoots.flatMap(source => [...walk(source)].map(file => [source, file]))) {
  const rel = relative(source, file).replaceAll('\\', '/')
  const raw = readFileSync(file, 'utf8')
  const text = stripComments(raw)
  const creator = isCreator(rel)
  const sw = SWITCH_FILES.has(rel)

  if (!rel.endsWith('.css')) {
    for (const m of text.matchAll(IMPORT)) {
      const target = resolveSpec(rel, m[1] ?? m[2] ?? m[3])
      if (!target) continue
      if (!creator && !ENTRY_FILES.has(rel) && targetIsCreator(target)) push('console-imports-creator', rel, `import ${m[1] ?? m[2] ?? m[3]}`)
      if (creator && (/^views\//.test(target) && withExt(target) !== 'views/CreateView' || withExt(target) === 'layouts/ConsoleShell' || withExt(target) === 'components/Topbar')) push('creator-imports-console', rel, `import ${m[1] ?? m[2] ?? m[3]}`)
    }
  } else if (!creator && !sw && /@import/.test(text)) {
    // 控制台样式不许 @import 创作台样式
    if (/@import[^;]*create\//.test(text)) push('console-imports-creator', rel, '@import 创作台样式')
  }

  if (creator) {
    const n = raw.split('\n').length
    if (n > MAX_LINES) push('creator-file-too-long', rel, `${n} 行（上限 ${MAX_LINES}）`)
    for (const css of globalStyles(rel, raw)) for (const s of selectorsOf(css)) if (s && !s.includes('.cr-mode')) push('creator-style-not-scoped', rel, `选择器 ${s} 不在 .cr-mode 之下`)
  } else if (!sw && /\.cr-mode|--cr-/.test(text)) {
    push('console-uses-creator-style', rel, '控制台代码里出现 .cr-mode 或 --cr-')
  }
}

if (process.argv.includes('--json')) console.log(JSON.stringify(hits, null, 2))
else if (hits.length) {
  for (const h of hits) console.error(`[${h.rule}] ${h.file}: ${h.msg}`)
  console.error(`\n模式边界门：${hits.length} 处越界（规则见 scripts/check-mode-boundary.mjs 头部说明）`)
} else console.log('模式边界门：通过')
process.exit(hits.length ? 1 : 0)
