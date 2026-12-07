// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { locale } from '../../i18n'
import ChatQuestionCard, { type FormAnswer } from './ChatQuestionCard.vue'
import type { ChatEntry } from './chatTypes'
import type { ConvQuestion } from '../../wire/events'

// 带预览的单选题：选项下面画等宽预览，先选中看全、再点提交；多选题与没有预览的题保持原样。
type Waiting = Extract<ChatEntry, { kind: 'waiting' }>
const THIRTY = Array.from({ length: 30 }, (_, i) => `line ${i + 1}`).join('\n')
const opts = (zh: boolean) => [
  { index: 0, label: zh ? '常驻小卡片' : 'Pinned card', preview: THIRTY },
  { index: 1, label: zh ? '机器列表一栏' : 'A column', preview: 'a\nb\nc\nd\ne' },
  { index: 2, label: zh ? '只在设置里' : 'Settings only' },
]
const q = (over: Partial<ConvQuestion> = {}): ConvQuestion => ({ header: '', text: '用哪一种？', free: false, options: opts(true), ...over })
const entry = (qq: ConvQuestion, over: Partial<Waiting> = {}): Waiting => ({
  kind: 'waiting', id: 'q1', seq: 1, turn: 1, waitKind: 'question', prompt: qq.text, options: [], state: 'open', menuId: 'q1', questions: [qq], ...over,
}) as Waiting
const view = (e: Waiting) => mount(ChatQuestionCard, { props: { entry: e, agent: 'Claude' } })
const options = (w: ReturnType<typeof view>) => w.findAll('[data-testid="chat-question-option"]')
const pvs = (w: ReturnType<typeof view>) => w.findAll('[data-testid="chat-question-preview"]')
afterEach(() => { locale.value = 'zh' })

describe('提问卡的选项预览', () => {
  it('带预览的单选：先选中、再提交；不点一下就答，也没有自己填写', async () => {
    const w = view(entry(q()))
    expect(pvs(w).map((p) => p.attributes('data-mode'))).toEqual(['peek', 'peek'])
    expect(w.find('[data-testid="chat-question-free"]').exists()).toBe(false)
    expect(w.get('[data-testid="chat-question-preview-hint"]').text()).toBe('每个选项下面是它的预览，选中后可以看全')
    await options(w)[1]!.trigger('click')
    expect(w.emitted('submit')).toBeUndefined()
    expect(w.find('[data-testid="chat-question-review"]').exists()).toBe(false)
    expect(options(w)[1]!.attributes('aria-checked')).toBe('true')
    await w.get('[data-testid="chat-question-submit"]').trigger('click')
    expect(w.emitted('submit')).toHaveLength(1)
    expect((w.emitted('submit')![0]![0] as FormAnswer[])[0]!.picks).toEqual([1])
    // 点预览块等于点这一项；预览是看的，读屏不当它是选项
    const again = view(entry(q()))
    expect(pvs(again)[0]!.get('pre').attributes('aria-hidden')).toBe('true')
    await pvs(again)[0]!.get('pre').trigger('click')
    expect(options(again)[0]!.attributes('aria-checked')).toBe('true')
  })

  it('选中后是完整预览：超过 16 行能展开收起，换选别的项后折回', async () => {
    const w = view(entry(q()))
    await options(w)[0]!.trigger('click')
    expect(pvs(w)[0]!.attributes('data-mode')).toBe('full')
    const more = () => w.get('[data-testid="chat-question-preview-more"]')
    expect(more().text()).toBe('展开全部（共 30 行）')
    expect(more().attributes('aria-expanded')).toBe('false')
    await more().trigger('click')
    expect(more().attributes('aria-expanded')).toBe('true')
    expect(more().text()).toBe('收起预览')
    await options(w)[1]!.trigger('click')
    expect(pvs(w)[0]!.attributes('data-mode')).toBe('peek')
    await options(w)[0]!.trigger('click')
    expect(more().text()).toBe('展开全部（共 30 行）')
  })

  it('多选题：数据里带了预览也不画，自己填写仍在', () => {
    const w = view(entry(q({ multi: true, free: true })))
    expect(pvs(w)).toHaveLength(0)
    expect(w.find('[data-testid="chat-question-free"]').exists()).toBe(true)
    expect(w.find('[data-testid="chat-question-preview-hint"]').exists()).toBe(false)
  })

  it('没有预览的单选（旧形态）：点一下就答，没有提交按钮', async () => {
    const w = view(entry(q({ free: true, options: opts(true).map(({ preview: _p, ...o }) => o) })))
    expect(pvs(w)).toHaveLength(0)
    expect(w.find('[data-testid="chat-question-submit"]').exists()).toBe(false)
    await options(w)[1]!.trigger('click')
    expect(w.emitted('submit')).toHaveLength(1)
  })

  it('这里答不了的只读卡：带预览的选项各画一块完整预览，不带的没有', () => {
    const w = view(entry(q(), { terminalOnly: true }))
    expect(w.attributes('data-view')).toBe('only')
    const items = w.findAll('[data-testid="chat-question-only-options"] li')
    expect(items.map((li) => li.findAll('[data-testid="chat-question-preview"]').length)).toEqual([1, 1, 0])
    expect(pvs(w).every((p) => p.attributes('data-mode') === 'full')).toBe(true)
    expect(options(w)).toHaveLength(0)
  })

  it('英文界面：提示行与展开按钮是英文原文，整张卡没有中文', async () => {
    locale.value = 'en'
    const w = view(entry(q({ text: 'Which layout?', options: opts(false) })))
    expect(w.get('[data-testid="chat-question-preview-hint"]').text()).toBe('Each option shows a preview below it. Select one to see all of it.')
    await options(w)[0]!.trigger('click')
    expect(w.get('[data-testid="chat-question-preview-more"]').text()).toBe('Show all (30 lines)')
    expect(w.get('pre[role="region"]').attributes('aria-label')).toBe('Preview of Pinned card')
    expect(/[一-鿿]/.test(w.text())).toBe(false)
  })
})
