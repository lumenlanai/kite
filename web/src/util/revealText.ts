// 授权卡上那段原文的展示（[汇流 DC-5c]，设计 6.4 与 6.12 V2-4）。
//
// 执行与匹配一律用原始字符串，这里只做**可逆**的展示变换：不删字符、不 trim、不做 Unicode 归一化、不静默截断。
// 看不见或不常见的字符换成一个可见的标记（码位写成 ASCII 的「U+202E」），标记带上第几行第几个字符；
// 行首、行尾的空格和连续 3 个以上的空格连同个数一起标出。码位表来自固定版本的 Unicode 数据（unicodeHidden.generated.ts）。
//
// 计数口径：按 Unicode 码位计，行号、列号都从 1 开始；BMP 以外的字符算一个码位；组合字符单独算一个码位。
// 只有真实的换行（U+000A）才换行；字面量的「反斜线 + n」就是两个普通字符。
import { HIDDEN_NAMES, HIDDEN_RANGES, SCRIPT_RANGES } from './unicodeHidden.generated'

export interface RevealMark {
  /** char = 一个看不见或不常见的字符；spaces = 一段需要标出的空格（行首 / 行尾 / 连续 3 个以上）。 */
  kind: 'char' | 'spaces'
  cp: number
  line: number
  col: number
  /** kind=spaces 时是空格个数；kind=char 时为 1。 */
  count: number
  /** Unicode 里的名称；未分配的码位为空。 */
  name: string
  /** kind=spaces 时这段空格在哪：行首 / 行尾 / 行中连续 3 个以上。 */
  where?: 'lead' | 'tail' | 'run'
}

export type RevealSegment = { text: string } | { mark: RevealMark }

export interface RevealLine {
  no: number
  segments: RevealSegment[]
}

export interface MixedWord {
  line: number
  col: number
  word: string
  scripts: string[]
  /** 这个词里每个字符的码位与所属文字（不属于参与比较的文字的为空）。 */
  chars: { cp: number; script: string }[]
}

export interface Revealed {
  lines: RevealLine[]
  marks: RevealMark[]
  mixed: MixedWord[]
}

function inRanges(ranges: readonly number[], cp: number): boolean {
  let lo = 0
  let hi = ranges.length / 2 - 1
  while (lo <= hi) {
    const mid = (lo + hi) >> 1
    if (cp < ranges[mid * 2]) hi = mid - 1
    else if (cp > ranges[mid * 2 + 1]) lo = mid + 1
    else return true
  }
  return false
}

/** 这个码位要不要换成可见标记（换行除外）。 */
function isHiddenCodePoint(cp: number): boolean {
  return cp !== 0x0a && inRanges(HIDDEN_RANGES, cp)
}

export function codePointLabel(cp: number): string {
  return 'U+' + cp.toString(16).toUpperCase().padStart(4, '0')
}

export function codePointName(cp: number): string {
  return HIDDEN_NAMES[cp] ?? ''
}

const SCRIPT_NAMES = Object.keys(SCRIPT_RANGES)
function scriptOf(cp: number): string {
  for (const s of SCRIPT_NAMES) if (inRanges(SCRIPT_RANGES[s], cp)) return s
  return ''
}

const SPACE = 0x20
const WORD = /[\p{L}\p{M}\p{N}_]+/gu

function revealLine(chars: number[], no: number, marks: RevealMark[]): RevealLine {
  const segments: RevealSegment[] = []
  let buf = ''
  const flush = () => {
    if (buf) segments.push({ text: buf })
    buf = ''
  }
  let lead = 0
  while (lead < chars.length && chars[lead] === SPACE) lead++
  let tail = chars.length
  while (tail > lead && chars[tail - 1] === SPACE) tail--
  let i = 0
  while (i < chars.length) {
    const cp = chars[i]
    if (cp === SPACE) {
      let j = i
      while (j < chars.length && chars[j] === SPACE) j++
      const n = j - i
      // 行首、行尾的空格一律标出；中间连续 3 个以上的标出，1～2 个照常显示。
      if (i < lead || j > tail || n > 2) {
        flush()
        const where = i < lead ? 'lead' : j > tail ? 'tail' : 'run'
        const m: RevealMark = { kind: 'spaces', cp: SPACE, line: no, col: i + 1, count: n, name: 'SPACE', where }
        marks.push(m)
        segments.push({ mark: m })
      } else {
        buf += ' '.repeat(n)
      }
      i = j
      continue
    }
    if (isHiddenCodePoint(cp)) {
      flush()
      const m: RevealMark = { kind: 'char', cp, line: no, col: i + 1, count: 1, name: codePointName(cp) }
      marks.push(m)
      segments.push({ mark: m })
    } else {
      buf += String.fromCodePoint(cp)
    }
    i++
  }
  flush()
  return { no, segments }
}

function mixedWords(lineText: string, no: number, out: MixedWord[]) {
  for (const m of lineText.matchAll(WORD)) {
    const word = m[0]
    const chars = [...word].map((c) => {
      const cp = c.codePointAt(0) ?? 0
      return { cp, script: scriptOf(cp) }
    })
    const scripts = [...new Set(chars.map((c) => c.script).filter(Boolean))]
    if (scripts.length < 2) continue
    // 列号按码位计：词前面那段的码位数 + 1。
    const col = [...lineText.slice(0, m.index ?? 0)].length + 1
    out.push({ line: no, col, word, scripts, chars })
  }
}

export function revealText(raw: string): Revealed {
  const marks: RevealMark[] = []
  const mixed: MixedWord[] = []
  const lines = raw.split('\n').map((text, i) => {
    const chars = [...text].map((c) => c.codePointAt(0) ?? 0)
    mixedWords(text, i + 1, mixed)
    return revealLine(chars, i + 1, marks)
  })
  return { lines, marks, mixed }
}

// 单行短文本（电脑名、智能体名、目录）：看不见或不常见的字符换成「⟨U+XXXX⟩」，其余原样。
// 再用首强隔离符（U+2068 … U+2069）包起来，插进句子里时不会把前后的字搅乱顺序。
const FSI = String.fromCodePoint(0x2068)
const PDI = String.fromCodePoint(0x2069)
export function revealInline(s: string): string {
  let out = ''
  for (const c of s) {
    const cp = c.codePointAt(0) ?? 0
    out += isHiddenCodePoint(cp) || cp === 0x0a ? `⟨${codePointLabel(cp)}⟩` : c
  }
  return FSI + out + PDI
}
