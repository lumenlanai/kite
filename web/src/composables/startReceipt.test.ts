import { describe, expect, it } from 'vitest'
import { LATE_SUCCESS_MS, startReceipt, type ReceiptPhase } from './startReceipt'
import type { SessionError, SessionStarted } from '../wire/events'
import type { Session } from '../wire/view'

// 假计时器：手动推进时间，按到期顺序触发。
function clock() {
  let now = 0
  let seq = 0
  const pending = new Map<number, { at: number; fn: () => void }>()
  return {
    timers: {
      set: (fn: () => void, ms: number) => {
        const id = ++seq
        pending.set(id, { at: now + ms, fn })
        return id
      },
      clear: (h: unknown) => void pending.delete(h as number),
    },
    advance(ms: number) {
      const end = now + ms
      for (;;) {
        const next = [...pending].filter(([, p]) => p.at <= end).sort((a, b) => a[1].at - b[1].at)[0]
        if (!next) break
        pending.delete(next[0])
        now = next[1].at
        next[1].fn()
      }
      now = end
    },
  }
}

function setup(over: { baseline?: string[]; target?: { machineId: string; workspace: string; agent?: string; shell?: boolean } } = {}) {
  const c = clock()
  const phases: ReceiptPhase[] = []
  const landings: { id: string; late: boolean }[] = []
  const r = startReceipt({
    requestId: 'rq1',
    target: over.target ?? { machineId: 'm1', workspace: '/work/a', agent: 'claude' },
    baselineSessionIds: new Set(over.baseline ?? []),
    onPhase: (p) => phases.push(p),
    onLanding: (id, info) => landings.push({ id, late: info.lateAfterFailure }),
    timers: c.timers,
  })
  return { r, c, phases, landings }
}

const started = (sessionId: string, requestId = 'rq1') => ({ sessionId, requestId }) as SessionStarted
const failed = (requestId = 'rq1') => ({ requestId, message: 'boom', code: 'spawn_failed' }) as SessionError
const sess = (over: Partial<Session>): Session =>
  ({ id: 's', machineId: 'm1', agent: 'claude', vendor: 'claude', workspace: '/work/a', title: '', running: true, startedAt: '', updatedAt: '', ...over }) as Session

describe('新建对话回执状态机', () => {
  it('30 秒无回执是灰字「还在打开」，150 秒才是「没等到回音」，都不是失败', () => {
    const { r, c, phases } = setup()
    expect(r.phase()).toBe('sending')
    r.sent()
    expect(r.phase()).toBe('waiting')
    c.advance(29_999)
    expect(r.phase()).toBe('waiting')
    c.advance(2)
    expect(r.phase()).toBe('slow')
    c.advance(120_000)
    expect(r.phase()).toBe('unconfirmed')
    expect(phases).not.toContain('failed')
  })

  it('session.started 带同一个 requestId 就落地；别的 requestId 不认', () => {
    const { r, landings } = setup()
    r.sent()
    expect(r.feedOutcome(started('sx', 'other'))).toBe(false)
    expect(landings).toEqual([])
    expect(r.feedOutcome(started('s1'))).toBe(true)
    expect(landings).toEqual([{ id: 's1', late: false }])
    expect(r.phase()).toBe('landing')
  })

  it('成功只落地一次：快照与回执先后到达不重复', () => {
    const { r, landings } = setup()
    r.sent()
    r.feedOutcome(started('s1'))
    r.feedSessions([sess({ id: 's1', startRequestId: 'rq1' })])
    expect(landings).toHaveLength(1)
  })

  it('已显示失败之后，150 秒内的成功证据仍算数，并标记「失败后才成功」', () => {
    const { r, c, landings } = setup()
    r.sent()
    r.feedOutcome(failed())
    expect(r.phase()).toBe('failed')
    c.advance(LATE_SUCCESS_MS - 1000)
    r.feedSessions([sess({ id: 's9', startRequestId: 'rq1' })])
    expect(landings).toEqual([{ id: 's9', late: true }])
  })

  it('失败之后窗口过了，失败成为定论，迟到的成功证据不再认', () => {
    const { r, c, landings } = setup()
    r.sent()
    r.feedOutcome(failed())
    c.advance(LATE_SUCCESS_MS + 1000)
    r.feedSessions([sess({ id: 's9', startRequestId: 'rq1' })])
    expect(landings).toEqual([])
    expect(r.phase()).toBe('failed')
  })

  it('已经落地之后到的错误作废（一个 requestId 只有一个真相）', () => {
    const { r, phases } = setup()
    r.sent()
    r.feedOutcome(started('s1'))
    r.feedOutcome(failed())
    expect(phases).not.toContain('failed')
    expect(r.phase()).toBe('landing')
  })

  it('旧 relay 没有 startRequestId：同机、同类型、同目录的唯一新增会话才算', () => {
    const a = setup({ baseline: ['old'] })
    a.r.sent()
    a.r.feedSessions([sess({ id: 'old' }), sess({ id: 'new1' })])
    expect(a.landings).toEqual([{ id: 'new1', late: false }])

    // 两个候选：猜不准就不猜
    const b = setup()
    b.r.sent()
    b.r.feedSessions([sess({ id: 'x1' }), sess({ id: 'x2' })])
    expect(b.landings).toEqual([])

    // 别的目录 / 别的机器 / 别的智能体都不算
    const c2 = setup()
    c2.r.sent()
    c2.r.feedSessions([sess({ id: 'y1', workspace: '/other' }), sess({ id: 'y2', machineId: 'm2' }), sess({ id: 'y3', agent: 'codex' })])
    expect(c2.landings).toEqual([])
  })

  it('已经收到失败回执后，不采用「唯一新增会话」兜底（免得劫持别人的会话）', () => {
    const { r, landings } = setup()
    r.sent()
    r.feedOutcome(failed())
    r.feedSessions([sess({ id: 'someone-elses' })])
    expect(landings).toEqual([])
  })

  it('目录盘符大小写与尾斜杠不同写法算同一个目录', () => {
    const t2 = setup({ target: { machineId: 'm1', workspace: 'C:/Work/A/', agent: 'claude' } })
    t2.r.sent()
    t2.r.feedSessions([sess({ id: 'w2', workspace: 'c:/work/a' })])
    expect(t2.landings).toEqual([{ id: 'w2', late: false }])
  })

  it('作废之后任何回执都不认', () => {
    const { r, landings } = setup()
    r.sent()
    r.invalidate()
    expect(r.feedOutcome(started('s1'))).toBe(false)
    r.feedSessions([sess({ id: 's1', startRequestId: 'rq1' })])
    expect(landings).toEqual([])
  })
})
