#!/usr/bin/env node
/**
 * 生成 src/util/unicodeHidden.generated.ts：授权卡上要标出来的「看不见或不常见」的字符表，以及混合文字提示用的文字区间
 *
 *
 * 数据只来自固定版本的 Unicode 字符数据库，不手抄码位：
 *   - DerivedCoreProperties.txt 的 Default_Ignorable_Code_Point；
 *   - UnicodeData.txt 的通用类别 Cf、Cc、Zs、Zl、Zp（以及码位名称）；
 *   - Scripts.txt 里几种容易仿冒拉丁字母的文字。
 * 三个文件的 sha256 写死在下面，下载或读到的内容对不上就失败，不生成。
 *
 * 用法（数据文件放在任务目录里，不放 /tmp）：
 *   node scripts/gen-unicode-hidden.mjs --ucd-dir <目录>
 * 目录里没有的文件按 UCD_BASE 下载进去，再校验。
 */
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { createHash } from 'node:crypto'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

export const UNICODE_VERSION = '17.0.0'
const UCD_BASE = `https://www.unicode.org/Public/${UNICODE_VERSION}/ucd/`
export const SOURCES = {
  'DerivedCoreProperties.txt': '24c7fed1195c482faaefd5c1e7eb821c5ee1fb6de07ecdbaa64b56a99da22c08',
  'UnicodeData.txt': '2e1efc1dcb59c575eedf5ccae60f95229f706ee6d031835247d843c11d96470c',
  'Scripts.txt': '9f5e50d3abaee7d6ce09480f325c706f485ae3240912527e651954d2d6b035bf',
}
/** 混合文字提示只看这几种字母文字：同一个词里出现两种以上才提示（中文、日文等不参与，标点、数字属 Common 也不参与）。 */
const SCRIPTS = ['Latin', 'Greek', 'Cyrillic', 'Armenian', 'Georgian', 'Cherokee', 'Coptic']

const scriptDir = dirname(fileURLToPath(import.meta.url))
const outPath = join(scriptDir, '..', 'src', 'util', 'unicodeHidden.generated.ts')

function arg(name) {
  const i = process.argv.indexOf(name)
  return i >= 0 ? process.argv[i + 1] : undefined
}

async function source(dir, file) {
  const p = join(dir, file)
  if (!existsSync(p)) {
    const resp = await fetch(UCD_BASE + file)
    if (!resp.ok) throw new Error(`下载 ${file} 失败：HTTP ${resp.status}`)
    writeFileSync(p, Buffer.from(await resp.arrayBuffer()))
  }
  const buf = readFileSync(p)
  const sum = createHash('sha256').update(buf).digest('hex')
  if (sum !== SOURCES[file]) throw new Error(`${file} 的 sha256 是 ${sum}，与登记的 ${SOURCES[file]} 不一致`)
  return buf.toString('utf8')
}

/** 「XXXX..YYYY ; Prop # …」或「XXXX ; Prop」→ [起, 止, 属性]。 */
function* propLines(text) {
  for (const raw of text.split('\n')) {
    const line = raw.replace(/#.*/, '').trim()
    if (!line) continue
    const [range, prop] = line.split(';').map((s) => s.trim())
    const [a, b] = range.split('..')
    yield [parseInt(a, 16), parseInt(b ?? a, 16), prop]
  }
}

/** 一组码位 → 合并后的 [起, 止, 起, 止, …]。 */
function toRanges(set) {
  const cps = [...set].sort((x, y) => x - y)
  const out = []
  for (const cp of cps) {
    if (out.length && out[out.length - 1] === cp - 1) out[out.length - 1] = cp
    else out.push(cp, cp)
  }
  return out
}

function hex(cp) {
  return '0x' + cp.toString(16).toUpperCase()
}

async function main() {
  const dir = arg('--ucd-dir')
  if (!dir) throw new Error('需要 --ucd-dir <目录>（放在任务目录里，不放 /tmp）')
  mkdirSync(dir, { recursive: true })
  const derived = await source(dir, 'DerivedCoreProperties.txt')
  const data = await source(dir, 'UnicodeData.txt')
  const scripts = await source(dir, 'Scripts.txt')

  const hidden = new Set()
  for (const [a, b, prop] of propLines(derived)) {
    if (prop !== 'Default_Ignorable_Code_Point') continue
    for (let cp = a; cp <= b; cp++) hidden.add(cp)
  }
  const names = new Map()
  let rangeStart = -1
  for (const raw of data.split('\n')) {
    if (!raw) continue
    const f = raw.split(';')
    const cp = parseInt(f[0], 16)
    const name = f[1]
    const gc = f[2]
    // UnicodeData 用 <…, First> / <…, Last> 两行表示一整段；这几类里没有成段的，但仍按规范展开。
    if (name.endsWith(', First>')) {
      rangeStart = cp
      continue
    }
    const from = name.endsWith(', Last>') ? rangeStart : cp
    for (let c = from; c <= cp; c++) {
      const pick = gc === 'Cf' || gc === 'Zl' || gc === 'Zp' || (gc === 'Cc' && c !== 0x0a) || (gc === 'Zs' && c !== 0x20)
      if (pick) hidden.add(c)
      if (hidden.has(c) || pick) names.set(c, name === '<control>' ? (f[10] || 'CONTROL') : name)
    }
  }
  hidden.delete(0x0a) // 真实换行照常换行，另显示行号
  // 名称只给表里有的、已分配的码位；Default_Ignorable 里未分配的那些显示为未分配。
  for (const cp of [...names.keys()]) if (!hidden.has(cp)) names.delete(cp)

  const scriptRanges = {}
  for (const s of SCRIPTS) scriptRanges[s] = new Set()
  for (const [a, b, prop] of propLines(scripts)) {
    if (!(prop in scriptRanges)) continue
    for (let cp = a; cp <= b; cp++) scriptRanges[prop].add(cp)
  }

  const ranges = toRanges(hidden)
  const lines = []
  lines.push('// 由 scripts/gen-unicode-hidden.mjs 生成，不要手改。数据来自固定版本的 Unicode 字符数据库，摘要见 UNICODE_SOURCES。')
  lines.push('/* eslint-disable */')
  lines.push(`export const UNICODE_VERSION = '${UNICODE_VERSION}'`)
  lines.push(`export const UNICODE_SOURCES: Record<string, string> = ${JSON.stringify(SOURCES)}`)
  lines.push('/** 要标出来的码位：[起, 止, 起, 止, …]，升序、闭区间。 */')
  lines.push(`export const HIDDEN_RANGES: readonly number[] = [${ranges.map(hex).join(',')}]`)
  lines.push('/** 表里已分配码位的名称。 */')
  lines.push('export const HIDDEN_NAMES: Readonly<Record<number, string>> = {')
  for (const cp of [...names.keys()].sort((x, y) => x - y)) lines.push(`  ${hex(cp)}: ${JSON.stringify(names.get(cp))},`)
  lines.push('}')
  lines.push('/** 混合文字提示参与比较的文字：名称 → [起, 止, …]。 */')
  lines.push('export const SCRIPT_RANGES: Readonly<Record<string, readonly number[]>> = {')
  for (const s of SCRIPTS) lines.push(`  ${s}: [${toRanges(scriptRanges[s]).map(hex).join(',')}],`)
  lines.push('}')
  writeFileSync(outPath, lines.join('\n') + '\n')
  console.log(`已生成 ${outPath}：${ranges.length / 2} 段，${hidden.size} 个码位，${names.size} 个名称`)
}

main().catch((e) => {
  console.error(e instanceof Error ? e.message : e)
  process.exit(1)
})
