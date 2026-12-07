// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { locale } from '../../i18n'
import ChatQuestionCard from './ChatQuestionCard.vue'
import type { ChatEntry } from './chatTypes'
import type { ConvReply } from '../../wire/events'

// 运行中回答异步提问：卡在记录里已经算答过了，但这份答复送到哪一步要照实写，不能停在「已回答」。
type Waiting = Extract<ChatEntry, { kind: 'waiting' }>
const Q = [{ header: '', text: '用哪个库？', options: [{ index: 0, label: 'A' }, { index: 1, label: 'B' }] }]
const reply = (over: Partial<ConvReply>): ConvReply => ({ deliveryId: 'd1', attempt: 1, state: 'queued', cancellable: false, answer: '用哪个库？\nA', ...over })
const entry = (over: Partial<Waiting> = {}): Waiting => ({
  kind: 'waiting', id: 'q1', seq: 1, turn: 1, waitKind: 'question', prompt: '用哪个库？', options: [], state: 'answered', menuId: 'q1',
  questions: Q, answeredVia: 'message', ...over,
}) as Waiting
const view = (e: Waiting) => mount(ChatQuestionCard, { props: { entry: e, agent: 'Codex' } })
afterEach(() => { locale.value = 'zh' })

describe('已回答的提问卡：答复的真实送达状态', () => {
  it('还在排队：写「等这一轮结束后发送」，能撤回', () => {
    const w = view(entry({ reply: reply({ state: 'queued', cancellable: true }) }))
    expect(w.attributes('data-view')).toBe('reply')
    expect(w.text()).toContain('等这一轮结束后发送')
    expect(w.find('[data-testid="chat-question-withdraw"]').exists()).toBe(true)
  })
  it('已交给智能体：写「已发给智能体，处理完会确认」', () => {
    const w = view(entry({ reply: reply({ state: 'written' }) }))
    expect(w.text()).toContain('已发给智能体，处理完会确认')
  })
  it('没送到：写没送到和原因，不显示成已回答；不露原因码', () => {
    const w = view(entry({ reply: reply({ state: 'failed', reason: 'machine_offline' }) }))
    expect(w.attributes('data-view')).toBe('replyLost')
    expect(w.get('[data-testid="chat-question-reply-reason"]').text()).toBe('没送到：那台电脑现在不在线')
    expect(w.text()).not.toContain('machine_offline')
    expect(w.text()).not.toContain('已回答')
  })
  it('没能确认：如实说可能已发出', () => {
    const w = view(entry({ reply: reply({ state: 'not_confirmed' }) }))
    expect(w.get('[data-testid="chat-question-reply-reason"]').text()).toContain('没能确认')
  })
  it('英文界面不混中文', () => {
    locale.value = 'en'
    const w = view(entry({ reply: reply({ state: 'failed', reason: 'session_ended', answer: 'Which?\nA' }), questions: [{ header: '', text: 'Which?', options: [{ index: 0, label: 'A' }] }] }))
    expect(w.get('[data-testid="chat-question-reply-reason"]').text()).toBe('Not delivered: The conversation has ended')
    expect(/[一-鿿]/.test(w.text())).toBe(false)
  })
  it('送到了（delivered）、自己撤回的、没有送达记录的：照旧收成一行', () => {
    expect(view(entry({ reply: reply({ state: 'delivered' }) })).attributes('data-view')).toBe('closed')
    expect(view(entry({ reply: undefined })).attributes('data-view')).toBe('closed')
    expect(view(entry({ reply: reply({ state: 'failed', reason: 'canceled' }) })).attributes('data-view')).toBe('closed')
  })
  it('在终端里答的：不看送达记录', () => {
    const w = view(entry({ answeredVia: 'terminal', reply: reply({ state: 'failed', reason: 'rejected' }) }))
    expect(w.attributes('data-view')).toBe('closed')
  })
})
