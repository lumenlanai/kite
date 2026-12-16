import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  allowLiveConvCache,
  dropLiveConvCache,
  flushConvCache,
  readConvCache,
  scheduleConvCacheWrite,
  setConvCacheAccount,
  setConvCacheBackendForTest,
  type CachedConv,
  type CacheSnapshot,
  type ConvCacheBackend,
} from './convCache'
import type { ConvItem } from '../wire/events'

// 内存后端：和 IndexedDB 一样按键存取、能列出每条的大小与最近使用时间。
function memoryBackend() {
  const map = new Map<string, unknown>()
  const backend: ConvCacheBackend = {
    get: async (k) => map.get(k),
    put: async (k, v) => void map.set(k, v),
    remove: async (k) => void map.delete(k),
    list: async () =>
      [...map].map(([key, v]) => {
        const c = v as Partial<CachedConv>
        return { key, bytes: c.bytes ?? 0, usedAt: c.usedAt ?? 0 }
      }),
  }
  return { map, backend }
}

const item = (n: number): ConvItem => ({ id: `i${n}`, seq: n, kind: 'text', text: `第 ${n} 条` })
const snap = (n: number, over: Partial<CacheSnapshot> = {}): CacheSnapshot => ({
  epoch: 'e1',
  rev: n,
  lastSeq: n,
  olderSeq: 0,
  support: null,
  items: Array.from({ length: n }, (_, i) => item(i + 1)),
  ...over,
})

beforeEach(() => {
  vi.useFakeTimers()
})
afterEach(() => {
  setConvCacheBackendForTest(null)
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

describe('convCache', () => {
  it('写入按防抖：停止变化 2 秒后写最新内容，持续变化最迟 10 秒写一次；再读回来与写入一致', async () => {
    const { backend, map } = memoryBackend()
    const puts: number[] = []
    const rawPut = backend.put
    backend.put = async (k, v) => {
      puts.push(v.rev)
      await rawPut(k, v)
    }
    setConvCacheBackendForTest(backend)
    setConvCacheAccount('u1')
    let cur = snap(2)
    scheduleConvCacheWrite('s1', 'live', () => cur)
    cur = snap(3)
    scheduleConvCacheWrite('s1', 'live', () => cur)
    expect(map.size).toBe(0)
    await vi.advanceTimersByTimeAsync(2100)
    expect(map.size).toBe(1)
    const got = await readConvCache('s1', 'live')
    expect(got?.rev).toBe(3)
    expect(got?.items).toHaveLength(3)
    // 每 500ms 变化一次：10 秒内一次不写，到第 10 秒恰好写 1 次，写的是到点时的最新内容。
    puts.length = 0
    for (let i = 1; i <= 20; i++) {
      const cur = snap(10 + i)
      scheduleConvCacheWrite('s2', 'live', () => cur)
      await vi.advanceTimersByTimeAsync(500)
      if (i < 20) expect(puts).toHaveLength(0)
    }
    await vi.advanceTimersByTimeAsync(10)
    expect(puts).toEqual([30])

    // 还原默认后端、装一个全局 indexedDB 桩：读缓存时以当前库名打开 1 次，且不再去删旧库。
    setConvCacheBackendForTest(null)
    setConvCacheAccount('u1')
    const opened: unknown[][] = []
    let deleted = 0
    vi.stubGlobal('indexedDB', {
      open: (...args: unknown[]) => {
        opened.push(args)
        const tx: { objectStore: () => unknown; oncomplete?: () => void } = {
          objectStore: () => ({
            get: () => {
              const r: { result: undefined; onsuccess?: () => void } = { result: undefined }
              queueMicrotask(() => { r.onsuccess?.(); tx.oncomplete?.() })
              return r
            },
          }),
        }
        const req: { result: unknown; onsuccess?: () => void } = { result: { transaction: () => tx, close: () => {} } }
        queueMicrotask(() => req.onsuccess?.())
        return req
      },
      deleteDatabase: () => { deleted++ },
    })
    await readConvCache('s9', 'live')
    expect(opened).toEqual([['kite-conv-cache-v2', 1]])
    expect(deleted).toBe(0)
  })

  it('对话结束删掉进行中的缓存，之后迟到的写入被忽略，续接后恢复；记录视图的缓存不受影响', async () => {
    const { backend } = memoryBackend()
    setConvCacheBackendForTest(backend)
    setConvCacheAccount('u1')
    scheduleConvCacheWrite('s1', 'live', () => snap(2))
    scheduleConvCacheWrite('s1', 'record', () => snap(2, { epoch: 'rec:abc' }))
    await vi.advanceTimersByTimeAsync(2100)
    expect(await readConvCache('s1', 'live')).not.toBeNull()
    await dropLiveConvCache('s1')
    expect(await readConvCache('s1', 'live')).toBeNull()
    expect(await readConvCache('s1', 'record')).not.toBeNull()
    scheduleConvCacheWrite('s1', 'live', () => snap(5))
    await vi.advanceTimersByTimeAsync(2100)
    expect(await readConvCache('s1', 'live')).toBeNull()
    allowLiveConvCache('s1')
    scheduleConvCacheWrite('s1', 'live', () => snap(5))
    await vi.advanceTimersByTimeAsync(2100)
    expect((await readConvCache('s1', 'live'))?.rev).toBe(5)
  })

  it('退出登录或换号：上一个账号的缓存全部清掉，另一个账号的不动', async () => {
    const { backend, map } = memoryBackend()
    setConvCacheBackendForTest(backend)
    setConvCacheAccount('u1')
    scheduleConvCacheWrite('a', 'live', () => snap(1))
    scheduleConvCacheWrite('b', 'record', () => snap(1))
    await vi.advanceTimersByTimeAsync(2100)
    setConvCacheAccount('u2')
    scheduleConvCacheWrite('c', 'live', () => snap(1))
    await vi.advanceTimersByTimeAsync(2100)
    setConvCacheAccount('u1')
    scheduleConvCacheWrite('a', 'live', () => snap(1))
    await vi.advanceTimersByTimeAsync(2100)
    setConvCacheAccount('')
    await vi.advanceTimersByTimeAsync(10)
    expect([...map.keys()].filter((k) => k.startsWith('u1:'))).toEqual([])
    expect([...map.keys()].some((k) => k.startsWith('u2:'))).toBe(false) // 换到 u1 时 u2 的也被清了：缓存只属于当前账号
  })

  it('损坏的缓存（版本不符、条目不是数组）被删掉并按没有缓存处理', async () => {
    const { backend, map } = memoryBackend()
    setConvCacheBackendForTest(backend)
    setConvCacheAccount('u1')
    map.set('u1:bad:live', { v: 99, epoch: 'e', rev: 1, lastSeq: 1, olderSeq: 0, items: [] })
    map.set('u1:bad2:live', { v: 3, epoch: 'e', rev: 1, lastSeq: 1, olderSeq: 0, items: 'oops' })
    map.set('u1:legacy:live', { v: 1, epoch: 'e', rev: 1, lastSeq: 1, olderSeq: 0, items: [item(1)] })
    expect(await readConvCache('bad', 'live')).toBeNull()
    expect(await readConvCache('bad2', 'live')).toBeNull()
    expect(await readConvCache('legacy', 'live')).toBeNull()
    expect(map.size).toBe(0)
  })

  it('总量超过上限时按最久未用淘汰，当前这条保留', async () => {
    const { backend, map } = memoryBackend()
    setConvCacheBackendForTest(backend)
    setConvCacheAccount('u1')
    const MB = 1024 * 1024
    map.set('u1:old:live', { v: 3, epoch: 'e', rev: 1, lastSeq: 1, olderSeq: 0, items: [item(1)], bytes: 50 * MB, usedAt: 1 })
    map.set('u1:mid:live', { v: 3, epoch: 'e', rev: 1, lastSeq: 1, olderSeq: 0, items: [item(1)], bytes: 20 * MB, usedAt: 2 })
    scheduleConvCacheWrite('new', 'live', () => snap(3))
    await vi.advanceTimersByTimeAsync(2100)
    expect(map.has('u1:old:live')).toBe(false)
    expect(map.has('u1:mid:live')).toBe(true)
    expect(map.has('u1:new:live')).toBe(true)
  })

  it('关页前 flush 立刻写出排队的内容', async () => {
    const { backend, map } = memoryBackend()
    setConvCacheBackendForTest(backend)
    setConvCacheAccount('u1')
    scheduleConvCacheWrite('s1', 'live', () => snap(2))
    flushConvCache()
    await vi.advanceTimersByTimeAsync(0)
    expect(map.size).toBe(1)
  })

  it('存储不可用（读写抛错）时整层停用，不抛、读回 null', async () => {
    const broken: ConvCacheBackend = {
      get: async () => { throw new Error('denied') },
      put: async () => { throw new Error('denied') },
      remove: async () => { throw new Error('denied') },
      list: async () => { throw new Error('denied') },
    }
    setConvCacheBackendForTest(broken)
    setConvCacheAccount('u1')
    expect(await readConvCache('s1', 'live')).toBeNull()
    scheduleConvCacheWrite('s1', 'live', () => snap(2))
    await vi.advanceTimersByTimeAsync(2100)
    expect(await readConvCache('s1', 'live')).toBeNull()
  })
})
