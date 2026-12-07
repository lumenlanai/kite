#!/usr/bin/env node
/**
 * 英文界面里不许冒中文。
 *
 * 🔴 这道门挡的是**新的硬编码**，不是所有中文。中文注释、mock 数据、发给模型的提示词、
 * 品牌名都合法——它们各有各的理由，逐条登记在 hardcoded-cn-allow.json 里。
 * 白名单必须存在，也必须可审计：新增条目要写理由，否则这道门只会被绕过去。
 *
 * 用法：
 *   node scripts/check-hardcoded-cn.mjs            # 有未登记的命中就退出码 1
 *   node scripts/check-hardcoded-cn.mjs --json     # 机读输出
 */
import { readFileSync, existsSync } from 'node:fs'
import { execFileSync } from 'node:child_process'
import { dirname, join, relative } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const webRoot = join(scriptDir, '..')
const webRoots = [webRoot, process.env.KITE_WEB_PRIVATE_ROOT].filter(Boolean)
const allowPath = join(scriptDir, 'hardcoded-cn-allow.json')

const CN = /[一-龥]/
/** 引号内含中文，或标签文本里含中文——这两处才会到用户眼前。 */
const QUOTED = /(['"`])[^'"`]*[一-龥][^'"`]*\1/
const TAG_TEXT = />[^<]*[一-龥][^<]*</

/** 目录级豁免：i18n 自身、测试与 mock 数据源。 */
const SKIP_PATH = [
  /(^|\/)i18n\//,
  /(^|\/)locales\//,
  /(^|\/)__tests__\//,
  /\.(spec|test)\.[tj]s$/,
  /(^|\/)mockFeed\.ts$/,
]

function listFiles() {
  const out = execFileSync(
    'grep',
    ['-rl', '--include=*.ts', '--include=*.vue', '--include=*.tsx', '-P', '[\\x{4e00}-\\x{9fa5}]', ...webRoots.map(root => join(root, 'src'))],
    { encoding: 'utf8' },
  )
  return out
    .split('\n')
    .filter(Boolean)
    .map((abs) => relative(webRoots.find(root => abs.startsWith(root + "/")), abs))
    .filter((rel) => !SKIP_PATH.some((re) => re.test(rel)))
    .sort()
}

/**
 * 区块豁免标记。mock 种子数据、发给模型的提示词这类整段不该翻译的内容，
 * 用一对标记圈起来，比在白名单里登记几十个行号可靠得多——**行号会漂，标记跟着代码走**。
 *
 *   // i18n-allow-block: 只在 dev 的 mock 分支存在，生产构建会摇掉
 *   …
 *   // i18n-allow-block-end
 */
const BLOCK_START = /i18n-allow-block:\s*(\S.*)$/
const BLOCK_END = /i18n-allow-block-end/
/** 单行豁免：`// i18n-allow: 理由`，写在那一行上。理由是必填的。 */
const LINE_ALLOW = /i18n-allow:\s*(\S.*)$/

/** 算出每一行在不在豁免区块里；开了不关就一直到文件末尾。 */
function allowedBlockLines(lines) {
  const inBlock = new Array(lines.length).fill(false)
  let open = false
  lines.forEach((line, i) => {
    if (!open && BLOCK_START.test(line)) {
      open = true
      inBlock[i] = true
      return
    }
    if (open && BLOCK_END.test(line)) {
      open = false
      inBlock[i] = true
      return
    }
    inBlock[i] = open
  })
  return inBlock
}

/**
 * 剥掉一行里的行注释。`//` 在字符串里（`'https://…'`）不算注释起点，
 * 用引号是否成对来判断——与既有实现一致，只是被提到了块注释之前。
 */
function stripLineComment(line) {
  const slash = line.indexOf('//')
  if (slash < 0) return line
  const before = line.slice(0, slash)
  const balanced = ["'", '"', '`'].every((q) => (before.split(q).length - 1) % 2 === 0)
  return balanced ? before : line
}

/** 去掉注释后的代码部分——中文注释一律合法，不该被这道门碰到。 */
function stripComments(lines) {
  let inBlock = false
  let inHtmlComment = false
  return lines.map((raw) => {
    let line = raw
    // Vue 模板里的 <!-- --> 注释同样可以跨行，漏掉它会把注释里的中文当成界面文案。
    if (inHtmlComment) {
      const end = line.indexOf('-->')
      if (end < 0) return ''
      line = line.slice(end + 3)
      inHtmlComment = false
    }
    for (;;) {
      const start = line.indexOf('<!--')
      if (start < 0) break
      const end = line.indexOf('-->', start + 4)
      if (end < 0) {
        line = line.slice(0, start)
        inHtmlComment = true
        break
      }
      line = line.slice(0, start) + line.slice(end + 3)
    }
    if (inBlock) {
      const end = line.indexOf('*/')
      if (end < 0) return ''
      line = line.slice(end + 2)
      inBlock = false
    } else {
      // 🔴 行注释要在块注释**之前**剥掉。
      //
      // 反过来的下场是真事：`// …默认 kind=image 走 image/* 白名单…` 这一行里的 `/*`
      // 会被当成块注释起点，而它永远等不到 `*/`——于是那个文件从这一行往下**整片**
      // 不再被扫描。src/api/session.ts 就是这么静静地失效了半年，里头两处真的中文
      // 硬编码（英文界面上会原样冒出来）一直没被这道门拦住。
      //
      // 门自己失效比没有门更糟：它还在绿着。
      line = stripLineComment(line)
    }
    for (;;) {
      const start = line.indexOf('/*')
      if (start < 0) break
      const end = line.indexOf('*/', start + 2)
      if (end < 0) {
        line = line.slice(0, start)
        inBlock = true
        break
      }
      line = line.slice(0, start) + line.slice(end + 2)
    }
    // 块注释闭合之后残留的那一截仍可能带行注释（`*/ // 说明`）。
    return inBlock ? line : stripLineComment(line)
  })
}

function scanFile(rel) {
  const lines = readFileSync(webRoots.map(root => join(root, rel)).find(path => existsSync(path)), 'utf8').split('\n')
  const code = stripComments(lines)
  const exempt = allowedBlockLines(lines)
  const hits = []
  code.forEach((line, i) => {
    if (exempt[i]) return
    if (LINE_ALLOW.test(lines[i])) return
    if (!CN.test(line)) return
    if (!QUOTED.test(line) && !TAG_TEXT.test(line)) return
    hits.push({ file: rel, line: i + 1, text: lines[i].trim().slice(0, 160) })
  })
  return hits
}

function loadAllow() {
  if (!existsSync(allowPath)) return { files: {}, lines: {} }
  const parsed = JSON.parse(readFileSync(allowPath, 'utf8'))
  const files = {}
  const lines = {}
  for (const entry of parsed.allow ?? []) {
    if (!entry.reason || !String(entry.reason).trim()) {
      throw new Error(`白名单条目缺 reason：${JSON.stringify(entry)}`)
    }
    if (entry.lines) for (const n of entry.lines) lines[`${entry.file}:${n}`] = entry.reason
    else files[entry.file] = entry.reason
  }
  return { files, lines }
}

const allow = loadAllow()
const violations = []
for (const rel of listFiles()) {
  if (allow.files[rel]) continue
  for (const hit of scanFile(rel)) {
    if (allow.lines[`${hit.file}:${hit.line}`]) continue
    violations.push(hit)
  }
}

if (process.argv.includes('--json')) {
  console.log(JSON.stringify({ violations }, null, 2))
} else if (violations.length) {
  console.error(`\n英文界面里不许冒中文：${violations.length} 处未登记的硬编码\n`)
  for (const v of violations) console.error(`  ${v.file}:${v.line}  ${v.text}`)
  console.error(
    '\n改法：用户可见的文案走 t(\'…\') 并补齐 zh / en 两份；' +
      '\n确实不该翻译的（mock 数据、发给模型的提示词、品牌名）登记进' +
      '\nscripts/hardcoded-cn-allow.json，并写清楚为什么。\n',
  )
}
process.exit(violations.length ? 1 : 0)
