// 仅 dev（mock 模式）：对话导航的演示数据与「服务端」切窗口 / 索引（设计前端路）。
// 只被 mockChat.ts 引用（它本身只在 dev + mock 下动态 import），生产构建会摇掉。
// nav-long：约 2000 条、60 轮用户发言，长短悬殊（一句话、整页粘贴、只有图片、带提及、首行超长）；nav-old：同一份内容，没有能力位。
// perf-large：真实大对话的保形脱敏样本，dev 时经 KITE_PERF_FIXTURE 指向本地文件，由 vite 中间件 /__perf/fixture.json 提供，不进仓库。
// i18n-allow-block: 只在 dev 的 mock 分支存在的演示对话正文
import { buildLocalIndex, navWeight } from '../util/chatNav'
import type { ConvIndex, ConvItem } from '../wire/events'

// 与 Go internal/convproj/nav.go、store.go 同一组预算。
export const NAV_INDEX_BUDGET_BYTES = 512 << 10
export const NAV_INDEX_MAX_ENTRIES = 4000
const SNAPSHOT_MAX_ITEMS = 1000
const SNAPSHOT_DEFAULT_ITEMS = 300

/** 可复现的伪随机（同一个种子每次得到同一份对话）。 */
function rng(seed: number) {
  let s = seed >>> 0
  return () => {
    s = (s * 1664525 + 1013904223) >>> 0
    return s / 2 ** 32
  }
}

const ASKS = [
  '帮我看一下登录页为什么偶尔白屏',
  '把发布说明里的版本号核对一遍',
  '这个接口的分页在最后一页多返回了一条，查一下',
  '跑一下单测',
  '好',
  '继续',
  '把对话页的滚动条挪到正文右边，鼠标在两侧空白滚轮也能滚',
  '历史页搜索改成按标题和内容一起搜，结果按最近打开排序，顺便把空状态的文案也对一下，别出现内部字段',
  '中英文案有没有漏翻的地方',
  '这个改动先别合，等我看完调试页',
]
const PARAS = [
  '我先读了一遍现有的实现：滚动元素是整宽的，所以滚动条贴在窗口最右边，和正文隔着一大片空白。',
  '改法是让滚动元素只占「左侧空白 + 正文栏」这么宽，右侧空白单独一层，滚轮事件转发给对话流。',
  '单测和类型检查都过了；视觉门在桌面和窄屏各跑了一遍，没有横向溢出。',
  '这一处的根因是分页游标取的是「小于等于」，最后一页会把上一页的最后一条再带回来一次。',
  '已经按游标去重，前端不再重复；后端的边界我也补了一条用例。',
  '文案逐条核对过：中文 214 条、英文 214 条，两边键一致，没有混入内部字段。',
]
const PASTE_LINE = '2026-11-05T06:12:33Z INFO relay conv.snapshot.request session=s_8d2f… window=latest limit=300 bytes=812345 took=41ms'

function pasteBlock(lines: number): string {
  const out: string[] = []
  for (let i = 0; i < lines; i++) out.push(PASTE_LINE.replace('took=41ms', `took=${30 + ((i * 7) % 50)}ms`))
  return out.join('\n')
}

function longFirstLine(): string {
  return '这是一句特别长的首行，用来看悬停标签被截断以后的省略号是不是落在正确的位置、而且不会把浮层撑宽：' + '对话页刻度导航按每句话之间的对话长度等比例摆放，'.repeat(4)
}

/** 约 2000 条、60 轮用户发言的长对话。 */
export function navLongItems(now = Date.now()): ConvItem[] {
  const r = rng(20261105)
  const items: ConvItem[] = []
  let seq = 0
  const turns = 60
  let at = now - turns * 6 * 60_000
  for (let t = 0; t < turns; t++) {
    const turnId = `nl:turn:${t}`
    const startedAt = at
    const turnIdx = items.length
    items.push({ id: turnId, seq: ++seq, kind: 'turn', at, state: 'done', startedAt, model: 'claude-opus-5-5', effort: 'high' })
    // 用户的话：长短悬殊。
    const u: ConvItem = { id: `nl:u:${t}`, seq: ++seq, kind: 'user', turn: turnId, at, text: ASKS[t % ASKS.length]!, source: 'terminal' }
    if (t % 11 === 3) u.text = pasteBlock(60) // 整页粘贴
    if (t % 13 === 5) {
      // 只有图片
      u.text = ''
      u.source = 'kite'
      u.sender = { kind: 'user', name: '' }
      u.attachments = [{ kind: 'image', path: `/home/demo/notes/.kite/attachments/screenshot-${t}.png`, name: `screenshot-${t}.png`, mime: 'image/png', size: 182_331 }]
    }
    if (t % 17 === 7) {
      // 带提及：线上文本带占位，显示文本是名字。
      u.source = 'kite'
      u.sender = { kind: 'user', name: '' }
      u.text = '在 @lab-box 上把视觉门跑一遍，截图放行动档案'
      u.mentionText = '在 {{kite:machine:m_lab-box|lab-box}} 上把视觉门跑一遍，截图放行动档案'
    }
    if (t === 21) u.text = longFirstLine()
    if (t === 0) u.text = '先通读一遍对话页的现状：滚动、往上翻、浏览器缓存各是怎么做的'
    items.push(u)
    // 别的会话发来的一句（不进刻度）。
    if (t % 19 === 9) items.push({ id: `nl:notice:${t}`, seq: ++seq, kind: 'user', turn: turnId, at: at + 1000, text: '主持：这一路先停在设计，不要动代码', source: 'kite', sender: { kind: 'session', name: '主持', role: 'host' } })
    // 智能体这一轮：几段说明、成组的动作、正文。轮的长度差别很大。
    const heavy = t % 9 === 4 ? 6 : t % 5 === 0 ? 0.3 : 1
    const steps = Math.max(3, Math.round((8 + r() * 40) * heavy))
    for (let s = 0; s < steps; s++) {
      at += 2000 + Math.floor(r() * 8000)
      const pick = r()
      if (pick < 0.12) {
        items.push({ id: `nl:th:${t}:${s}`, seq: ++seq, kind: 'thinking', turn: turnId, at, text: PARAS[s % PARAS.length]!, hidden: false })
      } else if (pick < 0.78) {
        const kinds = ['command', 'read', 'edit', 'search'] as const
        const k = kinds[Math.floor(r() * kinds.length)]!
        const summary = k === 'command' ? { command: `pnpm -C apps/kite-web exec vitest run src/stores/conv.window.test.ts -t "${s}"` } : k === 'search' ? { pattern: 'olderFrom' } : { path: `/home/demo/notes/apps/kite-web/src/components/chat/Chat${['View', 'Pane', 'NavRail', 'Thought'][s % 4]}.vue` }
        items.push({ id: `nl:a:${t}:${s}`, seq: ++seq, kind: 'action', turn: turnId, at, state: 'done', startedAt: at, endedAt: at + 800, actionKind: k, tool: k === 'command' ? 'Bash' : k === 'read' ? 'Read' : k === 'edit' ? 'Edit' : 'Grep', summary, ...(k === 'command' ? { result: { preview: ' ✓ 12 tests passed', bytes: 20, isError: false } } : {}) })
      } else {
        const n = 1 + Math.floor(r() * (heavy > 2 ? 8 : 3))
        const text = Array.from({ length: n }, (_, i) => PARAS[(s + i) % PARAS.length]).join('\n\n')
        items.push({ id: `nl:x:${t}:${s}`, seq: ++seq, kind: 'text', turn: turnId, at, text })
      }
    }
    at += 3000
    items.push({ id: `nl:end:${t}`, seq: ++seq, kind: 'text', turn: turnId, at, text: PARAS[t % PARAS.length]! })
    items[turnIdx] = { ...items[turnIdx]!, endedAt: at, durationMs: at - startedAt }
    at += 60_000 + Math.floor(r() * 120_000)
    // 撤回过的序号留空洞（与 daemon 一致：seq 单调但不连续）。
    if (t % 7 === 2) seq += 3
  }
  return items
}

/** 往后 / 以某条为锚 / 最新一窗：与 daemon 的 window() 同一语义（条数两头封顶，锚之前最多 limit/3）。 */
export function windowOf(all: readonly ConvItem[], w: { beforeSeq?: number; afterSeq?: number; aroundSeq?: number; limit?: number }): { items: ConvItem[]; olderSeq: number; more: boolean; tail: boolean } {
  // ?chatWindow=<n>（≤1500，性能门用）把一窗的上限抬到 n；不带时与 daemon 一致。
  const wanted = typeof location === 'undefined' ? 0 : Math.min(1500, Number(new URLSearchParams(location.search).get('chatWindow')) || 0)
  const limit = Math.min(Math.max(1, w.limit ?? SNAPSHOT_DEFAULT_ITEMS), Math.max(SNAPSHOT_MAX_ITEMS, wanted))
  if (w.aroundSeq) {
    let anchor = -1
    for (let i = 0; i < all.length; i++) if (all[i]!.seq <= w.aroundSeq) anchor = i
    if (anchor < 0) anchor = all.findIndex((x) => x.seq > w.aroundSeq!)
    if (anchor < 0) return { items: [], olderSeq: 0, more: false, tail: false }
    let before = Math.min(Math.floor(limit / 3), anchor)
    let after = Math.min(limit - 1 - before, all.length - 1 - anchor)
    // 一头不够，把余量给另一头。
    before = Math.min(anchor, limit - 1 - after)
    after = Math.min(all.length - 1 - anchor, limit - 1 - before)
    const from = anchor - before
    const to = anchor + after + 1
    const items = all.slice(from, to)
    return { items, olderSeq: from > 0 ? items[0]!.seq : 0, more: to < all.length, tail: false }
  }
  if (w.afterSeq !== undefined && w.afterSeq > 0) {
    const pool = all.filter((x) => x.seq > w.afterSeq!)
    const items = pool.slice(0, limit)
    const more = pool.length > items.length
    const first = all.findIndex((x) => x.seq > w.afterSeq!)
    return { items, olderSeq: first > 0 && items.length ? items[0]!.seq : 0, more, tail: !more }
  }
  const pool = w.beforeSeq !== undefined ? all.filter((x) => x.seq < w.beforeSeq!) : all
  const items = pool.slice(Math.max(0, pool.length - limit))
  return { items, olderSeq: pool.length > items.length ? items[0]!.seq : 0, more: false, tail: w.beforeSeq === undefined }
}

/** 导航索引（与 Go BuildNavIndex 同一预算：先到先停、more=true，用最后一条的 seq 续取）。 */
export function indexOf(all: readonly ConvItem[], sinceSeq = 0): ConvIndex {
  const full = buildLocalIndex(all)
  const entries = []
  let bytes = 0
  let more = false
  for (const e of full.entries) {
    if (e.seq <= sinceSeq) continue
    const cost = new TextEncoder().encode(e.head + (e.att ?? '') + e.id).length + 48
    if (entries.length >= NAV_INDEX_MAX_ENTRIES || (entries.length > 0 && bytes + cost > NAV_INDEX_BUDGET_BYTES)) {
      more = true
      break
    }
    bytes += cost
    entries.push(e)
  }
  return { entries, total: full.total, ...(sinceSeq ? { since: sinceSeq } : {}), ...(more ? { more } : {}) }
}

/** 整段导航长度（mock 内部核对用）。 */
export function totalNav(all: readonly ConvItem[]): number {
  return all.reduce((n, it) => n + navWeight(it), 0)
}

// perf-large：由 vite 中间件提供（本机调试）或性能门的浏览器路由接到仓内样本。夹具可以是 ConvItem[] 或 { items: ConvItem[]; replay?: { ticks } }。
// replay.ticks 是回放的各拍：每拍一批要 upsert 的条目与要撤回的编号（?chatReplay=1 时由演示服务按拍发出）。
export interface PerfReplayTick {
  items: ConvItem[]
  retract?: { id: string }[]
}
let perfItems: ConvItem[] | null = null
let perfTicks: PerfReplayTick[] = []
let perfLoad: Promise<void> | null = null
export function perfReady(): Promise<void> {
  // 性能门把这段（取回并解析整份夹具，真实链路上没有）从首屏时长里单独拆出来看。
  const t0 = performance.now()
  perfLoad ??= fetch('/__perf/fixture.json')
    .then((r) => (r.ok ? r.json() : []))
    .then((j: unknown) => {
      const list = Array.isArray(j) ? j : ((j as { items?: ConvItem[] })?.items ?? [])
      perfItems = (list as ConvItem[]).filter((x) => !x.provisional).sort((a, b) => a.seq - b.seq)
      perfTicks = (j as { replay?: { ticks?: PerfReplayTick[] } } | null)?.replay?.ticks ?? []
      performance.measure?.('kite-mock:fixture', { start: t0 })
    })
    .catch(() => {
      perfItems = []
    })
  return perfLoad
}
export function perfLargeItems(): ConvItem[] {
  return perfItems ?? []
}
export function perfReplayTicks(): PerfReplayTick[] {
  return perfTicks
}
// i18n-allow-block-end
