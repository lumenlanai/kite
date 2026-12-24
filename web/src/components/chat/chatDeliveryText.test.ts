import { describe, expect, it } from 'vitest'
import { deliveryStateText } from './chatDeliveryText'

// 「立即发送」等智能体空出来等到上限（busy_exhausted）：要说清是因为忙，不能只写笼统的「没送到」，
// 更不能把原因码露给用户（2026-11-04 用户反馈「消息就被吃了」）。
describe('deliveryStateText 忙到上限', () => {
  it('中英文都说清是因为智能体在忙', () => {
    const zh = deliveryStateText('zh', 'failed', { reason: 'busy_exhausted' })
    const en = deliveryStateText('en', 'failed', { reason: 'busy_exhausted' })
    expect(zh).toContain('忙')
    expect(en).toMatch(/busy/i)
    for (const text of [zh, en]) expect(text).not.toContain('busy_exhausted')
  })
  it('认不出的原因仍说没送到，不露原因码', () => {
    expect(deliveryStateText('zh', 'failed', { reason: 'some_new_code' })).toBe('没送到')
  })
})

// 送达期限与终态：每种失败都有一句原因，正文保留可重发；原因码不露给用户。
describe('deliveryStateText 失败原因与新状态', () => {
  const reasons = ['session_interrupted', 'turn_mark_unavailable', 'submit_not_taken', 'machine_offline']
  it('每个终态原因都有自己的一句话，中英文都不露原因码，也不混用另一种语言', () => {
    for (const reason of reasons) {
      const zh = deliveryStateText('zh', 'failed', { reason })
      const en = deliveryStateText('en', 'failed', { reason })
      expect(zh).not.toBe('没送到')
      expect(zh).not.toContain(reason)
      expect(en).not.toContain(reason)
      expect(/[\u4e00-\u9fff]/.test(en)).toBe(false)
    }
  })
  it('等这一轮 / 等前一条 / 未读 / 已读 / 撤不回 / 命令 的说法', () => {
    for (const state of ['waiting_turn', 'waiting_turn_no_interject', 'waiting_previous', 'unread', 'native_queued'] as const) {
      expect(deliveryStateText('zh', state, {})).not.toBe('')
      expect(deliveryStateText('en', state, {})).not.toBe('')
    }
    expect([deliveryStateText('zh', 'unread', {}), deliveryStateText('en', 'unread', {})]).toEqual(['未读', 'Unread'])
    expect([deliveryStateText('zh', 'native_queued', { queuedUntil: 'turn_end' }), deliveryStateText('en', 'native_queued', {})]).toEqual(['未读', 'Unread'])
    expect([deliveryStateText('zh', 'delivered', { showDelivered: true }), deliveryStateText('en', 'delivered', { showDelivered: true })]).toEqual(['已读', 'Read'])
    expect([deliveryStateText('zh', 'waiting_previous', {}), deliveryStateText('en', 'waiting_previous', {})]).toEqual(['等前一条读到后发送', 'Will be sent after the previous message is read'])
    expect([deliveryStateText('zh', 'written_locked', {}), deliveryStateText('en', 'written_locked', {})]).toEqual(['它已经读到，撤不回了', "It has already been read and can't be withdrawn"])
    expect(deliveryStateText('zh', 'delivered', { showDelivered: true, command: 'shell', reason: 'shell_running' })).toBe('命令正在运行')
    expect([deliveryStateText('zh', 'not_confirmed', { reason: 'start_unconfirmed' }), deliveryStateText('en', 'not_confirmed', { reason: 'start_unconfirmed' })]).toEqual(['没能确认，请先看一眼终端', "Couldn't confirm. Check the terminal first"])
    expect([deliveryStateText('zh', 'delivered', { showDelivered: true, command: 'slash' }), deliveryStateText('en', 'delivered', { showDelivered: true, command: 'slash' })]).toEqual(['命令已执行', 'Command ran'])
  })
})
