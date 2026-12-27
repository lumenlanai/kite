import { defineStore } from 'pinia'
import { shallowReactive } from 'vue'
import { CONV_FEATURE_NAV_V1, CONV_RECORD_ARRIVAL_WINDOW_MS, CONV_SNAPSHOT_DENIED_SESSION_STARTING, CONV_SNAPSHOT_NEGATIVE_REASONS } from '../wire/events'
import { allowLiveConvCache, dropLiveConvCache, invalidateConvCache, readConvCache, scheduleConvCacheWrite } from '../util/convCache'
import { itemTextBytes } from '../util/convWeight'
import { isOwnUserItem, type NavIndex } from '../util/chatNav'
import type { ConvCompacting, ConvDelta, ConvIndex, ConvItem, ConvLive, ConvRecordMeta, ConvSnapshot, ConvSnapshotDenied, ConvSupport, ConvUnavailableReason } from '../wire/events'

// 对话页的会话状态：daemon 从智能体自己的对话记录投影出来的统一消息（条目按 id 合并、按 seq 排）。
//   · 只有被「观看」的会话才有数据：对话页挂载时 watch，卸载时释放；最后一个观看者走了就退订。
//   · 刷新、重连、版本缺口都用快照（带 requestId）恢复：等快照回来前的直播先缓冲，快照应用后再按版本补上，
//     rev 不大于快照的丢弃——不重复、不丢。纪元（epoch）换了说明投影整体重建过，旧状态一律丢掉重取。
//   · 传输（发 conv.watch / 取快照）由 ws 在初始化时接进来，store 自己不 import ws，免得循环依赖。
//   · 缓存窗：常驻条目是一段连续 seq 区间 [lo, hi]；olderSeq>0 表示 lo 之前还有，newerSeq>0 表示 hi 之后还有
//     （= detached，缓存不含尾部）。超上限时从离视口远的那一端整块卸下。取快照走每会话一条请求队列：同一时刻只有一个在途，
//     相邻两次间隔 ≥ REQUEST_GAP_MS，按 latest > jump > 视口那一侧 > 另一侧 > index 的优先级出队。
const REQUEST_GAP_MS = 1100 // relay 侧每连接每会话 1 秒 1 次，间隔略放宽
export const REQUEST_TIMEOUT_MS = 15000
const FIRST_PAINT_LIMIT = 60
// 限流 / 忙这类瞬时拒绝最多重发几次；服务端没回音不重发（答不了的情形服务端都会回否定码）。
const REQUEST_RETRIES = 3
// 被拒（限流 / 忙）后的退避：第 n 次被拒等 DENIED_BACKOFF_MS * 2^(n-1)。
const DENIED_BACKOFF_MS = 1500
const BUFFER_MAX = 400
// 往上 / 往后一次取多少条。
const PAGE = 200
// 跳转一窗取多少条（锚之前最多 1/3）。
const JUMP_LIMIT = 300
// 常驻上限：条数与文本总字节（按 text / prompt / detail / result.preview 长度估）。
export const CACHE_MAX_ITEMS = 1500
const CACHE_MAX_BYTES = 16 * 1024 * 1024
// 超上限时一次卸多少条；卸完后视口那一侧至少还留多少条。
export const EVICT_CHUNK = 300
export const KEEP_AROUND = 300
// 浏览器缓存只写尾部这么多条（且只在缓存窗含尾部时写）。
const PERSIST_TAIL = 600
// 同一会话的索引刷新间隔。
const INDEX_GAP_MS = 2000
// 记录视图（已结束的对话）：记录还在整理（record_pending）时的自动重取间隔——3 秒后一次，此后每 10 秒，
// 次数由 CONV_RECORD_ARRIVAL_WINDOW_MS 推出：最后一次重读晚于记录到达的时限，用尽仍在整理就落成「读不出来」。
export const RECORD_RETRY_DELAYS_MS = [3000, ...Array<number>(Math.ceil(CONV_RECORD_ARRIVAL_WINDOW_MS / 10_000)).fill(10_000)]

/** 对话来源：live = 进行中，走直播订阅；record = 已结束，只取一份记录快照（没有直播）。 */
export type ConvSource = 'live' | 'record'
const RECORD_PREFIX = 'rec:'
/** 条目表的键：进行中的对话就是会话编号，记录视图加前缀（同一个会话续接前后两种视图互不覆盖）。 */
export function convKey(sessionId: string, source: ConvSource = 'live'): string {
  return source === 'record' ? RECORD_PREFIX + sessionId : sessionId
}
const isRecordKey = (key: string) => key.startsWith(RECORD_PREFIX)
const sessionOfKey = (key: string) => (isRecordKey(key) ? key.slice(RECORD_PREFIX.length) : key)

export type NavState = 'none' | 'loading' | 'ready' | 'unsupported'
/** 视口：可视区的 seq 范围；guardLo / guardHi 是视口上下各 4 屏内的 seq 范围（卸载不碰这一段）。 */
export interface ConvViewport {
  lo: number
  hi: number
  guardLo?: number
  guardHi?: number
}

export interface ConvEntry {
  /** 当前链上的条目，按 seq 升序。 */
  items: ConvItem[]
  epoch: string
  rev: number
  lastSeq: number
  /** 进行中层：开着的这一轮里「已经开始、记录里还没有」的工具（daemon 与 rev 同一刻给出）；没有就是 null。 */
  live: ConvLive | null
  /** 对话级的压缩标记：没有一轮开着时在压缩（空闲时手动 /compact）；有一轮开着时挂在那一轮的条目上，这里是 null。 */
  compacting?: ConvCompacting | null
  /** >0：items 之前还有更早的（下一次往上翻从这个 seq 之前取）。 */
  olderSeq: number
  /** >0：缓存窗之后还有，往后取用 afterSeq = newerSeq（= 缓存最后一条 seq）。 */
  newerSeq: number
  /** newerSeq > 0 的别名：缓存不含尾部。 */
  detached: boolean
  support: ConvSupport | null
  /** 拿到过至少一份快照。 */
  hydrated: boolean
  /** 取快照反复没有回音：界面给「重试」。 */
  loadFailed: boolean
  /** 服务端明确回了「答不了」：离线 / 会话不在 / 这个智能体没有对话能力。 */
  unavailable: ConvUnavailableReason | null
  loadingOlder: boolean
  /** 往后取在途。 */
  loadingNewer: boolean
  /** detached 期间尾部来过新内容（「回到最新」带小圆点）。 */
  tailNew: boolean
  /** 跳转在途 / 失败。 */
  jump: { seq: number; state: 'loading' | 'failed' } | null
  /** 整段对话的导航索引；complete=false 表示还在续页。 */
  nav: NavIndex | null
  navState: NavState
  /** 对话页上报的可视区 seq 范围（卸载据此）。 */
  viewport: ConvViewport | null
  watchers: number
  /** 只在记录视图有值：这段记录的元信息（完整性、来源、结局），记录栏与顶部提示据此画。 */
  record: ConvRecordMeta | null
  /** relay 答过「对话还在启动」：这时没有快照也不算失败，等阶段离开启动中再取（ensureLoaded）。 */
  starting?: boolean
  /** 最近一次最新一窗是从库里读的：之后电脑上的尾巴按 id + 版本并进来，纪元不符 / 版本跳号只重取尾巴。 */
  stored?: boolean
  /** 库里这一页读到的位置：库里 seq 不大于它的条目不会被尾巴的清理删掉。 */
  storedThrough?: number
  fillPending?: boolean
  /** 记录还在整理时已自动重取了几次（到 RECORD_RETRY_DELAYS_MS 的长度就不再自动取，界面给「重试」）。 */
  recordTries: number
  /** 被卸掉的一侧：只有用户在边缘朝那一侧有滚动意图时才放行一次取页（自动预取不再把它取回来）。 */
  prefetchHeld?: { top?: true; bottom?: true }
  /** 对话区的补齐状态：pending = 尾巴 / 入库内容还在补；failed = 补不上，界面给「重试」；缺省 = idle。 */
  sync?: 'idle' | 'pending' | 'failed'
}

export interface SnapshotWindow {
  beforeSeq?: number
  /** 往后取：seq > afterSeq 的一页（回复的 more 表示后面还有）。 */
  afterSeq?: number
  /** 以这条为锚取一窗（与 afterSeq / beforeSeq / sinceRev 互斥）。 */
  aroundSeq?: number
  limit?: number
  /** true = 取已结束对话的记录视图（relay 按记录切窗口，不是 daemon 的直播窗口）。 */
  record?: boolean
  /** 增量：本地已有这个纪元、这个版本之前的内容，只要此后变过的条目（与 beforeSeq 互斥）。 */
  epoch?: string
  sinceRev?: number
  /** 只要电脑上的尾巴：当前轮、进行中层、还没入库的条目与开着的卡。 */
  tail?: boolean
  /** 应答里附带导航索引。 */
  index?: boolean
  /** 只要索引，不要条目窗口。 */
  indexOnly?: boolean
  /** 只要 seq > 它的索引条目（增量 / 续页）。 */
  indexSinceSeq?: number
}

export interface ConvTransport {
  /** 全量替换本连接的对话订阅。 */
  watch(sessionIds: string[]): void
  /** 请求某会话的快照（requestId 用来认回复；不带窗口 = 最新一窗）。 */
  requestSnapshot(sessionId: string, requestId: string, window?: SnapshotWindow): void
}

type ReqKind = 'latest' | 'jump' | 'older' | 'newer' | 'index' | 'tail' | 'fill'
interface Pending {
  kind: ReqKind
  tries: number
  /** latest：整窗替换（回到最新 / 离开尾部后回尾），不发增量、不和旧内容拼。 */
  replace?: boolean
  /** latest：附带索引。 */
  withIndex?: boolean
  /** jump：目标 seq；tail：续取上一份尾巴最后一条之后。 */
  seq?: number
  /** index：不带 since，取全量。 */
  full?: boolean
}
interface Inflight extends Pending {
  requestId: string
  timer: ReturnType<typeof setTimeout>
  since: boolean
}

function newRequestId(): string {
  return globalThis.crypto?.randomUUID?.() ?? `rq_${Date.now()}_${Math.round(Math.random() * 1e9)}`
}

function emptyEntry(): ConvEntry {
  return {
    items: [],
    epoch: '',
    rev: 0,
    lastSeq: 0,
    live: null,
    compacting: null,
    olderSeq: 0,
    newerSeq: 0,
    detached: false,
    support: null,
    hydrated: false,
    loadFailed: false,
    unavailable: null,
    loadingOlder: false,
    loadingNewer: false,
    tailNew: false,
    jump: null,
    nav: null,
    navState: 'none',
    viewport: null,
    watchers: 0,
    record: null,
    recordTries: 0,
    starting: false,
    prefetchHeld: {},
    sync: 'idle',
  }
}

/** 同一条目只接受版本不小于已有的那一份（没有 ver 的按 0）。 */
const newerOrSame = (next: ConvItem, have: ConvItem | undefined) => !have || (next.ver ?? 0) >= (have.ver ?? 0)

/** 把一批条目并进已有的（按 id 去重、同 id 以版本不小的为准），结果按 seq 升序。 */
function mergeItems(base: readonly ConvItem[], incoming: readonly ConvItem[]): ConvItem[] {
  const byId = new Map<string, ConvItem>()
  for (const it of base) byId.set(it.id, it)
  for (const it of incoming) if (newerOrSame(it, byId.get(it.id))) byId.set(it.id, it)
  return [...byId.values()].sort((a, b) => a.seq - b.seq)
}

/** op=compacting 的增量：带 compacting 就设成它，不带就撤除；其余帧不动对话级压缩状态。 */
function compactingPatch(d: ConvDelta): { compacting?: ConvCompacting | null } {
  return d.op === 'compacting' ? { compacting: d.compacting ?? null } : {}
}

/** 变化帧应用到条目表：upsert 按 id 换掉或插入，retract 删掉；live / compacting 只换进行中层 / 压缩状态、不动条目。 */
function applyDelta(items: readonly ConvItem[], d: ConvDelta): ConvItem[] {
  if (d.op === 'live' || d.op === 'compacting' || d.op === 'hide' || d.op === 'stored') return items as ConvItem[]
  if (d.op === 'retract') return items.filter((x) => x.id !== d.id)
  const it = d.item
  if (!it) return items as ConvItem[]
  const at = items.findIndex((x) => x.id === it.id)
  if (at >= 0) {
    if (!newerOrSame(it, items[at])) return items as ConvItem[]
    const next = items.slice()
    next[at] = it
    // seq 一般不变；变了就重排，保证升序。
    return items[at]!.seq === it.seq ? next : next.sort((a, b) => a.seq - b.seq)
  }
  const last = items[items.length - 1]
  if (!last || last.seq < it.seq) return [...items, it]
  return [...items, it].sort((a, b) => a.seq - b.seq)
}

/** 取页门放开一侧。 */
function withoutHeld(h: ConvEntry['prefetchHeld'], side: 'top' | 'bottom'): NonNullable<ConvEntry['prefetchHeld']> {
  return side === 'top' ? (h?.bottom ? { bottom: true } : {}) : h?.top ? { top: true } : {}
}

const hasNav = (s: ConvSupport | null | undefined) => !!s?.features?.includes(CONV_FEATURE_NAV_V1)

/** 钉住、不得卸下的条目：开着的等待 / 提问卡、在跑的动作与轮、跳转目标。 */
function pinnedItem(it: ConvItem, jumpSeq: number | undefined): boolean {
  if (jumpSeq !== undefined && it.seq === jumpSeq) return true
  if (it.kind === 'waiting' && it.state === 'open') return true
  if ((it.kind === 'action' || it.kind === 'turn') && it.state === 'running') return true
  return false
}

export const useConvStore = defineStore('conv', () => {
  const entries = shallowReactive<Record<string, ConvEntry>>({})
  // 非响应式的内部簿记：缓冲、请求队列、在途请求、定时器。
  const buffers = new Map<string, ConvDelta[]>()
  const queues = new Map<string, Pending[]>()
  const inflight = new Map<string, Inflight>()
  // 按会话编号记（不按条目键）：同一会话的 live 和 record 共用一个节拍。
  const lastRequestAt = new Map<string, number>()
  // 等间隔 / 退避的定时器：到点再出队。
  const pumpTimers = new Map<string, ReturnType<typeof setTimeout>>()
  const backoffTimers = new Map<string, ReturnType<typeof setTimeout>>()
  const recordTimers = new Map<string, ReturnType<typeof setTimeout>>()
  // 正在等最新一窗快照的会话（含已经有内容、因为版本缺口重取的）：期间到的直播先缓冲。
  const syncing = new Set<string>()
  // 已经发起过首次取数的对话（对话页挂载期内只发起一次；被答「还在启动」时撤销，等阶段变化后再来）。
  const loadStarted = new Set<string>()
  // 本地内容只来自浏览器缓存、还没被服务端快照对过的对话。
  const fromCache = new Set<string>()
  const pendingHides = new Map<string, { from: number; to: number }[]>()
  const deferredPages = new Map<string, Pending>()
  // 电脑发来的尾巴因「首屏还不是来自库」被暂扣的对话（首屏回来后会再要一次）。
  const tailHeld = new Set<string>()
  // detached 期间：缓冲满了丢过（回尾时改发 latest）/ 遇到过版本缺口（尾部状态已不可信）。
  const bufferLost = new Set<string>()
  const tailStale = new Set<string>()
  // 要尾页却收到整窗、已经为此重取过整窗的对话：拿到真正的尾页前不再重取，避免来回循环。
  const wholeRefetched = new Set<string>()
  // 视口往哪个方向走（决定 older / newer 谁先出队）。
  const scrollDir = new Map<string, 'up' | 'down'>()
  // 索引刷新：上次发出时刻、合并中的定时器、是否要全量。
  const indexAt = new Map<string, number>()
  const indexTimers = new Map<string, ReturnType<typeof setTimeout>>()
  const indexFull = new Set<string>()
  let transport: ConvTransport | null = null
  let lastWatchKey: string | null = null

  function setTransport(next: ConvTransport | null) {
    transport = next
    lastWatchKey = null
  }

  /** 改一个会话的状态：整个对象换新，订阅它的计算属性才会重算。 */
  function patch(sessionId: string, change: Partial<ConvEntry>) {
    const e = entries[sessionId]
    if (e) entries[sessionId] = { ...e, ...change }
  }

  function ensure(sessionId: string): ConvEntry {
    return (entries[sessionId] ??= emptyEntry())
  }

  function watchedIds(): string[] {
    return Object.keys(entries).filter((id) => !isRecordKey(id) && entries[id]!.watchers > 0).sort()
  }

  function syncWatch(force = false) {
    const ids = watchedIds()
    const key = ids.join('\n')
    if (!force && key === lastWatchKey) return
    lastWatchKey = key
    transport?.watch(ids)
  }

  function clearTimer(m: Map<string, ReturnType<typeof setTimeout>>, key: string) {
    const t = m.get(key)
    if (t) clearTimeout(t)
    m.delete(key)
  }

  // 「重新载入」：整窗重取最新一窗并等结果。同一个对话在途时复用同一批等待者；拿到快照以 ok 结算，
  // 超时 / 被拒用尽 / 否定码（离线、会话不在、没有对话能力）以 failed 结算。
  const reloadWaiters = new Map<string, ((r: 'ok' | 'failed') => void)[]>()
  function settleReload(key: string, r: 'ok' | 'failed') {
    const ws = reloadWaiters.get(key)
    if (!ws) return
    reloadWaiters.delete(key)
    for (const w of ws) w(r)
  }

  function clearInflight(key: string) {
    const f = inflight.get(key)
    if (f) clearTimeout(f.timer)
    inflight.delete(key)
    settleHides(key)
    deferredPages.delete(key)
    queues.delete(key)
    clearTimer(pumpTimers, key)
    clearTimer(backoffTimers, key)
    clearTimer(recordTimers, key)
    clearTimer(indexTimers, key)
    indexFull.delete(key)
    syncing.delete(key)
    tailHeld.delete(key)
    wholeRefetched.delete(key)
    releaseHeld(key)
    refreshSync(key)
  }

  /** 取页门全部放开（整窗替换、跳转、回到最新、清空在途时）。 */
  function releaseHeld(key: string) {
    const h = entries[key]?.prefetchHeld
    if (h && (h.top || h.bottom)) patch(key, { prefetchHeld: {} })
  }

  const isPage = (k: ReqKind | undefined) => k === 'tail' || k === 'fill'

  /** 从在途、队列、退避、暂扣的尾巴与留着的页推出对话区的补齐状态；值变了才改。 */
  function refreshSync(key: string) {
    const e = entries[key]
    if (!e) return
    let next: NonNullable<ConvEntry['sync']> = 'idle'
    if (e.hydrated) {
      const def = deferredPages.get(key)
      const busy =
        isPage(inflight.get(key)?.kind) ||
        !!queues.get(key)?.some((p) => isPage(p.kind)) ||
        (backoffTimers.has(key) && !!def && isPage(def.kind)) ||
        tailHeld.has(key)
      if (busy) next = 'pending'
      else if (def && isPage(def.kind) && def.tries >= REQUEST_RETRIES) next = 'failed'
    }
    if ((e.sync ?? 'idle') !== next) patch(key, { sync: next })
  }

  /** 补不上之后点「重试」：把留着的那一页再取一次。 */
  function retrySync(key: string) {
    if (entries[key]?.sync !== 'failed') return
    retryDeferredPage(key, true)
    refreshSync(key)
  }

  // ── 请求队列 ──

  function queued(key: string, kind: ReqKind): Pending | undefined {
    return queues.get(key)?.find((p) => p.kind === kind)
  }
  function pending(key: string, kind: ReqKind): boolean {
    return inflight.get(key)?.kind === kind || !!queued(key, kind)
  }

  /** 入队：同种类只留一个（新的 jump 顶掉旧的；latest 合并替换 / 索引标记；index 全量优先）。 */
  function enqueue(key: string, p: Pending) {
    const q = queues.get(key) ?? []
    const at = q.findIndex((x) => x.kind === p.kind)
    if (at >= 0) {
      const old = q[at]!
      if (p.kind === 'jump') q[at] = p
      else if (p.kind === 'latest') q[at] = { ...old, replace: old.replace || p.replace, withIndex: old.withIndex || p.withIndex }
      else if (p.kind === 'index') q[at] = { ...old, full: old.full || p.full }
    } else q.push(p)
    queues.set(key, q)
    refreshSync(key)
    pump(key)
  }

  function rank(key: string, p: Pending): number {
    if (p.kind === 'latest') return 0
    if (p.kind === 'jump' || p.kind === 'tail' || p.kind === 'fill') return 1
    if (p.kind === 'index') return 4
    const toward = (scrollDir.get(key) ?? 'up') === 'up' ? 'older' : 'newer'
    return p.kind === toward ? 2 : 3
  }

  /** 出队：同一时刻只有一个在途，相邻两次间隔 ≥ REQUEST_GAP_MS。 */
  function pump(key: string) {
    if (inflight.has(key) || pumpTimers.has(key)) return
    const e = entries[key]
    const q = queues.get(key)
    if (!e || e.watchers <= 0 || !transport || !q?.length) return
    const wait = Math.max(0, (lastRequestAt.get(sessionOfKey(key)) ?? 0) + REQUEST_GAP_MS - Date.now())
    if (wait > 0) {
      pumpTimers.set(
        key,
        setTimeout(() => {
          pumpTimers.delete(key)
          pump(key)
        }, wait),
      )
      return
    }
    // 出队时复核：older / newer 的取页门、游标、detached 变了就丢掉这一项，继续出队。
    while (q.length) {
      let best = 0
      for (let i = 1; i < q.length; i++) if (rank(key, q[i]!) < rank(key, q[best]!)) best = i
      const p = q.splice(best, 1)[0]!
      if (!q.length) queues.delete(key)
      if (p.kind === 'older' && (e.prefetchHeld?.top || e.olderSeq <= 0)) {
        patch(key, { loadingOlder: false })
        continue
      }
      if (p.kind === 'newer' && (e.prefetchHeld?.bottom || !e.detached || e.newerSeq <= 0)) {
        patch(key, { loadingNewer: false })
        continue
      }
      send(key, p)
      return
    }
    refreshSync(key)
  }

  function wantIndex(e: ConvEntry, p: Pending): boolean {
    if (e.navState === 'unsupported' && e.support && !hasNav(e.support)) return false
    if (e.support && !hasNav(e.support)) return false
    return !!p.withIndex || e.navState !== 'ready'
  }

  function send(key: string, p: Pending) {
    const e = entries[key]
    if (!e || e.watchers <= 0 || !transport) return
    const requestId = newRequestId()
    lastRequestAt.set(sessionOfKey(key), Date.now())
    let window: SnapshotWindow | undefined
    let since = false
    switch (p.kind) {
      case 'latest': {
        // 本地已有这个纪元的内容（上次浏览器里存下的，或断线前看到的）：只要此后变过的，不整窗重取。
        // 整窗替换（回到最新）与离开尾部的缓存不发增量：增量只描述尾部，并不进离开尾部的缓存。
        since = !p.replace && !e.detached && !e.stored && e.hydrated && !!e.epoch
        const w: SnapshotWindow = since ? { epoch: e.epoch, sinceRev: e.rev } : { limit: FIRST_PAINT_LIMIT }
        if (since && wantIndex(e, p)) {
          w.index = true
          if (e.navState === 'none' || e.navState === 'unsupported') patch(key, { navState: 'loading' })
        }
        window = w
        break
      }
      case 'older':
        window = { beforeSeq: e.olderSeq, limit: PAGE }
        break
      case 'newer':
        window = { afterSeq: e.newerSeq, limit: PAGE }
        break
      case 'jump':
        window = { aroundSeq: p.seq!, limit: JUMP_LIMIT }
        break
      case 'tail':
        window = p.seq ? { tail: true, afterSeq: p.seq } : { tail: true }
        break
      case 'fill':
        window = { afterSeq: e.storedThrough ?? 0, limit: PAGE }
        break
      case 'index': {
        const last = e.nav?.entries[e.nav.entries.length - 1]?.seq ?? 0
        window = { indexOnly: true, ...(!p.full && last > 0 ? { indexSinceSeq: last } : {}) }
        indexAt.set(key, Date.now())
        break
      }
    }
    const timer = setTimeout(() => {
      const cur = inflight.get(key)
      if (!cur || cur.requestId !== requestId) return
      inflight.delete(key)
      if (cur.kind === 'tail' || cur.kind === 'fill') finishPageFailure(key, cur, true)
      else settleFailed(key, cur)
      refreshSync(key)
      pump(key)
    }, REQUEST_TIMEOUT_MS)
    inflight.set(key, { ...p, requestId, timer, since })
    refreshSync(key)
    transport.requestSnapshot(sessionOfKey(key), requestId, isRecordKey(key) ? { ...window, record: true } : window)
  }

  /** 一次请求最终没拿到（超时或被拒用尽）：按种类落状态。 */
  function settleFailed(key: string, f: Pending) {
    settleHides(key)
    const e = entries[key]
    if (!e) return
    switch (f.kind) {
      case 'latest':
        syncing.delete(key)
        settleReload(key, 'failed')
        if (!e.hydrated) patch(key, { loadFailed: true })
        if (e.navState === 'loading' && !e.nav) patch(key, { navState: e.support && !hasNav(e.support) ? 'unsupported' : 'none' })
        break
      case 'older':
        patch(key, { loadingOlder: false })
        break
      case 'newer':
        patch(key, { loadingNewer: false })
        break
      case 'jump':
        if (e.jump && e.jump.seq === f.seq) patch(key, { jump: { seq: f.seq!, state: 'failed' } })
        break
      case 'index':
        break
      case 'tail':
      case 'fill':
        // 尾巴取不到（电脑离线、对话已结束）不影响库里读出的内容。
        syncing.delete(key)
        break
    }
  }

  function finishPageFailure(key: string, f: Pending, transient: boolean) {
    settleFailed(key, f)
    // 重试接着取失败的那一页（保留 seq），次数按页累计，不退回首页重新计数。
    const page: Pending = { kind: f.kind, tries: f.tries, ...(f.seq ? { seq: f.seq } : {}) }
    deferredPages.set(key, page)
    if (f.kind === 'fill') patch(key, { fillPending: true })
    if (!transient || f.tries >= REQUEST_RETRIES) return refreshSync(key)
    clearTimer(backoffTimers, key)
    backoffTimers.set(key, setTimeout(() => {
      backoffTimers.delete(key)
      deferredPages.delete(key)
      if (f.kind === 'tail') syncing.add(key)
      enqueue(key, { ...page, tries: f.tries + 1 })
    }, DENIED_BACKOFF_MS * 2 ** (f.tries - 1)))
    refreshSync(key)
  }

  /** 重发留着的那一页。次数用完（sync=failed）后只有用户点「重试」才再发（force），直播事件与滚动不再自动重发。 */
  function retryDeferredPage(key: string, force = false) {
    const page = deferredPages.get(key)
    if (!page || backoffTimers.has(key) || pending(key, page.kind)) return
    if (!force && page.tries >= REQUEST_RETRIES) return
    deferredPages.delete(key)
    if (page.kind === 'tail') syncing.add(key)
    enqueue(key, page)
    refreshSync(key)
  }

  /**
   * 服务端拒了这次取快照。否定码（离线 / 会话不在 / 没有对话能力）立即落成状态，不重发；
   * 其余是限流 / 正忙 / 排队已满这类暂时性的（未知码同样处理）：latest / jump 按退避重发，用尽仍没拿到就停下；
   * 往上 / 往后 / 索引被拒不重发（下次触发再来）。
   */
  function onSnapshotDenied(d: ConvSnapshotDenied) {
    // 记录视图与直播视图可能同时存在于不同条目里：按在途请求的编号认是哪一个。
    const key = [convKey(d.sessionId, 'record'), d.sessionId].find((k) => {
      const f = inflight.get(k)
      return !!f && (!d.requestId || f.requestId === d.requestId) && (entries[k]?.watchers ?? 0) > 0
    })
    if (!key) return
    const e = entries[key]!
    const f = inflight.get(key)!
    clearTimeout(f.timer)
    inflight.delete(key)
    settleHides(key)
    if (f.kind === 'tail' || f.kind === 'fill') {
      finishPageFailure(key, f, !(CONV_SNAPSHOT_NEGATIVE_REASONS as readonly string[]).includes(d.reason))
      pump(key)
      return
    }
    if (d.reason === CONV_SNAPSHOT_DENIED_SESSION_STARTING) {
      // 对话还在启动：不计重试、不落失败；记下「启动中」，阶段离开启动中时由 ensureLoaded 再取。
      syncing.delete(key)
      if (f.kind === 'latest') settleReload(key, 'failed')
      queues.delete(key)
      loadStarted.delete(key)
      patch(key, { starting: true, loadingOlder: false, loadingNewer: false })
      return
    }
    if ((CONV_SNAPSHOT_NEGATIVE_REASONS as readonly string[]).includes(d.reason)) {
      syncing.delete(key)
      if (f.kind === 'latest') settleReload(key, 'failed')
      queues.delete(key)
      patch(key, { unavailable: d.reason as ConvUnavailableReason, loadingOlder: false, loadingNewer: false, jump: e.jump ? { ...e.jump, state: 'failed' } : null })
      // 记录还在整理：3 秒后再取一次，此后每 10 秒；重读用完仍是「整理中」就落成「读不出来」，由「重试」接手。
      if (d.reason === 'record_pending' && isRecordKey(key) && e.recordTries >= RECORD_RETRY_DELAYS_MS.length) {
        patch(key, { unavailable: 'record_failed' })
      } else if (d.reason === 'record_pending' && isRecordKey(key)) {
        const wait = RECORD_RETRY_DELAYS_MS[e.recordTries]!
        patch(key, { recordTries: e.recordTries + 1 })
        recordTimers.set(
          key,
          setTimeout(() => {
            recordTimers.delete(key)
            const cur = entries[key]
            if (!cur || cur.watchers <= 0 || cur.hydrated) return
            patch(key, { unavailable: null })
            syncing.add(key)
            enqueue(key, { kind: 'latest', tries: 1, withIndex: true })
          }, wait),
        )
      }
      return
    }
    if (f.kind === 'older' || f.kind === 'newer' || f.kind === 'index') {
      settleFailed(key, f)
      pump(key)
      return
    }
    if (f.tries >= REQUEST_RETRIES) {
      settleFailed(key, f)
      pump(key)
      return
    }
    const retry: Pending = { kind: f.kind, tries: f.tries + 1, replace: f.replace, withIndex: f.withIndex, seq: f.seq }
    clearTimer(backoffTimers, key)
    backoffTimers.set(
      key,
      setTimeout(() => {
        backoffTimers.delete(key)
        // 跳转期间又点了别的刻度：旧的这一次不再重发。
        if (retry.kind === 'jump' && entries[key]?.jump?.seq !== retry.seq) return
        enqueue(key, retry)
      }, DENIED_BACKOFF_MS * 2 ** (f.tries - 1)),
    )
    pump(key)
  }

  /** 取最新一窗快照（重连 / 版本缺口 / 首次）；已经在等就不重复。 */
  function requestSnapshot(sessionId: string, opts: { replace?: boolean; withIndex?: boolean } = {}) {
    const e = entries[sessionId]
    if (!e || e.watchers <= 0) return
    if (pending(sessionId, 'latest') && !opts.replace) return
    patch(sessionId, { loadFailed: false, unavailable: null })
    if (opts.replace) releaseHeld(sessionId)
    syncing.add(sessionId)
    enqueue(sessionId, { kind: 'latest', tries: 1, ...opts })
  }

  /** 往上翻：取当前最早一条之前的 PAGE 条。没有更早的、已经在等、或还没拿到第一份时什么都不做。 */
  function loadOlder(id: string, source: ConvSource = 'live', opts: { intent?: boolean } = {}) {
    const key = convKey(id, source)
    retryDeferredPage(key)
    const e = entries[key]
    if (!e || e.watchers <= 0 || !e.hydrated || e.olderSeq <= 0 || e.loadingOlder || pending(key, 'older')) return
    // 被卸掉的一侧：自动预取不取，只有朝这一侧的滚动意图放行一次。
    if (e.prefetchHeld?.top) {
      if (!opts.intent) return
      patch(key, { prefetchHeld: withoutHeld(e.prefetchHeld, 'top') })
    }
    patch(key, { loadingOlder: true })
    enqueue(key, { kind: 'older', tries: 1 })
  }

  /** 往后取（缓存不在尾部时）：取缓存最后一条之后的 PAGE 条。 */
  function loadNewer(id: string, source: ConvSource = 'live', opts: { intent?: boolean } = {}) {
    const key = convKey(id, source)
    retryDeferredPage(key)
    const e = entries[key]
    if (!e || e.watchers <= 0 || !e.hydrated || !e.detached || e.loadingNewer || pending(key, 'newer')) return
    if (e.prefetchHeld?.bottom) {
      if (!opts.intent) return
      patch(key, { prefetchHeld: withoutHeld(e.prefetchHeld, 'bottom') })
    }
    patch(key, { loadingNewer: true })
    enqueue(key, { kind: 'newer', tries: 1 })
  }

  /** 跳到某条（不在缓存窗里的）：以它为锚取一窗；连点只认最后一次。 */
  function jumpTo(id: string, source: ConvSource, seq: number) {
    const key = convKey(id, source)
    const e = entries[key]
    if (!e || e.watchers <= 0 || !e.hydrated) return
    clearTimer(backoffTimers, key)
    releaseHeld(key)
    patch(key, { jump: { seq, state: 'loading' } })
    enqueue(key, { kind: 'jump', tries: 1, seq })
  }

  /** 跳转定位完成 / 用户放弃：收起在途与失败浮条。 */
  function clearJump(id: string, source: ConvSource = 'live') {
    const key = convKey(id, source)
    const e = entries[key]
    if (!e?.jump) return
    const q = queues.get(key)
    if (q) queues.set(key, q.filter((p) => p.kind !== 'jump'))
    patch(key, { jump: null })
  }

  /** 离开尾部后「回到最新」：整窗替换成最新一窗。不在 detached 时什么都不做（界面自己滚到底）。 */
  function backToLatest(id: string, source: ConvSource = 'live') {
    const key = convKey(id, source)
    const e = entries[key]
    if (!e || !e.detached) return
    requestSnapshot(key, { replace: true })
  }

  /** 对话页上报可视区：记方向、按需卸载远端。 */
  function setViewport(id: string, source: ConvSource, vp: ConvViewport) {
    const key = convKey(id, source)
    const e = entries[key]
    if (!e) return
    const was = e.viewport
    if (was && was.lo === vp.lo && was.hi === vp.hi && was.guardLo === vp.guardLo && was.guardHi === vp.guardHi) return
    if (was) {
      if (vp.lo < was.lo) scrollDir.set(key, 'up')
      else if (vp.hi > was.hi) scrollDir.set(key, 'down')
    }
    // 视口只给卸载判断用，界面不读：原地记下，不换整条缓存对象——换了对话页会整份重建行，
    // 渲染窗重算又会再上报视口，一轮刷新里来回触发（性能门 P-2 实测：递归更新超限）。
    e.viewport = vp
    evictFar(key)
  }

  function dropQueued(key: string, kind: ReqKind) {
    const q = queues.get(key)
    if (!q) return
    const rest = q.filter((p) => p.kind !== kind)
    if (rest.length) queues.set(key, rest)
    else queues.delete(key)
  }

  /** 缓存超上限：从离视口远的那一端整块卸 EVICT_CHUNK 条；被卸的块整块在保护段之外、不含钉住的条目，卸完那一侧至少还留 KEEP_AROUND 条。 */
  function evictFar(key: string) {
    const e = entries[key]
    if (!e) return
    let items = e.items
    let bytes = 0
    for (const it of items) bytes += itemTextBytes(it)
    if (items.length <= CACHE_MAX_ITEMS && bytes <= CACHE_MAX_BYTES) return
    const vp = e.viewport
    const last = items[items.length - 1]?.seq ?? 0
    const lo = vp?.lo ?? (e.detached ? (items[0]?.seq ?? 0) : last)
    const hi = vp?.hi ?? lo
    const guardLo = Math.min(vp?.guardLo ?? lo, lo)
    const guardHi = Math.max(vp?.guardHi ?? hi, hi)
    const jumpSeq = e.jump?.seq
    let olderSeq = e.olderSeq
    let newerSeq = e.newerSeq
    let changed = false
    let evictedTop = false
    let evictedBottom = false
    while (items.length > CACHE_MAX_ITEMS || bytes > CACHE_MAX_BYTES) {
      let before = 0
      while (before < items.length && items[before]!.seq < lo) before++
      let after = 0
      while (after < items.length && items[items.length - 1 - after]!.seq > hi) after++
      const topOk = () => {
        if (before - EVICT_CHUNK < KEEP_AROUND) return false
        const chunk = items.slice(0, EVICT_CHUNK)
        return chunk[chunk.length - 1]!.seq < guardLo && !chunk.some((it) => pinnedItem(it, jumpSeq))
      }
      const bottomOk = () => {
        if (after - EVICT_CHUNK < KEEP_AROUND) return false
        const chunk = items.slice(-EVICT_CHUNK)
        return chunk[0]!.seq > guardHi && !chunk.some((it) => pinnedItem(it, jumpSeq))
      }
      // 先卸离视口远的那一端。
      const order: ('top' | 'bottom')[] = before >= after ? ['top', 'bottom'] : ['bottom', 'top']
      const side = order.find((s) => (s === 'top' ? topOk() : bottomOk()))
      if (!side) break
      const gone = side === 'top' ? items.slice(0, EVICT_CHUNK) : items.slice(-EVICT_CHUNK)
      for (const it of gone) bytes -= itemTextBytes(it)
      if (side === 'top') {
        items = items.slice(EVICT_CHUNK)
        olderSeq = items[0]!.seq
        evictedTop = true
      } else {
        items = items.slice(0, -EVICT_CHUNK)
        newerSeq = items[items.length - 1]!.seq
        evictedBottom = true
      }
      changed = true
    }
    if (!changed) return
    // 被卸的一侧挂上取页门，并撤掉这一侧已排队、还没发出的预取；同一次 patch，不留中间态。
    const change: Partial<ConvEntry> = { items, olderSeq, newerSeq, detached: newerSeq > 0 }
    const held = { ...e.prefetchHeld }
    if (evictedTop) {
      held.top = true
      dropQueued(key, 'older')
      change.loadingOlder = false
    }
    if (evictedBottom) {
      held.bottom = true
      dropQueued(key, 'newer')
      change.loadingNewer = false
    }
    change.prefetchHeld = held
    patch(key, change)
  }

  /** 把当前内容排进浏览器缓存的写入队列（节流在缓存层）。只有缓存含尾部时才写，且只写尾部最多 PERSIST_TAIL 条。 */
  function persist(key: string) {
    const e = entries[key]
    if (!e || !e.hydrated || !e.epoch || !e.items.length || e.detached) return
    scheduleConvCacheWrite(sessionOfKey(key), isRecordKey(key) ? 'record' : 'live', () => {
      const cur = entries[key]
      if (!cur || !cur.hydrated || !cur.epoch || cur.detached) return null
      const cut = cur.items.length > PERSIST_TAIL
      const items = cut ? cur.items.slice(-PERSIST_TAIL) : cur.items
      const olderSeq = cut ? items[0]!.seq : cur.olderSeq
      return { epoch: cur.epoch, rev: cur.rev, lastSeq: cur.lastSeq, olderSeq, support: cur.support, items, record: cur.record,
        stored: cur.stored, storedThrough: cur.storedThrough }
    })
  }

  /** 第一次看某段对话：先用浏览器里存的那份立刻显示，再只向服务端要此后变过的；没有缓存就整窗取。 */
  function startLoad(key: string) {
    const e = entries[key]
    if (!e || e.hydrated) {
      requestSnapshot(key, { withIndex: true })
      return
    }
    void readConvCache(sessionOfKey(key), isRecordKey(key) ? 'record' : 'live').then((c) => {
      const cur = entries[key]
      if (!cur || cur.watchers <= 0) return
      if (c && !cur.hydrated) {
        fromCache.add(key)
        patch(key, {
          items: c.items,
          epoch: c.epoch,
          rev: c.rev,
          lastSeq: c.lastSeq,
          olderSeq: c.olderSeq,
          support: c.support,
          record: c.record ?? null,
          stored: c.stored,
          storedThrough: c.storedThrough,
          live: null,
          compacting: null,
          hydrated: true,
        })
      }
      requestSnapshot(key, { withIndex: true })
    })
  }

  /**
   * 首次取数的唯一入口（对话页首开与切回走同一条）：已经取过 / 在取 / 已有内容时什么都不做。
   * 对话还在启动时调用方不调它；启动好了再调（被 relay 答「还在启动」的那一次不算数）。
   */
  function ensureLoaded(id: string, source: ConvSource = 'live') {
    const key = convKey(id, source)
    const e = entries[key]
    if (!e || e.watchers <= 0 || loadStarted.has(key) || (e.hydrated && !e.loadFailed)) return
    loadStarted.add(key)
    startLoad(key)
  }

  /** 对话页挂载时调用；返回释放函数。第一个观看者出现时订阅（取数走 ensureLoaded）。 */
  function watch(id: string, source: ConvSource = 'live'): () => void {
    const sessionId = convKey(id, source)
    const e = ensure(sessionId)
    patch(sessionId, { watchers: e.watchers + 1 })
    syncWatch()
    let released = false
    return () => {
      if (released) return
      released = true
      const now = entries[sessionId]
      if (!now) return
      const watchers = Math.max(0, now.watchers - 1)
      if (watchers === 0) {
        // 没人看了：丢掉模型与在途请求，下次再看重新取快照（不留过期内容）。
        clearInflight(sessionId)
        buffers.delete(sessionId)
        bufferLost.delete(sessionId)
        tailStale.delete(sessionId)
        fromCache.delete(sessionId)
        scrollDir.delete(sessionId)
        loadStarted.delete(sessionId)
        delete entries[sessionId]
      } else {
        patch(sessionId, { watchers })
      }
      syncWatch()
    }
  }

  /** 重连后：重发订阅，并为每个还在看的会话重新取快照。离开尾部的缓存不重取（尾部状态记为不可信，回尾时走整窗）。 */
  function resync() {
    syncWatch(true)
    for (const id of watchedIds()) {
      const e = entries[id]!
      clearInflight(id)
      patch(id, { loadingOlder: false, loadingNewer: false, jump: e.jump ? { ...e.jump, state: 'failed' } : null })
      if (e.detached) {
        tailStale.add(id)
        buffers.delete(id)
        continue
      }
      requestSnapshot(id, { withIndex: true })
    }
    // 记录视图没有直播，断线不会让它过期；只有还没取到的才重取。
    for (const id of Object.keys(entries)) {
      const e = entries[id]!
      if (isRecordKey(id) && e.watchers > 0 && !e.hydrated && !e.unavailable) {
        clearInflight(id)
        requestSnapshot(id, { withIndex: true })
      }
    }
  }

  function bufferDelta(sessionId: string, d: ConvDelta) {
    const buf = buffers.get(sessionId) ?? []
    if (buf.length >= BUFFER_MAX) {
      // 满了丢最旧的；离开尾部时记下来，回尾时整窗重取。
      buf.shift()
      bufferLost.add(sessionId)
    }
    buf.push(d)
    buffers.set(sessionId, buf)
  }

  /** 把缓冲里的变化按版本补上；中间缺了就停下重新取快照。 */
  function flushBuffer(sessionId: string) {
    const buf = buffers.get(sessionId)
    buffers.delete(sessionId)
    if (!buf) return
    for (const d of buf.sort((a, b) => (a.rev ?? 0) - (b.rev ?? 0))) {
      const r = applyOne(sessionId, d)
      if (r === 'gap') {
        refetchLive(sessionId)
        return
      }
    }
  }

  // ── 索引 ──

  /** 并入一份索引应答：since=0 整份换新；否则 seq > since 的换成新的、追加。total 整体换新。 */
  function applyIndex(key: string, idx: ConvIndex) {
    const e = entries[key]
    if (!e) return
    const since = idx.since ?? 0
    const incoming = idx.entries ?? []
    let list = since > 0 && e.nav ? e.nav.entries.filter((x) => x.seq <= since) : []
    if (since > 0 && list.length && incoming.length) {
      const seen = new Set(incoming.map((x) => x.seq))
      list = list.filter((x) => !seen.has(x.seq))
    }
    const merged = [...list, ...incoming].sort((a, b) => a.seq - b.seq)
    patch(key, { nav: { entries: merged, total: idx.total, complete: !idx.more, at: Date.now() }, navState: 'ready' })
    // 超预算没给完：用最后一条续取。
    if (idx.more) enqueue(key, { kind: 'index', tries: 1 })
  }

  /** 一轮结束 / 来了新的用户发言 / 撤回了索引里的条目：刷新索引（同一会话间隔 ≥ INDEX_GAP_MS，合并成一次）。 */
  function scheduleIndex(key: string, full = false) {
    const e = entries[key]
    if (!e || e.navState !== 'ready' || !hasNav(e.support)) return
    if (full) indexFull.add(key)
    if (indexTimers.has(key)) return
    const wait = Math.max(0, (indexAt.get(key) ?? 0) + INDEX_GAP_MS - Date.now())
    indexTimers.set(
      key,
      setTimeout(() => {
        indexTimers.delete(key)
        const all = indexFull.delete(key)
        indexAt.set(key, Date.now())
        enqueue(key, { kind: 'index', tries: 1, full: all })
      }, wait),
    )
  }

  /** 回复里的能力位决定索引走不走得通：没有能力位 = 旧版，落成降级态。 */
  function settleNavSupport(key: string, support: ConvSupport | null | undefined) {
    const e = entries[key]
    if (!e || !support) return
    if (!hasNav(support)) {
      if (e.navState !== 'unsupported' || e.nav) patch(key, { navState: 'unsupported', nav: null })
    }
  }

  // ── 快照 ──

  function onSnapshot(raw: ConvSnapshot) {
    // 带编号的回复投给发出这次请求的条目（记录视图或直播视图），不按回包里有没有记录元信息猜；
    // 不带编号的是电脑在观看者出现时主动发来的直播尾巴。
    const key = (raw.requestId && [convKey(raw.sessionId, 'record'), raw.sessionId].find((k) => inflight.get(k)?.requestId === raw.requestId)) || raw.sessionId
    const snap = { ...raw, sessionId: key }
    const e = entries[key]
    if (!e || e.watchers <= 0) return
    if (e.starting) patch(key, { starting: false })
    const f = inflight.get(key)
    // 带 requestId 的回复必须是自己发的那一次；不带的是 daemon 在观看者出现时广播的一份（只描述尾部）。
    if (snap.requestId) {
      if (!f || f.requestId !== snap.requestId) return
      clearTimeout(f.timer)
      inflight.delete(key)
    } else if (!snap.tail && f?.kind === 'latest' && fromCache.has(key)) {
      // The explicit first page is authoritative for a persisted prefix.
      return
    } else if (e.detached) {
      // 缓存不在尾部：尾部的一窗并不进来，只记下尾部有变化。
      tailStale.add(key)
      return
    } else if (!snap.tail && e.stored) {
      // 走库的对话：电脑主动推的整窗只含它续读之后的条目，落地会冲掉已显示的历史。只当作状态变了，重取尾巴；
      // 此前尾巴重试用完停在失败的，从头计次再要一次。
      const def = deferredPages.get(key)
      if (def?.kind === 'tail' && def.tries >= REQUEST_RETRIES) deferredPages.delete(key)
      requestTail(key)
      refreshSync(key)
      return
    }
    const kind: ReqKind = snap.requestId && f ? f.kind : 'latest'
    try {
      if (snap.support) settleNavSupport(key, snap.support)
      if (snap.index && hasNav(snap.support)) applyIndex(key, snap.index)
      // 电脑发来的尾巴（主动发来的与自己要的）不走最新一窗的整窗逻辑。
      if (snap.tail || kind === 'tail') return onTail(key, snap, kind === 'tail' ? f : undefined)
      switch (kind) {
        case 'fill':
          return onFill(key, snap)
        case 'older':
          return onOlder(key, snap)
        case 'newer':
          return onNewer(key, snap)
        case 'jump':
          return onJump(key, snap, f!)
        case 'index':
          return
        default: {
          // 库里读出的首屏：先记下读到哪（缓冲里补上的直播按走库的规则处理），对话在进行时再向电脑要尾巴。
          if (!snap.delta) {
            deferredPages.delete(key)
            patch(key, { stored: !!snap.stored, storedThrough: snap.stored ? (snap.storedThrough ?? 0) : 0, fillPending: false })
          }
          onLatest(key, snap, raw, f && f.requestId === snap.requestId ? f : undefined)
          if (snap.stored && !isRecordKey(key)) requestTail(key)
          const current = entries[key]
          const firstIndex: Pending = { kind: 'index', tries: 1, full: true }
          if (!snap.delta && current && wantIndex(current, firstIndex)) enqueue(key, firstIndex)
        }
      }
    } finally {
      if (snap.requestId) settleHides(key)
      refreshSync(key)
      pump(key)
    }
  }

  /** 向电脑要尾巴：当前轮、进行中层、还没入库的条目与开着的卡。尾巴回来之前的直播先缓冲。 */
  function requestTail(key: string) {
    const e = entries[key]
    if (!e || e.watchers <= 0 || pending(key, 'tail')) return
    // 正在退避的尾巴页算已有请求，由退避计时器负责重发，这期间的增量只缓冲；次数用完后也不再自动重发，
    // 否则直播增量会以 tries=1 重新入队，绕过「最多 3 次」的上限。
    const def = deferredPages.get(key)
    if (def?.kind === 'tail' && (backoffTimers.has(key) || def.tries >= REQUEST_RETRIES)) return
    syncing.add(key)
    enqueue(key, { kind: 'tail', tries: 1 })
  }

  /** 直播出现缺口 / 纪元不符：走库的对话只重取尾巴，其余整窗重取。 */
  function refetchLive(key: string) {
    if (entries[key]?.stored) requestTail(key)
    else requestSnapshot(key)
  }

  /** 尾巴并进库里读出的首屏：同一条目按 id + 版本取新；电脑上已不存在的未入库条目删掉；库里比首屏走得更远就补一页。 */
  function onTail(key: string, snap: ConvSnapshot, f?: Pending) {
    const e = entries[key]!
    syncing.delete(key)
    if (!snap.tail) {
      // 电脑端中途不再入库时回的是整窗：重取一次整窗，不让画面停在旧内容上。
      if (e.stored && !e.detached && !wholeRefetched.has(key)) {
        wholeRefetched.add(key)
        requestSnapshot(key, { replace: true })
      }
      return
    }
    wholeRefetched.delete(key)
    if (e.detached) {
      tailStale.add(key)
      return
    }
    // 库里的首屏还没到：尾巴先不落地，首屏回来后会再要一次（这段时间对话区显示「正在加载最新内容」）。
    if (!e.stored) {
      tailHeld.add(key)
      refreshSync(key)
      return
    }
    const incoming = snap.items ?? []
    const inTail = new Set(incoming.map((x) => x.id))
    const through = snap.through ?? 0
    // 尾巴一帧有上限：续取的一份只描述上一份最后一条之后，没取完（more）时其后的条目留给下一份。
    const from = f?.seq ?? 0
    const last = incoming[incoming.length - 1]?.seq ?? from
    // 首份尾页带着全部还开着的等待卡（装不下的排在 last 之后）：没带上的那张已经撤掉了，不因位置靠前而留下。
    const gone = (x: ConvItem) => !from && x.kind === 'waiting' && x.state === 'open' && !inTail.has(x.id) && !(snap.more && x.seq > last)
    const kept = e.items.filter((x) => !gone(x) && (x.seq <= Math.max(through, e.storedThrough ?? 0, from) || (!!snap.more && x.seq > last) || inTail.has(x.id)))
    let items = mergeItems(kept, incoming)
    if (snap.turn) items = mergeItems(items, [snap.turn])
    patch(key, {
      items,
      epoch: snap.epoch,
      rev: snap.rev,
      lastSeq: Math.max(e.lastSeq, snap.lastSeq),
      live: snap.live ?? null,
      compacting: snap.compacting ?? null,
      support: snap.support ?? e.support,
      loadFailed: false,
      unavailable: null,
    })
    flushBuffer(key)
    if (snap.more && last > from && !pending(key, 'tail')) enqueue(key, { kind: 'tail', tries: 1, seq: last })
    if (through > (e.storedThrough ?? 0) && !pending(key, 'fill')) enqueue(key, { kind: 'fill', tries: 1 })
    evictFar(key)
    persist(key)
    refreshSync(key)
  }

  /** 补库里首屏之后新入库的一页；没取完接着取。 */
  function onFill(key: string, snap: ConvSnapshot) {
    const e = entries[key]!
    const got = snap.items ?? []
    const have = e.storedThrough ?? 0
    const last = got[got.length - 1]?.seq ?? have
    if (snap.more && last <= have) {
      deferredPages.set(key, { kind: 'fill', tries: 1 })
      patch(key, { fillPending: true })
      refreshSync(key)
      return
    }
    // 只有从已入库位置起连续读到才前进：前面还有没读到的条目（olderSeq）的一页不推进，等下一个事件或滚动再补；
    // 读到底（more=false）才认库里记下的位置。
    const contiguous = !snap.olderSeq
    patch(key, {
      items: mergeItems(e.items, got),
      storedThrough: !contiguous ? have : snap.more ? last : Math.max(have, snap.storedThrough ?? 0, last),
      fillPending: !contiguous,
    })
    if (!contiguous) deferredPages.set(key, { kind: 'fill', tries: 1 })
    else if (snap.more) enqueue(key, { kind: 'fill', tries: 1 })
    evictFar(key)
    persist(key)
    refreshSync(key)
  }

  function onOlder(key: string, snap: ConvSnapshot) {
    const e = entries[key]!
    // 往上翻的一页不带当前轮，进行中层不动。
    patch(key, { items: mergeItems(e.items, snap.items ?? []), olderSeq: snap.olderSeq ?? 0, loadingOlder: false })
    evictFar(key)
    persist(key)
  }

  /** 回到尾部（往后取到底 / 跳转一窗到底）：版本对齐到快照，缓冲按版本补上；尾部状态不可信时改发整窗。 */
  function reattach(key: string, snap: ConvSnapshot) {
    patch(key, { newerSeq: 0, detached: false, tailNew: false, rev: snap.rev, lastSeq: snap.lastSeq })
    if (bufferLost.has(key) || tailStale.has(key)) {
      bufferLost.delete(key)
      tailStale.delete(key)
      buffers.delete(key)
      requestSnapshot(key, { replace: true })
      return
    }
    flushBuffer(key)
    // 往后取 / 跳转的一窗不带当前轮与进行中层：回尾后要一份此后变过的（带上它们）。
    requestSnapshot(key)
  }

  function onNewer(key: string, snap: ConvSnapshot) {
    const e = entries[key]!
    const items = mergeItems(e.items, snap.items ?? [])
    if (snap.more) {
      patch(key, { items, newerSeq: items[items.length - 1]?.seq ?? e.newerSeq, detached: true, loadingNewer: false })
    } else {
      patch(key, { items, loadingNewer: false })
      reattach(key, snap)
    }
    evictFar(key)
    persist(key)
  }

  function onJump(key: string, snap: ConvSnapshot, f: Inflight) {
    const e = entries[key]!
    // 连点：只认最后一次；用户放弃了就不并。
    if (!e.jump || e.jump.seq !== f.seq) return
    const win = snap.items ?? []
    if (!win.length) {
      patch(key, { jump: { seq: f.seq!, state: 'failed' } })
      return
    }
    const a = win[0]!.seq
    const b = win[win.length - 1]!.seq
    const lo = e.items[0]?.seq ?? Infinity
    const hi = e.items[e.items.length - 1]?.seq ?? -Infinity
    // 与当前缓存窗相交或相邻：合并；否则整段替换（高度账本随行键一起换）。
    const touches = e.items.length > 0 && a <= hi + 1 && b >= lo - 1
    if (touches) {
      const items = mergeItems(e.items, win)
      const olderSeq = a < lo ? (snap.olderSeq ?? 0) : e.olderSeq
      if (!e.detached) {
        patch(key, { items, olderSeq })
      } else if (b >= hi && !snap.more) {
        patch(key, { items, olderSeq })
        reattach(key, snap)
      } else {
        patch(key, { items, olderSeq, newerSeq: Math.max(hi, b), detached: true })
      }
    } else {
      const detached = !!snap.more
      releaseHeld(key)
      patch(key, { items: [...win], olderSeq: snap.olderSeq ?? 0, newerSeq: detached ? b : 0, detached, tailNew: detached ? e.tailNew : false })
      if (!detached) reattach(key, snap)
    }
    evictFar(key)
    persist(key)
  }

  function onLatest(key: string, snap: ConvSnapshot, raw: ConvSnapshot, f: Inflight | undefined) {
    const e = entries[key]!
    // 本地内容是否只来自浏览器缓存（还没被服务端的快照对过）：只有这种内容在「要增量却回整窗」时才整份丢掉。
    const cacheOnly = fromCache.delete(key)
    syncing.delete(key)
    tailHeld.delete(key)
    settleReload(key, 'ok')
    const items = snap.items ?? []
    if (f?.replace || e.detached) {
      // 回到最新：整窗替换，缓存回到尾部。
      bufferLost.delete(key)
      tailStale.delete(key)
      releaseHeld(key)
      const merged = snap.turn ? mergeItems([...items].sort((x, y) => x.seq - y.seq), [snap.turn]) : [...items].sort((x, y) => x.seq - y.seq)
      patch(key, {
        items: merged,
        epoch: snap.epoch,
        rev: snap.rev,
        lastSeq: snap.lastSeq,
        live: snap.live ?? null,
        compacting: snap.compacting ?? null,
        olderSeq: snap.olderSeq ?? 0,
        newerSeq: 0,
        detached: false,
        tailNew: false,
        support: snap.support ?? e.support,
        hydrated: true,
        loadFailed: false,
        unavailable: null,
        record: raw.record ?? e.record,
      })
      flushBuffer(key)
      persist(key)
      return
    }
    if (snap.delta) {
      // 增量应答：只含此后变过的条目和撤回的编号，并进本地已有的内容。纪元对不上就丢掉本地内容整窗重取。
      if (!(e.hydrated && e.epoch === snap.epoch)) {
        // 纪元对不上：旧内容不再可信，但不清空——屏幕上先留着，整窗取回来再一次换掉，用户正在看的位置不会被抽走。
        patch(key, { nav: null, navState: 'none' })
        requestSnapshot(key, { replace: true, withIndex: true })
        return
      }
      const gone = new Set(snap.retracted ?? [])
      let next = mergeItems(gone.size ? e.items.filter((x) => !gone.has(x.id)) : e.items, items)
      if (snap.turn) next = mergeItems(next, [snap.turn])
      patch(key, {
        items: next,
        rev: snap.rev,
        lastSeq: snap.lastSeq,
        live: snap.live ?? null,
        compacting: snap.compacting ?? null,
        support: snap.support ?? e.support,
        loadFailed: false,
        unavailable: null,
        record: raw.record ?? e.record,
      })
      flushBuffer(key)
      evictFar(key)
      persist(key)
      return
    }
    // 要的是增量、回的是整窗（纪元换了、变化太多、服务端不支持增量）：整份替换，不和旧内容拼。
    // 已经被服务端快照对过的内容，同纪元下窗口之前的部分照留（用户往上翻加载过的更早页不能丢）；只有缓存里读出来的才整份换。
    const sameEpoch = e.hydrated && (e.epoch === snap.epoch || (!!snap.stored && e.stored)) &&
      !(cacheOnly && (snap.stored || (f?.since && f.requestId === snap.requestId)))
    if (e.hydrated && e.epoch && e.epoch !== snap.epoch && e.nav) patch(key, { nav: null, navState: snap.index ? 'ready' : 'none' })
    let merged: ConvItem[]
    let olderSeq: number
    if (sameEpoch && items.length) {
      // 同一纪元：窗口范围内不在快照里的旧条目是被撤回了；窗口之前的保留。
      const from = items[0]!.seq
      merged = mergeItems(e.items.filter((x) => x.seq < from), items)
      olderSeq = e.olderSeq && e.olderSeq < from ? e.olderSeq : (snap.olderSeq ?? 0)
    } else {
      merged = [...items].sort((a, b) => a.seq - b.seq)
      olderSeq = snap.olderSeq ?? 0
    }
    // 最近一轮的开头可能落在窗口之外（长轮）：补进来，页面才认得出「这一轮还在跑」；已有的旧副本以快照里的为准。
    if (snap.turn) merged = mergeItems(merged, [snap.turn])
    patch(key, {
      items: merged,
      epoch: snap.epoch,
      rev: snap.rev,
      lastSeq: snap.lastSeq,
      // 快照里没有 live = 此刻没有开着的轮，进行中层为空。
      live: snap.live ?? null,
      compacting: snap.compacting ?? null,
      olderSeq,
      support: snap.support ?? null,
      hydrated: true,
      loadFailed: false,
      unavailable: null,
      record: raw.record ?? e.record,
    })
    flushBuffer(key)
    evictFar(key)
    persist(key)
  }

  /** 应用一条变化：'applied' 已应用 / 'stale' 比快照旧丢弃 / 'gap' 中间缺了 / 'epoch' 纪元换了。 */
  function applyOne(sessionId: string, d: ConvDelta): 'applied' | 'stale' | 'gap' | 'epoch' {
    const e = entries[sessionId]
    if (!e) return 'stale'
    // hide / stored 不带纪元与版本，不走这里；没有版本的帧不参与连续性判断。
    if (d.rev === undefined) return 'stale'
    if (e.epoch && d.epoch !== e.epoch) return 'epoch'
    if (d.rev <= e.rev) return 'stale'
    if (d.rev > e.rev + 1) return 'gap'
    const seq = d.op === 'upsert' && d.item ? d.item.seq : e.lastSeq
    indexTriggers(sessionId, e, d)
    if (e.detached) {
      // 缓存不在尾部：缓存里有的（同 id 或 seq ≤ hi）照常更新；尾部来的新内容只推进版本、记一笔，帧留进缓冲，回尾时按版本补上。
      const hi = e.items[e.items.length - 1]?.seq ?? 0
      const inCache = d.op === 'upsert' ? !!d.item && (d.item.seq <= hi || e.items.some((x) => x.id === d.item!.id)) : d.op === 'retract' ? e.items.some((x) => x.id === d.id) : false
      bufferDelta(sessionId, d)
      patch(sessionId, {
        items: inCache ? applyDelta(e.items, d) : e.items,
        rev: d.rev,
        lastSeq: Math.max(e.lastSeq, seq),
        live: d.live ?? e.live,
        ...compactingPatch(d),
        tailNew: e.tailNew || (d.op === 'upsert' && !inCache),
      })
      return 'applied'
    }
    const items = applyDelta(e.items, d)
    // 条目与进行中层在同一帧里一起换：任何一个 rev 下，同一编号只会在其中一层。
    patch(sessionId, { items, rev: d.rev, lastSeq: Math.max(e.lastSeq, seq), live: d.live ?? e.live, ...compactingPatch(d) })
    persist(sessionId)
    return 'applied'
  }

  function indexTriggers(key: string, e: ConvEntry, d: ConvDelta) {
    if (e.navState !== 'ready') return
    if (d.op === 'upsert' && d.item) {
      const it = d.item
      if (it.kind === 'turn' && it.state && it.state !== 'running') scheduleIndex(key)
      else if (isOwnUserItem(it) && !it.provisional && !e.nav?.entries.some((x) => x.id === it.id)) scheduleIndex(key)
    } else if (d.op === 'retract' && d.id && e.nav?.entries.some((x) => x.id === d.id)) {
      scheduleIndex(key, true)
    }
  }

  /** 隐藏一段 seq（回滚、分叉撤回的内容）：删掉区间内的条目；不带版本，不进连续性判断。 */
  function applyHide(key: string, hides: { from: number; to: number }[]) {
    const e = entries[key]
    if (!e?.hydrated || !hides.length) return
    const items = e.items.filter((x) => !hides.some((h) => x.seq >= h.from && x.seq <= h.to))
    if (items.length === e.items.length) return
    patch(key, { items })
    if (items.length) persist(key)
    else invalidateConvCache(sessionOfKey(key), isRecordKey(key) ? 'record' : 'live', { ...e, items })
    scheduleIndex(key, true)
  }

  function settleHides(key: string) {
    const hides = pendingHides.get(key)
    pendingHides.delete(key)
    if (hides) applyHide(key, hides)
  }

  function onEvent(d: ConvDelta) {
    const e = entries[d.sessionId]
    if (!e || e.watchers <= 0) return
    retryDeferredPage(d.sessionId)
    if (d.op === 'hide') {
      const hides = d.hides ?? []
      if (hides.length && inflight.has(d.sessionId)) {
        pendingHides.set(d.sessionId, [...(pendingHides.get(d.sessionId) ?? []), ...hides])
      }
      return applyHide(d.sessionId, hides)
    }
    // 首次整理完成：库里有了完整内容，重取最新一窗。
    if (d.op === 'stored') return requestSnapshot(d.sessionId, { replace: true, withIndex: true })
    if (!e.hydrated || syncing.has(d.sessionId)) {
      // 快照还没回来：先缓冲，快照应用后按版本补上。
      bufferDelta(d.sessionId, d)
      return
    }
    const r = applyOne(d.sessionId, d)
    if ((r === 'gap' || r === 'epoch') && e.stored && !e.detached) {
      // 走库的对话：缺了几条 / 电脑上的投影换了纪元，都只重取尾巴，库里读出的内容不动。
      bufferDelta(d.sessionId, d)
      requestTail(d.sessionId)
      return
    }
    if (r === 'gap') {
      if (e.detached) {
        // 缓存不在尾部：不重取整窗，回尾时一律走整窗。
        tailStale.add(d.sessionId)
        patch(d.sessionId, { tailNew: true })
        return
      }
      // 缺了几条：先缓冲后面的，重新取快照（取回前对话停在原地，不会错序）。
      bufferDelta(d.sessionId, d)
      refetchLive(d.sessionId)
    } else if (r === 'epoch') {
      // 投影整体重建过：旧状态全丢，等新纪元的快照。
      buffers.delete(d.sessionId)
      bufferDelta(d.sessionId, d)
      bufferLost.delete(d.sessionId)
      tailStale.delete(d.sessionId)
      queues.delete(d.sessionId)
      // 旧内容先留在屏幕上（不清空、不退回「正在读取」），整窗取回来一次换掉。
      patch(d.sessionId, { tailNew: false, jump: null, nav: null, navState: 'none' })
      requestSnapshot(d.sessionId, { replace: true, withIndex: true })
    }
  }

  /** 页内重新载入这个对话（效果等同手动刷新）：整窗替换成最新一窗，返回是否载入成功。连点复用在途的那一次。 */
  function reload(id: string, source: ConvSource = 'live'): Promise<'ok' | 'failed'> {
    const key = convKey(id, source)
    const e = entries[key]
    if (!e || e.watchers <= 0) return Promise.resolve('failed')
    return new Promise((resolve) => {
      const waiting = reloadWaiters.get(key)
      if (waiting) {
        waiting.push(resolve)
        return
      }
      reloadWaiters.set(key, [resolve])
      if (isRecordKey(key)) patch(key, { recordTries: 0 })
      clearInflight(key)
      requestSnapshot(key, { replace: true, withIndex: true })
    })
  }

  function retryLoad(id: string, source: ConvSource = 'live') {
    const key = convKey(id, source)
    if (isRecordKey(key)) patch(key, { recordTries: 0 })
    clearInflight(key)
    requestSnapshot(key, { withIndex: true })
  }

  /** 进行中的对话结束或被删除：删掉它在浏览器里的缓存（记录视图的缓存另算，不动）。 */
  function dropCache(sessionId: string) {
    void dropLiveConvCache(sessionId)
  }
  /** 对话重新开始（续接）：恢复缓存。 */
  function allowCache(sessionId: string) {
    allowLiveConvCache(sessionId)
  }

  return {
    entries,
    dropCache,
    allowCache,
    setTransport,
    watch,
    ensureLoaded,
    resync,
    requestSnapshot,
    reload,
    retryLoad,
    loadOlder,
    loadNewer,
    jumpTo,
    clearJump,
    backToLatest,
    setViewport,
    evictFar,
    onSnapshot,
    onSnapshotDenied,
    onEvent,
    retrySync,
  }
})
