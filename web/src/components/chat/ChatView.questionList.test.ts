// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import { menuAnswerFailureMessage } from '../../util/menuAnswerFailure'
import ChatView from './ChatView.vue'
import type { ChatEntry } from './chatTypes'

// 一次排了好几个提问：每个问题各出一张卡，按卡列表渲染。旧卡答的时候问题已经变了（menu_changed），
// 旧卡只在自己身上说没成功，新卡必须同时在，不能只剩一条失效提示。
type Waiting = Extract<ChatEntry, { kind: 'waiting' }>
const q = (id: string, menuId: string, text: string, over: Partial<Waiting> = {}): Waiting => ({
  kind: 'waiting', id, seq: 1, turn: 1, waitKind: 'question', prompt: text, options: [], state: 'open', menuId,
  questions: [{ header: '', text, options: [{ index: 0, label: 'A' }, { index: 1, label: 'B' }] }], ...over,
}) as Waiting
const view = (entries: ChatEntry[], waitLocal = {}) => {
  setActivePinia(createPinia())
  return mount(ChatView, {
    props: { entries, agent: 'Codex', load: 'ready', loadDiff: async () => '', loadEditDiff: async () => '', loadSubtask: async (id: string) => ({ sessionId: 's', actionId: id, ok: false, reason: 'ended' }), waitLocal },
    global: { stubs: { RouterLink: true } },
  })
}
afterEach(() => { locale.value = 'zh' })

describe('多个提问：按卡列表渲染', () => {
  it('三个问题三张卡，各自题面与选项', () => {
    const w = view([q('a', 'q:1', '先问哪个库？'), q('b', 'q:2', '再问哪个分支？'), q('c', 'q:3', '最后问要不要测试？')])
    const cards = w.findAll('[data-testid="chat-question"]')
    expect(cards).toHaveLength(3)
    expect(cards.map((c) => c.find('[data-testid="chat-question-text"]').text())).toEqual(['先问哪个库？', '再问哪个分支？', '最后问要不要测试？'])
  })
  it('旧卡答的时候问题已经变了：旧卡自己说没成功，新卡同时在、可答', () => {
    const w = view(
      [q('old', 'q:old', '用哪个库？'), q('new', 'q:new', '换成这个问题：用哪个分支？')],
      { 'q:old': { failure: menuAnswerFailureMessage('menu_changed') } },
    )
    const cards = w.findAll('[data-testid="chat-question"]')
    expect(cards).toHaveLength(2)
    expect(cards[0]!.get('[data-testid="chat-question-failure"]').text()).toBe('没能完成这次选择，请再试一次')
    expect(cards[1]!.find('[data-testid="chat-question-failure"]').exists()).toBe(false)
    expect(cards[1]!.get('[data-testid="chat-question-text"]').text()).toBe('换成这个问题：用哪个分支？')
    expect(cards[1]!.attributes('data-view')).toBe('open')
  })
  it('旧卡被收起（问题已被取代）时，新卡照样是待答的那一张', () => {
    const w = view([q('old', 'q:old', '用哪个库？', { state: 'withdrawn' }), q('new', 'q:new', '用哪个分支？')])
    const cards = w.findAll('[data-testid="chat-question"]')
    expect(cards.map((c) => c.attributes('data-view'))).toEqual(['closed', 'open'])
  })
})
