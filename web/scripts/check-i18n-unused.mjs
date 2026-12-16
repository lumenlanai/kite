#!/usr/bin/env node
/**
 * G-K1（网页）：i18n 未使用键检查 + 基线。
 *
 * 文案表 src/i18n/messages.ts 里的键，如果整个 src（不含测试与文案表自身）里没有任何地方点名，
 * 就是死键。审计 L1 估计上界约 517 个（含动态拼接的误报），所以：
 *   · 键名以 t(`前缀.${x}`) 形式动态拼接的前缀，自动识别并视为在用；
 *   · 其它动态用法（键名存在表里按需取）登记在 i18n-dynamic-prefixes.json，写明理由；
 *   · 现存的死键进基线，只对新增的报告。
 * 模式与基线同其它守门：modes.json 的 G-K1，baselines/G-K1-i18n.json。
 *   node scripts/check-i18n-unused.mjs                    # 对照基线
 *   node scripts/check-i18n-unused.mjs --update-baseline  # 把现状写成基线
 */
import { existsSync, mkdirSync, readFileSync, readdirSync, statSync, writeFileSync } from 'node:fs'
import { dirname, join, relative } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const webRoot = join(scriptDir, '..')
const srcRoot = join(webRoot, 'src')
const sourceRoots = [srcRoot, ...(process.env.KITE_WEB_PRIVATE_ROOT ? [join(process.env.KITE_WEB_PRIVATE_ROOT, 'src')] : [])]
const guardsDir = join(webRoot, '..', 'scripts', 'guards')
const baselinePath = join(guardsDir, 'baselines', 'G-K1-i18n.json')
const MESSAGES = join(srcRoot, 'i18n', 'messages.ts')

function walk(dir, out = []) {
  for (const name of readdirSync(dir)) {
    const full = join(dir, name)
    if (statSync(full).isDirectory()) walk(full, out)
    else if (/\.(ts|vue)$/.test(name)) out.push(full)
  }
  return out
}

const isTest = (file) => /\.(test|spec)\.ts$/.test(file) || /[\\/](__tests__|test)[\\/]/.test(relative(srcRoot, file))

export function messageKeys(text) {
  const keys = new Set()
  for (const m of text.matchAll(/^\s*'([A-Za-z0-9_.\-]+)'\s*:/gm)) keys.add(m[1])
  return keys
}

export function usedText(files) {
  return files.map((f) => readFileSync(f, 'utf8')).join('\n')
}

export function dynamicPrefixes(text, registered) {
  const prefixes = new Set(registered)
  // t(`a.b.${x}`)、`a.b.${x}`：模板字符串里 ${ 之前以点结尾的那一段。
  for (const m of text.matchAll(/`([A-Za-z0-9_.\-]+\.)\$\{/g)) prefixes.add(m[1])
  // 'a.b.' + x
  for (const m of text.matchAll(/['"]([A-Za-z0-9_.\-]+\.)['"]\s*\+/g)) prefixes.add(m[1])
  return prefixes
}

export function unusedKeys(keys, text, prefixes, downstream = new Set()) {
  const dead = []
  for (const key of keys) {
    if ([...prefixes].some((p) => key.startsWith(p))) continue
    if (downstream.has(key) || [...downstream].some((d) => d.endsWith('.') && key.startsWith(d))) continue
    const quoted = (k) => [`'${k}'`, `"${k}"`, `\`${k}\``].some((q) => text.includes(q))
    if (quoted(key)) continue
    // 复数键：tn(K, n) 在 n=1 时取 K.one。K 在用，K.one 就在用。
    if (key.endsWith('.one') && quoted(key.slice(0, -'.one'.length))) continue
    dead.push(key)
  }
  return dead.sort()
}

function mode() {
  try {
    const modes = JSON.parse(readFileSync(join(guardsDir, 'modes.json'), 'utf8'))
    return modes['G-K1'] === 'enforce' ? 'enforce' : 'report'
  } catch {
    return 'report'
  }
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  try {

    const keys = messageKeys(readFileSync(MESSAGES, 'utf8'))
    const files = sourceRoots.flatMap(root => walk(root)).filter((f) => f !== MESSAGES && !isTest(f))
    const text = usedText(files)
    const registered = existsSync(join(scriptDir, 'i18n-dynamic-prefixes.json'))
      ? Object.keys(JSON.parse(readFileSync(join(scriptDir, 'i18n-dynamic-prefixes.json'), 'utf8')).prefixes ?? {})
      : []
    // 只被下游私有前端使用的键：核心仓扫不到，登记在 i18n-downstream-keys.json。条目对不上任何键时报陈旧。
    const downstreamPath = join(scriptDir, 'i18n-downstream-keys.json')
    const downstream = new Set(existsSync(downstreamPath) ? Object.keys(JSON.parse(readFileSync(downstreamPath, 'utf8')).keys ?? {}) : [])
    const staleDownstream = [...downstream].filter((d) => (d.endsWith('.') ? ![...keys].some((k) => k.startsWith(d)) : !keys.has(d))).sort()
    const dead = unusedKeys(keys, text, dynamicPrefixes(text, registered), downstream)
    if (process.argv.includes('--update-baseline')) {
      mkdirSync(dirname(baselinePath), { recursive: true })
      writeFileSync(baselinePath, JSON.stringify({ gate: 'G-K1-i18n', keys: dead }, null, 2) + '\n')
      console.log(`G-K1 i18n: 基线已更新（${dead.length} 条死键）`)
      process.exit(0)
    }
    const base = existsSync(baselinePath) ? new Set(JSON.parse(readFileSync(baselinePath, 'utf8')).keys) : new Set()
    const deadSet = new Set(dead)
    const fresh = dead.filter((k) => !base.has(k))
    const stale = [...base].filter((k) => !deadSet.has(k)).sort()
    const level = mode() === 'enforce' ? 'error' : 'warning'
    console.log(`G-K1 i18n [${mode()}]: 死键 ${dead.length}（文案表共 ${keys.size} 键），基线容忍 ${dead.length - fresh.length}，新增 ${fresh.length}，陈旧基线 ${stale.length}`)
    const gh = process.env.GITHUB_ACTIONS === 'true'
    const say = (msg) => console.log(gh ? `::${level} title=G-K1 i18n::${msg}` : `  [${level}] ${msg}`)
    for (const k of fresh) say(`文案键 ${k} 没有任何地方在用；删掉，或（动态拼接的）在 i18n-dynamic-prefixes.json 登记前缀`)
    for (const k of stale) say(`基线条目已不再是死键，请从 baselines/G-K1-i18n.json 删除：${k}`)
    for (const k of staleDownstream) say(`下游登记 ${k} 已对不上文案表里任何键，请从 i18n-downstream-keys.json 删除`)
    if (mode() === 'enforce' && (fresh.length || stale.length || staleDownstream.length)) process.exit(1)

  } catch (error) {
    // 报告模式下，工具自己的故障不能挡住所有 PR；阻断模式照常失败。
    if (process.argv.includes('--update-baseline') || mode() === 'enforce') throw error
    console.log(`::warning title=G-K1 i18n::i18n 检查运行出错（报告模式不阻断，请修工具）: ${error.message}`)
  }
}
