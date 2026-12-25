// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia, type Pinia } from 'pinia'
import { locale } from '../../i18n'
import { dismissToast, useToasts } from '../../composables/useToast'
import { kite } from '../../api/ws'
import { convKey, useConvStore } from '../../stores/conv'
import type { ConvItem, ConvQuestion } from '../../wire/events'
import type { Session } from '../../wire/view'
import ChatPane from './ChatPane.vue'

// 提问卡的作答切走再回来不丢：没交的勾选与自己填的字、交出去的那句答案，卸载对话页（切到极客模式 / 别的对话）、
// 刷新页面后回来都还在；卡收起后清掉。
vi.mock('../../api/convApi', async (orig) => ({
  ...(await orig<typeof import('../../api/convApi')>()),
  listMessages: async () => ({ items: [], pendingDeliveryCount: 0 }),
  getDraft: async () => ({ text: '', rev: 0, deliveryId: '', clientId: '', updatedAt: '' }),
  putDraft: async (_s: string, d: { text: string }) => ({ text: d.text, rev: 1, deliveryId: '', clientId: '', updatedAt: '' }),
}))

const STUBS = { ChatStaged: true, ChatRecordBar: true, SwitchModelPop: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true, RouterLink: true }
const session = { id: 's1', machineId: 'm1', agent: 'codex', vendor: 'codex', kind: 'agent', tui: true, running: true, workspace: '/ws/proj' } as unknown as Session

// 两道题：第一道单选（选完自动翻到下一题），第二道多选、可以自己填写。
const TWO: ConvQuestion[] = [
  { header: '语言', text: '用哪种语言？', options: [{ index: 0, label: 'Go' }, { index: 1, label: 'Rust' }] },
  { header: '平台', text: '要支持哪些平台？', multi: true, free: true, options: [{ index: 0, label: 'Linux' }, { index: 1, label: 'macOS' }] },
]
// 一道多选题：勾完点提交。
const ONE: ConvQuestion[] = [{ header: '', text: '要装哪些插件？', multi: true, options: [{ index: 0, label: 'lint' }, { index: 1, label: 'fmt' }] }]

const turn: ConvItem = { id: 't1', seq: 1, kind: 'turn', state: 'running' }
const ask = (over: Partial<ConvItem> = {}): ConvItem => ({ id: 'q1', seq: 2, kind: 'waiting', turn: 't1', waitKind: 'question', state: 'open', menuId: 'q1', prompt: '', questions: TWO, ...over })

function seed(items: ConvItem[]) {
  const conv = useConvStore(pinia)
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey('s1', 'live')] = {
    items, epoch: 'e1', rev: 0, lastSeq: 2, live: null, olderSeq: 0,
    support: { vendor: 'codex', version: '1', supported: true }, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0,
    newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null,
  }
}
// 当前这一页用的 pinia（模拟刷新时换新的）：旧页面留下的计时器会把 pinia 的「当前实例」拨回旧的，这里按页取。
let pinia: Pinia
function freshPage() {
  pinia = createPinia()
  setActivePinia(pinia)
}
// 服务端推来这张卡的新样子（换掉记录里的那一条）。
function serverPush(over: Partial<ConvItem>) {
  // conv store 的条目表是浅响应的：整条换掉才会重画（和 store 自己的写法一样）。
  const entries = useConvStore(pinia).entries
  const e = entries[convKey('s1', 'live')]!
  entries[convKey('s1', 'live')] = { ...e, items: e.items.map((it) => (it.id === 'q1' ? { ...it, ...over } : it)) }
}

let w: VueWrapper | null = null
async function mountPane() {
  w = mount(ChatPane, { props: { session }, global: { stubs: STUBS }, attachTo: document.body })
  await flushPromises()
  await vi.advanceTimersByTimeAsync(0)
  return w
}
// 切到极客模式 / 别的对话：对话页整个卸载。
function leave() {
  w?.unmount()
  w = null
}
const card = () => w!.get('[data-testid="chat-question"]')
const opts = () => w!.findAll('[data-testid="chat-question-option"]')
const checked = () => opts().filter((o) => o.attributes('aria-checked') === 'true').map((o) => o.text())
const freeInput = () => w!.find('[data-testid="chat-question-free-input"]')
const tabs = () => w!.findAll('[data-testid="chat-question-tab"]')
// 本标签页里替提问卡存下的条数（别的功能也会用 sessionStorage，只数这一种）。
const storedCards = () => Object.keys(sessionStorage).filter((k) => k.startsWith('kite.askCard:')).length

// 选好第一题（翻到第二题），第二题勾 Linux、勾「自己填写」并写字：都还没交。
async function answerTwoWithoutSubmit() {
  await opts()[1]!.trigger('click') // Rust
  await flushPromises()
  expect(w!.get('[data-testid="chat-question-text"]').text()).toBe('要支持哪些平台？')
  await opts()[0]!.trigger('click') // Linux
  await w!.get('[data-testid="chat-question-free"]').trigger('click')
  await freeInput().setValue('FreeBSD')
  await flushPromises()
}

const sendConvAnswer = vi.fn()
beforeEach(() => {
  vi.useFakeTimers()
  try {
    sessionStorage.clear()
  } catch {
    // 个别用例会让 sessionStorage 不可用
  }
  freshPage()
  locale.value = 'zh'
  sendConvAnswer.mockReset()
  sendConvAnswer.mockResolvedValue({ result: 'applied' })
  vi.spyOn(kite, 'sendConvAnswer').mockImplementation((...a: unknown[]) => sendConvAnswer(...a))
  Object.assign(URL, { createObjectURL: () => 'blob:x', revokeObjectURL: () => {} })
})
afterEach(() => {
  leave()
  vi.useRealTimers()
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

describe('没交的作答：切走再回来原样', () => {
  it('两题都作答但没交 → 卸载对话页 → 重新挂载：停在第二题，勾选与自己填的字都在，第一题的选择也在', async () => {
    seed([turn, ask()])
    await mountPane()
    await answerTwoWithoutSubmit()
    leave()

    await mountPane()
    expect(card().attributes('data-view')).toBe('open')
    expect(w!.get('[data-testid="chat-question-text"]').text()).toBe('要支持哪些平台？')
    expect(checked()).toEqual(['Linux'])
    expect((freeInput().element as HTMLInputElement).value).toBe('FreeBSD')
    await tabs()[0]!.trigger('click')
    expect(checked()).toEqual(['Rust'])
    expect(sendConvAnswer).not.toHaveBeenCalled()
  })

  it('另一个会话的同号卡互不影响', async () => {
    seed([turn, ask()])
    await mountPane()
    await answerTwoWithoutSubmit()
    leave()
    await mountPane()
    const conv = useConvStore(pinia)
    conv.entries[convKey('s2', 'live')] = { ...conv.entries[convKey('s1', 'live')]!, items: [turn, ask()] }
    // 同一个对话页换成另一个会话（父组件没按会话重建它）：同号的卡不能带上 s1 的作答。
    await w!.setProps({ session: { ...session, id: 's2' } as Session })
    await flushPromises()
    expect(card().attributes('data-view')).toBe('open')
    expect(w!.get('[data-testid="chat-question-text"]').text()).toBe('用哪种语言？')
    expect(checked()).toEqual([])
  })
})

describe('交出去的答案：切走再回来仍写着', () => {
  it('交出后「已选择：…」→ 卸载再挂载仍显示；过了等待时长、服务端说在替你填，仍写着答案；服务端推 answered 后条目清掉', async () => {
    seed([turn, ask({ questions: ONE })])
    await mountPane()
    await opts()[0]!.trigger('click')
    await opts()[1]!.trigger('click')
    await w!.get('[data-testid="chat-question-submit"]').trigger('click')
    await flushPromises()
    expect(sendConvAnswer).toHaveBeenCalledTimes(1)
    expect(card().attributes('data-view')).toBe('sent')
    expect(w!.get('[data-testid="chat-question-sent-answer"]').text()).toBe('已选择：lint、fmt')

    leave()
    await mountPane()
    expect(card().attributes('data-view')).toBe('sent')
    expect(w!.get('[data-testid="chat-question-sent-answer"]').text()).toBe('已选择：lint、fmt')

    // 本页的即时态到点放掉；服务端接着说「正在替你填」：答案原文还在。
    serverPush({ phase: 'driving' })
    await vi.advanceTimersByTimeAsync(7000)
    leave()
    await mountPane()
    expect(card().attributes('data-view')).toBe('sent')
    expect(w!.get('[data-testid="chat-question-sent-answer"]').text()).toBe('已选择：lint、fmt')
    expect(storedCards()).toBe(1)

    // 记录里答完：卡收起，本页记着的这张卡清掉（含本标签页存下的）。
    serverPush({ state: 'answered', phase: undefined })
    await flushPromises()
    expect(card().attributes('data-view')).toBe('closed')
    expect(storedCards()).toBe(0)
    // 同一张卡若重新打开（不该发生，只为看出确实清掉了）：不再带着上一次的答案。
    serverPush({ state: 'open', phase: 'driving' })
    await flushPromises()
    expect(w!.find('[data-testid="chat-question-sent-answer"]').exists()).toBe(false)
  })

  it('交出去之后草稿清掉：卡回到待答时是空白', async () => {
    seed([turn, ask({ questions: ONE })])
    await mountPane()
    await opts()[0]!.trigger('click')
    await w!.get('[data-testid="chat-question-submit"]').trigger('click')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(7000)
    leave()
    await mountPane()
    // 服务端没在填、本页即时态也放掉了：卡回到待答，上一次的勾选不再留着。
    expect(card().attributes('data-view')).toBe('open')
    expect(checked()).toEqual([])
  })

  it('没送成（可以再试）：草稿留着，切走再回来照样在', async () => {
    sendConvAnswer.mockResolvedValue({ result: 'failed', reason: 'machine_offline' })
    seed([turn, ask({ questions: ONE })])
    await mountPane()
    await opts()[1]!.trigger('click')
    await w!.get('[data-testid="chat-question-submit"]').trigger('click')
    await flushPromises()
    expect(card().attributes('data-view')).toBe('open')
    leave()
    await mountPane()
    expect(checked()).toEqual(['fmt'])
  })
})

describe('代填停手：仍写出交出去的答案', () => {
  it('服务端 phase=stopped：卡上写「已选择：…」与请去极客模式接着答；切走再回来仍在', async () => {
    seed([turn, ask({ questions: ONE })])
    await mountPane()
    await opts()[0]!.trigger('click')
    await w!.get('[data-testid="chat-question-submit"]').trigger('click')
    await flushPromises()
    serverPush({ phase: 'stopped' })
    await vi.advanceTimersByTimeAsync(7000)
    expect(card().attributes('data-view')).toBe('stopped')
    expect(w!.get('[data-testid="chat-question-stopped-answer"]').text()).toBe('已选择：lint')
    leave()
    await mountPane()
    expect(card().attributes('data-view')).toBe('stopped')
    expect(w!.get('[data-testid="chat-question-stopped-answer"]').text()).toBe('已选择：lint')
  })

  it('交答案时那台电脑直接回 stopped：同样写出答案', async () => {
    sendConvAnswer.mockResolvedValue({ result: 'failed', reason: 'stopped' })
    seed([turn, ask({ questions: ONE })])
    await mountPane()
    await opts()[1]!.trigger('click')
    await w!.get('[data-testid="chat-question-submit"]').trigger('click')
    await flushPromises()
    expect(card().attributes('data-view')).toBe('stopped')
    expect(w!.get('[data-testid="chat-question-stopped-answer"]').text()).toBe('已选择：fmt')
    leave()
    await mountPane()
    expect(w!.get('[data-testid="chat-question-stopped-answer"]').text()).toBe('已选择：fmt')
  })

  it('英文界面用同一词条，不混中文', async () => {
    locale.value = 'en'
    seed([turn, ask({ questions: [{ header: '', text: 'Which plugins?', multi: true, options: [{ index: 0, label: 'lint' }] }] })])
    await mountPane()
    await opts()[0]!.trigger('click')
    await w!.get('[data-testid="chat-question-submit"]').trigger('click')
    await flushPromises()
    serverPush({ phase: 'stopped' })
    await vi.advanceTimersByTimeAsync(7000)
    expect(w!.get('[data-testid="chat-question-stopped-answer"]').text()).toBe('Chose: lint')
    expect(/[一-鿿]/.test(card().text())).toBe(false)
  })
})

describe('刷新页面', () => {
  it('新 pinia 实例 + 本标签页存着的草稿：草稿恢复', async () => {
    seed([turn, ask()])
    await mountPane()
    await answerTwoWithoutSubmit()
    leave()
    // 刷新：内存里的一切都没了，只剩 sessionStorage。
    freshPage()
    seed([turn, ask()])
    await mountPane()
    expect(w!.get('[data-testid="chat-question-text"]').text()).toBe('要支持哪些平台？')
    expect(checked()).toEqual(['Linux'])
    expect((freeInput().element as HTMLInputElement).value).toBe('FreeBSD')
    await tabs()[0]!.trigger('click')
    expect(checked()).toEqual(['Rust'])
  })

  it('刷新后交出去的答案还在：等待时长内仍算正在交，过了只留答案原文', async () => {
    seed([turn, ask({ questions: ONE })])
    await mountPane()
    await opts()[0]!.trigger('click')
    await w!.get('[data-testid="chat-question-submit"]').trigger('click')
    await flushPromises()
    leave()
    freshPage()
    seed([turn, ask({ questions: ONE })])
    await mountPane()
    expect(card().attributes('data-view')).toBe('sent')
    expect(w!.get('[data-testid="chat-question-sent-answer"]').text()).toBe('已选择：lint')
    // 刷新后没有了原来的计时：到点也照样放掉，卡不会一直卡在「正在交」。
    await vi.advanceTimersByTimeAsync(7000)
    expect(card().attributes('data-view')).toBe('open')
    serverPush({ phase: 'stopped' })
    await flushPromises()
    expect(w!.get('[data-testid="chat-question-stopped-answer"]').text()).toBe('已选择：lint')
  })

  it('存着的是坏数据：按没有处理，卡空白待答', async () => {
    sessionStorage.setItem('kite.askCard:["s1","q1"]', '{not json')
    sessionStorage.setItem('kite.askCard:x', JSON.stringify({ sid: 's1', menuId: 'q1', draft: { page: 'x', picks: 1 } }))
    seed([turn, ask()])
    await mountPane()
    expect(card().attributes('data-view')).toBe('open')
    expect(w!.get('[data-testid="chat-question-text"]').text()).toBe('用哪种语言？')
    expect(checked()).toEqual([])
  })

  it('sessionStorage 读写都抛错：不报错，卡空白待答，照样能作答', async () => {
    const boom = () => {
      throw new Error('denied')
    }
    vi.spyOn(Storage.prototype, 'key').mockImplementation(boom)
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(boom)
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(boom)
    vi.spyOn(Storage.prototype, 'removeItem').mockImplementation(boom)
    vi.spyOn(Storage.prototype, 'length', 'get').mockImplementation(boom)
    const logged = vi.spyOn(console, 'error')
    const warned = vi.spyOn(console, 'warn')
    seed([turn, ask()])
    await mountPane()
    expect(card().attributes('data-view')).toBe('open')
    expect(checked()).toEqual([])
    await answerTwoWithoutSubmit()
    // 本页内照样记着：切走再回来还在。
    leave()
    await mountPane()
    expect(checked()).toEqual(['Linux'])
    // 没有任何一处把存取失败抛出来（Vue 会把未接住的错误打到控制台）。
    const said = [...logged.mock.calls, ...warned.mock.calls].flat().map(String).join('\n')
    expect(said).not.toContain('denied')
  })
})

describe('确认卡的提示不占位', () => {
  const confirm = (menuId: string): ConvItem => ({ id: menuId, seq: 2, kind: 'waiting', turn: 't1', waitKind: 'approval', state: 'open', menuId, prompt: '', detail: 'ls', options: [{ index: 0, label: 'Yes' }, { index: 1, label: 'No' }] })
  const said = () => useToasts().items.value.map((t) => t.message)
  const shape = () => w!.get('[data-testid="chat-waiting"]').findAll('*').map((n) => n.element.tagName + n.element.className)
  const pick = async () => {
    await w!.get('[data-testid="chat-waiting"] .dc-opt').trigger('click')
    await flushPromises()
  }
  afterEach(() => useToasts().items.value.forEach((t) => dismissToast(t.id)))

  it('没送成走浮层，卡的结构不变', async () => {
    vi.spyOn(kite, 'sendTermMenuSelect').mockResolvedValue({ result: 'failed', reason: 'answer_taken' })
    seed([turn, confirm('conv:hook:a')])
    await mountPane()
    const before = shape()
    await pick()
    expect(said()).toEqual(['这个问题已经有人回答了'])
    expect(shape()).toEqual(before)
  })

  it('授权钩子的卡不按时长判失败；被撤掉换上新卡时提示一次没生效', async () => {
    vi.spyOn(kite, 'sendTermMenuSelect').mockResolvedValue({ result: 'applied' })
    seed([turn, confirm('conv:hook:a')])
    await mountPane()
    await pick()
    await vi.advanceTimersByTimeAsync(7000)
    expect(w!.find('[data-testid="chat-waiting-sent"]').exists()).toBe(true)
    expect(said()).toEqual([])
    const entries = useConvStore(pinia).entries
    const show = async (items: ConvItem[]) => {
      entries[convKey('s1', 'live')] = { ...entries[convKey('s1', 'live')]!, items }
      await flushPromises()
    }
    await show([turn])
    expect(said()).toEqual([])
    await show([turn, confirm('conv:2:b')])
    await show([turn, { ...confirm('conv:2:b'), seq: 3 }])
    expect(said()).toEqual(['这次选择没有生效，请在新的确认卡上再选一次'])
  })
})
