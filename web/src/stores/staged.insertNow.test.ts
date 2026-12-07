import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { installTestAuth } from '../test/auth.fixture'

import { createPinia, setActivePinia } from 'pinia'
import { useStagedStore } from './staged'
import type { StagedList } from '../wire/events'


// 「立即发送」每次都是同一个动作：向服务端提交 /send（服务端按「忙时插进这一轮」送，网页不自己判断忙不忙）。
// 连点三次：每一次都真的发出去，不被上一次的结果吞掉；上一次被拒也不会卡住下一次。
const list = (rev: number, ids: string[]): StagedList =>
  ({ sessionId: 's1', rev, mode: 'busy', max: 10, items: ids.map((id) => ({ id, text: id, at: 1 })) }) as unknown as StagedList

const calls: Array<{ url: string; method: string; body: { rev: number; requestId: string } }> = []

beforeEach(() => installTestAuth())

beforeEach(() => {
  setActivePinia(createPinia())
  calls.length = 0
  vi.stubEnv('DEV', false) // 走真实的网络层（不进演示服务），fetch 由本文件桩住
  let rev = 1
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init: RequestInit) => {
      calls.push({ url, method: String(init.method), body: JSON.parse(String(init.body ?? '{}')) })
      rev += 1
      return new Response(JSON.stringify({ result: 'ok', list: list(rev, ['m2', 'm3']) }), { status: 200 })
    }),
  )
})
afterEach(() => {
  vi.unstubAllGlobals()
  vi.unstubAllEnvs()
})

describe('立即发送：连点三次', () => {
  it('三次都向服务端提交 /send，带当时最新的版本，每次是一个新请求', async () => {
    const store = useStagedStore()
    store.apply(list(1, ['m1', 'm2', 'm3']))
    for (const id of ['m1', 'm2', 'm3']) {
      const r = await store.insertNow('s1', id)
      expect(r?.ok).toBe(true)
    }
    expect(calls.map((c) => [c.method, c.url.replace(/^.*\/sessions/, '/sessions')])).toEqual([
      ['POST', '/sessions/s1/staged/m1/send'],
      ['POST', '/sessions/s1/staged/m2/send'],
      ['POST', '/sessions/s1/staged/m3/send'],
    ])
    expect(calls.map((c) => c.body.rev)).toEqual([1, 2, 3])
    expect(new Set(calls.map((c) => c.body.requestId)).size).toBe(3)
  })

  it('上一次被拒（版本旧了）不会让下一次点击失效：用服务端回的最新列表继续', async () => {
    const store = useStagedStore()
    store.apply(list(1, ['m1', 'm2']))
    ;(globalThis.fetch as ReturnType<typeof vi.fn>).mockImplementationOnce(async (url: string, init: RequestInit) => {
      calls.push({ url, method: String(init.method), body: JSON.parse(String(init.body)) })
      return new Response(JSON.stringify({ error: 'stale', list: list(5, ['m1', 'm2']) }), { status: 409 })
    })
    const first = await store.insertNow('s1', 'm1')
    expect(first?.ok).toBe(false)
    const second = await store.insertNow('s1', 'm1')
    expect(second?.ok).toBe(true)
    expect(calls.map((c) => c.body.rev)).toEqual([1, 5])
    expect(store.pending.s1).toBe(false)
  })

  it('同一会话在途时的重复点击合并成一次（不发两遍），在途结束后再点照常发', async () => {
    const store = useStagedStore()
    store.apply(list(1, ['m1']))
    const a = store.insertNow('s1', 'm1')
    const b = store.insertNow('s1', 'm1')
    expect(await b).toBeNull()
    expect((await a)?.ok).toBe(true)
    const c = await store.insertNow('s1', 'm1')
    expect(c?.ok).toBe(true)
    expect(calls).toHaveLength(2)
  })
})
