import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { convKey, RECORD_RETRY_DELAYS_MS, useConvStore, type ConvTransport, type SnapshotWindow } from './conv'
import { setConvCacheAccount, setConvCacheBackendForTest, type CachedConv, type ConvCacheBackend } from '../util/convCache'
import { CONV_RECORD_ARRIVAL_WINDOW_MS, type ConvItem, type ConvSnapshot } from '../wire/events'
import { loadEditDiff } from '../api/chatData'
import { kite } from '../api/ws'

vi.mock('../api/ws', () => ({ kite: { requestConvEdit: vi.fn(async () => ({ ok: true, patch: '旧路径的差异' })) } }))
vi.mock('../api/config', () => ({ config: { mock: false, apiBase: '/v1' } }))
vi.mock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))

const item = (n: number, text = `第 ${n} 条`): ConvItem => ({ id: `i${n}`, seq: n, kind: 'text', text })
const full = (over: Partial<ConvSnapshot> & { requestId?: string }): ConvSnapshot => ({
  sessionId: 's1',
  epoch: 'e1',
  rev: 0,
  lastSeq: 0,
  support: { vendor: 'claude', version: '1', supported: true },
  items: [],
  compacting: null,
  ...over,
})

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
  const requests: { sessionId: string; requestId: string; window?: SnapshotWindow }[] = []
  const transport: ConvTransport = {
    watch: () => {},
    requestSnapshot: (sessionId, requestId, window) => void requests.push({ sessionId, requestId, window }),
  }
  const conv = useConvStore()
  conv.setTransport(transport)
  return { conv, map, requests }
}

beforeEach(() => {
  vi.useFakeTimers()
  setActivePinia(createPinia())
})
afterEach(() => {
  setConvCacheBackendForTest(null)
  vi.useRealTimers()
})

describe('对话增量加载与浏览器缓存', () => {
  it('首开整窗取；再开先显示缓存、只请求此后变过的，合并后与同一时刻的整份快照逐条相同', async () => {
    const a = setup()
    // 首次：无缓存，整窗。
    const release = a.conv.watch('s1'); a.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(10)
    expect(a.requests).toHaveLength(1)
    expect(a.requests[0]!.window?.sinceRev).toBeUndefined()
    a.conv.onSnapshot(full({ requestId: a.requests[0]!.requestId, rev: 5, lastSeq: 5, items: [1, 2, 3, 4, 5].map((n) => item(n)) }))
    await vi.advanceTimersByTimeAsync(2100) // 缓存写入
    release()

    // 此后：第 2 条被更新、第 4 条被撤回、新增第 6、7 条。
    const afterChange: ConvItem[] = [item(1), item(2, '第 2 条（已更新）'), item(3), item(5), item(6), item(7)]

    // 再开：缓存先出现，请求带纪元与版本。
    a.requests.length = 0
    const release2 = a.conv.watch('s1'); a.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(10)
    expect(a.conv.entries['s1']!.items.map((x) => x.id)).toEqual(['i1', 'i2', 'i3', 'i4', 'i5'])
    expect(a.conv.entries['s1']!.hydrated).toBe(true)
    await vi.advanceTimersByTimeAsync(1200)
    expect(a.requests).toHaveLength(1)
    expect(a.requests[0]!.window).toMatchObject({ epoch: 'e1', sinceRev: 5 })
    a.conv.onSnapshot(
      full({ requestId: a.requests[0]!.requestId, delta: true, retracted: ['i4'], rev: 9, lastSeq: 7, items: [item(2, '第 2 条（已更新）'), item(6), item(7)] }),
    )
    expect(a.conv.entries['s1']!.items).toEqual(afterChange)
    expect(a.conv.entries['s1']!.rev).toBe(9)
    release2()

    // 对照：一份全新的整份快照得到同样的条目序列。
    setActivePinia(createPinia())
    const b = setup()
    b.conv.watch('s1'); b.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(10)
    b.conv.onSnapshot(full({ requestId: b.requests[0]!.requestId, rev: 9, lastSeq: 7, items: afterChange }))
    // b 共用同一个缓存后端，已有 a 留下的缓存 → 先读到缓存再被整份快照对齐
    expect(b.conv.entries['s1']!.items).toEqual(afterChange)
  })

  it('纪元换了：服务端回整窗，本地旧内容整份替换（不和缓存拼）', async () => {
    const a = setup()
    a.map.set('u1:s1:live', { v: 3, epoch: 'old', rev: 4, lastSeq: 4, olderSeq: 0, support: null, items: [item(1), item(2), item(3), item(4)], bytes: 100, usedAt: 1 })
    a.conv.watch('s1'); a.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(1300)
    expect(a.requests[0]!.window).toMatchObject({ epoch: 'old', sinceRev: 4 })
    a.conv.onSnapshot(full({ requestId: a.requests[0]!.requestId, epoch: 'new', rev: 2, lastSeq: 2, items: [item(1, 'x'), item(2, 'y')] }))
    expect(a.conv.entries['s1']!.items.map((x) => x.text)).toEqual(['x', 'y'])
    expect(a.conv.entries['s1']!.epoch).toBe('new')
  })

  it('请求了增量却回了整窗（服务端不支持增量）：整份替换成这一窗，不和旧内容拼；更早的留给往上翻', async () => {
    const a = setup()
    a.map.set('u1:s1:live', { v: 3, epoch: 'e1', rev: 5, lastSeq: 5, olderSeq: 0, support: null, items: [1, 2, 3, 4, 5].map((n) => item(n)), bytes: 100, usedAt: 1 })
    a.conv.watch('s1'); a.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(1300)
    a.conv.onSnapshot(full({ requestId: a.requests[0]!.requestId, rev: 8, lastSeq: 6, olderSeq: 4, items: [item(4), item(5), item(6)] }))
    expect(a.conv.entries['s1']!.items.map((x) => x.id)).toEqual(['i4', 'i5', 'i6'])
    expect(a.conv.entries['s1']!.olderSeq).toBe(4)
  })

  // 用户往上翻看的位置不能被重取快照抽走（回归：对话输出时被拉回底部）。
  it('服务端对过的内容：要增量却回整窗，窗口之前（往上翻加载过的更早页）照留', async () => {
    const a = setup()
    a.conv.watch('s1'); a.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(10)
    a.conv.onSnapshot(full({ requestId: a.requests[0]!.requestId, rev: 6, lastSeq: 6, olderSeq: 0, items: [1, 2, 3, 4, 5, 6].map((n) => item(n)) }))
    // 缺了几条变化：重取快照，服务端嫌变化太多、回了一整窗（不含最早几条）。
    a.conv.onEvent({ sessionId: 's1', epoch: 'e1', rev: 99, op: 'upsert', item: item(7) })
    await vi.advanceTimersByTimeAsync(1300)
    expect(a.requests[1]!.window).toMatchObject({ epoch: 'e1', sinceRev: 6 })
    a.conv.onSnapshot(full({ requestId: a.requests[1]!.requestId, rev: 99, lastSeq: 7, olderSeq: 4, items: [5, 6, 7].map((n) => item(n)) }))
    expect(a.conv.entries['s1']!.items.map((x) => x.id)).toEqual(['i1', 'i2', 'i3', 'i4', 'i5', 'i6', 'i7'])
  })

  it('纪元换了：旧内容先留着不清空、不退回「正在读取」，整窗取回来一次换掉', async () => {
    const a = setup()
    a.conv.watch('s1'); a.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(10)
    a.conv.onSnapshot(full({ requestId: a.requests[0]!.requestId, rev: 3, lastSeq: 3, items: [1, 2, 3].map((n) => item(n)) }))
    a.conv.onEvent({ sessionId: 's1', epoch: 'e2', rev: 1, op: 'upsert', item: item(10) })
    const e = a.conv.entries['s1']!
    expect(e.hydrated).toBe(true)
    expect(e.items.map((x) => x.id)).toEqual(['i1', 'i2', 'i3'])
    await vi.advanceTimersByTimeAsync(1300)
    expect(a.requests[1]!.window?.sinceRev).toBeUndefined()
    a.conv.onSnapshot(full({ requestId: a.requests[1]!.requestId, epoch: 'e2', rev: 1, lastSeq: 10, items: [item(8), item(9)] }))
    expect(a.conv.entries['s1']!.items.map((x) => x.id).slice(0, 2)).toEqual(['i8', 'i9'])
    expect(a.conv.entries['s1']!.epoch).toBe('e2')
  })

  it('缓存损坏：按没有缓存走，整窗加载', async () => {
    const a = setup()
    a.map.set('u1:s1:live', { v: 3, epoch: 'e1', rev: 3, lastSeq: 3, olderSeq: 0, items: 'oops' })
    a.conv.watch('s1'); a.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(1300)
    expect(a.requests[0]!.window?.sinceRev).toBeUndefined()
    expect(a.conv.entries['s1']!.hydrated).toBe(false)
  })

  it('对话结束后缓存被删除', async () => {
    const a = setup()
    a.map.set('u1:s1:live', { v: 3, epoch: 'e1', rev: 3, lastSeq: 3, olderSeq: 0, support: null, items: [item(1)], bytes: 100, usedAt: 1 })
    a.conv.dropCache('s1')
    await vi.advanceTimersByTimeAsync(10)
    expect(a.map.has('u1:s1:live')).toBe(false)
  })

  it('记录还在整理：自动重读，取到即显示；重读用完落成读不出来', async () => {
    const a = setup()
    const sentFor = (id: string) => a.requests.filter((r) => r.sessionId === id)
    const pending = (id: string) => a.conv.onSnapshotDenied({ sessionId: id, requestId: sentFor(id).at(-1)!.requestId, reason: 'record_pending' })
    // ① 整理中先显示「整理中」，3 秒后自动重读，取到就显示记录。
    const meta = { version: 1, source: 'native', complete: true, startedAt: 1, endedAt: 2, outcome: {}, counts: { messages: 1, actions: 0, questions: 0, textBytes: 4 } } as const
    a.conv.watch('s1', 'record'); a.conv.ensureLoaded('s1', 'record')
    await vi.advanceTimersByTimeAsync(10)
    pending('s1')
    expect(a.conv.entries[convKey('s1', 'record')]!.unavailable).toBe('record_pending')
    await vi.advanceTimersByTimeAsync(3000)
    expect(sentFor('s1')).toHaveLength(2)
    a.conv.onSnapshot(full({ requestId: sentFor('s1')[1]!.requestId, rev: 1, lastSeq: 1, items: [item(1)], record: meta }))
    expect(a.conv.entries[convKey('s1', 'record')]).toMatchObject({ hydrated: true, unavailable: null })
    // 回包按请求投递：记录视图的回复没带记录元信息、直播视图的回复带了，都各回各的条目。
    a.conv.watch('s3', 'record'); a.conv.ensureLoaded('s3', 'record')
    a.conv.watch('s3'); a.conv.ensureLoaded('s3')
    // 同一个会话的两个视图共用一个请求节拍：第二个请求隔 1 秒多才发出。
    await vi.advanceTimersByTimeAsync(1500)
    const sentAs = (record: boolean) => sentFor('s3').find((r) => !!r.window?.record === record)!.requestId
    a.conv.onSnapshot(full({ sessionId: 's3', requestId: sentAs(true), rev: 1, lastSeq: 1, items: [item(1)] }))
    a.conv.onSnapshot(full({ sessionId: 's3', requestId: sentAs(false), rev: 1, lastSeq: 2, items: [item(2)], record: meta }))
    expect(a.conv.entries[convKey('s3', 'record')]!.items.map((x) => x.id)).toEqual(['i1'])
    expect(a.conv.entries['s3']!.items.map((x) => x.id)).toEqual(['i2'])
    // ② 一直整理不好：每次都回「整理中」，重读次数由到达时限推出，最后一次重读不早于时限，用完落成「读不出来」。
    a.conv.watch('s2', 'record'); a.conv.ensureLoaded('s2', 'record')
    await vi.advanceTimersByTimeAsync(10)
    const t0 = Date.now()
    for (const wait of RECORD_RETRY_DELAYS_MS) {
      pending('s2')
      await vi.advanceTimersByTimeAsync(wait)
    }
    expect(Date.now() - t0).toBeGreaterThanOrEqual(CONV_RECORD_ARRIVAL_WINDOW_MS)
    pending('s2')
    expect(sentFor('s2')).toHaveLength(1 + RECORD_RETRY_DELAYS_MS.length)
    expect(a.conv.entries[convKey('s2', 'record')]!.unavailable).toBe('record_failed')
  })

  // 判据 C3：库里读出的首屏与电脑上的尾巴按 id + 版本合并；hide / stored 不参与纪元与版本的连续性判断。
  it('库里首屏 + 电脑尾巴按 id 合并：版本小的不覆盖，库走得更远时补一页，hide / stored 不触发跳号重取', async () => {
    const a = setup()
    a.map.set('u1:s1:live', { v: 2, epoch: 'old', rev: 9, lastSeq: 9, olderSeq: 0, support: null, items: [item(9)], bytes: 12, usedAt: 1 })
    const release = a.conv.watch('s1'); a.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(10)
    expect(a.map.has('u1:s1:live')).toBe(false)
    expect(a.conv.entries['s1']!.hydrated).toBe(false)
    expect(a.requests[0]!.window).toEqual({ limit: 60 })
    const ver2 = { ...item(3, '库里的新版'), ver: 2 }
    a.conv.onSnapshot(full({ requestId: a.requests[0]!.requestId, epoch: 'st', stored: true, storedThrough: 3, lastSeq: 3, items: [item(1), item(2), ver2] }))
    // 首屏回来后向电脑要一份尾巴。
    await vi.advanceTimersByTimeAsync(1200)
    expect(a.requests[1]!.window).toEqual({ tail: true })
    a.conv.onEvent({ sessionId: 's1', op: 'hide', hides: [{ from: 1, to: 1 }] })
    a.conv.onSnapshot(full({ requestId: a.requests[1]!.requestId, tail: true, through: 4, epoch: 'e9', rev: 7, lastSeq: 6, items: [item(1), { ...item(3, '尾巴里的旧版'), ver: 1 }, item(5), item(6)] }))
    const e = a.conv.entries['s1']!
    expect(e.items.map((x) => x.text)).toEqual(['第 2 条', '库里的新版', '第 5 条', '第 6 条'])
    expect([e.epoch, e.rev]).toEqual(['e9', 7])
    // 电脑说已入库到第 4 条、首屏只到第 3 条：补一页。
    await vi.advanceTimersByTimeAsync(1200)
    expect(a.requests[2]!.window).toMatchObject({ afterSeq: 3 })
    a.conv.onSnapshot(full({ requestId: a.requests[2]!.requestId, stored: true, more: true }))
    expect(a.conv.entries['s1']!.fillPending).toBe(true)
    await vi.advanceTimersByTimeAsync(3000)
    expect(a.requests).toHaveLength(3)
    a.conv.loadOlder('s1')
    expect(a.requests[3]!.window).toMatchObject({ afterSeq: 3 })
    a.conv.onEvent({ sessionId: 's1', op: 'hide', hides: [{ from: 4, to: 4 }] })
    a.conv.onSnapshot(full({ requestId: a.requests[3]!.requestId, stored: true, storedThrough: 4, items: [item(4)] }))
    expect(a.conv.entries['s1']!.items.map((x) => x.id)).toEqual(['i2', 'i3', 'i5', 'i6'])
    // hide 删区间、不带纪元与版本：不重取、版本不动，其后的直播照常接上。
    a.conv.onEvent({ sessionId: 's1', op: 'hide', hides: [{ from: 2, to: 2 }] })
    a.conv.onEvent({ sessionId: 's1', epoch: 'e9', rev: 8, op: 'upsert', item: item(7) })
    await vi.advanceTimersByTimeAsync(3000)
    expect(a.requests).toHaveLength(4)
    expect(a.conv.entries['s1']!.items.map((x) => x.id)).toEqual(['i3', 'i5', 'i6', 'i7'])
    expect(a.conv.entries['s1']!.rev).toBe(8)
    expect(a.map.get('u1:s1:live')).toMatchObject({ v: 3, stored: true, storedThrough: 4, epoch: 'e9' })
    release()
    a.conv.watch('s1'); a.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(1200)
    expect(a.requests[4]!.window).toEqual({ limit: 60 })
    a.conv.onSnapshot(full({ requestId: a.requests[4]!.requestId, epoch: 'st', stored: true, storedThrough: 6, items: [item(6)] }))
    expect(a.conv.entries['s1']!.items.map((x) => x.id)).toEqual(['i6'])
    await vi.advanceTimersByTimeAsync(1200)
    a.conv.onSnapshot(full({ requestId: a.requests[5]!.requestId, epoch: 'e10', tail: true, through: 6, lastSeq: 6 }))
    a.conv.onEvent({ sessionId: 's1', op: 'hide', hides: [{ from: 6, to: 6 }] })
    await vi.advanceTimersByTimeAsync(100)
    expect(a.map.get('u1:s1:live')).toMatchObject({ invalidated: true, items: [] })
    // stored：首次整理完成，重取最新一窗。
    a.conv.onEvent({ sessionId: 's1', op: 'stored' })
    await vi.advanceTimersByTimeAsync(1200)
    expect(a.requests[6]!.window).toEqual({ limit: 60 })
    // 补页只在从已入库位置连续读到时前进：前面还有未读条目的一页（倒序的最新一页）不推进。
    a.conv.onSnapshot(full({ requestId: a.requests[6]!.requestId, epoch: 'st', stored: true, storedThrough: 2, items: [item(1), item(2)] }))
    await vi.advanceTimersByTimeAsync(1200)
    a.conv.onSnapshot(full({ requestId: a.requests.at(-1)!.requestId, epoch: 'e11', tail: true, through: 9, lastSeq: 9 }))
    await vi.advanceTimersByTimeAsync(1200)
    expect(a.requests.at(-1)!.window).toMatchObject({ afterSeq: 2 })
    a.conv.onSnapshot(full({ requestId: a.requests.at(-1)!.requestId, stored: true, storedThrough: 9, olderSeq: 7, items: [item(7), item(8), item(9)] }))
    expect(a.conv.entries['s1']!.storedThrough).toBe(2)
    // 尾巴第二页持续超时：重试接着取第二页，按页累计三次后停下，不退回首页重来。
    // 事件先补发挂着的那页补页，答完再取最新一窗，首屏回来再要尾巴。
    a.conv.onEvent({ sessionId: 's1', op: 'stored' })
    await vi.advanceTimersByTimeAsync(1200)
    expect(a.requests.at(-1)!.window).toMatchObject({ afterSeq: 2 })
    a.conv.onSnapshot(full({ requestId: a.requests.at(-1)!.requestId, stored: true, storedThrough: 9, items: [item(9)] }))
    await vi.advanceTimersByTimeAsync(1200)
    expect(a.requests.at(-1)!.window).toEqual({ limit: 60 })
    a.conv.onSnapshot(full({ requestId: a.requests.at(-1)!.requestId, epoch: 'st', stored: true, storedThrough: 9, items: [item(9)] }))
    await vi.advanceTimersByTimeAsync(1200)
    expect(a.requests.at(-1)!.window).toEqual({ tail: true })
    const firstPage = a.requests.length
    a.conv.onSnapshot(full({ requestId: a.requests.at(-1)!.requestId, epoch: 'e12', tail: true, more: true, through: 9, lastSeq: 12, items: [item(10)] }))
    await vi.advanceTimersByTimeAsync(120_000)
    expect(a.requests.slice(firstPage).map((r) => r.window).filter((w) => w?.tail)).toEqual([{ tail: true, afterSeq: 10 }, { tail: true, afterSeq: 10 }, { tail: true, afterSeq: 10 }])
    // 电脑刚重连、入库流还在打开：要尾巴按原请求号收到正忙，页面保留尾巴请求退避后重发，重发拿到尾页后并入。
    // 退避期间来增量只缓冲、不多发请求；三次用完后保持失败，事件不再自动重发，只有点「重试」才再发。
    const sent9 = () => a.requests.filter((r) => r.sessionId === 's9')
    const busy9 = (n: number) => a.conv.onSnapshotDenied({ sessionId: 's9', requestId: sent9()[n]!.requestId, reason: 'snapshot_busy' })
    a.conv.watch('s9'); a.conv.ensureLoaded('s9')
    await vi.advanceTimersByTimeAsync(10)
    a.conv.onSnapshot(full({ sessionId: 's9', requestId: sent9()[0]!.requestId, epoch: 'st', stored: true, storedThrough: 3, lastSeq: 3, items: [item(1)] }))
    await vi.advanceTimersByTimeAsync(1200)
    expect(sent9()[1]!.window).toEqual({ tail: true })
    busy9(1)
    await vi.advanceTimersByTimeAsync(500)
    a.conv.onEvent({ sessionId: 's9', epoch: 'e2', rev: 1, op: 'upsert', item: item(10) })
    await vi.advanceTimersByTimeAsync(100)
    expect(sent9()).toHaveLength(2)
    await vi.advanceTimersByTimeAsync(1000)
    expect(sent9()).toHaveLength(3)
    expect(sent9()[2]!.window).toEqual({ tail: true })
    busy9(2)
    await vi.advanceTimersByTimeAsync(3100)
    expect(sent9()).toHaveLength(4)
    busy9(3)
    expect(a.conv.entries['s9']!.sync).toBe('failed')
    a.conv.onEvent({ sessionId: 's9', epoch: 'e3', rev: 1, op: 'upsert', item: item(11) })
    await vi.advanceTimersByTimeAsync(20_000)
    expect(sent9()).toHaveLength(4)
    expect(a.conv.entries['s9']!.sync).toBe('failed')
    a.conv.retrySync('s9')
    await vi.advanceTimersByTimeAsync(1200)
    expect(sent9()).toHaveLength(5)
    a.conv.onSnapshot(full({ sessionId: 's9', requestId: sent9()[4]!.requestId, epoch: 'e1', tail: true, through: 3, lastSeq: 5, items: [item(5)] }))
    expect(a.conv.entries['s9']!.items.map((x) => x.id)).toContain('i5')
    // 开着的确认卡撤掉时那一帧丢了：补来的首份尾页里没有它就收掉，哪怕电脑确认的位置已经越过它。
    // 尾页没取完时，排在最后一条之后的先留着。
    const cards9 = () => a.conv.entries['s9']!.items.filter((x) => x.kind === 'waiting').map((x) => x.id)
    const missed9 = async (rev: number, seq: number) => {
      const wait: ConvItem = { id: `w${seq}`, seq, kind: 'waiting', state: 'open' }
      a.conv.onEvent({ sessionId: 's9', epoch: 'e1', rev, op: 'upsert', item: wait })
      await vi.advanceTimersByTimeAsync(100)
      expect(cards9()).toContain(wait.id)
      a.conv.onEvent({ sessionId: 's9', epoch: 'e1', rev: rev + 2, op: 'upsert', item: item(5) })
      await vi.advanceTimersByTimeAsync(1200)
      const asked = sent9().filter((r) => r.window?.tail).at(-1)!
      expect(asked.window).toEqual({ tail: true })
      return asked.requestId
    }
    a.conv.onSnapshot(full({ sessionId: 's9', requestId: await missed9(1, 6), epoch: 'e1', tail: true, through: 6, rev: 3, lastSeq: 6 }))
    expect(cards9()).toEqual([])
    a.conv.onSnapshot(full({ sessionId: 's9', requestId: await missed9(4, 8), epoch: 'e1', tail: true, more: true, through: 6, rev: 6, lastSeq: 9, items: [item(7)] }))
    expect(cards9()).toEqual(['w8'])
    // 电脑主动推来的整窗（不带请求号、不是尾巴、新纪元、只含续读后的几条）。
    const sent7 = () => a.requests.filter((r) => r.sessionId === 's7')
    const busy7 = () => a.conv.onSnapshotDenied({ sessionId: 's7', requestId: sent7().at(-1)!.requestId, reason: 'snapshot_busy' })
    const pushed = (sessionId: string) => a.conv.onSnapshot(full({ sessionId, epoch: 'pushed', rev: 1, lastSeq: 9, items: [item(9)] }))
    const ids = (sessionId: string) => a.conv.entries[sessionId]!.items.map((x) => x.id)
    a.conv.watch('s7'); a.conv.ensureLoaded('s7')
    await vi.advanceTimersByTimeAsync(10)
    // 首屏还没回来、尚未走库：照旧落地，随后库里的首屏整份替换。
    pushed('s7')
    expect(ids('s7')).toEqual(['i9'])
    a.conv.onSnapshot(full({ sessionId: 's7', requestId: sent7()[0]!.requestId, epoch: 'st', stored: true, storedThrough: 6, lastSeq: 6, olderSeq: 5, items: [item(5), item(6)] }))
    expect(ids('s7')).toEqual(['i5', 'i6'])
    await vi.advanceTimersByTimeAsync(1200)
    expect(sent7().map((r) => r.window)).toEqual([{ limit: 60 }, { tail: true }])
    const shown = () => {
      const { items, stored, storedThrough, olderSeq, epoch, rev, nav, navState } = a.conv.entries['s7']!
      return { items, stored, storedThrough, olderSeq, epoch, rev, nav, navState }
    }
    const before = shown()
    busy7()
    pushed('s7') // 退避中：不落地、不多发。
    expect(shown()).toEqual(before)
    await vi.advanceTimersByTimeAsync(1600)
    expect(sent7()).toHaveLength(3)
    pushed('s7') // 在途：同样不重复发。
    await vi.advanceTimersByTimeAsync(1200)
    expect(sent7()).toHaveLength(3)
    busy7()
    await vi.advanceTimersByTimeAsync(3100)
    busy7()
    expect([sent7().length, a.conv.entries['s7']!.sync]).toEqual([4, 'failed'])
    // 次数用完后电脑又推整窗：重新要一次尾巴，次数从头计（再被拒仍会自动重发）。
    pushed('s7')
    await vi.advanceTimersByTimeAsync(1200)
    expect([sent7().length, sent7()[4]!.window]).toEqual([5, { tail: true }])
    busy7()
    await vi.advanceTimersByTimeAsync(1600)
    expect(sent7()).toHaveLength(6)
    expect(shown()).toEqual(before)
    a.conv.onSnapshot(full({ sessionId: 's7', requestId: sent7()[5]!.requestId, epoch: 'pushed', rev: 1, tail: true, through: 6, lastSeq: 9, items: [item(9)] }))
    expect(ids('s7')).toEqual(['i5', 'i6', 'i9'])
    expect(a.conv.entries['s7']!.olderSeq).toBe(5)
    await vi.advanceTimersByTimeAsync(1200)
    a.conv.loadOlder('s7')
    await vi.advanceTimersByTimeAsync(1200)
    expect(sent7().at(-1)!.window).toMatchObject({ beforeSeq: 5 })
    // 不走库的对话：整窗照旧整份替换。
    a.conv.watch('s6'); a.conv.ensureLoaded('s6')
    await vi.advanceTimersByTimeAsync(10)
    a.conv.onSnapshot(full({ sessionId: 's6', requestId: a.requests.at(-1)!.requestId, lastSeq: 2, items: [item(1), item(2)] }))
    pushed('s6')
    expect(ids('s6')).toEqual(['i9'])
  })

  it.each([
    ['中继随后直接向电脑取整窗', false],
    ['中继仍从库里给首屏', true],
  ])('要尾页却收到整窗：重取一次整窗，不停在旧内容也不来回重取（%s）', async (_, relayStillStored) => {
    const a = setup()
    a.conv.watch('s1'); a.conv.ensureLoaded('s1')
    await vi.advanceTimersByTimeAsync(10)
    const answer = async (over: Partial<ConvSnapshot>) => {
      a.conv.onSnapshot(full({ requestId: a.requests.at(-1)!.requestId, ...over }))
      await vi.advanceTimersByTimeAsync(3000)
    }
    const page = { epoch: 'st', stored: true, storedThrough: 1, lastSeq: 1, items: [item(1)] }
    await answer(page)
    const whole = { epoch: 'e2', rev: 1, lastSeq: 2, items: [item(1), item(2)] }
    await answer(whole)
    expect(a.requests.map((r) => r.window)).toEqual([{ limit: 60 }, { tail: true }, { limit: 60 }])
    if (relayStillStored) {
      await answer(page)
      await answer(whole)
      expect(a.requests.map((r) => r.window).slice(3)).toEqual([{ tail: true }])
    } else {
      await answer(whole)
      expect(a.conv.entries['s1']!.items.map((x) => x.id)).toEqual(['i1', 'i2'])
      expect(a.requests).toHaveLength(3)
    }
  })

  // 判据 C5：有引用按大内容读取路由分页取全文，没有引用照旧走 conv.edit。
  it('完整输出与差异按引用读取', async () => {
    vi.useRealTimers()
    const urls: string[] = []
    vi.stubGlobal('fetch', vi.fn(async (url: string) => {
      urls.push(url)
      const first = url.includes('offset=0')
      return { ok: true, json: async () => (first ? { content: '前半', nextOffset: 6 } : { content: '后半' }) } as Response
    }))
    expect(await loadEditDiff('s1', 'a1', 0, { id: 'h1', bytes: 12 })).toBe('前半后半')
    expect(urls).toHaveLength(2)
    expect(urls[0]).toContain('/sessions/s1/conv-blobs/h1?offset=0')
    expect(urls[1]).toContain('offset=6')
    expect(await loadEditDiff('s1', 'a1', 0)).toBe('旧路径的差异')
    expect(kite.requestConvEdit).toHaveBeenCalledWith('s1', 'a1', 0)
    vi.unstubAllGlobals()
  })
})
