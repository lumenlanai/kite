import { describe, expect, it } from 'vitest'
import type { ConvItem } from '../wire/events'
import type { DeliveryRecord } from './deliveryModel'
import { chatEntriesOf, withLocalDeliveries } from './chatModel'

// 对话记录里已经有这条用户消息（daemon 写出 prompt 时记下、带 deliveryId），记录里一律先算「已送达」；
// 送达记录说这一轮没处理成时，气泡必须写失败——一条消息只有一个状态。
const T0 = Date.parse('2026-11-23T00:45:27Z')
const items: ConvItem[] = [
  { id: 't1', seq: 1, kind: 'turn', state: 'done', startedAt: T0 },
  { id: 'u1', seq: 2, kind: 'user', turn: 't1', text: 'hi', deliveryId: 'd1', at: T0 },
]
const rec = (over: Partial<DeliveryRecord>): DeliveryRecord =>
  ({ sessionId: 's1', deliveryId: 'd1', text: 'hi', source: 'web', state: 'done', outcome: 'delivered', createdAt: new Date(T0).toISOString(), updatedAt: new Date(T0).toISOString(), ...over }) as DeliveryRecord
const userOf = (records: DeliveryRecord[]) => withLocalDeliveries(chatEntriesOf(items), records, T0 + 1000).find((e) => e.kind === 'user')

describe('配上对的气泡跟着送达记录写失败', () => {
  it('送达记录是 failed / key_missing：气泡写失败、带原因、原文可再发；记录是已送达则不变', () => {
    const failed = userOf([rec({ state: 'failed', outcome: 'failed', reason: 'key_missing' })])
    expect(failed).toMatchObject({ delivery: 'failed', deliveryReason: 'key_missing', keptForResend: true, deliveryId: 'd1' })
    expect(userOf([rec({})])).toMatchObject({ delivery: 'delivered' })
    expect(userOf([])).toMatchObject({ delivery: 'delivered' })
    // 派生函数不改入参：传入的条目数组与其中的对象逐字段不变（气泡的失败写在副本上）。
    const input = chatEntriesOf(items)
    const before = JSON.parse(JSON.stringify(input))
    const out = withLocalDeliveries(input, [rec({ state: 'failed', outcome: 'failed', reason: 'key_missing' })], T0 + 1000)
    expect(input).toEqual(before)
    expect(out.find((e) => e.kind === 'user')).toMatchObject({ delivery: 'failed' })
  })
})
