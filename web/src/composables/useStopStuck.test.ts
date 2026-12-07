import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { effectScope, nextTick, ref } from 'vue'
import { useStopStuck } from './useStopStuck'

describe('useStopStuck', () => {
  beforeEach(() => vi.useFakeTimers())
  afterEach(() => vi.useRealTimers())

  function setup() {
    const sid = ref('s1')
    const turn = ref('t1')
    const scope = effectScope()
    const api = scope.run(() => useStopStuck(() => sid.value, () => turn.value, 30_000))!
    return { sid, turn, scope, ...api }
  }

  it('停止 30 秒后同一轮还在跑：提示没停下来', () => {
    const s = setup()
    s.noteStop()
    vi.advanceTimersByTime(29_999)
    expect(s.stuck.value).toBe(false)
    vi.advanceTimersByTime(1)
    expect(s.stuck.value).toBe(true)
  })

  it('这一轮结束了就收起，不再提示', async () => {
    const s = setup()
    s.noteStop()
    vi.advanceTimersByTime(30_000)
    expect(s.stuck.value).toBe(true)
    s.turn.value = ''
    await nextTick()
    expect(s.stuck.value).toBe(false)
  })

  it('到点前已经停下：一直不提示', async () => {
    const s = setup()
    s.noteStop()
    vi.advanceTimersByTime(5_000)
    s.turn.value = ''
    await nextTick()
    vi.advanceTimersByTime(60_000)
    expect(s.stuck.value).toBe(false)
  })

  it('换了会话不串：在别的会话里不提示', async () => {
    const s = setup()
    s.noteStop()
    s.sid.value = 's2'
    await nextTick()
    vi.advanceTimersByTime(60_000)
    expect(s.stuck.value).toBe(false)
  })

  it('同一轮连按停止不重新计时；没有在跑的轮不计时', () => {
    const s = setup()
    s.noteStop()
    vi.advanceTimersByTime(20_000)
    s.noteStop()
    vi.advanceTimersByTime(10_000)
    expect(s.stuck.value).toBe(true)
    const idle = setup()
    idle.turn.value = ''
    idle.noteStop()
    vi.advanceTimersByTime(60_000)
    expect(idle.stuck.value).toBe(false)
  })
})
