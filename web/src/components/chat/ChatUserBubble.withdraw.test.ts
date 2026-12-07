// @vitest-environment jsdom
import { beforeEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { locale } from '../../i18n'
import { withLocalDeliveries } from '../../util/chatModel'
import type { DeliveryRecord } from '../../util/deliveryModel'
import ChatUserBubble from './ChatUserBubble.vue'
import type { ChatEntry } from './chatTypes'

// 「未读」的消息也能撤回（带不带附件、刷新与否都一样）；撤不回（服务端说已经送到）的不再给撤回。
const NOW = Date.parse('2026-11-05T00:00:10Z')
const rec = (over: Partial<DeliveryRecord> = {}): DeliveryRecord =>
  ({ sessionId: 's1', deliveryId: 'd1', text: '你好', source: 'web', state: 'inflight', outcome: '', attempts: 0, createdAt: new Date(NOW - 2000).toISOString(), updatedAt: new Date(NOW - 2000).toISOString(), ...over }) as DeliveryRecord
const bubble = (r: DeliveryRecord, patch: Partial<Extract<ChatEntry, { kind: 'user' }>> = {}) => {
  const entry = withLocalDeliveries([], [r], NOW).find((e): e is Extract<ChatEntry, { kind: 'user' }> => e.kind === 'user')!
  return mount(ChatUserBubble, { props: { entry: { ...entry, ...patch } } })
}

beforeEach(() => { locale.value = 'zh' })

describe('气泡上的撤回按钮', () => {
  it('未读：有撤回按钮，没有转圈和变色，点一下发出 withdraw', async () => {
    const w = bubble(rec())
    expect(w.get('[data-testid="chat-user-delivery"]').text()).toContain('未读')
    expect(w.find('.cub-spin').exists()).toBe(false)
    expect(w.get('[data-testid="chat-user-delivery"]').classes()).not.toContain('wait')
    const btn = w.get('[data-testid="chat-user-withdraw"]')
    expect(btn.text()).toBe('撤回')
    await btn.trigger('click')
    expect(w.emitted('withdraw')).toHaveLength(1)
  })

  it('带附件的未读（记录里的附件，刷新后也是这样）：同样有撤回按钮', () => {
    const w = bubble(rec({ attachments: [{ kind: 'image', path: '/ws/.kite-uploads/a.png', name: 'a.png', mime: 'image/png', size: 68 }] }))
    expect(w.find('[data-testid="chat-user-attachments"]').exists()).toBe(true)
    expect(w.find('[data-testid="chat-user-withdraw"]').exists()).toBe(true)
  })

  it('撤不回（服务端说已经读到）：说「它已经读到，撤不回了」，没有撤回按钮', () => {
    const w = bubble(rec({ withdrawTooLate: true }))
    expect(w.get('[data-testid="chat-user-delivery"]').text()).toContain('它已经读到，撤不回了')
    expect(w.find('[data-testid="chat-user-withdraw"]').exists()).toBe(false)
  })

  it('已写入且撤不回（written_locked）：没有撤回按钮', () => {
    const w = bubble(rec({ state: 'done', outcome: 'written', writtenAt: new Date(NOW - 600_000).toISOString(), withdrawTooLate: true }))
    expect(w.find('[data-testid="chat-user-withdraw"]').exists()).toBe(false)
  })
})
