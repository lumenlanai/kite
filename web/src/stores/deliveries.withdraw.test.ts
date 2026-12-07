import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { useDeliveriesStore } from './deliveries'
import { WithdrawTooLateError } from '../api/convApi'
import type { DeliveryRecord } from '../util/deliveryModel'
import { chatMessages } from '../i18n/chat'
import { deliveryStateText } from '../components/chat/chatDeliveryText'
import { withLocalDeliveries } from '../util/chatModel'

const cancelMessage = vi.fn()
const listMessages = vi.fn()
vi.mock('../api/convApi', async (orig) => ({
  ...(await orig<typeof import('../api/convApi')>()),
  cancelMessage: (...a: unknown[]) => cancelMessage(...a),
  listMessages: (...a: unknown[]) => listMessages(...a),
}))

const T0 = Date.parse('2026-11-04T00:00:00Z')
const written = (): DeliveryRecord =>
  ({
    sessionId: 's1',
    deliveryId: 'd1',
    text: 'hi',
    source: 'web',
    state: 'done',
    outcome: 'written',
    attempts: 1,
    createdAt: new Date(T0).toISOString(),
    updatedAt: new Date(T0).toISOString(),
    writtenAt: new Date(T0).toISOString(),
  }) as DeliveryRecord

beforeEach(() => {
  setActivePinia(createPinia())
  vi.useFakeTimers()
  vi.setSystemTime(T0 + 6 * 60_000)
  cancelMessage.mockReset()
  listMessages.mockReset()
})
afterEach(() => vi.useRealTimers())

describe('撤回已写入的消息', () => {
  it('服务端明说来不及（409）→ 如实说「它已经读到，撤不回了」，不当普通失败，也不再给撤回', async () => {
    const store = useDeliveriesStore()
    store.list('s1').push(written())
    cancelMessage.mockRejectedValue(new WithdrawTooLateError())
    await store.cancel('s1', 'd1')
    const rec = store.find('s1', 'd1')!
    expect(rec.withdrawTooLate).toBe(true)
    expect(rec.cancelDenied).toBeFalsy()
    const [entry] = withLocalDeliveries([], [rec], Date.now())
    expect(entry).toMatchObject({ delivery: 'written_locked' })
    expect(entry && 'writtenWithdrawable' in entry ? entry.writtenWithdrawable : undefined).toBeUndefined()
    expect(deliveryStateText('zh', 'written_locked', {})).toBe('它已经读到，撤不回了')
    expect(deliveryStateText('en', 'written_locked', {})).toBe(chatMessages.en.delTooLate)
  })

  it('提交成功但读几次仍是已写入 → 也是撤不回；等待期间不重复给撤回', async () => {
    const store = useDeliveriesStore()
    store.list('s1').push(written())
    cancelMessage.mockResolvedValue(undefined)
    listMessages.mockResolvedValue({ items: [written()], pendingDeliveryCount: 0 })
    const done = store.cancel('s1', 'd1')
    await vi.advanceTimersByTimeAsync(1000)
    expect(store.find('s1', 'd1')!.cancelRequested).toBe(true)
    const [waiting] = withLocalDeliveries([], [store.find('s1', 'd1')!], Date.now())
    expect(waiting && 'writtenWithdrawable' in waiting ? waiting.writtenWithdrawable : undefined).toBeUndefined()
    await vi.advanceTimersByTimeAsync(20_000)
    await done
    const rec = store.find('s1', 'd1')!
    expect(rec.cancelRequested).toBe(false)
    expect(rec.withdrawTooLate).toBe(true)
  })

  it('撤回成功（记录变成已撤回）→ 不说撤不回', async () => {
    const store = useDeliveriesStore()
    store.list('s1').push(written())
    cancelMessage.mockResolvedValue(undefined)
    listMessages.mockResolvedValue({ items: [{ ...written(), state: 'failed', outcome: 'failed', reason: 'canceled' }], pendingDeliveryCount: 0 })
    const done = store.cancel('s1', 'd1')
    await vi.advanceTimersByTimeAsync(1000)
    await done
    expect(store.find('s1', 'd1')!.withdrawTooLate).toBeFalsy()
  })

  it('写入不满 5 分钟的不发撤回请求', async () => {
    const store = useDeliveriesStore()
    vi.setSystemTime(T0 + 60_000)
    store.list('s1').push(written())
    await store.cancel('s1', 'd1')
    expect(cancelMessage).not.toHaveBeenCalled()
  })
})
