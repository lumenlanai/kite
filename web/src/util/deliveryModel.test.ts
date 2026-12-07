import { describe, expect, it } from 'vitest'
import { canCancel, canWithdraw, deliveryUi, isNativeQueuedReason, responseDeliveryState, showLocalBubble, type DeliveryRecord } from './deliveryModel'
import { withLocalDeliveries } from './chatModel'

const T0 = Date.parse('2026-11-04T00:00:00Z')
const rec = (over: Partial<DeliveryRecord>): DeliveryRecord =>
  ({ sessionId: 's', deliveryId: 'd', text: 'hi', source: 'web', state: 'pending', outcome: '', createdAt: new Date(T0).toISOString(), updatedAt: new Date(T0).toISOString(), ...over }) as DeliveryRecord

describe('未读没有计时：不再有「还没回音」', () => {
  it('满 30 秒（乃至一小时）仍是未读；从一开始就可撤回', () => {
    const d = rec({ state: 'inflight', outcome: '' })
    expect(deliveryUi(d)).toBe('sending')
    const stateAt = (now: number, r: DeliveryRecord) => (withLocalDeliveries([], [r], now).find((e) => e.kind === 'user') as { delivery: string }).delivery
    expect(stateAt(T0 + 29_000, d)).toBe('unread')
    expect(stateAt(T0 + 30_000, d)).toBe('unread')
    expect(stateAt(T0 + 3_600_000, d)).toBe('unread')
    expect(canWithdraw(d, T0 + 29_000)).toBe(true)
    expect(canWithdraw(d, T0 + 30_000)).toBe(true)
    // 钩子待取（waiting_tool）同样只说未读。
    expect(stateAt(T0 + 60_000, rec({ state: 'inflight', outcome: 'waiting', reason: 'waiting_tool' }))).toBe('unread')
  })

  it('未读撤回的例外：已撤回 / 撤不回 / 本机没发出去 / 刚收到已写入回执的不再给撤回', () => {
    expect(canWithdraw(rec({ state: 'inflight', outcome: '', withdrawTooLate: true }), T0)).toBe(false)
    expect(canWithdraw(rec({ state: 'failed', outcome: 'failed', reason: 'canceled' }), T0)).toBe(false)
    expect(canWithdraw(rec({ state: 'pending', outcome: '', localError: true }), T0)).toBe(false)
    expect(canWithdraw(rec({ state: 'inflight', outcome: '', writtenUnread: true }), T0)).toBe(false)
  })

  it('已点过撤回、还在等确认的不重复点', () => {
    const d = rec({ state: 'inflight', outcome: '', cancelRequested: true })
    expect(canWithdraw(d, T0 + 60_000)).toBe(false)
  })

  it('等这一轮结束 / 等前一条：服务端给了原因就一直可以撤回，且不是失败也不说排队', () => {
    for (const reason of ['waiting_turn', 'waiting_turn_no_interject', 'waiting_previous']) {
      const d = rec({ state: 'inflight', outcome: 'waiting', reason })
      expect(deliveryUi(d)).toBe('sending')
      expect(canWithdraw(d, T0)).toBe(true)
    }
  })

  it('排队项可取消；未读（可能已在写）不可取消', () => {
    expect(canCancel(rec({ outcome: 'queued_busy' }))).toBe(true)
    expect(canCancel(rec({ state: 'inflight', outcome: '' }))).toBe(false)
    // 强制送达没等到 Codex 停下：这条仍在它的排队里。
    expect(isNativeQueuedReason('force_not_stopped')).toBe(true)
  })

  it('没能确认的话有原文或附件就一直画（61 秒后仍在）；没有原文也没有附件的保持按已送达 60 秒收起', () => {
    const kept = rec({ state: 'done', outcome: 'not_confirmed', reason: 'echo_mismatch' })
    expect(showLocalBubble(kept, T0 + 61_000)).toBe(true)
    expect(showLocalBubble(kept, T0 + 3_600_000)).toBe(true)
    expect(showLocalBubble({ ...kept, text: '', attachments: [{ kind: 'image', path: '/a.png', name: 'a.png', mime: 'image/png', size: 1 }] }, T0 + 61_000)).toBe(true)
    expect(showLocalBubble({ ...kept, text: '' }, T0 + 30_000)).toBe(true)
    expect(showLocalBubble({ ...kept, text: '' }, T0 + 61_000)).toBe(false)
  })

  it('原因码 canceled 是已取消，不是失败', () => {
    expect(deliveryUi(rec({ state: 'failed', outcome: 'failed', reason: 'canceled' }))).toBe('canceled')
    expect(deliveryUi(rec({ state: 'failed', outcome: 'failed', reason: 'timeout' }))).toBe('failed')
  })
})

describe('收到回应才算送达的会话（DeepSeek）', () => {
  it('written 带 writtenAt：已交给智能体；超过 10 分钟没回应提示仍在处理', () => {
    const d = rec({ outcome: 'written', writtenAt: new Date(T0).toISOString() })
    expect(responseDeliveryState(d, T0 + 60_000)).toBe('written')
    expect(responseDeliveryState(d, T0 + 10 * 60_000)).toBe('written_long')
  })
  it('能力说「写进记录就算送达」时，这几种状态一概没有', () => {
    const d = rec({ outcome: 'written', writtenAt: new Date(T0).toISOString() })
    expect(responseDeliveryState(d, T0 + 60_000, 'record')).toBeNull()
  })
  it('没确认且原因 uncertain → 拿不准；等这一轮 → waiting_turn；本机没发出去不适用', () => {
    expect(responseDeliveryState(rec({ outcome: 'not_confirmed', reason: 'uncertain' }), T0)).toBe('uncertain')
    expect(responseDeliveryState(rec({ outcome: 'waiting', reason: 'waiting_turn' }), T0)).toBe('waiting_turn')
    expect(responseDeliveryState(rec({ outcome: 'waiting', reason: 'waiting_turn', localError: true }), T0)).toBeNull()
  })
})

describe('已写入的消息：满 5 分钟仍没回音给撤回入口', () => {
  const written = (over: Partial<DeliveryRecord> = {}) =>
    rec({ state: 'done', outcome: 'written', writtenAt: new Date(T0).toISOString(), ...over })

  it('从写入时刻起算：4 分 59 秒不给，5 分钟整给', () => {
    const d = written()
    expect(canWithdraw(d, T0 + 299_000)).toBe(false)
    expect(canWithdraw(d, T0 + 300_000)).toBe(true)
  })

  it('不从发出时刻起算：很早发出、刚写入的不给', () => {
    const d = written({ createdAt: new Date(T0 - 3_600_000).toISOString(), writtenAt: new Date(T0).toISOString() })
    expect(canWithdraw(d, T0 + 60_000)).toBe(false)
  })

  it('没有写入时刻（写进输入框就算送达的会话）不给；点过撤回或已被告知撤不回的不给', () => {
    expect(canWithdraw(written({ writtenAt: undefined }), T0 + 600_000)).toBe(false)
    expect(canWithdraw(written({ cancelRequested: true }), T0 + 600_000)).toBe(false)
    expect(canWithdraw(written({ withdrawTooLate: true }), T0 + 600_000)).toBe(false)
  })
})
