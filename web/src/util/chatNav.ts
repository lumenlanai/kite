// 对话页刻度导航：导航长度、首行、本地索引与刻度 / 标签的几何。
// 导航长度与首行在 Go（internal/convproj/nav.go）里有同一份实现，两边用同一份金样本（testdata/nav-golden.json）锁死；
// 这里改了公式，那边也要改。刻度的纵向位置按导航长度等比例放，不随加载、图片、展开而跳。
import type { ConvIndexEntry, ConvItem } from '../wire/events'
import type { ChatEntry } from '../components/chat/chatTypes'

export const NAV_HEAD_RUNES = 120
export const NAV_TEXT_CAP = 20000
export const NAV_PROMPT_CAP = 2000

/** 网页侧的导航索引：entries 按 seq 升序；complete=false 表示还在续页；at 是拿到它的时刻。 */
export interface NavIndex {
  entries: ConvIndexEntry[]
  total: number
  complete: boolean
  at: number
}

/** 按 Unicode 码点数（与 Go 的 rune 数一致）数到 cap 为止。 */
export function runeCount(s: string | undefined, cap = Infinity): number {
  if (!s) return 0
  let n = 0
  for (let i = 0; i < s.length && n < cap; i++) {
    const c = s.charCodeAt(i)
    // 高位代理后面跟着低位代理：一个码点占两个 UTF-16 单元。
    if (c >= 0xd800 && c <= 0xdbff && i + 1 < s.length) {
      const d = s.charCodeAt(i + 1)
      if (d >= 0xdc00 && d <= 0xdfff) i++
    }
    n++
  }
  return n
}

/** 一条条目的导航长度（单位：字符当量，约 40 单位一行）。 */
export function navWeight(item: Pick<ConvItem, 'kind' | 'text' | 'attachments' | 'prompt'>): number {
  switch (item.kind) {
    case 'user':
      return 80 + runeCount(item.text, NAV_TEXT_CAP) + 120 * (item.attachments?.length ?? 0)
    case 'text':
      return 40 + runeCount(item.text, NAV_TEXT_CAP)
    case 'waiting':
      return 200 + runeCount(item.prompt, NAV_PROMPT_CAP)
    default:
      // thinking（默认折叠）/ action / note / turn / 未知种类
      return 40
  }
}

// 页面上一行的导航长度按条缓存（XKW6 性能优化 4）：渲染窗每次重算都要给全部缓存行（上千条）估高，
// 正文长的一条按码点数到 20000，不缓存时每帧重数一遍。键是条目 id；命中还要求文字（与附件数）没变，
// 条目改了（流式追加、改写）就重算。条数超过上限整体清空，不按条淘汰。
const WEIGHT_CACHE_MAX = 8192
const weightCache = new Map<string, { src: string | undefined; atts: number; w: number }>()
/** 缓存里重算过几次（单测核对命中与失效用）。 */
export const navWeightStats = { computed: 0 }

/** 页面上一行（ChatEntry）的导航长度：与 navWeight 同一张表，字段取自展示形态。 */
export function navWeightOfEntry(e: ChatEntry): number {
  if (e.kind !== 'user' && e.kind !== 'text' && e.kind !== 'waiting') return 40
  const src = e.kind === 'waiting' ? e.prompt : e.text
  const atts = e.kind === 'user' ? (e.attachments?.length ?? 0) : 0
  const key = `${e.kind}:${e.id}`
  const hit = weightCache.get(key)
  if (hit && hit.atts === atts && (hit.src?.length ?? -1) === (src?.length ?? -1) && hit.src === src) return hit.w
  navWeightStats.computed++
  let w: number
  if (e.kind === 'user') w = navWeight({ kind: 'user', text: e.text, attachments: e.attachments as ConvItem['attachments'] })
  else if (e.kind === 'text') w = navWeight({ kind: 'text', text: e.text })
  else w = navWeight({ kind: 'waiting', prompt: e.prompt })
  if (weightCache.size >= WEIGHT_CACHE_MAX) weightCache.clear()
  weightCache.set(key, { src, atts, w })
  return w
}

// 与 Go strings.TrimSpace（unicode.IsSpace）同一组空白：JS 的 trim 多去 U+FEFF、少去 U+0085，两边会对不上。
const GO_SPACE = new Set([0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x20, 0x85, 0xa0, 0x1680, 0x2000, 0x2001, 0x2002, 0x2003, 0x2004, 0x2005, 0x2006, 0x2007, 0x2008, 0x2009, 0x200a, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000])
function goTrim(s: string): string {
  let a = 0
  let b = s.length
  while (a < b && GO_SPACE.has(s.charCodeAt(a))) a++
  while (b > a && GO_SPACE.has(s.charCodeAt(b - 1))) b--
  return s.slice(a, b)
}

// U+0000–U+001F（含 \r、\t），保留 \n。
// eslint-disable-next-line no-control-regex
const CONTROL = /[\u0000-\u0009\u000b-\u001f]/g

/** 首行：第一条去首尾空白后非空的行，按码点截到 120；截断时 cut=true（不加省略号，界面用 CSS 省略）。 */
export function navHead(text: string | undefined): { head: string; cut: boolean } {
  if (!text) return { head: '', cut: false }
  const clean = text.replace(CONTROL, '')
  for (const raw of clean.split('\n')) {
    const line = goTrim(raw)
    if (!line) continue
    if (runeCount(line, NAV_HEAD_RUNES + 1) <= NAV_HEAD_RUNES) return { head: line, cut: false }
    return { head: [...line].slice(0, NAV_HEAD_RUNES).join(''), cut: true }
  }
  return { head: '', cut: false }
}

/**
 * 只收用户本人发言：sender.kind=user，或未提供发送者但消息来自终端。
 * 别的会话发来的、云鸢 / 主持 / 成员送的（sender.kind ∈ session / system）都不收。Go 侧用同一条件。
 */
export function isOwnUserItem(it: Pick<ConvItem, 'kind' | 'sender' | 'source'>): boolean {
  if (it.kind !== 'user') return false
  if (it.sender) return it.sender.kind === 'user'
  return it.source === 'terminal'
}

/** 索引条目里只留用户本人的（服务端已经过滤过；本地拼进来的条目也走这一道）。 */
export function userOnly<T extends Pick<ConvItem, 'kind' | 'sender' | 'source'>>(entries: readonly T[]): T[] {
  return entries.filter(isOwnUserItem)
}

/** 用一段连续的条目自己算索引（旧版没有能力位时的降级态；只覆盖已加载部分）。items 按 seq 升序。 */
export function buildLocalIndex(items: readonly ConvItem[]): NavIndex {
  const entries: ConvIndexEntry[] = []
  let off = 0
  for (const it of items) {
    if (it.provisional) continue
    if (isOwnUserItem(it)) {
      const { head, cut } = navHead(it.text)
      const atts = it.attachments?.length ?? 0
      const e: ConvIndexEntry = { seq: it.seq, id: it.id, off, head }
      if (it.at) e.at = it.at
      if (cut) e.cut = true
      if (atts) {
        const name = it.attachments![0]!.name
        if (name) e.att = name
        e.atts = atts
      }
      entries.push(e)
    }
    off += navWeight(it)
  }
  return { entries, total: off, complete: true, at: 0 }
}

/** 刻度纵向位置：y = 8 + round(off / total × (track − 2))；total=0 时都放 8。 */
export function tickPositions(offs: readonly number[], total: number, track: number): number[] {
  if (total <= 0) return offs.map(() => 8)
  const span = Math.max(0, track - 2)
  return offs.map((o) => 8 + Math.round((Math.min(Math.max(o, 0), total) / total) * span))
}

/**
 * 标签错开（以刻度为中心成组居中）：ys 是一组按升序的理想中线（刻度中线），输出每条标签的中线，两两间距 ≥ h、都在 [lo, hi] 内。
 * 从上往下逐条入组；与上一组重叠就并成一组，组的中线 = 组内理想中线的平均，组内按 h 等距排开，再夹回 [lo, hi]。
 * 这样被挤开的标签向上下两侧均匀让开，离自己的刻度最近；放不下（n × h > hi − lo + h）时从 lo 起每条间隔 h。
 * 给了 anchor（指针 / 键盘所在那一条的下标）时以它为准：它正对自己的刻度（只在给其余各条留不出位置时才被夹开），
 * 往下的每条取「自己的刻度」与「上一条 + h」的较大者，往上的每条取「自己的刻度」与「下一条 − h」的较小者，都夹在 [lo, hi] 里。
 */
export function spreadLabels(ys: readonly number[], h: number, lo: number, hi: number, anchor?: number): number[] {
  const n = ys.length
  if (!n) return []
  if ((n - 1) * h > hi - lo) return ys.map((_, i) => lo + i * h)
  if (anchor !== undefined && anchor >= 0 && anchor < n) {
    const out = new Array<number>(n)
    out[anchor] = Math.min(Math.max(ys[anchor]!, lo + anchor * h), hi - (n - 1 - anchor) * h)
    for (let k = anchor + 1; k < n; k++) out[k] = Math.min(Math.max(ys[k]!, out[k - 1]! + h), hi - (n - 1 - k) * h)
    for (let k = anchor - 1; k >= 0; k--) out[k] = Math.max(Math.min(ys[k]!, out[k + 1]! - h), lo + k * h)
    return out
  }
  type Group = { from: number; n: number; sum: number; top: number }
  const place = (g: Group) => {
    const top = g.sum / g.n - ((g.n - 1) * h) / 2
    g.top = Math.min(Math.max(top, lo), hi - (g.n - 1) * h)
  }
  const groups: Group[] = []
  for (let i = 0; i < n; i++) {
    const g: Group = { from: i, n: 1, sum: ys[i]!, top: 0 }
    place(g)
    groups.push(g)
    // 与上一组重叠（上一组末条 + h 越过这一组首条）就合并，合并后可能又与更上一组重叠。
    while (groups.length > 1) {
      const b = groups[groups.length - 1]!
      const a = groups[groups.length - 2]!
      if (a.top + a.n * h <= b.top + 1e-9) break
      groups.pop()
      a.n += b.n
      a.sum += b.sum
      place(a)
    }
  }
  const out = new Array<number>(n)
  for (const g of groups) for (let k = 0; k < g.n; k++) out[g.from + k] = g.top + k * h
  return out
}

/** 刻度上的一条：文字 = 首行，首行为空用第一个附件名。 */
export interface NavTick {
  seq: number
  id: string
  text: string
  off: number
}

export function navTicks(entries: readonly ConvIndexEntry[]): NavTick[] {
  return entries.map((e) => ({ seq: e.seq, id: e.id, text: e.head || e.att || '', off: e.off }))
}
