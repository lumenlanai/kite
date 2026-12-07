// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { locale } from '../../i18n'
import ChatQuestionCard, { type FormAnswer } from './ChatQuestionCard.vue'
import type { ChatEntry } from './chatTypes'
import type { ConvQuestion } from '../../wire/events'

// 没有选项、只能写字回答的题（Codex 异步提问 options=null）：输入框直接摆出来，写完就能交。
type Waiting = Extract<ChatEntry, { kind: 'waiting' }>
const entry = (qs: ConvQuestion[]): Waiting => ({
  kind: 'waiting', id: 'q1', seq: 1, turn: 1, waitKind: 'question', prompt: qs[0]!.text, options: [], state: 'open', menuId: 'q1', questions: qs,
}) as Waiting
const view = (qs: ConvQuestion[]) => mount(ChatQuestionCard, { props: { entry: entry(qs), agent: 'Codex' } })
afterEach(() => { locale.value = 'zh' })

describe('没有选项的提问', () => {
  it('单题：直接出输入框，没有「自己填写」开关；写完提交交出原文', async () => {
    const w = view([{ header: '', text: '下一步先做哪块？', free: true, options: [] }])
    expect(w.attributes('data-view')).toBe('open')
    expect(w.find('[data-testid="chat-question-free"]').exists()).toBe(false)
    const input = w.get('[data-testid="chat-question-free-input"]')
    expect(input.attributes('placeholder')).toBe('写下你自己的答案')
    const send = w.get('[data-testid="chat-question-free-send"]')
    expect(send.attributes('disabled')).toBeDefined()
    await input.setValue('  先修提问卡 ')
    // 发送按钮是表单的提交键：点它 / 在输入框里回车都走表单提交（jsdom 不把点击转成提交，这里直接提交表单）。
    expect(send.attributes('type')).toBe('submit')
    await w.get('[data-testid="chat-question-free-form"]').trigger('submit')
    const [answers, label] = w.emitted('submit')![0]! as [FormAnswer[], string]
    expect(answers).toEqual([{ picks: [], text: '先修提问卡' }])
    expect(label).toBe('先修提问卡')
  })
  it('几道题里的无选项题：这一页也直接是输入框，写了才算答了', async () => {
    const w = view([
      { header: '范围', text: '改哪里？', free: false, options: [{ index: 0, label: '网页' }, { index: 1, label: '后台' }] },
      { header: '说明', text: '还有什么要交代？', free: true, options: [] },
    ])
    await w.findAll('[data-testid="chat-question-option"]')[0]!.trigger('click')
    expect(w.find('[data-testid="chat-question-free"]').exists()).toBe(false)
    await w.get('[data-testid="chat-question-free-input"]').setValue('别动排队')
    await w.get('[data-testid="chat-question-next"]').trigger('click')
    expect(w.find('[data-testid="chat-question-review"]').exists()).toBe(true)
  })
  it('英文界面不混中文', () => {
    locale.value = 'en'
    const w = view([{ header: '', text: 'What next?', free: true, options: [] }])
    expect(w.get('[data-testid="chat-question-free-input"]').attributes('placeholder')).toBe('Write your own answer')
    expect(/[一-鿿]/.test(w.text())).toBe(false)
  })
})
