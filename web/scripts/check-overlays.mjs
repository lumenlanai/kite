#!/usr/bin/env node
/**
 * 下拉与浮层只有一份实现（UI-F）：原生 <select> 一律用 components/ui/KSelect.vue，锚点浮层一律用 components/AnchoredPopover.vue。
 *
 * 三条规矩，命中任何一条退出码 1：
 *   1. 模板里不许有原生 <select>（含 <script setup> 里 h('select') 之外的一切 .vue 模板）；
 *   2. 不许自己挂「点外面就收」的监听——document / window 上的 pointerdown、mousedown、click 只有 util/layerStack.ts 能挂；
 *   3. 不许自己量锚点落位一个浮层——文件里同时有 getBoundingClientRect 和 position: fixed（第二份落位实现）；
 *   4. 不许自己画一块 role="menu" / role="listbox" 的浮层——这两个 role 只能写在 AnchoredPopover / PopupMenu / ContextMenu / KSelect 这几个标签上
 *      （菜单是 PopupMenu / ContextMenu，下拉是 KSelect，其余浮层用 AnchoredPopover 并带上 role）。
 *      确实不是浮层的（页面里的列表控件、全屏遮罩弹框、角落提示卡）登记在 overlay-allow.json，写明理由。
 * 测试文件不扫。
 *
 * 用法：node scripts/check-overlays.mjs [--json]
 */
import { readdirSync, readFileSync, statSync } from 'node:fs'
import { dirname, join, relative } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const webRoot = join(scriptDir, '..')
const srcRoot = join(webRoot, 'src')
const srcRoots = [srcRoot, ...process.env.KITE_WEB_PRIVATE_ROOT ? [join(process.env.KITE_WEB_PRIVATE_ROOT, 'src')] : []]
const allow = JSON.parse(readFileSync(join(scriptDir, 'overlay-allow.json'), 'utf8'))

/** 规则 2 的唯一出口：这里挂 document 级监听是它的本职。 */
const OUTSIDE_OWNER = new Set(['util/layerStack.ts'])
/** 规则 1、3 的唯一实现。 */
const OVERLAY_OWNER = new Set(['components/AnchoredPopover.vue', 'components/ui/KSelect.vue'])
/** 规则 4：可以写 role="menu" / role="listbox" 的组件。 */
const MENU_OWNER = new Set(['components/PopupMenu.vue', 'components/ContextMenu.vue', 'components/ui/KSelect.vue'])

const OUTSIDE = /\b(?:document|window)\.addEventListener\(\s*['"`](?:pointerdown|mousedown|click)['"`]/
const SELECT_TAG = /<select[\s>]/
const RECT = /\bgetBoundingClientRect\s*\(/
const FIXED = /position\s*:\s*fixed/
const MENU_ROLE = /\brole="(?:menu|listbox)"/
/** 规则 4：这几个标签上写 role 是本分。 */
const MENU_TAGS = new Set(['AnchoredPopover', 'PopupMenu', 'ContextMenu', 'KSelect'])

function* walk(dir) {
  for (const name of readdirSync(dir)) {
    if (name === 'node_modules' || name.startsWith('.')) continue
    const p = join(dir, name)
    const st = statSync(p)
    if (st.isDirectory()) yield* walk(p)
    else if (/\.(vue|ts)$/.test(name) && !/\.(test|spec)\.ts$/.test(name) && !/(^|\/)__tests__\//.test(p)) yield p
  }
}

/** 去掉 HTML / JS 注释，免得注释里提到 <select> 或 document.addEventListener('click') 被当成用法。 */
function strip(text) {
  return text.replace(/<!--[\s\S]*?-->/g, (m) => m.replace(/[^\n]/g, ' ')).replace(/\/\*[\s\S]*?\*\//g, (m) => m.replace(/[^\n]/g, ' ')).replace(/(^|[^:'"`])\/\/.*$/gm, '$1')
}

const hits = []
for (const [source, file] of srcRoots.flatMap(source => [...walk(source)].map(file => [source, file]))) {
  const rel = relative(source, file)
  const text = strip(readFileSync(file, 'utf8'))
  const lines = text.split('\n')
  const allowed = (rule) => allow[rule]?.[rel]
  if (rel.endsWith('.vue') && !OVERLAY_OWNER.has(rel)) {
    lines.forEach((l, i) => {
      if (SELECT_TAG.test(l) && !allowed('select')) hits.push({ rule: 'select', file: rel, line: i + 1, text: l.trim().slice(0, 120) })
    })
  }
  if (!OUTSIDE_OWNER.has(rel) && !allowed('outside')) {
    lines.forEach((l, i) => {
      if (OUTSIDE.test(l)) hits.push({ rule: 'outside', file: rel, line: i + 1, text: l.trim().slice(0, 120) })
    })
  }
  if (rel.endsWith('.vue') && !MENU_OWNER.has(rel) && !allowed('menu')) {
    const re = new RegExp(MENU_ROLE.source, 'g')
    for (const m of text.matchAll(re)) {
      // 往回找到 role 所在的那个标签，认它的名字。
      const open = text.lastIndexOf('<', m.index)
      const tag = /^<([A-Za-z][\w-]*)/.exec(text.slice(open, open + 60))?.[1] ?? ''
      if (MENU_TAGS.has(tag)) continue
      const line = text.slice(0, m.index).split('\n').length
      hits.push({ rule: 'menu', file: rel, line, text: lines[line - 1].trim().slice(0, 120) })
    }
  }
  if (rel.endsWith('.vue') && !OVERLAY_OWNER.has(rel) && !allowed('placement') && RECT.test(text) && FIXED.test(text)) {
    const at = lines.findIndex((l) => RECT.test(l))
    hits.push({ rule: 'placement', file: rel, line: at + 1, text: lines[at]?.trim().slice(0, 120) ?? '' })
  }
}

const messages = {
  select: '用 components/ui/KSelect.vue 替换原生 <select>',
  outside: '「点外面就收」交给 components/AnchoredPopover.vue / util/layerStack.ts，不要自己挂 document / window 监听',
  menu: 'role="menu" / role="listbox" 只能写在 AnchoredPopover / PopupMenu / ContextMenu / KSelect 上：菜单用 PopupMenu / ContextMenu，下拉用 KSelect，其余浮层用 AnchoredPopover；不是浮层的登记到 scripts/overlay-allow.json 并写明理由',
  placement: '浮层贴锚点落位只有 components/AnchoredPopover.vue 一份；确实不是浮层的，登记到 scripts/overlay-allow.json 并写明理由',
}

if (process.argv.includes('--json')) {
  console.log(JSON.stringify({ hits }, null, 2))
} else if (hits.length) {
  for (const h of hits) console.error(`${h.file}:${h.line} [${h.rule}] ${messages[h.rule]}\n    ${h.text}`)
  console.error(`\n共 ${hits.length} 处违规（规则见 scripts/check-overlays.mjs 顶部）。`)
} else {
  console.log('overlays: 下拉与浮层只有一份实现，无违规。')
}
process.exit(hits.length ? 1 : 0)
