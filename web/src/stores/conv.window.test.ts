import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { computed } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { CACHE_MAX_ITEMS, EVICT_CHUNK, KEEP_AROUND, REQUEST_TIMEOUT_MS, useConvStore, type ConvTransport, type SnapshotWindow } from './conv'
import { setConvCacheAccount, setConvCacheBackendForTest, type CachedConv, type ConvCacheBackend } from '../util/convCache'
import { CONV_FEATURE_NAV_V1, type ConvDelta, type ConvIndex, type ConvItem, type ConvSnapshot, type ConvSupport } from '../wire/events'

// 缓存窗、请求队列、跳转、离开尾部的直播、卸载、索引生命周期（设计，必测 F-S1…F-S5）。
const NAV: ConvSupport = { vendor: 'claude-code', version: '1', supported: true, features: [CONV_FEATURE_NAV_V1] }
const OLD: ConvSupport = { vendor: 'claude-code', version: '1', supported: true }
const item = (n: number, over: Partial<ConvItem> = {}): ConvItem => ({ id: `i${n}`, seq: n, kind: 'text', text: `第 ${n} 条`, ...over })
const range = (a: number, b: number, over: (n: number) => Partial<ConvItem> = () => ({})) => Array.from({ length: b - a + 1 }, (_, i) => item(a + i, over(a + i)))
const snap = (over: Partial<ConvSnapshot>): ConvSnapshot => ({ sessionId: 's1', epoch: 'e1', rev: 1, lastSeq: 0, support: NAV, items: [], compacting: null, ...over })
const index = (over: Partial<ConvIndex> = {}): ConvIndex => ({ entries: [], total: 0, ...over })

function setup() {
  const map = new Map<string, unknown>()
  const backend: ConvCacheBackend = {
    get: async (k) => map.get(k),
    put: async (k, v) => void map.set(k, v),
    remove: async (k) => void map.delete(k),
    list: async () => [...map].map(([key, v]) => ({ key, bytes: (v as CachedConv).bytes ?? 0, usedAt: (v as CachedConv).usedAt ?? 0 })),
  }
  setConvCacheBackendForTest(backend)
  setConvCacheAccount('u1')
  const requests: { sid: string; requestId: string; window?: SnapshotWindow; at: number }[] = []
  const transport: ConvTransport = {
    watch: () => {},
    requestSnapshot: (sid, requestId, window) => void requests.push({ sid, requestId, window, at: Date.now() }),
  }
  const conv = useConvStore()
  conv.setTransport(transport)
  const e = () => conv.entries['s1']!
  const last = () => requests[requests.length - 1]!
  const reply = (r: { requestId: string }, s: Partial<ConvSnapshot>) => conv.onSnapshot(snap({ requestId: r.requestId, ...s }))
  const live = (rev: number, d: Partial<ConvDelta>) => conv.onEvent({ sessionId: 's1', epoch: 'e1', rev, op: 'upsert', ...d } as ConvDelta)
  return { conv, map, requests, e, last, reply, live }
}

/** 打开对话、拿到一份最新一窗。 */
async function opened(t: ReturnType<typeof setup>, items: ConvItem[], over: Partial<ConvSnapshot> = {}) {
  t.conv.watch('s1'); t.conv.ensureLoaded('s1')
  await vi.advanceTimersByTimeAsync(10)
  t.reply(t.last(), { items, rev: 10, lastSeq: items[items.length - 1]?.seq ?? 0, ...over })
}

beforeEach(() => {
  vi.useFakeTimers()
  setActivePinia(createPinia())
})
afterEach(() => {
  setConvCacheBackendForTest(null)
  vi.useRealTimers()
})

describe('F-S1 请求队列', () => {
  it('同一会话相邻两次发出间隔 ≥ 1100ms；jump 先于 older；新的 jump 顶掉旧的', async () => {
    const t = setup()
    await opened(t, range(500, 700), { olderSeq: 500 })
    expect(t.requests).toHaveLength(1)
    // 同一刻要了往上翻与跳转：间隔到点后先发跳转。
    t.conv.loadOlder('s1')
    t.conv.jumpTo('s1', 'live', 100)
    await vi.advanceTimersByTimeAsync(10)
    expect(t.requests).toHaveLength(1)
    // 排队期间又点了另一根刻度：队里的旧跳转被顶掉。
    t.conv.jumpTo('s1', 'live', 50)
    await vi.advanceTimersByTimeAsync(1200)
    expect(t.requests).toHaveLength(2)
    expect(t.requests[1]!.window).toEqual({ aroundSeq: 50, limit: 300 })
    expect(t.requests[1]!.at - t.requests[0]!.at).toBeGreaterThanOrEqual(1100)
    // 跳转在途时再点：在途的那一次回来后丢弃。
    t.conv.jumpTo('s1', 'live', 30)
    t.reply(t.requests[1]!, { items: range(10, 90), olderSeq: 10, more: true })
    expect(t.e().items[0]!.seq).toBe(500)
    await vi.advanceTimersByTimeAsync(1200)
    expect(t.requests[2]!.window).toEqual({ aroundSeq: 30, limit: 300 })
    expect(t.requests[2]!.at - t.requests[1]!.at).toBeGreaterThanOrEqual(1100)
    // 往上翻排在后面，间隔同样 ≥ 1100ms。
    t.reply(t.requests[2]!, { items: range(5, 80), olderSeq: 5, more: true })
    await vi.advanceTimersByTimeAsync(1200)
    expect(t.requests[3]!.window).toMatchObject({ limit: 200 })
    expect(t.requests[3]!.window?.beforeSeq).toBeDefined()
    expect(t.requests[3]!.at - t.requests[2]!.at).toBeGreaterThanOrEqual(1100)
    // 同一会话的进行中视图与记录视图共用一个节拍：同时打开时，第二帧要等满 1100ms。
    t.conv.watch('s2', 'live'); t.conv.watch('s2', 'record')
    t.conv.ensureLoaded('s2', 'live'); t.conv.ensureLoaded('s2', 'record')
    await vi.advanceTimersByTimeAsync(10)
    const s2 = () => t.requests.filter((r) => r.sid === 's2')
    expect(s2()).toHaveLength(1)
    expect(s2()[0]!.window?.record).toBeUndefined()
    const first = s2()[0]!.at
    await vi.advanceTimersByTimeAsync(first + 1099 - Date.now())
    expect(s2()).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(s2()).toHaveLength(2)
    expect(s2()[1]!.window?.record).toBe(true)
  })
})

describe('F-S2 跳转', () => {
  it('与缓存窗不相交：整段替换，后面还有 → detached', async () => {
    const t = setup()
    await opened(t, range(500, 700), { olderSeq: 500 })
    t.conv.jumpTo('s1', 'live', 100)
    await vi.advanceTimersByTimeAsync(1200)
    t.reply(t.last(), { items: range(1, 300), more: true })
    const e = t.e()
    expect(e.items.map((x) => x.seq)).toEqual(range(1, 300).map((x) => x.seq))
    expect(e.olderSeq).toBe(0)
    expect(e.newerSeq).toBe(300)
    expect(e.detached).toBe(true)
    expect(e.jump).toEqual({ seq: 100, state: 'loading' })
  })
  it('与缓存窗相邻：合并成一段', async () => {
    const t = setup()
    await opened(t, range(500, 700), { olderSeq: 500 })
    t.conv.jumpTo('s1', 'live', 400)
    await vi.advanceTimersByTimeAsync(1200)
    t.reply(t.last(), { items: range(300, 499), olderSeq: 300, more: true })
    const e = t.e()
    expect(e.items[0]!.seq).toBe(300)
    expect(e.items[e.items.length - 1]!.seq).toBe(700)
    expect(e.items).toHaveLength(401)
    expect(e.olderSeq).toBe(300)
    expect(e.detached).toBe(false)
  })
  it('超时：跳转落成失败，界面给重试', async () => {
    const t = setup()
    await opened(t, range(500, 700), { olderSeq: 500 })
    t.conv.jumpTo('s1', 'live', 100)
    await vi.advanceTimersByTimeAsync(1200 + REQUEST_TIMEOUT_MS + 100)
    expect(t.e().jump).toEqual({ seq: 100, state: 'failed' })
  })
})

describe('F-S3 离开尾部时的直播', () => {
  it('seq > hi 的 upsert 不进缓存、rev 推进、tailNew；回到尾部按版本补上缓冲', async () => {
    const t = setup()
    await opened(t, range(500, 700), { olderSeq: 500 })
    t.conv.jumpTo('s1', 'live', 100)
    await vi.advanceTimersByTimeAsync(1200)
    t.reply(t.last(), { items: range(1, 300), more: true, rev: 10 })
    expect(t.e().detached).toBe(true)
    // 尾部来了新的一条：不进离开尾部的缓存。
    t.live(11, { item: item(701, { text: '新的' }) })
    expect(t.e().items.some((x) => x.seq === 701)).toBe(false)
    expect(t.e().rev).toBe(11)
    expect(t.e().tailNew).toBe(true)
    // 缓存里有的照常更新。
    t.live(12, { item: item(5, { text: '改过' }) })
    expect(t.e().items.find((x) => x.seq === 5)!.text).toBe('改过')
    // 往后取到底（快照停在 rev 11）：缓冲里 rev > 11 的按序补上。
    t.conv.loadNewer('s1')
    await vi.advanceTimersByTimeAsync(1200)
    expect(t.last().window).toEqual({ afterSeq: 300, limit: 200 })
    t.live(13, { item: item(702, { text: '又一条' }) })
    t.reply(t.last(), { items: [...range(301, 700), item(701, { text: '新的' })], rev: 11, lastSeq: 701 })
    const e = t.e()
    expect(e.detached).toBe(false)
    expect(e.newerSeq).toBe(0)
    expect(e.tailNew).toBe(false)
    expect(e.rev).toBe(13)
    expect(e.items.find((x) => x.seq === 5)!.text).toBe('改过')
    expect(e.items[e.items.length - 1]!.seq).toBe(702)
  })
  it('「回到最新」：整窗替换（不发增量），回到尾部', async () => {
    const t = setup()
    await opened(t, range(500, 700), { olderSeq: 500 })
    t.conv.jumpTo('s1', 'live', 100)
    await vi.advanceTimersByTimeAsync(1200)
    t.reply(t.last(), { items: range(1, 300), more: true })
    t.conv.backToLatest('s1')
    await vi.advanceTimersByTimeAsync(1200)
    expect(t.last().window?.sinceRev).toBeUndefined()
    t.reply(t.last(), { items: range(600, 720), olderSeq: 600, rev: 20, lastSeq: 720 })
    expect(t.e().detached).toBe(false)
    expect(t.e().items[0]!.seq).toBe(600)
    expect(t.e().items).toHaveLength(121)
    // 页内「重新载入」：同样整窗替换；连点复用在途请求；回包后解出 'ok'
    const first = t.conv.reload('s1')
    const again = t.conv.reload('s1')
    await vi.advanceTimersByTimeAsync(1200)
    expect(t.last().window?.sinceRev).toBeUndefined()
    t.reply(t.last(), { items: range(650, 730), olderSeq: 650, rev: 21, lastSeq: 730 })
    await expect(Promise.all([first, again])).resolves.toEqual(['ok', 'ok'])
    expect(t.e().items[0]!.seq).toBe(650)
  })
})

describe('F-S4 卸载', () => {
  it('超 1500 条从离视口远的一端整块卸 300 条，视口那一侧保底 300 条，钉住的不卸', async () => {
    const t = setup()
    // 2000 条，最早那一块里有一张开着的等待卡。
    const items = range(1, 2000, (n) => (n === 150 ? { kind: 'waiting', state: 'open', prompt: '要不要继续？' } : {}))
    await opened(t, items, { olderSeq: 1 })
    // 视口在尾部：从顶部卸——但第一块（1..300）里有钉住的等待卡，卸不动顶部就停在原样。
    t.conv.setViewport('s1', 'live', { lo: 1950, hi: 2000, guardLo: 1800, guardHi: 2000 })
    expect(t.e().items).toHaveLength(2000)
    // 等待卡答完：可以卸了。
    t.live(11, { item: item(150, { kind: 'waiting', state: 'answered', prompt: '要不要继续？' }) })
    t.conv.setViewport('s1', 'live', { lo: 1951, hi: 2000, guardLo: 1801, guardHi: 2000 })
    const e = t.e()
    expect(e.items.length).toBeLessThanOrEqual(CACHE_MAX_ITEMS)
    expect(e.items).toHaveLength(2000 - 2 * EVICT_CHUNK)
    expect(e.items[0]!.seq).toBe(601)
    expect(e.olderSeq).toBe(601)
    expect(e.detached).toBe(false)
  })
  it('只上报视口（没卸东西）不让依赖这条缓存的界面重算', async () => {
    const t = setup()
    await opened(t, range(1, 200))
    let runs = 0
    const rows = computed(() => {
      runs++
      return t.conv.entries['s1']?.items.length ?? 0
    })
    expect(rows.value).toBe(200)
    for (let k = 0; k < 5; k++) t.conv.setViewport('s1', 'live', { lo: 100 + k, hi: 120 + k, guardLo: 1, guardHi: 200 })
    expect(rows.value).toBe(200)
    expect(runs).toBe(1)
    expect(t.e().viewport).toEqual({ lo: 104, hi: 124, guardLo: 1, guardHi: 200 })
  })
  it('视口在顶部：从底部卸，缓存离开尾部，此后不再写浏览器缓存', async () => {
    const t = setup()
    await opened(t, range(601, 2000), { olderSeq: 601 })
    await vi.advanceTimersByTimeAsync(2100)
    const written = t.map.get('u1:s1:live') as CachedConv
    expect(written.items[written.items.length - 1]!.seq).toBe(2000)
    // 首屏之后另取的索引先回包，翻页请求才轮得到。
    const indexRequest = t.last()
    expect(indexRequest.window).toEqual({ indexOnly: true })
    t.reply(indexRequest, { index: index() })
    // 往上翻到顶附近：视口在 601..640，补进来 600 条后超上限，离视口远的是底部。
    t.conv.setViewport('s1', 'live', { lo: 601, hi: 640, guardLo: 601, guardHi: 800 })
    t.conv.loadOlder('s1')
    await vi.advanceTimersByTimeAsync(1200)
    expect(t.last().window).toMatchObject({ beforeSeq: 601 })
    t.reply(t.last(), { items: range(1, 600), olderSeq: 0 })
    const e = t.e()
    expect(e.items).toHaveLength(1400)
    expect(e.items[0]!.seq).toBe(1)
    expect(e.detached).toBe(true)
    expect(e.newerSeq).toBe(1400)
    // 视口下方至少还留 KEEP_AROUND 条。
    expect(e.items.filter((x) => x.seq > 640).length).toBeGreaterThanOrEqual(KEEP_AROUND)
    // 离开尾部：再有变化也不写缓存（缓存里仍是尾部那一份）。
    t.live(11, { item: item(3, { text: '改过' }) })
    expect(t.e().items.find((x) => x.seq === 3)!.text).toBe('改过')
    await vi.advanceTimersByTimeAsync(2100)
    const after = t.map.get('u1:s1:live') as CachedConv
    expect(after.items[after.items.length - 1]!.seq).toBe(2000)
    expect(after.items.some((x) => x.seq === 3)).toBe(false)
  })
  it('卸掉的一侧只在朝那边滚动时才再取，已排队的那一侧随卸载撤销', async () => {
    const reqsWith = (t: ReturnType<typeof setup>, k: 'beforeSeq' | 'afterSeq') => t.requests.filter((r) => r.window?.[k] !== undefined)
    // 底端：视口在顶部，补 401–600 后超上限，从底部卸掉 300 条，后面还有内容。
    const t = setup()
    await opened(t, range(601, 2100), { olderSeq: 601 })
    await vi.advanceTimersByTimeAsync(1200)
    t.reply(t.last(), { index: index() })
    t.conv.setViewport('s1', 'live', { lo: 601, hi: 640, guardLo: 601, guardHi: 800 })
    t.conv.loadOlder('s1')
    await vi.advanceTimersByTimeAsync(1200)
    t.reply(t.last(), { items: range(401, 600), olderSeq: 401 })
    expect(t.e().items[t.e().items.length - 1]!.seq).toBe(1800)
    expect(t.e().detached).toBe(true)
    // 自动预取（不带意图）取不回来；带一次意图恰好取一次。
    await vi.advanceTimersByTimeAsync(1200)
    for (let i = 0; i < 10; i++) t.conv.loadNewer('s1')
    await vi.advanceTimersByTimeAsync(3000)
    expect(reqsWith(t, 'afterSeq')).toHaveLength(0)
    t.conv.loadNewer('s1', 'live', { intent: true })
    await vi.advanceTimersByTimeAsync(1200)
    expect(reqsWith(t, 'afterSeq')).toHaveLength(1)
    expect(reqsWith(t, 'afterSeq')[0]!.window).toEqual({ afterSeq: 1800, limit: 200 })

    // 顶端镜像：视口在底部，补 401–600 后从顶部卸掉 300 条。
    setActivePinia(createPinia())
    const u = setup()
    await opened(u, range(601, 2100), { olderSeq: 601 })
    await vi.advanceTimersByTimeAsync(1200)
    u.reply(u.last(), { index: index() })
    u.conv.setViewport('s1', 'live', { lo: 2061, hi: 2100, guardLo: 1900, guardHi: 2100 })
    u.conv.loadOlder('s1')
    await vi.advanceTimersByTimeAsync(1200)
    u.reply(u.last(), { items: range(401, 600), olderSeq: 401 })
    expect(u.e().items[0]!.seq).toBe(701)
    expect(reqsWith(u, 'beforeSeq')).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(1200)
    for (let i = 0; i < 10; i++) u.conv.loadOlder('s1')
    await vi.advanceTimersByTimeAsync(3000)
    expect(reqsWith(u, 'beforeSeq')).toHaveLength(1)
    u.conv.loadOlder('s1', 'live', { intent: true })
    await vi.advanceTimersByTimeAsync(1200)
    expect(reqsWith(u, 'beforeSeq')).toHaveLength(2)
    expect(reqsWith(u, 'beforeSeq')[1]!.window).toEqual({ beforeSeq: 701, limit: 200 })

    // 先排队后卸载：往上翻在途、往后取排队时，往上翻回来把底部卸掉，排队的往后取随之撤销。
    setActivePinia(createPinia())
    const v = setup()
    await opened(v, range(2000, 2100), { olderSeq: 2000 })
    await vi.advanceTimersByTimeAsync(1200)
    v.reply(v.last(), { index: index() })
    v.conv.jumpTo('s1', 'live', 500)
    await vi.advanceTimersByTimeAsync(1200)
    v.reply(v.last(), { items: range(201, 1650), olderSeq: 201, more: true })
    v.conv.clearJump('s1')
    v.conv.setViewport('s1', 'live', { lo: 201, hi: 240, guardLo: 201, guardHi: 400 })
    v.conv.loadOlder('s1')
    await vi.advanceTimersByTimeAsync(1200)
    expect(reqsWith(v, 'beforeSeq')).toHaveLength(1)
    v.conv.loadNewer('s1')
    expect(v.e().loadingNewer).toBe(true)
    v.reply(v.last(), { items: range(1, 200), olderSeq: 0, more: true })
    expect(v.e().items[v.e().items.length - 1]!.seq).toBe(1350)
    expect(v.e().loadingNewer).toBe(false)
    await vi.advanceTimersByTimeAsync(3000)
    expect(reqsWith(v, 'afterSeq')).toHaveLength(0)
  })
  it('写浏览器缓存只写尾部最多 600 条', async () => {
    const t = setup()
    await opened(t, range(1, 1000), { olderSeq: 0 })
    await vi.advanceTimersByTimeAsync(2100)
    const c = t.map.get('u1:s1:live') as CachedConv
    expect(c.items).toHaveLength(600)
    expect(c.olderSeq).toBe(401)
  })
})

describe('F-S5 索引生命周期', () => {
  it('首次最新一窗只取 60 条不带 index，首份快照落地后另取索引', async () => {
    const t = setup()
    t.conv.watch('s1'); t.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(10)
    expect(t.last().window).toEqual({ limit: 60 })
    expect(t.e().navState).toBe('none')
    t.reply(t.last(), { items: range(1, 10), rev: 10, lastSeq: 10 })
    expect(t.e().items).toHaveLength(10)
    expect(t.e().navState).toBe('none')
    await vi.advanceTimersByTimeAsync(1200)
    expect(t.requests).toHaveLength(2)
    const firstIndex = t.last()
    expect(firstIndex.window).toEqual({ indexOnly: true })
    t.reply(firstIndex, { index: index({ entries: [{ seq: 2, id: 'i2', off: 40, head: '你好' }], total: 500 }) })
    expect(t.e().navState).toBe('ready')
    expect(t.e().nav?.entries).toHaveLength(1)
    // 一轮结束 + 一句新的用户发言：合并成一次索引请求。
    t.live(11, { item: item(11, { kind: 'turn', state: 'done' }) })
    t.live(12, { item: item(12, { kind: 'user', text: '再来', source: 'terminal' }) })
    await vi.advanceTimersByTimeAsync(2100)
    const idxReqs = t.requests.filter((r) => r !== firstIndex && r.window?.indexOnly)
    expect(idxReqs).toHaveLength(1)
    expect(idxReqs[0]!.window).toEqual({ indexOnly: true, indexSinceSeq: 2 })
    // 增量应答：追加，total 整体换新。
    t.reply(idxReqs[0]!, { items: [], index: index({ entries: [{ seq: 12, id: 'i12', off: 600, head: '再来' }], total: 700, since: 2 }) })
    expect(t.e().nav?.entries.map((x) => x.seq)).toEqual([2, 12])
    expect(t.e().nav?.total).toBe(700)
    // 别的会话发来的话不触发。
    t.live(13, { item: item(13, { kind: 'user', text: '主持说', sender: { kind: 'session', name: '主持' } }) })
    await vi.advanceTimersByTimeAsync(2100)
    expect(t.requests.filter((r) => r.window?.indexOnly)).toHaveLength(2)
    // 撤回了索引里的一条：全量重取。
    t.conv.onEvent({ sessionId: 's1', epoch: 'e1', rev: 14, op: 'retract', id: 'i12' } as ConvDelta)
    await vi.advanceTimersByTimeAsync(2100)
    const all = t.requests.filter((r) => r.window?.indexOnly)
    expect(all).toHaveLength(3)
    expect(all[2]!.window).toEqual({ indexOnly: true })
    t.reply(all[2]!, { index: index({ entries: [{ seq: 2, id: 'i2', off: 40, head: '你好' }], total: 500 }) })
    t.live(16, { item: item(16) }) // 版本缺口触发已知纪元的 latest 请求。
    await vi.advanceTimersByTimeAsync(1200)
    expect(t.last().window).toEqual({ epoch: 'e1', sinceRev: 14 })
  })
  it('超预算没给完：按最后一条续取', async () => {
    const t = setup()
    t.conv.watch('s1'); t.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(10)
    t.reply(t.last(), { items: range(1, 10), index: index({ entries: [{ seq: 2, id: 'i2', off: 40, head: 'a' }], total: 900, more: true }) })
    expect(t.e().nav?.complete).toBe(false)
    await vi.advanceTimersByTimeAsync(1200)
    expect(t.last().window).toEqual({ indexOnly: true, indexSinceSeq: 2 })
    t.reply(t.last(), { items: [], index: index({ entries: [{ seq: 7, id: 'i7', off: 300, head: 'b' }], total: 900, since: 2 }) })
    expect(t.e().nav).toMatchObject({ complete: true, total: 900 })
    expect(t.e().nav?.entries.map((x) => x.seq)).toEqual([2, 7])
  })
  it('没有能力位（旧版）：落成降级态，之后不发索引请求', async () => {
    const t = setup()
    t.conv.watch('s1'); t.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(10)
    t.reply(t.last(), { items: range(1, 10), support: OLD })
    expect(t.e().navState).toBe('unsupported')
    t.live(11, { item: item(11, { kind: 'turn', state: 'done' }) })
    t.live(12, { item: item(12, { kind: 'user', text: '再来', source: 'terminal' }) })
    await vi.advanceTimersByTimeAsync(5000)
    expect(t.requests.slice(1).some((r) => r.window?.indexOnly || r.window?.index)).toBe(false)
  })
})
